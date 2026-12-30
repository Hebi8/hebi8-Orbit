package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/Hebi8/hebi8-Orbit/internal/gitops"
	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"path/filepath"
	"sort"
	"strings"
	"time"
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
			if protocol.IsReservedMachineID(machineID) {
				return fmt.Errorf("%w: machine_id %q uses reserved '_' prefix", ErrInvalidInput, machineID)
			}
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
			if gitops.IsLocalPlaceholderRepoIdentity(p.RepoIdentity) {
				var existingRepoID string
				if qErr := tx.QueryRowContext(ctx, `SELECT repo_identity FROM projects WHERE project_id = ?`, projectID).Scan(&existingRepoID); qErr == nil {
					existingRepoID = strings.TrimSpace(existingRepoID)
					if existingRepoID != "" &&
						!gitops.IsLocalPlaceholderRepoIdentity(existingRepoID) &&
						!strings.HasPrefix(strings.ToLower(existingRepoID), "folder:") {
						p.RepoIdentity = existingRepoID
					}
				}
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

		// Projects with live active & blocked counts (real projects first, _scratch last).
		// Exclude hidden Hebi8 (_pa) child tasks so background legwork never inflates project counts.
		rows, err := tx.QueryContext(ctx, `
			SELECT p.project_id, p.display_name, p.repo_identity, p.default_branch,
			       p.mirror_bare_path, p.config_json, p.system_prompt, p.shared_env_json,
			       p.archived, p.source, p.updated_at,
			       COALESCE(SUM(CASE WHEN t.state IN ('queued','running','waiting_approval','in_review') THEN 1 ELSE 0 END), 0) AS active_count,
			       COALESCE(SUM(CASE WHEN t.state IN ('waiting_resource','failed') THEN 1 ELSE 0 END), 0) AS blocked_count
			FROM projects p
			LEFT JOIN tasks t ON t.project_id = p.project_id
			  AND t.archived_at IS NULL
			  AND NOT EXISTS (SELECT 1 FROM tasks pt WHERE pt.task_id = t.parent_task_id AND pt.project_id = ?)
			WHERE p.archived = 0
			GROUP BY p.project_id
			ORDER BY CASE WHEN p.project_id = '_scratch' THEN 1 ELSE 0 END, p.display_name ASC
		`, protocol.PAProjectID)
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

		// Open Inbox Items (exclude hidden Hebi8 child branches; underlying approvals/receipts remain intact)
		iRows, err := tx.QueryContext(ctx, `
			SELECT i.inbox_id, i.project_id, i.task_id, i.category, i.ref_id, i.title, i.summary,
			       i.priority, i.state, i.created_at, i.updated_at, i.resolved_at,
			       COALESCE(t.ready_version, 0), COALESCE(MIN(t.seen_ready_version, t.ready_version), 0)
			FROM inbox_items i
			LEFT JOIN tasks t ON t.task_id = i.task_id
			WHERE i.state = 'open'
			  AND NOT EXISTS (SELECT 1 FROM tasks pt WHERE pt.task_id = t.parent_task_id AND pt.project_id = ?)
			ORDER BY i.priority ASC, i.updated_at DESC
		`, protocol.PAProjectID)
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

		// Active Tasks across all projects (for Home overview; exclude hidden Hebi8 child branches)
		tRows, err := tx.QueryContext(ctx, taskSummarySelectSQL+`
			WHERE t.archived_at IS NULL AND t.state NOT IN ('done', 'cancelled')
			  AND NOT EXISTS (SELECT 1 FROM tasks pt WHERE pt.task_id = t.parent_task_id AND pt.project_id = ?)
			ORDER BY t.updated_at DESC
			LIMIT 100
		`, protocol.PAProjectID)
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

		seenEventsMap, err := loadWorkspaceSeenEventsTx(ctx, tx)
		if err != nil {
			return fmt.Errorf("query workspace seen events: %w", err)
		}
		if len(seenEventsMap) > 0 {
			resp.SeenEvents = seenEventsMap
		}

		compSettings, err := loadCompanionSettingsTx(ctx, tx)
		if err != nil {
			return fmt.Errorf("query companion settings: %w", err)
		}
		resp.CompanionSettings = &compSettings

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

// ListProjectRepoIdentities returns non-archived project repo_identity values keyed by project_id.
func (s *Store) ListProjectRepoIdentities(ctx context.Context) (map[string]string, error) {
	out := map[string]string{}
	rows, err := s.ro.QueryContext(ctx, `
		SELECT project_id, repo_identity FROM projects
		WHERE archived = 0 AND project_id NOT IN (?, ?)
	`, protocol.ScratchProjectID, protocol.PAProjectID)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, repoID string
		if err := rows.Scan(&id, &repoID); err != nil {
			return out, err
		}
		out[id] = strings.TrimSpace(repoID)
	}
	return out, rows.Err()
}

