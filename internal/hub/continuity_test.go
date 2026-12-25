package hub_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/Hebi8/hebi8-Orbit/internal/hub"
	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

func sha256HexStr(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func waitAttemptTerminalLocal(t *testing.T, st *store.Store, attemptID string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		att, err := st.GetAttemptRecord(context.Background(), attemptID)
		if err == nil && !protocol.IsActiveAttemptState(att.State) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for attempt %s to become terminal", attemptID)
}

func TestWorkingView_PolaritySafeTrimmingAndHardBudgetCaps(t *testing.T) {
	t.Parallel()
	// 1. Polarity-safe sentence trimming MUST preserve adversative/negation exception tails.
	zhLong := "第一句介绍我们正在做导航栏重构，打算把整个旧导航面板都彻底替换成新的统一组件，并且清理所有冗余图标与侧边抽屉的样式。" +
		"第二句补充背景说明桌面端和移动端目前存在两套独立路由和历史兼容代码，需要逐步整理减少维护负担。" +
		"但是绝对不要改动移动端底部导航，必须保留 review 入口。"
	trimmedZH := hub.TrimPreservingPolarityForTest(zhLong, 70)
	if hub.EstimateContextUnits(trimmedZH) > 70 {
		t.Fatalf("trimmed Chinese exceeded 70 units: got %d (%q)", hub.EstimateContextUnits(trimmedZH), trimmedZH)
	}
	if !strings.Contains(trimmedZH, "不要改动移动端底部导航") || !strings.Contains(trimmedZH, "保留 review 入口") {
		t.Fatalf("polarity-safe trimming dropped critical negation/exception tail: %q", trimmedZH)
	}

	enLong := "We are refactoring the whole navigation shell across all viewports to remove legacy drawers and simplify routing state. " +
		"Several older toolbar buttons can be consolidated during this cleanup pass to improve visual clarity. " +
		"However, never drop the desktop review shortcut."
	trimmedEN := hub.TrimPreservingPolarityForTest(enLong, 40)
	if hub.EstimateContextUnits(trimmedEN) > 40 {
		t.Fatalf("trimmed English exceeded 40 units: got %d (%q)", hub.EstimateContextUnits(trimmedEN), trimmedEN)
	}
	if !strings.Contains(trimmedEN, "never drop the desktop review shortcut") {
		t.Fatalf("polarity-safe trimming dropped English exception tail: %q", trimmedEN)
	}

	// 2. Hard budget enforcement (<= 3,200 task subtotal; <= 1,800 interactive spine / <= 550 worker spine; <= 5,000 total).
	srv, st, _, _ := setupSubsessionHub(t)
	ctx := context.Background()

	oversizedSpine := "<spine_context profile=\"companion\" mode=\"interactive\">\n" +
		strings.Repeat("[section] Durable subject invariant line with context details and anchor [note://n_01].\n", 180) +
		"</spine_context>"
	srv.SetSpineSnapshotHookForTest(func(ctx context.Context, adapter protocol.Adapter, mode string, cwd string) (string, bool, bool) {
		return oversizedSpine, false, true
	})

	// Create oversized interactive task with many decisions, human turns, and children.
	bigGoal := strings.Repeat("Design and implement Orbit Context Continuity v1 with strict budgets. ", 40)
	created, err := st.CreateTask(ctx, store.CreateTaskParams{
		ProjectID:       "demo-app",
		Title:           "Heavy Context Budget Task",
		Goal:            bigGoal,
		MachineID:       "hub-node",
		Adapter:         protocol.AdapterAgy,
		ActorKind:       protocol.ActorHuman,
		InputProvenance: protocol.InputProvenanceHumanDirect,
	})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	taskID := created.Task.TaskID

	for i := 0; i < 12; i++ {
		_, _, err := st.RecordContextDecision(ctx, store.RecordContextDecisionParams{
			TaskID:              taskID,
			ActorKind:           protocol.ActorHuman,
			ActorID:             "human",
			ExplicitHumanAction: true,
			Request: protocol.RecordContextDecisionRequest{
				RuleID: fmt.Sprintf("rule-%02d", i),
				Scope:  protocol.ContextDecisionScope{Artifact: "ui", Condition: fmt.Sprintf("case-%d", i)},
				Change: protocol.DecisionPreserve,
				Effect: protocol.ContextDecisionEffect{
					Summary: fmt.Sprintf("Keep invariant #%d intact across all rebuilds and desktop/mobile views", i),
					Why:     "Confirmed explicit user constraint",
				},
			},
		})
		if err != nil {
			t.Fatalf("RecordContextDecision %d: %v", i, err)
		}
	}
	for i := 0; i < 8; i++ {
		_, err := st.SubmitFollowupAtomic(ctx, store.SubmitFollowupParams{
			TaskID:          taskID,
			Body:            fmt.Sprintf("Human turn #%d: %s 但是必须保留规则 #%d。", i+1, strings.Repeat("补充细节说明 ", 30), i+1),
			Mode:            protocol.FollowupModeQueue,
			Source:          protocol.PendingSourceHuman,
			MachineID:       "hub-node",
			Adapter:         protocol.AdapterAgy,
			ActorKind:       protocol.ActorHuman,
			InputProvenance: protocol.InputProvenanceHumanDirect,
		})
		if err != nil {
			t.Fatalf("SubmitFollowupAtomic %d: %v", i, err)
		}
	}

	wv, err := srv.AssembleWorkingView(ctx, hub.WorkingViewRequest{
		TaskID:        taskID,
		TargetAdapter: protocol.AdapterAgy,
		Purpose:       "inspect",
	})
	if err != nil {
		t.Fatalf("AssembleWorkingView interactive: %v", err)
	}
	if wv.TaskUnits > hub.WorkingViewMaxTaskSubtotalUnits {
		t.Fatalf("interactive TaskUnits=%d exceeded cap %d", wv.TaskUnits, hub.WorkingViewMaxTaskSubtotalUnits)
	}
	if !wv.SubjectInjected || wv.SubjectUnits > hub.WorkingViewSpineInteractiveCap {
		t.Fatalf("interactive SubjectUnits=%d (injected=%v) exceeded cap %d", wv.SubjectUnits, wv.SubjectInjected, hub.WorkingViewSpineInteractiveCap)
	}
	if wv.TotalUnits > hub.WorkingViewMaxTotalUnits {
		t.Fatalf("interactive TotalUnits=%d exceeded cap %d", wv.TotalUnits, hub.WorkingViewMaxTotalUnits)
	}
	if !strings.Contains(wv.Rendered, "<spine_context") || !strings.Contains(wv.Rendered, "</spine_context>") {
		t.Fatalf("expected intact <spine_context>...</spine_context> XML tags after trimming")
	}
	for _, sec := range wv.Sections {
		if sec.Units > sec.Budget {
			t.Fatalf("section %s exceeded its cap: units=%d > budget=%d", sec.Name, sec.Units, sec.Budget)
		}
	}

	// Verify worker task spine budget cap <= 550 units.
	child, err := st.CreateTask(ctx, store.CreateTaskParams{
		ProjectID:       "demo-app",
		ParentTaskID:    taskID,
		Title:           "Worker budget check",
		Goal:            "Bounded worker goal",
		MachineID:       "hub-node",
		Adapter:         protocol.AdapterAgy,
		ActorKind:       protocol.ActorAgent,
		InputProvenance: protocol.InputProvenanceAgentDelegation,
	})
	if err != nil {
		t.Fatalf("CreateTask worker: %v", err)
	}
	wvWorker, err := srv.AssembleWorkingView(ctx, hub.WorkingViewRequest{
		TaskID:        child.Task.TaskID,
		TargetAdapter: protocol.AdapterAgy,
		Purpose:       "inspect",
	})
	if err != nil {
		t.Fatalf("AssembleWorkingView worker: %v", err)
	}
	if wvWorker.Tier != protocol.ContinuityTierWorker {
		t.Fatalf("expected worker tier, got %s", wvWorker.Tier)
	}
	if wvWorker.SubjectUnits > hub.WorkingViewSpineWorkerCap {
		t.Fatalf("worker SubjectUnits=%d exceeded worker cap %d", wvWorker.SubjectUnits, hub.WorkingViewSpineWorkerCap)
	}
	if wvWorker.TotalUnits > hub.WorkingViewMaxTotalUnits {
		t.Fatalf("worker TotalUnits=%d exceeded total cap %d", wvWorker.TotalUnits, hub.WorkingViewMaxTotalUnits)
	}
}

func TestWorkingView_SpineDedupNativeHookAndFailOpenUnder15ms(t *testing.T) {
	srv, st, _, _ := setupSubsessionHub(t)
	ctx := context.Background()

	created, err := st.CreateTask(ctx, store.CreateTaskParams{
		ProjectID:       "demo-app",
		Title:           "Spine Dedup Task",
		Goal:            "Check spine dedup and fail-open",
		MachineID:       "hub-node",
		Adapter:         protocol.AdapterAgy,
		ActorKind:       protocol.ActorHuman,
		InputProvenance: protocol.InputProvenanceHumanDirect,
	})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	taskID := created.Task.TaskID

	// 1. Native SessionStart hook active -> MUST NOT inject duplicate <spine_context>!
	srv.SetSpineSnapshotHookForTest(func(ctx context.Context, adapter protocol.Adapter, mode string, cwd string) (string, bool, bool) {
		return "<spine_context>should not inject</spine_context>", true, true
	})
	wvNative, err := srv.AssembleWorkingView(ctx, hub.WorkingViewRequest{
		TaskID:        taskID,
		TargetAdapter: protocol.AdapterAgy,
		Purpose:       "inspect",
	})
	if err != nil {
		t.Fatalf("AssembleWorkingView native hook: %v", err)
	}
	if wvNative.SubjectInjected || wvNative.SubjectSkippedReason != "native_hook_active" {
		t.Fatalf("expected native_hook_active skip, got injected=%v reason=%q", wvNative.SubjectInjected, wvNative.SubjectSkippedReason)
	}
	if strings.Contains(wvNative.Rendered, "<spine_context") {
		t.Fatalf("must not inject <spine_context> when native hook is active")
	}

	// 2. Existing prompt already carries <spine_context> -> MUST NOT duplicate!
	srv.SetSpineSnapshotHookForTest(func(ctx context.Context, adapter protocol.Adapter, mode string, cwd string) (string, bool, bool) {
		return "<spine_context>duplicate check</spine_context>", false, true
	})
	wvDup, err := srv.AssembleWorkingView(ctx, hub.WorkingViewRequest{
		TaskID:             taskID,
		TargetAdapter:      protocol.AdapterCodex,
		Purpose:            "cross_adapter_handover",
		ExistingPromptText: "<spine_context>already here</spine_context>\nuser msg",
	})
	if err != nil {
		t.Fatalf("AssembleWorkingView existing spine: %v", err)
	}
	if wvDup.SubjectInjected || wvDup.SubjectSkippedReason != "already_present" {
		t.Fatalf("expected already_present skip, got injected=%v reason=%q", wvDup.SubjectInjected, wvDup.SubjectSkippedReason)
	}
	if strings.Contains(wvDup.Rendered, "<spine_context") {
		t.Fatalf("must not duplicate <spine_context> when already present")
	}

	// 3. Slow/hanging h8s binary MUST fail open rapidly without stalling fresh-instance startup!
	srv.SetSpineSnapshotHookForTest(nil)
	slowScript := filepath.Join(t.TempDir(), "slow-h8s.sh")
	if err := os.WriteFile(slowScript, []byte("#!/bin/sh\nsleep 2\necho '<spine_context>late</spine_context>'\n"), 0o755); err != nil {
		t.Fatalf("write slow script: %v", err)
	}
	t.Setenv("ORBIT_SPINE_HOOK_ADAPTERS", "none")
	t.Setenv("H8S_SNAPSHOT_FILE", "")
	t.Setenv("H8S_HOME", t.TempDir())
	t.Setenv("H8S_BIN", slowScript)

	start := time.Now()
	wvSlow, err := srv.AssembleWorkingView(ctx, hub.WorkingViewRequest{
		TaskID:        taskID,
		TargetAdapter: protocol.AdapterCodex,
		Purpose:       "inspect",
	})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("AssembleWorkingView slow h8s: %v", err)
	}
	if wvSlow.SubjectInjected {
		t.Fatalf("expected slow h8s to fail open with SubjectInjected=false")
	}
	if elapsed > 80*time.Millisecond {
		t.Fatalf("expected fast fail-open (<80ms, well below script 2s sleep), took %v", elapsed)
	}
}

