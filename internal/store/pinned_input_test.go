package store_test

import (
	"testing"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

func TestExplicitInputDeliveryPinSurvivesRetry(t *testing.T) {
	s := openTestStore(t)
	ctx := t.Context()
	cr, err := s.CreateTask(ctx, store.CreateTaskParams{
		ProjectID: "proj-a", Goal: "review", MachineID: "hub-node", Adapter: protocol.AdapterAgy,
		InputDeliveryID: "dlv_fixed", CreateAttempt: true,
	})
	if err != nil || cr.Attempt == nil || !cr.Attempt.PinnedInputDelivery {
		t.Fatalf("initial pin: %+v, %v", cr.Attempt, err)
	}
	for i, trigger := range []protocol.TriggerKind{protocol.TriggerFollowup, protocol.TriggerRetry} {
		latest, input := "dlv_fixed", "dlv_fixed"
		if trigger == protocol.TriggerRetry {
			latest, input = "dlv_new", ""
		}
		if _, err := s.WriteDB().ExecContext(ctx, `
			UPDATE attempts SET state = 'failed' WHERE task_id = ?`, cr.Task.TaskID); err != nil {
			t.Fatal(err)
		}
		if _, err := s.WriteDB().ExecContext(ctx, `
			UPDATE tasks SET active_attempt_id = NULL, latest_delivery_id = ? WHERE task_id = ?`,
			latest, cr.Task.TaskID); err != nil {
			t.Fatal(err)
		}
		_, att, _, err := s.CreateNextAttempt(ctx, store.CreateNextAttemptParams{
			TaskID: cr.Task.TaskID, MachineID: "hub-node", Adapter: protocol.AdapterAgy,
			TriggerKind: trigger, InputDeliveryID: input, Prompt: "fix",
		})
		if err != nil || att.InputDeliveryID != "dlv_fixed" || !att.PinnedInputDelivery {
			t.Fatalf("turn %d %s: input=%q pinned=%v, %v", i+2, trigger, att.InputDeliveryID, att.PinnedInputDelivery, err)
		}
	}
}

func TestWorktreePinRequiresRebindingToMoveSession(t *testing.T) {
	s := openTestStore(t)
	ctx := t.Context()
	cr, err := s.CreateTask(ctx, store.CreateTaskParams{
		ProjectID: "proj-a", Goal: "review", MachineID: "hub-node", Adapter: protocol.AdapterAgy, CreateAttempt: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.IngestOutboxBatch(ctx, "hub-node", "runner", protocol.AttemptOutboxBatchFrame{
		AttemptID: cr.Attempt.AttemptID, LeaseToken: cr.Attempt.LeaseToken,
		Items: []protocol.OutboxItem{
			{OutboxSeq: 1, EventID: "running", FrameType: protocol.OutboxFrameState, Payload: map[string]any{
				"state": "running", "worktreePath": "/tmp/old", "providerSessionId": "old_sid",
			}},
			{OutboxSeq: 2, EventID: "failed", FrameType: protocol.OutboxFrameState, Payload: map[string]any{
				"state": "failed", "worktreePath": "/tmp/new",
			}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.GetAttemptRecord(ctx, cr.Attempt.AttemptID)
	if err != nil || got.ProviderSessionID != "" || got.SessionCWD != "/tmp/new" {
		t.Fatalf("sid=%q cwd=%q err=%v", got.ProviderSessionID, got.SessionCWD, err)
	}
}

func TestIdleFollowupOnlyPinsExplicitLatestDelivery(t *testing.T) {
	for _, tc := range []struct {
		name     string
		explicit bool
	}{{"implicit", false}, {"explicit", true}} {
		t.Run(tc.name, func(t *testing.T) {
			s := openTestStore(t)
			ctx := t.Context()
			dlv, err := s.CreateManualImportDelivery(ctx, store.ManualImportParams{
				ProjectID: "proj-a", DeliveryID: "dlv_review", SourceMachineID: "hub-node",
				GitRef: "refs/orbit/deliveries/dlv_review", Summary: "review target",
				BaseSHA: "1111111111111111111111111111111111111111", HeadSHA: "2222222222222222222222222222222222222222",
			})
			if err != nil {
				t.Fatal(err)
			}
			manual, err := s.GetAttemptRecord(ctx, dlv.Attempt.AttemptID)
			if err != nil || !manual.PinnedInputDelivery {
				t.Fatalf("manual import pin: %+v, %v", manual, err)
			}
			params := store.SubmitFollowupParams{
				TaskID: dlv.Task.TaskID, Body: "review", MachineID: "hub-node", Adapter: protocol.AdapterAgy,
				PayloadExtra:  map[string]any{"pinnedInputDelivery": true},
				DesiredConfig: map[string]string{"model": "demo"},
			}
			if tc.explicit {
				params.InputDeliveryID = dlv.Delivery.DeliveryID
			}
			res, err := s.SubmitFollowupAtomic(ctx, params)
			if err != nil || res.Attempt == nil || res.Attempt.InputDeliveryID != dlv.Delivery.DeliveryID ||
				res.Attempt.PinnedInputDelivery != tc.explicit || res.Attempt.DesiredConfig["model"] != "demo" || len(params.DesiredConfig) != 1 {
				t.Fatalf("explicit=%v attempt=%+v err=%v", tc.explicit, res.Attempt, err)
			}
		})
	}
}

func TestDeliveryPinMigrationDefaultsExistingAttemptsToUnpinned(t *testing.T) {
	s := openTestStore(t)
	ctx := t.Context()
	cr, err := s.CreateTask(ctx, store.CreateTaskParams{
		ProjectID: "proj-a", Goal: "existing", MachineID: "hub-node", Adapter: protocol.AdapterAgy, CreateAttempt: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.WriteDB().ExecContext(ctx, `ALTER TABLE attempts DROP COLUMN pinned_input_delivery;`); err != nil {
		t.Fatal(err)
	}
	path := s.Path()
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := store.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	got, err := reopened.GetAttemptRecord(ctx, cr.Attempt.AttemptID)
	if err != nil || got.PinnedInputDelivery {
		t.Fatalf("migrated pin=%v, err=%v", got.PinnedInputDelivery, err)
	}
}

func TestWorktreePinEvidenceRequiresPreparedPriorAttempt(t *testing.T) {
	s := openTestStore(t)
	ctx := t.Context()
	cr, err := s.CreateTask(ctx, store.CreateTaskParams{
		ProjectID: "proj-a", Goal: "review", MachineID: "hub-node", Adapter: protocol.AdapterAgy,
		InputDeliveryID: "dlv_fixed", CreateAttempt: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	target := *cr.Attempt
	target.WorktreePath = "/tmp/review"
	for _, tc := range []struct {
		id, state, code string
		want            bool
	}{
		{"att_next", "leased", "", false},
		{"att_next", "failed", "WORKTREE_PREPARE_FAILED", false},
		{cr.Attempt.AttemptID, "failed", "ACP_PROMPT_FAILED", false},
		{"att_next", "failed", "ACP_PROMPT_FAILED", true},
	} {
		if _, err := s.WriteDB().ExecContext(ctx, "UPDATE attempts SET worktree_path=?, state=?, error_code=? WHERE attempt_id=?", target.WorktreePath, tc.state, tc.code, cr.Attempt.AttemptID); err != nil {
			t.Fatal(err)
		}
		target.AttemptID = tc.id
		if got, err := s.WorktreeCarriesVerifiedDelivery(ctx, target); err != nil || got != tc.want {
			t.Fatalf("%+v: got %v, %v", tc, got, err)
		}
	}
}

func TestQueueFollowupKeepsWorktreeWithinRoute(t *testing.T) {
	for _, tc := range []struct {
		name, loc, part string
		iso             protocol.LocationIsolation
	}{
		{"location", "other", "app", protocol.IsolationWorktree},
		{"part", "local", "other", protocol.IsolationWorktree},
		{"isolation", "local", "app", protocol.IsolationInPlace},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := openTestStore(t)
			ctx := t.Context()
			cr, err := s.CreateTask(ctx, store.CreateTaskParams{
				ProjectID: "proj-a", Goal: "start", MachineID: "hub-node", Adapter: protocol.AdapterAgy,
				LocationID: "local", PartID: "app", Isolation: protocol.IsolationWorktree, CreateAttempt: true,
			})
			if err != nil {
				t.Fatal(err)
			}
			_, err = s.IngestOutboxBatch(ctx, "hub-node", "runner", protocol.AttemptOutboxBatchFrame{
				AttemptID: cr.Attempt.AttemptID, LeaseToken: cr.Attempt.LeaseToken,
				Items: []protocol.OutboxItem{{OutboxSeq: 1, EventID: "done", FrameType: protocol.OutboxFrameState, Payload: map[string]any{
					"state": "succeeded", "worktreePath": "/tmp/old", "providerSessionId": "sid",
				}}},
			})
			if err != nil {
				t.Fatal(err)
			}
			res, err := s.SubmitFollowupAtomic(ctx, store.SubmitFollowupParams{
				TaskID: cr.Task.TaskID, Body: "switch", MachineID: "hub-node", Adapter: protocol.AdapterAgy,
				LocationID: tc.loc, PartID: tc.part, Isolation: tc.iso, RouteExplicit: true,
			})
			a := res.Attempt
			if err != nil || a == nil || a.WBSessionID == cr.Attempt.WBSessionID || a.SessionCWD != "" || a.WorktreePath != "" || a.ProviderSessionID != "" {
				t.Fatalf("cross-route session: %+v, %v", a, err)
			}
		})
	}
}