// UpgradeLocalProjectRepoIdentity atomically upgrades a local:* placeholder repoIdentity on
// projectID / partID to observedRepoIdentity while refusing to overwrite an established remote
// identity or collide with another active Orbit project.
func (s *Store) UpgradeLocalProjectRepoIdentity(
	ctx context.Context,
	projectID, partID, observedRepoIdentity, actorID string,
) (protocol.ProjectView, *protocol.EventRecord, bool, error) {
	var ev *protocol.EventRecord
	var upgraded bool
	now := time.Now().UnixMilli()
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		var uErr error
		_, ev, upgraded, uErr = upgradeLocalProjectRepoIdentityTx(ctx, tx, projectID, partID, observedRepoIdentity, actorID, now)
		return uErr
	})
	if err != nil {
		return protocol.ProjectView{}, nil, false, err
	}
	pv, gErr := s.GetProject(ctx, strings.TrimSpace(projectID))
	if gErr != nil {
		return protocol.ProjectView{}, ev, upgraded, gErr
	}
	return pv, ev, upgraded, nil
}

func upgradeLocalProjectRepoIdentityTx(
	ctx context.Context,
	tx *sql.Tx,
	projectID, partID, observedRepoIdentity, actorID string,
	now int64,
) (string, *protocol.EventRecord, bool, error) {
	projectID = strings.TrimSpace(projectID)
	if projectID == "" || protocol.IsVirtualProjectID(projectID) {
		return "", nil, false, fmt.Errorf("%w: invalid projectId %q", ErrInvalidInput, projectID)
	}
	rawObs := strings.TrimSpace(observedRepoIdentity)
	if rawObs == "" || strings.HasPrefix(strings.ToLower(rawObs), "folder:") {
		return "", nil, false, fmt.Errorf("%w: invalid remote repoIdentity %q", ErrInvalidInput, observedRepoIdentity)
	}
	newRepoID := gitops.CanonicalRepoIdentity(rawObs)
	if newRepoID == "" ||
		gitops.IsLocalPlaceholderRepoIdentity(newRepoID) ||
		strings.HasPrefix(newRepoID, "folder:") ||
		strings.HasPrefix(newRepoID, "/") ||
		!strings.Contains(newRepoID, "/") {
		return "", nil, false, fmt.Errorf("%w: invalid remote repoIdentity %q", ErrInvalidInput, observedRepoIdentity)
	}

	var projRepoID, cfgJSON string
	var archived int
	if err := tx.QueryRowContext(ctx, `
		SELECT repo_identity, config_json, archived FROM projects WHERE project_id = ?
	`, projectID).Scan(&projRepoID, &cfgJSON, &archived); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", nil, false, fmt.Errorf("%w: project %s", ErrNotFound, projectID)
		}
		return "", nil, false, err
	}
	if archived != 0 {
		return "", nil, false, fmt.Errorf("%w: project %s is archived", ErrNotFound, projectID)
	}

	type partRow struct {
		partID       string
		kind         string
		repoIdentity string
	}
	var parts []partRow
	nonFolderCount := 0
	pRows, err := tx.QueryContext(ctx, `
		SELECT part_id, kind, repo_identity
		FROM project_parts
		WHERE project_id = ?
		ORDER BY sort_order ASC, created_at ASC
	`, projectID)
	if err != nil {
		return "", nil, false, err
	}
	for pRows.Next() {
		var pr partRow
		if err := pRows.Scan(&pr.partID, &pr.kind, &pr.repoIdentity); err != nil {
			pRows.Close()
			return "", nil, false, err
		}
		parts = append(parts, pr)
		if pr.kind != string(protocol.ProjectPartFolder) {
			nonFolderCount++
		}
	}
	if err := pRows.Err(); err != nil {
		pRows.Close()
		return "", nil, false, err
	}
	pRows.Close()

	var targetPart *partRow
	reqPartID := strings.TrimSpace(partID)
	if reqPartID != "" {
		for i := range parts {
			if parts[i].partID == reqPartID {
				targetPart = &parts[i]
				break
			}
		}
		if targetPart == nil {
			return "", nil, false, fmt.Errorf("%w: part %s", ErrNotFound, reqPartID)
		}
		if targetPart.kind == string(protocol.ProjectPartFolder) {
			return "", nil, false, fmt.Errorf("%w: cannot upgrade repoIdentity on folder part %s", ErrInvalidInput, reqPartID)
		}
	} else {
		for i := range parts {
			if parts[i].kind != string(protocol.ProjectPartFolder) && gitops.IsLocalPlaceholderRepoIdentity(parts[i].repoIdentity) {
				targetPart = &parts[i]
				break
			}
		}
		if targetPart == nil && nonFolderCount == 1 {
			for i := range parts {
				if parts[i].kind != string(protocol.ProjectPartFolder) {
					targetPart = &parts[i]
					break
				}
			}
		}
		if targetPart == nil {
			for i := range parts {
				if parts[i].kind != string(protocol.ProjectPartFolder) && gitops.RepoIdentitiesMatch(parts[i].repoIdentity, newRepoID) {
					targetPart = &parts[i]
					break
				}
			}
		}
		if targetPart == nil && nonFolderCount > 1 {
			return "", nil, false, fmt.Errorf("%w: project %s has multiple Git parts with no matching local placeholder for %q", ErrRepoIdentityConflict, projectID, newRepoID)
		}
	}

	curTargetID := strings.TrimSpace(projRepoID)
	if targetPart != nil && strings.TrimSpace(targetPart.repoIdentity) != "" {
		curTargetID = strings.TrimSpace(targetPart.repoIdentity)
	}
	if curTargetID != "" && !gitops.IsLocalPlaceholderRepoIdentity(curTargetID) {
		if gitops.RepoIdentitiesMatch(curTargetID, newRepoID) {
			projNeedsSync := (gitops.IsLocalPlaceholderRepoIdentity(projRepoID) || strings.TrimSpace(projRepoID) == "") && nonFolderCount <= 1
			partNeedsSync := targetPart != nil && (gitops.IsLocalPlaceholderRepoIdentity(targetPart.repoIdentity) || strings.TrimSpace(targetPart.repoIdentity) == "")
			if !projNeedsSync && !partNeedsSync {
				return newRepoID, nil, false, nil
			}
		} else {
			return "", nil, false, fmt.Errorf("%w: project %s repoIdentity %q conflicts with observed %q", ErrRepoIdentityConflict, projectID, curTargetID, newRepoID)
		}
	}
	if targetPart != nil && gitops.IsLocalPlaceholderRepoIdentity(targetPart.repoIdentity) && nonFolderCount <= 1 {
		projTrim := strings.TrimSpace(projRepoID)
		if projTrim != "" && !gitops.IsLocalPlaceholderRepoIdentity(projTrim) && !strings.HasPrefix(strings.ToLower(projTrim), "folder:") && !gitops.RepoIdentitiesMatch(projTrim, newRepoID) {
			return "", nil, false, fmt.Errorf("%w: project %s repoIdentity %q conflicts with observed %q", ErrRepoIdentityConflict, projectID, projTrim, newRepoID)
		}
	}

	// Cross-project conflict guard across all other active non-virtual projects and their parts.
	oRows, err := tx.QueryContext(ctx, `
		SELECT project_id, repo_identity
		FROM projects
		WHERE archived = 0 AND project_id != ? AND project_id NOT IN (?, ?)
		UNION ALL
		SELECT pp.project_id, pp.repo_identity
		FROM project_parts pp
		JOIN projects p ON p.project_id = pp.project_id
		WHERE p.archived = 0 AND pp.project_id != ? AND pp.project_id NOT IN (?, ?)
	`, projectID, protocol.ScratchProjectID, protocol.PAProjectID,
		projectID, protocol.ScratchProjectID, protocol.PAProjectID)
	if err != nil {
		return "", nil, false, err
	}
	for oRows.Next() {
		var otherProjID, otherRepoID string
		if err := oRows.Scan(&otherProjID, &otherRepoID); err != nil {
			oRows.Close()
			return "", nil, false, err
		}
		otherID := strings.TrimSpace(otherRepoID)
		if otherID == "" || gitops.IsLocalPlaceholderRepoIdentity(otherID) || strings.HasPrefix(strings.ToLower(otherID), "folder:") {
			continue
		}
		if gitops.RepoIdentitiesMatch(otherID, newRepoID) {
			oRows.Close()
			return "", nil, false, fmt.Errorf("%w: repoIdentity %q conflicts with project %s", ErrRepoIdentityConflict, newRepoID, otherProjID)
		}
	}
	if err := oRows.Err(); err != nil {
		oRows.Close()
		return "", nil, false, err
	}
	oRows.Close()

	if targetPart != nil {
		if _, err := tx.ExecContext(ctx, `
			UPDATE project_parts SET repo_identity = ?, updated_at = ? WHERE part_id = ?
		`, newRepoID, now, targetPart.partID); err != nil {
			return "", nil, false, err
		}
	}
	if gitops.IsLocalPlaceholderRepoIdentity(projRepoID) || strings.TrimSpace(projRepoID) == "" || nonFolderCount <= 1 {
		var cfg protocol.ProjectConfig
		if strings.TrimSpace(cfgJSON) != "" {
			_ = json.Unmarshal([]byte(cfgJSON), &cfg)
		}
		cfg.RepoIdentity = newRepoID
		updatedCfg, err := json.Marshal(cfg)
		if err != nil {
			return "", nil, false, err
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE projects SET repo_identity = ?, config_json = ?, updated_at = ? WHERE project_id = ?
		`, newRepoID, string(updatedCfg), now, projectID); err != nil {
			return "", nil, false, err
		}
	}

	actor := strings.TrimSpace(actorID)
	if actor == "" {
		actor = "system"
	}
	payload := map[string]any{
		"projectId":    projectID,
		"action":       "repo_identity_upgraded",
		"repoIdentity": newRepoID,
	}
	if targetPart != nil {
		payload["partId"] = targetPart.partID
	}
	ev, err := insertEventTx(ctx, tx, eventInsert{
		StreamID:   "global",
		ProjectID:  projectID,
		ActorKind:  protocol.ActorSystem,
		ActorID:    actor,
		Kind:       protocol.EventProjectChanged,
		Visibility: protocol.VisibilityTimeline,
		Payload:    payload,
		CreatedAt:  now,
	})
	if err != nil {
		return "", nil, false, err
	}
	return newRepoID, &ev, true, nil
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
