package store_test

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

func TestStore_ConsumePendingInputInTurnSteerAndCancelGuards(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "orbit.sqlite"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	if err := st.SyncRegistry(ctx, t.TempDir(), protocol.ProjectsConfig{
		SchemaVersion: 1,
		Projects: map[string]protocol.ProjectConfig{
			"demo": {
				DisplayName:       "demo",
				RepoIdentity:      "folder:demo",
				DefaultBranch:     "main",
				DefaultCapability: "dev",
				DefaultAdapter:    protocol.AdapterAgy,
			},
		},
	}, protocol.MachinesConfig{
		SchemaVersion: 1,
		Machines: map[string]protocol.MachineConfig{
			"hub-node": {
				DisplayName:  "hub-node",
				Transport:    protocol.TransportLocalWS,
				Capabilities: []string{"dev"},
			},
		},
	}); err != nil {
		t.Fatalf("SyncRegistry: %v", err)
	}

	created, err := st.CreateTask(ctx, store.CreateTaskParams{
		ProjectID:     "demo",
		Title:         "Steer Guard Unit",
		Goal:          "Turn 1",
		MachineID:     "hub-node",
		Adapter:       protocol.AdapterAgy,
		CreateAttempt: true,
		LeaseTTLMs:    45000,
	})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	taskID := created.Task.TaskID
	attID := created.Attempt.AttemptID

	// Enqueue 3 pending inputs while active attempt is running.
	pi1, _, err := st.EnqueuePendingInput(ctx, taskID, protocol.PendingInputFollowup, protocol.PendingSourceHuman, "msg 1", nil, "human")
	if err != nil {
		t.Fatalf("enqueue 1: %v", err)
	}
	pi3, _, err := st.EnqueuePendingInput(ctx, taskID, protocol.PendingInputFollowup, protocol.PendingSourceHuman, "msg 3", nil, "human")
	if err != nil {
		t.Fatalf("enqueue 3: %v", err)
	}

	// Guard 1: Wrong / empty callerAttemptID MUST be rejected.
	if consumed, _, _, err := st.ConsumePendingInputInTurn(ctx, taskID, pi1.InputID, "", store.InputBodyHash(pi1.Body)); err != nil || consumed {
		t.Fatalf("expected empty callerAttemptID rejected, got consumed=%v err=%v", consumed, err)
	}
	if consumed, _, _, err := st.ConsumePendingInputInTurn(ctx, taskID, pi1.InputID, "att_wrong", store.InputBodyHash(pi1.Body)); err != nil || consumed {
		t.Fatalf("expected non-active callerAttemptID rejected, got consumed=%v err=%v", consumed, err)
	}

	// Guard 2: tasks.pending_steer_input_id == inputID MUST be rejected (both in Consume and InspectPendingInputForHook).
	if _, err := st.WriteDB().ExecContext(ctx, `UPDATE tasks SET pending_steer_input_id = ? WHERE task_id = ?`, pi1.InputID, taskID); err != nil {
		t.Fatal(err)
	}
	if ok, terminal, _, err := st.InspectPendingInputForHook(ctx, taskID, pi1.InputID, attID); err != nil || ok || terminal {
		t.Fatalf("expected hook inspect to hide tasks.pending_steer_input_id without marking terminal, got ok=%v terminal=%v err=%v", ok, terminal, err)
	}
	if consumed, _, _, err := st.ConsumePendingInputInTurn(ctx, taskID, pi1.InputID, attID, store.InputBodyHash(pi1.Body)); err != nil || consumed {
		t.Fatalf("expected tasks.pending_steer_input_id blocked, got consumed=%v err=%v", consumed, err)
	}
	_, _ = st.WriteDB().ExecContext(ctx, `UPDATE tasks SET pending_steer_input_id = NULL WHERE task_id = ?`, taskID)

	// Guard 3: attempts.cancel_requested=1 or attempts.steer_input_id != '' MUST block consumption.
	if _, err := st.WriteDB().ExecContext(ctx, `UPDATE attempts SET cancel_requested = 1, steer_input_id = ? WHERE attempt_id = ?`, pi3.InputID, attID); err != nil {
		t.Fatal(err)
	}
	if consumed, _, _, err := st.ConsumePendingInputInTurn(ctx, taskID, pi3.InputID, attID, store.InputBodyHash(pi3.Body)); err != nil || consumed {
		t.Fatalf("expected attempts.cancel_requested/steer_input_id to block consume, got consumed=%v err=%v", consumed, err)
	}
	_, _ = st.WriteDB().ExecContext(ctx, `UPDATE attempts SET cancel_requested = 0, steer_input_id = NULL WHERE attempt_id = ?`, attID)

	// Happy path: when all guards pass, ConsumePendingInputInTurn succeeds cleanly!
	consumed, body, ev, err := st.ConsumePendingInputInTurn(ctx, taskID, pi1.InputID, attID, store.InputBodyHash(pi1.Body))
	if err != nil || !consumed || body != "msg 1" || ev == nil {
		t.Fatalf("expected happy-path consume to succeed, got consumed=%v body=%q ev=%v err=%v", consumed, body, ev, err)
	}
}

