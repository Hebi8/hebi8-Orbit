package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/gitops"
	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

var blobSHA256Regex = regexp.MustCompile(`^[0-9a-f]{64}$`)

// PublishedDeliveryNotice informs the Hub of a newly persisted delivery that may need Ryugi registration.
type PublishedDeliveryNotice struct {
	DeliveryID     string
	RyugiArtifacts []string
}

// IngestOutboxResult reports the strictly contiguous watermark and side-effects for Hub dispatch.
type IngestOutboxResult struct {
	AckedOutboxSeq         int64
	AcceptedMode           protocol.OutboxAcceptedMode
	TaskID                 string
	EnteredRunning         bool
	ExpiredDuringIngest    bool
	FinalizedExpired       bool
	AttemptSucceeded       bool
	TerminalAttemptID      string
	TerminalState          protocol.AttemptState
	TerminalAttemptTrigger protocol.TriggerKind
	AutoConsumeQueue       bool
	SteerInputID           string
	CancelRequested        bool
	Hebi8InboxAckedBusSeq  int64
	InjectedHumanInputIDs  []string
	InjectedBusReceipts    []InjectedBusReceipt
	PublishedDeliveries    []PublishedDeliveryNotice
	Events                 []protocol.EventRecord
}

// IngestOutboxBatch processes an ordered attempt.outbox_batch inside a single BEGIN IMMEDIATE transaction.
// Enforces:
//  1. Strict contiguous outboxSeq == last_acked_outbox + 1 (stops immediately on any gap).
//  2. Same-transaction lease expiration check (never extends/projects an expired lease).
//  3. Per-frame active vs late_history projection isolation: once a frame transitions an attempt to
//     terminal (or its lease is already expired), all subsequent frames in the same batch go strictly
//     to late_history and NEVER mutate tasks, inbox_items, or annotations.
func (s *Store) IngestOutboxBatch(
	ctx context.Context,
	machineID, runnerInstanceID string,
	batch protocol.AttemptOutboxBatchFrame,
) (IngestOutboxResult, error) {
	var res IngestOutboxResult
	now := time.Now().UnixMilli()

	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		att, err := loadAttemptRecordTx(ctx, tx, batch.AttemptID)
		if err != nil {
			return err
		}
		if machineID != "" && att.MachineID != machineID {
			return fmt.Errorf("%w: attempt %s belongs to machine %s, not %s", ErrOwnershipMismatch, batch.AttemptID, att.MachineID, machineID)
		}
		if batch.LeaseToken == "" || att.LeaseToken != batch.LeaseToken {
			return fmt.Errorf("%w: invalid leaseToken for attempt %s", ErrForbidden, batch.AttemptID)
		}

		res.TaskID = att.TaskID

		var activeAttemptID sql.NullString
		var repoIdentity, mirrorBarePath string
		if err := tx.QueryRowContext(ctx, `
			SELECT t.active_attempt_id, p.repo_identity, p.mirror_bare_path
			FROM tasks t JOIN projects p ON p.project_id = t.project_id
			WHERE t.task_id = ?
		`, att.TaskID).Scan(&activeAttemptID, &repoIdentity, &mirrorBarePath); err != nil {
			return err
		}

		// B4 + Wave 3C: Enforce lease expiration inside the SAME BEGIN IMMEDIATE transaction even if scanner hasn't run yet,
		// and record terminal metadata so Hub immediately syncs mailbox presence, child progress, and hidden rollover settlement.
		if protocol.IsActiveAttemptState(att.State) && att.LeaseExpiresAt < now {
			if err := expireAttemptInTx(ctx, tx, &att, now, "outbox-lease-check", &res.Events); err != nil {
				return err
			}
			res.ExpiredDuringIngest = true
			res.TerminalAttemptID = att.AttemptID
			res.TerminalState = att.State
			res.TerminalAttemptTrigger = att.TriggerKind
			activeAttemptID.Valid = false
			activeAttemptID.String = ""
		}

		runnerRecvAt := batch.RunnerReceivedAt
		if runnerRecvAt <= 0 && len(batch.Items) > 0 {
			runnerRecvAt = int64Field(batch.Items[0].Payload, "runnerReceivedAt")
		}
		pendingOutboxAt := batch.OldestPendingOutboxAt
		if pendingOutboxAt < 0 {
			pendingOutboxAt = 0
		}

		initiallyActive := protocol.IsActiveAttemptState(att.State) && activeAttemptID.Valid && activeAttemptID.String == att.AttemptID
		sawLate := false
		sawActive := false

		acked := att.LastAckedOutbox

		for _, item := range batch.Items {
			if item.OutboxSeq <= acked {
				// Idempotent duplicate replay
				continue
			}
			if item.OutboxSeq != acked+1 {
				// Gap detected: STOP advancing watermark immediately so Runner retransmits from acked+1
				break
			}

			ts := item.TS
			if ts <= 0 {
				ts = now
			}

			// B4: Check active projection authority PER FRAME.
			frameActive := protocol.IsActiveAttemptState(att.State) && activeAttemptID.Valid && activeAttemptID.String == att.AttemptID
			if !frameActive {
				sawLate = true
				if err := applyLateHistoryItemTx(ctx, tx, att, repoIdentity, mirrorBarePath, item, ts, &res.Events); err != nil {
					return err
				}
			} else {
				sawActive = true
				if err := applyActiveOutboxItemTx(ctx, tx, &att, repoIdentity, mirrorBarePath, runnerInstanceID, item, ts, &res); err != nil {
					return err
				}
				if !protocol.IsActiveAttemptState(att.State) {
					activeAttemptID.Valid = false
					activeAttemptID.String = ""
				}
			}
			acked = item.OutboxSeq
		}

		if sawLate || (!initiallyActive && !sawActive) {
			res.AcceptedMode = protocol.OutboxModeLateHistory
			if att.State == protocol.AttemptExpired && att.ErrorCode == provisionalExpiredErrorCode {
				finalized, fErr := finalizeUnrecoveredExpiredAttemptTx(ctx, tx, att.AttemptID, "RUNNER_LEASE_LOST", now, false)
				if fErr != nil {
					return fErr
				}
				res.FinalizedExpired = res.FinalizedExpired || finalized
			}
		} else {
			res.AcceptedMode = protocol.OutboxModeActive
		}
		res.CancelRequested = res.CancelRequested || (att.CancelRequested && protocol.IsActiveAttemptState(att.State))

		if acked != att.LastAckedOutbox || runnerRecvAt > 0 || pendingOutboxAt != att.PendingOutboxAt || (runnerInstanceID != "" && att.RunnerInstanceID == "" && initiallyActive) {
			if initiallyActive && runnerInstanceID != "" {
				if _, err := tx.ExecContext(ctx, `
					UPDATE attempts
					SET last_acked_outbox = ?,
					    runner_instance_id = COALESCE(NULLIF(runner_instance_id, ''), ?),
					    runner_received_at = CASE WHEN runner_received_at = 0 AND ? > 0 THEN ? ELSE runner_received_at END,
					    pending_outbox_at = ?
					WHERE attempt_id = ?
				`, acked, runnerInstanceID, runnerRecvAt, runnerRecvAt, pendingOutboxAt, att.AttemptID); err != nil {
					return err
				}
			} else {
				if _, err := tx.ExecContext(ctx, `
					UPDATE attempts
					SET last_acked_outbox = ?,
					    runner_received_at = CASE WHEN runner_received_at = 0 AND ? > 0 THEN ? ELSE runner_received_at END,
					    pending_outbox_at = ?
					WHERE attempt_id = ?
				`, acked, runnerRecvAt, runnerRecvAt, pendingOutboxAt, att.AttemptID); err != nil {
					return err
				}
			}
		}

		res.AckedOutboxSeq = acked
		return nil
	})
	return res, err
}

func taskHasPriorDispatchedSessionTurnTx(ctx context.Context, tx *sql.Tx, taskID string, beforeAttemptNo int) bool {
	if beforeAttemptNo <= 1 {
		return false
	}
	var exists int
	err := tx.QueryRowContext(ctx, `
		SELECT 1 FROM attempts
		WHERE task_id = ?
		  AND attempt_no < ?
		  AND trigger_kind NOT IN ('rollover_seal', 'manual_import')
		  AND adapter IN ('agy', 'claude', 'codex')
		  AND (prompt_dispatched = 1 OR state IN ('succeeded', 'running', 'swarm_monitoring', 'waiting_approval'))
		LIMIT 1
	`, taskID, beforeAttemptNo).Scan(&exists)
	return err == nil
}

