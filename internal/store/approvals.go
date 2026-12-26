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

const approvalSelectSQL = `
	SELECT approval_id, project_id, task_id, attempt_id, kind, action_name, target_env,
	       input_sha, payload_json, payload_sha256, acp_rpc_id, runner_instance_id,
	       options_json, requested_by, state, decision_id, selected_option_id,
	       decided_by, decision_note, decision_payload_json, delivery_attempted, expires_at, created_at, decided_at, consumed_at
	FROM approvals
`

func scanApprovalView(scanner interface{ Scan(...any) error }) (protocol.ApprovalView, error) {
	var a protocol.ApprovalView
	var kind, payloadJSON, optionsJSON, reqBy, state string
	var acpRPC, runnerInst, decID, selOpt, decBy, decNote, decPayload sql.NullString
	var deliveryAttempted int
	var decAt, consAt sql.NullInt64
	if err := scanner.Scan(
		&a.ApprovalID, &a.ProjectID, &a.TaskID, &a.AttemptID,
		&kind, &a.ActionName, &a.TargetEnv, &a.InputSHA,
		&payloadJSON, &a.PayloadSHA256, &acpRPC, &runnerInst,
		&optionsJSON, &reqBy, &state, &decID, &selOpt,
		&decBy, &decNote, &decPayload, &deliveryAttempted, &a.ExpiresAt, &a.CreatedAt, &decAt, &consAt,
	); err != nil {
		return a, err
	}
	a.DeliveryAttempted = deliveryAttempted != 0
	a.Kind = protocol.ApprovalKind(kind)
	a.RequestedBy = protocol.ApprovalRequestedBy(reqBy)
	a.State = protocol.ApprovalState(state)
	if acpRPC.Valid {
		a.ACPRPCID = acpRPC.String
	}
	if runnerInst.Valid {
		a.RunnerInstanceID = runnerInst.String
	}
	if decID.Valid {
		a.DecisionID = decID.String
	}
	if selOpt.Valid {
		a.SelectedOptionID = selOpt.String
	}
	if decBy.Valid {
		v := protocol.ApprovalDecidedBy(decBy.String)
		a.DecidedBy = &v
	}
	if decNote.Valid {
		a.DecisionNote = decNote.String
	}
	if decPayload.Valid && strings.TrimSpace(decPayload.String) != "" {
		var ed protocol.ElicitationDecision
		if err := json.Unmarshal([]byte(decPayload.String), &ed); err == nil && ed.Action != "" {
			a.Elicitation = &ed
		}
	}
	if decAt.Valid {
		v := decAt.Int64
		a.DecidedAt = &v
	}
	if consAt.Valid {
		v := consAt.Int64
		a.ConsumedAt = &v
	}
	a.Payload = map[string]any{}
	if payloadJSON != "" {
		_ = json.Unmarshal([]byte(payloadJSON), &a.Payload)
	}
	a.Options = []protocol.ApprovalOption{}
	if optionsJSON != "" {
		_ = json.Unmarshal([]byte(optionsJSON), &a.Options)
	}
	return a, nil
}

// GetApproval returns one approval by ID.
func (s *Store) GetApproval(ctx context.Context, approvalID string) (protocol.ApprovalView, error) {
	row := s.ro.QueryRowContext(ctx, approvalSelectSQL+` WHERE approval_id = ?`, approvalID)
	ap, err := scanApprovalView(row)
	if errors.Is(err, sql.ErrNoRows) {
		return ap, fmt.Errorf("%w: approval %s", ErrNotFound, approvalID)
	}
	return ap, err
}

// ListApprovals returns approvals optionally filtered by state.
func (s *Store) ListApprovals(ctx context.Context, stateFilter protocol.ApprovalState) ([]protocol.ApprovalView, error) {
	out := []protocol.ApprovalView{}
	var (
		rows *sql.Rows
		err  error
	)
	if stateFilter != "" {
		rows, err = s.ro.QueryContext(ctx, approvalSelectSQL+` WHERE state = ? ORDER BY created_at DESC LIMIT 100`, string(stateFilter))
	} else {
		rows, err = s.ro.QueryContext(ctx, approvalSelectSQL+` ORDER BY created_at DESC LIMIT 100`)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		ap, err := scanApprovalView(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, ap)
	}
	return out, rows.Err()
}

// DecideApprovalParams contains validated inputs for a human approval decision.
type DecideApprovalParams struct {
	ApprovalID            string
	OptionID              string
	ExpectedAttemptID     string
	ExpectedPayloadSHA256 string
	DecidedBy             protocol.ApprovalDecidedBy
	ActorID               string
	Note                  string
	Elicitation           *protocol.ElicitationDecision
}

// DecideApprovalResult returns the updated approval, machine to notify, wire payload, and events.
type DecideApprovalResult struct {
	Approval  protocol.ApprovalView
	MachineID string
	Decision  protocol.ApprovalDecisionPayload
	Expired   bool
	Events    []protocol.EventRecord
}

// ErrApprovalNotDeliverable is returned when an approval can no longer be delivered
// to a Runner (e.g., concurrently cancelled, expired, reconciled, or terminated).
var ErrApprovalNotDeliverable = errors.New("approval is no longer deliverable")

const activeAttemptSQLFilter = `EXISTS (
					SELECT 1 FROM attempts a
					WHERE a.attempt_id = approvals.attempt_id
					  AND a.cancel_requested = 0
					  AND a.state IN ('leased', 'preparing', 'waiting_resource', 'running', 'swarm_monitoring', 'waiting_approval')
				  )`

// MarkApprovalsDeliveryAttempted records that Hub actually began writing the approval decision frame
// over a live Runner WebSocket connection (B6).
func (s *Store) MarkApprovalsDeliveryAttempted(ctx context.Context, approvalIDs []string) error {
	unique := dedupeStrings(approvalIDs)
	if len(unique) == 0 {
		return nil
	}
	return s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		for _, id := range unique {
			res, err := tx.ExecContext(ctx, `
				UPDATE approvals
				SET delivery_attempted = 1
				WHERE approval_id = ?
				  AND state IN ('approved_pending_delivery', 'rejected_pending_delivery', 'expired')
				  AND `+activeAttemptSQLFilter+`
			`, id)
			if err != nil {
				return err
			}
			n, err := res.RowsAffected()
			if err != nil {
				return err
			}
			if n == 0 {
				return fmt.Errorf("%w: %s", ErrApprovalNotDeliverable, id)
			}
		}
		return nil
	})
}

// MarkApprovalStateDeliveryAttempted records delivery_attempted=1 only if the approval row still matches
// the exact expected state (and decision_id for non-expired decisions) on an active uncancelled attempt.
func (s *Store) MarkApprovalStateDeliveryAttempted(ctx context.Context, approvalID, decisionID string, expectedState protocol.ApprovalState) error {
	return s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		var (
			res sql.Result
			err error
		)
		if expectedState == protocol.ApprovalExpired {
			res, err = tx.ExecContext(ctx, `
				UPDATE approvals
				SET delivery_attempted = 1
				WHERE approval_id = ?
				  AND state = 'expired'
				  AND `+activeAttemptSQLFilter+`
			`, approvalID)
		} else {
			if strings.TrimSpace(decisionID) == "" {
				return fmt.Errorf("%w: %s (empty decision_id)", ErrApprovalNotDeliverable, approvalID)
			}
			res, err = tx.ExecContext(ctx, `
				UPDATE approvals
				SET delivery_attempted = 1
				WHERE approval_id = ?
				  AND state = ?
				  AND decision_id = ?
				  AND `+activeAttemptSQLFilter+`
			`, approvalID, string(expectedState), decisionID)
		}
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			return fmt.Errorf("%w: %s", ErrApprovalNotDeliverable, approvalID)
		}
		return nil
	})
}

