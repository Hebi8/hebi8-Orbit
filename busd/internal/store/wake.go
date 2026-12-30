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

type wakeUpsertParams struct {
	Mailbox       model.Mailbox
	Reason        string
	Priority      string
	Summary       string
	AddMsgIDs     []string
	AddFeedSeqs   []int64
	Immediate     bool
	Now           int64
	OverrideTitle bool
}

func effectiveDebounceMs(debounceMs int64) int64 {
	if debounceMs <= 0 {
		return 0
	}
	if debounceMs > model.MaxCoalesceWindowMs {
		return model.MaxCoalesceWindowMs
	}
	return debounceMs
}

// upsertPendingWakeTicketTx creates a new pending wake ticket or coalesces into an
// existing pending wake ticket for the same mailbox (Invariant 2 + 5000ms hard cap).
func upsertPendingWakeTicketTx(ctx context.Context, tx *sql.Tx, p wakeUpsertParams) (*model.WakeTicket, error) {
	row := tx.QueryRowContext(ctx, `
		SELECT ticket_seq, ticket_id, host_id, mailbox_id, reason, priority, summary,
		       msg_ids_json, feed_seqs_json, state, lease_owner, lease_until_ms, lease_seq,
		       attempts, available_at_ms, last_error, created_at, updated_at
		FROM wake_tickets
		WHERE mailbox_id = ? AND state = 'pending'
		ORDER BY ticket_seq ASC
		LIMIT 1
	`, p.Mailbox.MailboxID)
	existing, err := scanWakeTicket(row)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}

	if err == nil {
		// Coalesce into existing pending ticket.
		existing.MsgIDs = mergeUniqueStrings(existing.MsgIDs, p.AddMsgIDs)
		existing.FeedSeqs = mergeUniqueInt64s(existing.FeedSeqs, p.AddFeedSeqs)

		wasUrgent := existing.Priority == model.PriorityUrgent
		if p.Priority == model.PriorityUrgent {
			existing.Priority = model.PriorityUrgent
		}
		if p.OverrideTitle && p.Reason != "" {
			existing.Reason = p.Reason
		}
		if p.Summary != "" && (p.OverrideTitle || len(existing.MsgIDs) > 1 || existing.Summary == "") {
			if len(existing.MsgIDs) > 1 && !p.OverrideTitle {
				existing.Summary = fmt.Sprintf("%d unread direct messages (%s)", len(existing.MsgIDs), p.Summary)
			} else {
				existing.Summary = p.Summary
			}
		}

		// Compute updated available_at_ms:
		// Respect existing NACK backoff when attempts > 0; enforce hard 5000ms cap from created_at.
		if existing.Attempts == 0 {
			switch {
			case p.Immediate || p.Priority == model.PriorityUrgent:
				if p.Now < existing.AvailableAtMs {
					existing.AvailableAtMs = p.Now
				}
			case wasUrgent:
				// Do not delay an already-urgent ticket.
			case p.Mailbox.DebounceMs <= 0:
				if p.Now < existing.AvailableAtMs {
					existing.AvailableAtMs = p.Now
				}
			default:
				capAt := existing.CreatedAt + model.MaxCoalesceWindowMs
				slid := p.Now + p.Mailbox.DebounceMs
				if slid > capAt {
					slid = capAt
				}
				existing.AvailableAtMs = slid
			}
		}

		existing.HostID = p.Mailbox.HostID
		existing.UpdatedAt = p.Now

		msgJSON, _ := json.Marshal(existing.MsgIDs)
		feedJSON, _ := json.Marshal(existing.FeedSeqs)

		if _, err := tx.ExecContext(ctx, `
			UPDATE wake_tickets
			SET host_id = ?, reason = ?, priority = ?, summary = ?,
			    msg_ids_json = ?, feed_seqs_json = ?,
			    available_at_ms = ?, updated_at = ?
			WHERE ticket_id = ? AND state = 'pending'
		`, existing.HostID, existing.Reason, existing.Priority, existing.Summary,
			string(msgJSON), string(feedJSON), existing.AvailableAtMs, existing.UpdatedAt, existing.TicketID); err != nil {
			return nil, err
		}
		return &existing, nil
	}

	// Create new pending ticket (hard 5000ms cap applies on initial creation as well).
	avail := p.Now
	if !p.Immediate && p.Priority != model.PriorityUrgent {
		avail = p.Now + effectiveDebounceMs(p.Mailbox.DebounceMs)
	}
	msgIDs := mergeUniqueStrings(nil, p.AddMsgIDs)
	feedSeqs := mergeUniqueInt64s(nil, p.AddFeedSeqs)
	msgJSON, _ := json.Marshal(msgIDs)
	feedJSON, _ := json.Marshal(feedSeqs)

	prio := p.Priority
	if prio == "" {
		prio = model.PriorityNormal
	}

	ticket := model.WakeTicket{
		TicketID:      newULID(),
		HostID:        p.Mailbox.HostID,
		MailboxID:     p.Mailbox.MailboxID,
		Reason:        p.Reason,
		Priority:      prio,
		Summary:       p.Summary,
		MsgIDs:        msgIDs,
		FeedSeqs:      feedSeqs,
		State:         model.WakeStatePending,
		LeaseSeq:      0,
		Attempts:      0,
		AvailableAtMs: avail,
		CreatedAt:     p.Now,
		UpdatedAt:     p.Now,
	}

	res, err := tx.ExecContext(ctx, `
		INSERT INTO wake_tickets (
			ticket_id, host_id, mailbox_id, reason, priority, summary,
			msg_ids_json, feed_seqs_json, state, lease_owner, lease_until_ms, lease_seq,
			attempts, available_at_ms, last_error, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, 'pending', '', 0, 0, 0, ?, '', ?, ?)
	`, ticket.TicketID, ticket.HostID, ticket.MailboxID, ticket.Reason, ticket.Priority, ticket.Summary,
		string(msgJSON), string(feedJSON), ticket.AvailableAtMs, ticket.CreatedAt, ticket.UpdatedAt)
	if err != nil {
		return nil, err
	}
	seq, err := res.LastInsertId()
	if err != nil {
		return nil, err
	}
	ticket.TicketSeq = seq
	return &ticket, nil
}

