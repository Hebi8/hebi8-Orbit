package hub_test

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

// TestLegacyCollaborationTablesGainDeliveryAndRevisionTracking verifies upgrading a legacy f3413c0 SQLite DB
// whose wakeup_edges / wake_gates lack bus_delivered and whose task_review_gates lacks
// pending_step / revise_input_id / 'cancelled' succeeds with 0 errors on store.Open.
func TestLegacyCollaborationTablesGainDeliveryAndRevisionTracking(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tmp := shortTestDir(t, "h8ow3mig*")
	dbPath := filepath.Join(tmp, "orbit.sqlite")

	st1, err := store.Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("initial store.Open: %v", err)
	}

	now := time.Now().UnixMilli()
	// Downgrade collaboration tables to exact f3413c0 DDL (missing bus_delivered, pending_step, revise_*, 'cancelled')
	// and legacy child_parent_notifications with REFERENCES attempts(attempt_id).
	if _, err := st1.WriteDB().ExecContext(ctx, `
		DROP TABLE IF EXISTS wakeup_edges;
		DROP TABLE IF EXISTS wake_gates;
		DROP TABLE IF EXISTS task_review_gates;
		DROP TABLE IF EXISTS human_participated_tasks;

		CREATE TABLE wakeup_edges (
			edge_id          TEXT PRIMARY KEY,
			from_task_id     TEXT NOT NULL,
			to_task_id       TEXT NOT NULL,
			kind             TEXT NOT NULL CHECK (kind IN ('delegation', 'pipeline', 'root_return', 'custom')),
			policy           TEXT NOT NULL CHECK (policy IN ('on_succeeded_once', 'on_terminal_once', 'bidirectional')),
			forward_delivery INTEGER NOT NULL DEFAULT 0,
			state            TEXT NOT NULL DEFAULT 'active' CHECK (state IN ('active', 'fired', 'cancelled')),
			created_at       INTEGER NOT NULL,
			fired_at         INTEGER
		);

		CREATE TABLE wake_gates (
			gate_id                  TEXT PRIMARY KEY,
			target_mailbox           TEXT NOT NULL,
			title                    TEXT NOT NULL,
			required_facts_json      TEXT NOT NULL,
			satisfied_facts_json     TEXT NOT NULL DEFAULT '{}',
			not_during_presence_json TEXT NOT NULL DEFAULT '[]',
			wake_prompt              TEXT NOT NULL,
			meta_json                TEXT NOT NULL DEFAULT '{}',
			state                    TEXT NOT NULL DEFAULT 'armed' CHECK (state IN ('armed', 'triggered', 'cancelled')),
			created_at               INTEGER NOT NULL,
			updated_at               INTEGER NOT NULL,
			triggered_at             INTEGER
		);

		CREATE TABLE task_review_gates (
			worker_task_id       TEXT PRIMARY KEY,
			parent_task_id       TEXT NOT NULL,
			reviewer_task_id     TEXT NOT NULL DEFAULT '',
			adapter              TEXT NOT NULL,
			desired_config_json  TEXT NOT NULL,
			rubric               TEXT NOT NULL DEFAULT '',
			max_rounds           INTEGER NOT NULL DEFAULT 2,
			current_round        INTEGER NOT NULL DEFAULT 0,
			state                TEXT NOT NULL CHECK (state IN ('active', 'in_review', 'revising', 'approved', 'escalated')),
			last_verdict_summary TEXT NOT NULL DEFAULT '',
			updated_at           INTEGER NOT NULL
		);
	`); err != nil {
		t.Fatalf("simulate f3413c0 tables: %v", err)
	}
	if _, err := st1.WriteDB().ExecContext(ctx, `
		INSERT INTO wakeup_edges (edge_id, from_task_id, to_task_id, kind, policy, forward_delivery, state, created_at)
		VALUES ('edg_legacy_1', 'tsk_a', 'tsk_b', 'delegation', 'on_terminal_once', 0, 'fired', ?)
	`, now); err != nil {
		t.Fatalf("seed legacy wakeup_edge: %v", err)
	}
	if _, err := st1.WriteDB().ExecContext(ctx, `
		INSERT INTO wake_gates (gate_id, target_mailbox, title, required_facts_json, wake_prompt, state, created_at, updated_at)
		VALUES ('wg_legacy_1', 'task:tsk_a', 'Legacy Gate', '["ci=ok"]', 'wake', 'triggered', ?, ?)
	`, now, now); err != nil {
		t.Fatalf("seed legacy wake_gate: %v", err)
	}
	if _, err := st1.WriteDB().ExecContext(ctx, `
		INSERT INTO task_review_gates (worker_task_id, parent_task_id, adapter, desired_config_json, state, updated_at)
		VALUES ('tsk_w_leg', 'tsk_p_leg', 'agy', '{}', 'active', ?)
	`, now); err != nil {
		t.Fatalf("seed legacy review_gate: %v", err)
	}
	if err := st1.Close(); err != nil {
		t.Fatalf("close st1: %v", err)
	}

	// Re-open MUST succeed without "no such column: bus_delivered" and preserve all legacy rows.
	st2, err := store.Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("re-open upgraded legacy DB failed: %v", err)
	}
	defer st2.Close()

	edges, err := st2.ListUndeliveredFiredDelegationEdges(ctx)
	if err != nil || len(edges) != 1 || edges[0].EdgeID != "edg_legacy_1" {
		t.Fatalf("expected legacy fired delegation edge preserved with bus_delivered=0, got %+v err=%v", edges, err)
	}
	gates, err := st2.ListUndeliveredTriggeredWakeGates(ctx)
	if err != nil || len(gates) != 1 || gates[0].GateID != "wg_legacy_1" {
		t.Fatalf("expected legacy triggered wake_gate preserved with bus_delivered=0, got %+v err=%v", gates, err)
	}
	rg, found, err := st2.GetReviewGateByWorker(ctx, "tsk_w_leg")
	if err != nil || !found || rg.State != "active" || rg.ReviseInputID != "" || rg.ReviseAttemptID != "" {
		t.Fatalf("expected upgraded review gate preserved, got %+v found=%v err=%v", rg, found, err)
	}
	if _, err := st2.WriteDB().ExecContext(ctx, `UPDATE task_review_gates SET state = 'arbitrating' WHERE worker_task_id = 'tsk_w_leg'`); err != nil {
		t.Fatalf("expected upgraded task_review_gates CHECK constraint to allow 'arbitrating': %v", err)
	}
	if _, err := st2.WriteDB().ExecContext(ctx, `UPDATE task_review_gates SET state = 'cancelled' WHERE worker_task_id = 'tsk_w_leg'`); err != nil {
		t.Fatalf("expected upgraded task_review_gates CHECK constraint to allow 'cancelled': %v", err)
	}
	var pinnedCount int
	if err := st2.ReadDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM board_messages WHERE task_id = 'tsk_p_leg' AND pinned = 1`).Scan(&pinnedCount); err != nil {
		t.Fatalf("expected upgraded board_messages.pinned column queryable: %v", err)
	}
	var hptCount int
	if err := st2.ReadDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM human_participated_tasks`).Scan(&hptCount); err != nil {
		t.Fatalf("expected human_participated_tasks table created on upgrade: %v", err)
	}
}
