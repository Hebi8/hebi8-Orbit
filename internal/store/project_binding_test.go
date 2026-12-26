package store_test

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "github.com/ncruces/go-sqlite3/driver"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

func setupRealMirror(t *testing.T, s *store.Store, projectID string) (mirrorPath, workRepo, baseSHA string) {
	t.Helper()
	tmp := t.TempDir()
	mirrorPath = filepath.Join(tmp, projectID+".git")
	workRepo = filepath.Join(tmp, "work")
	if err := os.MkdirAll(workRepo, 0o755); err != nil {
		t.Fatal(err)
	}
	gitEnv := append(os.Environ(),
		"GIT_AUTHOR_NAME=Tester", "GIT_AUTHOR_EMAIL=tester@example.com",
		"GIT_COMMITTER_NAME=Tester", "GIT_COMMITTER_EMAIL=tester@example.com",
	)
	runG := func(dir string, args ...string) string {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = gitEnv
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, string(out))
		}
		return strings.TrimSpace(string(out))
	}
	runG(tmp, "init", "--bare", mirrorPath)
	runG(workRepo, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(workRepo, "main.go"), []byte("package main\n\nfunc main() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runG(workRepo, "add", ".")
	runG(workRepo, "commit", "-m", "base")
	baseSHA = runG(workRepo, "rev-parse", "HEAD")
	runG(workRepo, "push", mirrorPath, "HEAD:refs/heads/main")
	if err := s.WithWriteTx(context.Background(), func(tx *sql.Tx) error {
		_, err := tx.Exec(`UPDATE projects SET mirror_bare_path = ? WHERE project_id = ?`, mirrorPath, projectID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return mirrorPath, workRepo, baseSHA
}

func pushMirrorCommit(t *testing.T, mirrorPath, workRepo, deliveryID, fileContent string) string {
	t.Helper()
	gitEnv := append(os.Environ(),
		"GIT_AUTHOR_NAME=Tester", "GIT_AUTHOR_EMAIL=tester@example.com",
		"GIT_COMMITTER_NAME=Tester", "GIT_COMMITTER_EMAIL=tester@example.com",
	)
	runG := func(args ...string) string {
		cmd := exec.Command("git", args...)
		cmd.Dir = workRepo
		cmd.Env = gitEnv
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, string(out))
		}
		return strings.TrimSpace(string(out))
	}
	if err := os.WriteFile(filepath.Join(workRepo, "main.go"), []byte(fileContent), 0o644); err != nil {
		t.Fatal(err)
	}
	runG("add", ".")
	runG("commit", "-m", "delivery "+deliveryID)
	headSHA := runG("rev-parse", "HEAD")
	runG("push", mirrorPath, "HEAD:refs/orbit/deliveries/"+deliveryID)
	return headSHA
}

func TestSchemaMigrationPreservesLegacyTasks(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "legacy-phase0.sqlite")

	// 1. Create a pure Phase 0 v1 database with existing rows (no v2 tables or columns)
	rawDB, err := sql.Open("sqlite3", "file:"+filepath.ToSlash(dbPath)+"?_txlock=immediate&_pragma=foreign_keys(ON)")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rawDB.ExecContext(ctx, store.BuildSchemaDDL()); err != nil {
		rawDB.Close()
		t.Fatalf("seed v1 ddl: %v", err)
	}
	now := time.Now().UnixMilli()
	seedStmts := []struct {
		q    string
		args []any
	}{
		{`INSERT INTO schema_migrations (version, applied_at) VALUES (1, ?)`, []any{now}},
		{`INSERT INTO pa_state (pa_id, last_read_event_seq, focus_pointers_json, updated_at) VALUES ('default', 7, '[]', ?)`, []any{now}},
		{`INSERT INTO projects (project_id, display_name, repo_identity, default_branch, mirror_bare_path, config_json, archived, updated_at) VALUES ('legacy-proj', 'Legacy Project', 'github.com/example/legacy', 'main', '/tmp/legacy.git', '{}', 0, ?)`, []any{now}},
		{`INSERT INTO tasks (task_id, project_id, title, goal, required_capability, state, created_by, created_at, updated_at) VALUES ('tsk_legacy', 'legacy-proj', 'Legacy Task', 'Keep running', 'primary-dev', 'in_review', 'human', ?, ?)`, []any{now, now}},
		{`INSERT INTO task_pending_inputs (input_id, task_id, project_id, kind, payload_json, state, created_at) VALUES ('inp_legacy', 'tsk_legacy', 'legacy-proj', 'followup', '{"prompt":"hello"}', 'queued', ?)`, []any{now}},
	}
	for _, st := range seedStmts {
		if _, err := rawDB.ExecContext(ctx, st.q, st.args...); err != nil {
			rawDB.Close()
			t.Fatalf("seed v1 data: %v", err)
		}
	}
	_ = rawDB.Close()

	// 2. Re-open with Phase 1 store.Open -> smooth migration to v2 + _scratch seed
	s, err := store.Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("store.Open on Phase 0 db failed: %v", err)
	}
	defer s.Close()

	var maxVer int
	if err := s.ReadDB().QueryRowContext(ctx, `SELECT MAX(version) FROM schema_migrations`).Scan(&maxVer); err != nil {
		t.Fatal(err)
	}
	if maxVer != 7 {
		t.Fatalf("expected schema version 7, got %d", maxVer)
	}

	// Verify _scratch exists
	scratch, err := s.GetProject(ctx, protocol.ScratchProjectID)
	if err != nil {
		t.Fatalf("expected _scratch project after migration: %v", err)
	}
	if scratch.DisplayName != protocol.ScratchProjectDisplayName || scratch.RepoIdentity != protocol.ScratchProjectRepoIdentity {
		t.Fatalf("unexpected _scratch metadata: %+v", scratch)
	}

	// Verify existing Phase 0 pending input survived with backfilled columns AND backfilled body (S8)
	items, err := s.ListPendingInputs(ctx, "tsk_legacy")
	if err != nil || len(items) != 1 || items[0].InputID != "inp_legacy" || items[0].Body != "hello" {
		t.Fatalf("legacy pending input did not survive migration / backfill body: items=%+v err=%v", items, err)
	}

	// Verify PA state preserved last_read_event_seq=7 and added active_pa_thread_id
	paState, err := s.GetPAState(ctx, "default")
	if err != nil || paState.LastReadEventSeq != 7 {
		t.Fatalf("legacy pa_state mismatch: %+v err=%v", paState, err)
	}
}

