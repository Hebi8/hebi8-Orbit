package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

const (
	hebi8MainTaskSettingKey = "hebi8_main_task_id"
	hebi8RolloverStateKey   = "hebi8_rollover_state"
	hebi8InboxReadLimit     = 30
)

const hebi8InboxTopLevelBaseWhereSQL = `h.active = 1 AND t.archived_at IS NULL AND t.project_id != ? AND (t.parent_task_id IS NULL OR t.parent_task_id = '')`

const hebi8InboxSourcePredicateSQL = `h.human_subscribed = 1` +
	` OR EXISTS (SELECT 1 FROM wakeup_edges e WHERE e.from_task_id = h.task_id AND e.kind = 'delegation' AND e.state IN ('active', 'fired'))` +
	` OR EXISTS (SELECT 1 FROM attempts a WHERE a.task_id = h.task_id AND COALESCE(json_extract(a.trigger_payload_json, '$.busWakeReason'), '') = 'feed_alert')` +
	` OR EXISTS (SELECT 1 FROM events ev WHERE ev.task_id = h.task_id AND ev.kind = 'task.created' AND ev.actor_id = 'bus:spawn:feed_alert')`

const hebi8InboxEligibleWhereSQL = hebi8InboxTopLevelBaseWhereSQL + ` AND (` + hebi8InboxSourcePredicateSQL + `)`

// Hebi8RolloverState persists the authoritative Fold-Rollover generation, attempt watermark,
// and committed node IDs in SQLite so fold commits, crash recovery, and concurrent attempt
// creations share the same BEGIN IMMEDIATE transaction boundary.
type Hebi8RolloverState struct {
	Generation          int64    `json:"generation"`
	LastFoldedAttemptNo int      `json:"lastFoldedAttemptNo"`
	LastSegmentID       string   `json:"lastSegmentId,omitempty"`
	PendingOpeningGen   int64    `json:"pendingOpeningGen,omitempty"`
	CommittedNodeIDs    []string `json:"committedNodeIds,omitempty"`
	UpdatedAt           int64    `json:"updatedAt,omitempty"`
}

// GetHebi8RolloverState reads the persisted Hebi8 Fold-Rollover generation state.
func (s *Store) GetHebi8RolloverState(ctx context.Context) (Hebi8RolloverState, error) {
	var st Hebi8RolloverState
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		var err error
		st, err = loadHebi8RolloverStateTx(ctx, tx)
		return err
	})
	return st, err
}

func loadHebi8RolloverStateTx(ctx context.Context, tx *sql.Tx) (Hebi8RolloverState, error) {
	var st Hebi8RolloverState
	var raw string
	err := tx.QueryRowContext(ctx, `SELECT value_json FROM hub_settings WHERE key = ?`, hebi8RolloverStateKey).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return st, nil
	}
	if err != nil {
		return st, err
	}
	if err := json.Unmarshal([]byte(raw), &st); err != nil {
		return Hebi8RolloverState{}, fmt.Errorf("decode %s: %w", hebi8RolloverStateKey, err)
	}
	return st, nil
}

// ListHebi8FoldedEventNodeIDs returns all segmentId and foldedId values recorded in committed
// hebi8.folded timeline events for taskID, used to reconstruct CommittedNodeIDs when upgrading
// legacy workspaces where Generation > 0 had no CommittedNodeIDs manifest yet.
func (s *Store) ListHebi8FoldedEventNodeIDs(ctx context.Context, taskID string) ([]string, error) {
	var ids []string
	seen := map[string]bool{}
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			SELECT payload_json
			FROM events
			WHERE task_id = ? AND kind = ?
			ORDER BY seq ASC
		`, taskID, string(protocol.EventHebi8Folded))
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var raw string
			if err := rows.Scan(&raw); err != nil {
				return err
			}
			var p map[string]any
			if err := json.Unmarshal([]byte(raw), &p); err != nil {
				continue
			}
			for _, key := range []string{"segmentId", "foldedId"} {
				if v, ok := p[key].(string); ok {
					v = strings.TrimSpace(v)
					if v != "" && !seen[v] {
						seen[v] = true
						ids = append(ids, v)
					}
				}
			}
		}
		return rows.Err()
	})
	return ids, err
}

func saveHebi8RolloverStateTx(ctx context.Context, tx *sql.Tx, st Hebi8RolloverState, now int64) error {
	st.UpdatedAt = now
	raw, err := json.Marshal(st)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `
		INSERT INTO hub_settings (key, value_json, updated_at)
		VALUES (?, ?, ?)
		ON CONFLICT(key) DO UPDATE SET value_json = excluded.value_json, updated_at = excluded.updated_at
	`, hebi8RolloverStateKey, string(raw), now)
	return err
}

func isHebi8MainTaskTx(ctx context.Context, tx *sql.Tx, taskID string) (bool, error) {
	var rawSetting string
	err := tx.QueryRowContext(ctx, `SELECT value_json FROM hub_settings WHERE key = ?`, hebi8MainTaskSettingKey).Scan(&rawSetting)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var doc struct {
		TaskID string `json:"taskId"`
	}
	if json.Unmarshal([]byte(rawSetting), &doc) != nil {
		return false, nil
	}
	return strings.TrimSpace(doc.TaskID) != "" && strings.TrimSpace(doc.TaskID) == taskID, nil
}

// GetHebi8ActivitySummary returns the latest Hebi8 attempt timestamp (nil if none yet)
// and the count of non-archived, non-PA human-participated sessions with undigested progress,
// strictly sharing the same human_participated_tasks & last_event_seq > hebi8_ack_seq predicate
// as ListHebi8Inbox so the UI suggestion bar and Hebi8 Inbox never diverge.
func (s *Store) GetHebi8ActivitySummary(ctx context.Context, hebi8TaskID string) (*int64, int, error) {
	var lastTurnAt *int64
	var updatedCount int
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		var lastTurn sql.NullInt64
		if err := tx.QueryRowContext(ctx, `
			SELECT MAX(COALESCE(finished_at, started_at))
			FROM attempts
			WHERE task_id = ?
		`, hebi8TaskID).Scan(&lastTurn); err != nil {
			return err
		}
		if lastTurn.Valid && lastTurn.Int64 > 0 {
			v := lastTurn.Int64
			lastTurnAt = &v
		}
		return tx.QueryRowContext(ctx, `
			SELECT COUNT(*)
			FROM human_participated_tasks h
			JOIN tasks t ON t.task_id = h.task_id
			WHERE `+hebi8InboxEligibleWhereSQL+`
			  AND h.last_event_seq > h.hebi8_ack_seq
		`, protocol.PAProjectID).Scan(&updatedCount)
	})
	return lastTurnAt, updatedCount, err
}

func isHumanCreatedBy(cb protocol.TaskCreatedBy) bool {
	switch cb {
	case "", protocol.TaskCreatedByHuman, protocol.TaskCreatedByCLI, protocol.TaskCreatedByTemplate, protocol.TaskCreatedByAnnotation:
		return true
	default:
		return false
	}
}

func compactOneLineSummary(raw string, maxRunes int) string {
	s := strings.Join(strings.Fields(strings.TrimSpace(raw)), " ")
	if maxRunes <= 0 {
		maxRunes = 320
	}
	return truncateRunes(s, maxRunes)
}

// upsertHumanParticipatedTaskTx idempotently registers any task (including _pa for human OS
// reply notifications, while ListHebi8Inbox excludes _pa) that a human directly created or interacted with.
func upsertHumanParticipatedTaskTx(ctx context.Context, tx *sql.Tx, taskID string, now int64) error {
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return nil
	}
	if now == 0 {
		now = time.Now().UnixMilli()
	}
	var projectID string
	var parentID sql.NullString
	var archivedAt sql.NullInt64
	if err := tx.QueryRowContext(ctx, `
		SELECT project_id, parent_task_id, archived_at
		FROM tasks WHERE task_id = ?
	`, taskID).Scan(&projectID, &parentID, &archivedAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	}
	isChild := 0
	if parentID.Valid && strings.TrimSpace(parentID.String) != "" {
		isChild = 1
	}
	active := 1
	if archivedAt.Valid {
		active = 0
	}
	_, err := tx.ExecContext(ctx, `
		INSERT INTO human_participated_tasks (
			task_id, project_id, is_child, last_human_at, last_event_seq, last_summary, hebi8_ack_seq, active,
			human_subscribed, human_ack_seq, human_notify_seq, human_notify_kind, human_notify_summary
		) VALUES (?, ?, ?, ?, 0, '', 0, ?, 1, 0, 0, '', '')
		ON CONFLICT(task_id) DO UPDATE SET
			project_id = excluded.project_id,
			is_child = excluded.is_child,
			last_human_at = MAX(human_participated_tasks.last_human_at, excluded.last_human_at),
			active = excluded.active
	`, taskID, projectID, isChild, now, active)
	return err
}

// upsertWatchedOrFeedTaskTx ensures a human_participated_tasks row exists with human_subscribed=0
// (preserving an existing human_subscribed=1) for watched delegations and feed_alert tasks.
func upsertWatchedOrFeedTaskTx(ctx context.Context, tx *sql.Tx, taskID string, now int64) error {
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return nil
	}
	if now == 0 {
		now = time.Now().UnixMilli()
	}
	var projectID string
	var parentID sql.NullString
	var archivedAt sql.NullInt64
	if err := tx.QueryRowContext(ctx, `SELECT project_id, parent_task_id, archived_at FROM tasks WHERE task_id = ?`, taskID).Scan(&projectID, &parentID, &archivedAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	}
	if projectID == protocol.PAProjectID || (parentID.Valid && strings.TrimSpace(parentID.String) != "") {
		return nil
	}
	active := 1
	if archivedAt.Valid {
		active = 0
	}
	_, err := tx.ExecContext(ctx, `
		INSERT INTO human_participated_tasks (
			task_id, project_id, is_child, last_human_at, last_event_seq, last_summary, hebi8_ack_seq, active,
			human_subscribed, human_ack_seq, human_notify_seq, human_notify_kind, human_notify_summary
		) VALUES (?, ?, 0, ?, 0, '', 0, ?, 0, 0, 0, '', '')
		ON CONFLICT(task_id) DO UPDATE SET project_id = excluded.project_id, is_child = 0, active = excluded.active
	`, taskID, projectID, now, active)
	return err
}

// advanceHumanAckSeqTx monotonically advances human_ack_seq for a task already enrolled in
// human_participated_tasks (e.g. for the human's own message/decision/board event) without
// touching hebi8_ack_seq or re-enabling a muted subscription. If this clears a previously
// unread subscribed notification, it appends a lightweight global EventTaskHumanNotifyUpdated
// so other connected clients clear their sidebar unread indicator immediately.
func advanceHumanAckSeqTx(ctx context.Context, tx *sql.Tx, taskID string, evSeq int64) error {
	taskID = strings.TrimSpace(taskID)
	if taskID == "" || evSeq <= 0 {
		return nil
	}
	var projectID, title, nKind, nSummary string
	var subInt, activeInt int
	var prevAckSeq, notifySeq int64
	err := tx.QueryRowContext(ctx, `
		SELECT t.project_id, t.title, h.active, h.human_subscribed, h.human_ack_seq,
		       h.human_notify_seq, h.human_notify_kind, h.human_notify_summary
		FROM human_participated_tasks h
		JOIN tasks t ON t.task_id = h.task_id
		WHERE h.task_id = ?
	`, taskID).Scan(&projectID, &title, &activeInt, &subInt, &prevAckSeq, &notifySeq, &nKind, &nSummary)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if evSeq <= prevAckSeq {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE human_participated_tasks
		SET human_ack_seq = MAX(human_ack_seq, ?)
		WHERE task_id = ?
	`, evSeq, taskID); err != nil {
		return err
	}
	wasUnread := activeInt != 0 && subInt != 0 && notifySeq > prevAckSeq
	nowUnread := activeInt != 0 && subInt != 0 && notifySeq > evSeq
	if wasUnread && !nowUnread {
		if _, evErr := emitHumanNotifyUpdatedEventTx(
			ctx, tx, taskID, projectID, title, true,
			evSeq, notifySeq, nKind, nSummary,
			protocol.ActorHuman, "human", time.Now().UnixMilli(),
		); evErr != nil {
			return evErr
		}
	}
	return nil
}

