package store

import (
	"encoding/json"
	"testing"

	"github.com/Hebi8/hebi8-Orbit/busd/internal/model"
)

func TestDeferredInputReadPreservesCursorAndOrdinaryReadAcks(t *testing.T) {
	t.Parallel()
	s, _ := openTestStore(t)
	ctx := t.Context()
	const mb = "task:demo"
	for _, m := range []model.SayRequest{
		{ToMailboxID: mb, FromMailboxID: "task:other", Body: "status"},
		{ToMailboxID: mb, FromMailboxID: "user", Priority: "urgent", Body: "correction", IdempotencyKey: "pending_input:one", Meta: json.RawMessage(`{"pending_input_id":"one"}`), NoWake: true},
		{ToMailboxID: mb, FromMailboxID: "user", Body: "reaction", IdempotencyKey: "reaction:one", NoWake: true},
	} {
		if _, err := s.SendDirectMessage(ctx, m); err != nil {
			t.Fatal(err)
		}
	}
	peek, err := s.ReadDirectMessages(ctx, model.ReadMessagesRequest{MailboxID: mb, Peek: true, Limit: 1})
	if err != nil || len(peek.Messages) != 1 || peek.Messages[0].Body != "status" {
		t.Fatalf("peek must stay chronological: %+v %v", peek, err)
	}
	page, err := s.ReadDirectMessages(ctx, model.ReadMessagesRequest{MailboxID: mb, HoldPending: true, Limit: 2})
	if err != nil || len(page.Messages) != 2 || page.Messages[0].Body != "correction" || page.Messages[1].Body != "status" || page.MarkedRead != 1 || page.RemainingUnread != 2 {
		t.Fatalf("priority read %+v %v", page, err)
	}
	next, err := s.ReadDirectMessages(ctx, model.ReadMessagesRequest{MailboxID: mb, Peek: true, AfterSeq: peek.Messages[0].MsgSeq})
	if err != nil || len(next.Messages) != 2 || next.Messages[0].Body != "correction" || next.Messages[1].Body != "reaction" {
		t.Fatalf("cursor lost deferred text: %+v %v", next, err)
	}
}
