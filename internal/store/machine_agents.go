package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

const (
	maxAgentDefaultEffortBytes = 128
	maxAgentSystemPromptBytes  = 32768
)

func sanitizeStoredAgentEnv(raw map[string]string) map[string]string {
	if len(raw) == 0 {
		return nil
	}
	out := make(map[string]string, len(raw))
	for rawKey, val := range raw {
		k := strings.TrimSpace(rawKey)
		if protocol.ValidateAgentEnvKey(k) != nil || protocol.ValidateAgentEnvValue(val) != nil {
			continue
		}
		out[k] = val
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func parseStoredAgentEnvJSON(raw sql.NullString) map[string]string {
	if !raw.Valid || strings.TrimSpace(raw.String) == "" {
		return nil
	}
	var parsed map[string]string
	if json.Unmarshal([]byte(raw.String), &parsed) != nil {
		return nil
	}
	return sanitizeStoredAgentEnv(parsed)
}

// SaveMachineAgentProbes stores the latest AgentProbes reported by a Runner and updates ready adapters.
// Persisted EnvKeys are always deduplicated, validated, and sorted (never storing plaintext values).
func (s *Store) SaveMachineAgentProbes(ctx context.Context, machineID string, probes []protocol.AgentProbe, runnerCaps []string) (*protocol.EventRecord, error) {
	now := time.Now().UnixMilli()
	sanitized := make([]protocol.AgentProbe, len(probes))
	for i, p := range probes {
		p.EnvKeys = protocol.SanitizeAgentEnvKeys(p.EnvKeys)
		p.ReadableEnv = protocol.ExtractReadableAgentEnv(p.ReadableEnv)
		// SystemPrompt is Hub-managed; never persist stale prompt text into probe snapshots.
		p.SystemPrompt = ""
		sanitized[i] = p
	}
	probesJSON, err := json.Marshal(sanitized)
	if err != nil {
		return nil, err
	}
	readyAdapters := deriveReadyAdaptersFromProbes(sanitized)
	adaptersJSON, err := json.Marshal(readyAdapters)
	if err != nil {
		return nil, err
	}
	var capsVal any
	if len(runnerCaps) > 0 {
		if b, err := json.Marshal(runnerCaps); err == nil {
			capsVal = string(b)
		}
	}

	var emitted *protocol.EventRecord
	err = s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `
			UPDATE machines
			SET agents_json = ?,
			    adapters_json = ?,
			    runner_caps_json = COALESCE(?, runner_caps_json),
			    updated_at = ?
			WHERE machine_id = ?
		`, string(probesJSON), string(adaptersJSON), capsVal, now, machineID)
		if err != nil {
			return err
		}
		if aff, _ := res.RowsAffected(); aff == 0 {
			return fmt.Errorf("%w: machine %s", ErrNotFound, machineID)
		}
		ev, err := insertEventTx(ctx, tx, eventInsert{
			StreamID:   "global",
			ActorKind:  protocol.ActorRunner,
			ActorID:    "runner:" + machineID,
			Kind:       protocol.EventMachineAgentsUpdated,
			Visibility: protocol.VisibilityTimeline,
			Payload: map[string]any{
				"machineId": machineID,
				"ready":     readyAdapters,
			},
			CreatedAt: now,
		})
		if err != nil {
			return err
		}
		emitted = &ev
		return nil
	})
	return emitted, err
}

