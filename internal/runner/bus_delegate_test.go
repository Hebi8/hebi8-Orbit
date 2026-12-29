package runner_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	acp "github.com/coder/acp-go-sdk"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/runner"
)

type busDelegateHarness struct {
	t          *testing.T
	tmp        string
	outboxPath string
	r          *runner.Runner
	tok        string
	client     *http.Client
}

func startBusDelegateHarness(t *testing.T, handler http.HandlerFunc, dispatch protocol.AttemptDispatchFrame) *busDelegateHarness {
	t.Helper()
	ctx := context.Background()
	tmp := t.TempDir()

	hubSrv := httptest.NewServer(handler)
	t.Cleanup(hubSrv.Close)

	fakeOrbitBin := filepath.Join(tmp, "h8o")
	if err := os.WriteFile(fakeOrbitBin, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	promptStarted := make(chan struct{})
	releasePrompt := make(chan struct{})
	drv := NewFakeAcpDriver()
	drv.OnPrompt = func(pctx context.Context, d *FakeAcpDriver, sid acp.SessionId, promptText string) (acp.PromptResponse, error) {
		close(promptStarted)
		<-releasePrompt
		return acp.PromptResponse{StopReason: acp.StopReasonEndTurn}, nil
	}

	sockDir, err := os.MkdirTemp("", "h8orun*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sockPath := filepath.Join(sockDir, "r.sock")
	outboxPath := filepath.Join(tmp, "outbox.db")
	r, err := runner.New(ctx, runner.Config{
		MachineID:    "hub-node",
		HubHTTPURL:   hubSrv.URL,
		BearerToken:  "runner-tok-bus",
		DataDir:      tmp,
		OutboxDBPath: outboxPath,
		SocketPath:   sockPath,
		OrbitBinPath: fakeOrbitBin,
		Driver:       drv,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		close(releasePrompt)
		_ = r.Close(context.Background())
	})

	r.HandleDispatch(dispatch)
	select {
	case <-promptStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for prompt to start")
	}

	client := &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "unix", sockPath)
			},
		},
	}
	return &busDelegateHarness{
		t:          t,
		tmp:        tmp,
		outboxPath: outboxPath,
		r:          r,
		tok:        r.DelegateTokenForSession(dispatch.WBSessionID),
		client:     client,
	}
}

