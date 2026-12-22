package store_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	_ "github.com/ncruces/go-sqlite3/driver"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

func TestSessionRolloverThresholdFormula(t *testing.T) {
	t.Parallel()
	cfg := protocol.DefaultSessionRolloverConfig()

	cases := []struct {
		name      string
		window    int64
		wantThres int64
	}{
		{"small 200K capped at 75%", 200_000, 150_000},
		{"medium 500K hits minTokens floor", 500_000, 300_000},
		{"800K uses 40% ratio within bounds", 800_000, 320_000},
		{"large 1M capped at maxTokens", 1_000_000, 350_000},
		{"tiny 100K capped at 75%", 100_000, 75_000},
		{"zero window falls back to maxTokens", 0, 350_000},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := protocol.SessionRolloverThreshold(tc.window, cfg)
			if got != tc.wantThres {
				t.Fatalf("SessionRolloverThreshold(%d) = %d, want %d", tc.window, got, tc.wantThres)
			}
		})
	}
}

func TestStoreRolloverConfigPersistenceAndValidation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := setupSubsessionStore(t)

	// Defaults returned before explicit save
	def, err := st.GetRolloverConfig(ctx)
	if err != nil {
		t.Fatalf("GetRolloverConfig default: %v", err)
	}
	wantDef := protocol.DefaultSessionRolloverConfig()
	if def != wantDef {
		t.Fatalf("default config mismatch: got %+v want %+v", def, wantDef)
	}

	// Valid update persists cleanly
	custom := protocol.SessionRolloverConfig{
		Enabled:        false,
		MinTokens:      200_000,
		MaxTokens:      400_000,
		WindowRatio:    0.50,
		MaxWindowRatio: 0.80,
		MinDeltaTokens: 50_000,
	}
	saved, err := st.SaveRolloverConfig(ctx, custom)
	if err != nil {
		t.Fatalf("SaveRolloverConfig valid: %v", err)
	}
	if saved != custom {
		t.Fatalf("saved mismatch: got %+v want %+v", saved, custom)
	}
	loaded, err := st.GetRolloverConfig(ctx)
	if err != nil {
		t.Fatalf("GetRolloverConfig reload: %v", err)
	}
	if loaded != custom {
		t.Fatalf("reloaded mismatch: got %+v want %+v", loaded, custom)
	}

	// Invalid configs rejected with ErrInvalidInput
	invalids := []protocol.SessionRolloverConfig{
		{Enabled: true, MinTokens: -1, MaxTokens: 350_000, WindowRatio: 0.40, MaxWindowRatio: 0.75, MinDeltaTokens: 80_000},
		{Enabled: true, MinTokens: 400_000, MaxTokens: 350_000, WindowRatio: 0.40, MaxWindowRatio: 0.75, MinDeltaTokens: 80_000},
		{Enabled: true, MinTokens: 300_000, MaxTokens: 350_000, WindowRatio: 0.01, MaxWindowRatio: 0.75, MinDeltaTokens: 80_000},
		{Enabled: true, MinTokens: 300_000, MaxTokens: 350_000, WindowRatio: 0.80, MaxWindowRatio: 0.75, MinDeltaTokens: 80_000},
		{Enabled: true, MinTokens: 300_000, MaxTokens: 350_000, WindowRatio: 0.40, MaxWindowRatio: 0.99, MinDeltaTokens: 80_000},
		{Enabled: true, MinTokens: 300_000, MaxTokens: 350_000, WindowRatio: 0.40, MaxWindowRatio: 0.75, MinDeltaTokens: -10},
	}
	for i, bad := range invalids {
		if _, err := st.SaveRolloverConfig(ctx, bad); !errors.Is(err, store.ErrInvalidInput) {
			t.Fatalf("case %d: expected ErrInvalidInput for %+v, got %v", i, bad, err)
		}
	}
}

