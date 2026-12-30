package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"time"

	acp "github.com/coder/acp-go-sdk"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

const (
	liveTestPromptText       = "Reply with OK."
	liveTestPromptTimeout    = 20 * time.Second
	maxUnavailableModelsKeep = 32
)

// TestAgentOptions configures active connectivity testing and optional 1-token live inference probing.
type TestAgentOptions struct {
	LivePrompt bool
	Model      string
}

func specInstallsMainCLI(spec AdapterSpec) bool {
	if spec.SingleTrack {
		return spec.CanInstall()
	}
	if spec.BundledMainCLIPkgRelDir != "" {
		return true
	}
	if spec.MainCLIPackageName != "" {
		prefix := spec.MainCLIPackageName + "@"
		for _, pkg := range spec.InstallPackages {
			if pkg == spec.MainCLIPackageName || strings.HasPrefix(pkg, prefix) {
				return true
			}
		}
	}
	return false
}

// extractNPMInstallError scans npm stdout/stderr bottom-up, skipping log-path boilerplate
// ("A complete log of this run...") and generic footer hints to surface the real cause line.
func extractNPMInstallError(raw string) string {
	clean := StripANSI(raw)
	lines := strings.Split(clean, "\n")

	var bestNPMReason string
	var fallbackNPMLine string
	var fallbackAny string
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if line == "" {
			continue
		}
		low := strings.ToLower(line)
		if isNPMBoilerplateLine(low) {
			continue
		}
		if fallbackAny == "" {
			fallbackAny = line
		}
		body, isNPM := stripNPMLogPrefix(line)
		if !isNPM {
			continue
		}
		bodyTrim := strings.TrimSpace(body)
		if bodyTrim == "" || isBareNPMCodeLine(strings.ToLower(bodyTrim)) {
			continue
		}
		if fallbackNPMLine == "" {
			fallbackNPMLine = line
		}
		if !isSecondaryNPMMetadataLine(strings.ToLower(bodyTrim)) {
			bestNPMReason = line
			break
		}
	}
	switch {
	case bestNPMReason != "":
		return bestNPMReason
	case fallbackNPMLine != "":
		return fallbackNPMLine
	default:
		return fallbackAny
	}
}

func isNPMBoilerplateLine(low string) bool {
	if strings.Contains(low, "a complete log of this run can be found in") ||
		strings.Contains(low, "complete log of this run") ||
		strings.Contains(low, "_logs/") ||
		strings.Contains(low, `_logs\`) ||
		strings.HasSuffix(low, "-debug.log") ||
		strings.HasSuffix(low, "-debug-0.log") ||
		strings.Contains(low, "note that you can also install from a") ||
		strings.Contains(low, "tarball, folder, http url, or git url") ||
		strings.Contains(low, "this is a problem related to network connectivity") ||
		strings.Contains(low, "in most cases you are behind a proxy") ||
		strings.Contains(low, "if you are behind a proxy") ||
		strings.Contains(low, "see `npm help") {
		return true
	}
	return false
}

func stripNPMLogPrefix(line string) (string, bool) {
	low := strings.ToLower(line)
	for _, prefix := range []string{"npm error", "npm err!", "err!"} {
		if strings.HasPrefix(low, prefix) {
			return strings.TrimSpace(line[len(prefix):]), true
		}
	}
	return line, false
}

func isBareNPMCodeLine(lowBody string) bool {
	for _, r := range lowBody {
		if r < '0' || r > '9' {
			return false
		}
	}
	return len(lowBody) > 0
}

func isSecondaryNPMMetadataLine(lowBody string) bool {
	for _, p := range []string{"syscall ", "errno ", "path ", "dest ", "signal "} {
		if strings.HasPrefix(lowBody, p) {
			return true
		}
	}
	return false
}