func (h *busDelegateHarness) post(action, body string) (int, map[string]any) {
	h.t.Helper()
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, "http://orbit-runner/delegate/"+action, strings.NewReader(body))
	req.Header.Set("X-Orbit-Delegate-Token", h.tok)
	resp, err := h.client.Do(req)
	if err != nil {
		h.t.Fatalf("POST /delegate/%s failed: %v", action, err)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func TestRunner_BusDelegateSocketPlanGuardAndAntiSpoofing(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var capturedPath string
	var capturedBody map[string]any

	h := startBusDelegateHarness(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		capturedPath = r.URL.Path
		capturedBody = map[string]any{}
		_ = json.NewDecoder(r.Body).Decode(&capturedBody)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "path": r.URL.Path})
	}, protocol.AttemptDispatchFrame{
		AttemptID:     "att_plan_1",
		TaskID:        "tsk_plan_1",
		ProjectID:     protocol.ScratchProjectID,
		LeaseToken:    "lease_plan_1",
		Adapter:       protocol.AdapterAgy,
		WBSessionID:   "ses_plan_1",
		DesiredConfig: map[string]string{"mode": "plan"},
		Prompt:        "plan only",
	})
	postSock := func(action, body string) int {
		st, _ := h.post(action, body)
		return st
	}

	// Anti-spoofing: callerTaskId/callerAttemptId supplied by caller MUST return 400.
	if st := postSock("bus-read", `{"callerTaskId":"tsk_VICTIM","limit":5}`); st != http.StatusBadRequest {
		t.Fatalf("expected 400 on spoofed callerTaskId, got %d", st)
	}
	if st := postSock("bus-read", `{"limit":5,"LIMIT":10}`); st != http.StatusBadRequest {
		t.Fatalf("expected 400 on duplicate key, got %d", st)
	}

	// Plan mode allows direct self/upward bus-say targets (normalizing reserved target case/whitespace
	// so Hub receives canonical "user"/"@parent"/"@root") while blocking cross-session/fanout targets and write ops.
	for _, tc := range []struct {
		name   string
		body   string
		wantTo string
	}{
		{"user", `{"to":"user","body":"hello"}`, "user"},
		{"user_case_trim_end", `{"to":" USER ","body":"hello","end":true}`, "user"},
		{"parent_case_trim", `{"to":" @PARENT ","body":"status update"}`, "@parent"},
		{"root_case_trim", `{"to":" @ROOT ","body":"urgent question"}`, "@root"},
	} {
		if st := postSock("bus-say", tc.body); st != http.StatusOK {
			t.Fatalf("expected 200 for bus-say(%s) in plan mode, got %d", tc.name, st)
		}
		mu.Lock()
		if capturedPath != "/api/runner/delegate/bus-say" ||
			capturedBody["callerTaskId"] != "tsk_plan_1" ||
			capturedBody["callerAttemptId"] != "att_plan_1" ||
			capturedBody["to"] != tc.wantTo {
			t.Fatalf("unexpected forwarded bus-say(%s): path=%q body=%+v (want to=%q)", tc.name, capturedPath, capturedBody, tc.wantTo)
		}
		mu.Unlock()
	}
	for _, tc := range []struct {
		name string
		body string
	}{
		{"cross_task", `{"to":"tsk_other","body":"ping"}`},
		{"fanout_all", `{"to":"@all","body":"broadcast"}`},
		{"fanout_alls", `{"to":"@alls","body":"broadcast"}`},
		{"fanout_proj", `{"to":"@proj:demo","body":"broadcast"}`},
		{"fanout_tag", `{"to":"@tag:ops","body":"broadcast"}`},
	} {
		if st := postSock("bus-say", tc.body); st != http.StatusForbidden {
			t.Fatalf("expected 403 for bus-say(%s) in plan mode, got %d", tc.name, st)
		}
	}
	if st := postSock("spawn", `{"goal":"do work"}`); st != http.StatusForbidden {
		t.Fatalf("expected 403 for spawn in plan mode, got %d", st)
	}
	if st := postSock("cancel", `{"childTaskId":"tsk_c1"}`); st != http.StatusForbidden {
		t.Fatalf("expected 403 for cancel in plan mode, got %d", st)
	}
	if st := postSock("bus-subscribe", `{"action":"subscribe","topic_id":"webhook:ci"}`); st != http.StatusForbidden {
		t.Fatalf("expected 403 for bus-subscribe(subscribe) in plan mode, got %d", st)
	}
	if st := postSock("bus-subscribe", `{"action":"add_github","repo":"example-org/orbit-app","events":["workflow_runs"]}`); st != http.StatusForbidden {
		t.Fatalf("expected 403 for bus-subscribe(add_github) in plan mode, got %d", st)
	}
	if st := postSock("bus-schedule", `{"action":"create","rule_kind":"once","delay_sec":10,"body":"hi"}`); st != http.StatusForbidden {
		t.Fatalf("expected 403 for bus-schedule(create) in plan mode, got %d", st)
	}

	// Plan mode allows read-only bus operations and injects authoritative callerTaskId/callerAttemptId.
	for _, tc := range []struct {
		action   string
		body     string
		wantPath string
	}{
		{"bus-read", `{"limit":10,"defer_ack":true}`, "/api/runner/delegate/bus-read"},
		{"bus-read", `{"ack":[{"attempt_id":"att_plan_1","msg_id":"m","body_sha256":"body"}]}`, "/api/runner/delegate/bus-read"},
		{"bus-news", `{"topic_id":"webhook:ci","peek":true}`, "/api/runner/delegate/bus-news"},
		{"bus-hook-check", `{"peek":true}`, "/api/runner/delegate/bus-hook-check"},
		{"bus-subscribe", `{"action":"list"}`, "/api/runner/delegate/bus-subscribe"},
		{"bus-schedule", `{"action":"list"}`, "/api/runner/delegate/bus-schedule"},
	} {
		if st := postSock(tc.action, tc.body); st != http.StatusOK {
			t.Fatalf("expected 200 for %s in plan mode, got %d", tc.action, st)
		}
		mu.Lock()
		if tc.action == "bus-read" && capturedBody["defer_ack"] != true && capturedBody["ack"] == nil {
			t.Error("runner omitted the read confirmation protocol")
		}
		if capturedPath != tc.wantPath || capturedBody["callerTaskId"] != "tsk_plan_1" || capturedBody["callerAttemptId"] != "att_plan_1" {
			t.Fatalf("unexpected forwarded call for %s: path=%q body=%+v", tc.action, capturedPath, capturedBody)
		}
		mu.Unlock()
	}
}

