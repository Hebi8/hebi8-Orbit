package hub

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

var defaultAutoGitHubEvents = []string{
	store.GitHubEventWorkflowRuns,
	store.GitHubEventPulls,
	store.GitHubEventReleases,
}

type busSubscribeWebhookSourceSummary struct {
	SourceID      string `json:"source_id"`
	TopicID       string `json:"topic_id,omitempty"`
	Mode          string `json:"mode"`
	TargetMailbox string `json:"target_mailbox,omitempty"`
	Enabled       bool   `json:"enabled"`
}

type busSubscribeRSSSourceSummary struct {
	SourceID        string `json:"source_id"`
	TopicID         string `json:"topic_id"`
	FeedURL         string `json:"feed_url"`
	Title           string `json:"title,omitempty"`
	PollIntervalSec int    `json:"poll_interval_sec,omitempty"`
	Enabled         bool   `json:"enabled"`
}

type busSubscribeGitHubSourceSummary struct {
	SourceID        string   `json:"source_id"`
	Repo            string   `json:"repo"`
	TopicID         string   `json:"topic_id,omitempty"`
	Events          []string `json:"events"`
	BranchFilter    string   `json:"branch_filter,omitempty"`
	WorkflowFilter  string   `json:"workflow_filter,omitempty"`
	Mode            string   `json:"mode"`
	PollIntervalSec int      `json:"poll_interval_sec,omitempty"`
	Enabled         bool     `json:"enabled"`
}

type busSubscribeAvailableSources struct {
	Webhooks []busSubscribeWebhookSourceSummary `json:"webhooks"`
	RSS      []busSubscribeRSSSourceSummary     `json:"rss"`
	GitHub   []busSubscribeGitHubSourceSummary  `json:"github"`
}

type busSubscribeListResponse struct {
	Sources       busSubscribeAvailableSources `json:"sources"`
	Subscriptions []busSubscription            `json:"subscriptions"`
	Schedules     []json.RawMessage            `json:"schedules"`
}

func normalizeWorkspaceGitHubRepo(raw string) (string, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", false
	}
	lower := strings.ToLower(s)
	for _, prefix := range []string{"https://", "http://", "ssh://"} {
		if strings.HasPrefix(lower, prefix) {
			s = s[len(prefix):]
			lower = lower[len(prefix):]
			break
		}
	}
	if strings.HasPrefix(lower, "git@") {
		s = s[len("git@"):]
		lower = lower[len("git@"):]
	}
	switch {
	case strings.HasPrefix(lower, "github.com/"):
		s = s[len("github.com/"):]
	case strings.HasPrefix(lower, "github.com:22/"):
		s = s[len("github.com:22/"):]
	case strings.HasPrefix(lower, "github.com:"):
		s = s[len("github.com:"):]
	default:
		return "", false
	}
	for {
		trimmed := strings.TrimRight(s, "/")
		if strings.HasSuffix(strings.ToLower(trimmed), ".git") {
			trimmed = trimmed[:len(trimmed)-4]
		}
		if trimmed == s {
			break
		}
		s = trimmed
	}
	valid, err := store.ValidateGitHubRepo(s)
	if err != nil {
		return "", false
	}
	return valid, true
}

func (s *Server) isRegisteredWorkspaceGitHubRepo(ctx context.Context, repo string) (bool, error) {
	boot, err := s.store.Bootstrap(ctx, nil)
	if err != nil {
		return false, err
	}
	for _, proj := range boot.Projects {
		if proj.Archived || protocol.IsVirtualProjectID(proj.ProjectID) {
			continue
		}
		if cand, ok := normalizeWorkspaceGitHubRepo(proj.RepoIdentity); ok && strings.EqualFold(cand, repo) {
			return true, nil
		}
		for _, part := range proj.Parts {
			if cand, ok := normalizeWorkspaceGitHubRepo(part.RepoIdentity); ok && strings.EqualFold(cand, repo) {
				return true, nil
			}
		}
	}
	return false, nil
}

const maxGitHubSourceIDLen = 100

