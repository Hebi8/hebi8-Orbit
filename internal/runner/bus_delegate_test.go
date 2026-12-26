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

func TestRunner_BusDelegateSocketPlanGuardAndAntiSpoofing(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tmp := t.TempDir()

	var mu sync.Mutex
	var capturedPath string
	var capturedBody map[string]any
	hubSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		capturedPath = r.URL.Path
		capturedBody = map[string]any{}
		_ = json.NewDecoder(r.Body).Decode(&capturedBody)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "path": r.URL.Path})
	}))
	defer hubSrv.Close()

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
	r, err := runner.New(ctx, runner.Config{
		MachineID:    "hub-node",
		HubHTTPURL:   hubSrv.URL,
		BearerToken:  "runner-tok-bus",
		DataDir:      tmp,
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
	defer func() {
		close(releasePrompt)
		_ = r.Close(context.Background())
	}()

	// Dispatch attempt in PLAN (read-only) mode.
	r.HandleDispatch(protocol.AttemptDispatchFrame{
		AttemptID:     "att_plan_1",
		TaskID:        "tsk_plan_1",
		ProjectID:     protocol.ScratchProjectID,
		LeaseToken:    "lease_plan_1",
		Adapter:       protocol.AdapterAgy,
		WBSessionID:   "ses_plan_1",
		DesiredConfig: map[string]string{"mode": "plan"},
		Prompt:        "plan only",
	})
	select {
	case <-promptStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for plan prompt to start")
	}

	tok := r.DelegateTokenForSession("ses_plan_1")
	unixClient := &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "unix", sockPath)
			},
		},
	}
	postSock := func(action, body string) int {
		t.Helper()
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, "http://orbit-runner/delegate/"+action, bytes.NewReader([]byte(body)))
		req.Header.Set("X-Orbit-Delegate-Token", tok)
		resp, err := unixClient.Do(req)
		if err != nil {
			t.Fatalf("POST /delegate/%s failed: %v", action, err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}

	// Anti-spoofing: callerTaskId/callerAttemptId supplied by caller MUST return 400.
	if st := postSock("bus-read", `{"callerTaskId":"tsk_VICTIM","limit":5}`); st != http.StatusBadRequest {
		t.Fatalf("expected 400 on spoofed callerTaskId, got %d", st)
	}
	if st := postSock("bus-read", `{"limit":5,"LIMIT":10}`); st != http.StatusBadRequest {
		t.Fatalf("expected 400 on duplicate key, got %d", st)
	}

	// Plan mode blocks write bus operations with 403.
	if st := postSock("bus-say", `{"to":"user","body":"hello"}`); st != http.StatusForbidden {
		t.Fatalf("expected 403 for bus-say in plan mode, got %d", st)
	}
	if st := postSock("bus-subscribe", `{"action":"subscribe","topic_id":"webhook:ci"}`); st != http.StatusForbidden {
		t.Fatalf("expected 403 for bus-subscribe(subscribe) in plan mode, got %d", st)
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
		for _, tool := range []string{"bus_say", "bus_read", "bus_news", "bus_subscribe", "bus_schedule"} {
			c, cancelAsk := context.WithTimeout(pctx, 250*time.Millisecond)
			resp, _ := d.AskPermission(c, acp.RequestPermissionRequest{
				SessionId: sid,
				ToolCall: acp.ToolCallUpdate{
					ToolCallId: acp.ToolCallId("tc_" + promptText + "_" + tool),
					Name:       acp.PatchSet("mcp_" + srvName + "_" + tool),
					Title:      acp.PatchSet("Run " + tool),
				},
				Options: opts,
			})
			cancelAsk()
			selected := resp.Outcome.Selected != nil && string(resp.Outcome.Selected.OptionId) == "allow_once"
			resultsMu.Lock()
			autoAllowed[promptText+":"+tool] = selected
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
	for _, tool := range []string{"bus_read", "bus_news"} {
		if !autoAllowed["ses_bus_plan:"+tool] {
			t.Fatalf("expected read-only %s to auto-allow in plan mode", tool)
		}
	}
	for _, tool := range []string{"bus_say", "bus_subscribe", "bus_schedule"} {
		if autoAllowed["ses_bus_plan:"+tool] {
			t.Fatalf("expected mutating %s NOT to auto-allow in plan mode", tool)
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

func TestRunner_BusSaySpokenOnlineAndOfflineOutboxFallback(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tmp := t.TempDir()

	var (
		mu             sync.Mutex
		failHub        bool
		capturedSpoken string
	)
	hubSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
		capturedSpoken, _ = body["spoken"].(string)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"delivered": "user"})
	}))
	defer hubSrv.Close()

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

	sockDir, err := os.MkdirTemp("", "h8ospoken*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sockPath := filepath.Join(sockDir, "r.sock")
	outboxPath := filepath.Join(tmp, "outbox.db")
	r, err := runner.New(ctx, runner.Config{
		MachineID:    "hub-node",
		HubHTTPURL:   hubSrv.URL,
		BearerToken:  "runner-tok-spoken",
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
	defer func() {
		close(releasePrompt)
		_ = r.Close(context.Background())
	}()

	r.HandleDispatch(protocol.AttemptDispatchFrame{
		AttemptID:   "att_spoken_1",
		TaskID:      "tsk_spoken_1",
		ProjectID:   protocol.ScratchProjectID,
		LeaseToken:  "lease_spoken_1",
		Adapter:     protocol.AdapterAgy,
		WBSessionID: "ses_spoken_1",
		Prompt:      "voice turn",
	})
	select {
	case <-promptStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for prompt to start")
	}

	tok := r.DelegateTokenForSession("ses_spoken_1")
	unixClient := &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "unix", sockPath)
			},
		},
	}

	// 1. Online forwarding carries spoken through strict decoder to Hub.
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, "http://orbit-runner/delegate/bus-say",
		strings.NewReader(`{"to":"user","body":"已完成检查","spoken":"チェックが完了しました。","end":true}`))
	req.Header.Set("X-Orbit-Delegate-Token", tok)
	resp, err := unixClient.Do(req)
	if err != nil {
		t.Fatalf("online bus-say: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("online bus-say status=%d", resp.StatusCode)
	}
	mu.Lock()
	gotSpoken := capturedSpoken
	failHub = true
	mu.Unlock()
	if gotSpoken != "チェックが完了しました。" {
		t.Fatalf("expected online spoken forwarded, got %q", gotSpoken)
	}

	// 2. Offline Category A fallback queues local SQLite outbox event preserving spoken.
	req2, _ := http.NewRequestWithContext(ctx, http.MethodPost, "http://orbit-runner/delegate/bus-say",
		strings.NewReader(`{"to":"user","body":"离线缓冲消息","spoken":"オフラインで保存しました。"}`))
	req2.Header.Set("X-Orbit-Delegate-Token", tok)
	resp2, err := unixClient.Do(req2)
	if err != nil {
		t.Fatalf("offline bus-say: %v", err)
	}
	var out2 map[string]any
	_ = json.NewDecoder(resp2.Body).Decode(&out2)
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK || out2["queued_local_outbox"] != true {
		t.Fatalf("expected offline outbox queue response, got %d %+v", resp2.StatusCode, out2)
	}
	ob, err := runner.OpenLocalOutbox(ctx, outboxPath)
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
