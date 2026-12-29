package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

var (
	v7HookMu                  sync.Mutex
	v7MigrationBeforeCommitFn func(ctx context.Context, tx *sql.Tx) error
)

// SetV7MigrationBeforeCommitHookForTest installs an optional hook executed inside the v7 migration
// transaction right before PRAGMA foreign_key_check and COMMIT (used by unit tests to verify rollback).
func SetV7MigrationBeforeCommitHookForTest(fn func(ctx context.Context, tx *sql.Tx) error) func() {
	v7HookMu.Lock()
	prev := v7MigrationBeforeCommitFn
	v7MigrationBeforeCommitFn = fn
	v7HookMu.Unlock()
	return func() {
		v7HookMu.Lock()
		v7MigrationBeforeCommitFn = prev
		v7HookMu.Unlock()
	}
}

func getV7MigrationBeforeCommitHook() func(ctx context.Context, tx *sql.Tx) error {
	v7HookMu.Lock()
	defer v7HookMu.Unlock()
	return v7MigrationBeforeCommitFn
}

func restoreConnPragmasStrict(conn *sql.Conn) error {
	rctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := conn.ExecContext(rctx, `PRAGMA legacy_alter_table = OFF; PRAGMA foreign_keys = ON;`); err != nil {
		return fmt.Errorf("restore sqlite pragmas: %w", err)
	}
	var fkOn int
	if err := conn.QueryRowContext(rctx, `PRAGMA foreign_keys`).Scan(&fkOn); err != nil {
		return fmt.Errorf("verify PRAGMA foreign_keys after restore: %w", err)
	}
	if fkOn != 1 {
		return fmt.Errorf("PRAGMA foreign_keys failed to re-enable (got %d)", fkOn)
	}
	return nil
}

func attemptsTableNeedsTriggerRebuild(createSQL sql.NullString) bool {
	if !createSQL.Valid {
		return false
	}
	for _, kind := range protocol.AllTriggerKinds {
		if !strings.Contains(createSQL.String, "'"+string(kind)+"'") {
			return true
		}
	}
	return false
}

