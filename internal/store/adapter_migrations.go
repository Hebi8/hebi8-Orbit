package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

type v8AdapterTableTarget struct {
	table string
	col   string
}

var v8AdapterTargets = []v8AdapterTableTarget{
	{table: "tasks", col: "preferred_adapter"},
	{table: "agent_sessions", col: "adapter"},
	{table: "attempts", col: "adapter"},
	{table: "machine_agent_settings", col: "adapter"},
}

func isSQLIdentChar(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_'
}

func skipSQLWhitespace(s string, i int) int {
	for i < len(s) && (s[i] == ' ' || s[i] == '\t' || s[i] == '\r' || s[i] == '\n') {
		i++
	}
	return i
}

// skipSQLQuotedOrComment advances past a SQL literal, quoted identifier, or comment starting at i.
func skipSQLQuotedOrComment(s string, i int) (int, bool) {
	n := len(s)
	if i >= n {
		return i, false
	}
	switch s[i] {
	case '\'', '"', '`':
		quote := s[i]
		i++
		for i < n {
			if s[i] == quote {
				if i+1 < n && s[i+1] == quote {
					i += 2
					continue
				}
				return i + 1, true
			}
			i++
		}
		return n, true
	case '[':
		i++
		for i < n && s[i] != ']' {
			i++
		}
		if i < n {
			return i + 1, true
		}
		return n, true
	case '-':
		if i+1 < n && s[i+1] == '-' {
			i += 2
			for i < n && s[i] != '\n' {
				i++
			}
			return i, true
		}
	case '/':
		if i+1 < n && s[i+1] == '*' {
			i += 2
			for i+1 < n && !(s[i] == '*' && s[i+1] == '/') {
				i++
			}
			if i+1 < n {
				return i + 2, true
			}
			return n, true
		}
	}
	return i, false
}

// findMatchingSQLParen returns the index of the ')' matching the '(' at openIdx, or -1 if unmatched.
func findMatchingSQLParen(s string, openIdx int) int {
	if openIdx >= len(s) || s[openIdx] != '(' {
		return -1
	}
	depth := 0
	for i := openIdx; i < len(s); {
		if next, skipped := skipSQLQuotedOrComment(s, i); skipped {
			i = next
			continue
		}
		switch s[i] {
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return i
			}
		}
		i++
	}
	return -1
}

// parseSQLIdentifierAt parses a bare or quoted SQLite identifier starting at i.
func parseSQLIdentifierAt(s string, i int) (ident string, next int, ok bool) {
	n := len(s)
	i = skipSQLWhitespace(s, i)
	if i >= n {
		return "", i, false
	}
	switch s[i] {
	case '"', '`':
		q := s[i]
		i++
		var sb strings.Builder
		for i < n {
			if s[i] == q {
				if i+1 < n && s[i+1] == q {
					sb.WriteByte(q)
					i += 2
					continue
				}
				return sb.String(), i + 1, true
			}
			sb.WriteByte(s[i])
			i++
		}
		return "", n, false
	case '[':
		i++
		start := i
		for i < n && s[i] != ']' {
			i++
		}
		if i >= n {
			return "", n, false
		}
		return s[start:i], i + 1, true
	default:
		start := i
		for i < n && isSQLIdentChar(s[i]) {
			i++
		}
		if i == start {
			return "", i, false
		}
		return s[start:i], i, true
	}
}

// isColumnInCheckExpr reports whether expr (inside CHECK (...)) has the exact form `<colName> IN (...)`.
func isColumnInCheckExpr(expr, colName string) bool {
	s := strings.TrimSpace(expr)
	for strings.HasPrefix(s, "(") && findMatchingSQLParen(s, 0) == len(s)-1 {
		s = strings.TrimSpace(s[1 : len(s)-1])
	}
	ident, pos, ok := parseSQLIdentifierAt(s, 0)
	if !ok || !strings.EqualFold(ident, colName) {
		return false
	}
	pos = skipSQLWhitespace(s, pos)
	if pos+2 > len(s) || !strings.EqualFold(s[pos:pos+2], "IN") {
		return false
	}
	if pos+2 < len(s) && isSQLIdentChar(s[pos+2]) {
		return false
	}
	pos = skipSQLWhitespace(s, pos+2)
	if pos >= len(s) || s[pos] != '(' {
		return false
	}
	closeIdx := findMatchingSQLParen(s, pos)
	if closeIdx < 0 {
		return false
	}
	rest := strings.TrimSpace(s[closeIdx+1:])
	return rest == ""
}

