package hub_test

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

func TestLegacyMultiLevelAuthStrictOneHopAndDelegationProjection(t *testing.T) {
	t.Parallel()
	_, st, ts, runnerToken := setupSubsessionHub(t)
	ctx := context.Background()
	runnerHeaders := map[string]string{
		"X-Orbit-Machine-Id": "hub-node",
		"Authorization":      "Bearer " + runnerToken,
	}

	root, err := st.CreateTask(ctx, store.CreateTaskParams{
		ProjectID:     "demo-app",
		Title:         "Root Task",
		Goal:          "Root goal",
		MachineID:     "hub-node",
		CreateAttempt: true,
		LeaseTTLMs:    60000,
	})
	if err != nil {
		t.Fatal(err)
	}
	child1, err := st.CreateTask(ctx, store.CreateTaskParams{
		ProjectID:     "demo-app",
		ParentTaskID:  root.Task.TaskID,
		Title:         "Child 1",
		Goal:          "Child 1 goal",
		MachineID:     "hub-node",
		CreateAttempt: true,
		LeaseTTLMs:    60000,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Child 2 starts IDLE so we can test direct idle attempt projection; Child 3 starts BUSY so we can test queued->dequeued projection!
	child2Idle, err := st.CreateTask(ctx, store.CreateTaskParams{
		ProjectID:     "demo-app",
		ParentTaskID:  root.Task.TaskID,
		Title:         "Child 2 Idle",
		Goal:          "Child 2 goal",
		MachineID:     "hub-node",
		CreateAttempt: false,
	})
	if err != nil {
		t.Fatal(err)
	}
	child3Busy, err := st.CreateTask(ctx, store.CreateTaskParams{
		ProjectID:     "demo-app",
		ParentTaskID:  root.Task.TaskID,
		Title:         "Child 3 Busy",
		Goal:          "Child 3 goal",
		MachineID:     "hub-node",
		CreateAttempt: true,
		LeaseTTLMs:    60000,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Seed a legacy pre-v4 depth-2 grandchild directly into SQLite (historical records preserved, never deleted).
	now := time.Now().UnixMilli()
	grandchildID := "tsk_legacy_grandchild_1"
	grandchildAttID := "att_legacy_grandchild_1"
	if _, err := st.WriteDB().ExecContext(ctx, `
		INSERT INTO tasks (
			task_id, project_id, parent_task_id, title, goal,
			required_capability, required_resources, preferred_adapter,
			desired_config_json, state, active_attempt_id, created_by, version, created_at, updated_at
		) VALUES (?, 'demo-app', ?, 'Legacy Grandchild', 'Old depth-2 task', 'primary-dev', '[]', 'agy', '{}', 'running', ?, 'human', 1, ?, ?)
	`, grandchildID, child1.Task.TaskID, grandchildAttID, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := st.WriteDB().ExecContext(ctx, `
		INSERT INTO attempts (
			attempt_id, task_id, project_id, attempt_no, machine_id, adapter,
			trigger_kind, trigger_payload_json, state, lease_token, lease_expires_at, started_at
		) VALUES (?, ?, 'demo-app', 1, 'hub-node', 'agy', 'initial', '{}', 'running', 'tok_gc', ?, ?)
	`, grandchildAttID, grandchildID, now+60000, now); err != nil {
		t.Fatal(err)
	}

	// 1. Strict 1-hop authorization:
	//    - root -> grandchild: read / send / cancel ALL forbidden (403)
	//    - child1 -> grandchild: read / send / cancel ALL forbidden (403), sealing legacy depth-2 control paths!
	for _, caller := range []struct {
		name   string
		taskID string
		attID  string
	}{
		{"root", root.Task.TaskID, root.Attempt.AttemptID},
		{"child1", child1.Task.TaskID, child1.Attempt.AttemptID},
	} {
		for _, ep := range []string{"/api/runner/delegate/read", "/api/runner/delegate/send", "/api/runner/delegate/cancel"} {
			resp, body := doJSONReq(t, http.MethodPost, ts.URL+ep, map[string]any{
				"parentTaskId":    caller.taskID,
				"parentAttemptId": caller.attID,
				"childTaskId":     grandchildID,
				"message":         "must be denied",
				"reason":          "must be denied",
			}, runnerHeaders)
			if resp.StatusCode != http.StatusForbidden {
				t.Fatalf("expected 403 for %s -> legacy grandchild on %s, got %d: %s", caller.name, ep, resp.StatusCode, string(body))
			}
		}
	}

	// Verify legacy grandchild record is still preserved in DB
	if _, err := st.GetTask(ctx, grandchildID); err != nil {
		t.Fatalf("legacy grandchild record should be preserved, got err=%v", err)
	}

	// 2. Sibling send to IDLE sibling -> AttemptView projects delegatedFromTaskId/delegatedRelation AND sender gets delegation.sent event!
	resp, body := doJSONReq(t, http.MethodPost, ts.URL+"/api/runner/delegate/send", map[string]any{
		"parentTaskId":    child1.Task.TaskID,
		"parentAttemptId": child1.Attempt.AttemptID,
		"childTaskId":     child2Idle.Task.TaskID,
		"message":         "Schema is ready for integration",
		"mode":            "queue",
	}, runnerHeaders)
	if resp.StatusCode != http.StatusAccepted && resp.StatusCode != http.StatusCreated {
		t.Fatalf("sibling send to idle child2 failed (%d): %s", resp.StatusCode, string(body))
	}
	tlChild2, err := st.GetTaskTimeline(ctx, child2Idle.Task.TaskID, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(tlChild2.Attempts) != 1 || tlChild2.Attempts[0].DelegatedFromTaskID != child1.Task.TaskID || tlChild2.Attempts[0].DelegatedRelation != "sibling" {
		t.Fatalf("expected idle sibling AttemptView delegation origin projected, got %+v", tlChild2.Attempts)
	}

	// 3. Sibling send to BUSY sibling -> queued -> after active attempt completes and ConsumeNextPendingInput runs, AttemptView STILL projects origin!
	resp, body = doJSONReq(t, http.MethodPost, ts.URL+"/api/runner/delegate/send", map[string]any{
		"parentTaskId":    child1.Task.TaskID,
		"parentAttemptId": child1.Attempt.AttemptID,
		"childTaskId":     child3Busy.Task.TaskID,
		"message":         "Queued sibling handoff",
		"mode":            "queue",
	}, runnerHeaders)
	if resp.StatusCode != http.StatusAccepted && resp.StatusCode != http.StatusCreated {
		t.Fatalf("sibling send to busy child3 failed (%d): %s", resp.StatusCode, string(body))
	}
	// Finish child3Busy's initial attempt and consume its queued input
	if _, err := st.WriteDB().ExecContext(ctx, `UPDATE attempts SET state = 'succeeded', finished_at = ? WHERE attempt_id = ?`, now+10, child3Busy.Attempt.AttemptID); err != nil {
		t.Fatal(err)
	}
	if _, err := st.WriteDB().ExecContext(ctx, `UPDATE tasks SET state = 'in_review', active_attempt_id = NULL WHERE task_id = ?`, child3Busy.Task.TaskID); err != nil {
		t.Fatal(err)
	}
	_, dispatchedAtt, _, err := st.ConsumeNextPendingInput(ctx, store.ConsumeNextPendingInputParams{
		TaskID:     child3Busy.Task.TaskID,
		MachineID:  "hub-node",
		Adapter:    protocol.AdapterAgy,
		LeaseTTLMs: 60000,
	})
	if err != nil || dispatchedAtt == nil {
		t.Fatalf("ConsumeNextPendingInput failed: att=%+v err=%v", dispatchedAtt, err)
	}
	tlChild3, err := st.GetTaskTimeline(ctx, child3Busy.Task.TaskID, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(tlChild3.Attempts) != 2 || tlChild3.Attempts[1].DelegatedFromTaskID != child1.Task.TaskID || tlChild3.Attempts[1].DelegatedRelation != "sibling" {
		t.Fatalf("expected dequeued sibling AttemptView delegation origin projected, got %+v", tlChild3.Attempts)
	}

	// 4. Sender timeline MUST contain outbound delegation.sent events for both sends!
	tlSender, err := st.GetTaskTimeline(ctx, child1.Task.TaskID, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	sentTargets := map[string]string{}
	for _, ev := range tlSender.Events {
		if ev.Kind == protocol.EventDelegationSent && ev.AttemptID == child1.Attempt.AttemptID {
			tid, _ := ev.Payload["targetTaskId"].(string)
			rel, _ := ev.Payload["relation"].(string)
			sentTargets[tid] = rel
		}
	}
	if sentTargets[child2Idle.Task.TaskID] != "sibling" || sentTargets[child3Busy.Task.TaskID] != "sibling" {
		t.Fatalf("expected delegation.sent events on sender timeline for both targets, got %+v", sentTargets)
	}
}
