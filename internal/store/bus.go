package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

// BusTaskSnapshot holds the minimal task metadata needed to synchronize Orbit tasks
// with h8o-busd mailboxes.
type BusTaskSnapshot struct {
	TaskID          string
	ProjectID       string
	Title           string
	State           protocol.TaskState
	ActiveAttemptID string
}

// ListUnarchivedTasksForBus returns all non-archived tasks so h8o-hub can synchronize
// mailbox lifecycle and presence state when h8o-busd starts.
func (s *Store) ListUnarchivedTasksForBus(ctx context.Context) ([]BusTaskSnapshot, error) {
	out := []BusTaskSnapshot{}
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			SELECT task_id, project_id, title, goal, state, active_attempt_id
			FROM tasks
			WHERE archived_at IS NULL
			ORDER BY created_at ASC
		`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var snap BusTaskSnapshot
			var goal, stateStr string
			var activeAtt sql.NullString
			if err := rows.Scan(&snap.TaskID, &snap.ProjectID, &snap.Title, &goal, &stateStr, &activeAtt); err != nil {
				return err
			}
			snap.State = protocol.TaskState(stateStr)
			if activeAtt.Valid {
				snap.ActiveAttemptID = activeAtt.String
			}
			snap.Title = strings.TrimSpace(snap.Title)
			if snap.Title == "" {
				snap.Title = strings.TrimSpace(strings.Split(goal, "\n")[0])
			}
			if snap.Title == "" {
				snap.Title = snap.TaskID
			}
			out = append(out, snap)
		}
		return rows.Err()
	})
	return out, err
}

// RecordBusSayToUser appends a live mid-turn assistant message batch onto the task's
// active attempt timeline without queuing it in busd.
func (s *Store) RecordBusSayToUser(ctx context.Context, taskID, attemptID, actorID, body, idempotencyKey string) (protocol.EventRecord, error) {
	var ev protocol.EventRecord
	trimmedBody := strings.TrimSpace(body)
	if trimmedBody == "" {
		return ev, fmt.Errorf("%w: body is required", ErrInvalidInput)
	}
	taskID = strings.TrimSpace(taskID)
	attemptID = strings.TrimSpace(attemptID)
	actorID = strings.TrimSpace(actorID)
	if actorID == "" {
		actorID = "agent"
	}
	actorKind := protocol.ActorAgent
	if actorID == "system" {
		actorKind = protocol.ActorSystem
	}

	var eventID string
	if idem := strings.TrimSpace(idempotencyKey); idem != "" {
		sum := sha256.Sum256([]byte(taskID + "\x00" + attemptID + "\x00" + idem))
		eventID = "evt_bussay_" + hex.EncodeToString(sum[:12])
	}

	formatted := trimmedBody + "\n\n"
	now := time.Now().UnixMilli()

	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		var projectID string
		var archivedAt sql.NullInt64
		if err := tx.QueryRowContext(ctx, `SELECT project_id, archived_at FROM tasks WHERE task_id = ?`, taskID).Scan(&projectID, &archivedAt); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("%w: task %s", ErrNotFound, taskID)
			}
			return err
		}
		if archivedAt.Valid {
			return fmt.Errorf("%w: task %s", ErrTaskArchived, taskID)
		}
		if attemptID != "" {
			var ownerTaskID string
			if err := tx.QueryRowContext(ctx, `SELECT task_id FROM attempts WHERE attempt_id = ?`, attemptID).Scan(&ownerTaskID); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					return fmt.Errorf("%w: attempt %s", ErrNotFound, attemptID)
				}
				return err
			}
			if ownerTaskID != taskID {
				return fmt.Errorf("%w: attempt %s does not belong to task %s", ErrInvalidInput, attemptID, taskID)
			}
		}

		if eventID != "" {
			row := tx.QueryRowContext(ctx, `
				SELECT seq, event_id, stream_id, project_id, task_id, attempt_id,
				       actor_kind, actor_id, kind, visibility, payload_json, created_at
				FROM events WHERE event_id = ?
			`, eventID)
			existing, scanErr := scanEventRecord(row)
			if scanErr == nil {
				ev = existing
				return nil
			}
			if !errors.Is(scanErr, sql.ErrNoRows) {
				return scanErr
			}
		}

		rec, err := insertEventTx(ctx, tx, eventInsert{
			EventID:    eventID,
			StreamID:   "task:" + taskID,
			ProjectID:  projectID,
			TaskID:     taskID,
			AttemptID:  attemptID,
			ActorKind:  actorKind,
			ActorID:    actorID,
			Kind:       protocol.EventACPMessageBatch,
			Visibility: protocol.VisibilityRawACP,
			Payload: map[string]any{
				"text":   formatted,
				"source": "bus_say",
			},
			CreatedAt: now,
		})
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE tasks SET updated_at = ? WHERE task_id = ?`, now, taskID); err != nil {
			return err
		}
		ev = rec
		return nil
	})
	return ev, err
}

