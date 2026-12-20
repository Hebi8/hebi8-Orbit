package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

// RenewLeasesResult reports authoritative per-attempt lease deadlines, expired attempts,
// and active cancel_requested IDs from a runner.heartbeat renewal pass (Wave 3C-1).
type RenewLeasesResult struct {
	CancelAttemptIDs      []string
	RenewedUntilByAttempt map[string]int64
	ExpiredAttemptIDs     []string
}

// RenewMachineLeasesWithDetails updates machine liveness/resources/adapters, renews lease_expires_at
// ONLY for active, non-expired attempts matching (attemptId, leaseToken, machineId), records
// last_renewed_at & pending_outbox_at, and returns both renewed deadlines and already-expired attempt IDs.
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
		for _, l := range leases {
			if l.AttemptID == "" || l.LeaseToken == "" {
				continue
			}
			pendingAt := l.OldestPendingOutboxAt
			if pendingAt < 0 {
				pendingAt = 0
			}
			updRes, err := tx.ExecContext(ctx, fmt.Sprintf(`
				UPDATE attempts
				SET lease_expires_at = ?,
				    last_renewed_at = ?,
				    pending_outbox_at = ?,
				    runner_instance_id = COALESCE(NULLIF(runner_instance_id, ''), ?)
				WHERE attempt_id = ? AND machine_id = ? AND lease_token = ?
				  AND state IN (%s) AND lease_expires_at >= ?
			`, activeClause), newExp, nowMs, pendingAt, runnerInstanceID, l.AttemptID, machineID, l.LeaseToken, nowMs)
			if err != nil {
				return err
			}
			rowsAff, _ := updRes.RowsAffected()
			if rowsAff > 0 {
				out.RenewedUntilByAttempt[l.AttemptID] = newExp
			} else {
				var curState string
				var curExp int64
				if qErr := tx.QueryRowContext(ctx, `
					SELECT state, lease_expires_at FROM attempts
					WHERE attempt_id = ? AND machine_id = ? AND lease_token = ?
				`, l.AttemptID, machineID, l.LeaseToken).Scan(&curState, &curExp); qErr == nil {
					if curState == string(protocol.AttemptExpired) || (protocol.IsActiveAttemptState(protocol.AttemptState(curState)) && curExp < nowMs) {
						out.ExpiredAttemptIDs = append(out.ExpiredAttemptIDs, l.AttemptID)
					}
				}
			}
			var cancelReq int
			if err := tx.QueryRowContext(ctx, fmt.Sprintf(`
				SELECT cancel_requested FROM attempts
				WHERE attempt_id = ? AND machine_id = ? AND lease_token = ?
				  AND state IN (%s)
			`, activeClause), l.AttemptID, machineID, l.LeaseToken).Scan(&cancelReq); err == nil && cancelReq != 0 {
				out.CancelAttemptIDs = append(out.CancelAttemptIDs, l.AttemptID)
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
	if nowMs <= 0 {
		nowMs = time.Now().UnixMilli()
	}
	if leaseTTLMs <= 0 {
		leaseTTLMs = 45000
	}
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
				return false, 0, err
			}
			ackJSON = string(b)
		}
	}
	var (
		bound      bool
		finalLease int64
	)
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		minExp := nowMs + leaseTTLMs
		res, err := tx.ExecContext(ctx, `
			UPDATE attempts
			SET runner_instance_id = ?,
			    hebi8_inbox_ack_json = ?,
			    dispatched_decision_seq = ?,
			    dispatched_at = ?,
			    lease_expires_at = MAX(lease_expires_at, ?)
			WHERE attempt_id = ? AND state = 'leased' AND cancel_requested = 0
			  AND (runner_instance_id IS NULL OR runner_instance_id = '')
			  AND lease_expires_at >= ?
		`, runnerInstanceID, ackJSON, dispatchedDecisionSeq, nowMs, minExp, attemptID, nowMs)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		if n == 0 {
			return nil
		}
		bound = true
		return tx.QueryRowContext(ctx, `SELECT lease_expires_at FROM attempts WHERE attempt_id = ?`, attemptID).Scan(&finalLease)
	})
	return bound, finalLease, err
}

