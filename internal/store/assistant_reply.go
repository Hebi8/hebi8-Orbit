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
	eventID string
	text    string
}

type assistantChunk struct {
	Text        string                  `json:"text"`
	MessageID   string                  `json:"messageId"`
	Phase       protocol.AssistantPhase `json:"phase"`
	Source      string                  `json:"source"`
	Unsolicited bool                    `json:"unsolicited"`
}

type replyProjection struct {
	finalSay, finalText, prose, say assistantReply
	fallback                        assistantReply
	startID, messageID              string
	phase                           protocol.AssistantPhase
	text                            strings.Builder
}

func (p *replyProjection) flush() {
	if p.startID == "" {
		return
	}
	reply := assistantReply{p.startID, strings.TrimSpace(p.text.String())}
	if reply.text != "" {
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

// resetForHumanInput begins a fresh reply epoch after an in-turn human message.
// Earlier candidates remain available only as a fallback if no newer reply arrives.
func (p *replyProjection) resetForHumanInput() {
	p.flush()
	if prev := p.currentAnswer(); prev.eventID != "" {
		p.fallback = prev
	}
	p.finalSay = assistantReply{}
	p.finalText = assistantReply{}
	p.prose = assistantReply{}
	p.say = assistantReply{}
}

func (p *replyProjection) append(id string, m assistantChunk) {
	if m.Source == "bus_say" {
		p.flush()
		if text := strings.TrimSpace(m.Text); text != "" {
			p.prose = assistantReply{}
			p.say = assistantReply{id, text}
			if m.Phase == protocol.PhaseFinalAnswer {
				p.finalSay = p.say
			}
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
	// Preserve boundaries without loading tool arguments or thought text.
	rows, err := tx.QueryContext(ctx, `
  SELECT event_id, kind, CASE WHEN kind='acp.message_batch' THEN payload_json ELSE '' END
  FROM events WHERE attempt_id=? AND (
    kind IN ('acp.message_batch','acp.thought_batch','acp.tool_call','acp.compact_done','attempt.input_injected') OR
    (kind='queue.updated' AND json_extract(payload_json,'$.consumedInTurn')=1)
  ) AND COALESCE(json_extract(payload_json,'$.late_arrival'),0)=0
  ORDER BY seq
 `, attemptID)
	if err != nil {
		return assistantReply{}, err
	}
	defer rows.Close()
	var p replyProjection
	for rows.Next() {
		var id, kind, raw string
		if err := rows.Scan(&id, &kind, &raw); err != nil {
			return assistantReply{}, err
		}
		if kind == string(protocol.EventAttemptInputInjected) || kind == string(protocol.EventQueueUpdated) {
			p.resetForHumanInput()
			continue
		}
		if raw == "" {
			p.flush()
			continue
		}
		var chunk assistantChunk
		if json.Unmarshal([]byte(raw), &chunk) == nil {
			p.append(id, chunk)
		}
	}
	return p.answer(), rows.Err()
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
  SELECT attempt_id,json_extract(payload_json,'$.replyEventId') FROM events
  WHERE task_id=? AND kind='attempt.finished' AND json_extract(payload_json,'$.replyEventId') IS NOT NULL
 `, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ids := make(map[string]string)
	for rows.Next() {
		var attemptID, eventID string
		if err := rows.Scan(&attemptID, &eventID); err != nil {
			return nil, err
		}
		ids[attemptID] = eventID
	}
	return ids, rows.Err()
}