// MarkApprovalFramesDeliveryAttempted marks delivery_attempted=1 for each frame only when the DB row
// still matches the frame's expiry/decision kind, decision_id (for non-expired), and an active uncancelled attempt.
func (s *Store) MarkApprovalFramesDeliveryAttempted(ctx context.Context, frames []protocol.ApprovalDecisionFrame) error {
	if len(frames) == 0 {
		return nil
	}
	return s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		for _, f := range frames {
			if f.ApprovalID == "" {
				continue
			}
			var (
				res sql.Result
				err error
			)
			if f.Expired {
				res, err = tx.ExecContext(ctx, `
					UPDATE approvals
					SET delivery_attempted = 1
					WHERE approval_id = ?
					  AND state = 'expired'
					  AND `+activeAttemptSQLFilter+`
				`, f.ApprovalID)
			} else {
				if strings.TrimSpace(f.DecisionID) == "" {
					return fmt.Errorf("%w: %s (empty decision_id)", ErrApprovalNotDeliverable, f.ApprovalID)
				}
				res, err = tx.ExecContext(ctx, `
					UPDATE approvals
					SET delivery_attempted = 1
					WHERE approval_id = ?
					  AND state IN ('approved_pending_delivery', 'rejected_pending_delivery')
					  AND decision_id = ?
					  AND `+activeAttemptSQLFilter+`
				`, f.ApprovalID, f.DecisionID)
			}
			if err != nil {
				return err
			}
			n, err := res.RowsAffected()
			if err != nil {
				return err
			}
			if n == 0 {
				return fmt.Errorf("%w: %s", ErrApprovalNotDeliverable, f.ApprovalID)
			}
		}
		return nil
	})
}

// ClearApprovalsDeliveryAttempted reverts delivery_attempted back to 0 if an immediate WS write error
// proved the frame was never transmitted over the wire (B6).
func (s *Store) ClearApprovalsDeliveryAttempted(ctx context.Context, approvalIDs []string) error {
	unique := dedupeStrings(approvalIDs)
	if len(unique) == 0 {
		return nil
	}
	return s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		for _, id := range unique {
			if _, err := tx.ExecContext(ctx, `
				UPDATE approvals
				SET delivery_attempted = 0
				WHERE approval_id = ? AND state IN ('approved_pending_delivery', 'rejected_pending_delivery', 'expired')
			`, id); err != nil {
				return err
			}
		}
		return nil
	})
}

