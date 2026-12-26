package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"os"
	"strings"
	"time"
)

func collectTaskTreeIDsTx(ctx context.Context, tx *sql.Tx, rootTaskID string) ([]string, error) {
	seen := map[string]bool{rootTaskID: true}
	order := []string{rootTaskID}
	for i := 0; i < len(order); i++ {
		cur := order[i]
		rows, err := tx.QueryContext(ctx, `SELECT task_id FROM tasks WHERE parent_task_id = ?`, cur)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var cid string
			if err := rows.Scan(&cid); err != nil {
				rows.Close()
				return nil, err
			}
			if !seen[cid] {
				seen[cid] = true
				order = append(order, cid)
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
	}
	return order, nil
}

func sqlPlaceholders(n int) string {
	if n <= 0 {
		return ""
	}
	return strings.Repeat("?,", n-1) + "?"
}

func toAnySlice(ss []string) []any {
	out := make([]any, len(ss))
	for i, s := range ss {
		out[i] = s
	}
	return out
}

func isHebi8MainTaskInTreeTx(ctx context.Context, tx *sql.Tx, allIDs []string) (bool, error) {
	var rawSetting string
	err := tx.QueryRowContext(ctx, `SELECT value_json FROM hub_settings WHERE key = ?`, hebi8MainTaskSettingKey).Scan(&rawSetting)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var doc struct {
		TaskID string `json:"taskId"`
	}
	if json.Unmarshal([]byte(rawSetting), &doc) != nil {
		return false, nil
	}
	mainID := strings.TrimSpace(doc.TaskID)
	if mainID == "" {
		return false, nil
	}
	for _, id := range allIDs {
		if id == mainID {
			return true, nil
		}
	}
	return false, nil
}

// ErrProtectedTask aliases ErrForbidden for protected task guard checks (e.g. Hebi8 main task).
var ErrProtectedTask = ErrForbidden

func checkTaskTreeProtectedTx(ctx context.Context, tx *sql.Tx, taskID, projectID string) error {
	allIDs, err := collectTaskTreeIDsTx(ctx, tx, taskID)
	if err != nil {
		return err
	}
	if isMain, mErr := isHebi8MainTaskInTreeTx(ctx, tx, allIDs); mErr != nil {
		return mErr
	} else if isMain {
		return fmt.Errorf("%w: cannot archive the Hebi8 main conversation", ErrProtectedTask)
	}
	if projectID == protocol.PAProjectID {
		ph := sqlPlaceholders(len(allIDs))
		idArgs := toAnySlice(allIDs)
		var otherActivePA int
		if err := tx.QueryRowContext(ctx,
			fmt.Sprintf(`SELECT COUNT(*) FROM tasks WHERE project_id = ? AND archived_at IS NULL AND (parent_task_id IS NULL OR parent_task_id = '') AND task_id NOT IN (%s)`, ph),
			append([]any{protocol.PAProjectID}, idArgs...)...,
		).Scan(&otherActivePA); err != nil {
			return err
		}
		if otherActivePA == 0 {
			return fmt.Errorf("%w: cannot archive the only active Hebi8 conversation", ErrProtectedTask)
		}
	}
	return nil
}

// CheckTaskTreeProtected verifies whether taskID (or any subtask in its tree) is a protected
// Hebi8 main conversation or the sole active _pa conversation.
func (s *Store) CheckTaskTreeProtected(ctx context.Context, taskID string) error {
	return s.WithReadTx(ctx, func(tx *sql.Tx) error {
		var projectID string
		if err := tx.QueryRowContext(ctx, `SELECT project_id FROM tasks WHERE task_id = ?`, taskID).Scan(&projectID); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("%w: task %s", ErrNotFound, taskID)
			}
			return err
		}
		return checkTaskTreeProtectedTx(ctx, tx, taskID, projectID)
	})
}

