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

// UpsertMailbox creates or partially updates a mailbox.
// Invariant 5: transitioning lifecycle to archived or cancelled atomically cancels
// active owned/targeted schedules, deactivates subscriptions, and skips pending/leased wake tickets.
// Host migration: changing host_id atomically moves all open (pending + leased) tickets to the
// new host_id, resets leased tickets to pending, and advances lease_seq so late Ack/Nack from
// the old host fails safely.
func (s *Store) UpsertMailbox(ctx context.Context, req model.UpsertMailboxRequest) (model.UpsertMailboxResponse, error) {
	id := strings.TrimSpace(req.MailboxID)
	if id == "" {
		return model.UpsertMailboxResponse{}, fmt.Errorf("%w: mailbox_id is required", ErrInvalidInput)
	}
	if req.HostKind != nil && !model.ValidHostKind(*req.HostKind) {
		return model.UpsertMailboxResponse{}, fmt.Errorf("%w: invalid host_kind %q", ErrInvalidInput, *req.HostKind)
	}
	if req.Presence != nil && !model.ValidPresence(*req.Presence) {
		return model.UpsertMailboxResponse{}, fmt.Errorf("%w: invalid presence %q", ErrInvalidInput, *req.Presence)
	}
	if req.Lifecycle != nil && !model.ValidLifecycle(*req.Lifecycle) {
		return model.UpsertMailboxResponse{}, fmt.Errorf("%w: invalid lifecycle %q", ErrInvalidInput, *req.Lifecycle)
	}
	if req.WakePolicy != nil && !model.ValidWakePolicy(*req.WakePolicy) {
		return model.UpsertMailboxResponse{}, fmt.Errorf("%w: invalid wake_policy %q", ErrInvalidInput, *req.WakePolicy)
	}
	if req.DebounceMs != nil && *req.DebounceMs < 0 {
		return model.UpsertMailboxResponse{}, fmt.Errorf("%w: debounce_ms must be >= 0", ErrInvalidInput)
	}
	if req.RemindCooldownMs != nil && *req.RemindCooldownMs < 0 {
		return model.UpsertMailboxResponse{}, fmt.Errorf("%w: remind_cooldown_ms must be >= 0", ErrInvalidInput)
	}

	var resp model.UpsertMailboxResponse
	var notifyHosts []string
	var notifySchedule bool
	now := s.nowMs()

	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		existing, found, err := getMailboxTx(ctx, tx, id)
		if err != nil {
			return err
		}

		var mb model.Mailbox
		var prevHostID string
		var prevPresence string
		if found {
			mb = existing
			prevHostID = existing.HostID
			prevPresence = existing.Presence
		} else {
			defaultPolicy := model.WakePolicyAuto
			defaultHostID := "local"
			if id == "user" {
				defaultPolicy = model.WakePolicyPassive
				defaultHostID = "user"
			}
			mb = model.Mailbox{
				MailboxID:        id,
				HostKind:         model.HostKindStandalone,
				HostID:           defaultHostID,
				Presence:         model.PresenceIdle,
				Lifecycle:        model.LifecycleActive,
				WakePolicy:       defaultPolicy,
				DebounceMs:       model.DefaultDebounceMs,
				RemindCooldownMs: model.DefaultRemindCooldownMs,
				CreatedAt:        now,
			}
		}

		if req.Title != nil {
			mb.Title = *req.Title
		}
		if req.HostKind != nil {
			mb.HostKind = *req.HostKind
		}
		if req.HostID != nil && strings.TrimSpace(*req.HostID) != "" {
			mb.HostID = strings.TrimSpace(*req.HostID)
		}
		if req.MachineID != nil {
			mb.MachineID = *req.MachineID
		}
		if req.Presence != nil {
			mb.Presence = *req.Presence
		}
		if req.Lifecycle != nil {
			mb.Lifecycle = *req.Lifecycle
		}
		if req.WakePolicy != nil {
			mb.WakePolicy = *req.WakePolicy
		}
		if req.DebounceMs != nil {
			mb.DebounceMs = *req.DebounceMs
		}
		if req.RemindCooldownMs != nil {
			mb.RemindCooldownMs = *req.RemindCooldownMs
		}
		mb.UpdatedAt = now

		isClosed := mb.Lifecycle == model.LifecycleArchived || mb.Lifecycle == model.LifecycleCancelled
		if isClosed {
			if mb.ClosedAt == nil {
				closed := now
				mb.ClosedAt = &closed
			}
		} else {
			mb.ClosedAt = nil
		}

		var closedVal any
		if mb.ClosedAt != nil {
			closedVal = *mb.ClosedAt
		}

		if !found {
			_, err = tx.ExecContext(ctx, `
				INSERT INTO mailboxes (
					mailbox_id, title, host_kind, host_id, machine_id,
					presence, lifecycle, wake_policy, debounce_ms, remind_cooldown_ms,
					last_reminded_at, created_at, updated_at, closed_at
				) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			`, mb.MailboxID, mb.Title, mb.HostKind, mb.HostID, mb.MachineID,
				mb.Presence, mb.Lifecycle, mb.WakePolicy, mb.DebounceMs, mb.RemindCooldownMs,
				mb.LastRemindedAt, mb.CreatedAt, mb.UpdatedAt, closedVal)
			if err != nil {
				return err
			}
		} else {
			_, err = tx.ExecContext(ctx, `
				UPDATE mailboxes
				SET title = ?, host_kind = ?, host_id = ?, machine_id = ?,
				    presence = ?, lifecycle = ?, wake_policy = ?, debounce_ms = ?,
				    remind_cooldown_ms = ?, updated_at = ?, closed_at = ?
				WHERE mailbox_id = ?
			`, mb.Title, mb.HostKind, mb.HostID, mb.MachineID,
				mb.Presence, mb.Lifecycle, mb.WakePolicy, mb.DebounceMs,
				mb.RemindCooldownMs, mb.UpdatedAt, closedVal, mb.MailboxID)
			if err != nil {
				return err
			}
		}

		// Host migration: atomically transfer all open (pending + leased) tickets to new host_id,
		// resetting leased tickets back to pending and advancing lease_seq to invalidate old leases.
		if found && prevHostID != mb.HostID && !isClosed {
			res, err := tx.ExecContext(ctx, `
				UPDATE wake_tickets
				SET host_id = ?,
				    state = 'pending',
				    lease_owner = '',
				    lease_until_ms = 0,
				    lease_seq = CASE WHEN state = 'leased' THEN lease_seq + 1 ELSE lease_seq END,
				    updated_at = ?
				WHERE mailbox_id = ? AND state IN ('pending', 'leased')
			`, mb.HostID, now, mb.MailboxID)
			if err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n > 0 {
				notifyHosts = append(notifyHosts, mb.HostID, prevHostID)
			}
		}

		// Invariant 5: Cascade cleanup when archived or cancelled.
		if isClosed {
			resSched, err := tx.ExecContext(ctx, `
				UPDATE schedules
				SET state = 'cancelled', next_run_at = NULL, updated_at = ?
				WHERE (owner_mailbox_id = ? OR (target_kind = 'direct' AND target_id = ?))
				  AND state = 'active'
			`, now, mb.MailboxID, mb.MailboxID)
			if err != nil {
				return err
			}
			if n, _ := resSched.RowsAffected(); n > 0 {
				resp.CancelledSchedules = int(n)
				notifySchedule = true
			}

			resSubs, err := tx.ExecContext(ctx, `
				UPDATE subscriptions
				SET active = 0, updated_at = ?
				WHERE mailbox_id = ? AND active = 1
			`, now, mb.MailboxID)
			if err != nil {
				return err
			}
			if n, _ := resSubs.RowsAffected(); n > 0 {
				resp.DeactivatedSubs = int(n)
			}
			if _, err := tx.ExecContext(ctx, `
				DELETE FROM subscription_consumed_items WHERE mailbox_id = ?
			`, mb.MailboxID); err != nil {
				return err
			}

			resWakes, err := tx.ExecContext(ctx, `
				UPDATE wake_tickets
				SET state = 'skipped',
				    lease_owner = '',
				    lease_until_ms = 0,
				    last_error = 'mailbox closed',
				    updated_at = ?
				WHERE mailbox_id = ? AND state IN ('pending', 'leased')
			`, now, mb.MailboxID)
			if err != nil {
				return err
			}
			if n, _ := resWakes.RowsAffected(); n > 0 {
				resp.SkippedTickets = int(n)
			}
		} else if found && (prevPresence == model.PresenceRunning || prevPresence == model.PresenceDetached) && mb.Presence == model.PresenceIdle {
			// Also uphold Invariant 1 if caller transitioned presence via UpsertMailbox,
			// and wake long-polling claimers if a pre-existing pending ticket (e.g. feed_alert)
			// was held back while presence == 'running'.
			ticket, err := ensureTurnEndUnreadWakeTx(ctx, tx, mb, now)
			if err != nil {
				return err
			}
			if ticket != nil {
				notifyHosts = append(notifyHosts, mb.HostID)
			} else if nextHost, hErr := nextPendingHeadHostTx(ctx, tx, mb.MailboxID); hErr != nil {
				return hErr
			} else if nextHost != "" {
				notifyHosts = append(notifyHosts, nextHost)
			}
		}

		resp.Mailbox = mb
		return s.bumpBusSeqTx(ctx, tx)
	})
	if err != nil {
		return model.UpsertMailboxResponse{}, err
	}

	for _, h := range notifyHosts {
		s.wakeSignals.Notify(h)
	}
	if notifySchedule {
		s.notifyScheduleChanged()
	}
	return resp, nil
}

