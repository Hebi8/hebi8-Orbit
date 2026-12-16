package hub_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/hub"
	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

func fetchAttemptRawEvents(t *testing.T, env *busHubTestEnv, attemptID string) []protocol.EventRecord {
	t.Helper()
	code, raw := env.doAPI(t, http.MethodGet, "/api/attempts/"+attemptID+"/raw?afterSeq=0&limit=100", nil, nil)
	if code != http.StatusOK {
		t.Fatalf("GET /api/attempts/%s/raw = %d: %s", attemptID, code, string(raw))
	}
	var page protocol.AttemptRawEventsResponse
	if err := json.Unmarshal(raw, &page); err != nil {
		t.Fatalf("decode AttemptRawEventsResponse: %v", err)
	}
	return page.Events
}

func TestWave3B_MidTurnBusSayReplyToAndBidirectionalReactions(t *testing.T) {
	env := setupBusHubEnv(t)
	ctx := context.Background()

	// Create top-level task & dispatch attempt #1.
	code, raw := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", map[string]any{
		"title":     "Wave 3B BusSay & Reactions",
		"goal":      "验证回合中途 bus_say replyTo 与双向轻量表态",
		"adapter":   "agy",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create task = %d: %s", code, string(raw))
	}
	var created protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &created)
	taskID := created.Task.TaskID
	df1 := env.waitDispatchForTask(t, taskID, 5*time.Second)

	// Emit initial assistant prose batch on attempt #1 so we have a stable first prose eventId.
	now := time.Now().UnixMilli()
	proseEventID := "evt_prose_first_" + df1.AttemptID
	sendRunnerJSON(t, ctx, env.runnerConn, protocol.AttemptOutboxBatchFrame{
		Type:       protocol.RunnerMsgOutboxBatch,
		AttemptID:  df1.AttemptID,
		LeaseToken: df1.LeaseToken,
		Items: []protocol.OutboxItem{
			{
				OutboxSeq: 1,
				EventID:   "evt_state_run_" + df1.AttemptID,
				FrameType: protocol.OutboxFrameState,
				Payload:   map[string]any{"state": string(protocol.AttemptRunning)},
				TS:        now,
			},
			{
				OutboxSeq: 2,
				EventID:   "evt_batch_wrap_" + df1.AttemptID,
				FrameType: protocol.OutboxFrameEvents,
				Payload: map[string]any{
					"events": []map[string]any{
						{
							"eventId":    proseEventID,
							"kind":       string(protocol.EventACPMessageBatch),
							"visibility": string(protocol.VisibilityRawACP),
							"actorKind":  string(protocol.ActorAgent),
							"actorId":    string(df1.Adapter),
							"payload": map[string]any{
								"text": "第一阶段检查已启动。",
							},
							"createdAt": now + 1,
						},
					},
				},
				TS: now + 1,
			},
		},
	})

	waitForCondition(t, 5*time.Second, "prose event persisted", func() bool {
		for _, ev := range fetchAttemptRawEvents(t, env, df1.AttemptID) {
			if ev.EventID == proseEventID {
				return true
			}
		}
		return false
	})

	// 1. Mid-turn bus_say(to="user", reply_to=proseEventID) persists source="bus_say" + replyTo.
	code, raw = env.doRunnerDelegate(t, "bus-say", map[string]any{
		"callerTaskId":    taskID,
		"callerAttemptId": df1.AttemptID,
		"to":              "user",
		"reply_to":        proseEventID,
		"body":            "中途阶段汇报：已完成索引扫描",
		"idempotency_key": "midturn-1",
	})
	if code != http.StatusOK {
		t.Fatalf("bus-say to user = %d: %s", code, string(raw))
	}
	var sayUserResp map[string]any
	_ = json.Unmarshal(raw, &sayUserResp)
	busSayEventID, _ := sayUserResp["event_id"].(string)
	if busSayEventID == "" {
		t.Fatalf("expected event_id from bus-say to user, got %v", sayUserResp)
	}

	foundBusSay := false
	for _, ev := range fetchAttemptRawEvents(t, env, df1.AttemptID) {
		if ev.EventID == busSayEventID {
			foundBusSay = true
			if ev.Payload["source"] != "bus_say" || ev.Payload["replyTo"] != proseEventID {
				t.Fatalf("unexpected bus_say payload: %+v", ev.Payload)
			}
		}
	}
	if !foundBusSay {
		t.Fatalf("bus_say event %s missing from attempt raw stream", busSayEventID)
	}

	// Finish attempt #1 so task sits idle — subsequent reaction MUST NOT wake the task or enqueue followups.
	sendRunnerJSON(t, ctx, env.runnerConn, protocol.AttemptOutboxBatchFrame{
		Type:       protocol.RunnerMsgOutboxBatch,
		AttemptID:  df1.AttemptID,
		LeaseToken: df1.LeaseToken,
		Items: []protocol.OutboxItem{
			{
				OutboxSeq: 3,
				EventID:   "evt_done_" + df1.AttemptID,
				FrameType: protocol.OutboxFrameState,
				Payload: map[string]any{
					"state":            string(protocol.AttemptSucceeded),
					"stopReason":       "end_turn",
					"completionSource": string(protocol.CompletionPromptEndTurn),
				},
				TS: now + 10,
			},
		},
	})
	waitAttemptTerminalLocal(t, env.st, df1.AttemptID)

	// 2. Human posts 👍 reaction on proseEventID -> no_wake:true into busd, bus.reaction persisted, zero wakeups.
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+taskID+"/reactions", protocol.TaskReactionRequest{
		TargetID: proseEventID,
		Emoji:    protocol.ReactionThumbsUp,
		Active:   true,
		ActionID: "act-thumb-1",
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("POST reaction = %d: %s", code, string(raw))
	}
	var reactResp protocol.TaskReactionResponse
	_ = json.Unmarshal(raw, &reactResp)
	if reactResp.Deduplicated || reactResp.MsgID == "" || reactResp.Event.Kind != protocol.EventBusReaction {
		t.Fatalf("unexpected reaction response: %+v", reactResp)
	}

	// Idempotent retry with identical actionId returns deduplicated=true with same eventId & msgId.
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+taskID+"/reactions", protocol.TaskReactionRequest{
		TargetID: proseEventID,
		Emoji:    protocol.ReactionThumbsUp,
		Active:   true,
		ActionID: "act-thumb-1",
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("idempotent retry reaction = %d: %s", code, string(raw))
	}
	var retryResp protocol.TaskReactionResponse
	_ = json.Unmarshal(raw, &retryResp)
	if !retryResp.Deduplicated || retryResp.Event.EventID != reactResp.Event.EventID || retryResp.MsgID != reactResp.MsgID {
		t.Fatalf("expected deduplicated identical reaction, got %+v", retryResp)
	}

	// Reusing actionId with mismatched emoji returns 409 Conflict.
	code, _ = env.doAPI(t, http.MethodPost, "/api/tasks/"+taskID+"/reactions", protocol.TaskReactionRequest{
		TargetID: proseEventID,
		Emoji:    protocol.ReactionCross,
		Active:   true,
		ActionID: "act-thumb-1",
	}, nil)
	if code != http.StatusConflict {
		t.Fatalf("expected 409 on conflicting actionId reuse, got %d", code)
	}

	// Reject non-prose system event targetId and invalid emoji.
	var startedEventID string
	tl0, err := env.st.GetTaskTimeline(ctx, taskID, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, ev := range tl0.Events {
		if ev.Kind == protocol.EventAttemptStarted {
			startedEventID = ev.EventID
			break
		}
	}
	if startedEventID == "" {
		t.Fatal("expected attempt.started event on timeline")
	}
	code, _ = env.doAPI(t, http.MethodPost, "/api/tasks/"+taskID+"/reactions", map[string]any{
		"targetId": startedEventID,
		"emoji":    "👍",
		"active":   true,
		"actionId": "act-bad-sys",
	}, nil)
	if code != http.StatusBadRequest {
		t.Fatalf("expected 400 on non-prose event targetId, got %d", code)
	}
	code, _ = env.doAPI(t, http.MethodPost, "/api/tasks/"+taskID+"/reactions", map[string]any{
		"targetId": proseEventID,
		"emoji":    "🔥",
		"active":   true,
		"actionId": "act-bad-emoji",
	}, nil)
	if code != http.StatusBadRequest {
		t.Fatalf("expected 400 on unsupported emoji, got %d", code)
	}

	// Confirm NO task wakeup or pending followup occurred after 350ms (no_wake: true).
	time.Sleep(350 * time.Millisecond)
	tlAfterReact, err := env.st.GetTaskTimeline(ctx, taskID, 0, false)
	if err != nil {
		t.Fatalf("GetTaskTimeline: %v", err)
	}
	if len(tlAfterReact.Attempts) != 1 || len(tlAfterReact.PendingInputs) != 0 {
		t.Fatalf("reaction MUST NOT wake task or enqueue followup: attempts=%d pending=%d", len(tlAfterReact.Attempts), len(tlAfterReact.PendingInputs))
	}

	// Peek mailbox via read-only /api/v1/bus/messages/peek to verify noWake=true and unread state preserved.
	code, raw = env.doAPI(t, http.MethodGet, "/api/v1/bus/messages/peek?mailboxId=task:"+taskID+"&msgId="+reactResp.MsgID, nil, nil)
	if code != http.StatusOK {
		t.Fatalf("peek bus message = %d: %s", code, string(raw))
	}
	if !strings.Contains(string(raw), `"noWake":true`) || !strings.Contains(string(raw), `"state":"unread"`) || !strings.Contains(string(raw), proseEventID) {
		t.Fatalf("expected unread noWake reaction in peek response, got %s", string(raw))
	}

	// 3. Start attempt #2 via normal human followup; Agent replies to reactResp.MsgID with single emoji "👀" vs ordinary text.
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+taskID+"/followup", map[string]any{
		"message": "继续推进第二阶段",
		"mode":    "queue",
	}, nil)
	if code != http.StatusOK && code != http.StatusCreated && code != http.StatusAccepted {
		t.Fatalf("followup = %d: %s", code, string(raw))
	}
	df2 := env.waitDispatchForTask(t, taskID, 5*time.Second)

	// Agent reads its mailbox via bus-read and receives the structured meta.reaction payload.
	code, raw = env.doRunnerDelegate(t, "bus-read", map[string]any{
		"callerTaskId":    taskID,
		"callerAttemptId": df2.AttemptID,
		"msg_id":          reactResp.MsgID,
	})
	if code != http.StatusOK || !strings.Contains(string(raw), `"reaction"`) || !strings.Contains(string(raw), `"act-thumb-1"`) {
		t.Fatalf("expected structured meta.reaction in agent bus-read, got code=%d body=%s", code, string(raw))
	}

	// Reverse single-emoji reply correlates back to proseEventID as sender="agent" bus.reaction!
	code, raw = env.doRunnerDelegate(t, "bus-say", map[string]any{
		"callerTaskId":    taskID,
		"callerAttemptId": df2.AttemptID,
		"to":              "user",
		"reply_to":        reactResp.MsgID,
		"body":            "  👀  ",
		"idempotency_key": "agent-react-1",
	})
	if code != http.StatusOK {
		t.Fatalf("agent reverse reaction bus-say = %d: %s", code, string(raw))
	}
	var agReactResp map[string]any
	_ = json.Unmarshal(raw, &agReactResp)
	if agReactResp["delivered"] != "user_reaction" || agReactResp["target_id"] != proseEventID {
		t.Fatalf("expected user_reaction correlated to %s, got %+v", proseEventID, agReactResp)
	}

	// Ordinary text reply to the same feedback msgId remains a normal busReply acp.message_batch!
	code, raw = env.doRunnerDelegate(t, "bus-say", map[string]any{
		"callerTaskId":    taskID,
		"callerAttemptId": df2.AttemptID,
		"to":              "user",
		"reply_to":        reactResp.MsgID,
		"body":            "收到点赞，马上交付。",
		"idempotency_key": "agent-text-1",
	})
	if code != http.StatusOK {
		t.Fatalf("agent text reply bus-say = %d: %s", code, string(raw))
	}
	var agTextResp map[string]any
	_ = json.Unmarshal(raw, &agTextResp)
	if agTextResp["delivered"] != "user" {
		t.Fatalf("expected ordinary text reply delivered=user, got %+v", agTextResp)
	}

	// Toggle undo from human (active: false).
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+taskID+"/reactions", protocol.TaskReactionRequest{
		TargetID: proseEventID,
		Emoji:    protocol.ReactionThumbsUp,
		Active:   false,
		ActionID: "act-thumb-undo",
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("human undo reaction = %d: %s", code, string(raw))
	}

	env.finishAttempt(t, df2, protocol.AttemptSucceeded)
}

