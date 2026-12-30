package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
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
	// Skip bare status echoes like "404" or "500" with no description.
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
	tail := SanitizeAuthOutputTail(err.Error())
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

// RecordUnavailableModel records a model -> short reason entry in memory for adp and updates its cached probe.
func (m *AgentManager) RecordUnavailableModel(adp protocol.Adapter, model, reason string) bool {
	if m == nil || !protocol.SessionAdapter(adp).IsValid() {
		return false
	}
	model = strings.TrimSpace(model)
	reason = strings.TrimSpace(sanitizeOneLine(reason, 120))
	if model == "" || reason == "" {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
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
	model = strings.TrimSpace(model)
	if model == "" {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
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

func (r *Runner) recordModelConfigOutcome(adp protocol.Adapter, model string, err error) {
	if r == nil || r.agentMgr == nil || adp == "" {
		return
	}
	model = strings.TrimSpace(model)
	if model == "" {
		return
	}
	if err == nil {
		if r.agentMgr.ClearUnavailableModel(adp, model) {
			go r.reportCurrentAgentsAsync()
		}
		return
	}
	if reason := classifyUnavailableModelReason(err); reason != "" {
		if r.agentMgr.RecordUnavailableModel(adp, model, reason) {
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

// TestAgentWithOptions runs an active ACP initialize + session/new connectivity & auth check
// in a temp directory, optionally followed by a bounded 20s 1-token live inference probe when opts.LivePrompt is true.
func (m *AgentManager) TestAgentWithOptions(ctx context.Context, adp protocol.Adapter, opts TestAgentOptions) (protocol.AgentProbe, int64, error) {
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

	spec := adapterSpecFor(adp)
	binPath, args, _, _ := m.resolveBridgeBinary(adp, hubCfg)
	if binPath == "" {
		binPath = probe.BridgeBin
	}
	mainCLI, mainSource, _ := m.resolveMainCLI(adp, hubCfg)
	capKey, hasCapKey := m.probeCacheKey(adp, hubCfg, mainCLI, mainSource, binPath, args)
	sameBinaryAsProbe := hasCapKey && hasProbedCapKey && capKey == probedCapKey

	cmdCollector := newCommandProbeClient()
	drv := m.buildDriver(adp, binPath, args, nil)
	drv.observeProbeLine = cmdCollector.observeModels
	testStage := "init"
	err = drv.Start(testCtx, cmdCollector.SessionUpdate,
		func(context.Context, acp.RequestPermissionRequest) (acp.RequestPermissionResponse, error) {
			return acp.RequestPermissionResponse{Outcome: acp.NewRequestPermissionOutcomeCancelled()}, nil
		})
	var (
		caps           cachedAgentCaps
		drvVersion     string
		liveModel      string
		liveErr        error
		liveModelErr   bool
		sessionOpened  bool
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
				liveModel = strings.TrimSpace(opts.Model)
				if liveModel == "" {
					liveModel = strings.TrimSpace(hubCfg.DefaultModel)
				}
				if liveModel == "" {
					liveModel = strings.TrimSpace(caps.defaultModel)
				}
				liveErr, liveModelErr = runLiveInferenceProbe(testCtx, drv, sessResp, cmdCollector, liveModel)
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
		isAuth := looksLikeAuthError(err.Error())
		var detail string
		switch {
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
			Model:     strings.TrimSpace(opts.Model),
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
		m.mu.RLock()
		probe.UnavailableModels = m.snapshotUnavailableModelsLocked(adp)
		m.mu.RUnlock()
		probe, _ = m.storeProbeIfRevAndEpoch(adp, probe, startRev, startEpoch)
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
	} else if caps.defaultModel != "" {
		probe.DefaultModel = caps.defaultModel
	}

	// Live inference prompt failure after session/new succeeded.
	if opts.LivePrompt && sessionOpened && liveErr != nil {
		errDetail := sanitizeLiveTestError(liveErr)
		modelReason := classifyUnavailableModelReason(liveErr)
		if modelReason == "" && liveModelErr && liveModel != "" {
			modelReason = "模型不存在或不受支持"
		}
		if modelReason != "" && liveModel != "" {
			m.RecordUnavailableModel(adp, liveModel, modelReason)
		}
		if modelReason == "" && strings.TrimSpace(opts.Model) == "" && looksLikeAuthError(liveErr.Error()) {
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
		m.mu.RLock()
		probe.UnavailableModels = m.snapshotUnavailableModelsLocked(adp)
		m.mu.RUnlock()
		probe, _ = m.storeProbeIfRevAndEpoch(adp, probe, startRev, startEpoch)
		return probe, startRev, errors.New(errDetail)
	}

	if opts.LivePrompt && liveModel != "" {
		m.ClearUnavailableModel(adp, liveModel)
	}
	probe.LastTest = &protocol.AgentTestResult{
		OK:        true,
		At:        now,
		LatencyMs: latencyMs,
		Live:      opts.LivePrompt,
		Model:     liveModel,
	}
	probe.ProbedAt = now
	m.mu.RLock()
	probe.UnavailableModels = m.snapshotUnavailableModelsLocked(adp)
	m.mu.RUnlock()

	caps.state = protocol.AgentStateReady
	caps.hintCode = ""
	caps.detail = ""
	caps.bridgeVersion = probe.BridgeVersion
	caps.probedAt = now
	afterMainCLI, afterMainSrc, _ := m.resolveMainCLI(adp, hubCfg)
	afterCapKey, hasAfterCapKey := m.probeCacheKey(adp, hubCfg, afterMainCLI, afterMainSrc, binPath, args)
	if hasCapKey && hasAfterCapKey && afterCapKey == capKey {
		m.mu.Lock()
		m.storeCachedCapsLocked(adp, capKey, startEpoch, caps)
		m.mu.Unlock()
	}
	probe, _ = m.storeProbeIfRevAndEpoch(adp, probe, startRev, startEpoch)
	return probe, startRev, nil
}

func runLiveInferenceProbe(
	ctx context.Context,
	drv AcpAdapterDriver,
	sessResp acp.NewSessionResponse,
	collector *commandProbeClient,
	model string,
) (err error, modelRejected bool) {
	if model != "" {
		matched, resolvedID, resolvedVal := resolveConfigOptionTarget(sessResp.ConfigOptions, "model", model)
		if matched != nil || len(sessResp.ConfigOptions) == 0 {
			optCtx, optCancel := context.WithTimeout(ctx, 10*time.Second)
			_, setErr := drv.SetConfigOption(optCtx, sessResp.SessionId, resolvedID, resolvedVal)
			optCancel()
			if setErr != nil {
				return setErr, true
			}
		}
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
		return nil, false

	case pr := <-doneCh:
		if pr.err != nil {
			return pr.err, false
		}
		return nil, false

	case <-promptCtx.Done():
		cancelCtx, cancelDone := context.WithTimeout(context.Background(), 1*time.Second)
		_ = drv.Cancel(cancelCtx, sessResp.SessionId)
		cancelDone()
		return promptCtx.Err(), false
	}
}