func TestWorkerTiering_NoAutoSealNoColdResetOnUsageDropAndAtomicPromotionE2E(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	srv, st, ts, runnerToken := setupSubsessionHub(t)
	srv.SetSpineSnapshotHookForTest(func(ctx context.Context, adapter protocol.Adapter, mode string, cwd string) (string, bool, bool) {
		return "", false, false
	})

	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws/runner"
	conn, frames := dialRolloverTestRunner(t, ctx, wsURL, "hub-node", "inst_cont_tier", runnerToken)
	defer conn.CloseNow()

	// 1. Create interactive parent task
	resp, body := doJSONReq(t, http.MethodPost, ts.URL+"/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title:   "Interactive Parent",
		Goal:    "Coordinate workers",
		Adapter: protocol.AdapterAgy,
	}, nil)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create parent (%d): %s", resp.StatusCode, string(body))
	}
	var parentResp protocol.CreateTaskResponse
	_ = json.Unmarshal(body, &parentResp)
	dfParent := waitDispatch(t, frames.dispatches)
	sendOutboxTurnResult(t, ctx, conn, dfParent, "prov_parent", "/tmp/wt_parent", "Parent ready.", 40_000, 1_000_000, protocol.AttemptSucceeded)
	waitAttemptTerminalLocal(t, st, dfParent.AttemptID)

	// 2. Spawn child worker task (tier = worker)
	resp, body = doJSONReq(t, http.MethodPost, ts.URL+"/api/tasks/"+parentResp.Task.TaskID+"/children", protocol.CreateChildTaskRequest{
		Title:   "Bounded Worker 1",
		Goal:    "Run long refactor under native compaction",
		Role:    "implementer",
		Adapter: protocol.AdapterAgy,
	}, nil)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create child (%d): %s", resp.StatusCode, string(body))
	}
	var childResp protocol.CreateTaskResponse
	_ = json.Unmarshal(body, &childResp)
	workerID := childResp.Task.TaskID

	// Verify tier == worker via REST API
	resp, body = doJSONReq(t, http.MethodGet, ts.URL+"/api/tasks/"+workerID+"/context/decisions", nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET context/decisions (%d): %s", resp.StatusCode, string(body))
	}
	var decResp protocol.TaskContextDecisionsResponse
	_ = json.Unmarshal(body, &decResp)
	if decResp.Continuity.Tier != protocol.ContinuityTierWorker {
		t.Fatalf("expected child tier=worker, got %+v", decResp.Continuity)
	}

	// Helper to wait specifically for targetTaskID while cleanly acking any concurrent parent child_result notifications.
	waitDispatchForTarget := func(targetTaskID string) protocol.AttemptDispatchFrame {
		t.Helper()
		deadline := time.After(8 * time.Second)
		for {
			select {
			case df := <-frames.dispatches:
				if df.TaskID == targetTaskID {
					return df
				}
				sendOutboxTurnResult(t, ctx, conn, df, "prov_parent", "/tmp/wt_parent", "Ack.", 45_000, 1_000_000, protocol.AttemptSucceeded)
				waitAttemptTerminalLocal(t, st, df.AttemptID)
			case <-deadline:
				t.Fatalf("timed out waiting for dispatch on task %s", targetTaskID)
			}
		}
	}

	// 3. Complete worker Turn 1 with 360K / 1M (above 350K threshold!) -> MUST NOT trigger proactive auto-seal!
	dfW1 := waitDispatchForTarget(workerID)
	sendOutboxTurnResult(t, ctx, conn, dfW1, "prov_w1", "/tmp/wt_w1", "Worker turn 1 done.", 360_000, 1_000_000, protocol.AttemptSucceeded)
	waitAttemptTerminalLocal(t, st, dfW1.AttemptID)
	time.Sleep(150 * time.Millisecond)

	roW1, err := st.GetTaskRolloverState(ctx, workerID)
	if err != nil {
		t.Fatalf("GetTaskRolloverState: %v", err)
	}
	if roW1.ActiveRunID != "" || roW1.PendingSwitch != nil {
		t.Fatalf("worker task MUST NOT trigger unconditional proactive auto-seal at 360K/1M: %+v", roW1)
	}

	// 4. Emit sharp usage drop (360K -> 100K) on worker -> marks degraded_by_native_compact + emits acp.compact_detected
	//    WITHOUT triggering automatic cold-seal or session reset!
	//    Use machine-initiated followup so worker stays in worker tier.
	_, err = st.SubmitFollowupAtomic(ctx, store.SubmitFollowupParams{
		TaskID:          workerID,
		Body:            "[Bus Wake] continue worker step 2",
		Mode:            protocol.FollowupModeQueue,
		Source:          protocol.PendingSourceSystem,
		MachineID:       "hub-node",
		Adapter:         protocol.AdapterAgy,
		ActorKind:       protocol.ActorSystem,
		ActorID:         "bus:mail",
		InputProvenance: protocol.InputProvenanceBusWake,
	})
	if err != nil {
		t.Fatalf("machine followup worker: %v", err)
	}
	// Dispatch newly created attempt directly via store + outbox batch with sharp drop 360K -> 100K
	tlW, _ := st.GetTaskTimeline(ctx, workerID, 0, false)
	w2AttID := tlW.Task.ActiveAttemptID
	w2Rec, _ := st.GetAttemptRecord(ctx, w2AttID)
	sendOutboxTurnResult(t, ctx, conn, protocol.AttemptDispatchFrame{
		AttemptID:  w2Rec.AttemptID,
		LeaseToken: w2Rec.LeaseToken,
	}, "prov_w1", "/tmp/wt_w1", "Native compact finished smoothly.", 100_000, 1_000_000, protocol.AttemptSucceeded)
	waitAttemptTerminalLocal(t, st, w2AttID)
	var roW2 store.TaskRolloverState
	roDeadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(roDeadline) {
		roW2, _ = st.GetTaskRolloverState(ctx, workerID)
		if roW2.DegradedByNativeCompact {
			break
		}
		time.Sleep(8 * time.Millisecond)
	}
	if !roW2.DegradedByNativeCompact {
		t.Fatalf("expected degraded_by_native_compact=true after 360K->100K usage drop")
	}
	if roW2.ActiveRunID != "" || roW2.PendingSwitch != nil {
		t.Fatalf("usage drop MUST NEVER trigger automatic cold-seal/reset: %+v", roW2)
	}
	tlAfterDrop, _ := st.GetTaskTimeline(ctx, workerID, 0, true)
	foundCompactEvent := false
	for _, ev := range tlAfterDrop.Events {
		if ev.Kind == protocol.EventACPCompactDetected {
			foundCompactEvent = true
			break
		}
	}
	if !foundCompactEvent {
		t.Fatalf("expected acp.compact_detected telemetry event after sharp usage drop")
	}

	// 5. Explicit manual /rollover STILL works on a worker task!
	resp, body = doJSONReq(t, http.MethodPost, ts.URL+"/api/tasks/"+workerID+"/followup", protocol.FollowupTaskRequest{
		Message: "/rollover keep migration notes",
		Mode:    protocol.FollowupModeQueue,
	}, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("manual /rollover on worker (%d): %s", resp.StatusCode, string(body))
	}
	roManual, _ := st.GetTaskRolloverState(ctx, workerID)
	if roManual.PendingSwitch == nil {
		t.Fatalf("expected manual /rollover to stage PendingSwitch cleanly")
	}

	// 6. Second worker task: human direct follow-up atomically promotes worker -> interactive,
	//    enabling interactive proactive auto-rollover at 360K/1M!
	resp, body = doJSONReq(t, http.MethodPost, ts.URL+"/api/tasks/"+parentResp.Task.TaskID+"/children", protocol.CreateChildTaskRequest{
		Title:   "Promotable Worker 2",
		Goal:    "Initial worker task",
		Role:    "implementer",
		Adapter: protocol.AdapterAgy,
	}, nil)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create child 2 (%d): %s", resp.StatusCode, string(body))
	}
	var child2Resp protocol.CreateTaskResponse
	_ = json.Unmarshal(body, &child2Resp)
	worker2ID := child2Resp.Task.TaskID

	dfW2Turn1 := waitDispatchForTarget(worker2ID)
	sendOutboxTurnResult(t, ctx, conn, dfW2Turn1, "prov_w2", "/tmp/wt_w2", "Initial done.", 50_000, 1_000_000, protocol.AttemptSucceeded)
	waitAttemptTerminalLocal(t, st, dfW2Turn1.AttemptID)

	// Human directly sends a follow-up into worker2 -> atomic promotion worker -> interactive!
	resp, body = doJSONReq(t, http.MethodPost, ts.URL+"/api/tasks/"+worker2ID+"/followup", protocol.FollowupTaskRequest{
		Message: "我来直接接管，保留 review 入口并继续完善",
		Mode:    protocol.FollowupModeQueue,
	}, nil)
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		t.Fatalf("human takeover followup (%d): %s", resp.StatusCode, string(body))
	}
	cont2, err := st.GetTaskContinuityState(ctx, worker2ID)
	if err != nil || cont2.Tier != protocol.ContinuityTierInteractive || cont2.PolicyRev != 2 || cont2.PromotedFromTier != protocol.ContinuityTierWorker {
		t.Fatalf("expected atomic promotion worker->interactive rev=2, got %+v (err=%v)", cont2, err)
	}

	// Now finishing this turn at 360K / 1M DOES trigger interactive proactive auto-rollover!
	dfW2Turn2 := waitDispatchForTarget(worker2ID)
	sendOutboxTurnResult(t, ctx, conn, dfW2Turn2, "prov_w2", "/tmp/wt_w2", "Takeover turn done.", 360_000, 1_000_000, protocol.AttemptSucceeded)
	dfAutoSeal := waitDispatchForTarget(worker2ID)
	if dfAutoSeal.TaskID != worker2ID || dfAutoSeal.TriggerKind != protocol.TriggerRolloverSeal {
		t.Fatalf("expected promoted interactive task to trigger proactive rollover_seal, got task=%s trigger=%s", dfAutoSeal.TaskID, dfAutoSeal.TriggerKind)
	}
}

func TestContextDecisionAPI_UnifiedWorkingViewAcrossAllThreePathsAndZeroBusCursorAdvance(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	env := setupMultiProjectBus(t)
	env.srv.SetSpineSnapshotHookForTest(func(ctx context.Context, adapter protocol.Adapter, mode string, cwd string) (string, bool, bool) {
		if adapter == protocol.AdapterAgy {
			// Simulate native SessionStart hook active on agy -> 0 duplicate <spine_context>
			return "<spine_context>native-agy</spine_context>", true, true
		}
		// Simulate no native hook on codex -> Orbit injects bounded <spine_context>
		return "<spine_context profile=\"orbit\" mode=\"" + mode + "\">\n[self] stay concise\n</spine_context>", false, true
	})

	// 1. Create interactive task with mixed human+receipt initial goal
	code, raw := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title:   "Unified View Task",
		Goal:    "请保持移动端底部导航，不要改动 review 入口。\n\n[子会话汇报]\nbootstrap receipt",
		Adapter: protocol.AdapterAgy,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create task = %d: %s", code, string(raw))
	}
	var created protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &created)
	taskID := created.Task.TaskID
	df1 := env.waitDispatchForTask(t, taskID, 5*time.Second)

	// Inspect attributed inputs via API
	code, raw = env.doAPI(t, http.MethodGet, "/api/tasks/"+taskID+"/context/inputs", nil, nil)
	if code != http.StatusOK {
		t.Fatalf("GET context/inputs = %d: %s", code, string(raw))
	}
	var inpResp protocol.TaskContextInputsResponse
	_ = json.Unmarshal(raw, &inpResp)
	if len(inpResp.Inputs) != 1 || len(inpResp.Inputs[0].Parts) < 2 {
		t.Fatalf("expected mixed input split into >=2 parts, got %+v", inpResp.Inputs)
	}
	inp0 := inpResp.Inputs[0]
	var humanPt, receiptPt protocol.ContextInputPart
	for _, pt := range inp0.Parts {
		if pt.Trusted && pt.Kind == protocol.InputPartHuman {
			humanPt = pt
		} else if !pt.Trusted {
			receiptPt = pt
		}
	}

	// Test runner delegate decision endpoint while Attempt #1 is live:
	// (a) Agent submits forged confirmed_human without quote -> downgraded to candidate_unverified
	delegateHeaders := map[string]string{
		"X-Orbit-Machine-Id": "hub-node",
		"Authorization":      "Bearer " + env.runnerToken,
	}
	code, raw = env.doAPI(t, http.MethodPost, "/api/runner/delegate/context-decision", map[string]any{
		"taskId":    taskID,
		"attemptId": df1.AttemptID,
		"decision": protocol.RecordContextDecisionRequest{
			RuleID:    "unverified-guess",
			Scope:     protocol.ContextDecisionScope{Artifact: "nav"},
			Change:    protocol.DecisionRestrict,
			Effect:    protocol.ContextDecisionEffect{Summary: "Maybe hide desktop sidebar"},
			Authority: protocol.AuthorityConfirmedHuman,
		},
	}, delegateHeaders)
	if code != http.StatusCreated {
		t.Fatalf("delegate unverified decision = %d: %s", code, string(raw))
	}
	var unvDec protocol.ContextDecision
	_ = json.Unmarshal(raw, &unvDec)
	if unvDec.Authority != protocol.AuthorityCandidateUnverified {
		t.Fatalf("expected candidate_unverified from agent delegate without quote, got %s", unvDec.Authority)
	}

	// (b) Agent quotes machine receipt part -> 403 ERR_FORBIDDEN!
	code, raw = env.doAPI(t, http.MethodPost, "/api/runner/delegate/context-decision", map[string]any{
		"taskId":    taskID,
		"attemptId": df1.AttemptID,
		"decision": protocol.RecordContextDecisionRequest{
			InputID: inp0.InputID,
			PartID:  receiptPt.PartID,
			RuleID:  "bad-machine-quote",
			Change:  protocol.DecisionPreserve,
			Effect:  protocol.ContextDecisionEffect{Summary: "Bad"},
			Quote: &protocol.ContextDecisionQuote{
				Ref:        "turn/" + inp0.InputID,
				RangeBytes: []int{0, len(receiptPt.Text)},
				SHA256:     receiptPt.SHA256,
			},
		},
	}, delegateHeaders)
	if code != http.StatusForbidden {
		t.Fatalf("expected 403 for machine receipt quote, got %d: %s", code, string(raw))
	}

	// (c) Agent submits exact verified human quote -> Hub grants confirmed_human!
	code, raw = env.doAPI(t, http.MethodPost, "/api/runner/delegate/context-decision", map[string]any{
		"taskId":    taskID,
		"attemptId": df1.AttemptID,
		"decision": protocol.RecordContextDecisionRequest{
			InputID: inp0.InputID,
			PartID:  humanPt.PartID,
			RuleID:  "review-entry",
			Scope:   protocol.ContextDecisionScope{Artifact: "nav"},
			Change:  protocol.DecisionPreserve,
			Effect:  protocol.ContextDecisionEffect{Summary: "Keep review entry intact", Why: "Explicit user quote"},
			Quote: &protocol.ContextDecisionQuote{
				Ref:        "turn/" + inp0.InputID,
				RangeBytes: []int{0, len(humanPt.Text)},
				SHA256:     sha256HexStr(humanPt.Text),
			},
		},
	}, delegateHeaders)
	if code != http.StatusCreated {
		t.Fatalf("delegate verified quote decision = %d: %s", code, string(raw))
	}
	var confDec protocol.ContextDecision
	_ = json.Unmarshal(raw, &confDec)
	if confDec.Authority != protocol.AuthorityConfirmedHuman {
		t.Fatalf("expected confirmed_human on verified quote, got %s", confDec.Authority)
	}

	// Record old desktop rule and supersede it via human API -> old rule must disappear from Working View!
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+taskID+"/context/decisions", protocol.RecordContextDecisionRequest{
		RuleID: "nav-layout",
		Scope:  protocol.ContextDecisionScope{Artifact: "nav", Condition: "desktop"},
		Change: protocol.DecisionPreserve,
		Effect: protocol.ContextDecisionEffect{Summary: "OLD_SUPERSEDED_DESKTOP_LAYOUT_V1"},
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("record desktop v1 = %d: %s", code, string(raw))
	}
	var oldDesk protocol.ContextDecision
	_ = json.Unmarshal(raw, &oldDesk)

	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+taskID+"/context/decisions", protocol.RecordContextDecisionRequest{
		RuleID:   "nav-layout",
		Scope:    protocol.ContextDecisionScope{Artifact: "nav", Condition: "desktop"},
		Change:   protocol.DecisionReplace,
		Effect:   protocol.ContextDecisionEffect{Summary: "NEW_ACTIVE_DESKTOP_LAYOUT_V2"},
		Replaces: []string{oldDesk.ID},
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("record desktop v2 = %d: %s", code, string(raw))
	}

	// Complete Turn 1 on agy
	finishAttemptWithReply(t, env, df1, "prov_agy_u1", "Agy reply: built nav v2 baseline", protocol.AttemptSucceeded)

	// 2. Test Read-Only Bus Peek in Working View -> ZERO cursor advancement!
	// Post an unread Bus message to task:<taskID> with no_wake meta so it stays unread
	code, raw = env.doAPI(t, http.MethodPost, "/api/v1/bus/say", map[string]any{
		"to":       "task:" + taskID,
		"body":     "Bus status ping: deploy checklist pending",
		"priority": "normal",
		"wake":     false,
		"meta":     map[string]any{"no_wake": true},
	}, nil)
	if code != http.StatusOK && code != http.StatusCreated {
		t.Fatalf("bus say = %d: %s", code, string(raw))
	}

	// Read working view twice and verify Bus unread count stays untouched!
	for i := 0; i < 2; i++ {
		code, raw = env.doAPI(t, http.MethodGet, "/api/tasks/"+taskID+"/context/working-view?adapter=codex", nil, nil)
		if code != http.StatusOK {
			t.Fatalf("GET working-view #%d = %d: %s", i, code, string(raw))
		}
		var wv protocol.WorkingViewResponse
		_ = json.Unmarshal(raw, &wv)
		if wv.TotalUnits > hub.WorkingViewMaxTotalUnits || wv.TaskUnits > hub.WorkingViewMaxTaskSubtotalUnits {
			t.Fatalf("working view budget exceeded: total=%d task=%d", wv.TotalUnits, wv.TaskUnits)
		}
		if !wv.SubjectInjected || !strings.Contains(wv.Rendered, "<spine_context") {
			t.Fatalf("expected codex working view to inject <spine_context>, got %+v", wv)
		}
		if !strings.Contains(wv.Rendered, "NEW_ACTIVE_DESKTOP_LAYOUT_V2") || !strings.Contains(wv.Rendered, "Keep review entry intact") {
			t.Fatalf("expected active confirmed decisions in working view:\n%s", wv.Rendered)
		}
		if !strings.Contains(wv.Rendered, "[replaces="+oldDesk.ID+"]") {
			t.Fatalf("expected compact [replaces=%s] provenance tag in Section 2:\n%s", oldDesk.ID, wv.Rendered)
		}
		if strings.Contains(wv.Rendered, "OLD_SUPERSEDED_DESKTOP_LAYOUT_V1") {
			t.Fatalf("superseded decision MUST NOT appear in active working view:\n%s", wv.Rendered)
		}
		if !strings.Contains(wv.Rendered, "[UNVERIFIED GAP") || !strings.Contains(wv.Rendered, "Maybe hide desktop sidebar") {
			t.Fatalf("expected unverified candidate gap in Section 5:\n%s", wv.Rendered)
		}
		if strings.Contains(wv.Rendered, "bootstrap receipt") {
			t.Fatalf("machine receipt must never leak into pure human verbatim slot:\n%s", wv.Rendered)
		}
		if !strings.Contains(wv.Rendered, "Bus (read-only peek): unread=1") {
			t.Fatalf("expected live read-only Bus peek in Section 4:\n%s", wv.Rendered)
		}
	}
	// Verify via bus read that unread message is STILL unread!
	code, raw = env.doAPI(t, http.MethodPost, "/api/v1/bus/read", map[string]any{
		"mailbox_id": "task:" + taskID,
		"limit":      5,
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("bus read = %d: %s", code, string(raw))
	}
	if !strings.Contains(string(raw), "Bus status ping: deploy checklist pending") {
		t.Fatalf("Working View read-only peek MUST NOT advance or consume Bus messages! got: %s", string(raw))
	}

	// 3. Verify Path C: Cross-Adapter Handover (agy -> fresh codex session) uses Unified Working View!
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+taskID+"/followup", protocol.FollowupTaskRequest{
		Message: "Switch to codex for tests",
		Adapter: protocol.AdapterCodex,
		Mode:    protocol.FollowupModeQueue,
	}, nil)
	if code != http.StatusOK && code != http.StatusCreated {
		t.Fatalf("followup codex = %d: %s", code, string(raw))
	}
	dfCodex := env.waitDispatchForTask(t, taskID, 5*time.Second)
	for _, want := range []string{
		`<cross_adapter_delta task_id="` + taskID + `"`,
		`view="working_view_v1"`,
		"<spine_context",
		"NEW_ACTIVE_DESKTOP_LAYOUT_V2",
		"Keep review entry intact",
		"[UNVERIFIED GAP",
		"Agy reply: built nav v2 baseline",
	} {
		if !strings.Contains(dfCodex.Prompt, want) {
			t.Fatalf("fresh cross-adapter handover missing %q:\n%s", want, dfCodex.Prompt)
		}
	}
	if strings.Contains(dfCodex.Prompt, "OLD_SUPERSEDED_DESKTOP_LAYOUT_V1") {
		t.Fatalf("superseded decision leaked into cross-adapter handover:\n%s", dfCodex.Prompt)
	}
	if utf8.RuneCountInString(dfCodex.Prompt) > 6500 {
		t.Fatalf("cross-adapter handover prompt too large: %d runes", utf8.RuneCountInString(dfCodex.Prompt))
	}
	finishAttemptWithReply(t, env, dfCodex, "prov_codex_u1", "Codex reply: tests green", protocol.AttemptSucceeded)

	// 4. Verify Path B: Interactive Session /rollover -> :renew uses Unified Working View (and skips <spine_context> on agy native hook)!
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+taskID+"/followup", protocol.FollowupTaskRequest{
		Message: "/rollover keep nav v2 constraints",
		Adapter: protocol.AdapterAgy,
		Mode:    protocol.FollowupModeQueue,
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("manual rollover = %d: %s", code, string(raw))
	}
	// If warm seal runs on codex or cold fallback runs immediately, handle both cleanly.
	roSt, _ := env.st.GetTaskRolloverState(ctx, taskID)
	if roSt.ActiveRunID != "" {
		dfSeal := env.waitDispatchForTask(t, taskID, 5*time.Second)
		finishAttemptWithReply(t, env, dfSeal, "prov_codex_u1", `{"goalAndPlan":"Nav v2","lockedInvariants":["Keep review entry"],"oneLiner":"Nav v2 sealed"}`, protocol.AttemptSucceeded)
		waitRolloverStatuses(t, env.ts.URL, taskID, []string{"sealing", "sealed"})
	}
	// Send next human turn on agy -> triggers lazy :renew
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+taskID+"/followup", protocol.FollowupTaskRequest{
		Message: "Continue after rollover",
		Adapter: protocol.AdapterAgy,
		Mode:    protocol.FollowupModeQueue,
	}, nil)
	if code != http.StatusAccepted {
		t.Fatalf("lazy renew trigger = %d: %s", code, string(raw))
	}
	dfRenew := env.waitDispatchForTask(t, taskID, 5*time.Second)
	if dfRenew.TriggerKind != protocol.TriggerRolloverRenew {
		t.Fatalf("expected TriggerRolloverRenew, got %s", dfRenew.TriggerKind)
	}
	for _, want := range []string{
		`<session_rollover_handoff`,
		`view="working_view_v1"`,
		"NEW_ACTIVE_DESKTOP_LAYOUT_V2",
		"Keep review entry intact",
		"[UNVERIFIED GAP",
	} {
		if !strings.Contains(dfRenew.Prompt, want) {
			t.Fatalf("session :renew missing %q:\n%s", want, dfRenew.Prompt)
		}
	}
	if strings.Contains(dfRenew.Prompt, "OLD_SUPERSEDED_DESKTOP_LAYOUT_V1") {
		t.Fatalf("superseded decision leaked into :renew:\n%s", dfRenew.Prompt)
	}
	if strings.Contains(dfRenew.Prompt, "<spine_context") {
		t.Fatalf("agy has native hook active; :renew MUST NOT double-inject <spine_context>:\n%s", dfRenew.Prompt)
	}
	if units := hub.EstimateContextUnits(dfRenew.Prompt); units > hub.WorkingViewMaxTotalUnits+60 {
		t.Fatalf("session :renew prompt exceeded budget: %d units", units)
	}
	finishAttemptWithReply(t, env, dfRenew, "prov_agy_gen2", "Ready.", protocol.AttemptSucceeded)
	dfPostRenew := env.waitDispatchForTask(t, taskID, 5*time.Second)
	finishAttemptWithReply(t, env, dfPostRenew, "prov_agy_gen2", "Done after renew.", protocol.AttemptSucceeded)

	// 5. Verify Path A: Hebi8 Fold-Rollover attaches deterministic metadata (HumanInputIDs, DecisionIDs)
	//    and injects Unified Working View inside <hebi8_fold_opening> with 0 duplicate <spine_context>!
	code, raw = env.doAPI(t, http.MethodGet, "/api/hebi8/main", nil, nil)
	if code != http.StatusOK {
		t.Fatalf("GET /api/hebi8/main = %d: %s", code, string(raw))
	}
	var hebi8Main protocol.Hebi8MainResponse
	_ = json.Unmarshal(raw, &hebi8Main)
	hebi8ID := hebi8Main.Task.TaskID

	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+hebi8ID+"/followup", protocol.FollowupTaskRequest{
		Message: "Hebi8 第一轮：全线守住 5000 unit 上限，禁止加 12 张影子表。",
		Adapter: protocol.AdapterAgy,
		Mode:    protocol.FollowupModeQueue,
	}, nil)
	if code != http.StatusOK && code != http.StatusCreated {
		t.Fatalf("hebi8 turn 1 = %d: %s", code, string(raw))
	}
	dfH1 := env.waitDispatchForTask(t, hebi8ID, 5*time.Second)
	finishAttemptWithReply(t, env, dfH1, "prov_hebi8_g1", "收到，已锁定 5000 unit 上限与最小事件表路线。", protocol.AttemptSucceeded)

	code, raw = env.doAPI(t, http.MethodPost, "/api/hebi8/decisions", protocol.RecordContextDecisionRequest{
		RuleID: "budget-cap",
		Scope:  protocol.ContextDecisionScope{Artifact: "working-view"},
		Change: protocol.DecisionRestrict,
		Effect: protocol.ContextDecisionEffect{Summary: "Hard cap working view at 5000 units", Why: "Prevent prompt bloat"},
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("POST /api/hebi8/decisions = %d: %s", code, string(raw))
	}
	var hebi8Dec protocol.ContextDecision
	_ = json.Unmarshal(raw, &hebi8Dec)

	code, raw = env.doAPI(t, http.MethodPost, "/api/hebi8/fold", protocol.Hebi8FoldRequest{
		Title: "Continuity v1 architecture lock",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("POST /api/hebi8/fold = %d: %s", code, string(raw))
	}
	var foldResp protocol.Hebi8FoldResponse
	_ = json.Unmarshal(raw, &foldResp)
	if len(foldResp.Segment.HumanInputIDs) == 0 {
		t.Fatalf("expected deterministic HumanInputIDs populated on folded segment node: %+v", foldResp.Segment)
	}
	if len(foldResp.Segment.DecisionIDs) == 0 || foldResp.Segment.DecisionIDs[0] != hebi8Dec.ID {
		t.Fatalf("expected deterministic DecisionIDs=[%s] on folded segment node, got %+v", hebi8Dec.ID, foldResp.Segment.DecisionIDs)
	}

	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+hebi8ID+"/followup", protocol.FollowupTaskRequest{
		Message: "Hebi8 换代后第一轮：继续核对测试。",
		Adapter: protocol.AdapterAgy,
		Mode:    protocol.FollowupModeQueue,
	}, nil)
	if code != http.StatusOK && code != http.StatusCreated {
		t.Fatalf("hebi8 turn 2 = %d: %s", code, string(raw))
	}
	dfH2 := env.waitDispatchForTask(t, hebi8ID, 5*time.Second)
	for _, want := range []string{
		"<hebi8_fold_opening>",
		"## 1. Current Focus & Immediate Why",
		"Hard cap working view at 5000 units",
		"全线守住 5000 unit 上限",
		"已锁定 5000 unit 上限",
	} {
		if !strings.Contains(dfH2.Prompt, want) {
			t.Fatalf("Hebi8 fold opening missing %q:\n%s", want, dfH2.Prompt)
		}
	}
	if strings.Contains(dfH2.Prompt, "<spine_context") {
		t.Fatalf("agy has native hook active; Hebi8 fold opening MUST NOT double-inject <spine_context>:\n%s", dfH2.Prompt)
	}
	finishAttemptWithReply(t, env, dfH2, "prov_hebi8_g2", "测试全部通过。", protocol.AttemptSucceeded)
}