func emitHumanNotifyUpdatedEventTx(
	ctx context.Context,
	tx *sql.Tx,
	taskID, projectID, title string,
	subscribed bool,
	ackSeq, notifySeq int64,
	notifyKind, notifySummary string,
	actorKind protocol.ActorKind,
	actorID string,
	now int64,
) (protocol.EventRecord, error) {
	if actorKind == "" {
		actorKind = protocol.ActorSystem
	}
	if strings.TrimSpace(actorID) == "" {
		actorID = string(actorKind)
	}
	if now == 0 {
		now = time.Now().UnixMilli()
	}
	return insertEventTx(ctx, tx, eventInsert{
		StreamID:   "global",
		ActorKind:  actorKind,
		ActorID:    actorID,
		Kind:       protocol.EventTaskHumanNotifyUpdated,
		Visibility: protocol.VisibilityTimeline,
		Payload: map[string]any{
			"taskId":             taskID,
			"projectId":          projectID,
			"title":              title,
			"humanSubscribed":    subscribed,
			"humanUnread":        subscribed && notifySeq > ackSeq,
			"humanAckSeq":        ackSeq,
			"humanNotifySeq":     notifySeq,
			"humanNotifyKind":    notifyKind,
			"humanNotifySummary": notifySummary,
		},
		CreatedAt: now,
	})
}

// advanceHumanNotifyTx advances high-signal human notification watermarks (reply, completed,
// action_required) ONLY for active tasks already enrolled in human_participated_tasks.
// Emits a lightweight global EventTaskHumanNotifyUpdated when the task is human_subscribed=1.
func advanceHumanNotifyTx(
	ctx context.Context,
	tx *sql.Tx,
	taskID string,
	evSeq int64,
	kind string,
	summary string,
) (*protocol.EventRecord, error) {
	taskID = strings.TrimSpace(taskID)
	kind = strings.TrimSpace(kind)
	if taskID == "" || evSeq <= 0 || kind == "" {
		return nil, nil
	}
	sum := compactOneLineSummary(summary, 220)
	res, err := tx.ExecContext(ctx, `
		UPDATE human_participated_tasks
		SET human_notify_seq = ?,
		    human_notify_kind = ?,
		    human_notify_summary = ?
		WHERE task_id = ?
		  AND active = 1
		  AND human_notify_seq < ?
	`, evSeq, kind, sum, taskID, evSeq)
	if err != nil {
		return nil, err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return nil, nil
	}
	var projectID, title, nKind, nSummary string
	var subInt int
	var ackSeq, notifySeq int64
	err = tx.QueryRowContext(ctx, `
		SELECT t.project_id, t.title, h.human_subscribed, h.human_ack_seq,
		       h.human_notify_seq, h.human_notify_kind, h.human_notify_summary
		FROM human_participated_tasks h
		JOIN tasks t ON t.task_id = h.task_id
		WHERE h.task_id = ?
	`, taskID).Scan(&projectID, &title, &subInt, &ackSeq, &notifySeq, &nKind, &nSummary)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if subInt == 0 {
		return nil, nil
	}
	ev, err := emitHumanNotifyUpdatedEventTx(
		ctx, tx, taskID, projectID, title, true,
		ackSeq, notifySeq, nKind, nSummary,
		protocol.ActorSystem, "hub", time.Now().UnixMilli(),
	)
	if err != nil {
		return nil, err
	}
	return &ev, nil
}

func formatApprovalHumanNotifySummary(kind protocol.ApprovalKind, actionName, targetEnv string) string {
	if kind == protocol.ApprovalACPElicitation {
		return fmt.Sprintf("等待回答: %s", actionName)
	}
	return fmt.Sprintf("等待审批: %s（%s）", actionName, targetEnv)
}