func TestWave3B_GoalTrailLifecycleWorkingViewAndFoldIsolation(t *testing.T) {
	env := setupBusHubEnv(t)
	ctx := context.Background()

	// Create top-level task & child task.
	code, raw := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", map[string]any{
		"title":     "GoalTrail Host",
		"goal":      "初始任务目标：梳理上下文目标链架构\n附注说明",
		"adapter":   "agy",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create task = %d: %s", code, string(raw))
	}
	var created protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &created)
	taskID := created.Task.TaskID
	df := env.waitDispatchForTask(t, taskID, 5*time.Second)

	// Spawn a child task to verify child tasks reject independent GoalTrail (400).
	code, childRaw := env.doRunnerDelegate(t, "spawn", map[string]any{
		"parentTaskId":    taskID,
		"parentAttemptId": df.AttemptID,
		"title":           "Child Subtask",
		"goal":            "Inspect files",
		"adapter":         "agy",
	})
	if code != http.StatusCreated {
		t.Fatalf("spawn child = %d: %s", code, string(childRaw))
	}
	var childResp protocol.CreateTaskResponse
	_ = json.Unmarshal(childRaw, &childResp)
	dfChild := env.waitDispatchForTask(t, childResp.Task.TaskID, 5*time.Second)
	env.finishAttempt(t, dfChild, protocol.AttemptSucceeded)
	env.finishAttempt(t, df, protocol.AttemptSucceeded)

	code, _ = env.doAPI(t, http.MethodGet, "/api/tasks/"+childResp.Task.TaskID+"/context/goals", nil, nil)
	if code != http.StatusBadRequest {
		t.Fatalf("expected 400 on child task GoalTrail GET, got %d", code)
	}

	// Non-human actor cannot mutate GoalTrail directly on store.
	if _, _, err := env.st.UpdateTaskGoalTrail(ctx, taskID, protocol.ActorAgent, "agent:hub-node", protocol.UpdateTaskGoalRequest{
		Action: protocol.GoalActionStart,
		Title:  "Unauthorized agent goal",
	}); err == nil {
		t.Fatalf("expected non-human UpdateTaskGoalTrail to fail with ErrForbidden")
	}

	// 1. Initial GET falls back to original task goal.
	code, raw = env.doAPI(t, http.MethodGet, "/api/tasks/"+taskID+"/context/goals", nil, nil)
	if code != http.StatusOK {
		t.Fatalf("GET goals = %d: %s", code, string(raw))
	}
	var g0 protocol.GoalTrailView
	_ = json.Unmarshal(raw, &g0)
	if g0.ActiveGoalID != "goal_initial" || len(g0.GoalTrail) != 1 || g0.GoalTrail[0].Title != "初始任务目标：梳理上下文目标链架构" {
		t.Fatalf("unexpected fallback GoalTrailView: %+v", g0)
	}

	// 2. Start Goal B -> parks goal_initial, activates Goal B.
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+taskID+"/context/goals", protocol.UpdateTaskGoalRequest{
		Action: protocol.GoalActionStart,
		Title:  "实现 GoalTrail 事件回放与 Section 1 注入",
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("start goal B = %d: %s", code, string(raw))
	}
	var g1 protocol.GoalTrailView
	_ = json.Unmarshal(raw, &g1)
	if len(g1.GoalTrail) != 2 || g1.GoalTrail[0].State != protocol.GoalStateParked || g1.GoalTrail[1].State != protocol.GoalStateActive || g1.ActiveGoalID != g1.GoalTrail[1].ID {
		t.Fatalf("unexpected GoalTrail after start: %+v", g1)
	}
	goalBID := g1.ActiveGoalID

	// 3. Pivot from Goal B to Goal C -> Goal B becomes pivoted, Goal C active with previousGoalId=goalBID.
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+taskID+"/context/goals", protocol.UpdateTaskGoalRequest{
		Action: protocol.GoalActionPivot,
		Title:  "收敛里程碑唤醒去重与 WorkingView 预算校验",
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("pivot to goal C = %d: %s", code, string(raw))
	}
	var g2 protocol.GoalTrailView
	_ = json.Unmarshal(raw, &g2)
	if len(g2.GoalTrail) != 3 || g2.GoalTrail[1].State != protocol.GoalStatePivoted || g2.GoalTrail[2].PreviousGoalID != goalBID {
		t.Fatalf("unexpected GoalTrail after pivot: %+v", g2)
	}
	goalCID := g2.ActiveGoalID

	// 4. Verify AssembleWorkingView injects ONLY the active Goal C into Section 1 within 300-unit cap & <= 5,000 total.
	wv, err := env.srv.AssembleWorkingView(ctx, hub.WorkingViewRequest{
		TaskID:        taskID,
		TargetAdapter: protocol.AdapterAgy,
		Purpose:       "inspect",
	})
	if err != nil {
		t.Fatalf("AssembleWorkingView: %v", err)
	}
	if !strings.Contains(wv.Rendered, "收敛里程碑唤醒去重与 WorkingView 预算校验") {
		t.Fatalf("WorkingView missing active Goal C: %s", wv.Rendered)
	}
	if strings.Contains(wv.Rendered, "实现 GoalTrail 事件回放与 Section 1 注入") {
		t.Fatalf("WorkingView leaked pivoted Goal B into Section 1: %s", wv.Rendered)
	}
	if wv.TotalUnits > hub.WorkingViewMaxTotalUnits {
		t.Fatalf("WorkingView exceeded total cap: total=%d", wv.TotalUnits)
	}
	for _, sec := range wv.Sections {
		if sec.Units > sec.Budget {
			t.Fatalf("section %s exceeded cap: %d > %d", sec.Name, sec.Units, sec.Budget)
		}
	}

	// 5. Park Goal C -> 0 active goals (activeGoalId omitted), then Resume, then Finish.
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+taskID+"/context/goals", protocol.UpdateTaskGoalRequest{
		Action: protocol.GoalActionPark,
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("park goal C = %d: %s", code, string(raw))
	}
	var g3 protocol.GoalTrailView
	_ = json.Unmarshal(raw, &g3)
	if g3.ActiveGoalID != "" {
		t.Fatalf("expected empty activeGoalId when all goals parked, got %q", g3.ActiveGoalID)
	}
	if strings.Contains(string(raw), `"activeGoalId"`) {
		t.Fatalf("expected activeGoalId omitted in JSON when none active: %s", string(raw))
	}

	// Resuming a pivoted goal must fail (400), resuming parked goalCID succeeds.
	code, _ = env.doAPI(t, http.MethodPost, "/api/tasks/"+taskID+"/context/goals", protocol.UpdateTaskGoalRequest{
		Action: protocol.GoalActionResume,
		GoalID: goalBID,
	}, nil)
	if code != http.StatusBadRequest {
		t.Fatalf("expected 400 when resuming pivoted goal, got %d", code)
	}

	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+taskID+"/context/goals", protocol.UpdateTaskGoalRequest{
		Action: protocol.GoalActionResume,
		GoalID: goalCID,
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("resume parked goal C = %d: %s", code, string(raw))
	}
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+taskID+"/context/goals", protocol.UpdateTaskGoalRequest{
		Action: protocol.GoalActionFinish,
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("finish goal C = %d: %s", code, string(raw))
	}
	var gDone protocol.GoalTrailView
	_ = json.Unmarshal(raw, &gDone)
	if gDone.ActiveGoalID != "" || gDone.GoalTrail[2].State != protocol.GoalStateDone {
		t.Fatalf("expected Goal C marked done with no active goal, got %+v", gDone)
	}

	// 6. Hebi8 main session fold MUST NOT auto-finish active goal AND clears timeline ContextUsage to nil.
	code, raw = env.doAPI(t, http.MethodGet, "/api/hebi8/main", nil, nil)
	if code != http.StatusOK {
		t.Fatalf("GET /api/hebi8/main = %d: %s", code, string(raw))
	}
	var h8Main protocol.Hebi8MainResponse
	_ = json.Unmarshal(raw, &h8Main)
	hebi8ID := h8Main.Task.TaskID

	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+hebi8ID+"/context/goals", protocol.UpdateTaskGoalRequest{
		Action: protocol.GoalActionStart,
		Title:  "跨天跟进 Wave 3 主线",
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("start Hebi8 goal = %d: %s", code, string(raw))
	}

	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+hebi8ID+"/followup", map[string]any{
		"message": "记录今日第一轮沟通",
		"mode":    "queue",
	}, nil)
	if code != http.StatusOK && code != http.StatusCreated && code != http.StatusAccepted {
		t.Fatalf("Hebi8 followup = %d: %s", code, string(raw))
	}
	dfH8 := env.waitDispatchForTask(t, hebi8ID, 5*time.Second)
	now := time.Now().UnixMilli()
	sendRunnerJSON(t, ctx, env.runnerConn, protocol.AttemptOutboxBatchFrame{
		Type:       protocol.RunnerMsgOutboxBatch,
		AttemptID:  dfH8.AttemptID,
		LeaseToken: dfH8.LeaseToken,
		Items: []protocol.OutboxItem{
			{
				OutboxSeq: 1,
				EventID:   "evt_h8_run_" + dfH8.AttemptID,
				FrameType: protocol.OutboxFrameState,
				Payload: map[string]any{
					"state":             string(protocol.AttemptRunning),
					"providerSessionId": "prov_h8_gen1",
				},
				TS: now,
			},
			{
				OutboxSeq: 2,
				EventID:   "evt_h8_evwrap_" + dfH8.AttemptID,
				FrameType: protocol.OutboxFrameEvents,
				Payload: map[string]any{
					"events": []map[string]any{
						{
							"eventId":    "evt_h8_usage_" + dfH8.AttemptID,
							"kind":       string(protocol.EventACPUsage),
							"visibility": string(protocol.VisibilityRawACP),
							"actorKind":  string(protocol.ActorAgent),
							"actorId":    string(dfH8.Adapter),
							"payload":    map[string]any{"used": 84000, "size": 200000},
							"createdAt":  now + 1,
						},
						{
							"eventId":    "evt_h8_msg_" + dfH8.AttemptID,
							"kind":       string(protocol.EventACPMessageBatch),
							"visibility": string(protocol.VisibilityTimeline),
							"actorKind":  string(protocol.ActorAgent),
							"actorId":    string(dfH8.Adapter),
							"payload":    map[string]any{"role": "assistant", "text": "第一轮沟通已记录。"},
							"createdAt":  now + 2,
						},
					},
				},
				TS: now + 2,
			},
			{
				OutboxSeq: 3,
				EventID:   "evt_h8_done_" + dfH8.AttemptID,
				FrameType: protocol.OutboxFrameState,
				Payload: map[string]any{
					"state":            string(protocol.AttemptSucceeded),
					"stopReason":       "end_turn",
					"completionSource": string(protocol.CompletionPromptEndTurn),
				},
				TS: now + 3,
			},
		},
	})
	waitAttemptTerminalLocal(t, env.st, dfH8.AttemptID)

	tlBeforeFold, err := env.st.GetTaskTimeline(ctx, hebi8ID, 0, false)
	if err != nil || tlBeforeFold.ContextUsage == nil || tlBeforeFold.ContextUsage.Used != 84000 {
		t.Fatalf("expected ContextUsage=84000 before fold, got %+v err=%v", tlBeforeFold.ContextUsage, err)
	}

	code, raw = env.doAPI(t, http.MethodPost, "/api/hebi8/fold", map[string]any{}, nil)
	if code != http.StatusCreated {
		t.Fatalf("POST /api/hebi8/fold = %d: %s", code, string(raw))
	}
	tlAfterFold, err := env.st.GetTaskTimeline(ctx, hebi8ID, 0, false)
	if err != nil {
		t.Fatalf("GetTaskTimeline after fold: %v", err)
	}
	if tlAfterFold.ContextUsage != nil {
		t.Fatalf("expected ContextUsage reset to nil immediately after Hebi8 fold, got %+v", tlAfterFold.ContextUsage)
	}
	h8GoalsAfterFold, err := env.st.GetTaskGoalTrail(ctx, hebi8ID)
	if err != nil || h8GoalsAfterFold.ActiveGoalID == "" || h8GoalsAfterFold.GoalTrail[0].State != protocol.GoalStateActive {
		t.Fatalf("fold MUST NOT auto-finish active Hebi8 goal: %+v err=%v", h8GoalsAfterFold, err)
	}
}

