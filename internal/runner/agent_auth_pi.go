package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"slices"
	"sort"
	"strings"
	"time"

	acp "github.com/coder/acp-go-sdk"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

type piProviderMethodSpec struct {
	ID          string
	Name        string
	Description string
}

var piOverseasMiniMaxSpec = piProviderMethodSpec{
	ID:          "api-key:minimax",
	Name:        "MiniMax 海外站 API Key (minimax.io)",
	Description: "使用海外站 api.minimax.io 凭据写入 Pi 凭据库",
}

var piDomesticAPIKeySpecs = []piProviderMethodSpec{
	{
		ID:          "api-key:minimax-cn",
		Name:        "MiniMax 国内站 API Key (minimaxi.com)",
		Description: "使用国内站 api.minimaxi.com 凭据写入 Pi 凭据库",
	},
	{
		ID:          "api-key:zai-coding-cn",
		Name:        "智谱 GLM 国内站 API Key",
		Description: "使用智谱国内站凭据写入 Pi 凭据库",
	},
	{
		ID:          "api-key:moonshotai-cn",
		Name:        "Moonshot Kimi 国内站 API Key",
		Description: "使用 Moonshot 国内站凭据写入 Pi 凭据库",
	},
	{
		ID:          "api-key:qwen-token-plan-cn",
		Name:        "通义千问 Coding Plan 团队版 API Key",
		Description: "使用通义千问 Coding Plan 团队版国内站凭据写入 Pi 凭据库",
	},
	{
		ID:          "api-key:qwen-token-plan-individual-cn",
		Name:        "通义千问 Coding Plan 个人版 API Key",
		Description: "使用通义千问 Coding Plan 个人版国内站凭据写入 Pi 凭据库",
	},
}

func localizePiAuthMethod(opt protocol.AgentAuthMethod) protocol.AgentAuthMethod {
	low := strings.ToLower(strings.TrimSpace(opt.ID))
	if low == piOverseasMiniMaxSpec.ID {
		opt.Kind = "api_key"
		opt.Name = piOverseasMiniMaxSpec.Name
		opt.Description = piOverseasMiniMaxSpec.Description
		return opt
	}
	for _, spec := range piDomesticAPIKeySpecs {
		if low == spec.ID {
			opt.Kind = "api_key"
			opt.Name = spec.Name
			opt.Description = spec.Description
			return opt
		}
	}
	opt.Name = localizeGenericAuthMethodName(opt.Name)
	return opt
}

// augmentPiDomesticAPIKeyMethods synthesizes built-in domestic Pi API-key providers
// (which pi-acp accepts via Authenticate `_meta["api-key"]` even when omitted from initialize),
// placing `api-key:minimax-cn` immediately BEFORE `api-key:minimax` and registering each
// synthesized provider in apiKeyMethods so UsesAPIKeyMeta returns true.
// Synthesis only runs when initialize advertised at least one `api-key:*` method.
func augmentPiDomesticAPIKeyMethods(
	methods []protocol.AgentAuthMethod,
	apiKeyMethods map[string]acpAPIKeyMethodInfo,
) []protocol.AgentAuthMethod {
	hasAPIKeyPrefix := false
	present := make(map[string]bool, len(methods))
	minimaxIdx := -1
	lastAPIKeyIdx := -1
	for i, m := range methods {
		low := strings.ToLower(strings.TrimSpace(m.ID))
		present[low] = true
		if strings.HasPrefix(low, "api-key:") {
			hasAPIKeyPrefix = true
			lastAPIKeyIdx = i
		}
		if low == piOverseasMiniMaxSpec.ID {
			minimaxIdx = i
		}
	}
	if !hasAPIKeyPrefix {
		return methods
	}

	out := append([]protocol.AgentAuthMethod(nil), methods...)
	var missingMiniMaxCN *protocol.AgentAuthMethod
	var missingOthers []protocol.AgentAuthMethod
	for _, spec := range piDomesticAPIKeySpecs {
		if present[spec.ID] {
			continue
		}
		opt := protocol.AgentAuthMethod{
			ID:          spec.ID,
			Name:        spec.Name,
			Description: spec.Description,
			Kind:        "api_key",
		}
		if apiKeyMethods != nil {
			apiKeyMethods[spec.ID] = acpAPIKeyMethodInfo{
				Name:        spec.Name,
				Description: spec.Description,
			}
		}
		if spec.ID == "api-key:minimax-cn" {
			cp := opt
			missingMiniMaxCN = &cp
		} else {
			missingOthers = append(missingOthers, opt)
		}
	}

	if minimaxIdx >= 0 {
		if missingMiniMaxCN != nil {
			out = slices.Insert(out, minimaxIdx, *missingMiniMaxCN)
			minimaxIdx++
		}
		if len(missingOthers) > 0 {
			out = slices.Insert(out, minimaxIdx+1, missingOthers...)
		}
	} else {
		var allMissing []protocol.AgentAuthMethod
		if missingMiniMaxCN != nil {
			allMissing = append(allMissing, *missingMiniMaxCN)
		}
		allMissing = append(allMissing, missingOthers...)
		if len(allMissing) > 0 {
			insertAt := len(out)
			if lastAPIKeyIdx >= 0 {
				insertAt = lastAPIKeyIdx + 1
			}
			out = slices.Insert(out, insertAt, allMissing...)
		}
	}

	// Always ensure api-key:minimax-cn appears before api-key:minimax even when pi-acp advertised both.
	cnIdx, intlIdx := -1, -1
	for i, m := range out {
		switch strings.ToLower(strings.TrimSpace(m.ID)) {
		case "api-key:minimax-cn":
			cnIdx = i
		case piOverseasMiniMaxSpec.ID:
			intlIdx = i
		}
	}
	if cnIdx > intlIdx && intlIdx >= 0 {
		cn := out[cnIdx]
		out = slices.Delete(out, cnIdx, cnIdx+1)
		out = slices.Insert(out, intlIdx, cn)
	}
	return out
}

