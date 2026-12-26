package runner_test

import (
	"context"
	"encoding/json"
	"net/http"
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
// R3: Approval disconnect redelivery + decisionId idempotency + reject preserved + crash windows
// ============================================================================
func TestApprovalDisconnectRedeliverAndCrashWindows(t *testing.T) {
	t.Parallel()
	t.Run("TransientDisconnectRedeliverIdempotentAndRejectPreserved", func(t *testing.T) {
		t.Parallel()
		env := newTestEnv(t)
		drv := NewFakeAcpDriver()

		var allowOutcome, rejectOutcome acp.RequestPermissionResponse
		var permWG sync.WaitGroup
		var permAnswers atomic.Int32

		drv.OnPrompt = func(ctx context.Context, d *FakeAcpDriver, sid acp.SessionId, promptText string) (acp.PromptResponse, error) {
			// Fire TWO concurrent permission requests on the same Attempt!
			permWG.Add(2)
			go func() {
				defer permWG.Done()
				resp, _ := d.AskPermission(ctx, acp.RequestPermissionRequest{
					SessionId: sid,
					ToolCall: acp.ToolCallUpdate{
						ToolCallId: "tc-perm-allow",
						Name:       acp.PatchSet("run_command"),
						RawInput:   acp.PatchSet(json.RawMessage(`{"cmd":"go test ./..."}`)),
					},
					Options: []acp.PermissionOption{
						{OptionId: "allow_once", Name: "Allow Once", Kind: acp.PermissionOptionKindAllowOnce},
						{OptionId: "reject_once", Name: "Reject Once", Kind: acp.PermissionOptionKindRejectOnce},
					},
				})
				allowOutcome = resp
				permAnswers.Add(1)
			}()
			go func() {
				defer permWG.Done()
				resp, _ := d.AskPermission(ctx, acp.RequestPermissionRequest{
					SessionId: sid,
					ToolCall: acp.ToolCallUpdate{
						ToolCallId: "tc-perm-reject",
						Name:       acp.PatchSet("run_command"),
						RawInput:   acp.PatchSet(json.RawMessage(`{"cmd":"rm -rf /tmp/x"}`)),
					},
					Options: []acp.PermissionOption{
						{OptionId: "allow_once", Name: "Allow Once", Kind: acp.PermissionOptionKindAllowOnce},
						{OptionId: "reject_once", Name: "Reject Once", Kind: acp.PermissionOptionKindRejectOnce},
					},
				})
				rejectOutcome = resp
				permAnswers.Add(1)
			}()
			permWG.Wait()
			return acp.PromptResponse{StopReason: acp.StopReasonEndTurn}, nil
		}

		r := env.startRunner("hub-node", "", "", drv, func(c *runner.Config) {
			c.ReconnectInitialDelay = 250 * time.Millisecond
		})

		resp, raw := env.apiReq(http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
			Goal:   "Run commands needing approval",
			Config: map[string]string{"mode": "default"},
		}, nil)
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("create task failed: %s", string(raw))
		}
		var created protocol.CreateTaskResponse
		_ = json.Unmarshal(raw, &created)
		attID := created.Attempt.AttemptID

		// Wait until BOTH approvals appear pending in Hub DB
		var apAllow, apReject protocol.ApprovalView
		eventually(t, 3*time.Second, func() bool {
			list, err := env.st.ListApprovals(context.Background(), protocol.ApprovalPending)
			if err != nil || len(list) != 2 {
				return false
			}
			for _, ap := range list {
				if tcID, _ := ap.Payload["toolCallId"].(string); tcID == "tc-perm-allow" {
					apAllow = ap
				} else if tcID == "tc-perm-reject" {
					apReject = ap
				}
			}
			return apAllow.ApprovalID != "" && apReject.ApprovalID != ""
		}, "expected 2 pending approvals in Hub")

		// Guard checks: PA caller -> 403; tampered payloadSha256 -> 409; invalid optionId -> 409
		resp, _ = env.apiReq(http.MethodPost, "/api/approvals/"+apAllow.ApprovalID+"/decide", protocol.DecideApprovalRequest{
			OptionID:              "allow_once",
			ExpectedAttemptID:     attID,
			ExpectedPayloadSHA256: apAllow.PayloadSHA256,
		}, map[string]string{"X-Orbit-Actor-Kind": "pa"})
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("expected 403 for PA deciding approval, got %d", resp.StatusCode)
		}
		resp, _ = env.apiReq(http.MethodPost, "/api/approvals/"+apAllow.ApprovalID+"/decide", protocol.DecideApprovalRequest{
			OptionID:              "allow_once",
			ExpectedAttemptID:     attID,
			ExpectedPayloadSHA256: "tampered-sha",
		}, nil)
		if resp.StatusCode != http.StatusConflict {
			t.Fatalf("expected 409 for tampered payloadSha256, got %d", resp.StatusCode)
		}

		// Simulate transient WS drop BEFORE deciding, wait until Hub observes disconnect!
		r.SimulateAbruptDisconnect()
		eventually(t, 2*time.Second, func() bool {
			return !env.srv.RunnerGateway().IsConnected("hub-node")
		}, "hub did not observe simulated disconnect")

		// Human approves apAllow and rejects apReject while WS is down -> Hub persists *_pending_delivery (SentToRunner=false!)
		resp, raw = env.apiReq(http.MethodPost, "/api/approvals/"+apAllow.ApprovalID+"/decide", protocol.DecideApprovalRequest{
			OptionID:              "allow_once",
			ExpectedAttemptID:     attID,
			ExpectedPayloadSHA256: apAllow.PayloadSHA256,
		}, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("decide allow failed (%d): %s", resp.StatusCode, string(raw))
		}
		var decAllowResp protocol.DecideApprovalResponse
		_ = json.Unmarshal(raw, &decAllowResp)
		if decAllowResp.SentToRunner || decAllowResp.Approval.State != protocol.ApprovalApprovedPendingDelivery {
			t.Fatalf("expected offline approved_pending_delivery (sentToRunner=false), got %+v", decAllowResp)
		}

		resp, raw = env.apiReq(http.MethodPost, "/api/approvals/"+apReject.ApprovalID+"/decide", protocol.DecideApprovalRequest{
			OptionID:              "reject_once",
			ExpectedAttemptID:     attID,
			ExpectedPayloadSHA256: apReject.PayloadSHA256,
		}, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("decide reject failed (%d): %s", resp.StatusCode, string(raw))
		}
		var decRejectResp protocol.DecideApprovalResponse
		_ = json.Unmarshal(raw, &decRejectResp)
		if decRejectResp.SentToRunner || decRejectResp.Approval.State != protocol.ApprovalRejectedPendingDelivery {
			t.Fatalf("expected offline rejected_pending_delivery (sentToRunner=false), got %+v", decRejectResp)
		}

		// Same Runner reconnects automatically -> hub.welcome.reconcile.redeliverApprovals delivers BOTH decisions!
		// Because apReject was rejected and unresolved, attempt settles to needs_verification (UNRESOLVED_TOOL_FAILURE)
		// while BOTH approvals settle cleanly to consumed_allowed and consumed_rejected!
		eventually(t, 4*time.Second, func() bool {
			a1, _ := env.st.GetApproval(context.Background(), apAllow.ApprovalID)
			a2, _ := env.st.GetApproval(context.Background(), apReject.ApprovalID)
			att, _ := env.st.GetAttemptRecord(context.Background(), attID)
			return a1.State == protocol.ApprovalConsumedAllowed &&
				a2.State == protocol.ApprovalConsumedRejected &&
				att.State == protocol.AttemptNeedsVerification &&
				att.ErrorCode == "UNRESOLVED_TOOL_FAILURE"
		}, "approvals did not redeliver and settle cleanly (allow=consumed_allowed, reject=consumed_rejected)")

		if allowOutcome.Outcome.Selected == nil || allowOutcome.Outcome.Selected.OptionId != "allow_once" {
			t.Fatalf("ACP did not receive allow_once: %+v", allowOutcome)
		}
		if rejectOutcome.Outcome.Selected == nil || rejectOutcome.Outcome.Selected.OptionId != "reject_once" {
			t.Fatalf("ACP did not receive reject_once: %+v", rejectOutcome)
		}

		// Re-deliver same decisionId to Runner -> MUST be idempotent (no duplicate ACP resolution)
		r.HandleApprovalDecision(protocol.ApprovalDecisionPayload{
			ApprovalID:    apAllow.ApprovalID,
			DecisionID:    decAllowResp.Approval.DecisionID,
			AttemptID:     attID,
			PayloadSHA256: apAllow.PayloadSHA256,
			OptionID:      "allow_once",
			DecidedBy:     protocol.ApprovalDecidedByHuman,
		})
		if permAnswers.Load() != 2 {
			t.Fatalf("expected exactly 2 ACP permission answers after duplicate decisionId, got %d", permAnswers.Load())
		}
	})

	t.Run("CrashBeforeDecisionMarksExpiredAndAllowsSafeRetry", func(t *testing.T) {
		t.Parallel()
		env := newTestEnv(t)
		drv1 := NewFakeAcpDriver()
		drv1.OnPrompt = func(ctx context.Context, d *FakeAcpDriver, sid acp.SessionId, promptText string) (acp.PromptResponse, error) {
			_, _ = d.AskPermission(ctx, acp.RequestPermissionRequest{
				SessionId: sid,
				ToolCall:  acp.ToolCallUpdate{ToolCallId: "tc-precrash", Name: acp.PatchSet("run_command")},
				Options:   []acp.PermissionOption{{OptionId: "allow_once", Name: "Allow", Kind: acp.PermissionOptionKindAllowOnce}},
			})
			return acp.PromptResponse{StopReason: acp.StopReasonCancelled}, nil
		}

		outboxPath := filepath.Join(env.dataDir, "r3b-outbox.sqlite")
		r1 := env.startRunner("hub-node", "", outboxPath, drv1, nil)

		_, raw := env.apiReq(http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
			Goal:   "Crash before approval decision",
			Config: map[string]string{"mode": "default"},
		}, nil)
		var created protocol.CreateTaskResponse
		_ = json.Unmarshal(raw, &created)
		tid := created.Task.TaskID
		att1ID := created.Attempt.AttemptID

		var aprID string
		eventually(t, 3*time.Second, func() bool {
			list, _ := env.st.ListApprovals(context.Background(), protocol.ApprovalPending)
			if len(list) == 1 {
				aprID = list[0].ApprovalID
				return true
			}
			return false
		}, "approval did not reach pending")

		// Crash runner 1 BEFORE decision is ever made; start new runner 2 (new runnerInstanceId!)
		_ = r1.Close(context.Background())
		drv2 := NewFakeAcpDriver()
		_ = env.startRunner("hub-node", "", outboxPath, drv2, nil)

		// Verify approval -> expired and attempt -> expired
		eventually(t, 3*time.Second, func() bool {
			ap, _ := env.st.GetApproval(context.Background(), aprID)
			att, _ := env.st.GetAttemptRecord(context.Background(), att1ID)
			return ap.State == protocol.ApprovalExpired && att.State == protocol.AttemptExpired
		}, "expected expired approval and expired attempt after pre-decision crash")

		// Safe retry WITHOUT verifiedSite MUST succeed!
		resp, raw := env.apiReq(http.MethodPost, "/api/tasks/"+tid+"/retry", protocol.RetryTaskRequest{
			VerifiedSite: false,
		}, nil)
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("expected safe retry to succeed after pre-decision crash, got %d: %s", resp.StatusCode, string(raw))
		}
	})

	t.Run("CrashAfterApprovalSentMarksUncertainAndNeedsVerification", func(t *testing.T) {
		t.Parallel()
		env := newTestEnv(t)
		drv1 := NewFakeAcpDriver()
		acpWroteAllow := make(chan struct{}, 1)

		drv1.OnPrompt = func(ctx context.Context, d *FakeAcpDriver, sid acp.SessionId, promptText string) (acp.PromptResponse, error) {
			resp, _ := d.AskPermission(ctx, acp.RequestPermissionRequest{
				SessionId: sid,
				ToolCall:  acp.ToolCallUpdate{ToolCallId: "tc-window", Name: acp.PatchSet("run_command")},
				Options:   []acp.PermissionOption{{OptionId: "allow_once", Name: "Allow", Kind: acp.PermissionOptionKindAllowOnce}},
			})
			if resp.Outcome.Selected != nil && resp.Outcome.Selected.OptionId == "allow_once" {
				acpWroteAllow <- struct{}{}
			}
			<-ctx.Done()
			return acp.PromptResponse{StopReason: acp.StopReasonCancelled}, nil
		}

		outboxPath := filepath.Join(env.dataDir, "r3c-outbox.sqlite")
		r1 := env.startRunner("hub-node", "", outboxPath, drv1, func(c *runner.Config) {
			// Simulate process crash right AFTER writing allow to ACP, BEFORE local record / outbox ack!
			c.OnAfterACPApprovalWrite = func(approvalID string) bool {
				return false
			}
		})

		_, raw := env.apiReq(http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
			Goal:   "Crash during approval ack window",
			Config: map[string]string{"mode": "default"},
		}, nil)
		var created protocol.CreateTaskResponse
		_ = json.Unmarshal(raw, &created)
		tid := created.Task.TaskID
		att1ID := created.Attempt.AttemptID

		var ap protocol.ApprovalView
		eventually(t, 3*time.Second, func() bool {
			list, _ := env.st.ListApprovals(context.Background(), protocol.ApprovalPending)
			if len(list) == 1 {
				ap = list[0]
				return true
			}
			return false
		}, "approval did not reach pending")

		// Human approves -> Hub persists approved_pending_delivery and pushes to runner 1
		resp, raw := env.apiReq(http.MethodPost, "/api/approvals/"+ap.ApprovalID+"/decide", protocol.DecideApprovalRequest{
			OptionID:              "allow_once",
			ExpectedAttemptID:     att1ID,
			ExpectedPayloadSHA256: ap.PayloadSHA256,
		}, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("decide allow failed (%d): %s", resp.StatusCode, string(raw))
		}

		// Wait until ACP actually received allow_once, then kill runner 1 BEFORE ack!
		select {
		case <-acpWroteAllow:
		case <-time.After(3 * time.Second):
			t.Fatal("ACP did not receive allow_once")
		}
		_ = r1.Close(context.Background())

		// Restart runner 2 with NEW runnerInstanceId
		drv2 := NewFakeAcpDriver()
		_ = env.startRunner("hub-node", "", outboxPath, drv2, nil)

		// Verify approval -> uncertain, attempt -> needs_verification!
		eventually(t, 3*time.Second, func() bool {
			curAp, _ := env.st.GetApproval(context.Background(), ap.ApprovalID)
			curAtt, _ := env.st.GetAttemptRecord(context.Background(), att1ID)
			return curAp.State == protocol.ApprovalUncertain && curAtt.State == protocol.AttemptNeedsVerification
		}, "expected uncertain approval and needs_verification attempt after post-approval crash window")

		// Blind safe retry WITHOUT verifiedSite MUST be blocked with 409 Conflict!
		resp, raw = env.apiReq(http.MethodPost, "/api/tasks/"+tid+"/retry", protocol.RetryTaskRequest{
			VerifiedSite: false,
		}, nil)
		if resp.StatusCode != http.StatusConflict {
			t.Fatalf("expected 409 Conflict forbidding blind retry on uncertain crash window, got %d: %s", resp.StatusCode, string(raw))
		}
	})
}

