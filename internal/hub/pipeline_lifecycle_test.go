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

func TestQueuedPipelineFollowupCancelArchiveDeleteAndFastPath(t *testing.T) {
	t.Parallel()
	env := setupMultiProjectBus(t)
	col := newDispatchCollector(env)
	ctx := context.Background()

	code, raw := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title: "Pipeline Lifecycle Parent",
		Goal:  "Test pipeline lifecycle",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create parent = %d: %s", code, string(raw))
	}
	var parent protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &parent)
	dfP1 := col.waitTask(t, parent.Task.TaskID, 5*time.Second)
	finishAttemptWithReply(t, env, dfP1, "prov_plp", "idle", protocol.AttemptSucceeded)

	// 1. Create A -> B (with ReviewGate) -> C inside Barrier group "grp-pipe-cancel".
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+parent.Task.TaskID+"/children", protocol.CreateChildTaskRequest{
		Title:        "Pipe A",
		Goal:         "Run stage A",
		SettlePolicy: "barrier",
		BarrierGroup: "grp-pipe-cancel",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create A = %d: %s", code, string(raw))
	}
	var taskA protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &taskA)
	dfA := col.waitTask(t, taskA.Task.TaskID, 5*time.Second)

	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+parent.Task.TaskID+"/children", protocol.CreateChildTaskRequest{
		Title:        "Pipe B",
		Goal:         "Run stage B",
		SettlePolicy: "barrier",
		BarrierGroup: "grp-pipe-cancel",
		AfterTaskID:  taskA.Task.TaskID,
		ReviewGate:   &protocol.ReviewGateSpec{Adapter: protocol.AdapterAgy, MaxRounds: 2},
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create B = %d: %s", code, string(raw))
	}
	var taskB protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &taskB)

	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+parent.Task.TaskID+"/children", protocol.CreateChildTaskRequest{
		Title:        "Pipe C",
		Goal:         "Run stage C",
		SettlePolicy: "barrier",
		BarrierGroup: "grp-pipe-cancel",
		AfterTaskID:  taskB.Task.TaskID,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create C = %d: %s", code, string(raw))
	}
	var taskC protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &taskC)

	// Followup to waiting queued task B MUST enqueue into task_pending_inputs (202), NEVER jump ahead!
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+taskB.Task.TaskID+"/followup", protocol.FollowupTaskRequest{
		Message: "Remember to emit metrics",
		Mode:    protocol.FollowupModeQueue,
	}, nil)
	if code != http.StatusAccepted {
		t.Fatalf("expected 202 Accepted queuing followup on waiting queued pipeline task B, got %d: %s", code, string(raw))
	}
	col.assertNoTask(t, taskB.Task.TaskID, 250*time.Millisecond)
	bNow, _ := env.st.GetTask(ctx, taskB.Task.TaskID)
	if bNow.State != protocol.TaskStateQueued || bNow.ActiveAttemptID != "" {
		t.Fatalf("expected B to remain queued without active attempt, got state=%s active=%q", bNow.State, bNow.ActiveAttemptID)
	}

	// Direct CancelTask on waiting queued task B MUST succeed (200), close B's review gate, and cascade-cancel C!
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+taskB.Task.TaskID+"/cancel", protocol.CancelTaskRequest{
		Reason: "skip stage B",
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("expected 200 OK cancelling waiting queued task B, got %d: %s", code, string(raw))
	}
	bAfter, _ := env.st.GetTask(ctx, taskB.Task.TaskID)
	cAfter, _ := env.st.GetTask(ctx, taskC.Task.TaskID)
	if bAfter.State != protocol.TaskStateCancelled || cAfter.State != protocol.TaskStateCancelled {
		t.Fatalf("expected B and C both cancelled, got B=%s C=%s", bAfter.State, cAfter.State)
	}
	gateB, foundB, _ := env.st.GetReviewGateByWorker(ctx, taskB.Task.TaskID)
	if !foundB || gateB.State != "cancelled" {
		t.Fatalf("expected B's review gate closed to cancelled, got found=%v state=%q", foundB, gateB.State)
	}

	// Finish A -> B MUST NOT launch, and Barrier MUST immediately release and wake Parent with A's result!
	finishAttemptWithReply(t, env, dfA, "prov_pla", "STAGE_A_ONLY_RESULT", protocol.AttemptSucceeded)
	col.assertNoTask(t, taskB.Task.TaskID, 250*time.Millisecond)
	dfP2 := col.waitTask(t, parent.Task.TaskID, 5*time.Second)
	if !strings.Contains(dfP2.Prompt, taskA.Task.TaskID) || strings.Contains(dfP2.Prompt, "STAGE_A_ONLY_RESULT") {
		t.Fatalf("expected barrier to release immediately after A succeeded with cancelled B/C, got:\n%s", dfP2.Prompt)
	}
	finishAttemptWithReply(t, env, dfP2, "prov_plp", "acked", protocol.AttemptSucceeded)

	// 2. Archive middle sibling Y in X -> Y -> Z (Barrier) cascades Z; Delete middle sibling Y2 cancels Z2 AND armed wake_gate!
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+parent.Task.TaskID+"/children", protocol.CreateChildTaskRequest{
		Title:        "Mid X",
		Goal:         "Run X",
		SettlePolicy: "barrier",
		BarrierGroup: "grp-mid-arch",
	}, nil)
	var taskX protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &taskX)
	dfX := col.waitTask(t, taskX.Task.TaskID, 5*time.Second)

	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+parent.Task.TaskID+"/children", protocol.CreateChildTaskRequest{
		Title:        "Mid Y",
		Goal:         "Run Y",
		SettlePolicy: "barrier",
		BarrierGroup: "grp-mid-arch",
		AfterTaskID:  taskX.Task.TaskID,
	}, nil)
	var taskY protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &taskY)

	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+parent.Task.TaskID+"/children", protocol.CreateChildTaskRequest{
		Title:        "Mid Z",
		Goal:         "Run Z",
		SettlePolicy: "barrier",
		BarrierGroup: "grp-mid-arch",
		AfterTaskID:  taskY.Task.TaskID,
	}, nil)
	var taskZ protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &taskZ)

	// Arm a wake_gate targeting taskY, then archive Y -> Z cancelled; then delete Y -> wake_gate cancelled!
	code, raw = env.doAPI(t, http.MethodPost, "/api/v1/bus/gates", map[string]any{
		"target_mailbox": taskY.Task.TaskID,
		"title":          "Gate for Y",
		"required_facts": []string{"external:never"},
		"wake_prompt":    "should cancel on delete",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create wake_gate for Y = %d: %s", code, string(raw))
	}
	var yGate store.WakeGateRecord
	_ = json.Unmarshal(raw, &yGate)

	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+taskY.Task.TaskID+"/archive", protocol.ArchiveTaskRequest{}, nil)
	if code != http.StatusOK {
		t.Fatalf("archive middle sibling Y = %d: %s", code, string(raw))
	}
	zAfterArch, _ := env.st.GetTask(ctx, taskZ.Task.TaskID)
	if zAfterArch.State != protocol.TaskStateCancelled {
		t.Fatalf("expected downstream sibling Z cancelled on archiving Y, got %s", zAfterArch.State)
	}
	code, raw = env.doAPI(t, http.MethodDelete, "/api/tasks/"+taskY.Task.TaskID, nil, nil)
	if code != http.StatusOK {
		t.Fatalf("delete middle sibling Y = %d: %s", code, string(raw))
	}
	cancelledGates, _ := env.st.ListWakeGates(ctx, "cancelled")
	foundCancelledGate := false
	for _, g := range cancelledGates {
		if g.GateID == yGate.GateID {
			foundCancelledGate = true
			break
		}
	}
	if !foundCancelledGate {
		t.Fatalf("expected DeleteTaskWithTree to cancel armed wake_gate %s targeting deleted task %s", yGate.GateID, taskY.Task.TaskID)
	}
	finishAttemptWithReply(t, env, dfX, "prov_plx", "STAGE_X_DONE_UNBLOCKED", protocol.AttemptSucceeded)
	dfP3 := col.waitTask(t, parent.Task.TaskID, 5*time.Second)
	if !strings.Contains(dfP3.Prompt, taskX.Task.TaskID) || strings.Contains(dfP3.Prompt, "STAGE_X_DONE_UNBLOCKED") {
		t.Fatalf("expected parent barrier released after X finished, got:\n%s", dfP3.Prompt)
	}
	finishAttemptWithReply(t, env, dfP3, "prov_plp", "acked x", protocol.AttemptSucceeded)

	// 3. Fast path (predecessor already succeeded as pure-text research with NO delivery):
	//    downstream child MUST receive predecessor's text conclusion summary!
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+parent.Task.TaskID+"/children", protocol.CreateChildTaskRequest{
		Title:        "Research Fast",
		Goal:         "Investigate caching options",
		SettlePolicy: "immediate",
	}, nil)
	var resFast protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &resFast)
	dfResFast := col.waitTask(t, resFast.Task.TaskID, 5*time.Second)
	finishAttemptWithReply(t, env, dfResFast, "prov_rf", "PURE_TEXT_RESEARCH_CONCLUSION_42", protocol.AttemptSucceeded)
	dfP4 := col.waitTask(t, parent.Task.TaskID, 5*time.Second)
	finishAttemptWithReply(t, env, dfP4, "prov_plp", "spawn impl next", protocol.AttemptSucceeded)

	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+parent.Task.TaskID+"/children", protocol.CreateChildTaskRequest{
		Title:        "Impl Fast",
		Goal:         "Implement recommended cache",
		SettlePolicy: "immediate",
		AfterTaskID:  resFast.Task.TaskID,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create fast-path child = %d: %s", code, string(raw))
	}
	var implFast protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &implFast)
	dfImplFast := col.waitTask(t, implFast.Task.TaskID, 5*time.Second)
	if !strings.Contains(dfImplFast.Prompt, "PURE_TEXT_RESEARCH_CONCLUSION_42") || !strings.Contains(dfImplFast.Prompt, "Implement recommended cache") {
		t.Fatalf("expected fast-path pipeline child prompt to preserve predecessor pure-text summary, got:\n%s", dfImplFast.Prompt)
	}
	finishAttemptWithReply(t, env, dfImplFast, "prov_if", "done", protocol.AttemptSucceeded)
}

