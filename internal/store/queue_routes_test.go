package store_test

import (
	"context"
	"database/sql"
	"testing"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

func TestQueuePayloadCannotOverrideExecutionRouteAndValidatesFinalRoute(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openTestStore(t)
	_, _, _ = setupRealMirror(t, s, "proj-a")
	cr, err := s.CreateTask(ctx, store.CreateTaskParams{
		ProjectID: "proj-a", Goal: "route trust", MachineID: "hub-node", Adapter: protocol.AdapterAgy,
		CreateAttempt: false,
	})
	if err != nil {
		t.Fatal(err)
	}
	tid := cr.Task.TaskID
	pi, _, err := s.EnqueuePendingInput(ctx, tid, protocol.PendingInputFollowup, protocol.PendingSourceHuman, "normal text", map[string]any{
		"machineId":             "evil-node",
		"adapter":               "ssh_deploy",
		"worktreePath":          "/etc",
		"pinnedInputDelivery":   true,
		"reviewInputDeliveryId": "dlv_review",
	}, "human")
	if err != nil {
		t.Fatal(err)
	}
	if _, leaked := pi.Payload["machineId"]; leaked {
		t.Fatalf("reserved routing key machineId was not stripped from user payload: %+v", pi.Payload)
	}
	if _, leaked := pi.Payload["pinnedInputDelivery"]; leaked || pi.Payload["reviewInputDeliveryId"] != "dlv_review" {
		t.Fatalf("unexpected sanitized payload: %+v", pi.Payload)
	}
	// Even direct DB tampering of payload_json must be ignored by ConsumeNextPendingInput!
	_ = s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec(`UPDATE task_pending_inputs SET payload_json = '{"prompt":"tampered","machineId":"evil-node","adapter":"claude","worktreePath":"/etc"}' WHERE input_id = ?`, pi.InputID)
		return err
	})
	validatorCalled := false
	_, att, _, err := s.ConsumeNextPendingInput(ctx, store.ConsumeNextPendingInputParams{
		TaskID: tid, MachineID: "hub-node", Adapter: protocol.AdapterAgy, LeaseTTLMs: 45000,
		ValidateRoute: func(machineID string, adapter protocol.Adapter, anchor *protocol.ProjectAnchorConfig, actorKind protocol.ActorKind) error {
			validatorCalled = true
			if machineID != "hub-node" || adapter != protocol.AdapterAgy {
				t.Fatalf("tampered payload affected final route: machine=%s adapter=%s", machineID, adapter)
			}
			return nil
		},
	})
	if err != nil || !validatorCalled || att == nil || att.MachineID != "hub-node" || att.Adapter != protocol.AdapterAgy || att.WorktreePath == "/etc" {
		t.Fatalf("unexpected consume result: validator=%v att=%+v err=%v", validatorCalled, att, err)
	}
}

func TestNormalQueuedFollowupResolvesLatestD2AtConsumeTime(t *testing.T) {
	t.Parallel()
	testQueuedDelivery(t, false)
}

func TestQueuedAnnotationsFollowLatestDelivery(t *testing.T) {
	t.Parallel()
	testQueuedDelivery(t, true)
}