// RollbackDispatchedAttemptLease conditionally reverts an uncommitted dispatch binding ONLY when
// wire transmission is proven unsent and no newer binding, renewal, reconcile, or outbox frame
// has touched the attempt (Wave 3C-1).
func (s *Store) RollbackDispatchedAttemptLease(
	ctx context.Context,
	attemptID, runnerInstanceID string,
	expectedDispatchedAt int64,
) (bool, error) {
	attemptID = strings.TrimSpace(attemptID)
	runnerInstanceID = strings.TrimSpace(runnerInstanceID)
	if attemptID == "" || runnerInstanceID == "" || expectedDispatchedAt <= 0 {
		return false, nil
	}
	var rolledBack bool
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `
			UPDATE attempts
			SET runner_instance_id = NULL,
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
		rolledBack = n > 0
		return nil
	})
	return rolledBack, err
}

var (
	ErrTaskBusy      = errors.New("task is currently busy")
	ErrTaskCancelled = errors.New("task is cancelled")
)

// TaskMailboxState keeps mailbox lifecycle, presence and receipt suppression
// on one snapshot, including the cancelled-to-queued transition during Steer.
type TaskMailboxState struct {
	BusTaskSnapshot
	Archived  bool
	Stopped   bool
	Steering  bool
	ResumedAt int64
}

// GetTaskMailboxState uses the persisted cancellation intent. A Runner may
// acknowledge Stop with attempt.finished only, or already have buffered a
// success. Find the first subsequent ordinary turn by attempt order on the Hub.
func (s *Store) GetTaskMailboxState(ctx context.Context, taskID string) (TaskMailboxState, error) {
	var task TaskMailboxState
	var goal string
	var drain, hasStop bool
	var next sql.NullInt64
	err := s.ro.QueryRowContext(ctx, `
		SELECT t.task_id, t.project_id, t.title, t.goal, t.state, COALESCE(t.active_attempt_id, ''),
		       t.archived_at IS NOT NULL, t.pending_queue_drain, a.attempt_id IS NOT NULL, (
			SELECT r.started_at FROM attempts r
			WHERE r.task_id = t.task_id AND r.attempt_no > a.attempt_no
			  AND r.trigger_kind NOT IN ('rollover_seal', 'rollover_renew')
			ORDER BY r.attempt_no LIMIT 1
		)
		FROM tasks t
		LEFT JOIN attempts a ON a.attempt_id = (
			SELECT attempt_id FROM attempts
			WHERE task_id = t.task_id AND cancel_requested = 1 AND cancel_reason_kind = 'human'
			ORDER BY attempt_no DESC LIMIT 1
		)
		WHERE t.task_id = ?
	`, taskID).Scan(&task.TaskID, &task.ProjectID, &task.Title, &goal, &task.State, &task.ActiveAttemptID,
		&task.Archived, &drain, &hasStop, &next)
	if errors.Is(err, sql.ErrNoRows) {
		return TaskMailboxState{}, fmt.Errorf("%w: task %s", ErrNotFound, taskID)
	}
	if err != nil {
		return TaskMailboxState{}, err
	}
	task.Title = busTaskTitle(task.TaskID, task.Title, goal)
	task.Steering = task.State == protocol.TaskStateCancelled && drain
	task.Stopped = (task.State == protocol.TaskStateCancelled && !drain) || (hasStop && !next.Valid)
	task.ResumedAt = next.Int64
	return task, nil
}

// BindChildReceiptBatchKey atomically stamps an immutable receipt_batch_key onto pending
// child_parent_notifications rows BEFORE Hub deposits the receipt into busd, rejecting any
// member whose row was concurrently archived/skipped/deleted or bound to another key (Wave 3C-2).
func (s *Store) BindChildReceiptBatchKey(ctx context.Context, parentTaskID, batchKey string, childAttemptIDs []string) error {
	parentTaskID = strings.TrimSpace(parentTaskID)
	batchKey = strings.TrimSpace(batchKey)
	ids := dedupeStrings(childAttemptIDs)
	if parentTaskID == "" || batchKey == "" || len(ids) == 0 {
		return nil
	}
	return s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		var staleLockedCount int
		if err := tx.QueryRowContext(ctx, `
			SELECT COUNT(*)
			FROM child_parent_notifications c
			LEFT JOIN tasks t ON t.task_id = c.child_task_id
			WHERE c.parent_task_id = ? AND c.receipt_batch_key = ?
			  AND (c.status != 'pending' OR t.task_id IS NULL OR t.archived_at IS NOT NULL)
		`, parentTaskID, batchKey).Scan(&staleLockedCount); err != nil {
			return err
		}
		if staleLockedCount > 0 {
			return fmt.Errorf("%w: locked cohort %q has archived or settled member", ErrConflict, batchKey)
		}
		for _, aid := range ids {
			var existingKey string
			var existingStatus string
			var childArchived sql.NullInt64
			qErr := tx.QueryRowContext(ctx, `
				SELECT COALESCE(c.receipt_batch_key, ''), c.status, t.archived_at
				FROM child_parent_notifications c
				JOIN tasks t ON t.task_id = c.child_task_id
				WHERE c.child_attempt_id = ? AND c.parent_task_id = ?
			`, aid, parentTaskID).Scan(&existingKey, &existingStatus, &childArchived)
			if errors.Is(qErr, sql.ErrNoRows) {
				return fmt.Errorf("%w: child notification %s not found for parent %s", ErrConflict, aid, parentTaskID)
			}
			if qErr != nil {
				return qErr
			}
			if childArchived.Valid {
				return fmt.Errorf("%w: child task for notification %s is archived", ErrConflict, aid)
			}
			existingKey = strings.TrimSpace(existingKey)
			if existingKey != "" && existingKey != batchKey {
				return fmt.Errorf("%w: child notification %s already bound to receipt_batch_key %q (cannot rebind to %q)", ErrConflict, aid, existingKey, batchKey)
			}
			if existingStatus != "pending" {
				return fmt.Errorf("%w: child notification %s is no longer pending (status=%q)", ErrConflict, aid, existingStatus)
			}
			if _, err := tx.ExecContext(ctx, `
				UPDATE child_parent_notifications
				SET receipt_batch_key = ?
				WHERE child_attempt_id = ? AND parent_task_id = ? AND status = 'pending'
			`, batchKey, aid, parentTaskID); err != nil {
				return err
			}
		}
		return nil
	})
}

// ResetPendingChildReceiptBatchKey clears receipt_batch_key on remaining unarchived pending rows
// when a barrier cohort member was archived before Say could commit, allowing remaining siblings to form a live cohort.
func (s *Store) ResetPendingChildReceiptBatchKey(ctx context.Context, parentTaskID, batchKey string) error {
	parentTaskID = strings.TrimSpace(parentTaskID)
	batchKey = strings.TrimSpace(batchKey)
	if parentTaskID == "" || batchKey == "" {
		return nil
	}
	return s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			UPDATE child_parent_notifications
			SET receipt_batch_key = ''
			WHERE parent_task_id = ? AND receipt_batch_key = ? AND status = 'pending'
		`, parentTaskID, batchKey)
		return err
	})
}

