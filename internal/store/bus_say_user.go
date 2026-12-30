package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

// RecordBusSayToUserWithReply appends a live mid-turn assistant message batch onto the task's
// active attempt timeline without queuing it in busd, preserving optional replyTo and spoken metadata.
func (s *Store) RecordBusSayToUserWithReply(
	ctx context.Context,
	taskID, attemptID, actorID, body, replyTo, idempotencyKey string, end bool, spoken ...string,
) (protocol.EventRecord, error) {
	ev, _, err := s.RecordBusSayToUserWithReplyAndNotify(ctx, taskID, attemptID, actorID, body, replyTo, idempotencyKey, end, spoken...)
	return ev, err
}

// RecordBusSayToUserWithReplyAndNotify appends a live mid-turn assistant message batch onto the
// task's active attempt timeline and advances human_notify_seq (kind="reply") for enrolled tasks.
func (s *Store) RecordBusSayToUserWithReplyAndNotify(
	ctx context.Context,
	taskID, attemptID, actorID, body, replyTo, idempotencyKey string, end bool, spoken ...string,
) (protocol.EventRecord, *protocol.EventRecord, error) {
	return s.RecordBusSayToUserDetailAndNotify(ctx, taskID, attemptID, actorID, body, "", replyTo, idempotencyKey, end, spoken...)
}

