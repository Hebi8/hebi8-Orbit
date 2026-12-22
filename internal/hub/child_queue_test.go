package hub_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

func TestSubsession_MultiChildAutoWakeupAndQueueDrain(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, st, ts, runnerToken := setupSubsessionHub(t)

	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws/runner"
	conn, dispatches := dialTestRunnerWSCaptureDispatches(t, ctx, wsURL, "hub-node", "run_wake_1", runnerToken)
	defer conn.CloseNow()

	waitDispatch := func(wantTaskID string) protocol.AttemptDispatchFrame {
		t.Helper()
		deadline := time.After(6 * time.Second)
		for {
			select {
			case df := <-dispatches:
				if df.TaskID == wantTaskID {
					return df
				}
			case <-deadline:
				t.Fatalf("timed out waiting for dispatch on task %s", wantTaskID)
			}
		}
	}

	sendFinish := func(df protocol.AttemptDispatchFrame, reply string, extra map[string]any) {
		t.Helper()
		now := time.Now().UnixMilli()
		finPayload := map[string]any{
			"state":            string(protocol.AttemptSucceeded),
			"stopReason":       "end_turn",
			"completionSource": string(protocol.CompletionPromptEndTurn),
		}
		for k, v := range extra {
			finPayload[k] = v
		}
		sendRunnerJSON(t, ctx, conn, protocol.AttemptOutboxBatchFrame{
			Type:       protocol.RunnerMsgOutboxBatch,
			AttemptID:  df.AttemptID,
			LeaseToken: df.LeaseToken,
			Items: []protocol.OutboxItem{
				{
					OutboxSeq: 1,
					EventID:   "evt_msg_" + df.AttemptID,
					FrameType: protocol.OutboxFrameEvents,
					Payload: map[string]any{
						"kind":       string(protocol.EventACPMessageBatch),
						"visibility": string(protocol.VisibilityRawACP),
						"actorKind":  string(protocol.ActorAgent),
						"actorId":    "agy",
						"payload":    map[string]any{"text": reply},
					},
					TS: now,
				},
				{
					OutboxSeq: 2,
					EventID:   "evt_fin_" + df.AttemptID,
					FrameType: protocol.OutboxFrameState,
					Payload:   finPayload,
					TS:        now + 5,
				},
			},
		})
	}

	// 1. Create Parent task and finish turn 1 with a non-zero exit code (grep exit 1) -> MUST succeed, NOT lock!
	resp, raw := doJSONReq(t, http.MethodPost, ts.URL+"/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title: "Parent Coordinator",
		Goal:  "coordinate two child tasks",
	}, nil)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create parent status=%d body=%s", resp.StatusCode, raw)
	}
	var parentCreated protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &parentCreated)
	parentID := parentCreated.Task.TaskID
	parentDF1 := waitDispatch(parentID)

	sendFinish(parentDF1, "parent initial turn done", map[string]any{
		"nonZeroExitCount":           1,
		"unresolvedNonZeroExitCount": 1,
	})

	// Wait until parent settles into in_review with empty waiting_reason (NOT needs_verification!).
	settled := false
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		tk, _ := st.GetTask(ctx, parentID)
		if tk.State == protocol.TaskStateInReview && tk.ActiveAttemptID == "" {
			if tk.WaitingReason != "" {
				t.Fatalf("parent should NOT have waiting_reason after non-zero exit end_turn, got %q", tk.WaitingReason)
			}
			settled = true
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !settled {
		t.Fatal("timed out waiting for parent turn 1 to settle in_review")
	}

	// 2. Spawn Child 1 and Child 2 under Parent.
	spawnChild := func(title, goal string) (string, protocol.AttemptDispatchFrame) {
		r, b := doJSONReq(t, http.MethodPost, ts.URL+"/api/tasks/"+parentID+"/children", protocol.CreateChildTaskRequest{
			Title: title,
			Goal:  goal,
		}, nil)
		if r.StatusCode != http.StatusCreated {
			t.Fatalf("create child %s status=%d body=%s", title, r.StatusCode, b)
		}
		var out protocol.CreateTaskResponse
		_ = json.Unmarshal(b, &out)
		return out.Task.TaskID, waitDispatch(out.Task.TaskID)
	}
	child1ID, child1DF := spawnChild("Child One", "analyze part 1")
	child2ID, child2DF := spawnChild("Child Two", "analyze part 2")

	// 3. Child 1 finishes while Parent is idle -> Parent MUST immediately auto-wake with child_result!
	sendFinish(child1DF, "child 1 completed findings", nil)
	parentDF2 := waitDispatch(parentID)
	if !strings.Contains(parentDF2.Prompt, child1ID) {
		t.Fatalf("expected parent turn 2 wake prompt to reference child 1 (%s), got %q", child1ID, parentDF2.Prompt)
	}
	attP2, err := st.GetAttemptRecord(ctx, parentDF2.AttemptID)
	if err != nil || attP2.TriggerKind != protocol.TriggerChildResult {
		t.Fatalf("expected parent turn 2 trigger=child_result, got att=%+v err=%v", attP2, err)
	}

	// 4. While Parent turn 2 is STILL running, Child 2 finishes -> queued in Parent's pending queue.
	sendFinish(child2DF, "child 2 completed findings", nil)
	deadline = time.Now().Add(5 * time.Second)
	queuedForChild2 := false
	for time.Now().Before(deadline) {
		q, _ := st.ListPendingInputs(ctx, parentID)
		for _, item := range q {
			if strings.Contains(item.Body, child2ID) {
				queuedForChild2 = true
				break
			}
		}
		if queuedForChild2 {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !queuedForChild2 {
		t.Fatalf("expected child 2 result to enqueue in parent's task_pending_inputs while parent turn 2 is running")
	}

	// 5. Parent finishes turn 2 cleanly -> Hub MUST automatically dequeue Child 2 and dispatch Parent turn 3!
	sendFinish(parentDF2, "processed child 1", nil)
	parentDF3 := waitDispatch(parentID)
	if !strings.Contains(parentDF3.Prompt, child2ID) {
		t.Fatalf("expected parent turn 3 auto-drained prompt to reference child 2 (%s), got %q", child2ID, parentDF3.Prompt)
	}
	attP3, err := st.GetAttemptRecord(ctx, parentDF3.AttemptID)
	if err != nil || attP3.TriggerKind != protocol.TriggerChildResult {
		t.Fatalf("expected parent turn 3 trigger=child_result, got att=%+v err=%v", attP3, err)
	}
}
