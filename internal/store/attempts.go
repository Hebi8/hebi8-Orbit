package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"maps"
	"strings"
	"time"
)

// AttemptRecord extends AttemptView with internal scheduling & lease fields.
type AttemptRecord struct {
	protocol.AttemptView
	InitiatorActorID             string
	WBSessionID                  string
	ProviderSessionID            string
	SessionCWD                   string
	SessionLocked                bool
	SessionLastSyncedAttemptNo int
	PromptDispatched           bool
	InputDeliveryID              string
	PinnedInputDelivery          bool
	TriggerPayloadJSON           string
	DesiredConfig                map[string]string
	RequiredResources            []string
	Anchor                       *protocol.ProjectAnchorConfig
	AnchorCapability             string
	LeaseToken                   string
	LeaseExpiresAt               int64
	LastAckedOutbox              int64
	RunnerInstanceID             string
	ResumeState                  string
	TargetEnv                    string
	DeployPhase                  string
	CancelRequested              bool
	CancelReasonKind             string
	SteerInputID                 string
	Hebi8InboxAckJSON            string
}

type storedAttemptAnchor struct {
	Capability string                        `json:"capability,omitempty"`
	Anchor     *protocol.ProjectAnchorConfig `json:"anchor,omitempty"`
}

// AgentSessionRecord stores an underlying ACP session row.
type AgentSessionRecord struct {
	WBSessionID         string
	TaskID              string
	ProjectID           string
	MachineID           string
	Adapter             protocol.SessionAdapter
	ProviderSessionID   string
	CWD                 string
	DesiredConfigJSON   string
	RuntimeState        protocol.SessionRuntimeState
	Locked              bool
	LastSyncedAttemptNo int
	LastActivityAt      int64
	CreatedAt           int64
}

// CreateNextAttemptParams configures creating a subsequent Attempt for an existing Task.
type CreateNextAttemptParams struct {
	TaskID            string
	MachineID         string
	Adapter           protocol.Adapter
	PartID            string
	LocationID        string
	Isolation         protocol.LocationIsolation
	RouteExplicit     bool
	TriggerKind       protocol.TriggerKind
	TriggerPayload    map[string]any
	Prompt            string
	WorktreePath      string
	BaseSHA           string
	InputDeliveryID   string
	DesiredConfig     map[string]string
	RequiredResources []string
	Anchor            *protocol.ProjectAnchorConfig
	AnchorCapability  string
	ForceNewSession   bool
	VerifiedSite      bool
	VerifiedAttemptID string
	LeaseTTLMs        int64
	ActorKind         protocol.ActorKind
	ActorID           string
	InputProvenance   protocol.InputProvenanceKind
}

