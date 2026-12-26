package hub_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

// TestHumanFollowupCannotSettlePendingReviewRevision verifies that when a
// Reviewer rejects Round 1 while Worker is busy running an unrelated in-flight human followup,
// finishing that old human followup does NOT prematurely trigger Round 2 review; Round 2 starts
// only after the queued revision input actually executes and finishes.
func TestHumanFollowupCannotSettlePendingReviewRevision(t *testing.T) {
	t.Parallel()
	env := setupMultiProjectBus(t)
	col := newDispatchCollector(env)
	ctx := context.Background()

	code, raw := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title:   "ReviewGate Binding Parent",
		Goal:    "Coordinate",
		Adapter: protocol.AdapterAgy,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create parent = %d: %s", code, string(raw))
	}
	var parent protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &parent)
	dfParent := col.waitTask(t, parent.Task.TaskID, 5*time.Second)

	code, raw = env.doRunnerDelegate(t, "spawn", map[string]any{
		"parentTaskId":    parent.Task.TaskID,
		"parentAttemptId": dfParent.AttemptID,
		"title":           "Worker R2",
		"goal":            "Implement parser",
		"adapter":         "agy",
		"reviewGate": map[string]any{
			"adapter":   "agy",
			"maxRounds": 2,
			"rubric":    "handle nil errors",
		},
	})
	if code != http.StatusCreated {
		t.Fatalf("spawn worker = %d: %s", code, string(raw))
	}
	var worker protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &worker)
	dfW1 := col.waitTask(t, worker.Task.TaskID, 5*time.Second)
	env.finishAttempt(t, dfParent, protocol.AttemptSucceeded)

	// Worker finishes attempt #1 -> Reviewer spawned for Round 1.
	finishAttemptWithReply(t, env, dfW1, "prov-w1", "Initial implementation done", protocol.AttemptSucceeded)
	var reviewerID string
	waitForCondition(t, 5*time.Second, "reviewer spawned round 1", func() bool {
		g, ok, _ := env.st.GetReviewGateByWorker(ctx, worker.Task.TaskID)
		if ok && g.State == "in_review" && g.CurrentRound == 1 && g.ReviewerTaskID != "" {
			reviewerID = g.ReviewerTaskID
			return true
		}
		return false
	})
	dfR1 := col.waitTask(t, reviewerID, 5*time.Second)

	// While Reviewer R1 is still running, human sends a manual followup directly to Worker W -> W starts attempt #2 (in-flight!).
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+worker.Task.TaskID+"/followup", protocol.FollowupTaskRequest{
		Message: "By the way, explain your folder layout",
		Mode:    protocol.FollowupModeQueue,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("human followup on worker = %d: %s", code, string(raw))
	}
	dfWHuman := col.waitTask(t, worker.Task.TaskID, 5*time.Second)
	sendAttemptRunningOnly(t, env, dfWHuman, 1)

	// Reviewer R1 rejects Round 1 -> Hub transitions gate to 'revising' and queues revision input behind dfWHuman!
	finishAttemptWithReply(t, env, dfR1, "prov-r1", "Needs work.\n<review_verdict status=\"changes_requested\">Fix nil pointer check</review_verdict>", protocol.AttemptSucceeded)

	var expectedReviseInputID string
	waitForCondition(t, 5*time.Second, "review gate bound revise_input_id", func() bool {
		g, ok, _ := env.st.GetReviewGateByWorker(ctx, worker.Task.TaskID)
		if ok && g.State == "revising" && g.PendingStep == "" && g.ReviseInputID != "" && g.ReviseAttemptID == "" {
			expectedReviseInputID = g.ReviseInputID
			return true
		}
		return false
	})

	// Now finish the OLD in-flight human followup attempt dfWHuman!
	// Gate MUST NOT prematurely transition to Round 2 on dfWHuman; instead queue drains expectedReviseInputID into dfWRevise!
	finishRunningAttemptWithReply(t, env, dfWHuman, 2, "Here is the folder layout.", protocol.AttemptSucceeded)

	// Wait for the queued revision attempt to be dispatched to Worker.
	dfWRevise := col.waitTask(t, worker.Task.TaskID, 5*time.Second)
	if !strings.Contains(dfWRevise.Prompt, "Fix nil pointer check") {
		t.Fatalf("expected revision attempt prompt to contain reviewer critique, got: %s", dfWRevise.Prompt)
	}
	// Verify Reviewer was NOT prematurely woken on dfWHuman, and gate now binds revise_attempt_id == dfWRevise.AttemptID.
	col.assertNoTask(t, reviewerID, 350*time.Millisecond)
	gMid, ok, err := env.st.GetReviewGateByWorker(ctx, worker.Task.TaskID)
	if err != nil || !ok || gMid.State != "revising" || gMid.CurrentRound != 1 || gMid.ReviseAttemptID != dfWRevise.AttemptID || gMid.ReviseInputID != "" {
		t.Fatalf("expected gate still revising round 1 bound to revise_attempt_id=%s (was input %s), got %+v err=%v",
			dfWRevise.AttemptID, expectedReviseInputID, gMid, err)
	}

	// Now finish the ACTUAL revision attempt dfWRevise -> gate transitions to Round 2 and wakes Reviewer!
	finishAttemptWithReply(t, env, dfWRevise, "prov-w-rev", "Fixed nil pointer check", protocol.AttemptSucceeded)
	dfR2 := col.waitTask(t, reviewerID, 5*time.Second)
	if !strings.Contains(dfR2.Prompt, "Round 2/2") {
		t.Fatalf("expected Round 2 review prompt, got: %s", dfR2.Prompt)
	}

	// Reviewer approves Round 2 -> gate approved and parent notified.
	finishAttemptWithReply(t, env, dfR2, "prov-r2", "LGTM\n<review_verdict status=\"approved\">All checks pass</review_verdict>", protocol.AttemptSucceeded)
	waitForCondition(t, 5*time.Second, "gate approved", func() bool {
		g, ok, _ := env.st.GetReviewGateByWorker(ctx, worker.Task.TaskID)
		return ok && g.State == "approved" && g.CurrentRound == 2
	})
	dfParentWake := col.waitTask(t, parent.Task.TaskID, 5*time.Second)
	if !strings.Contains(dfParentWake.Prompt, worker.Task.TaskID) {
		t.Fatalf("expected parent notified after Round 2 approval, got: %s", dfParentWake.Prompt)
	}
}