// classifyUnavailableModelReason classifies errors indicating that a specific model is not
// entitled for the current account or does not exist, ignoring transient transport/rate-limit errors.
func classifyUnavailableModelReason(err error) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return ""
	}
	low := strings.ToLower(err.Error())
	for _, transient := range []string{
		"context deadline exceeded", "context canceled", "timed out", "timeout",
		"broken pipe", "connection reset", "connection refused", "eof",
		"rate limit", "rate_limit", "429", "overloaded", "502", "503", "504",
	} {
		if strings.Contains(low, transient) {
			return ""
		}
	}
	for _, acct := range []string{
		"not available for your account",
		"not enabled for your account",
		"not allowed for your account",
		"does not have access to model",
		"does not have access to",
		"no access to model",
		"not entitled",
		"plan does not include",
		"subscription does not include",
		"upgrade your plan",
	} {
		if strings.Contains(low, acct) {
			return "当前账号无权使用此模型"
		}
	}
	for _, unusable := range []string{
		"unusable_model",
		"model_not_available",
		"model not available",
		"model unavailable",
		"model is not available",
	} {
		if strings.Contains(low, unusable) {
			return "模型当前不可用（UNUSABLE_MODEL）"
		}
	}
	for _, invalid := range []string{
		"invalid model",
		"invalid_model",
		"unknown model",
		"model not found",
		"model_not_found",
		"unsupported model",
		"model is not supported",
	} {
		if strings.Contains(low, invalid) {
			return "模型不存在或不受支持"
		}
	}
	return ""
}

func sanitizeLiveTestError(err error) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "实时推理验活超时（20s），请检查网络、站点或模型配置"
	}
	if reason := classifyUnavailableModelReason(err); reason != "" {
		return reason
	}
	rawMsg := err.Error()
	var reqErr *acp.RequestError
	if errors.As(err, &reqErr) && strings.TrimSpace(reqErr.Message) != "" {
		rawMsg = reqErr.Message
	}
	tail := protocol.SanitizeAuthOutputTail(rawMsg)
	tail = strings.Join(strings.Fields(strings.ReplaceAll(tail, "\n", " ")), " ")
	if tail == "" {
		return "实时推理验活失败，请检查凭据与模型配置"
	}
	runes := []rune(tail)
	if len(runes) > 240 {
		return string(runes[:237]) + "..."
	}
	return tail
}

