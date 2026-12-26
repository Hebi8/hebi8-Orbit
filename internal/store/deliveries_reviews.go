package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// ManualImportParams contains validated inputs for atomic Phase 0 manual delivery import.
type ManualImportParams struct {
	DeliveryID      string
	ProjectID       string
	TaskID          string
	Title           string
	Summary         string
	SourceMachineID string
	RepoIdentity    string
	BaseSHA         string
	HeadSHA         string
	GitRef          string
	Kind            protocol.DeliveryKind
	Manifest        protocol.DeliveryManifest
	WorktreePath    string
	IdempotencyKey  string
	ActorID         string
}

// ManualImportResult holds all created rows and emitted events for WS fan-out.
type ManualImportResult struct {
	Task      protocol.TaskSummary
	Attempt   protocol.AttemptView
	Delivery  protocol.DeliveryView
	InboxItem protocol.InboxItemView
	Created   bool
	Events    []protocol.EventRecord
}

// CreateManualImportDelivery atomically creates/updates a manual Task, a manual Attempt,
// an immutable Delivery, unified timeline/inbox events, and a delivery_review inbox card.
// Re-submitting the same deliveryId with identical immutable fields is idempotent (Created=false);
// any mismatch in projectId/taskId/baseSha/headSha/gitRef returns ErrConflict.
func (s *Store) CreateManualImportDelivery(ctx context.Context, p ManualImportParams) (ManualImportResult, error) {
	var res ManualImportResult
	now := time.Now().UnixMilli()

	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		resolvedKind := resolveDeliveryKind(p.Kind, p.Manifest)

		// Check if delivery already exists (strict immutable metadata + canonical manifest validation)
		var existingProjectID, existingTaskID, existingAttemptID, existingBaseSHA, existingHeadSHA, existingGitRef, existingKind, existingSummary, existingManifestJSON string
		err := tx.QueryRowContext(ctx, `
			SELECT project_id, task_id, attempt_id, base_sha, head_sha, git_ref, kind, summary, manifest_json
			FROM deliveries WHERE delivery_id = ?
		`, p.DeliveryID).Scan(
			&existingProjectID, &existingTaskID, &existingAttemptID,
			&existingBaseSHA, &existingHeadSHA, &existingGitRef,
			&existingKind, &existingSummary, &existingManifestJSON,
		)
		if err == nil {
			var existingManifest protocol.DeliveryManifest
			_ = json.Unmarshal([]byte(existingManifestJSON), &existingManifest)
			if existingProjectID != p.ProjectID ||
				(p.TaskID != "" && existingTaskID != p.TaskID) ||
				existingBaseSHA != p.BaseSHA ||
				existingHeadSHA != p.HeadSHA ||
				existingGitRef != p.GitRef ||
				existingKind != string(resolvedKind) ||
				existingSummary != p.Summary ||
				canonicalManifestJSON(existingManifest) != canonicalManifestJSON(p.Manifest) {
				return fmt.Errorf("%w: delivery %s already exists with different immutable metadata", ErrConflict, p.DeliveryID)
			}
			res.Created = false
			return loadManualImportExisting(ctx, tx, existingTaskID, existingAttemptID, p.DeliveryID, &res)
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}

		// Atomically reject reusing a delivery_id whose previous frozen snapshot still awaits cleanup.
		if err := checkDeliveryCleanupPendingTx(ctx, tx, p.DeliveryID); err != nil {
			return err
		}

		// Verify and increment ref_count once per distinct blob sha256 referenced by this new delivery
		distinctBlobs := map[string]int64{}
		for _, b := range p.Manifest.Blobs {
			if prevSize, dup := distinctBlobs[b.SHA256]; dup && prevSize != b.Size {
				return fmt.Errorf("%w: conflicting sizes for blob %s", ErrBlobMismatch, b.SHA256)
			}
			distinctBlobs[b.SHA256] = b.Size
		}
		for sha, expectedSize := range distinctBlobs {
			var actualSize int64
			err := tx.QueryRowContext(ctx, `SELECT size_bytes FROM delivery_blobs WHERE sha256 = ?`, sha).Scan(&actualSize)
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("%w: blob %s not uploaded", ErrBlobMismatch, sha)
			}
			if err != nil {
				return err
			}
			if actualSize != expectedSize {
				return fmt.Errorf("%w: blob %s size mismatch (stored=%d manifest=%d)", ErrBlobMismatch, sha, actualSize, expectedSize)
			}
			if _, err := tx.ExecContext(ctx, `UPDATE delivery_blobs SET ref_count = ref_count + 1 WHERE sha256 = ?`, sha); err != nil {
				return err
			}
		}

		// Ensure source machine exists; if omitted, pick first local_ws machine or any machine.
		machineID := p.SourceMachineID
		if machineID == "" {
			err := tx.QueryRowContext(ctx, `
				SELECT machine_id FROM machines
				ORDER BY CASE WHEN transport_mode = 'local_ws' THEN 0 ELSE 1 END, machine_id ASC
				LIMIT 1
			`).Scan(&machineID)
			if errors.Is(err, sql.ErrNoRows) {
				machineID = "hub-node"
				_, err = tx.ExecContext(ctx, `
					INSERT INTO machines (machine_id, transport_mode, status, capabilities_json, resources_json, last_seen_at, updated_at)
					VALUES (?, 'local_ws', 'online', '["primary-dev"]', '{}', ?, ?)
				`, machineID, now, now)
				if err != nil {
					return fmt.Errorf("auto-register default machine: %w", err)
				}
			} else if err != nil {
				return err
			}
		} else {
			var exists string
			err := tx.QueryRowContext(ctx, `SELECT machine_id FROM machines WHERE machine_id = ?`, machineID).Scan(&exists)
			if errors.Is(err, sql.ErrNoRows) {
				_, err = tx.ExecContext(ctx, `
					INSERT INTO machines (machine_id, transport_mode, status, capabilities_json, resources_json, last_seen_at, updated_at)
					VALUES (?, 'local_ws', 'online', '["primary-dev"]', '{}', ?, ?)
				`, machineID, now, now)
				if err != nil {
					return fmt.Errorf("register source machine %s: %w", machineID, err)
				}
			} else if err != nil {
				return err
			}
		}

		taskID := p.TaskID
		createdNewTask := false
		if taskID != "" {
			var ownerProject string
			err := tx.QueryRowContext(ctx, `SELECT project_id FROM tasks WHERE task_id = ?`, taskID).Scan(&ownerProject)
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("%w: task %s", ErrNotFound, taskID)
			}
			if err != nil {
				return err
			}
			if ownerProject != p.ProjectID {
				return fmt.Errorf("%w: task %s belongs to project %s, not %s", ErrOwnershipMismatch, taskID, ownerProject, p.ProjectID)
			}
		} else {
			taskID = newID("tsk")
			createdNewTask = true
			title := strings.TrimSpace(p.Title)
			if title == "" {
				title = strings.TrimSpace(p.Summary)
			}
			if title == "" {
				title = "Manual Delivery " + p.DeliveryID
			}
			if len(title) > 120 {
				title = title[:120]
			}
			goal := strings.TrimSpace(p.Summary)
			if goal == "" {
				goal = title
			}
			var idemp any
			if p.IdempotencyKey != "" {
				idemp = p.IdempotencyKey
			}
			_, err := tx.ExecContext(ctx, `
				INSERT INTO tasks (
					task_id, project_id, title, goal, required_capability, required_resources,
					preferred_adapter, desired_config_json, state, created_by, idempotency_key,
					version, created_at, updated_at
				) VALUES (?, ?, ?, ?, 'primary-dev', '[]', 'manual', '{}', 'in_review', 'cli', ?, 1, ?, ?)
			`, taskID, p.ProjectID, title, goal, idemp, now, now)
			if err != nil {
				return fmt.Errorf("insert manual task: %w", err)
			}
		}

		var nextAttemptNo int
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(attempt_no), 0) + 1 FROM attempts WHERE task_id = ?`, taskID).Scan(&nextAttemptNo); err != nil {
			return err
		}

		attemptID := newID("att")
		leaseToken := randomHex(16)
		var worktreeVal any
		if p.WorktreePath != "" {
			worktreeVal = p.WorktreePath
		}
		_, err = tx.ExecContext(ctx, `
			INSERT INTO attempts (
				attempt_id, task_id, project_id, attempt_no, machine_id, adapter,
				trigger_kind, trigger_payload_json, worktree_path, base_sha, output_delivery_id, pinned_input_delivery,
				state, completion_source, lease_token, lease_expires_at, started_at, finished_at
			) VALUES (?, ?, ?, ?, ?, 'manual', 'manual_import', '{}', ?, ?, ?, 1, 'succeeded', 'manual_import', ?, ?, ?, ?)
		`, attemptID, taskID, p.ProjectID, nextAttemptNo, machineID, worktreeVal, p.BaseSHA, p.DeliveryID, leaseToken, now, now, now)
		if err != nil {
			return fmt.Errorf("insert manual attempt: %w", err)
		}

		ryugiSyncState := protocol.RyugiSyncNone
		if len(p.Manifest.RyugiArtifacts) > 0 {
			ryugiSyncState = protocol.RyugiSyncPending
		}

		kind := resolvedKind

		manifestBytes, err := json.Marshal(normalizeManifest(p.Manifest))
		if err != nil {
			return err
		}

		_, err = tx.ExecContext(ctx, `
			INSERT INTO deliveries (
				delivery_id, project_id, task_id, attempt_id, source_machine_id,
				repo_identity, base_sha, head_sha, git_ref, kind, summary,
				manifest_json, verified_machines_json, ryugi_sync_state, late_arrival, pinned, created_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, '{}', ?, 0, 1, ?)
		`, p.DeliveryID, p.ProjectID, taskID, attemptID, machineID,
			p.RepoIdentity, p.BaseSHA, p.HeadSHA, p.GitRef, string(kind), p.Summary,
			string(manifestBytes), string(ryugiSyncState), now)
		if err != nil {
			return fmt.Errorf("insert delivery: %w", err)
		}

		// Update task pointers & state
		_, err = tx.ExecContext(ctx, `
			UPDATE tasks
			SET state = 'in_review', latest_delivery_id = ?, version = version + 1,
			    ready_version = ready_version + 1, updated_at = MAX(?, updated_at + 1)
			WHERE task_id = ?
		`, p.DeliveryID, now, taskID)
		if err != nil {
			return fmt.Errorf("update task latest_delivery_id: %w", err)
		}

		actorID := p.ActorID
		if actorID == "" {
			actorID = "orbit-cli"
		}

		if createdNewTask {
			ev, err := insertEventTx(ctx, tx, eventInsert{
				StreamID:   "task:" + taskID,
				ProjectID:  p.ProjectID,
				TaskID:     taskID,
				ActorKind:  protocol.ActorHuman,
				ActorID:    actorID,
				Kind:       protocol.EventTaskCreated,
				Visibility: protocol.VisibilityTimeline,
				Payload: map[string]any{
					"title":   p.Title,
					"summary": p.Summary,
					"adapter": protocol.AdapterManual,
				},
				CreatedAt: now,
			})
			if err != nil {
				return err
			}
			res.Events = append(res.Events, ev)
		}

		evPub, err := insertEventTx(ctx, tx, eventInsert{
			StreamID:   "task:" + taskID,
			ProjectID:  p.ProjectID,
			TaskID:     taskID,
			AttemptID:  attemptID,
			ActorKind:  protocol.ActorHuman,
			ActorID:    actorID,
			Kind:       protocol.EventDeliveryPublished,
			Visibility: protocol.VisibilityInbox,
			Payload: map[string]any{
				"deliveryId":     p.DeliveryID,
				"baseSha":        p.BaseSHA,
				"headSha":        p.HeadSHA,
				"filesChanged":   p.Manifest.FilesChanged,
				"insertions":     p.Manifest.Insertions,
				"deletions":      p.Manifest.Deletions,
				"ryugiArtifacts": p.Manifest.RyugiArtifacts,
				"summary":        p.Summary,
			},
			CreatedAt: now,
		})
		if err != nil {
			return err
		}
		res.Events = append(res.Events, evPub)
		if err := upsertHumanParticipatedTaskTx(ctx, tx, taskID, now); err != nil {
			return err
		}
		if err := advanceHumanAckSeqTx(ctx, tx, taskID, evPub.Seq); err != nil {
			return err
		}
		manualSum := fmt.Sprintf("手动导入交付 %s", p.DeliveryID)
		if s := compactOneLineSummary(p.Summary, 200); s != "" {
			manualSum += ": " + s
		}
		if err := touchHumanParticipatedEventTx(ctx, tx, taskID, evPub.Seq, manualSum); err != nil {
			return err
		}

		// Upsert deterministic delivery_review inbox item in the SAME transaction
		inboxID := "inb:dlv:" + p.DeliveryID
		shortHead := p.HeadSHA
		if len(shortHead) > 7 {
			shortHead = shortHead[:7]
		}
		inboxTitle := fmt.Sprintf("待审交付 · %s (%s)", p.ProjectID, shortHead)
		inboxSummary := p.Summary
		if inboxSummary == "" {
			inboxSummary = fmt.Sprintf("+%d -%d · %d files", p.Manifest.Insertions, p.Manifest.Deletions, p.Manifest.FilesChanged)
		}
		_, err = tx.ExecContext(ctx, `
			INSERT INTO inbox_items (
				inbox_id, project_id, task_id, category, ref_id, title, summary,
				priority, state, created_at, updated_at
			) VALUES (?, ?, ?, 'delivery_review', ?, ?, ?, 2, 'open', ?, ?)
			ON CONFLICT(inbox_id) DO UPDATE SET
				title = excluded.title,
				summary = excluded.summary,
				state = 'open',
				updated_at = excluded.updated_at,
				resolved_at = NULL
		`, inboxID, p.ProjectID, taskID, p.DeliveryID, inboxTitle, inboxSummary, now, now)
		if err != nil {
			return fmt.Errorf("upsert inbox_items: %w", err)
		}

		res.Created = true
		return loadManualImportExisting(ctx, tx, taskID, attemptID, p.DeliveryID, &res)
	})
	return res, err
}

func loadManualImportExisting(ctx context.Context, tx *sql.Tx, taskID, attemptID, deliveryID string, res *ManualImportResult) error {
	row := tx.QueryRowContext(ctx, taskSummarySelectSQL+`
		WHERE t.task_id = ?
	`, taskID)
	task, err := scanTaskSummary(row)
	if err != nil {
		return err
	}
	res.Task = task

	aRow := tx.QueryRowContext(ctx, `
		SELECT attempt_id, task_id, project_id, attempt_no, machine_id, adapter,
		       part_id, location_id, isolation, folder_changes_json, token_usage_json,
		       trigger_kind, trigger_payload_json, desired_config_json, worktree_path, base_sha, output_delivery_id,
		       state, completion_source, error_code, error_detail,
		       execution_disposition, late_terminal_state, late_completed_at, session_reset_reason,
		       turn_presence_mode,
		       dispatched_at, runner_received_at, last_renewed_at, pending_outbox_at, reconciled_at,
		       started_at, finished_at
		FROM attempts WHERE attempt_id = ?
	`, attemptID)
	att, err := scanAttemptView(aRow)
	if err != nil {
		return err
	}
	refineAttemptInitiatorFromTask(&att, res.Task.ParentTaskID, res.Task.DelegatedByAttemptID, res.Task.CreatedBy, res.Task.Goal)
	res.Attempt = att

	dRow := tx.QueryRowContext(ctx, `
		SELECT d.delivery_id, d.project_id, d.task_id, d.attempt_id, d.source_machine_id,
		       d.repo_identity, d.base_sha, d.head_sha, d.git_ref, d.kind, d.summary,
		       d.manifest_json, d.frozen_snapshot_dir, d.ryugi_sync_state,
		       d.late_arrival, d.pinned, d.created_at,
		       (SELECT COUNT(*) FROM annotations an WHERE an.delivery_id = d.delivery_id AND an.status = 'open') AS open_ann
		FROM deliveries d WHERE d.delivery_id = ?
	`, deliveryID)
	dlv, err := scanDeliveryView(dRow)
	if err != nil {
		return err
	}
	res.Delivery = dlv

	iRow := tx.QueryRowContext(ctx, `
		SELECT i.inbox_id, i.project_id, i.task_id, i.category, i.ref_id, i.title, i.summary,
		       i.priority, i.state, i.created_at, i.updated_at, i.resolved_at,
		       COALESCE(t.ready_version, 0), COALESCE(MIN(t.seen_ready_version, t.ready_version), 0)
		FROM inbox_items i
		LEFT JOIN tasks t ON t.task_id = i.task_id
		WHERE i.inbox_id = ?
	`, "inb:dlv:"+deliveryID)
	inbox, err := scanInboxItem(iRow)
	if err == nil {
		res.InboxItem = inbox
	}
	return nil
}

// GetDeliveryDetail loads a delivery, its Ryugi bindings, annotations, and owning project.
func (s *Store) GetDeliveryDetail(ctx context.Context, deliveryID string) (protocol.DeliveryView, []protocol.RyugiBindingView, []protocol.AnnotationView, protocol.ProjectView, error) {
	var dlv protocol.DeliveryView
	bindings := []protocol.RyugiBindingView{}
	annotations := []protocol.AnnotationView{}
	var proj protocol.ProjectView

	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		dRow := tx.QueryRowContext(ctx, `
			SELECT d.delivery_id, d.project_id, d.task_id, d.attempt_id, d.source_machine_id,
			       d.repo_identity, d.base_sha, d.head_sha, d.git_ref, d.kind, d.summary,
			       d.manifest_json, d.frozen_snapshot_dir, d.ryugi_sync_state,
			       d.late_arrival, d.pinned, d.created_at,
			       (SELECT COUNT(*) FROM annotations an WHERE an.delivery_id = d.delivery_id AND an.status = 'open') AS open_ann
			FROM deliveries d WHERE d.delivery_id = ?
		`, deliveryID)
		var err error
		dlv, err = scanDeliveryView(dRow)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}

		bRows, err := tx.QueryContext(ctx, `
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
		defer bRows.Close()
		for bRows.Next() {
			b, err := scanRyugiBinding(bRows)
			if err != nil {
				return err
			}
			bindings = append(bindings, b)
		}
		if err := bRows.Err(); err != nil {
			return err
		}
		dlv.RyugiBindings = bindings

		anRows, err := tx.QueryContext(ctx, `
			SELECT annotation_id, project_id, task_id, delivery_id, source, external_key,
			       anchor_json, body, status, triggered_attempt_id, resolution_delivery_id,
			       resolution_note, created_at, resolved_at
			FROM annotations
			WHERE delivery_id = ?
			ORDER BY created_at ASC
		`, deliveryID)
		if err != nil {
			return err
		}
		defer anRows.Close()
		for anRows.Next() {
			an, err := scanAnnotationView(anRows)
			if err != nil {
				return err
			}
			annotations = append(annotations, an)
		}
		if err := anRows.Err(); err != nil {
			return err
		}

		var cfgJSON string
		var archived int
		err = tx.QueryRowContext(ctx, `
			SELECT project_id, display_name, repo_identity, default_branch,
			       mirror_bare_path, config_json, archived, updated_at
			FROM projects WHERE project_id = ?
		`, dlv.ProjectID).Scan(
			&proj.ProjectID, &proj.DisplayName, &proj.RepoIdentity, &proj.DefaultBranch,
			&proj.MirrorBarePath, &cfgJSON, &archived, &proj.UpdatedAt,
		)
		if err != nil {
			return err
		}
		proj.Archived = archived != 0
		var cfg protocol.ProjectConfig
		if err := json.Unmarshal([]byte(cfgJSON), &cfg); err == nil {
			proj.DefaultCapability = cfg.DefaultCapability
			proj.DefaultAdapter = cfg.DefaultAdapter
			proj.IDEScheme = cfg.IDEScheme
			proj.Anchors = cfg.Anchors
		}
		if proj.Anchors == nil {
			proj.Anchors = map[string]protocol.ProjectAnchorConfig{}
		}
		return nil
	})
	return dlv, bindings, annotations, proj, err
}

