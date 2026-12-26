package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	acp "github.com/coder/acp-go-sdk"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/updater"
)

// AgentManagerConfig configures runtime ACP adapter discovery, probing, testing, and bridge installation.
type AgentManagerConfig struct {
	DataDir       string
	OrbitBinDir   string
	SocketPath    string
	RunnerVersion string
	FlagBins      map[protocol.Adapter]string
	FileConfigs   map[protocol.Adapter]protocol.AdapterConfig
	NowFn         func() time.Time
}

type cachedAgentCaps struct {
	state         protocol.AgentState
	hintCode      string
	bridgeVersion string
	commands      []protocol.AgentSlashCommand
	models        []string
	defaultModel  string
	modes         []protocol.AgentModeOption
	defaultMode   string
	modeViaLegacy bool
	efforts       []string
	defaultEffort string
	authChecked   bool
	needsLogin    bool
	detail        string
	probedAt      int64
}

// AgentManager discovers, probes, tests, installs pinned bridges for, and constructs ACP drivers.
type AgentManager struct {
	cfg        AgentManagerConfig
	mergedPATH string

	mu         sync.RWMutex
	configRev  int64
	hubConfigs map[string]protocol.RunnerAgentConfig
	probes     map[protocol.Adapter]protocol.AgentProbe
	capCache   map[string]cachedAgentCaps
	cacheEpoch map[protocol.Adapter]uint64
	installMu  sync.Mutex

	codexMu         sync.Mutex
	codexCLIKey     string
	codexCLIVersion string
}

// NewAgentManager initializes an AgentManager and captures the user's login-shell PATH once.
func NewAgentManager(cfg AgentManagerConfig) *AgentManager {
	cfg.DataDir = protocol.ExpandPath(cfg.DataDir)
	if cfg.DataDir == "" {
		cfg.DataDir = protocol.ExpandPath("~/.local/share/hebi8-orbit")
	}
	if cfg.RunnerVersion == "" {
		cfg.RunnerVersion = "0.2.0"
	}
	if cfg.FlagBins == nil {
		cfg.FlagBins = map[protocol.Adapter]string{}
	}
	if cfg.FileConfigs == nil {
		cfg.FileConfigs = map[protocol.Adapter]protocol.AdapterConfig{}
	}
	return &AgentManager{
		cfg:        cfg,
		mergedPATH: resolveLoginShellPATH(cfg.DataDir, cfg.OrbitBinDir),
		hubConfigs: map[string]protocol.RunnerAgentConfig{},
		probes:     map[protocol.Adapter]protocol.AgentProbe{},
		capCache:   map[string]cachedAgentCaps{},
		cacheEpoch: map[protocol.Adapter]uint64{},
	}
}

// MergedPATH returns the resolved search PATH including login-shell and managed adapter bins.
func (m *AgentManager) MergedPATH() string { return m.mergedPATH }

// ResolveMainCLIBin resolves the main CLI executable for adp (respecting agy flag/file/settings overrides
// and searching the login-shell merged PATH for claude/codex).
func (m *AgentManager) ResolveMainCLIBin(adp protocol.Adapter) string {
	if m == nil {
		return ""
	}
	if adp == protocol.AdapterAgy {
		m.mu.RLock()
		hubCfg := m.hubConfigs[string(adp)]
		m.mu.RUnlock()
		if binPath, _, _, _ := m.resolveBridgeBinary(adp, hubCfg); binPath != "" {
			return binPath
		}
	}
	return m.findInPATH(defaultMainCLIBin(adp))
}

// ConfigRev returns the last applied Hub configuration revision.
func (m *AgentManager) ConfigRev() int64 {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.configRev
}

// IsAdapterEnabled reports whether adp is currently enabled in Hub dynamic settings (defaults to true).
func (m *AgentManager) IsAdapterEnabled(adp protocol.Adapter) bool {
	if m == nil {
		return true
	}
	m.mu.RLock()
	hubCfg := m.hubConfigs[string(adp)]
	m.mu.RUnlock()
	if hubCfg.Enabled != nil {
		return *hubCfg.Enabled
	}
	return true
}

// ApplyHubConfig stores Hub-pushed sparse agent overrides monotonically (ignoring stale revisions)
// and returns (applied, effectiveRev).
func (m *AgentManager) ApplyHubConfig(cfg protocol.RunnerConfigPayload) (bool, int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if cfg.ConfigRev > 0 && cfg.ConfigRev < m.configRev {
		return false, m.configRev
	}
	if cfg.ConfigRev > m.configRev {
		m.configRev = cfg.ConfigRev
	}
	next := make(map[string]protocol.RunnerAgentConfig, len(cfg.Agents))
	for k, v := range cfg.Agents {
		next[k] = v
	}
	for _, adp := range protocol.Phase1ImplementedSessionAdapters {
		oldCfg := m.hubConfigs[string(adp)]
		newCfg := next[string(adp)]
		if !reflect.DeepEqual(oldCfg, newCfg) {
			m.clearAdapterCapCacheLocked(adp)
		}
	}
	m.hubConfigs = next
	return true, m.configRev
}

// EffectiveMaxWorkers returns the configured maxLiveWorkers cap for adp (0 means unconfigured).
func (m *AgentManager) EffectiveMaxWorkers(adp protocol.Adapter) int {
	m.mu.RLock()
	hubCfg := m.hubConfigs[string(adp)]
	m.mu.RUnlock()
	return m.effectiveMaxWorkers(adp, hubCfg)
}

// SnapshotProbes returns the latest probes ordered canonically (agy, claude, codex).
func (m *AgentManager) SnapshotProbes() []protocol.AgentProbe {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]protocol.AgentProbe, 0, len(protocol.Phase1ImplementedSessionAdapters))
	for _, adp := range protocol.Phase1ImplementedSessionAdapters {
		if p, ok := m.probes[adp]; ok {
			out = append(out, p)
		}
	}
	return out
}

// ProbeAll probes all supported session adapters concurrently and stores results.
func (m *AgentManager) ProbeAll(ctx context.Context) []protocol.AgentProbe {
	probes, _, _ := m.ProbeAllWithRev(ctx)
	return probes
}

// ProbeAllWithRev probes all adapters bound to the current configRev and per-adapter cache epochs;
// if configRev or any adapter's cache epoch advances before all probes finish, stale batch results
// are discarded and fresh=false is returned.
func (m *AgentManager) ProbeAllWithRev(ctx context.Context) (probes []protocol.AgentProbe, probedRev int64, fresh bool) {
	adapters := protocol.Phase1ImplementedSessionAdapters
	startEpochs := make([]uint64, len(adapters))
	m.mu.RLock()
	probedRev = m.configRev
	for i, adp := range adapters {
		startEpochs[i] = m.cacheEpoch[adp]
	}
	m.mu.RUnlock()

	results := make([]protocol.AgentProbe, len(adapters))
	committed := make([]bool, len(adapters))
	var wg sync.WaitGroup
	for i, adp := range adapters {
		wg.Add(1)
		go func(idx int, a protocol.Adapter, ep uint64) {
			defer wg.Done()
			p, _, _, ok := m.probeOneForRevWithEpoch(ctx, a, probedRev, ep)
			results[idx] = p
			committed[idx] = ok
		}(i, adp, startEpochs[i])
	}
	wg.Wait()
	if ctx.Err() != nil {
		return nil, probedRev, false
	}
	m.mu.RLock()
	valid := m.configRev == probedRev
	if valid {
		for i, adp := range adapters {
			if !committed[i] || m.cacheEpoch[adp] != startEpochs[i] {
				valid = false
				break
			}
		}
	}
	m.mu.RUnlock()
	if !valid {
		return nil, probedRev, false
	}
	return results, probedRev, true
}

