package hub_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/hub"
	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

func TestGoalTrailLifecycleWorkingViewAndFoldIsolation(t *testing.T) {
	t.Parallel()
	env := setupLightHubEnv(t)
	ctx := context.Background()

	// Create top-level task & child task.
	code, raw := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", map[string]any{
		"title":   "GoalTrail Host",
		"goal":    "初始任务目标：梳理上下文目标链架构\n附注说明",
		"adapter": "agy",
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

	code, _ = env.doAPI(t, http.MethodGet, "/api/tasks/"+childResp.Task.TaskID+"/context/goals", nil, nil)
	if code != http.StatusBadRequest {
		t.Fatalf("expected 400 on child task GoalTrail GET, got %d", code)
	}

	// Child tasks remain strictly forbidden (403) for both direct HTTP and Runner delegate mutations.
	code, _ = env.doAPI(t, http.MethodPost, "/api/tasks/"+childResp.Task.TaskID+"/context/goals", protocol.UpdateTaskGoalRequest{
		Action: protocol.GoalActionStart,
		Title:  "Child goal forbidden",
	}, nil)
	if code != http.StatusForbidden {
		t.Fatalf("expected 403 on child task GoalTrail POST, got %d", code)
	}
	code, _ = env.doRunnerDelegate(t, "context-goal", map[string]any{
		"taskId":    childResp.Task.TaskID,
		"attemptId": dfChild.AttemptID,
		"goal": protocol.UpdateTaskGoalRequest{
			Action: protocol.GoalActionStart,
			Title:  "Child delegate goal forbidden",
		},
	})
	if code != http.StatusForbidden {
		t.Fatalf("expected 403 on child task /delegate/context-goal, got %d", code)
	}

	// Direct HTTP agent boundary: missing X-Orbit-Attempt-Id or cross-task/child X-Orbit-Attempt-Id
	// MUST return 403; only the target top-level task's own active attemptId is authorized.
	code, _ = env.doAPI(t, http.MethodPost, "/api/tasks/"+taskID+"/context/goals", protocol.UpdateTaskGoalRequest{
		Action: protocol.GoalActionStart,
		Title:  "Missing attempt header forbidden",
	}, map[string]string{"X-Orbit-Actor-Kind": "agent"})
	if code != http.StatusForbidden {
		t.Fatalf("expected 403 on direct HTTP agent goal update without X-Orbit-Attempt-Id, got %d", code)
	}
	code, _ = env.doAPI(t, http.MethodPost, "/api/tasks/"+taskID+"/context/goals", protocol.UpdateTaskGoalRequest{
		Action: protocol.GoalActionStart,
		Title:  "Child mutating parent via direct HTTP forbidden",
	}, map[string]string{
		"X-Orbit-Actor-Kind": "agent",
		"X-Orbit-Attempt-Id": dfChild.AttemptID,
	})
	if code != http.StatusForbidden {
		t.Fatalf("expected 403 when child attemptId targets parent task via direct HTTP, got %d", code)
	}
	env.finishAttempt(t, dfChild, protocol.AttemptSucceeded)

	// Top-level agent's own active attemptId is authorized on direct HTTP (propose & dismiss).
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+taskID+"/context/goals", protocol.UpdateTaskGoalRequest{
		Action:  protocol.GoalActionStart,
		Title:   "验证顶层直连鉴权通过",
		Propose: true,
	}, map[string]string{
		"X-Orbit-Actor-Kind": "agent",
		"X-Orbit-Attempt-Id": df.AttemptID,
	})
	if code != http.StatusOK {
		t.Fatalf("expected 200 when top-level active attemptId targets own task via direct HTTP, got %d: %s", code, string(raw))
	}
	code, _ = env.doAPI(t, http.MethodPost, "/api/tasks/"+taskID+"/context/goals", protocol.UpdateTaskGoalRequest{
		Action: protocol.GoalActionDismissProposal,
	}, map[string]string{
		"X-Orbit-Actor-Kind": "agent",
		"X-Orbit-Attempt-Id": df.AttemptID,
	})
	if code != http.StatusOK {
		t.Fatalf("expected 200 dismissing own proposal via direct HTTP, got %d", code)
	}

	// Top-level SystemPromptAppend includes GoalTrail CLI guidance; delegated child omits it.
	if !strings.Contains(df.SystemPromptAppend, "h8o context goal") || !strings.Contains(df.SystemPromptAppend, "--propose") {
		t.Fatalf("expected top-level SystemPromptAppend to carry h8o context goal --propose guidance:\n%s", df.SystemPromptAppend)
	}
	if strings.Contains(dfChild.SystemPromptAppend, "h8o context goal") || strings.Contains(df.SystemPromptAppend, "h8o context decide") {
		t.Fatalf("child prompt leaked goal guidance or top-level leaked retired decide command:\nparent=%s\nchild=%s", df.SystemPromptAppend, dfChild.SystemPromptAppend)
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

	// 1b. Top-level agent can submit --propose via Runner delegate without mutating active goal or trail,
	// preserving goal_initial fallback cleanly, and human can dismiss_proposal.
	code, raw = env.doRunnerDelegate(t, "context-goal", map[string]any{
		"taskId":    taskID,
		"attemptId": df.AttemptID,
		"goal": protocol.UpdateTaskGoalRequest{
			Action:  protocol.GoalActionPivot,
			Title:   "建议先转向核对冷恢复边界",
			Propose: true,
		},
	})
	if code != http.StatusOK {
		t.Fatalf("agent delegate propose pivot = %d: %s", code, string(raw))
	}
	var gProp protocol.GoalTrailView
	_ = json.Unmarshal(raw, &gProp)
	if gProp.ActiveGoalID != "goal_initial" || len(gProp.GoalTrail) != 1 || gProp.PendingProposal == nil ||
		gProp.PendingProposal.Action != protocol.GoalActionPivot ||
		gProp.PendingProposal.TargetGoalID != "goal_initial" ||
		gProp.PendingProposal.ProposedBy != protocol.ActorAgent ||
		gProp.PendingProposal.Title != "建议先转向核对冷恢复边界" {
		t.Fatalf("unexpected pending proposal state: %+v", gProp)
	}

	// Invalid propose actions (e.g. park) must fail with 400.
	code, _ = env.doRunnerDelegate(t, "context-goal", map[string]any{
		"taskId":    taskID,
		"attemptId": df.AttemptID,
		"goal": protocol.UpdateTaskGoalRequest{
			Action:  protocol.GoalActionPark,
			Propose: true,
		},
	})
	if code != http.StatusBadRequest {
		t.Fatalf("expected 400 on invalid propose action=park, got %d", code)
	}

	// Dismiss proposal clears PendingProposal cleanly while keeping goal_initial active.
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+taskID+"/context/goals", protocol.UpdateTaskGoalRequest{
		Action: protocol.GoalActionDismissProposal,
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("dismiss proposal = %d: %s", code, string(raw))
	}
	var gDismissed protocol.GoalTrailView
	_ = json.Unmarshal(raw, &gDismissed)
	if gDismissed.PendingProposal != nil || gDismissed.ActiveGoalID != "goal_initial" {
		t.Fatalf("expected cleared PendingProposal after dismiss, got %+v", gDismissed)
	}

	// Re-propose a start, then verify a direct top-level agent mutation via delegate applies and clears PendingProposal.
	code, _ = env.doRunnerDelegate(t, "context-goal", map[string]any{
		"taskId":    taskID,
		"attemptId": df.AttemptID,
		"goal": protocol.UpdateTaskGoalRequest{
			Action:  protocol.GoalActionStart,
			Title:   "待确认的草稿目标",
			Propose: true,
		},
	})
	if code != http.StatusOK {
		t.Fatalf("agent propose start = %d", code)
	}

	// 2. Top-level agent directly starts Goal B via Runner delegate -> parks goal_initial, activates Goal B, clears PendingProposal.
	code, raw = env.doRunnerDelegate(t, "context-goal", map[string]any{
		"taskId":    taskID,
		"attemptId": df.AttemptID,
		"goal": protocol.UpdateTaskGoalRequest{
			Action: protocol.GoalActionStart,
			Title:  "实现 GoalTrail 事件回放与 Section 1 注入",
		},
	})
	if code != http.StatusOK {
		t.Fatalf("agent start goal B = %d: %s", code, string(raw))
	}
	env.finishAttempt(t, df, protocol.AttemptSucceeded)
	var g1 protocol.GoalTrailView
	_ = json.Unmarshal(raw, &g1)
	if len(g1.GoalTrail) != 2 || g1.GoalTrail[0].State != protocol.GoalStateParked || g1.GoalTrail[1].State != protocol.GoalStateActive || g1.ActiveGoalID != g1.GoalTrail[1].ID || g1.PendingProposal != nil {
		t.Fatalf("unexpected GoalTrail after agent start: %+v", g1)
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
		Title:  "跨天跟进主线目标",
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

func TestResumeGoalAcrossSessionReset(t *testing.T) {
	t.Parallel()
	env := setupLightHubEnv(t)
	ctx := context.Background()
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
	env.finishAttempt(t, dfParent, protocol.AttemptSucceeded)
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
}