// CreateAnnotationParams defines inputs to create a delivery-anchored annotation.
type CreateAnnotationParams struct {
	DeliveryID     string
	ClaimedProject string
	ClaimedTask    string
	Source         protocol.AnnotationSource
	ExternalKey    string
	Anchor         protocol.AnnotationAnchor
	Body           string
	ActorKind      protocol.ActorKind
	ActorID        string
}

// CreateAnnotation derives authoritative project_id & task_id from delivery_id,
// rejects any contradictory claimed project/task, deduplicates by ExternalKey,
// and atomically emits annotation.created when newly created.
func (s *Store) CreateAnnotation(ctx context.Context, p CreateAnnotationParams) (protocol.AnnotationView, bool, *protocol.EventRecord, error) {
	var out protocol.AnnotationView
	var created bool
	var emitted *protocol.EventRecord
	now := time.Now().UnixMilli()

	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		var projectID, taskID string
		err := tx.QueryRowContext(ctx, `
			SELECT project_id, task_id FROM deliveries WHERE delivery_id = ?
		`, p.DeliveryID).Scan(&projectID, &taskID)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}

		if p.ClaimedProject != "" && p.ClaimedProject != projectID {
			return fmt.Errorf("%w: delivery %s belongs to project %s, not %s", ErrOwnershipMismatch, p.DeliveryID, projectID, p.ClaimedProject)
		}
		if p.ClaimedTask != "" && p.ClaimedTask != taskID {
			return fmt.Errorf("%w: delivery %s belongs to task %s, not %s", ErrOwnershipMismatch, p.DeliveryID, taskID, p.ClaimedTask)
		}

		if p.ExternalKey != "" {
			row := tx.QueryRowContext(ctx, `
				SELECT annotation_id, project_id, task_id, delivery_id, source, external_key,
				       anchor_json, body, status, triggered_attempt_id, resolution_delivery_id,
				       resolution_note, created_at, resolved_at
				FROM annotations WHERE external_key = ?
			`, p.ExternalKey)
			existing, err := scanAnnotationView(row)
			if err == nil {
				if existing.DeliveryID != p.DeliveryID {
					return fmt.Errorf("%w: idempotency key already bound to another delivery", ErrConflict)
				}
				out = existing
				created = false
				return nil
			} else if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}

		source := p.Source
		if source == "" {
			source = protocol.AnnotationSourceDiffDrawer
		}
		if !source.IsValid() {
			return fmt.Errorf("invalid annotation source %q", source)
		}

		anchorBytes, err := json.Marshal(p.Anchor)
		if err != nil {
			return err
		}
		annID := newID("ann")
		var extKey any
		if p.ExternalKey != "" {
			extKey = p.ExternalKey
		}

		_, err = tx.ExecContext(ctx, `
			INSERT INTO annotations (
				annotation_id, project_id, task_id, delivery_id, source, external_key,
				anchor_json, body, status, created_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, 'open', ?)
		`, annID, projectID, taskID, p.DeliveryID, string(source), extKey, string(anchorBytes), p.Body, now)
		if err != nil {
			return err
		}

		actorKind := p.ActorKind
		if actorKind == "" {
			actorKind = protocol.ActorHuman
		}
		actorID := p.ActorID
		if source == protocol.AnnotationSourceRyugi && actorKind == protocol.ActorHuman {
			actorKind = protocol.ActorRyugi
			if actorID == "" {
				actorID = "ryugi-bridge"
			}
		} else if actorID == "" {
			actorID = string(actorKind)
		}

		ev, err := insertEventTx(ctx, tx, eventInsert{
			StreamID:   "task:" + taskID,
			ProjectID:  projectID,
			TaskID:     taskID,
			ActorKind:  actorKind,
			ActorID:    actorID,
			Kind:       protocol.EventAnnotationCreated,
			Visibility: protocol.VisibilityTimeline,
			Payload: map[string]any{
				"annotationId": annID,
				"deliveryId":   p.DeliveryID,
				"source":       source,
				"anchor":       p.Anchor,
				"body":         p.Body,
			},
			CreatedAt: now,
		})
		if err != nil {
			return err
		}
		if actorKind == protocol.ActorHuman {
			if err := upsertHumanParticipatedTaskTx(ctx, tx, taskID, now); err != nil {
				return err
			}
			if err := advanceHumanAckSeqTx(ctx, tx, taskID, ev.Seq); err != nil {
				return err
			}
		}

		out = protocol.AnnotationView{
			AnnotationID: annID,
			ProjectID:    projectID,
			TaskID:       taskID,
			DeliveryID:   p.DeliveryID,
			Source:       source,
			ExternalKey:  p.ExternalKey,
			Anchor:       p.Anchor,
			Body:         p.Body,
			Status:       protocol.AnnotationOpen,
			CreatedAt:    now,
		}
		created = true
		emitted = &ev
		return nil
	})
	return out, created, emitted, err
}

