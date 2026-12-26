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

// PipelineStartFailedNotifPrefix prefixes synthetic child_parent_notifications.child_attempt_id
// entries recorded when a queued downstream pipeline child fails during handoff startup before
// any attempt row is created.
const PipelineStartFailedNotifPrefix = "pipeline_start_failed:"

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

// ReviewGateBindSpec atomically binds a newly created Reviewer task to its Worker's review gate
// and clears pending_step inside the same SQLite write transaction BEFORE WS dispatch.
type ReviewGateBindSpec struct {
	WorkerTaskID         string
	ExpectedRound        int
	ParentFullPermission *bool
}

// ReviewGateArbiterBindSpec atomically binds a newly created 1-shot 3rd-party Arbiter task
// to its Worker's review gate and clears pending_step='spawn_arbiter' inside the same write tx.
type ReviewGateArbiterBindSpec struct {
	WorkerTaskID         string
	ParentFullPermission *bool
}

// ReviewGateStepClearSpec atomically clears task_review_gates.pending_step inside SubmitFollowupAtomic
// once the reviewer wake-up or worker revision follow-up has been durably persisted.
type ReviewGateStepClearSpec struct {
	WorkerTaskID           string
	ExpectedState          string
	ExpectedRound          int
	ExpectedPendingStep    string
	SkipWorkerAttemptNotif string
}

// BuildPipelineHandoffPrompt formats the uniform predecessor handoff summary shared by both
// the queued pipeline path and the already-succeeded fast path. When crossProject is true,
// the predecessor's deliveryId is embedded as a text reference only (never checked out as Git baseline).
func BuildPipelineHandoffPrompt(childGoal string, predCtx ChildResultContext, crossProject bool) string {
	var sb strings.Builder
	title := strings.TrimSpace(predCtx.ChildTitle)
	if title == "" {
		title = predCtx.ChildTaskID
	}
	sb.WriteString(fmt.Sprintf("[上游串行子任务已完成: %s (%s)]\n", title, predCtx.ChildTaskID))
	if crossProject && strings.TrimSpace(predCtx.ChildProjectID) != "" {
		sb.WriteString(fmt.Sprintf("- 上游项目: %s（跨项目流水线，未自动检出上游 Git Checkpoint）\n", predCtx.ChildProjectID))
	}
	if predCtx.DeliveryID != "" {
		if crossProject {
			sb.WriteString(fmt.Sprintf("- 上游交付引用（仅作参考，非当前项目 Git 基线）: %s", predCtx.DeliveryID))
		} else {
			sb.WriteString(fmt.Sprintf("- 上游交付基线 (已自动检出为工作区基线): %s", predCtx.DeliveryID))
		}
		if predCtx.FilesChanged > 0 {
			sb.WriteString(fmt.Sprintf(" (%d files, +%d/-%d)", predCtx.FilesChanged, predCtx.Insertions, predCtx.Deletions))
		}
		sb.WriteString("\n")
	}
	if predCtx.DeliverySummary != "" {
		sb.WriteString("- 变更摘要: " + truncateRunes(predCtx.DeliverySummary, 800) + "\n")
	}
	if predCtx.Reply != "" {
		sb.WriteString("- 上游结论摘要:\n" + truncateRunes(predCtx.Reply, 3000) + "\n")
	}
	sb.WriteString("\n---\n当前阶段任务目标:\n")
	sb.WriteString(strings.TrimSpace(childGoal))
	return sb.String()
}

func hasActiveIncomingPipelineEdgeTx(ctx context.Context, tx *sql.Tx, taskID string) (bool, error) {
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return false, nil
	}
	var count int
	if err := tx.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM wakeup_edges
		WHERE to_task_id = ? AND kind = 'pipeline' AND state = 'active'
	`, taskID).Scan(&count); err != nil {
		return false, err
	}
	return count > 0, nil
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
		if cancelKind.Valid && strings.TrimSpace(cancelKind.String) == "steer" {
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

// ListActivePipelineEdgesForTask returns active kind='pipeline' edges originating at fromTaskID,
// provided any attached review_gate on fromTaskID is strictly 'approved' (blocks active, in_review,
// revising, arbitrating, escalated, and cancelled gates from advancing downstream).
// Unlike pre-firing, edges stay 'active' until StartQueuedPipelineChild or FailQueuedPipelineChild
// settles them atomically with the downstream task state.
func (s *Store) ListActivePipelineEdgesForTask(ctx context.Context, fromTaskID string) ([]WakeupEdgeRecord, error) {
	fromTaskID = strings.TrimSpace(fromTaskID)
	if fromTaskID == "" {
		return nil, nil
	}
	var out []WakeupEdgeRecord
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		var unapprovedGates int
		if err := tx.QueryRowContext(ctx, `
			SELECT COUNT(*) FROM task_review_gates
			WHERE worker_task_id = ? AND state != 'approved'
		`, fromTaskID).Scan(&unapprovedGates); err != nil {
			return err
		}
		if unapprovedGates > 0 {
			return nil
		}

		rows, err := tx.QueryContext(ctx, `
			SELECT edge_id, from_task_id, to_task_id, kind, policy, forward_delivery, payload_json, state, bus_delivered, created_at
			FROM wakeup_edges
			WHERE from_task_id = ? AND kind = 'pipeline' AND state = 'active'
			ORDER BY created_at ASC
		`, fromTaskID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var e WakeupEdgeRecord
			var fwd, busDeliv int
			if err := rows.Scan(&e.EdgeID, &e.FromTaskID, &e.ToTaskID, &e.Kind, &e.Policy, &fwd, &e.PayloadJSON, &e.State, &busDeliv, &e.CreatedAt); err != nil {
				return err
			}
			e.ForwardDelivery = fwd != 0
			e.BusDelivered = busDeliv != 0
			out = append(out, e)
		}
		return rows.Err()
	})
	return out, err
}

// PipelineEdgeRecoveryItem describes an active pipeline edge eligible for startup/maintenance recovery.
type PipelineEdgeRecoveryItem struct {
	Edge          WakeupEdgeRecord
	PredAttemptID string
	NeedsAdvance  bool
	NeedsCancel   bool
	CancelReason  string
}

// ListPendingPipelineEdgesForRecovery scans active kind='pipeline' edges whose predecessor has already
// reached a terminal/settled state (succeeded without locked review gate -> advance; failed/cancelled/
// archived/missing/escalated -> cancel) so Hub recovery can finish interrupted handoffs.
func (s *Store) ListPendingPipelineEdgesForRecovery(ctx context.Context) ([]PipelineEdgeRecoveryItem, error) {
	var out []PipelineEdgeRecoveryItem
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			SELECT edge_id, from_task_id, to_task_id, kind, policy, forward_delivery, payload_json, state, bus_delivered, created_at
			FROM wakeup_edges
			WHERE kind = 'pipeline' AND state = 'active'
			ORDER BY created_at ASC
		`)
		if err != nil {
			return err
		}
		var edges []WakeupEdgeRecord
		for rows.Next() {
			var e WakeupEdgeRecord
			var fwd, busDeliv int
			if err := rows.Scan(&e.EdgeID, &e.FromTaskID, &e.ToTaskID, &e.Kind, &e.Policy, &fwd, &e.PayloadJSON, &e.State, &busDeliv, &e.CreatedAt); err != nil {
				rows.Close()
				return err
			}
			e.ForwardDelivery = fwd != 0
			e.BusDelivered = busDeliv != 0
			edges = append(edges, e)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()

		for _, e := range edges {
			var predState string
			var predActiveAtt, predPendingSteer sql.NullString
			var predArchived sql.NullInt64
			var predPendingDrain int
			qErr := tx.QueryRowContext(ctx, `
				SELECT state, active_attempt_id, archived_at, pending_queue_drain, pending_steer_input_id
				FROM tasks WHERE task_id = ?
			`, e.FromTaskID).Scan(&predState, &predActiveAtt, &predArchived, &predPendingDrain, &predPendingSteer)
			if errors.Is(qErr, sql.ErrNoRows) || predArchived.Valid {
				out = append(out, PipelineEdgeRecoveryItem{
					Edge:         e,
					NeedsCancel:  true,
					CancelReason: fmt.Sprintf("predecessor task %s missing or archived", e.FromTaskID),
				})
				continue
			}
			if qErr != nil {
				return qErr
			}

			var lastAttID, lastAttState, lastAttCancelKind string
			_ = tx.QueryRowContext(ctx, `
				SELECT attempt_id, state, COALESCE(cancel_reason_kind, '') FROM attempts
				WHERE task_id = ? AND trigger_kind NOT IN ('rollover_seal', 'rollover_renew')
				ORDER BY attempt_no DESC LIMIT 1
			`, e.FromTaskID).Scan(&lastAttID, &lastAttState, &lastAttCancelKind)

			var gateState string
			_ = tx.QueryRowContext(ctx, `
				SELECT state FROM task_review_gates WHERE worker_task_id = ?
			`, e.FromTaskID).Scan(&gateState)

			// Never cascade-cancel downstream pipeline tasks while predecessor is running or
			// inside a Steer/queue-drain transition window.
			inSteerOrActiveWindow := (predActiveAtt.Valid && strings.TrimSpace(predActiveAtt.String) != "") ||
				(predPendingSteer.Valid && strings.TrimSpace(predPendingSteer.String) != "") ||
				predPendingDrain != 0 ||
				(lastAttState == string(protocol.AttemptCancelled) && lastAttCancelKind == "steer")
			if inSteerOrActiveWindow {
				continue
			}
			if lastAttState == string(protocol.AttemptExpired) && lastAttID != "" {
				if recoverable, rErr := isAttemptRecoverableExpiryTx(ctx, tx, lastAttID); rErr != nil {
					return rErr
				} else if recoverable {
					continue
				}
			}

			// While a review gate is still locked ('active'|'in_review'|'revising'|'arbitrating'), the gate
			// owns downstream advancement/cancellation (e.g., an unrelated in-flight human
			// follow-up failing while revision is still queued must NOT cancel downstream).
			gateLocked := gateState == "active" || gateState == "in_review" || gateState == "revising" || gateState == "arbitrating"
			if gateLocked {
				continue
			}

			if predState == string(protocol.TaskStateFailed) ||
				predState == string(protocol.TaskStateCancelled) ||
				gateState == "escalated" ||
				gateState == "cancelled" ||
				((!predActiveAtt.Valid || predActiveAtt.String == "") &&
					(lastAttState == string(protocol.AttemptFailed) ||
						lastAttState == string(protocol.AttemptCancelled) ||
						lastAttState == string(protocol.AttemptExpired) ||
						lastAttState == string(protocol.AttemptNeedsVerification))) {
				out = append(out, PipelineEdgeRecoveryItem{
					Edge:         e,
					NeedsCancel:  true,
					CancelReason: fmt.Sprintf("predecessor task %s did not succeed cleanly", e.FromTaskID),
				})
				continue
			}

			if (!predActiveAtt.Valid || predActiveAtt.String == "") &&
				lastAttState == string(protocol.AttemptSucceeded) {
				out = append(out, PipelineEdgeRecoveryItem{
					Edge:          e,
					PredAttemptID: lastAttID,
					NeedsAdvance:  true,
				})
			}
		}
		return nil
	})
	return out, err
}

