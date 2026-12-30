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

// UnsettledAttempt represents a terminal non-rollover attempt whose asynchronous Wave 2
// orchestration has not yet been durably settled (wave2_settled = 0).
type UnsettledAttempt struct {
	AttemptID        string
	TaskID           string
	ProjectID        string
	State            protocol.AttemptState
	ErrorDetail      string
	CancelReasonKind string
}

// ListUnsettledAttempts returns terminal non-rollover attempts with wave2_settled = 0
// so startup/maintenance recovery can idempotently replay ReviewGate/pipeline/delegation/WakeGate orchestration.
func (s *Store) ListUnsettledAttempts(ctx context.Context) ([]UnsettledAttempt, error) {
	out := []UnsettledAttempt{}
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, fmt.Sprintf(`
			SELECT a.attempt_id, a.task_id, a.project_id, a.state, COALESCE(a.error_detail, ''), COALESCE(a.cancel_reason_kind, '')
			FROM attempts a
			WHERE a.wave2_settled = 0
			  AND a.state IN ('succeeded', 'failed', 'expired', 'cancelled', 'needs_verification')
			  AND a.trigger_kind NOT IN ('rollover_seal', 'rollover_renew')
			  AND NOT %s
			ORDER BY COALESCE(a.finished_at, a.started_at) ASC, a.attempt_no ASC
			LIMIT 128
		`, recoverableExpiredAttemptSQL("a")))
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var u UnsettledAttempt
			var st string
			if err := rows.Scan(&u.AttemptID, &u.TaskID, &u.ProjectID, &st, &u.ErrorDetail, &u.CancelReasonKind); err != nil {
				return err
			}
			u.State = protocol.AttemptState(st)
			out = append(out, u)
		}
		return rows.Err()
	})
	return out, err
}