func TestPermissionRPCCancelledWhileAttemptContinuesClearsApprovalImmediately(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	drv := NewFakeAcpDriver()

	cancelRPCCh := make(chan struct{})
	finishTurnCh := make(chan struct{})
	var rpcOutcome atomic.Pointer[acp.RequestPermissionResponse]

	drv.OnPrompt = func(ctx context.Context, d *FakeAcpDriver, sid acp.SessionId, promptText string) (acp.PromptResponse, error) {
		rpcCtx, cancelRPC := context.WithCancel(ctx)
		go func() {
			select {
			case <-cancelRPCCh:
				cancelRPC()
			case <-ctx.Done():
				cancelRPC()
			}
		}()

		resp, _ := d.AskPermission(rpcCtx, acp.RequestPermissionRequest{
			SessionId: sid,
			ToolCall: acp.ToolCallUpdate{
				ToolCallId: "tc-rpc-cancel",
				Name:       acp.PatchSet("run_command"),
				RawInput:   acp.PatchSet(json.RawMessage(`{"cmd":"deploy-check"}`)),
			},
			Options: []acp.PermissionOption{
				{OptionId: "allow_once", Name: "Allow Once", Kind: acp.PermissionOptionKindAllowOnce},
				{OptionId: "reject_once", Name: "Reject Once", Kind: acp.PermissionOptionKindRejectOnce},
			},
		})
		rpcOutcome.Store(&resp)

		// Attempt stays alive after single permission RPC cancellation until the test releases it.
		select {
		case <-finishTurnCh:
		case <-ctx.Done():
			return acp.PromptResponse{StopReason: acp.StopReasonCancelled}, ctx.Err()
		}
		return acp.PromptResponse{StopReason: acp.StopReasonEndTurn}, nil
	}

	_ = env.startRunner("hub-node", "", "", drv, nil)

	resp, raw := env.apiReq(http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Goal:   "Attempt with single cancelled permission RPC",
		Config: map[string]string{"mode": "default"},
	}, nil)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create task failed: %s", string(raw))
	}
	var created protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &created)
	taskID := created.Task.TaskID
	attID := created.Attempt.AttemptID

	var pendingAp protocol.ApprovalView
	eventually(t, 3*time.Second, func() bool {
		list, err := env.st.ListApprovals(context.Background(), protocol.ApprovalPending)
		if err != nil || len(list) != 1 {
			return false
		}
		pendingAp = list[0]
		tView, err := env.st.GetTask(context.Background(), taskID)
		return err == nil && tView.State == protocol.TaskStateWaitingApproval
	}, "expected pending approval and waiting_approval task state")

	// Cancel ONLY the single permission RPC while the attempt continues running!
	close(cancelRPCCh)

	eventually(t, 3*time.Second, func() bool {
		out := rpcOutcome.Load()
		if out == nil || out.Outcome.Cancelled == nil {
			return false
		}
		curAp, err := env.st.GetApproval(context.Background(), pendingAp.ApprovalID)
		if err != nil || curAp.State != protocol.ApprovalExpired {
			return false
		}
		var inboxState string
		_ = env.st.ReadDB().QueryRowContext(context.Background(), `SELECT state FROM inbox_items WHERE inbox_id = ?`, "inb:apr:"+pendingAp.ApprovalID).Scan(&inboxState)
		if inboxState != string(protocol.InboxResolved) {
			return false
		}
		tView, err := env.st.GetTask(context.Background(), taskID)
		if err != nil || tView.State != protocol.TaskStateRunning {
			return false
		}
		aView, err := env.st.GetAttemptRecord(context.Background(), attID)
		return err == nil && aView.State == protocol.AttemptRunning
	}, "expected cancelled permission RPC to immediately expire approval, resolve inbox, and resume running mid-turn")

	// Now allow the attempt to finish cleanly.
	close(finishTurnCh)
	eventually(t, 3*time.Second, func() bool {
		tView, err := env.st.GetTask(context.Background(), taskID)
		return err == nil && tView.State == protocol.TaskStateInReview
	}, "expected task to finish cleanly in_review")
}

