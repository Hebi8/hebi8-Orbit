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

// SendDirectMessage persists a direct message and, when the target mailbox is
// active, idle, and allowed by wake_policy, creates or coalesces a pending wake ticket
// (Invariant 2).
func (s *Store) SendDirectMessage(ctx context.Context, req model.SayRequest) (model.SayResponse, error) {
	toID := strings.TrimSpace(req.ToMailboxID)
	fromID := strings.TrimSpace(req.FromMailboxID)
	body := strings.TrimSpace(req.Body)
	if toID == "" {
		return model.SayResponse{}, fmt.Errorf("%w: to_mailbox_id is required", ErrInvalidInput)
	}
	if fromID == "" {
		return model.SayResponse{}, fmt.Errorf("%w: from_mailbox_id is required", ErrInvalidInput)
	}
	if body == "" {
		return model.SayResponse{}, fmt.Errorf("%w: body is required", ErrInvalidInput)
	}
	prio := strings.TrimSpace(req.Priority)
	if prio == "" {
		prio = model.PriorityNormal
	}
	if !model.ValidPriority(prio) {
		return model.SayResponse{}, fmt.Errorf("%w: invalid priority %q", ErrInvalidInput, prio)
	}

	req.ToMailboxID = toID
	req.FromMailboxID = fromID
	req.Priority = prio
	req.Body = body
	req.ReplyToMsgID = strings.TrimSpace(req.ReplyToMsgID)
	req.IdempotencyKey = strings.TrimSpace(req.IdempotencyKey)

	var resp model.SayResponse
	var notifyHostID string
	now := s.nowMs()

	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		var err error
		resp, notifyHostID, err = sendDirectMessageTx(ctx, tx, req, model.WakeReasonDirectMessage, false, now)
		if err != nil {
			return err
		}
		if !resp.Deduplicated {
			return s.bumpBusSeqTx(ctx, tx)
		}
		return nil
	})
	if err != nil {
		return model.SayResponse{}, err
	}
	if notifyHostID != "" {
		s.wakeSignals.Notify(notifyHostID)
	}
	return resp, nil
}

// sendDirectMessageTx inserts a direct message and optionally creates/coalesces a wake ticket
// inside an existing BEGIN IMMEDIATE transaction.
func sendDirectMessageTx(
	ctx context.Context,
	tx *sql.Tx,
	req model.SayRequest,
	wakeReason string,
	immediateWake bool,
	now int64,
) (model.SayResponse, string, error) {
	// Idempotency lookup before insert.
	if req.IdempotencyKey != "" {
		existing, found, err := getDirectMessageByIdempotencyTx(ctx, tx, req.ToMailboxID, req.IdempotencyKey)
		if err != nil {
			return model.SayResponse{}, "", err
		}
		if found {
			return model.SayResponse{
				Message:      existing,
				Deduplicated: true,
			}, "", nil
		}
	}

	mb, err := ensureMailboxTx(ctx, tx, req.ToMailboxID, now)
	if err != nil {
		return model.SayResponse{}, "", err
	}

	msgID := newULID()
	metaStr := model.NormalizeJSONObject(req.Meta)
	noWake := req.NoWake || isNoWakeMeta(metaStr)
	if noWake {
		metaStr = ensureNoWakeMeta(metaStr)
	}
	var idemArg any
	if req.IdempotencyKey != "" {
		idemArg = req.IdempotencyKey
	}

	res, err := tx.ExecContext(ctx, `
		INSERT INTO direct_messages (
			msg_id, to_mailbox_id, from_mailbox_id, reply_to_msg_id,
			priority, body, meta_json, idempotency_key,
			state, notified_count, last_notified_at, created_at, read_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, 'unread', 0, 0, ?, NULL)
	`, msgID, req.ToMailboxID, req.FromMailboxID, req.ReplyToMsgID,
		req.Priority, req.Body, metaStr, idemArg, now)
	if err != nil {
		return model.SayResponse{}, "", err
	}
	seq, err := res.LastInsertId()
	if err != nil {
		return model.SayResponse{}, "", err
	}

	msg := model.DirectMessage{
		MsgSeq:         seq,
		MsgID:          msgID,
		ToMailboxID:    req.ToMailboxID,
		FromMailboxID:  req.FromMailboxID,
		ReplyToMsgID:   req.ReplyToMsgID,
		Priority:       req.Priority,
		Body:           req.Body,
		Meta:           json.RawMessage(metaStr),
		IdempotencyKey: req.IdempotencyKey,
		State:          model.MessageStateUnread,
		CreatedAt:      now,
	}

	var wakeTicketID string
	var notifyHostID string

	// Only create wake ticket when mailbox is active, idle, wake_policy allows, and message is not silent (no_wake).
	if !noWake && mb.Lifecycle == model.LifecycleActive && mb.Presence == model.PresenceIdle {
		allowed := mb.WakePolicy == model.WakePolicyAuto ||
			(mb.WakePolicy == model.WakePolicyUrgentOnly && req.Priority == model.PriorityUrgent)
		if allowed {
			ticket, err := upsertPendingWakeTicketTx(ctx, tx, wakeUpsertParams{
				Mailbox:   mb,
				Reason:    wakeReason,
				Priority:  req.Priority,
				Summary:   formatDirectWakeSummary(1, req.FromMailboxID, formatHookPreviewForMessage(msgID, req.Body, metaStr, req.IdempotencyKey)),
				AddMsgIDs: []string{msgID},
				Immediate: immediateWake || req.Priority == model.PriorityUrgent,
				Now:       now,
			})
			if err != nil {
				return model.SayResponse{}, "", err
			}
			if ticket != nil {
				wakeTicketID = ticket.TicketID
				notifyHostID = mb.HostID
			}
		}
	}

	return model.SayResponse{
		Message:      msg,
		Deduplicated: false,
		WakeTicketID: wakeTicketID,
	}, notifyHostID, nil
}

