package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"strings"
	"time"
)

// CancelReasonPrewarmRelease identifies an internal empty voice_prewarm standby shell release
// that cancels only the unused attempt without marking the parent task or its mailbox cancelled.
const CancelReasonPrewarmRelease = "prewarm_release"

func isNonTaskCancelReason(kind string) bool {
	return kind == "steer" || kind == CancelReasonPrewarmRelease
}

func restoredTaskStateAfterPrewarmRelease(att AttemptRecord) (protocol.TaskState, any) {
	if att.TriggerPayloadJSON != "" {
		var tp map[string]any
		if json.Unmarshal([]byte(att.TriggerPayloadJSON), &tp) == nil {
			st := protocol.TaskState(strings.TrimSpace(stringField(tp, "prewarmPrevTaskState")))
			switch st {
			case protocol.TaskStateInReview, protocol.TaskStateDone, protocol.TaskStateFailed, protocol.TaskStateCancelled:
				var waitVal any
				if wr := strings.TrimSpace(stringField(tp, "prewarmPrevWaitingReason")); wr != "" {
					waitVal = wr
				}
				return st, waitVal
			}
		}
	}
	return protocol.TaskStateInReview, nil
}

func hasQueuedPendingInputsTx(ctx context.Context, tx *sql.Tx, taskID string) (bool, error) {
	var exists int
	err := tx.QueryRowContext(ctx, `
		SELECT EXISTS(SELECT 1 FROM task_pending_inputs WHERE task_id = ? AND state = 'queued')
	`, taskID).Scan(&exists)
	return exists != 0, err
}

// CancelTaskResult reports how a cancel request was handled.
type CancelTaskResult struct {
	Attempt          AttemptRecord
	CancelledNow     bool
	NeedsRunnerSend  bool
	AutoConsumeQueue bool
	AffectedTaskIDs  []string
	ReplayedReceipt  *protocol.PAActionResult
	Events           []protocol.EventRecord
}

// CancelTaskActiveAttempt either immediately cancels a never-dispatched leased attempt
// or persists cancel_requested=1 so Hub sends attempt.cancel and retries across reconnects/frames.
func (s *Store) CancelTaskActiveAttempt(ctx context.Context, taskID, actorID, reason string, forceImmediate bool) (CancelTaskResult, error) {
	return s.CancelTaskActiveAttemptWithIdempotency(ctx, taskID, actorID, reason, forceImmediate, nil)
}

// FailUndispatchedAttempt atomically marks a never-dispatched leased attempt as failed and
// clears tasks.active_attempt_id so prompt/opening preparation errors never leave a zombie
// leased attempt blocking subsequent turns.
func (s *Store) FailUndispatchedAttempt(ctx context.Context, attemptID, errorCode, errorDetail string) ([]protocol.EventRecord, error) {
	var events []protocol.EventRecord
	now := time.Now().UnixMilli()
	if strings.TrimSpace(errorCode) == "" {
		errorCode = "ERR_DISPATCH_PREPARE"
	}
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		att, err := loadAttemptRecordTx(ctx, tx, attemptID)
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		// Only transition leased attempts that were never dispatched to a runner.
		if att.State != protocol.AttemptLeased || att.RunnerInstanceID != "" {
			return nil
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE attempts
			SET state = 'failed', error_code = ?, error_detail = ?, finished_at = ?, wave2_settled = 0
			WHERE attempt_id = ? AND state = 'leased'
		`, errorCode, errorDetail, now, att.AttemptID); err != nil {
			return err
		}
		if err := deleteBusWakeReceiptsForAttemptTx(ctx, tx, att.AttemptID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE tasks
			SET state = 'failed', active_attempt_id = NULL, waiting_reason = NULL,
			    pending_queue_drain = 0, pending_steer_input_id = NULL,
			    version = version + 1, ready_version = ready_version + 1, updated_at = ?
			WHERE task_id = ? AND active_attempt_id = ?
		`, now, att.TaskID, att.AttemptID); err != nil {
			return err
		}
		revertedDeliveryIDs, _ := lookupQueuedAnnotationDeliveryIDsTx(ctx, tx, att.AttemptID)
		if err := releaseQueuedAnnotationsTx(ctx, tx, att.AttemptID); err != nil {
			return err
		}
		if err := expirePendingApprovalsForAttemptTx(ctx, tx, att.AttemptID, now, &events); err != nil {
			return err
		}
		if err := enqueueChildParentNotificationTx(ctx, tx, att.TaskID, att.AttemptID, protocol.AttemptFailed, now); err != nil {
			return err
		}
		ev1Payload := map[string]any{
			"state":       protocol.AttemptFailed,
			"errorCode":   errorCode,
			"errorDetail": errorDetail,
		}
		if len(revertedDeliveryIDs) > 0 {
			ev1Payload["revertedDeliveryIds"] = revertedDeliveryIDs
			ev1Payload["deliveryIds"] = revertedDeliveryIDs
		}
		ev1, err := insertEventTx(ctx, tx, eventInsert{
			StreamID:   "task:" + att.TaskID,
			ProjectID:  att.ProjectID,
			TaskID:     att.TaskID,
			AttemptID:  att.AttemptID,
			ActorKind:  protocol.ActorSystem,
			ActorID:    "hub",
			Kind:       protocol.EventAttemptFinished,
			Visibility: protocol.VisibilityTimeline,
			Payload:    ev1Payload,
			CreatedAt:  now,
		})
		if err != nil {
			return err
		}
		failSum := buildAttemptFinishedParticipatedSummaryTx(ctx, tx, att, protocol.AttemptFailed, errorDetail, "")
		if err := touchHumanParticipatedEventTx(ctx, tx, att.TaskID, ev1.Seq, failSum); err != nil {
			return err
		}
		ev2, err := insertEventTx(ctx, tx, eventInsert{
			StreamID:   "task:" + att.TaskID,
			ProjectID:  att.ProjectID,
			TaskID:     att.TaskID,
			AttemptID:  att.AttemptID,
			ActorKind:  protocol.ActorSystem,
			ActorID:    "hub",
			Kind:       protocol.EventTaskStateChanged,
			Visibility: protocol.VisibilityTimeline,
			Payload: map[string]any{
				"state":     protocol.TaskStateFailed,
				"errorCode": errorCode,
			},
			CreatedAt: now,
		})
		if err != nil {
			return err
		}
		events = append(events, ev1, ev2)
		return nil
	})
	return events, err
}