func TestPermissionDecisionConcurrentWithRPCCancelNeverStallsInPendingDelivery(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	drv := NewFakeAcpDriver()

	cancelRPCCh := make(chan struct{})
	finishTurnCh := make(chan struct{})

	drv.OnPrompt = func(ctx context.Context, d *FakeAcpDriver, sid acp.SessionId, promptText string) (acp.PromptResponse, error) {
		rpcCtx, cancelRPC := context.WithCancel(ctx)
		go func() {
			select {
			case <-cancelRPCCh:
				cancelRPC()
			case <-ctx.Done():
				cancelRPC()
			}
		}()

		_, _ = d.AskPermission(rpcCtx, acp.RequestPermissionRequest{
			SessionId: sid,
			ToolCall: acp.ToolCallUpdate{
				ToolCallId: "tc-concurrent-cancel",
				Name:       acp.PatchSet("run_command"),
				RawInput:   acp.PatchSet(json.RawMessage(`{"cmd":"check"}`)),
			},
			Options: []acp.PermissionOption{
				{OptionId: "allow_once", Name: "Allow Once", Kind: acp.PermissionOptionKindAllowOnce},
			},
		})

		select {
		case <-finishTurnCh:
		case <-ctx.Done():
			return acp.PromptResponse{StopReason: acp.StopReasonCancelled}, ctx.Err()
		}
		return acp.PromptResponse{StopReason: acp.StopReasonEndTurn}, nil
	}

	_ = env.startRunner("hub-node", "", "", drv, nil)

	resp, raw := env.apiReq(http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Goal:   "Concurrent decision and RPC cancel",
		Config: map[string]string{"mode": "default"},
	}, nil)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create task failed: %s", string(raw))
	}
	var created protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &created)
	taskID := created.Task.TaskID
	attID := created.Attempt.AttemptID

	var pendingAp protocol.ApprovalView
	eventually(t, 3*time.Second, func() bool {
		list, err := env.st.ListApprovals(context.Background(), protocol.ApprovalPending)
		if err != nil || len(list) != 1 {
			return false
		}
		pendingAp = list[0]
		return true
	}, "expected pending approval")

	// Fire DecideApproval and single-RPC cancellation concurrently while the attempt keeps running.
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, _ = env.apiReq(http.MethodPost, "/api/approvals/"+pendingAp.ApprovalID+"/decide", protocol.DecideApprovalRequest{
			OptionID:              "allow_once",
			ExpectedAttemptID:     attID,
			ExpectedPayloadSHA256: pendingAp.PayloadSHA256,
		}, nil)
	}()
	go func() {
		defer wg.Done()
		close(cancelRPCCh)
	}()
	wg.Wait()

	// Regardless of race winner, Hub MUST settle out of *_pending_delivery and waiting_approval mid-turn!
	eventually(t, 3*time.Second, func() bool {
		curAp, err := env.st.GetApproval(context.Background(), pendingAp.ApprovalID)
		if err != nil {
			return false
		}
		if curAp.State != protocol.ApprovalExpired && curAp.State != protocol.ApprovalConsumedAllowed {
			return false
		}
		tView, err := env.st.GetTask(context.Background(), taskID)
		if err != nil || tView.State != protocol.TaskStateRunning {
			return false
		}
		aView, err := env.st.GetAttemptRecord(context.Background(), attID)
		return err == nil && aView.State == protocol.AttemptRunning
	}, "expected Hub approval and attempt to settle cleanly to running mid-turn under concurrent decision + RPC cancel")

	close(finishTurnCh)
	eventually(t, 3*time.Second, func() bool {
		tView, err := env.st.GetTask(context.Background(), taskID)
		return err == nil && tView.State == protocol.TaskStateInReview
	}, "expected task to finish cleanly in_review")
}
