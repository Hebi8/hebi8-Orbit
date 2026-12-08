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
	CreatedAt       int64  `json:"created_at"`
	FiredAt         *int64 `json:"fired_at,omitempty"`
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
		var fwd int
		var firedAt sql.NullInt64
		qErr := tx.QueryRowContext(ctx, `
			SELECT edge_id, from_task_id, to_task_id, kind, policy, forward_delivery, payload_json, state, created_at, fired_at
			FROM wakeup_edges
			WHERE from_task_id = ? AND to_task_id = ? AND kind = ? AND state = 'active'
			ORDER BY created_at ASC LIMIT 1
		`, fromTaskID, toTaskID, kind).Scan(
			&out.EdgeID, &out.FromTaskID, &out.ToTaskID, &out.Kind, &out.Policy,
			&fwd, &out.PayloadJSON, &out.State, &out.CreatedAt, &firedAt,
		)
		if qErr == nil {
			out.ForwardDelivery = fwd != 0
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

// TaskHasLockedParentBypassGate reports whether taskID currently has an unfinished review_gate
// ('active', 'in_review', 'revising') or an active outgoing pipeline edge to a downstream child.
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
			WHERE worker_task_id = ? AND state IN ('active', 'in_review', 'revising')
		`, taskID).Scan(&gateCount); err != nil {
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

// FireActiveDelegationEdgesForTask atomically transitions active kind='delegation' wakeup_edges
// originating at taskID to state='fired' and returns the fired edges.
func (s *Store) FireActiveDelegationEdgesForTask(ctx context.Context, taskID string) ([]WakeupEdgeRecord, error) {
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return nil, nil
	}
	now := time.Now().UnixMilli()
	var fired []WakeupEdgeRecord
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			SELECT edge_id, from_task_id, to_task_id, kind, policy, forward_delivery, payload_json, state, created_at
			FROM wakeup_edges
			WHERE from_task_id = ? AND kind = 'delegation' AND state = 'active'
			ORDER BY created_at ASC
		`, taskID)
		if err != nil {
			return err
		}
		for rows.Next() {
			var e WakeupEdgeRecord
			var fwd int
			if err := rows.Scan(&e.EdgeID, &e.FromTaskID, &e.ToTaskID, &e.Kind, &e.Policy, &fwd, &e.PayloadJSON, &e.State, &e.CreatedAt); err != nil {
				rows.Close()
				return err
			}
			e.ForwardDelivery = fwd != 0
			fired = append(fired, e)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()

		for i := range fired {
			if _, err := tx.ExecContext(ctx, `
				UPDATE wakeup_edges SET state = 'fired', fired_at = ?
				WHERE edge_id = ? AND state = 'active'
			`, now, fired[i].EdgeID); err != nil {
				return err
			}
			fired[i].State = "fired"
			v := now
			fired[i].FiredAt = &v
		}
		return nil
	})
	return fired, err
}