// clearStaleActionRequiredNotifyTx reconciles an unread action_required human notification
// when an approval expires, cancels, or settles:
// - If another live pending approval remains on the active attempt, it rolls the notification
//   back to the latest remaining live approval (when the retired approval owned notifySeq).
// - Otherwise, if an earlier unread visible Say or formal Response exists after human_ack_seq,
//   it restores that unread notification; else it advances human_ack_seq and clears unread state.
func clearStaleActionRequiredNotifyTx(
	ctx context.Context,
	tx *sql.Tx,
	taskID string,
	now int64,
	events *[]protocol.EventRecord,
) error {
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return nil
	}
	if now <= 0 {
		now = time.Now().UnixMilli()
	}

	var projectID, title, nKind, nSummary string
	var subInt int
	var ackSeq, notifySeq int64
	err := tx.QueryRowContext(ctx, `
		SELECT t.project_id, t.title, h.human_subscribed, h.human_ack_seq,
		       h.human_notify_seq, h.human_notify_kind, h.human_notify_summary
		FROM human_participated_tasks h
		JOIN tasks t ON t.task_id = h.task_id
		WHERE h.task_id = ?
		  AND h.active = 1
		  AND h.human_notify_kind = 'action_required'
		  AND h.human_notify_seq > h.human_ack_seq
	`, taskID).Scan(&projectID, &title, &subInt, &ackSeq, &notifySeq, &nKind, &nSummary)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}

	var liveApprovalID, liveKind, liveActionName, liveTargetEnv string
	liveErr := tx.QueryRowContext(ctx, fmt.Sprintf(`
		SELECT ap.approval_id, ap.kind, ap.action_name, ap.target_env
		FROM approvals ap
		JOIN tasks t ON t.task_id = ap.task_id
		JOIN attempts a ON a.attempt_id = ap.attempt_id
		WHERE ap.task_id = ?
		  AND ap.attempt_id = t.active_attempt_id
		  AND a.state IN (%s)
		  AND ap.state = 'pending'
		ORDER BY ap.created_at DESC, ap.rowid DESC
		LIMIT 1
	`, protocol.SQLInClause(protocol.ActiveAttemptStates)), taskID).Scan(&liveApprovalID, &liveKind, &liveActionName, &liveTargetEnv)
	if liveErr != nil && !errors.Is(liveErr, sql.ErrNoRows) {
		return liveErr
	}

	clearedActionSeq := notifySeq
	var nextAckSeq, nextNotifySeq int64
	var nextKind, nextSummary string

	restoredLive := false
	if liveErr == nil {
		var liveReqSeq int64
		if err := tx.QueryRowContext(ctx, `
			SELECT COALESCE(MAX(seq), 0)
			FROM events
			WHERE task_id = ?
			  AND kind = ?
			  AND COALESCE(json_extract(payload_json, '$.approvalId'), '') = ?
		`, taskID, string(protocol.EventApprovalRequested), liveApprovalID).Scan(&liveReqSeq); err != nil {
			return err
		}
		liveSummary := compactOneLineSummary(
			formatApprovalHumanNotifySummary(protocol.ApprovalKind(liveKind), liveActionName, liveTargetEnv),
			220,
		)
		if liveReqSeq == 0 {
			liveReqSeq = notifySeq
		}
		if liveReqSeq == notifySeq && liveSummary == nSummary {
			return nil
		}
		if liveReqSeq > ackSeq {
			nextAckSeq = ackSeq
			nextNotifySeq = liveReqSeq
			nextKind = "action_required"
			nextSummary = liveSummary
			if _, err := tx.ExecContext(ctx, `
				UPDATE human_participated_tasks
				SET human_notify_seq = ?,
				    human_notify_kind = ?,
				    human_notify_summary = ?
				WHERE task_id = ?
			`, nextNotifySeq, nextKind, nextSummary, taskID); err != nil {
				return err
			}
			restoredLive = true
		}
	}
	if !restoredLive {
		prevSeq, prevKind, prevSummary, hasPrior, pErr := findPriorUnreadHumanNotifyTx(ctx, tx, taskID, ackSeq, clearedActionSeq)
		if pErr != nil {
			return pErr
		}
		if hasPrior {
			nextAckSeq = ackSeq
			nextNotifySeq = prevSeq
			nextKind = prevKind
			nextSummary = prevSummary
			if _, err := tx.ExecContext(ctx, `
				UPDATE human_participated_tasks
				SET human_notify_seq = ?,
				    human_notify_kind = ?,
				    human_notify_summary = ?
				WHERE task_id = ?
			`, nextNotifySeq, nextKind, nextSummary, taskID); err != nil {
				return err
			}
		} else {
			nextAckSeq = max(ackSeq, clearedActionSeq)
			nextNotifySeq = clearedActionSeq
			if _, err := tx.ExecContext(ctx, `
				UPDATE human_participated_tasks
				SET human_ack_seq = MAX(human_ack_seq, ?),
				    human_notify_kind = '',
				    human_notify_summary = ''
				WHERE task_id = ?
			`, nextAckSeq, taskID); err != nil {
				return err
			}
		}
	}

	if subInt == 0 || events == nil {
		return nil
	}
	ev, err := insertEventTx(ctx, tx, eventInsert{
		StreamID:   "global",
		ProjectID:  projectID,
		TaskID:     taskID,
		ActorKind:  protocol.ActorSystem,
		ActorID:    "hub",
		Kind:       protocol.EventTaskHumanNotifyUpdated,
		Visibility: protocol.VisibilityTimeline,
		Payload: map[string]any{
			"taskId":             taskID,
			"projectId":          projectID,
			"title":              title,
			"humanSubscribed":    true,
			"humanUnread":        nextNotifySeq > nextAckSeq,
			"humanAckSeq":        nextAckSeq,
			"humanNotifySeq":     nextNotifySeq,
			"humanNotifyKind":    nextKind,
			"humanNotifySummary": nextSummary,
			"clearedActionSeq":   clearedActionSeq,
		},
		CreatedAt: now,
	})
	if err != nil {
		return err
	}
	*events = append(*events, ev)
	return nil
}

