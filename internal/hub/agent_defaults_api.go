package hub

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

const (
	maxHubAgentDefaultEffortBytes = 128
	maxHubAgentSystemPromptBytes  = 32768
)

func isRestrictedWorkerMachine(role protocol.MachineRole, transport protocol.TransportMode) bool {
	return role == protocol.MachineRoleWorker || transport == protocol.TransportSSHOutbound
}

// mergeEffectiveMachineAgentSettings merges workspace-wide _global defaults with per-machine
// sparse overrides. Restricted worker machines (role == "worker" or transport == "ssh_outbound")
// NEVER auto-inherit secret env vars from _global; they only inherit defaultModel, defaultEffort,
// systemPrompt, maxLiveWorkers, and non-sensitive readable URL/host env entries.
// Explicit local env entries (including human-initiated CopyEnvFrom saved onto the machine's row)
// are always honored.
func mergeEffectiveMachineAgentSettings(
	role protocol.MachineRole,
	transport protocol.TransportMode,
	globalSettings map[string]protocol.RunnerAgentConfig,
	localSettings map[string]protocol.RunnerAgentConfig,
	globalRev int64,
	localRev int64,
) (map[string]protocol.RunnerAgentConfig, int64) {
	rev := localRev
	if globalRev > rev {
		rev = globalRev
	}
	if len(globalSettings) == 0 && len(localSettings) == 0 {
		return map[string]protocol.RunnerAgentConfig{}, rev
	}
	restricted := isRestrictedWorkerMachine(role, transport)

	keys := make(map[string]struct{}, len(globalSettings)+len(localSettings))
	for k := range globalSettings {
		keys[k] = struct{}{}
	}
	for k := range localSettings {
		keys[k] = struct{}{}
	}

	out := make(map[string]protocol.RunnerAgentConfig, len(keys))
	for key := range keys {
		g := globalSettings[key]
		l := localSettings[key]

		eff := l
		if len(l.Args) > 0 {
			eff.Args = append([]string(nil), l.Args...)
		}
		if eff.DefaultModel == "" && g.DefaultModel != "" {
			eff.DefaultModel = g.DefaultModel
		}
		if eff.DefaultEffort == "" && g.DefaultEffort != "" {
			eff.DefaultEffort = g.DefaultEffort
		}
		if eff.SystemPrompt == "" && g.SystemPrompt != "" {
			eff.SystemPrompt = g.SystemPrompt
		}
		if eff.MaxLiveWorkers <= 0 && g.MaxLiveWorkers > 0 {
			eff.MaxLiveWorkers = g.MaxLiveWorkers
		}

		mergedEnv := make(map[string]string, len(g.Env)+len(l.Env))
		for k, v := range g.Env {
			if !restricted || protocol.IsReadableAgentEnvValue(k, v) {
				mergedEnv[k] = v
			}
		}
		for k, v := range l.Env {
			mergedEnv[k] = v
		}
		if len(mergedEnv) > 0 {
			eff.Env = mergedEnv
		} else {
			eff.Env = nil
		}
		out[key] = eff
	}
	return out, rev
}

func (s *Server) effectiveMachineAgentSettings(ctx context.Context, machineID string) (map[string]protocol.RunnerAgentConfig, int64, error) {
	if s == nil || s.store == nil {
		return nil, 0, errors.New("store unavailable")
	}
	snap, err := s.store.GetMachineAgentSettingsSnapshot(ctx, machineID)
	if err != nil {
		return nil, 0, err
	}
	transport := snap.TransportMode
	if transport == "" {
		s.mu.RLock()
		if mCfg, ok := s.machines.Machines[machineID]; ok {
			transport = mCfg.Transport
		}
		s.mu.RUnlock()
	}
	eff, rev := mergeEffectiveMachineAgentSettings(
		snap.Role,
		transport,
		snap.GlobalSettings,
		snap.LocalSettings,
		snap.GlobalRev,
		snap.LocalRev,
	)
	return eff, rev, nil
}

