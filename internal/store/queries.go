package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

// SyncRegistry synchronizes static projects.yaml and machines.yaml into SQLite
// inside a single BEGIN IMMEDIATE write transaction.
func (s *Store) SyncRegistry(ctx context.Context, dataDir string, projects protocol.ProjectsConfig, machines protocol.MachinesConfig) error {
	now := time.Now().UnixMilli()
	return s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		removedSet, err := loadRemovedMachinesSetTx(ctx, tx)
		if err != nil {
			return err
		}
		activePairedSet, err := loadActiveRegistryMachinesSetTx(ctx, tx)
		if err != nil {
			return err
		}
		for machineID, m := range machines.Machines {
			if removedSet[machineID] || activePairedSet[machineID] {
				continue
			}
			caps := m.Capabilities
			if caps == nil {
				caps = []string{}
			}
			capsJSON, err := json.Marshal(caps)
			if err != nil {
				return err
			}
			// Only advertise Phase 1 implemented session adapters statically until a Runner reports live adapters.
			adapters := []protocol.Adapter{}
			for name := range m.Adapters {
				a := protocol.Adapter(name)
				if protocol.IsSessionAdapterImplemented(a) {
					adapters = append(adapters, a)
				}
			}
			sort.Slice(adapters, func(i, j int) bool { return adapters[i] < adapters[j] })
			adaptersJSON, err := json.Marshal(adapters)
			if err != nil {
				return err
			}
			initialStatus := protocol.MachineOffline
			if m.Transport == protocol.TransportLocalWS || m.Transport == protocol.TransportSSHOutbound {
				initialStatus = protocol.MachineOnline
			}
			_, err = tx.ExecContext(ctx, `
				INSERT INTO machines (machine_id, transport_mode, status, capabilities_json, adapters_json, resources_json, last_seen_at, updated_at)
				VALUES (?, ?, ?, ?, ?, '{}', ?, ?)
				ON CONFLICT(machine_id) DO UPDATE SET
					transport_mode = excluded.transport_mode,
					capabilities_json = excluded.capabilities_json,
					adapters_json = CASE WHEN machines.runner_version IS NULL THEN excluded.adapters_json ELSE machines.adapters_json END,
					updated_at = excluded.updated_at
			`, machineID, string(m.Transport), string(initialStatus), string(capsJSON), string(adaptersJSON), now, now)
			if err != nil {
				return fmt.Errorf("upsert machine %s: %w", machineID, err)
			}
		}

		for projectID, p := range projects.Projects {
			if protocol.IsVirtualProjectID(projectID) {
				continue
			}
			branch := p.DefaultBranch
			if branch == "" {
				branch = "main"
			}
			mirrorPath := filepath.Join(dataDir, "git", projectID+".git")
			cfgJSON, err := json.Marshal(p)
			if err != nil {
				return err
			}
			_, err = tx.ExecContext(ctx, `
				INSERT INTO projects (project_id, display_name, repo_identity, default_branch, mirror_bare_path, config_json, archived, source, updated_at)
				VALUES (?, ?, ?, ?, ?, ?, 0, 'yaml', ?)
				ON CONFLICT(project_id) DO UPDATE SET
					display_name = excluded.display_name,
					repo_identity = excluded.repo_identity,
					default_branch = excluded.default_branch,
					mirror_bare_path = excluded.mirror_bare_path,
					config_json = excluded.config_json,
					archived = 0,
					source = 'yaml',
					updated_at = excluded.updated_at
			`, projectID, p.DisplayName, p.RepoIdentity, branch, mirrorPath, string(cfgJSON), now)
			if err != nil {
				return fmt.Errorf("upsert project %s: %w", projectID, err)
			}
			if err := ensureDefaultPartAndLocationsTx(ctx, tx, projectID, p.DisplayName, p.RepoIdentity, string(cfgJSON), now); err != nil {
				return fmt.Errorf("sync project parts %s: %w", projectID, err)
			}
		}
		if err := ensureScratchProjectTx(ctx, tx, now); err != nil {
			return err
		}
		return nil
	})
}

// Shared by machine rows and the bus backplane. Only the latest business attempt can require verification.
const runnerUncertainApprovalJoin = `LEFT JOIN (
	SELECT a.machine_id AS runner_id, COUNT(*) AS uncertain_count
	FROM approvals ap
	JOIN attempts a ON a.attempt_id = ap.attempt_id
	JOIN tasks t ON t.task_id = a.task_id
	WHERE ap.state = 'uncertain' AND t.archived_at IS NULL
	  AND a.state = 'needs_verification'
	  AND a.attempt_no = (
		SELECT MAX(b.attempt_no) FROM attempts b
		WHERE b.task_id = t.task_id AND b.trigger_kind NOT IN ('rollover_seal', 'rollover_renew')
	  )
	GROUP BY a.machine_id
) u ON u.runner_id = machines.machine_id`

// Bootstrap returns projects, machines, open inbox items, active tasks, PA threads, PA state,
// and snapshotSeq from a single consistent read-only SQLite transaction.
func (s *Store) Bootstrap(ctx context.Context, machineMeta map[string]protocol.MachineConfig) (protocol.BootstrapResponse, error) {
	resp := protocol.BootstrapResponse{
		Projects:       []protocol.ProjectView{},
		Machines:       []protocol.MachineView{},
		OpenInboxItems: []protocol.InboxItemView{},
		ActiveTasks:    []protocol.TaskSummary{},
		PAThreads:      []protocol.PAThread{},
		PAState: protocol.PAStateView{
			PAID:          "default",
			FocusPointers: []protocol.PAFocusPointer{},
		},
	}

	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq), 0) FROM events`).Scan(&resp.SnapshotSeq); err != nil {
			return fmt.Errorf("query snapshotSeq: %w", err)
		}

		// Projects with live active & blocked counts (real projects first, _scratch last)
		rows, err := tx.QueryContext(ctx, `
			SELECT p.project_id, p.display_name, p.repo_identity, p.default_branch,
			       p.mirror_bare_path, p.config_json, p.system_prompt, p.shared_env_json,
			       p.archived, p.source, p.updated_at,
			       COALESCE(SUM(CASE WHEN t.state IN ('queued','running','waiting_approval','in_review') THEN 1 ELSE 0 END), 0) AS active_count,
			       COALESCE(SUM(CASE WHEN t.state IN ('waiting_resource','failed') THEN 1 ELSE 0 END), 0) AS blocked_count
			FROM projects p
			LEFT JOIN tasks t ON t.project_id = p.project_id AND t.archived_at IS NULL
			WHERE p.archived = 0
			GROUP BY p.project_id
			ORDER BY CASE WHEN p.project_id = '_scratch' THEN 1 ELSE 0 END, p.display_name ASC
		`)
		if err != nil {
			return fmt.Errorf("query projects: %w", err)
		}
		defer rows.Close()

		for rows.Next() {
			var pv protocol.ProjectView
			var cfgJSON, sysPrompt, sharedEnvJSON, srcStr string
			var archived int
			if err := rows.Scan(
				&pv.ProjectID, &pv.DisplayName, &pv.RepoIdentity, &pv.DefaultBranch,
				&pv.MirrorBarePath, &cfgJSON, &sysPrompt, &sharedEnvJSON,
				&archived, &srcStr, &pv.UpdatedAt,
				&pv.ActiveTaskCount, &pv.BlockedTaskCount,
			); err != nil {
				return err
			}
			pv.SystemPrompt = sysPrompt
			_ = json.Unmarshal([]byte(sharedEnvJSON), &pv.SharedEnv)
			pv.Archived = archived != 0
			if srcStr != "" {
				pv.Source = protocol.ProjectSource(srcStr)
			} else {
				pv.Source = protocol.ProjectSourceYAML
			}
			var cfg protocol.ProjectConfig
			if err := json.Unmarshal([]byte(cfgJSON), &cfg); err == nil {
				pv.DefaultCapability = cfg.DefaultCapability
				pv.DefaultAdapter = cfg.DefaultAdapter
				pv.IDEScheme = cfg.IDEScheme
				pv.Anchors = cfg.Anchors
			}
			if pv.Anchors == nil {
				pv.Anchors = map[string]protocol.ProjectAnchorConfig{}
			}
			if pv.IDEScheme == "" {
				pv.IDEScheme = protocol.IDECursor
			}
			resp.Projects = append(resp.Projects, pv)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if partsByProject, err := loadProjectPartsTx(ctx, tx, ""); err == nil {
			for i := range resp.Projects {
				if parts, ok := partsByProject[resp.Projects[i].ProjectID]; ok {
					resp.Projects[i].Parts = parts
				}
			}
		} else {
			return fmt.Errorf("query project parts: %w", err)
		}

		// Collect active DB credentials & soft-removed paired machines in the same read snapshot
		dbCreds := map[string]bool{}
		if cRows, err := tx.QueryContext(ctx, `SELECT DISTINCT machine_id FROM machine_credentials WHERE revoked_at IS NULL`); err == nil {
			for cRows.Next() {
				var mid string
				if cRows.Scan(&mid) == nil {
					dbCreds[mid] = true
				}
			}
			cRows.Close()
		}
		removedSet, err := loadRemovedMachinesSetTx(ctx, tx)
		if err != nil {
			return fmt.Errorf("load removed machines: %w", err)
		}
		regInfo := map[string]struct {
			displayName string
			sshAlias    string
			removed     bool
		}{}
		if rRows, err := tx.QueryContext(ctx, `SELECT machine_id, display_name, ssh_alias, removed_at IS NOT NULL FROM registry_machines`); err == nil {
			for rRows.Next() {
				var mid, dn, sa string
				var rem bool
				if rRows.Scan(&mid, &dn, &sa, &rem) == nil {
					regInfo[mid] = struct {
						displayName string
						sshAlias    string
						removed     bool
					}{displayName: dn, sshAlias: sa, removed: rem}
				}
			}
			rRows.Close()
		}

		// Machines
		mRows, err := tx.QueryContext(ctx, `
			SELECT machine_id, transport_mode, status, role, os_name, allowed_roots_json,
			       capabilities_json, adapters_json, resources_json,
			       agents_json, agent_quotas_json, display_alias, ssh_alias, runner_caps_json,
			       runner_version, last_seen_at, updated_at, COALESCE(u.uncertain_count, 0)
			FROM machines
			`+runnerUncertainApprovalJoin+`
			ORDER BY machine_id ASC
		`)
		if err != nil {
			return fmt.Errorf("query machines: %w", err)
		}
		defer mRows.Close()

		for mRows.Next() {
			var mv protocol.MachineView
			var transport, status, roleStr, osName, allowedRootsJSON, capsJSON, adaptersJSON, resJSON, agentsJSON, agentQuotasJSON, displayAlias, runnerCapsJSON string
			var sshAliasDB, runnerVer sql.NullString
			var lastSeen sql.NullInt64
			var uncertainCount int
			if err := mRows.Scan(
				&mv.MachineID, &transport, &status, &roleStr, &osName, &allowedRootsJSON,
				&capsJSON, &adaptersJSON, &resJSON,
				&agentsJSON, &agentQuotasJSON, &displayAlias, &sshAliasDB, &runnerCapsJSON,
				&runnerVer, &lastSeen, &mv.UpdatedAt, &uncertainCount,
			); err != nil {
				return err
			}
			if removedSet[mv.MachineID] {
				continue
			}
			cfg, inYAML := machineMeta[mv.MachineID]
			ri, inReg := regInfo[mv.MachineID]

			mv.TransportMode = protocol.TransportMode(transport)
			mv.Status = protocol.MachineStatus(status)
			if uncertainCount > 0 && mv.TransportMode != protocol.TransportSSHOutbound {
				mv.Spool = &protocol.RunnerSpoolView{MachineID: mv.MachineID, UncertainApprovalCount: uncertainCount}
			}
			if roleStr != "" {
				mv.Role = protocol.MachineRole(roleStr)
			} else if mv.TransportMode == protocol.TransportSSHOutbound {
				mv.Role = protocol.MachineRoleWorker
			} else {
				mv.Role = protocol.MachineRoleFull
			}
			mv.OS = strings.TrimSpace(osName)
			_ = json.Unmarshal([]byte(allowedRootsJSON), &mv.AllowedRoots)
			mv.DisplayName = mv.MachineID
			mv.DisplayAlias = strings.TrimSpace(displayAlias)
			isActivePaired := inReg && !ri.removed
			if isActivePaired {
				mv.Source = protocol.MachineSourcePaired
				if ri.displayName != "" {
					mv.DisplayName = ri.displayName
				}
				if ri.sshAlias != "" {
					mv.SSHAlias = ri.sshAlias
				}
			} else if inYAML {
				mv.Source = protocol.MachineSourceYAML
				if cfg.DisplayName != "" {
					mv.DisplayName = cfg.DisplayName
				}
				mv.TailscaleHost = cfg.TailscaleHost
				mv.SSHAlias = cfg.SSHAlias
				if strings.TrimSpace(cfg.TokenHash) != "" {
					mv.HasCredentials = true
				}
			} else {
				mv.Source = protocol.MachineSourcePaired
			}
			if sshAliasDB.Valid {
				mv.SSHAlias = strings.TrimSpace(sshAliasDB.String)
			}
			if dbCreds[mv.MachineID] {
				mv.HasCredentials = true
			}
			if runnerVer.Valid {
				mv.RunnerVersion = runnerVer.String
			}
			if lastSeen.Valid {
				v := lastSeen.Int64
				mv.LastSeenAt = &v
			}
			_ = json.Unmarshal([]byte(capsJSON), &mv.Capabilities)
			if mv.Capabilities == nil {
				mv.Capabilities = []string{}
			}
			_ = json.Unmarshal([]byte(adaptersJSON), &mv.Adapters)
			if mv.Adapters == nil {
				mv.Adapters = []protocol.Adapter{}
			}
			_ = json.Unmarshal([]byte(resJSON), &mv.Resources)
			if mv.Resources == nil {
				mv.Resources = map[string]protocol.ResourceState{}
			}
			_ = json.Unmarshal([]byte(agentsJSON), &mv.Agents)
			if mv.Agents == nil {
				mv.Agents = []protocol.AgentProbe{}
			}
			_ = json.Unmarshal([]byte(agentQuotasJSON), &mv.AgentQuotas)
			_ = json.Unmarshal([]byte(runnerCapsJSON), &mv.RunnerCapabilities)
			if mv.RunnerCapabilities == nil {
				mv.RunnerCapabilities = []string{}
			}
			resp.Machines = append(resp.Machines, mv)
		}
		if err := mRows.Err(); err != nil {
			return err
		}

		// Open Inbox Items
		iRows, err := tx.QueryContext(ctx, `
			SELECT i.inbox_id, i.project_id, i.task_id, i.category, i.ref_id, i.title, i.summary,
			       i.priority, i.state, i.created_at, i.updated_at, i.resolved_at,
			       COALESCE(t.ready_version, 0), COALESCE(MIN(t.seen_ready_version, t.ready_version), 0)
			FROM inbox_items i
			LEFT JOIN tasks t ON t.task_id = i.task_id
			WHERE i.state = 'open'
			ORDER BY i.priority ASC, i.updated_at DESC
		`)
		if err != nil {
			return fmt.Errorf("query inbox_items: %w", err)
		}
		defer iRows.Close()

		for iRows.Next() {
			item, err := scanInboxItem(iRows)
			if err != nil {
				return err
			}
			resp.OpenInboxItems = append(resp.OpenInboxItems, item)
		}
		if err := iRows.Err(); err != nil {
			return err
		}

		// Active Tasks across all projects (for Home overview)
		tRows, err := tx.QueryContext(ctx, taskSummarySelectSQL+`
			WHERE t.archived_at IS NULL AND t.state NOT IN ('done', 'cancelled')
			ORDER BY t.updated_at DESC
			LIMIT 100
		`)
		if err != nil {
			return fmt.Errorf("query active tasks: %w", err)
		}
		defer tRows.Close()
		for tRows.Next() {
			ts, err := scanTaskSummary(tRows)
			if err != nil {
				return err
			}
			resp.ActiveTasks = append(resp.ActiveTasks, ts)
		}
		if err := tRows.Err(); err != nil {
			return err
		}

		// PA Threads
		ptRows, err := tx.QueryContext(ctx, `
			SELECT pa_thread_id, title, wb_session_id, status, created_at, updated_at
			FROM pa_threads
			WHERE status = 'active'
			ORDER BY updated_at DESC
			LIMIT 50
		`)
		if err != nil {
			return fmt.Errorf("query pa_threads: %w", err)
		}
		defer ptRows.Close()
		for ptRows.Next() {
			pt, err := scanPAThread(ptRows)
			if err != nil {
				return err
			}
			resp.PAThreads = append(resp.PAThreads, pt)
		}
		if err := ptRows.Err(); err != nil {
			return err
		}

		// PA State
		paState, err := queryPAStateTx(ctx, tx, "default")
		if err == nil {
			resp.PAState = paState
		} else if !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("query pa_state: %w", err)
		}

		seenMap, err := loadWorkspaceSeenTasksTx(ctx, tx)
		if err != nil {
			return fmt.Errorf("query workspace seen tasks: %w", err)
		}
		if len(seenMap) > 0 {
			resp.SeenTasks = seenMap
		}

		// Existing Hebi8 main task ID (read-only lookup, zero write side effects)
		hebi8MainID, _, err := resolveExistingHebi8MainTaskIDTx(ctx, tx)
		if err != nil {
			return fmt.Errorf("query hebi8 main task: %w", err)
		}
		resp.Hebi8MainTaskID = hebi8MainID
		return nil
	})
	return resp, err
}

func scanInboxItem(scanner interface{ Scan(...any) error }) (protocol.InboxItemView, error) {
	var item protocol.InboxItemView
	var taskID sql.NullString
	var cat, state string
	var resolvedAt sql.NullInt64
	if err := scanner.Scan(
		&item.InboxID, &item.ProjectID, &taskID, &cat, &item.RefID,
		&item.Title, &item.Summary, &item.Priority, &state,
		&item.CreatedAt, &item.UpdatedAt, &resolvedAt, &item.ReadyVersion, &item.SeenReadyVersion,
	); err != nil {
		return item, err
	}
	if taskID.Valid {
		item.TaskID = taskID.String
	}
	item.Category = protocol.InboxCategory(cat)
	item.State = protocol.InboxState(state)
	if resolvedAt.Valid {
		v := resolvedAt.Int64
		item.ResolvedAt = &v
	}
	return item, nil
}

// GetProject returns a single project view by ID.
func (s *Store) GetProject(ctx context.Context, projectID string) (protocol.ProjectView, error) {
	var pv protocol.ProjectView
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		var cfgJSON, sysPrompt, sharedEnvJSON, srcStr string
		var archived int
		err := tx.QueryRowContext(ctx, `
			SELECT project_id, display_name, repo_identity, default_branch,
			       mirror_bare_path, config_json, system_prompt, shared_env_json,
			       archived, source, updated_at
			FROM projects WHERE project_id = ?
		`, projectID).Scan(
			&pv.ProjectID, &pv.DisplayName, &pv.RepoIdentity, &pv.DefaultBranch,
			&pv.MirrorBarePath, &cfgJSON, &sysPrompt, &sharedEnvJSON,
			&archived, &srcStr, &pv.UpdatedAt,
		)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		pv.SystemPrompt = sysPrompt
		_ = json.Unmarshal([]byte(sharedEnvJSON), &pv.SharedEnv)
		pv.Archived = archived != 0
		if srcStr != "" {
			pv.Source = protocol.ProjectSource(srcStr)
		} else {
			pv.Source = protocol.ProjectSourceYAML
		}
		var cfg protocol.ProjectConfig
		if err := json.Unmarshal([]byte(cfgJSON), &cfg); err == nil {
			pv.DefaultCapability = cfg.DefaultCapability
			pv.DefaultAdapter = cfg.DefaultAdapter
			pv.IDEScheme = cfg.IDEScheme
			pv.Anchors = cfg.Anchors
		}
		if pv.Anchors == nil {
			pv.Anchors = map[string]protocol.ProjectAnchorConfig{}
		}
		if pv.IDEScheme == "" {
			pv.IDEScheme = protocol.IDECursor
		}
		if partsMap, err := loadProjectPartsTx(ctx, tx, projectID); err == nil {
			pv.Parts = partsMap[projectID]
		} else {
			return err
		}
		return nil
	})
	return pv, err
}

const taskSummarySelectSQL = `
		SELECT t.task_id, t.project_id, t.parent_task_id,
		       t.root_task_id, t.settle_policy, t.barrier_group, t.after_task_id,
		       t.delegated_by_attempt_id, t.delegated_role,
		       (SELECT COUNT(*) FROM tasks ct WHERE ct.parent_task_id = t.task_id AND ct.archived_at IS NULL) AS child_count,
		       (SELECT COUNT(*) FROM tasks ct WHERE ct.parent_task_id = t.task_id AND ct.archived_at IS NULL AND ct.state IN ('queued', 'waiting_resource', 'running', 'waiting_approval')) AS active_child_count,
		       (SELECT COUNT(*) FROM approvals ap JOIN tasks ct ON ct.task_id = ap.task_id WHERE ct.parent_task_id = t.task_id AND ct.archived_at IS NULL AND ap.state = 'pending') AS pending_child_approvals,
		       t.title, t.goal, t.tags_json,
		       t.required_capability, t.preferred_adapter, t.state, t.waiting_reason,
		       t.active_attempt_id, a.state, t.latest_delivery_id, d.head_sha,
		       (SELECT COUNT(*) FROM annotations an WHERE an.task_id = t.task_id AND an.status = 'open') AS open_ann,
		       (SELECT COUNT(*) FROM deliveries dl WHERE dl.task_id = t.task_id) AS dlv_count,
		       (SELECT COUNT(*) FROM task_pending_inputs pi WHERE pi.task_id = t.task_id AND pi.state = 'queued') AS queued_inputs,
		       (SELECT COUNT(*) FROM board_members bm WHERE bm.task_id = t.task_id AND bm.state IN ('working', 'waiting'))
		       + (SELECT COUNT(*) FROM tasks ct WHERE ct.parent_task_id = t.task_id AND ct.archived_at IS NULL AND ct.state NOT IN ('done', 'cancelled')
		          AND NOT EXISTS (SELECT 1 FROM board_members bm2 WHERE bm2.task_id = t.task_id AND bm2.worker_task_id = ct.task_id)) AS worker_count,
		       t.version, t.ready_version, MIN(t.seen_ready_version, t.ready_version), t.created_by, t.created_at, t.updated_at, t.archived_at
		FROM tasks t
		LEFT JOIN attempts a ON a.attempt_id = t.active_attempt_id
		LEFT JOIN deliveries d ON d.delivery_id = t.latest_delivery_id
