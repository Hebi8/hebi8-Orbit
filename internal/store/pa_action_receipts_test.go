package store_test

import (
	"context"
	"errors"
	"testing"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

func TestAtomicPAIdempotencyReplayAndParamConflict(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openTestStore(t)
	_, _, _ = setupRealMirror(t, s, "proj-a")
	cr, _ := s.CreateTask(ctx, store.CreateTaskParams{
		ProjectID: "proj-a", Goal: "cancel me", MachineID: "hub-node", Adapter: protocol.AdapterAgy,
		CreateAttempt: true, LeaseTTLMs: 45000,
	})
	spec := &store.PAActionIdempotencySpec{Key: "pa_k_cancel_1", Action: "cancel_task", ParamHash: "hash_a"}
	c1, err := s.CancelTaskActiveAttemptWithIdempotency(ctx, cr.Task.TaskID, "pa:default", "stop", false, spec)
	if err != nil || c1.ReplayedReceipt != nil || !c1.CancelledNow {
		t.Fatalf("first atomic cancel failed: %+v err=%v", c1, err)
	}
	// Start a NEW attempt on the same task, then replay the SAME cancel key -> MUST replay old receipt and NOT cancel Attempt 2!
	_, att2, _, err := s.CreateNextAttempt(ctx, store.CreateNextAttemptParams{
		TaskID: cr.Task.TaskID, MachineID: "hub-node", Adapter: protocol.AdapterAgy, TriggerKind: protocol.TriggerFollowup, Prompt: "turn 2", LeaseTTLMs: 45000,
	})
	if err != nil {
		t.Fatal(err)
	}
	c2, err := s.CancelTaskActiveAttemptWithIdempotency(ctx, cr.Task.TaskID, "pa:default", "stop", false, spec)
	if err != nil || c2.ReplayedReceipt == nil {
		t.Fatalf("expected atomic replay of first cancel receipt, got %+v err=%v", c2, err)
	}
	att2Now, _ := s.GetAttemptRecord(ctx, att2.AttemptID)
	if att2Now.State != protocol.AttemptLeased || att2Now.CancelRequested {
		t.Fatalf("replayed cancel_task MUST NOT touch Attempt 2! got state=%s cancelReq=%v", att2Now.State, att2Now.CancelRequested)
	}
	// Same key with DIFFERENT param hash -> ErrConflict!
	_, err = s.CancelTaskActiveAttemptWithIdempotency(ctx, cr.Task.TaskID, "pa:default", "other", false, &store.PAActionIdempotencySpec{
		Key: "pa_k_cancel_1", Action: "cancel_task", ParamHash: "hash_different",
	})
	if !errors.Is(err, store.ErrConflict) {
		t.Fatalf("expected ErrConflict on idempotency param mismatch, got %v", err)
	}
}
