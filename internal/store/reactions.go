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

func reactionEventID(taskID, actionID string) string {
	sum := sha256.Sum256([]byte("human_react\x00" + strings.TrimSpace(taskID) + "\x00" + strings.TrimSpace(actionID)))
	return "evt_react_" + hex.EncodeToString(sum[:12])
}

func agentReactionEventID(taskID, attemptID, idempotencyKey string) string {
	sum := sha256.Sum256([]byte("agent_react\x00" + strings.TrimSpace(taskID) + "\x00" + strings.TrimSpace(attemptID) + "\x00" + strings.TrimSpace(idempotencyKey)))
	return "evt_agreact_" + hex.EncodeToString(sum[:12])
}

// PendingTaskReactionAction represents a durable pre-delivery human reaction intent in task_reaction_actions
// so Hub can reconcile busd delivery and timeline persistence idempotently across disconnects or crashes.
type PendingTaskReactionAction struct {
	TaskID            string
	ActionID          string
	ActorID           string
	TargetID          string
	Emoji             protocol.ReactionEmoji
	Active            bool
	MsgID             string
	EventID           string
	DeliveryAttempted bool
	CreatedAt         int64
	UpdatedAt         int64
}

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

// FindHumanTaskReactionEventByAction returns an existing deduplicated reaction event for (taskID, actionID) if present.
func (s *Store) FindHumanTaskReactionEventByAction(ctx context.Context, taskID, actionID string) (*protocol.EventRecord, error) {
	taskID = strings.TrimSpace(taskID)
	actionID = strings.TrimSpace(actionID)
	if taskID == "" || actionID == "" {
		return nil, nil
	}
	evID := reactionEventID(taskID, actionID)
	var found *protocol.EventRecord
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		row := tx.QueryRowContext(ctx, `
			SELECT seq, event_id, stream_id, project_id, task_id, attempt_id,
			       actor_kind, actor_id, kind, visibility, payload_json, created_at
			FROM events WHERE event_id = ? AND task_id = ?
		`, evID, taskID)
		rec, err := scanEventRecord(row)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		found = &rec
		return nil
	})
	return found, err
}

// ValidateTaskReactionTarget checks that taskID exists, is unarchived, and reports whether targetID
// matches a timeline/prose event owned by taskID (rejecting events owned by any other task).
func (s *Store) ValidateTaskReactionTarget(ctx context.Context, taskID, targetID string) (matchedLocalEvent bool, err error) {
	taskID = strings.TrimSpace(taskID)
	targetID = strings.TrimSpace(targetID)
	if taskID == "" || targetID == "" {
		return false, fmt.Errorf("%w: taskId and targetId are required", ErrInvalidInput)
	}
	err = s.WithReadTx(ctx, func(tx *sql.Tx) error {
		var archivedAt sql.NullInt64
		if err := tx.QueryRowContext(ctx, `SELECT archived_at FROM tasks WHERE task_id = ?`, taskID).Scan(&archivedAt); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("%w: task %s", ErrNotFound, taskID)
			}
			return err
		}
		if archivedAt.Valid {
			return fmt.Errorf("%w: task %s", ErrTaskArchived, taskID)
		}

		var evTaskID sql.NullString
		var evKind string
		var processOnly bool
		qErr := tx.QueryRowContext(ctx, `
          SELECT e.task_id, e.kind, COALESCE(json_extract(e.payload_json, '$.phase')='commentary',0)
            OR COALESCE(json_extract(e.payload_json,'$.unsolicited'),0)=1
            OR COALESCE(json_extract(e.payload_json,'$.late_arrival'),0)=1
            OR COALESCE(json_extract(e.payload_json,'$.editOf'),'')<>''
            OR (COALESCE(json_extract(e.payload_json,'$.source'),'')<>'bus_say' AND EXISTS (
              SELECT 1 FROM events f WHERE f.attempt_id=e.attempt_id AND f.kind='attempt.finished'
                AND json_extract(f.payload_json,'$.replyEventId')<>e.event_id))
          FROM events e WHERE e.event_id=?
        `, targetID).Scan(&evTaskID, &evKind, &processOnly)
		if qErr == nil {
			if !evTaskID.Valid || strings.TrimSpace(evTaskID.String) != taskID {
				return fmt.Errorf("%w: targetId %s does not belong to task %s", ErrInvalidInput, targetID, taskID)
			}
			if evKind != string(protocol.EventACPMessageBatch) || processOnly {
				return fmt.Errorf("%w: targetId %s is not a prose message event", ErrInvalidInput, targetID)
			}
			matchedLocalEvent = true
			return nil
		}
		if !errors.Is(qErr, sql.ErrNoRows) {
			return qErr
		}

		// Also accept verified human context_inputs input_id or non-rollover attempt_id owned by taskID.
		var ownerTaskID string
		if iErr := tx.QueryRowContext(ctx, `SELECT task_id FROM task_context_inputs WHERE input_id = ?`, targetID).Scan(&ownerTaskID); iErr == nil {
			if strings.TrimSpace(ownerTaskID) != taskID {
				return fmt.Errorf("%w: targetId %s does not belong to task %s", ErrInvalidInput, targetID, taskID)
			}
			matchedLocalEvent = true
			return nil
		} else if !errors.Is(iErr, sql.ErrNoRows) {
			return iErr
		}
		if aErr := tx.QueryRowContext(ctx, `
			SELECT task_id FROM attempts
			WHERE attempt_id = ? AND trigger_kind NOT IN ('rollover_seal', 'rollover_renew')
		`, targetID).Scan(&ownerTaskID); aErr == nil {
			if strings.TrimSpace(ownerTaskID) != taskID {
				return fmt.Errorf("%w: targetId %s does not belong to task %s", ErrInvalidInput, targetID, taskID)
			}
			matchedLocalEvent = true
			return nil
		} else if !errors.Is(aErr, sql.ErrNoRows) {
			return aErr
		}
		return nil
	})
	return matchedLocalEvent, err
}