`

func archivedFilterSQL(filter string) string {
	switch strings.ToLower(strings.TrimSpace(filter)) {
	case "only":
		return "t.archived_at IS NOT NULL"
	case "all":
		return "1 = 1"
	default:
		return "t.archived_at IS NULL"
	}
}

// ListProjectTasks returns tasks for a project ordered by recent updates.
// Optional archivedFilter supports "active" (default), "only", or "all".
func (s *Store) ListProjectTasks(ctx context.Context, projectID string, archivedFilter ...string) ([]protocol.TaskSummary, error) {
	if _, err := s.GetProject(ctx, projectID); err != nil {
		return nil, err
	}
	filter := "active"
	if len(archivedFilter) > 0 && strings.TrimSpace(archivedFilter[0]) != "" {
		filter = archivedFilter[0]
	}
	orderClause := `ORDER BY t.updated_at DESC`
	if strings.EqualFold(strings.TrimSpace(filter), "only") {
		orderClause = `ORDER BY COALESCE(t.archived_at, t.updated_at) DESC, t.updated_at DESC`
	}
	tasks := []protocol.TaskSummary{}
	rows, err := s.ro.QueryContext(ctx, taskSummarySelectSQL+`
		WHERE t.project_id = ? AND `+archivedFilterSQL(filter)+`
		`+orderClause, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	for rows.Next() {
		ts, err := scanTaskSummary(rows)
		if err != nil {
			return nil, err
		}
		tasks = append(tasks, ts)
	}
	return tasks, rows.Err()
}

func scanTaskSummary(scanner interface{ Scan(...any) error }) (protocol.TaskSummary, error) {
	var ts protocol.TaskSummary
	var parentID, rootID, settlePolicy, barrierGroup, afterID, delegatedByAtt, delegatedRole, tagsJSON, waitingReason, activeAttID, activeAttState, latestDlvID, latestHead sql.NullString
	var archivedAt sql.NullInt64
	var adapter, state, createdBy string
	if err := scanner.Scan(
		&ts.TaskID, &ts.ProjectID, &parentID,
		&rootID, &settlePolicy, &barrierGroup, &afterID,
		&delegatedByAtt, &delegatedRole,
		&ts.ChildCount, &ts.ActiveChildCount, &ts.PendingChildApprovals,
		&ts.Title, &ts.Goal, &tagsJSON,
		&ts.RequiredCapability, &adapter, &state, &waitingReason,
		&activeAttID, &activeAttState, &latestDlvID, &latestHead,
		&ts.OpenAnnotationCount, &ts.DeliveryCount,
		&ts.QueuedInputCount, &ts.WorkerCount,
		&ts.Version, &ts.ReadyVersion, &ts.SeenReadyVersion, &createdBy, &ts.CreatedAt, &ts.UpdatedAt, &archivedAt,
	); err != nil {
		return ts, err
	}
	ts.PreferredAdapter = protocol.Adapter(adapter)
	ts.State = protocol.TaskState(state)
	ts.CreatedBy = protocol.TaskCreatedBy(createdBy)
	if parentID.Valid {
		ts.ParentTaskID = parentID.String
	}
	if rootID.Valid {
		ts.RootTaskID = rootID.String
	}
	if settlePolicy.Valid {
		ts.SettlePolicy = settlePolicy.String
	}
	if barrierGroup.Valid {
		ts.BarrierGroup = barrierGroup.String
	}
	if afterID.Valid {
		ts.AfterTaskID = afterID.String
	}
	if delegatedByAtt.Valid {
		ts.DelegatedByAttemptID = delegatedByAtt.String
	}
	if delegatedRole.Valid {
		ts.DelegatedRole = delegatedRole.String
	}
	if tagsJSON.Valid && strings.TrimSpace(tagsJSON.String) != "" && strings.TrimSpace(tagsJSON.String) != "[]" {
		var parsed []string
		if json.Unmarshal([]byte(tagsJSON.String), &parsed) == nil {
			ts.Tags = protocol.NormalizeTaskTags(parsed)
		}
	}
	if waitingReason.Valid {
		ts.WaitingReason = waitingReason.String
	}
	if activeAttID.Valid {
		ts.ActiveAttemptID = activeAttID.String
	}
	if activeAttState.Valid {
		st := protocol.AttemptState(activeAttState.String)
		ts.ActiveAttemptState = &st
	}
	if latestDlvID.Valid {
		ts.LatestDeliveryID = latestDlvID.String
	}
	if latestHead.Valid {
		ts.LatestDeliveryHead = latestHead.String
	}
	if archivedAt.Valid {
		v := archivedAt.Int64
		ts.ArchivedAt = &v
	}
	return ts, nil
}

const (
	// TimelineInlineRecentAttempts is the number of tail visible turns whose raw ACP events
	// are inlined directly in GetTaskTimeline (beforeSeq == 0) so initial paint requires 1 RTT.
	TimelineInlineRecentAttempts = 6
	// TimelineInlineAttemptRawLimit matches the client raw page size (500).
	TimelineInlineAttemptRawLimit = 500
)

// GetTaskTimeline loads a task with its attempts, immutable deliveries,
// Ryugi bindings, annotations, pending inputs, approvals, sources, board members,
// and timeline events inside a read-only transaction (without inline raw ACP payloads).
func (s *Store) GetTaskTimeline(ctx context.Context, taskID string, beforeSeq int64, includeRaw bool) (protocol.TaskTimelineResponse, error) {
	return s.GetTaskTimelineWithOptions(ctx, taskID, TimelineOptions{
		BeforeSeq:  beforeSeq,
		IncludeRaw: includeRaw,
	})
}

// GetTaskTimelineWithOptions loads a task timeline and optionally inlines tail recent raw ACP turns
// when opts.InlineRecentRaw is requested by conversation consumers.
func (s *Store) GetTaskTimelineWithOptions(ctx context.Context, taskID string, opts TimelineOptions) (protocol.TaskTimelineResponse, error) {
	beforeSeq := opts.BeforeSeq
	includeRaw := opts.IncludeRaw
	resp := protocol.TaskTimelineResponse{
		Attempts:      []protocol.AttemptView{},
		Deliveries:    []protocol.DeliveryView{},
		Annotations:   []protocol.AnnotationView{},
		PendingInputs: []protocol.PendingInput{},
		Approvals:     []protocol.ApprovalView{},
		Sources:       []protocol.TaskSource{},
		BoardMembers:  []protocol.BoardMemberCursor{},
		Events:        []protocol.EventRecord{},
	}

	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		row := tx.QueryRowContext(ctx, taskSummarySelectSQL+`
			WHERE t.task_id = ?
		`, taskID)
		task, err := scanTaskSummary(row)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		resp.Task = task
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq), 0) FROM events`).Scan(&resp.SnapshotSeq); err != nil {
			return fmt.Errorf("query timeline snapshotSeq: %w", err)
		}

		var cfgRaw sql.NullString
		if err := tx.QueryRowContext(ctx, `SELECT desired_config_json FROM tasks WHERE task_id = ?`, taskID).Scan(&cfgRaw); err == nil && cfgRaw.Valid && cfgRaw.String != "" {
			var m map[string]string
			if json.Unmarshal([]byte(cfgRaw.String), &m) == nil && len(m) > 0 {
				if protocol.IsFullBypassMode(m["mode"]) {
					if protocol.IsAgyYoloMode(resp.Task.PreferredAdapter, m["mode"]) {
						m["mode"] = "yolo"
					} else {
						delete(m, "mode")
					}
				}
				if len(m) > 0 {
					resp.RuntimeConfig = m
				}
			}
		}

		// Attempts (hide internal rollover :seal / :renew attempts from user-visible timeline turns)
		aRows, err := tx.QueryContext(ctx, `
			SELECT attempt_id, task_id, project_id, attempt_no, machine_id, adapter,
			       part_id, location_id, isolation, folder_changes_json, token_usage_json,
			       trigger_kind, trigger_payload_json, worktree_path, base_sha, output_delivery_id,
			       state, completion_source, error_code, error_detail,
			       execution_disposition, late_terminal_state, late_completed_at,
			       dispatched_at, runner_received_at, last_renewed_at, pending_outbox_at, reconciled_at,
			       started_at, finished_at
			FROM attempts
			WHERE task_id = ? AND trigger_kind NOT IN ('rollover_seal', 'rollover_renew')
			ORDER BY attempt_no ASC
		`, taskID)
		if err != nil {
			return err
		}
		defer aRows.Close()
		for aRows.Next() {
			att, err := scanAttemptView(aRows)
			if err != nil {
				return err
			}
			if att.PromptText == "" && att.TriggerKind == protocol.TriggerInitial {
				att.PromptText = truncatePromptText(resp.Task.Goal)
			}
			resp.Attempts = append(resp.Attempts, att)
		}
		if err := aRows.Err(); err != nil {
			return err
		}

		resp.ReplyEventIDs, err = replyAnchorsTx(ctx, tx, taskID)
		if err != nil {
			return err
		}

		// A dispatched in-turn message has left the queue but belongs next
		// to its original attempt, including beyond the timeline event page.
		resp.InTurnInputs, err = listInTurnInputsTx(ctx, tx, taskID)
		if err != nil {
			return err
		}

		// Ryugi bindings grouped by delivery_id
		bindingsByDelivery := map[string][]protocol.RyugiBindingView{}
		bRows, err := tx.QueryContext(ctx, `
			SELECT binding_id, delivery_id, project_id, task_id, frozen_project_dir,
			       artifact_locator, derived_artifact_id, open_url,
			       last_thread_receipt, last_changes_receipt, active, created_at, updated_at
			FROM ryugi_bindings
			WHERE task_id = ?
			ORDER BY artifact_locator ASC
		`, taskID)
		if err != nil {
			return err
		}
		defer bRows.Close()
		for bRows.Next() {
			b, err := scanRyugiBinding(bRows)
			if err != nil {
				return err
			}
			bindingsByDelivery[b.DeliveryID] = append(bindingsByDelivery[b.DeliveryID], b)
		}
		if err := bRows.Err(); err != nil {
			return err
		}

		// Deliveries
		dRows, err := tx.QueryContext(ctx, `
			SELECT d.delivery_id, d.project_id, d.task_id, d.attempt_id, d.source_machine_id,
			       d.repo_identity, d.base_sha, d.head_sha, d.git_ref, d.kind, d.summary,
			       d.manifest_json, d.frozen_snapshot_dir, d.ryugi_sync_state,
			       d.late_arrival, d.pinned, d.created_at,
			       (SELECT COUNT(*) FROM annotations an WHERE an.delivery_id = d.delivery_id AND an.status = 'open') AS open_ann
			FROM deliveries d
			WHERE d.task_id = ?
			ORDER BY d.created_at ASC
		`, taskID)
		if err != nil {
			return err
		}
		defer dRows.Close()
		for dRows.Next() {
			dlv, err := scanDeliveryView(dRows)
			if err != nil {
				return err
			}
			dlv.RyugiBindings = bindingsByDelivery[dlv.DeliveryID]
			resp.Deliveries = append(resp.Deliveries, dlv)
		}
		if err := dRows.Err(); err != nil {
			return err
		}

		// Annotations
		anRows, err := tx.QueryContext(ctx, `
			SELECT annotation_id, project_id, task_id, delivery_id, source, external_key,
			       anchor_json, body, status, triggered_attempt_id, resolution_delivery_id,
			       resolution_note, created_at, resolved_at
			FROM annotations
			WHERE task_id = ?
			ORDER BY created_at ASC
		`, taskID)
		if err != nil {
			return err
		}
		defer anRows.Close()
		for anRows.Next() {
			an, err := scanAnnotationView(anRows)
			if err != nil {
				return err
			}
			resp.Annotations = append(resp.Annotations, an)
		}
		if err := anRows.Err(); err != nil {
			return err
		}

		// Pending Inputs (queued)
		piRows, err := tx.QueryContext(ctx, `
			SELECT input_id, task_id, project_id, kind, source, body, payload_json, position, state, created_at, updated_at, dispatched_attempt_id
			FROM task_pending_inputs
			WHERE task_id = ? AND state = 'queued'
			ORDER BY position ASC, created_at ASC
		`, taskID)
		if err != nil {
			return err
		}
		defer piRows.Close()
		for piRows.Next() {
			pi, err := scanPendingInput(piRows)
			if err != nil {
				return err
			}
			resp.PendingInputs = append(resp.PendingInputs, pi)
		}
		if err := piRows.Err(); err != nil {
			return err
		}

		// Approvals
		apRows, err := tx.QueryContext(ctx, approvalSelectSQL+`
			WHERE task_id = ?
			ORDER BY created_at DESC
		`, taskID)
		if err != nil {
			return err
		}
		defer apRows.Close()
		for apRows.Next() {
			ap, err := scanApprovalView(apRows)
			if err != nil {
				return err
			}
			resp.Approvals = append(resp.Approvals, ap)
		}
		if err := apRows.Err(); err != nil {
			return err
		}

		// Task Sources
		srcRows, err := tx.QueryContext(ctx, `
			SELECT source_id, task_id, project_id, kind, label, uri_or_ref, created_at
			FROM task_sources
			WHERE task_id = ?
			ORDER BY created_at ASC
		`, taskID)
		if err != nil {
			return err
		}
		defer srcRows.Close()
		for srcRows.Next() {
			src, err := scanTaskSource(srcRows)
			if err != nil {
				return err
			}
			resp.Sources = append(resp.Sources, src)
		}
		if err := srcRows.Err(); err != nil {
			return err
		}

		// Board Members (persisted board_members + virtual parent_task_id child tasks)
		boardMembers, err := listTaskBoardMembersTx(ctx, tx, taskID)
		if err != nil {
			return err
		}
		resp.BoardMembers = boardMembers
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM board_messages WHERE task_id = ?`, taskID).Scan(&resp.BoardMessageCount); err != nil {
			return err
		}

		// Delegated child sessions (live summary cards for this task)
		children, err := listChildTasksTx(ctx, tx, taskID, false)
		if err != nil {
			return err
		}
		if len(children) > 0 {
			resp.Children = children
		}

		// Parent & sibling context when viewing a delegated child task
		if resp.Task.ParentTaskID != "" {
			if pRef, pErr := loadParentTaskRefTx(ctx, tx, resp.Task.ParentTaskID); pErr == nil && pRef != nil {
				resp.ParentSummary = pRef
			}
			if sibs, sErr := listChildTasksTx(ctx, tx, resp.Task.ParentTaskID, false); sErr == nil && len(sibs) > 0 {
				resp.SiblingChildren = sibs
			}
		}

		// Events: fetch newest page via ORDER BY seq DESC LIMIT 500, then reverse to ascending order
		var evQuery string
		args := []any{taskID}
		if includeRaw {
			evQuery = `SELECT seq, event_id, stream_id, project_id, task_id, attempt_id,
			                  actor_kind, actor_id, kind, visibility, payload_json, created_at
			           FROM events WHERE task_id = ?`
		} else {
			evQuery = `SELECT seq, event_id, stream_id, project_id, task_id, attempt_id,
			                  actor_kind, actor_id, kind, visibility, payload_json, created_at
			           FROM events WHERE task_id = ? AND visibility != 'raw_acp'`
		}
		if beforeSeq > 0 {
			evQuery += ` AND seq < ?`
			args = append(args, beforeSeq)
		}
		evQuery += ` ORDER BY seq DESC LIMIT 500`

		eRows, err := tx.QueryContext(ctx, evQuery, args...)
		if err != nil {
			return err
		}
		defer eRows.Close()
		for eRows.Next() {
			ev, err := scanEventRecord(eRows)
			if err != nil {
				return err
			}
			resp.Events = append(resp.Events, ev)
		}
		if err := eRows.Err(); err != nil {
			return err
		}
		// Reverse descending page back into ascending chronological order
		for i, j := 0, len(resp.Events)-1; i < j; i, j = i+1, j-1 {
			resp.Events[i], resp.Events[j] = resp.Events[j], resp.Events[i]
		}
		// Preserve earlier standalone child receipt timeline events past the 500-event page cap on primary loads.
		if beforeSeq == 0 && !includeRaw && len(resp.Events) >= 500 {
			firstLoadedSeq := resp.Events[0].Seq
			rcRows, rcErr := tx.QueryContext(ctx, `
				SELECT seq, event_id, stream_id, project_id, task_id, attempt_id,
				       actor_kind, actor_id, kind, visibility, payload_json, created_at
				FROM events
				WHERE task_id = ? AND kind = ? AND seq < ?
				ORDER BY seq ASC
			`, taskID, string(protocol.EventTaskChildReceipt), firstLoadedSeq)
			if rcErr == nil {
				var olderReceipts []protocol.EventRecord
				for rcRows.Next() {
					if ev, sErr := scanEventRecord(rcRows); sErr == nil {
						olderReceipts = append(olderReceipts, ev)
					}
				}
				rcRows.Close()
				if len(olderReceipts) > 0 {
					resp.Events = append(olderReceipts, resp.Events...)
				}
			}
		}

		// Inline raw ACP events for the tail visible turns only when explicitly requested by
		// conversation consumers on primary loads (beforeSeq == 0 && !includeRaw), keeping CLI
		// polling, Deliveries tabs, and internal Hub metadata checks lightweight.
		if opts.InlineRecentRaw && beforeSeq == 0 && !includeRaw && len(resp.Attempts) > 0 {
			startIdx := 0
			if len(resp.Attempts) > TimelineInlineRecentAttempts {
				startIdx = len(resp.Attempts) - TimelineInlineRecentAttempts
			}
			tailAttempts := resp.Attempts[startIdx:]
			resp.RecentAttemptRaw = make(map[string][]protocol.EventRecord, len(tailAttempts))
			resp.AttemptRawComplete = make(map[string]bool, len(tailAttempts))
			for _, att := range tailAttempts {
				rawEvs, complete, rawErr := listAttemptRawEventsPageTx(ctx, tx, att.AttemptID, nil, 0, TimelineInlineAttemptRawLimit, true)
				if rawErr != nil {
					return rawErr
				}
				resp.RecentAttemptRaw[att.AttemptID] = rawEvs
				resp.AttemptRawComplete[att.AttemptID] = complete
			}
		}

		// Real ACP context window usage scoped to the task's latest live session.
		if cu, cuErr := loadTaskLatestContextUsageTx(ctx, tx, taskID); cuErr == nil && cu != nil {
			resp.ContextUsage = cu
		}
		// Linear session rollover summary & full-history run list (independent of 500-event page cap).
		if ro, roErr := loadTaskRolloverSummaryTx(ctx, tx, taskID); roErr == nil && ro != nil {
			resp.Rollover = ro
		}
		if runs, runErr := loadTaskRolloverRunsTx(ctx, tx, taskID); runErr == nil && len(runs) > 0 {
			resp.RolloverRuns = runs
		}
		if reacts, rErr := loadTaskLatestReactionEventsTx(ctx, tx, taskID); rErr == nil && len(reacts) > 0 {
			resp.ReactionEvents = reacts
		}
		// Command discovery must survive timeline pagination and raw-event filtering.
		var commandsRaw string
		commandAdapter := resp.Task.PreferredAdapter
		if len(resp.Attempts) > 0 && resp.Attempts[len(resp.Attempts)-1].Adapter != "" {
			commandAdapter = resp.Attempts[len(resp.Attempts)-1].Adapter
		}
		if commandAdapter == "" {
			commandAdapter = protocol.AdapterAgy
		}
		if err := tx.QueryRowContext(ctx, `SELECT payload_json FROM events WHERE task_id = ? AND kind = ? AND actor_id = ? AND COALESCE(json_extract(payload_json, '$.late_arrival'), 0) = 0 ORDER BY seq DESC LIMIT 1`, taskID, protocol.EventACPCommandsUpdate, commandAdapter).Scan(&commandsRaw); err == nil {
			var payload struct {
				Commands []protocol.AgentSlashCommand `json:"commands"`
			}
			if json.Unmarshal([]byte(commandsRaw), &payload) == nil {
				if payload.Commands == nil {
					payload.Commands = []protocol.AgentSlashCommand{}
				}
				resp.Commands = &payload.Commands
			}
		}
		return nil
	})
	return resp, err
}

func extractRolloverRunIDFromTriggerPayload(triggerPayloadJSON string) string {
	if strings.TrimSpace(triggerPayloadJSON) == "" {
		return ""
	}
	var doc struct {
		RolloverRunID string `json:"rolloverRunId"`
	}
	if json.Unmarshal([]byte(triggerPayloadJSON), &doc) != nil {
		return ""
	}
	return strings.TrimSpace(doc.RolloverRunID)
}

// inspectRolloverRenewCommitmentTx checks whether a rollover_renew attempt actually committed a new
// generation via session.rollover(status='done') for its rolloverRunId (note: an accepted human Stop
// followed by buffered Runner success leaves attempts.state='succeeded' while recording
// session.rollover(status='interrupted'), which is NOT a committed renewal).
func inspectRolloverRenewCommitmentTx(
	ctx context.Context,
	tx *sql.Tx,
	taskID, attState string,
	sessLocked int,
	sessRuntimeState, trigPayloadJSON string,
) (committed bool, doneAt int64) {
	runID := extractRolloverRunIDFromTriggerPayload(trigPayloadJSON)
	if runID != "" {
		var ts int64
		qErr := tx.QueryRowContext(ctx, `
			SELECT created_at
			FROM events
			WHERE task_id = ? AND kind = ?
			  AND json_extract(payload_json, '$.runId') = ?
			  AND json_extract(payload_json, '$.status') = 'done'
			ORDER BY seq DESC
			LIMIT 1
		`, taskID, string(protocol.EventSessionRollover), runID).Scan(&ts)
		if qErr == nil {
			return true, ts
		}
		return false, 0
	}
	// Fallback only for synthetic test fixtures without rolloverRunId in trigger_payload_json.
	if attState != string(protocol.AttemptSucceeded) || sessLocked != 0 || sessRuntimeState == "" || sessRuntimeState == string(protocol.SessionDead) {
		return false, 0
	}
	_ = tx.QueryRowContext(ctx, `
		SELECT COALESCE(MAX(created_at), 0)
		FROM events
		WHERE task_id = ? AND kind = ? AND json_extract(payload_json, '$.status') = 'done'
	`, taskID, string(protocol.EventSessionRollover)).Scan(&doneAt)
	return true, doneAt
}

func loadTaskLatestContextUsageTx(ctx context.Context, tx *sql.Tx, taskID string) (*protocol.ContextUsage, error) {
	var latestAttID, trigKind, attState, trigPayload, sessID, runtimeState string
	var latestAttNo, locked int
	err := tx.QueryRowContext(ctx, `
		SELECT a.attempt_id, a.attempt_no, a.trigger_kind, a.state, COALESCE(a.trigger_payload_json, ''),
		       COALESCE(a.wb_session_id, ''), COALESCE(s.runtime_state, ''), COALESCE(s.locked, 0)
		FROM attempts a
		LEFT JOIN agent_sessions s ON s.wb_session_id = a.wb_session_id
		WHERE a.task_id = ?
		  AND ((a.wb_session_id IS NOT NULL AND TRIM(a.wb_session_id) != '') OR a.trigger_kind = 'rollover_renew')
		  AND a.trigger_kind != 'rollover_seal'
		ORDER BY a.attempt_no DESC
		LIMIT 1
	`, taskID).Scan(&latestAttID, &latestAttNo, &trigKind, &attState, &trigPayload, &sessID, &runtimeState, &locked)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}

	sessID = strings.TrimSpace(sessID)
	latestRenewUncommitted := false
	if trigKind == string(protocol.TriggerRolloverRenew) {
		committed, _ := inspectRolloverRenewCommitmentTx(ctx, tx, taskID, attState, locked, runtimeState, trigPayload)
		latestRenewUncommitted = !committed
	}

	if latestRenewUncommitted {
		// Uncommitted :renew (in-flight switching, failed, or human-stopped with buffered Runner success):
		// StartRolloverRenew/CancelRolloverRenew locks prior agent_sessions to prevent ACP resume, NOT because
		// a new generation committed. Preserve the last committed generation's display sample.
		var deltaFloorAttNo int
		var projectID string
		_ = tx.QueryRowContext(ctx, `SELECT COALESCE(delta_floor_attempt_no, 0), project_id FROM tasks WHERE task_id = ?`, taskID).Scan(&deltaFloorAttNo, &projectID)
		lastFoldedAttNo := 0
		if projectID == protocol.PAProjectID {
			_ = tx.QueryRowContext(ctx, `SELECT COALESCE(last_folded_attempt_no, 0) FROM hebi8_rollover_state WHERE id = 1`).Scan(&lastFoldedAttNo)
		}

		pRows, pErr := tx.QueryContext(ctx, `
			SELECT a.attempt_id, a.attempt_no, a.trigger_kind, a.state, COALESCE(a.trigger_payload_json, ''),
			       a.wb_session_id, s.runtime_state, s.locked
			FROM attempts a
			JOIN agent_sessions s ON s.wb_session_id = a.wb_session_id
			WHERE a.task_id = ? AND a.attempt_no < ?
			  AND a.wb_session_id IS NOT NULL AND TRIM(a.wb_session_id) != ''
			  AND a.trigger_kind != 'rollover_seal'
			ORDER BY a.attempt_no DESC
		`, taskID, latestAttNo)
		if pErr != nil {
			return nil, pErr
		}
		type prevCand struct {
			attID, trig, state, payload, sessID, runtimeState string
			attNo, locked                                     int
		}
		var cands []prevCand
		for pRows.Next() {
			var c prevCand
			if err := pRows.Scan(&c.attID, &c.attNo, &c.trig, &c.state, &c.payload, &c.sessID, &c.runtimeState, &c.locked); err != nil {
				pRows.Close()
				return nil, err
			}
			cands = append(cands, c)
		}
		if err := pRows.Err(); err != nil {
			pRows.Close()
			return nil, err
		}
		pRows.Close()

		var prevAttID, prevState, prevSessID string
		var prevAttNo int
		foundPrev := false
		for _, c := range cands {
			if c.trig == string(protocol.TriggerRolloverRenew) {
				committed, _ := inspectRolloverRenewCommitmentTx(ctx, tx, taskID, c.state, c.locked, c.runtimeState, c.payload)
				if !committed {
					continue
				}
			}
			prevAttID = c.attID
			prevAttNo = c.attNo
			prevState = c.state
			prevSessID = strings.TrimSpace(c.sessID)
			foundPrev = true
			break
		}
		if !foundPrev || prevSessID == "" || prevAttNo <= deltaFloorAttNo || prevAttNo <= lastFoldedAttNo || prevState == string(protocol.AttemptNeedsVerification) {
			return nil, nil
		}
		var boundaryAfterPrev int
		_ = tx.QueryRowContext(ctx, `
			SELECT COUNT(*)
			FROM events e
			WHERE e.task_id = ? AND e.kind IN ('hebi8.folded', 'task.project_bound')
			  AND e.seq > COALESCE((SELECT MAX(seq) FROM events WHERE task_id = ? AND attempt_id = ?), 0)
		`, taskID, taskID, prevAttID).Scan(&boundaryAfterPrev)
		if boundaryAfterPrev > 0 {
			return nil, nil
		}
		sessID = prevSessID
	} else if sessID == "" || runtimeState == "" || locked != 0 || runtimeState == string(protocol.SessionDead) {
		// Session was rolled over, locked, or closed (e.g. Hebi8 manual fold / needs_verification);
		// never fall back to task-wide history even if a later manual_import attempt has no wb_session_id.
		return nil, nil
	}

	type rawUsageRow struct {
		attID       string
		trigKind    string
		attState    string
		trigPayload string
		sessRuntime string
		sessLocked  int
		payloadRaw  string
		createdAt   int64
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT COALESCE(e.attempt_id, ''), a.trigger_kind, a.state, COALESCE(a.trigger_payload_json, ''),
		       s.runtime_state, s.locked, e.payload_json, e.created_at
		FROM events e
		JOIN attempts a ON a.attempt_id = e.attempt_id
		JOIN agent_sessions s ON s.wb_session_id = a.wb_session_id
		WHERE e.task_id = ? AND e.kind = ? AND a.wb_session_id = ?
		  AND a.trigger_kind != 'rollover_seal'
		  AND a.state != 'expired'
		  AND COALESCE(json_extract(e.payload_json, '$.late_arrival'), 0) = 0
		ORDER BY e.seq DESC
		LIMIT 20
	`, taskID, string(protocol.EventACPUsage), sessID)
	if err != nil {
		return nil, err
	}
	var usageRows []rawUsageRow
	for rows.Next() {
		var r rawUsageRow
		if err := rows.Scan(&r.attID, &r.trigKind, &r.attState, &r.trigPayload, &r.sessRuntime, &r.sessLocked, &r.payloadRaw, &r.createdAt); err != nil {
			rows.Close()
			return nil, err
		}
		usageRows = append(usageRows, r)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()

	for _, r := range usageRows {
		var doc struct {
			Used int64 `json:"used"`
			Size int64 `json:"size"`
		}
		if json.Unmarshal([]byte(r.payloadRaw), &doc) != nil || doc.Size <= 0 {
			continue
		}
		updatedAt := r.createdAt
		if r.trigKind == string(protocol.TriggerRolloverRenew) {
			committed, doneAt := inspectRolloverRenewCommitmentTx(ctx, tx, taskID, r.attState, r.sessLocked, r.sessRuntime, r.trigPayload)
			if !committed {
				continue
			}
			if doneAt > updatedAt {
				updatedAt = doneAt
			}
		}
		return &protocol.ContextUsage{
			Used:      doc.Used,
			Size:      doc.Size,
			AttemptID: r.attID,
			UpdatedAt: updatedAt,
		}, nil
	}
	return nil, nil
}