// pendingInputConsumableByAttemptTx verifies that inputID is still queued and that
// callerAttemptID is the live, non-cancelling active attempt on taskID and neither
// tasks, attempts, nor task_rollover_state has bound inputID or callerAttemptID to a Steer/cancel.
func pendingInputConsumableByAttemptTx(ctx context.Context, tx *sql.Tx, taskID, inputID, callerAttemptID string) (protocol.PendingInput, bool, error) {
	if taskID == "" || inputID == "" || callerAttemptID == "" {
		return protocol.PendingInput{}, false, nil
	}

	var activeAttID, pendingSteerID string
	if err := tx.QueryRowContext(ctx, `
		SELECT COALESCE(active_attempt_id, ''), COALESCE(pending_steer_input_id, '')
		FROM tasks WHERE task_id = ?
	`, taskID).Scan(&activeAttID, &pendingSteerID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return protocol.PendingInput{}, false, nil
		}
		return protocol.PendingInput{}, false, err
	}
	if activeAttID != callerAttemptID || pendingSteerID == inputID {
		return protocol.PendingInput{}, false, nil
	}

	var attState, attSteerID string
	var cancelRequested int
	if err := tx.QueryRowContext(ctx, `
		SELECT state, cancel_requested, COALESCE(steer_input_id, '')
		FROM attempts
		WHERE attempt_id = ? AND task_id = ?
	`, callerAttemptID, taskID).Scan(&attState, &cancelRequested, &attSteerID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return protocol.PendingInput{}, false, nil
		}
		return protocol.PendingInput{}, false, err
	}
	if !slices.Contains(protocol.ActiveAttemptStates, protocol.AttemptState(attState)) || cancelRequested != 0 || attSteerID != "" {
		return protocol.PendingInput{}, false, nil
	}

	var cancelIntentKind, cancelSteerInputID string
	rErr := tx.QueryRowContext(ctx, `
		SELECT COALESCE(cancel_intent_kind, ''), COALESCE(cancel_steer_input_id, '')
		FROM task_rollover_state
		WHERE task_id = ?
	`, taskID).Scan(&cancelIntentKind, &cancelSteerInputID)
	if rErr != nil && !errors.Is(rErr, sql.ErrNoRows) {
		return protocol.PendingInput{}, false, rErr
	}
	if rErr == nil && (cancelIntentKind != "" || cancelSteerInputID == inputID) {
		return protocol.PendingInput{}, false, nil
	}

	row := tx.QueryRowContext(ctx, `
		SELECT input_id, task_id, project_id, kind, source, body, payload_json, position, state, created_at, updated_at, dispatched_attempt_id
		FROM task_pending_inputs
		WHERE task_id = ? AND input_id = ?
	`, taskID, inputID)
	pi, scanErr := scanPendingInput(row)
	if errors.Is(scanErr, sql.ErrNoRows) {
		return protocol.PendingInput{}, false, nil
	}
	if scanErr != nil {
		return protocol.PendingInput{}, false, scanErr
	}
	if pi.State != protocol.PendingInputQueued {
		return protocol.PendingInput{}, false, nil
	}
	return pi, true, nil
}