// ListPendingChildNotificationsByBatchKey loads all still-pending notifications bound to an immutable receipt_batch_key.
func (s *Store) ListPendingChildNotificationsByBatchKey(ctx context.Context, parentTaskID, batchKey string) ([]PendingChildParentNotification, error) {
	parentTaskID = strings.TrimSpace(parentTaskID)
	batchKey = strings.TrimSpace(batchKey)
	if parentTaskID == "" || batchKey == "" {
		return nil, nil
	}
	var out []PendingChildParentNotification
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			SELECT c.notif_seq, c.child_attempt_id, c.child_task_id, c.parent_task_id,
			       c.child_state, c.status, c.retry_count, c.next_retry_at,
			       COALESCE(c.last_error, ''), COALESCE(c.receipt_batch_key, ''), c.created_at
			FROM child_parent_notifications c
			WHERE c.parent_task_id = ? AND c.status = 'pending' AND c.receipt_batch_key = ?
			ORDER BY c.notif_seq ASC
		`, parentTaskID, batchKey)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var n PendingChildParentNotification
			var stStr string
			if err := rows.Scan(
				&n.NotifSeq, &n.ChildAttemptID, &n.ChildTaskID, &n.ParentTaskID,
				&stStr, &n.Status, &n.RetryCount, &n.NextRetryAt,
				&n.LastError, &n.ReceiptBatchKey, &n.CreatedAt,
			); err != nil {
				return err
			}
			n.ChildState = protocol.AttemptState(stStr)
			out = append(out, n)
		}
		return rows.Err()
	})
	return out, err
}

// ChildReceiptCommitParams specifies atomic Orbit Store persistence after depositing a child
// (or barrier batch) receipt into the parent's direct mailbox (Wave 3C-2).
type ChildReceiptCommitParams struct {
	ReceiptKey      string
	ParentTaskID    string
	ProjectID       string
	ActorID         string
	ChildAttemptIDs []string
	MarkSkipped     bool
	SkipReason      string
	Payload         protocol.ChildReceiptTimelinePayload
	NowMs           int64
}

// CommitChildMailboxReceipt atomically settles child_parent_notifications rows (delivered or skipped)
// and appends an idempotent expandable EventTaskChildReceipt ("task.child_receipt") timeline event
// on stream "task:<parentTaskID>" so human timelines can expand the receipt even when the parent
// consumes it mid-turn via bus_read (0 wake turns) or was user-stopped.
func (s *Store) CommitChildMailboxReceipt(ctx context.Context, p ChildReceiptCommitParams) (protocol.EventRecord, bool, error) {
	if p.NowMs <= 0 {
		p.NowMs = time.Now().UnixMilli()
	}
	p.ParentTaskID = strings.TrimSpace(p.ParentTaskID)
	if p.ParentTaskID == "" {
		return protocol.EventRecord{}, false, fmt.Errorf("%w: parentTaskId is required", ErrInvalidInput)
	}
	key := strings.TrimSpace(p.ReceiptKey)
	if key == "" {
		ids := append([]string(nil), p.ChildAttemptIDs...)
		sort.Strings(ids)
		key = strings.Join(ids, ",")
	}
	sum := sha256.Sum256([]byte(p.ParentTaskID + ":" + key))
	detEventID := "evt_creceipt_" + hex.EncodeToString(sum[:16])

	p.Payload.CreatedAt = p.NowMs
	if p.Payload.ReceiptID == "" {
		p.Payload.ReceiptID = key
	}
	if p.Payload.ParentTaskID == "" {
		p.Payload.ParentTaskID = p.ParentTaskID
	}
	rawPayload, err := json.Marshal(p.Payload)
	if err != nil {
		return protocol.EventRecord{}, false, err
	}
	var payloadMap map[string]any
	if err := json.Unmarshal(rawPayload, &payloadMap); err != nil {
		return protocol.EventRecord{}, false, err
	}

	var (
		ev       protocol.EventRecord
		inserted bool
	)
	err = s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		projectID := strings.TrimSpace(p.ProjectID)
		var archivedAt sql.NullInt64
		if qErr := tx.QueryRowContext(ctx, `SELECT project_id, archived_at FROM tasks WHERE task_id = ?`, p.ParentTaskID).Scan(&projectID, &archivedAt); qErr != nil {
			if errors.Is(qErr, sql.ErrNoRows) {
				return fmt.Errorf("%w: parent task %s", ErrNotFound, p.ParentTaskID)
			}
			return qErr
		}
		if archivedAt.Valid {
			return fmt.Errorf("%w: parent task %s is archived", ErrTaskArchived, p.ParentTaskID)
		}

		updatedRows := int64(0)
		nonEmptyIDs := 0
		for _, aid := range p.ChildAttemptIDs {
			aid = strings.TrimSpace(aid)
			if aid == "" {
				continue
			}
			nonEmptyIDs++
			if p.MarkSkipped {
				res, err := tx.ExecContext(ctx, `
					UPDATE child_parent_notifications
					SET status = 'skipped', last_error = ?, delivered_at = ?
					WHERE child_attempt_id = ? AND status = 'pending'
				`, p.SkipReason, p.NowMs, aid)
				if err != nil {
					return err
				}
				if n, _ := res.RowsAffected(); n > 0 {
					updatedRows += n
				}
			} else {
				res, err := tx.ExecContext(ctx, `
					UPDATE child_parent_notifications
					SET status = 'delivered', last_error = NULL, delivered_at = ?
					WHERE child_attempt_id = ? AND status = 'pending'
					  AND EXISTS (SELECT 1 FROM tasks t WHERE t.task_id = child_parent_notifications.child_task_id AND t.archived_at IS NULL)
				`, p.NowMs, aid)
				if err != nil {
					return err
				}
				if n, _ := res.RowsAffected(); n > 0 {
					updatedRows += n
				}
			}
		}
		if nonEmptyIDs > 0 && !p.MarkSkipped && updatedRows == 0 {
			var alreadyInserted int
			_ = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM events WHERE event_id = ?)`, detEventID).Scan(&alreadyInserted)
			if alreadyInserted == 0 {
				return fmt.Errorf("%w: child notifications for receipt %s were concurrently archived or skipped", ErrConflict, key)
			}
		}

		actorID := strings.TrimSpace(p.ActorID)
		if actorID == "" {
			actorID = "child-receipt"
		}
		var insErr error
		ev, inserted, insErr = insertEventIdempotentTx(ctx, tx, eventInsert{
			EventID:    detEventID,
			StreamID:   "task:" + p.ParentTaskID,
			ProjectID:  projectID,
			TaskID:     p.ParentTaskID,
			ActorKind:  protocol.ActorSystem,
			ActorID:    actorID,
			Kind:       protocol.EventTaskChildReceipt,
			Visibility: protocol.VisibilityTimeline,
			Payload:    payloadMap,
			CreatedAt:  p.NowMs,
		})
		return insErr
	})
	return ev, inserted, err
}

