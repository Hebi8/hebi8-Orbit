package store_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

func openTestStore(t *testing.T) *store.Store {
	t.Helper()
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "orbit.sqlite")
	s, err := store.Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("store.Open failed: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })

	// Seed two projects and two machines
	now := time.Now().UnixMilli()
	err = s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		for _, p := range []struct{ id, name string }{
			{"proj-a", "Project A"},
			{"proj-b", "Project B"},
		} {
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO projects (project_id, display_name, repo_identity, default_branch, mirror_bare_path, config_json, archived, updated_at)
				VALUES (?, ?, ?, 'main', ?, '{}', 0, ?)
			`, p.id, p.name, "github.com/example/"+p.id, "/tmp/"+p.id+".git", now); err != nil {
				return err
			}
		}
		for _, m := range []struct{ id, tr string }{
			{"hub-node", "local_ws"},
			{"mac-node", "remote_ws"},
			{"deploy-vps", "ssh_outbound"},
		} {
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO machines (machine_id, transport_mode, status, capabilities_json, resources_json, updated_at)
				VALUES (?, ?, 'online', '[]', '{}', ?)
			`, m.id, m.tr, now); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed failed: %v", err)
	}
	return s
}

func seedTask(t *testing.T, s *store.Store, taskID, projectID string) {
	t.Helper()
	now := time.Now().UnixMilli()
	err := s.WithWriteTx(context.Background(), func(tx *sql.Tx) error {
		_, err := tx.Exec(`
			INSERT INTO tasks (task_id, project_id, title, goal, required_capability, state, created_by, created_at, updated_at)
			VALUES (?, ?, 'Task Title', 'Task Goal', 'primary-dev', 'queued', 'human', ?, ?)
		`, taskID, projectID, now, now)
		return err
	})
	if err != nil {
		t.Fatalf("seedTask %s failed: %v", taskID, err)
	}
}

// 1. waiting_resource active uniqueness (idx_attempts_one_active_per_task)
func TestConstraint_WaitingResourceActiveUniquePerTask(t *testing.T) {
	t.Parallel()
	s := openTestStore(t)
	ctx := context.Background()
	seedTask(t, s, "tsk_1", "proj-a")
	now := time.Now().UnixMilli()

	// Insert first attempt in waiting_resource (an active state)
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec(`
			INSERT INTO attempts (attempt_id, task_id, project_id, attempt_no, machine_id, adapter, trigger_kind, state, lease_token, lease_expires_at, started_at)
			VALUES ('att_1', 'tsk_1', 'proj-a', 1, 'mac-node', 'agy', 'initial', 'waiting_resource', 'tok1', ?, ?)
		`, now+45000, now)
		return err
	})
	if err != nil {
		t.Fatalf("insert waiting_resource attempt failed: %v", err)
	}

	// Second active attempt for same task MUST be blocked by idx_attempts_one_active_per_task
	err = s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec(`
			INSERT INTO attempts (attempt_id, task_id, project_id, attempt_no, machine_id, adapter, trigger_kind, state, lease_token, lease_expires_at, started_at)
			VALUES ('att_2', 'tsk_1', 'proj-a', 2, 'mac-node', 'agy', 'retry', 'leased', 'tok2', ?, ?)
		`, now+45000, now)
		return err
	})
	if err == nil {
		t.Fatalf("expected unique index violation for second active attempt while first is waiting_resource")
	}

	// Once att_1 moves to terminal state 'cancelled', att_2 MUST succeed
	err = s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.Exec(`UPDATE attempts SET state = 'cancelled', finished_at = ? WHERE attempt_id = 'att_1'`, now); err != nil {
			return err
		}
		_, err := tx.Exec(`
			INSERT INTO attempts (attempt_id, task_id, project_id, attempt_no, machine_id, adapter, trigger_kind, state, lease_token, lease_expires_at, started_at)
			VALUES ('att_2', 'tsk_1', 'proj-a', 2, 'mac-node', 'agy', 'retry', 'leased', 'tok2', ?, ?)
		`, now+45000, now)
		return err
	})
	if err != nil {
		t.Fatalf("expected second attempt to succeed after first became cancelled: %v", err)
	}
}

// 2. Same wb_session_id active exclusivity (idx_attempts_one_active_per_session)
func TestConstraint_OneActiveAttemptPerSession(t *testing.T) {
	t.Parallel()
	s := openTestStore(t)
	ctx := context.Background()
	seedTask(t, s, "tsk_1", "proj-a")
	seedTask(t, s, "tsk_2", "proj-a")
	now := time.Now().UnixMilli()

	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.Exec(`
			INSERT INTO agent_sessions (wb_session_id, task_id, project_id, machine_id, adapter, cwd, desired_config_json, runtime_state, last_activity_at, created_at)
			VALUES ('ses_1', 'tsk_1', 'proj-a', 'hub-node', 'agy', '/tmp/wt1', '{}', 'live', ?, ?)
		`, now, now); err != nil {
			return err
		}
		_, err := tx.Exec(`
			INSERT INTO attempts (attempt_id, task_id, project_id, attempt_no, machine_id, adapter, wb_session_id, trigger_kind, state, lease_token, lease_expires_at, started_at)
			VALUES ('att_1', 'tsk_1', 'proj-a', 1, 'hub-node', 'agy', 'ses_1', 'initial', 'swarm_monitoring', 'tok1', ?, ?)
		`, now+45000, now)
		return err
	})
	if err != nil {
		t.Fatalf("seed session & active attempt failed: %v", err)
	}

	// Second active attempt reusing ses_1 MUST be blocked even on another task
	err = s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec(`
			INSERT INTO attempts (attempt_id, task_id, project_id, attempt_no, machine_id, adapter, wb_session_id, trigger_kind, state, lease_token, lease_expires_at, started_at)
			VALUES ('att_2', 'tsk_2', 'proj-a', 1, 'hub-node', 'agy', 'ses_1', 'followup', 'running', 'tok2', ?, ?)
		`, now+45000, now)
		return err
	})
	if err == nil {
		t.Fatalf("expected idx_attempts_one_active_per_session to reject concurrent reuse of ses_1")
	}
}

// 3. Same target_env concurrent ssh_deploy block (idx_attempts_one_running_deploy_per_env)
func TestConstraint_OneRunningDeployPerEnv(t *testing.T) {
	t.Parallel()
	s := openTestStore(t)
	ctx := context.Background()
	seedTask(t, s, "tsk_1", "proj-a")
	seedTask(t, s, "tsk_2", "proj-b")
	now := time.Now().UnixMilli()

	// Insert first running ssh_deploy on deploy-vps:prod
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec(`
			INSERT INTO attempts (attempt_id, task_id, project_id, attempt_no, machine_id, adapter, trigger_kind, target_env, deploy_phase, state, lease_token, lease_expires_at, started_at)
			VALUES ('att_d1', 'tsk_1', 'proj-a', 1, 'deploy-vps', 'ssh_deploy', 'deploy', 'deploy-vps:prod', 'pushing', 'running', 'tok1', ?, ?)
		`, now+45000, now)
		return err
	})
	if err != nil {
		t.Fatalf("insert first deploy failed: %v", err)
	}

	// Second concurrent running deploy on same target_env MUST fail
	err = s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec(`
			INSERT INTO attempts (attempt_id, task_id, project_id, attempt_no, machine_id, adapter, trigger_kind, target_env, deploy_phase, state, lease_token, lease_expires_at, started_at)
			VALUES ('att_d2', 'tsk_2', 'proj-b', 1, 'deploy-vps', 'ssh_deploy', 'deploy', 'deploy-vps:prod', 'pushing', 'running', 'tok2', ?, ?)
		`, now+45000, now)
		return err
	})
	if err == nil {
		t.Fatalf("expected idx_attempts_one_running_deploy_per_env to reject concurrent deploy on same target_env")
	}

	// A deploy on same target_env in 'waiting_approval' OR on a different target_env MUST succeed
	err = s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec(`
			INSERT INTO attempts (attempt_id, task_id, project_id, attempt_no, machine_id, adapter, trigger_kind, target_env, deploy_phase, state, lease_token, lease_expires_at, started_at)
			VALUES ('att_d2', 'tsk_2', 'proj-b', 1, 'deploy-vps', 'ssh_deploy', 'deploy', 'deploy-vps:prod', 'awaiting_approval', 'waiting_approval', 'tok2', ?, ?)
		`, now+45000, now)
		return err
	})
	if err != nil {
		t.Fatalf("expected waiting_approval deploy on same env to be allowed: %v", err)
	}
}