// CancelDownstreamPipelineTasks cancels all active downstream kind='pipeline' edges reachable from
// failedTaskID and marks any queued downstream child tasks (without an active attempt) as cancelled.
func (s *Store) CancelDownstreamPipelineTasks(ctx context.Context, failedTaskID, reason string) ([]string, []protocol.EventRecord, error) {
	failedTaskID = strings.TrimSpace(failedTaskID)
	if failedTaskID == "" {
		return nil, nil, nil
	}
	if strings.TrimSpace(reason) == "" {
		reason = fmt.Sprintf("predecessor task %s failed or cancelled", failedTaskID)
	}
	now := time.Now().UnixMilli()
	var cancelledIDs []string
	var events []protocol.EventRecord

	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		var txErr error
		cancelledIDs, events, txErr = cancelDownstreamPipelineTasksTx(ctx, tx, []string{failedTaskID}, failedTaskID, reason, now, true)
		return txErr
	})
	return cancelledIDs, events, err
}

// cancelDownstreamPipelineTasksTx atomically settles incoming pipeline edges to seedTaskIDs and
// recursively cancels every active downstream pipeline chain (edge + queued child + its unfinished
// review_gate + pending child_parent_notifications) inside an existing write tx.
// When enforceActiveGuard is true, any seed task currently holding an active attempt,
// pending_steer_input_id, or pending_queue_drain=1 (e.g. a Steer transition window) is skipped
// so maintenance recovery never falsely cancels its downstream pipeline tasks.
func cancelDownstreamPipelineTasksTx(
	ctx context.Context,
	tx *sql.Tx,
	seedTaskIDs []string,
	actorTaskID, reason string,
	now int64,
	enforceActiveGuard bool,
) ([]string, []protocol.EventRecord, error) {
	rawSeeds := dedupeStrings(seedTaskIDs)
	if len(rawSeeds) == 0 {
		return nil, nil, nil
	}
	seeds := rawSeeds
	if enforceActiveGuard {
		filtered := make([]string, 0, len(rawSeeds))
		for _, id := range rawSeeds {
			var activeAtt, pendingSteer, gateState sql.NullString
			var pendingDrain int
			qErr := tx.QueryRowContext(ctx, `
				SELECT t.active_attempt_id, t.pending_steer_input_id, t.pending_queue_drain,
				       (SELECT g.state FROM task_review_gates g WHERE g.worker_task_id = t.task_id)
				FROM tasks t WHERE t.task_id = ?
			`, id).Scan(&activeAtt, &pendingSteer, &pendingDrain, &gateState)
			if qErr == nil {
				isEscalatedGate := gateState.Valid && strings.TrimSpace(gateState.String) == "escalated"
				if !isEscalatedGate && ((activeAtt.Valid && strings.TrimSpace(activeAtt.String) != "") ||
					(pendingSteer.Valid && strings.TrimSpace(pendingSteer.String) != "") ||
					pendingDrain != 0) {
					continue
				}
			} else if !errors.Is(qErr, sql.ErrNoRows) {
				return nil, nil, qErr
			}
			filtered = append(filtered, id)
		}
		seeds = filtered
		if len(seeds) == 0 {
			return nil, nil, nil
		}
	}
	if strings.TrimSpace(reason) == "" {
		reason = fmt.Sprintf("predecessor task %s failed or cancelled", actorTaskID)
	}
	if now == 0 {
		now = time.Now().UnixMilli()
	}

	// Cancel active incoming pipeline edges targeting any seed task.
	ph := sqlPlaceholders(len(seeds))
	if err := decrementActivePipelineEdgeRefsTx(ctx, tx, fmt.Sprintf(`to_task_id IN (%s)`, ph), toAnySlice(seeds)...); err != nil {
		return nil, nil, err
	}
	inArgs := append([]any{now}, toAnySlice(seeds)...)
	if _, err := tx.ExecContext(ctx, fmt.Sprintf(`
		UPDATE wakeup_edges SET state = 'cancelled', fired_at = ?
		WHERE to_task_id IN (%s) AND kind = 'pipeline' AND state = 'active'
	`, ph), inArgs...); err != nil {
		return nil, nil, err
	}

	seedSet := make(map[string]bool, len(seeds))
	visited := make(map[string]bool, len(seeds))
	queue := make([]string, 0, len(seeds))
	for _, id := range seeds {
		seedSet[id] = true
		visited[id] = true
		queue = append(queue, id)
	}

	var cancelledIDs []string
	var events []protocol.EventRecord
	for len(queue) > 0 {
		curr := queue[0]
		queue = queue[1:]

		rows, err := tx.QueryContext(ctx, `
			SELECT edge_id, to_task_id
			FROM wakeup_edges
			WHERE from_task_id = ? AND kind = 'pipeline' AND state = 'active'
		`, curr)
		if err != nil {
			return nil, nil, err
		}
		type edgeTarget struct {
			edgeID string
			toID   string
		}
		var targets []edgeTarget
		for rows.Next() {
			var et edgeTarget
			if err := rows.Scan(&et.edgeID, &et.toID); err != nil {
				rows.Close()
				return nil, nil, err
			}
			targets = append(targets, et)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, nil, err
		}
		rows.Close()

		for _, et := range targets {
			if err := decrementActivePipelineEdgeRefsTx(ctx, tx, `edge_id = ?`, et.edgeID); err != nil {
				return nil, nil, err
			}
			if _, err := tx.ExecContext(ctx, `
				UPDATE wakeup_edges SET state = 'cancelled', fired_at = ?
				WHERE edge_id = ? AND state = 'active'
			`, now, et.edgeID); err != nil {
				return nil, nil, err
			}

			if !seedSet[et.toID] {
				var projectID, stateStr string
				var activeAtt sql.NullString
				var archivedAt sql.NullInt64
				qErr := tx.QueryRowContext(ctx, `
					SELECT project_id, state, active_attempt_id, archived_at
					FROM tasks WHERE task_id = ?
				`, et.toID).Scan(&projectID, &stateStr, &activeAtt, &archivedAt)
				if qErr == nil && !archivedAt.Valid && stateStr == string(protocol.TaskStateQueued) && (!activeAtt.Valid || activeAtt.String == "") {
					if _, err := tx.ExecContext(ctx, `
						UPDATE tasks
						SET state = 'cancelled', waiting_reason = ?, pending_queue_drain = 0, pending_steer_input_id = NULL,
						    version = version + 1, updated_at = ?
						WHERE task_id = ? AND state = 'queued' AND active_attempt_id IS NULL
					`, reason, now, et.toID); err != nil {
						return nil, nil, err
					}
					if _, err := tx.ExecContext(ctx, `
						UPDATE task_review_gates
						SET state = 'cancelled', pending_step = '', revise_input_id = '', revise_attempt_id = '', last_verdict_summary = ?, updated_at = ?
						WHERE worker_task_id = ? AND state IN ('active', 'in_review', 'revising', 'arbitrating')
					`, truncateRunes(reason, 2000), now, et.toID); err != nil {
						return nil, nil, err
					}
					if err := skipChildParentNotificationsForTasksTx(ctx, tx, []string{et.toID}, "", reason, now); err != nil {
						return nil, nil, err
					}
					ev, err := insertEventTx(ctx, tx, eventInsert{
						StreamID:   "task:" + et.toID,
						ProjectID:  projectID,
						TaskID:     et.toID,
						ActorKind:  protocol.ActorSystem,
						ActorID:    "pipeline:" + actorTaskID,
						Kind:       protocol.EventTaskCancelled,
						Visibility: protocol.VisibilityTimeline,
						Payload: map[string]any{
							"reason":            reason,
							"predecessorTaskId": actorTaskID,
						},
						CreatedAt: now,
					})
					if err != nil {
						return nil, nil, err
					}
					events = append(events, ev)
					if err := touchHumanParticipatedEventTx(ctx, tx, et.toID, ev.Seq, "下游流水线已取消: "+reason); err != nil {
						return nil, nil, err
					}
					cancelledIDs = append(cancelledIDs, et.toID)
				}
			}

			if !visited[et.toID] {
				visited[et.toID] = true
				queue = append(queue, et.toID)
			}
		}
	}
	return cancelledIDs, events, nil
}

