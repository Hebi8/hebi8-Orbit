package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

const (
	GitHubEventWorkflowRuns = "workflow_runs"
	GitHubEventReleases     = "releases"
	GitHubEventPulls        = "pulls"
	MinGitHubPollInterval   = 15
	DefaultGitHubPollSec    = 30
)

var validGitHubEvents = []string{
	GitHubEventWorkflowRuns,
	GitHubEventReleases,
	GitHubEventPulls,
}

// GitHubSourceRecord represents a zero-config ETag-polled GitHub repository source in github_sources.
// Internal poller state (ETags and Cursors) is omitted from JSON responses.
type GitHubSourceRecord struct {
	SourceID            string                `json:"source_id"`
	Repo                string                `json:"repo"`
	Events              []string              `json:"events"`
	BranchFilter        string                `json:"branch_filter,omitempty"`
	WorkflowFilter      string                `json:"workflow_filter,omitempty"`
	Mode                string                `json:"mode"`
	TopicID             string                `json:"topic_id,omitempty"`
	TargetMailbox       string                `json:"target_mailbox,omitempty"`
	FactTemplate        string                `json:"fact_template,omitempty"`
	Meta                *protocol.WebhookMeta `json:"meta,omitempty"`
	PollIntervalSec     int                   `json:"poll_interval_sec"`
	Enabled             bool                  `json:"enabled"`
	ETags               map[string]string     `json:"-"`
	Cursors             map[string]string     `json:"-"`
	ConsecutiveFailures int                   `json:"consecutive_failures"`
	LastError           string                `json:"last_error,omitempty"`
	LastPolledAt        int64                 `json:"last_polled_at"`
	NextPollAt          int64                 `json:"next_poll_at"`
	CreatedAt           int64                 `json:"created_at"`
	UpdatedAt           int64                 `json:"updated_at"`
}

// UpsertGitHubSourceParams configures creation or update of a GitHub ETag source.
type UpsertGitHubSourceParams struct {
	SourceID        string
	Repo            string
	Events          []string
	BranchFilter    string
	WorkflowFilter  string
	Mode            string
	TopicID         string
	TargetMailbox   string
	FactTemplate    string
	Meta            *protocol.WebhookMeta
	PollIntervalSec int
	Enabled         *bool
}

const githubSourceColumns = `source_id, repo, events_json, branch_filter, workflow_filter,
	mode, topic_id, target_mailbox, fact_template, meta_json,
	poll_interval_sec, enabled, etags_json, cursors_json,
	consecutive_failures, last_error, last_polled_at, next_poll_at, created_at, updated_at`