func TestCrossProjectPipelineCheckpointIsolation(t *testing.T) {
	t.Parallel()
	env := setupLightMultiProjectHub(t)
	col := newDispatchCollector(env)
	ctx := context.Background()

	code, raw := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title: "Cross-Project Parent",
		Goal:  "Coordinate demo-app -> billing-app pipeline",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create parent = %d: %s", code, string(raw))
	}
	var parent protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &parent)
	dfP1 := col.waitTask(t, parent.Task.TaskID, 5*time.Second)
	finishAttemptWithReply(t, env, dfP1, "prov_xpp", "idle", protocol.AttemptSucceeded)

	// Stage A in demo-app
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+parent.Task.TaskID+"/children", protocol.CreateChildTaskRequest{
		ProjectID:    "demo-app",
		Title:        "Demo API Stage",
		Goal:         "Update demo-app schema",
		SettlePolicy: "immediate",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create demo stage = %d: %s", code, string(raw))
	}
	var demoChild protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &demoChild)
	dfDemo := col.waitTask(t, demoChild.Task.TaskID, 5*time.Second)

	// Queued Stage B in billing-app (DIFFERENT project!) with after_task_id = demoChild
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+parent.Task.TaskID+"/children", protocol.CreateChildTaskRequest{
		ProjectID:    "billing-app",
		Title:        "Billing Consumer Queued",
		Goal:         "Consume demo schema in billing-app",
		SettlePolicy: "immediate",
		AfterTaskID:  demoChild.Task.TaskID,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create cross-project queued stage = %d: %s", code, string(raw))
	}
	var billingQueued protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &billingQueued)

	// Register a formal delivery on demoChild's attempt in demo-app before completing it.
	const demoDeliveryID = "dlv_demo_cross_001"
	now := time.Now().UnixMilli()
	if _, err := env.st.WriteDB().ExecContext(ctx, `
		INSERT INTO deliveries (
			delivery_id, project_id, task_id, attempt_id, source_machine_id, repo_identity,
			base_sha, head_sha, git_ref, kind, summary, manifest_json, created_at
		) VALUES (?, 'demo-app', ?, ?, 'hub-node', 'folder:demo-app', 'aaa111', 'bbb222', 'refs/deliveries/dlv_demo_cross_001', 'code_diff', 'Added /v2/invoice endpoint', '{"filesChanged":2,"insertions":40,"deletions":5}', ?)
	`, demoDeliveryID, demoChild.Task.TaskID, dfDemo.AttemptID, now); err != nil {
		t.Fatalf("insert demo delivery: %v", err)
	}
	if _, err := env.st.WriteDB().ExecContext(ctx, `UPDATE attempts SET output_delivery_id = ? WHERE attempt_id = ?`, demoDeliveryID, dfDemo.AttemptID); err != nil {
		t.Fatalf("bind attempt output_delivery_id: %v", err)
	}
	if _, err := env.st.WriteDB().ExecContext(ctx, `UPDATE tasks SET latest_delivery_id = ? WHERE task_id = ?`, demoDeliveryID, demoChild.Task.TaskID); err != nil {
		t.Fatalf("bind task latest_delivery_id: %v", err)
	}

	finishAttemptWithReply(t, env, dfDemo, "prov_demo", "DEMO_SCHEMA_READY_V2", protocol.AttemptSucceeded)

	// Queued billing-app child MUST NOT receive demo-app's delivery ID in InputDeliveryID,
	// while its handoff prompt MUST include both DEMO_SCHEMA_READY_V2 and dlv_demo_cross_001!
	dfBillingQ := col.waitTask(t, billingQueued.Task.TaskID, 5*time.Second)
	attBillingQ, _ := env.st.GetAttemptRecord(ctx, dfBillingQ.AttemptID)
	if dfBillingQ.InputDelivery != nil || attBillingQ.InputDeliveryID != "" {
		t.Fatalf("cross-project pipeline MUST NOT set InputDelivery to predecessor project's delivery, got frame=%+v db=%q", dfBillingQ.InputDelivery, attBillingQ.InputDeliveryID)
	}
	if !strings.Contains(dfBillingQ.Prompt, "DEMO_SCHEMA_READY_V2") || !strings.Contains(dfBillingQ.Prompt, demoDeliveryID) {
		t.Fatalf("expected cross-project queued handoff prompt to include summary & delivery ref, got:\n%s", dfBillingQ.Prompt)
	}
	finishAttemptWithReply(t, env, dfBillingQ, "prov_billq", "billing queued done", protocol.AttemptSucceeded)

	// Fast-path Stage C in billing-app after demoChild already succeeded:
	// MUST ALSO keep InputDelivery == nil / InputDeliveryID == "" while preserving summary & delivery ref in prompt!
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+parent.Task.TaskID+"/children", protocol.CreateChildTaskRequest{
		ProjectID:    "billing-app",
		Title:        "Billing Consumer Fast",
		Goal:         "Fast path cross-project follow-on",
		SettlePolicy: "immediate",
		AfterTaskID:  demoChild.Task.TaskID,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create cross-project fast stage = %d: %s", code, string(raw))
	}
	var billingFast protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &billingFast)
	dfBillingF := col.waitTask(t, billingFast.Task.TaskID, 5*time.Second)
	attBillingF, _ := env.st.GetAttemptRecord(ctx, dfBillingF.AttemptID)
	if dfBillingF.InputDelivery != nil || attBillingF.InputDeliveryID != "" {
		t.Fatalf("cross-project fast-path pipeline MUST NOT set InputDelivery, got frame=%+v db=%q", dfBillingF.InputDelivery, attBillingF.InputDeliveryID)
	}
	if !strings.Contains(dfBillingF.Prompt, "DEMO_SCHEMA_READY_V2") || !strings.Contains(dfBillingF.Prompt, demoDeliveryID) {
		t.Fatalf("expected cross-project fast-path handoff prompt to include summary & delivery ref, got:\n%s", dfBillingF.Prompt)
	}
	finishAttemptWithReply(t, env, dfBillingF, "prov_billf", "billing fast done", protocol.AttemptSucceeded)
}