func applyLateHistoryItemTx(
	ctx context.Context,
	tx *sql.Tx,
	att AttemptRecord,
	repoIdentity, mirrorBarePath string,
	item protocol.OutboxItem,
	ts int64,
	events *[]protocol.EventRecord,
) error {
	payload := cloneMap(item.Payload)
	payload["late_arrival"] = true
	payload["lateFrameType"] = string(item.FrameType)

	switch item.FrameType {
	case protocol.OutboxFrameDeliveryPublished:
		deliveryID := stringField(item.Payload, "deliveryId")
		baseSHA := stringField(item.Payload, "baseSha")
		if baseSHA == "" {
			baseSHA = att.BaseSHA
		}
		headSHA := stringField(item.Payload, "headSha")
		gitRef := stringField(item.Payload, "gitRef")
		if gitRef == "" && deliveryID != "" {
			gitRef = "refs/orbit/deliveries/" + deliveryID
		}
		summary := stringField(item.Payload, "summary")
		manifest := extractDeliveryManifest(item.Payload)

		// Idempotent check for duplicate (delivery_id, head_sha)
		if deliveryID != "" {
			var existingHead string
			err := tx.QueryRowContext(ctx, `SELECT head_sha FROM deliveries WHERE delivery_id = ?`, deliveryID).Scan(&existingHead)
			if err == nil {
				return nil
			} else if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			// Reject reusing a delivery_id whose previous frozen snapshot still awaits cleanup.
			if err := checkDeliveryCleanupPendingTx(ctx, tx, deliveryID); err != nil {
				return err
			}
		}

		// Verify ref/mirror/blobs before inserting into deliveries (reject corrupt late records into audit only)
		verifiedManifest, verErr := verifyDeliveryPayloadTx(ctx, tx, att.ProjectID, mirrorBarePath, deliveryID, baseSHA, headSHA, gitRef, manifest, true)
		if verErr != nil {
			ev, inserted, err := insertEventIdempotentTx(ctx, tx, eventInsert{
				EventID:    item.EventID,
				StreamID:   "attempt:" + att.AttemptID,
				ProjectID:  att.ProjectID,
				TaskID:     att.TaskID,
				AttemptID:  att.AttemptID,
				ActorKind:  protocol.ActorSystem,
				ActorID:    "outbox-verifier",
				Kind:       protocol.EventAttemptStateChanged,
				Visibility: protocol.VisibilityAudit,
				Payload: map[string]any{
					"late_arrival":  true,
					"lateFrameType": string(item.FrameType),
					"deliveryId":    deliveryID,
					"rejected":      true,
					"reason":        verErr.Error(),
				},
				CreatedAt: ts,
			})
			if err != nil {
				return err
			}
			if inserted {
				*events = append(*events, ev)
			}
			return nil
		}

		kind := resolveDeliveryKind(protocol.DeliveryKind(stringField(item.Payload, "kind")), verifiedManifest)
		manifestBytes, _ := json.Marshal(normalizeManifest(verifiedManifest))

		// Insert strictly as late_arrival = 1 read-only history; NEVER touch tasks, inbox_items, or annotations!
		_, err := tx.ExecContext(ctx, `
			INSERT OR IGNORE INTO deliveries (
				delivery_id, project_id, task_id, attempt_id, source_machine_id,
				repo_identity, base_sha, head_sha, git_ref, kind, summary,
				manifest_json, verified_machines_json, ryugi_sync_state, late_arrival, pinned, created_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, '{}', 'none', 1, 1, ?)
		`, deliveryID, att.ProjectID, att.TaskID, att.AttemptID, att.MachineID,
			repoIdentity, baseSHA, headSHA, gitRef, string(kind), summary,
			string(manifestBytes), ts)
		if err != nil {
			return fmt.Errorf("insert late_history delivery: %w", err)
		}
		ev, inserted, err := insertEventIdempotentTx(ctx, tx, eventInsert{
			EventID:    item.EventID,
			StreamID:   "attempt:" + att.AttemptID,
			ProjectID:  att.ProjectID,
			TaskID:     att.TaskID,
			AttemptID:  att.AttemptID,
			ActorKind:  protocol.ActorRunner,
			ActorID:    att.MachineID,
			Kind:       protocol.EventDeliveryPublished,
			Visibility: protocol.VisibilityAudit,
			Payload: map[string]any{
				"deliveryId":   deliveryID,
				"baseSha":      baseSHA,
				"headSha":      headSHA,
				"summary":      summary,
				"late_arrival": true,
			},
			CreatedAt: ts,
		})
		if err != nil {
			return err
		}
		if inserted {
			*events = append(*events, ev)
		}
		return nil

	case protocol.OutboxFrameEvents:
		rawEvents := extractSubEvents(item)
		for idx, sub := range rawEvents {
			subID := sub.EventID
			if subID == "" {
				subID = fmt.Sprintf("%s:%d", item.EventID, idx)
			}
			vis := sub.Visibility
			if vis != protocol.VisibilityRawACP {
				vis = protocol.VisibilityAudit
			}
			subPayload := cloneMap(sub.Payload)
			subPayload["late_arrival"] = true
			subActorKind := sub.ActorKind
			if sub.Kind == protocol.EventContextDecision {
				// Late outbox decision frames from an already-closed attempt are audit-only
				// and MUST NEVER mutate active confirmed_human rules.
				subPayload["authority"] = string(protocol.AuthorityCandidateUnverified)
				if subActorKind == "" || subActorKind == protocol.ActorHuman {
					subActorKind = protocol.ActorAgent
				}
			}
			if rawUsage, ok := subPayload["tokenUsage"]; ok && rawUsage != nil {
				var usage *protocol.TokenUsage
				if b, mErr := json.Marshal(rawUsage); mErr == nil && json.Unmarshal(b, &usage) == nil && usage != nil {
					if _, uErr := tx.ExecContext(ctx, `
						UPDATE attempts SET token_usage_json = ? WHERE attempt_id = ?
					`, string(b), att.AttemptID); uErr != nil {
						return uErr
					}
				}
			}
			if boolField(subPayload, "sessionLocked") && att.WBSessionID != "" {
				lockedProvSID := stringField(subPayload, "providerSessionId")
				if _, uErr := tx.ExecContext(ctx, `
					UPDATE agent_sessions
					SET locked = 1, runtime_state = 'dead', last_activity_at = MAX(last_activity_at, ?)
					WHERE wb_session_id = ? AND (? = '' OR provider_session_id = ? OR COALESCE(provider_session_id, '') = '')
				`, ts, att.WBSessionID, lockedProvSID, lockedProvSID); uErr != nil {
					return uErr
				}
			}
			ev, inserted, err := insertEventIdempotentTx(ctx, tx, eventInsert{
				EventID:    subID,
				StreamID:   "attempt:" + att.AttemptID,
				ProjectID:  att.ProjectID,
				TaskID:     att.TaskID,
				AttemptID:  att.AttemptID,
				ActorKind:  subActorKind,
				ActorID:    sub.ActorID,
				Kind:       sub.Kind,
				Visibility: vis,
				Payload:    subPayload,
				CreatedAt:  sub.CreatedAt,
			})
			if err != nil {
				return err
			}
			if inserted {
				*events = append(*events, ev)
			}
		}
		return nil

	case protocol.OutboxFrameState:
		lateState := protocol.AttemptState(stringField(item.Payload, "state"))
		lateReset := protocol.SessionResetReason(stringField(item.Payload, "sessionResetReason"))
		if lateReset.IsValid() && taskHasPriorDispatchedSessionTurnTx(ctx, tx, att.TaskID, att.AttemptNo) {
			if _, rErr := tx.ExecContext(ctx, `
				UPDATE attempts
				SET session_reset_reason = CASE WHEN session_reset_reason = '' THEN ? ELSE session_reset_reason END
				WHERE attempt_id = ?
			`, string(lateReset), att.AttemptID); rErr != nil {
				return rErr
			}
		}
		var usageJSON string
		if raw := item.Payload["tokenUsage"]; raw != nil {
			delete(payload, "tokenUsage")
			var usage *protocol.TokenUsage
			if b, err := json.Marshal(raw); err == nil && json.Unmarshal(b, &usage) == nil && usage != nil {
				usageJSON = string(b)
				payload["tokenUsage"] = raw
			}
		}
		lateDisp := protocol.AttemptExecutionDisposition(stringField(item.Payload, "executionDisposition"))
		recvAt := int64Field(item.Payload, "runnerReceivedAt")
		errDetail := stringField(item.Payload, "errorDetail")
		if lateDisp == protocol.ExecutionConfirmedUnstarted && att.OutputDeliveryID == "" {
			if errDetail == "" {
				errDetail = "租约在开工前已过期，Runner 已确认未启动执行"
			}
			if _, err := tx.ExecContext(ctx, `
				UPDATE attempts
				SET execution_disposition = 'confirmed_unstarted',
				    error_code = 'LEASE_EXPIRED_UNSTARTED',
				    error_detail = ?,
				    token_usage_json = COALESCE(NULLIF(?, ''), token_usage_json),
				    runner_received_at = CASE WHEN runner_received_at = 0 AND ? > 0 THEN ? ELSE runner_received_at END
				WHERE attempt_id = ? AND state = 'expired' AND late_terminal_state = ''
			`, errDetail, usageJSON, recvAt, recvAt, att.AttemptID); err != nil {
				return err
			}
			_, _ = tx.ExecContext(ctx, `
				UPDATE inbox_items
				SET title = '任务租约超时 · 未启动执行', summary = ?, updated_at = ?
				WHERE inbox_id = ? AND state = 'open'
			`, errDetail, ts, "inb:blk:"+att.AttemptID)
			payload["executionDisposition"] = string(protocol.ExecutionConfirmedUnstarted)
		} else if lateState.IsValid() && !protocol.IsActiveAttemptState(lateState) {
			disp := protocol.ExecutionLateTerminal
			if lateState == protocol.AttemptSucceeded {
				disp = protocol.ExecutionLateCompleted
			}
			if _, err := tx.ExecContext(ctx, `
				UPDATE attempts
				SET execution_disposition = ?,
				    late_terminal_state = ?,
				    late_completed_at = CASE WHEN late_completed_at = 0 THEN ? ELSE late_completed_at END,
				    token_usage_json = COALESCE(NULLIF(?, ''), token_usage_json),
				    runner_received_at = CASE WHEN runner_received_at = 0 AND ? > 0 THEN ? ELSE runner_received_at END
				WHERE attempt_id = ?
			`, string(disp), string(lateState), ts, usageJSON, recvAt, recvAt, att.AttemptID); err != nil {
				return err
			}
			payload["executionDisposition"] = string(disp)
			payload["lateTerminalState"] = string(lateState)
		}
		ev, inserted, err := insertEventIdempotentTx(ctx, tx, eventInsert{
			EventID:    item.EventID,
			StreamID:   "attempt:" + att.AttemptID,
			ProjectID:  att.ProjectID,
			TaskID:     att.TaskID,
			AttemptID:  att.AttemptID,
			ActorKind:  protocol.ActorRunner,
			ActorID:    att.MachineID,
			Kind:       protocol.EventAttemptStateChanged,
			Visibility: protocol.VisibilityAudit,
			Payload:    payload,
			CreatedAt:  ts,
		})
		if err != nil {
			return err
		}
		if inserted {
			*events = append(*events, ev)
		}
		return nil

	default:
		// Any late approval/board frame goes ONLY into audit events with late_arrival=true
		ev, inserted, err := insertEventIdempotentTx(ctx, tx, eventInsert{
			EventID:    item.EventID,
			StreamID:   "attempt:" + att.AttemptID,
			ProjectID:  att.ProjectID,
			TaskID:     att.TaskID,
			AttemptID:  att.AttemptID,
			ActorKind:  protocol.ActorRunner,
			ActorID:    att.MachineID,
			Kind:       protocol.EventAttemptStateChanged,
			Visibility: protocol.VisibilityAudit,
			Payload:    payload,
			CreatedAt:  ts,
		})
		if err != nil {
			return err
		}
		if inserted {
			*events = append(*events, ev)
		}
		return nil
	}
}