func deriveReadyAdaptersFromProbes(probes []protocol.AgentProbe) []protocol.Adapter {
	out := []protocol.Adapter{}
	seen := map[protocol.Adapter]bool{}
	for _, p := range probes {
		if p.State == protocol.AgentStateReady && p.Enabled && protocol.IsSessionAdapterImplemented(p.Adapter) && !seen[p.Adapter] {
			seen[p.Adapter] = true
			out = append(out, p.Adapter)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// GetMachineAgentProbes returns the persisted AgentProbe slice for one machine.
func (s *Store) GetMachineAgentProbes(ctx context.Context, machineID string) ([]protocol.AgentProbe, error) {
	var raw string
	err := s.ro.QueryRowContext(ctx, `SELECT agents_json FROM machines WHERE machine_id = ?`, machineID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	var probes []protocol.AgentProbe
	_ = json.Unmarshal([]byte(raw), &probes)
	if probes == nil {
		probes = []protocol.AgentProbe{}
	}
	for i := range probes {
		probes[i].EnvKeys = protocol.SanitizeAgentEnvKeys(probes[i].EnvKeys)
		probes[i].ReadableEnv = protocol.ExtractReadableAgentEnv(probes[i].ReadableEnv)
	}
	return probes, nil
}

// GetMachineAgentSettings loads Hub-managed sparse agent overrides for one machine
// (or protocol.GlobalAgentSettingsScope for workspace-wide defaults).
func (s *Store) GetMachineAgentSettings(ctx context.Context, machineID string) (map[string]protocol.RunnerAgentConfig, int64, error) {
	out := map[string]protocol.RunnerAgentConfig{}
	var rev int64
	rows, err := s.ro.QueryContext(ctx, `
		SELECT adapter, enabled, bin, main_cli_bin, args_json, default_model, default_effort, system_prompt, max_live_workers, env_json, updated_at
		FROM machine_agent_settings
		WHERE machine_id = ?
	`, machineID)
	if err != nil {
		return out, 0, err
	}
	defer rows.Close()
	for rows.Next() {
		var adapter string
		var enabled sql.NullInt64
		var bin, mainCLIBin, argsJSON, defModel, defEffort, sysPrompt, envJSON sql.NullString
		var maxWorkers sql.NullInt64
		var updatedAt int64
		if err := rows.Scan(&adapter, &enabled, &bin, &mainCLIBin, &argsJSON, &defModel, &defEffort, &sysPrompt, &maxWorkers, &envJSON, &updatedAt); err != nil {
			return out, 0, err
		}
		var cfg protocol.RunnerAgentConfig
		if enabled.Valid {
			v := enabled.Int64 != 0
			cfg.Enabled = &v
		}
		if bin.Valid {
			cfg.Bin = bin.String
		}
		if mainCLIBin.Valid {
			cfg.MainCLIBin = mainCLIBin.String
		}
		if argsJSON.Valid && argsJSON.String != "" {
			_ = json.Unmarshal([]byte(argsJSON.String), &cfg.Args)
		}
		if defModel.Valid {
			cfg.DefaultModel = defModel.String
		}
		if defEffort.Valid {
			cfg.DefaultEffort = defEffort.String
		}
		if sysPrompt.Valid {
			cfg.SystemPrompt = sysPrompt.String
		}
		if maxWorkers.Valid {
			cfg.MaxLiveWorkers = int(maxWorkers.Int64)
		}
		if parsed := parseStoredAgentEnvJSON(envJSON); len(parsed) > 0 {
			cfg.Env = parsed
		}
		if updatedAt > rev {
			rev = updatedAt
		}
		out[adapter] = cfg
	}
	if err := rows.Err(); err != nil {
		return out, 0, err
	}
	if machineID != protocol.GlobalAgentSettingsScope {
		var roleRev int64
		if qErr := s.ro.QueryRowContext(ctx, `
			SELECT updated_at FROM hub_settings WHERE key = ?
		`, agentRoleRevKey(machineID)).Scan(&roleRev); qErr == nil && roleRev > rev {
			rev = roleRev
		}
	}
	return out, rev, nil
}

func agentRoleRevKey(machineID string) string {
	return "agent_role_rev:" + strings.TrimSpace(machineID)
}

func maxAgentConfigRevTx(ctx context.Context, tx *sql.Tx) (int64, error) {
	var masMax, roleMax int64
	if err := tx.QueryRowContext(ctx, `
		SELECT COALESCE(MAX(updated_at), 0) FROM machine_agent_settings
	`).Scan(&masMax); err != nil {
		return 0, err
	}
	if err := tx.QueryRowContext(ctx, `
		SELECT COALESCE(MAX(updated_at), 0) FROM hub_settings WHERE key LIKE 'agent_role_rev:%'
	`).Scan(&roleMax); err != nil {
		return 0, err
	}
	if roleMax > masMax {
		return roleMax, nil
	}
	return masMax, nil
}

// BumpMachineAgentRoleRev advances the monotonic agent config revision for machineID when its
// security role changes (e.g. full <-> worker) so pushed revocations supersede prior Runner state
// and stale pre-change agent reports are rejected.
func (s *Store) BumpMachineAgentRoleRev(ctx context.Context, machineID string) (int64, error) {
	machineID = strings.TrimSpace(machineID)
	if machineID == "" || protocol.IsReservedMachineID(machineID) {
		return 0, fmt.Errorf("%w: invalid machineId %q", ErrInvalidInput, machineID)
	}
	now := time.Now().UnixMilli()
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		prevMax, err := maxAgentConfigRevTx(ctx, tx)
		if err != nil {
			return err
		}
		if now <= prevMax {
			now = prevMax + 1
		}
		_, err = tx.ExecContext(ctx, `
			INSERT INTO hub_settings (key, value_json, updated_at)
			VALUES (?, '{}', ?)
			ON CONFLICT(key) DO UPDATE SET value_json = excluded.value_json, updated_at = excluded.updated_at
		`, agentRoleRevKey(machineID), now)
		return err
	})
	return now, err
}

// GetEffectiveAgentConfigRev returns the current monotonic config revision governing machineID,
// combining _global defaults, machine-local overrides, and role-change rev bumps.
func (s *Store) GetEffectiveAgentConfigRev(ctx context.Context, machineID string) (int64, error) {
	var masMax, roleRev int64
	if err := s.ro.QueryRowContext(ctx, `
		SELECT COALESCE(MAX(updated_at), 0) FROM machine_agent_settings
		WHERE machine_id IN (?, ?)
	`, machineID, protocol.GlobalAgentSettingsScope).Scan(&masMax); err != nil {
		return 0, err
	}
	if err := s.ro.QueryRowContext(ctx, `
		SELECT COALESCE(MAX(updated_at), 0) FROM hub_settings WHERE key = ?
	`, agentRoleRevKey(machineID)).Scan(&roleRev); err != nil {
		return 0, err
	}
	if roleRev > masMax {
		return roleRev, nil
	}
	return masMax, nil
}

// MachineAgentSettingsSnapshot holds a single-transaction consistent read snapshot of a machine's
// security role, transport mode, workspace-wide _global defaults, machine-local overrides, and revisions.
type MachineAgentSettingsSnapshot struct {
	Role           protocol.MachineRole
	TransportMode  protocol.TransportMode
	GlobalSettings map[string]protocol.RunnerAgentConfig
	LocalSettings  map[string]protocol.RunnerAgentConfig
	GlobalRev      int64
	LocalRev       int64
}

// GetMachineAgentSettingsSnapshot reads machineID's role, transport_mode, _global defaults,
// local overrides, and role-change revision atomically inside one read transaction.
func (s *Store) GetMachineAgentSettingsSnapshot(ctx context.Context, machineID string) (MachineAgentSettingsSnapshot, error) {
	machineID = strings.TrimSpace(machineID)
	out := MachineAgentSettingsSnapshot{
		GlobalSettings: map[string]protocol.RunnerAgentConfig{},
		LocalSettings:  map[string]protocol.RunnerAgentConfig{},
	}
	if machineID == "" || protocol.IsReservedMachineID(machineID) {
		return out, fmt.Errorf("%w: invalid machineId %q", ErrInvalidInput, machineID)
	}
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		removedSet, err := loadRemovedMachinesSetTx(ctx, tx)
		if err != nil {
			return err
		}
		if removedSet[machineID] {
			return fmt.Errorf("%w: machine %s", ErrNotFound, machineID)
		}
		var roleStr, transportStr string
		if err := tx.QueryRowContext(ctx, `
			SELECT COALESCE(role, ''), transport_mode FROM machines WHERE machine_id = ?
		`, machineID).Scan(&roleStr, &transportStr); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("%w: machine %s", ErrNotFound, machineID)
			}
			return err
		}
		out.TransportMode = protocol.TransportMode(transportStr)
		if r := protocol.MachineRole(roleStr); r.IsValid() {
			out.Role = r
		} else if out.TransportMode == protocol.TransportSSHOutbound {
			out.Role = protocol.MachineRoleWorker
		} else {
			out.Role = protocol.MachineRoleFull
		}

		rows, err := tx.QueryContext(ctx, `
			SELECT machine_id, adapter, enabled, bin, main_cli_bin, args_json, default_model, default_effort, system_prompt, max_live_workers, env_json, updated_at
			FROM machine_agent_settings
			WHERE machine_id IN (?, ?)
		`, machineID, protocol.GlobalAgentSettingsScope)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var scopeID, adapter string
			var enabled sql.NullInt64
			var bin, mainCLIBin, argsJSON, defModel, defEffort, sysPrompt, envJSON sql.NullString
			var maxWorkers sql.NullInt64
			var updatedAt int64
			if err := rows.Scan(&scopeID, &adapter, &enabled, &bin, &mainCLIBin, &argsJSON, &defModel, &defEffort, &sysPrompt, &maxWorkers, &envJSON, &updatedAt); err != nil {
				return err
			}
			var cfg protocol.RunnerAgentConfig
			if enabled.Valid {
				v := enabled.Int64 != 0
				cfg.Enabled = &v
			}
			if bin.Valid {
				cfg.Bin = bin.String
			}
			if mainCLIBin.Valid {
				cfg.MainCLIBin = mainCLIBin.String
			}
			if argsJSON.Valid && argsJSON.String != "" {
				_ = json.Unmarshal([]byte(argsJSON.String), &cfg.Args)
			}
			if defModel.Valid {
				cfg.DefaultModel = defModel.String
			}
			if defEffort.Valid {
				cfg.DefaultEffort = defEffort.String
			}
			if sysPrompt.Valid {
				cfg.SystemPrompt = sysPrompt.String
			}
			if maxWorkers.Valid {
				cfg.MaxLiveWorkers = int(maxWorkers.Int64)
			}
			if parsed := parseStoredAgentEnvJSON(envJSON); len(parsed) > 0 {
				cfg.Env = parsed
			}
			if scopeID == protocol.GlobalAgentSettingsScope {
				out.GlobalSettings[adapter] = cfg
				if updatedAt > out.GlobalRev {
					out.GlobalRev = updatedAt
				}
			} else {
				out.LocalSettings[adapter] = cfg
				if updatedAt > out.LocalRev {
					out.LocalRev = updatedAt
				}
			}
		}
		if err := rows.Err(); err != nil {
			return err
		}
		var roleRev int64
		if err := tx.QueryRowContext(ctx, `
			SELECT COALESCE(MAX(updated_at), 0) FROM hub_settings WHERE key = ?
		`, agentRoleRevKey(machineID)).Scan(&roleRev); err != nil {
			return err
		}
		if roleRev > out.LocalRev {
			out.LocalRev = roleRev
		}
		return nil
	})
	return out, err
}