// ProbeOne runs an explicit live single-adapter probe (clearing any cached probe result for adp first).
func (m *AgentManager) ProbeOne(ctx context.Context, adp protocol.Adapter) protocol.AgentProbe {
	p, _, _ := m.ReprobeOneFresh(ctx, adp)
	return p
}

// ReprobeOneFresh atomically invalidates adp's cache, runs a live probe bound to that exact (configRev, cacheEpoch),
// and reports committed=true only if neither configRev nor adp's cacheEpoch was superseded mid-probe.
func (m *AgentManager) ReprobeOneFresh(ctx context.Context, adp protocol.Adapter) (protocol.AgentProbe, int64, bool) {
	m.mu.Lock()
	m.clearAdapterCapCacheLocked(adp)
	rev := m.configRev
	ep := m.cacheEpoch[adp]
	m.mu.Unlock()
	p, _, _, committed := m.probeOneForRevWithEpoch(ctx, adp, rev, ep)
	return p, rev, committed
}

func (m *AgentManager) probeOneForRev(ctx context.Context, adp protocol.Adapter, expectedRev int64) protocol.AgentProbe {
	m.mu.RLock()
	ep := m.cacheEpoch[adp]
	m.mu.RUnlock()
	probe, _, _, _ := m.probeOneForRevWithEpoch(ctx, adp, expectedRev, ep)
	return probe
}

func (m *AgentManager) now() time.Time {
	if m != nil && m.cfg.NowFn != nil {
		return m.cfg.NowFn()
	}
	return time.Now()
}

func cloneCachedAgentCaps(in cachedAgentCaps) cachedAgentCaps {
	out := in
	out.commands = append([]protocol.AgentSlashCommand(nil), in.commands...)
	out.models = append([]string(nil), in.models...)
	out.modes = append([]protocol.AgentModeOption(nil), in.modes...)
	out.efforts = append([]string(nil), in.efforts...)
	return out
}

func applyCachedCapsToProbe(adp protocol.Adapter, probe *protocol.AgentProbe, caps cachedAgentCaps) {
	probe.BridgeVersion = caps.bridgeVersion
	probe.Models = append([]string(nil), caps.models...)
	probe.Commands = append([]protocol.AgentSlashCommand(nil), caps.commands...)
	state := caps.state
	if state == "" {
		if caps.needsLogin {
			state = protocol.AgentStateNeedsLogin
		} else {
			state = protocol.AgentStateReady
		}
	}
	if state == protocol.AgentStateReady && !caps.needsLogin {
		probe.Modes = modesForAdapter(adp, caps.modes)
	}
	probe.DefaultMode = caps.defaultMode
	probe.ModeViaLegacy = caps.modeViaLegacy
	probe.Efforts = append([]string(nil), caps.efforts...)
	probe.DefaultEffort = caps.defaultEffort
	probe.AuthChecked = caps.authChecked
	if probe.DefaultModel == "" && caps.defaultModel != "" {
		probe.DefaultModel = caps.defaultModel
	}
	probe.State = state
	probe.HintCode = caps.hintCode
	probe.Detail = caps.detail
	if caps.probedAt > 0 {
		probe.ProbedAt = caps.probedAt
	}
}

func (m *AgentManager) clearAdapterCapCacheLocked(adp protocol.Adapter) {
	if m.cacheEpoch == nil {
		m.cacheEpoch = map[protocol.Adapter]uint64{}
	}
	m.cacheEpoch[adp]++
	prefix := string(adp) + "\x00"
	for k := range m.capCache {
		if strings.HasPrefix(k, prefix) {
			delete(m.capCache, k)
		}
	}
}

func (m *AgentManager) storeCachedCapsLocked(adp protocol.Adapter, capKey string, expectedEpoch uint64, caps cachedAgentCaps) {
	if m.cacheEpoch[adp] != expectedEpoch {
		return
	}
	if m.capCache == nil {
		m.capCache = map[string]cachedAgentCaps{}
	}
	prefix := string(adp) + "\x00"
	for k := range m.capCache {
		if k != capKey && strings.HasPrefix(k, prefix) {
			delete(m.capCache, k)
		}
	}
	m.capCache[capKey] = cloneCachedAgentCaps(caps)
}

func (m *AgentManager) probeOneForRevWithKey(ctx context.Context, adp protocol.Adapter, expectedRev int64) (protocol.AgentProbe, string, bool) {
	m.mu.RLock()
	startEpoch := m.cacheEpoch[adp]
	m.mu.RUnlock()
	p, k, ok, _ := m.probeOneForRevWithEpoch(ctx, adp, expectedRev, startEpoch)
	return p, k, ok
}