func seedPipelineDelivery(t *testing.T, env *busHubTestEnv) string {
	t.Helper()
	res, err := env.st.CreateManualImportDelivery(t.Context(), store.ManualImportParams{
		ProjectID: "demo-app", DeliveryID: "dlv_target", SourceMachineID: "hub-node",
		GitRef: "refs/orbit/deliveries/dlv_target", Summary: "review target",
		BaseSHA: strings.Repeat("1", 40), HeadSHA: strings.Repeat("2", 40),
	})
	if err != nil {
		t.Fatal(err)
	}
	return res.Delivery.DeliveryID
}

func TestPipelineQueuedChildKeepsExplicitDelivery(t *testing.T) {
	t.Parallel()
	env := setupLightMultiProjectHub(t)
	col := newDispatchCollector(env)
	code, raw := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title: "Parent", Goal: "Initial parent turn", Adapter: protocol.AdapterAgy,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create parent: %d %s", code, raw)
	}
	var parentTask protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &parentTask)
	parent := col.waitTask(t, parentTask.Task.TaskID, 5*time.Second)

	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+parent.TaskID+"/children", protocol.CreateChildTaskRequest{
		Title: "Child", Goal: "Child work", SettlePolicy: "immediate",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create predecessor: %d %s", code, raw)
	}
	var predTask protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &predTask)
	predecessor := col.waitTask(t, predTask.Task.TaskID, 5*time.Second)

	target := seedPipelineDelivery(t, env)
	code, raw = env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Goal: "review frozen delivery", ParentTaskID: parent.TaskID, AfterTaskID: predecessor.TaskID, InputDeliveryID: target,
	}, nil)
	var child protocol.CreateTaskResponse
	if code != http.StatusCreated || json.Unmarshal(raw, &child) != nil || child.Attempt != nil {
		t.Fatalf("queued child: %d %s", code, raw)
	}
	finishAttemptWithReply(t, env, predecessor, "sid", "done", protocol.AttemptSucceeded)
	df := col.waitTask(t, child.Task.TaskID, 5*time.Second)
	got, err := env.st.GetAttemptRecord(t.Context(), df.AttemptID)
	if err != nil || !got.PinnedInputDelivery || got.InputDeliveryID != target || df.InputDelivery == nil || df.InputDelivery.DeliveryID != target || df.InputDelivery.AllowWorktreeDrift {
		t.Fatalf("target=%s, attempt=%+v, dispatch=%+v, err=%v", target, got, df.InputDelivery, err)
	}
}

func TestPipelineRejectsMissingAndForeignInputDelivery(t *testing.T) {
	t.Parallel()
	env := setupLightMultiProjectHub(t)
	foreign := seedPipelineDelivery(t, env)
	for _, id := range []string{"dlv_missing", foreign} {
		code, raw := env.doAPI(t, http.MethodPost, "/api/projects/billing-app/tasks", protocol.CreateTaskRequest{Goal: "review", InputDeliveryID: id}, nil)
		var created protocol.CreateTaskResponse
		if code != http.StatusCreated || json.Unmarshal(raw, &created) != nil || created.Attempt == nil {
			t.Fatalf("%d: %s", code, raw)
		}
		got, err := env.st.GetAttemptRecord(t.Context(), created.Attempt.AttemptID)
		if err != nil || got.State != protocol.AttemptFailed || got.ErrorCode != "ERR_INPUT_DELIVERY" || !strings.Contains(got.ErrorDetail, id) {
			t.Fatalf("invalid input %s: %+v, %v", id, got, err)
		}
	}
}
