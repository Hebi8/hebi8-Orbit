package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/gitops"
	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

// TaskCodeReviewData holds the resolved live worktree (or fallback mirror) review summary,
// file stats for both Step and Total scopes, and non-Ryugi task annotations.
type TaskCodeReviewData struct {
	TaskID         string
	ProjectID      string
	ParentTaskID   string
	Source         string // "worktree" | "mirror" | ""
	WorktreePath   string
	MirrorBarePath string
	Summary        protocol.TaskCodeReviewSummary
	StepFiles      []protocol.DiffFileStat
	TotalFiles     []protocol.DiffFileStat
	Annotations    []protocol.AnnotationView
}

type formalCodeDeliveryRef struct {
	deliveryID string
	baseSHA    string
	headSHA    string
	manifest   protocol.DeliveryManifest
}

type taskReviewMeta struct {
	taskID               string
	projectID            string
	parentTaskID         string
	partID               string
	locationID           string
	latestDeliveryID     string
	archivedAt           *int64
	reviewCheckpointSHA  string
	reviewPrevCheckpoint string
	reviewCheckpointSeq  int64
	canUndo              bool

	eligible             bool
	defaultBranch        string
	mirrorBarePath       string
	repoIdentity         string
	worktreePath         string
	worktreeIsLocal      bool
	initialBaseSHA       string
	confirmedBaseSHAs    []string
	formalCodeDeliveries []formalCodeDeliveryRef
	ownTaskCommitSHAs    map[string]bool
	openNonRyugiCount    int
	nonRyugiAnnotations  []protocol.AnnotationView
}

// ComputeTaskCodeReview resolves live worktree (or fallback bare mirror) review state for taskID.
// All git subprocesses run strictly outside SQLite transactions.
func (s *Store) ComputeTaskCodeReview(ctx context.Context, taskID string, includeAnnotations bool) (TaskCodeReviewData, error) {
	var meta taskReviewMeta
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		var mErr error
		meta, mErr = loadTaskReviewMetaTx(ctx, tx, taskID, includeAnnotations)
		return mErr
	})
	if err != nil {
		return TaskCodeReviewData{}, err
	}
	return computeTaskCodeReviewFromMeta(ctx, meta)
}

// MarkTaskReviewCheckpoint snapshots the task's live worktree (or uses the latest formal code
// delivery head on mirror fallback), updates tasks.review_checkpoint_* atomically, resolves open
// delivery_review inbox cards for the task, and emits delivery.review_completed.
// Git snapshotting runs strictly outside SQLite write locks.
func (s *Store) MarkTaskReviewCheckpoint(ctx context.Context, taskID, actorID string) (protocol.TaskCheckpointResponse, *protocol.EventRecord, error) {
	var meta taskReviewMeta
	if err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		var err error
		meta, err = loadTaskReviewMetaTx(ctx, tx, taskID, false)
		return err
	}); err != nil {
		return protocol.TaskCheckpointResponse{}, nil, err
	}
	if meta.archivedAt != nil {
		return protocol.TaskCheckpointResponse{}, nil, fmt.Errorf("%w: task %s is archived", ErrTaskArchived, taskID)
	}
	if !meta.eligible {
		return protocol.TaskCheckpointResponse{}, nil, fmt.Errorf("%w: task %s has no git worktree or code deliveries", ErrNoCodeChanges, taskID)
	}

	curData, err := computeTaskCodeReviewFromMeta(ctx, meta)
	if err != nil {
		return protocol.TaskCheckpointResponse{}, nil, err
	}

	var snapSHA string
	switch {
	case localWorktreePresent(meta.worktreePath, meta.worktreeIsLocal):
		cpRef := "refs/orbit/checkpoints/" + taskID
		var snapErr error
		snapSHA, snapErr = gitops.ComputeWorktreeSnapshotCommit(ctx, meta.worktreePath, cpRef, fmt.Sprintf("orbit checkpoint: task=%s", taskID))
		if snapErr != nil {
			return protocol.TaskCheckpointResponse{}, nil, fmt.Errorf("snapshot worktree checkpoint: %w", snapErr)
		}
		// Rotate checkpoints-prev whenever snapSHA differs from reviewCheckpointSHA (even if trees match,
		// e.g. dirty CP1 later committed verbatim as CP2) without clobbering checkpoints-prev on idempotent re-click.
		if snapSHA != meta.reviewCheckpointSHA && meta.reviewCheckpointSHA != "" &&
			gitops.CommitExists(ctx, meta.worktreePath, false, meta.reviewCheckpointSHA) {
			if pinErr := gitops.PinOrbitRef(ctx, meta.worktreePath, "refs/orbit/checkpoints-prev/"+taskID, meta.reviewCheckpointSHA); pinErr != nil {
				return protocol.TaskCheckpointResponse{}, nil, fmt.Errorf("pin previous checkpoint ref: %w", pinErr)
			}
		}
		if pinErr := gitops.PinOrbitRef(ctx, meta.worktreePath, cpRef, snapSHA); pinErr != nil {
			return protocol.TaskCheckpointResponse{}, nil, fmt.Errorf("pin checkpoint ref: %w", pinErr)
		}
	case len(meta.formalCodeDeliveries) > 0:
		snapSHA = meta.formalCodeDeliveries[len(meta.formalCodeDeliveries)-1].headSHA
	default:
		return protocol.TaskCheckpointResponse{}, nil, fmt.Errorf("%w: task %s has no local worktree or code deliveries", ErrNoCodeChanges, taskID)
	}

	if curData.Summary.IsCheckpointed && meta.reviewCheckpointSHA == snapSHA {
		return protocol.TaskCheckpointResponse{
			TaskID:            taskID,
			CheckpointSHA:     snapSHA,
			IsCheckpointed:    curData.Summary.IsCheckpointed,
			CanUndoCheckpoint: curData.Summary.CanUndoCheckpoint,
			Summary:           curData.Summary,
		}, nil, nil
	}

	if strings.TrimSpace(actorID) == "" {
		actorID = "human"
	}
	now := time.Now().UnixMilli()
	var emitted *protocol.EventRecord
	err = s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		var projectID, curCP string
		var archivedAt sql.NullInt64
		if err := tx.QueryRowContext(ctx, `
			SELECT project_id, archived_at, COALESCE(review_checkpoint_sha, '')
			FROM tasks WHERE task_id = ?
		`, taskID).Scan(&projectID, &archivedAt, &curCP); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("%w: task %s", ErrNotFound, taskID)
			}
			return err
		}
		if archivedAt.Valid {
			return fmt.Errorf("%w: task %s is archived", ErrTaskArchived, taskID)
		}
		if curCP == snapSHA {
			return nil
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
				"taskId":        taskID,
				"checkpointSha": snapSHA,
			},
			CreatedAt: now,
		})
		if err != nil {
			return err
		}
		emitted = &ev

		if _, err := tx.ExecContext(ctx, `
			UPDATE tasks
			SET review_prev_checkpoint_sha = review_checkpoint_sha,
			    review_checkpoint_sha = ?,
			    review_checkpoint_seq = ?,
			    version = version + 1,
			    updated_at = MAX(?, updated_at + 1)
			WHERE task_id = ?
		`, snapSHA, ev.Seq, now, taskID); err != nil {
			return err
		}

		if _, err := tx.ExecContext(ctx, `
			UPDATE inbox_items
			SET state = 'resolved', resolved_at = ?, updated_at = ?
			WHERE task_id = ? AND category = 'delivery_review' AND state = 'open'
		`, now, now, taskID); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return protocol.TaskCheckpointResponse{}, nil, err
	}

	freshData, err := s.ComputeTaskCodeReview(ctx, taskID, false)
	if err != nil {
		return protocol.TaskCheckpointResponse{}, emitted, err
	}
	return protocol.TaskCheckpointResponse{
		TaskID:            taskID,
		CheckpointSHA:     snapSHA,
		IsCheckpointed:    freshData.Summary.IsCheckpointed,
		CanUndoCheckpoint: freshData.Summary.CanUndoCheckpoint,
		Summary:           freshData.Summary,
	}, emitted, nil
}