// RecordBusSayToUserDetailAndNotify appends a live mid-turn bus_say(to="user") message batch
// carrying a conversational bubble body and/or a full-width structured detail block,
// advancing human_notify_seq (kind="reply") for enrolled tasks.
func (s *Store) RecordBusSayToUserDetailAndNotify(
	ctx context.Context,
	taskID, attemptID, actorID, body, detail, replyTo, idempotencyKey string, end bool, spoken ...string,
) (protocol.EventRecord, *protocol.EventRecord, error) {
	var ev protocol.EventRecord
	var notifyEv *protocol.EventRecord
	trimmedBody := strings.TrimSpace(body)
	trimmedDetail := strings.TrimSpace(detail)
	if trimmedBody == "" && trimmedDetail == "" {
		return ev, nil, fmt.Errorf("%w: body or detail is required", ErrInvalidInput)
	}
	notifyPreview := trimmedBody
	if notifyPreview == "" {
		notifyPreview = trimmedDetail
	}
	taskID = strings.TrimSpace(taskID)
	attemptID = strings.TrimSpace(attemptID)
	actorID = strings.TrimSpace(actorID)
	replyTo = strings.TrimSpace(replyTo)
	if actorID == "" {
		actorID = "agent"
	}
	actorKind := protocol.ActorAgent
	if actorID == "system" {
		actorKind = protocol.ActorSystem
	}

	var eventID string
	if idem := strings.TrimSpace(idempotencyKey); idem != "" {
		sum := sha256.Sum256([]byte(taskID + "\x00" + attemptID + "\x00" + idem))
		eventID = "evt_bussay_" + hex.EncodeToString(sum[:12])
	}

	now := time.Now().UnixMilli()

	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		var projectID string
		var archivedAt sql.NullInt64
		if err := tx.QueryRowContext(ctx, `SELECT project_id, archived_at FROM tasks WHERE task_id = ?`, taskID).Scan(&projectID, &archivedAt); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("%w: task %s", ErrNotFound, taskID)
			}
			return err
		}
		if archivedAt.Valid {
			return fmt.Errorf("%w: task %s", ErrTaskArchived, taskID)
		}
		if attemptID != "" {
			var ownerTaskID string
			if err := tx.QueryRowContext(ctx, `SELECT task_id FROM attempts WHERE attempt_id = ?`, attemptID).Scan(&ownerTaskID); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					return fmt.Errorf("%w: attempt %s", ErrNotFound, attemptID)
				}
				return err
			}
			if ownerTaskID != taskID {
				return fmt.Errorf("%w: attempt %s does not belong to task %s", ErrInvalidInput, attemptID, taskID)
			}
		}

		if eventID != "" {
			row := tx.QueryRowContext(ctx, `
				SELECT seq, event_id, stream_id, project_id, task_id, attempt_id,
				       actor_kind, actor_id, kind, visibility, payload_json, created_at
				FROM events WHERE event_id = ?
			`, eventID)
			existing, scanErr := scanEventRecord(row)
			if scanErr == nil {
				ev = existing
				return nil
			}
			if !errors.Is(scanErr, sql.ErrNoRows) {
				return scanErr
			}
		}

		payload := protocol.SayPayloadWithDetail(trimmedBody, trimmedDetail, replyTo, end, spoken...)
		rec, err := insertEventTx(ctx, tx, eventInsert{
			EventID:    eventID,
			StreamID:   "task:" + taskID,
			ProjectID:  projectID,
			TaskID:     taskID,
			AttemptID:  attemptID,
			ActorKind:  actorKind,
			ActorID:    actorID,
			Kind:       protocol.EventACPMessageBatch,
			Visibility: protocol.VisibilityRawACP,
			Payload:    payload,
			CreatedAt:  now,
		})
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE tasks SET updated_at = ? WHERE task_id = ?`, now, taskID); err != nil {
			return err
		}
		if nEv, nErr := advanceHumanNotifyTx(ctx, tx, taskID, rec.Seq, "reply", notifyPreview); nErr != nil {
			return nErr
		} else if nEv != nil {
			notifyEv = nEv
		}
		ev = rec
		return nil
	})
	return ev, notifyEv, err
}

func resolveBusSayTargetTx(ctx context.Context, tx *sql.Tx, taskID, targetID string) (seq int64, attID, nestedEditOf string, err error) {
	var evTaskID, evAttemptID sql.NullString
	var evKind, payloadJSON string
	qErr := tx.QueryRowContext(ctx, `
		SELECT seq, task_id, attempt_id, kind, payload_json
		FROM events WHERE event_id = ?
	`, targetID).Scan(&seq, &evTaskID, &evAttemptID, &evKind, &payloadJSON)
	if errors.Is(qErr, sql.ErrNoRows) {
		return 0, "", "", fmt.Errorf("%w: target event %s not found", ErrNotFound, targetID)
	}
	if qErr != nil {
		return 0, "", "", qErr
	}
	if !evTaskID.Valid || strings.TrimSpace(evTaskID.String) != taskID {
		return 0, "", "", fmt.Errorf("%w: target event %s does not belong to task %s", ErrInvalidInput, targetID, taskID)
	}
	if evKind != string(protocol.EventACPMessageBatch) {
		return 0, "", "", fmt.Errorf("%w: target event %s is not a bus_say bubble", ErrInvalidInput, targetID)
	}
	var parsed struct {
		Source string `json:"source"`
		EditOf string `json:"editOf"`
	}
	if json.Unmarshal([]byte(payloadJSON), &parsed) != nil || strings.TrimSpace(parsed.Source) != "bus_say" {
		return 0, "", "", fmt.Errorf("%w: target event %s is not a bus_say bubble", ErrInvalidInput, targetID)
	}
	return seq, strings.TrimSpace(evAttemptID.String), strings.TrimSpace(parsed.EditOf), nil
}

func resolveRootBusSayTargetTx(ctx context.Context, tx *sql.Tx, taskID, editOf string) (origEventID string, origSeq int64, targetAttemptID string, err error) {
	// Every persisted edit normalizes editOf to the root bus_say event, so at most one hop resolves the root.
	tSeq, tAttID, nestedEditOf, tErr := resolveBusSayTargetTx(ctx, tx, taskID, editOf)
	if tErr != nil {
		return "", 0, "", tErr
	}
	origEventID = editOf
	origSeq = tSeq
	targetAttemptID = tAttID
	if nestedEditOf != "" {
		rootSeq, rootAttID, _, rErr := resolveBusSayTargetTx(ctx, tx, taskID, nestedEditOf)
		if rErr != nil {
			return "", 0, "", rErr
		}
		origEventID = nestedEditOf
		origSeq = rootSeq
		if rootAttID != "" {
			targetAttemptID = rootAttID
		}
	}
	return origEventID, origSeq, targetAttemptID, nil
}

func isASCIIPunct(b byte) bool {
	return (b >= '!' && b <= '/') || (b >= ':' && b <= '@') || (b >= '[' && b <= '`') || (b >= '{' && b <= '~')
}