// checkNeedsVerificationTx enforces B11 across ALL continuation entry points.
// If the task's most recent attempt ended in needs_verification, callers MUST provide
// verifiedSite=true (and, if verifiedAttemptID is non-empty, it must match that attempt).
func checkNeedsVerificationTx(ctx context.Context, tx *sql.Tx, taskID string, verifiedSite bool, verifiedAttemptID string) (*AttemptRecord, error) {
	var lastAttemptID string
	err := tx.QueryRowContext(ctx, `
		SELECT attempt_id FROM attempts
		WHERE task_id = ? AND trigger_kind NOT IN ('rollover_seal', 'rollover_renew')
		  AND COALESCE(cancel_reason_kind, '') != 'prewarm_release'
		ORDER BY attempt_no DESC LIMIT 1
	`, taskID).Scan(&lastAttemptID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	lastAtt, err := loadAttemptRecordTx(ctx, tx, lastAttemptID)
	if err != nil {
		return nil, err
	}
	if lastAtt.State == protocol.AttemptNeedsVerification {
		if !verifiedSite {
			return &lastAtt, fmt.Errorf("%w: previous attempt %s is in needs_verification; pass verifiedSite=true after inspecting state", ErrVerificationRequired, lastAtt.AttemptID)
		}
		if id := strings.TrimSpace(verifiedAttemptID); id != "" && id != lastAtt.AttemptID {
			return &lastAtt, fmt.Errorf("%w: verifiedAttemptId %q does not match needs_verification attempt %q", ErrVerificationRequired, verifiedAttemptID, lastAtt.AttemptID)
		}
	}
	return &lastAtt, nil
}

// CreateNextAttempt atomically starts a new Attempt for an idle Task.
// Rejects with ErrConflict if an active attempt already exists, or ErrVerificationRequired
// when continuing after a needs_verification attempt without verifiedSite=true.
func (s *Store) CreateNextAttempt(ctx context.Context, p CreateNextAttemptParams) (protocol.TaskSummary, AttemptRecord, []protocol.EventRecord, error) {
	var task protocol.TaskSummary
	var att AttemptRecord
	var events []protocol.EventRecord
	now := time.Now().UnixMilli()
	if p.LeaseTTLMs <= 0 {
		p.LeaseTTLMs = 45000
	}
	if p.ActorKind == "" {
		p.ActorKind = protocol.ActorHuman
	}
	if p.ActorID == "" {
		p.ActorID = string(p.ActorKind)
	}

	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		var projectID, taskGoal, taskStateStr string
		var activeAttID, latestDlvID, desiredCfgJSON, reqResJSON, waitingReason sql.NullString
		var archivedAt sql.NullInt64
		var prefAdapter string
		err := tx.QueryRowContext(ctx, `
			SELECT project_id, state, waiting_reason, goal, active_attempt_id, latest_delivery_id, preferred_adapter, desired_config_json, required_resources, archived_at
			FROM tasks WHERE task_id = ?
		`, p.TaskID).Scan(&projectID, &taskStateStr, &waitingReason, &taskGoal, &activeAttID, &latestDlvID, &prefAdapter, &desiredCfgJSON, &reqResJSON, &archivedAt)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: task %s", ErrNotFound, p.TaskID)
		}
		if err != nil {
			return err
		}
		if archivedAt.Valid {
			return fmt.Errorf("%w: task %s", ErrTaskArchived, p.TaskID)
		}
		if activeAttID.Valid && activeAttID.String != "" {
			return fmt.Errorf("%w: task %s already has active attempt %s", ErrConflict, p.TaskID, activeAttID.String)
		}
		if protocol.TaskState(taskStateStr) == protocol.TaskStateQueued {
			if waitingPipe, wErr := hasActiveIncomingPipelineEdgeTx(ctx, tx, p.TaskID); wErr != nil {
				return wErr
			} else if waitingPipe {
				return fmt.Errorf("%w: task %s is waiting on an active predecessor pipeline task", ErrConflict, p.TaskID)
			}
		}
		if p.TriggerKind == protocol.TriggerVoicePrewarm {
			var queuedCount int
			if err := tx.QueryRowContext(ctx, `
				SELECT COUNT(*) FROM task_pending_inputs
				WHERE task_id = ? AND state = 'queued'
			`, p.TaskID).Scan(&queuedCount); err != nil {
				return err
			}
			if queuedCount > 0 {
				return fmt.Errorf("%w: task %s has queued pending inputs", ErrConflict, p.TaskID)
			}
		}

		// B11: Unified needs_verification gate across ALL continuation entry points
		lastAtt, err := checkNeedsVerificationTx(ctx, tx, p.TaskID, p.VerifiedSite, p.VerifiedAttemptID)
		if err != nil {
			return err
		}

		adapter := p.Adapter
		if adapter == "" {
			adapter = protocol.Adapter(prefAdapter)
		}
		desiredCfg := maps.Clone(p.DesiredConfig)
		if len(desiredCfg) == 0 && desiredCfgJSON.Valid {
			desiredCfg = map[string]string{}
			_ = json.Unmarshal([]byte(desiredCfgJSON.String), &desiredCfg)
			if protocol.IsFullBypassMode(desiredCfg["mode"]) {
				if protocol.Adapter(prefAdapter) == protocol.AdapterAgy && protocol.IsAgyYoloMode(adapter, desiredCfg["mode"]) {
					desiredCfg["mode"] = "yolo"
				} else {
					delete(desiredCfg, "mode")
				}
			}
		} else if protocol.IsAgyYoloMode(adapter, desiredCfg["mode"]) {
			desiredCfg["mode"] = "yolo"
		}
		reqResources := p.RequiredResources
		if reqResources == nil {
			reqResources = []string{}
			if reqResJSON.Valid && reqResJSON.String != "" {
				_ = json.Unmarshal([]byte(reqResJSON.String), &reqResources)
			}
		}
		inputDeliveryID := strings.TrimSpace(p.InputDeliveryID)
		if inputDeliveryID == "" && p.TriggerKind == protocol.TriggerRetry && lastAtt != nil && lastAtt.PinnedInputDelivery {
			inputDeliveryID = lastAtt.InputDeliveryID
		}
		pinned := inputDeliveryID != ""
		if inputDeliveryID == "" && latestDlvID.Valid {
			inputDeliveryID = latestDlvID.String
		}

		prompt := p.Prompt
		triggerPayload := cloneMap(p.TriggerPayload)
		if p.TriggerKind == protocol.TriggerVoicePrewarm {
			if triggerPayload == nil {
				triggerPayload = map[string]any{}
			}
			triggerPayload["prewarmPrevTaskState"] = taskStateStr
			if waitingReason.Valid && strings.TrimSpace(waitingReason.String) != "" {
				triggerPayload["prewarmPrevWaitingReason"] = strings.TrimSpace(waitingReason.String)
			}
		}
		if protocol.IsAgyYoloMode(adapter, desiredCfg["mode"]) {
			triggerPayload["explicitFullPermission"] = true
		}
		if lastAtt != nil && p.TriggerKind == protocol.TriggerRetry && lastAtt.TriggerPayloadJSON != "" {
			var prevPayload map[string]any
			if err := json.Unmarshal([]byte(lastAtt.TriggerPayloadJSON), &prevPayload); err == nil {
				if strings.TrimSpace(prompt) == "" {
					if prevPrompt, ok := prevPayload["prompt"].(string); ok && strings.TrimSpace(prevPrompt) != "" {
						prompt = prevPrompt
					}
				}
				if _, ok := triggerPayload["annotationIds"]; !ok {
					if prevAnns, ok := prevPayload["annotationIds"]; ok {
						triggerPayload["annotationIds"] = prevAnns
					}
				}
				if _, ok := triggerPayload["attachments"]; !ok {
					if prevAtts, ok := prevPayload["attachments"]; ok {
						triggerPayload["attachments"] = prevAtts
					}
				}
			}
		}
		if p.TriggerKind == protocol.TriggerRetry {
			if strings.TrimSpace(prompt) == "" && len(extractPromptAttachmentsFromMap(triggerPayload)) == 0 {
				prompt = taskGoal
			}
			if note := stringField(triggerPayload, "note"); note != "" && !strings.Contains(prompt, note) {
				if strings.TrimSpace(prompt) == "" {
					prompt = "重试补充说明: " + note
				} else {
					prompt = prompt + "\n\n重试补充说明: " + note
				}
			}
			triggerPayload["prompt"] = prompt
		}
		if lastAtt != nil && lastAtt.State == protocol.AttemptNeedsVerification {
			triggerPayload["verifiedAttemptId"] = lastAtt.AttemptID
		}

		// Resolve any previous blocked inbox card for the last attempt when retrying/continuing
		if lastAtt != nil && p.TriggerKind != protocol.TriggerVoicePrewarm {
			_, _ = tx.ExecContext(ctx, `
				UPDATE inbox_items SET state = 'resolved', resolved_at = ?, updated_at = ?
				WHERE inbox_id = ? AND state = 'open'
			`, now, now, "inb:blk:"+lastAtt.AttemptID)
		}
		if p.ActorKind == protocol.ActorHuman {
			if _, err := tx.ExecContext(ctx, `
				UPDATE tasks SET auto_hop_count = 0, bg_wake_jobs_json = '[]', trace_id = ? WHERE task_id = ?
			`, newTraceID(), p.TaskID); err != nil {
				return err
			}
		}

		createdAtt, evAtt, err := createAttemptInTx(ctx, tx, createAttemptTxParams{
			TaskID:            p.TaskID,
			ProjectID:         projectID,
			MachineID:         p.MachineID,
			Adapter:           adapter,
			PartID:            p.PartID,
			LocationID:        p.LocationID,
			Isolation:         p.Isolation,
			TriggerKind:       p.TriggerKind,
			TriggerPayload:    triggerPayload,
			Prompt:            prompt,
			WorktreePath:      p.WorktreePath,
			BaseSHA:           p.BaseSHA,
			InputDeliveryID:   inputDeliveryID,
			PinInputDelivery:  pinned,
			DesiredConfig:     desiredCfg,
			RequiredResources: reqResources,
			Anchor:            p.Anchor,
			AnchorCapability:  p.AnchorCapability,
			ForceNewSession:   p.ForceNewSession,
			LeaseTTLMs:        p.LeaseTTLMs,
			ActorKind:         p.ActorKind,
			ActorID:           p.ActorID,
			Now:               now,
		})
		if err != nil {
			return err
		}

		if lastAtt != nil && p.TriggerKind == protocol.TriggerRetry {
			if _, err := tx.ExecContext(ctx, `
				UPDATE task_review_gates
				SET revise_attempt_id = ?, updated_at = ?
				WHERE worker_task_id = ? AND state = 'revising' AND revise_input_id = '' AND revise_attempt_id = ?
			`, createdAtt.AttemptID, now, p.TaskID, lastAtt.AttemptID); err != nil {
				return fmt.Errorf("rebind review gate revision attempt on retry: %w", err)
			}
		}

		// B11: Never leave queued annotations stranded on a terminal needs_verification attempt.
		// On retry, carry them forward onto the new attempt; on other continuations, release them back to open.
		if lastAtt != nil && lastAtt.State == protocol.AttemptNeedsVerification {
			if err := resetParentChildNotificationBackoffTx(ctx, tx, p.TaskID); err != nil {
				return err
			}
			if p.TriggerKind == protocol.TriggerRetry {
				if _, err := tx.ExecContext(ctx, `
					UPDATE annotations SET triggered_attempt_id = ?
					WHERE triggered_attempt_id = ? AND status = 'queued'
				`, createdAtt.AttemptID, lastAtt.AttemptID); err != nil {
					return err
				}
			} else {
				if err := releaseQueuedAnnotationsTx(ctx, tx, lastAtt.AttemptID); err != nil {
					return err
				}
			}
		}

		att = createdAtt
		events = append(events, evAtt)
		if p.ActorKind == protocol.ActorHuman && !p.TriggerKind.IsInternalRollover() {
			if err := upsertHumanParticipatedTaskTx(ctx, tx, p.TaskID, now); err != nil {
				return err
			}
			if err := advanceHumanAckSeqTx(ctx, tx, p.TaskID, evAtt.Seq); err != nil {
				return err
			}
		}
		if strings.TrimSpace(prompt) != "" && p.TriggerKind != protocol.TriggerRetry && !p.TriggerKind.IsInternalRollover() {
			nextProv := p.InputProvenance
			if !nextProv.IsValid() {
				nextProv = InferInputProvenance(p.ActorKind, p.ActorID, p.TriggerKind, triggerPayload, false, false, false, false)
			}
			rec, rErr := recordContextInputTx(ctx, tx, recordContextInputTxParams{
				TaskID:     p.TaskID,
				AttemptID:  createdAtt.AttemptID,
				ActorKind:  p.ActorKind,
				ActorID:    p.ActorID,
				Provenance: nextProv,
				RawBody:    prompt,
				CreatedAt:  now,
			})
			if rErr != nil {
				return rErr
			}
			if p.ActorKind == protocol.ActorHuman && nextProv.IsTrustedHuman() && rec.HasVerifiedHuman {
				if _, pErr := promoteWorkerToInteractiveTx(ctx, tx, p.TaskID, rec.InputID, now); pErr != nil {
					return pErr
				}
			}
		}

		task, err = loadTaskSummaryTx(ctx, tx, p.TaskID)
		return err
	})
	return task, att, events, err
}

type createAttemptTxParams struct {
	TaskID            string
	ProjectID         string
	MachineID         string
	Adapter           protocol.Adapter
	PartID            string
	LocationID        string
	Isolation         protocol.LocationIsolation
	RouteExplicit     bool
	TriggerKind       protocol.TriggerKind
	TriggerPayload    map[string]any
	Prompt            string
	WorktreePath      string
	BaseSHA           string
	InputDeliveryID   string
	PinInputDelivery  bool
	DesiredConfig     map[string]string
	RequiredResources []string
	Anchor            *protocol.ProjectAnchorConfig
	AnchorCapability  string
	ForceNewSession   bool
	LeaseTTLMs        int64
	ActorKind         protocol.ActorKind
	ActorID           string
	Now               int64
}