// TestMarkReviewGateApprovedAtomicWakeGateFactAndReplay verifies:
//   - MarkReviewGateApproved commits state='approved' AND signals review:<worker>=approved
//     (transitioning matching armed wake_gates to triggered with bus_delivered=0) in ONE tx.
//   - wave2_settled=0 replay also idempotently ensures review:<worker>=approved is signaled
//     even if state='approved' was already persisted prior to crash/restart.
func TestMarkReviewGateApprovedAtomicWakeGateFactAndReplay(t *testing.T) {
	t.Parallel()
	env := setupMultiProjectBus(t)
	col := newDispatchCollector(env)
	ctx := context.Background()

	// Pause background maintenance so we can inspect exact pre-delivery SQLite state atomically.
	env.maintCancel()
	env.maintWG.Wait()

	code, raw := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title:   "Atomic Gate Parent",
		Goal:    "Coordinate",
		Adapter: protocol.AdapterAgy,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create parent = %d: %s", code, string(raw))
	}
	var parent protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &parent)
	dfParent := col.waitTask(t, parent.Task.TaskID, 5*time.Second)

	code, raw = env.doRunnerDelegate(t, "spawn", map[string]any{
		"parentTaskId":    parent.Task.TaskID,
		"parentAttemptId": dfParent.AttemptID,
		"title":           "Atomic Gate Worker",
		"goal":            "Build feature",
		"adapter":         "agy",
		"reviewGate": map[string]any{
			"adapter":   "agy",
			"maxRounds": 2,
		},
	})
	if code != http.StatusCreated {
		t.Fatalf("spawn worker = %d: %s", code, string(raw))
	}
	var worker protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &worker)
	dfW := col.waitTask(t, worker.Task.TaskID, 5*time.Second)
	env.finishAttempt(t, dfParent, protocol.AttemptSucceeded)

	// Arm a WakeGate waiting strictly on review:<worker>=approved.
	wg1, err := env.st.CreateWakeGate(ctx, store.CreateWakeGateParams{
		TargetMailbox: "task:" + parent.Task.TaskID,
		Title:         "Atomic Review Approved Gate",
		RequiredFacts: []string{"review:" + worker.Task.TaskID + "=approved"},
		WakePrompt:    "Review gate approved atomically",
	})
	if err != nil {
		t.Fatalf("CreateWakeGate wg1: %v", err)
	}

	// Move gate to in_review via Worker attempt #1 finishing.
	finishAttemptWithReply(t, env, dfW, "prov-w-atom", "Worker done", protocol.AttemptSucceeded)
	var reviewerID string
	waitForCondition(t, 5*time.Second, "reviewer spawned", func() bool {
		g, ok, _ := env.st.GetReviewGateByWorker(ctx, worker.Task.TaskID)
		if ok && g.State == "in_review" && g.ReviewerTaskID != "" {
			reviewerID = g.ReviewerTaskID
			return true
		}
		return false
	})
	dfRev := col.waitTask(t, reviewerID, 5*time.Second)

	// Part A: Call store.MarkReviewGateApproved directly — WITHOUT calling Hub's signalWakeGateFact —
	// and verify wg1 is ALREADY triggered with bus_delivered=0 in the exact same SQLite commit!
	gateAfter, transitioned, triggered, err := env.st.MarkReviewGateApproved(ctx, worker.Task.TaskID, "Approved cleanly")
	if err != nil || !transitioned || gateAfter.State != "approved" {
		t.Fatalf("MarkReviewGateApproved failed: gate=%+v transitioned=%v err=%v", gateAfter, transitioned, err)
	}
	if len(triggered) != 1 || triggered[0].GateID != wg1.GateID || triggered[0].BusDelivered {
		t.Fatalf("expected wg1 triggered with bus_delivered=false in same tx, got %+v", triggered)
	}
	undeliv, err := env.st.ListUndeliveredTriggeredWakeGates(ctx)
	if err != nil || len(undeliv) != 1 || undeliv[0].GateID != wg1.GateID || undeliv[0].SatisfiedFacts["review:"+worker.Task.TaskID+"=approved"] == "" {
		t.Fatalf("expected wg1 durably persisted as triggered+undelivered in SQLite, got %+v err=%v", undeliv, err)
	}

	// Part B: Simulate a pre-fix crash where state='approved' was already committed, an armed WakeGate
	// still awaits review:<worker>=approved, and the reviewer's succeeded attempt still has wave2_settled=0.
	wg2, err := env.st.CreateWakeGate(ctx, store.CreateWakeGateParams{
		TargetMailbox: "task:" + parent.Task.TaskID,
		Title:         "Replay Review Approved Gate",
		RequiredFacts: []string{"review:" + worker.Task.TaskID + "=approved"},
		WakePrompt:    "Review gate approval replayed",
	})
	if err != nil {
		t.Fatalf("CreateWakeGate wg2: %v", err)
	}
	if _, err := env.st.WriteDB().ExecContext(ctx, `
		UPDATE attempts SET state = 'succeeded', finished_at = ?, wave2_settled = 0 WHERE attempt_id = ?
	`, time.Now().UnixMilli(), dfRev.AttemptID); err != nil {
		t.Fatalf("seed unsettled reviewer attempt: %v", err)
	}
	if _, err := env.st.WriteDB().ExecContext(ctx, `
		UPDATE tasks SET state = 'in_review', active_attempt_id = NULL WHERE task_id = ?
	`, reviewerID); err != nil {
		t.Fatalf("seed reviewer task idle: %v", err)
	}

	// Running RecoverPendingOrchestration MUST both deliver wg1 AND idempotently trigger+deliver wg2,
	// and settle wave2_settled=1 on dfRev.
	env.srv.RecoverPendingOrchestration(ctx)

	waitForCondition(t, 5*time.Second, "both wg1 and wg2 triggered and bus_delivered=1", func() bool {
		var st1, st2 string
		var bd1, bd2, settled int
		e1 := env.st.ReadDB().QueryRowContext(ctx, `SELECT state, bus_delivered FROM wake_gates WHERE gate_id = ?`, wg1.GateID).Scan(&st1, &bd1)
		e2 := env.st.ReadDB().QueryRowContext(ctx, `SELECT state, bus_delivered FROM wake_gates WHERE gate_id = ?`, wg2.GateID).Scan(&st2, &bd2)
		e3 := env.st.ReadDB().QueryRowContext(ctx, `SELECT wave2_settled FROM attempts WHERE attempt_id = ?`, dfRev.AttemptID).Scan(&settled)
		return e1 == nil && e2 == nil && e3 == nil && st1 == "triggered" && bd1 == 1 && st2 == "triggered" && bd2 == 1 && settled == 1
	})
}

