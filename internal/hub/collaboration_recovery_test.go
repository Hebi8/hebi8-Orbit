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

// TestTerminalAttemptSettlementCrashRecovery verifies that a crash right after terminal attempt
// DB commit (wave2_settled = 0, before async orchestration runs) is cleanly recovered
// by RecoverPendingOrchestration across restart for ReviewGate, delegation edge, and WakeGate.
func TestTerminalAttemptSettlementCrashRecovery(t *testing.T) {
	t.Parallel()
	env := setupMultiProjectBus(t)
	col := newDispatchCollector(env)
	ctx := context.Background()

	// Pause background maintenance to simulate a crash immediately after DB terminal commit.
	env.maintCancel()
	env.maintWG.Wait()

	// Create parent + Worker with ReviewGate.
	code, raw := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title:   "Crash Recovery Parent",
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
		"title":           "Worker Unsettled",
		"goal":            "Build feature",
		"adapter":         "agy",
		"reviewGate": map[string]any{
			"adapter":   "agy",
			"maxRounds": 2,
			"rubric":    "check correctness",
		},
	})
	if code != http.StatusCreated {
		t.Fatalf("spawn worker = %d: %s", code, string(raw))
	}
	var worker protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &worker)
	dfWorker := col.waitTask(t, worker.Task.TaskID, 5*time.Second)

	// Also create a top-level delegated task with delegation edge back to parent, plus an armed WakeGate.
	code, raw = env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title:             "Delegated Unsettled Task",
		Goal:              "Run delegated work",
		Adapter:           protocol.AdapterAgy,
		DelegatedByTaskID: parent.Task.TaskID,
		NotifyUpstream:    true,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create delegated task = %d: %s", code, string(raw))
	}
	var deleg protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &deleg)
	dfDeleg := col.waitTask(t, deleg.Task.TaskID, 5*time.Second)

	// Arm a WakeGate waiting on BOTH tasks succeeding.
	code, raw = env.doAPI(t, http.MethodPost, "/api/v1/bus/gates", map[string]any{
		"target_mailbox": "task:" + parent.Task.TaskID,
		"title":          "Unsettled Recovery Gate",
		"required_facts": []string{
			fmt.Sprintf("task:%s=succeeded", worker.Task.TaskID),
			fmt.Sprintf("task:%s=succeeded", deleg.Task.TaskID),
		},
		"wake_prompt": "Both unsettled attempts recovered",
	}, nil)
	if code != http.StatusOK && code != http.StatusCreated {
		t.Fatalf("create wake gate = %d: %s", code, string(raw))
	}
	var wgResp struct {
		GateID string `json:"gate_id"`
	}
	_ = json.Unmarshal(raw, &wgResp)

	// Simulate crash directly after terminal DB commit: set both attempts succeeded + wave2_settled = 0
	// without invoking notifyChildTaskProgressAsync!
	now := time.Now().UnixMilli()
	for _, pair := range [][2]string{{worker.Task.TaskID, dfWorker.AttemptID}, {deleg.Task.TaskID, dfDeleg.AttemptID}} {
		if _, err := env.st.WriteDB().ExecContext(ctx, `
			UPDATE attempts SET state = 'succeeded', finished_at = ?, wave2_settled = 0 WHERE attempt_id = ?
		`, now, pair[1]); err != nil {
			t.Fatalf("mark attempt unsettled: %v", err)
		}
		if _, err := env.st.WriteDB().ExecContext(ctx, `
			UPDATE tasks SET state = 'in_review', active_attempt_id = NULL, updated_at = ? WHERE task_id = ?
		`, now, pair[0]); err != nil {
			t.Fatalf("mark task in_review: %v", err)
		}
	}

	unsettledBefore, err := env.st.ListUnsettledAttempts(ctx)
	if err != nil || len(unsettledBefore) < 2 {
		t.Fatalf("expected >=2 unsettled attempts before recovery, got %+v err=%v", unsettledBefore, err)
	}

	// Run RecoverPendingOrchestration (as happens on Hub restart / StartMaintenance).
	env.srv.RecoverPendingOrchestration(ctx)

	// 1. ReviewGate transitioned to in_review (round 1) and spawned Reviewer.
	rg, found, err := env.st.GetReviewGateByWorker(ctx, worker.Task.TaskID)
	if err != nil || !found || rg.State != "in_review" || rg.CurrentRound != 1 || rg.ReviewerTaskID == "" {
		t.Fatalf("expected ReviewGate recovered to in_review round 1 with reviewer, got %+v found=%v err=%v", rg, found, err)
	}
	_ = col.waitTask(t, rg.ReviewerTaskID, 5*time.Second)

	// 2. Delegation edge fired & delivered.
	var edgeState string
	var edgeDelivered int
	if err := env.st.ReadDB().QueryRowContext(ctx, `
		SELECT state, bus_delivered FROM wakeup_edges WHERE from_task_id = ? AND kind = 'delegation'
	`, deleg.Task.TaskID).Scan(&edgeState, &edgeDelivered); err != nil || edgeState != "fired" || edgeDelivered != 1 {
		t.Fatalf("expected delegation edge fired & bus_delivered=1 after recovery, got state=%q deliv=%d err=%v", edgeState, edgeDelivered, err)
	}

	// 3. WakeGate satisfied & triggered.
	var wgState string
	if err := env.st.ReadDB().QueryRowContext(ctx, `SELECT state FROM wake_gates WHERE gate_id = ?`, wgResp.GateID).Scan(&wgState); err != nil || wgState != "triggered" {
		t.Fatalf("expected wake_gate triggered after recovery, got state=%q err=%v", wgState, err)
	}

	// 4. Both attempts now have wave2_settled = 1.
	for _, aid := range []string{dfWorker.AttemptID, dfDeleg.AttemptID} {
		var settled int
		if err := env.st.ReadDB().QueryRowContext(ctx, `SELECT wave2_settled FROM attempts WHERE attempt_id = ?`, aid).Scan(&settled); err != nil || settled != 1 {
			t.Fatalf("expected wave2_settled=1 for %s, got %d err=%v", aid, settled, err)
		}
	}
}

