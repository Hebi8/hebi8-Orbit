package hub_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

func TestHubAgentAuthLogoutAndOutputTailSanitization(t *testing.T) {
	t.Parallel()
	_, ts, st, runnerToken := newAgentAuthTestHub(t)
	devHdrs := map[string]string{
		"X-Orbit-Dev-Token": "test-dev-token-secret",
		"X-Orbit-Request":   "1",
	}

	runnerConn, _ := connectMockRunnerWS(t, ts, "primary-box", runnerToken, []string{
		protocol.RunnerCapAgentsV1,
		protocol.RunnerCapAgentAuthV1,
		protocol.RunnerCapAgentAuthV2,
	})
	wsMsgs, closeWS := openTestClientWS(t, ts, devHdrs)
	defer closeWS()

	// 1. Reject providerId on non-Pi adapter and reject non-human callers.
	badProviderResp := doOnbJSONReq(t, ts, http.MethodPost, "/api/machines/primary-box/agents/codex/auth/logout", protocol.LogoutAgentAuthRequest{
		ProviderID: "minimax",
	}, devHdrs)
	badProviderResp.Body.Close()
	if badProviderResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for providerId on codex logout, got %d", badProviderResp.StatusCode)
	}
	nonHumanHdrs := map[string]string{
		"X-Orbit-Dev-Token":      "test-dev-token-secret",
		"X-Orbit-Request":        "1",
		"X-Orbit-Delegate-Token": "agent-delegate",
	}
	forbidResp := doOnbJSONReq(t, ts, http.MethodPost, "/api/machines/primary-box/agents/pi/auth/logout", protocol.LogoutAgentAuthRequest{
		ProviderID: "minimax",
	}, nonHumanHdrs)
	forbidResp.Body.Close()
	if forbidResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for delegate logout attempt, got %d", forbidResp.StatusCode)
	}

	// 2. Serve agent_auth_logout RPC on mock runner for Pi single-provider logout.
	rpcDone := make(chan struct{})
	go func() {
		defer close(rpcDone)
		_, raw, err := runnerConn.Read(context.Background())
		if err != nil {
			return
		}
		var req protocol.RunnerRPCFrame
		if json.Unmarshal(raw, &req) != nil || req.Op != protocol.RunnerRPCAgentAuthLogout {
			return
		}
		if req.Args["adapter"] != string(protocol.AdapterPi) || req.Args["providerId"] != "minimax" {
			return
		}
		updatedProbe := protocol.AgentProbe{
			Adapter: protocol.AdapterPi,
			State:   protocol.AgentStateReady,
			Enabled: true,
			AuthProviders: []protocol.AgentAuthProviderStatus{
				{ProviderID: "minimax-cn", Name: "MiniMax CN", Kind: "api_key", Label: "API Key", Removable: true},
			},
		}
		res := protocol.RunnerRPCResultFrame{
			Type:      protocol.RunnerMsgRPCResult,
			RequestID: req.RequestID,
			OK:        true,
			Data: map[string]any{
				"cleared": []string{"minimax"},
				"probe":   updatedProbe,
				"agents":  []protocol.AgentProbe{updatedProbe},
			},
		}
		b, _ := json.Marshal(res)
		_ = runnerConn.Write(context.Background(), websocket.MessageText, b)
	}()

	logoutResp := doOnbJSONReq(t, ts, http.MethodPost, "/api/machines/primary-box/agents/pi/auth/logout", protocol.LogoutAgentAuthRequest{
		ProviderID: "minimax",
	}, devHdrs)
	rawLogout, _ := io.ReadAll(logoutResp.Body)
	logoutResp.Body.Close()
	if logoutResp.StatusCode != http.StatusOK {
		t.Fatalf("pi logout failed (%d): %s", logoutResp.StatusCode, string(rawLogout))
	}
	var logoutBody protocol.LogoutAgentAuthResponse
	if err := json.Unmarshal(rawLogout, &logoutBody); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(logoutBody.Cleared, []string{"minimax"}) || logoutBody.Probe == nil || len(logoutBody.Probe.AuthProviders) != 1 || logoutBody.Probe.AuthProviders[0].ProviderID != "minimax-cn" {
		t.Fatalf("unexpected logout response: %+v", logoutBody)
	}
	<-rpcDone

	// 3. Push runner.agent_auth_update with unsanitized OutputTail -> Hub re-sanitizes, emits on WS, never persists in SQLite.
	updBytes, _ := json.Marshal(protocol.RunnerAgentAuthUpdateFrame{
		Type:      protocol.RunnerMsgAgentAuthUpdate,
		MachineID: "primary-box",
		Session: protocol.AgentAuthSessionView{
			SessionID: "auth_tail_01",
			MachineID: "primary-box",
			Adapter:   protocol.AdapterCodex,
			Status:    protocol.AgentAuthError,
			Version:   2,
			ErrorCode: "auth_process_failed",
			OutputTail: "\x1b[31mDevice code: ABCD-12345\x1b[0m\n" +
				"Authorization: Bearer top_secret_jwt_9999\n" +
				"{\"apiKey\":\"dummy12345678\"} MINIMAX_API_KEY=dummy888888\n" +
				"Callback antigravity://oauth-callback?code=cb_secret_4444&state=s1\n" +
				"Callback https://auth.openai.com/codex/device?code=secret_cb_12345&state=abc\n" +
				"api_key=sk-live-secret-99999999",
			UpdatedAt: time.Now().UnixMilli(),
		},
	})
	if err := runnerConn.Write(context.Background(), websocket.MessageText, updBytes); err != nil {
		t.Fatal(err)
	}

	var gotView protocol.AgentAuthSessionView
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	for {
		select {
		case msg := <-wsMsgs:
			if msg.Type == protocol.WSMessageAgentAuth && msg.AgentAuth != nil && msg.AgentAuth.SessionID == "auth_tail_01" {
				gotView = *msg.AgentAuth
				goto checkedWS
			}
		case <-timer.C:
			t.Fatal("timed out waiting for sanitized agent_auth WS frame")
		}
	}
