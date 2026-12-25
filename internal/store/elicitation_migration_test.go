package store_test

import (
	"context"
	"database/sql"
	"net/url"
	"path/filepath"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

func TestUpgradeLegacyApprovalsTableAndPersistElicitationDecision(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "legacy-approvals.db")

	st1, err := store.Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("initial Open: %v", err)
	}
	if err := st1.Close(); err != nil {
		t.Fatal(err)
	}

	// Downgrade approvals table to pre-elicitation DDL (without 'acp_elicitation' in CHECK or decision_payload_json).
	u := url.URL{Scheme: "file", Path: filepath.ToSlash(dbPath)}
	rawDB, err := sql.Open("sqlite3", u.String())
	if err != nil {
		t.Fatal(err)
	}
	_, err = rawDB.Exec(`
PRAGMA foreign_keys = OFF;
DROP TABLE approvals;
CREATE TABLE approvals (
  approval_id        TEXT PRIMARY KEY,
  project_id         TEXT NOT NULL,
  task_id            TEXT NOT NULL,
  attempt_id         TEXT NOT NULL,
  kind               TEXT NOT NULL CHECK (kind IN ('acp_tool_permission', 'hetz_deploy', 'external_action')),
  action_name        TEXT NOT NULL,
  target_env         TEXT NOT NULL,
  input_sha          TEXT NOT NULL,
  payload_json       TEXT NOT NULL,
  payload_sha256     TEXT NOT NULL,
  acp_rpc_id         TEXT,
  runner_instance_id TEXT,
  options_json       TEXT NOT NULL,
  requested_by       TEXT NOT NULL CHECK (requested_by IN ('agent', 'system', 'human')),
  state              TEXT NOT NULL CHECK (state IN ('pending', 'approved_pending_delivery', 'rejected_pending_delivery', 'consumed_allowed', 'consumed_rejected', 'uncertain', 'expired')),
  decision_id        TEXT UNIQUE,
  selected_option_id TEXT,
  decided_by         TEXT CHECK (decided_by IN ('human', 'policy')),
  decision_note      TEXT,
  delivery_attempted INTEGER NOT NULL DEFAULT 0,
  expires_at         INTEGER NOT NULL,
  created_at         INTEGER NOT NULL,
  decided_at         INTEGER,
  consumed_at        INTEGER
);
`)
	_ = rawDB.Close()
	if err != nil {
		t.Fatalf("prepare legacy approvals schema: %v", err)
	}

	// Reopening store must upgrade approvals table cleanly to support acp_elicitation + decision_payload_json.
	st2, err := store.Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("reopen after legacy approvals downgrade: %v", err)
	}
	defer st2.Close()

	now := time.Now().UnixMilli()
	if err := st2.WithWriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO projects (project_id, display_name, repo_identity, default_branch, mirror_bare_path, config_json, archived, updated_at) VALUES ('p1', 'P1', 'local:p1', 'main', '/tmp/p1.git', '{}', 0, ?)`, now); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO machines (machine_id, transport_mode, status, capabilities_json, resources_json, last_seen_at, updated_at) VALUES ('hub-node', 'local_ws', 'online', '["primary-dev"]', '{}', ?, ?)`, now, now); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO tasks (task_id, project_id, title, goal, required_capability, required_resources, preferred_adapter, desired_config_json, state, created_by, version, created_at, updated_at) VALUES ('tsk_1', 'p1', 'T1', 'G1', 'primary-dev', '[]', 'codex', '{}', 'running', 'human', 1, ?, ?)`, now, now); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO attempts (attempt_id, task_id, project_id, attempt_no, machine_id, adapter, trigger_kind, trigger_payload_json, state, lease_token, lease_expires_at, started_at) VALUES ('att_1', 'tsk_1', 'p1', 1, 'hub-node', 'codex', 'initial', '{}', 'waiting_approval', 'tok', ?, ?)`, now+60000, now); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `
			INSERT INTO approvals (
				approval_id, project_id, task_id, attempt_id, kind, action_name, target_env,
				input_sha, payload_json, payload_sha256, options_json, requested_by, state, expires_at, created_at
			) VALUES ('apr_elicit_1', 'p1', 'tsk_1', 'att_1', 'acp_elicitation', 'Choose framework', 'hub-node:session',
				'sha0', '{"mode":"form","fields":[{"name":"fw","type":"string"}]}', 'psha1',
				'[{"id":"accept","label":"提交回答","kind":"allow_once"},{"id":"decline","label":"跳过","kind":"reject_once"}]',
				'agent', 'pending', ?, ?)
		`, now+60000, now)
		return err
	}); err != nil {
		t.Fatalf("insert elicitation approval: %v", err)
	}

	res, err := st2.DecideApproval(ctx, store.DecideApprovalParams{
		ApprovalID:            "apr_elicit_1",
		OptionID:              "accept",
		ExpectedAttemptID:     "att_1",
		ExpectedPayloadSHA256: "psha1",
		DecidedBy:             protocol.ApprovalDecidedByHuman,
		ActorID:               "human",
		Elicitation: &protocol.ElicitationDecision{
			Action:  protocol.ElicitationActionAccept,
			Content: map[string]any{"fw": "react"},
		},
	})
	if err != nil {
		t.Fatalf("DecideApproval: %v", err)
	}
	if res.Approval.Elicitation == nil || res.Approval.Elicitation.Content["fw"] != "react" {
		t.Fatalf("expected elicitation content persisted, got %+v", res.Approval.Elicitation)
	}
	// Reloading timeline must preserve decision_payload_json across refreshes.
	tl, err := st2.GetTaskTimeline(ctx, "tsk_1", 0, false)
	if err != nil || len(tl.Approvals) != 1 || tl.Approvals[0].Elicitation == nil || tl.Approvals[0].Elicitation.Content["fw"] != "react" {
		t.Fatalf("timeline reload lost elicitation decision: err=%v approvals=%+v", err, tl.Approvals)
	}
}