const (
	// MaxPagePayloadBytes bounds a single ReadDirectMessages / PullNews page so
	// large batches never exceed client response caps and only returned items are consumed.
	MaxPagePayloadBytes = 2 << 20 // 2 MiB
)

func estimateDirectMessageBytes(m model.DirectMessage) int {
	if raw, err := json.Marshal(m); err == nil {
		return len(raw) + 64
	}
	return len(m.MsgID) + len(m.ToMailboxID) + len(m.FromMailboxID) + len(m.ReplyToMsgID) +
		len(m.Body)*6 + len(m.Meta) + len(m.IdempotencyKey) + 256
}

// ReadDirectMessages reads direct messages for mailbox_id subject to both limit and
// MaxPagePayloadBytes. A delegated read prioritizes user follow-ups and holds
// their mirrors for the delivery receipt. Otherwise it only marks returned
// unread messages read and skips pending wake tickets whose direct + feed payloads
// are now completely consumed. When req.Peek is true, executes read-only on the RO pool
// without mutating message states or wake tickets.
func (s *Store) ReadDirectMessages(ctx context.Context, req model.ReadMessagesRequest) (model.ReadMessagesResponse, error) {
	mailboxID := strings.TrimSpace(req.MailboxID)
	if mailboxID == "" {
		return model.ReadMessagesResponse{}, fmt.Errorf("%w: mailbox_id is required", ErrInvalidInput)
	}
	limit := req.Limit
	if limit <= 0 {
		limit = 20
	}
	if limit > 100 {
		limit = 100
	}

	msgID := strings.TrimSpace(req.MsgID)
	queryPage := func(tx *sql.Tx) ([]model.DirectMessage, error) {
		var rows *sql.Rows
		var err error
		if msgID != "" {
			rows, err = tx.QueryContext(ctx, `
				SELECT msg_seq, msg_id, to_mailbox_id, from_mailbox_id, reply_to_msg_id,
				       priority, body, meta_json, idempotency_key, state,
				       notified_count, last_notified_at, created_at, read_at
				FROM direct_messages
				WHERE to_mailbox_id = ? AND msg_id = ?
				LIMIT 1
			`, mailboxID, msgID)
		} else if req.IncludeRead {
			rows, err = tx.QueryContext(ctx, `
				SELECT msg_seq, msg_id, to_mailbox_id, from_mailbox_id, reply_to_msg_id,
				       priority, body, meta_json, idempotency_key, state,
				       notified_count, last_notified_at, created_at, read_at
				FROM direct_messages
				WHERE to_mailbox_id = ? AND state IN ('unread', 'read')
				ORDER BY msg_seq DESC
				LIMIT ?
			`, mailboxID, limit)
		} else if req.AfterSeq > 0 {
			rows, err = tx.QueryContext(ctx, `
				SELECT msg_seq, msg_id, to_mailbox_id, from_mailbox_id, reply_to_msg_id,
				       priority, body, meta_json, idempotency_key, state,
				       notified_count, last_notified_at, created_at, read_at
				FROM direct_messages
				WHERE to_mailbox_id = ? AND state = 'unread' AND msg_seq > ?
				ORDER BY msg_seq ASC
				LIMIT ?
			`, mailboxID, req.AfterSeq, limit)
		} else {
			rows, err = tx.QueryContext(ctx, `
				SELECT msg_seq, msg_id, to_mailbox_id, from_mailbox_id, reply_to_msg_id,
				       priority, body, meta_json, idempotency_key, state,
				       notified_count, last_notified_at, created_at, read_at
				FROM direct_messages
				WHERE to_mailbox_id = ? AND state = 'unread'
				ORDER BY CASE WHEN ? AND from_mailbox_id = 'user' AND priority = 'urgent' AND idempotency_key GLOB 'pending_input:*'
                                  AND json_extract(meta_json,'$.pending_input_id') IS NOT NULL
				              THEN 0 ELSE 1 END, msg_seq ASC
				LIMIT ?
			`, mailboxID, req.HoldPending, limit)
		}
		if err != nil {
			return nil, err
		}

		var msgs []model.DirectMessage
		totalBytes := 0
		for rows.Next() {
			m, err := scanDirectMessage(rows)
			if err != nil {
				rows.Close()
				return nil, err
			}
			est := estimateDirectMessageBytes(m)
			if len(msgs) > 0 && totalBytes+est > MaxPagePayloadBytes {
				break
			}
			totalBytes += est
			msgs = append(msgs, m)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()

		// For IncludeRead we selected newest N descending; reverse kept page to chronological order.
		if req.IncludeRead && len(msgs) > 1 {
			for i, j := 0, len(msgs)-1; i < j; i, j = i+1, j-1 {
				msgs[i], msgs[j] = msgs[j], msgs[i]
			}
		}
		if msgs == nil {
			msgs = []model.DirectMessage{}
		}
		return msgs, nil
	}

	var resp model.ReadMessagesResponse
	if req.Peek {
		err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
			msgs, err := queryPage(tx)
			if err != nil {
				return err
			}
			if err := tx.QueryRowContext(ctx, `
				SELECT COUNT(*) FROM direct_messages WHERE to_mailbox_id = ? AND state = 'unread'
			`, mailboxID).Scan(&resp.RemainingUnread); err != nil {
				return err
			}
			resp.Messages = msgs
			return nil
		})
		if err != nil {
			return model.ReadMessagesResponse{}, err
		}
		return resp, nil
	}

	var notifyHostID string
	now := s.nowMs()

	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		msgs, err := queryPage(tx)
		if err != nil {
			return err
		}

		// A pending follow-up is owned by Orbit's queue until the adapter has
		// written it to the conversation. Preserve its unread mirror for replay.
		var unreadIDs []string
		for i := range msgs {
			if req.HoldPending && strings.HasPrefix(msgs[i].IdempotencyKey, "pending_input:") {
				var meta struct {
					InputID string `json:"pending_input_id"`
				}
				if json.Unmarshal(msgs[i].Meta, &meta) == nil && meta.InputID != "" {
					continue
				}
			}
			if msgs[i].State == model.MessageStateUnread {
				unreadIDs = append(unreadIDs, msgs[i].MsgID)
				msgs[i].State = model.MessageStateRead
				readAt := now
				msgs[i].ReadAt = &readAt
			}
		}

		if len(unreadIDs) > 0 {
			placeholders, args := inClauseArgs(unreadIDs)
			updateArgs := append([]any{now}, args...)
			res, err := tx.ExecContext(ctx, `
				UPDATE direct_messages
				SET state = 'read', read_at = ?
				WHERE msg_id IN (`+placeholders+`) AND state = 'unread'
			`, updateArgs...)
			if err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n > 0 {
				resp.MarkedRead = int(n)
				resp.MarkedReadIDs = unreadIDs
			}

			// Unified consumed-ticket cleanup (Invariant 2 + mixed direct/feed support).
			skipped, nextHost, err := skipConsumedPendingTicketsTx(ctx, tx, mailboxID, now)
			if err != nil {
				return err
			}
			resp.SkippedTickets = skipped
			notifyHostID = nextHost
		}

		if err := tx.QueryRowContext(ctx, `
			SELECT COUNT(*) FROM direct_messages WHERE to_mailbox_id = ? AND state = 'unread'
		`, mailboxID).Scan(&resp.RemainingUnread); err != nil {
			return err
		}

		resp.Messages = msgs
		if len(msgs) > 0 {
			return s.bumpBusSeqTx(ctx, tx)
		}
		return nil
	})
	if err != nil {
		return model.ReadMessagesResponse{}, err
	}
	if notifyHostID != "" {
		s.wakeSignals.Notify(notifyHostID)
	}
	return resp, nil
}

