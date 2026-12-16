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

	// Bare pre-prompt running frame MUST NOT ack Hebi8 inbox items early (crash before drv.Prompt must not lose inbox!).
	sendAttemptRunningOnly(t, env, dfHebi8, 1)

	code, raw = env.doAPI(t, http.MethodGet, "/api/hebi8/inbox", nil, nil)
	var inboxAfterBareRunning protocol.Hebi8InboxResponse
	_ = json.Unmarshal(raw, &inboxAfterBareRunning)
	if inboxAfterBareRunning.UnreadCount != 3 {
		t.Fatalf("bare pre-prompt running frame MUST NOT ack inbox early; got unread=%d want=3", inboxAfterBareRunning.UnreadCount)
	}

	// Once the driver actually observes the prompt (ACP output event), Hub atomically acks up to H
	// (clearing T_urgent & C1) while preserving T_top's concurrent H+1 update as unread!
	if _, err := env.st.IngestOutboxBatch(ctx, "hub-node", "inst-w3", protocol.AttemptOutboxBatchFrame{
		AttemptID:  dfHebi8.AttemptID,
		LeaseToken: dfHebi8.LeaseToken,
		Items: []protocol.OutboxItem{{
			OutboxSeq: 2,
			EventID:   "evt_hebi8_prompt_observed_" + dfHebi8.AttemptID,
			FrameType: protocol.OutboxFrameEvents,
			Payload: map[string]any{
				"kind":       string(protocol.EventACPMessageBatch),
				"visibility": string(protocol.VisibilityRawACP),
				"actorKind":  string(protocol.ActorAgent),
				"actorId":    string(protocol.AdapterAgy),
				"payload":    map[string]any{"text": "正在整理你的未消化进展…"},
			},
			TS: time.Now().UnixMilli(),
		}},
	}); err != nil {
		t.Fatalf("IngestOutboxBatch prompt observed: %v", err)
	}

	code, raw = env.doAPI(t, http.MethodGet, "/api/hebi8/inbox", nil, nil)
	var inboxAfterRunning protocol.Hebi8InboxResponse
	_ = json.Unmarshal(raw, &inboxAfterRunning)
	if inboxAfterRunning.UnreadCount != 1 || len(inboxAfterRunning.Items) != 1 || inboxAfterRunning.Items[0].TaskID != tTop.Task.TaskID {
		t.Fatalf("expected ONLY concurrent H+1 update on T_top remaining unread after Hebi8 prompt observation, got %+v", inboxAfterRunning)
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
	finishRunningAttemptWithReply(t, env, dfHebi8, 3, "已为你汇总完成。", protocol.AttemptSucceeded)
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

// TestWave3_R1_1_MarkReviewGateApprovedAtomicWakeGateFactAndReplay verifies:
//   - MarkReviewGateApproved commits state='approved' AND signals review:<worker>=approved
//     (transitioning matching armed wake_gates to triggered with bus_delivered=0) in ONE tx.
//   - wave2_settled=0 replay also idempotently ensures review:<worker>=approved is signaled
//     even if state='approved' was already persisted prior to crash/restart.
func TestWave3_R1_1_MarkReviewGateApprovedAtomicWakeGateFactAndReplay(t *testing.T) {
	env := setupWave1Env(t)
	col := newWave2Collector(env)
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

	// Running RecoverPendingWave2Work MUST both deliver wg1 AND idempotently trigger+deliver wg2,
	// and settle wave2_settled=1 on dfRev.
	env.srv.RecoverPendingWave2Work(ctx)

	waitForCondition(t, 5*time.Second, "both wg1 and wg2 triggered and bus_delivered=1", func() bool {
		var st1, st2 string
		var bd1, bd2, settled int
		e1 := env.st.ReadDB().QueryRowContext(ctx, `SELECT state, bus_delivered FROM wake_gates WHERE gate_id = ?`, wg1.GateID).Scan(&st1, &bd1)
		e2 := env.st.ReadDB().QueryRowContext(ctx, `SELECT state, bus_delivered FROM wake_gates WHERE gate_id = ?`, wg2.GateID).Scan(&st2, &bd2)
		e3 := env.st.ReadDB().QueryRowContext(ctx, `SELECT wave2_settled FROM attempts WHERE attempt_id = ?`, dfRev.AttemptID).Scan(&settled)
		return e1 == nil && e2 == nil && e3 == nil && st1 == "triggered" && bd1 == 1 && st2 == "triggered" && bd2 == 1 && settled == 1
	})
}

// TestWave3_R1_2_ReviewGateRevisingIdentityOnFailureAndSteer verifies:
//   - While gate is in 'revising' with revise_input_id queued behind an older in-flight human attempt,
//     the older attempt ENDING IN FAILED MUST NOT escalate the review gate or cancel downstream pipeline.
//   - Unrelated attempt IDs MUST NOT advance BeginReviewGateRound either.
//   - Once the revision attempt starts and is superseded by human Steer, revise_attempt_id hands off
//     to the Steer attempt, whose completion advances Round 2 cleanly (and whose failure DOES escalate).
func TestWave3_R1_2_ReviewGateRevisingIdentityOnFailureAndSteer(t *testing.T) {
	env := setupWave1Env(t)
	col := newWave2Collector(env)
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
	env.srv.RecoverPendingWave2Work(ctx)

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

// TestWave3_R1_3_And_4_Hebi8InboxHumanOnlyExactFoldedAckAndDurableCrashSafe verifies:
//   - System / bus: wakeups and '/' slash commands on Hebi8 NEVER inject or auto-ack <hebi8_participated_inbox>.
//   - When >2400 runes fold tail items, ONLY the exact shown taskId->seq map is persisted to
//     attempts.hebi8_inbox_ack_json BEFORE dispatch and atomically acknowledged inside IngestOutboxBatch's
//     first running/succeeded BEGIN IMMEDIATE tx (surviving Hub crash/restart with zero in-memory reliance).
//   - Folded/omitted items remain unread for h8o hebi8 inbox and the next human Hebi8 turn.
//   - A human Hebi8 attempt failing BEFORE entering running clears hebi8_inbox_ack_json WITHOUT acking.
func TestWave3_R1_3_And_4_Hebi8InboxHumanOnlyExactFoldedAckAndDurableCrashSafe(t *testing.T) {
	env := setupWave1Env(t)
	col := newWave2Collector(env)
	ctx := context.Background()

	code, raw := env.doAPI(t, http.MethodGet, "/api/hebi8/main", nil, nil)
	if code != http.StatusOK {
		t.Fatalf("GET /api/hebi8/main = %d: %s", code, string(raw))
	}
	var hebi8Main protocol.Hebi8MainResponse
	_ = json.Unmarshal(raw, &hebi8Main)
	hebi8TaskID := hebi8Main.Task.TaskID

	// Seed 28 unread participated tasks so <hebi8_participated_inbox> hits the 2400-rune fold cap.
	const totalBulk = 28
	allBulkIDs := make([]string, 0, totalBulk)
	now := time.Now().UnixMilli()
	for i := 0; i < totalBulk; i++ {
		tid := fmt.Sprintf("tsk_fold_%02d", i)
		allBulkIDs = append(allBulkIDs, tid)
		if _, err := env.st.WriteDB().ExecContext(ctx, `
			INSERT INTO tasks (task_id, project_id, title, goal, required_capability, required_resources, preferred_adapter, desired_config_json, state, created_by, version, created_at, updated_at)
			VALUES (?, 'demo-app', ?, 'g', 'primary-dev', '[]', 'agy', '{}', 'in_review', 'human', 1, ?, ?)
		`, tid, fmt.Sprintf("Folded Inbox Task Number %02d With Detailed Context", i), now, now); err != nil {
			t.Fatalf("seed task %s: %v", tid, err)
		}
		if _, err := env.st.WriteDB().ExecContext(ctx, `
			INSERT INTO human_participated_tasks (task_id, project_id, is_child, last_human_at, last_event_seq, last_summary, hebi8_ack_seq, active)
			VALUES (?, 'demo-app', 0, ?, ?, ?, 0, 1)
		`, tid, now, int64(5000+i), strings.Repeat("详细进度报告摘要内容-", 16)); err != nil {
			t.Fatalf("seed hpt %s: %v", tid, err)
		}
	}

	// 1. Bus/system wakeup on Hebi8 MUST NOT inject <hebi8_participated_inbox> or auto-ack any items!
	code, raw = env.doAPI(t, http.MethodPost, "/api/v1/bus/say", map[string]any{
		"to":       "task:" + hebi8TaskID,
		"priority": "urgent",
		"body":     "Scheduled system status check",
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("bus say to hebi8 = %d: %s", code, string(raw))
	}
	dfBusWake := col.waitTask(t, hebi8TaskID, 8*time.Second)
	if strings.Contains(dfBusWake.Prompt, "<hebi8_participated_inbox") {
		t.Fatalf("bus wakeup on Hebi8 MUST NOT inject <hebi8_participated_inbox>, got:\n%s", dfBusWake.Prompt)
	}
	var busAckJSON string
	if err := env.st.ReadDB().QueryRowContext(ctx, `SELECT hebi8_inbox_ack_json FROM attempts WHERE attempt_id = ?`, dfBusWake.AttemptID).Scan(&busAckJSON); err != nil || busAckJSON != "" {
		t.Fatalf("expected empty hebi8_inbox_ack_json on bus wakeup attempt, got %q err=%v", busAckJSON, err)
	}
	finishAttemptWithReply(t, env, dfBusWake, "prov-h-bus", "System check done", protocol.AttemptSucceeded)
	inboxAfterBus, err := env.st.ListHebi8Inbox(ctx, true)
	if err != nil || inboxAfterBus.UnreadCount != totalBulk {
		t.Fatalf("expected all %d inbox items untouched after bus wakeup, got %d err=%v", totalBulk, inboxAfterBus.UnreadCount, err)
	}

	// 2. Leading '/' slash command on Hebi8 MUST NOT inject or auto-ack inbox items.
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+hebi8TaskID+"/followup", protocol.FollowupTaskRequest{
		Message: "/status",
		Mode:    protocol.FollowupModeQueue,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("slash command followup = %d: %s", code, string(raw))
	}
	dfSlash := col.waitTask(t, hebi8TaskID, 5*time.Second)
	if strings.Contains(dfSlash.Prompt, "<hebi8_participated_inbox") {
		t.Fatalf("slash command MUST NOT inject <hebi8_participated_inbox>")
	}
	finishAttemptWithReply(t, env, dfSlash, "prov-h-slash", "OK", protocol.AttemptSucceeded)
	inboxAfterSlash, err := env.st.ListHebi8Inbox(ctx, true)
	if err != nil || inboxAfterSlash.UnreadCount != totalBulk {
		t.Fatalf("expected all %d inbox items untouched after slash command, got %d err=%v", totalBulk, inboxAfterSlash.UnreadCount, err)
	}

	// 3. Human Hebi8 turn that FAILS before ever entering running MUST clear hebi8_inbox_ack_json WITHOUT acking!
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+hebi8TaskID+"/followup", protocol.FollowupTaskRequest{
		Message: "第一次人工汇总（派发后立刻失败）",
		Mode:    protocol.FollowupModeQueue,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("human followup pre-running fail = %d: %s", code, string(raw))
	}
	dfHumanFail := col.waitTask(t, hebi8TaskID, 5*time.Second)
	var persistedFailAck string
	if err := env.st.ReadDB().QueryRowContext(ctx, `SELECT hebi8_inbox_ack_json FROM attempts WHERE attempt_id = ?`, dfHumanFail.AttemptID).Scan(&persistedFailAck); err != nil || persistedFailAck == "" {
		t.Fatalf("expected non-empty persisted hebi8_inbox_ack_json BEFORE running, got %q err=%v", persistedFailAck, err)
	}
	// Fail directly from leased without ever sending running!
	if _, err := env.st.IngestOutboxBatch(ctx, "hub-node", "run-test", protocol.AttemptOutboxBatchFrame{
		AttemptID:  dfHumanFail.AttemptID,
		LeaseToken: dfHumanFail.LeaseToken,
		Items: []protocol.OutboxItem{{
			OutboxSeq: 1,
			EventID:   "evt_fail_before_run",
			FrameType: protocol.OutboxFrameState,
			Payload:   map[string]any{"state": string(protocol.AttemptFailed), "errorDetail": "crash before start"},
			TS:        time.Now().UnixMilli(),
		}},
	}); err != nil {
		t.Fatalf("IngestOutboxBatch pre-run fail: %v", err)
	}
	inboxAfterPreRunFail, err := env.st.ListHebi8Inbox(ctx, true)
	if err != nil || inboxAfterPreRunFail.UnreadCount != totalBulk {
		t.Fatalf("expected all %d items still unread after pre-running failure, got %d err=%v", totalBulk, inboxAfterPreRunFail.UnreadCount, err)
	}
	if err := env.st.ReadDB().QueryRowContext(ctx, `SELECT hebi8_inbox_ack_json FROM attempts WHERE attempt_id = ?`, dfHumanFail.AttemptID).Scan(&persistedFailAck); err != nil || persistedFailAck != "" {
		t.Fatalf("expected hebi8_inbox_ack_json cleared on terminal non-succeeded failure, got %q err=%v", persistedFailAck, err)
	}

	// 4. Human Hebi8 turn: verify exact shown map persisted BEFORE running, atomic ack on IngestOutboxBatch
	//    (directly via store.IngestOutboxBatch without Hub memory!), and folded items preserved unread!
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+hebi8TaskID+"/followup", protocol.FollowupTaskRequest{
		Message: "汇总我最近参与的任务",
		Mode:    protocol.FollowupModeQueue,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("human followup = %d: %s", code, string(raw))
	}
	dfHuman := col.waitTask(t, hebi8TaskID, 5*time.Second)

	sIdx := strings.Index(dfHuman.Prompt, "<hebi8_participated_inbox")
	eIdx := strings.Index(dfHuman.Prompt, "</hebi8_participated_inbox>")
	if sIdx < 0 || eIdx < 0 {
		t.Fatalf("expected <hebi8_participated_inbox> in human Hebi8 prompt")
	}
	block := dfHuman.Prompt[sIdx : eIdx+len("</hebi8_participated_inbox>")]
	if rLen := utf8.RuneCountInString(block); rLen > 2400 {
		t.Fatalf("inbox block exceeded 2400 runes: %d", rLen)
	}

	shownIDs := map[string]bool{}
	omittedIDs := map[string]bool{}
	for _, tid := range allBulkIDs {
		if strings.Contains(block, tid) {
			shownIDs[tid] = true
		} else {
			omittedIDs[tid] = true
		}
	}
	if len(shownIDs) == 0 || len(omittedIDs) == 0 {
		t.Fatalf("expected partial folding under 2400-rune cap; shown=%d omitted=%d", len(shownIDs), len(omittedIDs))
	}

	// Verify persisted attempts.hebi8_inbox_ack_json matches ONLY shownIDs BEFORE running!
	var persistedAckRaw string
	if err := env.st.ReadDB().QueryRowContext(ctx, `SELECT hebi8_inbox_ack_json FROM attempts WHERE attempt_id = ?`, dfHuman.AttemptID).Scan(&persistedAckRaw); err != nil {
		t.Fatalf("query persisted hebi8_inbox_ack_json: %v", err)
	}
	var persistedMap map[string]int64
	if err := json.Unmarshal([]byte(persistedAckRaw), &persistedMap); err != nil {
		t.Fatalf("decode persisted hebi8_inbox_ack_json %q: %v", persistedAckRaw, err)
	}
	if len(persistedMap) != len(shownIDs) {
		t.Fatalf("expected persisted ack map len=%d matching shownIDs, got %d (%v)", len(shownIDs), len(persistedMap), persistedMap)
	}
	for tid := range omittedIDs {
		if _, leaked := persistedMap[tid]; leaked {
			t.Fatalf("folded omitted task %s MUST NOT be in persisted hebi8_inbox_ack_json", tid)
		}
	}

	// Simulate crash-safe atomic ack directly at the Store layer (zero Hub in-memory map needed!):
	// 1) A bare pre-prompt running state frame MUST NOT ack Hebi8 inbox items yet!
	ingRes, err := env.st.IngestOutboxBatch(ctx, "hub-node", "run-restarted", protocol.AttemptOutboxBatchFrame{
		AttemptID:  dfHuman.AttemptID,
		LeaseToken: dfHuman.LeaseToken,
		Items: []protocol.OutboxItem{{
			OutboxSeq: 1,
			EventID:   "evt_human_run_atomic",
			FrameType: protocol.OutboxFrameState,
			Payload:   map[string]any{"state": string(protocol.AttemptRunning)},
			TS:        time.Now().UnixMilli(),
		}},
	})
	if err != nil {
		t.Fatalf("store.IngestOutboxBatch running: %v", err)
	}
	if !ingRes.EnteredRunning {
		t.Fatalf("expected EnteredRunning=true")
	}
	inboxAfterBareRun, err := env.st.ListHebi8Inbox(ctx, true)
	if err != nil || inboxAfterBareRun.UnreadCount != totalBulk {
		t.Fatalf("bare pre-prompt running frame MUST NOT ack Hebi8 inbox early; got unread=%d want=%d err=%v", inboxAfterBareRun.UnreadCount, totalBulk, err)
	}

	// 2) Once the driver actually observes the prompt (ACP output event or promptObserved=true),
	//    SQLite atomically clears attempts.hebi8_inbox_ack_json AND leaves ONLY omittedIDs unread!
	if _, err := env.st.IngestOutboxBatch(ctx, "hub-node", "run-restarted", protocol.AttemptOutboxBatchFrame{
		AttemptID:  dfHuman.AttemptID,
		LeaseToken: dfHuman.LeaseToken,
		Items: []protocol.OutboxItem{{
			OutboxSeq: 2,
			EventID:   "evt_human_prompt_observed",
			FrameType: protocol.OutboxFrameEvents,
			Payload: map[string]any{
				"kind":       string(protocol.EventACPMessageBatch),
				"visibility": string(protocol.VisibilityRawACP),
				"actorKind":  string(protocol.ActorAgent),
				"actorId":    string(protocol.AdapterAgy),
				"payload":    map[string]any{"text": "收到，正在汇总。"},
			},
			TS: time.Now().UnixMilli(),
		}},
	}); err != nil {
		t.Fatalf("store.IngestOutboxBatch prompt observed: %v", err)
	}

	// Immediately verify SQLite cleared attempts.hebi8_inbox_ack_json AND left ONLY omittedIDs unread!
	if err := env.st.ReadDB().QueryRowContext(ctx, `SELECT hebi8_inbox_ack_json FROM attempts WHERE attempt_id = ?`, dfHuman.AttemptID).Scan(&persistedAckRaw); err != nil || persistedAckRaw != "" {
		t.Fatalf("expected hebi8_inbox_ack_json cleared atomically on prompt observation, got %q err=%v", persistedAckRaw, err)
	}
	inboxAfterRun, err := env.st.ListHebi8Inbox(ctx, true)
	if err != nil {
		t.Fatalf("ListHebi8Inbox after prompt observation: %v", err)
	}
	if inboxAfterRun.UnreadCount != len(omittedIDs) || len(inboxAfterRun.Items) != len(omittedIDs) {
		t.Fatalf("expected exactly %d folded omitted items still unread, got %d", len(omittedIDs), inboxAfterRun.UnreadCount)
	}
	for _, it := range inboxAfterRun.Items {
		if !omittedIDs[it.TaskID] {
			t.Fatalf("expected already-shown item %s to be acknowledged, but still unread", it.TaskID)
		}
	}

	// Finish first human turn, then send a second human turn -> MUST display previously omitted items and NOT repeat shown ones!
	finishRunningAttemptWithReply(t, env, dfHuman, 3, "第一批已汇总。", protocol.AttemptSucceeded)
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+hebi8TaskID+"/followup", protocol.FollowupTaskRequest{
		Message: "继续汇总剩余项",
		Mode:    protocol.FollowupModeQueue,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("second human followup = %d: %s", code, string(raw))
	}
	dfHuman2 := col.waitTask(t, hebi8TaskID, 5*time.Second)
	for tid := range shownIDs {
		if strings.Contains(dfHuman2.Prompt, tid) {
			t.Fatalf("already-acknowledged item %s MUST NOT be repeated in second turn", tid)
		}
	}
	sawOmittedInSecond := false
	for tid := range omittedIDs {
		if strings.Contains(dfHuman2.Prompt, tid) {
			sawOmittedInSecond = true
			break
		}
	}
	if !sawOmittedInSecond {
		t.Fatalf("expected previously folded omitted items to appear in second human turn, got:\n%s", dfHuman2.Prompt)
	}

	// Server-side empty ack safety check (Item 7): POST /api/hebi8/inbox/ack with {} MUST be rejected with 400!
	code, raw = env.doAPI(t, http.MethodPost, "/api/hebi8/inbox/ack", protocol.Hebi8InboxAckRequest{}, nil)
	if code != http.StatusBadRequest {
		t.Fatalf("expected 400 on empty unbounded POST /api/hebi8/inbox/ack, got %d: %s", code, string(raw))
	}
}

// TestWave3_R1_5_ParticipationEntriesAndSingleSourceActivitySummary verifies:
//   - CreateManualImportDelivery and human CreateAnnotation enroll tasks in human_participated_tasks.
//   - Pure background spawn:<projectId> top-level tasks do NOT pollute GetHebi8ActivitySummary
//     (updatedTopLevelTaskCount) OR ListHebi8Inbox (strict single source of truth).
//   - Startup one-time backfill enrolls legacy human-created top-level tasks while excluding bus:spawn:* tasks.
func TestWave3_R1_5_ParticipationEntriesAndSingleSourceActivitySummary(t *testing.T) {
	env := setupWave1Env(t)
	col := newWave2Collector(env)
	ctx := context.Background()

	code, raw := env.doAPI(t, http.MethodGet, "/api/hebi8/main", nil, nil)
	if code != http.StatusOK {
		t.Fatalf("GET /api/hebi8/main = %d: %s", code, string(raw))
	}
	var hebi8Main protocol.Hebi8MainResponse
	_ = json.Unmarshal(raw, &hebi8Main)

	// 1. Pure background spawn:<projectId> task -> finishes cleanly, MUST NOT appear in /api/hebi8/inbox OR /api/hebi8/main count!
	code, raw = env.doAPI(t, http.MethodPost, "/api/v1/bus/say", map[string]any{
		"to":       "spawn:demo-app",
		"priority": "urgent",
		"body":     "Background scheduled maintenance job",
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("bus say spawn:demo-app = %d: %s", code, string(raw))
	}
	dfSpawn := col.waitFor(t, 8*time.Second, func(df protocol.AttemptDispatchFrame) bool {
		return df.ProjectID == "demo-app" && strings.Contains(df.Prompt, "Background scheduled maintenance job")
	}, "spawn task dispatch")
	finishAttemptWithReply(t, env, dfSpawn, "prov-spawn", "Background job done", protocol.AttemptSucceeded)

	code, raw = env.doAPI(t, http.MethodGet, "/api/hebi8/inbox", nil, nil)
	var inboxSpawn protocol.Hebi8InboxResponse
	_ = json.Unmarshal(raw, &inboxSpawn)
	code, raw = env.doAPI(t, http.MethodGet, "/api/hebi8/main", nil, nil)
	var mainSpawn protocol.Hebi8MainResponse
	_ = json.Unmarshal(raw, &mainSpawn)
	if inboxSpawn.UnreadCount != 0 || mainSpawn.UpdatedTopLevelTaskCount != 0 {
		t.Fatalf("pure background spawn task MUST NOT pollute inbox (%d) or activity summary (%d)",
			inboxSpawn.UnreadCount, mainSpawn.UpdatedTopLevelTaskCount)
	}

	// 2. ManualImportDelivery enrolls its task in human_participated_tasks AND advances unread count to 1 in BOTH endpoints!
	impRes, err := env.st.CreateManualImportDelivery(ctx, store.ManualImportParams{
		DeliveryID:      "dlv_r1_manual_1",
		ProjectID:       "demo-app",
		Title:           "Manual Imported Patch",
		Summary:         "Imported hotfix patch",
		SourceMachineID: "hub-node",
		RepoIdentity:    "demo-app",
		BaseSHA:         "1111111111111111111111111111111111111111",
		HeadSHA:         "2222222222222222222222222222222222222222",
		GitRef:          "refs/orbit/deliveries/dlv_r1_manual_1",
		Kind:            protocol.DeliveryCodeDiff,
		ActorID:         "human",
	})
	if err != nil {
		t.Fatalf("CreateManualImportDelivery: %v", err)
	}
	code, raw = env.doAPI(t, http.MethodGet, "/api/hebi8/inbox", nil, nil)
	var inboxAfterManual protocol.Hebi8InboxResponse
	_ = json.Unmarshal(raw, &inboxAfterManual)
	code, raw = env.doAPI(t, http.MethodGet, "/api/hebi8/main", nil, nil)
	var mainAfterManual protocol.Hebi8MainResponse
	_ = json.Unmarshal(raw, &mainAfterManual)
	if inboxAfterManual.UnreadCount != 1 || mainAfterManual.UpdatedTopLevelTaskCount != 1 || inboxAfterManual.Items[0].TaskID != impRes.Task.TaskID {
		t.Fatalf("expected manual import task %s enrolled & unread=1 in both inbox (%+v) and main (%d)",
			impRes.Task.TaskID, inboxAfterManual, mainAfterManual.UpdatedTopLevelTaskCount)
	}

	// 3. Human CreateAnnotation on a pure background task's delivery enrolls that task in human_participated_tasks!
	// Seed a delivery directly on the background spawn task dfSpawn.TaskID (currently NOT enrolled).
	if _, foundBefore, err := env.st.GetHumanParticipatedTask(ctx, dfSpawn.TaskID); err != nil || foundBefore {
		t.Fatalf("expected spawn task not enrolled before human annotation, found=%v err=%v", foundBefore, err)
	}
	now := time.Now().UnixMilli()
	if _, err := env.st.WriteDB().ExecContext(ctx, `
		INSERT INTO deliveries (
			delivery_id, project_id, task_id, attempt_id, source_machine_id,
			repo_identity, base_sha, head_sha, git_ref, kind, summary,
			manifest_json, verified_machines_json, ryugi_sync_state, late_arrival, pinned, created_at
		) VALUES ('dlv_bg_spawn_1', 'demo-app', ?, ?, 'hub-node', 'demo-app', 'aaa', 'bbb', 'refs/orbit/deliveries/dlv_bg_spawn_1', 'code_diff', 'bg dlv', '{}', '{}', 'none', 0, 1, ?)
	`, dfSpawn.TaskID, dfSpawn.AttemptID, now); err != nil {
		t.Fatalf("seed delivery on spawn task: %v", err)
	}
	if _, _, _, err := env.st.CreateAnnotation(ctx, store.CreateAnnotationParams{
		DeliveryID: "dlv_bg_spawn_1",
		Source:     protocol.AnnotationSourceDiffDrawer,
		Anchor:     protocol.AnnotationAnchor{Path: "main.go", StartLine: 1, EndLine: 1},
		Body:       "Please tighten error check here",
		ActorID:    "human",
	}); err != nil {
		t.Fatalf("CreateAnnotation: %v", err)
	}
	if _, foundAfter, err := env.st.GetHumanParticipatedTask(ctx, dfSpawn.TaskID); err != nil || !foundAfter {
		t.Fatalf("expected spawn task enrolled in human_participated_tasks after human CreateAnnotation, found=%v err=%v", foundAfter, err)
	}

	// 4. Verify startup one-time backfill enrolls legacy human tasks and excludes legacy bus:spawn tasks.
	migDir := shortTestDir(t, "h8ow3bf*")
	migDB := filepath.Join(migDir, "orbit.sqlite")
	st1, err := store.Open(ctx, migDB)
	if err != nil {
		t.Fatalf("open mig db: %v", err)
	}
	seedStmts := []struct {
		q    string
		args []any
	}{
		{
			`INSERT INTO projects (project_id, display_name, repo_identity, default_branch, mirror_bare_path, config_json, archived, updated_at) VALUES ('demo-app', 'Demo', 'demo-app', 'main', '', '{}', 0, ?)`,
			[]any{now},
		},
		{`DELETE FROM hub_settings WHERE key = 'wave3_human_participated_backfill_v1'`, nil},
		{`DELETE FROM human_participated_tasks`, nil},
		{
			`INSERT INTO tasks (task_id, project_id, title, goal, required_capability, required_resources, preferred_adapter, desired_config_json, state, created_by, version, created_at, updated_at) VALUES ('tsk_leg_human', 'demo-app', 'Legacy Human', 'g', 'primary-dev', '[]', 'agy', '{}', 'in_review', 'human', 1, ?, ?)`,
			[]any{now, now},
		},
		{
			`INSERT INTO events (event_id, stream_id, project_id, task_id, actor_kind, actor_id, kind, visibility, payload_json, created_at) VALUES ('evt_lh_1', 'task:tsk_leg_human', 'demo-app', 'tsk_leg_human', 'human', 'human', 'task.created', 'timeline', '{}', ?)`,
			[]any{now},
		},
		{
			`INSERT INTO events (event_id, stream_id, project_id, task_id, actor_kind, actor_id, kind, visibility, payload_json, created_at) VALUES ('evt_lh_2', 'task:tsk_leg_human', 'demo-app', 'tsk_leg_human', 'runner', 'hub-node', 'attempt.finished', 'timeline', '{"state":"succeeded"}', ?)`,
			[]any{now + 1},
		},
		{
			`INSERT INTO tasks (task_id, project_id, title, goal, required_capability, required_resources, preferred_adapter, desired_config_json, state, created_by, version, created_at, updated_at) VALUES ('tsk_leg_spawn', 'demo-app', 'Legacy Spawn', 'g', 'primary-dev', '[]', 'agy', '{}', 'in_review', 'human', 1, ?, ?)`,
			[]any{now, now},
		},
		{
			`INSERT INTO events (event_id, stream_id, project_id, task_id, actor_kind, actor_id, kind, visibility, payload_json, created_at) VALUES ('evt_ls_1', 'task:tsk_leg_spawn', 'demo-app', 'tsk_leg_spawn', 'system', 'bus:spawn:direct_message', 'task.created', 'timeline', '{}', ?)`,
			[]any{now},
		},
		{
			`INSERT INTO events (event_id, stream_id, project_id, task_id, actor_kind, actor_id, kind, visibility, payload_json, created_at) VALUES ('evt_ls_2', 'task:tsk_leg_spawn', 'demo-app', 'tsk_leg_spawn', 'runner', 'hub-node', 'attempt.finished', 'timeline', '{"state":"succeeded"}', ?)`,
			[]any{now + 1},
		},
	}
	for _, st := range seedStmts {
		if _, err := st1.WriteDB().ExecContext(ctx, st.q, st.args...); err != nil {
			t.Fatalf("seed legacy backfill stmt %q: %v", st.q, err)
		}
	}
	_ = st1.Close()

	st2, err := store.Open(ctx, migDB)
	if err != nil {
		t.Fatalf("reopen mig db: %v", err)
	}
	defer st2.Close()

	migInbox, err := st2.ListHebi8Inbox(ctx, true)
	if err != nil {
		t.Fatalf("ListHebi8Inbox after backfill: %v", err)
	}
	_, migCount, err := st2.GetHebi8ActivitySummary(ctx, "tsk_hebi8_none")
	if err != nil {
		t.Fatalf("GetHebi8ActivitySummary after backfill: %v", err)
	}
	if migInbox.UnreadCount != 1 || migCount != 1 || len(migInbox.Items) != 1 || migInbox.Items[0].TaskID != "tsk_leg_human" {
		t.Fatalf("expected ONLY tsk_leg_human backfilled (excluding tsk_leg_spawn), inbox=%+v summaryCount=%d", migInbox, migCount)
	}
}

// TestWave3_R1_6_QueueBlockedMirrorAndBusdCursorMultiPageCatchup verifies:
//   - Route-blocked queued input events emitted by scheduler.go are mirrored to busd hebi8:inbox.
//   - Advancing Hebi8's busd hebi8:inbox cursor paginates across >100 items up to target event_seq
//     without swallowing newer items with event_seq > target.
func TestWave3_R1_6_QueueBlockedMirrorAndBusdCursorMultiPageCatchup(t *testing.T) {
	env := setupWave1Env(t)
	col := newWave2Collector(env)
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

func TestWave3_R2_WithdrawQueuedRevisionTwoRoundBusCursorAndChildAnnotationBackfill(t *testing.T) {
	env := setupWave1Env(t)
	col := newWave2Collector(env)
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
