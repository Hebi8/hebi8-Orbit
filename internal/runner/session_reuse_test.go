package runner_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	acp "github.com/coder/acp-go-sdk"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/runner"
)

// ============================================================================
// R2: CloseSession closing collides with dispatch + cwd check + config calibration
// ============================================================================
func TestCloseVsDispatchCwdAndConfigCalibration(t *testing.T) {
	t.Parallel()
	t.Run("CloseSessionClosingSerializesWithDispatchAndReverifiesConfig", func(t *testing.T) {
		t.Parallel()
		env := newTestEnv(t)
		drv := NewFakeAcpDriver()

		closeEntered := make(chan struct{})
		allowCloseFinish := make(chan struct{})
		var closeReturned atomic.Bool
		var resumeSawCloseFinished atomic.Bool

		drv.OnCloseSession = func(ctx context.Context, sid acp.SessionId) error {
			close(closeEntered)
			<-allowCloseFinish
			closeReturned.Store(true)
			return nil
		}

		var prompt2Done = make(chan struct{}, 1)
		var prompts atomic.Int32
		drv.OnPrompt = func(ctx context.Context, d *FakeAcpDriver, sid acp.SessionId, promptText string) (acp.PromptResponse, error) {
			if prompts.Add(1) == 2 {
				resumeSawCloseFinished.Store(closeReturned.Load())
				prompt2Done <- struct{}{}
			}
			return acp.PromptResponse{StopReason: acp.StopReasonEndTurn}, nil
		}

		r := env.startRunner("hub-node", "", "", drv, func(c *runner.Config) {
			c.ReconnectInitialDelay = 250 * time.Millisecond
		})

		// 1. Run att_1 on ses_1 in fixed worktree wt_A with thought_level=low
		wtA := filepath.Join(env.dataDir, "wt-hub", "shared-wt-a")
		d1 := protocol.AttemptDispatchFrame{
			AttemptID:      "att_r2_1",
			TaskID:         "tsk_r2",
			ProjectID:      "demo-app",
			LeaseToken:     "tok1",
			Adapter:        protocol.AdapterAgy,
			WBSessionID:    "ses_r2_shared",
			RepoPath:       env.repoDir,
			WorktreePath:   wtA,
			MirrorBarePath: filepath.Join(env.dataDir, "git", "demo-app.git"),
			DesiredConfig:  map[string]string{"thought_level": "low", "mode": "auto"},
			Prompt:         "turn 1",
		}
		r.HandleDispatch(d1)
		if err := r.WaitAttemptDone(context.Background(), "att_r2_1"); err != nil {
			t.Fatal(err)
		}

		_, sid1, cwd1, _ := r.SessionStateSnapshot("ses_r2_shared")
		if sid1 == "" || cwd1 != wtA {
			t.Fatalf("unexpected session snapshot after att_1: sid=%s cwd=%s", sid1, cwd1)
		}

		// 2. Start CloseSessionSafely in background -> enters closing state & blocks on allowCloseFinish
		closeDone := make(chan error, 1)
		go func() {
			_, err := r.CloseSessionSafely(context.Background(), "ses_r2_shared")
			closeDone <- err
		}()
		<-closeEntered

		// 3. Concurrently dispatch att_2 on SAME wbSessionId + SAME worktreePath wtA!
		d2 := protocol.AttemptDispatchFrame{
			AttemptID:          "att_r2_2",
			TaskID:             "tsk_r2",
			ProjectID:          "demo-app",
			LeaseToken:         "tok2",
			Adapter:            protocol.AdapterAgy,
			WBSessionID:        "ses_r2_shared",
			ProviderSessionID:  string(sid1),
			ExpectedSessionCWD: wtA,
			RepoPath:           env.repoDir,
			WorktreePath:       wtA,
			MirrorBarePath:     filepath.Join(env.dataDir, "git", "demo-app.git"),
			DesiredConfig:      map[string]string{"thought_level": "low", "mode": "auto"},
			Prompt:             "turn 2",
		}
		r.HandleDispatch(d2)

		// Verify att_2 has NOT started prompting while CloseSession is still in closing!
		time.Sleep(40 * time.Millisecond)
		if prompts.Load() != 1 {
			t.Fatalf("dispatch bypassed in-flight CloseSession!")
		}

		// Release CloseSession -> att_2 must resume sid1 AND re-apply thought_level=low!
		close(allowCloseFinish)
		if err := <-closeDone; err != nil {
			t.Fatalf("CloseSessionSafely failed: %v", err)
		}
		select {
		case <-prompt2Done:
		case <-time.After(3 * time.Second):
			t.Fatal("att_2 did not complete after CloseSession returned")
		}
		if err := r.WaitAttemptDone(context.Background(), "att_r2_2"); err != nil {
			t.Fatal(err)
		}
		if !resumeSawCloseFinished.Load() {
			t.Fatal("expected CloseSession to finish strictly before att_2 Prompt")
		}

		drv.mu.Lock()
		resumeCount := len(drv.resumeCalls)
		finalThought := drv.sessionConfig[sid1]["thought_level"]
		drv.mu.Unlock()
		if resumeCount != 1 {
			t.Fatalf("expected exactly 1 ResumeSession call, got %d", resumeCount)
		}
		if finalThought != "low" {
			t.Fatalf("expected thought_level=low re-verified after ResumeSession, got %q", finalThought)
		}
	})

	t.Run("ChangedCwdForcesNewSession", func(t *testing.T) {
		t.Parallel()
		env := newTestEnv(t)
		drv := NewFakeAcpDriver()
		r := env.startRunner("hub-node", "", "", drv, func(c *runner.Config) {
			c.ReconnectInitialDelay = 250 * time.Millisecond
		})

		wtA := filepath.Join(env.dataDir, "wt-hub", "cwd-a")
		wtB := filepath.Join(env.dataDir, "wt-hub", "cwd-b")

		r.HandleDispatch(protocol.AttemptDispatchFrame{
			AttemptID:    "att_cwd_1",
			TaskID:       "tsk_cwd",
			ProjectID:    "demo-app",
			LeaseToken:   "tok1",
			Adapter:      protocol.AdapterAgy,
			WBSessionID:  "ses_cwd",
			RepoPath:     env.repoDir,
			WorktreePath: wtA,
			Prompt:       "in wtA",
		})
		_ = r.WaitAttemptDone(context.Background(), "att_cwd_1")
		_, sid1, _, _ := r.SessionStateSnapshot("ses_cwd")

		// Now dispatch pointing at wtB while passing sid1 / expectedCWD = wtA -> MUST force NewSession!
		r.HandleDispatch(protocol.AttemptDispatchFrame{
			AttemptID:          "att_cwd_2",
			TaskID:             "tsk_cwd",
			ProjectID:          "demo-app",
			LeaseToken:         "tok2",
			Adapter:            protocol.AdapterAgy,
			WBSessionID:        "ses_cwd",
			ProviderSessionID:  string(sid1),
			ExpectedSessionCWD: wtA,
			RepoPath:           env.repoDir,
			WorktreePath:       wtB,
			Prompt:             "in wtB",
		})
		_ = r.WaitAttemptDone(context.Background(), "att_cwd_2")
		_, sid2, cwd2, _ := r.SessionStateSnapshot("ses_cwd")

		if sid2 == sid1 || cwd2 != wtB {
			t.Fatalf("changed worktree dir failed to force NewSession: sid1=%s sid2=%s cwd2=%s", sid1, sid2, cwd2)
		}
		drv.mu.Lock()
		resumes := len(drv.resumeCalls)
		news := len(drv.newCalls)
		drv.mu.Unlock()
		if resumes != 0 || news != 2 {
			t.Fatalf("expected 0 ResumeSession and 2 NewSession calls, got resumes=%d news=%d", resumes, news)
		}
	})

	t.Run("ConfigApplyFailureCleansUpAndReleasesExclusiveResource", func(t *testing.T) {
		t.Parallel()
		env := newTestEnv(t)
		drv := NewFakeAcpDriver()
		// Force SetConfigOption mismatch on thought_level=low (returns currentValue=high)
		drv.OnSetConfigOption = func(ctx context.Context, sid acp.SessionId, key, val string) (acp.SetSessionConfigOptionResponse, error) {
			return acp.SetSessionConfigOptionResponse{
				ConfigOptions: []acp.SessionConfigOption{
					{Select: &acp.SessionConfigOptionSelect{Id: acp.SessionConfigId(key), Name: key, Type: "select", CurrentValue: "high"}},
				},
			}, nil
		}
		r := env.startRunner("mac-node", env.remoteTok, "", drv, nil)

		resp, raw := env.apiReq(http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
			Goal:               "Run Xcode test",
			RequiredCapability: "macos-env",
			RequiredResources:  []string{"xcode_sim"},
			Config:             map[string]string{"thought_level": "low"},
		}, nil)
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("create task failed (%d): %s", resp.StatusCode, string(raw))
		}
		var created protocol.CreateTaskResponse
		_ = json.Unmarshal(raw, &created)
		attID := created.Attempt.AttemptID

		// Wait until Hub records CONFIG_APPLY_FAILED
		eventually(t, 3*time.Second, func() bool {
			rec, err := env.st.GetAttemptRecord(context.Background(), attID)
			return err == nil && rec.State == protocol.AttemptFailed && rec.ErrorCode == "CONFIG_APPLY_FAILED"
		}, "attempt did not fail with CONFIG_APPLY_FAILED")

		// Exclusive resource lock xcode_sim MUST be immediately released!
		if owner := r.HeldResourceOwner("xcode_sim"); owner != "" {
			t.Fatalf("xcode_sim resource leaked to %s after CONFIG_APPLY_FAILED", owner)
		}
		// Session MUST NOT be marked live/ready
		rec, _ := env.st.GetAttemptRecord(context.Background(), attID)
		st, _, _, _ := r.SessionStateSnapshot(rec.WBSessionID)
		if st != protocol.SessionDead {
			t.Fatalf("expected failed config session marked dead, got %s", st)
		}
	})
}

