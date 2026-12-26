package runner_test

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	acp "github.com/coder/acp-go-sdk"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/runner"
)

// ============================================================================
// B1: Runner StopReason adjudication & _scratch vs project delivery enforcement
// ============================================================================
func TestStopReasonsAndScratchVsProjectDelivery(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	drv := NewFakeAcpDriver()

	var step atomic.Int32
	drv.OnPrompt = func(ctx context.Context, d *FakeAcpDriver, sid acp.SessionId, promptText string) (acp.PromptResponse, error) {
		switch step.Add(1) {
		case 1:
			return acp.PromptResponse{StopReason: acp.StopReasonRefusal}, nil
		case 2:
			return acp.PromptResponse{StopReason: acp.StopReasonMaxTokens}, nil
		case 3:
			// _scratch pure chat clean end_turn -> MUST succeed without delivery!
			return acp.PromptResponse{StopReason: acp.StopReasonEndTurn}, nil
		case 4:
			// _scratch with human-rejected tool -> MUST land in needs_verification!
			_, _ = d.AskPermission(ctx, acp.RequestPermissionRequest{
				SessionId: sid,
				ToolCall:  acp.ToolCallUpdate{ToolCallId: "tc-rej-scratch", Name: acp.PatchSet("run_command")},
				Options: []acp.PermissionOption{
					{OptionId: "allow_once", Name: "Allow", Kind: acp.PermissionOptionKindAllowOnce},
					{OptionId: "reject_once", Name: "Reject", Kind: acp.PermissionOptionKindRejectOnce},
				},
			})
			return acp.PromptResponse{StopReason: acp.StopReasonEndTurn}, nil
		case 5:
			// demo-app read-only project turn without file edits -> MUST succeed cleanly without manual orbit deliver!
			return acp.PromptResponse{StopReason: acp.StopReasonEndTurn}, nil
		default:
			// demo-app project turn that modifies a file WITHOUT calling orbit deliver -> Orbit auto-packages a delivery!
			d.mu.Lock()
			cwd := d.sessionCWD[sid]
			d.mu.Unlock()
			if cwd != "" {
				_ = os.WriteFile(filepath.Join(cwd, "auto_wrapup.txt"), []byte("wrapped by orbit infra\n"), 0o644)
			}
			return acp.PromptResponse{StopReason: acp.StopReasonEndTurn}, nil
		}
	}

	env.startRunner("hub-node", "", "", drv, nil)

	// 1. Refusal -> failed (ABNORMAL_STOP_REASON)
	_, raw := env.apiReq(http.MethodPost, "/api/projects/_scratch/tasks", protocol.CreateTaskRequest{Goal: "refuse me"}, nil)
	var c1 protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &c1)
	eventually(t, 3*time.Second, func() bool {
		rec, err := env.st.GetAttemptRecord(context.Background(), c1.Attempt.AttemptID)
		return err == nil && rec.State == protocol.AttemptFailed && rec.ErrorCode == "ABNORMAL_STOP_REASON"
	}, "refusal did not fail with ABNORMAL_STOP_REASON")

	// 2. MaxTokens -> failed (ABNORMAL_STOP_REASON)
	_, raw = env.apiReq(http.MethodPost, "/api/projects/_scratch/tasks", protocol.CreateTaskRequest{Goal: "max tokens"}, nil)
	var c2 protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &c2)
	eventually(t, 3*time.Second, func() bool {
		rec, err := env.st.GetAttemptRecord(context.Background(), c2.Attempt.AttemptID)
		return err == nil && rec.State == protocol.AttemptFailed && rec.ErrorCode == "ABNORMAL_STOP_REASON"
	}, "max_tokens did not fail with ABNORMAL_STOP_REASON")

	// 3. _scratch clean end_turn -> succeeded without delivery
	_, raw = env.apiReq(http.MethodPost, "/api/projects/_scratch/tasks", protocol.CreateTaskRequest{Goal: "just chat"}, nil)
	var c3 protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &c3)
	eventually(t, 3*time.Second, func() bool {
		rec, err := env.st.GetAttemptRecord(context.Background(), c3.Attempt.AttemptID)
		return err == nil && rec.State == protocol.AttemptSucceeded
	}, "_scratch clean chat did not succeed")

	// 4. _scratch with rejected permission -> needs_verification
	_, raw = env.apiReq(http.MethodPost, "/api/projects/_scratch/tasks", protocol.CreateTaskRequest{
		Goal: "reject tool", Config: map[string]string{"mode": "default"},
	}, nil)
	var c4 protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &c4)
	var ap4 protocol.ApprovalView
	eventually(t, 3*time.Second, func() bool {
		list, _ := env.st.ListApprovals(context.Background(), protocol.ApprovalPending)
		if len(list) == 1 {
			ap4 = list[0]
			return true
		}
		return false
	}, "approval for c4 not created")
	env.apiReq(http.MethodPost, "/api/approvals/"+ap4.ApprovalID+"/decide", protocol.DecideApprovalRequest{
		OptionID: "reject_once", ExpectedAttemptID: c4.Attempt.AttemptID, ExpectedPayloadSHA256: ap4.PayloadSHA256,
	}, nil)
	eventually(t, 3*time.Second, func() bool {
		rec, err := env.st.GetAttemptRecord(context.Background(), c4.Attempt.AttemptID)
		return err == nil && rec.State == protocol.AttemptNeedsVerification
	}, "_scratch rejected tool did not land in needs_verification")

	// 5. Real project demo-app read-only turn without file edits -> succeeds cleanly without manual orbit deliver
	_, raw = env.apiReq(http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{Goal: "explain architecture"}, nil)
	var c5 protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &c5)
	eventually(t, 3*time.Second, func() bool {
		rec, err := env.st.GetAttemptRecord(context.Background(), c5.Attempt.AttemptID)
		return err == nil && rec.State == protocol.AttemptSucceeded
	}, "demo-app read-only turn did not succeed cleanly")

	// 6. Real project demo-app editing a file WITHOUT running orbit deliver -> Orbit infra auto-packages delivery & succeeds!
	_, raw = env.apiReq(http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{Goal: "create auto_wrapup.txt"}, nil)
	var c6 protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &c6)
	eventually(t, 5*time.Second, func() bool {
		rec, err := env.st.GetAttemptRecord(context.Background(), c6.Attempt.AttemptID)
		return err == nil && rec.State == protocol.AttemptSucceeded && rec.OutputDeliveryID != ""
	}, "demo-app edit turn did not auto-package delivery and succeed")
}