// UpdatePresence transitions a mailbox between idle, running, and detached.
// Invariant 1: when transitioning from running or detached back to idle, atomically
// checks unread direct messages not already covered by open wake tickets and
// creates/merges a turn_end_unread wake ticket if lifecycle == active and wake_policy allows.
func (s *Store) UpdatePresence(ctx context.Context, req model.UpdatePresenceRequest) (model.UpdatePresenceResponse, error) {
	id := strings.TrimSpace(req.MailboxID)
	if id == "" {
		return model.UpdatePresenceResponse{}, fmt.Errorf("%w: mailbox_id is required", ErrInvalidInput)
	}
	if !model.ValidPresence(req.Presence) {
		return model.UpdatePresenceResponse{}, fmt.Errorf("%w: invalid presence %q", ErrInvalidInput, req.Presence)
	}

	var resp model.UpdatePresenceResponse
	var notifyHostID string
	now := s.nowMs()

	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		mb, found, err := getMailboxTx(ctx, tx, id)
		if err != nil {
			return err
		}
		if !found {
			return fmt.Errorf("%w: mailbox %q", ErrNotFound, id)
		}

		prevPresence := mb.Presence
		mb.Presence = req.Presence
		mb.UpdatedAt = now

		if _, err := tx.ExecContext(ctx, `
			UPDATE mailboxes SET presence = ?, updated_at = ? WHERE mailbox_id = ?
		`, mb.Presence, mb.UpdatedAt, mb.MailboxID); err != nil {
			return err
		}

		if (prevPresence == model.PresenceRunning || prevPresence == model.PresenceDetached) && mb.Presence == model.PresenceIdle {
			ticket, err := ensureTurnEndUnreadWakeTx(ctx, tx, mb, now)
			if err != nil {
				return err
			}
			if ticket != nil {
				resp.WakeTicket = ticket
				notifyHostID = mb.HostID
			} else if nextHost, hErr := nextPendingHeadHostTx(ctx, tx, mb.MailboxID); hErr != nil {
				return hErr
			} else if nextHost != "" {
				notifyHostID = nextHost
			}
		}

		resp.Mailbox = mb
		return s.bumpBusSeqTx(ctx, tx)
	})
	if err != nil {
		return model.UpdatePresenceResponse{}, err
	}

	if notifyHostID != "" {
		s.wakeSignals.Notify(notifyHostID)
	}
	return resp, nil
}