func findPriorUnreadHumanNotifyTx(
	ctx context.Context,
	tx *sql.Tx,
	taskID string,
	afterSeq, beforeSeq int64,
) (seq int64, kind, summary string, found bool, err error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT e.seq, e.kind, COALESCE(e.attempt_id, ''), e.payload_json
		FROM events e
		LEFT JOIN attempts a ON a.attempt_id = e.attempt_id
		WHERE e.task_id = ?
		  AND e.seq > ?
		  AND e.seq < ?
		  AND COALESCE(json_extract(e.payload_json, '$.late_arrival'), 0) = 0
		  AND (a.trigger_kind IS NULL OR a.trigger_kind NOT IN ('rollover_seal', 'rollover_renew'))
		  AND (
		      (e.kind = 'acp.message_batch' AND COALESCE(json_extract(e.payload_json, '$.source'), '') = 'bus_say')
		      OR (e.kind = 'attempt.finished' AND COALESCE(json_extract(e.payload_json, '$.state'), '') = 'succeeded' AND COALESCE(json_extract(e.payload_json, '$.replyEventId'), '') != '')
		  )
		ORDER BY e.seq DESC
		LIMIT 20
	`, taskID, afterSeq, beforeSeq)
	if err != nil {
		return 0, "", "", false, err
	}
	type cand struct {
		seq       int64
		kind      string
		attemptID string
		payload   string
	}
	var cands []cand
	for rows.Next() {
		var c cand
		if err := rows.Scan(&c.seq, &c.kind, &c.attemptID, &c.payload); err != nil {
			rows.Close()
			return 0, "", "", false, err
		}
		cands = append(cands, c)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, "", "", false, err
	}
	rows.Close()

	for _, c := range cands {
		var p map[string]any
		if json.Unmarshal([]byte(c.payload), &p) != nil {
			continue
		}
		if c.kind == string(protocol.EventACPMessageBatch) {
			txt := strings.TrimSpace(stringField(p, "text"))
			if txt == "" {
				txt = strings.TrimSpace(stringField(p, "detail"))
			}
			if txt != "" {
				return c.seq, "reply", compactOneLineSummary(txt, 220), true, nil
			}
			continue
		}
		if c.kind == string(protocol.EventAttemptFinished) && c.attemptID != "" {
			detail, dErr := selectAttemptReplyDetailTx(ctx, tx, c.attemptID)
			if dErr != nil {
				return 0, "", "", false, dErr
			}
			if detail.reply.eventID != "" && !detail.reply.isBusSay && strings.TrimSpace(detail.reply.text) != "" {
				return c.seq, "completed", compactOneLineSummary(detail.reply.text, 220), true, nil
			}
		}
	}
	return 0, "", "", false, nil
}

// SetTaskHumanSubscription explicitly enables or mutes human notifications for taskID.
// Enabling on an unenrolled non-_pa task enrolls it with human_ack_seq = human_notify_seq.
func (s *Store) SetTaskHumanSubscription(
	ctx context.Context,
	taskID string,
	subscribed bool,
	actorID string,
) (protocol.TaskHumanNotifyStateResponse, *protocol.EventRecord, error) {
	var resp protocol.TaskHumanNotifyStateResponse
	var emitted *protocol.EventRecord
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return resp, nil, fmt.Errorf("%w: taskId is required", ErrInvalidInput)
	}
	if strings.TrimSpace(actorID) == "" {
		actorID = "human"
	}
	now := time.Now().UnixMilli()

	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		var projectID, title string
		var parentID sql.NullString
		var archivedAt sql.NullInt64
		if err := tx.QueryRowContext(ctx, `
			SELECT project_id, title, parent_task_id, archived_at
			FROM tasks WHERE task_id = ?
		`, taskID).Scan(&projectID, &title, &parentID, &archivedAt); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("%w: task %s", ErrNotFound, taskID)
			}
			return err
		}
		isChild := 0
		if parentID.Valid && strings.TrimSpace(parentID.String) != "" {
			isChild = 1
		}
		active := 1
		if archivedAt.Valid {
			active = 0
		}

		if subscribed {
			var maxTaskEventSeq int64
			if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq), 0) FROM events WHERE task_id = ?`, taskID).Scan(&maxTaskEventSeq); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO human_participated_tasks (
					task_id, project_id, is_child, last_human_at, last_event_seq, last_summary, hebi8_ack_seq, active,
					human_subscribed, human_ack_seq, human_notify_seq, human_notify_kind, human_notify_summary
				) VALUES (?, ?, ?, ?, 0, '', 0, ?, 1, ?, ?, '', '')
				ON CONFLICT(task_id) DO UPDATE SET
					project_id = excluded.project_id,
					is_child = excluded.is_child,
					active = excluded.active,
					human_subscribed = 1,
					human_notify_seq = CASE
						WHEN human_participated_tasks.human_subscribed = 0 THEN MAX(human_participated_tasks.human_notify_seq, ?)
						ELSE human_participated_tasks.human_notify_seq
					END,
					human_ack_seq = CASE
						WHEN human_participated_tasks.human_subscribed = 0 THEN MAX(human_participated_tasks.human_ack_seq, human_participated_tasks.human_notify_seq, ?)
						ELSE MAX(human_participated_tasks.human_ack_seq, human_participated_tasks.human_notify_seq)
					END
			`, taskID, projectID, isChild, now, active, maxTaskEventSeq, maxTaskEventSeq, maxTaskEventSeq, maxTaskEventSeq); err != nil {
				return err
			}
		} else {
			if _, err := tx.ExecContext(ctx, `
				UPDATE human_participated_tasks
				SET human_subscribed = 0
				WHERE task_id = ?
			`, taskID); err != nil {
				return err
			}
		}

		var subInt int
		var ackSeq, notifySeq int64
		var nKind, nSummary string
		rowErr := tx.QueryRowContext(ctx, `
			SELECT human_subscribed, human_ack_seq, human_notify_seq, human_notify_kind, human_notify_summary
			FROM human_participated_tasks
			WHERE task_id = ?
		`, taskID).Scan(&subInt, &ackSeq, &notifySeq, &nKind, &nSummary)
		if rowErr != nil && !errors.Is(rowErr, sql.ErrNoRows) {
			return rowErr
		}

		resp = protocol.TaskHumanNotifyStateResponse{
			TaskID:             taskID,
			HumanSubscribed:    subInt != 0,
			HumanUnread:        subInt != 0 && notifySeq > ackSeq,
			HumanAckSeq:        ackSeq,
			HumanNotifySeq:     notifySeq,
			HumanNotifyKind:    nKind,
			HumanNotifySummary: nSummary,
		}
		ev, evErr := emitHumanNotifyUpdatedEventTx(
			ctx, tx, taskID, projectID, title, resp.HumanSubscribed,
			resp.HumanAckSeq, resp.HumanNotifySeq, resp.HumanNotifyKind, resp.HumanNotifySummary,
			protocol.ActorHuman, actorID, now,
		)
		if evErr != nil {
			return evErr
		}
		emitted = &ev
		return nil
	})
	return resp, emitted, err
}

// AckTaskHumanNotify monotonically advances human_ack_seq for taskID without modifying hebi8_ack_seq.
// When upToSeq <= 0, advances to MAX(last_event_seq, human_notify_seq).
func (s *Store) AckTaskHumanNotify(
	ctx context.Context,
	taskID string,
	upToSeq int64,
	actorID string,
) (protocol.TaskHumanNotifyStateResponse, *protocol.EventRecord, error) {
	var resp protocol.TaskHumanNotifyStateResponse
	var emitted *protocol.EventRecord
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return resp, nil, fmt.Errorf("%w: taskId is required", ErrInvalidInput)
	}
	if strings.TrimSpace(actorID) == "" {
		actorID = "human"
	}
	now := time.Now().UnixMilli()

	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		var projectID, title string
		if err := tx.QueryRowContext(ctx, `SELECT project_id, title FROM tasks WHERE task_id = ?`, taskID).Scan(&projectID, &title); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("%w: task %s", ErrNotFound, taskID)
			}
			return err
		}

		var subInt int
		var lastEventSeq, ackSeq, notifySeq int64
		var nKind, nSummary string
		rowErr := tx.QueryRowContext(ctx, `
			SELECT human_subscribed, last_event_seq, human_ack_seq, human_notify_seq, human_notify_kind, human_notify_summary
			FROM human_participated_tasks
			WHERE task_id = ?
		`, taskID).Scan(&subInt, &lastEventSeq, &ackSeq, &notifySeq, &nKind, &nSummary)
		if errors.Is(rowErr, sql.ErrNoRows) {
			resp = protocol.TaskHumanNotifyStateResponse{TaskID: taskID}
			return nil
		}
		if rowErr != nil {
			return rowErr
		}

		ceilSeq := max(lastEventSeq, notifySeq)
		target := ceilSeq
		if upToSeq > 0 && upToSeq < target {
			target = upToSeq
		}
		changed := false
		if target > ackSeq {
			if _, err := tx.ExecContext(ctx, `
				UPDATE human_participated_tasks
				SET human_ack_seq = MAX(human_ack_seq, ?)
				WHERE task_id = ? AND human_ack_seq < ?
			`, target, taskID, target); err != nil {
				return err
			}
			ackSeq = target
			changed = true
		}

		resp = protocol.TaskHumanNotifyStateResponse{
			TaskID:             taskID,
			HumanSubscribed:    subInt != 0,
			HumanUnread:        subInt != 0 && notifySeq > ackSeq,
			HumanAckSeq:        ackSeq,
			HumanNotifySeq:     notifySeq,
			HumanNotifyKind:    nKind,
			HumanNotifySummary: nSummary,
		}
		if changed {
			ev, evErr := emitHumanNotifyUpdatedEventTx(
				ctx, tx, taskID, projectID, title, resp.HumanSubscribed,
				resp.HumanAckSeq, resp.HumanNotifySeq, resp.HumanNotifyKind, resp.HumanNotifySummary,
				protocol.ActorHuman, actorID, now,
			)
			if evErr != nil {
				return evErr
			}
			emitted = &ev
		}
		return nil
	})
	return resp, emitted, err
}

// touchHumanParticipatedEventTx advances last_event_seq and compact summary ONLY for tasks
// already enrolled in human_participated_tasks (never auto-enrolls untouched background children).
func touchHumanParticipatedEventTx(ctx context.Context, tx *sql.Tx, taskID string, evSeq int64, summary string) error {
	taskID = strings.TrimSpace(taskID)
	if taskID == "" || evSeq <= 0 {
		return nil
	}
	sum := compactOneLineSummary(summary, 320)
	_, err := tx.ExecContext(ctx, `
		UPDATE human_participated_tasks
		SET last_event_seq = MAX(last_event_seq, ?),
		    last_summary = CASE WHEN ? != '' THEN ? ELSE last_summary END
		WHERE task_id = ?
	`, evSeq, sum, sum, taskID)
	return err
}

func buildAttemptFinishedParticipatedSummaryTx(ctx context.Context, tx *sql.Tx, att AttemptRecord, newState protocol.AttemptState, detail, answer string) string {
	detail = compactOneLineSummary(detail, 240)
	switch newState {
	case protocol.AttemptSucceeded:
		if reply := compactOneLineSummary(answer, 220); reply != "" {
			return reply
		}
		if att.OutputDeliveryID != "" {
			var dlvSummary string
			if err := tx.QueryRowContext(ctx, `SELECT COALESCE(summary, '') FROM deliveries WHERE delivery_id = ?`, att.OutputDeliveryID).Scan(&dlvSummary); err == nil {
				if s := compactOneLineSummary(dlvSummary, 220); s != "" {
					return fmt.Sprintf("交付 %s: %s", att.OutputDeliveryID, s)
				}
			}
			return fmt.Sprintf("已完成并发布交付 %s", att.OutputDeliveryID)
		}
		return "已完成本轮执行"
	case protocol.AttemptNeedsVerification:
		if detail != "" {
			return "待核对现场: " + detail
		}
		return "待人工核对现场"
	case protocol.AttemptFailed, protocol.AttemptExpired:
		if detail != "" {
			return "执行失败: " + detail
		}
		return "执行失败"
	case protocol.AttemptCancelled:
		if detail != "" {
			return "已取消: " + detail
		}
		return "已取消"
	default:
		return detail
	}
}

// GetHumanParticipatedTask returns the participation record for taskID if eligible for Hebi8 Inbox.
func (s *Store) GetHumanParticipatedTask(ctx context.Context, taskID string) (protocol.Hebi8InboxItem, bool, error) {
	var out protocol.Hebi8InboxItem
	var found bool
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return out, false, nil
	}
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		var isChildInt int
		var parentID, latestDlv sql.NullString
		var stateStr string
		err := tx.QueryRowContext(ctx, `
			SELECT h.task_id, h.project_id, t.title, h.is_child, t.parent_task_id,
			       t.state, t.latest_delivery_id, h.last_summary, h.last_event_seq,
			       h.hebi8_ack_seq, h.last_human_at
			FROM human_participated_tasks h
			JOIN tasks t ON t.task_id = h.task_id
			WHERE h.task_id = ? AND `+hebi8InboxEligibleWhereSQL, taskID, protocol.PAProjectID).Scan(
			&out.TaskID, &out.ProjectID, &out.Title, &isChildInt, &parentID,
			&stateStr, &latestDlv, &out.LastSummary, &out.LastEventSeq,
			&out.Hebi8AckSeq, &out.LastHumanAt,
		)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		out.IsChild = isChildInt != 0
		if parentID.Valid {
			out.ParentTaskID = strings.TrimSpace(parentID.String)
		}
		out.State = protocol.TaskState(stateStr)
		if latestDlv.Valid {
			out.LatestDeliveryID = strings.TrimSpace(latestDlv.String)
		}
		found = true
		return nil
	})
	return out, found, err
}

// ListHebi8Inbox returns eligible top-level subscribed/watched/feed sessions and open bus safety alerts
// in one read transaction, sharing the exact hebi8InboxEligibleWhereSQL predicate with activity summary & ACK.
func (s *Store) ListHebi8Inbox(ctx context.Context, unreadOnly bool) (protocol.Hebi8InboxResponse, error) {
	resp := protocol.Hebi8InboxResponse{Items: []protocol.Hebi8InboxItem{}}
	cte := `WITH eligible AS (
		SELECT h.task_id, h.project_id, t.title, h.is_child, t.parent_task_id,
		       t.state, t.latest_delivery_id, h.last_summary, h.last_event_seq,
		       h.hebi8_ack_seq, h.last_human_at,
		       CASE WHEN h.last_event_seq > h.hebi8_ack_seq THEN 0 ELSE 1 END AS is_read,
		       CASE
		           WHEN t.state IN ('waiting_approval', 'waiting_resource', 'failed') THEN 0
		           WHEN EXISTS (SELECT 1 FROM wakeup_edges e WHERE e.from_task_id = h.task_id AND e.kind = 'delegation' AND e.state = 'fired') THEN 1
		           WHEN t.state = 'in_review' AND COALESCE(t.latest_delivery_id, '') != '' THEN 2
		           WHEN t.state = 'in_review' THEN 3
		           ELSE 4
		       END AS prio_rank
		FROM human_participated_tasks h JOIN tasks t ON t.task_id = h.task_id
		WHERE ` + hebi8InboxEligibleWhereSQL + ` AND h.last_event_seq > 0
	)`
	cols := `SELECT task_id, project_id, title, is_child, parent_task_id, state, latest_delivery_id, last_summary, last_event_seq, hebi8_ack_seq, last_human_at`
	query := cte + cols + ` FROM eligible WHERE is_read = 0 ORDER BY prio_rank ASC, last_event_seq DESC, last_human_at DESC`
	if !unreadOnly {
		query = fmt.Sprintf(cte+`, selected AS (
			SELECT * FROM eligible WHERE is_read = 0
			UNION ALL
			SELECT * FROM (SELECT * FROM eligible WHERE is_read = 1 ORDER BY last_event_seq DESC, last_human_at DESC LIMIT %d)
		) `+cols+` FROM selected ORDER BY is_read ASC, prio_rank ASC, last_event_seq DESC, last_human_at DESC`, hebi8InboxReadLimit)
	}
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, query, protocol.PAProjectID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var it protocol.Hebi8InboxItem
			var isChildInt int
			var parentID, latestDlv sql.NullString
			var stateStr string
			if err := rows.Scan(&it.TaskID, &it.ProjectID, &it.Title, &isChildInt, &parentID, &stateStr, &latestDlv, &it.LastSummary, &it.LastEventSeq, &it.Hebi8AckSeq, &it.LastHumanAt); err != nil {
				return err
			}
			it.IsChild = isChildInt != 0
			if parentID.Valid {
				it.ParentTaskID = strings.TrimSpace(parentID.String)
			}
			it.State = protocol.TaskState(stateStr)
			if latestDlv.Valid {
				it.LatestDeliveryID = strings.TrimSpace(latestDlv.String)
			}
			if it.LastEventSeq > resp.MaxEventSeq {
				resp.MaxEventSeq = it.LastEventSeq
			}
			if it.LastEventSeq > it.Hebi8AckSeq {
				resp.UnreadCount++
			}
			resp.Items = append(resp.Items, it)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		alerts, err := listOpenBusAlertsTx(ctx, tx)
		if err != nil {
			return err
		}
		resp.Alerts = alerts
		return nil
	})
	return resp, err
}

// ackHebi8InboxShownMapTx atomically advances hebi8_ack_seq ONLY for the exact (taskId -> shownSeq)
// items rendered into a Hebi8 attempt's <hebi8_participated_inbox> block (using MIN(last_event_seq, shownSeq)
// so concurrent H+1 updates and budget-folded omitted tasks remain unread).
// The returned maximum bounds the mirror scan. Only per-task ACKs authorize consumption.
func ackHebi8InboxShownMapTx(ctx context.Context, tx *sql.Tx, shown map[string]int64) (int64, error) {
	if len(shown) == 0 {
		return 0, nil
	}
	ids := make([]string, 0, len(shown))
	for rawID, seq := range shown {
		id := strings.TrimSpace(rawID)
		if id != "" && seq > 0 {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return 0, nil
	}
	sort.Strings(ids)
	var maxAcked int64
	for _, taskID := range ids {
		seq := shown[taskID]
		if _, err := tx.ExecContext(ctx, `
			UPDATE human_participated_tasks
			SET hebi8_ack_seq = MAX(hebi8_ack_seq, MIN(last_event_seq, ?))
			WHERE task_id = ?
			  AND active = 1
			  AND last_event_seq > hebi8_ack_seq
			  AND hebi8_ack_seq < ?
		`, seq, taskID, seq); err != nil {
			return 0, err
		}
		if seq > maxAcked {
			maxAcked = seq
		}
	}
	if maxAcked <= 0 {
		return 0, nil
	}
	return maxHebi8AckSeqTx(ctx, tx)
}

// A later partial ACK can unblock items already acknowledged on an earlier pass.
// The maximum is a scan limit, not a contiguous cursor in busd's item order.
func maxHebi8AckSeqTx(ctx context.Context, tx *sql.Tx) (int64, error) {
	var seq int64
	err := tx.QueryRowContext(ctx, `
		SELECT COALESCE(MAX(h.hebi8_ack_seq), 0)
		FROM human_participated_tasks h JOIN tasks t ON t.task_id = h.task_id
		WHERE `+hebi8InboxEligibleWhereSQL, protocol.PAProjectID).Scan(&seq)
	return seq, err
}

// Hebi8InboxAckWatermarks includes zero for active eligible tasks never read. Missing tasks
// have left the inbox and their old mirror entries no longer block the cursor.
func (s *Store) Hebi8InboxAckWatermarks(ctx context.Context) (map[string]int64, error) {
	acked := make(map[string]int64)
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			SELECT h.task_id, h.hebi8_ack_seq
			FROM human_participated_tasks h JOIN tasks t ON t.task_id = h.task_id
			WHERE `+hebi8InboxEligibleWhereSQL, protocol.PAProjectID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			var seq int64
			if err := rows.Scan(&id, &seq); err != nil {
				return err
			}
			acked[id] = seq
		}
		return rows.Err()
	})
	return acked, err
}