func allocateInboxGitHubSourceID(sources []store.GitHubSourceRecord, repo string) string {
	normRepo := strings.ToLower(strings.TrimSpace(repo))
	base := strings.ReplaceAll(normRepo, "/", "-")
	sum := sha256.Sum256([]byte(normRepo))
	hashTag := hex.EncodeToString(sum[:4])

	candidate := func(suffix string) string {
		if len(base)+len(suffix) <= maxGitHubSourceIDLen {
			return base + suffix
		}
		tail := "-" + hashTag + suffix
		keep := maxGitHubSourceIDLen - len(tail)
		if keep <= 0 {
			return tail[len(tail)-maxGitHubSourceIDLen:]
		}
		prefix := strings.TrimRight(base[:keep], "-_.")
		if prefix == "" {
			prefix = "gh"
		}
		return prefix + tail
	}

	used := make(map[string]bool, len(sources))
	for _, src := range sources {
		used[strings.ToLower(strings.TrimSpace(src.SourceID))] = true
	}
	if c := candidate(""); !used[c] {
		return c
	}
	if c := candidate("-inbox"); !used[c] {
		return c
	}
	for i := 2; i < 1000; i++ {
		c := candidate(fmt.Sprintf("-inbox-%d", i))
		if !used[c] {
			return c
		}
	}
	return candidate("")
}

func findMatchingInboxGitHubSource(sources []store.GitHubSourceRecord, repo, requestedTopic string) *store.GitHubSourceRecord {
	var disabledFallback *store.GitHubSourceRecord
	for i := range sources {
		src := &sources[i]
		if src.Mode != "inbox" || !strings.EqualFold(strings.TrimSpace(src.Repo), repo) {
			continue
		}
		srcTopic := strings.TrimSpace(src.TopicID)
		defaultTopic := "github:" + strings.TrimSpace(src.Repo)
		topicMatches := srcTopic == "" || strings.EqualFold(srcTopic, defaultTopic)
		if !topicMatches && requestedTopic != "" && strings.EqualFold(srcTopic, requestedTopic) {
			topicMatches = true
		}
		if !topicMatches {
			continue
		}
		if src.Enabled {
			return src
		}
		if disabledFallback == nil {
			disabledFallback = src
		}
	}
	return disabledFallback
}

func validateRequestedGitHubEvents(raw []string) ([]string, error) {
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		v := strings.ToLower(strings.TrimSpace(item))
		if v == "" {
			continue
		}
		if v != store.GitHubEventWorkflowRuns && v != store.GitHubEventPulls && v != store.GitHubEventReleases {
			return nil, fmt.Errorf("%w: unsupported github event %q", store.ErrInvalidInput, item)
		}
		if !slices.Contains(out, v) {
			out = append(out, v)
		}
	}
	return out, nil
}

func unionGitHubEvents(existing, add []string) []string {
	out := make([]string, 0, len(existing)+len(add))
	for _, list := range [][]string{existing, add} {
		for _, item := range list {
			v := strings.ToLower(strings.TrimSpace(item))
			if v == "" || slices.Contains(out, v) {
				continue
			}
			out = append(out, v)
		}
	}
	return out
}

