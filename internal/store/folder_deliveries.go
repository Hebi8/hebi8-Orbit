package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"strings"
	"time"
)

// SaveAttemptFolderChanges persists lightweight in-place plain-folder change summaries on an attempt.
func (s *Store) SaveAttemptFolderChanges(ctx context.Context, attemptID string, changes protocol.FolderChangesSummary) error {
	if changes.Files == nil {
		changes.Files = []protocol.FolderChangeItem{}
	}
	b, err := json.Marshal(changes)
	if err != nil {
		return err
	}
	return s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE attempts SET folder_changes_json = ? WHERE attempt_id = ?`, string(b), attemptID)
		return err
	})
}

// MarkAttemptFolderChangesPromoted marks an attempt's folderChanges as promoted into Artifacts.
func (s *Store) MarkAttemptFolderChangesPromoted(ctx context.Context, attemptID string) error {
	return s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		var raw sql.NullString
		if err := tx.QueryRowContext(ctx, `SELECT folder_changes_json FROM attempts WHERE attempt_id = ?`, attemptID).Scan(&raw); err != nil {
			return err
		}
		if !raw.Valid || strings.TrimSpace(raw.String) == "" {
			return nil
		}
		var fc protocol.FolderChangesSummary
		if err := json.Unmarshal([]byte(raw.String), &fc); err != nil {
			return err
		}
		fc.Promoted = true
		b, err := json.Marshal(fc)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE attempts SET folder_changes_json = ? WHERE attempt_id = ?`, string(b), attemptID)
		return err
	})
}

// GetTaskLocationTarget reads the explicit part_id and location_id stored on a task (if any).
func (s *Store) GetTaskLocationTarget(ctx context.Context, taskID string) (string, string, error) {
	var partID, locationID sql.NullString
	err := s.ro.QueryRowContext(ctx, `SELECT part_id, location_id FROM tasks WHERE task_id = ?`, taskID).Scan(&partID, &locationID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", ErrNotFound
	}
	return partID.String, locationID.String, err
}

// PromoteAttemptFolderDelivery atomically creates a DeliveryWorkspaceSnapshot carrying the promoted
// plain-folder files as content-addressed blobs, increments blob ref_counts, marks folderChanges.promoted=true,
// and emits delivery.published so promoted files appear immediately in Artifacts.
func (s *Store) PromoteAttemptFolderDelivery(
	ctx context.Context,
	att AttemptRecord,
	repoIdentity string,
	summary string,
	blobs []protocol.BlobManifestItem,
	filesChanged int,
	insertions int,
	deletions int,
	actorID string,
) (protocol.DeliveryView, protocol.EventRecord, error) {
	var dlv protocol.DeliveryView
	var ev protocol.EventRecord
	now := time.Now().UnixMilli()
	dlvID := newID("dlv")
	gitRef := "refs/orbit/folder/" + dlvID
	manifest := protocol.DeliveryManifest{
		FilesChanged: filesChanged,
		Insertions:   insertions,
		Deletions:    deletions,
		Blobs:        blobs,
		WorktreePath: att.WorktreePath,
	}
	manifestBytes, err := json.Marshal(manifest)
	if err != nil {
		return dlv, ev, err
	}

	err = s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		if err := checkDeliveryCleanupPendingTx(ctx, tx, dlvID); err != nil {
			return err
		}
		seen := map[string]bool{}
		for _, b := range blobs {
			if seen[b.SHA256] {
				continue
			}
			seen[b.SHA256] = true
			if _, err := tx.ExecContext(ctx, `UPDATE delivery_blobs SET ref_count = ref_count + 1 WHERE sha256 = ?`, b.SHA256); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO deliveries (
				delivery_id, project_id, task_id, attempt_id, source_machine_id,
				repo_identity, base_sha, head_sha, git_ref, kind, summary,
				manifest_json, verified_machines_json, ryugi_sync_state, late_arrival, pinned, created_at
			) VALUES (?, ?, ?, ?, ?, ?, '', '', ?, ?, ?, ?, '{}', 'none', 0, 1, ?)
		`, dlvID, att.ProjectID, att.TaskID, att.AttemptID, att.MachineID,
			repoIdentity, gitRef, string(protocol.DeliveryWorkspaceSnapshot), summary,
			string(manifestBytes), now); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE tasks
			SET latest_delivery_id = ?, version = version + 1, ready_version = ready_version + 1,
			    updated_at = MAX(?, updated_at + 1)
			WHERE task_id = ?
		`, dlvID, now, att.TaskID); err != nil {
			return err
		}
		var rawFC sql.NullString
		if err := tx.QueryRowContext(ctx, `SELECT folder_changes_json FROM attempts WHERE attempt_id = ?`, att.AttemptID).Scan(&rawFC); err == nil && rawFC.Valid && rawFC.String != "" {
			var fc protocol.FolderChangesSummary
			if json.Unmarshal([]byte(rawFC.String), &fc) == nil {
				fc.Promoted = true
				if b, mErr := json.Marshal(fc); mErr == nil {
					_, _ = tx.ExecContext(ctx, `UPDATE attempts SET folder_changes_json = ?, output_delivery_id = COALESCE(NULLIF(output_delivery_id, ''), ?) WHERE attempt_id = ?`, string(b), dlvID, att.AttemptID)
				}
			}
		}
		ev, err = insertEventTx(ctx, tx, eventInsert{
			StreamID:   "task:" + att.TaskID,
			ProjectID:  att.ProjectID,
			TaskID:     att.TaskID,
			AttemptID:  att.AttemptID,
			ActorKind:  protocol.ActorHuman,
			ActorID:    actorID,
			Kind:       protocol.EventDeliveryPublished,
			Visibility: protocol.VisibilityTimeline,
			Payload: map[string]any{
				"deliveryId": dlvID,
				"kind":       protocol.DeliveryWorkspaceSnapshot,
				"summary":    summary,
				"promoted":   true,
			},
			CreatedAt: now,
		})
		if err != nil {
			return err
		}
		promSum := fmt.Sprintf("已归档工作区快照 %s", dlvID)
		if s := compactOneLineSummary(summary, 200); s != "" {
			promSum += ": " + s
		}
		return touchHumanParticipatedEventTx(ctx, tx, att.TaskID, ev.Seq, promSum)
	})
	if err != nil {
		return dlv, ev, err
	}
	dlv = protocol.DeliveryView{
		DeliveryID:      dlvID,
		ProjectID:       att.ProjectID,
		TaskID:          att.TaskID,
		AttemptID:       att.AttemptID,
		SourceMachineID: att.MachineID,
		RepoIdentity:    repoIdentity,
		GitRef:          gitRef,
		Kind:            protocol.DeliveryWorkspaceSnapshot,
		Summary:         summary,
		Manifest:        manifest,
		RyugiSyncState:  protocol.RyugiSyncNone,
		Pinned:          true,
		CreatedAt:       now,
	}
	return dlv, ev, nil
}