func TestRunner_BusMCPToolsAutoPermissionAndPlanGate(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	tmp := t.TempDir()

	fakeOrbitBin := filepath.Join(tmp, "h8o")
	if err := os.WriteFile(fakeOrbitBin, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	drv := NewFakeAcpDriver()
	var resultsMu sync.Mutex
	autoAllowed := map[string]bool{}
	var r *runner.Runner

	drv.OnPrompt = func(pctx context.Context, d *FakeAcpDriver, sid acp.SessionId, promptText string) (acp.PromptResponse, error) {
		srvName := r.OrbitMCPServerNameForSession(promptText)
		opts := []acp.PermissionOption{
			{OptionId: "allow_once", Name: "Allow once", Kind: acp.PermissionOptionKindAllowOnce},
			{OptionId: "reject_once", Name: "Reject once", Kind: acp.PermissionOptionKindRejectOnce},
		}
		type toolCase struct {
			key      string
			tool     string
			rawInput string
		}
		cases := []toolCase{
			{key: "bus_say", tool: "bus_say"},
			{key: "bus_say_user", tool: "bus_say", rawInput: `{"to":"user","body":"thinking out loud"}`},
			{key: "bus_say_parent", tool: "bus_say", rawInput: `{"to":"@parent","body":"need input"}`},
			{key: "bus_say_root", tool: "bus_say", rawInput: `{"to":"@root","body":"escalate"}`},
			{key: "bus_say_other", tool: "bus_say", rawInput: `{"to":"tsk_other","body":"cross session"}`},
			{key: "bus_say_all", tool: "bus_say", rawInput: `{"to":"@all","body":"fanout"}`},
			{key: "bus_read", tool: "bus_read"},
			{key: "bus_news", tool: "bus_news"},
			{key: "bus_subscribe", tool: "bus_subscribe"},
			{key: "bus_schedule", tool: "bus_schedule"},
		}
		for _, tc := range cases {
			c, cancelAsk := context.WithTimeout(pctx, 250*time.Millisecond)
			update := acp.ToolCallUpdate{
				ToolCallId: acp.ToolCallId("tc_" + promptText + "_" + tc.key),
				Name:       acp.PatchSet("mcp_" + srvName + "_" + tc.tool),
				Title:      acp.PatchSet("Run " + tc.tool),
			}
			if tc.rawInput != "" {
				update.RawInput = acp.PatchSet(json.RawMessage(tc.rawInput))
			}
			resp, _ := d.AskPermission(c, acp.RequestPermissionRequest{
				SessionId: sid,
				ToolCall:  update,
				Options:   opts,
			})
			cancelAsk()
			selected := resp.Outcome.Selected != nil && string(resp.Outcome.Selected.OptionId) == "allow_once"
			resultsMu.Lock()
			autoAllowed[promptText+":"+tc.key] = selected
			resultsMu.Unlock()
		}
		return acp.PromptResponse{StopReason: acp.StopReasonEndTurn}, nil
	}

	sockDir, err := os.MkdirTemp("", "h8orun*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	r, err = runner.New(ctx, runner.Config{
		MachineID:    "hub-node",
		DataDir:      tmp,
		SocketPath:   filepath.Join(sockDir, "p.sock"),
		OrbitBinPath: fakeOrbitBin,
		Driver:       drv,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close(context.Background()) }()

	// 1. Normal auto mode: all 5 bus_* tools auto-allow without prompting human.
	r.HandleDispatch(protocol.AttemptDispatchFrame{
		AttemptID:     "att_bus_auto",
		TaskID:        "tsk_bus_auto",
		ProjectID:     protocol.ScratchProjectID,
		LeaseToken:    "lease_bus_auto",
		Adapter:       protocol.AdapterAgy,
		WBSessionID:   "ses_bus_auto",
		DesiredConfig: map[string]string{"mode": "auto"},
		Prompt:        "ses_bus_auto",
	})
	if err := r.WaitAttemptDone(ctx, "att_bus_auto"); err != nil {
		t.Fatalf("WaitAttemptDone auto: %v", err)
	}

	// 2. Plan mode: bus_read & bus_news auto-allow; write bus_* tools do NOT auto-allow.
	r.HandleDispatch(protocol.AttemptDispatchFrame{
		AttemptID:     "att_bus_plan",
		TaskID:        "tsk_bus_plan",
		ProjectID:     protocol.ScratchProjectID,
		LeaseToken:    "lease_bus_plan",
		Adapter:       protocol.AdapterAgy,
		WBSessionID:   "ses_bus_plan",
		DesiredConfig: map[string]string{"mode": "plan"},
		Prompt:        "ses_bus_plan",
	})
	if err := r.WaitAttemptDone(ctx, "att_bus_plan"); err != nil {
		t.Fatalf("WaitAttemptDone plan: %v", err)
	}

	resultsMu.Lock()
	defer resultsMu.Unlock()
	for _, tool := range []string{"bus_say", "bus_read", "bus_news", "bus_subscribe", "bus_schedule"} {
		if !autoAllowed["ses_bus_auto:"+tool] {
			t.Fatalf("expected %s to auto-allow in auto mode", tool)
		}
	}
	for _, key := range []string{"bus_read", "bus_news", "bus_say_user", "bus_say_parent", "bus_say_root"} {
		if !autoAllowed["ses_bus_plan:"+key] {
			t.Fatalf("expected %s to auto-allow in plan mode", key)
		}
	}
	for _, key := range []string{"bus_say", "bus_say_other", "bus_say_all", "bus_subscribe", "bus_schedule"} {
		if autoAllowed["ses_bus_plan:"+key] {
			t.Fatalf("expected %s NOT to auto-allow in plan mode", key)
		}
	}
}

func TestRunner_TokenlessBusHookCheckMatchesCWDAndRejectsAmbiguity(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	sockDir, err := os.MkdirTemp("", "h8orun*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	tmp := t.TempDir()

	var mu sync.Mutex
	var hubCalls int
	var capturedBody map[string]any
	hubSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hubCalls++
		capturedBody = map[string]any{}
		_ = json.NewDecoder(r.Body).Decode(&capturedBody)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"should_remind": true,
			"unread_count":  1,
			"reminder":      "unread msg from hub",
		})
	}))
	defer hubSrv.Close()

	workDir := filepath.Join(tmp, "proj-work")
	subDir := filepath.Join(workDir, "pkg", "sub")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	otherDir := filepath.Join(tmp, "unrelated")
	if err := os.MkdirAll(otherDir, 0o755); err != nil {
		t.Fatal(err)
	}

	startedCh := make(chan string, 4)
	releasePrompt := make(chan struct{})
	drv := NewFakeAcpDriver()
	drv.OnPrompt = func(pctx context.Context, d *FakeAcpDriver, sid acp.SessionId, promptText string) (acp.PromptResponse, error) {
		startedCh <- promptText
		<-releasePrompt
		return acp.PromptResponse{StopReason: acp.StopReasonEndTurn}, nil
	}

	sockPath := filepath.Join(sockDir, "r.sock")
	r, err := runner.New(ctx, runner.Config{
		MachineID:   "hub-node",
		HubHTTPURL:  hubSrv.URL,
		BearerToken: "runner-tok-hook",
		DataDir:     tmp,
		SocketPath:  sockPath,
		Driver:      drv,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() {
		close(releasePrompt)
		_ = r.Close(context.Background())
	}()

	r.HandleDispatch(protocol.AttemptDispatchFrame{
		AttemptID:     "att_cwd_1",
		TaskID:        "tsk_cwd_1",
		ProjectID:     "demo-app",
		LeaseToken:    "lease_cwd_1",
		Adapter:       protocol.AdapterAgy,
		WBSessionID:   "ses_cwd_1",
		Isolation:     protocol.IsolationInPlace,
		IsPlainFolder: true,
		RepoPath:      workDir,
		WorktreePath:  workDir,
		Prompt:        "att_cwd_1",
	})
	select {
	case <-startedCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for prompt 1 to start")
	}

	unixClient := &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "unix", sockPath)
			},
		},
	}

	// 1. Tokenless POST /bus/hook-check from a nested subdir matches unique active attempt!
	bodyBytes, _ := json.Marshal(map[string]any{"cwd": subDir})
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, "http://orbit-runner/bus/hook-check", bytes.NewReader(bodyBytes))
	resp, err := unixClient.Do(req)
	if err != nil {
		t.Fatalf("POST /bus/hook-check: %v", err)
	}
	var hcResp map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&hcResp)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || hcResp["should_remind"] != true {
		t.Fatalf("expected tokenless CWD hook-check to succeed, got %d %+v", resp.StatusCode, hcResp)
	}
	mu.Lock()
	if capturedBody["callerTaskId"] != "tsk_cwd_1" || capturedBody["callerAttemptId"] != "att_cwd_1" {
		t.Fatalf("expected authoritative callerTaskId/AttemptId, got %+v", capturedBody)
	}
	mu.Unlock()

	// 1b. Tokenless POST /delegate/whoami matches unique active attempt for nested subdir.
	whoamiBody, _ := json.Marshal(map[string]any{"cwd": subDir})
	req, _ = http.NewRequestWithContext(ctx, http.MethodPost, "http://orbit-runner/delegate/whoami", bytes.NewReader(whoamiBody))
	resp, err = unixClient.Do(req)
	if err != nil {
		t.Fatalf("POST /delegate/whoami: %v", err)
	}
	var whoResp runner.LocalWhoamiResponse
	_ = json.NewDecoder(resp.Body).Decode(&whoResp)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !whoResp.Matched || whoResp.TaskID != "tsk_cwd_1" || whoResp.AttemptID != "att_cwd_1" || whoResp.ProjectID != "demo-app" {
		t.Fatalf("expected tokenless /delegate/whoami match, got %d %+v", resp.StatusCode, whoResp)
	}

	// 2. Tokenless request from an unrelated directory returns fail-open should_remind=false without calling Hub.
	bodyBytes, _ = json.Marshal(map[string]any{"cwd": otherDir})
	req, _ = http.NewRequestWithContext(ctx, http.MethodPost, "http://orbit-runner/delegate/bus-hook-check", bytes.NewReader(bodyBytes))
	resp, err = unixClient.Do(req)
	if err != nil {
		t.Fatalf("POST unrelated cwd: %v", err)
	}
	hcResp = map[string]any{}
	_ = json.NewDecoder(resp.Body).Decode(&hcResp)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || hcResp["should_remind"] != false {
		t.Fatalf("expected silent should_remind=false for unrelated cwd, got %d %+v", resp.StatusCode, hcResp)
	}

	// 2b. Tokenless /delegate/whoami for unrelated directory returns HTTP 200 {matched: false}.
	req, _ = http.NewRequestWithContext(ctx, http.MethodPost, "http://orbit-runner/delegate/whoami", bytes.NewReader(bodyBytes))
	resp, err = unixClient.Do(req)
	if err != nil {
		t.Fatalf("POST /delegate/whoami unrelated cwd: %v", err)
	}
	whoResp = runner.LocalWhoamiResponse{}
	_ = json.NewDecoder(resp.Body).Decode(&whoResp)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || whoResp.Matched {
		t.Fatalf("expected unmatched /delegate/whoami for unrelated cwd, got %d %+v", resp.StatusCode, whoResp)
	}

	// 3. Tokenless request to any OTHER delegate endpoint (e.g. bus-say) MUST still return 401!
	req, _ = http.NewRequestWithContext(ctx, http.MethodPost, "http://orbit-runner/delegate/bus-say", bytes.NewReader([]byte(`{"to":"user","body":"spoof"}`)))
	resp, err = unixClient.Do(req)
	if err != nil {
		t.Fatalf("POST bus-say without token: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 for tokenless bus-say, got %d", resp.StatusCode)
	}

	// 4. Ambiguity guard: when TWO active attempts run in the same workDir, a CWD-only
	//    probe MUST NOT guess either attempt (returns should_remind=false, zero new Hub calls).
	//    Passing explicit taskId disambiguates cleanly to the specified active attempt.
	r.HandleDispatch(protocol.AttemptDispatchFrame{
		AttemptID:     "att_cwd_2",
		TaskID:        "tsk_cwd_2",
		ProjectID:     "demo-app",
		LeaseToken:    "lease_cwd_2",
		Adapter:       protocol.AdapterAgy,
		WBSessionID:   "ses_cwd_2",
		Isolation:     protocol.IsolationInPlace,
		IsPlainFolder: true,
		RepoPath:      workDir,
		WorktreePath:  workDir,
		Prompt:        "att_cwd_2",
	})
	select {
	case <-startedCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for prompt 2 to start")
	}

	mu.Lock()
	callsBeforeAmbig := hubCalls
	mu.Unlock()

	bodyBytes, _ = json.Marshal(map[string]any{"cwd": subDir})
	req, _ = http.NewRequestWithContext(ctx, http.MethodPost, "http://orbit-runner/bus/hook-check", bytes.NewReader(bodyBytes))
	resp, err = unixClient.Do(req)
	if err != nil {
		t.Fatalf("POST ambiguous cwd: %v", err)
	}
	hcResp = map[string]any{}
	_ = json.NewDecoder(resp.Body).Decode(&hcResp)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || hcResp["should_remind"] != false {
		t.Fatalf("expected silent should_remind=false on ambiguous cwd, got %d %+v", resp.StatusCode, hcResp)
	}
	mu.Lock()
	if hubCalls != callsBeforeAmbig {
		t.Fatalf("ambiguous CWD probe must not forward to Hub (before=%d after=%d)", callsBeforeAmbig, hubCalls)
	}
	mu.Unlock()

	// Ambiguous CWD on /delegate/whoami returns {matched: false}; explicit task_id disambiguates.
	bodyBytes, _ = json.Marshal(map[string]any{"cwd": subDir})
	req, _ = http.NewRequestWithContext(ctx, http.MethodPost, "http://orbit-runner/delegate/whoami", bytes.NewReader(bodyBytes))
	resp, err = unixClient.Do(req)
	if err != nil {
		t.Fatalf("POST /delegate/whoami ambiguous cwd: %v", err)
	}
	whoResp = runner.LocalWhoamiResponse{}
	_ = json.NewDecoder(resp.Body).Decode(&whoResp)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || whoResp.Matched {
		t.Fatalf("expected unmatched /delegate/whoami on ambiguous cwd, got %d %+v", resp.StatusCode, whoResp)
	}

	bodyBytes, _ = json.Marshal(map[string]any{"cwd": subDir, "task_id": "tsk_cwd_2"})
	req, _ = http.NewRequestWithContext(ctx, http.MethodPost, "http://orbit-runner/delegate/whoami", bytes.NewReader(bodyBytes))
	resp, err = unixClient.Do(req)
	if err != nil {
		t.Fatalf("POST /delegate/whoami disambiguated task_id: %v", err)
	}
	whoResp = runner.LocalWhoamiResponse{}
	_ = json.NewDecoder(resp.Body).Decode(&whoResp)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !whoResp.Matched || whoResp.TaskID != "tsk_cwd_2" || whoResp.AttemptID != "att_cwd_2" || whoResp.ProjectID != "demo-app" {
		t.Fatalf("expected disambiguated /delegate/whoami match, got %d %+v", resp.StatusCode, whoResp)
	}

	// Explicit taskId resolves ambiguity cleanly.
	bodyBytes, _ = json.Marshal(map[string]any{"cwd": subDir, "taskId": "tsk_cwd_2"})
	req, _ = http.NewRequestWithContext(ctx, http.MethodPost, "http://orbit-runner/bus/hook-check", bytes.NewReader(bodyBytes))
	resp, err = unixClient.Do(req)
	if err != nil {
		t.Fatalf("POST disambiguated taskId: %v", err)
	}
	hcResp = map[string]any{}
	_ = json.NewDecoder(resp.Body).Decode(&hcResp)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || hcResp["should_remind"] != true {
		t.Fatalf("expected disambiguated taskId probe to succeed, got %d %+v", resp.StatusCode, hcResp)
	}
	mu.Lock()
	if capturedBody["callerTaskId"] != "tsk_cwd_2" || capturedBody["callerAttemptId"] != "att_cwd_2" {
		t.Fatalf("expected tsk_cwd_2/att_cwd_2 after disambiguation, got %+v", capturedBody)
	}
	mu.Unlock()
}