func (s *Server) buildBusSubscribeList(ctx context.Context, mailboxID string, includeInactive bool) (busSubscribeListResponse, error) {
	subs := []busSubscription{}
	if mailboxID != "" {
		q := url.Values{}
		q.Set("mailbox_id", mailboxID)
		if includeInactive {
			q.Set("include_inactive", "1")
		}
		var subsResp busSubscriptionsResponse
		if err := s.bus.doJSON(ctx, nil, http.MethodGet, "/v1/subscriptions/list?"+q.Encode(), nil, &subsResp); err != nil {
			return busSubscribeListResponse{}, err
		}
		if subsResp.Subscriptions != nil {
			subs = subsResp.Subscriptions
		}
	}

	webhooks := []busSubscribeWebhookSourceSummary{}
	if whList, err := s.store.ListWebhookSources(ctx); err == nil {
		for _, wh := range whList {
			webhooks = append(webhooks, busSubscribeWebhookSourceSummary{
				SourceID:      wh.SourceID,
				TopicID:       wh.TopicID,
				Mode:          wh.Mode,
				TargetMailbox: wh.TargetMailbox,
				Enabled:       wh.Enabled,
			})
		}
	}

	rssSources := []busSubscribeRSSSourceSummary{}
	var rssResp struct {
		Sources []busSubscribeRSSSourceSummary `json:"sources"`
	}
	if err := s.bus.doJSON(ctx, nil, http.MethodGet, "/v1/rss/list", nil, &rssResp); err == nil && rssResp.Sources != nil {
		rssSources = rssResp.Sources
	}

	ghSources := []busSubscribeGitHubSourceSummary{}
	if ghList, err := s.store.ListGitHubSources(ctx); err == nil {
		for _, gh := range ghList {
			evs := gh.Events
			if evs == nil {
				evs = []string{}
			}
			ghSources = append(ghSources, busSubscribeGitHubSourceSummary{
				SourceID:        gh.SourceID,
				Repo:            gh.Repo,
				TopicID:         gh.TopicID,
				Events:          evs,
				BranchFilter:    gh.BranchFilter,
				WorkflowFilter:  gh.WorkflowFilter,
				Mode:            gh.Mode,
				PollIntervalSec: gh.PollIntervalSec,
				Enabled:         gh.Enabled,
			})
		}
	}

	schedules := []json.RawMessage{}
	if mailboxID != "" {
		sq := url.Values{}
		sq.Set("state", "active")
		sq.Set("owner_mailbox_id", mailboxID)
		var schedResp struct {
			Schedules []json.RawMessage `json:"schedules"`
		}
		if err := s.bus.doJSON(ctx, nil, http.MethodGet, "/v1/schedules/list?"+sq.Encode(), nil, &schedResp); err == nil && schedResp.Schedules != nil {
			schedules = schedResp.Schedules
		}
	}

	return busSubscribeListResponse{
		Sources: busSubscribeAvailableSources{
			Webhooks: webhooks,
			RSS:      rssSources,
			GitHub:   ghSources,
		},
		Subscriptions: subs,
		Schedules:     schedules,
	}, nil
}

func hasGitHubTopicPrefix(topicID string) bool {
	return len(topicID) > len("github:") && strings.EqualFold(topicID[:len("github:")], "github:")
}

func isSpawnMailboxTarget(raw string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(raw)), "spawn:")
}

func canonicalGitHubSourceTopic(src store.GitHubSourceRecord) string {
	if t := strings.TrimSpace(src.TopicID); t != "" {
		return t
	}
	return "github:" + strings.TrimSpace(src.Repo)
}

func validateBusSubscribeParams(wakeMode, topicKind string) error {
	wm := strings.TrimSpace(wakeMode)
	if wm != "" && wm != "never" && wm != "match" && wm != "always" {
		return fmt.Errorf("invalid wake_mode %q (expected never, match, or always)", wm)
	}
	tk := strings.TrimSpace(topicKind)
	if tk != "" && tk != "rss" && tk != "board" && tk != "webhook" && tk != "timer" && tk != "custom" {
		return fmt.Errorf("invalid topic_kind %q (expected rss, board, webhook, timer, or custom)", tk)
	}
	return nil
}

type ensureGitHubSourceOptions struct {
	RawRepo        string
	RequestedTopic string
	Events         []string
	AllowEnsure    bool
	MergeEvents    bool
	RequireSource  bool
}

type ensureGitHubSourceResult struct {
	IsGitHubTopic  bool
	CanonicalTopic string
	SourceActive   bool
	Source         *store.GitHubSourceRecord
	Warning        string
}