// CancelTaskActiveAttemptWithIdempotency performs cancel + PA idempotency receipt verification/storage
// inside a single BEGIN IMMEDIATE transaction (NEW-3).
func (s *Store) CancelTaskActiveAttemptWithIdempotency(ctx context.Context, taskID, actorID, reason string, forceImmediate bool, idemp *PAActionIdempotencySpec) (CancelTaskResult, error) {
	return s.CancelTaskActiveAttemptWithGuard(ctx, taskID, actorID, reason, forceImmediate, idemp, nil)
}

// CancelTaskActiveAttemptWithGuard cancels a task's active attempt while optionally verifying
// runner parent control + descendant scope atomically inside the same write transaction (P1-1).
func (s *Store) CancelTaskActiveAttemptWithGuard(ctx context.Context, taskID, actorID, reason string, forceImmediate bool, idemp *PAActionIdempotencySpec, guard *RunnerParentControlGuard) (CancelTaskResult, error) {
	var res CancelTaskResult
	now := time.Now().UnixMilli()
	if actorID == "" {
		actorID = "human"
	}

	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		if guard != nil {
			if err := verifyRunnerParentControlTx(ctx, tx, guard); err != nil {
				return err
			}
			isDirectChild, err := isDirectChildTaskTx(ctx, tx, guard.ParentTaskID, taskID)
			if err != nil {
				return err
			}
			if !isDirectChild {
				return fmt.Errorf("%w: task %s is not a direct child of top-level parent %s", ErrForbidden, taskID, guard.ParentTaskID)
			}
		}
		if prevReceipt, found, err := lookupPAActionReceiptTx(ctx, tx, idemp); err != nil {
			return err
		} else if found {
			res.ReplayedReceipt = prevReceipt
			return nil
		}

		var activeAttID sql.NullString
		var archivedAt sql.NullInt64
		var projectID, taskStateStr string
		err := tx.QueryRowContext(ctx, `SELECT project_id, state, active_attempt_id, archived_at FROM tasks WHERE task_id = ?`, taskID).Scan(&projectID, &taskStateStr, &activeAttID, &archivedAt)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: task %s", ErrNotFound, taskID)
		}
		if err != nil {
			return err
		}
		if !activeAttID.Valid || activeAttID.String == "" {
			if !archivedAt.Valid && protocol.TaskState(taskStateStr) == protocol.TaskStateQueued {
				waitingPipe, wErr := hasActiveIncomingPipelineEdgeTx(ctx, tx, taskID)
				if wErr != nil {
					return wErr
				}
				if waitingPipe {
					cancelReason := strings.TrimSpace(reason)
					if cancelReason == "" {
						cancelReason = "cancelled while waiting on predecessor pipeline task"
					}
					if _, err := tx.ExecContext(ctx, `
						UPDATE tasks
						SET state = 'cancelled', waiting_reason = ?, pending_queue_drain = 0, pending_steer_input_id = NULL,
						    version = version + 1, updated_at = ?
						WHERE task_id = ? AND state = 'queued' AND active_attempt_id IS NULL
					`, cancelReason, now, taskID); err != nil {
						return err
					}
					evCancel, err := insertEventTx(ctx, tx, eventInsert{
						StreamID:   "task:" + taskID,
						ProjectID:  projectID,
						TaskID:     taskID,
						ActorKind:  protocol.ActorHuman,
						ActorID:    actorID,
						Kind:       protocol.EventTaskCancelled,
						Visibility: protocol.VisibilityTimeline,
						Payload: map[string]any{
							"reason": cancelReason,
						},
						CreatedAt: now,
					})
					if err != nil {
						return err
					}
					res.Events = append(res.Events, evCancel)
					if err := touchHumanParticipatedEventTx(ctx, tx, taskID, evCancel.Seq, "已取消: "+cancelReason); err != nil {
						return err
					}
					escalatedWorkers, err := closeReviewGatesOnTasksRemovedTx(ctx, tx, []string{taskID}, false, cancelReason, now)
					if err != nil {
						return err
					}
					if err := skipChildParentNotificationsForTasksTx(ctx, tx, []string{taskID}, "", cancelReason, now); err != nil {
						return err
					}
					seeds := append([]string{taskID}, escalatedWorkers...)
					cascadedIDs, cascadeEvs, err := cancelDownstreamPipelineTasksTx(ctx, tx, seeds, taskID, cancelReason, now, true)
					if err != nil {
						return err
					}
					res.Events = append(res.Events, cascadeEvs...)
					res.AffectedTaskIDs = dedupeStrings(append(seeds, cascadedIDs...))
					res.CancelledNow = true
					res.NeedsRunnerSend = false
					if idemp != nil && strings.TrimSpace(idemp.Key) != "" {
						receipt := protocol.PAActionResult{
							Action:  idemp.Action,
							Status:  "ok",
							Summary: fmt.Sprintf("已取消等待前置流水线的任务 %s", taskID),
							Data: map[string]any{
								"taskId": taskID,
							},
						}
						if err := savePAActionReceiptTx(ctx, tx, idemp, receipt, now); err != nil {
							return err
						}
					}
					return nil
				}
			}
			return fmt.Errorf("%w: task %s has no active attempt", ErrConflict, taskID)
		}

		att, err := loadAttemptRecordTx(ctx, tx, activeAttID.String)
		if err != nil {
			return err
		}
		if err := persistHumanCancelIntentTx(ctx, tx, att, actorID, reason, now, forceImmediate, &res); err != nil {
			return err
		}

		if idemp != nil && strings.TrimSpace(idemp.Key) != "" {
			receipt := protocol.PAActionResult{
				Action:  idemp.Action,
				Status:  "ok",
				Summary: fmt.Sprintf("已请求取消任务 %s（attempt=%s）", taskID, att.AttemptID),
				Data: map[string]any{
					"taskId":    taskID,
					"attemptId": att.AttemptID,
				},
			}
			if err := savePAActionReceiptTx(ctx, tx, idemp, receipt, now); err != nil {
				return err
			}
		}
		return nil
	})
	return res, err
}