// isTicketConsumedTx returns true when a wake ticket originally carried direct msg_ids
// and/or feed_seqs, and EVERY associated direct message is no longer unread AND EVERY
// associated feed item is either covered by an active subscription's cursor_seq or
// belongs to an inactive/absent subscription.
func isTicketConsumedTx(ctx context.Context, tx *sql.Tx, t model.WakeTicket) (bool, error) {
	if len(t.MsgIDs) == 0 && len(t.FeedSeqs) == 0 {
		return false, nil
	}

	if len(t.MsgIDs) > 0 {
		placeholders, args := inClauseArgs(t.MsgIDs)
		queryArgs := append([]any{t.MailboxID}, args...)
		var unreadDirect int
		if err := tx.QueryRowContext(ctx, `
			SELECT COUNT(*)
			FROM direct_messages
			WHERE to_mailbox_id = ? AND state = 'unread' AND msg_id IN (`+placeholders+`)
		`, queryArgs...).Scan(&unreadDirect); err != nil {
			return false, err
		}
		if unreadDirect > 0 {
			return false, nil
		}
	}

	if len(t.FeedSeqs) > 0 {
		placeholders := make([]string, len(t.FeedSeqs))
		args := make([]any, 0, len(t.FeedSeqs)+1)
		args = append(args, t.MailboxID)
		for i, seq := range t.FeedSeqs {
			placeholders[i] = "?"
			args = append(args, seq)
		}
		var unconsumedFeed int
		if err := tx.QueryRowContext(ctx, `
			SELECT COUNT(*)
			FROM feed_items f
			JOIN subscriptions s ON s.topic_id = f.topic_id
			WHERE s.mailbox_id = ?
			  AND s.active = 1
			  AND f.item_seq IN (`+strings.Join(placeholders, ",")+`)
			  AND f.item_seq > s.cursor_seq
			  AND NOT EXISTS (
			      SELECT 1 FROM subscription_consumed_items c
			      WHERE c.mailbox_id = s.mailbox_id AND c.topic_id = f.topic_id AND c.item_seq = f.item_seq
			  )
		`, args...).Scan(&unconsumedFeed); err != nil {
			return false, err
		}
		if unconsumedFeed > 0 {
			return false, nil
		}
	}

	return true, nil
}