// ============================================================================
// B2: `deliver --final` during in-flight Prompt() & active workers isolation
// ============================================================================
func TestFinalDeliverDuringInFlightPromptAndActiveWorkersIsolation(t *testing.T) {
	t.Parallel()
	t.Run("DeferFinalUntilInFlightPromptReturns", func(t *testing.T) {
		t.Parallel()
		env := newTestEnv(t)
		drv := NewFakeAcpDriver()

		var r *runner.Runner
		var att1ID string
		var mu sync.Mutex
		deliverDone := make(chan runner.LocalDeliverResponse, 1)
		releasePrompt1 := make(chan struct{})
		prompt2Started := make(chan acp.SessionId, 1)
		var promptNum atomic.Int32

		drv.OnPrompt = func(ctx context.Context, d *FakeAcpDriver, sid acp.SessionId, promptText string) (acp.PromptResponse, error) {
			if promptNum.Add(1) == 1 {
				// Simulate agent running `orbit deliver --final` INSIDE Prompt() before returning!
				mu.Lock()
				aid := att1ID
				runRef := r
				mu.Unlock()
				eventually(t, 2*time.Second, func() bool {
					rec, err := env.st.GetAttemptRecord(context.Background(), aid)
					return err == nil && rec.WorktreePath != ""
				}, "worktree path not set")
				rec, _ := env.st.GetAttemptRecord(context.Background(), aid)
				_ = os.WriteFile(filepath.Join(rec.WorktreePath, "app.go"), []byte("package main\n// inflight final\nfunc main() {}\n"), 0o644)
				resp, err := runRef.HandleLocalDeliver(context.Background(), runner.LocalDeliverRequest{
					AttemptID: aid, Summary: "delivered inside prompt", Final: true,
				})
				if err != nil {
					t.Errorf("HandleLocalDeliver inside prompt failed: %v", err)
				}
				deliverDone <- resp
				<-releasePrompt1
				return acp.PromptResponse{StopReason: acp.StopReasonEndTurn}, nil
			}
			prompt2Started <- sid
			return acp.PromptResponse{StopReason: acp.StopReasonEndTurn}, nil
		}

		r = env.startRunner("hub-node", "", "", drv, nil)
		_, raw := env.apiReq(http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{Goal: "inflight test"}, nil)
		var cr protocol.CreateTaskResponse
		_ = json.Unmarshal(raw, &cr)
		mu.Lock()
		att1ID = cr.Attempt.AttemptID
		mu.Unlock()

		// Queue followup so Hub would try to dispatch immediately if att_1 finalized too early!
		env.apiReq(http.MethodPost, "/api/tasks/"+cr.Task.TaskID+"/followup", protocol.FollowupTaskRequest{
			Message: "turn 2", Mode: protocol.FollowupModeQueue,
		}, nil)

		dlvResp := <-deliverDone
		if dlvResp.Finalized {
			t.Fatalf("deliver --final MUST defer finalization while Prompt() is still executing, got Finalized=true")
		}
		// While prompt 1 is still blocked, prompt 2 MUST NOT have started!
		time.Sleep(80 * time.Millisecond)
		if promptNum.Load() != 1 {
			t.Fatalf("Turn 2 started while Turn 1 Prompt() was still in-flight!")
		}

		// Now let Prompt 1 return -> att_1 finalizes cleanly to succeeded AND Turn 2 starts!
		close(releasePrompt1)
		eventually(t, 3*time.Second, func() bool {
			rec, err := env.st.GetAttemptRecord(context.Background(), cr.Attempt.AttemptID)
			return err == nil && rec.State == protocol.AttemptSucceeded
		}, "att_1 did not finalize to succeeded after Prompt() returned")

		select {
		case <-prompt2Started:
		case <-time.After(3 * time.Second):
			t.Fatal("Turn 2 did not start after att_1 deferred finalization completed")
		}
	})

	t.Run("FinalDeliverOrCancelWithActiveSwarmWorkersIsolatesOldSession", func(t *testing.T) {
		t.Parallel()
		env := newTestEnv(t)
		drv := NewFakeAcpDriver()

		var sids []acp.SessionId
		var sidMu sync.Mutex
		drv.OnPrompt = func(ctx context.Context, d *FakeAcpDriver, sid acp.SessionId, promptText string) (acp.PromptResponse, error) {
			sidMu.Lock()
			sids = append(sids, sid)
			n := len(sids)
			sidMu.Unlock()
			if n == 1 {
				_ = d.EmitUpdate(ctx, sid, acp.SessionUpdate{
					ToolCall: &acp.SessionUpdateToolCall{
						ToolCallId: "tc-b2-worker",
						Name:       acp.Ptr("swarm"),
						Status:     acp.ToolCallStatusCompleted,
						RawInput:   json.RawMessage(`{"action":"add","name":"still-busy"}`),
					},
				})
			}
			return acp.PromptResponse{StopReason: acp.StopReasonEndTurn}, nil
		}

		r := env.startRunner("hub-node", "", "", drv, nil)
		_, raw := env.apiReq(http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{Goal: "swarm early final"}, nil)
		var cr protocol.CreateTaskResponse
		_ = json.Unmarshal(raw, &cr)

		eventually(t, 3*time.Second, func() bool {
			rec, err := env.st.GetAttemptRecord(context.Background(), cr.Attempt.AttemptID)
			return err == nil && rec.State == protocol.AttemptSwarmMonitoring
		}, "did not enter swarm_monitoring")

		// Deliver --final WHILE still-busy worker is STILL active -> MUST isolate & close old SID!
		rec, _ := env.st.GetAttemptRecord(context.Background(), cr.Attempt.AttemptID)
		_ = os.WriteFile(filepath.Join(rec.WorktreePath, "app.go"), []byte("package main\n// early final\nfunc main() {}\n"), 0o644)
		dlv, err := r.HandleLocalDeliver(context.Background(), runner.LocalDeliverRequest{
			AttemptID: cr.Attempt.AttemptID, Summary: "early final with active worker", Final: true,
		})
		if err != nil || !dlv.Finalized {
			t.Fatalf("HandleLocalDeliver failed: resp=%+v err=%v", dlv, err)
		}
		eventually(t, 3*time.Second, func() bool {
			r2, err := env.st.GetAttemptRecord(context.Background(), cr.Attempt.AttemptID)
			return err == nil && r2.State == protocol.AttemptSucceeded
		}, "att_1 did not succeed")

		// Verify CloseSession was called on sids[0] and Turn 2 gets a BRAND NEW SID!
		drv.mu.Lock()
		closed := len(drv.closeCalls)
		drv.mu.Unlock()
		if closed == 0 {
			t.Fatal("expected CloseSession called to isolate old SID when finalizing with active swarm workers")
		}
		env.apiReq(http.MethodPost, "/api/tasks/"+cr.Task.TaskID+"/followup", protocol.FollowupTaskRequest{
			Message: "next turn", Mode: protocol.FollowupModeQueue,
		}, nil)
		eventually(t, 3*time.Second, func() bool {
			sidMu.Lock()
			defer sidMu.Unlock()
			return len(sids) == 2 && sids[0] != sids[1]
		}, "Turn 2 illegally reused isolated old provider session!")
	})
}