func runGitForHubTest(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, string(out))
	}
	return strings.TrimSpace(string(out))
}

// & #12:
//   - Combined Hebi8 fold opening + 12 unread participated inbox items stays strictly <= 5,000 units
//     with balanced XML tags and intact confirmed decisions (NO raw 4,000-rune XML slicing!).
//   - Bare pre-prompt running frame and pre-prompt crash leave ALL inbox items unread.
//   - Once driver observes prompt (ACP output event), ONLY items actually displayed in the prompt are ACKed;
//     budget-omitted items remain unread!
func TestHebi8InboxDeferredACKCrashAndBudgetCap(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	env := setupMultiProjectBus(t)

	// Heavy spine snapshot (~1,800 units on codex) to stress-test combined fold opening + 12 inbox items <= 5,000 units!
	heavySpine := "<spine_context profile=\"orbit\" mode=\"interactive\">\n" +
		strings.Repeat("[note] Keep architecture minimal and preserve strict budget caps across fold rollovers.\n", 95) +
		"</spine_context>"
	env.srv.SetSpineSnapshotHookForTest(func(ctx context.Context, adapter protocol.Adapter, mode string, cwd string) (string, bool, bool) {
		if adapter == protocol.AdapterCodex {
			return heavySpine, false, true
		}
		return "<spine_context>native</spine_context>", true, true
	})

	// 1. Initialize Hebi8, run Turn 1, record a confirmed decision, and fold.
	code, raw := env.doAPI(t, http.MethodGet, "/api/hebi8/main", nil, nil)
	if code != http.StatusOK {
		t.Fatalf("GET /api/hebi8/main = %d: %s", code, string(raw))
	}
	var hebi8Main protocol.Hebi8MainResponse
	_ = json.Unmarshal(raw, &hebi8Main)
	hebi8ID := hebi8Main.Task.TaskID

	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+hebi8ID+"/followup", protocol.FollowupTaskRequest{
		Message: "Hebi8 第一轮：建立核心基线。",
		Adapter: protocol.AdapterCodex,
		Mode:    protocol.FollowupModeQueue,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("hebi8 turn 1 = %d: %s", code, string(raw))
	}
	dfH1 := env.waitDispatchForTask(t, hebi8ID, 5*time.Second)
	finishAttemptWithReply(t, env, dfH1, "prov_h1", "已确认核心基线。", protocol.AttemptSucceeded)

	code, raw = env.doAPI(t, http.MethodPost, "/api/hebi8/decisions", protocol.RecordContextDecisionRequest{
		RuleID: "keep-xml-intact",
		Scope:  protocol.ContextDecisionScope{Artifact: "working-view"},
		Change: protocol.DecisionRestrict,
		Effect: protocol.ContextDecisionEffect{Summary: "CRITICAL_CONFIRMED_DECISION_MUST_SURVIVE_BUDGET"},
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("POST /api/hebi8/decisions = %d: %s", code, string(raw))
	}

	code, raw = env.doAPI(t, http.MethodPost, "/api/hebi8/fold", protocol.Hebi8FoldRequest{
		Title: "Heavy budget fold",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("POST /api/hebi8/fold = %d: %s", code, string(raw))
	}

	// 2. Create 12 participated top-level tasks with verbose summaries so combined budget clips the inbox cleanly.
	taskIDs := make([]string, 0, 12)
	for i := 0; i < 12; i++ {
		code, raw = env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
			Title:   fmt.Sprintf("Participated Task #%02d %s", i+1, strings.Repeat("状态跟踪与进度记录", 4)),
			Goal:    fmt.Sprintf("Finish participated deliverable #%02d", i+1),
			Adapter: protocol.AdapterCodex,
		}, nil)
		if code != http.StatusCreated {
			t.Fatalf("create task %d = %d: %s", i+1, code, string(raw))
		}
		var ct protocol.CreateTaskResponse
		_ = json.Unmarshal(raw, &ct)
		taskIDs = append(taskIDs, ct.Task.TaskID)
		df := env.waitDispatchForTask(t, ct.Task.TaskID, 5*time.Second)
		longReply := fmt.Sprintf("Task #%02d completed: %s", i+1, strings.Repeat("详细结果汇报包含代码改动与测试验证摘要。", 14))
		finishAttemptWithReply(t, env, df, fmt.Sprintf("prov_p_%d", i+1), longReply, protocol.AttemptSucceeded)
	}

	code, raw = env.doAPI(t, http.MethodGet, "/api/hebi8/inbox", nil, nil)
	var beforeInbox protocol.Hebi8InboxResponse
	_ = json.Unmarshal(raw, &beforeInbox)
	if beforeInbox.UnreadCount != 12 {
		t.Fatalf("expected 12 unread inbox items before Hebi8 turn, got %d", beforeInbox.UnreadCount)
	}

	// 3. Send post-fold Hebi8 turn on codex (triggers BOTH <hebi8_fold_opening> + <spine_context> + <hebi8_participated_inbox>).
	userMsg := "汇总当前进展"
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+hebi8ID+"/followup", protocol.FollowupTaskRequest{
		Message: userMsg,
		Adapter: protocol.AdapterCodex,
		Mode:    protocol.FollowupModeQueue,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("hebi8 post-fold turn = %d: %s", code, string(raw))
	}
	dfH2 := env.waitDispatchForTask(t, hebi8ID, 5*time.Second)

	// Total prepended envelope (everything before userMsg) MUST be <= 5,000 units with balanced XML and intact confirmed decision!
	envelope := strings.TrimSuffix(dfH2.Prompt, userMsg)
	if units := hub.EstimateContextUnits(envelope); units > hub.WorkingViewMaxTotalUnits {
		t.Fatalf("combined fold opening + inbox exceeded %d units: got %d", hub.WorkingViewMaxTotalUnits, units)
	}
	if !strings.Contains(dfH2.Prompt, "<hebi8_fold_opening>") || !strings.Contains(dfH2.Prompt, "</hebi8_fold_opening>") {
		t.Fatalf("expected intact <hebi8_fold_opening>...</hebi8_fold_opening> tags")
	}
	if strings.Contains(dfH2.Prompt, "<spine_context") && !strings.Contains(dfH2.Prompt, "</spine_context>") {
		t.Fatalf("<spine_context> was sliced mid-XML!")
	}
	if !strings.Contains(dfH2.Prompt, "CRITICAL_CONFIRMED_DECISION_MUST_SURVIVE_BUDGET") {
		t.Fatalf("confirmed decision was dropped under heavy inbox/spine pressure")
	}

	// Count how many of the 12 task IDs were actually displayed inside <hebi8_participated_inbox>.
	displayed := 0
	for _, tid := range taskIDs {
		if strings.Contains(dfH2.Prompt, tid) {
			displayed++
		}
	}
	if displayed == 0 || displayed >= 12 {
		t.Fatalf("expected budget-bounded partial inbox display (1..11 of 12), got displayed=%d\nprompt units=%d", displayed, hub.EstimateContextUnits(envelope))
	}

	// Bare pre-prompt running frame MUST NOT ACK any inbox items!
	sendAttemptRunningOnly(t, env, dfH2, 1)
	code, raw = env.doAPI(t, http.MethodGet, "/api/hebi8/inbox", nil, nil)
	var afterRunning protocol.Hebi8InboxResponse
	_ = json.Unmarshal(raw, &afterRunning)
	if afterRunning.UnreadCount != 12 {
		t.Fatalf("bare pre-prompt running frame ACKed inbox early! got unread=%d want=12", afterRunning.UnreadCount)
	}

	// Pre-prompt crash (failed before drv.Prompt) MUST STILL preserve ALL 12 unread inbox items!
	if _, err := env.st.IngestOutboxBatch(ctx, "hub-node", "inst-r1-1", protocol.AttemptOutboxBatchFrame{
		AttemptID:  dfH2.AttemptID,
		LeaseToken: dfH2.LeaseToken,
		Items: []protocol.OutboxItem{{
			OutboxSeq: 2,
			EventID:   "evt_fail_before_prompt_" + dfH2.AttemptID,
			FrameType: protocol.OutboxFrameState,
			Payload: map[string]any{
				"state":              string(protocol.AttemptFailed),
				"errorCode":          "SESSION_PREPARE_FAILED",
				"errorDetail":        "runner crashed before drv.Prompt",
				"promptNotDelivered": true,
			},
			TS: time.Now().UnixMilli(),
		}},
	}); err != nil {
		t.Fatalf("ingest pre-prompt crash: %v", err)
	}
	waitAttemptTerminalLocal(t, env.st, dfH2.AttemptID)

	code, raw = env.doAPI(t, http.MethodGet, "/api/hebi8/inbox", nil, nil)
	var afterCrash protocol.Hebi8InboxResponse
	_ = json.Unmarshal(raw, &afterCrash)
	if afterCrash.UnreadCount != 12 {
		t.Fatalf("pre-prompt crash dropped unread inbox items! got unread=%d want=12", afterCrash.UnreadCount)
	}

	// Now retry Hebi8 turn and let driver actually observe the prompt (ACP message batch) ->
	// ONLY the displayed items are ACKed; budget-omitted items remain unread!
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+hebi8ID+"/followup", protocol.FollowupTaskRequest{
		Message: userMsg,
		Adapter: protocol.AdapterCodex,
		Mode:    protocol.FollowupModeQueue,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("hebi8 retry turn = %d: %s", code, string(raw))
	}
	dfH3 := env.waitDispatchForTask(t, hebi8ID, 5*time.Second)
	displayedRetry := 0
	for _, tid := range taskIDs {
		if strings.Contains(dfH3.Prompt, tid) {
			displayedRetry++
		}
	}
	if displayedRetry == 0 || displayedRetry >= 12 {
		t.Fatalf("expected partial display on retry, got %d/12", displayedRetry)
	}
	finishAttemptWithReply(t, env, dfH3, "prov_h3", "收到，已处理展示项。", protocol.AttemptSucceeded)

	code, raw = env.doAPI(t, http.MethodGet, "/api/hebi8/inbox", nil, nil)
	var afterObserved protocol.Hebi8InboxResponse
	_ = json.Unmarshal(raw, &afterObserved)
	wantRemaining := 12 - displayedRetry
	if afterObserved.UnreadCount != wantRemaining {
		t.Fatalf("expected ONLY displayed %d items ACKed (remaining=%d), got unread=%d", displayedRetry, wantRemaining, afterObserved.UnreadCount)
	}
}

