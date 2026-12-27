package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

const (
	defaultGitHubAPIBaseURL = "https://api.github.com"
	githubPollResponseLimit = 4 << 20 // 4 MiB
	githubTokenHitTTL       = 5 * time.Minute
	githubTokenMissTTL      = 60 * time.Second
	githubCursorMaxIDs      = 64
)

// GitHubPollResult summarizes one manual or background ETag poll pass for a github_sources row.
type GitHubPollResult struct {
	SourceID      string `json:"source_id"`
	Repo          string `json:"repo"`
	NotModified   bool   `json:"not_modified,omitempty"`
	Baselined     bool   `json:"baselined,omitempty"`
	EmittedEvents int    `json:"emitted_events"`
	StatusCode    int    `json:"status_code,omitempty"`
	Error         string `json:"error,omitempty"`
}

type githubOutboundEvent struct {
	DedupKey string
	Event    string
	Action   string
	Status   string
	Title    string
	Summary  string
	URL      string
	Severity string
	Payload  json.RawMessage
}

type githubIDCursor struct {
	Initialized bool    `json:"initialized"`
	SeenIDs     []int64 `json:"seenIds,omitempty"`
	MaxID       int64   `json:"maxId,omitempty"`
}

type githubWorkflowRunCursor struct {
	Initialized bool     `json:"initialized"`
	SeenKeys    []string `json:"seenKeys,omitempty"`
	SeenIDs     []int64  `json:"seenIds,omitempty"` // legacy attempt=1 compatibility
	MaxID       int64    `json:"maxId,omitempty"`
}

type githubPRCursor struct {
	Initialized bool              `json:"initialized"`
	States      map[string]string `json:"states,omitempty"`
	MaxUpdated  string            `json:"maxUpdated,omitempty"`
}

func (s *Server) resolveGitHubAPIBase() string {
	if base := strings.TrimRight(strings.TrimSpace(s.githubAPIBaseURL), "/"); base != "" {
		return base
	}
	return defaultGitHubAPIBaseURL
}

func (s *Server) resolveGitHubHTTPClient() *http.Client {
	if s.githubHTTPClient != nil {
		return s.githubHTTPClient
	}
	return &http.Client{Timeout: 12 * time.Second}
}

// resolveGitHubToken performs zero-config local token discovery without persisting tokens to SQLite:
// GITHUB_TOKEN -> GH_TOKEN -> cached `gh auth token` (with short timeout), silently falling back to anonymous.
func (s *Server) resolveGitHubToken(ctx context.Context) string {
	if s.githubTokenResolver != nil {
		return strings.TrimSpace(s.githubTokenResolver(ctx))
	}
	if tok := strings.TrimSpace(os.Getenv("GITHUB_TOKEN")); tok != "" {
		return tok
	}
	if tok := strings.TrimSpace(os.Getenv("GH_TOKEN")); tok != "" {
		return tok
	}
	now := time.Now()
	s.githubTokenMu.Lock()
	if now.Before(s.githubTokenCacheUntil) {
		cached := s.githubTokenCache
		s.githubTokenMu.Unlock()
		return cached
	}
	s.githubTokenMu.Unlock()

	cmdCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(cmdCtx, "gh", "auth", "token").Output()
	tok := ""
	ttl := githubTokenMissTTL
	if err == nil {
		if trimmed := strings.TrimSpace(string(out)); trimmed != "" {
			tok = trimmed
			ttl = githubTokenHitTTL
		}
	}
	s.githubTokenMu.Lock()
	s.githubTokenCache = tok
	s.githubTokenCacheUntil = time.Now().Add(ttl)
	s.githubTokenMu.Unlock()
	return tok
}

func (s *Server) handleBusListGitHubSources(w http.ResponseWriter, r *http.Request) {
	sources, err := s.store.ListGitHubSources(r.Context())
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "ERR_GITHUB_LIST", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"sources": sources})
}

