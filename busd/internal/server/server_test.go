package server

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-Orbit/busd/internal/client"
	"github.com/Hebi8/hebi8-Orbit/busd/internal/model"
	"github.com/Hebi8/hebi8-Orbit/busd/internal/store"
)

func TestServerUnixSocketTCPBearerHealthzAndLongPoll(t *testing.T) {
	ctx := context.Background()
	tmpDir, err := os.MkdirTemp("", "bus-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmpDir) })
	st, err := store.Open(ctx, filepath.Join(tmpDir, "bus.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	sockPath := ""
	if SupportsUnixSocket() {
		sockPath = filepath.Join(tmpDir, "sockdir", "busd.sock")
	}
	const token = "test-secret-bearer-token"

	srv := New(Options{
		Store:      st,
		SocketPath: sockPath,
		HTTPListen: "127.0.0.1:0",
		HTTPToken:  token,
	})
	if err := srv.Start(ctx); err != nil {
		t.Fatalf("start server: %v", err)
	}
	defer func() {
		shCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err := srv.Shutdown(shCtx); err != nil {
			t.Errorf("shutdown server: %v", err)
		}
	}()

	// Verify Unix socket & parent dir permissions on Unix.
	if runtime.GOOS != "windows" && sockPath != "" {
		dirInfo, err := os.Stat(filepath.Dir(sockPath))
		if err != nil || dirInfo.Mode().Perm() != 0o700 {
			t.Fatalf("expected socket dir perm 0700, got %v (err=%v)", dirInfo.Mode().Perm(), err)
		}
		sockInfo, err := os.Stat(sockPath)
		if err != nil || sockInfo.Mode().Perm() != 0o600 {
			t.Fatalf("expected socket perm 0600, got %v (err=%v)", sockInfo.Mode().Perm(), err)
		}

		unixCli := client.New(client.Config{SocketPath: sockPath, Timeout: 5 * time.Second})
		h, err := unixCli.Healthz(ctx)
		if err != nil || h.Status != "ok" {
			t.Fatalf("unix healthz failed: %+v err=%v", h, err)
		}
	}

	baseURL := "http://" + srv.TCPAddr()

	// 1. TCP HTTP MUST reject missing or wrong Bearer token with 401.
	respNoAuth, err := http.Get(baseURL + "/v1/healthz")
	if err != nil {
		t.Fatalf("http get no auth: %v", err)
	}
	respNoAuth.Body.Close()
	if respNoAuth.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 without token, got %d", respNoAuth.StatusCode)
	}

	badCli := client.New(client.Config{BaseURL: baseURL, Token: "wrong-token", Timeout: 5 * time.Second})
	if _, err := badCli.Healthz(ctx); err == nil {
		t.Fatalf("expected error with wrong bearer token")
	}

	// 2. Authorized HTTP client succeeds on /v1/healthz and mailbox endpoints.
	cli := client.New(client.Config{BaseURL: baseURL, Token: token, Timeout: 10 * time.Second})
	h, err := cli.Healthz(ctx)
	if err != nil || h.Status != "ok" || h.DBRW != "ok" || h.DBRO != "ok" {
		t.Fatalf("authorized healthz failed: %+v err=%v", h, err)
	}

	hostID := "orbit-hub"
	debounce := int64(250)
	_, err = cli.UpsertMailbox(ctx, model.UpsertMailboxRequest{
		MailboxID:  "task:lp",
		HostID:     &hostID,
		DebounceMs: &debounce,
	})
	if err != nil {
		t.Fatalf("upsert mailbox: %v", err)
	}

	// 3. Long-poll wake/claim: verify exact debounce wakeup without busy-wait!
	type claimResult struct {
		resp model.ClaimWakeResponse
		dur  time.Duration
		err  error
	}
	resCh := make(chan claimResult, 1)
	go func() {
		start := time.Now()
		r, err := cli.ClaimWake(ctx, model.ClaimWakeRequest{
			HostID:     hostID,
			LeaseOwner: "hub-node",
			Limit:      5,
			LeaseMs:    10000,
			WaitMs:     3000,
		})
		resCh <- claimResult{resp: r, dur: time.Since(start), err: err}
	}()

	time.Sleep(50 * time.Millisecond)
	_, err = cli.Say(ctx, model.SayRequest{
		ToMailboxID:   "task:lp",
		FromMailboxID: "user",
		Priority:      model.PriorityNormal,
		Body:          "debounced normal msg",
	})
	if err != nil {
		t.Fatalf("say debounced: %v", err)
	}

	cr := <-resCh
	if cr.err != nil || len(cr.resp.Tickets) != 1 {
		t.Fatalf("expected 1 ticket from debounced long-poll, got %+v err=%v", cr.resp, cr.err)
	}
	if cr.dur < 200*time.Millisecond || cr.dur > 1500*time.Millisecond {
		t.Fatalf("expected debounced long-poll wakeup around 300ms, got %v", cr.dur)
	}
	if _, err := cli.AckWake(ctx, model.AckWakeRequest{TicketID: cr.resp.Tickets[0].TicketID, LeaseOwner: "hub-node", LeaseSeq: cr.resp.Tickets[0].LeaseSeq}); err != nil {
		t.Fatalf("ack ticket: %v", err)
	}

	// 4. Long-poll immediate wakeup on urgent message (0ms after arrival).
	go func() {
		start := time.Now()
		r, err := cli.ClaimWake(ctx, model.ClaimWakeRequest{
			HostID:     hostID,
			LeaseOwner: "hub-node",
			Limit:      5,
			WaitMs:     3000,
		})
		resCh <- claimResult{resp: r, dur: time.Since(start), err: err}
	}()
	time.Sleep(50 * time.Millisecond)
	_, err = cli.Say(ctx, model.SayRequest{
		ToMailboxID:   "task:lp",
		FromMailboxID: "user",
		Priority:      model.PriorityUrgent,
		Body:          "urgent interrupt",
	})
	if err != nil {
		t.Fatalf("say urgent: %v", err)
	}
	crUrg := <-resCh
	if crUrg.err != nil || len(crUrg.resp.Tickets) != 1 || crUrg.resp.Tickets[0].Priority != model.PriorityUrgent {
		t.Fatalf("expected immediate urgent ticket, got %+v err=%v", crUrg.resp, crUrg.err)
	}
	if crUrg.dur > 500*time.Millisecond {
		t.Fatalf("expected immediate urgent wakeup (<500ms), got %v", crUrg.dur)
	}
}

func TestHealthzReturns503WhenDBClosed(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "bus.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}

	const token = "health-token"
	srv := New(Options{
		Store:          st,
		HTTPListen:     "127.0.0.1:0",
		HTTPToken:      token,
		DisableBgLoops: true,
	})
	if err := srv.Start(ctx); err != nil {
		t.Fatalf("start: %v", err)
	}
	defer func() {
		shCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(shCtx)
	}()

	// Close SQLite underneath the server to simulate DB failure.
	_ = st.Close()

	req, _ := http.NewRequest(http.MethodGet, "http://"+srv.TCPAddr()+"/v1/healthz", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("do healthz: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 when SQLite is unhealthy, got %d", resp.StatusCode)
	}
}

func TestServerAllRESTRoutesRoundTrip(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "bus.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	feedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`<?xml version="1.0"?><rss version="2.0"><channel><title>Demo</title><item><title>Alert</title><guid>g1</guid><description>body</description></item></channel></rss>`))
	}))
	defer feedSrv.Close()

	const token = "routes-token"
	srv := New(Options{
		Store:          st,
		HTTPListen:     "127.0.0.1:0",
		HTTPToken:      token,
		DisableBgLoops: true,
	})
	if err := srv.Start(ctx); err != nil {
		t.Fatalf("start: %v", err)
	}
	defer func() {
		shCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(shCtx)
	}()

	cli := client.New(client.Config{BaseURL: "http://" + srv.TCPAddr(), Token: token, Timeout: 5 * time.Second})

	hostID := "orbit-hub"
	zero := int64(0)
	running := model.PresenceRunning
	if _, err := cli.UpsertMailbox(ctx, model.UpsertMailboxRequest{
		MailboxID:  "task:r1",
		HostID:     &hostID,
		Presence:   &running,
		DebounceMs: &zero,
	}); err != nil {
		t.Fatalf("upsert mailbox: %v", err)
	}
	mbs, err := cli.ListMailboxes(ctx, hostID, model.LifecycleActive)
	if err != nil || len(mbs) != 1 {
		t.Fatalf("list mailboxes: %+v err=%v", mbs, err)
	}

	// Say while running + presence running->idle -> turn_end_unread wake ticket.
	if _, err := cli.Say(ctx, model.SayRequest{ToMailboxID: "task:r1", FromMailboxID: "user", Body: "check route"}); err != nil {
		t.Fatalf("say: %v", err)
	}
	pRes, err := cli.UpdatePresence(ctx, model.UpdatePresenceRequest{MailboxID: "task:r1", Presence: model.PresenceIdle})
	if err != nil || pRes.WakeTicket == nil {
		t.Fatalf("presence running->idle: %+v err=%v", pRes, err)
	}

	// HookCheck via REST.
	hk, err := cli.HookCheck(ctx, "task:r1", true)
	if err != nil || hk.UnreadCount != 1 {
		t.Fatalf("hook check: %+v err=%v", hk, err)
	}

	// Wake claim -> list -> nack -> read messages.
	claimRes, err := cli.ClaimWake(ctx, model.ClaimWakeRequest{HostID: hostID, LeaseOwner: "hub-1", Limit: 5})
	if err != nil || len(claimRes.Tickets) != 1 {
		t.Fatalf("claim wake: %+v err=%v", claimRes, err)
	}
	wakeList, err := cli.ListWake(ctx, hostID, "task:r1", model.WakeStateLeased)
	if err != nil || len(wakeList) != 1 {
		t.Fatalf("list wake: %+v err=%v", wakeList, err)
	}
	if _, err := cli.NackWake(ctx, model.NackWakeRequest{TicketID: claimRes.Tickets[0].TicketID, LeaseOwner: "hub-1", LeaseSeq: claimRes.Tickets[0].LeaseSeq, Error: "busy"}); err != nil {
		t.Fatalf("nack wake: %v", err)
	}
	readRes, err := cli.ReadMessages(ctx, model.ReadMessagesRequest{MailboxID: "task:r1"})
	if err != nil || len(readRes.Messages) != 1 {
		t.Fatalf("read messages: %+v err=%v", readRes, err)
	}

	// Subscriptions + IngestEvent (topic & direct) + PullNews + DeleteSubscription.
	if _, err := cli.UpsertSubscription(ctx, model.UpsertSubscriptionRequest{
		MailboxID: "task:r1",
		TopicID:   "webhook:deploy",
		WakeMode:  model.WakeModeNever,
	}); err != nil {
		t.Fatalf("upsert sub: %v", err)
	}
	subs, err := cli.ListSubscriptions(ctx, "task:r1", false)
	if err != nil || len(subs.Subscriptions) != 1 {
		t.Fatalf("list subs: %+v err=%v", subs, err)
	}
	if _, err := cli.IngestEvent(ctx, model.IngestEventRequest{
		TopicID:  "webhook:deploy",
		DedupKey: "dep-1",
		Title:    "Deployed",
		Summary:  "v1 deployed to deploy-vps",
	}); err != nil {
		t.Fatalf("ingest topic: %v", err)
	}
	if _, err := cli.IngestEvent(ctx, model.IngestEventRequest{
		ToMailboxID:    "task:r1",
		Body:           "direct webhook ping",
		IdempotencyKey: "wh-1",
	}); err != nil {
		t.Fatalf("ingest direct: %v", err)
	}
	news, err := cli.PullNews(ctx, model.PullNewsRequest{MailboxID: "task:r1", TopicID: "webhook:deploy"})
	if err != nil || len(news.Items) != 1 {
		t.Fatalf("pull news: %+v err=%v", news, err)
	}
	if err := cli.DeleteSubscription(ctx, model.DeleteSubscriptionRequest{MailboxID: "task:r1", TopicID: "webhook:deploy"}); err != nil {
		t.Fatalf("delete sub: %v", err)
	}

	// RSS upsert + list + poll-now.
	if _, err := cli.UpsertRSSSource(ctx, model.UpsertRSSSourceRequest{
		SourceID:        "demo",
		FeedURL:         feedSrv.URL + "/rss.xml",
		PollIntervalSec: 60,
	}); err != nil {
		t.Fatalf("upsert rss: %v", err)
	}
	rssList, err := cli.ListRSSSources(ctx, true)
	if err != nil || len(rssList.Sources) != 1 {
		t.Fatalf("list rss: %+v err=%v", rssList, err)
	}
	pollRes, err := cli.PollRSSNow(ctx, "demo")
	if err != nil || len(pollRes.Results) != 1 || pollRes.Results[0].InsertedItems != 1 {
		t.Fatalf("poll rss now: %+v err=%v", pollRes, err)
	}

	// Schedule create + list + cancel.
	delay := 120
	scRes, err := cli.CreateSchedule(ctx, model.CreateScheduleRequest{
		OwnerMailboxID: "task:r1",
		TargetKind:     model.TargetKindDirect,
		TargetID:       "task:r1",
		RuleKind:       model.RuleKindOnce,
		DelaySec:       &delay,
		Body:           "later",
	})
	if err != nil {
		t.Fatalf("create schedule: %v", err)
	}
	scList, err := cli.ListSchedules(ctx, "task:r1", "", model.ScheduleStateActive)
	if err != nil || len(scList.Schedules) != 1 {
		t.Fatalf("list schedules: %+v err=%v", scList, err)
	}
	if _, err := cli.CancelSchedule(ctx, model.CancelScheduleRequest{
		ScheduleID:     scRes.Schedule.ScheduleID,
		OwnerMailboxID: "task:r1",
	}); err != nil {
		t.Fatalf("cancel schedule: %v", err)
	}
}