func createAttemptInTx(ctx context.Context, tx *sql.Tx, p createAttemptTxParams) (AttemptRecord, protocol.EventRecord, error) {
	if p.Now == 0 {
		p.Now = time.Now().UnixMilli()
	}
	if p.LeaseTTLMs <= 0 {
		p.LeaseTTLMs = 45000
	}
	if p.DesiredConfig == nil {
		p.DesiredConfig = map[string]string{}
	}
	if p.TriggerPayload == nil {
		p.TriggerPayload = map[string]any{}
	}
	if _, ok := p.TriggerPayload["initiatorActorKind"]; !ok && p.ActorKind != "" {
		p.TriggerPayload["initiatorActorKind"] = string(p.ActorKind)
	}
	if _, ok := p.TriggerPayload["initiatorActorId"]; !ok && strings.TrimSpace(p.ActorID) != "" {
		p.TriggerPayload["initiatorActorId"] = strings.TrimSpace(p.ActorID)
	}
	if p.Prompt != "" {
		if _, ok := p.TriggerPayload["prompt"]; !ok {
			p.TriggerPayload["prompt"] = p.Prompt
		}
	}

	// Enforce active child quota uniformly across ALL attempt creation & reactivation paths
	// (CreateTask, follow-up, retry, queue dispatch, annotation dispatch).
	var taskParentID, taskDelegatedByAttID, taskCreatedBy, taskGoal sql.NullString
	var humanSubInt int
	if err := tx.QueryRowContext(ctx, `
		SELECT t.parent_task_id, t.delegated_by_attempt_id, t.created_by, t.goal,
		       COALESCE(h.human_subscribed, 0)
		FROM tasks t
		LEFT JOIN human_participated_tasks h ON h.task_id = t.task_id AND h.active = 1
		WHERE t.task_id = ?
	`, p.TaskID).Scan(&taskParentID, &taskDelegatedByAttID, &taskCreatedBy, &taskGoal, &humanSubInt); err != nil {
		return AttemptRecord{}, protocol.EventRecord{}, err
	}
	if taskParentID.Valid && strings.TrimSpace(taskParentID.String) != "" {
		if err := checkActiveChildLimitTx(ctx, tx, strings.TrimSpace(taskParentID.String), p.TaskID); err != nil {
			return AttemptRecord{}, protocol.EventRecord{}, err
		}
	}

	machineID := p.MachineID
	if machineID == "" {
		err := tx.QueryRowContext(ctx, `
			SELECT machine_id FROM machines
			ORDER BY CASE WHEN transport_mode = 'local_ws' THEN 0 ELSE 1 END, machine_id ASC
			LIMIT 1
		`).Scan(&machineID)
		if errors.Is(err, sql.ErrNoRows) {
			machineID = "hub-node"
			_, err = tx.ExecContext(ctx, `
				INSERT INTO machines (machine_id, transport_mode, status, capabilities_json, resources_json, last_seen_at, updated_at)
				VALUES (?, 'local_ws', 'online', '["primary-dev"]', '{}', ?, ?)
			`, machineID, p.Now, p.Now)
			if err != nil {
				return AttemptRecord{}, protocol.EventRecord{}, err
			}
		} else if err != nil {
			return AttemptRecord{}, protocol.EventRecord{}, err
		}
	}

	var nextAttemptNo int
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(attempt_no), 0) + 1 FROM attempts WHERE task_id = ?`, p.TaskID).Scan(&nextAttemptNo); err != nil {
		return AttemptRecord{}, protocol.EventRecord{}, err
	}
	if nextAttemptNo > 1 && !p.TriggerKind.IsInternalRollover() {
		if _, err := tx.ExecContext(ctx, `
			UPDATE attempts
			SET error_code = 'RUNNER_LEASE_LOST',
			    wave2_settled = 1
			WHERE task_id = ? AND attempt_no < ?
			  AND state = 'expired' AND error_code = ?
		`, p.TaskID, nextAttemptNo, provisionalExpiredErrorCode); err != nil {
			return AttemptRecord{}, protocol.EventRecord{}, fmt.Errorf("retire superseded provisional expiry on %s: %w", p.TaskID, err)
		}
	}

	// Capture explicit user session reset (fork_new_session) BEFORE checking Hebi8 pending fold opening,
	// so an explicit reset never inherits a stale pending fold opening and advances both attempt & event reset floors.
	wasExplicitReset := p.ForceNewSession &&
		int64Field(p.TriggerPayload, "hebi8OpeningGeneration") == 0

	// Atomically consult Hebi8 Fold-Rollover generation state inside this SAME BEGIN IMMEDIATE tx:
	// ensures no concurrent follow-up/retry/queue-drain can ever reuse a pre-fold session or miss the opening!
	// Leading '/' slash commands (e.g. /compact) MUST NOT trigger or consume the pending fold opening.
	// Explicit resets (fork_new_session) clear any pending fold opening rather than injecting pre-reset history.
	isSlashPrompt := strings.HasPrefix(strings.TrimSpace(p.Prompt), "/")
	if p.ProjectID == protocol.PAProjectID && p.TriggerKind != protocol.TriggerVoicePrewarm && (wasExplicitReset || !isSlashPrompt) {
		if isMain, mErr := isHebi8MainTaskTx(ctx, tx, p.TaskID); mErr != nil {
			return AttemptRecord{}, protocol.EventRecord{}, mErr
		} else if isMain {
			st, stErr := loadHebi8RolloverStateTx(ctx, tx)
			if stErr != nil {
				return AttemptRecord{}, protocol.EventRecord{}, stErr
			}
			if wasExplicitReset {
				if st.PendingOpeningGen > 0 {
					st.PendingOpeningGen = 0
					if err := saveHebi8RolloverStateTx(ctx, tx, st, p.Now); err != nil {
						return AttemptRecord{}, protocol.EventRecord{}, err
					}
				}
			} else if st.Generation > 0 && st.PendingOpeningGen == st.Generation && nextAttemptNo > st.LastFoldedAttemptNo {
				rows, err := tx.QueryContext(ctx, `
					SELECT trigger_payload_json FROM attempts
					WHERE task_id = ? AND attempt_no > ? AND state = 'succeeded'
				`, p.TaskID, st.LastFoldedAttemptNo)
				if err != nil {
					return AttemptRecord{}, protocol.EventRecord{}, err
				}
				openingDelivered := false
				for rows.Next() {
					var tpJSON string
					if err := rows.Scan(&tpJSON); err != nil {
						rows.Close()
						return AttemptRecord{}, protocol.EventRecord{}, err
					}
					var tp map[string]any
					_ = json.Unmarshal([]byte(tpJSON), &tp)
					if gen, ok := tp["hebi8OpeningGeneration"].(float64); ok && int64(gen) == st.Generation {
						openingDelivered = true
						break
					}
					if _, hasGen := tp["hebi8OpeningGeneration"]; !hasGen {
						if pr := strings.TrimSpace(extractFullPromptText(tpJSON)); pr != "" && !strings.HasPrefix(pr, "/") {
							openingDelivered = true
							break
						}
					}
				}
				if err := rows.Err(); err != nil {
					rows.Close()
					return AttemptRecord{}, protocol.EventRecord{}, err
				}
				rows.Close()
				if openingDelivered {
					st.PendingOpeningGen = 0
					if err := saveHebi8RolloverStateTx(ctx, tx, st, p.Now); err != nil {
						return AttemptRecord{}, protocol.EventRecord{}, err
					}
				} else {
					p.ForceNewSession = true
					p.TriggerPayload["hebi8OpeningGeneration"] = st.Generation
					p.TriggerPayload["hebi8LastFoldedAttemptNo"] = st.LastFoldedAttemptNo
				}
			}
		}
	}

	cfgBytes, err := json.Marshal(p.DesiredConfig)
	if err != nil {
		return AttemptRecord{}, protocol.EventRecord{}, err
	}
	reqResources := p.RequiredResources
	if reqResources == nil {
		var taskReqJSON sql.NullString
		_ = tx.QueryRowContext(ctx, `SELECT required_resources FROM tasks WHERE task_id = ?`, p.TaskID).Scan(&taskReqJSON)
		reqResources = []string{}
		if taskReqJSON.Valid && taskReqJSON.String != "" {
			_ = json.Unmarshal([]byte(taskReqJSON.String), &reqResources)
		}
	}
	reqResBytes, err := json.Marshal(reqResources)
	if err != nil {
		return AttemptRecord{}, protocol.EventRecord{}, err
	}
	var anchorVal any
	if p.Anchor != nil || p.AnchorCapability != "" {
		ab, err := json.Marshal(storedAttemptAnchor{
			Capability: p.AnchorCapability,
			Anchor:     p.Anchor,
		})
		if err != nil {
			return AttemptRecord{}, protocol.EventRecord{}, err
		}
		anchorVal = string(ab)
	}
	if !p.RouteExplicit && (strings.TrimSpace(p.PartID) == "" || strings.TrimSpace(p.LocationID) == "" || p.Isolation == "") {
		var prevMachine, prevPart, prevLoc, prevIso sql.NullString
		_ = tx.QueryRowContext(ctx, `
			SELECT machine_id, part_id, location_id, isolation
			FROM attempts
			WHERE task_id = ?
			ORDER BY attempt_no DESC
			LIMIT 1
		`, p.TaskID).Scan(&prevMachine, &prevPart, &prevLoc, &prevIso)
		// Only inherit prior location/part/isolation when staying on the same machine.
		sameMachine := !prevMachine.Valid || prevMachine.String == "" || prevMachine.String == machineID
		if sameMachine {
			if strings.TrimSpace(p.PartID) == "" && prevPart.Valid {
				p.PartID = prevPart.String
			}
			if strings.TrimSpace(p.LocationID) == "" && prevLoc.Valid {
				p.LocationID = prevLoc.String
			}
			if p.Isolation == "" && prevIso.Valid && prevIso.String != "" {
				p.Isolation = protocol.LocationIsolation(prevIso.String)
			}
		}
	}

	// When forcing a new provider session (e.g. explicit reset or Hebi8 fold), preserve the prior
	// worktree/CWD strictly within the same (machine, location, part) when requested and atomically
	// lock & clear provider_session_id on all prior agent_sessions for this task so stale resume IDs
	// can never pull back to an old ACP session (Lody Hard Trap #1).
	if p.ForceNewSession {
		if boolField(p.TriggerPayload, "preserveWorktree") {
			if strings.TrimSpace(p.WorktreePath) == "" {
				wt, base := lookupTaskWorktreeForRouteTx(ctx, tx, p.TaskID, machineID, p.LocationID, p.PartID, p.Isolation)
				p.WorktreePath = wt
				if strings.TrimSpace(p.BaseSHA) == "" && base != "" {
					p.BaseSHA = base
				}
			} else if strings.TrimSpace(p.BaseSHA) == "" {
				p.BaseSHA = lookupWorktreeBaseSHATx(ctx, tx, p.TaskID, machineID, p.WorktreePath)
			}
			if strings.TrimSpace(p.WorktreePath) == "" {
				delete(p.TriggerPayload, "preserveWorktree")
			}
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE agent_sessions
			SET locked = 1, runtime_state = 'dead', provider_session_id = NULL,
			    closed_at = COALESCE(closed_at, ?), last_activity_at = ?
			WHERE task_id = ? AND (locked = 0 OR runtime_state != 'dead' OR provider_session_id IS NOT NULL)
		`, p.Now, p.Now, p.TaskID); err != nil {
			return AttemptRecord{}, protocol.EventRecord{}, fmt.Errorf("lock prior agent_sessions for force new session: %w", err)
		}
		// Advance tasks.delta_floor_attempt_no & delta_floor_event_seq ONLY on an explicit user session reset
		// (fork_new_session), NOT on continuity-preserving fresh-session transitions (Hebi8 fold opening).
		// Covers idle task-level decisions recorded between attempts!
		if wasExplicitReset {
			p.TriggerPayload["forceNewProviderSession"] = true
			var maxPrevAttemptNo int
			if qErr := tx.QueryRowContext(ctx, `
				SELECT COALESCE(MAX(attempt_no), 0)
				FROM attempts
				WHERE task_id = ?
			`, p.TaskID).Scan(&maxPrevAttemptNo); qErr != nil {
				return AttemptRecord{}, protocol.EventRecord{}, fmt.Errorf("query max attempt_no for delta floor: %w", qErr)
			}
			var maxPrevEventSeq int64
			if qErr := tx.QueryRowContext(ctx, `
				SELECT COALESCE(MAX(seq), 0)
				FROM events
				WHERE task_id = ?
			`, p.TaskID).Scan(&maxPrevEventSeq); qErr != nil {
				return AttemptRecord{}, protocol.EventRecord{}, fmt.Errorf("query max event seq for delta floor: %w", qErr)
			}
			if maxPrevAttemptNo > 0 || maxPrevEventSeq > 0 {
				if _, err := tx.ExecContext(ctx, `
					UPDATE tasks
					SET delta_floor_attempt_no = MAX(delta_floor_attempt_no, ?),
					    delta_floor_event_seq = MAX(delta_floor_event_seq, ?)
					WHERE task_id = ?
				`, maxPrevAttemptNo, maxPrevEventSeq, p.TaskID); err != nil {
					return AttemptRecord{}, protocol.EventRecord{}, fmt.Errorf("advance tasks delta floor: %w", err)
				}
			}
		}
	}

	payloadBytes, err := json.Marshal(p.TriggerPayload)
	if err != nil {
		return AttemptRecord{}, protocol.EventRecord{}, err
	}

	// Resolve or create wb_session_id for ACP adapters
	var wbSessionVal any
	var wbSessionID string
	var providerSessionID string
	var sessionCWD string
	var sessionLastSynced int
	var sessionResetReason protocol.SessionResetReason
	if protocol.SessionAdapter(p.Adapter).IsValid() {
		var prevMachine, prevAdapter, prevWT, prevPart, prevLoc, prevIso string
		var hadPriorSessionTurn bool
		if nextAttemptNo > 1 && p.TriggerKind != protocol.TriggerRolloverSeal {
			qErr := tx.QueryRowContext(ctx, fmt.Sprintf(`
				SELECT a.machine_id, a.adapter, COALESCE(a.worktree_path, ''),
				       COALESCE(a.part_id, ''), COALESCE(a.location_id, ''), COALESCE(a.isolation, '')
				FROM attempts a
				WHERE a.task_id = ?
				  AND a.trigger_kind NOT IN ('rollover_seal', 'manual_import')
				  AND a.adapter IN (%s)
				  AND (a.prompt_dispatched = 1 OR a.state IN ('succeeded', 'running', 'swarm_monitoring', 'waiting_approval'))
				ORDER BY a.attempt_no DESC LIMIT 1
			`, protocol.SQLInClause(protocol.AllSessionAdapters)), p.TaskID).Scan(&prevMachine, &prevAdapter, &prevWT, &prevPart, &prevLoc, &prevIso)
			hadPriorSessionTurn = qErr == nil
		}
		reused := false
		var priorCWDMismatch bool
		if !p.ForceNewSession {
			var sid, cwd, rstate string
			var provSID sql.NullString
			var locked, lastSynced int
			err := tx.QueryRowContext(ctx, `
				SELECT s.wb_session_id, s.provider_session_id, s.cwd, s.runtime_state, s.locked, s.last_synced_attempt_no
				FROM agent_sessions s
				JOIN attempts a ON a.attempt_id = (
					SELECT attempt_id FROM attempts
					WHERE task_id = s.task_id AND wb_session_id = s.wb_session_id
					ORDER BY attempt_no DESC LIMIT 1
				)
				WHERE s.task_id = ? AND s.machine_id = ? AND s.adapter = ?
				  AND (? = '' OR COALESCE(a.location_id, '') IN ('', ?))
				  AND (? = '' OR COALESCE(a.part_id, '') IN ('', ?))
				  AND (? = '' OR COALESCE(a.isolation, '') IN ('', ?))
				ORDER BY s.created_at DESC, s.rowid DESC LIMIT 1
			`, p.TaskID, machineID, string(p.Adapter), p.LocationID, p.LocationID, p.PartID, p.PartID, p.Isolation, p.Isolation).Scan(&sid, &provSID, &cwd, &rstate, &locked, &lastSynced)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return AttemptRecord{}, protocol.EventRecord{}, fmt.Errorf("resolve prior session: %w", err)
			}
			if err == nil && locked == 0 && rstate != string(protocol.SessionDead) {
				if p.WorktreePath == "" || cwd == p.WorktreePath {
					wbSessionID = sid
					if provSID.Valid {
						providerSessionID = provSID.String
					}
					sessionCWD = cwd
					sessionLastSynced = lastSynced
					reused = true
				} else if cwd != "" && p.WorktreePath != "" {
					priorCWDMismatch = true
				}
			}
		}
		if !reused {
			if !p.ForceNewSession && strings.TrimSpace(p.WorktreePath) == "" && !protocol.IsVirtualProjectID(p.ProjectID) {
				var lastState, lastDisp string
				if qErr := tx.QueryRowContext(ctx, `
					SELECT state, COALESCE(execution_disposition, '')
					FROM attempts
					WHERE task_id = ? AND trigger_kind NOT IN ('rollover_seal', 'rollover_renew')
					  AND COALESCE(cancel_reason_kind, '') != 'prewarm_release'
					ORDER BY attempt_no DESC LIMIT 1
				`, p.TaskID).Scan(&lastState, &lastDisp); qErr == nil &&
					(protocol.AttemptState(lastState) == protocol.AttemptExpired || protocol.AttemptState(lastState) == protocol.AttemptNeedsVerification) &&
					lastDisp != "" &&
					protocol.AttemptExecutionDisposition(lastDisp) != protocol.ExecutionConfirmedUnstarted {
					wt, base := lookupTaskWorktreeForRouteTx(ctx, tx, p.TaskID, machineID, p.LocationID, p.PartID, p.Isolation)
					if wt != "" {
						p.WorktreePath = wt
						if strings.TrimSpace(p.BaseSHA) == "" && base != "" {
							p.BaseSHA = base
						}
					}
				}
			}
			wbSessionID = newID("ses")
			sessionCWD = p.WorktreePath
			initLastSynced := 0
			if p.ForceNewSession {
				if qErr := tx.QueryRowContext(ctx, `
					SELECT COALESCE(MAX(attempt_no), 0)
					FROM attempts
					WHERE task_id = ?
				`, p.TaskID).Scan(&initLastSynced); qErr != nil {
					return AttemptRecord{}, protocol.EventRecord{}, fmt.Errorf("query max attempt_no for force new session: %w", qErr)
				}
			}
			sessionLastSynced = initLastSynced
			_, err := tx.ExecContext(ctx, `
				INSERT INTO agent_sessions (
					wb_session_id, task_id, project_id, machine_id, adapter,
					cwd, desired_config_json, runtime_state, locked, last_synced_attempt_no, last_activity_at, created_at
				) VALUES (?, ?, ?, ?, ?, ?, ?, 'starting', 0, ?, ?, ?)
			`, wbSessionID, p.TaskID, p.ProjectID, machineID, string(p.Adapter),
				sessionCWD, string(cfgBytes), initLastSynced, p.Now, p.Now)
			if err != nil {
				return AttemptRecord{}, protocol.EventRecord{}, fmt.Errorf("insert agent_session: %w", err)
			}
			if nextAttemptNo > 1 {
				if err := bumpTaskRuntimeEpochTx(ctx, tx, p.TaskID, p.Now); err != nil {
					return AttemptRecord{}, protocol.EventRecord{}, fmt.Errorf("bump runtime_epoch: %w", err)
				}
			}
		}
		if hadPriorSessionTurn {
			isHebi8Fold := int64Field(p.TriggerPayload, "hebi8OpeningGeneration") > 0
			switch {
			case wasExplicitReset:
				sessionResetReason = protocol.SessionResetNewSession
			case isHebi8Fold:
				sessionResetReason = protocol.SessionResetRollover
			case !reused || strings.TrimSpace(providerSessionID) == "":
				routeSwitched := (strings.TrimSpace(p.PartID) != "" && prevPart != "" && strings.TrimSpace(p.PartID) != prevPart) ||
					(strings.TrimSpace(p.LocationID) != "" && prevLoc != "" && strings.TrimSpace(p.LocationID) != prevLoc) ||
					(p.Isolation != "" && prevIso != "" && string(p.Isolation) != prevIso)
				if prevMachine != "" && (prevMachine != machineID || prevAdapter != string(p.Adapter)) {
					sessionResetReason = protocol.SessionResetCrossAdapter
				} else if priorCWDMismatch || routeSwitched || (p.WorktreePath != "" && prevWT != "" && p.WorktreePath != prevWT) {
					sessionResetReason = protocol.SessionResetWorktreeSwitched
				} else {
					sessionResetReason = protocol.SessionResetResumeFallback
				}
			}
		}
		wbSessionVal = wbSessionID
	}

	attemptID := newID("att")
	leaseToken := randomHex(16)
	leaseExpiresAt := p.Now + p.LeaseTTLMs

	var worktreeVal, baseSHAVal, inputDlvVal any
	effectiveWT := strings.TrimSpace(p.WorktreePath)
	if effectiveWT == "" {
		effectiveWT = strings.TrimSpace(sessionCWD)
	}
	if effectiveWT != "" {
		// With an input delivery the planned CWD may change during preparation.
		// Record only a Runner-confirmed path as evidence of hosting that delivery.
		if p.InputDeliveryID == "" || wbSessionID == "" {
			worktreeVal = effectiveWT
		}
		// Keep the verified worktree base until Runner reports the actual checkout,
		// even when a frozen input delivery takes precedence during preparation.
		if strings.TrimSpace(p.BaseSHA) == "" {
			p.BaseSHA = lookupWorktreeBaseSHATx(ctx, tx, p.TaskID, machineID, effectiveWT)
		}
	}
	if p.BaseSHA != "" {
		baseSHAVal = p.BaseSHA
	}
	if p.InputDeliveryID != "" {
		inputDlvVal = p.InputDeliveryID
	}

	var partVal, locVal, isoVal any
	if strings.TrimSpace(p.PartID) != "" {
		partVal = strings.TrimSpace(p.PartID)
	}
	if strings.TrimSpace(p.LocationID) != "" {
		locVal = strings.TrimSpace(p.LocationID)
	}
	if p.Isolation != "" {
		isoVal = string(p.Isolation)
	}

	tp := parseAttemptTriggerPayload(string(payloadBytes))
	previewAtt := protocol.AttemptView{
		AttemptID:   attemptID,
		TaskID:      p.TaskID,
		ProjectID:   p.ProjectID,
		AttemptNo:   nextAttemptNo,
		TriggerKind: p.TriggerKind,
	}
	tp.applyToView(&previewAtt)
	if previewAtt.PromptText == "" && p.TriggerKind == protocol.TriggerInitial && taskGoal.Valid {
		previewAtt.PromptText = truncatePromptText(taskGoal.String)
	}
	refineAttemptInitiatorFromTask(
		&previewAtt,
		taskParentID.String,
		taskDelegatedByAttID.String,
		protocol.TaskCreatedBy(taskCreatedBy.String),
		taskGoal.String,
	)
	turnPresenceMode := resolveTurnPresenceModeParsed(previewAtt, tp, taskParentID.String, humanSubInt != 0, p.Prompt)

	_, err = tx.ExecContext(ctx, `
		INSERT INTO attempts (
			attempt_id, task_id, project_id, attempt_no, machine_id, adapter,
			part_id, location_id, isolation,
			wb_session_id, trigger_kind, trigger_payload_json, worktree_path,
			input_delivery_id, pinned_input_delivery, base_sha, state, lease_token, lease_expires_at,
			last_acked_outbox, started_at,
			desired_config_json, required_resources_json, anchor_json, session_reset_reason,
			turn_presence_mode
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'leased', ?, ?, 0, ?, ?, ?, ?, ?, ?)
	`, attemptID, p.TaskID, p.ProjectID, nextAttemptNo, machineID, string(p.Adapter),
		partVal, locVal, isoVal,
		wbSessionVal, string(p.TriggerKind), string(payloadBytes), worktreeVal,
		inputDlvVal, p.PinInputDelivery, baseSHAVal, leaseToken, leaseExpiresAt, p.Now,
		string(cfgBytes), string(reqResBytes), anchorVal, string(sessionResetReason),
		turnPresenceMode)
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "unique") {
			return AttemptRecord{}, protocol.EventRecord{}, fmt.Errorf("%w: %v", ErrConflict, err)
		}
		return AttemptRecord{}, protocol.EventRecord{}, fmt.Errorf("insert attempt: %w", err)
	}

	_, err = tx.ExecContext(ctx, `
		UPDATE tasks
		SET state = 'queued', active_attempt_id = ?, waiting_reason = NULL, version = version + 1, updated_at = ?
		WHERE task_id = ?
	`, attemptID, p.Now, p.TaskID)
	if err != nil {
		return AttemptRecord{}, protocol.EventRecord{}, fmt.Errorf("update task active_attempt_id: %w", err)
	}

	attStartedPayload := map[string]any{
		"attemptNo":   nextAttemptNo,
		"machineId":   machineID,
		"adapter":     p.Adapter,
		"triggerKind": p.TriggerKind,
		"wbSessionId": wbSessionID,
	}
	if fromTaskID, ok := p.TriggerPayload["delegatedFromTaskId"].(string); ok && strings.TrimSpace(fromTaskID) != "" {
		attStartedPayload["delegatedFromTaskId"] = strings.TrimSpace(fromTaskID)
	}
	if rel, ok := p.TriggerPayload["delegatedRelation"].(string); ok && strings.TrimSpace(rel) != "" {
		attStartedPayload["delegatedRelation"] = strings.TrimSpace(rel)
	}
	ev, err := insertEventTx(ctx, tx, eventInsert{
		StreamID:   "task:" + p.TaskID,
		ProjectID:  p.ProjectID,
		TaskID:     p.TaskID,
		AttemptID:  attemptID,
		ActorKind:  p.ActorKind,
		ActorID:    p.ActorID,
		Kind:       protocol.EventAttemptStarted,
		Visibility: protocol.VisibilityTimeline,
		Payload:    attStartedPayload,
		CreatedAt:  p.Now,
	})
	if err != nil {
		return AttemptRecord{}, protocol.EventRecord{}, err
	}

	att, err := loadAttemptRecordTx(ctx, tx, attemptID)
	if err != nil {
		return AttemptRecord{}, protocol.EventRecord{}, err
	}
	att.ProviderSessionID = providerSessionID
	att.SessionCWD = sessionCWD
	att.SessionLastSyncedAttemptNo = sessionLastSynced
	att.DesiredConfig = p.DesiredConfig
	att.MCPs = protocol.NormalizeMCPNamesCSV(p.DesiredConfig["mcps"])
	return att, ev, nil
}

