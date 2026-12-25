package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

const provisionalExpiredErrorCode = "LEASE_EXPIRED_POSSIBLY_EXECUTED"

// recoverableExpiredAttemptSQL returns a SQL predicate testing whether an expired attempt row
// (aliased as `alias`) was passively expired by the lease scanner and can still be re-adopted
// if the exact same Runner instance reconnects or sends a late heartbeat.
func recoverableExpiredAttemptSQL(alias string) string {
	return fmt.Sprintf(`(
		%s.state = 'expired'
		AND %s.execution_disposition = 'possibly_executed'
		AND %s.error_code = '%s'
		AND %s.wave2_settled = 0
		AND COALESCE(%s.runner_instance_id, '') != ''
		AND COALESCE(%s.lease_token, '') != ''
		AND %s.cancel_requested = 0
		AND COALESCE(%s.late_terminal_state, '') = ''
		AND %s.trigger_kind NOT IN ('rollover_seal', 'rollover_renew')
		AND (COALESCE(%s.wb_session_id, '') = '' OR EXISTS (
			SELECT 1 FROM agent_sessions s
			WHERE s.wb_session_id = %s.wb_session_id AND s.closed_at IS NULL
		))
		AND EXISTS (
			SELECT 1 FROM tasks t
			WHERE t.task_id = %s.task_id
			  AND t.archived_at IS NULL
			  AND t.state != 'cancelled'
			  AND (t.active_attempt_id IS NULL OR t.active_attempt_id = %s.attempt_id)
			  AND NOT EXISTS (SELECT 1 FROM attempts newer WHERE newer.task_id = t.task_id AND newer.attempt_no > %s.attempt_no)
			  AND NOT EXISTS (SELECT 1 FROM approvals ap WHERE ap.attempt_id = %s.attempt_id AND ap.state = 'uncertain')
		)
	)`, alias, alias, alias, provisionalExpiredErrorCode, alias, alias, alias, alias, alias, alias, alias, alias, alias, alias, alias, alias)
}

func isAttemptRecoverableExpiryTx(ctx context.Context, tx *sql.Tx, attemptID string) (bool, error) {
	attemptID = strings.TrimSpace(attemptID)
	if attemptID == "" {
		return false, nil
	}
	var ok bool
	err := tx.QueryRowContext(ctx, fmt.Sprintf(`
		SELECT EXISTS (
			SELECT 1 FROM attempts a
			WHERE a.attempt_id = ? AND %s
		)
	`, recoverableExpiredAttemptSQL("a")), attemptID).Scan(&ok)
	return ok, err
}

// ShouldSettleTerminalAttempt reports whether an async or replayed terminal-attempt event still
// matches the persisted unsettled terminal state and is definitively unrecoverable.
func (s *Store) ShouldSettleTerminalAttempt(ctx context.Context, attemptID string, eventState protocol.AttemptState) (bool, error) {
	attemptID = strings.TrimSpace(attemptID)
	if attemptID == "" {
		return false, nil
	}
	var ok bool
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		var curState string
		var settled int
		qErr := tx.QueryRowContext(ctx, `SELECT state, wave2_settled FROM attempts WHERE attempt_id = ?`, attemptID).Scan(&curState, &settled)
		if errors.Is(qErr, sql.ErrNoRows) {
			return nil
		}
		if qErr != nil {
			return qErr
		}
		if settled != 0 || protocol.AttemptState(curState) != eventState {
			return nil
		}
		if eventState == protocol.AttemptExpired {
			recoverable, rErr := isAttemptRecoverableExpiryTx(ctx, tx, attemptID)
			if rErr != nil {
				return rErr
			}
			if recoverable {
				return nil
			}
		}
		ok = true
		return nil
	})
	return ok, err
}