func (s *Server) pushEffectiveConfigToMachine(ctx context.Context, machineID string) error {
	if s == nil || s.runners == nil {
		return nil
	}
	if !s.runners.IsConnected(machineID) || !s.runners.HasCapability(machineID, protocol.RunnerCapAgentsV1) {
		return nil
	}
	eff, rev, err := s.effectiveMachineAgentSettings(ctx, machineID)
	if err != nil {
		return err
	}
	return s.runners.SendConfig(machineID, protocol.RunnerConfigFrame{
		Type:      protocol.RunnerMsgConfig,
		ConfigRev: rev,
		Agents:    eff,
	})
}

func (s *Server) pushEffectiveConfigToAllConnectedRunners(ctx context.Context) {
	if s == nil || s.runners == nil {
		return
	}
	for _, machineID := range s.runners.ConnectedMachineIDs() {
		_ = s.pushEffectiveConfigToMachine(ctx, machineID)
	}
}

func validateAgentOverrideFields(req protocol.UpdateMachineAgentRequest) (code, msg string, ok bool) {
	if req.DefaultEffort != nil {
		trimmed := strings.TrimSpace(*req.DefaultEffort)
		if len(trimmed) > maxHubAgentDefaultEffortBytes || strings.ContainsAny(trimmed, "\r\n\x00") {
			return "ERR_INVALID_INPUT", "defaultEffort must be a single line up to 128 bytes", false
		}
	}
	if req.SystemPrompt != nil {
		trimmed := strings.TrimSpace(*req.SystemPrompt)
		if len(trimmed) > maxHubAgentSystemPromptBytes || strings.ContainsRune(trimmed, '\x00') {
			return "ERR_INVALID_INPUT", "systemPrompt must not exceed 32768 bytes or contain NUL bytes", false
		}
	}
	copyFrom := strings.TrimSpace(req.CopyEnvFrom)
	if copyFrom == "" && len(req.CopyEnvKeys) > 0 {
		return "ERR_INVALID_INPUT", "copyEnvFrom is required when copyEnvKeys is set", false
	}
	if copyFrom != "" && copyFrom != protocol.GlobalAgentSettingsScope && protocol.IsReservedMachineID(copyFrom) {
		return "ERR_INVALID_INPUT", "invalid copyEnvFrom machineId", false
	}
	for _, k := range req.CopyEnvKeys {
		if err := protocol.ValidateAgentEnvKey(k); err != nil {
			return "ERR_INVALID_ENV_KEY", err.Error(), false
		}
	}
	for k, v := range req.SetEnv {
		if err := protocol.ValidateAgentEnvKey(k); err != nil {
			return "ERR_INVALID_ENV_KEY", err.Error(), false
		}
		if err := protocol.ValidateAgentEnvValue(v); err != nil {
			return "ERR_INVALID_ENV_KEY", err.Error(), false
		}
	}
	for _, k := range req.UnsetEnv {
		if err := protocol.ValidateAgentEnvKey(k); err != nil {
			return "ERR_INVALID_ENV_KEY", err.Error(), false
		}
	}
	return "", "", true
}

func (s *Server) registerAgentRoutes(api chi.Router) {
	api.Get("/agents/defaults", s.handleGetGlobalAgentDefaults)
	api.Patch("/agents/defaults/{adapter}", s.handleUpdateGlobalAgentDefault)
	api.Post("/machines/{machineId}/agents/probe", s.handleProbeMachineAgents)
	api.Post("/machines/{machineId}/quotas/refresh", s.handleRefreshMachineQuotas)
	api.Post("/machines/{machineId}/agents/{adapter}/test", s.handleTestMachineAgent)
	api.Post("/machines/{machineId}/agents/{adapter}/install", s.handleInstallMachineAgent)
	api.Post("/machines/{machineId}/agents/{adapter}/auth/start", s.handleStartAgentAuth)
	api.Post("/machines/{machineId}/agents/{adapter}/auth/logout", s.handleLogoutAgentAuth)
	api.Get("/machines/{machineId}/agents/{adapter}/auth/{sessionId}", s.handleGetAgentAuthStatus)
	api.Post("/machines/{machineId}/agents/{adapter}/auth/{sessionId}/input", s.handleSubmitAgentAuthInput)
	api.Post("/machines/{machineId}/agents/{adapter}/auth/{sessionId}/cancel", s.handleCancelAgentAuth)
	api.Patch("/machines/{machineId}/agents/{adapter}", s.handleUpdateMachineAgent)
}