// 4. completion_source='typo' rejected while NULL allowed
func TestConstraint_CompletionSourceCheckAndNullable(t *testing.T) {
	t.Parallel()
	s := openTestStore(t)
	ctx := context.Background()
	seedTask(t, s, "tsk_1", "proj-a")
	now := time.Now().UnixMilli()

	// NULL completion_source MUST succeed
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec(`
			INSERT INTO attempts (attempt_id, task_id, project_id, attempt_no, machine_id, adapter, trigger_kind, state, completion_source, lease_token, lease_expires_at, started_at)
			VALUES ('att_null', 'tsk_1', 'proj-a', 1, 'hub-node', 'agy', 'initial', 'running', NULL, 'tok1', ?, ?)
		`, now+45000, now)
		return err
	})
	if err != nil {
		t.Fatalf("expected NULL completion_source to be allowed: %v", err)
	}

	// 'typo' completion_source MUST be rejected by CHECK constraint
	err = s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec(`
			INSERT INTO attempts (attempt_id, task_id, project_id, attempt_no, machine_id, adapter, trigger_kind, state, completion_source, lease_token, lease_expires_at, started_at)
			VALUES ('att_typo', 'tsk_1', 'proj-a', 2, 'hub-node', 'agy', 'retry', 'succeeded', 'typo', 'tok2', ?, ?)
		`, now+45000, now)
		return err
	})
	if err == nil {
		t.Fatalf("expected completion_source='typo' to be rejected by CHECK constraint")
	}
}

// 5. Cross-task / cross-project deliveries & annotations rejected by composite foreign keys
func TestConstraint_CompositeForeignKeysPreventCrossTaskPollution(t *testing.T) {
	t.Parallel()
	s := openTestStore(t)
	ctx := context.Background()
	seedTask(t, s, "tsk_a", "proj-a")
	seedTask(t, s, "tsk_b", "proj-b")
	now := time.Now().UnixMilli()

	// Create valid attempt on (att_a, tsk_a, proj-a)
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec(`
			INSERT INTO attempts (attempt_id, task_id, project_id, attempt_no, machine_id, adapter, trigger_kind, state, completion_source, lease_token, lease_expires_at, started_at, finished_at)
			VALUES ('att_a', 'tsk_a', 'proj-a', 1, 'hub-node', 'manual', 'manual_import', 'succeeded', 'manual_import', 'tok1', ?, ?, ?)
		`, now, now, now)
		return err
	})
	if err != nil {
		t.Fatalf("seed attempt failed: %v", err)
	}

	// Delivery claiming task tsk_b while pointing to attempt att_a (which belongs to tsk_a) MUST fail!
	err = s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec(`
			INSERT INTO deliveries (delivery_id, project_id, task_id, attempt_id, source_machine_id, repo_identity, base_sha, head_sha, git_ref, kind, summary, manifest_json, created_at)
			VALUES ('dlv_bad', 'proj-b', 'tsk_b', 'att_a', 'hub-node', 'repo', 'aaa', 'bbb', 'refs/orbit/deliveries/dlv_bad', 'code_diff', 'bad', '{}', ?)
		`, now)
		return err
	})
	if err == nil {
		t.Fatalf("expected composite FK to reject delivery with mismatched (attempt_id, task_id, project_id)")
	}

	// Insert valid delivery on (dlv_a, tsk_a, proj-a)
	err = s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec(`
			INSERT INTO deliveries (delivery_id, project_id, task_id, attempt_id, source_machine_id, repo_identity, base_sha, head_sha, git_ref, kind, summary, manifest_json, created_at)
			VALUES ('dlv_a', 'proj-a', 'tsk_a', 'att_a', 'hub-node', 'repo', 'aaa', 'bbb', 'refs/orbit/deliveries/dlv_a', 'code_diff', 'ok', '{}', ?)
		`, now)
		return err
	})
	if err != nil {
		t.Fatalf("insert valid delivery failed: %v", err)
	}

	// Annotation pointing to dlv_a but claiming tsk_b / proj-b MUST be rejected by composite FK!
	err = s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec(`
			INSERT INTO annotations (annotation_id, project_id, task_id, delivery_id, source, anchor_json, body, status, created_at)
			VALUES ('ann_bad', 'proj-b', 'tsk_b', 'dlv_a', 'diff_drawer', '{}', 'cross-task', 'open', ?)
		`, now)
		return err
	})
	if err == nil {
		t.Fatalf("expected composite FK to reject annotation with mismatched (delivery_id, task_id, project_id)")
	}

	// Also verify application-level CreateAnnotation rejects mismatched claimed project/task
	_, _, _, err = s.CreateAnnotation(ctx, store.CreateAnnotationParams{
		DeliveryID:     "dlv_a",
		ClaimedProject: "proj-b",
		Source:         protocol.AnnotationSourceDiffDrawer,
		Body:           "mismatch",
	})
	if !errors.Is(err, store.ErrOwnershipMismatch) {
		t.Fatalf("expected ErrOwnershipMismatch from CreateAnnotation, got %v", err)
	}
}

// 6. approvals.decided_by='pa' rejected while 'human' and NULL allowed
func TestConstraint_ApprovalsDecidedByRejectsPA(t *testing.T) {
	t.Parallel()
	s := openTestStore(t)
	ctx := context.Background()
	seedTask(t, s, "tsk_1", "proj-a")
	now := time.Now().UnixMilli()

	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec(`
			INSERT INTO attempts (attempt_id, task_id, project_id, attempt_no, machine_id, adapter, trigger_kind, state, lease_token, lease_expires_at, started_at)
			VALUES ('att_1', 'tsk_1', 'proj-a', 1, 'deploy-vps', 'ssh_deploy', 'deploy', 'waiting_approval', 'tok1', ?, ?)
		`, now+45000, now)
		return err
	})
	if err != nil {
		t.Fatalf("seed attempt failed: %v", err)
	}

	// decided_by='pa' MUST be rejected
	err = s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec(`
			INSERT INTO approvals (
				approval_id, project_id, task_id, attempt_id, kind, action_name, target_env,
				input_sha, payload_json, payload_sha256, options_json, requested_by, state,
				decided_by, expires_at, created_at
			) VALUES (
				'apr_bad', 'proj-a', 'tsk_1', 'att_1', 'hetz_deploy', 'ssh_deploy', 'deploy-vps:prod',
				'abc123', '{}', 'hash123', '[]', 'pa', 'approved_pending_delivery',
				'pa', ?, ?
			)
		`, now+60000, now)
		return err
	})
	if err == nil {
		t.Fatalf("expected approvals.decided_by='pa' to be rejected by CHECK constraint")
	}

	// decided_by='human' MUST succeed
	err = s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec(`
			INSERT INTO approvals (
				approval_id, project_id, task_id, attempt_id, kind, action_name, target_env,
				input_sha, payload_json, payload_sha256, options_json, requested_by, state,
				decided_by, expires_at, created_at
			) VALUES (
				'apr_ok', 'proj-a', 'tsk_1', 'att_1', 'hetz_deploy', 'ssh_deploy', 'deploy-vps:prod',
				'abc123', '{}', 'hash123', '[]', 'pa', 'approved_pending_delivery',
				'human', ?, ?
			)
		`, now+60000, now)
		return err
	})
	if err != nil {
		t.Fatalf("expected approvals.decided_by='human' to succeed: %v", err)
	}
}

// 7. Main state change + events + inbox_items atomic single-transaction commit (and full rollback on failure)
func TestAtomicity_StateEventInboxSingleTransaction(t *testing.T) {
	t.Parallel()
	s := openTestStore(t)
	ctx := context.Background()

	// Success case: CreateManualImportDelivery writes task + attempt + delivery + events + inbox_items atomically
	res, err := s.CreateManualImportDelivery(ctx, store.ManualImportParams{
		DeliveryID:      "dlv_01TESTATOMIC000000000001",
		ProjectID:       "proj-a",
		Title:           "Atomic Delivery",
		Summary:         "Initial atomic test",
		SourceMachineID: "hub-node",
		RepoIdentity:    "github.com/example/proj-a",
		BaseSHA:         "1111111111111111111111111111111111111111",
		HeadSHA:         "2222222222222222222222222222222222222222",
		GitRef:          "refs/orbit/deliveries/dlv_01TESTATOMIC000000000001",
		Manifest:        protocol.DeliveryManifest{FilesChanged: 2, Insertions: 10, Deletions: 3},
	})
	if err != nil {
		t.Fatalf("CreateManualImportDelivery failed: %v", err)
	}
	if res.Task.State != protocol.TaskStateInReview || res.InboxItem.Category != protocol.InboxDeliveryReview || len(res.Events) < 2 {
		t.Fatalf("unexpected atomic result: task=%+v inbox=%+v events=%d", res.Task, res.InboxItem, len(res.Events))
	}

	// Bootstrap must reflect all three in one read snapshot
	boot, err := s.Bootstrap(ctx, nil)
	if err != nil {
		t.Fatalf("Bootstrap failed: %v", err)
	}
	if len(boot.OpenInboxItems) != 1 || boot.SnapshotSeq < 2 {
		t.Fatalf("expected 1 open inbox item and snapshotSeq >= 2, got inbox=%d seq=%d", len(boot.OpenInboxItems), boot.SnapshotSeq)
	}

	// Rollback case: simulate failure on inbox_items inside a write tx -> task & events must also roll back
	now := time.Now().UnixMilli()
	err = s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.Exec(`
			INSERT INTO tasks (task_id, project_id, title, goal, required_capability, state, created_by, created_at, updated_at)
			VALUES ('tsk_rollback', 'proj-a', 'Will Rollback', 'Goal', 'primary-dev', 'in_review', 'human', ?, ?)
		`, now, now); err != nil {
			return err
		}
		if _, err := tx.Exec(`
			INSERT INTO events (event_id, stream_id, project_id, task_id, actor_kind, actor_id, kind, visibility, payload_json, created_at)
			VALUES ('evt_rollback', 'task:tsk_rollback', 'proj-a', 'tsk_rollback', 'human', 'u', 'task.created', 'timeline', '{}', ?)
		`, now); err != nil {
			return err
		}
		// Violate inbox_items category CHECK constraint
		_, err := tx.Exec(`
			INSERT INTO inbox_items (inbox_id, project_id, task_id, category, ref_id, title, summary, priority, state, created_at, updated_at)
			VALUES ('inb_bad', 'proj-a', 'tsk_rollback', 'invalid_cat', 'ref', 't', 's', 1, 'open', ?, ?)
		`, now, now)
		return err
	})
	if err == nil {
		t.Fatalf("expected invalid inbox category to abort transaction")
	}

	var taskCount, eventCount int
	_ = s.ReadDB().QueryRow(`SELECT COUNT(*) FROM tasks WHERE task_id = 'tsk_rollback'`).Scan(&taskCount)
	_ = s.ReadDB().QueryRow(`SELECT COUNT(*) FROM events WHERE event_id = 'evt_rollback'`).Scan(&eventCount)
	if taskCount != 0 || eventCount != 0 {
		t.Fatalf("transaction did not roll back atomically: taskCount=%d eventCount=%d", taskCount, eventCount)
	}
}

