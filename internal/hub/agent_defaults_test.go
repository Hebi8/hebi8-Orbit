package hub_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

func dialPairedRunnerForConfig(
	t *testing.T,
	ts *httptest.Server,
	devHdrs map[string]string,
	proposedID string,
	role protocol.MachineRole,
) (string, *websocket.Conn, protocol.HubWelcomeFrame, chan protocol.RunnerConfigFrame, chan protocol.AttemptDispatchFrame) {
	t.Helper()
	codeResp := doOnbJSONReq(t, ts, http.MethodPost, "/api/pairing/codes", protocol.CreatePairingCodeRequest{
		Scope: protocol.PairingScopeRunner,
		Role:  role,
	}, devHdrs)
	var created protocol.CreatePairingCodeResponse
	if err := json.NewDecoder(codeResp.Body).Decode(&created); err != nil {
		codeResp.Body.Close()
		t.Fatal(err)
	}
	codeResp.Body.Close()

	claimResp := doOnbJSONReq(t, ts, http.MethodPost, "/api/pairing/claim", protocol.ClaimPairingRequest{
		Code:       created.Code,
		WantRunner: true,
		Machine:    &protocol.ClaimMachineInfo{ProposedID: proposedID, DisplayName: proposedID},
	}, map[string]string{"X-Orbit-Request": "1"})
	var claimed protocol.ClaimPairingResponse
	if err := json.NewDecoder(claimResp.Body).Decode(&claimed); err != nil {
		claimResp.Body.Close()
		t.Fatal(err)
	}
	claimResp.Body.Close()
	if claimResp.StatusCode != http.StatusOK {
		t.Fatalf("claim %s failed: %d", proposedID, claimResp.StatusCode)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	t.Cleanup(cancel)
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws/runner"
	conn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{
			"X-Orbit-Machine-Id": []string{claimed.MachineID},
			"Authorization":      []string{"Bearer " + claimed.RunnerToken},
		},
	})
	if err != nil {
		t.Fatalf("dial runner %s: %v", claimed.MachineID, err)
	}
	t.Cleanup(func() { _ = conn.CloseNow() })

	helloBytes, _ := json.Marshal(protocol.RunnerHelloFrame{
		Type:             protocol.RunnerMsgHello,
		ProtocolVersion:  1,
		MachineID:        claimed.MachineID,
		RunnerInstanceID: "run_" + claimed.MachineID,
		RunnerVersion:    "0.3.30",
		Capabilities:     []string{protocol.RunnerCapAgentsV1},
		Adapters:         []protocol.Adapter{protocol.AdapterClaude, protocol.AdapterCodex},
		AgentProbes: []protocol.AgentProbe{
			{Adapter: protocol.AdapterClaude, State: protocol.AgentStateReady, Enabled: true},
			{Adapter: protocol.AdapterCodex, State: protocol.AgentStateReady, Enabled: true},
		},
		Resources: map[string]protocol.ResourceState{},
	})
	if err := conn.Write(ctx, websocket.MessageText, helloBytes); err != nil {
		t.Fatal(err)
	}
	_, welcomeRaw, err := conn.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var welcome protocol.HubWelcomeFrame
	if err := json.Unmarshal(welcomeRaw, &welcome); err != nil {
		t.Fatal(err)
	}

	cfgCh := make(chan protocol.RunnerConfigFrame, 8)
	dispatchCh := make(chan protocol.AttemptDispatchFrame, 8)
	go func() {
		for {
			_, raw, rerr := conn.Read(ctx)
			if rerr != nil {
				return
			}
			var hdr protocol.RunnerFrameHeader
			if json.Unmarshal(raw, &hdr) != nil {
				continue
			}
			switch hdr.Type {
			case protocol.RunnerMsgConfig:
				var f protocol.RunnerConfigFrame
				if json.Unmarshal(raw, &f) == nil {
					cfgCh <- f
				}
			case protocol.RunnerMsgAttemptDispatch:
				var f protocol.AttemptDispatchFrame
				if json.Unmarshal(raw, &f) == nil {
					dispatchCh <- f
				}
			}
		}
	}()
	return claimed.MachineID, conn, welcome, cfgCh, dispatchCh
}

