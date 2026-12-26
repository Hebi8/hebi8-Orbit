package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"strings"
	"time"
)

// BeginRolloverSealParams configures atomically starting a warm or cold :seal run.
type BeginRolloverSealParams struct {
	TaskID                    string
	RunID                     string
	Trigger                   protocol.SessionRolloverTrigger
	TargetGeneration          int
	TargetNodeID              string
	UsedBefore                *int64
	UserHint                  string
	ExpectedProviderSessionID string
	RequireNoPendingSwitch    bool
	RequireIdleQueue          bool
	CreateWarmAttempt         bool
	MachineID                 string
	Adapter                   protocol.Adapter
	PartID                    string
	LocationID                string
	Isolation                 protocol.LocationIsolation
	WorktreePath              string
	DesiredConfig             map[string]string
	ExplicitFullPermission    bool
	Anchor                    *protocol.ProjectAnchorConfig
	AnchorCapability          string
	SealPrompt                string
	LeaseTTLMs                int64
}

// BeginRolloverSealResult holds the created warm seal attempt (if any) and emitted events.
type BeginRolloverSealResult struct {
	Attempt *AttemptRecord
	State   TaskRolloverState
	Events  []protocol.EventRecord
}

// BeginRolloverSeal atomically verifies task eligibility, idleness, and single-flight rollover run
// ownership, emits session.rollover(sealing), and optionally creates the hidden rollover_seal attempt.
func (s *Store) BeginRolloverSeal(ctx context.Context, p BeginRolloverSealParams) (BeginRolloverSealResult, error) {
	var res BeginRolloverSealResult
	now := time.Now().UnixMilli()
	if p.LeaseTTLMs <= 0 {
		p.LeaseTTLMs = 45000
	}

	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		var projectID, prefAdapter string
		var activeAtt, latestDlv sql.NullString
		var archivedAt sql.NullInt64
		err := tx.QueryRowContext(ctx, `
			SELECT project_id, preferred_adapter, active_attempt_id, archived_at, latest_delivery_id
			FROM tasks WHERE task_id = ?
		`, p.TaskID).Scan(&projectID, &prefAdapter, &activeAtt, &archivedAt, &latestDlv)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: task %s", ErrNotFound, p.TaskID)
		}
		if err != nil {
			return err
		}
		if archivedAt.Valid {
			return fmt.Errorf("%w: task %s", ErrTaskArchived, p.TaskID)
		}
		if projectID == protocol.PAProjectID ||
			protocol.Adapter(prefAdapter) == protocol.AdapterSSHDeploy ||
			protocol.Adapter(prefAdapter) == protocol.AdapterManual {
			return fmt.Errorf("%w: task %s is not eligible for linear rollover", ErrForbidden, p.TaskID)
		}
		if activeAtt.Valid && activeAtt.String != "" {
			return fmt.Errorf("%w: task %s has active attempt %s", ErrTaskActive, p.TaskID, activeAtt.String)
		}

		// Ensure latest visible attempt is not blocked on needs_verification
		if _, err := checkNeedsVerificationTx(ctx, tx, p.TaskID, false, ""); err != nil {
			return err
		}

		var openApprovals int
		if err := tx.QueryRowContext(ctx, `
			SELECT COUNT(*) FROM approvals
			WHERE task_id = ? AND state IN ('pending', 'approved_pending_delivery', 'rejected_pending_delivery')
		`, p.TaskID).Scan(&openApprovals); err != nil {
			return err
		}
		if openApprovals > 0 {
			return fmt.Errorf("%w: task %s has %d open approvals", ErrConflict, p.TaskID, openApprovals)
		}

		if p.RequireIdleQueue {
			var queuedCount int
			if err := tx.QueryRowContext(ctx, `
				SELECT COUNT(*) FROM task_pending_inputs WHERE task_id = ? AND state = 'queued'
			`, p.TaskID).Scan(&queuedCount); err != nil {
				return err
			}
			if queuedCount > 0 {
				return fmt.Errorf("%w: task %s has %d queued inputs", ErrConflict, p.TaskID, queuedCount)
			}
		}

		st, err := loadTaskRolloverStateTx(ctx, tx, p.TaskID)
		if err != nil {
			return err
		}
		if st.ActiveRunID != "" || st.PendingSettlement != nil {
			return fmt.Errorf("%w: rollover run %s already in progress", ErrConflict, st.ActiveRunID)
		}
		if p.RequireNoPendingSwitch && st.PendingSwitch != nil {
			return fmt.Errorf("%w: pending switch already staged for task %s", ErrConflict, p.TaskID)
		}

		st.ActiveRunID = p.RunID
		st.ActivePhase = RolloverPhaseSealing
		st.ActiveAttemptID = ""
		st.PendingSettlement = nil
		st.CancelIntentKind = ""
		st.CancelSteerInputID = ""

		covFromSeq, covToSeq, covFromMs, covToMs := computeRolloverCoveredRangeTx(ctx, tx, p.TaskID, 0)
		evSeal, err := emitSessionRolloverEventTx(ctx, tx, projectID, p.TaskID, "", protocol.SessionRolloverEventPayload{
			RunID:          p.RunID,
			Trigger:        p.Trigger,
			Status:         protocol.RolloverStatusSealing,
			Generation:     p.TargetGeneration,
			NodeID:         p.TargetNodeID,
			UsedBefore:     p.UsedBefore,
			CoveredFromSeq: covFromSeq,
			CoveredToSeq:   covToSeq,
			CoveredFromMs:  covFromMs,
			CoveredToMs:    covToMs,
		}, now)
		if err != nil {
			return err
		}
		res.Events = append(res.Events, evSeal)

		if p.CreateWarmAttempt {
			wt := strings.TrimSpace(p.WorktreePath)
			baseSHA := ""
			if wt == "" {
				wt, baseSHA = lookupTaskWorktreeForRouteTx(ctx, tx, p.TaskID, p.MachineID, p.LocationID, p.PartID, p.Isolation)
			} else {
				baseSHA = lookupWorktreeBaseSHATx(ctx, tx, p.TaskID, p.MachineID, wt)
			}
			tp := map[string]any{
				"prompt":               p.SealPrompt,
				"rolloverRunId":        p.RunID,
				"rolloverTrigger":      string(p.Trigger),
				"rolloverTargetGen":    p.TargetGeneration,
				"rolloverTargetNodeId": p.TargetNodeID,
				"rolloverUserHint":     p.UserHint,
			}
			// Preserve agy's active thought_level during warm :seal: changing thought_level
			// switches the underlying Gemini model ID and invalidates the prefix KV cache.
			if p.Adapter != protocol.AdapterAgy {
				tp["temporaryThoughtLevel"] = "low"
			}
			if expSID := strings.TrimSpace(p.ExpectedProviderSessionID); expSID != "" {
				tp["rolloverExpectedProviderSessionId"] = expSID
			}
			if p.UsedBefore != nil {
				tp["rolloverUsedBefore"] = *p.UsedBefore
			}
			if p.ExplicitFullPermission || protocol.IsAgyYoloMode(p.Adapter, p.DesiredConfig["mode"]) {
				tp["explicitFullPermission"] = true
			}
			att, evAtt, err := createAttemptInTx(ctx, tx, createAttemptTxParams{
				TaskID:           p.TaskID,
				ProjectID:        projectID,
				MachineID:        p.MachineID,
				Adapter:          p.Adapter,
				PartID:           p.PartID,
				LocationID:       p.LocationID,
				Isolation:        p.Isolation,
				TriggerKind:      protocol.TriggerRolloverSeal,
				TriggerPayload:   tp,
				Prompt:           p.SealPrompt,
				WorktreePath:     wt,
				BaseSHA:          baseSHA,
				InputDeliveryID:  strings.TrimSpace(latestDlv.String),
				DesiredConfig:    p.DesiredConfig,
				Anchor:           p.Anchor,
				AnchorCapability: p.AnchorCapability,
				ForceNewSession:  false,
				LeaseTTLMs:       p.LeaseTTLMs,
				ActorKind:        protocol.ActorSystem,
				ActorID:          "rollover",
				Now:              now,
			})
			if err != nil {
				return err
			}
			st.ActiveAttemptID = att.AttemptID
			res.Attempt = &att
			res.Events = append(res.Events, evAtt)
		}

		if err := saveTaskRolloverStateTx(ctx, tx, st, now); err != nil {
			return err
		}
		res.State = st
		return nil
	})
	return res, err
}

