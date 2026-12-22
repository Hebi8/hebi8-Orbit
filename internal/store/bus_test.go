package store_test

import (
	"context"
	"path/filepath"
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
	pi2, _, err := st.EnqueuePendingInput(ctx, taskID, protocol.PendingInputFollowup, protocol.PendingSourceHuman, "msg 2", nil, "human")
	if err != nil {
		t.Fatalf("enqueue 2: %v", err)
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

	// Guard 3: task_rollover_state cancel_intent_kind / cancel_steer_input_id MUST block consumption.
	now := time.Now().UnixMilli()
	if _, err := st.WriteDB().ExecContext(ctx, `
		INSERT INTO task_rollover_state (task_id, generation, cancel_intent_kind, cancel_steer_input_id, updated_at)
		VALUES (?, 1, 'steer', ?, ?)
	`, taskID, pi2.InputID, now); err != nil {
		t.Fatal(err)
	}
	if consumed, _, _, err := st.ConsumePendingInputInTurn(ctx, taskID, pi2.InputID, attID, store.InputBodyHash(pi2.Body)); err != nil || consumed {
		t.Fatalf("expected task_rollover_state cancel_intent_kind to block consume, got consumed=%v err=%v", consumed, err)
	}
	if _, err := st.WriteDB().ExecContext(ctx, `UPDATE task_rollover_state SET cancel_intent_kind = '' WHERE task_id = ?`, taskID); err != nil {
		t.Fatal(err)
	}
	if consumed, _, _, err := st.ConsumePendingInputInTurn(ctx, taskID, pi2.InputID, attID, store.InputBodyHash(pi2.Body)); err != nil || consumed {
		t.Fatalf("expected task_rollover_state cancel_steer_input_id to block consume, got consumed=%v err=%v", consumed, err)
	}
	_, _ = st.WriteDB().ExecContext(ctx, `DELETE FROM task_rollover_state WHERE task_id = ?`, taskID)

	// Guard 4: attempts.cancel_requested=1 or attempts.steer_input_id != '' MUST block consumption.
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