func TestGracefulShutdownCancelsInFlightHandlerBeforeStoreClose(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "bus.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}

	upstreamEntered := make(chan struct{})
	upstreamCancelled := make(chan struct{})
	stalledFeed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(upstreamEntered)
		<-r.Context().Done()
		close(upstreamCancelled)
	}))
	defer stalledFeed.Close()

	_, err = st.UpsertRSSSource(ctx, model.UpsertRSSSourceRequest{
		SourceID:        "stalled",
		FeedURL:         stalledFeed.URL + "/slow.xml",
		PollIntervalSec: 60,
	})
	if err != nil {
		t.Fatalf("upsert rss: %v", err)
	}

	const token = "shutdown-token"
	srv := New(Options{
		Store:          st,
		HTTPListen:     "127.0.0.1:0",
		HTTPToken:      token,
		DisableBgLoops: true,
	})
	if err := srv.Start(ctx); err != nil {
		t.Fatalf("start: %v", err)
	}

	cli := client.New(client.Config{BaseURL: "http://" + srv.TCPAddr(), Token: token, Timeout: 10 * time.Second})
	pollDone := make(chan error, 1)
	go func() {
		_, err := cli.PollRSSNow(ctx, "stalled")
		pollDone <- err
	}()

	select {
	case <-upstreamEntered:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for in-flight /v1/rss/poll-now to hit upstream")
	}

	start := time.Now()
	shCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := srv.Shutdown(shCtx); err != nil {
		t.Fatalf("Shutdown returned error: %v", err)
	}
	// Closing store immediately after Shutdown MUST be completely safe because handlerWG drained.
	if err := st.Close(); err != nil {
		t.Fatalf("close store after shutdown: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 1500*time.Millisecond {
		t.Fatalf("expected fast cancellation of in-flight handler on Shutdown, took %v", elapsed)
	}

	select {
	case <-upstreamCancelled:
	case <-time.After(time.Second):
		t.Fatalf("expected in-flight handler context cancellation to propagate to upstream fetch")
	}
	<-pollDone
}