// ensureTurnEndUnreadWakeTx implements Invariant 1 inside an active BEGIN IMMEDIATE transaction.
// It deducts msg_ids already covered by open (pending or leased) wake tickets for this mailbox
// so an in-flight leased ticket is never duplicated, while uncovered unread messages are never lost.
func ensureTurnEndUnreadWakeTx(ctx context.Context, tx *sql.Tx, mb model.Mailbox, now int64) (*model.WakeTicket, error) {
	if mb.Lifecycle != model.LifecycleActive || mb.WakePolicy == model.WakePolicyPassive {
		return nil, nil
	}

	// Collect all msg_ids already covered by open (pending or leased) wake tickets.
	covered := make(map[string]struct{})
	openRows, err := tx.QueryContext(ctx, `
		SELECT msg_ids_json
		FROM wake_tickets
		WHERE mailbox_id = ? AND state IN ('pending', 'leased')
	`, mb.MailboxID)
	if err != nil {
		return nil, err
	}
	for openRows.Next() {
		var msgJSON string
		if err := openRows.Scan(&msgJSON); err != nil {
			openRows.Close()
			return nil, err
		}
		var ids []string
		if json.Unmarshal([]byte(msgJSON), &ids) == nil {
			for _, id := range ids {
				if id != "" {
					covered[id] = struct{}{}
				}
			}
		}
	}
	if err := openRows.Err(); err != nil {
		openRows.Close()
		return nil, err
	}
	openRows.Close()

	rows, err := tx.QueryContext(ctx, `
		SELECT msg_id, priority, from_mailbox_id, body, meta_json
		FROM direct_messages
		WHERE to_mailbox_id = ? AND state = 'unread'
		ORDER BY msg_seq ASC
	`, mb.MailboxID)
	if err != nil {
		return nil, err
	}
	var uncoveredIDs []string
	var hasUrgent bool
	var lastFrom, lastBody string
	for rows.Next() {
		var mid, prio, from, body, metaJSON string
		if err := rows.Scan(&mid, &prio, &from, &body, &metaJSON); err != nil {
			rows.Close()
			return nil, err
		}
		if _, alreadyCovered := covered[mid]; alreadyCovered {
			continue
		}
		if isNoWakeMeta(metaJSON) {
			continue
		}
		uncoveredIDs = append(uncoveredIDs, mid)
		if prio == model.PriorityUrgent {
			hasUrgent = true
		}
		lastFrom = from
		lastBody = body
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()

	if len(uncoveredIDs) == 0 {
		return nil, nil
	}
	if mb.WakePolicy == model.WakePolicyUrgentOnly && !hasUrgent {
		return nil, nil
	}

	prio := model.PriorityNormal
	if hasUrgent {
		prio = model.PriorityUrgent
	}
	summary := formatDirectWakeSummary(len(uncoveredIDs), lastFrom, lastBody)
	return upsertPendingWakeTicketTx(ctx, tx, wakeUpsertParams{
		Mailbox:       mb,
		Reason:        model.WakeReasonTurnEndUnread,
		Priority:      prio,
		Summary:       summary,
		AddMsgIDs:     uncoveredIDs,
		Immediate:     true,
		Now:           now,
		OverrideTitle: true,
	})
}

func (s *Store) GetMailbox(ctx context.Context, mailboxID string) (model.Mailbox, error) {
	var mb model.Mailbox
	var found bool
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		var err error
		mb, found, err = getMailboxTx(ctx, tx, mailboxID)
		return err
	})
	if err != nil {
		return model.Mailbox{}, err
	}
	if !found {
		return model.Mailbox{}, fmt.Errorf("%w: mailbox %q", ErrNotFound, mailboxID)
	}
	return mb, nil
}