// CompleteDeliveryReview atomically resolves the delivery_review inbox card for deliveryID
// and emits a delivery.review_completed inbox event so connected clients clear badges immediately.
func (s *Store) CompleteDeliveryReview(ctx context.Context, deliveryID, actorID string) (protocol.CompleteReviewResponse, *protocol.EventRecord, error) {
	var resp protocol.CompleteReviewResponse
	var emitted *protocol.EventRecord
	now := time.Now().UnixMilli()

	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		var projectID, taskID string
		err := tx.QueryRowContext(ctx, `SELECT project_id, task_id FROM deliveries WHERE delivery_id = ?`, deliveryID).Scan(&projectID, &taskID)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}

		inboxID := "inb:dlv:" + deliveryID
		var stateStr string
		var existingResolved sql.NullInt64
		if err := tx.QueryRowContext(ctx, `SELECT state, resolved_at FROM inbox_items WHERE inbox_id = ?`, inboxID).Scan(&stateStr, &existingResolved); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("%w: delivery review inbox item %s not found", ErrNotFound, inboxID)
			}
			return err
		}

		curState := protocol.InboxState(stateStr)
		if curState == protocol.InboxResolved {
			resolvedAt := now
			if existingResolved.Valid {
				resolvedAt = existingResolved.Int64
			}
			resp = protocol.CompleteReviewResponse{
				DeliveryID: deliveryID,
				InboxID:    inboxID,
				InboxState: protocol.InboxResolved,
				ResolvedAt: resolvedAt,
			}
			return nil
		}
		if curState != protocol.InboxOpen {
			return fmt.Errorf("%w: delivery review state is %s", ErrConflict, curState)
		}

		res, err := tx.ExecContext(ctx, `
			UPDATE inbox_items
			SET state = 'resolved', resolved_at = ?, updated_at = ?
			WHERE inbox_id = ? AND state = 'open'
		`, now, now, inboxID)
		if err != nil {
			return err
		}
		changed, _ := res.RowsAffected()
		if changed == 0 {
			return fmt.Errorf("%w: delivery review %s is no longer open", ErrConflict, deliveryID)
		}

		if actorID == "" {
			actorID = "human"
		}
		ev, err := insertEventTx(ctx, tx, eventInsert{
			StreamID:   "task:" + taskID,
			ProjectID:  projectID,
			TaskID:     taskID,
			ActorKind:  protocol.ActorHuman,
			ActorID:    actorID,
			Kind:       protocol.EventDeliveryReviewCompleted,
			Visibility: protocol.VisibilityInbox,
			Payload: map[string]any{
				"deliveryId": deliveryID,
				"inboxId":    inboxID,
			},
			CreatedAt: now,
		})
		if err != nil {
			return err
		}
		emitted = &ev

		resp = protocol.CompleteReviewResponse{
			DeliveryID: deliveryID,
			InboxID:    inboxID,
			InboxState: protocol.InboxResolved,
			ResolvedAt: now,
		}
		return nil
	})
	return resp, emitted, err
}