// InspectPendingInputForHook checks read-only whether a mirrored pending input is still
// eligible to be surfaced to callerAttemptID (still queued, not withdrawn, and not steered
// away from a cancelling attempt), returning the authoritative live body from Orbit Store.
// terminal=true indicates the pending input no longer exists or is no longer queued, so
// callers may permanently acknowledge and clean up the stale mirror message in busd.
func (s *Store) InspectPendingInputForHook(ctx context.Context, taskID, inputID, callerAttemptID string) (eligible bool, terminal bool, latestBody string, err error) {
	taskID = strings.TrimSpace(taskID)
	inputID = strings.TrimSpace(inputID)
	callerAttemptID = strings.TrimSpace(callerAttemptID)
	if taskID == "" || inputID == "" {
		return false, true, "", nil
	}
	err = s.WithReadTx(ctx, func(tx *sql.Tx) error {
		row := tx.QueryRowContext(ctx, `
			SELECT input_id, task_id, project_id, kind, source, body, payload_json, position, state, created_at, updated_at, dispatched_attempt_id
			FROM task_pending_inputs
			WHERE task_id = ? AND input_id = ?
		`, taskID, inputID)
		pi, scanErr := scanPendingInput(row)
		if errors.Is(scanErr, sql.ErrNoRows) {
			terminal = true
			return nil
		}
		if scanErr != nil {
			return scanErr
		}
		if pi.State != protocol.PendingInputQueued {
			terminal = true
			return nil
		}
		if callerAttemptID != "" {
			checked, ok, pErr := pendingInputConsumableByAttemptTx(ctx, tx, taskID, inputID, callerAttemptID)
			if pErr != nil || !ok {
				return pErr
			}
			eligible = true
			latestBody = checked.Body
			return nil
		}
		// Without an explicit callerAttemptID (e.g., piggyback check), still suppress inputs
		// bound as a pending steer target on the task or rollover state.
		var pendingSteerID string
		if qErr := tx.QueryRowContext(ctx, `SELECT COALESCE(pending_steer_input_id, '') FROM tasks WHERE task_id = ?`, taskID).Scan(&pendingSteerID); qErr == nil && pendingSteerID == inputID {
			return nil
		}
		eligible = true
		latestBody = pi.Body
		return nil
	})
	return eligible, terminal, latestBody, err
}