// skipConsumedPendingTicketsTx skips all pending wake tickets of mailboxID whose
// direct + feed payloads have been completely consumed. If skipping frees a subsequent
// pending head ticket, returns its host_id so callers can wake long-polling claimers.
func skipConsumedPendingTicketsTx(ctx context.Context, tx *sql.Tx, mailboxID string, now int64) (int, string, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT ticket_seq, ticket_id, host_id, mailbox_id, reason, priority, summary,
		       msg_ids_json, feed_seqs_json, state, lease_owner, lease_until_ms, lease_seq,
		       attempts, available_at_ms, last_error, created_at, updated_at
		FROM wake_tickets
		WHERE mailbox_id = ? AND state = 'pending'
		ORDER BY ticket_seq ASC
	`, mailboxID)
	if err != nil {
		return 0, "", err
	}
	var pending []model.WakeTicket
	for rows.Next() {
		tk, err := scanWakeTicket(rows)
		if err != nil {
			rows.Close()
			return 0, "", err
		}
		pending = append(pending, tk)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, "", err
	}
	rows.Close()

	skipped := 0
	for _, tk := range pending {
		consumed, err := isTicketConsumedTx(ctx, tx, tk)
		if err != nil {
			return skipped, "", err
		}
		if !consumed {
			continue
		}
		res, err := tx.ExecContext(ctx, `
			UPDATE wake_tickets
			SET state = 'skipped',
			    last_error = 'all_items_consumed',
			    updated_at = ?
			WHERE ticket_id = ? AND state = 'pending'
		`, now, tk.TicketID)
		if err != nil {
			return skipped, "", err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			skipped += int(n)
		}
	}

	var notifyHostID string
	if skipped > 0 {
		notifyHostID, err = nextPendingHeadHostTx(ctx, tx, mailboxID)
		if err != nil {
			return skipped, "", err
		}
	}
	return skipped, notifyHostID, nil
}

// nextPendingHeadHostTx returns the host_id of mailboxID's current open head ticket
// if that head ticket is pending (so callers can notify waiting claimers when a head advances).
func nextPendingHeadHostTx(ctx context.Context, tx *sql.Tx, mailboxID string) (string, error) {
	var state, hostID string
	err := tx.QueryRowContext(ctx, `
		SELECT state, host_id
		FROM wake_tickets
		WHERE mailbox_id = ? AND state IN ('pending', 'leased')
		ORDER BY ticket_seq ASC
		LIMIT 1
	`, mailboxID).Scan(&state, &hostID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if state == model.WakeStatePending {
		return hostID, nil
	}
	return "", nil
}

// ClaimWakeTickets leases up to limit due head-of-line wake tickets for host_id.
// Strict Per-Mailbox Global FIFO Head-of-Line Isolation (Invariant 3):
//   - For each mailbox_id globally, ONLY the earliest open ticket (MIN(ticket_seq) among
//     state IN ('pending', 'leased')) is its head-of-line ticket.
//   - A mailbox can only be claimed if that single head ticket belongs to req.HostID,
//     is claimable (pending OR expired leased), and has available_at_ms <= now.
//   - Different mailboxes' ready head tickets are prioritized by priority (urgent first),
//     then ticket_seq ASC.
//   - Before claiming/reclaiming a head ticket, checks isTicketConsumedTx: consumed tickets
//     are skipped (all_items_consumed) and the mailbox head advances immediately.
//   - Every successful claim atomically increments lease_seq (+1) for ABA protection.
func (s *Store) ClaimWakeTickets(ctx context.Context, req model.ClaimWakeRequest) ([]model.WakeTicket, error) {
	hostID := strings.TrimSpace(req.HostID)
	leaseOwner := strings.TrimSpace(req.LeaseOwner)
	if hostID == "" {
		return nil, fmt.Errorf("%w: host_id is required", ErrInvalidInput)
	}
	if leaseOwner == "" {
		return nil, fmt.Errorf("%w: lease_owner is required", ErrInvalidInput)
	}
	limit := req.Limit
	if limit <= 0 {
		limit = 10
	}
	if limit > 100 {
		limit = 100
	}
	leaseMs := req.LeaseMs
	if leaseMs <= 0 {
		leaseMs = model.DefaultLeaseMs
	}
	if leaseMs < 1000 {
		leaseMs = 1000
	}
	if leaseMs > 300000 {
		leaseMs = 300000
	}

	var claimed []model.WakeTicket
	now := s.nowMs()
	leaseUntil := now + leaseMs

	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		skippedAnyInTx := false
		for len(claimed) < limit {
			rows, err := tx.QueryContext(ctx, `
				SELECT w.ticket_seq, w.ticket_id, w.host_id, w.mailbox_id, w.reason, w.priority, w.summary,
				       w.msg_ids_json, w.feed_seqs_json, w.state, w.lease_owner, w.lease_until_ms, w.lease_seq,
				       w.attempts, w.available_at_ms, w.last_error, w.created_at, w.updated_at
				FROM wake_tickets w
				JOIN mailboxes m ON m.mailbox_id = w.mailbox_id
				WHERE w.ticket_seq = (
					SELECT MIN(h.ticket_seq)
					FROM wake_tickets h
					WHERE h.mailbox_id = w.mailbox_id
					  AND h.state IN ('pending', 'leased')
				)
				  AND w.host_id = ?
				  AND m.lifecycle = 'active'
				  AND m.presence != 'running'
				  AND (
					w.state = 'pending'
					OR (w.state = 'leased' AND w.lease_until_ms <= ?)
				  )
				  AND w.available_at_ms <= ?
				ORDER BY
				  CASE w.priority WHEN 'urgent' THEN 0 ELSE 1 END ASC,
				  w.ticket_seq ASC
			`, hostID, now, now)
			if err != nil {
				return err
			}

			var candidates []model.WakeTicket
			for rows.Next() {
				t, err := scanWakeTicket(rows)
				if err != nil {
					rows.Close()
					return err
				}
				candidates = append(candidates, t)
			}
			if err := rows.Err(); err != nil {
				rows.Close()
				return err
			}
			rows.Close()

			if len(candidates) == 0 {
				break
			}

			skippedAny := false
			for _, cand := range candidates {
				if len(claimed) >= limit {
					break
				}
				consumed, err := isTicketConsumedTx(ctx, tx, cand)
				if err != nil {
					return err
				}
				if consumed {
					if _, err := tx.ExecContext(ctx, `
						UPDATE wake_tickets
						SET state = 'skipped',
						    lease_owner = '',
						    lease_until_ms = 0,
						    last_error = 'all_items_consumed',
						    updated_at = ?
						WHERE ticket_id = ?
					`, now, cand.TicketID); err != nil {
						return err
					}
					skippedAny = true
					continue
				}

				cand.State = model.WakeStateLeased
				cand.LeaseOwner = leaseOwner
				cand.LeaseUntilMs = leaseUntil
				cand.LeaseSeq++
				cand.Attempts++
				cand.UpdatedAt = now
				if _, err := tx.ExecContext(ctx, `
					UPDATE wake_tickets
					SET state = 'leased',
					    lease_owner = ?,
					    lease_until_ms = ?,
					    lease_seq = ?,
					    attempts = ?,
					    updated_at = ?
					WHERE ticket_id = ?
				`, cand.LeaseOwner, cand.LeaseUntilMs, cand.LeaseSeq, cand.Attempts, cand.UpdatedAt, cand.TicketID); err != nil {
					return err
				}
				claimed = append(claimed, cand)
			}

			// Re-run loop only if we skipped a consumed head ticket and can inspect newly exposed heads.
			if !skippedAny {
				break
			}
			skippedAnyInTx = true
		}
		if len(claimed) > 0 || skippedAnyInTx {
			return s.bumpBusSeqTx(ctx, tx)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if claimed == nil {
		claimed = []model.WakeTicket{}
	}
	return claimed, nil
}

func getLeasedWakeTicketTx(ctx context.Context, tx *sql.Tx, ticketID, owner string, leaseSeq int64) (model.WakeTicket, error) {
	t, found, err := getWakeTicketTx(ctx, tx, ticketID)
	if err != nil {
		return model.WakeTicket{}, err
	}
	if !found {
		return model.WakeTicket{}, fmt.Errorf("%w: wake ticket %q", ErrNotFound, ticketID)
	}
	if t.State != model.WakeStateLeased {
		return model.WakeTicket{}, fmt.Errorf("%w: wake ticket %q is in state %q, expected leased", ErrConflict, ticketID, t.State)
	}
	if t.LeaseSeq != leaseSeq {
		return model.WakeTicket{}, fmt.Errorf("%w: wake ticket %q lease_seq mismatch (got %d, current %d)", ErrConflict, ticketID, leaseSeq, t.LeaseSeq)
	}
	if t.LeaseOwner != "" && owner != t.LeaseOwner {
		return model.WakeTicket{}, fmt.Errorf("%w: wake ticket %q leased by %q, not %q", ErrConflict, ticketID, t.LeaseOwner, owner)
	}
	return t, nil
}

// InspectWakeTicket performs a strictly read-only inspection of a leased wake ticket,
// validating state='leased', lease_seq equality, and lease_owner match, and returning
// ONLY the ticket's still-unread direct messages (msg_ids_json) and still-unconsumed
// active subscription feed items (feed_seqs_json with item_seq > cursor_seq).
func (s *Store) InspectWakeTicket(ctx context.Context, req model.InspectWakeRequest) (model.InspectWakeResponse, error) {
	ticketID := strings.TrimSpace(req.TicketID)
	if ticketID == "" {
		return model.InspectWakeResponse{}, fmt.Errorf("%w: ticket_id is required", ErrInvalidInput)
	}
	if req.LeaseSeq <= 0 {
		return model.InspectWakeResponse{}, fmt.Errorf("%w: lease_seq must be > 0", ErrInvalidInput)
	}
	owner := strings.TrimSpace(req.LeaseOwner)

	resp := model.InspectWakeResponse{
		Messages:  []model.DirectMessage{},
		FeedItems: []model.FeedItem{},
	}

	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		t, err := getLeasedWakeTicketTx(ctx, tx, ticketID, owner, req.LeaseSeq)
		if err != nil {
			return err
		}
		resp.Ticket = t

		if len(t.MsgIDs) > 0 {
			placeholders, args := inClauseArgs(t.MsgIDs)
			queryArgs := append([]any{t.MailboxID}, args...)
			rows, err := tx.QueryContext(ctx, `
				SELECT msg_seq, msg_id, to_mailbox_id, from_mailbox_id, reply_to_msg_id,
				       priority, body, meta_json, idempotency_key, state,
				       notified_count, last_notified_at, created_at, read_at
				FROM direct_messages
				WHERE to_mailbox_id = ? AND state = 'unread' AND msg_id IN (`+placeholders+`)
				ORDER BY msg_seq ASC
			`, queryArgs...)
			if err != nil {
				return err
			}
			for rows.Next() {
				m, err := scanDirectMessage(rows)
				if err != nil {
					rows.Close()
					return err
				}
				resp.Messages = append(resp.Messages, m)
			}
			if err := rows.Err(); err != nil {
				rows.Close()
				return err
			}
			rows.Close()
		}

		if len(t.FeedSeqs) > 0 {
			placeholders, args := int64InClauseArgs(t.FeedSeqs)
			queryArgs := append([]any{t.MailboxID}, args...)
			rows, err := tx.QueryContext(ctx, `
				SELECT f.item_seq, f.item_id, f.topic_id, f.dedup_key, f.title, f.summary,
				       f.url, f.severity, f.payload_json, f.published_at, f.created_at
				FROM feed_items f
				JOIN subscriptions s ON s.topic_id = f.topic_id
				WHERE s.mailbox_id = ?
				  AND s.active = 1
				  AND f.item_seq IN (`+placeholders+`)
				  AND f.item_seq > s.cursor_seq
				  AND NOT EXISTS (
				      SELECT 1 FROM subscription_consumed_items c
				      WHERE c.mailbox_id = s.mailbox_id AND c.topic_id = f.topic_id AND c.item_seq = f.item_seq
				  )
				ORDER BY f.item_seq ASC
			`, queryArgs...)
			if err != nil {
				return err
			}
			for rows.Next() {
				it, err := scanFeedItem(rows)
				if err != nil {
					rows.Close()
					return err
				}
				resp.FeedItems = append(resp.FeedItems, it)
			}
			if err := rows.Err(); err != nil {
				rows.Close()
				return err
			}
			rows.Close()
		}

		return nil
	})
	if err != nil {
		return model.InspectWakeResponse{}, err
	}
	return resp, nil
}

// AckWakeTicket marks a leased wake ticket as acked after verifying state='leased',
// lease_seq equality (ABA guard), and lease_owner match.
// When ConsumeItems (or ConsumedMsgIDs / ConsumedFeedSeqs) is set, atomically marks ONLY
// the referenced ticket direct messages read and advances subscription cursor_seq to
// MAX(cursor_seq, ticket_feed_seq) inside the same write transaction.
func (s *Store) AckWakeTicket(ctx context.Context, req model.AckWakeRequest) (model.WakeTicket, error) {
	ticketID := strings.TrimSpace(req.TicketID)
	if ticketID == "" {
		return model.WakeTicket{}, fmt.Errorf("%w: ticket_id is required", ErrInvalidInput)
	}
	if req.LeaseSeq <= 0 {
		return model.WakeTicket{}, fmt.Errorf("%w: lease_seq must be > 0", ErrInvalidInput)
	}
	owner := strings.TrimSpace(req.LeaseOwner)

	var ticket model.WakeTicket
	var notifyHostID string
	now := s.nowMs()

	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		t, err := getLeasedWakeTicketTx(ctx, tx, ticketID, owner, req.LeaseSeq)
		if err != nil {
			return err
		}

		var msgIDsToConsume []string
		if len(req.ConsumedMsgIDs) > 0 {
			msgIDsToConsume = intersectStrings(t.MsgIDs, req.ConsumedMsgIDs)
		} else if req.ConsumeItems {
			msgIDsToConsume = t.MsgIDs
		}

		var feedSeqsToConsume []int64
		if len(req.ConsumedFeedSeqs) > 0 {
			feedSeqsToConsume = intersectInt64s(t.FeedSeqs, req.ConsumedFeedSeqs)
		} else if req.ConsumeItems {
			feedSeqsToConsume = t.FeedSeqs
		}

		consumedAny := false
		if len(msgIDsToConsume) > 0 {
			placeholders, args := inClauseArgs(msgIDsToConsume)
			updateArgs := append([]any{now, t.MailboxID}, args...)
			res, err := tx.ExecContext(ctx, `
				UPDATE direct_messages
				SET state = 'read', read_at = ?
				WHERE to_mailbox_id = ? AND state = 'unread' AND msg_id IN (`+placeholders+`)
			`, updateArgs...)
			if err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n > 0 {
				consumedAny = true
			}
		}

		if len(feedSeqsToConsume) > 0 {
			placeholders, args := int64InClauseArgs(feedSeqsToConsume)
			queryArgs := append([]any{t.MailboxID}, args...)
			rows, err := tx.QueryContext(ctx, `
				SELECT f.topic_id, f.item_seq
				FROM feed_items f
				JOIN subscriptions s ON s.topic_id = f.topic_id
				WHERE s.mailbox_id = ?
				  AND s.active = 1
				  AND f.item_seq IN (`+placeholders+`)
				  AND f.item_seq > s.cursor_seq
			`, queryArgs...)
			if err != nil {
				return err
			}
			type topicSeq struct {
				topicID string
				seq     int64
			}
			var toConsume []topicSeq
			affectedTopics := make(map[string]struct{})
			for rows.Next() {
				var ts topicSeq
				if err := rows.Scan(&ts.topicID, &ts.seq); err != nil {
					rows.Close()
					return err
				}
				toConsume = append(toConsume, ts)
				affectedTopics[ts.topicID] = struct{}{}
			}
			if err := rows.Err(); err != nil {
				rows.Close()
				return err
			}
			rows.Close()

			for _, ts := range toConsume {
				res, err := tx.ExecContext(ctx, `
					INSERT OR IGNORE INTO subscription_consumed_items (mailbox_id, topic_id, item_seq)
					VALUES (?, ?, ?)
				`, t.MailboxID, ts.topicID, ts.seq)
				if err != nil {
					return err
				}
				if n, _ := res.RowsAffected(); n > 0 {
					consumedAny = true
				}
			}
			for topicID := range affectedTopics {
				if err := advanceSubscriptionCursorTx(ctx, tx, t.MailboxID, topicID, now); err != nil {
					return err
				}
			}
		}

		t.State = model.WakeStateAcked
		t.UpdatedAt = now
		if _, err := tx.ExecContext(ctx, `
			UPDATE wake_tickets
			SET state = 'acked', updated_at = ?
			WHERE ticket_id = ? AND state = 'leased' AND lease_seq = ?
		`, now, ticketID, req.LeaseSeq); err != nil {
			return err
		}

		if consumedAny {
			if _, _, err := skipConsumedPendingTicketsTx(ctx, tx, t.MailboxID, now); err != nil {
				return err
			}
		}

		if req.RequeueRemaining {
			var remMsgIDs []string
			var remFeedSeqs []int64
			hasUrgent := false
			lastFrom, lastBody := "", ""

			if len(t.MsgIDs) > 0 {
				placeholders, args := inClauseArgs(t.MsgIDs)
				qArgs := append([]any{t.MailboxID}, args...)
				rows, rErr := tx.QueryContext(ctx, `
					SELECT msg_id, priority, from_mailbox_id, body, meta_json
					FROM direct_messages
					WHERE to_mailbox_id = ? AND state = 'unread' AND msg_id IN (`+placeholders+`)
					ORDER BY msg_seq ASC
				`, qArgs...)
				if rErr != nil {
					return rErr
				}
				for rows.Next() {
					var mid, prio, from, body, metaJSON string
					if err := rows.Scan(&mid, &prio, &from, &body, &metaJSON); err != nil {
						rows.Close()
						return err
					}
					if isNoWakeMeta(metaJSON) {
						continue
					}
					remMsgIDs = append(remMsgIDs, mid)
					if prio == model.PriorityUrgent {
						hasUrgent = true
					}
					lastFrom = from
					lastBody = body
				}
				if err := rows.Err(); err != nil {
					rows.Close()
					return err
				}
				rows.Close()
			}

			var lastFeedTopic, lastFeedLabel string
			if len(t.FeedSeqs) > 0 {
				placeholders, args := int64InClauseArgs(t.FeedSeqs)
				qArgs := append([]any{t.MailboxID}, args...)
				rows, rErr := tx.QueryContext(ctx, `
					SELECT f.item_seq, f.severity, f.topic_id, f.title, f.summary
					FROM feed_items f
					JOIN subscriptions s ON s.topic_id = f.topic_id
					WHERE s.mailbox_id = ?
					  AND s.active = 1
					  AND f.item_seq IN (`+placeholders+`)
					  AND f.item_seq > s.cursor_seq
					  AND NOT EXISTS (
					      SELECT 1 FROM subscription_consumed_items c
					      WHERE c.mailbox_id = s.mailbox_id AND c.topic_id = f.topic_id AND c.item_seq = f.item_seq
					  )
					ORDER BY f.item_seq ASC
				`, qArgs...)
				if rErr != nil {
					return rErr
				}
				for rows.Next() {
					var seq int64
					var sev, topicID, title, summary string
					if err := rows.Scan(&seq, &sev, &topicID, &title, &summary); err != nil {
						rows.Close()
						return err
					}
					remFeedSeqs = append(remFeedSeqs, seq)
					if sev == model.SeverityUrgent {
						hasUrgent = true
					}
					lastFeedTopic = topicID
					lastFeedLabel = title
					if lastFeedLabel == "" {
						lastFeedLabel = summary
					}
				}
				if err := rows.Err(); err != nil {
					rows.Close()
					return err
				}
				rows.Close()
			}

			if len(remMsgIDs) > 0 || len(remFeedSeqs) > 0 {
				mb, mbFound, mErr := getMailboxTx(ctx, tx, t.MailboxID)
				if mErr != nil {
					return mErr
				}
				if mbFound && mb.Lifecycle == model.LifecycleActive && mb.WakePolicy != model.WakePolicyPassive {
					remPrio := model.PriorityNormal
					if hasUrgent {
						remPrio = model.PriorityUrgent
					}
					summary := t.Summary
					if len(remMsgIDs) > 0 {
						summary = formatDirectWakeSummary(len(remMsgIDs), lastFrom, lastBody)
					} else if lastFeedTopic != "" {
						summary = fmt.Sprintf("feed_alert [%s]: %s", lastFeedTopic, truncatePreview(lastFeedLabel, 96))
					}
					if _, uErr := upsertPendingWakeTicketTx(ctx, tx, wakeUpsertParams{
						Mailbox:     mb,
						Reason:      t.Reason,
						Priority:    remPrio,
						Summary:     summary,
						AddMsgIDs:   remMsgIDs,
						AddFeedSeqs: remFeedSeqs,
						Immediate:   true,
						Now:         now,
					}); uErr != nil {
						return uErr
					}
				}
			}
		}

		notifyHostID, err = nextPendingHeadHostTx(ctx, tx, t.MailboxID)
		if err != nil {
			return err
		}

		ticket = t
		return s.bumpBusSeqTx(ctx, tx)
	})
	if err != nil {
		return model.WakeTicket{}, err
	}
	if notifyHostID != "" {
		s.wakeSignals.Notify(notifyHostID)
	}
	return ticket, nil
}

// NackWakeTicket releases a leased wake ticket after verifying state='leased',
// lease_seq equality, and lease_owner match. If all items referenced by the ticket
// have already been consumed, atomically marks the ticket skipped (all_items_consumed)
// instead of returning it to pending; otherwise applies exponential backoff
// (1s -> 2s -> ... <= 60s) or caller's retry_after_ms floor.
func (s *Store) NackWakeTicket(ctx context.Context, req model.NackWakeRequest) (model.WakeTicket, error) {
	ticketID := strings.TrimSpace(req.TicketID)
	if ticketID == "" {
		return model.WakeTicket{}, fmt.Errorf("%w: ticket_id is required", ErrInvalidInput)
	}
	if req.LeaseSeq <= 0 {
		return model.WakeTicket{}, fmt.Errorf("%w: lease_seq must be > 0", ErrInvalidInput)
	}
	owner := strings.TrimSpace(req.LeaseOwner)

	var ticket model.WakeTicket
	var notifyHostID string
	now := s.nowMs()

	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		t, err := getLeasedWakeTicketTx(ctx, tx, ticketID, owner, req.LeaseSeq)
		if err != nil {
			return err
		}

		consumed, err := isTicketConsumedTx(ctx, tx, t)
		if err != nil {
			return err
		}
		if consumed {
			t.State = model.WakeStateSkipped
			t.LeaseOwner = ""
			t.LeaseUntilMs = 0
			t.LastError = "all_items_consumed"
			t.UpdatedAt = now
			if _, err := tx.ExecContext(ctx, `
				UPDATE wake_tickets
				SET state = 'skipped',
				    lease_owner = '',
				    lease_until_ms = 0,
				    last_error = 'all_items_consumed',
				    updated_at = ?
				WHERE ticket_id = ? AND state = 'leased' AND lease_seq = ?
			`, now, ticketID, req.LeaseSeq); err != nil {
				return err
			}
			notifyHostID, err = nextPendingHeadHostTx(ctx, tx, t.MailboxID)
			if err != nil {
				return err
			}
			ticket = t
			return s.bumpBusSeqTx(ctx, tx)
		}

		// Defer-only release (e.g. target mailbox has an active attempt or awaits human verification):
		// roll back the claim attempt increment, return to pending with retry_after_ms delay, and NEVER dead-letter.
		if req.DeferOnly {
			delayMs := req.RetryAfterMs
			if delayMs <= 0 {
				delayMs = 3000
			}
			if delayMs > model.MaxBackoffMs {
				delayMs = model.MaxBackoffMs
			}
			if t.Attempts > 0 {
				t.Attempts--
			}
			t.State = model.WakeStatePending
			t.LeaseOwner = ""
			t.LeaseUntilMs = 0
			t.AvailableAtMs = now + delayMs
			t.LastError = strings.TrimSpace(req.Error)
			t.UpdatedAt = now
			if _, err := tx.ExecContext(ctx, `
				UPDATE wake_tickets
				SET state = 'pending',
				    lease_owner = '',
				    lease_until_ms = 0,
				    attempts = ?,
				    available_at_ms = ?,
				    last_error = ?,
				    updated_at = ?
				WHERE ticket_id = ? AND state = 'leased' AND lease_seq = ?
			`, t.Attempts, t.AvailableAtMs, t.LastError, t.UpdatedAt, ticketID, req.LeaseSeq); err != nil {
				return err
			}
			ticket = t
			notifyHostID = t.HostID
			return s.bumpBusSeqTx(ctx, tx)
		}

		// Dead-letter isolation: once attempts reaches MaxWakeAttempts (5), mark the ticket
		// permanently 'failed' so poison pills never block this mailbox's subsequent tickets.
		if t.Attempts >= model.MaxWakeAttempts {
			t.State = model.WakeStateFailed
			t.LeaseOwner = ""
			t.LeaseUntilMs = 0
			t.LastError = strings.TrimSpace(req.Error)
			if t.LastError == "" {
				t.LastError = "max_attempts_exceeded"
			}
			t.UpdatedAt = now
			if _, err := tx.ExecContext(ctx, `
				UPDATE wake_tickets
				SET state = 'failed',
				    lease_owner = '',
				    lease_until_ms = 0,
				    last_error = ?,
				    updated_at = ?
				WHERE ticket_id = ? AND state = 'leased' AND lease_seq = ?
			`, t.LastError, t.UpdatedAt, ticketID, req.LeaseSeq); err != nil {
				return err
			}
			notifyHostID, err = nextPendingHeadHostTx(ctx, tx, t.MailboxID)
			if err != nil {
				return err
			}
			ticket = t
			return s.bumpBusSeqTx(ctx, tx)
		}

		delayMs := ComputeNackBackoffMs(t.Attempts, req.RetryAfterMs)
		t.State = model.WakeStatePending
		t.LeaseOwner = ""
		t.LeaseUntilMs = 0
		t.AvailableAtMs = now + delayMs
		t.LastError = strings.TrimSpace(req.Error)
		t.UpdatedAt = now

		if _, err := tx.ExecContext(ctx, `
			UPDATE wake_tickets
			SET state = 'pending',
			    lease_owner = '',
			    lease_until_ms = 0,
			    available_at_ms = ?,
			    last_error = ?,
			    updated_at = ?
			WHERE ticket_id = ? AND state = 'leased' AND lease_seq = ?
		`, t.AvailableAtMs, t.LastError, t.UpdatedAt, ticketID, req.LeaseSeq); err != nil {
			return err
		}

		ticket = t
		notifyHostID = t.HostID
		return s.bumpBusSeqTx(ctx, tx)
	})
	if err != nil {
		return model.WakeTicket{}, err
	}
	if notifyHostID != "" {
		s.wakeSignals.Notify(notifyHostID)
	}
	return ticket, nil
}

// ComputeNackBackoffMs calculates 1s -> 2s -> 4s ... <= 60s exponential backoff,
// respecting an optional caller-supplied minimum retry_after_ms.
func ComputeNackBackoffMs(attempts int, minRetryAfterMs int64) int64 {
	shift := attempts - 1
	if shift < 0 {
		shift = 0
	}
	if shift > 6 {
		shift = 6
	}
	backoff := int64(1000) << uint(shift)
	if backoff > model.MaxBackoffMs {
		backoff = model.MaxBackoffMs
	}
	if minRetryAfterMs > backoff {
		return minRetryAfterMs
	}
	return backoff
}

// EarliestPendingWakeAt returns the earliest timestamp (Unix ms) at which ANY mailbox's
// global head-of-line ticket belonging to hostID will become claimable.
func (s *Store) EarliestPendingWakeAt(ctx context.Context, hostID string) (int64, bool, error) {
	var earliest sql.NullInt64
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `
			SELECT MIN(
				CASE
					WHEN w.state = 'pending' THEN w.available_at_ms
					ELSE CASE WHEN w.lease_until_ms > w.available_at_ms THEN w.lease_until_ms ELSE w.available_at_ms END
				END
			)
			FROM wake_tickets w
			JOIN mailboxes m ON m.mailbox_id = w.mailbox_id
			WHERE w.host_id = ?
			  AND m.lifecycle = 'active'
			  AND m.presence != 'running'
			  AND w.ticket_seq = (
				SELECT MIN(h.ticket_seq)
				FROM wake_tickets h
				WHERE h.mailbox_id = w.mailbox_id
				  AND h.state IN ('pending', 'leased')
			  )
		`, hostID).Scan(&earliest)
	})
	if err != nil {
		return 0, false, err
	}
	if !earliest.Valid {
		return 0, false, nil
	}
	return earliest.Int64, true, nil
}

const wakeTicketSelect = `
	SELECT ticket_seq, ticket_id, host_id, mailbox_id, reason, priority, summary,
	       msg_ids_json, feed_seqs_json, state, lease_owner, lease_until_ms, lease_seq,
	       attempts, available_at_ms, last_error, created_at, updated_at
	FROM wake_tickets`

// WakeBackplane samples each state independently from the snapshot used for totals.
func (s *Store) WakeBackplane(ctx context.Context, hostID string, limit int, includeSettled bool) (model.WakeBackplaneResponse, error) {
	hostID = strings.TrimSpace(hostID)
	if hostID == "" {
		return model.WakeBackplaneResponse{}, fmt.Errorf("%w: host_id is required", ErrInvalidInput)
	}
	out := model.WakeBackplaneResponse{Tickets: []model.WakeTicket{}}
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		if err := tx.QueryRowContext(ctx, `
			SELECT COUNT(*) FILTER (WHERE state = 'pending'),
			       COUNT(*) FILTER (WHERE state = 'leased'),
			       COUNT(*) FILTER (WHERE state = 'failed')
			FROM wake_tickets WHERE host_id = ? AND state IN ('pending','leased','failed')`,
			hostID).Scan(&out.Counts.Pending, &out.Counts.Leased, &out.Counts.Failed); err != nil {
			return err
		}
		groups := []string{
			"state = 'pending' ORDER BY ticket_seq ASC",
			"state = 'leased' ORDER BY ticket_seq ASC",
			"state = 'failed' ORDER BY updated_at DESC, ticket_seq DESC",
		}
		if includeSettled {
			groups = append(groups, "state IN ('acked','skipped') ORDER BY updated_at DESC, ticket_seq DESC")
		}
		for _, group := range groups {
			page, err := queryWakeTicketsTx(ctx, tx, " WHERE host_id = ? AND "+group+" LIMIT ?", hostID, limit)
			if err != nil {
				return err
			}
			out.Tickets = append(out.Tickets, page...)
		}
		return nil
	})
	return out, err
}

func parseWakeStateFilter(state string) []string {
	raw := strings.TrimSpace(state)
	if raw == "" || strings.EqualFold(raw, "all") {
		return nil
	}
	seen := make(map[string]struct{}, 4)
	var out []string
	add := func(s string) {
		if s == "" {
			return
		}
		if _, dup := seen[s]; dup {
			return
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	for _, part := range strings.Split(raw, ",") {
		tok := strings.ToLower(strings.TrimSpace(part))
		switch tok {
		case "":
			continue
		case "all":
			return nil
		case "active":
			add(model.WakeStatePending)
			add(model.WakeStateLeased)
		default:
			add(tok)
		}
	}
	return out
}

// ListWakeTickets lists wake tickets filtered by optional host_id, mailbox_id, and state
// (supporting comma-separated states such as "pending,leased,failed" and the "active" alias).
func (s *Store) ListWakeTickets(ctx context.Context, hostID, mailboxID, state string, limit int) ([]model.WakeTicket, error) {
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	states := parseWakeStateFilter(state)
	var out []model.WakeTicket
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		var conds []string
		var args []any
		if strings.TrimSpace(hostID) != "" {
			conds = append(conds, "host_id = ?")
			args = append(args, strings.TrimSpace(hostID))
		}
		if strings.TrimSpace(mailboxID) != "" {
			conds = append(conds, "mailbox_id = ?")
			args = append(args, strings.TrimSpace(mailboxID))
		}
		if len(states) == 1 {
			conds = append(conds, "state = ?")
			args = append(args, states[0])
		} else if len(states) > 1 {
			placeholders, sArgs := inClauseArgs(states)
			conds = append(conds, "state IN ("+placeholders+")")
			args = append(args, sArgs...)
		}
		q := ""
		if len(conds) > 0 {
			q += " WHERE " + strings.Join(conds, " AND ")
		}
		if len(states) > 0 {
			// Prioritize active (pending/leased) tickets in FIFO order, then newest failed/settled tickets
			// so active or recent failed tickets are never hidden behind historical rows.
			q += " ORDER BY CASE WHEN state IN ('pending','leased') THEN 0 ELSE 1 END ASC, CASE WHEN state IN ('pending','leased') THEN ticket_seq ELSE -ticket_seq END ASC LIMIT ?"
		} else {
			q += " ORDER BY ticket_seq ASC LIMIT ?"
		}
		args = append(args, limit)
		var err error
		out, err = queryWakeTicketsTx(ctx, tx, q, args...)
		return err
	})
	return out, err
}

func queryWakeTicketsTx(ctx context.Context, tx *sql.Tx, clause string, args ...any) ([]model.WakeTicket, error) {
	rows, err := tx.QueryContext(ctx, wakeTicketSelect+clause, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []model.WakeTicket{}
	for rows.Next() {
		t, err := scanWakeTicket(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

func getWakeTicketTx(ctx context.Context, tx *sql.Tx, ticketID string) (model.WakeTicket, bool, error) {
	row := tx.QueryRowContext(ctx, wakeTicketSelect+" WHERE ticket_id = ?", ticketID)
	t, err := scanWakeTicket(row)
	if errors.Is(err, sql.ErrNoRows) {
		return model.WakeTicket{}, false, nil
	}
	if err != nil {
		return model.WakeTicket{}, false, err
	}
	return t, true, nil
}

func scanWakeTicket(s rowScanner) (model.WakeTicket, error) {
	var t model.WakeTicket
	var msgJSON, feedJSON string
	if err := s.Scan(
		&t.TicketSeq, &t.TicketID, &t.HostID, &t.MailboxID, &t.Reason, &t.Priority, &t.Summary,
		&msgJSON, &feedJSON, &t.State, &t.LeaseOwner, &t.LeaseUntilMs, &t.LeaseSeq,
		&t.Attempts, &t.AvailableAtMs, &t.LastError, &t.CreatedAt, &t.UpdatedAt,
	); err != nil {
		return model.WakeTicket{}, err
	}
	_ = json.Unmarshal([]byte(msgJSON), &t.MsgIDs)
	_ = json.Unmarshal([]byte(feedJSON), &t.FeedSeqs)
	if t.MsgIDs == nil {
		t.MsgIDs = []string{}
	}
	if t.FeedSeqs == nil {
		t.FeedSeqs = []int64{}
	}
	return t, nil
}

func mergeUniqueStrings(base, add []string) []string {
	seen := make(map[string]struct{}, len(base)+len(add))
	out := make([]string, 0, len(base)+len(add))
	for _, s := range base {
		if s == "" {
			continue
		}
		if _, ok := seen[s]; !ok {
			seen[s] = struct{}{}
			out = append(out, s)
		}
	}
	for _, s := range add {
		if s == "" {
			continue
		}
		if _, ok := seen[s]; !ok {
			seen[s] = struct{}{}
			out = append(out, s)
		}
	}
	return out
}

func mergeUniqueInt64s(base, add []int64) []int64 {
	seen := make(map[int64]struct{}, len(base)+len(add))
	out := make([]int64, 0, len(base)+len(add))
	for _, v := range base {
		if _, ok := seen[v]; !ok {
			seen[v] = struct{}{}
			out = append(out, v)
		}
	}
	for _, v := range add {
		if _, ok := seen[v]; !ok {
			seen[v] = struct{}{}
			out = append(out, v)
		}
	}
	return out
}

func int64InClauseArgs(vals []int64) (string, []any) {
	placeholders := make([]string, len(vals))
	args := make([]any, len(vals))
	for i, v := range vals {
		placeholders[i] = "?"
		args[i] = v
	}
	return strings.Join(placeholders, ","), args
}

func intersectStrings(allowed, requested []string) []string {
	allowSet := make(map[string]struct{}, len(allowed))
	for _, s := range allowed {
		if s != "" {
			allowSet[s] = struct{}{}
		}
	}
	seen := make(map[string]struct{}, len(requested))
	out := make([]string, 0, len(requested))
	for _, s := range requested {
		if _, ok := allowSet[s]; !ok {
			continue
		}
		if _, dup := seen[s]; dup {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	return out
}

func intersectInt64s(allowed, requested []int64) []int64 {
	allowSet := make(map[int64]struct{}, len(allowed))
	for _, v := range allowed {
		allowSet[v] = struct{}{}
	}
	seen := make(map[int64]struct{}, len(requested))
	out := make([]int64, 0, len(requested))
	for _, v := range requested {
		if _, ok := allowSet[v]; !ok {
			continue
		}
		if _, dup := seen[v]; dup {
			continue
		}
		seen[v] = struct{}{}
		out = append(out, v)
	}
	return out
}
