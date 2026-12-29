package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/Hebi8/hebi8-Orbit/busd/internal/model"
)

// UpsertSubscription subscribes (or updates subscription settings for) a mailbox to a topic.
func (s *Store) UpsertSubscription(ctx context.Context, req model.UpsertSubscriptionRequest) (model.Subscription, error) {
	mailboxID := strings.TrimSpace(req.MailboxID)
	topicID := strings.TrimSpace(req.TopicID)
	if mailboxID == "" {
		return model.Subscription{}, fmt.Errorf("%w: mailbox_id is required", ErrInvalidInput)
	}
	if topicID == "" {
		return model.Subscription{}, fmt.Errorf("%w: topic_id is required", ErrInvalidInput)
	}
	wakeMode := strings.TrimSpace(req.WakeMode)
	if wakeMode == "" {
		wakeMode = model.WakeModeNever
	}
	if !model.ValidWakeMode(wakeMode) {
		return model.Subscription{}, fmt.Errorf("%w: invalid wake_mode %q", ErrInvalidInput, wakeMode)
	}
	topicKind := strings.TrimSpace(req.TopicKind)
	if topicKind == "" {
		topicKind = inferTopicKind(topicID)
	}
	if !model.ValidTopicKind(topicKind) {
		return model.Subscription{}, fmt.Errorf("%w: invalid topic_kind %q", ErrInvalidInput, topicKind)
	}

	var sub model.Subscription
	now := s.nowMs()

	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		mb, err := ensureMailboxTx(ctx, tx, mailboxID, now)
		if err != nil {
			return err
		}
		if mb.Lifecycle != model.LifecycleActive {
			return fmt.Errorf("%w: cannot subscribe closed mailbox %q", ErrMailboxClosed, mailboxID)
		}
		var subErr error
		sub, subErr = upsertSubscriptionTx(ctx, tx, mailboxID, topicID, topicKind, req.TopicTitle, req.TopicDescription, wakeMode, req.WakeFilter, req.CursorSeq, req.Active, req.CreateIfMissing, now)
		if subErr != nil {
			return subErr
		}
		return s.bumpBusSeqTx(ctx, tx)
	})
	return sub, err
}

func upsertSubscriptionTx(
	ctx context.Context,
	tx *sql.Tx,
	mailboxID, topicID, topicKind, topicTitle, topicDesc, wakeMode, wakeFilter string,
	cursorSeq *int64,
	activePtr *bool,
	createIfMissing bool,
	now int64,
) (model.Subscription, error) {
	if err := ensureTopicTx(ctx, tx, topicID, topicKind, topicTitle, topicDesc, now); err != nil {
		return model.Subscription{}, err
	}

	active := true
	if activePtr != nil {
		active = *activePtr
	}

	var existingCursor int64
	var existingWakeMode, existingWakeFilter string
	var existingActiveInt int
	var existingCreated, existingUpdated int64
	err := tx.QueryRowContext(ctx, `
		SELECT cursor_seq, wake_mode, wake_filter, active, created_at, updated_at
		FROM subscriptions
		WHERE mailbox_id = ? AND topic_id = ?
	`, mailboxID, topicID).Scan(&existingCursor, &existingWakeMode, &existingWakeFilter, &existingActiveInt, &existingCreated, &existingUpdated)
	found := err == nil
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return model.Subscription{}, err
	}

	if found && createIfMissing {
		var tKind, tTitle string
		_ = tx.QueryRowContext(ctx, `SELECT kind, title FROM topics WHERE topic_id = ?`, topicID).Scan(&tKind, &tTitle)
		return model.Subscription{
			MailboxID:  mailboxID,
			TopicID:    topicID,
			TopicKind:  tKind,
			TopicTitle: tTitle,
			CursorSeq:  existingCursor,
			WakeMode:   existingWakeMode,
			WakeFilter: existingWakeFilter,
			Active:     existingActiveInt != 0,
			CreatedAt:  existingCreated,
			UpdatedAt:  existingUpdated,
		}, nil
	}

	finalCursor := existingCursor
	if cursorSeq != nil && *cursorSeq >= 0 {
		finalCursor = *cursorSeq
	}
	createdAt := existingCreated
	if !found {
		createdAt = now
	}

	if !found {
		_, err = tx.ExecContext(ctx, `
			INSERT INTO subscriptions (
				mailbox_id, topic_id, cursor_seq, wake_mode, wake_filter, active, created_at, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		`, mailboxID, topicID, finalCursor, wakeMode, strings.TrimSpace(wakeFilter), boolToInt(active), createdAt, now)
	} else {
		_, err = tx.ExecContext(ctx, `
			UPDATE subscriptions
			SET cursor_seq = ?, wake_mode = ?, wake_filter = ?, active = ?, updated_at = ?
			WHERE mailbox_id = ? AND topic_id = ?
		`, finalCursor, wakeMode, strings.TrimSpace(wakeFilter), boolToInt(active), now, mailboxID, topicID)
	}
	if err != nil {
		return model.Subscription{}, err
	}
	if cursorSeq != nil && *cursorSeq >= 0 {
		if _, err := tx.ExecContext(ctx, `
			DELETE FROM subscription_consumed_items
			WHERE mailbox_id = ? AND topic_id = ? AND item_seq <= ?
		`, mailboxID, topicID, finalCursor); err != nil {
			return model.Subscription{}, err
		}
	}

	var tKind, tTitle string
	_ = tx.QueryRowContext(ctx, `SELECT kind, title FROM topics WHERE topic_id = ?`, topicID).Scan(&tKind, &tTitle)

	return model.Subscription{
		MailboxID:  mailboxID,
		TopicID:    topicID,
		TopicKind:  tKind,
		TopicTitle: tTitle,
		CursorSeq:  finalCursor,
		WakeMode:   wakeMode,
		WakeFilter: strings.TrimSpace(wakeFilter),
		Active:     active,
		CreatedAt:  createdAt,
		UpdatedAt:  now,
	}, nil
}

