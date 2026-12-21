package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"sort"
	"strings"
	"time"
)

// RyugiBindingRecord extends RyugiBindingView with last_state_hashes for internal bridge syncing.
type RyugiBindingRecord struct {
	protocol.RyugiBindingView
	LastStateHashes map[string]StateHashEntry
}

// DeliveryOwnerExpectation identifies the exact delivery instance whose snapshot was exported.
type DeliveryOwnerExpectation struct {
	ProjectID string
	TaskID    string
	HeadSHA   string
}

// SaveRyugiBindings updates frozen_snapshot_dir, ryugi_sync_state, upserts ryugi_bindings,
// and atomically emits a delivery.ryugi_updated event in the same write transaction.
func (s *Store) SaveRyugiBindings(ctx context.Context, deliveryID, frozenDir string, syncState protocol.RyugiSyncState, bindings []protocol.RyugiBindingView) ([]protocol.RyugiBindingView, *protocol.EventRecord, error) {
	return s.SaveRyugiBindingsForOwner(ctx, deliveryID, nil, frozenDir, syncState, bindings)
}

// SaveRyugiBindingsForOwner atomically verifies inside the SQLite write transaction that deliveryID
// still exists, is NOT in pending_delivery_cleanups, and (when expected != nil) still belongs to
// the exact same (project_id, task_id, head_sha) before writing any ryugi_bindings.
func (s *Store) SaveRyugiBindingsForOwner(ctx context.Context, deliveryID string, expected *DeliveryOwnerExpectation, frozenDir string, syncState protocol.RyugiSyncState, bindings []protocol.RyugiBindingView) ([]protocol.RyugiBindingView, *protocol.EventRecord, error) {
	now := time.Now().UnixMilli()
	var saved []protocol.RyugiBindingView
	var emitted *protocol.EventRecord

	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		if err := checkDeliveryCleanupPendingTx(ctx, tx, deliveryID); err != nil {
			return err
		}

		var projectID, taskID, headSHA string
		var archivedAt sql.NullInt64
		err := tx.QueryRowContext(ctx, `
			SELECT d.project_id, d.task_id, d.head_sha, t.archived_at
			FROM deliveries d
			JOIN tasks t ON t.task_id = d.task_id
			WHERE d.delivery_id = ?
		`, deliveryID).Scan(&projectID, &taskID, &headSHA, &archivedAt)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if expected != nil {
			if projectID != expected.ProjectID || taskID != expected.TaskID || headSHA != expected.HeadSHA {
				return fmt.Errorf("%w: delivery %s identity changed during registration", ErrOwnershipMismatch, deliveryID)
			}
		}

		activeInt := 1
		if archivedAt.Valid {
			activeInt = 0
		}

		var frozenVal any
		if frozenDir != "" {
			frozenVal = frozenDir
		}
		_, err = tx.ExecContext(ctx, `
			UPDATE deliveries SET frozen_snapshot_dir = COALESCE(?, frozen_snapshot_dir), ryugi_sync_state = ?
			WHERE delivery_id = ?
		`, frozenVal, string(syncState), deliveryID)
		if err != nil {
			return err
		}

		for _, b := range bindings {
			bid := b.BindingID
			if bid == "" {
				bid = newID("ryg")
			}
			_, err := tx.ExecContext(ctx, `
				INSERT INTO ryugi_bindings (
					binding_id, delivery_id, project_id, task_id, frozen_project_dir,
					artifact_locator, derived_artifact_id, open_url, active, created_at, updated_at
				) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
				ON CONFLICT(delivery_id, artifact_locator) DO UPDATE SET
					frozen_project_dir = excluded.frozen_project_dir,
					derived_artifact_id = excluded.derived_artifact_id,
					open_url = excluded.open_url,
					active = excluded.active,
					updated_at = excluded.updated_at
			`, bid, deliveryID, projectID, taskID, b.FrozenProjectDir,
				b.ArtifactLocator, b.DerivedArtifactID, b.OpenURL, activeInt, now, now)
			if err != nil {
				return fmt.Errorf("upsert ryugi binding %s: %w", b.ArtifactLocator, err)
			}
		}

		rows, err := tx.QueryContext(ctx, `
			SELECT binding_id, delivery_id, project_id, task_id, frozen_project_dir,
			       artifact_locator, derived_artifact_id, open_url,
			       last_thread_receipt, last_changes_receipt, active, created_at, updated_at
			FROM ryugi_bindings
			WHERE delivery_id = ?
			ORDER BY artifact_locator ASC
		`, deliveryID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			rb, err := scanRyugiBinding(rows)
			if err != nil {
				return err
			}
			saved = append(saved, rb)
		}
		if err := rows.Err(); err != nil {
			return err
		}

		ev, err := insertEventTx(ctx, tx, eventInsert{
			StreamID:   "task:" + taskID,
			ProjectID:  projectID,
			TaskID:     taskID,
			ActorKind:  protocol.ActorRyugi,
			ActorID:    "ryugi-bridge",
			Kind:       protocol.EventDeliveryRyugiUpdated,
			Visibility: protocol.VisibilityTimeline,
			Payload: map[string]any{
				"deliveryId":     deliveryID,
				"ryugiSyncState": syncState,
				"bindingCount":   len(saved),
			},
			CreatedAt: now,
		})
		if err != nil {
			return err
		}
		emitted = &ev
		return nil
	})
	return saved, emitted, err
}