func stripChildReceiptRefsForDisplay(raw string) string {
	if raw == "" {
		return ""
	}
	lines := strings.Split(raw, "\n")
	kept := make([]string, 0, len(lines))
	inBarrier := false
	for _, line := range lines {
		if strings.HasPrefix(line, "- [子会话回执]") || strings.HasPrefix(line, "- [并行子会话批次回执") {
			inBarrier = strings.HasPrefix(line, "- [并行子会话批次回执")
			continue
		}
		if inBarrier && strings.HasPrefix(line, "  · ") {
			continue
		}
		inBarrier = false
		kept = append(kept, line)
	}
	joined := strings.TrimSpace(strings.Join(kept, "\n"))
	if joined == "" {
		return raw
	}
	return joined
}

func extractBoundedPromptText(triggerPayloadJSON string) string {
	return extractBoundedPromptTextForTrigger("", triggerPayloadJSON)
}

func extractBoundedPromptTextForTrigger(trigger protocol.TriggerKind, triggerPayloadJSON string) string {
	if strings.TrimSpace(triggerPayloadJSON) == "" {
		return ""
	}
	var tp map[string]any
	if err := json.Unmarshal([]byte(triggerPayloadJSON), &tp); err != nil {
		return ""
	}
	prompt, _ := tp["prompt"].(string)
	prompt = strings.TrimSpace(prompt)
	if prompt == "" {
		prompt, _ = tp["goal"].(string)
		prompt = strings.TrimSpace(prompt)
	}
	if trigger != protocol.TriggerChildResult && prompt != "" {
		_, hasCR := tp["childResults"]
		_, hasSingleCR := tp["childResult"]
		if hasCR || hasSingleCR {
			prompt = stripChildReceiptRefsForDisplay(prompt)
		}
	}
	return truncatePromptText(prompt)
}