// DeleteSubscription deactivates a mailbox's subscription to topic_id.
func (s *Store) DeleteSubscription(ctx context.Context, req model.DeleteSubscriptionRequest) error {
	mailboxID := strings.TrimSpace(req.MailboxID)
	topicID := strings.TrimSpace(req.TopicID)
	if mailboxID == "" || topicID == "" {
		return fmt.Errorf("%w: mailbox_id and topic_id are required", ErrInvalidInput)
	}
	now := s.nowMs()
	return s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			UPDATE subscriptions SET active = 0, updated_at = ?
			WHERE mailbox_id = ? AND topic_id = ?
		`, now, mailboxID, topicID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			DELETE FROM subscription_consumed_items
			WHERE mailbox_id = ? AND topic_id = ?
		`, mailboxID, topicID); err != nil {
			return err
		}
		return s.bumpBusSeqTx(ctx, tx)
	})
}

// ListSubscriptions returns active subscriptions (with unread item counts) for mailboxID.
func (s *Store) ListSubscriptions(ctx context.Context, mailboxID string, includeInactive bool) ([]model.Subscription, error) {
	id := strings.TrimSpace(mailboxID)
	if id == "" {
		return nil, fmt.Errorf("%w: mailbox_id is required", ErrInvalidInput)
	}
	return s.listSubscriptions(ctx, id, "", includeInactive)
}

// ListHostSubscriptions restricts the collection to the host's active mailboxes.
func (s *Store) ListHostSubscriptions(ctx context.Context, hostID string, includeInactive bool) ([]model.Subscription, error) {
	hostID = strings.TrimSpace(hostID)
	if hostID == "" {
		return nil, fmt.Errorf("%w: host_id is required", ErrInvalidInput)
	}
	return s.listSubscriptions(ctx, "", hostID, includeInactive)
}