func (s *Store) ListMailboxes(ctx context.Context, hostID, lifecycle string, stats bool) ([]model.Mailbox, error) {
	var result []model.Mailbox
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		var conds []string
		var args []any
		if strings.TrimSpace(hostID) != "" {
			conds = append(conds, "host_id = ?")
			args = append(args, strings.TrimSpace(hostID))
		}
		if strings.TrimSpace(lifecycle) != "" && lifecycle != "all" {
			conds = append(conds, "lifecycle = ?")
			args = append(args, strings.TrimSpace(lifecycle))
		}
		q := `
			SELECT mailbox_id, title, host_kind, host_id, machine_id,
			       presence, lifecycle, wake_policy, debounce_ms, remind_cooldown_ms,
			       last_reminded_at, created_at, updated_at, closed_at`
		if stats {
			q += `, (SELECT COUNT(*) FROM direct_messages d
			          WHERE d.to_mailbox_id = mailboxes.mailbox_id AND d.state = 'unread')`
		}
		q += " FROM mailboxes"
		if len(conds) > 0 {
			q += " WHERE " + strings.Join(conds, " AND ")
		}
		q += " ORDER BY updated_at DESC, mailbox_id ASC"
		rows, err := tx.QueryContext(ctx, q, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			mb, err := scanMailbox(rows, stats)
			if err != nil {
				return err
			}
			result = append(result, mb)
		}
		return rows.Err()
	})
	if result == nil {
		result = []model.Mailbox{}
	}
	return result, err
}