// UndoTaskReviewCheckpoint reverts tasks.review_checkpoint_sha back to review_prev_checkpoint_sha
// only while no subsequent follow-up, in-turn injection, or attempt has occurred since the checkpoint.
func (s *Store) UndoTaskReviewCheckpoint(ctx context.Context, taskID, actorID string) (protocol.TaskCheckpointResponse, *protocol.EventRecord, error) {
	if strings.TrimSpace(actorID) == "" {
		actorID = "human"
	}
	now := time.Now().UnixMilli()
	var emitted *protocol.EventRecord
	var restoredCP string
	var syncWorktreePath string
	var didUndo bool

	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		var projectID, cpSHA, prevCP string
		var cpSeq int64
		var archivedAt sql.NullInt64
		if err := tx.QueryRowContext(ctx, `
			SELECT project_id, archived_at,
			       COALESCE(review_checkpoint_sha, ''),
			       COALESCE(review_prev_checkpoint_sha, ''),
			       COALESCE(review_checkpoint_seq, 0)
			FROM tasks WHERE task_id = ?
		`, taskID).Scan(&projectID, &archivedAt, &cpSHA, &prevCP, &cpSeq); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("%w: task %s", ErrNotFound, taskID)
			}
			return err
		}
		if archivedAt.Valid {
			return fmt.Errorf("%w: task %s is archived", ErrTaskArchived, taskID)
		}
		if cpSHA == "" {
			restoredCP = ""
			return nil
		}
		canUndo, err := canUndoTaskCheckpointTx(ctx, tx, taskID, nil, cpSHA, cpSeq)
		if err != nil {
			return err
		}
		if !canUndo {
			return fmt.Errorf("%w: checkpoint cannot be undone after sending a follow-up message", ErrCheckpointLocked)
		}
		if meta, mErr := loadTaskReviewMetaTx(ctx, tx, taskID, false); mErr == nil && meta.eligible {
			syncWorktreePath = meta.worktreePath
		}

		if _, err := tx.ExecContext(ctx, `
			UPDATE tasks
			SET review_checkpoint_sha = review_prev_checkpoint_sha,
			    review_prev_checkpoint_sha = '',
			    review_checkpoint_seq = 0,
			    version = version + 1,
			    ready_version = ready_version + 1,
			    updated_at = MAX(?, updated_at + 1)
			WHERE task_id = ?
		`, now, taskID); err != nil {
			return err
		}

		if _, err := tx.ExecContext(ctx, `
			UPDATE inbox_items
			SET state = 'open', resolved_at = NULL, updated_at = ?
			WHERE inbox_id = (
				SELECT inbox_id FROM inbox_items
				WHERE task_id = ? AND category = 'delivery_review' AND state = 'resolved'
				ORDER BY COALESCE(resolved_at, updated_at) DESC, created_at DESC
				LIMIT 1
			)
		`, now, taskID); err != nil {
			return err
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
				"taskId":             taskID,
				"previousCheckpoint": cpSHA,
				"restoredCheckpoint": prevCP,
			},
			CreatedAt: now,
		})
		if err != nil {
			return err
		}
		emitted = &ev
		restoredCP = prevCP
		didUndo = true
		return nil
	})
	if err != nil {
		return protocol.TaskCheckpointResponse{}, nil, err
	}

	// Synchronize Git checkpoint refs strictly outside the SQLite write transaction so the
	// restored checkpoint commit remains protected from git gc; only remove checkpoints-prev
	// once the primary ref update succeeds.
	if didUndo && syncWorktreePath != "" && isLocalGitWorktree(syncWorktreePath) {
		var syncErr error
		if restoredCP != "" && gitops.CommitExists(ctx, syncWorktreePath, false, restoredCP) {
			syncErr = gitops.PinOrbitRef(ctx, syncWorktreePath, "refs/orbit/checkpoints/"+taskID, restoredCP)
		} else {
			syncErr = gitops.DeleteOrbitRef(ctx, syncWorktreePath, "refs/orbit/checkpoints/"+taskID)
		}
		if syncErr == nil {
			_ = gitops.DeleteOrbitRef(ctx, syncWorktreePath, "refs/orbit/checkpoints-prev/"+taskID)
		}
	}

	freshData, err := s.ComputeTaskCodeReview(ctx, taskID, false)
	if err != nil {
		return protocol.TaskCheckpointResponse{}, emitted, err
	}
	return protocol.TaskCheckpointResponse{
		TaskID:            taskID,
		CheckpointSHA:     restoredCP,
		IsCheckpointed:    freshData.Summary.IsCheckpointed,
		CanUndoCheckpoint: freshData.Summary.CanUndoCheckpoint,
		Summary:           freshData.Summary,
	}, emitted, nil
}