func (s *Store) listSubscriptions(ctx context.Context, mailboxID, hostID string, includeInactive bool) ([]model.Subscription, error) {
	subs := []model.Subscription{}
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		q := `
			SELECT s.mailbox_id, s.topic_id, t.kind, t.title, s.cursor_seq,
			       s.wake_mode, s.wake_filter, s.active, s.created_at, s.updated_at,
			       (SELECT COUNT(*) FROM feed_items f
			        WHERE f.topic_id = s.topic_id
			          AND f.item_seq > s.cursor_seq
			          AND NOT EXISTS (
			              SELECT 1 FROM subscription_consumed_items c
			              WHERE c.mailbox_id = s.mailbox_id AND c.topic_id = f.topic_id AND c.item_seq = f.item_seq
			          )) AS unread_cnt
			FROM subscriptions s
			JOIN topics t ON t.topic_id = s.topic_id
		`
		id := mailboxID
		if hostID != "" {
			q += ` JOIN mailboxes m ON m.mailbox_id = s.mailbox_id
			       WHERE m.host_id = ? AND m.lifecycle = 'active'`
			id = hostID
		} else {
			q += " WHERE s.mailbox_id = ?"
		}
		if !includeInactive {
			q += " AND s.active = 1"
		}
		q += " ORDER BY s.mailbox_id ASC, s.topic_id ASC"
		rows, err := tx.QueryContext(ctx, q, id)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var sub model.Subscription
			var activeInt int
			if err := rows.Scan(
				&sub.MailboxID, &sub.TopicID, &sub.TopicKind, &sub.TopicTitle,
				&sub.CursorSeq, &sub.WakeMode, &sub.WakeFilter, &activeInt,
				&sub.CreatedAt, &sub.UpdatedAt, &sub.Unread,
			); err != nil {
				return err
			}
			sub.Active = activeInt != 0
			subs = append(subs, sub)
		}
		return rows.Err()
	})
	return subs, err
}