func validGitHubSegment(part string) bool {
	if part == "" || part == "." || part == ".." || len(part) > 100 {
		return false
	}
	for _, ch := range part {
		if !((ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') || ch == '-' || ch == '_' || ch == '.') {
			return false
		}
	}
	return true
}

// ValidateGitHubRepo validates an "owner/repo" slug and returns its trimmed form.
func ValidateGitHubRepo(raw string) (string, error) {
	repo := strings.TrimSpace(raw)
	owner, name, ok := strings.Cut(repo, "/")
	if !ok || strings.Contains(name, "/") || !validGitHubSegment(owner) || !validGitHubSegment(name) {
		return "", fmt.Errorf("%w: repo must be in owner/repo format", ErrInvalidInput)
	}
	return owner + "/" + name, nil
}

func normalizeGitHubEvents(raw []string) ([]string, error) {
	if len(raw) == 0 {
		return []string{GitHubEventWorkflowRuns, GitHubEventReleases}, nil
	}
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		v := strings.ToLower(strings.TrimSpace(item))
		if v == "" {
			continue
		}
		if !slices.Contains(validGitHubEvents, v) {
			return nil, fmt.Errorf("%w: unsupported github event %q", ErrInvalidInput, item)
		}
		if !slices.Contains(out, v) {
			out = append(out, v)
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%w: at least one github event is required", ErrInvalidInput)
	}
	return out, nil
}

func scanGitHubSourceRow(scanner interface{ Scan(...any) error }) (GitHubSourceRecord, error) {
	var r GitHubSourceRecord
	var eventsJSON, metaJSON, etagsJSON, cursorsJSON string
	var enabledInt int
	if err := scanner.Scan(
		&r.SourceID, &r.Repo, &eventsJSON, &r.BranchFilter, &r.WorkflowFilter,
		&r.Mode, &r.TopicID, &r.TargetMailbox, &r.FactTemplate, &metaJSON,
		&r.PollIntervalSec, &enabledInt, &etagsJSON, &cursorsJSON,
		&r.ConsecutiveFailures, &r.LastError, &r.LastPolledAt, &r.NextPollAt, &r.CreatedAt, &r.UpdatedAt,
	); err != nil {
		return r, err
	}
	r.Events = []string{}
	if strings.TrimSpace(eventsJSON) != "" {
		if err := json.Unmarshal([]byte(eventsJSON), &r.Events); err != nil {
			return r, err
		}
	}
	if strings.TrimSpace(metaJSON) != "" {
		var meta protocol.WebhookMeta
		if err := json.Unmarshal([]byte(metaJSON), &meta); err != nil {
			return r, err
		}
		if meta.Spawn != nil {
			r.Meta = &meta
		}
	}
	r.ETags = map[string]string{}
	if strings.TrimSpace(etagsJSON) != "" {
		_ = json.Unmarshal([]byte(etagsJSON), &r.ETags)
	}
	r.Cursors = map[string]string{}
	if strings.TrimSpace(cursorsJSON) != "" {
		_ = json.Unmarshal([]byte(cursorsJSON), &r.Cursors)
	}
	r.Enabled = enabledInt != 0
	return r, nil
}

// UpsertGitHubSourceWithEvent creates or updates a github_sources row and emits bus.state_changed.
func (s *Store) UpsertGitHubSourceWithEvent(ctx context.Context, p UpsertGitHubSourceParams) (GitHubSourceRecord, *protocol.EventRecord, error) {
	var out GitHubSourceRecord
	var evPtr *protocol.EventRecord

	repo, err := ValidateGitHubRepo(p.Repo)
	if err != nil {
		return out, nil, err
	}
	sourceID := strings.TrimSpace(p.SourceID)
	if sourceID == "" {
		sourceID = strings.ReplaceAll(strings.ToLower(repo), "/", "-")
	}
	if !validGitHubSegment(sourceID) {
		return out, nil, fmt.Errorf("%w: invalid source_id %q", ErrInvalidInput, sourceID)
	}
	events, err := normalizeGitHubEvents(p.Events)
	if err != nil {
		return out, nil, err
	}
	mode := strings.ToLower(strings.TrimSpace(p.Mode))
	if mode == "" {
		mode = "inbox"
	}
	if mode != "inbox" && mode != "immediate" {
		return out, nil, fmt.Errorf("%w: mode must be \"inbox\" or \"immediate\"", ErrInvalidInput)
	}
	targetMB := strings.TrimSpace(p.TargetMailbox)
	topicID := strings.TrimSpace(p.TopicID)
	if mode == "immediate" && targetMB == "" {
		return out, nil, fmt.Errorf("%w: target_mailbox is required when mode=\"immediate\"", ErrInvalidInput)
	}
	if mode == "inbox" && topicID == "" {
		topicID = "github:" + repo
	}
	if mode == "inbox" {
		targetMB = ""
	} else {
		topicID = ""
	}
	projectID, spawn := strings.CutPrefix(targetMB, "spawn:")
	if p.Meta != nil && p.Meta.Spawn != nil && (mode != "immediate" || !spawn || strings.TrimSpace(projectID) == "") {
		return out, nil, fmt.Errorf("%w: meta.spawn requires an immediate spawn target", ErrInvalidInput)
	}
	pollSec := p.PollIntervalSec
	if pollSec == 0 {
		pollSec = DefaultGitHubPollSec
	}
	if pollSec < MinGitHubPollInterval {
		return out, nil, fmt.Errorf("%w: poll_interval_sec must be at least %d", ErrInvalidInput, MinGitHubPollInterval)
	}
	enabled := true
	if p.Enabled != nil {
		enabled = *p.Enabled
	}

	eventsBytes, err := json.Marshal(events)
	if err != nil {
		return out, nil, err
	}
	now := time.Now().UnixMilli()

	err = s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		existing, err := scanGitHubSourceRow(tx.QueryRowContext(ctx,
			"SELECT "+githubSourceColumns+" FROM github_sources WHERE source_id = ?", sourceID))
		hasExisting := err == nil
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}

		meta := p.Meta
		if meta == nil && hasExisting && mode == "immediate" && existing.Mode == mode && existing.TargetMailbox == targetMB {
			meta = existing.Meta
		}
		metaJSON := "{}"
		if meta != nil {
			raw, err := json.Marshal(meta)
			if err != nil {
				return err
			}
			metaJSON = string(raw)
		}

		etagsJSON := "{}"
		cursorsJSON := "{}"
		consecutiveFailures := 0
		lastError := ""
		lastPolledAt := int64(0)
		nextPollAt := int64(0)
		if enabled {
			nextPollAt = now
		}
		if hasExisting && strings.EqualFold(existing.Repo, repo) {
			if b, err := json.Marshal(existing.ETags); err == nil {
				etagsJSON = string(b)
			}
			if b, err := json.Marshal(existing.Cursors); err == nil {
				cursorsJSON = string(b)
			}
			consecutiveFailures = existing.ConsecutiveFailures
			lastError = existing.LastError
			lastPolledAt = existing.LastPolledAt
			if enabled {
				if existing.Enabled && existing.NextPollAt > 0 {
					nextPollAt = existing.NextPollAt
				} else {
					nextPollAt = now
				}
			}
		}

		updatedAt := now
		if hasExisting && updatedAt <= existing.UpdatedAt {
			updatedAt = existing.UpdatedAt + 1
		}

		var scanErr error
		out, scanErr = scanGitHubSourceRow(tx.QueryRowContext(ctx, `
			INSERT INTO github_sources (`+githubSourceColumns+`)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(source_id) DO UPDATE SET
				repo = excluded.repo,
				events_json = excluded.events_json,
				branch_filter = excluded.branch_filter,
				workflow_filter = excluded.workflow_filter,
				mode = excluded.mode,
				topic_id = excluded.topic_id,
				target_mailbox = excluded.target_mailbox,
				fact_template = excluded.fact_template,
				meta_json = excluded.meta_json,
				poll_interval_sec = excluded.poll_interval_sec,
				enabled = excluded.enabled,
				etags_json = excluded.etags_json,
				cursors_json = excluded.cursors_json,
				consecutive_failures = excluded.consecutive_failures,
				last_error = excluded.last_error,
				last_polled_at = excluded.last_polled_at,
				next_poll_at = excluded.next_poll_at,
				updated_at = excluded.updated_at
			RETURNING `+githubSourceColumns,
			sourceID, repo, string(eventsBytes), strings.TrimSpace(p.BranchFilter), strings.TrimSpace(p.WorkflowFilter),
			mode, topicID, targetMB, strings.TrimSpace(p.FactTemplate), metaJSON,
			pollSec, enabled, etagsJSON, cursorsJSON,
			consecutiveFailures, lastError, lastPolledAt, nextPollAt, now, updatedAt))
		if scanErr != nil {
			return scanErr
		}
		ev, evErr := insertBusStateChangedTx(ctx, tx, "github", "upserted", map[string]any{
			"sourceId": out.SourceID,
		}, now)
		if evErr != nil {
			return evErr
		}
		evPtr = &ev
		return nil
	})
	return out, evPtr, err
}