func TestReusedAndRecoveredSessionDeliversPerAttemptTurnPresenceDirective(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	drv := NewFakeAcpDriver()

	var mu sync.Mutex
	var prompts []string
	turn1Entered := make(chan struct{})
	releaseTurn1 := make(chan struct{})
	drv.OnPrompt = func(ctx context.Context, d *FakeAcpDriver, sid acp.SessionId, promptText string) (acp.PromptResponse, error) {
		mu.Lock()
		idx := len(prompts)
		prompts = append(prompts, promptText)
		mu.Unlock()
		if idx == 0 {
			close(turn1Entered)
			<-releaseTurn1
		}
		return acp.PromptResponse{StopReason: acp.StopReasonEndTurn}, nil
	}

	r := env.startRunner("hub-node", "", "", drv, func(c *runner.Config) {
		c.ReconnectInitialDelay = 250 * time.Millisecond
	})
	mCtx, mCancel := context.WithCancel(context.Background())
	var mWG sync.WaitGroup
	env.srv.StartMaintenance(mCtx, &mWG)
	t.Cleanup(func() {
		mCancel()
		mWG.Wait()
	})

	// 1. Human-initiated initial turn -> creates ACP session and receives human_present directive in Prompt.
	resp, raw := env.apiReq(http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Goal: "Initial human request",
	}, nil)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create task failed (%d): %s", resp.StatusCode, string(raw))
	}
	var created protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &created)
	taskID := created.Task.TaskID
	att1ID := created.Attempt.AttemptID

	select {
	case <-turn1Entered:
	case <-time.After(5 * time.Second):
		t.Fatal("human turn 1 never entered Prompt")
	}

	// 2. While Turn 1 is active, enqueue a system bus timer wakeup on the EXACT SAME task / WBSessionID / CWD.
	//    When Turn 1 finishes, Hub sets pending_queue_drain=1, drains Turn 2 onto the SAME live in-memory ACP session
	//    (1 NewSession, 0 ResumeSession), and MUST deliver <turn_presence mode="subscribed_wakeup"> (since human created/subscribed)!
	if _, _, err := env.st.EnqueuePendingInputWithActor(
		context.Background(),
		taskID,
		protocol.PendingInputFollowup,
		protocol.PendingSourceSystem,
		"[Bus Wakeup · timer]\n\nDirect messages:\n- from timer:ci (msg_id=m1): Check CI status",
		map[string]any{
			"mode":            string(protocol.FollowupModeQueue),
			"busWakeReason":   "timer",
			"busWakeTicketId": "wt_reuse_1",
		},
		protocol.ActorSystem,
		"bus:timer",
	); err != nil {
		t.Fatalf("EnqueuePendingInputWithActor wakeup: %v", err)
	}
	close(releaseTurn1)

	eventually(t, 5*time.Second, func() bool {
		rec, err := env.st.GetAttemptRecord(context.Background(), att1ID)
		return err == nil && rec.State == protocol.AttemptSucceeded
	}, "human turn 1 did not succeed")

	var att2ID string
	eventually(t, 5*time.Second, func() bool {
		tl, err := env.st.GetTaskTimeline(context.Background(), taskID, 0, false)
		if err != nil || len(tl.Attempts) < 2 {
			return false
		}
		att2ID = tl.Attempts[1].AttemptID
		return tl.Attempts[1].State == protocol.AttemptSucceeded
	}, "unattended wakeup turn 2 did not succeed")

	drv.mu.Lock()
	newCountAfterReuse := len(drv.newCalls)
	resumeCountAfterReuse := len(drv.resumeCalls)
	drv.mu.Unlock()
	if newCountAfterReuse != 1 || resumeCountAfterReuse != 0 {
		t.Fatalf("expected live in-memory session reuse (1 new, 0 resume), got new=%d resume=%d", newCountAfterReuse, resumeCountAfterReuse)
	}

	rec2, err := env.st.GetAttemptRecord(context.Background(), att2ID)
	if err != nil {
		t.Fatalf("GetAttemptRecord att2: %v", err)
	}

	// 3. Close in-memory session -> ResumeSession path delivers <turn_presence mode="human_present"> on Turn 3.
	if _, err := r.CloseSessionSafely(context.Background(), rec2.WBSessionID); err != nil {
		t.Fatalf("CloseSessionSafely #1: %v", err)
	}
	fResp3, fRaw3 := env.apiReq(http.MethodPost, "/api/tasks/"+taskID+"/followup", protocol.FollowupTaskRequest{
		Message: "Human follow-up via resumed session",
		Mode:    protocol.FollowupModeQueue,
	}, nil)
	if fResp3.StatusCode != http.StatusOK && fResp3.StatusCode != http.StatusCreated && fResp3.StatusCode != http.StatusAccepted {
		t.Fatalf("followup #3 failed (%d): %s", fResp3.StatusCode, string(fRaw3))
	}
	var fBody3 struct {
		Attempt *protocol.AttemptView `json:"attempt"`
	}
	_ = json.Unmarshal(fRaw3, &fBody3)
	if fBody3.Attempt == nil {
		t.Fatalf("expected attempt in followup #3 response: %s", string(fRaw3))
	}
	eventually(t, 5*time.Second, func() bool {
		rec, err := env.st.GetAttemptRecord(context.Background(), fBody3.Attempt.AttemptID)
		return err == nil && rec.State == protocol.AttemptSucceeded
	}, "resumed human turn 3 did not succeed")

	// 4. Close in-memory session and force ResumeSession failure -> cold recovery uses FallbackFreshPrompt
	//    and MUST still deliver <turn_presence mode="human_present"> on Turn 4!
	if _, err := r.CloseSessionSafely(context.Background(), rec2.WBSessionID); err != nil {
		t.Fatalf("CloseSessionSafely #2: %v", err)
	}
	drv.mu.Lock()
	drv.OnResumeSession = func(ctx context.Context, sid acp.SessionId, cwd string) error {
		return errors.New("simulated resume unavailable")
	}
	drv.OnLoadSession = func(ctx context.Context, sid acp.SessionId, cwd string) error {
		return errors.New("simulated load unavailable")
	}
	drv.mu.Unlock()
	fResp4, fRaw4 := env.apiReq(http.MethodPost, "/api/tasks/"+taskID+"/followup", protocol.FollowupTaskRequest{
		Message: "Human follow-up after cold recovery",
		Mode:    protocol.FollowupModeQueue,
	}, nil)
	if fResp4.StatusCode != http.StatusOK && fResp4.StatusCode != http.StatusCreated && fResp4.StatusCode != http.StatusAccepted {
		t.Fatalf("followup #4 failed (%d): %s", fResp4.StatusCode, string(fRaw4))
	}
	var fBody4 struct {
		Attempt *protocol.AttemptView `json:"attempt"`
	}
	_ = json.Unmarshal(fRaw4, &fBody4)
	if fBody4.Attempt == nil {
		t.Fatalf("expected attempt in followup #4 response: %s", string(fRaw4))
	}
	eventually(t, 5*time.Second, func() bool {
		rec, err := env.st.GetAttemptRecord(context.Background(), fBody4.Attempt.AttemptID)
		return err == nil && rec.State == protocol.AttemptSucceeded
	}, "recovered human turn 4 did not succeed")

	mu.Lock()
	gotPrompts := append([]string(nil), prompts...)
	mu.Unlock()
	if len(gotPrompts) != 4 {
		t.Fatalf("expected 4 prompts delivered to driver, got %d", len(gotPrompts))
	}
	if !strings.Contains(gotPrompts[0], `<turn_presence mode="human_present">`) {
		t.Fatalf("turn 1 prompt missing human_present directive:\n%s", gotPrompts[0])
	}
	if !strings.Contains(gotPrompts[1], `<turn_presence mode="subscribed_wakeup">`) {
		t.Fatalf("reused-session turn 2 prompt missing subscribed_wakeup directive:\n%s", gotPrompts[1])
	}
	if !strings.Contains(gotPrompts[2], `<turn_presence mode="human_present">`) {
		t.Fatalf("resumed-session turn 3 prompt missing human_present directive:\n%s", gotPrompts[2])
	}
	if !strings.Contains(gotPrompts[3], `<turn_presence mode="human_present">`) ||
		!strings.Contains(gotPrompts[3], "<session_recovery_opening") {
		t.Fatalf("recovered turn 4 prompt missing human_present directive or recovery opening:\n%s", gotPrompts[3])
	}

	// Ground-truth contextInjection timeline audit:
	// Turns 1..3 (initial, live reuse, warm ResumeSession where FallbackFreshPrompt was unused) MUST emit NO contextInjection;
	// Turn 4 (cold fallback where FallbackFreshPrompt was actually dispatched) MUST attach contextInjection on attempt.state_changed.
	tlFinal, err := env.st.GetTaskTimeline(context.Background(), taskID, 0, false)
	if err != nil || len(tlFinal.Attempts) != 4 {
		t.Fatalf("GetTaskTimeline final: attempts=%d err=%v", len(tlFinal.Attempts), err)
	}
	injByAttempt := map[string]map[string]any{}
	for _, ev := range tlFinal.Events {
		if ev.Kind != protocol.EventAttemptStateChanged {
			continue
		}
		if rawInj, ok := ev.Payload["contextInjection"].(map[string]any); ok {
			injByAttempt[ev.AttemptID] = rawInj
		}
	}
	for i := 0; i < 3; i++ {
		aid := tlFinal.Attempts[i].AttemptID
		if inj, ok := injByAttempt[aid]; ok {
			t.Fatalf("warm/initial turn %d (%s) MUST NOT emit contextInjection, got %+v", i+1, aid, inj)
		}
	}
	inj4, ok := injByAttempt[tlFinal.Attempts[3].AttemptID]
	if !ok {
		t.Fatalf("cold fallback turn 4 (%s) missing contextInjection on attempt.state_changed", tlFinal.Attempts[3].AttemptID)
	}
	if inj4["kind"] != string(protocol.ContextInjectionSessionRecovery) || inj4["reason"] != "resume_fallback" {
		t.Fatalf("unexpected turn 4 contextInjection metadata: %+v", inj4)
	}
	if content, _ := inj4["content"].(string); strings.TrimSpace(content) == "" || strings.Contains(content, "<session_recovery_opening") {
		t.Fatalf("expected trimmed inner content without outer XML tags, got %q", content)
	}
	if units, _ := inj4["units"].(float64); units <= 0 {
		t.Fatalf("expected positive contextInjection units, got %+v", inj4["units"])
	}

	// 5. Cold recovery that fails a pre-send check (WORKTREE_CHECK_FAILED before drv.Prompt)
	//    MUST NOT call drv.Prompt and MUST NOT persist a false-positive contextInjection!
	rec4, err := env.st.GetAttemptRecord(context.Background(), fBody4.Attempt.AttemptID)
	if err != nil {
		t.Fatalf("GetAttemptRecord turn 4: %v", err)
	}
	if _, err := r.CloseSessionSafely(context.Background(), rec4.WBSessionID); err != nil {
		t.Fatalf("CloseSessionSafely #3: %v", err)
	}
	drv.mu.Lock()
	drv.OnNewSession = func(ctx context.Context, cwd, _ string) {
		// Corrupt .git right after prepareWorktree/NewSession so pre-send snapshotWorktree fails.
		_ = os.WriteFile(filepath.Join(cwd, ".git"), []byte("gitdir: /nonexistent/orbit/broken-gitdir\n"), 0o644)
	}
	drv.mu.Unlock()
	fResp5, fRaw5 := env.apiReq(http.MethodPost, "/api/tasks/"+taskID+"/followup", protocol.FollowupTaskRequest{
		Message: "Cold recovery turn failing pre-send worktree check",
		Mode:    protocol.FollowupModeQueue,
	}, nil)
	if fResp5.StatusCode != http.StatusOK && fResp5.StatusCode != http.StatusCreated && fResp5.StatusCode != http.StatusAccepted {
		t.Fatalf("followup #5 failed (%d): %s", fResp5.StatusCode, string(fRaw5))
	}
	var fBody5 struct {
		Attempt *protocol.AttemptView `json:"attempt"`
	}
	_ = json.Unmarshal(fRaw5, &fBody5)
	if fBody5.Attempt == nil {
		t.Fatalf("expected attempt in followup #5 response: %s", string(fRaw5))
	}
	var rec5ErrCode, rec5ErrDetail string
	eventually(t, 5*time.Second, func() bool {
		rec5, rErr := env.st.GetAttemptRecord(context.Background(), fBody5.Attempt.AttemptID)
		if rErr == nil && rec5.State == protocol.AttemptFailed {
			rec5ErrCode = rec5.ErrorCode
			rec5ErrDetail = rec5.ErrorDetail
			return true
		}
		return false
	}, "pre-send failed turn 5 did not fail")
	if rec5ErrCode != "WORKTREE_CHECK_FAILED" {
		t.Fatalf("expected turn 5 errorCode=WORKTREE_CHECK_FAILED, got %q (%s)", rec5ErrCode, rec5ErrDetail)
	}
	mu.Lock()
	promptCountAfter5 := len(prompts)
	mu.Unlock()
	if promptCountAfter5 != 4 {
		t.Fatalf("pre-send failed turn 5 must not dispatch Prompt to driver, got %d prompts", promptCountAfter5)
	}
	tlAfter5, err := env.st.GetTaskTimeline(context.Background(), taskID, 0, false)
	if err != nil {
		t.Fatalf("GetTaskTimeline after turn 5: %v", err)
	}
	for _, ev := range tlAfter5.Events {
		if ev.AttemptID == fBody5.Attempt.AttemptID && ev.Kind == protocol.EventAttemptStateChanged {
			if rawInj, ok := ev.Payload["contextInjection"]; ok && rawInj != nil {
				t.Fatalf("pre-send failed turn 5 MUST NOT persist contextInjection, got %+v", rawInj)
			}
		}
	}
}

