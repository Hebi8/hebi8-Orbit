package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

// Anchor the answer to its first raw event. This keeps reaction targets and
// replay stable across streaming chunks, without rewriting raw transcripts.
type assistantReply struct {
	eventID  string
	text     string
	isBusSay bool
}

type attemptReplyDetail struct {
	reply               assistantReply
	hasBusSay           bool
	hasHumanInTurnInput bool
}

type assistantChunk struct {
	Text              string                  `json:"text"`
	Detail            *string                 `json:"detail"`
	MessageID         string                  `json:"messageId"`
	Phase             protocol.AssistantPhase `json:"phase"`
	Source            string                  `json:"source"`
	EditOf            string                  `json:"editOf"`
	EditedByAttemptID string                  `json:"editedByAttemptId"`
	Interrupted       bool                    `json:"interrupted"`
	Unsolicited       bool                    `json:"unsolicited"`
}

func busSayCombinedText(text, detail string) string {
	var parts []string
	if t := strings.TrimSpace(text); t != "" {
		parts = append(parts, t)
	}
	if d := strings.TrimSpace(detail); d != "" {
		parts = append(parts, d)
	}
	return strings.Join(parts, "\n\n")
}

func isSilentTurnCloseToken(text string) bool {
	t := strings.TrimSpace(text)
	return strings.EqualFold(t, "done") || strings.EqualFold(t, "done.")
}

type replyProjection struct {
	finalSay, finalText, prose, say assistantReply
	fallback                        assistantReply
	epoch                           int
	bubbleEpoch                     map[string]int
	bubbleDetail                    map[string]string
	startID, messageID              string
	phase                           protocol.AssistantPhase
	text                            strings.Builder
}

func (p *replyProjection) flush() {
	if p.startID == "" {
		return
	}
	reply := assistantReply{eventID: p.startID, text: strings.TrimSpace(p.text.String())}
	if reply.text != "" && !isSilentTurnCloseToken(reply.text) {
		if p.phase == protocol.PhaseFinalAnswer {
			p.finalText = reply
		} else {
			p.prose = reply
		}
	}
	p.startID, p.messageID, p.phase = "", "", ""
	p.text.Reset()
}

func (p *replyProjection) currentAnswer() assistantReply {
	for _, candidate := range []assistantReply{p.finalSay, p.finalText, p.prose, p.say} {
		if candidate.eventID != "" {
			return candidate
		}
	}
	return assistantReply{}
}

// onWorkBoundary flushes pending raw text at a tool/thought/compaction/non-human
// queue boundary and discards pre-tool chatter whenever a current-epoch say exists.
func (p *replyProjection) onWorkBoundary() {
	p.flush()
	if p.say.eventID != "" {
		p.prose = assistantReply{}
		p.finalText = assistantReply{}
	}
}

// resetForHumanInput begins a fresh reply epoch after an in-turn human message.
// Earlier candidates remain available only as a fallback if no newer reply arrives.
func (p *replyProjection) resetForHumanInput() {
	p.flush()
	if prev := p.currentAnswer(); prev.eventID != "" {
		p.fallback = prev
	}
	p.epoch++
	p.finalSay = assistantReply{}
	p.finalText = assistantReply{}
	p.prose = assistantReply{}
	p.say = assistantReply{}
}