// GetGitHubSource loads one github_sources row by source_id.
func (s *Store) GetGitHubSource(ctx context.Context, sourceID string) (GitHubSourceRecord, error) {
	sourceID = strings.TrimSpace(sourceID)
	if sourceID == "" {
		return GitHubSourceRecord{}, fmt.Errorf("%w: source_id is required", ErrInvalidInput)
	}
	var out GitHubSourceRecord
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		rec, err := scanGitHubSourceRow(tx.QueryRowContext(ctx,
			"SELECT "+githubSourceColumns+" FROM github_sources WHERE source_id = ?", sourceID))
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: github source %q", ErrNotFound, sourceID)
		}
		if err != nil {
			return err
		}
		out = rec
		return nil
	})
	return out, err
}

// ListGitHubSources returns all configured github_sources ordered by recency.
func (s *Store) ListGitHubSources(ctx context.Context) ([]GitHubSourceRecord, error) {
	out := []GitHubSourceRecord{}
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx,
			"SELECT "+githubSourceColumns+" FROM github_sources ORDER BY created_at DESC, source_id ASC")
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			rec, err := scanGitHubSourceRow(rows)
			if err != nil {
				return err
			}
			out = append(out, rec)
		}
		return rows.Err()
	})
	return out, err
}

// ListDueGitHubSources returns enabled GitHub sources due for polling at or before nowMs.
func (s *Store) ListDueGitHubSources(ctx context.Context, nowMs int64) ([]GitHubSourceRecord, error) {
	out := []GitHubSourceRecord{}
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx,
			"SELECT "+githubSourceColumns+" FROM github_sources WHERE enabled = 1 AND next_poll_at <= ? ORDER BY next_poll_at ASC, source_id ASC",
			nowMs)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			rec, err := scanGitHubSourceRow(rows)
			if err != nil {
				return err
			}
			out = append(out, rec)
		}
		return rows.Err()
	})
	return out, err
}