func (m *AgentManager) probeOneForRevWithEpoch(ctx context.Context, adp protocol.Adapter, expectedRev int64, startEpoch uint64) (protocol.AgentProbe, string, bool, bool) {
	now := m.now().UnixMilli()
	m.mu.RLock()
	hubCfg := m.hubConfigs[string(adp)]
	prev := m.probes[adp]
	m.mu.RUnlock()

	enabled := true
	if hubCfg.Enabled != nil {
		enabled = *hubCfg.Enabled
	}

	probe := protocol.AgentProbe{
		Adapter:        adp,
		Enabled:        enabled,
		DefaultModel:   hubCfg.DefaultModel,
		MaxLiveWorkers: m.effectiveMaxWorkers(adp, hubCfg),
		LastTest:       prev.LastTest,
		ProbedAt:       now,
	}

	// Detect main CLI regardless of enabled state for helpful hints
	probe.MainCLI = m.findInPATH(defaultMainCLIBin(adp))

	if !enabled {
		probe.State = protocol.AgentStateDisabled
		probe.Source = "settings"
		probe, committed := m.storeProbeIfRevAndEpoch(adp, probe, expectedRev, startEpoch)
		return probe, "", false, committed
	}

	binPath, args, source, explicitMissing := m.resolveBridgeBinary(adp, hubCfg)
	probe.Source = source
	if binPath == "" {
		if explicitMissing != "" {
			probe.State = protocol.AgentStateError
			probe.HintCode = "bin_not_found"
			probe.Detail = sanitizeOneLine("executable not found: "+explicitMissing, 200)
		} else if adp == protocol.AdapterClaude || adp == protocol.AdapterCodex {
			probe.State = protocol.AgentStateMissingBridge
			if m.findInPATH("npm") == "" {
				probe.HintCode = "missing_npm"
			} else {
				probe.HintCode = "missing_bridge"
			}
		} else {
			probe.State = protocol.AgentStateNotInstalled
			probe.HintCode = "not_installed"
		}
		probe, committed := m.storeProbeIfRevAndEpoch(adp, probe, expectedRev, startEpoch)
		return probe, "", false, committed
	}

	probe.BridgeBin = binPath
	capKey, hasCapKey := m.probeCacheKey(adp, probe.MainCLI, binPath, args)
	if hasCapKey {
		m.mu.RLock()
		cached, hasCached := m.capCache[capKey]
		sameEpoch := m.cacheEpoch[adp] == startEpoch
		m.mu.RUnlock()
		if hasCached && sameEpoch {
			applyCachedCapsToProbe(adp, &probe, cached)
			probe, committed := m.storeProbeIfRevAndEpoch(adp, probe, expectedRev, startEpoch)
			return probe, capKey, hasCapKey, committed
		}
	}

	ver, freshCaps, initErr := m.probeACPCapabilities(ctx, adp, binPath, args)
	if initErr != nil {
		probe.State = protocol.AgentStateError
		probe.HintCode = "init_error"
		if errors.Is(initErr, errACPSessionNewFailed) {
			probe.Detail = "ACP session/new 探测失败，请检查登录状态或本机配置"
		} else {
			probe.Detail = "ACP 初始化探测失败，请检查桥接程序与本机环境"
		}
		// Do not cache transient init_error across periodic sweeps so temporary startup timeouts self-heal.
	} else {
		bridgeVer := ver
		if bridgeVer == "" {
			bridgeVer = m.readManagedPackageVersion(adp)
		}
		var effCaps cachedAgentCaps
		if freshCaps != nil {
			effCaps = *freshCaps
		}
		effCaps.bridgeVersion = bridgeVer
		effCaps.probedAt = now
		if effCaps.needsLogin {
			effCaps.state = protocol.AgentStateNeedsLogin
			effCaps.hintCode = "needs_login"
		} else {
			effCaps.state = protocol.AgentStateReady
			effCaps.hintCode = ""
		}
		if hasCapKey && ctx.Err() == nil {
			m.mu.Lock()
			m.storeCachedCapsLocked(adp, capKey, startEpoch, effCaps)
			m.mu.Unlock()
		}
		applyCachedCapsToProbe(adp, &probe, effCaps)
	}

	probe, committed := m.storeProbeIfRevAndEpoch(adp, probe, expectedRev, startEpoch)
	return probe, capKey, hasCapKey, committed
}

// TestAgent runs an active ACP initialize + session/new connectivity & auth check in a temp directory,
// bound to the configRev observed at start so concurrent disable/config changes are never overwritten.
func (m *AgentManager) TestAgent(ctx context.Context, adp protocol.Adapter) (protocol.AgentProbe, int64, error) {
	m.mu.Lock()
	m.clearAdapterCapCacheLocked(adp)
	startRev := m.configRev
	hubCfg := m.hubConfigs[string(adp)]
	startEpoch := m.cacheEpoch[adp]
	m.mu.Unlock()

	probe, probedCapKey, hasProbedCapKey, _ := m.probeOneForRevWithEpoch(ctx, adp, startRev, startEpoch)
	if probe.State != protocol.AgentStateReady && probe.State != protocol.AgentStateNeedsLogin {
		return probe, startRev, fmt.Errorf("agent %s is not ready (%s)", adp, probe.State)
	}

	tmpDir, err := os.MkdirTemp("", "orbit-agent-test-*")
	if err != nil {
		return probe, startRev, err
	}
	defer os.RemoveAll(tmpDir)

	start := time.Now()
	testCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()

	// Re-resolve and fingerprint the binary right before launching the active test driver so we detect
	// any in-place replacement that occurred after probeOneForRevWithKey.
	binPath, args, _, _ := m.resolveBridgeBinary(adp, hubCfg)
	if binPath == "" {
		binPath = probe.BridgeBin
	}
	mainCLI := m.findInPATH(defaultMainCLIBin(adp))
	capKey, hasCapKey := m.probeCacheKey(adp, mainCLI, binPath, args)
	sameBinaryAsProbe := hasCapKey && hasProbedCapKey && capKey == probedCapKey

	cmdCollector := &commandProbeClient{updates: make(chan struct{}, 1)}
	drv := m.buildDriver(adp, binPath, args, nil)
	drv.observeProbeLine = cmdCollector.observeModels
	err = drv.Start(testCtx, cmdCollector.SessionUpdate,
		func(context.Context, acp.RequestPermissionRequest) (acp.RequestPermissionResponse, error) {
			return acp.RequestPermissionResponse{Outcome: acp.NewRequestPermissionOutcomeCancelled()}, nil
		})
	var caps cachedAgentCaps
	var drvVersion string
	if err == nil {
		drv.mu.Lock()
		drvVersion = drv.agentVersion
		drv.mu.Unlock()
		var sessResp acp.NewSessionResponse
		sessResp, err = drv.NewSession(testCtx, tmpDir, "")
		if err == nil {
			caps = cmdCollector.capabilities(sessResp)
			if sameBinaryAsProbe {
				// The active test's short session is only for auth/config when the binary did not change;
				// retain commands from the preceding capability probe.
				caps.commands = append([]protocol.AgentSlashCommand(nil), probe.Commands...)
			} else {
				// Binary changed between probe and active test: collect commands directly from the new binary
				// so v1 probe.Commands never pollute v2's capability cache.
				caps.commands = ensureAdapterSlashCommands(adp, cmdCollector.awaitSnapshot(testCtx))
			}
			caps.authChecked = true
			_ = drv.CloseSession(testCtx, sessResp.SessionId)
		}
		_ = drv.Close(context.Background())
	}
	latencyMs := time.Since(start).Milliseconds()

	now := m.now().UnixMilli()
	if err != nil {
		detail := sanitizeOneLine(err.Error(), 200)
		isAuth := looksLikeAuthError(err.Error())
		if isAuth {
			detail = "尚未登录，请先在该机器终端完成登录认证"
		}
		if !sameBinaryAsProbe {
			probe.BridgeBin = binPath
			probe.MainCLI = mainCLI
			probe.BridgeVersion = drvVersion
			if probe.BridgeVersion == "" {
				probe.BridgeVersion = m.readManagedPackageVersion(adp)
			}
		}
		probe.LastTest = &protocol.AgentTestResult{
			OK:        false,
			At:        now,
			LatencyMs: latencyMs,
			Error:     detail,
		}
		probe.AuthChecked = true
		if isAuth {
			probe.State = protocol.AgentStateNeedsLogin
			probe.HintCode = "needs_login"
			probe.Detail = detail
			if hasCapKey {
				m.mu.Lock()
				m.storeCachedCapsLocked(adp, capKey, startEpoch, cachedAgentCaps{
					state:         protocol.AgentStateNeedsLogin,
					hintCode:      "needs_login",
					bridgeVersion: probe.BridgeVersion,
					authChecked:   true,
					needsLogin:    true,
					detail:        detail,
					probedAt:      now,
				})
				m.mu.Unlock()
			}
		} else {
			probe.State = protocol.AgentStateError
			probe.HintCode = "test_error"
			probe.Detail = detail
		}
		probe.ProbedAt = now
		probe, _ = m.storeProbeIfRevAndEpoch(adp, probe, startRev, startEpoch)
		return probe, startRev, errors.New(detail)
	}

	probe.State = protocol.AgentStateReady
	probe.HintCode = ""
	probe.Detail = ""
	if !sameBinaryAsProbe {
		probe.BridgeBin = binPath
		probe.MainCLI = mainCLI
		probe.BridgeVersion = drvVersion
		if probe.BridgeVersion == "" {
			probe.BridgeVersion = m.readManagedPackageVersion(adp)
		}
	}
	probe.Models = append([]string(nil), caps.models...)
	probe.Commands = append([]protocol.AgentSlashCommand(nil), caps.commands...)
	probe.Modes = modesForAdapter(adp, caps.modes)
	probe.DefaultMode = caps.defaultMode
	probe.ModeViaLegacy = caps.modeViaLegacy
	probe.Efforts = append([]string(nil), caps.efforts...)
	probe.DefaultEffort = caps.defaultEffort
	probe.AuthChecked = true
	if hubCfg.DefaultModel != "" {
		probe.DefaultModel = hubCfg.DefaultModel
	} else if caps.defaultModel != "" {
		probe.DefaultModel = caps.defaultModel
	}
	probe.LastTest = &protocol.AgentTestResult{
		OK:        true,
		At:        now,
		LatencyMs: latencyMs,
	}
	probe.ProbedAt = now
	caps.state = protocol.AgentStateReady
	caps.hintCode = ""
	caps.detail = ""
	caps.bridgeVersion = probe.BridgeVersion
	caps.probedAt = now
	afterCapKey, hasAfterCapKey := m.probeCacheKey(adp, m.findInPATH(defaultMainCLIBin(adp)), binPath, args)
	if hasCapKey && hasAfterCapKey && afterCapKey == capKey {
		m.mu.Lock()
		m.storeCachedCapsLocked(adp, capKey, startEpoch, caps)
		m.mu.Unlock()
	}
	probe, _ = m.storeProbeIfRevAndEpoch(adp, probe, startRev, startEpoch)
	return probe, startRev, nil
}