func (s *Server) attachBootstrapAgentDefaults(ctx context.Context, resp *protocol.BootstrapResponse) {
	if defaults, _, err := s.store.GetGlobalAgentDefaultsView(ctx); err == nil {
		resp.AgentDefaults = defaults
	}
}

func (s *Server) handleGetGlobalAgentDefaults(w http.ResponseWriter, r *http.Request) {
	defaults, _, err := s.store.GetGlobalAgentDefaultsView(r.Context())
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "ERR_AGENT_DEFAULTS", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, protocol.GlobalAgentDefaultsResponse{
		AgentDefaults: defaults,
	})
}

func (s *Server) handleUpdateGlobalAgentDefault(w http.ResponseWriter, r *http.Request) {
	adp := protocol.Adapter(strings.TrimSpace(chi.URLParam(r, "adapter")))
	if !protocol.SessionAdapter(adp).IsValid() {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_ADAPTER", "unsupported adapter")
		return
	}
	var req protocol.UpdateMachineAgentRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<17)).Decode(&req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_JSON", "invalid request body")
		return
	}
	if req.Enabled != nil {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_INPUT", "enabled cannot be set on global defaults")
		return
	}
	if req.Bin != nil && strings.TrimSpace(*req.Bin) != "" {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_INPUT", "bin cannot be set on global defaults")
		return
	}
	if req.MainCLIBin != nil && strings.TrimSpace(*req.MainCLIBin) != "" {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_INPUT", "mainCliBin cannot be set on global defaults")
		return
	}
	if len(req.Args) > 0 {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_INPUT", "args cannot be set on global defaults")
		return
	}
	if code, msg, ok := validateAgentOverrideFields(req); !ok {
		writeAPIError(w, http.StatusBadRequest, code, msg)
		return
	}

	_, err := s.store.UpsertMachineAgentSetting(r.Context(), protocol.GlobalAgentSettingsScope, adp, req)
	if errors.Is(err, store.ErrInvalidInput) {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_INPUT", err.Error())
		return
	}
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "ERR_AGENT_DEFAULT_UPDATE", err.Error())
		return
	}

	clearModel := req.DefaultModel != nil && strings.TrimSpace(*req.DefaultModel) == ""
	clearEffort := req.DefaultEffort != nil && strings.TrimSpace(*req.DefaultEffort) == ""
	if clearModel || clearEffort {
		s.clearStaleCachedProbeDefaults(r.Context(), adp, clearModel, clearEffort)
	}

	s.pushEffectiveConfigToAllConnectedRunners(r.Context())
	s.broker.Notify()

	defaults, _, err := s.store.GetGlobalAgentDefaultsView(r.Context())
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "ERR_AGENT_DEFAULTS", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, protocol.GlobalAgentDefaultsResponse{
		AgentDefaults: defaults,
	})
}

func (s *Server) clearStaleCachedProbeDefaults(ctx context.Context, adp protocol.Adapter, clearModel, clearEffort bool) {
	if s == nil || s.store == nil || (!clearModel && !clearEffort) {
		return
	}
	machineSet := map[string]struct{}{}
	if reg, err := s.store.ListRegistryMachines(ctx); err == nil {
		for id := range reg {
			machineSet[id] = struct{}{}
		}
	}
	if s.runners != nil {
		for _, id := range s.runners.ConnectedMachineIDs() {
			machineSet[id] = struct{}{}
		}
	}
	for mid := range machineSet {
		localSettings, _, _ := s.store.GetMachineAgentSettings(ctx, mid)
		lc := localSettings[string(adp)]
		probes, err := s.store.GetMachineAgentProbes(ctx, mid)
		if err != nil || len(probes) == 0 {
			continue
		}
		changed := false
		for i := range probes {
			if probes[i].Adapter != adp {
				continue
			}
			if clearModel && lc.DefaultModel == "" && probes[i].DefaultModel != "" {
				probes[i].DefaultModel = ""
				changed = true
			}
			if clearEffort && lc.DefaultEffort == "" && probes[i].DefaultEffort != "" {
				probes[i].DefaultEffort = ""
				changed = true
			}
		}
		if changed {
			if ev, err := s.store.SaveMachineAgentProbes(ctx, mid, probes, nil); err == nil && ev != nil {
				s.broker.Broadcast(*ev)
			}
		}
	}
}