// unbindAdapterCheckInDDL replaces any legacy `CHECK (<colName> IN (...))` constraint
// inside a CREATE TABLE DDL with `CHECK (length(trim(<colName>)) > 0)`.
func unbindAdapterCheckInDDL(ddl, colName string) (string, bool, error) {
	var out strings.Builder
	out.Grow(len(ddl))
	last := 0
	changed := false
	n := len(ddl)

	for i := 0; i < n; {
		if next, skipped := skipSQLQuotedOrComment(ddl, i); skipped {
			i = next
			continue
		}
		if i+5 <= n && strings.EqualFold(ddl[i:i+5], "CHECK") &&
			(i == 0 || !isSQLIdentChar(ddl[i-1])) &&
			(i+5 == n || !isSQLIdentChar(ddl[i+5])) {
			openIdx := skipSQLWhitespace(ddl, i+5)
			if openIdx < n && ddl[openIdx] == '(' {
				closeIdx := findMatchingSQLParen(ddl, openIdx)
				if closeIdx < 0 {
					return "", false, fmt.Errorf("unterminated CHECK(...) in DDL for column %s", colName)
				}
				inner := ddl[openIdx+1 : closeIdx]
				if isColumnInCheckExpr(inner, colName) {
					out.WriteString(ddl[last:i])
					out.WriteString("CHECK (length(trim(")
					out.WriteString(colName)
					out.WriteString(")) > 0)")
					last = closeIdx + 1
					i = closeIdx + 1
					changed = true
					continue
				}
			}
		}
		i++
	}
	if !changed {
		return ddl, false, nil
	}
	out.WriteString(ddl[last:])
	return out.String(), true, nil
}

func hasLegacyAdapterCheck(ddl, colName string) bool {
	_, changed, err := unbindAdapterCheckInDDL(ddl, colName)
	return err == nil && changed
}

func dbNeedsV8Migration(ctx context.Context, db *sql.DB) (bool, error) {
	var hasV8 int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations WHERE version = 8`).Scan(&hasV8); err != nil {
		return false, err
	}
	if hasV8 == 0 {
		return true, nil
	}
	for _, t := range v8AdapterTargets {
		var createSQL sql.NullString
		err := db.QueryRowContext(ctx, `SELECT sql FROM sqlite_master WHERE type = 'table' AND name = ?`, t.table).Scan(&createSQL)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return false, err
		}
		if createSQL.Valid && hasLegacyAdapterCheck(createSQL.String, t.col) {
			return true, nil
		}
	}
	// Verify machine_agent_settings has main_cli_bin and env_json when the table exists.
	var masExists int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'machine_agent_settings'`).Scan(&masExists); err != nil {
		return false, err
	}
	if masExists > 0 {
		cols, err := tableColumnNames(ctx, db, "machine_agent_settings")
		if err != nil {
			return false, err
		}
		hasMainCLI, hasEnv := false, false
		for _, c := range cols {
			if c == "main_cli_bin" {
				hasMainCLI = true
			}
			if c == "env_json" {
				hasEnv = true
			}
		}
		if !hasMainCLI || !hasEnv {
			return true, nil
		}
	}
	return false, nil
}

