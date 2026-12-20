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

// BindChildReceiptBatchKeyAtSeq atomically stamps an immutable receipt_batch_key onto pending
// child_parent_notifications rows while verifying each row still matches its expected notif_seq generation.
func (s *Store) BindChildReceiptBatchKeyAtSeq(ctx context.Context, parentTaskID, batchKey string, childAttemptIDs []string, notifSeqByAttempt map[string]int64) error {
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
			wantSeq := notifSeqByAttempt[aid]
			var existingSeq int64
			var existingKey string
			var existingStatus string
			var childArchived sql.NullInt64
			qErr := tx.QueryRowContext(ctx, `
				SELECT c.notif_seq, COALESCE(c.receipt_batch_key, ''), c.status, t.archived_at
				FROM child_parent_notifications c
				JOIN tasks t ON t.task_id = c.child_task_id
				WHERE c.child_attempt_id = ? AND c.parent_task_id = ?
			`, aid, parentTaskID).Scan(&existingSeq, &existingKey, &existingStatus, &childArchived)
			if errors.Is(qErr, sql.ErrNoRows) {
				return fmt.Errorf("%w: child notification %s not found for parent %s", ErrConflict, aid, parentTaskID)
			}
			if qErr != nil {
				return qErr
			}
			if wantSeq > 0 && existingSeq != wantSeq {
				return fmt.Errorf("%w: child notification %s generation changed (%d != %d)", ErrConflict, aid, existingSeq, wantSeq)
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
			res, err := tx.ExecContext(ctx, `
				UPDATE child_parent_notifications
				SET receipt_batch_key = ?
				WHERE child_attempt_id = ? AND parent_task_id = ? AND status = 'pending'
				  AND (? = 0 OR notif_seq = ?)
			`, batchKey, aid, parentTaskID, wantSeq, wantSeq)
			if err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n == 0 {
				return fmt.Errorf("%w: child notification %s generation changed during bind", ErrConflict, aid)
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
// (or barrier batch) receipt into the parent's direct mailbox.
type ChildReceiptCommitParams struct {
	ReceiptKey        string
	ParentTaskID      string
	ProjectID         string
	ActorID           string
	ChildAttemptIDs   []string
	NotifSeqByAttempt map[string]int64
	MarkSkipped       bool
	SkipReason        string
	Payload           protocol.ChildReceiptTimelinePayload
	NowMs             int64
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

		var alreadyInserted int
		_ = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM events WHERE event_id = ?)`, detEventID).Scan(&alreadyInserted)

		updatedRows := int64(0)
		nonEmptyIDs := 0
		for _, aid := range p.ChildAttemptIDs {
			aid = strings.TrimSpace(aid)
			if aid == "" {
				continue
			}
			nonEmptyIDs++
			wantSeq := p.NotifSeqByAttempt[aid]
			if wantSeq > 0 && alreadyInserted == 0 {
				var curSeq int64
				var curStatus, curKey string
				rowErr := tx.QueryRowContext(ctx, `
					SELECT notif_seq, status, COALESCE(receipt_batch_key, '')
					FROM child_parent_notifications
					WHERE child_attempt_id = ?
				`, aid).Scan(&curSeq, &curStatus, &curKey)
				if errors.Is(rowErr, sql.ErrNoRows) {
					return fmt.Errorf("%w: child notification %s deleted during re-adoption", ErrConflict, aid)
				}
				if rowErr != nil {
					return rowErr
				}
				if curSeq != wantSeq {
					return fmt.Errorf("%w: child notification %s generation superseded (%d != %d)", ErrConflict, aid, curSeq, wantSeq)
				}
				if strings.TrimSpace(p.ReceiptKey) != "" && curStatus == "pending" && strings.TrimSpace(curKey) != key {
					return fmt.Errorf("%w: child notification %s unbound from receipt %s", ErrConflict, aid, key)
				}
			}
			enforceKey := strings.TrimSpace(p.ReceiptKey) != ""
			if p.MarkSkipped {
				res, err := tx.ExecContext(ctx, `
					UPDATE child_parent_notifications
					SET status = 'skipped', last_error = ?, delivered_at = ?
					WHERE child_attempt_id = ? AND status = 'pending'
					  AND (? = 0 OR receipt_batch_key = ?)
					  AND (? = 0 OR notif_seq = ?)
				`, p.SkipReason, p.NowMs, aid, enforceKey, key, wantSeq, wantSeq)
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
					  AND (? = 0 OR receipt_batch_key = ?)
					  AND (? = 0 OR notif_seq = ?)
					  AND EXISTS (SELECT 1 FROM tasks t WHERE t.task_id = child_parent_notifications.child_task_id AND t.archived_at IS NULL)
				`, p.NowMs, aid, enforceKey, key, wantSeq, wantSeq)
				if err != nil {
					return err
				}
				if n, _ := res.RowsAffected(); n > 0 {
					updatedRows += n
				}
			}
		}
		if nonEmptyIDs > 0 && !p.MarkSkipped && updatedRows == 0 && alreadyInserted == 0 {
			return fmt.Errorf("%w: child notifications for receipt %s were concurrently archived or skipped", ErrConflict, key)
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