func (s *Server) handleBusGitHubPost(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Action          string                `json:"action,omitempty"`
		SourceID        string                `json:"source_id,omitempty"`
		Repo            string                `json:"repo,omitempty"`
		Events          []string              `json:"events,omitempty"`
		BranchFilter    string                `json:"branch_filter,omitempty"`
		WorkflowFilter  string                `json:"workflow_filter,omitempty"`
		Mode            string                `json:"mode,omitempty"`
		TopicID         string                `json:"topic_id,omitempty"`
		TargetMailbox   string                `json:"target_mailbox,omitempty"`
		FactTemplate    string                `json:"fact_template,omitempty"`
		Meta            *protocol.WebhookMeta `json:"meta,omitempty"`
		PollIntervalSec int                   `json:"poll_interval_sec,omitempty"`
		Enabled         *bool                 `json:"enabled,omitempty"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_JSON", "invalid request body")
		return
	}

	switch strings.ToLower(strings.TrimSpace(req.Action)) {
	case "poll_now":
		sourceID := strings.TrimSpace(req.SourceID)
		if sourceID == "" {
			writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_INPUT", "source_id is required for action=poll_now")
			return
		}
		src, err := s.store.GetGitHubSource(r.Context(), sourceID)
		if errors.Is(err, store.ErrNotFound) {
			writeAPIError(w, http.StatusNotFound, "ERR_GITHUB_NOT_FOUND", err.Error())
			return
		}
		if err != nil {
			writeAPIError(w, http.StatusInternalServerError, "ERR_GITHUB_LOOKUP", err.Error())
			return
		}
		res, updated := s.pollOneGitHubSource(r.Context(), src)
		writeJSON(w, http.StatusOK, map[string]any{
			"results": []GitHubPollResult{res},
			"source":  updated,
		})
		return

	case "", "upsert":
		mode := strings.ToLower(strings.TrimSpace(req.Mode))
		if mode == "" {
			mode = "inbox"
		}
		targetMB := strings.TrimSpace(req.TargetMailbox)
		spawnTarget := mode == "immediate" && strings.HasPrefix(targetMB, "spawn:")
		if req.Meta != nil && req.Meta.Spawn != nil && !spawnTarget {
			writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_INPUT", "meta.spawn requires an immediate spawn target")
			return
		}
		if spawnTarget {
			projectID, _ := parseSpawnMailboxID(targetMB)
			proj, err := s.webhookSpawnProject(r.Context(), projectID, req.Meta)
			if errors.Is(err, store.ErrInvalidInput) {
				writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_INPUT", err.Error())
				return
			}
			if err != nil {
				writeAPIError(w, http.StatusInternalServerError, "ERR_PROJECT_LOOKUP", err.Error())
				return
			}
			if s.bus != nil && s.bus.Enabled() {
				if err := s.registerBusSpawnMailbox(r.Context(), proj); err != nil {
					writeBusUpstreamError(w, err)
					return
				}
			}
			targetMB = spawnMailboxID(proj.ProjectID)
		} else if mode == "immediate" && targetMB != "" {
			resolved, st, code, err := s.ensureRestBusMailboxIfTask(r.Context(), targetMB)
			if err != nil {
				writeAPIError(w, st, code, err.Error())
				return
			}
			targetMB = resolved
		}
		s.githubEnsureMu.Lock()
		src, ev, err := s.store.UpsertGitHubSourceWithEvent(r.Context(), store.UpsertGitHubSourceParams{
			SourceID:        req.SourceID,
			Repo:            req.Repo,
			Events:          req.Events,
			BranchFilter:    req.BranchFilter,
			WorkflowFilter:  req.WorkflowFilter,
			Mode:            mode,
			TopicID:         req.TopicID,
			TargetMailbox:   targetMB,
			FactTemplate:    req.FactTemplate,
			Meta:            req.Meta,
			PollIntervalSec: req.PollIntervalSec,
			Enabled:         req.Enabled,
		})
		s.githubEnsureMu.Unlock()
		if errors.Is(err, store.ErrInvalidInput) {
			writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_INPUT", err.Error())
			return
		}
		if err != nil {
			writeAPIError(w, http.StatusInternalServerError, "ERR_GITHUB_UPSERT", err.Error())
			return
		}
		if ev != nil {
			s.broker.Broadcast(*ev)
		}
		writeJSON(w, http.StatusOK, map[string]any{"source": src})

	default:
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_INPUT", "unsupported action: expected upsert or poll_now")
	}
}

func (s *Server) handleBusDeleteGitHubSource(w http.ResponseWriter, r *http.Request) {
	sourceID := chi.URLParam(r, "sourceId")
	s.githubEnsureMu.Lock()
	ev, err := s.store.DeleteGitHubSourceWithEvent(r.Context(), sourceID)
	s.githubEnsureMu.Unlock()
	if errors.Is(err, store.ErrNotFound) {
		writeAPIError(w, http.StatusNotFound, "ERR_GITHUB_NOT_FOUND", err.Error())
		return
	}
	if errors.Is(err, store.ErrInvalidInput) {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_INPUT", err.Error())
		return
	}
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "ERR_GITHUB_DELETE", err.Error())
		return
	}
	if ev != nil {
		s.broker.Broadcast(*ev)
	}
	writeJSON(w, http.StatusOK, map[string]any{"source_id": strings.TrimSpace(sourceID), "deleted": true})
}

func (s *Server) pollDueGitHubSourcesAsync(ctx context.Context) {
	if ctx == nil || s.fenced.Load() || s.bus == nil || !s.bus.Enabled() {
		return
	}
	if !s.githubPollRunning.CompareAndSwap(false, true) {
		return
	}
	if !s.startBG(func() {
		defer s.githubPollRunning.Store(false)
		s.pollDueGitHubSources(ctx)
	}) {
		s.githubPollRunning.Store(false)
	}
}

func (s *Server) pollDueGitHubSources(ctx context.Context) {
	if ctx.Err() != nil || s.fenced.Load() {
		return
	}
	sources, err := s.store.ListDueGitHubSources(ctx, time.Now().UnixMilli())
	if err != nil {
		if !errors.Is(err, context.Canceled) {
			log.Printf("hub github poller: ListDueGitHubSources failed: %v", err)
		}
		return
	}
	for _, src := range sources {
		if ctx.Err() != nil || s.fenced.Load() {
			return
		}
		s.pollOneGitHubSource(ctx, src)
	}
}

func (s *Server) pollOneGitHubSource(ctx context.Context, src store.GitHubSourceRecord) (GitHubPollResult, store.GitHubSourceRecord) {
	s.githubPollMu.Lock()
	defer s.githubPollMu.Unlock()

	// Re-read freshest row under poll lock so concurrent edits or earlier polls are never overwritten.
	fresh, freshErr := s.store.GetGitHubSource(ctx, src.SourceID)
	if freshErr != nil {
		return GitHubPollResult{
			SourceID: src.SourceID,
			Repo:     src.Repo,
			Error:    freshErr.Error(),
		}, src
	}
	src = fresh
	expectedUpdatedAt := src.UpdatedAt
	expectedRepo := src.Repo

	res := GitHubPollResult{
		SourceID: src.SourceID,
		Repo:     src.Repo,
	}
	nowMs := time.Now().UnixMilli()
	intervalMs := int64(max(src.PollIntervalSec, store.MinGitHubPollInterval)) * 1000
	etags := maps.Clone(src.ETags)
	if etags == nil {
		etags = map[string]string{}
	}
	cursors := maps.Clone(src.Cursors)
	if cursors == nil {
		cursors = map[string]string{}
	}
	safeETags := maps.Clone(etags)
	safeCursors := maps.Clone(cursors)

	token := s.resolveGitHubToken(ctx)
	client := s.resolveGitHubHTTPClient()
	baseURL := s.resolveGitHubAPIBase()

	allNotModified := len(src.Events) > 0
	anyBaselined := false
	var allOutbound []githubOutboundEvent
	var firstErr error
	var rateRetryDelayMs int64

	for _, evKind := range src.Events {
		endpointURL := githubEndpointURL(baseURL, src.Repo, evKind)
		if endpointURL == "" {
			continue
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpointURL, nil)
		if err != nil {
			firstErr = err
			allNotModified = false
			break
		}
		req.Header.Set("Accept", "application/vnd.github+json")
		req.Header.Set("User-Agent", "hebi8-Orbit")
		req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		if et := strings.TrimSpace(etags[evKind]); et != "" {
			req.Header.Set("If-None-Match", et)
		}

		resp, err := client.Do(req)
		if err != nil {
			firstErr = fmt.Errorf("request %s: %w", evKind, err)
			allNotModified = false
			break
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, githubPollResponseLimit))
		_ = resp.Body.Close()
		res.StatusCode = resp.StatusCode

		if resp.StatusCode == http.StatusNotModified {
			continue
		}
		allNotModified = false
		if readErr != nil {
			firstErr = fmt.Errorf("read %s response: %w", evKind, readErr)
			break
		}
		if resp.StatusCode != http.StatusOK {
			firstErr = fmt.Errorf("GitHub HTTP %d (%s)", resp.StatusCode, evKind)
			if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusTooManyRequests {
				if retryAfter := parseGitHubRetryDelayMs(resp.Header, nowMs); retryAfter > rateRetryDelayMs {
					rateRetryDelayMs = retryAfter
				}
			}
			break
		}
		if newETag := strings.TrimSpace(resp.Header.Get("ETag")); newETag != "" {
			etags[evKind] = newETag
		}

		nextCursor, baselined, emitted, parseErr := processGitHubEndpointBody(src, evKind, cursors[evKind], body)
		if parseErr != nil {
			firstErr = parseErr
			break
		}
		cursors[evKind] = nextCursor
		if baselined {
			anyBaselined = true
		}
		// Endpoints that seeded an initial baseline or observed zero new events have no
		// undelivered delta, so their baseline/ETag is safe to persist even if a sibling endpoint fails.
		if len(emitted) == 0 {
			safeCursors[evKind] = nextCursor
			if et := strings.TrimSpace(etags[evKind]); et != "" {
				safeETags[evKind] = et
			}
		}
		allOutbound = append(allOutbound, emitted...)
	}

	// Re-check source config after network I/O: if the source was edited (e.g. switched repo,
	// changed filters/mode, disabled) or deleted while HTTP requests were in flight, discard
	// stale results completely without delivering events or polluting the updated row's cursors.
	latest, latestErr := s.store.GetGitHubSource(ctx, src.SourceID)
	if latestErr != nil {
		res.EmittedEvents = 0
		res.NotModified = false
		res.Baselined = false
		return res, src
	}
	if latest.UpdatedAt != expectedUpdatedAt || !store.GitHubSourceConfigMatches(latest, src) {
		res.Repo = latest.Repo
		res.EmittedEvents = 0
		res.NotModified = false
		res.Baselined = false
		return res, latest
	}

	if firstErr != nil {
		failures := src.ConsecutiveFailures + 1
		backoffFactor := int64(1 << min(failures-1, 4))
		delayMs := intervalMs * backoffFactor
		if rateRetryDelayMs > delayMs {
			delayMs = rateRetryDelayMs
		}
		nextPoll := nowMs + delayMs
		if !src.Enabled {
			nextPoll = 0
		}
		res.Error = firstErr.Error()
		// Persist safeETags/safeCursors: preserves newly established initial baselines while
		// rolling back any endpoint that produced undelivered events.
		updated, ev, applied, uErr := s.store.UpdateGitHubSourcePollState(
			ctx, src.SourceID, expectedUpdatedAt, expectedRepo, safeETags, safeCursors, failures, res.Error, nowMs, nextPoll,
		)
		if uErr == nil {
			src = updated
			if applied && ev != nil {
				s.broker.Broadcast(*ev)
			}
		}
		return res, src
	}

	// Deliver newly observed events (deliver oldest -> newest so timeline & bus sequences stay chronological).
	slices.Reverse(allOutbound)
	for _, outEv := range allOutbound {
		if dErr := s.deliverGitHubOutboundEvent(ctx, src, outEv); dErr != nil {
			firstErr = dErr
			break
		}
		res.EmittedEvents++
	}

	if firstErr != nil {
		failures := src.ConsecutiveFailures + 1
		nextPoll := nowMs + intervalMs*int64(1<<min(failures-1, 4))
		if !src.Enabled {
			nextPoll = 0
		}
		res.Error = firstErr.Error()
		updated, ev, applied, uErr := s.store.UpdateGitHubSourcePollState(
			ctx, src.SourceID, expectedUpdatedAt, expectedRepo, safeETags, safeCursors, failures, res.Error, nowMs, nextPoll,
		)
		if uErr == nil {
			src = updated
			if applied && ev != nil {
				s.broker.Broadcast(*ev)
			}
		}
		return res, src
	}

	res.NotModified = allNotModified
	if allNotModified {
		res.StatusCode = http.StatusNotModified
	} else if len(src.Events) > 0 {
		res.StatusCode = http.StatusOK
	}
	res.Baselined = anyBaselined
	nextPoll := nowMs + intervalMs
	if !src.Enabled {
		nextPoll = 0
	}
	updated, ev, applied, uErr := s.store.UpdateGitHubSourcePollState(
		ctx, src.SourceID, expectedUpdatedAt, expectedRepo, etags, cursors, 0, "", nowMs, nextPoll,
	)
	if uErr == nil {
		src = updated
		if applied && ev != nil {
			s.broker.Broadcast(*ev)
		}
	}
	return res, src
}

func (s *Server) deliverGitHubOutboundEvent(ctx context.Context, src store.GitHubSourceRecord, ev githubOutboundEvent) error {
	if s.bus == nil || !s.bus.Enabled() {
		return errBusUnavailable
	}
	switch src.Mode {
	case "inbox":
		topicID := strings.TrimSpace(src.TopicID)
		if topicID == "" {
			topicID = "github:" + src.Repo
		}
		var ingestResp map[string]any
		if err := s.bus.doJSON(ctx, nil, http.MethodPost, "/v1/events/ingest", busIngestEventRequest{
			TopicID:      topicID,
			TopicKind:    "custom",
			TopicTitle:   "GitHub · " + src.Repo,
			DedupKey:     ev.DedupKey,
			Title:        ev.Title,
			Summary:      ev.Summary,
			URL:          ev.URL,
			Severity:     ev.Severity,
			Payload:      ev.Payload,
			SuppressWake: false,
		}, &ingestResp); err != nil {
			return err
		}

	case "immediate":
		targetMB, _, _, tErr := s.ensureRestBusMailboxIfTask(ctx, src.TargetMailbox)
		if tErr != nil {
			return tErr
		}
		env := s.buildAuthoritativeActorEnvelope(protocol.ActorSystem)
		extra := map[string]any{
			"github_source": src.SourceID,
			"github_repo":   src.Repo,
			"github_event":  ev.Event,
		}
		if src.Meta != nil && src.Meta.Spawn != nil {
			extra["spawn"] = src.Meta.Spawn
		}
		metaRaw := mergeAuthoritativeBusMeta(nil, env, nil, extra)
		priority := "normal"
		if ev.Severity == "urgent" {
			priority = "urgent"
		}
		bodyText := fmt.Sprintf("[GitHub · %s] %s", src.Repo, ev.Title)
		if strings.TrimSpace(ev.Summary) != "" {
			bodyText += "\n" + strings.TrimSpace(ev.Summary)
		}
		if _, err := s.bus.Say(ctx, busSayRequest{
			ToMailboxID:    targetMB,
			FromMailboxID:  "github:" + src.SourceID,
			Priority:       priority,
			Body:           bodyText,
			Meta:           metaRaw,
			IdempotencyKey: ev.DedupKey,
		}); err != nil {
			return err
		}
	}

	resolvedFact := renderGitHubPollFact(src, ev)
	if resolvedFact != "" {
		_, _, _ = s.signalWakeGateFact(ctx, resolvedFact, ev.Summary)
	}
	return nil
}

func renderGitHubPollFact(src store.GitHubSourceRecord, ev githubOutboundEvent) string {
	defaultFact := fmt.Sprintf("github:%s:%s=%s", src.Repo, ev.Event, ev.Status)
	if strings.TrimSpace(src.FactTemplate) == "" {
		return defaultFact
	}
	replacer := strings.NewReplacer(
		"{{source}}", src.SourceID,
		"{{event}}", ev.Event,
		"{{action}}", ev.Action,
		"{{status}}", ev.Status,
		"{{fact}}", defaultFact,
	)
	return strings.TrimSpace(replacer.Replace(src.FactTemplate))
}

func githubEndpointURL(baseURL, repo, eventKind string) string {
	switch eventKind {
	case store.GitHubEventWorkflowRuns:
		return fmt.Sprintf("%s/repos/%s/actions/runs?per_page=10", baseURL, repo)
	case store.GitHubEventReleases:
		return fmt.Sprintf("%s/repos/%s/releases?per_page=5", baseURL, repo)
	case store.GitHubEventPulls:
		return fmt.Sprintf("%s/repos/%s/pulls?state=all&sort=updated&direction=desc&per_page=10", baseURL, repo)
	default:
		return ""
	}
}

func parseGitHubRetryDelayMs(h http.Header, nowMs int64) int64 {
	if ra := strings.TrimSpace(h.Get("Retry-After")); ra != "" {
		if secs, err := strconv.ParseInt(ra, 10, 64); err == nil && secs > 0 {
			return secs * 1000
		}
	}
	if rem := strings.TrimSpace(h.Get("X-RateLimit-Remaining")); rem == "0" {
		if resetStr := strings.TrimSpace(h.Get("X-RateLimit-Reset")); resetStr != "" {
			if resetSec, err := strconv.ParseInt(resetStr, 10, 64); err == nil {
				diff := resetSec*1000 - nowMs
				if diff > 0 && diff < 3600*1000 {
					return diff
				}
			}
		}
	}
	return 0
}

func appendBoundedID(seen []int64, id int64) []int64 {
	if slices.Contains(seen, id) {
		return seen
	}
	seen = append([]int64{id}, seen...)
	if len(seen) > githubCursorMaxIDs {
		seen = seen[:githubCursorMaxIDs]
	}
	return seen
}

func appendBoundedKey(seen []string, key string) []string {
	if slices.Contains(seen, key) {
		return seen
	}
	seen = append([]string{key}, seen...)
	if len(seen) > githubCursorMaxIDs {
		seen = seen[:githubCursorMaxIDs]
	}
	return seen
}

func processGitHubEndpointBody(src store.GitHubSourceRecord, evKind, prevCursorRaw string, body []byte) (string, bool, []githubOutboundEvent, error) {
	switch evKind {
	case store.GitHubEventWorkflowRuns:
		return processGitHubWorkflowRuns(src, prevCursorRaw, body)
	case store.GitHubEventReleases:
		return processGitHubReleases(src, prevCursorRaw, body)
	case store.GitHubEventPulls:
		return processGitHubPulls(src, prevCursorRaw, body)
	default:
		return prevCursorRaw, false, nil, nil
	}
}

func processGitHubWorkflowRuns(src store.GitHubSourceRecord, prevCursorRaw string, body []byte) (string, bool, []githubOutboundEvent, error) {
	var resp struct {
		WorkflowRuns []struct {
			ID         int64  `json:"id"`
			Name       string `json:"name"`
			Path       string `json:"path"`
			RunNumber  int64  `json:"run_number"`
			RunAttempt int64  `json:"run_attempt"`
			HeadBranch string `json:"head_branch"`
			Status     string `json:"status"`
			Conclusion string `json:"conclusion"`
			HTMLURL    string `json:"html_url"`
			UpdatedAt  string `json:"updated_at"`
			Actor      struct {
				Login string `json:"login"`
			} `json:"actor"`
			HeadCommit struct {
				Message string `json:"message"`
			} `json:"head_commit"`
		} `json:"workflow_runs"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return prevCursorRaw, false, nil, fmt.Errorf("parse workflow_runs: %w", err)
	}

	var cur githubWorkflowRunCursor
	if strings.TrimSpace(prevCursorRaw) != "" {
		_ = json.Unmarshal([]byte(prevCursorRaw), &cur)
	}
	branchFilter := strings.TrimSpace(src.BranchFilter)
	workflowFilter := strings.ToLower(strings.TrimSpace(src.WorkflowFilter))
	runAttemptNum := func(n int64) int64 {
		if n <= 0 {
			return 1
		}
		return n
	}

	if !cur.Initialized {
		cur.Initialized = true
		for _, run := range resp.WorkflowRuns {
			if strings.EqualFold(run.Status, "completed") && run.ID > 0 {
				attempt := runAttemptNum(run.RunAttempt)
				cur.SeenKeys = appendBoundedKey(cur.SeenKeys, fmt.Sprintf("%d:%d", run.ID, attempt))
				if run.ID > cur.MaxID {
					cur.MaxID = run.ID
				}
			}
		}
		raw, _ := json.Marshal(cur)
		return string(raw), true, nil, nil
	}

	var emitted []githubOutboundEvent
	for _, run := range resp.WorkflowRuns {
		if !strings.EqualFold(run.Status, "completed") || run.ID <= 0 {
			continue
		}
		attempt := runAttemptNum(run.RunAttempt)
		runKey := fmt.Sprintf("%d:%d", run.ID, attempt)
		if slices.Contains(cur.SeenKeys, runKey) || (attempt == 1 && slices.Contains(cur.SeenIDs, run.ID)) {
			continue
		}
		cur.SeenKeys = appendBoundedKey(cur.SeenKeys, runKey)
		if run.ID > cur.MaxID {
			cur.MaxID = run.ID
		}
		if branchFilter != "" && !strings.EqualFold(strings.TrimSpace(run.HeadBranch), branchFilter) {
			continue
		}
		if workflowFilter != "" &&
			!strings.Contains(strings.ToLower(run.Name), workflowFilter) &&
			!strings.Contains(strings.ToLower(run.Path), workflowFilter) {
			continue
		}
		conclusion := strings.TrimSpace(run.Conclusion)
		if conclusion == "" {
			conclusion = "completed"
		}
		name := strings.TrimSpace(run.Name)
		if name == "" {
			name = "Workflow"
		}
		var meta []string
		if run.HeadBranch != "" {
			meta = append(meta, "branch: "+run.HeadBranch)
		}
		if run.RunNumber > 0 {
			meta = append(meta, fmt.Sprintf("run #%d", run.RunNumber))
		}
		if attempt > 1 {
			meta = append(meta, fmt.Sprintf("attempt #%d", attempt))
		}
		if run.Actor.Login != "" {
			meta = append(meta, "by "+run.Actor.Login)
		}
		summary := strings.Join(meta, " · ")
		if msg := firstLineTrimmed(run.HeadCommit.Message, 180); msg != "" {
			if summary != "" {
				summary += "\n"
			}
			summary += msg
		}
		if run.HTMLURL != "" {
			if summary != "" {
				summary += "\n"
			}
			summary += run.HTMLURL
		}
		payloadRaw, _ := json.Marshal(run)
		emitted = append(emitted, githubOutboundEvent{
			DedupKey: fmt.Sprintf("gh:%s:workflow_run:%d:a%d:%s", src.SourceID, run.ID, attempt, conclusion),
			Event:    "workflow_run",
			Action:   "completed",
			Status:   conclusion,
			Title:    fmt.Sprintf("[%s] %s · %s", src.Repo, name, conclusion),
			Summary:  truncateWakeSummary(summary, 1200),
			URL:      run.HTMLURL,
			Severity: githubSeverityForConclusion(conclusion),
			Payload:  payloadRaw,
		})
	}
	raw, _ := json.Marshal(cur)
	return string(raw), false, emitted, nil
}