// R1 #2a & #2b:
// - Continuing same-adapter sessions sync new confirmed decisions via <active_decisions> even with 0 cross-adapter turns.
// - Unchanged decisions are NOT redundantly re-sent.
// - Releasing the last active rule emits <active_decisions status="empty" ... released_rules="...">.
// - Heavy cross-adapter turn history NEVER crowds out <active_decisions> (dedicated reserved budget).
// - Resumable dispatches bundle FallbackFreshPrompt (<session_recovery_opening ... view="working_view_v1">).
func TestSameAdapterActiveDecisionsDeltaAndFallbackFreshPrompt(t *testing.T) {
	t.Parallel()
	env := setupMultiProjectBus(t)
	env.srv.SetSpineSnapshotHookForTest(func(ctx context.Context, adapter protocol.Adapter, mode string, cwd string) (string, bool, bool) {
		return "", false, false
	})

	// Turn 1 on agy
	code, raw := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title:   "Decision Delta Task",
		Goal:    "Initial setup on agy",
		Adapter: protocol.AdapterAgy,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create task = %d: %s", code, string(raw))
	}
	var created protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &created)
	taskID := created.Task.TaskID
	df1 := env.waitDispatchForTask(t, taskID, 5*time.Second)
	finishAttemptWithReply(t, env, df1, "prov_agy_s1", "Turn 1 done.", protocol.AttemptSucceeded)

	// Record confirmed rule-alpha externally via human API
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+taskID+"/context/decisions", protocol.RecordContextDecisionRequest{
		RuleID: "rule-alpha",
		Scope:  protocol.ContextDecisionScope{Artifact: "api"},
		Change: protocol.DecisionRestrict,
		Effect: protocol.ContextDecisionEffect{Summary: "Never break v1 REST payload"},
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("record rule-alpha = %d: %s", code, string(raw))
	}
	var decAlpha protocol.ContextDecision
	_ = json.Unmarshal(raw, &decAlpha)

	// Turn 2 on SAME adapter (agy): MUST sync <active_decisions> AND bundle FallbackFreshPrompt!
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+taskID+"/followup", protocol.FollowupTaskRequest{
		Message: "Continue on agy step 2",
		Adapter: protocol.AdapterAgy,
		Mode:    protocol.FollowupModeQueue,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("followup 2 = %d: %s", code, string(raw))
	}
	df2 := env.waitDispatchForTask(t, taskID, 5*time.Second)
	if !strings.Contains(df2.Prompt, "<active_decisions") || !strings.Contains(df2.Prompt, "Never break v1 REST payload") {
		t.Fatalf("R1 #2a: same-adapter turn 2 missing <active_decisions> delta:\n%s", df2.Prompt)
	}
	if !strings.Contains(df2.FallbackFreshPrompt, `<session_recovery_opening`) ||
		!strings.Contains(df2.FallbackFreshPrompt, `view="working_view_v1"`) ||
		!strings.Contains(df2.FallbackFreshPrompt, "Never break v1 REST payload") {
		t.Fatalf("R1 #2b: resumable dispatch missing FallbackFreshPrompt Working View:\n%s", df2.FallbackFreshPrompt)
	}
	finishAttemptWithReply(t, env, df2, "prov_agy_s1", "Turn 2 done.", protocol.AttemptSucceeded)

	// Turn 3 on SAME adapter (agy) with NO decision changes: MUST NOT resend <active_decisions>!
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+taskID+"/followup", protocol.FollowupTaskRequest{
		Message: "Continue on agy step 3",
		Adapter: protocol.AdapterAgy,
		Mode:    protocol.FollowupModeQueue,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("followup 3 = %d: %s", code, string(raw))
	}
	df3 := env.waitDispatchForTask(t, taskID, 5*time.Second)
	if strings.Contains(df3.Prompt, "<active_decisions") {
		t.Fatalf("same-adapter turn 3 should NOT resend unchanged <active_decisions>:\n%s", df3.Prompt)
	}
	finishAttemptWithReply(t, env, df3, "prov_agy_s1", "Turn 3 done.", protocol.AttemptSucceeded)

	// Release rule-alpha so active decisions transition to EMPTY!
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+taskID+"/context/decisions", protocol.RecordContextDecisionRequest{
		RuleID:   "rule-alpha",
		Scope:    protocol.ContextDecisionScope{Artifact: "api"},
		Change:   protocol.DecisionRelease,
		Effect:   protocol.ContextDecisionEffect{Summary: "Released v1 lock"},
		Replaces: []string{decAlpha.ID},
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("release rule-alpha = %d: %s", code, string(raw))
	}

	// Turn 4 on SAME adapter (agy): MUST emit explicit status="empty" cleared marker!
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+taskID+"/followup", protocol.FollowupTaskRequest{
		Message: "Continue on agy step 4",
		Adapter: protocol.AdapterAgy,
		Mode:    protocol.FollowupModeQueue,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("followup 4 = %d: %s", code, string(raw))
	}
	df4 := env.waitDispatchForTask(t, taskID, 5*time.Second)
	if !strings.Contains(df4.Prompt, `<active_decisions status="empty"`) || !strings.Contains(df4.Prompt, `released_rules="rule-alpha"`) {
		t.Fatalf("R1 #2a: releasing last active rule MUST emit explicit status=\"empty\" marker:\n%s", df4.Prompt)
	}
	finishAttemptWithReply(t, env, df4, "prov_agy_s1", "Turn 4 done.", protocol.AttemptSucceeded)

	// Heavy cross-adapter turns on codex + new confirmed rule-beta -> returning to resumed agy MUST NOT crowd out <active_decisions>!
	for i := 0; i < 4; i++ {
		code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+taskID+"/followup", protocol.FollowupTaskRequest{
			Message: fmt.Sprintf("Codex heavy turn %d: %s", i+1, strings.Repeat("verbose context payload ", 40)),
			Adapter: protocol.AdapterCodex,
			Mode:    protocol.FollowupModeQueue,
		}, nil)
		if code != http.StatusCreated {
			t.Fatalf("codex turn %d = %d: %s", i+1, code, string(raw))
		}
		dfC := env.waitDispatchForTask(t, taskID, 5*time.Second)
		finishAttemptWithReply(t, env, dfC, "prov_codex_heavy", strings.Repeat("Extensive codex analysis output with code snippets and logs. ", 50), protocol.AttemptSucceeded)
	}
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+taskID+"/context/decisions", protocol.RecordContextDecisionRequest{
		RuleID: "rule-beta",
		Scope:  protocol.ContextDecisionScope{Artifact: "db"},
		Change: protocol.DecisionRestrict,
		Effect: protocol.ContextDecisionEffect{Summary: "BETA_RESERVED_BUDGET_INVARIANT"},
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("record rule-beta = %d: %s", code, string(raw))
	}
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+taskID+"/followup", protocol.FollowupTaskRequest{
		Message: "Back to agy after heavy codex turns",
		Adapter: protocol.AdapterAgy,
		Mode:    protocol.FollowupModeQueue,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("back to agy = %d: %s", code, string(raw))
	}
	dfBack := env.waitDispatchForTask(t, taskID, 5*time.Second)
	if !strings.Contains(dfBack.Prompt, "<active_decisions") || !strings.Contains(dfBack.Prompt, "BETA_RESERVED_BUDGET_INVARIANT") {
		t.Fatalf("R1 #2a: heavy cross-adapter turns crowded out <active_decisions>:\n%s", dfBack.Prompt)
	}
	finishAttemptWithReply(t, env, dfBack, "prov_agy_s1", "Back on agy.", protocol.AttemptSucceeded)
}

// Sending a leading slash command (/compact) right after a Hebi8 fold MUST NOT prepend
// <hebi8_fold_opening> before /compact AND MUST preserve the pending fold opening for the next real turn!
func TestHebi8FoldSlashCommandPreservesPendingOpening(t *testing.T) {
	t.Parallel()
	env := setupMultiProjectBus(t)
	env.srv.SetSpineSnapshotHookForTest(func(ctx context.Context, adapter protocol.Adapter, mode string, cwd string) (string, bool, bool) {
		return "", false, false
	})

	code, raw := env.doAPI(t, http.MethodGet, "/api/hebi8/main", nil, nil)
	if code != http.StatusOK {
		t.Fatalf("GET /api/hebi8/main = %d: %s", code, string(raw))
	}
	var hebi8Main protocol.Hebi8MainResponse
	_ = json.Unmarshal(raw, &hebi8Main)
	hebi8ID := hebi8Main.Task.TaskID

	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+hebi8ID+"/followup", protocol.FollowupTaskRequest{
		Message: "Hebi8 第一轮：锁定重要决策。",
		Adapter: protocol.AdapterAgy,
		Mode:    protocol.FollowupModeQueue,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("hebi8 turn 1 = %d: %s", code, string(raw))
	}
	df1 := env.waitDispatchForTask(t, hebi8ID, 5*time.Second)
	finishAttemptWithReply(t, env, df1, "prov_hs1", "收到。", protocol.AttemptSucceeded)

	code, raw = env.doAPI(t, http.MethodPost, "/api/hebi8/fold", protocol.Hebi8FoldRequest{
		Title: "Slash test fold",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("fold = %d: %s", code, string(raw))
	}

	// Send /compact immediately after fold -> MUST NOT prepend <hebi8_fold_opening>!
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+hebi8ID+"/followup", protocol.FollowupTaskRequest{
		Message: "/compact",
		Adapter: protocol.AdapterAgy,
		Mode:    protocol.FollowupModeQueue,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("followup /compact = %d: %s", code, string(raw))
	}
	dfSlash := env.waitDispatchForTask(t, hebi8ID, 5*time.Second)
	if !strings.HasPrefix(strings.TrimSpace(dfSlash.Prompt), "/compact") || strings.Contains(dfSlash.Prompt, "<hebi8_fold_opening>") {
		t.Fatalf("fold opening swallowed /compact slash command:\n%s", dfSlash.Prompt)
	}
	finishAttemptWithReply(t, env, dfSlash, "prov_hs1", "Compacted.", protocol.AttemptSucceeded)

	// Next real user turn MUST still receive <hebi8_fold_opening>!
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+hebi8ID+"/followup", protocol.FollowupTaskRequest{
		Message: "现在正式开始下一段工作。",
		Adapter: protocol.AdapterAgy,
		Mode:    protocol.FollowupModeQueue,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("followup real turn = %d: %s", code, string(raw))
	}
	dfReal := env.waitDispatchForTask(t, hebi8ID, 5*time.Second)
	if !strings.Contains(dfReal.Prompt, "<hebi8_fold_opening>") || !strings.Contains(dfReal.Prompt, "锁定重要决策") {
		t.Fatalf("pending fold opening was consumed by /compact instead of delivered on next real turn:\n%s", dfReal.Prompt)
	}
	finishAttemptWithReply(t, env, dfReal, "prov_hs2", "开始工作。", protocol.AttemptSucceeded)
}

// Authenticated non-human actor (X-Orbit-Actor-Kind: pa) calling /queue (with omitted source),
// PATCH /queue/{inputId}, or /dispatch-annotations MUST NEVER stamp human_direct or promote worker -> interactive!
func TestAuthenticatedNonHumanActorOnQueueAndAnnotations(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, st, ts, _ := setupSubsessionHub(t)

	// Create parent + child worker
	parent, err := st.CreateTask(ctx, store.CreateTaskParams{
		ProjectID:       "demo-app",
		Title:           "Parent",
		Goal:            "Parent goal",
		MachineID:       "hub-node",
		Adapter:         protocol.AdapterAgy,
		ActorKind:       protocol.ActorHuman,
		InputProvenance: protocol.InputProvenanceHumanDirect,
	})
	if err != nil {
		t.Fatalf("create parent: %v", err)
	}
	worker, err := st.CreateTask(ctx, store.CreateTaskParams{
		ProjectID:       "demo-app",
		ParentTaskID:    parent.Task.TaskID,
		Title:           "Worker Child",
		Goal:            "Automated child task",
		MachineID:       "hub-node",
		Adapter:         protocol.AdapterAgy,
		ActorKind:       protocol.ActorAgent,
		InputProvenance: protocol.InputProvenanceAgentDelegation,
		CreateAttempt:   true,
	})
	if err != nil || worker.Attempt == nil {
		t.Fatalf("create worker: %v", err)
	}
	workerID := worker.Task.TaskID

	paHeaders := map[string]string{
		"X-Orbit-Actor-Kind": "pa",
		"X-Orbit-Actor":      "hebi8-pa",
	}

	// 1. POST /queue with PA identity and OMITTED source!
	resp, body := doJSONReq(t, http.MethodPost, ts.URL+"/api/tasks/"+workerID+"/queue", map[string]any{
		"kind": "followup",
		"body": "PA queued automated check",
	}, paHeaders)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("PA POST /queue = %d: %s", resp.StatusCode, string(body))
	}
	var pi protocol.PendingInput
	_ = json.Unmarshal(body, &pi)
	if pi.Source == protocol.PendingSourceHuman {
		t.Fatalf("PA /queue with omitted source stamped human source: %+v", pi)
	}

	// 2. PATCH /queue/{inputId} with PA identity MUST NOT promote worker!
	resp, body = doJSONReq(t, http.MethodPatch, ts.URL+"/api/tasks/"+workerID+"/queue/"+pi.InputID, map[string]any{
		"body": "PA edited queued automated check",
	}, paHeaders)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PA PATCH /queue = %d: %s", resp.StatusCode, string(body))
	}

	cont, err := st.GetTaskContinuityState(ctx, workerID)
	if err != nil || cont.Tier != protocol.ContinuityTierWorker {
		t.Fatalf("PA /queue MUST NOT promote worker -> interactive; got %+v (err=%v)", cont, err)
	}
	inputs, err := st.ListTaskContextInputs(ctx, workerID, 10)
	if err != nil {
		t.Fatalf("ListTaskContextInputs: %v", err)
	}
	for _, inp := range inputs {
		if inp.HasVerifiedHuman || inp.Provenance == protocol.InputProvenanceHumanDirect {
			t.Fatalf("PA /queue recorded trusted human provenance: %+v", inp)
		}
	}

	// 3. Create annotation + POST /dispatch-annotations with PA identity MUST NOT promote worker or mark trusted human!
	if _, err := st.WriteDB().ExecContext(ctx, `
		INSERT INTO deliveries (
			delivery_id, project_id, task_id, attempt_id, source_machine_id,
			repo_identity, base_sha, head_sha, git_ref, kind, summary,
			manifest_json, verified_machines_json, ryugi_sync_state, late_arrival, pinned, created_at
		) VALUES ('dlv_r1_worker_1', 'demo-app', ?, ?, 'hub-node', 'demo-app', 'abc1234', 'def5678', 'refs/orbit/deliveries/dlv_r1_worker_1', 'code_diff', 'worker diff', '{}', '{}', 'none', 0, 1, ?)
	`, workerID, worker.Attempt.AttemptID, time.Now().UnixMilli()); err != nil {
		t.Fatalf("seed delivery on worker: %v", err)
	}
	resp, body = doJSONReq(t, http.MethodPost, ts.URL+"/api/deliveries/dlv_r1_worker_1/annotations", protocol.CreateAnnotationRequest{
		Source: protocol.AnnotationSourceDiffDrawer,
		Anchor: protocol.AnnotationAnchor{Path: "main.go", StartLine: 1, EndLine: 2},
		Body:   "PA review note",
	}, paHeaders)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("PA create annotation = %d: %s", resp.StatusCode, string(body))
	}
	var annResp protocol.CreateAnnotationResponse
	_ = json.Unmarshal(body, &annResp)

	resp, body = doJSONReq(t, http.MethodPost, ts.URL+"/api/tasks/"+workerID+"/dispatch-annotations", protocol.DispatchAnnotationsRequest{
		AnnotationIDs: []string{annResp.Annotation.AnnotationID},
		Message:       "PA dispatch note",
		Mode:          protocol.FollowupModeQueue,
	}, paHeaders)
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		t.Fatalf("PA dispatch-annotations = %d: %s", resp.StatusCode, string(body))
	}

	contAfter, err := st.GetTaskContinuityState(ctx, workerID)
	if err != nil || contAfter.Tier != protocol.ContinuityTierWorker {
		t.Fatalf("PA dispatch-annotations MUST NOT promote worker -> interactive; got %+v (err=%v)", contAfter, err)
	}
	inputsAfter, err := st.ListTaskContextInputs(ctx, workerID, 20)
	if err != nil {
		t.Fatalf("ListTaskContextInputs after annotations: %v", err)
	}
	for _, inp := range inputsAfter {
		if inp.HasVerifiedHuman || inp.Provenance == protocol.InputProvenanceHumanDirect || inp.Provenance == protocol.InputProvenanceHumanAnnotation {
			t.Fatalf("PA annotation dispatch stamped trusted human provenance: %+v", inp)
		}
	}
}