func canUndoDeliveryReviewTx(ctx context.Context, tx *sql.Tx, taskID, deliveryID string, resolvedAt int64) (bool, error) {
	var archivedAt sql.NullInt64
	if err := tx.QueryRowContext(ctx, `SELECT archived_at FROM tasks WHERE task_id = ?`, taskID).Scan(&archivedAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	if archivedAt.Valid {
		return false, nil
	}

	var laterAttempts int
	if err := tx.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM attempts
		WHERE task_id = ? AND started_at > ?
	`, taskID, resolvedAt).Scan(&laterAttempts); err != nil {
		return false, err
	}
	if laterAttempts > 0 {
		return false, nil
	}

	// Any follow-up / batch submitted after Checkpoint permanently locks undo,
	// even if that queued pending input is later withdrawn/cancelled.
	var laterInputs int
	if err := tx.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM task_pending_inputs
		WHERE task_id = ? AND created_at > ?
	`, taskID, resolvedAt).Scan(&laterInputs); err != nil {
		return false, err
	}
	if laterInputs > 0 {
		return false, nil
	}

	// Same-millisecond tie-breaker using strictly monotonic events.seq.
	var cpSeq int64
	evRows, err := tx.QueryContext(ctx, `
		SELECT seq, payload_json
		FROM events
		WHERE task_id = ? AND kind = ?
		ORDER BY seq DESC
		LIMIT 20
	`, taskID, string(protocol.EventDeliveryReviewCompleted))
	if err != nil {
		return false, err
	}
	for evRows.Next() {
		var seq int64
		var raw string
		if err := evRows.Scan(&seq, &raw); err != nil {
			evRows.Close()
			return false, err
		}
		var doc struct {
			DeliveryID string `json:"deliveryId"`
		}
		if json.Unmarshal([]byte(raw), &doc) == nil && doc.DeliveryID == deliveryID {
			cpSeq = seq
			break
		}
	}
	if err := evRows.Err(); err != nil {
		evRows.Close()
		return false, err
	}
	evRows.Close()

	if cpSeq > 0 {
		var postAttemptEvs int
		if err := tx.QueryRowContext(ctx, `
			SELECT COUNT(*) FROM events
			WHERE task_id = ? AND seq > ? AND kind = ?
		`, taskID, cpSeq, string(protocol.EventAttemptStarted)).Scan(&postAttemptEvs); err != nil {
			return false, err
		}
		if postAttemptEvs > 0 {
			return false, nil
		}

		qRows, err := tx.QueryContext(ctx, `
			SELECT payload_json
			FROM events
			WHERE task_id = ? AND seq > ? AND kind = ?
		`, taskID, cpSeq, string(protocol.EventQueueUpdated))
		if err != nil {
			return false, err
		}
		defer qRows.Close()
		for qRows.Next() {
			var raw string
			if err := qRows.Scan(&raw); err != nil {
				return false, err
			}
			var doc struct {
				Action string `json:"action"`
			}
			if json.Unmarshal([]byte(raw), &doc) != nil {
				continue
			}
			switch doc.Action {
			case "deleted", "cancelled", "reordered", "updated":
				continue
			case "enqueued", "steered", "annotation_batch_queued", "annotation_batch_dispatched", "dispatched":
				// Historical submission/dispatch event after Checkpoint locks undo permanently,
				// regardless of whether the queued item was subsequently cancelled/withdrawn.
				return false, nil
			default:
				return false, nil
			}
		}
		if err := qRows.Err(); err != nil {
			return false, err
		}
	}
	return true, nil
}