// ensureGitHubSourceForBusSubscribe is the single consolidated GitHub ETag inbox source resolver
// shared by action="add_github" and action="subscribe" across Runner delegate and REST handlers.
// Source reads, event merges, and upserts are serialized by s.githubEnsureMu to prevent lost updates.
func (s *Server) ensureGitHubSourceForBusSubscribe(ctx context.Context, opts ensureGitHubSourceOptions) (ensureGitHubSourceResult, int, string, error) {
	var (
		repo           string
		canonicalTopic string
		targetEvents   []string
	)
	if opts.RequireSource {
		rawRepo := strings.TrimSpace(opts.RawRepo)
		reqTopic := strings.TrimSpace(opts.RequestedTopic)
		if rawRepo == "" && hasGitHubTopicPrefix(reqTopic) {
			rawRepo = strings.TrimSpace(reqTopic[len("github:"):])
		}
		var err error
		repo, err = store.ValidateGitHubRepo(rawRepo)
		if err != nil {
			return ensureGitHubSourceResult{}, http.StatusBadRequest, "ERR_INVALID_INPUT", err
		}
		validEvents, err := validateRequestedGitHubEvents(opts.Events)
		if err != nil {
			return ensureGitHubSourceResult{}, http.StatusBadRequest, "ERR_INVALID_INPUT", err
		}
		targetEvents = validEvents
		if len(targetEvents) == 0 {
			targetEvents = defaultAutoGitHubEvents
		}
		canonicalTopic = "github:" + repo
	} else {
		trimmed := strings.TrimSpace(opts.RequestedTopic)
		if !hasGitHubTopicPrefix(trimmed) {
			return ensureGitHubSourceResult{CanonicalTopic: trimmed}, http.StatusOK, "", nil
		}
		var err error
		repo, err = store.ValidateGitHubRepo(trimmed[len("github:"):])
		if err != nil {
			return ensureGitHubSourceResult{CanonicalTopic: trimmed}, http.StatusOK, "", nil
		}
		targetEvents = defaultAutoGitHubEvents
		canonicalTopic = "github:" + repo
	}

	inactiveResult := func(topic string) ensureGitHubSourceResult {
		return ensureGitHubSourceResult{
			IsGitHubTopic:  true,
			CanonicalTopic: topic,
			SourceActive:   false,
			Warning: fmt.Sprintf(
				"No enabled GitHub ETag source is currently polling %s; events will not arrive until an inbox github_sources poller is enabled for %s (or subscribe with wake_mode=\"match\"|\"always\" on a workspace-registered repo).",
				topic, repo,
			),
		}
	}

	var (
		upsertedSrc store.GitHubSourceRecord
		upsertedEv  *protocol.EventRecord
		didUpsert   bool
	)

	s.githubEnsureMu.Lock()
	sources, lErr := s.store.ListGitHubSources(ctx)
	if lErr != nil {
		s.githubEnsureMu.Unlock()
		if opts.RequireSource {
			return ensureGitHubSourceResult{}, http.StatusInternalServerError, "ERR_GITHUB_LIST", lErr
		}
		return inactiveResult(canonicalTopic), http.StatusOK, "", nil
	}

	existing := findMatchingInboxGitHubSource(sources, repo, strings.TrimSpace(opts.RequestedTopic))
	if existing != nil && existing.Enabled {
		if !opts.MergeEvents || len(unionGitHubEvents(existing.Events, targetEvents)) == len(existing.Events) {
			src := *existing
			s.githubEnsureMu.Unlock()
			return ensureGitHubSourceResult{
				IsGitHubTopic:  true,
				CanonicalTopic: canonicalGitHubSourceTopic(src),
				SourceActive:   true,
				Source:         &src,
			}, http.StatusOK, "", nil
		}
	}

	if opts.AllowEnsure {
		canEnsure := existing != nil
		if !canEnsure {
			registered, rErr := s.isRegisteredWorkspaceGitHubRepo(ctx, repo)
			if rErr != nil {
				s.githubEnsureMu.Unlock()
				if opts.RequireSource {
					return ensureGitHubSourceResult{}, http.StatusInternalServerError, "ERR_PROJECT_LOOKUP", rErr
				}
				return inactiveResult(canonicalTopic), http.StatusOK, "", nil
			}
			canEnsure = registered
		}
		if !canEnsure {
			if opts.RequireSource {
				s.githubEnsureMu.Unlock()
				return ensureGitHubSourceResult{}, http.StatusForbidden, "ERR_GITHUB_REPO_UNREGISTERED", fmt.Errorf(
					"GitHub repo %q is not a registered Orbit workspace project and has no existing inbox github_sources entry", repo,
				)
			}
		} else {
			enabledTrue := true
			var params store.UpsertGitHubSourceParams
			if existing != nil {
				params = store.UpsertGitHubSourceParams{
					SourceID:        existing.SourceID,
					Repo:            existing.Repo,
					Events:          unionGitHubEvents(existing.Events, targetEvents),
					BranchFilter:    existing.BranchFilter,
					WorkflowFilter:  existing.WorkflowFilter,
					Mode:            "inbox",
					TopicID:         existing.TopicID,
					FactTemplate:    existing.FactTemplate,
					PollIntervalSec: existing.PollIntervalSec,
					Enabled:         &enabledTrue,
				}
			} else {
				params = store.UpsertGitHubSourceParams{
					SourceID: allocateInboxGitHubSourceID(sources, repo),
					Repo:     repo,
					Events:   targetEvents,
					Mode:     "inbox",
					Enabled:  &enabledTrue,
				}
			}
			src, ev, uErr := s.store.UpsertGitHubSourceWithEvent(ctx, params)
			if uErr != nil {
				s.githubEnsureMu.Unlock()
				if opts.RequireSource {
					if errors.Is(uErr, store.ErrInvalidInput) {
						return ensureGitHubSourceResult{}, http.StatusBadRequest, "ERR_INVALID_INPUT", uErr
					}
					return ensureGitHubSourceResult{}, http.StatusInternalServerError, "ERR_GITHUB_UPSERT", uErr
				}
				return inactiveResult(canonicalTopic), http.StatusOK, "", nil
			}
			upsertedSrc = src
			upsertedEv = ev
			didUpsert = true
		}
	}

	if !didUpsert {
		// Read-only fallback: check if any enabled inbox poller matches the canonical topic_id.
		for i := range sources {
			if sources[i].Mode == "inbox" && sources[i].Enabled && strings.EqualFold(strings.TrimSpace(sources[i].TopicID), canonicalTopic) {
				src := sources[i]
				s.githubEnsureMu.Unlock()
				return ensureGitHubSourceResult{
					IsGitHubTopic:  true,
					CanonicalTopic: canonicalGitHubSourceTopic(src),
					SourceActive:   true,
					Source:         &src,
				}, http.StatusOK, "", nil
			}
		}
	}
	s.githubEnsureMu.Unlock()

	if didUpsert {
		if upsertedEv != nil {
			s.broker.Broadcast(*upsertedEv)
		}
		s.pollDueGitHubSourcesAsync(s.lifeCtx)
		return ensureGitHubSourceResult{
			IsGitHubTopic:  true,
			CanonicalTopic: canonicalGitHubSourceTopic(upsertedSrc),
			SourceActive:   true,
			Source:         &upsertedSrc,
		}, http.StatusOK, "", nil
	}
	return inactiveResult(canonicalTopic), http.StatusOK, "", nil
}

