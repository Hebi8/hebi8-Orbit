package store_test

import (
	"path/filepath"
	"testing"

	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

func TestParticipationBackfillIncludesHumanAnnotatedChild(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	migPath := filepath.Join(t.TempDir(), "legacy_v2_child_ann.db")
	st1, err := store.Open(ctx, migPath)
	if err != nil {
		t.Fatalf("open mig db: %v", err)
	}
	if _, err := st1.WriteDB().ExecContext(ctx, `
		INSERT INTO projects (project_id, display_name, repo_identity, default_branch, mirror_bare_path, config_json, archived, updated_at)
		VALUES ('demo-app', 'demo-app', 'folder:demo-app', 'main', '', '{}', 0, 1700000000000);
		INSERT INTO machines (machine_id, transport_mode, status, capabilities_json, resources_json, updated_at)
		VALUES ('hub-node', 'local_ws', 'online', '["primary-dev"]', '{}', 1700000000000);
		INSERT INTO tasks (task_id, project_id, parent_task_id, title, goal, required_capability, preferred_adapter, state, created_by, created_at, updated_at)
		VALUES ('tsk_leg_p', 'demo-app', NULL, 'Leg Parent', 'goal', 'primary-dev', 'agy', 'running', 'human', 1700000000000, 1700000000000);
		INSERT INTO tasks (task_id, project_id, parent_task_id, title, goal, required_capability, preferred_adapter, state, created_by, created_at, updated_at)
		VALUES ('tsk_leg_c', 'demo-app', 'tsk_leg_p', 'Leg Annotated Child', 'goal', 'primary-dev', 'agy', 'in_review', 'cli', 1700000000000, 1700000000000);
		INSERT INTO events (event_id, stream_id, project_id, task_id, actor_kind, actor_id, kind, visibility, payload_json, created_at)
		VALUES ('evt_leg_ann', 'task:tsk_leg_c', 'demo-app', 'tsk_leg_c', 'human', 'human', 'annotation.created', 'timeline', '{}', 1700000000001);
		INSERT INTO events (event_id, stream_id, project_id, task_id, actor_kind, actor_id, kind, visibility, payload_json, created_at)
		VALUES ('evt_leg_fin', 'task:tsk_leg_c', 'demo-app', 'tsk_leg_c', 'runner', 'hub-node', 'attempt.finished', 'timeline', '{"state":"succeeded"}', 1700000000002);
		DELETE FROM human_participated_tasks;
		DELETE FROM hub_settings WHERE key = 'wave3_human_participated_backfill_v2';
	`); err != nil {
		t.Fatalf("seed legacy child annotation: %v", err)
	}
	_ = st1.Close()

	st2, err := store.Open(ctx, migPath)
	if err != nil {
		t.Fatalf("reopen mig db for v2 backfill: %v", err)
	}
	defer st2.Close()
	ibMig, err := st2.ListHebi8Inbox(ctx, true)
	if err != nil {
		t.Fatalf("ListHebi8Inbox after v2 backfill: %v", err)
	}
	foundChild := false
	for _, it := range ibMig.Items {
		if it.TaskID == "tsk_leg_c" && it.IsChild {
			foundChild = true
		}
	}
	if !foundChild {
		t.Fatalf("expected legacy human-annotated child tsk_leg_c enrolled by v2 backfill, got items: %+v", ibMig.Items)
	}
}