// applyMigrationV7Atomic runs schema v7 (columns, recursive delegation_depth backfill, and optional
// legacy attempts CHECK rebuild preserving ALL indexes/triggers) inside ONE atomic transaction on a
// dedicated *sql.Conn, validating PRAGMA foreign_key_check BEFORE writing schema_migrations(7) and COMMIT.
func applyMigrationV7Atomic(ctx context.Context, db *sql.DB) (retErr error) {
	var hasV7 int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations WHERE version = 7`).Scan(&hasV7); err != nil {
		return err
	}
	var createSQL sql.NullString
	if err := db.QueryRowContext(ctx, `SELECT sql FROM sqlite_master WHERE type = 'table' AND name = 'attempts'`).Scan(&createSQL); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	needsAttemptsRebuild := attemptsTableNeedsTriggerRebuild(createSQL)

	// Check whether child_parent_notifications exists and whether it needs schema upgrade to notif_seq/next_retry_at.
	var notifDDL sql.NullString
	if err := db.QueryRowContext(ctx, `SELECT sql FROM sqlite_master WHERE type = 'table' AND name = 'child_parent_notifications'`).Scan(&notifDDL); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	needsNotifCreate := !notifDDL.Valid
	needsNotifUpgrade := notifDDL.Valid && (!strings.Contains(notifDDL.String, "notif_seq") || !strings.Contains(notifDDL.String, "next_retry_at"))

	// Also check if any existing child rows still have unbackfilled delegation_depth = 0.
	var unbackfilledDepth int
	if hasV7 > 0 {
		_ = db.QueryRowContext(ctx, `
			SELECT COUNT(*) FROM tasks
			WHERE parent_task_id IS NOT NULL AND parent_task_id != '' AND COALESCE(delegation_depth, 0) = 0
		`).Scan(&unbackfilledDepth)
	}

	if hasV7 > 0 && !needsAttemptsRebuild && !needsNotifCreate && !needsNotifUpgrade && unbackfilledDepth == 0 {
		return nil
	}

	conn, err := db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("acquire dedicated sqlite conn for v7 migration: %w", err)
	}
	defer conn.Close()

	if _, err := conn.ExecContext(ctx, `PRAGMA foreign_keys = OFF; PRAGMA legacy_alter_table = ON;`); err != nil {
		return fmt.Errorf("set migration pragmas on dedicated conn: %w", err)
	}
	pragmasRestored := false
	defer func() {
		if !pragmasRestored {
			if rErr := restoreConnPragmasStrict(conn); rErr != nil && retErr == nil {
				retErr = rErr
			}
		}
	}()

	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	preFKViolations, err := snapshotPreV7ForeignKeyViolationsTx(ctx, tx)
	if err != nil {
		return err
	}

	now := time.Now().UnixMilli()

	// 1. Ensure all v7 additive columns exist on tasks and board_members.
	if err := ensureColumnTx(ctx, tx, "tasks", "delegated_by_attempt_id", "TEXT"); err != nil {
		return err
	}
	if err := ensureColumnTx(ctx, tx, "tasks", "delegated_role", "TEXT"); err != nil {
		return err
	}
	if err := ensureColumnTx(ctx, tx, "tasks", "notify_parent_on_finish", "INTEGER NOT NULL DEFAULT 1"); err != nil {
		return err
	}
	if err := ensureColumnTx(ctx, tx, "tasks", "parent_notified_attempt_id", "TEXT"); err != nil {
		return err
	}
	if err := ensureColumnTx(ctx, tx, "tasks", "delegation_depth", "INTEGER NOT NULL DEFAULT 0"); err != nil {
		return err
	}
	if err := ensureColumnTx(ctx, tx, "board_members", "source_kind", "TEXT"); err != nil {
		return err
	}
	if err := ensureColumnTx(ctx, tx, "board_members", "role", "TEXT"); err != nil {
		return err
	}
	if err := ensureColumnTx(ctx, tx, "board_members", "brief", "TEXT"); err != nil {
		return err
	}
	if err := ensureColumnTx(ctx, tx, "board_members", "external_session_id", "TEXT"); err != nil {
		return err
	}

	// 1b. Atomically create or upgrade child_parent_notifications inside this SAME v7 transaction.
	if needsNotifCreate {
		if _, err := tx.ExecContext(ctx, BuildMigrationV7DDL()); err != nil {
			return fmt.Errorf("create child_parent_notifications in v7 migration: %w", err)
		}
	} else if needsNotifUpgrade {
		var missingFinishedEvents int
		if err := tx.QueryRowContext(ctx, `
			SELECT COUNT(*)
			FROM child_parent_notifications old
			WHERE NOT EXISTS (
				SELECT 1 FROM events e
				WHERE e.attempt_id = old.child_attempt_id AND e.kind = 'attempt.finished'
			)
		`).Scan(&missingFinishedEvents); err != nil {
			return fmt.Errorf("check finished events for child_parent_notifications upgrade: %w", err)
		}
		orderClause := `ORDER BY old.rowid ASC`
		if missingFinishedEvents == 0 {
			orderClause = `ORDER BY (SELECT MAX(e.seq) FROM events e WHERE e.attempt_id = old.child_attempt_id AND e.kind = 'attempt.finished') ASC, old.rowid ASC`
		}
		upgradeSQL := `
			DROP TABLE IF EXISTS child_parent_notifications_v7_new;
			CREATE TABLE child_parent_notifications_v7_new (
				notif_seq        INTEGER PRIMARY KEY AUTOINCREMENT,
				child_attempt_id TEXT NOT NULL UNIQUE,
				child_task_id    TEXT NOT NULL REFERENCES tasks(task_id),
				parent_task_id   TEXT NOT NULL REFERENCES tasks(task_id),
				child_state      TEXT NOT NULL,
				status           TEXT NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'delivered', 'skipped')),
				retry_count      INTEGER NOT NULL DEFAULT 0,
				next_retry_at    INTEGER NOT NULL DEFAULT 0,
				last_error       TEXT,
				created_at       INTEGER NOT NULL,
				delivered_at     INTEGER
			);
			INSERT INTO child_parent_notifications_v7_new (
				child_attempt_id, child_task_id, parent_task_id, child_state, status,
				retry_count, next_retry_at, last_error, created_at, delivered_at
			)
			SELECT old.child_attempt_id, old.child_task_id, old.parent_task_id, old.child_state, old.status,
			       0, 0, old.last_error, old.created_at, old.delivered_at
			FROM child_parent_notifications old
			` + orderClause + `;
			DROP TABLE child_parent_notifications;
			ALTER TABLE child_parent_notifications_v7_new RENAME TO child_parent_notifications;
			CREATE INDEX IF NOT EXISTS idx_child_parent_notif_pending
				ON child_parent_notifications(status, next_retry_at, notif_seq);
		`
		if _, err := tx.ExecContext(ctx, upgradeSQL); err != nil {
			return fmt.Errorf("upgrade child_parent_notifications to notif_seq schema: %w", err)
		}
	}

	// 2. Backfill real delegation_depth across all existing parent_task_id chains via recursive CTE.
	if _, err := tx.ExecContext(ctx, `
		WITH RECURSIVE tree(task_id, depth) AS (
			SELECT task_id, 0 FROM tasks WHERE parent_task_id IS NULL OR parent_task_id = ''
			UNION ALL
			SELECT t.task_id, tree.depth + 1
			FROM tasks t
			JOIN tree ON t.parent_task_id = tree.task_id
			WHERE tree.depth < 16
		)
		UPDATE tasks
		SET delegation_depth = (SELECT tree.depth FROM tree WHERE tree.task_id = tasks.task_id)
		WHERE task_id IN (SELECT task_id FROM tree)
		  AND delegation_depth != (SELECT tree.depth FROM tree WHERE tree.task_id = tasks.task_id)
	`); err != nil {
		return fmt.Errorf("backfill tasks.delegation_depth: %w", err)
	}

	// 3. Rebuild attempts table if its trigger_kind CHECK predates 'child_result', dynamically
	//    preserving ALL explicit indexes and triggers attached to attempts.
	if needsAttemptsRebuild {
		colRows, err := tx.QueryContext(ctx, `PRAGMA table_info(attempts)`)
		if err != nil {
			return err
		}
		var cols []string
		for colRows.Next() {
			var cid, notNull, pk int
			var name, colType string
			var dflt sql.NullString
			if err := colRows.Scan(&cid, &name, &colType, &notNull, &dflt, &pk); err != nil {
				colRows.Close()
				return err
			}
			cols = append(cols, quoteSQLiteIdent(name))
		}
		if err := colRows.Err(); err != nil {
			colRows.Close()
			return err
		}
		colRows.Close()

		depRows, err := tx.QueryContext(ctx, `
			SELECT name, sql FROM sqlite_master
			WHERE tbl_name = 'attempts' AND type IN ('index', 'trigger') AND sql IS NOT NULL
			ORDER BY CASE type WHEN 'index' THEN 0 ELSE 1 END, name ASC
		`)
		if err != nil {
			return fmt.Errorf("inspect attempts indexes/triggers: %w", err)
		}
		var existingDepSQLs []string
		existingDepNames := map[string]bool{}
		for depRows.Next() {
			var depName, depSQL string
			if err := depRows.Scan(&depName, &depSQL); err != nil {
				depRows.Close()
				return err
			}
			existingDepNames[strings.ToLower(depName)] = true
			existingDepSQLs = append(existingDepSQLs, depSQL)
		}
		if err := depRows.Err(); err != nil {
			depRows.Close()
			return err
		}
		depRows.Close()

		if len(cols) > 0 {
			rebuiltDDL := fmt.Sprintf(`