func applyActiveOutboxItemTx(
	ctx context.Context,
	tx *sql.Tx,
	att *AttemptRecord,
	repoIdentity, mirrorBarePath, runnerInstanceID string,
	item protocol.OutboxItem,
	ts int64,
	res *IngestOutboxResult,
) error {
	switch item.FrameType {
	case protocol.OutboxFrameEvents:
		subEvents := extractSubEvents(item)
		sawMessageBatch := false
		sawPromptOutput := false
		for idx, sub := range subEvents {
			switch sub.Kind {
			case protocol.EventACPMessageBatch:
				sawMessageBatch = true
				sawPromptOutput = true
			case protocol.EventACPThoughtBatch,
				protocol.EventACPToolCall,
				protocol.EventACPToolCallUpdate:
				sawPromptOutput = true
			}
			subID := sub.EventID
			if subID == "" {
				if len(subEvents) == 1 && item.EventID != "" {
					subID = item.EventID
				} else {
					subID = fmt.Sprintf("%s:%d", item.EventID, idx)
				}
			}
			// Route agent/runner outbox context.decision events strictly through Hub quote verification
			// so unquoted claims are always downgraded to candidate_unverified and forged quotes are rejected.
			if sub.Kind == protocol.EventContextDecision {
				actorID := strings.TrimSpace(sub.ActorID)
				if actorID == "" {
					actorID = "agent:" + string(att.Adapter)
				}
				var decReq protocol.RecordContextDecisionRequest
				decOK := false
				if rawBytes, mErr := json.Marshal(sub.Payload); mErr == nil {
					if uErr := json.Unmarshal(rawBytes, &decReq); uErr == nil {
						decOK = true
					}
				}
				if decOK {
					_, ev, inserted, decErr := recordContextDecisionTx(ctx, tx, recordContextDecisionTxParams{
						EventID:             subID,
						TaskID:              att.TaskID,
						AttemptID:           att.AttemptID,
						ActorKind:           protocol.ActorAgent,
						ActorID:             actorID,
						ExplicitHumanAction: false,
						Idempotent:          true,
						CreatedAt:           sub.CreatedAt,
						Request:             decReq,
					})
					if decErr == nil {
						if inserted {
							res.Events = append(res.Events, ev)
						}
						continue
					}
					// Rejected/forged quote or invalid payload: audit only, never store as context.decision or wedge outbox.
					evAudit, insertedAudit, aErr := insertEventIdempotentTx(ctx, tx, eventInsert{
						EventID:    subID + ":rejected",
						StreamID:   "attempt:" + att.AttemptID,
						ProjectID:  att.ProjectID,
						TaskID:     att.TaskID,
						AttemptID:  att.AttemptID,
						ActorKind:  protocol.ActorSystem,
						ActorID:    "outbox-verifier",
						Kind:       protocol.EventAttemptStateChanged,
						Visibility: protocol.VisibilityAudit,
						Payload: map[string]any{
							"rejected":     true,
							"rejectedKind": string(protocol.EventContextDecision),
							"reason":       decErr.Error(),
						},
						CreatedAt: ts,
					})
					if aErr != nil {
						return aErr
					}
					if insertedAudit {
						res.Events = append(res.Events, evAudit)
					}
					continue
				}
				continue
			}
			streamID := sub.StreamID
			if streamID == "" {
				streamID = "task:" + att.TaskID
			}
			vis := sub.Visibility
			if att.TriggerKind.IsInternalRollover() && sub.Kind != protocol.EventSessionRollover && vis != protocol.VisibilityRawACP {
				vis = protocol.VisibilityAudit
			}
			ev, inserted, err := insertEventIdempotentTx(ctx, tx, eventInsert{
				EventID:    subID,
				StreamID:   streamID,
				ProjectID:  att.ProjectID,
				TaskID:     att.TaskID,
				AttemptID:  att.AttemptID,
				ActorKind:  sub.ActorKind,
				ActorID:    sub.ActorID,
				Kind:       sub.Kind,
				Visibility: vis,
				Payload:    sub.Payload,
				CreatedAt:  sub.CreatedAt,
			})
			if err != nil {
				return err
			}
			if inserted {
				res.Events = append(res.Events, ev)
				if !att.TriggerKind.IsInternalRollover() && sub.Kind == protocol.EventACPMessageBatch && stringField(sub.Payload, "source") == "bus_say" {
					if sayText := strings.TrimSpace(stringField(sub.Payload, "text")); sayText != "" {
						if nEv, nErr := advanceHumanNotifyTx(ctx, tx, att.TaskID, ev.Seq, "reply", sayText); nErr != nil {
							return nErr
						} else if nEv != nil {
							res.Events = append(res.Events, *nEv)
						}
					}
				}
			}
		}
		if sawMessageBatch && !att.PromptDispatched {
			if _, err := tx.ExecContext(ctx, `
				UPDATE attempts SET prompt_dispatched = 1 WHERE attempt_id = ? AND prompt_dispatched = 0
			`, att.AttemptID); err != nil {
				return err
			}
			att.PromptDispatched = true
		}
		if sawPromptOutput {
			if err := ackHebi8InboxForAttemptTx(ctx, tx, att, res); err != nil {
				return err
			}
		}
		return nil

	case protocol.OutboxFrameState:
		return applyStateFrameTx(ctx, tx, att, item, ts, res)

	case protocol.OutboxFrameInputInjected:
		return applyInputInjectedOutboxItemTx(ctx, tx, att, item, ts, res)

	case protocol.OutboxFrameApprovalRequest:
		if att.TriggerKind.IsInternalRollover() {
			return rejectInternalRolloverApprovalTx(ctx, tx, att, item, ts, res)
		}
		if err := ackHebi8InboxForAttemptTx(ctx, tx, att, res); err != nil {
			return err
		}
		return createApprovalTx(ctx, tx, *att, runnerInstanceID, item.Payload, ts, &res.Events)

	case protocol.OutboxFrameApprovalAck:
		approvalID := stringField(item.Payload, "approvalId")
		decisionID := stringField(item.Payload, "decisionId")
		outcome := protocol.ApprovalState(stringField(item.Payload, "outcome"))
		if boolField(item.Payload, "rpcCancelled") && outcome == protocol.ApprovalExpired {
			return cancelApprovalByRunnerTx(ctx, tx, att, runnerInstanceID, approvalID, ts, &res.Events)
		}
		return consumeApprovalAckByDecisionTx(ctx, tx, att.MachineID, runnerInstanceID, att.AttemptID, approvalID, decisionID, outcome, ts, &res.Events)

	case protocol.OutboxFrameDeliveryPublished:
		return applyDeliveryPublishedFrameTx(ctx, tx, att, repoIdentity, mirrorBarePath, item, ts, res)

	case protocol.OutboxFrameBoardAck:
		msgID := stringField(item.Payload, "messageId")
		memberName := stringField(item.Payload, "memberName")
		seq := int64Field(item.Payload, "seq")
		ev, err := markBoardMessageConsumedTx(ctx, tx, att.TaskID, msgID, seq, memberName, "", ts)
		if err != nil {
			return err
		}
		if ev != nil {
			res.Events = append(res.Events, *ev)
		}
		return nil

	case protocol.OutboxFrameBoardMessage:
		author := stringField(item.Payload, "authorName")
		if author == "" {
			author = "coordinator"
		}
		mention := stringField(item.Payload, "targetMention")
		body := stringField(item.Payload, "body")
		extKey := stringField(item.Payload, "externalKey")
		if extKey == "" {
			extKey = item.EventID
		}
		_, ev, err := insertBoardMessageTx(ctx, tx, att.TaskID, att.ProjectID, author, mention, body, extKey, boolField(item.Payload, "pinned"), ts)
		if err != nil {
			return err
		}
		if ev != nil {
			res.Events = append(res.Events, *ev)
		}
		return nil

	case protocol.OutboxFrameBoardMember:
		memberName := stringField(item.Payload, "memberName")
		if memberName == "" {
			return nil
		}
		state := protocol.BoardMemberState(stringField(item.Payload, "state"))
		if !state.IsValid() {
			state = protocol.BoardMemberWorking
		}
		step := stringField(item.Payload, "currentStep")
		consumedSeq := int64Field(item.Payload, "lastConsumedSeq")
		workerTaskID := stringField(item.Payload, "workerTaskId")
		machineID := stringField(item.Payload, "machineId")
		if machineID == "" {
			machineID = att.MachineID
		}
		adapter := protocol.Adapter(stringField(item.Payload, "adapter"))
		if adapter == "" {
			adapter = att.Adapter
		}
		ev, err := upsertBoardMemberTx(ctx, tx, protocol.BoardMemberCursor{
			TaskID:            att.TaskID,
			ProjectID:         att.ProjectID,
			MemberName:        memberName,
			MachineID:         machineID,
			Adapter:           adapter,
			State:             state,
			LastConsumedSeq:   consumedSeq,
			CurrentStep:       step,
			WorkerTaskID:      workerTaskID,
			SourceKind:        stringField(item.Payload, "sourceKind"),
			Role:              stringField(item.Payload, "role"),
			Brief:             stringField(item.Payload, "brief"),
			ExternalSessionID: stringField(item.Payload, "externalSessionId"),
			UpdatedAt:         ts,
		})
		if err != nil {
			return err
		}
		if ev != nil {
			res.Events = append(res.Events, *ev)
		}
		return nil

	default:
		return nil
	}
}