// RecentFeedItems includes unsubscribed topics and already consumed items.
func (s *Store) RecentFeedItems(ctx context.Context, limit int) ([]model.RecentFeedItem, error) {
	items := []model.RecentFeedItem{}
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			SELECT f.item_seq, f.topic_id, f.severity, f.title, f.published_at, f.dedup_key
			FROM feed_items f JOIN topics t ON f.topic_id = t.topic_id
			ORDER BY f.item_seq DESC LIMIT ?`, limit)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var item model.RecentFeedItem
			if err := rows.Scan(&item.ItemSeq, &item.TopicID, &item.Severity, &item.Title, &item.PublishedAt, &item.DedupKey); err != nil {
				return err
			}
			items = append(items, item)
		}
		return rows.Err()
	})
	return items, err
}

// IngestEvent is the unified external ingress supporting either topic feed items
// or direct messages.
func (s *Store) IngestEvent(ctx context.Context, req model.IngestEventRequest) (model.IngestEventResponse, error) {
	hasTopic := strings.TrimSpace(req.TopicID) != ""
	hasDirect := strings.TrimSpace(req.ToMailboxID) != ""
	if hasTopic == hasDirect {
		return model.IngestEventResponse{}, fmt.Errorf("%w: specify exactly one of topic_id or to_mailbox_id", ErrInvalidInput)
	}

	if hasDirect {
		fromID := strings.TrimSpace(req.FromMailboxID)
		if fromID == "" {
			fromID = "webhook"
		}
		body := strings.TrimSpace(req.Body)
		if body == "" {
			body = strings.TrimSpace(req.Summary)
		}
		if body == "" {
			body = strings.TrimSpace(req.Title)
		}
		sayRes, err := s.SendDirectMessage(ctx, model.SayRequest{
			ToMailboxID:    req.ToMailboxID,
			FromMailboxID:  fromID,
			ReplyToMsgID:   req.ReplyToMsgID,
			Priority:       req.Priority,
			Body:           body,
			Meta:           req.Meta,
			IdempotencyKey: req.IdempotencyKey,
			NoWake:         req.SuppressWake,
		})
		if err != nil {
			return model.IngestEventResponse{}, err
		}
		var tickets []string
		if sayRes.WakeTicketID != "" {
			tickets = []string{sayRes.WakeTicketID}
		}
		return model.IngestEventResponse{
			Kind:          model.TargetKindDirect,
			Deduplicated:  sayRes.Deduplicated,
			DirectMessage: &sayRes.Message,
			WakeTicketIDs: tickets,
		}, nil
	}

	item, dedup, ticketIDs, err := s.IngestFeedItem(ctx, FeedItemInput{
		TopicID:      req.TopicID,
		TopicKind:    req.TopicKind,
		TopicTitle:   req.TopicTitle,
		DedupKey:     req.DedupKey,
		Title:        req.Title,
		Summary:      req.Summary,
		URL:          req.URL,
		Severity:     req.Severity,
		Payload:      req.Payload,
		PublishedAt:  req.PublishedAt,
		SuppressWake: req.SuppressWake,
	})
	if err != nil {
		return model.IngestEventResponse{}, err
	}
	return model.IngestEventResponse{
		Kind:          model.TargetKindTopic,
		Deduplicated:  dedup,
		FeedItem:      &item,
		WakeTicketIDs: ticketIDs,
	}, nil
}

// FeedItemInput holds fields for ingesting a single topic feed item.
type FeedItemInput struct {
	TopicID      string
	TopicKind    string
	TopicTitle   string
	DedupKey     string
	Title        string
	Summary      string
	URL          string
	Severity     string
	Payload      json.RawMessage
	PublishedAt  int64
	SuppressWake bool
}

// IngestFeedItem idempotently inserts a feed item keyed by UNIQUE(topic_id, dedup_key)
// and emits feed_alert wake tickets for active matching subscriptions.
func (s *Store) IngestFeedItem(ctx context.Context, in FeedItemInput) (model.FeedItem, bool, []string, error) {
	topicID := strings.TrimSpace(in.TopicID)
	if topicID == "" {
		return model.FeedItem{}, false, nil, fmt.Errorf("%w: topic_id is required", ErrInvalidInput)
	}
	sev := strings.TrimSpace(in.Severity)
	if sev == "" {
		sev = model.SeverityInfo
	}
	if !model.ValidSeverity(sev) {
		return model.FeedItem{}, false, nil, fmt.Errorf("%w: invalid severity %q", ErrInvalidInput, sev)
	}
	topicKind := strings.TrimSpace(in.TopicKind)
	if topicKind == "" {
		topicKind = inferTopicKind(topicID)
	}
	if !model.ValidTopicKind(topicKind) {
		return model.FeedItem{}, false, nil, fmt.Errorf("%w: invalid topic_kind %q", ErrInvalidInput, topicKind)
	}
	in.TopicID = topicID
	in.TopicKind = topicKind
	in.Severity = sev

	var item model.FeedItem
	var dedup bool
	var ticketIDs []string
	var notifyHosts []string
	now := s.nowMs()

	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		var err error
		item, dedup, ticketIDs, notifyHosts, err = ingestFeedItemTx(ctx, tx, in, now)
		if err != nil {
			return err
		}
		if !dedup || strings.TrimSpace(in.TopicTitle) != "" {
			return s.bumpBusSeqTx(ctx, tx)
		}
		return nil
	})
	if err != nil {
		return model.FeedItem{}, false, nil, err
	}
	for _, h := range notifyHosts {
		s.wakeSignals.Notify(h)
	}
	return item, dedup, ticketIDs, nil
}

func ingestFeedItemTx(
	ctx context.Context,
	tx *sql.Tx,
	in FeedItemInput,
	now int64,
) (model.FeedItem, bool, []string, []string, error) {
	if err := ensureTopicTx(ctx, tx, in.TopicID, in.TopicKind, in.TopicTitle, "", now); err != nil {
		return model.FeedItem{}, false, nil, nil, err
	}

	itemID := newULID()
	dedupKey := strings.TrimSpace(in.DedupKey)
	if dedupKey == "" {
		dedupKey = itemID
	}

	// Idempotency lookup on (topic_id, dedup_key).
	existing, found, err := getFeedItemByDedupTx(ctx, tx, in.TopicID, dedupKey)
	if err != nil {
		return model.FeedItem{}, false, nil, nil, err
	}
	if found {
		return existing, true, nil, nil, nil
	}

	payloadStr := model.NormalizeJSONObject(in.Payload)
	pubAt := in.PublishedAt
	if pubAt <= 0 {
		pubAt = now
	}

	res, err := tx.ExecContext(ctx, `
		INSERT INTO feed_items (
			item_id, topic_id, dedup_key, title, summary, url,
			severity, payload_json, published_at, created_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, itemID, in.TopicID, dedupKey, strings.TrimSpace(in.Title), strings.TrimSpace(in.Summary),
		strings.TrimSpace(in.URL), in.Severity, payloadStr, pubAt, now)
	if err != nil {
		return model.FeedItem{}, false, nil, nil, err
	}
	seq, err := res.LastInsertId()
	if err != nil {
		return model.FeedItem{}, false, nil, nil, err
	}

	item := model.FeedItem{
		ItemSeq:     seq,
		ItemID:      itemID,
		TopicID:     in.TopicID,
		DedupKey:    dedupKey,
		Title:       strings.TrimSpace(in.Title),
		Summary:     strings.TrimSpace(in.Summary),
		URL:         strings.TrimSpace(in.URL),
		Severity:    in.Severity,
		Payload:     json.RawMessage(payloadStr),
		PublishedAt: pubAt,
		CreatedAt:   now,
	}

	if in.SuppressWake {
		return item, false, nil, nil, nil
	}

	// Evaluate active subscribers for wake_mode (never | match | always).
	rows, err := tx.QueryContext(ctx, `
		SELECT s.wake_mode, s.wake_filter,
		       m.mailbox_id, m.title, m.host_kind, m.host_id, m.machine_id,
		       m.presence, m.lifecycle, m.wake_policy, m.debounce_ms, m.remind_cooldown_ms,
		       m.last_reminded_at, m.created_at, m.updated_at, m.closed_at
		FROM subscriptions s
		JOIN mailboxes m ON m.mailbox_id = s.mailbox_id
		WHERE s.topic_id = ?
		  AND s.active = 1
		  AND s.wake_mode != 'never'
		  AND m.lifecycle = 'active'
		  AND m.wake_policy != 'passive'
	`, in.TopicID)
	if err != nil {
		return model.FeedItem{}, false, nil, nil, err
	}

	type subMatch struct {
		wakeMode   string
		wakeFilter string
		mb         model.Mailbox
	}
	var subs []subMatch
	for rows.Next() {
		var sm subMatch
		var closedAt sql.NullInt64
		if err := rows.Scan(
			&sm.wakeMode, &sm.wakeFilter,
			&sm.mb.MailboxID, &sm.mb.Title, &sm.mb.HostKind, &sm.mb.HostID, &sm.mb.MachineID,
			&sm.mb.Presence, &sm.mb.Lifecycle, &sm.mb.WakePolicy, &sm.mb.DebounceMs, &sm.mb.RemindCooldownMs,
			&sm.mb.LastRemindedAt, &sm.mb.CreatedAt, &sm.mb.UpdatedAt, &closedAt,
		); err != nil {
			rows.Close()
			return model.FeedItem{}, false, nil, nil, err
		}
		if closedAt.Valid {
			v := closedAt.Int64
			sm.mb.ClosedAt = &v
		}
		subs = append(subs, sm)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return model.FeedItem{}, false, nil, nil, err
	}
	rows.Close()

	var ticketIDs []string
	hostSet := make(map[string]struct{})
	ticketPrio := model.PriorityNormal
	if item.Severity == model.SeverityUrgent {
		ticketPrio = model.PriorityUrgent
	}

	for _, sm := range subs {
		if sm.mb.WakePolicy == model.WakePolicyUrgentOnly && item.Severity != model.SeverityUrgent {
			continue
		}
		matched := false
		switch sm.wakeMode {
		case model.WakeModeAlways:
			matched = true
		case model.WakeModeMatch:
			matched = MatchWakeFilter(sm.wakeFilter, item)
		}
		if !matched {
			continue
		}

		label := item.Title
		if label == "" {
			label = item.Summary
		}
		summary := fmt.Sprintf("feed_alert [%s]: %s", item.TopicID, truncatePreview(label, 96))
		t, err := upsertPendingWakeTicketTx(ctx, tx, wakeUpsertParams{
			Mailbox:     sm.mb,
			Reason:      model.WakeReasonFeedAlert,
			Priority:    ticketPrio,
			Summary:     summary,
			AddFeedSeqs: []int64{item.ItemSeq},
			Immediate:   item.Severity == model.SeverityUrgent,
			Now:         now,
		})
		if err != nil {
			return model.FeedItem{}, false, nil, nil, err
		}
		if t != nil {
			ticketIDs = append(ticketIDs, t.TicketID)
			if sm.mb.Presence != model.PresenceRunning {
				hostSet[sm.mb.HostID] = struct{}{}
			}
		}
	}

	notifyHosts := make([]string, 0, len(hostSet))
	for h := range hostSet {
		notifyHosts = append(notifyHosts, h)
	}
	return item, false, ticketIDs, notifyHosts, nil
}