func matchFenceOpen(line string) (char byte, count int, ok bool) {
	i := 0
	for i < len(line) && i < 3 && line[i] == ' ' {
		i++
	}
	if i >= len(line) || (line[i] != '`' && line[i] != '~') {
		return 0, 0, false
	}
	ch := line[i]
	j := i
	for j < len(line) && line[j] == ch {
		j++
	}
	if j-i < 3 {
		return 0, 0, false
	}
	if ch == '`' && strings.IndexByte(line[j:], '`') >= 0 {
		return 0, 0, false
	}
	return ch, j - i, true
}

func matchFenceClose(line string, ch byte, minCount int) bool {
	i := 0
	for i < len(line) && i < 3 && line[i] == ' ' {
		i++
	}
	j := i
	for j < len(line) && line[j] == ch {
		j++
	}
	if j-i < minCount {
		return false
	}
	return strings.TrimSpace(line[j:]) == ""
}

// hasGFMStrikethrough reports whether s contains at least one rendered GFM strikethrough span
// (`~~...~~`) enclosing non-whitespace content without crossing a blank line, excluding fenced
// code blocks, inline backtick code spans, backslash-escaped tildes, single `~`, and `~~~+`.
func hasGFMStrikethrough(s string) bool {
	var cleaned strings.Builder
	cleaned.Grow(len(s) + 1)
	inFence := false
	var fenceChar byte
	fenceLen := 0
	for pos := 0; pos < len(s); {
		nl := strings.IndexByte(s[pos:], '\n')
		var line string
		if nl < 0 {
			line = s[pos:]
			pos = len(s)
		} else {
			line = s[pos : pos+nl]
			pos += nl + 1
		}
		lineNoCR := strings.TrimSuffix(line, "\r")
		if inFence {
			if matchFenceClose(lineNoCR, fenceChar, fenceLen) {
				inFence = false
			}
			continue
		}
		if ch, n, ok := matchFenceOpen(lineNoCR); ok {
			inFence = true
			fenceChar, fenceLen = ch, n
			cleaned.WriteString("\n\n")
			continue
		}
		cleaned.WriteString(lineNoCR)
		cleaned.WriteByte('\n')
	}

	text := cleaned.String()
	openEnd := -1
	for i := 0; i < len(text); {
		if text[i] == '\n' {
			j := i + 1
			for j < len(text) && (text[j] == ' ' || text[j] == '\t') {
				j++
			}
			if j < len(text) && text[j] == '\n' {
				openEnd = -1
			}
			i++
			continue
		}
		if text[i] == '\\' && i+1 < len(text) && isASCIIPunct(text[i+1]) {
			i += 2
			continue
		}
		if text[i] == '`' {
			j := i
			for j < len(text) && text[j] == '`' {
				j++
			}
			ticks := j - i
			closeEnd := -1
			for k := j; k < len(text); {
				if text[k] == '\n' {
					m := k + 1
					for m < len(text) && (text[m] == ' ' || text[m] == '\t') {
						m++
					}
					if m < len(text) && text[m] == '\n' {
						break
					}
					k++
					continue
				}
				if text[k] == '`' {
					end := k
					for end < len(text) && text[end] == '`' {
						end++
					}
					if end-k == ticks {
						closeEnd = end
						break
					}
					k = end
					continue
				}
				k++
			}
			if closeEnd >= 0 {
				i = closeEnd
			} else {
				i = j
			}
			continue
		}
		if text[i] != '~' {
			i++
			continue
		}
		j := i
		for j < len(text) && text[j] == '~' {
			j++
		}
		if j-i == 2 {
			if openEnd < 0 {
				openEnd = j
			} else {
				if strings.TrimSpace(text[openEnd:i]) != "" {
					return true
				}
				openEnd = j
			}
		}
		i = j
	}
	return false
}