// finalizeUnrecoveredExpiredAttemptTx permanently closes the re-adoption window for a scanned
// passive expiry once the machine proves the attempt is gone (or fenced), unlocking Wave 2 settlement.
func finalizeUnrecoveredExpiredAttemptTx(ctx context.Context, tx *sql.Tx, attemptID, errorCode string, nowMs int64, clearWarmSession bool) (bool, error) {
	if strings.TrimSpace(attemptID) == "" {
		return false, nil
	}
	if strings.TrimSpace(errorCode) == "" {
		errorCode = "RUNNER_LEASE_LOST"
	}
	res, err := tx.ExecContext(ctx, `
		UPDATE attempts
		SET error_code = ?,
		    reconciled_at = CASE WHEN ? > 0 THEN ? ELSE reconciled_at END
		WHERE attempt_id = ? AND state = 'expired' AND error_code = ?
	`, errorCode, nowMs, nowMs, attemptID, provisionalExpiredErrorCode)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return false, nil
	}
	if clearWarmSession {
		if _, err := tx.ExecContext(ctx, `
			UPDATE agent_sessions
			SET provider_session_id = NULL
			WHERE wb_session_id = (SELECT wb_session_id FROM attempts WHERE attempt_id = ?)
			  AND NOT EXISTS (
				SELECT 1 FROM attempts cur
				JOIN attempts newer ON newer.task_id = cur.task_id AND newer.attempt_no > cur.attempt_no
				WHERE cur.attempt_id = ?
			  )
		`, attemptID, attemptID); err != nil {
			return false, err
		}
	}
	return true, nil
}

