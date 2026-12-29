package store

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-Orbit/busd/internal/model"
)

func strPtr(s string) *string { return &s }
func int64Ptr(v int64) *int64 { return &v }
func intPtr(v int) *int       { return &v }

func openTestStore(t *testing.T) (*Store, *atomic.Int64) {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "bus.db")
	st, err := Open(context.Background(), dbPath)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	var clockMs atomic.Int64
	clockMs.Store(time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC).UnixMilli())
	st.SetClock(func() time.Time {
		return time.UnixMilli(clockMs.Load()).UTC()
	})
	return st, &clockMs
}

func TestHealthCheckAndReadOnlyPool(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, _ := openTestStore(t)

	if err := st.HealthCheck(ctx); err != nil {
		t.Fatalf("expected healthy store, got %v", err)
	}

	// Verify RO pool truly enforces query_only(1).
	if _, err := st.ReadDB().ExecContext(ctx, `INSERT INTO topics (topic_id, kind, title, description, created_at, updated_at) VALUES ('bad', 'custom', '', '', 1, 1)`); err == nil {
		t.Fatalf("expected write on read-only pool to fail")
	}

	// Verify HealthCheck fails after Close.
	if err := st.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
	if err := st.HealthCheck(ctx); err == nil {
		t.Fatalf("expected HealthCheck to fail on closed store")
	}
}

func TestInvariant1_RunningAndDetachedToIdleUnreadZeroLoss(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, clock := openTestStore(t)

	// Mailbox 1: auto wake policy, starts running.
	_, err := st.UpsertMailbox(ctx, model.UpsertMailboxRequest{
		MailboxID:  "task:m1",
		HostKind:   strPtr(model.HostKindOrbit),
		HostID:     strPtr("orbit-hub"),
		Presence:   strPtr(model.PresenceRunning),
		WakePolicy: strPtr(model.WakePolicyAuto),
	})
	if err != nil {
		t.Fatalf("upsert m1: %v", err)
	}

	// Message arrives while running: must stay unread and NOT emit a wake ticket immediately.
	say1, err := st.SendDirectMessage(ctx, model.SayRequest{
		ToMailboxID:   "task:m1",
		FromMailboxID: "user",
		Body:          "stop and check edge case",
	})
	if err != nil {
		t.Fatalf("say while running: %v", err)
	}
	if say1.WakeTicketID != "" {
		t.Fatalf("expected no immediate wake ticket while running, got %q", say1.WakeTicketID)
	}

	tickets, err := st.ListWakeTickets(ctx, "orbit-hub", "task:m1", "all", 10)
	if err != nil || len(tickets) != 0 {
		t.Fatalf("expected 0 wake tickets while running, got %d (err=%v)", len(tickets), err)
	}

	// Transition running -> idle: must atomically create reason=turn_end_unread wake ticket at now.
	clock.Add(500)
	presResp, err := st.UpdatePresence(ctx, model.UpdatePresenceRequest{
		MailboxID: "task:m1",
		Presence:  model.PresenceIdle,
	})
	if err != nil {
		t.Fatalf("update presence running->idle: %v", err)
	}
	if presResp.WakeTicket == nil {
		t.Fatalf("expected turn_end_unread wake ticket on running->idle")
	}
	if presResp.WakeTicket.Reason != model.WakeReasonTurnEndUnread {
		t.Fatalf("expected reason=%s, got %s", model.WakeReasonTurnEndUnread, presResp.WakeTicket.Reason)
	}
	if presResp.WakeTicket.AvailableAtMs != clock.Load() {
		t.Fatalf("expected immediate available_at_ms=%d, got %d", clock.Load(), presResp.WakeTicket.AvailableAtMs)
	}
	if len(presResp.WakeTicket.MsgIDs) != 1 || presResp.WakeTicket.MsgIDs[0] != say1.Message.MsgID {
		t.Fatalf("unexpected ticket msg_ids: %v", presResp.WakeTicket.MsgIDs)
	}

	// Mailbox 2: detached -> idle with wake_policy=urgent_only.
	_, err = st.UpsertMailbox(ctx, model.UpsertMailboxRequest{
		MailboxID:  "task:m2",
		HostID:     strPtr("orbit-hub"),
		Presence:   strPtr(model.PresenceDetached),
		WakePolicy: strPtr(model.WakePolicyUrgentOnly),
	})
	if err != nil {
		t.Fatalf("upsert m2: %v", err)
	}
	_, err = st.SendDirectMessage(ctx, model.SayRequest{
		ToMailboxID:   "task:m2",
		FromMailboxID: "peer",
		Priority:      model.PriorityNormal,
		Body:          "normal note",
	})
	if err != nil {
		t.Fatalf("say normal to detached m2: %v", err)
	}
	p2a, err := st.UpdatePresence(ctx, model.UpdatePresenceRequest{
		MailboxID: "task:m2",
		Presence:  model.PresenceIdle,
	})
	if err != nil {
		t.Fatalf("m2 detached->idle: %v", err)
	}
	if p2a.WakeTicket != nil {
		t.Fatalf("expected no wake ticket for urgent_only with only normal unread")
	}

	// Now go detached again, send an urgent message, then transition detached -> idle.
	_, _ = st.UpdatePresence(ctx, model.UpdatePresenceRequest{MailboxID: "task:m2", Presence: model.PresenceDetached})
	_, err = st.SendDirectMessage(ctx, model.SayRequest{
		ToMailboxID:   "task:m2",
		FromMailboxID: "user",
		Priority:      model.PriorityUrgent,
		Body:          "urgent fix needed",
	})
	if err != nil {
		t.Fatalf("say urgent to detached m2: %v", err)
	}
	p2b, err := st.UpdatePresence(ctx, model.UpdatePresenceRequest{
		MailboxID: "task:m2",
		Presence:  model.PresenceIdle,
	})
	if err != nil {
		t.Fatalf("m2 detached->idle urgent: %v", err)
	}
	if p2b.WakeTicket == nil || p2b.WakeTicket.Reason != model.WakeReasonTurnEndUnread || p2b.WakeTicket.Priority != model.PriorityUrgent {
		t.Fatalf("expected urgent turn_end_unread ticket, got %+v", p2b.WakeTicket)
	}

	// Mailbox 3: passive never creates wake tickets.
	_, _ = st.UpsertMailbox(ctx, model.UpsertMailboxRequest{
		MailboxID:  "task:m3",
		HostID:     strPtr("orbit-hub"),
		Presence:   strPtr(model.PresenceRunning),
		WakePolicy: strPtr(model.WakePolicyPassive),
	})
	_, _ = st.SendDirectMessage(ctx, model.SayRequest{ToMailboxID: "task:m3", FromMailboxID: "user", Priority: model.PriorityUrgent, Body: "ping"})
	p3, err := st.UpdatePresence(ctx, model.UpdatePresenceRequest{MailboxID: "task:m3", Presence: model.PresenceIdle})
	if err != nil || p3.WakeTicket != nil {
		t.Fatalf("expected passive mailbox to never emit wake ticket, got %+v (err=%v)", p3.WakeTicket, err)
	}
}

func TestInvariant2_SlidingDebounceAndReadCancelsWake(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, clock := openTestStore(t)

	_, err := st.UpsertMailbox(ctx, model.UpsertMailboxRequest{
		MailboxID:  "task:coalesce",
		HostID:     strPtr("orbit-hub"),
		Presence:   strPtr(model.PresenceIdle),
		DebounceMs: int64Ptr(1200),
	})
	if err != nil {
		t.Fatalf("upsert: %v", err)
	}

	t0 := clock.Load()
	r1, err := st.SendDirectMessage(ctx, model.SayRequest{ToMailboxID: "task:coalesce", FromMailboxID: "user", Body: "msg 1"})
	if err != nil || r1.WakeTicketID == "" {
		t.Fatalf("send msg 1: resp=%+v err=%v", r1, err)
	}

	tickets, _ := st.ListWakeTickets(ctx, "orbit-hub", "task:coalesce", "pending", 10)
	if len(tickets) != 1 || tickets[0].AvailableAtMs != t0+1200 {
		t.Fatalf("expected 1 ticket at %d, got %+v", t0+1200, tickets)
	}

	// Slide window with msg 2 at t0+800 -> available_at_ms = t0+2000.
	clock.Store(t0 + 800)
	r2, err := st.SendDirectMessage(ctx, model.SayRequest{ToMailboxID: "task:coalesce", FromMailboxID: "user", Body: "msg 2"})
	if err != nil || r2.WakeTicketID != r1.WakeTicketID {
		t.Fatalf("expected msg 2 to coalesce into ticket %s, got %s (err=%v)", r1.WakeTicketID, r2.WakeTicketID, err)
	}
	tickets, _ = st.ListWakeTickets(ctx, "orbit-hub", "task:coalesce", "pending", 10)
	if len(tickets) != 1 || tickets[0].AvailableAtMs != t0+2000 || len(tickets[0].MsgIDs) != 2 {
		t.Fatalf("expected coalesced ticket at %d with 2 msgs, got %+v", t0+2000, tickets)
	}

	// Slide repeatedly past max coalesce cap (t0 + 5000): must clamp at t0 + 5000.
	clock.Store(t0 + 4500)
	_, err = st.SendDirectMessage(ctx, model.SayRequest{ToMailboxID: "task:coalesce", FromMailboxID: "user", Body: "msg 3"})
	if err != nil {
		t.Fatalf("send msg 3: %v", err)
	}
	tickets, _ = st.ListWakeTickets(ctx, "orbit-hub", "task:coalesce", "pending", 10)
	if len(tickets) != 1 || tickets[0].AvailableAtMs != t0+5000 || len(tickets[0].MsgIDs) != 3 {
		t.Fatalf("expected clamped available_at_ms=%d with 3 msgs, got %+v", t0+5000, tickets)
	}

	// Partial read (limit=1) leaves 2 unread -> pending ticket MUST remain pending!
	read1, err := st.ReadDirectMessages(ctx, model.ReadMessagesRequest{MailboxID: "task:coalesce", Limit: 1})
	if err != nil || read1.MarkedRead != 1 || read1.SkippedTickets != 0 || read1.RemainingUnread != 2 {
		t.Fatalf("unexpected partial read result: %+v err=%v", read1, err)
	}

	// Read remaining 2 unread -> pending ticket MUST be skipped (all_messages_read).
	read2, err := st.ReadDirectMessages(ctx, model.ReadMessagesRequest{MailboxID: "task:coalesce", Limit: 10})
	if err != nil || read2.MarkedRead != 2 || read2.SkippedTickets != 1 || read2.RemainingUnread != 0 {
		t.Fatalf("unexpected full read result: %+v err=%v", read2, err)
	}
	allTickets, _ := st.ListWakeTickets(ctx, "orbit-hub", "task:coalesce", "all", 10)
	if len(allTickets) != 1 || allTickets[0].State != model.WakeStateSkipped || allTickets[0].LastError != "all_items_consumed" {
		t.Fatalf("expected skipped(all_items_consumed), got %+v", allTickets)
	}

	// Urgent message snaps available_at_ms to now immediately, and a trailing normal msg doesn't delay it.
	t1 := clock.Add(1000)
	_, _ = st.SendDirectMessage(ctx, model.SayRequest{ToMailboxID: "task:coalesce", FromMailboxID: "user", Body: "normal first"})
	t2 := clock.Add(200)
	_, _ = st.SendDirectMessage(ctx, model.SayRequest{ToMailboxID: "task:coalesce", FromMailboxID: "user", Priority: model.PriorityUrgent, Body: "urgent now"})
	tickets, _ = st.ListWakeTickets(ctx, "orbit-hub", "task:coalesce", "pending", 10)
	if len(tickets) != 1 || tickets[0].Priority != model.PriorityUrgent || tickets[0].AvailableAtMs != t2 {
		t.Fatalf("expected urgent ticket immediately at %d (t1=%d), got %+v", t2, t1, tickets)
	}
	clock.Add(100)
	_, _ = st.SendDirectMessage(ctx, model.SayRequest{ToMailboxID: "task:coalesce", FromMailboxID: "user", Priority: model.PriorityNormal, Body: "trailing normal"})
	tickets, _ = st.ListWakeTickets(ctx, "orbit-hub", "task:coalesce", "pending", 10)
	if tickets[0].AvailableAtMs != t2 {
		t.Fatalf("trailing normal msg must not delay already-urgent ticket: expected %d, got %d", t2, tickets[0].AvailableAtMs)
	}
}