CREATE TABLE attempts_v7_rebuild (
  attempt_id          TEXT PRIMARY KEY,
  task_id             TEXT NOT NULL,
  project_id          TEXT NOT NULL,
  attempt_no          INTEGER NOT NULL,
  machine_id          TEXT NOT NULL REFERENCES machines(machine_id),
  adapter             TEXT NOT NULL CHECK (length(trim(adapter)) > 0),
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
  started_at          INTEGER NOT NULL,
  finished_at         INTEGER,
  runner_instance_id  TEXT,
  cancel_requested    INTEGER NOT NULL DEFAULT 0,
  cancel_reason_kind  TEXT,
  steer_input_id      TEXT,
  desired_config_json TEXT,
  required_resources_json TEXT,
  anchor_json         TEXT,
  part_id             TEXT,
  location_id         TEXT,
  isolation           TEXT,
  folder_changes_json TEXT,
  prompt_dispatched   INTEGER NOT NULL DEFAULT 0,
  wave2_settled       INTEGER NOT NULL DEFAULT 1,
  hebi8_inbox_ack_json TEXT NOT NULL DEFAULT '',
  dispatched_decision_seq INTEGER NOT NULL DEFAULT 0,
  dispatched_at       INTEGER NOT NULL DEFAULT 0,
  runner_received_at  INTEGER NOT NULL DEFAULT 0,
  last_renewed_at     INTEGER NOT NULL DEFAULT 0,
  pending_outbox_at   INTEGER NOT NULL DEFAULT 0,
  reconciled_at       INTEGER NOT NULL DEFAULT 0,
  execution_disposition TEXT NOT NULL DEFAULT '',
  late_terminal_state TEXT NOT NULL DEFAULT '',
  late_completed_at   INTEGER NOT NULL DEFAULT 0,
  session_reset_reason TEXT NOT NULL DEFAULT '',
  turn_presence_mode  TEXT NOT NULL DEFAULT '',
  FOREIGN KEY (task_id, project_id) REFERENCES tasks(task_id, project_id),
  UNIQUE (task_id, attempt_no),
  UNIQUE (attempt_id, task_id, project_id)
);
`,
				protocol.SQLInClause(protocol.AllTriggerKinds),
				protocol.SQLInClause(protocol.AllDeployPhases),
				protocol.SQLInClause(protocol.AllAttemptStates),
				protocol.SQLInClause(protocol.AllResumeStates),
				protocol.SQLInClause(protocol.AllCompletionSources),
			)
			if _, err := tx.ExecContext(ctx, `DROP TABLE IF EXISTS attempts_v7_rebuild`); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, rebuiltDDL); err != nil {
				return fmt.Errorf("create attempts_v7_rebuild table: %w", err)
			}
			colList := strings.Join(cols, ", ")
			if _, err := tx.ExecContext(ctx, fmt.Sprintf(`INSERT INTO attempts_v7_rebuild (%s) SELECT %s FROM attempts`, colList, colList)); err != nil {
				return fmt.Errorf("copy attempts rows: %w", err)
			}
			if _, err := tx.ExecContext(ctx, `DROP TABLE attempts`); err != nil {
				return fmt.Errorf("drop legacy attempts table: %w", err)
			}
			if _, err := tx.ExecContext(ctx, `ALTER TABLE attempts_v7_rebuild RENAME TO attempts`); err != nil {
				return fmt.Errorf("rename attempts_v7_rebuild to attempts: %w", err)
			}
			// Restore every dynamically discovered index & trigger first.
			for _, depSQL := range existingDepSQLs {
				if _, err := tx.ExecContext(ctx, depSQL); err != nil {
					return fmt.Errorf("recreate attempts index/trigger: %w", err)
				}
			}
			// Ensure canonical attempts indexes also exist (IF NOT EXISTS).
			canonicalIndexes := fmt.Sprintf(`
