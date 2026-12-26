package runner_test

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	acp "github.com/coder/acp-go-sdk"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/runner"
)

// ============================================================================
// B16, B18, S1: Live Swarm Board Forward + Unsupported Adapter + MaxLiveWorkers
// ============================================================================
func TestBoardForwardUnsupportedAdapterAndMaxWorkers(t *testing.T) {
	t.Parallel()
	t.Run("LiveSwarmBoardMessageForwardedAndAcked", func(t *testing.T) {
		t.Parallel()
		env := newTestEnv(t)
		drv := NewFakeAcpDriver()

		forwardedCh := make(chan string, 1)
		var count atomic.Int32
		drv.OnPrompt = func(ctx context.Context, d *FakeAcpDriver, sid acp.SessionId, promptText string) (acp.PromptResponse, error) {
			if count.Add(1) == 1 {
				_ = d.EmitUpdate(ctx, sid, acp.SessionUpdate{
					ToolCall: &acp.SessionUpdateToolCall{
						ToolCallId: "tc-b16-add",
						Name:       acp.Ptr("swarm"),
						Status:     acp.ToolCallStatusCompleted,
						RawInput:   json.RawMessage(`{"action":"add","name":"ui-coder"}`),
					},
				})
				return acp.PromptResponse{StopReason: acp.StopReasonEndTurn}, nil
			}
			forwardedCh <- promptText
			return acp.PromptResponse{StopReason: acp.StopReasonEndTurn}, nil
		}

		env.startRunner("hub-node", "", "", drv, nil)
		_, raw := env.apiReq(http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{Goal: "board forward"}, nil)
		var cr protocol.CreateTaskResponse
		_ = json.Unmarshal(raw, &cr)

		eventually(t, 3*time.Second, func() bool {
			rec, err := env.st.GetAttemptRecord(context.Background(), cr.Attempt.AttemptID)
			return err == nil && rec.State == protocol.AttemptSwarmMonitoring
		}, "did not enter swarm_monitoring")

		resp, rawMsg := env.apiReq(http.MethodPost, "/api/tasks/"+cr.Task.TaskID+"/board/messages", protocol.PostBoardMessageRequest{
			AuthorName:    "human",
			TargetMention: "@ui-coder",
			Body:          "Switch button color to blue",
		}, nil)
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("post board message failed (%d): %s", resp.StatusCode, string(rawMsg))
		}
		var posted protocol.BoardMessage
		_ = json.Unmarshal(rawMsg, &posted)

		select {
		case gotPrompt := <-forwardedCh:
			if !strings.Contains(gotPrompt, "Switch button color to blue") || !strings.Contains(gotPrompt, "@ui-coder") {
				t.Fatalf("unexpected forwarded board prompt: %q", gotPrompt)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("live swarm coordinator never received forwarded board message")
		}

		// Hub MUST mark board message consumed upon receiving OutboxFrameBoardAck!
		eventually(t, 3*time.Second, func() bool {
			b, err := env.st.GetTaskBoard(context.Background(), cr.Task.TaskID)
			if err != nil {
				return false
			}
			for _, m := range b.Messages {
				if m.MessageID == posted.MessageID && m.Status == protocol.BoardMessageConsumed {
					return true
				}
			}
			return false
		}, "board message was not marked consumed after runner board_message_ack")
	})

	t.Run("RunnerRejectsUnsupportedAdapter", func(t *testing.T) {
		t.Parallel()
		env := newTestEnv(t)
		drv := NewFakeAcpDriver()
		r := env.startRunner("hub-node", "", "", drv, nil)

		r.HandleDispatch(protocol.AttemptDispatchFrame{
			AttemptID:  "att_bad_adapter",
			TaskID:     "tsk_bad",
			ProjectID:  "_scratch",
			LeaseToken: "tok_bad",
			Adapter:    protocol.AdapterCodex,
			Prompt:     "noop",
		})
		if err := r.WaitAttemptDone(context.Background(), "att_bad_adapter"); err != nil {
			t.Fatal(err)
		}
		drv.mu.Lock()
		prompted := len(drv.promptCalls)
		drv.mu.Unlock()
		if prompted != 0 {
			t.Fatalf("unsupported adapter should never invoke driver Prompt, got %d calls", prompted)
		}
	})

	t.Run("MaxLiveWorkersEvictsIdleSession", func(t *testing.T) {
		t.Parallel()
		env := newTestEnv(t)
		drv := NewFakeAcpDriver()
		r := env.startRunner("hub-node", "", "", drv, func(c *runner.Config) {
			c.MaxLiveWorkers = 1
		})

		// Run session 1 on _scratch -> stays live idle
		r.HandleDispatch(protocol.AttemptDispatchFrame{
			AttemptID: "att_s1_1", TaskID: "tsk_s1_1", ProjectID: "_scratch", LeaseToken: "tok1",
			Adapter: protocol.AdapterAgy, WBSessionID: "ses_s1_1", Prompt: "hello 1",
		})
		_ = r.WaitAttemptDone(context.Background(), "att_s1_1")
		_, sid1, _, _ := r.SessionStateSnapshot("ses_s1_1")

		// Run session 2 -> MaxLiveWorkers=1 MUST evict idle ses_s1_1 via CloseSession!
		r.HandleDispatch(protocol.AttemptDispatchFrame{
			AttemptID: "att_s1_2", TaskID: "tsk_s1_2", ProjectID: "_scratch", LeaseToken: "tok2",
			Adapter: protocol.AdapterAgy, WBSessionID: "ses_s1_2", Prompt: "hello 2",
		})
		_ = r.WaitAttemptDone(context.Background(), "att_s1_2")

		drv.mu.Lock()
		closed := append([]acp.SessionId(nil), drv.closeCalls...)
		drv.mu.Unlock()
		foundClosed := false
		for _, c := range closed {
			if c == sid1 {
				foundClosed = true
			}
		}
		if !foundClosed {
			t.Fatalf("expected MaxLiveWorkers=1 to evict idle sid1=%s via CloseSession, closeCalls=%v", sid1, closed)
		}
	})
}

