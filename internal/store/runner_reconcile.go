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

// SteerConsumeNotice identifies a task whose steered attempt ended during reconciliation.
type SteerConsumeNotice struct {
	TaskID       string
	SteerInputID string
}

// ReconcileRunnerHelloResult holds the hub.welcome reconcile payload and any events emitted.
type ReconcileRunnerHelloResult struct {
	Reconcile                  protocol.HubWelcomeReconcile
	Events                     []protocol.EventRecord
	SteerTasksToConsume        []SteerConsumeNotice
	EscalatedReviewGateWorkers []string
	FinalizedExpiredCount      int
}

// ReconcileRunnerHello performs liveness reconciliation when orbit-runner connects or reconnects:
//  1. Updates machine liveness, resources, and adapters; emits machine.state_changed on transitions.
//  2. Absorbs handledApprovalDecisions with strict machine/attempt/instance/decisionId verification (B8).
//  3. Distinguishes same-instance transient reconnect (including locally finalized attempts with unacked
//     outbox frames per B3) from lease expiration (B4) and changed runnerInstanceId process restart (B6).
func (s *Store) ReconcileRunnerHello(ctx context.Context, hello protocol.RunnerHelloFrame, leaseTTLMs int64) (ReconcileRunnerHelloResult, error) {
	var res ReconcileRunnerHelloResult
	res.Reconcile = protocol.HubWelcomeReconcile{
		AckedOutboxByAttempt:  map[string]int64{},
		LeaseExpiresByAttempt: map[string]int64{},
		AbortAttemptIDs:       []string{},
		RedeliverApprovals:    []protocol.ApprovalDecisionPayload{},
	}
	now := time.Now().UnixMilli()
	if leaseTTLMs <= 0 {
		leaseTTLMs = 45000
	}

	resources := hello.Resources
	if resources == nil {
		resources = map[string]protocol.ResourceState{}
	}
	resJSON, err := json.Marshal(resources)
	if err != nil {
		return res, err
	}
	var adaptersVal any
	if len(hello.AgentProbes) > 0 {
		ready := deriveReadyAdaptersFromProbes(hello.AgentProbes)
		if b, err := json.Marshal(ready); err == nil {
			adaptersVal = string(b)
		}
	} else if len(hello.Adapters) > 0 {
		if b, err := json.Marshal(hello.Adapters); err == nil {
			adaptersVal = string(b)
		}
	}
	var agentsVal any
	if len(hello.AgentProbes) > 0 {
		if b, err := json.Marshal(hello.AgentProbes); err == nil {
			agentsVal = string(b)
		}
	}
	var capsVal any
	if len(hello.Capabilities) > 0 {
		if b, err := json.Marshal(hello.Capabilities); err == nil {
			capsVal = string(b)
		}
	}

	err = s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		// 1. Update machine status -> online
		var prevStatus, existingQuotasRaw string
		if err := tx.QueryRowContext(ctx, `SELECT status, agent_quotas_json FROM machines WHERE machine_id = ?`, hello.MachineID).Scan(&prevStatus, &existingQuotasRaw); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("%w: machine %s", ErrNotFound, hello.MachineID)
			}
			return err
		}
		var quotasVal any
		if len(hello.AgentQuotas) > 0 {
			var existingQuotas []protocol.AgentQuotaSnapshot
			_ = json.Unmarshal([]byte(existingQuotasRaw), &existingQuotas)
			mergedQuotas := mergeAgentQuotaSnapshots(existingQuotas, hello.AgentQuotas)
			if b, err := json.Marshal(mergedQuotas); err == nil {
				quotasVal = string(b)
			}
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE machines
			SET status = 'online',
			    runner_version = ?,
			    resources_json = ?,
			    adapters_json = COALESCE(?, adapters_json),
			    agents_json = COALESCE(?, agents_json),
			    agent_quotas_json = COALESCE(?, agent_quotas_json),
			    runner_caps_json = COALESCE(?, runner_caps_json),
			    last_seen_at = ?,
			    updated_at = ?
			WHERE machine_id = ?
		`, hello.RunnerVersion, string(resJSON), adaptersVal, agentsVal, quotasVal, capsVal, now, now, hello.MachineID); err != nil {
			return err
		}
		if prevStatus != string(protocol.MachineOnline) {
			ev, err := insertEventTx(ctx, tx, eventInsert{
				StreamID:   "global",
				ActorKind:  protocol.ActorSystem,
				ActorID:    "runner-reconcile",
				Kind:       protocol.EventMachineStateChanged,
				Visibility: protocol.VisibilityTimeline,
				Payload: map[string]any{
					"machineId":  hello.MachineID,
					"prevStatus": prevStatus,
					"status":     protocol.MachineOnline,
				},
				CreatedAt: now,
			})
			if err != nil {
				return err
			}
			res.Events = append(res.Events, ev)
		}

		// 2. Absorb handledApprovalDecisions BEFORE evaluating pending_delivery state (B8 strict binding)
		for _, hd := range hello.HandledApprovalDecisions {
			if hd.ApprovalID == "" || hd.DecisionID == "" || hd.AttemptID == "" {
				continue
			}
			if err := consumeApprovalAckByDecisionTx(ctx, tx, hello.MachineID, hello.RunnerInstanceID, hd.AttemptID, hd.ApprovalID, hd.DecisionID, hd.Outcome, now, &res.Events); err != nil {
				return err
			}
		}

		liveAttemptMap := map[string]protocol.LiveAttemptInfo{}
		for _, la := range hello.LiveAttempts {
			if la.AttemptID != "" {
				liveAttemptMap[la.AttemptID] = la
			}
		}
		liveApprovalSet := map[string]bool{}
		for _, id := range hello.LivePendingApprovalIDs {
			if id != "" {
				liveApprovalSet[id] = true
			}
		}

		// Include all provisional passive expiries on this machine (so unresumed ones close their
		// recovery window immediately) plus any expired attempts still reported live by this Runner.
		args := []any{hello.MachineID, provisionalExpiredErrorCode}
		expiredExtra := ""
		if len(liveAttemptMap) > 0 {
			for id := range liveAttemptMap {
				args = append(args, id)
			}
			expiredExtra = fmt.Sprintf(" OR (state = 'expired' AND attempt_id IN (%s))", sqlPlaceholders(len(liveAttemptMap)))
		}
		rows, err := tx.QueryContext(ctx, fmt.Sprintf(`
			SELECT attempt_id FROM attempts
			WHERE machine_id = ? AND (state IN (%s) OR (state = 'expired' AND error_code = ?)%s)
		`, protocol.SQLInClause(protocol.ActiveAttemptStates), expiredExtra), args...)
		if err != nil {
			return err
		}
		var reconcileIDs []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return err
			}
			reconcileIDs = append(reconcileIDs, id)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()

		knownActive := map[string]bool{}
		for _, aid := range reconcileIDs {
			att, err := loadAttemptRecordTx(ctx, tx, aid)
			if err != nil {
				return err
			}

			la, runnerHasLive := liveAttemptMap[aid]
			sameInstance := (att.RunnerInstanceID == "" && runnerHasLive && la.LeaseToken == att.LeaseToken) ||
				(att.RunnerInstanceID != "" && att.RunnerInstanceID == hello.RunnerInstanceID)
			leaseValid := att.State != protocol.AttemptExpired && att.LeaseExpiresAt >= now

			if att.State == protocol.AttemptLeased && att.RunnerInstanceID == "" && !runnerHasLive {
				if att.CancelRequested {
					_, escalated, err := cancelAttemptWithAffectedTx(ctx, tx, att, "runner-reconcile", "取消请求在派发前生效", now, &res.Events)
					if err != nil {
						return err
					}
					if len(escalated) > 0 {
						res.EscalatedReviewGateWorkers = dedupeStrings(append(res.EscalatedReviewGateWorkers, escalated...))
					}
					if att.CancelReasonKind == "steer" {
						if _, err := tx.ExecContext(ctx, `
							UPDATE tasks SET pending_queue_drain = 1, pending_steer_input_id = ?
							WHERE task_id = ?
						`, att.SteerInputID, att.TaskID); err != nil {
							return err
						}
						res.SteerTasksToConsume = append(res.SteerTasksToConsume, SteerConsumeNotice{
							TaskID:       att.TaskID,
							SteerInputID: att.SteerInputID,
						})
					} else if att.CancelReasonKind == CancelReasonPrewarmRelease {
						if hasQueued, qErr := hasQueuedPendingInputsTx(ctx, tx, att.TaskID); qErr == nil && hasQueued {
							res.SteerTasksToConsume = append(res.SteerTasksToConsume, SteerConsumeNotice{TaskID: att.TaskID})
						}
					}
					continue
				}
				if !leaseValid {
					if err := expireAttemptInTx(ctx, tx, &att, now, "runner-reconcile", &res.Events, &res.EscalatedReviewGateWorkers); err != nil {
						return err
					}
					_, _ = tx.ExecContext(ctx, `UPDATE attempts SET reconciled_at = ? WHERE attempt_id = ?`, now, aid)
					continue
				}
				// Not dispatched yet — Hub will dispatch it after welcome; keep leased and bind nothing yet
				knownActive[aid] = true
				continue
			}

			// Locally finished attempts still need an active lease to drain their Outbox.
			resume := leaseValid && sameInstance && runnerHasLive && la.LeaseToken == att.LeaseToken
			if !leaseValid && runnerHasLive {
				resume, err = canReadoptSameInstanceAttemptTx(ctx, tx, att, hello.MachineID, hello.RunnerInstanceID, la.LeaseToken)
				if err != nil {
					return err
				}
			}
			if resume {
				knownActive[aid] = true
				newExp := now + leaseTTLMs
				if err := reconcileAttemptLeaseTx(ctx, tx, &att, hello.RunnerInstanceID, la, now, newExp, &res.Events); err != nil {
					return err
				}
				res.Reconcile.AckedOutboxByAttempt[aid] = att.LastAckedOutbox
				res.Reconcile.LeaseExpiresByAttempt[aid] = newExp

				// B10: Re-issue abort for active attempts with persisted cancel_requested=1.
				if att.CancelRequested && !la.PendingFinal {
					res.Reconcile.AbortAttemptIDs = append(res.Reconcile.AbortAttemptIDs, aid)
					continue
				}

				if la.PendingFinal {
					// Already finalized locally on Runner — let Runner drain its outbox frames cleanly.
					continue
				}

				// Redeliver any *_pending_delivery approvals AND unblock already-expired/timed-out approvals
				// whose ACP handle is still live in memory (B7).
				apRows, err := tx.QueryContext(ctx, approvalSelectSQL+`
					WHERE attempt_id = ? AND state IN ('pending', 'approved_pending_delivery', 'rejected_pending_delivery', 'expired', 'uncertain')
					ORDER BY created_at ASC
				`, aid)
				if err != nil {
					return err
				}
				var attemptApprovals []protocol.ApprovalView
				for apRows.Next() {
					ap, err := scanApprovalView(apRows)
					if err != nil {
						apRows.Close()
						return err
					}
					attemptApprovals = append(attemptApprovals, ap)
				}
				apRows.Close()
				for _, ap := range attemptApprovals {
					if !liveApprovalSet[ap.ApprovalID] {
						continue
					}
					switch ap.State {
					case protocol.ApprovalApprovedPendingDelivery, protocol.ApprovalRejectedPendingDelivery:
						if ap.DecisionID != "" && ap.SelectedOptionID != "" {
							decBy := protocol.ApprovalDecidedByHuman
							if ap.DecidedBy != nil {
								decBy = *ap.DecidedBy
							}
							res.Reconcile.RedeliverApprovals = append(res.Reconcile.RedeliverApprovals, protocol.ApprovalDecisionPayload{
								ApprovalID:    ap.ApprovalID,
								DecisionID:    ap.DecisionID,
								AttemptID:     ap.AttemptID,
								PayloadSHA256: ap.PayloadSHA256,
								OptionID:      ap.SelectedOptionID,
								DecidedBy:     decBy,
								Elicitation:   ap.Elicitation,
							})
						}
					case protocol.ApprovalPending:
						if ap.ExpiresAt > 0 && ap.ExpiresAt <= now {
							if _, err := tx.ExecContext(ctx, `UPDATE approvals SET state = 'expired' WHERE approval_id = ? AND state = 'pending'`, ap.ApprovalID); err != nil {
								return err
							}
							if _, err := tx.ExecContext(ctx, `UPDATE inbox_items SET state = 'resolved', resolved_at = ?, updated_at = ? WHERE inbox_id = ? AND state = 'open'`, now, now, "inb:apr:"+ap.ApprovalID); err != nil {
								return err
							}
							ev, err := insertEventTx(ctx, tx, eventInsert{
								StreamID:   "task:" + ap.TaskID,
								ProjectID:  ap.ProjectID,
								TaskID:     ap.TaskID,
								AttemptID:  ap.AttemptID,
								ActorKind:  protocol.ActorSystem,
								ActorID:    "approval-expiry",
								Kind:       protocol.EventApprovalExpired,
								Visibility: protocol.VisibilityInbox,
								Payload: map[string]any{
									"approvalId": ap.ApprovalID,
									"prevState":  ap.State,
									"newState":   protocol.ApprovalExpired,
								},
								CreatedAt: now,
							})
							if err != nil {
								return err
							}
							res.Events = append(res.Events, ev)
							if _, err := restoreAttemptAfterApprovalSettledTx(ctx, tx, ap.TaskID, ap.AttemptID, now); err != nil {
								return err
							}
							if err := clearStaleActionRequiredNotifyTx(ctx, tx, ap.TaskID, now, &res.Events); err != nil {
								return err
							}
							var refreshed string
							if tx.QueryRowContext(ctx, `SELECT state FROM attempts WHERE attempt_id = ?`, aid).Scan(&refreshed) == nil && refreshed != "" {
								att.State = protocol.AttemptState(refreshed)
							}
							res.Reconcile.RedeliverApprovals = append(res.Reconcile.RedeliverApprovals, protocol.ApprovalDecisionPayload{
								ApprovalID:    ap.ApprovalID,
								DecisionID:    "exp_" + ap.ApprovalID,
								AttemptID:     ap.AttemptID,
								PayloadSHA256: ap.PayloadSHA256,
								DecidedBy:     protocol.ApprovalDecidedByPolicy,
								Expired:       true,
							})
						}
					case protocol.ApprovalExpired, protocol.ApprovalUncertain:
						decID := ap.DecisionID
						if decID == "" {
							decID = "exp_" + ap.ApprovalID
						}
						res.Reconcile.RedeliverApprovals = append(res.Reconcile.RedeliverApprovals, protocol.ApprovalDecisionPayload{
							ApprovalID:    ap.ApprovalID,
							DecisionID:    decID,
							AttemptID:     ap.AttemptID,
							PayloadSHA256: ap.PayloadSHA256,
							DecidedBy:     protocol.ApprovalDecidedByPolicy,
							Expired:       true,
						})
					}
				}
				continue
			}

			// A fenced historical attempt must not change its successor's task, while any provisional
			// passive expiry not resumed by this Runner now definitively closes its recovery window.
			finalizeIfUnrecovered := func() error {
				if hello.RunnerInstanceID == "" || att.State != protocol.AttemptExpired || att.ErrorCode != provisionalExpiredErrorCode {
					return nil
				}
				restarted := att.RunnerInstanceID != "" && att.RunnerInstanceID != hello.RunnerInstanceID
				code := "RUNNER_LEASE_LOST"
				if restarted {
					code = "RUNNER_RESTARTED"
				}
				finalized, fErr := finalizeUnrecoveredExpiredAttemptTx(ctx, tx, aid, code, now, restarted)
				if fErr != nil {
					return fErr
				}
				if finalized {
					res.FinalizedExpiredCount++
				}
				return nil
			}
			if att.State == protocol.AttemptExpired {
				if err := finalizeIfUnrecovered(); err != nil {
					return err
				}
				continue
			}
			if !leaseValid {
				if err := expireAttemptInTx(ctx, tx, &att, now, "runner-reconcile", &res.Events, &res.EscalatedReviewGateWorkers); err != nil {
					return err
				}
				_, _ = tx.ExecContext(ctx, `UPDATE attempts SET reconciled_at = ? WHERE attempt_id = ?`, now, aid)
				if err := finalizeIfUnrecovered(); err != nil {
					return err
				}
				continue
			}

			// Different runnerInstanceId (Runner process restarted!) OR live attempt vanished
			hasUncertain, err := expireOrMarkUncertainApprovalsTx(ctx, tx, aid, now, &res.Events)
			if err != nil {
				return err
			}

			if att.CancelRequested && !hasUncertain {
				unstarted := att.State == protocol.AttemptLeased &&
					strings.TrimSpace(att.RunnerInstanceID) == "" &&
					att.DispatchedAt == 0 &&
					att.LastAckedOutbox == 0
				_, escalated, err := cancelAttemptWithAffectedTx(ctx, tx, att, "runner-reconcile", "已请求取消且 Runner 未继续持有该尝试", now, &res.Events)
				if err != nil {
					return err
				}
				if len(escalated) > 0 {
					res.EscalatedReviewGateWorkers = dedupeStrings(append(res.EscalatedReviewGateWorkers, escalated...))
				}
				if !unstarted && strings.TrimSpace(att.WBSessionID) != "" {
					if _, err := tx.ExecContext(ctx, `
						UPDATE agent_sessions
						SET locked = 1, runtime_state = 'dead', provider_session_id = NULL, last_activity_at = ?
						WHERE wb_session_id = ?
					`, now, att.WBSessionID); err != nil {
						return err
					}
				}
				if att.CancelReasonKind == "steer" {
					if _, err := tx.ExecContext(ctx, `
						UPDATE tasks SET pending_queue_drain = 1, pending_steer_input_id = ?
						WHERE task_id = ?
					`, att.SteerInputID, att.TaskID); err != nil {
						return err
					}
					res.SteerTasksToConsume = append(res.SteerTasksToConsume, SteerConsumeNotice{
						TaskID:       att.TaskID,
						SteerInputID: att.SteerInputID,
					})
				} else if att.CancelReasonKind == CancelReasonPrewarmRelease {
					if hasQueued, qErr := hasQueuedPendingInputsTx(ctx, tx, att.TaskID); qErr == nil && hasQueued {
						res.SteerTasksToConsume = append(res.SteerTasksToConsume, SteerConsumeNotice{TaskID: att.TaskID})
					}
				}
				continue
			}

			if hasUncertain {
				reason := "批准期间 Runner 重启，工具可能已执行，请核对现场后再决定是否重跑"
				if _, err := tx.ExecContext(ctx, `
					UPDATE attempts
					SET state = 'needs_verification', error_code = 'APPROVAL_CRASH_WINDOW', error_detail = ?, execution_disposition = 'possibly_executed', reconciled_at = ?, finished_at = ?, wave2_settled = 0
					WHERE attempt_id = ?
				`, reason, now, now, aid); err != nil {
					return err
				}
				if att.WBSessionID != "" {
					_, _ = tx.ExecContext(ctx, `UPDATE agent_sessions SET locked = 1, runtime_state = 'dead', provider_session_id = NULL WHERE wb_session_id = ?`, att.WBSessionID)
				}
				if _, err := tx.ExecContext(ctx, `
					UPDATE tasks
					SET state = 'in_review', active_attempt_id = NULL, waiting_reason = ?, version = version + 1, updated_at = ?
					WHERE task_id = ? AND active_attempt_id = ?
				`, reason, now, att.TaskID, aid); err != nil {
					return err
				}
				if err := upsertBlockedInboxTx(ctx, tx, att.ProjectID, att.TaskID, aid, "待核对现场 · 批准窗口崩溃", reason, 1, now); err != nil {
					return err
				}
				if err := enqueueChildParentNotificationTx(ctx, tx, att.TaskID, aid, protocol.AttemptNeedsVerification, now); err != nil {
					return err
				}
				ev, err := insertEventTx(ctx, tx, eventInsert{
					StreamID:   "task:" + att.TaskID,
					ProjectID:  att.ProjectID,
					TaskID:     att.TaskID,
					AttemptID:  aid,
					ActorKind:  protocol.ActorSystem,
					ActorID:    "runner-reconcile",
					Kind:       protocol.EventAttemptFinished,
					Visibility: protocol.VisibilityInbox,
					Payload: map[string]any{
						"state":     protocol.AttemptNeedsVerification,
						"errorCode": "APPROVAL_CRASH_WINDOW",
						"reason":    reason,
					},
					CreatedAt: now,
				})
				if err != nil {
					return err
				}
				res.Events = append(res.Events, ev)
				sum := "待核对现场: " + reason
				if err := touchHumanParticipatedEventTx(ctx, tx, att.TaskID, ev.Seq, sum); err != nil {
					return err
				}
			} else {
				confirmedUnstarted := att.State == protocol.AttemptLeased &&
					strings.TrimSpace(att.RunnerInstanceID) == "" &&
					att.DispatchedAt == 0 &&
					att.LastAckedOutbox == 0
				execDisp := protocol.ExecutionPossiblyExecuted
				errCode := "RUNNER_RESTARTED"
				reason := "Runner 进程重启，挂起尝试可能已开始执行，请先核对现场再决定是否重跑"
				inboxTitle := "Runner 重启 · 请核对现场"
				if confirmedUnstarted {
					execDisp = protocol.ExecutionConfirmedUnstarted
					errCode = "RUNNER_RESTARTED_UNSTARTED"
					reason = "Runner 进程重启，该尝试尚未派发开工，已确认未启动执行"
					inboxTitle = "Runner 重启 · 未启动执行"
				}
				if _, err := tx.ExecContext(ctx, `
					UPDATE attempts
					SET state = 'expired', error_code = ?, error_detail = ?, execution_disposition = ?, reconciled_at = ?, finished_at = ?, wave2_settled = 0
					WHERE attempt_id = ?
				`, errCode, reason, string(execDisp), now, now, aid); err != nil {
					return err
				}
				if execDisp == protocol.ExecutionPossiblyExecuted && att.WBSessionID != "" {
					_, _ = tx.ExecContext(ctx, `UPDATE agent_sessions SET locked = 1, runtime_state = 'dead', provider_session_id = NULL WHERE wb_session_id = ?`, att.WBSessionID)
				}
				att.State = protocol.AttemptExpired
				att.ErrorCode = errCode
				att.ErrorDetail = reason
				att.ExecutionDisposition = execDisp
				if err := releaseQueuedAnnotationsTx(ctx, tx, aid); err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, `
					UPDATE tasks
					SET state = 'failed', active_attempt_id = NULL, waiting_reason = ?, version = version + 1, ready_version = ready_version + 1, updated_at = ?
					WHERE task_id = ? AND active_attempt_id = ?
				`, reason, now, att.TaskID, aid); err != nil {
					return err
				}
				if err := upsertBlockedInboxTx(ctx, tx, att.ProjectID, att.TaskID, aid, inboxTitle, reason, 2, now); err != nil {
					return err
				}
				if err := enqueueChildParentNotificationTx(ctx, tx, att.TaskID, aid, protocol.AttemptExpired, now); err != nil {
					return err
				}
				ev, err := insertEventTx(ctx, tx, eventInsert{
					StreamID:   "task:" + att.TaskID,
					ProjectID:  att.ProjectID,
					TaskID:     att.TaskID,
					AttemptID:  aid,
					ActorKind:  protocol.ActorSystem,
					ActorID:    "runner-reconcile",
					Kind:       protocol.EventAttemptFinished,
					Visibility: protocol.VisibilityInbox,
					Payload: map[string]any{
						"state":                protocol.AttemptExpired,
						"errorCode":            errCode,
						"reason":               reason,
						"executionDisposition": execDisp,
					},
					CreatedAt: now,
				})
				if err != nil {
					return err
				}
				res.Events = append(res.Events, ev)
				expSum := "执行过期: " + reason
				if err := touchHumanParticipatedEventTx(ctx, tx, att.TaskID, ev.Seq, expSum); err != nil {
					return err
				}
			}
		}

		// 4. For any attempt claimed live by runner that Hub no longer considers active, tell runner to abort
		//    and also report its ackedOutbox watermark so outbox can drain cleanly into late_history.
		for aid, la := range liveAttemptMap {
			if knownActive[aid] {
				continue
			}
			res.Reconcile.AbortAttemptIDs = append(res.Reconcile.AbortAttemptIDs, aid)
			var lastAck int64
			err := tx.QueryRowContext(ctx, `
				UPDATE attempts
				SET reconciled_at = ?,
				    runner_received_at = CASE WHEN runner_received_at = 0 AND ? > 0 THEN ? ELSE runner_received_at END,
				    pending_outbox_at = CASE WHEN ? > 0 THEN ? ELSE pending_outbox_at END
				WHERE attempt_id = ? AND machine_id = ? AND lease_token = ?
				RETURNING last_acked_outbox
			`, now, la.RunnerReceivedAt, la.RunnerReceivedAt, la.OldestPendingOutboxAt, la.OldestPendingOutboxAt,
				aid, hello.MachineID, la.LeaseToken).Scan(&lastAck)
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			if err != nil {
				return err
			}
			res.Reconcile.AckedOutboxByAttempt[aid] = lastAck
		}

		return nil
	})
	return res, err
}