// CancelActiveAttemptIfArchivable atomically checks task-tree protection (e.g. Hebi8 main task)
// and cancels/requests cancel on the task's active attempt inside ONE BEGIN IMMEDIATE write tx,
// eliminating TOCTOU races between main-task selection and archive-with-cancel.
func (s *Store) CancelActiveAttemptIfArchivable(ctx context.Context, taskID, actorID, reason string) (CancelTaskResult, error) {
	var res CancelTaskResult
	now := time.Now().UnixMilli()
	if actorID == "" {
		actorID = "human"
	}

	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		var projectID string
		var activeAttID sql.NullString
		err := tx.QueryRowContext(ctx, `SELECT project_id, active_attempt_id FROM tasks WHERE task_id = ?`, taskID).Scan(&projectID, &activeAttID)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: task %s", ErrNotFound, taskID)
		}
		if err != nil {
			return err
		}
		if err := checkTaskTreeProtectedTx(ctx, tx, taskID, projectID); err != nil {
			return err
		}
		if !activeAttID.Valid || activeAttID.String == "" {
			return fmt.Errorf("%w: task %s has no active attempt", ErrConflict, taskID)
		}

		att, err := loadAttemptRecordTx(ctx, tx, activeAttID.String)
		if err != nil {
			return err
		}
		res.Attempt = att

		// Only cancel immediately without runner confirmation when the leased attempt
		// has NEVER been dispatched to any runner_instance_id.
		neverDispatched := att.State == protocol.AttemptLeased && att.RunnerInstanceID == ""
		if !neverDispatched {
			if _, err := tx.ExecContext(ctx, `
				UPDATE attempts
				SET cancel_requested = 1,
				    cancel_reason_kind = 'human',
				    steer_input_id = NULL
				WHERE attempt_id = ?
			`, att.AttemptID); err != nil {
				return err
			}
			if err := recordRolloverCancelIntentTx(ctx, tx, taskID, att, "human", "", now); err != nil {
				return err
			}
			res.Attempt.CancelRequested = true
			res.Attempt.CancelReasonKind = "human"
			res.Attempt.SteerInputID = ""
			res.NeedsRunnerSend = true
		} else {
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
			affected, _, err := cancelAttemptWithAffectedTx(ctx, tx, att, actorID, reason, now, &res.Events)
			if err != nil {
				return err
			}
			res.AffectedTaskIDs = affected
			res.CancelledNow = true
			res.NeedsRunnerSend = false
		}
		return nil
	})
	return res, err
}

// ArchiveTask archives a task and its direct/descendant subtasks in one transaction,
// dismissing open inbox items, deactivating ryugi_bindings, and emitting task.archived.
// Returns ErrTaskActive if the task or any subtask currently has an active attempt.
func (s *Store) ArchiveTask(ctx context.Context, taskID, actorID string) (protocol.TaskSummary, *protocol.EventRecord, error) {
	task, _, events, err := s.ArchiveTaskWithTree(ctx, taskID, actorID)
	var ev *protocol.EventRecord
	if len(events) > 0 {
		e := events[0]
		ev = &e
	}
	return task, ev, err
}