// resolveGitHubTopicForUnsubscribe resolves a github:<owner>/<repo> topic to the canonical topic_id
// used at subscribe time strictly read-only (never creates or enables any github_sources row).
func (s *Server) resolveGitHubTopicForUnsubscribe(ctx context.Context, mailboxID, rawTopicID string) string {
	trimmed := strings.TrimSpace(rawTopicID)
	if !hasGitHubTopicPrefix(trimmed) {
		return trimmed
	}
	repo, err := store.ValidateGitHubRepo(trimmed[len("github:"):])
	if err != nil {
		return trimmed
	}
	canonical := "github:" + repo
	if mailboxID != "" {
		q := url.Values{}
		q.Set("mailbox_id", mailboxID)
		var subsResp busSubscriptionsResponse
		if err := s.bus.doJSON(ctx, nil, http.MethodGet, "/v1/subscriptions/list?"+q.Encode(), nil, &subsResp); err == nil {
			var ciMatch string
			for _, sub := range subsResp.Subscriptions {
				if sub.TopicID == canonical {
					return sub.TopicID
				}
				if ciMatch == "" && strings.EqualFold(sub.TopicID, canonical) {
					ciMatch = sub.TopicID
				}
			}
			if ciMatch != "" {
				return ciMatch
			}
		}
	}
	if sources, err := s.store.ListGitHubSources(ctx); err == nil {
		if existing := findMatchingInboxGitHubSource(sources, repo, trimmed); existing != nil {
			return canonicalGitHubSourceTopic(*existing)
		}
		for _, src := range sources {
			if src.Mode == "inbox" && strings.EqualFold(strings.TrimSpace(src.TopicID), canonical) {
				return canonicalGitHubSourceTopic(src)
			}
		}
	}
	return canonical
}