// hasNewerHumanInputAfterSeqTx reports whether taskID has any human input newer than origSeq:
// either a consumed/injected in-turn human input event (matching selectAttemptReplyDetailTx)
// or a newer human-initiated attempt (e.g. TriggerFollowup with ActorHuman / human_present).
func hasNewerHumanInputAfterSeqTx(ctx context.Context, tx *sql.Tx, taskID, targetAttemptID string, origSeq int64) (bool, error) {
	var hit int
	err := tx.QueryRowContext(ctx, `
		SELECT 1
		FROM events e
		WHERE e.task_id = ? AND e.seq > ?
		  AND (
		    e.kind = 'attempt.input_injected'
		    OR (e.kind = 'queue.updated' AND e.actor_id = 'bus_read' AND json_extract(e.payload_json, '$.consumedInTurn') = 1)
		  )
		  AND COALESCE(json_extract(e.payload_json, '$.late_arrival'), 0) = 0
		  AND EXISTS (
		    SELECT 1 FROM task_pending_inputs i
		    WHERE i.input_id = json_extract(e.payload_json, '$.inputId')
		      AND i.task_id = e.task_id
		      AND i.dispatched_attempt_id = e.attempt_id
		      AND i.source = 'human'
		      AND i.state = 'dispatched'
		  )
		LIMIT 1
	`, taskID, origSeq).Scan(&hit)
	if err == nil {
		return true, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}

	var targetAttemptNo int
	if targetAttemptID != "" {
		if qErr := tx.QueryRowContext(ctx, `SELECT attempt_no FROM attempts WHERE attempt_id = ?`, targetAttemptID).Scan(&targetAttemptNo); qErr != nil && !errors.Is(qErr, sql.ErrNoRows) {
			return false, qErr
		}
	}

	err = tx.QueryRowContext(ctx, `
		SELECT 1
		FROM attempts a
		WHERE a.task_id = ?
		  AND a.trigger_kind NOT IN ('child_result', 'voice_prewarm', 'rollover_seal', 'rollover_renew', 'manual_import')
		  AND (
		    a.turn_presence_mode IN ('human_present', 'hebi8_human')
		    OR (
		      a.turn_presence_mode = ''
		      AND a.trigger_kind IN ('initial', 'followup')
		      AND COALESCE(json_extract(a.trigger_payload_json, '$.busWakeReason'), '') = ''
		      AND COALESCE(json_extract(a.trigger_payload_json, '$.busWakeTicketId'), '') = ''
		      AND COALESCE(json_extract(a.trigger_payload_json, '$.initiatorActorKind'), 'human') = 'human'
		    )
		  )
		  AND (
		    EXISTS (
		      SELECT 1 FROM events e
		      WHERE e.task_id = a.task_id
		        AND e.attempt_id = a.attempt_id
		        AND e.kind = 'attempt.started'
		        AND e.seq > ?
		    )
		    OR (? > 0 AND a.attempt_no > ?)
		  )
		LIMIT 1
	`, taskID, origSeq, targetAttemptNo, targetAttemptNo).Scan(&hit)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return false, err
}

func capVoiceInterruptRunes(s string, maxRunes int) string {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" || maxRunes <= 0 {
		return trimmed
	}
	runes := []rune(trimmed)
	if len(runes) <= maxRunes {
		return trimmed
	}
	return strings.TrimSpace(string(runes[:maxRunes]))
}

// RecordBusSayToUserEditAndNotify appends an append-only EventACPMessageBatch edit revision onto
// the target bus_say event's attempt_id, normalizing chained edit_of targets to the root origEventId.
// Omitting detail preserves any existing detail block on the target bubble.
func (s *Store) RecordBusSayToUserEditAndNotify(
	ctx context.Context,
	taskID, callerAttemptID, actorID, editOf, body, replyTo, idempotencyKey string, end bool, spoken ...string,
) (protocol.EventRecord, string, string, *protocol.EventRecord, error) {
	return s.RecordBusSayToUserEditOptionalDetailAndNotify(ctx, taskID, callerAttemptID, actorID, editOf, body, nil, replyTo, idempotencyKey, end, spoken...)
}

// RecordBusSayToUserEditDetailAndNotify appends an append-only EventACPMessageBatch edit revision
// carrying updated body and explicit detail (empty detail clears prior detail) onto the target
// bus_say event's attempt_id, normalizing chained edit_of targets to the root origEventId.
func (s *Store) RecordBusSayToUserEditDetailAndNotify(
	ctx context.Context,
	taskID, callerAttemptID, actorID, editOf, body, detail, replyTo, idempotencyKey string, end bool, spoken ...string,
) (protocol.EventRecord, string, string, *protocol.EventRecord, error) {
	return s.RecordBusSayToUserEditOptionalDetailAndNotify(ctx, taskID, callerAttemptID, actorID, editOf, body, &detail, replyTo, idempotencyKey, end, spoken...)
}

