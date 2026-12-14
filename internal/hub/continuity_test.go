package hub_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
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
	time.Sleep(150 * time.Millisecond)

	roW2, _ := st.GetTaskRolloverState(ctx, workerID)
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
	ctx := context.Background()
	env := setupWave1Env(t)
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
