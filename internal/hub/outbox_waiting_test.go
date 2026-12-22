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

func TestStoreOutbox_ClearsWaitingReasonOnLeaveWaitSuccessAndCancel(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, st, ts, runnerToken := setupSubsessionHub(t)

	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws/runner"
	conn := dialTestRunnerWS(t, ctx, wsURL, "hub-node", "run_wr_1", runnerToken)
	defer conn.CloseNow()

	// Create task -> initial attempt leased
	resp, raw := doJSONReq(t, http.MethodPost, ts.URL+"/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title: "Resource Wait Clear Test",
		Goal:  "run task",
	}, nil)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create task status=%d body=%s", resp.StatusCode, raw)
	}
	var created protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &created)
	att1, err := st.GetAttemptRecord(ctx, created.Attempt.AttemptID)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = st.TryBindAttemptDispatched(ctx, att1.AttemptID, "run_wr_1")

	now := time.Now().UnixMilli()
	// 1. Enter waiting_resource -> waiting_reason is set.
	if _, err := st.IngestOutboxBatch(ctx, "hub-node", "run_wr_1", protocol.AttemptOutboxBatchFrame{
		Type:       protocol.RunnerMsgOutboxBatch,
		AttemptID:  att1.AttemptID,
		LeaseToken: att1.LeaseToken,
		Items: []protocol.OutboxItem{
			{
				OutboxSeq: 1,
				EventID:   "evt_wr_1",
				FrameType: protocol.OutboxFrameState,
				Payload: map[string]any{
					"state":         string(protocol.AttemptWaitingResource),
					"waitingReason": "等待资源 xcode_sim（被其他任务占用）",
				},
				TS: now,
			},
		},
	}); err != nil {
		t.Fatal(err)
	}
	tk, err := st.GetTask(ctx, created.Task.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	if tk.State != protocol.TaskStateWaitingResource || tk.WaitingReason == "" {
		t.Fatalf("expected waiting_resource with waiting_reason, got state=%s reason=%q", tk.State, tk.WaitingReason)
	}

	// 2. Leave waiting_resource -> running MUST clear waiting_reason.
	if _, err := st.IngestOutboxBatch(ctx, "hub-node", "run_wr_1", protocol.AttemptOutboxBatchFrame{
		Type:       protocol.RunnerMsgOutboxBatch,
		AttemptID:  att1.AttemptID,
		LeaseToken: att1.LeaseToken,
		Items: []protocol.OutboxItem{
			{
				OutboxSeq: 2,
				EventID:   "evt_wr_2",
				FrameType: protocol.OutboxFrameState,
				Payload:   map[string]any{"state": string(protocol.AttemptRunning)},
				TS:        now + 10,
			},
		},
	}); err != nil {
		t.Fatal(err)
	}
	tk, _ = st.GetTask(ctx, created.Task.TaskID)
	if tk.State != protocol.TaskStateRunning || tk.WaitingReason != "" {
		t.Fatalf("expected running with empty waiting_reason, got state=%s reason=%q", tk.State, tk.WaitingReason)
	}

	// 3. Re-enter waiting_resource then jump directly to succeeded -> waiting_reason MUST be cleared.
	if _, err := st.IngestOutboxBatch(ctx, "hub-node", "run_wr_1", protocol.AttemptOutboxBatchFrame{
		Type:       protocol.RunnerMsgOutboxBatch,
		AttemptID:  att1.AttemptID,
		LeaseToken: att1.LeaseToken,
		Items: []protocol.OutboxItem{
			{
				OutboxSeq: 3,
				EventID:   "evt_wr_3",
				FrameType: protocol.OutboxFrameState,
				Payload: map[string]any{
					"state":         string(protocol.AttemptWaitingResource),
					"waitingReason": "等待资源 chrome_logged_in",
				},
				TS: now + 20,
			},
			{
				OutboxSeq: 4,
				EventID:   "evt_wr_4",
				FrameType: protocol.OutboxFrameState,
				Payload: map[string]any{
					"state":            string(protocol.AttemptSucceeded),
					"stopReason":       "end_turn",
					"completionSource": string(protocol.CompletionPromptEndTurn),
				},
				TS: now + 30,
			},
		},
	}); err != nil {
		t.Fatal(err)
	}
	tk, _ = st.GetTask(ctx, created.Task.TaskID)
	if tk.State != protocol.TaskStateInReview || tk.WaitingReason != "" {
		t.Fatalf("expected in_review with empty waiting_reason after succeeded, got state=%s reason=%q", tk.State, tk.WaitingReason)
	}

	// 4. Followup attempt enters waiting_resource then cancelled -> waiting_reason MUST be cleared.
	resp2, raw2 := doJSONReq(t, http.MethodPost, ts.URL+"/api/tasks/"+created.Task.TaskID+"/followup", protocol.FollowupTaskRequest{
		Message: "second turn",
		Mode:    protocol.FollowupModeQueue,
	}, nil)
	if resp2.StatusCode != http.StatusCreated {
		t.Fatalf("followup status=%d body=%s", resp2.StatusCode, raw2)
	}
	var fResp protocol.FollowupTaskResponse
	_ = json.Unmarshal(raw2, &fResp)
	att2, _ := st.GetAttemptRecord(ctx, fResp.Attempt.AttemptID)
	_, _ = st.TryBindAttemptDispatched(ctx, att2.AttemptID, "run_wr_1")

	if _, err := st.IngestOutboxBatch(ctx, "hub-node", "run_wr_1", protocol.AttemptOutboxBatchFrame{
		Type:       protocol.RunnerMsgOutboxBatch,
		AttemptID:  att2.AttemptID,
		LeaseToken: att2.LeaseToken,
		Items: []protocol.OutboxItem{
			{
				OutboxSeq: 1,
				EventID:   "evt_wr2_1",
				FrameType: protocol.OutboxFrameState,
				Payload: map[string]any{
					"state":         string(protocol.AttemptWaitingResource),
					"waitingReason": "等待资源 xcode_sim",
				},
				TS: now + 40,
			},
			{
				OutboxSeq: 2,
				EventID:   "evt_wr2_2",
				FrameType: protocol.OutboxFrameState,
				Payload:   map[string]any{"state": string(protocol.AttemptCancelled)},
				TS:        now + 50,
			},
		},
	}); err != nil {
		t.Fatal(err)
	}
	tk, _ = st.GetTask(ctx, created.Task.TaskID)
	if tk.State != protocol.TaskStateCancelled || tk.WaitingReason != "" {
		t.Fatalf("expected cancelled with empty waiting_reason, got state=%s reason=%q", tk.State, tk.WaitingReason)
	}
}