// AckHebi8Inbox atomically advances hebi8_ack_seq for participated tasks up to req.UpToSeq
// (using MIN(last_event_seq, upToSeq) so concurrent H+1 events are never swallowed) and/or
// for explicit req.TaskIDs. Unbounded full-inbox ack requires req.All == true when both
// UpToSeq <= 0 and TaskIDs are empty.
func (s *Store) AckHebi8Inbox(ctx context.Context, req protocol.Hebi8InboxAckRequest) (protocol.Hebi8InboxAckResponse, error) {
	resp, _, err := s.AckHebi8InboxWithEvent(ctx, req, protocol.ActorSystem, string(protocol.ActorSystem))
	return resp, err
}

// AckHebi8InboxWithEvent atomically acknowledges Hebi8 inbox watermarks and appends
// EventHebi8InboxAcked inside the same SQLite transaction for post-commit broadcast.
func (s *Store) AckHebi8InboxWithEvent(ctx context.Context, req protocol.Hebi8InboxAckRequest, actorKind protocol.ActorKind, actorID string) (protocol.Hebi8InboxAckResponse, *protocol.EventRecord, error) {
	var resp protocol.Hebi8InboxAckResponse
	var evPtr *protocol.EventRecord
	resp.UpToSeq = req.UpToSeq

	var cleanTaskIDs []string
	for _, raw := range req.TaskIDs {
		if id := strings.TrimSpace(raw); id != "" {
			cleanTaskIDs = append(cleanTaskIDs, id)
		}
	}
	cleanTaskIDs = dedupeStrings(cleanTaskIDs)

	if req.UpToSeq <= 0 && len(cleanTaskIDs) == 0 && !req.All {
		return resp, nil, fmt.Errorf("%w: upToSeq > 0, taskIds, or all=true is required", ErrInvalidInput)
	}

	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		var totalAcked int64
		if len(cleanTaskIDs) > 0 {
			ph := sqlPlaceholders(len(cleanTaskIDs))
			if req.UpToSeq > 0 {
				args := make([]any, 0, len(cleanTaskIDs)+2)
				args = append(args, req.UpToSeq, req.UpToSeq)
				args = append(args, toAnySlice(cleanTaskIDs)...)
				r, err := tx.ExecContext(ctx, fmt.Sprintf(`
					UPDATE human_participated_tasks
					SET hebi8_ack_seq = MAX(hebi8_ack_seq, MIN(last_event_seq, ?))
					WHERE active = 1
					  AND last_event_seq > hebi8_ack_seq
					  AND hebi8_ack_seq < ?
					  AND task_id IN (%s)
				`, ph), args...)
				if err != nil {
					return err
				}
				n, _ := r.RowsAffected()
				totalAcked += n
			} else {
				args := toAnySlice(cleanTaskIDs)
				r, err := tx.ExecContext(ctx, fmt.Sprintf(`
					UPDATE human_participated_tasks
					SET hebi8_ack_seq = last_event_seq
					WHERE active = 1
					  AND last_event_seq > hebi8_ack_seq
					  AND task_id IN (%s)
				`, ph), args...)
				if err != nil {
					return err
				}
				n, _ := r.RowsAffected()
				totalAcked += n
			}
		} else if req.UpToSeq > 0 {
			r, err := tx.ExecContext(ctx, `
				UPDATE human_participated_tasks
				SET hebi8_ack_seq = MAX(hebi8_ack_seq, MIN(last_event_seq, ?))
				WHERE active = 1
				  AND last_event_seq > hebi8_ack_seq
				  AND hebi8_ack_seq < ?
				  AND task_id IN (
				      SELECT h.task_id FROM human_participated_tasks h JOIN tasks t ON t.task_id = h.task_id
				      WHERE `+hebi8InboxEligibleWhereSQL+`
				  )
			`, req.UpToSeq, req.UpToSeq, protocol.PAProjectID)
			if err != nil {
				return err
			}
			n, _ := r.RowsAffected()
			totalAcked += n
		} else {
			r, err := tx.ExecContext(ctx, `
				UPDATE human_participated_tasks
				SET hebi8_ack_seq = last_event_seq
				WHERE active = 1
				  AND last_event_seq > hebi8_ack_seq
				  AND task_id IN (
				      SELECT h.task_id FROM human_participated_tasks h JOIN tasks t ON t.task_id = h.task_id
				      WHERE `+hebi8InboxEligibleWhereSQL+`
				  )
			`, protocol.PAProjectID)
			if err != nil {
				return err
			}
			n, _ := r.RowsAffected()
			totalAcked += n
		}

		resp.AckedCount = int(totalAcked)
		if err := tx.QueryRowContext(ctx, `
			SELECT COUNT(*)
			FROM human_participated_tasks h
			JOIN tasks t ON t.task_id = h.task_id
			WHERE `+hebi8InboxEligibleWhereSQL+`
			  AND h.last_event_seq > h.hebi8_ack_seq
		`, protocol.PAProjectID).Scan(&resp.UnreadCount); err != nil {
			return err
		}
		maxAcked, err := maxHebi8AckSeqTx(ctx, tx)
		if err != nil {
			return err
		}
		switch {
		case len(cleanTaskIDs) > 0:
			resp.UpToSeq = maxAcked
		case req.UpToSeq <= 0 && req.All:
			// Snapshot-bounded full ack: capture MAX(events.seq) inside this BEGIN IMMEDIATE tx
			// so post-commit concurrent events are never consumed by subsequent busd pagination.
			var txMaxEventSeq int64
			if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq), 0) FROM events`).Scan(&txMaxEventSeq); err != nil {
				return err
			}
			if maxAcked > txMaxEventSeq {
				txMaxEventSeq = maxAcked
			}
			resp.UpToSeq = txMaxEventSeq
		default:
			// A batch can unblock a previous row ACK even when H+1 is still unread.
			resp.UpToSeq = max(req.UpToSeq, maxAcked)
		}
		if actorKind == "" {
			actorKind = protocol.ActorSystem
		}
		if strings.TrimSpace(actorID) == "" {
			actorID = string(actorKind)
		}
		ev, evErr := insertEventTx(ctx, tx, eventInsert{
			StreamID:   "global",
			ActorKind:  actorKind,
			ActorID:    actorID,
			Kind:       protocol.EventHebi8InboxAcked,
			Visibility: protocol.VisibilityTimeline,
			Payload: map[string]any{
				"all":      req.All,
				"taskIds":  cleanTaskIDs,
				"ackedSeq": resp.UpToSeq,
				"acked":    resp.AckedCount,
			},
			CreatedAt: time.Now().UnixMilli(),
		})
		if evErr != nil {
			return evErr
		}
		evPtr = &ev
		return nil
	})
	return resp, evPtr, err
}

// GetHebi8MainTaskID returns the persisted main Hebi8 task ID if configured.
func (s *Store) GetHebi8MainTaskID(ctx context.Context) (string, error) {
	raw, ok, err := s.GetHubSetting(ctx, hebi8MainTaskSettingKey)
	if err != nil || !ok {
		return "", err
	}
	var doc struct {
		TaskID string `json:"taskId"`
	}
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		return "", nil
	}
	return strings.TrimSpace(doc.TaskID), nil
}

// EnsureHebi8MainTask returns the workspace's single Hebi8 main task (under virtual project _pa).
// Priority:
//  1. Existing non-archived _pa task pinned in hub_settings["hebi8_main_task_id"].
//  2. Most recently updated non-archived _pa task (adopted as main task and saved).
//  3. Newly initialized idle _pa task ready for immediate conversation.
func (s *Store) EnsureHebi8MainTask(ctx context.Context, preferredAdapter protocol.Adapter) (protocol.TaskSummary, *protocol.EventRecord, error) {
	var out protocol.TaskSummary
	var emitted *protocol.EventRecord
	now := time.Now().UnixMilli()
	if preferredAdapter == "" || !protocol.SessionAdapter(preferredAdapter).IsValid() {
		preferredAdapter = protocol.AdapterAgy
	}

	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		if err := ensureScratchProjectTx(ctx, tx, now); err != nil {
			return err
		}

		// 1. Check persisted hebi8_main_task_id
		var rawSetting string
		if err := tx.QueryRowContext(ctx, `SELECT value_json FROM hub_settings WHERE key = ?`, hebi8MainTaskSettingKey).Scan(&rawSetting); err == nil {
			var doc struct {
				TaskID string `json:"taskId"`
			}
			if json.Unmarshal([]byte(rawSetting), &doc) == nil && strings.TrimSpace(doc.TaskID) != "" {
				var tid string
				err := tx.QueryRowContext(ctx, `
					SELECT task_id FROM tasks
					WHERE task_id = ? AND project_id = ? AND archived_at IS NULL
				`, strings.TrimSpace(doc.TaskID), protocol.PAProjectID).Scan(&tid)
				if err == nil {
					if err := ensureHebi8HumanNotifyRowTx(ctx, tx, tid, now); err != nil {
						return err
					}
					task, loadErr := loadTaskSummaryTx(ctx, tx, tid)
					if loadErr != nil {
						return loadErr
					}
					out = task
					return nil
				}
			}
		}

		// 2. Adopt most recent non-archived top-level _pa task if any exists
		var existingID string
		err := tx.QueryRowContext(ctx, `
			SELECT task_id FROM tasks
			WHERE project_id = ? AND archived_at IS NULL AND (parent_task_id IS NULL OR parent_task_id = '')
			ORDER BY updated_at DESC, created_at DESC
			LIMIT 1
		`, protocol.PAProjectID).Scan(&existingID)
		if err == nil && existingID != "" {
			if err := saveHebi8MainTaskIDTx(ctx, tx, existingID, now); err != nil {
				return err
			}
			if err := ensureHebi8HumanNotifyRowTx(ctx, tx, existingID, now); err != nil {
				return err
			}
			task, loadErr := loadTaskSummaryTx(ctx, tx, existingID)
			if loadErr != nil {
				return loadErr
			}
			out = task
			return nil
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}

		// 3. Create a clean idle Hebi8 main task (no initial attempt yet; ready to chat immediately)
		taskID := newID("tsk")
		cfgJSON, _ := json.Marshal(map[string]string{"mode": "auto"})
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO tasks (
				task_id, project_id, parent_task_id, title, goal,
				required_capability, required_resources, preferred_adapter, desired_config_json,
				state, created_by, version, created_at, updated_at
			) VALUES (?, ?, NULL, ?, '', 'primary-dev', '[]', ?, ?, 'done', 'human', 1, ?, ?)
		`, taskID, protocol.PAProjectID, "Hebi8", string(preferredAdapter), string(cfgJSON), now, now); err != nil {
			return fmt.Errorf("insert hebi8 main task: %w", err)
		}

		if err := saveHebi8MainTaskIDTx(ctx, tx, taskID, now); err != nil {
			return err
		}

		ev, err := insertEventTx(ctx, tx, eventInsert{
			StreamID:   "task:" + taskID,
			ProjectID:  protocol.PAProjectID,
			TaskID:     taskID,
			ActorKind:  protocol.ActorSystem,
			ActorID:    "hebi8",
			Kind:       protocol.EventTaskCreated,
			Visibility: protocol.VisibilityTimeline,
			Payload: map[string]any{
				"title":              "Hebi8",
				"goal":               "",
				"requiredCapability": "primary-dev",
				"adapter":            preferredAdapter,
				"hebi8Main":          true,
			},
			CreatedAt: now,
		})
		if err != nil {
			return err
		}
		emitted = &ev

		if err := ensureHebi8HumanNotifyRowTx(ctx, tx, taskID, now); err != nil {
			return err
		}
		task, loadErr := loadTaskSummaryTx(ctx, tx, taskID)
		if loadErr != nil {
			return loadErr
		}
		out = task
		return nil
	})
	return out, emitted, err
}