checkedWS:
	if !strings.Contains(gotView.OutputTail, "ABCD-12345") || !strings.Contains(gotView.OutputTail, "https://auth.openai.com/codex/device") || !strings.Contains(gotView.OutputTail, "antigravity://oauth-callback") {
		t.Fatalf("expected device code and base URLs preserved in OutputTail, got %q", gotView.OutputTail)
	}
	for _, secret := range []string{"top_secret_jwt_9999", "dummy12345678", "dummy888888", "cb_secret_4444", "secret_cb_12345", "state=abc", "sk-live-secret-99999999", "\x1b["} {
		if strings.Contains(gotView.OutputTail, secret) {
			t.Fatalf("secret %q leaked into Hub OutputTail: %q", secret, gotView.OutputTail)
		}
	}
	maxSeq, _ := st.MaxEventSeq(context.Background())
	events, _ := st.ListEventsPage(context.Background(), 0, maxSeq, 200)
	for _, ev := range events {
		if ev.Kind == protocol.EventAgentAuthUpdated && ev.Payload["sessionId"] == "auth_tail_01" {
			if _, exists := ev.Payload["outputTail"]; exists {
				t.Fatalf("SQLite agent.auth_updated must not persist outputTail: %+v", ev.Payload)
			}
		}
	}
}