// CommitColdRolloverSealParams configures a single-transaction attempt-less cold seal
// (eliminating the Begin -> Commit orphan-recovery race window; P1 #4).
type CommitColdRolloverSealParams struct {
	TaskID                 string
	Pending                TaskRolloverPendingSwitch
	UsedBefore             *int64
	Reason                 string
	RequireNoPendingSwitch bool
	RequireIdleQueue       bool
}

// CommitColdRolloverSeal atomically verifies task eligibility, idleness, and single-flight
// ownership, persists pendingSwitch, arms pending_queue_drain if queued inputs already exist
// (P0 #3), and emits session.rollover(sealing) + session.rollover(sealed) in ONE write tx.
func (s *Store) CommitColdRolloverSeal(ctx context.Context, p CommitColdRolloverSealParams) ([]protocol.EventRecord, error) {
	var events []protocol.EventRecord
	now := time.Now().UnixMilli()
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		var projectID, prefAdapter string
		var activeAtt sql.NullString
		var archivedAt sql.NullInt64
		err := tx.QueryRowContext(ctx, `
			SELECT project_id, preferred_adapter, active_attempt_id, archived_at
			FROM tasks WHERE task_id = ?
		`, p.TaskID).Scan(&projectID, &prefAdapter, &activeAtt, &archivedAt)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: task %s", ErrNotFound, p.TaskID)
		}
		if err != nil {
			return err
		}
		if archivedAt.Valid {
			return fmt.Errorf("%w: task %s", ErrTaskArchived, p.TaskID)
		}
		if projectID == protocol.PAProjectID ||
			protocol.Adapter(prefAdapter) == protocol.AdapterSSHDeploy ||
			protocol.Adapter(prefAdapter) == protocol.AdapterManual {
			return fmt.Errorf("%w: task %s is not eligible for linear rollover", ErrForbidden, p.TaskID)
		}
		if activeAtt.Valid && activeAtt.String != "" {
			return fmt.Errorf("%w: task %s has active attempt %s", ErrTaskActive, p.TaskID, activeAtt.String)
		}
		if _, err := checkNeedsVerificationTx(ctx, tx, p.TaskID, false, ""); err != nil {
			return err
		}
		var openApprovals int
		if err := tx.QueryRowContext(ctx, `
			SELECT COUNT(*) FROM approvals
			WHERE task_id = ? AND state IN ('pending', 'approved_pending_delivery', 'rejected_pending_delivery')
		`, p.TaskID).Scan(&openApprovals); err != nil {
			return err
		}
		if openApprovals > 0 {
			return fmt.Errorf("%w: task %s has %d open approvals", ErrConflict, p.TaskID, openApprovals)
		}
		var queuedCount int
		if err := tx.QueryRowContext(ctx, `
			SELECT COUNT(*) FROM task_pending_inputs WHERE task_id = ? AND state = 'queued'
		`, p.TaskID).Scan(&queuedCount); err != nil {
			return err
		}
		if p.RequireIdleQueue && queuedCount > 0 {
			return fmt.Errorf("%w: task %s has %d queued inputs", ErrConflict, p.TaskID, queuedCount)
		}

		st, err := loadTaskRolloverStateTx(ctx, tx, p.TaskID)
		if err != nil {
			return err
		}
		if st.ActiveRunID != "" || st.PendingSettlement != nil {
			return fmt.Errorf("%w: rollover run %s already in progress", ErrConflict, st.ActiveRunID)
		}
		if p.RequireNoPendingSwitch && st.PendingSwitch != nil {
			return fmt.Errorf("%w: pending switch already staged for task %s", ErrConflict, p.TaskID)
		}

		st.ActiveRunID = ""
		st.ActivePhase = RolloverPhaseNone
		st.ActiveAttemptID = ""
		st.PendingSettlement = nil
		st.CancelIntentKind = ""
		st.CancelSteerInputID = ""
		covFromSeq, covToSeq, covFromMs, covToMs := computeRolloverCoveredRangeTx(ctx, tx, p.TaskID, 0)
		pCopy := p.Pending
		if pCopy.CoveredFromSeq <= 0 {
			pCopy.CoveredFromSeq = covFromSeq
			pCopy.CoveredToSeq = covToSeq
			pCopy.CoveredFromMs = covFromMs
			pCopy.CoveredToMs = covToMs
		}
		if pCopy.CandidateSpineItem != nil && pCopy.CandidateSpineItem.CoveredFromSeq <= 0 {
			spCopy := *pCopy.CandidateSpineItem
			spCopy.CoveredFromSeq = pCopy.CoveredFromSeq
			spCopy.CoveredToSeq = pCopy.CoveredToSeq
			spCopy.CoveredFromMs = pCopy.CoveredFromMs
			spCopy.CoveredToMs = pCopy.CoveredToMs
			pCopy.CandidateSpineItem = &spCopy
		}
		st.PendingSwitch = &pCopy
		if err := saveTaskRolloverStateTx(ctx, tx, st, now); err != nil {
			return err
		}
		if queuedCount > 0 {
			if _, err := tx.ExecContext(ctx, `
				UPDATE tasks SET pending_queue_drain = 1
				WHERE task_id = ? AND active_attempt_id IS NULL
			`, p.TaskID); err != nil {
				return err
			}
		}

		usedBefore := p.UsedBefore
		if usedBefore == nil && p.Pending.UsedBefore > 0 {
			v := p.Pending.UsedBefore
			usedBefore = &v
		}
		evSealing, err := emitSessionRolloverEventTx(ctx, tx, projectID, p.TaskID, "", protocol.SessionRolloverEventPayload{
			RunID:          pCopy.RunID,
			Trigger:        pCopy.Trigger,
			Status:         protocol.RolloverStatusSealing,
			Generation:     pCopy.TargetGeneration,
			NodeID:         pCopy.TargetNodeID,
			UsedBefore:     usedBefore,
			CoveredFromSeq: pCopy.CoveredFromSeq,
			CoveredToSeq:   pCopy.CoveredToSeq,
			CoveredFromMs:  pCopy.CoveredFromMs,
			CoveredToMs:    pCopy.CoveredToMs,
		}, now)
		if err != nil {
			return err
		}
		var sealTitle, sealSummary string
		var sealTags []string
		if sp := pCopy.CandidateSpineItem; sp != nil {
			sealTitle = firstNonEmptyTrimmed(sp.Title, sp.OneLiner)
			sealTags = protocol.NormalizeNodeTags(sp.Tags, protocol.MaxRolloverNodeTags)
			sealSummary = firstNonEmptyTrimmed(sp.Summary, sp.OneLiner)
		}
		evSealed, err := emitSessionRolloverEventTx(ctx, tx, projectID, p.TaskID, "", protocol.SessionRolloverEventPayload{
			RunID:          pCopy.RunID,
			Trigger:        pCopy.Trigger,
			Status:         protocol.RolloverStatusSealed,
			Generation:     pCopy.TargetGeneration,
			NodeID:         pCopy.TargetNodeID,
			Title:          sealTitle,
			Tags:           sealTags,
			Summary:        sealSummary,
			UsedBefore:     usedBefore,
			Reason:         p.Reason,
			CoveredFromSeq: pCopy.CoveredFromSeq,
			CoveredToSeq:   pCopy.CoveredToSeq,
			CoveredFromMs:  pCopy.CoveredFromMs,
			CoveredToMs:    pCopy.CoveredToMs,
		}, now)
		if err != nil {
			return err
		}
		events = append(events, evSealing, evSealed)
		return nil
	})
	return events, err
}

