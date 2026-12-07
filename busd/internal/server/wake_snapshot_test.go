package server_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-Orbit/busd/internal/client"
	"github.com/Hebi8/hebi8-Orbit/busd/internal/model"
	"github.com/Hebi8/hebi8-Orbit/busd/internal/server"
	"github.com/Hebi8/hebi8-Orbit/busd/internal/store"
)

func strPtr(s string) *string { return &s }

func TestWakeInspectAtomicAckSnapshotAndHealthzInstance(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(tmp, "bus.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	srv := server.New(server.Options{
		Store:          st,
		HTTPToken:      "test-bus-token",
		InstanceID:     "inst-check-42",
		DisableBgLoops: true,
	})
	ts := httptest.NewServer(srv.TCPHandler("test-bus-token"))
	defer ts.Close()

	cli := client.New(client.Config{
		BaseURL: ts.URL,
		Token:   "test-bus-token",
	})

	// 1. /v1/healthz reports pid and instance_id.
	h, err := cli.Healthz(ctx)
	if err != nil {
		t.Fatalf("Healthz: %v", err)
	}
	if h.Status != "ok" || h.PID != os.Getpid() || h.InstanceID != "inst-check-42" {
		t.Fatalf("unexpected healthz response: %+v", h)
	}

	// 2. Setup idle mailbox with debounce=0 and subscribe to topic with wake_mode=always.
	zero := int64(0)
	if _, err := cli.UpsertMailbox(ctx, model.UpsertMailboxRequest{
		MailboxID:  "task:tsk_01",
		HostKind:   strPtr(model.HostKindOrbit),
		HostID:     strPtr("orbit-hub"),
		Presence:   strPtr(model.PresenceIdle),
		Lifecycle:  strPtr(model.LifecycleActive),
		DebounceMs: &zero,
	}); err != nil {
		t.Fatalf("UpsertMailbox: %v", err)
	}
	if _, err := cli.UpsertSubscription(ctx, model.UpsertSubscriptionRequest{
		MailboxID: "task:tsk_01",
		TopicID:   "webhook:alerts",
		TopicKind: model.TopicKindWebhook,
		WakeMode:  model.WakeModeAlways,
	}); err != nil {
		t.Fatalf("UpsertSubscription: %v", err)
	}

	// Send 35 direct messages (coalesced into one pending ticket -> tests >30 unread without truncation!).
	for i := 1; i <= 35; i++ {
		if _, err := cli.Say(ctx, model.SayRequest{
			ToMailboxID:   "task:tsk_01",
			FromMailboxID: "peer",
			Priority:      model.PriorityNormal,
			Body:          fmt.Sprintf("msg-%02d", i),
		}); err != nil {
			t.Fatalf("Say %d: %v", i, err)
		}
	}
	// Ingest feed item #1 (coalesced into the same pending ticket).
	ing1, err := cli.IngestEvent(ctx, model.IngestEventRequest{
		TopicID:  "webhook:alerts",
		DedupKey: "alert-1",
		Title:    "Alert #1",
		Severity: model.SeverityUrgent,
	})
	if err != nil || ing1.FeedItem == nil {
		t.Fatalf("IngestEvent #1: resp=%+v err=%v", ing1, err)
	}

	// Claim ticket #1.
	claimed, err := cli.ClaimWake(ctx, model.ClaimWakeRequest{
		HostID:     "orbit-hub",
		LeaseOwner: "owner-1",
		Limit:      5,
	})
	if err != nil || len(claimed.Tickets) != 1 {
		t.Fatalf("ClaimWake: resp=%+v err=%v", claimed, err)
	}
	tk := claimed.Tickets[0]
	if len(tk.MsgIDs) != 35 || len(tk.FeedSeqs) != 1 {
		t.Fatalf("expected 35 msg_ids and 1 feed_seq, got %d / %d", len(tk.MsgIDs), len(tk.FeedSeqs))
	}

	// While ticket #1 is leased, ingest feed item #2 (OUTSIDE ticket #1!).
	ing2, err := cli.IngestEvent(ctx, model.IngestEventRequest{
		TopicID:  "webhook:alerts",
		DedupKey: "alert-2",
		Title:    "Alert #2 (newer)",
		Severity: model.SeverityImportant,
	})
	if err != nil || ing2.FeedItem == nil {
		t.Fatalf("IngestEvent #2: resp=%+v err=%v", ing2, err)
	}

	// InspectWake MUST be read-only, reject wrong lease_seq, and return ALL 35 messages + ONLY Alert #1!
	if _, err := cli.InspectWake(ctx, model.InspectWakeRequest{
		TicketID:   tk.TicketID,
		LeaseOwner: "owner-1",
		LeaseSeq:   tk.LeaseSeq + 99,
	}); err == nil {
		t.Fatal("expected InspectWake with wrong lease_seq to fail")
	}

	inspected, err := cli.InspectWake(ctx, model.InspectWakeRequest{
		TicketID:   tk.TicketID,
		LeaseOwner: "owner-1",
		LeaseSeq:   tk.LeaseSeq,
	})
	if err != nil {
		t.Fatalf("InspectWake: %v", err)
	}
	if len(inspected.Messages) != 35 || inspected.Messages[30].Body != "msg-31" || inspected.Messages[34].Body != "msg-35" {
		t.Fatalf("expected all 35 messages including #31 and #35, got len=%d", len(inspected.Messages))
	}
	if len(inspected.FeedItems) != 1 || inspected.FeedItems[0].ItemSeq != ing1.FeedItem.ItemSeq {
		t.Fatalf("expected strictly ticket feed item #1, got: %+v", inspected.FeedItems)
	}

	// Verify ReadMessages(peek=true) is also strictly read-only and all 35 messages remain unread after InspectWake!
	peeked, err := cli.ReadMessages(ctx, model.ReadMessagesRequest{
		MailboxID: "task:tsk_01",
		Limit:     100,
		Peek:      true,
	})
	if err != nil {
		t.Fatalf("ReadMessages peek: %v", err)
	}
	if len(peeked.Messages) != 35 || peeked.MarkedRead != 0 || peeked.RemainingUnread != 35 {
		t.Fatalf("expected 35 unread untouched after InspectWake + Peek, got len=%d marked=%d rem=%d",
			len(peeked.Messages), peeked.MarkedRead, peeked.RemainingUnread)
	}

	// NackWake -> ticket returns to pending (NOT skipped!) because nothing was consumed!
	nacked, err := cli.NackWake(ctx, model.NackWakeRequest{
		TicketID:     tk.TicketID,
		LeaseOwner:   "owner-1",
		LeaseSeq:     tk.LeaseSeq,
		Error:        "transient failure",
		RetryAfterMs: 1,
	})
	if err != nil {
		t.Fatalf("NackWake: %v", err)
	}
	if nacked.Ticket.State != model.WakeStatePending {
		t.Fatalf("expected ticket back in pending after NackWake (messages unread), got %s", nacked.Ticket.State)
	}

	// Re-claim ticket #1 (note: Alert #2 may have created a second pending ticket behind #1; #1 is head-of-line).
	// Force available_at_ms to past by advancing clock or waiting 5ms; let's re-claim via direct store wait or sleep 10ms.
	claimed2, err := cli.ClaimWake(ctx, model.ClaimWakeRequest{
		HostID:     "orbit-hub",
		LeaseOwner: "owner-2",
		Limit:      1,
		WaitMs:     2000,
	})
	if err != nil || len(claimed2.Tickets) != 1 || claimed2.Tickets[0].TicketID != tk.TicketID {
		t.Fatalf("re-claim ticket #1 failed: resp=%+v err=%v", claimed2, err)
	}
	tk2 := claimed2.Tickets[0]

	// AckWake with ConsumeItems=true -> atomically marks ticket's 35 messages read AND advances cursor ONLY to ing1.ItemSeq!
	if _, err := cli.AckWake(ctx, model.AckWakeRequest{
		TicketID:     tk2.TicketID,
		LeaseOwner:   "owner-2",
		LeaseSeq:     tk2.LeaseSeq,
		ConsumeItems: true,
	}); err != nil {
		t.Fatalf("AckWake(consume_items=true): %v", err)
	}

	// Verify 0 unread direct messages remain.
	hc, err := cli.HookCheck(ctx, "task:tsk_01", true)
	if err != nil || hc.UnreadCount != 0 {
		t.Fatalf("expected 0 unread messages after AckWake(consume_items=true), got %+v err=%v", hc, err)
	}

	// Verify feed item #2 (arrived OUTSIDE ticket #1) is STILL unconsumed!
	news, err := cli.PullNews(ctx, model.PullNewsRequest{
		MailboxID: "task:tsk_01",
		TopicID:   "webhook:alerts",
		Peek:      true,
	})
	if err != nil {
		t.Fatalf("PullNews peek: %v", err)
	}
	if len(news.Items) != 1 || news.Items[0].ItemSeq != ing2.FeedItem.ItemSeq {
		t.Fatalf("expected feed item #2 to remain unconsumed, got items=%+v cursors=%+v", news.Items, news.Cursors)
	}
	if news.Cursors["webhook:alerts"] != ing1.FeedItem.ItemSeq {
		t.Fatalf("expected cursor_seq == %d (ticket #1), got %d", ing1.FeedItem.ItemSeq, news.Cursors["webhook:alerts"])
	}

	// 3. /v1/admin/snapshot produces a consistent standalone SQLite copy with all preserved state.
	snapPath := filepath.Join(tmp, "snap", "bus.db")
	snapResp, err := cli.Snapshot(ctx, snapPath)
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if snapResp.Bytes <= 0 {
		t.Fatalf("expected non-empty snapshot, got %+v", snapResp)
	}
	snapStore, err := store.Open(ctx, snapPath)
	if err != nil {
		t.Fatalf("open snapshot store: %v", err)
	}
	defer snapStore.Close()

	snapNews, err := snapStore.PullNews(ctx, model.PullNewsRequest{
		MailboxID: "task:tsk_01",
		TopicID:   "webhook:alerts",
		Peek:      true,
	})
	if err != nil || len(snapNews.Items) != 1 || snapNews.Items[0].ItemSeq != ing2.FeedItem.ItemSeq {
		t.Fatalf("snapshot missing unconsumed feed item #2: %+v err=%v", snapNews, err)
	}
	// Verify unauthorized TCP request to /v1/admin/snapshot is rejected with 401.
	badReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, ts.URL+"/v1/admin/snapshot", nil)
	badResp, err := http.DefaultClient.Do(badReq)
	if err != nil {
		t.Fatalf("unauth request failed: %v", err)
	}
	badResp.Body.Close()
	if badResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 for unauthenticated /v1/admin/snapshot, got %d", badResp.StatusCode)
	}
}