// closeReviewGatesOnTasksRemovedTx updates task_review_gates when taskIDs are cancelled, archived,
// or deleted. Workers (and parents when includeParent=true) transition unfinished gates to 'cancelled';
// if a paired Reviewer is removed while the gate is 'active'/'revising', reviewer_task_id is cleared
// so the next round spawns a fresh Reviewer without bypassing review; if 'in_review', the gate is
// escalated, its worker's parent notification backoff is cleared, and the escalated worker IDs are
// returned so callers can cascade-cancel their downstream pipelines.
func closeReviewGatesOnTasksRemovedTx(
	ctx context.Context,
	tx *sql.Tx,
	taskIDs []string,
	includeParent bool,
	reason string,
	now int64,
) ([]string, error) {
	ids := dedupeStrings(taskIDs)
	if len(ids) == 0 {
		return nil, nil
	}
	if now == 0 {
		now = time.Now().UnixMilli()
	}
	reason = truncateRunes(strings.TrimSpace(reason), 2000)
	ph := sqlPlaceholders(len(ids))
	idArgs := toAnySlice(ids)

	// 1. Cancel unfinished gates owned by removed workers (or removed parents).
	if includeParent {
		args := make([]any, 0, len(ids)*2+2)
		args = append(args, reason, now)
		args = append(args, idArgs...)
		args = append(args, idArgs...)
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`
			UPDATE task_review_gates
			SET state = 'cancelled', pending_step = '', revise_input_id = '', revise_attempt_id = '', last_verdict_summary = ?, updated_at = ?
			WHERE (worker_task_id IN (%s) OR parent_task_id IN (%s))
			  AND state IN ('active', 'in_review', 'revising', 'arbitrating')
		`, ph, ph), args...); err != nil {
			return nil, err
		}
	} else {
		args := make([]any, 0, len(ids)+2)
		args = append(args, reason, now)
		args = append(args, idArgs...)
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`
			UPDATE task_review_gates
			SET state = 'cancelled', pending_step = '', revise_input_id = '', revise_attempt_id = '', last_verdict_summary = ?, updated_at = ?
			WHERE worker_task_id IN (%s)
			  AND state IN ('active', 'in_review', 'revising', 'arbitrating')
		`, ph), args...); err != nil {
			return nil, err
		}
	}

	// 2. Handle gates where one of the removed tasks was the paired Reviewer (worker still alive).
	var reviewerRows *sql.Rows
	var err error
	if includeParent {
		args := make([]any, 0, len(ids)*3)
		args = append(args, idArgs...)
		args = append(args, idArgs...)
		args = append(args, idArgs...)
		reviewerRows, err = tx.QueryContext(ctx, fmt.Sprintf(`
			SELECT worker_task_id, state
			FROM task_review_gates
			WHERE reviewer_task_id IN (%s)
			  AND worker_task_id NOT IN (%s)
			  AND parent_task_id NOT IN (%s)
			  AND state IN ('active', 'in_review', 'revising')
		`, ph, ph, ph), args...)
	} else {
		args := make([]any, 0, len(ids)*2)
		args = append(args, idArgs...)
		args = append(args, idArgs...)
		reviewerRows, err = tx.QueryContext(ctx, fmt.Sprintf(`
			SELECT worker_task_id, state
			FROM task_review_gates
			WHERE reviewer_task_id IN (%s)
			  AND worker_task_id NOT IN (%s)
			  AND state IN ('active', 'in_review', 'revising')
		`, ph, ph), args...)
	}
	if err != nil {
		return nil, err
	}
	type revGateRef struct {
		workerID string
		state    string
	}
	var affected []revGateRef
	for reviewerRows.Next() {
		var r revGateRef
		if err := reviewerRows.Scan(&r.workerID, &r.state); err != nil {
			reviewerRows.Close()
			return nil, err
		}
		affected = append(affected, r)
	}
	if err := reviewerRows.Err(); err != nil {
		reviewerRows.Close()
		return nil, err
	}
	reviewerRows.Close()

	var escalatedWorkers []string
	for _, r := range affected {
		if r.state == "in_review" {
			escSummary := reason
			if escSummary == "" {
				escSummary = "reviewer task was cancelled, archived, or deleted during review"
			}
			if _, err := tx.ExecContext(ctx, `
				UPDATE task_review_gates
				SET state = 'escalated', pending_step = '', revise_input_id = '', revise_attempt_id = '', reviewer_task_id = '',
				    last_verdict_summary = ?, updated_at = ?
				WHERE worker_task_id = ? AND state = 'in_review'
			`, escSummary, now, r.workerID); err != nil {
				return nil, err
			}
			if err := resetChildTaskNotificationBackoffTx(ctx, tx, r.workerID); err != nil {
				return nil, err
			}
			escalatedWorkers = append(escalatedWorkers, r.workerID)
		} else {
			if _, err := tx.ExecContext(ctx, `
				UPDATE task_review_gates
				SET reviewer_task_id = '', updated_at = ?
				WHERE worker_task_id = ? AND state IN ('active', 'revising')
			`, now, r.workerID); err != nil {
				return nil, err
			}
		}
	}

	// 3. Handle gates where one of the removed tasks was the active Arbiter (worker still alive).
	var arbiterRows *sql.Rows
	if includeParent {
		args := make([]any, 0, len(ids)*3)
		args = append(args, idArgs...)
		args = append(args, idArgs...)
		args = append(args, idArgs...)
		arbiterRows, err = tx.QueryContext(ctx, fmt.Sprintf(`
			SELECT worker_task_id
			FROM task_review_gates
			WHERE arbiter_task_id IN (%s)
			  AND worker_task_id NOT IN (%s)
			  AND parent_task_id NOT IN (%s)
			  AND state = 'arbitrating'
		`, ph, ph, ph), args...)
	} else {
		args := make([]any, 0, len(ids)*2)
		args = append(args, idArgs...)
		args = append(args, idArgs...)
		arbiterRows, err = tx.QueryContext(ctx, fmt.Sprintf(`
			SELECT worker_task_id
			FROM task_review_gates
			WHERE arbiter_task_id IN (%s)
			  AND worker_task_id NOT IN (%s)
			  AND state = 'arbitrating'
		`, ph, ph), args...)
	}
	if err != nil {
		return nil, err
	}
	var arbiterWorkers []string
	for arbiterRows.Next() {
		var wid string
		if err := arbiterRows.Scan(&wid); err != nil {
			arbiterRows.Close()
			return nil, err
		}
		arbiterWorkers = append(arbiterWorkers, wid)
	}
	if err := arbiterRows.Err(); err != nil {
		arbiterRows.Close()
		return nil, err
	}
	arbiterRows.Close()

	for _, wid := range arbiterWorkers {
		arbSummary := reason
		if arbSummary == "" {
			arbSummary = "arbiter task was cancelled, archived, or deleted during arbitration"
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE task_review_gates
			SET state = 'escalated', pending_step = '', revise_input_id = '', revise_attempt_id = '',
			    arbiter_task_id = '', arbiter_ruling = 'unavailable', arbiter_verdict_summary = ?, updated_at = ?
			WHERE worker_task_id = ? AND state = 'arbitrating'
		`, arbSummary, now, wid); err != nil {
			return nil, err
		}
		if err := resetChildTaskNotificationBackoffTx(ctx, tx, wid); err != nil {
			return nil, err
		}
		escalatedWorkers = append(escalatedWorkers, wid)
	}
	return escalatedWorkers, nil
}

// StartQueuedPipelineChildParams configures starting a queued downstream pipeline child task.
type StartQueuedPipelineChildParams struct {
	EdgeID           string
	PredTaskID       string
	PredAttemptID    string
	TaskID           string
	MachineID        string
	Adapter          protocol.Adapter
	PartID           string
	LocationID       string
	Isolation        protocol.LocationIsolation
	RouteExplicit    bool
	DesiredConfig    map[string]string
	Anchor           *protocol.ProjectAnchorConfig
	AnchorCapability string
	InputDeliveryID  string
	PinInputDelivery bool
	Prompt           string
	TriggerPayload   map[string]any
	LeaseTTLMs       int64
	ActorID          string
}

// StartQueuedPipelineChildResult returns the created initial attempt and events for a pipeline child.
type StartQueuedPipelineChildResult struct {
	Started bool
	Task    protocol.TaskSummary
	Attempt *AttemptRecord
	Events  []protocol.EventRecord
}

// StartQueuedPipelineChild atomically creates attempt #1 for a queued pipeline child task that has
// no active attempt and no prior attempts, marks the pipeline edge 'fired', and skips the
// predecessor's pending parent notification in ONE BEGIN IMMEDIATE transaction.
func (s *Store) StartQueuedPipelineChild(ctx context.Context, p StartQueuedPipelineChildParams) (StartQueuedPipelineChildResult, error) {
	var res StartQueuedPipelineChildResult
	now := time.Now().UnixMilli()
	if p.LeaseTTLMs <= 0 {
		p.LeaseTTLMs = 45000
	}
	if p.ActorID == "" {
		p.ActorID = "pipeline"
	}
	edgeID := strings.TrimSpace(p.EdgeID)
	predTaskID := strings.TrimSpace(p.PredTaskID)

	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		if edgeID != "" {
			var edgeState string
			if err := tx.QueryRowContext(ctx, `SELECT state FROM wakeup_edges WHERE edge_id = ?`, edgeID).Scan(&edgeState); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					return nil
				}
				return err
			}
			if edgeState != "active" {
				return nil
			}
		}
		if predTaskID != "" {
			var unapprovedGates int
			if err := tx.QueryRowContext(ctx, `
				SELECT COUNT(*) FROM task_review_gates
				WHERE worker_task_id = ? AND state != 'approved'
			`, predTaskID).Scan(&unapprovedGates); err != nil {
				return err
			}
			if unapprovedGates > 0 {
				return nil
			}
		}

		var projectID, stateStr, prefAdapter, desiredCfgJSON, reqResJSON string
		var activeAtt, partID, locID sql.NullString
		var archivedAt sql.NullInt64
		if err := tx.QueryRowContext(ctx, `
			SELECT project_id, state, active_attempt_id, preferred_adapter, desired_config_json,
			       required_resources, part_id, location_id, archived_at
			FROM tasks WHERE task_id = ?
		`, p.TaskID).Scan(
			&projectID, &stateStr, &activeAtt, &prefAdapter, &desiredCfgJSON,
			&reqResJSON, &partID, &locID, &archivedAt,
		); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				if edgeID != "" {
					if dErr := decrementActivePipelineEdgeRefsTx(ctx, tx, `edge_id = ?`, edgeID); dErr != nil {
						return dErr
					}
					_, _ = tx.ExecContext(ctx, `UPDATE wakeup_edges SET state = 'cancelled', fired_at = ? WHERE edge_id = ? AND state = 'active'`, now, edgeID)
				}
				return nil
			}
			return err
		}
		if archivedAt.Valid || stateStr != string(protocol.TaskStateQueued) || (activeAtt.Valid && activeAtt.String != "") {
			if edgeID != "" {
				if dErr := decrementActivePipelineEdgeRefsTx(ctx, tx, `edge_id = ?`, edgeID); dErr != nil {
					return dErr
				}
				settleState := "cancelled"
				if !archivedAt.Valid && activeAtt.Valid && activeAtt.String != "" {
					settleState = "fired"
				}
				_, _ = tx.ExecContext(ctx, `UPDATE wakeup_edges SET state = ?, fired_at = ? WHERE edge_id = ? AND state = 'active'`, settleState, now, edgeID)
			}
			return nil
		}
		var existingAtts int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM attempts WHERE task_id = ?`, p.TaskID).Scan(&existingAtts); err != nil {
			return err
		}
		if existingAtts > 0 {
			if edgeID != "" {
				if dErr := decrementActivePipelineEdgeRefsTx(ctx, tx, `edge_id = ?`, edgeID); dErr != nil {
					return dErr
				}
				_, _ = tx.ExecContext(ctx, `UPDATE wakeup_edges SET state = 'fired', fired_at = ? WHERE edge_id = ? AND state = 'active'`, now, edgeID)
			}
			return nil
		}

		adapter := p.Adapter
		if adapter == "" {
			adapter = protocol.Adapter(prefAdapter)
		}
		desiredCfg := p.DesiredConfig
		if len(desiredCfg) == 0 && desiredCfgJSON != "" {
			_ = json.Unmarshal([]byte(desiredCfgJSON), &desiredCfg)
		}
		if desiredCfg == nil {
			desiredCfg = map[string]string{}
		}
		var reqResources []string
		if reqResJSON != "" {
			_ = json.Unmarshal([]byte(reqResJSON), &reqResources)
		}
		if reqResources == nil {
			reqResources = []string{}
		}
		effPart := strings.TrimSpace(p.PartID)
		if effPart == "" && partID.Valid {
			effPart = partID.String
		}
		effLoc := strings.TrimSpace(p.LocationID)
		if effLoc == "" && locID.Valid {
			effLoc = locID.String
		}

		att, evAtt, err := createAttemptInTx(ctx, tx, createAttemptTxParams{
			TaskID:            p.TaskID,
			ProjectID:         projectID,
			MachineID:         p.MachineID,
			Adapter:           adapter,
			PartID:            effPart,
			LocationID:        effLoc,
			Isolation:         p.Isolation,
			RouteExplicit:     p.RouteExplicit,
			TriggerKind:       protocol.TriggerInitial,
			TriggerPayload:    p.TriggerPayload,
			Prompt:            p.Prompt,
			InputDeliveryID:   strings.TrimSpace(p.InputDeliveryID),
			PinInputDelivery:  p.PinInputDelivery,
			DesiredConfig:     desiredCfg,
			RequiredResources: reqResources,
			Anchor:            p.Anchor,
			AnchorCapability:  p.AnchorCapability,
			ForceNewSession:   true,
			LeaseTTLMs:        p.LeaseTTLMs,
			ActorKind:         protocol.ActorSystem,
			ActorID:           p.ActorID,
			Now:               now,
		})
		if err != nil {
			return err
		}
		if edgeID != "" {
			if _, err := tx.ExecContext(ctx, `
				UPDATE wakeup_edges SET state = 'fired', fired_at = ?
				WHERE edge_id = ? AND state = 'active'
			`, now, edgeID); err != nil {
				return err
			}
		}
		if predTaskID != "" {
			if _, err := tx.ExecContext(ctx, `
				UPDATE child_parent_notifications
				SET status = 'skipped', last_error = ?, delivered_at = ?
				WHERE child_task_id = ? AND status = 'pending'
			`, fmt.Sprintf("handed off to downstream pipeline task %s", p.TaskID), now, predTaskID); err != nil {
				return err
			}
		}
		task, err := loadTaskSummaryTx(ctx, tx, p.TaskID)
		if err != nil {
			return err
		}
		res.Started = true
		res.Task = task
		res.Attempt = &att
		res.Events = append(res.Events, evAtt)
		return nil
	})
	return res, err
}