func persistHumanCancelIntentTx(
	ctx context.Context,
	tx *sql.Tx,
	att AttemptRecord,
	actorID, reason string,
	now int64,
	forceImmediate bool,
	res *CancelTaskResult,
) error {
	if _, err := tx.ExecContext(ctx, `
		UPDATE attempts
		SET cancel_requested = 1,
		    cancel_reason_kind = 'human',
		    steer_input_id = NULL
		WHERE attempt_id = ?
	`, att.AttemptID); err != nil {
		return err
	}
	att.CancelRequested = true
	att.CancelReasonKind = "human"
	att.SteerInputID = ""
	res.Attempt = att

	// B10: Only cancel immediately without runner confirmation when explicitly forced
	// OR when the leased attempt has NEVER been dispatched to any runner_instance_id.
	neverDispatched := att.State == protocol.AttemptLeased && att.RunnerInstanceID == ""
	if !forceImmediate && !neverDispatched {
		res.NeedsRunnerSend = true
		return nil
	}
	affected, _, err := cancelAttemptWithAffectedTx(ctx, tx, att, actorID, reason, now, &res.Events)
	if err != nil {
		return err
	}
	res.AffectedTaskIDs = affected
	res.CancelledNow = true
	res.NeedsRunnerSend = !neverDispatched
	return nil
}

func cancelAttemptTx(ctx context.Context, tx *sql.Tx, att AttemptRecord, actorID, reason string, now int64, events *[]protocol.EventRecord) error {
	_, _, err := cancelAttemptWithAffectedTx(ctx, tx, att, actorID, reason, now, events)
	return err
}

