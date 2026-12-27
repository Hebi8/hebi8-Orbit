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

func resolveBusSayTargetTx(ctx context.Context, tx *sql.Tx, taskID, targetID string) (attID, nestedEditOf string, err error) {
	var evTaskID, evAttemptID sql.NullString
	var evKind, payloadJSON string
	qErr := tx.QueryRowContext(ctx, `
		SELECT task_id, attempt_id, kind, payload_json
		FROM events WHERE event_id = ?
	`, targetID).Scan(&evTaskID, &evAttemptID, &evKind, &payloadJSON)
	if errors.Is(qErr, sql.ErrNoRows) {
		return "", "", fmt.Errorf("%w: target event %s not found", ErrNotFound, targetID)
	}
	if qErr != nil {
		return "", "", qErr
	}
	if !evTaskID.Valid || strings.TrimSpace(evTaskID.String) != taskID {
		return "", "", fmt.Errorf("%w: target event %s does not belong to task %s", ErrInvalidInput, targetID, taskID)
	}
	if evKind != string(protocol.EventACPMessageBatch) {
		return "", "", fmt.Errorf("%w: target event %s is not a bus_say bubble", ErrInvalidInput, targetID)
	}
	var parsed struct {
		Source string `json:"source"`
		EditOf string `json:"editOf"`
	}
	if json.Unmarshal([]byte(payloadJSON), &parsed) != nil || strings.TrimSpace(parsed.Source) != "bus_say" {
		return "", "", fmt.Errorf("%w: target event %s is not a bus_say bubble", ErrInvalidInput, targetID)
	}
	return strings.TrimSpace(evAttemptID.String), strings.TrimSpace(parsed.EditOf), nil
}

func resolveRootBusSayTargetTx(ctx context.Context, tx *sql.Tx, taskID, editOf string) (origEventID, targetAttemptID string, err error) {
	// Every persisted edit normalizes editOf to the root bus_say event, so at most one hop resolves the root.
	tAttID, nestedEditOf, tErr := resolveBusSayTargetTx(ctx, tx, taskID, editOf)
	if tErr != nil {
		return "", "", tErr
	}
	origEventID = editOf
	targetAttemptID = tAttID
	if nestedEditOf != "" {
		rootAttID, _, rErr := resolveBusSayTargetTx(ctx, tx, taskID, nestedEditOf)
		if rErr != nil {
			return "", "", rErr
		}
		origEventID = nestedEditOf
		if rootAttID != "" {
			targetAttemptID = rootAttID
		}
	}
	return origEventID, targetAttemptID, nil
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
func (s *Store) RecordBusSayToUserEditAndNotify(
	ctx context.Context,
	taskID, callerAttemptID, actorID, editOf, body, replyTo, idempotencyKey string, end bool, spoken ...string,
) (protocol.EventRecord, string, string, *protocol.EventRecord, error) {
	return s.RecordBusSayToUserEditDetailAndNotify(ctx, taskID, callerAttemptID, actorID, editOf, body, "", replyTo, idempotencyKey, end, spoken...)
}

// RecordBusSayToUserEditDetailAndNotify appends an append-only EventACPMessageBatch edit revision
// carrying updated body and/or detail onto the target bus_say event's attempt_id, normalizing
// chained edit_of targets to the root origEventId.
func (s *Store) RecordBusSayToUserEditDetailAndNotify(
	ctx context.Context,
	taskID, callerAttemptID, actorID, editOf, body, detail, replyTo, idempotencyKey string, end bool, spoken ...string,
) (protocol.EventRecord, string, string, *protocol.EventRecord, error) {
	var ev protocol.EventRecord
	var origEventID string
	var targetAttemptID string
	var notifyEv *protocol.EventRecord

	trimmedBody := strings.TrimSpace(body)
	trimmedDetail := strings.TrimSpace(detail)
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

		var tErr error
		origEventID, targetAttemptID, tErr = resolveRootBusSayTargetTx(ctx, tx, taskID, editOf)
		if tErr != nil {
			return tErr
		}
		if targetAttemptID == "" {
			targetAttemptID = callerAttemptID
		}

		payload := protocol.SayPayloadWithDetail(trimmedBody, trimmedDetail, replyTo, end, spoken...)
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
		origEventID, targetAttemptID, tErr = resolveRootBusSayTargetTx(ctx, tx, taskID, editOf)
		if tErr != nil {
			return tErr
		}

		var latestPayloadJSON string
		preserveEnd := false
		preservedReplyTo := ""
		preservedDetail := ""
		if lErr := tx.QueryRowContext(ctx, `
			SELECT payload_json
			FROM events
			WHERE task_id = ? AND kind = 'acp.message_batch'
			  AND (event_id = ? OR json_extract(payload_json, '$.editOf') = ?)
			ORDER BY seq DESC
			LIMIT 1
		`, taskID, origEventID, origEventID).Scan(&latestPayloadJSON); lErr == nil {
			var latest struct {
				Phase   string `json:"phase"`
				ReplyTo string `json:"replyTo"`
				Detail  string `json:"detail"`
			}
			if json.Unmarshal([]byte(latestPayloadJSON), &latest) == nil {
				preserveEnd = strings.TrimSpace(latest.Phase) == string(protocol.PhaseFinalAnswer)
				preservedReplyTo = strings.TrimSpace(latest.ReplyTo)
				preservedDetail = strings.TrimSpace(latest.Detail)
			}
		} else if !errors.Is(lErr, sql.ErrNoRows) {
			return lErr
		}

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