// CommitRolloverSeal atomically persists the staged pendingSwitch and emits session.rollover(sealed)
// ONLY when task_rollover_state STILL owns pending.RunID in active_phase="sealing" and matching
// active_attempt_id (preventing preempted/cancelled runs from resurrecting via cold fallback).
// Also arms durable pending_queue_drain=1 in the same tx when queued inputs already exist (P0 #3).
func (s *Store) CommitRolloverSeal(
	ctx context.Context,
	taskID string,
	pending TaskRolloverPendingSwitch,
	expectedAttemptID string,
	reason string,
) (protocol.EventRecord, error) {
	var ev protocol.EventRecord
	now := time.Now().UnixMilli()
	expectedAttemptID = strings.TrimSpace(expectedAttemptID)
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		var projectID string
		if err := tx.QueryRowContext(ctx, `SELECT project_id FROM tasks WHERE task_id = ?`, taskID).Scan(&projectID); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("%w: task %s", ErrNotFound, taskID)
			}
			return err
		}
		st, err := loadTaskRolloverStateTx(ctx, tx, taskID)
		if err != nil {
			return err
		}
		if st.ActiveRunID == "" || st.ActiveRunID != pending.RunID || st.ActivePhase != RolloverPhaseSealing {
			return fmt.Errorf("%w: rollover seal run %s is no longer active (active=%q phase=%q)", ErrConflict, pending.RunID, st.ActiveRunID, st.ActivePhase)
		}
		if st.ActiveAttemptID != expectedAttemptID {
			return fmt.Errorf("%w: rollover seal attempt %q does not match active %q", ErrConflict, expectedAttemptID, st.ActiveAttemptID)
		}

		st.ActiveRunID = ""
		st.ActivePhase = RolloverPhaseNone
		st.ActiveAttemptID = ""
		st.PendingSettlement = nil
		st.CancelIntentKind = ""
		st.CancelSteerInputID = ""
		var sealFirstSeq int64
		_ = tx.QueryRowContext(ctx, `
			SELECT COALESCE(MIN(seq), 0)
			FROM events
			WHERE task_id = ? AND kind = ? AND json_extract(payload_json, '$.runId') = ?
		`, taskID, string(protocol.EventSessionRollover), pending.RunID).Scan(&sealFirstSeq)
		covFromSeq, covToSeq, covFromMs, covToMs := computeRolloverCoveredRangeTx(ctx, tx, taskID, sealFirstSeq)
		pCopy := pending
		if pCopy.CoveredFromSeq <= 0 {
			pCopy.CoveredFromSeq = covFromSeq
			pCopy.CoveredToSeq = covToSeq
			pCopy.CoveredFromMs = covFromMs
			pCopy.CoveredToMs = covToMs
		}
		if pCopy.CandidateSpineItem != nil && pCopy.CandidateSpineItem.CoveredFromSeq <= 0 {
			spCopy := *pCopy.CandidateSpineItem
			spCopy.CoveredFromSeq = pCopy.CoveredFromSeq
			spCopy.CoveredToSeq = pCopy.CoveredToSeq
			spCopy.CoveredFromMs = pCopy.CoveredFromMs
			spCopy.CoveredToMs = pCopy.CoveredToMs
			pCopy.CandidateSpineItem = &spCopy
		}
		st.PendingSwitch = &pCopy
		if err := saveTaskRolloverStateTx(ctx, tx, st, now); err != nil {
			return err
		}
		// P0 #3: If user messages already queued while :seal was running, persist pending_queue_drain=1
		// atomically inside this commit tx so a Hub restart before drain still recovers into lazy :renew!
		var queuedCount int
		if err := tx.QueryRowContext(ctx, `
			SELECT COUNT(*) FROM task_pending_inputs WHERE task_id = ? AND state = 'queued'
		`, taskID).Scan(&queuedCount); err != nil {
			return err
		}
		if queuedCount > 0 {
			if _, err := tx.ExecContext(ctx, `
				UPDATE tasks SET pending_queue_drain = 1
				WHERE task_id = ? AND active_attempt_id IS NULL
			`, taskID); err != nil {
				return err
			}
		}
		var usedBefore *int64
		if pending.UsedBefore > 0 {
			v := pending.UsedBefore
			usedBefore = &v
		}
		var sealTitle, sealSummary string
		var sealTags []string
		if sp := pending.CandidateSpineItem; sp != nil {
			sealTitle = firstNonEmptyTrimmed(sp.Title, sp.OneLiner)
			sealTags = protocol.NormalizeNodeTags(sp.Tags, protocol.MaxRolloverNodeTags)
			sealSummary = firstNonEmptyTrimmed(sp.Summary, sp.OneLiner)
		}
		ev, err = emitSessionRolloverEventTx(ctx, tx, projectID, taskID, "", protocol.SessionRolloverEventPayload{
			RunID:          pCopy.RunID,
			Trigger:        pCopy.Trigger,
			Status:         protocol.RolloverStatusSealed,
			Generation:     pCopy.TargetGeneration,
			NodeID:         pCopy.TargetNodeID,
			Title:          sealTitle,
			Tags:           sealTags,
			Summary:        sealSummary,
			UsedBefore:     usedBefore,
			Reason:         reason,
			CoveredFromSeq: pCopy.CoveredFromSeq,
			CoveredToSeq:   pCopy.CoveredToSeq,
			CoveredFromMs:  pCopy.CoveredFromMs,
			CoveredToMs:    pCopy.CoveredToMs,
		}, now)
		return err
	})
	return ev, err
}