func ensureHebi8HumanNotifyRowTx(ctx context.Context, tx *sql.Tx, taskID string, now int64) error {
	var maxSeq int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq), 0) FROM events WHERE task_id = ?`, taskID).Scan(&maxSeq); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `
		INSERT OR IGNORE INTO human_participated_tasks (
			task_id, project_id, is_child, last_human_at, last_event_seq, last_summary, hebi8_ack_seq, active,
			human_subscribed, human_ack_seq, human_notify_seq, human_notify_kind, human_notify_summary
		) VALUES (?, ?, 0, ?, ?, '', ?, 1, 1, ?, ?, '', '')
	`, taskID, protocol.PAProjectID, now, maxSeq, maxSeq, maxSeq, maxSeq)
	return err
}

// ShouldAutoFoldIdleHebi8 reports whether the Hebi8 main task has been completely idle for at least
// idleAfterMs (past prompt KV cache TTL) with active-session context usage >= minUsedTokens,
// zero active/non-terminal/unverified attempts, zero queued inputs, and zero pending approvals.
func (s *Store) ShouldAutoFoldIdleHebi8(ctx context.Context, nowMs, idleAfterMs, minUsedTokens int64) (bool, error) {
	if nowMs <= 0 || idleAfterMs <= 0 || minUsedTokens <= 0 {
		return false, nil
	}
	var eligible bool
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		var mainTaskID string
		var rawSetting string
		if err := tx.QueryRowContext(ctx, `SELECT value_json FROM hub_settings WHERE key = ?`, hebi8MainTaskSettingKey).Scan(&rawSetting); err == nil {
			var doc struct {
				TaskID string `json:"taskId"`
			}
			if json.Unmarshal([]byte(rawSetting), &doc) == nil {
				mainTaskID = strings.TrimSpace(doc.TaskID)
			}
		}
		if mainTaskID == "" {
			_ = tx.QueryRowContext(ctx, `
				SELECT task_id FROM tasks
				WHERE project_id = ? AND archived_at IS NULL AND (parent_task_id IS NULL OR parent_task_id = '')
				ORDER BY updated_at DESC, created_at DESC
				LIMIT 1
			`, protocol.PAProjectID).Scan(&mainTaskID)
		}
		if mainTaskID == "" {
			return nil
		}

		var state string
		var activeAtt, pendingSteer sql.NullString
		var archivedAt sql.NullInt64
		err := tx.QueryRowContext(ctx, `
			SELECT state, active_attempt_id, archived_at, pending_steer_input_id
			FROM tasks
			WHERE task_id = ? AND project_id = ?
		`, mainTaskID, protocol.PAProjectID).Scan(&state, &activeAtt, &archivedAt, &pendingSteer)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if archivedAt.Valid ||
			(activeAtt.Valid && strings.TrimSpace(activeAtt.String) != "") ||
			(pendingSteer.Valid && strings.TrimSpace(pendingSteer.String) != "") {
			return nil
		}
		switch protocol.TaskState(state) {
		case protocol.TaskStateQueued, protocol.TaskStateRunning, protocol.TaskStateWaitingApproval, protocol.TaskStateWaitingResource:
			return nil
		}

		var queuedInputs int
		if err := tx.QueryRowContext(ctx, `
			SELECT COUNT(*) FROM task_pending_inputs WHERE task_id = ? AND state = 'queued'
		`, mainTaskID).Scan(&queuedInputs); err != nil || queuedInputs > 0 {
			return err
		}
		var pendingApprovals int
		if err := tx.QueryRowContext(ctx, `
			SELECT COUNT(*) FROM approvals WHERE task_id = ? AND state = 'pending'
		`, mainTaskID).Scan(&pendingApprovals); err != nil || pendingApprovals > 0 {
			return err
		}

		st, err := loadHebi8RolloverStateTx(ctx, tx)
		if err != nil {
			return err
		}

		var latestNo int
		var latestState string
		err = tx.QueryRowContext(ctx, `
			SELECT attempt_no, state
			FROM attempts
			WHERE task_id = ?
			ORDER BY attempt_no DESC
			LIMIT 1
		`, mainTaskID).Scan(&latestNo, &latestState)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if latestNo <= st.LastFoldedAttemptNo {
			return nil
		}
		switch protocol.AttemptState(latestState) {
		case protocol.AttemptSucceeded, protocol.AttemptFailed, protocol.AttemptExpired, protocol.AttemptCancelled:
			// Terminal and safe to archive (AttemptNeedsVerification is intentionally excluded).
		default:
			return nil
		}

		var nonTerminalCount int
		if err := tx.QueryRowContext(ctx, fmt.Sprintf(`
			SELECT COUNT(*) FROM attempts WHERE task_id = ? AND state IN (%s)
		`, protocol.SQLInClause(protocol.ActiveAttemptStates)), mainTaskID).Scan(&nonTerminalCount); err != nil || nonTerminalCount > 0 {
			return err
		}

		var maxAttTs, maxInputTs int64
		if err := tx.QueryRowContext(ctx, `
			SELECT COALESCE(MAX(COALESCE(finished_at, started_at)), 0) FROM attempts WHERE task_id = ?
		`, mainTaskID).Scan(&maxAttTs); err != nil {
			return err
		}
		if err := tx.QueryRowContext(ctx, `
			SELECT COALESCE(MAX(created_at), 0) FROM task_context_inputs WHERE task_id = ?
		`, mainTaskID).Scan(&maxInputTs); err != nil {
			return err
		}

		cu, err := loadTaskLatestContextUsageTx(ctx, tx, mainTaskID)
		if err != nil || cu == nil || cu.Used < minUsedTokens {
			return err
		}

		lastActiveMs := max(maxAttTs, maxInputTs, st.UpdatedAt, cu.UpdatedAt)
		if lastActiveMs <= 0 || nowMs-lastActiveMs < idleAfterMs {
			return nil
		}
		eligible = true
		return nil
	})
	return eligible, err
}

func saveHebi8MainTaskIDTx(ctx context.Context, tx *sql.Tx, taskID string, now int64) error {
	raw, err := json.Marshal(map[string]any{
		"taskId":    taskID,
		"updatedAt": now,
	})
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `
		INSERT INTO hub_settings (key, value_json, updated_at)
		VALUES (?, ?, ?)
		ON CONFLICT(key) DO UPDATE SET value_json = excluded.value_json, updated_at = excluded.updated_at
	`, hebi8MainTaskSettingKey, string(raw), now)
	return err
}

// LockTaskAgentSessions invalidates all existing agent_sessions for taskID so the very next
// attempt MUST open a brand-new underlying ACP session (NewSession instead of resume).
func (s *Store) LockTaskAgentSessions(ctx context.Context, taskID string) ([]AgentSessionRecord, error) {
	now := time.Now().UnixMilli()
	var closed []AgentSessionRecord
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			SELECT wb_session_id, task_id, project_id, machine_id, adapter,
			       COALESCE(provider_session_id, ''), cwd, desired_config_json,
			       runtime_state, locked, last_activity_at, created_at
			FROM agent_sessions
			WHERE task_id = ? AND (locked = 0 OR runtime_state != 'dead' OR provider_session_id IS NOT NULL)
		`, taskID)
		if err != nil {
			return err
		}
		for rows.Next() {
			var rec AgentSessionRecord
			var adp, rstate string
			var locked int
			if err := rows.Scan(
				&rec.WBSessionID, &rec.TaskID, &rec.ProjectID, &rec.MachineID, &adp,
				&rec.ProviderSessionID, &rec.CWD, &rec.DesiredConfigJSON,
				&rstate, &locked, &rec.LastActivityAt, &rec.CreatedAt,
			); err != nil {
				rows.Close()
				return err
			}
			rec.Adapter = protocol.SessionAdapter(adp)
			rec.RuntimeState = protocol.SessionRuntimeState(rstate)
			rec.Locked = locked != 0
			closed = append(closed, rec)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()

		if _, err := tx.ExecContext(ctx, `
			UPDATE agent_sessions
			SET locked = 1, runtime_state = 'dead', provider_session_id = NULL,
			    closed_at = COALESCE(closed_at, ?), last_activity_at = ?
			WHERE task_id = ?
		`, now, now, taskID); err != nil {
			return fmt.Errorf("lock agent_sessions for task %s: %w", taskID, err)
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE attempts
			SET error_code = 'RUNNER_LEASE_LOST', wave2_settled = 1
			WHERE task_id = ? AND state = 'expired' AND error_code = ?
		`, taskID, provisionalExpiredErrorCode); err != nil {
			return fmt.Errorf("finalize provisional expiry on session lock %s: %w", taskID, err)
		}
		return nil
	})
	return closed, err
}

// EmitHebi8FoldedEvent appends a timeline divider event (hebi8.folded) to the Hebi8 main task stream.
func (s *Store) EmitHebi8FoldedEvent(ctx context.Context, taskID, endAttemptID string, payload map[string]any) (protocol.EventRecord, error) {
	var ev protocol.EventRecord
	now := time.Now().UnixMilli()
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		var err error
		ev, err = insertEventTx(ctx, tx, eventInsert{
			StreamID:   "task:" + taskID,
			ProjectID:  protocol.PAProjectID,
			TaskID:     taskID,
			AttemptID:  endAttemptID,
			ActorKind:  protocol.ActorSystem,
			ActorID:    "hebi8",
			Kind:       protocol.EventHebi8Folded,
			Visibility: protocol.VisibilityTimeline,
			Payload:    payload,
			CreatedAt:  now,
		})
		return err
	})
	return ev, err
}

// CommitHebi8FoldParams specifies the parameters for atomically committing one Fold-Rollover boundary.
type CommitHebi8FoldParams struct {
	TaskID           string
	SegmentID        string
	CommittedNodeIDs []string
	EndAttemptID     string
	EndAttemptNo     int
	ExpectedPrevNo   int
	EventPayload     map[string]any
	BeforeCommitHook func() error
}

// CommitHebi8FoldResult returns the committed rollover state, locked sessions to close on runners, and emitted event.
type CommitHebi8FoldResult struct {
	State          Hebi8RolloverState
	ClosedSessions []AgentSessionRecord
	Event          protocol.EventRecord
}

// CommitHebi8Fold atomically verifies task idleness & watermark, advances hebi8_rollover_state,
// locks/kills all prior agent_sessions, and appends hebi8.folded inside ONE BEGIN IMMEDIATE tx.
func (s *Store) CommitHebi8Fold(ctx context.Context, p CommitHebi8FoldParams) (CommitHebi8FoldResult, error) {
	var res CommitHebi8FoldResult
	now := time.Now().UnixMilli()
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		var projectID string
		var activeAtt sql.NullString
		var archivedAt sql.NullInt64
		err := tx.QueryRowContext(ctx, `
			SELECT project_id, active_attempt_id, archived_at
			FROM tasks WHERE task_id = ?
		`, p.TaskID).Scan(&projectID, &activeAtt, &archivedAt)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: task %s", ErrNotFound, p.TaskID)
		}
		if err != nil {
			return err
		}
		if archivedAt.Valid {
			return fmt.Errorf("%w: task %s", ErrTaskArchived, p.TaskID)
		}
		if activeAtt.Valid && activeAtt.String != "" {
			return fmt.Errorf("%w: task %s has active attempt %s", ErrTaskActive, p.TaskID, activeAtt.String)
		}

		// Ensure no newer attempt was created concurrently after we snapshotted turns.
		var maxAttNo int
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(attempt_no), 0) FROM attempts WHERE task_id = ?`, p.TaskID).Scan(&maxAttNo); err != nil {
			return err
		}
		if maxAttNo != p.EndAttemptNo {
			return fmt.Errorf("%w: concurrent attempt detected (expected maxAttemptNo=%d, got %d)", ErrConflict, p.EndAttemptNo, maxAttNo)
		}

		st, err := loadHebi8RolloverStateTx(ctx, tx)
		if err != nil {
			return err
		}
		if st.LastFoldedAttemptNo > p.ExpectedPrevNo || p.EndAttemptNo <= st.LastFoldedAttemptNo {
			return fmt.Errorf("%w: attempts up to #%d already folded", ErrConflict, st.LastFoldedAttemptNo)
		}

		// Lock and collect all live/unlocked agent_sessions in this SAME transaction.
		rows, err := tx.QueryContext(ctx, `
			SELECT wb_session_id, task_id, project_id, machine_id, adapter,
			       COALESCE(provider_session_id, ''), cwd, desired_config_json,
			       runtime_state, locked, last_activity_at, created_at
			FROM agent_sessions
			WHERE task_id = ? AND (locked = 0 OR runtime_state != 'dead' OR provider_session_id IS NOT NULL)
		`, p.TaskID)
		if err != nil {
			return err
		}
		for rows.Next() {
			var rec AgentSessionRecord
			var adp, rstate string
			var locked int
			if err := rows.Scan(
				&rec.WBSessionID, &rec.TaskID, &rec.ProjectID, &rec.MachineID, &adp,
				&rec.ProviderSessionID, &rec.CWD, &rec.DesiredConfigJSON,
				&rstate, &locked, &rec.LastActivityAt, &rec.CreatedAt,
			); err != nil {
				rows.Close()
				return err
			}
			rec.Adapter = protocol.SessionAdapter(adp)
			rec.RuntimeState = protocol.SessionRuntimeState(rstate)
			rec.Locked = locked != 0
			res.ClosedSessions = append(res.ClosedSessions, rec)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()

		if _, err := tx.ExecContext(ctx, `
			UPDATE agent_sessions
			SET locked = 1, runtime_state = 'dead', provider_session_id = NULL,
			    closed_at = COALESCE(closed_at, ?), last_activity_at = ?
			WHERE task_id = ?
		`, now, now, p.TaskID); err != nil {
			return fmt.Errorf("lock agent_sessions for task %s: %w", p.TaskID, err)
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE attempts
			SET error_code = 'RUNNER_LEASE_LOST', wave2_settled = 1
			WHERE task_id = ? AND state = 'expired' AND error_code = ?
		`, p.TaskID, provisionalExpiredErrorCode); err != nil {
			return fmt.Errorf("finalize provisional expiry on fold %s: %w", p.TaskID, err)
		}

		st.Generation++
		st.LastFoldedAttemptNo = p.EndAttemptNo
		st.LastSegmentID = p.SegmentID
		st.PendingOpeningGen = st.Generation
		committedSet := make(map[string]bool, len(st.CommittedNodeIDs)+len(p.CommittedNodeIDs)+1)
		for _, id := range st.CommittedNodeIDs {
			if id != "" {
				committedSet[id] = true
			}
		}
		for _, id := range p.CommittedNodeIDs {
			id = strings.TrimSpace(id)
			if id != "" && !committedSet[id] {
				committedSet[id] = true
				st.CommittedNodeIDs = append(st.CommittedNodeIDs, id)
			}
		}
		if segID := strings.TrimSpace(p.SegmentID); segID != "" && !committedSet[segID] {
			st.CommittedNodeIDs = append(st.CommittedNodeIDs, segID)
		}
		if err := saveHebi8RolloverStateTx(ctx, tx, st, now); err != nil {
			return err
		}

		payload := cloneMap(p.EventPayload)
		payload["generation"] = st.Generation
		ev, err := insertEventTx(ctx, tx, eventInsert{
			StreamID:   "task:" + p.TaskID,
			ProjectID:  projectID,
			TaskID:     p.TaskID,
			AttemptID:  p.EndAttemptID,
			ActorKind:  protocol.ActorSystem,
			ActorID:    "hebi8",
			Kind:       protocol.EventHebi8Folded,
			Visibility: protocol.VisibilityTimeline,
			Payload:    payload,
			CreatedAt:  now,
		})
		if err != nil {
			return err
		}

		if p.BeforeCommitHook != nil {
			if hookErr := p.BeforeCommitHook(); hookErr != nil {
				return hookErr
			}
		}

		res.State = st
		res.Event = ev
		return nil
	})
	return res, err
}

// RawAttemptPromptRow holds the full, untruncated user prompt extracted from attempts.trigger_payload_json.
type RawAttemptPromptRow struct {
	AttemptID   string
	AttemptNo   int
	TriggerKind protocol.TriggerKind
	State       protocol.AttemptState
	UserPrompt  string
	StartedAt   int64
	FinishedAt  *int64
}

// ListTaskAttemptsFullPrompts returns terminal attempts in [minAttemptNo, maxAttemptNo] with FULL
// untruncated user prompts from attempts.trigger_payload_json (and tasks.goal fallback for attempt #1).
func (s *Store) ListTaskAttemptsFullPrompts(ctx context.Context, taskID string, minAttemptNo, maxAttemptNo int) ([]RawAttemptPromptRow, error) {
	var out []RawAttemptPromptRow
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		var taskGoal string
		if err := tx.QueryRowContext(ctx, `SELECT goal FROM tasks WHERE task_id = ?`, taskID).Scan(&taskGoal); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("%w: task %s", ErrNotFound, taskID)
			}
			return err
		}
		var sb strings.Builder
		sb.WriteString(`
			SELECT attempt_id, attempt_no, trigger_kind, state, trigger_payload_json, started_at, finished_at
			FROM attempts
			WHERE task_id = ? AND trigger_kind NOT IN ('rollover_seal', 'rollover_renew')
		`)
		args := []any{taskID}
		if minAttemptNo > 0 {
			sb.WriteString(` AND attempt_no >= ?`)
			args = append(args, minAttemptNo)
		}
		if maxAttemptNo > 0 {
			sb.WriteString(` AND attempt_no <= ?`)
			args = append(args, maxAttemptNo)
		}
		sb.WriteString(` ORDER BY attempt_no ASC`)

		rows, err := tx.QueryContext(ctx, sb.String(), args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var r RawAttemptPromptRow
			var trigStr, stStr, tpJSON string
			var finAt sql.NullInt64
			if err := rows.Scan(&r.AttemptID, &r.AttemptNo, &trigStr, &stStr, &tpJSON, &r.StartedAt, &finAt); err != nil {
				return err
			}
			r.TriggerKind = protocol.TriggerKind(trigStr)
			r.State = protocol.AttemptState(stStr)
			if finAt.Valid {
				v := finAt.Int64
				r.FinishedAt = &v
			}
			prompt := extractFullPromptText(tpJSON)
			if prompt == "" && r.AttemptNo == 1 {
				prompt = strings.TrimSpace(taskGoal)
			}
			r.UserPrompt = prompt
			out = append(out, r)
		}
		return rows.Err()
	})
	return out, err
}

func extractFullPromptText(triggerPayloadJSON string) string {
	if strings.TrimSpace(triggerPayloadJSON) == "" {
		return ""
	}
	var tp map[string]any
	if err := json.Unmarshal([]byte(triggerPayloadJSON), &tp); err != nil {
		return ""
	}
	if p, ok := tp["prompt"].(string); ok && strings.TrimSpace(p) != "" {
		return strings.TrimSpace(p)
	}
	if g, ok := tp["goal"].(string); ok && strings.TrimSpace(g) != "" {
		return strings.TrimSpace(g)
	}
	return ""
}