func TestWakeFeedMatchAckPreservesEarlierNormalItemsAndFoldsContiguousCursor(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(tmp, "bus.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	srv := server.New(server.Options{
		Store:          st,
		HTTPToken:      "tok-feed",
		DisableBgLoops: true,
	})
	ts := httptest.NewServer(srv.TCPHandler("tok-feed"))
	defer ts.Close()
	cli := client.New(client.Config{BaseURL: ts.URL, Token: "tok-feed"})

	zero := int64(0)
	if _, err := cli.UpsertMailbox(ctx, model.UpsertMailboxRequest{
		MailboxID:  "task:tsk_feed",
		HostKind:   strPtr(model.HostKindOrbit),
		HostID:     strPtr("orbit-hub"),
		Presence:   strPtr(model.PresenceIdle),
		Lifecycle:  strPtr(model.LifecycleActive),
		DebounceMs: &zero,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := cli.UpsertSubscription(ctx, model.UpsertSubscriptionRequest{
		MailboxID:  "task:tsk_feed",
		TopicID:    "webhook:sec",
		TopicKind:  model.TopicKindWebhook,
		WakeMode:   model.WakeModeMatch,
		WakeFilter: "CVE",
	}); err != nil {
		t.Fatal(err)
	}

	// 1. Ingest normal A (seq 1, no wake), matching alert B (seq 2, wakes), and normal C (seq 3, no wake).
	ingA, err := cli.IngestEvent(ctx, model.IngestEventRequest{
		TopicID: "webhook:sec", DedupKey: "a", Title: "Routine release notes", Severity: model.SeverityInfo,
	})
	if err != nil || ingA.FeedItem == nil {
		t.Fatalf("ingest A: %+v %v", ingA, err)
	}
	ingB, err := cli.IngestEvent(ctx, model.IngestEventRequest{
		TopicID: "webhook:sec", DedupKey: "b", Title: "Critical CVE-2026-9999", Severity: model.SeverityUrgent,
	})
	if err != nil || ingB.FeedItem == nil || len(ingB.WakeTicketIDs) != 1 {
		t.Fatalf("ingest B: %+v %v", ingB, err)
	}
	ingC, err := cli.IngestEvent(ctx, model.IngestEventRequest{
		TopicID: "webhook:sec", DedupKey: "c", Title: "Weekly digest", Severity: model.SeverityInfo,
	})
	if err != nil || ingC.FeedItem == nil {
		t.Fatalf("ingest C: %+v %v", ingC, err)
	}

	// 2. Claim & Inspect -> ONLY alert B.
	claimed, err := cli.ClaimWake(ctx, model.ClaimWakeRequest{HostID: "orbit-hub", LeaseOwner: "hub", Limit: 5})
	if err != nil || len(claimed.Tickets) != 1 {
		t.Fatalf("ClaimWake: %+v %v", claimed, err)
	}
	tk := claimed.Tickets[0]
	insp, err := cli.InspectWake(ctx, model.InspectWakeRequest{TicketID: tk.TicketID, LeaseOwner: "hub", LeaseSeq: tk.LeaseSeq})
	if err != nil || len(insp.FeedItems) != 1 || insp.FeedItems[0].ItemSeq != ingB.FeedItem.ItemSeq {
		t.Fatalf("InspectWake expected only B, got %+v err=%v", insp.FeedItems, err)
	}

	// 3. AckWake(consume_items=true) consumes B WITHOUT advancing cursor past A!
	if _, err := cli.AckWake(ctx, model.AckWakeRequest{
		TicketID: tk.TicketID, LeaseOwner: "hub", LeaseSeq: tk.LeaseSeq, ConsumeItems: true,
	}); err != nil {
		t.Fatalf("AckWake: %v", err)
	}

	// ListSubscriptions must report unread=2 (A and C), cursor_seq=0.
	subs, err := cli.ListSubscriptions(ctx, "task:tsk_feed", false)
	if err != nil || len(subs.Subscriptions) != 1 || subs.Subscriptions[0].CursorSeq != 0 || subs.Subscriptions[0].Unread != 2 {
		t.Fatalf("expected cursor=0 unread=2 after acking B, got %+v err=%v", subs, err)
	}

	// 4. PullNews(limit=1) returns A (NOT swallowed!) and folds contiguous consumed B into cursor_seq == B!
	p1, err := cli.PullNews(ctx, model.PullNewsRequest{MailboxID: "task:tsk_feed", TopicID: "webhook:sec", Limit: 1})
	if err != nil || len(p1.Items) != 1 || p1.Items[0].ItemSeq != ingA.FeedItem.ItemSeq {
		t.Fatalf("PullNews page 1 expected only A, got %+v err=%v", p1, err)
	}
	if p1.Cursors["webhook:sec"] != ingB.FeedItem.ItemSeq {
		t.Fatalf("expected cursor to fold across contiguous consumed B (%d), got %d", ingB.FeedItem.ItemSeq, p1.Cursors["webhook:sec"])
	}

	// 5. Next PullNews returns ONLY C (B is never duplicated!).
	p2, err := cli.PullNews(ctx, model.PullNewsRequest{MailboxID: "task:tsk_feed", TopicID: "webhook:sec", Limit: 10})
	if err != nil || len(p2.Items) != 1 || p2.Items[0].ItemSeq != ingC.FeedItem.ItemSeq {
		t.Fatalf("PullNews page 2 expected only C, got %+v err=%v", p2, err)
	}
	if p2.Cursors["webhook:sec"] != ingC.FeedItem.ItemSeq {
		t.Fatalf("expected cursor == C (%d), got %d", ingC.FeedItem.ItemSeq, p2.Cursors["webhook:sec"])
	}

	// 6. Verify subscription_consumed_items was completely pruned.
	var leftover int
	if err := st.ReadDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM subscription_consumed_items`).Scan(&leftover); err != nil || leftover != 0 {
		t.Fatalf("expected 0 leftover subscription_consumed_items, got %d err=%v", leftover, err)
	}
}

func TestFenceAckMessagesAndStreamingSnapshot(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(tmp, "bus.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	// Start a real loopback HTTP server with background loops enabled so we test scheduler pause on fence!
	srvLive := server.New(server.Options{
		Store:      st,
		HTTPListen: "127.0.0.1:0",
		HTTPToken:  "tok-fence",
	})
	liveCtx, liveCancel := context.WithCancel(ctx)
	if err := srvLive.Start(liveCtx); err != nil {
		t.Fatalf("srvLive.Start: %v", err)
	}
	defer func() {
		liveCancel()
		_ = srvLive.Shutdown(context.Background())
	}()

	cli := client.New(client.Config{
		BaseURL: "http://" + srvLive.TCPAddr(),
		Token:   "tok-fence",
	})

	zero := int64(0)
	if _, err := cli.UpsertMailbox(ctx, model.UpsertMailboxRequest{
		MailboxID:  "task:tsk_ack",
		HostKind:   strPtr(model.HostKindOrbit),
		HostID:     strPtr("orbit-hub"),
		Presence:   strPtr(model.PresenceIdle),
		Lifecycle:  strPtr(model.LifecycleActive),
		DebounceMs: &zero,
	}); err != nil {
		t.Fatal(err)
	}

	// 1. Test POST /v1/messages/ack by idempotency_key marks message read and skips pending wake ticket.
	sayResp, err := cli.Say(ctx, model.SayRequest{
		ToMailboxID:    "task:tsk_ack",
		FromMailboxID:  "user",
		Body:           "mirrored queue msg",
		IdempotencyKey: "pending_input:inp_123",
	})
	if err != nil || sayResp.WakeTicketID == "" {
		t.Fatalf("Say mirror: %+v %v", sayResp, err)
	}
	ackResp, err := cli.AckMessages(ctx, model.AckMessagesRequest{
		MailboxID:       "task:tsk_ack",
		IdempotencyKeys: []string{"pending_input:inp_123"},
	})
	if err != nil || ackResp.MarkedRead != 1 || ackResp.SkippedTickets != 1 {
		t.Fatalf("AckMessages expected marked=1 skipped=1, got %+v err=%v", ackResp, err)
	}

	// 2. Fence busd -> writes MUST return 503, reads succeed, streaming GET /v1/admin/snapshot succeeds!
	if _, err := cli.Say(ctx, model.SayRequest{
		ToMailboxID:   "task:tsk_ack",
		FromMailboxID: "peer",
		Body:          "persisted before fence",
	}); err != nil {
		t.Fatal(err)
	}
	// Create a schedule firing in 1s, then immediately fence before it fires.
	oneSec := 1
	if _, err := cli.CreateSchedule(ctx, model.CreateScheduleRequest{
		OwnerMailboxID: "task:tsk_ack",
		TargetKind:     model.TargetKindDirect,
		TargetID:       "task:tsk_ack",
		RuleKind:       model.RuleKindOnce,
		DelaySec:       &oneSec,
		Body:           "fenced-timer-body",
	}); err != nil {
		t.Fatal(err)
	}

	fResp, err := cli.SetFence(ctx, true)
	if err != nil || !fResp.Fenced {
		t.Fatalf("SetFence(true): %+v %v", fResp, err)
	}
	h, err := cli.Healthz(ctx)
	if err != nil || !h.Fenced {
		t.Fatalf("expected healthz fenced=true, got %+v %v", h, err)
	}

	// Writes must return 503 while fenced.
	_, err = cli.Say(ctx, model.SayRequest{ToMailboxID: "task:tsk_ack", FromMailboxID: "x", Body: "blocked"})
	var apiErr *client.APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 on Say while fenced, got %v", err)
	}
	_, err = cli.ClaimWake(ctx, model.ClaimWakeRequest{HostID: "orbit-hub", LeaseOwner: "hub"})
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 on ClaimWake while fenced, got %v", err)
	}

	// Read-only Peek still succeeds while fenced.
	peeked, err := cli.ReadMessages(ctx, model.ReadMessagesRequest{MailboxID: "task:tsk_ack", Peek: true})
	if err != nil || len(peeked.Messages) != 1 {
		t.Fatalf("expected read-only peek to succeed while fenced, got %+v %v", peeked, err)
	}

	// Wait past the 1s schedule deadline while fenced -> schedule MUST NOT fire!
	time.Sleep(1300 * time.Millisecond)
	scheds, err := cli.ListSchedules(ctx, "task:tsk_ack", "", "active")
	if err != nil || len(scheds.Schedules) != 1 {
		t.Fatalf("expected schedule to remain paused active while fenced, got %+v %v", scheds, err)
	}

	// Stream SQLite snapshot bytes over HTTP via GET /v1/admin/snapshot (works over remote --bus-url!).
	var buf bytes.Buffer
	n, err := cli.DownloadSnapshot(ctx, &buf)
	if err != nil || n == 0 || int64(buf.Len()) != n {
		t.Fatalf("DownloadSnapshot: n=%d len=%d err=%v", n, buf.Len(), err)
	}
	streamedPath := filepath.Join(tmp, "streamed.db")
	if err := os.WriteFile(streamedPath, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	snapSt, err := store.Open(ctx, streamedPath)
	if err != nil {
		t.Fatalf("open streamed snapshot: %v", err)
	}
	defer snapSt.Close()
	snapMsgs, err := snapSt.ReadDirectMessages(ctx, model.ReadMessagesRequest{MailboxID: "task:tsk_ack", Peek: true})
	if err != nil || len(snapMsgs.Messages) != 1 || snapMsgs.Messages[0].Body != "persisted before fence" {
		t.Fatalf("streamed snapshot missing expected message: %+v %v", snapMsgs, err)
	}

	// 3. Unfence -> writes succeed again AND paused overdue schedule immediately fires!
	if fResp, err := cli.SetFence(ctx, false); err != nil || fResp.Fenced {
		t.Fatalf("SetFence(false): %+v %v", fResp, err)
	}
	deadline := time.Now().Add(4 * time.Second)
	fired := false
	for time.Now().Before(deadline) {
		p, pErr := cli.ReadMessages(ctx, model.ReadMessagesRequest{MailboxID: "task:tsk_ack", Peek: true})
		if pErr == nil && len(p.Messages) >= 2 {
			fired = true
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !fired {
		t.Fatal("expected overdue schedule to fire promptly after unfencing busd")
	}
}