// TestReviewGateRevisingIdentityOnFailureAndSteer verifies:
//   - While gate is in 'revising' with revise_input_id queued behind an older in-flight human attempt,
//     the older attempt ENDING IN FAILED MUST NOT escalate the review gate or cancel downstream pipeline.
//   - Unrelated attempt IDs MUST NOT advance BeginReviewGateRound either.
//   - Once the revision attempt starts and is superseded by human Steer, revise_attempt_id hands off
//     to the Steer attempt, whose completion advances Round 2 cleanly (and whose failure DOES escalate).
func TestReviewGateRevisingIdentityOnFailureAndSteer(t *testing.T) {
	t.Parallel()
	env := setupMultiProjectBus(t)
	col := newDispatchCollector(env)
	ctx := context.Background()

	code, raw := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title:   "Revise Identity Parent",
		Goal:    "Coordinate worker + downstream",
		Adapter: protocol.AdapterAgy,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create parent = %d: %s", code, string(raw))
	}
	var parent protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &parent)
	dfParent := col.waitTask(t, parent.Task.TaskID, 5*time.Second)

	code, raw = env.doRunnerDelegate(t, "spawn", map[string]any{
		"parentTaskId":    parent.Task.TaskID,
		"parentAttemptId": dfParent.AttemptID,
		"title":           "Worker Guarded",
		"goal":            "Implement core",
		"adapter":         "agy",
		"reviewGate": map[string]any{
			"adapter":   "agy",
			"maxRounds": 2,
			"rubric":    "strict checks",
		},
	})
	if code != http.StatusCreated {
		t.Fatalf("spawn worker = %d: %s", code, string(raw))
	}
	var worker protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &worker)
	dfW1 := col.waitTask(t, worker.Task.TaskID, 5*time.Second)

	// Attach downstream pipeline child waiting on worker approval.
	code, raw = env.doRunnerDelegate(t, "spawn", map[string]any{
		"parentTaskId":    parent.Task.TaskID,
		"parentAttemptId": dfParent.AttemptID,
		"title":           "Downstream Pipeline Child",
		"goal":            "Run after worker approved",
		"adapter":         "agy",
		"afterTaskId":     worker.Task.TaskID,
	})
	if code != http.StatusCreated {
		t.Fatalf("spawn downstream = %d: %s", code, string(raw))
	}
	var downstream protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &downstream)
	env.finishAttempt(t, dfParent, protocol.AttemptSucceeded)

	// Worker #1 succeeds -> Reviewer R1 spawns.
	finishAttemptWithReply(t, env, dfW1, "prov-w1-id", "Initial work", protocol.AttemptSucceeded)
	var reviewerID string
	waitForCondition(t, 5*time.Second, "reviewer spawned", func() bool {
		g, ok, _ := env.st.GetReviewGateByWorker(ctx, worker.Task.TaskID)
		if ok && g.State == "in_review" && g.ReviewerTaskID != "" {
			reviewerID = g.ReviewerTaskID
			return true
		}
		return false
	})
	dfR1 := col.waitTask(t, reviewerID, 5*time.Second)

	// Human sends an unrelated followup to Worker while Reviewer is running -> dfWHuman is in flight.
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+worker.Task.TaskID+"/followup", protocol.FollowupTaskRequest{
		Message: "Quick unrelated question",
		Mode:    protocol.FollowupModeQueue,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("human followup = %d: %s", code, string(raw))
	}
	dfWHuman := col.waitTask(t, worker.Task.TaskID, 5*time.Second)
	sendAttemptRunningOnly(t, env, dfWHuman, 1)

	// Reviewer rejects Round 1 -> gate enters 'revising' with revise_input_id queued behind dfWHuman!
	finishAttemptWithReply(t, env, dfR1, "prov-r1-id", "Fix edge case.\n<review_verdict status=\"changes_requested\">Fix edge case</review_verdict>", protocol.AttemptSucceeded)
	var reviseInputID string
	waitForCondition(t, 5*time.Second, "gate revising with queued revise_input_id", func() bool {
		g, ok, _ := env.st.GetReviewGateByWorker(ctx, worker.Task.TaskID)
		if ok && g.State == "revising" && g.PendingStep == "" && g.ReviseInputID != "" && g.ReviseAttemptID == "" {
			reviseInputID = g.ReviseInputID
			return true
		}
		return false
	})

	// Now the OLD human followup FAILS!
	// Gate MUST NOT escalate and downstream pipeline child MUST NOT be cancelled!
	finishRunningAttemptWithReply(t, env, dfWHuman, 2, "transient failure on unrelated question", protocol.AttemptFailed)

	waitForCondition(t, 5*time.Second, "dfWHuman settled without escalating gate", func() bool {
		var settled int
		err := env.st.ReadDB().QueryRowContext(ctx, `SELECT wave2_settled FROM attempts WHERE attempt_id = ?`, dfWHuman.AttemptID).Scan(&settled)
		return err == nil && settled == 1
	})
	env.srv.RecoverPendingOrchestration(ctx)

	gAfterHumanFail, ok, err := env.st.GetReviewGateByWorker(ctx, worker.Task.TaskID)
	if err != nil || !ok || gAfterHumanFail.State != "revising" || gAfterHumanFail.ReviseInputID != reviseInputID {
		t.Fatalf("expected gate to stay revising with revise_input_id=%s after unrelated failure, got %+v err=%v", reviseInputID, gAfterHumanFail, err)
	}
	downAfterHumanFail, err := env.st.GetTask(ctx, downstream.Task.TaskID)
	if err != nil || downAfterHumanFail.State != protocol.TaskStateQueued {
		t.Fatalf("expected downstream pipeline child to remain queued after unrelated worker failure, got %+v err=%v", downAfterHumanFail, err)
	}

	// Verify BeginReviewGateRound rejects dfWHuman and any arbitrary attempt ID while revise_input_id is queued.
	if _, tr, err := env.st.BeginReviewGateRound(ctx, worker.Task.TaskID, dfWHuman.AttemptID); err != nil || tr {
		t.Fatalf("expected BeginReviewGateRound to reject unrelated attempt while revising queued, tr=%v err=%v", tr, err)
	}

	// Promote queued revise_input_id so the real revision attempt starts.
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+worker.Task.TaskID+"/queue/"+reviseInputID+"/steer", map[string]any{}, nil)
	if code != http.StatusOK && code != http.StatusAccepted {
		t.Fatalf("steer revise_input_id = %d: %s", code, string(raw))
	}
	dfWRevise := col.waitTask(t, worker.Task.TaskID, 5*time.Second)
	sendAttemptRunningOnly(t, env, dfWRevise, 1)

	waitForCondition(t, 5*time.Second, "gate bound to dfWRevise", func() bool {
		g, ok, _ := env.st.GetReviewGateByWorker(ctx, worker.Task.TaskID)
		return ok && g.State == "revising" && g.ReviseAttemptID == dfWRevise.AttemptID && g.ReviseInputID == ""
	})

	// Unrelated attempt ID MUST be rejected by both BeginReviewGateRound and MarkReviewGateEscalatedForWorkerAttempt.
	if _, tr, err := env.st.BeginReviewGateRound(ctx, worker.Task.TaskID, dfWHuman.AttemptID); err != nil || tr {
		t.Fatalf("expected BeginReviewGateRound to reject non-bound attempt, tr=%v err=%v", tr, err)
	}
	if _, tr, err := env.st.MarkReviewGateEscalatedForWorkerAttempt(ctx, worker.Task.TaskID, dfWHuman.AttemptID, "stale"); err != nil || tr {
		t.Fatalf("expected MarkReviewGateEscalatedForWorkerAttempt to reject non-bound attempt, tr=%v err=%v", tr, err)
	}

	// Human Steers dfWRevise -> dfWRevise cancels with steer, replacement dfWSteer inherits revise_attempt_id!
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+worker.Task.TaskID+"/followup", protocol.FollowupTaskRequest{
		Message: "Also cover nil slice in the revision fix",
		Mode:    protocol.FollowupModeSteer,
	}, nil)
	if code != http.StatusAccepted {
		t.Fatalf("steer dfWRevise = %d: %s", code, string(raw))
	}
	finishRunningAttemptWithReply(t, env, dfWRevise, 2, "cancelled for steer", protocol.AttemptCancelled)
	dfWSteer := col.waitTask(t, worker.Task.TaskID, 5*time.Second)

	waitForCondition(t, 5*time.Second, "revise_attempt_id transferred to dfWSteer", func() bool {
		g, ok, _ := env.st.GetReviewGateByWorker(ctx, worker.Task.TaskID)
		return ok && g.State == "revising" && g.ReviseAttemptID == dfWSteer.AttemptID
	})

	// Bound Steer replacement succeeds -> Reviewer R2 wakes -> approves -> Downstream starts!
	finishAttemptWithReply(t, env, dfWSteer, "prov-w-steer", "Fixed edge case and nil slice", protocol.AttemptSucceeded)
	dfR2 := col.waitTask(t, reviewerID, 5*time.Second)
	finishAttemptWithReply(t, env, dfR2, "prov-r2-id", "LGTM\n<review_verdict status=\"approved\">Clean fix</review_verdict>", protocol.AttemptSucceeded)

	dfDown := col.waitTask(t, downstream.Task.TaskID, 5*time.Second)
	if !strings.Contains(dfDown.Prompt, worker.Task.TaskID) {
		t.Fatalf("expected downstream pipeline child started after Round 2 approval, got: %s", dfDown.Prompt)
	}

	// Verify that when the BOUND revise_attempt_id DOES fail, gate DOES escalate and downstream IS cancelled.
	code, raw = env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title:   "Revise Fail Parent",
		Goal:    "Parent 2",
		Adapter: protocol.AdapterAgy,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create parent 2 = %d: %s", code, string(raw))
	}
	var parent2 protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &parent2)
	dfP2 := col.waitTask(t, parent2.Task.TaskID, 5*time.Second)
	code, raw = env.doRunnerDelegate(t, "spawn", map[string]any{
		"parentTaskId":    parent2.Task.TaskID,
		"parentAttemptId": dfP2.AttemptID,
		"title":           "Worker Bound Fail",
		"goal":            "Build v2",
		"adapter":         "agy",
		"reviewGate": map[string]any{
			"adapter":   "agy",
			"maxRounds": 2,
		},
	})
	if code != http.StatusCreated {
		t.Fatalf("spawn worker2 = %d: %s", code, string(raw))
	}
	var worker2 protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &worker2)
	dfW2Init := col.waitTask(t, worker2.Task.TaskID, 5*time.Second)
	code, raw = env.doRunnerDelegate(t, "spawn", map[string]any{
		"parentTaskId":    parent2.Task.TaskID,
		"parentAttemptId": dfP2.AttemptID,
		"title":           "Downstream 2",
		"goal":            "After worker2",
		"adapter":         "agy",
		"afterTaskId":     worker2.Task.TaskID,
	})
	if code != http.StatusCreated {
		t.Fatalf("spawn down2 = %d: %s", code, string(raw))
	}
	var down2 protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &down2)
	env.finishAttempt(t, dfP2, protocol.AttemptSucceeded)

	finishAttemptWithReply(t, env, dfW2Init, "prov-w2-1", "Done v1", protocol.AttemptSucceeded)
	var rev2ID string
	waitForCondition(t, 5*time.Second, "reviewer2 spawned", func() bool {
		g, ok, _ := env.st.GetReviewGateByWorker(ctx, worker2.Task.TaskID)
		if ok && g.State == "in_review" && g.ReviewerTaskID != "" {
			rev2ID = g.ReviewerTaskID
			return true
		}
		return false
	})
	dfRev2 := col.waitTask(t, rev2ID, 5*time.Second)
	finishAttemptWithReply(t, env, dfRev2, "prov-rev2", "<review_verdict status=\"changes_requested\">Fix crash</review_verdict>", protocol.AttemptSucceeded)
	dfW2Revise := col.waitTask(t, worker2.Task.TaskID, 5*time.Second)
	waitForCondition(t, 5*time.Second, "worker2 gate bound to dfW2Revise", func() bool {
		g, ok, _ := env.st.GetReviewGateByWorker(ctx, worker2.Task.TaskID)
		return ok && g.State == "revising" && g.ReviseAttemptID == dfW2Revise.AttemptID
	})

	finishAttemptWithReply(t, env, dfW2Revise, "prov-w2-fail", "revision crashed", protocol.AttemptFailed)
	waitForCondition(t, 5*time.Second, "worker2 gate escalated and down2 cancelled", func() bool {
		g, ok, _ := env.st.GetReviewGateByWorker(ctx, worker2.Task.TaskID)
		d2, dErr := env.st.GetTask(ctx, down2.Task.TaskID)
		return ok && g.State == "escalated" && dErr == nil && d2.State == protocol.TaskStateCancelled
	})
}