func cancelAttemptWithAffectedTx(ctx context.Context, tx *sql.Tx, att AttemptRecord, actorID, reason string, now int64, events *[]protocol.EventRecord) ([]string, []string, error) {
	isNonTaskCancel := isNonTaskCancelReason(att.CancelReasonKind)
	settledValue := 0
	if isNonTaskCancel {
		settledValue = 1
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE attempts
		SET state = 'cancelled', error_code = 'CANCELLED', error_detail = ?, finished_at = ?, wave2_settled = ?
		WHERE attempt_id = ?
	`, reason, now, settledValue, att.AttemptID); err != nil {
		return nil, nil, err
	}
	if att.PromptDispatched && att.WBSessionID != "" {
		if _, err := tx.ExecContext(ctx, `
			UPDATE agent_sessions
			SET last_synced_attempt_no = MAX(last_synced_attempt_no, ?)
			WHERE wb_session_id = ?
		`, att.AttemptNo, att.WBSessionID); err != nil {
			return nil, nil, err
		}
	}

	isSteer := att.CancelReasonKind == "steer"
	isPrewarmRelease := att.CancelReasonKind == CancelReasonPrewarmRelease
	targetTaskState := protocol.TaskStateCancelled
	var targetWaitReason any
	drainFlag := 0
	var steerVal any
	if isSteer && att.SteerInputID != "" {
		drainFlag = 1
		steerVal = att.SteerInputID
	} else if isPrewarmRelease {
		targetTaskState, targetWaitReason = restoredTaskStateAfterPrewarmRelease(att)
		if targetTaskState != protocol.TaskStateCancelled && targetTaskState != protocol.TaskStateFailed {
			hasQueued, qErr := hasQueuedPendingInputsTx(ctx, tx, att.TaskID)
			if qErr != nil {
				return nil, nil, qErr
			}
			if hasQueued {
				drainFlag = 1
			}
		}
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE tasks
		SET state = ?, active_attempt_id = NULL, waiting_reason = ?,
		    pending_queue_drain = ?, pending_steer_input_id = ?,
		    version = version + 1, updated_at = ?
		WHERE task_id = ? AND active_attempt_id = ?
	`, string(targetTaskState), targetWaitReason, drainFlag, steerVal, now, att.TaskID, att.AttemptID); err != nil {
		return nil, nil, err
	}
	// Release any queued annotations tied to this attempt back to 'open' and report affected deliveries (S6)
	revertedDeliveryIDs, _ := lookupQueuedAnnotationDeliveryIDsTx(ctx, tx, att.AttemptID)
	if err := releaseQueuedAnnotationsTx(ctx, tx, att.AttemptID); err != nil {
		return nil, nil, err
	}
	// Expire any pending approvals on this attempt & resolve their inbox cards
	if err := expirePendingApprovalsForAttemptTx(ctx, tx, att.AttemptID, now, events); err != nil {
		return nil, nil, err
	}
	_, _ = tx.ExecContext(ctx, `
		UPDATE inbox_items SET state = 'resolved', resolved_at = ?, updated_at = ?
		WHERE inbox_id = ? AND state = 'open'
	`, now, now, "inb:blk:"+att.AttemptID)

	ev1Payload := map[string]any{
		"state":  protocol.AttemptCancelled,
		"reason": reason,
	}
	if isNonTaskCancel {
		ev1Payload["cancelReasonKind"] = att.CancelReasonKind
	}
	if len(revertedDeliveryIDs) > 0 {
		ev1Payload["revertedDeliveryIds"] = revertedDeliveryIDs
		ev1Payload["deliveryIds"] = revertedDeliveryIDs
	}
	ev1, err := insertEventTx(ctx, tx, eventInsert{
		StreamID:   "task:" + att.TaskID,
		ProjectID:  att.ProjectID,
		TaskID:     att.TaskID,
		AttemptID:  att.AttemptID,
		ActorKind:  protocol.ActorHuman,
		ActorID:    actorID,
		Kind:       protocol.EventAttemptFinished,
		Visibility: protocol.VisibilityTimeline,
		Payload:    ev1Payload,
		CreatedAt:  now,
	})
	if err != nil {
		return nil, nil, err
	}
	*events = append(*events, ev1)

	if isNonTaskCancel {
		return []string{att.TaskID}, nil, nil
	}

	if err := skipChildParentNotificationsForTasksTx(ctx, tx, []string{att.TaskID}, att.AttemptID, "superseded by cancellation", now); err != nil {
		return nil, nil, err
	}
	if err := enqueueChildParentNotificationTx(ctx, tx, att.TaskID, att.AttemptID, protocol.AttemptCancelled, now); err != nil {
		return nil, nil, err
	}
	escalatedWorkers, err := closeReviewGatesOnTasksRemovedTx(ctx, tx, []string{att.TaskID}, false, reason, now)
	if err != nil {
		return nil, nil, err
	}
	seeds := append([]string{att.TaskID}, escalatedWorkers...)
	cascadedIDs, cascadeEvs, err := cancelDownstreamPipelineTasksTx(ctx, tx, seeds, att.TaskID, reason, now, true)
	if err != nil {
		return nil, nil, err
	}

	ev2, err := insertEventTx(ctx, tx, eventInsert{
		StreamID:   "task:" + att.TaskID,
		ProjectID:  att.ProjectID,
		TaskID:     att.TaskID,
		AttemptID:  att.AttemptID,
		ActorKind:  protocol.ActorHuman,
		ActorID:    actorID,
		Kind:       protocol.EventTaskCancelled,
		Visibility: protocol.VisibilityTimeline,
		Payload: map[string]any{
			"reason": reason,
		},
		CreatedAt: now,
	})
	if err != nil {
		return nil, nil, err
	}
	*events = append(*events, ev2)
	*events = append(*events, cascadeEvs...)
	if err := touchHumanParticipatedEventTx(ctx, tx, att.TaskID, ev2.Seq, buildAttemptFinishedParticipatedSummaryTx(ctx, tx, att, protocol.AttemptCancelled, reason, "")); err != nil {
		return nil, nil, err
	}
	return dedupeStrings(append(seeds, cascadedIDs...)), escalatedWorkers, nil
}

// expireAttemptInTx transitions an active attempt whose lease has expired inside an existing write tx.
// Used by ScanExpiredAttempts, IngestOutboxBatch (B4), and ReconcileRunnerHello (B4).
func expireAttemptInTx(ctx context.Context, tx *sql.Tx, att *AttemptRecord, nowMs int64, actorID string, events *[]protocol.EventRecord, escalatedOut *[]string) error {
	return expireAttemptWithDispositionInTx(ctx, tx, att, nowMs, actorID, "", "", "", events, escalatedOut)
}