func TestTwoConcurrentBoardMessagesBothDeliveredAndBoardFinalDeferred(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	drv := NewFakeAcpDriver()
	var runRef *runner.Runner
	var attID atomic.Value
	msg1Entered := make(chan struct{})
	releaseMsg1 := make(chan struct{})
	gotPrompts := make(chan string, 4)
	var count atomic.Int32

	drv.OnPrompt = func(ctx context.Context, d *FakeAcpDriver, sid acp.SessionId, promptText string) (acp.PromptResponse, error) {
		n := count.Add(1)
		response := acp.PromptResponse{StopReason: acp.StopReasonEndTurn, Usage: &acp.Usage{
			InputTokens: int64(n), CachedWriteTokens: acp.Ptr(int64(4)), ThoughtTokens: acp.Ptr(int64(5)),
		}}
		if n == 1 {
			_ = d.EmitUpdate(ctx, sid, acp.SessionUpdate{
				ToolCall: &acp.SessionUpdateToolCall{
					ToolCallId: "tc-b16-2", Name: acp.Ptr("swarm"), Status: acp.ToolCallStatusCompleted,
					RawInput: json.RawMessage(`{"action":"add","name":"ui-coder"}`),
				},
			})
			return response, nil
		}
		gotPrompts <- promptText
		if n == 2 {
			close(msg1Entered)
			<-releaseMsg1
			return response, nil
		}
		// On 2nd board message (n==3), run `orbit deliver --final` INSIDE the board prompt!
		// B2: Must NOT finalize until this board prompt returns!
		id := attID.Load().(string)
		rec, _ := env.st.GetAttemptRecord(context.Background(), id)
		_ = os.WriteFile(filepath.Join(rec.WorktreePath, "app.go"), []byte("package main\n// board final\nfunc main() {}\n"), 0o644)
		dlvResp, err := runRef.HandleLocalDeliver(context.Background(), runner.LocalDeliverRequest{
			AttemptID: id, Summary: "board final", Final: true,
		})
		if err != nil {
			t.Errorf("board HandleLocalDeliver failed: %v", err)
		}
		if dlvResp.Finalized {
			t.Errorf("B2 violation: HandleLocalDeliver finalized attempt WHILE board prompt was still in-flight!")
		}
		return response, nil
	}

	runRef = env.startRunner("hub-node", "", "", drv, nil)
	_, raw := env.apiReq(http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{Goal: "two board msgs"}, nil)
	var cr protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &cr)
	attID.Store(cr.Attempt.AttemptID)

	eventually(t, 3*time.Second, func() bool {
		rec, err := env.st.GetAttemptRecord(context.Background(), cr.Attempt.AttemptID)
		return err == nil && rec.State == protocol.AttemptSwarmMonitoring
	}, "did not enter swarm_monitoring")

	// Post message #1 -> enters board prompt and blocks on releaseMsg1
	_, _ = env.apiReq(http.MethodPost, "/api/tasks/"+cr.Task.TaskID+"/board/messages", protocol.PostBoardMessageRequest{
		AuthorName: "human", TargetMention: "@ui-coder", Body: "FIRST_BOARD_MSG",
	}, nil)
	<-msg1Entered

	// While message #1 is STILL IN-FLIGHT, post message #2 -> MUST NOT BE DROPPED!
	_, _ = env.apiReq(http.MethodPost, "/api/tasks/"+cr.Task.TaskID+"/board/messages", protocol.PostBoardMessageRequest{
		AuthorName: "human", TargetMention: "@ui-coder", Body: "SECOND_BOARD_MSG",
	}, nil)
	time.Sleep(50 * time.Millisecond)
	close(releaseMsg1)

	var seen1, seen2 bool
	for i := 0; i < 2; i++ {
		select {
		case p := <-gotPrompts:
			if strings.Contains(p, "FIRST_BOARD_MSG") {
				seen1 = true
			}
			if strings.Contains(p, "SECOND_BOARD_MSG") {
				seen2 = true
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for both board messages (seen1=%v seen2=%v)", seen1, seen2)
		}
	}
	if !seen1 || !seen2 {
		t.Fatalf("expected both board messages delivered serially, got seen1=%v seen2=%v", seen1, seen2)
	}

	// After 2nd board prompt returned, deferred --final MUST finalize the attempt cleanly!
	eventually(t, 3*time.Second, func() bool {
		rec, err := env.st.GetAttemptRecord(context.Background(), cr.Attempt.AttemptID)
		if err != nil || rec.State != protocol.AttemptSucceeded {
			return false
		}
		want := protocol.TokenUsage{Input: 6, CachedWrite: 12, Thought: 15}
		if rec.TokenUsage == nil || *rec.TokenUsage != want {
			t.Fatalf("main and board usage = %+v, want %+v", rec.TokenUsage, want)
		}
		return true
	}, "attempt did not finalize after deferred --final during board prompt")
}