func TestHubAgentTestLivePromptAndDisableEnforcement(t *testing.T) {
	t.Parallel()
	_, ts, _, runnerToken := newAgentAuthTestHub(t)
	devHdrs := map[string]string{
		"X-Orbit-Dev-Token": "test-dev-token-secret",
		"X-Orbit-Request":   "1",
	}

	runnerConn, _ := connectMockRunnerWS(t, ts, "primary-box", runnerToken, []string{
		protocol.RunnerCapAgentsV1,
		protocol.RunnerCapAgentAuthV1,
	})

	// 1. POST /test forwards livePrompt=true and model to Runner test_agent RPC.
	testDone := make(chan struct{})
	go func() {
		defer close(testDone)
		_, raw, err := runnerConn.Read(context.Background())
		if err != nil {
			return
		}
		var req protocol.RunnerRPCFrame
		if json.Unmarshal(raw, &req) != nil || req.Op != "test_agent" {
			return
		}
		live, _ := req.Args["livePrompt"].(bool)
		model, _ := req.Args["model"].(string)
		if !live || model != "minimax-cn/MiniMax-M2" {
			return
		}
		probe := protocol.AgentProbe{
			Adapter:           protocol.AdapterPi,
			State:             protocol.AgentStateReady,
			Enabled:           true,
			UnavailableModels: map[string]string{"claude-opus-5-6[1m]": "当前账号无权使用此模型"},
			LastTest: &protocol.AgentTestResult{
				OK:        true,
				At:        time.Now().UnixMilli(),
				LatencyMs: 320,
				Live:      true,
				Model:     model,
			},
		}
		res := protocol.RunnerRPCResultFrame{
			Type:      protocol.RunnerMsgRPCResult,
			RequestID: req.RequestID,
			OK:        true,
			Data:      map[string]any{"probe": probe, "agents": []protocol.AgentProbe{probe}},
		}
		b, _ := json.Marshal(res)
		_ = runnerConn.Write(context.Background(), websocket.MessageText, b)
	}()

	testResp := doOnbJSONReq(t, ts, http.MethodPost, "/api/machines/primary-box/agents/pi/test", protocol.TestMachineAgentRequest{
		LivePrompt: true,
		Model:      "minimax-cn/MiniMax-M2",
	}, devHdrs)
	rawTest, _ := io.ReadAll(testResp.Body)
	testResp.Body.Close()
	if testResp.StatusCode != http.StatusOK {
		t.Fatalf("live test failed (%d): %s", testResp.StatusCode, string(rawTest))
	}
	var testBody protocol.MachineAgentActionResponse
	if err := json.Unmarshal(rawTest, &testBody); err != nil {
		t.Fatal(err)
	}
	if testBody.Probe == nil || testBody.Probe.LastTest == nil || !testBody.Probe.LastTest.Live || testBody.Probe.LastTest.Model != "minimax-cn/MiniMax-M2" || testBody.Probe.UnavailableModels["claude-opus-5-6[1m]"] == "" {
		t.Fatalf("unexpected live test response: %+v", testBody.Probe)
	}
	<-testDone

	// 2. Disabling codex via PATCH immediately blocks new task dispatch BEFORE runner sends a new agents_report.
	fullID, _, _, _, _ := dialPairedRunnerForConfig(t, ts, devHdrs, "disable-race-box", protocol.MachineRoleFull)
	patchDisable := doOnbJSONReq(t, ts, http.MethodPatch, "/api/machines/"+fullID+"/agents/codex", map[string]any{
		"enabled": false,
	}, devHdrs)
	patchDisable.Body.Close()
	if patchDisable.StatusCode != http.StatusOK {
		t.Fatalf("disable codex failed: %d", patchDisable.StatusCode)
	}

	// Runner has NOT sent a new agents_report yet (its ReportedAdapters still includes codex),
	// yet task creation targeting codex MUST be rejected immediately.
	createResp := doOnbJSONReq(t, ts, http.MethodPost, "/api/projects/"+protocol.ScratchProjectID+"/tasks", protocol.CreateTaskRequest{
		Title:     "Should block disabled codex",
		Goal:      "attempt disabled adapter",
		MachineID: fullID,
		Adapter:   protocol.AdapterCodex,
	}, devHdrs)
	rawCreate, _ := io.ReadAll(createResp.Body)
	createResp.Body.Close()
	if createResp.StatusCode != http.StatusBadRequest || !strings.Contains(string(rawCreate), "ERR_ADAPTER_UNSUPPORTED") {
		t.Fatalf("expected disabled codex rejected with 400 ERR_ADAPTER_UNSUPPORTED, got %d: %s", createResp.StatusCode, string(rawCreate))
	}
}

