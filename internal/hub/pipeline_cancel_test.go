package hub_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

// TestSteerWindowDoesNotCascadeCancelDownstream verifies that while an upstream
// pipeline task A is in a Steer transition window (active_attempt_id=NULL, state='cancelled',
// pending_queue_drain=1, pending_steer_input_id!=”) neither RecoverPendingOrchestration nor
// CancelDownstreamPipelineTasks falsely cancels downstream queued task B.
func TestSteerWindowDoesNotCascadeCancelDownstream(t *testing.T) {
	t.Parallel()
	env := setupLightMultiProjectHub(t)
	col := newDispatchCollector(env)
	ctx := context.Background()

	code, raw := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title:   "Steer Pipeline Parent",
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
		"title":           "Stage A",
		"goal":            "Do stage A",
		"adapter":         "agy",
	})
	if code != http.StatusCreated {
		t.Fatalf("spawn A = %d: %s", code, string(raw))
	}
	var taskA protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &taskA)
	dfA1 := col.waitTask(t, taskA.Task.TaskID, 5*time.Second)
	sendAttemptRunningOnly(t, env, dfA1, 1)

	code, raw = env.doRunnerDelegate(t, "spawn", map[string]any{
		"parentTaskId":    parent.Task.TaskID,
		"parentAttemptId": dfParent.AttemptID,
		"title":           "Stage B",
		"goal":            "Do stage B after A",
		"adapter":         "agy",
		"afterTaskId":     taskA.Task.TaskID,
	})
	if code != http.StatusCreated {
		t.Fatalf("spawn B = %d: %s", code, string(raw))
	}
	var taskB protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &taskB)
	if taskB.Task.State != protocol.TaskStateQueued {
		t.Fatalf("expected B queued, got %s", taskB.Task.State)
	}

	// Human steers A -> marks active attempt cancel_reason_kind='steer' and enqueues steered input.
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+taskA.Task.TaskID+"/followup", protocol.FollowupTaskRequest{
		Message: "Pivot stage A approach",
		Mode:    protocol.FollowupModeSteer,
	}, nil)
	if code != http.StatusCreated && code != http.StatusOK && code != http.StatusAccepted {
		t.Fatalf("steer A = %d: %s", code, string(raw))
	}
	var steerResp protocol.FollowupTaskResponse
	_ = json.Unmarshal(raw, &steerResp)
	if steerResp.PendingInput == nil {
		t.Fatalf("expected steered pending input, got %+v", steerResp)
	}

	// Simulate exact Steer transition window directly in DB before steered attempt starts:
	// old attempt is cancelled(steer), A.state='cancelled', active_attempt_id=NULL, pending_queue_drain=1, pending_steer_input_id=steerInputID.
	now := time.Now().UnixMilli()
	if _, err := env.st.WriteDB().ExecContext(ctx, `
		UPDATE attempts SET state = 'cancelled', cancel_reason_kind = 'steer', finished_at = ? WHERE attempt_id = ?
	`, now, dfA1.AttemptID); err != nil {
		t.Fatal(err)
	}
	if _, err := env.st.WriteDB().ExecContext(ctx, `
		UPDATE tasks SET state = 'cancelled', active_attempt_id = NULL, pending_queue_drain = 1, pending_steer_input_id = ? WHERE task_id = ?
	`, steerResp.PendingInput.InputID, taskA.Task.TaskID); err != nil {
		t.Fatal(err)
	}

	// Both recovery pass AND direct CancelDownstreamPipelineTasks MUST refuse to cancel B!
	items, err := env.st.ListPendingPipelineEdgesForRecovery(ctx)
	if err != nil {
		t.Fatalf("ListPendingPipelineEdgesForRecovery: %v", err)
	}
	for _, it := range items {
		if it.Edge.ToTaskID == taskB.Task.TaskID && it.NeedsCancel {
			t.Fatalf("ListPendingPipelineEdgesForRecovery falsely marked B NeedsCancel during Steer window: %+v", it)
		}
	}
	cancelledIDs, _, err := env.st.CancelDownstreamPipelineTasks(ctx, taskA.Task.TaskID, "stale maintenance during steer")
	if err != nil {
		t.Fatalf("CancelDownstreamPipelineTasks: %v", err)
	}
	if len(cancelledIDs) != 0 {
		t.Fatalf("expected 0 cancelled downstream tasks during Steer window, got %v", cancelledIDs)
	}

	env.srv.RecoverPendingOrchestration(ctx)
	gotB, err := env.st.GetTask(ctx, taskB.Task.TaskID)
	if err != nil || gotB.State != protocol.TaskStateQueued {
		t.Fatalf("expected B still queued after recovery during Steer window, got %+v err=%v", gotB, err)
	}
	var edgeState string
	if err := env.st.ReadDB().QueryRowContext(ctx, `
		SELECT state FROM wakeup_edges WHERE from_task_id = ? AND to_task_id = ? AND kind = 'pipeline'
	`, taskA.Task.TaskID, taskB.Task.TaskID).Scan(&edgeState); err != nil || edgeState != "active" {
		t.Fatalf("expected pipeline edge A->B still active during Steer window, got %q err=%v", edgeState, err)
	}
}