func TestScratchTaskAndBindToRealProject(t *testing.T) {
	t.Parallel()
	s := openTestStore(t)
	ctx := context.Background()

	// Create task in _scratch with initial source, board message, and pending input
	created, err := s.CreateTask(ctx, store.CreateTaskParams{
		ProjectID: protocol.ScratchProjectID,
		Title:     "Explore ideas",
		Goal:      "Brainstorm architecture",
		Adapter:   protocol.AdapterAgy,
		Sources: []protocol.CreateTaskSourceInput{
			{Kind: protocol.TaskSourceH8S, Label: "Design note", URIOrRef: "note://design"},
		},
		CreateAttempt: false,
	})
	if err != nil {
		t.Fatalf("CreateTask in _scratch failed: %v", err)
	}
	tid := created.Task.TaskID

	// Seed a historical board_messages row directly in SQLite to verify upgrade-safe FK migration on bind.
	if _, err := s.WriteDB().ExecContext(ctx, `
		INSERT INTO board_messages (message_id, task_id, project_id, author_name, body, status, created_at)
		VALUES ('bms_hist_1', ?, ?, 'human', 'historical row', 'posted', 1)
	`, tid, protocol.ScratchProjectID); err != nil {
		t.Fatalf("seed historical board_message failed: %v", err)
	}
	if _, _, err := s.EnqueuePendingInput(ctx, tid, protocol.PendingInputFollowup, protocol.PendingSourceHuman, "next step", nil, "human"); err != nil {
		t.Fatalf("EnqueuePendingInput failed: %v", err)
	}

	// Bind _scratch task to proj-a atomically
	rebound, ev, err := s.BindScratchTaskToProject(ctx, tid, "proj-a", "human")
	if err != nil {
		t.Fatalf("BindScratchTaskToProject failed: %v", err)
	}
	if rebound.ProjectID != "proj-a" || ev == nil || ev.Kind != protocol.EventTaskProjectBound {
		t.Fatalf("unexpected rebound result: task=%+v ev=%+v", rebound, ev)
	}

	// Verify PRAGMA foreign_key_check has 0 violations across the entire DB
	rows, err := s.ReadDB().QueryContext(ctx, `PRAGMA foreign_key_check`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	if rows.Next() {
		t.Fatalf("PRAGMA foreign_key_check reported foreign key violation after BindScratchTaskToProject")
	}

	// Verify child tables now carry project_id = 'proj-a'
	srcs, err := s.ListTaskSources(ctx, tid)
	if err != nil || len(srcs) != 1 || srcs[0].ProjectID != "proj-a" {
		t.Fatalf("expected source migrated to proj-a, got %+v err=%v", srcs, err)
	}
	var migratedBoardProj string
	if err := s.ReadDB().QueryRowContext(ctx, `SELECT project_id FROM board_messages WHERE message_id = 'bms_hist_1'`).Scan(&migratedBoardProj); err != nil || migratedBoardProj != "proj-a" {
		t.Fatalf("expected historical board_messages row migrated to proj-a, got %q err=%v", migratedBoardProj, err)
	}

	// Rebinding a non-_scratch task must return ErrConflict
	if _, _, err := s.BindScratchTaskToProject(ctx, tid, "proj-b", "human"); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("expected ErrConflict rebinding real project task, got %v", err)
	}
}