// EnsureTaskAnnotationDeliveryID validates claimedProject (if provided) and returns
// task.latest_delivery_id (or newest delivery on taskID). If taskID has 0 deliveries yet and
// has a local git worktree, it snapshots the live worktree and pushes the mirror ref outside
// SQLite locks before inserting a code_diff anchor delivery row so the annotations composite FK
// stays intact without schema rebuilds or mutating task state.
func (s *Store) EnsureTaskAnnotationDeliveryID(ctx context.Context, taskID, claimedProject string) (string, string, error) {
	var meta taskReviewMeta
	var existingDeliveryID string
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		var mErr error
		meta, mErr = loadTaskReviewMetaTx(ctx, tx, taskID, false)
		if mErr != nil {
			return mErr
		}
		if claimedProject != "" && claimedProject != meta.projectID {
			return fmt.Errorf("%w: task %s belongs to project %s, not %s", ErrOwnershipMismatch, taskID, meta.projectID, claimedProject)
		}
		existingDeliveryID = findTaskExistingDeliveryIDTx(ctx, tx, taskID, meta.latestDeliveryID)
		return nil
	})
	if err != nil {
		return "", "", err
	}
	if existingDeliveryID != "" {
		return existingDeliveryID, meta.projectID, nil
	}
	if !meta.eligible || meta.worktreePath == "" || !isLocalGitWorktree(meta.worktreePath) {
		return "", meta.projectID, fmt.Errorf("%w: task %s has no delivery or local git worktree for annotations", ErrNoCodeChanges, taskID)
	}

	// Snapshot live worktree outside SQLite locks using a dedicated delivery-anchor ref
	// so refs/orbit/checkpoints/<taskID> is never overwritten by annotation creation.
	dlvID := newID("dlv")
	headSHA, err := gitops.SnapshotWorktreeRefCommit(ctx, meta.worktreePath, "refs/orbit/local/"+dlvID, fmt.Sprintf("orbit checkpoint: delivery=%s task=%s", dlvID, taskID))
	if err != nil {
		return "", meta.projectID, fmt.Errorf("snapshot worktree anchor: %w", err)
	}
	baseSHA := gitops.ResolveWorktreeTotalBaseSHA(ctx, meta.worktreePath, meta.defaultBranch, meta.initialBaseSHA, meta.ownTaskCommitSHAs, meta.confirmedBaseSHAs...)
	if baseSHA == "" {
		baseSHA = headSHA
	}
	files, _, _, err := gitops.ComputeWorktreeDiffStats(ctx, meta.worktreePath, baseSHA)
	if err != nil {
		return "", meta.projectID, fmt.Errorf("compute anchor worktree diff stats: %w", err)
	}
	ins, del := sumDiffFileStats(files)
	manifest := protocol.DeliveryManifest{
		FilesChanged: len(files),
		Insertions:   ins,
		Deletions:    del,
		WorktreePath: meta.worktreePath,
	}
	if meta.mirrorBarePath != "" {
		if err := gitops.PushDeliveryRef(ctx, meta.worktreePath, meta.mirrorBarePath, dlvID, headSHA); err != nil {
			return "", meta.projectID, fmt.Errorf("push anchor delivery ref to mirror: %w", err)
		}
	}

	now := time.Now().UnixMilli()
	var resolvedDeliveryID string
	err = s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		var latestDlv string
		var projID string
		if err := tx.QueryRowContext(ctx, `SELECT project_id, COALESCE(latest_delivery_id, '') FROM tasks WHERE task_id = ?`, taskID).Scan(&projID, &latestDlv); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("%w: task %s", ErrNotFound, taskID)
			}
			return err
		}
		if existing := findTaskExistingDeliveryIDTx(ctx, tx, taskID, latestDlv); existing != "" {
			resolvedDeliveryID = existing
			return nil
		}

		// Attach to the latest non-rollover attempt on taskID (guaranteed present when a local worktree exists).
		var attemptID, machineID string
		if err := tx.QueryRowContext(ctx, `
			SELECT attempt_id, machine_id
			FROM attempts
			WHERE task_id = ? AND trigger_kind NOT IN ('rollover_seal', 'rollover_renew')
			ORDER BY attempt_no DESC
			LIMIT 1
		`, taskID).Scan(&attemptID, &machineID); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("%w: task %s has no attempt for worktree anchor", ErrNoCodeChanges, taskID)
			}
			return err
		}

		manifestBytes, err := json.Marshal(normalizeManifest(manifest))
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO deliveries (
				delivery_id, project_id, task_id, attempt_id, source_machine_id,
				repo_identity, base_sha, head_sha, git_ref, kind, summary,
				manifest_json, verified_machines_json, ryugi_sync_state, late_arrival, pinned, created_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, 'code_diff', 'Live worktree review anchor', ?, '{}', 'none', 0, 1, ?)
		`, dlvID, projID, taskID, attemptID, machineID,
			meta.repoIdentity, baseSHA, headSHA, "refs/orbit/deliveries/"+dlvID, string(manifestBytes), now); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE tasks
			SET latest_delivery_id = COALESCE(NULLIF(latest_delivery_id, ''), ?),
			    version = version + 1,
			    updated_at = MAX(?, updated_at + 1)
			WHERE task_id = ?
		`, dlvID, now, taskID); err != nil {
			return err
		}
		resolvedDeliveryID = dlvID
		return nil
	})
	if err != nil {
		return "", meta.projectID, err
	}
	return resolvedDeliveryID, meta.projectID, nil
}