// AckDirectMessages marks specific unread direct messages for mailbox_id as read,
// selected by msg_ids and/or idempotency_keys, and skips any pending wake tickets
// whose referenced items are now completely consumed.
func (s *Store) AckDirectMessages(ctx context.Context, req model.AckMessagesRequest) (model.AckMessagesResponse, error) {
	mailboxID := strings.TrimSpace(req.MailboxID)
	if mailboxID == "" {
		return model.AckMessagesResponse{}, fmt.Errorf("%w: mailbox_id is required", ErrInvalidInput)
	}
	msgIDs := make([]string, 0, len(req.MsgIDs))
	for _, id := range req.MsgIDs {
		if id = strings.TrimSpace(id); id != "" {
			msgIDs = append(msgIDs, id)
		}
	}
	idemKeys := make([]string, 0, len(req.IdempotencyKeys))
	for _, k := range req.IdempotencyKeys {
		if k = strings.TrimSpace(k); k != "" {
			idemKeys = append(idemKeys, k)
		}
	}
	if len(msgIDs) == 0 && len(idemKeys) == 0 {
		return model.AckMessagesResponse{}, nil
	}

	var resp model.AckMessagesResponse
	var notifyHostID string
	now := s.nowMs()

	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		var conds []string
		if req.SuppressWake {
			args := []any{mailboxID}
			if len(msgIDs) > 0 {
				ph, a := inClauseArgs(msgIDs)
				conds = append(conds, "msg_id IN ("+ph+")")
				args = append(args, a...)
			}
			if len(idemKeys) > 0 {
				ph, a := inClauseArgs(idemKeys)
				conds = append(conds, "idempotency_key IN ("+ph+")")
				args = append(args, a...)
			}
			rows, err := tx.QueryContext(ctx, `
				SELECT msg_id, meta_json
				FROM direct_messages
				WHERE to_mailbox_id = ? AND state = 'unread' AND (`+strings.Join(conds, " OR ")+`)
			`, args...)
			if err != nil {
				return err
			}
			type suppressTarget struct {
				msgID    string
				metaJSON string
			}
			var targets []suppressTarget
			for rows.Next() {
				var st suppressTarget
				if err := rows.Scan(&st.msgID, &st.metaJSON); err != nil {
					rows.Close()
					return err
				}
				if !isNoWakeMeta(st.metaJSON) {
					targets = append(targets, st)
				}
			}
			if err := rows.Err(); err != nil {
				rows.Close()
				return err
			}
			rows.Close()
			for _, st := range targets {
				updatedMeta := ensureNoWakeMeta(st.metaJSON)
				res, uErr := tx.ExecContext(ctx, `
					UPDATE direct_messages
					SET meta_json = ?
					WHERE to_mailbox_id = ? AND msg_id = ? AND state = 'unread'
				`, updatedMeta, mailboxID, st.msgID)
				if uErr != nil {
					return uErr
				}
				if n, _ := res.RowsAffected(); n > 0 {
					resp.Suppressed += int(n)
				}
			}
			if resp.Suppressed > 0 {
				return s.bumpBusSeqTx(ctx, tx)
			}
			return nil
		}

		args := []any{now, mailboxID}
		if len(msgIDs) > 0 {
			ph, a := inClauseArgs(msgIDs)
			conds = append(conds, "msg_id IN ("+ph+")")
			args = append(args, a...)
		}
		if len(idemKeys) > 0 {
			ph, a := inClauseArgs(idemKeys)
			conds = append(conds, "idempotency_key IN ("+ph+")")
			args = append(args, a...)
		}
		res, err := tx.ExecContext(ctx, `
			UPDATE direct_messages
			SET state = 'read', read_at = ?
			WHERE to_mailbox_id = ? AND state = 'unread' AND (`+strings.Join(conds, " OR ")+`)
		`, args...)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			resp.MarkedRead = int(n)
			skipped, nextHost, sErr := skipConsumedPendingTicketsTx(ctx, tx, mailboxID, now)
			if sErr != nil {
				return sErr
			}
			resp.SkippedTickets = skipped
			notifyHostID = nextHost
			return s.bumpBusSeqTx(ctx, tx)
		}
		return nil
	})
	if err != nil {
		return model.AckMessagesResponse{}, err
	}
	if notifyHostID != "" {
		s.wakeSignals.Notify(notifyHostID)
	}
	return resp, nil
}