func TestWave3B_MilestoneWakeGateSuppressesSingleReturnButNotFailure(t *testing.T) {
	env := setupBusHubEnv(t)
	ctx := context.Background()

	// Create parent task.
	code, raw := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", map[string]any{
		"title":     "Milestone Coordinator",
		"goal":      "Wait only for combined milestone completion",
		"adapter":   "agy",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create parent = %d: %s", code, string(raw))
	}
	var parent protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &parent)
	parentID := parent.Task.TaskID
	dfParent := env.waitDispatchForTask(t, parentID, 5*time.Second)

	// Spawn worker A and worker B (normal settlePolicy="immediate", no barrierGroup), plus worker C for failure check.
	spawnWorker := func(title string) (string, protocol.AttemptDispatchFrame) {
		c, r := env.doRunnerDelegate(t, "spawn", map[string]any{
			"parentTaskId":    parentID,
			"parentAttemptId": dfParent.AttemptID,
			"title":           title,
			"goal":            "Execute step",
			"adapter":         "agy",
		})
		if c != http.StatusCreated {
			t.Fatalf("spawn %s = %d: %s", title, c, string(r))
		}
		var resp protocol.CreateTaskResponse
		_ = json.Unmarshal(r, &resp)
		return resp.Task.TaskID, env.waitDispatchForTask(t, resp.Task.TaskID, 5*time.Second)
	}

	workerAID, dfA := spawnWorker("Worker A")
	workerBID, dfB := spawnWorker("Worker B")
	workerCID, dfC := spawnWorker("Worker C")
	env.finishAttempt(t, dfParent, protocol.AttemptSucceeded)

	// Arm a Milestone WakeGate ("只在里程碑唤醒") covering Worker A + Worker B, and another covering Worker C + dummy.
	code, raw = env.doAPI(t, http.MethodPost, "/api/v1/bus/gates", map[string]any{
		"target_mailbox": "task:" + parentID,
		"title":          "里程碑唤醒 · A+B",
		"required_facts": []string{
			"task:" + workerAID + "=succeeded",
			"task:" + workerBID + "=succeeded",
		},
		"wake_prompt": "里程碑 A+B 已全部就绪，请汇总。",
		"meta": map[string]any{
			"milestone_preset":       true,
			"suppress_single_return": true,
		},
	}, nil)
	if code != http.StatusCreated && code != http.StatusOK {
		t.Fatalf("create milestone wake gate AB = %d: %s", code, string(raw))
	}

	code, raw = env.doAPI(t, http.MethodPost, "/api/v1/bus/gates", map[string]any{
		"target_mailbox": "task:" + parentID,
		"title":          "里程碑唤醒 · C+Pending",
		"required_facts": []string{
			"task:" + workerCID + "=succeeded",
			"custom:manual_signoff=ready",
		},
		"wake_prompt": "里程碑 C 已就绪。",
		"meta": map[string]any{
			"milestone_preset":       true,
			"suppress_single_return": true,
		},
	}, nil)
	if code != http.StatusCreated && code != http.StatusOK {
		t.Fatalf("create milestone wake gate C = %d: %s", code, string(raw))
	}

	// 1. Worker A succeeds alone -> single-return parent wakeup MUST be suppressed (parent stays at 1 attempt)!
	env.finishAttempt(t, dfA, protocol.AttemptSucceeded)
	time.Sleep(450 * time.Millisecond)
	tlMid, err := env.st.GetTaskTimeline(ctx, parentID, 0, false)
	if err != nil {
		t.Fatalf("GetTaskTimeline mid: %v", err)
	}
	if len(tlMid.Attempts) != 1 || tlMid.Task.ActiveAttemptID != "" {
		t.Fatalf("expected parent to remain un-woken when only Worker A succeeded under milestone gate, got attempts=%d active=%q", len(tlMid.Attempts), tlMid.Task.ActiveAttemptID)
	}

	// 2. Worker B succeeds -> Milestone WakeGate A+B is now fully satisfied and wakes parent ONCE!
	env.finishAttempt(t, dfB, protocol.AttemptSucceeded)
	dfMilestone := env.waitDispatchForTask(t, parentID, 5*time.Second)
	env.finishAttempt(t, dfMilestone, protocol.AttemptSucceeded)

	// Confirm no duplicate extra attempt was queued after milestone wake settled.
	time.Sleep(350 * time.Millisecond)
	tlAfterAB, err := env.st.GetTaskTimeline(ctx, parentID, 0, false)
	if err != nil {
		t.Fatalf("GetTaskTimeline after AB: %v", err)
	}
	if len(tlAfterAB.Attempts) != 2 {
		t.Fatalf("expected exactly 2 parent attempts (initial + 1 milestone wakeup), got %d", len(tlAfterAB.Attempts))
	}

	// 3. Worker C FAILS -> failure notification MUST NOT be suppressed by milestone gate and wakes parent immediately!
	env.finishAttempt(t, dfC, protocol.AttemptFailed)
	dfFailWake := env.waitDispatchForTask(t, parentID, 5*time.Second)
	env.finishAttempt(t, dfFailWake, protocol.AttemptSucceeded)
}