// MatchWakeFilter evaluates wake_filter against a feed item.
// Supports comma-separated OR clauses:
//   - "severity:urgent|important" (matches item.Severity against any pipe-separated level)
//   - case-insensitive substring keywords (also supports pipe-separated OR keywords like "CVE|outage")
func MatchWakeFilter(filter string, item model.FeedItem) bool {
	trimmed := strings.TrimSpace(filter)
	if trimmed == "" {
		return false
	}
	haystack := strings.ToLower(item.Title + "\n" + item.Summary + "\n" + item.URL + "\n" + string(item.Payload))
	itemSev := strings.ToLower(item.Severity)

	for _, rawClause := range strings.Split(trimmed, ",") {
		clause := strings.TrimSpace(rawClause)
		if clause == "" {
			continue
		}
		lowerClause := strings.ToLower(clause)
		if strings.HasPrefix(lowerClause, "severity:") {
			levels := strings.TrimSpace(lowerClause[len("severity:"):])
			for _, lvl := range strings.Split(levels, "|") {
				if strings.TrimSpace(lvl) == itemSev && itemSev != "" {
					return true
				}
			}
			continue
		}
		for _, kw := range strings.Split(lowerClause, "|") {
			kw = strings.TrimSpace(kw)
			if kw != "" && strings.Contains(haystack, kw) {
				return true
			}
		}
	}
	return false
}