// HookCheck inspects unread direct messages for mailboxID.
// When peek=true, executes strictly on the read-only pool without mutating reminder state
// (used by MCP tool piggyback).
// When peek=false, first performs an indexed read-only count check so zero-unread probes
// never touch the single-writer lock; when unread > 0, atomically evaluates cooldown and
// updates mailboxes.last_reminded_at + direct_messages.notified_count/last_notified_at.
func (s *Store) HookCheck(ctx context.Context, mailboxID string, peek bool) (model.HookCheckResponse, error) {
	id := strings.TrimSpace(mailboxID)
	if id == "" {
		return model.HookCheckResponse{}, fmt.Errorf("%w: mailbox_id is required", ErrInvalidInput)
	}

	// Ultra-fast read-only check: avoids acquiring RW lock on the common zero-unread path
	// and serves peek=true queries purely on the RO pool.
	var quickResp model.HookCheckResponse
	quickResp.MailboxID = id
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `
			SELECT
				COUNT(*),
				COALESCE(SUM(CASE WHEN notified_count = 0 THEN 1 ELSE 0 END), 0),
				COALESCE(SUM(CASE WHEN priority = 'urgent' THEN 1 ELSE 0 END), 0)
			FROM direct_messages
			WHERE to_mailbox_id = ? AND state = 'unread'
		`, id).Scan(&quickResp.UnreadCount, &quickResp.NewUnreadCount, &quickResp.UrgentCount)
	})
	if err != nil {
		return model.HookCheckResponse{}, err
	}
	if peek || quickResp.UnreadCount == 0 {
		return quickResp, nil
	}

	var resp model.HookCheckResponse
	resp.MailboxID = id
	now := s.nowMs()

	err = s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		mb, found, err := getMailboxTx(ctx, tx, id)
		if err != nil {
			return err
		}
		if !found {
			return nil
		}

		if err := tx.QueryRowContext(ctx, `
			SELECT
				COUNT(*),
				COALESCE(SUM(CASE WHEN notified_count = 0 THEN 1 ELSE 0 END), 0),
				COALESCE(SUM(CASE WHEN priority = 'urgent' THEN 1 ELSE 0 END), 0)
			FROM direct_messages
			WHERE to_mailbox_id = ? AND state = 'unread'
		`, id).Scan(&resp.UnreadCount, &resp.NewUnreadCount, &resp.UrgentCount); err != nil {
			return err
		}
		if resp.UnreadCount == 0 {
			return nil
		}

		// Cooldown rule (Spec Section 4.3):
		// - If any unread message has never been notified (notified_count == 0), remind immediately.
		// - Otherwise, remind only once remind_cooldown_ms has elapsed since mailboxes.last_reminded_at.
		if resp.NewUnreadCount > 0 || mb.LastRemindedAt == 0 || (now-mb.LastRemindedAt) >= mb.RemindCooldownMs {
			resp.ShouldRemind = true
		}
		if !resp.ShouldRemind {
			return nil
		}

		var latestMsgID, latestFrom, latestBody, latestMeta string
		var latestIdem sql.NullString
		_ = tx.QueryRowContext(ctx, `
			SELECT msg_id, from_mailbox_id, body, meta_json, idempotency_key
			FROM direct_messages
			WHERE to_mailbox_id = ? AND state = 'unread'
			ORDER BY msg_seq DESC
			LIMIT 1
		`, id).Scan(&latestMsgID, &latestFrom, &latestBody, &latestMeta, &latestIdem)
		resp.LatestFrom = latestFrom
		resp.LatestPreview = formatHookPreviewForMessage(latestMsgID, latestBody, latestMeta, latestIdem.String)
		resp.Reminder = formatHookReminder(resp.UnreadCount, resp.UrgentCount, resp.LatestFrom, resp.LatestPreview)

		var mutated bool
		if res, err := tx.ExecContext(ctx, `
			UPDATE mailboxes SET last_reminded_at = ?, updated_at = ? WHERE mailbox_id = ?
		`, now, now, id); err != nil {
			return err
		} else if n, _ := res.RowsAffected(); n > 0 {
			mutated = true
		}
		if res, err := tx.ExecContext(ctx, `
			UPDATE direct_messages
			SET notified_count = notified_count + 1, last_notified_at = ?
			WHERE to_mailbox_id = ? AND state = 'unread'
		`, now, id); err != nil {
			return err
		} else if n, _ := res.RowsAffected(); n > 0 {
			mutated = true
		}
		if mutated {
			return s.bumpBusSeqTx(ctx, tx)
		}
		return nil
	})
	if err != nil {
		return model.HookCheckResponse{}, err
	}
	return resp, nil
}