func TestWithdrawRevisionEscalatesReviewAndCancelsDownstream(t *testing.T) {
	t.Parallel()
	env := setupMultiProjectBus(t)
	col := newDispatchCollector(env)
	ctx := t.Context()

	code, raw := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title:   "Review parent",
		Goal:    "Parent waiting on reviewed worker",
		Adapter: protocol.AdapterAgy,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create parent = %d: %s", code, string(raw))
	}
	var parent protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &parent)
	dfParent := col.waitTask(t, parent.Task.TaskID, 5*time.Second)

	code, raw = env.doRunnerDelegate(t, "spawn", map[string]any{
		"parentTaskId":    parent.Task.TaskID,
		"parentAttemptId": dfParent.AttemptID,
		"title":           "Worker W",
		"goal":            "Implement feature",
		"adapter":         "agy",
		"role":            "worker",
		"settlePolicy":    "immediate",
		"reviewGate": map[string]any{
			"adapter":   "agy",
			"rubric":    "Focus on real bugs only",
			"maxRounds": 2,
		},
	})
	if code != http.StatusCreated {
		t.Fatalf("spawn worker W = %d: %s", code, string(raw))
	}
	var worker protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &worker)
	dfW1 := col.waitTask(t, worker.Task.TaskID, 5*time.Second)

	// Downstream pipeline task D waiting on W
	code, raw = env.doRunnerDelegate(t, "spawn", map[string]any{
		"parentTaskId":    parent.Task.TaskID,
		"parentAttemptId": dfParent.AttemptID,
		"title":           "Downstream D",
		"goal":            "Run after W",
		"adapter":         "agy",
		"afterTaskId":     worker.Task.TaskID,
		"settlePolicy":    "immediate",
	})
	if code != http.StatusCreated {
		t.Fatalf("spawn downstream D = %d: %s", code, string(raw))
	}
	var downstream protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &downstream)

	// Finish parent so it is idle and ready to receive escalated wakeup
	finishAttemptWithReply(t, env, dfParent, "prov_r2_p1", "waiting", protocol.AttemptSucceeded)

	// Finish W round 1 -> Reviewer R spawns
	finishAttemptWithReply(t, env, dfW1, "prov_r2_w1", "round 1 impl", protocol.AttemptSucceeded)
	var reviewerTaskID string
	waitForCondition(t, 5*time.Second, "reviewer task spawned", func() bool {
		g, ok, err := env.st.GetReviewGateByWorker(ctx, worker.Task.TaskID)
		if err == nil && ok && g.ReviewerTaskID != "" {
			reviewerTaskID = g.ReviewerTaskID
			return true
		}
		return false
	})
	dfRev1 := col.waitTask(t, reviewerTaskID, 5*time.Second)

	// Human starts an active followup turn on Worker W BEFORE Reviewer requests changes,
	// so Reviewer's revision instruction lands in W's pending queue (revise_input_id != '').
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+worker.Task.TaskID+"/followup", protocol.FollowupTaskRequest{
		Message: "Human check while reviewer runs",
		Mode:    protocol.FollowupModeQueue,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("human followup on W = %d: %s", code, string(raw))
	}
	dfWHuman := col.waitTask(t, worker.Task.TaskID, 5*time.Second)
	sendAttemptRunningOnly(t, env, dfWHuman, 1)

	// Reviewer requests changes -> queues revision input on busy W!
	finishAttemptWithReply(t, env, dfRev1, "prov_r2_rev1", "Fix edge case\n<review_verdict status=\"changes_requested\">Fix edge case</review_verdict>", protocol.AttemptSucceeded)
	var reviseInputID string
	waitForCondition(t, 5*time.Second, "revision input queued", func() bool {
		g, ok, err := env.st.GetReviewGateByWorker(ctx, worker.Task.TaskID)
		if err == nil && ok && g.State == "revising" && g.ReviseInputID != "" {
			reviseInputID = g.ReviseInputID
			return true
		}
		return false
	})

	// User withdraws that queued revision input via DELETE /api/tasks/{id}/queue/{inputId}
	code, raw = env.doAPI(t, http.MethodDelete, "/api/tasks/"+worker.Task.TaskID+"/queue/"+reviseInputID, nil, nil)
	if code != http.StatusOK {
		t.Fatalf("delete queued revision input = %d: %s", code, string(raw))
	}

	// Review gate MUST immediately transition to 'escalated', downstream D MUST become 'cancelled',
	// and idle Parent MUST receive the unlocked child_result wakeup!
	gAfter, ok, err := env.st.GetReviewGateByWorker(ctx, worker.Task.TaskID)
	if err != nil || !ok || gAfter.State != "escalated" {
		t.Fatalf("expected review gate escalated after withdrawing revise_input_id, got %+v (ok=%v err=%v)", gAfter, ok, err)
	}
	dTask, err := env.st.GetTask(ctx, downstream.Task.TaskID)
	if err != nil || dTask.State != protocol.TaskStateCancelled {
		t.Fatalf("expected downstream D cancelled after withdrawing revise_input_id, got %+v (err=%v)", dTask, err)
	}
	dfParentWake := col.waitTask(t, parent.Task.TaskID, 5*time.Second)
	if !strings.Contains(strings.ToLower(dfParentWake.Prompt), "escalat") && !strings.Contains(dfParentWake.Prompt, worker.Task.TaskID) {
		t.Fatalf("expected worker escalation in parent wake prompt, got:\n%s", dfParentWake.Prompt)
	}
	finishAttemptWithReply(t, env, dfParentWake, "prov_r2_p1", "handled", protocol.AttemptSucceeded)
	finishRunningAttemptWithReply(t, env, dfWHuman, 2, "human turn done", protocol.AttemptSucceeded)
}