// DecideApproval enforces human identity, option membership, attempt & payload SHA binding,
// expiration, and pending state; transitions to approved_pending_delivery or rejected_pending_delivery,
// resolves the approval inbox card in the SAME transaction, and emits approval.decided.
// B7: When an approval is already past expires_at, the 'expired' state transition, inbox resolution,
// attempt resume_state restoration, and approval.expired event are COMMITTED before returning ErrConflict.
func (s *Store) DecideApproval(ctx context.Context, p DecideApprovalParams) (DecideApprovalResult, error) {
	var res DecideApprovalResult
	now := time.Now().UnixMilli()

	if p.DecidedBy != protocol.ApprovalDecidedByHuman {
		return res, fmt.Errorf("%w: only human identity may decide approvals", ErrForbidden)
	}
	if p.ActorID == "" {
		p.ActorID = "human"
	}

	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		row := tx.QueryRowContext(ctx, approvalSelectSQL+` WHERE approval_id = ?`, p.ApprovalID)
		ap, err := scanApprovalView(row)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: approval %s", ErrNotFound, p.ApprovalID)
		}
		if err != nil {
			return err
		}

		if ap.State != protocol.ApprovalPending {
			return fmt.Errorf("%w: approval %s is in state %s, expected pending", ErrConflict, ap.ApprovalID, ap.State)
		}
		if ap.ExpiresAt <= now {
			// B7: Commit expired transition + resolve inbox + emit event + unblock runner, THEN return ErrConflict after commit!
			if _, err := tx.ExecContext(ctx, `UPDATE approvals SET state = 'expired' WHERE approval_id = ? AND state = 'pending'`, ap.ApprovalID); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE inbox_items SET state = 'resolved', resolved_at = ?, updated_at = ? WHERE inbox_id = ? AND state = 'open'`, now, now, "inb:apr:"+ap.ApprovalID); err != nil {
				return err
			}
			var machineID string
			_ = tx.QueryRowContext(ctx, `SELECT machine_id FROM attempts WHERE attempt_id = ?`, ap.AttemptID).Scan(&machineID)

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

			ap.State = protocol.ApprovalExpired
			res.Approval = ap
			res.MachineID = machineID
			res.Expired = true
			res.Decision = protocol.ApprovalDecisionPayload{
				ApprovalID:    ap.ApprovalID,
				DecisionID:    "exp_" + ap.ApprovalID,
				AttemptID:     ap.AttemptID,
				PayloadSHA256: ap.PayloadSHA256,
				DecidedBy:     protocol.ApprovalDecidedByPolicy,
				Expired:       true,
			}
			return nil
		}
		if p.ExpectedAttemptID == "" || ap.AttemptID != p.ExpectedAttemptID {
			return fmt.Errorf("%w: expectedAttemptId %q does not match approval attempt %q", ErrConflict, p.ExpectedAttemptID, ap.AttemptID)
		}
		if p.ExpectedPayloadSHA256 == "" || ap.PayloadSHA256 != p.ExpectedPayloadSHA256 {
			return fmt.Errorf("%w: expectedPayloadSha256 does not match approval payload digest", ErrConflict)
		}

		var elicitationDecision *protocol.ElicitationDecision
		var decPayloadVal any
		optionID := p.OptionID
		if ap.Kind == protocol.ApprovalACPElicitation {
			if p.Elicitation != nil {
				if !p.Elicitation.Action.IsValid() {
					return fmt.Errorf("%w: invalid elicitation action %q", ErrInvalidInput, p.Elicitation.Action)
				}
				if optionID == "" {
					optionID = string(p.Elicitation.Action)
				} else if optionID != string(p.Elicitation.Action) {
					return fmt.Errorf("%w: optionId %q does not match elicitation action %q", ErrConflict, optionID, p.Elicitation.Action)
				}
				ed := protocol.ElicitationDecision{Action: p.Elicitation.Action}
				if ed.Action == protocol.ElicitationActionAccept && len(p.Elicitation.Content) > 0 {
					ed.Content = p.Elicitation.Content
				}
				elicitationDecision = &ed
			} else if act := protocol.ElicitationAction(optionID); act.IsValid() {
				elicitationDecision = &protocol.ElicitationDecision{Action: act}
			}
			if elicitationDecision != nil {
				rawED, mErr := json.Marshal(elicitationDecision)
				if mErr != nil {
					return mErr
				}
				decPayloadVal = string(rawED)
			}
		}

		var matchedOpt *protocol.ApprovalOption
		for i := range ap.Options {
			if ap.Options[i].ID == optionID {
				matchedOpt = &ap.Options[i]
				break
			}
		}
		if matchedOpt == nil {
			return fmt.Errorf("%w: optionId %q is not in approval options", ErrConflict, optionID)
		}

		nextState := protocol.ApprovalApprovedPendingDelivery
		if isRejectOption(*matchedOpt) {
			nextState = protocol.ApprovalRejectedPendingDelivery
		}

		var machineID string
		if err := tx.QueryRowContext(ctx, `SELECT machine_id FROM attempts WHERE attempt_id = ?`, ap.AttemptID).Scan(&machineID); err != nil {
			return err
		}

		decisionID := newID("dec")
		if _, err := tx.ExecContext(ctx, `
			UPDATE approvals
			SET state = ?, decision_id = ?, selected_option_id = ?, decided_by = ?, decision_note = ?, decision_payload_json = ?, decided_at = ?
			WHERE approval_id = ? AND state = 'pending'
		`, string(nextState), decisionID, matchedOpt.ID, string(p.DecidedBy), p.Note, decPayloadVal, now, ap.ApprovalID); err != nil {
			return err
		}

		// Atomically resolve the pending approval inbox card in the SAME transaction
		if _, err := tx.ExecContext(ctx, `
			UPDATE inbox_items
			SET state = 'resolved', resolved_at = ?, updated_at = ?
			WHERE inbox_id = ? AND state = 'open'
		`, now, now, "inb:apr:"+ap.ApprovalID); err != nil {
			return err
		}
		if p.DecidedBy == protocol.ApprovalDecidedByHuman {
			if _, err := tx.ExecContext(ctx, `
				UPDATE tasks SET auto_hop_count = 0 WHERE task_id = ?
			`, ap.TaskID); err != nil {
				return err
			}
			if err := upsertHumanParticipatedTaskTx(ctx, tx, ap.TaskID, now); err != nil {
				return err
			}
		}

		evPayload := map[string]any{
			"approvalId":       ap.ApprovalID,
			"decisionId":       decisionID,
			"selectedOptionId": matchedOpt.ID,
			"optionKind":       matchedOpt.Kind,
			"state":            nextState,
			"note":             p.Note,
		}
		if elicitationDecision != nil {
			evPayload["elicitation"] = elicitationDecision
		}
		ev, err := insertEventTx(ctx, tx, eventInsert{
			StreamID:   "task:" + ap.TaskID,
			ProjectID:  ap.ProjectID,
			TaskID:     ap.TaskID,
			AttemptID:  ap.AttemptID,
			ActorKind:  protocol.ActorHuman,
			ActorID:    p.ActorID,
			Kind:       protocol.EventApprovalDecided,
			Visibility: protocol.VisibilityInbox,
			Payload:    evPayload,
			CreatedAt:  now,
		})
		if err != nil {
			return err
		}
		if p.DecidedBy == protocol.ApprovalDecidedByHuman {
			if err := advanceHumanAckSeqTx(ctx, tx, ap.TaskID, ev.Seq); err != nil {
				return err
			}
		}

		ap.State = nextState
		ap.DecisionID = decisionID
		ap.SelectedOptionID = matchedOpt.ID
		decBy := p.DecidedBy
		ap.DecidedBy = &decBy
		ap.DecisionNote = p.Note
		ap.Elicitation = elicitationDecision
		ap.DecidedAt = &now

		res.Approval = ap
		res.MachineID = machineID
		res.Decision = protocol.ApprovalDecisionPayload{
			ApprovalID:    ap.ApprovalID,
			DecisionID:    decisionID,
			AttemptID:     ap.AttemptID,
			PayloadSHA256: ap.PayloadSHA256,
			OptionID:      matchedOpt.ID,
			DecidedBy:     p.DecidedBy,
			Elicitation:   elicitationDecision,
		}
		res.Events = append(res.Events, ev)
		return nil
	})
	if err != nil {
		return res, err
	}
	if res.Expired {
		return res, fmt.Errorf("%w: approval %s has expired", ErrConflict, res.Approval.ApprovalID)
	}
	return res, nil
}

func isRejectOption(opt protocol.ApprovalOption) bool {
	k := strings.ToLower(strings.TrimSpace(opt.Kind))
	id := strings.ToLower(strings.TrimSpace(opt.ID))
	return strings.HasPrefix(k, "reject") || strings.HasPrefix(k, "deny") || strings.HasPrefix(id, "reject") || strings.HasPrefix(id, "deny")
}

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
				}
				continue
			}

			if hasUncertain {
				reason := "批准期间 Runner 重启，工具可能已执行，请核对现场后再决定是否重跑"
				settledValue := 0
				if att.TriggerKind.IsInternalRollover() {
					settledValue = 1
				}
				if _, err := tx.ExecContext(ctx, `
					UPDATE attempts
					SET state = 'needs_verification', error_code = 'APPROVAL_CRASH_WINDOW', error_detail = ?, execution_disposition = 'possibly_executed', reconciled_at = ?, finished_at = ?, wave2_settled = ?
					WHERE attempt_id = ?
				`, reason, now, now, settledValue, aid); err != nil {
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
				if !att.TriggerKind.IsInternalRollover() {
					sum := "待核对现场: " + reason
					if err := touchHumanParticipatedEventTx(ctx, tx, att.TaskID, ev.Seq, sum); err != nil {
						return err
					}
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
				settledValue := 0
				if att.TriggerKind.IsInternalRollover() {
					settledValue = 1
				}
				if _, err := tx.ExecContext(ctx, `
					UPDATE attempts
					SET state = 'expired', error_code = ?, error_detail = ?, execution_disposition = ?, reconciled_at = ?, finished_at = ?, wave2_settled = ?
					WHERE attempt_id = ?
				`, errCode, reason, string(execDisp), now, now, settledValue, aid); err != nil {
					return err
				}
				if execDisp == protocol.ExecutionPossiblyExecuted && att.WBSessionID != "" {
					_, _ = tx.ExecContext(ctx, `UPDATE agent_sessions SET locked = 1, runtime_state = 'dead', provider_session_id = NULL WHERE wb_session_id = ?`, att.WBSessionID)
				}
				att.State = protocol.AttemptExpired
				att.ErrorCode = errCode
				att.ErrorDetail = reason
				att.ExecutionDisposition = execDisp
				if att.TriggerKind.IsInternalRollover() {
					if att.TriggerKind == protocol.TriggerRolloverSeal {
						if _, err := tx.ExecContext(ctx, `
							UPDATE tasks SET active_attempt_id = NULL
							WHERE task_id = ? AND active_attempt_id = ?
						`, att.TaskID, aid); err != nil {
							return err
						}
					} else {
						if _, err := tx.ExecContext(ctx, `
							UPDATE tasks SET state = 'in_review', active_attempt_id = NULL, waiting_reason = NULL, version = version + 1
							WHERE task_id = ? AND active_attempt_id = ?
						`, att.TaskID, aid); err != nil {
							return err
						}
					}
					if err := recordRolloverAttemptTerminalTx(ctx, tx, att, protocol.AttemptExpired, errCode, reason, now); err != nil {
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
						Visibility: protocol.VisibilityAudit,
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
					continue
				}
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

// A heartbeat can recover a scanned attempt on the original socket, without
// a hello to release permission requests whose approvals expired in the scan.
func expiredApprovalFramesTx(ctx context.Context, tx *sql.Tx, attemptID string) ([]protocol.ApprovalDecisionFrame, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT approval_id, COALESCE(NULLIF(decision_id, ''), 'exp_' || approval_id), payload_sha256
		FROM approvals WHERE attempt_id = ? AND state = 'expired'
	`, attemptID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var frames []protocol.ApprovalDecisionFrame
	for rows.Next() {
		frame := protocol.ApprovalDecisionFrame{
			Type: protocol.RunnerMsgApprovalDecide, AttemptID: attemptID,
			DecidedBy: protocol.ApprovalDecidedByPolicy, Expired: true,
		}
		if err := rows.Scan(&frame.ApprovalID, &frame.DecisionID, &frame.PayloadSHA256); err != nil {
			return nil, err
		}
		frames = append(frames, frame)
	}
	return frames, rows.Err()
}