func formatHookPreviewForMessage(msgID, body, metaJSON, idempKey string) string {
	trimmedMeta := strings.TrimSpace(metaJSON)
	if trimmedMeta != "" && trimmedMeta != "{}" {
		var doc struct {
			Kind         string `json:"kind"`
			ChildReceipt *struct {
				ChildState string `json:"childState"`
			} `json:"child_receipt"`
			Barrier *struct {
				BarrierGroup string            `json:"barrier_group"`
				ChildResults []json.RawMessage `json:"child_results"`
			} `json:"child_barrier_receipt"`
		}
		if json.Unmarshal([]byte(trimmedMeta), &doc) == nil {
			if doc.Kind == "child_receipt" || doc.ChildReceipt != nil {
				st := "settled"
				if doc.ChildReceipt != nil && strings.TrimSpace(doc.ChildReceipt.ChildState) != "" {
					st = strings.TrimSpace(doc.ChildReceipt.ChildState)
				}
				return fmt.Sprintf("child_receipt state=%s msg_id=%s", st, msgID)
			}
			if doc.Kind == "child_barrier_receipt" || doc.Barrier != nil {
				grp := "default"
				cnt := 0
				if doc.Barrier != nil {
					if strings.TrimSpace(doc.Barrier.BarrierGroup) != "" {
						grp = strings.TrimSpace(doc.Barrier.BarrierGroup)
					}
					cnt = len(doc.Barrier.ChildResults)
				}
				return fmt.Sprintf("child_barrier_receipt barrier=%s count=%d msg_id=%s", grp, cnt, msgID)
			}
		}
	}
	k := strings.TrimSpace(idempKey)
	if strings.HasPrefix(k, "child_receipt:") || strings.HasPrefix(k, "child_milestone_silent:") || strings.HasPrefix(k, "child_barrier_receipt:") {
		return fmt.Sprintf("child_receipt state=settled msg_id=%s", msgID)
	}
	return truncatePreview(body, 80)
}