// FailQueuedPipelineChildResult summarizes atomic failure settlement of an unstarted pipeline child.
type FailQueuedPipelineChildResult struct {
	Transitioned           bool
	ParentTaskID           string
	NotifyParent           bool
	PredHasPendingNotif    bool
	CancelledDownstreamIDs []string
	Events                 []protocol.EventRecord
}

// FailQueuedPipelineChild atomically settles a queued downstream pipeline child that cannot be
// started (e.g. route failure / forbidden adapter): cancels the incoming pipeline edge, marks B
// as failed, escalates B's review gate, cascades B's downstream pipeline chain, and unblocks
// parent notification so B is never stranded in queued without an attempt.
func (s *Store) FailQueuedPipelineChild(ctx context.Context, edgeID, predTaskID, childTaskID, reason string) (FailQueuedPipelineChildResult, error) {
	var res FailQueuedPipelineChildResult
	edgeID = strings.TrimSpace(edgeID)
	predTaskID = strings.TrimSpace(predTaskID)
	childTaskID = strings.TrimSpace(childTaskID)
	reason = truncateRunes(strings.TrimSpace(reason), 1000)
	if reason == "" {
		reason = "downstream pipeline child failed to start"
	}
	now := time.Now().UnixMilli()

	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		if edgeID != "" {
			var edgeState string
			if err := tx.QueryRowContext(ctx, `SELECT state FROM wakeup_edges WHERE edge_id = ?`, edgeID).Scan(&edgeState); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					return nil
				}
				return err
			}
			if edgeState != "active" {
				return nil
			}
			if err := decrementActivePipelineEdgeRefsTx(ctx, tx, `edge_id = ?`, edgeID); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `
				UPDATE wakeup_edges SET state = 'cancelled', fired_at = ?
				WHERE edge_id = ? AND state = 'active'
			`, now, edgeID); err != nil {
				return err
			}
		}

		var projectID, stateStr string
		var parentID, activeAtt sql.NullString
		var archivedAt sql.NullInt64
		var notifyParent int
		if err := tx.QueryRowContext(ctx, `
			SELECT project_id, parent_task_id, notify_parent_on_finish, state, active_attempt_id, archived_at
			FROM tasks WHERE task_id = ?
		`, childTaskID).Scan(&projectID, &parentID, &notifyParent, &stateStr, &activeAtt, &archivedAt); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return err
		}
		if parentID.Valid {
			res.ParentTaskID = strings.TrimSpace(parentID.String)
		}
		res.NotifyParent = notifyParent != 0

		if !archivedAt.Valid && stateStr == string(protocol.TaskStateQueued) && (!activeAtt.Valid || activeAtt.String == "") {
			if _, err := tx.ExecContext(ctx, `
				UPDATE tasks
				SET state = 'failed', waiting_reason = ?, pending_queue_drain = 0, pending_steer_input_id = NULL,
				    version = version + 1, ready_version = ready_version + 1, updated_at = ?
				WHERE task_id = ? AND state = 'queued' AND active_attempt_id IS NULL
			`, reason, now, childTaskID); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `
				UPDATE task_review_gates
				SET state = 'escalated', pending_step = '', revise_input_id = '', revise_attempt_id = '', last_verdict_summary = ?, updated_at = ?
				WHERE worker_task_id = ? AND state IN ('active', 'in_review', 'revising', 'arbitrating')
			`, reason, now, childTaskID); err != nil {
				return err
			}
			// Ensure B itself gets a durable pending child_parent_notifications row so single-branch
			// fan-out startup failures (A -> B and A -> C where C skips A's notification) are
			// durably delivered to the parent even across restarts or needs_verification gates.
			if res.ParentTaskID != "" && res.NotifyParent {
				synthID := PipelineStartFailedNotifPrefix + childTaskID
				if _, err := tx.ExecContext(ctx, `
					INSERT OR IGNORE INTO child_parent_notifications (
						child_attempt_id, child_task_id, parent_task_id, child_state,
						status, retry_count, next_retry_at, created_at
					) VALUES (?, ?, ?, 'failed', 'pending', 0, 0, ?)
				`, synthID, childTaskID, res.ParentTaskID, now); err != nil {
					return err
				}
			}
			evFail, err := insertEventTx(ctx, tx, eventInsert{
				StreamID:   "task:" + childTaskID,
				ProjectID:  projectID,
				TaskID:     childTaskID,
				ActorKind:  protocol.ActorSystem,
				ActorID:    "pipeline:" + predTaskID,
				Kind:       protocol.EventTaskStateChanged,
				Visibility: protocol.VisibilityTimeline,
				Payload: map[string]any{
					"state":  protocol.TaskStateFailed,
					"reason": reason,
				},
				CreatedAt: now,
			})
			if err != nil {
				return err
			}
			res.Events = append(res.Events, evFail)
			if err := touchHumanParticipatedEventTx(ctx, tx, childTaskID, evFail.Seq, "流水线启动失败: "+reason); err != nil {
				return err
			}

			cascadedIDs, cascadeEvs, err := cancelDownstreamPipelineTasksTx(
				ctx, tx, []string{childTaskID}, childTaskID,
				fmt.Sprintf("predecessor task %s failed to start: %s", childTaskID, reason), now, true,
			)
			if err != nil {
				return err
			}
			res.CancelledDownstreamIDs = cascadedIDs
			res.Events = append(res.Events, cascadeEvs...)
			res.Transitioned = true
		}

		if predTaskID != "" {
			var pendingCount int
			if err := tx.QueryRowContext(ctx, `
				SELECT COUNT(*) FROM child_parent_notifications
				WHERE child_task_id = ? AND status = 'pending'
			`, predTaskID).Scan(&pendingCount); err != nil {
				return err
			}
			res.PredHasPendingNotif = pendingCount > 0
			if res.PredHasPendingNotif {
				_ = resetChildTaskNotificationBackoffTx(ctx, tx, predTaskID)
			}
		}
		return nil
	})
	return res, err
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
			           ORDER BY a.attempt_no DESC LIMIT 1
			       ), '') AS last_att_id,
			       COALESCE((
			           SELECT a.state FROM attempts a
			           WHERE a.task_id = t.task_id
			             AND a.trigger_kind NOT IN ('rollover_seal', 'rollover_renew')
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

// TaskReviewGateRecord represents one row in task_review_gates.
type TaskReviewGateRecord struct {
	WorkerTaskID          string                     `json:"worker_task_id"`
	ParentTaskID          string                     `json:"parent_task_id"`
	ReviewerTaskID        string                     `json:"reviewer_task_id,omitempty"`
	Adapter               protocol.Adapter           `json:"adapter"`
	DesiredConfigJSON     string                     `json:"desired_config_json"`
	Rubric                string                     `json:"rubric,omitempty"`
	AllowedFiles          []string                   `json:"allowed_files,omitempty"`
	ClosedDecisions       []string                   `json:"closed_decisions,omitempty"`
	ArbiterConfig         protocol.ReviewArbiterSpec `json:"arbiter_config,omitempty"`
	ArbiterTaskID         string                     `json:"arbiter_task_id,omitempty"`
	DisputeSummary        string                     `json:"dispute_summary,omitempty"`
	ArbiterRuling         string                     `json:"arbiter_ruling,omitempty"`
	ArbiterVerdictSummary string                     `json:"arbiter_verdict_summary,omitempty"`
	MaxRounds             int                        `json:"max_rounds"`
	CurrentRound          int                        `json:"current_round"`
	State                 string                     `json:"state"`
	PendingStep           string                     `json:"pending_step,omitempty"`
	ReviseInputID         string                     `json:"revise_input_id,omitempty"`
	ReviseAttemptID       string                     `json:"revise_attempt_id,omitempty"`
	LastVerdictSummary    string                     `json:"last_verdict_summary,omitempty"`
	UpdatedAt             int64                      `json:"updated_at"`
}

const reviewGateSelectColumns = `
	worker_task_id, parent_task_id, reviewer_task_id, adapter,
	desired_config_json, rubric, allowed_files_json, closed_decisions_json,
	arbiter_config_json, arbiter_task_id, dispute_summary, arbiter_ruling,
	arbiter_verdict_summary, max_rounds, current_round,
	state, pending_step, revise_input_id, revise_attempt_id,
	last_verdict_summary, updated_at`

func scanReviewGateRow(scanner interface{ Scan(...any) error }) (TaskReviewGateRecord, error) {
	var g TaskReviewGateRecord
	var adp, allowedJSON, closedJSON, arbiterJSON string
	err := scanner.Scan(
		&g.WorkerTaskID, &g.ParentTaskID, &g.ReviewerTaskID, &adp,
		&g.DesiredConfigJSON, &g.Rubric, &allowedJSON, &closedJSON,
		&arbiterJSON, &g.ArbiterTaskID, &g.DisputeSummary, &g.ArbiterRuling,
		&g.ArbiterVerdictSummary, &g.MaxRounds, &g.CurrentRound,
		&g.State, &g.PendingStep, &g.ReviseInputID, &g.ReviseAttemptID,
		&g.LastVerdictSummary, &g.UpdatedAt,
	)
	if err != nil {
		return g, err
	}
	g.Adapter = protocol.Adapter(adp)
	if strings.TrimSpace(allowedJSON) != "" {
		var af []string
		if json.Unmarshal([]byte(allowedJSON), &af) == nil && len(af) > 0 {
			g.AllowedFiles = af
		}
	}
	if strings.TrimSpace(closedJSON) != "" {
		var cd []string
		if json.Unmarshal([]byte(closedJSON), &cd) == nil && len(cd) > 0 {
			g.ClosedDecisions = cd
		}
	}
	if strings.TrimSpace(arbiterJSON) != "" {
		_ = json.Unmarshal([]byte(arbiterJSON), &g.ArbiterConfig)
	}
	return g, nil
}

// GetReviewGateByWorker loads the review gate attached to workerTaskID (if any).
func (s *Store) GetReviewGateByWorker(ctx context.Context, workerTaskID string) (TaskReviewGateRecord, bool, error) {
	var out TaskReviewGateRecord
	var found bool
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		row := tx.QueryRowContext(ctx, `SELECT `+reviewGateSelectColumns+` FROM task_review_gates WHERE worker_task_id = ?`, strings.TrimSpace(workerTaskID))
		g, err := scanReviewGateRow(row)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		out = g
		found = true
		return nil
	})
	return out, found, err
}