// A missed renewal is recoverable only while this exact Runner still owns the
// latest attempt and Wave 2 failure fan-out has not settled.
func canReadoptSameInstanceAttemptTx(ctx context.Context, tx *sql.Tx, att AttemptRecord, machineID, runnerInstanceID, leaseToken string) (bool, error) {
	if att.MachineID != machineID || leaseToken == "" || att.LeaseToken != leaseToken ||
		runnerInstanceID == "" || att.RunnerInstanceID != runnerInstanceID ||
		att.CancelRequested || att.TriggerKind.IsInternalRollover() {
		return false, nil
	}
	if att.State == protocol.AttemptExpired {
		if att.ExecutionDisposition != protocol.ExecutionPossiblyExecuted ||
			att.ErrorCode != provisionalExpiredErrorCode ||
			att.LateTerminalState != "" {
			return false, nil
		}
		return isAttemptRecoverableExpiryTx(ctx, tx, att.AttemptID)
	}
	if !protocol.IsActiveAttemptState(att.State) {
		return false, nil
	}
	var eligible bool
	err := tx.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM tasks t
			WHERE t.task_id = ? AND t.archived_at IS NULL AND t.state != 'cancelled'
			  AND (t.active_attempt_id IS NULL OR t.active_attempt_id = ?)
			  AND NOT EXISTS (SELECT 1 FROM attempts WHERE task_id = t.task_id AND attempt_no > ?)
			  AND NOT EXISTS (SELECT 1 FROM approvals WHERE attempt_id = ? AND state = 'uncertain')
			  AND (? = '' OR EXISTS (SELECT 1 FROM agent_sessions s WHERE s.wb_session_id = ? AND s.closed_at IS NULL))
		)
	`, att.TaskID, att.AttemptID, att.AttemptNo, att.AttemptID, strings.TrimSpace(att.WBSessionID), strings.TrimSpace(att.WBSessionID)).Scan(&eligible)
	return eligible, err
}

// reconcileAttemptLeaseTx renews a live attempt and reverses the scanner's
// transient projections if it already ran. Heartbeats carry no local state.
func reconcileAttemptLeaseTx(ctx context.Context, tx *sql.Tx, att *AttemptRecord, runnerInstanceID string, live protocol.LiveAttemptInfo, now, newExp int64, events *[]protocol.EventRecord) error {
	if _, err := tx.ExecContext(ctx, `
		UPDATE attempts SET runner_instance_id = ?, lease_expires_at = ?, last_renewed_at = ?, reconciled_at = ?,
		    runner_received_at = CASE WHEN runner_received_at = 0 AND ? > 0 THEN ? ELSE runner_received_at END,
		    pending_outbox_at = ?
		WHERE attempt_id = ?
	`, runnerInstanceID, newExp, now, now, live.RunnerReceivedAt, live.RunnerReceivedAt, max(0, live.OldestPendingOutboxAt), att.AttemptID); err != nil {
		return err
	}
	if att.State != protocol.AttemptExpired {
		return nil
	}

	var openApprovals int
	if err := tx.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM approvals
		WHERE attempt_id = ?
		  AND ((state = 'pending' AND (expires_at = 0 OR expires_at > ?))
		    OR state IN ('approved_pending_delivery', 'rejected_pending_delivery'))
	`, att.AttemptID, now).Scan(&openApprovals); err != nil {
		return err
	}

	fallbackRunningState := func() protocol.AttemptState {
		if att.ResumeState == string(protocol.ResumeStateSwarmMonitoring) {
			return protocol.AttemptSwarmMonitoring
		}
		return protocol.AttemptRunning
	}

	restored := fallbackRunningState()
	if !live.PendingFinal && protocol.IsActiveAttemptState(live.State) {
		restored = live.State
		if restored == protocol.AttemptWaitingApproval && openApprovals == 0 {
			restored = fallbackRunningState()
		}
	} else if live.State == "" && openApprovals > 0 {
		restored = protocol.AttemptWaitingApproval
	}

	clearResumeState := restored != protocol.AttemptWaitingApproval
	taskState := protocol.TaskStateRunning
	switch restored {
	case protocol.AttemptWaitingApproval:
		taskState = protocol.TaskStateWaitingApproval
	case protocol.AttemptWaitingResource:
		taskState = protocol.TaskStateWaitingResource
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE attempts SET state = ?, error_code = '', error_detail = '', execution_disposition = '',
		    resume_state = CASE WHEN ? THEN NULL ELSE resume_state END,
		    finished_at = NULL, wave2_settled = 1
		WHERE attempt_id = ?
	`, restored, clearResumeState, att.AttemptID); err != nil {
		return err
	}
	att.State = restored
	if clearResumeState {
		att.ResumeState = ""
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE tasks SET state = ?, active_attempt_id = ?, waiting_reason = '', version = version + 1, updated_at = ?
		WHERE task_id = ?
	`, taskState, att.AttemptID, now, att.TaskID); err != nil {
		return err
	}
	if att.WBSessionID != "" {
		if _, err := tx.ExecContext(ctx, `
			UPDATE agent_sessions SET locked = 0, runtime_state = 'live', last_activity_at = ?
			WHERE wb_session_id = ?
		`, now, att.WBSessionID); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE inbox_items SET state = 'resolved', resolved_at = ?, updated_at = ?
		WHERE inbox_id = ? AND state = 'open'
	`, now, now, "inb:blk:"+att.AttemptID); err != nil {
		return err
	}

	// Re-bind any still-open annotations that ScanExpiredAttempts released back to 'open'.
	if strings.TrimSpace(att.TriggerPayloadJSON) != "" {
		var trigPayload map[string]any
		if json.Unmarshal([]byte(att.TriggerPayloadJSON), &trigPayload) == nil {
			if annIDs := extractStringSlice(trigPayload, "annotationIds"); len(annIDs) > 0 {
				args := make([]any, 0, len(annIDs)+2)
				args = append(args, att.AttemptID, att.TaskID)
				for _, id := range annIDs {
					args = append(args, id)
				}
				rebindRes, rErr := tx.ExecContext(ctx, fmt.Sprintf(`
					UPDATE annotations
					SET status = 'queued', triggered_attempt_id = ?
					WHERE task_id = ? AND status = 'open' AND triggered_attempt_id IS NULL
					  AND annotation_id IN (%s)
				`, sqlPlaceholders(len(annIDs))), args...)
				if rErr != nil {
					return rErr
				}
				if rebound, _ := rebindRes.RowsAffected(); rebound > 0 {
					deliveryIDs, _ := lookupQueuedAnnotationDeliveryIDsTx(ctx, tx, att.AttemptID)
					evQ, qErr := insertEventTx(ctx, tx, eventInsert{
						StreamID:   "task:" + att.TaskID,
						ProjectID:  att.ProjectID,
						TaskID:     att.TaskID,
						AttemptID:  att.AttemptID,
						ActorKind:  protocol.ActorSystem,
						ActorID:    "runner-reconcile",
						Kind:       protocol.EventQueueUpdated,
						Visibility: protocol.VisibilityTimeline,
						Payload: map[string]any{
							"action":              "annotation_batch_dispatched",
							"dispatchedAttemptId": att.AttemptID,
							"annotationIds":       annIDs,
							"deliveryIds":         deliveryIDs,
						},
						CreatedAt: now,
					})
					if qErr != nil {
						return qErr
					}
					*events = append(*events, evQ)
				}
			}
		}
	}

	// child_attempt_id is unique on child_parent_notifications. Remove any earlier 'expired' row
	// (even if already delivered/skipped during the outage) so the real terminal completion can record.
	var prevParentID, prevBatchKey string
	if qErr := tx.QueryRowContext(ctx, `
		SELECT parent_task_id, COALESCE(receipt_batch_key, '')
		FROM child_parent_notifications
		WHERE child_attempt_id = ? AND child_state = 'expired'
	`, att.AttemptID).Scan(&prevParentID, &prevBatchKey); qErr == nil {
		if strings.HasPrefix(prevBatchKey, "child_barrier_receipt:") && prevParentID != "" {
			if _, err := tx.ExecContext(ctx, `
				UPDATE child_parent_notifications
				SET receipt_batch_key = ''
				WHERE parent_task_id = ? AND receipt_batch_key = ? AND status = 'pending'
			`, prevParentID, prevBatchKey); err != nil {
				return err
			}
		}
	}
	if _, err := tx.ExecContext(ctx, `
		DELETE FROM child_parent_notifications
		WHERE child_attempt_id = ? AND child_state = 'expired'
	`, att.AttemptID); err != nil {
		return err
	}
	for _, change := range []struct {
		kind  protocol.EventKind
		state string
	}{
		{protocol.EventAttemptStateChanged, string(restored)},
		{protocol.EventTaskStateChanged, string(taskState)},
	} {
		ev, err := insertEventTx(ctx, tx, eventInsert{
			StreamID:   "task:" + att.TaskID,
			ProjectID:  att.ProjectID,
			TaskID:     att.TaskID,
			AttemptID:  att.AttemptID,
			ActorKind:  protocol.ActorSystem,
			ActorID:    "runner-reconcile",
			Kind:       change.kind,
			Visibility: protocol.VisibilityTimeline,
			Payload:    map[string]any{"state": change.state},
			CreatedAt:  now,
		})
		if err != nil {
			return err
		}
		*events = append(*events, ev)
	}
	return nil
}

// RenewLeasesResult reports lease decisions and state changes committed by a heartbeat.
type RenewLeasesResult struct {
	CancelAttemptIDs      []string
	RenewedUntilByAttempt map[string]int64
	ExpiredAttemptIDs     []string
	ExpiredApprovals      []protocol.ApprovalDecisionFrame
	PendingApprovals      []protocol.ApprovalDecisionFrame
	PendingBoardMessages  []protocol.BoardMessageDispatchFrame
	Events                []protocol.EventRecord
	FinalizedExpiredCount int
}

// RenewMachineLeasesWithDetails records machine liveness and renews live attempts,
// including eligible same-instance reports that missed the previous deadline.
func (s *Store) RenewMachineLeasesWithDetails(
	ctx context.Context,
	machineID, runnerInstanceID string,
	leases []protocol.LiveAttemptLease,
	resources map[string]protocol.ResourceState,
	adapters []protocol.Adapter,
	nowMs, leaseTTLMs int64,
) (RenewLeasesResult, error) {
	if nowMs == 0 {
		nowMs = time.Now().UnixMilli()
	}
	if leaseTTLMs <= 0 {
		leaseTTLMs = 45000
	}
	if resources == nil {
		resources = map[string]protocol.ResourceState{}
	}
	resJSON, err := json.Marshal(resources)
	if err != nil {
		return RenewLeasesResult{}, err
	}
	var adaptersVal any
	if len(adapters) > 0 {
		if b, err := json.Marshal(adapters); err == nil {
			adaptersVal = string(b)
		}
	}
	out := RenewLeasesResult{
		RenewedUntilByAttempt: map[string]int64{},
	}
	err = s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			UPDATE machines
			SET status = 'online',
			    resources_json = ?,
			    adapters_json = COALESCE(?, adapters_json),
			    last_seen_at = ?,
			    updated_at = ?
			WHERE machine_id = ?
		`, string(resJSON), adaptersVal, nowMs, nowMs, machineID); err != nil {
			return err
		}
		newExp := nowMs + leaseTTLMs
		activeClause := protocol.SQLInClause(protocol.ActiveAttemptStates)
		seenAttemptIDs := make(map[string]bool, len(leases))
		for _, l := range leases {
			if l.AttemptID == "" || l.LeaseToken == "" {
				continue
			}
			seenAttemptIDs[l.AttemptID] = true
			// Keep on-time renewals on a single indexed statement.
			var cancelRequested bool
			err := tx.QueryRowContext(ctx, fmt.Sprintf(`
				UPDATE attempts
				SET lease_expires_at = ?, last_renewed_at = ?, pending_outbox_at = ?,
				    runner_instance_id = COALESCE(NULLIF(runner_instance_id, ''), ?)
				WHERE attempt_id = ? AND machine_id = ? AND lease_token = ?
				  AND state IN (%s) AND lease_expires_at >= ?
				RETURNING cancel_requested
			`, activeClause), newExp, nowMs, max(0, l.OldestPendingOutboxAt), runnerInstanceID, l.AttemptID, machineID, l.LeaseToken, nowMs).Scan(&cancelRequested)
			if err == nil {
				out.RenewedUntilByAttempt[l.AttemptID] = newExp
				if cancelRequested {
					out.CancelAttemptIDs = append(out.CancelAttemptIDs, l.AttemptID)
				} else {
					if expFrames, eErr := expiredApprovalFramesTx(ctx, tx, l.AttemptID); eErr != nil {
						return eErr
					} else if len(expFrames) > 0 {
						out.ExpiredApprovals = append(out.ExpiredApprovals, expFrames...)
					}
					if pending, pErr := pendingDeliveryApprovalFramesTx(ctx, tx, l.AttemptID); pErr != nil {
						return pErr
					} else if len(pending) > 0 {
						out.PendingApprovals = append(out.PendingApprovals, pending...)
					}
				}
				continue
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return err
			}

			att, err := loadAttemptRecordTx(ctx, tx, l.AttemptID)
			if errors.Is(err, ErrNotFound) {
				continue
			}
			if err != nil {
				return err
			}
			if att.MachineID != machineID || att.LeaseToken != l.LeaseToken {
				continue
			}
			if att.CancelRequested && protocol.IsActiveAttemptState(att.State) {
				out.CancelAttemptIDs = append(out.CancelAttemptIDs, l.AttemptID)
			}
			eligible, err := canReadoptSameInstanceAttemptTx(ctx, tx, att, machineID, runnerInstanceID, l.LeaseToken)
			if err != nil {
				return err
			}
			if !eligible {
				if att.State == protocol.AttemptExpired && att.ErrorCode == provisionalExpiredErrorCode {
					restarted := runnerInstanceID != "" && att.RunnerInstanceID != "" && att.RunnerInstanceID != runnerInstanceID
					code := "RUNNER_LEASE_LOST"
					if restarted {
						code = "RUNNER_RESTARTED"
					}
					finalized, fErr := finalizeUnrecoveredExpiredAttemptTx(ctx, tx, att.AttemptID, code, nowMs, restarted)
					if fErr != nil {
						return fErr
					}
					if finalized {
						out.FinalizedExpiredCount++
					}
				}
				// Fence any non-renewable matching lease (including terminal succeeded/failed/cancelled)
				// so Runner releases held late Outbox frames to drain as late_history instead of stalling.
				out.ExpiredAttemptIDs = append(out.ExpiredAttemptIDs, l.AttemptID)
				continue
			}
			wasExpired := att.State == protocol.AttemptExpired
			if wasExpired {
				frames, err := expiredApprovalFramesTx(ctx, tx, att.AttemptID)
				if err != nil {
					return err
				}
				out.ExpiredApprovals = append(out.ExpiredApprovals, frames...)
			}
			live := protocol.LiveAttemptInfo{OldestPendingOutboxAt: l.OldestPendingOutboxAt}
			if err := reconcileAttemptLeaseTx(ctx, tx, &att, runnerInstanceID, live, nowMs, newExp, &out.Events); err != nil {
				return err
			}
			if pending, pErr := pendingDeliveryApprovalFramesTx(ctx, tx, att.AttemptID); pErr != nil {
				return pErr
			} else if len(pending) > 0 {
				out.PendingApprovals = append(out.PendingApprovals, pending...)
			}
			if wasExpired && att.State == protocol.AttemptSwarmMonitoring {
				bmList, err := listPendingNativeBoardMessagesTx(ctx, tx, att.TaskID, att.AttemptID)
				if err != nil {
					return err
				}
				out.PendingBoardMessages = append(out.PendingBoardMessages, bmList...)
			}
			out.RenewedUntilByAttempt[l.AttemptID] = newExp
		}

		// Any provisional passive expiry on this machine that this live Runner omitted from its
		// heartbeat lease report (or after a Runner instance restart) is now definitively gone.
		if runnerInstanceID != "" {
			provRows, qErr := tx.QueryContext(ctx, `
				SELECT attempt_id, COALESCE(runner_instance_id, '')
				FROM attempts
				WHERE machine_id = ? AND state = 'expired' AND error_code = ?
			`, machineID, provisionalExpiredErrorCode)
			if qErr != nil {
				return qErr
			}
			type unrep struct {
				id   string
				inst string
			}
			var omitted []unrep
			for provRows.Next() {
				var u unrep
				if err := provRows.Scan(&u.id, &u.inst); err != nil {
					provRows.Close()
					return err
				}
				if !seenAttemptIDs[u.id] {
					omitted = append(omitted, u)
				}
			}
			if err := provRows.Err(); err != nil {
				provRows.Close()
				return err
			}
			provRows.Close()
			for _, u := range omitted {
				restarted := u.inst != "" && u.inst != runnerInstanceID
				code := "RUNNER_LEASE_LOST"
				if restarted {
					code = "RUNNER_RESTARTED"
				}
				finalized, fErr := finalizeUnrecoveredExpiredAttemptTx(ctx, tx, u.id, code, nowMs, restarted)
				if fErr != nil {
					return fErr
				}
				if finalized {
					out.FinalizedExpiredCount++
				}
			}
		}
		return nil
	})
	return out, err
}