// GetGlobalAgentDefaultsView projects workspace-wide global defaults into UI-safe views
// (sorted envKeys + validated non-sensitive readableEnv, never plaintext secrets).
func (s *Store) GetGlobalAgentDefaultsView(ctx context.Context) (map[string]protocol.GlobalAgentDefaultView, int64, error) {
	out := make(map[string]protocol.GlobalAgentDefaultView, len(protocol.Phase1ImplementedSessionAdapters))
	for _, adp := range protocol.Phase1ImplementedSessionAdapters {
		out[string(adp)] = protocol.GlobalAgentDefaultView{Adapter: adp}
	}
	var rev int64
	rows, err := s.ro.QueryContext(ctx, `
		SELECT adapter, default_model, default_effort, system_prompt, max_live_workers, env_json, updated_at
		FROM machine_agent_settings
		WHERE machine_id = ?
	`, protocol.GlobalAgentSettingsScope)
	if err != nil {
		return out, 0, err
	}
	defer rows.Close()
	for rows.Next() {
		var adapter string
		var defModel, defEffort, sysPrompt, envJSON sql.NullString
		var maxWorkers sql.NullInt64
		var updatedAt int64
		if err := rows.Scan(&adapter, &defModel, &defEffort, &sysPrompt, &maxWorkers, &envJSON, &updatedAt); err != nil {
			return out, 0, err
		}
		adp := protocol.Adapter(adapter)
		if !protocol.SessionAdapter(adp).IsValid() {
			continue
		}
		env := parseStoredAgentEnvJSON(envJSON)
		view := protocol.GlobalAgentDefaultView{
			Adapter:     adp,
			EnvKeys:     protocol.SortedValidAgentEnvKeys(env),
			ReadableEnv: protocol.ExtractReadableAgentEnv(env),
			UpdatedAt:   updatedAt,
		}
		if defModel.Valid {
			view.DefaultModel = defModel.String
		}
		if defEffort.Valid {
			view.DefaultEffort = defEffort.String
		}
		if sysPrompt.Valid {
			view.SystemPrompt = sysPrompt.String
		}
		if maxWorkers.Valid {
			view.MaxLiveWorkers = int(maxWorkers.Int64)
		}
		if updatedAt > rev {
			rev = updatedAt
		}
		out[adapter] = view
	}
	return out, rev, rows.Err()
}