// GetDeliveryReviewState returns the delivery_review inbox state, resolved timestamp (if resolved),
// and whether the Checkpoint can still be undone (true only while resolved and before any subsequent message/attempt).
func (s *Store) GetDeliveryReviewState(ctx context.Context, deliveryID string) (protocol.InboxState, *int64, bool, error) {
	var state protocol.InboxState
	var resolvedAtPtr *int64
	var canUndo bool
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		var taskID string
		if err := tx.QueryRowContext(ctx, `SELECT task_id FROM deliveries WHERE delivery_id = ?`, deliveryID).Scan(&taskID); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrNotFound
			}
			return err
		}
		var stateStr string
		var resolvedAt sql.NullInt64
		err := tx.QueryRowContext(ctx, `
			SELECT state, resolved_at FROM inbox_items WHERE inbox_id = ?
		`, "inb:dlv:"+deliveryID).Scan(&stateStr, &resolvedAt)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		state = protocol.InboxState(stateStr)
		if resolvedAt.Valid {
			v := resolvedAt.Int64
			resolvedAtPtr = &v
		}
		if state == protocol.InboxResolved && resolvedAt.Valid {
			ok, uErr := canUndoDeliveryReviewTx(ctx, tx, taskID, deliveryID, resolvedAt.Int64)
			if uErr != nil {
				return uErr
			}
			canUndo = ok
		}
		return nil
	})
	return state, resolvedAtPtr, canUndo, err
}