// TryBindAttemptDispatchedWithLease atomically binds runnerInstanceID, records dispatched_at,
// refreshes lease_expires_at = MAX(lease_expires_at, nowMs+leaseTTLMs) for an active non-expired
// leased attempt, and returns (bound, authoritativeLeaseExpiresAt, err).
func (s *Store) TryBindAttemptDispatchedWithLease(
	ctx context.Context,
	attemptID, runnerInstanceID string,
	hebi8InboxShownSeqs map[string]int64,
	dispatchedDecisionSeq int64,
	nowMs, leaseTTLMs int64,
) (bool, int64, error) {
	bound, finalLease, _, err := s.TryBindAttemptDispatchedWithLeaseEvent(
		ctx, attemptID, runnerInstanceID, hebi8InboxShownSeqs, dispatchedDecisionSeq, nowMs, leaseTTLMs,
	)
	return bound, finalLease, err
}

// TryBindAttemptDispatchedWithLeaseEvent atomically binds runnerInstanceID, records dispatched_at,
// refreshes lease_expires_at, and appends an EventAttemptUpdated event for observable delivery transition.
func (s *Store) TryBindAttemptDispatchedWithLeaseEvent(
	ctx context.Context,
	attemptID, runnerInstanceID string,
	hebi8InboxShownSeqs map[string]int64,
	dispatchedDecisionSeq int64,
	nowMs, leaseTTLMs int64,
) (bool, int64, *protocol.EventRecord, error) {
	return s.TryBindAttemptDispatchedWithLeaseAndPresenceEvent(
		ctx, attemptID, runnerInstanceID, hebi8InboxShownSeqs, dispatchedDecisionSeq, "", nowMs, leaseTTLMs,
	)
}