// backupBeforeV8Migration takes a consistent VACUUM INTO hot backup once before applying v8
// on an existing on-disk database (schema_migrations exists and v8 has not yet completed
// or any adapter table still holds a legacy IN (...) CHECK constraint).
func backupBeforeV8Migration(ctx context.Context, db *sql.DB, absPath string) error {
	if absPath == "" || absPath == ":memory:" {
		return nil
	}
	var tableExists int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='schema_migrations'`).Scan(&tableExists); err != nil {
		return fmt.Errorf("check schema_migrations table: %w", err)
	}
	if tableExists == 0 {
		return nil
	}
	needs, err := dbNeedsV8Migration(ctx, db)
	if err != nil {
		return fmt.Errorf("check v8 migration status: %w", err)
	}
	if !needs {
		return nil
	}
	bakPath := absPath + ".pre-v8.bak"
	if _, err := os.Stat(bakPath); err == nil {
		return nil
	}
	tmpPath := fmt.Sprintf("%s.tmp.%d", bakPath, time.Now().UnixNano())
	_ = os.Remove(tmpPath)
	escaped := fmt.Sprintf("'%s'", replaceAllSingleQuotes(filepath.ToSlash(tmpPath)))
	if _, err := db.ExecContext(ctx, "VACUUM INTO "+escaped); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("vacuum pre-v8 backup: %w", err)
	}
	if err := os.Rename(tmpPath, bakPath); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("finalize pre-v8 backup: %w", err)
	}
	return nil
}

func canonicalIndexesForV8Table(table string) string {
	switch table {
	case "tasks":
		return `
CREATE INDEX IF NOT EXISTS idx_tasks_project_state ON tasks(project_id, state, updated_at DESC);
CREATE INDEX IF NOT EXISTS idx_tasks_parent ON tasks(parent_task_id) WHERE parent_task_id IS NOT NULL;
`
	case "agent_sessions":
		return `
CREATE INDEX IF NOT EXISTS idx_agent_sessions_task ON agent_sessions(task_id, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_agent_sessions_machine_live ON agent_sessions(machine_id, runtime_state);
`
	case "attempts":
		return fmt.Sprintf(`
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
		) + postV7AttemptsIndexes
	default:
		return ""
	}
}

type fkViolationBucket struct {
	table  string
	parent string
	fkid   int
}

type fkViolationSample struct {
	count int
	rowid int64
}

func snapshotForeignKeyViolationsQueryTx(ctx context.Context, tx *sql.Tx, query string) (map[fkViolationBucket]fkViolationSample, error) {
	rows, err := tx.QueryContext(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("foreign_key_check: %w", err)
	}
	defer rows.Close()
	out := make(map[fkViolationBucket]fkViolationSample)
	for rows.Next() {
		var tbl, parent string
		var rowid sql.NullInt64
		var fkid int
		if err := rows.Scan(&tbl, &rowid, &parent, &fkid); err != nil {
			return nil, fmt.Errorf("scan foreign_key_check: %w", err)
		}
		key := fkViolationBucket{table: tbl, parent: parent, fkid: fkid}
		cur := out[key]
		if cur.count == 0 {
			cur.rowid = rowid.Int64
		}
		cur.count++
		out[key] = cur
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate foreign_key_check: %w", err)
	}
	return out, nil
}

// applyMigrationV8AdapterUnbind atomically adds machine_agent_settings.{main_cli_bin,env_json}
// and unbinds hardcoded adapter IN (...) CHECK constraints on tasks, agent_sessions, attempts,
// and machine_agent_settings to `length(trim(...)) > 0` while preserving all existing columns,
// rows, primary/composite foreign keys, indexes, and triggers.
func snapshotForeignKeyViolationsTx(ctx context.Context, tx *sql.Tx) (map[fkViolationBucket]fkViolationSample, error) {
	return snapshotForeignKeyViolationsQueryTx(ctx, tx, `PRAGMA foreign_key_check`)
}

// snapshotPreV7ForeignKeyViolationsTx captures pre-existing FK anomalies before v7 rebuilds attempts.
// On pre-v7 schemas where attempts lacks UNIQUE(attempt_id, task_id, project_id), full-DB foreign_key_check
// reports a schema-level "foreign key mismatch" from approvals -> attempts; falling back to
// PRAGMA foreign_key_check(attempts) still snapshots attempts' outgoing FKs while post-rebuild runs full-DB check.
func snapshotPreV7ForeignKeyViolationsTx(ctx context.Context, tx *sql.Tx) (map[fkViolationBucket]fkViolationSample, error) {
	snap, err := snapshotForeignKeyViolationsTx(ctx, tx)
	if err != nil && strings.Contains(strings.ToLower(err.Error()), "foreign key mismatch") {
		return snapshotForeignKeyViolationsQueryTx(ctx, tx, `PRAGMA foreign_key_check(attempts)`)
	}
	return snap, err
}

