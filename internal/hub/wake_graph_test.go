package hub_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

func TestDirectedWakeupDAGRootLoopAndSerialPipeline(t *testing.T) {
	t.Parallel()
	env := setupMultiProjectBus(t)
	col := newDispatchCollector(env)
	ctx := context.Background()

	// 1. Load Hebi8 (_pa) main session and finish one idle turn so it exists in busd.
	code, raw := env.doAPI(t, http.MethodGet, "/api/hebi8/main", nil, nil)
	if code != http.StatusOK {
		t.Fatalf("GET /api/hebi8/main = %d: %s", code, string(raw))
	}
	var hebiMain struct {
		Task protocol.TaskSummary `json:"task"`
	}
	_ = json.Unmarshal(raw, &hebiMain)
	hebiID := hebiMain.Task.TaskID

	// 2. Create two unrelated top-level tasks: verify cross-task bus-say & bus-schedule -> 403 ERR_WAKEUP_PATH_FORBIDDEN!
	code, raw = env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title: "Unrelated Alpha",
		Goal:  "Alpha work",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create alpha = %d: %s", code, string(raw))
	}
	var alpha protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &alpha)
	dfAlpha := col.waitTask(t, alpha.Task.TaskID, 5*time.Second)

	code, raw = env.doAPI(t, http.MethodPost, "/api/projects/billing-app/tasks", protocol.CreateTaskRequest{
		Title: "Unrelated Beta",
		Goal:  "Beta work",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create beta = %d: %s", code, string(raw))
	}
	var beta protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &beta)
	dfBeta := col.waitTask(t, beta.Task.TaskID, 5*time.Second)

	code, raw = env.doRunnerDelegate(t, "bus-say", map[string]any{
		"callerTaskId":    alpha.Task.TaskID,
		"callerAttemptId": dfAlpha.AttemptID,
		"to":              beta.Task.TaskID,
		"body":            "unauthorized cross-project ping",
	})
	if code != http.StatusForbidden || !strings.Contains(string(raw), "ERR_WAKEUP_PATH_FORBIDDEN") {
		t.Fatalf("expected 403 ERR_WAKEUP_PATH_FORBIDDEN for unbound bus-say, got %d: %s", code, string(raw))
	}
	code, raw = env.doRunnerDelegate(t, "bus-schedule", map[string]any{
		"callerTaskId":    alpha.Task.TaskID,
		"callerAttemptId": dfAlpha.AttemptID,
		"action":          "create",
		"target_kind":     "direct",
		"target_id":       beta.Task.TaskID,
		"rule_kind":       "once",
		"delay_sec":       60,
		"body":            "unauthorized schedule",
	})
	if code != http.StatusForbidden || !strings.Contains(string(raw), "ERR_WAKEUP_PATH_FORBIDDEN") {
		t.Fatalf("expected 403 ERR_WAKEUP_PATH_FORBIDDEN for unbound bus-schedule, got %d: %s", code, string(raw))
	}

	// Top-level task calling @root MUST fail with 400 ERR_ROOT_LOOP_LEAF_ONLY.
	code, raw = env.doRunnerDelegate(t, "bus-say", map[string]any{
		"callerTaskId":    alpha.Task.TaskID,
		"callerAttemptId": dfAlpha.AttemptID,
		"to":              "@root",
		"priority":        "urgent",
		"body":            "top-level cannot use @root",
	})
	if code != http.StatusBadRequest || !strings.Contains(string(raw), "ERR_ROOT_LOOP_LEAF_ONLY") {
		t.Fatalf("expected 400 ERR_ROOT_LOOP_LEAF_ONLY, got %d: %s", code, string(raw))
	}
	finishAttemptWithReply(t, env, dfAlpha, "prov_a", "done", protocol.AttemptSucceeded)
	finishAttemptWithReply(t, env, dfBeta, "prov_b", "done", protocol.AttemptSucceeded)

	// 3. Delegated top-level project task from Hebi8 (delegatedByTaskId + notifyUpstream):
	//    parent_task_id MUST stay "" while root_task_id == hebiID!
	code, raw = env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title:             "Hebi8 Delegated Project",
		Goal:              "Execute delegated project work",
		DelegatedByTaskID: hebiID,
		NotifyUpstream:    true,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create delegated top task = %d: %s", code, string(raw))
	}
	var projTask protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &projTask)
	if projTask.Task.ParentTaskID != "" {
		t.Fatalf("v4 invariant violated: Hebi8 delegated project task MUST have empty parentTaskId, got %q", projTask.Task.ParentTaskID)
	}
	if projTask.Task.RootTaskID != hebiID {
		t.Fatalf("expected rootTaskId=%s, got %q", hebiID, projTask.Task.RootTaskID)
	}
	dfProj := col.waitTask(t, projTask.Task.TaskID, 5*time.Second)

	// Spawn leaf child Worker A under projTask -> inherits root_task_id = hebiID!
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+projTask.Task.TaskID+"/children", protocol.CreateChildTaskRequest{
		Title:        "Stage A",
		Role:         "backend",
		Goal:         "Build stage A artifact",
		SettlePolicy: "immediate",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create stage A = %d: %s", code, string(raw))
	}
	var stageA protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &stageA)
	if stageA.Task.RootTaskID != hebiID {
		t.Fatalf("expected child stage A to inherit rootTaskId=%s, got %q", hebiID, stageA.Task.RootTaskID)
	}
	dfStageA := col.waitTask(t, stageA.Task.TaskID, 5*time.Second)

	// Spawn serial downstream child Stage B with after_task_id = stageA -> MUST start queued with NO attempt yet!
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+projTask.Task.TaskID+"/children", protocol.CreateChildTaskRequest{
		Title:        "Stage B",
		Role:         "integrator",
		Goal:         "Integrate stage A output into stage B",
		SettlePolicy: "immediate",
		AfterTaskID:  stageA.Task.TaskID,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create stage B = %d: %s", code, string(raw))
	}
	var stageB protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &stageB)
	if stageB.Attempt != nil || stageB.Task.State != protocol.TaskStateQueued || stageB.Task.AfterTaskID != stageA.Task.TaskID {
		t.Fatalf("expected stage B queued without attempt waiting on stage A, got state=%s attempt=%v after=%q", stageB.Task.State, stageB.Attempt, stageB.Task.AfterTaskID)
	}
	col.assertNoTask(t, stageB.Task.TaskID, 250*time.Millisecond)

	// Finish projTask turn #1 while stageA/stageB are still active -> delegation edge MUST stay active (deferred).
	finishAttemptWithReply(t, env, dfProj, "prov_proj_1", "waiting on pipeline", protocol.AttemptSucceeded)
	col.assertNoTask(t, hebiID, 350*time.Millisecond)

	// While Stage A has active outgoing pipeline edge, normal @parent bus-say MUST NOT wake idle parent!
	code, raw = env.doRunnerDelegate(t, "bus-say", map[string]any{
		"callerTaskId":    stageA.Task.TaskID,
		"callerAttemptId": dfStageA.AttemptID,
		"to":              "@parent",
		"priority":        "normal",
		"body":            "Normal progress under active pipeline",
	})
	if code != http.StatusOK {
		t.Fatalf("stageA normal @parent = %d: %s", code, string(raw))
	}
	col.assertNoTask(t, projTask.Task.TaskID, 350*time.Millisecond)

	// Leaf @root with priority=normal MUST fail with 400 ERR_ROOT_LOOP_REQUIRES_URGENT.
	code, raw = env.doRunnerDelegate(t, "bus-say", map[string]any{
		"callerTaskId":    stageA.Task.TaskID,
		"callerAttemptId": dfStageA.AttemptID,
		"to":              "@root",
		"priority":        "normal",
		"body":            "non-urgent root ping",
	})
	if code != http.StatusBadRequest || !strings.Contains(string(raw), "ERR_ROOT_LOOP_REQUIRES_URGENT") {
		t.Fatalf("expected 400 ERR_ROOT_LOOP_REQUIRES_URGENT, got %d: %s", code, string(raw))
	}

	// Leaf @root with priority=urgent MUST wake Hebi8 (root) immediately AND activate bidirectional root_return edge!
	code, raw = env.doRunnerDelegate(t, "bus-say", map[string]any{
		"callerTaskId":    stageA.Task.TaskID,
		"callerAttemptId": dfStageA.AttemptID,
		"to":              "@root",
		"priority":        "urgent",
		"body":            "EMERGENCY_API_KEY_MISSING_ON_LEAF",
	})
	if code != http.StatusOK {
		t.Fatalf("leaf urgent @root = %d: %s", code, string(raw))
	}
	dfHebiUrgent := col.waitTask(t, hebiID, 5*time.Second)
	if !strings.Contains(dfHebiUrgent.Prompt, "EMERGENCY_API_KEY_MISSING_ON_LEAF") {
		t.Fatalf("expected Hebi8 to wake with urgent leaf alert, got:\n%s", dfHebiUrgent.Prompt)
	}
	// Verify root_return edge exists in wakeup_edges (Hebi8 -> stageA bidirectional)!
	hasReturn, err := env.st.HasActiveWakeupPath(ctx, hebiID, stageA.Task.TaskID)
	if err != nil || !hasReturn {
		t.Fatalf("expected active bidirectional root_return edge Hebi8 -> stageA, got has=%v err=%v", hasReturn, err)
	}
	finishAttemptWithReply(t, env, dfHebiUrgent, "prov_hebi_1", "acknowledged emergency", protocol.AttemptSucceeded)

	// Finish Stage A -> MUST NOT wake Parent directly, MUST launch Stage B with Stage A's summary!
	finishAttemptWithReply(t, env, dfStageA, "prov_stage_a", "STAGE_A_SCHEMA_READY", protocol.AttemptSucceeded)
	dfStageB := col.waitTask(t, stageB.Task.TaskID, 5*time.Second)
	if !strings.Contains(dfStageB.Prompt, "STAGE_A_SCHEMA_READY") || !strings.Contains(dfStageB.Prompt, "Integrate stage A output into stage B") {
		t.Fatalf("expected stage B prompt to include predecessor summary and own goal, got:\n%s", dfStageB.Prompt)
	}
	col.assertNoTask(t, projTask.Task.TaskID, 350*time.Millisecond)

	// Finish Stage B -> NOW Parent projTask wakes!
	finishAttemptWithReply(t, env, dfStageB, "prov_stage_b", "STAGE_B_INTEGRATED", protocol.AttemptSucceeded)
	dfProj2 := col.waitTask(t, projTask.Task.TaskID, 5*time.Second)
	if !strings.Contains(dfProj2.Prompt, stageB.Task.TaskID) || strings.Contains(dfProj2.Prompt, "STAGE_B_INTEGRATED") {
		t.Fatalf("expected parent to wake with Stage B completion, got:\n%s", dfProj2.Prompt)
	}

	// 4. Serial pipeline failure cascade: Stage C fails -> queued Stage D MUST be cancelled automatically!
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+projTask.Task.TaskID+"/children", protocol.CreateChildTaskRequest{
		Title:        "Stage C",
		Goal:         "Failing stage C",
		SettlePolicy: "immediate",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create stage C = %d: %s", code, string(raw))
	}
	var stageC protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &stageC)
	dfStageC := col.waitTask(t, stageC.Task.TaskID, 5*time.Second)

	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+projTask.Task.TaskID+"/children", protocol.CreateChildTaskRequest{
		Title:        "Stage D",
		Goal:         "Downstream stage D",
		SettlePolicy: "immediate",
		AfterTaskID:  stageC.Task.TaskID,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create stage D = %d: %s", code, string(raw))
	}
	var stageD protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &stageD)

	finishAttemptWithReply(t, env, dfProj2, "prov_proj_1", "waiting C->D", protocol.AttemptSucceeded)
	finishAttemptWithReply(t, env, dfStageC, "prov_stage_c", "stage C crashed", protocol.AttemptFailed)

	// Stage D MUST transition to cancelled without ever dispatching, and Parent MUST wake with Stage C failure!
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		td, err := env.st.GetTask(ctx, stageD.Task.TaskID)
		if err == nil && td.State == protocol.TaskStateCancelled {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	td, _ := env.st.GetTask(ctx, stageD.Task.TaskID)
	if td.State != protocol.TaskStateCancelled {
		t.Fatalf("expected downstream Stage D to be cancelled after Stage C failed, got state=%s", td.State)
	}
	dfProj3 := col.waitTask(t, projTask.Task.TaskID, 5*time.Second)
	if !strings.Contains(dfProj3.Prompt, stageC.Task.TaskID) || !strings.Contains(dfProj3.Prompt, "failed") {
		t.Fatalf("expected parent to wake with Stage C failure, got:\n%s", dfProj3.Prompt)
	}
	finishAttemptWithReply(t, env, dfProj3, "prov_proj_1", "handled failure", protocol.AttemptSucceeded)
	// Entire subtree is now settled -> on_terminal_once delegation edge fires ONCE on Hebi8 with final turn summary!
	dfHebiDeleg := col.waitTask(t, hebiID, 5*time.Second)
	if !strings.Contains(dfHebiDeleg.Prompt, "Orbit 委派任务已完成") || !strings.Contains(dfHebiDeleg.Prompt, projTask.Task.TaskID) || !strings.Contains(dfHebiDeleg.Prompt, "handled failure") {
		t.Fatalf("expected Hebi8 to receive final delegation completion wakeup for %s, got:\n%s", projTask.Task.TaskID, dfHebiDeleg.Prompt)
	}
	finishAttemptWithReply(t, env, dfHebiDeleg, "prov_hebi_1", "noted delegation", protocol.AttemptSucceeded)
	// Delegation edge was on_terminal_once -> MUST NOT fire a second time on Hebi8!
	col.assertNoTask(t, hebiID, 350*time.Millisecond)
}