func processGitHubReleases(src store.GitHubSourceRecord, prevCursorRaw string, body []byte) (string, bool, []githubOutboundEvent, error) {
	var releases []struct {
		ID         int64  `json:"id"`
		TagName    string `json:"tag_name"`
		Name       string `json:"name"`
		Body       string `json:"body"`
		Draft      bool   `json:"draft"`
		Prerelease bool   `json:"prerelease"`
		HTMLURL    string `json:"html_url"`
	}
	if err := json.Unmarshal(body, &releases); err != nil {
		return prevCursorRaw, false, nil, fmt.Errorf("parse releases: %w", err)
	}

	var cur githubIDCursor
	if strings.TrimSpace(prevCursorRaw) != "" {
		_ = json.Unmarshal([]byte(prevCursorRaw), &cur)
	}
	if !cur.Initialized {
		cur.Initialized = true
		for _, rel := range releases {
			if rel.Draft || rel.ID <= 0 {
				continue
			}
			cur.SeenIDs = appendBoundedID(cur.SeenIDs, rel.ID)
			if rel.ID > cur.MaxID {
				cur.MaxID = rel.ID
			}
		}
		raw, _ := json.Marshal(cur)
		return string(raw), true, nil, nil
	}

	var emitted []githubOutboundEvent
	for _, rel := range releases {
		if rel.Draft || rel.ID <= 0 {
			continue
		}
		if slices.Contains(cur.SeenIDs, rel.ID) {
			continue
		}
		cur.SeenIDs = appendBoundedID(cur.SeenIDs, rel.ID)
		if rel.ID > cur.MaxID {
			cur.MaxID = rel.ID
		}
		action := "published"
		if rel.Prerelease {
			action = "prereleased"
		}
		tag := strings.TrimSpace(rel.TagName)
		if tag == "" {
			tag = strings.TrimSpace(rel.Name)
		}
		var lines []string
		if rel.Name != "" && rel.Name != tag {
			lines = append(lines, rel.Name)
		}
		if excerpt := firstLineTrimmed(rel.Body, 240); excerpt != "" {
			lines = append(lines, excerpt)
		}
		if rel.HTMLURL != "" {
			lines = append(lines, rel.HTMLURL)
		}
		payloadRaw, _ := json.Marshal(rel)
		emitted = append(emitted, githubOutboundEvent{
			DedupKey: fmt.Sprintf("gh:%s:release:%d", src.SourceID, rel.ID),
			Event:    "release",
			Action:   action,
			Status:   action,
			Title:    fmt.Sprintf("[%s] Release %s %s", src.Repo, tag, action),
			Summary:  truncateWakeSummary(strings.Join(lines, "\n"), 1200),
			URL:      rel.HTMLURL,
			Severity: "info",
			Payload:  payloadRaw,
		})
	}
	raw, _ := json.Marshal(cur)
	return string(raw), false, emitted, nil
}

