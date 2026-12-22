package store_test

import (
	"testing"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

func TestWakeRunsBindExactDeliveryAndSpawnAttempts(t *testing.T) {
	t.Parallel()
	s := openTestStore(t)
	ctx := t.Context()
	create := func(key, actor string) store.CreateTaskResult {
		t.Helper()
		result, err := s.CreateTask(ctx, store.CreateTaskParams{
			ProjectID: "proj-a", Goal: "Run queued work", MachineID: "hub-node", Adapter: protocol.AdapterAgy,
			CreateAttempt: true, IdempotencyKey: key, ActorKind: protocol.ActorSystem, ActorID: actor,
		})
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	a := create("bus_wake:fanout:f:10", "bus:spawn:feed_alert")
	b := create("bus_wake:fanout:m:11", "bus:spawn:direct_message")
	create("bus_wake:fanout:m:12", "other")
	if _, err := s.WriteDB().ExecContext(ctx, `
  INSERT INTO pa_action_receipts (idempotency_key,action,param_hash,result_json,created_at)
  VALUES ('bus_wake:direct','bus_wake',?,'{}',1)
 `, a.Attempt.AttemptID); err != nil {
		t.Fatal(err)
	}
	keys := []store.WakeRunKey{
		{TicketID: "direct", MailboxID: "task:" + a.Task.TaskID, Key: "bus_wake:direct"},
		{TicketID: "mismatch", MailboxID: "task:" + b.Task.TaskID, Key: "bus_wake:direct"},
		{TicketID: "missing", MailboxID: "task:" + b.Task.TaskID, Key: "bus_wake:missing"},
	}
	for _, suffix := range []string{"f:10", "m:11", "m:12"} {
		keys = append(keys, store.WakeRunKey{TicketID: "fanout", MailboxID: "spawn:proj-a", Key: "bus_wake:fanout:" + suffix})
	}
	got, err := s.BusWakeRuns(ctx, keys)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || len(got["direct"]) != 1 || got["direct"][0].AttemptID != a.Attempt.AttemptID || len(got["fanout"]) != 2 {
		t.Fatalf("invalid projection: %+v", got)
	}
}
