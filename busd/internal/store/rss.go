package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/Hebi8/hebi8-Orbit/busd/internal/model"
)

// UpsertRSSSource registers or updates an RSS 2.0 / Atom 1.0 source, creates its topic
// rss:<source_id>, and optionally subscribes SubscribeMailboxID in the same transaction.
func (s *Store) UpsertRSSSource(ctx context.Context, req model.UpsertRSSSourceRequest) (model.UpsertRSSSourceResponse, error) {
	feedURL := strings.TrimSpace(req.FeedURL)
	if feedURL == "" {
		return model.UpsertRSSSourceResponse{}, fmt.Errorf("%w: feed_url is required", ErrInvalidInput)
	}
	u, err := url.Parse(feedURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return model.UpsertRSSSourceResponse{}, fmt.Errorf("%w: feed_url must be a valid http/https URL", ErrInvalidInput)
	}

	pollSec := req.PollIntervalSec
	if pollSec == 0 {
		pollSec = model.DefaultRSSPollSec
	}
	if pollSec < model.MinRSSPollSec {
		return model.UpsertRSSSourceResponse{}, fmt.Errorf("%w: poll_interval_sec must be >= %d", ErrInvalidInput, model.MinRSSPollSec)
	}

	subMailbox := strings.TrimSpace(req.SubscribeMailboxID)
	wakeMode := strings.TrimSpace(req.WakeMode)
	if wakeMode == "" {
		wakeMode = model.WakeModeNever
	}
	if !model.ValidWakeMode(wakeMode) {
		return model.UpsertRSSSourceResponse{}, fmt.Errorf("%w: invalid wake_mode %q", ErrInvalidInput, wakeMode)
	}

	var resp model.UpsertRSSSourceResponse
	now := s.nowMs()

	err = s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		sourceID := strings.TrimSpace(req.SourceID)
		var existing model.RSSSource
		var found bool

		if sourceID != "" {
			var err error
			existing, found, err = getRSSSourceByIDTx(ctx, tx, sourceID)
			if err != nil {
				return err
			}
		}
		if !found {
			var err error
			existing, found, err = getRSSSourceByURLTx(ctx, tx, feedURL)
			if err != nil {
				return err
			}
		}

		enabled := true
		if req.Enabled != nil {
			enabled = *req.Enabled
		} else if found {
			enabled = existing.Enabled
		}

		if found {
			sourceID = existing.SourceID
			topicID := existing.TopicID
			title := strings.TrimSpace(req.Title)
			if title == "" {
				title = existing.Title
			}
			if err := ensureTopicTx(ctx, tx, topicID, model.TopicKindRSS, title, feedURL, now); err != nil {
				return err
			}
			urlChanged := existing.FeedURL != feedURL
			etag := existing.ETag
			lastMod := existing.LastModified
			lastErr := existing.LastError
			failures := existing.ConsecutiveFailures
			nextPoll := existing.NextPollAt
			if urlChanged {
				etag = ""
				lastMod = ""
				lastErr = ""
				failures = 0
				nextPoll = now
			} else if enabled && nextPoll == 0 {
				nextPoll = now
			}
			if _, err := tx.ExecContext(ctx, `
				UPDATE rss_sources
				SET feed_url = ?, title = ?, poll_interval_sec = ?,
				    etag = ?, last_modified = ?, consecutive_failures = ?, last_error = ?,
				    enabled = ?, next_poll_at = ?, updated_at = ?
				WHERE source_id = ?
			`, feedURL, title, pollSec, etag, lastMod, failures, lastErr, boolToInt(enabled), nextPoll, now, sourceID); err != nil {
				return err
			}
			existing.FeedURL = feedURL
			existing.Title = title
			existing.PollIntervalSec = pollSec
			existing.ETag = etag
			existing.LastModified = lastMod
			existing.ConsecutiveFailures = failures
			existing.LastError = lastErr
			existing.Enabled = enabled
			existing.NextPollAt = nextPoll
			existing.UpdatedAt = now
			resp.Source = existing
		} else {
			if sourceID == "" {
				sourceID = newULID()
			}
			topicID := "rss:" + sourceID
			title := strings.TrimSpace(req.Title)
			if err := ensureTopicTx(ctx, tx, topicID, model.TopicKindRSS, title, feedURL, now); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO rss_sources (
					source_id, topic_id, feed_url, title, poll_interval_sec,
					etag, last_modified, last_polled_at, next_poll_at,
					consecutive_failures, last_error, enabled, created_at, updated_at
				) VALUES (?, ?, ?, ?, ?, '', '', 0, ?, 0, '', ?, ?, ?)
			`, sourceID, topicID, feedURL, title, pollSec, now, boolToInt(enabled), now, now); err != nil {
				return err
			}
			resp.Source = model.RSSSource{
				SourceID:        sourceID,
				TopicID:         topicID,
				FeedURL:         feedURL,
				Title:           title,
				PollIntervalSec: pollSec,
				NextPollAt:      now,
				Enabled:         enabled,
				CreatedAt:       now,
				UpdatedAt:       now,
			}
		}

		if subMailbox != "" {
			mb, err := ensureMailboxTx(ctx, tx, subMailbox, now)
			if err != nil {
				return err
			}
			if mb.Lifecycle != model.LifecycleActive {
				return fmt.Errorf("%w: mailbox %q is closed", ErrMailboxClosed, subMailbox)
			}
			sub, err := upsertSubscriptionTx(ctx, tx, subMailbox, resp.Source.TopicID, model.TopicKindRSS, resp.Source.Title, feedURL, wakeMode, req.WakeFilter, nil, nil, false, now)
			if err != nil {
				return err
			}
			resp.Subscription = &sub
		}
		return s.bumpBusSeqTx(ctx, tx)
	})
	if err != nil {
		return model.UpsertRSSSourceResponse{}, err
	}
	s.notifyRSSChanged()
	return resp, nil
}

// DeleteRSSSource stops polling while retaining the topic and all delivery history.
func (s *Store) DeleteRSSSource(ctx context.Context, req model.DeleteRSSSourceRequest) (model.DeleteRSSSourceResponse, error) {
	id := strings.TrimSpace(req.SourceID)
	if id == "" {
		return model.DeleteRSSSourceResponse{}, fmt.Errorf("%w: source_id is required", ErrInvalidInput)
	}
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		err := tx.QueryRowContext(ctx, "DELETE FROM rss_sources WHERE source_id = ? RETURNING source_id", id).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: rss source %q", ErrNotFound, id)
		}
		if err != nil {
			return err
		}
		return s.bumpBusSeqTx(ctx, tx)
	})
	if err != nil {
		return model.DeleteRSSSourceResponse{}, err
	}
	s.notifyRSSChanged()
	return model.DeleteRSSSourceResponse{SourceID: id, Deleted: true}, nil
}

func (s *Store) GetRSSSource(ctx context.Context, sourceID string) (model.RSSSource, error) {
	var src model.RSSSource
	var found bool
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		var err error
		src, found, err = getRSSSourceByIDTx(ctx, tx, sourceID)
		return err
	})
	if err != nil {
		return model.RSSSource{}, err
	}
	if !found {
		return model.RSSSource{}, fmt.Errorf("%w: rss source %q", ErrNotFound, sourceID)
	}
	return src, nil
}

func (s *Store) ListRSSSources(ctx context.Context, enabledOnly bool) ([]model.RSSSource, error) {
	var sources []model.RSSSource
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		q := `
			SELECT source_id, topic_id, feed_url, title, poll_interval_sec,
			       etag, last_modified, last_polled_at, next_poll_at,
			       consecutive_failures, last_error, enabled, created_at, updated_at
			FROM rss_sources
		`
		if enabledOnly {
			q += " WHERE enabled = 1"
		}
		q += " ORDER BY created_at ASC, source_id ASC"
		rows, err := tx.QueryContext(ctx, q)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			src, err := scanRSSSource(rows)
			if err != nil {
				return err
			}
			sources = append(sources, src)
		}
		return rows.Err()
	})
	if sources == nil {
		sources = []model.RSSSource{}
	}
	return sources, err
}

func (s *Store) ListDueRSSSources(ctx context.Context) ([]model.RSSSource, error) {
	now := s.nowMs()
	var sources []model.RSSSource
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			SELECT source_id, topic_id, feed_url, title, poll_interval_sec,
			       etag, last_modified, last_polled_at, next_poll_at,
			       consecutive_failures, last_error, enabled, created_at, updated_at
			FROM rss_sources
			WHERE enabled = 1 AND next_poll_at <= ?
			ORDER BY next_poll_at ASC, source_id ASC
		`, now)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			src, err := scanRSSSource(rows)
			if err != nil {
				return err
			}
			sources = append(sources, src)
		}
		return rows.Err()
	})
	return sources, err
}