// BeginHumanTaskReactionAction durably records a recoverable reaction action BEFORE Hub delivers
// feedback to busd. Kept as a convenience wrapper around PrepareHumanTaskReactionAction.
func (s *Store) BeginHumanTaskReactionAction(
	ctx context.Context,
	taskID, actorID string,
	req protocol.TaskReactionRequest,
) (*protocol.EventRecord, string, error) {
	existingEv, act, _, err := s.PrepareHumanTaskReactionAction(ctx, taskID, actorID, req)
	return existingEv, act.MsgID, err
}

// PrepareHumanTaskReactionAction durably records or loads a recoverable reaction action in task_reaction_actions,
// reporting whether a new journal entry was inserted vs already present from an earlier delivery attempt.
func (s *Store) PrepareHumanTaskReactionAction(
	ctx context.Context,
	taskID, actorID string,
	req protocol.TaskReactionRequest,
) (*protocol.EventRecord, PendingTaskReactionAction, bool, error) {
	var act PendingTaskReactionAction
	taskID = strings.TrimSpace(taskID)
	targetID := strings.TrimSpace(req.TargetID)
	actionID := strings.TrimSpace(req.ActionID)
	if taskID == "" || targetID == "" || actionID == "" || !req.Emoji.IsValid() {
		return nil, act, false, fmt.Errorf("%w: targetId, valid emoji, and actionId are required", ErrInvalidInput)
	}
	if strings.TrimSpace(actorID) == "" {
		actorID = "owner"
	}
	activeInt := 0
	if req.Active {
		activeInt = 1
	}
	evID := reactionEventID(taskID, actionID)
	now := time.Now().UnixMilli()

	var existingEv *protocol.EventRecord
	var createdNew bool
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		var archivedAt sql.NullInt64
		if err := tx.QueryRowContext(ctx, `SELECT archived_at FROM tasks WHERE task_id = ?`, taskID).Scan(&archivedAt); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("%w: task %s", ErrNotFound, taskID)
			}
			return err
		}
		if archivedAt.Valid {
			return fmt.Errorf("%w: task %s", ErrTaskArchived, taskID)
		}

		// 1. Check already-committed timeline event.
		row := tx.QueryRowContext(ctx, `
			SELECT seq, event_id, stream_id, project_id, task_id, attempt_id,
			       actor_kind, actor_id, kind, visibility, payload_json, created_at
			FROM events WHERE event_id = ? AND task_id = ?
		`, evID, taskID)
		if rec, scanErr := scanEventRecord(row); scanErr == nil {
			exTarget, _ := rec.Payload["targetId"].(string)
			exEmoji, _ := rec.Payload["emoji"].(string)
			exActive, _ := rec.Payload["active"].(bool)
			if exTarget != targetID || exEmoji != string(req.Emoji) || exActive != req.Active {
				return fmt.Errorf("%w: actionId already used for a different reaction payload", ErrConflict)
			}
			existingEv = &rec
			msgID, _ := rec.Payload["msgId"].(string)
			act = PendingTaskReactionAction{
				TaskID:            taskID,
				ActionID:          actionID,
				ActorID:           actorID,
				TargetID:          targetID,
				Emoji:             req.Emoji,
				Active:            req.Active,
				MsgID:             strings.TrimSpace(msgID),
				EventID:           rec.EventID,
				DeliveryAttempted: true,
			}
			return nil
		} else if !errors.Is(scanErr, sql.ErrNoRows) {
			return scanErr
		}

		// 2. Check existing pending/settled action journal entry.
		var curActor, curTarget, curEmoji, curMsgID, curEventID string
		var curActive, curAttempted int
		var curCreated, curUpdated int64
		qErr := tx.QueryRowContext(ctx, `
			SELECT actor_id, target_id, emoji, active, msg_id, event_id, COALESCE(delivery_attempted, 0), created_at, updated_at
			FROM task_reaction_actions
			WHERE task_id = ? AND action_id = ?
		`, taskID, actionID).Scan(&curActor, &curTarget, &curEmoji, &curActive, &curMsgID, &curEventID, &curAttempted, &curCreated, &curUpdated)
		if qErr == nil {
			if curTarget != targetID || curEmoji != string(req.Emoji) || (curActive != 0) != req.Active {
				return fmt.Errorf("%w: actionId already used for a different reaction payload", ErrConflict)
			}
			if strings.HasPrefix(curEventID, "superseded:") {
				supEvID := strings.TrimPrefix(curEventID, "superseded:")
				sRow := tx.QueryRowContext(ctx, `
					SELECT seq, event_id, stream_id, project_id, task_id, attempt_id,
					       actor_kind, actor_id, kind, visibility, payload_json, created_at
					FROM events WHERE event_id = ? AND task_id = ?
				`, supEvID, taskID)
				if sRec, sErr := scanEventRecord(sRow); sErr == nil {
					existingEv = &sRec
				}
			}
			act = PendingTaskReactionAction{
				TaskID:            taskID,
				ActionID:          actionID,
				ActorID:           curActor,
				TargetID:          curTarget,
				Emoji:             protocol.ReactionEmoji(curEmoji),
				Active:            curActive != 0,
				MsgID:             strings.TrimSpace(curMsgID),
				EventID:           strings.TrimSpace(curEventID),
				DeliveryAttempted: curAttempted != 0,
				CreatedAt:         curCreated,
				UpdatedAt:         curUpdated,
			}
			return nil
		} else if !errors.Is(qErr, sql.ErrNoRows) {
			return qErr
		}

		_, err := tx.ExecContext(ctx, `
			INSERT INTO task_reaction_actions (
				task_id, action_id, actor_id, target_id, emoji, active, msg_id, event_id, delivery_attempted, created_at, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, '', '', 0, ?, ?)
		`, taskID, actionID, actorID, targetID, string(req.Emoji), activeInt, now, now)
		if err != nil {
			return err
		}
		createdNew = true
		act = PendingTaskReactionAction{
			TaskID:    taskID,
			ActionID:  actionID,
			ActorID:   actorID,
			TargetID:  targetID,
			Emoji:     req.Emoji,
			Active:    req.Active,
			CreatedAt: now,
			UpdatedAt: now,
		}
		return nil
	})
	return existingEv, act, createdNew, err
}