func (m *AgentManager) adapterRevAndEpoch(adp protocol.Adapter) (int64, uint64) {
	if m == nil {
		return 0, 0
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.configRev, m.cacheEpoch[adp]
}

// RecordUnavailableModel records a model -> short reason entry in memory for adp and updates its cached probe.
func (m *AgentManager) RecordUnavailableModel(adp protocol.Adapter, model, reason string) bool {
	if m == nil || !protocol.SessionAdapter(adp).IsValid() {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.recordUnavailableModelLocked(adp, model, reason)
}

func (m *AgentManager) recordUnavailableModelIfRevAndEpoch(adp protocol.Adapter, model, reason string, expectedRev int64, expectedEpoch uint64) bool {
	if m == nil || !protocol.SessionAdapter(adp).IsValid() {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.configRev != expectedRev || m.cacheEpoch[adp] != expectedEpoch {
		return false
	}
	return m.recordUnavailableModelLocked(adp, model, reason)
}

func (m *AgentManager) recordUnavailableModelLocked(adp protocol.Adapter, model, reason string) bool {
	model = strings.TrimSpace(model)
	reason = strings.TrimSpace(sanitizeOneLine(reason, 120))
	if model == "" || reason == "" {
		return false
	}
	if m.unavailableModels == nil {
		m.unavailableModels = map[protocol.Adapter]map[string]string{}
	}
	cur := m.unavailableModels[adp]
	if cur == nil {
		cur = map[string]string{}
		m.unavailableModels[adp] = cur
	}
	if cur[model] == reason {
		return false
	}
	if len(cur) >= maxUnavailableModelsKeep {
		for k := range cur {
			delete(cur, k)
			break
		}
	}
	cur[model] = reason
	if p, ok := m.probes[adp]; ok {
		p.UnavailableModels = maps.Clone(cur)
		m.probes[adp] = p
	}
	return true
}

// ClearUnavailableModel removes a single model from adp's unavailableModels map once it succeeds.
func (m *AgentManager) ClearUnavailableModel(adp protocol.Adapter, model string) bool {
	if m == nil || !protocol.SessionAdapter(adp).IsValid() {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.clearUnavailableModelLocked(adp, model)
}

func (m *AgentManager) clearUnavailableModelIfRevAndEpoch(adp protocol.Adapter, model string, expectedRev int64, expectedEpoch uint64) bool {
	if m == nil || !protocol.SessionAdapter(adp).IsValid() {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.configRev != expectedRev || m.cacheEpoch[adp] != expectedEpoch {
		return false
	}
	return m.clearUnavailableModelLocked(adp, model)
}

func (m *AgentManager) clearUnavailableModelLocked(adp protocol.Adapter, model string) bool {
	model = strings.TrimSpace(model)
	if model == "" {
		return false
	}
	cur := m.unavailableModels[adp]
	if len(cur) == 0 {
		return false
	}
	if _, exists := cur[model]; !exists {
		return false
	}
	delete(cur, model)
	if len(cur) == 0 {
		delete(m.unavailableModels, adp)
	}
	if p, ok := m.probes[adp]; ok {
		p.UnavailableModels = m.snapshotUnavailableModelsLocked(adp)
		m.probes[adp] = p
	}
	return true
}

// ClearUnavailableModels resets all recorded unavailable models for adp (e.g. after re-login, logout, or env change).
func (m *AgentManager) ClearUnavailableModels(adp protocol.Adapter) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.unavailableModels, adp)
	if p, ok := m.probes[adp]; ok && len(p.UnavailableModels) > 0 {
		p.UnavailableModels = nil
		m.probes[adp] = p
	}
}

func (m *AgentManager) snapshotUnavailableModelsLocked(adp protocol.Adapter) map[string]string {
	cur := m.unavailableModels[adp]
	if len(cur) == 0 {
		return nil
	}
	return maps.Clone(cur)
}

func (r *Runner) recordModelConfigOutcomeForRev(adp protocol.Adapter, model string, err error, expectedRev int64, expectedEpoch uint64) {
	if r == nil || r.agentMgr == nil || adp == "" {
		return
	}
	model = strings.TrimSpace(model)
	if model == "" {
		return
	}
	if err == nil {
		if r.agentMgr.clearUnavailableModelIfRevAndEpoch(adp, model, expectedRev, expectedEpoch) {
			go r.reportCurrentAgentsAsync()
		}
		return
	}
	if reason := classifyUnavailableModelReason(err); reason != "" {
		if r.agentMgr.recordUnavailableModelIfRevAndEpoch(adp, model, reason, expectedRev, expectedEpoch) {
			go r.reportCurrentAgentsAsync()
		}
	}
}

func (r *Runner) reportCurrentAgentsAsync() {
	if r == nil || r.agentMgr == nil {
		return
	}
	probes := r.agentMgr.SnapshotProbes()
	if len(probes) == 0 {
		return
	}
	_ = r.sendAgentsReport(probes, r.agentMgr.ConfigRev())
}

func newCommandProbeClient() *commandProbeClient {
	return &commandProbeClient{
		updates:      make(chan struct{}, 1),
		authStatusCh: make(chan struct{}, 1),
	}
}

func hasPiAuthStatusCap(meta acp.Meta) bool {
	if len(meta) == 0 {
		return false
	}
	_, ok := meta["authStatus"]
	return ok
}

func (c *commandProbeClient) HandleExtensionMethod(_ context.Context, method string, params json.RawMessage) (any, error) {
	if method == "_auth/status_update" {
		if providers, ok := parsePiAuthStatusNotification(params); ok {
			c.setAuthProviders(providers)
		}
		return nil, nil
	}
	return nil, acp.NewMethodNotFound(method)
}

func (c *commandProbeClient) observeAuthStatusLine(line []byte) {
	if !bytes.Contains(line, []byte(`"_auth/status_update"`)) {
		return
	}
	var msg struct {
		Method string          `json:"method"`
		Params json.RawMessage `json:"params"`
	}
	if json.Unmarshal(line, &msg) != nil || msg.Method != "_auth/status_update" {
		return
	}
	if providers, ok := parsePiAuthStatusNotification(msg.Params); ok {
		c.setAuthProviders(providers)
	}
}

func (c *commandProbeClient) setAuthProviders(providers []protocol.AgentAuthProviderStatus) {
	c.mu.Lock()
	c.authProviders = append([]protocol.AgentAuthProviderStatus(nil), providers...)
	c.authStatusReceived = true
	ch := c.authStatusCh
	c.mu.Unlock()
	if ch != nil {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

func (c *commandProbeClient) authProvidersSnapshot() []protocol.AgentAuthProviderStatus {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.authProviders) == 0 {
		return nil
	}
	return append([]protocol.AgentAuthProviderStatus(nil), c.authProviders...)
}

func (c *commandProbeClient) awaitAuthStatus(ctx context.Context, wait time.Duration) []protocol.AgentAuthProviderStatus {
	c.mu.Lock()
	received := c.authStatusReceived
	ch := c.authStatusCh
	c.mu.Unlock()
	if !received && ch != nil && wait > 0 {
		timer := time.NewTimer(wait)
		defer timer.Stop()
		select {
		case <-ch:
		case <-timer.C:
		case <-ctx.Done():
		}
	}
	return c.authProvidersSnapshot()
}

func (c *commandProbeClient) enableLiveChunkSignal() <-chan struct{} {
	ch := make(chan struct{}, 1)
	c.mu.Lock()
	c.liveChunkCh = ch
	c.mu.Unlock()
	return ch
}

func (c *commandProbeClient) maybeSignalLiveChunk(note acp.SessionNotification) {
	chunk := note.Update.AgentMessageChunk
	if chunk == nil || chunk.Content.Text == nil {
		return
	}
	text := strings.TrimSpace(chunk.Content.Text.Text)
	if text == "" || isPiAutoRetryChunk(chunk.Meta, text) {
		return
	}
	c.mu.Lock()
	ch := c.liveChunkCh
	c.mu.Unlock()
	if ch != nil {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

func isPiAutoRetryChunk(meta acp.Meta, text string) bool {
	if strings.HasPrefix(text, "_Retrying (") {
		return true
	}
	if len(meta) == 0 {
		return false
	}
	rawPi, ok := meta["pi"]
	if !ok || len(rawPi) == 0 {
		return false
	}
	var piObj struct {
		Notice string `json:"notice"`
	}
	return json.Unmarshal(rawPi, &piObj) == nil && piObj.Notice == "auto_retry"
}

func currentSessionModel(opts []acp.SessionConfigOption) string {
	for _, o := range opts {
		if o.Select == nil {
			continue
		}
		id := string(o.Select.Id)
		cat := ""
		if o.Select.Category != nil {
			cat = string(*o.Select.Category)
		}
		if id == "model" || cat == "model" {
			return strings.TrimSpace(string(o.Select.CurrentValue))
		}
	}
	return ""
}

func piModelMatchesRequested(actual, requested string) bool {
	actual = strings.TrimSpace(actual)
	requested = strings.TrimSpace(requested)
	if actual == "" || requested == "" {
		return false
	}
	if actual == requested {
		return true
	}
	// Allow bare model id (without provider prefix) to match provider/modelId reported by pi-acp,
	// while enforcing exact provider/modelId equality whenever the caller specified a provider prefix.
	if !strings.Contains(requested, "/") && strings.HasSuffix(actual, "/"+requested) {
		return true
	}
	return false
}

func (m *AgentManager) invalidateAdapterCapCacheIfRevAndEpochLocked(adp protocol.Adapter, expectedRev int64, expectedEpoch uint64, keys ...string) {
	if m.configRev != expectedRev || m.cacheEpoch[adp] != expectedEpoch {
		return
	}
	for _, k := range keys {
		if k != "" {
			delete(m.capCache, k)
		}
	}
}

// TestAgentWithOptions runs an active ACP initialize + session/new connectivity & auth check
// in a temp directory, optionally followed by a bounded 20s 1-token live inference probe when opts.LivePrompt is true.
func (m *AgentManager) TestAgentWithOptions(ctx context.Context, adp protocol.Adapter, opts TestAgentOptions) (protocol.AgentProbe, int64, error) {
	m.mu.Lock()
	m.clearAdapterCapCacheLocked(adp)
	startRev := m.configRev
	hubCfg := m.hubConfigs[string(adp)]
	startEpoch := m.cacheEpoch[adp]
	m.mu.Unlock()

	requestedModel := strings.TrimSpace(opts.Model)
	if requestedModel == "" && opts.LivePrompt {
		requestedModel = strings.TrimSpace(hubCfg.DefaultModel)
	}

	probe, probedCapKey, hasProbedCapKey, _ := m.probeOneForRevWithEpoch(ctx, adp, startRev, startEpoch)
	if probe.State != protocol.AgentStateReady && probe.State != protocol.AgentStateNeedsLogin {
		detail := strings.TrimSpace(probe.Detail)
		if detail == "" {
			detail = fmt.Sprintf("agent %s is not ready (%s)", adp, probe.State)
		}
		errMsg := sanitizeLiveTestError(errors.New(detail))
		now := m.now().UnixMilli()
		probe.LastTest = &protocol.AgentTestResult{
			OK:    false,
			At:    now,
			Error: errMsg,
			Live:  opts.LivePrompt,
			Model: requestedModel,
		}
		probe.ProbedAt = now
		m.mu.Lock()
		m.invalidateAdapterCapCacheIfRevAndEpochLocked(adp, startRev, startEpoch, probedCapKey)
		probe.UnavailableModels = m.snapshotUnavailableModelsLocked(adp)
		if m.configRev == startRev && m.cacheEpoch[adp] == startEpoch {
			m.probes[adp] = probe
		} else if cur, ok := m.probes[adp]; ok {
			probe = cur
		}
		m.mu.Unlock()
		return probe, startRev, errors.New(errMsg)
	}

	tmpDir, err := os.MkdirTemp("", "orbit-agent-test-*")
	if err != nil {
		errMsg := sanitizeLiveTestError(err)
		now := m.now().UnixMilli()
		probe.LastTest = &protocol.AgentTestResult{
			OK:    false,
			At:    now,
			Error: errMsg,
			Live:  opts.LivePrompt,
			Model: requestedModel,
		}
		probe.ProbedAt = now
		probe, _ = m.storeProbeIfRevAndEpoch(adp, probe, startRev, startEpoch)
		return probe, startRev, err
	}
	defer os.RemoveAll(tmpDir)

	start := time.Now()
	testCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()

	spec := adapterSpecFor(adp)
	binPath, args, _, _ := m.resolveBridgeBinary(adp, hubCfg)
	if binPath == "" {
		binPath = probe.BridgeBin
	}
	mainCLI, mainSource, _ := m.resolveMainCLI(adp, hubCfg)
	capKey, hasCapKey := m.probeCacheKey(adp, hubCfg, mainCLI, mainSource, binPath, args)
	sameBinaryAsProbe := hasCapKey && hasProbedCapKey && capKey == probedCapKey

	// For Pi, isolate session files inside tmpDir via PI_ACP_SESSION_DIR and select the target
	// model via PI_ACP_MODEL instead of SetConfigOption (upstream pi-acp persists setModel to global settings).
	var testEnv map[string]string
	if adp == protocol.AdapterPi {
		testEnv = map[string]string{
			"PI_ACP_SESSION_DIR": filepath.Join(tmpDir, "pi-sessions"),
		}
		if opts.LivePrompt && requestedModel != "" {
			testEnv["PI_ACP_MODEL"] = requestedModel
		}
	}

	cmdCollector := newCommandProbeClient()
	drv := m.buildDriver(adp, binPath, args, testEnv)
	drv.observeProbeLine = cmdCollector.observeModels
	testStage := "init"
	err = drv.Start(testCtx, cmdCollector.SessionUpdate,
		func(context.Context, acp.RequestPermissionRequest) (acp.RequestPermissionResponse, error) {
			return acp.RequestPermissionResponse{Outcome: acp.NewRequestPermissionOutcomeCancelled()}, nil
		})
	var (
		caps          cachedAgentCaps
		drvVersion    string
		liveModel     string
		liveErr       error
		sessionOpened bool
	)
	if err == nil {
		drv.mu.Lock()
		drvVersion = drv.agentVersion
		drv.mu.Unlock()
		testStage = "session_new"
		var sessResp acp.NewSessionResponse
		sessResp, err = drv.NewSession(testCtx, tmpDir, "")
		if err == nil {
			sessionOpened = true
			caps = cmdCollector.capabilities(sessResp)
			if sameBinaryAsProbe {
				caps.commands = append([]protocol.AgentSlashCommand(nil), probe.Commands...)
			} else {
				caps.commands = ensureAdapterSlashCommands(adp, cmdCollector.awaitSnapshot(testCtx))
			}
			if adp == protocol.AdapterPi {
				caps.authProviders = cmdCollector.awaitAuthStatus(testCtx, 150*time.Millisecond)
			} else {
				caps.authProviders = cmdCollector.authProvidersSnapshot()
			}
			if len(caps.authProviders) == 0 && sameBinaryAsProbe && len(probe.AuthProviders) > 0 {
				caps.authProviders = append([]protocol.AgentAuthProviderStatus(nil), probe.AuthProviders...)
			}
			caps.authChecked = true

			if opts.LivePrompt {
				liveModel, liveErr = runLiveInferenceProbe(testCtx, adp, drv, sessResp, cmdCollector, requestedModel, caps.defaultModel)
			}

			cctx, ccancel := context.WithTimeout(context.Background(), 2*time.Second)
			_ = drv.CloseSession(cctx, sessResp.SessionId)
			ccancel()
		}
		_ = drv.Close(context.Background())
	}
	latencyMs := time.Since(start).Milliseconds()
	now := m.now().UnixMilli()

	// Handshake or session/new failure (non-live or before prompt).
	if err != nil {
		// On Pi live tests with an explicit/configured PI_ACP_MODEL, session/new throws directly when the
		// model does not exist or is unavailable; classify that cleanly without corrupting adapter readiness.
		if opts.LivePrompt && testStage == "session_new" && adp == protocol.AdapterPi && requestedModel != "" {
			modelReason := classifyUnavailableModelReason(err)
			isExplicitModelOnly := strings.TrimSpace(opts.Model) != "" && probe.State == protocol.AgentStateReady
			if modelReason != "" || isExplicitModelOnly {
				errDetail := sanitizeLiveTestError(err)
				probe.LastTest = &protocol.AgentTestResult{
					OK:        false,
					At:        now,
					LatencyMs: latencyMs,
					Error:     errDetail,
					Live:      true,
					Model:     requestedModel,
				}
				probe.ProbedAt = now
				m.mu.Lock()
				if m.configRev == startRev && m.cacheEpoch[adp] == startEpoch {
					if modelReason != "" {
						m.recordUnavailableModelLocked(adp, requestedModel, modelReason)
					}
					probe.UnavailableModels = m.snapshotUnavailableModelsLocked(adp)
					m.probes[adp] = probe
				} else if cur, ok := m.probes[adp]; ok {
					probe = cur
				}
				m.mu.Unlock()
				return probe, startRev, errors.New(errDetail)
			}
		}

		isAuth := looksLikeAuthError(err.Error())
		var detail string
		switch {
		case opts.LivePrompt && testStage == "session_new":
			detail = sanitizeLiveTestError(err)
		case isAuth:
			detail = "尚未登录，请先在该机器完成登录认证"
		case errors.Is(err, context.DeadlineExceeded):
			detail = "ACP 连通性测试超时，请检查桥接程序与本机环境"
		case testStage == "session_new":
			detail = "ACP session/new 测试失败，请检查登录状态或本机配置"
		default:
			detail = "ACP 初始化测试失败，请检查桥接程序与本机环境"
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
			Live:      opts.LivePrompt,
			Model:     requestedModel,
		}
		probe.AuthChecked = true
		if isAuth {
			probe.State = protocol.AgentStateNeedsLogin
			probe.HintCode = "needs_login"
			probe.Detail = detail
		} else {
			probe.State = protocol.AgentStateError
			probe.HintCode = "test_error"
			probe.Detail = detail
		}
		probe.ProbedAt = now
		m.mu.Lock()
		if m.configRev == startRev && m.cacheEpoch[adp] == startEpoch {
			m.invalidateAdapterCapCacheIfRevAndEpochLocked(adp, startRev, startEpoch, probedCapKey, capKey)
			if isAuth && hasCapKey {
				m.storeCachedCapsLocked(adp, capKey, startEpoch, cachedAgentCaps{
					state:         protocol.AgentStateNeedsLogin,
					hintCode:      "needs_login",
					bridgeVersion: probe.BridgeVersion,
					authChecked:   true,
					authProviders: append([]protocol.AgentAuthProviderStatus(nil), probe.AuthProviders...),
					needsLogin:    true,
					detail:        detail,
					probedAt:      now,
				})
			}
			probe.UnavailableModels = m.snapshotUnavailableModelsLocked(adp)
			m.probes[adp] = probe
		} else if cur, ok := m.probes[adp]; ok {
			probe = cur
		}
		m.mu.Unlock()
		return probe, startRev, errors.New(detail)
	}

	// session/new succeeded; populate discovered capabilities.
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
		if spec.SingleTrack {
			probe.MainCLIVersion = probe.BridgeVersion
		} else if mainCLI != "" {
			probe.MainCLIVersion = m.mainCLIVersion(mainCLI)
		}
	}
	probe.Models = append([]string(nil), caps.models...)
	probe.Commands = append([]protocol.AgentSlashCommand(nil), caps.commands...)
	probe.Modes = modesForAdapter(adp, caps.modes)
	probe.DefaultMode = caps.defaultMode
	probe.ModeViaLegacy = caps.modeViaLegacy
	probe.Efforts = append([]string(nil), caps.efforts...)
	probe.AuthProviders = append([]protocol.AgentAuthProviderStatus(nil), caps.authProviders...)
	if hubCfg.DefaultEffort != "" {
		probe.DefaultEffort = hubCfg.DefaultEffort
	} else if caps.defaultEffort != "" {
		probe.DefaultEffort = caps.defaultEffort
	}
	probe.AuthChecked = true
	if hubCfg.DefaultModel != "" {
		probe.DefaultModel = hubCfg.DefaultModel
	} else if opts.LivePrompt && adp == protocol.AdapterPi && strings.TrimSpace(opts.Model) != "" {
		// One-off PI_ACP_MODEL live test must not overwrite the adapter's neutral defaultModel.
		caps.defaultModel = probe.DefaultModel
	} else if caps.defaultModel != "" {
		probe.DefaultModel = caps.defaultModel
	}

	// Live inference prompt failure after session/new succeeded.
	if opts.LivePrompt && sessionOpened && liveErr != nil {
		errDetail := sanitizeLiveTestError(liveErr)
		modelReason := classifyUnavailableModelReason(liveErr)
		isDefaultAuthFailure := modelReason == "" && strings.TrimSpace(opts.Model) == "" && looksLikeAuthError(liveErr.Error())
		if isDefaultAuthFailure {
			probe.State = protocol.AgentStateNeedsLogin
			probe.HintCode = "needs_login"
			probe.Detail = errDetail
		}
		probe.LastTest = &protocol.AgentTestResult{
			OK:        false,
			At:        now,
			LatencyMs: latencyMs,
			Error:     errDetail,
			Live:      true,
			Model:     liveModel,
		}
		probe.ProbedAt = now

		m.mu.Lock()
		if m.configRev == startRev && m.cacheEpoch[adp] == startEpoch {
			if modelReason != "" && liveModel != "" {
				m.recordUnavailableModelLocked(adp, liveModel, modelReason)
			}
			// Always invalidate stale handshake Ready cache when default-model live test fails;
			// persist NeedsLogin cache entry on default-model auth failure so periodic sweeps stay consistent.
			if isDefaultAuthFailure {
				m.invalidateAdapterCapCacheIfRevAndEpochLocked(adp, startRev, startEpoch, probedCapKey, capKey)
				if hasCapKey {
					m.storeCachedCapsLocked(adp, capKey, startEpoch, cachedAgentCaps{
						state:         protocol.AgentStateNeedsLogin,
						hintCode:      "needs_login",
						bridgeVersion: probe.BridgeVersion,
						authChecked:   true,
						authProviders: append([]protocol.AgentAuthProviderStatus(nil), caps.authProviders...),
						needsLogin:    true,
						detail:        errDetail,
						probedAt:      now,
					})
				}
			} else if strings.TrimSpace(opts.Model) == "" {
				m.invalidateAdapterCapCacheIfRevAndEpochLocked(adp, startRev, startEpoch, probedCapKey, capKey)
			}
			probe.UnavailableModels = m.snapshotUnavailableModelsLocked(adp)
			m.probes[adp] = probe
		} else if cur, ok := m.probes[adp]; ok {
			probe = cur
		}
		m.mu.Unlock()
		return probe, startRev, errors.New(errDetail)
	}

	probe.LastTest = &protocol.AgentTestResult{
		OK:        true,
		At:        now,
		LatencyMs: latencyMs,
		Live:      opts.LivePrompt,
		Model:     liveModel,
	}
	probe.ProbedAt = now

	caps.state = protocol.AgentStateReady
	caps.hintCode = ""
	caps.detail = ""
	caps.bridgeVersion = probe.BridgeVersion
	caps.probedAt = now
	afterMainCLI, afterMainSrc, _ := m.resolveMainCLI(adp, hubCfg)
	afterCapKey, hasAfterCapKey := m.probeCacheKey(adp, hubCfg, afterMainCLI, afterMainSrc, binPath, args)

	m.mu.Lock()
	if m.configRev == startRev && m.cacheEpoch[adp] == startEpoch {
		if opts.LivePrompt && liveModel != "" {
			m.clearUnavailableModelLocked(adp, liveModel)
		}
		if hasCapKey && hasAfterCapKey && afterCapKey == capKey {
			m.storeCachedCapsLocked(adp, capKey, startEpoch, caps)
		}
		probe.UnavailableModels = m.snapshotUnavailableModelsLocked(adp)
		m.probes[adp] = probe
	} else if cur, ok := m.probes[adp]; ok {
		probe = cur
	}
	m.mu.Unlock()
	return probe, startRev, nil
}

func runLiveInferenceProbe(
	ctx context.Context,
	adp protocol.Adapter,
	drv AcpAdapterDriver,
	sessResp acp.NewSessionResponse,
	collector *commandProbeClient,
	requestedModel string,
	defaultSessionModel string,
) (effectiveModel string, err error) {
	requestedModel = strings.TrimSpace(requestedModel)
	actualModel := currentSessionModel(sessResp.ConfigOptions)
	if actualModel == "" {
		actualModel = strings.TrimSpace(defaultSessionModel)
	}

	if adp == protocol.AdapterPi {
		// Pi selects the model at session open via PI_ACP_MODEL without calling persistent setModel.
		// Verify that the session actually opened with the requested model when one was specified.
		if requestedModel != "" {
			if actualModel == "" {
				return requestedModel, fmt.Errorf("unknown model %q: pi session did not report an active model", requestedModel)
			}
			if !piModelMatchesRequested(actualModel, requestedModel) {
				return requestedModel, fmt.Errorf("model %q was not selected by pi session (active: %q)", requestedModel, actualModel)
			}
			effectiveModel = actualModel
		} else {
			effectiveModel = actualModel
		}
	} else if requestedModel != "" {
		matched, resolvedID, resolvedVal := resolveConfigOptionTarget(sessResp.ConfigOptions, "model", requestedModel)
		if matched == nil {
			return requestedModel, fmt.Errorf("model %q is not supported by session (model config option missing)", requestedModel)
		}
		optCtx, optCancel := context.WithTimeout(ctx, 10*time.Second)
		setResp, setErr := drv.SetConfigOption(optCtx, sessResp.SessionId, resolvedID, resolvedVal)
		optCancel()
		if setErr != nil {
			return requestedModel, setErr
		}
		if !verifyConfigOptionApplied(setResp.ConfigOptions, resolvedID, resolvedVal) {
			return requestedModel, fmt.Errorf("model %q verification mismatch (session did not switch to requested model)", requestedModel)
		}
		effectiveModel = resolvedVal
	} else {
		effectiveModel = actualModel
	}

	firstChunkCh := collector.enableLiveChunkSignal()
	promptCtx, promptCancel := context.WithTimeout(ctx, liveTestPromptTimeout)
	defer promptCancel()

	type promptRes struct {
		err error
	}
	doneCh := make(chan promptRes, 1)
	go func() {
		_, pErr := drv.Prompt(promptCtx, sessResp.SessionId, liveTestPromptText)
		doneCh <- promptRes{err: pErr}
	}()

	select {
	case <-firstChunkCh:
		cancelCtx, cancelDone := context.WithTimeout(context.Background(), 1*time.Second)
		_ = drv.Cancel(cancelCtx, sessResp.SessionId)
		cancelDone()
		promptCancel()
		select {
		case <-doneCh:
		case <-time.After(1 * time.Second):
		}
		return effectiveModel, nil

	case pr := <-doneCh:
		if pr.err != nil {
			return effectiveModel, pr.err
		}
		return effectiveModel, nil

	case <-promptCtx.Done():
		cancelCtx, cancelDone := context.WithTimeout(context.Background(), 1*time.Second)
		_ = drv.Cancel(cancelCtx, sessResp.SessionId)
		cancelDone()
		return effectiveModel, promptCtx.Err()
	}
}