func expireAttemptWithDispositionInTx(
	ctx context.Context,
	tx *sql.Tx,
	att *AttemptRecord,
	nowMs int64,
	actorID string,
	runnerDisp protocol.AttemptExecutionDisposition,
	runnerErrCode, runnerErrDetail string,
	events *[]protocol.EventRecord,
	escalatedOut *[]string,
) error {
	if actorID == "" {
		actorID = "lease-scanner"
	}
	hasUncertain, err := expireOrMarkUncertainApprovalsTx(ctx, tx, att.AttemptID, nowMs, events)
	if err != nil {
		return err
	}

	if att.CancelRequested && !hasUncertain {
		unstarted := att.State == protocol.AttemptLeased &&
			strings.TrimSpace(att.RunnerInstanceID) == "" &&
			att.DispatchedAt == 0 &&
			att.LastAckedOutbox == 0
		_, escalated, err := cancelAttemptWithAffectedTx(ctx, tx, *att, actorID, "已请求取消且租约超时，归档为已取消", nowMs, events)
		if err != nil {
			return err
		}
		if escalatedOut != nil && len(escalated) > 0 {
			*escalatedOut = dedupeStrings(append(*escalatedOut, escalated...))
		}
		if !unstarted && strings.TrimSpace(att.WBSessionID) != "" {
			if _, err := tx.ExecContext(ctx, `
				UPDATE agent_sessions
				SET locked = 1, runtime_state = 'dead', provider_session_id = NULL, last_activity_at = ?
				WHERE wb_session_id = ?
			`, nowMs, att.WBSessionID); err != nil {
				return err
			}
		}
		att.State = protocol.AttemptCancelled
		if att.CancelReasonKind == "steer" {
			var steerVal any
			if att.SteerInputID != "" {
				steerVal = att.SteerInputID
			}
			if _, err := tx.ExecContext(ctx, `
				UPDATE tasks SET pending_queue_drain = 1, pending_steer_input_id = ?
				WHERE task_id = ?
			`, steerVal, att.TaskID); err != nil {
				return err
			}
		}
		return nil
	}

	var hasMsgBatchPre int
	_ = tx.QueryRowContext(ctx, `
		SELECT EXISTS(SELECT 1 FROM events WHERE attempt_id = ? AND kind = 'acp.message_batch' AND COALESCE(json_extract(payload_json, '$.late_arrival'), 0) = 0)
	`, att.AttemptID).Scan(&hasMsgBatchPre)

	confirmedUnstarted := (att.State == protocol.AttemptLeased &&
		strings.TrimSpace(att.RunnerInstanceID) == "" &&
		att.DispatchedAt == 0 &&
		att.LastAckedOutbox == 0) ||
		(runnerDisp == protocol.ExecutionConfirmedUnstarted && att.OutputDeliveryID == "" && hasMsgBatchPre == 0)
	newAttState := protocol.AttemptExpired
	newTaskState := protocol.TaskStateFailed
	execDisp := protocol.ExecutionPossiblyExecuted
	errCode := "LEASE_EXPIRED_POSSIBLY_EXECUTED"
	reason := "Runner 租约超时失联，本地可能已开始执行，请先核对现场再决定是否重跑"
	inboxTitle := "任务租约超时 · 请核对现场"
	if confirmedUnstarted {
		execDisp = protocol.ExecutionConfirmedUnstarted
		errCode = "LEASE_EXPIRED_UNSTARTED"
		reason = "租约超时前尚未派发开工，已确认未启动执行"
		if strings.TrimSpace(runnerErrDetail) != "" {
			reason = strings.TrimSpace(runnerErrDetail)
		}
		inboxTitle = "任务租约超时 · 未启动执行"
	} else if strings.TrimSpace(runnerErrDetail) != "" {
		reason = strings.TrimSpace(runnerErrDetail)
		if strings.TrimSpace(runnerErrCode) != "" {
			errCode = strings.TrimSpace(runnerErrCode)
		}
	}
	if hasUncertain {
		newAttState = protocol.AttemptNeedsVerification
		newTaskState = protocol.TaskStateInReview
		execDisp = protocol.ExecutionPossiblyExecuted
		errCode = "APPROVAL_CRASH_WINDOW"
		reason = "批准发出后租约过期，工具可能已执行，请核对现场后再决定是否重跑"
		inboxTitle = "待核对现场 · 批准窗口超时"
	}
	if execDisp == protocol.ExecutionPossiblyExecuted && att.WBSessionID != "" {
		// Quarantine the warm session until the same Runner proves ownership.
		// An uncertain approval must always start cold.
		if _, err := tx.ExecContext(ctx, `
			UPDATE agent_sessions SET locked = 1, runtime_state = 'dead',
			    provider_session_id = CASE WHEN ? THEN NULL ELSE provider_session_id END
			WHERE wb_session_id = ?
		`, hasUncertain, att.WBSessionID); err != nil {
			return err
		}
	}

	settledValue := 0
	if newAttState == protocol.AttemptExpired && errCode == provisionalExpiredErrorCode {
		var taskArchived bool
		_ = tx.QueryRowContext(ctx, `SELECT archived_at IS NOT NULL FROM tasks WHERE task_id = ?`, att.TaskID).Scan(&taskArchived)
		if taskArchived {
			errCode = "RUNNER_LEASE_LOST"
			settledValue = 1
		}
	}
	preserveSwarmResume := newAttState == protocol.AttemptExpired && att.State == protocol.AttemptSwarmMonitoring
	if _, err := tx.ExecContext(ctx, `
		UPDATE attempts
		SET state = ?, error_code = ?, error_detail = ?, execution_disposition = ?,
		    resume_state = CASE WHEN ? THEN 'swarm_monitoring' ELSE resume_state END,
		    finished_at = ?, wave2_settled = ?
		WHERE attempt_id = ?
	`, string(newAttState), errCode, reason, string(execDisp), preserveSwarmResume, nowMs, settledValue, att.AttemptID); err != nil {
		return err
	}
	if preserveSwarmResume {
		att.ResumeState = string(protocol.ResumeStateSwarmMonitoring)
	}
	att.State = newAttState
	att.ErrorCode = errCode
	att.ErrorDetail = reason
	att.ExecutionDisposition = execDisp
	deliveredBeforeExpiry := false
	if newAttState == protocol.AttemptNeedsVerification {
		deliveredBeforeExpiry = true
	} else if att.OutputDeliveryID != "" {
		deliveredBeforeExpiry = true
	} else {
		var hasMsgBatch int
		if qErr := tx.QueryRowContext(ctx, `
			SELECT EXISTS(SELECT 1 FROM events WHERE attempt_id = ? AND kind = 'acp.message_batch')
		`, att.AttemptID).Scan(&hasMsgBatch); qErr == nil && hasMsgBatch > 0 {
			deliveredBeforeExpiry = true
		}
	}
	if !deliveredBeforeExpiry && att.PromptDispatched {
		if _, err := tx.ExecContext(ctx, `
			UPDATE attempts SET prompt_dispatched = 0 WHERE attempt_id = ?
		`, att.AttemptID); err != nil {
			return err
		}
		att.PromptDispatched = false
	}
	if deliveredBeforeExpiry && att.WBSessionID != "" {
		if _, err := tx.ExecContext(ctx, `
			UPDATE agent_sessions
			SET last_synced_attempt_no = MAX(last_synced_attempt_no, ?)
			WHERE wb_session_id = ?
		`, att.AttemptNo, att.WBSessionID); err != nil {
			return err
		}
	}

	var revertedDeliveryIDs []string
	if !hasUncertain {
		revertedDeliveryIDs, _ = lookupQueuedAnnotationDeliveryIDsTx(ctx, tx, att.AttemptID)
		if err := releaseQueuedAnnotationsTx(ctx, tx, att.AttemptID); err != nil {
			return err
		}
	}

	bumpReady := 0
	if newTaskState == protocol.TaskStateFailed {
		bumpReady = 1
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE tasks
		SET state = ?, active_attempt_id = NULL, waiting_reason = ?,
		    pending_queue_drain = 0, pending_steer_input_id = NULL,
		    version = version + 1, ready_version = ready_version + ?, updated_at = ?
		WHERE task_id = ? AND active_attempt_id = ?
	`, string(newTaskState), reason, bumpReady, nowMs, att.TaskID, att.AttemptID); err != nil {
		return err
	}

	if err := upsertBlockedInboxTx(ctx, tx, att.ProjectID, att.TaskID, att.AttemptID, inboxTitle, reason, 2, nowMs); err != nil {
		return err
	}
	if err := enqueueChildParentNotificationTx(ctx, tx, att.TaskID, att.AttemptID, newAttState, nowMs); err != nil {
		return err
	}

	evPayload := map[string]any{
		"state":                newAttState,
		"errorCode":            errCode,
		"reason":               reason,
		"executionDisposition": execDisp,
	}
	if len(revertedDeliveryIDs) > 0 {
		evPayload["revertedDeliveryIds"] = revertedDeliveryIDs
		evPayload["deliveryIds"] = revertedDeliveryIDs
	}
	ev, err := insertEventTx(ctx, tx, eventInsert{
		StreamID:   "task:" + att.TaskID,
		ProjectID:  att.ProjectID,
		TaskID:     att.TaskID,
		AttemptID:  att.AttemptID,
		ActorKind:  protocol.ActorSystem,
		ActorID:    actorID,
		Kind:       protocol.EventAttemptFinished,
		Visibility: protocol.VisibilityInbox,
		Payload:    evPayload,
		CreatedAt:  nowMs,
	})
	if err != nil {
		return err
	}
	*events = append(*events, ev)
	expSum := buildAttemptFinishedParticipatedSummaryTx(ctx, tx, *att, newAttState, reason, "")
	if err := touchHumanParticipatedEventTx(ctx, tx, att.TaskID, ev.Seq, expSum); err != nil {
		return err
	}
	return nil
}

// ScanExpiredAttempts marks all active attempts whose lease_expires_at < nowMs as expired,
// releases queued annotations back to open, clears active_attempt_id, and records task_blocked inbox cards.
func (s *Store) ScanExpiredAttempts(ctx context.Context, nowMs int64) ([]string, []protocol.EventRecord, error) {
	if nowMs == 0 {
		nowMs = time.Now().UnixMilli()
	}
	var expiredIDs []string
	var events []protocol.EventRecord

	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, fmt.Sprintf(`
			SELECT attempt_id FROM attempts
			WHERE state IN (%s) AND lease_expires_at < ?
		`, protocol.SQLInClause(protocol.ActiveAttemptStates)), nowMs)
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
			att, err := loadAttemptRecordTx(ctx, tx, id)
			if err != nil {
				return err
			}
			if err := expireAttemptInTx(ctx, tx, &att, nowMs, "lease-scanner", &events, nil); err != nil {
				return err
			}
			expiredIDs = append(expiredIDs, att.AttemptID)
		}
		return nil
	})
	return expiredIDs, events, err
}

// RenewMachineLeases renews live attempts and returns IDs that need another attempt.cancel.
func (s *Store) RenewMachineLeases(
	ctx context.Context,
	machineID, runnerInstanceID string,
	leases []protocol.LiveAttemptLease,
	resources map[string]protocol.ResourceState,
	adapters []protocol.Adapter,
	nowMs, leaseTTLMs int64,
) ([]string, error) {
	det, err := s.RenewMachineLeasesWithDetails(ctx, machineID, runnerInstanceID, leases, resources, adapters, nowMs, leaseTTLMs)
	return det.CancelAttemptIDs, err
}

// SetMachineStatus updates a machine's connectivity status in SQLite and emits
// machine.state_changed when the status actually transitions.
func (s *Store) SetMachineStatus(ctx context.Context, machineID string, status protocol.MachineStatus) (*protocol.EventRecord, error) {
	now := time.Now().UnixMilli()
	var emitted *protocol.EventRecord
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		var prevStatus string
		err := tx.QueryRowContext(ctx, `SELECT status FROM machines WHERE machine_id = ?`, machineID).Scan(&prevStatus)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE machines SET status = ?, updated_at = ? WHERE machine_id = ?
		`, string(status), now, machineID); err != nil {
			return err
		}
		if prevStatus != string(status) {
			ev, err := insertEventTx(ctx, tx, eventInsert{
				StreamID:   "global",
				ActorKind:  protocol.ActorSystem,
				ActorID:    "runner-gateway",
				Kind:       protocol.EventMachineStateChanged,
				Visibility: protocol.VisibilityTimeline,
				Payload: map[string]any{
					"machineId":  machineID,
					"prevStatus": prevStatus,
					"status":     status,
				},
				CreatedAt: now,
			})
			if err != nil {
				return err
			}
			emitted = &ev
		}
		return nil
	})
	return emitted, err
}