// ReopenDeliveryReview undoes a Checkpoint (reverts inbox_items from resolved back to open)
// ONLY if no subsequent message or attempt was sent on the task after Checkpoint was clicked.
func (s *Store) ReopenDeliveryReview(ctx context.Context, deliveryID, actorID string) (protocol.CompleteReviewResponse, *protocol.EventRecord, error) {
	var resp protocol.CompleteReviewResponse
	var emitted *protocol.EventRecord
	now := time.Now().UnixMilli()

	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		var projectID, taskID string
		if err := tx.QueryRowContext(ctx, `SELECT project_id, task_id FROM deliveries WHERE delivery_id = ?`, deliveryID).Scan(&projectID, &taskID); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrNotFound
			}
			return err
		}

		inboxID := "inb:dlv:" + deliveryID
		var stateStr string
		var resolvedAt sql.NullInt64
		if err := tx.QueryRowContext(ctx, `SELECT state, resolved_at FROM inbox_items WHERE inbox_id = ?`, inboxID).Scan(&stateStr, &resolvedAt); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrNotFound
			}
			return err
		}

		curState := protocol.InboxState(stateStr)
		if curState == protocol.InboxOpen {
			resp = protocol.CompleteReviewResponse{
				DeliveryID: deliveryID,
				InboxID:    inboxID,
				InboxState: protocol.InboxOpen,
				ResolvedAt: 0,
			}
			return nil
		}
		if curState != protocol.InboxResolved {
			return fmt.Errorf("%w: delivery review state is %s", ErrConflict, curState)
		}

		var taskArchived sql.NullInt64
		if err := tx.QueryRowContext(ctx, `SELECT archived_at FROM tasks WHERE task_id = ?`, taskID).Scan(&taskArchived); err != nil {
			return err
		}
		if taskArchived.Valid {
			return fmt.Errorf("%w: task %s is archived", ErrTaskArchived, taskID)
		}

		canUndo, err := canUndoDeliveryReviewTx(ctx, tx, taskID, deliveryID, resolvedAt.Int64)
		if err != nil {
			return err
		}
		if !canUndo {
			return fmt.Errorf("%w: checkpoint cannot be undone after sending a follow-up message", ErrCheckpointLocked)
		}

		res, err := tx.ExecContext(ctx, `
			UPDATE inbox_items
			SET state = 'open', resolved_at = NULL, updated_at = ?
			WHERE inbox_id = ? AND state = 'resolved'
		`, now, inboxID)
		if err != nil {
			return err
		}
		if changed, _ := res.RowsAffected(); changed > 0 {
			if _, err := tx.ExecContext(ctx, `
				UPDATE tasks
				SET version = version + 1, ready_version = ready_version + 1, updated_at = MAX(?, updated_at + 1)
				WHERE task_id = ?
			`, now, taskID); err != nil {
				return err
			}
			if actorID == "" {
				actorID = "human"
			}
			ev, err := insertEventTx(ctx, tx, eventInsert{
				StreamID:   "task:" + taskID,
				ProjectID:  projectID,
				TaskID:     taskID,
				ActorKind:  protocol.ActorHuman,
				ActorID:    actorID,
				Kind:       protocol.EventDeliveryReviewReopened,
				Visibility: protocol.VisibilityInbox,
				Payload: map[string]any{
					"deliveryId": deliveryID,
					"inboxId":    inboxID,
				},
				CreatedAt: now,
			})
			if err != nil {
				return err
			}
			emitted = &ev
		}

		resp = protocol.CompleteReviewResponse{
			DeliveryID: deliveryID,
			InboxID:    inboxID,
			InboxState: protocol.InboxOpen,
			ResolvedAt: 0,
		}
		return nil
	})
	return resp, emitted, err
}