func TestInvariant3_HeadOfLineIsolationLeaseAndBackoff(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, clock := openTestStore(t)

	for _, id := range []string{"task:a", "task:b"} {
		_, err := st.UpsertMailbox(ctx, model.UpsertMailboxRequest{
			MailboxID:  id,
			HostID:     strPtr("orbit-hub"),
			Presence:   strPtr(model.PresenceIdle),
			DebounceMs: int64Ptr(0),
		})
		if err != nil {
			t.Fatalf("upsert %s: %v", id, err)
		}
	}

	// Send msg to task:a, claim it, verify a second msg creates a second pending ticket
	// that CANNOT be leased while ticket 1 is still leased!
	_, _ = st.SendDirectMessage(ctx, model.SayRequest{ToMailboxID: "task:a", FromMailboxID: "user", Body: "a1"})
	claimed1, err := st.ClaimWakeTickets(ctx, model.ClaimWakeRequest{HostID: "orbit-hub", LeaseOwner: "hub-1", Limit: 10, LeaseMs: 5000})
	if err != nil || len(claimed1) != 1 || claimed1[0].MailboxID != "task:a" {
		t.Fatalf("expected 1 ticket for task:a, got %+v (err=%v)", claimed1, err)
	}

	// While task:a ticket 1 is leased, send a2 (creates pending ticket 2 for task:a) and b1 (for task:b).
	_, _ = st.SendDirectMessage(ctx, model.SayRequest{ToMailboxID: "task:a", FromMailboxID: "user", Body: "a2"})
	_, _ = st.SendDirectMessage(ctx, model.SayRequest{ToMailboxID: "task:b", FromMailboxID: "user", Body: "b1"})

	claimed2, err := st.ClaimWakeTickets(ctx, model.ClaimWakeRequest{HostID: "orbit-hub", LeaseOwner: "hub-1", Limit: 10, LeaseMs: 5000})
	if err != nil || len(claimed2) != 1 || claimed2[0].MailboxID != "task:b" {
		t.Fatalf("expected ONLY task:b claimed while task:a has active lease, got %+v (err=%v)", claimed2, err)
	}

	// Wrong lease owner cannot ack.
	if _, err := st.AckWakeTicket(ctx, model.AckWakeRequest{TicketID: claimed2[0].TicketID, LeaseOwner: "other-hub", LeaseSeq: claimed2[0].LeaseSeq}); !errors.Is(err, ErrConflict) {
		t.Fatalf("expected ErrConflict on wrong lease_owner ack, got %v", err)
	}
	if _, err := st.AckWakeTicket(ctx, model.AckWakeRequest{TicketID: claimed2[0].TicketID, LeaseOwner: "hub-1", LeaseSeq: claimed2[0].LeaseSeq}); err != nil {
		t.Fatalf("ack task:b: %v", err)
	}

	// Verify full ComputeNackBackoffMs exponential curve: 1s, 2s, 4s, ..., 60s cap.
	for att, exp := range []int64{1000, 2000, 4000, 8000, 16000, 32000, 60000, 60000} {
		if got := ComputeNackBackoffMs(att+1, 0); got != exp {
			t.Fatalf("ComputeNackBackoffMs(%d, 0) = %d, want %d", att+1, got, exp)
		}
	}

	// NACK task:a ticket 1 for attempts 1..4 -> verify exponential backoff (1s, 2s, 4s, 8s)
	// and Per-Mailbox HoL isolation, then attempt 5 transitions to dead-letter ('failed')
	// and immediately releases task:a's secondary ticket!
	expectedBackoffs := []int64{1000, 2000, 4000, 8000}
	tidA := claimed1[0].TicketID
	curLeaseSeq := claimed1[0].LeaseSeq
	for i, exp := range expectedBackoffs {
		if i > 0 {
			// Advance clock to become eligible and re-claim.
			c, err := st.ClaimWakeTickets(ctx, model.ClaimWakeRequest{HostID: "orbit-hub", LeaseOwner: "hub-1", Limit: 10, LeaseMs: 5000})
			if err != nil || len(c) != 1 || c[0].TicketID != tidA {
				t.Fatalf("iter %d: expected reclaim of %s, got %+v (err=%v)", i, tidA, c, err)
			}
			curLeaseSeq = c[0].LeaseSeq
		}
		nowBefore := clock.Load()
		nacked, err := st.NackWakeTicket(ctx, model.NackWakeRequest{
			TicketID:   tidA,
			LeaseOwner: "hub-1",
			LeaseSeq:   curLeaseSeq,
			Error:      "needs_verification",
		})
		if err != nil {
			t.Fatalf("iter %d nack: %v", i, err)
		}
		if nacked.State != model.WakeStatePending {
			t.Fatalf("iter %d: expected pending state, got %s", i, nacked.State)
		}
		gotDelay := nacked.AvailableAtMs - nowBefore
		if gotDelay != exp {
			t.Fatalf("iter %d (attempts=%d): expected backoff %dms, got %dms", i, nacked.Attempts, exp, gotDelay)
		}

		// While task:a is in backoff, task:b MUST still be claimable immediately (no HoL starvation across mailboxes),
		// AND task:a's secondary ticket MUST NOT bypass task:a's own backoff!
		_, _ = st.SendDirectMessage(ctx, model.SayRequest{ToMailboxID: "task:b", FromMailboxID: "user", Body: fmt.Sprintf("b-during-backoff-%d", i)})
		cb, err := st.ClaimWakeTickets(ctx, model.ClaimWakeRequest{HostID: "orbit-hub", LeaseOwner: "hub-1", Limit: 10, LeaseMs: 5000})
		if err != nil || len(cb) != 1 || cb[0].MailboxID != "task:b" {
			t.Fatalf("iter %d: expected only task:b claimed during task:a backoff, got %+v (err=%v)", i, cb, err)
		}
		_, _ = st.AckWakeTicket(ctx, model.AckWakeRequest{TicketID: cb[0].TicketID, LeaseOwner: "hub-1", LeaseSeq: cb[0].LeaseSeq})

		clock.Add(exp)
	}

	// 5th attempt NACK -> dead-letter ('failed') and immediately release task:a's secondary ticket!
	cFifth, err := st.ClaimWakeTickets(ctx, model.ClaimWakeRequest{HostID: "orbit-hub", LeaseOwner: "hub-1", Limit: 10, LeaseMs: 5000})
	if err != nil || len(cFifth) != 1 || cFifth[0].TicketID != tidA || cFifth[0].Attempts != model.MaxWakeAttempts {
		t.Fatalf("expected 5th claim of %s (attempts=%d), got %+v (err=%v)", tidA, model.MaxWakeAttempts, cFifth, err)
	}
	dlq, err := st.NackWakeTicket(ctx, model.NackWakeRequest{
		TicketID:   tidA,
		LeaseOwner: "hub-1",
		LeaseSeq:   cFifth[0].LeaseSeq,
		Error:      "poison_pill_failure",
	})
	if err != nil {
		t.Fatalf("5th nack dead-letter: %v", err)
	}
	if dlq.State != model.WakeStateFailed {
		t.Fatalf("expected ticket %s to enter dead-letter state='failed' at attempts=%d, got %s", tidA, dlq.Attempts, dlq.State)
	}
	if dlq.LastError != "poison_pill_failure" {
		t.Fatalf("expected dead-letter last_error preserved, got %q", dlq.LastError)
	}

	// Secondary ticket on task:a MUST now be immediately claimable without HoL deadlock!
	reclaimed, err := st.ClaimWakeTickets(ctx, model.ClaimWakeRequest{HostID: "orbit-hub", LeaseOwner: "hub-1", Limit: 10, LeaseMs: 2000})
	if err != nil || len(reclaimed) != 1 || reclaimed[0].TicketID == tidA || reclaimed[0].MailboxID != "task:a" {
		t.Fatalf("expected secondary ticket on task:a released after dead-letter, got %+v (err=%v)", reclaimed, err)
	}
	nowBefore := clock.Load()
	nackedCustom, err := st.NackWakeTicket(ctx, model.NackWakeRequest{
		TicketID:     reclaimed[0].TicketID,
		LeaseOwner:   "hub-1",
		LeaseSeq:     reclaimed[0].LeaseSeq,
		RetryAfterMs: 90000,
	})
	if err != nil || nackedCustom.AvailableAtMs-nowBefore != 90000 {
		t.Fatalf("expected custom retry_after_ms=90000, got delta=%d err=%v", nackedCustom.AvailableAtMs-nowBefore, err)
	}

	// Advance past 90s, claim with short 2s lease, let lease expire without ack/nack, verify hub-2 reclaims it.
	clock.Add(90000)
	cExp, err := st.ClaimWakeTickets(ctx, model.ClaimWakeRequest{HostID: "orbit-hub", LeaseOwner: "hub-1", Limit: 10, LeaseMs: 2000})
	if err != nil || len(cExp) != 1 {
		t.Fatalf("claim before lease expiry: %+v err=%v", cExp, err)
	}
	clock.Add(2000)
	cStolen, err := st.ClaimWakeTickets(ctx, model.ClaimWakeRequest{HostID: "orbit-hub", LeaseOwner: "hub-2", Limit: 10, LeaseMs: 5000})
	if err != nil || len(cStolen) != 1 || cStolen[0].TicketID != cExp[0].TicketID || cStolen[0].LeaseOwner != "hub-2" {
		t.Fatalf("expected expired lease reclaim by hub-2, got %+v (err=%v)", cStolen, err)
	}
}

func TestNoWakeDirectMessagesAndIdempotentScheduleCreate(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, _ := openTestStore(t)

	_, _ = st.UpsertMailbox(ctx, model.UpsertMailboxRequest{
		MailboxID:  "task:silent",
		HostID:     strPtr("orbit-hub"),
		Presence:   strPtr(model.PresenceIdle),
		DebounceMs: int64Ptr(0),
	})
	// 1. Silent direct message (NoWake=true) on idle mailbox creates NO wake ticket.
	sayRes, err := st.SendDirectMessage(ctx, model.SayRequest{
		ToMailboxID:   "task:silent",
		FromMailboxID: "user",
		Body:          "broadcast announcement",
		NoWake:        true,
	})
	if err != nil {
		t.Fatalf("send no_wake direct message: %v", err)
	}
	if sayRes.WakeTicketID != "" {
		t.Fatalf("expected empty wake_ticket_id for no_wake message, got %q", sayRes.WakeTicketID)
	}
	claimed, err := st.ClaimWakeTickets(ctx, model.ClaimWakeRequest{HostID: "orbit-hub", LeaseOwner: "hub-1", Limit: 10})
	if err != nil || len(claimed) != 0 {
		t.Fatalf("expected 0 wake tickets for no_wake message, got %+v err=%v", claimed, err)
	}

	// 2. Running -> idle transition must NOT create turn_end_unread wake ticket for no_wake messages.
	_, _ = st.UpdatePresence(ctx, model.UpdatePresenceRequest{MailboxID: "task:silent", Presence: model.PresenceRunning})
	updRes, err := st.UpdatePresence(ctx, model.UpdatePresenceRequest{MailboxID: "task:silent", Presence: model.PresenceIdle})
	if err != nil {
		t.Fatalf("update presence idle: %v", err)
	}
	if updRes.WakeTicket != nil {
		t.Fatalf("expected nil turn_end_unread wake ticket when only no_wake unread exists, got %+v", updRes.WakeTicket)
	}

	// 3. CreateSchedule idempotency via IdempotencyKey.
	s1, err := st.CreateSchedule(ctx, model.CreateScheduleRequest{
		OwnerMailboxID: "task:silent",
		IdempotencyKey: "spool:spl_01",
		TargetKind:     model.TargetKindDirect,
		TargetID:       "task:silent",
		RuleKind:       model.RuleKindOnce,
		DelaySec:       intPtr(60),
		Body:           "check status",
	})
	if err != nil {
		t.Fatalf("create schedule 1: %v", err)
	}
	s2, err := st.CreateSchedule(ctx, model.CreateScheduleRequest{
		OwnerMailboxID: "task:silent",
		IdempotencyKey: "spool:spl_01",
		TargetKind:     model.TargetKindDirect,
		TargetID:       "task:silent",
		RuleKind:       model.RuleKindOnce,
		DelaySec:       intPtr(60),
		Body:           "check status",
	})
	if err != nil {
		t.Fatalf("create schedule 2 (replay): %v", err)
	}
	if s1.ScheduleID != s2.ScheduleID {
		t.Fatalf("expected idempotent schedule replay to return same ID, got %s vs %s", s1.ScheduleID, s2.ScheduleID)
	}
}