// TryBindAttemptDispatched atomically binds a leased, non-cancel-requested attempt to
// runnerInstanceID right before sending attempt.dispatch. Returns true only if bound.
func (s *Store) TryBindAttemptDispatched(ctx context.Context, attemptID, runnerInstanceID string) (bool, error) {
	return s.TryBindAttemptDispatchedWithInboxAck(ctx, attemptID, runnerInstanceID, nil)
}

// TryBindAttemptDispatchedWithInboxAck atomically binds runnerInstanceID AND durably persists
// the exact Hebi8 shown-inbox watermark map (taskId -> shownEventSeq) onto attempts BEFORE
// attempt.dispatch is written to the wire, so crash recovery and first running/succeeded
// outbox commits atomically acknowledge only the exact shown items inside ONE write tx.
func (s *Store) TryBindAttemptDispatchedWithInboxAck(
	ctx context.Context,
	attemptID, runnerInstanceID string,
	hebi8InboxShownSeqs map[string]int64,
) (bool, error) {
	bound, _, err := s.TryBindAttemptDispatchedWithLease(ctx, attemptID, runnerInstanceID, hebi8InboxShownSeqs, time.Now().UnixMilli(), 45000)
	return bound, err
}

// BindAttemptRunnerInstance records which runnerInstanceId accepted an attempt dispatch.
func (s *Store) BindAttemptRunnerInstance(ctx context.Context, attemptID, runnerInstanceID string) error {
	return s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			UPDATE attempts SET runner_instance_id = ? WHERE attempt_id = ?
		`, runnerInstanceID, attemptID)
		return err
	})
}

// UpdateAttemptLeaseExpiry is a helper primarily for tests to advance/expire leases cleanly.
func (s *Store) UpdateAttemptLeaseExpiry(ctx context.Context, attemptID string, expiresAt int64) error {
	return s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE attempts SET lease_expires_at = ? WHERE attempt_id = ?`, expiresAt, attemptID)
		return err
	})
}