// MarkTaskReactionDeliveryAttempted durably marks a journal entry right before calling busd /v1/messages/say
// so any subsequent transport/timeout/decode ambiguity retains the entry for idempotent reconciliation.
func (s *Store) MarkTaskReactionDeliveryAttempted(ctx context.Context, taskID, actionID string) error {
	taskID = strings.TrimSpace(taskID)
	actionID = strings.TrimSpace(actionID)
	if taskID == "" || actionID == "" {
		return nil
	}
	now := time.Now().UnixMilli()
	return s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			UPDATE task_reaction_actions
			SET delivery_attempted = 1, updated_at = ?
			WHERE task_id = ? AND action_id = ?
		`, now, taskID, actionID)
		return err
	})
}

// AbortUncommittedTaskReactionAction deletes an unsettled pre-delivery action row ONLY when delivery
// to busd was never attempted (delivery_attempted = 0, msg_id = ”, event_id = ”).
func (s *Store) AbortUncommittedTaskReactionAction(ctx context.Context, taskID, actionID string) error {
	taskID = strings.TrimSpace(taskID)
	actionID = strings.TrimSpace(actionID)
	if taskID == "" || actionID == "" {
		return nil
	}
	return s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			DELETE FROM task_reaction_actions
			WHERE task_id = ? AND action_id = ? AND event_id = '' AND msg_id = '' AND COALESCE(delivery_attempted, 0) = 0
		`, taskID, actionID)
		return err
	})
}

