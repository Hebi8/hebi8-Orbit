package store_test

import (
	"context"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

func TestSteerVsCancelAndLeasedCancelPersistence(t *testing.T) {
	t.Parallel()
	s := openTestStore(t)
	ctx := context.Background()

	// Part A: Steer intent triggers AutoConsumeQueue + SteerInputID on cancelled; normal cancel keeps queue paused.
	cr, _ := s.CreateTask(ctx, store.CreateTaskParams{
		ProjectID: "proj-a", Goal: "steer test", MachineID: "hub-node", Adapter: protocol.AdapterAgy,
		CreateAttempt: true, LeaseTTLMs: 45000,
	})
	tid := cr.Task.TaskID
	att1 := cr.Attempt
	if err := s.BindAttemptRunnerInstance(ctx, att1.AttemptID, "run_b9"); err != nil {
		t.Fatal(err)
	}

	// Atomic followup while busy -> enqueues
	f1, err := s.SubmitFollowupAtomic(ctx, store.SubmitFollowupParams{
		TaskID: tid, Body: "msg1", Mode: protocol.FollowupModeQueue,
		MachineID: "hub-node", Adapter: protocol.AdapterAgy, ActorID: "human", LeaseTTLMs: 45000,
	})
	if err != nil || f1.PendingInput == nil || f1.Attempt != nil {
		t.Fatalf("expected queued while busy, got %+v err=%v", f1, err)
	}
	f2, err := s.SubmitFollowupAtomic(ctx, store.SubmitFollowupParams{
		TaskID: tid, Body: "msg2-steer", Mode: protocol.FollowupModeQueue,
		MachineID: "hub-node", Adapter: protocol.AdapterAgy, ActorID: "human", LeaseTTLMs: 45000,
	})
	if err != nil || f2.PendingInput == nil {
		t.Fatal(err)
	}
	// Steer f2 -> persists cancel_reason_kind='steer' and steer_input_id=f2
	_, cancelAtt, _, err := s.SteerPendingInput(ctx, tid, f2.PendingInput.InputID, "human")
	if err != nil || cancelAtt == nil || cancelAtt.AttemptID != att1.AttemptID {
		t.Fatalf("SteerPendingInput failed: att=%+v err=%v", cancelAtt, err)
	}
	// When att1 reaches cancelled -> AutoConsumeQueue=true and SteerInputID=f2!
	resSteer, err := s.IngestOutboxBatch(ctx, "hub-node", "run_b9", protocol.AttemptOutboxBatchFrame{
		AttemptID: att1.AttemptID, LeaseToken: att1.LeaseToken,
		Items: []protocol.OutboxItem{
			{OutboxSeq: 1, EventID: "b9_steer_cancel", FrameType: protocol.OutboxFrameState, Payload: map[string]any{"state": "cancelled"}},
		},
	})
	if err != nil || !resSteer.AutoConsumeQueue || resSteer.SteerInputID != f2.PendingInput.InputID {
		t.Fatalf("expected steer cancelled to auto-consume %s, got %+v err=%v", f2.PendingInput.InputID, resSteer, err)
	}
	popped, att2, _, err := s.ConsumeNextPendingInput(ctx, store.ConsumeNextPendingInputParams{
		TaskID: tid, PreferredInputID: resSteer.SteerInputID, MachineID: "hub-node", Adapter: protocol.AdapterAgy, LeaseTTLMs: 45000,
	})
	if err != nil || popped == nil || popped.InputID != f2.PendingInput.InputID || att2 == nil {
		t.Fatalf("expected steer consume to pop f2, got popped=%+v att=%+v err=%v", popped, att2, err)
	}

	// Part B (B10): Cancel dispatched leased att2 with forceImmediate=false -> persists cancel_requested=1,
	// returned in RenewMachineLeases & ReconcileRunnerHello AbortAttemptIDs, and when cancelled does NOT auto-consume f1!
	ok, err := s.TryBindAttemptDispatched(ctx, att2.AttemptID, "run_b9")
	if err != nil || !ok {
		t.Fatalf("TryBindAttemptDispatched failed: ok=%v err=%v", ok, err)
	}
	cancelRes, err := s.CancelTaskActiveAttempt(ctx, tid, "human", "human stop", false)
	if err != nil || cancelRes.Attempt.AttemptID == "" || cancelRes.Attempt.State != protocol.AttemptLeased {
		t.Fatalf("expected leased cancel to stay leased with cancel_requested=1 until runner confirms, got %+v err=%v", cancelRes, err)
	}
	if !cancelRes.Attempt.CancelRequested {
		t.Fatalf("expected CancelRequested=true persisted on leased attempt")
	}
	cancelIDs, err := s.RenewMachineLeases(ctx, "hub-node", "run_b9", []protocol.LiveAttemptLease{
		{AttemptID: att2.AttemptID, LeaseToken: att2.LeaseToken},
	}, nil, nil, time.Now().UnixMilli(), 45000)
	if err != nil || len(cancelIDs) != 1 || cancelIDs[0] != att2.AttemptID {
		t.Fatalf("expected RenewMachineLeases to return cancelAttemptIDs=[%s], got %v err=%v", att2.AttemptID, cancelIDs, err)
	}
	recHello, err := s.ReconcileRunnerHello(ctx, protocol.RunnerHelloFrame{
		MachineID: "hub-node", RunnerInstanceID: "run_b9",
		LiveAttempts: []protocol.LiveAttemptInfo{{AttemptID: att2.AttemptID, LeaseToken: att2.LeaseToken, State: protocol.AttemptLeased}},
	}, 45000)
	if err != nil || len(recHello.Reconcile.AbortAttemptIDs) != 1 || recHello.Reconcile.AbortAttemptIDs[0] != att2.AttemptID {
		t.Fatalf("expected ReconcileRunnerHello AbortAttemptIDs=[%s], got %+v err=%v", att2.AttemptID, recHello.Reconcile.AbortAttemptIDs, err)
	}
	resHumanCancel, err := s.IngestOutboxBatch(ctx, "hub-node", "run_b9", protocol.AttemptOutboxBatchFrame{
		AttemptID: att2.AttemptID, LeaseToken: att2.LeaseToken,
		Items: []protocol.OutboxItem{
			{OutboxSeq: 1, EventID: "b9_human_cancel", FrameType: protocol.OutboxFrameState, Payload: map[string]any{"state": "cancelled"}},
		},
	})
	if err != nil || resHumanCancel.AutoConsumeQueue {
		t.Fatalf("human cancel MUST NOT auto-consume queued f1, got %+v err=%v", resHumanCancel, err)
	}
}