func (s *Server) effectiveAdapterModelEffortDefaults(ctx context.Context, projectID, machineID string, adapter protocol.Adapter) (defaultModel, defaultEffort string) {
	if s == nil || s.store == nil || !protocol.SessionAdapter(adapter).IsValid() {
		return "", ""
	}
	if globalSettings, _, err := s.store.GetMachineAgentSettings(ctx, protocol.GlobalAgentSettingsScope); err == nil {
		if gc, ok := globalSettings[string(adapter)]; ok {
			if m := strings.TrimSpace(gc.DefaultModel); m != "" {
				defaultModel = m
			}
			if e := strings.TrimSpace(gc.DefaultEffort); e != "" {
				defaultEffort = e
			}
		}
	}
	s.mu.RLock()
	if pCfg, ok := s.projects.Projects[projectID]; ok {
		sameAdapter := pCfg.DefaultAdapter == "" || pCfg.DefaultAdapter == adapter
		if sameAdapter && strings.TrimSpace(pCfg.DefaultModelConfig.Model) != "" {
			defaultModel = strings.TrimSpace(pCfg.DefaultModelConfig.Model)
		}
		if sameAdapter && strings.TrimSpace(pCfg.DefaultModelConfig.ThoughtLevel) != "" {
			defaultEffort = strings.TrimSpace(pCfg.DefaultModelConfig.ThoughtLevel)
		}
	}
	s.mu.RUnlock()
	if localSettings, _, err := s.store.GetMachineAgentSettings(ctx, machineID); err == nil {
		if lc, ok := localSettings[string(adapter)]; ok {
			if m := strings.TrimSpace(lc.DefaultModel); m != "" {
				defaultModel = m
			}
			if e := strings.TrimSpace(lc.DefaultEffort); e != "" {
				defaultEffort = e
			}
		}
	}
	return defaultModel, defaultEffort
}

func (s *Server) mergeFollowupAdapterSwitchDefaults(
	ctx context.Context,
	projectID, machineID string,
	prevAdapter, nextAdapter protocol.Adapter,
	reqCfg map[string]string,
) map[string]string {
	if nextAdapter == "" || prevAdapter == "" || nextAdapter == prevAdapter {
		return reqCfg
	}
	hasModel := strings.TrimSpace(reqCfg["model"]) != ""
	hasEffort := strings.TrimSpace(reqCfg["thought_level"]) != "" ||
		strings.TrimSpace(reqCfg["effort"]) != "" ||
		strings.TrimSpace(reqCfg["reasoning_effort"]) != ""
	if hasModel && hasEffort {
		return reqCfg
	}
	defModel, defEffort := s.effectiveAdapterModelEffortDefaults(ctx, projectID, machineID, nextAdapter)
	if (hasModel || defModel == "") && (hasEffort || defEffort == "") {
		return reqCfg
	}
	out := make(map[string]string, len(reqCfg)+2)
	for k, v := range reqCfg {
		out[k] = v
	}
	if !hasModel && defModel != "" {
		out["model"] = defModel
	}
	if !hasEffort && defEffort != "" {
		out["thought_level"] = defEffort
	}
	return out
}

func (s *Server) mergeForkFollowupConfig(
	ctx context.Context,
	projectID, machineID string,
	prevAdapter, nextAdapter protocol.Adapter,
	parentCfg, reqCfg map[string]string,
) map[string]string {
	adapterChanged := nextAdapter != "" && prevAdapter != "" && nextAdapter != prevAdapter
	out := map[string]string{}
	for k, v := range parentCfg {
		if adapterChanged && (k == "model" || k == "thought_level" || k == "effort" || k == "reasoning_effort") {
			continue
		}
		out[k] = v
	}
	effectiveReq := s.mergeFollowupAdapterSwitchDefaults(ctx, projectID, machineID, prevAdapter, nextAdapter, reqCfg)
	for k, v := range effectiveReq {
		if strings.TrimSpace(v) != "" {
			out[k] = v
		}
	}
	return out
}