// GetReviewGateByReviewer loads the review gate served by reviewerTaskID (if any).
func (s *Store) GetReviewGateByReviewer(ctx context.Context, reviewerTaskID string) (TaskReviewGateRecord, bool, error) {
	var out TaskReviewGateRecord
	var found bool
	reviewerTaskID = strings.TrimSpace(reviewerTaskID)
	if reviewerTaskID == "" {
		return out, false, nil
	}
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		row := tx.QueryRowContext(ctx, `SELECT `+reviewGateSelectColumns+` FROM task_review_gates WHERE reviewer_task_id = ? LIMIT 1`, reviewerTaskID)
		g, err := scanReviewGateRow(row)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		out = g
		found = true
		return nil
	})
	return out, found, err
}

// GetReviewGateByArbiter loads the review gate adjudicated by arbiterTaskID (if any).
func (s *Store) GetReviewGateByArbiter(ctx context.Context, arbiterTaskID string) (TaskReviewGateRecord, bool, error) {
	var out TaskReviewGateRecord
	var found bool
	arbiterTaskID = strings.TrimSpace(arbiterTaskID)
	if arbiterTaskID == "" {
		return out, false, nil
	}
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		row := tx.QueryRowContext(ctx, `SELECT `+reviewGateSelectColumns+` FROM task_review_gates WHERE arbiter_task_id = ? LIMIT 1`, arbiterTaskID)
		g, err := scanReviewGateRow(row)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		out = g
		found = true
		return nil
	})
	return out, found, err
}