func TestHubClearAgentDefaultsNoEchoAndFollowupAdapterSwitch(t *testing.T) {
	t.Parallel()
	_, ts, _, _ := newOnboardingTestServer(t, false)
	devHdrs := map[string]string{
		"X-Orbit-Dev-Token": "test-dev-token-secret",
		"X-Orbit-Request":   "1",
	}

	machineID, conn, _, _, dispatched := dialPairedRunnerForConfig(t, ts, devHdrs, "defaults-clear-box", protocol.MachineRoleFull)

	// 1. Configure defaults on codex & claude, and simulate runner echoing codex defaults into AgentProbe.
	p1 := doOnbJSONReq(t, ts, http.MethodPatch, "/api/machines/"+machineID+"/agents/codex", map[string]any{
		"defaultModel":  "gpt-5.4",
		"defaultEffort": "xhigh",
	}, devHdrs)
	p1.Body.Close()
	if p1.StatusCode != http.StatusOK {
		t.Fatalf("set local codex defaults failed: %d", p1.StatusCode)
	}
	p2 := doOnbJSONReq(t, ts, http.MethodPatch, "/api/agents/defaults/claude", map[string]any{
		"defaultModel":  "claude-sonnet-4-6",
		"defaultEffort": "high",
	}, devHdrs)
	p2.Body.Close()
	if p2.StatusCode != http.StatusOK {
		t.Fatalf("set global claude defaults failed: %d", p2.StatusCode)
	}

	repBytes, _ := json.Marshal(protocol.RunnerAgentsReportFrame{
		Type:      protocol.RunnerMsgAgentsReport,
		MachineID: machineID,
		ConfigRev: 100,
		Agents: []protocol.AgentProbe{
			{Adapter: protocol.AdapterCodex, State: protocol.AgentStateReady, Enabled: true, DefaultModel: "gpt-5.4", DefaultEffort: "xhigh"},
			{Adapter: protocol.AdapterClaude, State: protocol.AgentStateReady, Enabled: true, DefaultModel: "claude-sonnet-4-6", DefaultEffort: "high"},
		},
	})
	if err := conn.Write(context.Background(), websocket.MessageText, repBytes); err != nil {
		t.Fatal(err)
	}
	time.Sleep(80 * time.Millisecond)

	// 2. Explicitly clear codex defaultModel & defaultEffort -> immediate response AND bootstrap MUST NOT echo old values!
	clearResp := doOnbJSONReq(t, ts, http.MethodPatch, "/api/machines/"+machineID+"/agents/codex", map[string]any{
		"defaultModel":  "",
		"defaultEffort": "",
	}, devHdrs)
	var clearBody protocol.MachineAgentActionResponse
	_ = json.NewDecoder(clearResp.Body).Decode(&clearBody)
	clearResp.Body.Close()
	if clearResp.StatusCode != http.StatusOK || clearBody.Probe == nil {
		t.Fatalf("clear local codex defaults failed (%d): %+v", clearResp.StatusCode, clearBody)
	}
	if clearBody.Probe.DefaultModel != "" || clearBody.Probe.DefaultEffort != "" {
		t.Fatalf("expected cleared defaults to be empty in PATCH response, got model=%q effort=%q", clearBody.Probe.DefaultModel, clearBody.Probe.DefaultEffort)
	}

	bootResp := doOnbJSONReq(t, ts, http.MethodGet, "/api/bootstrap", nil, devHdrs)
	var boot protocol.BootstrapResponse
	_ = json.NewDecoder(bootResp.Body).Decode(&boot)
	bootResp.Body.Close()
	for _, m := range boot.Machines {
		if m.MachineID == machineID {
			for _, ag := range m.Agents {
				if ag.Adapter == protocol.AdapterCodex && (ag.DefaultModel != "" || ag.DefaultEffort != "") {
					t.Fatalf("expected cleared codex defaults to stay empty in bootstrap, got %+v", ag)
				}
			}
		}
	}

	// 3. Create task on codex, then switch adapter to claude via followup without specifying model/effort
	//    -> merges claude's effective defaultModel & defaultEffort!
	createResp := doOnbJSONReq(t, ts, http.MethodPost, "/api/projects/"+protocol.ScratchProjectID+"/tasks", protocol.CreateTaskRequest{
		Title:     "Switch adapter followup test",
		Goal:      "start on codex",
		MachineID: machineID,
		Adapter:   protocol.AdapterCodex,
		Config:    map[string]string{"model": "gpt-5.4", "thought_level": "medium"},
	}, devHdrs)
	var created protocol.CreateTaskResponse
	_ = json.NewDecoder(createResp.Body).Decode(&created)
	createResp.Body.Close()
	if createResp.StatusCode != http.StatusCreated {
		t.Fatalf("create task failed: %d", createResp.StatusCode)
	}
	select {
	case d1 := <-dispatched:
		if d1.Adapter != protocol.AdapterCodex {
			t.Fatalf("expected initial codex dispatch, got %s", d1.Adapter)
		}
		// Finish initial attempt so followup dispatches immediately.
		cancelResp := doOnbJSONReq(t, ts, http.MethodPost, "/api/tasks/"+created.Task.TaskID+"/cancel", protocol.CancelTaskRequest{Reason: "done"}, devHdrs)
		cancelResp.Body.Close()
		// Emit final attempt_cancelled outbox so task becomes idle.
		batch, _ := json.Marshal(protocol.AttemptOutboxBatchFrame{
			Type:       protocol.RunnerMsgOutboxBatch,
			AttemptID:  d1.AttemptID,
			LeaseToken: d1.LeaseToken,
			Items: []protocol.OutboxItem{{
				OutboxSeq: 1,
				EventID:   "evt_cancel_done_1",
				FrameType: protocol.OutboxFrameState,
				Payload:   map[string]any{"state": string(protocol.AttemptCancelled)},
				TS:        time.Now().UnixMilli(),
			}},
		})
		if err := conn.Write(context.Background(), websocket.MessageText, batch); err != nil {
			t.Fatal(err)
		}
		time.Sleep(100 * time.Millisecond)
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for initial codex dispatch")
	}

	fuResp := doOnbJSONReq(t, ts, http.MethodPost, "/api/tasks/"+created.Task.TaskID+"/followup", protocol.FollowupTaskRequest{
		Message: "continue with claude defaults",
		Adapter: protocol.AdapterClaude,
	}, devHdrs)
	rawFU, _ := io.ReadAll(fuResp.Body)
	fuResp.Body.Close()
	if fuResp.StatusCode != http.StatusCreated && fuResp.StatusCode != http.StatusAccepted {
		t.Fatalf("followup adapter switch failed (%d): %s", fuResp.StatusCode, string(rawFU))
	}
	select {
	case d2 := <-dispatched:
		if d2.Adapter != protocol.AdapterClaude {
			t.Fatalf("expected claude dispatch, got %s", d2.Adapter)
		}
		if d2.DesiredConfig["model"] != "claude-sonnet-4-6" || d2.DesiredConfig["thought_level"] != "high" {
			t.Fatalf("expected claude effective defaults merged on adapter switch, got %+v", d2.DesiredConfig)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for switched claude followup dispatch")
	}

	// 4. Clearing global claude defaults immediately clears bootstrap projection without overwriting cached probes.
	clearGlobal := doOnbJSONReq(t, ts, http.MethodPatch, "/api/agents/defaults/claude", map[string]any{
		"defaultModel":  "",
		"defaultEffort": "",
	}, devHdrs)
	clearGlobal.Body.Close()
	if clearGlobal.StatusCode != http.StatusOK {
		t.Fatalf("clear global claude defaults failed: %d", clearGlobal.StatusCode)
	}
	bootAfterGlobalResp := doOnbJSONReq(t, ts, http.MethodGet, "/api/bootstrap", nil, devHdrs)
	var bootAfterGlobal protocol.BootstrapResponse
	_ = json.NewDecoder(bootAfterGlobalResp.Body).Decode(&bootAfterGlobal)
	bootAfterGlobalResp.Body.Close()
	for _, m := range bootAfterGlobal.Machines {
		if m.MachineID == machineID {
			for _, ag := range m.Agents {
				if ag.Adapter == protocol.AdapterClaude && (ag.DefaultModel != "" || ag.DefaultEffort != "") {
					t.Fatalf("expected cleared global claude defaults to project empty in bootstrap, got %+v", ag)
				}
			}
		}
	}
}