// MarkAttemptOrchestrationSettled atomically marks a terminal attempt's Wave 2 orchestration as settled.
func (s *Store) MarkAttemptOrchestrationSettled(ctx context.Context, attemptID string) error {
	attemptID = strings.TrimSpace(attemptID)
	if attemptID == "" {
		return nil
	}
	return s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			UPDATE attempts SET wave2_settled = 1
			WHERE attempt_id = ? AND wave2_settled = 0
		`, attemptID)
		return err
	})
}

// WakeupEdgeRecord represents one directed wakeup/collaboration edge in wakeup_edges.
type WakeupEdgeRecord struct {
	EdgeID          string `json:"edge_id"`
	FromTaskID      string `json:"from_task_id"`
	ToTaskID        string `json:"to_task_id"`
	Kind            string `json:"kind"`
	Policy          string `json:"policy"`
	ForwardDelivery bool   `json:"forward_delivery"`
	PayloadJSON     string `json:"payload_json,omitempty"`
	State           string `json:"state"`
	BusDelivered    bool   `json:"bus_delivered"`
	CreatedAt       int64  `json:"created_at"`
	FiredAt         *int64 `json:"fired_at,omitempty"`
}

// IsAttemptCancelledForContinuation reports whether attemptID on taskID ended in cancellation
// as part of a Steer or queue continuation (rather than a terminal user/system cancellation).
func (s *Store) IsAttemptCancelledForContinuation(ctx context.Context, taskID, attemptID string) (bool, error) {
	taskID = strings.TrimSpace(taskID)
	attemptID = strings.TrimSpace(attemptID)
	if taskID == "" || attemptID == "" {
		return false, nil
	}
	var isCont bool
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		var attNo int
		var cancelKind sql.NullString
		if err := tx.QueryRowContext(ctx, `
			SELECT attempt_no, cancel_reason_kind FROM attempts WHERE attempt_id = ? AND task_id = ?
		`, attemptID, taskID).Scan(&attNo, &cancelKind); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return err
		}
		if cancelKind.Valid && isNonTaskCancelReason(strings.TrimSpace(cancelKind.String)) {
			isCont = true
			return nil
		}
		var activeAtt, pendingSteer sql.NullString
		var pendingDrain int
		if err := tx.QueryRowContext(ctx, `
			SELECT active_attempt_id, pending_steer_input_id, pending_queue_drain
			FROM tasks WHERE task_id = ?
		`, taskID).Scan(&activeAtt, &pendingSteer, &pendingDrain); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return err
		}
		if (activeAtt.Valid && activeAtt.String != "" && activeAtt.String != attemptID) ||
			(pendingSteer.Valid && strings.TrimSpace(pendingSteer.String) != "") ||
			pendingDrain != 0 {
			isCont = true
			return nil
		}
		var newerCount int
		if err := tx.QueryRowContext(ctx, `
			SELECT COUNT(*) FROM attempts
			WHERE task_id = ? AND attempt_no > ?
			  AND trigger_kind NOT IN ('rollover_seal', 'rollover_renew')
		`, taskID, attNo).Scan(&newerCount); err != nil {
			return err
		}
		if newerCount > 0 {
			isCont = true
		}
		return nil
	})
	return isCont, err
}

// EnsureActiveWakeupEdge idempotently ensures an active wakeup_edges row exists for (from, to, kind).
func (s *Store) EnsureActiveWakeupEdge(
	ctx context.Context,
	fromTaskID, toTaskID, kind, policy string,
	forwardDelivery bool,
	payloadJSON string,
) (WakeupEdgeRecord, error) {
	var out WakeupEdgeRecord
	fromTaskID = strings.TrimSpace(fromTaskID)
	toTaskID = strings.TrimSpace(toTaskID)
	kind = strings.TrimSpace(kind)
	policy = strings.TrimSpace(policy)
	if fromTaskID == "" || toTaskID == "" || kind == "" || policy == "" {
		return out, fmt.Errorf("%w: fromTaskId, toTaskId, kind, and policy are required", ErrInvalidInput)
	}
	if strings.TrimSpace(payloadJSON) == "" {
		payloadJSON = "{}"
	}
	fwdInt := 0
	if forwardDelivery {
		fwdInt = 1
	}
	now := time.Now().UnixMilli()

	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		var fwd, busDeliv int
		var firedAt sql.NullInt64
		qErr := tx.QueryRowContext(ctx, `
			SELECT edge_id, from_task_id, to_task_id, kind, policy, forward_delivery, payload_json, state, bus_delivered, created_at, fired_at
			FROM wakeup_edges
			WHERE from_task_id = ? AND to_task_id = ? AND kind = ? AND state = 'active'
			ORDER BY created_at ASC LIMIT 1
		`, fromTaskID, toTaskID, kind).Scan(
			&out.EdgeID, &out.FromTaskID, &out.ToTaskID, &out.Kind, &out.Policy,
			&fwd, &out.PayloadJSON, &out.State, &busDeliv, &out.CreatedAt, &firedAt,
		)
		if qErr == nil {
			out.ForwardDelivery = fwd != 0
			out.BusDelivered = busDeliv != 0
			if firedAt.Valid {
				v := firedAt.Int64
				out.FiredAt = &v
			}
			return nil
		}
		if !errors.Is(qErr, sql.ErrNoRows) {
			return qErr
		}

		edgeID := newID("edg")
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO wakeup_edges (
				edge_id, from_task_id, to_task_id, kind, policy, forward_delivery, payload_json, state, created_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, 'active', ?)
		`, edgeID, fromTaskID, toTaskID, kind, policy, fwdInt, payloadJSON, now); err != nil {
			return err
		}
		out = WakeupEdgeRecord{
			EdgeID:          edgeID,
			FromTaskID:      fromTaskID,
			ToTaskID:        toTaskID,
			Kind:            kind,
			Policy:          policy,
			ForwardDelivery: forwardDelivery,
			PayloadJSON:     payloadJSON,
			State:           "active",
			CreatedAt:       now,
		}
		return nil
	})
	return out, err
}

// HasActiveWakeupPath reports whether callerTaskID has an active directed edge to targetTaskID
// (or an active bidirectional edge from targetTaskID to callerTaskID).
func (s *Store) HasActiveWakeupPath(ctx context.Context, callerTaskID, targetTaskID string) (bool, error) {
	callerTaskID = strings.TrimSpace(callerTaskID)
	targetTaskID = strings.TrimSpace(targetTaskID)
	if callerTaskID == "" || targetTaskID == "" {
		return false, nil
	}
	var count int
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `
			SELECT COUNT(*) FROM wakeup_edges
			WHERE state = 'active'
			  AND (
			    (from_task_id = ? AND to_task_id = ?)
			    OR (from_task_id = ? AND to_task_id = ? AND policy = 'bidirectional')
			  )
		`, callerTaskID, targetTaskID, targetTaskID, callerTaskID).Scan(&count)
	})
	return count > 0, err
}