type piAuthProviderRaw struct {
	ProviderID string `json:"providerId"`
	Name       string `json:"name"`
	Kind       string `json:"kind"`
	Label      string `json:"label"`
}

type piAuthStatusRaw struct {
	Kind      string              `json:"kind"`
	Label     string              `json:"label"`
	Providers []piAuthProviderRaw `json:"providers"`
}

func normalizePiAuthProviders(raw []piAuthProviderRaw) []protocol.AgentAuthProviderStatus {
	if len(raw) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(raw))
	out := make([]protocol.AgentAuthProviderStatus, 0, len(raw))
	for _, p := range raw {
		pid := strings.TrimSpace(p.ProviderID)
		if pid == "" || len(pid) > 128 {
			continue
		}
		if _, dup := seen[pid]; dup {
			continue
		}
		seen[pid] = struct{}{}
		kind := strings.ToLower(strings.TrimSpace(p.Kind))
		switch kind {
		case "api_key", "oauth", "environment", "config", "other":
		default:
			kind = "other"
		}
		name := safeAuthMethodLabel(p.Name, pid, 80)
		label := safeAuthMethodLabel(sanitizeOneLine(p.Label, 80), "", 80)
		out = append(out, protocol.AgentAuthProviderStatus{
			ProviderID: pid,
			Name:       name,
			Kind:       kind,
			Label:      label,
			Removable:  kind == "api_key" || kind == "oauth",
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ProviderID < out[j].ProviderID })
	if len(out) == 0 {
		return nil
	}
	return out
}

// parsePiAuthStatusNotification decodes `_auth/status_update` notification params from pi-acp.
func parsePiAuthStatusNotification(params json.RawMessage) ([]protocol.AgentAuthProviderStatus, bool) {
	if len(params) == 0 {
		return nil, false
	}
	var env struct {
		AuthStatus *piAuthStatusRaw    `json:"authStatus"`
		Providers  []piAuthProviderRaw `json:"providers"`
	}
	if json.Unmarshal(params, &env) != nil {
		return nil, false
	}
	if env.AuthStatus != nil {
		return normalizePiAuthProviders(env.AuthStatus.Providers), true
	}
	if env.Providers != nil {
		return normalizePiAuthProviders(env.Providers), true
	}
	return nil, false
}

// parsePiAuthStatusFromMeta decodes `_meta.pi.authStatus` returned by pi-acp authenticate/logout RPCs.
func parsePiAuthStatusFromMeta(meta acp.Meta) ([]protocol.AgentAuthProviderStatus, bool) {
	if len(meta) == 0 {
		return nil, false
	}
	rawPi, ok := meta["pi"]
	if !ok || len(rawPi) == 0 {
		return nil, false
	}
	var piObj struct {
		AuthStatus *piAuthStatusRaw `json:"authStatus"`
	}
	if json.Unmarshal(rawPi, &piObj) != nil || piObj.AuthStatus == nil {
		return nil, false
	}
	return normalizePiAuthProviders(piObj.AuthStatus.Providers), true
}

