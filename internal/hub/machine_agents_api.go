package hub

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

func isSingleTrackAdapter(adp protocol.Adapter) bool {
	return adp == protocol.AdapterAgy || adp == protocol.AdapterOpenCode
}

func effectiveSingleTrackPath(mainCLIBin, bin string) string {
	if s := strings.TrimSpace(mainCLIBin); s != "" {
		return s
	}
	return strings.TrimSpace(bin)
}

func mergeMachineAgents(
	mv protocol.MachineView,
	ym protocol.MachineConfig,
	inYAML bool,
	globalSettings map[string]protocol.RunnerAgentConfig,
	localSettings map[string]protocol.RunnerAgentConfig,
) []protocol.AgentProbe {
	byAdapter := map[protocol.Adapter]protocol.AgentProbe{}
	for _, p := range mv.Agents {
		byAdapter[p.Adapter] = p
	}
	readySet := map[protocol.Adapter]bool{}
	for _, a := range mv.Adapters {
		readySet[a] = true
	}

	restricted := isRestrictedWorkerMachine(mv.Role, mv.TransportMode)
	effectiveSettings, _ := mergeEffectiveMachineAgentSettings(mv.Role, mv.TransportMode, globalSettings, localSettings, 0, 0)

	result := make([]protocol.AgentProbe, 0, len(protocol.Phase1ImplementedSessionAdapters))
	for _, adp := range protocol.Phase1ImplementedSessionAdapters {
		probe, hasProbe := byAdapter[adp]
		if !hasProbe {
			probe = protocol.AgentProbe{
				Adapter: adp,
				Enabled: true,
				State:   protocol.AgentStateNotInstalled,
				Source:  "none",
			}
			if readySet[adp] {
				probe.State = protocol.AgentStateReady
				probe.Source = "file"
			}
		}
		_, canInstall := protocol.PinnedBridgePackages[adp]
		probe.CanInstall = canInstall

		var locked []string
		singleTrack := isSingleTrackAdapter(adp)
		if inYAML {
			if yCfg, ok := ym.Adapters[string(adp)]; ok {
				if singleTrack {
					if effYAML := effectiveSingleTrackPath(yCfg.MainCLIBin, yCfg.Bin); effYAML != "" {
						locked = append(locked, "bin", "mainCliBin")
						if probe.BridgeBin == "" {
							probe.BridgeBin = effYAML
						}
						if probe.MainCLI == "" {
							probe.MainCLI = effYAML
						}
					}
				} else {
					if strings.TrimSpace(yCfg.Bin) != "" {
						locked = append(locked, "bin")
						if probe.BridgeBin == "" {
							probe.BridgeBin = yCfg.Bin
						}
					}
					if strings.TrimSpace(yCfg.MainCLIBin) != "" {
						locked = append(locked, "mainCliBin")
						if probe.MainCLI == "" {
							probe.MainCLI = yCfg.MainCLIBin
						}
					}
				}
				if len(yCfg.DefaultArgs) > 0 {
					locked = append(locked, "args")
				}
				if yCfg.MaxLiveWorkers > 0 {
					locked = append(locked, "maxLiveWorkers")
					if probe.MaxLiveWorkers == 0 {
						probe.MaxLiveWorkers = yCfg.MaxLiveWorkers
					}
				}
			}
		}

		gc, hasGlobal := globalSettings[string(adp)]
		lc, hasLocal := localSettings[string(adp)]
		ec, hasEff := effectiveSettings[string(adp)]

		if hasLocal {
			if lc.Enabled != nil {
				probe.Enabled = *lc.Enabled
				if !*lc.Enabled {
					probe.State = protocol.AgentStateDisabled
				}
			}
			if singleTrack {
				if effHub := effectiveSingleTrackPath(lc.MainCLIBin, lc.Bin); effHub != "" && !slices.Contains(locked, "bin") && !slices.Contains(locked, "mainCliBin") {
					probe.BridgeBin = effHub
					probe.MainCLI = effHub
				}
			} else {
				if lc.Bin != "" && !slices.Contains(locked, "bin") {
					probe.BridgeBin = lc.Bin
				}
				if lc.MainCLIBin != "" && !slices.Contains(locked, "mainCliBin") {
					probe.MainCLI = lc.MainCLIBin
				}
			}
		}

		// SystemPrompt is strictly Hub-managed; always project the current effective value (including empty after clearing).
		probe.SystemPrompt = ec.SystemPrompt
		if hasEff {
			probe.DefaultModel = ec.DefaultModel
			probe.DefaultEffort = ec.DefaultEffort
			if ec.MaxLiveWorkers > 0 && !slices.Contains(locked, "maxLiveWorkers") {
				probe.MaxLiveWorkers = ec.MaxLiveWorkers
			}
			// One-way masked projection: expose sorted valid env keys and strictly validated readable URLs only.
			probe.EnvKeys = protocol.SortedValidAgentEnvKeys(ec.Env)
			probe.ReadableEnv = protocol.ExtractReadableAgentEnv(ec.Env)
		} else {
			probe.EnvKeys = protocol.SanitizeAgentEnvKeys(probe.EnvKeys)
			probe.ReadableEnv = protocol.ExtractReadableAgentEnv(probe.ReadableEnv)
		}

		var inheritedFields []string
		if lc.DefaultEffort == "" && gc.DefaultEffort != "" {
			inheritedFields = append(inheritedFields, "defaultEffort")
		}
		if lc.DefaultModel == "" && gc.DefaultModel != "" {
			inheritedFields = append(inheritedFields, "defaultModel")
		}
		if !slices.Contains(locked, "maxLiveWorkers") && lc.MaxLiveWorkers <= 0 && gc.MaxLiveWorkers > 0 {
			inheritedFields = append(inheritedFields, "maxLiveWorkers")
		}
		if lc.SystemPrompt == "" && gc.SystemPrompt != "" {
			inheritedFields = append(inheritedFields, "systemPrompt")
		}
		probe.InheritedFields = inheritedFields

		var overriddenFields []string
		if hasLocal {
			if lc.Bin != "" && !slices.Contains(locked, "bin") {
				overriddenFields = append(overriddenFields, "bin")
			}
			if lc.DefaultEffort != "" {
				overriddenFields = append(overriddenFields, "defaultEffort")
			}
			if lc.DefaultModel != "" {
				overriddenFields = append(overriddenFields, "defaultModel")
			}
			if lc.MainCLIBin != "" && !slices.Contains(locked, "mainCliBin") {
				overriddenFields = append(overriddenFields, "mainCliBin")
			}
			if lc.MaxLiveWorkers > 0 && !slices.Contains(locked, "maxLiveWorkers") {
				overriddenFields = append(overriddenFields, "maxLiveWorkers")
			}
			if lc.SystemPrompt != "" {
				overriddenFields = append(overriddenFields, "systemPrompt")
			}
		}
		probe.OverriddenFields = overriddenFields

		var inheritedEnvKeys []string
		if hasGlobal && len(gc.Env) > 0 {
			for k, v := range gc.Env {
				if protocol.ValidateAgentEnvKey(k) != nil || protocol.ValidateAgentEnvValue(v) != nil {
					continue
				}
				if restricted && !protocol.IsReadableAgentEnvValue(k, v) {
					continue
				}
				if _, overridden := lc.Env[k]; !overridden {
					inheritedEnvKeys = append(inheritedEnvKeys, k)
				}
			}
			sort.Strings(inheritedEnvKeys)
		}
		probe.InheritedEnvKeys = inheritedEnvKeys

		probe.LockedFields = locked
		result = append(result, probe)
	}
	return result
}