// TaskHasLockedParentBypassGate reports whether taskID currently participates as Worker,
// Reviewer, or Arbiter in an unfinished review_gate ('active', 'in_review', 'revising', 'arbitrating')
// or holds an active outgoing pipeline edge to a downstream child.
// While true, normal-priority messages from taskID to @parent are downgraded to no_wake=true.
func (s *Store) TaskHasLockedParentBypassGate(ctx context.Context, taskID string) (bool, error) {
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return false, nil
	}
	var locked bool
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		var gateCount, pipeCount int
		if err := tx.QueryRowContext(ctx, `
			SELECT COUNT(*) FROM task_review_gates
			WHERE (worker_task_id = ? OR reviewer_task_id = ? OR arbiter_task_id = ?)
			  AND state IN ('active', 'in_review', 'revising', 'arbitrating')
		`, taskID, taskID, taskID).Scan(&gateCount); err != nil {
			return err
		}
		if gateCount > 0 {
			locked = true
			return nil
		}
		if err := tx.QueryRowContext(ctx, `
			SELECT COUNT(*) FROM wakeup_edges
			WHERE from_task_id = ? AND kind = 'pipeline' AND state = 'active'
		`, taskID).Scan(&pipeCount); err != nil {
			return err
		}
		locked = pipeCount > 0
		return nil
	})
	return locked, err
}

// hasActiveSubtreeOrPendingWakeupTx reports whether rootTaskID or any unarchived descendant
// still has in-flight work, queued follow-up input, recoverable lease expiry, a locked review gate,
// or a pending child-to-parent notification that will wake an ancestor.
func hasActiveSubtreeOrPendingWakeupTx(ctx context.Context, tx *sql.Tx, rootTaskID string) (bool, error) {
	var busy int
	query := fmt.Sprintf(`
		WITH RECURSIVE subtree(task_id) AS (
			SELECT task_id FROM tasks WHERE task_id = ? AND archived_at IS NULL
			UNION ALL
			SELECT t.task_id FROM tasks t
			JOIN subtree s ON t.parent_task_id = s.task_id
			WHERE t.archived_at IS NULL
		)
		SELECT EXISTS (
			SELECT 1
			FROM subtree s
			JOIN tasks t ON t.task_id = s.task_id
			WHERE t.state IN ('queued', 'waiting_resource', 'running', 'waiting_approval')
			   OR (t.active_attempt_id IS NOT NULL AND t.active_attempt_id != '')
			   OR (t.pending_steer_input_id IS NOT NULL AND t.pending_steer_input_id != '')
			   OR (t.pending_queue_drain != 0 AND EXISTS (
				SELECT 1 FROM task_pending_inputs pi
				WHERE pi.task_id = t.task_id AND pi.state = 'queued'
			   ))
			   OR EXISTS (
				SELECT 1 FROM attempts a
				WHERE a.task_id = t.task_id
				  AND (
					a.state IN ('leased', 'preparing', 'waiting_resource', 'running', 'swarm_monitoring', 'waiting_approval')
					OR %s
				  )
			   )
			   OR EXISTS (
				SELECT 1 FROM task_review_gates g
				WHERE g.worker_task_id = t.task_id
				  AND g.state IN ('active', 'in_review', 'revising', 'arbitrating')
			   )
			   OR EXISTS (
				SELECT 1 FROM child_parent_notifications c
				WHERE c.parent_task_id = t.task_id
				  AND c.status = 'pending'
			   )
		)
	`, recoverableExpiredAttemptSQL("a"))
	err := tx.QueryRowContext(ctx, query, rootTaskID).Scan(&busy)
	return busy != 0, err
}

