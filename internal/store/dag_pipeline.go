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
				  AND COALESCE(cancel_reason_kind, '') != 'prewarm_release'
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
