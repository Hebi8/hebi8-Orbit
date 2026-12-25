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

func TestMidTurnBusSayReplyToAndBidirectionalReactions(t *testing.T) {
	t.Parallel()
	env := setupBusHubEnv(t)
	ctx := context.Background()

	// Create top-level task & dispatch attempt #1.
	code, raw := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", map[string]any{
		"title":   "Bus replies and reactions",
		"goal":    "验证回合中途 bus_say replyTo 与双向轻量表态",
		"adapter": "agy",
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

	// Emit the formal post-Say Response and finish attempt #1 so task sits idle — subsequent reaction MUST NOT wake the task or enqueue followups.
	finalResponseID := "evt_prose_final_" + df1.AttemptID
	sendRunnerJSON(t, ctx, env.runnerConn, protocol.AttemptOutboxBatchFrame{
		Type:       protocol.RunnerMsgOutboxBatch,
		AttemptID:  df1.AttemptID,
		LeaseToken: df1.LeaseToken,
		Items: []protocol.OutboxItem{
			{
				OutboxSeq: 3,
				EventID:   "evt_batch_final_" + df1.AttemptID,
				FrameType: protocol.OutboxFrameEvents,
				Payload: map[string]any{
					"events": []map[string]any{
						{
							"eventId":    finalResponseID,
							"kind":       string(protocol.EventACPMessageBatch),
							"visibility": string(protocol.VisibilityRawACP),
							"actorKind":  string(protocol.ActorAgent),
							"actorId":    string(df1.Adapter),
							"payload": map[string]any{
								"text": "第一阶段检查已完成，结果如下。",
							},
							"createdAt": now + 8,
						},
					},
				},
				TS: now + 8,
			},
			{
				OutboxSeq: 4,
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

	// Pre-Say progress prose was folded out of the answer, so reactions target the formal post-Say Response.
	code, _ = env.doAPI(t, http.MethodPost, "/api/tasks/"+taskID+"/reactions", protocol.TaskReactionRequest{
		TargetID: proseEventID,
		Emoji:    protocol.ReactionThumbsUp,
		Active:   true,
		ActionID: "act-pre-say-progress",
	}, nil)
	if code != http.StatusBadRequest {
		t.Fatalf("expected 400 rejecting reaction on pre-Say progress prose, got %d", code)
	}

	// 2. Human posts 👍 reaction on finalResponseID -> no_wake:true into busd, bus.reaction persisted, zero wakeups.
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+taskID+"/reactions", protocol.TaskReactionRequest{
		TargetID: finalResponseID,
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
		TargetID: finalResponseID,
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
		TargetID: finalResponseID,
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
		"targetId": finalResponseID,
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
	if !strings.Contains(string(raw), `"noWake":true`) || !strings.Contains(string(raw), `"state":"unread"`) || !strings.Contains(string(raw), finalResponseID) {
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

	// Reverse single-emoji reply correlates back to finalResponseID as sender="agent" bus.reaction!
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
	if agReactResp["delivered"] != "user_reaction" || agReactResp["target_id"] != finalResponseID {
		t.Fatalf("expected user_reaction correlated to %s, got %+v", finalResponseID, agReactResp)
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
		TargetID: finalResponseID,
		Emoji:    protocol.ReactionThumbsUp,
		Active:   false,
		ActionID: "act-thumb-undo",
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("human undo reaction = %d: %s", code, string(raw))
	}

	env.finishAttempt(t, df2, protocol.AttemptSucceeded)
}

func TestReactionRecoverySurvivesTimelinePagination(t *testing.T) {
	t.Parallel()
	env := setupBusHubEnv(t)
	ctx := context.Background()
	code, raw := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", map[string]any{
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

	finishChildWithSummary(t, env, dfRo1, "Message to react to", protocol.AttemptSucceeded)
	proseTargetID := "evt_raw_" + dfRo1.AttemptID
	// Persist a pre-delivery pending reaction action and verify RecoverPendingOrchestration reconciles it!
	_, _, err := env.st.BeginHumanTaskReactionAction(ctx, roTaskID, "owner", protocol.TaskReactionRequest{
		TargetID: proseTargetID,
		Emoji:    protocol.ReactionThumbsUp,
		Active:   true,
		ActionID: "act_crash_recover_1",
	})
	if err != nil {
		t.Fatalf("BeginHumanTaskReactionAction: %v", err)
	}
	env.srv.RecoverPendingOrchestration(ctx)
	recoveredEv, err := env.st.FindHumanTaskReactionEventByAction(ctx, roTaskID, "act_crash_recover_1")
	if err != nil || recoveredEv == nil {
		t.Fatalf("expected RecoverPendingOrchestration to reconcile pending reaction action, got ev=%+v err=%v", recoveredEv, err)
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

func TestReactionOrderingAndRecoveryAcrossArchive(t *testing.T) {
	t.Parallel()
	env := setupBusHubEnv(t)
	ctx := context.Background()
	code, raw := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", map[string]any{
		"title":   "Reaction ordering",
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
	_, _, _, err := env.st.PrepareHumanTaskReactionAction(ctx, rxTaskID, "owner", protocol.TaskReactionRequest{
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
		"title":      "Reaction ordering",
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
	env.srv.RecoverPendingOrchestration(ctx)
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
}