// GetAttemptRecord loads full attempt + session metadata for dispatching or inspection.
func (s *Store) GetAttemptRecord(ctx context.Context, attemptID string) (AttemptRecord, error) {
	var out AttemptRecord
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		var err error
		out, err = loadAttemptRecordTx(ctx, tx, attemptID)
		return err
	})
	return out, err
}

func loadAttemptRecordTx(ctx context.Context, tx *sql.Tx, attemptID string) (AttemptRecord, error) {
	var a AttemptRecord
	var adapter, trigger, state string
	var partID, locationID, isolation, folderChangesJSON, tokenUsageJSON sql.NullString
	var wbSessID, worktree, inputDlv, baseSHA, outDlv, compSrc, errCode, errDetail sql.NullString
	var runnerInst, resumeState, targetEnv, deployPhase, execDisp, lateTerm, resetReason, turnPresenceMode sql.NullString
	var cancelReasonKind, steerInputID, hebi8InboxAckJSON sql.NullString
	var attCfgJSON, attReqResJSON, attAnchorJSON sql.NullString
	var provSID, sessCWD, taskCfgJSON, taskReqResJSON sql.NullString
	var taskParentID, taskDelegatedByAttID, taskCreatedBy, taskGoal sql.NullString
	var sessLocked, sessLastSynced sql.NullInt64
	var cancelRequested, promptDispatched int
	var finishedAt sql.NullInt64

	err := tx.QueryRowContext(ctx, `
		SELECT a.attempt_id, a.task_id, a.project_id, a.attempt_no, a.machine_id, a.adapter,
		       a.part_id, a.location_id, a.isolation, a.folder_changes_json, a.token_usage_json,
		       a.wb_session_id, a.trigger_kind, a.trigger_payload_json, a.worktree_path,
		       a.input_delivery_id, a.pinned_input_delivery, a.base_sha, a.output_delivery_id, a.target_env, a.deploy_phase,
		       a.state, a.resume_state, a.completion_source, a.lease_token, a.lease_expires_at,
		       a.last_acked_outbox, a.prompt_dispatched, a.runner_instance_id, a.error_code, a.error_detail,
		       a.execution_disposition, a.late_terminal_state, a.late_completed_at, a.session_reset_reason,
		       a.turn_presence_mode,
		       a.dispatched_at, a.runner_received_at, a.last_renewed_at, a.pending_outbox_at, a.reconciled_at,
		       a.started_at, a.finished_at,
		       a.cancel_requested, a.cancel_reason_kind, a.steer_input_id, a.hebi8_inbox_ack_json,
		       a.desired_config_json, a.required_resources_json, a.anchor_json,
		       s.provider_session_id, s.cwd, s.locked, s.last_synced_attempt_no,
		       t.desired_config_json, t.required_resources,
		       t.parent_task_id, t.delegated_by_attempt_id, t.created_by, t.goal
		FROM attempts a
		LEFT JOIN agent_sessions s ON s.wb_session_id = a.wb_session_id
		LEFT JOIN tasks t ON t.task_id = a.task_id
		WHERE a.attempt_id = ?
	`, attemptID).Scan(
		&a.AttemptID, &a.TaskID, &a.ProjectID, &a.AttemptNo, &a.MachineID, &adapter,
		&partID, &locationID, &isolation, &folderChangesJSON, &tokenUsageJSON,
		&wbSessID, &trigger, &a.TriggerPayloadJSON, &worktree,
		&inputDlv, &a.PinnedInputDelivery, &baseSHA, &outDlv, &targetEnv, &deployPhase,
		&state, &resumeState, &compSrc, &a.LeaseToken, &a.LeaseExpiresAt,
		&a.LastAckedOutbox, &promptDispatched, &runnerInst, &errCode, &errDetail,
		&execDisp, &lateTerm, &a.LateCompletedAt, &resetReason,
		&turnPresenceMode,
		&a.DispatchedAt, &a.RunnerReceivedAt, &a.LastRenewedAt, &a.PendingOutboxAt, &a.ReconciledAt,
		&a.StartedAt, &finishedAt,
		&cancelRequested, &cancelReasonKind, &steerInputID, &hebi8InboxAckJSON,
		&attCfgJSON, &attReqResJSON, &attAnchorJSON,
		&provSID, &sessCWD, &sessLocked, &sessLastSynced,
		&taskCfgJSON, &taskReqResJSON,
		&taskParentID, &taskDelegatedByAttID, &taskCreatedBy, &taskGoal,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return a, fmt.Errorf("%w: attempt %s", ErrNotFound, attemptID)
	}
	if err != nil {
		return a, err
	}
	a.Adapter = protocol.Adapter(adapter)
	if partID.Valid {
		a.PartID = partID.String
	}
	if locationID.Valid {
		a.LocationID = locationID.String
	}
	if isolation.Valid {
		a.Isolation = protocol.LocationIsolation(isolation.String)
	}
	if tokenUsageJSON.String != "" {
		var usage *protocol.TokenUsage
		if json.Unmarshal([]byte(tokenUsageJSON.String), &usage) == nil {
			a.TokenUsage = usage
		}
	}
	if folderChangesJSON.Valid && strings.TrimSpace(folderChangesJSON.String) != "" {
		var fc protocol.FolderChangesSummary
		if json.Unmarshal([]byte(folderChangesJSON.String), &fc) == nil {
			a.FolderChanges = &fc
		}
	}
	a.TriggerKind = protocol.TriggerKind(trigger)
	a.State = protocol.AttemptState(state)
	tp := parseAttemptTriggerPayload(a.TriggerPayloadJSON)
	tp.applyToView(&a.AttemptView)
	if a.PromptText == "" && a.TriggerKind == protocol.TriggerInitial && taskGoal.Valid {
		a.PromptText = truncatePromptText(taskGoal.String)
	}
	a.InitiatorActorID = strings.TrimSpace(tp.InitiatorActorID)
	if turnPresenceMode.Valid && strings.TrimSpace(turnPresenceMode.String) != "" {
		a.TurnPresenceMode = strings.TrimSpace(turnPresenceMode.String)
	}
	refineAttemptInitiatorFromTask(
		&a.AttemptView,
		taskParentID.String,
		taskDelegatedByAttID.String,
		protocol.TaskCreatedBy(taskCreatedBy.String),
		taskGoal.String,
	)
	a.CancelRequested = cancelRequested != 0
	if cancelReasonKind.Valid {
		a.CancelReasonKind = cancelReasonKind.String
	}
	if steerInputID.Valid {
		a.SteerInputID = steerInputID.String
	}
	if hebi8InboxAckJSON.Valid {
		a.Hebi8InboxAckJSON = hebi8InboxAckJSON.String
	}
	if wbSessID.Valid {
		a.WBSessionID = wbSessID.String
	}
	if worktree.Valid {
		a.WorktreePath = worktree.String
	}
	if inputDlv.Valid {
		a.InputDeliveryID = inputDlv.String
	}
	if baseSHA.Valid {
		a.BaseSHA = baseSHA.String
	}
	if outDlv.Valid {
		a.OutputDeliveryID = outDlv.String
	}
	if targetEnv.Valid {
		a.TargetEnv = targetEnv.String
	}
	if deployPhase.Valid {
		a.DeployPhase = deployPhase.String
	}
	if resumeState.Valid {
		a.ResumeState = resumeState.String
	}
	if compSrc.Valid {
		cs := protocol.CompletionSource(compSrc.String)
		a.CompletionSource = &cs
	}
	if runnerInst.Valid {
		a.RunnerInstanceID = runnerInst.String
	}
	if errCode.Valid {
		a.ErrorCode = errCode.String
	}
	if errDetail.Valid {
		a.ErrorDetail = errDetail.String
	}
	if execDisp.Valid && execDisp.String != "" {
		a.ExecutionDisposition = protocol.AttemptExecutionDisposition(execDisp.String)
	}
	if lateTerm.Valid && lateTerm.String != "" {
		a.LateTerminalState = protocol.AttemptState(lateTerm.String)
	}
	if resetReason.Valid && protocol.SessionResetReason(resetReason.String).IsValid() {
		a.SessionResetReason = protocol.SessionResetReason(resetReason.String)
	}
	if finishedAt.Valid {
		v := finishedAt.Int64
		a.FinishedAt = &v
	}
	if provSID.Valid {
		a.ProviderSessionID = provSID.String
	}
	if sessCWD.Valid {
		a.SessionCWD = sessCWD.String
		if a.State == protocol.AttemptLeased && a.WorktreePath == "" {
			a.WorktreePath = a.SessionCWD
		}
	}
	a.PromptDispatched = promptDispatched != 0
	if sessLocked.Valid {
		a.SessionLocked = sessLocked.Int64 != 0
	}
	if sessLastSynced.Valid {
		a.SessionLastSyncedAttemptNo = int(sessLastSynced.Int64)
	}
	a.DesiredConfig = map[string]string{}
	if attCfgJSON.Valid && attCfgJSON.String != "" {
		_ = json.Unmarshal([]byte(attCfgJSON.String), &a.DesiredConfig)
	} else if taskCfgJSON.Valid && taskCfgJSON.String != "" {
		_ = json.Unmarshal([]byte(taskCfgJSON.String), &a.DesiredConfig)
	}
	a.MCPs = protocol.NormalizeMCPNamesCSV(a.DesiredConfig["mcps"])
	a.RequiredResources = []string{}
	if attReqResJSON.Valid && attReqResJSON.String != "" {
		_ = json.Unmarshal([]byte(attReqResJSON.String), &a.RequiredResources)
	} else if taskReqResJSON.Valid && taskReqResJSON.String != "" {
		_ = json.Unmarshal([]byte(taskReqResJSON.String), &a.RequiredResources)
	}
	if attAnchorJSON.Valid && attAnchorJSON.String != "" {
		var sa storedAttemptAnchor
		if err := json.Unmarshal([]byte(attAnchorJSON.String), &sa); err == nil {
			a.AnchorCapability = sa.Capability
			a.Anchor = sa.Anchor
		}
	}
	return a, nil
}

