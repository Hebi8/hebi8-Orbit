package hub_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

// TestTerminalAttemptSettlementCrashRecovery verifies that a crash right after terminal attempt
// DB commit (wave2_settled = 0, before async Wave 2 orchestration runs) is cleanly recovered
// by RecoverPendingOrchestration across restart for ReviewGate, delegation edge, and WakeGate.
func TestTerminalAttemptSettlementCrashRecovery(t *testing.T) {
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