func extractReferencedTasks(triggerPayloadJSON string) []protocol.ReferencedTaskMeta {
	if strings.TrimSpace(triggerPayloadJSON) == "" {
		return nil
	}
	var doc struct {
		RefTasks []protocol.ReferencedTaskMeta `json:"refTasks"`
	}
	if err := json.Unmarshal([]byte(triggerPayloadJSON), &doc); err != nil || len(doc.RefTasks) == 0 {
		return nil
	}
	return doc.RefTasks
}

func extractChildResultMeta(triggerPayloadJSON string) *protocol.ChildResultMeta {
	if strings.TrimSpace(triggerPayloadJSON) == "" {
		return nil
	}
	var doc struct {
		ChildResult *protocol.ChildResultMeta `json:"childResult"`
	}
	if err := json.Unmarshal([]byte(triggerPayloadJSON), &doc); err != nil || doc.ChildResult == nil || doc.ChildResult.ChildTaskID == "" {
		return nil
	}
	return doc.ChildResult
}

func extractChildResultsMeta(triggerPayloadJSON string) []protocol.ChildResultMeta {
	if strings.TrimSpace(triggerPayloadJSON) == "" {
		return nil
	}
	var doc struct {
		ChildResults []protocol.ChildResultMeta `json:"childResults"`
	}
	if err := json.Unmarshal([]byte(triggerPayloadJSON), &doc); err != nil || len(doc.ChildResults) == 0 {
		return nil
	}
	return doc.ChildResults
}

func extractDelegatedOrigin(triggerPayloadJSON string) (string, string) {
	if strings.TrimSpace(triggerPayloadJSON) == "" {
		return "", ""
	}
	var doc struct {
		DelegatedFromTaskID string `json:"delegatedFromTaskId"`
		DelegatedRelation   string `json:"delegatedRelation"`
	}
	if err := json.Unmarshal([]byte(triggerPayloadJSON), &doc); err != nil {
		return "", ""
	}
	return strings.TrimSpace(doc.DelegatedFromTaskID), strings.TrimSpace(doc.DelegatedRelation)
}

// ListRecentTasksOptions configures server-side filtering, sorting, and archived metadata counts for GET /api/tasks.
type ListRecentTasksOptions struct {
	Limit          int
	Query          string
	ExcludeProject string
	ProjectID      string
	MachineID      string
	ArchivedFilter string // "active" | "only" | "all"
	Sort           string // "archived_at" | "updated_at" | "title"
	TopLevelOnly   bool
}

// ListRecentTasksResult returns filtered/sorted tasks and (for archived=only) full untruncated top-level counts.
type ListRecentTasksResult struct {
	Tasks         []protocol.TaskSummary
	ProjectCounts map[string]int
	MachineCounts map[string]int
	TotalCount    int
}

// ListRecentTasks returns recent non-archived tasks across all projects ordered by recency.
func (s *Store) ListRecentTasks(ctx context.Context, limit int) ([]protocol.TaskSummary, error) {
	return s.ListRecentTasksFiltered(ctx, limit, "", "", "", "active")
}

// ListRecentTasksFiltered returns recent tasks filtered by optional search keyword
// (matching title, goal, project_id, or project display_name), optional excluded project ID,
// optional included projectId, and archivedFilter ("active" | "only" | "all", default "active").
func (s *Store) ListRecentTasksFiltered(ctx context.Context, limit int, query, excludeProject, projectID, archivedFilter string) ([]protocol.TaskSummary, error) {
	res, err := s.ListRecentTasksWithMeta(ctx, ListRecentTasksOptions{
		Limit:          limit,
		Query:          query,
		ExcludeProject: excludeProject,
		ProjectID:      projectID,
		ArchivedFilter: archivedFilter,
	})
	return res.Tasks, err
}

// An archived task usually has no active attempt. The last execution can also move machines.
const latestAttemptMachineSQL = `(SELECT last.machine_id FROM attempts last
	WHERE last.task_id = t.task_id ORDER BY last.attempt_no DESC LIMIT 1)`

// ListRecentTasksWithMeta filters and sorts tasks in SQL before LIMIT, and when archivedFilter=="only"
// computes untruncated top-level archived counts by project and machine inside the same read transaction.
func (s *Store) ListRecentTasksWithMeta(ctx context.Context, opts ListRecentTasksOptions) (ListRecentTasksResult, error) {
	limit := opts.Limit
	if limit <= 0 {
		limit = 80
	}
	if limit > 200 {
		limit = 200
	}
	q := strings.ToLower(strings.TrimSpace(opts.Query))
	excludeProject := strings.TrimSpace(opts.ExcludeProject)
	projectID := strings.TrimSpace(opts.ProjectID)
	archivedFilter := strings.TrimSpace(opts.ArchivedFilter)
	sortKey := strings.ToLower(strings.TrimSpace(opts.Sort))
	isArchivedOnly := strings.EqualFold(archivedFilter, "only")

	res := ListRecentTasksResult{
		Tasks: []protocol.TaskSummary{},
	}
	if isArchivedOnly {
		res.ProjectCounts = map[string]int{}
		res.MachineCounts = map[string]int{}
	}

	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		var sb strings.Builder
		sb.WriteString(taskSummarySelectSQL)
		sb.WriteString(` LEFT JOIN projects p ON p.project_id = t.project_id`)
		sb.WriteString(` WHERE ` + archivedFilterSQL(archivedFilter))
		args := []any{}
		if opts.TopLevelOnly {
			sb.WriteString(` AND (t.parent_task_id IS NULL OR t.parent_task_id = '')`)
		}
		if projectID != "" {
			sb.WriteString(` AND t.project_id = ?`)
			args = append(args, projectID)
		}
		if machineID := strings.TrimSpace(opts.MachineID); machineID != "" {
			sb.WriteString(` AND ` + latestAttemptMachineSQL + ` = ?`)
			args = append(args, machineID)
		}
		if excludeProject != "" {
			sb.WriteString(` AND t.project_id != ?`)
			args = append(args, excludeProject)
		}
		if q != "" {
			escaped := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(q)
			like := "%" + escaped + "%"
			sb.WriteString(` AND (LOWER(t.title) LIKE ? ESCAPE '\' OR LOWER(t.goal) LIKE ? ESCAPE '\' OR LOWER(t.project_id) LIKE ? ESCAPE '\' OR LOWER(COALESCE(p.display_name, '')) LIKE ? ESCAPE '\')`)
			args = append(args, like, like, like, like)
		}
		switch sortKey {
		case "title":
			sb.WriteString(` ORDER BY LOWER(COALESCE(NULLIF(TRIM(t.title), ''), NULLIF(TRIM(t.goal), ''), t.task_id)) ASC, t.updated_at DESC LIMIT ?`)
		case "updated_at":
			sb.WriteString(` ORDER BY t.updated_at DESC LIMIT ?`)
		case "archived_at":
			sb.WriteString(` ORDER BY COALESCE(t.archived_at, t.updated_at) DESC, t.updated_at DESC LIMIT ?`)
		default:
			if isArchivedOnly {
				sb.WriteString(` ORDER BY COALESCE(t.archived_at, t.updated_at) DESC, t.updated_at DESC LIMIT ?`)
			} else {
				sb.WriteString(` ORDER BY t.updated_at DESC LIMIT ?`)
			}
		}
		args = append(args, limit)

		rows, err := tx.QueryContext(ctx, sb.String(), args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			ts, err := scanTaskSummary(rows)
			if err != nil {
				return err
			}
			res.Tasks = append(res.Tasks, ts)
		}
		if err := rows.Err(); err != nil {
			return err
		}

		if isArchivedOnly {
			var csb strings.Builder
			csb.WriteString(`SELECT t.project_id, ` + latestAttemptMachineSQL + ` AS last_machine_id, COUNT(*)
				FROM tasks t WHERE t.archived_at IS NOT NULL AND (t.parent_task_id IS NULL OR t.parent_task_id = '')`)
			cArgs := []any{}
			if excludeProject != "" {
				csb.WriteString(` AND t.project_id != ?`)
				cArgs = append(cArgs, excludeProject)
			}
			csb.WriteString(` GROUP BY t.project_id, last_machine_id`)
			cRows, err := tx.QueryContext(ctx, csb.String(), cArgs...)
			if err != nil {
				return err
			}
			defer cRows.Close()
			for cRows.Next() {
				var pid string
				var machine sql.NullString
				var cnt int
				if err := cRows.Scan(&pid, &machine, &cnt); err != nil {
					return err
				}
				res.ProjectCounts[pid] += cnt
				if machine.Valid {
					res.MachineCounts[machine.String] += cnt
				}
				res.TotalCount += cnt
			}
			if err := cRows.Err(); err != nil {
				return err
			}
		}
		return nil
	})
	return res, err
}

func truncatePromptText(prompt string) string {
	prompt = strings.TrimSpace(prompt)
	if prompt == "" {
		return ""
	}
	const maxRunes = 2000
	runes := []rune(prompt)
	if len(runes) > maxRunes {
		return string(runes[:maxRunes]) + "…"
	}
	return prompt
}

func scanAttemptView(scanner interface{ Scan(...any) error }) (protocol.AttemptView, error) {
	var a protocol.AttemptView
	var adapter, trigger, triggerPayloadJSON, state string
	var partID, locationID, isolation, folderChangesJSON, tokenUsageJSON sql.NullString
	var worktree, baseSHA, outDlv, compSrc, errCode, errDetail, execDisp, lateTerm sql.NullString
	var finishedAt sql.NullInt64
	if err := scanner.Scan(
		&a.AttemptID, &a.TaskID, &a.ProjectID, &a.AttemptNo, &a.MachineID, &adapter,
		&partID, &locationID, &isolation, &folderChangesJSON, &tokenUsageJSON,
		&trigger, &triggerPayloadJSON, &worktree, &baseSHA, &outDlv,
		&state, &compSrc, &errCode, &errDetail,
		&execDisp, &lateTerm, &a.LateCompletedAt,
		&a.DispatchedAt, &a.RunnerReceivedAt, &a.LastRenewedAt, &a.PendingOutboxAt, &a.ReconciledAt,
		&a.StartedAt, &finishedAt,
	); err != nil {
		return a, err
	}
	a.Adapter = protocol.Adapter(adapter)
	if partID.Valid {
		a.PartID = partID.String
	}
	if locationID.Valid {
		a.LocationID = locationID.String
	}
	if isolation.Valid {
		a.Isolation = protocol.LocationIsolation(isolation.String)
	}
	if folderChangesJSON.Valid && strings.TrimSpace(folderChangesJSON.String) != "" {
		var fc protocol.FolderChangesSummary
		if json.Unmarshal([]byte(folderChangesJSON.String), &fc) == nil {
			a.FolderChanges = &fc
		}
	}
	if tokenUsageJSON.Valid && strings.TrimSpace(tokenUsageJSON.String) != "" {
		var tu protocol.TokenUsage
		if json.Unmarshal([]byte(tokenUsageJSON.String), &tu) == nil &&
			(tu.Input > 0 || tu.Output > 0 || tu.CachedRead > 0 || tu.Thought > 0) {
			a.TokenUsage = &tu
		}
	}
	a.TriggerKind = protocol.TriggerKind(trigger)
	a.PromptText = extractBoundedPromptTextForTrigger(a.TriggerKind, triggerPayloadJSON)
	a.RefTasks = extractReferencedTasks(triggerPayloadJSON)
	a.ChildResult = extractChildResultMeta(triggerPayloadJSON)
	a.ChildResults = extractChildResultsMeta(triggerPayloadJSON)
	a.DelegatedFromTaskID, a.DelegatedRelation = extractDelegatedOrigin(triggerPayloadJSON)
	a.State = protocol.AttemptState(state)
	if worktree.Valid {
		a.WorktreePath = worktree.String
	}
	if baseSHA.Valid {
		a.BaseSHA = baseSHA.String
	}
	if outDlv.Valid {
		a.OutputDeliveryID = outDlv.String
	}
	if compSrc.Valid {
		cs := protocol.CompletionSource(compSrc.String)
		a.CompletionSource = &cs
	}
	if errCode.Valid {
		a.ErrorCode = errCode.String
	}
	if errDetail.Valid {
		a.ErrorDetail = errDetail.String
	}
	if execDisp.Valid && execDisp.String != "" {
		a.ExecutionDisposition = protocol.AttemptExecutionDisposition(execDisp.String)
	}
	if lateTerm.Valid && lateTerm.String != "" {
		a.LateTerminalState = protocol.AttemptState(lateTerm.String)
	}
	if finishedAt.Valid {
		v := finishedAt.Int64
		a.FinishedAt = &v
	}
	return a, nil
}

func scanDeliveryView(scanner interface{ Scan(...any) error }) (protocol.DeliveryView, error) {
	var d protocol.DeliveryView
	var kind, manifestJSON, ryugiState string
	var frozenDir sql.NullString
	var lateArrival, pinned int
	if err := scanner.Scan(
		&d.DeliveryID, &d.ProjectID, &d.TaskID, &d.AttemptID, &d.SourceMachineID,
		&d.RepoIdentity, &d.BaseSHA, &d.HeadSHA, &d.GitRef, &kind, &d.Summary,
		&manifestJSON, &frozenDir, &ryugiState,
		&lateArrival, &pinned, &d.CreatedAt, &d.OpenAnnotations,
	); err != nil {
		return d, err
	}
	d.Kind = protocol.DeliveryKind(kind)
	d.RyugiSyncState = protocol.RyugiSyncState(ryugiState)
	d.LateArrival = lateArrival != 0
	d.Pinned = pinned != 0
	if frozenDir.Valid {
		d.FrozenSnapshotDir = frozenDir.String
	}
	_ = json.Unmarshal([]byte(manifestJSON), &d.Manifest)
	return d, nil
}

func scanRyugiBinding(scanner interface{ Scan(...any) error }) (protocol.RyugiBindingView, error) {
	var b protocol.RyugiBindingView
	var lastThread, lastChanges sql.NullString
	var active int
	if err := scanner.Scan(
		&b.BindingID, &b.DeliveryID, &b.ProjectID, &b.TaskID, &b.FrozenProjectDir,
		&b.ArtifactLocator, &b.DerivedArtifactID, &b.OpenURL,
		&lastThread, &lastChanges, &active, &b.CreatedAt, &b.UpdatedAt,
	); err != nil {
		return b, err
	}
	if lastThread.Valid {
		b.LastThreadReceipt = lastThread.String
	}
	if lastChanges.Valid {
		b.LastChangesReceipt = lastChanges.String
	}
	b.Active = active != 0
	return b, nil
}