CREATE UNIQUE INDEX IF NOT EXISTS idx_attempts_one_active_per_task
  ON attempts(task_id) WHERE state IN (%s);
CREATE UNIQUE INDEX IF NOT EXISTS idx_attempts_one_active_per_session
  ON attempts(wb_session_id) WHERE wb_session_id IS NOT NULL AND state IN (%s);
CREATE UNIQUE INDEX IF NOT EXISTS idx_attempts_one_running_deploy_per_env
  ON attempts(target_env) WHERE adapter = 'ssh_deploy' AND target_env IS NOT NULL AND state IN (%s);
CREATE INDEX IF NOT EXISTS idx_attempts_machine_active
  ON attempts(machine_id, state) WHERE state IN (%s);
`,
				protocol.SQLInClause(protocol.ActiveAttemptStates),
				protocol.SQLInClause(protocol.ActiveAttemptStates),
				protocol.SQLInClause(protocol.ActiveDeployAttemptStates),
				protocol.SQLInClause(protocol.ActiveAttemptStates),
			)
			if _, err := tx.ExecContext(ctx, canonicalIndexes); err != nil {
				return fmt.Errorf("ensure canonical attempts indexes: %w", err)
			}
		}
	}

	if hook := getV7MigrationBeforeCommitHook(); hook != nil {
		if err := hook(ctx, tx); err != nil {
			return err
		}
	}

	// 4. Verify zero NEW foreign key violations were introduced INSIDE the transaction BEFORE committing or recording version 7.
	if err := verifyNoNewForeignKeyViolationsTx(ctx, tx, preFKViolations, "v7"); err != nil {
		return err
	}

	if hasV7 == 0 {
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO schema_migrations (version, applied_at) VALUES (7, ?)`, now); err != nil {
			return fmt.Errorf("record schema migration v7: %w", err)
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit v7 migration: %w", err)
	}
	if err := restoreConnPragmasStrict(conn); err != nil {
		return err
	}
	pragmasRestored = true
	return nil
}