func TestInvariant4_OneShotAtomicSelfCompleteIntervalAndCron(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, clock := openTestStore(t)

	_, _ = st.UpsertMailbox(ctx, model.UpsertMailboxRequest{
		MailboxID:  "task:sched",
		HostID:     strPtr("orbit-hub"),
		Presence:   strPtr(model.PresenceIdle),
		DebounceMs: int64Ptr(1200),
	})

	// 1. One-shot direct schedule due in 5s.
	onceSched, err := st.CreateSchedule(ctx, model.CreateScheduleRequest{
		OwnerMailboxID: "task:sched",
		TargetKind:     model.TargetKindDirect,
		TargetID:       "task:sched",
		RuleKind:       model.RuleKindOnce,
		DelaySec:       intPtr(5),
		Priority:       model.PriorityNormal,
		Title:          "Check deploy",
		Body:           "Verify deploy-vps status",
	})
	if err != nil {
		t.Fatalf("create once schedule: %v", err)
	}

	// Not due yet.
	fired, err := st.FireDueSchedules(ctx)
	if err != nil || fired != 0 {
		t.Fatalf("expected 0 fired before due, got %d err=%v", fired, err)
	}

	// Advance 5s and fire.
	clock.Add(5000)
	fired, err = st.FireDueSchedules(ctx)
	if err != nil || fired != 1 {
		t.Fatalf("expected 1 fired, got %d err=%v", fired, err)
	}

	// Verify schedule atomically marked completed with next_run_at = NULL.
	allScheds, err := st.ListSchedules(ctx, "task:sched", "", "all")
	if err != nil || len(allScheds) != 1 {
		t.Fatalf("list schedules: %+v err=%v", allScheds, err)
	}
	if allScheds[0].State != model.ScheduleStateCompleted || allScheds[0].NextRunAt != nil || allScheds[0].RunCount != 1 {
		t.Fatalf("expected completed once schedule with next_run_at=nil, got %+v", allScheds[0])
	}

	// Re-firing MUST NOT duplicate delivery.
	fired2, err := st.FireDueSchedules(ctx)
	if err != nil || fired2 != 0 {
		t.Fatalf("expected 0 fired on repeat, got %d err=%v", fired2, err)
	}

	// Verify direct message AND immediate timer wake ticket were created.
	claimed, err := st.ClaimWakeTickets(ctx, model.ClaimWakeRequest{HostID: "orbit-hub", LeaseOwner: "hub-1", Limit: 10})
	if err != nil || len(claimed) != 1 || claimed[0].Reason != model.WakeReasonTimer {
		t.Fatalf("expected 1 timer wake ticket, got %+v err=%v", claimed, err)
	}
	readResp, err := st.ReadDirectMessages(ctx, model.ReadMessagesRequest{MailboxID: "task:sched"})
	if err != nil || len(readResp.Messages) != 1 || readResp.Messages[0].FromMailboxID != "schedule:"+onceSched.ScheduleID {
		t.Fatalf("unexpected scheduled message: %+v err=%v", readResp.Messages, err)
	}

	// 2. Interval schedule with max_runs = 2 targeting topic.
	_, _ = st.UpsertSubscription(ctx, model.UpsertSubscriptionRequest{
		MailboxID: "task:sched",
		TopicID:   "timer:digest",
		WakeMode:  model.WakeModeNever,
	})
	_, err = st.CreateSchedule(ctx, model.CreateScheduleRequest{
		OwnerMailboxID: "task:sched",
		TargetKind:     model.TargetKindTopic,
		TargetID:       "timer:digest",
		RuleKind:       model.RuleKindInterval,
		IntervalSec:    intPtr(10),
		MaxRuns:        2,
		Title:          "Heartbeat",
		Body:           "Digest tick",
	})
	if err != nil {
		t.Fatalf("create interval schedule: %v", err)
	}
	clock.Add(10000)
	if n, err := st.FireDueSchedules(ctx); err != nil || n != 1 {
		t.Fatalf("interval run 1: n=%d err=%v", n, err)
	}
	clock.Add(10000)
	if n, err := st.FireDueSchedules(ctx); err != nil || n != 1 {
		t.Fatalf("interval run 2: n=%d err=%v", n, err)
	}
	clock.Add(10000)
	if n, err := st.FireDueSchedules(ctx); err != nil || n != 0 {
		t.Fatalf("interval should be completed after max_runs=2, got n=%d err=%v", n, err)
	}
	news, err := st.PullNews(ctx, model.PullNewsRequest{MailboxID: "task:sched", TopicID: "timer:digest"})
	if err != nil || len(news.Items) != 2 {
		t.Fatalf("expected 2 timer topic items, got %d err=%v", len(news.Items), err)
	}

	// 3. Cron schedule with timezone.
	cronSched, err := st.CreateSchedule(ctx, model.CreateScheduleRequest{
		OwnerMailboxID: "task:sched",
		TargetKind:     model.TargetKindTopic,
		TargetID:       "timer:digest",
		RuleKind:       model.RuleKindCron,
		CronExpr:       "*/15 * * * *",
		Timezone:       "UTC",
		Title:          "Quarter-hour tick",
		Body:           "cron body",
	})
	if err != nil || cronSched.NextRunAt == nil {
		t.Fatalf("create cron schedule: %+v err=%v", cronSched, err)
	}
	nextT := time.UnixMilli(*cronSched.NextRunAt).UTC()
	if nextT.Minute()%15 != 0 || !nextT.After(time.UnixMilli(clock.Load()).UTC()) {
		t.Fatalf("unexpected cron next_run_at: %s", nextT)
	}
}

func TestCronParser(t *testing.T) {
	t.Parallel()
	base := time.Date(2026, 6, 1, 10, 7, 30, 0, time.UTC) // Monday

	cases := []struct {
		expr string
		tz   string
		want string
	}{
		{"*/15 * * * *", "UTC", "2026-06-01T10:15:00Z"},
		{"0 9 * * 1-5", "UTC", "2026-06-02T09:00:00Z"},
		{"30 14 1,15 * *", "UTC", "2026-06-01T14:30:00Z"},
		{"0 0 * * 7", "UTC", "2026-06-07T00:00:00Z"},  // Sunday = 7
		{"0 0 29 2 *", "UTC", "2028-02-29T00:00:00Z"}, // Leap year
		{"0 9 * * *", "Asia/Tokyo", "2026-06-02T09:00:00+09:00"},
	}

	for _, tc := range cases {
		spec, err := ParseCron(tc.expr)
		if err != nil {
			t.Fatalf("ParseCron(%q) failed: %v", tc.expr, err)
		}
		loc, err := time.LoadLocation(tc.tz)
		if err != nil {
			t.Fatalf("LoadLocation(%q): %v", tc.tz, err)
		}
		got, err := spec.Next(base.In(loc))
		if err != nil {
			t.Fatalf("Next(%q) failed: %v", tc.expr, err)
		}
		if got.Format(time.RFC3339) != tc.want {
			t.Fatalf("cron %q (%s): got %s, want %s", tc.expr, tc.tz, got.Format(time.RFC3339), tc.want)
		}
	}

	for _, bad := range []string{"", "* * *", "60 * * * *", "* 24 * * *", "* * 0 * *", "*/0 * * * *", "5-2 * * * *"} {
		if _, err := ParseCron(bad); err == nil {
			t.Fatalf("expected ParseCron(%q) to fail", bad)
		}
	}
}

func TestInvariant5_LifecycleCascadeCleanup(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, _ := openTestStore(t)

	_, _ = st.UpsertMailbox(ctx, model.UpsertMailboxRequest{
		MailboxID:  "task:victim",
		HostID:     strPtr("orbit-hub"),
		Presence:   strPtr(model.PresenceIdle),
		DebounceMs: int64Ptr(0),
	})
	_, _ = st.UpsertMailbox(ctx, model.UpsertMailboxRequest{
		MailboxID: "task:other",
		HostID:    strPtr("orbit-hub"),
	})

	// Owned schedule + externally owned schedule targeting task:victim directly.
	_, err := st.CreateSchedule(ctx, model.CreateScheduleRequest{
		OwnerMailboxID: "task:victim",
		TargetKind:     model.TargetKindTopic,
		TargetID:       "board:g1",
		RuleKind:       model.RuleKindInterval,
		IntervalSec:    intPtr(60),
		Body:           "owned by victim",
	})
	if err != nil {
		t.Fatalf("create owned sched: %v", err)
	}
	_, err = st.CreateSchedule(ctx, model.CreateScheduleRequest{
		OwnerMailboxID: "task:other",
		TargetKind:     model.TargetKindDirect,
		TargetID:       "task:victim",
		RuleKind:       model.RuleKindInterval,
		IntervalSec:    intPtr(60),
		Body:           "targeted at victim",
	})
	if err != nil {
		t.Fatalf("create targeted sched: %v", err)
	}
	// Unrelated schedule for task:other must stay active.
	_, err = st.CreateSchedule(ctx, model.CreateScheduleRequest{
		OwnerMailboxID: "task:other",
		TargetKind:     model.TargetKindDirect,
		TargetID:       "task:other",
		RuleKind:       model.RuleKindInterval,
		IntervalSec:    intPtr(60),
		Body:           "other active",
	})
	if err != nil {
		t.Fatalf("create other sched: %v", err)
	}

	// Active subscription.
	_, _ = st.UpsertSubscription(ctx, model.UpsertSubscriptionRequest{
		MailboxID: "task:victim",
		TopicID:   "board:g1",
		WakeMode:  model.WakeModeAlways,
	})

	// One leased ticket + one pending ticket for task:victim.
	_, _ = st.SendDirectMessage(ctx, model.SayRequest{ToMailboxID: "task:victim", FromMailboxID: "user", Body: "m1"})
	claimed, err := st.ClaimWakeTickets(ctx, model.ClaimWakeRequest{HostID: "orbit-hub", LeaseOwner: "hub-1", Limit: 10})
	if err != nil || len(claimed) != 1 {
		t.Fatalf("claim m1: %+v err=%v", claimed, err)
	}
	_, _ = st.SendDirectMessage(ctx, model.SayRequest{ToMailboxID: "task:victim", FromMailboxID: "user", Body: "m2"})

	// Archive task:victim -> atomic cascade cleanup!
	res, err := st.UpsertMailbox(ctx, model.UpsertMailboxRequest{
		MailboxID: "task:victim",
		Lifecycle: strPtr(model.LifecycleArchived),
	})
	if err != nil {
		t.Fatalf("archive victim: %v", err)
	}
	if res.CancelledSchedules != 2 || res.DeactivatedSubs != 1 || res.SkippedTickets != 2 {
		t.Fatalf("unexpected cascade counts: %+v", res)
	}
	if res.Mailbox.ClosedAt == nil {
		t.Fatalf("expected closed_at set on archived mailbox")
	}

	// Verify active schedules: only task:other remains active.
	activeScheds, _ := st.ListSchedules(ctx, "", "", model.ScheduleStateActive)
	if len(activeScheds) != 1 || activeScheds[0].TargetID != "task:other" {
		t.Fatalf("expected only task:other schedule active, got %+v", activeScheds)
	}
	// Verify subscriptions deactivated.
	activeSubs, _ := st.ListSubscriptions(ctx, "task:victim", false)
	if len(activeSubs) != 0 {
		t.Fatalf("expected 0 active subscriptions, got %+v", activeSubs)
	}
	// Verify all wake tickets skipped.
	tickets, _ := st.ListWakeTickets(ctx, "orbit-hub", "task:victim", "all", 10)
	for _, tk := range tickets {
		if tk.State != model.WakeStateSkipped || tk.LastError != "mailbox closed" {
			t.Fatalf("expected skipped(mailbox closed), got %+v", tk)
		}
	}
}