// ListLeasedAttemptsForMachine lists undispatched attempts currently in 'leased' state for machineID.
func (s *Store) ListLeasedAttemptsForMachine(ctx context.Context, machineID string) ([]AttemptRecord, error) {
	var out []AttemptRecord
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			SELECT attempt_id FROM attempts
			WHERE machine_id = ? AND state = 'leased' AND cancel_requested = 0
			  AND (runner_instance_id IS NULL OR runner_instance_id = '')
			ORDER BY started_at ASC
		`, machineID)
		if err != nil {
			return err
		}
		var ids []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return err
			}
			ids = append(ids, id)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()

		for _, id := range ids {
			rec, err := loadAttemptRecordTx(ctx, tx, id)
			if err != nil {
				return err
			}
			out = append(out, rec)
		}
		return nil
	})
	return out, err
}

// ListAttemptRawEvents returns raw_acp (plus attempt-scoped durable compact/rollover timeline) events lazily for one attempt.
func (s *Store) ListAttemptRawEvents(ctx context.Context, attemptID string, afterSeq int64, limit int) ([]protocol.EventRecord, error) {
	return s.ListAttemptRawEventsByKinds(ctx, attemptID, nil, afterSeq, limit)
}

// ListAttemptRawEventsByKinds returns raw_acp (plus attempt-scoped durable compact/rollover timeline) events
// for one attempt, optionally filtered to specific event kinds.
func (s *Store) ListAttemptRawEventsByKinds(ctx context.Context, attemptID string, kinds []protocol.EventKind, afterSeq int64, limit int) ([]protocol.EventRecord, error) {
	if limit <= 0 || limit > 1000 {
		limit = 500
	}
	out := []protocol.EventRecord{}
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		var exists string
		if err := tx.QueryRowContext(ctx, `SELECT attempt_id FROM attempts WHERE attempt_id = ?`, attemptID).Scan(&exists); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("%w: attempt %s", ErrNotFound, attemptID)
			}
			return err
		}
		query := `
			SELECT seq, event_id, stream_id, project_id, task_id, attempt_id,
			       actor_kind, actor_id, kind, visibility, payload_json, created_at
			FROM events
			WHERE attempt_id = ?
			  AND (visibility = 'raw_acp' OR (visibility = 'timeline' AND kind IN ('acp.compact_done', 'session.rollover', 'session_context_rollover')))
			  AND seq > ?`
		args := []any{attemptID, afterSeq}
		if len(kinds) > 0 {
			placeholders := make([]string, len(kinds))
			for i, k := range kinds {
				placeholders[i] = "?"
				args = append(args, string(k))
			}
			query += fmt.Sprintf(" AND kind IN (%s)", strings.Join(placeholders, ","))
		}
		query += `
			ORDER BY seq ASC
			LIMIT ?`
		args = append(args, limit)
		rows, err := tx.QueryContext(ctx, query, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			ev, err := scanEventRecord(rows)
			if err != nil {
				return err
			}
			out = append(out, ev)
		}
		return rows.Err()
	})
	return out, err
}

// CrossAdapterDeltaTurn summarizes one terminal turn produced by another ACP session
// on the same task that the target agent_session has not yet observed.
type CrossAdapterDeltaTurn struct {
	AttemptID        string
	AttemptNo        int
	Adapter          protocol.Adapter
	State            protocol.AttemptState
	PromptText       string
	ReplyText        string
	ErrorDetail      string
	OutputDeliveryID string
	DeliverySummary  string
	FilesChanged     int
	Insertions       int
	Deletions        int
	FolderChanges    *protocol.FolderChangesSummary
}

// ListCrossAdapterDeltaTurns returns terminal valid turns on att.TaskID that occurred
// strictly after the target agent_session's last_synced_attempt_no watermark and before
// att.AttemptNo, executed outside att.WBSessionID, ordered by attempt_no ASC.
func (s *Store) ListCrossAdapterDeltaTurns(ctx context.Context, att AttemptRecord) ([]CrossAdapterDeltaTurn, int, error) {
	if strings.TrimSpace(att.TaskID) == "" || strings.TrimSpace(att.WBSessionID) == "" || att.AttemptNo <= 1 {
		return nil, 0, nil
	}
	var out []CrossAdapterDeltaTurn
	var syncedWatermark int
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		var lastSynced int
		if err := tx.QueryRowContext(ctx, `
			SELECT last_synced_attempt_no
			FROM agent_sessions
			WHERE wb_session_id = ?
		`, att.WBSessionID).Scan(&lastSynced); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return err
		}
		syncedWatermark = lastSynced

		var taskGoal string
		var deltaFloor int
		_ = tx.QueryRowContext(ctx, `SELECT goal, COALESCE(delta_floor_attempt_no, 0) FROM tasks WHERE task_id = ?`, att.TaskID).Scan(&taskGoal, &deltaFloor)
		if deltaFloor > syncedWatermark {
			syncedWatermark = deltaFloor
		}

		rows, err := tx.QueryContext(ctx, `
			SELECT a.attempt_id, a.attempt_no, a.adapter, a.state,
			       a.trigger_payload_json, a.error_detail, a.output_delivery_id, a.folder_changes_json,
			       d.summary, d.manifest_json
			FROM attempts a
			LEFT JOIN deliveries d ON d.delivery_id = a.output_delivery_id
			WHERE a.task_id = ?
			  AND a.attempt_no > ?
			  AND a.attempt_no < ?
			  AND (a.wb_session_id IS NULL OR a.wb_session_id != ?)
			  AND a.trigger_kind NOT IN ('rollover_seal', 'rollover_renew')
			  AND (
				a.state IN ('succeeded', 'needs_verification')
				OR (a.state IN ('failed', 'cancelled', 'expired') AND (a.prompt_dispatched = 1 OR a.output_delivery_id IS NOT NULL))
			  )
			ORDER BY a.attempt_no ASC
		`, att.TaskID, syncedWatermark, att.AttemptNo, att.WBSessionID)
		if err != nil {
			return err
		}
		type rawRow struct {
			turn           CrossAdapterDeltaTurn
			triggerPayload string
			folderChanges  sql.NullString
			manifestJSON   sql.NullString
		}
		var rawRows []rawRow
		for rows.Next() {
			var rr rawRow
			var adapterStr, stateStr string
			var errDetail, outDlv, dlvSummary sql.NullString
			if err := rows.Scan(
				&rr.turn.AttemptID, &rr.turn.AttemptNo, &adapterStr, &stateStr,
				&rr.triggerPayload, &errDetail, &outDlv, &rr.folderChanges,
				&dlvSummary, &rr.manifestJSON,
			); err != nil {
				rows.Close()
				return err
			}
			rr.turn.Adapter = protocol.Adapter(adapterStr)
			rr.turn.State = protocol.AttemptState(stateStr)
			if errDetail.Valid {
				rr.turn.ErrorDetail = errDetail.String
			}
			if outDlv.Valid {
				rr.turn.OutputDeliveryID = outDlv.String
			}
			if dlvSummary.Valid {
				rr.turn.DeliverySummary = dlvSummary.String
			}
			rawRows = append(rawRows, rr)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()

		for _, rr := range rawRows {
			t := rr.turn
			t.PromptText = strings.TrimSpace(extractBoundedPromptText(rr.triggerPayload))
			if t.PromptText == "" && t.AttemptNo == 1 {
				t.PromptText = strings.TrimSpace(taskGoal)
			}
			if rr.manifestJSON.Valid && strings.TrimSpace(rr.manifestJSON.String) != "" {
				var m protocol.DeliveryManifest
				if json.Unmarshal([]byte(rr.manifestJSON.String), &m) == nil {
					t.FilesChanged = m.FilesChanged
					t.Insertions = m.Insertions
					t.Deletions = m.Deletions
				}
			}
			if rr.folderChanges.Valid && strings.TrimSpace(rr.folderChanges.String) != "" {
				var fc protocol.FolderChangesSummary
				if json.Unmarshal([]byte(rr.folderChanges.String), &fc) == nil {
					t.FolderChanges = &fc
				}
			}

			reply, err := selectAttemptReplyTx(ctx, tx, t.AttemptID)
			if err != nil {
				return err
			}
			t.ReplyText = reply.text
			out = append(out, t)
		}
		return nil
	})
	return out, syncedWatermark, err
}

// WorktreeCarriesVerifiedDelivery checks prior Runner-confirmed paths. A prompt
// can fail after checkout, so prompt delivery is not required here.
func (s *Store) WorktreeCarriesVerifiedDelivery(ctx context.Context, att AttemptRecord) (bool, error) {
	var verified bool
	err := s.ReadDB().QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM attempts
			WHERE task_id = ? AND machine_id = ? AND worktree_path = ?
			  AND attempt_id != ? AND state != 'leased'
			  AND COALESCE(error_code, '') != 'WORKTREE_PREPARE_FAILED'
			  AND (output_delivery_id = ? OR input_delivery_id = ?)
		)
	`, att.TaskID, att.MachineID, att.WorktreePath, att.AttemptID, att.InputDeliveryID, att.InputDeliveryID).Scan(&verified)
	return verified, err
}