func TestRunner_TokenlessContextGoalBoundary(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tmp := t.TempDir()
	topDir := filepath.Join(tmp, "top-wt")
	topSubDir := filepath.Join(topDir, "nested")
	childDir := filepath.Join(tmp, "child-wt")
	otherDir := filepath.Join(tmp, "unrelated")
	for _, dir := range []string{topSubDir, childDir, otherDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	var (
		mu       sync.Mutex
		hubCalls int
		lastBody map[string]any
	)
	hubSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/runner/delegate/context-goal" {
			http.NotFound(w, r)
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		hubCalls++
		lastBody = body
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(protocol.GoalTrailView{
			ActiveGoalID: "goal_ok",
			GoalTrail:    []protocol.GoalEntry{{ID: "goal_ok", Title: "推进主线目标", State: protocol.GoalStateActive}},
		})
	}))
	defer hubSrv.Close()

	drv := NewFakeAcpDriver()
	startedCh := make(chan string, 4)
	releaseCh := make(chan struct{})
	drv.OnPrompt = func(pctx context.Context, _ *FakeAcpDriver, _ acp.SessionId, promptText string) (acp.PromptResponse, error) {
		startedCh <- promptText
		select {
		case <-releaseCh:
		case <-pctx.Done():
			return acp.PromptResponse{}, pctx.Err()
		}
		return acp.PromptResponse{StopReason: acp.StopReasonEndTurn}, nil
	}

	sockDir, err := os.MkdirTemp("", "h8ogoal*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sockPath := filepath.Join(sockDir, "g.sock")
	r, err := runner.New(ctx, runner.Config{
		MachineID:   "mac-node",
		HubHTTPURL:  hubSrv.URL,
		BearerToken: "runner-tok-goal",
		DataDir:     filepath.Join(tmp, "runner-data"),
		SocketPath:  sockPath,
		Driver:      drv,
	})
	if err != nil {
		t.Fatalf("runner.New: %v", err)
	}
	if err := r.Start(ctx); err != nil {
		t.Fatalf("r.Start: %v", err)
	}
	defer func() {
		close(releaseCh)
		_ = r.Close(context.Background())
	}()

	nowMs := time.Now().UnixMilli()
	for _, d := range []protocol.AttemptDispatchFrame{
		{
			AttemptID: "att_top_1", TaskID: "tsk_top_1", ProjectID: "demo-app",
			ServerTime: nowMs, DispatchedAt: nowMs, LeaseExpiresAt: nowMs + 60_000,
			LeaseToken: "lease_top_1", Adapter: protocol.AdapterAgy, WBSessionID: "ses_top_1",
			Isolation: protocol.IsolationInPlace, IsPlainFolder: true, RepoPath: topDir, WorktreePath: topDir,
			Prompt: "top",
		},
		{
			AttemptID: "att_child_1", TaskID: "tsk_child_1", ProjectID: "demo-app",
			ServerTime: nowMs, DispatchedAt: nowMs, LeaseExpiresAt: nowMs + 60_000,
			LeaseToken: "lease_child_1", Adapter: protocol.AdapterAgy, WBSessionID: "ses_child_1",
			Isolation: protocol.IsolationInPlace, IsPlainFolder: true, RepoPath: childDir, WorktreePath: childDir,
			Prompt: "child",
		},
	} {
		r.HandleDispatch(d)
		select {
		case <-startedCh:
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for %s prompt", d.AttemptID)
		}
	}

	unixClient := &http.Client{
		Transport: &http.Transport{
			DialContext: func(dctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(dctx, "unix", sockPath)
			},
		},
		Timeout: 3 * time.Second,
	}
	postGoal := func(payload map[string]any) *http.Response {
		t.Helper()
		b, _ := json.Marshal(payload)
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, "http://orbit-runner/delegate/context-goal", bytes.NewReader(b))
		resp, err := unixClient.Do(req)
		if err != nil {
			t.Fatalf("POST /delegate/context-goal: %v", err)
		}
		return resp
	}

	// 1. Tokenless agent shell inside top-level worktree subdir succeeds and binds authoritative (tsk_top_1, att_top_1).
	resp := postGoal(map[string]any{"action": "start", "title": "推进主线目标", "cwd": topSubDir})
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for tokenless top-level CWD, got %d", resp.StatusCode)
	}
	mu.Lock()
	if hubCalls != 1 || lastBody["taskId"] != "tsk_top_1" || lastBody["attemptId"] != "att_top_1" {
		t.Fatalf("expected authoritative top-level forward, calls=%d body=%+v", hubCalls, lastBody)
	}
	mu.Unlock()

	// 2. Child worktree explicitly targeting parent taskId is rejected 403 locally without calling Hub.
	resp = postGoal(map[string]any{"action": "start", "title": "越权修改父目标", "cwd": childDir, "taskId": "tsk_top_1"})
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for cross-task context-goal from child CWD, got %d", resp.StatusCode)
	}

	// 3. Unrelated directory (even when passing parent taskId) fails closed with 403 without calling Hub.
	resp = postGoal(map[string]any{"action": "start", "title": "目录外伪造任务ID", "cwd": otherDir, "taskId": "tsk_top_1"})
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for unrelated CWD with spoofed taskId, got %d", resp.StatusCode)
	}

	// 4. Ambiguous worktree shared by two active attempts fails closed with 403 even with taskId hint.
	r.HandleDispatch(protocol.AttemptDispatchFrame{
		AttemptID: "att_top_dup", TaskID: "tsk_top_dup", ProjectID: "demo-app",
		ServerTime: nowMs, DispatchedAt: nowMs, LeaseExpiresAt: nowMs + 60_000,
		LeaseToken: "lease_top_dup", Adapter: protocol.AdapterAgy, WBSessionID: "ses_top_dup",
		Isolation: protocol.IsolationInPlace, IsPlainFolder: true, RepoPath: topDir, WorktreePath: topDir,
		Prompt: "dup",
	})
	select {
	case <-startedCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for duplicate CWD prompt")
	}
	resp = postGoal(map[string]any{"action": "start", "title": "歧义目录禁止写入", "cwd": topSubDir, "taskId": "tsk_top_1"})
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 on ambiguous shared worktree CWD, got %d", resp.StatusCode)
	}
	mu.Lock()
	if hubCalls != 1 {
		t.Fatalf("rejected tokenless context-goal calls must never reach Hub, got hubCalls=%d", hubCalls)
	}
	mu.Unlock()
}

