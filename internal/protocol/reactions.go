package protocol

import (
	"slices"
	"strings"
)

// ReactionEmoji enumerates supported low-stimulus bidirectional reaction glyphs.
type ReactionEmoji string

const (
	ReactionThumbsUp ReactionEmoji = "👍"
	ReactionEyes     ReactionEmoji = "👀"
	ReactionCross    ReactionEmoji = "❌"
)

var AllReactionEmojis = []ReactionEmoji{
	ReactionThumbsUp,
	ReactionEyes,
	ReactionCross,
}

func (v ReactionEmoji) IsValid() bool {
	return slices.Contains(AllReactionEmojis, v)
}

// ParseSingleReactionEmoji reports whether raw trims to an exact single supported reaction emoji.
func ParseSingleReactionEmoji(raw string) (ReactionEmoji, bool) {
	trimmed := strings.TrimSpace(raw)
	cand := ReactionEmoji(trimmed)
	if cand.IsValid() {
		return cand, true
	}
	return "", false
}

// TaskReactionRequest is submitted to POST /api/tasks/{taskId}/reactions.
type TaskReactionRequest struct {
	TargetID string        `json:"targetId"`
	Emoji    ReactionEmoji `json:"emoji"`
	Active   bool          `json:"active"`
	ActionID string        `json:"actionId"`
}

// BusReactionPayload is the canonical payload of EventBusReaction ("bus.reaction") timeline events.
type BusReactionPayload struct {
	TargetID     string        `json:"targetId"`
	Emoji        ReactionEmoji `json:"emoji"`
	Active       bool          `json:"active"`
	ActionID     string        `json:"actionId,omitempty"`
	Sender       string        `json:"sender"`
	MsgID        string        `json:"msgId,omitempty"`
	ReplyToMsgID string        `json:"replyToMsgId,omitempty"`
}

// TaskReactionResponse is returned by POST /api/tasks/{taskId}/reactions.
type TaskReactionResponse struct {
	Event        EventRecord `json:"event"`
	MsgID        string      `json:"msgId,omitempty"`
	Deduplicated bool        `json:"deduplicated,omitempty"`
}