// InstallBridge installs the exact pinned ACP bridge package into <dataDir>/acp-adapters via npm (no shell).
func (m *AgentManager) InstallBridge(ctx context.Context, adp protocol.Adapter) (protocol.AgentProbe, int64, error) {
	pkg, ok := protocol.PinnedBridgePackages[adp]
	if !ok {
		return protocol.AgentProbe{}, m.ConfigRev(), fmt.Errorf("no managed bridge package for %s", adp)
	}

	m.installMu.Lock()
	defer m.installMu.Unlock()

	npmBin := m.findInPATH("npm")
	if npmBin == "" {
		rev := m.ConfigRev()
		probe := m.probeOneForRev(ctx, adp, rev)
		probe.HintCode = "missing_npm"
		probe.Detail = "未找到 npm，请先安装 Node.js"
		m.storeProbeIfRev(adp, probe, rev)
		return probe, rev, errors.New("npm not found in PATH")
	}

	adaptersDir := filepath.Join(m.cfg.DataDir, "acp-adapters")
	if err := os.MkdirAll(adaptersDir, 0o755); err != nil {
		return protocol.AgentProbe{}, m.ConfigRev(), err
	}

	// Mark installing state while npm runs
	m.mu.Lock()
	cur := m.probes[adp]
	cur.Adapter = adp
	cur.State = protocol.AgentStateInstalling
	m.probes[adp] = cur
	m.mu.Unlock()

	instCtx, cancel := context.WithTimeout(ctx, 175*time.Second)
	defer cancel()

	cmd := exec.CommandContext(instCtx, npmBin, "install", "--prefix", adaptersDir, "--no-global", "--no-audit", "--no-fund", pkg)
	cmd.Dir = adaptersDir
	cmd.Env = setEnvVar(os.Environ(), "PATH", m.mergedPATH)
	var outBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &outBuf

	if err := cmd.Run(); err != nil {
		m.mu.Lock()
		m.clearAdapterCapCacheLocked(adp)
		rev := m.configRev
		ep := m.cacheEpoch[adp]
		m.mu.Unlock()
		probe, _, _, _ := m.probeOneForRevWithEpoch(ctx, adp, rev, ep)
		probe.State = protocol.AgentStateError
		probe.HintCode = "install_error"
		probe.Detail = sanitizeOneLine(fmt.Sprintf("npm install failed: %v (%s)", err, lastNonEmptyLine(outBuf.String())), 200)
		probe, _ = m.storeProbeIfRevAndEpoch(adp, probe, rev, ep)
		return probe, rev, errors.New(probe.Detail)
	}

	// Re-probe bound to current configRev (respecting any disable received during install)
	probe, rev, _ := m.ReprobeOneFresh(ctx, adp)
	if probe.State != protocol.AgentStateReady && probe.State != protocol.AgentStateNeedsLogin && probe.State != protocol.AgentStateDisabled {
		return probe, rev, fmt.Errorf("installed %s, but probe reported state=%s (%s)", pkg, probe.State, probe.Detail)
	}
	return probe, rev, nil
}

func driverLaunchSignature(binPath string, args []string) (string, bool) {
	fp, ok := executableFingerprint(binPath)
	if !ok {
		return "", false
	}
	return binPath + "\x00" + fp + "\x00" + strings.Join(args, "\x00"), true
}

func capabilityCacheKey(adp protocol.Adapter, binPath string, args []string) (string, bool) {
	sig, ok := driverLaunchSignature(binPath, args)
	if !ok {
		return "", false
	}
	return string(adp) + "\x00" + sig, true
}

func (m *AgentManager) probeCacheKey(adp protocol.Adapter, mainCLI, binPath string, args []string) (string, bool) {
	capKey, ok := capabilityCacheKey(adp, binPath, args)
	if !ok {
		return "", false
	}
	mainSig := ""
	if mainCLI != "" {
		if mainCLI == binPath {
			mainSig = "same"
		} else if fp, ok := executableFingerprint(mainCLI); ok {
			mainSig = mainCLI + "\x00" + fp
		} else {
			mainSig = mainCLI
		}
	}
	if adp == protocol.AdapterCodex {
		capKey += "\x00bundled=" + m.bundledCodexVersion(binPath)
	}
	return capKey + "\x00main=" + mainSig, true
}

func (m *AgentManager) launchSignature(adp protocol.Adapter, binPath string, args []string) (string, bool) {
	// A running Codex bridge keeps its original CLI even after a local upgrade.
	if adp == protocol.AdapterCodex {
		return m.probeCacheKey(adp, m.findInPATH("codex"), binPath, args)
	}
	return driverLaunchSignature(binPath, args)
}

// DriverSignatureFor computes the current on-disk launch signature (bin path, file identity
// fingerprint, and launch args) for adp without spawning any subprocesses.
func (m *AgentManager) DriverSignatureFor(adp protocol.Adapter) (string, bool) {
	if m == nil {
		return "", false
	}
	if adp == "" {
		adp = protocol.AdapterAgy
	}
	m.mu.RLock()
	hubCfg := m.hubConfigs[string(adp)]
	m.mu.RUnlock()
	if hubCfg.Enabled != nil && !*hubCfg.Enabled {
		return "", false
	}
	binPath, args, _, _ := m.resolveBridgeBinary(adp, hubCfg)
	if binPath == "" {
		return "", false
	}
	return m.launchSignature(adp, binPath, args)
}