func fireActiveDelegationEdgesTx(ctx context.Context, tx *sql.Tx, taskID, attemptID string, terminalState protocol.AttemptState, now int64) ([]WakeupEdgeRecord, error) {
	payloadBytes, _ := json.Marshal(map[string]string{
		"attemptId":     strings.TrimSpace(attemptID),
		"terminalState": string(terminalState),
	})
	payloadJSON := string(payloadBytes)

	rows, err := tx.QueryContext(ctx, `
		SELECT edge_id, from_task_id, to_task_id, kind, policy, forward_delivery, payload_json, state, bus_delivered, created_at
		FROM wakeup_edges
		WHERE from_task_id = ? AND kind = 'delegation' AND state = 'active'
		ORDER BY created_at ASC
	`, taskID)
	if err != nil {
		return nil, err
	}
	var fired []WakeupEdgeRecord
	for rows.Next() {
		var e WakeupEdgeRecord
		var fwd, busDeliv int
		if err := rows.Scan(&e.EdgeID, &e.FromTaskID, &e.ToTaskID, &e.Kind, &e.Policy, &fwd, &e.PayloadJSON, &e.State, &busDeliv, &e.CreatedAt); err != nil {
			rows.Close()
			return nil, err
		}
		e.ForwardDelivery = fwd != 0
		e.BusDelivered = busDeliv != 0
		fired = append(fired, e)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()

	for i := range fired {
		if _, err := tx.ExecContext(ctx, `
			UPDATE wakeup_edges SET state = 'fired', fired_at = ?, bus_delivered = 0, payload_json = ?
			WHERE edge_id = ? AND state = 'active'
		`, now, payloadJSON, fired[i].EdgeID); err != nil {
			return nil, err
		}
		fired[i].State = "fired"
		fired[i].BusDelivered = false
		fired[i].PayloadJSON = payloadJSON
		v := now
		fired[i].FiredAt = &v
	}
	return fired, nil
}

// FireActiveDelegationEdgesForTask atomically transitions active kind='delegation' wakeup_edges
// originating at taskID to state='fired' with bus_delivered=0 and persists the terminal attempt
// context in payload_json so bus delivery is crash-recoverable via StartMaintenance.
// Firing is deferred while taskID's unarchived subtree still has active descendants, queued inputs,
// recoverable lease expiries, locked review gates, or pending child-to-parent notifications.
func (s *Store) FireActiveDelegationEdgesForTask(ctx context.Context, taskID, attemptID string, terminalState protocol.AttemptState) ([]WakeupEdgeRecord, error) {
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return nil, nil
	}
	now := time.Now().UnixMilli()
	var fired []WakeupEdgeRecord
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		busy, err := hasActiveSubtreeOrPendingWakeupTx(ctx, tx, taskID)
		if err != nil {
			return err
		}
		if busy {
			return nil
		}
		fired, err = fireActiveDelegationEdgesTx(ctx, tx, taskID, attemptID, terminalState, now)
		return err
	})
	return fired, err
}

// ListActiveDelegationAncestors returns unarchived ancestor task IDs of childTaskID that still
// hold active kind='delegation' outgoing edges.
func (s *Store) ListActiveDelegationAncestors(ctx context.Context, childTaskID string) ([]string, error) {
	childTaskID = strings.TrimSpace(childTaskID)
	if childTaskID == "" {
		return nil, nil
	}
	var out []string
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			WITH RECURSIVE ancestors(task_id) AS (
				SELECT parent_task_id FROM tasks
				WHERE task_id = ? AND parent_task_id IS NOT NULL AND parent_task_id != ''
				UNION ALL
				SELECT t.parent_task_id FROM tasks t
				JOIN ancestors a ON t.task_id = a.task_id
				WHERE t.parent_task_id IS NOT NULL AND t.parent_task_id != ''
			)
			SELECT DISTINCT a.task_id
			FROM ancestors a
			JOIN tasks t ON t.task_id = a.task_id
			WHERE t.archived_at IS NULL
			  AND EXISTS (
				SELECT 1 FROM wakeup_edges e
				WHERE e.from_task_id = a.task_id AND e.kind = 'delegation' AND e.state = 'active'
			  )
		`, childTaskID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var aid string
			if err := rows.Scan(&aid); err != nil {
				return err
			}
			out = append(out, aid)
		}
		return rows.Err()
	})
	return out, err
}

// ListActiveDelegationSourceTaskIDs returns distinct unarchived task IDs that still have active
// kind='delegation' outgoing edges, used by orchestration recovery to settle quiet subtrees.
func (s *Store) ListActiveDelegationSourceTaskIDs(ctx context.Context) ([]string, error) {
	var out []string
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			SELECT DISTINCT e.from_task_id
			FROM wakeup_edges e
			JOIN tasks t ON t.task_id = e.from_task_id
			WHERE e.kind = 'delegation' AND e.state = 'active'
			  AND t.archived_at IS NULL
			ORDER BY e.from_task_id ASC
		`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var tid string
			if err := rows.Scan(&tid); err != nil {
				return err
			}
			out = append(out, tid)
		}
		return rows.Err()
	})
	return out, err
}