// InterruptRolloverRun clears active seal state via strict CAS on (active_run_id, active_attempt_id)
// without arming pendingSwitch and emits session.rollover(interrupted).
// When drainSteerInputID is non-empty, sets pending_queue_drain=1 targeting that steered input;
// when empty (e.g. human Stop), clears pending_queue_drain so queued items are preserved without auto-draining.
func (s *Store) InterruptRolloverRun(
	ctx context.Context,
	taskID, runID, expectedAttemptID string,
	trigger protocol.SessionRolloverTrigger,
	targetGen int,
	targetNodeID string,
	usedBefore *int64,
	reason string,
	drainSteerInputID string,
) (*protocol.EventRecord, error) {
	var emitted *protocol.EventRecord
	now := time.Now().UnixMilli()
	expectedAttemptID = strings.TrimSpace(expectedAttemptID)
	drainSteerInputID = strings.TrimSpace(drainSteerInputID)
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		var projectID string
		if err := tx.QueryRowContext(ctx, `SELECT project_id FROM tasks WHERE task_id = ?`, taskID).Scan(&projectID); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return err
		}
		st, err := loadTaskRolloverStateTx(ctx, tx, taskID)
		if err != nil {
			return err
		}
		if st.ActiveRunID == "" || st.ActiveRunID != runID {
			return nil
		}
		if expectedAttemptID != "" && st.ActiveAttemptID != "" && st.ActiveAttemptID != expectedAttemptID {
			return nil
		}
		st.ActiveRunID = ""
		st.ActivePhase = RolloverPhaseNone
		st.ActiveAttemptID = ""
		st.PendingSettlement = nil
		st.CancelIntentKind = ""
		st.CancelSteerInputID = ""
		if err := saveTaskRolloverStateTx(ctx, tx, st, now); err != nil {
			return err
		}
		if drainSteerInputID != "" {
			if _, err := tx.ExecContext(ctx, `
				UPDATE tasks SET pending_queue_drain = 1, pending_steer_input_id = ?
				WHERE task_id = ? AND active_attempt_id IS NULL
			`, drainSteerInputID, taskID); err != nil {
				return err
			}
		} else {
			if _, err := tx.ExecContext(ctx, `
				UPDATE tasks SET pending_queue_drain = 0, pending_steer_input_id = NULL
				WHERE task_id = ? AND active_attempt_id IS NULL
			`, taskID); err != nil {
				return err
			}
		}
		ev, err := emitSessionRolloverEventTx(ctx, tx, projectID, taskID, "", protocol.SessionRolloverEventPayload{
			RunID:      runID,
			Trigger:    trigger,
			Status:     protocol.RolloverStatusInterrupted,
			Generation: targetGen,
			NodeID:     targetNodeID,
			UsedBefore: usedBefore,
			Reason:     reason,
		}, now)
		if err != nil {
			return err
		}
		emitted = &ev
		return nil
	})
	return emitted, err
}