// FireActivePipelineEdgesForTask atomically fires active kind='pipeline' edges originating at fromTaskID,
// provided fromTaskID does NOT currently have a locked review_gate ('active'|'in_review'|'revising').
func (s *Store) FireActivePipelineEdgesForTask(ctx context.Context, fromTaskID string) ([]WakeupEdgeRecord, error) {
	fromTaskID = strings.TrimSpace(fromTaskID)
	if fromTaskID == "" {
		return nil, nil
	}
	now := time.Now().UnixMilli()
	var fired []WakeupEdgeRecord
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		var lockedGates int
		if err := tx.QueryRowContext(ctx, `
			SELECT COUNT(*) FROM task_review_gates
			WHERE worker_task_id = ? AND state IN ('active', 'in_review', 'revising')
		`, fromTaskID).Scan(&lockedGates); err != nil {
			return err
		}
		if lockedGates > 0 {
			return nil
		}

		rows, err := tx.QueryContext(ctx, `
			SELECT edge_id, from_task_id, to_task_id, kind, policy, forward_delivery, payload_json, state, created_at
			FROM wakeup_edges
			WHERE from_task_id = ? AND kind = 'pipeline' AND state = 'active'
			ORDER BY created_at ASC
		`, fromTaskID)
		if err != nil {
			return err
		}
		for rows.Next() {
			var e WakeupEdgeRecord
			var fwd int
			if err := rows.Scan(&e.EdgeID, &e.FromTaskID, &e.ToTaskID, &e.Kind, &e.Policy, &fwd, &e.PayloadJSON, &e.State, &e.CreatedAt); err != nil {
				rows.Close()
				return err
			}
			e.ForwardDelivery = fwd != 0
			fired = append(fired, e)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()

		for i := range fired {
			if _, err := tx.ExecContext(ctx, `
				UPDATE wakeup_edges SET state = 'fired', fired_at = ?
				WHERE edge_id = ? AND state = 'active'
			`, now, fired[i].EdgeID); err != nil {
				return err
			}
			fired[i].State = "fired"
			v := now
			fired[i].FiredAt = &v
		}
		return nil
	})
	return fired, err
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
		queue := []string{failedTaskID}
		visited := map[string]bool{failedTaskID: true}

		for len(queue) > 0 {
			curr := queue[0]
			queue = queue[1:]

			rows, err := tx.QueryContext(ctx, `
				SELECT edge_id, to_task_id
				FROM wakeup_edges
				WHERE from_task_id = ? AND kind = 'pipeline' AND state = 'active'
			`, curr)
			if err != nil {
				return err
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
					return err
				}
				targets = append(targets, et)
			}
			if err := rows.Err(); err != nil {
				rows.Close()
				return err
			}
			rows.Close()

			for _, et := range targets {
				if _, err := tx.ExecContext(ctx, `
					UPDATE wakeup_edges SET state = 'cancelled', fired_at = ?
					WHERE edge_id = ? AND state = 'active'
				`, now, et.edgeID); err != nil {
					return err
				}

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
						SET state = 'cancelled', waiting_reason = ?, version = version + 1, updated_at = ?
						WHERE task_id = ? AND state = 'queued' AND active_attempt_id IS NULL
					`, reason, now, et.toID); err != nil {
						return err
					}
					ev, err := insertEventTx(ctx, tx, eventInsert{
						StreamID:   "task:" + et.toID,
						ProjectID:  projectID,
						TaskID:     et.toID,
						ActorKind:  protocol.ActorSystem,
						ActorID:    "pipeline:" + failedTaskID,
						Kind:       protocol.EventTaskCancelled,
						Visibility: protocol.VisibilityTimeline,
						Payload: map[string]any{
							"reason":            reason,
							"predecessorTaskId": failedTaskID,
						},
						CreatedAt: now,
					})
					if err != nil {
						return err
					}
					events = append(events, ev)
					cancelledIDs = append(cancelledIDs, et.toID)
				}

				if !visited[et.toID] {
					visited[et.toID] = true
					queue = append(queue, et.toID)
				}
			}
		}
		return nil
	})
	return cancelledIDs, events, err
}

// StartQueuedPipelineChildParams configures starting a queued downstream pipeline child task.
type StartQueuedPipelineChildParams struct {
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
// no active attempt and no prior attempts.
func (s *Store) StartQueuedPipelineChild(ctx context.Context, p StartQueuedPipelineChildParams) (StartQueuedPipelineChildResult, error) {
	var res StartQueuedPipelineChildResult
	now := time.Now().UnixMilli()
	if p.LeaseTTLMs <= 0 {
		p.LeaseTTLMs = 45000
	}
	if p.ActorID == "" {
		p.ActorID = "pipeline"
	}

	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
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
				return fmt.Errorf("%w: task %s", ErrNotFound, p.TaskID)
			}
			return err
		}
		if archivedAt.Valid || stateStr != string(protocol.TaskStateQueued) || (activeAtt.Valid && activeAtt.String != "") {
			return nil
		}
		var existingAtts int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM attempts WHERE task_id = ?`, p.TaskID).Scan(&existingAtts); err != nil {
			return err
		}
		if existingAtts > 0 {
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
		for rows.Next() {
			var taskID, taskState, activeAttID, lastAttState, gateState string
			var activePipeOut int
			if err := rows.Scan(&taskID, &taskState, &activeAttID, &lastAttState, &gateState, &activePipeOut); err != nil {
				rows.Close()
				return err
			}
			eval.TotalCount++

			isFailedOrEscalated := taskState == string(protocol.TaskStateFailed) ||
				lastAttState == string(protocol.AttemptFailed) ||
				lastAttState == string(protocol.AttemptNeedsVerification) ||
				lastAttState == string(protocol.AttemptExpired) ||
				gateState == "escalated"
			if isFailedOrEscalated {
				eval.ShortCircuit = true
			}

			gateLocked := gateState == "active" || gateState == "in_review" || gateState == "revising"
			pipeLocked := activePipeOut > 0
			if gateLocked || pipeLocked {
				lockedTasks[taskID] = true
			}

			inFlight := activeAttID != "" ||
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
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()

		eval.Ready = eval.ShortCircuit || eval.InFlightCount == 0
		if !eval.Ready {
			return nil
		}

		// Collect all pending notifications belonging to this barrier group whose child task
		// is not currently held by a locked review_gate or active outgoing pipeline edge.
		nRows, err := tx.QueryContext(ctx, `
			SELECT c.notif_seq, c.child_attempt_id, c.child_task_id, c.parent_task_id,
			       c.child_state, c.status, c.retry_count, c.next_retry_at,
			       COALESCE(c.last_error, ''), c.created_at
			FROM child_parent_notifications c
			JOIN tasks t ON t.task_id = c.child_task_id
			WHERE c.parent_task_id = ?
			  AND c.status = 'pending'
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
				&n.LastError, &n.CreatedAt,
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
	WorkerTaskID       string           `json:"worker_task_id"`
	ParentTaskID       string           `json:"parent_task_id"`
	ReviewerTaskID     string           `json:"reviewer_task_id,omitempty"`
	Adapter            protocol.Adapter `json:"adapter"`
	DesiredConfigJSON  string           `json:"desired_config_json"`
	Rubric             string           `json:"rubric,omitempty"`
	MaxRounds          int              `json:"max_rounds"`
	CurrentRound       int              `json:"current_round"`
	State              string           `json:"state"`
	LastVerdictSummary string           `json:"last_verdict_summary,omitempty"`
	UpdatedAt          int64            `json:"updated_at"`
}

func scanReviewGateRow(scanner interface{ Scan(...any) error }) (TaskReviewGateRecord, error) {
	var g TaskReviewGateRecord
	var adp string
	err := scanner.Scan(
		&g.WorkerTaskID, &g.ParentTaskID, &g.ReviewerTaskID, &adp,
		&g.DesiredConfigJSON, &g.Rubric, &g.MaxRounds, &g.CurrentRound,
		&g.State, &g.LastVerdictSummary, &g.UpdatedAt,
	)
	if err != nil {
		return g, err
	}
	g.Adapter = protocol.Adapter(adp)
	return g, nil
}

// GetReviewGateByWorker loads the review gate attached to workerTaskID (if any).
func (s *Store) GetReviewGateByWorker(ctx context.Context, workerTaskID string) (TaskReviewGateRecord, bool, error) {
	var out TaskReviewGateRecord
	var found bool
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		row := tx.QueryRowContext(ctx, `
			SELECT worker_task_id, parent_task_id, reviewer_task_id, adapter,
			       desired_config_json, rubric, max_rounds, current_round,
			       state, last_verdict_summary, updated_at
			FROM task_review_gates
			WHERE worker_task_id = ?
		`, strings.TrimSpace(workerTaskID))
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
		row := tx.QueryRowContext(ctx, `
			SELECT worker_task_id, parent_task_id, reviewer_task_id, adapter,
			       desired_config_json, rubric, max_rounds, current_round,
			       state, last_verdict_summary, updated_at
			FROM task_review_gates
			WHERE reviewer_task_id = ?
			LIMIT 1
		`, reviewerTaskID)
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

// BeginReviewGateRound atomically transitions a worker's review gate from active/revising to in_review
// and increments current_round. Returns (gate, transitioned, err).
func (s *Store) BeginReviewGateRound(ctx context.Context, workerTaskID string) (TaskReviewGateRecord, bool, error) {
	var out TaskReviewGateRecord
	var transitioned bool
	now := time.Now().UnixMilli()
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `
			UPDATE task_review_gates
			SET state = 'in_review', current_round = current_round + 1, updated_at = ?
			WHERE worker_task_id = ? AND state IN ('active', 'revising')
		`, now, strings.TrimSpace(workerTaskID))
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
		row := tx.QueryRowContext(ctx, `
			SELECT worker_task_id, parent_task_id, reviewer_task_id, adapter,
			       desired_config_json, rubric, max_rounds, current_round,
			       state, last_verdict_summary, updated_at
			FROM task_review_gates WHERE worker_task_id = ?
		`, strings.TrimSpace(workerTaskID))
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

// MarkReviewGateApproved atomically transitions workerTaskID's review gate from in_review to approved.
func (s *Store) MarkReviewGateApproved(ctx context.Context, workerTaskID, verdictSummary string) (TaskReviewGateRecord, bool, error) {
	return s.transitionReviewGate(ctx, workerTaskID, []string{"in_review"}, "approved", verdictSummary)
}

// MarkReviewGateRevising atomically transitions workerTaskID's review gate from in_review to revising.
func (s *Store) MarkReviewGateRevising(ctx context.Context, workerTaskID, verdictSummary string) (TaskReviewGateRecord, bool, error) {
	return s.transitionReviewGate(ctx, workerTaskID, []string{"in_review"}, "revising", verdictSummary)
}

// MarkReviewGateEscalated atomically transitions workerTaskID's review gate from any active state to escalated.
func (s *Store) MarkReviewGateEscalated(ctx context.Context, workerTaskID, verdictSummary string) (TaskReviewGateRecord, bool, error) {
	return s.transitionReviewGate(ctx, workerTaskID, []string{"active", "in_review", "revising"}, "escalated", verdictSummary)
}

func (s *Store) transitionReviewGate(ctx context.Context, workerTaskID string, fromStates []string, toState, verdictSummary string) (TaskReviewGateRecord, bool, error) {
	var out TaskReviewGateRecord
	var transitioned bool
	now := time.Now().UnixMilli()
	workerTaskID = strings.TrimSpace(workerTaskID)
	verdictSummary = truncateRunes(verdictSummary, 2000)

	placeholders := make([]string, len(fromStates))
	args := make([]any, 0, len(fromStates)+4)
	args = append(args, toState, verdictSummary, now, workerTaskID)
	for i, st := range fromStates {
		placeholders[i] = "?"
		args = append(args, st)
	}

	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, fmt.Sprintf(`
			UPDATE task_review_gates
			SET state = ?, last_verdict_summary = ?, updated_at = ?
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
		row := tx.QueryRowContext(ctx, `
			SELECT worker_task_id, parent_task_id, reviewer_task_id, adapter,
			       desired_config_json, rubric, max_rounds, current_round,
			       state, last_verdict_summary, updated_at
			FROM task_review_gates WHERE worker_task_id = ?
		`, workerTaskID)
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