func TestStore_FailUndispatchedAttemptRollsBackBusWakeReceipt(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "orbit.sqlite"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	if err := st.SyncRegistry(ctx, t.TempDir(), protocol.ProjectsConfig{
		SchemaVersion: 1,
		Projects: map[string]protocol.ProjectConfig{
			"demo": {
				DisplayName:       "demo",
				RepoIdentity:      "folder:demo",
				DefaultBranch:     "main",
				DefaultCapability: "dev",
				DefaultAdapter:    protocol.AdapterAgy,
			},
		},
	}, protocol.MachinesConfig{
		SchemaVersion: 1,
		Machines: map[string]protocol.MachineConfig{
			"hub-node": {
				DisplayName:  "hub-node",
				Transport:    protocol.TransportLocalWS,
				Capabilities: []string{"dev"},
			},
		},
	}); err != nil {
		t.Fatalf("SyncRegistry: %v", err)
	}

	// Create an idle task (no initial attempt).
	created, err := st.CreateTask(ctx, store.CreateTaskParams{
		ProjectID:     "demo",
		Title:         "Wake Rollback Receipt",
		Goal:          "Idle task",
		MachineID:     "hub-node",
		Adapter:       protocol.AdapterAgy,
		CreateAttempt: false,
	})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	taskID := created.Task.TaskID
	ticketID := "wt_undispatched_rollback_1"

	// 1. Submit followup with busWakeTicketId -> creates leased Attempt + saves bus_wake receipt bound to att.AttemptID.
	res1, err := st.SubmitFollowupAtomic(ctx, store.SubmitFollowupParams{
		TaskID:      taskID,
		Body:        "wake message body",
		Mode:        protocol.FollowupModeQueue,
		MachineID:   "hub-node",
		Adapter:     protocol.AdapterAgy,
		TriggerKind: protocol.TriggerFollowup,
		ActorKind:   protocol.ActorSystem,
		ActorID:     "bus:direct_message",
		LeaseTTLMs:  45000,
		PayloadExtra: map[string]any{
			"busWakeTicketId": ticketID,
		},
	})
	if err != nil || res1.Attempt == nil {
		t.Fatalf("SubmitFollowupAtomic #1: res=%+v err=%v", res1, err)
	}
	if has, err := st.HasBusWakeReceipt(ctx, ticketID); err != nil || !has {
		t.Fatalf("expected bus_wake receipt present before failure, got has=%v err=%v", has, err)
	}

	// 2. Simulate ERR_HEBI8_OPENING before runner dispatch -> FailUndispatchedAttempt MUST roll back the bus_wake receipt!
	if _, err := st.FailUndispatchedAttempt(ctx, res1.Attempt.AttemptID, "ERR_HEBI8_OPENING", "opening build failed"); err != nil {
		t.Fatalf("FailUndispatchedAttempt: %v", err)
	}
	if has, err := st.HasBusWakeReceipt(ctx, ticketID); err != nil || has {
		t.Fatalf("expected bus_wake receipt deleted after FailUndispatchedAttempt, got has=%v err=%v", has, err)
	}

	// 3. Subsequent retry after NackWake MUST succeed and create Attempt #2 (not silently deduplicate!).
	res2, err := st.SubmitFollowupAtomic(ctx, store.SubmitFollowupParams{
		TaskID:      taskID,
		Body:        "wake message body",
		Mode:        protocol.FollowupModeQueue,
		MachineID:   "hub-node",
		Adapter:     protocol.AdapterAgy,
		TriggerKind: protocol.TriggerFollowup,
		ActorKind:   protocol.ActorSystem,
		ActorID:     "bus:direct_message",
		LeaseTTLMs:  45000,
		PayloadExtra: map[string]any{
			"busWakeTicketId": ticketID,
		},
	})
	if err != nil || res2.BusWakeAlreadyDelivered || res2.Attempt == nil || res2.Attempt.AttemptID == res1.Attempt.AttemptID {
		t.Fatalf("expected retry after undispatched failure to create new attempt, got res=%+v err=%v", res2, err)
	}
	if has, err := st.HasBusWakeReceipt(ctx, ticketID); err != nil || !has {
		t.Fatalf("expected new bus_wake receipt persisted for attempt 2, got has=%v err=%v", has, err)
	}
}