func verifyNoNewForeignKeyViolationsTx(ctx context.Context, tx *sql.Tx, pre map[fkViolationBucket]fkViolationSample, label string) error {
	post, err := snapshotForeignKeyViolationsTx(ctx, tx)
	if err != nil {
		return err
	}
	for key, postSample := range post {
		preCnt := pre[key].count
		if postSample.count > preCnt {
			return fmt.Errorf(
				"foreign key integrity violation introduced by %s migration on table %s (rowid=%d -> parent=%s, count %d > pre-%s %d)",
				label, key.table, postSample.rowid, key.parent, postSample.count, label, preCnt,
			)
		}
	}
	return nil
}

func applyMigrationV8AdapterUnbind(ctx context.Context, db *sql.DB) (retErr error) {
	needs, err := dbNeedsV8Migration(ctx, db)
	if err != nil {
		return err
	}
	if !needs {
		return nil
	}

	conn, err := db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("acquire dedicated sqlite conn for v8 migration: %w", err)
	}
	defer conn.Close()

	if _, err := conn.ExecContext(ctx, `PRAGMA foreign_keys = OFF; PRAGMA legacy_alter_table = ON;`); err != nil {
		return fmt.Errorf("set v8 migration pragmas on dedicated conn: %w", err)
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

	// Snapshot pre-existing historical FK anomalies (e.g. legacy deleted machine rows prior to
	// tombstoned RemoveMachine) so v8 enforces zero NEW FK violations without bricking real DBs.
	preFKViolations, err := snapshotForeignKeyViolationsTx(ctx, tx)
	if err != nil {
		return err
	}

	// 1. Ensure machine_agent_settings carries main_cli_bin and env_json before optional rebuild.
	var masExists int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'machine_agent_settings'`).Scan(&masExists); err != nil {
		return err
	}
	if masExists > 0 {
		if err := ensureColumnTx(ctx, tx, "machine_agent_settings", "main_cli_bin", "TEXT"); err != nil {
			return err
		}
		if err := ensureColumnTx(ctx, tx, "machine_agent_settings", "env_json", "TEXT"); err != nil {
			return err
		}
	}

	// 2. Rebuild any of the 4 adapter tables whose DDL still enforces an enum IN (...) CHECK.
	for _, target := range v8AdapterTargets {
		var createSQL sql.NullString
		err := tx.QueryRowContext(ctx, `SELECT sql FROM sqlite_master WHERE type = 'table' AND name = ?`, target.table).Scan(&createSQL)
		if errors.Is(err, sql.ErrNoRows) || !createSQL.Valid {
			continue
		}
		if err != nil {
			return fmt.Errorf("inspect %s ddl: %w", target.table, err)
		}
		unboundDDL, changed, err := unbindAdapterCheckInDDL(createSQL.String, target.col)
		if err != nil {
			return fmt.Errorf("unbind %s.%s check: %w", target.table, target.col, err)
		}
		if !changed {
			continue
		}

		tmpName := target.table + "_v8_rebuild"
		rebuildCreateSQL, err := rewriteCreateTableName(unboundDDL, target.table, tmpName)
		if err != nil {
			return fmt.Errorf("rewrite %s create ddl for v8 rebuild: %w", target.table, err)
		}

		colRows, err := tx.QueryContext(ctx, fmt.Sprintf(`PRAGMA table_info(%s)`, quoteSQLiteIdent(target.table)))
		if err != nil {
			return fmt.Errorf("inspect columns for %s: %w", target.table, err)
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
		if len(cols) == 0 {
			continue
		}

		depRows, err := tx.QueryContext(ctx, `
			SELECT sql FROM sqlite_master
			WHERE tbl_name = ? AND type IN ('index', 'trigger') AND sql IS NOT NULL
			ORDER BY CASE type WHEN 'index' THEN 0 ELSE 1 END, name ASC
		`, target.table)
		if err != nil {
			return fmt.Errorf("inspect %s indexes/triggers: %w", target.table, err)
		}
		var depSQLs []string
		for depRows.Next() {
			var depSQL string
			if err := depRows.Scan(&depSQL); err != nil {
				depRows.Close()
				return err
			}
			depSQLs = append(depSQLs, depSQL)
		}
		if err := depRows.Err(); err != nil {
			depRows.Close()
			return err
		}
		depRows.Close()

		tmpIdent := quoteSQLiteIdent(tmpName)
		tblIdent := quoteSQLiteIdent(target.table)
		colList := strings.Join(cols, ", ")

		var preRowCount int
		if err := tx.QueryRowContext(ctx, fmt.Sprintf(`SELECT COUNT(*) FROM %s`, tblIdent)).Scan(&preRowCount); err != nil {
			return fmt.Errorf("count rows in %s before v8 rebuild: %w", target.table, err)
		}
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`DROP TABLE IF EXISTS %s`, tmpIdent)); err != nil {
			return fmt.Errorf("drop stale %s: %w", tmpName, err)
		}
		if _, err := tx.ExecContext(ctx, rebuildCreateSQL); err != nil {
			return fmt.Errorf("create %s: %w", tmpName, err)
		}
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`INSERT INTO %s (%s) SELECT %s FROM %s`, tmpIdent, colList, colList, tblIdent)); err != nil {
			return fmt.Errorf("copy rows into %s: %w", tmpName, err)
		}
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`DROP TABLE %s`, tblIdent)); err != nil {
			return fmt.Errorf("drop legacy %s: %w", target.table, err)
		}
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`ALTER TABLE %s RENAME TO %s`, tmpIdent, tblIdent)); err != nil {
			return fmt.Errorf("rename %s to %s: %w", tmpName, target.table, err)
		}
		var postRowCount int
		if err := tx.QueryRowContext(ctx, fmt.Sprintf(`SELECT COUNT(*) FROM %s`, tblIdent)).Scan(&postRowCount); err != nil {
			return fmt.Errorf("count rows in %s after v8 rebuild: %w", target.table, err)
		}
		if postRowCount != preRowCount {
			return fmt.Errorf("v8 rebuild row-count mismatch on %s: got %d, want %d", target.table, postRowCount, preRowCount)
		}
		for _, depSQL := range depSQLs {
			if _, err := tx.ExecContext(ctx, depSQL); err != nil {
				return fmt.Errorf("recreate %s index/trigger: %w", target.table, err)
			}
		}
		if canonIdx := canonicalIndexesForV8Table(target.table); canonIdx != "" {
			if _, err := tx.ExecContext(ctx, canonIdx); err != nil {
				return fmt.Errorf("ensure canonical indexes on %s: %w", target.table, err)
			}
		}
	}

	// Guard against accidental foreign key rewrites to temporary rebuild table names.
	var danglingRefs int
	if err := tx.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM sqlite_master
		WHERE type = 'table' AND sql IS NOT NULL AND sql LIKE '%_v8_rebuild%'
	`).Scan(&danglingRefs); err != nil {
		return err
	}
	if danglingRefs > 0 {
		return fmt.Errorf("v8 migration integrity check failed: %d table(s) reference _v8_rebuild", danglingRefs)
	}

	// Verify zero NEW foreign key violations were introduced INSIDE the transaction BEFORE recording v8.
	if err := verifyNoNewForeignKeyViolationsTx(ctx, tx, preFKViolations, "v8"); err != nil {
		return err
	}

	now := time.Now().UnixMilli()
	if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO schema_migrations (version, applied_at) VALUES (8, ?)`, now); err != nil {
		return fmt.Errorf("record schema migration v8: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit v8 migration: %w", err)
	}
	if err := restoreConnPragmasStrict(conn); err != nil {
		return err
	}
	pragmasRestored = true
	return nil
}