func TestRootErrorNoFallbackAndBusDeliveredRecovery(t *testing.T) {
	t.Parallel()
	env := setupMultiProjectBus(t)
	col := newDispatchCollector(env)
	ctx := context.Background()

	// 1. Create Root task R -> delegated top-level Project task P -> leaf child L (L.RootTaskID == R, L.ParentTaskID == P).
	code, raw := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title: "Root Coordinator",
		Goal:  "Root work",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create root = %d: %s", code, string(raw))
	}
	var rootTask protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &rootTask)
	dfRoot := col.waitTask(t, rootTask.Task.TaskID, 5*time.Second)

	code, raw = env.doAPI(t, http.MethodPost, "/api/projects/billing-app/tasks", protocol.CreateTaskRequest{
		Title:             "Middle Project Task",
		Goal:              "Middle work",
		DelegatedByTaskID: rootTask.Task.TaskID,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create middle task = %d: %s", code, string(raw))
	}
	var midTask protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &midTask)
	dfMid := col.waitTask(t, midTask.Task.TaskID, 5*time.Second)
	finishAttemptWithReply(t, env, dfMid, "prov_mid", "middle idle", protocol.AttemptSucceeded)

	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+midTask.Task.TaskID+"/children", protocol.CreateChildTaskRequest{
		Title:        "Leaf Worker",
		Goal:         "Leaf work",
		SettlePolicy: "immediate",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create leaf = %d: %s", code, string(raw))
	}
	var leafTask protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &leafTask)
	if leafTask.Task.RootTaskID != rootTask.Task.TaskID || leafTask.Task.ParentTaskID != midTask.Task.TaskID {
		t.Fatalf("expected leaf root=%s parent=%s, got root=%q parent=%q", rootTask.Task.TaskID, midTask.Task.TaskID, leafTask.Task.RootTaskID, leafTask.Task.ParentTaskID)
	}
	dfLeaf := col.waitTask(t, leafTask.Task.TaskID, 5*time.Second)

	// Cancel Root task R (send AttemptCancelled via Outbox) -> @root MUST return 409 ERR_TASK_CANCELLED,
	// MUST NOT silently fall back to midTask, and MUST NOT create any root_return edge!
	finishAttemptWithReply(t, env, dfRoot, "prov_root", "cancelled", protocol.AttemptCancelled)
	code, raw = env.doRunnerDelegate(t, "bus-say", map[string]any{
		"callerTaskId":    leafTask.Task.TaskID,
		"callerAttemptId": dfLeaf.AttemptID,
		"to":              "@root",
		"priority":        "urgent",
		"body":            "SOS while root cancelled",
	})
	if code != http.StatusConflict || !strings.Contains(string(raw), "ERR_TASK_CANCELLED") {
		t.Fatalf("expected 409 ERR_TASK_CANCELLED for @root on cancelled root, got %d: %s", code, string(raw))
	}
	col.assertNoTask(t, midTask.Task.TaskID, 250*time.Millisecond)
	var rootReturnCount int
	_ = env.st.ReadDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM wakeup_edges WHERE kind = 'root_return' AND to_task_id = ?`, leafTask.Task.TaskID).Scan(&rootReturnCount)
	if rootReturnCount != 0 {
		t.Fatalf("expected 0 root_return edges when @root failed on cancelled root, got %d", rootReturnCount)
	}

	// Archive Root task R -> @root MUST return 409 ERR_TASK_ARCHIVED, no fallback to midTask, 0 root_return edges!
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+rootTask.Task.TaskID+"/archive", protocol.ArchiveTaskRequest{}, nil)
	if code != http.StatusOK {
		t.Fatalf("archive root = %d: %s", code, string(raw))
	}
	code, raw = env.doRunnerDelegate(t, "bus-say", map[string]any{
		"callerTaskId":    leafTask.Task.TaskID,
		"callerAttemptId": dfLeaf.AttemptID,
		"to":              "@root",
		"priority":        "urgent",
		"body":            "SOS while root archived",
	})
	if code != http.StatusConflict || !strings.Contains(string(raw), "ERR_TASK_ARCHIVED") {
		t.Fatalf("expected 409 ERR_TASK_ARCHIVED for @root on archived root, got %d: %s", code, string(raw))
	}
	col.assertNoTask(t, midTask.Task.TaskID, 250*time.Millisecond)
	_ = env.st.ReadDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM wakeup_edges WHERE kind = 'root_return' AND to_task_id = ?`, leafTask.Task.TaskID).Scan(&rootReturnCount)
	if rootReturnCount != 0 {
		t.Fatalf("expected 0 root_return edges when @root failed on archived root, got %d", rootReturnCount)
	}
	finishAttemptWithReply(t, env, dfLeaf, "prov_leaf", "leaf done", protocol.AttemptSucceeded)
	dfMidChild := col.waitTask(t, midTask.Task.TaskID, 5*time.Second)
	finishAttemptWithReply(t, env, dfMidChild, "prov_mid", "mid done", protocol.AttemptSucceeded)

	// 2. Crash/disconnect recovery for WakeGate (bus_delivered=0) and top-level delegation edge (bus_delivered=0):
	code, raw = env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title: "Recovery Target WG",
		Goal:  "Stand by for wake gate recovery",
	}, nil)
	var targetWG protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &targetWG)
	dfTargetWG := col.waitTask(t, targetWG.Task.TaskID, 5*time.Second)
	finishAttemptWithReply(t, env, dfTargetWG, "prov_twg", "idle", protocol.AttemptSucceeded)

	code, raw = env.doAPI(t, http.MethodPost, "/api/projects/billing-app/tasks", protocol.CreateTaskRequest{
		Title: "Recovery Target Deleg",
		Goal:  "Stand by for delegation recovery",
	}, nil)
	var targetDeleg protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &targetDeleg)
	dfTargetDeleg := col.waitTask(t, targetDeleg.Task.TaskID, 5*time.Second)
	finishAttemptWithReply(t, env, dfTargetDeleg, "prov_tdel", "idle", protocol.AttemptSucceeded)

	// Insert synthetic already-triggered WakeGate (bus_delivered=0) & already-fired delegation edge (bus_delivered=0)
	// simulating Hub crash right after SQLite commit before bus.Say succeeded.
	now := time.Now().UnixMilli()
	const wgID = "wgt_recover_test_01"
	const edgID = "edg_recover_test_01"
	if _, err := env.st.WriteDB().ExecContext(ctx, `
		INSERT INTO wake_gates (
			gate_id, target_mailbox, title, required_facts_json, satisfied_facts_json,
			not_during_presence_json, wake_prompt, meta_json, state, bus_delivered, created_at, updated_at, triggered_at
		) VALUES (?, ?, 'Recovered Gate', '["f:ok"]', '{"f:ok":"done"}', '[]', 'RECOVERED_WAKE_GATE_PAYLOAD', '{}', 'triggered', 0, ?, ?, ?)
	`, wgID, "task:"+targetWG.Task.TaskID, now, now, now); err != nil {
		t.Fatalf("insert undelivered wake_gate: %v", err)
	}
	payloadJSON := fmt.Sprintf(`{"attemptId":%q,"terminalState":"succeeded"}`, dfMidChild.AttemptID)
	if _, err := env.st.WriteDB().ExecContext(ctx, `
		INSERT INTO wakeup_edges (
			edge_id, from_task_id, to_task_id, kind, policy, forward_delivery, payload_json, state, bus_delivered, created_at, fired_at
		) VALUES (?, ?, ?, 'delegation', 'on_terminal_once', 1, ?, 'fired', 0, ?, ?)
	`, edgID, midTask.Task.TaskID, targetDeleg.Task.TaskID, payloadJSON, now, now); err != nil {
		t.Fatalf("insert undelivered delegation edge: %v", err)
	}

	env.srv.RecoverPendingOrchestration(ctx)

	dfWGWoke := col.waitTask(t, targetWG.Task.TaskID, 6*time.Second)
	if !strings.Contains(dfWGWoke.Prompt, "RECOVERED_WAKE_GATE_PAYLOAD") {
		t.Fatalf("expected WakeGate recovery wakeup, got:\n%s", dfWGWoke.Prompt)
	}
	finishAttemptWithReply(t, env, dfWGWoke, "prov_twg", "wg handled", protocol.AttemptSucceeded)

	dfDelegWoke := col.waitTask(t, targetDeleg.Task.TaskID, 6*time.Second)
	if !strings.Contains(dfDelegWoke.Prompt, "Orbit 委派任务已完成") || !strings.Contains(dfDelegWoke.Prompt, midTask.Task.TaskID) {
		t.Fatalf("expected delegation edge recovery wakeup, got:\n%s", dfDelegWoke.Prompt)
	}
	finishAttemptWithReply(t, env, dfDelegWoke, "prov_tdel", "deleg handled", protocol.AttemptSucceeded)

	var wgDelivered, edgDelivered int
	_ = env.st.ReadDB().QueryRowContext(ctx, `SELECT bus_delivered FROM wake_gates WHERE gate_id = ?`, wgID).Scan(&wgDelivered)
	_ = env.st.ReadDB().QueryRowContext(ctx, `SELECT bus_delivered FROM wakeup_edges WHERE edge_id = ?`, edgID).Scan(&edgDelivered)
	if wgDelivered != 1 || edgDelivered != 1 {
		t.Fatalf("expected bus_delivered=1 for both recovered records, got wg=%d edg=%d", wgDelivered, edgDelivered)
	}

	// Running recovery a second time MUST NOT deliver duplicates!
	env.srv.RecoverPendingOrchestration(ctx)
	col.assertNoTask(t, targetWG.Task.TaskID, 300*time.Millisecond)
	col.assertNoTask(t, targetDeleg.Task.TaskID, 300*time.Millisecond)
}