// BuildDriverFor constructs an AgyAcpDriver for adp using the currently resolved executable and settings,
// returning the driver along with a full launch signature (bin + executable fingerprint + args) for change detection.
func (m *AgentManager) BuildDriverFor(adp protocol.Adapter) (*AgyAcpDriver, string, bool) {
	return m.BuildDriverWithEnvFor(adp, nil)
}

// BuildDriverWithEnvFor constructs an AgyAcpDriver with optional per-project environment overrides.
func (m *AgentManager) BuildDriverWithEnvFor(adp protocol.Adapter, projectEnv map[string]string) (*AgyAcpDriver, string, bool) {
	if m == nil {
		return nil, "", false
	}
	if adp == "" {
		adp = protocol.AdapterAgy
	}
	m.mu.RLock()
	hubCfg := m.hubConfigs[string(adp)]
	m.mu.RUnlock()
	if hubCfg.Enabled != nil && !*hubCfg.Enabled {
		return nil, "", false
	}
	binPath, args, _, _ := m.resolveBridgeBinary(adp, hubCfg)
	if binPath == "" {
		return nil, "", false
	}
	sig, ok := m.launchSignature(adp, binPath, args)
	if !ok {
		return nil, "", false
	}
	drv := m.buildDriver(adp, binPath, args, projectEnv)
	drv.launchSig = sig
	return drv, sig, true
}

func (m *AgentManager) resolveOrbitBinPath() string {
	binName := "h8o"
	if runtime.GOOS == "windows" {
		binName += ".exe"
	}
	if dir := strings.TrimSpace(m.cfg.OrbitBinDir); dir != "" {
		cand := filepath.Join(dir, binName)
		if isExecutableFile(cand) {
			if abs, err := filepath.Abs(cand); err == nil {
				return abs
			}
			return cand
		}
	}
	if exe, err := os.Executable(); err == nil && exe != "" {
		cand := filepath.Join(filepath.Dir(exe), binName)
		if isExecutableFile(cand) {
			return cand
		}
	}
	if p := m.findInPATH(binName); p != "" {
		return p
	}
	return ""
}

func (m *AgentManager) buildDriver(adp protocol.Adapter, binPath string, args []string, projectEnv map[string]string) *AgyAcpDriver {
	extraEnv := []string{"PATH=" + m.mergedPATH}
	for k, v := range projectEnv {
		if key := strings.TrimSpace(k); key != "" {
			extraEnv = append(extraEnv, key+"="+v)
		}
	}
	if path := m.codexPath(adp, binPath, extraEnv); path != "" {
		extraEnv = append(extraEnv, "CODEX_PATH="+path)
	}
	agyBridgeDir := ""
	if adp == protocol.AdapterAgy && m.cfg.DataDir != "" && m.cfg.SocketPath != "" && m.cfg.SocketPath != "none" {
		if dir, err := EnsureAgyBridgeDir(m.cfg.DataDir, m.resolveOrbitBinPath()); err == nil {
			agyBridgeDir = dir
		}
	}
	drv := NewAdapterDriver(adp, AgyDriverConfig{
		Adapter:       adp,
		Bin:           binPath,
		Args:          args,
		AgyBridgeDir:  agyBridgeDir,
		RunnerSock:    m.cfg.SocketPath,
		OrbitBinDir:   m.cfg.OrbitBinDir,
		RunnerVersion: m.cfg.RunnerVersion,
		ExtraEnv:      extraEnv,
	})
	drv.managedByAgentMgr = true
	return drv
}

func (m *AgentManager) effectiveMaxWorkers(adp protocol.Adapter, hubCfg protocol.RunnerAgentConfig) int {
	if fc, ok := m.cfg.FileConfigs[adp]; ok && fc.MaxLiveWorkers > 0 {
		return fc.MaxLiveWorkers
	}
	if hubCfg.MaxLiveWorkers > 0 {
		return hubCfg.MaxLiveWorkers
	}
	if adp == protocol.AdapterAgy {
		return 6
	}
	return 4
}

func (m *AgentManager) resolveBridgeBinary(adp protocol.Adapter, hubCfg protocol.RunnerAgentConfig) (resolved string, args []string, source string, explicitMissing string) {
	fileCfg, hasFile := m.cfg.FileConfigs[adp]
	if hasFile && len(fileCfg.DefaultArgs) > 0 {
		args = append([]string(nil), fileCfg.DefaultArgs...)
	} else if len(hubCfg.Args) > 0 {
		args = append([]string(nil), hubCfg.Args...)
	}

	// 1. CLI flag override
	if fb := strings.TrimSpace(m.cfg.FlagBins[adp]); fb != "" {
		if p := m.resolveExecutable(fb); p != "" {
			return p, args, "flag", ""
		}
		return "", args, "flag", fb
	}

	// 2. Local machines.yaml explicit bin
	if hasFile && strings.TrimSpace(fileCfg.Bin) != "" {
		if p := m.resolveExecutable(fileCfg.Bin); p != "" {
			return p, args, "file", ""
		}
		return "", args, "file", fileCfg.Bin
	}

	// 3. Hub dynamic settings override
	if sb := strings.TrimSpace(hubCfg.Bin); sb != "" {
		if p := m.resolveExecutable(sb); p != "" {
			return p, args, "settings", ""
		}
		return "", args, "settings", sb
	}

	// 4. Managed bridge dir (<dataDir>/acp-adapters/node_modules/.bin/<bridge>)
	defBin := defaultBridgeBin(adp)
	managedCand := filepath.Join(m.cfg.DataDir, "acp-adapters", "node_modules", ".bin", defBin)
	if isExecutableFile(managedCand) {
		return managedCand, args, "managed", ""
	}

	// 5. Merged login-shell PATH
	if p := m.findInPATH(defBin); p != "" {
		return p, args, "path", ""
	}

	return "", args, "none", ""
}

func (m *AgentManager) resolveExecutable(raw string) string {
	raw = protocol.ExpandPath(strings.TrimSpace(raw))
	if raw == "" {
		return ""
	}
	if strings.ContainsRune(raw, os.PathSeparator) {
		if isExecutableFile(raw) {
			return raw
		}
		return ""
	}
	return m.findInPATH(raw)
}

func (m *AgentManager) findInPATH(name string) string {
	return findExecutableInPATH(name, m.mergedPATH)
}

func findExecutableInPATH(name, pathEnv string) string {
	if name == "" || pathEnv == "" {
		return ""
	}
	exts := []string{""}
	if runtime.GOOS == "windows" && filepath.Ext(name) == "" {
		pathExt := os.Getenv("PATHEXT")
		if pathExt == "" {
			pathExt = ".COM;.EXE;.BAT;.CMD"
		}
		for _, ext := range strings.Split(pathExt, ";") {
			ext = strings.TrimSpace(ext)
			if ext != "" {
				exts = append(exts, ext)
			}
		}
	}
	for _, dir := range filepath.SplitList(pathEnv) {
		dir = strings.TrimSpace(dir)
		if dir == "" {
			continue
		}
		for _, ext := range exts {
			cand := filepath.Join(dir, name+ext)
			if isExecutableFile(cand) {
				return cand
			}
		}
	}
	return ""
}