func parsePiLogoutClearedFromMeta(meta acp.Meta) []string {
	if len(meta) == 0 {
		return nil
	}
	rawPi, ok := meta["pi"]
	if !ok || len(rawPi) == 0 {
		return nil
	}
	var piObj struct {
		Logout *struct {
			Cleared []string `json:"cleared"`
		} `json:"logout"`
	}
	if json.Unmarshal(rawPi, &piObj) != nil || piObj.Logout == nil {
		return nil
	}
	out := make([]string, 0, len(piObj.Logout.Cleared))
	for _, id := range piObj.Logout.Cleared {
		if trimmed := strings.TrimSpace(id); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

// LogoutPiACP invokes pi-acp's native ACP JSON-RPC "logout" method without touching ~/.pi/agent/auth.json directly.
// When providerID is non-empty, it clears that single provider; when empty, it passes {"all": true}.
func (m *AgentManager) LogoutPiACP(ctx context.Context, providerID string) ([]string, []protocol.AgentAuthProviderStatus, error) {
	if m == nil {
		return nil, nil, errors.New("agent manager unavailable")
	}
	m.mu.RLock()
	hubCfg := m.hubConfigs[string(protocol.AdapterPi)]
	m.mu.RUnlock()
	if hubCfg.Enabled != nil && !*hubCfg.Enabled {
		return nil, nil, fmt.Errorf("%w: pi", ErrAgentAuthDisabled)
	}
	binPath, args, _, _ := m.resolveBridgeBinary(protocol.AdapterPi, hubCfg)
	if binPath == "" {
		return nil, nil, fmt.Errorf("%w: pi-acp bridge not found", ErrAgentAuthNotFound)
	}
	mainCLI, mainSrc, _ := m.resolveMainCLI(protocol.AdapterPi, hubCfg)

	lctx, cancel := context.WithTimeout(ctx, defaultAuthLogoutWait)
	defer cancel()

	cmd := exec.Command(binPath, effectiveAdapterArgs(protocol.AdapterPi, args)...)
	prepareManagedProcessTree(cmd)
	env := os.Environ()
	agentPairs := sanitizedAgentEnvPairs(hubCfg.Env)
	for _, kv := range agentPairs {
		if idx := strings.IndexByte(kv, '='); idx > 0 {
			env = setEnvVar(env, kv[:idx], kv[idx+1:])
		}
	}
	if bk, bv := m.adapterBindingEnv(protocol.AdapterPi, hubCfg, mainCLI, mainSrc, binPath, agentPairs); bk != "" {
		env = setEnvVar(env, bk, bv)
	}
	cmd.Env = setEnvVar(env, "PATH", m.mergedPATH)
	cmd.Stderr = nil

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, nil, err
	}
	tree, err := startManagedProcessTree(cmd)
	if err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		return nil, nil, err
	}
	defer func() {
		_ = stdin.Close()
		reapCommandBounded(cmd, tree, 1*time.Second)
	}()

	gate := make(chan struct{})
	probeClient := newCommandProbeClient()
	conn := acp.NewClientSideConnection(probeClient, stdin, &gatedReader{gate: gate, r: stdout})
	conn.SetLogger(slog.New(slog.DiscardHandler))
	close(gate)

	if _, err := conn.Initialize(lctx, acp.InitializeRequest{
		ProtocolVersion: acp.ProtocolVersionNumber,
		ClientCapabilities: acp.ClientCapabilities{
			Fs:       acp.FileSystemCapabilities{},
			Terminal: false,
		},
		ClientInfo: &acp.Implementation{
			Name:    "hebi8-orbit-auth-logout",
			Version: m.cfg.RunnerVersion,
		},
	}); err != nil {
		return nil, nil, fmt.Errorf("pi-acp initialize for logout failed: %w", err)
	}

	scope := map[string]any{"all": true}
	if providerID != "" {
		scope = map[string]any{"provider": providerID}
	}
	meta, err := acp.NewMeta(map[string]any{
		"pi": map[string]any{
			"logout": scope,
		},
	})
	if err != nil {
		return nil, nil, err
	}

	resp, err := conn.Logout(lctx, acp.LogoutRequest{Meta: meta})
	if err != nil {
		return nil, nil, fmt.Errorf("pi-acp logout failed: %w", err)
	}
	cleared := parsePiLogoutClearedFromMeta(resp.Meta)
	providers, ok := parsePiAuthStatusFromMeta(resp.Meta)
	if !ok {
		providers = probeClient.authProvidersSnapshot()
	}
	return cleared, providers, nil
}