func findTaskExistingDeliveryIDTx(ctx context.Context, tx *sql.Tx, taskID, latestDeliveryID string) string {
	if strings.TrimSpace(latestDeliveryID) != "" {
		var found string
		if err := tx.QueryRowContext(ctx, `SELECT delivery_id FROM deliveries WHERE delivery_id = ? AND task_id = ?`, latestDeliveryID, taskID).Scan(&found); err == nil && found != "" {
			return found
		}
	}
	var newest string
	if err := tx.QueryRowContext(ctx, `SELECT delivery_id FROM deliveries WHERE task_id = ? ORDER BY created_at DESC LIMIT 1`, taskID).Scan(&newest); err == nil && newest != "" {
		return newest
	}
	return ""
}

func loadTaskReviewMetaTx(ctx context.Context, tx *sql.Tx, taskID string, includeAnnotations bool) (taskReviewMeta, error) {
	var meta taskReviewMeta
	meta.ownTaskCommitSHAs = map[string]bool{}
	meta.nonRyugiAnnotations = []protocol.AnnotationView{}

	var archivedAt sql.NullInt64
	err := tx.QueryRowContext(ctx, `
		SELECT task_id, project_id, COALESCE(parent_task_id, ''), COALESCE(part_id, ''),
		       COALESCE(location_id, ''), COALESCE(latest_delivery_id, ''),
		       archived_at,
		       COALESCE(review_checkpoint_sha, ''), COALESCE(review_prev_checkpoint_sha, ''),
		       COALESCE(review_checkpoint_seq, 0)
		FROM tasks WHERE task_id = ?
	`, taskID).Scan(
		&meta.taskID, &meta.projectID, &meta.parentTaskID, &meta.partID,
		&meta.locationID, &meta.latestDeliveryID,
		&archivedAt,
		&meta.reviewCheckpointSHA, &meta.reviewPrevCheckpoint,
		&meta.reviewCheckpointSeq,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return meta, fmt.Errorf("%w: task %s", ErrNotFound, taskID)
	}
	if err != nil {
		return meta, err
	}
	if archivedAt.Valid {
		v := archivedAt.Int64
		meta.archivedAt = &v
	}

	canUndo, err := canUndoTaskCheckpointTx(ctx, tx, taskID, meta.archivedAt, meta.reviewCheckpointSHA, meta.reviewCheckpointSeq)
	if err != nil {
		return meta, err
	}
	meta.canUndo = canUndo

	if includeAnnotations {
		anRows, err := tx.QueryContext(ctx, `
			SELECT annotation_id, project_id, task_id, delivery_id, source, external_key,
			       anchor_json, body, status, triggered_attempt_id, resolution_delivery_id,
			       resolution_note, created_at, resolved_at
			FROM annotations
			WHERE task_id = ? AND source != 'ryugi'
			ORDER BY created_at ASC
		`, taskID)
		if err != nil {
			return meta, err
		}
		for anRows.Next() {
			an, sErr := scanAnnotationView(anRows)
			if sErr != nil {
				anRows.Close()
				return meta, sErr
			}
			meta.nonRyugiAnnotations = append(meta.nonRyugiAnnotations, an)
			if an.Status == protocol.AnnotationOpen {
				meta.openNonRyugiCount++
			}
		}
		if err := anRows.Err(); err != nil {
			anRows.Close()
			return meta, err
		}
		anRows.Close()
	} else {
		if err := tx.QueryRowContext(ctx, `
			SELECT COUNT(*) FROM annotations
			WHERE task_id = ? AND source != 'ryugi' AND status = 'open'
		`, taskID).Scan(&meta.openNonRyugiCount); err != nil {
			return meta, err
		}
	}

	if protocol.IsVirtualProjectID(meta.projectID) {
		meta.eligible = false
		return meta, nil
	}

	var cfgJSON string
	if err := tx.QueryRowContext(ctx, `
		SELECT COALESCE(repo_identity, ''), COALESCE(default_branch, ''),
		       COALESCE(mirror_bare_path, ''), COALESCE(config_json, '{}')
		FROM projects WHERE project_id = ?
	`, meta.projectID).Scan(&meta.repoIdentity, &meta.defaultBranch, &meta.mirrorBarePath, &cfgJSON); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			meta.eligible = false
			return meta, nil
		}
		return meta, err
	}

	// Skip plain-folder parts/projects.
	if meta.partID != "" {
		var partKind, partRepoID string
		if pErr := tx.QueryRowContext(ctx, `
			SELECT COALESCE(kind, ''), COALESCE(repo_identity, '')
			FROM project_parts WHERE part_id = ?
		`, meta.partID).Scan(&partKind, &partRepoID); pErr == nil {
			if partKind == string(protocol.ProjectPartFolder) || strings.HasPrefix(strings.ToLower(strings.TrimSpace(partRepoID)), "folder:") {
				meta.eligible = false
				return meta, nil
			}
		}
	} else if strings.HasPrefix(strings.ToLower(strings.TrimSpace(meta.repoIdentity)), "folder:") {
		meta.eligible = false
		return meta, nil
	}

	// Collect in-place location info for this task / project to prevent treating repo_path as an isolated worktree.
	inPlaceLocPaths := map[string]bool{}
	inPlaceLocIDs := map[string]bool{}
	locRows, lErr := tx.QueryContext(ctx, `
		SELECT location_id, abs_path, isolation
		FROM project_locations
		WHERE project_id = ? AND isolation = 'in_place'
	`, meta.projectID)
	if lErr == nil {
		for locRows.Next() {
			var lid, absP, iso string
			if locRows.Scan(&lid, &absP, &iso) == nil {
				if lid != "" {
					inPlaceLocIDs[lid] = true
				}
				if absP != "" {
					inPlaceLocPaths[cleanComparablePath(absP)] = true
				}
			}
		}
		locRows.Close()
	}
	if meta.locationID != "" && inPlaceLocIDs[meta.locationID] {
		meta.eligible = false
		return meta, nil
	}

	// Scan visible attempts in ascending order to extract earliest base_sha and latest isolated worktree_path.
	attRows, err := tx.QueryContext(ctx, `
		SELECT COALESCE(a.worktree_path, ''), COALESCE(a.base_sha, ''),
		       COALESCE(a.isolation, ''), COALESCE(a.location_id, ''),
		       COALESCE(m.transport_mode, '')
		FROM attempts a
		LEFT JOIN machines m ON m.machine_id = a.machine_id
		WHERE a.task_id = ? AND a.trigger_kind NOT IN ('rollover_seal', 'rollover_renew')
		ORDER BY a.attempt_no ASC
	`, taskID)
	if err != nil {
		return meta, err
	}
	var latestIsolatedWT string
	latestWTIsLocal := false
	latestWasInPlace := false
	seenConfirmedBases := map[string]bool{}
	addConfirmedBase := func(sha string) {
		sha = strings.TrimSpace(sha)
		if sha == "" || seenConfirmedBases[sha] {
			return
		}
		seenConfirmedBases[sha] = true
		meta.confirmedBaseSHAs = append(meta.confirmedBaseSHAs, sha)
	}
	for attRows.Next() {
		var wt, bsha, iso, lid, transport string
		if sErr := attRows.Scan(&wt, &bsha, &iso, &lid, &transport); sErr != nil {
			attRows.Close()
			return meta, sErr
		}
		wt = strings.TrimSpace(wt)
		bsha = strings.TrimSpace(bsha)
		iso = strings.TrimSpace(iso)
		lid = strings.TrimSpace(lid)
		transport = strings.TrimSpace(transport)

		if bsha != "" {
			if meta.initialBaseSHA == "" {
				meta.initialBaseSHA = bsha
			}
			addConfirmedBase(bsha)
		}
		if wt == "" {
			continue
		}
		if iso == string(protocol.IsolationInPlace) || (lid != "" && inPlaceLocIDs[lid]) || (iso == "" && inPlaceLocPaths[cleanComparablePath(wt)]) {
			latestWasInPlace = true
			continue
		}
		latestIsolatedWT = wt
		latestWTIsLocal = transport == "" || transport == string(protocol.TransportLocalWS)
		latestWasInPlace = false
	}
	if err := attRows.Err(); err != nil {
		attRows.Close()
		return meta, err
	}
	attRows.Close()

	if latestWasInPlace && latestIsolatedWT == "" {
		meta.eligible = false
		return meta, nil
	}
	meta.eligible = true
	meta.worktreePath = latestIsolatedWT
	meta.worktreeIsLocal = latestWTIsLocal

	// Load formal code deliveries (non-late, code_diff/mixed with valid SHAs) in chronological order.
	dRows, err := tx.QueryContext(ctx, `
		SELECT delivery_id, base_sha, head_sha, manifest_json
		FROM deliveries
		WHERE task_id = ?
		  AND late_arrival = 0
		  AND kind IN ('code_diff', 'mixed')
		  AND TRIM(base_sha) != ''
		  AND TRIM(head_sha) != ''
		ORDER BY created_at ASC
	`, taskID)
	if err != nil {
		return meta, err
	}
	for dRows.Next() {
		var ref formalCodeDeliveryRef
		var manifestJSON string
		if sErr := dRows.Scan(&ref.deliveryID, &ref.baseSHA, &ref.headSHA, &manifestJSON); sErr != nil {
			dRows.Close()
			return meta, sErr
		}
		_ = json.Unmarshal([]byte(manifestJSON), &ref.manifest)
		meta.formalCodeDeliveries = append(meta.formalCodeDeliveries, ref)
		addConfirmedBase(ref.baseSHA)
		if ref.headSHA != "" && ref.headSHA != ref.baseSHA {
			meta.ownTaskCommitSHAs[ref.headSHA] = true
		}
	}
	if err := dRows.Err(); err != nil {
		dRows.Close()
		return meta, err
	}
	dRows.Close()

	if meta.initialBaseSHA == "" && len(meta.formalCodeDeliveries) > 0 {
		meta.initialBaseSHA = meta.formalCodeDeliveries[0].baseSHA
	}
	if meta.reviewCheckpointSHA != "" {
		meta.ownTaskCommitSHAs[meta.reviewCheckpointSHA] = true
	}
	if meta.reviewPrevCheckpoint != "" {
		meta.ownTaskCommitSHAs[meta.reviewPrevCheckpoint] = true
	}
	return meta, nil
}