// TestArchiveUnarchiveUnstartedQueuedPipelineChildDoesNotWedgeBarrier verifies that
// archiving an unstarted queued pipeline task B atomically sets B.state='cancelled', so a later
// Unarchive of B cannot leave a zombie queued task blocking the parent's Fan-in Barrier.
func TestArchiveUnarchiveUnstartedQueuedPipelineChildDoesNotWedgeBarrier(t *testing.T) {
	t.Parallel()
	env := setupLightMultiProjectHub(t)
	col := newDispatchCollector(env)
	ctx := context.Background()

	code, raw := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title:   "Barrier Archive Parent",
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
		"title":           "Sibling A",
		"goal":            "Run A",
		"adapter":         "agy",
		"settlePolicy":    "barrier",
		"barrierGroup":    "bg_arch",
	})
	if code != http.StatusCreated {
		t.Fatalf("spawn A = %d: %s", code, string(raw))
	}
	var taskA protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &taskA)
	dfA := col.waitTask(t, taskA.Task.TaskID, 5*time.Second)

	code, raw = env.doRunnerDelegate(t, "spawn", map[string]any{
		"parentTaskId":    parent.Task.TaskID,
		"parentAttemptId": dfParent.AttemptID,
		"title":           "Queued B",
		"goal":            "Run B after A",
		"adapter":         "agy",
		"afterTaskId":     taskA.Task.TaskID,
		"settlePolicy":    "barrier",
		"barrierGroup":    "bg_arch",
	})
	if code != http.StatusCreated {
		t.Fatalf("spawn B = %d: %s", code, string(raw))
	}
	var taskB protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &taskB)

	// Finish parent attempt so parent is idle and ready to receive barrier wakeup once A settles.
	env.finishAttempt(t, dfParent, protocol.AttemptSucceeded)

	// Archive B while B is still queued with 0 attempts -> MUST set B.state='cancelled'.
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+taskB.Task.TaskID+"/archive", map[string]any{}, nil)
	if code != http.StatusOK {
		t.Fatalf("archive B = %d: %s", code, string(raw))
	}
	bArch, err := env.st.GetTask(ctx, taskB.Task.TaskID)
	if err != nil || bArch.State != protocol.TaskStateCancelled {
		t.Fatalf("expected archived unstarted pipeline child B to be cancelled, got %+v err=%v", bArch, err)
	}

	// Unarchive B -> B MUST remain 'cancelled' (not zombie 'queued').
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+taskB.Task.TaskID+"/unarchive", map[string]any{}, nil)
	if code != http.StatusOK {
		t.Fatalf("unarchive B = %d: %s", code, string(raw))
	}
	bUnarch, err := env.st.GetTask(ctx, taskB.Task.TaskID)
	if err != nil || bUnarch.State != protocol.TaskStateCancelled || bUnarch.ArchivedAt != nil {
		t.Fatalf("expected unarchived B to stay cancelled (non-zombie), got %+v err=%v", bUnarch, err)
	}

	// Now finish A -> Barrier MUST release cleanly and wake parent (NOT wedged by unarchived B!).
	finishAttemptWithReply(t, env, dfA, "prov-a", "A finished cleanly", protocol.AttemptSucceeded)
	dfParentWake := col.waitTask(t, parent.Task.TaskID, 5*time.Second)
	if !strings.Contains(dfParentWake.Prompt, taskA.Task.TaskID) {
		t.Fatalf("expected parent barrier wake referencing A (%s), got: %s", taskA.Task.TaskID, dfParentWake.Prompt)
	}
}