// 8. BackupTo hot backup integrity verification under WAL mode
func TestBackupTo_HotBackupIntegrity(t *testing.T) {
	t.Parallel()
	s := openTestStore(t)
	ctx := context.Background()

	// Verify journal_mode is WAL
	var mode string
	if err := s.WriteDB().QueryRow(`PRAGMA journal_mode`).Scan(&mode); err != nil {
		t.Fatalf("query journal_mode: %v", err)
	}
	if mode != "wal" {
		t.Fatalf("expected WAL journal_mode, got %q", mode)
	}

	// Write live data into WAL
	_, err := s.CreateManualImportDelivery(ctx, store.ManualImportParams{
		DeliveryID:      "dlv_01BACKUPTEST00000000001",
		ProjectID:       "proj-a",
		Title:           "Backup Verification",
		Summary:         "Verify hot backup captures WAL commits",
		SourceMachineID: "hub-node",
		RepoIdentity:    "github.com/example/proj-a",
		BaseSHA:         "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		HeadSHA:         "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
		GitRef:          "refs/orbit/deliveries/dlv_01BACKUPTEST00000000001",
		Manifest:        protocol.DeliveryManifest{FilesChanged: 1, Insertions: 5, Deletions: 1},
	})
	if err != nil {
		t.Fatalf("seed delivery for backup failed: %v", err)
	}

	backupPath := filepath.Join(t.TempDir(), "backups", "orbit-backup.sqlite")
	if err := s.BackupTo(ctx, backupPath); err != nil {
		t.Fatalf("BackupTo failed: %v", err)
	}

	// Open the backup independently and verify PRAGMA integrity_check == ok + data present
	restored, err := store.Open(ctx, backupPath)
	if err != nil {
		t.Fatalf("open restored backup failed: %v", err)
	}
	defer restored.Close()

	var integrity string
	if err := restored.ReadDB().QueryRow(`PRAGMA integrity_check`).Scan(&integrity); err != nil {
		t.Fatalf("PRAGMA integrity_check failed: %v", err)
	}
	if integrity != "ok" {
		t.Fatalf("expected PRAGMA integrity_check == ok, got %q", integrity)
	}

	dlv, _, _, _, err := restored.GetDeliveryDetail(ctx, "dlv_01BACKUPTEST00000000001")
	if err != nil {
		t.Fatalf("expected delivery in backup DB: %v", err)
	}
	if dlv.HeadSHA != "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb" {
		t.Fatalf("unexpected headSha in restored backup: %s", dlv.HeadSHA)
	}
}

func TestManualImport_ConflictIdempotencyBlobRefCountAndReviewComplete(t *testing.T) {
	t.Parallel()
	s := openTestStore(t)
	ctx := context.Background()

	sha := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	// Repeated PutBlobRecord must keep ref_count = 0
	if err := s.PutBlobRecord(ctx, sha, 42, "/tmp/blob-a"); err != nil {
		t.Fatal(err)
	}
	if err := s.PutBlobRecord(ctx, sha, 42, "/tmp/blob-a"); err != nil {
		t.Fatal(err)
	}
	rec, err := s.GetBlobRecord(ctx, sha)
	if err != nil || rec.RefCount != 0 {
		t.Fatalf("expected ref_count=0 after PUTs, got %+v err=%v", rec, err)
	}

	// Wrong manifest blob size MUST fail with ErrBlobMismatch
	_, err = s.CreateManualImportDelivery(ctx, store.ManualImportParams{
		DeliveryID:      "dlv_01BADSIZE000000000001",
		ProjectID:       "proj-a",
		Summary:         "bad size",
		SourceMachineID: "hub-node",
		RepoIdentity:    "repo",
		BaseSHA:         "1111111111111111111111111111111111111111",
		HeadSHA:         "2222222222222222222222222222222222222222",
		GitRef:          "refs/orbit/deliveries/dlv_01BADSIZE000000000001",
		Manifest: protocol.DeliveryManifest{
			Blobs: []protocol.BlobManifestItem{{Path: "a.bin", SHA256: sha, Size: 999}},
		},
	})
	if !errors.Is(err, store.ErrBlobMismatch) {
		t.Fatalf("expected ErrBlobMismatch for mismatched manifest blob size, got %v", err)
	}

	// New delivery referencing same blob twice under two paths -> ref_count increments ONCE (+1)
	baseParams := store.ManualImportParams{
		DeliveryID:      "dlv_01IDEMP0000000000001",
		ProjectID:       "proj-a",
		Summary:         "ok",
		SourceMachineID: "hub-node",
		RepoIdentity:    "repo",
		BaseSHA:         "1111111111111111111111111111111111111111",
		HeadSHA:         "2222222222222222222222222222222222222222",
		GitRef:          "refs/orbit/deliveries/dlv_01IDEMP0000000000001",
		Manifest: protocol.DeliveryManifest{
			Blobs: []protocol.BlobManifestItem{
				{Path: "a.bin", SHA256: sha, Size: 42},
				{Path: "copy.bin", SHA256: sha, Size: 42},
			},
		},
	}
	res1, err := s.CreateManualImportDelivery(ctx, baseParams)
	if err != nil || !res1.Created {
		t.Fatalf("first import failed: err=%v created=%v", err, res1.Created)
	}
	rec, _ = s.GetBlobRecord(ctx, sha)
	if rec.RefCount != 1 {
		t.Fatalf("expected ref_count=1 (deduped per delivery), got %d", rec.RefCount)
	}

	// Exact idempotent replay -> Created=false, ref_count stays 1
	res2, err := s.CreateManualImportDelivery(ctx, baseParams)
	if err != nil || res2.Created || res2.Delivery.DeliveryID != res1.Delivery.DeliveryID {
		t.Fatalf("expected idempotent replay Created=false, got err=%v created=%v", err, res2.Created)
	}
	rec, _ = s.GetBlobRecord(ctx, sha)
	if rec.RefCount != 1 {
		t.Fatalf("expected ref_count to remain 1 on replay, got %d", rec.RefCount)
	}

	// Same deliveryId with different headSha -> ErrConflict!
	conflictParams := baseParams
	conflictParams.HeadSHA = "3333333333333333333333333333333333333333"
	if _, err := s.CreateManualImportDelivery(ctx, conflictParams); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("expected ErrConflict for mismatched headSha on existing deliveryId, got %v", err)
	}

	// Same deliveryId with different projectId -> ErrConflict!
	conflictProj := baseParams
	conflictProj.ProjectID = "proj-b"
	if _, err := s.CreateManualImportDelivery(ctx, conflictProj); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("expected ErrConflict for mismatched projectId on existing deliveryId, got %v", err)
	}
}