// GetLatestAttemptIDForTask returns the latest non-rollover attempt ID for taskID, or "" if none exists.
func (s *Store) GetLatestAttemptIDForTask(ctx context.Context, taskID string) (string, error) {
	var attID string
	err := s.ReadDB().QueryRowContext(ctx, `
		SELECT attempt_id
		FROM attempts
		WHERE task_id = ? AND trigger_kind NOT IN ('rollover_seal', 'rollover_renew')
		  AND COALESCE(cancel_reason_kind, '') != 'prewarm_release'
		ORDER BY attempt_no DESC
		LIMIT 1
	`, strings.TrimSpace(taskID)).Scan(&attID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return attID, err
}

// GetTaskLatestAttemptPermission returns the adapter, desiredConfig, and explicitFullPermission flag
// from the task's latest non-rollover attempt (if any).
func (s *Store) GetTaskLatestAttemptPermission(ctx context.Context, taskID string) (protocol.Adapter, map[string]string, bool, bool, error) {
	var adapterStr string
	var attCfgJSON, taskCfgJSON, trigPayloadJSON sql.NullString
	err := s.ReadDB().QueryRowContext(ctx, `
		SELECT a.adapter, a.desired_config_json, t.desired_config_json, a.trigger_payload_json
		FROM attempts a
		JOIN tasks t ON t.task_id = a.task_id
		WHERE a.task_id = ? AND a.trigger_kind NOT IN ('rollover_seal', 'rollover_renew')
		ORDER BY a.attempt_no DESC
		LIMIT 1
	`, strings.TrimSpace(taskID)).Scan(&adapterStr, &attCfgJSON, &taskCfgJSON, &trigPayloadJSON)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil, false, false, nil
	}
	if err != nil {
		return "", nil, false, false, err
	}
	cfg := map[string]string{}
	if attCfgJSON.Valid && attCfgJSON.String != "" {
		_ = json.Unmarshal([]byte(attCfgJSON.String), &cfg)
	} else if taskCfgJSON.Valid && taskCfgJSON.String != "" {
		_ = json.Unmarshal([]byte(taskCfgJSON.String), &cfg)
	}
	explicitFull := false
	if trigPayloadJSON.Valid && trigPayloadJSON.String != "" {
		var tp map[string]any
		if json.Unmarshal([]byte(trigPayloadJSON.String), &tp) == nil {
			if v, ok := tp["explicitFullPermission"].(bool); ok && v {
				explicitFull = true
			}
		}
	}
	return protocol.Adapter(adapterStr), cfg, explicitFull, true, nil
}