// AbortDefinitivelyRejectedTaskReactionAction deletes an unsettled action row ONLY when busd explicitly
// responded with a 4xx rejection proving no message was committed.
func (s *Store) AbortDefinitivelyRejectedTaskReactionAction(ctx context.Context, taskID, actionID string) error {
	taskID = strings.TrimSpace(taskID)
	actionID = strings.TrimSpace(actionID)
	if taskID == "" || actionID == "" {
		return nil
	}
	return s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			DELETE FROM task_reaction_actions
			WHERE task_id = ? AND action_id = ? AND event_id = '' AND msg_id = ''
		`, taskID, actionID)
		return err
	})
}

// PurgeInactiveUnsettledTaskReactionActions deletes unsettled reaction journal rows belonging to
// deleted or archived tasks in a committed transaction so reconciliation never retries dead tasks.
func (s *Store) PurgeInactiveUnsettledTaskReactionActions(ctx context.Context) error {
	return s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			DELETE FROM task_reaction_actions
			WHERE event_id = ''
			  AND (
			    NOT EXISTS (SELECT 1 FROM tasks t WHERE t.task_id = task_reaction_actions.task_id)
			    OR EXISTS (SELECT 1 FROM tasks t WHERE t.task_id = task_reaction_actions.task_id AND t.archived_at IS NOT NULL)
			  )
		`)
		return err
	})
}

// CheckTaskActiveOrPurgeReactionAction verifies taskID exists and is unarchived BEFORE attempting
// busd delivery; if missing or archived, it commits deletion of unsettled journal rows first and
// then returns ErrNotFound or ErrTaskArchived.
func (s *Store) CheckTaskActiveOrPurgeReactionAction(ctx context.Context, taskID, actionID string) error {
	taskID = strings.TrimSpace(taskID)
	actionID = strings.TrimSpace(actionID)
	var taskMissing, taskArchived bool
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		var archivedAt sql.NullInt64
		qErr := tx.QueryRowContext(ctx, `SELECT archived_at FROM tasks WHERE task_id = ?`, taskID).Scan(&archivedAt)
		if errors.Is(qErr, sql.ErrNoRows) {
			taskMissing = true
		} else if qErr != nil {
			return qErr
		} else if archivedAt.Valid {
			taskArchived = true
		}
		if taskMissing || taskArchived {
			if actionID != "" {
				_, _ = tx.ExecContext(ctx, `DELETE FROM task_reaction_actions WHERE task_id = ? AND action_id = ? AND event_id = ''`, taskID, actionID)
			} else {
				_, _ = tx.ExecContext(ctx, `DELETE FROM task_reaction_actions WHERE task_id = ? AND event_id = ''`, taskID)
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	if taskMissing {
		return fmt.Errorf("%w: task %s", ErrNotFound, taskID)
	}
	if taskArchived {
		return fmt.Errorf("%w: task %s", ErrTaskArchived, taskID)
	}
	return nil
}

func scanPendingReactionRows(rows *sql.Rows) ([]PendingTaskReactionAction, error) {
	var out []PendingTaskReactionAction
	for rows.Next() {
		var item PendingTaskReactionAction
		var emojiStr string
		var activeInt, attemptedInt int
		if err := rows.Scan(
			&item.TaskID, &item.ActionID, &item.ActorID, &item.TargetID,
			&emojiStr, &activeInt, &item.MsgID, &item.EventID, &attemptedInt,
			&item.CreatedAt, &item.UpdatedAt,
		); err != nil {
			return nil, err
		}
		item.Emoji = protocol.ReactionEmoji(emojiStr)
		item.Active = activeInt != 0
		item.DeliveryAttempted = attemptedInt != 0
		out = append(out, item)
	}
	return out, rows.Err()
}

// ListUnsettledTaskReactionActions returns pending reaction actions ordered strictly by durable
// insertion sequence (rowid ASC) so reconciliation preserves exact toggle ordering.
func (s *Store) ListUnsettledTaskReactionActions(ctx context.Context) ([]PendingTaskReactionAction, error) {
	var out []PendingTaskReactionAction
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			SELECT r.task_id, r.action_id, r.actor_id, r.target_id, r.emoji, r.active,
			       r.msg_id, r.event_id, COALESCE(r.delivery_attempted, 0), r.created_at, r.updated_at
			FROM task_reaction_actions r
			JOIN tasks t ON t.task_id = r.task_id
			WHERE r.event_id = '' AND t.archived_at IS NULL
			ORDER BY r.rowid ASC
			LIMIT 200
		`)
		if err != nil {
			return err
		}
		defer rows.Close()
		var scanErr error
		out, scanErr = scanPendingReactionRows(rows)
		return scanErr
	})
	return out, err
}

// ListUnsettledTaskReactionActionsForTask returns all unsettled reaction actions for taskID in rowid ASC order.
func (s *Store) ListUnsettledTaskReactionActionsForTask(ctx context.Context, taskID string) ([]PendingTaskReactionAction, error) {
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return nil, nil
	}
	var out []PendingTaskReactionAction
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			SELECT task_id, action_id, actor_id, target_id, emoji, active,
			       msg_id, event_id, COALESCE(delivery_attempted, 0), created_at, updated_at
			FROM task_reaction_actions
			WHERE task_id = ? AND event_id = ''
			ORDER BY rowid ASC
		`, taskID)
		if err != nil {
			return err
		}
		defer rows.Close()
		var scanErr error
		out, scanErr = scanPendingReactionRows(rows)
		return scanErr
	})
	return out, err
}