func TestDelegationEdgeWaitsForChildSubtreeConvergence(t *testing.T) {
	t.Parallel()
	env := setupMultiProjectBus(t)
	col := newDispatchCollector(env)
	ctx := context.Background()

	code, raw := env.doAPI(t, http.MethodGet, "/api/hebi8/main", nil, nil)
	if code != http.StatusOK {
		t.Fatalf("GET /api/hebi8/main = %d: %s", code, string(raw))
	}
	var hebiMain struct {
		Task protocol.TaskSummary `json:"task"`
	}
	_ = json.Unmarshal(raw, &hebiMain)
	hebiID := hebiMain.Task.TaskID

	// Hebi8 delegates top-level task T with notifyUpstream=true.
	code, raw = env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title:             "Delegated Feature Task",
		Goal:              "Implement feature and run child review before reporting upstream",
		DelegatedByTaskID: hebiID,
		NotifyUpstream:    true,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create delegated task = %d: %s", code, string(raw))
	}
	var delegTask protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &delegTask)
	dfT1 := col.waitTask(t, delegTask.Task.TaskID, 5*time.Second)

	// T spawns a child review session C (notify_parent=true by default).
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+delegTask.Task.TaskID+"/children", protocol.CreateChildTaskRequest{
		Title:        "Readonly Codex Review",
		Role:         "reviewer",
		Goal:         "Review feature diff",
		SettlePolicy: "immediate",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create child review = %d: %s", code, string(raw))
	}
	var reviewChild protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &reviewChild)
	dfC := col.waitTask(t, reviewChild.Task.TaskID, 5*time.Second)

	// T finishes Attempt #1 while child C is still running -> T -> Hebi8 MUST remain active and Hebi8 gets zero wakeup.
	finishAttemptWithReply(t, env, dfT1, "prov_t_1", "INTERIM_WAITING_FOR_REVIEW", protocol.AttemptSucceeded)
	col.assertNoTask(t, hebiID, 400*time.Millisecond)

	var edgeState string
	if err := env.st.ReadDB().QueryRowContext(ctx, `
		SELECT state FROM wakeup_edges WHERE from_task_id = ? AND to_task_id = ? AND kind = 'delegation'
	`, delegTask.Task.TaskID, hebiID).Scan(&edgeState); err != nil {
		t.Fatalf("query delegation edge state: %v", err)
	}
	if edgeState != "active" {
		t.Fatalf("expected delegation edge to remain active while child C is running, got %q", edgeState)
	}

	// Child C finishes -> wakes T for Attempt #2 (MUST NOT prematurely fire T -> Hebi8 before T's Attempt #2).
	finishAttemptWithReply(t, env, dfC, "prov_c_1", "REVIEW_PASSED_NO_BLOCKERS", protocol.AttemptSucceeded)
	dfT2 := col.waitTask(t, delegTask.Task.TaskID, 5*time.Second)
	if !strings.Contains(dfT2.Prompt, reviewChild.Task.TaskID) {
		t.Fatalf("expected T attempt #2 to include child review wakeup, got:\n%s", dfT2.Prompt)
	}
	col.assertNoTask(t, hebiID, 300*time.Millisecond)

	// T finishes Attempt #2 -> subtree is now quiet -> T -> Hebi8 fires ONCE with Attempt #2's final summary.
	finishAttemptWithReply(t, env, dfT2, "prov_t_1", "FINAL_CONVERGED_DELIVERY_ATTEMPT_2", protocol.AttemptSucceeded)
	dfHebi := col.waitTask(t, hebiID, 5*time.Second)
	if !strings.Contains(dfHebi.Prompt, "Orbit 委派任务已完成") || !strings.Contains(dfHebi.Prompt, delegTask.Task.TaskID) {
		t.Fatalf("expected Hebi8 delegation wakeup for %s, got:\n%s", delegTask.Task.TaskID, dfHebi.Prompt)
	}
	if !strings.Contains(dfHebi.Prompt, "FINAL_CONVERGED_DELIVERY_ATTEMPT_2") {
		t.Fatalf("expected Hebi8 delegation wakeup to carry attempt #2 summary, got:\n%s", dfHebi.Prompt)
	}
	if strings.Contains(dfHebi.Prompt, "INTERIM_WAITING_FOR_REVIEW") {
		t.Fatalf("expected Hebi8 delegation wakeup NOT to carry attempt #1 interim summary, got:\n%s", dfHebi.Prompt)
	}
	finishAttemptWithReply(t, env, dfHebi, "prov_hebi_1", "received final delivery", protocol.AttemptSucceeded)
	col.assertNoTask(t, hebiID, 300*time.Millisecond)

	// A subsequent follow-up on T MUST NOT fire the on_terminal_once delegation edge a second time.
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+delegTask.Task.TaskID+"/followup", protocol.FollowupTaskRequest{
		Message: "Post-delivery polish",
		Mode:    protocol.FollowupModeQueue,
	}, nil)
	if code != http.StatusCreated && code != http.StatusAccepted && code != http.StatusOK {
		t.Fatalf("followup T after delegation fired = %d: %s", code, string(raw))
	}
	dfT3 := col.waitTask(t, delegTask.Task.TaskID, 5*time.Second)
	finishAttemptWithReply(t, env, dfT3, "prov_t_1", "POST_DELIVERY_POLISH_DONE", protocol.AttemptSucceeded)
	col.assertNoTask(t, hebiID, 350*time.Millisecond)
}