func scanAnnotationView(scanner interface{ Scan(...any) error }) (protocol.AnnotationView, error) {
	var an protocol.AnnotationView
	var source, anchorJSON, status string
	var extKey, trigAtt, resDlv, resNote sql.NullString
	var resolvedAt sql.NullInt64
	if err := scanner.Scan(
		&an.AnnotationID, &an.ProjectID, &an.TaskID, &an.DeliveryID,
		&source, &extKey, &anchorJSON, &an.Body, &status,
		&trigAtt, &resDlv, &resNote, &an.CreatedAt, &resolvedAt,
	); err != nil {
		return an, err
	}
	an.Source = protocol.AnnotationSource(source)
	an.Status = protocol.AnnotationStatus(status)
	if extKey.Valid {
		an.ExternalKey = extKey.String
	}
	if trigAtt.Valid {
		an.TriggeredAttemptID = trigAtt.String
	}
	if resDlv.Valid {
		an.ResolutionDeliveryID = resDlv.String
	}
	if resNote.Valid {
		an.ResolutionNote = resNote.String
	}
	if resolvedAt.Valid {
		v := resolvedAt.Int64
		an.ResolvedAt = &v
	}
	_ = json.Unmarshal([]byte(anchorJSON), &an.Anchor)
	return an, nil
}

func scanEventRecord(scanner interface{ Scan(...any) error }) (protocol.EventRecord, error) {
	var ev protocol.EventRecord
	var projectID, taskID, attemptID sql.NullString
	var actorKind, kind, vis, payloadJSON string
	if err := scanner.Scan(
		&ev.Seq, &ev.EventID, &ev.StreamID, &projectID, &taskID, &attemptID,
		&actorKind, &ev.ActorID, &kind, &vis, &payloadJSON, &ev.CreatedAt,
	); err != nil {
		return ev, err
	}
	ev.ActorKind = protocol.ActorKind(actorKind)
	ev.Kind = protocol.EventKind(kind)
	ev.Visibility = protocol.EventVisibility(vis)
	if projectID.Valid {
		ev.ProjectID = projectID.String
	}
	if taskID.Valid {
		ev.TaskID = taskID.String
	}
	if attemptID.Valid {
		ev.AttemptID = attemptID.String
	}
	ev.Payload = map[string]any{}
	_ = json.Unmarshal([]byte(payloadJSON), &ev.Payload)
	return ev, nil
}

// ManualImportParams contains validated inputs for atomic Phase 0 manual delivery import.
type ManualImportParams struct {
	DeliveryID      string
	ProjectID       string
	TaskID          string
	Title           string
	Summary         string
	SourceMachineID string
	RepoIdentity    string
	BaseSHA         string
	HeadSHA         string
	GitRef          string
	Kind            protocol.DeliveryKind
	Manifest        protocol.DeliveryManifest
	WorktreePath    string
	IdempotencyKey  string
	ActorID         string
}

// ManualImportResult holds all created rows and emitted events for WS fan-out.
type ManualImportResult struct {
	Task      protocol.TaskSummary
	Attempt   protocol.AttemptView
	Delivery  protocol.DeliveryView
	InboxItem protocol.InboxItemView
	Created   bool
	Events    []protocol.EventRecord
}

