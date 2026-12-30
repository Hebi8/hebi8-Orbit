package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

const maxSeenEventIDBytes = 128

// MarkTasksSeenResult reports the monotonically merged seen watermarks and optional WS broadcast events.
type MarkTasksSeenResult struct {
	Response    protocol.MarkTasksSeenResponse
	Event       *protocol.EventRecord
	ExtraEvents []protocol.EventRecord
}

func sanitizeSeenEventID(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(min(len(trimmed), maxSeenEventIDBytes))
	for _, r := range trimmed {
		if unicode.IsControl(r) || unicode.IsSpace(r) || r == '&' || r == '<' || r == '>' || r == '"' || r == '\'' {
			continue
		}
		n := utf8.RuneLen(r)
		if n <= 0 || b.Len()+n > maxSeenEventIDBytes {
			break
		}
		b.WriteRune(r)
	}
	return b.String()
}

type seenSyncCandidate struct {
	readyVersion int64
	seenEventSeq int64
	seenEventID  string
}

// MarkTasksSeen monotonically advances tasks.seen_ready_version and/or tasks.seen_event_seq/seen_event_id
// inside a single BEGIN IMMEDIATE transaction without bumping ready_version or updated_at.
// When seen_event_seq advances on a human-participated task, human_ack_seq also advances up to
// MIN(clampedSeq, human_notify_seq) without modifying hebi8_ack_seq.
// Emits a single EventTasksSeenUpdated ("task.seen_updated") on stream "global" when one or more rows advance.
func (s *Store) MarkTasksSeen(ctx context.Context, entries []protocol.SeenTaskSyncEntry, actorID string) (MarkTasksSeenResult, error) {
	out := MarkTasksSeenResult{
		Response: protocol.MarkTasksSeenResponse{
			SeenTasks: map[string]int64{},
		},
	}
	if len(entries) == 0 {
		return out, nil
	}
	dedup := make(map[string]seenSyncCandidate, len(entries))
	order := make([]string, 0, len(entries))
	for _, e := range entries {
		tid := strings.TrimSpace(e.TaskID)
		if tid == "" || (e.ReadyVersion <= 0 && e.SeenEventSeq <= 0) {
			continue
		}
		cleanEvID := sanitizeSeenEventID(e.SeenEventID)
		prev, ok := dedup[tid]
		if !ok {
			cand := seenSyncCandidate{}
			if e.ReadyVersion > 0 {
				cand.readyVersion = e.ReadyVersion
			}
			if e.SeenEventSeq > 0 {
				cand.seenEventSeq = e.SeenEventSeq
				cand.seenEventID = cleanEvID
			}
			dedup[tid] = cand
			order = append(order, tid)
			continue
		}
		if e.ReadyVersion > prev.readyVersion {
			prev.readyVersion = e.ReadyVersion
		}
		if e.SeenEventSeq > prev.seenEventSeq {
			prev.seenEventSeq = e.SeenEventSeq
			prev.seenEventID = cleanEvID
		} else if e.SeenEventSeq > 0 && e.SeenEventSeq == prev.seenEventSeq && prev.seenEventID == "" && cleanEvID != "" {
			prev.seenEventID = cleanEvID
		}
		dedup[tid] = prev
	}
	if len(order) == 0 {
		return out, nil
	}
	if strings.TrimSpace(actorID) == "" {
		actorID = "human"
	}
	now := time.Now().UnixMilli()

	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		var updated []protocol.SeenTaskSyncEntry

		for _, tid := range order {
			cand := dedup[tid]
			var readyVer, seenVer, seenEvSeq int64
			var seenEvID string
			err := tx.QueryRowContext(ctx, `
				SELECT ready_version, seen_ready_version, seen_event_seq, seen_event_id
				FROM tasks WHERE task_id = ?
			`, tid).Scan(&readyVer, &seenVer, &seenEvSeq, &seenEvID)
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			if err != nil {
				return err
			}

			changed := false
			if cand.readyVersion > 0 {
				clampedVer := min(cand.readyVersion, readyVer)
				if clampedVer > seenVer {
					if _, err := tx.ExecContext(ctx, `
						UPDATE tasks SET seen_ready_version = ? WHERE task_id = ? AND seen_ready_version < ?
					`, clampedVer, tid, clampedVer); err != nil {
						return err
					}
					seenVer = clampedVer
					changed = true
				}
			}

			if cand.seenEventSeq > 0 {
				var maxTaskSeq int64
				if err := tx.QueryRowContext(ctx, `
					SELECT COALESCE(MAX(seq), 0) FROM events WHERE task_id = ?
				`, tid).Scan(&maxTaskSeq); err != nil {
					return err
				}
				clampedSeq := min(cand.seenEventSeq, maxTaskSeq)

				if clampedSeq > seenEvSeq {
					nextEvID := ""
					if clampedSeq == cand.seenEventSeq && cand.seenEventID != "" {
						nextEvID = cand.seenEventID
					} else {
						var lookedUp string
						lErr := tx.QueryRowContext(ctx, `
							SELECT event_id FROM events WHERE task_id = ? AND seq <= ? ORDER BY seq DESC LIMIT 1
						`, tid, clampedSeq).Scan(&lookedUp)
						if lErr == nil {
							nextEvID = sanitizeSeenEventID(lookedUp)
						} else if !errors.Is(lErr, sql.ErrNoRows) {
							return lErr
						}
					}

					if _, err := tx.ExecContext(ctx, `
						UPDATE tasks SET seen_event_seq = ?, seen_event_id = ?
						WHERE task_id = ? AND seen_event_seq < ?
					`, clampedSeq, nextEvID, tid, clampedSeq); err != nil {
						return err
					}
					seenEvSeq = clampedSeq
					seenEvID = nextEvID
					changed = true
				}

				if clampedSeq > 0 {
					var projectID, title, nKind, nSummary string
					var activeInt, subInt int
					var prevAckSeq, notifySeq int64
					hErr := tx.QueryRowContext(ctx, `
						SELECT t.project_id, t.title, h.active, h.human_subscribed, h.human_ack_seq,
						       h.human_notify_seq, h.human_notify_kind, h.human_notify_summary
						FROM human_participated_tasks h
						JOIN tasks t ON t.task_id = h.task_id
						WHERE h.task_id = ?
					`, tid).Scan(&projectID, &title, &activeInt, &subInt, &prevAckSeq, &notifySeq, &nKind, &nSummary)
					if hErr == nil && notifySeq > 0 && clampedSeq > prevAckSeq {
						nextAck := min(clampedSeq, notifySeq)
						if nextAck > prevAckSeq {
							if _, err := tx.ExecContext(ctx, `
								UPDATE human_participated_tasks
								SET human_ack_seq = MAX(human_ack_seq, ?)
								WHERE task_id = ? AND human_ack_seq < ?
							`, nextAck, tid, nextAck); err != nil {
								return err
							}
							if activeInt != 0 && subInt != 0 && notifySeq > prevAckSeq && notifySeq <= nextAck {
								nEv, nErr := emitHumanNotifyUpdatedEventTx(
									ctx, tx, tid, projectID, title, true,
									nextAck, notifySeq, nKind, nSummary,
									protocol.ActorHuman, actorID, now,
								)
								if nErr != nil {
									return nErr
								}
								out.ExtraEvents = append(out.ExtraEvents, nEv)
							}
						}
					} else if hErr != nil && !errors.Is(hErr, sql.ErrNoRows) {
						return hErr
					}
				}
			}

			if changed {
				entry := protocol.SeenTaskSyncEntry{TaskID: tid}
				if seenVer > 0 {
					entry.ReadyVersion = seenVer
				}
				if seenEvSeq > 0 {
					entry.SeenEventSeq = seenEvSeq
					entry.SeenEventID = seenEvID
				}
				updated = append(updated, entry)
			}
			if seenVer > 0 {
				out.Response.SeenTasks[tid] = seenVer
			}
			if seenEvSeq > 0 {
				if out.Response.SeenEvents == nil {
					out.Response.SeenEvents = map[string]protocol.SeenEventCursor{}
				}
				out.Response.SeenEvents[tid] = protocol.SeenEventCursor{
					Seq:     seenEvSeq,
					EventID: seenEvID,
				}
			}
		}

		out.Response.Updated = updated
		if len(updated) > 0 {
			ev, err := insertEventTx(ctx, tx, eventInsert{
				StreamID:   "global",
				ActorKind:  protocol.ActorHuman,
				ActorID:    actorID,
				Kind:       protocol.EventTasksSeenUpdated,
				Visibility: protocol.VisibilityTimeline,
				Payload: map[string]any{
					"entries": updated,
				},
				CreatedAt: now,
			})
			if err != nil {
				return err
			}
			out.Event = &ev
		}
		return nil
	})
	return out, err
}

