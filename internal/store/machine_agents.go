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

// SaveMachineAgentProbes stores the latest AgentProbes reported by a Runner and updates ready adapters.
// Persisted EnvKeys are always deduplicated, validated, and sorted (never storing plaintext values).
func (s *Store) SaveMachineAgentProbes(ctx context.Context, machineID string, probes []protocol.AgentProbe, runnerCaps []string) (*protocol.EventRecord, error) {
	now := time.Now().UnixMilli()
	sanitized := make([]protocol.AgentProbe, len(probes))
	for i, p := range probes {
		p.EnvKeys = protocol.SanitizeAgentEnvKeys(p.EnvKeys)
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
	}
	return probes, nil
}

// GetMachineAgentSettings loads Hub-managed sparse agent overrides for one machine.
func (s *Store) GetMachineAgentSettings(ctx context.Context, machineID string) (map[string]protocol.RunnerAgentConfig, int64, error) {
	out := map[string]protocol.RunnerAgentConfig{}
	var rev int64
	rows, err := s.ro.QueryContext(ctx, `
		SELECT adapter, enabled, bin, main_cli_bin, args_json, default_model, max_live_workers, env_json, updated_at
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
		var bin, mainCLIBin, argsJSON, defModel, envJSON sql.NullString
		var maxWorkers sql.NullInt64
		var updatedAt int64
		if err := rows.Scan(&adapter, &enabled, &bin, &mainCLIBin, &argsJSON, &defModel, &maxWorkers, &envJSON, &updatedAt); err != nil {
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
		if maxWorkers.Valid {
			cfg.MaxLiveWorkers = int(maxWorkers.Int64)
		}
		if envJSON.Valid && envJSON.String != "" {
			var parsed map[string]string
			if json.Unmarshal([]byte(envJSON.String), &parsed) == nil {
				cfg.Env = sanitizeStoredAgentEnv(parsed)
			}
		}
		if updatedAt > rev {
			rev = updatedAt
		}
		out[adapter] = cfg
	}
	return out, rev, rows.Err()
}

// UpsertMachineAgentSetting patches one adapter's sparse override row for machineID.
// UnsetEnv is applied before SetEnv inside the write transaction; invalid keys/values or
// non-absolute custom binary paths fail with ErrInvalidInput.
func (s *Store) UpsertMachineAgentSetting(
	ctx context.Context,
	machineID string,
	adapter protocol.Adapter,
	req protocol.UpdateMachineAgentRequest,
) (int64, error) {
	if !protocol.SessionAdapter(adapter).IsValid() {
		return 0, fmt.Errorf("%w: unsupported session adapter %q", ErrInvalidInput, adapter)
	}
	if req.MainCLIBin != nil {
		trimmed := strings.TrimSpace(*req.MainCLIBin)
		if trimmed != "" && !filepath.IsAbs(protocol.ExpandPath(trimmed)) {
			return 0, fmt.Errorf("%w: mainCliBin must be an absolute path", ErrInvalidInput)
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
		var exists string
		if err := tx.QueryRowContext(ctx, `SELECT machine_id FROM machines WHERE machine_id = ?`, machineID).Scan(&exists); errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: machine %s", ErrNotFound, machineID)
		} else if err != nil {
			return err
		}

		var curEnabled sql.NullInt64
		var curBin, curMainCLI, curArgs, curModel, curEnvJSON sql.NullString
		var curMax sql.NullInt64
		err := tx.QueryRowContext(ctx, `
			SELECT enabled, bin, main_cli_bin, args_json, default_model, max_live_workers, env_json
			FROM machine_agent_settings
			WHERE machine_id = ? AND adapter = ?
		`, machineID, string(adapter)).Scan(&curEnabled, &curBin, &curMainCLI, &curArgs, &curModel, &curMax, &curEnvJSON)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}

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
		if req.DefaultModel != nil {
			m := strings.TrimSpace(*req.DefaultModel)
			if m == "" {
				curModel = sql.NullString{Valid: false}
			} else {
				curModel = sql.NullString{String: m, Valid: true}
			}
		}
		if req.MaxLiveWorkers != nil {
			if *req.MaxLiveWorkers <= 0 {
				curMax = sql.NullInt64{Valid: false}
			} else {
				curMax = sql.NullInt64{Int64: int64(*req.MaxLiveWorkers), Valid: true}
			}
		}
		if len(unsetKeys) > 0 || len(setEnv) > 0 {
			mergedEnv := map[string]string{}
			if curEnvJSON.Valid && curEnvJSON.String != "" {
				var parsed map[string]string
				if json.Unmarshal([]byte(curEnvJSON.String), &parsed) == nil {
					for k, v := range sanitizeStoredAgentEnv(parsed) {
						mergedEnv[k] = v
					}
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
				machine_id, adapter, enabled, bin, main_cli_bin, args_json, default_model, max_live_workers, env_json, updated_at
			)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(machine_id, adapter) DO UPDATE SET
				enabled = excluded.enabled,
				bin = excluded.bin,
				main_cli_bin = excluded.main_cli_bin,
				args_json = excluded.args_json,
				default_model = excluded.default_model,
				max_live_workers = excluded.max_live_workers,
				env_json = excluded.env_json,
				updated_at = excluded.updated_at
		`, machineID, string(adapter), curEnabled, curBin, curMainCLI, curArgs, curModel, curMax, curEnvJSON, now)
		return err
	})
	return now, err
}