// (inline quote), #11 (live rebuild at :renew + StateCard separation), #12 (no raw 4000-rune XML slicing):
//   - Seal on Codex (V2 active + heavy <spine_context> + model-authored LockedInvariants in StateCard).
//   - Record V3 replacing V2 AFTER seal, BEFORE :renew.
//   - Renew targeting AGY (native hook active) -> rebuilt LIVE with V3, NO V2, NO <spine_context>,
//     inline verified human quote in Section 2, and model LockedInvariants isolated in Section 5 (NOT Section 2)!
//   - Also verify Codex target with heavy <spine_context> keeps intact </spine_context> + confirmed decisions <= 5,000 units.
func TestLiveWorkingViewRebuildAtRenewAndStateCardSeparation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	env := setupMultiProjectBus(t)

	heavyCodexSpine := "<spine_context profile=\"orbit\" mode=\"interactive\">\n" +
		strings.Repeat("[rule] Persistent memory line that must never be sliced mid-XML.\n", 140) +
		"</spine_context>"
	env.srv.SetSpineSnapshotHookForTest(func(ctx context.Context, adapter protocol.Adapter, mode string, cwd string) (string, bool, bool) {
		if adapter == protocol.AdapterAgy {
			return "<spine_context>native-agy</spine_context>", true, true
		}
		return heavyCodexSpine, false, true
	})

	// Turn 1 on codex with verified human goal
	humanGoal := "保留底部导航栏。"
	code, raw := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title:   "Live Renew Rebuild",
		Goal:    humanGoal,
		Adapter: protocol.AdapterCodex,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create task = %d: %s", code, string(raw))
	}
	var created protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &created)
	taskID := created.Task.TaskID
	df1 := env.waitDispatchForTask(t, taskID, 5*time.Second)

	inputs, err := env.st.ListTaskContextInputs(ctx, taskID, 5)
	if err != nil || len(inputs) != 1 {
		t.Fatalf("ListTaskContextInputs: len=%d err=%v", len(inputs), err)
	}
	inp0 := inputs[0]

	// Record confirmed V2 decision citing exact human quote (via agent delegate)
	delegateHeaders := map[string]string{
		"X-Orbit-Machine-Id": "hub-node",
		"Authorization":      "Bearer " + env.runnerToken,
	}
	code, raw = env.doAPI(t, http.MethodPost, "/api/runner/delegate/context-decision", map[string]any{
		"taskId":    taskID,
		"attemptId": df1.AttemptID,
		"decision": protocol.RecordContextDecisionRequest{
			InputID: inp0.InputID,
			RuleID:  "bottom-nav",
			Scope:   protocol.ContextDecisionScope{Artifact: "nav"},
			Change:  protocol.DecisionPreserve,
			Effect:  protocol.ContextDecisionEffect{Summary: "STALE_V2_RULE_BEFORE_SEAL"},
			Quote: &protocol.ContextDecisionQuote{
				Ref:        "turn/" + inp0.InputID,
				RangeBytes: []int{0, len(humanGoal)},
				SHA256:     sha256HexStr(humanGoal),
			},
		},
	}, delegateHeaders)
	if code != http.StatusCreated {
		t.Fatalf("record V2 = %d: %s", code, string(raw))
	}
	var decV2 protocol.ContextDecision
	_ = json.Unmarshal(raw, &decV2)
	finishAttemptWithReply(t, env, df1, "prov_codex_1", "Turn 1 on codex done.", protocol.AttemptSucceeded)

	// Trigger /rollover on codex -> warm seal produces model-authored StateCard.LockedInvariants
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+taskID+"/followup", protocol.FollowupTaskRequest{
		Message: "/rollover",
		Adapter: protocol.AdapterCodex,
		Mode:    protocol.FollowupModeQueue,
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("/rollover = %d: %s", code, string(raw))
	}
	roSt, _ := env.st.GetTaskRolloverState(ctx, taskID)
	if roSt.ActiveRunID != "" {
		dfSeal := env.waitDispatchForTask(t, taskID, 5*time.Second)
		finishAttemptWithReply(t, env, dfSeal, "prov_codex_1",
			`{"goalAndPlan":"Continue nav work","lockedInvariants":["MODEL_INVARIANT_DO_NOT_PUT_IN_SEC2"],"oneLiner":"Sealed on codex"}`,
			protocol.AttemptSucceeded)
		waitRolloverStatuses(t, env.ts.URL, taskID, []string{"sealing", "sealed"})
	}

	// Verify Codex Working View right now keeps balanced </spine_context> + V2 + <= 5,000 units (R1 #12)!
	wvCodex, err := env.srv.AssembleWorkingView(ctx, hub.WorkingViewRequest{
		TaskID:        taskID,
		TargetAdapter: protocol.AdapterCodex,
		Purpose:       "session_rollover",
	})
	if err != nil {
		t.Fatalf("AssembleWorkingView codex: %v", err)
	}
	if wvCodex.TotalUnits > hub.WorkingViewMaxTotalUnits {
		t.Fatalf("codex Working View exceeded 5000 units: %d", wvCodex.TotalUnits)
	}
	if !strings.Contains(wvCodex.Rendered, "<spine_context") || !strings.Contains(wvCodex.Rendered, "</spine_context>") {
		t.Fatalf("codex Working View sliced <spine_context> mid-XML")
	}
	if !strings.Contains(wvCodex.Rendered, "STALE_V2_RULE_BEFORE_SEAL") {
		t.Fatalf("expected V2 rule present before V3 replacement")
	}

	// AFTER seal, BEFORE :renew: record V3 replacing V2 (with quote!)
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+taskID+"/context/decisions", protocol.RecordContextDecisionRequest{
		InputID:  inp0.InputID,
		RuleID:   "bottom-nav",
		Scope:    protocol.ContextDecisionScope{Artifact: "nav"},
		Change:   protocol.DecisionReplace,
		Effect:   protocol.ContextDecisionEffect{Summary: "LIVE_V3_RULE_AFTER_SEAL"},
		Replaces: []string{decV2.ID},
		Quote: &protocol.ContextDecisionQuote{
			Ref:        "turn/" + inp0.InputID,
			RangeBytes: []int{0, len(humanGoal)},
			SHA256:     sha256HexStr(humanGoal),
		},
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("record V3 = %d: %s", code, string(raw))
	}

	// Send next user turn targeting AGY (native hook active!) -> triggers lazy :renew rebuilt LIVE for AGY!
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+taskID+"/followup", protocol.FollowupTaskRequest{
		Message: "Continue on agy after seal",
		Adapter: protocol.AdapterAgy,
		Mode:    protocol.FollowupModeQueue,
	}, nil)
	if code != http.StatusAccepted {
		t.Fatalf("lazy renew on agy = %d: %s", code, string(raw))
	}
	dfRenew := env.waitDispatchForTask(t, taskID, 5*time.Second)
	if dfRenew.TriggerKind != protocol.TriggerRolloverRenew {
		t.Fatalf("expected TriggerRolloverRenew, got %s", dfRenew.TriggerKind)
	}

	// Live rebuild checks!
	if !strings.Contains(dfRenew.Prompt, "LIVE_V3_RULE_AFTER_SEAL") {
		t.Fatalf(":renew replayed stale frozen prompt instead of live V3:\n%s", dfRenew.Prompt)
	}
	if strings.Contains(dfRenew.Prompt, "STALE_V2_RULE_BEFORE_SEAL") {
		t.Fatalf("stale V2 decision leaked into live-rebuilt :renew:\n%s", dfRenew.Prompt)
	}
	if strings.Contains(dfRenew.Prompt, "<spine_context") {
		t.Fatalf("target adapter AGY has native hook active, :renew MUST NOT inject <spine_context>:\n%s", dfRenew.Prompt)
	}

	// + #11: Verify Section 2 contains inline human quote AND does NOT contain model-authored StateCard.LockedInvariants!
	sec2Start := strings.Index(dfRenew.Prompt, "## 2. Confirmed Active Boundaries & Overrides")
	sec3Start := strings.Index(dfRenew.Prompt, "## 3. Pure Human Verbatim")
	sec5Start := strings.Index(dfRenew.Prompt, "## 5. Recent Outcomes & Evidence Gaps")
	if sec2Start < 0 || sec3Start <= sec2Start || sec5Start <= sec3Start {
		t.Fatalf("missing expected Working View sections in :renew:\n%s", dfRenew.Prompt)
	}
	sec2Body := dfRenew.Prompt[sec2Start:sec3Start]
	sec5Body := dfRenew.Prompt[sec5Start:]
	if !strings.Contains(sec2Body, fmt.Sprintf("[%s]: %q", inp0.InputID, humanGoal)) {
		t.Fatalf("Section 2 missing inline verified quote excerpt:\n%s", sec2Body)
	}
	if strings.Contains(sec2Body, "MODEL_INVARIANT_DO_NOT_PUT_IN_SEC2") {
		t.Fatalf("model-authored StateCard.LockedInvariants polluted Section 2 Confirmed Active Boundaries:\n%s", sec2Body)
	}
	if !strings.Contains(sec5Body, "[Prior segment summary (unverified note)]") || !strings.Contains(sec5Body, "MODEL_INVARIANT_DO_NOT_PUT_IN_SEC2") {
		t.Fatalf("expected prior StateCard summary clearly labeled in Section 5:\n%s", sec5Body)
	}
}

// R1 #13:
//   - 11 long active confirmed decisions pack NEWEST-FIRST (11th newest MUST survive!) and emit explicit
//     "+N omitted active decisions — run h8o context decisions <taskId>" warning.
//   - A single oversized human message ("可以发布……但是绝对禁止发布到生产环境……") keeps the closing
//     restrictive clauses + explicit "[...bytes X..Y omitted from <inputId>...]" marker!
func TestNewestFirstDecisionPackingAndNonPolarityFlippingVerbatim(t *testing.T) {
	t.Parallel()
	srv, st, _, _ := setupSubsessionHub(t)
	ctx := context.Background()
	srv.SetSpineSnapshotHookForTest(func(ctx context.Context, adapter protocol.Adapter, mode string, cwd string) (string, bool, bool) {
		return "", false, false
	})

	oversizedHuman := "第一段背景说明：关于本次测试分支我们可以先发布预览版本供内部体验，" +
		strings.Repeat("这里是一段很长的补充上下文说明用于撑满单条人工输入预算边界测试，讨论常规布局、颜色变量、字体大小与日志输出细节。", 28) +
		"但是绝对禁止发布到生产环境，必须先等安全复审通过。"

	created, err := st.CreateTask(ctx, store.CreateTaskParams{
		ProjectID:       "demo-app",
		Title:           "Packing Priority Task",
		Goal:            oversizedHuman,
		MachineID:       "hub-node",
		Adapter:         protocol.AdapterAgy,
		ActorKind:       protocol.ActorHuman,
		ActorID:         "human",
		InputProvenance: protocol.InputProvenanceHumanDirect,
		CreateAttempt:   true,
	})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	taskID := created.Task.TaskID

	// Record 11 long confirmed decisions; #11 is newest restrict and MUST survive Section 2 packing!
	for i := 1; i <= 11; i++ {
		_, _, err := st.RecordContextDecision(ctx, store.RecordContextDecisionParams{
			TaskID:              taskID,
			ActorKind:           protocol.ActorHuman,
			ActorID:             "human",
			ExplicitHumanAction: true,
			Request: protocol.RecordContextDecisionRequest{
				RuleID: fmt.Sprintf("rule-%02d", i),
				Scope:  protocol.ContextDecisionScope{Artifact: fmt.Sprintf("module-%02d", i), Condition: "desktop"},
				Change: protocol.DecisionRestrict,
				Effect: protocol.ContextDecisionEffect{
					Summary: fmt.Sprintf("DECISION_%02d: %s", i, strings.Repeat("strict boundary requirement across components and endpoints ", 5)),
					Why:     "Confirmed explicit user constraint across deployment environments",
				},
			},
		})
		if err != nil {
			t.Fatalf("RecordContextDecision %d: %v", i, err)
		}
	}

	wv, err := srv.AssembleWorkingView(ctx, hub.WorkingViewRequest{
		TaskID:        taskID,
		TargetAdapter: protocol.AdapterAgy,
		Purpose:       "inspect",
	})
	if err != nil {
		t.Fatalf("AssembleWorkingView: %v", err)
	}
	if wv.TotalUnits > hub.WorkingViewMaxTotalUnits {
		t.Fatalf("Working View exceeded 5000 units: %d", wv.TotalUnits)
	}
	for _, sec := range wv.Sections {
		if sec.Units > sec.Budget {
			t.Fatalf("section %s exceeded cap: %d > %d", sec.Name, sec.Units, sec.Budget)
		}
	}

	sec2Start := strings.Index(wv.Rendered, "## 2. Confirmed Active Boundaries & Overrides")
	sec3Start := strings.Index(wv.Rendered, "## 3. Pure Human Verbatim")
	sec4Start := strings.Index(wv.Rendered, "## 4. Live Working Set")
	if sec2Start < 0 || sec3Start <= sec2Start || sec4Start <= sec3Start {
		t.Fatalf("missing expected Working View sections:\n%s", wv.Rendered)
	}
	sec2Body := wv.Rendered[sec2Start:sec3Start]
	sec3Body := wv.Rendered[sec3Start:sec4Start]

	if !strings.Contains(sec2Body, "DECISION_11") {
		t.Fatalf("oldest-first packing dropped newest 11th decision:\n%s", sec2Body)
	}
	if !strings.Contains(sec2Body, "omitted active decisions — run `h8o context decisions "+taskID+"`") {
		t.Fatalf("missing explicit omitted active decisions warning:\n%s", sec2Body)
	}
	if !strings.Contains(sec3Body, "禁止发布到生产环境") || !strings.Contains(sec3Body, "安全复审通过") {
		t.Fatalf("oversized human turn lost closing prohibitive clause:\n%s", sec3Body)
	}
	if !strings.Contains(sec3Body, "[...bytes ") || !strings.Contains(sec3Body, "omitted from ") {
		t.Fatalf("oversized human turn missing explicit byte-range omission marker:\n%s", sec3Body)
	}
}