// HasUnsettledTaskReactionActionsWithoutMsgID reports whether taskID currently has any journal entry
// awaiting msg_id settlement (used to decide whether a busd peek failure during agent reply must retry).
func (s *Store) HasUnsettledTaskReactionActionsWithoutMsgID(ctx context.Context, taskID string) (bool, error) {
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return false, nil
	}
	var count int
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `
			SELECT COUNT(*) FROM task_reaction_actions
			WHERE task_id = ? AND msg_id = ''
		`, taskID).Scan(&count)
	})
	return count > 0, err
}

// ValidateAndBindPendingReactionFeedback verifies busd message reaction metadata against taskID's
// committed events or task_reaction_actions journal and binds msgID onto any matching pending journal row.
func (s *Store) ValidateAndBindPendingReactionFeedback(
	ctx context.Context,
	taskID, actionID, targetID, emojiStr string,
	active bool,
	msgID string,
) (string, bool, error) {
	taskID = strings.TrimSpace(taskID)
	actionID = strings.TrimSpace(actionID)
	targetID = strings.TrimSpace(targetID)
	emojiStr = strings.TrimSpace(emojiStr)
	msgID = strings.TrimSpace(msgID)
	if taskID == "" || actionID == "" || targetID == "" || msgID == "" || !protocol.ReactionEmoji(emojiStr).IsValid() {
		return "", false, nil
	}
	now := time.Now().UnixMilli()
	var matched bool
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		var curTarget, curEmoji, curMsgID string
		var curActive int
		qErr := tx.QueryRowContext(ctx, `
			SELECT target_id, emoji, active, msg_id
			FROM task_reaction_actions
			WHERE task_id = ? AND action_id = ?
		`, taskID, actionID).Scan(&curTarget, &curEmoji, &curActive, &curMsgID)
		if qErr == nil {
			if curTarget != targetID || curEmoji != emojiStr || (curActive != 0) != active {
				return nil
			}
			if curMsgID != "" && curMsgID != msgID {
				return nil
			}
			if curMsgID == "" {
				if _, uErr := tx.ExecContext(ctx, `
					UPDATE task_reaction_actions
					SET msg_id = ?, delivery_attempted = 1, updated_at = ?
					WHERE task_id = ? AND action_id = ? AND msg_id = ''
				`, msgID, now, taskID, actionID); uErr != nil {
					return uErr
				}
			}
			matched = true
			return nil
		}
		if !errors.Is(qErr, sql.ErrNoRows) {
			return qErr
		}

		// Also check committed timeline event by deterministic event_id.
		evID := reactionEventID(taskID, actionID)
		var raw string
		eErr := tx.QueryRowContext(ctx, `
			SELECT payload_json FROM events WHERE event_id = ? AND task_id = ?
		`, evID, taskID).Scan(&raw)
		if eErr == nil {
			var p protocol.BusReactionPayload
			if json.Unmarshal([]byte(raw), &p) == nil &&
				p.Sender == "human" &&
				strings.TrimSpace(p.TargetID) == targetID &&
				string(p.Emoji) == emojiStr &&
				p.Active == active &&
				(strings.TrimSpace(p.MsgID) == "" || strings.TrimSpace(p.MsgID) == msgID) {
				matched = true
			}
			return nil
		}
		if !errors.Is(eErr, sql.ErrNoRows) {
			return eErr
		}
		return nil
	})
	if err != nil || !matched {
		return "", false, err
	}
	return targetID, true, nil
}