func loadWorkspaceSeenTasksTx(ctx context.Context, tx *sql.Tx) (map[string]int64, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT task_id, MIN(seen_ready_version, ready_version)
		FROM tasks
		WHERE seen_ready_version > 0
		ORDER BY updated_at DESC
		LIMIT 4000
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int64{}
	for rows.Next() {
		var tid string
		var ver int64
		if err := rows.Scan(&tid, &ver); err != nil {
			return nil, err
		}
		if tid != "" && ver > 0 {
			out[tid] = ver
		}
	}
	return out, rows.Err()
}

func loadWorkspaceSeenEventsTx(ctx context.Context, tx *sql.Tx) (map[string]protocol.SeenEventCursor, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT task_id, seen_event_seq, seen_event_id
		FROM tasks
		WHERE seen_event_seq > 0
		ORDER BY updated_at DESC
		LIMIT 4000
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]protocol.SeenEventCursor{}
	for rows.Next() {
		var tid, evID string
		var seq int64
		if err := rows.Scan(&tid, &seq, &evID); err != nil {
			return nil, err
		}
		if tid != "" && seq > 0 {
			out[tid] = protocol.SeenEventCursor{
				Seq:     seq,
				EventID: evID,
			}
		}
	}
	return out, rows.Err()
}

// GetTaskHumanReadStatus summarizes how many visible user-facing assistant replies on taskID
// remain unread beyond tasks.seen_event_seq, matching assistant_reply.go segmentation,
// human-input epoch resets, and silent turn-close ("Done" / "Done.") suppression:
//   - "" when the task does not exist or has zero prior visible user-facing assistant replies
//   - "all" when every prior visible assistant reply has seq <= seen_event_seq
//   - "unread:<N>,last_seen:<eventId>" (or "unread:<N>" when seen_event_id is empty) otherwise
func (s *Store) GetTaskHumanReadStatus(ctx context.Context, taskID string) (string, error) {
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return "", nil
	}
	var status string
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		var seenSeq int64
		var seenEventID string
		err := tx.QueryRowContext(ctx, `
			SELECT seen_event_seq, seen_event_id FROM tasks WHERE task_id = ?
		`, taskID).Scan(&seenSeq, &seenEventID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}

		rows, err := tx.QueryContext(ctx, `
			SELECT e.seq,
			       COALESCE(e.event_id, ''),
			       COALESCE(e.attempt_id, ''),
			       COALESCE(a.turn_presence_mode, ''),
			       CASE WHEN e.kind = 'acp.message_batch' THEN e.payload_json ELSE '' END,
			       CASE WHEN (
			         e.kind = 'attempt.input_injected'
			         OR (e.kind = 'queue.updated' AND e.actor_id = 'bus_read' AND json_extract(e.payload_json, '$.consumedInTurn') = 1)
			       ) AND EXISTS (
			         SELECT 1 FROM task_pending_inputs i
			         WHERE i.input_id = json_extract(e.payload_json, '$.inputId')
			           AND i.task_id = e.task_id
			           AND i.dispatched_attempt_id = e.attempt_id
			           AND i.source = 'human'
			           AND i.state = 'dispatched'
			       ) THEN 1 ELSE 0 END AS is_human_input
			FROM events e
			LEFT JOIN attempts a ON a.attempt_id = e.attempt_id
			WHERE e.task_id = ?
			  AND (
			    e.kind IN ('acp.message_batch', 'acp.thought_batch', 'acp.tool_call', 'acp.compact_done', 'attempt.input_injected')
			    OR (e.kind = 'queue.updated' AND json_extract(e.payload_json, '$.consumedInTurn') = 1)
			  )
			  AND COALESCE(json_extract(e.payload_json, '$.late_arrival'), 0) = 0
			ORDER BY e.seq ASC
		`, taskID)
		if err != nil {
			return err
		}
		defer rows.Close()

		var (
			replySeqs        []int64
			curAttemptID     string
			curAttemptMode   string
			hasAttempt       bool
			attHasSay        bool
			attHasHumanInput bool
			attEpoch         int
			bubbleEpoch      = make(map[string]int)
			bubbleDetail     = make(map[string]string)
			attSeqs          []int64
			epochHasSay      bool
			epochHasFinalSay bool
			epochLastSaySeq  int64
			epochFinalSeq    int64
			epochProseSeq    int64
			segStarted       bool
			segMsgID         string
			segPhase         protocol.AssistantPhase
			segMaxSeq        int64
			segText          strings.Builder
		)
		flushSeg := func() {
			if !segStarted {
				return
			}
			txt := strings.TrimSpace(segText.String())
			if segPhase != protocol.PhaseCommentary && txt != "" && !isSilentTurnCloseToken(txt) {
				if segPhase == protocol.PhaseFinalAnswer {
					epochFinalSeq = segMaxSeq
				} else {
					epochProseSeq = segMaxSeq
				}
			}
			segStarted = false
			segMsgID = ""
			segPhase = ""
			segMaxSeq = 0
			segText.Reset()
		}
		flushEpoch := func() {
			flushSeg()
			if !epochHasFinalSay {
				nativeSeq := epochFinalSeq
				if nativeSeq == 0 {
					nativeSeq = epochProseSeq
				}
				if nativeSeq > 0 && (!epochHasSay || nativeSeq > epochLastSaySeq) {
					attSeqs = append(attSeqs, nativeSeq)
				}
			}
			epochHasSay = false
			epochHasFinalSay = false
			epochLastSaySeq = 0
			epochFinalSeq = 0
			epochProseSeq = 0
		}
		flushAttempt := func() {
			flushEpoch()
			isSilentWakeup := (curAttemptMode == protocol.TurnPresenceSubscribedWakeup ||
				curAttemptMode == protocol.TurnPresenceHebi8Patrol) &&
				!attHasSay && !attHasHumanInput
			if !isSilentWakeup && len(attSeqs) > 0 {
				replySeqs = append(replySeqs, attSeqs...)
			}
			attHasSay = false
			attHasHumanInput = false
			attEpoch = 0
			clear(bubbleEpoch)
			clear(bubbleDetail)
			attSeqs = attSeqs[:0]
		}

		for rows.Next() {
			var seq int64
			var eventID, attID, attMode, rawJSON string
			var isHumanInput int
			if err := rows.Scan(&seq, &eventID, &attID, &attMode, &rawJSON, &isHumanInput); err != nil {
				return err
			}

			var chunk assistantChunk
			hasChunk := false
			if rawJSON != "" && json.Unmarshal([]byte(rawJSON), &chunk) == nil {
				hasChunk = true
				// Cross-attempt edits target an earlier attempt's bubble; skip before attempt switching
				// so they never split the current attempt's streaming segment.
				if chunk.Source == "bus_say" && strings.TrimSpace(chunk.EditOf) != "" && strings.TrimSpace(chunk.EditedByAttemptID) != "" {
					continue
				}
			}

			if hasAttempt && attID != curAttemptID {
				flushAttempt()
			}
			curAttemptID = attID
			curAttemptMode = attMode
			hasAttempt = true

			if isHumanInput == 1 {
				attHasHumanInput = true
				flushEpoch()
				attEpoch++
				continue
			}
			if rawJSON == "" {
				flushSeg()
				if epochHasSay {
					epochFinalSeq = 0
					epochProseSeq = 0
				}
				continue
			}
			if !hasChunk {
				continue
			}

			if chunk.Source == "bus_say" {
				flushSeg()
				if targetID := strings.TrimSpace(chunk.EditOf); targetID != "" {
					det := bubbleDetail[targetID]
					if chunk.Detail != nil {
						det = *chunk.Detail
						bubbleDetail[targetID] = det
					}
					if busSayCombinedText(chunk.Text, det) == "" {
						continue
					}
					origEpoch, knownBubble := bubbleEpoch[targetID]
					olderEpoch := (knownBubble && origEpoch < attEpoch) || (!knownBubble && attEpoch > 0)
					if !olderEpoch && !chunk.Interrupted {
						epochHasSay = true
						attHasSay = true
						if seq > epochLastSaySeq {
							epochLastSaySeq = seq
						}
						if chunk.Phase == protocol.PhaseFinalAnswer {
							epochHasFinalSay = true
						}
						epochFinalSeq = 0
						epochProseSeq = 0
					}
					continue
				}
				det := ""
				if chunk.Detail != nil {
					det = *chunk.Detail
				}
				if busSayCombinedText(chunk.Text, det) == "" {
					continue
				}
				bubbleEpoch[eventID] = attEpoch
				bubbleDetail[eventID] = det
				epochHasSay = true
				attHasSay = true
				if chunk.Phase == protocol.PhaseFinalAnswer {
					epochHasFinalSay = true
				}
				epochLastSaySeq = seq
				epochFinalSeq = 0
				epochProseSeq = 0
				attSeqs = append(attSeqs, seq)
				continue
			}
			if chunk.Unsolicited {
				flushSeg()
				continue
			}
			if (chunk.MessageID != "" && chunk.MessageID != segMsgID) || (chunk.Phase != "" && chunk.Phase != segPhase) {
				flushSeg()
			}
			if !segStarted {
				if strings.TrimSpace(chunk.Text) == "" {
					continue
				}
				segStarted = true
				segMsgID = chunk.MessageID
				segPhase = chunk.Phase
			}
			if segPhase != protocol.PhaseCommentary {
				segText.WriteString(chunk.Text)
				segMaxSeq = seq
			}
		}
		if err := rows.Err(); err != nil {
			return err
		}
		flushAttempt()

		if len(replySeqs) == 0 {
			return nil
		}

		unread := 0
		for _, seq := range replySeqs {
			if seq > seenSeq {
				unread++
			}
		}
		if unread == 0 {
			status = "all"
			return nil
		}
		cleanID := sanitizeSeenEventID(seenEventID)
		if cleanID != "" {
			status = fmt.Sprintf("unread:%d,last_seen:%s", unread, cleanID)
		} else {
			status = fmt.Sprintf("unread:%d", unread)
		}
		return nil
	})
	return status, err
}
