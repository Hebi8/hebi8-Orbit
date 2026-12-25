package hub_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

func TestReviewGateRevisionApproveAndEscalationCircuitBreaker(t *testing.T) {
	t.Parallel()
	env := setupMultiProjectBus(t)
	col := newDispatchCollector(env)
	ctx := context.Background()

	// Create Parent P and an observer task for WakeGate review:<worker>=approved check.
	code, raw := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title: "Review Gate Parent",
		Goal:  "Coordinate reviewed worker",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create parent = %d: %s", code, string(raw))
	}
	var parent protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &parent)
	dfP1 := col.waitTask(t, parent.Task.TaskID, 5*time.Second)
	finishAttemptWithReply(t, env, dfP1, "prov_p_1", "ready for workers", protocol.AttemptSucceeded)

	code, raw = env.doAPI(t, http.MethodPost, "/api/projects/billing-app/tasks", protocol.CreateTaskRequest{
		Title: "Gate Observer",
		Goal:  "Wait for review approval gate",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create observer = %d: %s", code, string(raw))
	}
	var observer protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &observer)
	dfObs := col.waitTask(t, observer.Task.TaskID, 5*time.Second)
	finishAttemptWithReply(t, env, dfObs, "prov_obs_1", "idle observer", protocol.AttemptSucceeded)

	// 1. Spawn Worker W1 with ReviewGate (maxRounds=2, explicit Rubric).
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+parent.Task.TaskID+"/children", protocol.CreateChildTaskRequest{
		Title:        "Reviewed Worker 1",
		Role:         "backend",
		Goal:         "Implement auth middleware",
		SettlePolicy: "immediate",
		ReviewGate: &protocol.ReviewGateSpec{
			Adapter:   protocol.AdapterAgy,
			Rubric:    "Must validate JWT expiry and include nil-guard tests",
			MaxRounds: 2,
		},
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create reviewed worker 1 = %d: %s", code, string(raw))
	}
	var w1 protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &w1)
	dfW1R1 := col.waitTask(t, w1.Task.TaskID, 5*time.Second)

	// Arm a WakeGate listening on endogenous fact review:<W1>=approved!
	code, raw = env.doAPI(t, http.MethodPost, "/api/v1/bus/gates", map[string]any{
		"target_mailbox": observer.Task.TaskID,
		"title":          "Deploy after review",
		"required_facts": []string{"review:" + w1.Task.TaskID + "=approved"},
		"wake_prompt":    "REVIEW_GATE_UNLOCKED_PROCEED",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create review wake_gate = %d: %s", code, string(raw))
	}

	// Normal @parent bus-say while review_gate is locked MUST NOT wake Parent!
	code, raw = env.doRunnerDelegate(t, "bus-say", map[string]any{
		"callerTaskId":    w1.Task.TaskID,
		"callerAttemptId": dfW1R1.AttemptID,
		"to":              "@parent",
		"priority":        "normal",
		"body":            "Interim worker note while review_gate active",
	})
	if code != http.StatusOK {
		t.Fatalf("worker normal @parent under review_gate = %d: %s", code, string(raw))
	}
	col.assertNoTask(t, parent.Task.TaskID, 300*time.Millisecond)

	// Worker finishes round 1 -> Parent MUST NOT wake; Hub spawns sibling Reviewer R1 (depth=1)!
	finishAttemptWithReply(t, env, dfW1R1, "prov_w1_1", "Draft auth middleware v1", protocol.AttemptSucceeded)
	dfRevR1 := col.waitFor(t, 5*time.Second, func(df protocol.AttemptDispatchFrame) bool {
		return df.TaskID != parent.Task.TaskID && df.TaskID != w1.Task.TaskID && df.TaskID != observer.Task.TaskID
	}, "sibling reviewer round 1")
	reviewerTaskID := dfRevR1.TaskID
	revTask, err := env.st.GetTask(ctx, reviewerTaskID)
	if err != nil {
		t.Fatalf("get reviewer task: %v", err)
	}
	if revTask.ParentTaskID != parent.Task.TaskID || revTask.DelegatedRole != "reviewer" {
		t.Fatalf("expected depth-1 sibling reviewer under parent %s, got parent=%q role=%q", parent.Task.TaskID, revTask.ParentTaskID, revTask.DelegatedRole)
	}
	if !strings.Contains(dfRevR1.Prompt, "Must validate JWT expiry") || !strings.Contains(dfRevR1.Prompt, "Draft auth middleware v1") {
		t.Fatalf("expected reviewer round 1 prompt to contain rubric & worker output, got:\n%s", dfRevR1.Prompt)
	}
	col.assertNoTask(t, parent.Task.TaskID, 300*time.Millisecond)

	// Reviewer round 1 returns changes_requested -> Parent STILL gets 0 wakeups, Worker W1 gets revision prompt!
	finishAttemptWithReply(t, env, dfRevR1, "prov_rev_1",
		"Looks mostly good, one gap.\n<review_verdict status=\"changes_requested\">Add JWT exp claim check and unit test</review_verdict>",
		protocol.AttemptSucceeded)
	dfW1R2 := col.waitTask(t, w1.Task.TaskID, 5*time.Second)
	if !strings.Contains(dfW1R2.Prompt, "Add JWT exp claim check and unit test") || !strings.Contains(dfW1R2.Prompt, "Must validate JWT expiry") {
		t.Fatalf("expected worker round 2 prompt to contain critique & rubric, got:\n%s", dfW1R2.Prompt)
	}
	col.assertNoTask(t, parent.Task.TaskID, 300*time.Millisecond)

	// Worker finishes round 2 -> SAME sibling Reviewer R1 receives round 2!
	finishAttemptWithReply(t, env, dfW1R2, "prov_w1_1", "Fixed JWT exp check and added 4 unit tests", protocol.AttemptSucceeded)
	dfRevR2 := col.waitTask(t, reviewerTaskID, 5*time.Second)
	if !strings.Contains(dfRevR2.Prompt, "Round 2/2") || !strings.Contains(dfRevR2.Prompt, "Fixed JWT exp check") {
		t.Fatalf("expected reused reviewer round 2 prompt, got:\n%s", dfRevR2.Prompt)
	}

	// Reviewer round 2 approves -> Parent wakes with [Review Gate: CONVERGED by <R1> (round 2) · 待主线程终验] AND Observer WakeGate triggers!
	finishAttemptWithReply(t, env, dfRevR2, "prov_rev_1",
		"<review_verdict status=\"approved\">Clean implementation and tests pass</review_verdict>",
		protocol.AttemptSucceeded)

	dfPApproved := col.waitTask(t, parent.Task.TaskID, 5*time.Second)
	wantBadge := fmt.Sprintf("[Review Gate: CONVERGED by %s (round 2) · 待主线程终验]", reviewerTaskID)
	if !strings.Contains(dfPApproved.Prompt, wantBadge) || !strings.Contains(dfPApproved.Prompt, "bus_read") || strings.Contains(dfPApproved.Prompt, "Fixed JWT exp check") {
		t.Fatalf("expected reference-only parent prompt with %q and no summary injection, got:\n%s", wantBadge, dfPApproved.Prompt)
	}
	finishAttemptWithReply(t, env, dfPApproved, "prov_p_1", "accepted approved worker", protocol.AttemptSucceeded)

	dfObsWake := col.waitTask(t, observer.Task.TaskID, 5*time.Second)
	if !strings.Contains(dfObsWake.Prompt, "REVIEW_GATE_UNLOCKED_PROCEED") {
		t.Fatalf("expected WakeGate observer woken by review:%s=approved, got:\n%s", w1.Task.TaskID, dfObsWake.Prompt)
	}
	finishAttemptWithReply(t, env, dfObsWake, "prov_obs_1", "observer ran", protocol.AttemptSucceeded)

	// 2. Direct escalation circuit breaker (arbiter disabled) after 2 consecutive rejections (maxRounds=2):
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+parent.Task.TaskID+"/children", protocol.CreateChildTaskRequest{
		Title:        "Reviewed Worker 2",
		Role:         "frontend",
		Goal:         "Build responsive grid",
		SettlePolicy: "immediate",
		ReviewGate: &protocol.ReviewGateSpec{
			Adapter:   protocol.AdapterAgy,
			Rubric:    "Zero layout shift",
			MaxRounds: 2,
			Arbiter:   &protocol.ReviewArbiterSpec{Disabled: true},
		},
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create reviewed worker 2 = %d: %s", code, string(raw))
	}
	var w2 protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &w2)
	dfW2R1 := col.waitTask(t, w2.Task.TaskID, 5*time.Second)

	// Round 1 reject
	finishAttemptWithReply(t, env, dfW2R1, "prov_w2", "grid attempt 1", protocol.AttemptSucceeded)
	dfRev2R1 := col.waitFor(t, 5*time.Second, func(df protocol.AttemptDispatchFrame) bool {
		return df.TaskID != parent.Task.TaskID && df.TaskID != w2.Task.TaskID && df.TaskID != reviewerTaskID
	}, "reviewer 2 round 1")
	rev2ID := dfRev2R1.TaskID
	finishAttemptWithReply(t, env, dfRev2R1, "prov_rev2", "<review_verdict status=\"changes_requested\">Still shifts on mobile</review_verdict>", protocol.AttemptSucceeded)

	// Round 2 reject -> escalates to Parent!
	dfW2R2 := col.waitTask(t, w2.Task.TaskID, 5*time.Second)
	finishAttemptWithReply(t, env, dfW2R2, "prov_w2", "grid attempt 2", protocol.AttemptSucceeded)
	dfRev2R2 := col.waitTask(t, rev2ID, 5*time.Second)
	finishAttemptWithReply(t, env, dfRev2R2, "prov_rev2", "<review_verdict status=\"changes_requested\">Still broken on narrow viewport</review_verdict>", protocol.AttemptSucceeded)

	dfPEscalated := col.waitTask(t, parent.Task.TaskID, 5*time.Second)
	if !strings.Contains(dfPEscalated.Prompt, "[Review Gate: ESCALATED after 2 round(s)]") ||
		!strings.Contains(dfPEscalated.Prompt, "bus_read") ||
		strings.Contains(dfPEscalated.Prompt, "Still broken on narrow viewport") {
		t.Fatalf("expected reference-only parent prompt with ESCALATED badge and no summary injection, got:\n%s", dfPEscalated.Prompt)
	}
	// Verify Worker 2 does NOT get a 3rd round!
	col.assertNoTask(t, w2.Task.TaskID, 300*time.Millisecond)
	finishAttemptWithReply(t, env, dfPEscalated, "prov_p_1", "parent will resolve", protocol.AttemptSucceeded)
}