func (m *AgentManager) bundledCodexVersion(binPath string) string {
	dir := filepath.Join(m.cfg.DataDir, "acp-adapters")
	if !strings.HasPrefix(filepath.Clean(binPath), dir+string(os.PathSeparator)) {
		return ""
	}
	return readPackageVersion(filepath.Join(dir, "node_modules", "@openai", "codex", "package.json"))
}

func (m *AgentManager) localCodexVersion(cli string) string {
	m.codexMu.Lock()
	defer m.codexMu.Unlock()
	fp, ok := executableFingerprint(cli)
	if !ok {
		return ""
	}
	key := cli + "\x00" + fp
	if m.codexCLIKey != key {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, cli, "--version")
		cmd.Env = setEnvVar(os.Environ(), "PATH", m.mergedPATH)
		cmd.WaitDelay = 200 * time.Millisecond
		m.codexCLIKey, m.codexCLIVersion = key, ""
		if out, err := cmd.Output(); err == nil {
			m.codexCLIVersion = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(string(out)), "codex-cli "))
		}
	}
	return m.codexCLIVersion
}

// An empty result leaves the explicit environment or the bridge's own CLI intact.
func (m *AgentManager) codexPath(adp protocol.Adapter, binPath string, extraEnv []string) string {
	if adp != protocol.AdapterCodex {
		return ""
	}
	if _, set := os.LookupEnv("CODEX_PATH"); set || slices.ContainsFunc(extraEnv, func(kv string) bool {
		return strings.HasPrefix(kv, "CODEX_PATH=")
	}) {
		return ""
	}
	cli := m.findInPATH("codex")
	if cli == "" {
		return ""
	}
	local := m.localCodexVersion(cli)
	if bundled := m.bundledCodexVersion(binPath); bundled != "" {
		if cmp, ok := updater.CompareVersion(local, bundled); !ok || cmp < 0 {
			return ""
		}
	}
	return cli
}

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

var (
	errACPInitFailed       = errors.New("acp initialize failed")
	errACPSessionNewFailed = errors.New("acp session/new failed")
)

func (m *AgentManager) probeACPCapabilities(ctx context.Context, adp protocol.Adapter, binPath string, args []string) (string, *cachedAgentCaps, error) {
	pctx, cancel := context.WithTimeout(ctx, 22*time.Second)
	defer cancel()

	drvArgs := args
	if adp == protocol.AdapterAgy && len(drvArgs) == 0 {
		drvArgs = []string{"acp", "--stdio", "--process-per-session"}
	}
	cmd := exec.Command(binPath, drvArgs...)
	prepareManagedProcessTree(cmd)
	cmd.Env = setEnvVar(os.Environ(), "PATH", m.mergedPATH)
	if path := m.codexPath(adp, binPath, nil); path != "" {
		cmd.Env = append(cmd.Env, "CODEX_PATH="+path)
	}
	// Discard subprocess stderr during capability probes so raw provider output can never leak into persisted probes or logs.
	cmd.Stderr = nil

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return "", nil, errACPInitFailed
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return "", nil, errACPInitFailed
	}
	tree, err := startManagedProcessTree(cmd)
	if err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		return "", nil, errACPInitFailed
	}
	defer func() {
		_ = stdin.Close()
		done := make(chan struct{})
		go func() {
			_ = cmd.Wait()
			close(done)
		}()
		select {
		case <-done:
			tree.Terminate()
		case <-time.After(1 * time.Second):
			tree.Terminate()
			<-done
		}
		tree.Release()
	}()

	// Mute acp-go-sdk logger BEFORE a single stdout byte can be read (gatedReader).
	gate := make(chan struct{})
	probeClient := &commandProbeClient{updates: make(chan struct{}, 1)}
	observed := &observedReadCloser{underlying: stdout, observe: probeClient.observeModels}
	conn := acp.NewClientSideConnection(probeClient, stdin, &gatedReader{gate: gate, r: observed})
	conn.SetLogger(slog.New(slog.DiscardHandler))
	close(gate)

	initResp, err := conn.Initialize(pctx, acp.InitializeRequest{
		ProtocolVersion: acp.ProtocolVersionNumber,
		ClientCapabilities: acp.ClientCapabilities{
			Fs:       acp.FileSystemCapabilities{},
			Terminal: false,
		},
		ClientInfo: &acp.Implementation{
			Name:    "hebi8-orbit-probe",
			Version: m.cfg.RunnerVersion,
		},
	})
	if err != nil {
		return "", nil, errACPInitFailed
	}
	ver := ""
	if initResp.AgentInfo != nil && strings.TrimSpace(initResp.AgentInfo.Version) != "" {
		ver = strings.TrimSpace(initResp.AgentInfo.Version)
	}

	tmpDir, err := os.MkdirTemp("", "orbit-acp-probe-*")
	if err != nil {
		return ver, nil, errACPSessionNewFailed
	}
	defer os.RemoveAll(tmpDir)

	sessResp, sErr := conn.NewSession(pctx, acp.NewSessionRequest{
		Cwd:        tmpDir,
		McpServers: []acp.McpServer{},
	})
	if sErr != nil {
		if looksLikeAuthError(sErr.Error()) {
			return ver, &cachedAgentCaps{
				authChecked: true,
				needsLogin:  true,
				detail:      "尚未登录，请先完成登录认证",
			}, nil
		}
		return ver, nil, errACPSessionNewFailed
	}

	caps := probeClient.capabilities(sessResp)
	caps.commands = ensureAdapterSlashCommands(adp, probeClient.awaitSnapshot(pctx))
	caps.authChecked = true
	if initResp.AgentCapabilities.SessionCapabilities.Close != nil {
		cctx, ccancel := context.WithTimeout(context.Background(), 2*time.Second)
		_, _ = conn.CloseSession(cctx, acp.CloseSessionRequest{SessionId: sessResp.SessionId})
		ccancel()
	}
	return ver, &caps, nil
}

func (m *AgentManager) readManagedPackageVersion(adp protocol.Adapter) string {
	var pkgDir string
	switch adp {
	case protocol.AdapterClaude:
		pkgDir = filepath.Join(m.cfg.DataDir, "acp-adapters", "node_modules", "@agentclientprotocol", "claude-agent-acp", "package.json")
	case protocol.AdapterCodex:
		pkgDir = filepath.Join(m.cfg.DataDir, "acp-adapters", "node_modules", "@agentclientprotocol", "codex-acp", "package.json")
	default:
		return ""
	}
	return readPackageVersion(pkgDir)
}

func readPackageVersion(path string) string {
	raw, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	var doc struct {
		Version string `json:"version"`
	}
	if json.Unmarshal(raw, &doc) == nil {
		return strings.TrimSpace(doc.Version)
	}
	return ""
}

func (m *AgentManager) storeProbe(adp protocol.Adapter, p protocol.AgentProbe) {
	m.mu.Lock()
	m.probes[adp] = p
	m.mu.Unlock()
}