func (s *Server) mergeMachineAgentsForMachine(ctx context.Context, machineID string, probes []protocol.AgentProbe) []protocol.AgentProbe {
	yamlMachines := s.effectiveYAMLMachines()
	ym, inYAML := yamlMachines[machineID]
	role := protocol.MachineRoleWorker
	var transport protocol.TransportMode
	var globalSettings, localSettings map[string]protocol.RunnerAgentConfig
	if snap, err := s.store.GetMachineAgentSettingsSnapshot(ctx, machineID); err == nil {
		role = snap.Role
		transport = snap.TransportMode
		globalSettings = snap.GlobalSettings
		localSettings = snap.LocalSettings
	} else {
		globalSettings, _, _ = s.store.GetMachineAgentSettings(ctx, protocol.GlobalAgentSettingsScope)
		localSettings, _, _ = s.store.GetMachineAgentSettings(ctx, machineID)
	}
	return mergeMachineAgents(protocol.MachineView{
		MachineID:     machineID,
		Role:          role,
		TransportMode: transport,
		Agents:        probes,
	}, ym, inYAML, globalSettings, localSettings)
}

func (s *Server) handleProbeMachineAgents(w http.ResponseWriter, r *http.Request) {
	machineID := chi.URLParam(r, "machineId")
	if !s.runners.IsConnected(machineID) {
		writeAPIError(w, http.StatusServiceUnavailable, "ERR_MACHINE_OFFLINE", "machine runner is not connected")
		return
	}
	if !s.runners.HasCapability(machineID, protocol.RunnerCapAgentsV1) {
		writeAPIError(w, http.StatusNotImplemented, "ERR_CAPABILITY_UNSUPPORTED", "runner version does not support remote agent probing")
		return
	}
	res, err := s.runners.CallRPC(r.Context(), machineID, "probe", nil, 25*time.Second)
	if err != nil {
		writeAPIError(w, http.StatusBadGateway, "ERR_RUNNER_RPC", err.Error())
		return
	}
	if !res.OK {
		writeAPIError(w, http.StatusBadGateway, "ERR_RUNNER_PROBE", res.Error)
		return
	}
	probes := decodeRPCField[[]protocol.AgentProbe](res.Data, "agents")
	if len(probes) > 0 {
		if ev, err := s.store.SaveMachineAgentProbes(r.Context(), machineID, probes, nil); err == nil && ev != nil {
			s.broker.Broadcast(*ev)
		}
		probes = s.mergeMachineAgentsForMachine(r.Context(), machineID, probes)
	}
	quotas := decodeRPCField[[]protocol.AgentQuotaSnapshot](res.Data, "agentQuotas")
	if len(quotas) > 0 {
		if merged, ev, err := s.store.SaveMachineAgentQuotas(r.Context(), machineID, quotas); err == nil {
			quotas = merged
			if ev != nil {
				s.broker.Broadcast(*ev)
			}
		}
	}
	writeJSON(w, http.StatusOK, protocol.MachineAgentActionResponse{
		MachineID:   machineID,
		Agents:      probes,
		AgentQuotas: quotas,
	})
}