// ArchiveTaskWithTree archives a task and its entire descendant tree in one transaction,
// closing unfinished review gates, cascading downstream queued pipeline siblings, skipping
// stale pending parent notifications, and returning all affected task IDs and events.
func (s *Store) ArchiveTaskWithTree(ctx context.Context, taskID, actorID string) (protocol.TaskSummary, []string, []protocol.EventRecord, error) {
	var out protocol.TaskSummary
	var affectedIDs []string
	var events []protocol.EventRecord
	now := time.Now().UnixMilli()
	if actorID == "" {
		actorID = "human"
	}

	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		var projectID string
		var activeAtt sql.NullString
		err := tx.QueryRowContext(ctx, `SELECT project_id, active_attempt_id FROM tasks WHERE task_id = ?`, taskID).Scan(&projectID, &activeAtt)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: task %s", ErrNotFound, taskID)
		}
		if err != nil {
			return err
		}

		allIDs, err := collectTaskTreeIDsTx(ctx, tx, taskID)
		if err != nil {
			return err
		}
		ph := sqlPlaceholders(len(allIDs))
		idArgs := toAnySlice(allIDs)

		// Reject if target task or any subtask has an active attempt.
		var activeCount int
		if err := tx.QueryRowContext(ctx,
			fmt.Sprintf(`SELECT COUNT(*) FROM tasks WHERE task_id IN (%s) AND active_attempt_id IS NOT NULL AND active_attempt_id != ''`, ph),
			idArgs...,
		).Scan(&activeCount); err != nil {
			return err
		}
		if activeCount > 0 {
			return fmt.Errorf("%w: task %s has an active attempt", ErrTaskActive, taskID)
		}

		// Protect the unique Hebi8 main conversation (hebi8_main_task_id) and sole active _pa conversation from accidental archive.
		if isMain, mErr := isHebi8MainTaskInTreeTx(ctx, tx, allIDs); mErr != nil {
			return mErr
		} else if isMain {
			return fmt.Errorf("%w: cannot archive the Hebi8 main conversation", ErrForbidden)
		}
		if projectID == protocol.PAProjectID {
			var otherActivePA int
			if err := tx.QueryRowContext(ctx,
				fmt.Sprintf(`SELECT COUNT(*) FROM tasks WHERE project_id = ? AND archived_at IS NULL AND (parent_task_id IS NULL OR parent_task_id = '') AND task_id NOT IN (%s)`, ph),
				append([]any{protocol.PAProjectID}, idArgs...)...,
			).Scan(&otherActivePA); err != nil {
				return err
			}
			if otherActivePA == 0 {
				return fmt.Errorf("%w: cannot archive the only active Hebi8 conversation", ErrForbidden)
			}
		}

		if _, err := tx.ExecContext(ctx,
			fmt.Sprintf(`UPDATE tasks SET archived_at = COALESCE(archived_at, ?), version = version + 1 WHERE task_id IN (%s)`, ph),
			append([]any{now}, idArgs...)...,
		); err != nil {
			return fmt.Errorf("archive tasks: %w", err)
		}

		// Permanently close any provisional passive lease expiries before archive dismantles DAG/review edges,
		// preventing a later Unarchive from re-opening recovery against cancelled orchestration.
		if _, err := tx.ExecContext(ctx,
			fmt.Sprintf(`UPDATE attempts SET error_code = 'RUNNER_LEASE_LOST', wave2_settled = 1 WHERE task_id IN (%s) AND state = 'expired' AND error_code = ?`, ph),
			append(append([]any(nil), idArgs...), provisionalExpiredErrorCode)...,
		); err != nil {
			return fmt.Errorf("finalize provisional expired attempts on archive: %w", err)
		}

		// If archiving an unstarted queued pipeline task whose active incoming pipeline edge will be
		// cancelled below, atomically transition it to 'cancelled' (preserving updated_at) so a later
		// Unarchive cannot leave a zombie queued task with no incoming edge wedging parent Barriers.
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`
			UPDATE tasks
			SET state = 'cancelled',
			    waiting_reason = COALESCE(NULLIF(waiting_reason, ''), 'archived before pipeline start'),
			    pending_queue_drain = 0,
			    pending_steer_input_id = NULL
			WHERE task_id IN (%s)
			  AND state = 'queued'
			  AND (active_attempt_id IS NULL OR active_attempt_id = '')
			  AND NOT EXISTS (SELECT 1 FROM attempts a WHERE a.task_id = tasks.task_id)
			  AND EXISTS (
				SELECT 1 FROM wakeup_edges e
				WHERE e.to_task_id = tasks.task_id AND e.kind = 'pipeline' AND e.state = 'active'
			  )
		`, ph), idArgs...); err != nil {
			return fmt.Errorf("cancel unstarted queued pipeline tasks on archive: %w", err)
		}

		if _, err := tx.ExecContext(ctx,
			fmt.Sprintf(`UPDATE inbox_items SET state = 'dismissed', resolved_at = ?, updated_at = ? WHERE task_id IN (%s) AND state = 'open'`, ph),
			append([]any{now, now}, idArgs...)...,
		); err != nil {
			return fmt.Errorf("dismiss task inbox_items: %w", err)
		}

		if _, err := tx.ExecContext(ctx,
			fmt.Sprintf(`UPDATE ryugi_bindings SET active = 0, updated_at = ? WHERE task_id IN (%s) AND active = 1`, ph),
			append([]any{now}, idArgs...)...,
		); err != nil {
			return fmt.Errorf("deactivate ryugi_bindings: %w", err)
		}

		if _, err := tx.ExecContext(ctx,
			fmt.Sprintf(`UPDATE human_participated_tasks SET active = 0 WHERE task_id IN (%s)`, ph),
			idArgs...,
		); err != nil {
			return fmt.Errorf("deactivate human_participated_tasks: %w", err)
		}

		escalatedWorkers, err := closeReviewGatesOnTasksRemovedTx(ctx, tx, allIDs, true, "task archived", now)
		if err != nil {
			return fmt.Errorf("settle review gates on archive: %w", err)
		}
		cascadeSeeds := append(append([]string(nil), allIDs...), escalatedWorkers...)
		cascadedIDs, cascadeEvs, err := cancelDownstreamPipelineTasksTx(
			ctx, tx, cascadeSeeds, taskID,
			fmt.Sprintf("predecessor task %s archived", taskID), now, false,
		)
		if err != nil {
			return fmt.Errorf("cascade pipeline on archive: %w", err)
		}
		edgeFilterArgs := append(append([]any(nil), idArgs...), idArgs...)
		if err := decrementActivePipelineEdgeRefsTx(ctx, tx, fmt.Sprintf(`from_task_id IN (%s) OR to_task_id IN (%s)`, ph, ph), edgeFilterArgs...); err != nil {
			return fmt.Errorf("decrement pipeline attachment refs on archive: %w", err)
		}
		edgeArgs := make([]any, 0, len(allIDs)*2+1)
		edgeArgs = append(edgeArgs, now)
		edgeArgs = append(edgeArgs, idArgs...)
		edgeArgs = append(edgeArgs, idArgs...)
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`
			UPDATE wakeup_edges SET state = 'cancelled', fired_at = ?
			WHERE state = 'active' AND (from_task_id IN (%s) OR to_task_id IN (%s))
		`, ph, ph), edgeArgs...); err != nil {
			return fmt.Errorf("cancel wakeup_edges on archive: %w", err)
		}
		if err := skipChildParentNotificationsForArchivedTasksTx(ctx, tx, allIDs, "task archived", now); err != nil {
			return fmt.Errorf("skip child_parent_notifications on archive: %w", err)
		}
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`DELETE FROM task_reaction_actions WHERE task_id IN (%s) AND event_id = ''`, ph), idArgs...); err != nil {
			return fmt.Errorf("purge unsettled task_reaction_actions on archive: %w", err)
		}

		affectedIDs = dedupeStrings(append(cascadeSeeds, cascadedIDs...))

		ev, err := insertEventTx(ctx, tx, eventInsert{
			StreamID:   "task:" + taskID,
			ProjectID:  projectID,
			TaskID:     taskID,
			ActorKind:  protocol.ActorHuman,
			ActorID:    actorID,
			Kind:       protocol.EventTaskArchived,
			Visibility: protocol.VisibilityTimeline,
			Payload: map[string]any{
				"taskId":     taskID,
				"projectId":  projectID,
				"archivedAt": now,
			},
			CreatedAt: now,
		})
		if err != nil {
			return err
		}
		events = append([]protocol.EventRecord{ev}, cascadeEvs...)

		task, err := loadTaskSummaryTx(ctx, tx, taskID)
		if err != nil {
			return err
		}
		out = task
		return nil
	})
	return out, affectedIDs, events, err
}