// CreateManualImportDelivery atomically creates/updates a manual Task, a manual Attempt,
// an immutable Delivery, unified timeline/inbox events, and a delivery_review inbox card.
// Re-submitting the same deliveryId with identical immutable fields is idempotent (Created=false);
// any mismatch in projectId/taskId/baseSha/headSha/gitRef returns ErrConflict.
func (s *Store) CreateManualImportDelivery(ctx context.Context, p ManualImportParams) (ManualImportResult, error) {
	var res ManualImportResult
	now := time.Now().UnixMilli()

	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		resolvedKind := resolveDeliveryKind(p.Kind, p.Manifest)

		// Check if delivery already exists (strict immutable metadata + canonical manifest validation)
		var existingProjectID, existingTaskID, existingAttemptID, existingBaseSHA, existingHeadSHA, existingGitRef, existingKind, existingSummary, existingManifestJSON string
		err := tx.QueryRowContext(ctx, `
			SELECT project_id, task_id, attempt_id, base_sha, head_sha, git_ref, kind, summary, manifest_json
			FROM deliveries WHERE delivery_id = ?
		`, p.DeliveryID).Scan(
			&existingProjectID, &existingTaskID, &existingAttemptID,
			&existingBaseSHA, &existingHeadSHA, &existingGitRef,
			&existingKind, &existingSummary, &existingManifestJSON,
		)
		if err == nil {
			var existingManifest protocol.DeliveryManifest
			_ = json.Unmarshal([]byte(existingManifestJSON), &existingManifest)
			if existingProjectID != p.ProjectID ||
				(p.TaskID != "" && existingTaskID != p.TaskID) ||
				existingBaseSHA != p.BaseSHA ||
				existingHeadSHA != p.HeadSHA ||
				existingGitRef != p.GitRef ||
				existingKind != string(resolvedKind) ||
				existingSummary != p.Summary ||
				canonicalManifestJSON(existingManifest) != canonicalManifestJSON(p.Manifest) {
				return fmt.Errorf("%w: delivery %s already exists with different immutable metadata", ErrConflict, p.DeliveryID)
			}
			res.Created = false
			return loadManualImportExisting(ctx, tx, existingTaskID, existingAttemptID, p.DeliveryID, &res)
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}

		// Atomically reject reusing a delivery_id whose previous frozen snapshot still awaits cleanup.
		if err := checkDeliveryCleanupPendingTx(ctx, tx, p.DeliveryID); err != nil {
			return err
		}

		// Verify and increment ref_count once per distinct blob sha256 referenced by this new delivery
		distinctBlobs := map[string]int64{}
		for _, b := range p.Manifest.Blobs {
			if prevSize, dup := distinctBlobs[b.SHA256]; dup && prevSize != b.Size {
				return fmt.Errorf("%w: conflicting sizes for blob %s", ErrBlobMismatch, b.SHA256)
			}
			distinctBlobs[b.SHA256] = b.Size
		}
		for sha, expectedSize := range distinctBlobs {
			var actualSize int64
			err := tx.QueryRowContext(ctx, `SELECT size_bytes FROM delivery_blobs WHERE sha256 = ?`, sha).Scan(&actualSize)
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("%w: blob %s not uploaded", ErrBlobMismatch, sha)
			}
			if err != nil {
				return err
			}
			if actualSize != expectedSize {
				return fmt.Errorf("%w: blob %s size mismatch (stored=%d manifest=%d)", ErrBlobMismatch, sha, actualSize, expectedSize)
			}
			if _, err := tx.ExecContext(ctx, `UPDATE delivery_blobs SET ref_count = ref_count + 1 WHERE sha256 = ?`, sha); err != nil {
				return err
			}
		}

		// Ensure source machine exists; if omitted, pick first local_ws machine or any machine.
		machineID := p.SourceMachineID
		if machineID == "" {
			err := tx.QueryRowContext(ctx, `
				SELECT machine_id FROM machines
				ORDER BY CASE WHEN transport_mode = 'local_ws' THEN 0 ELSE 1 END, machine_id ASC
				LIMIT 1
			`).Scan(&machineID)
			if errors.Is(err, sql.ErrNoRows) {
				machineID = "hub-node"
				_, err = tx.ExecContext(ctx, `
					INSERT INTO machines (machine_id, transport_mode, status, capabilities_json, resources_json, last_seen_at, updated_at)
					VALUES (?, 'local_ws', 'online', '["primary-dev"]', '{}', ?, ?)
				`, machineID, now, now)
				if err != nil {
					return fmt.Errorf("auto-register default machine: %w", err)
				}
			} else if err != nil {
				return err
			}
		} else {
			var exists string
			err := tx.QueryRowContext(ctx, `SELECT machine_id FROM machines WHERE machine_id = ?`, machineID).Scan(&exists)
			if errors.Is(err, sql.ErrNoRows) {
				_, err = tx.ExecContext(ctx, `
					INSERT INTO machines (machine_id, transport_mode, status, capabilities_json, resources_json, last_seen_at, updated_at)
					VALUES (?, 'local_ws', 'online', '["primary-dev"]', '{}', ?, ?)
				`, machineID, now, now)
				if err != nil {
					return fmt.Errorf("register source machine %s: %w", machineID, err)
				}
			} else if err != nil {
				return err
			}
		}

		taskID := p.TaskID
		createdNewTask := false
		if taskID != "" {
			var ownerProject string
			err := tx.QueryRowContext(ctx, `SELECT project_id FROM tasks WHERE task_id = ?`, taskID).Scan(&ownerProject)
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("%w: task %s", ErrNotFound, taskID)
			}
			if err != nil {
				return err
			}
			if ownerProject != p.ProjectID {
				return fmt.Errorf("%w: task %s belongs to project %s, not %s", ErrOwnershipMismatch, taskID, ownerProject, p.ProjectID)
			}
		} else {
			taskID = newID("tsk")
			createdNewTask = true
			title := strings.TrimSpace(p.Title)
			if title == "" {
				title = strings.TrimSpace(p.Summary)
			}
			if title == "" {
				title = "Manual Delivery " + p.DeliveryID
			}
			if len(title) > 120 {
				title = title[:120]
			}
			goal := strings.TrimSpace(p.Summary)
			if goal == "" {
				goal = title
			}
			var idemp any
			if p.IdempotencyKey != "" {
				idemp = p.IdempotencyKey
			}
			_, err := tx.ExecContext(ctx, `
				INSERT INTO tasks (
					task_id, project_id, title, goal, required_capability, required_resources,
					preferred_adapter, desired_config_json, state, created_by, idempotency_key,
					version, created_at, updated_at
				) VALUES (?, ?, ?, ?, 'primary-dev', '[]', 'manual', '{}', 'in_review', 'cli', ?, 1, ?, ?)
			`, taskID, p.ProjectID, title, goal, idemp, now, now)
			if err != nil {
				return fmt.Errorf("insert manual task: %w", err)
			}
		}

		var nextAttemptNo int
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(attempt_no), 0) + 1 FROM attempts WHERE task_id = ?`, taskID).Scan(&nextAttemptNo); err != nil {
			return err
		}

		attemptID := newID("att")
		leaseToken := randomHex(16)
		var worktreeVal any
		if p.WorktreePath != "" {
			worktreeVal = p.WorktreePath
		}
		_, err = tx.ExecContext(ctx, `
			INSERT INTO attempts (
				attempt_id, task_id, project_id, attempt_no, machine_id, adapter,
				trigger_kind, trigger_payload_json, worktree_path, base_sha, output_delivery_id,
				state, completion_source, lease_token, lease_expires_at, started_at, finished_at
			) VALUES (?, ?, ?, ?, ?, 'manual', 'manual_import', '{}', ?, ?, ?, 'succeeded', 'manual_import', ?, ?, ?, ?)
		`, attemptID, taskID, p.ProjectID, nextAttemptNo, machineID, worktreeVal, p.BaseSHA, p.DeliveryID, leaseToken, now, now, now)
		if err != nil {
			return fmt.Errorf("insert manual attempt: %w", err)
		}

		ryugiSyncState := protocol.RyugiSyncNone
		if len(p.Manifest.RyugiArtifacts) > 0 {
			ryugiSyncState = protocol.RyugiSyncPending
		}

		kind := resolvedKind

		manifestBytes, err := json.Marshal(normalizeManifest(p.Manifest))
		if err != nil {
			return err
		}

		_, err = tx.ExecContext(ctx, `
			INSERT INTO deliveries (
				delivery_id, project_id, task_id, attempt_id, source_machine_id,
				repo_identity, base_sha, head_sha, git_ref, kind, summary,
				manifest_json, verified_machines_json, ryugi_sync_state, late_arrival, pinned, created_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, '{}', ?, 0, 1, ?)
		`, p.DeliveryID, p.ProjectID, taskID, attemptID, machineID,
			p.RepoIdentity, p.BaseSHA, p.HeadSHA, p.GitRef, string(kind), p.Summary,
			string(manifestBytes), string(ryugiSyncState), now)
		if err != nil {
			return fmt.Errorf("insert delivery: %w", err)
		}

		// Update task pointers & state
		_, err = tx.ExecContext(ctx, `
			UPDATE tasks
			SET state = 'in_review', latest_delivery_id = ?, version = version + 1,
			    ready_version = ready_version + 1, updated_at = MAX(?, updated_at + 1)
			WHERE task_id = ?
		`, p.DeliveryID, now, taskID)
		if err != nil {
			return fmt.Errorf("update task latest_delivery_id: %w", err)
		}

		actorID := p.ActorID
		if actorID == "" {
			actorID = "orbit-cli"
		}

		if createdNewTask {
			ev, err := insertEventTx(ctx, tx, eventInsert{
				StreamID:   "task:" + taskID,
				ProjectID:  p.ProjectID,
				TaskID:     taskID,
				ActorKind:  protocol.ActorHuman,
				ActorID:    actorID,
				Kind:       protocol.EventTaskCreated,
				Visibility: protocol.VisibilityTimeline,
				Payload: map[string]any{
					"title":   p.Title,
					"summary": p.Summary,
					"adapter": protocol.AdapterManual,
				},
				CreatedAt: now,
			})
			if err != nil {
				return err
			}
			res.Events = append(res.Events, ev)
		}

		evPub, err := insertEventTx(ctx, tx, eventInsert{
			StreamID:   "task:" + taskID,
			ProjectID:  p.ProjectID,
			TaskID:     taskID,
			AttemptID:  attemptID,
			ActorKind:  protocol.ActorHuman,
			ActorID:    actorID,
			Kind:       protocol.EventDeliveryPublished,
			Visibility: protocol.VisibilityInbox,
			Payload: map[string]any{
				"deliveryId":     p.DeliveryID,
				"baseSha":        p.BaseSHA,
				"headSha":        p.HeadSHA,
				"filesChanged":   p.Manifest.FilesChanged,
				"insertions":     p.Manifest.Insertions,
				"deletions":      p.Manifest.Deletions,
				"ryugiArtifacts": p.Manifest.RyugiArtifacts,
				"summary":        p.Summary,
			},
			CreatedAt: now,
		})
		if err != nil {
			return err
		}
		res.Events = append(res.Events, evPub)
		if err := upsertHumanParticipatedTaskTx(ctx, tx, taskID, now); err != nil {
			return err
		}
		manualSum := fmt.Sprintf("手动导入交付 %s", p.DeliveryID)
		if s := compactOneLineSummary(p.Summary, 200); s != "" {
			manualSum += ": " + s
		}
		if err := touchHumanParticipatedEventTx(ctx, tx, taskID, evPub.Seq, manualSum); err != nil {
			return err
		}

		// Upsert deterministic delivery_review inbox item in the SAME transaction
		inboxID := "inb:dlv:" + p.DeliveryID
		shortHead := p.HeadSHA
		if len(shortHead) > 7 {
			shortHead = shortHead[:7]
		}
		inboxTitle := fmt.Sprintf("待审交付 · %s (%s)", p.ProjectID, shortHead)
		inboxSummary := p.Summary
		if inboxSummary == "" {
			inboxSummary = fmt.Sprintf("+%d -%d · %d files", p.Manifest.Insertions, p.Manifest.Deletions, p.Manifest.FilesChanged)
		}
		_, err = tx.ExecContext(ctx, `
			INSERT INTO inbox_items (
				inbox_id, project_id, task_id, category, ref_id, title, summary,
				priority, state, created_at, updated_at
			) VALUES (?, ?, ?, 'delivery_review', ?, ?, ?, 2, 'open', ?, ?)
			ON CONFLICT(inbox_id) DO UPDATE SET
				title = excluded.title,
				summary = excluded.summary,
				state = 'open',
				updated_at = excluded.updated_at,
				resolved_at = NULL
		`, inboxID, p.ProjectID, taskID, p.DeliveryID, inboxTitle, inboxSummary, now, now)
		if err != nil {
			return fmt.Errorf("upsert inbox_items: %w", err)
		}

		res.Created = true
		return loadManualImportExisting(ctx, tx, taskID, attemptID, p.DeliveryID, &res)
	})
	return res, err
}

func loadManualImportExisting(ctx context.Context, tx *sql.Tx, taskID, attemptID, deliveryID string, res *ManualImportResult) error {
	row := tx.QueryRowContext(ctx, taskSummarySelectSQL+`
		WHERE t.task_id = ?
	`, taskID)
	task, err := scanTaskSummary(row)
	if err != nil {
		return err
	}
	res.Task = task

	aRow := tx.QueryRowContext(ctx, `
		SELECT attempt_id, task_id, project_id, attempt_no, machine_id, adapter,
		       part_id, location_id, isolation, folder_changes_json, token_usage_json,
		       trigger_kind, trigger_payload_json, worktree_path, base_sha, output_delivery_id,
		       state, completion_source, error_code, error_detail,
		       execution_disposition, late_terminal_state, late_completed_at,
		       dispatched_at, runner_received_at, last_renewed_at, pending_outbox_at, reconciled_at,
		       started_at, finished_at
		FROM attempts WHERE attempt_id = ?
	`, attemptID)
	att, err := scanAttemptView(aRow)
	if err != nil {
		return err
	}
	res.Attempt = att

	dRow := tx.QueryRowContext(ctx, `
		SELECT d.delivery_id, d.project_id, d.task_id, d.attempt_id, d.source_machine_id,
		       d.repo_identity, d.base_sha, d.head_sha, d.git_ref, d.kind, d.summary,
		       d.manifest_json, d.frozen_snapshot_dir, d.ryugi_sync_state,
		       d.late_arrival, d.pinned, d.created_at,
		       (SELECT COUNT(*) FROM annotations an WHERE an.delivery_id = d.delivery_id AND an.status = 'open') AS open_ann
		FROM deliveries d WHERE d.delivery_id = ?
	`, deliveryID)
	dlv, err := scanDeliveryView(dRow)
	if err != nil {
		return err
	}
	res.Delivery = dlv

	iRow := tx.QueryRowContext(ctx, `
		SELECT i.inbox_id, i.project_id, i.task_id, i.category, i.ref_id, i.title, i.summary,
		       i.priority, i.state, i.created_at, i.updated_at, i.resolved_at,
		       COALESCE(t.ready_version, 0), COALESCE(MIN(t.seen_ready_version, t.ready_version), 0)
		FROM inbox_items i
		LEFT JOIN tasks t ON t.task_id = i.task_id
		WHERE i.inbox_id = ?
	`, "inb:dlv:"+deliveryID)
	inbox, err := scanInboxItem(iRow)
	if err == nil {
		res.InboxItem = inbox
	}
	return nil
}

// GetDeliveryDetail loads a delivery, its Ryugi bindings, annotations, and owning project.
func (s *Store) GetDeliveryDetail(ctx context.Context, deliveryID string) (protocol.DeliveryView, []protocol.RyugiBindingView, []protocol.AnnotationView, protocol.ProjectView, error) {
	var dlv protocol.DeliveryView
	bindings := []protocol.RyugiBindingView{}
	annotations := []protocol.AnnotationView{}
	var proj protocol.ProjectView

	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		dRow := tx.QueryRowContext(ctx, `
			SELECT d.delivery_id, d.project_id, d.task_id, d.attempt_id, d.source_machine_id,
			       d.repo_identity, d.base_sha, d.head_sha, d.git_ref, d.kind, d.summary,
			       d.manifest_json, d.frozen_snapshot_dir, d.ryugi_sync_state,
			       d.late_arrival, d.pinned, d.created_at,
			       (SELECT COUNT(*) FROM annotations an WHERE an.delivery_id = d.delivery_id AND an.status = 'open') AS open_ann
			FROM deliveries d WHERE d.delivery_id = ?
		`, deliveryID)
		var err error
		dlv, err = scanDeliveryView(dRow)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}

		bRows, err := tx.QueryContext(ctx, `
			SELECT binding_id, delivery_id, project_id, task_id, frozen_project_dir,
			       artifact_locator, derived_artifact_id, open_url,
			       last_thread_receipt, last_changes_receipt, active, created_at, updated_at
			FROM ryugi_bindings
			WHERE delivery_id = ?
			ORDER BY artifact_locator ASC
		`, deliveryID)
		if err != nil {
			return err
		}
		defer bRows.Close()
		for bRows.Next() {
			b, err := scanRyugiBinding(bRows)
			if err != nil {
				return err
			}
			bindings = append(bindings, b)
		}
		if err := bRows.Err(); err != nil {
			return err
		}
		dlv.RyugiBindings = bindings

		anRows, err := tx.QueryContext(ctx, `
			SELECT annotation_id, project_id, task_id, delivery_id, source, external_key,
			       anchor_json, body, status, triggered_attempt_id, resolution_delivery_id,
			       resolution_note, created_at, resolved_at
			FROM annotations
			WHERE delivery_id = ?
			ORDER BY created_at ASC
		`, deliveryID)
		if err != nil {
			return err
		}
		defer anRows.Close()
		for anRows.Next() {
			an, err := scanAnnotationView(anRows)
			if err != nil {
				return err
			}
			annotations = append(annotations, an)
		}
		if err := anRows.Err(); err != nil {
			return err
		}

		var cfgJSON string
		var archived int
		err = tx.QueryRowContext(ctx, `
			SELECT project_id, display_name, repo_identity, default_branch,
			       mirror_bare_path, config_json, archived, updated_at
			FROM projects WHERE project_id = ?
		`, dlv.ProjectID).Scan(
			&proj.ProjectID, &proj.DisplayName, &proj.RepoIdentity, &proj.DefaultBranch,
			&proj.MirrorBarePath, &cfgJSON, &archived, &proj.UpdatedAt,
		)
		if err != nil {
			return err
		}
		proj.Archived = archived != 0
		var cfg protocol.ProjectConfig
		if err := json.Unmarshal([]byte(cfgJSON), &cfg); err == nil {
			proj.DefaultCapability = cfg.DefaultCapability
			proj.DefaultAdapter = cfg.DefaultAdapter
			proj.IDEScheme = cfg.IDEScheme
			proj.Anchors = cfg.Anchors
		}
		if proj.Anchors == nil {
			proj.Anchors = map[string]protocol.ProjectAnchorConfig{}
		}
		return nil
	})
	return dlv, bindings, annotations, proj, err
}

// CreateAnnotationParams defines inputs to create a delivery-anchored annotation.
type CreateAnnotationParams struct {
	DeliveryID     string
	ClaimedProject string
	ClaimedTask    string
	Source         protocol.AnnotationSource
	ExternalKey    string
	Anchor         protocol.AnnotationAnchor
	Body           string
	ActorKind      protocol.ActorKind
	ActorID        string
}

// CreateAnnotation derives authoritative project_id & task_id from delivery_id,
// rejects any contradictory claimed project/task, deduplicates by ExternalKey,
// and atomically emits annotation.created when newly created.
func (s *Store) CreateAnnotation(ctx context.Context, p CreateAnnotationParams) (protocol.AnnotationView, bool, *protocol.EventRecord, error) {
	var out protocol.AnnotationView
	var created bool
	var emitted *protocol.EventRecord
	now := time.Now().UnixMilli()

	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		var projectID, taskID string
		var lateArrival int
		err := tx.QueryRowContext(ctx, `
			SELECT project_id, task_id, COALESCE(late_arrival, 0) FROM deliveries WHERE delivery_id = ?
		`, p.DeliveryID).Scan(&projectID, &taskID, &lateArrival)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if lateArrival != 0 {
			return fmt.Errorf("%w: late-arrival delivery %s is read-only", ErrConflict, p.DeliveryID)
		}

		if p.ClaimedProject != "" && p.ClaimedProject != projectID {
			return fmt.Errorf("%w: delivery %s belongs to project %s, not %s", ErrOwnershipMismatch, p.DeliveryID, projectID, p.ClaimedProject)
		}
		if p.ClaimedTask != "" && p.ClaimedTask != taskID {
			return fmt.Errorf("%w: delivery %s belongs to task %s, not %s", ErrOwnershipMismatch, p.DeliveryID, taskID, p.ClaimedTask)
		}

		if p.ExternalKey != "" {
			row := tx.QueryRowContext(ctx, `
				SELECT annotation_id, project_id, task_id, delivery_id, source, external_key,
				       anchor_json, body, status, triggered_attempt_id, resolution_delivery_id,
				       resolution_note, created_at, resolved_at
				FROM annotations WHERE external_key = ?
			`, p.ExternalKey)
			existing, err := scanAnnotationView(row)
			if err == nil {
				if existing.DeliveryID != p.DeliveryID {
					return fmt.Errorf("%w: idempotency key already bound to another delivery", ErrConflict)
				}
				out = existing
				created = false
				return nil
			} else if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}

		source := p.Source
		if source == "" {
			source = protocol.AnnotationSourceDiffDrawer
		}
		if !source.IsValid() {
			return fmt.Errorf("invalid annotation source %q", source)
		}

		anchorBytes, err := json.Marshal(p.Anchor)
		if err != nil {
			return err
		}
		annID := newID("ann")
		var extKey any
		if p.ExternalKey != "" {
			extKey = p.ExternalKey
		}

		_, err = tx.ExecContext(ctx, `
			INSERT INTO annotations (
				annotation_id, project_id, task_id, delivery_id, source, external_key,
				anchor_json, body, status, created_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, 'open', ?)
		`, annID, projectID, taskID, p.DeliveryID, string(source), extKey, string(anchorBytes), p.Body, now)
		if err != nil {
			return err
		}

		actorKind := p.ActorKind
		if actorKind == "" {
			actorKind = protocol.ActorHuman
		}
		actorID := p.ActorID
		if source == protocol.AnnotationSourceRyugi && actorKind == protocol.ActorHuman {
			actorKind = protocol.ActorRyugi
			if actorID == "" {
				actorID = "ryugi-bridge"
			}
		} else if actorID == "" {
			actorID = string(actorKind)
		}

		ev, err := insertEventTx(ctx, tx, eventInsert{
			StreamID:   "task:" + taskID,
			ProjectID:  projectID,
			TaskID:     taskID,
			ActorKind:  actorKind,
			ActorID:    actorID,
			Kind:       protocol.EventAnnotationCreated,
			Visibility: protocol.VisibilityTimeline,
			Payload: map[string]any{
				"annotationId": annID,
				"deliveryId":   p.DeliveryID,
				"source":       source,
				"anchor":       p.Anchor,
				"body":         p.Body,
			},
			CreatedAt: now,
		})
		if err != nil {
			return err
		}
		if actorKind == protocol.ActorHuman {
			if err := upsertHumanParticipatedTaskTx(ctx, tx, taskID, now); err != nil {
				return err
			}
		}

		out = protocol.AnnotationView{
			AnnotationID: annID,
			ProjectID:    projectID,
			TaskID:       taskID,
			DeliveryID:   p.DeliveryID,
			Source:       source,
			ExternalKey:  p.ExternalKey,
			Anchor:       p.Anchor,
			Body:         p.Body,
			Status:       protocol.AnnotationOpen,
			CreatedAt:    now,
		}
		created = true
		emitted = &ev
		return nil
	})
	return out, created, emitted, err
}

// StateHashEntry tracks both the latest content hash and monotonic revision number
// for unreceipted Ryugi state items (asks/groups/rounds) so A -> B -> A transitions
// emit distinct annotations with external_key suffix :v<rev>.
type StateHashEntry struct {
	Hash string `json:"hash"`
	Rev  int    `json:"rev"`
}

func (e *StateHashEntry) UnmarshalJSON(data []byte) error {
	var legacy string
	if err := json.Unmarshal(data, &legacy); err == nil {
		e.Hash = legacy
		e.Rev = 1
		return nil
	}
	type alias StateHashEntry
	var a alias
	if err := json.Unmarshal(data, &a); err != nil {
		return err
	}
	*e = StateHashEntry(a)
	return nil
}

// RyugiBindingRecord extends RyugiBindingView with last_state_hashes for internal bridge syncing.
type RyugiBindingRecord struct {
	protocol.RyugiBindingView
	LastStateHashes map[string]StateHashEntry
}

// DeliveryOwnerExpectation identifies the exact delivery instance whose snapshot was exported.
type DeliveryOwnerExpectation struct {
	ProjectID string
	TaskID    string
	HeadSHA   string
}

// SaveRyugiBindings updates frozen_snapshot_dir, ryugi_sync_state, upserts ryugi_bindings,
// and atomically emits a delivery.ryugi_updated event in the same write transaction.
func (s *Store) SaveRyugiBindings(ctx context.Context, deliveryID, frozenDir string, syncState protocol.RyugiSyncState, bindings []protocol.RyugiBindingView) ([]protocol.RyugiBindingView, *protocol.EventRecord, error) {
	return s.SaveRyugiBindingsForOwner(ctx, deliveryID, nil, frozenDir, syncState, bindings)
}

// SaveRyugiBindingsForOwner atomically verifies inside the SQLite write transaction that deliveryID
// still exists, is NOT in pending_delivery_cleanups, and (when expected != nil) still belongs to
// the exact same (project_id, task_id, head_sha) before writing any ryugi_bindings.
func (s *Store) SaveRyugiBindingsForOwner(ctx context.Context, deliveryID string, expected *DeliveryOwnerExpectation, frozenDir string, syncState protocol.RyugiSyncState, bindings []protocol.RyugiBindingView) ([]protocol.RyugiBindingView, *protocol.EventRecord, error) {
	now := time.Now().UnixMilli()
	var saved []protocol.RyugiBindingView
	var emitted *protocol.EventRecord

	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		if err := checkDeliveryCleanupPendingTx(ctx, tx, deliveryID); err != nil {
			return err
		}

		var projectID, taskID, headSHA string
		var archivedAt sql.NullInt64
		var lateArrival int
		err := tx.QueryRowContext(ctx, `
			SELECT d.project_id, d.task_id, d.head_sha, t.archived_at, COALESCE(d.late_arrival, 0)
			FROM deliveries d
			JOIN tasks t ON t.task_id = d.task_id
			WHERE d.delivery_id = ?
		`, deliveryID).Scan(&projectID, &taskID, &headSHA, &archivedAt, &lateArrival)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if lateArrival != 0 {
			return fmt.Errorf("%w: late-arrival delivery %s is read-only", ErrConflict, deliveryID)
		}
		if expected != nil {
			if projectID != expected.ProjectID || taskID != expected.TaskID || headSHA != expected.HeadSHA {
				return fmt.Errorf("%w: delivery %s identity changed during registration", ErrOwnershipMismatch, deliveryID)
			}
		}

		activeInt := 1
		if archivedAt.Valid {
			activeInt = 0
		}

		var frozenVal any
		if frozenDir != "" {
			frozenVal = frozenDir
		}
		_, err = tx.ExecContext(ctx, `
			UPDATE deliveries SET frozen_snapshot_dir = COALESCE(?, frozen_snapshot_dir), ryugi_sync_state = ?
			WHERE delivery_id = ?
		`, frozenVal, string(syncState), deliveryID)
		if err != nil {
			return err
		}

		for _, b := range bindings {
			bid := b.BindingID
			if bid == "" {
				bid = newID("ryg")
			}
			_, err := tx.ExecContext(ctx, `
				INSERT INTO ryugi_bindings (
					binding_id, delivery_id, project_id, task_id, frozen_project_dir,
					artifact_locator, derived_artifact_id, open_url, active, created_at, updated_at
				) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
				ON CONFLICT(delivery_id, artifact_locator) DO UPDATE SET
					frozen_project_dir = excluded.frozen_project_dir,
					derived_artifact_id = excluded.derived_artifact_id,
					open_url = excluded.open_url,
					active = excluded.active,
					updated_at = excluded.updated_at
			`, bid, deliveryID, projectID, taskID, b.FrozenProjectDir,
				b.ArtifactLocator, b.DerivedArtifactID, b.OpenURL, activeInt, now, now)
			if err != nil {
				return fmt.Errorf("upsert ryugi binding %s: %w", b.ArtifactLocator, err)
			}
		}

		rows, err := tx.QueryContext(ctx, `
			SELECT binding_id, delivery_id, project_id, task_id, frozen_project_dir,
			       artifact_locator, derived_artifact_id, open_url,
			       last_thread_receipt, last_changes_receipt, active, created_at, updated_at
			FROM ryugi_bindings
			WHERE delivery_id = ?
			ORDER BY artifact_locator ASC
		`, deliveryID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			rb, err := scanRyugiBinding(rows)
			if err != nil {
				return err
			}
			saved = append(saved, rb)
		}
		if err := rows.Err(); err != nil {
			return err
		}

		ev, err := insertEventTx(ctx, tx, eventInsert{
			StreamID:   "task:" + taskID,
			ProjectID:  projectID,
			TaskID:     taskID,
			ActorKind:  protocol.ActorRyugi,
			ActorID:    "ryugi-bridge",
			Kind:       protocol.EventDeliveryRyugiUpdated,
			Visibility: protocol.VisibilityTimeline,
			Payload: map[string]any{
				"deliveryId":     deliveryID,
				"ryugiSyncState": syncState,
				"bindingCount":   len(saved),
			},
			CreatedAt: now,
		})
		if err != nil {
			return err
		}
		emitted = &ev
		return nil
	})
	return saved, emitted, err
}

// ListRyugiBindings lists either all active bindings (deliveryID == "") or bindings for one delivery.
// When activeOnly is true, archived tasks are always excluded so background polling never resumes for archived work.
func (s *Store) ListRyugiBindings(ctx context.Context, deliveryID string, activeOnly bool) ([]RyugiBindingRecord, error) {
	query := `
		SELECT rb.binding_id, rb.delivery_id, rb.project_id, rb.task_id, rb.frozen_project_dir,
		       rb.artifact_locator, rb.derived_artifact_id, rb.open_url,
		       rb.last_thread_receipt, rb.last_changes_receipt, rb.last_state_hashes,
		       rb.active, rb.created_at, rb.updated_at
		FROM ryugi_bindings rb
		JOIN tasks t ON t.task_id = rb.task_id
		JOIN deliveries d ON d.delivery_id = rb.delivery_id
	`
	var clauses []string
	var args []any
	if deliveryID != "" {
		clauses = append(clauses, "rb.delivery_id = ?")
		args = append(args, deliveryID)
	}
	if activeOnly {
		clauses = append(clauses, "rb.active = 1", "t.archived_at IS NULL", "COALESCE(d.late_arrival, 0) = 0")
	}
	if len(clauses) > 0 {
		query += " WHERE " + strings.Join(clauses, " AND ")
	}
	query += " ORDER BY rb.updated_at DESC"

	rows, err := s.ro.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []RyugiBindingRecord
	for rows.Next() {
		var rec RyugiBindingRecord
		var lastThread, lastChanges sql.NullString
		var hashesJSON string
		var active int
		if err := rows.Scan(
			&rec.BindingID, &rec.DeliveryID, &rec.ProjectID, &rec.TaskID, &rec.FrozenProjectDir,
			&rec.ArtifactLocator, &rec.DerivedArtifactID, &rec.OpenURL,
			&lastThread, &lastChanges, &hashesJSON,
			&active, &rec.CreatedAt, &rec.UpdatedAt,
		); err != nil {
			return nil, err
		}
		if lastThread.Valid {
			rec.LastThreadReceipt = lastThread.String
		}
		if lastChanges.Valid {
			rec.LastChangesReceipt = lastChanges.String
		}
		rec.Active = active != 0
		rec.LastStateHashes = map[string]StateHashEntry{}
		_ = json.Unmarshal([]byte(hashesJSON), &rec.LastStateHashes)
		out = append(out, rec)
	}
	return out, rows.Err()
}

// IncomingRyugiAnnotation is a candidate annotation extracted by RyugiBridge.
type IncomingRyugiAnnotation struct {
	ExternalKey string
	Anchor      protocol.AnnotationAnchor
	Body        string
}

// ApplyRyugiSyncBatch atomically persists new Ryugi annotations (INSERT OR IGNORE by external_key),
// emits annotation.created ONLY for actually inserted rows, and updates binding receipts/state hashes.
// RyugiBridge MUST call this and observe COMMIT success BEFORE acking any Ryugi receipt!
func (s *Store) ApplyRyugiSyncBatch(
	ctx context.Context,
	binding RyugiBindingRecord,
	incoming []IncomingRyugiAnnotation,
	newStateHashes map[string]StateHashEntry,
	threadReceipt string,
	changesReceipt string,
) (int, []protocol.EventRecord, error) {
	now := time.Now().UnixMilli()
	insertedCount := 0
	var emitted []protocol.EventRecord

	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		// Re-verify inside the write transaction that the binding is still active and its task
		// is not archived so concurrent archive/delete never receives late annotations or loses receipts.
		var bindingActive int
		var taskArchived sql.NullInt64
		var lateArrival int
		if err := tx.QueryRowContext(ctx, `
			SELECT rb.active, t.archived_at, COALESCE(d.late_arrival, 0)
			FROM ryugi_bindings rb
			JOIN tasks t ON t.task_id = rb.task_id
			JOIN deliveries d ON d.delivery_id = rb.delivery_id
			WHERE rb.binding_id = ?
		`, binding.BindingID).Scan(&bindingActive, &taskArchived, &lateArrival); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("%w: ryugi binding %s", ErrNotFound, binding.BindingID)
			}
			return err
		}
		if lateArrival != 0 {
			return fmt.Errorf("%w: delivery %s is a read-only late arrival", ErrConflict, binding.DeliveryID)
		}
		if bindingActive == 0 || taskArchived.Valid {
			return fmt.Errorf("%w: ryugi binding %s is inactive or task is archived", ErrTaskArchived, binding.BindingID)
		}

		for _, item := range incoming {
			annID := newID("ann")
			anchorBytes, err := json.Marshal(item.Anchor)
			if err != nil {
				return err
			}
			res, err := tx.ExecContext(ctx, `
				INSERT OR IGNORE INTO annotations (
					annotation_id, project_id, task_id, delivery_id, source, external_key,
					anchor_json, body, status, created_at
				) VALUES (?, ?, ?, ?, 'ryugi', ?, ?, ?, 'open', ?)
			`, annID, binding.ProjectID, binding.TaskID, binding.DeliveryID,
				item.ExternalKey, string(anchorBytes), item.Body, now)
			if err != nil {
				return fmt.Errorf("insert ryugi annotation %s: %w", item.ExternalKey, err)
			}
			n, _ := res.RowsAffected()
			if n > 0 {
				insertedCount++
				ev, err := insertEventTx(ctx, tx, eventInsert{
					StreamID:   "task:" + binding.TaskID,
					ProjectID:  binding.ProjectID,
					TaskID:     binding.TaskID,
					ActorKind:  protocol.ActorRyugi,
					ActorID:    "ryugi-bridge",
					Kind:       protocol.EventAnnotationCreated,
					Visibility: protocol.VisibilityTimeline,
					Payload: map[string]any{
						"annotationId": annID,
						"deliveryId":   binding.DeliveryID,
						"source":       protocol.AnnotationSourceRyugi,
						"anchor":       item.Anchor,
						"body":         item.Body,
					},
					CreatedAt: now,
				})
				if err != nil {
					return err
				}
				emitted = append(emitted, ev)
			}
		}

		if newStateHashes == nil {
			newStateHashes = binding.LastStateHashes
		}
		if newStateHashes == nil {
			newStateHashes = map[string]StateHashEntry{}
		}
		keys := make([]string, 0, len(newStateHashes))
		for k := range newStateHashes {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		hashesBytes, err := json.Marshal(newStateHashes)
		if err != nil {
			return err
		}

		finalThreadReceipt := binding.LastThreadReceipt
		if threadReceipt != "" {
			finalThreadReceipt = threadReceipt
		}
		finalChangesReceipt := binding.LastChangesReceipt
		if changesReceipt != "" {
			finalChangesReceipt = changesReceipt
		}
		var trVal, crVal any
		if finalThreadReceipt != "" {
			trVal = finalThreadReceipt
		}
		if finalChangesReceipt != "" {
			crVal = finalChangesReceipt
		}

		_, err = tx.ExecContext(ctx, `
			UPDATE ryugi_bindings
			SET last_thread_receipt = ?, last_changes_receipt = ?, last_state_hashes = ?, updated_at = ?
			WHERE binding_id = ?
		`, trVal, crVal, string(hashesBytes), now, binding.BindingID)
		return err
	})
	return insertedCount, emitted, err
}

// ListPendingDeliveryCleanups returns all delivery IDs waiting for frozen directory cleanup.
func (s *Store) ListPendingDeliveryCleanups(ctx context.Context) ([]string, error) {
	var out []string
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT delivery_id FROM pending_delivery_cleanups ORDER BY created_at ASC`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return err
			}
			id = strings.TrimSpace(id)
			if id != "" {
				out = append(out, id)
			}
		}
		return rows.Err()
	})
	return out, err
}