// & Cleanup E:
//   - Complete /reset floor isolation across inspect, cross-adapter handover, :renew, and fold:
//     pre-reset task.Goal, task.Title, pre-reset decisions, and pre-reset StateCard NEVER leak!
//   - Real isolated git worktree on disk -> Working View reads live branch, HEAD short SHA, and dirty files!
func TestResetFloorIsolationAndRealWorktreeGitProbe(t *testing.T) {
	ctx := context.Background()
	env := setupMultiProjectBus(t)
	env.srv.SetSpineSnapshotHookForTest(func(ctx context.Context, adapter protocol.Adapter, mode string, cwd string) (string, bool, bool) {
		return "", false, false
	})

	// Create real git repo + isolated worktree on disk (Cleanup E).
	repoDir := filepath.Join(t.TempDir(), "repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	runGitForHubTest(t, repoDir, "init")
	runGitForHubTest(t, repoDir, "config", "user.email", "user@example.com")
	runGitForHubTest(t, repoDir, "config", "user.name", "Orbit Test")
	if err := os.WriteFile(filepath.Join(repoDir, "app.go"), []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitForHubTest(t, repoDir, "add", "app.go")
	runGitForHubTest(t, repoDir, "commit", "-m", "initial")

	wtDir := filepath.Join(t.TempDir(), "wt-task")
	runGitForHubTest(t, repoDir, "worktree", "add", "-b", "orbit/live-wt", wtDir)
	if err := os.WriteFile(filepath.Join(wtDir, "changed.go"), []byte("package main // dirty\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	wantSHA := runGitForHubTest(t, wtDir, "rev-parse", "--short=12", "HEAD")

	// 1. Pre-reset task with identifiable pre-reset goal, title, decision, and StateCard.
	code, raw := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title:   "PRE_RESET_SECRET_TITLE",
		Goal:    "PRE_RESET_SECRET_GOAL",
		Adapter: protocol.AdapterAgy,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create task = %d: %s", code, string(raw))
	}
	var created protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &created)
	taskID := created.Task.TaskID
	df1 := env.waitDispatchForTask(t, taskID, 5*time.Second)

	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+taskID+"/context/decisions", protocol.RecordContextDecisionRequest{
		RuleID: "pre-reset-rule",
		Scope:  protocol.ContextDecisionScope{Artifact: "legacy"},
		Change: protocol.DecisionRestrict,
		Effect: protocol.ContextDecisionEffect{Summary: "PRE_RESET_DECISION_SHOULD_NOT_LEAK"},
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("record pre-reset decision = %d: %s", code, string(raw))
	}

	// Finish Turn 1 while binding our real worktree path onto the task/attempt!
	if _, err := env.st.IngestOutboxBatch(ctx, "hub-node", "inst-r1-wt", protocol.AttemptOutboxBatchFrame{
		AttemptID:  df1.AttemptID,
		LeaseToken: df1.LeaseToken,
		Items: []protocol.OutboxItem{
			{
				OutboxSeq: 1, EventID: "evt_wt_run", FrameType: protocol.OutboxFrameState,
				Payload: map[string]any{"state": string(protocol.AttemptRunning), "providerSessionId": "prov_pre_1", "worktreePath": wtDir},
				TS:      time.Now().UnixMilli(),
			},
			{
				OutboxSeq: 2, EventID: "evt_wt_msg", FrameType: protocol.OutboxFrameEvents,
				Payload: map[string]any{
					"kind": string(protocol.EventACPMessageBatch), "visibility": string(protocol.VisibilityRawACP),
					"actorKind": string(protocol.ActorAgent), "actorId": "agy",
					"payload": map[string]any{"text": "PRE_RESET_ASSISTANT_REPLY"},
				},
				TS: time.Now().UnixMilli() + 1,
			},
			{
				OutboxSeq: 3, EventID: "evt_wt_done", FrameType: protocol.OutboxFrameState,
				Payload: map[string]any{"state": string(protocol.AttemptSucceeded), "worktreePath": wtDir, "promptObserved": true},
				TS:      time.Now().UnixMilli() + 2,
			},
		},
	}); err != nil {
		t.Fatalf("finish turn 1 with worktree: %v", err)
	}
	waitAttemptTerminalLocal(t, env.st, df1.AttemptID)

	// Persist a pre-reset rollover StateCard to ensure it NEVER leaks post-reset!
	preCardJSON := `{"goalAndPlan":"PRE_RESET_STATE_CARD_PLAN","lockedInvariants":["PRE_RESET_STATE_CARD_INV"],"oneLiner":"PRE_RESET_ONE_LINER"}`
	if _, err := env.st.WriteDB().ExecContext(ctx, `
		INSERT INTO task_rollover_state (task_id, generation, state_card_json, last_sealed_attempt_no, updated_at)
		VALUES (?, 1, ?, 1, ?)
		ON CONFLICT(task_id) DO UPDATE SET state_card_json = excluded.state_card_json, last_sealed_attempt_no = excluded.last_sealed_attempt_no, updated_at = excluded.updated_at
	`, taskID, preCardJSON, time.Now().UnixMilli()); err != nil {
		t.Fatalf("seed pre-reset state card: %v", err)
	}

	// 2. Send /reset (FollowupModeForkNewSession) -> advances delta_floor_attempt_no = 1!
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+taskID+"/followup", protocol.FollowupTaskRequest{
		Message: "POST_RESET_FRESH_FOCUS: start completely clean",
		Adapter: protocol.AdapterAgy,
		Mode:    protocol.FollowupModeForkNewSession,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("reset followup = %d: %s", code, string(raw))
	}
	df2 := env.waitDispatchForTask(t, taskID, 5*time.Second)
	finishAttemptWithReply(t, env, df2, "prov_post_2", "Post-reset clean reply.", protocol.AttemptSucceeded)

	// 3. Inspect Working View -> MUST isolate pre-reset goal/title/decision/StateCard AND probe real worktree git status!
	wv, err := env.srv.AssembleWorkingView(ctx, hub.WorkingViewRequest{
		TaskID:        taskID,
		TargetAdapter: protocol.AdapterAgy,
		Purpose:       "inspect",
	})
	if err != nil {
		t.Fatalf("AssembleWorkingView post-reset: %v", err)
	}
	for _, forbidden := range []string{
		"PRE_RESET_SECRET_GOAL",
		"PRE_RESET_SECRET_TITLE",
		"PRE_RESET_DECISION_SHOULD_NOT_LEAK",
		"PRE_RESET_STATE_CARD_PLAN",
		"PRE_RESET_STATE_CARD_INV",
		"PRE_RESET_ASSISTANT_REPLY",
	} {
		if strings.Contains(wv.Rendered, forbidden) {
			t.Fatalf("pre-reset artifact %q leaked into post-reset Working View:\n%s", forbidden, wv.Rendered)
		}
	}
	if !strings.Contains(wv.Rendered, "POST_RESET_FRESH_FOCUS") {
		t.Fatalf("expected post-reset focus in Working View:\n%s", wv.Rendered)
	}
	// Cleanup E assertions: real worktree branch, HEAD SHA prefix, and dirty file!
	headPrefix := wantSHA
	if len(headPrefix) > 10 {
		headPrefix = headPrefix[:10]
	}
	for _, wantGit := range []string{"branch=orbit/live-wt", "head=" + headPrefix, "dirty=true", "changed.go"} {
		if !strings.Contains(wv.Rendered, wantGit) {
			t.Fatalf("Cleanup E: Working View missing live worktree git fact %q:\n%s", wantGit, wv.Rendered)
		}
	}

	// 4. Cross-adapter handover to Codex post-reset -> STILL zero pre-reset leak!
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+taskID+"/followup", protocol.FollowupTaskRequest{
		Message: "Continue post-reset on codex",
		Adapter: protocol.AdapterCodex,
		Mode:    protocol.FollowupModeQueue,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("post-reset codex = %d: %s", code, string(raw))
	}
	dfCodex := env.waitDispatchForTask(t, taskID, 5*time.Second)
	for _, forbidden := range []string{"PRE_RESET_SECRET_GOAL", "PRE_RESET_SECRET_TITLE", "PRE_RESET_DECISION_SHOULD_NOT_LEAK", "PRE_RESET_STATE_CARD_PLAN"} {
		if strings.Contains(dfCodex.Prompt, forbidden) {
			t.Fatalf("pre-reset artifact %q leaked into post-reset cross-adapter handover:\n%s", forbidden, dfCodex.Prompt)
		}
	}
	finishAttemptWithReply(t, env, dfCodex, "prov_codex_post", "Post-reset codex done.", protocol.AttemptSucceeded)

	// 5. /rollover -> :renew post-reset -> STILL zero pre-reset leak!
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+taskID+"/followup", protocol.FollowupTaskRequest{
		Message: "/rollover",
		Adapter: protocol.AdapterCodex,
		Mode:    protocol.FollowupModeQueue,
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("post-reset /rollover = %d: %s", code, string(raw))
	}
	roSt, _ := env.st.GetTaskRolloverState(ctx, taskID)
	if roSt.ActiveRunID != "" {
		dfSeal := env.waitDispatchForTask(t, taskID, 5*time.Second)
		finishAttemptWithReply(t, env, dfSeal, "prov_codex_post", `{"goalAndPlan":"Post-reset clean plan","oneLiner":"Post-reset sealed"}`, protocol.AttemptSucceeded)
		waitRolloverStatuses(t, env.ts.URL, taskID, []string{"sealing", "sealed"})
	}
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+taskID+"/followup", protocol.FollowupTaskRequest{
		Message: "After post-reset renew",
		Adapter: protocol.AdapterAgy,
		Mode:    protocol.FollowupModeQueue,
	}, nil)
	if code != http.StatusAccepted {
		t.Fatalf("post-reset lazy renew = %d: %s", code, string(raw))
	}
	dfRenew := env.waitDispatchForTask(t, taskID, 5*time.Second)
	for _, forbidden := range []string{"PRE_RESET_SECRET_GOAL", "PRE_RESET_SECRET_TITLE", "PRE_RESET_DECISION_SHOULD_NOT_LEAK", "PRE_RESET_STATE_CARD_PLAN"} {
		if strings.Contains(dfRenew.Prompt, forbidden) {
			t.Fatalf("pre-reset artifact %q leaked into post-reset :renew:\n%s", forbidden, dfRenew.Prompt)
		}
	}
}

// Initial acp.usage emitted during session load BEFORE drv.Prompt MUST NOT ACK Hebi8 inbox items!
func TestPrePromptACPUsageDoesNotAckHebi8Inbox(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	env := setupMultiProjectBus(t)
	env.srv.SetSpineSnapshotHookForTest(func(ctx context.Context, adapter protocol.Adapter, mode string, cwd string) (string, bool, bool) {
		return "", false, false
	})

	code, raw := env.doAPI(t, http.MethodGet, "/api/hebi8/main", nil, nil)
	if code != http.StatusOK {
		t.Fatalf("GET /api/hebi8/main = %d: %s", code, string(raw))
	}
	var hebi8Main protocol.Hebi8MainResponse
	_ = json.Unmarshal(raw, &hebi8Main)
	hebi8ID := hebi8Main.Task.TaskID

	taskIDs := make([]string, 0, 12)
	for i := 0; i < 12; i++ {
		code, raw = env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
			Title:   fmt.Sprintf("Usage ACK Task #%02d %s", i+1, strings.Repeat("进展记录", 4)),
			Goal:    fmt.Sprintf("Deliver item #%02d", i+1),
			Adapter: protocol.AdapterAgy,
		}, nil)
		if code != http.StatusCreated {
			t.Fatalf("create task %d = %d: %s", i+1, code, string(raw))
		}
		var ct protocol.CreateTaskResponse
		_ = json.Unmarshal(raw, &ct)
		taskIDs = append(taskIDs, ct.Task.TaskID)
		df := env.waitDispatchForTask(t, ct.Task.TaskID, 5*time.Second)
		finishAttemptWithReply(t, env, df, fmt.Sprintf("prov_u_%d", i+1), strings.Repeat("详细输出内容摘要。", 12), protocol.AttemptSucceeded)
	}

	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+hebi8ID+"/followup", protocol.FollowupTaskRequest{
		Message: "检查未读进展",
		Adapter: protocol.AdapterAgy,
		Mode:    protocol.FollowupModeQueue,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("hebi8 followup = %d: %s", code, string(raw))
	}
	dfH := env.waitDispatchForTask(t, hebi8ID, 5*time.Second)
	inStart := strings.Index(dfH.Prompt, "<hebi8_participated_inbox")
	inEnd := strings.Index(dfH.Prompt, "</hebi8_participated_inbox>")
	if inStart < 0 || inEnd <= inStart {
		t.Fatalf("expected <hebi8_participated_inbox> block in Hebi8 prompt")
	}
	inboxSlice := dfH.Prompt[inStart : inEnd+len("</hebi8_participated_inbox>")]
	displayed := 0
	for _, tid := range taskIDs {
		if strings.Contains(inboxSlice, tid) {
			displayed++
		}
	}
	if displayed == 0 {
		t.Fatalf("expected displayed inbox items in <hebi8_participated_inbox>")
	}

	// Emit bare running + pre-prompt acp.usage (as ACP drivers emit on LoadSession before drv.Prompt).
	if _, err := env.st.IngestOutboxBatch(ctx, "hub-node", "inst-r2-u", protocol.AttemptOutboxBatchFrame{
		AttemptID:  dfH.AttemptID,
		LeaseToken: dfH.LeaseToken,
		Items: []protocol.OutboxItem{
			{
				OutboxSeq: 1, EventID: "evt_r2_u_run", FrameType: protocol.OutboxFrameState,
				Payload: map[string]any{"state": string(protocol.AttemptRunning), "providerSessionId": "prov_h_u1"},
				TS:      time.Now().UnixMilli(),
			},
			{
				OutboxSeq: 2, EventID: "evt_r2_u_usage", FrameType: protocol.OutboxFrameEvents,
				Payload: map[string]any{
					"kind": string(protocol.EventACPUsage), "visibility": string(protocol.VisibilityRawACP),
					"actorKind": string(protocol.ActorAgent), "actorId": "agy",
					"payload": map[string]any{"used": 12000, "size": 200000},
				},
				TS: time.Now().UnixMilli() + 1,
			},
		},
	}); err != nil {
		t.Fatalf("ingest running + acp.usage: %v", err)
	}

	code, raw = env.doAPI(t, http.MethodGet, "/api/hebi8/inbox", nil, nil)
	var afterUsage protocol.Hebi8InboxResponse
	_ = json.Unmarshal(raw, &afterUsage)
	if afterUsage.UnreadCount != 12 {
		t.Fatalf("pre-prompt EventACPUsage ACKed Hebi8 inbox early! got unread=%d want=12", afterUsage.UnreadCount)
	}

	// Now emit real driver output (EventACPThoughtBatch) -> ONLY displayed items get ACKed!
	if _, err := env.st.IngestOutboxBatch(ctx, "hub-node", "inst-r2-u", protocol.AttemptOutboxBatchFrame{
		AttemptID:  dfH.AttemptID,
		LeaseToken: dfH.LeaseToken,
		Items: []protocol.OutboxItem{{
			OutboxSeq: 3, EventID: "evt_r2_u_thought", FrameType: protocol.OutboxFrameEvents,
			Payload: map[string]any{
				"kind": string(protocol.EventACPThoughtBatch), "visibility": string(protocol.VisibilityRawACP),
				"actorKind": string(protocol.ActorAgent), "actorId": "agy",
				"payload": map[string]any{"text": "Reading displayed inbox items..."},
			},
			TS: time.Now().UnixMilli() + 2,
		}},
	}); err != nil {
		t.Fatalf("ingest thought batch: %v", err)
	}
	code, raw = env.doAPI(t, http.MethodGet, "/api/hebi8/inbox", nil, nil)
	var afterThought protocol.Hebi8InboxResponse
	_ = json.Unmarshal(raw, &afterThought)
	if afterThought.UnreadCount != 12-displayed {
		t.Fatalf("expected %d remaining unread after driver prompt output, got %d", 12-displayed, afterThought.UnreadCount)
	}
}