// UnarchiveTask restores an archived task and its subtasks, reactivating ryugi_bindings
// whose frozen_project_dir still exists on disk, and emits task.unarchived.
func (s *Store) UnarchiveTask(ctx context.Context, taskID, actorID string) (protocol.TaskSummary, *protocol.EventRecord, error) {
	task, _, ev, err := s.UnarchiveTaskWithTree(ctx, taskID, actorID)
	return task, ev, err
}

// UnarchiveTaskWithTree restores an archived task and its entire descendant tree in one transaction,
// also returning all affected task IDs for downstream sidecar sync.
func (s *Store) UnarchiveTaskWithTree(ctx context.Context, taskID, actorID string) (protocol.TaskSummary, []string, *protocol.EventRecord, error) {
	var out protocol.TaskSummary
	var affectedIDs []string
	var emitted *protocol.EventRecord
	now := time.Now().UnixMilli()
	if actorID == "" {
		actorID = "human"
	}

	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		var projectID string
		if err := tx.QueryRowContext(ctx, `SELECT project_id FROM tasks WHERE task_id = ?`, taskID).Scan(&projectID); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("%w: task %s", ErrNotFound, taskID)
			}
			return err
		}

		allIDs, err := collectTaskTreeIDsTx(ctx, tx, taskID)
		if err != nil {
			return err
		}
		affectedIDs = allIDs
		ph := sqlPlaceholders(len(allIDs))
		idArgs := toAnySlice(allIDs)

		if _, err := tx.ExecContext(ctx,
			fmt.Sprintf(`UPDATE tasks SET archived_at = NULL, version = version + 1 WHERE task_id IN (%s)`, ph),
			idArgs...,
		); err != nil {
			return fmt.Errorf("unarchive tasks: %w", err)
		}
		if _, err := tx.ExecContext(ctx,
			fmt.Sprintf(`UPDATE human_participated_tasks SET active = 1 WHERE task_id IN (%s)`, ph),
			idArgs...,
		); err != nil {
			return fmt.Errorf("reactivate human_participated_tasks: %w", err)
		}

		// Reactivate ryugi_bindings whose frozen directory still exists on disk.
		bRows, err := tx.QueryContext(ctx,
			fmt.Sprintf(`SELECT binding_id, frozen_project_dir FROM ryugi_bindings WHERE task_id IN (%s) AND active = 0`, ph),
			idArgs...,
		)
		if err != nil {
			return fmt.Errorf("query ryugi_bindings for unarchive: %w", err)
		}
		var reactivateIDs []string
		for bRows.Next() {
			var bid, dir string
			if err := bRows.Scan(&bid, &dir); err != nil {
				bRows.Close()
				return err
			}
			if strings.TrimSpace(dir) != "" {
				if info, sErr := os.Stat(dir); sErr == nil && info.IsDir() {
					reactivateIDs = append(reactivateIDs, bid)
				}
			}
		}
		if err := bRows.Err(); err != nil {
			bRows.Close()
			return err
		}
		bRows.Close()

		for _, bid := range reactivateIDs {
			if _, err := tx.ExecContext(ctx, `UPDATE ryugi_bindings SET active = 1, updated_at = ? WHERE binding_id = ?`, now, bid); err != nil {
				return fmt.Errorf("reactivate ryugi_binding %s: %w", bid, err)
			}
		}

		ev, err := insertEventTx(ctx, tx, eventInsert{
			StreamID:   "task:" + taskID,
			ProjectID:  projectID,
			TaskID:     taskID,
			ActorKind:  protocol.ActorHuman,
			ActorID:    actorID,
			Kind:       protocol.EventTaskUnarchived,
			Visibility: protocol.VisibilityTimeline,
			Payload: map[string]any{
				"taskId":    taskID,
				"projectId": projectID,
			},
			CreatedAt: now,
		})
		if err != nil {
			return err
		}
		emitted = &ev

		task, err := loadTaskSummaryTx(ctx, tx, taskID)
		if err != nil {
			return err
		}
		out = task
		return nil
	})
	return out, affectedIDs, emitted, err
}