func TestGetTaskTimeline_ReturnsLatestPageAscending(t *testing.T) {
	t.Parallel()
	s := openTestStore(t)
	ctx := context.Background()
	seedTask(t, s, "tsk_many", "proj-a")
	now := time.Now().UnixMilli()

	// Insert 520 timeline events
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		for i := 1; i <= 520; i++ {
			_, err := tx.Exec(`
				INSERT INTO events (event_id, stream_id, project_id, task_id, actor_kind, actor_id, kind, visibility, payload_json, created_at)
				VALUES (?, 'task:tsk_many', 'proj-a', 'tsk_many', 'system', 'sys', 'task.state_changed', 'timeline', '{}', ?)
			`, fmt.Sprintf("evt_many_%04d", i), now+int64(i))
			if err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed 520 events failed: %v", err)
	}

	tl, err := s.GetTaskTimeline(ctx, "tsk_many", 0, false)
	if err != nil {
		t.Fatalf("GetTaskTimeline failed: %v", err)
	}
	if len(tl.Events) != 500 {
		t.Fatalf("expected latest 500 events, got %d", len(tl.Events))
	}
	if tl.Events[0].EventID != "evt_many_0021" || tl.Events[499].EventID != "evt_many_0520" {
		t.Fatalf("expected ascending latest page 21..520, got %s..%s", tl.Events[0].EventID, tl.Events[499].EventID)
	}

	// Paginate backwards using beforeSeq = tl.Events[0].Seq -> must return 1..20 ascending
	older, err := s.GetTaskTimeline(ctx, "tsk_many", tl.Events[0].Seq, false)
	if err != nil {
		t.Fatalf("GetTaskTimeline beforeSeq failed: %v", err)
	}
	if len(older.Events) != 20 || older.Events[0].EventID != "evt_many_0001" || older.Events[19].EventID != "evt_many_0020" {
		t.Fatalf("expected older page 1..20, got len=%d", len(older.Events))
	}
}