func getDirectMessageByIdempotencyTx(ctx context.Context, tx *sql.Tx, toMailboxID, key string) (model.DirectMessage, bool, error) {
	row := tx.QueryRowContext(ctx, `
		SELECT msg_seq, msg_id, to_mailbox_id, from_mailbox_id, reply_to_msg_id,
		       priority, body, meta_json, idempotency_key, state,
		       notified_count, last_notified_at, created_at, read_at
		FROM direct_messages
		WHERE to_mailbox_id = ? AND idempotency_key = ?
	`, toMailboxID, key)
	m, err := scanDirectMessage(row)
	if errors.Is(err, sql.ErrNoRows) {
		return model.DirectMessage{}, false, nil
	}
	if err != nil {
		return model.DirectMessage{}, false, err
	}
	return m, true, nil
}

func scanDirectMessage(s rowScanner) (model.DirectMessage, error) {
	var m model.DirectMessage
	var metaStr string
	var idem sql.NullString
	var readAt sql.NullInt64
	if err := s.Scan(
		&m.MsgSeq, &m.MsgID, &m.ToMailboxID, &m.FromMailboxID, &m.ReplyToMsgID,
		&m.Priority, &m.Body, &metaStr, &idem, &m.State,
		&m.NotifiedCount, &m.LastNotifiedAt, &m.CreatedAt, &readAt,
	); err != nil {
		return model.DirectMessage{}, err
	}
	m.Meta = json.RawMessage(metaStr)
	if idem.Valid {
		m.IdempotencyKey = idem.String
	}
	if readAt.Valid {
		v := readAt.Int64
		m.ReadAt = &v
	}
	return m, nil
}