func (s *Store) NextRSSPollAt(ctx context.Context) (int64, bool, error) {
	var next sql.NullInt64
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `
			SELECT MIN(next_poll_at) FROM rss_sources WHERE enabled = 1
		`).Scan(&next)
	})
	if err != nil {
		return 0, false, err
	}
	if !next.Valid {
		return 0, false, nil
	}
	return next.Int64, true, nil
}

// RecordRSSPollNotModified updates poll timestamps after a 304 Not Modified response.
// Discards the update if feed_url was changed concurrently while the fetch was in-flight.
func (s *Store) RecordRSSPollNotModified(ctx context.Context, sourceID, expectedFeedURL, etag, lastModified string) error {
	now := s.nowMs()
	return s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		src, found, err := getRSSSourceByIDTx(ctx, tx, sourceID)
		if err != nil || !found {
			return err
		}
		if expectedFeedURL != "" && src.FeedURL != expectedFeedURL {
			return nil
		}
		if etag == "" {
			etag = src.ETag
		}
		if lastModified == "" {
			lastModified = src.LastModified
		}
		nextPoll := now + int64(src.PollIntervalSec)*1000
		if _, err = tx.ExecContext(ctx, `
			UPDATE rss_sources
			SET etag = ?, last_modified = ?, last_polled_at = ?, next_poll_at = ?,
			    consecutive_failures = 0, last_error = '', updated_at = ?
			WHERE source_id = ?
		`, etag, lastModified, now, nextPoll, now, sourceID); err != nil {
			return err
		}
		return s.bumpBusSeqTx(ctx, tx)
	})
}

