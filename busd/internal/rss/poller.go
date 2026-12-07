package rss

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/Hebi8/hebi8-Orbit/busd/internal/model"
	"github.com/Hebi8/hebi8-Orbit/busd/internal/store"
)

const (
	MaxFeedBytes       = 4 << 20 // 4 MiB response body cap
	DefaultHTTPTimeout = 15 * time.Second
	maxPollerIdleWait  = 30 * time.Second
)

// Poller periodically fetches registered RSS 2.0 / Atom 1.0 sources using
// conditional HTTP requests (ETag / Last-Modified) and ingests new items into Store.
type Poller struct {
	store      *store.Store
	httpClient *http.Client
	userAgent  string
	fenceMu    sync.RWMutex
	fenceCheck func() bool
}

// SetFenceCheck installs a callback that pauses RSS polling while busd is fenced for handover.
func (p *Poller) SetFenceCheck(fn func() bool) {
	p.fenceMu.Lock()
	p.fenceCheck = fn
	p.fenceMu.Unlock()
}

func (p *Poller) isFenced() bool {
	p.fenceMu.RLock()
	fn := p.fenceCheck
	p.fenceMu.RUnlock()
	return fn != nil && fn()
}

type PollerOption func(*Poller)

func WithHTTPClient(c *http.Client) PollerOption {
	return func(p *Poller) {
		if c != nil {
			p.httpClient = c
		}
	}
}

func NewPoller(st *store.Store, opts ...PollerOption) *Poller {
	p := &Poller{
		store: st,
		httpClient: &http.Client{
			Timeout: DefaultHTTPTimeout,
		},
		userAgent: "h8o-busd/1.0",
	}
	for _, opt := range opts {
		opt(p)
	}
	return p
}

// Start runs the background RSS polling loop tracked by wg until ctx is cancelled.
func (p *Poller) Start(ctx context.Context, wg *sync.WaitGroup) {
	wg.Add(1)
	go func() {
		defer wg.Done()
		p.Run(ctx)
	}()
}

// Run executes due RSS polls and sleeps until the next scheduled poll or store change notification.
func (p *Poller) Run(ctx context.Context) {
	for {
		if ctx.Err() != nil {
			return
		}
		if p.isFenced() {
			timer := time.NewTimer(200 * time.Millisecond)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-p.store.RSSNotify():
				timer.Stop()
			case <-timer.C:
			}
			continue
		}
		sources, err := p.store.ListDueRSSSources(ctx)
		if err == nil {
			for _, src := range sources {
				if ctx.Err() != nil {
					return
				}
				if p.isFenced() {
					break
				}
				_ = p.pollSource(ctx, src)
			}
		}

		wait := maxPollerIdleWait
		if nextMs, found, err := p.store.NextRSSPollAt(ctx); err == nil && found {
			diff := time.Until(time.UnixMilli(nextMs))
			if diff <= 0 {
				diff = 50 * time.Millisecond
			}
			if diff < wait {
				wait = diff
			}
		}

		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-p.store.RSSNotify():
			timer.Stop()
		case <-timer.C:
		}
	}
}

// PollNow immediately polls either a single source_id or all enabled sources (when sourceID == "").
func (p *Poller) PollNow(ctx context.Context, sourceID string) ([]model.RSSPollResult, error) {
	sourceID = strings.TrimSpace(sourceID)
	var targets []model.RSSSource
	if sourceID != "" {
		src, err := p.store.GetRSSSource(ctx, sourceID)
		if err != nil {
			return nil, err
		}
		targets = []model.RSSSource{src}
	} else {
		var err error
		targets, err = p.store.ListRSSSources(ctx, true)
		if err != nil {
			return nil, err
		}
	}

	results := make([]model.RSSPollResult, 0, len(targets))
	for _, src := range targets {
		if ctx.Err() != nil {
			return results, ctx.Err()
		}
		results = append(results, p.pollSource(ctx, src))
	}
	return results, nil
}

func (p *Poller) pollSource(ctx context.Context, src model.RSSSource) model.RSSPollResult {
	res := model.RSSPollResult{
		SourceID: src.SourceID,
		TopicID:  src.TopicID,
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, src.FeedURL, nil)
	if err != nil {
		res.Error = err.Error()
		_ = p.store.RecordRSSPollFailure(ctx, src.SourceID, src.FeedURL, res.Error)
		return res
	}
	req.Header.Set("User-Agent", p.userAgent)
	req.Header.Set("Accept", "application/rss+xml, application/atom+xml, application/xml, text/xml;q=0.9, */*;q=0.1")
	if src.ETag != "" {
		req.Header.Set("If-None-Match", src.ETag)
	}
	if src.LastModified != "" {
		req.Header.Set("If-Modified-Since", src.LastModified)
	}

	resp, err := p.httpClient.Do(req)
	if err != nil {
		res.Error = fmt.Sprintf("fetch feed: %v", err)
		_ = p.store.RecordRSSPollFailure(ctx, src.SourceID, src.FeedURL, res.Error)
		return res
	}
	defer resp.Body.Close()

	res.StatusCode = resp.StatusCode
	newETag := strings.TrimSpace(resp.Header.Get("ETag"))
	newLastMod := strings.TrimSpace(resp.Header.Get("Last-Modified"))

	if resp.StatusCode == http.StatusNotModified {
		res.NotModified = true
		if err := p.store.RecordRSSPollNotModified(ctx, src.SourceID, src.FeedURL, newETag, newLastMod); err != nil {
			res.Error = err.Error()
		}
		return res
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		res.Error = fmt.Sprintf("unexpected HTTP status %d", resp.StatusCode)
		_ = p.store.RecordRSSPollFailure(ctx, src.SourceID, src.FeedURL, res.Error)
		return res
	}

	// Enforce strict 4 MiB response body cap.
	raw, err := io.ReadAll(io.LimitReader(resp.Body, MaxFeedBytes+1))
	if err != nil {
		res.Error = fmt.Sprintf("read feed body: %v", err)
		_ = p.store.RecordRSSPollFailure(ctx, src.SourceID, src.FeedURL, res.Error)
		return res
	}
	if len(raw) > MaxFeedBytes {
		res.Error = fmt.Sprintf("feed response exceeds %d byte limit", MaxFeedBytes)
		_ = p.store.RecordRSSPollFailure(ctx, src.SourceID, src.FeedURL, res.Error)
		return res
	}

	parsed, err := ParseFeed(raw)
	if err != nil {
		res.Error = fmt.Sprintf("parse feed: %v", err)
		_ = p.store.RecordRSSPollFailure(ctx, src.SourceID, src.FeedURL, res.Error)
		return res
	}

	res.FetchedItems = len(parsed.Items)
	inserted, wakes, err := p.store.RecordRSSPollSuccess(ctx, src.SourceID, src.FeedURL, parsed.Title, newETag, newLastMod, parsed.Items)
	if err != nil {
		res.Error = err.Error()
		return res
	}
	res.InsertedItems = inserted
	res.WakeTickets = wakes
	return res
}