func TestDelegationEdgeFiresWhenSilentChildSettles(t *testing.T) {
	t.Parallel()
	env := setupMultiProjectBus(t)
	col := newDispatchCollector(env)
	ctx := context.Background()

	code, raw := env.doAPI(t, http.MethodGet, "/api/hebi8/main", nil, nil)
	if code != http.StatusOK {
		t.Fatalf("GET /api/hebi8/main = %d: %s", code, string(raw))
	}
	var hebiMain struct {
		Task protocol.TaskSummary `json:"task"`
	}
	_ = json.Unmarshal(raw, &hebiMain)
	hebiID := hebiMain.Task.TaskID

	// Hebi8 delegates top-level task T with notifyUpstream=true.
	code, raw = env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title:             "Delegated Silent-Child Task",
		Goal:              "Spawn background silent child and finish",
		DelegatedByTaskID: hebiID,
		NotifyUpstream:    true,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create delegated task = %d: %s", code, string(raw))
	}
	var delegTask protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &delegTask)
	dfT1 := col.waitTask(t, delegTask.Task.TaskID, 5*time.Second)

	// T spawns a silent child C with notifyParent=false.
	notifyFalse := false
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+delegTask.Task.TaskID+"/children", protocol.CreateChildTaskRequest{
		Title:        "Silent Background Child",
		Role:         "cleanup",
		Goal:         "Run silent background work",
		NotifyParent: &notifyFalse,
		SettlePolicy: "immediate",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create silent child = %d: %s", code, string(raw))
	}
	var silentChild protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &silentChild)
	dfC := col.waitTask(t, silentChild.Task.TaskID, 5*time.Second)

	// T finishes Attempt #1 while silent child C is still running -> delegation edge deferred.
	finishAttemptWithReply(t, env, dfT1, "prov_t_1", "DELEGATED_TASK_ATTEMPT_1_SUMMARY", protocol.AttemptSucceeded)
	col.assertNoTask(t, hebiID, 400*time.Millisecond)

	var edgeState string
	if err := env.st.ReadDB().QueryRowContext(ctx, `
		SELECT state FROM wakeup_edges WHERE from_task_id = ? AND to_task_id = ? AND kind = 'delegation'
	`, delegTask.Task.TaskID, hebiID).Scan(&edgeState); err != nil {
		t.Fatalf("query delegation edge state: %v", err)
	}
	if edgeState != "active" {
		t.Fatalf("expected delegation edge to remain active while silent child C runs, got %q", edgeState)
	}

	// Silent child C finishes without waking T -> T MUST NOT launch attempt #2, and T -> Hebi8 MUST fire once.
	finishAttemptWithReply(t, env, dfC, "prov_c_1", "SILENT_CHILD_DONE", protocol.AttemptSucceeded)
	dfHebi := col.waitTask(t, hebiID, 5*time.Second)
	if !strings.Contains(dfHebi.Prompt, "Orbit 委派任务已完成") || !strings.Contains(dfHebi.Prompt, delegTask.Task.TaskID) {
		t.Fatalf("expected Hebi8 fallback delegation wakeup for %s, got:\n%s", delegTask.Task.TaskID, dfHebi.Prompt)
	}
	if !strings.Contains(dfHebi.Prompt, "DELEGATED_TASK_ATTEMPT_1_SUMMARY") {
		t.Fatalf("expected Hebi8 fallback wakeup to reuse T attempt #1 summary, got:\n%s", dfHebi.Prompt)
	}
	col.assertNoTask(t, delegTask.Task.TaskID, 300*time.Millisecond)
	finishAttemptWithReply(t, env, dfHebi, "prov_hebi_1", "received fallback wakeup", protocol.AttemptSucceeded)
	col.assertNoTask(t, hebiID, 300*time.Millisecond)

	// Subcase: archiving the sole blocking child settles the deferred delegation edge on recovery without hanging.
	code, raw = env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title:             "Delegated Archived-Child Task",
		Goal:              "Spawn child then finish",
		DelegatedByTaskID: hebiID,
		NotifyUpstream:    true,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create delegated archived-child task = %d: %s", code, string(raw))
	}
	var delegArch protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &delegArch)
	dfTA := col.waitTask(t, delegArch.Task.TaskID, 5*time.Second)

	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+delegArch.Task.TaskID+"/children", protocol.CreateChildTaskRequest{
		Title:        "Child To Archive",
		Goal:         "Work later archived",
		SettlePolicy: "immediate",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create child to archive = %d: %s", code, string(raw))
	}
	var archChild protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &archChild)
	dfArchChild := col.waitTask(t, archChild.Task.TaskID, 5*time.Second)

	finishAttemptWithReply(t, env, dfTA, "prov_ta_1", "ARCHIVED_CHILD_PARENT_SUMMARY", protocol.AttemptSucceeded)
	col.assertNoTask(t, hebiID, 350*time.Millisecond)

	// Simulate archChild finishing with a backed-off pending notification (e.g. transient bus outage),
	// then archiving archChild (which marks the pending notification 'skipped' without a new terminal event).
	nowMs := time.Now().UnixMilli()
	if _, err := env.st.WriteDB().ExecContext(ctx, `
		UPDATE attempts SET state = 'succeeded', finished_at = ?, wave2_settled = 1 WHERE attempt_id = ?
	`, nowMs, dfArchChild.AttemptID); err != nil {
		t.Fatalf("mark archChild attempt succeeded: %v", err)
	}
	if _, err := env.st.WriteDB().ExecContext(ctx, `
		UPDATE tasks SET state = 'in_review', active_attempt_id = NULL, updated_at = ? WHERE task_id = ?
	`, nowMs, archChild.Task.TaskID); err != nil {
		t.Fatalf("mark archChild in_review: %v", err)
	}
	if _, err := env.st.WriteDB().ExecContext(ctx, `
		INSERT INTO child_parent_notifications (
			child_attempt_id, child_task_id, parent_task_id, child_state, status, retry_count, next_retry_at, created_at
		) VALUES (?, ?, ?, 'succeeded', 'pending', 1, ?, ?)
	`, dfArchChild.AttemptID, archChild.Task.TaskID, delegArch.Task.TaskID, nowMs+60_000, nowMs); err != nil {
		t.Fatalf("insert backed-off pending notification: %v", err)
	}

	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+archChild.Task.TaskID+"/archive", protocol.ArchiveTaskRequest{}, nil)
	if code != http.StatusOK {
		t.Fatalf("archive blocking child = %d: %s", code, string(raw))
	}
	env.srv.RecoverPendingOrchestration(ctx)
	dfHebiArch := col.waitTask(t, hebiID, 5*time.Second)
	if !strings.Contains(dfHebiArch.Prompt, delegArch.Task.TaskID) || !strings.Contains(dfHebiArch.Prompt, "ARCHIVED_CHILD_PARENT_SUMMARY") {
		t.Fatalf("expected recovered delegation wakeup after archiving blocking child, got:\n%s", dfHebiArch.Prompt)
	}
	finishAttemptWithReply(t, env, dfHebiArch, "prov_hebi_1", "handled archived child recovery", protocol.AttemptSucceeded)
	col.assertNoTask(t, hebiID, 300*time.Millisecond)

	// Subcase: Watched top-level task internally reaching auto_hop_count >= 5 (multi-round ReviewGate/children)
	// completing via delegation edge MUST set AutoHopCount=1 and NEVER trip Hop-TTL circuit breaker!
	t.Run("DelegationEdgeNeverTripsHopTTL", func(t *testing.T) {
		c, r := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
			Title:             "Deep Multi-Round Watched Task",
			Goal:              "Run internal ReviewGate rounds then report to Hebi8",
			DelegatedByTaskID: hebiID,
			NotifyUpstream:    true,
		}, map[string]string{"X-Orbit-Actor-Kind": string(protocol.ActorPA)})
		if c != http.StatusCreated {
			t.Fatalf("create deep watched task = %d: %s", c, string(r))
		}
		var deepTask protocol.CreateTaskResponse
		_ = json.Unmarshal(r, &deepTask)
		dfDeep := col.waitTask(t, deepTask.Task.TaskID, 5*time.Second)

		if err := env.st.RaiseTaskAutoHopCount(ctx, deepTask.Task.TaskID, 5, "trc_deep_review"); err != nil {
			t.Fatalf("RaiseTaskAutoHopCount: %v", err)
		}
		finishAttemptWithReply(t, env, dfDeep, "prov_deep", "DEEP_MULTI_ROUND_CONVERGED", protocol.AttemptSucceeded)

		dfHebiDeep := col.waitTask(t, hebiID, 5*time.Second)
		if !strings.Contains(dfHebiDeep.Prompt, deepTask.Task.TaskID) || !strings.Contains(dfHebiDeep.Prompt, "DEEP_MULTI_ROUND_CONVERGED") {
			t.Fatalf("expected Hebi8 to wake cleanly without Hop-TTL block, got:\n%s", dfHebiDeep.Prompt)
		}
		bctx, err := env.st.GetTaskBusContext(ctx, hebiID)
		if err != nil || bctx.AutoHopCount != 1 {
			t.Fatalf("expected delegation wakeup to set Hebi8 auto_hop_count=1, got %+v err=%v", bctx, err)
		}
		var hopAlerts int
		_ = env.st.ReadDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM inbox_items WHERE task_id = ? AND inbox_id GLOB 'inb:bus:hop:*' AND state = 'open'`, hebiID).Scan(&hopAlerts)
		if hopAlerts != 0 {
			t.Fatalf("expected 0 Hop-TTL alerts on Hebi8, got %d", hopAlerts)
		}
		finishAttemptWithReply(t, env, dfHebiDeep, "prov_hebi_1", "acknowledged deep watched completion", protocol.AttemptSucceeded)
		col.assertNoTask(t, hebiID, 250*time.Millisecond)
	})

	// Subcase: Hebi8 wakeBatchThreshold=3 coalescing, 0-remaining flush, archive flush, failure fast-track, and threshold=1.
	t.Run("Hebi8WakeBatchThresholdCoalescingAndFastTrack", func(t *testing.T) {
		spawnWatched := func(title string) (string, protocol.AttemptDispatchFrame) {
			t.Helper()
			c, r := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
				Title:             title,
				Goal:              "Execute " + title,
				DelegatedByTaskID: hebiID,
				NotifyUpstream:    true,
			}, map[string]string{"X-Orbit-Actor-Kind": string(protocol.ActorPA)})
			if c != http.StatusCreated {
				t.Fatalf("create watched %s = %d: %s", title, c, string(r))
			}
			var cr protocol.CreateTaskResponse
			_ = json.Unmarshal(r, &cr)
			return cr.Task.TaskID, col.waitTask(t, cr.Task.TaskID, 5*time.Second)
		}
		spawnWatchedManual := func(title string) string {
			t.Helper()
			c, r := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
				Title:             title,
				Goal:              "Execute " + title,
				Adapter:           protocol.AdapterManual,
				DelegatedByTaskID: hebiID,
				NotifyUpstream:    true,
			}, map[string]string{"X-Orbit-Actor-Kind": string(protocol.ActorPA)})
			if c != http.StatusCreated {
				t.Fatalf("create watched manual %s = %d: %s", title, c, string(r))
			}
			var cr protocol.CreateTaskResponse
			_ = json.Unmarshal(r, &cr)
			return cr.Task.TaskID
		}
		waitInHebi8Inbox := func(taskID string) {
			t.Helper()
			waitForCondition(t, 5*time.Second, taskID+" in /api/hebi8/inbox", func() bool {
				c, r := env.doAPI(t, http.MethodGet, "/api/hebi8/inbox", nil, nil)
				if c != http.StatusOK {
					return false
				}
				var ib protocol.Hebi8InboxResponse
				if json.Unmarshal(r, &ib) != nil {
					return false
				}
				for _, it := range ib.Items {
					if it.TaskID == taskID {
						return true
					}
				}
				return false
			})
		}

		// 1) 3 concurrent --watch tasks with default threshold=3:
		//    W1 and W2 deposit state="unread" + no_wake=true + appear in /api/hebi8/inbox with ZERO Hebi8 wake;
		//    W3 wakes Hebi8 ONCE with W1+W2+W3 combined and marks all 3 read!
		w1ID, dfW1 := spawnWatched("Batch W1")
		w2ID, dfW2 := spawnWatched("Batch W2")
		w3ID, dfW3 := spawnWatched("Batch W3")

		finishAttemptWithReply(t, env, dfW1, "prov_w1", "BATCH_SUMMARY_W1", protocol.AttemptSucceeded)
		waitInHebi8Inbox(w1ID)
		waitForCondition(t, 5*time.Second, "W1 buffered unread no_wake in hebi8 mailbox", func() bool {
			peek, err := env.srv.BusBridge().PeekUnreadMessages(ctx, "task:"+hebiID, 20)
			if err != nil || len(peek.Messages) != 1 {
				return false
			}
			return strings.Contains(string(peek.Messages[0].Meta), `"no_wake":true`) &&
				strings.Contains(string(peek.Messages[0].Meta), `"delegation_batched":true`)
		})
		col.assertNoTask(t, hebiID, 350*time.Millisecond)

		finishAttemptWithReply(t, env, dfW2, "prov_w2", "BATCH_SUMMARY_W2", protocol.AttemptSucceeded)
		waitInHebi8Inbox(w2ID)
		waitForCondition(t, 5*time.Second, "W1+W2 buffered unread in hebi8 mailbox", func() bool {
			peek, err := env.srv.BusBridge().PeekUnreadMessages(ctx, "task:"+hebiID, 20)
			return err == nil && len(peek.Messages) == 2
		})
		col.assertNoTask(t, hebiID, 350*time.Millisecond)

		finishAttemptWithReply(t, env, dfW3, "prov_w3", "BATCH_SUMMARY_W3", protocol.AttemptSucceeded)
		dfHebiBatch3 := col.waitTask(t, hebiID, 6*time.Second)
		for _, want := range []string{w1ID, "BATCH_SUMMARY_W1", w2ID, "BATCH_SUMMARY_W2", w3ID, "BATCH_SUMMARY_W3"} {
			if !strings.Contains(dfHebiBatch3.Prompt, want) {
				t.Fatalf("expected combined 3-batch wake prompt to include %q, got:\n%s", want, dfHebiBatch3.Prompt)
			}
		}
		waitForCondition(t, 5*time.Second, "all 3 batched receipts marked read in hebi8 mailbox", func() bool {
			peek, err := env.srv.BusBridge().PeekUnreadMessages(ctx, "task:"+hebiID, 20)
			return err == nil && len(peek.Messages) == 0
		})
		finishAttemptWithReply(t, env, dfHebiBatch3, "prov_hebi_1", "processed 3-batch", protocol.AttemptSucceeded)
		col.assertNoTask(t, hebiID, 300*time.Millisecond)

		// 2) 2 concurrent --watch tasks (threshold=3): F1 buffers silently; F2 hits 0-remaining fallback and wakes ONCE with F1+F2!
		f1ID, dfF1 := spawnWatched("Flush F1")
		f2ID, dfF2 := spawnWatched("Flush F2")
		finishAttemptWithReply(t, env, dfF1, "prov_f1", "FLUSH_SUMMARY_F1", protocol.AttemptSucceeded)
		waitInHebi8Inbox(f1ID)
		col.assertNoTask(t, hebiID, 350*time.Millisecond)

		finishAttemptWithReply(t, env, dfF2, "prov_f2", "FLUSH_SUMMARY_F2", protocol.AttemptSucceeded)
		dfHebiFlush2 := col.waitTask(t, hebiID, 6*time.Second)
		for _, want := range []string{f1ID, "FLUSH_SUMMARY_F1", f2ID, "FLUSH_SUMMARY_F2"} {
			if !strings.Contains(dfHebiFlush2.Prompt, want) {
				t.Fatalf("expected 0-remaining fallback wake prompt to include %q, got:\n%s", want, dfHebiFlush2.Prompt)
			}
		}
		finishAttemptWithReply(t, env, dfHebiFlush2, "prov_hebi_1", "processed 2-flush", protocol.AttemptSucceeded)
		col.assertNoTask(t, hebiID, 250*time.Millisecond)

		// 3) Archive flush: A1 completes (buffered while A2 active), then uncompleted A2 is archived -> buffered A1 flushes to Hebi8!
		a1ID, dfA1 := spawnWatched("ArchiveFlush A1")
		a2ID := spawnWatchedManual("ArchiveFlush A2")
		finishAttemptWithReply(t, env, dfA1, "prov_a1", "ARCHIVE_FLUSH_A1", protocol.AttemptSucceeded)
		waitInHebi8Inbox(a1ID)
		col.assertNoTask(t, hebiID, 350*time.Millisecond)

		if c, r := env.doAPI(t, http.MethodPost, "/api/tasks/"+a2ID+"/archive", protocol.ArchiveTaskRequest{}, nil); c != http.StatusOK {
			t.Fatalf("archive A2 = %d: %s", c, string(r))
		}
		dfHebiArchFlush := col.waitTask(t, hebiID, 6*time.Second)
		if !strings.Contains(dfHebiArchFlush.Prompt, a1ID) || !strings.Contains(dfHebiArchFlush.Prompt, "ARCHIVE_FLUSH_A1") {
			t.Fatalf("expected archive flush wakeup to deliver buffered A1, got:\n%s", dfHebiArchFlush.Prompt)
		}
		finishAttemptWithReply(t, env, dfHebiArchFlush, "prov_hebi_1", "processed archive flush", protocol.AttemptSucceeded)
		col.assertNoTask(t, hebiID, 250*time.Millisecond)

		// 3b) While Hebi8 is RUNNING and 2 watched tasks finish (R1 buffered, R2 wakeable),
		//     RecoverPendingOrchestration MUST NOT inject a redundant delegation_batch_flush;
		//     after Hebi8 reads both via bus-read and ends its turn, ZERO duplicate wakeup fires!
		if c, r := env.doAPI(t, http.MethodPost, "/api/tasks/"+hebiID+"/followup", protocol.FollowupTaskRequest{
			Message: "Keep Hebi8 running while R1 and R2 finish",
			Mode:    protocol.FollowupModeQueue,
		}, nil); c != http.StatusCreated {
			t.Fatalf("start running Hebi8 turn = %d: %s", c, string(r))
		}
		dfHebiRun1 := col.waitTask(t, hebiID, 5*time.Second)
		sendAttemptRunningOnly(t, env, dfHebiRun1, 1)

		_, dfR1 := spawnWatched("RunningBatch R1")
		_, dfR2 := spawnWatched("RunningBatch R2")
		finishAttemptWithReply(t, env, dfR1, "prov_r1", "RUN_BATCH_R1", protocol.AttemptSucceeded)
		finishAttemptWithReply(t, env, dfR2, "prov_r2", "RUN_BATCH_R2", protocol.AttemptSucceeded)
		waitForCondition(t, 5*time.Second, "R1 and R2 both delivered to running Hebi8 mailbox", func() bool {
			peek, err := env.srv.BusBridge().PeekUnreadMessages(ctx, "task:"+hebiID, 20)
			return err == nil && len(peek.Messages) == 2
		})
		env.srv.RecoverPendingOrchestration(ctx)
		if peek, err := env.srv.BusBridge().PeekUnreadMessages(ctx, "task:"+hebiID, 20); err != nil || len(peek.Messages) != 2 {
			t.Fatalf("RecoverPendingOrchestration must not add synthetic flush when R2 is already wakeable, got %d err=%v", len(peek.Messages), err)
		}
		if c, r := env.doRunnerDelegate(t, "bus-read", map[string]any{
			"callerTaskId":    hebiID,
			"callerAttemptId": dfHebiRun1.AttemptID,
			"limit":           2,
		}); c != http.StatusOK {
			t.Fatalf("hebi8 bus-read(limit=2) = %d: %s", c, string(r))
		}
		finishRunningAttemptWithReply(t, env, dfHebiRun1, 2, "already read R1 and R2", protocol.AttemptSucceeded)
		col.assertNoTask(t, hebiID, 400*time.Millisecond)

		// 3c) While Hebi8 is RUNNING, S1 finishes (buffered) and S2 is archived (posting delegation_batch_flush);
		//     if Hebi8 reads S1 mid-turn via bus-read(msg_id) before ending its turn, the now-empty flush notice
		//     MUST be discarded/marked read with ZERO empty wakeup on Hebi8!
		if c, r := env.doAPI(t, http.MethodPost, "/api/tasks/"+hebiID+"/followup", protocol.FollowupTaskRequest{
			Message: "Keep Hebi8 running while S1 finishes and S2 archives",
			Mode:    protocol.FollowupModeQueue,
		}, nil); c != http.StatusCreated {
			t.Fatalf("start running Hebi8 turn 2 = %d: %s", c, string(r))
		}
		dfHebiRun2 := col.waitTask(t, hebiID, 5*time.Second)
		sendAttemptRunningOnly(t, env, dfHebiRun2, 1)

		s1ID, dfS1 := spawnWatched("StaleFlush S1")
		s2ID := spawnWatchedManual("StaleFlush S2")
		finishAttemptWithReply(t, env, dfS1, "prov_s1", "STALE_FLUSH_S1", protocol.AttemptSucceeded)
		var s1MsgID string
		waitForCondition(t, 5*time.Second, "S1 buffered in running Hebi8 mailbox", func() bool {
			peek, err := env.srv.BusBridge().PeekUnreadMessages(ctx, "task:"+hebiID, 20)
			if err != nil || len(peek.Messages) != 1 {
				return false
			}
			s1MsgID = peek.Messages[0].MsgID
			return strings.Contains(peek.Messages[0].Body, s1ID)
		})
		if c, r := env.doAPI(t, http.MethodPost, "/api/tasks/"+s2ID+"/archive", protocol.ArchiveTaskRequest{}, nil); c != http.StatusOK {
			t.Fatalf("archive S2 = %d: %s", c, string(r))
		}
		waitForCondition(t, 5*time.Second, "synthetic flush posted alongside buffered S1", func() bool {
			peek, err := env.srv.BusBridge().PeekUnreadMessages(ctx, "task:"+hebiID, 20)
			return err == nil && len(peek.Messages) == 2 &&
				(strings.Contains(string(peek.Messages[0].Meta), `"delegation_batch_flush":true`) ||
					strings.Contains(string(peek.Messages[1].Meta), `"delegation_batch_flush":true`))
		})
		// Hebi8 reads S1 directly mid-turn, leaving only the synthetic delegation_batch_flush unread.
		if c, r := env.doRunnerDelegate(t, "bus-read", map[string]any{
			"callerTaskId":    hebiID,
			"callerAttemptId": dfHebiRun2.AttemptID,
			"msg_id":          s1MsgID,
		}); c != http.StatusOK {
			t.Fatalf("hebi8 bus-read(msg_id=S1) = %d: %s", c, string(r))
		}
		finishRunningAttemptWithReply(t, env, dfHebiRun2, 2, "already read S1", protocol.AttemptSucceeded)
		col.assertNoTask(t, hebiID, 450*time.Millisecond)
		waitForCondition(t, 5*time.Second, "empty synthetic flush marked read with zero wakeup", func() bool {
			peek, err := env.srv.BusBridge().PeekUnreadMessages(ctx, "task:"+hebiID, 20)
			return err == nil && len(peek.Messages) == 0
		})

		// 3d) Orphaned unread message whose wake ticket already entered state='failed' (dead-lettered)
		//     MUST NOT prevent archiving the last watched task from flushing buffered completions!
		sockPath, _ := env.srv.BusBridge().Status(ctx)["socket_path"].(string)
		if sockPath == "" {
			t.Fatalf("missing busd socket_path in status")
		}
		busHTTP := &http.Client{
			Transport: &http.Transport{
				DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
					return (&net.Dialer{}).DialContext(ctx, "unix", sockPath)
				},
			},
		}
		callBusd := func(path string, reqBody any, out any) {
			t.Helper()
			rawReq, _ := json.Marshal(reqBody)
			resp, err := busHTTP.Post("http://busd"+path, "application/json", bytes.NewReader(rawReq))
			if err != nil {
				t.Fatalf("POST %s: %v", path, err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("POST %s status=%d", path, resp.StatusCode)
			}
			if out != nil {
				_ = json.NewDecoder(resp.Body).Decode(out)
			}
		}
		callBusd("/v1/mailboxes/upsert", map[string]any{
			"mailbox_id": "task:" + hebiID,
			"host_kind":  "orbit",
			"host_id":    "dlq-isolated-host",
		}, nil)
		var dlqSay struct {
			Message struct {
				MsgID string `json:"msg_id"`
			} `json:"message"`
			WakeTicketID string `json:"wake_ticket_id"`
		}
		callBusd("/v1/messages/say", map[string]any{
			"to_mailbox_id":   "task:" + hebiID,
			"from_mailbox_id": "user",
			"priority":        "urgent",
			"body":            "DEAD_LETTER_ORPHAN_UNREAD",
		}, &dlqSay)
		var claimed struct {
			Tickets []struct {
				TicketID string `json:"ticket_id"`
				LeaseSeq int64  `json:"lease_seq"`
			} `json:"tickets"`
		}
		callBusd("/v1/wake/claim", map[string]any{
			"host_id": "dlq-isolated-host", "lease_owner": "dlq-probe", "limit": 5, "lease_ms": 5000, "wait_ms": 200,
		}, &claimed)
		if len(claimed.Tickets) != 1 || claimed.Tickets[0].TicketID != dlqSay.WakeTicketID {
			t.Fatalf("expected leased ticket %s, got %+v", dlqSay.WakeTicketID, claimed.Tickets)
		}
		busDB, dbErr := sql.Open("sqlite3", filepath.Join(filepath.Dir(sockPath), "bus.db"))
		if dbErr != nil {
			t.Fatalf("open busd.db: %v", dbErr)
		}
		if _, err := busDB.ExecContext(ctx, `UPDATE wake_tickets SET attempts = 5 WHERE ticket_id = ?`, dlqSay.WakeTicketID); err != nil {
			_ = busDB.Close()
			t.Fatalf("advance attempts on busd.db: %v", err)
		}
		_ = busDB.Close()
		var nacked struct {
			Ticket struct {
				State string `json:"state"`
			} `json:"ticket"`
		}
		callBusd("/v1/wake/nack", map[string]any{
			"ticket_id": dlqSay.WakeTicketID, "lease_owner": "dlq-probe", "lease_seq": claimed.Tickets[0].LeaseSeq,
			"error": "simulated dlq", "retry_after_ms": 1,
		}, &nacked)
		if nacked.Ticket.State != "failed" {
			t.Fatalf("expected ticket %s to reach failed DLQ state, got %q", dlqSay.WakeTicketID, nacked.Ticket.State)
		}
		callBusd("/v1/mailboxes/upsert", map[string]any{
			"mailbox_id": "task:" + hebiID,
			"host_kind":  "orbit",
			"host_id":    "orbit-hub",
		}, nil)

		d1ID, dfD1 := spawnWatched("DLQFlush D1")
		d2ID := spawnWatchedManual("DLQFlush D2")
		finishAttemptWithReply(t, env, dfD1, "prov_d1", "DLQ_BUFFERED_D1", protocol.AttemptSucceeded)
		waitInHebi8Inbox(d1ID)
		if c, r := env.doAPI(t, http.MethodPost, "/api/tasks/"+d2ID+"/archive", protocol.ArchiveTaskRequest{}, nil); c != http.StatusOK {
			t.Fatalf("archive D2 = %d: %s", c, string(r))
		}
		dfHebiDLQFlush := col.waitTask(t, hebiID, 6*time.Second)
		if !strings.Contains(dfHebiDLQFlush.Prompt, d1ID) || !strings.Contains(dfHebiDLQFlush.Prompt, "DLQ_BUFFERED_D1") {
			t.Fatalf("expected archive flush to wake Hebi8 with D1 despite dead-lettered unread message, got:\n%s", dfHebiDLQFlush.Prompt)
		}
		_, _ = env.srv.BusBridge().AckMessages(ctx, "task:"+hebiID, []string{dlqSay.Message.MsgID}, nil)
		finishAttemptWithReply(t, env, dfHebiDLQFlush, "prov_hebi_1", "processed dlq archive flush", protocol.AttemptSucceeded)
		col.assertNoTask(t, hebiID, 250*time.Millisecond)

		// 4) Exception Fast-Track: failed watched task wakes Hebi8 IMMEDIATELY even while sibling is still running!
		e1ID, dfE1 := spawnWatched("FailFast E1")
		e2ID, dfE2 := spawnWatched("FailFast E2")
		finishAttemptWithReply(t, env, dfE1, "prov_e1", "FAST_TRACK_FAILURE_E1", protocol.AttemptFailed)
		dfHebiFail := col.waitTask(t, hebiID, 6*time.Second)
		if !strings.Contains(dfHebiFail.Prompt, e1ID) || !strings.Contains(dfHebiFail.Prompt, "URGENT") {
			t.Fatalf("expected failed watched task %s to fast-track urgent wakeup immediately, got:\n%s", e1ID, dfHebiFail.Prompt)
		}
		finishAttemptWithReply(t, env, dfHebiFail, "prov_hebi_1", "handled failure", protocol.AttemptSucceeded)
		finishAttemptWithReply(t, env, dfE2, "prov_e2", "SIBLING_E2_DONE", protocol.AttemptSucceeded)
		dfHebiE2 := col.waitTask(t, hebiID, 6*time.Second)
		if !strings.Contains(dfHebiE2.Prompt, e2ID) {
			t.Fatalf("expected remaining E2 to wake Hebi8, got:\n%s", dfHebiE2.Prompt)
		}
		finishAttemptWithReply(t, env, dfHebiE2, "prov_hebi_1", "handled E2", protocol.AttemptSucceeded)

		// 5) wakeBatchThreshold=1 wakes immediately on every normal completion even while sibling runs!
		one := 1
		if c, r := env.doAPI(t, http.MethodPatch, "/api/settings/companion", protocol.UpdateCompanionSettingsRequest{
			WakeBatchThreshold: &one,
		}, nil); c != http.StatusOK {
			t.Fatalf("PATCH wakeBatchThreshold=1 = %d: %s", c, string(r))
		}
		i1ID, dfI1 := spawnWatched("Immediate I1")
		i2ID, dfI2 := spawnWatched("Immediate I2")
		finishAttemptWithReply(t, env, dfI1, "prov_i1", "IMMEDIATE_I1_DONE", protocol.AttemptSucceeded)
		dfHebiI1 := col.waitTask(t, hebiID, 6*time.Second)
		if !strings.Contains(dfHebiI1.Prompt, i1ID) || !strings.Contains(dfHebiI1.Prompt, "IMMEDIATE_I1_DONE") {
			t.Fatalf("expected threshold=1 to wake immediately for I1, got:\n%s", dfHebiI1.Prompt)
		}
		finishAttemptWithReply(t, env, dfHebiI1, "prov_hebi_1", "handled I1", protocol.AttemptSucceeded)
		finishAttemptWithReply(t, env, dfI2, "prov_i2", "IMMEDIATE_I2_DONE", protocol.AttemptSucceeded)
		dfHebiI2 := col.waitTask(t, hebiID, 6*time.Second)
		if !strings.Contains(dfHebiI2.Prompt, i2ID) {
			t.Fatalf("expected threshold=1 to wake immediately for I2, got:\n%s", dfHebiI2.Prompt)
		}
		finishAttemptWithReply(t, env, dfHebiI2, "prov_hebi_1", "handled I2", protocol.AttemptSucceeded)
	})
}