func resolveDeliveryKind(kind protocol.DeliveryKind, manifest protocol.DeliveryManifest) protocol.DeliveryKind {
	if kind != "" {
		return kind
	}
	switch {
	case len(manifest.RyugiArtifacts) > 0 && manifest.FilesChanged > 0:
		return protocol.DeliveryMixed
	case len(manifest.RyugiArtifacts) > 0:
		return protocol.DeliveryRyugiArtifact
	default:
		return protocol.DeliveryCodeDiff
	}
}

func normalizeManifest(m protocol.DeliveryManifest) protocol.DeliveryManifest {
	out := protocol.DeliveryManifest{
		FilesChanged: m.FilesChanged,
		Insertions:   m.Insertions,
		Deletions:    m.Deletions,
		WorktreePath: m.WorktreePath,
	}
	if len(m.Blobs) > 0 {
		out.Blobs = append([]protocol.BlobManifestItem(nil), m.Blobs...)
		sort.Slice(out.Blobs, func(i, j int) bool {
			if out.Blobs[i].Path != out.Blobs[j].Path {
				return out.Blobs[i].Path < out.Blobs[j].Path
			}
			if out.Blobs[i].SHA256 != out.Blobs[j].SHA256 {
				return out.Blobs[i].SHA256 < out.Blobs[j].SHA256
			}
			return out.Blobs[i].Size < out.Blobs[j].Size
		})
	}
	if len(m.RyugiArtifacts) > 0 {
		out.RyugiArtifacts = append([]string(nil), m.RyugiArtifacts...)
		sort.Strings(out.RyugiArtifacts)
	}
	return out
}

func canonicalManifestJSON(m protocol.DeliveryManifest) string {
	b, _ := json.Marshal(normalizeManifest(m))
	return string(b)
}

func isImageFilePath(p string) bool {
	ext := strings.ToLower(filepath.Ext(p))
	switch ext {
	case ".png", ".jpg", ".jpeg", ".gif", ".webp", ".svg", ".avif", ".bmp":
		return true
	default:
		return false
	}
}

func classifyArtifactKind(pathOrLocator string) string {
	low := strings.ToLower(strings.TrimSpace(pathOrLocator))
	switch {
	case strings.HasPrefix(low, "artboard/"), strings.HasPrefix(low, "html/"), strings.HasPrefix(low, "whiteboard/"):
		return "design"
	case strings.HasPrefix(low, "slides/"), strings.HasSuffix(low, ".pptx"), strings.HasSuffix(low, ".ppt"), strings.HasSuffix(low, ".key"):
		return "pptx"
	case strings.HasPrefix(low, "document/"), strings.HasSuffix(low, ".md"), strings.HasSuffix(low, ".markdown"):
		return "markdown"
	case strings.HasSuffix(low, ".docx"), strings.HasSuffix(low, ".doc"):
		return "docx"
	case strings.HasSuffix(low, ".xlsx"), strings.HasSuffix(low, ".xls"), strings.HasSuffix(low, ".csv"):
		return "spreadsheet"
	default:
		return "file"
	}
}