// RecordBusSayToUserEditOptionalDetailAndNotify appends an append-only EventACPMessageBatch edit
// revision onto the target bus_say event's attempt_id, normalizing chained edit_of targets to the
// root origEventId. When detail is nil, the "detail" key is omitted from the revision payload so
// existing detail is preserved; when detail points to "", payload["detail"] = "" clears it.
// Edits crossing a newer human input on the task require GFM ~~strikethrough~~ provenance.
func (s *Store) RecordBusSayToUserEditOptionalDetailAndNotify(
	ctx context.Context,
	taskID, callerAttemptID, actorID, editOf, body string, detail *string, replyTo, idempotencyKey string, end bool, spoken ...string,
) (protocol.EventRecord, string, string, *protocol.EventRecord, error) {
	var ev protocol.EventRecord
	var origEventID string
	var targetAttemptID string
	var notifyEv *protocol.EventRecord

	trimmedBody := strings.TrimSpace(body)
	trimmedDetail := ""
	if detail != nil {
		trimmedDetail = strings.TrimSpace(*detail)
	}
	if trimmedBody == "" && trimmedDetail == "" {
		return ev, "", "", nil, fmt.Errorf("%w: body or detail is required", ErrInvalidInput)
	}
	notifyPreview := trimmedBody
	if notifyPreview == "" {
		notifyPreview = trimmedDetail
	}
	taskID = strings.TrimSpace(taskID)
	callerAttemptID = strings.TrimSpace(callerAttemptID)
	actorID = strings.TrimSpace(actorID)
	editOf = strings.TrimSpace(editOf)
	replyTo = strings.TrimSpace(replyTo)
	if taskID == "" || editOf == "" {
		return ev, "", "", nil, fmt.Errorf("%w: taskId and edit_of are required", ErrInvalidInput)
	}
	if actorID == "" {
		actorID = "agent"
	}
	actorKind := protocol.ActorAgent
	if actorID == "system" {
		actorKind = protocol.ActorSystem
	}

	var eventID string
	if idem := strings.TrimSpace(idempotencyKey); idem != "" {
		sum := sha256.Sum256([]byte("edit\x00" + taskID + "\x00" + callerAttemptID + "\x00" + idem))
		eventID = "evt_bussay_" + hex.EncodeToString(sum[:12])
	}

	now := time.Now().UnixMilli()

	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		var projectID string
		var archivedAt sql.NullInt64
		if err := tx.QueryRowContext(ctx, `SELECT project_id, archived_at FROM tasks WHERE task_id = ?`, taskID).Scan(&projectID, &archivedAt); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("%w: task %s", ErrNotFound, taskID)
			}
			return err
		}
		if archivedAt.Valid {
			return fmt.Errorf("%w: task %s", ErrTaskArchived, taskID)
		}
		if callerAttemptID != "" {
			var ownerTaskID string
			if err := tx.QueryRowContext(ctx, `SELECT task_id FROM attempts WHERE attempt_id = ?`, callerAttemptID).Scan(&ownerTaskID); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					return fmt.Errorf("%w: attempt %s", ErrNotFound, callerAttemptID)
				}
				return err
			}
			if ownerTaskID != taskID {
				return fmt.Errorf("%w: attempt %s does not belong to task %s", ErrInvalidInput, callerAttemptID, taskID)
			}
		}

		// Idempotent replay by deterministic event_id.
		if eventID != "" {
			row := tx.QueryRowContext(ctx, `
				SELECT seq, event_id, stream_id, project_id, task_id, attempt_id,
				       actor_kind, actor_id, kind, visibility, payload_json, created_at
				FROM events WHERE event_id = ?
			`, eventID)
			existing, scanErr := scanEventRecord(row)
			if scanErr == nil {
				ev = existing
				targetAttemptID = existing.AttemptID
				if root, _ := existing.Payload["editOf"].(string); strings.TrimSpace(root) != "" {
					origEventID = strings.TrimSpace(root)
				} else {
					origEventID = editOf
				}
				return nil
			}
			if !errors.Is(scanErr, sql.ErrNoRows) {
				return scanErr
			}
		}

		var origSeq int64
		var tErr error
		origEventID, origSeq, targetAttemptID, tErr = resolveRootBusSayTargetTx(ctx, tx, taskID, editOf)
		if tErr != nil {
			return tErr
		}
		hasNewerHuman, hErr := hasNewerHumanInputAfterSeqTx(ctx, tx, taskID, targetAttemptID, origSeq)
		if hErr != nil {
			return hErr
		}
		if hasNewerHuman {
			hasStrike := hasGFMStrikethrough(trimmedBody) || (detail != nil && hasGFMStrikethrough(trimmedDetail))
			if !hasStrike {
				return fmt.Errorf("%w: cannot overwrite earlier bus_say (%s) across a newer human message without ~~strikethrough~~ provenance; omit edit_of to post a new reply below the user's message", ErrInvalidInput, origEventID)
			}
		}
		if targetAttemptID == "" {
			targetAttemptID = callerAttemptID
		}

		payload := protocol.SayPayloadWithDetail(trimmedBody, "", replyTo, end, spoken...)
		if detail != nil {
			payload["detail"] = trimmedDetail
		}
		payload["editOf"] = origEventID
		if callerAttemptID != "" && callerAttemptID != targetAttemptID {
			payload["editedByAttemptId"] = callerAttemptID
		}

		rec, err := insertEventTx(ctx, tx, eventInsert{
			EventID:    eventID,
			StreamID:   "task:" + taskID,
			ProjectID:  projectID,
			TaskID:     taskID,
			AttemptID:  targetAttemptID,
			ActorKind:  actorKind,
			ActorID:    actorID,
			Kind:       protocol.EventACPMessageBatch,
			Visibility: protocol.VisibilityRawACP,
			Payload:    payload,
			CreatedAt:  now,
		})
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE tasks SET updated_at = ? WHERE task_id = ?`, now, taskID); err != nil {
			return err
		}
		if nEv, nErr := advanceHumanNotifyTx(ctx, tx, taskID, rec.Seq, "reply", notifyPreview); nErr != nil {
			return nErr
		} else if nEv != nil {
			notifyEv = nEv
		}
		ev = rec
		return nil
	})
	return ev, origEventID, targetAttemptID, notifyEv, err
}

// RecordBusSayToUserInterrupt appends an append-only EventACPMessageBatch truncation revision onto
// the target bus_say event's attempt_id when the human interrupts TTS playback mid-bubble.
// Preserves the bubble's latest phase (final_answer) and replyTo, marks payload.interrupted=true,
// and intentionally never advances human_notify_seq (avoiding unread OS notifications back to the human).
func (s *Store) RecordBusSayToUserInterrupt(
	ctx context.Context,
	taskID, editOf, heardBody, heardSpoken, idempotencyKey string,
) (protocol.EventRecord, string, string, error) {
	var ev protocol.EventRecord
	var origEventID string
	var targetAttemptID string

	taskID = strings.TrimSpace(taskID)
	editOf = strings.TrimSpace(editOf)
	trimmedBody := capVoiceInterruptRunes(heardBody, protocol.MaxVoiceSpokenRunes)
	trimmedSpoken := capVoiceInterruptRunes(heardSpoken, protocol.MaxVoiceSpokenRunes)
	if taskID == "" || editOf == "" || trimmedBody == "" {
		return ev, "", "", fmt.Errorf("%w: taskId, eventId, and heardBody are required", ErrInvalidInput)
	}

	var eventID string
	if idem := strings.TrimSpace(idempotencyKey); idem != "" {
		sum := sha256.Sum256([]byte("interrupt\x00" + taskID + "\x00" + idem))
		eventID = "evt_bussay_" + hex.EncodeToString(sum[:12])
	}

	now := time.Now().UnixMilli()

	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		var projectID string
		var archivedAt sql.NullInt64
		if err := tx.QueryRowContext(ctx, `SELECT project_id, archived_at FROM tasks WHERE task_id = ?`, taskID).Scan(&projectID, &archivedAt); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("%w: task %s", ErrNotFound, taskID)
			}
			return err
		}
		if archivedAt.Valid {
			return fmt.Errorf("%w: task %s", ErrTaskArchived, taskID)
		}

		// Idempotent replay by deterministic event_id.
		if eventID != "" {
			row := tx.QueryRowContext(ctx, `
				SELECT seq, event_id, stream_id, project_id, task_id, attempt_id,
				       actor_kind, actor_id, kind, visibility, payload_json, created_at
				FROM events WHERE event_id = ?
			`, eventID)
			existing, scanErr := scanEventRecord(row)
			if scanErr == nil {
				ev = existing
				targetAttemptID = existing.AttemptID
				if root, _ := existing.Payload["editOf"].(string); strings.TrimSpace(root) != "" {
					origEventID = strings.TrimSpace(root)
				} else {
					origEventID = editOf
				}
				return nil
			}
			if !errors.Is(scanErr, sql.ErrNoRows) {
				return scanErr
			}
		}

		var tErr error
		origEventID, _, targetAttemptID, tErr = resolveRootBusSayTargetTx(ctx, tx, taskID, editOf)
		if tErr != nil {
			return tErr
		}

		preserveEnd := false
		preservedReplyTo := ""
		preservedDetail := ""
		revRows, lErr := tx.QueryContext(ctx, `
			SELECT payload_json
			FROM events
			WHERE task_id = ? AND kind = 'acp.message_batch'
			  AND (event_id = ? OR json_extract(payload_json, '$.editOf') = ?)
			ORDER BY seq ASC
		`, taskID, origEventID, origEventID)
		if lErr != nil {
			return lErr
		}
		for revRows.Next() {
			var revPayloadJSON string
			if sErr := revRows.Scan(&revPayloadJSON); sErr != nil {
				revRows.Close()
				return sErr
			}
			var rev struct {
				Phase   string  `json:"phase"`
				ReplyTo string  `json:"replyTo"`
				Detail  *string `json:"detail"`
			}
			if json.Unmarshal([]byte(revPayloadJSON), &rev) == nil {
				if strings.TrimSpace(rev.Phase) == string(protocol.PhaseFinalAnswer) {
					preserveEnd = true
				}
				if rt := strings.TrimSpace(rev.ReplyTo); rt != "" {
					preservedReplyTo = rt
				}
				if rev.Detail != nil {
					preservedDetail = strings.TrimSpace(*rev.Detail)
				}
			}
		}
		if rErr := revRows.Err(); rErr != nil {
			revRows.Close()
			return rErr
		}
		revRows.Close()

		var payload map[string]any
		if trimmedSpoken != "" {
			payload = protocol.SayPayloadWithDetail(trimmedBody, preservedDetail, preservedReplyTo, preserveEnd, trimmedSpoken)
		} else {
			payload = protocol.SayPayloadWithDetail(trimmedBody, preservedDetail, preservedReplyTo, preserveEnd)
		}
		payload["editOf"] = origEventID
		payload["interrupted"] = true

		rec, err := insertEventTx(ctx, tx, eventInsert{
			EventID:    eventID,
			StreamID:   "task:" + taskID,
			ProjectID:  projectID,
			TaskID:     taskID,
			AttemptID:  targetAttemptID,
			ActorKind:  protocol.ActorHuman,
			ActorID:    "voice_interrupt",
			Kind:       protocol.EventACPMessageBatch,
			Visibility: protocol.VisibilityRawACP,
			Payload:    payload,
			CreatedAt:  now,
		})
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE tasks SET updated_at = ? WHERE task_id = ?`, now, taskID); err != nil {
			return err
		}
		ev = rec
		return nil
	})
	return ev, origEventID, targetAttemptID, err
}