// RecordHumanTaskReaction persists an idempotent bus.reaction timeline event for a human reaction action
// and marks any corresponding task_reaction_actions journal entry settled in the same transaction.
// If the task was archived or deleted concurrently, commits journal cleanup BEFORE returning the error.
func (s *Store) RecordHumanTaskReaction(
	ctx context.Context,
	taskID, actorID string,
	req protocol.TaskReactionRequest,
	msgID string,
) (protocol.EventRecord, bool, error) {
	var ev protocol.EventRecord
	var deduplicated bool
	taskID = strings.TrimSpace(taskID)
	targetID := strings.TrimSpace(req.TargetID)
	actionID := strings.TrimSpace(req.ActionID)
	msgID = strings.TrimSpace(msgID)
	if taskID == "" || targetID == "" || actionID == "" || !req.Emoji.IsValid() {
		return ev, false, fmt.Errorf("%w: targetId, valid emoji, and actionId are required", ErrInvalidInput)
	}
	if strings.TrimSpace(actorID) == "" {
		actorID = "owner"
	}
	activeInt := 0
	if req.Active {
		activeInt = 1
	}
	evID := reactionEventID(taskID, actionID)
	now := time.Now().UnixMilli()

	var taskMissing, taskArchived bool
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		var projectID string
		var archivedAt sql.NullInt64
		if err := tx.QueryRowContext(ctx, `SELECT project_id, archived_at FROM tasks WHERE task_id = ?`, taskID).Scan(&projectID, &archivedAt); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				taskMissing = true
				_, _ = tx.ExecContext(ctx, `DELETE FROM task_reaction_actions WHERE task_id = ? AND event_id = ''`, taskID)
				return nil
			}
			return err
		}
		if archivedAt.Valid {
			taskArchived = true
			_, _ = tx.ExecContext(ctx, `DELETE FROM task_reaction_actions WHERE task_id = ? AND action_id = ? AND event_id = ''`, taskID, actionID)
			return nil
		}

		row := tx.QueryRowContext(ctx, `
			SELECT seq, event_id, stream_id, project_id, task_id, attempt_id,
			       actor_kind, actor_id, kind, visibility, payload_json, created_at
			FROM events WHERE event_id = ?
		`, evID)
		if existing, scanErr := scanEventRecord(row); scanErr == nil {
			ev = existing
			deduplicated = true
			_, _ = tx.ExecContext(ctx, `
				UPDATE task_reaction_actions
				SET msg_id = CASE WHEN ? != '' THEN ? ELSE msg_id END,
				    event_id = ?, delivery_attempted = 1, updated_at = ?
				WHERE task_id = ? AND action_id = ?
			`, msgID, msgID, evID, now, taskID, actionID)
			return nil
		} else if !errors.Is(scanErr, sql.ErrNoRows) {
			return scanErr
		}

		// Ordering guard: if a newer journal action for the exact same (task_id, target_id, emoji)
		// already committed an event with a higher seq, record msg_id for reverse-correlation and
		// mark this older action superseded rather than appending an out-of-order bus.reaction event.
		var curRowID int64
		if rErr := tx.QueryRowContext(ctx, `
			SELECT rowid FROM task_reaction_actions WHERE task_id = ? AND action_id = ?
		`, taskID, actionID).Scan(&curRowID); rErr == nil && curRowID > 0 {
			var newerEvID string
			nErr := tx.QueryRowContext(ctx, `
				SELECT event_id
				FROM task_reaction_actions
				WHERE task_id = ? AND target_id = ? AND emoji = ?
				  AND rowid > ? AND event_id != '' AND event_id NOT LIKE 'superseded:%'
				ORDER BY rowid DESC
				LIMIT 1
			`, taskID, targetID, string(req.Emoji), curRowID).Scan(&newerEvID)
			if nErr == nil && strings.TrimSpace(newerEvID) != "" {
				nRow := tx.QueryRowContext(ctx, `
					SELECT seq, event_id, stream_id, project_id, task_id, attempt_id,
					       actor_kind, actor_id, kind, visibility, payload_json, created_at
					FROM events WHERE event_id = ? AND task_id = ?
				`, newerEvID, taskID)
				if newerRec, sErr := scanEventRecord(nRow); sErr == nil {
					_, uErr := tx.ExecContext(ctx, `
						UPDATE task_reaction_actions
						SET msg_id = CASE WHEN ? != '' THEN ? ELSE msg_id END,
						    event_id = ?, delivery_attempted = 1, updated_at = ?
						WHERE task_id = ? AND action_id = ?
					`, msgID, msgID, "superseded:"+newerRec.EventID, now, taskID, actionID)
					if uErr != nil {
						return uErr
					}
					ev = newerRec
					deduplicated = true
					return nil
				}
			}
		}

		payload := map[string]any{
			"targetId": targetID,
			"emoji":    string(req.Emoji),
			"active":   req.Active,
			"actionId": actionID,
			"sender":   "human",
		}
		if msgID != "" {
			payload["msgId"] = msgID
		}

		rec, err := insertEventTx(ctx, tx, eventInsert{
			EventID:    evID,
			StreamID:   "task:" + taskID,
			ProjectID:  projectID,
			TaskID:     taskID,
			ActorKind:  protocol.ActorHuman,
			ActorID:    actorID,
			Kind:       protocol.EventBusReaction,
			Visibility: protocol.VisibilityTimeline,
			Payload:    payload,
			CreatedAt:  now,
		})
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `
			INSERT INTO task_reaction_actions (
				task_id, action_id, actor_id, target_id, emoji, active, msg_id, event_id, delivery_attempted, created_at, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, 1, ?, ?)
			ON CONFLICT(task_id, action_id) DO UPDATE SET
				msg_id = CASE WHEN excluded.msg_id != '' THEN excluded.msg_id ELSE task_reaction_actions.msg_id END,
				event_id = excluded.event_id,
				delivery_attempted = 1,
				updated_at = excluded.updated_at
		`, taskID, actionID, actorID, targetID, string(req.Emoji), activeInt, msgID, evID, now, now)
		if err != nil {
			return err
		}
		ev = rec
		return nil
	})
	if err != nil {
		return ev, false, err
	}
	if taskMissing {
		return ev, false, fmt.Errorf("%w: task %s", ErrNotFound, taskID)
	}
	if taskArchived {
		return ev, false, fmt.Errorf("%w: task %s", ErrTaskArchived, taskID)
	}
	return ev, deduplicated, nil
}