func TestWave3B_Round1ReviewRegressions(t *testing.T) {
	env := setupBusHubEnv(t)
	ctx := context.Background()

	// -------------------------------------------------------------------------
	// 1. Post-milestone followup on Worker A MUST NOT be suppressed by an already-triggered gate!
	// -------------------------------------------------------------------------
	code, raw := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", map[string]any{
		"title":   "Post-Milestone Parent",
		"goal":    "Receive followups after milestone fires",
		"adapter": "agy",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create parent = %d: %s", code, string(raw))
	}
	var parentResp protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &parentResp)
	parentID := parentResp.Task.TaskID
	dfParent := env.waitDispatchForTask(t, parentID, 5*time.Second)

	spawnChild := func(title string) (string, protocol.AttemptDispatchFrame) {
		c, r := env.doRunnerDelegate(t, "spawn", map[string]any{
			"parentTaskId":    parentID,
			"parentAttemptId": dfParent.AttemptID,
			"title":           title,
			"goal":            "Run milestone subtask",
			"adapter":         "agy",
		})
		if c != http.StatusCreated {
			t.Fatalf("spawn %s = %d: %s", title, c, string(r))
		}
		var cr protocol.CreateTaskResponse
		_ = json.Unmarshal(r, &cr)
		return cr.Task.TaskID, env.waitDispatchForTask(t, cr.Task.TaskID, 5*time.Second)
	}
	childAID, dfA1 := spawnChild("Subtask A")
	childBID, dfB1 := spawnChild("Subtask B")
	env.finishAttempt(t, dfParent, protocol.AttemptSucceeded)

	code, raw = env.doAPI(t, http.MethodPost, "/api/v1/bus/gates", map[string]any{
		"target_mailbox": "task:" + parentID,
		"title":          "Milestone A+B",
		"required_facts": []string{
			"task:" + childAID + "=succeeded",
			"task:" + childBID + "=succeeded",
		},
		"wake_prompt": "A+B milestone reached.",
		"meta": map[string]any{
			"milestone_preset":       true,
			"suppress_single_return": true,
		},
	}, nil)
	if code != http.StatusCreated && code != http.StatusOK {
		t.Fatalf("create gate = %d: %s", code, string(raw))
	}

	env.finishAttempt(t, dfA1, protocol.AttemptSucceeded)
	env.finishAttempt(t, dfB1, protocol.AttemptSucceeded)
	dfParentMilestone := env.waitDispatchForTask(t, parentID, 5*time.Second)
	env.finishAttempt(t, dfParentMilestone, protocol.AttemptSucceeded)

	// Now send a NEW followup on Subtask A after the milestone gate already triggered:
	// Parent MUST receive normal child_result wakeup for Subtask A's new attempt!
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+childAID+"/followup", map[string]any{
		"message": "执行里程碑之后的追加修复",
		"mode":    "queue",
	}, nil)
	if code != http.StatusOK && code != http.StatusCreated && code != http.StatusAccepted {
		t.Fatalf("followup on child A = %d: %s", code, string(raw))
	}
	dfA2 := env.waitDispatchForTask(t, childAID, 5*time.Second)
	env.finishAttempt(t, dfA2, protocol.AttemptSucceeded)
	dfParentPostMilestone := env.waitDispatchForTask(t, parentID, 5*time.Second)
	env.finishAttempt(t, dfParentPostMilestone, protocol.AttemptSucceeded)

	// -------------------------------------------------------------------------
	// 2. Post-reset GoalActionResume keeps UI GoalTrail and WorkingView aligned
	// -------------------------------------------------------------------------
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+parentID+"/context/goals", protocol.UpdateTaskGoalRequest{
		Action: protocol.GoalActionStart,
		Title:  "重置前的阶段目标 Alpha",
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("start goal Alpha = %d: %s", code, string(raw))
	}
	var gvAlpha protocol.GoalTrailView
	_ = json.Unmarshal(raw, &gvAlpha)
	goalAlphaID := gvAlpha.ActiveGoalID

	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+parentID+"/context/goals", protocol.UpdateTaskGoalRequest{
		Action: protocol.GoalActionPark,
		GoalID: goalAlphaID,
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("park goal Alpha = %d: %s", code, string(raw))
	}

	// Perform explicit session reset (fork_new_session advances delta_floor_event_seq & delta_floor_attempt_no).
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+parentID+"/followup", map[string]any{
		"message": "开启全新上下文会话",
		"mode":    "fork_new_session",
	}, nil)
	if code != http.StatusOK && code != http.StatusCreated && code != http.StatusAccepted {
		t.Fatalf("fork_new_session = %d: %s", code, string(raw))
	}
	dfReset := env.waitDispatchForTask(t, parentID, 5*time.Second)
	env.finishAttempt(t, dfReset, protocol.AttemptSucceeded)

	// Start Goal Beta after reset, then resume pre-reset Goal Alpha!
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+parentID+"/context/goals", protocol.UpdateTaskGoalRequest{
		Action: protocol.GoalActionStart,
		Title:  "重置后的新目标 Beta",
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("start goal Beta = %d: %s", code, string(raw))
	}

	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+parentID+"/context/goals", protocol.UpdateTaskGoalRequest{
		Action: protocol.GoalActionResume,
		GoalID: goalAlphaID,
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("resume pre-reset goal Alpha = %d: %s", code, string(raw))
	}
	var gvResumed protocol.GoalTrailView
	_ = json.Unmarshal(raw, &gvResumed)
	if gvResumed.ActiveGoalID != goalAlphaID {
		t.Fatalf("expected resumed pre-reset goal Alpha active, got %+v", gvResumed)
	}

	wvAfterResume, err := env.srv.AssembleWorkingView(ctx, hub.WorkingViewRequest{
		TaskID:        parentID,
		TargetAdapter: protocol.AdapterAgy,
		Purpose:       "inspect",
	})
	if err != nil {
		t.Fatalf("AssembleWorkingView after post-reset resume: %v", err)
	}
	if !strings.Contains(wvAfterResume.Rendered, "重置前的阶段目标 Alpha") || strings.Contains(wvAfterResume.Rendered, "重置后的新目标 Beta") {
		t.Fatalf("WorkingView out of sync with post-reset resumed goal Alpha:\n%s", wvAfterResume.Rendered)
	}

	// -------------------------------------------------------------------------
	// 3. Linear rollover :renew switching / interrupted preserves prior generation ContextUsage
	// -------------------------------------------------------------------------
	_, _ = env.doAPI(t, http.MethodPut, "/api/v1/settings/rollover", map[string]any{"enabled": false}, nil)
	code, raw = env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", map[string]any{
		"title":   "Rollover Ring Continuity",
		"goal":    "Preserve usage ring across switching and interrupted :renew",
		"adapter": "agy",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create rollover task = %d: %s", code, string(raw))
	}
	var roCreated protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &roCreated)
	roTaskID := roCreated.Task.TaskID
	dfRo1 := env.waitDispatchForTask(t, roTaskID, 5*time.Second)

	now := time.Now().UnixMilli()
	proseTargetID := "evt_ro_prose_" + dfRo1.AttemptID
	sendRunnerJSON(t, ctx, env.runnerConn, protocol.AttemptOutboxBatchFrame{
		Type:       protocol.RunnerMsgOutboxBatch,
		AttemptID:  dfRo1.AttemptID,
		LeaseToken: dfRo1.LeaseToken,
		Items: []protocol.OutboxItem{
			{
				OutboxSeq: 1,
				EventID:   "evt_ro_run_" + dfRo1.AttemptID,
				FrameType: protocol.OutboxFrameState,
				Payload: map[string]any{
					"state":             string(protocol.AttemptRunning),
					"providerSessionId": "prov_ro_gen1",
				},
				TS: now,
			},
			{
				OutboxSeq: 2,
				EventID:   "evt_ro_ev_" + dfRo1.AttemptID,
				FrameType: protocol.OutboxFrameEvents,
				Payload: map[string]any{
					"events": []map[string]any{
						{
							"eventId":    "evt_ro_usage_" + dfRo1.AttemptID,
							"kind":       string(protocol.EventACPUsage),
							"visibility": string(protocol.VisibilityRawACP),
							"actorKind":  string(protocol.ActorAgent),
							"actorId":    string(dfRo1.Adapter),
							"payload":    map[string]any{"used": 145000, "size": 200000},
							"createdAt":  now + 1,
						},
						{
							"eventId":    proseTargetID,
							"kind":       string(protocol.EventACPMessageBatch),
							"visibility": string(protocol.VisibilityTimeline),
							"actorKind":  string(protocol.ActorAgent),
							"actorId":    string(dfRo1.Adapter),
							"payload":    map[string]any{"role": "assistant", "text": "Gen 1 baseline prose."},
							"createdAt":  now + 2,
						},
					},
				},
				TS: now + 2,
			},
			{
				OutboxSeq: 3,
				EventID:   "evt_ro_done_" + dfRo1.AttemptID,
				FrameType: protocol.OutboxFrameState,
				Payload: map[string]any{
					"state":            string(protocol.AttemptSucceeded),
					"stopReason":       "end_turn",
					"completionSource": string(protocol.CompletionPromptEndTurn),
				},
				TS: now + 3,
			},
		},
	})
	waitAttemptTerminalLocal(t, env.st, dfRo1.AttemptID)

	// Trigger manual /rollover -> :seal
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+roTaskID+"/followup", map[string]any{
		"message": "/rollover",
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("manual /rollover = %d: %s", code, string(raw))
	}
	dfSeal := env.waitDispatchForTask(t, roTaskID, 5*time.Second)
	nowSeal := time.Now().UnixMilli()
	sendRunnerJSON(t, ctx, env.runnerConn, protocol.AttemptOutboxBatchFrame{
		Type:       protocol.RunnerMsgOutboxBatch,
		AttemptID:  dfSeal.AttemptID,
		LeaseToken: dfSeal.LeaseToken,
		Items: []protocol.OutboxItem{
			{
				OutboxSeq: 1,
				EventID:   "evt_seal_run_" + dfSeal.AttemptID,
				FrameType: protocol.OutboxFrameState,
				Payload:   map[string]any{"state": string(protocol.AttemptRunning), "providerSessionId": "prov_ro_gen1"},
				TS:        nowSeal,
			},
			{
				OutboxSeq: 2,
				EventID:   "evt_seal_msg_" + dfSeal.AttemptID,
				FrameType: protocol.OutboxFrameEvents,
				Payload: map[string]any{
					"events": []map[string]any{
						{
							"eventId":    "evt_seal_txt_" + dfSeal.AttemptID,
							"kind":       string(protocol.EventACPMessageBatch),
							"visibility": string(protocol.VisibilityRawACP),
							"actorKind":  string(protocol.ActorAgent),
							"actorId":    string(dfSeal.Adapter),
							"payload":    map[string]any{"text": `{"title":"Gen 1 Sealed","tags":["orbit","wave3b"],"summary":"Sealed gen 1","goalAndPlan":"Keep ring","lockedInvariants":[],"decisionsAndDeadEnds":[],"workspaceFacts":"","openAndNext":""}`},
							"createdAt":  nowSeal + 1,
						},
					},
				},
				TS: nowSeal + 1,
			},
			{
				OutboxSeq: 3,
				EventID:   "evt_seal_done_" + dfSeal.AttemptID,
				FrameType: protocol.OutboxFrameState,
				Payload:   map[string]any{"state": string(protocol.AttemptSucceeded), "stopReason": "end_turn", "completionSource": string(protocol.CompletionPromptEndTurn)},
				TS:        nowSeal + 2,
			},
		},
	})
	waitAttemptTerminalLocal(t, env.st, dfSeal.AttemptID)
	waitForCondition(t, 5*time.Second, "rollover sealed", func() bool {
		tl, e := env.st.GetTaskTimeline(ctx, roTaskID, 0, false)
		return e == nil && tl.Rollover != nil && tl.Rollover.PendingSwitch
	})

	// Followup triggers :renew (switching), locking old agent_sessions BEFORE :renew finishes!
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+roTaskID+"/followup", map[string]any{
		"message": "触发惰性切代但中途停止",
		"mode":    "queue",
	}, nil)
	if code != http.StatusOK && code != http.StatusCreated && code != http.StatusAccepted {
		t.Fatalf("followup starting :renew = %d: %s", code, string(raw))
	}
	dfRenew := env.waitDispatchForTask(t, roTaskID, 5*time.Second)
	if dfRenew.TriggerKind != protocol.TriggerRolloverRenew {
		t.Fatalf("expected TriggerRolloverRenew, got %s", dfRenew.TriggerKind)
	}

	// While :renew is switching, ContextUsage MUST still report Gen 1's 145000!
	tlSwitching, err := env.st.GetTaskTimeline(ctx, roTaskID, 0, false)
	if err != nil || tlSwitching.ContextUsage == nil || tlSwitching.ContextUsage.Used != 145000 {
		t.Fatalf("expected ContextUsage=145000 preserved during :renew switching, got %+v err=%v", tlSwitching.ContextUsage, err)
	}

	// Cancel/interrupt :renew via POST /api/tasks/{id}/cancel -> ContextUsage MUST still stay 145000!
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+roTaskID+"/cancel", map[string]any{}, nil)
	if code != http.StatusOK {
		t.Fatalf("cancel :renew = %d: %s", code, string(raw))
	}
	sendRunnerJSON(t, ctx, env.runnerConn, protocol.AttemptOutboxBatchFrame{
		Type:       protocol.RunnerMsgOutboxBatch,
		AttemptID:  dfRenew.AttemptID,
		LeaseToken: dfRenew.LeaseToken,
		Items: []protocol.OutboxItem{
			{
				OutboxSeq: 1,
				EventID:   "evt_renew_cancel_" + dfRenew.AttemptID,
				FrameType: protocol.OutboxFrameState,
				Payload:   map[string]any{"state": string(protocol.AttemptCancelled), "stopReason": "cancelled"},
				TS:        time.Now().UnixMilli(),
			},
		},
	})
	waitAttemptTerminalLocal(t, env.st, dfRenew.AttemptID)
	waitForCondition(t, 5*time.Second, "rollover interrupted settled", func() bool {
		tl, e := env.st.GetTaskTimeline(ctx, roTaskID, 0, false)
		return e == nil && len(tl.RolloverRuns) > 0 && tl.RolloverRuns[len(tl.RolloverRuns)-1].Status == protocol.RolloverStatusInterrupted
	})
	tlInterrupted, err := env.st.GetTaskTimeline(ctx, roTaskID, 0, false)
	if err != nil || tlInterrupted.ContextUsage == nil || tlInterrupted.ContextUsage.Used != 145000 {
		t.Fatalf("expected ContextUsage=145000 preserved after interrupted :renew, got %+v err=%v", tlInterrupted.ContextUsage, err)
	}

	// -------------------------------------------------------------------------
	// 4. ReactionEvents survive >500 timeline events, >200 reverse correlation, & crash journal recovery
	// -------------------------------------------------------------------------
	// Persist a pre-delivery pending reaction action and verify RecoverPendingWave2Work reconciles it!
	_, _, err = env.st.BeginHumanTaskReactionAction(ctx, roTaskID, "owner", protocol.TaskReactionRequest{
		TargetID: proseTargetID,
		Emoji:    protocol.ReactionThumbsUp,
		Active:   true,
		ActionID: "act_crash_recover_1",
	})
	if err != nil {
		t.Fatalf("BeginHumanTaskReactionAction: %v", err)
	}
	env.srv.RecoverPendingWave2Work(ctx)
	recoveredEv, err := env.st.FindHumanTaskReactionEventByAction(ctx, roTaskID, "act_crash_recover_1")
	if err != nil || recoveredEv == nil {
		t.Fatalf("expected RecoverPendingWave2Work to reconcile pending reaction action, got ev=%+v err=%v", recoveredEv, err)
	}
	firstMsgID, _ := recoveredEv.Payload["msgId"].(string)
	if firstMsgID == "" {
		t.Fatalf("expected reconciled reaction event to carry busd msgId, got %+v", recoveredEv.Payload)
	}

	// Append 520 timeline events (including 210 reactions on other dummy targets) to push recoveredEv outside 500-event page AND 200-reaction window!
	for i := range 215 {
		_, _, err := env.st.RecordHumanTaskReaction(ctx, roTaskID, "owner", protocol.TaskReactionRequest{
			TargetID: "msg_other_hist",
			Emoji:    protocol.ReactionEyes,
			Active:   i%2 == 0,
			ActionID: "act_bulk_r_" + time.Duration(i).String(),
		}, "msg_bulk_"+time.Duration(i).String())
		if err != nil {
			t.Fatalf("bulk reaction #%d: %v", i, err)
		}
	}
	for i := range 310 {
		_, _, err := env.st.UpdateTaskGoalTrail(ctx, roTaskID, protocol.ActorHuman, "owner", protocol.UpdateTaskGoalRequest{
			Action: protocol.GoalActionStart,
			Title:  "填充长历史事件 " + time.Duration(i).String(),
		})
		if err != nil {
			t.Fatalf("bulk goal #%d: %v", i, err)
		}
	}

	// Verify ResolveReactionTargetByFeedbackMsgID still resolves firstMsgID (>215 reactions ago)!
	resolvedTarget, found, err := env.st.ResolveReactionTargetByFeedbackMsgID(ctx, roTaskID, firstMsgID)
	if err != nil || !found || resolvedTarget != proseTargetID {
		t.Fatalf("expected ResolveReactionTargetByFeedbackMsgID across >200 reactions to resolve %s, got found=%v target=%q err=%v", proseTargetID, found, resolvedTarget, err)
	}

	// Verify GetTaskTimeline still exposes recoveredEv inside ReactionEvents even when pushed outside the 500-event Events window!
	tlLong, err := env.st.GetTaskTimeline(ctx, roTaskID, 0, false)
	if err != nil {
		t.Fatalf("GetTaskTimeline long: %v", err)
	}
	inPage := false
	for _, ev := range tlLong.Events {
		if ev.EventID == recoveredEv.EventID {
			inPage = true
			break
		}
	}
	if inPage {
		t.Fatalf("expected recoveredEv to have fallen outside the 500-event timeline page")
	}
	inReactionEvents := false
	for _, ev := range tlLong.ReactionEvents {
		if ev.EventID == recoveredEv.EventID {
			inReactionEvents = true
			break
		}
	}
	if !inReactionEvents {
		t.Fatalf("expected TaskTimelineResponse.ReactionEvents to retain latest reaction state past 500-event page cap")
	}
}