func testQueuedDelivery(t *testing.T, annotations bool) {
	t.Helper()
	ctx := context.Background()
	s := openTestStore(t)
	mirrorPath, workRepo, baseSHA := setupRealMirror(t, s, "proj-a")
	head1 := pushMirrorCommit(t, mirrorPath, workRepo, "dlv_new2_d1", "package main\n// d1\nfunc main() {}\n")
	head2 := pushMirrorCommit(t, mirrorPath, workRepo, "dlv_new2_d2", "package main\n// d2\nfunc main() {}\n")

	cr, _ := s.CreateTask(ctx, store.CreateTaskParams{
		ProjectID: "proj-a", Goal: "round 1", MachineID: "hub-node", Adapter: protocol.AdapterAgy,
		BaseSHA: baseSHA, CreateAttempt: true, LeaseTTLMs: 45000,
	})
	tid := cr.Task.TaskID
	att1 := cr.Attempt
	_ = s.BindAttemptRunnerInstance(ctx, att1.AttemptID, "run_n2")
	_, err := s.IngestOutboxBatch(ctx, "hub-node", "run_n2", protocol.AttemptOutboxBatchFrame{
		AttemptID: att1.AttemptID, LeaseToken: att1.LeaseToken,
		Items: []protocol.OutboxItem{
			{OutboxSeq: 1, EventID: "n2_d1", FrameType: protocol.OutboxFrameDeliveryPublished, Payload: map[string]any{"deliveryId": "dlv_new2_d1", "baseSha": baseSHA, "headSha": head1, "gitRef": "refs/orbit/deliveries/dlv_new2_d1", "summary": "D1"}},
			{OutboxSeq: 2, EventID: "n2_s1", FrameType: protocol.OutboxFrameState, Payload: map[string]any{"state": "succeeded", "worktreePath": workRepo}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	// Start Round 2 (while latestDeliveryId == D1)
	f2, err := s.SubmitFollowupAtomic(ctx, store.SubmitFollowupParams{
		TaskID: tid, Body: "round 2", Mode: protocol.FollowupModeQueue,
		MachineID: "hub-node", Adapter: protocol.AdapterAgy, LeaseTTLMs: 45000,
	})
	if err != nil || f2.Attempt == nil {
		t.Fatalf("expected round 2 attempt: %+v err=%v", f2, err)
	}
	att2 := f2.Attempt
	if att2.PinnedInputDelivery || att2.InputDeliveryID != "dlv_new2_d1" || att2.WorktreePath != workRepo || att2.BaseSHA != baseSHA {
		t.Fatalf("direct followup lost its worktree base or delivery: %+v", att2)
	}
	_ = s.BindAttemptRunnerInstance(ctx, att2.AttemptID, "run_n2")

	if annotations {
		ann, _, _, err := s.CreateAnnotation(ctx, store.CreateAnnotationParams{
			DeliveryID: att2.InputDeliveryID, Source: protocol.AnnotationSourceDiffDrawer,
			Anchor: protocol.AnnotationAnchor{Path: "main.go", StartLine: 1}, Body: "Handle reconnect",
		})
		if err != nil {
			t.Fatal(err)
		}
		res, err := s.DispatchAnnotations(ctx, store.DispatchAnnotationsParams{
			TaskID: tid, MachineID: "hub-node", Adapter: protocol.AdapterAgy, AnnotationIDs: []string{ann.AnnotationID},
		})
		if err != nil || res.PendingInput == nil {
			t.Fatalf("queue annotations: %+v, %v", res, err)
		}
	} else {
		// While Round 2 is RUNNING, user queues a normal followup (no pinned delivery)
		f3, err := s.SubmitFollowupAtomic(ctx, store.SubmitFollowupParams{
			TaskID: tid, Body: "round 3 queued", Mode: protocol.FollowupModeQueue,
			MachineID: "hub-node", Adapter: protocol.AdapterAgy, LeaseTTLMs: 45000,
		})
		if err != nil || f3.PendingInput == nil {
			t.Fatalf("expected queued f3: %+v err=%v", f3, err)
		}
	}
	// Now Round 2 publishes D2 and succeeds!
	_, err = s.IngestOutboxBatch(ctx, "hub-node", "run_n2", protocol.AttemptOutboxBatchFrame{
		AttemptID: att2.AttemptID, LeaseToken: att2.LeaseToken,
		Items: []protocol.OutboxItem{
			{OutboxSeq: 1, EventID: "n2_d2", FrameType: protocol.OutboxFrameDeliveryPublished, Payload: map[string]any{"deliveryId": "dlv_new2_d2", "baseSha": head1, "headSha": head2, "gitRef": "refs/orbit/deliveries/dlv_new2_d2", "summary": "D2"}},
			{OutboxSeq: 2, EventID: "n2_s2", FrameType: protocol.OutboxFrameState, Payload: map[string]any{"state": "succeeded", "baseSha": head1, "worktreePath": workRepo}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	// B9 check: durable pending_queue_drain=1 must be visible BEFORE consume!
	drains, err := s.ListTasksPendingQueueDrain(ctx)
	if err != nil || len(drains) != 1 || drains[0].TaskID != tid {
		t.Fatalf("expected durable pending_queue_drain for %s, got %+v err=%v", tid, drains, err)
	}
	// Consume queued f3 -> MUST resolve InputDeliveryID == D2, NOT stale D1!
	_, att3, _, err := s.ConsumeNextPendingInput(ctx, store.ConsumeNextPendingInputParams{
		TaskID: tid, MachineID: "hub-node", Adapter: protocol.AdapterAgy, LeaseTTLMs: 45000,
	})
	if err != nil || att3 == nil || att3.PinnedInputDelivery || att3.InputDeliveryID != "dlv_new2_d2" {
		t.Fatalf("expected round 3 InputDeliveryID=dlv_new2_d2, got %+v err=%v", att3, err)
	}
	if annotations && att3.TriggerKind != protocol.TriggerAnnotationBatch {
		t.Fatalf("expected annotation batch, got %s", att3.TriggerKind)
	}
	if att3.WorktreePath != workRepo || att3.BaseSHA != head1 {
		t.Fatalf("queued followup lost the last verified base: %+v", att3)
	}
}

func TestVirtualChildTaskPreservesWorkerTaskIDAcrossConsumes(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openTestStore(t)
	_, _, _ = setupRealMirror(t, s, "proj-a")
	parent, _ := s.CreateTask(ctx, store.CreateTaskParams{
		ProjectID: "proj-a", Title: "Parent", Goal: "coord", MachineID: "hub-node", Adapter: protocol.AdapterAgy,
	})
	child, _ := s.CreateTask(ctx, store.CreateTaskParams{
		ProjectID: "proj-a", ParentTaskID: parent.Task.TaskID, Title: "worker-alpha", Goal: "sub", MachineID: "hub-node", Adapter: protocol.AdapterAgy,
	})
	msg1, _, err := s.PostBoardMessage(ctx, parent.Task.TaskID, "human", "@worker-alpha", "first ping", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.MarkBoardMessageConsumed(ctx, parent.Task.TaskID, msg1.MessageID, msg1.Seq, "worker-alpha"); err != nil {
		t.Fatal(err)
	}
	// Subsequent lookup by display name MUST still carry WorkerTaskID == child.Task.TaskID!
	resolved, err := s.ResolveBoardTarget(ctx, parent.Task.TaskID, "@worker-alpha")
	if err != nil || resolved == nil || resolved.WorkerTaskID != child.Task.TaskID {
		t.Fatalf("expected persisted WorkerTaskID=%s after first consume, got %+v err=%v", child.Task.TaskID, resolved, err)
	}
}