func TestStore_LatestTerminalAttemptAndFormattedErrorContext(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := openTestStore(t)

	if got := store.FormatAttemptError("", ""); got != "" {
		t.Fatalf("FormatAttemptError empty = %q", got)
	}
	if got := store.FormatAttemptError("RUNNER_LEASE_LOST", ""); got != "RUNNER_LEASE_LOST" {
		t.Fatalf("FormatAttemptError code-only = %q", got)
	}
	if got := store.FormatAttemptError("", "plain detail"); got != "plain detail" {
		t.Fatalf("FormatAttemptError detail-only = %q", got)
	}
	if got := store.FormatAttemptError("ERR_X", "boom"); got != "[ERR_X] boom" {
		t.Fatalf("FormatAttemptError combined = %q", got)
	}
	if got := store.FormatAttemptError("ERR_X", "[ERR_X] already tagged"); got != "[ERR_X] already tagged" {
		t.Fatalf("FormatAttemptError dedup = %q", got)
	}

	cr, err := st.CreateTask(ctx, store.CreateTaskParams{
		ProjectID: "proj-a", Title: "Attempt2 Failure", Goal: "First succeeds then second fails",
		MachineID: "hub-node", Adapter: protocol.AdapterAgy, CreateAttempt: true, LeaseTTLMs: 45000,
	})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	taskID := cr.Task.TaskID
	att1 := cr.Attempt.AttemptID
	now := time.Now().UnixMilli()
	if _, err := st.WriteDB().ExecContext(ctx, `UPDATE attempts SET state = 'succeeded', finished_at = ? WHERE attempt_id = ?`, now, att1); err != nil {
		t.Fatal(err)
	}
	if _, err := st.WriteDB().ExecContext(ctx, `UPDATE tasks SET state = 'in_review', active_attempt_id = NULL WHERE task_id = ?`, taskID); err != nil {
		t.Fatal(err)
	}
	_, att2, _, err := st.CreateNextAttempt(ctx, store.CreateNextAttemptParams{
		TaskID: taskID, MachineID: "hub-node", Adapter: protocol.AdapterAgy,
		TriggerKind: protocol.TriggerFollowup, Prompt: "Second run", ActorKind: protocol.ActorHuman, ActorID: "human", LeaseTTLMs: 45000,
	})
	if err != nil {
		t.Fatalf("CreateNextAttempt: %v", err)
	}
	if _, err := st.FailUndispatchedAttempt(ctx, att2.AttemptID, "ERR_ATT2_BOOM", "second attempt failed"); err != nil {
		t.Fatalf("FailUndispatchedAttempt: %v", err)
	}

	gotAttID, gotState, found, err := st.GetLatestTerminalAttemptForTask(ctx, taskID)
	if err != nil || !found || gotAttID != att2.AttemptID || gotState != protocol.AttemptFailed {
		t.Fatalf("GetLatestTerminalAttemptForTask = (%q, %q, %v, %v), want (%q, failed, true, nil)", gotAttID, gotState, found, err, att2.AttemptID)
	}
	rc, err := st.GetAttemptChildResultContext(ctx, taskID, gotAttID)
	if err != nil {
		t.Fatalf("GetAttemptChildResultContext: %v", err)
	}
	if rc.ErrorCode != "ERR_ATT2_BOOM" || rc.ErrorDetail != "[ERR_ATT2_BOOM] second attempt failed" {
		t.Fatalf("expected ErrorCode=ERR_ATT2_BOOM ErrorDetail='[ERR_ATT2_BOOM] second attempt failed', got code=%q detail=%q", rc.ErrorCode, rc.ErrorDetail)
	}
}