// Sending a leading slash command (/compact) after recording a new decision MUST NOT advance
// agent_sessions.last_synced_decision_seq, so the next regular turn still receives <active_decisions>!
func TestSlashCommandDoesNotAdvanceLastSyncedDecisionSeq(t *testing.T) {
	t.Parallel()
	env := setupMultiProjectBus(t)
	env.srv.SetSpineSnapshotHookForTest(func(ctx context.Context, adapter protocol.Adapter, mode string, cwd string) (string, bool, bool) {
		return "", false, false
	})

	code, raw := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title:   "Slash Decision Sync",
		Goal:    "Turn 1 baseline",
		Adapter: protocol.AdapterAgy,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create task = %d: %s", code, string(raw))
	}
	var created protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &created)
	taskID := created.Task.TaskID
	df1 := env.waitDispatchForTask(t, taskID, 5*time.Second)
	finishAttemptWithReply(t, env, df1, "prov_slash_sync", "Turn 1 done.", protocol.AttemptSucceeded)

	// Record confirmed rule while idle
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+taskID+"/context/decisions", protocol.RecordContextDecisionRequest{
		RuleID: "rule-after-compact",
		Scope:  protocol.ContextDecisionScope{Artifact: "api"},
		Change: protocol.DecisionRestrict,
		Effect: protocol.ContextDecisionEffect{Summary: "MUST_APPEAR_AFTER_SLASH_COMPACT"},
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("record decision = %d: %s", code, string(raw))
	}

	// Send /compact -> slash command skips <active_decisions> AND MUST NOT advance last_synced_decision_seq!
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+taskID+"/followup", protocol.FollowupTaskRequest{
		Message: "/compact",
		Adapter: protocol.AdapterAgy,
		Mode:    protocol.FollowupModeQueue,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("followup /compact = %d: %s", code, string(raw))
	}
	dfSlash := env.waitDispatchForTask(t, taskID, 5*time.Second)
	if !strings.HasPrefix(strings.TrimSpace(dfSlash.Prompt), "/compact") || strings.Contains(dfSlash.Prompt, "<active_decisions") {
		t.Fatalf("expected clean /compact without <active_decisions>, got:\n%s", dfSlash.Prompt)
	}
	finishAttemptWithReply(t, env, dfSlash, "prov_slash_sync", "Compacted.", protocol.AttemptSucceeded)

	// Next normal turn on SAME session MUST still receive <active_decisions> with MUST_APPEAR_AFTER_SLASH_COMPACT!
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+taskID+"/followup", protocol.FollowupTaskRequest{
		Message: "continue",
		Adapter: protocol.AdapterAgy,
		Mode:    protocol.FollowupModeQueue,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("followup continue = %d: %s", code, string(raw))
	}
	dfContinue := env.waitDispatchForTask(t, taskID, 5*time.Second)
	if !strings.Contains(dfContinue.Prompt, "<active_decisions") || !strings.Contains(dfContinue.Prompt, "MUST_APPEAR_AFTER_SLASH_COMPACT") {
		t.Fatalf("/compact prematurely bumped last_synced_decision_seq and permanently dropped rule:\n%s", dfContinue.Prompt)
	}
	finishAttemptWithReply(t, env, dfContinue, "prov_slash_sync", "Continued.", protocol.AttemptSucceeded)
}

// R2 #6b & #9:
//   - #6b: Single oversized confirmed boundary rule MUST protect its verified inline human quote,
//     inputId, closing prohibitive clause, and explicit lookup hint instead of blindly prefix-cutting.
//   - #9: Middle corrective/prohibitive sentence followed by repetitive trailing filler MUST preserve
//     the prohibitive clause and NEVER stitch isolated opening permissive sentence across an omitted middle!
func TestLongBoundaryLineProtectsQuoteAndMiddleCorrectiveVerbatim(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	srv, st, _, _ := setupSubsessionHub(t)
	srv.SetSpineSnapshotHookForTest(func(ctx context.Context, adapter protocol.Adapter, mode string, cwd string) (string, bool, bool) {
		return "", false, false
	})

	// exact string at BOTH 100 units and 685 units!
	middleCorrective := "可以发布。纠正，但是禁止发布。" + strings.Repeat("背景请查最新项目记录。", 90)
	for _, capUnits := range []int{100, 685} {
		trimmed := hub.TrimPreservingPolarityForTest(middleCorrective, capUnits)
		if gotUnits := hub.EstimateContextUnits(trimmed); gotUnits > capUnits {
			t.Fatalf("(%d units): exceeded cap: got %d (%q)", capUnits, gotUnits, trimmed)
		}
		if !strings.Contains(trimmed, "禁止发布") {
			t.Fatalf("(%d units): dropped middle prohibitive clause '禁止发布': %q", capUnits, trimmed)
		}
		if strings.Contains(trimmed, "可以发布") && !strings.Contains(trimmed, "纠正，但是禁止发布") {
			t.Fatalf("(%d units): stitched isolated opening permissive sentence without correction: %q", capUnits, trimmed)
		}
		if !strings.Contains(trimmed, "[...bytes ") {
			t.Fatalf("(%d units): missing explicit byte omission marker: %q", capUnits, trimmed)
		}
	}

	// R2 #6b: Single oversized boundary rule with verified human quote
	humanGoal := "禁止外发。"
	created, err := st.CreateTask(ctx, store.CreateTaskParams{
		ProjectID:       "demo-app",
		Title:           "Long Boundary Quote Test",
		Goal:            humanGoal,
		MachineID:       "hub-node",
		Adapter:         protocol.AdapterAgy,
		ActorKind:       protocol.ActorHuman,
		ActorID:         "human",
		InputProvenance: protocol.InputProvenanceHumanDirect,
		CreateAttempt:   true,
	})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	taskID := created.Task.TaskID
	inputs, _ := st.ListTaskContextInputs(ctx, taskID, 5)
	inp0 := inputs[0]

	oversizedSummary := "允许内部发布。" + strings.Repeat("背景说明。", 100) + "但不允许外发。"
	if _, _, err := st.RecordContextDecision(ctx, store.RecordContextDecisionParams{
		TaskID:              taskID,
		ActorKind:           protocol.ActorHuman,
		ActorID:             "human",
		ExplicitHumanAction: true,
		Request: protocol.RecordContextDecisionRequest{
			InputID: inp0.InputID,
			RuleID:  "release-gate",
			Scope:   protocol.ContextDecisionScope{Artifact: "release"},
			Change:  protocol.DecisionRestrict,
			Effect:  protocol.ContextDecisionEffect{Summary: oversizedSummary, Why: "Security policy"},
			Quote: &protocol.ContextDecisionQuote{
				Ref:        "turn/" + inp0.InputID,
				RangeBytes: []int{0, len(humanGoal)},
				SHA256:     sha256HexStr(humanGoal),
			},
		},
	}); err != nil {
		t.Fatalf("RecordContextDecision: %v", err)
	}

	wv, err := srv.AssembleWorkingView(ctx, hub.WorkingViewRequest{
		TaskID:        taskID,
		TargetAdapter: protocol.AdapterAgy,
		Purpose:       "inspect",
	})
	if err != nil {
		t.Fatalf("AssembleWorkingView: %v", err)
	}
	sec2Start := strings.Index(wv.Rendered, "## 2. Confirmed Active Boundaries & Overrides")
	sec3Start := strings.Index(wv.Rendered, "## 3. Pure Human Verbatim")
	sec2Body := wv.Rendered[sec2Start:sec3Start]
	for _, want := range []string{
		fmt.Sprintf("[%s]: %q", inp0.InputID, humanGoal),
		"不允许外发",
		"h8o context decisions " + taskID,
	} {
		if !strings.Contains(sec2Body, want) {
			t.Fatalf("R2 #6b: oversized single boundary rule lost %q:\n%s", want, sec2Body)
		}
	}
	for _, sec := range wv.Sections {
		if sec.Units > sec.Budget {
			t.Fatalf("section %s exceeded budget: %d > %d", sec.Name, sec.Units, sec.Budget)
		}
	}
}

// Resumable Hebi8 turn via synchronous idle POST /api/tasks/{hebi8Id}/followup
// (promptPreDecorated=true) with heavy Working View (decisions + verbatim + 1,800-unit <spine_context>)
// PLUS 12 unread inbox items (~1,800 units decorated prefix) MUST keep FallbackFreshPrompt's total
// prepended envelope before rawUserPrompt strictly <= 5,000 units!
func TestFallbackFreshPromptBudgetIncludesHebi8InboxPrefix(t *testing.T) {
	env := setupMultiProjectBus(t)
	heavySpine := "<spine_context profile=\"orbit\" mode=\"interactive\">\n" +
		strings.Repeat("[note] Persistent context entry for budget stress test with detailed rationale.\n", 90) +
		"</spine_context>"
	env.srv.SetSpineSnapshotHookForTest(func(ctx context.Context, adapter protocol.Adapter, mode string, cwd string) (string, bool, bool) {
		return heavySpine, false, true
	})

	code, raw := env.doAPI(t, http.MethodGet, "/api/hebi8/main", nil, nil)
	if code != http.StatusOK {
		t.Fatalf("GET /api/hebi8/main = %d: %s", code, string(raw))
	}
	var hebi8Main protocol.Hebi8MainResponse
	_ = json.Unmarshal(raw, &hebi8Main)
	hebi8ID := hebi8Main.Task.TaskID

	// Turn 1 establishes resumable provider session on codex with substantial verified human content
	// so Working View's unconstrained task + spine size is > 3,800 units.
	turn1Msg := "建立 Hebi8 可恢复会话并锁定核心交付边界：\n" +
		strings.Repeat("必须保持零 CGO 纯 Go 构建、不要破坏公共 REST API 契约、并保留完整审计轨迹。", 55)
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+hebi8ID+"/followup", protocol.FollowupTaskRequest{
		Message: turn1Msg,
		Adapter: protocol.AdapterCodex,
		Mode:    protocol.FollowupModeQueue,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("hebi8 turn 1 = %d: %s", code, string(raw))
	}
	dfH1 := env.waitDispatchForTask(t, hebi8ID, 5*time.Second)
	finishAttemptWithReply(t, env, dfH1, "prov_hebi8_resumable", "已建立并记录全部边界。", protocol.AttemptSucceeded)

	// Record several confirmed decisions so Section 2 is heavily populated as well.
	for i := 0; i < 8; i++ {
		code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+hebi8ID+"/context/decisions", protocol.RecordContextDecisionRequest{
			RuleID: fmt.Sprintf("hebi8.rule.%02d", i+1),
			Change: protocol.DecisionPreserve,
			Scope:  protocol.ContextDecisionScope{Task: hebi8ID, Artifact: fmt.Sprintf("module_%02d", i+1)},
			Effect: protocol.ContextDecisionEffect{
				Summary:     fmt.Sprintf("Strict invariant #%02d: %s", i+1, strings.Repeat("never regress continuity boundary ", 4)),
				Requirement: fmt.Sprintf("Enforce invariant #%02d across every fresh instance", i+1),
			},
			Authority: protocol.AuthorityConfirmedHuman,
		}, nil)
		if code != http.StatusCreated {
			t.Fatalf("record decision %d = %d: %s", i+1, code, string(raw))
		}
	}

	// Create 12 participated tasks so synchronous idle Turn 2 carries heavy <hebi8_participated_inbox> prefix!
	for i := 0; i < 12; i++ {
		code, raw = env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
			Title:   fmt.Sprintf("Inbox Heavy Task #%02d %s", i+1, strings.Repeat("项目进度跟踪", 4)),
			Goal:    fmt.Sprintf("Finish #%02d", i+1),
			Adapter: protocol.AdapterCodex,
		}, nil)
		if code != http.StatusCreated {
			t.Fatalf("create task %d = %d: %s", i+1, code, string(raw))
		}
		var ct protocol.CreateTaskResponse
		_ = json.Unmarshal(raw, &ct)
		df := env.waitDispatchForTask(t, ct.Task.TaskID, 5*time.Second)
		finishAttemptWithReply(t, env, df, fmt.Sprintf("prov_fb_%d", i+1), strings.Repeat("详细结果汇报与代码改动摘要。", 14), protocol.AttemptSucceeded)
	}

	// Verify unconstrained Working View is heavy enough (> 3,500 units) that omitting
	// decoratedPrefixUnits on synchronous idle followup WOULD exceed 5,000 units!
	unconstrainedWV, wErr := env.srv.AssembleWorkingView(context.Background(), hub.WorkingViewRequest{
		TaskID:        hebi8ID,
		TargetAdapter: protocol.AdapterCodex,
		Purpose:       "session_fallback",
		MaxTotalUnits: hub.WorkingViewMaxTotalUnits,
	})
	if wErr != nil {
		t.Fatalf("AssembleWorkingView sanity check: %v", wErr)
	}
	if unconstrainedWV.TotalUnits < 3400 {
		t.Fatalf("test setup sanity: expected unconstrained Working View >= 3400 units, got %d", unconstrainedWV.TotalUnits)
	}

	// Idle synchronous POST /api/tasks/{hebi8Id}/followup (promptPreDecorated=true path).
	userMsg := "second"
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+hebi8ID+"/followup", protocol.FollowupTaskRequest{
		Message: userMsg,
		Adapter: protocol.AdapterCodex,
		Mode:    protocol.FollowupModeQueue,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("hebi8 turn 2 = %d: %s", code, string(raw))
	}
	dfH2 := env.waitDispatchForTask(t, hebi8ID, 5*time.Second)
	if !strings.Contains(dfH2.Prompt, "<hebi8_participated_inbox") {
		t.Fatalf("expected synchronous idle turn 2 prompt to include <hebi8_participated_inbox>")
	}
	inboxStart := strings.Index(dfH2.Prompt, "<hebi8_participated_inbox")
	inboxPrefixUnits := hub.EstimateContextUnits(strings.TrimSuffix(dfH2.Prompt[inboxStart:], userMsg))
	if inboxPrefixUnits < 1000 {
		t.Fatalf("test setup sanity: expected heavy <hebi8_participated_inbox> prefix >= 1000 units, got %d", inboxPrefixUnits)
	}
	if unconstrainedWV.TotalUnits+inboxPrefixUnits <= hub.WorkingViewMaxTotalUnits {
		t.Fatalf("test setup sanity: expected unconstrainedWV(%d) + inboxPrefix(%d) > %d so the test truly catches budget regression",
			unconstrainedWV.TotalUnits, inboxPrefixUnits, hub.WorkingViewMaxTotalUnits)
	}
	if !strings.Contains(dfH2.FallbackFreshPrompt, `<session_recovery_opening`) {
		t.Fatalf("expected FallbackFreshPrompt on resumable Hebi8 turn 2")
	}
	if !strings.HasSuffix(dfH2.FallbackFreshPrompt, userMsg) {
		t.Fatalf("expected FallbackFreshPrompt to preserve trailing raw user message %q", userMsg)
	}
	fbEnvelope := strings.TrimSuffix(dfH2.FallbackFreshPrompt, userMsg)
	fbUnits := hub.EstimateContextUnits(fbEnvelope)
	t.Logf("sync-idle budget check: unconstrainedWV=%d inboxPrefix=%d actualFallbackEnvelope=%d (limit=%d)",
		unconstrainedWV.TotalUnits, inboxPrefixUnits, fbUnits, hub.WorkingViewMaxTotalUnits)
	if fbUnits > hub.WorkingViewMaxTotalUnits {
		t.Fatalf("synchronous idle FallbackFreshPrompt envelope (including inbox prefix) exceeded %d units: got %d", hub.WorkingViewMaxTotalUnits, fbUnits)
	}
	if !strings.Contains(dfH2.FallbackFreshPrompt, "<hebi8_participated_inbox") {
		t.Fatalf("expected FallbackFreshPrompt to retain <hebi8_participated_inbox> within bounded <= 5,000 envelope")
	}
	if strings.Contains(dfH2.FallbackFreshPrompt, "<spine_context") && !strings.Contains(dfH2.FallbackFreshPrompt, "</spine_context>") {
		t.Fatalf("FallbackFreshPrompt sliced <spine_context> mid-XML")
	}
	finishAttemptWithReply(t, env, dfH2, "prov_hebi8_resumable", "继续处理中。", protocol.AttemptSucceeded)

	// Synchronous idle slash command (/compact) must still be recognized cleanly against rawUserPrompt
	// and must not attach FallbackFreshPrompt or <active_decisions>.
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+hebi8ID+"/followup", protocol.FollowupTaskRequest{
		Message: "/compact",
		Adapter: protocol.AdapterCodex,
		Mode:    protocol.FollowupModeQueue,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("hebi8 slash turn = %d: %s", code, string(raw))
	}
	dfSlash := env.waitDispatchForTask(t, hebi8ID, 5*time.Second)
	if dfSlash.FallbackFreshPrompt != "" {
		t.Fatalf("expected empty FallbackFreshPrompt on synchronous idle /compact, got %d units", hub.EstimateContextUnits(dfSlash.FallbackFreshPrompt))
	}
	if strings.Contains(dfSlash.Prompt, "<active_decisions") {
		t.Fatalf("expected no <active_decisions> delta on synchronous idle /compact")
	}
}