func quoteSQLiteIdent(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

// rewriteCreateTableName parses the leading `CREATE [TEMP|TEMPORARY] TABLE [IF NOT EXISTS] <ident>`
// clause using SQLite's identifier quoting rules ("...", `...`, [...], or bare ident) and replaces
// ONLY the table name token cleanly with quoteSQLiteIdent(newName).
func rewriteCreateTableName(ddl, expectedTableName, newTableName string) (string, error) {
	n := len(ddl)
	i := 0
	skipWS := func() {
		for i < n && (ddl[i] == ' ' || ddl[i] == '\t' || ddl[i] == '\r' || ddl[i] == '\n') {
			i++
		}
	}
	matchKeyword := func(kw string) bool {
		skipWS()
		end := i + len(kw)
		if end > n {
			return false
		}
		if !strings.EqualFold(ddl[i:end], kw) {
			return false
		}
		if end < n {
			c := ddl[end]
			if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' {
				return false
			}
		}
		i = end
		return true
	}

	if !matchKeyword("CREATE") {
		return "", fmt.Errorf("DDL does not start with CREATE")
	}
	_ = matchKeyword("TEMP") || matchKeyword("TEMPORARY")
	if !matchKeyword("TABLE") {
		return "", fmt.Errorf("DDL missing TABLE keyword")
	}
	if matchKeyword("IF") {
		if !matchKeyword("NOT") || !matchKeyword("EXISTS") {
			return "", fmt.Errorf("malformed IF NOT EXISTS in DDL")
		}
	}
	skipWS()
	if i >= n {
		return "", fmt.Errorf("unexpected end of DDL before table name")
	}

	identStart := i
	var parsed string
	switch ddl[i] {
	case '"', '`':
		quote := ddl[i]
		i++
		var sb strings.Builder
		closed := false
		for i < n {
			if ddl[i] == quote {
				if i+1 < n && ddl[i+1] == quote {
					sb.WriteByte(quote)
					i += 2
					continue
				}
				i++
				closed = true
				break
			}
			sb.WriteByte(ddl[i])
			i++
		}
		if !closed {
			return "", fmt.Errorf("unterminated quoted table identifier in DDL")
		}
		parsed = sb.String()
	case '[':
		i++
		start := i
		for i < n && ddl[i] != ']' {
			i++
		}
		if i >= n {
			return "", fmt.Errorf("unterminated bracketed table identifier in DDL")
		}
		parsed = ddl[start:i]
		i++
	default:
		start := i
		for i < n {
			c := ddl[i]
			if c == ' ' || c == '\t' || c == '\r' || c == '\n' || c == '(' {
				break
			}
			i++
		}
		parsed = ddl[start:i]
	}
	identEnd := i
	if !strings.EqualFold(parsed, expectedTableName) {
		return "", fmt.Errorf("DDL table identifier %q does not match expected %q", parsed, expectedTableName)
	}
	return ddl[:identStart] + quoteSQLiteIdent(newTableName) + ddl[identEnd:], nil
}