// GitHubSourceConfigMatches reports whether two github_sources snapshots share the same
// polling configuration (repo, events, filters, delivery mode/targets, and enabled state).
func GitHubSourceConfigMatches(a, b GitHubSourceRecord) bool {
	if !strings.EqualFold(strings.TrimSpace(a.Repo), strings.TrimSpace(b.Repo)) ||
		!slices.Equal(a.Events, b.Events) ||
		a.BranchFilter != b.BranchFilter ||
		a.WorkflowFilter != b.WorkflowFilter ||
		a.Mode != b.Mode ||
		a.TopicID != b.TopicID ||
		a.TargetMailbox != b.TargetMailbox ||
		a.FactTemplate != b.FactTemplate ||
		a.PollIntervalSec != b.PollIntervalSec ||
		a.Enabled != b.Enabled {
		return false
	}
	am, _ := json.Marshal(a.Meta)
	bm, _ := json.Marshal(b.Meta)
	return string(am) == string(bm)
}

// UpdateGitHubSourcePollState persists updated ETags, cursors, error state, and poll timestamps
// ONLY when the row still matches expectedUpdatedAt and expectedRepo. If the source was edited
// or deleted while the poll was in flight, the stale write is dropped without mutating the row,
// returning applied=false alongside the latest row (if still present).
// Emits bus.state_changed when the source crosses the consecutive failure alert threshold (>= 3) or recovers.
func (s *Store) UpdateGitHubSourcePollState(
	ctx context.Context,
	sourceID string,
	expectedUpdatedAt int64,
	expectedRepo string,
	etags map[string]string,
	cursors map[string]string,
	consecutiveFailures int,
	lastError string,
	lastPolledAt int64,
	nextPollAt int64,
) (GitHubSourceRecord, *protocol.EventRecord, bool, error) {
	var out GitHubSourceRecord
	var evPtr *protocol.EventRecord
	var applied bool
	sourceID = strings.TrimSpace(sourceID)
	expectedRepo = strings.TrimSpace(expectedRepo)
	if etags == nil {
		etags = map[string]string{}
	}
	if cursors == nil {
		cursors = map[string]string{}
	}
	etagsBytes, err := json.Marshal(etags)
	if err != nil {
		return out, nil, false, err
	}
	cursorsBytes, err := json.Marshal(cursors)
	if err != nil {
		return out, nil, false, err
	}
	now := time.Now().UnixMilli()
	nextUpdatedAt := now
	if nextUpdatedAt <= expectedUpdatedAt {
		nextUpdatedAt = expectedUpdatedAt + 1
	}
	err = s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		current, err := scanGitHubSourceRow(tx.QueryRowContext(ctx,
			"SELECT "+githubSourceColumns+" FROM github_sources WHERE source_id = ?", sourceID))
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: github source %q", ErrNotFound, sourceID)
		}
		if err != nil {
			return err
		}
		if current.UpdatedAt != expectedUpdatedAt || !strings.EqualFold(strings.TrimSpace(current.Repo), expectedRepo) {
			out = current
			applied = false
			return nil
		}
		rec, err := scanGitHubSourceRow(tx.QueryRowContext(ctx, `
			UPDATE github_sources
			SET etags_json = ?,
			    cursors_json = ?,
			    consecutive_failures = ?,
			    last_error = ?,
			    last_polled_at = ?,
			    next_poll_at = ?,
			    updated_at = ?
			WHERE source_id = ? AND updated_at = ? AND lower(repo) = lower(?)
			RETURNING `+githubSourceColumns,
			string(etagsBytes), string(cursorsBytes), consecutiveFailures, strings.TrimSpace(lastError),
			lastPolledAt, nextPollAt, nextUpdatedAt, sourceID, expectedUpdatedAt, expectedRepo))
		if errors.Is(err, sql.ErrNoRows) {
			out = current
			applied = false
			return nil
		}
		if err != nil {
			return err
		}
		out = rec
		applied = true
		if (current.ConsecutiveFailures < 3 && consecutiveFailures >= 3) || (current.ConsecutiveFailures >= 3 && consecutiveFailures < 3) {
			ev, evErr := insertBusStateChangedTx(ctx, tx, "github", "poll_health_changed", map[string]any{
				"sourceId":            sourceID,
				"consecutiveFailures": consecutiveFailures,
			}, now)
			if evErr != nil {
				return evErr
			}
			evPtr = &ev
		}
		return nil
	})
	return out, evPtr, applied, err
}

// DeleteGitHubSourceWithEvent deletes a github_sources row and emits bus.state_changed.
func (s *Store) DeleteGitHubSourceWithEvent(ctx context.Context, sourceID string) (*protocol.EventRecord, error) {
	sourceID = strings.TrimSpace(sourceID)
	if sourceID == "" {
		return nil, fmt.Errorf("%w: source_id is required", ErrInvalidInput)
	}
	var evPtr *protocol.EventRecord
	now := time.Now().UnixMilli()
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `DELETE FROM github_sources WHERE source_id = ?`, sourceID)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		if n == 0 {
			return fmt.Errorf("%w: github source %q", ErrNotFound, sourceID)
		}
		ev, evErr := insertBusStateChangedTx(ctx, tx, "github", "deleted", map[string]any{
			"sourceId": sourceID,
		}, now)
		if evErr != nil {
			return evErr
		}
		evPtr = &ev
		return nil
	})
	return evPtr, err
}

func countFailingGitHubSourcesTx(ctx context.Context, tx *sql.Tx) (int, error) {
	var n int
	if err := tx.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM github_sources
		WHERE enabled = 1 AND consecutive_failures >= 3
	`).Scan(&n); err != nil {
		return 0, err
	}
	return n, nil
}
