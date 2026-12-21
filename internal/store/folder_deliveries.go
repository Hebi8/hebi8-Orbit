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

// UpdateMachineMetadata updates display_alias, role, allowed_roots_json, and/or ssh_alias on a machine.
func (s *Store) UpdateMachineMetadata(ctx context.Context, machineID string, req protocol.UpdateMachineRequest, actorID string) (protocol.EventRecord, error) {
	now := time.Now().UnixMilli()
	var ev protocol.EventRecord
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		removedSet, err := loadRemovedMachinesSetTx(ctx, tx)
		if err != nil {
			return err
		}
		if removedSet[machineID] {
			return fmt.Errorf("%w: machine %s", ErrNotFound, machineID)
		}
		var curAlias, curRole, curRootsJSON string
		var curSSHAlias sql.NullString
		err = tx.QueryRowContext(ctx, `
			SELECT display_alias, role, allowed_roots_json, ssh_alias FROM machines WHERE machine_id = ?
		`, machineID).Scan(&curAlias, &curRole, &curRootsJSON, &curSSHAlias)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: machine %s", ErrNotFound, machineID)
		}
		if err != nil {
			return err
		}
		if req.DisplayAlias != nil {
			curAlias = strings.TrimSpace(*req.DisplayAlias)
		}
		if req.Role != nil {
			if !req.Role.IsValid() {
				return fmt.Errorf("%w: invalid machine role %q", ErrInvalidInput, *req.Role)
			}
			curRole = string(*req.Role)
		}
		if req.AllowedRoots != nil {
			cleaned := make([]string, 0, len(req.AllowedRoots))
			seen := map[string]bool{}
			for _, r := range req.AllowedRoots {
				t := strings.TrimSpace(r)
				if t == "" || seen[t] {
					continue
				}
				seen[t] = true
				cleaned = append(cleaned, t)
			}
			b, err := json.Marshal(cleaned)
			if err != nil {
				return err
			}
			curRootsJSON = string(b)
		}
		if req.SSHAlias != nil {
			curSSHAlias = sql.NullString{String: strings.TrimSpace(*req.SSHAlias), Valid: true}
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE machines
			SET display_alias = ?, role = ?, allowed_roots_json = ?, ssh_alias = ?, updated_at = ?
			WHERE machine_id = ?
		`, curAlias, curRole, curRootsJSON, curSSHAlias, now, machineID); err != nil {
			return err
		}
		if curSSHAlias.Valid {
			_, _ = tx.ExecContext(ctx, `UPDATE registry_machines SET role = ?, ssh_alias = ? WHERE machine_id = ?`, curRole, curSSHAlias.String, machineID)
		} else {
			_, _ = tx.ExecContext(ctx, `UPDATE registry_machines SET role = ? WHERE machine_id = ?`, curRole, machineID)
		}
		payload := map[string]any{
			"machineId":    machineID,
			"displayAlias": curAlias,
			"role":         curRole,
		}
		if curSSHAlias.Valid {
			payload["sshAlias"] = curSSHAlias.String
		}
		var err2 error
		ev, err2 = insertEventTx(ctx, tx, eventInsert{
			StreamID:   "global",
			ActorKind:  protocol.ActorHuman,
			ActorID:    actorID,
			Kind:       protocol.EventMachineStateChanged,
			Visibility: protocol.VisibilityTimeline,
			Payload:    payload,
			CreatedAt:  now,
		})
		return err2
	})
	return ev, err
}

// UpdateMachineOS persists self-reported OS (e.g. "darwin", "linux") reported in runner.hello.
func (s *Store) UpdateMachineOS(ctx context.Context, machineID, osName string) error {
	osName = strings.TrimSpace(osName)
	if machineID == "" || osName == "" {
		return nil
	}
	return s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE machines SET os_name = ? WHERE machine_id = ?`, osName, machineID)
		return err
	})
}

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

// GetMachineAllowedRoots returns any custom allowed roots saved for a machine.
func (s *Store) GetMachineAllowedRoots(ctx context.Context, machineID string) []string {
	var raw string
	if err := s.ro.QueryRowContext(ctx, `SELECT allowed_roots_json FROM machines WHERE machine_id = ?`, machineID).Scan(&raw); err != nil {
		return nil
	}
	var roots []string
	_ = json.Unmarshal([]byte(raw), &roots)
	return roots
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