// loadTaskLatestReactionEventsTx returns the latest bus.reaction EventRecord per (targetId, sender, emoji)
// across taskID's entire history so reactions remain accurate even after 500+ newer timeline events.
func loadTaskLatestReactionEventsTx(ctx context.Context, tx *sql.Tx, taskID string) ([]protocol.EventRecord, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT seq, event_id, stream_id, project_id, task_id, attempt_id,
		       actor_kind, actor_id, kind, visibility, payload_json, created_at
		FROM events
		WHERE task_id = ? AND kind = ?
		ORDER BY seq ASC
	`, taskID, string(protocol.EventBusReaction))
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	type keyPos struct {
		key string
		ev  protocol.EventRecord
	}
	indexByKey := map[string]int{}
	var ordered []keyPos
	for rows.Next() {
		ev, err := scanEventRecord(rows)
		if err != nil {
			return nil, err
		}
		targetID, _ := ev.Payload["targetId"].(string)
		targetID = strings.TrimSpace(targetID)
		emojiStr, _ := ev.Payload["emoji"].(string)
		emoji := protocol.ReactionEmoji(strings.TrimSpace(emojiStr))
		if targetID == "" || !emoji.IsValid() {
			continue
		}
		senderRaw, _ := ev.Payload["sender"].(string)
		sender := "human"
		if strings.TrimSpace(senderRaw) == "agent" || ev.ActorKind == protocol.ActorAgent {
			sender = "agent"
		}
		k := targetID + "\x00" + sender + "\x00" + string(emoji)
		if idx, ok := indexByKey[k]; ok {
			ordered[idx].ev = ev
		} else {
			indexByKey[k] = len(ordered)
			ordered = append(ordered, keyPos{key: k, ev: ev})
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(ordered) == 0 {
		return nil, nil
	}
	out := make([]protocol.EventRecord, 0, len(ordered))
	for _, item := range ordered {
		out = append(out, item.ev)
	}
	return out, nil
}

// ResolveReactionTargetByFeedbackMsgID checks whether replyToMsgID references a human reaction feedback
// message across taskID's full reaction history and returns the original targetId that the feedback pointed at.
func (s *Store) ResolveReactionTargetByFeedbackMsgID(ctx context.Context, taskID, replyToMsgID string) (string, bool, error) {
	taskID = strings.TrimSpace(taskID)
	replyToMsgID = strings.TrimSpace(replyToMsgID)
	if taskID == "" || replyToMsgID == "" {
		return "", false, nil
	}
	var targetID string
	var found bool
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		var raw string
		qErr := tx.QueryRowContext(ctx, `
			SELECT payload_json
			FROM events
			WHERE task_id = ? AND kind = ?
			  AND (json_extract(payload_json, '$.msgId') = ? OR event_id = ?)
			ORDER BY seq DESC
			LIMIT 1
		`, taskID, string(protocol.EventBusReaction), replyToMsgID, replyToMsgID).Scan(&raw)
		if qErr == nil {
			var p protocol.BusReactionPayload
			if json.Unmarshal([]byte(raw), &p) == nil && p.Sender == "human" && strings.TrimSpace(p.TargetID) != "" {
				targetID = strings.TrimSpace(p.TargetID)
				found = true
				return nil
			}
		} else if !errors.Is(qErr, sql.ErrNoRows) {
			return qErr
		}

		// Fallback to unsettled/settled reaction action journal by msg_id.
		var journalTarget string
		jErr := tx.QueryRowContext(ctx, `
			SELECT target_id FROM task_reaction_actions
			WHERE task_id = ? AND msg_id = ?
			ORDER BY rowid DESC LIMIT 1
		`, taskID, replyToMsgID).Scan(&journalTarget)
		if jErr == nil && strings.TrimSpace(journalTarget) != "" {
			targetID = strings.TrimSpace(journalTarget)
			found = true
			return nil
		}
		if jErr != nil && !errors.Is(jErr, sql.ErrNoRows) {
			return jErr
		}
		return nil
	})
	return targetID, found, err
}

// RecordAgentReactionReply records a reverse Agent emoji response correlated back to the original targetId.
func (s *Store) RecordAgentReactionReply(
	ctx context.Context,
	taskID, attemptID, actorID, targetID, replyToMsgID string,
	emoji protocol.ReactionEmoji,
	idempotencyKey string,
) (protocol.EventRecord, error) {
	var ev protocol.EventRecord
	taskID = strings.TrimSpace(taskID)
	attemptID = strings.TrimSpace(attemptID)
	actorID = strings.TrimSpace(actorID)
	targetID = strings.TrimSpace(targetID)
	replyToMsgID = strings.TrimSpace(replyToMsgID)
	if taskID == "" || targetID == "" || !emoji.IsValid() {
		return ev, fmt.Errorf("%w: taskId, targetId, and valid emoji are required", ErrInvalidInput)
	}
	if actorID == "" {
		actorID = "agent"
	}

	var evID string
	if idem := strings.TrimSpace(idempotencyKey); idem != "" {
		evID = agentReactionEventID(taskID, attemptID, idem)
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

		if evID != "" {
			row := tx.QueryRowContext(ctx, `
				SELECT seq, event_id, stream_id, project_id, task_id, attempt_id,
				       actor_kind, actor_id, kind, visibility, payload_json, created_at
				FROM events WHERE event_id = ?
			`, evID)
			if existing, scanErr := scanEventRecord(row); scanErr == nil {
				ev = existing
				return nil
			} else if !errors.Is(scanErr, sql.ErrNoRows) {
				return scanErr
			}
		}

		payload := map[string]any{
			"targetId": targetID,
			"emoji":    string(emoji),
			"active":   true,
			"sender":   "agent",
		}
		if replyToMsgID != "" {
			payload["replyToMsgId"] = replyToMsgID
		}

		rec, err := insertEventTx(ctx, tx, eventInsert{
			EventID:    evID,
			StreamID:   "task:" + taskID,
			ProjectID:  projectID,
			TaskID:     taskID,
			AttemptID:  attemptID,
			ActorKind:  protocol.ActorAgent,
			ActorID:    actorID,
			Kind:       protocol.EventBusReaction,
			Visibility: protocol.VisibilityTimeline,
			Payload:    payload,
			CreatedAt:  now,
		})
		if err != nil {
			return err
		}
		ev = rec
		return nil
	})
	return ev, err
}