func TestIdempotencyFeedFilterAndNewsCursors(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, _ := openTestStore(t)

	_, _ = st.UpsertMailbox(ctx, model.UpsertMailboxRequest{
		MailboxID:  "task:reader",
		HostID:     strPtr("orbit-hub"),
		Presence:   strPtr(model.PresenceIdle),
		DebounceMs: int64Ptr(0),
	})

	// Direct message idempotency.
	s1, err := st.SendDirectMessage(ctx, model.SayRequest{
		ToMailboxID:    "task:reader",
		FromMailboxID:  "peer",
		Body:           "hello once",
		IdempotencyKey: "idem-1",
	})
	if err != nil || s1.Deduplicated {
		t.Fatalf("first send: %+v err=%v", s1, err)
	}
	s2, err := st.SendDirectMessage(ctx, model.SayRequest{
		ToMailboxID:    "task:reader",
		FromMailboxID:  "peer",
		Body:           "hello once",
		IdempotencyKey: "idem-1",
	})
	if err != nil || !s2.Deduplicated || s2.Message.MsgID != s1.Message.MsgID {
		t.Fatalf("expected deduplicated message %s, got %+v err=%v", s1.Message.MsgID, s2, err)
	}

	// Read to clear direct wake ticket before feed test.
	_, _ = st.ReadDirectMessages(ctx, model.ReadMessagesRequest{MailboxID: "task:reader"})

	// Subscribe with wake_mode=match.
	_, err = st.UpsertSubscription(ctx, model.UpsertSubscriptionRequest{
		MailboxID:  "task:reader",
		TopicID:    "webhook:ci",
		WakeMode:   model.WakeModeMatch,
		WakeFilter: "severity:urgent|important, security",
	})
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}

	// Non-matching info item -> stored, 0 wake tickets.
	_, dedup, w1, err := st.IngestFeedItem(ctx, FeedItemInput{
		TopicID:  "webhook:ci",
		DedupKey: "build-1",
		Title:    "Nightly green",
		Summary:  "All unit tests passed",
		Severity: model.SeverityInfo,
	})
	if err != nil || dedup || len(w1) != 0 {
		t.Fatalf("non-matching item: dedup=%v wakes=%v err=%v", dedup, w1, err)
	}

	// Duplicate dedup_key -> deduplicated, 0 wake tickets.
	_, dedup2, _, err := st.IngestFeedItem(ctx, FeedItemInput{
		TopicID:  "webhook:ci",
		DedupKey: "build-1",
		Title:    "Nightly green",
		Severity: model.SeverityUrgent,
	})
	if err != nil || !dedup2 {
		t.Fatalf("expected dedup=true, got %v err=%v", dedup2, err)
	}

	// Matching keyword (case-insensitive) -> emits feed_alert wake ticket.
	_, _, w2, err := st.IngestFeedItem(ctx, FeedItemInput{
		TopicID:  "webhook:ci",
		DedupKey: "build-2",
		Title:    "SECURITY advisory published",
		Summary:  "Patch dependency",
		Severity: model.SeverityInfo,
	})
	if err != nil || len(w2) != 1 {
		t.Fatalf("expected 1 feed_alert wake ticket on keyword match, got %v err=%v", w2, err)
	}

	// Peek does NOT advance cursor.
	peeked, err := st.PullNews(ctx, model.PullNewsRequest{MailboxID: "task:reader", Peek: true})
	if err != nil || len(peeked.Items) != 2 || peeked.Cursors["webhook:ci"] != 0 {
		t.Fatalf("unexpected peek: %+v err=%v", peeked, err)
	}

	// Pull advances cursor and skips consumed feed_alert-only pending ticket.
	pulled, err := st.PullNews(ctx, model.PullNewsRequest{MailboxID: "task:reader", Peek: false})
	if err != nil || len(pulled.Items) != 2 || pulled.Cursors["webhook:ci"] != pulled.Items[1].ItemSeq {
		t.Fatalf("unexpected pull: %+v err=%v", pulled, err)
	}
	pulledAgain, err := st.PullNews(ctx, model.PullNewsRequest{MailboxID: "task:reader", Peek: false})
	if err != nil || len(pulledAgain.Items) != 0 {
		t.Fatalf("expected 0 new items after cursor advance, got %+v err=%v", pulledAgain, err)
	}
	pendingWakes, _ := st.ListWakeTickets(ctx, "orbit-hub", "task:reader", model.WakeStatePending, 10)
	if len(pendingWakes) != 0 {
		t.Fatalf("expected feed_alert pending wake ticket skipped after news pull, got %+v", pendingWakes)
	}
}

func TestConcurrentReadWriteRace(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, _ := openTestStore(t)
	st.SetClock(nil) // Real wall clock for concurrency test.

	for i := 0; i < 4; i++ {
		id := fmt.Sprintf("task:conc-%d", i)
		_, err := st.UpsertMailbox(ctx, model.UpsertMailboxRequest{
			MailboxID:        id,
			HostID:           strPtr("orbit-hub"),
			DebounceMs:       int64Ptr(0),
			RemindCooldownMs: int64Ptr(1),
		})
		if err != nil {
			t.Fatalf("setup mailbox %s: %v", id, err)
		}
		_, _ = st.UpsertSubscription(ctx, model.UpsertSubscriptionRequest{
			MailboxID: id,
			TopicID:   "board:conc",
			WakeMode:  model.WakeModeAlways,
		})
	}

	var wg sync.WaitGroup
	errCh := make(chan error, 64)

	// Writers sending direct messages + flipping presence.
	for i := 0; i < 4; i++ {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			id := fmt.Sprintf("task:conc-%d", i)
			for j := 0; j < 20; j++ {
				if j%3 == 0 {
					if _, err := st.UpdatePresence(ctx, model.UpdatePresenceRequest{MailboxID: id, Presence: model.PresenceRunning}); err != nil {
						errCh <- err
						return
					}
				}
				if _, err := st.SendDirectMessage(ctx, model.SayRequest{
					ToMailboxID:   id,
					FromMailboxID: "user",
					Body:          fmt.Sprintf("msg %d-%d", i, j),
				}); err != nil {
					errCh <- err
					return
				}
				if j%3 == 1 {
					if _, err := st.UpdatePresence(ctx, model.UpdatePresenceRequest{MailboxID: id, Presence: model.PresenceIdle}); err != nil {
						errCh <- err
						return
					}
				}
			}
		}()
	}

	// Readers calling HookCheck, ReadDirectMessages, and PullNews.
	for i := 0; i < 4; i++ {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			id := fmt.Sprintf("task:conc-%d", i)
			for j := 0; j < 20; j++ {
				if _, err := st.HookCheck(ctx, id, j%2 == 0); err != nil {
					errCh <- err
					return
				}
				if _, err := st.ReadDirectMessages(ctx, model.ReadMessagesRequest{MailboxID: id, Limit: 5}); err != nil {
					errCh <- err
					return
				}
				if _, err := st.PullNews(ctx, model.PullNewsRequest{MailboxID: id, Limit: 5}); err != nil {
					errCh <- err
					return
				}
			}
		}()
	}

	// Claimers exercising wake ticket leases concurrently.
	for w := 0; w < 2; w++ {
		owner := fmt.Sprintf("hub-%d", w)
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 25; j++ {
				tickets, err := st.ClaimWakeTickets(ctx, model.ClaimWakeRequest{
					HostID:     "orbit-hub",
					LeaseOwner: owner,
					Limit:      4,
					LeaseMs:    2000,
				})
				if err != nil {
					errCh <- err
					return
				}
				for _, tk := range tickets {
					if j%4 == 0 {
						_, _ = st.NackWakeTicket(ctx, model.NackWakeRequest{TicketID: tk.TicketID, LeaseOwner: owner, LeaseSeq: tk.LeaseSeq, RetryAfterMs: 1})
					} else {
						_, _ = st.AckWakeTicket(ctx, model.AckWakeRequest{TicketID: tk.TicketID, LeaseOwner: owner, LeaseSeq: tk.LeaseSeq})
					}
				}
			}
		}()
	}

	// Topic publisher.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for j := 0; j < 20; j++ {
			if _, _, _, err := st.IngestFeedItem(ctx, FeedItemInput{
				TopicID:  "board:conc",
				DedupKey: fmt.Sprintf("ev-%d", j),
				Title:    fmt.Sprintf("Event %d", j),
			}); err != nil {
				errCh <- err
				return
			}
		}
	}()

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent store error: %v", err)
	}
}

func TestStrictFIFOHeadNoUrgentJumpAndEarliestWakeAt(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, clock := openTestStore(t)

	_, _ = st.UpsertMailbox(ctx, model.UpsertMailboxRequest{
		MailboxID:  "task:fifo",
		HostID:     strPtr("orbit-hub"),
		DebounceMs: int64Ptr(0),
	})

	// Ticket 1 (normal) claimed with 10s lease.
	_, _ = st.SendDirectMessage(ctx, model.SayRequest{ToMailboxID: "task:fifo", FromMailboxID: "user", Priority: model.PriorityNormal, Body: "first"})
	c1, err := st.ClaimWakeTickets(ctx, model.ClaimWakeRequest{HostID: "orbit-hub", LeaseOwner: "hub-1", Limit: 5, LeaseMs: 10000})
	if err != nil || len(c1) != 1 {
		t.Fatalf("claim ticket 1: %+v err=%v", c1, err)
	}
	t1 := c1[0]

	// Ticket 2 (urgent, available_at_ms = now) arrives while Ticket 1 is leased.
	clock.Add(500)
	s2, err := st.SendDirectMessage(ctx, model.SayRequest{ToMailboxID: "task:fifo", FromMailboxID: "user", Priority: model.PriorityUrgent, Body: "urgent second"})
	if err != nil || s2.WakeTicketID == "" || s2.WakeTicketID == t1.TicketID {
		t.Fatalf("send urgent 2: %+v err=%v", s2, err)
	}

	// While Ticket 1 is unexpired leased, urgent Ticket 2 MUST NOT be claimed!
	cNone, err := st.ClaimWakeTickets(ctx, model.ClaimWakeRequest{HostID: "orbit-hub", LeaseOwner: "hub-2", Limit: 5, LeaseMs: 10000})
	if err != nil || len(cNone) != 0 {
		t.Fatalf("urgent ticket 2 must not jump unexpired head ticket 1: got %+v err=%v", cNone, err)
	}

	// EarliestPendingWakeAt MUST report Ticket 1's lease_until_ms, NOT Ticket 2's earlier available_at_ms.
	earliest, found, err := st.EarliestPendingWakeAt(ctx, "orbit-hub")
	if err != nil || !found || earliest != t1.LeaseUntilMs {
		t.Fatalf("expected EarliestPendingWakeAt=%d (head lease expiry), got %d (found=%v err=%v)", t1.LeaseUntilMs, earliest, found, err)
	}

	// Once Ticket 1's lease expires, Ticket 1 MUST be reclaimed first — urgent Ticket 2 MUST NOT jump it!
	clock.Store(t1.LeaseUntilMs)
	cReclaim, err := st.ClaimWakeTickets(ctx, model.ClaimWakeRequest{HostID: "orbit-hub", LeaseOwner: "hub-2", Limit: 5, LeaseMs: 10000})
	if err != nil || len(cReclaim) != 1 || cReclaim[0].TicketID != t1.TicketID {
		t.Fatalf("expected expired head ticket %s reclaimed before urgent ticket 2, got %+v err=%v", t1.TicketID, cReclaim, err)
	}

	// Verify only 1 leased ticket exists for task:fifo.
	leased, _ := st.ListWakeTickets(ctx, "orbit-hub", "task:fifo", model.WakeStateLeased, 10)
	if len(leased) != 1 {
		t.Fatalf("expected strictly 1 leased ticket for task:fifo, got %d", len(leased))
	}

	// Ack Ticket 1 -> now urgent Ticket 2 becomes head and is immediately claimable.
	if _, err := st.AckWakeTicket(ctx, model.AckWakeRequest{TicketID: t1.TicketID, LeaseOwner: "hub-2", LeaseSeq: cReclaim[0].LeaseSeq}); err != nil {
		t.Fatalf("ack ticket 1: %v", err)
	}
	c2, err := st.ClaimWakeTickets(ctx, model.ClaimWakeRequest{HostID: "orbit-hub", LeaseOwner: "hub-2", Limit: 5})
	if err != nil || len(c2) != 1 || c2[0].TicketID != s2.WakeTicketID {
		t.Fatalf("expected ticket 2 claimed after ticket 1 acked, got %+v err=%v", c2, err)
	}
}

