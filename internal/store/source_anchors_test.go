package store_test

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

func TestTaskSourceAnchorMigration(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "sources.sqlite")
	open := func() *store.Store {
		t.Helper()
		db, err := store.Open(ctx, path)
		if err != nil {
			t.Fatal(err)
		}
		return db
	}
	db := open()
	created, err := db.CreateTask(ctx, store.CreateTaskParams{ProjectID: protocol.ScratchProjectID, Goal: "Test anchors"})
	if err != nil {
		t.Fatal(err)
	}
	taskID := created.Task.TaskID
	legacy := protocol.TaskSource{
		SourceID: "src-old", TaskID: taskID, ProjectID: protocol.ScratchProjectID, Kind: protocol.TaskSourceNmem,
		Label: " Original label ", URIOrRef: "nmem://mem/1 ", CreatedAt: 123456789,
	}
	if _, err := db.WriteDB().ExecContext(ctx, `
		DROP TABLE task_sources;
		CREATE TABLE task_sources (
			source_id TEXT PRIMARY KEY, task_id TEXT NOT NULL, project_id TEXT NOT NULL,
			kind TEXT NOT NULL CHECK (kind IN ('file','link','nmem')),
			label TEXT NOT NULL, uri_or_ref TEXT NOT NULL, created_at INTEGER NOT NULL,
			FOREIGN KEY (task_id, project_id) REFERENCES tasks(task_id, project_id)
		);
		CREATE INDEX idx_task_sources_task ON task_sources(task_id, created_at ASC);
	`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.WriteDB().ExecContext(ctx, `INSERT INTO task_sources VALUES (?,?,?,?,?,?,?)`,
		legacy.SourceID, taskID, legacy.ProjectID, legacy.Kind, legacy.Label, legacy.URIOrRef, legacy.CreatedAt); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	db = open()
	for _, in := range []protocol.CreateTaskSourceInput{
		{Kind: protocol.TaskSourceH8S, URIOrRef: "note://example"},
		{Kind: protocol.TaskSourceH8C, URIOrRef: "h8c://mac-node/agent:session:1#id42"},
	} {
		if _, _, err := db.AddTaskSource(ctx, taskID, in, "human"); err != nil {
			t.Fatal(err)
		}
	}
	oldInput := protocol.CreateTaskSourceInput{Kind: legacy.Kind, URIOrRef: legacy.URIOrRef}
	if _, _, err := db.AddTaskSource(ctx, taskID, oldInput, "human"); !errors.Is(err, store.ErrInvalidInput) {
		t.Fatalf("new legacy source accepted: %v", err)
	}
	if _, err := db.DeleteTaskSource(ctx, taskID, legacy.SourceID, "human"); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("legacy deletion returned %v", err)
	}
	if _, err := db.WriteDB().ExecContext(ctx, `INSERT INTO task_sources VALUES ('bad', ?, 'other', 'link', 'test', 'test', 0)`, taskID); err == nil {
		t.Fatal("expected composite foreign key enforcement")
	}
	if _, err := db.WriteDB().ExecContext(ctx, `CREATE INDEX keep_on_reopen ON task_sources(label)`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	db = open()
	defer db.Close()
	var indexes int
	if err := db.ReadDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM pragma_index_list('task_sources')
		WHERE name IN ('idx_task_sources_task','keep_on_reopen')`).Scan(&indexes); err != nil || indexes != 2 {
		t.Fatalf("source index missing or migration repeated: %d %v", indexes, err)
	}
	rows, err := db.ListTaskSources(ctx, taskID)
	if err != nil || len(rows) != 3 || rows[0] != legacy {
		t.Fatalf("changed historical rows: %+v %v", rows, err)
	}
}