// HasPendingDeliveryCleanup reports whether deliveryID currently has an unfinished cleanup record.
func (s *Store) HasPendingDeliveryCleanup(ctx context.Context, deliveryID string) (bool, error) {
	var exists int
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM pending_delivery_cleanups WHERE delivery_id = ?`, deliveryID).Scan(&exists)
	})
	return exists > 0, err
}

// ShouldCleanupDeliveryDir verifies inside a single transaction that deliveryID is still in
// pending_delivery_cleanups AND has no active row in deliveries (preventing stale cleanup from
// ever deleting a re-imported delivery snapshot).
func (s *Store) ShouldCleanupDeliveryDir(ctx context.Context, deliveryID string) (bool, error) {
	var pendingCount, activeDlvCount int
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM pending_delivery_cleanups WHERE delivery_id = ?`, deliveryID).Scan(&pendingCount); err != nil {
			return err
		}
		if pendingCount == 0 {
			return nil
		}
		return tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM deliveries WHERE delivery_id = ?`, deliveryID).Scan(&activeDlvCount)
	})
	if err != nil {
		return false, err
	}
	return pendingCount > 0 && activeDlvCount == 0, nil
}

// ClearPendingDeliveryCleanup removes deliveryID from pending_delivery_cleanups after its frozen dir is gone.
func (s *Store) ClearPendingDeliveryCleanup(ctx context.Context, deliveryID string) error {
	return s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM pending_delivery_cleanups WHERE delivery_id = ?`, deliveryID)
		return err
	})
}

// checkDeliveryCleanupPendingTx MUST be called inside the same BEGIN IMMEDIATE write transaction
// before any INSERT INTO deliveries so no manual import, runner outbox, or folder promotion can
// reuse a delivery_id whose previous frozen snapshot directory has not yet been cleaned up.
func checkDeliveryCleanupPendingTx(ctx context.Context, tx *sql.Tx, deliveryID string) error {
	deliveryID = strings.TrimSpace(deliveryID)
	if deliveryID == "" {
		return nil
	}
	var count int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM pending_delivery_cleanups WHERE delivery_id = ?`, deliveryID).Scan(&count); err != nil {
		return err
	}
	if count > 0 {
		return fmt.Errorf("%w: delivery %s still has pending snapshot cleanup", ErrDeliveryCleanupPending, deliveryID)
	}
	return nil
}

// CompleteDeliveryReview atomically resolves the delivery_review inbox card for deliveryID
// and emits a delivery.review_completed inbox event so connected clients clear badges immediately.
func (s *Store) CompleteDeliveryReview(ctx context.Context, deliveryID, actorID string) (protocol.CompleteReviewResponse, *protocol.EventRecord, error) {
	var resp protocol.CompleteReviewResponse
	var emitted *protocol.EventRecord
	now := time.Now().UnixMilli()

	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		var projectID, taskID string
		err := tx.QueryRowContext(ctx, `SELECT project_id, task_id FROM deliveries WHERE delivery_id = ?`, deliveryID).Scan(&projectID, &taskID)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}

		inboxID := "inb:dlv:" + deliveryID
		var stateStr string
		var existingResolved sql.NullInt64
		if err := tx.QueryRowContext(ctx, `SELECT state, resolved_at FROM inbox_items WHERE inbox_id = ?`, inboxID).Scan(&stateStr, &existingResolved); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("%w: delivery review inbox item %s not found", ErrNotFound, inboxID)
			}
			return err
		}

		curState := protocol.InboxState(stateStr)
		if curState == protocol.InboxResolved {
			resolvedAt := now
			if existingResolved.Valid {
				resolvedAt = existingResolved.Int64
			}
			resp = protocol.CompleteReviewResponse{
				DeliveryID: deliveryID,
				InboxID:    inboxID,
				InboxState: protocol.InboxResolved,
				ResolvedAt: resolvedAt,
			}
			return nil
		}
		if curState != protocol.InboxOpen {
			return fmt.Errorf("%w: delivery review state is %s", ErrConflict, curState)
		}

		res, err := tx.ExecContext(ctx, `
			UPDATE inbox_items
			SET state = 'resolved', resolved_at = ?, updated_at = ?
			WHERE inbox_id = ? AND state = 'open'
		`, now, now, inboxID)
		if err != nil {
			return err
		}
		changed, _ := res.RowsAffected()
		if changed == 0 {
			return fmt.Errorf("%w: delivery review %s is no longer open", ErrConflict, deliveryID)
		}

		if actorID == "" {
			actorID = "human"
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
				"deliveryId": deliveryID,
				"inboxId":    inboxID,
			},
			CreatedAt: now,
		})
		if err != nil {
			return err
		}
		emitted = &ev

		resp = protocol.CompleteReviewResponse{
			DeliveryID: deliveryID,
			InboxID:    inboxID,
			InboxState: protocol.InboxResolved,
			ResolvedAt: now,
		}
		return nil
	})
	return resp, emitted, err
}

func canUndoDeliveryReviewTx(ctx context.Context, tx *sql.Tx, taskID, deliveryID string, resolvedAt int64) (bool, error) {
	var archivedAt sql.NullInt64
	if err := tx.QueryRowContext(ctx, `SELECT archived_at FROM tasks WHERE task_id = ?`, taskID).Scan(&archivedAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	if archivedAt.Valid {
		return false, nil
	}

	var laterAttempts int
	if err := tx.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM attempts
		WHERE task_id = ? AND started_at > ?
	`, taskID, resolvedAt).Scan(&laterAttempts); err != nil {
		return false, err
	}
	if laterAttempts > 0 {
		return false, nil
	}

	// Any follow-up / batch submitted after Checkpoint permanently locks undo,
	// even if that queued pending input is later withdrawn/cancelled.
	var laterInputs int
	if err := tx.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM task_pending_inputs
		WHERE task_id = ? AND created_at > ?
	`, taskID, resolvedAt).Scan(&laterInputs); err != nil {
		return false, err
	}
	if laterInputs > 0 {
		return false, nil
	}

	// Same-millisecond tie-breaker using strictly monotonic events.seq.
	var cpSeq int64
	evRows, err := tx.QueryContext(ctx, `
		SELECT seq, payload_json
		FROM events
		WHERE task_id = ? AND kind = ?
		ORDER BY seq DESC
		LIMIT 20
	`, taskID, string(protocol.EventDeliveryReviewCompleted))
	if err != nil {
		return false, err
	}
	for evRows.Next() {
		var seq int64
		var raw string
		if err := evRows.Scan(&seq, &raw); err != nil {
			evRows.Close()
			return false, err
		}
		var doc struct {
			DeliveryID string `json:"deliveryId"`
		}
		if json.Unmarshal([]byte(raw), &doc) == nil && doc.DeliveryID == deliveryID {
			cpSeq = seq
			break
		}
	}
	if err := evRows.Err(); err != nil {
		evRows.Close()
		return false, err
	}
	evRows.Close()

	if cpSeq > 0 {
		var postAttemptEvs int
		if err := tx.QueryRowContext(ctx, `
			SELECT COUNT(*) FROM events
			WHERE task_id = ? AND seq > ? AND kind = ?
		`, taskID, cpSeq, string(protocol.EventAttemptStarted)).Scan(&postAttemptEvs); err != nil {
			return false, err
		}
		if postAttemptEvs > 0 {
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
			case "deleted", "cancelled", "reordered", "updated":
				continue
			case "enqueued", "steered", "annotation_batch_queued", "annotation_batch_dispatched", "dispatched":
				// Historical submission/dispatch event after Checkpoint locks undo permanently,
				// regardless of whether the queued item was subsequently cancelled/withdrawn.
				return false, nil
			default:
				return false, nil
			}
		}
		if err := qRows.Err(); err != nil {
			return false, err
		}
	}
	return true, nil
}

// GetDeliveryReviewState returns the delivery_review inbox state, resolved timestamp (if resolved),
// and whether the Checkpoint can still be undone (true only while resolved and before any subsequent message/attempt).
func (s *Store) GetDeliveryReviewState(ctx context.Context, deliveryID string) (protocol.InboxState, *int64, bool, error) {
	var state protocol.InboxState
	var resolvedAtPtr *int64
	var canUndo bool
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		var taskID string
		if err := tx.QueryRowContext(ctx, `SELECT task_id FROM deliveries WHERE delivery_id = ?`, deliveryID).Scan(&taskID); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrNotFound
			}
			return err
		}
		var stateStr string
		var resolvedAt sql.NullInt64
		err := tx.QueryRowContext(ctx, `
			SELECT state, resolved_at FROM inbox_items WHERE inbox_id = ?
		`, "inb:dlv:"+deliveryID).Scan(&stateStr, &resolvedAt)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		state = protocol.InboxState(stateStr)
		if resolvedAt.Valid {
			v := resolvedAt.Int64
			resolvedAtPtr = &v
		}
		if state == protocol.InboxResolved && resolvedAt.Valid {
			ok, uErr := canUndoDeliveryReviewTx(ctx, tx, taskID, deliveryID, resolvedAt.Int64)
			if uErr != nil {
				return uErr
			}
			canUndo = ok
		}
		return nil
	})
	return state, resolvedAtPtr, canUndo, err
}

// ReopenDeliveryReview undoes a Checkpoint (reverts inbox_items from resolved back to open)
// ONLY if no subsequent message or attempt was sent on the task after Checkpoint was clicked.
func (s *Store) ReopenDeliveryReview(ctx context.Context, deliveryID, actorID string) (protocol.CompleteReviewResponse, *protocol.EventRecord, error) {
	var resp protocol.CompleteReviewResponse
	var emitted *protocol.EventRecord
	now := time.Now().UnixMilli()

	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		var projectID, taskID string
		if err := tx.QueryRowContext(ctx, `SELECT project_id, task_id FROM deliveries WHERE delivery_id = ?`, deliveryID).Scan(&projectID, &taskID); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrNotFound
			}
			return err
		}

		inboxID := "inb:dlv:" + deliveryID
		var stateStr string
		var resolvedAt sql.NullInt64
		if err := tx.QueryRowContext(ctx, `SELECT state, resolved_at FROM inbox_items WHERE inbox_id = ?`, inboxID).Scan(&stateStr, &resolvedAt); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrNotFound
			}
			return err
		}

		curState := protocol.InboxState(stateStr)
		if curState == protocol.InboxOpen {
			resp = protocol.CompleteReviewResponse{
				DeliveryID: deliveryID,
				InboxID:    inboxID,
				InboxState: protocol.InboxOpen,
				ResolvedAt: 0,
			}
			return nil
		}
		if curState != protocol.InboxResolved {
			return fmt.Errorf("%w: delivery review state is %s", ErrConflict, curState)
		}

		var taskArchived sql.NullInt64
		if err := tx.QueryRowContext(ctx, `SELECT archived_at FROM tasks WHERE task_id = ?`, taskID).Scan(&taskArchived); err != nil {
			return err
		}
		if taskArchived.Valid {
			return fmt.Errorf("%w: task %s is archived", ErrTaskArchived, taskID)
		}

		canUndo, err := canUndoDeliveryReviewTx(ctx, tx, taskID, deliveryID, resolvedAt.Int64)
		if err != nil {
			return err
		}
		if !canUndo {
			return fmt.Errorf("%w: checkpoint cannot be undone after sending a follow-up message", ErrCheckpointLocked)
		}

		res, err := tx.ExecContext(ctx, `
			UPDATE inbox_items
			SET state = 'open', resolved_at = NULL, updated_at = ?
			WHERE inbox_id = ? AND state = 'resolved'
		`, now, inboxID)
		if err != nil {
			return err
		}
		if changed, _ := res.RowsAffected(); changed > 0 {
			if _, err := tx.ExecContext(ctx, `
				UPDATE tasks
				SET version = version + 1, ready_version = ready_version + 1, updated_at = MAX(?, updated_at + 1)
				WHERE task_id = ?
			`, now, taskID); err != nil {
				return err
			}
			if actorID == "" {
				actorID = "human"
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
					"deliveryId": deliveryID,
					"inboxId":    inboxID,
				},
				CreatedAt: now,
			})
			if err != nil {
				return err
			}
			emitted = &ev
		}

		resp = protocol.CompleteReviewResponse{
			DeliveryID: deliveryID,
			InboxID:    inboxID,
			InboxState: protocol.InboxOpen,
			ResolvedAt: 0,
		}
		return nil
	})
	return resp, emitted, err
}

// PutBlobRecord registers a content-addressed blob in delivery_blobs with ref_count = 0.
// Delivery references increment ref_count once per distinct delivery sha256 inside CreateManualImportDelivery.
func (s *Store) PutBlobRecord(ctx context.Context, sha256Hex string, sizeBytes int64, storagePath string) error {
	now := time.Now().UnixMilli()
	return s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO delivery_blobs (sha256, size_bytes, storage_path, ref_count, created_at)
			VALUES (?, ?, ?, 0, ?)
			ON CONFLICT(sha256) DO NOTHING
		`, sha256Hex, sizeBytes, storagePath, now)
		return err
	})
}