// ListPendingStepReviewGates returns active in_review/revising/arbitrating gates whose next attempt
// creation was interrupted before completion (pending_step != ”).
func (s *Store) ListPendingStepReviewGates(ctx context.Context) ([]TaskReviewGateRecord, error) {
	out := []TaskReviewGateRecord{}
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			SELECT `+reviewGateSelectColumns+`
			FROM task_review_gates
			WHERE pending_step != '' AND state IN ('in_review', 'revising', 'arbitrating')
			ORDER BY updated_at ASC
		`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			g, err := scanReviewGateRow(rows)
			if err != nil {
				return err
			}
			out = append(out, g)
		}
		return rows.Err()
	})
	return out, err
}

// syncReviewGateReviseAttemptOnCreateTx promotes a queued revise_input_id onto the newly created
// (or mid-turn bus_read) Attempt, or rebinds revise_attempt_id when a human Steer supersedes the
// prior revision Attempt.
func syncReviewGateReviseAttemptOnCreateTx(ctx context.Context, tx *sql.Tx, workerTaskID, inputID, newAttemptID string, now int64) error {
	workerTaskID = strings.TrimSpace(workerTaskID)
	inputID = strings.TrimSpace(inputID)
	newAttemptID = strings.TrimSpace(newAttemptID)
	if workerTaskID == "" || newAttemptID == "" {
		return nil
	}
	if inputID != "" {
		res, err := tx.ExecContext(ctx, `
			UPDATE task_review_gates
			SET revise_attempt_id = ?, revise_input_id = '', updated_at = ?
			WHERE worker_task_id = ? AND state = 'revising' AND revise_input_id = ?
		`, newAttemptID, now, workerTaskID, inputID)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			return nil
		}
	}
	_, err := tx.ExecContext(ctx, `
		UPDATE task_review_gates
		SET revise_attempt_id = ?, updated_at = ?
		WHERE worker_task_id = ?
		  AND state = 'revising'
		  AND revise_input_id = ''
		  AND revise_attempt_id != ''
		  AND EXISTS (
			SELECT 1 FROM attempts a
			WHERE a.attempt_id = task_review_gates.revise_attempt_id
			  AND a.state = 'cancelled'
			  AND a.cancel_reason_kind = 'steer'
		  )
	`, newAttemptID, now, workerTaskID)
	return err
}

// reviewGateMatchesWorkerAttempt enforces strict revision-round attempt identity in 'revising':
//   - pending_step != ” means revision follow-up has not been persisted yet -> reject all attempts.
//   - revise_attempt_id != ” means only that exact bound attempt (or its Steer-rebound successor)
//     may advance or escalate this revision round.
//   - revise_input_id != ” with revise_attempt_id == ” means the revision input is still queued
//     behind an older in-flight attempt -> neither success nor failure of the older attempt may
//     consume or escalate the gate.
func reviewGateMatchesWorkerAttempt(gate TaskReviewGateRecord, finishedAttemptID string) bool {
	if gate.State != "revising" {
		return true
	}
	if strings.TrimSpace(gate.PendingStep) != "" {
		return false
	}
	finishedAttemptID = strings.TrimSpace(finishedAttemptID)
	revAtt := strings.TrimSpace(gate.ReviseAttemptID)
	revInp := strings.TrimSpace(gate.ReviseInputID)
	if revAtt != "" {
		return finishedAttemptID != "" && finishedAttemptID == revAtt
	}
	if revInp != "" {
		return false
	}
	return true
}

// reviewGateMatchesReviewerAttemptTx enforces strict round attempt identity in 'in_review':
//   - pending_step != ” means the current round's Reviewer attempt has not been spawned or
//     woken yet -> reject all Reviewer attempt verdicts/failures (prevents stale wave2_settled=0
//     replay of an earlier round's Reviewer attempt from prematurely consuming the new round).
//   - When finishedAttemptID is non-empty:
//     1) gate.ReviewerTaskID must be non-empty, with no active_attempt_id and no queued
//        review-gate round wakeups in pending_inputs;
//     2) finishedAttemptID must be the latest non-rollover attempt of gate.ReviewerTaskID;
//     3) if finishedAttemptID's trigger_payload_json encodes reviewGateRound (> 0), it must
//        equal gate.CurrentRound.
func reviewGateMatchesReviewerAttemptTx(ctx context.Context, tx *sql.Tx, gate TaskReviewGateRecord, finishedAttemptID string) (bool, error) {
	if gate.State != "in_review" {
		return false, nil
	}
	if strings.TrimSpace(gate.PendingStep) != "" {
		return false, nil
	}
	finishedAttemptID = strings.TrimSpace(finishedAttemptID)
	if finishedAttemptID == "" {
		return true, nil
	}
	revID := strings.TrimSpace(gate.ReviewerTaskID)
	if revID == "" {
		return false, nil
	}

	var activeAttID sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT active_attempt_id FROM tasks WHERE task_id = ?`, revID).Scan(&activeAttID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	if strings.TrimSpace(activeAttID.String) != "" {
		return false, nil
	}

	var queuedRoundWakeups int
	if err := tx.QueryRowContext(ctx, `
		SELECT COUNT(1) FROM task_pending_inputs
		WHERE task_id = ? AND state = 'queued'
		  AND COALESCE(json_extract(payload_json, '$.reviewGateRound'), 0) > 0
	`, revID).Scan(&queuedRoundWakeups); err != nil {
		return false, err
	}
	if queuedRoundWakeups > 0 {
		return false, nil
	}

	var latestAttID string
	var triggerPayloadJSON sql.NullString
	if err := tx.QueryRowContext(ctx, `
		SELECT attempt_id, trigger_payload_json
		FROM attempts
		WHERE task_id = ? AND trigger_kind NOT IN ('rollover_seal', 'rollover_renew')
		ORDER BY attempt_no DESC
		LIMIT 1
	`, revID).Scan(&latestAttID, &triggerPayloadJSON); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	if strings.TrimSpace(latestAttID) != finishedAttemptID {
		return false, nil
	}

	if raw := strings.TrimSpace(triggerPayloadJSON.String); raw != "" {
		var tp struct {
			ReviewGateRound int `json:"reviewGateRound"`
		}
		if json.Unmarshal([]byte(raw), &tp) == nil && tp.ReviewGateRound > 0 && tp.ReviewGateRound != gate.CurrentRound {
			return false, nil
		}
	}
	return true, nil
}

// BeginReviewGateRound atomically transitions a worker's review gate from active/revising to in_review,
// increments current_round, and records pending_step='spawn_or_wake_reviewer' for crash recovery.
// For Round 2+ ('revising'), strictly verifies finishedAttemptID equals the bound revise_attempt_id.
func (s *Store) BeginReviewGateRound(ctx context.Context, workerTaskID, finishedAttemptID string) (TaskReviewGateRecord, bool, error) {
	var out TaskReviewGateRecord
	var transitioned bool
	now := time.Now().UnixMilli()
	workerTaskID = strings.TrimSpace(workerTaskID)
	finishedAttemptID = strings.TrimSpace(finishedAttemptID)

	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		row := tx.QueryRowContext(ctx, `SELECT `+reviewGateSelectColumns+` FROM task_review_gates WHERE worker_task_id = ?`, workerTaskID)
		gate, err := scanReviewGateRow(row)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if gate.State != "active" && gate.State != "revising" {
			return nil
		}
		if !reviewGateMatchesWorkerAttempt(gate, finishedAttemptID) {
			return nil
		}

		res, err := tx.ExecContext(ctx, `
			UPDATE task_review_gates
			SET state = 'in_review', current_round = current_round + 1,
			    pending_step = 'spawn_or_wake_reviewer',
			    revise_input_id = '', revise_attempt_id = '',
			    updated_at = ?
			WHERE worker_task_id = ? AND state IN ('active', 'revising')
		`, now, workerTaskID)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			return nil
		}
		// Skip any older superseded worker notifications so upon approval only the reviewed attempt notifies parent.
		if finishedAttemptID != "" {
			if err := skipChildParentNotificationsForTasksTx(ctx, tx, []string{workerTaskID}, finishedAttemptID, "superseded by newer reviewed worker attempt", now); err != nil {
				return err
			}
		}
		row2 := tx.QueryRowContext(ctx, `SELECT `+reviewGateSelectColumns+` FROM task_review_gates WHERE worker_task_id = ?`, workerTaskID)
		g, err := scanReviewGateRow(row2)
		if err != nil {
			return err
		}
		out = g
		transitioned = true
		return nil
	})
	return out, transitioned, err
}

// MarkReviewGateEscalatedForWorkerAttempt atomically escalates workerTaskID's review gate on a
// non-succeeded worker attempt ONLY when the gate is in 'active' or (in 'revising') when
// finishedAttemptID strictly matches the bound revise_attempt_id.
func (s *Store) MarkReviewGateEscalatedForWorkerAttempt(ctx context.Context, workerTaskID, finishedAttemptID, verdictSummary string) (TaskReviewGateRecord, bool, error) {
	var out TaskReviewGateRecord
	var transitioned bool
	now := time.Now().UnixMilli()
	workerTaskID = strings.TrimSpace(workerTaskID)
	finishedAttemptID = strings.TrimSpace(finishedAttemptID)
	verdictSummary = truncateRunes(verdictSummary, 2000)

	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		row := tx.QueryRowContext(ctx, `SELECT `+reviewGateSelectColumns+` FROM task_review_gates WHERE worker_task_id = ?`, workerTaskID)
		gate, err := scanReviewGateRow(row)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if gate.State != "active" && gate.State != "revising" {
			return nil
		}
		if !reviewGateMatchesWorkerAttempt(gate, finishedAttemptID) {
			return nil
		}

		res, err := tx.ExecContext(ctx, `
			UPDATE task_review_gates
			SET state = 'escalated', pending_step = '', revise_input_id = '', revise_attempt_id = '',
			    last_verdict_summary = ?, updated_at = ?
			WHERE worker_task_id = ? AND state IN ('active', 'revising')
		`, verdictSummary, now, workerTaskID)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			return nil
		}
		_ = resetChildTaskNotificationBackoffTx(ctx, tx, workerTaskID)
		row2 := tx.QueryRowContext(ctx, `SELECT `+reviewGateSelectColumns+` FROM task_review_gates WHERE worker_task_id = ?`, workerTaskID)
		g, err := scanReviewGateRow(row2)
		if err != nil {
			return err
		}
		out = g
		transitioned = true
		return nil
	})
	return out, transitioned, err
}