func getMailboxTx(ctx context.Context, tx *sql.Tx, mailboxID string) (model.Mailbox, bool, error) {
	row := tx.QueryRowContext(ctx, `
		SELECT mailbox_id, title, host_kind, host_id, machine_id,
		       presence, lifecycle, wake_policy, debounce_ms, remind_cooldown_ms,
		       last_reminded_at, created_at, updated_at, closed_at
		FROM mailboxes
		WHERE mailbox_id = ?
	`, mailboxID)
	mb, err := scanMailbox(row, false)
	if errors.Is(err, sql.ErrNoRows) {
		return model.Mailbox{}, false, nil
	}
	if err != nil {
		return model.Mailbox{}, false, err
	}
	return mb, true, nil
}

// ensureMailboxTx creates a default active mailbox if mailboxID does not exist yet.
func ensureMailboxTx(ctx context.Context, tx *sql.Tx, mailboxID string, now int64) (model.Mailbox, error) {
	mb, found, err := getMailboxTx(ctx, tx, mailboxID)
	if err != nil {
		return model.Mailbox{}, err
	}
	if found {
		return mb, nil
	}
	defaultPolicy := model.WakePolicyAuto
	defaultHostID := "local"
	if mailboxID == "user" {
		defaultPolicy = model.WakePolicyPassive
		defaultHostID = "user"
	}
	mb = model.Mailbox{
		MailboxID:        mailboxID,
		HostKind:         model.HostKindStandalone,
		HostID:           defaultHostID,
		Presence:         model.PresenceIdle,
		Lifecycle:        model.LifecycleActive,
		WakePolicy:       defaultPolicy,
		DebounceMs:       model.DefaultDebounceMs,
		RemindCooldownMs: model.DefaultRemindCooldownMs,
		CreatedAt:        now,
		UpdatedAt:        now,
	}
	_, err = tx.ExecContext(ctx, `
		INSERT INTO mailboxes (
			mailbox_id, title, host_kind, host_id, machine_id,
			presence, lifecycle, wake_policy, debounce_ms, remind_cooldown_ms,
			last_reminded_at, created_at, updated_at, closed_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0, ?, ?, NULL)
	`, mb.MailboxID, mb.Title, mb.HostKind, mb.HostID, mb.MachineID,
		mb.Presence, mb.Lifecycle, mb.WakePolicy, mb.DebounceMs, mb.RemindCooldownMs,
		mb.CreatedAt, mb.UpdatedAt)
	if err != nil {
		return model.Mailbox{}, err
	}
	return mb, nil
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanMailbox(s rowScanner, stats bool) (model.Mailbox, error) {
	var mb model.Mailbox
	fields := []any{
		&mb.MailboxID, &mb.Title, &mb.HostKind, &mb.HostID, &mb.MachineID,
		&mb.Presence, &mb.Lifecycle, &mb.WakePolicy, &mb.DebounceMs, &mb.RemindCooldownMs,
		&mb.LastRemindedAt, &mb.CreatedAt, &mb.UpdatedAt, &mb.ClosedAt,
	}
	if stats {
		fields = append(fields, &mb.UnreadDirect)
	}
	if err := s.Scan(fields...); err != nil {
		return model.Mailbox{}, err
	}
	return mb, nil
}