// BlobRecord holds a row from delivery_blobs.
type BlobRecord struct {
	SHA256      string
	SizeBytes   int64
	StoragePath string
	RefCount    int
	CreatedAt   int64
}

// GetBlobRecord looks up a blob by sha256.
func (s *Store) GetBlobRecord(ctx context.Context, sha256Hex string) (BlobRecord, error) {
	var b BlobRecord
	err := s.ro.QueryRowContext(ctx, `
		SELECT sha256, size_bytes, storage_path, ref_count, created_at
		FROM delivery_blobs WHERE sha256 = ?
	`, sha256Hex).Scan(&b.SHA256, &b.SizeBytes, &b.StoragePath, &b.RefCount, &b.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return b, ErrNotFound
	}
	return b, err
}

// MaxEventSeq returns the current highest committed sequence number in events.
func (s *Store) MaxEventSeq(ctx context.Context) (int64, error) {
	var maxSeq int64
	err := s.ro.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq), 0) FROM events`).Scan(&maxSeq)
	return maxSeq, err
}

// ListEventsPage returns one ascending page of committed non-raw events with seq > afterSeq
// (and seq <= upToSeq when upToSeq > 0), enabling unbounded gapless WebSocket replay & tailing.
func (s *Store) ListEventsPage(ctx context.Context, afterSeq, upToSeq int64, limit int) ([]protocol.EventRecord, error) {
	return s.ListEventsPageWithWatched(ctx, afterSeq, upToSeq, limit, nil)
}

// ListEventsPageWithWatched returns one ascending page of committed events with seq > afterSeq
// (and seq <= upToSeq when upToSeq > 0): all non-raw events, acp.usage, plus live raw_acp
// streaming frames for any attemptId explicitly listed in watchedAttemptIDs.
func (s *Store) ListEventsPageWithWatched(
	ctx context.Context,
	afterSeq, upToSeq int64,
	limit int,
	watchedAttemptIDs []string,
) ([]protocol.EventRecord, error) {
	if limit <= 0 || limit > 1000 {
		limit = 200
	}

	var b strings.Builder
	b.WriteString(`
		SELECT seq, event_id, stream_id, project_id, task_id, attempt_id,
		       actor_kind, actor_id, kind, visibility, payload_json, created_at
		FROM events
		WHERE seq > ?`)
	args := make([]any, 0, len(watchedAttemptIDs)+4)
	args = append(args, afterSeq)
	if upToSeq > 0 {
		b.WriteString(` AND seq <= ?`)
		args = append(args, upToSeq)
	}
	if len(watchedAttemptIDs) == 0 {
		b.WriteString(` AND (visibility != 'raw_acp' OR kind IN ('acp.usage', 'acp.commands_update'))`)
	} else {
		placeholders := make([]string, len(watchedAttemptIDs))
		for i, aid := range watchedAttemptIDs {
			placeholders[i] = "?"
			args = append(args, aid)
		}
		b.WriteString(` AND (visibility != 'raw_acp' OR kind IN ('acp.usage', 'acp.commands_update') OR (visibility = 'raw_acp' AND attempt_id IN (`)
		b.WriteString(strings.Join(placeholders, ","))
		b.WriteString(`) AND kind IN ('acp.message_batch', 'acp.thought_batch', 'acp.tool_call', 'acp.tool_call_update')))`)
	}
	b.WriteString(`
		ORDER BY seq ASC
		LIMIT ?`)
	args = append(args, limit)

	rows, err := s.ro.QueryContext(ctx, b.String(), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var events []protocol.EventRecord
	for rows.Next() {
		ev, err := scanEventRecord(rows)
		if err != nil {
			return nil, err
		}
		events = append(events, ev)
	}
	return events, rows.Err()
}

type eventInsert struct {
	EventID    string
	StreamID   string
	ProjectID  string
	TaskID     string
	AttemptID  string
	ActorKind  protocol.ActorKind
	ActorID    string
	Kind       protocol.EventKind
	Visibility protocol.EventVisibility
	Payload    map[string]any
	CreatedAt  int64
}

func insertEventTx(ctx context.Context, tx *sql.Tx, e eventInsert) (protocol.EventRecord, error) {
	if e.EventID == "" {
		e.EventID = newID("evt")
	}
	if e.CreatedAt == 0 {
		e.CreatedAt = time.Now().UnixMilli()
	}
	if e.Payload == nil {
		e.Payload = map[string]any{}
	}
	payloadBytes, err := json.Marshal(e.Payload)
	if err != nil {
		return protocol.EventRecord{}, err
	}
	var pid, tid, aid any
	if e.ProjectID != "" {
		pid = e.ProjectID
	}
	if e.TaskID != "" {
		tid = e.TaskID
	}
	if e.AttemptID != "" {
		aid = e.AttemptID
	}
	res, err := tx.ExecContext(ctx, `
		INSERT INTO events (
			event_id, stream_id, project_id, task_id, attempt_id,
			actor_kind, actor_id, kind, visibility, payload_json, created_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, e.EventID, e.StreamID, pid, tid, aid,
		string(e.ActorKind), e.ActorID, string(e.Kind), string(e.Visibility),
		string(payloadBytes), e.CreatedAt)
	if err != nil {
		return protocol.EventRecord{}, fmt.Errorf("insert event %s: %w", e.Kind, err)
	}
	seq, err := res.LastInsertId()
	if err != nil {
		return protocol.EventRecord{}, err
	}
	return protocol.EventRecord{
		Seq:        seq,
		EventID:    e.EventID,
		StreamID:   e.StreamID,
		ProjectID:  e.ProjectID,
		TaskID:     e.TaskID,
		AttemptID:  e.AttemptID,
		ActorKind:  e.ActorKind,
		ActorID:    e.ActorID,
		Kind:       e.Kind,
		Visibility: e.Visibility,
		Payload:    e.Payload,
		CreatedAt:  e.CreatedAt,
	}, nil
}

func randomHex(nBytes int) string {
	b := make([]byte, nBytes)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func resolveDeliveryKind(kind protocol.DeliveryKind, manifest protocol.DeliveryManifest) protocol.DeliveryKind {
	if kind != "" {
		return kind
	}
	switch {
	case len(manifest.RyugiArtifacts) > 0 && manifest.FilesChanged > 0:
		return protocol.DeliveryMixed
	case len(manifest.RyugiArtifacts) > 0:
		return protocol.DeliveryRyugiArtifact
	default:
		return protocol.DeliveryCodeDiff
	}
}

func normalizeManifest(m protocol.DeliveryManifest) protocol.DeliveryManifest {
	out := protocol.DeliveryManifest{
		FilesChanged: m.FilesChanged,
		Insertions:   m.Insertions,
		Deletions:    m.Deletions,
		WorktreePath: m.WorktreePath,
	}
	if len(m.Blobs) > 0 {
		out.Blobs = append([]protocol.BlobManifestItem(nil), m.Blobs...)
		sort.Slice(out.Blobs, func(i, j int) bool {
			if out.Blobs[i].Path != out.Blobs[j].Path {
				return out.Blobs[i].Path < out.Blobs[j].Path
			}
			if out.Blobs[i].SHA256 != out.Blobs[j].SHA256 {
				return out.Blobs[i].SHA256 < out.Blobs[j].SHA256
			}
			return out.Blobs[i].Size < out.Blobs[j].Size
		})
	}
	if len(m.RyugiArtifacts) > 0 {
		out.RyugiArtifacts = append([]string(nil), m.RyugiArtifacts...)
		sort.Strings(out.RyugiArtifacts)
	}
	return out
}

func canonicalManifestJSON(m protocol.DeliveryManifest) string {
	b, _ := json.Marshal(normalizeManifest(m))
	return string(b)
}

func isImageFilePath(p string) bool {
	ext := strings.ToLower(filepath.Ext(p))
	switch ext {
	case ".png", ".jpg", ".jpeg", ".gif", ".webp", ".svg", ".avif", ".bmp":
		return true
	default:
		return false
	}
}

func classifyArtifactKind(pathOrLocator string) string {
	low := strings.ToLower(strings.TrimSpace(pathOrLocator))
	switch {
	case strings.HasPrefix(low, "artboard/"), strings.HasPrefix(low, "html/"), strings.HasPrefix(low, "whiteboard/"):
		return "design"
	case strings.HasPrefix(low, "slides/"), strings.HasSuffix(low, ".pptx"), strings.HasSuffix(low, ".ppt"), strings.HasSuffix(low, ".key"):
		return "pptx"
	case strings.HasPrefix(low, "document/"), strings.HasSuffix(low, ".md"), strings.HasSuffix(low, ".markdown"):
		return "markdown"
	case strings.HasSuffix(low, ".docx"), strings.HasSuffix(low, ".doc"):
		return "docx"
	case strings.HasSuffix(low, ".xlsx"), strings.HasSuffix(low, ".xls"), strings.HasSuffix(low, ".csv"):
		return "spreadsheet"
	default:
		return "file"
	}
}

// ListGlobalArtifacts returns globally visible reusable Artifacts across all non-archived projects and tasks.
func (s *Store) ListGlobalArtifacts(ctx context.Context) ([]protocol.GlobalArtifactView, error) {
	out := []protocol.GlobalArtifactView{}
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		// 1. Ryugi bindings (active or latest per delivery/locator)
		rows, err := tx.QueryContext(ctx, `
			SELECT rb.binding_id, rb.delivery_id, rb.project_id, p.display_name,
			       rb.task_id, COALESCE(NULLIF(t.title, ''), t.goal),
			       rb.artifact_locator, rb.open_url, rb.created_at, rb.updated_at,
			       COALESCE((SELECT COUNT(*) FROM annotations a WHERE a.delivery_id = rb.delivery_id AND a.source = 'ryugi' AND a.status = 'open'), 0)
			FROM ryugi_bindings rb
			JOIN tasks t ON t.task_id = rb.task_id AND t.archived_at IS NULL
			JOIN projects p ON p.project_id = rb.project_id AND p.archived = 0
			WHERE rb.active = 1
			ORDER BY rb.updated_at DESC
		`)
		if err != nil {
			return fmt.Errorf("query ryugi artifacts: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var v protocol.GlobalArtifactView
			var bindingID string
			if err := rows.Scan(
				&bindingID, &v.DeliveryID, &v.ProjectID, &v.ProjectName,
				&v.TaskID, &v.TaskTitle,
				&v.Locator, &v.OpenURL, &v.CreatedAt, &v.UpdatedAt, &v.OpenAnnotations,
			); err != nil {
				return err
			}
			v.ArtifactID = "ryugi:" + bindingID
			v.Kind = classifyArtifactKind(v.Locator)
			v.Title = filepath.Base(v.Locator)
			if v.Title == "" || v.Title == "." || v.Title == "/" {
				v.Title = v.Locator
			}
			out = append(out, v)
		}
		if err := rows.Err(); err != nil {
			return err
		}

		// 2. Non-image document blobs from non-late deliveries
		dRows, err := tx.QueryContext(ctx, `
			SELECT d.delivery_id, d.project_id, p.display_name,
			       d.task_id, COALESCE(NULLIF(t.title, ''), t.goal),
			       d.manifest_json, d.created_at
			FROM deliveries d
			JOIN tasks t ON t.task_id = d.task_id AND t.archived_at IS NULL
			JOIN projects p ON p.project_id = d.project_id AND p.archived = 0
			WHERE d.late_arrival = 0
			ORDER BY d.created_at DESC
			LIMIT 200
		`)
		if err != nil {
			return fmt.Errorf("query delivery blobs: %w", err)
		}
		defer dRows.Close()
		seenBlobKey := map[string]bool{}
		for dRows.Next() {
			var deliveryID, projectID, projectName, taskID, taskTitle, manifestJSON string
			var createdAt int64
			if err := dRows.Scan(&deliveryID, &projectID, &projectName, &taskID, &taskTitle, &manifestJSON, &createdAt); err != nil {
				return err
			}
			var m protocol.DeliveryManifest
			if err := json.Unmarshal([]byte(manifestJSON), &m); err != nil {
				continue
			}
			for _, b := range m.Blobs {
				if b.Path == "" || isImageFilePath(b.Path) {
					continue
				}
				dedup := taskID + "::" + b.Path
				if seenBlobKey[dedup] {
					continue
				}
				seenBlobKey[dedup] = true
				out = append(out, protocol.GlobalArtifactView{
					ArtifactID:  "blob:" + b.SHA256 + ":" + b.Path,
					Kind:        classifyArtifactKind(b.Path),
					Title:       filepath.Base(b.Path),
					ProjectID:   projectID,
					ProjectName: projectName,
					TaskID:      taskID,
					TaskTitle:   taskTitle,
					DeliveryID:  deliveryID,
					Locator:     b.Path,
					BlobSHA256:  b.SHA256,
					SizeBytes:   b.Size,
					CreatedAt:   createdAt,
					UpdatedAt:   createdAt,
				})
			}
		}
		return dRows.Err()
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].UpdatedAt != out[j].UpdatedAt {
			return out[i].UpdatedAt > out[j].UpdatedAt
		}
		return out[i].ArtifactID < out[j].ArtifactID
	})
	return out, nil
}

// DeleteOpenAnnotation deletes a draft open review annotation so users can remove unsubmitted review comments.
func (s *Store) DeleteOpenAnnotation(ctx context.Context, annotationID, actorID string) (protocol.DeleteAnnotationResponse, *protocol.EventRecord, error) {
	var resp protocol.DeleteAnnotationResponse
	var ev *protocol.EventRecord
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		var projectID, taskID, deliveryID, status string
		err := tx.QueryRowContext(ctx, `
			SELECT project_id, task_id, delivery_id, status
			FROM annotations
			WHERE annotation_id = ?
		`, annotationID).Scan(&projectID, &taskID, &deliveryID, &status)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if status != string(protocol.AnnotationOpen) {
			return fmt.Errorf("%w: annotation is %s, only open annotations can be deleted", ErrConflict, status)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM annotations WHERE annotation_id = ?`, annotationID); err != nil {
			return err
		}
		if actorID == "" {
			actorID = "human"
		}
		rec, err := insertEventTx(ctx, tx, eventInsert{
			StreamID:   "task:" + taskID,
			ProjectID:  projectID,
			TaskID:     taskID,
			ActorKind:  protocol.ActorHuman,
			ActorID:    actorID,
			Kind:       protocol.EventAnnotationAddressed,
			Visibility: protocol.VisibilityAudit,
			Payload: map[string]any{
				"annotationId": annotationID,
				"deliveryId":   deliveryID,
				"deleted":      true,
			},
		})
		if err != nil {
			return err
		}
		ev = &rec
		resp = protocol.DeleteAnnotationResponse{
			AnnotationID: annotationID,
			TaskID:       taskID,
			DeliveryID:   deliveryID,
			Deleted:      true,
		}
		return nil
	})
	if err != nil {
		return protocol.DeleteAnnotationResponse{}, nil, err
	}
	return resp, ev, nil
}