func processGitHubPulls(src store.GitHubSourceRecord, prevCursorRaw string, body []byte) (string, bool, []githubOutboundEvent, error) {
	var pulls []struct {
		Number    int64  `json:"number"`
		Title     string `json:"title"`
		State     string `json:"state"`
		Draft     bool   `json:"draft"`
		MergedAt  string `json:"merged_at"`
		UpdatedAt string `json:"updated_at"`
		HTMLURL   string `json:"html_url"`
		User      struct {
			Login string `json:"login"`
		} `json:"user"`
		Head struct {
			Ref string `json:"ref"`
		} `json:"head"`
		Base struct {
			Ref string `json:"ref"`
		} `json:"base"`
	}
	if err := json.Unmarshal(body, &pulls); err != nil {
		return prevCursorRaw, false, nil, fmt.Errorf("parse pulls: %w", err)
	}

	var cur githubPRCursor
	if strings.TrimSpace(prevCursorRaw) != "" {
		_ = json.Unmarshal([]byte(prevCursorRaw), &cur)
	}
	if cur.States == nil {
		cur.States = map[string]string{}
	}
	prStatus := func(state string, draft bool, mergedAt string) string {
		if strings.TrimSpace(mergedAt) != "" {
			return "merged"
		}
		if strings.EqualFold(strings.TrimSpace(state), "closed") {
			return "closed"
		}
		if draft {
			return "draft"
		}
		return "opened"
	}

	if !cur.Initialized {
		cur.Initialized = true
		for _, pr := range pulls {
			if pr.Number <= 0 {
				continue
			}
			cur.States[strconv.FormatInt(pr.Number, 10)] = prStatus(pr.State, pr.Draft, pr.MergedAt)
			if pr.UpdatedAt > cur.MaxUpdated {
				cur.MaxUpdated = pr.UpdatedAt
			}
		}
		raw, _ := json.Marshal(cur)
		return string(raw), true, nil, nil
	}

	prevMaxUpdated := cur.MaxUpdated
	prevStateCount := len(cur.States)
	branchFilter := strings.TrimSpace(src.BranchFilter)
	var emitted []githubOutboundEvent
	for _, pr := range pulls {
		if pr.Number <= 0 {
			continue
		}
		key := strconv.FormatInt(pr.Number, 10)
		nextStatus := prStatus(pr.State, pr.Draft, pr.MergedAt)
		prevStatus, seen := cur.States[key]
		cur.States[key] = nextStatus
		if pr.UpdatedAt > cur.MaxUpdated {
			cur.MaxUpdated = pr.UpdatedAt
		}
		if seen && prevStatus == nextStatus {
			continue
		}
		if !seen && prevMaxUpdated != "" && pr.UpdatedAt != "" && pr.UpdatedAt < prevMaxUpdated && prevStateCount >= 10 {
			continue
		}
		if branchFilter != "" &&
			!strings.EqualFold(strings.TrimSpace(pr.Base.Ref), branchFilter) &&
			!strings.EqualFold(strings.TrimSpace(pr.Head.Ref), branchFilter) {
			continue
		}
		var parts []string
		if pr.User.Login != "" {
			parts = append(parts, "by "+pr.User.Login)
		}
		if pr.Head.Ref != "" && pr.Base.Ref != "" {
			parts = append(parts, fmt.Sprintf("%s -> %s", pr.Head.Ref, pr.Base.Ref))
		}
		summary := strings.Join(parts, " · ")
		if pr.HTMLURL != "" {
			if summary != "" {
				summary += "\n"
			}
			summary += pr.HTMLURL
		}
		payloadRaw, _ := json.Marshal(pr)
		emitted = append(emitted, githubOutboundEvent{
			DedupKey: fmt.Sprintf("gh:%s:pull:%d:%s:%s", src.SourceID, pr.Number, nextStatus, pr.UpdatedAt),
			Event:    "pull_request",
			Action:   nextStatus,
			Status:   nextStatus,
			Title:    fmt.Sprintf("[%s] PR #%d %s · %s", src.Repo, pr.Number, nextStatus, pr.Title),
			Summary:  truncateWakeSummary(summary, 1200),
			URL:      pr.HTMLURL,
			Severity: "info",
			Payload:  payloadRaw,
		})
	}
	raw, _ := json.Marshal(cur)
	return string(raw), false, emitted, nil
}