func loadEffectiveCopySourceEnvTx(
	ctx context.Context,
	tx *sql.Tx,
	sourceID string,
	adapter protocol.Adapter,
) (map[string]string, error) {
	if sourceID == protocol.GlobalAgentSettingsScope {
		var raw sql.NullString
		err := tx.QueryRowContext(ctx, `
			SELECT env_json FROM machine_agent_settings
			WHERE machine_id = ? AND adapter = ?
		`, protocol.GlobalAgentSettingsScope, string(adapter)).Scan(&raw)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		return parseStoredAgentEnvJSON(raw), nil
	}

	var roleStr, transportStr string
	err := tx.QueryRowContext(ctx, `
		SELECT role, transport_mode FROM machines WHERE machine_id = ?
	`, sourceID).Scan(&roleStr, &transportStr)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w: copyEnvFrom machine %s not found", ErrInvalidInput, sourceID)
	}
	if err != nil {
		return nil, err
	}

	sourceRestricted := protocol.MachineRole(roleStr) == protocol.MachineRoleWorker ||
		protocol.TransportMode(transportStr) == protocol.TransportSSHOutbound

	out := map[string]string{}
	var globalRaw sql.NullString
	err = tx.QueryRowContext(ctx, `
		SELECT env_json FROM machine_agent_settings
		WHERE machine_id = ? AND adapter = ?
	`, protocol.GlobalAgentSettingsScope, string(adapter)).Scan(&globalRaw)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	for k, v := range parseStoredAgentEnvJSON(globalRaw) {
		if !sourceRestricted || protocol.IsReadableAgentEnvValue(k, v) {
			out[k] = v
		}
	}

	var localRaw sql.NullString
	err = tx.QueryRowContext(ctx, `
		SELECT env_json FROM machine_agent_settings
		WHERE machine_id = ? AND adapter = ?
	`, sourceID, string(adapter)).Scan(&localRaw)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	for k, v := range parseStoredAgentEnvJSON(localRaw) {
		out[k] = v
	}
	return out, nil
}