// ListRyugiBindings lists either all active bindings (deliveryID == "") or bindings for one delivery.
// When activeOnly is true, archived tasks are always excluded so background polling never resumes for archived work.
func (s *Store) ListRyugiBindings(ctx context.Context, deliveryID string, activeOnly bool) ([]RyugiBindingRecord, error) {
	query := `
		SELECT rb.binding_id, rb.delivery_id, rb.project_id, rb.task_id, rb.frozen_project_dir,
		       rb.artifact_locator, rb.derived_artifact_id, rb.open_url,
		       rb.last_thread_receipt, rb.last_changes_receipt, rb.last_state_hashes,
		       rb.active, rb.created_at, rb.updated_at
		FROM ryugi_bindings rb
		JOIN tasks t ON t.task_id = rb.task_id
	`
	var clauses []string
	var args []any
	if deliveryID != "" {
		clauses = append(clauses, "rb.delivery_id = ?")
		args = append(args, deliveryID)
	}
	if activeOnly {
		clauses = append(clauses, "rb.active = 1", "t.archived_at IS NULL")
	}
	if len(clauses) > 0 {
		query += " WHERE " + strings.Join(clauses, " AND ")
	}
	query += " ORDER BY rb.updated_at DESC"

	rows, err := s.ro.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []RyugiBindingRecord
	for rows.Next() {
		var rec RyugiBindingRecord
		var lastThread, lastChanges sql.NullString
		var hashesJSON string
		var active int
		if err := rows.Scan(
			&rec.BindingID, &rec.DeliveryID, &rec.ProjectID, &rec.TaskID, &rec.FrozenProjectDir,
			&rec.ArtifactLocator, &rec.DerivedArtifactID, &rec.OpenURL,
			&lastThread, &lastChanges, &hashesJSON,
			&active, &rec.CreatedAt, &rec.UpdatedAt,
		); err != nil {
			return nil, err
		}
		if lastThread.Valid {
			rec.LastThreadReceipt = lastThread.String
		}
		if lastChanges.Valid {
			rec.LastChangesReceipt = lastChanges.String
		}
		rec.Active = active != 0
		rec.LastStateHashes = map[string]StateHashEntry{}
		_ = json.Unmarshal([]byte(hashesJSON), &rec.LastStateHashes)
		out = append(out, rec)
	}
	return out, rows.Err()
}

// IncomingRyugiAnnotation is a candidate annotation extracted by RyugiBridge.
type IncomingRyugiAnnotation struct {
	ExternalKey string
	Anchor      protocol.AnnotationAnchor
	Body        string
}

