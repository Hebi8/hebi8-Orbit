package hub_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/Hebi8/hebi8-Orbit/internal/handover"
	"github.com/Hebi8/hebi8-Orbit/internal/hub"
	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

func sendAttemptRunningOnly(t *testing.T, env *busHubTestEnv, df protocol.AttemptDispatchFrame, outboxSeq int64) {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UnixMilli()
	sendRunnerJSON(t, ctx, env.runnerConn, protocol.AttemptOutboxBatchFrame{
		Type:       protocol.RunnerMsgOutboxBatch,
		AttemptID:  df.AttemptID,
		LeaseToken: df.LeaseToken,
		Items: []protocol.OutboxItem{
			{
				OutboxSeq: outboxSeq,
				EventID:   fmt.Sprintf("evt_run_%s_%d", df.AttemptID, outboxSeq),
				FrameType: protocol.OutboxFrameState,
				Payload: map[string]any{
					"state": string(protocol.AttemptRunning),
				},
				TS: now,
			},
		},
	})
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		att, err := env.st.GetAttemptRecord(ctx, df.AttemptID)
		if err == nil && att.State == protocol.AttemptRunning {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("attempt %s did not reach running", df.AttemptID)
}

func finishRunningAttemptWithReply(t *testing.T, env *busHubTestEnv, df protocol.AttemptDispatchFrame, startOutboxSeq int64, reply string, finalState protocol.AttemptState) {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UnixMilli()
	items := []protocol.OutboxItem{}
	seq := startOutboxSeq
	if reply != "" {
		items = append(items, protocol.OutboxItem{
			OutboxSeq: seq,
			EventID:   fmt.Sprintf("evt_msg_%s_%d", df.AttemptID, seq),
			FrameType: protocol.OutboxFrameEvents,
			Payload: map[string]any{
				"events": []map[string]any{
					{
						"eventId":    fmt.Sprintf("evt_sub_%s_%d", df.AttemptID, seq),
						"kind":       string(protocol.EventACPMessageBatch),
						"visibility": string(protocol.VisibilityTimeline),
						"actorKind":  string(protocol.ActorAgent),
						"actorId":    string(df.Adapter),
						"payload": map[string]any{
							"role": "assistant",
							"text": reply,
						},
						"createdAt": now,
					},
				},
			},
			TS: now,
		})
		seq++
	}
	items = append(items, protocol.OutboxItem{
		OutboxSeq: seq,
		EventID:   fmt.Sprintf("evt_fin_%s_%d", df.AttemptID, seq),
		FrameType: protocol.OutboxFrameState,
		Payload: map[string]any{
			"state":            string(finalState),
			"stopReason":       "end_turn",
			"completionSource": string(protocol.CompletionPromptEndTurn),
		},
		TS: now + 1,
	})
	sendRunnerJSON(t, ctx, env.runnerConn, protocol.AttemptOutboxBatchFrame{
		Type:       protocol.RunnerMsgOutboxBatch,
		AttemptID:  df.AttemptID,
		LeaseToken: df.LeaseToken,
		Items:      items,
	})
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		att, err := env.st.GetAttemptRecord(ctx, df.AttemptID)
		if err == nil && att.State == finalState {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("attempt %s did not reach %s", df.AttemptID, finalState)
}

func waitForCondition(t *testing.T, timeout time.Duration, desc string, pred func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if pred() {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for condition: %s", desc)
}

// TestWave3_R2_1_LegacyF3413c0SchemaUpgrade verifies upgrading a legacy f3413c0 SQLite DB
// whose wakeup_edges / wake_gates lack bus_delivered and whose task_review_gates lacks
// pending_step / revise_input_id / 'cancelled' succeeds with 0 errors on store.Open.
func TestWave3_R2_1_LegacyF3413c0SchemaUpgrade(t *testing.T) {
	ctx := context.Background()
	tmp := shortTestDir(t, "h8ow3mig*")
	dbPath := filepath.Join(tmp, "orbit.sqlite")

	st1, err := store.Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("initial store.Open: %v", err)
	}

	now := time.Now().UnixMilli()
	// Downgrade Wave 2 tables to exact f3413c0 DDL (missing bus_delivered, pending_step, revise_*, 'cancelled')
	// and legacy child_parent_notifications with REFERENCES attempts(attempt_id).
	if _, err := st1.WriteDB().ExecContext(ctx, `
		DROP TABLE IF EXISTS wakeup_edges;
		DROP TABLE IF EXISTS wake_gates;
		DROP TABLE IF EXISTS task_review_gates;
		DROP TABLE IF EXISTS human_participated_tasks;

		CREATE TABLE wakeup_edges (
			edge_id          TEXT PRIMARY KEY,
			from_task_id     TEXT NOT NULL,
			to_task_id       TEXT NOT NULL,
			kind             TEXT NOT NULL CHECK (kind IN ('delegation', 'pipeline', 'root_return', 'custom')),
			policy           TEXT NOT NULL CHECK (policy IN ('on_succeeded_once', 'on_terminal_once', 'bidirectional')),
			forward_delivery INTEGER NOT NULL DEFAULT 0,
			state            TEXT NOT NULL DEFAULT 'active' CHECK (state IN ('active', 'fired', 'cancelled')),
			created_at       INTEGER NOT NULL,
			fired_at         INTEGER
		);

		CREATE TABLE wake_gates (
			gate_id                  TEXT PRIMARY KEY,
			target_mailbox           TEXT NOT NULL,
			title                    TEXT NOT NULL,
			required_facts_json      TEXT NOT NULL,
			satisfied_facts_json     TEXT NOT NULL DEFAULT '{}',
			not_during_presence_json TEXT NOT NULL DEFAULT '[]',
			wake_prompt              TEXT NOT NULL,
			meta_json                TEXT NOT NULL DEFAULT '{}',
			state                    TEXT NOT NULL DEFAULT 'armed' CHECK (state IN ('armed', 'triggered', 'cancelled')),
			created_at               INTEGER NOT NULL,
			updated_at               INTEGER NOT NULL,
			triggered_at             INTEGER
		);

		CREATE TABLE task_review_gates (
			worker_task_id       TEXT PRIMARY KEY,
			parent_task_id       TEXT NOT NULL,
			reviewer_task_id     TEXT NOT NULL DEFAULT '',
			adapter              TEXT NOT NULL,
			desired_config_json  TEXT NOT NULL,
			rubric               TEXT NOT NULL DEFAULT '',
			max_rounds           INTEGER NOT NULL DEFAULT 2,
			current_round        INTEGER NOT NULL DEFAULT 0,
			state                TEXT NOT NULL CHECK (state IN ('active', 'in_review', 'revising', 'approved', 'escalated')),
			last_verdict_summary TEXT NOT NULL DEFAULT '',
			updated_at           INTEGER NOT NULL
		);
	`); err != nil {
		t.Fatalf("simulate f3413c0 tables: %v", err)
	}
	if _, err := st1.WriteDB().ExecContext(ctx, `
		INSERT INTO wakeup_edges (edge_id, from_task_id, to_task_id, kind, policy, forward_delivery, state, created_at)
		VALUES ('edg_legacy_1', 'tsk_a', 'tsk_b', 'delegation', 'on_terminal_once', 0, 'fired', ?)
	`, now); err != nil {
		t.Fatalf("seed legacy wakeup_edge: %v", err)
	}
	if _, err := st1.WriteDB().ExecContext(ctx, `
		INSERT INTO wake_gates (gate_id, target_mailbox, title, required_facts_json, wake_prompt, state, created_at, updated_at)
		VALUES ('wg_legacy_1', 'task:tsk_a', 'Legacy Gate', '["ci=ok"]', 'wake', 'triggered', ?, ?)
	`, now, now); err != nil {
		t.Fatalf("seed legacy wake_gate: %v", err)
	}
	if _, err := st1.WriteDB().ExecContext(ctx, `
		INSERT INTO task_review_gates (worker_task_id, parent_task_id, adapter, desired_config_json, state, updated_at)
		VALUES ('tsk_w_leg', 'tsk_p_leg', 'agy', '{}', 'active', ?)
	`, now); err != nil {
		t.Fatalf("seed legacy review_gate: %v", err)
	}
	if err := st1.Close(); err != nil {
		t.Fatalf("close st1: %v", err)
	}

	// Re-open MUST succeed without "no such column: bus_delivered" and preserve all legacy rows.
	st2, err := store.Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("re-open upgraded legacy DB failed: %v", err)
	}
	defer st2.Close()

	edges, err := st2.ListUndeliveredFiredDelegationEdges(ctx)
	if err != nil || len(edges) != 1 || edges[0].EdgeID != "edg_legacy_1" {
		t.Fatalf("expected legacy fired delegation edge preserved with bus_delivered=0, got %+v err=%v", edges, err)
	}
	gates, err := st2.ListUndeliveredTriggeredWakeGates(ctx)
	if err != nil || len(gates) != 1 || gates[0].GateID != "wg_legacy_1" {
		t.Fatalf("expected legacy triggered wake_gate preserved with bus_delivered=0, got %+v err=%v", gates, err)
	}
	rg, found, err := st2.GetReviewGateByWorker(ctx, "tsk_w_leg")
	if err != nil || !found || rg.State != "active" || rg.ReviseInputID != "" || rg.ReviseAttemptID != "" {
		t.Fatalf("expected upgraded review gate preserved, got %+v found=%v err=%v", rg, found, err)
	}
	if _, err := st2.WriteDB().ExecContext(ctx, `UPDATE task_review_gates SET state = 'cancelled' WHERE worker_task_id = 'tsk_w_leg'`); err != nil {
		t.Fatalf("expected upgraded task_review_gates CHECK constraint to allow 'cancelled': %v", err)
	}
	var hptCount int
	if err := st2.ReadDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM human_participated_tasks`).Scan(&hptCount); err != nil {
		t.Fatalf("expected human_participated_tasks table created on upgrade: %v", err)
	}
}

// TestWave3_R2_2_Wave2SettledCrashRecovery verifies that a crash right after terminal attempt
// DB commit (wave2_settled = 0, before async Wave 2 orchestration runs) is cleanly recovered
// by RecoverPendingWave2Work across restart for ReviewGate, delegation edge, and WakeGate.
func TestWave3_R2_2_Wave2SettledCrashRecovery(t *testing.T) {
	env := setupWave1Env(t)
	col := newWave2Collector(env)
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

	unsettledBefore, err := env.st.ListUnsettledWave2Attempts(ctx)
	if err != nil || len(unsettledBefore) < 2 {
		t.Fatalf("expected >=2 unsettled attempts before recovery, got %+v err=%v", unsettledBefore, err)
	}

	// Run RecoverPendingWave2Work (as happens on Hub restart / StartMaintenance).
	env.srv.RecoverPendingWave2Work(ctx)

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

// TestWave3_R2_3_SteerWindowDoesNotCascadeCancelDownstream verifies that while an upstream
// pipeline task A is in a Steer transition window (active_attempt_id=NULL, state='cancelled',
// pending_queue_drain=1, pending_steer_input_id!=”) neither RecoverPendingWave2Work nor
// CancelDownstreamPipelineTasks falsely cancels downstream queued task B.
func TestWave3_R2_3_SteerWindowDoesNotCascadeCancelDownstream(t *testing.T) {
	env := setupWave1Env(t)
	col := newWave2Collector(env)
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

	env.srv.RecoverPendingWave2Work(ctx)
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

// TestWave3_R2_4_ArchiveUnarchiveUnstartedQueuedPipelineChildDoesNotWedgeBarrier verifies that
// archiving an unstarted queued pipeline task B atomically sets B.state='cancelled', so a later
// Unarchive of B cannot leave a zombie queued task blocking the parent's Fan-in Barrier.
func TestWave3_R2_4_ArchiveUnarchiveUnstartedQueuedPipelineChildDoesNotWedgeBarrier(t *testing.T) {
	env := setupWave1Env(t)
	col := newWave2Collector(env)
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

// TestWave3_R2_5_ReviewGateRound2NotHijackedByInFlightHumanFollowup verifies that when a
// Reviewer rejects Round 1 while Worker is busy running an unrelated in-flight human followup,
// finishing that old human followup does NOT prematurely trigger Round 2 review; Round 2 starts
// only after the queued revision input actually executes and finishes.
func TestWave3_R2_5_ReviewGateRound2NotHijackedByInFlightHumanFollowup(t *testing.T) {
	env := setupWave1Env(t)
	col := newWave2Collector(env)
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

// TestWave3_R2_6_FanoutSingleBranchStartupFailureDurableNotif verifies that in a fan-out
// pipeline (A -> B and A -> C), when C starts (skipping A's notification) and B fails startup,
// B gets its OWN durable child_parent_notifications row that survives parent needs_verification
// and delivers cleanly once parent is verified.
func TestWave3_R2_6_FanoutSingleBranchStartupFailureDurableNotif(t *testing.T) {
	env := setupWave1Env(t)
	col := newWave2Collector(env)
	ctx := context.Background()

	code, raw := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title:   "Fanout Parent",
		Goal:    "Coordinate fanout",
		Adapter: protocol.AdapterAgy,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create parent = %d: %s", code, string(raw))
	}
	var parent protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &parent)
	dfParent := col.waitTask(t, parent.Task.TaskID, 5*time.Second)

	// Spawn A, then fan-out C (valid) and B (will fail startup via poisoned route snapshot).
	code, raw = env.doRunnerDelegate(t, "spawn", map[string]any{
		"parentTaskId":    parent.Task.TaskID,
		"parentAttemptId": dfParent.AttemptID,
		"title":           "Stage A",
		"goal":            "Produce base",
		"adapter":         "agy",
		"settlePolicy":    "barrier",
		"barrierGroup":    "fan_bg",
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
		"title":           "Branch C Healthy",
		"goal":            "Run C",
		"adapter":         "agy",
		"afterTaskId":     taskA.Task.TaskID,
		"settlePolicy":    "barrier",
		"barrierGroup":    "fan_bg",
	})
	if code != http.StatusCreated {
		t.Fatalf("spawn C = %d: %s", code, string(raw))
	}
	var taskC protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &taskC)

	code, raw = env.doRunnerDelegate(t, "spawn", map[string]any{
		"parentTaskId":    parent.Task.TaskID,
		"parentAttemptId": dfParent.AttemptID,
		"title":           "Branch B Broken Route",
		"goal":            "Run B",
		"adapter":         "agy",
		"afterTaskId":     taskA.Task.TaskID,
		"settlePolicy":    "barrier",
		"barrierGroup":    "fan_bg",
	})
	if code != http.StatusCreated {
		t.Fatalf("spawn B = %d: %s", code, string(raw))
	}
	var taskB protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &taskB)

	// Poison B's pipeline edge route snapshot to an unsupported/forbidden adapter so B fails during handoff startup.
	if _, err := env.st.WriteDB().ExecContext(ctx, `
		UPDATE wakeup_edges
		SET payload_json = '{"adapter":"ssh_deploy","machineId":"hub-node"}'
		WHERE from_task_id = ? AND to_task_id = ? AND kind = 'pipeline'
	`, taskA.Task.TaskID, taskB.Task.TaskID); err != nil {
		t.Fatalf("poison B route snapshot: %v", err)
	}

	// Put parent into needs_verification BEFORE A finishes to prove a transient direct wakeup would have been lost,
	// whereas B's durable child_parent_notifications row survives and delivers once parent is verified!
	env.finishAttempt(t, dfParent, protocol.AttemptNeedsVerification)

	// Finish A -> C starts (marking A's notification skipped) AND B fails startup with its own durable notification!
	finishAttemptWithReply(t, env, dfA, "prov-a", "A completed", protocol.AttemptSucceeded)
	_ = col.waitTask(t, taskC.Task.TaskID, 5*time.Second)

	synthNotifID := store.PipelineStartFailedNotifPrefix + taskB.Task.TaskID
	waitForCondition(t, 5*time.Second, "B failed with durable pending notification", func() bool {
		var st, cState string
		err := env.st.ReadDB().QueryRowContext(ctx, `
			SELECT status, child_state FROM child_parent_notifications WHERE child_attempt_id = ? AND child_task_id = ?
		`, synthNotifID, taskB.Task.TaskID).Scan(&st, &cState)
		return err == nil && st == "pending" && cState == "failed"
	})
	// Confirm A's notification was indeed marked skipped by C starting.
	var aNotifStatus string
	if err := env.st.ReadDB().QueryRowContext(ctx, `
		SELECT status FROM child_parent_notifications WHERE child_attempt_id = ?
	`, dfA.AttemptID).Scan(&aNotifStatus); err != nil || aNotifStatus != "skipped" {
		t.Fatalf("expected A's notification skipped by C starting, got %q err=%v", aNotifStatus, err)
	}

	// Parent is still blocked by needs_verification -> human verifies parent!
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+parent.Task.TaskID+"/followup", protocol.FollowupTaskRequest{
		Message:           "Site verified, continue",
		Mode:              protocol.FollowupModeQueue,
		VerifiedSite:      true,
		VerifiedAttemptID: dfParent.AttemptID,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("verify parent = %d: %s", code, string(raw))
	}
	dfParentVer := col.waitTask(t, parent.Task.TaskID, 5*time.Second)
	env.finishAttempt(t, dfParentVer, protocol.AttemptSucceeded)

	// Durable child_parent_notifications loop now delivers B's startup failure notification to parent!
	waitForCondition(t, 5*time.Second, "B notification delivered to parent", func() bool {
		var st string
		err := env.st.ReadDB().QueryRowContext(ctx, `
			SELECT status FROM child_parent_notifications WHERE child_attempt_id = ?
		`, synthNotifID).Scan(&st)
		return err == nil && st == "delivered"
	})
	dfParentAlert := col.waitTask(t, parent.Task.TaskID, 5*time.Second)
	if !strings.Contains(dfParentAlert.Prompt, taskB.Task.TaskID) || !strings.Contains(dfParentAlert.Prompt, "failed") {
		t.Fatalf("expected parent wakeup reporting B (%s) startup failure, got: %s", taskB.Task.TaskID, dfParentAlert.Prompt)
	}
}

// TestWave3_R2_7_OversizedSpawnPayloadZeroSilentTailLoss verifies that a >64 KiB message sent
// to spawn:<projectId> persists the full untruncated payload to <DataDir>/blobs/<aa>/<bb>/<sha256>
// + delivery_blobs and includes a readable file path & /api/blobs/<sha256> pointer in the <=64 KiB Goal.
func TestWave3_R2_7_OversizedSpawnPayloadZeroSilentTailLoss(t *testing.T) {
	env := setupWave1Env(t)
	col := newWave2Collector(env)
	ctx := context.Background()

	const tailSentinel = "TAIL_SENTINEL_MUST_NOT_BE_DROPPED_WAVE3_9999"
	bigBody := "START_OF_OVERSIZED_PROMPT\n" + strings.Repeat("payload-segment-0123456789abcdef-", 2400) + "\n" + tailSentinel
	if len(bigBody) <= 64*1024 {
		t.Fatalf("expected body > 64 KiB, got %d bytes", len(bigBody))
	}

	code, raw := env.doAPI(t, http.MethodPost, "/api/v1/bus/say", map[string]any{
		"to":       "spawn:demo-app",
		"priority": "urgent",
		"body":     bigBody,
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("say to spawn:demo-app = %d: %s", code, string(raw))
	}

	df := col.waitFor(t, 8*time.Second, func(df protocol.AttemptDispatchFrame) bool {
		return df.ProjectID == "demo-app" && strings.Contains(df.Prompt, "START_OF_OVERSIZED_PROMPT")
	}, "oversized spawn dispatch")

	task, err := env.st.GetTask(ctx, df.TaskID)
	if err != nil {
		t.Fatalf("GetTask(%s): %v", df.TaskID, err)
	}
	if len(task.Goal) > 64*1024 {
		t.Fatalf("expected spawned task.Goal <= 64 KiB, got %d bytes", len(task.Goal))
	}
	if !strings.Contains(task.Goal, "/api/blobs/") || !strings.Contains(task.Goal, "sha256=") {
		t.Fatalf("expected explicit blob pointer trailer in truncated Goal, got tail: %q", task.Goal[max(0, len(task.Goal)-400):])
	}

	rePath := regexp.MustCompile(`saved to ([^\s]+) \(blob sha256=([0-9a-f]{64}), endpoint=(/api/blobs/[0-9a-f]{64})\)`)
	m := rePath.FindStringSubmatch(task.Goal)
	if len(m) != 4 {
		t.Fatalf("could not parse blob trailer from Goal tail: %q", task.Goal[max(0, len(task.Goal)-400):])
	}
	blobPath, digest, endpoint := m[1], m[2], m[3]

	// 1. Direct file read returns 100% untruncated payload including tailSentinel.
	diskRaw, err := os.ReadFile(blobPath)
	if err != nil {
		t.Fatalf("read persisted spawn blob file %s: %v", blobPath, err)
	}
	if !strings.Contains(string(diskRaw), tailSentinel) || !strings.Contains(string(diskRaw), "START_OF_OVERSIZED_PROMPT") {
		t.Fatalf("persisted blob file missing head/tail content (len=%d)", len(diskRaw))
	}

	// 2. Hub GET /api/blobs/<sha256> ALSO returns 100% untruncated payload.
	bCode, bRaw := env.doAPI(t, http.MethodGet, endpoint, nil, nil)
	if bCode != http.StatusOK {
		t.Fatalf("GET %s (sha256=%s) = %d: %s", endpoint, digest, bCode, string(bRaw))
	}
	if !strings.Contains(string(bRaw), tailSentinel) {
		t.Fatalf("HTTP blob response missing tail sentinel")
	}
}

// TestWave3_Hebi8ImplicitParticipationInboxFullFlow verifies the complete Hebi8 implicit
// human-participation Inbox lifecycle:
//   - Human top-level tasks + human-interacted child C1 are enrolled; pure background agent child C2 is excluded.
//   - Zero empty wakes on Hebi8; busd hebi8:inbox stays wake_mode="never".
//   - <hebi8_participated_inbox> injection is priority-ordered and strictly <= 2400 runes.
//   - hebi8_ack_seq advances ONLY when Hebi8 attempt enters running (using MIN(last_event_seq, H)
//     so concurrent H+1 events are preserved for next turn while already-read items clear to 0).
//   - REST GET /api/hebi8/inbox, POST /api/hebi8/inbox/ack, and archive/unarchive active sync work cleanly.
func TestWave3_Hebi8ImplicitParticipationInboxFullFlow(t *testing.T) {
	env := setupWave1Env(t)
	col := newWave2Collector(env)
	ctx := context.Background()

	// Ensure Hebi8 main task exists.
	code, raw := env.doAPI(t, http.MethodGet, "/api/hebi8/main", nil, nil)
	if code != http.StatusOK {
		t.Fatalf("GET /api/hebi8/main = %d: %s", code, string(raw))
	}
	var hebi8Main protocol.Hebi8MainResponse
	_ = json.Unmarshal(raw, &hebi8Main)
	hebi8TaskID := hebi8Main.Task.TaskID

	// 1. Human creates top-level task T_top.
	code, raw = env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title:   "Top Feature Session",
		Goal:    "Implement API endpoint",
		Adapter: protocol.AdapterAgy,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create T_top = %d: %s", code, string(raw))
	}
	var tTop protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &tTop)
	dfTop := col.waitTask(t, tTop.Task.TaskID, 5*time.Second)

	// 2. Parent Agent spawns TWO children: C1 (human will reply to) and C2 (pure background, untouched by human).
	code, raw = env.doRunnerDelegate(t, "spawn", map[string]any{
		"parentTaskId":    tTop.Task.TaskID,
		"parentAttemptId": dfTop.AttemptID,
		"title":           "Child C1 Human Touched",
		"goal":            "Analyze auth",
		"adapter":         "agy",
		"notifyParent":    false,
	})
	if code != http.StatusCreated {
		t.Fatalf("spawn C1 = %d: %s", code, string(raw))
	}
	var childC1 protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &childC1)
	dfC1Init := col.waitTask(t, childC1.Task.TaskID, 5*time.Second)
	finishAttemptWithReply(t, env, dfC1Init, "prov-c1-1", "Initial C1 output before human touch", protocol.AttemptSucceeded)

	code, raw = env.doRunnerDelegate(t, "spawn", map[string]any{
		"parentTaskId":    tTop.Task.TaskID,
		"parentAttemptId": dfTop.AttemptID,
		"title":           "Child C2 Background Only",
		"goal":            "Silent background lint",
		"adapter":         "agy",
		"notifyParent":    false,
	})
	if code != http.StatusCreated {
		t.Fatalf("spawn C2 = %d: %s", code, string(raw))
	}
	var childC2 protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &childC2)
	dfC2 := col.waitTask(t, childC2.Task.TaskID, 5*time.Second)
	finishAttemptWithReply(t, env, dfC2, "prov-c2", "Background C2 finished quietly", protocol.AttemptSucceeded)

	// Now human explicitly replies inside C1 -> enrolls C1 in human_participated_tasks!
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+childC1.Task.TaskID+"/followup", protocol.FollowupTaskRequest{
		Message: "Please also check OAuth token refresh",
		Mode:    protocol.FollowupModeQueue,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("human followup C1 = %d: %s", code, string(raw))
	}
	dfC1Human := col.waitTask(t, childC1.Task.TaskID, 5*time.Second)
	finishAttemptWithReply(t, env, dfC1Human, "prov-c1-2", "Verified OAuth token refresh path", protocol.AttemptSucceeded)

	// Finish T_top too.
	finishAttemptWithReply(t, env, dfTop, "prov-top-1", "Top API endpoint implemented", protocol.AttemptSucceeded)

	// 3. Create a high-priority top-level task T_urgent that enters waiting_approval.
	code, raw = env.doAPI(t, http.MethodPost, "/api/projects/billing-app/tasks", protocol.CreateTaskRequest{
		Title:   "Urgent Approval Session",
		Goal:    "Run migration check",
		Adapter: protocol.AdapterAgy,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create T_urgent = %d: %s", code, string(raw))
	}
	var tUrgent protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &tUrgent)
	dfUrg := col.waitTask(t, tUrgent.Task.TaskID, 5*time.Second)
	sendRunnerJSON(t, ctx, env.runnerConn, protocol.AttemptOutboxBatchFrame{
		Type:       protocol.RunnerMsgOutboxBatch,
		AttemptID:  dfUrg.AttemptID,
		LeaseToken: dfUrg.LeaseToken,
		Items: []protocol.OutboxItem{
			{
				OutboxSeq: 1,
				EventID:   "evt_urg_run",
				FrameType: protocol.OutboxFrameState,
				Payload:   map[string]any{"state": string(protocol.AttemptRunning)},
				TS:        time.Now().UnixMilli(),
			},
			{
				OutboxSeq: 2,
				EventID:   "evt_urg_apr",
				FrameType: protocol.OutboxFrameApprovalRequest,
				Payload: map[string]any{
					"approvalId":    "apr_w3_1",
					"actionName":    "db_migrate",
					"targetEnv":     "staging",
					"payloadSha256": "abc123",
					"options":       []map[string]any{{"id": "allow", "kind": "allow_once", "label": "Allow"}},
				},
				TS: time.Now().UnixMilli() + 1,
			},
		},
	})
	waitForCondition(t, 5*time.Second, "T_urgent waiting_approval", func() bool {
		tk, err := env.st.GetTask(ctx, tUrgent.Task.TaskID)
		return err == nil && tk.State == protocol.TaskStateWaitingApproval
	})

	// 4. Verify ZERO empty wakes on Hebi8!
	col.assertNoTask(t, hebi8TaskID, 400*time.Millisecond)

	// 5. Verify GET /api/hebi8/inbox contains ONLY [T_urgent, T_top, C1] (in priority order) and NEVER C2!
	code, raw = env.doAPI(t, http.MethodGet, "/api/hebi8/inbox", nil, nil)
	if code != http.StatusOK {
		t.Fatalf("GET /api/hebi8/inbox = %d: %s", code, string(raw))
	}
	var inboxResp protocol.Hebi8InboxResponse
	if err := json.Unmarshal(raw, &inboxResp); err != nil {
		t.Fatalf("decode /api/hebi8/inbox: %v", err)
	}
	if inboxResp.UnreadCount != 3 || len(inboxResp.Items) != 3 {
		t.Fatalf("expected 3 unread participated items (T_urgent, T_top, C1; excluding C2), got %+v", inboxResp)
	}
	if inboxResp.Items[0].TaskID != tUrgent.Task.TaskID {
		t.Fatalf("expected waiting_approval task %s ranked first, got %+v", tUrgent.Task.TaskID, inboxResp.Items)
	}
	foundTop, foundC1, foundC2 := false, false, false
	for _, it := range inboxResp.Items {
		switch it.TaskID {
		case tTop.Task.TaskID:
			foundTop = true
			if it.IsChild {
				t.Fatalf("expected T_top isChild=false")
			}
		case childC1.Task.TaskID:
			foundC1 = true
			if !it.IsChild || it.ParentTaskID != tTop.Task.TaskID {
				t.Fatalf("expected C1 isChild=true parentTaskId=%s, got %+v", tTop.Task.TaskID, it)
			}
		case childC2.Task.TaskID:
			foundC2 = true
		}
	}
	if !foundTop || !foundC1 || foundC2 {
		t.Fatalf("unexpected inbox membership: top=%v c1=%v c2=%v", foundTop, foundC1, foundC2)
	}

	// Verify GET /api/hebi8/main count matches seamlessly (drives existing frontend suggestion bar).
	code, raw = env.doAPI(t, http.MethodGet, "/api/hebi8/main", nil, nil)
	if code != http.StatusOK {
		t.Fatalf("GET /api/hebi8/main = %d: %s", code, string(raw))
	}
	var mainBefore protocol.Hebi8MainResponse
	_ = json.Unmarshal(raw, &mainBefore)
	if mainBefore.UpdatedTopLevelTaskCount != 3 {
		t.Fatalf("expected updatedTopLevelTaskCount=3, got %d", mainBefore.UpdatedTopLevelTaskCount)
	}

	// Verify busd hebi8:inbox subscription is wake_mode="never" and received mirrored items (excluding C2).
	waitForCondition(t, 5*time.Second, "busd hebi8:inbox subscription and mirrored items", func() bool {
		c, r := env.doAPI(t, http.MethodPost, "/api/v1/bus/subscribe", map[string]any{
			"action":     "list",
			"mailbox_id": "task:" + hebi8TaskID,
		}, nil)
		if c != http.StatusOK {
			return false
		}
		var subResp struct {
			Subscriptions []struct {
				TopicID  string `json:"topic_id"`
				WakeMode string `json:"wake_mode"`
			} `json:"subscriptions"`
		}
		if json.Unmarshal(r, &subResp) != nil {
			return false
		}
		for _, sub := range subResp.Subscriptions {
			if sub.TopicID == "hebi8:inbox" && sub.WakeMode == "never" {
				return true
			}
		}
		return false
	})

	// 6. User chats with Hebi8 -> dispatched prompt MUST contain <hebi8_participated_inbox> <= 2400 runes
	//    with T_urgent, T_top, C1 (and NOT C2). Unread count MUST NOT drop before entering running!
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+hebi8TaskID+"/followup", protocol.FollowupTaskRequest{
		Message: "汇总一下我最近参与的会话状态",
		Mode:    protocol.FollowupModeQueue,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("followup hebi8 = %d: %s", code, string(raw))
	}
	dfHebi8 := col.waitTask(t, hebi8TaskID, 5*time.Second)

	startIdx := strings.Index(dfHebi8.Prompt, "<hebi8_participated_inbox")
	endIdx := strings.Index(dfHebi8.Prompt, "</hebi8_participated_inbox>")
	if startIdx < 0 || endIdx < 0 || endIdx <= startIdx {
		t.Fatalf("expected <hebi8_participated_inbox> block in Hebi8 prompt, got:\n%s", dfHebi8.Prompt)
	}
	inboxBlock := dfHebi8.Prompt[startIdx : endIdx+len("</hebi8_participated_inbox>")]
	if rLen := utf8.RuneCountInString(inboxBlock); rLen > 2400 {
		t.Fatalf("expected <hebi8_participated_inbox> <= 2400 runes, got %d", rLen)
	}
	if !strings.Contains(inboxBlock, tUrgent.Task.TaskID) || !strings.Contains(inboxBlock, tTop.Task.TaskID) || !strings.Contains(inboxBlock, childC1.Task.TaskID) {
		t.Fatalf("expected T_urgent, T_top, C1 inside <hebi8_participated_inbox>, got:\n%s", inboxBlock)
	}
	if !strings.Contains(inboxBlock, "参与子会话") || strings.Contains(inboxBlock, childC2.Task.TaskID) {
		t.Fatalf("expected 参与子会话 tag and NO C2 in <hebi8_participated_inbox>, got:\n%s", inboxBlock)
	}

	// Before Hebi8 enters running: unreadCount is STILL 3.
	code, raw = env.doAPI(t, http.MethodGet, "/api/hebi8/inbox", nil, nil)
	var inboxBeforeRunning protocol.Hebi8InboxResponse
	_ = json.Unmarshal(raw, &inboxBeforeRunning)
	if inboxBeforeRunning.UnreadCount != 3 {
		t.Fatalf("expected unreadCount=3 before Hebi8 enters running, got %d", inboxBeforeRunning.UnreadCount)
	}

	// Simulate a CONCURRENT H+1 event on T_top BEFORE Hebi8 enters running!
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+tTop.Task.TaskID+"/followup", protocol.FollowupTaskRequest{
		Message: "Concurrent H+1 work",
		Mode:    protocol.FollowupModeQueue,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("concurrent followup T_top = %d: %s", code, string(raw))
	}
	dfTop2 := col.waitTask(t, tTop.Task.TaskID, 5*time.Second)
	finishAttemptWithReply(t, env, dfTop2, "prov-top-2", "Concurrent H+1 update landed", protocol.AttemptSucceeded)

	// Now Hebi8 enters running -> atomically acks up to H (clearing T_urgent & C1),
	// while preserving T_top's concurrent H+1 update as unread!
	sendAttemptRunningOnly(t, env, dfHebi8, 1)

	code, raw = env.doAPI(t, http.MethodGet, "/api/hebi8/inbox", nil, nil)
	var inboxAfterRunning protocol.Hebi8InboxResponse
	_ = json.Unmarshal(raw, &inboxAfterRunning)
	if inboxAfterRunning.UnreadCount != 1 || len(inboxAfterRunning.Items) != 1 || inboxAfterRunning.Items[0].TaskID != tTop.Task.TaskID {
		t.Fatalf("expected ONLY concurrent H+1 update on T_top remaining unread after Hebi8 running, got %+v", inboxAfterRunning)
	}

	// Explicit POST /api/hebi8/inbox/ack clears the remaining H+1 item -> unreadCount == 0 and /api/hebi8/main count == 0!
	code, raw = env.doAPI(t, http.MethodPost, "/api/hebi8/inbox/ack", protocol.Hebi8InboxAckRequest{
		UpToSeq: inboxAfterRunning.MaxEventSeq,
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("POST /api/hebi8/inbox/ack = %d: %s", code, string(raw))
	}
	var ackResp protocol.Hebi8InboxAckResponse
	_ = json.Unmarshal(raw, &ackResp)
	if ackResp.AckedCount != 1 || ackResp.UnreadCount != 0 {
		t.Fatalf("expected ackedCount=1 unreadCount=0, got %+v", ackResp)
	}
	code, raw = env.doAPI(t, http.MethodGet, "/api/hebi8/main", nil, nil)
	var mainAfterAck protocol.Hebi8MainResponse
	_ = json.Unmarshal(raw, &mainAfterAck)
	if mainAfterAck.UpdatedTopLevelTaskCount != 0 {
		t.Fatalf("expected updatedTopLevelTaskCount=0 after ack, got %d", mainAfterAck.UpdatedTopLevelTaskCount)
	}

	// Finish Hebi8 attempt cleanly and verify archive/unarchive sync on human_participated_tasks.active.
	finishRunningAttemptWithReply(t, env, dfHebi8, 2, "已为你汇总完成。", protocol.AttemptSucceeded)
	code, _ = env.doAPI(t, http.MethodPost, "/api/tasks/"+childC1.Task.TaskID+"/archive", map[string]any{}, nil)
	if code != http.StatusOK {
		t.Fatalf("archive C1 = %d", code)
	}
	var c1Active int
	if err := env.st.ReadDB().QueryRowContext(ctx, `SELECT active FROM human_participated_tasks WHERE task_id = ?`, childC1.Task.TaskID).Scan(&c1Active); err != nil || c1Active != 0 {
		t.Fatalf("expected active=0 on archived C1, got %d err=%v", c1Active, err)
	}
	code, _ = env.doAPI(t, http.MethodPost, "/api/tasks/"+childC1.Task.TaskID+"/unarchive", map[string]any{}, nil)
	if code != http.StatusOK {
		t.Fatalf("unarchive C1 = %d", code)
	}
	if err := env.st.ReadDB().QueryRowContext(ctx, `SELECT active FROM human_participated_tasks WHERE task_id = ?`, childC1.Task.TaskID).Scan(&c1Active); err != nil || c1Active != 1 {
		t.Fatalf("expected active=1 on unarchived C1, got %d err=%v", c1Active, err)
	}

	// 7. Verify hard <= 2400 rune budget + overflow hint when >25 verbose participated tasks are unread.
	for i := 0; i < 28; i++ {
		tid := fmt.Sprintf("tsk_bulk_%02d", i)
		now := time.Now().UnixMilli()
		_, err := env.st.WriteDB().ExecContext(ctx, `
			INSERT INTO tasks (task_id, project_id, title, goal, required_capability, required_resources, preferred_adapter, desired_config_json, state, created_by, version, created_at, updated_at)
			VALUES (?, 'demo-app', ?, 'g', 'primary-dev', '[]', 'agy', '{}', 'in_review', 'human', 1, ?, ?)
		`, tid, fmt.Sprintf("Verbose Participated Session Number %02d With Extra Title Text", i), now, now)
		if err != nil {
			t.Fatalf("seed bulk task: %v", err)
		}
		_, err = env.st.WriteDB().ExecContext(ctx, `
			INSERT INTO human_participated_tasks (task_id, project_id, is_child, last_human_at, last_event_seq, last_summary, hebi8_ack_seq, active)
			VALUES (?, 'demo-app', 0, ?, ?, ?, 0, 1)
		`, tid, now, int64(9000+i), strings.Repeat("详细进展摘要内容说明-", 18))
		if err != nil {
			t.Fatalf("seed bulk hpt: %v", err)
		}
	}
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+hebi8TaskID+"/followup", protocol.FollowupTaskRequest{
		Message: "检查大量待消化项",
		Mode:    protocol.FollowupModeQueue,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("followup hebi8 bulk = %d: %s", code, string(raw))
	}
	dfHebi8Bulk := col.waitTask(t, hebi8TaskID, 5*time.Second)
	s2 := strings.Index(dfHebi8Bulk.Prompt, "<hebi8_participated_inbox")
	e2 := strings.Index(dfHebi8Bulk.Prompt, "</hebi8_participated_inbox>")
	if s2 < 0 || e2 < 0 {
		t.Fatalf("missing <hebi8_participated_inbox> in bulk prompt")
	}
	bulkBlock := dfHebi8Bulk.Prompt[s2 : e2+len("</hebi8_participated_inbox>")]
	if rLen := utf8.RuneCountInString(bulkBlock); rLen > 2400 {
		t.Fatalf("bulk <hebi8_participated_inbox> exceeded 2400 runes: %d", rLen)
	}
	if !strings.Contains(bulkBlock, "h8o hebi8 inbox") {
		t.Fatalf("expected overflow hint 'h8o hebi8 inbox' in bounded block, got:\n%s", bulkBlock)
	}
}

// TestWave3_HandoverFullTableLosslessAndRecovery verifies end-to-end handover.Bundle ->
// handover.Extract -> handover.Configure -> fresh store.Open + hub.NewServer + StartMaintenance
// preserves 100% of Wave 1-3 orbit.db tables (workspace_presence, wakeup_edges, task_review_gates,
// wake_gates, webhook_sources, human_participated_tasks) AND busd/bus.db (no_wake, schedules,
// subscriptions), and automatically recovers pending Wave 2 work on the target Hub.
func TestWave3_HandoverFullTableLosslessAndRecovery(t *testing.T) {
	env := setupWave1Env(t)
	col := newWave2Collector(env)
	ctx := context.Background()

	// Pause source maintenance so we can deterministically seed pending Wave 2 recovery state before handover.
	env.maintCancel()
	env.maintWG.Wait()

	// 1. Seed workspace_presence = sleeping.
	code, raw := env.doAPI(t, http.MethodPut, "/api/v1/bus/presence", protocol.UpdateWorkspacePresenceRequest{
		Status: protocol.WorkspacePresenceSleeping,
		Note:   "night quiet window",
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("PUT /api/v1/bus/presence = %d: %s", code, string(raw))
	}

	// 2. Seed human-participated top-level task + finish it -> populates human_participated_tasks.
	code, raw = env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title:   "Handover Primary Task",
		Goal:    "Verify handover",
		Adapter: protocol.AdapterAgy,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create primary task = %d: %s", code, string(raw))
	}
	var tPrimary protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &tPrimary)
	dfPrimary := col.waitTask(t, tPrimary.Task.TaskID, 5*time.Second)
	finishAttemptWithReply(t, env, dfPrimary, "prov-p1", "Primary ready for handover", protocol.AttemptSucceeded)

	// 3. Seed webhook_sources (HMAC) + armed wake_gates + triggered undelivered wake_gate.
	code, raw = env.doAPI(t, http.MethodPost, "/api/v1/bus/webhooks", map[string]any{
		"source_id":      "ci-handover",
		"secret_hmac":    "handover-hmac-secret",
		"mode":           "inbox",
		"topic_id":       "webhook:ci-handover",
		"fact_template":  "ci:{{status}}",
		"enabled":        true,
	}, nil)
	if code != http.StatusOK && code != http.StatusCreated {
		t.Fatalf("create webhook source = %d: %s", code, string(raw))
	}

	code, raw = env.doAPI(t, http.MethodPost, "/api/v1/bus/gates", map[string]any{
		"target_mailbox":      "task:" + tPrimary.Task.TaskID,
		"title":               "Armed Handover Gate",
		"required_facts":      []string{"ci:green", "qa:passed"},
		"not_during_presence": []string{"sleeping"},
		"wake_prompt":         "Both CI and QA passed after handover",
	}, nil)
	if code != http.StatusOK && code != http.StatusCreated {
		t.Fatalf("create armed wake gate = %d: %s", code, string(raw))
	}
	var armedGate struct {
		GateID string `json:"gate_id"`
	}
	_ = json.Unmarshal(raw, &armedGate)

	// Seed an undelivered triggered wake_gate + undelivered fired delegation wakeup_edge + task_review_gates row.
	now := time.Now().UnixMilli()
	if _, err := env.st.WriteDB().ExecContext(ctx, `
		INSERT INTO wake_gates (gate_id, target_mailbox, title, required_facts_json, satisfied_facts_json, not_during_presence_json, wake_prompt, meta_json, state, bus_delivered, created_at, updated_at, triggered_at)
		VALUES ('wg_undeliv_ho', ?, 'Undelivered Triggered Gate', '["deploy=ok"]', '{"deploy=ok":"ok"}', '[]', 'Triggered prior to handover', '{}', 'triggered', 0, ?, ?, ?)
	`, "task:"+tPrimary.Task.TaskID, now, now, now); err != nil {
		t.Fatalf("seed undelivered wake_gate: %v", err)
	}
	if _, err := env.st.WriteDB().ExecContext(ctx, `
		INSERT INTO wakeup_edges (edge_id, from_task_id, to_task_id, kind, policy, forward_delivery, payload_json, state, bus_delivered, created_at, fired_at)
		VALUES ('edg_ho_1', ?, ?, 'delegation', 'on_terminal_once', 0, '{}', 'fired', 0, ?, ?)
	`, tPrimary.Task.TaskID, tPrimary.Task.TaskID, now, now); err != nil {
		t.Fatalf("seed wakeup_edge: %v", err)
	}
	if _, err := env.st.WriteDB().ExecContext(ctx, `
		INSERT INTO task_review_gates (worker_task_id, parent_task_id, reviewer_task_id, adapter, desired_config_json, rubric, max_rounds, current_round, state, pending_step, revise_input_id, revise_attempt_id, last_verdict_summary, updated_at)
		VALUES (?, ?, '', 'agy', '{}', 'handover rubric', 2, 1, 'approved', '', '', '', 'approved pre-handover', ?)
	`, tPrimary.Task.TaskID, tPrimary.Task.TaskID, now); err != nil {
		t.Fatalf("seed review_gate: %v", err)
	}

	// 4. Seed busd state: a no_wake direct message (via silent fanout / no_wake), an active schedule, and a subscription.
	code, raw = env.doAPI(t, http.MethodPost, "/api/v1/bus/subscribe", map[string]any{
		"action":     "subscribe",
		"mailbox_id": "task:" + tPrimary.Task.TaskID,
		"topic_id":   "hebi8:inbox",
		"wake_mode":  "never",
	}, nil)
	if code != http.StatusOK && code != http.StatusCreated {
		t.Fatalf("upsert bus subscription = %d: %s", code, string(raw))
	}
	code, raw = env.doAPI(t, http.MethodPost, "/api/v1/bus/schedule", map[string]any{
		"owner_mailbox_id": "task:" + tPrimary.Task.TaskID,
		"target_kind":      "direct",
		"target_id":        "task:" + tPrimary.Task.TaskID,
		"rule_kind":        "once",
		"run_at_ms":        now + 3600_000,
		"title":            "Handover Future Reminder",
		"body":             "Check deployment after handover",
	}, nil)
	if code != http.StatusOK && code != http.StatusCreated {
		t.Fatalf("create bus schedule = %d: %s", code, string(raw))
	}
	code, raw = env.doAPI(t, http.MethodPost, "/api/v1/bus/say", map[string]any{
		"to":   "@all",
		"wake": false,
		"body": "Silent no_wake broadcast before handover",
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("silent @all before handover = %d: %s", code, string(raw))
	}

	// 5. Fence busd, snapshot bus.db, run handover.Bundle -> handover.Extract -> handover.Configure.
	tmpBundle := shortTestDir(t, "h8oho*")
	busSnap := filepath.Join(tmpBundle, "bus.db")
	if err := env.srv.BusBridge().SetFence(ctx, true); err != nil {
		t.Fatalf("SetFence(true): %v", err)
	}
	snapOK, err := env.srv.BusBridge().SnapshotTo(ctx, busSnap)
	if err != nil || !snapOK {
		t.Fatalf("SnapshotTo: ok=%v err=%v", snapOK, err)
	}
	writer, err := env.st.WriteDB().Conn(ctx)
	if err != nil {
		t.Fatalf("writer conn: %v", err)
	}
	srcCfg := protocol.HubConfig{
		SchemaVersion: 1,
		ListenAddr:    "127.0.0.1:4310",
		HubOrigin:     "http://127.0.0.1:4310",
		DataDir:       env.dataDir,
		ConfigDir:     filepath.Join(filepath.Dir(env.dataDir), "cfg"),
		DevOpen:       true,
	}
	bundleFile, digest, err := handover.Bundle(ctx, writer, srcCfg, tmpBundle, busSnap)
	_ = writer.Close()
	if err != nil {
		t.Fatalf("handover.Bundle: %v", err)
	}

	dstGen := filepath.Join(tmpBundle, "target-gen")
	if err := os.MkdirAll(dstGen, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := handover.Extract(bundleFile, dstGen, digest); err != nil {
		t.Fatalf("handover.Extract: %v", err)
	}
	busBin := buildRealBusdBinary(t)
	dstData := filepath.Join(dstGen, "data")
	dstCfgDir := filepath.Join(dstGen, "config")
	localDstCfg := protocol.HubConfig{
		SchemaVersion: 1,
		ListenAddr:    "127.0.0.1:4399",
		HubOrigin:     "http://127.0.0.1:4399",
		DataDir:       dstData,
		ConfigDir:     dstCfgDir,
		DevOpen:       true,
		BusBin:        busBin,
	}
	if err := handover.Configure(ctx, dstGen, "hub-node", "http://127.0.0.1:4399", localDstCfg); err != nil {
		t.Fatalf("handover.Configure: %v", err)
	}

	// 6. Open brand-new store & Hub server on extracted generation directory!
	dstStore, err := store.Open(ctx, filepath.Join(dstData, "orbit.sqlite"))
	if err != nil {
		t.Fatalf("target store.Open: %v", err)
	}
	defer dstStore.Close()

	// Verify ALL 6 Wave 1-3 orbit.db tables survived 100% losslessly!
	pres, err := dstStore.GetWorkspacePresence(ctx)
	if err != nil || pres.Status != protocol.WorkspacePresenceSleeping || pres.Note != "night quiet window" {
		t.Fatalf("workspace_presence not preserved: %+v err=%v", pres, err)
	}
	wh, err := dstStore.GetWebhookSource(ctx, "ci-handover")
	if err != nil || wh.SecretHMAC != "handover-hmac-secret" || wh.FactTemplate != "ci:{{status}}" {
		t.Fatalf("webhook_sources not preserved: %+v err=%v", wh, err)
	}
	rg, foundRG, err := dstStore.GetReviewGateByWorker(ctx, tPrimary.Task.TaskID)
	if err != nil || !foundRG || rg.Rubric != "handover rubric" || rg.State != "approved" {
		t.Fatalf("task_review_gates not preserved: %+v found=%v err=%v", rg, foundRG, err)
	}
	hpt, foundHPT, err := dstStore.GetHumanParticipatedTask(ctx, tPrimary.Task.TaskID)
	if err != nil || !foundHPT || hpt.LastEventSeq == 0 {
		t.Fatalf("human_participated_tasks not preserved: %+v found=%v err=%v", hpt, foundHPT, err)
	}
	undelivEdges, err := dstStore.ListUndeliveredFiredDelegationEdges(ctx)
	if err != nil || len(undelivEdges) != 1 || undelivEdges[0].EdgeID != "edg_ho_1" {
		t.Fatalf("wakeup_edges not preserved: %+v err=%v", undelivEdges, err)
	}
	undelivGates, err := dstStore.ListUndeliveredTriggeredWakeGates(ctx)
	if err != nil || len(undelivGates) != 1 || undelivGates[0].GateID != "wg_undeliv_ho" {
		t.Fatalf("wake_gates not preserved: %+v err=%v", undelivGates, err)
	}
	var armedState string
	if err := dstStore.ReadDB().QueryRowContext(ctx, `SELECT state FROM wake_gates WHERE gate_id = ?`, armedGate.GateID).Scan(&armedState); err != nil || armedState != "armed" {
		t.Fatalf("armed wake_gate not preserved: state=%q err=%v", armedState, err)
	}

	// Verify extracted busd/bus.db preserves no_wake direct_messages, schedules, and subscriptions!
	busDB, err := sql.Open("sqlite3", filepath.Join(dstData, "busd", "bus.db"))
	if err != nil {
		t.Fatalf("open extracted bus.db: %v", err)
	}
	defer busDB.Close()
	var noWakeCnt, schedCnt, subCnt int
	if err := busDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM direct_messages WHERE json_extract(meta_json, '$.no_wake') = 1`).Scan(&noWakeCnt); err != nil || noWakeCnt < 1 {
		t.Fatalf("expected >=1 no_wake direct_message in extracted bus.db, got %d err=%v", noWakeCnt, err)
	}
	if err := busDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM schedules WHERE state = 'active' AND title = 'Handover Future Reminder'`).Scan(&schedCnt); err != nil || schedCnt != 1 {
		t.Fatalf("expected active schedule in extracted bus.db, got %d err=%v", schedCnt, err)
	}
	if err := busDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM subscriptions WHERE topic_id = 'hebi8:inbox' AND wake_mode = 'never'`).Scan(&subCnt); err != nil || subCnt < 1 {
		t.Fatalf("expected hebi8:inbox subscription in extracted bus.db, got %d err=%v", subCnt, err)
	}
	_ = busDB.Close()

	// Boot target Hub server + StartMaintenance and verify automatic recovery delivers the pending
	// undelivered delegation edge and triggered wake_gate via the migrated busd!
	loadedDstCfg, err := protocol.LoadHubConfig(filepath.Join(dstCfgDir, "hub.yaml"))
	if err != nil {
		t.Fatalf("load target hub.yaml: %v", err)
	}
	dstSrv, err := hub.NewServer(ctx, hub.ServerOptions{
		HubConfig:           loadedDstCfg,
		Store:               dstStore,
		HeartbeatInterval:   time.Second,
		LeaseTTL:            30 * time.Second,
		MaintenanceInterval: 100 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("target NewServer: %v", err)
	}
	dstMaintCtx, dstMaintCancel := context.WithCancel(ctx)
	var dstMaintWG sync.WaitGroup
	dstSrv.StartMaintenance(dstMaintCtx, &dstMaintWG)
	defer func() {
		dstMaintCancel()
		dstSrv.Shutdown()
		dstMaintWG.Wait()
	}()

	waitForCondition(t, 8*time.Second, "target Hub StartMaintenance recovers undelivered edge & wake_gate", func() bool {
		eRem, eErr := dstStore.ListUndeliveredFiredDelegationEdges(ctx)
		gRem, gErr := dstStore.ListUndeliveredTriggeredWakeGates(ctx)
		return eErr == nil && gErr == nil && len(eRem) == 0 && len(gRem) == 0
	})
}