func TestRunner_BusSaySpokenOnlineAndOfflineOutboxFallback(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	var (
		mu             sync.Mutex
		failHub        bool
		capturedTo     string
		capturedSpoken string
	)
	h := startBusDelegateHarness(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		shouldFail := failHub
		mu.Unlock()
		if shouldFail {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		capturedTo, _ = body["to"].(string)
		capturedSpoken, _ = body["spoken"].(string)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"delivered": "user"})
	}, protocol.AttemptDispatchFrame{
		AttemptID:   "att_spoken_1",
		TaskID:      "tsk_spoken_1",
		ProjectID:   protocol.ScratchProjectID,
		LeaseToken:  "lease_spoken_1",
		Adapter:     protocol.AdapterAgy,
		WBSessionID: "ses_spoken_1",
		Prompt:      "voice turn",
	})

	// 1. Online forwarding carries spoken through strict decoder to Hub.
	if st, _ := h.post("bus-say", `{"to":"user","body":"已完成检查","spoken":"チェックが完了しました。","end":true}`); st != http.StatusOK {
		t.Fatalf("online bus-say status=%d", st)
	}
	mu.Lock()
	gotSpoken := capturedSpoken
	gotTo := capturedTo
	mu.Unlock()
	if gotTo != "user" || gotSpoken != "チェックが完了しました。" {
		t.Fatalf("expected online to=user + spoken forwarded, got to=%q spoken=%q", gotTo, gotSpoken)
	}

	// 1b. Non-reserved task ID target preserves original case when forwarded.
	if st, _ := h.post("bus-say", `{"to":" tsk_MixedCase_01 ","body":"ping"}`); st != http.StatusOK {
		t.Fatalf("online bus-say taskId status=%d", st)
	}
	mu.Lock()
	gotTaskTo := capturedTo
	failHub = true
	mu.Unlock()
	if gotTaskTo != "tsk_MixedCase_01" {
		t.Fatalf("expected non-reserved taskId to preserve case, got %q", gotTaskTo)
	}

	// 2. Offline Category A fallback queues local SQLite outbox event preserving spoken.
	st2, out2 := h.post("bus-say", `{"to":"user","body":"离线缓冲消息","spoken":"オフラインで保存しました。"}`)
	if st2 != http.StatusOK || out2["queued_local_outbox"] != true {
		t.Fatalf("expected offline outbox queue response, got %d %+v", st2, out2)
	}
	ob, err := runner.OpenLocalOutbox(ctx, h.outboxPath)
	if err != nil {
		t.Fatalf("open outbox db: %v", err)
	}
	defer ob.Close()
	_, items, err := ob.ReadUnacked(ctx, "att_spoken_1", 0, 10)
	if err != nil {
		t.Fatalf("ReadUnacked: %v", err)
	}
	foundSpoken := false
	for _, it := range items {
		if payload, ok := it.Payload["payload"].(map[string]any); ok {
			if payload["spoken"] == "オフラインで保存しました。" {
				foundSpoken = true
			}
		}
	}
	if !foundSpoken {
		t.Fatalf("expected spoken preserved in offline SQLite outbox items, got %+v", items)
	}
}