func pendingDeliveryApprovalFramesTx(ctx context.Context, tx *sql.Tx, attemptID string) ([]protocol.ApprovalDecisionFrame, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT ap.approval_id,
		       CASE
		           WHEN ap.state = 'expired' THEN COALESCE(NULLIF(ap.decision_id, ''), 'exp_' || ap.approval_id)
		           ELSE COALESCE(ap.decision_id, '')
		       END,
		       ap.payload_sha256,
		       COALESCE(ap.selected_option_id, ''),
		       CASE
		           WHEN ap.state = 'expired' THEN 'policy'
		           ELSE COALESCE(NULLIF(ap.decided_by, ''), 'human')
		       END,
		       ap.state,
		       COALESCE(ap.decision_payload_json, '')
		FROM approvals ap
		JOIN attempts a ON a.attempt_id = ap.attempt_id
		WHERE ap.attempt_id = ?
		  AND a.cancel_requested = 0
		  AND a.state IN ('leased', 'preparing', 'waiting_resource', 'running', 'swarm_monitoring', 'waiting_approval')
		  AND ap.delivery_attempted = 0
		  AND ap.state IN ('approved_pending_delivery', 'rejected_pending_delivery')
		  AND COALESCE(ap.decision_id, '') != ''
		  AND COALESCE(ap.selected_option_id, '') != ''
	`, attemptID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var frames []protocol.ApprovalDecisionFrame
	for rows.Next() {
		var decidedBy, state, decPayload string
		frame := protocol.ApprovalDecisionFrame{
			Type:      protocol.RunnerMsgApprovalDecide,
			AttemptID: attemptID,
		}
		if err := rows.Scan(&frame.ApprovalID, &frame.DecisionID, &frame.PayloadSHA256, &frame.OptionID, &decidedBy, &state, &decPayload); err != nil {
			return nil, err
		}
		frame.DecidedBy = protocol.ApprovalDecidedBy(decidedBy)
		if strings.TrimSpace(decPayload) != "" {
			var ed protocol.ElicitationDecision
			if err := json.Unmarshal([]byte(decPayload), &ed); err == nil && ed.Action != "" {
				frame.Elicitation = &ed
			}
		}
		if state == string(protocol.ApprovalExpired) {
			frame.Expired = true
			frame.OptionID = ""
			frame.Elicitation = nil
		}
		frames = append(frames, frame)
	}
	return frames, rows.Err()
}

// createApprovalTx inserts a pending approval from Runner outbox and updates attempt/task/inbox atomically.
func createApprovalTx(ctx context.Context, tx *sql.Tx, att AttemptRecord, runnerInstanceID string, payload map[string]any, now int64, events *[]protocol.EventRecord) error {
	approvalID := stringField(payload, "approvalId")
	if approvalID == "" {
		approvalID = newID("apr")
	}

	// Idempotent check
	var existing string
	if err := tx.QueryRowContext(ctx, `SELECT approval_id FROM approvals WHERE approval_id = ?`, approvalID).Scan(&existing); err == nil {
		return nil
	} else if !errors.Is(err, sql.ErrNoRows) {
		return err
	}

	kind := protocol.ApprovalKind(stringField(payload, "kind"))
	if kind == "" {
		kind = protocol.ApprovalACPToolPermission
	}
	actionName := stringField(payload, "actionName")
	if actionName == "" {
		actionName = "tool_permission"
	}
	targetEnv := stringField(payload, "targetEnv")
	if targetEnv == "" {
		targetEnv = att.MachineID + ":worktree"
	}
	inputSHA := stringField(payload, "inputSha")
	if inputSHA == "" {
		inputSHA = att.BaseSHA
	}
	payloadSHA := stringField(payload, "payloadSha256")
	acpRPCID := stringField(payload, "acpRpcId")
	if ri := stringField(payload, "runnerInstanceId"); ri != "" {
		runnerInstanceID = ri
	}
	reqBy := protocol.ApprovalRequestedBy(stringField(payload, "requestedBy"))
	if reqBy == "" {
		reqBy = protocol.ApprovalRequestedByAgent
	}

	expiresAt := int64Field(payload, "expiresAt")
	if expiresAt <= 0 {
		expiresAt = now + int64((30 * time.Minute).Milliseconds())
	}

	rawToolPayload, ok := payload["payload"]
	if !ok || rawToolPayload == nil {
		rawToolPayload = map[string]any{}
	}
	toolPayloadBytes, err := json.Marshal(rawToolPayload)
	if err != nil {
		return err
	}

	rawOptions, ok := payload["options"]
	if !ok || rawOptions == nil {
		rawOptions = []protocol.ApprovalOption{}
	}
	optionsBytes, err := json.Marshal(rawOptions)
	if err != nil {
		return err
	}

	var rpcVal, runInstVal any
	if acpRPCID != "" {
		rpcVal = acpRPCID
	}
	if runnerInstanceID != "" {
		runInstVal = runnerInstanceID
	}

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO approvals (
			approval_id, project_id, task_id, attempt_id, kind, action_name, target_env,
			input_sha, payload_json, payload_sha256, acp_rpc_id, runner_instance_id,
			options_json, requested_by, state, expires_at, created_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'pending', ?, ?)
	`, approvalID, att.ProjectID, att.TaskID, att.AttemptID, string(kind), actionName, targetEnv,
		inputSHA, string(toolPayloadBytes), payloadSHA, rpcVal, runInstVal,
		string(optionsBytes), string(reqBy), expiresAt, now); err != nil {
		return fmt.Errorf("insert approval: %w", err)
	}

	// Preserve resume_state (running vs swarm_monitoring) on first pending approval
	resumeState := stringField(payload, "resumeState")
	if resumeState != string(protocol.ResumeStateRunning) && resumeState != string(protocol.ResumeStateSwarmMonitoring) {
		if att.State == protocol.AttemptSwarmMonitoring {
			resumeState = string(protocol.ResumeStateSwarmMonitoring)
		} else {
			resumeState = string(protocol.ResumeStateRunning)
		}
	}

	if _, err := tx.ExecContext(ctx, `
		UPDATE attempts
		SET state = 'waiting_approval',
		    resume_state = COALESCE(resume_state, ?),
		    runner_instance_id = COALESCE(NULLIF(runner_instance_id, ''), ?)
		WHERE attempt_id = ?
	`, resumeState, runnerInstanceID, att.AttemptID); err != nil {
		return err
	}

	waitingReason := "等待审批: " + actionName
	title := fmt.Sprintf("等待确认 · %s (%s)", actionName, targetEnv)
	summary := stringField(payload, "summary")
	if kind == protocol.ApprovalACPElicitation {
		waitingReason = "等待回答: " + actionName
		title = fmt.Sprintf("等待回答 · %s", actionName)
		if summary == "" {
			summary = actionName
		}
	} else if summary == "" {
		summary = fmt.Sprintf("Attempt %s 请求执行 %s", att.AttemptID, actionName)
	}

	if _, err := tx.ExecContext(ctx, `
		UPDATE tasks
		SET state = 'waiting_approval', waiting_reason = ?, version = version + 1, updated_at = ?
		WHERE task_id = ? AND active_attempt_id = ?
	`, waitingReason, now, att.TaskID, att.AttemptID); err != nil {
		return err
	}

	// Upsert priority-1 approval_pending inbox item in the SAME transaction
	inboxID := "inb:apr:" + approvalID
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO inbox_items (
			inbox_id, project_id, task_id, category, ref_id, title, summary,
			priority, state, created_at, updated_at
		) VALUES (?, ?, ?, 'approval_pending', ?, ?, ?, 1, 'open', ?, ?)
		ON CONFLICT(inbox_id) DO UPDATE SET
			title = excluded.title,
			summary = excluded.summary,
			state = 'open',
			updated_at = excluded.updated_at,
			resolved_at = NULL
	`, inboxID, att.ProjectID, att.TaskID, approvalID, title, summary, now, now); err != nil {
		return err
	}

	ev, err := insertEventTx(ctx, tx, eventInsert{
		StreamID:   "task:" + att.TaskID,
		ProjectID:  att.ProjectID,
		TaskID:     att.TaskID,
		AttemptID:  att.AttemptID,
		ActorKind:  protocol.ActorRunner,
		ActorID:    att.MachineID,
		Kind:       protocol.EventApprovalRequested,
		Visibility: protocol.VisibilityInbox,
		Payload: map[string]any{
			"approvalId":    approvalID,
			"kind":          string(kind),
			"actionName":    actionName,
			"targetEnv":     targetEnv,
			"payloadSha256": payloadSHA,
			"resumeState":   resumeState,
		},
		CreatedAt: now,
	})
	if err != nil {
		return err
	}
	*events = append(*events, ev)
	participatedSummary := formatApprovalHumanNotifySummary(kind, actionName, targetEnv)
	if err := touchHumanParticipatedEventTx(ctx, tx, att.TaskID, ev.Seq, participatedSummary); err != nil {
		return err
	}
	if nEv, nErr := advanceHumanNotifyTx(ctx, tx, att.TaskID, ev.Seq, "action_required", participatedSummary); nErr != nil {
		return nErr
	} else if nEv != nil {
		*events = append(*events, *nEv)
	}
	return nil
}

// consumeApprovalAckByDecisionTx records runner ACK for a decided approval while strictly
// verifying non-empty decisionId + machine + attempt + runnerInstanceId bindings (B8),
// preserving reject vs allow semantics, and restoring attempt.resume_state once all approvals settle.
func consumeApprovalAckByDecisionTx(
	ctx context.Context,
	tx *sql.Tx,
	machineID, runnerInstanceID, attemptID, approvalID, decisionID string,
	reportedOutcome protocol.ApprovalState,
	now int64,
	events *[]protocol.EventRecord,
) error {
	if strings.TrimSpace(approvalID) == "" || strings.TrimSpace(decisionID) == "" || strings.TrimSpace(attemptID) == "" {
		return nil
	}
	row := tx.QueryRowContext(ctx, approvalSelectSQL+` WHERE approval_id = ?`, approvalID)
	ap, err := scanApprovalView(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	// B8: Strict ownership and non-empty decisionId verification — never allow cross-attempt/cross-machine consumption.
	if ap.AttemptID != attemptID {
		return nil
	}
	if ap.DecisionID == "" || ap.DecisionID != decisionID {
		return nil
	}
	var attMachineID string
	var attRunnerInst sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT machine_id, runner_instance_id FROM attempts WHERE attempt_id = ?`, ap.AttemptID).Scan(&attMachineID, &attRunnerInst); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	}
	if machineID == "" || attMachineID != machineID {
		return nil
	}
	if ap.RunnerInstanceID != "" && (runnerInstanceID == "" || ap.RunnerInstanceID != runnerInstanceID) {
		return nil
	}
	if attRunnerInst.Valid && attRunnerInst.String != "" && (runnerInstanceID == "" || attRunnerInst.String != runnerInstanceID) {
		return nil
	}

	// Already in a terminal consumed state -> idempotent
	if ap.State == protocol.ApprovalConsumedAllowed || ap.State == protocol.ApprovalConsumedRejected {
		return nil
	}

	// Strictly derive final state from Hub's persisted decision state (NEVER flip rejection to allowed!)
	var finalState protocol.ApprovalState
	switch ap.State {
	case protocol.ApprovalApprovedPendingDelivery:
		if reportedOutcome == protocol.ApprovalExpired {
			finalState = protocol.ApprovalExpired
		} else {
			finalState = protocol.ApprovalConsumedAllowed
		}
	case protocol.ApprovalRejectedPendingDelivery:
		if reportedOutcome == protocol.ApprovalExpired {
			finalState = protocol.ApprovalExpired
		} else {
			finalState = protocol.ApprovalConsumedRejected
		}
	default:
		return nil
	}

	if _, err := tx.ExecContext(ctx, `
		UPDATE approvals SET state = ?, consumed_at = ?
		WHERE approval_id = ?
	`, string(finalState), now, ap.ApprovalID); err != nil {
		return err
	}
	if finalState == protocol.ApprovalExpired {
		if _, err := tx.ExecContext(ctx, `
			UPDATE inbox_items SET state = 'resolved', resolved_at = ?, updated_at = ?
			WHERE inbox_id = ? AND state = 'open'
		`, now, now, "inb:apr:"+ap.ApprovalID); err != nil {
			return err
		}
	}

	ev, err := insertEventTx(ctx, tx, eventInsert{
		StreamID:   "task:" + ap.TaskID,
		ProjectID:  ap.ProjectID,
		TaskID:     ap.TaskID,
		AttemptID:  ap.AttemptID,
		ActorKind:  protocol.ActorRunner,
		ActorID:    machineID,
		Kind:       protocol.EventApprovalConsumed,
		Visibility: protocol.VisibilityAudit,
		Payload: map[string]any{
			"approvalId": ap.ApprovalID,
			"decisionId": ap.DecisionID,
			"state":      finalState,
		},
		CreatedAt: now,
	})
	if err != nil {
		return err
	}
	*events = append(*events, ev)

	if _, err := restoreAttemptAfterApprovalSettledTx(ctx, tx, ap.TaskID, ap.AttemptID, now); err != nil {
		return err
	}
	if finalState == protocol.ApprovalExpired {
		if err := clearStaleActionRequiredNotifyTx(ctx, tx, ap.TaskID, now, events); err != nil {
			return err
		}
	}
	return nil
}