func TestLongReviewVerdictSteerAndReviewerDelete(t *testing.T) {
	t.Parallel()
	env := setupMultiProjectBus(t)
	col := newDispatchCollector(env)
	ctx := context.Background()

	code, raw := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title: "Review Parent",
		Goal:  "Manage reviewed workers",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create parent = %d: %s", code, string(raw))
	}
	var parent protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &parent)
	dfP1 := col.waitTask(t, parent.Task.TaskID, 5*time.Second)
	finishAttemptWithReply(t, env, dfP1, "prov_r1p", "parent idle", protocol.AttemptSucceeded)

	// 1. Long Reviewer report (>4500 runes) with trailing <review_verdict status="approved"/>
	//    AND verify reviewer_task_id is already bound in SQLite BEFORE attempt.dispatch reaches Runner!
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+parent.Task.TaskID+"/children", protocol.CreateChildTaskRequest{
		Title:        "Long Verdict Worker",
		Role:         "backend",
		Goal:         "Implement parser",
		SettlePolicy: "immediate",
		ReviewGate: &protocol.ReviewGateSpec{
			Adapter:   protocol.AdapterAgy,
			Rubric:    "Zero panics on malformed inputs",
			MaxRounds: 2,
		},
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create worker 1 = %d: %s", code, string(raw))
	}
	var w1 protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &w1)
	dfW1 := col.waitTask(t, w1.Task.TaskID, 5*time.Second)
	finishAttemptWithReply(t, env, dfW1, "prov_r1w1", "parser ready", protocol.AttemptSucceeded)

	dfRev1 := col.waitFor(t, 5*time.Second, func(df protocol.AttemptDispatchFrame) bool {
		return df.TaskID != parent.Task.TaskID && df.TaskID != w1.Task.TaskID
	}, "reviewer 1 round 1")
	gateBeforeFinish, found, err := env.st.GetReviewGateByWorker(ctx, w1.Task.TaskID)
	if err != nil || !found {
		t.Fatalf("GetReviewGateByWorker: found=%v err=%v", found, err)
	}
	if gateBeforeFinish.ReviewerTaskID != dfRev1.TaskID || gateBeforeFinish.PendingStep != "" {
		t.Fatalf("expected reviewer_task_id=%s bound and pending_step cleared BEFORE dispatch, got reviewer=%q pending=%q",
			dfRev1.TaskID, gateBeforeFinish.ReviewerTaskID, gateBeforeFinish.PendingStep)
	}

	longPrefix := strings.Repeat("详细的逐行静态与动态审查报告正文内容。", 260) // > 4600 runes
	if len([]rune(longPrefix)) <= 4500 {
		t.Fatalf("expected longPrefix > 4500 runes, got %d", len([]rune(longPrefix)))
	}
	longApprovalReply := longPrefix + "\n<review_verdict status=\"approved\"/>"
	finishAttemptWithReply(t, env, dfRev1, "prov_r1rev1", longApprovalReply, protocol.AttemptSucceeded)

	dfPApproved := col.waitTask(t, parent.Task.TaskID, 5*time.Second)
	wantBadge := fmt.Sprintf("[Review Gate: CONVERGED by %s (round 1) · 待主线程终验]", dfRev1.TaskID)
	if !strings.Contains(dfPApproved.Prompt, wantBadge) {
		t.Fatalf("expected long >4500-rune report with trailing approved tag to approve gate (%q), got:\n%s", wantBadge, dfPApproved.Prompt)
	}
	finishAttemptWithReply(t, env, dfPApproved, "prov_r1p", "accepted", protocol.AttemptSucceeded)

	// 2. Human Steer (mode="steer") during Worker Round 2 MUST NOT escalate review gate;
	//    replacement attempt succeeds and proceeds to Reviewer Round 2 approval!
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+parent.Task.TaskID+"/children", protocol.CreateChildTaskRequest{
		Title:        "Steered Worker",
		Role:         "backend",
		Goal:         "Implement rate limiter",
		SettlePolicy: "immediate",
		ReviewGate: &protocol.ReviewGateSpec{
			Adapter:   protocol.AdapterAgy,
			Rubric:    "Must handle burst & empty key",
			MaxRounds: 2,
		},
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create worker 2 = %d: %s", code, string(raw))
	}
	var w2 protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &w2)
	dfW2R1 := col.waitTask(t, w2.Task.TaskID, 5*time.Second)
	finishAttemptWithReply(t, env, dfW2R1, "prov_r1w2", "v1 rate limiter", protocol.AttemptSucceeded)

	dfRev2R1 := col.waitFor(t, 5*time.Second, func(df protocol.AttemptDispatchFrame) bool {
		return df.TaskID != parent.Task.TaskID && df.TaskID != w2.Task.TaskID && df.TaskID != dfRev1.TaskID
	}, "reviewer 2 round 1")
	rev2ID := dfRev2R1.TaskID
	finishAttemptWithReply(t, env, dfRev2R1, "prov_r1rev2",
		"<review_verdict status=\"changes_requested\">Handle empty bucket key</review_verdict>",
		protocol.AttemptSucceeded)

	dfW2R2 := col.waitTask(t, w2.Task.TaskID, 5*time.Second)
	// Transition Round 2 attempt into AttemptRunning so Steer uses the live-attempt cancel path.
	now := time.Now().UnixMilli()
	sendRunnerJSON(t, ctx, env.runnerConn, protocol.AttemptOutboxBatchFrame{
		Type:       protocol.RunnerMsgOutboxBatch,
		AttemptID:  dfW2R2.AttemptID,
		LeaseToken: dfW2R2.LeaseToken,
		Items: []protocol.OutboxItem{{
			OutboxSeq: 1,
			EventID:   "evt_run_" + dfW2R2.AttemptID,
			FrameType: protocol.OutboxFrameState,
			Payload:   map[string]any{"state": string(protocol.AttemptRunning)},
			TS:        now,
		}},
	})
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		att, err := env.st.GetAttemptRecord(ctx, dfW2R2.AttemptID)
		if err == nil && att.State == protocol.AttemptRunning {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	// Human sends Steer on Worker Round 2!
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+w2.Task.TaskID+"/followup", protocol.FollowupTaskRequest{
		Message: "Also add burst cap telemetry",
		Mode:    protocol.FollowupModeSteer,
	}, nil)
	if code != http.StatusAccepted {
		t.Fatalf("steer worker round 2 = %d: %s", code, string(raw))
	}
	// Runner acknowledges cancellation of dfW2R2.
	sendRunnerJSON(t, ctx, env.runnerConn, protocol.AttemptOutboxBatchFrame{
		Type:       protocol.RunnerMsgOutboxBatch,
		AttemptID:  dfW2R2.AttemptID,
		LeaseToken: dfW2R2.LeaseToken,
		Items: []protocol.OutboxItem{{
			OutboxSeq: 2,
			EventID:   "evt_steer_cancel_" + dfW2R2.AttemptID,
			FrameType: protocol.OutboxFrameState,
			Payload:   map[string]any{"state": string(protocol.AttemptCancelled), "errorDetail": "steered"},
			TS:        now + 10,
		}},
	})

	// Hub MUST NOT escalate review gate; it auto-dispatches steered replacement attempt on Worker W2!
	dfW2R2Steered := col.waitTask(t, w2.Task.TaskID, 5*time.Second)
	if !strings.Contains(dfW2R2Steered.Prompt, "Also add burst cap telemetry") {
		t.Fatalf("expected steered replacement attempt prompt, got:\n%s", dfW2R2Steered.Prompt)
	}
	col.assertNoTask(t, parent.Task.TaskID, 300*time.Millisecond)
	gateMidSteer, found, err := env.st.GetReviewGateByWorker(ctx, w2.Task.TaskID)
	if err != nil || !found || gateMidSteer.State != "revising" {
		t.Fatalf("expected review gate to stay revising across human steer, got found=%v state=%q err=%v", found, gateMidSteer.State, err)
	}

	// 3. Delete idle Reviewer rev2ID while gate is 'revising' -> gate MUST NOT be deleted or bypassed;
	//    when Worker finishes Round 2, Hub spawns a FRESH Reviewer rev2Replacement!
	code, raw = env.doAPI(t, http.MethodDelete, "/api/tasks/"+rev2ID, nil, nil)
	if code != http.StatusOK {
		t.Fatalf("delete idle reviewer during revising = %d: %s", code, string(raw))
	}
	gateAfterDel, found, err := env.st.GetReviewGateByWorker(ctx, w2.Task.TaskID)
	if err != nil || !found || gateAfterDel.State != "revising" || gateAfterDel.ReviewerTaskID != "" {
		t.Fatalf("expected review gate preserved in revising with empty reviewer_task_id after reviewer delete, got found=%v gate=%+v err=%v", found, gateAfterDel, err)
	}

	finishAttemptWithReply(t, env, dfW2R2Steered, "prov_r1w2", "Added empty key guard & burst cap telemetry", protocol.AttemptSucceeded)
	dfRev2Replacement := col.waitFor(t, 5*time.Second, func(df protocol.AttemptDispatchFrame) bool {
		return df.TaskID != parent.Task.TaskID && df.TaskID != w2.Task.TaskID && df.TaskID != rev2ID && df.TaskID != dfRev1.TaskID
	}, "replacement reviewer round 2")
	if dfRev2Replacement.TaskID == rev2ID {
		t.Fatalf("expected brand-new replacement reviewer after deleting %s", rev2ID)
	}
	finishAttemptWithReply(t, env, dfRev2Replacement, "prov_r1rev2b",
		"<review_verdict status=\"approved\">Steered revision & replacement reviewer approved</review_verdict>",
		protocol.AttemptSucceeded)

	dfP2Approved := col.waitTask(t, parent.Task.TaskID, 5*time.Second)
	wantBadge2 := fmt.Sprintf("[Review Gate: CONVERGED by %s (round 2) · 待主线程终验]", dfRev2Replacement.TaskID)
	if !strings.Contains(dfP2Approved.Prompt, wantBadge2) {
		t.Fatalf("expected parent prompt with %q, got:\n%s", wantBadge2, dfP2Approved.Prompt)
	}
	finishAttemptWithReply(t, env, dfP2Approved, "prov_r1p", "done", protocol.AttemptSucceeded)

	// 4. Reviewer archived/deleted while gate is 'in_review' -> MUST explicitly escalate gate and wake parent!
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+parent.Task.TaskID+"/children", protocol.CreateChildTaskRequest{
		Title:        "Worker InReview Archive",
		Role:         "backend",
		Goal:         "Implement billing webhook",
		SettlePolicy: "immediate",
		ReviewGate:   &protocol.ReviewGateSpec{Adapter: protocol.AdapterAgy, MaxRounds: 2},
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create worker 3 = %d: %s", code, string(raw))
	}
	var w3 protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &w3)
	dfW3 := col.waitTask(t, w3.Task.TaskID, 5*time.Second)
	finishAttemptWithReply(t, env, dfW3, "prov_r1w3", "billing webhook v1", protocol.AttemptSucceeded)

	dfRev3 := col.waitFor(t, 5*time.Second, func(df protocol.AttemptDispatchFrame) bool {
		return df.TaskID != parent.Task.TaskID && df.TaskID != w3.Task.TaskID &&
			df.TaskID != dfRev1.TaskID && df.TaskID != rev2ID && df.TaskID != dfRev2Replacement.TaskID
	}, "reviewer 3 round 1")
	// Cancel Reviewer 3 -> must escalate gate and immediately unlock parent!
	finishAttemptWithReply(t, env, dfRev3, "prov_r1rev3", "cancelled by human", protocol.AttemptCancelled)
	dfP3Escalated := col.waitTask(t, parent.Task.TaskID, 5*time.Second)
	if !strings.Contains(dfP3Escalated.Prompt, "[Review Gate: ESCALATED") {
		t.Fatalf("expected parent prompt with ESCALATED badge after cancelling reviewer in_review, got:\n%s", dfP3Escalated.Prompt)
	}
	gate3, found3, _ := env.st.GetReviewGateByWorker(ctx, w3.Task.TaskID)
	if !found3 || gate3.State != "escalated" {
		t.Fatalf("expected gate3 state=escalated, got found=%v state=%q", found3, gate3.State)
	}
	finishAttemptWithReply(t, env, dfP3Escalated, "prov_r1p", "acked escalation", protocol.AttemptSucceeded)
}