// RecordRSSPollSuccess atomically ingests parsed feed items and updates source caching state.
// Check for deletion or relocation inside the ingestion transaction before inserting any items.
func (s *Store) RecordRSSPollSuccess(
	ctx context.Context,
	sourceID, expectedFeedURL, feedTitle, etag, lastModified string,
	items []FeedItemInput,
) (insertedCount int, wakeCount int, err error) {
	now := s.nowMs()
	hostSet := make(map[string]struct{})

	err = s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		src, found, err := getRSSSourceByIDTx(ctx, tx, sourceID)
		if err != nil || !found {
			return err
		}
		if expectedFeedURL != "" && src.FeedURL != expectedFeedURL {
			return nil
		}

		title := src.Title
		if title == "" && strings.TrimSpace(feedTitle) != "" {
			title = strings.TrimSpace(feedTitle)
			if err := ensureTopicTx(ctx, tx, src.TopicID, model.TopicKindRSS, title, src.FeedURL, now); err != nil {
				return err
			}
		}

		for _, in := range items {
			in.TopicID = src.TopicID
			in.TopicKind = model.TopicKindRSS
			in.TopicTitle = title
			if in.Severity == "" {
				in.Severity = model.SeverityInfo
			}
			_, dedup, ticketIDs, hosts, err := ingestFeedItemTx(ctx, tx, in, now)
			if err != nil {
				return err
			}
			if !dedup {
				insertedCount++
			}
			wakeCount += len(ticketIDs)
			for _, h := range hosts {
				hostSet[h] = struct{}{}
			}
		}

		nextPoll := now + int64(src.PollIntervalSec)*1000
		if _, err = tx.ExecContext(ctx, `
			UPDATE rss_sources
			SET title = ?, etag = ?, last_modified = ?, last_polled_at = ?, next_poll_at = ?,
			    consecutive_failures = 0, last_error = '', updated_at = ?
			WHERE source_id = ?
		`, title, etag, lastModified, now, nextPoll, now, sourceID); err != nil {
			return err
		}
		return s.bumpBusSeqTx(ctx, tx)
	})
	if err != nil {
		return 0, 0, err
	}
	for h := range hostSet {
		s.wakeSignals.Notify(h)
	}
	return insertedCount, wakeCount, nil
}