func inClauseArgs(vals []string) (string, []any) {
	placeholders := make([]string, len(vals))
	args := make([]any, len(vals))
	for i, v := range vals {
		placeholders[i] = "?"
		args[i] = v
	}
	return strings.Join(placeholders, ","), args
}

func truncatePreview(s string, maxRunes int) string {
	s = strings.Join(strings.Fields(strings.TrimSpace(s)), " ")
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	return string(runes[:maxRunes-1]) + "…"
}

func formatDirectWakeSummary(count int, from, body string) string {
	preview := truncatePreview(body, 96)
	if count <= 1 {
		return fmt.Sprintf("direct message from %s: %s", from, preview)
	}
	return fmt.Sprintf("%d unread direct messages (latest from %s: %s)", count, from, preview)
}

func isNoWakeMeta(metaJSON string) bool {
	if strings.TrimSpace(metaJSON) == "" || strings.TrimSpace(metaJSON) == "{}" {
		return false
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(metaJSON), &m); err != nil {
		return false
	}
	v, ok := m["no_wake"].(bool)
	return ok && v
}

func ensureNoWakeMeta(metaJSON string) string {
	m := map[string]any{}
	if strings.TrimSpace(metaJSON) != "" && strings.TrimSpace(metaJSON) != "{}" {
		_ = json.Unmarshal([]byte(metaJSON), &m)
	}
	m["no_wake"] = true
	b, err := json.Marshal(m)
	if err != nil {
		return `{"no_wake":true}`
	}
	return string(b)
}

func formatHookReminder(unread, urgent int, latestFrom, latestPreview string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "[busd] You have %d unread direct message(s)", unread)
	if urgent > 0 {
		fmt.Fprintf(&b, " (%d urgent)", urgent)
	}
	if latestFrom != "" {
		if latestPreview != "" {
			fmt.Fprintf(&b, ", latest from %s: %q", latestFrom, latestPreview)
		} else {
			fmt.Fprintf(&b, ", latest from %s", latestFrom)
		}
	}
	b.WriteString(". Call bus_read to inspect.")
	return b.String()
}