// ConsumePendingInputInTurn atomically transitions a still-queued task_pending_inputs row
// to dispatched (tagged with the currently running attemptID) when the active turn reads it
// mid-flight via bus_read. Refuses consumption if the input was deleted/dispatched, if
// callerAttemptID is no longer the active attempt, if cancel_requested is set, or if the
// input is bound as a Steer target on tasks, attempts, or task_rollover_state.
func (s *Store) ConsumePendingInputInTurn(ctx context.Context, taskID, inputID, attemptID string) (consumed bool, latestBody string, ev *protocol.EventRecord, err error) {
	taskID = strings.TrimSpace(taskID)
	inputID = strings.TrimSpace(inputID)
	attemptID = strings.TrimSpace(attemptID)
	if taskID == "" || inputID == "" || attemptID == "" {
		return false, "", nil, nil
	}
	now := time.Now().UnixMilli()
	err = s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		pi, ok, checkErr := pendingInputConsumableByAttemptTx(ctx, tx, taskID, inputID, attemptID)
		if checkErr != nil || !ok {
			return checkErr
		}
		res, execErr := tx.ExecContext(ctx, `
			UPDATE task_pending_inputs
			SET state = 'dispatched', dispatched_attempt_id = ?, updated_at = ?
			WHERE task_id = ? AND input_id = ? AND state = 'queued'
		`, attemptID, now, taskID, inputID)
		if execErr != nil {
			return execErr
		}
		n, _ := res.RowsAffected()
		if n == 0 {
			return nil
		}

		var remaining int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM task_pending_inputs WHERE task_id = ? AND state = 'queued'`, taskID).Scan(&remaining); err != nil {
			return err
		}
		if remaining == 0 {
			if _, err := tx.ExecContext(ctx, `
				UPDATE tasks SET pending_queue_drain = 0, updated_at = ? WHERE task_id = ?
			`, now, taskID); err != nil {
				return err
			}
		} else {
			if _, err := tx.ExecContext(ctx, `
				UPDATE tasks SET updated_at = ? WHERE task_id = ?
			`, now, taskID); err != nil {
				return err
			}
		}

		rec, evErr := insertEventTx(ctx, tx, eventInsert{
			StreamID:   "task:" + taskID,
			ProjectID:  pi.ProjectID,
			TaskID:     taskID,
			AttemptID:  attemptID,
			ActorKind:  protocol.ActorAgent,
			ActorID:    "bus_read",
			Kind:       protocol.EventQueueUpdated,
			Visibility: protocol.VisibilityTimeline,
			Payload: map[string]any{
				"action":              "dispatched",
				"inputId":             inputID,
				"kind":                pi.Kind,
				"dispatchedAttemptId": attemptID,
				"consumedInTurn":      true,
			},
			CreatedAt: now,
		})
		if evErr != nil {
			return evErr
		}
		consumed = true
		latestBody = pi.Body
		ev = &rec
		return nil
	})
	return consumed, latestBody, ev, err
}

func busWakeReceiptKey(ticketID string) string {
	return "bus_wake:" + strings.TrimSpace(ticketID)
}

func hasBusWakeReceiptTx(ctx context.Context, tx *sql.Tx, ticketID string) (bool, error) {
	ticketID = strings.TrimSpace(ticketID)
	if ticketID == "" {
		return false, nil
	}
	var one int
	err := tx.QueryRowContext(ctx, `SELECT 1 FROM pa_action_receipts WHERE idempotency_key = ?`, busWakeReceiptKey(ticketID)).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

func saveBusWakeReceiptTx(ctx context.Context, tx *sql.Tx, ticketID, taskID, attemptID string, now int64) error {
	ticketID = strings.TrimSpace(ticketID)
	if ticketID == "" {
		return nil
	}
	attemptID = strings.TrimSpace(attemptID)
	if now == 0 {
		now = time.Now().UnixMilli()
	}
	payload, _ := json.Marshal(map[string]any{
		"ticketId":  ticketID,
		"taskId":    taskID,
		"attemptId": attemptID,
	})
	_, err := tx.ExecContext(ctx, `
		INSERT OR IGNORE INTO pa_action_receipts (idempotency_key, action, param_hash, result_json, created_at)
		VALUES (?, 'bus_wake', ?, ?, ?)
	`, busWakeReceiptKey(ticketID), attemptID, string(payload), now)
	return err
}

func deleteBusWakeReceiptsForAttemptTx(ctx context.Context, tx *sql.Tx, attemptID string) error {
	attemptID = strings.TrimSpace(attemptID)
	if attemptID == "" {
		return nil
	}
	_, err := tx.ExecContext(ctx, `
		DELETE FROM pa_action_receipts
		WHERE action = 'bus_wake' AND param_hash = ?
	`, attemptID)
	return err
}

// HasBusWakeReceipt reports whether a bus wake ticket was already durably committed to Orbit Store.
func (s *Store) HasBusWakeReceipt(ctx context.Context, ticketID string) (bool, error) {
	ticketID = strings.TrimSpace(ticketID)
	if ticketID == "" {
		return false, nil
	}
	var found bool
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		var hErr error
		found, hErr = hasBusWakeReceiptTx(ctx, tx, ticketID)
		return hErr
	})
	return found, err
}

// TaskNeedsVerification reports whether taskID's latest non-rollover attempt is currently
// in needs_verification state, allowing bus wakeup loops to Nack without consuming messages.
func (s *Store) TaskNeedsVerification(ctx context.Context, taskID string) (bool, error) {
	var needs bool
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		_, vErr := checkNeedsVerificationTx(ctx, tx, taskID, false, "")
		if errors.Is(vErr, ErrVerificationRequired) {
			needs = true
			return nil
		}
		return vErr
	})
	return needs, err
}

// GetWorkspacePresence loads the retained global owner presence state (defaults to "online").
func (s *Store) GetWorkspacePresence(ctx context.Context) (protocol.WorkspacePresence, error) {
	out := protocol.WorkspacePresence{
		Status: protocol.WorkspacePresenceOnline,
	}
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		var statusStr, note string
		var updatedAt int64
		qErr := tx.QueryRowContext(ctx, `
			SELECT status, note, updated_at
			FROM workspace_presence
			WHERE id = 'default'
		`).Scan(&statusStr, &note, &updatedAt)
		if errors.Is(qErr, sql.ErrNoRows) {
			return nil
		}
		if qErr != nil {
			return qErr
		}
		st := protocol.WorkspacePresenceStatus(statusStr)
		if !st.IsValid() {
			st = protocol.WorkspacePresenceOnline
		}
		out = protocol.WorkspacePresence{
			Status:    st,
			Note:      note,
			UpdatedAt: updatedAt,
		}
		return nil
	})
	return out, err
}

// SetWorkspacePresence updates the retained global owner presence state atomically.
func (s *Store) SetWorkspacePresence(ctx context.Context, status protocol.WorkspacePresenceStatus, note string) (protocol.WorkspacePresence, error) {
	status = protocol.WorkspacePresenceStatus(strings.ToLower(strings.TrimSpace(string(status))))
	if !status.IsValid() {
		return protocol.WorkspacePresence{}, fmt.Errorf("%w: invalid workspace presence status %q (expected online|sleeping|away|focus)", ErrInvalidInput, status)
	}
	note = strings.TrimSpace(note)
	if runes := []rune(note); len(runes) > 400 {
		note = string(runes[:400])
	}
	now := time.Now().UnixMilli()
	var out protocol.WorkspacePresence
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		var prevUpdated int64
		_ = tx.QueryRowContext(ctx, `SELECT updated_at FROM workspace_presence WHERE id = 'default'`).Scan(&prevUpdated)
		if now <= prevUpdated {
			now = prevUpdated + 1
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO workspace_presence (id, status, note, updated_at)
			VALUES ('default', ?, ?, ?)
			ON CONFLICT(id) DO UPDATE SET
				status = excluded.status,
				note = excluded.note,
				updated_at = excluded.updated_at
		`, string(status), note, now); err != nil {
			return err
		}
		out = protocol.WorkspacePresence{
			Status:    status,
			Note:      note,
			UpdatedAt: now,
		}
		return nil
	})
	return out, err
}