func TestRunner_BusSubscribeForwardsGitHubRepoAndEvents(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var capturedPath string
	var capturedBody map[string]any

	h := startBusDelegateHarness(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		capturedPath = r.URL.Path
		capturedBody = map[string]any{}
		_ = json.NewDecoder(r.Body).Decode(&capturedBody)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"source_active": true})
	}, protocol.AttemptDispatchFrame{
		AttemptID:     "att_gh_1",
		TaskID:        "tsk_gh_1",
		ProjectID:     protocol.ScratchProjectID,
		LeaseToken:    "lease_gh_1",
		Adapter:       protocol.AdapterAgy,
		WBSessionID:   "ses_gh_1",
		DesiredConfig: map[string]string{"mode": "auto"},
		Prompt:        "watch github",
	})

	if st, _ := h.post("bus-subscribe", `{"action":"add_github","repo":"example-org/orbit-app","events":["workflow_runs","pulls"],"wake_mode":"always"}`); st != http.StatusOK {
		t.Fatalf("expected 200 for add_github, got %d", st)
	}

	mu.Lock()
	defer mu.Unlock()
	evs, _ := capturedBody["events"].([]any)
	if capturedPath != "/api/runner/delegate/bus-subscribe" ||
		capturedBody["callerTaskId"] != "tsk_gh_1" ||
		capturedBody["action"] != "add_github" ||
		capturedBody["repo"] != "example-org/orbit-app" ||
		len(evs) != 2 || evs[0] != "workflow_runs" || evs[1] != "pulls" {
		t.Fatalf("unexpected forwarded bus-subscribe add_github: path=%q body=%+v", capturedPath, capturedBody)
	}
}