func releaseQueuedAnnotationsTx(ctx context.Context, tx *sql.Tx, attemptID string) error {
	_, err := tx.ExecContext(ctx, `
		UPDATE annotations
		SET status = 'open', triggered_attempt_id = NULL
		WHERE triggered_attempt_id = ? AND status = 'queued'
	`, attemptID)
	return err
}

func upsertBlockedInboxTx(ctx context.Context, tx *sql.Tx, projectID, taskID, attemptID, title, summary string, priority int, now int64) error {
	inboxID := "inb:blk:" + attemptID
	_, err := tx.ExecContext(ctx, `
		INSERT INTO inbox_items (
			inbox_id, project_id, task_id, category, ref_id, title, summary,
			priority, state, created_at, updated_at
		) VALUES (?, ?, ?, 'task_blocked', ?, ?, ?, ?, 'open', ?, ?)
		ON CONFLICT(inbox_id) DO UPDATE SET
			title = excluded.title,
			summary = excluded.summary,
			priority = excluded.priority,
			state = 'open',
			updated_at = excluded.updated_at,
			resolved_at = NULL
	`, inboxID, projectID, taskID, attemptID, title, summary, priority, now, now)
	return err
}

func isEmptyVoicePrewarmAttemptTx(ctx context.Context, tx *sql.Tx, taskID, attemptID string) (bool, error) {
	var triggerKind, state string
	var outDlv, folderJSON sql.NullString
	qErr := tx.QueryRowContext(ctx, `
		SELECT trigger_kind, state, output_delivery_id, folder_changes_json
		FROM attempts WHERE task_id = ? AND attempt_id = ?
	`, taskID, attemptID).Scan(&triggerKind, &state, &outDlv, &folderJSON)
	if errors.Is(qErr, sql.ErrNoRows) {
		return false, nil
	}
	if qErr != nil {
		return false, qErr
	}
	if protocol.TriggerKind(triggerKind) != protocol.TriggerVoicePrewarm || !protocol.IsActiveAttemptState(protocol.AttemptState(state)) {
		return false, nil
	}
	if outDlv.Valid && strings.TrimSpace(outDlv.String) != "" {
		return false, nil
	}
	if folderJSON.Valid && strings.TrimSpace(folderJSON.String) != "" && strings.TrimSpace(folderJSON.String) != "{}" {
		var fc protocol.FolderChangesSummary
		if json.Unmarshal([]byte(folderJSON.String), &fc) == nil && len(fc.Files) > 0 {
			return false, nil
		}
	}
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`SELECT COUNT(*) FROM task_pending_inputs WHERE task_id = ? AND (state = 'queued' OR dispatched_attempt_id = ?)`, []any{taskID, attemptID}},
		{`SELECT COUNT(*) FROM events WHERE task_id = ? AND attempt_id = ? AND kind = ?`, []any{taskID, attemptID, string(protocol.EventAttemptInputInjected)}},
		{`SELECT COUNT(*) FROM events WHERE task_id = ? AND attempt_id = ? AND kind = ? AND json_extract(payload_json, '$.source') = 'bus_say'`, []any{taskID, attemptID, string(protocol.EventACPMessageBatch)}},
		{`SELECT COUNT(*) FROM deliveries WHERE task_id = ? AND attempt_id = ?`, []any{taskID, attemptID}},
		{`SELECT COUNT(*) FROM approvals WHERE task_id = ? AND attempt_id = ?`, []any{taskID, attemptID}},
	} {
		var n int
		if err := tx.QueryRowContext(ctx, q.sql, q.args...).Scan(&n); err != nil {
			return false, err
		}
		if n > 0 {
			return false, nil
		}
	}
	return true, nil
}