// TryBindAttemptDispatchedWithLeaseAndPresenceEvent atomically binds runnerInstanceID, locks
// the dispatched turn_presence_mode (when non-empty), records dispatched_at, refreshes lease_expires_at,
// and appends an EventAttemptUpdated event.
func (s *Store) TryBindAttemptDispatchedWithLeaseAndPresenceEvent(
	ctx context.Context,
	attemptID, runnerInstanceID string,
	hebi8InboxShownSeqs map[string]int64,
	dispatchedDecisionSeq int64,
	turnPresenceMode string,
	nowMs, leaseTTLMs int64,
) (bool, int64, *protocol.EventRecord, error) {
	if nowMs <= 0 {
		nowMs = time.Now().UnixMilli()
	}
	if leaseTTLMs <= 0 {
		leaseTTLMs = 45000
	}
	turnPresenceMode = strings.TrimSpace(turnPresenceMode)
	ackJSON := ""
	if len(hebi8InboxShownSeqs) > 0 {
		clean := make(map[string]int64, len(hebi8InboxShownSeqs))
		for k, v := range hebi8InboxShownSeqs {
			k = strings.TrimSpace(k)
			if k != "" && v > 0 {
				clean[k] = v
			}
		}
		if len(clean) > 0 {
			b, err := json.Marshal(clean)
			if err != nil {
				return false, 0, nil, err
			}
			ackJSON = string(b)
		}
	}
	var (
		bound      bool
		finalLease int64
		evPtr      *protocol.EventRecord
	)
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		minExp := nowMs + leaseTTLMs
		res, err := tx.ExecContext(ctx, `
			UPDATE attempts
			SET runner_instance_id = ?,
			    hebi8_inbox_ack_json = ?,
			    dispatched_decision_seq = ?,
			    turn_presence_mode = CASE WHEN ? != '' THEN ? ELSE turn_presence_mode END,
			    dispatched_at = ?,
			    lease_expires_at = MAX(lease_expires_at, ?)
			WHERE attempt_id = ? AND state = 'leased' AND cancel_requested = 0
			  AND (runner_instance_id IS NULL OR runner_instance_id = '')
			  AND lease_expires_at >= ?
		`, runnerInstanceID, ackJSON, dispatchedDecisionSeq, turnPresenceMode, turnPresenceMode, nowMs, minExp, attemptID, nowMs)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		if n == 0 {
			return nil
		}
		bound = true
		var projectID, taskID string
		if err := tx.QueryRowContext(ctx, `SELECT project_id, task_id, lease_expires_at FROM attempts WHERE attempt_id = ?`, attemptID).Scan(&projectID, &taskID, &finalLease); err != nil {
			return err
		}
		ev, evErr := insertEventTx(ctx, tx, eventInsert{
			StreamID:   "task:" + taskID,
			ProjectID:  projectID,
			TaskID:     taskID,
			AttemptID:  attemptID,
			ActorKind:  protocol.ActorSystem,
			ActorID:    "hub:scheduler",
			Kind:       protocol.EventAttemptStateChanged,
			Visibility: protocol.VisibilityTimeline,
			Payload: map[string]any{
				"attemptId":      attemptID,
				"taskId":         taskID,
				"state":          string(protocol.AttemptLeased),
				"dispatchedAt":   nowMs,
				"leaseExpiresAt": finalLease,
			},
			CreatedAt: nowMs,
		})
		if evErr != nil {
			return evErr
		}
		evPtr = &ev
		return nil
	})
	return bound, finalLease, evPtr, err
}