// ResolveHumanInboundAnchor checks whether anchorID matches a verified human input_id
// (in task_context_inputs) or a non-rollover attempt_id owned by taskID.
func (s *Store) ResolveHumanInboundAnchor(ctx context.Context, taskID, anchorID string) (bool, error) {
	taskID = strings.TrimSpace(taskID)
	anchorID = strings.TrimSpace(anchorID)
	if taskID == "" || anchorID == "" {
		return false, nil
	}
	var matched bool
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		var ownerTaskID string
		if qErr := tx.QueryRowContext(ctx, `
			SELECT task_id FROM task_context_inputs
			WHERE input_id = ? AND has_verified_human = 1
		`, anchorID).Scan(&ownerTaskID); qErr == nil {
			matched = ownerTaskID == taskID
			return nil
		} else if !errors.Is(qErr, sql.ErrNoRows) {
			return qErr
		}
		if qErr := tx.QueryRowContext(ctx, `
			SELECT task_id FROM attempts
			WHERE attempt_id = ? AND trigger_kind NOT IN ('rollover_seal', 'rollover_renew')
		`, anchorID).Scan(&ownerTaskID); qErr == nil {
			matched = ownerTaskID == taskID
			return nil
		} else if !errors.Is(qErr, sql.ErrNoRows) {
			return qErr
		}
		return nil
	})
	return matched, err
}