func ackHebi8InboxForAttemptTx(ctx context.Context, tx *sql.Tx, att *AttemptRecord, res *IngestOutboxResult) error {
	if att == nil || att.TriggerKind.IsInternalRollover() || strings.TrimSpace(att.Hebi8InboxAckJSON) == "" {
		return nil
	}
	var shownSeqs map[string]int64
	if uErr := json.Unmarshal([]byte(att.Hebi8InboxAckJSON), &shownSeqs); uErr == nil && len(shownSeqs) > 0 {
		busSeq, ackErr := ackHebi8InboxShownMapTx(ctx, tx, shownSeqs)
		if ackErr != nil {
			return fmt.Errorf("ack hebi8 inbox on attempt %s: %w", att.AttemptID, ackErr)
		}
		if busSeq > res.Hebi8InboxAckedBusSeq {
			res.Hebi8InboxAckedBusSeq = busSeq
		}
		if ev, evErr := insertEventTx(ctx, tx, eventInsert{
			StreamID:   "global",
			ActorKind:  protocol.ActorSystem,
			ActorID:    "runner:outbox",
			Kind:       protocol.EventHebi8InboxAcked,
			Visibility: protocol.VisibilityTimeline,
			Payload: map[string]any{
				"source":    "attempt_prompt_observed",
				"attemptId": att.AttemptID,
				"ackedSeq":  busSeq,
			},
			CreatedAt: time.Now().UnixMilli(),
		}); evErr != nil {
			return evErr
		} else {
			res.Events = append(res.Events, ev)
		}
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE attempts SET hebi8_inbox_ack_json = '' WHERE attempt_id = ?
	`, att.AttemptID); err != nil {
		return err
	}
	att.Hebi8InboxAckJSON = ""
	return nil
}

// rejectInternalRolloverApprovalTx enforces defense-in-depth so hidden rollover :seal/:renew
// attempts NEVER create user-visible approvals, inbox cards, waiting_approval states, or parent notices.
func rejectInternalRolloverApprovalTx(
	ctx context.Context,
	tx *sql.Tx,
	att *AttemptRecord,
	item protocol.OutboxItem,
	ts int64,
	res *IngestOutboxResult,
) error {
	const errCode = "ROLLOVER_PERMISSION_DENIED"
	const errDetail = "internal rollover turn requested permission; aborted for safe fallback"
	if _, err := tx.ExecContext(ctx, `
		UPDATE attempts
		SET state = 'failed',
		    error_code = ?,
		    error_detail = ?,
		    cancel_requested = 1,
		    cancel_reason_kind = COALESCE(NULLIF(cancel_reason_kind, ''), 'system'),
		    finished_at = ?
		WHERE attempt_id = ?
	`, errCode, errDetail, ts, att.AttemptID); err != nil {
		return err
	}
	att.State = protocol.AttemptFailed
	att.ErrorCode = errCode
	att.ErrorDetail = errDetail
	att.CancelRequested = true
	if strings.TrimSpace(att.CancelReasonKind) == "" {
		att.CancelReasonKind = "system"
	}

	if att.TriggerKind == protocol.TriggerRolloverSeal {
		if _, err := tx.ExecContext(ctx, `
			UPDATE tasks SET active_attempt_id = NULL
			WHERE task_id = ? AND active_attempt_id = ?
		`, att.TaskID, att.AttemptID); err != nil {
			return err
		}
	} else {
		if _, err := tx.ExecContext(ctx, `
			UPDATE tasks SET state = 'in_review', active_attempt_id = NULL, waiting_reason = NULL, version = version + 1
			WHERE task_id = ? AND active_attempt_id = ?
		`, att.TaskID, att.AttemptID); err != nil {
			return err
		}
	}
	if err := recordRolloverAttemptTerminalTx(ctx, tx, *att, protocol.AttemptFailed, errCode, errDetail, ts); err != nil {
		return err
	}
	if err := expirePendingApprovalsForAttemptTx(ctx, tx, att.AttemptID, ts, nil); err != nil {
		return err
	}
	res.TerminalAttemptID = att.AttemptID
	res.TerminalState = protocol.AttemptFailed
	res.TerminalAttemptTrigger = att.TriggerKind
	res.CancelRequested = true

	ev, inserted, err := insertEventIdempotentTx(ctx, tx, eventInsert{
		EventID:    item.EventID + ":rollover_perm_denied",
		StreamID:   "task:" + att.TaskID,
		ProjectID:  att.ProjectID,
		TaskID:     att.TaskID,
		AttemptID:  att.AttemptID,
		ActorKind:  protocol.ActorSystem,
		ActorID:    "rollover",
		Kind:       protocol.EventAttemptFinished,
		Visibility: protocol.VisibilityAudit,
		Payload: map[string]any{
			"state":       protocol.AttemptFailed,
			"errorCode":   errCode,
			"errorDetail": errDetail,
		},
		CreatedAt: ts,
	})
	if err != nil {
		return err
	}
	if inserted {
		res.Events = append(res.Events, ev)
	}
	return nil
}

func applyStateFrameTx(
	ctx context.Context,
	tx *sql.Tx,
	att *AttemptRecord,
	item protocol.OutboxItem,
	ts int64,
	res *IngestOutboxResult,
) error {
	newState := protocol.AttemptState(stringField(item.Payload, "state"))
	if !newState.IsValid() {
		return nil
	}

	provSID := stringField(item.Payload, "providerSessionId")
	worktree := stringField(item.Payload, "worktreePath")
	baseSHA := stringField(item.Payload, "baseSha")
	compSrc := stringField(item.Payload, "completionSource")
	stopReason := stringField(item.Payload, "stopReason")
	errCode := stringField(item.Payload, "errorCode")
	errDetail := stringField(item.Payload, "errorDetail")
	waitingReason := stringField(item.Payload, "waitingReason")
	resumeState := stringField(item.Payload, "resumeState")
	sessionLocked := boolField(item.Payload, "sessionLocked")
	resetReason := protocol.SessionResetReason(stringField(item.Payload, "sessionResetReason"))
	if !resetReason.IsValid() || (resetReason != "" && !taskHasPriorDispatchedSessionTurnTx(ctx, tx, att.TaskID, att.AttemptNo)) {
		resetReason = ""
	}
	unresolvedRejected := int64Field(item.Payload, "unresolvedRejectedToolCount")
	recvAt := int64Field(item.Payload, "runnerReceivedAt")
	execDisp := protocol.AttemptExecutionDisposition(stringField(item.Payload, "executionDisposition"))
	if !execDisp.IsValid() {
		execDisp = ""
	}

	// B1: Hub-side authoritative adjudication of succeeded claims.
	// - Abnormal ACP stop_reason (e.g. refusal / max_tokens / max_turn_requests) cannot succeed.
	// - Non-_scratch project / annotation turns MUST have a verified output_delivery_id before succeeding
	//   or marking queued annotations as addressed.
	// - Unresolved tool approval rejections require verification rather than clean success.
	//   Routine non-zero shell exit codes (e.g. grep/ls/test returning exit code 1) are recorded in telemetry
	//   but do NOT block clean end_turn completion or lock the session.
	isInternalRollover := att.TriggerKind.IsInternalRollover()
	if newState == protocol.AttemptSucceeded {
		if stopReason != "" && stopReason != "end_turn" {
			newState = protocol.AttemptFailed
			if errCode == "" {
				errCode = "ABNORMAL_STOP_REASON"
			}
			if errDetail == "" {
				errDetail = fmt.Sprintf("agent stopped with %s", stopReason)
			}
		} else if !isInternalRollover {
			var queuedAnnCount int
			_ = tx.QueryRowContext(ctx, `
				SELECT COUNT(*) FROM annotations
				WHERE triggered_attempt_id = ? AND status = 'queued'
			`, att.AttemptID).Scan(&queuedAnnCount)

			requiresDelivery := queuedAnnCount > 0 ||
				att.TriggerKind == protocol.TriggerAnnotationBatch
			if requiresDelivery && att.OutputDeliveryID == "" {
				newState = protocol.AttemptFailed
				if errCode == "" {
					errCode = "NO_VERIFIED_DELIVERY"
				}
				if errDetail == "" {
					errDetail = "批注修订轮未产出已核验变更，已释放未处理批注"
				}
			} else if unresolvedRejected > 0 {
				newState = protocol.AttemptNeedsVerification
				if errCode == "" {
					errCode = "UNRESOLVED_TOOL_FAILURE"
				}
				if errDetail == "" {
					errDetail = "本轮存在未解决的工具审批拒绝，请人工核对后再决定是否续跑"
				}
			}
		} else if unresolvedRejected > 0 {
			newState = protocol.AttemptFailed
			if errCode == "" {
				errCode = "ROLLOVER_TOOL_REJECTED"
			}
			if errDetail == "" {
				errDetail = "rollover internal turn had rejected tool call"
			}
		}
	}

	var tokenUsageVal any
	if tu, ok := item.Payload["tokenUsage"]; ok && tu != nil {
		if b, err := json.Marshal(tu); err == nil {
			tokenUsageVal = string(b)
		}
	}
	var folderChangesVal any
	if fc, ok := item.Payload["folderChanges"]; ok && fc != nil && !isInternalRollover {
		if b, err := json.Marshal(fc); err == nil {
			folderChangesVal = string(b)
		}
	}

	isTerminal := !protocol.IsActiveAttemptState(newState)
	if !isInternalRollover && newState == protocol.AttemptRunning {
		res.EnteredRunning = true
	}
	promptNotDelivered := isTerminal &&
		((newState == protocol.AttemptFailed || newState == protocol.AttemptCancelled) && boolField(item.Payload, "promptNotDelivered") ||
			(newState == protocol.AttemptExpired && execDisp == protocol.ExecutionConfirmedUnstarted)) &&
		att.OutputDeliveryID == ""
	promptDispatched := att.PromptDispatched ||
		newState == protocol.AttemptRunning ||
		newState == protocol.AttemptSwarmMonitoring ||
		newState == protocol.AttemptWaitingApproval ||
		newState == protocol.AttemptSucceeded ||
		newState == protocol.AttemptNeedsVerification
	if promptNotDelivered {
		promptDispatched = false
	}
	promptDispatchedInt := 0
	if promptDispatched {
		promptDispatchedInt = 1
	}
	resetPromptDispatchedInt := 0
	if promptNotDelivered {
		resetPromptDispatchedInt = 1
	}

	// Update agent_sessions metadata when provided, and advance last_synced_attempt_no atomically
	// when a prompt-dispatched attempt reaches terminal state.
	if att.WBSessionID != "" {
		sessState := protocol.SessionLive
		lockInt := 0
		if sessionLocked || (att.TriggerKind != protocol.TriggerRolloverSeal && newState == protocol.AttemptNeedsVerification) {
			sessState = protocol.SessionDead
			lockInt = 1
		}
		advanceSyncInt := 0
		if isTerminal && promptDispatched {
			advanceSyncInt = 1
		}
		_, err := tx.ExecContext(ctx, `
			UPDATE agent_sessions
			SET provider_session_id = CASE
			        WHEN ? != '' THEN ?
			        WHEN ? != '' AND ? != cwd THEN NULL
			        ELSE provider_session_id END,
			    cwd = COALESCE(NULLIF(?, ''), cwd),
			    runtime_state = ?,
			    locked = CASE
			        WHEN ? = 1 THEN 1
			        WHEN ? != '' AND ? != COALESCE(provider_session_id, '') THEN 0
			        ELSE locked END,
			    last_synced_attempt_no = CASE WHEN ? = 1 THEN MAX(last_synced_attempt_no, ?) ELSE last_synced_attempt_no END,
			    last_synced_decision_seq = CASE WHEN ? = 1 THEN MAX(last_synced_decision_seq, ?) ELSE last_synced_decision_seq END,
			    last_activity_at = ?
			WHERE wb_session_id = ?
		`, provSID, provSID, worktree, worktree, worktree, string(sessState), lockInt, provSID, provSID, advanceSyncInt, att.AttemptNo, advanceSyncInt, att.DispatchedDecisionSeq, ts, att.WBSessionID)
		if err != nil {
			return fmt.Errorf("update agent_session: %w", err)
		}
		if provSID != "" {
			att.ProviderSessionID = provSID
		} else if worktree != "" && worktree != att.SessionCWD {
			att.ProviderSessionID = ""
		}
		if worktree != "" {
			att.SessionCWD = worktree
		}
		if advanceSyncInt == 1 {
			if att.AttemptNo > att.SessionLastSyncedAttemptNo {
				att.SessionLastSyncedAttemptNo = att.AttemptNo
			}
			if att.DispatchedDecisionSeq > att.SessionLastSyncedDecisionSeq {
				att.SessionLastSyncedDecisionSeq = att.DispatchedDecisionSeq
			}
		}
	}

	var finishedAtVal any
	resetSettlement := 0
	if isTerminal {
		finishedAtVal = ts
		if !isInternalRollover && !(newState == protocol.AttemptCancelled && att.CancelReasonKind == "steer") {
			resetSettlement = 1
		}
	}
	var compSrcVal, errCodeVal, errDetailVal, resumeStateVal any
	if compSrc != "" && protocol.CompletionSource(compSrc).IsValid() {
		compSrcVal = compSrc
	}
	if errCode != "" {
		errCodeVal = errCode
	}
	if errDetail != "" {
		errDetailVal = errDetail
	}
	if resumeState != "" && protocol.ResumeState(resumeState).IsValid() {
		resumeStateVal = resumeState
	}

	// Atomically acknowledge persisted Hebi8 shown-inbox watermarks ONLY once the driver has
	// actually observed the prompt (explicit promptObserved=true, succeeded completion without
	// promptNotDelivered, or prior driver ACP output event) — NEVER on bare pre-prompt running!
	// Clear without acknowledging if the attempt terminates without prompt observation.
	clearHebi8InboxAck := 0
	if !isInternalRollover && strings.TrimSpace(att.Hebi8InboxAckJSON) != "" {
		promptObserved := !promptNotDelivered &&
			(boolField(item.Payload, "promptObserved") || newState == protocol.AttemptSucceeded)
		if promptObserved {
			var shownSeqs map[string]int64
			if uErr := json.Unmarshal([]byte(att.Hebi8InboxAckJSON), &shownSeqs); uErr == nil && len(shownSeqs) > 0 {
				busSeq, ackErr := ackHebi8InboxShownMapTx(ctx, tx, shownSeqs)
				if ackErr != nil {
					return fmt.Errorf("ack hebi8 inbox on attempt %s: %w", att.AttemptID, ackErr)
				}
				if busSeq > res.Hebi8InboxAckedBusSeq {
					res.Hebi8InboxAckedBusSeq = busSeq
				}
				if ev, evErr := insertEventTx(ctx, tx, eventInsert{
					StreamID:   "global",
					ActorKind:  protocol.ActorSystem,
					ActorID:    "runner:outbox",
					Kind:       protocol.EventHebi8InboxAcked,
					Visibility: protocol.VisibilityTimeline,
					Payload: map[string]any{
						"source":    "attempt_state",
						"attemptId": att.AttemptID,
						"ackedSeq":  busSeq,
					},
					CreatedAt: time.Now().UnixMilli(),
				}); evErr != nil {
					return evErr
				} else {
					res.Events = append(res.Events, ev)
				}
			}
			clearHebi8InboxAck = 1
			att.Hebi8InboxAckJSON = ""
		} else if isTerminal {
			clearHebi8InboxAck = 1
			att.Hebi8InboxAckJSON = ""
		}
	}

	if newState == protocol.AttemptExpired {
		if _, err := tx.ExecContext(ctx, `
			UPDATE attempts
			SET worktree_path = COALESCE(NULLIF(?, ''), worktree_path),
			    base_sha = COALESCE(NULLIF(?, ''), base_sha),
			    runner_received_at = CASE WHEN runner_received_at = 0 AND ? > 0 THEN ? ELSE runner_received_at END,
			    token_usage_json = COALESCE(?, token_usage_json),
			    folder_changes_json = COALESCE(?, folder_changes_json),
			    hebi8_inbox_ack_json = CASE WHEN ? = 1 THEN '' ELSE hebi8_inbox_ack_json END
			WHERE attempt_id = ?
		`, worktree, baseSHA, recvAt, recvAt, tokenUsageVal, folderChangesVal, clearHebi8InboxAck, att.AttemptID); err != nil {
			return fmt.Errorf("update pre-expiry attempt telemetry: %w", err)
		}
		if worktree != "" {
			att.WorktreePath = worktree
		}
		if baseSHA != "" {
			att.BaseSHA = baseSHA
		}
		if err := expireAttemptWithDispositionInTx(ctx, tx, att, ts, "runner:"+att.MachineID, execDisp, errCode, errDetail, &res.Events); err != nil {
			return err
		}
		res.TerminalAttemptID = att.AttemptID
		res.TerminalState = att.State
		res.TerminalAttemptTrigger = att.TriggerKind
		if att.State == protocol.AttemptCancelled && att.CancelReasonKind == "steer" {
			res.AutoConsumeQueue = true
			res.SteerInputID = att.SteerInputID
		}
		return nil
	}

	if _, err := tx.ExecContext(ctx, `
		UPDATE attempts
		SET state = ?,
		    prompt_dispatched = CASE WHEN ? = 1 THEN 0 WHEN ? = 1 THEN 1 ELSE prompt_dispatched END,
		    worktree_path = COALESCE(NULLIF(?, ''), worktree_path),
		    base_sha = COALESCE(NULLIF(?, ''), base_sha),
		    completion_source = COALESCE(?, completion_source),
		    error_code = COALESCE(?, error_code),
		    error_detail = COALESCE(?, error_detail),
		    execution_disposition = CASE WHEN ? != '' THEN ? ELSE execution_disposition END,
		    runner_received_at = CASE WHEN runner_received_at = 0 AND ? > 0 THEN ? ELSE runner_received_at END,
		    resume_state = COALESCE(?, resume_state),
		    token_usage_json = COALESCE(?, token_usage_json),
		    folder_changes_json = COALESCE(?, folder_changes_json),
		    finished_at = COALESCE(?, finished_at),
		    wave2_settled = CASE WHEN ? = 1 THEN 0 ELSE wave2_settled END,
		    hebi8_inbox_ack_json = CASE WHEN ? = 1 THEN '' ELSE hebi8_inbox_ack_json END,
		    session_reset_reason = CASE WHEN ? != '' THEN ? ELSE session_reset_reason END
		WHERE attempt_id = ?
	`, string(newState), resetPromptDispatchedInt, promptDispatchedInt, worktree, baseSHA, compSrcVal, errCodeVal, errDetailVal, string(execDisp), string(execDisp), recvAt, recvAt, resumeStateVal, tokenUsageVal, folderChangesVal, finishedAtVal, resetSettlement, clearHebi8InboxAck, string(resetReason), string(resetReason), att.AttemptID); err != nil {
		return fmt.Errorf("update attempt state: %w", err)
	}
	att.State = newState
	att.PromptDispatched = promptDispatched
	if worktree != "" {
		att.WorktreePath = worktree
	}
	if baseSHA != "" {
		att.BaseSHA = baseSHA
	}

	var revertedDeliveryIDs []string
	if isInternalRollover {
		// Hidden rollover attempts (:seal / :renew) must NEVER increment ready_version (unread),
		// create inbox cards, notify parent sessions, or auto-drain queues before Hub commits
		// rollover state transitions.
		if isTerminal {
			if newState == protocol.AttemptSucceeded {
				res.AttemptSucceeded = true
			}
			if newState == protocol.AttemptCancelled && att.CancelReasonKind == "steer" {
				res.SteerInputID = att.SteerInputID
			}
			if att.TriggerKind == protocol.TriggerRolloverSeal {
				drainFlag := 0
				var steerVal any
				if att.CancelReasonKind == "steer" {
					drainFlag = 1
					if att.SteerInputID != "" {
						steerVal = att.SteerInputID
					}
				}
				if _, err := tx.ExecContext(ctx, `
					UPDATE tasks
					SET active_attempt_id = NULL,
					    pending_queue_drain = CASE WHEN ? = 1 THEN 1 ELSE pending_queue_drain END,
					    pending_steer_input_id = COALESCE(?, pending_steer_input_id)
					WHERE task_id = ? AND active_attempt_id = ?
				`, drainFlag, steerVal, att.TaskID, att.AttemptID); err != nil {
					return err
				}
			} else {
				if _, err := tx.ExecContext(ctx, `
					UPDATE tasks
					SET state = 'in_review', active_attempt_id = NULL, waiting_reason = NULL, version = version + 1
					WHERE task_id = ? AND active_attempt_id = ?
				`, att.TaskID, att.AttemptID); err != nil {
					return err
				}
			}
			if err := recordRolloverAttemptTerminalTx(ctx, tx, *att, newState, errCode, errDetail, ts); err != nil {
				return err
			}
			if err := expirePendingApprovalsForAttemptTx(ctx, tx, att.AttemptID, ts, nil); err != nil {
				return err
			}
		} else if att.TriggerKind == protocol.TriggerRolloverRenew {
			if _, err := tx.ExecContext(ctx, `
				UPDATE tasks SET state = 'running', waiting_reason = NULL
				WHERE task_id = ? AND active_attempt_id = ?
			`, att.TaskID, att.AttemptID); err != nil {
				return err
			}
		}
	} else {
		// Project onto tasks, annotations, and inbox_items inside the SAME transaction
		switch newState {
		case protocol.AttemptPreparing, protocol.AttemptRunning, protocol.AttemptSwarmMonitoring:
			if _, err := tx.ExecContext(ctx, `
				UPDATE tasks SET state = 'running', waiting_reason = NULL, version = version + 1, updated_at = ?
				WHERE task_id = ? AND active_attempt_id = ?
			`, ts, att.TaskID, att.AttemptID); err != nil {
				return err
			}
			_, _ = tx.ExecContext(ctx, `
				UPDATE inbox_items SET state = 'resolved', resolved_at = ?, updated_at = ?
				WHERE inbox_id = ? AND state = 'open'
			`, ts, ts, "inb:blk:"+att.AttemptID)

		case protocol.AttemptWaitingResource:
			reason := waitingReason
			if reason == "" {
				reason = "等待执行机独占资源就绪"
			}
			if _, err := tx.ExecContext(ctx, `
				UPDATE tasks SET state = 'waiting_resource', waiting_reason = ?, version = version + 1, updated_at = ?
				WHERE task_id = ? AND active_attempt_id = ?
			`, reason, ts, att.TaskID, att.AttemptID); err != nil {
				return err
			}
			if err := upsertBlockedInboxTx(ctx, tx, att.ProjectID, att.TaskID, att.AttemptID, "等待物理资源", reason, 2, ts); err != nil {
				return err
			}

		case protocol.AttemptWaitingApproval:
			if _, err := tx.ExecContext(ctx, `
				UPDATE tasks SET state = 'waiting_approval', version = version + 1, updated_at = ?
				WHERE task_id = ? AND active_attempt_id = ?
			`, ts, att.TaskID, att.AttemptID); err != nil {
				return err
			}

		case protocol.AttemptSucceeded:
			res.AttemptSucceeded = true
			res.AutoConsumeQueue = true
			hubNow := time.Now().UnixMilli()
			// B9: Persist pending_queue_drain=1 inside the terminal transaction so Hub restarts
			// between Outbox commit and queue consumption still deterministically drain the queue.
			if _, err := tx.ExecContext(ctx, `
				UPDATE tasks
				SET state = 'in_review', active_attempt_id = NULL, waiting_reason = NULL,
				    pending_queue_drain = 1, pending_steer_input_id = NULL,
				    version = version + 1, ready_version = ready_version + 1, updated_at = MAX(?, updated_at + 1)
				WHERE task_id = ? AND active_attempt_id = ?
			`, hubNow, att.TaskID, att.AttemptID); err != nil {
				return err
			}
			_, _ = tx.ExecContext(ctx, `
				UPDATE inbox_items SET state = 'resolved', resolved_at = ?, updated_at = ?
				WHERE inbox_id = ? AND state = 'open'
			`, hubNow, hubNow, "inb:blk:"+att.AttemptID)
			if err := expirePendingApprovalsForAttemptTx(ctx, tx, att.AttemptID, hubNow, &res.Events); err != nil {
				return err
			}

			// B1: ONLY mark queued annotations addressed when a verified output delivery exists.
			if att.OutputDeliveryID != "" {
				affectedDeliveryIDs, err := lookupQueuedAnnotationDeliveryIDsTx(ctx, tx, att.AttemptID)
				if err != nil {
					return err
				}
				updRes, err := tx.ExecContext(ctx, `
					UPDATE annotations
					SET status = 'addressed', resolution_delivery_id = ?, resolved_at = ?
					WHERE triggered_attempt_id = ? AND status = 'queued'
				`, att.OutputDeliveryID, ts, att.AttemptID)
				if err != nil {
					return err
				}
				if n, _ := updRes.RowsAffected(); n > 0 {
					evAnn, inserted, err := insertEventIdempotentTx(ctx, tx, eventInsert{
						EventID:    item.EventID + ":ann",
						StreamID:   "task:" + att.TaskID,
						ProjectID:  att.ProjectID,
						TaskID:     att.TaskID,
						AttemptID:  att.AttemptID,
						ActorKind:  protocol.ActorRunner,
						ActorID:    att.MachineID,
						Kind:       protocol.EventAnnotationAddressed,
						Visibility: protocol.VisibilityTimeline,
						Payload: map[string]any{
							"count":                n,
							"resolutionDeliveryId": att.OutputDeliveryID,
							"deliveryIds":          affectedDeliveryIDs,
						},
						CreatedAt: ts,
					})
					if err != nil {
						return err
					}
					if inserted {
						res.Events = append(res.Events, evAnn)
					}
				}
			}

		case protocol.AttemptNeedsVerification:
			reason := errDetail
			if reason == "" {
				reason = waitingReason
			}
			if reason == "" {
				reason = "运行静默超时或状态未知，请人工核对时间线与现场后再决定是否重跑"
			}
			if _, err := tx.ExecContext(ctx, `
				UPDATE tasks
				SET state = 'in_review', active_attempt_id = NULL, waiting_reason = ?,
				    pending_queue_drain = 0, pending_steer_input_id = NULL,
				    version = version + 1, updated_at = ?
				WHERE task_id = ? AND active_attempt_id = ?
			`, reason, ts, att.TaskID, att.AttemptID); err != nil {
				return err
			}
			if err := expirePendingApprovalsForAttemptTx(ctx, tx, att.AttemptID, ts, &res.Events); err != nil {
				return err
			}
			if err := upsertBlockedInboxTx(ctx, tx, att.ProjectID, att.TaskID, att.AttemptID, "待核对现场 · 需要人工确认", reason, 1, ts); err != nil {
				return err
			}

		case protocol.AttemptFailed:
			reason := errDetail
			if reason == "" {
				reason = errCode
			}
			if _, err := tx.ExecContext(ctx, `
				UPDATE tasks
				SET state = 'failed', active_attempt_id = NULL, waiting_reason = ?,
				    pending_queue_drain = 0, pending_steer_input_id = NULL,
				    version = version + 1, updated_at = ?
				WHERE task_id = ? AND active_attempt_id = ?
			`, reason, ts, att.TaskID, att.AttemptID); err != nil {
				return err
			}
			if ids, err := lookupQueuedAnnotationDeliveryIDsTx(ctx, tx, att.AttemptID); err == nil && len(ids) > 0 {
				revertedDeliveryIDs = ids
			}
			if err := releaseQueuedAnnotationsTx(ctx, tx, att.AttemptID); err != nil {
				return err
			}
			if err := expirePendingApprovalsForAttemptTx(ctx, tx, att.AttemptID, ts, &res.Events); err != nil {
				return err
			}
			if err := upsertBlockedInboxTx(ctx, tx, att.ProjectID, att.TaskID, att.AttemptID, "任务执行失败", reason, 2, ts); err != nil {
				return err
			}

		case protocol.AttemptCancelled:
			drainFlag := 0
			var steerVal any
			isSteer := att.CancelReasonKind == "steer"
			if isSteer {
				res.AutoConsumeQueue = true
				res.SteerInputID = att.SteerInputID
				drainFlag = 1
				if att.SteerInputID != "" {
					steerVal = att.SteerInputID
				}
			}
			if _, err := tx.ExecContext(ctx, `
				UPDATE tasks
				SET state = 'cancelled', active_attempt_id = NULL, waiting_reason = NULL,
				    pending_queue_drain = ?, pending_steer_input_id = ?,
				    version = version + 1, updated_at = ?
				WHERE task_id = ? AND active_attempt_id = ?
			`, drainFlag, steerVal, ts, att.TaskID, att.AttemptID); err != nil {
				return err
			}
			if ids, err := lookupQueuedAnnotationDeliveryIDsTx(ctx, tx, att.AttemptID); err == nil && len(ids) > 0 {
				revertedDeliveryIDs = ids
			}
			if err := releaseQueuedAnnotationsTx(ctx, tx, att.AttemptID); err != nil {
				return err
			}
			if err := expirePendingApprovalsForAttemptTx(ctx, tx, att.AttemptID, ts, &res.Events); err != nil {
				return err
			}
			_, _ = tx.ExecContext(ctx, `
				UPDATE inbox_items SET state = 'resolved', resolved_at = ?, updated_at = ?
				WHERE inbox_id = ? AND state = 'open'
			`, ts, ts, "inb:blk:"+att.AttemptID)
			if !isSteer {
				cancelReason := strings.TrimSpace(errDetail)
				if cancelReason == "" {
					cancelReason = "attempt cancelled"
				}
				if err := skipChildParentNotificationsForTasksTx(ctx, tx, []string{att.TaskID}, att.AttemptID, "superseded by cancellation", ts); err != nil {
					return err
				}
				escalatedWorkers, err := closeReviewGatesOnTasksRemovedTx(ctx, tx, []string{att.TaskID}, false, cancelReason, ts)
				if err != nil {
					return err
				}
				seeds := append([]string{att.TaskID}, escalatedWorkers...)
				_, cascadeEvs, err := cancelDownstreamPipelineTasksTx(ctx, tx, seeds, att.TaskID, cancelReason, ts, true)
				if err != nil {
					return err
				}
				res.Events = append(res.Events, cascadeEvs...)
			}
		}
	}

	evKind := protocol.EventAttemptStateChanged
	evVis := protocol.VisibilityTimeline
	if isTerminal {
		res.TerminalAttemptID = att.AttemptID
		res.TerminalState = newState
		res.TerminalAttemptTrigger = att.TriggerKind
		evKind = protocol.EventAttemptFinished
		if !isInternalRollover {
			if newState == protocol.AttemptNeedsVerification || newState == protocol.AttemptFailed || newState == protocol.AttemptExpired {
				evVis = protocol.VisibilityInbox
			}
			if !(newState == protocol.AttemptCancelled && att.CancelReasonKind == "steer") {
				// Compare receipt time to the parent resume time on the same Hub clock.
				if err := enqueueChildParentNotificationTx(ctx, tx, att.TaskID, att.AttemptID, newState, time.Now().UnixMilli()); err != nil {
					return err
				}
			}
		}
	}
	if isInternalRollover {
		evVis = protocol.VisibilityAudit
	}
	evPayload := cloneMap(item.Payload)
	evPayload["state"] = newState
	delete(evPayload, "replyEventId")
	var replyDetail attemptReplyDetail
	isSilentCheckMode := att.TurnPresenceMode == protocol.TurnPresenceSubscribedWakeup ||
		att.TurnPresenceMode == protocol.TurnPresenceHebi8Patrol
	isSilentBackgroundCheck := false
	if newState == protocol.AttemptSucceeded && !isInternalRollover {
		detail, err := selectAttemptReplyDetailTx(ctx, tx, att.AttemptID)
		if err != nil {
			return err
		}
		replyDetail = detail
		isSilentBackgroundCheck = isSilentCheckMode && !replyDetail.hasBusSay && !replyDetail.hasHumanInTurnInput
		if !isSilentBackgroundCheck && replyDetail.reply.eventID != "" {
			evPayload["replyEventId"] = replyDetail.reply.eventID
		}
	}
	reply := replyDetail.reply
	if newState == protocol.AttemptCancelled && att.CancelReasonKind == "steer" {
		evPayload["cancelReasonKind"] = "steer"
	}
	if errCode != "" {
		evPayload["errorCode"] = errCode
	}
	if errDetail != "" {
		evPayload["errorDetail"] = errDetail
	}
	if len(revertedDeliveryIDs) > 0 {
		evPayload["revertedDeliveryIds"] = revertedDeliveryIDs
		evPayload["deliveryIds"] = revertedDeliveryIDs
	}
	ev, inserted, err := insertEventIdempotentTx(ctx, tx, eventInsert{
		EventID:    item.EventID,
		StreamID:   "task:" + att.TaskID,
		ProjectID:  att.ProjectID,
		TaskID:     att.TaskID,
		AttemptID:  att.AttemptID,
		ActorKind:  protocol.ActorRunner,
		ActorID:    att.MachineID,
		Kind:       evKind,
		Visibility: evVis,
		Payload:    evPayload,
		CreatedAt:  ts,
	})
	if err != nil {
		return err
	}
	if inserted {
		res.Events = append(res.Events, ev)
		if !isInternalRollover {
			if isTerminal && !(newState == protocol.AttemptCancelled && att.CancelReasonKind == "steer") {
				if !isSilentBackgroundCheck {
					detail := errDetail
					if detail == "" {
						detail = waitingReason
					}
					if detail == "" {
						detail = errCode
					}
					participatedSummary := buildAttemptFinishedParticipatedSummaryTx(ctx, tx, *att, newState, detail, reply.text)
					if err := touchHumanParticipatedEventTx(ctx, tx, att.TaskID, ev.Seq, participatedSummary); err != nil {
						return err
					}
					if newState == protocol.AttemptSucceeded && reply.eventID != "" && !reply.isBusSay && strings.TrimSpace(reply.text) != "" {
						if nEv, nErr := advanceHumanNotifyTx(ctx, tx, att.TaskID, ev.Seq, "completed", compactOneLineSummary(reply.text, 220)); nErr != nil {
							return nErr
						} else if nEv != nil {
							res.Events = append(res.Events, *nEv)
						}
					}
				}
			} else if newState == protocol.AttemptWaitingResource {
				reason := waitingReason
				if reason == "" {
					reason = "等待执行机独占资源就绪"
				}
				if err := touchHumanParticipatedEventTx(ctx, tx, att.TaskID, ev.Seq, "等待资源: "+reason); err != nil {
					return err
				}
			}
		}
	}
	if !isInternalRollover {
		if sessionTitle := stringField(item.Payload, "sessionTitle"); sessionTitle != "" {
			titleProvSID := provSID
			if titleProvSID == "" {
				titleProvSID = att.ProviderSessionID
			}
			if _, changed, renEv, rErr := applyAgentSessionTitleTx(ctx, tx, AgentSessionTitleParams{
				MachineID:         att.MachineID,
				TaskID:            att.TaskID,
				Adapter:           att.Adapter,
				WBSessionID:       att.WBSessionID,
				ProviderSessionID: titleProvSID,
				Title:             sessionTitle,
				ObservedAt:        int64Field(item.Payload, "sessionTitleAt"),
			}, ts); rErr != nil {
				return rErr
			} else if changed && renEv != nil {
				res.Events = append(res.Events, *renEv)
			}
		}
	}
	return nil
}

func lookupQueuedAnnotationDeliveryIDsTx(ctx context.Context, tx *sql.Tx, attemptID string) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT DISTINCT delivery_id FROM annotations
		WHERE triggered_attempt_id = ? AND status = 'queued'
	`, attemptID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		if id != "" {
			out = append(out, id)
		}
	}
	return out, rows.Err()
}