func (s *Server) handleRefreshMachineQuotas(w http.ResponseWriter, r *http.Request) {
	machineID := chi.URLParam(r, "machineId")
	s.mu.RLock()
	_, exists := s.machines.Machines[machineID]
	s.mu.RUnlock()
	if !exists {
		writeAPIError(w, http.StatusNotFound, "ERR_MACHINE_NOT_FOUND", "machine not found")
		return
	}
	var req protocol.RefreshMachineQuotasRequest
	if r.Body != nil {
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
			writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_JSON", "invalid request body")
			return
		}
	}
	adp := protocol.Adapter(strings.TrimSpace(string(req.Adapter)))
	if adp != "" && !protocol.SessionAdapter(adp).IsValid() {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_ADAPTER", "unsupported adapter")
		return
	}
	if !s.runners.IsConnected(machineID) {
		writeAPIError(w, http.StatusServiceUnavailable, "ERR_MACHINE_OFFLINE", "machine runner is not connected")
		return
	}
	if !s.runners.HasCapability(machineID, protocol.RunnerCapQuotasV1) {
		writeAPIError(w, http.StatusNotImplemented, "ERR_CAPABILITY_UNSUPPORTED", "runner version does not support quota probing")
		return
	}
	force := true
	if req.Force != nil {
		force = *req.Force
	}
	rpcArgs := map[string]any{"force": force}
	if adp != "" {
		rpcArgs["adapter"] = string(adp)
	}
	res, err := s.runners.CallRPC(r.Context(), machineID, "probe_quotas", rpcArgs, 25*time.Second)
	if err != nil {
		writeAPIError(w, http.StatusBadGateway, "ERR_RUNNER_RPC", err.Error())
		return
	}
	if !res.OK {
		writeAPIError(w, http.StatusBadGateway, "ERR_RUNNER_QUOTAS", res.Error)
		return
	}
	quotas := decodeRPCField[[]protocol.AgentQuotaSnapshot](res.Data, "agentQuotas")
	if quotas == nil {
		quotas = []protocol.AgentQuotaSnapshot{}
	}
	if merged, ev, err := s.store.SaveMachineAgentQuotas(r.Context(), machineID, quotas); err == nil {
		quotas = merged
		if ev != nil {
			s.broker.Broadcast(*ev)
		}
	}
	writeJSON(w, http.StatusOK, protocol.MachineQuotasResponse{
		MachineID:   machineID,
		AgentQuotas: quotas,
	})
}