func estimateFeedItemBytes(it model.FeedItem) int {
	if raw, err := json.Marshal(it); err == nil {
		return len(raw) + 64
	}
	return len(it.ItemID) + len(it.TopicID) + len(it.DedupKey) + len(it.Title)*6 +
		len(it.Summary)*6 + len(it.URL) + len(it.Payload) + 256
}

// PullNews returns incremental feed items newer than the mailbox's subscription cursor_seq,
// bounded by both limit and MaxPagePayloadBytes.
// When peek=false, atomically advances cursor_seq ONLY for the returned page's items and
// skips any pending wake tickets whose direct + feed payloads are now completely consumed.
func (s *Store) PullNews(ctx context.Context, req model.PullNewsRequest) (model.PullNewsResponse, error) {
	mailboxID := strings.TrimSpace(req.MailboxID)
	if mailboxID == "" {
		return model.PullNewsResponse{}, fmt.Errorf("%w: mailbox_id is required", ErrInvalidInput)
	}
	topicID := strings.TrimSpace(req.TopicID)
	limit := req.Limit
	if limit <= 0 {
		limit = 30
	}
	if limit > 100 {
		limit = 100
	}

	resp := model.PullNewsResponse{
		Items:   []model.FeedItem{},
		Cursors: map[string]int64{},
	}

	queryFn := func(tx *sql.Tx) ([]model.FeedItem, map[string]int64, error) {
		var rows *sql.Rows
		var err error
		if topicID != "" {
			rows, err = tx.QueryContext(ctx, `
				SELECT f.item_seq, f.item_id, f.topic_id, f.dedup_key, f.title, f.summary,
				       f.url, f.severity, f.payload_json, f.published_at, f.created_at
				FROM feed_items f
				JOIN subscriptions s ON s.topic_id = f.topic_id
				WHERE s.mailbox_id = ? AND s.topic_id = ? AND s.active = 1 AND f.item_seq > s.cursor_seq
				  AND NOT EXISTS (
				      SELECT 1 FROM subscription_consumed_items c
				      WHERE c.mailbox_id = s.mailbox_id AND c.topic_id = f.topic_id AND c.item_seq = f.item_seq
				  )
				ORDER BY f.item_seq ASC
				LIMIT ?
			`, mailboxID, topicID, limit)
		} else {
			rows, err = tx.QueryContext(ctx, `
				SELECT f.item_seq, f.item_id, f.topic_id, f.dedup_key, f.title, f.summary,
				       f.url, f.severity, f.payload_json, f.published_at, f.created_at
				FROM feed_items f
				JOIN subscriptions s ON s.topic_id = f.topic_id
				WHERE s.mailbox_id = ? AND s.active = 1 AND f.item_seq > s.cursor_seq
				  AND NOT EXISTS (
				      SELECT 1 FROM subscription_consumed_items c
				      WHERE c.mailbox_id = s.mailbox_id AND c.topic_id = f.topic_id AND c.item_seq = f.item_seq
				  )
				ORDER BY f.item_seq ASC
				LIMIT ?
			`, mailboxID, limit)
		}
		if err != nil {
			return nil, nil, err
		}
		defer rows.Close()
		var items []model.FeedItem
		maxByTopic := make(map[string]int64)
		totalBytes := 0
		for rows.Next() {
			it, err := scanFeedItem(rows)
			if err != nil {
				return nil, nil, err
			}
			est := estimateFeedItemBytes(it)
			if len(items) > 0 && totalBytes+est > MaxPagePayloadBytes {
				break
			}
			totalBytes += est
			items = append(items, it)
			if it.ItemSeq > maxByTopic[it.TopicID] {
				maxByTopic[it.TopicID] = it.ItemSeq
			}
		}
		if err := rows.Err(); err != nil {
			return nil, nil, err
		}
		return items, maxByTopic, nil
	}

	if req.Peek {
		err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
			items, _, err := queryFn(tx)
			if err != nil {
				return err
			}
			if items != nil {
				resp.Items = items
			}
			return loadCursorsTx(ctx, tx, mailboxID, topicID, resp.Cursors)
		})
		return resp, err
	}

	var notifyHostID string
	now := s.nowMs()
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		items, maxByTopic, err := queryFn(tx)
		if err != nil {
			return err
		}
		for tid, maxSeq := range maxByTopic {
			if _, err := tx.ExecContext(ctx, `
				UPDATE subscriptions
				SET cursor_seq = CASE WHEN cursor_seq < ? THEN ? ELSE cursor_seq END,
				    updated_at = ?
				WHERE mailbox_id = ? AND topic_id = ? AND active = 1
			`, maxSeq, maxSeq, now, mailboxID, tid); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `
				DELETE FROM subscription_consumed_items
				WHERE mailbox_id = ? AND topic_id = ? AND item_seq <= ?
			`, mailboxID, tid, maxSeq); err != nil {
				return err
			}
			// Fold any contiguous already-consumed items immediately following maxSeq into cursor_seq.
			if err := advanceSubscriptionCursorTx(ctx, tx, mailboxID, tid, now); err != nil {
				return err
			}
		}
		if len(maxByTopic) > 0 {
			_, nextHost, err := skipConsumedPendingTicketsTx(ctx, tx, mailboxID, now)
			if err != nil {
				return err
			}
			notifyHostID = nextHost
			if err := s.bumpBusSeqTx(ctx, tx); err != nil {
				return err
			}
		}
		if items != nil {
			resp.Items = items
		}
		return loadCursorsTx(ctx, tx, mailboxID, topicID, resp.Cursors)
	})
	if err != nil {
		return model.PullNewsResponse{}, err
	}
	if notifyHostID != "" {
		s.wakeSignals.Notify(notifyHostID)
	}
	return resp, nil
}