// cancelApprovalByRunnerTx expires an unsettled approval when the Runner reports that the
// underlying ACP permission/elicitation RPC was cancelled or timed out while the attempt stays
// alive. Enforces strict machine, attempt, and runnerInstanceId ownership binding.
func cancelApprovalByRunnerTx(
	ctx context.Context,
	tx *sql.Tx,
	att *AttemptRecord,
	runnerInstanceID, approvalID string,
	now int64,
	events *[]protocol.EventRecord,
) error {
	if att == nil || strings.TrimSpace(approvalID) == "" || strings.TrimSpace(att.AttemptID) == "" {
		return nil
	}
	row := tx.QueryRowContext(ctx, approvalSelectSQL+` WHERE approval_id = ?`, approvalID)
	ap, err := scanApprovalView(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if ap.AttemptID != att.AttemptID {
		return nil
	}
	var attMachineID string
	var attRunnerInst sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT machine_id, runner_instance_id FROM attempts WHERE attempt_id = ?`, ap.AttemptID).Scan(&attMachineID, &attRunnerInst); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	}
	if att.MachineID == "" || attMachineID != att.MachineID {
		return nil
	}
	if ap.RunnerInstanceID != "" && (runnerInstanceID == "" || ap.RunnerInstanceID != runnerInstanceID) {
		return nil
	}
	if attRunnerInst.Valid && attRunnerInst.String != "" && (runnerInstanceID == "" || attRunnerInst.String != runnerInstanceID) {
		return nil
	}
	switch ap.State {
	case protocol.ApprovalPending, protocol.ApprovalApprovedPendingDelivery, protocol.ApprovalRejectedPendingDelivery:
	default:
		return nil
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE approvals SET state = 'expired'
		WHERE approval_id = ? AND state IN ('pending', 'approved_pending_delivery', 'rejected_pending_delivery')
	`, ap.ApprovalID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE inbox_items SET state = 'resolved', resolved_at = ?, updated_at = ?
		WHERE inbox_id = ? AND state = 'open'
	`, now, now, "inb:apr:"+ap.ApprovalID); err != nil {
		return err
	}
	ev, err := insertEventTx(ctx, tx, eventInsert{
		StreamID:   "task:" + ap.TaskID,
		ProjectID:  ap.ProjectID,
		TaskID:     ap.TaskID,
		AttemptID:  ap.AttemptID,
		ActorKind:  protocol.ActorRunner,
		ActorID:    att.MachineID,
		Kind:       protocol.EventApprovalExpired,
		Visibility: protocol.VisibilityInbox,
		Payload: map[string]any{
			"approvalId":   ap.ApprovalID,
			"prevState":    ap.State,
			"newState":     protocol.ApprovalExpired,
			"rpcCancelled": true,
		},
		CreatedAt: now,
	})
	if err != nil {
		return err
	}
	*events = append(*events, ev)

	restored, err := restoreAttemptAfterApprovalSettledTx(ctx, tx, ap.TaskID, ap.AttemptID, now)
	if err != nil {
		return err
	}
	if restored != "" {
		att.State = restored
		stateEv, err := insertEventTx(ctx, tx, eventInsert{
			StreamID:   "task:" + ap.TaskID,
			ProjectID:  ap.ProjectID,
			TaskID:     ap.TaskID,
			AttemptID:  ap.AttemptID,
			ActorKind:  protocol.ActorRunner,
			ActorID:    att.MachineID,
			Kind:       protocol.EventAttemptStateChanged,
			Visibility: protocol.VisibilityTimeline,
			Payload: map[string]any{
				"state": restored,
			},
			CreatedAt: now,
		})
		if err != nil {
			return err
		}
		*events = append(*events, stateEv)
	}
	return clearStaleActionRequiredNotifyTx(ctx, tx, ap.TaskID, now, events)
}

func restoreAttemptAfterApprovalSettledTx(ctx context.Context, tx *sql.Tx, taskID, attemptID string, now int64) (protocol.AttemptState, error) {
	var remaining int
	if err := tx.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM approvals
		WHERE attempt_id = ? AND state IN ('pending', 'approved_pending_delivery', 'rejected_pending_delivery')
	`, attemptID).Scan(&remaining); err != nil {
		return "", err
	}
	if remaining != 0 {
		return "", nil
	}
	var curState string
	var resumeState sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT state, resume_state FROM attempts WHERE attempt_id = ?`, attemptID).Scan(&curState, &resumeState); err == nil {
		if curState == string(protocol.AttemptWaitingApproval) {
			target := protocol.AttemptRunning
			if resumeState.Valid && resumeState.String == string(protocol.ResumeStateSwarmMonitoring) {
				target = protocol.AttemptSwarmMonitoring
			}
			if _, err := tx.ExecContext(ctx, `
				UPDATE attempts SET state = ?, resume_state = NULL WHERE attempt_id = ?
			`, string(target), attemptID); err != nil {
				return "", err
			}
			if _, err := tx.ExecContext(ctx, `
				UPDATE tasks SET state = 'running', waiting_reason = NULL, version = version + 1, updated_at = ?
				WHERE task_id = ? AND active_attempt_id = ?
			`, now, taskID, attemptID); err != nil {
				return "", err
			}
			return target, nil
		}
	}
	return "", nil
}

func expirePendingApprovalsForAttemptTx(ctx context.Context, tx *sql.Tx, attemptID string, now int64, events *[]protocol.EventRecord) error {
	rows, err := tx.QueryContext(ctx, `
		SELECT approval_id, project_id, task_id, state FROM approvals
		WHERE attempt_id = ? AND state IN ('pending', 'approved_pending_delivery', 'rejected_pending_delivery')
	`, attemptID)
	if err != nil {
		return err
	}
	type pendingRow struct {
		id        string
		projectID string
		taskID    string
		prevState string
	}
	var list []pendingRow
	for rows.Next() {
		var r pendingRow
		if err := rows.Scan(&r.id, &r.projectID, &r.taskID, &r.prevState); err != nil {
			rows.Close()
			return err
		}
		list = append(list, r)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	seenTasks := map[string]bool{}
	for _, item := range list {
		if _, err := tx.ExecContext(ctx, `UPDATE approvals SET state = 'expired' WHERE approval_id = ?`, item.id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE inbox_items SET state = 'resolved', resolved_at = ?, updated_at = ? WHERE inbox_id = ? AND state = 'open'`, now, now, "inb:apr:"+item.id); err != nil {
			return err
		}
		seenTasks[item.taskID] = true
		if events != nil {
			ev, err := insertEventTx(ctx, tx, eventInsert{
				StreamID:   "task:" + item.taskID,
				ProjectID:  item.projectID,
				TaskID:     item.taskID,
				AttemptID:  attemptID,
				ActorKind:  protocol.ActorSystem,
				ActorID:    "approval-expiry",
				Kind:       protocol.EventApprovalExpired,
				Visibility: protocol.VisibilityInbox,
				Payload: map[string]any{
					"approvalId": item.id,
					"prevState":  item.prevState,
					"newState":   protocol.ApprovalExpired,
				},
				CreatedAt: now,
			})
			if err != nil {
				return err
			}
			*events = append(*events, ev)
		}
	}
	for tid := range seenTasks {
		if err := clearStaleActionRequiredNotifyTx(ctx, tx, tid, now, events); err != nil {
			return err
		}
	}
	return nil
}