func (p *replyProjection) append(id string, m assistantChunk) {
	if m.Source == "bus_say" {
		p.flush()
		if p.bubbleEpoch == nil {
			p.bubbleEpoch = make(map[string]int)
		}
		if p.bubbleDetail == nil {
			p.bubbleDetail = make(map[string]string)
		}
		if targetID := strings.TrimSpace(m.EditOf); targetID != "" {
			det := p.bubbleDetail[targetID]
			if m.Detail != nil {
				det = *m.Detail
				p.bubbleDetail[targetID] = det
			}
			text := busSayCombinedText(m.Text, det)
			if text == "" {
				return
			}
			crossAttempt := strings.TrimSpace(m.EditedByAttemptID) != ""
			origEpoch, knownBubble := p.bubbleEpoch[targetID]
			olderEpoch := (knownBubble && origEpoch < p.epoch) || (!knownBubble && p.epoch > 0)
			edited := assistantReply{eventID: targetID, text: text, isBusSay: true}
			if !olderEpoch {
				if p.finalSay.eventID == targetID || (!crossAttempt && !m.Interrupted && m.Phase == protocol.PhaseFinalAnswer) {
					p.finalSay = edited
				}
				if p.say.eventID == targetID {
					p.say = edited
				} else if !crossAttempt && !m.Interrupted && p.say.eventID == "" {
					p.say = edited
				}
				if !crossAttempt && !m.Interrupted {
					p.prose = assistantReply{}
					p.finalText = assistantReply{}
				}
			}
			if p.fallback.eventID == targetID {
				p.fallback = edited
			}
			return
		}
		det := ""
		if m.Detail != nil {
			det = *m.Detail
		}
		text := busSayCombinedText(m.Text, det)
		if text == "" {
			return
		}
		p.bubbleEpoch[id] = p.epoch
		p.bubbleDetail[id] = det
		p.prose = assistantReply{}
		p.finalText = assistantReply{}
		p.say = assistantReply{eventID: id, text: text, isBusSay: true}
		if m.Phase == protocol.PhaseFinalAnswer {
			p.finalSay = p.say
		}
		return
	}
	if m.Unsolicited {
		p.flush()
		return
	}
	if (m.MessageID != "" && m.MessageID != p.messageID) || (m.Phase != "" && m.Phase != p.phase) {
		p.flush()
	}
	if p.startID == "" {
		if strings.TrimSpace(m.Text) == "" {
			return
		}
		p.startID, p.messageID, p.phase = id, m.MessageID, m.Phase
	}
	// A continuation may omit the phase. Keep the segment boundary even
	// when its commentary text does not belong in the answer.
	if p.phase != protocol.PhaseCommentary {
		p.text.WriteString(m.Text)
	}
}

func (p *replyProjection) answer() assistantReply {
	p.flush()
	if cur := p.currentAnswer(); cur.eventID != "" {
		return cur
	}
	return p.fallback
}

func selectAttemptReplyTx(ctx context.Context, tx *sql.Tx, attemptID string) (assistantReply, error) {
	detail, err := selectAttemptReplyDetailTx(ctx, tx, attemptID)
	return detail.reply, err
}

func selectAttemptReplyDetailTx(ctx context.Context, tx *sql.Tx, attemptID string) (attemptReplyDetail, error) {
	// Preserve boundaries without loading tool arguments or thought text.
	// Match listInTurnInputsTx so only genuine human mid-turn inputs reset the reply epoch
	// (cross-session source="bus" injections flush segments without discarding finalSay).
	rows, err := tx.QueryContext(ctx, `
  SELECT e.event_id,
         CASE WHEN e.kind='acp.message_batch' THEN e.payload_json ELSE '' END,
         CASE WHEN (
           e.kind='attempt.input_injected'
           OR (e.kind='queue.updated' AND e.actor_id='bus_read' AND json_extract(e.payload_json,'$.consumedInTurn')=1)
         ) AND EXISTS (
           SELECT 1 FROM task_pending_inputs i
           WHERE i.input_id=json_extract(e.payload_json,'$.inputId')
             AND i.task_id=e.task_id
             AND i.dispatched_attempt_id=e.attempt_id
             AND i.source='human'
             AND i.state='dispatched'
         ) THEN 1 ELSE 0 END AS is_human_input
  FROM events e WHERE e.attempt_id=? AND (
    e.kind IN ('acp.message_batch','acp.thought_batch','acp.tool_call','acp.compact_done','attempt.input_injected') OR
    (e.kind='queue.updated' AND json_extract(e.payload_json,'$.consumedInTurn')=1)
  ) AND COALESCE(json_extract(e.payload_json,'$.late_arrival'),0)=0
  ORDER BY e.seq
 `, attemptID)
	if err != nil {
		return attemptReplyDetail{}, err
	}
	defer rows.Close()
	var p replyProjection
	var detail attemptReplyDetail
	for rows.Next() {
		var id, raw string
		var isHumanInput int
		if err := rows.Scan(&id, &raw, &isHumanInput); err != nil {
			return attemptReplyDetail{}, err
		}
		if isHumanInput == 1 {
			detail.hasHumanInTurnInput = true
			p.resetForHumanInput()
			continue
		}
		if raw == "" {
			p.onWorkBoundary()
			continue
		}
		var chunk assistantChunk
		if json.Unmarshal([]byte(raw), &chunk) == nil {
			if chunk.Source == "bus_say" && (strings.TrimSpace(chunk.Text) != "" || (chunk.Detail != nil && strings.TrimSpace(*chunk.Detail) != "")) {
				detail.hasBusSay = true
			}
			p.append(id, chunk)
		}
	}
	detail.reply = p.answer()
	return detail, rows.Err()
}