func TestWave3B_Round2ReviewRegressions(t *testing.T) {
	env := setupBusHubEnv(t)
	ctx := context.Background()

	// -------------------------------------------------------------------------
	// 1. Pre-arm milestone WakeGate backlog & disabled-bus suppression deferral (#5 & #8)
	// -------------------------------------------------------------------------
	code, raw := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", map[string]any{
		"title":   "R2 Milestone Parent",
		"goal":    "Never suppress pre-arm backlog or double-wake on disabled bus",
		"adapter": "agy",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create parent = %d: %s", code, string(raw))
	}
	var pResp protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &pResp)
	parentID := pResp.Task.TaskID
	dfParent := env.waitDispatchForTask(t, parentID, 5*time.Second)

	cPre, rPre := env.doRunnerDelegate(t, "spawn", map[string]any{
		"parentTaskId":    parentID,
		"parentAttemptId": dfParent.AttemptID,
		"title":           "Pre-Arm Child",
		"goal":            "Finish before gate exists",
		"adapter":         "agy",
		"settlePolicy":    "immediate",
	})
	if cPre != http.StatusCreated {
		t.Fatalf("spawn pre-arm child = %d: %s", cPre, string(rPre))
	}
	var cPreResp protocol.CreateTaskResponse
	_ = json.Unmarshal(rPre, &cPreResp)
	childID := cPreResp.Task.TaskID
	dfChildPre := env.waitDispatchForTask(t, childID, 5*time.Second)

	cPost, rPost := env.doRunnerDelegate(t, "spawn", map[string]any{
		"parentTaskId":    parentID,
		"parentAttemptId": dfParent.AttemptID,
		"title":           "Post-Arm Worker Child",
		"goal":            "Finish after gate is armed",
		"adapter":         "agy",
		"settlePolicy":    "immediate",
	})
	if cPost != http.StatusCreated {
		t.Fatalf("spawn post-arm worker child = %d: %s", cPost, string(rPost))
	}
	var cPostResp protocol.CreateTaskResponse
	_ = json.Unmarshal(rPost, &cPostResp)
	postChildID := cPostResp.Task.TaskID
	dfChildPost := env.waitDispatchForTask(t, postChildID, 5*time.Second)

	// Put parent into needs_verification so dfChildPre's notification remains status='pending' in retry backlog!
	env.finishAttempt(t, dfParent, protocol.AttemptNeedsVerification)
	waitAttemptTerminalLocal(t, env.st, dfParent.AttemptID)

	// ChildPre finishes and settles Wave 2 terminal facts BEFORE any milestone gate exists,
	// while its child_parent_notifications row stays status='pending' awaiting parent verification!
	env.finishAttempt(t, dfChildPre, protocol.AttemptSucceeded)
	waitForCondition(t, 5*time.Second, "pre-arm child wave2_settled=1 and pending notification", func() bool {
		var settled int
		var st string
		e1 := env.st.ReadDB().QueryRowContext(ctx, `SELECT wave2_settled FROM attempts WHERE attempt_id = ?`, dfChildPre.AttemptID).Scan(&settled)
		e2 := env.st.ReadDB().QueryRowContext(ctx, `SELECT status FROM child_parent_notifications WHERE child_attempt_id = ?`, dfChildPre.AttemptID).Scan(&st)
		return e1 == nil && settled == 1 && e2 == nil && st == "pending"
	})

	// Now arm a milestone gate requiring BOTH task:<childID>=succeeded (already settled pre-arm!)
	// AND task:<postChildID>=succeeded + custom:extra=ok!
	time.Sleep(5 * time.Millisecond)
	code, raw = env.doAPI(t, http.MethodPost, "/api/v1/bus/gates", map[string]any{
		"target_mailbox": "task:" + parentID,
		"title":          "Late-Armed Milestone",
		"required_facts": []string{
			"task:" + childID + "=succeeded",
			"task:" + postChildID + "=succeeded",
			"custom:extra=ok",
		},
		"wake_prompt": "Late milestone complete.",
		"meta": map[string]any{
			"milestone_preset":       true,
			"suppress_single_return": true,
		},
	}, nil)
	if code != http.StatusCreated && code != http.StatusOK {
		t.Fatalf("create late gate = %d: %s", code, string(raw))
	}

	// Pre-arm attempt dfChildPre MUST NOT be suppressed while the late gate is armed!
	if gid, sup, sErr := env.st.ShouldSuppressSingleReturnByWakeGate(ctx, childID, parentID, dfChildPre.AttemptID); sErr != nil || sup {
		t.Fatalf("expected pre-arm attempt %s NOT to be suppressed by late armed gate %s, got sup=%v err=%v", dfChildPre.AttemptID, gid, sup, sErr)
	}

	// Human verifies parent -> clears needs_verification and drains pre-arm child notification WHILE late gate is armed!
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+parentID+"/followup", protocol.FollowupTaskRequest{
		Message:           "Site verified, resume",
		Mode:              protocol.FollowupModeQueue,
		VerifiedSite:      true,
		VerifiedAttemptID: dfParent.AttemptID,
	}, nil)
	if code != http.StatusCreated && code != http.StatusOK {
		t.Fatalf("verify parent = %d: %s", code, string(raw))
	}
	dfParentVerified := env.waitDispatchForTask(t, parentID, 5*time.Second)
	env.finishAttempt(t, dfParentVerified, protocol.AttemptSucceeded)
	waitAttemptTerminalLocal(t, env.st, dfParentVerified.AttemptID)
	_, _ = env.st.WriteDB().ExecContext(ctx, `UPDATE child_parent_notifications SET next_retry_at = 0 WHERE child_attempt_id = ?`, dfChildPre.AttemptID)
	env.srv.ProcessPendingChildNotifications(ctx)
	dfPreWake := env.waitDispatchForTask(t, parentID, 5*time.Second)
	env.finishAttempt(t, dfPreWake, protocol.AttemptSucceeded)
	waitAttemptTerminalLocal(t, env.st, dfPreWake.AttemptID)

	// Now finish post-arm worker dfChildPost while gate IS armed -> covered_attempts_json records dfChildPost and suppresses single return!
	env.finishAttempt(t, dfChildPost, protocol.AttemptSucceeded)
	waitForCondition(t, 5*time.Second, "post-arm child wave2_settled=1 and silent delivery settled", func() bool {
		var settled int
		var st string
		e1 := env.st.ReadDB().QueryRowContext(ctx, `SELECT wave2_settled FROM attempts WHERE attempt_id = ?`, dfChildPost.AttemptID).Scan(&settled)
		e2 := env.st.ReadDB().QueryRowContext(ctx, `SELECT status FROM child_parent_notifications WHERE child_attempt_id = ?`, dfChildPost.AttemptID).Scan(&st)
		return e1 == nil && settled == 1 && e2 == nil && st == "skipped"
	})

	// Re-arm dfChildPost's child_parent_notification to 'pending' while temporarily locking out env.srv's
	// 200ms maintenance drain (or on a cloned DB) so env.srv (bus-enabled) does not race with noBusSrv!
	noBusDir := shortTestDir(t, "h8onobus*")
	noBusDB := filepath.Join(noBusDir, "nobus.db")
	if _, err := env.st.WriteDB().ExecContext(ctx, `VACUUM INTO ?`, noBusDB); err != nil {
		t.Fatalf("VACUUM INTO nobus.db: %v", err)
	}
	noBusSt, err := store.Open(ctx, noBusDB)
	if err != nil {
		t.Fatalf("open nobus.db: %v", err)
	}
	t.Cleanup(func() { _ = noBusSt.Close() })
	_, err = noBusSt.WriteDB().ExecContext(ctx, `
		UPDATE child_parent_notifications SET status = 'pending', next_retry_at = 0, last_error = '' WHERE child_attempt_id = ?
	`, dfChildPost.AttemptID)
	if err != nil {
		t.Fatalf("reset child_parent_notification to pending: %v", err)
	}
	noBusCfg := protocol.DefaultHubConfig()
	noBusCfg.ListenAddr = "127.0.0.1:0"
	noBusCfg.DataDir = noBusDir
	noBusCfg.ConfigDir = noBusDir
	noBusSrv, err := hub.NewServer(ctx, hub.ServerOptions{
		Store:     noBusSt,
		HubConfig: noBusCfg,
		BusBin:    "",
	})
	if err != nil {
		t.Fatalf("NewServer(noBus): %v", err)
	}
	noBusSrv.ProcessPendingChildNotifications(ctx)

	// While bus is disabled, suppressed single delivery MUST defer (parent MUST NOT receive ordinary followup wakeup!).
	tlDisabledBus, err := noBusSt.GetTaskTimeline(ctx, parentID, 0, false)
	if err != nil {
		t.Fatalf("GetTaskTimeline disabled bus: %v", err)
	}
	if len(tlDisabledBus.Attempts) != 3 || tlDisabledBus.Task.ActiveAttemptID != "" {
		t.Fatalf("expected suppressed delivery to defer while bus disabled (parent attempts=3), got attempts=%d active=%q", len(tlDisabledBus.Attempts), tlDisabledBus.Task.ActiveAttemptID)
	}
	var notifState string
	if err := noBusSt.ReadDB().QueryRowContext(ctx, `SELECT status FROM child_parent_notifications WHERE child_attempt_id = ?`, dfChildPost.AttemptID).Scan(&notifState); err != nil || notifState != "pending" {
		t.Fatalf("expected child_parent_notification to stay pending while bus disabled, got %q err=%v", notifState, err)
	}
	// Even after dfChildPost covered the gate, pre-arm dfChildPre STILL evaluates suppress=false!
	if _, sup, sErr := env.st.ShouldSuppressSingleReturnByWakeGate(ctx, childID, parentID, dfChildPre.AttemptID); sErr != nil || sup {
		t.Fatalf("expected pre-arm attempt to stay unsuppressed even after later attempt covered gate")
	}
	if _, sup, sErr := env.st.ShouldSuppressSingleReturnByWakeGate(ctx, postChildID, parentID, dfChildPost.AttemptID); sErr != nil || !sup {
		t.Fatalf("expected post-arm covered attempt to evaluate suppress=true, got sup=%v err=%v", sup, sErr)
	}

	// -------------------------------------------------------------------------
	// 2. Unsettled busd feedback peek reverse-correlation (#1 & #2), ordering (#3), and archive/delete cleanup (#6)
	// -------------------------------------------------------------------------
	code, raw = env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", map[string]any{
		"title":   "R2 Reactions Task",
		"goal":    "Test unsettled peek, ordering, and archive cleanup",
		"adapter": "agy",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create rx task = %d: %s", code, string(raw))
	}
	var rxTaskResp protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &rxTaskResp)
	rxTaskID := rxTaskResp.Task.TaskID
	dfRx := env.waitDispatchForTask(t, rxTaskID, 5*time.Second)

	now := time.Now().UnixMilli()
	rxProseID := "evt_r2_prose_" + dfRx.AttemptID
	sendRunnerJSON(t, ctx, env.runnerConn, protocol.AttemptOutboxBatchFrame{
		Type:       protocol.RunnerMsgOutboxBatch,
		AttemptID:  dfRx.AttemptID,
		LeaseToken: dfRx.LeaseToken,
		Items: []protocol.OutboxItem{
			{
				OutboxSeq: 1,
				EventID:   "evt_r2_run_" + dfRx.AttemptID,
				FrameType: protocol.OutboxFrameState,
				Payload:   map[string]any{"state": string(protocol.AttemptRunning), "providerSessionId": "prov_r2_rx"},
				TS:        now,
			},
			{
				OutboxSeq: 2,
				EventID:   "evt_r2_ev_" + dfRx.AttemptID,
				FrameType: protocol.OutboxFrameEvents,
				Payload: map[string]any{
					"events": []map[string]any{
						{
							"eventId":    rxProseID,
							"kind":       string(protocol.EventACPMessageBatch),
							"visibility": string(protocol.VisibilityTimeline),
							"actorKind":  string(protocol.ActorAgent),
							"actorId":    string(dfRx.Adapter),
							"payload":    map[string]any{"role": "assistant", "text": "Agent live prose awaiting reaction."},
							"createdAt":  now + 1,
						},
					},
				},
				TS: now + 1,
			},
		},
	})
	waitForCondition(t, 5*time.Second, "rx prose ingested", func() bool {
		matched, e := env.st.ValidateTaskReactionTarget(ctx, rxTaskID, rxProseID)
		return e == nil && matched
	})

	// Simulate Finding #1 + #2: Prepare journal row (msg_id='', event_id=''), deliver message to busd directly
	// (as if Hub connection dropped right after busd committed!), then Agent IMMEDIATELY replies with single emoji!
	_, _, _, err = env.st.PrepareHumanTaskReactionAction(ctx, rxTaskID, "owner", protocol.TaskReactionRequest{
		TargetID: rxProseID,
		Emoji:    protocol.ReactionThumbsUp,
		Active:   true,
		ActionID: "act_r2_unsettled_peek",
	})
	if err != nil {
		t.Fatalf("PrepareHumanTaskReactionAction: %v", err)
	}
	_ = env.st.MarkTaskReactionDeliveryAttempted(ctx, rxTaskID, "act_r2_unsettled_peek")
	busSock := filepath.Join(env.dataDir, "busd", "busd.sock")
	busHTTP := &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "unix", busSock)
			},
		},
	}
	upsertBody, _ := json.Marshal(map[string]any{
		"mailbox_id": "task:" + rxTaskID,
		"title":      "R2 Reactions Task",
		"host_kind":  "orbit",
		"host_id":    "orbit-hub",
	})
	if uResp, uErr := busHTTP.Post("http://busd/v1/mailboxes/upsert", "application/json", bytes.NewReader(upsertBody)); uErr != nil {
		t.Fatalf("busd upsert mailbox: %v", uErr)
	} else {
		_ = uResp.Body.Close()
	}
	sayReqBytes, _ := json.Marshal(map[string]any{
		"to_mailbox_id":   "task:" + rxTaskID,
		"from_mailbox_id": "human:owner",
		"priority":        "normal",
		"no_wake":         true,
		"body":            "👍 added (" + rxProseID + ")",
		"meta": map[string]any{
			"no_wake": true,
			"reaction": map[string]any{
				"targetId": rxProseID,
				"emoji":    "👍",
				"active":   true,
				"actionId": "act_r2_unsettled_peek",
			},
		},
		"idempotency_key": "reaction:" + rxTaskID + ":act_r2_unsettled_peek",
	})
	sResp, err := busHTTP.Post("http://busd/v1/messages/say", "application/json", bytes.NewReader(sayReqBytes))
	if err != nil {
		t.Fatalf("direct busd /v1/messages/say: %v", err)
	}
	var sayUnsettled struct {
		Message struct {
			MsgID string `json:"msg_id"`
		} `json:"message"`
	}
	_ = json.NewDecoder(sResp.Body).Decode(&sayUnsettled)
	_ = sResp.Body.Close()
	if sayUnsettled.Message.MsgID == "" {
		t.Fatalf("expected non-empty msg_id from direct busd say")
	}

	// Agent replies BEFORE recovery ran! Must correlate via read-only busd peek -> delivered="user_reaction"!
	cReply, rReply := env.doRunnerDelegate(t, "bus-say", map[string]any{
		"callerTaskId":    rxTaskID,
		"callerAttemptId": dfRx.AttemptID,
		"to":              "user",
		"body":            "👀",
		"reply_to":        sayUnsettled.Message.MsgID,
		"idempotency_key": "ag_r2_peek_reply_1",
	})
	if cReply != http.StatusOK {
		t.Fatalf("agent reply to unsettled reaction = %d: %s", cReply, string(rReply))
	}
	var replyDoc map[string]any
	_ = json.Unmarshal(rReply, &replyDoc)
	if replyDoc["delivered"] != "user_reaction" || replyDoc["target_id"] != rxProseID {
		t.Fatalf("expected agent reply to unsettled feedback to correlate via busd peek as user_reaction, got %+v", replyDoc)
	}

	// Simulate Finding #3: Seed an unsettled older add (act_r2_order_1: active=true) in journal, then user posts
	// a newer removal (act_r2_order_2: active=false) via HTTP -> older add MUST settle BEFORE newer removal!
	_, _, _, err = env.st.PrepareHumanTaskReactionAction(ctx, rxTaskID, "owner", protocol.TaskReactionRequest{
		TargetID: rxProseID,
		Emoji:    protocol.ReactionCross,
		Active:   true,
		ActionID: "act_r2_order_1",
	})
	if err != nil {
		t.Fatalf("PrepareHumanTaskReactionAction order_1: %v", err)
	}
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+rxTaskID+"/reactions", protocol.TaskReactionRequest{
		TargetID: rxProseID,
		Emoji:    protocol.ReactionCross,
		Active:   false,
		ActionID: "act_r2_order_2",
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("post newer removal reaction = %d: %s", code, string(raw))
	}
	// Run recovery afterwards: MUST NOT undo act_r2_order_2 (active=false)!
	env.srv.RecoverPendingWave2Work(ctx)
	tlRx, err := env.st.GetTaskTimeline(ctx, rxTaskID, 0, false)
	if err != nil {
		t.Fatalf("GetTaskTimeline rx: %v", err)
	}
	foundCross := false
	for _, ev := range tlRx.ReactionEvents {
		if ev.Payload["targetId"] == rxProseID && ev.Payload["emoji"] == "❌" && ev.Payload["sender"] == "human" {
			foundCross = true
			if active, _ := ev.Payload["active"].(bool); active {
				t.Fatalf("expected final ❌ state to remain active=false after reconciliation, got active=true (%+v)", ev.Payload)
			}
		}
	}
	if !foundCross {
		t.Fatalf("expected ❌ reaction state in ReactionEvents")
	}

	// Finish rxTask (OutboxSeq: 3 after OutboxSeq 1..2), seed unsettled journal row, archive rxTask, and verify journal row is purged (Finding #6)!
	sendRunnerJSON(t, ctx, env.runnerConn, protocol.AttemptOutboxBatchFrame{
		Type:       protocol.RunnerMsgOutboxBatch,
		AttemptID:  dfRx.AttemptID,
		LeaseToken: dfRx.LeaseToken,
		Items: []protocol.OutboxItem{{
			OutboxSeq: 3,
			EventID:   "evt_r2_done_" + dfRx.AttemptID,
			FrameType: protocol.OutboxFrameState,
			Payload:   map[string]any{"state": string(protocol.AttemptSucceeded), "stopReason": "end_turn", "completionSource": string(protocol.CompletionPromptEndTurn)},
			TS:        time.Now().UnixMilli(),
		}},
	})
	waitAttemptTerminalLocal(t, env.st, dfRx.AttemptID)
	_, _, _, _ = env.st.PrepareHumanTaskReactionAction(ctx, rxTaskID, "owner", protocol.TaskReactionRequest{
		TargetID: rxProseID,
		Emoji:    protocol.ReactionEyes,
		Active:   true,
		ActionID: "act_r2_archive_purge",
	})
	if _, _, err := env.st.ArchiveTask(ctx, rxTaskID, "owner"); err != nil {
		t.Fatalf("ArchiveTask: %v", err)
	}
	// Also verify RecordHumanTaskReaction on archived task returns ErrTaskArchived WITHOUT leaving unsettled rows!
	_, _ = env.st.WriteDB().ExecContext(ctx, `
		INSERT INTO task_reaction_actions (task_id, action_id, actor_id, target_id, emoji, active, msg_id, event_id, delivery_attempted, created_at, updated_at)
		VALUES (?, 'act_r2_archived_late', 'owner', ?, '👍', 1, 'msg_late', '', 1, 1000, 1000)
	`, rxTaskID, rxProseID)
	if _, _, rErr := env.st.RecordHumanTaskReaction(ctx, rxTaskID, "owner", protocol.TaskReactionRequest{
		TargetID: rxProseID,
		Emoji:    protocol.ReactionThumbsUp,
		Active:   true,
		ActionID: "act_r2_archived_late",
	}, "msg_late"); !errors.Is(rErr, store.ErrTaskArchived) {
		t.Fatalf("expected ErrTaskArchived, got %v", rErr)
	}
	var unsettledRemaining int
	_ = env.st.ReadDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM task_reaction_actions WHERE task_id = ? AND event_id = ''`, rxTaskID).Scan(&unsettledRemaining)
	if unsettledRemaining != 0 {
		t.Fatalf("expected 0 unsettled reaction journal rows after archive/ErrTaskArchived, got %d", unsettledRemaining)
	}
	if _, _, _, err := env.st.DeleteTask(ctx, rxTaskID, "owner"); err != nil {
		t.Fatalf("DeleteTask: %v", err)
	}
	var totalRemaining int
	_ = env.st.ReadDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM task_reaction_actions WHERE task_id = ?`, rxTaskID).Scan(&totalRemaining)
	if totalRemaining != 0 {
		t.Fatalf("expected 0 reaction journal rows after permanent DeleteTask, got %d", totalRemaining)
	}

	// -------------------------------------------------------------------------
	// 3. Rollover buffered-success-after-Stop (#4), held-followup usage clamping (#7), & post-reset covered range (#10)
	// -------------------------------------------------------------------------
	_, _ = env.doAPI(t, http.MethodPut, "/api/v1/settings/rollover", map[string]any{"enabled": false}, nil)
	code, raw = env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", map[string]any{
		"title":   "R2 Rollover Edge Cases",
		"goal":    "Buffered stop, followup usage clamping, and reset range",
		"adapter": "agy",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create r2 rollover task = %d: %s", code, string(raw))
	}
	var ro2Resp protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &ro2Resp)
	ro2ID := ro2Resp.Task.TaskID
	dfG1 := env.waitDispatchForTask(t, ro2ID, 5*time.Second)

	// Start pre-reset goal, finish initial attempt, then explicit session reset (fork_new_session)!
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+ro2ID+"/context/goals", protocol.UpdateTaskGoalRequest{
		Action: protocol.GoalActionStart,
		Title:  "重置前旧目标",
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("start pre-reset goal = %d", code)
	}
	env.finishAttempt(t, dfG1, protocol.AttemptSucceeded)
	waitAttemptTerminalLocal(t, env.st, dfG1.AttemptID)

	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+ro2ID+"/followup", map[string]any{
		"message": "执行显式会话重置",
		"mode":    "fork_new_session",
	}, nil)
	if code != http.StatusOK && code != http.StatusCreated && code != http.StatusAccepted {
		t.Fatalf("fork_new_session = %d: %s", code, string(raw))
	}
	dfPostReset := env.waitDispatchForTask(t, ro2ID, 5*time.Second)
	tsPR := time.Now().UnixMilli()
	sendRunnerJSON(t, ctx, env.runnerConn, protocol.AttemptOutboxBatchFrame{
		Type:       protocol.RunnerMsgOutboxBatch,
		AttemptID:  dfPostReset.AttemptID,
		LeaseToken: dfPostReset.LeaseToken,
		Items: []protocol.OutboxItem{
			{
				OutboxSeq: 1,
				EventID:   "evt_pr_run_" + dfPostReset.AttemptID,
				FrameType: protocol.OutboxFrameState,
				Payload:   map[string]any{"state": string(protocol.AttemptRunning), "providerSessionId": "prov_r2_postreset"},
				TS:        tsPR,
			},
			{
				OutboxSeq: 2,
				EventID:   "evt_pr_usage_" + dfPostReset.AttemptID,
				FrameType: protocol.OutboxFrameEvents,
				Payload: map[string]any{
					"events": []map[string]any{
						{
							"eventId":    "evt_pr_u_" + dfPostReset.AttemptID,
							"kind":       string(protocol.EventACPUsage),
							"visibility": string(protocol.VisibilityRawACP),
							"actorKind":  string(protocol.ActorAgent),
							"actorId":    string(dfPostReset.Adapter),
							"payload":    map[string]any{"used": 133000, "size": 200000},
							"createdAt":  tsPR + 1,
						},
					},
				},
				TS: tsPR + 1,
			},
			{
				OutboxSeq: 3,
				EventID:   "evt_pr_done_" + dfPostReset.AttemptID,
				FrameType: protocol.OutboxFrameState,
				Payload:   map[string]any{"state": string(protocol.AttemptSucceeded), "stopReason": "end_turn", "completionSource": string(protocol.CompletionPromptEndTurn)},
				TS:        tsPR + 2,
			},
		},
	})
	waitAttemptTerminalLocal(t, env.st, dfPostReset.AttemptID)

	code, _ = env.doAPI(t, http.MethodPost, "/api/tasks/"+ro2ID+"/context/goals", protocol.UpdateTaskGoalRequest{
		Action: protocol.GoalActionStart,
		Title:  "重置后活跃新目标",
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("start post-reset goal = %d", code)
	}

	// Seal #1 -> Start :renew -> Human Stop -> Runner sends BUFFERED AttemptSucceeded!
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+ro2ID+"/followup", map[string]any{"message": "/rollover"}, nil)
	if code != http.StatusOK {
		t.Fatalf("seal #1 = %d: %s", code, string(raw))
	}
	dfSeal1 := env.waitDispatchForTask(t, ro2ID, 5*time.Second)
	tsS1 := time.Now().UnixMilli()
	sendRunnerJSON(t, ctx, env.runnerConn, protocol.AttemptOutboxBatchFrame{
		Type:       protocol.RunnerMsgOutboxBatch,
		AttemptID:  dfSeal1.AttemptID,
		LeaseToken: dfSeal1.LeaseToken,
		Items: []protocol.OutboxItem{
			{
				OutboxSeq: 1,
				EventID:   "evt_s1_run_" + dfSeal1.AttemptID,
				FrameType: protocol.OutboxFrameState,
				Payload:   map[string]any{"state": string(protocol.AttemptRunning), "providerSessionId": "prov_r2_postreset"},
				TS:        tsS1,
			},
			{
				OutboxSeq: 2,
				EventID:   "evt_s1_msg_" + dfSeal1.AttemptID,
				FrameType: protocol.OutboxFrameEvents,
				Payload: map[string]any{
					"events": []map[string]any{
						{
							"eventId":    "evt_s1_txt_" + dfSeal1.AttemptID,
							"kind":       string(protocol.EventACPMessageBatch),
							"visibility": string(protocol.VisibilityRawACP),
							"actorKind":  string(protocol.ActorAgent),
							"actorId":    string(dfSeal1.Adapter),
							"payload":    map[string]any{"text": `{"title":"Seal 1","tags":["r2"],"summary":"Seal 1","goalAndPlan":"G","lockedInvariants":[],"decisionsAndDeadEnds":[],"workspaceFacts":"","openAndNext":""}`},
							"createdAt":  tsS1 + 1,
						},
					},
				},
				TS: tsS1 + 1,
			},
			{
				OutboxSeq: 3,
				EventID:   "evt_s1_done_" + dfSeal1.AttemptID,
				FrameType: protocol.OutboxFrameState,
				Payload:   map[string]any{"state": string(protocol.AttemptSucceeded), "stopReason": "end_turn", "completionSource": string(protocol.CompletionPromptEndTurn)},
				TS:        tsS1 + 2,
			},
		},
	})
	waitAttemptTerminalLocal(t, env.st, dfSeal1.AttemptID)
	waitForCondition(t, 5*time.Second, "seal #1 pendingSwitch", func() bool {
		tl, e := env.st.GetTaskTimeline(ctx, ro2ID, 0, false)
		return e == nil && tl.Rollover != nil && tl.Rollover.PendingSwitch
	})

	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+ro2ID+"/followup", map[string]any{
		"message": "触发切代后立刻点停止但收到缓冲成功帧",
		"mode":    "queue",
	}, nil)
	if code != http.StatusOK && code != http.StatusCreated && code != http.StatusAccepted {
		t.Fatalf("followup renew #1 = %d: %s", code, string(raw))
	}
	dfRenew1 := env.waitDispatchForTask(t, ro2ID, 5*time.Second)

	// Transition dfRenew1 to running first, then Human Stop, then buffered Runner AttemptSucceeded arrives!
	sendRunnerJSON(t, ctx, env.runnerConn, protocol.AttemptOutboxBatchFrame{
		Type:       protocol.RunnerMsgOutboxBatch,
		AttemptID:  dfRenew1.AttemptID,
		LeaseToken: dfRenew1.LeaseToken,
		Items: []protocol.OutboxItem{{
			OutboxSeq: 1,
			EventID:   "evt_rn1_run_" + dfRenew1.AttemptID,
			FrameType: protocol.OutboxFrameState,
			Payload:   map[string]any{"state": string(protocol.AttemptRunning), "providerSessionId": "prov_r2_renew1"},
			TS:        time.Now().UnixMilli(),
		}},
	})
	waitForCondition(t, 5*time.Second, "dfRenew1 running", func() bool {
		var st string
		e := env.st.ReadDB().QueryRowContext(ctx, `SELECT state FROM attempts WHERE attempt_id = ?`, dfRenew1.AttemptID).Scan(&st)
		return e == nil && st == string(protocol.AttemptRunning)
	})
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+ro2ID+"/cancel", map[string]any{}, nil)
	if code != http.StatusOK {
		t.Fatalf("stop renew #1 = %d: %s", code, string(raw))
	}
	sendRunnerJSON(t, ctx, env.runnerConn, protocol.AttemptOutboxBatchFrame{
		Type:       protocol.RunnerMsgOutboxBatch,
		AttemptID:  dfRenew1.AttemptID,
		LeaseToken: dfRenew1.LeaseToken,
		Items: []protocol.OutboxItem{{
			OutboxSeq: 2,
			EventID:   "evt_rn1_bufsucc_" + dfRenew1.AttemptID,
			FrameType: protocol.OutboxFrameState,
			Payload:   map[string]any{"state": string(protocol.AttemptSucceeded), "stopReason": "end_turn", "completionSource": string(protocol.CompletionPromptEndTurn)},
			TS:        time.Now().UnixMilli() + 1,
		}},
	})
	waitAttemptTerminalLocal(t, env.st, dfRenew1.AttemptID)
	waitForCondition(t, 5*time.Second, "buffered success after stop settled as interrupted", func() bool {
		tl, e := env.st.GetTaskTimeline(ctx, ro2ID, 0, false)
		return e == nil && len(tl.RolloverRuns) > 0 && tl.RolloverRuns[len(tl.RolloverRuns)-1].Status == protocol.RolloverStatusInterrupted
	})

	// Finding #4: Even though dfRenew1 has state='succeeded' in attempts, rollover status='interrupted'
	// MUST preserve post-reset Gen 1's ContextUsage (133000)!
	tlAfterBufStop, err := env.st.GetTaskTimeline(ctx, ro2ID, 0, false)
	if err != nil || tlAfterBufStop.ContextUsage == nil || tlAfterBufStop.ContextUsage.Used != 133000 {
		t.Fatalf("expected ContextUsage=133000 preserved after Stop + buffered AttemptSucceeded on :renew, got %+v err=%v", tlAfterBufStop.ContextUsage, err)
	}

	// Clear queued input left by human Stop, run a full committed rollover (:seal + :renew done) where :renew emits
	// acp.usage=24000, and let the held followup immediately start on the same session WITHOUT emitting acp.usage yet (#7)!
	for _, pi := range tlAfterBufStop.PendingInputs {
		if dCode, dRaw := env.doAPI(t, http.MethodDelete, "/api/tasks/"+ro2ID+"/queue/"+pi.InputID, nil, nil); dCode != http.StatusOK && dCode != http.StatusNoContent { t.Fatalf("delete queue input %s = %d: %s", pi.InputID, dCode, string(dRaw)) }
	}
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+ro2ID+"/followup", map[string]any{"message": "/rollover"}, nil)
	if code != http.StatusOK {
		t.Fatalf("seal #2 = %d: %s", code, string(raw))
	}
	// Cold seal commits immediately because prior sessions were locked during interrupted :renew!
	waitForCondition(t, 5*time.Second, "seal #2 pendingSwitch", func() bool {
		tl, e := env.st.GetTaskTimeline(ctx, ro2ID, 0, false)
		return e == nil && tl.Rollover != nil && tl.Rollover.PendingSwitch
	})

	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+ro2ID+"/followup", map[string]any{
		"message": "新代首个正式追问（尚未上报新 usage）",
		"mode":    "queue",
	}, nil)
	if code != http.StatusOK && code != http.StatusCreated && code != http.StatusAccepted {
		t.Fatalf("followup renew #2 = %d: %s", code, string(raw))
	}
	dfRenew2 := env.waitDispatchForTask(t, ro2ID, 5*time.Second)

	// While dfRenew2 is switching, previous committed generation lookup MUST skip dfRenew1 (succeeded-but-interrupted) and still return 133000!
	tlSwitching2, err := env.st.GetTaskTimeline(ctx, ro2ID, 0, false)
	if err != nil || tlSwitching2.ContextUsage == nil || tlSwitching2.ContextUsage.Used != 133000 {
		t.Fatalf("expected second switching :renew to skip uncommitted succeeded dfRenew1 and preserve 133000, got %+v err=%v", tlSwitching2.ContextUsage, err)
	}

	tsR2 := time.Now().UnixMilli() - 50
	sendRunnerJSON(t, ctx, env.runnerConn, protocol.AttemptOutboxBatchFrame{
		Type:       protocol.RunnerMsgOutboxBatch,
		AttemptID:  dfRenew2.AttemptID,
		LeaseToken: dfRenew2.LeaseToken,
		Items: []protocol.OutboxItem{
			{
				OutboxSeq: 1,
				EventID:   "evt_rn2_run_" + dfRenew2.AttemptID,
				FrameType: protocol.OutboxFrameState,
				Payload:   map[string]any{"state": string(protocol.AttemptRunning), "providerSessionId": "prov_r2_gen2"},
				TS:        tsR2,
			},
			{
				OutboxSeq: 2,
				EventID:   "evt_rn2_usage_" + dfRenew2.AttemptID,
				FrameType: protocol.OutboxFrameEvents,
				Payload: map[string]any{
					"events": []map[string]any{
						{
							"eventId":    "evt_rn2_u_" + dfRenew2.AttemptID,
							"kind":       string(protocol.EventACPUsage),
							"visibility": string(protocol.VisibilityRawACP),
							"actorKind":  string(protocol.ActorAgent),
							"actorId":    string(dfRenew2.Adapter),
							"payload":    map[string]any{"used": 24000, "size": 200000},
							"createdAt":  tsR2 + 1,
						},
					},
				},
				TS: tsR2 + 1,
			},
			{
				OutboxSeq: 3,
				EventID:   "evt_rn2_done_" + dfRenew2.AttemptID,
				FrameType: protocol.OutboxFrameState,
				Payload:   map[string]any{"state": string(protocol.AttemptSucceeded), "stopReason": "end_turn", "completionSource": string(protocol.CompletionPromptEndTurn)},
				TS:        tsR2 + 2,
			},
		},
	})

	// Held followup drains onto the SAME Gen 2 ACP session right after :renew commits!
	dfHeldFollowup := env.waitDispatchForTask(t, ro2ID, 5*time.Second)

	// Finding #7: While dfHeldFollowup is now the latest attempt (before emitting its own acp.usage),
	// dfRenew2's 24000 usage sample MUST remain visible with UpdatedAt clamped >= doneRun.UpdatedAt!
	tlDuringHeld, err := env.st.GetTaskTimeline(ctx, ro2ID, 0, false)
	if err != nil || tlDuringHeld.ContextUsage == nil || tlDuringHeld.ContextUsage.Used != 24000 {
		t.Fatalf("expected Gen 2 renewal ContextUsage=24000 while held followup runs, got %+v err=%v", tlDuringHeld.ContextUsage, err)
	}
	var doneRun protocol.SessionRolloverRunView
	for _, r := range tlDuringHeld.RolloverRuns {
		if r.Status == protocol.RolloverStatusDone {
			doneRun = r
		}
	}
	if doneRun.RunID == "" || tlDuringHeld.ContextUsage.UpdatedAt < doneRun.UpdatedAt {
		t.Fatalf("expected renewal ContextUsage.UpdatedAt (%d) >= doneRun.UpdatedAt (%d)", tlDuringHeld.ContextUsage.UpdatedAt, doneRun.UpdatedAt)
	}

	// Finding #10: Verify pre-reset goal interval closed before reset AND doneRun.CoveredFromSeq starts strictly after pre-reset goal!
	goalsView, err := env.st.GetTaskGoalTrail(ctx, ro2ID)
	if err != nil {
		t.Fatalf("GetTaskGoalTrail: %v", err)
	}
	var preResetEntry *protocol.GoalEntry
	for i := range goalsView.GoalTrail {
		if goalsView.GoalTrail[i].Title == "重置前旧目标" {
			preResetEntry = &goalsView.GoalTrail[i]
		}
	}
	if preResetEntry == nil || preResetEntry.EndSeq <= 0 || doneRun.CoveredFromSeq <= preResetEntry.EndSeq {
		t.Fatalf("expected doneRun.CoveredFromSeq (%d) > preResetEntry.EndSeq (%d), goal=%+v run=%+v", doneRun.CoveredFromSeq, preResetEntry.EndSeq, preResetEntry, doneRun)
	}

	env.finishAttempt(t, dfHeldFollowup, protocol.AttemptSucceeded)
}