func TestStoreRolloverHiddenAttemptsAndProviderRotation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := setupSubsessionStore(t)

	// Create parent + child task so we verify child listing, transcript, ready_version, inbox, and notifications too.
	rootRes, err := st.CreateTask(ctx, store.CreateTaskParams{
		ProjectID:     "demo-app",
		Title:         "Root Task",
		Goal:          "Implement feature X",
		MachineID:     "hub-node",
		Adapter:       protocol.AdapterAgy,
		CreateAttempt: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	att1 := rootRes.Attempt

	// Finish attempt #1 with providerSessionId "prov_gen1" and worktree "/tmp/wt-gen1"
	_, err = st.IngestOutboxBatch(ctx, "hub-node", "inst_1", protocol.AttemptOutboxBatchFrame{
		AttemptID:  att1.AttemptID,
		LeaseToken: att1.LeaseToken,
		Items: []protocol.OutboxItem{
			{
				OutboxSeq: 1,
				EventID:   "ev_run_1",
				FrameType: protocol.OutboxFrameState,
				Payload: map[string]any{
					"state":             string(protocol.AttemptRunning),
					"providerSessionId": "prov_gen1",
					"worktreePath":      "/tmp/wt-gen1",
				},
			},
			{
				OutboxSeq: 2,
				EventID:   "ev_done_1",
				FrameType: protocol.OutboxFrameState,
				Payload: map[string]any{
					"state":             string(protocol.AttemptSucceeded),
					"stopReason":        "end_turn",
					"providerSessionId": "prov_gen1",
					"worktreePath":      "/tmp/wt-gen1",
				},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	taskAfter1, err := st.GetTask(ctx, rootRes.Task.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	readyAfter1 := taskAfter1.ReadyVersion

	// Begin warm :seal attempt
	usedBefore := int64(320_000)
	sealRes, err := st.BeginRolloverSeal(ctx, store.BeginRolloverSealParams{
		TaskID:            rootRes.Task.TaskID,
		RunID:             "rov_1",
		Trigger:           protocol.RolloverTriggerManual,
		TargetGeneration:  2,
		TargetNodeID:      "node_0002",
		UsedBefore:        &usedBefore,
		CreateWarmAttempt: true,
		MachineID:         "hub-node",
		Adapter:           protocol.AdapterAgy,
		WorktreePath:      "/tmp/wt-gen1",
		SealPrompt:        "Summarize state",
	})
	if err != nil {
		t.Fatalf("BeginRolloverSeal: %v", err)
	}
	if sealRes.Attempt == nil || sealRes.Attempt.TriggerKind != protocol.TriggerRolloverSeal {
		t.Fatalf("expected rollover_seal attempt, got %+v", sealRes.Attempt)
	}

	// Complete warm :seal attempt -> must NOT appear in visible timeline Attempts or bump ready_version!
	sealIngest, err := st.IngestOutboxBatch(ctx, "hub-node", "inst_1", protocol.AttemptOutboxBatchFrame{
		AttemptID:  sealRes.Attempt.AttemptID,
		LeaseToken: sealRes.Attempt.LeaseToken,
		Items: []protocol.OutboxItem{
			{
				OutboxSeq: 1,
				EventID:   "ev_seal_done",
				FrameType: protocol.OutboxFrameState,
				Payload: map[string]any{
					"state":      string(protocol.AttemptSucceeded),
					"stopReason": "end_turn",
				},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if sealIngest.TerminalAttemptTrigger != protocol.TriggerRolloverSeal {
		t.Fatalf("expected TerminalAttemptTrigger=rollover_seal, got %q", sealIngest.TerminalAttemptTrigger)
	}
	if sealIngest.AutoConsumeQueue {
		t.Fatalf("internal rollover attempt must not auto-consume queue before Hub commits rollover state")
	}

	// Commit pendingSwitch
	if _, err := st.CommitRolloverSeal(ctx, rootRes.Task.TaskID, store.TaskRolloverPendingSwitch{
		RunID:            "rov_1",
		Trigger:          protocol.RolloverTriggerManual,
		TargetGeneration: 2,
		TargetNodeID:     "node_0002",
		HandoffPrompt:    "<session_rollover_handoff>state</session_rollover_handoff>",
		UsedBefore:       320_000,
	}, sealRes.Attempt.AttemptID, ""); err != nil {
		t.Fatalf("CommitRolloverSeal: %v", err)
	}

	// Start Form B lazy :renew while holding a user followup
	renewRes, err := st.StartRolloverRenew(ctx, store.StartRolloverRenewParams{
		TaskID: rootRes.Task.TaskID,
		HoldFollowup: &store.SubmitFollowupParams{
			TaskID:    rootRes.Task.TaskID,
			Body:      "Continue step 2",
			Mode:      protocol.FollowupModeQueue,
			MachineID: "hub-node",
			Adapter:   protocol.AdapterAgy,
		},
		MachineID: "hub-node",
		Adapter:   protocol.AdapterAgy,
	})
	if err != nil {
		t.Fatalf("StartRolloverRenew: %v", err)
	}
	if !renewRes.Started || renewRes.RenewAttempt == nil || renewRes.HeldInput == nil {
		t.Fatalf("expected Started=true with renewAttempt and heldInput, got %+v", renewRes)
	}
	// Hard Trap #1: prior provider_session_id must be locked & cleared, and new renew attempt must carry SAME worktree!
	if renewRes.RenewAttempt.ProviderSessionID != "" {
		t.Fatalf("renew attempt must not reuse old providerSessionId, got %q", renewRes.RenewAttempt.ProviderSessionID)
	}
	if renewRes.RenewAttempt.WorktreePath != "/tmp/wt-gen1" {
		t.Fatalf("renew attempt must preserve worktree /tmp/wt-gen1, got %q", renewRes.RenewAttempt.WorktreePath)
	}
	if len(renewRes.ClosedSessions) == 0 || renewRes.ClosedSessions[0].ProviderSessionID != "prov_gen1" {
		t.Fatalf("expected old session prov_gen1 in ClosedSessions, got %+v", renewRes.ClosedSessions)
	}

	// Complete :renew with new providerSessionId "prov_gen2"
	renewIngest, err := st.IngestOutboxBatch(ctx, "hub-node", "inst_1", protocol.AttemptOutboxBatchFrame{
		AttemptID:  renewRes.RenewAttempt.AttemptID,
		LeaseToken: renewRes.RenewAttempt.LeaseToken,
		Items: []protocol.OutboxItem{
			{
				OutboxSeq: 1,
				EventID:   "ev_renew_done",
				FrameType: protocol.OutboxFrameState,
				Payload: map[string]any{
					"state":             string(protocol.AttemptSucceeded),
					"stopReason":        "end_turn",
					"providerSessionId": "prov_gen2",
					"worktreePath":      "/tmp/wt-gen1",
				},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if renewIngest.TerminalAttemptTrigger != protocol.TriggerRolloverRenew {
		t.Fatalf("expected TerminalAttemptTrigger=rollover_renew, got %q", renewIngest.TerminalAttemptTrigger)
	}

	usedAfter := int64(18_000)
	if evDone, err := st.CommitRolloverRenewSuccess(ctx, rootRes.Task.TaskID, "rov_1", renewRes.RenewAttempt.AttemptID, renewRes.HeldInput.InputID, &usedAfter); err != nil || evDone == nil {
		t.Fatalf("CommitRolloverRenewSuccess: ev=%v err=%v", evDone, err)
	}

	// Verify ready_version did NOT increment for :seal or :renew, and visible Attempts ONLY contains attempt #1!
	tl, err := st.GetTaskTimeline(ctx, rootRes.Task.TaskID, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	if tl.Task.ReadyVersion != readyAfter1 {
		t.Fatalf("ready_version bumped by hidden rollover attempts: got %d want %d", tl.Task.ReadyVersion, readyAfter1)
	}
	if len(tl.Attempts) != 1 || tl.Attempts[0].AttemptID != att1.AttemptID {
		t.Fatalf("visible timeline attempts leaked internal rollover attempts: %+v", tl.Attempts)
	}
	if tl.Rollover == nil || tl.Rollover.Generation != 2 || tl.Rollover.PendingSwitch {
		t.Fatalf("unexpected timeline rollover summary: %+v", tl.Rollover)
	}
	// Verify session.rollover timeline events ARE visible!
	rolloverStatuses := []string{}
	for _, ev := range tl.Events {
		if ev.Kind == protocol.EventSessionRollover {
			if stStr, ok := ev.Payload["status"].(string); ok {
				rolloverStatuses = append(rolloverStatuses, stStr)
			}
		}
	}
	wantStatuses := "sealing,sealed,switching,done"
	if strings.Join(rolloverStatuses, ",") != wantStatuses {
		t.Fatalf("session.rollover statuses = %v, want %s", rolloverStatuses, wantStatuses)
	}

	// Consume held input -> MUST reuse prov_gen2 (NOT prov_gen1!) in SAME worktree!
	_, nextAtt, _, err := st.ConsumeNextPendingInput(ctx, store.ConsumeNextPendingInputParams{
		TaskID:           rootRes.Task.TaskID,
		PreferredInputID: renewRes.HeldInput.InputID,
		MachineID:        "hub-node",
		Adapter:          protocol.AdapterAgy,
	})
	if err != nil {
		t.Fatalf("ConsumeNextPendingInput: %v", err)
	}
	if nextAtt == nil || nextAtt.ProviderSessionID != "prov_gen2" {
		t.Fatalf("held user turn expected providerSessionId=prov_gen2, got %+v", nextAtt)
	}
	if nextAtt.WorktreePath != "/tmp/wt-gen1" {
		t.Fatalf("held user turn expected worktree=/tmp/wt-gen1, got %q", nextAtt.WorktreePath)
	}
}

func TestStoreLegacyV7AttemptsCheckMigrationForRolloverTriggers(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "legacy_v7.sqlite")

	// Create a valid v7 DB first, then replace `attempts` table DDL with a legacy v7 CHECK
	// constraint that has 'child_result' but lacks 'rollover_seal' and 'rollover_renew'.
	st, err := store.Open(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	rawDB, err := sql.Open("sqlite3", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rawDB.ExecContext(ctx, `
		PRAGMA foreign_keys = OFF;
		DROP TABLE attempts;
		CREATE TABLE attempts (
			attempt_id TEXT PRIMARY KEY,
			task_id TEXT NOT NULL,
			project_id TEXT NOT NULL,
			attempt_no INTEGER NOT NULL,
			machine_id TEXT NOT NULL,
			adapter TEXT NOT NULL,
			part_id TEXT,
			location_id TEXT,
			isolation TEXT,
			folder_changes_json TEXT,
			wb_session_id TEXT,
			trigger_kind TEXT NOT NULL CHECK (trigger_kind IN ('initial','followup','annotation_batch','retry','pa_instruction','deploy_action','child_result')),
			trigger_payload_json TEXT NOT NULL,
			worktree_path TEXT,
			input_delivery_id TEXT,
			base_sha TEXT,
			output_delivery_id TEXT,
			target_env TEXT,
			deploy_phase TEXT,
			state TEXT NOT NULL,
			resume_state TEXT,
			completion_source TEXT,
			lease_token TEXT NOT NULL,
			lease_expires_at INTEGER NOT NULL,
			last_acked_outbox INTEGER NOT NULL DEFAULT 0,
			runner_instance_id TEXT,
			cancel_requested INTEGER NOT NULL DEFAULT 0,
			cancel_reason_kind TEXT,
			steer_input_id TEXT,
			desired_config_json TEXT,
			required_resources_json TEXT,
			anchor_json TEXT,
			error_code TEXT,
			error_detail TEXT,
			token_usage_json TEXT,
			started_at INTEGER NOT NULL,
			finished_at INTEGER,
			UNIQUE (task_id, attempt_no)
		);
		PRAGMA foreign_keys = ON;
	`); err != nil {
		t.Fatalf("simulate legacy v7 attempts table: %v", err)
	}
	_ = rawDB.Close()

	// Re-open store -> migration must atomically rebuild attempts CHECK to allow rollover_seal / rollover_renew!
	st2, err := store.Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("re-open migrated store: %v", err)
	}
	defer st2.Close()

	if err := st2.SyncRegistry(ctx, tmp, protocol.ProjectsConfig{SchemaVersion: 1}, protocol.MachinesConfig{
		SchemaVersion: 1,
		Machines: map[string]protocol.MachineConfig{
			"hub-node": {DisplayName: "hub-node", Transport: protocol.TransportLocalWS, Capabilities: []string{"primary-dev"}},
		},
	}); err != nil {
		t.Fatal(err)
	}
	taskRes, err := st2.CreateTask(ctx, store.CreateTaskParams{
		ProjectID:     protocol.ScratchProjectID,
		Title:         "Migrated Task",
		Goal:          "Test rollover trigger insert",
		MachineID:     "hub-node",
		Adapter:       protocol.AdapterAgy,
		CreateAttempt: false,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st2.BeginRolloverSeal(ctx, store.BeginRolloverSealParams{
		TaskID:            taskRes.Task.TaskID,
		RunID:             "rov_mig",
		Trigger:           protocol.RolloverTriggerManual,
		TargetGeneration:  2,
		TargetNodeID:      "node_0002",
		CreateWarmAttempt: true,
		MachineID:         "hub-node",
		Adapter:           protocol.AdapterAgy,
		SealPrompt:        "seal",
	}); err != nil {
		t.Fatalf("insert rollover_seal after migration failed: %v", err)
	}
}

// P0 #2: Atomic PendingSettlement + followup/queue barrier + strict CAS prevent orphan recovery
// and ordinary followups from racing normal renew completion.
func TestStoreRolloverPendingSettlementBarrierAndCAS(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := setupSubsessionStore(t)

	rootRes, err := st.CreateTask(ctx, store.CreateTaskParams{
		ProjectID:     "demo-app",
		Title:         "Atomic Settlement Task",
		Goal:          "Race safety",
		MachineID:     "hub-node",
		Adapter:       protocol.AdapterAgy,
		CreateAttempt: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	taskID := rootRes.Task.TaskID
	_, err = st.IngestOutboxBatch(ctx, "hub-node", "inst_1", protocol.AttemptOutboxBatchFrame{
		AttemptID:  rootRes.Attempt.AttemptID,
		LeaseToken: rootRes.Attempt.LeaseToken,
		Items: []protocol.OutboxItem{{
			OutboxSeq: 1,
			EventID:   "ev_t1_done",
			FrameType: protocol.OutboxFrameState,
			Payload:   map[string]any{"state": string(protocol.AttemptSucceeded), "stopReason": "end_turn", "providerSessionId": "prov_g1", "worktreePath": "/home/orbit/wt1"},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Stage cold pendingSwitch & start :renew holding followup #1.
	if _, err := st.BeginRolloverSeal(ctx, store.BeginRolloverSealParams{
		TaskID: taskID, RunID: "rov_race", Trigger: protocol.RolloverTriggerManual, TargetGeneration: 2, TargetNodeID: "n_0002",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CommitRolloverSeal(ctx, taskID, store.TaskRolloverPendingSwitch{
		RunID: "rov_race", Trigger: protocol.RolloverTriggerManual, TargetGeneration: 2, TargetNodeID: "n_0002", HandoffPrompt: "brief",
	}, "", ""); err != nil {
		t.Fatal(err)
	}
	renewRes, err := st.StartRolloverRenew(ctx, store.StartRolloverRenewParams{
		TaskID: taskID,
		HoldFollowup: &store.SubmitFollowupParams{
			TaskID: taskID, Body: "held turn", Mode: protocol.FollowupModeQueue, MachineID: "hub-node", Adapter: protocol.AdapterAgy,
		},
		MachineID: "hub-node",
		Adapter:   protocol.AdapterAgy,
	})
	if err != nil || !renewRes.Started {
		t.Fatalf("StartRolloverRenew: res=%+v err=%v", renewRes, err)
	}

	// Complete :renew in Store (active_attempt_id becomes NULL while PendingSettlement commits atomically).
	_, err = st.IngestOutboxBatch(ctx, "hub-node", "inst_1", protocol.AttemptOutboxBatchFrame{
		AttemptID:  renewRes.RenewAttempt.AttemptID,
		LeaseToken: renewRes.RenewAttempt.LeaseToken,
		Items: []protocol.OutboxItem{{
			OutboxSeq: 1,
			EventID:   "ev_renew_ok",
			FrameType: protocol.OutboxFrameState,
			Payload:   map[string]any{"state": string(protocol.AttemptSucceeded), "stopReason": "end_turn", "providerSessionId": "prov_g2", "worktreePath": "/home/orbit/wt1"},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Gap check 1: PendingSettlement MUST reflect AttemptSucceeded atomically!
	cands, err := st.ListRolloverTasksNeedingSettlement(ctx)
	if err != nil || len(cands) != 1 || cands[0].State.PendingSettlement == nil {
		t.Fatalf("expected 1 settlement candidate with PendingSettlement, got %+v err=%v", cands, err)
	}
	if cands[0].State.PendingSettlement.TerminalState != protocol.AttemptSucceeded {
		t.Fatalf("expected PendingSettlement.TerminalState=succeeded, got %+v", cands[0].State.PendingSettlement)
	}

	// Gap check 2: An ordinary followup arriving BEFORE Hub settles MUST enqueue safely instead of bypassing rollover!
	subRes, err := st.SubmitFollowupAtomic(ctx, store.SubmitFollowupParams{
		TaskID: taskID, Body: "racy followup", Mode: protocol.FollowupModeQueue, MachineID: "hub-node", Adapter: protocol.AdapterAgy,
	})
	if err != nil {
		t.Fatalf("SubmitFollowupAtomic during settlement gap: %v", err)
	}
	if subRes.Attempt != nil || subRes.PendingInput == nil {
		t.Fatalf("expected racy followup to enqueue behind unsettled rollover, got attempt=%+v pending=%+v", subRes.Attempt, subRes.PendingInput)
	}

	// Gap check 3: ConsumeNextPendingInput MUST wait until settlement finishes!
	piBlocked, attBlocked, _, err := st.ConsumeNextPendingInput(ctx, store.ConsumeNextPendingInputParams{
		TaskID: taskID, MachineID: "hub-node", Adapter: protocol.AdapterAgy,
	})
	if err != nil || piBlocked != nil || attBlocked != nil {
		t.Fatalf("ConsumeNextPendingInput must pause while rollover unsettled, got pi=%v att=%v err=%v", piBlocked, attBlocked, err)
	}

	// Settlement commits ONCE; racing FailRolloverRenewAndPrepareFallback afterwards MUST be a no-op and keep prov_g2!
	ev1, err := st.CommitRolloverRenewSuccess(ctx, taskID, "rov_race", renewRes.RenewAttempt.AttemptID, renewRes.HeldInput.InputID, nil)
	if err != nil || ev1 == nil {
		t.Fatalf("first CommitRolloverRenewSuccess failed: ev=%v err=%v", ev1, err)
	}
	ev2, err := st.CommitRolloverRenewSuccess(ctx, taskID, "rov_race", renewRes.RenewAttempt.AttemptID, renewRes.HeldInput.InputID, nil)
	if err != nil || ev2 != nil {
		t.Fatalf("duplicate CommitRolloverRenewSuccess must be idempotent no-op, got ev=%v err=%v", ev2, err)
	}
	evFail, err := st.FailRolloverRenewAndPrepareFallback(ctx, taskID, "rov_race", renewRes.RenewAttempt.AttemptID, renewRes.HeldInput.InputID, protocol.RolloverStatusFailed, "stale race")
	if err != nil || evFail != nil {
		t.Fatalf("stale FailRolloverRenewAndPrepareFallback must be no-op, got ev=%v err=%v", evFail, err)
	}
	liveSess, err := st.GetTaskLatestLiveSession(ctx, taskID)
	if err != nil || liveSess == nil || liveSess.ProviderSessionID != "prov_g2" {
		t.Fatalf("prov_g2 must remain live after stale race, got %+v err=%v", liveSess, err)
	}
}

// P0 #3: CommitRolloverSeal MUST reject an already-interrupted/preempted seal run with ErrConflict.
func TestStoreCommitRolloverSealRejectsPreemptedOrClearedRun(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := setupSubsessionStore(t)
	taskRes, err := st.CreateTask(ctx, store.CreateTaskParams{
		ProjectID: "demo-app", Title: "Preempt CAS", Goal: "Goal", MachineID: "hub-node", Adapter: protocol.AdapterAgy,
	})
	if err != nil {
		t.Fatal(err)
	}
	beginRes, err := st.BeginRolloverSeal(ctx, store.BeginRolloverSealParams{
		TaskID: taskRes.Task.TaskID, RunID: "rov_preempt", Trigger: protocol.RolloverTriggerAuto,
		TargetGeneration: 2, TargetNodeID: "n_0002", CreateWarmAttempt: true,
		MachineID: "hub-node", Adapter: protocol.AdapterAgy, SealPrompt: "seal",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.InterruptRolloverRun(ctx, taskRes.Task.TaskID, "rov_preempt", beginRes.Attempt.AttemptID,
		protocol.RolloverTriggerAuto, 2, "n_0002", nil, "preempted_by_user", ""); err != nil {
		t.Fatal(err)
	}
	_, err = st.CommitRolloverSeal(ctx, taskRes.Task.TaskID, store.TaskRolloverPendingSwitch{
		RunID: "rov_preempt", Trigger: protocol.RolloverTriggerAuto, TargetGeneration: 2, TargetNodeID: "n_0002", HandoffPrompt: "cold",
	}, beginRes.Attempt.AttemptID, "cold_fallback_auto_dispatch")
	if !errors.Is(err, store.ErrConflict) {
		t.Fatalf("expected ErrConflict when committing preempted seal, got %v", err)
	}
	roSt, _ := st.GetTaskRolloverState(ctx, taskRes.Task.TaskID)
	if roSt.PendingSwitch != nil {
		t.Fatalf("preempted seal resurrected PendingSwitch: %+v", roSt.PendingSwitch)
	}
}

// P1 #5: In-batch usage drop (320K -> 150K) detects native compaction in a single RecordTaskUsageSamplesForRollover call.
func TestStoreRecordTaskUsageSamplesIntraBatchDrop(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := setupSubsessionStore(t)
	taskRes, err := st.CreateTask(ctx, store.CreateTaskParams{
		ProjectID: "demo-app", Title: "Intra-batch usage", Goal: "Goal", MachineID: "hub-node", Adapter: protocol.AdapterAgy,
	})
	if err != nil {
		t.Fatal(err)
	}
	degraded, err := st.RecordTaskUsageSamplesForRollover(ctx, taskRes.Task.TaskID, []int64{320_000, 150_000})
	if err != nil {
		t.Fatal(err)
	}
	if !degraded {
		t.Fatal("expected intra-batch 320K -> 150K drop to flag degraded_by_native_compact")
	}
	roSt, _ := st.GetTaskRolloverState(ctx, taskRes.Task.TaskID)
	if !roSt.DegradedByNativeCompact || roSt.PeakUsedTokens != 150_000 {
		t.Fatalf("unexpected rollover state after intra-batch drop: %+v", roSt)
	}
}

// P1 #7: Cross-machine StartRolloverRenew (machine-a -> machine-b) must NOT leak machine-a's absolute path onto machine-b.
func TestStoreCrossMachineRolloverRenewDoesNotLeakWorktreePath(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := setupSubsessionStore(t)
	if err := st.SyncRegistry(ctx, t.TempDir(), protocol.ProjectsConfig{
		SchemaVersion: 1,
		Projects: map[string]protocol.ProjectConfig{
			"demo-app": {DisplayName: "Demo", RepoIdentity: "github.com/example/demo-app", DefaultBranch: "main"},
		},
	}, protocol.MachinesConfig{
		SchemaVersion: 1,
		Machines: map[string]protocol.MachineConfig{
			"hub-node": {DisplayName: "hub-node", Transport: protocol.TransportLocalWS, Capabilities: []string{"primary-dev"}},
			"aux-node": {DisplayName: "aux-node", Transport: protocol.TransportRemoteWS, Capabilities: []string{"gpu-dev"}},
		},
	}); err != nil {
		t.Fatal(err)
	}

	taskRes, err := st.CreateTask(ctx, store.CreateTaskParams{
		ProjectID: "demo-app", Title: "Cross-Machine", Goal: "Goal", MachineID: "hub-node", Adapter: protocol.AdapterAgy, CreateAttempt: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	taskID := taskRes.Task.TaskID
	_, err = st.IngestOutboxBatch(ctx, "hub-node", "inst_a", protocol.AttemptOutboxBatchFrame{
		AttemptID: taskRes.Attempt.AttemptID, LeaseToken: taskRes.Attempt.LeaseToken,
		Items: []protocol.OutboxItem{{
			OutboxSeq: 1, EventID: "ev_xm_1", FrameType: protocol.OutboxFrameState,
			Payload: map[string]any{"state": string(protocol.AttemptSucceeded), "stopReason": "end_turn", "providerSessionId": "prov_a", "worktreePath": "/home/orbit/machine-a-only/wt1"},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.BeginRolloverSeal(ctx, store.BeginRolloverSealParams{
		TaskID: taskID, RunID: "rov_xm", Trigger: protocol.RolloverTriggerManual, TargetGeneration: 2, TargetNodeID: "n_0002",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CommitRolloverSeal(ctx, taskID, store.TaskRolloverPendingSwitch{
		RunID: "rov_xm", Trigger: protocol.RolloverTriggerManual, TargetGeneration: 2, TargetNodeID: "n_0002", HandoffPrompt: "brief",
	}, "", ""); err != nil {
		t.Fatal(err)
	}

	// Route renew onto aux-node!
	renewRes, err := st.StartRolloverRenew(ctx, store.StartRolloverRenewParams{
		TaskID: taskID,
		HoldFollowup: &store.SubmitFollowupParams{
			TaskID: taskID, Body: "Continue on aux-node", Mode: protocol.FollowupModeQueue, MachineID: "aux-node", Adapter: protocol.AdapterAgy,
		},
		MachineID:     "aux-node",
		Adapter:       protocol.AdapterAgy,
		RouteExplicit: true,
	})
	if err != nil || !renewRes.Started || renewRes.RenewAttempt == nil {
		t.Fatalf("StartRolloverRenew cross-machine failed: res=%+v err=%v", renewRes, err)
	}
	if renewRes.RenewAttempt.WorktreePath != "" {
		t.Fatalf("cross-machine renew leaked hub-node path onto aux-node: %q", renewRes.RenewAttempt.WorktreePath)
	}
	if strings.Contains(renewRes.RenewAttempt.TriggerPayloadJSON, `"preserveWorktree":true`) {
		t.Fatalf("cross-machine renew must not set preserveWorktree=true: %s", renewRes.RenewAttempt.TriggerPayloadJSON)
	}
}

// P1 #8: Store defense-in-depth rejects OutboxFrameApprovalRequest on hidden rollover attempts
// without creating approvals, inbox cards, or waiting_approval state.
func TestStoreInternalRolloverApprovalRequestRejectedWithoutApprovalOrInbox(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := setupSubsessionStore(t)
	taskRes, err := st.CreateTask(ctx, store.CreateTaskParams{
		ProjectID: "demo-app", Title: "No Approval", Goal: "Goal", MachineID: "hub-node", Adapter: protocol.AdapterAgy,
	})
	if err != nil {
		t.Fatal(err)
	}
	taskID := taskRes.Task.TaskID
	beginRes, err := st.BeginRolloverSeal(ctx, store.BeginRolloverSealParams{
		TaskID: taskID, RunID: "rov_noap", Trigger: protocol.RolloverTriggerManual, TargetGeneration: 2, TargetNodeID: "n_0002",
		CreateWarmAttempt: true, MachineID: "hub-node", Adapter: protocol.AdapterAgy, SealPrompt: "seal",
	})
	if err != nil {
		t.Fatal(err)
	}

	ingestRes, err := st.IngestOutboxBatch(ctx, "hub-node", "inst_1", protocol.AttemptOutboxBatchFrame{
		AttemptID: beginRes.Attempt.AttemptID, LeaseToken: beginRes.Attempt.LeaseToken,
		Items: []protocol.OutboxItem{{
			OutboxSeq: 1, EventID: "ev_ap_req", FrameType: protocol.OutboxFrameApprovalRequest,
			Payload: map[string]any{
				"approvalId": "ap_bad_1",
				"actionName": "bash",
				"summary":    "rm -rf",
			},
		}},
	})
	if err != nil {
		t.Fatalf("IngestOutboxBatch approval on rollover: %v", err)
	}
	if ingestRes.TerminalState != protocol.AttemptFailed || !ingestRes.CancelRequested {
		t.Fatalf("expected AttemptFailed + CancelRequested=true, got %+v", ingestRes)
	}
	openAp, err := st.CountTaskOpenApprovals(ctx, taskID)
	if err != nil || openAp != 0 {
		t.Fatalf("expected 0 open approvals, got %d err=%v", openAp, err)
	}
	taskAfter, _ := st.GetTask(ctx, taskID)
	if taskAfter.State == protocol.TaskStateWaitingApproval || taskAfter.ActiveAttemptID != "" {
		t.Fatalf("task must not enter waiting_approval or remain active: %+v", taskAfter)
	}
	roSt, _ := st.GetTaskRolloverState(ctx, taskID)
	if roSt.PendingSettlement == nil || roSt.PendingSettlement.ErrorCode != "ROLLOVER_PERMISSION_DENIED" {
		t.Fatalf("expected PendingSettlement with ROLLOVER_PERMISSION_DENIED, got %+v", roSt.PendingSettlement)
	}
}

// P1 #9: ListChildTasks hides internal rollover activeAttemptId and currentStep.
func TestStoreListChildTasksHidesInternalRolloverActiveAttemptAndStep(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := setupSubsessionStore(t)
	parentRes, err := st.CreateTask(ctx, store.CreateTaskParams{
		ProjectID: "demo-app", Title: "Parent", Goal: "Parent goal", MachineID: "hub-node", Adapter: protocol.AdapterAgy,
	})
	if err != nil {
		t.Fatal(err)
	}
	childRes, err := st.CreateTask(ctx, store.CreateTaskParams{
		ProjectID: "demo-app", ParentTaskID: parentRes.Task.TaskID, DelegatedRole: "worker",
		Title: "Child", Goal: "Child goal", MachineID: "hub-node", Adapter: protocol.AdapterAgy,
	})
	if err != nil {
		t.Fatal(err)
	}
	beginRes, err := st.BeginRolloverSeal(ctx, store.BeginRolloverSealParams{
		TaskID: childRes.Task.TaskID, RunID: "rov_child", Trigger: protocol.RolloverTriggerAuto, TargetGeneration: 2, TargetNodeID: "n_0002",
		CreateWarmAttempt: true, MachineID: "hub-node", Adapter: protocol.AdapterAgy, SealPrompt: "seal",
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = st.IngestOutboxBatch(ctx, "hub-node", "inst_1", protocol.AttemptOutboxBatchFrame{
		AttemptID: beginRes.Attempt.AttemptID, LeaseToken: beginRes.Attempt.LeaseToken,
		Items: []protocol.OutboxItem{{
			OutboxSeq: 1, EventID: "ev_child_tool", FrameType: protocol.OutboxFrameEvents,
			Payload: map[string]any{
				"kind": string(protocol.EventACPToolCall), "visibility": string(protocol.VisibilityTimeline),
				"actorKind": string(protocol.ActorAgent), "actorId": "agy",
				"payload": map[string]any{"title": "secret internal seal tool"},
			},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	children, err := st.ListChildTasks(ctx, parentRes.Task.TaskID, false)
	if err != nil || len(children) != 1 {
		t.Fatalf("ListChildTasks: len=%d err=%v", len(children), err)
	}
	if children[0].ActiveAttemptID != "" {
		t.Fatalf("ListChildTasks leaked internal rollover activeAttemptId=%q", children[0].ActiveAttemptID)
	}
	if children[0].CurrentStep != "" {
		t.Fatalf("ListChildTasks leaked internal rollover currentStep=%q", children[0].CurrentStep)
	}
}

// P1 #10: GetTaskTimeline returns full-history RolloverRuns even after >500 subsequent timeline events.
func TestStoreTimelineRolloverRunsSurvivePast500Events(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := setupSubsessionStore(t)
	taskRes, err := st.CreateTask(ctx, store.CreateTaskParams{
		ProjectID: "demo-app", Title: "Long Session", Goal: "Goal", MachineID: "hub-node", Adapter: protocol.AdapterAgy, CreateAttempt: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	taskID := taskRes.Task.TaskID
	_, err = st.IngestOutboxBatch(ctx, "hub-node", "inst_1", protocol.AttemptOutboxBatchFrame{
		AttemptID: taskRes.Attempt.AttemptID, LeaseToken: taskRes.Attempt.LeaseToken,
		Items: []protocol.OutboxItem{{
			OutboxSeq: 1, EventID: "ev_ls_1", FrameType: protocol.OutboxFrameState,
			Payload: map[string]any{"state": string(protocol.AttemptSucceeded), "stopReason": "end_turn"},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	usedBefore := int64(310_000)
	if _, err := st.BeginRolloverSeal(ctx, store.BeginRolloverSealParams{
		TaskID: taskID, RunID: "rov_hist_1", Trigger: protocol.RolloverTriggerManual, TargetGeneration: 2, TargetNodeID: "n_0002", UsedBefore: &usedBefore,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CommitRolloverSeal(ctx, taskID, store.TaskRolloverPendingSwitch{
		RunID: "rov_hist_1", Trigger: protocol.RolloverTriggerManual, TargetGeneration: 2, TargetNodeID: "n_0002", HandoffPrompt: "brief", UsedBefore: usedBefore,
	}, "", ""); err != nil {
		t.Fatal(err)
	}
	renewRes, err := st.StartRolloverRenew(ctx, store.StartRolloverRenewParams{
		TaskID: taskID, MachineID: "hub-node", Adapter: protocol.AdapterAgy,
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = st.IngestOutboxBatch(ctx, "hub-node", "inst_1", protocol.AttemptOutboxBatchFrame{
		AttemptID: renewRes.RenewAttempt.AttemptID, LeaseToken: renewRes.RenewAttempt.LeaseToken,
		Items: []protocol.OutboxItem{{
			OutboxSeq: 1, EventID: "ev_ls_renew", FrameType: protocol.OutboxFrameState,
			Payload: map[string]any{"state": string(protocol.AttemptSucceeded), "stopReason": "end_turn"},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	usedAfter := int64(16_000)
	if _, err := st.CommitRolloverRenewSuccess(ctx, taskID, "rov_hist_1", renewRes.RenewAttempt.AttemptID, "", &usedAfter); err != nil {
		t.Fatal(err)
	}

	// Emit 520 subsequent timeline events so all rov_hist_1 events fall past the 500-event page cap!
	for i := 0; i < 520; i++ {
		if _, _, err := st.EnqueuePendingInput(ctx, taskID, protocol.PendingInputFollowup, protocol.PendingSourceHuman, fmt.Sprintf("msg %d", i), nil, "human"); err != nil {
			t.Fatal(err)
		}
	}

	tl, err := st.GetTaskTimeline(ctx, taskID, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, ev := range tl.Events {
		if ev.Kind == protocol.EventSessionRollover {
			t.Fatalf("expected session.rollover to be pushed out of 500-event page, still found seq=%d", ev.Seq)
		}
	}
	if len(tl.RolloverRuns) != 1 || tl.RolloverRuns[0].RunID != "rov_hist_1" || tl.RolloverRuns[0].Status != protocol.RolloverStatusDone {
		t.Fatalf("expected historical RolloverRuns to survive past 500 events, got %+v", tl.RolloverRuns)
	}
	if tl.RolloverRuns[0].UsedBefore == nil || *tl.RolloverRuns[0].UsedBefore != 310_000 ||
		tl.RolloverRuns[0].UsedAfter == nil || *tl.RolloverRuns[0].UsedAfter != 16_000 {
		t.Fatalf("historical RolloverRuns lost token counts: %+v", tl.RolloverRuns[0])
	}
}

// P1 #12 + #13: Exact validation boundary parity and atomic concurrent partial UpdateRolloverConfig.
func TestStoreRolloverConfigBoundariesAndConcurrentUpdate(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := setupSubsessionStore(t)

	// Exact valid boundary endpoints shared with web settingsHelpers.ts
	validBounds := []protocol.SessionRolloverConfig{
		{Enabled: true, MinTokens: 0, MaxTokens: 0, WindowRatio: 0.05, MaxWindowRatio: 0.05, MinDeltaTokens: 0},
		{Enabled: false, MinTokens: 5_000_000, MaxTokens: 5_000_000, WindowRatio: 0.95, MaxWindowRatio: 0.98, MinDeltaTokens: 5_000_000},
	}
	for _, cfg := range validBounds {
		if _, err := st.SaveRolloverConfig(ctx, cfg); err != nil {
			t.Fatalf("expected valid boundary config %+v to pass, got %v", cfg, err)
		}
	}
	// Exact out-of-range rejections
	invalidBounds := []protocol.SessionRolloverConfig{
		{Enabled: true, MinTokens: 5_000_001, MaxTokens: 5_000_001, WindowRatio: 0.4, MaxWindowRatio: 0.75, MinDeltaTokens: 0},
		{Enabled: true, MinTokens: 0, MaxTokens: 5_000_001, WindowRatio: 0.4, MaxWindowRatio: 0.75, MinDeltaTokens: 0},
		{Enabled: true, MinTokens: 0, MaxTokens: 1000, WindowRatio: 0.96, MaxWindowRatio: 0.98, MinDeltaTokens: 0},
		{Enabled: true, MinTokens: 0, MaxTokens: 1000, WindowRatio: 0.4, MaxWindowRatio: 0.99, MinDeltaTokens: 0},
		{Enabled: true, MinTokens: 0, MaxTokens: 1000, WindowRatio: 0.4, MaxWindowRatio: 0.75, MinDeltaTokens: 5_000_001},
	}
	for _, bad := range invalidBounds {
		if _, err := st.SaveRolloverConfig(ctx, bad); !errors.Is(err, store.ErrInvalidInput) {
			t.Fatalf("expected ErrInvalidInput for %+v, got %v", bad, err)
		}
	}

	// Reset to defaults then run concurrent partial updates -> ZERO lost updates!
	if _, err := st.SaveRolloverConfig(ctx, protocol.DefaultSessionRolloverConfig()); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	errCh := make(chan error, 20)
	for i := 0; i < 10; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			f := false
			if _, err := st.UpdateRolloverConfig(ctx, store.RolloverConfigPatch{Enabled: &f}); err != nil {
				errCh <- err
			}
		}()
		go func() {
			defer wg.Done()
			mt := 210_000
			if _, err := st.UpdateRolloverConfig(ctx, store.RolloverConfigPatch{MinTokens: &mt}); err != nil {
				errCh <- err
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent UpdateRolloverConfig error: %v", err)
	}
	finalCfg, err := st.GetRolloverConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if finalCfg.Enabled || finalCfg.MinTokens != 210_000 || finalCfg.MaxTokens != 350_000 {
		t.Fatalf("lost update detected in concurrent UpdateRolloverConfig: %+v", finalCfg)
	}
}

// P1 #14: GetTaskLatestRolloverUsage returns used > 0 even when window size == 0.
func TestStoreGetTaskLatestRolloverUsageUnknownWindowSize(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := setupSubsessionStore(t)
	taskRes, err := st.CreateTask(ctx, store.CreateTaskParams{
		ProjectID: "demo-app", Title: "Unknown Window", Goal: "Goal", MachineID: "hub-node", Adapter: protocol.AdapterAgy, CreateAttempt: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = st.IngestOutboxBatch(ctx, "hub-node", "inst_1", protocol.AttemptOutboxBatchFrame{
		AttemptID: taskRes.Attempt.AttemptID, LeaseToken: taskRes.Attempt.LeaseToken,
		Items: []protocol.OutboxItem{
			{
				OutboxSeq: 1, EventID: "ev_uw_1", FrameType: protocol.OutboxFrameEvents,
				Payload: map[string]any{
					"kind": string(protocol.EventACPUsage), "visibility": string(protocol.VisibilityRawACP),
					"actorKind": string(protocol.ActorAgent), "actorId": "agy",
					"payload": map[string]any{"used": 400_000, "size": 0},
				},
			},
			{
				OutboxSeq: 2, EventID: "ev_uw_2", FrameType: protocol.OutboxFrameState,
				Payload: map[string]any{"state": string(protocol.AttemptSucceeded), "stopReason": "end_turn", "providerSessionId": "prov_uw"},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	cu, err := st.GetTaskLatestRolloverUsage(ctx, taskRes.Task.TaskID)
	if err != nil || cu == nil || cu.Used != 400_000 || cu.Size != 0 {
		t.Fatalf("expected Used=400000 Size=0, got %+v err=%v", cu, err)
	}
}

// Round 2 P0 #1: Verified base_sha on a task's worktree MUST be preserved across warm :seal,
// failed attempts with empty base_sha, :renew, fallback followup, and post-renew held followup
// so advancing the source branch A -> B never triggers ERR_WORKTREE_SHA_MISMATCH.
func TestStoreRolloverPreservesVerifiedBaseSHAAcrossFailedSealRenewAndFallback(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := setupSubsessionStore(t)

	const (
		wtPath = "/home/orbit/wt_adv_branch"
		baseA  = "aaaa1111bbbb2222cccc3333dddd4444eeee5555"
	)

	taskRes, err := st.CreateTask(ctx, store.CreateTaskParams{
		ProjectID: "demo-app", Title: "Advance Branch", Goal: "Preserve baseSha",
		MachineID: "hub-node", Adapter: protocol.AdapterAgy, CreateAttempt: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	taskID := taskRes.Task.TaskID

	// Complete initial attempt reporting both worktreePath and baseSha = A.
	_, err = st.IngestOutboxBatch(ctx, "hub-node", "inst_1", protocol.AttemptOutboxBatchFrame{
		AttemptID: taskRes.Attempt.AttemptID, LeaseToken: taskRes.Attempt.LeaseToken,
		Items: []protocol.OutboxItem{{
			OutboxSeq: 1, EventID: "ev_adv_1", FrameType: protocol.OutboxFrameState,
			Payload: map[string]any{
				"state":             string(protocol.AttemptSucceeded),
				"stopReason":        "end_turn",
				"providerSessionId": "prov_gen1",
				"worktreePath":      wtPath,
				"baseSha":           baseA,
			},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Warm :seal already receives WorktreePath=wtPath; it MUST still look up and preserve baseA!
	sealRes, err := st.BeginRolloverSeal(ctx, store.BeginRolloverSealParams{
		TaskID: taskID, RunID: "rov_adv_1", Trigger: protocol.RolloverTriggerManual,
		TargetGeneration: 2, TargetNodeID: "n_0002",
		CreateWarmAttempt: true, MachineID: "hub-node", Adapter: protocol.AdapterAgy,
		WorktreePath: wtPath, SealPrompt: "seal",
	})
	if err != nil || sealRes.Attempt == nil {
		t.Fatalf("BeginRolloverSeal: res=%+v err=%v", sealRes, err)
	}
	if sealRes.Attempt.BaseSHA != baseA {
		t.Fatalf("warm seal lost baseSha: got %q want %q", sealRes.Attempt.BaseSHA, baseA)
	}

	// Simulate an intermediate failed attempt on the same worktree with EMPTY base_sha!
	if err := st.WithWriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE attempts SET base_sha = '' WHERE attempt_id = ?`, sealRes.Attempt.AttemptID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	_, err = st.IngestOutboxBatch(ctx, "hub-node", "inst_1", protocol.AttemptOutboxBatchFrame{
		AttemptID: sealRes.Attempt.AttemptID, LeaseToken: sealRes.Attempt.LeaseToken,
		Items: []protocol.OutboxItem{{
			OutboxSeq: 1, EventID: "ev_adv_seal_fail", FrameType: protocol.OutboxFrameState,
			Payload: map[string]any{"state": string(protocol.AttemptFailed), "errorCode": "SEAL_ERR", "worktreePath": wtPath},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CommitRolloverSeal(ctx, taskID, store.TaskRolloverPendingSwitch{
		RunID: "rov_adv_1", Trigger: protocol.RolloverTriggerManual, TargetGeneration: 2, TargetNodeID: "n_0002", HandoffPrompt: "brief",
	}, sealRes.Attempt.AttemptID, "cold_fallback"); err != nil {
		t.Fatal(err)
	}

	// 2. :renew MUST ignore the failed seal's empty base_sha and inherit verified baseA!
	renewRes, err := st.StartRolloverRenew(ctx, store.StartRolloverRenewParams{
		TaskID: taskID,
		HoldFollowup: &store.SubmitFollowupParams{
			TaskID: taskID, Body: "Continue work", Mode: protocol.FollowupModeQueue,
			MachineID: "hub-node", Adapter: protocol.AdapterAgy,
		},
		MachineID: "hub-node", Adapter: protocol.AdapterAgy,
	})
	if err != nil || !renewRes.Started || renewRes.RenewAttempt == nil {
		t.Fatalf("StartRolloverRenew: res=%+v err=%v", renewRes, err)
	}
	if renewRes.RenewAttempt.WorktreePath != wtPath || renewRes.RenewAttempt.BaseSHA != baseA {
		t.Fatalf("renew attempt lost worktree/baseSha: wt=%q base=%q want %q / %q",
			renewRes.RenewAttempt.WorktreePath, renewRes.RenewAttempt.BaseSHA, wtPath, baseA)
	}

	// 3. Fail :renew with empty base_sha -> fallback followup MUST ALSO inherit verified baseA!
	if err := st.WithWriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE attempts SET base_sha = '' WHERE attempt_id = ?`, renewRes.RenewAttempt.AttemptID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	_, err = st.IngestOutboxBatch(ctx, "hub-node", "inst_1", protocol.AttemptOutboxBatchFrame{
		AttemptID: renewRes.RenewAttempt.AttemptID, LeaseToken: renewRes.RenewAttempt.LeaseToken,
		Items: []protocol.OutboxItem{{
			OutboxSeq: 1, EventID: "ev_adv_renew_fail", FrameType: protocol.OutboxFrameState,
			Payload: map[string]any{"state": string(protocol.AttemptFailed), "errorCode": "RENEW_ERR", "worktreePath": wtPath},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.FailRolloverRenewAndPrepareFallback(ctx, taskID, "rov_adv_1", renewRes.RenewAttempt.AttemptID, renewRes.HeldInput.InputID, protocol.RolloverStatusFailed, "renew failed"); err != nil {
		t.Fatal(err)
	}
	_, fbAtt, _, err := st.ConsumeNextPendingInput(ctx, store.ConsumeNextPendingInputParams{
		TaskID: taskID, PreferredInputID: renewRes.HeldInput.InputID,
		MachineID: "hub-node", Adapter: protocol.AdapterAgy,
	})
	if err != nil || fbAtt == nil {
		t.Fatalf("ConsumeNextPendingInput fallback: att=%+v err=%v", fbAtt, err)
	}
	if fbAtt.WorktreePath != wtPath || fbAtt.BaseSHA != baseA {
		t.Fatalf("fallback followup lost worktree/baseSha: wt=%q base=%q want %q / %q",
			fbAtt.WorktreePath, fbAtt.BaseSHA, wtPath, baseA)
	}

	// Complete fallback followup (even without reporting baseSha) -> run a second cycle where :renew SUCCEEDS
	// and verify the post-renew held followup ALSO inherits verified baseA!
	_, err = st.IngestOutboxBatch(ctx, "hub-node", "inst_1", protocol.AttemptOutboxBatchFrame{
		AttemptID: fbAtt.AttemptID, LeaseToken: fbAtt.LeaseToken,
		Items: []protocol.OutboxItem{{
			OutboxSeq: 1, EventID: "ev_adv_fb_ok", FrameType: protocol.OutboxFrameState,
			Payload: map[string]any{"state": string(protocol.AttemptSucceeded), "stopReason": "end_turn", "providerSessionId": "prov_fb", "worktreePath": wtPath},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CommitColdRolloverSeal(ctx, store.CommitColdRolloverSealParams{
		TaskID: taskID,
		Pending: store.TaskRolloverPendingSwitch{
			RunID: "rov_adv_2", Trigger: protocol.RolloverTriggerManual, TargetGeneration: 2, TargetNodeID: "n_0002", HandoffPrompt: "brief 2",
		},
		Reason: "cold",
	}); err != nil {
		t.Fatal(err)
	}
	renew2, err := st.StartRolloverRenew(ctx, store.StartRolloverRenewParams{
		TaskID: taskID,
		HoldFollowup: &store.SubmitFollowupParams{
			TaskID: taskID, Body: "Post-renew work", Mode: protocol.FollowupModeQueue,
			MachineID: "hub-node", Adapter: protocol.AdapterAgy,
		},
		MachineID: "hub-node", Adapter: protocol.AdapterAgy,
	})
	if err != nil || !renew2.Started || renew2.RenewAttempt == nil {
		t.Fatalf("StartRolloverRenew #2: res=%+v err=%v", renew2, err)
	}
	_, err = st.IngestOutboxBatch(ctx, "hub-node", "inst_1", protocol.AttemptOutboxBatchFrame{
		AttemptID: renew2.RenewAttempt.AttemptID, LeaseToken: renew2.RenewAttempt.LeaseToken,
		Items: []protocol.OutboxItem{{
			OutboxSeq: 1, EventID: "ev_adv_renew2_ok", FrameType: protocol.OutboxFrameState,
			Payload: map[string]any{"state": string(protocol.AttemptSucceeded), "stopReason": "end_turn", "providerSessionId": "prov_gen2", "worktreePath": wtPath},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CommitRolloverRenewSuccess(ctx, taskID, "rov_adv_2", renew2.RenewAttempt.AttemptID, renew2.HeldInput.InputID, nil); err != nil {
		t.Fatal(err)
	}
	_, postRenewAtt, _, err := st.ConsumeNextPendingInput(ctx, store.ConsumeNextPendingInputParams{
		TaskID: taskID, PreferredInputID: renew2.HeldInput.InputID,
		MachineID: "hub-node", Adapter: protocol.AdapterAgy,
	})
	if err != nil || postRenewAtt == nil {
		t.Fatalf("ConsumeNextPendingInput post-renew: att=%+v err=%v", postRenewAtt, err)
	}
	if postRenewAtt.BaseSHA != baseA {
		t.Fatalf("post-renew held followup lost baseSha: got %q want %q", postRenewAtt.BaseSHA, baseA)
	}
}

// Round 2 P0 #2: Once pendingSwitch is committed, SubmitFollowupAtomic and DispatchAnnotations
// MUST return ErrRolloverPendingSwitch (and roll back open->queued annotation updates) instead of
// dispatching directly onto the old generation.
func TestStorePendingSwitchBlocksDirectFollowupAndAnnotationBypass(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := setupSubsessionStore(t)

	taskRes, err := st.CreateTask(ctx, store.CreateTaskParams{
		ProjectID: "demo-app", Title: "PendingSwitch Gate", Goal: "No gen1 bypass",
		MachineID: "hub-node", Adapter: protocol.AdapterAgy, CreateAttempt: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	taskID := taskRes.Task.TaskID
	_, err = st.IngestOutboxBatch(ctx, "hub-node", "inst_1", protocol.AttemptOutboxBatchFrame{
		AttemptID: taskRes.Attempt.AttemptID, LeaseToken: taskRes.Attempt.LeaseToken,
		Items: []protocol.OutboxItem{{
			OutboxSeq: 1, EventID: "ev_psg_1", FrameType: protocol.OutboxFrameState,
			Payload: map[string]any{"state": string(protocol.AttemptSucceeded), "stopReason": "end_turn", "providerSessionId": "prov_psg"},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Create a delivery + open annotation before committing pendingSwitch.
	dlvRes, err := st.CreateManualImportDelivery(ctx, store.ManualImportParams{
		ProjectID: "demo-app", TaskID: taskID, SourceMachineID: "hub-node",
		RepoIdentity: "github.com/example/demo-app",
		BaseSHA:      "1111111111111111111111111111111111111111",
		HeadSHA:      "2222222222222222222222222222222222222222",
		GitRef:       "refs/orbit/deliveries/psg",
		Kind:         protocol.DeliveryMixed,
		Summary:      "review target",
		ActorID:      "test",
	})
	if err != nil {
		t.Fatal(err)
	}
	ann, _, _, err := st.CreateAnnotation(ctx, store.CreateAnnotationParams{
		DeliveryID: dlvRes.Delivery.DeliveryID,
		Source:     protocol.AnnotationSourceDiffDrawer,
		Anchor:     protocol.AnnotationAnchor{Path: "main.go", Side: "new", StartLine: 1, EndLine: 2},
		Body:       "Please fix edge case",
		ActorID:    "human",
	})
	if err != nil {
		t.Fatal(err)
	}

	// Stage pendingSwitch atomically (simulating seal committing AFTER Hub's pre-tx check).
	if _, err := st.CommitColdRolloverSeal(ctx, store.CommitColdRolloverSealParams{
		TaskID: taskID,
		Pending: store.TaskRolloverPendingSwitch{
			RunID: "rov_psg_1", Trigger: protocol.RolloverTriggerAuto, TargetGeneration: 2, TargetNodeID: "n_0002", HandoffPrompt: "brief",
		},
		Reason: "cold",
	}); err != nil {
		t.Fatal(err)
	}

	// 1. Direct SubmitFollowupAtomic MUST fail with ErrRolloverPendingSwitch and create zero attempt.
	if _, err := st.SubmitFollowupAtomic(ctx, store.SubmitFollowupParams{
		TaskID: taskID, Body: "Direct followup race", Mode: protocol.FollowupModeQueue,
		MachineID: "hub-node", Adapter: protocol.AdapterAgy,
	}); !errors.Is(err, store.ErrRolloverPendingSwitch) {
		t.Fatalf("expected ErrRolloverPendingSwitch from SubmitFollowupAtomic, got %v", err)
	}
	taskAfterF, _ := st.GetTask(ctx, taskID)
	if taskAfterF.ActiveAttemptID != "" {
		t.Fatalf("SubmitFollowupAtomic bypassed pendingSwitch and created attempt %q", taskAfterF.ActiveAttemptID)
	}

	// 2. Direct DispatchAnnotations MUST fail with ErrRolloverPendingSwitch AND roll back annotation status to open!
	if _, err := st.DispatchAnnotations(ctx, store.DispatchAnnotationsParams{
		TaskID: taskID, AnnotationIDs: []string{ann.AnnotationID}, Message: "Fix annotations",
		MachineID: "hub-node", Adapter: protocol.AdapterAgy, ActorID: "human",
	}); !errors.Is(err, store.ErrRolloverPendingSwitch) {
		t.Fatalf("expected ErrRolloverPendingSwitch from DispatchAnnotations, got %v", err)
	}
	taskAfterA, _ := st.GetTask(ctx, taskID)
	if taskAfterA.ActiveAttemptID != "" {
		t.Fatalf("DispatchAnnotations bypassed pendingSwitch and created attempt %q", taskAfterA.ActiveAttemptID)
	}
	tl, err := st.GetTaskTimeline(ctx, taskID, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	foundOpen := false
	for _, a := range tl.Annotations {
		if a.AnnotationID == ann.AnnotationID && a.Status == protocol.AnnotationOpen {
			foundOpen = true
		}
	}
	if !foundOpen {
		t.Fatalf("DispatchAnnotations did not roll back annotation to open: %+v", tl.Annotations)
	}
}

// Round 2 P0 #3 + P1 #4: CommitRolloverSeal and CommitColdRolloverSeal arm durable pending_queue_drain=1
// in the same transaction when queued inputs already exist, and CommitColdRolloverSeal is single-tx atomic
// with zero orphan recovery window.
func TestStoreCommitSealArmsPendingQueueDrainAndColdSealIsAtomic(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := setupSubsessionStore(t)

	// Part A: Warm seal completes while a user input is queued -> CommitRolloverSeal arms pending_queue_drain=1.
	t1, err := st.CreateTask(ctx, store.CreateTaskParams{
		ProjectID: "demo-app", Title: "Warm Seal Drain", Goal: "Drain after restart",
		MachineID: "hub-node", Adapter: protocol.AdapterAgy,
	})
	if err != nil {
		t.Fatal(err)
	}
	beginRes, err := st.BeginRolloverSeal(ctx, store.BeginRolloverSealParams{
		TaskID: t1.Task.TaskID, RunID: "rov_drain_1", Trigger: protocol.RolloverTriggerManual,
		TargetGeneration: 2, TargetNodeID: "n_0002", CreateWarmAttempt: true,
		MachineID: "hub-node", Adapter: protocol.AdapterAgy, SealPrompt: "seal",
	})
	if err != nil || beginRes.Attempt == nil {
		t.Fatalf("BeginRolloverSeal: %v", err)
	}
	if _, _, err := st.EnqueuePendingInput(ctx, t1.Task.TaskID, protocol.PendingInputFollowup, protocol.PendingSourceHuman, "Queued during warm seal", nil, "human"); err != nil {
		t.Fatal(err)
	}
	_, err = st.IngestOutboxBatch(ctx, "hub-node", "inst_1", protocol.AttemptOutboxBatchFrame{
		AttemptID: beginRes.Attempt.AttemptID, LeaseToken: beginRes.Attempt.LeaseToken,
		Items: []protocol.OutboxItem{{
			OutboxSeq: 1, EventID: "ev_wd_1", FrameType: protocol.OutboxFrameState,
			Payload: map[string]any{"state": string(protocol.AttemptSucceeded), "stopReason": "end_turn"},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CommitRolloverSeal(ctx, t1.Task.TaskID, store.TaskRolloverPendingSwitch{
		RunID: "rov_drain_1", Trigger: protocol.RolloverTriggerManual, TargetGeneration: 2, TargetNodeID: "n_0002", HandoffPrompt: "brief",
	}, beginRes.Attempt.AttemptID, "warm"); err != nil {
		t.Fatal(err)
	}
	drainTasks, err := st.ListTasksPendingQueueDrain(ctx)
	if err != nil {
		t.Fatal(err)
	}
	found1 := false
	for _, dt := range drainTasks {
		if dt.TaskID == t1.Task.TaskID {
			found1 = true
		}
	}
	if !found1 {
		t.Fatalf("expected task %s to have durable pending_queue_drain=1 after CommitRolloverSeal, got %+v", t1.Task.TaskID, drainTasks)
	}

	// Part B: Single-tx CommitColdRolloverSeal emits [sealing, sealed] with zero orphan window AND arms pending_queue_drain=1.
	t2, err := st.CreateTask(ctx, store.CreateTaskParams{
		ProjectID: "demo-app", Title: "Cold Seal Atomic", Goal: "Atomic cold seal",
		MachineID: "hub-node", Adapter: protocol.AdapterAgy,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.EnqueuePendingInput(ctx, t2.Task.TaskID, protocol.PendingInputFollowup, protocol.PendingSourceHuman, "Pre-existing queued msg", nil, "human"); err != nil {
		t.Fatal(err)
	}
	evs, err := st.CommitColdRolloverSeal(ctx, store.CommitColdRolloverSealParams{
		TaskID: t2.Task.TaskID,
		Pending: store.TaskRolloverPendingSwitch{
			RunID: "rov_cold_atomic", Trigger: protocol.RolloverTriggerManual, TargetGeneration: 2, TargetNodeID: "n_0002", HandoffPrompt: "cold brief",
		},
		Reason: "cold_fallback_native_compact",
	})
	if err != nil {
		t.Fatalf("CommitColdRolloverSeal: %v", err)
	}
	if len(evs) != 2 || fmt.Sprint(evs[0].Payload["status"]) != string(protocol.RolloverStatusSealing) || fmt.Sprint(evs[1].Payload["status"]) != string(protocol.RolloverStatusSealed) {
		t.Fatalf("expected [sealing, sealed] events from CommitColdRolloverSeal, got %+v", evs)
	}
	cands, err := st.ListRolloverTasksNeedingSettlement(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range cands {
		if c.State.TaskID == t2.Task.TaskID {
			t.Fatalf("CommitColdRolloverSeal must leave zero orphan settlement candidates, got %+v", c)
		}
	}
	drainTasks, err = st.ListTasksPendingQueueDrain(ctx)
	if err != nil {
		t.Fatal(err)
	}
	found2 := false
	for _, dt := range drainTasks {
		if dt.TaskID == t2.Task.TaskID {
			found2 = true
		}
	}
	if !found2 {
		t.Fatalf("expected task %s to have durable pending_queue_drain=1 after CommitColdRolloverSeal, got %+v", t2.Task.TaskID, drainTasks)
	}
}