func TestMailboxHostMigrationTransfersOpenTicketsAndInvalidatesOldLease(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, _ := openTestStore(t)

	_, _ = st.UpsertMailbox(ctx, model.UpsertMailboxRequest{
		MailboxID:  "task:mig",
		HostID:     strPtr("host-old"),
		DebounceMs: int64Ptr(0),
	})

	_, _ = st.SendDirectMessage(ctx, model.SayRequest{ToMailboxID: "task:mig", FromMailboxID: "user", Body: "m1"})
	claimed, err := st.ClaimWakeTickets(ctx, model.ClaimWakeRequest{HostID: "host-old", LeaseOwner: "owner-old", Limit: 5, LeaseMs: 30000})
	if err != nil || len(claimed) != 1 || claimed[0].LeaseSeq != 1 {
		t.Fatalf("claim on host-old: %+v err=%v", claimed, err)
	}
	oldTicket := claimed[0]
	_, _ = st.SendDirectMessage(ctx, model.SayRequest{ToMailboxID: "task:mig", FromMailboxID: "user", Body: "m2"})

	// Migrate mailbox from host-old -> host-new.
	if _, err := st.UpsertMailbox(ctx, model.UpsertMailboxRequest{
		MailboxID: "task:mig",
		HostID:    strPtr("host-new"),
	}); err != nil {
		t.Fatalf("migrate host_id: %v", err)
	}

	// Late Ack/Nack from old host MUST fail with ErrConflict.
	if _, err := st.AckWakeTicket(ctx, model.AckWakeRequest{TicketID: oldTicket.TicketID, LeaseOwner: "owner-old", LeaseSeq: oldTicket.LeaseSeq}); !errors.Is(err, ErrConflict) {
		t.Fatalf("expected ErrConflict for old host late Ack, got %v", err)
	}
	if _, err := st.NackWakeTicket(ctx, model.NackWakeRequest{TicketID: oldTicket.TicketID, LeaseOwner: "owner-old", LeaseSeq: oldTicket.LeaseSeq}); !errors.Is(err, ErrConflict) {
		t.Fatalf("expected ErrConflict for old host late Nack, got %v", err)
	}

	// host-old claims nothing; host-new claims migrated head ticket with incremented lease_seq (> 2).
	cOld, _ := st.ClaimWakeTickets(ctx, model.ClaimWakeRequest{HostID: "host-old", LeaseOwner: "owner-old", Limit: 5})
	if len(cOld) != 0 {
		t.Fatalf("expected 0 tickets on host-old after migration, got %+v", cOld)
	}
	cNew, err := st.ClaimWakeTickets(ctx, model.ClaimWakeRequest{HostID: "host-new", LeaseOwner: "owner-new", Limit: 5})
	if err != nil || len(cNew) != 1 || cNew[0].TicketID != oldTicket.TicketID || cNew[0].LeaseSeq <= oldTicket.LeaseSeq+1 {
		t.Fatalf("expected migrated head ticket on host-new with advanced lease_seq, got %+v err=%v", cNew, err)
	}
	if _, err := st.AckWakeTicket(ctx, model.AckWakeRequest{TicketID: cNew[0].TicketID, LeaseOwner: "owner-new", LeaseSeq: cNew[0].LeaseSeq}); err != nil {
		t.Fatalf("ack on host-new: %v", err)
	}
}

func TestLeaseSeqABAProtectionAndOwnerValidation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, clock := openTestStore(t)

	_, _ = st.UpsertMailbox(ctx, model.UpsertMailboxRequest{
		MailboxID:  "task:aba",
		HostID:     strPtr("orbit-hub"),
		DebounceMs: int64Ptr(0),
	})
	_, _ = st.SendDirectMessage(ctx, model.SayRequest{ToMailboxID: "task:aba", FromMailboxID: "user", Body: "hello"})

	// Claim #1 by hub-1 (lease_seq = 1).
	c1, err := st.ClaimWakeTickets(ctx, model.ClaimWakeRequest{HostID: "orbit-hub", LeaseOwner: "hub-1", Limit: 5, LeaseMs: 2000})
	if err != nil || len(c1) != 1 || c1[0].LeaseSeq != 1 {
		t.Fatalf("claim #1: %+v err=%v", c1, err)
	}

	// Missing lease_seq (<=0) -> ErrInvalidInput.
	if _, err := st.AckWakeTicket(ctx, model.AckWakeRequest{TicketID: c1[0].TicketID, LeaseOwner: "hub-1", LeaseSeq: 0}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for lease_seq=0 ack, got %v", err)
	}
	if _, err := st.NackWakeTicket(ctx, model.NackWakeRequest{TicketID: c1[0].TicketID, LeaseOwner: "hub-1", LeaseSeq: -1}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for lease_seq=-1 nack, got %v", err)
	}

	// Empty lease_owner MUST NOT bypass owner validation when ticket has lease_owner="hub-1".
	if _, err := st.AckWakeTicket(ctx, model.AckWakeRequest{TicketID: c1[0].TicketID, LeaseOwner: "", LeaseSeq: 1}); !errors.Is(err, ErrConflict) {
		t.Fatalf("expected ErrConflict when lease_owner omitted on owned lease, got %v", err)
	}

	// Expire lease and reclaim by SAME owner hub-1 (ABA scenario: lease_seq advances 1 -> 2).
	clock.Add(2000)
	c2, err := st.ClaimWakeTickets(ctx, model.ClaimWakeRequest{HostID: "orbit-hub", LeaseOwner: "hub-1", Limit: 5, LeaseMs: 2000})
	if err != nil || len(c2) != 1 || c2[0].LeaseSeq != 2 {
		t.Fatalf("claim #2: %+v err=%v", c2, err)
	}

	// Late Ack/Nack carrying stale lease_seq=1 from first lease MUST be rejected even with matching owner!
	if _, err := st.AckWakeTicket(ctx, model.AckWakeRequest{TicketID: c2[0].TicketID, LeaseOwner: "hub-1", LeaseSeq: 1}); !errors.Is(err, ErrConflict) {
		t.Fatalf("expected ErrConflict on stale lease_seq=1 ABA ack, got %v", err)
	}
	if _, err := st.NackWakeTicket(ctx, model.NackWakeRequest{TicketID: c2[0].TicketID, LeaseOwner: "hub-1", LeaseSeq: 1}); !errors.Is(err, ErrConflict) {
		t.Fatalf("expected ErrConflict on stale lease_seq=1 ABA nack, got %v", err)
	}

	// Current lease_seq=2 with matching owner succeeds.
	if _, err := st.AckWakeTicket(ctx, model.AckWakeRequest{TicketID: c2[0].TicketID, LeaseOwner: "hub-1", LeaseSeq: 2}); err != nil {
		t.Fatalf("expected valid ack with lease_seq=2, got %v", err)
	}
}

func TestTurnEndUnreadDeductsOpenTicketMsgIDs(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, _ := openTestStore(t)

	_, _ = st.UpsertMailbox(ctx, model.UpsertMailboxRequest{
		MailboxID:  "task:deduct",
		HostID:     strPtr("orbit-hub"),
		Presence:   strPtr(model.PresenceIdle),
		DebounceMs: int64Ptr(0),
	})

	// m1 arrives while idle -> Ticket 1 claimed (leased).
	s1, _ := st.SendDirectMessage(ctx, model.SayRequest{ToMailboxID: "task:deduct", FromMailboxID: "user", Body: "m1"})
	c1, err := st.ClaimWakeTickets(ctx, model.ClaimWakeRequest{HostID: "orbit-hub", LeaseOwner: "hub-1", Limit: 5, LeaseMs: 30000})
	if err != nil || len(c1) != 1 {
		t.Fatalf("claim m1 ticket: %+v err=%v", c1, err)
	}

	// Mailbox transitions idle -> running -> idle while m1 is still unread and leased.
	_, _ = st.UpdatePresence(ctx, model.UpdatePresenceRequest{MailboxID: "task:deduct", Presence: model.PresenceRunning})
	p1, err := st.UpdatePresence(ctx, model.UpdatePresenceRequest{MailboxID: "task:deduct", Presence: model.PresenceIdle})
	if err != nil {
		t.Fatalf("running->idle #1: %v", err)
	}
	if p1.WakeTicket != nil {
		t.Fatalf("expected NO duplicate wake ticket when m1 is already covered by leased ticket, got %+v", p1.WakeTicket)
	}

	// Now go running again, receive new m2, return to idle -> ticket 2 must ONLY contain m2!
	_, _ = st.UpdatePresence(ctx, model.UpdatePresenceRequest{MailboxID: "task:deduct", Presence: model.PresenceRunning})
	s2, _ := st.SendDirectMessage(ctx, model.SayRequest{ToMailboxID: "task:deduct", FromMailboxID: "user", Body: "m2"})
	p2, err := st.UpdatePresence(ctx, model.UpdatePresenceRequest{MailboxID: "task:deduct", Presence: model.PresenceIdle})
	if err != nil || p2.WakeTicket == nil {
		t.Fatalf("expected turn_end_unread ticket for uncovered m2, got %+v err=%v", p2.WakeTicket, err)
	}
	if len(p2.WakeTicket.MsgIDs) != 1 || p2.WakeTicket.MsgIDs[0] != s2.Message.MsgID || p2.WakeTicket.MsgIDs[0] == s1.Message.MsgID {
		t.Fatalf("expected ticket 2 msg_ids=[%s] (deducting %s), got %v", s2.Message.MsgID, s1.Message.MsgID, p2.WakeTicket.MsgIDs)
	}
}