// MarkReviewGateEscalatedForWorkerDispute atomically escalates a revising worker's review gate
// when the worker emits <review_dispute> and arbitration is disabled (preserving Reviewer's last_verdict_summary).
func (s *Store) MarkReviewGateEscalatedForWorkerDispute(ctx context.Context, workerTaskID, finishedAttemptID, disputeSummary string) (TaskReviewGateRecord, bool, error) {
	var out TaskReviewGateRecord
	var transitioned bool
	now := time.Now().UnixMilli()
	workerTaskID = strings.TrimSpace(workerTaskID)
	finishedAttemptID = strings.TrimSpace(finishedAttemptID)
	disputeSummary = truncateRunes(disputeSummary, 2000)

	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		row := tx.QueryRowContext(ctx, `SELECT `+reviewGateSelectColumns+` FROM task_review_gates WHERE worker_task_id = ?`, workerTaskID)
		gate, err := scanReviewGateRow(row)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if gate.State != "revising" || !reviewGateMatchesWorkerAttempt(gate, finishedAttemptID) {
			return nil
		}
		res, err := tx.ExecContext(ctx, `
			UPDATE task_review_gates
			SET state = 'escalated', pending_step = '', revise_input_id = '', revise_attempt_id = '',
			    dispute_summary = ?, updated_at = ?
			WHERE worker_task_id = ? AND state = 'revising'
		`, disputeSummary, now, workerTaskID)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			return nil
		}
		if finishedAttemptID != "" {
			if err := skipChildParentNotificationsForTasksTx(ctx, tx, []string{workerTaskID}, finishedAttemptID, "superseded by disputed worker attempt", now); err != nil {
				return err
			}
		}
		_ = resetChildTaskNotificationBackoffTx(ctx, tx, workerTaskID)
		row2 := tx.QueryRowContext(ctx, `SELECT `+reviewGateSelectColumns+` FROM task_review_gates WHERE worker_task_id = ?`, workerTaskID)
		g, err := scanReviewGateRow(row2)
		if err != nil {
			return err
		}
		out = g
		transitioned = true
		return nil
	})
	return out, transitioned, err
}

// BeginReviewGateArbitration atomically transitions a review gate from 'revising' (worker <review_dispute>)
// or 'in_review' (max-rounds changes_requested) into state='arbitrating', pending_step='spawn_arbiter'.
// Guarantees at most one arbitration pass per gate (rejects if arbiter_task_id is already set).
func (s *Store) BeginReviewGateArbitration(
	ctx context.Context,
	workerTaskID, fromState, finishedAttemptID, disputeSummary, lastVerdictSummary string,
) (TaskReviewGateRecord, bool, error) {
	var out TaskReviewGateRecord
	var transitioned bool
	now := time.Now().UnixMilli()
	workerTaskID = strings.TrimSpace(workerTaskID)
	fromState = strings.TrimSpace(fromState)
	finishedAttemptID = strings.TrimSpace(finishedAttemptID)
	disputeSummary = truncateRunes(disputeSummary, 2000)
	lastVerdictSummary = truncateRunes(lastVerdictSummary, 2000)

	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		row := tx.QueryRowContext(ctx, `SELECT `+reviewGateSelectColumns+` FROM task_review_gates WHERE worker_task_id = ?`, workerTaskID)
		gate, err := scanReviewGateRow(row)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if gate.State != fromState || strings.TrimSpace(gate.ArbiterTaskID) != "" {
			return nil
		}
		if fromState == "revising" && !reviewGateMatchesWorkerAttempt(gate, finishedAttemptID) {
			return nil
		}
		if fromState == "in_review" {
			matched, mErr := reviewGateMatchesReviewerAttemptTx(ctx, tx, gate, finishedAttemptID)
			if mErr != nil || !matched {
				return mErr
			}
		}

		nextDispute := gate.DisputeSummary
		if disputeSummary != "" {
			nextDispute = disputeSummary
		}
		nextVerdict := gate.LastVerdictSummary
		if lastVerdictSummary != "" {
			nextVerdict = lastVerdictSummary
		}

		res, err := tx.ExecContext(ctx, `
			UPDATE task_review_gates
			SET state = 'arbitrating', pending_step = 'spawn_arbiter',
			    revise_input_id = '', revise_attempt_id = '',
			    dispute_summary = ?, last_verdict_summary = ?, updated_at = ?
			WHERE worker_task_id = ? AND state = ? AND arbiter_task_id = ''
		`, nextDispute, nextVerdict, now, workerTaskID, fromState)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			return nil
		}
		if fromState == "revising" && finishedAttemptID != "" {
			if err := skipChildParentNotificationsForTasksTx(ctx, tx, []string{workerTaskID}, finishedAttemptID, "superseded by disputed worker attempt", now); err != nil {
				return err
			}
		}
		row2 := tx.QueryRowContext(ctx, `SELECT `+reviewGateSelectColumns+` FROM task_review_gates WHERE worker_task_id = ?`, workerTaskID)
		g, err := scanReviewGateRow(row2)
		if err != nil {
			return err
		}
		out = g
		transitioned = true
		return nil
	})
	return out, transitioned, err
}

// CompleteReviewGateArbitration atomically records the 1-shot Arbiter ruling and verdict summary,
// transitions state='arbitrating' -> 'escalated', clears pending_step, and unblocks parent wakeup.
func (s *Store) CompleteReviewGateArbitration(ctx context.Context, workerTaskID, ruling, summary string) (TaskReviewGateRecord, bool, error) {
	var out TaskReviewGateRecord
	var transitioned bool
	now := time.Now().UnixMilli()
	workerTaskID = strings.TrimSpace(workerTaskID)
	ruling = strings.TrimSpace(ruling)
	summary = truncateRunes(summary, 2000)

	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `
			UPDATE task_review_gates
			SET state = 'escalated', pending_step = '',
			    arbiter_ruling = ?, arbiter_verdict_summary = ?, updated_at = ?
			WHERE worker_task_id = ? AND state = 'arbitrating'
		`, ruling, summary, now, workerTaskID)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			return nil
		}
		_ = resetChildTaskNotificationBackoffTx(ctx, tx, workerTaskID)
		row := tx.QueryRowContext(ctx, `SELECT `+reviewGateSelectColumns+` FROM task_review_gates WHERE worker_task_id = ?`, workerTaskID)
		g, err := scanReviewGateRow(row)
		if err != nil {
			return err
		}
		out = g
		transitioned = true
		return nil
	})
	return out, transitioned, err
}

// BindReviewGateReviewer binds reviewerTaskID onto workerTaskID's review gate.
func (s *Store) BindReviewGateReviewer(ctx context.Context, workerTaskID, reviewerTaskID string) error {
	now := time.Now().UnixMilli()
	return s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			UPDATE task_review_gates
			SET reviewer_task_id = ?, updated_at = ?
			WHERE worker_task_id = ?
		`, strings.TrimSpace(reviewerTaskID), now, strings.TrimSpace(workerTaskID))
		return err
	})
}

// ClearReviewGateReviewer clears a stale reviewer_task_id on workerTaskID's review gate
// (for example when a previously bound Reviewer was archived or deleted before the next round).
func (s *Store) ClearReviewGateReviewer(ctx context.Context, workerTaskID string) error {
	now := time.Now().UnixMilli()
	return s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			UPDATE task_review_gates
			SET reviewer_task_id = '', updated_at = ?
			WHERE worker_task_id = ?
		`, now, strings.TrimSpace(workerTaskID))
		return err
	})
}

// MarkReviewGateApproved atomically transitions workerTaskID's review gate from in_review to approved
// AND signals the review:<workerTaskID>=approved WakeGate fact inside the SAME BEGIN IMMEDIATE tx
// (leaving newly-triggered wake_gates with bus_delivered=0 for immediate delivery or crash recovery).
// MarkReviewGateApproved atomically transitions workerTaskID's review gate from in_review to approved
// and records any triggered wake gates inside the same write transaction.
func (s *Store) MarkReviewGateApproved(ctx context.Context, workerTaskID, verdictSummary string) (TaskReviewGateRecord, bool, []WakeGateRecord, error) {
	out, transitioned, triggered, _, err := s.MarkReviewGateApprovedWithEvent(ctx, workerTaskID, verdictSummary)
	return out, transitioned, triggered, err
}

// MarkReviewGateApprovedWithEvent atomically transitions workerTaskID's review gate from in_review to approved,
// signals the review fact for wake gates, and emits a hub bus.state_changed event when wake gates trigger.
func (s *Store) MarkReviewGateApprovedWithEvent(ctx context.Context, workerTaskID, verdictSummary string) (TaskReviewGateRecord, bool, []WakeGateRecord, *protocol.EventRecord, error) {
	return s.MarkReviewGateApprovedForReviewerAttemptWithEvent(ctx, workerTaskID, "", verdictSummary)
}