func (m *AgentManager) storeProbeIfRev(adp protocol.Adapter, p protocol.AgentProbe, expectedRev int64) {
	m.mu.Lock()
	if m.configRev == expectedRev {
		m.probes[adp] = p
	}
	m.mu.Unlock()
}

func (m *AgentManager) storeProbeIfRevAndEpoch(adp protocol.Adapter, p protocol.AgentProbe, expectedRev int64, expectedEpoch uint64) (protocol.AgentProbe, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.configRev == expectedRev && m.cacheEpoch[adp] == expectedEpoch {
		m.probes[adp] = p
		return p, true
	}
	if cur, ok := m.probes[adp]; ok {
		return cur, false
	}
	return p, false
}

func defaultBridgeBin(adp protocol.Adapter) string {
	switch adp {
	case protocol.AdapterClaude:
		return "claude-agent-acp"
	case protocol.AdapterCodex:
		return "codex-acp"
	default:
		return "agy"
	}
}

func defaultMainCLIBin(adp protocol.Adapter) string {
	switch adp {
	case protocol.AdapterClaude:
		return "claude"
	case protocol.AdapterCodex:
		return "codex"
	default:
		return "agy"
	}
}

func isExecutableFile(p string) bool {
	fi, err := os.Stat(p)
	if err != nil || fi.IsDir() {
		return false
	}
	if runtime.GOOS == "windows" {
		return true
	}
	return fi.Mode()&0o111 != 0
}

func resolveLoginShellPATH(dataDir, orbitBinDir string) string {
	parts := []string{}
	managed := ""
	if dataDir != "" {
		managed = filepath.Join(dataDir, "acp-adapters", "node_modules", ".bin")
	}
	add := func(dir string) {
		dir = strings.TrimSpace(dir)
		if dir == "" || dir == managed || slices.Contains(parts, dir) {
			return
		}
		parts = append(parts, dir)
	}

	if orbitBinDir != "" {
		add(orbitBinDir)
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		add(filepath.Join(home, ".local", "bin"))
		add(filepath.Join(home, ".local", "share", "fnm", "aliases", "default", "bin"))
	}
	if runtime.GOOS == "darwin" {
		add("/opt/homebrew/bin")
		add("/opt/homebrew/sbin")
	}
	add("/usr/local/bin")

	// Capture user's interactive login shell PATH once (3s timeout) so LaunchAgent/systemd sees nvm/fnm/homebrew.
	if runtime.GOOS != "windows" {
		shell := strings.TrimSpace(os.Getenv("SHELL"))
		if shell == "" {
			shell = "/bin/zsh"
			if !isExecutableFile(shell) {
				shell = "/bin/bash"
			}
		}
		if isExecutableFile(shell) {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			out, err := exec.CommandContext(ctx, shell, "-lic", `printf '%s' "$PATH"`).Output()
			cancel()
			if err == nil {
				for _, seg := range filepath.SplitList(strings.TrimSpace(string(out))) {
					add(seg)
				}
			}
		}
	}

	for _, seg := range filepath.SplitList(os.Getenv("PATH")) {
		add(seg)
	}
	// Resolve bridges explicitly, but let shell commands find the user's own CLIs first.
	if managed != "" {
		parts = append(parts, managed)
	}
	return strings.Join(parts, string(os.PathListSeparator))
}

func sanitizeOneLine(s string, maxLen int) string {
	s = strings.TrimSpace(s)
	if idx := strings.IndexAny(s, "\r\n"); idx >= 0 {
		s = strings.TrimSpace(s[:idx])
	}
	// Redact any embedded URLs (which may contain OAuth state/codes/tokens in query or userinfo)
	fields := strings.Fields(s)
	for i, tok := range fields {
		lower := strings.ToLower(tok)
		if strings.Contains(lower, "http://") || strings.Contains(lower, "https://") {
			fields[i] = "[URL]"
		}
	}
	s = strings.Join(fields, " ")
	// Redact obvious secret-looking tokens defensively
	for _, prefix := range []string{"Bearer ", "sk-", "ort_", "ock_", "ghp_", "gho_", "token=", "code=", "access_token="} {
		if i := strings.Index(s, prefix); i >= 0 {
			s = s[:i] + "[REDACTED]"
		}
	}
	if len(s) > maxLen && maxLen > 3 {
		return s[:maxLen-3] + "..."
	}
	return s
}

func lastNonEmptyLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if l := strings.TrimSpace(lines[i]); l != "" {
			return l
		}
	}
	return ""
}

func looksLikeAuthError(msg string) bool {
	low := strings.ToLower(msg)
	for _, kw := range []string{
		"unauthorized", "not logged in", "authentication", "auth_required",
		"please log in", "login required", "api key", "invalid_api_key", "401", "credentials",
	} {
		if strings.Contains(low, kw) {
			return true
		}
	}
	return false
}

func extractSessionCapabilities(resp acp.NewSessionResponse, modelIDs ...string) cachedAgentCaps {
	var out cachedAgentCaps
	hasEffortOption := false
	appendSelectValues := func(opts acp.SessionConfigSelectOptions) []acp.SessionConfigSelectOption {
		var list []acp.SessionConfigSelectOption
		if opts.Ungrouped != nil {
			list = append(list, (*opts.Ungrouped)...)
		}
		if opts.Grouped != nil {
			for _, g := range *opts.Grouped {
				list = append(list, g.Options...)
			}
		}
		return list
	}

	for _, opt := range resp.ConfigOptions {
		if opt.Select == nil {
			continue
		}
		sel := opt.Select
		id := string(sel.Id)
		cat := ""
		if sel.Category != nil {
			cat = string(*sel.Category)
		}
		items := appendSelectValues(sel.Options)
		switch {
		case id == "model" || cat == "model":
			for _, item := range items {
				out.models = append(out.models, string(item.Value))
			}
			if cur := string(sel.CurrentValue); cur != "" {
				out.defaultModel = cur
			}
		case id == "mode" || cat == "mode":
			for _, item := range items {
				desc := ""
				if item.Description != nil {
					desc = strings.TrimSpace(*item.Description)
				}
				name := strings.TrimSpace(item.Name)
				if name == "" {
					name = string(item.Value)
				}
				out.modes = append(out.modes, protocol.AgentModeOption{
					ID:          string(item.Value),
					Name:        name,
					Description: desc,
				})
			}
			if cur := string(sel.CurrentValue); cur != "" {
				out.defaultMode = cur
			}
		case id == "thought_level" || id == "effort" || id == "reasoning_effort" || cat == "thought_level":
			hasEffortOption = true
			for _, item := range items {
				out.efforts = append(out.efforts, string(item.Value))
			}
			if cur := string(sel.CurrentValue); cur != "" {
				out.defaultEffort = cur
			}
		}
	}

	if !hasEffortOption || len(out.efforts) > 0 {
		for _, id := range modelIDs {
			base, suffix, found := strings.Cut(id, "[")
			effort, closed := strings.CutSuffix(suffix, "]")
			if found && closed && base != "" && effort != "" && !strings.ContainsAny(effort, "[]") && !slices.Contains(out.efforts, effort) {
				out.efforts = append(out.efforts, effort)
			}
		}
	}

	if len(out.modes) == 0 && resp.Modes != nil {
		for _, m := range resp.Modes.AvailableModes {
			desc := ""
			if m.Description != nil {
				desc = strings.TrimSpace(*m.Description)
			}
			name := strings.TrimSpace(m.Name)
			if name == "" {
				name = string(m.Id)
			}
			out.modes = append(out.modes, protocol.AgentModeOption{
				ID:          string(m.Id),
				Name:        name,
				Description: desc,
			})
		}
		if len(out.modes) > 0 {
			out.modeViaLegacy = true
		}
		if cur := string(resp.Modes.CurrentModeId); cur != "" {
			out.defaultMode = cur
		}
	}
	return out
}