// repairDanglingAttemptForeignKeys idempotently repairs databases whose referencing tables
// (task_pending_inputs, deliveries, annotations, approvals) had their foreign keys rewritten
// to dropped temporary table names ("attempts_legacy_v6" / "attempts_bak") by SQLite 3.26+
// when `ALTER TABLE attempts RENAME TO ...` ran without `PRAGMA legacy_alter_table = ON`.
func repairDanglingAttemptForeignKeys(ctx context.Context, db *sql.DB, absPath string) (retErr error) {
	type corruptedTable struct {
		name            string
		repairCreateSQL string
		cols            []string
		depSQLs         []string
	}

	rows, err := db.QueryContext(ctx, `
		SELECT name, sql FROM sqlite_master
		WHERE type = 'table' AND sql IS NOT NULL
		  AND (sql LIKE '%attempts_legacy_v6%' OR sql LIKE '%attempts_bak%')
		ORDER BY name ASC
	`)
	if err != nil {
		return fmt.Errorf("scan dangling attempt foreign keys: %w", err)
	}
	var rawTables []struct{ name, ddl string }
	for rows.Next() {
		var name, ddl string
		if err := rows.Scan(&name, &ddl); err != nil {
			rows.Close()
			return err
		}
		rawTables = append(rawTables, struct{ name, ddl string }{name: name, ddl: ddl})
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	if len(rawTables) == 0 {
		return nil
	}

	// Take a consistent one-time hot backup before modifying live tables.
	if absPath != "" && absPath != ":memory:" {
		bakPath := absPath + ".pre-fk-repair.bak"
		if _, statErr := os.Stat(bakPath); os.IsNotExist(statErr) {
			tmpPath := fmt.Sprintf("%s.tmp.%d", bakPath, time.Now().UnixNano())
			_ = os.Remove(tmpPath)
			escaped := fmt.Sprintf("'%s'", replaceAllSingleQuotes(filepath.ToSlash(tmpPath)))
			if _, err := db.ExecContext(ctx, "VACUUM INTO "+escaped); err != nil {
				_ = os.Remove(tmpPath)
				return fmt.Errorf("vacuum pre-fk-repair backup: %w", err)
			}
			if err := os.Rename(tmpPath, bakPath); err != nil {
				_ = os.Remove(tmpPath)
				return fmt.Errorf("finalize pre-fk-repair backup: %w", err)
			}
		}
	}

	replacer := strings.NewReplacer(
		`"attempts_legacy_v6"`, "attempts",
		`attempts_legacy_v6`, "attempts",
		`"attempts_bak"`, "attempts",
		`attempts_bak`, "attempts",
	)

	tables := make([]corruptedTable, 0, len(rawTables))
	for _, rt := range rawTables {
		colRows, err := db.QueryContext(ctx, fmt.Sprintf(`PRAGMA table_info(%s)`, quoteSQLiteIdent(rt.name)))
		if err != nil {
			return fmt.Errorf("inspect columns for %s: %w", rt.name, err)
		}
		var cols []string
		for colRows.Next() {
			var cid, notNull, pk int
			var colName, colType string
			var dflt sql.NullString
			if err := colRows.Scan(&cid, &colName, &colType, &notNull, &dflt, &pk); err != nil {
				colRows.Close()
				return err
			}
			cols = append(cols, quoteSQLiteIdent(colName))
		}
		if err := colRows.Err(); err != nil {
			colRows.Close()
			return err
		}
		colRows.Close()
		if len(cols) == 0 {
			continue
		}

		depRows, err := db.QueryContext(ctx, `
			SELECT sql FROM sqlite_master
			WHERE tbl_name = ? AND type IN ('index', 'trigger') AND sql IS NOT NULL
			ORDER BY CASE type WHEN 'index' THEN 0 ELSE 1 END, name ASC
		`, rt.name)
		if err != nil {
			return fmt.Errorf("inspect indexes/triggers for %s: %w", rt.name, err)
		}
		var depSQLs []string
		for depRows.Next() {
			var depSQL string
			if err := depRows.Scan(&depSQL); err != nil {
				depRows.Close()
				return err
			}
			depSQLs = append(depSQLs, replacer.Replace(depSQL))
		}
		if err := depRows.Err(); err != nil {
			depRows.Close()
			return err
		}
		depRows.Close()

		fixedDDL := replacer.Replace(rt.ddl)
		tmpName := rt.name + "__fk_repair"
		repairCreateSQL, err := rewriteCreateTableName(fixedDDL, rt.name, tmpName)
		if err != nil {
			return fmt.Errorf("rewrite CREATE TABLE statement for %s: %w", rt.name, err)
		}

		tables = append(tables, corruptedTable{
			name:            rt.name,
			repairCreateSQL: repairCreateSQL,
			cols:            cols,
			depSQLs:         depSQLs,
		})
	}

	conn, err := db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("acquire dedicated sqlite conn for fk repair: %w", err)
	}
	defer conn.Close()

	if _, err := conn.ExecContext(ctx, `PRAGMA foreign_keys = OFF; PRAGMA legacy_alter_table = ON;`); err != nil {
		return fmt.Errorf("disable foreign_keys for fk repair: %w", err)
	}
	pragmasRestored := false
	defer func() {
		if !pragmasRestored {
			if rErr := restoreConnPragmasStrict(conn); rErr != nil && retErr == nil {
				retErr = rErr
			}
		}
	}()

	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	for _, tbl := range tables {
		tmpName := tbl.name + "__fk_repair"
		tmpIdent := quoteSQLiteIdent(tmpName)
		tblIdent := quoteSQLiteIdent(tbl.name)
		colList := strings.Join(tbl.cols, ", ")
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`DROP TABLE IF EXISTS %s`, tmpIdent)); err != nil {
			return fmt.Errorf("cleanup temp repair table %s: %w", tmpName, err)
		}
		if _, err := tx.ExecContext(ctx, tbl.repairCreateSQL); err != nil {
			return fmt.Errorf("create repair table %s: %w", tmpName, err)
		}
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`INSERT INTO %s (%s) SELECT %s FROM %s`, tmpIdent, colList, colList, tblIdent)); err != nil {
			return fmt.Errorf("copy rows during fk repair of %s: %w", tbl.name, err)
		}
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`DROP TABLE %s`, tblIdent)); err != nil {
			return fmt.Errorf("drop corrupted table %s: %w", tbl.name, err)
		}
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`ALTER TABLE %s RENAME TO %s`, tmpIdent, tblIdent)); err != nil {
			return fmt.Errorf("rename repaired table %s: %w", tbl.name, err)
		}
		for _, depSQL := range tbl.depSQLs {
			if _, err := tx.ExecContext(ctx, depSQL); err != nil {
				return fmt.Errorf("recreate index/trigger on %s: %w", tbl.name, err)
			}
		}
	}

	var remaining int
	if err := tx.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM sqlite_master
		WHERE type = 'table' AND sql IS NOT NULL
		  AND (sql LIKE '%attempts_legacy_v6%' OR sql LIKE '%attempts_bak%')
	`).Scan(&remaining); err != nil {
		return err
	}
	if remaining > 0 {
		return fmt.Errorf("fk repair incomplete: %d tables still reference legacy attempts", remaining)
	}
	if err := verifyForeignKeyIntegrityTx(ctx, tx); err != nil {
		return err
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit fk repair: %w", err)
	}
	if err := restoreConnPragmasStrict(conn); err != nil {
		return err
	}
	pragmasRestored = true
	return nil
}

func verifyForeignKeyIntegrityTx(ctx context.Context, tx *sql.Tx) error {
	rows, err := tx.QueryContext(ctx, `PRAGMA foreign_key_check`)
	if err != nil {
		return fmt.Errorf("foreign_key_check: %w", err)
	}
	defer rows.Close()
	if rows.Next() {
		var tbl, parent string
		var rowid sql.NullInt64
		var fkid int
		_ = rows.Scan(&tbl, &rowid, &parent, &fkid)
		return fmt.Errorf("foreign key integrity violation on table %s (rowid=%d -> parent=%s)", tbl, rowid.Int64, parent)
	}
	return rows.Err()
}