// advanceSubscriptionCursorTx advances subscriptions.cursor_seq across any contiguous
// prefix of items in subscription_consumed_items that precede the earliest still-unconsumed
// feed_item for (mailboxID, topicID), pruning all consumed entries <= the new cursor_seq.
func advanceSubscriptionCursorTx(ctx context.Context, tx *sql.Tx, mailboxID, topicID string, now int64) error {
	var curSeq int64
	var active int
	err := tx.QueryRowContext(ctx, `
		SELECT cursor_seq, active FROM subscriptions WHERE mailbox_id = ? AND topic_id = ?
	`, mailboxID, topicID).Scan(&curSeq, &active)
	if errors.Is(err, sql.ErrNoRows) || active == 0 {
		return nil
	}
	if err != nil {
		return err
	}

	// Clean any stale rows already at or below cursor_seq.
	if _, err := tx.ExecContext(ctx, `
		DELETE FROM subscription_consumed_items
		WHERE mailbox_id = ? AND topic_id = ? AND item_seq <= ?
	`, mailboxID, topicID, curSeq); err != nil {
		return err
	}

	var minUnconsumed sql.NullInt64
	if err := tx.QueryRowContext(ctx, `
		SELECT MIN(f.item_seq)
		FROM feed_items f
		WHERE f.topic_id = ?
		  AND f.item_seq > ?
		  AND NOT EXISTS (
		      SELECT 1 FROM subscription_consumed_items c
		      WHERE c.mailbox_id = ? AND c.topic_id = f.topic_id AND c.item_seq = f.item_seq
		  )
	`, topicID, curSeq, mailboxID).Scan(&minUnconsumed); err != nil {
		return err
	}

	var maxAdvance sql.NullInt64
	if minUnconsumed.Valid {
		err = tx.QueryRowContext(ctx, `
			SELECT MAX(item_seq)
			FROM subscription_consumed_items
			WHERE mailbox_id = ? AND topic_id = ? AND item_seq > ? AND item_seq < ?
		`, mailboxID, topicID, curSeq, minUnconsumed.Int64).Scan(&maxAdvance)
	} else {
		err = tx.QueryRowContext(ctx, `
			SELECT MAX(item_seq)
			FROM subscription_consumed_items
			WHERE mailbox_id = ? AND topic_id = ? AND item_seq > ?
		`, mailboxID, topicID, curSeq).Scan(&maxAdvance)
	}
	if err != nil {
		return err
	}
	if !maxAdvance.Valid || maxAdvance.Int64 <= curSeq {
		return nil
	}

	if _, err := tx.ExecContext(ctx, `
		UPDATE subscriptions
		SET cursor_seq = ?, updated_at = ?
		WHERE mailbox_id = ? AND topic_id = ? AND active = 1 AND cursor_seq < ?
	`, maxAdvance.Int64, now, mailboxID, topicID, maxAdvance.Int64); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `
		DELETE FROM subscription_consumed_items
		WHERE mailbox_id = ? AND topic_id = ? AND item_seq <= ?
	`, mailboxID, topicID, maxAdvance.Int64)
	return err
}