func TestUnifiedConsumedCleanupMixedNackAndExpiredReclaim(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, clock := openTestStore(t)

	_, _ = st.UpsertMailbox(ctx, model.UpsertMailboxRequest{
		MailboxID:  "task:mix",
		HostID:     strPtr("orbit-hub"),
		Presence:   strPtr(model.PresenceIdle),
		DebounceMs: int64Ptr(1200),
	})
	_, _ = st.UpsertSubscription(ctx, model.UpsertSubscriptionRequest{
		MailboxID: "task:mix",
		TopicID:   "board:mix",
		WakeMode:  model.WakeModeAlways,
	})

	// Case A: Mixed pending ticket with BOTH direct msg_id and feed_seq.
	_, _ = st.SendDirectMessage(ctx, model.SayRequest{ToMailboxID: "task:mix", FromMailboxID: "user", Body: "direct 1"})
	_, _, _, err := st.IngestFeedItem(ctx, FeedItemInput{TopicID: "board:mix", DedupKey: "f1", Title: "Feed 1"})
	if err != nil {
		t.Fatalf("ingest feed 1: %v", err)
	}
	pTickets, _ := st.ListWakeTickets(ctx, "orbit-hub", "task:mix", model.WakeStatePending, 10)
	if len(pTickets) != 1 || len(pTickets[0].MsgIDs) != 1 || len(pTickets[0].FeedSeqs) != 1 {
		t.Fatalf("expected 1 coalesced mixed ticket, got %+v", pTickets)
	}

	// Reading direct message alone MUST keep the mixed ticket pending.
	readRes, err := st.ReadDirectMessages(ctx, model.ReadMessagesRequest{MailboxID: "task:mix"})
	if err != nil || readRes.SkippedTickets != 0 {
		t.Fatalf("expected mixed ticket kept after only direct read, got %+v err=%v", readRes, err)
	}
	// Pulling news consumes the remaining feed_seq -> mixed ticket MUST now be skipped!
	if _, err := st.PullNews(ctx, model.PullNewsRequest{MailboxID: "task:mix", Peek: false}); err != nil {
		t.Fatalf("pull news: %v", err)
	}
	afterMix, _ := st.ListWakeTickets(ctx, "orbit-hub", "task:mix", "all", 10)
	if len(afterMix) != 1 || afterMix[0].State != model.WakeStateSkipped || afterMix[0].LastError != "all_items_consumed" {
		t.Fatalf("expected mixed ticket skipped(all_items_consumed), got %+v", afterMix)
	}

	// Case B: Consumed while leased -> NackWakeTicket skips instead of returning to pending.
	_, _ = st.UpsertMailbox(ctx, model.UpsertMailboxRequest{MailboxID: "task:mix", DebounceMs: int64Ptr(0)})
	_, _ = st.SendDirectMessage(ctx, model.SayRequest{ToMailboxID: "task:mix", FromMailboxID: "user", Body: "direct 2"})
	cB, err := st.ClaimWakeTickets(ctx, model.ClaimWakeRequest{HostID: "orbit-hub", LeaseOwner: "hub-1", Limit: 5, LeaseMs: 10000})
	if err != nil || len(cB) != 1 {
		t.Fatalf("claim case B: %+v err=%v", cB, err)
	}
	_, _ = st.ReadDirectMessages(ctx, model.ReadMessagesRequest{MailboxID: "task:mix"})
	nackB, err := st.NackWakeTicket(ctx, model.NackWakeRequest{TicketID: cB[0].TicketID, LeaseOwner: "hub-1", LeaseSeq: cB[0].LeaseSeq, Error: "retry"})
	if err != nil || nackB.State != model.WakeStateSkipped || nackB.LastError != "all_items_consumed" {
		t.Fatalf("expected Nack of consumed leased ticket to mark skipped(all_items_consumed), got %+v err=%v", nackB, err)
	}

	// Case C: Consumed while leased -> lease expires -> ClaimWakeTickets skips stale head and claims next ticket immediately.
	_, _ = st.SendDirectMessage(ctx, model.SayRequest{ToMailboxID: "task:mix", FromMailboxID: "user", Body: "direct 3"})
	cC1, err := st.ClaimWakeTickets(ctx, model.ClaimWakeRequest{HostID: "orbit-hub", LeaseOwner: "hub-1", Limit: 5, LeaseMs: 2000})
	if err != nil || len(cC1) != 1 {
		t.Fatalf("claim case C1: %+v err=%v", cC1, err)
	}
	sC2, _ := st.SendDirectMessage(ctx, model.SayRequest{ToMailboxID: "task:mix", FromMailboxID: "user", Body: "direct 4"})
	// Read ONLY direct 3 (limit=1), leaving direct 4 unread.
	_, _ = st.ReadDirectMessages(ctx, model.ReadMessagesRequest{MailboxID: "task:mix", Limit: 1})
	// Expire Ticket C1's lease -> ClaimWakeTickets must skip C1 and immediately claim C2!
	clock.Add(2000)
	cC2, err := st.ClaimWakeTickets(ctx, model.ClaimWakeRequest{HostID: "orbit-hub", LeaseOwner: "hub-2", Limit: 5, LeaseMs: 5000})
	if err != nil || len(cC2) != 1 || cC2[0].TicketID != sC2.WakeTicketID {
		t.Fatalf("expected expired consumed C1 skipped and C2 (%s) claimed immediately, got %+v err=%v", sC2.WakeTicketID, cC2, err)
	}
}

func TestDebounceHard5000msCapOnFirstCreateAndSlide(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, clock := openTestStore(t)

	_, err := st.UpsertMailbox(ctx, model.UpsertMailboxRequest{
		MailboxID:  "task:cap",
		HostID:     strPtr("orbit-hub"),
		DebounceMs: int64Ptr(9000),
	})
	if err != nil {
		t.Fatalf("upsert: %v", err)
	}

	t0 := clock.Load()
	_, err = st.SendDirectMessage(ctx, model.SayRequest{ToMailboxID: "task:cap", FromMailboxID: "user", Body: "msg 1"})
	if err != nil {
		t.Fatalf("send 1: %v", err)
	}
	tickets, _ := st.ListWakeTickets(ctx, "orbit-hub", "task:cap", model.WakeStatePending, 5)
	if len(tickets) != 1 || tickets[0].AvailableAtMs != t0+5000 {
		t.Fatalf("expected first ticket capped at t0+5000 (%d), got %+v", t0+5000, tickets)
	}

	clock.Store(t0 + 2000)
	_, _ = st.SendDirectMessage(ctx, model.SayRequest{ToMailboxID: "task:cap", FromMailboxID: "user", Body: "msg 2"})
	tickets, _ = st.ListWakeTickets(ctx, "orbit-hub", "task:cap", model.WakeStatePending, 5)
	if len(tickets) != 1 || tickets[0].AvailableAtMs != t0+5000 {
		t.Fatalf("expected slid ticket capped at t0+5000 (%d), got %+v", t0+5000, tickets)
	}

	clock.Store(t0 + 2500)
	_, _ = st.SendDirectMessage(ctx, model.SayRequest{ToMailboxID: "task:cap", FromMailboxID: "user", Priority: model.PriorityUrgent, Body: "urgent"})
	tickets, _ = st.ListWakeTickets(ctx, "orbit-hub", "task:cap", model.WakeStatePending, 5)
	if len(tickets) != 1 || tickets[0].AvailableAtMs != t0+2500 {
		t.Fatalf("expected urgent ticket immediate at %d, got %+v", t0+2500, tickets)
	}
}

func TestCronDSTSpringForwardAndStep1Wildcard(t *testing.T) {
	t.Parallel()
	// 1. America/Santiago 2026-09-06 00:00 springs forward to 01:00 (-04 -> -03).
	santiago, err := time.LoadLocation("America/Santiago")
	if err != nil {
		t.Fatalf("LoadLocation(America/Santiago): %v", err)
	}
	beforeJump := time.Date(2026, 9, 5, 22, 0, 0, 0, santiago)

	// Daily at 00:00 skips nonexistent 2026-09-06 00:00 and lands on 2026-09-07 00:00 -03.
	specMidnight, err := ParseCron("0 0 * * *")
	if err != nil {
		t.Fatalf("ParseCron midnight: %v", err)
	}
	nextMid, err := specMidnight.Next(beforeJump)
	if err != nil {
		t.Fatalf("Next midnight across Santiago DST: %v", err)
	}
	if !nextMid.After(beforeJump) || nextMid.Format("2006-01-02 15:04") != "2026-09-07 00:00" {
		t.Fatalf("expected 2026-09-07 00:00 in Santiago, got %s", nextMid.Format(time.RFC3339))
	}

	// Daily at 01:00 lands cleanly on 2026-09-06 01:00 -03 without looping on Sep 5.
	specOneAM, err := ParseCron("0 1 * * *")
	if err != nil {
		t.Fatalf("ParseCron 1am: %v", err)
	}
	nextOne, err := specOneAM.Next(beforeJump)
	if err != nil {
		t.Fatalf("Next 1am across Santiago DST: %v", err)
	}
	if !nextOne.After(beforeJump) || nextOne.Format("2006-01-02 15:04") != "2026-09-06 01:00" {
		t.Fatalf("expected 2026-09-06 01:00 in Santiago, got %s", nextOne.Format(time.RFC3339))
	}

	// Skipping into Sep 6 from Sep 4 (non-matching Sep 5) via day skip MUST NOT infinite-loop!
	specSep6, err := ParseCron("0 1 6 9 *")
	if err != nil {
		t.Fatalf("ParseCron sep6: %v", err)
	}
	sep4 := time.Date(2026, 9, 4, 10, 0, 0, 0, santiago)
	nextSep6, err := specSep6.Next(sep4)
	if err != nil || nextSep6.Format("2006-01-02 15:04") != "2026-09-06 01:00" {
		t.Fatalf("expected 2026-09-06 01:00 from Sep 4, got %s (err=%v)", nextSep6.Format(time.RFC3339), err)
	}

	// 2. "0 0 */1 * MON" MUST treat "*/1" as wildcard DOM -> only Mondays (NOT Tuesday!).
	specStep1Mon, err := ParseCron("0 0 */1 * MON")
	if err != nil {
		t.Fatalf("ParseCron */1 MON: %v", err)
	}
	monStart := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC) // Monday
	nextMon, err := specStep1Mon.Next(monStart)
	if err != nil {
		t.Fatalf("Next */1 MON: %v", err)
	}
	if nextMon.Format(time.RFC3339) != "2026-06-08T00:00:00Z" || nextMon.Weekday() != time.Monday {
		t.Fatalf("expected next Monday 2026-06-08T00:00:00Z for '0 0 */1 * MON', got %s (%s)", nextMon.Format(time.RFC3339), nextMon.Weekday())
	}
}

func TestBuildFileURIWindowsDriveAndPOSIX(t *testing.T) {
	t.Parallel()
	winBackslash := buildFileURIForSeparator(`C:\orbit\bus.db`, '\\', map[string]string{"_txlock": "immediate"}, []string{"journal_mode(WAL)"})
	if !strings.HasPrefix(winBackslash, "file:C:/orbit/bus.db?") {
		t.Fatalf("expected authority-less Windows file:C:/... URI (no extra leading slash), got %q", winBackslash)
	}

	winSlash := buildFileURIForSeparator(`D:/orbit/my #1/bus.db`, '\\', map[string]string{"mode": "ro"}, nil)
	if !strings.HasPrefix(winSlash, "file:D:/orbit/my%20%231/bus.db?") {
		t.Fatalf("expected properly escaped Windows file:D:/... URI, got %q", winSlash)
	}

	posix := buildFileURIForSeparator("/home/orbit/bus.db", '/', map[string]string{"mode": "ro"}, nil)
	if !strings.HasPrefix(posix, "file:/home/orbit/bus.db?") {
		t.Fatalf("expected POSIX file:/... URI, got %q", posix)
	}

	// Verify SQLite driver + VFS actually opens, writes, closes, and reopens a path whose parent
	// directory contains special URI characters (including a literal backslash on Unix and '#').
	ctx := context.Background()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	specialDir := filepath.Join(root, `dir\with#special?chars`)
	dbPath := filepath.Join(specialDir, "bus.db")
	st, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("open special-path store %q: %v", dbPath, err)
	}
	if _, err := st.UpsertMailbox(ctx, model.UpsertMailboxRequest{MailboxID: "task:path-check", Title: strPtr("PathCheck")}); err != nil {
		_ = st.Close()
		t.Fatalf("write to special-path store: %v", err)
	}
	var resolvedFile string
	if err := st.rw.QueryRowContext(ctx, `SELECT file FROM pragma_database_list WHERE name = 'main'`).Scan(&resolvedFile); err != nil {
		_ = st.Close()
		t.Fatalf("query pragma_database_list: %v", err)
	}
	if resolvedFile != dbPath {
		_ = st.Close()
		t.Fatalf("expected VFS database path %q, got %q", dbPath, resolvedFile)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("close special-path store: %v", err)
	}

	st2, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("reopen special-path store: %v", err)
	}
	defer st2.Close()
	mb, err := st2.GetMailbox(ctx, "task:path-check")
	if err != nil || mb.Title != "PathCheck" {
		t.Fatalf("expected persisted mailbox on reopen, got %+v err=%v", mb, err)
	}
}