// FireActiveDelegationEdgesIfQuiet fires active kind='delegation' edges on taskID using its
// latest terminal non-rollover attempt once taskID and its entire unarchived subtree are quiet.
func (s *Store) FireActiveDelegationEdgesIfQuiet(ctx context.Context, taskID string) ([]WakeupEdgeRecord, error) {
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return nil, nil
	}
	now := time.Now().UnixMilli()
	var fired []WakeupEdgeRecord
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		var archivedAt sql.NullInt64
		if err := tx.QueryRowContext(ctx, `SELECT archived_at FROM tasks WHERE task_id = ?`, taskID).Scan(&archivedAt); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return err
		}
		if archivedAt.Valid {
			return nil
		}
		var lastAttID, lastAttState string
		qErr := tx.QueryRowContext(ctx, `
			SELECT attempt_id, state FROM attempts
			WHERE task_id = ? AND trigger_kind NOT IN ('rollover_seal', 'rollover_renew')
			  AND COALESCE(cancel_reason_kind, '') != 'prewarm_release'
			ORDER BY attempt_no DESC LIMIT 1
		`, taskID).Scan(&lastAttID, &lastAttState)
		if errors.Is(qErr, sql.ErrNoRows) {
			return nil
		}
		if qErr != nil {
			return qErr
		}
		termState := protocol.AttemptState(lastAttState)
		if protocol.IsActiveAttemptState(termState) {
			return nil
		}
		busy, err := hasActiveSubtreeOrPendingWakeupTx(ctx, tx, taskID)
		if err != nil {
			return err
		}
		if busy {
			return nil
		}
		fired, err = fireActiveDelegationEdgesTx(ctx, tx, taskID, lastAttID, termState, now)
		return err
	})
	return fired, err
}

// ListUndeliveredFiredDelegationEdges returns fired delegation edges whose bus delivery has not yet been acknowledged.
func (s *Store) ListUndeliveredFiredDelegationEdges(ctx context.Context) ([]WakeupEdgeRecord, error) {
	out := []WakeupEdgeRecord{}
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			SELECT edge_id, from_task_id, to_task_id, kind, policy, forward_delivery, payload_json, state, bus_delivered, created_at, fired_at
			FROM wakeup_edges
			WHERE kind = 'delegation' AND state = 'fired' AND bus_delivered = 0
			ORDER BY fired_at ASC, created_at ASC
		`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var e WakeupEdgeRecord
			var fwd, busDeliv int
			var firedAt sql.NullInt64
			if err := rows.Scan(&e.EdgeID, &e.FromTaskID, &e.ToTaskID, &e.Kind, &e.Policy, &fwd, &e.PayloadJSON, &e.State, &busDeliv, &e.CreatedAt, &firedAt); err != nil {
				return err
			}
			e.ForwardDelivery = fwd != 0
			e.BusDelivered = busDeliv != 0
			if firedAt.Valid {
				v := firedAt.Int64
				e.FiredAt = &v
			}
			out = append(out, e)
		}
		return rows.Err()
	})
	return out, err
}

// MarkWakeupEdgeBusDelivered marks a fired wakeup_edge as delivered (or permanently settled) to busd.
func (s *Store) MarkWakeupEdgeBusDelivered(ctx context.Context, edgeID string) error {
	edgeID = strings.TrimSpace(edgeID)
	if edgeID == "" {
		return nil
	}
	return s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			UPDATE wakeup_edges SET bus_delivered = 1
			WHERE edge_id = ? AND state = 'fired'
		`, edgeID)
		return err
	})
}

// GetTaskDesiredConfigMap reads the saved desired_config_json for taskID.
func (s *Store) GetTaskDesiredConfigMap(ctx context.Context, taskID string) (map[string]string, error) {
	out := map[string]string{}
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		var raw string
		if err := tx.QueryRowContext(ctx, `SELECT desired_config_json FROM tasks WHERE task_id = ?`, taskID).Scan(&raw); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("%w: task %s", ErrNotFound, taskID)
			}
			return err
		}
		if strings.TrimSpace(raw) != "" {
			_ = json.Unmarshal([]byte(raw), &out)
		}
		return nil
	})
	return out, err
}

// BarrierGroupEvaluation summarizes settlement state for a (parent_task_id, barrier_group) fan-in cohort.
type BarrierGroupEvaluation struct {
	ParentTaskID       string
	BarrierGroup       string
	TotalCount         int
	InFlightCount      int
	InFlightTaskIDs    []string
	ShortCircuit       bool
	Ready              bool
	ReadyNotifications []PendingChildParentNotification
}