type runnerDeadlineSpyRT struct {
	base http.RoundTripper
	mu   sync.Mutex
	dls  []time.Time
}

func (s *runnerDeadlineSpyRT) RoundTrip(req *http.Request) (*http.Response, error) {
	if dl, ok := req.Context().Deadline(); ok {
		s.mu.Lock()
		s.dls = append(s.dls, dl)
		s.mu.Unlock()
	}
	return s.base.RoundTrip(req)
}

func TestRunner_BusReadWaitMsForwardingAndDeadline(t *testing.T) {
	t.Parallel()
	var (
		mu             sync.Mutex
		delayResponse  bool
		capturedBodies []map[string]any
	)
	h := startBusDelegateHarness(t, func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		shouldDelay := delayResponse
		capturedBodies = append(capturedBodies, body)
		mu.Unlock()
		if shouldDelay {
			select {
			case <-time.After(160 * time.Millisecond):
			case <-r.Context().Done():
				return
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"messages": []any{}})
	}, protocol.AttemptDispatchFrame{
		AttemptID:     "att_wait_1",
		TaskID:        "tsk_wait_1",
		ProjectID:     protocol.ScratchProjectID,
		LeaseToken:    "lease_wait_1",
		Adapter:       protocol.AdapterAgy,
		WBSessionID:   "ses_wait_1",
		DesiredConfig: map[string]string{"mode": "auto"},
		Prompt:        "standby wait",
	})

	spy := &runnerDeadlineSpyRT{base: http.DefaultTransport}
	h.r.SetHTTPClientForTest(&http.Client{
		Transport: spy,
		Timeout:   50 * time.Millisecond,
	})

	// 1. With 110ms Hub delay and wait_ms omitted, fixed 50ms client timeout fails with 503.
	mu.Lock()
	delayResponse = true
	mu.Unlock()
	if st, _ := h.post("bus-read", `{"defer_ack":true}`); st != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 timeout without wait_ms, got %d", st)
	}

	// 2. With wait_ms=45000, postHubDelegate drops fixed Timeout and sets 30s+45s context deadline.
	before := time.Now()
	if st, _ := h.post("bus-read", `{"defer_ack":true,"wait_ms":45000}`); st != http.StatusOK {
		t.Fatalf("expected 200 for bus-read(wait_ms=45000), got %d", st)
	}
	spy.mu.Lock()
	var dl45 time.Time
	if len(spy.dls) > 0 {
		dl45 = spy.dls[len(spy.dls)-1]
	}
	spy.mu.Unlock()
	if delta := dl45.Sub(before); delta < 70*time.Second || delta > 78*time.Second {
		t.Fatalf("expected ~75s (30s+45s) request context deadline, got %v", delta)
	}

	// 3. Clamping: >60000 -> 60000 (deadline ~90s), <=0 -> omitted, ack strips wait_ms.
	mu.Lock()
	delayResponse = false
	mu.Unlock()
	before60 := time.Now()
	if st, _ := h.post("bus-read", `{"defer_ack":true,"wait_ms":120000}`); st != http.StatusOK {
		t.Fatalf("expected 200 for clamped wait_ms=120000, got %d", st)
	}
	spy.mu.Lock()
	dl60 := spy.dls[len(spy.dls)-1]
	spy.mu.Unlock()
	if delta := dl60.Sub(before60); delta < 85*time.Second || delta > 93*time.Second {
		t.Fatalf("expected ~90s (30s+60s) clamped deadline, got %v", delta)
	}
	if st, _ := h.post("bus-read", `{"defer_ack":true,"wait_ms":-25}`); st != http.StatusOK {
		t.Fatalf("expected 200 for negative wait_ms, got %d", st)
	}
	if st, _ := h.post("bus-read", `{"ack":[{"attempt_id":"att_wait_1","msg_id":"m1","body_sha256":"abc"}],"wait_ms":45000}`); st != http.StatusOK {
		t.Fatalf("expected 200 for ack with wait_ms, got %d", st)
	}

	mu.Lock()
	defer mu.Unlock()
	// capturedBodies: [0]=no wait_ms, [1]=45000, [2]=120000->60000, [3]=-25->omitted, [4]=ack->omitted
	if len(capturedBodies) != 5 {
		t.Fatalf("expected 5 forwarded bodies, got %d", len(capturedBodies))
	}
	if capturedBodies[1]["wait_ms"] != float64(45000) || capturedBodies[1]["callerTaskId"] != "tsk_wait_1" {
		t.Fatalf("unexpected 45000 forwarded body: %+v", capturedBodies[1])
	}
	if capturedBodies[2]["wait_ms"] != float64(60000) {
		t.Fatalf("expected clamped wait_ms=60000, got %+v", capturedBodies[2])
	}
	if _, ok := capturedBodies[3]["wait_ms"]; ok {
		t.Fatalf("expected negative wait_ms omitted, got %+v", capturedBodies[3])
	}
	if _, ok := capturedBodies[4]["wait_ms"]; ok {
		t.Fatalf("expected ack request to omit wait_ms, got %+v", capturedBodies[4])
	}
}