func TestWave3B_Round3ReviewRegressions(t *testing.T) {
	env := setupWave1Env(t)
	ctx := context.Background()

	// 1. Top-level delegation returns honor armed milestone WakeGates (no premature wakeup before gate triggers).
	code, raw := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title:   "R3 Delegator Root",
		Goal:    "Coordinate delegated milestone",
		Adapter: protocol.AdapterAgy,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create delegator = %d: %s", code, string(raw))
	}
	var rootResp protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &rootResp)
	rootID := rootResp.Task.TaskID
	dfRoot := env.waitDispatchForTask(t, rootID, 5*time.Second)
	env.finishAttempt(t, dfRoot, protocol.AttemptSucceeded)
	waitAttemptTerminalLocal(t, env.st, dfRoot.AttemptID)

	code, raw = env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title:             "R3 Delegated Worker A",
		Goal:              "Delegated part A",
		Adapter:           protocol.AdapterAgy,
		DelegatedByTaskID: rootID,
		NotifyUpstream:    true,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create delegated A = %d: %s", code, string(raw))
	}
	var delegAResp protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &delegAResp)
	delegAID := delegAResp.Task.TaskID
	dfDelegA := env.waitDispatchForTask(t, delegAID, 5*time.Second)

	// Arm a combined milestone gate requiring delegA + a pending second fact so the gate stays armed when delegA finishes.
	wgDeleg, err := env.st.CreateWakeGate(ctx, store.CreateWakeGateParams{
		TargetMailbox: "task:" + rootID,
		Title:         "R3 Delegation Milestone Gate",
		RequiredFacts: []string{"task:" + delegAID + "=succeeded", "manual:batch_ready=ok"},
		WakePrompt:    "Delegated milestone ready",
		Meta:          json.RawMessage(`{"milestone_preset":true,"suppress_single_return":true}`),
	})
	if err != nil {
		t.Fatalf("CreateWakeGate wgDeleg: %v", err)
	}

	// Finish delegA: delegation edge MUST deliver quietly (no_wake=true) without spawning Attempt #2 on root!
	env.finishAttempt(t, dfDelegA, protocol.AttemptSucceeded)
	waitAttemptTerminalLocal(t, env.st, dfDelegA.AttemptID)
	waitForCondition(t, 5*time.Second, "delegation edge bus_delivered=1", func() bool {
		var deliv int
		e := env.st.ReadDB().QueryRowContext(ctx, `SELECT bus_delivered FROM wakeup_edges WHERE from_task_id = ? AND kind = 'delegation'`, delegAID).Scan(&deliv)
		return e == nil && deliv == 1
	})
	tlRootBeforeGate, err := env.st.GetTaskTimeline(ctx, rootID, 0, false)
	if err != nil {
		t.Fatalf("GetTaskTimeline root before gate: %v", err)
	}
	if len(tlRootBeforeGate.Attempts) != 1 || tlRootBeforeGate.Task.ActiveAttemptID != "" {
		t.Fatalf("expected delegated single return to be suppressed while milestone gate armed (attempts=1), got attempts=%d active=%q", len(tlRootBeforeGate.Attempts), tlRootBeforeGate.Task.ActiveAttemptID)
	}
	if gid, sup, sErr := env.st.ShouldSuppressSingleReturnByWakeGate(ctx, delegAID, rootID, dfDelegA.AttemptID); sErr != nil || !sup || gid != wgDeleg.GateID {
		t.Fatalf("expected dfDelegA covered by %s, got gid=%q sup=%v err=%v", wgDeleg.GateID, gid, sup, sErr)
	}

	// Now signal the second fact -> milestone gate triggers and wakes root (Attempt #2)!
	code, raw = env.doAPI(t, http.MethodPost, "/api/v1/bus/gates/signal", map[string]any{
		"fact":     "manual:batch_ready=ok",
		"evidence": "second fact ready",
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("signal manual fact = %d: %s", code, string(raw))
	}
	dfRootWake := env.waitDispatchForTask(t, rootID, 5*time.Second)
	env.finishAttempt(t, dfRootWake, protocol.AttemptSucceeded)
	waitAttemptTerminalLocal(t, env.st, dfRootWake.AttemptID)

	// 2. Mid-review arming of a combined milestone gate MUST NOT cover or suppress a pre-arm worker attempt
	// whose task:<worker>=succeeded fact already settled before the gate existed!
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+rootID+"/children", map[string]any{
		"title":        "R3 Reviewed Child",
		"goal":         "Finish pre-arm then get reviewed",
		"adapter":      "agy",
		"settlePolicy": "immediate",
		"notifyParent": true,
		"reviewGate": map[string]any{
			"adapter":   "agy",
			"maxRounds": 2,
		},
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("spawn reviewed child = %d: %s", code, string(raw))
	}
	var revChildResp protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &revChildResp)
	revChildID := revChildResp.Task.TaskID
	dfRevChild := env.waitDispatchForTask(t, revChildID, 5*time.Second)

	// Finish worker attempt #1 BEFORE the combined milestone gate is armed, and wait until wave2_settled=1 + reviewer spawned.
	tsW := time.Now().UnixMilli()
	sendRunnerJSON(t, ctx, env.runnerConn, protocol.AttemptOutboxBatchFrame{
		Type:       protocol.RunnerMsgOutboxBatch,
		AttemptID:  dfRevChild.AttemptID,
		LeaseToken: dfRevChild.LeaseToken,
		Items: []protocol.OutboxItem{
			{
				OutboxSeq: 1,
				EventID:   "evt_r3_w_run_" + dfRevChild.AttemptID,
				FrameType: protocol.OutboxFrameState,
				Payload:   map[string]any{"state": string(protocol.AttemptRunning), "providerSessionId": "prov_r3_w"},
				TS:        tsW,
			},
			{
				OutboxSeq: 2,
				EventID:   "evt_r3_w_msg_" + dfRevChild.AttemptID,
				FrameType: protocol.OutboxFrameEvents,
				Payload: map[string]any{
					"events": []map[string]any{{
						"eventId":    "evt_r3_w_p_" + dfRevChild.AttemptID,
						"kind":       string(protocol.EventACPMessageBatch),
						"visibility": string(protocol.VisibilityTimeline),
						"actorKind":  string(protocol.ActorAgent),
						"actorId":    "agy",
						"payload":    map[string]any{"role": "assistant", "text": "Pre-arm worker output"},
						"createdAt":  tsW + 1,
					}},
				},
				TS: tsW + 1,
			},
			{
				OutboxSeq: 3,
				EventID:   "evt_r3_w_done_" + dfRevChild.AttemptID,
				FrameType: protocol.OutboxFrameState,
				Payload:   map[string]any{"state": string(protocol.AttemptSucceeded), "stopReason": "end_turn", "completionSource": string(protocol.CompletionPromptEndTurn)},
				TS:        tsW + 2,
			},
		},
	})
	var reviewerTaskID string
	waitForCondition(t, 5*time.Second, "worker wave2 settled and reviewer spawned", func() bool {
		var settled int
		_ = env.st.ReadDB().QueryRowContext(ctx, `SELECT wave2_settled FROM attempts WHERE attempt_id = ?`, dfRevChild.AttemptID).Scan(&settled)
		g, ok, _ := env.st.GetReviewGateByWorker(ctx, revChildID)
		if settled == 1 && ok && g.State == "in_review" && g.ReviewerTaskID != "" {
			reviewerTaskID = g.ReviewerTaskID
			return true
		}
		return false
	})
	dfReviewer := env.waitDispatchForTask(t, reviewerTaskID, 5*time.Second)

	// Sleep 5ms so gate.created_at is strictly after dfRevChild.finished_at, then arm combined milestone gate MID-REVIEW!
	time.Sleep(5 * time.Millisecond)
	wgMidReview, err := env.st.CreateWakeGate(ctx, store.CreateWakeGateParams{
		TargetMailbox: "task:" + rootID,
		Title:         "R3 Mid-Review Combined Gate",
		RequiredFacts: []string{"task:" + revChildID + "=succeeded", "review:" + revChildID + "=approved"},
		WakePrompt:    "Future post-arm round approved",
		Meta:          json.RawMessage(`{"milestone_preset":true,"suppress_single_return":true}`),
	})
	if err != nil {
		t.Fatalf("CreateWakeGate wgMidReview: %v", err)
	}

	// Reviewer approves the pre-arm worker attempt!
	tsRev := time.Now().UnixMilli()
	sendRunnerJSON(t, ctx, env.runnerConn, protocol.AttemptOutboxBatchFrame{
		Type:       protocol.RunnerMsgOutboxBatch,
		AttemptID:  dfReviewer.AttemptID,
		LeaseToken: dfReviewer.LeaseToken,
		Items: []protocol.OutboxItem{
			{
				OutboxSeq: 1,
				EventID:   "evt_r3_rev_run_" + dfReviewer.AttemptID,
				FrameType: protocol.OutboxFrameState,
				Payload:   map[string]any{"state": string(protocol.AttemptRunning), "providerSessionId": "prov_r3_rev"},
				TS:        tsRev,
			},
			{
				OutboxSeq: 2,
				EventID:   "evt_r3_rev_msg_" + dfReviewer.AttemptID,
				FrameType: protocol.OutboxFrameEvents,
				Payload: map[string]any{
					"events": []map[string]any{{
						"eventId":    "evt_r3_rev_p_" + dfReviewer.AttemptID,
						"kind":       string(protocol.EventACPMessageBatch),
						"visibility": string(protocol.VisibilityTimeline),
						"actorKind":  string(protocol.ActorAgent),
						"actorId":    "agy",
						"payload":    map[string]any{"role": "assistant", "text": "<review_verdict status=\"approved\">LGTM</review_verdict>"},
						"createdAt":  tsRev + 1,
					}},
				},
				TS: tsRev + 1,
			},
			{
				OutboxSeq: 3,
				EventID:   "evt_r3_rev_done_" + dfReviewer.AttemptID,
				FrameType: protocol.OutboxFrameState,
				Payload:   map[string]any{"state": string(protocol.AttemptSucceeded), "stopReason": "end_turn", "completionSource": string(protocol.CompletionPromptEndTurn)},
				TS:        tsRev + 2,
			},
		},
	})

	// Pre-arm worker return MUST NOT be suppressed — root MUST be woken with Attempt #3 while wgMidReview stays armed!
	dfRootPreArmReturn := env.waitDispatchForTask(t, rootID, 5*time.Second)
	if _, sup, sErr := env.st.ShouldSuppressSingleReturnByWakeGate(ctx, revChildID, rootID, dfRevChild.AttemptID); sErr != nil || sup {
		t.Fatalf("expected pre-arm worker attempt NOT to be suppressed by mid-review combined gate %s, got sup=%v err=%v", wgMidReview.GateID, sup, sErr)
	}
	env.finishAttempt(t, dfRootPreArmReturn, protocol.AttemptSucceeded)
}