func TestByteBudgetPaginationDirectAndNews(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, _ := openTestStore(t)

	_, _ = st.UpsertMailbox(ctx, model.UpsertMailboxRequest{MailboxID: "task:big", DebounceMs: int64Ptr(0)})
	_, _ = st.UpsertSubscription(ctx, model.UpsertSubscriptionRequest{MailboxID: "task:big", TopicID: "board:big", WakeMode: model.WakeModeNever})

	// Three 1.1 MiB direct messages (~3.3 MiB total > 2 MiB budget).
	payload := strings.Repeat("x", 1100*1024)
	for i := 0; i < 3; i++ {
		if _, err := st.SendDirectMessage(ctx, model.SayRequest{
			ToMailboxID:   "task:big",
			FromMailboxID: "peer",
			Body:          fmt.Sprintf("m%d:%s", i, payload),
		}); err != nil {
			t.Fatalf("send big msg %d: %v", i, err)
		}
	}

	// Page 1 returns 1 msg (adding 2nd would exceed 2 MiB), marks ONLY 1 read, leaves 2 unread.
	p1, err := st.ReadDirectMessages(ctx, model.ReadMessagesRequest{MailboxID: "task:big", Limit: 10})
	if err != nil || len(p1.Messages) != 1 || p1.MarkedRead != 1 || p1.RemainingUnread != 2 {
		t.Fatalf("page 1 mismatch: len=%d marked=%d rem=%d err=%v", len(p1.Messages), p1.MarkedRead, p1.RemainingUnread, err)
	}
	p2, err := st.ReadDirectMessages(ctx, model.ReadMessagesRequest{MailboxID: "task:big", Limit: 10})
	if err != nil || len(p2.Messages) != 1 || p2.MarkedRead != 1 || p2.RemainingUnread != 1 {
		t.Fatalf("page 2 mismatch: len=%d marked=%d rem=%d err=%v", len(p2.Messages), p2.MarkedRead, p2.RemainingUnread, err)
	}
	p3, err := st.ReadDirectMessages(ctx, model.ReadMessagesRequest{MailboxID: "task:big", Limit: 10})
	if err != nil || len(p3.Messages) != 1 || p3.MarkedRead != 1 || p3.RemainingUnread != 0 {
		t.Fatalf("page 3 mismatch: len=%d marked=%d rem=%d err=%v", len(p3.Messages), p3.MarkedRead, p3.RemainingUnread, err)
	}

	// Single oversized message (> 2 MiB) MUST still return 1 message (never stall).
	huge := strings.Repeat("y", 2500*1024)
	_, _ = st.SendDirectMessage(ctx, model.SayRequest{ToMailboxID: "task:big", FromMailboxID: "peer", Body: huge})
	pHuge, err := st.ReadDirectMessages(ctx, model.ReadMessagesRequest{MailboxID: "task:big", Limit: 10})
	if err != nil || len(pHuge.Messages) != 1 || pHuge.RemainingUnread != 0 {
		t.Fatalf("oversized single message must still return: len=%d rem=%d err=%v", len(pHuge.Messages), pHuge.RemainingUnread, err)
	}

	// Same byte-budget cursor pagination for PullNews.
	var seqs []int64
	for i := 0; i < 3; i++ {
		it, _, _, err := st.IngestFeedItem(ctx, FeedItemInput{
			TopicID:  "board:big",
			DedupKey: fmt.Sprintf("big-%d", i),
			Title:    fmt.Sprintf("Big %d", i),
			Summary:  payload,
		})
		if err != nil {
			t.Fatalf("ingest big item %d: %v", i, err)
		}
		seqs = append(seqs, it.ItemSeq)
	}
	for i := 0; i < 3; i++ {
		n, err := st.PullNews(ctx, model.PullNewsRequest{MailboxID: "task:big", TopicID: "board:big", Limit: 10})
		if err != nil || len(n.Items) != 1 || n.Items[0].ItemSeq != seqs[i] || n.Cursors["board:big"] != seqs[i] {
			t.Fatalf("news page %d mismatch: len=%d cursors=%v err=%v", i+1, len(n.Items), n.Cursors, err)
		}
	}
	nEmpty, err := st.PullNews(ctx, model.PullNewsRequest{MailboxID: "task:big", TopicID: "board:big", Limit: 10})
	if err != nil || len(nEmpty.Items) != 0 {
		t.Fatalf("expected 0 remaining news items, got %d err=%v", len(nEmpty.Items), err)
	}
}

func TestSuppressWakeClaimSkipRunningDeferOnlyMsgIDAndRequeue(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, clk := openTestStore(t)

	// 1. Setup idle mailbox and subscribe to an announcement topic with wake_mode=always.
	_, err := st.UpsertMailbox(ctx, model.UpsertMailboxRequest{
		MailboxID:  "task:r1",
		HostID:     strPtr("orbit-hub"),
		Presence:   strPtr(model.PresenceIdle),
		DebounceMs: int64Ptr(0),
	})
	if err != nil {
		t.Fatalf("upsert mailbox: %v", err)
	}
	if _, err := st.UpsertSubscription(ctx, model.UpsertSubscriptionRequest{
		MailboxID: "task:r1",
		TopicID:   "workspace:announcements",
		WakeMode:  model.WakeModeAlways,
	}); err != nil {
		t.Fatalf("subscribe announcements: %v", err)
	}

	// Fix #7: IngestFeedItem with SuppressWake=true MUST NOT emit a wake ticket even for wake_mode=always.
	item, dedup, wakes, err := st.IngestFeedItem(ctx, FeedItemInput{
		TopicID:      "workspace:announcements",
		DedupKey:     "silent-ann-1",
		Title:        "Silent Announcement",
		Summary:      "No wakeup expected",
		Severity:     model.SeverityUrgent,
		SuppressWake: true,
	})
	if err != nil || dedup || item.ItemSeq <= 0 || len(wakes) != 0 {
		t.Fatalf("expected silent feed item with 0 wakes, got item=%+v dedup=%v wakes=%v err=%v", item, dedup, wakes, err)
	}
	// PullNews still sees the feed item cleanly.
	news, err := st.PullNews(ctx, model.PullNewsRequest{MailboxID: "task:r1", TopicID: "workspace:announcements", Peek: true})
	if err != nil || len(news.Items) != 1 || news.Items[0].Title != "Silent Announcement" {
		t.Fatalf("expected PullNews to return silent announcement, got %+v err=%v", news, err)
	}

	// Fix #4: SuppressWake marks meta.no_wake=true while keeping state='unread', and running->idle MUST NOT re-ticket it.
	sayBlocked, err := st.SendDirectMessage(ctx, model.SayRequest{
		ToMailboxID:   "task:r1",
		FromMailboxID: "task:peer",
		Body:          "hop-ttl blocked message",
	})
	if err != nil {
		t.Fatalf("send blocked msg: %v", err)
	}
	claimed, err := st.ClaimWakeTickets(ctx, model.ClaimWakeRequest{HostID: "orbit-hub", LeaseOwner: "hub-1", Limit: 4})
	if err != nil || len(claimed) != 1 {
		t.Fatalf("claim initial wake: %+v err=%v", claimed, err)
	}
	ackSup, err := st.AckDirectMessages(ctx, model.AckMessagesRequest{
		MailboxID:    "task:r1",
		MsgIDs:       []string{sayBlocked.Message.MsgID},
		SuppressWake: true,
	})
	if err != nil || ackSup.Suppressed != 1 || ackSup.MarkedRead != 0 {
		t.Fatalf("expected Suppressed=1 MarkedRead=0, got %+v err=%v", ackSup, err)
	}
	if _, err := st.AckWakeTicket(ctx, model.AckWakeRequest{
		TicketID:       claimed[0].TicketID,
		LeaseOwner:     "hub-1",
		LeaseSeq:       claimed[0].LeaseSeq,
		ConsumeItems:   false,
		ConsumedMsgIDs: []string{},
	}); err != nil {
		t.Fatalf("ack wake empty subset: %v", err)
	}
	// Transition running -> idle: suppressed message stays unread yet MUST NOT generate turn_end_unread wake!
	if _, err := st.UpdatePresence(ctx, model.UpdatePresenceRequest{MailboxID: "task:r1", Presence: model.PresenceRunning}); err != nil {
		t.Fatalf("set running: %v", err)
	}
	if _, err := st.UpdatePresence(ctx, model.UpdatePresenceRequest{MailboxID: "task:r1", Presence: model.PresenceIdle}); err != nil {
		t.Fatalf("set idle: %v", err)
	}
	pendingAfter, err := st.ListWakeTickets(ctx, "orbit-hub", "task:r1", model.WakeStatePending, 10)
	if err != nil || len(pendingAfter) != 0 {
		t.Fatalf("expected 0 pending wakes after running->idle for no_wake msg, got %+v err=%v", pendingAfter, err)
	}
	// Message MUST still be unread and inspectable via ReadDirectMessages!
	peeked, err := st.ReadDirectMessages(ctx, model.ReadMessagesRequest{MailboxID: "task:r1", Peek: true})
	if err != nil || len(peeked.Messages) != 1 || peeked.Messages[0].MsgID != sayBlocked.Message.MsgID || peeked.Messages[0].State != model.MessageStateUnread {
		t.Fatalf("expected blocked msg still unread, got %+v err=%v", peeked, err)
	}
	// Cleanly read it before next sub-test.
	_, _ = st.ReadDirectMessages(ctx, model.ReadMessagesRequest{MailboxID: "task:r1"})

	// Fix #5: ClaimWake skips presence='running' AND EarliestPendingWakeAt skips it; running->idle wakes pending feed_alert;
	//         DeferOnly Nack NEVER increments attempts or transitions to dead-letter 'failed' even across 8 defers.
	if _, err := st.UpsertSubscription(ctx, model.UpsertSubscriptionRequest{
		MailboxID: "task:r1",
		TopicID:   "webhook:alerts",
		WakeMode:  model.WakeModeAlways,
	}); err != nil {
		t.Fatalf("subscribe webhook:alerts: %v", err)
	}
	// Emit feed_alert while idle, then flip mailbox to running before it is claimed (the exact race where
	// a user starts a long turn while a feed_alert ticket is pending/debouncing).
	_, _, feedWakes, err := st.IngestFeedItem(ctx, FeedItemInput{
		TopicID:  "webhook:alerts",
		DedupKey: "alert-1",
		Title:    "CI broken",
		Severity: model.SeverityUrgent,
	})
	if err != nil || len(feedWakes) != 1 {
		t.Fatalf("expected 1 feed_alert wake ticket, got %v err=%v", feedWakes, err)
	}
	if _, err := st.UpdatePresence(ctx, model.UpdatePresenceRequest{MailboxID: "task:r1", Presence: model.PresenceRunning}); err != nil {
		t.Fatalf("set running after feed alert: %v", err)
	}
	whileRunning, err := st.ClaimWakeTickets(ctx, model.ClaimWakeRequest{HostID: "orbit-hub", LeaseOwner: "hub-1", Limit: 4})
	if err != nil || len(whileRunning) != 0 {
		t.Fatalf("expected ClaimWakeTickets to skip running mailbox, got %+v err=%v", whileRunning, err)
	}
	if earliest, ok, err := st.EarliestPendingWakeAt(ctx, "orbit-hub"); err != nil || ok || earliest != 0 {
		t.Fatalf("expected EarliestPendingWakeAt=(0,false) while mailbox running, got (%d,%v) err=%v", earliest, ok, err)
	}
	// Transition running -> idle -> ticket becomes immediately claimable.
	if _, err := st.UpdatePresence(ctx, model.UpdatePresenceRequest{MailboxID: "task:r1", Presence: model.PresenceIdle}); err != nil {
		t.Fatalf("set idle: %v", err)
	}
	for i := 0; i < 8; i++ {
		got, err := st.ClaimWakeTickets(ctx, model.ClaimWakeRequest{HostID: "orbit-hub", LeaseOwner: "hub-1", Limit: 4})
		if err != nil || len(got) != 1 {
			t.Fatalf("defer iter %d claim failed: %+v err=%v", i, got, err)
		}
		nackRes, err := st.NackWakeTicket(ctx, model.NackWakeRequest{
			TicketID:     got[0].TicketID,
			LeaseOwner:   "hub-1",
			LeaseSeq:     got[0].LeaseSeq,
			Error:        "needs_verification",
			RetryAfterMs: 1000,
			DeferOnly:    true,
		})
		if err != nil {
			t.Fatalf("defer iter %d nack failed: %v", i, err)
		}
		if nackRes.State != model.WakeStatePending || nackRes.Attempts != 0 {
			t.Fatalf("defer iter %d must keep pending and attempts=0, got state=%s attempts=%d", i, nackRes.State, nackRes.Attempts)
		}
		clk.Add(1500)
	}
	// Now verify genuine errors STILL dead-letter at model.MaxWakeAttempts (=5).
	for i := 1; i <= model.MaxWakeAttempts; i++ {
		got, err := st.ClaimWakeTickets(ctx, model.ClaimWakeRequest{HostID: "orbit-hub", LeaseOwner: "hub-1", Limit: 4})
		if err != nil || len(got) != 1 {
			t.Fatalf("real fail iter %d claim failed: %+v err=%v", i, got, err)
		}
		nackRes, err := st.NackWakeTicket(ctx, model.NackWakeRequest{
			TicketID:     got[0].TicketID,
			LeaseOwner:   "hub-1",
			LeaseSeq:     got[0].LeaseSeq,
			Error:        "real delivery error",
			RetryAfterMs: 500,
		})
		if err != nil {
			t.Fatalf("real fail iter %d nack failed: %v", i, err)
		}
		wantState := model.WakeStatePending
		if i == model.MaxWakeAttempts {
			wantState = model.WakeStateFailed
		}
		if nackRes.State != wantState || nackRes.Attempts != i {
			t.Fatalf("real fail iter %d: got state=%s attempts=%d, want %s/%d", i, nackRes.State, nackRes.Attempts, wantState, i)
		}
		if nackRes.AvailableAtMs > clk.Load() {
			clk.Store(nackRes.AvailableAtMs + 1)
		} else {
			clk.Add(1000)
		}
	}

	// Fix #6: Exact MsgID lookup retrieves full body even after >100 newer messages, AND AckWakeTicket
	//         with explicit subset + RequeueRemaining=true preserves unconsumed messages onto a new pending ticket.
	longOriginal := "FULL_CLAIM_CHECK_BODY:" + strings.Repeat("Z", 3200)
	sLong, err := st.SendDirectMessage(ctx, model.SayRequest{
		ToMailboxID:   "task:r1",
		FromMailboxID: "task:peer",
		Body:          longOriginal,
	})
	if err != nil {
		t.Fatalf("send long msg: %v", err)
	}
	sOverflow, err := st.SendDirectMessage(ctx, model.SayRequest{
		ToMailboxID:   "task:r1",
		FromMailboxID: "task:peer",
		Body:          "overflow-tail-message",
	})
	if err != nil {
		t.Fatalf("send overflow msg: %v", err)
	}
	gotSubset, err := st.ClaimWakeTickets(ctx, model.ClaimWakeRequest{HostID: "orbit-hub", LeaseOwner: "hub-1", Limit: 4})
	if err != nil || len(gotSubset) != 1 || len(gotSubset[0].MsgIDs) != 2 {
		t.Fatalf("expected 1 coalesced ticket with 2 msgs, got %+v err=%v", gotSubset, err)
	}
	// Ack ONLY sLong with RequeueRemaining=true -> sOverflow MUST stay unread AND get requeued!
	if _, err := st.AckWakeTicket(ctx, model.AckWakeRequest{
		TicketID:         gotSubset[0].TicketID,
		LeaseOwner:       "hub-1",
		LeaseSeq:         gotSubset[0].LeaseSeq,
		ConsumedMsgIDs:   []string{sLong.Message.MsgID},
		RequeueRemaining: true,
	}); err != nil {
		t.Fatalf("ack subset with requeue: %v", err)
	}
	requeued, err := st.ClaimWakeTickets(ctx, model.ClaimWakeRequest{HostID: "orbit-hub", LeaseOwner: "hub-1", Limit: 4})
	if err != nil || len(requeued) != 1 || len(requeued[0].MsgIDs) != 1 || requeued[0].MsgIDs[0] != sOverflow.Message.MsgID {
		t.Fatalf("expected requeued ticket containing only sOverflow, got %+v err=%v", requeued, err)
	}
	_, _ = st.AckWakeTicket(ctx, model.AckWakeRequest{
		TicketID:       requeued[0].TicketID,
		LeaseOwner:     "hub-1",
		LeaseSeq:       requeued[0].LeaseSeq,
		ConsumedMsgIDs: []string{sOverflow.Message.MsgID},
	})

	// Push 115 newer messages so sLong falls outside the 100-message include_read window.
	for i := 0; i < 115; i++ {
		_, err := st.SendDirectMessage(ctx, model.SayRequest{
			ToMailboxID:   "task:r1",
			FromMailboxID: "task:peer",
			Body:          fmt.Sprintf("newer-%03d", i),
			NoWake:        true,
		})
		if err != nil {
			t.Fatalf("send newer %d: %v", i, err)
		}
	}
	exact, err := st.ReadDirectMessages(ctx, model.ReadMessagesRequest{
		MailboxID: "task:r1",
		MsgID:     sLong.Message.MsgID,
	})
	if err != nil || len(exact.Messages) != 1 || exact.Messages[0].MsgID != sLong.Message.MsgID || exact.Messages[0].Body != longOriginal {
		t.Fatalf("exact msg_id lookup failed beyond 100-msg window: len=%d err=%v", len(exact.Messages), err)
	}
}