func TestRunner_BusSayEditOfOptionalDetailWireEncoding(t *testing.T) {
	t.Parallel()
	var (
		mu             sync.Mutex
		capturedBodies []map[string]any
	)
	h := startBusDelegateHarness(t, func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		capturedBodies = append(capturedBodies, body)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"delivered": "user"})
	}, protocol.AttemptDispatchFrame{
		AttemptID:     "att_det_wire_1",
		TaskID:        "tsk_det_wire_1",
		ProjectID:     protocol.ScratchProjectID,
		LeaseToken:    "lease_det_wire_1",
		Adapter:       protocol.AdapterAgy,
		WBSessionID:   "ses_det_wire_1",
		DesiredConfig: map[string]string{"mode": "auto"},
		Prompt:        "test optional detail wire",
	})

	for _, payload := range []string{
		`{"to":"user","edit_of":"evt_1","body":"preserve detail"}`,
		`{"to":"user","edit_of":"evt_1","body":"clear detail","detail":""}`,
		`{"to":"user","edit_of":"evt_1","body":"update detail","detail":"  | A | B |  "}`,
		`{"to":"user","body":"non-edit empty detail","detail":""}`,
	} {
		if st, _ := h.post("bus-say", payload); st != http.StatusOK {
			t.Fatalf("bus-say %s status=%d", payload, st)
		}
	}

	mu.Lock()
	defer mu.Unlock()
	if len(capturedBodies) != 4 {
		t.Fatalf("expected 4 forwarded calls, got %d", len(capturedBodies))
	}
	if _, has := capturedBodies[0]["detail"]; has {
		t.Fatalf("omitted detail on edit_of must stay omitted, got %+v", capturedBodies[0])
	}
	if v, has := capturedBodies[1]["detail"]; !has || v != "" {
		t.Fatalf("explicit detail=\"\" on edit_of must serialize as \"\", got %+v", capturedBodies[1])
	}
	if v, has := capturedBodies[2]["detail"]; !has || v != "| A | B |" {
		t.Fatalf("non-empty detail on edit_of must trim and serialize, got %+v", capturedBodies[2])
	}
	if _, has := capturedBodies[3]["detail"]; has {
		t.Fatalf("empty detail on non-edit must omit detail key, got %+v", capturedBodies[3])
	}
}
