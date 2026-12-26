package runner_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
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
}
