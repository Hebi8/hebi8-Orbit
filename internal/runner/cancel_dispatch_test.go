package runner_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	acp "github.com/coder/acp-go-sdk"
	"github.com/coder/websocket"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

// ============================================================================
// B9 & B10: E2E Steer auto-consumes vs Human Stop keeps paused + Leased Cancel
// ============================================================================
func TestSteerVsHumanCancelAndLeasedCancel(t *testing.T) {
	t.Parallel()
	t.Run("SteerAutoConsumesWhileHumanStopKeepsQueuePaused", func(t *testing.T) {
		t.Parallel()
		env := newTestEnv(t)
		drv := NewFakeAcpDriver()

		promptEntered := make(chan string, 4)
		drv.OnPrompt = func(ctx context.Context, d *FakeAcpDriver, sid acp.SessionId, promptText string) (acp.PromptResponse, error) {
			promptEntered <- promptText
			<-ctx.Done()
			return acp.PromptResponse{StopReason: acp.StopReasonCancelled}, nil
		}

		env.startRunner("hub-node", "", "", drv, nil)
		_, raw := env.apiReq(http.MethodPost, "/api/projects/_scratch/tasks", protocol.CreateTaskRequest{Goal: "turn 1"}, nil)
		var cr protocol.CreateTaskResponse
		_ = json.Unmarshal(raw, &cr)
		tid := cr.Task.TaskID
		<-promptEntered

		// Queue followup and STEER it -> cancels att_1 and AUTOMATICALLY starts att_2 with steered message!
		_, rawF1 := env.apiReq(http.MethodPost, "/api/tasks/"+tid+"/followup", protocol.FollowupTaskRequest{
			Message: "steered urgent msg", Mode: protocol.FollowupModeSteer,
		}, nil)
		var f1 protocol.FollowupTaskResponse
		_ = json.Unmarshal(rawF1, &f1)
		_ = f1

		select {
		case p2 := <-promptEntered:
			if !strings.HasSuffix(stripTrailingTurnPresenceForTest(p2), "steered urgent msg") {
				t.Fatalf("expected steered urgent msg auto-started, got %q", p2)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("Steer did not auto-consume steered input after cancelling att_1")
		}

		// Queue another message while att_2 is running, then human clicks STOP (/cancel) -> queue MUST stay paused!
		env.apiReq(http.MethodPost, "/api/tasks/"+tid+"/followup", protocol.FollowupTaskRequest{
			Message: "must stay queued after stop", Mode: protocol.FollowupModeQueue,
		}, nil)
		resp, _ := env.apiReq(http.MethodPost, "/api/tasks/"+tid+"/cancel", nil, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("cancel failed: %d", resp.StatusCode)
		}

		// Wait until task has no active attempt (att_2 cancelled)
		eventually(t, 3*time.Second, func() bool {
			tk, _ := env.st.GetTask(context.Background(), tid)
			return tk.ActiveAttemptID == "" && tk.State == protocol.TaskStateCancelled
		}, "att_2 did not cancel on human stop")

		time.Sleep(100 * time.Millisecond)
		select {
		case unexpected := <-promptEntered:
			t.Fatalf("human stop illegally auto-consumed queued message %q!", unexpected)
		default:
		}
		q, _ := env.st.ListPendingInputs(context.Background(), tid)
		if len(q) != 1 || q[0].Body != "must stay queued after stop" {
			t.Fatalf("expected queued input preserved after human stop, got %+v", q)
		}
	})

	t.Run("LeasedCancelPersistsAcrossDisconnectAndAbortsOnHello", func(t *testing.T) {
		t.Parallel()
		env := newTestEnv(t)
		ctx := context.Background()

		// Connect raw WS runner for mac-node so we control the exact leased window before preparing!
		hdr := http.Header{
			"X-Orbit-Machine-Id": []string{"mac-node"},
			"Authorization":      []string{"Bearer " + env.remoteTok},
		}
		conn1, _, err := websocket.Dial(ctx, env.hubWSURL, &websocket.DialOptions{HTTPHeader: hdr})
		if err != nil {
			t.Fatal(err)
		}
		writeJSON := func(c *websocket.Conn, v any) {
			b, _ := json.Marshal(v)
			if err := c.Write(ctx, websocket.MessageText, b); err != nil {
				t.Fatal(err)
			}
		}
		readJSON := func(c *websocket.Conn, dst any) {
			rctx, cancel := context.WithTimeout(ctx, 3*time.Second)
			defer cancel()
			_, b, err := c.Read(rctx)
			if err != nil {
				t.Fatal(err)
			}
			_ = json.Unmarshal(b, dst)
		}

		writeJSON(conn1, protocol.RunnerHelloFrame{
			Type: protocol.RunnerMsgHello, ProtocolVersion: 1, MachineID: "mac-node", RunnerInstanceID: "run_b10", RunnerVersion: "0.2.0",
		})
		var w1 protocol.HubWelcomeFrame
		readJSON(conn1, &w1)

		// Create task -> Hub dispatches attempt (state=leased, runner_instance_id=run_b10)
		_, raw := env.apiReq(http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
			Goal: "leased cancel window", RequiredCapability: "macos-env",
		}, nil)
		var cr protocol.CreateTaskResponse
		_ = json.Unmarshal(raw, &cr)
		var disp protocol.AttemptDispatchFrame
		readJSON(conn1, &disp)

		// Disconnect BEFORE runner ever reports preparing -> human cancels -> MUST persist cancel_requested=1!
		conn1.CloseNow()
		eventually(t, 2*time.Second, func() bool {
			return !env.srv.RunnerGateway().IsConnected("mac-node")
		}, "hub did not see mac-node disconnect")

		resp, rawCancel := env.apiReq(http.MethodPost, "/api/tasks/"+cr.Task.TaskID+"/cancel", nil, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("cancel leased failed (%d): %s", resp.StatusCode, string(rawCancel))
		}
		attAfterCancel, _ := env.st.GetAttemptRecord(ctx, cr.Attempt.AttemptID)
		if !attAfterCancel.CancelRequested || attAfterCancel.State != protocol.AttemptLeased {
			t.Fatalf("expected leased attempt with cancel_requested=true until runner confirms, got state=%s cancelReq=%v",
				attAfterCancel.State, attAfterCancel.CancelRequested)
		}

		// Runner reconnects reporting live leased attempt -> hub.welcome MUST include abortAttemptIds=[attID]!
		conn2, _, err := websocket.Dial(ctx, env.hubWSURL, &websocket.DialOptions{HTTPHeader: hdr})
		if err != nil {
			t.Fatal(err)
		}
		defer conn2.CloseNow()
		writeJSON(conn2, protocol.RunnerHelloFrame{
			Type: protocol.RunnerMsgHello, ProtocolVersion: 1, MachineID: "mac-node", RunnerInstanceID: "run_b10", RunnerVersion: "0.2.0",
			LiveAttempts: []protocol.LiveAttemptInfo{{AttemptID: disp.AttemptID, LeaseToken: disp.LeaseToken, State: protocol.AttemptLeased}},
		})
		var w2 protocol.HubWelcomeFrame
		readJSON(conn2, &w2)
		if len(w2.Reconcile.AbortAttemptIDs) != 1 || w2.Reconcile.AbortAttemptIDs[0] != disp.AttemptID {
			t.Fatalf("expected AbortAttemptIDs=[%s] on hello, got %+v", disp.AttemptID, w2.Reconcile)
		}
	})
}

func TestCancelBeforeDispatchPreventsExecution(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	drv := NewFakeAcpDriver()
	var promptCalls atomic.Int32
	drv.OnPrompt = func(ctx context.Context, d *FakeAcpDriver, sid acp.SessionId, promptText string) (acp.PromptResponse, error) {
		promptCalls.Add(1)
		return acp.PromptResponse{StopReason: acp.StopReasonEndTurn}, nil
	}
	r := env.startRunner("hub-node", "", "", drv, nil)
	// Cancel arrives BEFORE dispatch for att_race_b10
	r.HandleCancel(protocol.AttemptCancelFrame{AttemptID: "att_race_b10", LeaseToken: "lt_b10"})
	r.HandleDispatch(protocol.AttemptDispatchFrame{
		AttemptID: "att_race_b10", TaskID: "tsk_b10", ProjectID: protocol.ScratchProjectID,
		LeaseToken: "lt_b10", Adapter: protocol.AdapterAgy, Prompt: "should never run",
	})
	time.Sleep(150 * time.Millisecond)
	if promptCalls.Load() != 0 {
		t.Fatalf("HandleDispatch ran cancelled attempt! promptCalls=%d", promptCalls.Load())
	}
}