func TestMarkedReadIDsAndCreateIfMissingSubscription(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, _ := openTestStore(t)

	_, err := st.UpsertMailbox(ctx, model.UpsertMailboxRequest{
		MailboxID: "task:r2",
		HostID:    strPtr("orbit-hub"),
		Presence:  strPtr(model.PresenceRunning),
	})
	if err != nil {
		t.Fatalf("upsert mailbox: %v", err)
	}
	s1, err := st.SendDirectMessage(ctx, model.SayRequest{
		ToMailboxID:   "task:r2",
		FromMailboxID: "task:sender",
		Body:          "first unread",
	})
	if err != nil {
		t.Fatalf("send s1: %v", err)
	}

	// First read marks s1 unread -> read and reports s1.MsgID in MarkedReadIDs.
	r1, err := st.ReadDirectMessages(ctx, model.ReadMessagesRequest{MailboxID: "task:r2"})
	if err != nil {
		t.Fatalf("read 1: %v", err)
	}
	if r1.MarkedRead != 1 || len(r1.MarkedReadIDs) != 1 || r1.MarkedReadIDs[0] != s1.Message.MsgID {
		t.Fatalf("expected MarkedReadIDs=[%s], got marked=%d ids=%v", s1.Message.MsgID, r1.MarkedRead, r1.MarkedReadIDs)
	}

	// Re-reading historical message via include_read or exact msg_id MUST return empty MarkedReadIDs!
	r2, err := st.ReadDirectMessages(ctx, model.ReadMessagesRequest{MailboxID: "task:r2", IncludeRead: true})
	if err != nil {
		t.Fatalf("read 2: %v", err)
	}
	if r2.MarkedRead != 0 || len(r2.MarkedReadIDs) != 0 {
		t.Fatalf("expected empty MarkedReadIDs on already-read messages, got marked=%d ids=%v", r2.MarkedRead, r2.MarkedReadIDs)
	}
	r3, err := st.ReadDirectMessages(ctx, model.ReadMessagesRequest{MailboxID: "task:r2", MsgID: s1.Message.MsgID})
	if err != nil {
		t.Fatalf("read 3: %v", err)
	}
	if r3.MarkedRead != 0 || len(r3.MarkedReadIDs) != 0 || len(r3.Messages) != 1 {
		t.Fatalf("expected exact read without MarkedReadIDs, got marked=%d ids=%v len=%d", r3.MarkedRead, r3.MarkedReadIDs, len(r3.Messages))
	}

	// CreateIfMissing preserves existing subscription wake_mode / wake_filter / cursor_seq.
	sub1, err := st.UpsertSubscription(ctx, model.UpsertSubscriptionRequest{
		MailboxID:  "task:r2",
		TopicID:    "workspace:announcements:top",
		WakeMode:   model.WakeModeMatch,
		WakeFilter: "urgent-only",
	})
	if err != nil {
		t.Fatalf("upsert sub1: %v", err)
	}
	sub2, err := st.UpsertSubscription(ctx, model.UpsertSubscriptionRequest{
		MailboxID:       "task:r2",
		TopicID:         "workspace:announcements:top",
		WakeMode:        model.WakeModeNever,
		WakeFilter:      "",
		CreateIfMissing: true,
	})
	if err != nil {
		t.Fatalf("upsert sub2 create_if_missing: %v", err)
	}
	if sub2.WakeMode != sub1.WakeMode || sub2.WakeFilter != "urgent-only" {
		t.Fatalf("CreateIfMissing must preserve existing subscription config, got %+v", sub2)
	}
}

func TestFeedAlertWhileRunningSkipsIfConsumedOrWakesOnIdle(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, _ := openTestStore(t)

	if _, err := st.UpsertMailbox(ctx, model.UpsertMailboxRequest{
		MailboxID: "task:hebi8", HostID: strPtr("orbit-hub"), Presence: strPtr(model.PresenceRunning),
	}); err != nil {
		t.Fatalf("upsert running mailbox: %v", err)
	}
	if _, err := st.UpsertSubscription(ctx, model.UpsertSubscriptionRequest{
		MailboxID: "task:hebi8", TopicID: "hebi8:inbox", WakeMode: model.WakeModeMatch, WakeFilter: `"state":"failed"`,
	}); err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	// 1. Alert while running creates pending ticket, NOT claimable while running, and skipped if consumed in-turn.
	_, _, w1, err := st.IngestFeedItem(ctx, FeedItemInput{
		TopicID: "hebi8:inbox", DedupKey: "fail-1", Title: "Failed 1", Severity: model.SeverityUrgent,
		Payload: []byte(`{"state":"failed","task_id":"tsk_1"}`),
	})
	if err != nil || len(w1) != 1 {
		t.Fatalf("ingest while running: wakes=%v err=%v", w1, err)
	}
	if claimed, err := st.ClaimWakeTickets(ctx, model.ClaimWakeRequest{HostID: "orbit-hub", LeaseOwner: "hub-1", Limit: 4}); err != nil || len(claimed) != 0 {
		t.Fatalf("running mailbox must not claim feed_alert: %+v err=%v", claimed, err)
	}
	if news, err := st.PullNews(ctx, model.PullNewsRequest{MailboxID: "task:hebi8", TopicID: "hebi8:inbox"}); err != nil || len(news.Items) != 1 {
		t.Fatalf("pull news: %+v err=%v", news, err)
	}
	if _, err := st.UpdatePresence(ctx, model.UpdatePresenceRequest{MailboxID: "task:hebi8", Presence: model.PresenceIdle}); err != nil {
		t.Fatalf("set idle after pull: %v", err)
	}
	if claimed, err := st.ClaimWakeTickets(ctx, model.ClaimWakeRequest{HostID: "orbit-hub", LeaseOwner: "hub-1", Limit: 4}); err != nil || len(claimed) != 0 {
		t.Fatalf("consumed feed_alert must stay skipped on idle: %+v err=%v", claimed, err)
	}
	// 2. Unconsumed alert while running becomes claimable immediately when presence transitions running -> idle.
	if _, err := st.UpdatePresence(ctx, model.UpdatePresenceRequest{MailboxID: "task:hebi8", Presence: model.PresenceRunning}); err != nil {
		t.Fatalf("set running 2: %v", err)
	}
	_, _, w2, err := st.IngestFeedItem(ctx, FeedItemInput{
		TopicID: "hebi8:inbox", DedupKey: "fail-2", Title: "Failed 2", Severity: model.SeverityUrgent,
		Payload: []byte(`{"state":"failed","task_id":"tsk_2"}`),
	})
	if err != nil || len(w2) != 1 {
		t.Fatalf("ingest unconsumed while running: wakes=%v err=%v", w2, err)
	}
	if _, err := st.UpdatePresence(ctx, model.UpdatePresenceRequest{MailboxID: "task:hebi8", Presence: model.PresenceIdle}); err != nil {
		t.Fatalf("set idle 2: %v", err)
	}
	if claimed, err := st.ClaimWakeTickets(ctx, model.ClaimWakeRequest{HostID: "orbit-hub", LeaseOwner: "hub-1", Limit: 4}); err != nil || len(claimed) != 1 || claimed[0].Reason != model.WakeReasonFeedAlert {
		t.Fatalf("expected unconsumed feed_alert claimed on running->idle, got %+v err=%v", claimed, err)
	}
}