// RecordRSSPollFailure increments consecutive_failures and applies exponential backoff
// up to 24h on next_poll_at. Discards stale failures if feed_url changed concurrently.
func (s *Store) RecordRSSPollFailure(ctx context.Context, sourceID, expectedFeedURL, errMsg string) error {
	now := s.nowMs()
	return s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		src, found, err := getRSSSourceByIDTx(ctx, tx, sourceID)
		if err != nil || !found {
			return err
		}
		if expectedFeedURL != "" && src.FeedURL != expectedFeedURL {
			return nil
		}
		failures := src.ConsecutiveFailures + 1
		shift := failures
		if shift > 6 {
			shift = 6
		}
		backoffSec := int64(src.PollIntervalSec) << uint(shift)
		const maxBackoffSec int64 = 24 * 3600
		if backoffSec > maxBackoffSec {
			backoffSec = maxBackoffSec
		}
		nextPoll := now + backoffSec*1000
		if _, err = tx.ExecContext(ctx, `
			UPDATE rss_sources
			SET last_polled_at = ?, next_poll_at = ?,
			    consecutive_failures = ?, last_error = ?, updated_at = ?
			WHERE source_id = ?
		`, now, nextPoll, failures, truncatePreview(errMsg, 256), now, sourceID); err != nil {
			return err
		}
		return s.bumpBusSeqTx(ctx, tx)
	})
}

func getRSSSourceByIDTx(ctx context.Context, tx *sql.Tx, sourceID string) (model.RSSSource, bool, error) {
	row := tx.QueryRowContext(ctx, `
		SELECT source_id, topic_id, feed_url, title, poll_interval_sec,
		       etag, last_modified, last_polled_at, next_poll_at,
		       consecutive_failures, last_error, enabled, created_at, updated_at
		FROM rss_sources
		WHERE source_id = ?
	`, sourceID)
	src, err := scanRSSSource(row)
	if errors.Is(err, sql.ErrNoRows) {
		return model.RSSSource{}, false, nil
	}
	if err != nil {
		return model.RSSSource{}, false, err
	}
	return src, true, nil
}

func getRSSSourceByURLTx(ctx context.Context, tx *sql.Tx, feedURL string) (model.RSSSource, bool, error) {
	row := tx.QueryRowContext(ctx, `
		SELECT source_id, topic_id, feed_url, title, poll_interval_sec,
		       etag, last_modified, last_polled_at, next_poll_at,
		       consecutive_failures, last_error, enabled, created_at, updated_at
		FROM rss_sources
		WHERE feed_url = ?
	`, feedURL)
	src, err := scanRSSSource(row)
	if errors.Is(err, sql.ErrNoRows) {
		return model.RSSSource{}, false, nil
	}
	if err != nil {
		return model.RSSSource{}, false, err
	}
	return src, true, nil
}

func scanRSSSource(s rowScanner) (model.RSSSource, error) {
	var src model.RSSSource
	var enabledInt int
	if err := s.Scan(
		&src.SourceID, &src.TopicID, &src.FeedURL, &src.Title, &src.PollIntervalSec,
		&src.ETag, &src.LastModified, &src.LastPolledAt, &src.NextPollAt,
		&src.ConsecutiveFailures, &src.LastError, &enabledInt, &src.CreatedAt, &src.UpdatedAt,
	); err != nil {
		return model.RSSSource{}, err
	}
	src.Enabled = enabledInt != 0
	return src, nil
}