// isTaskLatestAcceptedFullPermissionTx reports whether the most recently accepted permission
// selection for taskID (checking the newest queued pending input before falling back to the
// latest non-rollover attempt) is an authorized full-permission / YOLO bypass mode.
func isTaskLatestAcceptedFullPermissionTx(ctx context.Context, tx *sql.Tx, taskID string) (protocol.Adapter, string, bool, error) {
	var routeRaw sql.NullString
	err := tx.QueryRowContext(ctx, `
		SELECT route_json
		FROM task_pending_inputs
		WHERE task_id = ? AND state = 'queued'
		ORDER BY created_at DESC, rowid DESC
		LIMIT 1
	`, strings.TrimSpace(taskID)).Scan(&routeRaw)
	if err == nil {
		rt := parsePendingInputRoute(routeRaw)
		if rt == nil {
			return "", "", false, nil
		}
		mode := strings.TrimSpace(rt.DesiredConfig["mode"])
		isFull := protocol.IsFullBypassMode(mode) && (rt.ExplicitFullPermission || protocol.IsAgyYoloMode(rt.Adapter, mode))
		return rt.Adapter, mode, isFull, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", "", false, err
	}

	var adapterStr string
	var attCfgJSON, taskCfgJSON, trigPayloadJSON sql.NullString
	err = tx.QueryRowContext(ctx, `
		SELECT a.adapter, a.desired_config_json, t.desired_config_json, a.trigger_payload_json
		FROM attempts a
		JOIN tasks t ON t.task_id = a.task_id
		WHERE a.task_id = ? AND a.trigger_kind NOT IN ('rollover_seal', 'rollover_renew')
		ORDER BY a.attempt_no DESC
		LIMIT 1
	`, strings.TrimSpace(taskID)).Scan(&adapterStr, &attCfgJSON, &taskCfgJSON, &trigPayloadJSON)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", false, nil
	}
	if err != nil {
		return "", "", false, err
	}
	cfg := map[string]string{}
	if attCfgJSON.Valid && attCfgJSON.String != "" {
		_ = json.Unmarshal([]byte(attCfgJSON.String), &cfg)
	} else if taskCfgJSON.Valid && taskCfgJSON.String != "" {
		_ = json.Unmarshal([]byte(taskCfgJSON.String), &cfg)
	}
	explicitFull := false
	if trigPayloadJSON.Valid && trigPayloadJSON.String != "" {
		var tp map[string]any
		if json.Unmarshal([]byte(trigPayloadJSON.String), &tp) == nil {
			if v, ok := tp["explicitFullPermission"].(bool); ok && v {
				explicitFull = true
			}
		}
	}
	adp := protocol.Adapter(adapterStr)
	mode := strings.TrimSpace(cfg["mode"])
	isFull := protocol.IsFullBypassMode(mode) && (explicitFull || protocol.IsAgyYoloMode(adp, mode))
	return adp, mode, isFull, nil
}