// MarkReviewGateApprovedForReviewerAttemptWithEvent atomically transitions workerTaskID's review gate
// from in_review to approved ONLY when finishedAttemptID matches the active round's Reviewer attempt.
func (s *Store) MarkReviewGateApprovedForReviewerAttemptWithEvent(
	ctx context.Context,
	workerTaskID, finishedAttemptID, verdictSummary string,
) (TaskReviewGateRecord, bool, []WakeGateRecord, *protocol.EventRecord, error) {
	var out TaskReviewGateRecord
	var transitioned bool
	var triggered []WakeGateRecord
	var busEv *protocol.EventRecord
	now := time.Now().UnixMilli()
	workerTaskID = strings.TrimSpace(workerTaskID)
	finishedAttemptID = strings.TrimSpace(finishedAttemptID)
	verdictSummary = truncateRunes(verdictSummary, 2000)

	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		row0 := tx.QueryRowContext(ctx, `SELECT `+reviewGateSelectColumns+` FROM task_review_gates WHERE worker_task_id = ?`, workerTaskID)
		gate, err := scanReviewGateRow(row0)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		matched, err := reviewGateMatchesReviewerAttemptTx(ctx, tx, gate, finishedAttemptID)
		if err != nil || !matched {
			return err
		}

		res, err := tx.ExecContext(ctx, `
			UPDATE task_review_gates
			SET state = 'approved', pending_step = '', revise_input_id = '', revise_attempt_id = '',
			    last_verdict_summary = ?, updated_at = ?
			WHERE worker_task_id = ? AND state = 'in_review' AND pending_step = ''
		`, verdictSummary, now, workerTaskID)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			return nil
		}
		_ = resetChildTaskNotificationBackoffTx(ctx, tx, workerTaskID)
		_, trig, sigErr := signalWakeGateFactTx(ctx, tx, fmt.Sprintf("review:%s=approved", workerTaskID), verdictSummary, now)
		if sigErr != nil {
			return sigErr
		}
		triggered = trig
		if len(trig) > 0 {
			ev, evErr := insertBusStateChangedTx(ctx, tx, "wake_gates", "signal_fact", map[string]any{
				"fact":  fmt.Sprintf("review:%s=approved", workerTaskID),
				"count": len(trig),
			}, now)
			if evErr != nil {
				return evErr
			}
			evCopy := ev
			busEv = &evCopy
		}

		row := tx.QueryRowContext(ctx, `SELECT `+reviewGateSelectColumns+` FROM task_review_gates WHERE worker_task_id = ?`, workerTaskID)
		g, err := scanReviewGateRow(row)
		if err != nil {
			return err
		}
		out = g
		transitioned = true
		return nil
	})
	return out, transitioned, triggered, busEv, err
}

// MarkReviewGateRevising atomically transitions workerTaskID's review gate from in_review to revising
// and records pending_step='wake_worker_revise' for crash recovery.
func (s *Store) MarkReviewGateRevising(ctx context.Context, workerTaskID, verdictSummary string) (TaskReviewGateRecord, bool, error) {
	return s.MarkReviewGateRevisingForReviewerAttempt(ctx, workerTaskID, "", verdictSummary)
}

// MarkReviewGateRevisingForReviewerAttempt atomically transitions workerTaskID's review gate from
// in_review to revising ONLY when finishedAttemptID matches the active round's Reviewer attempt.
func (s *Store) MarkReviewGateRevisingForReviewerAttempt(ctx context.Context, workerTaskID, finishedAttemptID, verdictSummary string) (TaskReviewGateRecord, bool, error) {
	return s.transitionReviewGateFromInReview(ctx, workerTaskID, finishedAttemptID, "revising", "wake_worker_revise", verdictSummary, false)
}

// MarkReviewGateEscalatedForReviewerAttempt atomically transitions workerTaskID's review gate from
// in_review to escalated ONLY when finishedAttemptID matches the active round's Reviewer attempt.
func (s *Store) MarkReviewGateEscalatedForReviewerAttempt(ctx context.Context, workerTaskID, finishedAttemptID, verdictSummary string) (TaskReviewGateRecord, bool, error) {
	return s.transitionReviewGateFromInReview(ctx, workerTaskID, finishedAttemptID, "escalated", "", verdictSummary, true)
}

func (s *Store) transitionReviewGateFromInReview(
	ctx context.Context,
	workerTaskID, finishedAttemptID, toState, pendingStep, verdictSummary string,
	resetNotifBackoff bool,
) (TaskReviewGateRecord, bool, error) {
	var out TaskReviewGateRecord
	var transitioned bool
	now := time.Now().UnixMilli()
	workerTaskID = strings.TrimSpace(workerTaskID)
	finishedAttemptID = strings.TrimSpace(finishedAttemptID)
	verdictSummary = truncateRunes(verdictSummary, 2000)

	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		row0 := tx.QueryRowContext(ctx, `SELECT `+reviewGateSelectColumns+` FROM task_review_gates WHERE worker_task_id = ?`, workerTaskID)
		gate, err := scanReviewGateRow(row0)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		matched, err := reviewGateMatchesReviewerAttemptTx(ctx, tx, gate, finishedAttemptID)
		if err != nil || !matched {
			return err
		}

		res, err := tx.ExecContext(ctx, `
			UPDATE task_review_gates
			SET state = ?, pending_step = ?, revise_input_id = '', revise_attempt_id = '',
			    last_verdict_summary = ?, updated_at = ?
			WHERE worker_task_id = ? AND state = 'in_review' AND pending_step = ''
		`, toState, pendingStep, verdictSummary, now, workerTaskID)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			return nil
		}
		if resetNotifBackoff {
			_ = resetChildTaskNotificationBackoffTx(ctx, tx, workerTaskID)
		}
		row := tx.QueryRowContext(ctx, `SELECT `+reviewGateSelectColumns+` FROM task_review_gates WHERE worker_task_id = ?`, workerTaskID)
		g, err := scanReviewGateRow(row)
		if err != nil {
			return err
		}
		out = g
		transitioned = true
		return nil
	})
	return out, transitioned, err
}

// MarkReviewGateEscalated atomically transitions workerTaskID's review gate from any active state to escalated.
func (s *Store) MarkReviewGateEscalated(ctx context.Context, workerTaskID, verdictSummary string) (TaskReviewGateRecord, bool, error) {
	return s.transitionReviewGate(ctx, workerTaskID, []string{"active", "in_review", "revising", "arbitrating"}, "escalated", "", verdictSummary, true)
}

func (s *Store) transitionReviewGate(
	ctx context.Context,
	workerTaskID string,
	fromStates []string,
	toState, pendingStep, verdictSummary string,
	resetNotifBackoff bool,
) (TaskReviewGateRecord, bool, error) {
	var out TaskReviewGateRecord
	var transitioned bool
	now := time.Now().UnixMilli()
	workerTaskID = strings.TrimSpace(workerTaskID)
	verdictSummary = truncateRunes(verdictSummary, 2000)

	placeholders := make([]string, len(fromStates))
	args := make([]any, 0, len(fromStates)+5)
	args = append(args, toState, pendingStep, verdictSummary, now, workerTaskID)
	for i, st := range fromStates {
		placeholders[i] = "?"
		args = append(args, st)
	}

	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, fmt.Sprintf(`
			UPDATE task_review_gates
			SET state = ?, pending_step = ?, revise_input_id = '', revise_attempt_id = '', last_verdict_summary = ?, updated_at = ?
			WHERE worker_task_id = ? AND state IN (%s)
		`, strings.Join(placeholders, ",")), args...)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			return nil
		}
		if resetNotifBackoff {
			_ = resetChildTaskNotificationBackoffTx(ctx, tx, workerTaskID)
		}
		row := tx.QueryRowContext(ctx, `SELECT `+reviewGateSelectColumns+` FROM task_review_gates WHERE worker_task_id = ?`, workerTaskID)
		g, err := scanReviewGateRow(row)
		if err != nil {
			return err
		}
		out = g
		transitioned = true
		return nil
	})
	return out, transitioned, err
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

// IdleCloseSettledReviewGateHelperSessions sweeps any unlocked live agent_sessions on idle
// Reviewer/Arbiter helper tasks whose ReviewGate has already settled ('approved', 'escalated',
// or 'cancelled') or whose 1-shot child Arbiter turn has finished/expired (including after
// lease-expiry cancellation where ScanExpiredAttempts ran ahead of Runner cancel receipts).
// Never touches Worker sessions.
func (s *Store) IdleCloseSettledReviewGateHelperSessions(ctx context.Context) ([]AgentSessionRecord, error) {
	now := time.Now().UnixMilli()
	var closed []AgentSessionRecord
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		var txErr error
		closed, txErr = idleCloseAgentSessionsWhereTx(ctx, tx, now, `
			EXISTS (
				SELECT 1 FROM task_review_gates g
				WHERE g.state IN ('approved', 'escalated', 'cancelled')
				  AND (g.reviewer_task_id = s.task_id OR g.arbiter_task_id = s.task_id)
				  AND g.worker_task_id != s.task_id
			)
			OR (t.delegated_role = 'arbiter' AND COALESCE(t.parent_task_id, '') != '')
		`)
		return txErr
	})
	return closed, err
}