// EvaluateChildBarrierGroup inspects all unarchived notify_parent=1 children in (parentTaskID, barrierGroup)
// and determines whether the fan-in barrier is ready to release (all settled OR any failed/needs_verification/escalated).
func (s *Store) EvaluateChildBarrierGroup(ctx context.Context, parentTaskID, barrierGroup string) (BarrierGroupEvaluation, error) {
	eval := BarrierGroupEvaluation{
		ParentTaskID: parentTaskID,
		BarrierGroup: barrierGroup,
	}
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			SELECT t.task_id, t.state, COALESCE(t.active_attempt_id, ''),
			       COALESCE((
			           SELECT a.attempt_id FROM attempts a
			           WHERE a.task_id = t.task_id
			             AND a.trigger_kind NOT IN ('rollover_seal', 'rollover_renew')
			             AND COALESCE(a.cancel_reason_kind, '') != 'prewarm_release'
			           ORDER BY a.attempt_no DESC LIMIT 1
			       ), '') AS last_att_id,
			       COALESCE((
			           SELECT a.state FROM attempts a
			           WHERE a.task_id = t.task_id
			             AND a.trigger_kind NOT IN ('rollover_seal', 'rollover_renew')
			             AND COALESCE(a.cancel_reason_kind, '') != 'prewarm_release'
			           ORDER BY a.attempt_no DESC LIMIT 1
			       ), '') AS last_att_state,
			       COALESCE((
			           SELECT g.state FROM task_review_gates g
			           WHERE g.worker_task_id = t.task_id
			       ), '') AS review_gate_state,
			       (SELECT COUNT(*) FROM wakeup_edges e
			        WHERE e.from_task_id = t.task_id AND e.kind = 'pipeline' AND e.state = 'active') AS active_pipe_out
			FROM tasks t
			WHERE t.parent_task_id = ?
			  AND t.barrier_group = ?
			  AND t.archived_at IS NULL
			  AND t.notify_parent_on_finish = 1
			ORDER BY t.created_at ASC
		`, parentTaskID, barrierGroup)
		if err != nil {
			return err
		}
		lockedTasks := map[string]bool{}
		type barrierMember struct {
			taskID, taskState, activeAttID, lastAttID, lastAttState, gateState string
			activePipeOut                                                      int
		}
		var members []barrierMember
		for rows.Next() {
			var m barrierMember
			if err := rows.Scan(&m.taskID, &m.taskState, &m.activeAttID, &m.lastAttID, &m.lastAttState, &m.gateState, &m.activePipeOut); err != nil {
				rows.Close()
				return err
			}
			members = append(members, m)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()

		for _, m := range members {
			taskID := m.taskID
			taskState := m.taskState
			activeAttID := m.activeAttID
			lastAttState := m.lastAttState
			gateState := m.gateState
			activePipeOut := m.activePipeOut
			eval.TotalCount++

			recoverableExpiry := false
			if lastAttState == string(protocol.AttemptExpired) && m.lastAttID != "" {
				var rErr error
				recoverableExpiry, rErr = isAttemptRecoverableExpiryTx(ctx, tx, m.lastAttID)
				if rErr != nil {
					return rErr
				}
			}

			isFailedOrEscalated := !recoverableExpiry && (taskState == string(protocol.TaskStateFailed) ||
				lastAttState == string(protocol.AttemptFailed) ||
				lastAttState == string(protocol.AttemptNeedsVerification) ||
				lastAttState == string(protocol.AttemptExpired) ||
				gateState == "escalated")
			if isFailedOrEscalated {
				eval.ShortCircuit = true
			}

			gateLocked := gateState == "active" || gateState == "in_review" || gateState == "revising" || gateState == "arbitrating"
			pipeLocked := activePipeOut > 0
			if gateLocked || pipeLocked || recoverableExpiry {
				lockedTasks[taskID] = true
			}

			inFlight := activeAttID != "" ||
				recoverableExpiry ||
				taskState == string(protocol.TaskStateQueued) ||
				taskState == string(protocol.TaskStateWaitingResource) ||
				taskState == string(protocol.TaskStateRunning) ||
				taskState == string(protocol.TaskStateWaitingApproval) ||
				gateLocked ||
				pipeLocked
			if inFlight {
				eval.InFlightCount++
				eval.InFlightTaskIDs = append(eval.InFlightTaskIDs, taskID)
			}
		}

		eval.Ready = eval.ShortCircuit || eval.InFlightCount == 0
		if !eval.Ready {
			return nil
		}

		// Collect all unbatched pending notifications belonging to this barrier group whose child task
		// is not currently held by a locked review_gate or active outgoing pipeline edge.
		nRows, err := tx.QueryContext(ctx, `
			SELECT c.notif_seq, c.child_attempt_id, c.child_task_id, c.parent_task_id,
			       c.child_state, c.status, c.retry_count, c.next_retry_at,
			       COALESCE(c.last_error, ''), COALESCE(c.receipt_batch_key, ''), c.created_at
			FROM child_parent_notifications c
			JOIN tasks t ON t.task_id = c.child_task_id
			WHERE c.parent_task_id = ?
			  AND c.status = 'pending'
			  AND COALESCE(c.receipt_batch_key, '') = ''
			  AND t.barrier_group = ?
			  AND t.archived_at IS NULL
			ORDER BY c.notif_seq ASC
		`, parentTaskID, barrierGroup)
		if err != nil {
			return err
		}
		defer nRows.Close()
		for nRows.Next() {
			var n PendingChildParentNotification
			var stStr string
			if err := nRows.Scan(
				&n.NotifSeq, &n.ChildAttemptID, &n.ChildTaskID, &n.ParentTaskID,
				&stStr, &n.Status, &n.RetryCount, &n.NextRetryAt,
				&n.LastError, &n.ReceiptBatchKey, &n.CreatedAt,
			); err != nil {
				return err
			}
			n.ChildState = protocol.AttemptState(stStr)
			if lockedTasks[n.ChildTaskID] {
				continue
			}
			eval.ReadyNotifications = append(eval.ReadyNotifications, n)
		}
		return nRows.Err()
	})
	return eval, err
}

func idleCloseAgentSessionsWhereTx(ctx context.Context, tx *sql.Tx, now int64, whereSQL string, whereArgs ...any) ([]AgentSessionRecord, error) {
	rows, err := tx.QueryContext(ctx, fmt.Sprintf(`
		SELECT s.wb_session_id, s.task_id, s.project_id, s.machine_id, s.adapter,
		       COALESCE(s.provider_session_id, ''), s.cwd, s.desired_config_json,
		       s.runtime_state, s.locked, s.last_activity_at, s.created_at
		FROM agent_sessions s
		JOIN tasks t ON t.task_id = s.task_id
		WHERE s.locked = 0
		  AND s.runtime_state = 'live'
		  AND (t.active_attempt_id IS NULL OR t.active_attempt_id = '')
		  AND (%s)
	`, whereSQL), whereArgs...)
	if err != nil {
		return nil, err
	}
	var closed []AgentSessionRecord
	var wbIDs []string
	for rows.Next() {
		var rec AgentSessionRecord
		var adp, rstate string
		var locked int
		if err := rows.Scan(
			&rec.WBSessionID, &rec.TaskID, &rec.ProjectID, &rec.MachineID, &adp,
			&rec.ProviderSessionID, &rec.CWD, &rec.DesiredConfigJSON,
			&rstate, &locked, &rec.LastActivityAt, &rec.CreatedAt,
		); err != nil {
			rows.Close()
			return nil, err
		}
		rec.Adapter = protocol.SessionAdapter(adp)
		rec.RuntimeState = protocol.SessionIdleClosed
		rec.Locked = locked != 0
		rec.LastActivityAt = now
		closed = append(closed, rec)
		wbIDs = append(wbIDs, rec.WBSessionID)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()

	if len(wbIDs) == 0 {
		return nil, nil
	}
	wbPh := sqlPlaceholders(len(wbIDs))
	updArgs := make([]any, 0, len(wbIDs)+1)
	updArgs = append(updArgs, now)
	updArgs = append(updArgs, toAnySlice(wbIDs)...)
	if _, err := tx.ExecContext(ctx, fmt.Sprintf(`
		UPDATE agent_sessions
		SET runtime_state = 'idle_closed', last_activity_at = ?
		WHERE wb_session_id IN (%s) AND locked = 0 AND runtime_state = 'live'
	`, wbPh), updArgs...); err != nil {
		return nil, fmt.Errorf("idle-close agent_sessions %v: %w", wbIDs, err)
	}
	return closed, nil
}

// IdleCloseTaskAgentSessions transitions unlocked live agent_sessions belonging to idle tasks
// (empty tasks.active_attempt_id) from 'live' to 'idle_closed' WITHOUT locking or clearing
// provider_session_id, so manual follow-ups can still resume via LoadSession if needed.
// Returns the transitioned sessions so Hub can send session.close to connected Runners.
func (s *Store) IdleCloseTaskAgentSessions(ctx context.Context, taskIDs ...string) ([]AgentSessionRecord, error) {
	ids := dedupeStrings(taskIDs)
	if len(ids) == 0 {
		return nil, nil
	}
	now := time.Now().UnixMilli()
	var closed []AgentSessionRecord
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		var txErr error
		closed, txErr = idleCloseAgentSessionsWhereTx(
			ctx,
			tx,
			now,
			fmt.Sprintf("s.task_id IN (%s)", sqlPlaceholders(len(ids))),
			toAnySlice(ids)...,
		)
		return txErr
	})
	return closed, err
}

// CountOtherPendingDelegationEdges counts other unarchived, non-cancelled delegation edges
// targeting toTaskID that are still active or fired-but-undelivered.
func (s *Store) CountOtherPendingDelegationEdges(ctx context.Context, toTaskID, excludeEdgeID string) (int, error) {
	toTaskID = strings.TrimSpace(toTaskID)
	excludeEdgeID = strings.TrimSpace(excludeEdgeID)
	if toTaskID == "" {
		return 0, nil
	}
	var count int
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `
			SELECT COUNT(*)
			FROM wakeup_edges e
			JOIN tasks t ON t.task_id = e.from_task_id
			WHERE e.kind = 'delegation'
			  AND e.to_task_id = ?
			  AND (? = '' OR e.edge_id != ?)
			  AND (e.state = 'active' OR (e.state = 'fired' AND e.bus_delivered = 0))
			  AND t.archived_at IS NULL
			  AND t.state != 'cancelled'
		`, toTaskID, excludeEdgeID, excludeEdgeID).Scan(&count)
	})
	return count, err
}

// RecordWatchedDelegationInboxItem atomically records/updates a watched top-level delegation completion
// in human_participated_tasks (ensuring last_event_seq > hebi8_ack_seq via an idempotent inbox event)
// so the Mailbox surfaces the completion immediately even while Hebi8 sleeps.
func (s *Store) RecordWatchedDelegationInboxItem(ctx context.Context, fromTaskID, edgeID string, termState protocol.AttemptState, summary string) (*protocol.EventRecord, error) {
	fromTaskID = strings.TrimSpace(fromTaskID)
	edgeID = strings.TrimSpace(edgeID)
	if fromTaskID == "" || edgeID == "" {
		return nil, nil
	}
	now := time.Now().UnixMilli()
	var emitted *protocol.EventRecord
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		var projectID string
		var parentID sql.NullString
		var archivedAt sql.NullInt64
		if err := tx.QueryRowContext(ctx, `SELECT project_id, parent_task_id, archived_at FROM tasks WHERE task_id = ?`, fromTaskID).Scan(&projectID, &parentID, &archivedAt); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return err
		}
		if archivedAt.Valid || projectID == protocol.PAProjectID || (parentID.Valid && strings.TrimSpace(parentID.String) != "") {
			return nil
		}
		if err := upsertWatchedOrFeedTaskTx(ctx, tx, fromTaskID, now); err != nil {
			return err
		}
		compact := compactOneLineSummary(summary, 280)
		if compact == "" {
			compact = fmt.Sprintf("委派任务已结束（%s）", termState)
		}
		ev, inserted, err := insertEventIdempotentTx(ctx, tx, eventInsert{
			EventID:    "evt_deleg_inbox_" + edgeID,
			StreamID:   "task:" + fromTaskID,
			ProjectID:  projectID,
			TaskID:     fromTaskID,
			ActorKind:  protocol.ActorSystem,
			ActorID:    "delegation-inbox",
			Kind:       protocol.EventTaskUpdated,
			Visibility: protocol.VisibilityInbox,
			Payload: map[string]any{
				"taskId":           fromTaskID,
				"delegationEdgeId": edgeID,
				"terminalState":    string(termState),
				"summary":          compact,
			},
			CreatedAt: now,
		})
		if err != nil {
			return err
		}
		if err := touchHumanParticipatedEventTx(ctx, tx, fromTaskID, ev.Seq, compact); err != nil {
			return err
		}
		if inserted {
			emitted = &ev
		}
		return nil
	})
	return emitted, err
}