// UpsertMachineAgentSetting patches one adapter's sparse override row for machineID
// (or protocol.GlobalAgentSettingsScope for global defaults).
// Atomic env merge order: existing target env -> copyEnvKeys from copyEnvFrom -> unsetEnv -> setEnv.
func (s *Store) UpsertMachineAgentSetting(
	ctx context.Context,
	machineID string,
	adapter protocol.Adapter,
	req protocol.UpdateMachineAgentRequest,
) (int64, error) {
	machineID = strings.TrimSpace(machineID)
	isGlobal := machineID == protocol.GlobalAgentSettingsScope
	if machineID == "" || (!isGlobal && protocol.IsReservedMachineID(machineID)) {
		return 0, fmt.Errorf("%w: invalid machineId %q", ErrInvalidInput, machineID)
	}
	if !protocol.SessionAdapter(adapter).IsValid() {
		return 0, fmt.Errorf("%w: unsupported session adapter %q", ErrInvalidInput, adapter)
	}
	if isGlobal {
		if req.Enabled != nil {
			return 0, fmt.Errorf("%w: enabled cannot be set on global defaults", ErrInvalidInput)
		}
		if req.Bin != nil && strings.TrimSpace(*req.Bin) != "" {
			return 0, fmt.Errorf("%w: bin cannot be set on global defaults", ErrInvalidInput)
		}
		if req.MainCLIBin != nil && strings.TrimSpace(*req.MainCLIBin) != "" {
			return 0, fmt.Errorf("%w: mainCliBin cannot be set on global defaults", ErrInvalidInput)
		}
		if len(req.Args) > 0 {
			return 0, fmt.Errorf("%w: args cannot be set on global defaults", ErrInvalidInput)
		}
	}
	if req.MainCLIBin != nil {
		trimmed := strings.TrimSpace(*req.MainCLIBin)
		if trimmed != "" && !filepath.IsAbs(protocol.ExpandPath(trimmed)) {
			return 0, fmt.Errorf("%w: mainCliBin must be an absolute path", ErrInvalidInput)
		}
	}
	if req.DefaultEffort != nil {
		trimmed := strings.TrimSpace(*req.DefaultEffort)
		if len(trimmed) > maxAgentDefaultEffortBytes || strings.ContainsAny(trimmed, "\r\n\x00") {
			return 0, fmt.Errorf("%w: invalid defaultEffort", ErrInvalidInput)
		}
	}
	if req.SystemPrompt != nil {
		trimmed := strings.TrimSpace(*req.SystemPrompt)
		if len(trimmed) > maxAgentSystemPromptBytes || strings.ContainsRune(trimmed, '\x00') {
			return 0, fmt.Errorf("%w: systemPrompt exceeds limit or contains NUL bytes", ErrInvalidInput)
		}
	}

	copyFrom := strings.TrimSpace(req.CopyEnvFrom)
	if copyFrom == "" && len(req.CopyEnvKeys) > 0 {
		return 0, fmt.Errorf("%w: copyEnvFrom is required when copyEnvKeys is set", ErrInvalidInput)
	}
	if copyFrom != "" && copyFrom != protocol.GlobalAgentSettingsScope && protocol.IsReservedMachineID(copyFrom) {
		return 0, fmt.Errorf("%w: invalid copyEnvFrom %q", ErrInvalidInput, copyFrom)
	}
	copyKeys := make([]string, 0, len(req.CopyEnvKeys))
	seenCopy := make(map[string]struct{}, len(req.CopyEnvKeys))
	for _, rawKey := range req.CopyEnvKeys {
		if err := protocol.ValidateAgentEnvKey(rawKey); err != nil {
			return 0, fmt.Errorf("%w: %v", ErrInvalidInput, err)
		}
		k := strings.TrimSpace(rawKey)
		if _, dup := seenCopy[k]; !dup {
			seenCopy[k] = struct{}{}
			copyKeys = append(copyKeys, k)
		}
	}

	unsetKeys := make([]string, 0, len(req.UnsetEnv))
	for _, rawKey := range req.UnsetEnv {
		if err := protocol.ValidateAgentEnvKey(rawKey); err != nil {
			return 0, fmt.Errorf("%w: %v", ErrInvalidInput, err)
		}
		unsetKeys = append(unsetKeys, strings.TrimSpace(rawKey))
	}
	setEnv := make(map[string]string, len(req.SetEnv))
	for rawKey, val := range req.SetEnv {
		if err := protocol.ValidateAgentEnvKey(rawKey); err != nil {
			return 0, fmt.Errorf("%w: %v", ErrInvalidInput, err)
		}
		if err := protocol.ValidateAgentEnvValue(val); err != nil {
			return 0, fmt.Errorf("%w: %v", ErrInvalidInput, err)
		}
		setEnv[strings.TrimSpace(rawKey)] = val
	}

	now := time.Now().UnixMilli()
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		if !isGlobal {
			var exists string
			if err := tx.QueryRowContext(ctx, `SELECT machine_id FROM machines WHERE machine_id = ?`, machineID).Scan(&exists); errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("%w: machine %s", ErrNotFound, machineID)
			} else if err != nil {
				return err
			}
		}

		// Keep updated_at strictly monotonic across all global, machine-local, and role-rev updates
		// so sequential writes to local settings and _global never share the same ConfigRev.
		prevMax, err := maxAgentConfigRevTx(ctx, tx)
		if err != nil {
			return err
		}
		if now <= prevMax {
			now = prevMax + 1
		}

		var curEnabled sql.NullInt64
		var curBin, curMainCLI, curArgs, curModel, curEffort, curPrompt, curEnvJSON sql.NullString
		var curMax sql.NullInt64
		err = tx.QueryRowContext(ctx, `
			SELECT enabled, bin, main_cli_bin, args_json, default_model, default_effort, system_prompt, max_live_workers, env_json
			FROM machine_agent_settings
			WHERE machine_id = ? AND adapter = ?
		`, machineID, string(adapter)).Scan(
			&curEnabled, &curBin, &curMainCLI, &curArgs,
			&curModel, &curEffort, &curPrompt, &curMax, &curEnvJSON,
		)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}

		if !isGlobal {
			if req.Enabled != nil {
				v := int64(0)
				if *req.Enabled {
					v = 1
				}
				curEnabled = sql.NullInt64{Int64: v, Valid: true}
			}
			if req.Bin != nil {
				b := strings.TrimSpace(*req.Bin)
				if b == "" {
					curBin = sql.NullString{Valid: false}
				} else {
					curBin = sql.NullString{String: b, Valid: true}
				}
			}
			if req.MainCLIBin != nil {
				m := strings.TrimSpace(*req.MainCLIBin)
				if m == "" {
					curMainCLI = sql.NullString{Valid: false}
				} else {
					curMainCLI = sql.NullString{String: m, Valid: true}
				}
			}
			if req.Args != nil {
				rawArgs, _ := json.Marshal(req.Args)
				curArgs = sql.NullString{String: string(rawArgs), Valid: true}
			}
		}
		if req.DefaultModel != nil {
			m := strings.TrimSpace(*req.DefaultModel)
			if m == "" {
				curModel = sql.NullString{Valid: false}
			} else {
				curModel = sql.NullString{String: m, Valid: true}
			}
		}
		if req.DefaultEffort != nil {
			e := strings.TrimSpace(*req.DefaultEffort)
			if e == "" {
				curEffort = sql.NullString{Valid: false}
			} else {
				curEffort = sql.NullString{String: e, Valid: true}
			}
		}
		if req.SystemPrompt != nil {
			p := strings.TrimSpace(*req.SystemPrompt)
			if p == "" {
				curPrompt = sql.NullString{Valid: false}
			} else {
				curPrompt = sql.NullString{String: p, Valid: true}
			}
		}
		if req.MaxLiveWorkers != nil {
			if *req.MaxLiveWorkers <= 0 {
				curMax = sql.NullInt64{Valid: false}
			} else {
				curMax = sql.NullInt64{Int64: int64(*req.MaxLiveWorkers), Valid: true}
			}
		}

		var sourceEnv map[string]string
		if copyFrom != "" && len(copyKeys) > 0 {
			sourceEnv, err = loadEffectiveCopySourceEnvTx(ctx, tx, copyFrom, adapter)
			if err != nil {
				return err
			}
		}

		if len(copyKeys) > 0 || len(unsetKeys) > 0 || len(setEnv) > 0 {
			mergedEnv := map[string]string{}
			for k, v := range parseStoredAgentEnvJSON(curEnvJSON) {
				mergedEnv[k] = v
			}
			for _, k := range copyKeys {
				if val, ok := sourceEnv[k]; ok {
					mergedEnv[k] = val
				}
			}
			for _, k := range unsetKeys {
				delete(mergedEnv, k)
			}
			for k, v := range setEnv {
				mergedEnv[k] = v
			}
			if len(mergedEnv) == 0 {
				curEnvJSON = sql.NullString{Valid: false}
			} else {
				rawEnv, err := json.Marshal(mergedEnv)
				if err != nil {
					return err
				}
				curEnvJSON = sql.NullString{String: string(rawEnv), Valid: true}
			}
		}

		_, err = tx.ExecContext(ctx, `
			INSERT INTO machine_agent_settings (
				machine_id, adapter, enabled, bin, main_cli_bin, args_json, default_model, default_effort, system_prompt, max_live_workers, env_json, updated_at
			)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(machine_id, adapter) DO UPDATE SET
				enabled = excluded.enabled,
				bin = excluded.bin,
				main_cli_bin = excluded.main_cli_bin,
				args_json = excluded.args_json,
				default_model = excluded.default_model,
				default_effort = excluded.default_effort,
				system_prompt = excluded.system_prompt,
				max_live_workers = excluded.max_live_workers,
				env_json = excluded.env_json,
				updated_at = excluded.updated_at
		`, machineID, string(adapter), curEnabled, curBin, curMainCLI, curArgs, curModel, curEffort, curPrompt, curMax, curEnvJSON, now)
		return err
	})
	return now, err
}