// lookupWorktreeBaseSHATx returns the most recent verified non-empty base_sha recorded on taskID
// for the exact (machineID, worktreePath), ignoring failed/internal attempts with empty base_sha.
func lookupWorktreeBaseSHATx(ctx context.Context, tx *sql.Tx, taskID, machineID, worktreePath string) string {
	worktreePath = strings.TrimSpace(worktreePath)
	machineID = strings.TrimSpace(machineID)
	if worktreePath == "" || machineID == "" {
		return ""
	}
	var base sql.NullString
	if err := tx.QueryRowContext(ctx, `
		SELECT base_sha FROM attempts
		WHERE task_id = ? AND machine_id = ? AND worktree_path = ?
		  AND base_sha IS NOT NULL AND TRIM(base_sha) != ''
		ORDER BY attempt_no DESC LIMIT 1
	`, taskID, machineID, worktreePath).Scan(&base); err == nil && base.Valid && strings.TrimSpace(base.String) != "" {
		return strings.TrimSpace(base.String)
	}
	return ""
}

// lookupTaskWorktreeForRouteTx resolves the prior worktree_path + verified base_sha strictly scoped
// to the target (machineID, locationID, partID). It NEVER falls back across machines so a Machine B
// followup cannot inherit Machine A's absolute path, and ALWAYS backfills verified non-empty base_sha
// matching the resolved worktree path even if a newer failed attempt had empty base_sha.
func lookupTaskWorktreeForRouteTx(ctx context.Context, tx *sql.Tx, taskID, machineID, locationID, partID string, isolation protocol.LocationIsolation) (string, string) {
	machineID = strings.TrimSpace(machineID)
	locationID = strings.TrimSpace(locationID)
	partID = strings.TrimSpace(partID)
	if machineID == "" {
		return "", ""
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT worktree_path, COALESCE(base_sha, ''), COALESCE(location_id, ''), COALESCE(part_id, '')
		FROM attempts
		WHERE task_id = ? AND machine_id = ? AND worktree_path IS NOT NULL AND TRIM(worktree_path) != ''
		AND (? = '' OR COALESCE(isolation, '') IN ('', ?))
		ORDER BY attempt_no DESC
		LIMIT 20
	`, taskID, machineID, isolation, isolation)
	if err == nil {
		defer rows.Close()
		var chosenWT, chosenBase string
		var fallbackWT, fallbackBase string
		sawAnyAttemptOnMachine := false
		for rows.Next() {
			var wt, base, attLoc, attPart string
			if scanErr := rows.Scan(&wt, &base, &attLoc, &attPart); scanErr != nil {
				break
			}
			wt = strings.TrimSpace(wt)
			base = strings.TrimSpace(base)
			attLoc = strings.TrimSpace(attLoc)
			attPart = strings.TrimSpace(attPart)
			if wt == "" {
				continue
			}
			sawAnyAttemptOnMachine = true
			locConflict := locationID != "" && attLoc != "" && attLoc != locationID
			partConflict := partID != "" && attPart != "" && attPart != partID
			if locConflict || partConflict {
				continue
			}
			exactLoc := locationID == "" || attLoc == locationID
			exactPart := partID == "" || attPart == partID
			if exactLoc && exactPart {
				chosenWT = wt
				chosenBase = base
				break
			}
			if fallbackWT == "" {
				fallbackWT = wt
				fallbackBase = base
			}
		}
		rows.Close()
		if chosenWT == "" {
			chosenWT = fallbackWT
			chosenBase = fallbackBase
		}
		if chosenWT != "" {
			if chosenBase == "" {
				chosenBase = lookupWorktreeBaseSHATx(ctx, tx, taskID, machineID, chosenWT)
			}
			return chosenWT, chosenBase
		}
		if sawAnyAttemptOnMachine && (locationID != "" || partID != "") {
			// Attempts exist on this machine but strictly for a different location/part; do not reuse them.
			return "", ""
		}
	}

	if locationID == "" && partID == "" && isolation == "" {
		var cwd sql.NullString
		if err := tx.QueryRowContext(ctx, `
			SELECT cwd FROM agent_sessions
			WHERE task_id = ? AND machine_id = ? AND cwd IS NOT NULL AND TRIM(cwd) != ''
			ORDER BY created_at DESC, rowid DESC LIMIT 1
		`, taskID, machineID).Scan(&cwd); err == nil && cwd.Valid && strings.TrimSpace(cwd.String) != "" {
			wt := strings.TrimSpace(cwd.String)
			return wt, lookupWorktreeBaseSHATx(ctx, tx, taskID, machineID, wt)
		}
	}
	return "", ""
}

// lookupAnyTaskWorktreeDisplayTx returns the latest recorded worktree path across attempts for
// informational display in handoff briefs only (never for execution routing).
func lookupAnyTaskWorktreeDisplayTx(ctx context.Context, tx *sql.Tx, taskID string) string {
	var wt sql.NullString
	if err := tx.QueryRowContext(ctx, `
		SELECT worktree_path FROM attempts
		WHERE task_id = ? AND worktree_path IS NOT NULL AND TRIM(worktree_path) != ''
		ORDER BY attempt_no DESC LIMIT 1
	`, taskID).Scan(&wt); err == nil && wt.Valid && strings.TrimSpace(wt.String) != "" {
		return strings.TrimSpace(wt.String)
	}
	return ""
}