type busSubscribeActionParams struct {
	Action          string
	MailboxID       string
	IsSpawnTarget   bool
	TopicID         string
	TopicKind       string
	Title           string
	FeedURL         string
	Repo            string
	Events          []string
	PollIntervalSec int
	WakeMode        string
	WakeFilter      string
	Summary         string
	URL             string
	Severity        string
	DedupKey        string
	IncludeInactive bool
	IsDelegate      bool
	EnsureMailbox   func(context.Context) (string, int, string, error)
}

func (s *Server) executeBusSubscribeAction(ctx context.Context, p busSubscribeActionParams) (any, int, string, error) {
	ensureMailbox := func() (string, int, string, error) {
		if p.EnsureMailbox != nil {
			return p.EnsureMailbox(ctx)
		}
		return p.MailboxID, http.StatusOK, "", nil
	}

	switch p.Action {
	case "list":
		resp, err := s.buildBusSubscribeList(ctx, p.MailboxID, p.IncludeInactive)
		if err != nil {
			return nil, 0, "", err
		}
		return resp, http.StatusOK, "", nil

	case "subscribe":
		if strings.TrimSpace(p.TopicID) == "" {
			return nil, http.StatusBadRequest, "ERR_INVALID_INPUT", errors.New("topic_id is required for action=subscribe")
		}
		if err := validateBusSubscribeParams(p.WakeMode, p.TopicKind); err != nil {
			return nil, http.StatusBadRequest, "ERR_INVALID_INPUT", err
		}
		mbResolved, st, code, err := ensureMailbox()
		if err != nil {
			return nil, st, code, err
		}
		wm := strings.TrimSpace(p.WakeMode)
		isSpawn := p.IsSpawnTarget || isSpawnMailboxTarget(mbResolved)
		ghRes := ensureGitHubSourceResult{CanonicalTopic: strings.TrimSpace(p.TopicID)}
		if mbResolved != "" {
			var gErr error
			ghRes, st, code, gErr = s.ensureGitHubSourceForBusSubscribe(ctx, ensureGitHubSourceOptions{
				RequestedTopic: p.TopicID,
				AllowEnsure:    (wm == "match" || wm == "always") && !isSpawn,
			})
			if gErr != nil {
				return nil, st, code, gErr
			}
		}
		active := true
		var resp map[string]any
		if err := s.bus.doJSON(ctx, nil, http.MethodPost, "/v1/subscriptions/upsert", busUpsertSubscriptionRequest{
			MailboxID:  mbResolved,
			TopicID:    ghRes.CanonicalTopic,
			TopicKind:  strings.TrimSpace(p.TopicKind),
			TopicTitle: strings.TrimSpace(p.Title),
			WakeMode:   wm,
			WakeFilter: strings.TrimSpace(p.WakeFilter),
			Active:     &active,
		}, &resp); err != nil {
			return nil, 0, "", err
		}
		if ghRes.IsGitHubTopic {
			if resp == nil {
				resp = map[string]any{}
			}
			resp["source_active"] = ghRes.SourceActive
			if ghRes.Source != nil {
				resp["github_source"] = *ghRes.Source
			}
			if !ghRes.SourceActive && ghRes.Warning != "" {
				resp["warning"] = ghRes.Warning
			}
		}
		return resp, http.StatusOK, "", nil

	case "add_github":
		if p.IsSpawnTarget {
			return nil, http.StatusForbidden, "ERR_FORBIDDEN", errors.New("action=add_github is forbidden for spawn:<projectId> targets")
		}
		if err := validateBusSubscribeParams(p.WakeMode, p.TopicKind); err != nil {
			return nil, http.StatusBadRequest, "ERR_INVALID_INPUT", err
		}
		mbResolved, st, code, err := ensureMailbox()
		if err != nil {
			return nil, st, code, err
		}
		if mbResolved == "" {
			return nil, http.StatusBadRequest, "ERR_INVALID_INPUT", errors.New("mailbox_id (or task_id) is required for action=add_github")
		}
		ghRes, st, code, gErr := s.ensureGitHubSourceForBusSubscribe(ctx, ensureGitHubSourceOptions{
			RawRepo:        p.Repo,
			RequestedTopic: p.TopicID,
			Events:         p.Events,
			AllowEnsure:    true,
			MergeEvents:    true,
			RequireSource:  true,
		})
		if gErr != nil {
			return nil, st, code, gErr
		}
		src := *ghRes.Source
		wakeMode := strings.TrimSpace(p.WakeMode)
		if wakeMode == "" {
			wakeMode = "always"
		}
		topicKind := strings.TrimSpace(p.TopicKind)
		if topicKind == "" {
			topicKind = "custom"
		}
		title := strings.TrimSpace(p.Title)
		if title == "" {
			title = "GitHub · " + src.Repo
		}
		active := true
		var subResp map[string]any
		if err := s.bus.doJSON(ctx, nil, http.MethodPost, "/v1/subscriptions/upsert", busUpsertSubscriptionRequest{
			MailboxID:  mbResolved,
			TopicID:    ghRes.CanonicalTopic,
			TopicKind:  topicKind,
			TopicTitle: title,
			WakeMode:   wakeMode,
			WakeFilter: strings.TrimSpace(p.WakeFilter),
			Active:     &active,
		}, &subResp); err != nil {
			return nil, 0, "", err
		}
		return map[string]any{
			"subscription":  subResp["subscription"],
			"github_source": src,
			"source_active": true,
		}, http.StatusOK, "", nil

	case "unsubscribe":
		if strings.TrimSpace(p.TopicID) == "" {
			return nil, http.StatusBadRequest, "ERR_INVALID_INPUT", errors.New("topic_id is required for action=unsubscribe")
		}
		topicID := s.resolveGitHubTopicForUnsubscribe(ctx, p.MailboxID, p.TopicID)
		if err := s.bus.doJSON(ctx, nil, http.MethodPost, "/v1/subscriptions/delete", busDeleteSubscriptionRequest{
			MailboxID: p.MailboxID,
			TopicID:   topicID,
		}, nil); err != nil {
			return nil, 0, "", err
		}
		return map[string]any{"ok": true, "topic_id": topicID}, http.StatusOK, "", nil

	case "add_rss":
		if strings.TrimSpace(p.FeedURL) == "" {
			return nil, http.StatusBadRequest, "ERR_INVALID_INPUT", errors.New("feed_url is required for action=add_rss")
		}
		mbResolved, st, code, err := ensureMailbox()
		if err != nil {
			return nil, st, code, err
		}
		var resp map[string]any
		if err := s.bus.doJSON(ctx, nil, http.MethodPost, "/v1/rss/upsert", busUpsertRSSSourceRequest{
			FeedURL:            strings.TrimSpace(p.FeedURL),
			Title:              strings.TrimSpace(p.Title),
			PollIntervalSec:    p.PollIntervalSec,
			SubscribeMailboxID: mbResolved,
			WakeMode:           strings.TrimSpace(p.WakeMode),
			WakeFilter:         strings.TrimSpace(p.WakeFilter),
		}, &resp); err != nil {
			return nil, 0, "", err
		}
		return resp, http.StatusOK, "", nil

	case "post_topic":
		if strings.TrimSpace(p.TopicID) == "" {
			return nil, http.StatusBadRequest, "ERR_INVALID_INPUT", errors.New("topic_id is required for action=post_topic")
		}
		if strings.TrimSpace(p.Title) == "" && strings.TrimSpace(p.Summary) == "" {
			return nil, http.StatusBadRequest, "ERR_INVALID_INPUT", errors.New("title or summary is required for action=post_topic")
		}
		var payloadRaw json.RawMessage
		if p.IsDelegate {
			payloadRaw, _ = json.Marshal(map[string]any{"author_mailbox_id": p.MailboxID})
		}
		var resp map[string]any
		if err := s.bus.doJSON(ctx, nil, http.MethodPost, "/v1/events/ingest", busIngestEventRequest{
			TopicID:   strings.TrimSpace(p.TopicID),
			TopicKind: strings.TrimSpace(p.TopicKind),
			DedupKey:  strings.TrimSpace(p.DedupKey),
			Title:     strings.TrimSpace(p.Title),
			Summary:   strings.TrimSpace(p.Summary),
			URL:       strings.TrimSpace(p.URL),
			Severity:  strings.TrimSpace(p.Severity),
			Payload:   payloadRaw,
		}, &resp); err != nil {
			return nil, 0, "", err
		}
		return resp, http.StatusOK, "", nil

	default:
		return nil, http.StatusBadRequest, "ERR_INVALID_ACTION", fmt.Errorf("invalid bus_subscribe action %q", p.Action)
	}
}
