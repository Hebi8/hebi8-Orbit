package rss

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-Orbit/busd/internal/model"
	"github.com/Hebi8/hebi8-Orbit/busd/internal/store"
)

const sampleRSS2XML = `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0" xmlns:content="http://purl.org/rss/1.0/modules/content/">
  <channel>
    <title>Orbit Engineering Feed</title>
    <item>
      <title>Critical Security Advisory CVE-2026-0001</title>
      <link>https://example.com/posts/2</link>
      <guid>post-2</guid>
      <pubDate>Mon, 01 Jun 2026 12:00:00 +0000</pubDate>
      <description>Patch immediately on deploy-vps</description>
    </item>
    <item>
      <title>Routine Weekly Release Notes</title>
      <link>https://example.com/posts/1</link>
      <guid>post-1</guid>
      <pubDate>Sun, 31 May 2026 09:00:00 +0000</pubDate>
      <content:encoded>Minor cleanup &amp; docs refresh</content:encoded>
    </item>
  </channel>
</rss>`

const sampleAtom1XML = `<?xml version="1.0" encoding="utf-8"?>
<feed xmlns="http://www.w3.org/2005/Atom">
  <title>Orbit Atom Updates</title>
  <entry>
    <id>urn:example:atom:2</id>
    <title>Cluster Outage Notice</title>
    <link rel="self" href="https://example.com/atom/self/2"/>
    <link rel="alternate" href="https://example.com/atom/2"/>
    <published>2026-06-01T15:00:00Z</published>
    <summary>Primary node failover triggered</summary>
    <author><name>ops</name></author>
  </entry>
  <entry>
    <id>urn:example:atom:1</id>
    <title>Scheduled Maintenance</title>
    <link href="https://example.com/atom/1"/>
    <updated>2026-05-30T08:00:00Z</updated>
    <content>Completed with zero downtime</content>
  </entry>
</feed>`

func TestParseFeedRSSAndAtom(t *testing.T) {
	rssParsed, err := ParseFeed([]byte(sampleRSS2XML))
	if err != nil {
		t.Fatalf("ParseFeed RSS: %v", err)
	}
	if rssParsed.Format != "rss" || rssParsed.Title != "Orbit Engineering Feed" || len(rssParsed.Items) != 2 {
		t.Fatalf("unexpected RSS parse result: %+v", rssParsed)
	}
	// Items must be reversed into chronological (oldest-first) order.
	if rssParsed.Items[0].DedupKey != "post-1" || !strings.Contains(rssParsed.Items[0].Summary, "Minor cleanup") {
		t.Fatalf("expected oldest item post-1 first with content:encoded fallback, got %+v", rssParsed.Items[0])
	}
	if rssParsed.Items[1].DedupKey != "post-2" || rssParsed.Items[1].URL != "https://example.com/posts/2" {
		t.Fatalf("expected newest item post-2 second, got %+v", rssParsed.Items[1])
	}

	atomParsed, err := ParseFeed([]byte(sampleAtom1XML))
	if err != nil {
		t.Fatalf("ParseFeed Atom: %v", err)
	}
	if atomParsed.Format != "atom" || atomParsed.Title != "Orbit Atom Updates" || len(atomParsed.Items) != 2 {
		t.Fatalf("unexpected Atom parse result: %+v", atomParsed)
	}
	if atomParsed.Items[0].DedupKey != "urn:example:atom:1" || atomParsed.Items[0].Summary != "Completed with zero downtime" {
		t.Fatalf("unexpected first Atom item: %+v", atomParsed.Items[0])
	}
	if atomParsed.Items[1].DedupKey != "urn:example:atom:2" || atomParsed.Items[1].URL != "https://example.com/atom/2" {
		t.Fatalf("expected alternate link selected on Atom item 2, got %+v", atomParsed.Items[1])
	}
}