func canUndoTaskCheckpointTx(ctx context.Context, tx *sql.Tx, taskID string, archivedAt *int64, cpSHA string, cpSeq int64) (bool, error) {
	if archivedAt != nil || cpSHA == "" || cpSeq <= 0 {
		return false, nil
	}
	var postDirect int
	if err := tx.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM events
		WHERE task_id = ? AND seq > ? AND kind IN (?, ?)
	`, taskID, cpSeq, string(protocol.EventAttemptStarted), string(protocol.EventAttemptInputInjected)).Scan(&postDirect); err != nil {
		return false, err
	}
	if postDirect > 0 {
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
		case "enqueued", "steered", "annotation_batch_queued", "annotation_batch_dispatched", "dispatched":
			return false, nil
		}
	}
	return true, qRows.Err()
}

func computeTaskCodeReviewFromMeta(ctx context.Context, meta taskReviewMeta) (TaskCodeReviewData, error) {
	data := TaskCodeReviewData{
		TaskID:         meta.taskID,
		ProjectID:      meta.projectID,
		ParentTaskID:   meta.parentTaskID,
		WorktreePath:   meta.worktreePath,
		MirrorBarePath: meta.mirrorBarePath,
		StepFiles:      []protocol.DiffFileStat{},
		TotalFiles:     []protocol.DiffFileStat{},
		Annotations:    meta.nonRyugiAnnotations,
	}
	if data.Annotations == nil {
		data.Annotations = []protocol.AnnotationView{}
	}
	if !meta.eligible {
		return data, nil
	}

	// Primary Local-first source: live git worktree on Hub disk.
	// Only fall back to bare mirror when a local worktree path is genuinely removed from disk
	// (os.ErrNotExist) or belongs to a remote runner; if the directory still exists locally
	// (even with missing/corrupt .git), surface the Git failure instead of stale mirror data.
	if localWorktreePresent(meta.worktreePath, meta.worktreeIsLocal) {
		return computeWorktreeCodeReview(ctx, meta, data)
	}

	// Fallback source: bare mirror ONLY when local worktree does not exist on Hub disk.
	if len(meta.formalCodeDeliveries) > 0 {
		return computeMirrorCodeReview(ctx, meta, data), nil
	}
	return data, nil
}

type diffRangeResult struct {
	files []protocol.DiffFileStat
	count int
	ins   int
	del   int
}

func makeDiffRangeFromFiles(files []protocol.DiffFileStat) diffRangeResult {
	ins, del := sumDiffFileStats(files)
	return diffRangeResult{
		files: nonNilDiffStats(files),
		count: len(files),
		ins:   ins,
		del:   del,
	}
}

func resolveTaskCodeReviewData(
	data TaskCodeReviewData,
	source, totalBaseSHA, headSHA string,
	dirty bool,
	total diffRangeResult,
	cpSHA, prevCpSHA string,
	meta taskReviewMeta,
	diffFrom func(base string) (diffRangeResult, bool),
) TaskCodeReviewData {
	stepBaseSHA := totalBaseSHA
	step := total
	hasPriorCheckpoint := false
	isCheckpointed := false
	canUndoCheckpoint := false

	switch {
	case meta.parentTaskID != "":
		// Child sessions: always net diff (totalBaseSHA .. live/latest).
		if cpSHA != "" {
			if post, ok := diffFrom(cpSHA); ok && post.count == 0 {
				isCheckpointed = true
				canUndoCheckpoint = meta.canUndo
			}
		}
	case cpSHA != "":
		if post, ok := diffFrom(cpSHA); ok {
			if post.count == 0 && meta.canUndo {
				// Pre-send Checkpointed view: keep the just-checkpointed step files calmly visible while undoable.
				isCheckpointed = true
				canUndoCheckpoint = true
				prevAnchor := prevCpSHA
				if prevAnchor == "" {
					prevAnchor = totalBaseSHA
				}
				if prevAnchor == totalBaseSHA {
					stepBaseSHA = totalBaseSHA
					step = total
				} else if prev, pOK := diffFrom(prevAnchor); pOK {
					stepBaseSHA = prevAnchor
					hasPriorCheckpoint = true
					step = prev
				}
			} else {
				// Post-Checkpoint Step view (new changes arrived or checkpoint locked by a subsequent message).
				stepBaseSHA = cpSHA
				hasPriorCheckpoint = true
				step = post
				isCheckpointed = post.count == 0
				canUndoCheckpoint = false
			}
		}
	}

	available := total.count > 0 || step.count > 0 || hasPriorCheckpoint || isCheckpointed || meta.openNonRyugiCount > 0
	data.Source = source
	data.TotalFiles = nonNilDiffStats(total.files)
	data.StepFiles = nonNilDiffStats(step.files)
	data.Summary = protocol.TaskCodeReviewSummary{
		Available:          available,
		Source:             source,
		TotalBaseSHA:       totalBaseSHA,
		StepBaseSHA:        stepBaseSHA,
		HeadSHA:            headSHA,
		Dirty:              dirty,
		HasPriorCheckpoint: hasPriorCheckpoint,
		IsCheckpointed:     isCheckpointed,
		CanUndoCheckpoint:  canUndoCheckpoint,
		StepFilesChanged:   step.count,
		StepInsertions:     step.ins,
		StepDeletions:      step.del,
		TotalFilesChanged:  total.count,
		TotalInsertions:    total.ins,
		TotalDeletions:     total.del,
	}
	return data
}

func computeWorktreeCodeReview(ctx context.Context, meta taskReviewMeta, data TaskCodeReviewData) (TaskCodeReviewData, error) {
	wt := meta.worktreePath
	totalBaseSHA := gitops.ResolveWorktreeTotalBaseSHA(ctx, wt, meta.defaultBranch, meta.initialBaseSHA, meta.ownTaskCommitSHAs, meta.confirmedBaseSHAs...)
	if totalBaseSHA == "" {
		return data, fmt.Errorf("resolve total base SHA for worktree %s", wt)
	}

	totalFiles, headSHA, dirty, err := gitops.ComputeWorktreeDiffStats(ctx, wt, totalBaseSHA)
	if err != nil {
		return data, fmt.Errorf("compute live worktree diff stats: %w", err)
	}

	cpSHA := validateCheckpointSHA(ctx, wt, false, meta.reviewCheckpointSHA, headSHA, totalBaseSHA)
	prevCpSHA := validateCheckpointSHA(ctx, wt, false, meta.reviewPrevCheckpoint, headSHA, totalBaseSHA)
	diffFrom := func(base string) (diffRangeResult, bool) {
		files, _, _, dErr := gitops.ComputeWorktreeDiffStats(ctx, wt, base)
		if dErr != nil {
			return diffRangeResult{}, false
		}
		return makeDiffRangeFromFiles(files), true
	}
	return resolveTaskCodeReviewData(data, "worktree", totalBaseSHA, headSHA, dirty, makeDiffRangeFromFiles(totalFiles), cpSHA, prevCpSHA, meta, diffFrom), nil
}

func computeMirrorCodeReview(ctx context.Context, meta taskReviewMeta, data TaskCodeReviewData) TaskCodeReviewData {
	firstDlv := meta.formalCodeDeliveries[0]
	latestDlv := meta.formalCodeDeliveries[len(meta.formalCodeDeliveries)-1]
	totalBaseSHA := firstDlv.baseSHA
	headSHA := latestDlv.headSHA
	mirrorPath := meta.mirrorBarePath
	mirrorReady := mirrorPath != "" && isBareMirrorReady(mirrorPath)

	diffFrom := func(base string) (diffRangeResult, bool) {
		if base == "" || headSHA == "" {
			return diffRangeResult{}, false
		}
		if base == headSHA {
			return diffRangeResult{files: []protocol.DiffFileStat{}}, true
		}
		if mirrorReady {
			if files, err := gitops.ComputeMirrorDiffStats(ctx, mirrorPath, base, headSHA); err == nil {
				return makeDiffRangeFromFiles(files), true
			}
		}
		if base == latestDlv.baseSHA {
			m := latestDlv.manifest
			return diffRangeResult{
				files: []protocol.DiffFileStat{},
				count: m.FilesChanged,
				ins:   m.Insertions,
				del:   m.Deletions,
			}, true
		}
		return diffRangeResult{}, false
	}

	validateMirrorSHA := func(sha string) string {
		if sha == "" {
			return ""
		}
		if mirrorReady {
			return validateCheckpointSHA(ctx, mirrorPath, true, sha, headSHA, totalBaseSHA)
		}
		if sha == headSHA || sha == totalBaseSHA {
			return sha
		}
		for _, d := range meta.formalCodeDeliveries {
			if d.headSHA == sha || d.baseSHA == sha {
				return sha
			}
		}
		return ""
	}

	total, totalOK := diffFrom(totalBaseSHA)
	if !totalOK {
		// Mirror unavailable on multi-delivery range: fall back to latest delivery manifest.
		totalBaseSHA = latestDlv.baseSHA
		total = diffRangeResult{
			files: []protocol.DiffFileStat{},
			count: latestDlv.manifest.FilesChanged,
			ins:   latestDlv.manifest.Insertions,
			del:   latestDlv.manifest.Deletions,
		}
	}

	cpSHA := validateMirrorSHA(meta.reviewCheckpointSHA)
	prevCpSHA := validateMirrorSHA(meta.reviewPrevCheckpoint)
	return resolveTaskCodeReviewData(data, "mirror", totalBaseSHA, headSHA, false, total, cpSHA, prevCpSHA, meta, diffFrom)
}

// enrichChildTasksLiveStats computes each child's live worktree net diff (totalBaseSHA .. live worktree),
// falling back to multi-round bare mirror diff or existing single-delivery manifest stats, with bounded
// concurrency <= 4 strictly outside any SQLite transaction.
func (s *Store) enrichChildTasksLiveStats(ctx context.Context, children []protocol.ChildTaskView) {
	if len(children) == 0 {
		return
	}
	metas := make([]taskReviewMeta, len(children))
	if err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		for i := range children {
			if m, err := loadTaskReviewMetaTx(ctx, tx, children[i].TaskID, false); err == nil {
				metas[i] = m
			}
		}
		return nil
	}); err != nil {
		return
	}

	type workItem struct {
		idx  int
		meta taskReviewMeta
	}
	var items []workItem
	for i, m := range metas {
		if !m.eligible {
			continue
		}
		hasLocalWT := localWorktreePresent(m.worktreePath, m.worktreeIsLocal)
		hasMultiMirror := !hasLocalWT && len(m.formalCodeDeliveries) > 1 && isBareMirrorReady(m.mirrorBarePath)
		if hasLocalWT || hasMultiMirror {
			items = append(items, workItem{idx: i, meta: m})
		}
	}
	if len(items) == 0 {
		return
	}

	const maxConcurrency = 4
	sem := make(chan struct{}, maxConcurrency)
	var wg sync.WaitGroup
	for _, it := range items {
		wg.Add(1)
		sem <- struct{}{}
		go func(item workItem) {
			defer wg.Done()
			defer func() { <-sem }()

			m := item.meta
			if localWorktreePresent(m.worktreePath, m.worktreeIsLocal) {
				totalBase := gitops.ResolveWorktreeTotalBaseSHA(ctx, m.worktreePath, m.defaultBranch, m.initialBaseSHA, m.ownTaskCommitSHAs, m.confirmedBaseSHAs...)
				if totalBase != "" {
					if files, _, _, err := gitops.ComputeWorktreeDiffStats(ctx, m.worktreePath, totalBase); err == nil {
						ins, del := sumDiffFileStats(files)
						children[item.idx].FilesChanged = len(files)
						children[item.idx].Insertions = ins
						children[item.idx].Deletions = del
						return
					}
				}
				// Local worktree exists but Git failed: do not silently fall back to stale mirror/manifest stats.
				children[item.idx].FilesChanged = 0
				children[item.idx].Insertions = 0
				children[item.idx].Deletions = 0
				return
			}
			if len(m.formalCodeDeliveries) > 0 && isBareMirrorReady(m.mirrorBarePath) {
				firstDlv := m.formalCodeDeliveries[0]
				latestDlv := m.formalCodeDeliveries[len(m.formalCodeDeliveries)-1]
				if files, err := gitops.ComputeMirrorDiffStats(ctx, m.mirrorBarePath, firstDlv.baseSHA, latestDlv.headSHA); err == nil {
					ins, del := sumDiffFileStats(files)
					children[item.idx].FilesChanged = len(files)
					children[item.idx].Insertions = ins
					children[item.idx].Deletions = del
				}
			}
		}(it)
	}
	wg.Wait()
}

func validateCheckpointSHA(ctx context.Context, gitDir string, isBare bool, sha, headSHA, totalBaseSHA string) string {
	sha = strings.TrimSpace(sha)
	if sha == "" {
		return ""
	}
	if !gitops.CommitExists(ctx, gitDir, isBare, sha) {
		return ""
	}
	if headSHA == "" || sha == headSHA {
		return sha
	}
	if gitops.IsCommitAncestor(ctx, gitDir, isBare, sha, headSHA) {
		return sha
	}
	// Only synthetic Orbit dirty-tree snapshot commits remain valid via their parent commit;
	// clean branch commits rewritten by amend/rebase/reset must be invalidated.
	if strings.HasPrefix(gitops.CommitSubject(ctx, gitDir, isBare, sha), "orbit checkpoint: ") {
		parentSHA := gitops.CommitParentSHA(ctx, gitDir, isBare, sha)
		if parentSHA != "" &&
			(parentSHA == headSHA || gitops.IsCommitAncestor(ctx, gitDir, isBare, parentSHA, headSHA)) &&
			(totalBaseSHA == "" || totalBaseSHA == parentSHA || gitops.IsCommitAncestor(ctx, gitDir, isBare, totalBaseSHA, parentSHA)) {
			return sha
		}
	}
	return ""
}

func localWorktreePresent(path string, isLocalMachine bool) bool {
	path = strings.TrimSpace(path)
	if path == "" {
		return false
	}
	if !isLocalMachine {
		return isLocalGitWorktree(path)
	}
	_, err := os.Stat(path)
	return err == nil || !errors.Is(err, os.ErrNotExist)
}

func isLocalGitWorktree(path string) bool {
	path = strings.TrimSpace(path)
	if path == "" {
		return false
	}
	fi, err := os.Stat(path)
	if err != nil || !fi.IsDir() {
		return false
	}
	_, err = os.Stat(filepath.Join(path, ".git"))
	return err == nil
}

func isBareMirrorReady(mirrorPath string) bool {
	mirrorPath = strings.TrimSpace(mirrorPath)
	if mirrorPath == "" {
		return false
	}
	_, err := os.Stat(filepath.Join(mirrorPath, "HEAD"))
	return err == nil
}

func cleanComparablePath(p string) string {
	p = protocol.ExpandPath(strings.TrimSpace(p))
	if p == "" {
		return ""
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return filepath.Clean(p)
	}
	if real, err := filepath.EvalSymlinks(abs); err == nil {
		return filepath.Clean(real)
	}
	return filepath.Clean(abs)
}

func sumDiffFileStats(files []protocol.DiffFileStat) (int, int) {
	ins, del := 0, 0
	for _, f := range files {
		ins += f.Insertions
		del += f.Deletions
	}
	return ins, del
}

func nonNilDiffStats(files []protocol.DiffFileStat) []protocol.DiffFileStat {
	if files == nil {
		return []protocol.DiffFileStat{}
	}
	return files
}