func (s *Server) handleTestMachineAgent(w http.ResponseWriter, r *http.Request) {
	machineID := chi.URLParam(r, "machineId")
	adp := protocol.Adapter(chi.URLParam(r, "adapter"))
	if !protocol.SessionAdapter(adp).IsValid() {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_ADAPTER", "unsupported adapter")
		return
	}
	if !s.runners.IsConnected(machineID) {
		writeAPIError(w, http.StatusServiceUnavailable, "ERR_MACHINE_OFFLINE", "machine runner is not connected")
		return
	}
	if !s.runners.HasCapability(machineID, protocol.RunnerCapAgentsV1) {
		writeAPIError(w, http.StatusNotImplemented, "ERR_CAPABILITY_UNSUPPORTED", "runner does not support remote agent test")
		return
	}
	var req protocol.TestMachineAgentRequest
	if r.Body != nil {
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<14)).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
			writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_JSON", "invalid request body")
			return
		}
	}
	model := strings.TrimSpace(req.Model)
	if len(model) > 256 || strings.ContainsAny(model, "\r\n\x00") {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_INPUT", "invalid model")
		return
	}
	rpcArgs := map[string]any{"adapter": string(adp)}
	if req.LivePrompt {
		rpcArgs["livePrompt"] = true
	}
	if model != "" {
		rpcArgs["model"] = model
	}
	res, err := s.runners.CallRPC(r.Context(), machineID, "test_agent", rpcArgs, 60*time.Second)
	if err != nil {
		writeAPIError(w, http.StatusBadGateway, "ERR_RUNNER_RPC", err.Error())
		return
	}
	probes := decodeRPCField[[]protocol.AgentProbe](res.Data, "agents")
	probe := decodeRPCField[*protocol.AgentProbe](res.Data, "probe")
	if len(probes) > 0 {
		if ev, err := s.store.SaveMachineAgentProbes(r.Context(), machineID, probes, nil); err == nil && ev != nil {
			s.broker.Broadcast(*ev)
		}
		probes = s.mergeMachineAgentsForMachine(r.Context(), machineID, probes)
		for i := range probes {
			if probes[i].Adapter == adp {
				p := probes[i]
				probe = &p
				break
			}
		}
	}
	if !res.OK && probe == nil {
		writeAPIError(w, http.StatusBadGateway, "ERR_AGENT_TEST", res.Error)
		return
	}
	writeJSON(w, http.StatusOK, protocol.MachineAgentActionResponse{
		MachineID: machineID,
		Adapter:   adp,
		Probe:     probe,
		Agents:    probes,
	})
}

func (s *Server) handleInstallMachineAgent(w http.ResponseWriter, r *http.Request) {
	machineID := chi.URLParam(r, "machineId")
	adp := protocol.Adapter(chi.URLParam(r, "adapter"))
	if _, ok := protocol.PinnedBridgePackages[adp]; !ok {
		writeAPIError(w, http.StatusBadRequest, "ERR_INSTALL_UNSUPPORTED", "automatic package installation is only supported for claude, codex, opencode, and pi")
		return
	}
	var req protocol.InstallMachineAgentRequest
	if r.Body != nil {
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<14)).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
			writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_JSON", "invalid request body")
			return
		}
	}
	if !s.runners.IsConnected(machineID) {
		writeAPIError(w, http.StatusServiceUnavailable, "ERR_MACHINE_OFFLINE", "machine runner is not connected")
		return
	}
	if !s.runners.HasCapability(machineID, protocol.RunnerCapAgentsV1) {
		writeAPIError(w, http.StatusNotImplemented, "ERR_CAPABILITY_UNSUPPORTED", "runner does not support remote bridge install")
		return
	}
	rpcArgs := map[string]any{"adapter": string(adp), "upgrade": req.Upgrade}
	res, err := s.runners.CallRPC(r.Context(), machineID, "install_bridge", rpcArgs, 180*time.Second)
	if err != nil {
		writeAPIError(w, http.StatusBadGateway, "ERR_RUNNER_RPC", err.Error())
		return
	}
	probes := decodeRPCField[[]protocol.AgentProbe](res.Data, "agents")
	probe := decodeRPCField[*protocol.AgentProbe](res.Data, "probe")
	if len(probes) > 0 {
		if ev, err := s.store.SaveMachineAgentProbes(r.Context(), machineID, probes, nil); err == nil && ev != nil {
			s.broker.Broadcast(*ev)
		}
		probes = s.mergeMachineAgentsForMachine(r.Context(), machineID, probes)
		for i := range probes {
			if probes[i].Adapter == adp {
				p := probes[i]
				probe = &p
				break
			}
		}
	}
	if !res.OK {
		msg := res.Error
		if msg == "" {
			msg = "agent package installation failed"
		}
		writeAPIError(w, http.StatusBadGateway, "ERR_AGENT_INSTALL", msg)
		return
	}
	writeJSON(w, http.StatusOK, protocol.MachineAgentActionResponse{
		MachineID: machineID,
		Adapter:   adp,
		Probe:     probe,
		Agents:    probes,
	})
}

