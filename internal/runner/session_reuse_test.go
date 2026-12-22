package runner_test

import (
	"context"
	"encoding/json"
	"net/http"
	"path/filepath"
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