func loadCursorsTx(ctx context.Context, tx *sql.Tx, mailboxID, topicID string, out map[string]int64) error {
	var rows *sql.Rows
	var err error
	if topicID != "" {
		rows, err = tx.QueryContext(ctx, `
			SELECT topic_id, cursor_seq FROM subscriptions WHERE mailbox_id = ? AND topic_id = ? AND active = 1
		`, mailboxID, topicID)
	} else {
		rows, err = tx.QueryContext(ctx, `
			SELECT topic_id, cursor_seq FROM subscriptions WHERE mailbox_id = ? AND active = 1
		`, mailboxID)
	}
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var tid string
		var seq int64
		if err := rows.Scan(&tid, &seq); err != nil {
			return err
		}
		out[tid] = seq
	}
	return rows.Err()
}

func ensureTopicTx(ctx context.Context, tx *sql.Tx, topicID, kind, title, desc string, now int64) error {
	if kind == "" {
		kind = inferTopicKind(topicID)
	}
	_, err := tx.ExecContext(ctx, `
		INSERT INTO topics (topic_id, kind, title, description, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(topic_id) DO UPDATE SET
			title = CASE WHEN excluded.title != '' THEN excluded.title ELSE topics.title END,
			description = CASE WHEN excluded.description != '' THEN excluded.description ELSE topics.description END,
			updated_at = excluded.updated_at
	`, topicID, kind, strings.TrimSpace(title), strings.TrimSpace(desc), now, now)
	return err
}

func inferTopicKind(topicID string) string {
	switch {
	case strings.HasPrefix(topicID, "rss:"):
		return model.TopicKindRSS
	case strings.HasPrefix(topicID, "board:"):
		return model.TopicKindBoard
	case strings.HasPrefix(topicID, "webhook:"):
		return model.TopicKindWebhook
	case strings.HasPrefix(topicID, "timer:"):
		return model.TopicKindTimer
	default:
		return model.TopicKindCustom
	}
}

func getFeedItemByDedupTx(ctx context.Context, tx *sql.Tx, topicID, dedupKey string) (model.FeedItem, bool, error) {
	row := tx.QueryRowContext(ctx, `
		SELECT item_seq, item_id, topic_id, dedup_key, title, summary,
		       url, severity, payload_json, published_at, created_at
		FROM feed_items
		WHERE topic_id = ? AND dedup_key = ?
	`, topicID, dedupKey)
	item, err := scanFeedItem(row)
	if errors.Is(err, sql.ErrNoRows) {
		return model.FeedItem{}, false, nil
	}
	if err != nil {
		return model.FeedItem{}, false, err
	}
	return item, true, nil
}

func scanFeedItem(s rowScanner) (model.FeedItem, error) {
	var it model.FeedItem
	var payloadStr string
	if err := s.Scan(
		&it.ItemSeq, &it.ItemID, &it.TopicID, &it.DedupKey, &it.Title, &it.Summary,
		&it.URL, &it.Severity, &payloadStr, &it.PublishedAt, &it.CreatedAt,
	); err != nil {
		return model.FeedItem{}, err
	}
	it.Payload = json.RawMessage(payloadStr)
	return it, nil
}