func (s *Server) handleUpdateMachineAgent(w http.ResponseWriter, r *http.Request) {
	machineID := strings.TrimSpace(chi.URLParam(r, "machineId"))
	if protocol.IsReservedMachineID(machineID) {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_INPUT", "reserved machineId must be updated via /api/agents/defaults")
		return
	}
	adp := protocol.Adapter(chi.URLParam(r, "adapter"))
	if !protocol.SessionAdapter(adp).IsValid() {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_ADAPTER", "unsupported adapter")
		return
	}
	var req protocol.UpdateMachineAgentRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<17)).Decode(&req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_JSON", "invalid request body")
		return
	}

	// Enforce YAML field locks: return 409 ERR_FILE_MANAGED if caller modifies YAML-managed fields.
	yamlMachines := s.effectiveYAMLMachines()
	ym, inYAML := yamlMachines[machineID]
	if inYAML {
		if yCfg, ok := ym.Adapters[string(adp)]; ok {
			if isSingleTrackAdapter(adp) {
				if effYAML := effectiveSingleTrackPath(yCfg.MainCLIBin, yCfg.Bin); effYAML != "" {
					if req.Bin != nil && strings.TrimSpace(*req.Bin) != effYAML {
						writeAPIError(w, http.StatusConflict, "ERR_FILE_MANAGED", "bin is managed in machines.yaml")
						return
					}
					if req.MainCLIBin != nil && strings.TrimSpace(*req.MainCLIBin) != effYAML {
						writeAPIError(w, http.StatusConflict, "ERR_FILE_MANAGED", "mainCliBin is managed in machines.yaml")
						return
					}
				}
			} else {
				if req.Bin != nil && strings.TrimSpace(yCfg.Bin) != "" && strings.TrimSpace(*req.Bin) != strings.TrimSpace(yCfg.Bin) {
					writeAPIError(w, http.StatusConflict, "ERR_FILE_MANAGED", "bin is managed in machines.yaml")
					return
				}
				if req.MainCLIBin != nil && strings.TrimSpace(yCfg.MainCLIBin) != "" && strings.TrimSpace(*req.MainCLIBin) != strings.TrimSpace(yCfg.MainCLIBin) {
					writeAPIError(w, http.StatusConflict, "ERR_FILE_MANAGED", "mainCliBin is managed in machines.yaml")
					return
				}
			}
			if req.Args != nil && len(yCfg.DefaultArgs) > 0 {
				writeAPIError(w, http.StatusConflict, "ERR_FILE_MANAGED", "args is managed in machines.yaml")
				return
			}
			if req.MaxLiveWorkers != nil && yCfg.MaxLiveWorkers > 0 && *req.MaxLiveWorkers != yCfg.MaxLiveWorkers {
				writeAPIError(w, http.StatusConflict, "ERR_FILE_MANAGED", "maxLiveWorkers is managed in machines.yaml")
				return
			}
		}
	}
	if req.Bin != nil && strings.TrimSpace(*req.Bin) != "" && !filepath.IsAbs(protocol.ExpandPath(strings.TrimSpace(*req.Bin))) {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_BIN", "custom binary path must be an absolute path")
		return
	}
	if req.MainCLIBin != nil && strings.TrimSpace(*req.MainCLIBin) != "" && !filepath.IsAbs(protocol.ExpandPath(strings.TrimSpace(*req.MainCLIBin))) {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_BIN", "custom mainCliBin path must be an absolute path")
		return
	}
	if code, msg, ok := validateAgentOverrideFields(req); !ok {
		writeAPIError(w, http.StatusBadRequest, code, msg)
		return
	}

	_, err := s.store.UpsertMachineAgentSetting(r.Context(), machineID, adp, req)
	if errors.Is(err, store.ErrNotFound) {
		writeAPIError(w, http.StatusNotFound, "ERR_MACHINE_NOT_FOUND", err.Error())
		return
	}
	if errors.Is(err, store.ErrInvalidInput) {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_INPUT", err.Error())
		return
	}
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "ERR_AGENT_UPDATE", err.Error())
		return
	}

	// Push live effective runner.config update over WS so Runner hot-applies without restart.
	if effSettings, rev, err := s.effectiveMachineAgentSettings(r.Context(), machineID); err == nil && s.runners.IsConnected(machineID) && s.runners.HasCapability(machineID, protocol.RunnerCapAgentsV1) {
		_ = s.runners.SendConfig(machineID, protocol.RunnerConfigFrame{
			Type:      protocol.RunnerMsgConfig,
			ConfigRev: rev,
			Agents:    effSettings,
		})
	}

	// Update cached probes immediately so enabled=false and cleared defaults never wait on async runner re-probe.
	probes, _ := s.store.GetMachineAgentProbes(r.Context(), machineID)
	clearModel := req.DefaultModel != nil && strings.TrimSpace(*req.DefaultModel) == ""
	clearEffort := req.DefaultEffort != nil && strings.TrimSpace(*req.DefaultEffort) == ""
	if (req.Enabled != nil || clearModel || clearEffort) && len(probes) > 0 {
		for i := range probes {
			if probes[i].Adapter == adp {
				if req.Enabled != nil {
					probes[i].Enabled = *req.Enabled
					if !*req.Enabled {
						probes[i].State = protocol.AgentStateDisabled
					}
				}
				if clearModel {
					probes[i].DefaultModel = ""
				}
				if clearEffort {
					probes[i].DefaultEffort = ""
				}
			}
		}
		if ev, err := s.store.SaveMachineAgentProbes(r.Context(), machineID, probes, nil); err == nil && ev != nil {
			s.broker.Broadcast(*ev)
		}
	} else {
		s.broker.Notify()
	}

	merged := s.mergeMachineAgentsForMachine(r.Context(), machineID, probes)
	var updatedProbe *protocol.AgentProbe
	for i := range merged {
		if merged[i].Adapter == adp {
			p := merged[i]
			updatedProbe = &p
			break
		}
	}

	writeJSON(w, http.StatusOK, protocol.MachineAgentActionResponse{
		MachineID: machineID,
		Adapter:   adp,
		Probe:     updatedProbe,
		Agents:    merged,
	})
}

