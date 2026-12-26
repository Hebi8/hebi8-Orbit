package store

import (
	"fmt"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

// Keep new attempts indexes out of the pre-v7 transaction so a failed
// attempts rebuild leaves the legacy schema intact.
const postV7AttemptsIndexes = `
CREATE INDEX IF NOT EXISTS idx_attempts_worktree
  ON attempts(task_id, machine_id, worktree_path);
CREATE INDEX IF NOT EXISTS idx_attempts_wave2_unsettled
  ON attempts(wave2_settled, finished_at) WHERE wave2_settled = 0;
`

// BuildSchemaDDL constructs the complete SQLite schema using internal/protocol
// enum sets as the single source of truth for CHECK constraints and partial unique indexes.
func BuildSchemaDDL() string {
	return fmt.Sprintf(`
CREATE TABLE IF NOT EXISTS schema_migrations (
  version    INTEGER PRIMARY KEY,
  applied_at INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS projects (
  project_id          TEXT PRIMARY KEY,
  display_name        TEXT NOT NULL,
  repo_identity       TEXT NOT NULL,
  default_branch      TEXT NOT NULL DEFAULT 'main',
  mirror_bare_path    TEXT NOT NULL,
  config_json         TEXT NOT NULL,
  archived            INTEGER NOT NULL DEFAULT 0,
  updated_at          INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS machines (
  machine_id          TEXT PRIMARY KEY,
  transport_mode      TEXT NOT NULL CHECK (transport_mode IN (%s)),
  status              TEXT NOT NULL CHECK (status IN (%s)),
  capabilities_json   TEXT NOT NULL,
  resources_json      TEXT NOT NULL DEFAULT '{}',
  runner_version      TEXT,
  last_seen_at        INTEGER,
  updated_at          INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS tasks (
  task_id             TEXT PRIMARY KEY,
  project_id          TEXT NOT NULL REFERENCES projects(project_id),
  parent_task_id      TEXT REFERENCES tasks(task_id),
  title               TEXT NOT NULL,
  title_source        TEXT NOT NULL DEFAULT 'explicit',
  title_session_id    TEXT NOT NULL DEFAULT '',
  title_observed_at   INTEGER NOT NULL DEFAULT 0,
  goal                TEXT NOT NULL,
  tags_json           TEXT NOT NULL DEFAULT '[]',
  auto_hop_count      INTEGER NOT NULL DEFAULT 0,
  trace_id            TEXT NOT NULL DEFAULT '',
  delta_floor_attempt_no INTEGER NOT NULL DEFAULT 0,
  delta_floor_event_seq  INTEGER NOT NULL DEFAULT 0,
  root_task_id        TEXT NOT NULL DEFAULT '',
  settle_policy       TEXT NOT NULL DEFAULT '',
  barrier_group       TEXT NOT NULL DEFAULT '',
  after_task_id       TEXT NOT NULL DEFAULT '',
  required_capability TEXT NOT NULL,
  required_resources  TEXT NOT NULL DEFAULT '[]',
  preferred_adapter   TEXT NOT NULL DEFAULT 'agy' CHECK (preferred_adapter IN (%s)),
  desired_config_json TEXT NOT NULL DEFAULT '{}',
  state               TEXT NOT NULL CHECK (state IN (%s)),
  waiting_reason      TEXT,
  active_attempt_id   TEXT,
  latest_delivery_id  TEXT,
  review_checkpoint_sha      TEXT NOT NULL DEFAULT '',
  review_prev_checkpoint_sha TEXT NOT NULL DEFAULT '',
  review_checkpoint_seq      INTEGER NOT NULL DEFAULT 0,
  created_by          TEXT NOT NULL CHECK (created_by IN (%s)),
  idempotency_key     TEXT UNIQUE,
  version             INTEGER NOT NULL DEFAULT 1,
  ready_version       INTEGER NOT NULL DEFAULT 1,
  seen_ready_version  INTEGER NOT NULL DEFAULT 0,
  created_at          INTEGER NOT NULL,
  updated_at          INTEGER NOT NULL,
  archived_at         INTEGER,
  UNIQUE (task_id, project_id)
);

CREATE INDEX IF NOT EXISTS idx_tasks_project_state ON tasks(project_id, state, updated_at DESC);
CREATE INDEX IF NOT EXISTS idx_tasks_parent ON tasks(parent_task_id) WHERE parent_task_id IS NOT NULL;

CREATE TABLE IF NOT EXISTS agent_sessions (
  wb_session_id       TEXT PRIMARY KEY,
  task_id             TEXT NOT NULL,
  project_id          TEXT NOT NULL,
  machine_id          TEXT NOT NULL REFERENCES machines(machine_id),
  adapter             TEXT NOT NULL CHECK (adapter IN (%s)),
  provider_session_id TEXT,
  cwd                 TEXT NOT NULL,
  desired_config_json TEXT NOT NULL,
  system_prompt_hash  TEXT,
  runtime_state       TEXT NOT NULL CHECK (runtime_state IN (%s)),
  last_synced_attempt_no INTEGER NOT NULL DEFAULT 0,
  last_synced_decision_seq INTEGER NOT NULL DEFAULT 0,
  worker_pid          INTEGER,
  last_activity_at    INTEGER NOT NULL,
  created_at          INTEGER NOT NULL,
  closed_at           INTEGER,
  FOREIGN KEY (task_id, project_id) REFERENCES tasks(task_id, project_id),
  UNIQUE (wb_session_id, task_id, machine_id)
);

CREATE INDEX IF NOT EXISTS idx_agent_sessions_task ON agent_sessions(task_id, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_agent_sessions_machine_live ON agent_sessions(machine_id, runtime_state);

CREATE TABLE IF NOT EXISTS attempts (
  attempt_id          TEXT PRIMARY KEY,
  task_id             TEXT NOT NULL,
  project_id          TEXT NOT NULL,
  attempt_no          INTEGER NOT NULL,
  machine_id          TEXT NOT NULL REFERENCES machines(machine_id),
  adapter             TEXT NOT NULL CHECK (adapter IN (%s)),
  wb_session_id       TEXT REFERENCES agent_sessions(wb_session_id),
  trigger_kind        TEXT NOT NULL CHECK (trigger_kind IN (%s)),
  trigger_payload_json TEXT NOT NULL DEFAULT '{}',
  worktree_path       TEXT,
  input_delivery_id   TEXT,
  pinned_input_delivery INTEGER NOT NULL DEFAULT 0,
  base_sha            TEXT,
  output_delivery_id  TEXT,
  target_env          TEXT,
  deploy_phase        TEXT CHECK (deploy_phase IN (%s)),
  state               TEXT NOT NULL CHECK (state IN (%s)),
  resume_state        TEXT CHECK (resume_state IN (%s)),
  completion_source   TEXT CHECK (completion_source IN (%s)),
  lease_token         TEXT NOT NULL,
  lease_expires_at    INTEGER NOT NULL,
  last_acked_outbox   INTEGER NOT NULL DEFAULT 0,
  error_code          TEXT,
  error_detail        TEXT,
  token_usage_json    TEXT,
  session_reset_reason TEXT NOT NULL DEFAULT '',
  turn_presence_mode  TEXT NOT NULL DEFAULT '',
  started_at          INTEGER NOT NULL,
  finished_at         INTEGER,
  FOREIGN KEY (task_id, project_id) REFERENCES tasks(task_id, project_id),
  UNIQUE (task_id, attempt_no),
  UNIQUE (attempt_id, task_id, project_id)
);

CREATE UNIQUE INDEX IF NOT EXISTS idx_attempts_one_active_per_task
  ON attempts(task_id)
  WHERE state IN (%s);

CREATE UNIQUE INDEX IF NOT EXISTS idx_attempts_one_active_per_session
  ON attempts(wb_session_id)
  WHERE wb_session_id IS NOT NULL
    AND state IN (%s);

CREATE UNIQUE INDEX IF NOT EXISTS idx_attempts_one_running_deploy_per_env
  ON attempts(target_env)
  WHERE adapter = 'ssh_deploy' AND target_env IS NOT NULL
    AND state IN (%s);

CREATE INDEX IF NOT EXISTS idx_attempts_machine_active
  ON attempts(machine_id, state)
  WHERE state IN (%s);

CREATE TABLE IF NOT EXISTS task_pending_inputs (
  input_id            TEXT PRIMARY KEY,
  task_id             TEXT NOT NULL,
  project_id          TEXT NOT NULL,
  kind                TEXT NOT NULL CHECK (kind IN (%s)),
  payload_json        TEXT NOT NULL,
  state               TEXT NOT NULL CHECK (state IN (%s)),
  created_at          INTEGER NOT NULL,
  dispatched_attempt_id TEXT REFERENCES attempts(attempt_id),
  FOREIGN KEY (task_id, project_id) REFERENCES tasks(task_id, project_id)
);

CREATE INDEX IF NOT EXISTS idx_task_pending_inputs_open ON task_pending_inputs(task_id, created_at) WHERE state = 'queued';

CREATE TABLE IF NOT EXISTS deliveries (
  delivery_id         TEXT PRIMARY KEY,
  project_id          TEXT NOT NULL,
  task_id             TEXT NOT NULL,
  attempt_id          TEXT NOT NULL,
  source_machine_id   TEXT NOT NULL REFERENCES machines(machine_id),
  repo_identity       TEXT NOT NULL,
  base_sha            TEXT NOT NULL,
  head_sha            TEXT NOT NULL,
  git_ref             TEXT NOT NULL UNIQUE,
  kind                TEXT NOT NULL CHECK (kind IN (%s)),
  summary             TEXT NOT NULL,
  manifest_json       TEXT NOT NULL,
  verified_machines_json TEXT NOT NULL DEFAULT '{}',
  frozen_snapshot_dir TEXT,
  ryugi_sync_state    TEXT NOT NULL DEFAULT 'none' CHECK (ryugi_sync_state IN (%s)),
  late_arrival        INTEGER NOT NULL DEFAULT 0,
  pinned              INTEGER NOT NULL DEFAULT 1,
  created_at          INTEGER NOT NULL,
  FOREIGN KEY (attempt_id, task_id, project_id) REFERENCES attempts(attempt_id, task_id, project_id),
  UNIQUE (delivery_id, task_id, project_id)
);

CREATE INDEX IF NOT EXISTS idx_deliveries_task ON deliveries(task_id, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_deliveries_project_sha ON deliveries(project_id, head_sha);

CREATE TABLE IF NOT EXISTS ryugi_bindings (
  binding_id          TEXT PRIMARY KEY,
  delivery_id         TEXT NOT NULL,
  project_id          TEXT NOT NULL,
  task_id             TEXT NOT NULL,
  frozen_project_dir  TEXT NOT NULL,
  artifact_locator    TEXT NOT NULL,
  derived_artifact_id TEXT NOT NULL UNIQUE,
  open_url            TEXT NOT NULL,
  last_thread_receipt TEXT,
  last_changes_receipt TEXT,
  last_state_hashes   TEXT NOT NULL DEFAULT '{}',
  active              INTEGER NOT NULL DEFAULT 1,
  created_at          INTEGER NOT NULL,
  updated_at          INTEGER NOT NULL,
  FOREIGN KEY (delivery_id, task_id, project_id) REFERENCES deliveries(delivery_id, task_id, project_id),
  UNIQUE (delivery_id, artifact_locator)
);

CREATE TABLE IF NOT EXISTS annotations (
  annotation_id       TEXT PRIMARY KEY,
  project_id          TEXT NOT NULL,
  task_id             TEXT NOT NULL,
  delivery_id         TEXT NOT NULL,
  source              TEXT NOT NULL CHECK (source IN (%s)),
  external_key        TEXT UNIQUE,
  anchor_json         TEXT NOT NULL,
  body                TEXT NOT NULL,
  status              TEXT NOT NULL CHECK (status IN (%s)),
  triggered_attempt_id TEXT REFERENCES attempts(attempt_id),
  resolution_delivery_id TEXT REFERENCES deliveries(delivery_id),
  resolution_note     TEXT,
  created_at          INTEGER NOT NULL,
  resolved_at         INTEGER,
  FOREIGN KEY (delivery_id, task_id, project_id) REFERENCES deliveries(delivery_id, task_id, project_id)
);

CREATE INDEX IF NOT EXISTS idx_annotations_task_status ON annotations(task_id, status, created_at);
CREATE INDEX IF NOT EXISTS idx_annotations_delivery ON annotations(delivery_id, created_at);

CREATE TABLE IF NOT EXISTS approvals (
  approval_id         TEXT PRIMARY KEY,
  project_id          TEXT NOT NULL,
  task_id             TEXT NOT NULL,
  attempt_id          TEXT NOT NULL,
  kind                TEXT NOT NULL CHECK (kind IN (%s)),
  action_name         TEXT NOT NULL,
  target_env          TEXT NOT NULL,
  input_sha           TEXT NOT NULL,
  payload_json        TEXT NOT NULL,
  payload_sha256      TEXT NOT NULL,
  acp_rpc_id          TEXT,
  runner_instance_id  TEXT,
  options_json        TEXT NOT NULL,
  requested_by        TEXT NOT NULL CHECK (requested_by IN (%s)),
  state               TEXT NOT NULL CHECK (state IN (%s)),
  decision_id         TEXT UNIQUE,
  selected_option_id  TEXT,
  decided_by          TEXT CHECK (decided_by IN (%s)),
  decision_note       TEXT,
  decision_payload_json TEXT,
  expires_at          INTEGER NOT NULL,
  created_at          INTEGER NOT NULL,
  decided_at          INTEGER,
  consumed_at         INTEGER,
  FOREIGN KEY (attempt_id, task_id, project_id) REFERENCES attempts(attempt_id, task_id, project_id)
);

CREATE INDEX IF NOT EXISTS idx_approvals_pending ON approvals(state, created_at DESC)
  WHERE state IN ('pending', 'approved_pending_delivery', 'rejected_pending_delivery');
CREATE INDEX IF NOT EXISTS idx_approvals_attempt ON approvals(attempt_id, state);

CREATE TABLE IF NOT EXISTS events (
  seq                 INTEGER PRIMARY KEY AUTOINCREMENT,
  event_id            TEXT NOT NULL UNIQUE,
  stream_id           TEXT NOT NULL,
  project_id          TEXT,
  task_id             TEXT,
  attempt_id          TEXT,
  actor_kind          TEXT NOT NULL CHECK (actor_kind IN (%s)),
  actor_id            TEXT NOT NULL,
  kind                TEXT NOT NULL,
  visibility          TEXT NOT NULL CHECK (visibility IN (%s)),
  payload_json        TEXT NOT NULL,
  created_at          INTEGER NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_events_stream_seq ON events(stream_id, seq);
CREATE INDEX IF NOT EXISTS idx_events_task_seq ON events(task_id, seq) WHERE task_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_events_attempt_seq ON events(attempt_id, seq) WHERE attempt_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_events_project_vis_seq ON events(project_id, visibility, seq);
CREATE INDEX IF NOT EXISTS idx_events_vis_seq ON events(visibility, seq);
CREATE INDEX IF NOT EXISTS idx_events_raw_gc ON events(visibility, created_at) WHERE visibility = 'raw_acp';

CREATE TABLE IF NOT EXISTS stream_cursors (
  consumer_id         TEXT NOT NULL,
  stream_id           TEXT NOT NULL,
  last_seq            INTEGER NOT NULL DEFAULT 0,
  updated_at          INTEGER NOT NULL,
  PRIMARY KEY (consumer_id, stream_id)
);

CREATE TABLE IF NOT EXISTS inbox_items (
  inbox_id            TEXT PRIMARY KEY,
  project_id          TEXT NOT NULL REFERENCES projects(project_id),
  task_id             TEXT,
  category            TEXT NOT NULL CHECK (category IN (%s)),
  ref_id              TEXT NOT NULL,
  title               TEXT NOT NULL,
  summary             TEXT NOT NULL,
  priority            INTEGER NOT NULL DEFAULT 2,
  state               TEXT NOT NULL CHECK (state IN (%s)),
  created_at          INTEGER NOT NULL,
  updated_at          INTEGER NOT NULL,
  resolved_at         INTEGER,
  FOREIGN KEY (task_id, project_id) REFERENCES tasks(task_id, project_id)
);

CREATE INDEX IF NOT EXISTS idx_inbox_open ON inbox_items(state, priority ASC, updated_at DESC) WHERE state = 'open';

CREATE TABLE IF NOT EXISTS pa_state (
  pa_id               TEXT PRIMARY KEY DEFAULT 'default',
  active_wb_session_id TEXT,
  last_read_event_seq INTEGER NOT NULL DEFAULT 0,
  focus_pointers_json TEXT NOT NULL DEFAULT '[]',
  updated_at          INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS delivery_blobs (
  sha256              TEXT PRIMARY KEY,
  size_bytes          INTEGER NOT NULL,
  storage_path        TEXT NOT NULL,
  ref_count           INTEGER NOT NULL DEFAULT 1,
  created_at          INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS pending_delivery_cleanups (
  delivery_id         TEXT PRIMARY KEY,
  created_at          INTEGER NOT NULL
);

CREATE TRIGGER IF NOT EXISTS trg_deliveries_block_pending_cleanup
BEFORE INSERT ON deliveries
WHEN EXISTS (SELECT 1 FROM pending_delivery_cleanups WHERE delivery_id = NEW.delivery_id)
BEGIN
  SELECT RAISE(ABORT, 'ERR_DELIVERY_CLEANUP_PENDING');
END;
`,
		protocol.SQLInClause(protocol.AllTransportModes),
		protocol.SQLInClause(protocol.AllMachineStatuses),
		protocol.SQLInClause(protocol.AllAdapters),
		protocol.SQLInClause(protocol.AllTaskStates),
		protocol.SQLInClause(protocol.AllTaskCreatedBy),
		protocol.SQLInClause(protocol.AllSessionAdapters),
		protocol.SQLInClause(protocol.AllSessionRuntimeStates),
		protocol.SQLInClause(protocol.AllAdapters),
		protocol.SQLInClause(protocol.AllTriggerKinds),
		protocol.SQLInClause(protocol.AllDeployPhases),
		protocol.SQLInClause(protocol.AllAttemptStates),
		protocol.SQLInClause(protocol.AllResumeStates),
		protocol.SQLInClause(protocol.AllCompletionSources),
		protocol.SQLInClause(protocol.ActiveAttemptStates),
		protocol.SQLInClause(protocol.ActiveAttemptStates),
		protocol.SQLInClause(protocol.ActiveDeployAttemptStates),
		protocol.SQLInClause(protocol.ActiveAttemptStates),
		protocol.SQLInClause(protocol.AllPendingInputKinds),
		protocol.SQLInClause(protocol.AllPendingInputStates),
		protocol.SQLInClause(protocol.AllDeliveryKinds),
		protocol.SQLInClause(protocol.AllRyugiSyncStates),
		protocol.SQLInClause(protocol.AllAnnotationSources),
		protocol.SQLInClause(protocol.AllAnnotationStatuses),
		protocol.SQLInClause(protocol.AllApprovalKinds),
		protocol.SQLInClause(protocol.AllApprovalRequestedBy),
		protocol.SQLInClause(protocol.AllApprovalStates),
		protocol.SQLInClause(protocol.AllApprovalDecidedBy),
		protocol.SQLInClause(protocol.AllActorKinds),
		protocol.SQLInClause(protocol.AllEventVisibilities),
		protocol.SQLInClause(protocol.AllInboxCategories),
		protocol.SQLInClause(protocol.AllInboxStates),
	)
}

func taskSourcesTableDDL(table string) string {
	return fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
  source_id   TEXT PRIMARY KEY,
  task_id     TEXT NOT NULL,
  project_id  TEXT NOT NULL,
  kind        TEXT NOT NULL CHECK (kind IN (%s)),
  label       TEXT NOT NULL,
  uri_or_ref  TEXT NOT NULL,
  created_at  INTEGER NOT NULL,
  FOREIGN KEY (task_id, project_id) REFERENCES tasks(task_id, project_id)
);`, table, protocol.SQLInClause(protocol.AllTaskSourceKinds))
}

const taskSourcesIndexDDL = `CREATE INDEX IF NOT EXISTS idx_task_sources_task ON task_sources(task_id, created_at ASC);`

// BuildMigrationV2DDL constructs the Phase 1 additive schema tables and indexes
// using internal/protocol enum sets as the single source of truth.
func BuildMigrationV2DDL() string {
	return fmt.Sprintf(`
CREATE TABLE IF NOT EXISTS pa_threads (
  pa_thread_id  TEXT PRIMARY KEY,
  title         TEXT NOT NULL,
  wb_session_id TEXT,
  status        TEXT NOT NULL DEFAULT 'active' CHECK (status IN (%s)),
  created_at    INTEGER NOT NULL,
  updated_at    INTEGER NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_pa_threads_updated ON pa_threads(status, updated_at DESC);

CREATE TABLE IF NOT EXISTS pa_messages (
  message_id     TEXT PRIMARY KEY,
  pa_thread_id   TEXT NOT NULL REFERENCES pa_threads(pa_thread_id),
  role           TEXT NOT NULL CHECK (role IN (%s)),
  content        TEXT NOT NULL,
  delta_from_seq INTEGER NOT NULL DEFAULT 0,
  delta_to_seq   INTEGER NOT NULL DEFAULT 0,
  actions_json   TEXT NOT NULL DEFAULT '[]',
  created_at     INTEGER NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_pa_messages_thread ON pa_messages(pa_thread_id, created_at ASC);

%s
%s

CREATE TABLE IF NOT EXISTS board_messages (
  seq            INTEGER PRIMARY KEY AUTOINCREMENT,
  message_id     TEXT NOT NULL UNIQUE,
  task_id        TEXT NOT NULL,
  project_id     TEXT NOT NULL,
  author_name    TEXT NOT NULL,
  target_mention TEXT,
  body           TEXT NOT NULL,
  status         TEXT NOT NULL DEFAULT 'posted' CHECK (status IN ('posted', 'consumed')),
  external_key   TEXT UNIQUE,
  pinned         INTEGER NOT NULL DEFAULT 0,
  created_at     INTEGER NOT NULL,
  FOREIGN KEY (task_id, project_id) REFERENCES tasks(task_id, project_id)
);

CREATE INDEX IF NOT EXISTS idx_board_messages_task_seq ON board_messages(task_id, seq ASC);

CREATE TABLE IF NOT EXISTS board_members (
  task_id           TEXT NOT NULL,
  project_id        TEXT NOT NULL,
  member_name       TEXT NOT NULL,
  machine_id        TEXT,
  adapter           TEXT,
  state             TEXT NOT NULL DEFAULT 'working' CHECK (state IN (%s)),
  last_consumed_seq INTEGER NOT NULL DEFAULT 0,
  current_step      TEXT,
  worker_task_id    TEXT REFERENCES tasks(task_id),
  updated_at        INTEGER NOT NULL,
  PRIMARY KEY (task_id, member_name),
  FOREIGN KEY (task_id, project_id) REFERENCES tasks(task_id, project_id)
);

CREATE INDEX IF NOT EXISTS idx_board_members_task ON board_members(task_id, updated_at DESC);
`,
		protocol.SQLInClause(protocol.AllPAThreadStatuses),
		protocol.SQLInClause(protocol.AllPAMessageRoles),
		taskSourcesTableDDL("task_sources"),
		taskSourcesIndexDDL,
		protocol.SQLInClause(protocol.AllBoardMemberStates),
	)
}

// BuildMigrationV7DDL constructs the Phase 3 durable child_parent_notifications table and index.
// Executed strictly inside applyMigrationV7Atomic so v6->v7 upgrades are 100% atomic.
func BuildMigrationV7DDL() string {
	return `
CREATE TABLE IF NOT EXISTS child_parent_notifications (
  notif_seq        INTEGER PRIMARY KEY AUTOINCREMENT,
  child_attempt_id TEXT NOT NULL UNIQUE,
  child_task_id    TEXT NOT NULL REFERENCES tasks(task_id),
  parent_task_id   TEXT NOT NULL REFERENCES tasks(task_id),
  child_state      TEXT NOT NULL,
  status           TEXT NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'delivered', 'skipped')),
  retry_count       INTEGER NOT NULL DEFAULT 0,
  next_retry_at     INTEGER NOT NULL DEFAULT 0,
  last_error        TEXT,
  receipt_batch_key TEXT NOT NULL DEFAULT '',
  created_at        INTEGER NOT NULL,
  delivered_at      INTEGER
);

CREATE INDEX IF NOT EXISTS idx_child_parent_notif_pending
  ON child_parent_notifications(status, next_retry_at, notif_seq);
`
}

// BuildMigrationV3DDL constructs the Phase 1 review-hardening additive tables.
func BuildMigrationV3DDL() string {
	return `
CREATE TABLE IF NOT EXISTS pa_action_receipts (
  idempotency_key TEXT PRIMARY KEY,
  action          TEXT NOT NULL,
  result_json     TEXT NOT NULL,
  created_at      INTEGER NOT NULL
);
`
}

// BuildMigrationV5DDL constructs the onboarding, dynamic pairing, machine credentials,
// client tokens, per-machine agent overrides, and hub settings tables.
func BuildMigrationV5DDL() string {
	return fmt.Sprintf(`
CREATE TABLE IF NOT EXISTS hub_settings (
  key        TEXT PRIMARY KEY,
  value_json TEXT NOT NULL,
  updated_at INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS registry_machines (
  machine_id        TEXT PRIMARY KEY,
  display_name      TEXT NOT NULL,
  transport_mode    TEXT NOT NULL CHECK (transport_mode IN (%s)),
  capabilities_json TEXT NOT NULL DEFAULT '[]',
  tailscale_host    TEXT NOT NULL DEFAULT '',
  ssh_alias         TEXT NOT NULL DEFAULT '',
  created_at        INTEGER NOT NULL,
  removed_at        INTEGER
);

CREATE TABLE IF NOT EXISTS machine_credentials (
  id           TEXT PRIMARY KEY,
  machine_id   TEXT NOT NULL REFERENCES machines(machine_id),
  token_hash   TEXT NOT NULL UNIQUE,
  created_at   INTEGER NOT NULL,
  last_used_at INTEGER,
  revoked_at   INTEGER
);

CREATE INDEX IF NOT EXISTS idx_machine_credentials_machine
  ON machine_credentials(machine_id) WHERE revoked_at IS NULL;

CREATE TABLE IF NOT EXISTS client_tokens (
  id           TEXT PRIMARY KEY,
  name         TEXT NOT NULL,
  token_hash   TEXT NOT NULL UNIQUE,
  scope        TEXT NOT NULL DEFAULT 'client',
  machine_id   TEXT NOT NULL DEFAULT '',
  created_at   INTEGER NOT NULL,
  last_used_at INTEGER,
  revoked_at   INTEGER
);

CREATE INDEX IF NOT EXISTS idx_client_tokens_machine
  ON client_tokens(machine_id) WHERE revoked_at IS NULL;

CREATE TABLE IF NOT EXISTS pairing_codes (
  id                 TEXT PRIMARY KEY,
  code_hash          TEXT NOT NULL UNIQUE,
  scope              TEXT NOT NULL CHECK (scope IN (%s)),
  bind_machine_id    TEXT NOT NULL DEFAULT '',
  created_by         TEXT NOT NULL,
  created_at         INTEGER NOT NULL,
  expires_at         INTEGER NOT NULL,
  state              TEXT NOT NULL DEFAULT 'pending' CHECK (state IN (%s)),
  claimed_at         INTEGER,
  claimed_machine_id TEXT NOT NULL DEFAULT ''
);

CREATE INDEX IF NOT EXISTS idx_pairing_codes_state_exp
  ON pairing_codes(state, expires_at);

CREATE TABLE IF NOT EXISTS machine_agent_settings (
  machine_id       TEXT NOT NULL,
  adapter          TEXT NOT NULL CHECK (adapter IN (%s)),
  enabled          INTEGER,
  bin              TEXT,
  args_json        TEXT,
  default_model    TEXT,
  max_live_workers INTEGER,
  updated_at       INTEGER NOT NULL,
  PRIMARY KEY (machine_id, adapter)
);
`,
		protocol.SQLInClause(protocol.AllTransportModes),
		protocol.SQLInClause(protocol.AllPairingScopes),
		protocol.SQLInClause(protocol.AllPairingCodeStates),
		protocol.SQLInClause(protocol.AllSessionAdapters),
	)
}

// BuildMigrationV6DDL constructs the v3.2 3-level project composition tables
// (Project -> Part -> Location), live location runtime state, and dismissed Git suggestions.
func BuildMigrationV6DDL() string {
	return fmt.Sprintf(`
CREATE TABLE IF NOT EXISTS project_parts (
  part_id       TEXT PRIMARY KEY,
  project_id    TEXT NOT NULL REFERENCES projects(project_id),
  name          TEXT NOT NULL,
  kind          TEXT NOT NULL CHECK (kind IN (%s)),
  repo_identity TEXT NOT NULL DEFAULT '',
  sort_order    INTEGER NOT NULL DEFAULT 0,
  created_at    INTEGER NOT NULL,
  updated_at    INTEGER NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_project_parts_project
  ON project_parts(project_id, sort_order ASC, created_at ASC);

CREATE TABLE IF NOT EXISTS project_locations (
  location_id TEXT PRIMARY KEY,
  part_id     TEXT NOT NULL REFERENCES project_parts(part_id) ON DELETE CASCADE,
  project_id  TEXT NOT NULL REFERENCES projects(project_id),
  machine_id  TEXT NOT NULL,
  abs_path    TEXT NOT NULL,
  is_default  INTEGER NOT NULL DEFAULT 0,
  isolation   TEXT NOT NULL DEFAULT 'worktree' CHECK (isolation IN (%s)),
  created_at  INTEGER NOT NULL,
  updated_at  INTEGER NOT NULL,
  UNIQUE (part_id, machine_id, abs_path)
);

CREATE INDEX IF NOT EXISTS idx_project_locations_part
  ON project_locations(part_id, is_default DESC, created_at ASC);

CREATE INDEX IF NOT EXISTS idx_project_locations_project
  ON project_locations(project_id);

CREATE TABLE IF NOT EXISTS location_runtime_state (
  location_id TEXT PRIMARY KEY REFERENCES project_locations(location_id) ON DELETE CASCADE,
  exists_flag INTEGER NOT NULL DEFAULT 1,
  is_git      INTEGER NOT NULL DEFAULT 0,
  branch      TEXT NOT NULL DEFAULT '',
  head_sha    TEXT NOT NULL DEFAULT '',
  dirty       INTEGER NOT NULL DEFAULT 0,
  ahead       INTEGER NOT NULL DEFAULT 0,
  behind      INTEGER NOT NULL DEFAULT 0,
  checked_at  INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS project_dismissed_suggestions (
  part_id      TEXT NOT NULL REFERENCES project_parts(part_id) ON DELETE CASCADE,
  machine_id   TEXT NOT NULL,
  abs_path     TEXT NOT NULL,
  dismissed_at INTEGER NOT NULL,
  PRIMARY KEY (part_id, machine_id, abs_path)
);
`,
		protocol.SQLInClause(protocol.AllProjectPartKinds),
		protocol.SQLInClause(protocol.AllLocationIsolations),
	)
}

// BuildRolloverSchemaDDL constructs the additive linear session rollover state table.
func BuildRolloverSchemaDDL() string {
	return `
CREATE TABLE IF NOT EXISTS task_rollover_state (
  task_id                    TEXT PRIMARY KEY REFERENCES tasks(task_id) ON DELETE CASCADE,
  generation                 INTEGER NOT NULL DEFAULT 1,
  active_node_id             TEXT NOT NULL DEFAULT '',
  last_rollover_used_tokens  INTEGER NOT NULL DEFAULT 0,
  peak_used_tokens           INTEGER NOT NULL DEFAULT 0,
  peak_usage_session_key     TEXT NOT NULL DEFAULT '',
  degraded_by_native_compact INTEGER NOT NULL DEFAULT 0,
  active_run_id              TEXT NOT NULL DEFAULT '',
  active_phase               TEXT NOT NULL DEFAULT '',
  active_attempt_id          TEXT NOT NULL DEFAULT '',
  pending_settlement_json    TEXT NOT NULL DEFAULT '',
  cancel_intent_kind         TEXT NOT NULL DEFAULT '',
  cancel_steer_input_id      TEXT NOT NULL DEFAULT '',
  pending_switch_json        TEXT NOT NULL DEFAULT '',
  state_card_json            TEXT NOT NULL DEFAULT '',
  spine_json                 TEXT NOT NULL DEFAULT '[]',
  last_sealed_attempt_no     INTEGER NOT NULL DEFAULT 0,
  updated_at                 INTEGER NOT NULL DEFAULT 0
);
`
}

// BuildWorkspacePresenceSchemaDDL constructs the retained global owner presence table.
func BuildWorkspacePresenceSchemaDDL() string {
	return fmt.Sprintf(`
CREATE TABLE IF NOT EXISTS workspace_presence (
  id         TEXT PRIMARY KEY DEFAULT 'default',
  status     TEXT NOT NULL DEFAULT 'online' CHECK (status IN (%s)),
  note       TEXT NOT NULL DEFAULT '',
  updated_at INTEGER NOT NULL DEFAULT 0
);
INSERT OR IGNORE INTO workspace_presence (id, status, note, updated_at)
VALUES ('default', 'online', '', 0);
`, protocol.SQLInClause(protocol.AllWorkspacePresenceStatuses))
}

// BuildOrchestrationSchemaDDL constructs the Wave 2 DAG wakeup edges, review gates,
// multi-condition wake gates, and HMAC webhook sources tables.
func BuildOrchestrationSchemaDDL() string {
	return `
CREATE TABLE IF NOT EXISTS wakeup_edges (
  edge_id          TEXT PRIMARY KEY,
  from_task_id     TEXT NOT NULL,
  to_task_id       TEXT NOT NULL,
  kind             TEXT NOT NULL CHECK (kind IN ('delegation', 'pipeline', 'root_return', 'custom')),
  policy           TEXT NOT NULL CHECK (policy IN ('on_succeeded_once', 'on_terminal_once', 'bidirectional')),
  forward_delivery INTEGER NOT NULL DEFAULT 0,
  payload_json     TEXT NOT NULL DEFAULT '{}',
  state            TEXT NOT NULL DEFAULT 'active' CHECK (state IN ('active', 'fired', 'cancelled')),
  bus_delivered    INTEGER NOT NULL DEFAULT 0,
  created_at       INTEGER NOT NULL,
  fired_at         INTEGER
);

CREATE INDEX IF NOT EXISTS idx_wakeup_edges_from_state
  ON wakeup_edges(from_task_id, state, kind);
CREATE INDEX IF NOT EXISTS idx_wakeup_edges_to_state
  ON wakeup_edges(to_task_id, state, kind);

CREATE TABLE IF NOT EXISTS task_review_gates (
  worker_task_id        TEXT PRIMARY KEY,
  parent_task_id        TEXT NOT NULL,
  reviewer_task_id      TEXT NOT NULL DEFAULT '',
  adapter               TEXT NOT NULL,
  desired_config_json   TEXT NOT NULL,
  rubric                TEXT NOT NULL DEFAULT '',
  allowed_files_json    TEXT NOT NULL DEFAULT '[]',
  closed_decisions_json TEXT NOT NULL DEFAULT '[]',
  arbiter_config_json   TEXT NOT NULL DEFAULT '{}',
  arbiter_task_id       TEXT NOT NULL DEFAULT '',
  dispute_summary       TEXT NOT NULL DEFAULT '',
  arbiter_ruling        TEXT NOT NULL DEFAULT '',
  arbiter_verdict_summary TEXT NOT NULL DEFAULT '',
  max_rounds            INTEGER NOT NULL DEFAULT 2,
  current_round         INTEGER NOT NULL DEFAULT 0,
  state                 TEXT NOT NULL CHECK (state IN ('active', 'in_review', 'revising', 'arbitrating', 'approved', 'escalated', 'cancelled')),
  pending_step          TEXT NOT NULL DEFAULT '',
  revise_input_id       TEXT NOT NULL DEFAULT '',
  revise_attempt_id     TEXT NOT NULL DEFAULT '',
  last_verdict_summary  TEXT NOT NULL DEFAULT '',
  updated_at            INTEGER NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_task_review_gates_parent
  ON task_review_gates(parent_task_id, state);
CREATE INDEX IF NOT EXISTS idx_task_review_gates_reviewer
  ON task_review_gates(reviewer_task_id) WHERE reviewer_task_id != '';

CREATE TABLE IF NOT EXISTS wake_gates (
  gate_id                  TEXT PRIMARY KEY,
  target_mailbox           TEXT NOT NULL,
  title                    TEXT NOT NULL,
  required_facts_json      TEXT NOT NULL,
  satisfied_facts_json     TEXT NOT NULL DEFAULT '{}',
  covered_attempts_json    TEXT NOT NULL DEFAULT '[]',
  not_during_presence_json TEXT NOT NULL DEFAULT '[]',
  wake_prompt              TEXT NOT NULL,
  meta_json                TEXT NOT NULL DEFAULT '{}',
  state                    TEXT NOT NULL DEFAULT 'armed' CHECK (state IN ('armed', 'triggered', 'cancelled')),
  bus_delivered            INTEGER NOT NULL DEFAULT 0,
  created_at               INTEGER NOT NULL,
  updated_at               INTEGER NOT NULL,
  triggered_at             INTEGER
);

CREATE INDEX IF NOT EXISTS idx_wake_gates_state
  ON wake_gates(state, created_at ASC);

CREATE TABLE IF NOT EXISTS webhook_sources (
  source_id      TEXT PRIMARY KEY,
  secret_hmac    TEXT NOT NULL,
  mode           TEXT NOT NULL CHECK (mode IN ('immediate', 'inbox')),
  target_mailbox TEXT NOT NULL DEFAULT '',
  topic_id       TEXT NOT NULL DEFAULT '',
  fact_template  TEXT NOT NULL DEFAULT '',
  meta_json      TEXT NOT NULL DEFAULT '{}',
  enabled        INTEGER NOT NULL DEFAULT 1,
  created_at     INTEGER NOT NULL,
  updated_at     INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS github_sources (
  source_id            TEXT PRIMARY KEY,
  repo                 TEXT NOT NULL,
  events_json          TEXT NOT NULL DEFAULT '["workflow_runs","releases"]',
  branch_filter        TEXT NOT NULL DEFAULT '',
  workflow_filter      TEXT NOT NULL DEFAULT '',
  mode                 TEXT NOT NULL DEFAULT 'inbox' CHECK (mode IN ('immediate', 'inbox')),
  topic_id             TEXT NOT NULL DEFAULT '',
  target_mailbox       TEXT NOT NULL DEFAULT '',
  fact_template        TEXT NOT NULL DEFAULT '',
  meta_json            TEXT NOT NULL DEFAULT '{}',
  poll_interval_sec    INTEGER NOT NULL DEFAULT 30,
  enabled              INTEGER NOT NULL DEFAULT 1,
  etags_json           TEXT NOT NULL DEFAULT '{}',
  cursors_json         TEXT NOT NULL DEFAULT '{}',
  consecutive_failures INTEGER NOT NULL DEFAULT 0,
  last_error           TEXT NOT NULL DEFAULT '',
  last_polled_at       INTEGER NOT NULL DEFAULT 0,
  next_poll_at         INTEGER NOT NULL DEFAULT 0,
  created_at           INTEGER NOT NULL,
  updated_at           INTEGER NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_github_sources_due
  ON github_sources(enabled, next_poll_at);
`
}

// BuildParticipationSchemaDDL constructs the Wave 3 Hebi8 implicit human-participation inbox table.
func BuildParticipationSchemaDDL() string {
	return `
CREATE TABLE IF NOT EXISTS human_participated_tasks (
  task_id              TEXT PRIMARY KEY,
  project_id           TEXT NOT NULL,
  is_child             INTEGER NOT NULL DEFAULT 0,
  last_human_at        INTEGER NOT NULL,
  last_event_seq       INTEGER NOT NULL DEFAULT 0,
  last_summary         TEXT NOT NULL DEFAULT '',
  hebi8_ack_seq        INTEGER NOT NULL DEFAULT 0,
  active               INTEGER NOT NULL DEFAULT 1,
  human_subscribed     INTEGER NOT NULL DEFAULT 1,
  human_ack_seq        INTEGER NOT NULL DEFAULT 0,
  human_notify_seq     INTEGER NOT NULL DEFAULT 0,
  human_notify_kind    TEXT NOT NULL DEFAULT '',
  human_notify_summary TEXT NOT NULL DEFAULT ''
);

CREATE INDEX IF NOT EXISTS idx_human_participated_unread
  ON human_participated_tasks(active, last_event_seq, hebi8_ack_seq);

CREATE TABLE IF NOT EXISTS task_reaction_actions (
  task_id            TEXT NOT NULL REFERENCES tasks(task_id) ON DELETE CASCADE,
  action_id          TEXT NOT NULL,
  actor_id           TEXT NOT NULL,
  target_id          TEXT NOT NULL,
  emoji              TEXT NOT NULL,
  active             INTEGER NOT NULL,
  msg_id             TEXT NOT NULL DEFAULT '',
  event_id           TEXT NOT NULL DEFAULT '',
  delivery_attempted INTEGER NOT NULL DEFAULT 0,
  created_at         INTEGER NOT NULL,
  updated_at         INTEGER NOT NULL,
  PRIMARY KEY (task_id, action_id)
);

CREATE INDEX IF NOT EXISTS idx_events_task_bus_reaction
  ON events(task_id, kind, seq)
  WHERE kind = 'bus.reaction';
`
}

// BuildContinuitySchemaDDL constructs the minimal additive Context Continuity v1 tables and partial index:
// - task_continuity_state: authoritative per-task tiering, origin provenance, policy revision, and promotion metadata.
// - task_context_inputs: immutable Hub-attributed inputs with split human/machine parts & UTF-8 byte offsets/hashes.
// - idx_events_task_context_decision: partial index on existing events stream for append-only context.decision lookups.
func BuildContinuitySchemaDDL() string {
	return fmt.Sprintf(`
CREATE TABLE IF NOT EXISTS task_continuity_state (
  task_id              TEXT PRIMARY KEY REFERENCES tasks(task_id) ON DELETE CASCADE,
  tier                 TEXT NOT NULL CHECK (tier IN (%s)),
  origin_actor_kind    TEXT NOT NULL DEFAULT '',
  origin_actor_id      TEXT NOT NULL DEFAULT '',
  origin_provenance    TEXT NOT NULL DEFAULT '',
  policy_rev           INTEGER NOT NULL DEFAULT 1,
  runtime_epoch        INTEGER NOT NULL DEFAULT 1,
  promoted_from_tier   TEXT NOT NULL DEFAULT '',
  promoted_by_input_id TEXT NOT NULL DEFAULT '',
  promoted_at          INTEGER,
  updated_at           INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE IF NOT EXISTS task_context_inputs (
  input_id           TEXT PRIMARY KEY,
  task_id            TEXT NOT NULL REFERENCES tasks(task_id) ON DELETE CASCADE,
  attempt_id         TEXT NOT NULL DEFAULT '',
  turn_no            INTEGER NOT NULL DEFAULT 0,
  actor_kind         TEXT NOT NULL,
  actor_id           TEXT NOT NULL,
  provenance         TEXT NOT NULL,
  raw_body           TEXT NOT NULL,
  raw_sha256         TEXT NOT NULL,
  parts_json         TEXT NOT NULL DEFAULT '[]',
  has_verified_human INTEGER NOT NULL DEFAULT 0,
  created_at         INTEGER NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_task_context_inputs_task_turn
  ON task_context_inputs(task_id, turn_no DESC, created_at DESC);

CREATE INDEX IF NOT EXISTS idx_task_context_inputs_human
  ON task_context_inputs(task_id, turn_no DESC, created_at DESC)
  WHERE has_verified_human = 1;

CREATE INDEX IF NOT EXISTS idx_task_context_inputs_task_attempt
  ON task_context_inputs(task_id, attempt_id)
  WHERE attempt_id != '';

CREATE INDEX IF NOT EXISTS idx_events_task_context_decision
  ON events(task_id, kind, seq)
  WHERE kind = 'context.decision';
`, protocol.SQLInClause(protocol.AllContinuityTiers))
}

// BuildPasskeySchemaDDL constructs the additive SQLite tables for single-owner ES256 Passkey
// enrollment and one-time CLI-issued setup tokens.
func BuildPasskeySchemaDDL() string {
	return `
CREATE TABLE IF NOT EXISTS passkey_credential (
  id           INTEGER PRIMARY KEY CHECK (id = 1),
  cred_id      TEXT NOT NULL,
  public_key   BLOB NOT NULL,
  sign_count   INTEGER NOT NULL DEFAULT 0,
  rp_id        TEXT NOT NULL,
  origin       TEXT NOT NULL,
  created_at   INTEGER NOT NULL,
  updated_at   INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS passkey_setup_tokens (
  token_hash    TEXT PRIMARY KEY,
  allow_replace INTEGER NOT NULL DEFAULT 0,
  expires_at    INTEGER NOT NULL,
  created_at    INTEGER NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_passkey_setup_tokens_exp
  ON passkey_setup_tokens(expires_at);
`
}