// RollbackDispatchedAttemptLease conditionally reverts an uncommitted dispatch binding ONLY when
// wire transmission is proven unsent and no newer binding, renewal, reconcile, or outbox frame
// has touched the attempt.
func (s *Store) RollbackDispatchedAttemptLease(
	ctx context.Context,
	attemptID, runnerInstanceID string,
	expectedDispatchedAt int64,
) (bool, error) {
	ok, _, err := s.RollbackDispatchedAttemptLeaseWithEvent(ctx, attemptID, runnerInstanceID, expectedDispatchedAt)
	return ok, err
}

// RollbackDispatchedAttemptLeaseWithEvent conditionally reverts an uncommitted dispatch binding
// and atomically emits a compensating EventAttemptStateChanged (dispatchedAt: nil) so subscribers
// never retain stale dispatchedAt state.
func (s *Store) RollbackDispatchedAttemptLeaseWithEvent(
	ctx context.Context,
	attemptID, runnerInstanceID string,
	expectedDispatchedAt int64,
) (bool, *protocol.EventRecord, error) {
	attemptID = strings.TrimSpace(attemptID)
	runnerInstanceID = strings.TrimSpace(runnerInstanceID)
	if attemptID == "" || runnerInstanceID == "" || expectedDispatchedAt <= 0 {
		return false, nil, nil
	}
	var rolledBack bool
	var evPtr *protocol.EventRecord
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `
			UPDATE attempts
			SET runner_instance_id = NULL,
			    hebi8_inbox_ack_json = '',
			    dispatched_decision_seq = 0,
			    dispatched_at = 0
			WHERE attempt_id = ?
			  AND state = 'leased'
			  AND runner_instance_id = ?
			  AND dispatched_at = ?
			  AND runner_received_at = 0
			  AND last_renewed_at = 0
			  AND reconciled_at = 0
			  AND last_acked_outbox = 0
		`, attemptID, runnerInstanceID, expectedDispatchedAt)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		if n == 0 {
			return nil
		}
		rolledBack = true
		var projectID, taskID string
		if err := tx.QueryRowContext(ctx, `SELECT project_id, task_id FROM attempts WHERE attempt_id = ?`, attemptID).Scan(&projectID, &taskID); err != nil {
			return err
		}
		ev, evErr := insertEventTx(ctx, tx, eventInsert{
			StreamID:   "task:" + taskID,
			ProjectID:  projectID,
			TaskID:     taskID,
			AttemptID:  attemptID,
			ActorKind:  protocol.ActorSystem,
			ActorID:    "hub:scheduler",
			Kind:       protocol.EventAttemptStateChanged,
			Visibility: protocol.VisibilityTimeline,
			Payload: map[string]any{
				"attemptId":    attemptID,
				"taskId":       taskID,
				"state":        string(protocol.AttemptLeased),
				"dispatchedAt": nil,
				"rolledBack":   true,
			},
			CreatedAt: time.Now().UnixMilli(),
		})
		if evErr != nil {
			return evErr
		}
		evPtr = &ev
		return nil
	})
	return rolledBack, evPtr, err
}