func (s *Server) isAdapterExplicitlyDisabled(ctx context.Context, machineID string, adp protocol.Adapter) bool {
	if s == nil || s.store == nil || !protocol.SessionAdapter(adp).IsValid() {
		return false
	}
	settings, _, err := s.store.GetMachineAgentSettings(ctx, machineID)
	if err != nil {
		return false
	}
	if cfg, ok := settings[string(adp)]; ok && cfg.Enabled != nil && !*cfg.Enabled {
		return true
	}
	return false
}

func (s *Server) effectiveReportedAdapters(ctx context.Context, machineID string) []protocol.Adapter {
	raw := s.runners.ReportedAdapters(machineID)
	if len(raw) == 0 || s.store == nil {
		return raw
	}
	settings, _, err := s.store.GetMachineAgentSettings(ctx, machineID)
	if err != nil || len(settings) == 0 {
		return raw
	}
	out := make([]protocol.Adapter, 0, len(raw))
	for _, adp := range raw {
		if cfg, ok := settings[string(adp)]; ok && cfg.Enabled != nil && !*cfg.Enabled {
			continue
		}
		out = append(out, adp)
	}
	return out
}

func (s *Server) pickReadyAdapterForMachine(ctx context.Context, machineID string) protocol.Adapter {
	settings, _, _ := s.store.GetMachineAgentSettings(ctx, machineID)
	isEnabled := func(adp protocol.Adapter) bool {
		if cfg, ok := settings[string(adp)]; ok && cfg.Enabled != nil && !*cfg.Enabled {
			return false
		}
		return true
	}
	if probes, err := s.store.GetMachineAgentProbes(ctx, machineID); err == nil {
		for _, pref := range protocol.Phase1ImplementedSessionAdapters {
			if !isEnabled(pref) {
				continue
			}
			for _, p := range probes {
				if p.Adapter == pref && p.State == protocol.AgentStateReady && p.Enabled {
					return pref
				}
			}
		}
	}
	if reported := s.effectiveReportedAdapters(ctx, machineID); len(reported) > 0 {
		return reported[0]
	}
	for _, pref := range protocol.Phase1ImplementedSessionAdapters {
		if isEnabled(pref) {
			return pref
		}
	}
	return protocol.AdapterAgy
}