// verifyDeliveryPayloadTx enforces B12 strong delivery verification (gitRef, headSha, bare mirror ref/base/head,
// authoritative diff stats & Ryugi artifacts, and blob existence/size/on-disk presence + ref_count increment).
func verifyDeliveryPayloadTx(
	ctx context.Context,
	tx *sql.Tx,
	projectID, mirrorBarePath, deliveryID, baseSHA, headSHA, gitRef string,
	manifest protocol.DeliveryManifest,
	incrementBlobRefs bool,
) (protocol.DeliveryManifest, error) {
	if strings.TrimSpace(deliveryID) == "" {
		return manifest, fmt.Errorf("%w: deliveryId is required", ErrDeliveryVerifyFailed)
	}
	if strings.TrimSpace(headSHA) == "" {
		return manifest, fmt.Errorf("%w: headSha is required for delivery %s", ErrDeliveryVerifyFailed, deliveryID)
	}
	expectedRef := "refs/orbit/deliveries/" + deliveryID
	if gitRef == "" {
		gitRef = expectedRef
	}
	if gitRef != expectedRef {
		return manifest, fmt.Errorf("%w: gitRef %q must equal %q", ErrDeliveryVerifyFailed, gitRef, expectedRef)
	}

	outManifest := manifest
	if !protocol.IsVirtualProjectID(projectID) && strings.TrimSpace(mirrorBarePath) != "" {
		if strings.TrimSpace(baseSHA) == "" {
			return outManifest, fmt.Errorf("%w: baseSha is required for project delivery %s", ErrDeliveryVerifyFailed, deliveryID)
		}
		if err := gitops.VerifyMirrorDelivery(ctx, mirrorBarePath, deliveryID, baseSHA, headSHA); err != nil {
			if errors.Is(err, gitops.ErrDeliveryRefConflict) {
				return outManifest, fmt.Errorf("%w: %v", ErrConflict, err)
			}
			return outManifest, fmt.Errorf("%w: %v", ErrDeliveryVerifyFailed, err)
		}
		diffFiles, err := gitops.ComputeMirrorDiffStats(ctx, mirrorBarePath, baseSHA, headSHA)
		if err != nil {
			return outManifest, fmt.Errorf("%w: compute diff stats: %v", ErrDeliveryVerifyFailed, err)
		}
		ins, del := 0, 0
		for _, f := range diffFiles {
			ins += f.Insertions
			del += f.Deletions
		}
		outManifest.FilesChanged = len(diffFiles)
		outManifest.Insertions = ins
		outManifest.Deletions = del

		discovered, err := gitops.DiscoverRyugiArtifactsInMirror(ctx, mirrorBarePath, headSHA)
		if err != nil {
			return outManifest, fmt.Errorf("%w: discover ryugi artifacts: %v", ErrDeliveryVerifyFailed, err)
		}
		outManifest.RyugiArtifacts = discovered
	}

	// Verify all declared blobs exist in delivery_blobs, match size, exist on disk, and increment ref_count once per distinct sha256.
	distinctBlobs := map[string]int64{}
	for _, b := range outManifest.Blobs {
		if !blobSHA256Regex.MatchString(b.SHA256) {
			return outManifest, fmt.Errorf("%w: invalid blob sha256 %q", ErrBlobMismatch, b.SHA256)
		}
		if prev, dup := distinctBlobs[b.SHA256]; dup && prev != b.Size {
			return outManifest, fmt.Errorf("%w: conflicting sizes for blob %s", ErrBlobMismatch, b.SHA256)
		}
		distinctBlobs[b.SHA256] = b.Size
	}
	for sha, expectedSize := range distinctBlobs {
		var actualSize int64
		var storagePath string
		err := tx.QueryRowContext(ctx, `SELECT size_bytes, storage_path FROM delivery_blobs WHERE sha256 = ?`, sha).Scan(&actualSize, &storagePath)
		if errors.Is(err, sql.ErrNoRows) {
			return outManifest, fmt.Errorf("%w: blob %s not uploaded", ErrBlobMismatch, sha)
		}
		if err != nil {
			return outManifest, err
		}
		if actualSize != expectedSize {
			return outManifest, fmt.Errorf("%w: blob %s size mismatch (stored=%d manifest=%d)", ErrBlobMismatch, sha, actualSize, expectedSize)
		}
		if storagePath == "" {
			return outManifest, fmt.Errorf("%w: blob %s has empty storage path", ErrBlobMismatch, sha)
		}
		fi, err := os.Stat(storagePath)
		if err != nil {
			return outManifest, fmt.Errorf("%w: blob %s file missing on disk: %v", ErrBlobMismatch, sha, err)
		}
		if fi.Size() != expectedSize {
			return outManifest, fmt.Errorf("%w: blob %s file size mismatch on disk (%d != %d)", ErrBlobMismatch, sha, fi.Size(), expectedSize)
		}
		if incrementBlobRefs {
			if _, err := tx.ExecContext(ctx, `UPDATE delivery_blobs SET ref_count = ref_count + 1 WHERE sha256 = ?`, sha); err != nil {
				return outManifest, err
			}
		}
	}

	return outManifest, nil
}

