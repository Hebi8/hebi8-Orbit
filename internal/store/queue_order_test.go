package store_test

import (
	"context"
	"testing"

	_ "github.com/ncruces/go-sqlite3/driver"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

func TestPendingQueueOrderSteerDeleteAndAutoConsume(t *testing.T) {
	t.Parallel()
	s := openTestStore(t)
	ctx := context.Background()

	res, err := s.CreateTask(ctx, store.CreateTaskParams{
		ProjectID:     "proj-a",
		Goal:          "Initial goal",
		MachineID:     "hub-node",
		Adapter:       protocol.AdapterAgy,
		CreateAttempt: false,
	})
	if err != nil {
		t.Fatal(err)
	}
	tid := res.Task.TaskID

	i1, _, err := s.EnqueuePendingInput(ctx, tid, protocol.PendingInputFollowup, protocol.PendingSourceHuman, "first", nil, "human")
	if err != nil {
		t.Fatal(err)
	}
	i2, _, err := s.EnqueuePendingInput(ctx, tid, protocol.PendingInputFollowup, protocol.PendingSourceHuman, "second", nil, "human")
	if err != nil {
		t.Fatal(err)
	}
	i3, _, err := s.EnqueuePendingInput(ctx, tid, protocol.PendingInputFollowup, protocol.PendingSourceHuman, "third", nil, "human")
	if err != nil {
		t.Fatal(err)
	}

	// Edit i2
	edited, _, err := s.UpdatePendingInput(ctx, tid, i2.InputID, "second-edited", nil, "human")
	if err != nil || edited.Body != "second-edited" {
		t.Fatalf("UpdatePendingInput failed: %+v err=%v", edited, err)
	}

	// Reorder to [i3, i1, i2]
	reordered, _, err := s.ReorderPendingInputs(ctx, tid, []string{i3.InputID, i1.InputID, i2.InputID}, "human")
	if err != nil || len(reordered) != 3 || reordered[0].InputID != i3.InputID || reordered[2].InputID != i2.InputID {
		t.Fatalf("unexpected reorder result: %+v err=%v", reordered, err)
	}

	// Steer i2 to front -> [i2, i3, i1]
	if _, _, _, err := s.SteerPendingInput(ctx, tid, i2.InputID, "human"); err != nil {
		t.Fatal(err)
	}
	// Delete i3
	if _, err := s.DeletePendingInput(ctx, tid, i3.InputID, "human"); err != nil {
		t.Fatal(err)
	}

	// Auto-consume head -> must pop i2 ("second-edited")!
	popped, att, _, err := s.ConsumeNextPendingInput(ctx, store.ConsumeNextPendingInputParams{
		TaskID:    tid,
		MachineID: "hub-node",
		Adapter:   protocol.AdapterAgy,
	})
	if err != nil || popped == nil || att == nil {
		t.Fatalf("ConsumeNextPendingInput failed: popped=%+v att=%+v err=%v", popped, att, err)
	}
	if popped.InputID != i2.InputID || popped.State != protocol.PendingInputDispatched || popped.DispatchedAttemptID != att.AttemptID {
		t.Fatalf("expected i2 dispatched, got %+v", popped)
	}

	remaining, err := s.ListPendingInputs(ctx, tid)
	if err != nil || len(remaining) != 1 || remaining[0].InputID != i1.InputID {
		t.Fatalf("expected only i1 remaining queued, got %+v err=%v", remaining, err)
	}
}

func TestQueuedHumanTextPrecedesAutomationInArrivalOrder(t *testing.T) {
	t.Parallel()
	s := openTestStore(t)
	ctx := t.Context()
	task, err := s.CreateTask(ctx, store.CreateTaskParams{ProjectID: "proj-a", Goal: "work", MachineID: "hub-node", Adapter: protocol.AdapterAgy})
	if err != nil {
		t.Fatal(err)
	}
	for i, source := range []protocol.PendingInputSource{protocol.PendingSourceSystem, protocol.PendingSourceAgent, protocol.PendingSourceHuman, protocol.PendingSourceHuman} {
		if _, _, err = s.EnqueuePendingInput(ctx, task.Task.TaskID, protocol.PendingInputFollowup, source, string(rune('a'+i)), nil, "actor"); err != nil {
			t.Fatal(err)
		}
	}
	items, err := s.ListPendingInputs(ctx, task.Task.TaskID)
	if err != nil || len(items) != 4 {
		t.Fatalf("%v %v", items, err)
	}
	for i, want := range []string{"c", "d", "a", "b"} {
		if items[i].Body != want || items[i].Position != i+1 {
			t.Fatalf("queue order: %+v", items)
		}
	}
}