func TestTaskTimelineExposesRealTokenUsageAndContextUsage(t *testing.T) {
	t.Parallel()
	s := openTestStore(t)
	ctx := context.Background()

	created, err := s.CreateTask(ctx, store.CreateTaskParams{
		ProjectID:     "proj-a",
		Title:         "Usage Task",
		Goal:          "Check usage fields",
		MachineID:     "hub-node",
		Adapter:       protocol.AdapterCodex,
		CreateAttempt: true,
		LeaseTTLMs:    60000,
	})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UnixMilli()
	_, err = s.IngestOutboxBatch(ctx, "hub-node", "run-usage", protocol.AttemptOutboxBatchFrame{
		AttemptID:  created.Attempt.AttemptID,
		LeaseToken: created.Attempt.LeaseToken,
		Items: []protocol.OutboxItem{
			{
				OutboxSeq: 1,
				EventID:   "ev_u_start",
				FrameType: protocol.OutboxFrameState,
				TS:        now,
				Payload: map[string]any{
					"state":             string(protocol.AttemptRunning),
					"providerSessionId": "prov_usage_1",
				},
			},
			{
				OutboxSeq: 2,
				EventID:   "ev_u_ctx",
				FrameType: protocol.OutboxFrameEvents,
				TS:        now + 10,
				Payload: map[string]any{
					"kind":       string(protocol.EventACPUsage),
					"visibility": string(protocol.VisibilityRawACP),
					"actorKind":  string(protocol.ActorAgent),
					"actorId":    "codex",
					"payload":    map[string]any{"used": 18400, "size": 200000},
				},
			},
			{
				OutboxSeq: 3,
				EventID:   "ev_u_done",
				FrameType: protocol.OutboxFrameState,
				TS:        now + 20,
				Payload: map[string]any{
					"state":            string(protocol.AttemptSucceeded),
					"completionSource": string(protocol.CompletionPromptEndTurn),
					"tokenUsage": map[string]any{
						"input":      1200,
						"output":     350,
						"cachedRead": 400,
						"thought":    150,
					},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("ingest usage outbox: %v", err)
	}

	tl, err := s.GetTaskTimeline(ctx, created.Task.TaskID, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(tl.Attempts) != 1 || tl.Attempts[0].TokenUsage == nil {
		t.Fatalf("expected AttemptView.TokenUsage populated, got %+v", tl.Attempts)
	}
	tu := tl.Attempts[0].TokenUsage
	if tu.Input != 1200 || tu.Output != 350 || tu.CachedRead != 400 || tu.Thought != 150 {
		t.Fatalf("unexpected TokenUsage: %+v", tu)
	}
	if tl.ContextUsage == nil || tl.ContextUsage.Used != 18400 || tl.ContextUsage.Size != 200000 || tl.ContextUsage.AttemptID != created.Attempt.AttemptID {
		t.Fatalf("unexpected ContextUsage: %+v", tl.ContextUsage)
	}

	// Locking/killing agent_sessions (e.g. after fold-rollover) resets live ContextUsage to nil
	if _, err := s.LockTaskAgentSessions(ctx, created.Task.TaskID); err != nil {
		t.Fatal(err)
	}
	tlAfterLock, err := s.GetTaskTimeline(ctx, created.Task.TaskID, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	if tlAfterLock.ContextUsage != nil {
		t.Fatalf("expected ContextUsage=nil after session locked/dead, got %+v", tlAfterLock.ContextUsage)
	}

	// Subsequent manual import delivery (attempt with wb_session_id = NULL) MUST NOT resurrect locked session's old ContextUsage!
	if _, err := s.CreateManualImportDelivery(ctx, store.ManualImportParams{
		DeliveryID:      "dlv_manual_after_lock",
		ProjectID:       "proj-a",
		TaskID:          created.Task.TaskID,
		Title:           "Usage Task",
		Summary:         "Manual import after session lock",
		SourceMachineID: "hub-node",
		BaseSHA:         "1111111111111111111111111111111111111111",
		HeadSHA:         "2222222222222222222222222222222222222222",
		GitRef:          "refs/orbit/deliveries/dlv_manual_after_lock",
		Kind:            protocol.DeliveryCodeDiff,
		ActorID:         "human",
	}); err != nil {
		t.Fatalf("CreateManualImportDelivery failed: %v", err)
	}
	tlAfterManual, err := s.GetTaskTimeline(ctx, created.Task.TaskID, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	if tlAfterManual.ContextUsage != nil {
		t.Fatalf("manual import attempt must NOT resurrect locked session ContextUsage, got %+v", tlAfterManual.ContextUsage)
	}
}

func TestSubmitFollowupAtomicDelegationSentAtomicity(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openTestStore(t)

	parent, err := s.CreateTask(ctx, store.CreateTaskParams{
		ProjectID:     "proj-a",
		Title:         "Parent",
		Goal:          "coordinate",
		MachineID:     "hub-node",
		Adapter:       protocol.AdapterClaude,
		CreateAttempt: true,
		LeaseTTLMs:    60000,
	})
	if err != nil {
		t.Fatal(err)
	}
	sibA, err := s.CreateTask(ctx, store.CreateTaskParams{
		ProjectID:     "proj-a",
		ParentTaskID:  parent.Task.TaskID,
		Title:         "Sib A",
		Goal:          "sender",
		MachineID:     "hub-node",
		Adapter:       protocol.AdapterClaude,
		CreateAttempt: true,
		LeaseTTLMs:    60000,
	})
	if err != nil {
		t.Fatal(err)
	}
	sibB, err := s.CreateTask(ctx, store.CreateTaskParams{
		ProjectID:     "proj-a",
		ParentTaskID:  parent.Task.TaskID,
		Title:         "Sib B",
		Goal:          "receiver",
		MachineID:     "hub-node",
		Adapter:       protocol.AdapterClaude,
		CreateAttempt: true,
		LeaseTTLMs:    60000,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Case 1: Invalid DelegationSent.SenderTaskID MUST fail AND roll back receiver enqueue atomically.
	_, err = s.SubmitFollowupAtomic(ctx, store.SubmitFollowupParams{
		TaskID:        sibB.Task.TaskID,
		Body:          "must rollback on sender error",
		DesiredConfig: map[string]string{"mode": "auto", "model": "discarded"},
		Mode:          protocol.FollowupModeQueue,
		MachineID:     "hub-node",
		Adapter:       protocol.AdapterClaude,
		ActorKind:     protocol.ActorAgent,
		ActorID:       "agent:hub-node",
		DelegationSent: &store.RecordDelegationSentParams{
			SenderTaskID:    "tsk_nonexistent_sender",
			SenderAttemptID: sibA.Attempt.AttemptID,
			TargetTaskID:    sibB.Task.TaskID,
			Relation:        "sibling",
			Mode:            protocol.FollowupModeQueue,
			Summary:         "must rollback",
			ActorID:         "agent:hub-node",
		},
	})
	if !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("expected ErrNotFound when delegation sender missing, got %v", err)
	}
	tlB, err := s.GetTaskTimeline(ctx, sibB.Task.TaskID, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(tlB.RuntimeConfig) != 0 {
		t.Fatalf("failed submit changed task preferences: %v", tlB.RuntimeConfig)
	}
	if len(tlB.PendingInputs) != 0 {
		t.Fatalf("expected 0 pending inputs after atomic rollback, got %d", len(tlB.PendingInputs))
	}

	// Case 2: Valid DelegationSent while target is busy atomically commits BOTH receiver pending input AND sender delegation.sent event.
	subBusy, err := s.SubmitFollowupAtomic(ctx, store.SubmitFollowupParams{
		TaskID:    sibB.Task.TaskID,
		Body:      "ping busy sibling",
		Mode:      protocol.FollowupModeQueue,
		MachineID: "hub-node",
		Adapter:   protocol.AdapterClaude,
		ActorKind: protocol.ActorAgent,
		ActorID:   "agent:hub-node",
		PayloadExtra: map[string]any{
			"delegatedFromTaskId": sibA.Task.TaskID,
			"delegatedRelation":   "sibling",
		},
		DelegationSent: &store.RecordDelegationSentParams{
			SenderTaskID:    sibA.Task.TaskID,
			SenderAttemptID: sibA.Attempt.AttemptID,
			TargetTaskID:    sibB.Task.TaskID,
			Relation:        "sibling",
			Mode:            protocol.FollowupModeQueue,
			Summary:         "ping busy sibling",
			ActorID:         "agent:hub-node",
		},
	})
	if err != nil {
		t.Fatalf("atomic busy delegation followup failed: %v", err)
	}
	if subBusy.PendingInput == nil {
		t.Fatalf("expected queued pending input on busy sibling")
	}
	var foundSentInResult bool
	for _, ev := range subBusy.Events {
		if ev.Kind == protocol.EventDelegationSent && ev.TaskID == sibA.Task.TaskID && ev.AttemptID == sibA.Attempt.AttemptID {
			foundSentInResult = true
		}
	}
	if !foundSentInResult {
		t.Fatalf("expected delegation.sent in SubmitFollowupResult.Events for broadcast, got %+v", subBusy.Events)
	}

	// Case 3: Idle target -> direct attempt + atomic delegation.sent event.
	now := time.Now().UnixMilli()
	if _, err := s.IngestOutboxBatch(ctx, "hub-node", "run-sib", protocol.AttemptOutboxBatchFrame{
		AttemptID:  sibB.Attempt.AttemptID,
		LeaseToken: sibB.Attempt.LeaseToken,
		Items: []protocol.OutboxItem{
			{
				OutboxSeq: 1,
				EventID:   "ev_sib_done",
				FrameType: protocol.OutboxFrameState,
				TS:        now,
				Payload: map[string]any{
					"state":            string(protocol.AttemptSucceeded),
					"completionSource": string(protocol.CompletionPromptEndTurn),
				},
			},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DeletePendingInput(ctx, sibB.Task.TaskID, subBusy.PendingInput.InputID, "human"); err != nil {
		t.Fatal(err)
	}
	subIdle, err := s.SubmitFollowupAtomic(ctx, store.SubmitFollowupParams{
		TaskID:    sibB.Task.TaskID,
		Body:      "ping idle sibling",
		Mode:      protocol.FollowupModeQueue,
		MachineID: "hub-node",
		Adapter:   protocol.AdapterClaude,
		ActorKind: protocol.ActorAgent,
		ActorID:   "agent:hub-node",
		PayloadExtra: map[string]any{
			"delegatedFromTaskId": sibA.Task.TaskID,
			"delegatedRelation":   "sibling",
		},
		DelegationSent: &store.RecordDelegationSentParams{
			SenderTaskID:    sibA.Task.TaskID,
			SenderAttemptID: sibA.Attempt.AttemptID,
			TargetTaskID:    sibB.Task.TaskID,
			Relation:        "sibling",
			Mode:            protocol.FollowupModeQueue,
			Summary:         "ping idle sibling",
			ActorID:         "agent:hub-node",
		},
	})
	if err != nil {
		t.Fatalf("atomic idle delegation followup failed: %v", err)
	}
	if subIdle.Attempt == nil {
		t.Fatalf("expected direct attempt on idle sibling")
	}
	tlA, err := s.GetTaskTimeline(ctx, sibA.Task.TaskID, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	sentCount := 0
	for _, ev := range tlA.Events {
		if ev.Kind == protocol.EventDelegationSent {
			sentCount++
		}
	}
	if sentCount != 2 {
		t.Fatalf("expected 2 atomic delegation.sent events on sender timeline, got %d", sentCount)
	}
}

func TestOpenReadOnlyEnforcesQueryOnly(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "readonly.sqlite")
	rwStore, err := store.Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer rwStore.Close()

	roStore, err := store.OpenReadOnly(ctx, dbPath)
	if err != nil {
		t.Fatalf("store.OpenReadOnly: %v", err)
	}
	defer roStore.Close()

	var count int
	if err := roStore.ReadDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations`).Scan(&count); err != nil || count < 1 {
		t.Fatalf("expected readable schema_migrations, count=%d err=%v", count, err)
	}
	if _, err := roStore.ReadDB().ExecContext(ctx, `INSERT INTO hub_settings (key, value_json, updated_at) VALUES ('ro_probe', '{}', 1)`); err == nil {
		t.Fatal("expected OpenReadOnly pool to reject write statements via query_only(1)")
	}
}

func TestReadPoolLimitsAndConcurrency(t *testing.T) {
	t.Parallel()

	cases := []struct {
		numCPU      int
		wantMaxOpen int
		wantMaxIdle int
	}{
		{numCPU: 0, wantMaxOpen: 8, wantMaxIdle: 4},
		{numCPU: 1, wantMaxOpen: 8, wantMaxIdle: 4},
		{numCPU: 4, wantMaxOpen: 8, wantMaxIdle: 4},
		{numCPU: 6, wantMaxOpen: 12, wantMaxIdle: 6},
		{numCPU: 8, wantMaxOpen: 16, wantMaxIdle: 8},
		{numCPU: 10, wantMaxOpen: 20, wantMaxIdle: 8},
		{numCPU: 12, wantMaxOpen: 24, wantMaxIdle: 8},
		{numCPU: 32, wantMaxOpen: 24, wantMaxIdle: 8},
	}
	for _, tc := range cases {
		gotOpen, gotIdle := store.ReadPoolLimits(tc.numCPU)
		if gotOpen != tc.wantMaxOpen || gotIdle != tc.wantMaxIdle {
			t.Fatalf("ReadPoolLimits(%d) = (%d, %d), want (%d, %d)",
				tc.numCPU, gotOpen, gotIdle, tc.wantMaxOpen, tc.wantMaxIdle)
		}
	}

	s := openTestStore(t)
	wantOpen, _ := store.ReadPoolLimits(runtime.NumCPU())
	if got := s.ReadDB().Stats().MaxOpenConnections; got != wantOpen {
		t.Fatalf("ReadDB().Stats().MaxOpenConnections = %d, want %d", got, wantOpen)
	}
	if got := s.WriteDB().Stats().MaxOpenConnections; got != 1 {
		t.Fatalf("WriteDB().Stats().MaxOpenConnections = %d, want 1", got)
	}

	// Verify 5 simultaneous read-only transactions can be held open without starving the ro pool.
	const concurrentReaders = 5
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	entered := make(chan struct{}, concurrentReaders)
	release := make(chan struct{})
	errCh := make(chan error, concurrentReaders)
	var wg sync.WaitGroup
	for range concurrentReaders {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errCh <- s.WithReadTx(ctx, func(tx *sql.Tx) error {
				var count int
				if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM tasks`).Scan(&count); err != nil {
					return err
				}
				entered <- struct{}{}
				select {
				case <-release:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			})
		}()
	}

	for i := range concurrentReaders {
		select {
		case <-entered:
		case <-ctx.Done():
			close(release)
			wg.Wait()
			t.Fatalf("timed out waiting for concurrent read tx %d/%d (read pool starved)", i+1, concurrentReaders)
		}
	}
	close(release)
	wg.Wait()
	close(errCh)
	for err := range errCh {
		if err != nil {
			t.Fatalf("concurrent WithReadTx failed: %v", err)
		}
	}
}

func TestMigrationV8AdapterUnbindPreservesAll14ForeignKeyChildTables(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "legacy-v7.sqlite")

	// 1. Create a normal DB first, populate all 14 FK child tables, then downgrade the 4 adapter
	//    tables to legacy v7 IN(...) CHECKs (without v8 marker or main_cli_bin/env_json).
	s0, err := store.Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("seed open: %v", err)
	}
	now := time.Now().UnixMilli()
	rw := s0.WriteDB()
	seedStmts := []struct {
		q    string
		args []any
	}{
		{`INSERT INTO projects (project_id, display_name, repo_identity, default_branch, mirror_bare_path, config_json, archived, updated_at)
		  VALUES ('demo-app', 'Demo', 'github.com/example/demo', 'main', '/tmp/demo.git', '{}', 0, ?)`, []any{now}},
		{`INSERT INTO machines (machine_id, transport_mode, status, capabilities_json, resources_json, updated_at)
		  VALUES ('hub-node', 'local_ws', 'online', '["primary-dev"]', '{}', ?)`, []any{now}},
		{`INSERT INTO tasks (task_id, project_id, title, goal, required_capability, preferred_adapter, state, created_by, created_at, updated_at)
		  VALUES ('tsk_parent', 'demo-app', 'Parent', 'goal', 'primary-dev', 'agy', 'running', 'human', ?, ?)`, []any{now, now}},
		{`INSERT INTO tasks (task_id, project_id, parent_task_id, title, goal, required_capability, preferred_adapter, state, created_by, created_at, updated_at, delegation_depth)
		  VALUES ('tsk_child', 'demo-app', 'tsk_parent', 'Child', 'child goal', 'primary-dev', 'claude', 'done', 'human', ?, ?, 1)`, []any{now, now}},
		{`INSERT INTO agent_sessions (wb_session_id, task_id, project_id, machine_id, adapter, cwd, desired_config_json, runtime_state, last_activity_at, created_at)
		  VALUES ('wbs_1', 'tsk_parent', 'demo-app', 'hub-node', 'agy', '/tmp', '{}', 'live', ?, ?)`, []any{now, now}},
		{`INSERT INTO attempts (attempt_id, task_id, project_id, attempt_no, machine_id, adapter, wb_session_id, trigger_kind, state, lease_token, lease_expires_at, started_at)
		  VALUES ('att_1', 'tsk_parent', 'demo-app', 1, 'hub-node', 'agy', 'wbs_1', 'initial', 'succeeded', 'tok_1', ?, ?)`, []any{now + 60000, now}},
		{`INSERT INTO task_pending_inputs (input_id, task_id, project_id, kind, payload_json, state, created_at, dispatched_attempt_id)
		  VALUES ('inp_1', 'tsk_parent', 'demo-app', 'followup', '{}', 'queued', ?, 'att_1')`, []any{now}},
		{`INSERT INTO deliveries (delivery_id, project_id, task_id, attempt_id, source_machine_id, repo_identity, base_sha, head_sha, git_ref, kind, summary, manifest_json, created_at)
		  VALUES ('del_1', 'demo-app', 'tsk_parent', 'att_1', 'hub-node', 'github.com/example/demo', 'aaa', 'bbb', 'refs/orbit/del_1', 'code_diff', 'sum', '{}', ?)`, []any{now}},
		{`INSERT INTO ryugi_bindings (binding_id, delivery_id, project_id, task_id, frozen_project_dir, artifact_locator, derived_artifact_id, open_url, created_at, updated_at)
		  VALUES ('ryu_1', 'del_1', 'demo-app', 'tsk_parent', '/tmp/snap', 'doc.md', 'der_1', 'http://localhost', ?, ?)`, []any{now, now}},
		{`INSERT INTO annotations (annotation_id, project_id, task_id, delivery_id, source, anchor_json, body, status, triggered_attempt_id, resolution_delivery_id, created_at)
		  VALUES ('ann_1', 'demo-app', 'tsk_parent', 'del_1', 'diff_drawer', '{}', 'note', 'open', 'att_1', 'del_1', ?)`, []any{now}},
		{`INSERT INTO approvals (approval_id, project_id, task_id, attempt_id, kind, action_name, target_env, input_sha, payload_json, payload_sha256, options_json, requested_by, state, expires_at, created_at)
		  VALUES ('apr_1', 'demo-app', 'tsk_parent', 'att_1', 'acp_tool_permission', 'exec', 'hub-node:worktree', 'aaa', '{}', 'sha', '[]', 'agent', 'pending', ?, ?)`, []any{now + 60000, now}},
		{`INSERT INTO inbox_items (inbox_id, project_id, task_id, category, ref_id, title, summary, state, created_at, updated_at)
		  VALUES ('inb_1', 'demo-app', 'tsk_parent', 'delivery_review', 'del_1', 'Review', 'sum', 'open', ?, ?)`, []any{now, now}},
		{`INSERT INTO task_sources (source_id, task_id, project_id, kind, label, uri_or_ref, created_at)
		  VALUES ('src_1', 'tsk_parent', 'demo-app', 'file', 'README', 'README.md', ?)`, []any{now}},
		{`INSERT INTO board_messages (message_id, task_id, project_id, author_name, body, created_at)
		  VALUES ('bm_1', 'tsk_parent', 'demo-app', 'worker', 'hi', ?)`, []any{now}},
		{`INSERT INTO board_members (task_id, project_id, member_name, worker_task_id, updated_at)
		  VALUES ('tsk_parent', 'demo-app', 'worker-1', 'tsk_child', ?)`, []any{now}},
		{`INSERT INTO child_parent_notifications (child_attempt_id, child_task_id, parent_task_id, child_state, status, created_at)
		  VALUES ('att_child_1', 'tsk_child', 'tsk_parent', 'succeeded', 'pending', ?)`, []any{now}},
		{`INSERT INTO task_continuity_state (task_id, tier, updated_at)
		  VALUES ('tsk_parent', 'interactive', ?)`, []any{now}},
		{`INSERT INTO task_context_inputs (input_id, task_id, actor_kind, actor_id, provenance, raw_body, raw_sha256, created_at)
		  VALUES ('cin_1', 'tsk_parent', 'human', 'u1', 'human_direct', 'hello', 'deadbeef', ?)`, []any{now}},
		{`INSERT INTO machine_agent_settings (machine_id, adapter, enabled, bin, updated_at)
		  VALUES ('hub-node', 'claude', 1, '/usr/local/bin/claude-agent-acp', ?)`, []any{now}},
	}
	for i, st := range seedStmts {
		if _, err := rw.ExecContext(ctx, st.q, st.args...); err != nil {
			t.Fatalf("seed stmt %d failed: %v", i, err)
		}
	}
	if err := s0.Close(); err != nil {
		t.Fatal(err)
	}

	rawDB, err := sql.Open("sqlite3", "file:"+filepath.ToSlash(dbPath))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rawDB.ExecContext(ctx, `PRAGMA foreign_keys = OFF; PRAGMA legacy_alter_table = ON;`); err != nil {
		t.Fatal(err)
	}
	for _, spec := range []struct {
		tbl, oldExpr, newExpr string
	}{
		{"tasks", "CHECK (length(trim(preferred_adapter)) > 0)", "CHECK (preferred_adapter IN ('agy', 'claude', 'codex', 'ssh_deploy', 'manual'))"},
		{"agent_sessions", "CHECK (length(trim(adapter)) > 0)", "CHECK (adapter IN ('agy', 'claude', 'codex'))"},
		{"attempts", "CHECK (length(trim(adapter)) > 0)", "CHECK (adapter IN ('agy', 'claude', 'codex', 'ssh_deploy', 'manual'))"},
	} {
		var ddl string
		if err := rawDB.QueryRowContext(ctx, `SELECT sql FROM sqlite_master WHERE type='table' AND name=?`, spec.tbl).Scan(&ddl); err != nil {
			t.Fatal(err)
		}
		legacyDDL := strings.Replace(ddl, spec.oldExpr, spec.newExpr, 1)
		legacyDDL = strings.Replace(legacyDDL, "CREATE TABLE "+spec.tbl, "CREATE TABLE "+spec.tbl+"_legacy_tmp", 1)
		if _, err := rawDB.ExecContext(ctx, legacyDDL+"; INSERT INTO "+spec.tbl+"_legacy_tmp SELECT * FROM "+spec.tbl+"; DROP TABLE "+spec.tbl+"; ALTER TABLE "+spec.tbl+"_legacy_tmp RENAME TO "+spec.tbl+";"); err != nil {
			t.Fatalf("downgrade %s: %v", spec.tbl, err)
		}
	}
	if _, err := rawDB.ExecContext(ctx, `
		CREATE TABLE machine_agent_settings_legacy_tmp (
			machine_id       TEXT NOT NULL,
			adapter          TEXT NOT NULL CHECK (adapter IN ('agy', 'claude', 'codex')),
			enabled          INTEGER,
			bin              TEXT,
			args_json        TEXT,
			default_model    TEXT,
			max_live_workers INTEGER,
			updated_at       INTEGER NOT NULL,
			PRIMARY KEY (machine_id, adapter)
		);
		INSERT INTO machine_agent_settings_legacy_tmp (machine_id, adapter, enabled, bin, args_json, default_model, max_live_workers, updated_at)
		SELECT machine_id, adapter, enabled, bin, args_json, default_model, max_live_workers, updated_at FROM machine_agent_settings;
		DROP TABLE machine_agent_settings;
		ALTER TABLE machine_agent_settings_legacy_tmp RENAME TO machine_agent_settings;
		-- Simulate a historical audit row referencing an earlier hard-deleted machine_id
		-- (created before tombstoned RemoveMachine): v8 must preserve it without bricking startup
		-- while still enforcing zero newly introduced FK violations across all 14 child tables.
		INSERT INTO attempts (attempt_id, task_id, project_id, attempt_no, machine_id, adapter, trigger_kind, state, lease_token, lease_expires_at, started_at)
		VALUES ('att_retired_node', 'tsk_parent', 'demo-app', 2, 'retired-aux-node', 'codex', 'followup', 'succeeded', 'tok_2', 999999, 1000);
		DELETE FROM schema_migrations WHERE version = 8;
	`); err != nil {
		t.Fatalf("downgrade machine_agent_settings: %v", err)
	}
	if err := rawDB.Close(); err != nil {
		t.Fatal(err)
	}

	// 2. Re-open with store.Open -> triggers .pre-v8.bak backup + atomic v8 adapter unbind.
	s, err := store.Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("store.Open v8 migration failed: %v", err)
	}
	defer s.Close()

	if st, err := os.Stat(dbPath + ".pre-v8.bak"); err != nil || st.Size() == 0 {
		t.Fatalf("expected non-empty pre-v8 backup, err=%v", err)
	}

	var hasV8, fkOn int
	if err := s.WriteDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations WHERE version = 8`).Scan(&hasV8); err != nil || hasV8 != 1 {
		t.Fatalf("expected v8 recorded in schema_migrations, got %d (%v)", hasV8, err)
	}
	if err := s.WriteDB().QueryRowContext(ctx, `PRAGMA foreign_keys`).Scan(&fkOn); err != nil || fkOn != 1 {
		t.Fatalf("expected PRAGMA foreign_keys=1 after v8 migration, got %d (%v)", fkOn, err)
	}

	for _, tbl := range []string{
		"tasks", "agent_sessions", "attempts", "task_pending_inputs", "deliveries",
		"ryugi_bindings", "annotations", "approvals", "inbox_items", "task_sources",
		"board_messages", "board_members", "child_parent_notifications",
		"task_continuity_state", "task_context_inputs", "machine_agent_settings",
	} {
		var cnt int
		if err := s.ReadDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM `+tbl).Scan(&cnt); err != nil || cnt == 0 {
			t.Fatalf("expected rows preserved in %s after v8 migration, got cnt=%d err=%v", tbl, cnt, err)
		}
	}

	for _, adp := range []protocol.Adapter{protocol.AdapterOpenCode, protocol.AdapterPi} {
		res, err := s.CreateTask(ctx, store.CreateTaskParams{
			ProjectID:     "demo-app",
			Title:         "Task " + string(adp),
			Goal:          "run " + string(adp),
			MachineID:     "hub-node",
			Adapter:       adp,
			CreateAttempt: true,
			LeaseTTLMs:    60000,
		})
		if err != nil {
			t.Fatalf("CreateTask(%s) after v8 migration failed: %v", adp, err)
		}
		if _, err := s.WriteDB().ExecContext(ctx, `
			INSERT INTO agent_sessions (wb_session_id, task_id, project_id, machine_id, adapter, cwd, desired_config_json, runtime_state, last_activity_at, created_at)
			VALUES (?, ?, 'demo-app', 'hub-node', ?, '/tmp', '{}', 'live', ?, ?)
		`, "wbs_"+string(adp), res.Task.TaskID, string(adp), now, now); err != nil {
			t.Fatalf("insert agent_sessions(%s) failed: %v", adp, err)
		}
		enabled := true
		if _, err := s.UpsertMachineAgentSetting(ctx, "hub-node", adp, protocol.UpdateMachineAgentRequest{
			Enabled: &enabled,
		}); err != nil {
			t.Fatalf("UpsertMachineAgentSetting(%s) failed: %v", adp, err)
		}
	}
	if _, err := s.WriteDB().ExecContext(ctx, `
		INSERT INTO machine_agent_settings (machine_id, adapter, updated_at) VALUES ('hub-node', '   ', 1)
	`); err == nil {
		t.Fatal("expected whitespace-only adapter to fail CHECK(length(trim(adapter)) > 0)")
	}
}

func TestMachineAgentSettingsEnvMergeAndProbeSanitization(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s := openTestStore(t)

	mainBin := "/opt/custom/bin/pi"
	if _, err := s.UpsertMachineAgentSetting(ctx, "hub-node", protocol.AdapterPi, protocol.UpdateMachineAgentRequest{
		MainCLIBin: &mainBin,
		SetEnv: map[string]string{
			"OLLAMA_HOST": "http://127.0.0.1:11434",
			"API_KEY":     "secret-1",
		},
	}); err != nil {
		t.Fatalf("initial upsert failed: %v", err)
	}

	empty := ""
	if _, err := s.UpsertMachineAgentSetting(ctx, "hub-node", protocol.AdapterPi, protocol.UpdateMachineAgentRequest{
		MainCLIBin: &empty,
		UnsetEnv:   []string{"API_KEY"},
		SetEnv:     map[string]string{"EXTRA_VAR": "ok"},
	}); err != nil {
		t.Fatalf("incremental merge failed: %v", err)
	}
	settings, _, err := s.GetMachineAgentSettings(ctx, "hub-node")
	if err != nil {
		t.Fatal(err)
	}
	piCfg := settings[string(protocol.AdapterPi)]
	if piCfg.MainCLIBin != "" {
		t.Fatalf("expected cleared MainCLIBin, got %q", piCfg.MainCLIBin)
	}
	if piCfg.Env["OLLAMA_HOST"] != "http://127.0.0.1:11434" || piCfg.Env["EXTRA_VAR"] != "ok" || piCfg.Env["API_KEY"] != "" {
		t.Fatalf("unexpected merged env: %+v", piCfg.Env)
	}

	for _, bad := range []protocol.UpdateMachineAgentRequest{
		{SetEnv: map[string]string{"PATH": "/tmp"}},
		{SetEnv: map[string]string{"ORBIT_RUNNER_SOCK": "/tmp/s"}},
		{SetEnv: map[string]string{"LD_PRELOAD": "/tmp/a.so"}},
		{SetEnv: map[string]string{"GOOD": "bad\x00val"}},
		{UnsetEnv: []string{"DYLD_LIBRARY_PATH"}},
	} {
		if _, err := s.UpsertMachineAgentSetting(ctx, "hub-node", protocol.AdapterPi, bad); !errors.Is(err, store.ErrInvalidInput) {
			t.Fatalf("expected ErrInvalidInput for %+v, got %v", bad, err)
		}
	}

	if _, err := s.SaveMachineAgentProbes(ctx, "hub-node", []protocol.AgentProbe{
		{Adapter: protocol.AdapterPi, State: protocol.AgentStateReady, Enabled: true, EnvKeys: []string{"Z_KEY", "PATH", "A_KEY", "A_KEY", "ORBIT_X"}},
	}, nil); err != nil {
		t.Fatal(err)
	}
	probes, err := s.GetMachineAgentProbes(ctx, "hub-node")
	if err != nil || len(probes) != 1 || !slices.Equal(probes[0].EnvKeys, []string{"A_KEY", "Z_KEY"}) {
		t.Fatalf("expected sanitized sorted EnvKeys [A_KEY Z_KEY], got %+v err=%v", probes, err)
	}
}

func TestGlobalAgentDefaultsCopyEnvAndReservedMachineIDs(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s := openTestStore(t)

	// Add a second full machine and a restricted worker machine for copy-source testing.
	now := time.Now().UnixMilli()
	for _, stmt := range []string{
		`INSERT INTO machines (machine_id, transport_mode, status, role, capabilities_json, resources_json, updated_at) VALUES ('aux-node', 'remote_ws', 'online', 'full', '["primary-dev"]', '{}', ?)`,
		`INSERT INTO machines (machine_id, transport_mode, status, role, capabilities_json, resources_json, updated_at) VALUES ('worker-box', 'remote_ws', 'online', 'worker', '["primary-dev"]', '{}', ?)`,
	} {
		if _, err := s.WriteDB().ExecContext(ctx, stmt, now); err != nil {
			t.Fatalf("seed machine: %v", err)
		}
	}

	// 1. Save _global defaults with defaultModel, defaultEffort, systemPrompt, maxLiveWorkers, secret + readable env.
	model := "claude-opus-4-6"
	effort := "high"
	prompt := "Always write English comments."
	maxW := 4
	if _, err := s.UpsertMachineAgentSetting(ctx, protocol.GlobalAgentSettingsScope, protocol.AdapterClaude, protocol.UpdateMachineAgentRequest{
		DefaultModel:   &model,
		DefaultEffort:  &effort,
		SystemPrompt:   &prompt,
		MaxLiveWorkers: &maxW,
		SetEnv: map[string]string{
			"ANTHROPIC_BASE_URL": "https://proxy.example.com/v1",
			"ANTHROPIC_API_KEY":  "sk-ant-global-secret-111",
		},
	}); err != nil {
		t.Fatalf("upsert _global defaults: %v", err)
	}

	// Reject machine-local fields on _global.
	enabled := false
	bin := "/usr/local/bin/claude"
	for _, bad := range []protocol.UpdateMachineAgentRequest{
		{Enabled: &enabled},
		{Bin: &bin},
		{MainCLIBin: &bin},
		{Args: []string{"--foo"}},
	} {
		if _, err := s.UpsertMachineAgentSetting(ctx, protocol.GlobalAgentSettingsScope, protocol.AdapterClaude, bad); !errors.Is(err, store.ErrInvalidInput) {
			t.Fatalf("expected ErrInvalidInput on _global for %+v, got %v", bad, err)
		}
	}

	// Global view exposes EnvKeys and ReadableEnv only, never plaintext secrets.
	viewMap, _, err := s.GetGlobalAgentDefaultsView(ctx)
	if err != nil {
		t.Fatalf("GetGlobalAgentDefaultsView: %v", err)
	}
	cv := viewMap[string(protocol.AdapterClaude)]
	if cv.DefaultModel != model || cv.DefaultEffort != effort || cv.SystemPrompt != prompt || cv.MaxLiveWorkers != 4 {
		t.Fatalf("unexpected global default view: %+v", cv)
	}
	if !slices.Equal(cv.EnvKeys, []string{"ANTHROPIC_API_KEY", "ANTHROPIC_BASE_URL"}) ||
		cv.ReadableEnv["ANTHROPIC_BASE_URL"] != "https://proxy.example.com/v1" ||
		cv.ReadableEnv["ANTHROPIC_API_KEY"] != "" {
		t.Fatalf("unexpected global env projection: %+v", cv)
	}

	// 2. Atomic server-side copyEnvFrom: copy from full machine (which inherits _global + has local key)
	// with merge order existing -> copy -> unset -> set.
	if _, err := s.UpsertMachineAgentSetting(ctx, "aux-node", protocol.AdapterClaude, protocol.UpdateMachineAgentRequest{
		SetEnv: map[string]string{
			"LOCAL_SECRET": "aux-local-secret-222",
		},
	}); err != nil {
		t.Fatalf("seed aux-node env: %v", err)
	}
	if _, err := s.UpsertMachineAgentSetting(ctx, "hub-node", protocol.AdapterClaude, protocol.UpdateMachineAgentRequest{
		SetEnv: map[string]string{"KEEP_ME": "1", "DROP_ME": "old"},
	}); err != nil {
		t.Fatalf("seed hub-node env: %v", err)
	}
	if _, err := s.UpsertMachineAgentSetting(ctx, "hub-node", protocol.AdapterClaude, protocol.UpdateMachineAgentRequest{
		CopyEnvFrom: "aux-node",
		CopyEnvKeys: []string{"ANTHROPIC_API_KEY", "LOCAL_SECRET"},
		UnsetEnv:    []string{"DROP_ME"},
		SetEnv:      map[string]string{"LOCAL_SECRET": "overridden-by-set"},
	}); err != nil {
		t.Fatalf("copyEnvFrom aux-node: %v", err)
	}
	hubSettings, _, err := s.GetMachineAgentSettings(ctx, "hub-node")
	if err != nil {
		t.Fatal(err)
	}
	hubEnv := hubSettings[string(protocol.AdapterClaude)].Env
	if hubEnv["KEEP_ME"] != "1" || hubEnv["DROP_ME"] != "" ||
		hubEnv["ANTHROPIC_API_KEY"] != "sk-ant-global-secret-111" ||
		hubEnv["LOCAL_SECRET"] != "overridden-by-set" {
		t.Fatalf("unexpected hub-node copied env: %+v", hubEnv)
	}

	// Copying from a restricted worker must NOT leak _global secrets that worker does not inherit.
	if _, err := s.UpsertMachineAgentSetting(ctx, "aux-node", protocol.AdapterClaude, protocol.UpdateMachineAgentRequest{
		CopyEnvFrom: "worker-box",
		CopyEnvKeys: []string{"ANTHROPIC_API_KEY", "ANTHROPIC_BASE_URL"},
	}); err != nil {
		t.Fatalf("copyEnvFrom worker-box: %v", err)
	}
	auxSettings, _, _ := s.GetMachineAgentSettings(ctx, "aux-node")
	if auxSettings[string(protocol.AdapterClaude)].Env["ANTHROPIC_API_KEY"] != "" ||
		auxSettings[string(protocol.AdapterClaude)].Env["ANTHROPIC_BASE_URL"] != "https://proxy.example.com/v1" {
		t.Fatalf("worker source must expose only readable inherited env, got %+v", auxSettings[string(protocol.AdapterClaude)].Env)
	}

	// 3. Clearing defaultEffort & systemPrompt with empty string resets to NULL,
	//    and SaveMachineAgentProbes strips stale SystemPrompt so it never echoes back.
	empty := ""
	revLocal, err := s.UpsertMachineAgentSetting(ctx, "hub-node", protocol.AdapterClaude, protocol.UpdateMachineAgentRequest{
		DefaultEffort: &effort,
	})
	if err != nil {
		t.Fatalf("local upsert: %v", err)
	}
	revGlobal, err := s.UpsertMachineAgentSetting(ctx, protocol.GlobalAgentSettingsScope, protocol.AdapterClaude, protocol.UpdateMachineAgentRequest{
		DefaultEffort: &empty,
		SystemPrompt:  &empty,
	})
	if err != nil {
		t.Fatalf("clear defaultEffort/systemPrompt: %v", err)
	}
	revRole, err := s.BumpMachineAgentRoleRev(ctx, "hub-node")
	if err != nil {
		t.Fatalf("BumpMachineAgentRoleRev: %v", err)
	}
	if !(revLocal < revGlobal && revGlobal < revRole) {
		t.Fatalf("expected strictly monotonic revisions across local/global/role: local=%d global=%d role=%d", revLocal, revGlobal, revRole)
	}
	effRev, err := s.GetEffectiveAgentConfigRev(ctx, "hub-node")
	if err != nil || effRev != revRole {
		t.Fatalf("expected GetEffectiveAgentConfigRev=%d, got %d err=%v", revRole, effRev, err)
	}
	cleared, _, _ := s.GetMachineAgentSettings(ctx, protocol.GlobalAgentSettingsScope)
	if cleared[string(protocol.AdapterClaude)].DefaultEffort != "" || cleared[string(protocol.AdapterClaude)].SystemPrompt != "" {
		t.Fatalf("expected cleared defaultEffort/systemPrompt, got %+v", cleared[string(protocol.AdapterClaude)])
	}
	if _, err := s.SaveMachineAgentProbes(ctx, "hub-node", []protocol.AgentProbe{
		{Adapter: protocol.AdapterClaude, State: protocol.AgentStateReady, Enabled: true, SystemPrompt: "stale-runner-prompt"},
	}, nil); err != nil {
		t.Fatalf("SaveMachineAgentProbes: %v", err)
	}
	savedProbes, _ := s.GetMachineAgentProbes(ctx, "hub-node")
	if len(savedProbes) != 1 || savedProbes[0].SystemPrompt != "" {
		t.Fatalf("expected SaveMachineAgentProbes to strip SystemPrompt, got %+v", savedProbes)
	}

	// 4. Reject reserved '_' machine IDs in CreatePairingCode and ClaimPairingCode.
	if _, err := s.CreatePairingCode(ctx, store.CreatePairingCodeParams{
		CodeHash:      store.HashSecret("ABCD1234"),
		Scope:         protocol.PairingScopeRunner,
		BindMachineID: "_global",
		CreatedBy:     "human",
	}); !errors.Is(err, store.ErrInvalidInput) {
		t.Fatalf("expected CreatePairingCode to reject _global, got %v", err)
	}
	codeHash := store.HashSecret("EFGH5678")
	if _, err := s.CreatePairingCode(ctx, store.CreatePairingCodeParams{
		CodeHash:  codeHash,
		Scope:     protocol.PairingScopeRunner,
		CreatedBy: "human",
	}); err != nil {
		t.Fatalf("CreatePairingCode: %v", err)
	}
	if _, err := s.ClaimPairingCode(ctx, store.ClaimPairingCodeParams{
		CodeHash:   codeHash,
		WantRunner: true,
		Machine:    &protocol.ClaimMachineInfo{ProposedID: "_global"},
	}); !errors.Is(err, store.ErrInvalidInput) {
		t.Fatalf("expected ClaimPairingCode to reject _global, got %v", err)
	}
	if err := s.SyncRegistry(ctx, t.TempDir(), protocol.ProjectsConfig{}, protocol.MachinesConfig{
		Machines: map[string]protocol.MachineConfig{
			"_global": {Transport: protocol.TransportLocalWS},
		},
	}); !errors.Is(err, store.ErrInvalidInput) {
		t.Fatalf("expected SyncRegistry to reject _global in machines.yaml, got %v", err)
	}
	snap, err := s.GetMachineAgentSettingsSnapshot(ctx, "hub-node")
	if err != nil || snap.Role != protocol.MachineRoleFull || snap.LocalRev != revRole {
		t.Fatalf("unexpected GetMachineAgentSettingsSnapshot: %+v err=%v", snap, err)
	}
}