func TestUnixSocketDirPermAndNoDoubleRemove(t *testing.T) {
	if runtime.GOOS == "windows" || !SupportsUnixSocket() {
		t.Skip("unix socket test only runs on non-Windows")
	}
	ctx := context.Background()
	// Use a short temp dir so Unix socket path stays well below the 104/108-byte sun_path limit.
	shortDir, err := os.MkdirTemp("", "busd-p12-*")
	if err != nil {
		t.Fatalf("mkdirtemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(shortDir) })

	existingDir := filepath.Join(shortDir, "pub")
	if err := os.MkdirAll(existingDir, 0o755); err != nil {
		t.Fatalf("mkdir existing parent: %v", err)
	}
	if err := os.Chmod(existingDir, 0o755); err != nil {
		t.Fatalf("chmod existing parent: %v", err)
	}

	st, err := store.Open(ctx, filepath.Join(shortDir, "bus.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	sockPath := filepath.Join(existingDir, "b.sock")
	srv1 := New(Options{
		Store:          st,
		SocketPath:     sockPath,
		DisableBgLoops: true,
	})
	if err := srv1.Start(ctx); err != nil {
		t.Fatalf("start srv1: %v", err)
	}

	// Existing parent dir MUST keep 0755 (never chmod'd to 0700).
	parentInfo, err := os.Stat(existingDir)
	if err != nil || parentInfo.Mode().Perm() != 0o755 {
		t.Fatalf("expected existing parent dir perm preserved as 0755, got %v (err=%v)", parentInfo.Mode().Perm(), err)
	}
	// Socket file itself MUST be 0600.
	sockInfo, err := os.Stat(sockPath)
	if err != nil || sockInfo.Mode().Perm() != 0o600 {
		t.Fatalf("expected socket perm 0600, got %v (err=%v)", sockInfo.Mode().Perm(), err)
	}

	// Simulate an active background goroutine inside srv1.bgWG that delays Shutdown return
	// AFTER UnixListener.Close() has already unlinked sockPath, while srv2 binds the same path.
	releaseBg := make(chan struct{})
	srv1.bgWG.Add(1)
	go func() {
		defer srv1.bgWG.Done()
		<-releaseBg
	}()

	sh1Done := make(chan error, 1)
	go func() {
		shCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		sh1Done <- srv1.Shutdown(shCtx)
	}()

	// Wait for srv1's UnixListener.Close() to unlink sockPath cleanly.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Lstat(sockPath); os.IsNotExist(err) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := os.Lstat(sockPath); !os.IsNotExist(err) {
		close(releaseBg)
		t.Fatalf("expected srv1 UnixListener.Close() to unlink sockPath, stat err=%v", err)
	}

	// Start srv2 on the exact same sockPath while srv1.Shutdown is still draining bgWG.
	srv2 := New(Options{
		Store:          st,
		SocketPath:     sockPath,
		DisableBgLoops: true,
	})
	if err := srv2.Start(ctx); err != nil {
		close(releaseBg)
		t.Fatalf("start srv2 on same path during srv1 drain: %v", err)
	}
	defer func() {
		shCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv2.Shutdown(shCtx)
	}()

	// Release srv1's draining goroutine and wait for srv1.Shutdown to finish.
	close(releaseBg)
	if err := <-sh1Done; err != nil {
		t.Fatalf("srv1 shutdown: %v", err)
	}

	// srv1 MUST NOT have removed srv2's socket!
	cli2 := client.New(client.Config{SocketPath: sockPath, Timeout: 2 * time.Second})
	h, err := cli2.Healthz(ctx)
	if err != nil || h.Status != "ok" {
		t.Fatalf("expected srv2 socket intact after srv1 Shutdown completed, got %+v err=%v", h, err)
	}
}

func TestLongPollNoSpinLeaseSeqHTTPAndLargePayload(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "bus.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	const token = "edge-token"
	srv := New(Options{
		Store:          st,
		HTTPListen:     "127.0.0.1:0",
		HTTPToken:      token,
		DisableBgLoops: true,
	})
	if err := srv.Start(ctx); err != nil {
		t.Fatalf("start: %v", err)
	}
	defer func() {
		shCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(shCtx)
	}()

	cli := client.New(client.Config{BaseURL: "http://" + srv.TCPAddr(), Token: token, Timeout: 10 * time.Second})
	hostID := "orbit-hub"
	zero := int64(0)
	_, _ = cli.UpsertMailbox(ctx, model.UpsertMailboxRequest{MailboxID: "task:edge", HostID: &hostID, DebounceMs: &zero})

	// Ticket 1 leased; urgent Ticket 2 pending -> long-poll wait_ms=150 must wait cleanly and return 0 tickets.
	_, _ = cli.Say(ctx, model.SayRequest{ToMailboxID: "task:edge", FromMailboxID: "user", Body: "m1"})
	c1, err := cli.ClaimWake(ctx, model.ClaimWakeRequest{HostID: hostID, LeaseOwner: "hub-1", Limit: 5, LeaseMs: 10000})
	if err != nil || len(c1.Tickets) != 1 {
		t.Fatalf("claim m1: %+v err=%v", c1, err)
	}
	_, _ = cli.Say(ctx, model.SayRequest{ToMailboxID: "task:edge", FromMailboxID: "user", Priority: model.PriorityUrgent, Body: "urgent m2"})

	start := time.Now()
	cWait, err := cli.ClaimWake(ctx, model.ClaimWakeRequest{HostID: hostID, LeaseOwner: "hub-2", Limit: 5, WaitMs: 150})
	elapsed := time.Since(start)
	if err != nil || len(cWait.Tickets) != 0 {
		t.Fatalf("expected 0 tickets while head ticket leased, got %+v err=%v", cWait, err)
	}
	if elapsed < 100*time.Millisecond {
		t.Fatalf("expected clean wait ~150ms, returned too fast in %v", elapsed)
	}

	// Ack with missing lease_seq=0 -> HTTP 400.
	_, err = cli.AckWake(ctx, model.AckWakeRequest{TicketID: c1.Tickets[0].TicketID, LeaseOwner: "hub-1", LeaseSeq: 0})
	var apiErr *client.APIError
	if err == nil || !strings.Contains(err.Error(), "400") {
		t.Fatalf("expected HTTP 400 on lease_seq=0, got %v (%T)", err, apiErr)
	}

	// Ack with stale lease_seq=99 -> HTTP 409.
	_, err = cli.AckWake(ctx, model.AckWakeRequest{TicketID: c1.Tickets[0].TicketID, LeaseOwner: "hub-1", LeaseSeq: 99})
	if err == nil || !strings.Contains(err.Error(), "409") {
		t.Fatalf("expected HTTP 409 on mismatched lease_seq, got %v", err)
	}

	// Large single ~3.1 MiB message full of '<>&' (worst-case JSON HTML-escape characters)
	// round-trips intact over HTTP without client truncation after commit.
	_, _ = cli.ReadMessages(ctx, model.ReadMessagesRequest{MailboxID: "task:edge"})
	bigBody := strings.Repeat("<>", 1550*1024) // ~3.1 MiB of '<' and '>'
	if _, err := cli.Say(ctx, model.SayRequest{ToMailboxID: "task:edge", FromMailboxID: "user", Body: bigBody}); err != nil {
		t.Fatalf("say 3.1 MiB angle-brackets: %v", err)
	}
	readBig, err := cli.ReadMessages(ctx, model.ReadMessagesRequest{MailboxID: "task:edge"})
	if err != nil || len(readBig.Messages) != 1 || readBig.Messages[0].Body != bigBody {
		t.Fatalf("expected intact 3.1 MiB '<>' message over HTTP, got len=%d err=%v", len(readBig.Messages), err)
	}

	// Same ~3.1 MiB '<>' summary in feed news pull round-trips intact without truncating after cursor advance.
	_, _ = cli.UpsertSubscription(ctx, model.UpsertSubscriptionRequest{MailboxID: "task:edge", TopicID: "board:edge", WakeMode: model.WakeModeNever})
	if _, err := cli.IngestEvent(ctx, model.IngestEventRequest{TopicID: "board:edge", DedupKey: "big-angle-1", Title: "big", Summary: bigBody}); err != nil {
		t.Fatalf("ingest 3.1 MiB angle-brackets: %v", err)
	}
	pullBig, err := cli.PullNews(ctx, model.PullNewsRequest{MailboxID: "task:edge", TopicID: "board:edge"})
	if err != nil || len(pullBig.Items) != 1 || pullBig.Items[0].Summary != bigBody {
		t.Fatalf("expected intact 3.1 MiB '<>' feed item over HTTP, got len=%d err=%v", len(pullBig.Items), err)
	}
}

func TestWakeListMultiStateAndActiveNotHiddenBehindAcked(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "bus.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	const token = "wake-list-token"
	srv := New(Options{
		Store:          st,
		HTTPListen:     "127.0.0.1:0",
		HTTPToken:      token,
		DisableBgLoops: true,
	})
	if err := srv.Start(ctx); err != nil {
		t.Fatalf("start: %v", err)
	}
	defer func() {
		shCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(shCtx)
	}()

	hostID := "orbit-hub"
	zero := int64(0)
	mb := "task:hebi8_main"
	if _, err := st.UpsertMailbox(ctx, model.UpsertMailboxRequest{
		MailboxID:  mb,
		HostID:     &hostID,
		DebounceMs: &zero,
	}); err != nil {
		t.Fatalf("upsert mailbox: %v", err)
	}

	// Seed 65 historical acked tickets followed by 210 old failed tickets, then 1 leased and 1 pending ticket.
	for i := 1; i <= 65; i++ {
		if _, err := st.SendDirectMessage(ctx, model.SayRequest{
			ToMailboxID: mb, FromMailboxID: "user", Body: fmt.Sprintf("acked-%d", i),
		}); err != nil {
			t.Fatalf("send acked %d: %v", i, err)
		}
		claimed, err := st.ClaimWakeTickets(ctx, model.ClaimWakeRequest{HostID: hostID, LeaseOwner: "hub", Limit: 5})
		if err != nil || len(claimed) != 1 {
			t.Fatalf("claim acked %d: %v len=%d", i, err, len(claimed))
		}
		if _, err := st.AckWakeTicket(ctx, model.AckWakeRequest{
			TicketID: claimed[0].TicketID, LeaseOwner: "hub", LeaseSeq: claimed[0].LeaseSeq, ConsumeItems: true,
		}); err != nil {
			t.Fatalf("ack %d: %v", i, err)
		}
	}

	// Create 210 failed tickets via direct store insert to simulate long-running DLQ history.
	if err := st.WithWriteTx(ctx, func(tx *sql.Tx) error {
		for i := 1; i <= 210; i++ {
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO wake_tickets(ticket_id, host_id, mailbox_id, reason, priority, summary, msg_ids_json, feed_seqs_json, state, attempts, available_at_ms, created_at, updated_at)
				VALUES (?, ?, ?, 'direct_message', 'normal', 'old fail', ?, '[]', 'failed', 5, 1, ?, ?)
			`, fmt.Sprintf("wt_fail_%03d", i), hostID, mb, fmt.Sprintf(`["msg_fail_%03d"]`, i), int64(i), int64(i)); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed failed tickets: %v", err)
	}

	// Add 1 leased ticket + 1 pending ticket AFTER all 275 historical tickets.
	if _, err := st.SendDirectMessage(ctx, model.SayRequest{
		ToMailboxID: mb, FromMailboxID: "user", Body: "active-leased",
	}); err != nil {
		t.Fatalf("send leased: %v", err)
	}
	leasedClaim, err := st.ClaimWakeTickets(ctx, model.ClaimWakeRequest{HostID: hostID, LeaseOwner: "hub", Limit: 5, LeaseMs: 30000})
	if err != nil || len(leasedClaim) != 1 {
		t.Fatalf("claim leased: %v len=%d", err, len(leasedClaim))
	}
	if _, err := st.SendDirectMessage(ctx, model.SayRequest{
		ToMailboxID: mb, FromMailboxID: "user", Body: "active-pending",
	}); err != nil {
		t.Fatalf("send pending: %v", err)
	}

	// 1. Multi-state query state=pending,leased,failed&limit=200 must put active tickets FIRST (never hidden
	//    behind 65 acked OR 210 old failed tickets) and include newest failed tickets.
	var multiResp struct {
		Tickets []model.WakeTicket `json:"tickets"`
	}
	busRequest(t, srv, "/v1/wake/list?host_id=orbit-hub&mailbox_id="+mb+"&state=pending,leased,failed&limit=200", "", http.StatusOK, &multiResp)
	if len(multiResp.Tickets) != 200 {
		t.Fatalf("expected 200 tickets, got %d", len(multiResp.Tickets))
	}
	if multiResp.Tickets[0].State != model.WakeStateLeased || multiResp.Tickets[1].State != model.WakeStatePending {
		t.Fatalf("expected leased then pending first (FIFO), got [0]=%s [1]=%s", multiResp.Tickets[0].State, multiResp.Tickets[1].State)
	}
	if multiResp.Tickets[2].TicketID != "wt_fail_210" {
		t.Fatalf("expected newest failed ticket wt_fail_210 at index 2, got %s", multiResp.Tickets[2].TicketID)
	}
	for _, tk := range multiResp.Tickets {
		if tk.State == model.WakeStateAcked || tk.State == model.WakeStateSkipped {
			t.Fatalf("multi-state filter leaked settled ticket: %+v", tk)
		}
	}

	// 2. state=active returns strictly pending + leased tickets in FIFO order.
	var activeResp struct {
		Tickets []model.WakeTicket `json:"tickets"`
	}
	busRequest(t, srv, "/v1/wake/list?host_id=orbit-hub&mailbox_id="+mb+"&state=active&limit=50", "", http.StatusOK, &activeResp)
	if len(activeResp.Tickets) != 2 || activeResp.Tickets[0].State != model.WakeStateLeased || activeResp.Tickets[1].State != model.WakeStatePending {
		t.Fatalf("expected strictly [leased, pending] for state=active, got %+v", activeResp.Tickets)
	}

	// 3. Invalid limit with state filter returns 400.
	busRequest(t, srv, "/v1/wake/list?host_id=orbit-hub&mailbox_id="+mb+"&state=active&limit=201", "", http.StatusBadRequest, nil)
	busRequest(t, srv, "/v1/wake/list?host_id=orbit-hub&mailbox_id="+mb+"&state=active&limit=0", "", http.StatusBadRequest, nil)
}