// TaskBusContext holds authoritative Hop-TTL and trace lineage fields for a task.
type TaskBusContext struct {
	AutoHopCount int
	TraceID      string
}

// GetTaskBusContext returns the current auto_hop_count and trace_id of taskID.
func (s *Store) GetTaskBusContext(ctx context.Context, taskID string) (TaskBusContext, error) {
	var out TaskBusContext
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		qErr := tx.QueryRowContext(ctx, `
			SELECT auto_hop_count, trace_id FROM tasks WHERE task_id = ?
		`, strings.TrimSpace(taskID)).Scan(&out.AutoHopCount, &out.TraceID)
		if errors.Is(qErr, sql.ErrNoRows) {
			return fmt.Errorf("%w: task %s", ErrNotFound, taskID)
		}
		return qErr
	})
	return out, err
}

// RaiseTaskAutoHopCount monotonically raises tasks.auto_hop_count (and sets trace_id if provided)
// when an active turn reads an incoming agent bus message with a higher hop count.
func (s *Store) RaiseTaskAutoHopCount(ctx context.Context, taskID string, hopCount int, traceID string) error {
	taskID = strings.TrimSpace(taskID)
	traceID = strings.TrimSpace(traceID)
	if taskID == "" || hopCount <= 0 {
		return nil
	}
	return s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			UPDATE tasks
			SET auto_hop_count = MAX(auto_hop_count, ?),
			    trace_id = CASE WHEN ? != '' THEN ? ELSE trace_id END
			WHERE task_id = ?
		`, hopCount, traceID, traceID, taskID)
		return err
	})
}

// ListBusFanoutTasks resolves hierarchical bus fanout selectors:
//   - "@all": all unarchived, non-cancelled, non-_pa top-level sessions
//   - "@alls": all unarchived, non-cancelled, non-_pa top-level + child worker sessions
//   - "@proj:<projectId>": active top-level sessions under <projectId>
//   - "@proj:<projectId>:alls": active top-level + child sessions under <projectId>
//   - "@tag:<tag>": active sessions whose tags_json contains <tag> (case-insensitive)
func (s *Store) ListBusFanoutTasks(ctx context.Context, selector, excludeTaskID string) ([]protocol.TaskSummary, error) {
	sel := strings.TrimSpace(selector)
	excludeTaskID = strings.TrimSpace(excludeTaskID)
	var out []protocol.TaskSummary

	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		var (
			query string
			args  []any
			tag   string
		)
		switch {
		case sel == "@all":
			query = taskSummarySelectSQL + `
				WHERE t.archived_at IS NULL
				  AND t.state != 'cancelled'
				  AND t.project_id != ?
				  AND (t.parent_task_id IS NULL OR t.parent_task_id = '')
				ORDER BY t.updated_at DESC
			`
			args = []any{protocol.PAProjectID}

		case sel == "@alls":
			query = taskSummarySelectSQL + `
				WHERE t.archived_at IS NULL
				  AND t.state != 'cancelled'
				  AND t.project_id != ?
				ORDER BY t.updated_at DESC
			`
			args = []any{protocol.PAProjectID}

		case strings.HasPrefix(sel, "@proj:"):
			rest := strings.TrimSpace(strings.TrimPrefix(sel, "@proj:"))
			includeChildren := false
			if strings.HasSuffix(rest, ":alls") {
				includeChildren = true
				rest = strings.TrimSpace(strings.TrimSuffix(rest, ":alls"))
			}
			if rest == "" {
				return fmt.Errorf("%w: empty project selector %q", ErrInvalidInput, sel)
			}
			if includeChildren {
				query = taskSummarySelectSQL + `
					WHERE t.archived_at IS NULL
					  AND t.state != 'cancelled'
					  AND t.project_id = ?
					ORDER BY t.updated_at DESC
				`
			} else {
				query = taskSummarySelectSQL + `
					WHERE t.archived_at IS NULL
					  AND t.state != 'cancelled'
					  AND t.project_id = ?
					  AND (t.parent_task_id IS NULL OR t.parent_task_id = '')
					ORDER BY t.updated_at DESC
				`
			}
			args = []any{rest}

		case strings.HasPrefix(sel, "@tag:"):
			tag = strings.ToLower(strings.TrimSpace(strings.TrimPrefix(sel, "@tag:")))
			if tag == "" {
				return fmt.Errorf("%w: empty tag selector %q", ErrInvalidInput, sel)
			}
			query = taskSummarySelectSQL + `
				WHERE t.archived_at IS NULL
				  AND t.state != 'cancelled'
				  AND t.tags_json != '[]'
				ORDER BY t.updated_at DESC
			`

		default:
			return fmt.Errorf("%w: unsupported fanout selector %q", ErrInvalidInput, sel)
		}

		rows, err := tx.QueryContext(ctx, query, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			ts, err := scanTaskSummary(rows)
			if err != nil {
				return err
			}
			if excludeTaskID != "" && ts.TaskID == excludeTaskID {
				continue
			}
			if tag != "" {
				matched := false
				for _, t := range ts.Tags {
					if strings.ToLower(strings.TrimSpace(t)) == tag {
						matched = true
						break
					}
				}
				if !matched {
					continue
				}
			}
			out = append(out, ts)
		}
		return rows.Err()
	})
	if out == nil {
		out = []protocol.TaskSummary{}
	}
	return out, err
}

// RecordTaskBusAlert durably writes an observable EventTaskBlocked event and an open
// blocked inbox card for bus safety alerts (Hop-TTL circuit breaker or dead-letter wake tickets).
func (s *Store) RecordTaskBusAlert(ctx context.Context, taskID, alertKey, title, summary string, payload map[string]any) (protocol.EventRecord, error) {
	var ev protocol.EventRecord
	taskID = strings.TrimSpace(taskID)
	alertKey = strings.TrimSpace(alertKey)
	if taskID == "" {
		return ev, fmt.Errorf("%w: taskID is required", ErrInvalidInput)
	}
	if alertKey == "" {
		alertKey = newID("busalert")
	}
	now := time.Now().UnixMilli()
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		var projectID string
		if qErr := tx.QueryRowContext(ctx, `SELECT project_id FROM tasks WHERE task_id = ?`, taskID).Scan(&projectID); qErr != nil {
			if errors.Is(qErr, sql.ErrNoRows) {
				return fmt.Errorf("%w: task %s", ErrNotFound, taskID)
			}
			return qErr
		}
		inboxID := "inb:bus:" + alertKey
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO inbox_items (
				inbox_id, project_id, task_id, category, ref_id, title, summary, priority, state, created_at, updated_at
			) VALUES (?, ?, ?, 'task_blocked', ?, ?, ?, 1, 'open', ?, ?)
			ON CONFLICT(inbox_id) DO UPDATE SET
				title = excluded.title,
				summary = excluded.summary,
				priority = excluded.priority,
				state = 'open',
				resolved_at = NULL,
				updated_at = excluded.updated_at
		`, inboxID, projectID, taskID, alertKey, title, summary, now, now); err != nil {
			return err
		}

		evPayload := cloneMap(payload)
		evPayload["title"] = title
		evPayload["summary"] = summary
		evPayload["alertKey"] = alertKey
		evPayload["inboxId"] = inboxID
		rec, _, err := insertEventIdempotentTx(ctx, tx, eventInsert{
			EventID:    "evt_busalert_" + alertKey,
			StreamID:   "task:" + taskID,
			ProjectID:  projectID,
			TaskID:     taskID,
			ActorKind:  protocol.ActorSystem,
			ActorID:    "bus-bridge",
			Kind:       protocol.EventTaskBlocked,
			Visibility: protocol.VisibilityInbox,
			Payload:    evPayload,
			CreatedAt:  now,
		})
		if err != nil {
			return err
		}
		ev = rec
		return nil
	})
	return ev, err
}