func loadAttemptAssistantReplyFullTx(ctx context.Context, tx *sql.Tx, attemptID string) string {
	reply, _ := selectAttemptReplyTx(ctx, tx, attemptID)
	return reply.text
}

func loadAttemptAssistantReplyTx(ctx context.Context, tx *sql.Tx, attemptID string, maxRunes int) string {
	return truncateRunes(loadAttemptAssistantReplyFullTx(ctx, tx, attemptID), maxRunes)
}

func replyAnchorsTx(ctx context.Context, tx *sql.Tx, taskID string) (map[string]string, error) {
	rows, err := tx.QueryContext(ctx, `
  SELECT attempt_id, seq, COALESCE(json_extract(payload_json,'$.replyEventId'),'') FROM events
  WHERE task_id=? AND kind='attempt.finished'
  ORDER BY seq
 `, taskID)
	if err != nil {
		return nil, err
	}
	ids := make(map[string]string)
	finishSeqs := make(map[string]int64)
	for rows.Next() {
		var attemptID, eventID string
		var seq int64
		if err := rows.Scan(&attemptID, &seq, &eventID); err != nil {
			rows.Close()
			return nil, err
		}
		if eventID != "" {
			ids[attemptID] = eventID
			finishSeqs[attemptID] = seq
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	if len(ids) == 0 {
		return ids, nil
	}

	// Re-project ONLY attempts that originally settled with a formal replyEventId and subsequently
	// received a post-finish explicit final (end=true) non-interrupted bus_say editOf revision
	// (e.g. cross-attempt final edit), preserving immutable historical events and pre-unification
	// non-sentinel prose anchors when only pre-finish or non-final edits exist.
	editRows, err := tx.QueryContext(ctx, `
  SELECT attempt_id, MAX(seq) FROM events
  WHERE task_id=? AND kind='acp.message_batch'
    AND json_extract(payload_json,'$.source')='bus_say'
    AND COALESCE(json_extract(payload_json,'$.editOf'),'') != ''
    AND json_extract(payload_json,'$.phase')='final_answer'
    AND COALESCE(json_extract(payload_json,'$.interrupted'),0)=0
  GROUP BY attempt_id
 `, taskID)
	if err != nil {
		return nil, err
	}
	var editedAttemptIDs []string
	for editRows.Next() {
		var attemptID string
		var maxEditSeq int64
		if err := editRows.Scan(&attemptID, &maxEditSeq); err != nil {
			editRows.Close()
			return nil, err
		}
		if finSeq, ok := finishSeqs[attemptID]; ok && maxEditSeq > finSeq {
			editedAttemptIDs = append(editedAttemptIDs, attemptID)
		}
	}
	if err := editRows.Err(); err != nil {
		editRows.Close()
		return nil, err
	}
	editRows.Close()

	for _, attemptID := range editedAttemptIDs {
		reply, err := selectAttemptReplyTx(ctx, tx, attemptID)
		if err != nil {
			return nil, err
		}
		if reply.eventID != "" {
			ids[attemptID] = reply.eventID
		}
	}
	return ids, nil
}