func TestPollerConditional304WakeMatchAndLimits(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "bus.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	// Prepare two idle subscribers: one silent (wake_mode=never), one filtered (wake_mode=match).
	zero := int64(0)
	host := "orbit-hub"
	idle := model.PresenceIdle
	_, _ = st.UpsertMailbox(ctx, model.UpsertMailboxRequest{MailboxID: "task:quiet", HostID: &host, Presence: &idle, DebounceMs: &zero})
	_, _ = st.UpsertMailbox(ctx, model.UpsertMailboxRequest{MailboxID: "task:sec", HostID: &host, Presence: &idle, DebounceMs: &zero})

	var sawIfNoneMatch atomic.Bool
	var sawIfModSince atomic.Bool
	const feedETag = `"etag-v1"`
	const feedLastMod = "Mon, 01 Jun 2026 12:00:00 GMT"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/rss.xml":
			if r.Header.Get("If-None-Match") == feedETag {
				sawIfNoneMatch.Store(true)
			}
			if r.Header.Get("If-Modified-Since") == feedLastMod {
				sawIfModSince.Store(true)
			}
			if r.Header.Get("If-None-Match") == feedETag && r.Header.Get("If-Modified-Since") == feedLastMod {
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Header().Set("ETag", feedETag)
			w.Header().Set("Last-Modified", feedLastMod)
			w.Header().Set("Content-Type", "application/rss+xml")
			_, _ = w.Write([]byte(sampleRSS2XML))

		case "/atom.xml":
			w.Header().Set("Content-Type", "application/atom+xml")
			_, _ = w.Write([]byte(sampleAtom1XML))

		case "/huge.xml":
			w.Header().Set("Content-Type", "application/xml")
			// Write > 4 MiB to test size cap.
			chunk := strings.Repeat("A", 64*1024)
			for i := 0; i < 66; i++ {
				_, _ = w.Write([]byte(chunk))
			}

		case "/fail":
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer srv.Close()

	// Register RSS 2.0 source and attach both subscribers.
	rssUpsert, err := st.UpsertRSSSource(ctx, model.UpsertRSSSourceRequest{
		SourceID:           "eng",
		FeedURL:            srv.URL + "/rss.xml",
		PollIntervalSec:    60,
		SubscribeMailboxID: "task:sec",
		WakeMode:           model.WakeModeMatch,
		WakeFilter:         "cve-2026",
	})
	if err != nil {
		t.Fatalf("upsert rss source: %v", err)
	}
	_, err = st.UpsertSubscription(ctx, model.UpsertSubscriptionRequest{
		MailboxID: "task:quiet",
		TopicID:   rssUpsert.Source.TopicID,
		WakeMode:  model.WakeModeNever,
	})
	if err != nil {
		t.Fatalf("subscribe quiet: %v", err)
	}

	// Register Atom 1.0 source subscribed by task:sec with wake_mode=match on "outage".
	atomUpsert, err := st.UpsertRSSSource(ctx, model.UpsertRSSSourceRequest{
		SourceID:           "ops",
		FeedURL:            srv.URL + "/atom.xml",
		PollIntervalSec:    60,
		SubscribeMailboxID: "task:sec",
		WakeMode:           model.WakeModeMatch,
		WakeFilter:         "outage",
	})
	if err != nil {
		t.Fatalf("upsert atom source: %v", err)
	}

	poller := NewPoller(st, WithHTTPClient(&http.Client{Timeout: 5 * time.Second}))

	// Poll RSS source first time -> 200 OK, 2 items inserted, 1 wake ticket (only task:sec for CVE item!).
	res1, err := poller.PollNow(ctx, "eng")
	if err != nil || len(res1) != 1 {
		t.Fatalf("poll eng #1: %+v err=%v", res1, err)
	}
	if res1[0].StatusCode != 200 || res1[0].InsertedItems != 2 || res1[0].WakeTickets != 1 {
		t.Fatalf("unexpected eng #1 result: %+v", res1[0])
	}

	// Verify task:quiet got 0 wake tickets, task:sec got 1 feed_alert ticket.
	quietWakes, _ := st.ListWakeTickets(ctx, "orbit-hub", "task:quiet", "all", 10)
	if len(quietWakes) != 0 {
		t.Fatalf("expected 0 wake tickets for wake_mode=never subscriber, got %+v", quietWakes)
	}
	secWakes, _ := st.ListWakeTickets(ctx, "orbit-hub", "task:sec", "pending", 10)
	if len(secWakes) != 1 || secWakes[0].Reason != model.WakeReasonFeedAlert || len(secWakes[0].FeedSeqs) != 1 {
		t.Fatalf("expected 1 feed_alert ticket for task:sec, got %+v", secWakes)
	}

	// Poll RSS source second time -> must send If-None-Match + If-Modified-Since and get 304.
	res2, err := poller.PollNow(ctx, "eng")
	if err != nil || len(res2) != 1 || !res2[0].NotModified || res2[0].StatusCode != 304 {
		t.Fatalf("expected 304 Not Modified on eng #2, got %+v err=%v", res2, err)
	}
	if !sawIfNoneMatch.Load() || !sawIfModSince.Load() {
		t.Fatalf("expected conditional request headers sent (etag=%v lastMod=%v)", sawIfNoneMatch.Load(), sawIfModSince.Load())
	}

	// Poll Atom source -> 2 items inserted, 1 matching wake coalesced onto task:sec.
	resAtom, err := poller.PollNow(ctx, "ops")
	if err != nil || len(resAtom) != 1 || resAtom[0].InsertedItems != 2 || resAtom[0].WakeTickets != 1 {
		t.Fatalf("unexpected atom poll result: %+v err=%v", resAtom, err)
	}

	// Pull news for task:quiet on eng topic -> gets both items, advances cursor.
	newsQuiet, err := st.PullNews(ctx, model.PullNewsRequest{MailboxID: "task:quiet", TopicID: rssUpsert.Source.TopicID})
	if err != nil || len(newsQuiet.Items) != 2 {
		t.Fatalf("expected 2 news items for quiet, got %+v err=%v", newsQuiet, err)
	}
	newsSecAtom, err := st.PullNews(ctx, model.PullNewsRequest{MailboxID: "task:sec", TopicID: atomUpsert.Source.TopicID})
	if err != nil || len(newsSecAtom.Items) != 2 {
		t.Fatalf("expected 2 atom news items for sec, got %+v err=%v", newsSecAtom, err)
	}

	// Test 4 MiB body limit rejection and failure backoff.
	_, err = st.UpsertRSSSource(ctx, model.UpsertRSSSourceRequest{
		SourceID:        "huge",
		FeedURL:         srv.URL + "/huge.xml",
		PollIntervalSec: 60,
	})
	if err != nil {
		t.Fatalf("upsert huge: %v", err)
	}
	resHuge, err := poller.PollNow(ctx, "huge")
	if err != nil || len(resHuge) != 1 || !strings.Contains(resHuge[0].Error, "exceeds") {
		t.Fatalf("expected 4 MiB size limit error, got %+v err=%v", resHuge, err)
	}
	hugeSrc, _ := st.GetRSSSource(ctx, "huge")
	if hugeSrc.ConsecutiveFailures != 1 || hugeSrc.NextPollAt <= hugeSrc.LastPolledAt+60*1000 {
		t.Fatalf("expected exponential failure backoff (>60s) on huge source, got %+v", hugeSrc)
	}

	// Test HTTP 500 exponential failure backoff progression.
	_, _ = st.UpsertRSSSource(ctx, model.UpsertRSSSourceRequest{
		SourceID:        "broken",
		FeedURL:         srv.URL + "/fail",
		PollIntervalSec: 60,
	})
	_, _ = poller.PollNow(ctx, "broken")
	b1, _ := st.GetRSSSource(ctx, "broken")
	_, _ = poller.PollNow(ctx, "broken")
	b2, _ := st.GetRSSSource(ctx, "broken")
	if b1.ConsecutiveFailures != 1 || b2.ConsecutiveFailures != 2 {
		t.Fatalf("expected failure counts 1 then 2, got %d then %d", b1.ConsecutiveFailures, b2.ConsecutiveFailures)
	}
	d1 := b1.NextPollAt - b1.LastPolledAt
	d2 := b2.NextPollAt - b2.LastPolledAt
	if d2 <= d1 {
		t.Fatalf("expected exponential backoff growth: d1=%dms d2=%dms", d1, d2)
	}
}

func TestP2_1_RSSFeedURLChangeResetsCacheAndDiscardsStaleWriteback(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "bus.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1.xml":
			w.Header().Set("ETag", `"etag-old"`)
			w.Header().Set("Last-Modified", "Mon, 01 Jun 2026 00:00:00 GMT")
			_, _ = w.Write([]byte(sampleRSS2XML))
		case "/v2.xml":
			if r.Header.Get("If-None-Match") != "" || r.Header.Get("If-Modified-Since") != "" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			w.Header().Set("ETag", `"etag-new"`)
			_, _ = w.Write([]byte(sampleAtom1XML))
		}
	}))
	defer srv.Close()

	poller := NewPoller(st)
	oldURL := srv.URL + "/v1.xml"
	newURL := srv.URL + "/v2.xml"

	if _, err := st.UpsertRSSSource(ctx, model.UpsertRSSSourceRequest{
		SourceID:        "reloc",
		FeedURL:         oldURL,
		PollIntervalSec: 60,
	}); err != nil {
		t.Fatalf("upsert old: %v", err)
	}
	if _, err := poller.PollNow(ctx, "reloc"); err != nil {
		t.Fatalf("poll old: %v", err)
	}
	// Record a synthetic failure on oldURL too.
	_ = st.RecordRSSPollFailure(ctx, "reloc", oldURL, "transient")

	// Update source_id=reloc to newURL -> must clear etag, last_modified, last_error, failures, and reset next_poll_at.
	upd, err := st.UpsertRSSSource(ctx, model.UpsertRSSSourceRequest{
		SourceID:        "reloc",
		FeedURL:         newURL,
		PollIntervalSec: 60,
	})
	if err != nil {
		t.Fatalf("update url: %v", err)
	}
	if upd.Source.ETag != "" || upd.Source.LastModified != "" || upd.Source.ConsecutiveFailures != 0 || upd.Source.LastError != "" {
		t.Fatalf("expected cache & error state cleared on URL change, got %+v", upd.Source)
	}

	// Simulate an in-flight stale response from oldURL trying to write back -> MUST be discarded!
	if err := st.RecordRSSPollNotModified(ctx, "reloc", oldURL, `"stale-etag"`, "Tue, 02 Jun 2026 00:00:00 GMT"); err != nil {
		t.Fatalf("stale 304 call: %v", err)
	}
	if err := st.RecordRSSPollFailure(ctx, "reloc", oldURL, "stale failure"); err != nil {
		t.Fatalf("stale failure call: %v", err)
	}
	ins, _, err := st.RecordRSSPollSuccess(ctx, "reloc", oldURL, "Stale", `"stale-etag"`, "", []store.FeedItemInput{
		{DedupKey: "stale-item", Title: "Should be ignored"},
	})
	if err != nil || ins != 0 {
		t.Fatalf("expected stale write-back discarded (ins=0), got ins=%d err=%v", ins, err)
	}

	srcAfterStale, _ := st.GetRSSSource(ctx, "reloc")
	if srcAfterStale.ETag != "" || srcAfterStale.ConsecutiveFailures != 0 || srcAfterStale.LastError != "" {
		t.Fatalf("stale write-backs must not mutate updated source: %+v", srcAfterStale)
	}

	// Polling newURL sends NO stale cache headers and succeeds with 200.
	resNew, err := poller.PollNow(ctx, "reloc")
	if err != nil || len(resNew) != 1 || resNew[0].StatusCode != 200 || resNew[0].InsertedItems != 2 {
		t.Fatalf("expected clean fetch of newURL, got %+v err=%v", resNew, err)
	}
}