func TestInFlightFinalCannotOverrideRefusalStopReason(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	drv := NewFakeAcpDriver()
	var runRef *runner.Runner
	var attID atomic.Value

	drv.OnPrompt = func(ctx context.Context, d *FakeAcpDriver, sid acp.SessionId, promptText string) (acp.PromptResponse, error) {
		eventually(t, 2*time.Second, func() bool {
			id, _ := attID.Load().(string)
			if id == "" {
				return false
			}
			rec, err := env.st.GetAttemptRecord(context.Background(), id)
			return err == nil && rec.WorktreePath != ""
		}, "worktree not ready")
		rec, _ := env.st.GetAttemptRecord(context.Background(), attID.Load().(string))
		_ = os.WriteFile(filepath.Join(rec.WorktreePath, "app.go"), []byte("package main\n// refusal after deliver\nfunc main() {}\n"), 0o644)
		if _, err := runRef.HandleLocalDeliver(context.Background(), runner.LocalDeliverRequest{
			AttemptID: rec.AttemptID, Summary: "early final", Final: true,
		}); err != nil {
			t.Errorf("HandleLocalDeliver failed: %v", err)
		}
		// Agent then terminates with abnormal StopReasonRefusal!
		return acp.PromptResponse{StopReason: acp.StopReasonRefusal}, nil
	}

	runRef = env.startRunner("hub-node", "", "", drv, nil)
	_, raw := env.apiReq(http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{Goal: "refusal after final"}, nil)
	var cr protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &cr)
	attID.Store(cr.Attempt.AttemptID)

	eventually(t, 3*time.Second, func() bool {
		rec, err := env.st.GetAttemptRecord(context.Background(), cr.Attempt.AttemptID)
		return err == nil && rec.State == protocol.AttemptFailed && rec.ErrorCode == "ABNORMAL_STOP_REASON"
	}, "in-flight --final improperly overrode StopReasonRefusal into succeeded")
}