func TestExternalMCPMidSessionReattachAndFreshSession(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	cfgDir := t.TempDir()
	mcpJSONPath := filepath.Join(cfgDir, "mcp.json")
	mcpCfg := `{
  "mcpServers": {
    "chrome-devtools": {
      "command": "/usr/bin/env",
      "args": ["node", "chrome-mcp.js"],
      "env": {"DISPLAY": ":0"}
    },
    "postgres-ro": {
      "type": "http",
      "url": "http://127.0.0.1:8090/mcp",
      "headers": {"Authorization": "Bearer red-token"}
    },
    "stream-sse": {
      "type": "sse",
      "url": "http://127.0.0.1:8091/sse"
    },
    "disabled-one": {
      "command": "/bin/echo",
      "disabled": true
    },
    "orbit": {
      "command": "/bin/echo"
    }
  }
}`
	if err := os.WriteFile(mcpJSONPath, []byte(mcpCfg), 0o600); err != nil {
		t.Fatal(err)
	}

	drv := NewFakeAcpDriver()
	var (
		seenMu         sync.Mutex
		newMCPNames    [][]string
		resumeMCPNames [][]string
	)
	extractNames := func(servers []acp.McpServer) []string {
		out := make([]string, 0, len(servers))
		for _, s := range servers {
			switch {
			case s.Stdio != nil:
				out = append(out, s.Stdio.Name)
			case s.Http != nil:
				out = append(out, s.Http.Name)
			case s.Sse != nil:
				out = append(out, s.Sse.Name)
			}
		}
		return out
	}
	drv.OnNewSession = func(ctx context.Context, cwd, systemPromptAppend string) {
		seenMu.Lock()
		newMCPNames = append(newMCPNames, extractNames(runner.SessionMCPServersFromContext(ctx)))
		seenMu.Unlock()
	}
	drv.OnResumeSession = func(ctx context.Context, sid acp.SessionId, cwd string) error {
		seenMu.Lock()
		resumeMCPNames = append(resumeMCPNames, extractNames(runner.SessionMCPServersFromContext(ctx)))
		seenMu.Unlock()
		return nil
	}

	r := env.startRunner("hub-node", "", "", drv, func(c *runner.Config) {
		c.ConfigDir = cfgDir
		c.ReconnectInitialDelay = 250 * time.Millisecond
	})

	if got := r.AvailableMCPNames(); strings.Join(got, ",") != "chrome-devtools,postgres-ro,stream-sse" {
		t.Fatalf("AvailableMCPNames() = %v, want [chrome-devtools postgres-ro stream-sse]", got)
	}

	wt := filepath.Join(env.dataDir, "wt-hub", "mcp-reattach-wt")
	mirror := filepath.Join(env.dataDir, "git", "demo-app.git")
	dispatch := func(d protocol.AttemptDispatchFrame) {
		t.Helper()
		r.HandleDispatch(d)
		if err := r.WaitAttemptDone(context.Background(), d.AttemptID); err != nil {
			t.Fatalf("attempt %s wait failed: %v", d.AttemptID, err)
		}
	}

	// Turn 1: no external MCPs.
	dispatch(protocol.AttemptDispatchFrame{
		AttemptID:      "att_mcp_1",
		TaskID:         "tsk_mcp",
		ProjectID:      "demo-app",
		LeaseToken:     "tok_mcp_1",
		Adapter:        protocol.AdapterAgy,
		WBSessionID:    "ses_mcp_1",
		RepoPath:       env.repoDir,
		WorktreePath:   wt,
		MirrorBarePath: mirror,
		DesiredConfig:  map[string]string{"mode": "auto"},
		Prompt:         "turn 1",
	})
	_, sid1, _, _ := r.SessionStateSnapshot("ses_mcp_1")
	if sid1 == "" {
		t.Fatal("expected provider session after turn 1")
	}

	// Turn 2: attach chrome-devtools mid-session -> closes warm session + resumes same sid with chrome-devtools.
	dispatch(protocol.AttemptDispatchFrame{
		AttemptID:          "att_mcp_2",
		TaskID:             "tsk_mcp",
		ProjectID:          "demo-app",
		LeaseToken:         "tok_mcp_2",
		Adapter:            protocol.AdapterAgy,
		WBSessionID:        "ses_mcp_1",
		ProviderSessionID:  string(sid1),
		ExpectedSessionCWD: wt,
		RepoPath:           env.repoDir,
		WorktreePath:       wt,
		MirrorBarePath:     mirror,
		DesiredConfig:      map[string]string{"mode": "auto", "mcps": "chrome-devtools"},
		Prompt:             "turn 2 with chrome-devtools",
	})

	// Turn 3: same MCP set -> stays warm (no extra CloseSession or ResumeSession).
	dispatch(protocol.AttemptDispatchFrame{
		AttemptID:          "att_mcp_3",
		TaskID:             "tsk_mcp",
		ProjectID:          "demo-app",
		LeaseToken:         "tok_mcp_3",
		Adapter:            protocol.AdapterAgy,
		WBSessionID:        "ses_mcp_1",
		ProviderSessionID:  string(sid1),
		ExpectedSessionCWD: wt,
		RepoPath:           env.repoDir,
		WorktreePath:       wt,
		MirrorBarePath:     mirror,
		DesiredConfig:      map[string]string{"mode": "auto", "mcps": "chrome-devtools"},
		Prompt:             "turn 3 same mcp",
	})

	drv.mu.Lock()
	closesBeforeFresh := len(drv.closeCalls)
	resumesBeforeFresh := len(drv.resumeCalls)
	drv.mu.Unlock()
	if closesBeforeFresh != 1 || resumesBeforeFresh != 1 {
		t.Fatalf("expected exactly 1 close & 1 resume through turn 3, got closes=%d resumes=%d", closesBeforeFresh, resumesBeforeFresh)
	}

	// Turn 4: ForceNewProviderSession opens fresh NewSession attaching postgres-ro; Turn 5 stays warm on it.
	dispatch(protocol.AttemptDispatchFrame{
		AttemptID:               "att_mcp_4_fresh",
		TaskID:                  "tsk_mcp",
		ProjectID:               "demo-app",
		LeaseToken:              "tok_mcp_4",
		Adapter:                 protocol.AdapterAgy,
		WBSessionID:             "ses_mcp_1",
		RepoPath:                env.repoDir,
		WorktreePath:            wt,
		MirrorBarePath:          mirror,
		TriggerKind:             protocol.TriggerFollowup,
		ForceNewProviderSession: true,
		ReuseWorktree:           true,
		DesiredConfig:           map[string]string{"mode": "auto", "mcps": "postgres-ro"},
		Prompt:                  "fresh session with postgres-ro",
	})
	_, sid2, _, _ := r.SessionStateSnapshot("ses_mcp_1")
	if sid2 == "" || sid2 == sid1 {
		t.Fatalf("expected fresh provider session on ForceNewProviderSession, got sid2=%q (sid1=%q)", sid2, sid1)
	}
	dispatch(protocol.AttemptDispatchFrame{
		AttemptID:          "att_mcp_5_post_fresh",
		TaskID:             "tsk_mcp",
		ProjectID:          "demo-app",
		LeaseToken:         "tok_mcp_5",
		Adapter:            protocol.AdapterAgy,
		WBSessionID:        "ses_mcp_1",
		ProviderSessionID:  string(sid2),
		ExpectedSessionCWD: wt,
		RepoPath:           env.repoDir,
		WorktreePath:       wt,
		MirrorBarePath:     mirror,
		DesiredConfig:      map[string]string{"mode": "auto", "mcps": "postgres-ro"},
		Prompt:             "turn 5 warm after fresh session",
	})

	// Turn 7: detach external MCPs -> closes warm session + resumes without external MCPs.
	dispatch(protocol.AttemptDispatchFrame{
		AttemptID:          "att_mcp_7_detach",
		TaskID:             "tsk_mcp",
		ProjectID:          "demo-app",
		LeaseToken:         "tok_mcp_7",
		Adapter:            protocol.AdapterAgy,
		WBSessionID:        "ses_mcp_1",
		ProviderSessionID:  string(sid2),
		ExpectedSessionCWD: wt,
		RepoPath:           env.repoDir,
		WorktreePath:       wt,
		MirrorBarePath:     mirror,
		DesiredConfig:      map[string]string{"mode": "auto"},
		Prompt:             "turn 7 detached",
	})

	seenMu.Lock()
	gotNew := append([][]string(nil), newMCPNames...)
	gotResume := append([][]string(nil), resumeMCPNames...)
	seenMu.Unlock()
	if len(gotNew) != 2 {
		t.Fatalf("expected 2 NewSession calls (turn 1 + turn 5 renew), got %d: %v", len(gotNew), gotNew)
	}
	if !strings.Contains(strings.Join(gotNew[1], ","), "postgres-ro") {
		t.Fatalf("renew NewSession did not attach postgres-ro: %v", gotNew[1])
	}
	if len(gotResume) != 2 {
		t.Fatalf("expected 2 ResumeSession calls (turn 2 attach + turn 7 detach), got %d: %v", len(gotResume), gotResume)
	}
	if !strings.Contains(strings.Join(gotResume[0], ","), "chrome-devtools") {
		t.Fatalf("turn 2 ResumeSession did not attach chrome-devtools: %v", gotResume[0])
	}
	if strings.Contains(strings.Join(gotResume[1], ","), "postgres-ro") || strings.Contains(strings.Join(gotResume[1], ","), "chrome-devtools") {
		t.Fatalf("turn 7 detach ResumeSession still attached external MCP: %v", gotResume[1])
	}

	// Turn 8: requesting an MCP absent from mcp.json fails loudly naming MCP, mcp.json path, and machine ID.
	dispatch(protocol.AttemptDispatchFrame{
		AttemptID:          "att_mcp_8_missing",
		TaskID:             "tsk_mcp",
		ProjectID:          "demo-app",
		LeaseToken:         "tok_mcp_8",
		Adapter:            protocol.AdapterAgy,
		WBSessionID:        "ses_mcp_1",
		ProviderSessionID:  string(sid2),
		ExpectedSessionCWD: wt,
		RepoPath:           env.repoDir,
		WorktreePath:       wt,
		MirrorBarePath:     mirror,
		DesiredConfig:      map[string]string{"mode": "auto", "mcps": "missing-srv"},
		Prompt:             "turn 8 missing",
	})
	_, items, err := r.Outbox().ReadUnacked(context.Background(), "att_mcp_8_missing", 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	var failDetail string
	for _, it := range items {
		if it.FrameType == protocol.OutboxFrameState && it.Payload["state"] == string(protocol.AttemptFailed) {
			if s, ok := it.Payload["errorDetail"].(string); ok {
				failDetail = s
			}
		}
	}
	if !strings.Contains(failDetail, "missing-srv") || !strings.Contains(failDetail, mcpJSONPath) || !strings.Contains(failDetail, "hub-node") {
		t.Fatalf("missing MCP errorDetail = %q, want missing-srv + %s + hub-node", failDetail, mcpJSONPath)
	}
}

func TestRunner_ExternalMCPSessionErrorRedactsSecrets(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name        string
		mcpCfg      string
		desiredMCPs string
		withOrbit   bool
		rejectErr   error
		wantSubs    []string
		forbidSubs  []string
	}{
		{
			name: "redacts_stdio_and_http_secrets_on_rpc_failure",
			mcpCfg: `{
  "mcpServers": {
    "secret-db": {
      "command": "/bin/echo",
      "args": ["postgres://user:SUPER_SECRET_ARG_TOKEN@127.0.0.1:5432/prod"],
      "env": { "API_KEY": "CANARY_ENV_SECRET_999" }
    },
    "secret-http": {
      "type": "http",
      "url": "https://mcp.example.com/rpc?key=CANARY_URL_777",
      "headers": { "Authorization": "Bearer CANARY_HEADER_SECRET_888" }
    }
  }
}`,
			desiredMCPs: "secret-db,secret-http",
			rejectErr: acp.NewRequestError(
				-32603,
				"failed to launch secret-db with postgres://user:SUPER_SECRET_ARG_TOKEN@127.0.0.1:5432/prod",
				map[string]any{
					"env":    "CANARY_ENV_SECRET_999",
					"header": "Bearer CANARY_HEADER_SECRET_888",
					"url":    "https://mcp.example.com/rpc?key=CANARY_URL_777",
				},
			),
			wantSubs: []string{"secret-db", "secret-http", "hub-node", "acp_rpc_error_-32603"},
			forbidSubs: []string{
				"SUPER_SECRET_ARG_TOKEN",
				"CANARY_ENV_SECRET_999",
				"CANARY_HEADER_SECRET_888",
				"CANARY_URL_777",
				"mcp.example.com",
				"postgres://",
			},
		},
		{
			name:        "stream_acp_driver_does_not_retry_without_external_mcp_and_revokes_delegate",
			mcpCfg:      `{"mcpServers":{"chrome-devtools":{"command":"/bin/echo"}}}`,
			desiredMCPs: "chrome-devtools",
			withOrbit:   true,
			rejectErr:   acp.NewInvalidParams("mcpServers unsupported"),
			wantSubs:    []string{"chrome-devtools", "mcp_unsupported"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()

			tmp := t.TempDir()
			cfgDir := filepath.Join(tmp, "cfg")
			if err := os.MkdirAll(cfgDir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(cfgDir, "mcp.json"), []byte(tc.mcpCfg), 0o600); err != nil {
				t.Fatal(err)
			}

			sockPath := "none"
			fakeOrbitBin := ""
			if tc.withOrbit {
				fakeOrbitBin = filepath.Join(tmp, "h8o")
				if err := os.WriteFile(fakeOrbitBin, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
					t.Fatal(err)
				}
				sockDir, err := os.MkdirTemp("", "h8o-rej-")
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
				sockPath = filepath.Join(sockDir, "r.sock")
			}

			agentToRunnerR, agentToRunnerW := io.Pipe()
			runnerToAgentR, runnerToAgentW := io.Pipe()
			defer agentToRunnerR.Close()
			defer agentToRunnerW.Close()
			defer runnerToAgentR.Close()
			defer runnerToAgentW.Close()

			var promptCalled atomic.Bool
			agent := &mcpTestPipeAgent{
				rejectWithMCP: true,
				rejectErr:     tc.rejectErr,
				onPrompt: func(context.Context, acp.PromptRequest) (acp.PromptResponse, error) {
					promptCalled.Store(true)
					return acp.PromptResponse{StopReason: acp.StopReasonEndTurn}, nil
				},
			}
			_ = acp.NewAgentSideConnection(agent, agentToRunnerW, runnerToAgentR)

			drv := runner.NewStreamAcpDriver(runner.AgyDriverConfig{Adapter: protocol.AdapterAgy}, runnerToAgentW, agentToRunnerR)
			r, err := runner.New(ctx, runner.Config{
				MachineID:    "hub-node",
				DataDir:      tmp,
				ConfigDir:    cfgDir,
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
			defer func() { _ = r.Close(context.Background()) }()

			r.HandleDispatch(protocol.AttemptDispatchFrame{
				AttemptID:     "att_pipe_1",
				TaskID:        "tsk_pipe_1",
				ProjectID:     protocol.ScratchProjectID,
				LeaseToken:    "tok_pipe_1",
				Adapter:       protocol.AdapterAgy,
				WBSessionID:   "ses_pipe_1",
				DesiredConfig: map[string]string{"mcps": tc.desiredMCPs},
				Prompt:        "run with external mcp",
			})
			if err := r.WaitAttemptDone(ctx, "att_pipe_1"); err != nil {
				t.Fatal(err)
			}
			agent.mu.Lock()
			newCallCount := len(agent.newCalls)
			agent.mu.Unlock()
			if newCallCount != 1 {
				t.Fatalf("external MCP failure MUST NOT retry with 0 servers, got %d NewSession calls", newCallCount)
			}
			if promptCalled.Load() {
				t.Fatal("Prompt MUST NOT run when external MCP session open fails")
			}
			if tok := r.DelegateTokenForSession("ses_pipe_1"); tok != "" {
				t.Fatalf("expected revoked delegate token after failure, got %q", tok)
			}

			_, items, err := r.Outbox().ReadUnacked(ctx, "att_pipe_1", 0, 100)
			if err != nil {
				t.Fatal(err)
			}
			var failDetail string
			for _, it := range items {
				if it.FrameType == protocol.OutboxFrameState && it.Payload["state"] == string(protocol.AttemptFailed) {
					if s, ok := it.Payload["errorDetail"].(string); ok {
						failDetail = s
					}
				}
			}
			if failDetail == "" {
				t.Fatal("expected AttemptFailed errorDetail in outbox")
			}
			for _, want := range tc.wantSubs {
				if !strings.Contains(failDetail, want) {
					t.Fatalf("errorDetail = %q, want substring %q", failDetail, want)
				}
			}
			for _, forbidden := range tc.forbidSubs {
				if strings.Contains(failDetail, forbidden) {
					t.Fatalf("errorDetail leaked secret %q: %q", forbidden, failDetail)
				}
			}
		})
	}
}

func TestRunner_ExternalMCPPrecheckFailurePreservesWarmDelegate(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	hubSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"children":[]}`))
	}))
	defer hubSrv.Close()

	tmp := t.TempDir()
	cfgDir := filepath.Join(tmp, "cfg")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfgDir, "mcp.json"), []byte(`{"mcpServers":{"chrome-devtools":{"command":"/bin/echo"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	fakeOrbitBin := filepath.Join(tmp, "h8o")
	if err := os.WriteFile(fakeOrbitBin, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	sockDir, err := os.MkdirTemp("", "h8o-pc-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })

	drv := NewFakeAcpDriver()
	var (
		promptMu      sync.Mutex
		promptEntered chan struct{}
		promptRelease chan struct{}
	)
	drv.OnPrompt = func(pctx context.Context, _ *FakeAcpDriver, _ acp.SessionId, _ string) (acp.PromptResponse, error) {
		promptMu.Lock()
		entered := promptEntered
		release := promptRelease
		promptMu.Unlock()
		if entered != nil {
			close(entered)
		}
		if release != nil {
			select {
			case <-release:
			case <-pctx.Done():
				return acp.PromptResponse{}, pctx.Err()
			}
		}
		return acp.PromptResponse{StopReason: acp.StopReasonEndTurn}, nil
	}
	r, err := runner.New(ctx, runner.Config{
		MachineID:    "hub-node",
		HubHTTPURL:   hubSrv.URL,
		BearerToken:  "tok",
		DataDir:      tmp,
		ConfigDir:    cfgDir,
		SocketPath:   filepath.Join(sockDir, "r.sock"),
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

	// Turn 1: opens warm session with built-in Orbit MCP delegate token.
	wt := filepath.Join(tmp, "wt-precheck")
	if err := os.MkdirAll(wt, 0o755); err != nil {
		t.Fatal(err)
	}
	entered1 := make(chan struct{})
	release1 := make(chan struct{})
	promptMu.Lock()
	promptEntered, promptRelease = entered1, release1
	promptMu.Unlock()
	r.HandleDispatch(protocol.AttemptDispatchFrame{
		AttemptID:    "att_pc_1",
		TaskID:       "tsk_pc",
		ProjectID:    protocol.ScratchProjectID,
		LeaseToken:   "l_pc_1",
		Adapter:      protocol.AdapterAgy,
		WBSessionID:  "ses_precheck",
		WorktreePath: wt,
		Prompt:       "turn 1",
	})
	select {
	case <-entered1:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for turn 1 prompt")
	}
	tok1 := r.DelegateTokenForSession("ses_precheck")
	if tok1 == "" {
		t.Fatal("expected non-empty delegate token during turn 1")
	}
	if st, _, _ := r.HandleLocalDelegate(ctx, "list", tok1, []byte(`{}`)); st != http.StatusOK {
		t.Fatalf("during turn 1: delegate list status = %d, want 200", st)
	}
	close(release1)
	if err := r.WaitAttemptDone(ctx, "att_pc_1"); err != nil {
		t.Fatal(err)
	}
	state1, sid1, _, _ := r.SessionStateSnapshot("ses_precheck")
	if state1 != protocol.SessionLive || sid1 == "" {
		t.Fatalf("after turn 1: state=%q sid=%q, want live session", state1, sid1)
	}

	// Turn 2: requests an unconfigured MCP -> catalog precheck fails BEFORE touching the warm session.
	promptMu.Lock()
	promptEntered, promptRelease = nil, nil
	promptMu.Unlock()
	r.HandleDispatch(protocol.AttemptDispatchFrame{
		AttemptID:          "att_pc_2_missing",
		TaskID:             "tsk_pc",
		ProjectID:          protocol.ScratchProjectID,
		LeaseToken:         "l_pc_2",
		Adapter:            protocol.AdapterAgy,
		WBSessionID:        "ses_precheck",
		ProviderSessionID:  string(sid1),
		ExpectedSessionCWD: wt,
		WorktreePath:       wt,
		DesiredConfig:      map[string]string{"mcps": "missing-mcp"},
		Prompt:             "turn 2 missing",
	})
	if err := r.WaitAttemptDone(ctx, "att_pc_2_missing"); err != nil {
		t.Fatal(err)
	}

	state2, sid2, _, _ := r.SessionStateSnapshot("ses_precheck")
	tok2 := r.DelegateTokenForSession("ses_precheck")
	if state2 != protocol.SessionLive || sid2 != sid1 {
		t.Fatalf("after precheck failure: state=%q sid=%q, want SessionLive & unchanged sid=%q", state2, sid2, sid1)
	}
	if tok2 != tok1 {
		t.Fatalf("after precheck failure: delegate token changed/revoked (%q vs %q)", tok2, tok1)
	}

	// Turn 3: user detaches missing-mcp -> reuses the same warm session AND original tok1 remains authorized.
	entered3 := make(chan struct{})
	release3 := make(chan struct{})
	promptMu.Lock()
	promptEntered, promptRelease = entered3, release3
	promptMu.Unlock()
	r.HandleDispatch(protocol.AttemptDispatchFrame{
		AttemptID:          "att_pc_3_recover",
		TaskID:             "tsk_pc",
		ProjectID:          protocol.ScratchProjectID,
		LeaseToken:         "l_pc_3",
		Adapter:            protocol.AdapterAgy,
		WBSessionID:        "ses_precheck",
		ProviderSessionID:  string(sid1),
		ExpectedSessionCWD: wt,
		WorktreePath:       wt,
		Prompt:             "turn 3 recovered",
	})
	select {
	case <-entered3:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for turn 3 prompt")
	}
	if tok3 := r.DelegateTokenForSession("ses_precheck"); tok3 != tok1 {
		t.Fatalf("during turn 3 recovery: delegate token = %q, want original %q", tok3, tok1)
	}
	if st, _, _ := r.HandleLocalDelegate(ctx, "list", tok1, []byte(`{}`)); st != http.StatusOK {
		t.Fatalf("during turn 3 recovery: original delegate token status = %d, want 200", st)
	}
	close(release3)
	if err := r.WaitAttemptDone(ctx, "att_pc_3_recover"); err != nil {
		t.Fatal(err)
	}
	drv.mu.Lock()
	newCalls := len(drv.newCalls)
	closeCalls := len(drv.closeCalls)
	resumeCalls := len(drv.resumeCalls)
	drv.mu.Unlock()
	if newCalls != 1 || closeCalls != 0 || resumeCalls != 0 {
		t.Fatalf("expected warm session reuse across precheck failure, got new=%d close=%d resume=%d", newCalls, closeCalls, resumeCalls)
	}
}

func TestRunner_ExternalMCPRejectionFailsWithoutSilentPrompt(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	tmp := t.TempDir()
	cfgDir := filepath.Join(tmp, "cfg")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfgDir, "mcp.json"), []byte(`{"mcpServers":{"chrome-devtools":{"command":"/bin/echo"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}

	drv := NewFakeAcpDriver()
	drv.SimulateMCPFallback = true
	var promptCalled atomic.Bool
	drv.OnPrompt = func(context.Context, *FakeAcpDriver, acp.SessionId, string) (acp.PromptResponse, error) {
		promptCalled.Store(true)
		return acp.PromptResponse{StopReason: acp.StopReasonEndTurn}, nil
	}

	r, err := runner.New(ctx, runner.Config{
		MachineID:  "hub-node",
		DataDir:    tmp,
		ConfigDir:  cfgDir,
		SocketPath: "none",
		Driver:     drv,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close(context.Background()) }()

	r.HandleDispatch(protocol.AttemptDispatchFrame{
		AttemptID:     "att_rej_fake",
		TaskID:        "tsk_rej_fake",
		ProjectID:     protocol.ScratchProjectID,
		LeaseToken:    "l_rej_2",
		Adapter:       protocol.AdapterAgy,
		WBSessionID:   "ses_rej_fake",
		DesiredConfig: map[string]string{"mcps": "chrome-devtools"},
		Prompt:        "inspect browser",
	})
	if err := r.WaitAttemptDone(ctx, "att_rej_fake"); err != nil {
		t.Fatal(err)
	}
	if promptCalled.Load() {
		t.Fatal("Prompt MUST NOT run when driver reported mcpAttached=false for required external MCP")
	}
	drv.mu.Lock()
	closedCount := len(drv.closeCalls)
	drv.mu.Unlock()
	if closedCount != 1 {
		t.Fatalf("expected opened session to be closed on unattached external MCP, got closeCalls=%d", closedCount)
	}
	_, items, err := r.Outbox().ReadUnacked(ctx, "att_rej_fake", 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	var failDetail string
	for _, it := range items {
		if it.FrameType == protocol.OutboxFrameState && it.Payload["state"] == string(protocol.AttemptFailed) {
			if s, ok := it.Payload["errorDetail"].(string); ok {
				failDetail = s
			}
		}
	}
	if !strings.Contains(failDetail, "chrome-devtools") || !strings.Contains(failDetail, "mcp_unsupported") {
		t.Fatalf("errorDetail = %q, want chrome-devtools + mcp_unsupported", failDetail)
	}
}