// ListGlobalArtifacts returns globally visible reusable Artifacts across all non-archived projects and tasks.
func (s *Store) ListGlobalArtifacts(ctx context.Context) ([]protocol.GlobalArtifactView, error) {
	out := []protocol.GlobalArtifactView{}
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		// 1. Ryugi bindings (active or latest per delivery/locator)
		rows, err := tx.QueryContext(ctx, `
			SELECT rb.binding_id, rb.delivery_id, rb.project_id, p.display_name,
			       rb.task_id, COALESCE(NULLIF(t.title, ''), t.goal),
			       rb.artifact_locator, rb.open_url, rb.created_at, rb.updated_at,
			       COALESCE((SELECT COUNT(*) FROM annotations a WHERE a.delivery_id = rb.delivery_id AND a.source = 'ryugi' AND a.status = 'open'), 0)
			FROM ryugi_bindings rb
			JOIN tasks t ON t.task_id = rb.task_id AND t.archived_at IS NULL
			JOIN projects p ON p.project_id = rb.project_id AND p.archived = 0
			WHERE rb.active = 1
			ORDER BY rb.updated_at DESC
		`)
		if err != nil {
			return fmt.Errorf("query ryugi artifacts: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var v protocol.GlobalArtifactView
			var bindingID string
			if err := rows.Scan(
				&bindingID, &v.DeliveryID, &v.ProjectID, &v.ProjectName,
				&v.TaskID, &v.TaskTitle,
				&v.Locator, &v.OpenURL, &v.CreatedAt, &v.UpdatedAt, &v.OpenAnnotations,
			); err != nil {
				return err
			}
			v.ArtifactID = "ryugi:" + bindingID
			v.Kind = classifyArtifactKind(v.Locator)
			v.Title = filepath.Base(v.Locator)
			if v.Title == "" || v.Title == "." || v.Title == "/" {
				v.Title = v.Locator
			}
			out = append(out, v)
		}
		if err := rows.Err(); err != nil {
			return err
		}

		// 2. Non-image document blobs from non-late deliveries
		dRows, err := tx.QueryContext(ctx, `
			SELECT d.delivery_id, d.project_id, p.display_name,
			       d.task_id, COALESCE(NULLIF(t.title, ''), t.goal),
			       d.manifest_json, d.created_at
			FROM deliveries d
			JOIN tasks t ON t.task_id = d.task_id AND t.archived_at IS NULL
			JOIN projects p ON p.project_id = d.project_id AND p.archived = 0
			WHERE d.late_arrival = 0
			ORDER BY d.created_at DESC
			LIMIT 200
		`)
		if err != nil {
			return fmt.Errorf("query delivery blobs: %w", err)
		}
		defer dRows.Close()
		seenBlobKey := map[string]bool{}
		for dRows.Next() {
			var deliveryID, projectID, projectName, taskID, taskTitle, manifestJSON string
			var createdAt int64
			if err := dRows.Scan(&deliveryID, &projectID, &projectName, &taskID, &taskTitle, &manifestJSON, &createdAt); err != nil {
				return err
			}
			var m protocol.DeliveryManifest
			if err := json.Unmarshal([]byte(manifestJSON), &m); err != nil {
				continue
			}
			for _, b := range m.Blobs {
				if b.Path == "" || isImageFilePath(b.Path) {
					continue
				}
				dedup := taskID + "::" + b.Path
				if seenBlobKey[dedup] {
					continue
				}
				seenBlobKey[dedup] = true
				out = append(out, protocol.GlobalArtifactView{
					ArtifactID:  "blob:" + b.SHA256 + ":" + b.Path,
					Kind:        classifyArtifactKind(b.Path),
					Title:       filepath.Base(b.Path),
					ProjectID:   projectID,
					ProjectName: projectName,
					TaskID:      taskID,
					TaskTitle:   taskTitle,
					DeliveryID:  deliveryID,
					Locator:     b.Path,
					BlobSHA256:  b.SHA256,
					SizeBytes:   b.Size,
					CreatedAt:   createdAt,
					UpdatedAt:   createdAt,
				})
			}
		}
		return dRows.Err()
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].UpdatedAt != out[j].UpdatedAt {
			return out[i].UpdatedAt > out[j].UpdatedAt
		}
		return out[i].ArtifactID < out[j].ArtifactID
	})
	return out, nil
}

// DeleteOpenAnnotation deletes a draft open review annotation so users can remove unsubmitted review comments.
func (s *Store) DeleteOpenAnnotation(ctx context.Context, annotationID, actorID string) (protocol.DeleteAnnotationResponse, *protocol.EventRecord, error) {
	var resp protocol.DeleteAnnotationResponse
	var ev *protocol.EventRecord
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		var projectID, taskID, deliveryID, status string
		err := tx.QueryRowContext(ctx, `
			SELECT project_id, task_id, delivery_id, status
			FROM annotations
			WHERE annotation_id = ?
		`, annotationID).Scan(&projectID, &taskID, &deliveryID, &status)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if status != string(protocol.AnnotationOpen) {
			return fmt.Errorf("%w: annotation is %s, only open annotations can be deleted", ErrConflict, status)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM annotations WHERE annotation_id = ?`, annotationID); err != nil {
			return err
		}
		if actorID == "" {
			actorID = "human"
		}
		rec, err := insertEventTx(ctx, tx, eventInsert{
			StreamID:   "task:" + taskID,
			ProjectID:  projectID,
			TaskID:     taskID,
			ActorKind:  protocol.ActorHuman,
			ActorID:    actorID,
			Kind:       protocol.EventAnnotationAddressed,
			Visibility: protocol.VisibilityAudit,
			Payload: map[string]any{
				"annotationId": annotationID,
				"deliveryId":   deliveryID,
				"deleted":      true,
			},
		})
		if err != nil {
			return err
		}
		ev = &rec
		resp = protocol.DeleteAnnotationResponse{
			AnnotationID: annotationID,
			TaskID:       taskID,
			DeliveryID:   deliveryID,
			Deleted:      true,
		}
		return nil
	})
	if err != nil {
		return protocol.DeleteAnnotationResponse{}, nil, err
	}
	return resp, ev, nil
}