// expireOrMarkUncertainApprovalsTx marks pending/rejected_pending_delivery (or never-sent
// approved_pending_delivery per B6) approvals as 'expired', and approved_pending_delivery approvals
// whose WS transmission was actually attempted as 'uncertain', resolving old inbox cards and
// returning true if ANY approval entered 'uncertain'.
func expireOrMarkUncertainApprovalsTx(ctx context.Context, tx *sql.Tx, attemptID string, now int64, events *[]protocol.EventRecord) (bool, error) {
	rows, err := tx.QueryContext(ctx, approvalSelectSQL+`
		WHERE attempt_id = ? AND state IN ('pending', 'approved_pending_delivery', 'rejected_pending_delivery')
	`, attemptID)
	if err != nil {
		return false, err
	}
	var list []protocol.ApprovalView
	for rows.Next() {
		ap, err := scanApprovalView(rows)
		if err != nil {
			rows.Close()
			return false, err
		}
		list = append(list, ap)
	}
	rows.Close()

	hasUncertain := false
	seenTasks := map[string]bool{}
	for _, ap := range list {
		nextState := protocol.ApprovalExpired
		// B6: Only enter uncertain + needs_verification when Hub actually started sending the approval decision to Runner.
		if ap.State == protocol.ApprovalApprovedPendingDelivery && ap.DeliveryAttempted {
			nextState = protocol.ApprovalUncertain
			hasUncertain = true
		}
		if _, err := tx.ExecContext(ctx, `UPDATE approvals SET state = ? WHERE approval_id = ?`, string(nextState), ap.ApprovalID); err != nil {
			return false, err
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE inbox_items SET state = 'resolved', resolved_at = ?, updated_at = ?
			WHERE inbox_id = ? AND state = 'open'
		`, now, now, "inb:apr:"+ap.ApprovalID); err != nil {
			return false, err
		}
		seenTasks[ap.TaskID] = true
		ev, err := insertEventTx(ctx, tx, eventInsert{
			StreamID:   "task:" + ap.TaskID,
			ProjectID:  ap.ProjectID,
			TaskID:     ap.TaskID,
			AttemptID:  ap.AttemptID,
			ActorKind:  protocol.ActorSystem,
			ActorID:    "approval-reconcile",
			Kind:       protocol.EventApprovalExpired,
			Visibility: protocol.VisibilityAudit,
			Payload: map[string]any{
				"approvalId": ap.ApprovalID,
				"prevState":  ap.State,
				"newState":   nextState,
			},
			CreatedAt: now,
		})
		if err != nil {
			return false, err
		}
		*events = append(*events, ev)
	}
	for tid := range seenTasks {
		if err := clearStaleActionRequiredNotifyTx(ctx, tx, tid, now, events); err != nil {
			return false, err
		}
	}
	return hasUncertain, nil
}

// ExpiredApprovalNotice tells Hub's maintenance loop which machine/handle to unblock after background expiry (B7).
type ExpiredApprovalNotice struct {
	MachineID string
	Decision  protocol.ApprovalDecisionPayload
}

// ScanExpiredApprovals transitions all pending approvals past expires_at AND any orphaned
// pending/pending_delivery approvals belonging to already-terminated or superseded attempts
// to 'expired' in a single write tx, resolves their inbox cards, restores waiting_approval
// attempts when no other pending approvals remain, and returns notices so Hub can immediately
// send Expired=true unblocks to connected runners holding live handles (B7).
func (s *Store) ScanExpiredApprovals(ctx context.Context, now int64) ([]ExpiredApprovalNotice, []protocol.EventRecord, error) {
	if now == 0 {
		now = time.Now().UnixMilli()
	}
	var notices []ExpiredApprovalNotice
	var events []protocol.EventRecord

	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, fmt.Sprintf(approvalSelectSQL+`
			WHERE (state = 'pending' AND expires_at > 0 AND expires_at <= ?)
			   OR (
			       state IN ('pending', 'approved_pending_delivery', 'rejected_pending_delivery')
			       AND (
			           NOT EXISTS (
			               SELECT 1 FROM attempts a
			               WHERE a.attempt_id = approvals.attempt_id
			                 AND a.state IN (%s)
			           )
			           OR NOT EXISTS (
			               SELECT 1 FROM tasks t
			               WHERE t.task_id = approvals.task_id
			                 AND t.active_attempt_id = approvals.attempt_id
			           )
			       )
			   )
			ORDER BY expires_at ASC
		`, protocol.SQLInClause(protocol.ActiveAttemptStates)), now)
		if err != nil {
			return err
		}
		var list []protocol.ApprovalView
		for rows.Next() {
			ap, err := scanApprovalView(rows)
			if err != nil {
				rows.Close()
				return err
			}
			list = append(list, ap)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()

		affectedTasks := map[string]bool{}
		for _, ap := range list {
			if _, err := tx.ExecContext(ctx, `
				UPDATE approvals SET state = 'expired'
				WHERE approval_id = ? AND state IN ('pending', 'approved_pending_delivery', 'rejected_pending_delivery')
			`, ap.ApprovalID); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `
				UPDATE inbox_items SET state = 'resolved', resolved_at = ?, updated_at = ?
				WHERE inbox_id = ? AND state = 'open'
			`, now, now, "inb:apr:"+ap.ApprovalID); err != nil {
				return err
			}
			affectedTasks[ap.TaskID] = true
			var machineID, attStateStr string
			_ = tx.QueryRowContext(ctx, `SELECT machine_id, state FROM attempts WHERE attempt_id = ?`, ap.AttemptID).Scan(&machineID, &attStateStr)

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
			events = append(events, ev)

			if _, err := restoreAttemptAfterApprovalSettledTx(ctx, tx, ap.TaskID, ap.AttemptID, now); err != nil {
				return err
			}
			if protocol.IsActiveAttemptState(protocol.AttemptState(attStateStr)) {
				notices = append(notices, ExpiredApprovalNotice{
					MachineID: machineID,
					Decision: protocol.ApprovalDecisionPayload{
						ApprovalID:    ap.ApprovalID,
						DecisionID:    "exp_" + ap.ApprovalID,
						AttemptID:     ap.AttemptID,
						PayloadSHA256: ap.PayloadSHA256,
						DecidedBy:     protocol.ApprovalDecidedByPolicy,
						Expired:       true,
					},
				})
			}
		}

		// Also self-heal any historical stale unread action_required notification rows
		// whose blocking approvals had already expired in an earlier pass.
		staleRows, sErr := tx.QueryContext(ctx, fmt.Sprintf(`
			SELECT h.task_id
			FROM human_participated_tasks h
			JOIN tasks t ON t.task_id = h.task_id
			WHERE h.active = 1
			  AND h.human_notify_kind = 'action_required'
			  AND h.human_notify_seq > h.human_ack_seq
			  AND t.project_id != ?
			  AND NOT EXISTS (
			      SELECT 1 FROM approvals ap
			      JOIN attempts a ON a.attempt_id = ap.attempt_id
			      WHERE ap.task_id = h.task_id
			        AND ap.attempt_id = t.active_attempt_id
			        AND a.state IN (%s)
			        AND ap.state = 'pending'
			  )
		`, protocol.SQLInClause(protocol.ActiveAttemptStates)), protocol.PAProjectID)
		if sErr != nil {
			return sErr
		}
		for staleRows.Next() {
			var tid string
			if err := staleRows.Scan(&tid); err != nil {
				staleRows.Close()
				return err
			}
			affectedTasks[tid] = true
		}
		if err := staleRows.Err(); err != nil {
			staleRows.Close()
			return err
		}
		staleRows.Close()

		for tid := range affectedTasks {
			if err := clearStaleActionRequiredNotifyTx(ctx, tx, tid, now, &events); err != nil {
				return err
			}
		}
		return nil
	})
	return notices, events, err
}

// upgradeApprovalsTableForElicitation widens legacy approvals CHECK(kind IN (...)) constraints
// to include 'acp_elicitation' and ensures decision_payload_json exists atomically.
func upgradeApprovalsTableForElicitation(ctx context.Context, db *sql.DB) (retErr error) {
	var createSQL sql.NullString
	if err := db.QueryRowContext(ctx, `SELECT sql FROM sqlite_master WHERE type = 'table' AND name = 'approvals'`).Scan(&createSQL); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	}
	if !createSQL.Valid {
		return nil
	}
	cols, err := tableColumnNames(ctx, db, "approvals")
	if err != nil {
		return err
	}
	colSet := make(map[string]bool, len(cols))
	for _, c := range cols {
		colSet[c] = true
	}
	hasElicitationKind := strings.Contains(createSQL.String, "'"+string(protocol.ApprovalACPElicitation)+"'")
	hasDecPayload := colSet["decision_payload_json"]
	if hasElicitationKind && hasDecPayload {
		return nil
	}
	if hasElicitationKind && !hasDecPayload {
		_, err := db.ExecContext(ctx, `ALTER TABLE approvals ADD COLUMN decision_payload_json TEXT`)
		return err
	}

	conn, err := db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("acquire dedicated sqlite conn for approvals upgrade: %w", err)
	}
	defer conn.Close()

	if _, err := conn.ExecContext(ctx, `PRAGMA foreign_keys = OFF; PRAGMA legacy_alter_table = ON;`); err != nil {
		return fmt.Errorf("set approvals migration pragmas: %w", err)
	}
	pragmasRestored := false
	defer func() {
		if !pragmasRestored {
			if rErr := restoreConnPragmasStrict(conn); rErr != nil && retErr == nil {
				retErr = rErr
			}
		}
	}()

	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	rebuiltDDL := fmt.Sprintf(`
CREATE TABLE approvals_elicitation_rebuild (
  approval_id           TEXT PRIMARY KEY,
  project_id            TEXT NOT NULL,
  task_id               TEXT NOT NULL,
  attempt_id            TEXT NOT NULL,
  kind                  TEXT NOT NULL CHECK (kind IN (%s)),
  action_name           TEXT NOT NULL,
  target_env            TEXT NOT NULL,
  input_sha             TEXT NOT NULL,
  payload_json          TEXT NOT NULL,
  payload_sha256        TEXT NOT NULL,
  acp_rpc_id            TEXT,
  runner_instance_id    TEXT,
  options_json          TEXT NOT NULL,
  requested_by          TEXT NOT NULL CHECK (requested_by IN (%s)),
  state                 TEXT NOT NULL CHECK (state IN (%s)),
  decision_id           TEXT UNIQUE,
  selected_option_id    TEXT,
  decided_by            TEXT CHECK (decided_by IN (%s)),
  decision_note         TEXT,
  decision_payload_json TEXT,
  delivery_attempted    INTEGER NOT NULL DEFAULT 0,
  expires_at            INTEGER NOT NULL,
  created_at            INTEGER NOT NULL,
  decided_at            INTEGER,
  consumed_at           INTEGER,
  FOREIGN KEY (attempt_id, task_id, project_id) REFERENCES attempts(attempt_id, task_id, project_id)
);`,
		protocol.SQLInClause(protocol.AllApprovalKinds),
		protocol.SQLInClause(protocol.AllApprovalRequestedBy),
		protocol.SQLInClause(protocol.AllApprovalStates),
		protocol.SQLInClause(protocol.AllApprovalDecidedBy),
	)
	if _, err := tx.ExecContext(ctx, `DROP TABLE IF EXISTS approvals_elicitation_rebuild`); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, rebuiltDDL); err != nil {
		return fmt.Errorf("create approvals_elicitation_rebuild: %w", err)
	}
	targetCols := []string{
		"approval_id", "project_id", "task_id", "attempt_id", "kind", "action_name", "target_env",
		"input_sha", "payload_json", "payload_sha256", "acp_rpc_id", "runner_instance_id",
		"options_json", "requested_by", "state", "decision_id", "selected_option_id",
		"decided_by", "decision_note", "decision_payload_json", "delivery_attempted",
		"expires_at", "created_at", "decided_at", "consumed_at",
	}
	copyCols := make([]string, 0, len(targetCols))
	for _, c := range targetCols {
		if colSet[c] {
			copyCols = append(copyCols, c)
		}
	}
	colList := strings.Join(copyCols, ", ")
	if _, err := tx.ExecContext(ctx, fmt.Sprintf(`INSERT INTO approvals_elicitation_rebuild (%s) SELECT %s FROM approvals`, colList, colList)); err != nil {
		return fmt.Errorf("copy approvals rows: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DROP TABLE approvals`); err != nil {
		return fmt.Errorf("drop legacy approvals table: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `ALTER TABLE approvals_elicitation_rebuild RENAME TO approvals`); err != nil {
		return fmt.Errorf("rename approvals_elicitation_rebuild: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
CREATE INDEX IF NOT EXISTS idx_approvals_pending ON approvals(state, created_at DESC)
  WHERE state IN ('pending', 'approved_pending_delivery', 'rejected_pending_delivery');
CREATE INDEX IF NOT EXISTS idx_approvals_attempt ON approvals(attempt_id, state);
	`); err != nil {
		return fmt.Errorf("recreate approvals indexes: %w", err)
	}
	if err := verifyForeignKeyIntegrityTx(ctx, tx); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit approvals upgrade: %w", err)
	}
	if err := restoreConnPragmasStrict(conn); err != nil {
		return err
	}
	pragmasRestored = true
	return nil
}

func tableColumnNames(ctx context.Context, db *sql.DB, table string) ([]string, error) {
	rows, err := db.QueryContext(ctx, fmt.Sprintf(`PRAGMA table_info(%s)`, table))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var cols []string
	for rows.Next() {
		var cid, notNull, pk int
		var name, ctype string
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &ctype, &notNull, &dflt, &pk); err != nil {
			return nil, err
		}
		cols = append(cols, name)
	}
	return cols, rows.Err()
}