// IsEmptyVoicePrewarmAttempt reports whether attemptID on taskID is an active voice_prewarm shell
// with zero consumed/queued inputs, zero bus_say events, and zero deliveries, folder changes, or approvals.
func (s *Store) IsEmptyVoicePrewarmAttempt(ctx context.Context, taskID, attemptID string) (bool, error) {
	taskID, attemptID = strings.TrimSpace(taskID), strings.TrimSpace(attemptID)
	if taskID == "" || attemptID == "" {
		return false, nil
	}
	var isEmpty bool
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		var txErr error
		isEmpty, txErr = isEmptyVoicePrewarmAttemptTx(ctx, tx, taskID, attemptID)
		return txErr
	})
	return isEmpty, err
}

// ReleaseEmptyVoicePrewarmAttempt atomically verifies inside a single write transaction that
// taskID's active attempt is still an empty voice_prewarm shell and marks it cancel_reason_kind='prewarm_release'
// (cancelling immediately if undispatched, or returning NeedsRunnerSend=true if dispatched), restoring
// the task's prior idle state without marking the task or its mailbox cancelled.
func (s *Store) ReleaseEmptyVoicePrewarmAttempt(ctx context.Context, taskID, actorID, reason string) (CancelTaskResult, bool, error) {
	var res CancelTaskResult
	var released bool
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return res, false, nil
	}
	if strings.TrimSpace(actorID) == "" {
		actorID = "human"
	}
	if strings.TrimSpace(reason) == "" {
		reason = "voice_prewarm_standby_released"
	}
	now := time.Now().UnixMilli()

	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		var activeAttID sql.NullString
		var archivedAt sql.NullInt64
		if qErr := tx.QueryRowContext(ctx, `
			SELECT active_attempt_id, archived_at FROM tasks WHERE task_id = ?
		`, taskID).Scan(&activeAttID, &archivedAt); qErr != nil {
			if errors.Is(qErr, sql.ErrNoRows) {
				return nil
			}
			return qErr
		}
		if archivedAt.Valid || !activeAttID.Valid || strings.TrimSpace(activeAttID.String) == "" {
			return nil
		}
		empty, eErr := isEmptyVoicePrewarmAttemptTx(ctx, tx, taskID, activeAttID.String)
		if eErr != nil || !empty {
			return eErr
		}
		att, lErr := loadAttemptRecordTx(ctx, tx, activeAttID.String)
		if lErr != nil {
			return lErr
		}
		if att.CancelRequested {
			if att.CancelReasonKind == CancelReasonPrewarmRelease {
				res.Attempt = att
				res.NeedsRunnerSend = !(att.State == protocol.AttemptLeased && att.RunnerInstanceID == "")
				released = true
			}
			return nil
		}
		if _, uErr := tx.ExecContext(ctx, `
			UPDATE attempts
			SET cancel_requested = 1,
			    cancel_reason_kind = ?,
			    steer_input_id = NULL
			WHERE attempt_id = ?
		`, CancelReasonPrewarmRelease, att.AttemptID); uErr != nil {
			return uErr
		}
		att.CancelRequested = true
		att.CancelReasonKind = CancelReasonPrewarmRelease
		att.SteerInputID = ""
		res.Attempt = att
		released = true

		neverDispatched := att.State == protocol.AttemptLeased && att.RunnerInstanceID == ""
		if !neverDispatched {
			res.NeedsRunnerSend = true
			return nil
		}
		affected, _, cErr := cancelAttemptWithAffectedTx(ctx, tx, att, actorID, reason, now, &res.Events)
		if cErr != nil {
			return cErr
		}
		res.AffectedTaskIDs = affected
		res.CancelledNow = true
		res.NeedsRunnerSend = false
		if hasQueued, qErr := hasQueuedPendingInputsTx(ctx, tx, att.TaskID); qErr == nil && hasQueued {
			res.AutoConsumeQueue = true
		}
		return nil
	})
	return res, released, err
}