func TestGlobalAgentDefaultsInheritanceWorkerBoundaryAndCopyEnv(t *testing.T) {
	t.Parallel()
	_, ts, _, _ := newOnboardingTestServer(t, false)
	devHdrs := map[string]string{
		"X-Orbit-Dev-Token": "test-dev-token-secret",
		"X-Orbit-Request":   "1",
	}

	// Reject reserved '_' machine ID on pairing claim.
	pairResp := doOnbJSONReq(t, ts, http.MethodPost, "/api/pairing/codes", protocol.CreatePairingCodeRequest{
		Scope: protocol.PairingScopeRunner,
	}, devHdrs)
	var pairCode protocol.CreatePairingCodeResponse
	_ = json.NewDecoder(pairResp.Body).Decode(&pairCode)
	pairResp.Body.Close()

	badClaim := doOnbJSONReq(t, ts, http.MethodPost, "/api/pairing/claim", protocol.ClaimPairingRequest{
		Code:       pairCode.Code,
		WantRunner: true,
		Machine:    &protocol.ClaimMachineInfo{ProposedID: "_global"},
	}, map[string]string{"X-Orbit-Request": "1"})
	badClaim.Body.Close()
	if badClaim.StatusCode < http.StatusBadRequest {
		t.Fatalf("expected error rejecting _global machineId, got %d", badClaim.StatusCode)
	}

	fullID, fullConn, _, fullCfgCh, _ := dialPairedRunnerForConfig(t, ts, devHdrs, "full-box", protocol.MachineRoleFull)
	workerID, _, _, workerCfgCh, _ := dialPairedRunnerForConfig(t, ts, devHdrs, "worker-box", protocol.MachineRoleWorker)

	// 1. PATCH /api/agents/defaults/claude pushes effective config to ALL connected runners
	//    while enforcing the worker secret-env boundary.
	const globalSecret = "sk-ant-global-never-leak-777"
	const globalBaseURL = "https://proxy.example.com/v1"
	patchGlobal := doOnbJSONReq(t, ts, http.MethodPatch, "/api/agents/defaults/claude", map[string]any{
		"defaultModel":   "claude-opus-4-6",
		"defaultEffort":  "high",
		"systemPrompt":   "Global Claude instruction.",
		"maxLiveWorkers": 5,
		"setEnv": map[string]string{
			"ANTHROPIC_API_KEY":  globalSecret,
			"ANTHROPIC_BASE_URL": globalBaseURL,
		},
	}, devHdrs)
	patchGlobalRaw, _ := io.ReadAll(patchGlobal.Body)
	patchGlobal.Body.Close()
	if patchGlobal.StatusCode != http.StatusOK {
		t.Fatalf("PATCH /api/agents/defaults/claude failed (%d): %s", patchGlobal.StatusCode, string(patchGlobalRaw))
	}
	if strings.Contains(string(patchGlobalRaw), globalSecret) {
		t.Fatalf("PATCH global defaults leaked plaintext secret:\n%s", string(patchGlobalRaw))
	}
	var defaultsBody protocol.GlobalAgentDefaultsResponse
	if err := json.Unmarshal(patchGlobalRaw, &defaultsBody); err != nil {
		t.Fatal(err)
	}
	cd := defaultsBody.AgentDefaults[string(protocol.AdapterClaude)]
	if cd.DefaultModel != "claude-opus-4-6" || cd.DefaultEffort != "high" ||
		cd.SystemPrompt != "Global Claude instruction." || cd.MaxLiveWorkers != 5 ||
		!slices.Equal(cd.EnvKeys, []string{"ANTHROPIC_API_KEY", "ANTHROPIC_BASE_URL"}) ||
		cd.ReadableEnv["ANTHROPIC_BASE_URL"] != globalBaseURL || cd.ReadableEnv["ANTHROPIC_API_KEY"] != "" {
		t.Fatalf("unexpected global claude default view: %+v", cd)
	}

	// Verify full runner receives ALL global env vars (including secret).
	select {
	case f := <-fullCfgCh:
		cc := f.Agents[string(protocol.AdapterClaude)]
		if cc.DefaultModel != "claude-opus-4-6" || cc.DefaultEffort != "high" ||
			cc.SystemPrompt != "Global Claude instruction." ||
			cc.Env["ANTHROPIC_API_KEY"] != globalSecret || cc.Env["ANTHROPIC_BASE_URL"] != globalBaseURL {
			t.Fatalf("full runner missing inherited global config: %+v", cc)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for runner.config on full-box")
	}

	// Verify worker runner receives model/effort/prompt/readableEnv ONLY — NEVER global secret!
	select {
	case f := <-workerCfgCh:
		cc := f.Agents[string(protocol.AdapterClaude)]
		if cc.DefaultModel != "claude-opus-4-6" || cc.DefaultEffort != "high" ||
			cc.SystemPrompt != "Global Claude instruction." ||
			cc.Env["ANTHROPIC_BASE_URL"] != globalBaseURL || cc.Env["ANTHROPIC_API_KEY"] != "" {
			t.Fatalf("worker runner violated secret isolation boundary: %+v", cc)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for runner.config on worker-box")
	}

	// 2. Verify GET /api/bootstrap includes agentDefaults AND machine probes reflect inheritance metadata.
	bootResp := doOnbJSONReq(t, ts, http.MethodGet, "/api/bootstrap", nil, devHdrs)
	bootRaw, _ := io.ReadAll(bootResp.Body)
	bootResp.Body.Close()
	if strings.Contains(string(bootRaw), globalSecret) {
		t.Fatalf("bootstrap leaked secret:\n%s", string(bootRaw))
	}
	var boot protocol.BootstrapResponse
	if err := json.Unmarshal(bootRaw, &boot); err != nil {
		t.Fatal(err)
	}
	if boot.AgentDefaults[string(protocol.AdapterClaude)].DefaultEffort != "high" {
		t.Fatalf("bootstrap missing agentDefaults: %+v", boot.AgentDefaults)
	}
	findClaude := func(machines []protocol.MachineView, id string) protocol.AgentProbe {
		for _, m := range machines {
			if m.MachineID == id {
				for _, ag := range m.Agents {
					if ag.Adapter == protocol.AdapterClaude {
						return ag
					}
				}
			}
		}
		t.Fatalf("claude probe not found for %s", id)
		return protocol.AgentProbe{}
	}
	fullProbe := findClaude(boot.Machines, fullID)
	if !slices.Equal(fullProbe.InheritedFields, []string{"defaultEffort", "defaultModel", "maxLiveWorkers", "systemPrompt"}) ||
		len(fullProbe.OverriddenFields) != 0 ||
		!slices.Equal(fullProbe.InheritedEnvKeys, []string{"ANTHROPIC_API_KEY", "ANTHROPIC_BASE_URL"}) ||
		fullProbe.ReadableEnv["ANTHROPIC_BASE_URL"] != globalBaseURL {
		t.Fatalf("unexpected full-box inherited probe: %+v", fullProbe)
	}
	workerProbe := findClaude(boot.Machines, workerID)
	if !slices.Equal(workerProbe.InheritedEnvKeys, []string{"ANTHROPIC_BASE_URL"}) ||
		!slices.Equal(workerProbe.EnvKeys, []string{"ANTHROPIC_BASE_URL"}) {
		t.Fatalf("worker-box must inherit only readable env key, got envKeys=%v inherited=%v", workerProbe.EnvKeys, workerProbe.InheritedEnvKeys)
	}

	// 3. Local sparse override on full-box + explicit human CopyEnvFrom onto worker-box.
	ovResp := doOnbJSONReq(t, ts, http.MethodPatch, "/api/machines/"+fullID+"/agents/claude", map[string]any{
		"defaultModel": "claude-sonnet-4-6",
		"systemPrompt": "Full-box override prompt.",
	}, devHdrs)
	var ovBody protocol.MachineAgentActionResponse
	_ = json.NewDecoder(ovResp.Body).Decode(&ovBody)
	ovResp.Body.Close()
	if ovResp.StatusCode != http.StatusOK || ovBody.Probe == nil ||
		!slices.Equal(ovBody.Probe.OverriddenFields, []string{"defaultModel", "systemPrompt"}) ||
		!slices.Equal(ovBody.Probe.InheritedFields, []string{"defaultEffort", "maxLiveWorkers"}) {
		t.Fatalf("unexpected override/inherit split on full-box: %+v", ovBody.Probe)
	}
	var prevFullRev int64
	select {
	case f := <-fullCfgCh:
		prevFullRev = f.ConfigRev
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for full-box override runner.config")
	}

	// Clearing global systemPrompt + local systemPrompt MUST immediately clear Bootstrap systemPrompt (no stale echo).
	clearGlobal := doOnbJSONReq(t, ts, http.MethodPatch, "/api/agents/defaults/claude", map[string]any{
		"systemPrompt": "",
	}, devHdrs)
	clearGlobal.Body.Close()
	if clearGlobal.StatusCode != http.StatusOK {
		t.Fatalf("clear global systemPrompt failed: %d", clearGlobal.StatusCode)
	}
	var globalRevAfterClear int64
	select {
	case f := <-fullCfgCh:
		globalRevAfterClear = f.ConfigRev
		if globalRevAfterClear <= prevFullRev {
			t.Fatalf("expected strictly increasing ConfigRev after local->global write: prev=%d next=%d", prevFullRev, globalRevAfterClear)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for global clear runner.config on full-box")
	}
	select {
	case <-workerCfgCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for global clear runner.config on worker-box")
	}

	clearLocal := doOnbJSONReq(t, ts, http.MethodPatch, "/api/machines/"+fullID+"/agents/claude", map[string]any{
		"systemPrompt": "",
	}, devHdrs)
	clearLocal.Body.Close()
	if clearLocal.StatusCode != http.StatusOK {
		t.Fatalf("clear local systemPrompt failed: %d", clearLocal.StatusCode)
	}
	var latestFullRev int64
	select {
	case f := <-fullCfgCh:
		latestFullRev = f.ConfigRev
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for local clear runner.config on full-box")
	}

	// Stale runner.agents_report with old configRev (< effective rev) MUST be rejected and MUST NOT overwrite ready with disabled.
	staleRep, _ := json.Marshal(protocol.RunnerAgentsReportFrame{
		Type:      protocol.RunnerMsgAgentsReport,
		MachineID: fullID,
		ConfigRev: prevFullRev,
		Agents: []protocol.AgentProbe{
			{Adapter: protocol.AdapterClaude, State: protocol.AgentStateDisabled, Enabled: false, SystemPrompt: "stale-prompt"},
		},
	})
	if err := fullConn.Write(context.Background(), websocket.MessageText, staleRep); err != nil {
		t.Fatal(err)
	}
	time.Sleep(120 * time.Millisecond)

	bootAfterClear := doOnbJSONReq(t, ts, http.MethodGet, "/api/bootstrap", nil, devHdrs)
	var bootCleared protocol.BootstrapResponse
	_ = json.NewDecoder(bootAfterClear.Body).Decode(&bootCleared)
	bootAfterClear.Body.Close()
	clearedProbe := findClaude(bootCleared.Machines, fullID)
	if clearedProbe.SystemPrompt != "" {
		t.Fatalf("expected cleared systemPrompt to be empty in bootstrap, got %q", clearedProbe.SystemPrompt)
	}
	if clearedProbe.State != protocol.AgentStateReady || !clearedProbe.Enabled {
		t.Fatalf("stale agents_report regressed state from ready to %+v", clearedProbe)
	}

	// Online role downgrade (full -> worker) MUST immediately push a higher-rev RunnerConfigFrame stripping inherited _global secrets.
	roleDown := doOnbJSONReq(t, ts, http.MethodPatch, "/api/machines/"+fullID, map[string]any{
		"role": protocol.MachineRoleWorker,
	}, devHdrs)
	roleDown.Body.Close()
	if roleDown.StatusCode != http.StatusOK {
		t.Fatalf("downgrade full-box to worker failed: %d", roleDown.StatusCode)
	}
	select {
	case f := <-fullCfgCh:
		if f.ConfigRev <= latestFullRev {
			t.Fatalf("expected bumped ConfigRev on role downgrade: prev=%d got=%d", latestFullRev, f.ConfigRev)
		}
		cc := f.Agents[string(protocol.AdapterClaude)]
		if cc.Env["ANTHROPIC_API_KEY"] != "" || cc.Env["ANTHROPIC_BASE_URL"] != globalBaseURL {
			t.Fatalf("role downgrade must revoke inherited global secret while keeping readable URL: %+v", cc.Env)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for revocation runner.config after full->worker role downgrade")
	}

	// Explicit human CopyEnvFrom="_global" onto worker-box stores locally and delivers plaintext to worker runner.
	copyResp := doOnbJSONReq(t, ts, http.MethodPatch, "/api/machines/"+workerID+"/agents/claude", map[string]any{
		"copyEnvFrom": protocol.GlobalAgentSettingsScope,
		"copyEnvKeys": []string{"ANTHROPIC_API_KEY"},
	}, devHdrs)
	copyRaw, _ := io.ReadAll(copyResp.Body)
	copyResp.Body.Close()
	if copyResp.StatusCode != http.StatusOK || strings.Contains(string(copyRaw), globalSecret) {
		t.Fatalf("explicit copyEnvFrom failed or leaked secret (%d): %s", copyResp.StatusCode, string(copyRaw))
	}
	select {
	case f := <-workerCfgCh:
		if f.Agents[string(protocol.AdapterClaude)].Env["ANTHROPIC_API_KEY"] != globalSecret {
			t.Fatalf("worker runner did not receive explicitly copied secret: %+v", f.Agents[string(protocol.AdapterClaude)])
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for copied runner.config on worker-box")
	}

	// 4. Reconnecting worker receives effective config on hub.welcome (without re-inheriting anything unauthorized).
	_, _, welcome2, _, _ := dialPairedRunnerForConfig(t, ts, devHdrs, "worker-fresh", protocol.MachineRoleWorker)
	if welcome2.Config == nil {
		t.Fatal("expected hub.welcome Config populated from global defaults")
	}
	wc := welcome2.Config.Agents[string(protocol.AdapterClaude)]
	if wc.DefaultModel != "claude-opus-4-6" || wc.Env["ANTHROPIC_BASE_URL"] != globalBaseURL || wc.Env["ANTHROPIC_API_KEY"] != "" {
		t.Fatalf("fresh worker hub.welcome violated secret isolation: %+v", wc)
	}
}

func TestTaskCreationDefaultPrecedenceAndAgentSystemPromptDispatch(t *testing.T) {
	t.Parallel()
	_, ts, _, _ := newOnboardingTestServer(t, false)
	devHdrs := map[string]string{
		"X-Orbit-Dev-Token": "test-dev-token-secret",
		"X-Orbit-Request":   "1",
	}

	// Pair and connect a full runner advertising codex ready so dispatch succeeds cleanly.
	machineID, _, _, _, dispatched := dialPairedRunnerForConfig(t, ts, devHdrs, "dispatch-box", protocol.MachineRoleFull)

	// Seed global defaults for codex.
	r1 := doOnbJSONReq(t, ts, http.MethodPatch, "/api/agents/defaults/codex", map[string]any{
		"defaultModel":  "gpt-global",
		"defaultEffort": "high",
		"systemPrompt":  "Global Codex style rule.",
	}, devHdrs)
	r1.Body.Close()
	if r1.StatusCode != http.StatusOK {
		t.Fatalf("patch global codex failed: %d", r1.StatusCode)
	}

	// Task 1: inherits global defaultModel, defaultEffort, and global systemPrompt.
	t1Resp := doOnbJSONReq(t, ts, http.MethodPost, "/api/projects/"+protocol.ScratchProjectID+"/tasks", protocol.CreateTaskRequest{
		Title:     "Global default task",
		Goal:      "test global defaults",
		MachineID: machineID,
		Adapter:   protocol.AdapterCodex,
	}, devHdrs)
	t1Raw, _ := io.ReadAll(t1Resp.Body)
	t1Resp.Body.Close()
	if t1Resp.StatusCode != http.StatusCreated {
		t.Fatalf("create task 1 failed (%d): %s", t1Resp.StatusCode, string(t1Raw))
	}
	select {
	case d1 := <-dispatched:
		if d1.DesiredConfig["model"] != "gpt-global" || d1.DesiredConfig["thought_level"] != "high" {
			t.Fatalf("expected global model/effort defaults, got %+v", d1.DesiredConfig)
		}
		if !strings.Contains(d1.SystemPromptAppend, "Global Codex style rule.") {
			t.Fatalf("expected global agent system prompt in dispatch, got:\n%s", d1.SystemPromptAppend)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for task 1 dispatch")
	}

	// Override defaultEffort & systemPrompt locally on dispatch-box, keep defaultModel inherited from global.
	r2 := doOnbJSONReq(t, ts, http.MethodPatch, "/api/machines/"+machineID+"/agents/codex", map[string]any{
		"defaultEffort": "xhigh",
		"systemPrompt":  "Local dispatch-box Codex rule.",
	}, devHdrs)
	r2.Body.Close()
	if r2.StatusCode != http.StatusOK {
		t.Fatalf("patch local codex failed: %d", r2.StatusCode)
	}

	// Task 2: machine-local override beats global, and explicit request model beats both.
	t2Resp := doOnbJSONReq(t, ts, http.MethodPost, "/api/projects/"+protocol.ScratchProjectID+"/tasks", protocol.CreateTaskRequest{
		Title:     "Local override task",
		Goal:      "test local override",
		MachineID: machineID,
		Adapter:   protocol.AdapterCodex,
		Config:    map[string]string{"model": "gpt-explicit"},
	}, devHdrs)
	t2Raw, _ := io.ReadAll(t2Resp.Body)
	t2Resp.Body.Close()
	if t2Resp.StatusCode != http.StatusCreated {
		t.Fatalf("create task 2 failed (%d): %s", t2Resp.StatusCode, string(t2Raw))
	}
	select {
	case d2 := <-dispatched:
		if d2.DesiredConfig["model"] != "gpt-explicit" || d2.DesiredConfig["thought_level"] != "xhigh" {
			t.Fatalf("expected explicit model + local effort override, got %+v", d2.DesiredConfig)
		}
		if !strings.Contains(d2.SystemPromptAppend, "Local dispatch-box Codex rule.") ||
			strings.Contains(d2.SystemPromptAppend, "Global Codex style rule.") {
			t.Fatalf("expected local agent system prompt to override global, got:\n%s", d2.SystemPromptAppend)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for task 2 dispatch")
	}
}