// DeleteTask permanently deletes a task and all its subtasks across all 12 dependent child tables
// in strict reverse FK order inside a single write transaction. Returns the owning projectID,
// a deduplicated list of deleted deliveryIDs (so Hub cleans up only under its own dataDir/deliveries/),
// and the emitted task.deleted event. Symmetrically decrements delivery_blobs.ref_count for removed deliveries.
func (s *Store) DeleteTask(ctx context.Context, taskID, actorID string) (string, []string, *protocol.EventRecord, error) {
	projID, dlvIDs, _, _, events, err := s.DeleteTaskWithTree(ctx, taskID, actorID)
	var ev *protocol.EventRecord
	if len(events) > 0 {
		e := events[0]
		ev = &e
	}
	return projID, dlvIDs, ev, err
}

// DeleteTaskWithTree permanently deletes a task and its descendant tree in one transaction,
// settling paired review gates, cascading downstream queued pipeline siblings, cancelling
// armed wake_gates targeting deleted tasks, and returning all deleted/cascaded IDs and events.
func (s *Store) DeleteTaskWithTree(ctx context.Context, taskID, actorID string) (string, []string, []string, []string, []protocol.EventRecord, error) {
	var projectID string
	var deliveryIDs []string
	var deletedIDs []string
	var cascadedIDs []string
	var events []protocol.EventRecord
	now := time.Now().UnixMilli()
	if actorID == "" {
		actorID = "human"
	}

	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		if err := tx.QueryRowContext(ctx, `SELECT project_id FROM tasks WHERE task_id = ?`, taskID).Scan(&projectID); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("%w: task %s", ErrNotFound, taskID)
			}
			return err
		}

		allIDs, err := collectTaskTreeIDsTx(ctx, tx, taskID)
		if err != nil {
			return err
		}
		deletedIDs = allIDs
		ph := sqlPlaceholders(len(allIDs))
		idArgs := toAnySlice(allIDs)

		// Reject if any task in the tree has an active attempt.
		var activeCount int
		if err := tx.QueryRowContext(ctx,
			fmt.Sprintf(`SELECT COUNT(*) FROM tasks WHERE task_id IN (%s) AND active_attempt_id IS NOT NULL AND active_attempt_id != ''`, ph),
			idArgs...,
		).Scan(&activeCount); err != nil {
			return err
		}
		if activeCount > 0 {
			return fmt.Errorf("%w: task %s has an active attempt", ErrTaskActive, taskID)
		}
		var activeAttRows int
		if err := tx.QueryRowContext(ctx,
			fmt.Sprintf(`SELECT COUNT(*) FROM attempts WHERE task_id IN (%s) AND state IN (%s)`, ph, protocol.SQLInClause(protocol.ActiveAttemptStates)),
			idArgs...,
		).Scan(&activeAttRows); err != nil {
			return err
		}
		if activeAttRows > 0 {
			return fmt.Errorf("%w: task %s has an active attempt", ErrTaskActive, taskID)
		}

		// Protect the unique Hebi8 main conversation (hebi8_main_task_id) and sole _pa conversation from deletion.
		if isMain, mErr := isHebi8MainTaskInTreeTx(ctx, tx, allIDs); mErr != nil {
			return mErr
		} else if isMain {
			return fmt.Errorf("%w: cannot delete the Hebi8 main conversation", ErrForbidden)
		}
		if projectID == protocol.PAProjectID {
			var otherPA int
			if err := tx.QueryRowContext(ctx,
				fmt.Sprintf(`SELECT COUNT(*) FROM tasks WHERE project_id = ? AND (parent_task_id IS NULL OR parent_task_id = '') AND task_id NOT IN (%s)`, ph),
				append([]any{protocol.PAProjectID}, idArgs...)...,
			).Scan(&otherPA); err != nil {
				return err
			}
			if otherPA == 0 {
				return fmt.Errorf("%w: cannot delete the only Hebi8 conversation", ErrForbidden)
			}
		}

		// Collect deleted delivery IDs (for safe Hub-side dataDir/deliveries/<deliveryId> cleanup)
		// and symmetrically decrement delivery_blobs.ref_count once per distinct sha256 per delivery.
		seenDlvs := map[string]bool{}
		blobDecCounts := map[string]int{}
		dlvRows, err := tx.QueryContext(ctx, fmt.Sprintf(`SELECT delivery_id, manifest_json FROM deliveries WHERE task_id IN (%s)`, ph), idArgs...)
		if err != nil {
			return fmt.Errorf("query deliveries for delete: %w", err)
		}
		for dlvRows.Next() {
			var dlvID, manifestJSON string
			if err := dlvRows.Scan(&dlvID, &manifestJSON); err != nil {
				dlvRows.Close()
				return err
			}
			dlvID = strings.TrimSpace(dlvID)
			if dlvID != "" && !seenDlvs[dlvID] {
				seenDlvs[dlvID] = true
				deliveryIDs = append(deliveryIDs, dlvID)
			}
			if strings.TrimSpace(manifestJSON) != "" {
				var man protocol.DeliveryManifest
				if json.Unmarshal([]byte(manifestJSON), &man) == nil && len(man.Blobs) > 0 {
					seenInDlv := map[string]bool{}
					for _, b := range man.Blobs {
						sha := strings.ToLower(strings.TrimSpace(b.SHA256))
						if sha != "" && !seenInDlv[sha] {
							seenInDlv[sha] = true
							blobDecCounts[sha]++
						}
					}
				}
			}
		}
		if err := dlvRows.Err(); err != nil {
			dlvRows.Close()
			return err
		}
		dlvRows.Close()

		// Symmetrically decrement delivery_blobs.ref_count for prompt attachments on deleted non-retry attempts
		// and still-queued pending inputs (once per distinct sha256 per turn/input).
		attRows, err := tx.QueryContext(ctx, fmt.Sprintf(`
			SELECT trigger_payload_json FROM attempts
			WHERE task_id IN (%s) AND trigger_kind != 'retry'
		`, ph), idArgs...)
		if err != nil {
			return fmt.Errorf("query attempt attachments for delete: %w", err)
		}
		for attRows.Next() {
			var tpJSON string
			if err := attRows.Scan(&tpJSON); err != nil {
				attRows.Close()
				return err
			}
			for _, sha := range distinctAttachmentSHAs(extractPromptAttachments(tpJSON)) {
				blobDecCounts[sha]++
			}
		}
		if err := attRows.Err(); err != nil {
			attRows.Close()
			return err
		}
		attRows.Close()

		piRows, err := tx.QueryContext(ctx, fmt.Sprintf(`
			SELECT payload_json FROM task_pending_inputs
			WHERE task_id IN (%s) AND state = 'queued'
		`, ph), idArgs...)
		if err != nil {
			return fmt.Errorf("query pending input attachments for delete: %w", err)
		}
		for piRows.Next() {
			var pJSON string
			if err := piRows.Scan(&pJSON); err != nil {
				piRows.Close()
				return err
			}
			for _, sha := range distinctAttachmentSHAs(extractPromptAttachments(pJSON)) {
				blobDecCounts[sha]++
			}
		}
		if err := piRows.Err(); err != nil {
			piRows.Close()
			return err
		}
		piRows.Close()

		for sha, dec := range blobDecCounts {
			if _, err := tx.ExecContext(ctx, `
				UPDATE delivery_blobs SET ref_count = MAX(0, ref_count - ?) WHERE sha256 = ?
			`, dec, sha); err != nil {
				return fmt.Errorf("decrement delivery_blobs ref_count for %s: %w", sha, err)
			}
		}

		// Reverse FK cascade cleanup across all 12 child tables + subtasks -> target task.
		// 1. annotations (clear any cross-task references to these deliveries/attempts first)
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`
			UPDATE annotations SET resolution_delivery_id = NULL
			WHERE resolution_delivery_id IN (SELECT delivery_id FROM deliveries WHERE task_id IN (%s))
		`, ph), idArgs...); err != nil {
			return fmt.Errorf("clear annotation resolution_delivery_id: %w", err)
		}
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`
			UPDATE annotations SET triggered_attempt_id = NULL
			WHERE triggered_attempt_id IN (SELECT attempt_id FROM attempts WHERE task_id IN (%s))
		`, ph), idArgs...); err != nil {
			return fmt.Errorf("clear annotation triggered_attempt_id: %w", err)
		}
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`DELETE FROM annotations WHERE task_id IN (%s)`, ph), idArgs...); err != nil {
			return fmt.Errorf("delete annotations: %w", err)
		}

		// 2. ryugi_bindings
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`DELETE FROM ryugi_bindings WHERE task_id IN (%s)`, ph), idArgs...); err != nil {
			return fmt.Errorf("delete ryugi_bindings: %w", err)
		}

		// 3. deliveries + atomically enqueue deleted deliveryIDs into pending_delivery_cleanups in the same tx
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`DELETE FROM deliveries WHERE task_id IN (%s)`, ph), idArgs...); err != nil {
			return fmt.Errorf("delete deliveries: %w", err)
		}
		for _, dlvID := range deliveryIDs {
			if _, err := tx.ExecContext(ctx, `
				INSERT OR REPLACE INTO pending_delivery_cleanups (delivery_id, created_at)
				VALUES (?, ?)
			`, dlvID, now); err != nil {
				return fmt.Errorf("record pending_delivery_cleanups for %s: %w", dlvID, err)
			}
		}

		// 4. approvals
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`DELETE FROM approvals WHERE task_id IN (%s)`, ph), idArgs...); err != nil {
			return fmt.Errorf("delete approvals: %w", err)
		}

		// 5. task_pending_inputs
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`DELETE FROM task_pending_inputs WHERE task_id IN (%s)`, ph), idArgs...); err != nil {
			return fmt.Errorf("delete task_pending_inputs: %w", err)
		}

		// 6. inbox_items
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`DELETE FROM inbox_items WHERE task_id IN (%s)`, ph), idArgs...); err != nil {
			return fmt.Errorf("delete inbox_items: %w", err)
		}

		// 7. task_sources
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`DELETE FROM task_sources WHERE task_id IN (%s)`, ph), idArgs...); err != nil {
			return fmt.Errorf("delete task_sources: %w", err)
		}

		// 8. board_messages
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`DELETE FROM board_messages WHERE task_id IN (%s)`, ph), idArgs...); err != nil {
			return fmt.Errorf("delete board_messages: %w", err)
		}

		// 9. board_members (clear references to worker_task_id from any parent board first)
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`UPDATE board_members SET worker_task_id = NULL WHERE worker_task_id IN (%s)`, ph), idArgs...); err != nil {
			return fmt.Errorf("clear board_members.worker_task_id: %w", err)
		}
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`DELETE FROM board_members WHERE task_id IN (%s)`, ph), idArgs...); err != nil {
			return fmt.Errorf("delete board_members: %w", err)
		}

		// 9b. child_parent_notifications (must precede attempts & tasks deletion due to FKs)
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`
			DELETE FROM child_parent_notifications
			WHERE child_task_id IN (%s)
			   OR parent_task_id IN (%s)
			   OR child_attempt_id IN (SELECT attempt_id FROM attempts WHERE task_id IN (%s))
		`, ph, ph, ph), append(append(append([]any(nil), idArgs...), idArgs...), idArgs...)...); err != nil {
			return fmt.Errorf("delete child_parent_notifications: %w", err)
		}

		// 10. attempts
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`DELETE FROM attempts WHERE task_id IN (%s)`, ph), idArgs...); err != nil {
			return fmt.Errorf("delete attempts: %w", err)
		}

		// 11. agent_sessions
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`DELETE FROM agent_sessions WHERE task_id IN (%s)`, ph), idArgs...); err != nil {
			return fmt.Errorf("delete agent_sessions: %w", err)
		}

		// 12. events
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`DELETE FROM events WHERE task_id IN (%s)`, ph), idArgs...); err != nil {
			return fmt.Errorf("delete events: %w", err)
		}
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`DELETE FROM human_participated_tasks WHERE task_id IN (%s)`, ph), idArgs...); err != nil {
			return fmt.Errorf("delete human_participated_tasks: %w", err)
		}
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`DELETE FROM task_context_inputs WHERE task_id IN (%s)`, ph), idArgs...); err != nil {
			return fmt.Errorf("delete task_context_inputs: %w", err)
		}
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`DELETE FROM task_continuity_state WHERE task_id IN (%s)`, ph), idArgs...); err != nil {
			return fmt.Errorf("delete task_continuity_state: %w", err)
		}

		// 12b. Settle paired review gates & downstream pipeline sibling chains BEFORE removing edges/gates.
		escalatedWorkers, err := closeReviewGatesOnTasksRemovedTx(ctx, tx, allIDs, true, "task deleted", now)
		if err != nil {
			return fmt.Errorf("settle review gates on delete: %w", err)
		}
		cascadeSeeds := append(append([]string(nil), allIDs...), escalatedWorkers...)
		dsCancelledIDs, cascadeEvs, err := cancelDownstreamPipelineTasksTx(
			ctx, tx, cascadeSeeds, taskID,
			fmt.Sprintf("predecessor task %s deleted", taskID), now, false,
		)
		if err != nil {
			return fmt.Errorf("cascade pipeline on delete: %w", err)
		}
		cascadedIDs = dedupeStrings(append(append([]string(nil), dsCancelledIDs...), escalatedWorkers...))

		// Cancel any armed wake_gates whose target_mailbox points to a deleted task.
		mbArgs := make([]any, 0, len(allIDs)+1)
		mbArgs = append(mbArgs, now)
		for _, id := range allIDs {
			mbArgs = append(mbArgs, "task:"+id)
		}
		var wakeGateEv *protocol.EventRecord
		if wgRes, err := tx.ExecContext(ctx, fmt.Sprintf(`
			UPDATE wake_gates SET state = 'cancelled', updated_at = ?
			WHERE state = 'armed' AND target_mailbox IN (%s)
		`, ph), mbArgs...); err != nil {
			return fmt.Errorf("cancel wake_gates targeting deleted tasks: %w", err)
		} else if n, nErr := wgRes.RowsAffected(); nErr == nil && n > 0 {
			if ev, evErr := insertBusStateChangedTx(ctx, tx, "wake_gates", "cancel_on_delete", map[string]any{
				"taskId": taskID,
				"count":  n,
			}, now); evErr != nil {
				return evErr
			} else {
				evCopy := ev
				wakeGateEv = &evCopy
			}
		}

		// task_reaction_actions, task_rollover_state, wakeup_edges, task_review_gates
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`DELETE FROM task_reaction_actions WHERE task_id IN (%s)`, ph), idArgs...); err != nil {
			return fmt.Errorf("delete task_reaction_actions: %w", err)
		}
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`DELETE FROM task_rollover_state WHERE task_id IN (%s)`, ph), idArgs...); err != nil {
			return fmt.Errorf("delete task_rollover_state: %w", err)
		}
		if err := decrementActivePipelineEdgeRefsTx(ctx, tx, fmt.Sprintf(`from_task_id IN (%s) OR to_task_id IN (%s)`, ph, ph), append(append([]any(nil), idArgs...), idArgs...)...); err != nil {
			return fmt.Errorf("decrement pipeline attachment refs on delete: %w", err)
		}
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`DELETE FROM wakeup_edges WHERE from_task_id IN (%s) OR to_task_id IN (%s)`, ph, ph), append(append([]any(nil), idArgs...), idArgs...)...); err != nil {
			return fmt.Errorf("delete wakeup_edges: %w", err)
		}
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`DELETE FROM task_review_gates WHERE worker_task_id IN (%s) OR parent_task_id IN (%s)`, ph, ph), append(append([]any(nil), idArgs...), idArgs...)...); err != nil {
			return fmt.Errorf("delete task_review_gates: %w", err)
		}
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`UPDATE task_review_gates SET reviewer_task_id = '', updated_at = ? WHERE reviewer_task_id IN (%s)`, ph), append([]any{now}, idArgs...)...); err != nil {
			return fmt.Errorf("clear dangling reviewer_task_id in task_review_gates: %w", err)
		}
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`UPDATE task_review_gates SET arbiter_task_id = '', updated_at = ? WHERE arbiter_task_id IN (%s)`, ph), append([]any{now}, idArgs...)...); err != nil {
			return fmt.Errorf("clear dangling arbiter_task_id in task_review_gates: %w", err)
		}

		// 13. subtasks (deepest first) -> target task
		for i := len(allIDs) - 1; i >= 0; i-- {
			if _, err := tx.ExecContext(ctx, `DELETE FROM tasks WHERE task_id = ?`, allIDs[i]); err != nil {
				return fmt.Errorf("delete task %s: %w", allIDs[i], err)
			}
		}

		ev, err := insertEventTx(ctx, tx, eventInsert{
			StreamID:   "project:" + projectID,
			ProjectID:  projectID,
			TaskID:     taskID,
			ActorKind:  protocol.ActorHuman,
			ActorID:    actorID,
			Kind:       protocol.EventTaskDeleted,
			Visibility: protocol.VisibilityTimeline,
			Payload: map[string]any{
				"taskId":       taskID,
				"projectId":    projectID,
				"deletedCount": len(allIDs),
			},
			CreatedAt: now,
		})
		if err != nil {
			return err
		}
		events = append([]protocol.EventRecord{ev}, cascadeEvs...)
		if wakeGateEv != nil {
			events = append(events, *wakeGateEv)
		}
		return nil
	})
	return projectID, deliveryIDs, deletedIDs, cascadedIDs, events, err
}