// FailRolloverSeal clears active seal state via strict CAS and emits session.rollover(failed).
func (s *Store) FailRolloverSeal(
	ctx context.Context,
	taskID, runID, expectedAttemptID string,
	trigger protocol.SessionRolloverTrigger,
	targetGen int,
	targetNodeID string,
	usedBefore *int64,
	reason string,
) (*protocol.EventRecord, error) {
	var emitted *protocol.EventRecord
	now := time.Now().UnixMilli()
	expectedAttemptID = strings.TrimSpace(expectedAttemptID)
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		var projectID string
		if err := tx.QueryRowContext(ctx, `SELECT project_id FROM tasks WHERE task_id = ?`, taskID).Scan(&projectID); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("%w: task %s", ErrNotFound, taskID)
			}
			return err
		}
		st, err := loadTaskRolloverStateTx(ctx, tx, taskID)
		if err != nil {
			return err
		}
		if st.ActiveRunID == "" || st.ActiveRunID != runID || st.ActivePhase != RolloverPhaseSealing {
			return nil
		}
		if expectedAttemptID != "" && st.ActiveAttemptID != "" && st.ActiveAttemptID != expectedAttemptID {
			return nil
		}
		st.ActiveRunID = ""
		st.ActivePhase = RolloverPhaseNone
		st.ActiveAttemptID = ""
		st.PendingSettlement = nil
		st.CancelIntentKind = ""
		st.CancelSteerInputID = ""
		if err := saveTaskRolloverStateTx(ctx, tx, st, now); err != nil {
			return err
		}
		ev, err := emitSessionRolloverEventTx(ctx, tx, projectID, taskID, "", protocol.SessionRolloverEventPayload{
			RunID:      runID,
			Trigger:    trigger,
			Status:     protocol.RolloverStatusFailed,
			Generation: targetGen,
			NodeID:     targetNodeID,
			UsedBefore: usedBefore,
			Reason:     reason,
		}, now)
		if err != nil {
			return err
		}
		emitted = &ev
		return nil
	})
	return emitted, err
}