func TestRecoverableExpiryDefersOrchestrationAndDeliversChildCompletion(t *testing.T) {
	t.Parallel()
	env := setupMultiProjectBus(t)
	col := newDispatchCollector(env)
	ctx := context.Background()

	env.maintCancel()
	env.maintWG.Wait()

	// Create parent in _scratch so child completions need no git mirror setup.
	code, raw := env.doAPI(t, http.MethodPost, "/api/projects/_scratch/tasks", protocol.CreateTaskRequest{
		Title:   "Outage Recovery Parent",
		Goal:    "Coordinate worker & pipeline",
		Adapter: protocol.AdapterAgy,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create parent = %d: %s", code, string(raw))
	}
	var parent protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &parent)
	dfParent := col.waitTask(t, parent.Task.TaskID, 5*time.Second)

	// Spawn Child 1 (Worker with ReviewGate) + Child 2 (Pipeline successor after Child 1) + Child 3 (direct notify child).
	code, raw = env.doRunnerDelegate(t, "spawn", map[string]any{
		"parentTaskId":    parent.Task.TaskID,
		"parentAttemptId": dfParent.AttemptID,
		"title":           "Gated Worker",
		"goal":            "Produce answer",
		"adapter":         "agy",
		"reviewGate": map[string]any{
			"adapter":   "agy",
			"maxRounds": 2,
			"rubric":    "must be complete",
		},
	})
	if code != http.StatusCreated {
		t.Fatalf("spawn worker = %d: %s", code, string(raw))
	}
	var worker protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &worker)
	dfWorker := col.waitTask(t, worker.Task.TaskID, 5*time.Second)

	code, raw = env.doRunnerDelegate(t, "spawn", map[string]any{
		"parentTaskId":    parent.Task.TaskID,
		"parentAttemptId": dfParent.AttemptID,
		"title":           "Downstream Pipeline Step",
		"goal":            "Run after worker",
		"adapter":         "agy",
		"afterTaskId":     worker.Task.TaskID,
	})
	if code != http.StatusCreated {
		t.Fatalf("spawn pipeline child = %d: %s", code, string(raw))
	}
	var pipeChild protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &pipeChild)

	code, raw = env.doRunnerDelegate(t, "spawn", map[string]any{
		"parentTaskId":    parent.Task.TaskID,
		"parentAttemptId": dfParent.AttemptID,
		"title":           "Direct Child",
		"goal":            "Report directly to parent",
		"adapter":         "agy",
		"settlePolicy":    "immediate",
	})
	if code != http.StatusCreated {
		t.Fatalf("spawn direct child = %d: %s", code, string(raw))
	}
	var directChild protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &directChild)
	dfDirect := col.waitTask(t, directChild.Task.TaskID, 5*time.Second)

	// Mark both active child attempts running on col's runner instance.
	workerRec, _ := env.st.GetAttemptRecord(ctx, dfWorker.AttemptID)
	directRec, _ := env.st.GetAttemptRecord(ctx, dfDirect.AttemptID)
	for _, df := range []protocol.AttemptDispatchFrame{dfWorker, dfDirect} {
		if _, err := env.st.IngestOutboxBatch(ctx, "hub-node", workerRec.RunnerInstanceID, protocol.AttemptOutboxBatchFrame{
			AttemptID: df.AttemptID, LeaseToken: df.LeaseToken,
			Items: []protocol.OutboxItem{{
				OutboxSeq: 1, EventID: "run_" + df.AttemptID, FrameType: protocol.OutboxFrameState,
				Payload: map[string]any{"state": "running", "providerSessionId": "sess_" + df.AttemptID},
			}},
		}); err != nil {
			t.Fatalf("mark running %s: %v", df.AttemptID, err)
		}
	}

	// Simulate >45s network outage: ScanExpiredAttempts + RecoverPendingOrchestration + ProcessPendingChildNotifications ALL run!
	past := time.Now().Add(-time.Minute).UnixMilli()
	_ = env.st.UpdateAttemptLeaseExpiry(ctx, dfWorker.AttemptID, past)
	_ = env.st.UpdateAttemptLeaseExpiry(ctx, dfDirect.AttemptID, past)
	if ids, _, err := env.st.ScanExpiredAttempts(ctx, time.Now().UnixMilli()); err != nil || len(ids) != 2 {
		t.Fatalf("ScanExpiredAttempts = %v, err=%v", ids, err)
	}
	env.srv.RecoverPendingOrchestration(ctx)
	env.srv.ProcessPendingChildNotifications(ctx)

	// 1. ReviewGate MUST remain 'active' (NOT escalated!) and downstream pipeline task MUST remain 'queued' (NOT cancelled!).
	rgDuring, found, err := env.st.GetReviewGateByWorker(ctx, worker.Task.TaskID)
	if err != nil || !found || rgDuring.State != "active" {
		t.Fatalf("expected review_gate still active during recoverable outage, got %+v found=%v err=%v", rgDuring, found, err)
	}
	pipeDuring, err := env.st.GetTask(ctx, pipeChild.Task.TaskID)
	if err != nil || pipeDuring.State != protocol.TaskStateQueued {
		t.Fatalf("expected downstream pipeline child still queued during recoverable outage, got %+v err=%v", pipeDuring, err)
	}

	// 2. Direct child's 'expired' receipt WAS delivered during the outage; now re-adopt both attempts via late heartbeat and finish succeeded!
	var directNotifStatus string
	if err := env.st.ReadDB().QueryRowContext(ctx, `SELECT status FROM child_parent_notifications WHERE child_attempt_id = ?`, dfDirect.AttemptID).Scan(&directNotifStatus); err != nil || directNotifStatus != "delivered" {
		t.Fatalf("expected direct child expired notification already delivered before reconnect, got %q err=%v", directNotifStatus, err)
	}

	nowMs := time.Now().UnixMilli()
	renewRes, err := env.st.RenewMachineLeasesWithDetails(ctx, "hub-node", directRec.RunnerInstanceID, []protocol.LiveAttemptLease{
		{AttemptID: dfWorker.AttemptID, LeaseToken: dfWorker.LeaseToken},
		{AttemptID: dfDirect.AttemptID, LeaseToken: dfDirect.LeaseToken},
	}, nil, nil, nowMs, 45000)
	if err != nil || len(renewRes.ExpiredAttemptIDs) != 0 {
		t.Fatalf("late heartbeat renewal failed: %+v err=%v", renewRes, err)
	}

	// Simulate a delayed async EventAttemptFinished(AttemptExpired) goroutine arriving AFTER re-adoption:
	// settleTerminalAttempt MUST ignore the stale event and keep ReviewGate active + downstream pipeline queued!
	env.srv.SettleTerminalAttemptForTest(ctx, worker.Task.TaskID, dfWorker.AttemptID, protocol.AttemptExpired)
	if rgCheck, found, err := env.st.GetReviewGateByWorker(ctx, worker.Task.TaskID); err != nil || !found || rgCheck.State != "active" {
		t.Fatalf("stale async AttemptExpired event escalated re-adopted review_gate: %+v found=%v err=%v", rgCheck, found, err)
	}
	if pipeCheck, err := env.st.GetTask(ctx, pipeChild.Task.TaskID); err != nil || pipeCheck.State != protocol.TaskStateQueued {
		t.Fatalf("stale async AttemptExpired event cancelled downstream pipeline child: %+v err=%v", pipeCheck, err)
	}

	// Finish both re-adopted attempts as succeeded!
	for _, df := range []protocol.AttemptDispatchFrame{dfWorker, dfDirect} {
		out, err := env.st.IngestOutboxBatch(ctx, "hub-node", directRec.RunnerInstanceID, protocol.AttemptOutboxBatchFrame{
			AttemptID: df.AttemptID, LeaseToken: df.LeaseToken,
			Items: []protocol.OutboxItem{
				{OutboxSeq: 2, EventID: "msg_" + df.AttemptID, FrameType: protocol.OutboxFrameEvents, Payload: map[string]any{
					"events": []map[string]any{{
						"eventId": "ev_msg_" + df.AttemptID, "kind": string(protocol.EventACPMessageBatch),
						"visibility": string(protocol.VisibilityRawACP), "actorKind": string(protocol.ActorAgent),
						"actorId": "agy", "payload": map[string]any{"text": "FINAL_SUCCESS_" + df.AttemptID},
						"createdAt": time.Now().UnixMilli(),
					}},
				}},
				{OutboxSeq: 3, EventID: "ok_" + df.AttemptID, FrameType: protocol.OutboxFrameState, Payload: map[string]any{
					"state": "succeeded", "stopReason": "end_turn", "completionSource": "prompt_end_turn",
				}},
			},
		})
		if err != nil || !out.AttemptSucceeded {
			t.Fatalf("ingest succeeded for %s = %+v, err=%v", df.AttemptID, out, err)
		}
	}

	env.srv.RecoverPendingOrchestration(ctx)
	env.srv.ProcessPendingChildNotifications(ctx)

	// 3. Worker's ReviewGate MUST advance cleanly to round 1 in_review!
	rgAfter, found, err := env.st.GetReviewGateByWorker(ctx, worker.Task.TaskID)
	if err != nil || !found || rgAfter.State != "in_review" || rgAfter.CurrentRound != 1 {
		t.Fatalf("expected review_gate advanced to in_review round 1 after recovery, got %+v found=%v err=%v", rgAfter, found, err)
	}

	// 4. Direct child's real succeeded receipt MUST also be delivered into parent's busd mailbox (not blocked by UNIQUE or deduplicated by expired receipt)!
	page, pErr := env.srv.BusBridge().PeekUnreadMessages(ctx, "task:"+parent.Task.TaskID, 20)
	if pErr != nil {
		t.Fatalf("PeekUnreadMessages: %v", pErr)
	}
	foundExpired := false
	foundSucceeded := false
	for _, msg := range page.Messages {
		if strings.HasPrefix(msg.IdempotencyKey, "child_receipt:"+dfDirect.AttemptID+":expired:") {
			foundExpired = true
		}
		if msg.IdempotencyKey == "child_receipt:"+dfDirect.AttemptID && strings.Contains(msg.Body, "- 状态: succeeded") && strings.Contains(string(msg.Meta), `"childState":"succeeded"`) {
			foundSucceeded = true
		}
	}
	if !foundExpired || !foundSucceeded {
		t.Fatalf("expected both distinct expired and fresh succeeded child receipts in parent mailbox, got expired=%v succeeded=%v msgs=%+v", foundExpired, foundSucceeded, page.Messages)
	}
}