func applyDeliveryPublishedFrameTx(
	ctx context.Context,
	tx *sql.Tx,
	att *AttemptRecord,
	repoIdentity, mirrorBarePath string,
	item protocol.OutboxItem,
	ts int64,
	res *IngestOutboxResult,
) error {
	deliveryID := stringField(item.Payload, "deliveryId")
	baseSHA := stringField(item.Payload, "baseSha")
	if baseSHA == "" {
		baseSHA = att.BaseSHA
	}
	headSHA := stringField(item.Payload, "headSha")
	gitRef := stringField(item.Payload, "gitRef")
	if gitRef == "" && deliveryID != "" {
		gitRef = "refs/orbit/deliveries/" + deliveryID
	}
	summary := stringField(item.Payload, "summary")
	manifest := extractDeliveryManifest(item.Payload)

	// B13 & NEW-4: Strictly idempotent handling ONLY for duplicate publication by the SAME attempt
	// with identical immutable ownership (project_id, task_id, attempt_id, base_sha, head_sha, git_ref).
	// A later attempt MUST NEVER bind an older attempt's deliveryId as its output_delivery_id.
	if deliveryID != "" {
		var exProjectID, exTaskID, exBaseSHA, exHeadSHA, exGitRef string
		var exAttemptID sql.NullString
		err := tx.QueryRowContext(ctx, `
			SELECT project_id, task_id, attempt_id, base_sha, head_sha, git_ref FROM deliveries WHERE delivery_id = ?
		`, deliveryID).Scan(&exProjectID, &exTaskID, &exAttemptID, &exBaseSHA, &exHeadSHA, &exGitRef)
		if err == nil {
			if exProjectID != att.ProjectID ||
				exTaskID != att.TaskID ||
				!exAttemptID.Valid || exAttemptID.String != att.AttemptID ||
				(baseSHA != "" && exBaseSHA != baseSHA) ||
				exHeadSHA != headSHA ||
				(gitRef != "" && exGitRef != gitRef) {
				return fmt.Errorf("%w: delivery %s already exists with conflicting attempt/ownership metadata", ErrConflict, deliveryID)
			}
			att.OutputDeliveryID = deliveryID
			if _, err := tx.ExecContext(ctx, `
				UPDATE attempts SET output_delivery_id = ?
				WHERE attempt_id = ? AND (output_delivery_id IS NULL OR output_delivery_id = '')
			`, deliveryID, att.AttemptID); err != nil {
				return err
			}
			// Idempotent no-op: do NOT re-open resolved inbox card, do NOT emit duplicate delivery.published event.
			return nil
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}

	// Atomically reject reusing a delivery_id whose previous frozen snapshot still awaits cleanup.
	if err := checkDeliveryCleanupPendingTx(ctx, tx, deliveryID); err != nil {
		return err
	}

	// B12: Verify mirror ref / headSha / baseSha / blobs before admitting delivery.
	verifiedManifest, err := verifyDeliveryPayloadTx(ctx, tx, att.ProjectID, mirrorBarePath, deliveryID, baseSHA, headSHA, gitRef, manifest, true)
	if err != nil {
		return err
	}

	kind := resolveDeliveryKind(protocol.DeliveryKind(stringField(item.Payload, "kind")), verifiedManifest)
	ryugiSyncState := protocol.RyugiSyncNone
	if len(verifiedManifest.RyugiArtifacts) > 0 {
		ryugiSyncState = protocol.RyugiSyncPending
	}
	manifestBytes, err := json.Marshal(normalizeManifest(verifiedManifest))
	if err != nil {
		return err
	}

	insRes, err := tx.ExecContext(ctx, `
		INSERT INTO deliveries (
			delivery_id, project_id, task_id, attempt_id, source_machine_id,
			repo_identity, base_sha, head_sha, git_ref, kind, summary,
			manifest_json, verified_machines_json, ryugi_sync_state, late_arrival, pinned, created_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, '{}', ?, 0, 1, ?)
	`, deliveryID, att.ProjectID, att.TaskID, att.AttemptID, att.MachineID,
		repoIdentity, baseSHA, headSHA, gitRef, string(kind), summary,
		string(manifestBytes), string(ryugiSyncState), ts)
	if err != nil {
		return fmt.Errorf("insert delivery from outbox: %w", err)
	}

	att.OutputDeliveryID = deliveryID
	if _, err := tx.ExecContext(ctx, `
		UPDATE attempts SET output_delivery_id = ? WHERE attempt_id = ?
	`, deliveryID, att.AttemptID); err != nil {
		return err
	}
	// B4: Strictly guard latest_delivery_id mutation by active_attempt_id = att.AttemptID.
	// Use Hub server clock for task/inbox projection timestamps so cross-machine Runner clock skew never leaks in.
	hubNow := time.Now().UnixMilli()
	if _, err := tx.ExecContext(ctx, `
		UPDATE tasks
		SET latest_delivery_id = ?, version = version + 1, ready_version = ready_version + 1, updated_at = MAX(?, updated_at + 1)
		WHERE task_id = ? AND active_attempt_id = ?
	`, deliveryID, hubNow, att.TaskID, att.AttemptID); err != nil {
		return err
	}

	inboxID := "inb:dlv:" + deliveryID
	shortHead := headSHA
	if len(shortHead) > 7 {
		shortHead = shortHead[:7]
	}
	inboxTitle := fmt.Sprintf("待审交付 · %s (%s)", att.ProjectID, shortHead)
	inboxSummary := summary
	if inboxSummary == "" {
		inboxSummary = fmt.Sprintf("+%d -%d · %d files", verifiedManifest.Insertions, verifiedManifest.Deletions, verifiedManifest.FilesChanged)
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO inbox_items (
			inbox_id, project_id, task_id, category, ref_id, title, summary,
			priority, state, created_at, updated_at
		) VALUES (?, ?, ?, 'delivery_review', ?, ?, ?, 2, 'open', ?, ?)
		ON CONFLICT(inbox_id) DO NOTHING
	`, inboxID, att.ProjectID, att.TaskID, deliveryID, inboxTitle, inboxSummary, hubNow, hubNow); err != nil {
		return err
	}

	if n, _ := insRes.RowsAffected(); n > 0 {
		res.PublishedDeliveries = append(res.PublishedDeliveries, PublishedDeliveryNotice{
			DeliveryID:     deliveryID,
			RyugiArtifacts: verifiedManifest.RyugiArtifacts,
		})
	}

	ev, inserted, err := insertEventIdempotentTx(ctx, tx, eventInsert{
		EventID:    item.EventID,
		StreamID:   "task:" + att.TaskID,
		ProjectID:  att.ProjectID,
		TaskID:     att.TaskID,
		AttemptID:  att.AttemptID,
		ActorKind:  protocol.ActorRunner,
		ActorID:    att.MachineID,
		Kind:       protocol.EventDeliveryPublished,
		Visibility: protocol.VisibilityInbox,
		Payload: map[string]any{
			"deliveryId":     deliveryID,
			"baseSha":        baseSHA,
			"headSha":        headSHA,
			"filesChanged":   verifiedManifest.FilesChanged,
			"insertions":     verifiedManifest.Insertions,
			"deletions":      verifiedManifest.Deletions,
			"ryugiArtifacts": verifiedManifest.RyugiArtifacts,
			"summary":        summary,
		},
		CreatedAt: ts,
	})
	if err != nil {
		return err
	}
	if inserted {
		res.Events = append(res.Events, ev)
		dlvSummary := fmt.Sprintf("交付 %s（%d 文件 +%d -%d）", deliveryID, verifiedManifest.FilesChanged, verifiedManifest.Insertions, verifiedManifest.Deletions)
		if s := compactOneLineSummary(summary, 200); s != "" {
			dlvSummary += ": " + s
		}
		if err := touchHumanParticipatedEventTx(ctx, tx, att.TaskID, ev.Seq, dlvSummary); err != nil {
			return err
		}
	}
	return nil
}

func insertEventIdempotentTx(ctx context.Context, tx *sql.Tx, e eventInsert) (protocol.EventRecord, bool, error) {
	if e.EventID == "" {
		e.EventID = newID("evt")
	}
	if e.CreatedAt == 0 {
		e.CreatedAt = time.Now().UnixMilli()
	}
	if e.Payload == nil {
		e.Payload = map[string]any{}
	}
	if e.ActorKind == "" || !e.ActorKind.IsValid() {
		e.ActorKind = protocol.ActorRunner
	}
	if e.ActorID == "" {
		e.ActorID = string(e.ActorKind)
	}
	if e.Visibility == "" || !e.Visibility.IsValid() {
		e.Visibility = protocol.VisibilityRawACP
	}
	payloadBytes, err := json.Marshal(e.Payload)
	if err != nil {
		return protocol.EventRecord{}, false, err
	}
	var pid, tid, aid any
	if e.ProjectID != "" {
		pid = e.ProjectID
	}
	if e.TaskID != "" {
		tid = e.TaskID
	}
	if e.AttemptID != "" {
		aid = e.AttemptID
	}
	res, err := tx.ExecContext(ctx, `
		INSERT OR IGNORE INTO events (
			event_id, stream_id, project_id, task_id, attempt_id,
			actor_kind, actor_id, kind, visibility, payload_json, created_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, e.EventID, e.StreamID, pid, tid, aid,
		string(e.ActorKind), e.ActorID, string(e.Kind), string(e.Visibility),
		string(payloadBytes), e.CreatedAt)
	if err != nil {
		return protocol.EventRecord{}, false, fmt.Errorf("insert event %s: %w", e.Kind, err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return protocol.EventRecord{}, false, nil
	}
	seq, err := res.LastInsertId()
	if err != nil {
		return protocol.EventRecord{}, false, err
	}
	return protocol.EventRecord{
		Seq:        seq,
		EventID:    e.EventID,
		StreamID:   e.StreamID,
		ProjectID:  e.ProjectID,
		TaskID:     e.TaskID,
		AttemptID:  e.AttemptID,
		ActorKind:  e.ActorKind,
		ActorID:    e.ActorID,
		Kind:       e.Kind,
		Visibility: e.Visibility,
		Payload:    e.Payload,
		CreatedAt:  e.CreatedAt,
	}, true, nil
}

func extractSubEvents(item protocol.OutboxItem) []eventInsert {
	if rawList, ok := item.Payload["events"].([]any); ok && len(rawList) > 0 {
		out := make([]eventInsert, 0, len(rawList))
		for _, entry := range rawList {
			m, ok := entry.(map[string]any)
			if !ok {
				continue
			}
			out = append(out, mapToEventInsert(m, item.TS))
		}
		return out
	}
	return []eventInsert{mapToEventInsert(item.Payload, item.TS)}
}

func mapToEventInsert(m map[string]any, fallbackTS int64) eventInsert {
	e := eventInsert{
		EventID:    stringField(m, "eventId"),
		StreamID:   stringField(m, "streamId"),
		ActorKind:  protocol.ActorKind(stringField(m, "actorKind")),
		ActorID:    stringField(m, "actorId"),
		Kind:       protocol.EventKind(stringField(m, "kind")),
		Visibility: protocol.EventVisibility(stringField(m, "visibility")),
		CreatedAt:  int64Field(m, "createdAt"),
	}
	if e.CreatedAt <= 0 {
		e.CreatedAt = fallbackTS
	}
	if e.Kind == "" {
		e.Kind = protocol.EventACPMessageBatch
	}
	if e.ActorKind == "" {
		e.ActorKind = protocol.ActorAgent
	}
	if e.Visibility == "" {
		e.Visibility = protocol.VisibilityRawACP
	}
	if subP, ok := m["payload"].(map[string]any); ok {
		e.Payload = cloneMap(subP)
	} else {
		e.Payload = cloneMap(m)
	}
	return e
}

func extractDeliveryManifest(payload map[string]any) protocol.DeliveryManifest {
	var m protocol.DeliveryManifest
	if raw, ok := payload["manifest"]; ok && raw != nil {
		if b, err := json.Marshal(raw); err == nil {
			_ = json.Unmarshal(b, &m)
		}
	}
	if len(m.Blobs) == 0 {
		if rawBlobs, ok := payload["blobs"]; ok && rawBlobs != nil {
			if b, err := json.Marshal(rawBlobs); err == nil {
				_ = json.Unmarshal(b, &m.Blobs)
			}
		}
	}
	return m
}

func stringField(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	if v, ok := m[key].(string); ok {
		return strings.TrimSpace(v)
	}
	return ""
}

func boolField(m map[string]any, key string) bool {
	if m == nil {
		return false
	}
	if v, ok := m[key].(bool); ok {
		return v
	}
	return false
}

func int64Field(m map[string]any, key string) int64 {
	if m == nil {
		return 0
	}
	switch v := m[key].(type) {
	case int64:
		return v
	case int:
		return int64(v)
	case float64:
		return int64(v)
	case json.Number:
		n, _ := v.Int64()
		return n
	case string:
		n, _ := strconv.ParseInt(v, 10, 64)
		return n
	default:
		return 0
	}
}

func cloneMap(m map[string]any) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}