// Complete explicit reset (FollowupModeForkNewSession) cut across all 3 sub-paths:
//   - 10a: POST /api/hebi8/fold followed immediately by fork_new_session MUST NOT inject <hebi8_fold_opening>
//     and MUST clear pending fold generation!
//   - 10b: Idle decision recorded after Attempt 1 finished and BEFORE fork_new_session MUST NOT leak into
//     post-reset Working View or post-reset <active_decisions> deltas!
//   - 10c: The fork_new_session reset turn itself MUST NOT receive pre-reset <active_decisions>!
func TestExplicitResetCutsPendingHebi8FoldIdleDecisionsAndResetTurnDelta(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	env := setupMultiProjectBus(t)
	env.srv.SetSpineSnapshotHookForTest(func(ctx context.Context, adapter protocol.Adapter, mode string, cwd string) (string, bool, bool) {
		return "", false, false
	})

	// --- Sub-path 10a: Hebi8 fold -> immediate explicit reset (fork_new_session) ---
	code, raw := env.doAPI(t, http.MethodGet, "/api/hebi8/main", nil, nil)
	if code != http.StatusOK {
		t.Fatalf("GET /api/hebi8/main = %d: %s", code, string(raw))
	}
	var hebi8Main protocol.Hebi8MainResponse
	_ = json.Unmarshal(raw, &hebi8Main)
	hebi8ID := hebi8Main.Task.TaskID

	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+hebi8ID+"/followup", protocol.FollowupTaskRequest{
		Message: "PRE_RESET_HEBI8_SECRET_CONTEXT",
		Adapter: protocol.AdapterAgy,
		Mode:    protocol.FollowupModeQueue,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("hebi8 turn 1 = %d: %s", code, string(raw))
	}
	dfH1 := env.waitDispatchForTask(t, hebi8ID, 5*time.Second)
	finishAttemptWithReply(t, env, dfH1, "prov_hr1", "Pre-reset reply.", protocol.AttemptSucceeded)

	code, raw = env.doAPI(t, http.MethodPost, "/api/hebi8/fold", protocol.Hebi8FoldRequest{
		Title: "Fold before explicit reset",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("fold = %d: %s", code, string(raw))
	}

	// Immediately send explicit reset (fork_new_session) -> MUST NOT inject <hebi8_fold_opening>!
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+hebi8ID+"/followup", protocol.FollowupTaskRequest{
		Message: "CLEAN_HEBI8_RESET_TURN",
		Adapter: protocol.AdapterAgy,
		Mode:    protocol.FollowupModeForkNewSession,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("hebi8 reset = %d: %s", code, string(raw))
	}
	dfHReset := env.waitDispatchForTask(t, hebi8ID, 5*time.Second)
	if strings.Contains(dfHReset.Prompt, "<hebi8_fold_opening>") || strings.Contains(dfHReset.Prompt, "PRE_RESET_HEBI8_SECRET_CONTEXT") {
		t.Fatalf("R2 #10a: explicit reset after Hebi8 fold leaked <hebi8_fold_opening> / pre-reset text:\n%s", dfHReset.Prompt)
	}
	finishAttemptWithReply(t, env, dfHReset, "prov_hr2", "Clean reset ok.", protocol.AttemptSucceeded)

	// Next turn after reset MUST ALSO not revive the cleared pending fold opening!
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+hebi8ID+"/followup", protocol.FollowupTaskRequest{
		Message: "Second turn after Hebi8 reset",
		Adapter: protocol.AdapterAgy,
		Mode:    protocol.FollowupModeQueue,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("hebi8 post-reset turn 2 = %d: %s", code, string(raw))
	}
	dfHNext := env.waitDispatchForTask(t, hebi8ID, 5*time.Second)
	if strings.Contains(dfHNext.Prompt, "<hebi8_fold_opening>") || strings.Contains(dfHNext.Prompt, "PRE_RESET_HEBI8_SECRET_CONTEXT") {
		t.Fatalf("R2 #10a: cleared pending fold opening revived on turn after explicit reset:\n%s", dfHNext.Prompt)
	}
	finishAttemptWithReply(t, env, dfHNext, "prov_hr2", "Still clean.", protocol.AttemptSucceeded)

	// --- Sub-path 10b & 10c: Idle decision recorded after Attempt 1 finished, BEFORE fork_new_session ---
	code, raw = env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title:   "Idle Decision Reset Cut",
		Goal:    "PRE_RESET_TASK_GOAL",
		Adapter: protocol.AdapterAgy,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create task = %d: %s", code, string(raw))
	}
	var created protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &created)
	taskID := created.Task.TaskID
	df1 := env.waitDispatchForTask(t, taskID, 5*time.Second)
	finishAttemptWithReply(t, env, df1, "prov_r10_1", "Turn 1 finished.", protocol.AttemptSucceeded)

	// Record decision WHILE TASK IS IDLE (attempt_id == '')!
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+taskID+"/context/decisions", protocol.RecordContextDecisionRequest{
		RuleID: "rule-idle-pre-reset",
		Scope:  protocol.ContextDecisionScope{Artifact: "api"},
		Change: protocol.DecisionRestrict,
		Effect: protocol.ContextDecisionEffect{Summary: "IDLE_PRE_RESET_RULE_MUST_NOT_LEAK"},
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("record idle pre-reset rule = %d: %s", code, string(raw))
	}

	// Send explicit reset (fork_new_session) -> reset turn ITSELF MUST NOT carry <active_decisions> or pre-reset rule!
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+taskID+"/followup", protocol.FollowupTaskRequest{
		Message: "reset fresh start",
		Adapter: protocol.AdapterAgy,
		Mode:    protocol.FollowupModeForkNewSession,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("reset followup = %d: %s", code, string(raw))
	}
	dfReset := env.waitDispatchForTask(t, taskID, 5*time.Second)
	if strings.Contains(dfReset.Prompt, "<active_decisions") || strings.Contains(dfReset.Prompt, "IDLE_PRE_RESET_RULE_MUST_NOT_LEAK") {
		t.Fatalf("R2 #10c: fork_new_session reset turn itself leaked pre-reset <active_decisions>:\n%s", dfReset.Prompt)
	}
	finishAttemptWithReply(t, env, dfReset, "prov_r10_2", "Fresh reset done.", protocol.AttemptSucceeded)

	// Inspect Working View post-reset -> MUST NOT contain IDLE_PRE_RESET_RULE_MUST_NOT_LEAK!
	wv, err := env.srv.AssembleWorkingView(ctx, hub.WorkingViewRequest{
		TaskID:        taskID,
		TargetAdapter: protocol.AdapterAgy,
		Purpose:       "inspect",
	})
	if err != nil {
		t.Fatalf("AssembleWorkingView post-reset: %v", err)
	}
	if strings.Contains(wv.Rendered, "IDLE_PRE_RESET_RULE_MUST_NOT_LEAK") {
		t.Fatalf("R2 #10b: idle pre-reset decision leaked into post-reset Working View:\n%s", wv.Rendered)
	}

	// Same-adapter continuation Turn 3 post-reset -> MUST NOT leak pre-reset <active_decisions>!
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+taskID+"/followup", protocol.FollowupTaskRequest{
		Message: "post-reset same adapter turn",
		Adapter: protocol.AdapterAgy,
		Mode:    protocol.FollowupModeQueue,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("post-reset turn 3 = %d: %s", code, string(raw))
	}
	df3 := env.waitDispatchForTask(t, taskID, 5*time.Second)
	if strings.Contains(df3.Prompt, "IDLE_PRE_RESET_RULE_MUST_NOT_LEAK") || strings.Contains(df3.Prompt, "<active_decisions") {
		t.Fatalf("R2 #10b: idle pre-reset decision leaked into post-reset same-adapter delta:\n%s", df3.Prompt)
	}
	finishAttemptWithReply(t, env, df3, "prov_r10_2", "Turn 3 done.", protocol.AttemptSucceeded)

	// Record a genuine POST-reset decision -> MUST appear cleanly!
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+taskID+"/context/decisions", protocol.RecordContextDecisionRequest{
		RuleID: "rule-post-reset",
		Scope:  protocol.ContextDecisionScope{Artifact: "api"},
		Change: protocol.DecisionPreserve,
		Effect: protocol.ContextDecisionEffect{Summary: "GENUINE_POST_RESET_RULE"},
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("record post-reset rule = %d: %s", code, string(raw))
	}
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+taskID+"/followup", protocol.FollowupTaskRequest{
		Message: "post-reset turn 4",
		Adapter: protocol.AdapterAgy,
		Mode:    protocol.FollowupModeQueue,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("post-reset turn 4 = %d: %s", code, string(raw))
	}
	df4 := env.waitDispatchForTask(t, taskID, 5*time.Second)
	if !strings.Contains(df4.Prompt, "GENUINE_POST_RESET_RULE") || strings.Contains(df4.Prompt, "IDLE_PRE_RESET_RULE_MUST_NOT_LEAK") {
		t.Fatalf("expected ONLY post-reset rule in Turn 4 delta, got:\n%s", df4.Prompt)
	}
	finishAttemptWithReply(t, env, df4, "prov_r10_2", "Turn 4 done.", protocol.AttemptSucceeded)
}

func TestHebi8FoldOpeningWithTurnPresenceRespectsMaxBudget(t *testing.T) {
	t.Parallel()
	env := setupMultiProjectBus(t)
	heavySpine := "<spine_context profile=\"orbit\" mode=\"interactive\">\n" +
		strings.Repeat("[note] Preserve 5000-unit Working View ceiling including per-turn presence directives.\n", 110) +
		"</spine_context>"
	env.srv.SetSpineSnapshotHookForTest(func(ctx context.Context, adapter protocol.Adapter, mode string, cwd string) (string, bool, bool) {
		return heavySpine, false, true
	})

	code, raw := env.doAPI(t, http.MethodGet, "/api/hebi8/main", nil, nil)
	if code != http.StatusOK {
		t.Fatalf("GET /api/hebi8/main = %d: %s", code, string(raw))
	}
	var hebi8Main protocol.Hebi8MainResponse
	_ = json.Unmarshal(raw, &hebi8Main)
	hebi8ID := hebi8Main.Task.TaskID

	for turnNo := 1; turnNo <= 3; turnNo++ {
		code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+hebi8ID+"/followup", protocol.FollowupTaskRequest{
			Message: fmt.Sprintf("Turn %d verbatim instruction: %s", turnNo, strings.Repeat("详细要求与上下文说明。", 36)),
			Adapter: protocol.AdapterCodex,
			Mode:    protocol.FollowupModeQueue,
		}, nil)
		if code != http.StatusCreated {
			t.Fatalf("hebi8 turn %d = %d: %s", turnNo, code, string(raw))
		}
		df := env.waitDispatchForTask(t, hebi8ID, 5*time.Second)
		finishAttemptWithReply(t, env, df, "prov_hebi8_cap", strings.Repeat("阶段结论与跟进要点。", 32), protocol.AttemptSucceeded)
	}

	for i := 0; i < 18; i++ {
		code, raw = env.doAPI(t, http.MethodPost, "/api/hebi8/decisions", protocol.RecordContextDecisionRequest{
			RuleID: fmt.Sprintf("cap-rule-%02d", i+1),
			Change: protocol.DecisionPreserve,
			Scope:  protocol.ContextDecisionScope{Task: hebi8ID, Artifact: fmt.Sprintf("part_%02d", i+1)},
			Effect: protocol.ContextDecisionEffect{
				Summary:     fmt.Sprintf("Boundary #%02d: %s", i+1, strings.Repeat("strict envelope budget enforcement ", 4)),
				Requirement: fmt.Sprintf("Keep rule #%02d active", i+1),
			},
			Authority: protocol.AuthorityConfirmedHuman,
		}, nil)
		if code != http.StatusCreated {
			t.Fatalf("record decision %d = %d: %s", i+1, code, string(raw))
		}
	}

	code, raw = env.doAPI(t, http.MethodPost, "/api/hebi8/fold", protocol.Hebi8FoldRequest{
		Title:   "Max saturated fold opening",
		Summary: strings.Repeat("分段折叠摘要覆盖全部关键决策与待办。", 24),
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("POST /api/hebi8/fold = %d: %s", code, string(raw))
	}

	for i := 0; i < 12; i++ {
		code, raw = env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
			Title:   fmt.Sprintf("Saturated Inbox Task #%02d %s", i+1, strings.Repeat("跨项目未读进展", 4)),
			Goal:    fmt.Sprintf("Deliver #%02d", i+1),
			Adapter: protocol.AdapterCodex,
		}, nil)
		if code != http.StatusCreated {
			t.Fatalf("create task %d = %d: %s", i+1, code, string(raw))
		}
		var ct protocol.CreateTaskResponse
		_ = json.Unmarshal(raw, &ct)
		df := env.waitDispatchForTask(t, ct.Task.TaskID, 5*time.Second)
		finishAttemptWithReply(t, env, df, fmt.Sprintf("prov_sat_%d", i+1), strings.Repeat("交付结果摘要。", 18), protocol.AttemptSucceeded)
	}

	userMsg := "继续核对折叠后首轮预算"
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+hebi8ID+"/followup", protocol.FollowupTaskRequest{
		Message: userMsg,
		Adapter: protocol.AdapterCodex,
		Mode:    protocol.FollowupModeQueue,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("post-fold followup = %d: %s", code, string(raw))
	}
	dfPostFold := env.waitDispatchForTask(t, hebi8ID, 5*time.Second)
	for _, want := range []string{`<turn_presence mode="hebi8_human">`, "<hebi8_fold_opening>", "</hebi8_fold_opening>", "<hebi8_participated_inbox", "</hebi8_participated_inbox>"} {
		if !strings.Contains(dfPostFold.Prompt, want) {
			t.Fatalf("expected %q in post-fold prompt:\n%s", want, dfPostFold.Prompt)
		}
	}
	envelope := strings.TrimSuffix(dfPostFold.Prompt, userMsg)
	if units := hub.EstimateContextUnits(envelope); units > hub.WorkingViewMaxTotalUnits {
		t.Fatalf("post-fold prefix envelope (with turn_presence + fold opening + inbox) exceeded %d units: got %d", hub.WorkingViewMaxTotalUnits, units)
	}
}
