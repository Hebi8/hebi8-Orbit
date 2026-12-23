package server

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-Orbit/busd/internal/client"
	"github.com/Hebi8/hebi8-Orbit/busd/internal/model"
	"github.com/Hebi8/hebi8-Orbit/busd/internal/store"
)

func TestEventsWaitAuthAndSeqProgression(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	tmpDir := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(tmpDir, "bus.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	const token = "events-wait-secret"
	srv := New(Options{
		Store:      st,
		HTTPListen: "127.0.0.1:0",
		HTTPToken:  token,
	})
	if err := srv.Start(ctx); err != nil {
		t.Fatalf("start server: %v", err)
	}
	defer func() {
		shCtx, shCancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer shCancel()
		if err := srv.Shutdown(shCtx); err != nil {
			t.Errorf("shutdown server: %v", err)
		}
	}()

	httpURL := "http://" + srv.TCPAddr()
	// 1. Auth enforcement: missing bearer token must return 401.
	resp, err := http.Get(httpURL + "/v1/events/wait?after_seq=0&wait_ms=10")
	if err != nil {
		t.Fatalf("unauth request failed: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 without bearer token, got %d", resp.StatusCode)
	}

	cl := client.New(client.Config{
		BaseURL: httpURL,
		Token:   token,
		Timeout: 10 * time.Second,
	})

	// 2. Initial seq should be 0; waiting with wait_ms=60 should time out cleanly.
	start := time.Now()
	seq, err := cl.WaitEvents(ctx, 0, 60)
	if err != nil {
		t.Fatalf("initial WaitEvents: %v", err)
	}
	if seq != 0 {
		t.Fatalf("expected initial bus_seq 0, got %d", seq)
	}
	if time.Since(start) < 40*time.Millisecond {
		t.Fatalf("expected WaitEvents to wait near timeout, returned in %v", time.Since(start))
	}

	// 3. Autonomous FireDueSchedules must advance bus_seq and wake blocked WaitEvents.
	hostID := "host-1"
	if _, err := st.UpsertMailbox(ctx, model.UpsertMailboxRequest{
		MailboxID: "mb-sched",
		HostID:    &hostID,
	}); err != nil {
		t.Fatalf("UpsertMailbox: %v", err)
	}
	afterMb, err := cl.WaitEvents(ctx, 0, 0)
	if err != nil {
		t.Fatalf("WaitEvents immediate after mailbox: %v", err)
	}
	if afterMb <= 0 {
		t.Fatalf("expected bus_seq > 0 after UpsertMailbox, got %d", afterMb)
	}

	runAt := time.Now().Add(180 * time.Millisecond).UnixMilli()
	if _, err := st.CreateSchedule(ctx, model.CreateScheduleRequest{
		OwnerMailboxID: "mb-sched",
		TargetKind:     model.TargetKindDirect,
		TargetID:       "mb-sched",
		RuleKind:       "once",
		RunAtMs:        &runAt,
		Title:          "due-soon",
	}); err != nil {
		t.Fatalf("CreateSchedule: %v", err)
	}
	afterSched, err := cl.WaitEvents(ctx, 0, 0)
	if err != nil {
		t.Fatalf("WaitEvents after CreateSchedule: %v", err)
	}
	if afterSched <= afterMb {
		t.Fatalf("expected bus_seq to advance on CreateSchedule: %d <= %d", afterSched, afterMb)
	}

	waitDone := make(chan int64, 1)
	waitErr := make(chan error, 1)
	go func() {
		got, err := cl.WaitEvents(ctx, afterSched, 5000)
		if err != nil {
			waitErr <- err
			return
		}
		waitDone <- got
	}()
	time.Sleep(220 * time.Millisecond)

	_, err = st.FireDueSchedules(ctx)
	if err != nil {
		t.Fatalf("FireDueSchedules: %v", err)
	}
	select {
	case err := <-waitErr:
		t.Fatalf("WaitEvents blocked error: %v", err)
	case got := <-waitDone:
		if got <= afterSched {
			t.Fatalf("expected bus_seq > %d after FireDueSchedules, got %d", afterSched, got)
		}
		afterSched = got
	case <-time.After(2 * time.Second):
		t.Fatalf("WaitEvents did not wake up after FireDueSchedules")
	}

	// 4. RSS poll success and failure must each advance bus_seq.
	rssResp, err := st.UpsertRSSSource(ctx, model.UpsertRSSSourceRequest{
		SourceID:           "rss-1",
		FeedURL:            "https://example.com/feed.xml",
		Title:              "Example Feed",
		SubscribeMailboxID: "mb-sched",
	})
	if err != nil {
		t.Fatalf("UpsertRSSSource: %v", err)
	}
	afterRSSUpsert, err := cl.WaitEvents(ctx, 0, 0)
	if err != nil || afterRSSUpsert <= afterSched {
		t.Fatalf("expected bus_seq advance on UpsertRSSSource: got %d err=%v (prev %d)", afterRSSUpsert, err, afterSched)
	}

	if _, _, err := st.RecordRSSPollSuccess(ctx, rssResp.Source.SourceID, rssResp.Source.FeedURL, "Example Feed", "etag-1", "", []store.FeedItemInput{
		{
			DedupKey: "entry-1",
			Title:    "RSS Entry 1",
			Summary:  "Hello",
			URL:      "https://example.com/1",
		},
	}); err != nil {
		t.Fatalf("RecordRSSPollSuccess: %v", err)
	}
	afterRSSSuccess, err := cl.WaitEvents(ctx, 0, 0)
	if err != nil || afterRSSSuccess <= afterRSSUpsert {
		t.Fatalf("expected bus_seq advance on RecordRSSPollSuccess: got %d err=%v (prev %d)", afterRSSSuccess, err, afterRSSUpsert)
	}

	if err := st.RecordRSSPollFailure(ctx, rssResp.Source.SourceID, rssResp.Source.FeedURL, "network timeout"); err != nil {
		t.Fatalf("RecordRSSPollFailure: %v", err)
	}
	afterRSSFail, err := cl.WaitEvents(ctx, 0, 0)
	if err != nil || afterRSSFail <= afterRSSSuccess {
		t.Fatalf("expected bus_seq advance on RecordRSSPollFailure: got %d err=%v (prev %d)", afterRSSFail, err, afterRSSSuccess)
	}

	// 5. Verify raw HTTP JSON payload shape has bus_seq field.
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, httpURL+"/v1/events/wait?after_seq=0&wait_ms=0", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rawResp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("raw GET failed: %v", err)
	}
	defer rawResp.Body.Close()
	if rawResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", rawResp.StatusCode)
	}
	var payload struct {
		BusSeq int64 `json:"bus_seq"`
	}
	if err := json.NewDecoder(rawResp.Body).Decode(&payload); err != nil {
		t.Fatalf("decode payload: %v", err)
	}
	if payload.BusSeq != afterRSSFail {
		t.Fatalf("expected payload bus_seq %d, got %d", afterRSSFail, payload.BusSeq)
	}
	_, _ = io.Copy(io.Discard, rawResp.Body)
}
