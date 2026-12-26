package hub_test

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

func startRolloverRenew(t *testing.T) (*busHubTestEnv, protocol.AttemptDispatchFrame) {
	t.Helper()
	env := setupLightHubEnv(t)
	ctx := context.Background()
	_, _ = env.doAPI(t, http.MethodPut, "/api/v1/settings/rollover", map[string]any{"enabled": false}, nil)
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
							"payload":    map[string]any{"text": `{"title":"Gen 1 Sealed","tags":["orbit","context"],"summary":"Sealed gen 1","goalAndPlan":"Keep ring","lockedInvariants":[],"decisionsAndDeadEnds":[],"workspaceFacts":"","openAndNext":""}`},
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
		"message": "触发惰性切代",
		"mode":    "queue",
	}, nil)
	if code != http.StatusOK && code != http.StatusCreated && code != http.StatusAccepted {
		t.Fatalf("followup starting :renew = %d: %s", code, string(raw))
	}
	dfRenew := env.waitDispatchForTask(t, roTaskID, 5*time.Second)
	if dfRenew.TriggerKind != protocol.TriggerRolloverRenew {
		t.Fatalf("expected TriggerRolloverRenew, got %s", dfRenew.TriggerKind)
	}

	return env, dfRenew
}

func TestRolloverRenewWithoutContextUsageLeavesUsedAfterEmpty(t *testing.T) {
	t.Parallel()
	env, renew := startRolloverRenew(t)
	ctx := t.Context()
	sendRunnerJSON(t, ctx, env.runnerConn, protocol.AttemptOutboxBatchFrame{
		Type: protocol.RunnerMsgOutboxBatch, AttemptID: renew.AttemptID, LeaseToken: renew.LeaseToken,
		Items: []protocol.OutboxItem{
			{OutboxSeq: 1, EventID: renew.AttemptID + ":run", FrameType: protocol.OutboxFrameState,
				Payload: map[string]any{"state": protocol.AttemptRunning, "providerSessionId": "prov_ro_gen2"}},
			{OutboxSeq: 2, EventID: renew.AttemptID + ":done", FrameType: protocol.OutboxFrameState,
				Payload: map[string]any{"state": protocol.AttemptSucceeded, "stopReason": "end_turn",
					"completionSource": protocol.CompletionPromptEndTurn, "tokenUsage": protocol.TokenUsage{Input: 180_000}}},
		},
	})
	// The held followup dispatches only after the new generation commits.
	env.waitDispatchForTask(t, renew.TaskID, 5*time.Second)
	att, err := env.st.GetAttemptRecord(ctx, renew.AttemptID)
	if err != nil || att.TokenUsage == nil || att.TokenUsage.Input != 180_000 {
		t.Fatalf("renew billing usage = %+v, err=%v", att.TokenUsage, err)
	}
	tl, err := env.st.GetTaskTimeline(ctx, renew.TaskID, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(tl.RolloverRuns) != 1 || tl.RolloverRuns[0].Status != protocol.RolloverStatusDone || tl.RolloverRuns[0].UsedAfter != nil || tl.ContextUsage != nil {
		t.Fatalf("expected committed renew with an unsampled window, runs=%+v usage=%+v", tl.RolloverRuns, tl.ContextUsage)
	}
}

func TestInterruptedRenewPreservesGenerationUsage(t *testing.T) {
	t.Parallel()
	env, dfRenew := startRolloverRenew(t)
	ctx := t.Context()
	roTaskID := dfRenew.TaskID
	// While :renew is switching, ContextUsage MUST still report Gen 1's 145000!
	tlSwitching, err := env.st.GetTaskTimeline(ctx, roTaskID, 0, false)
	if err != nil || tlSwitching.ContextUsage == nil || tlSwitching.ContextUsage.Used != 145000 {
		t.Fatalf("expected ContextUsage=145000 preserved during :renew switching, got %+v err=%v", tlSwitching.ContextUsage, err)
	}

	// Cancel/interrupt :renew via POST /api/tasks/{id}/cancel -> ContextUsage MUST still stay 145000!
	code, raw := env.doAPI(t, http.MethodPost, "/api/tasks/"+roTaskID+"/cancel", map[string]any{}, nil)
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
}

func TestBufferedRenewAfterStopPreservesUsageAndResetBoundary(t *testing.T) {
	t.Parallel()
	env := setupLightHubEnv(t)
	ctx := context.Background()
	_, _ = env.doAPI(t, http.MethodPut, "/api/v1/settings/rollover", map[string]any{"enabled": false}, nil)
	code, raw := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", map[string]any{
		"title":   "Rollover after stop",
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
	// Force a gap in this task's sequence before reset.
	if _, err := env.st.CreateTask(ctx, store.CreateTaskParams{
		ProjectID: "demo-app", MachineID: "hub-node", Title: "Other task", Goal: "Independent work",
	}); err != nil {
		t.Fatal(err)
	}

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
		if dCode, dRaw := env.doAPI(t, http.MethodDelete, "/api/tasks/"+ro2ID+"/queue/"+pi.InputID, nil, nil); dCode != http.StatusOK && dCode != http.StatusNoContent {
			t.Fatalf("delete queue input %s = %d: %s", pi.InputID, dCode, string(dRaw))
		}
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

	// While dfHeldFollowup is now the latest attempt (before emitting its own acp.usage),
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

	// Verify pre-reset goal interval closed before reset AND doneRun.CoveredFromSeq starts strictly after pre-reset goal!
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