// ApplyRyugiSyncBatch atomically persists new Ryugi annotations (INSERT OR IGNORE by external_key),
// emits annotation.created ONLY for actually inserted rows, and updates binding receipts/state hashes.
// RyugiBridge MUST call this and observe COMMIT success BEFORE acking any Ryugi receipt!
func (s *Store) ApplyRyugiSyncBatch(
	ctx context.Context,
	binding RyugiBindingRecord,
	incoming []IncomingRyugiAnnotation,
	newStateHashes map[string]StateHashEntry,
	threadReceipt string,
	changesReceipt string,
) (int, []protocol.EventRecord, error) {
	now := time.Now().UnixMilli()
	insertedCount := 0
	var emitted []protocol.EventRecord

	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		// Re-verify inside the write transaction that the binding is still active and its task
		// is not archived so concurrent archive/delete never receives late annotations or loses receipts.
		var bindingActive int
		var taskArchived sql.NullInt64
		if err := tx.QueryRowContext(ctx, `
			SELECT rb.active, t.archived_at
			FROM ryugi_bindings rb
			JOIN tasks t ON t.task_id = rb.task_id
			WHERE rb.binding_id = ?
		`, binding.BindingID).Scan(&bindingActive, &taskArchived); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("%w: ryugi binding %s", ErrNotFound, binding.BindingID)
			}
			return err
		}
		if bindingActive == 0 || taskArchived.Valid {
			return fmt.Errorf("%w: ryugi binding %s is inactive or task is archived", ErrTaskArchived, binding.BindingID)
		}

		for _, item := range incoming {
			annID := newID("ann")
			anchorBytes, err := json.Marshal(item.Anchor)
			if err != nil {
				return err
			}
			res, err := tx.ExecContext(ctx, `
				INSERT OR IGNORE INTO annotations (
					annotation_id, project_id, task_id, delivery_id, source, external_key,
					anchor_json, body, status, created_at
				) VALUES (?, ?, ?, ?, 'ryugi', ?, ?, ?, 'open', ?)
			`, annID, binding.ProjectID, binding.TaskID, binding.DeliveryID,
				item.ExternalKey, string(anchorBytes), item.Body, now)
			if err != nil {
				return fmt.Errorf("insert ryugi annotation %s: %w", item.ExternalKey, err)
			}
			n, _ := res.RowsAffected()
			if n > 0 {
				insertedCount++
				ev, err := insertEventTx(ctx, tx, eventInsert{
					StreamID:   "task:" + binding.TaskID,
					ProjectID:  binding.ProjectID,
					TaskID:     binding.TaskID,
					ActorKind:  protocol.ActorRyugi,
					ActorID:    "ryugi-bridge",
					Kind:       protocol.EventAnnotationCreated,
					Visibility: protocol.VisibilityTimeline,
					Payload: map[string]any{
						"annotationId": annID,
						"deliveryId":   binding.DeliveryID,
						"source":       protocol.AnnotationSourceRyugi,
						"anchor":       item.Anchor,
						"body":         item.Body,
					},
					CreatedAt: now,
				})
				if err != nil {
					return err
				}
				emitted = append(emitted, ev)
			}
		}

		if newStateHashes == nil {
			newStateHashes = binding.LastStateHashes
		}
		if newStateHashes == nil {
			newStateHashes = map[string]StateHashEntry{}
		}
		keys := make([]string, 0, len(newStateHashes))
		for k := range newStateHashes {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		hashesBytes, err := json.Marshal(newStateHashes)
		if err != nil {
			return err
		}

		finalThreadReceipt := binding.LastThreadReceipt
		if threadReceipt != "" {
			finalThreadReceipt = threadReceipt
		}
		finalChangesReceipt := binding.LastChangesReceipt
		if changesReceipt != "" {
			finalChangesReceipt = changesReceipt
		}
		var trVal, crVal any
		if finalThreadReceipt != "" {
			trVal = finalThreadReceipt
		}
		if finalChangesReceipt != "" {
			crVal = finalChangesReceipt
		}

		_, err = tx.ExecContext(ctx, `
			UPDATE ryugi_bindings
			SET last_thread_receipt = ?, last_changes_receipt = ?, last_state_hashes = ?, updated_at = ?
			WHERE binding_id = ?
		`, trVal, crVal, string(hashesBytes), now, binding.BindingID)
		return err
	})
	return insertedCount, emitted, err
}

// ListPendingDeliveryCleanups returns all delivery IDs waiting for frozen directory cleanup.
func (s *Store) ListPendingDeliveryCleanups(ctx context.Context) ([]string, error) {
	var out []string
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT delivery_id FROM pending_delivery_cleanups ORDER BY created_at ASC`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return err
			}
			id = strings.TrimSpace(id)
			if id != "" {
				out = append(out, id)
			}
		}
		return rows.Err()
	})
	return out, err
}

// HasPendingDeliveryCleanup reports whether deliveryID currently has an unfinished cleanup record.
func (s *Store) HasPendingDeliveryCleanup(ctx context.Context, deliveryID string) (bool, error) {
	var exists int
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM pending_delivery_cleanups WHERE delivery_id = ?`, deliveryID).Scan(&exists)
	})
	return exists > 0, err
}

// ShouldCleanupDeliveryDir verifies inside a single transaction that deliveryID is still in
// pending_delivery_cleanups AND has no active row in deliveries (preventing stale cleanup from
// ever deleting a re-imported delivery snapshot).
func (s *Store) ShouldCleanupDeliveryDir(ctx context.Context, deliveryID string) (bool, error) {
	var pendingCount, activeDlvCount int
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM pending_delivery_cleanups WHERE delivery_id = ?`, deliveryID).Scan(&pendingCount); err != nil {
			return err
		}
		if pendingCount == 0 {
			return nil
		}
		return tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM deliveries WHERE delivery_id = ?`, deliveryID).Scan(&activeDlvCount)
	})
	if err != nil {
		return false, err
	}
	return pendingCount > 0 && activeDlvCount == 0, nil
}

// ClearPendingDeliveryCleanup removes deliveryID from pending_delivery_cleanups after its frozen dir is gone.
func (s *Store) ClearPendingDeliveryCleanup(ctx context.Context, deliveryID string) error {
	return s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM pending_delivery_cleanups WHERE delivery_id = ?`, deliveryID)
		return err
	})
}

// checkDeliveryCleanupPendingTx MUST be called inside the same BEGIN IMMEDIATE write transaction
// before any INSERT INTO deliveries so no manual import, runner outbox, or folder promotion can
// reuse a delivery_id whose previous frozen snapshot directory has not yet been cleaned up.
func checkDeliveryCleanupPendingTx(ctx context.Context, tx *sql.Tx, deliveryID string) error {
	deliveryID = strings.TrimSpace(deliveryID)
	if deliveryID == "" {
		return nil
	}
	var count int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM pending_delivery_cleanups WHERE delivery_id = ?`, deliveryID).Scan(&count); err != nil {
		return err
	}
	if count > 0 {
		return fmt.Errorf("%w: delivery %s still has pending snapshot cleanup", ErrDeliveryCleanupPending, deliveryID)
	}
	return nil
}
