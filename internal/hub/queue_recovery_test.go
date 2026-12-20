package hub_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

// TestQueueBlockedMirrorAndBusdCursorMultiPageCatchup verifies:
//   - Route-blocked queued input events emitted by scheduler.go are mirrored to busd hebi8:inbox.
//   - Advancing Hebi8's busd hebi8:inbox cursor paginates across >100 items up to target event_seq
//     without swallowing newer items with event_seq > target.
func TestQueueBlockedMirrorAndBusdCursorMultiPageCatchup(t *testing.T) {
	env := setupMultiProjectBus(t)
	col := newDispatchCollector(env)
	ctx := context.Background()

	code, raw := env.doAPI(t, http.MethodGet, "/api/hebi8/main", nil, nil)
	if code != http.StatusOK {
		t.Fatalf("GET /api/hebi8/main = %d: %s", code, string(raw))
	}
	var hebi8Main protocol.Hebi8MainResponse
	_ = json.Unmarshal(raw, &hebi8Main)
	hebi8MB := "task:" + hebi8Main.Task.TaskID

	// Part A: Create human task running attempt #1, enqueue a follow-up pinned to an invalid/removed machine
	// so queue drain hits RecordPendingQueueBlocked -> MUST mirror to busd hebi8:inbox!
	code, raw = env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title:   "Queue Blocked Task",
		Goal:    "Run turn 1",
		Adapter: protocol.AdapterAgy,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create task = %d: %s", code, string(raw))
	}
	var qTask protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &qTask)
	dfQ1 := col.waitTask(t, qTask.Task.TaskID, 5*time.Second)
	sendAttemptRunningOnly(t, env, dfQ1, 1)

	// Queue followup and poison its route_json to an unknown machine so consumeAndDispatchNextPendingInput blocks.
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+qTask.Task.TaskID+"/followup", protocol.FollowupTaskRequest{
		Message: "Followup on missing machine",
		Mode:    protocol.FollowupModeQueue,
	}, nil)
	if code != http.StatusAccepted {
		t.Fatalf("queue followup = %d: %s", code, string(raw))
	}
	var qResp protocol.FollowupTaskResponse
	_ = json.Unmarshal(raw, &qResp)
	if _, err := env.st.WriteDB().ExecContext(ctx, `
		UPDATE task_pending_inputs SET route_json = '{"machineId":"ghost-machine-missing"}' WHERE input_id = ?
	`, qResp.PendingInputID); err != nil {
		t.Fatalf("poison pending input route: %v", err)
	}

	// Finish turn 1 -> auto queue drain hits route error -> RecordPendingQueueBlocked + busd hebi8:inbox mirror!
	finishRunningAttemptWithReply(t, env, dfQ1, 2, "Turn 1 done", protocol.AttemptSucceeded)

	waitForCondition(t, 5*time.Second, "queue blocked event mirrored to busd hebi8:inbox", func() bool {
		c, r := env.doAPI(t, http.MethodPost, "/api/v1/bus/news", map[string]any{
			"mailbox_id": hebi8MB,
			"topic_id":   "hebi8:inbox",
			"limit":      50,
			"peek":       true,
		}, nil)
		if c != http.StatusOK {
			return false
		}
		var nr struct {
			Items []struct {
				Payload map[string]any `json:"payload"`
			} `json:"items"`
		}
		if json.Unmarshal(r, &nr) != nil {
			return false
		}
		for _, it := range nr.Items {
			if it.Payload["task_id"] == qTask.Task.TaskID && it.Payload["event_kind"] == string(protocol.EventQueueUpdated) {
				return true
			}
		}
		return false
	})

	// Part B: Drain existing items via --all ack, then ingest 135 items (>100 single-page cap)
	// with event_seq 10001..10135 into busd hebi8:inbox, ack upToSeq=10125, and verify
	// ALL 125 items across 2 pages are consumed while ALL 10 items (10126..10135) remain untouched!
	code, raw = env.doAPI(t, http.MethodPost, "/api/hebi8/inbox/ack", protocol.Hebi8InboxAckRequest{All: true}, nil)
	if code != http.StatusOK {
		t.Fatalf("reset ack all = %d: %s", code, string(raw))
	}
	for i := 1; i <= 135; i++ {
		evSeq := int64(10000 + i)
		code, raw = env.doAPI(t, http.MethodPost, "/api/v1/bus/ingest", map[string]any{
			"topic_id":      "hebi8:inbox",
			"topic_kind":    "custom",
			"topic_title":   "Hebi8 Participated Tasks Inbox",
			"dedup_key":     fmt.Sprintf("r1_6_bulk_%d", evSeq),
			"title":         fmt.Sprintf("Bulk event %d", i),
			"summary":       fmt.Sprintf("Summary %d", i),
			"severity":      "info",
			"suppress_wake": true,
			"payload": map[string]any{
				"task_id":   qTask.Task.TaskID,
				"event_seq": evSeq,
			},
		}, nil)
		if code != http.StatusOK {
			t.Fatalf("ingest item %d = %d: %s", i, code, string(raw))
		}
	}

	// Mirror the synthetic events in the authoritative participation row as well.
	if _, err := env.st.WriteDB().ExecContext(ctx, `UPDATE human_participated_tasks SET last_event_seq=10135 WHERE task_id=?`, qTask.Task.TaskID); err != nil {
		t.Fatal(err)
	}

	// Advance cursor up to event_seq=10125 via POST /api/hebi8/inbox/ack (crosses the 100-item page boundary!).
	code, raw = env.doAPI(t, http.MethodPost, "/api/hebi8/inbox/ack", protocol.Hebi8InboxAckRequest{
		UpToSeq: 10125,
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("POST /api/hebi8/inbox/ack upToSeq=10125 = %d: %s", code, string(raw))
	}

	// Peek remaining items in busd hebi8:inbox -> MUST be strictly 10 items: 10126..10135!
	code, raw = env.doAPI(t, http.MethodPost, "/api/v1/bus/news", map[string]any{
		"mailbox_id": hebi8MB,
		"topic_id":   "hebi8:inbox",
		"limit":      100,
		"peek":       true,
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("POST /api/v1/bus/news peek = %d: %s", code, string(raw))
	}
	var remResp struct {
		Items []struct {
			Payload struct {
				EventSeq int64 `json:"event_seq"`
			} `json:"payload"`
		} `json:"items"`
	}
	if err := json.Unmarshal(raw, &remResp); err != nil {
		t.Fatalf("decode bus news: %v", err)
	}
	if len(remResp.Items) != 10 {
		t.Fatalf("expected exactly 10 remaining items (10126..10135) after multi-page catchup, got %d", len(remResp.Items))
	}
	for idx, it := range remResp.Items {
		want := int64(10126 + idx)
		if it.Payload.EventSeq != want {
			t.Fatalf("remaining item[%d] expected event_seq=%d, got %d", idx, want, it.Payload.EventSeq)
		}
	}
}

func TestWithdrawQueuedRevisionTwoRoundBusCursorAndChildAnnotationBackfill(t *testing.T) {
	env := setupMultiProjectBus(t)
	col := newDispatchCollector(env)
	ctx := context.Background()

	// --- 1. Withdrawing a queued ReviewGate revision input MUST escalate gate, cancel downstream, and wake parent ---
	code, raw := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title:   "R2 Parent",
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

	// --- 2. Two-round partial Inbox ack MUST advance busd cursor to global MAX(hebi8_ack_seq) on Round 2 ---
	// Ensure Hebi8 main task & bus subscription exist, and drain existing items first.
	code, raw = env.doAPI(t, http.MethodGet, "/api/hebi8/main", nil, nil)
	if code != http.StatusOK {
		t.Fatalf("GET /api/hebi8/main = %d: %s", code, string(raw))
	}
	var hebiMain struct {
		Task protocol.TaskSummary `json:"task"`
	}
	_ = json.Unmarshal(raw, &hebiMain)
	hebiMB := "task:" + hebiMain.Task.TaskID
	_, _ = env.doAPI(t, http.MethodPost, "/api/hebi8/inbox/ack", protocol.Hebi8InboxAckRequest{All: true}, nil)

	// Create two human tasks T1 (produces lower event_seq) and T2 (produces higher event_seq)
	code, raw = env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title:   "Older Task T1",
		Goal:    "T1",
		Adapter: protocol.AdapterAgy,
	}, nil)
	var t1 protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &t1)
	dfT1 := col.waitTask(t, t1.Task.TaskID, 5*time.Second)
	finishAttemptWithReply(t, env, dfT1, "prov_t1", "T1 finished", protocol.AttemptSucceeded)

	code, raw = env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title:   "Newer Task T2",
		Goal:    "T2",
		Adapter: protocol.AdapterAgy,
	}, nil)
	var t2 protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &t2)
	dfT2 := col.waitTask(t, t2.Task.TaskID, 5*time.Second)
	finishAttemptWithReply(t, env, dfT2, "prov_t2", "T2 finished", protocol.AttemptSucceeded)

	waitForCondition(t, 5*time.Second, "T1 and T2 in Hebi8 inbox", func() bool {
		ib, err := env.st.ListHebi8Inbox(ctx, true)
		return err == nil && len(ib.Items) >= 2
	})

	// Round 1: ack ONLY newer T2 while older T1 remains unread -> busd must NOT skip T1!
	code, raw = env.doAPI(t, http.MethodPost, "/api/hebi8/inbox/ack", protocol.Hebi8InboxAckRequest{
		TaskIDs: []string{t2.Task.TaskID},
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("ack T2 = %d: %s", code, string(raw))
	}
	// Round 2: ack older T1 -> now 0 unread remain in Hub, so busd cursor MUST advance past BOTH T1 and T2 (0 items left in bus_news)!
	code, raw = env.doAPI(t, http.MethodPost, "/api/hebi8/inbox/ack", protocol.Hebi8InboxAckRequest{
		TaskIDs: []string{t1.Task.TaskID},
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("ack T1 = %d: %s", code, string(raw))
	}
	code, raw = env.doAPI(t, http.MethodPost, "/api/v1/bus/news", map[string]any{
		"mailbox_id": hebiMB,
		"topic_id":   "hebi8:inbox",
		"limit":      50,
		"peek":       true,
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("bus/news peek after 2-round ack = %d: %s", code, string(raw))
	}
	var afterTwoRounds struct {
		Items []json.RawMessage `json:"items"`
	}
	_ = json.Unmarshal(raw, &afterTwoRounds)
	if len(afterTwoRounds.Items) != 0 {
		t.Fatalf("expected 0 remaining busd hebi8:inbox items after 2-round complete ack, got %d: %s", len(afterTwoRounds.Items), string(raw))
	}

	// --- 3. Legacy child session with human annotation MUST be enrolled by wave3_human_participated_backfill_v2 ---
	migPath := filepath.Join(t.TempDir(), "legacy_v2_child_ann.db")
	st1, err := store.Open(ctx, migPath)
	if err != nil {
		t.Fatalf("open mig db: %v", err)
	}
	if _, err := st1.WriteDB().ExecContext(ctx, `
		INSERT INTO projects (project_id, display_name, repo_identity, default_branch, mirror_bare_path, config_json, archived, updated_at)
		VALUES ('demo-app', 'demo-app', 'folder:demo-app', 'main', '', '{}', 0, 1700000000000);
		INSERT INTO machines (machine_id, transport_mode, status, capabilities_json, resources_json, updated_at)
		VALUES ('hub-node', 'local_ws', 'online', '["primary-dev"]', '{}', 1700000000000);
		INSERT INTO tasks (task_id, project_id, parent_task_id, title, goal, required_capability, preferred_adapter, state, created_by, created_at, updated_at)
		VALUES ('tsk_leg_p', 'demo-app', NULL, 'Leg Parent', 'goal', 'primary-dev', 'agy', 'running', 'human', 1700000000000, 1700000000000);
		INSERT INTO tasks (task_id, project_id, parent_task_id, title, goal, required_capability, preferred_adapter, state, created_by, created_at, updated_at)
		VALUES ('tsk_leg_c', 'demo-app', 'tsk_leg_p', 'Leg Annotated Child', 'goal', 'primary-dev', 'agy', 'in_review', 'cli', 1700000000000, 1700000000000);
		INSERT INTO events (event_id, stream_id, project_id, task_id, actor_kind, actor_id, kind, visibility, payload_json, created_at)
		VALUES ('evt_leg_ann', 'task:tsk_leg_c', 'demo-app', 'tsk_leg_c', 'human', 'human', 'annotation.created', 'timeline', '{}', 1700000000001);
		INSERT INTO events (event_id, stream_id, project_id, task_id, actor_kind, actor_id, kind, visibility, payload_json, created_at)
		VALUES ('evt_leg_fin', 'task:tsk_leg_c', 'demo-app', 'tsk_leg_c', 'runner', 'hub-node', 'attempt.finished', 'timeline', '{"state":"succeeded"}', 1700000000002);
		DELETE FROM human_participated_tasks;
		DELETE FROM hub_settings WHERE key = 'wave3_human_participated_backfill_v2';
	`); err != nil {
		t.Fatalf("seed legacy child annotation: %v", err)
	}
	_ = st1.Close()

	st2, err := store.Open(ctx, migPath)
	if err != nil {
		t.Fatalf("reopen mig db for v2 backfill: %v", err)
	}
	defer st2.Close()
	ibMig, err := st2.ListHebi8Inbox(ctx, true)
	if err != nil {
		t.Fatalf("ListHebi8Inbox after v2 backfill: %v", err)
	}
	foundChild := false
	for _, it := range ibMig.Items {
		if it.TaskID == "tsk_leg_c" && it.IsChild {
			foundChild = true
		}
	}
	if !foundChild {
		t.Fatalf("expected legacy human-annotated child tsk_leg_c enrolled by v2 backfill, got items: %+v", ibMig.Items)
	}
}