// MarkTasksSeenResult reports the monotonically merged seen watermarks and optional WS broadcast event (Wave 3C-3).
type MarkTasksSeenResult struct {
	Response protocol.MarkTasksSeenResponse
	Event    *protocol.EventRecord
}

// MarkTasksSeen monotonically advances tasks.seen_ready_version = MAX(seen_ready_version, MIN(candidate, ready_version))
// inside a single BEGIN IMMEDIATE transaction without bumping ready_version or updated_at.
// Emits a single EventTasksSeenUpdated ("task.seen_updated") on stream "global" when one or more rows advance.
func (s *Store) MarkTasksSeen(ctx context.Context, entries []protocol.SeenTaskSyncEntry, actorID string) (MarkTasksSeenResult, error) {
	out := MarkTasksSeenResult{
		Response: protocol.MarkTasksSeenResponse{
			SeenTasks: map[string]int64{},
		},
	}
	if len(entries) == 0 {
		return out, nil
	}
	dedup := make(map[string]int64, len(entries))
	order := make([]string, 0, len(entries))
	for _, e := range entries {
		tid := strings.TrimSpace(e.TaskID)
		if tid == "" || e.ReadyVersion <= 0 {
			continue
		}
		if prev, ok := dedup[tid]; !ok {
			dedup[tid] = e.ReadyVersion
			order = append(order, tid)
		} else if e.ReadyVersion > prev {
			dedup[tid] = e.ReadyVersion
		}
	}
	if len(order) == 0 {
		return out, nil
	}
	if strings.TrimSpace(actorID) == "" {
		actorID = "human"
	}
	now := time.Now().UnixMilli()

	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		var updated []protocol.SeenTaskSyncEntry
		for _, tid := range order {
			cand := dedup[tid]
			var readyVer, seenVer int64
			err := tx.QueryRowContext(ctx, `
				SELECT ready_version, seen_ready_version FROM tasks WHERE task_id = ?
			`, tid).Scan(&readyVer, &seenVer)
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			if err != nil {
				return err
			}
			clamped := cand
			if clamped > readyVer {
				clamped = readyVer
			}
			if clamped > seenVer {
				if _, err := tx.ExecContext(ctx, `
					UPDATE tasks SET seen_ready_version = ? WHERE task_id = ? AND seen_ready_version < ?
				`, clamped, tid, clamped); err != nil {
					return err
				}
				seenVer = clamped
				updated = append(updated, protocol.SeenTaskSyncEntry{
					TaskID:       tid,
					ReadyVersion: seenVer,
				})
			}
			if seenVer > 0 {
				out.Response.SeenTasks[tid] = seenVer
			}
		}
		out.Response.Updated = updated
		if len(updated) > 0 {
			rawEntries := make([]map[string]any, 0, len(updated))
			for _, u := range updated {
				rawEntries = append(rawEntries, map[string]any{
					"taskId":       u.TaskID,
					"readyVersion": u.ReadyVersion,
				})
			}
			ev, err := insertEventTx(ctx, tx, eventInsert{
				StreamID:   "global",
				ActorKind:  protocol.ActorHuman,
				ActorID:    actorID,
				Kind:       protocol.EventTasksSeenUpdated,
				Visibility: protocol.VisibilityTimeline,
				Payload: map[string]any{
					"entries": rawEntries,
				},
				CreatedAt: now,
			})
			if err != nil {
				return err
			}
			out.Event = &ev
		}
		return nil
	})
	return out, err
}

func loadWorkspaceSeenTasksTx(ctx context.Context, tx *sql.Tx) (map[string]int64, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT task_id, MIN(seen_ready_version, ready_version)
		FROM tasks
		WHERE seen_ready_version > 0
		ORDER BY updated_at DESC
		LIMIT 4000
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int64{}
	for rows.Next() {
		var tid string
		var ver int64
		if err := rows.Scan(&tid, &ver); err != nil {
			return nil, err
		}
		if tid != "" && ver > 0 {
			out[tid] = ver
		}
	}
	return out, rows.Err()
}