func TestStore_WakeGateFailureShortCircuitInvariants(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := openTestStore(t)

	parseMeta := func(raw json.RawMessage) map[string]any {
		t.Helper()
		m := map[string]any{}
		if len(raw) == 0 {
			return m
		}
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatalf("unmarshal gate meta %q: %v", string(raw), err)
		}
		return m
	}

	targetTask, err := st.CreateTask(ctx, store.CreateTaskParams{
		ProjectID: "proj-a", Title: "Watcher", Goal: "Watch tasks", MachineID: "hub-node", Adapter: protocol.AdapterAgy, CreateAttempt: false,
	})
	if err != nil {
		t.Fatal(err)
	}
	watchA, err := st.CreateTask(ctx, store.CreateTaskParams{
		ProjectID: "proj-a", Title: "WatchA", Goal: "Task A", MachineID: "hub-node", Adapter: protocol.AdapterAgy, CreateAttempt: true, LeaseTTLMs: 45000,
	})
	if err != nil {
		t.Fatal(err)
	}
	watchB, err := st.CreateTask(ctx, store.CreateTaskParams{
		ProjectID: "proj-a", Title: "WatchB", Goal: "Task B", MachineID: "hub-node", Adapter: protocol.AdapterAgy, CreateAttempt: true, LeaseTTLMs: 45000,
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Invariant: once task:<A>=succeeded is already in SatisfiedFacts, a later failure on A MUST NOT short-circuit!
	gKeep, err := st.CreateWakeGate(ctx, store.CreateWakeGateParams{
		TargetMailbox: "task:" + targetTask.Task.TaskID,
		Title:         "A+B Gate",
		RequiredFacts: []string{"task:" + watchA.Task.TaskID + "=succeeded", "task:" + watchB.Task.TaskID + "=succeeded"},
		WakePrompt:    "Wait for A and B",
	})
	if err != nil || gKeep.State != "armed" {
		t.Fatalf("CreateWakeGate gKeep: %+v err=%v", gKeep, err)
	}
	if upd, trig, err := st.SignalWakeGateFact(ctx, "task:"+watchA.Task.TaskID+"=succeeded", "attempt "+watchA.Attempt.AttemptID+" ended with succeeded"); err != nil || upd != 1 || len(trig) != 0 {
		t.Fatalf("signal A succeeded = (%d, %d, %v)", upd, len(trig), err)
	}
	if _, err := st.FailUndispatchedAttempt(ctx, watchA.Attempt.AttemptID, "ERR_LATE_A", "later unrelated fail on A"); err != nil {
		t.Fatal(err)
	}
	if upd, trig, err := st.SignalWakeGateFact(ctx, "task:"+watchA.Task.TaskID+"=failed", "attempt "+watchA.Attempt.AttemptID+" ended with failed"); err != nil || upd != 0 || len(trig) != 0 {
		t.Fatalf("expected already-satisfied task A NOT to short-circuit gKeep, got upd=%d trig=%d err=%v", upd, len(trig), err)
	}

	// 2. Active/continuing task B must NOT short-circuit while active_attempt_id is still set.
	if upd, trig, err := st.SignalWakeGateFact(ctx, "task:"+watchB.Task.TaskID+"=failed", "transient"); err != nil || upd != 0 || len(trig) != 0 {
		t.Fatalf("expected continuing task B with active attempt NOT to short-circuit, got upd=%d trig=%d err=%v", upd, len(trig), err)
	}

	// 3. Once B fails terminally, gKeep short-circuits with short_circuit_no_wake=false (no child/delegation edge).
	if _, err := st.FailUndispatchedAttempt(ctx, watchB.Attempt.AttemptID, "ERR_B_FAIL", "b terminal error"); err != nil {
		t.Fatal(err)
	}
	upd, trig, err := st.SignalWakeGateFact(ctx, "task:"+watchB.Task.TaskID+"=failed", "attempt "+watchB.Attempt.AttemptID+" ended with failed")
	if err != nil || upd != 1 || len(trig) != 1 || trig[0].GateID != gKeep.GateID || trig[0].State != "triggered" {
		t.Fatalf("expected gKeep to short-circuit on B failure, got upd=%d trig=%+v err=%v", upd, trig, err)
	}
	metaB := parseMeta(trig[0].Meta)
	if metaB["short_circuited"] != true || metaB["short_circuit_no_wake"] != false || metaB["error_code"] != "ERR_B_FAIL" || !strings.Contains(metaB["short_circuit_error"].(string), "b terminal error") {
		t.Fatalf("unexpected short-circuit meta on gKeep: %+v", metaB)
	}

	// 4. CreateWakeGate on already terminally-failed task B immediately short-circuits at creation time.
	gPreFail, err := st.CreateWakeGate(ctx, store.CreateWakeGateParams{
		TargetMailbox: "task:" + targetTask.Task.TaskID,
		Title:         "Pre-failed B Gate",
		RequiredFacts: []string{"task:" + watchB.Task.TaskID + "=succeeded"},
		WakePrompt:    "After B",
	})
	if err != nil || gPreFail.State != "triggered" {
		t.Fatalf("expected CreateWakeGate on already-failed B to trigger immediately, got %+v err=%v", gPreFail, err)
	}
	metaPre := parseMeta(gPreFail.Meta)
	if metaPre["short_circuited"] != true || metaPre["short_circuit_no_wake"] != false || metaPre["error_code"] != "ERR_B_FAIL" {
		t.Fatalf("unexpected pre-failed gate meta: %+v", metaPre)
	}

	// 5. Direct delegation edge B -> targetTask deduplicates BOTH while active AND after firing for the SAME failed attempt,
	//    while a subsequent independent attempt B#2 failing MUST NOT be falsely suppressed by B#1's fired edge!
	if _, err := st.EnsureActiveWakeupEdge(ctx, watchB.Task.TaskID, targetTask.Task.TaskID, "delegation", "on_terminal_once", true, "{}"); err != nil {
		t.Fatal(err)
	}
	gDedupActive, err := st.CreateWakeGate(ctx, store.CreateWakeGateParams{
		TargetMailbox: "task:" + targetTask.Task.TaskID,
		Title:         "Dedup Active Edge Gate",
		RequiredFacts: []string{"task:" + watchB.Task.TaskID + "=succeeded"},
		WakePrompt:    "Dedup active",
	})
	if err != nil || gDedupActive.State != "triggered" || parseMeta(gDedupActive.Meta)["short_circuit_no_wake"] != true {
		t.Fatalf("expected short_circuit_no_wake=true for active delegation edge, got %+v err=%v", gDedupActive, err)
	}
	firedEdges, err := st.FireActiveDelegationEdgesForTask(ctx, watchB.Task.TaskID, watchB.Attempt.AttemptID, protocol.AttemptFailed)
	if err != nil || len(firedEdges) != 1 {
		t.Fatalf("FireActiveDelegationEdgesForTask: edges=%+v err=%v", firedEdges, err)
	}
	gDedupFiredSameAtt, err := st.CreateWakeGate(ctx, store.CreateWakeGateParams{
		TargetMailbox: "task:" + targetTask.Task.TaskID,
		Title:         "Dedup Fired Same Attempt Gate",
		RequiredFacts: []string{"task:" + watchB.Task.TaskID + "=succeeded"},
		WakePrompt:    "Dedup fired same attempt",
	})
	if err != nil || gDedupFiredSameAtt.State != "triggered" || parseMeta(gDedupFiredSameAtt.Meta)["short_circuit_no_wake"] != true {
		t.Fatalf("expected short_circuit_no_wake=true for fired delegation edge matching same failed attempt, got %+v err=%v", gDedupFiredSameAtt, err)
	}

	// Independent retry B#2 failing MUST wake targetTask (short_circuit_no_wake=false) because fired edge only covered B#1!
	_, attB2, _, err := st.CreateNextAttempt(ctx, store.CreateNextAttemptParams{
		TaskID: watchB.Task.TaskID, MachineID: "hub-node", Adapter: protocol.AdapterAgy,
		TriggerKind: protocol.TriggerFollowup, Prompt: "Retry B2", ActorKind: protocol.ActorHuman, ActorID: "human", LeaseTTLMs: 45000,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.FailUndispatchedAttempt(ctx, attB2.AttemptID, "ERR_B2_FAIL", "independent retry failed"); err != nil {
		t.Fatal(err)
	}
	gDistinctAtt, err := st.CreateWakeGate(ctx, store.CreateWakeGateParams{
		TargetMailbox: "task:" + targetTask.Task.TaskID,
		Title:         "Distinct Attempt Gate",
		RequiredFacts: []string{"task:" + watchB.Task.TaskID + "=succeeded"},
		WakePrompt:    "Wake on distinct attempt failure",
	})
	if err != nil || gDistinctAtt.State != "triggered" || parseMeta(gDistinctAtt.Meta)["short_circuit_no_wake"] != false {
		t.Fatalf("expected short_circuit_no_wake=false for later independent failed attempt, got %+v err=%v", gDistinctAtt, err)
	}

	// 6. Stale unsettled failure replay from Attempt #1 MUST NOT short-circuit a gate after Attempt #2 succeeded!
	watchC, err := st.CreateTask(ctx, store.CreateTaskParams{
		ProjectID: "proj-a", Title: "WatchC", Goal: "Fail #1 then succeed #2", MachineID: "hub-node", Adapter: protocol.AdapterAgy, CreateAttempt: true, LeaseTTLMs: 45000,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.FailUndispatchedAttempt(ctx, watchC.Attempt.AttemptID, "ERR_OLD_C1", "stale first attempt error"); err != nil {
		t.Fatal(err)
	}
	_, attC2, _, err := st.CreateNextAttempt(ctx, store.CreateNextAttemptParams{
		TaskID: watchC.Task.TaskID, MachineID: "hub-node", Adapter: protocol.AdapterAgy,
		TriggerKind: protocol.TriggerFollowup, Prompt: "Retry C2", ActorKind: protocol.ActorHuman, ActorID: "human", LeaseTTLMs: 45000,
	})
	if err != nil {
		t.Fatal(err)
	}
	gRetryC, err := st.CreateWakeGate(ctx, store.CreateWakeGateParams{
		TargetMailbox: "task:" + targetTask.Task.TaskID,
		Title:         "Retry C Gate",
		RequiredFacts: []string{"task:" + watchC.Task.TaskID + "=succeeded"},
		WakePrompt:    "C succeeded",
	})
	if err != nil || gRetryC.State != "armed" {
		t.Fatalf("CreateWakeGate gRetryC: %+v err=%v", gRetryC, err)
	}
	now := time.Now().UnixMilli()
	if _, err := st.WriteDB().ExecContext(ctx, `UPDATE attempts SET state = 'succeeded', finished_at = ?, wave2_settled = 0 WHERE attempt_id = ?`, now, attC2.AttemptID); err != nil {
		t.Fatal(err)
	}
	if _, err := st.WriteDB().ExecContext(ctx, `UPDATE tasks SET state = 'in_review', active_attempt_id = NULL WHERE task_id = ?`, watchC.Task.TaskID); err != nil {
		t.Fatal(err)
	}
	if upd, trig, err := st.SignalWakeGateFact(ctx, "task:"+watchC.Task.TaskID+"=failed", "attempt "+watchC.Attempt.AttemptID+" ended with failed: [ERR_OLD_C1] stale first attempt error"); err != nil || upd != 0 || len(trig) != 0 {
		t.Fatalf("stale Attempt #1 failure replay MUST NOT short-circuit gate superseded by Attempt #2, got upd=%d trig=%+v err=%v", upd, trig, err)
	}
	updC2, trigC2, err := st.SignalWakeGateFact(ctx, "task:"+watchC.Task.TaskID+"=succeeded", "attempt "+attC2.AttemptID+" ended with succeeded")
	if err != nil || updC2 != 1 || len(trigC2) != 1 || trigC2[0].GateID != gRetryC.GateID || parseMeta(trigC2[0].Meta)["short_circuited"] == true {
		t.Fatalf("expected Attempt #2 succeeded to unlock gRetryC normally, got upd=%d trig=%+v err=%v", updC2, trigC2, err)
	}

	// 7. Presence-blocked short-circuit stays armed until EvaluateArmedWakeGatesForPresence(online) triggers it.
	if _, err := st.SetWorkspacePresence(ctx, protocol.WorkspacePresenceSleeping, "night"); err != nil {
		t.Fatal(err)
	}
	gSleep, err := st.CreateWakeGate(ctx, store.CreateWakeGateParams{
		TargetMailbox:     "task:" + targetTask.Task.TaskID,
		Title:             "Sleep Deferred Short-Circuit",
		RequiredFacts:     []string{"task:" + watchB.Task.TaskID + "=succeeded"},
		NotDuringPresence: []string{"sleeping"},
		WakePrompt:        "Wake when online",
	})
	if err != nil || gSleep.State != "armed" || parseMeta(gSleep.Meta)["short_circuited"] != true {
		t.Fatalf("expected presence-blocked short-circuit gate to stay armed with short_circuited=true, got %+v err=%v", gSleep, err)
	}
	if _, err := st.SetWorkspacePresence(ctx, protocol.WorkspacePresenceOnline, "morning"); err != nil {
		t.Fatal(err)
	}
	woken, err := st.EvaluateArmedWakeGatesForPresence(ctx, protocol.WorkspacePresenceOnline)
	if err != nil || len(woken) != 1 || woken[0].GateID != gSleep.GateID || woken[0].State != "triggered" {
		t.Fatalf("expected EvaluateArmedWakeGatesForPresence to trigger deferred short-circuit gate, got %+v err=%v", woken, err)
	}
}

func TestStore_CountOtherPendingDelegationEdges(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st := openTestStore(t)

	hebi8, _, err := st.EnsureHebi8MainTask(ctx, protocol.AdapterAgy)
	if err != nil {
		t.Fatal(err)
	}
	mkWatched := func(title string) string {
		t.Helper()
		cr, err := st.CreateTask(ctx, store.CreateTaskParams{
			ProjectID: "proj-a", Title: title, Goal: title, MachineID: "hub-node", Adapter: protocol.AdapterAgy,
			DelegatedByTaskID: hebi8.TaskID, NotifyUpstream: true, ActorKind: protocol.ActorPA, CreatedBy: protocol.TaskCreatedByPA,
		})
		if err != nil {
			t.Fatal(err)
		}
		return cr.Task.TaskID
	}
	t1, t2, t3, t4 := mkWatched("W1"), mkWatched("W2"), mkWatched("W3"), mkWatched("W4")
	var e1, e2 string
	_ = st.ReadDB().QueryRowContext(ctx, `SELECT edge_id FROM wakeup_edges WHERE from_task_id = ? AND kind = 'delegation'`, t1).Scan(&e1)
	_ = st.ReadDB().QueryRowContext(ctx, `SELECT edge_id FROM wakeup_edges WHERE from_task_id = ? AND kind = 'delegation'`, t2).Scan(&e2)

	// Mark t2 fired & undelivered (still pending), archive t3 (excluded), idle-cancel t4 (excluded).
	if _, err := st.WriteDB().ExecContext(ctx, `UPDATE wakeup_edges SET state = 'fired', bus_delivered = 0 WHERE edge_id = ?`, e2); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.ArchiveTask(ctx, t3, "human"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CancelIdleTaskWithGuard(ctx, t4, "human", "cancel", nil, nil); err != nil {
		t.Fatal(err)
	}

	if got, err := st.CountOtherPendingDelegationEdges(ctx, hebi8.TaskID, e1); err != nil || got != 1 {
		t.Fatalf("CountOtherPendingDelegationEdges(exclude e1) = (%d, %v), want 1 (only t2)", got, err)
	}
	if err := st.MarkWakeupEdgeBusDelivered(ctx, e2); err != nil {
		t.Fatal(err)
	}
	if got, err := st.CountOtherPendingDelegationEdges(ctx, hebi8.TaskID, e1); err != nil || got != 0 {
		t.Fatalf("CountOtherPendingDelegationEdges after e2 delivered = (%d, %v), want 0", got, err)
	}
}