func modesForAdapter(adapter protocol.Adapter, modes []protocol.AgentModeOption) []protocol.AgentModeOption {
	out := append([]protocol.AgentModeOption(nil), modes...)
	if adapter != protocol.AdapterAgy || len(out) == 0 {
		return out
	}
	hasDefault := false
	for _, mode := range out {
		id := strings.ToLower(strings.TrimSpace(mode.ID))
		if id == "yolo" {
			return out
		}
		if id == "default" {
			hasDefault = true
		}
	}
	if !hasDefault {
		return out
	}
	out = append(out, protocol.AgentModeOption{ID: "yolo", Name: "YOLO", Description: "Skip agy permission prompts for this session. Switching modes restarts the agent."})
	return out
}

type commandProbeClient struct {
	mu       sync.Mutex
	commands []protocol.AgentSlashCommand
	updates  chan struct{}
	modelIDs []string
}

// acp-go-sdk v0.20 drops the legacy models field. Read it on the two single-session
// probe paths before the SDK decodes session/new, without retaining any RPC bodies.
func (c *commandProbeClient) observeModels(line []byte) {
	if !bytes.Contains(line, []byte(`"availableModels"`)) {
		return
	}
	var msg struct {
		Result struct {
			SessionID string `json:"sessionId"`
			Models    struct {
				AvailableModels []struct {
					ModelID string `json:"modelId"`
				} `json:"availableModels"`
			} `json:"models"`
		} `json:"result"`
	}
	if json.Unmarshal(line, &msg) != nil || msg.Result.SessionID == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, model := range msg.Result.Models.AvailableModels {
		c.modelIDs = append(c.modelIDs, model.ModelID)
	}
}

func (c *commandProbeClient) capabilities(resp acp.NewSessionResponse) cachedAgentCaps {
	c.mu.Lock()
	defer c.mu.Unlock()
	return extractSessionCapabilities(resp, c.modelIDs...)
}

func (c *commandProbeClient) SessionUpdate(_ context.Context, note acp.SessionNotification) error {
	if update := note.Update.AvailableCommandsUpdate; update != nil {
		c.mu.Lock()
		c.commands = agentSlashCommands(update.AvailableCommands)
		c.mu.Unlock()
		select {
		case c.updates <- struct{}{}:
		default:
		}
	}
	return nil
}
func (c *commandProbeClient) snapshot() []protocol.AgentSlashCommand {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]protocol.AgentSlashCommand(nil), c.commands...)
}
func (c *commandProbeClient) awaitSnapshot(ctx context.Context) []protocol.AgentSlashCommand {
	if commands := c.snapshot(); len(commands) > 0 {
		return commands
	}
	timer := time.NewTimer(150 * time.Millisecond)
	defer timer.Stop()
	select {
	case <-c.updates:
	case <-timer.C:
	case <-ctx.Done():
	}
	return c.snapshot()
}
func (c *commandProbeClient) RequestPermission(context.Context, acp.RequestPermissionRequest) (acp.RequestPermissionResponse, error) {
	return acp.RequestPermissionResponse{Outcome: acp.NewRequestPermissionOutcomeCancelled()}, nil
}
func (*commandProbeClient) CompleteElicitation(context.Context, acp.CompleteElicitationNotification) error {
	return nil
}
func (*commandProbeClient) CreateElicitation(context.Context, acp.CreateElicitationRequest) (acp.CreateElicitationResponse, error) {
	return acp.CreateElicitationResponse{}, errors.New("not supported")
}
func (*commandProbeClient) ReadTextFile(context.Context, acp.ReadTextFileRequest) (acp.ReadTextFileResponse, error) {
	return acp.ReadTextFileResponse{}, errors.New("not supported")
}
func (*commandProbeClient) WriteTextFile(context.Context, acp.WriteTextFileRequest) (acp.WriteTextFileResponse, error) {
	return acp.WriteTextFileResponse{}, errors.New("not supported")
}
func (*commandProbeClient) CreateTerminal(context.Context, acp.CreateTerminalRequest) (acp.CreateTerminalResponse, error) {
	return acp.CreateTerminalResponse{}, errors.New("not supported")
}
func (*commandProbeClient) KillTerminal(context.Context, acp.KillTerminalRequest) (acp.KillTerminalResponse, error) {
	return acp.KillTerminalResponse{}, errors.New("not supported")
}
func (*commandProbeClient) TerminalOutput(context.Context, acp.TerminalOutputRequest) (acp.TerminalOutputResponse, error) {
	return acp.TerminalOutputResponse{}, errors.New("not supported")
}
func (*commandProbeClient) ReleaseTerminal(context.Context, acp.ReleaseTerminalRequest) (acp.ReleaseTerminalResponse, error) {
	return acp.ReleaseTerminalResponse{}, errors.New("not supported")
}
func (*commandProbeClient) WaitForTerminalExit(context.Context, acp.WaitForTerminalExitRequest) (acp.WaitForTerminalExitResponse, error) {
	return acp.WaitForTerminalExitResponse{}, errors.New("not supported")
}

// agentSlashCommands maps ACP's unstructured input hint into the public protocol.
func agentSlashCommands(commands []acp.AvailableCommand) []protocol.AgentSlashCommand {
	out := make([]protocol.AgentSlashCommand, 0, len(commands))
	for _, command := range commands {
		name := strings.TrimPrefix(strings.TrimSpace(command.Name), "/")
		if name == "" {
			continue
		}
		item := protocol.AgentSlashCommand{Name: name, Description: command.Description, Source: protocol.SlashCommandSourceACP}
		if command.Input != nil && command.Input.Unstructured != nil {
			item.InputHint = command.Input.Unstructured.Hint
		}
		out = append(out, item)
	}
	return out
}

func ensureAdapterSlashCommands(adp protocol.Adapter, commands []protocol.AgentSlashCommand) []protocol.AgentSlashCommand {
	out := make([]protocol.AgentSlashCommand, len(commands))
	copy(out, commands)
	if adp == protocol.AdapterAgy && !hasSlashCommand(out, "compact") {
		out = append(out, protocol.AgentSlashCommand{
			Name:        "compact",
			Description: "压缩当前对话上下文",
			InputHint:   "[保留重点]",
			Source:      protocol.SlashCommandSourceACP,
		})
	}
	return out
}

func hasSlashCommand(commands []protocol.AgentSlashCommand, name string) bool {
	for _, command := range commands {
		if strings.EqualFold(strings.TrimSpace(command.Name), name) {
			return true
		}
	}
	return false
}