func TestStaleReviewerAttemptReplayDoesNotConsumeSubsequentReviewRound(t *testing.T) {
	t.Parallel()
	env := setupLightMultiProjectHub(t)
	col := newDispatchCollector(env)
	ctx := context.Background()

	parentID := createIdleGroupParent(t, env, col, "Stale Reviewer Replay Parent", "Guard round 2 in_review against round 1 unsettled replay", "prov_srr_p1")
	workerID, dfW1 := spawnGroupChild(t, env, col, parentID, protocol.CreateChildTaskRequest{
		Title:        "Stale Reviewer Replay Worker",
		Role:         "worker",
		Adapter:      protocol.AdapterAgy,
		Goal:         "Implement feature",
		SettlePolicy: "immediate",
		ReviewGate: &protocol.ReviewGateSpec{
			Adapter:   protocol.AdapterCodex,
			Rubric:    "Verify invariants",
			MaxRounds: 2,
		},
	})

	finishAttemptWithReply(t, env, dfW1, "prov_srr_w1", "round 1 impl", protocol.AttemptSucceeded)
	dfRev1 := col.waitFor(t, 5*time.Second, func(df protocol.AttemptDispatchFrame) bool {
		return df.TaskID != parentID && df.TaskID != workerID
	}, "reviewer round 1")
	finishAttemptWithReply(t, env, dfRev1, "prov_srr_rev1", "<review_verdict status=\"changes_requested\">Fix edge case A</review_verdict>", protocol.AttemptSucceeded)

	dfW2 := col.waitTask(t, workerID, 5*time.Second)

	// Simulate the race where StartMaintenance runs recoverUnsettledAttempts for Round 1's dfRev1
	// (wave2_settled still 0) right after Worker Round 2 entered in_review (both before and after
	// Round 2 Reviewer wakeup clears pending_step).
	// Phase A: Gate is in_review round=2 with pending_step='spawn_or_wake_reviewer' before dfRev2 is woken.
	now := time.Now().UnixMilli()
	mustExecSQL(t, env.st, `UPDATE attempts SET state = 'succeeded', finished_at = ?, wave2_settled = 1 WHERE attempt_id = ?`, now, dfW2.AttemptID)
	mustExecSQL(t, env.st, `UPDATE tasks SET state = 'in_review', active_attempt_id = NULL, updated_at = ? WHERE task_id = ?`, now, workerID)
	mustExecSQL(t, env.st, `
		UPDATE task_review_gates
		SET state = 'in_review', current_round = 2, pending_step = 'spawn_or_wake_reviewer',
		    revise_input_id = '', revise_attempt_id = '', updated_at = ?
		WHERE worker_task_id = ?
	`, now, workerID)
	mustExecSQL(t, env.st, `UPDATE attempts SET wave2_settled = 0 WHERE attempt_id = ?`, dfRev1.AttemptID)

	// Store-level guards MUST reject stale Round 1 Reviewer attempt ID in Phase A.
	if _, tr, err := env.st.BeginReviewGateArbitration(ctx, workerID, "in_review", dfRev1.AttemptID, "", "stale r1"); err != nil || tr {
		t.Fatalf("expected BeginReviewGateArbitration to reject stale r1 reviewer attempt in Phase A, tr=%v err=%v", tr, err)
	}
	if _, tr, _, _, err := env.st.MarkReviewGateApprovedForReviewerAttemptWithEvent(ctx, workerID, dfRev1.AttemptID, "stale r1"); err != nil || tr {
		t.Fatalf("expected MarkReviewGateApprovedForReviewerAttemptWithEvent to reject stale r1 in Phase A, tr=%v err=%v", tr, err)
	}
	if _, tr, err := env.st.MarkReviewGateEscalatedForReviewerAttempt(ctx, workerID, dfRev1.AttemptID, "stale r1"); err != nil || tr {
		t.Fatalf("expected MarkReviewGateEscalatedForReviewerAttempt to reject stale r1 in Phase A, tr=%v err=%v", tr, err)
	}

	// RecoverPendingOrchestration runs recoverUnsettledAttempts(dfRev1) BEFORE recoverPendingReviewGates:
	// dfRev1 MUST NOT prematurely trigger arbitration; instead Round 2 Reviewer (dfRev2) MUST dispatch!
	env.srv.RecoverPendingOrchestration(ctx)

	dfRev2 := col.waitTask(t, dfRev1.TaskID, 5*time.Second)
	gRound2, ok, err := env.st.GetReviewGateByWorker(ctx, workerID)
	if err != nil || !ok || gRound2.State != "in_review" || gRound2.CurrentRound != 2 || gRound2.ArbiterTaskID != "" {
		t.Fatalf("expected gate still in_review round 2 without premature arbiter, got %+v ok=%v err=%v", gRound2, ok, err)
	}

	// Phase B: Even while dfRev2 is active (pending_step == ''), replaying dfRev1 MUST STILL be rejected.
	mustExecSQL(t, env.st, `UPDATE attempts SET wave2_settled = 0 WHERE attempt_id = ?`, dfRev1.AttemptID)
	env.srv.RecoverPendingOrchestration(ctx)

	gStillR2, ok, err := env.st.GetReviewGateByWorker(ctx, workerID)
	if err != nil || !ok || gStillR2.State != "in_review" || gStillR2.CurrentRound != 2 || gStillR2.ArbiterTaskID != "" {
		t.Fatalf("expected Phase B stale replay of dfRev1 not to consume round 2, got %+v ok=%v err=%v", gStillR2, ok, err)
	}

	// Now legitimate Round 2 Reviewer finishes with approved -> gate transitions cleanly to approved!
	finishAttemptWithReply(t, env, dfRev2, "prov_srr_rev1", "<review_verdict status=\"approved\">LGTM round 2</review_verdict>", protocol.AttemptSucceeded)
	waitForCondition(t, 5*time.Second, "gate approved by legitimate round 2 reviewer", func() bool {
		g, found, _ := env.st.GetReviewGateByWorker(ctx, workerID)
		return found && g.State == "approved" && g.CurrentRound == 2
	})
}
