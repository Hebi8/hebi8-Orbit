package protocol

import (
	"slices"
	"strings"
)

const MaxRolloverNodeTags = 6

// ReactionEmoji enumerates supported low-stimulus bidirectional reaction glyphs in Wave 3B.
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

// GoalState tracks the lifecycle state of one GoalEntry in a top-level session's GoalTrail.
type GoalState string

const (
	GoalStateActive  GoalState = "active"
	GoalStateParked  GoalState = "parked"
	GoalStateDone    GoalState = "done"
	GoalStatePivoted GoalState = "pivoted"
)

var AllGoalStates = []GoalState{
	GoalStateActive,
	GoalStateParked,
	GoalStateDone,
	GoalStatePivoted,
}

func (v GoalState) IsValid() bool {
	return slices.Contains(AllGoalStates, v)
}

// GoalAction classifies explicit human mutations on POST /api/tasks/{taskId}/context/goals.
type GoalAction string

const (
	GoalActionStart  GoalAction = "start"
	GoalActionPark   GoalAction = "park"
	GoalActionResume GoalAction = "resume"
	GoalActionFinish GoalAction = "finish"
	GoalActionPivot  GoalAction = "pivot"
)

var AllGoalActions = []GoalAction{
	GoalActionStart,
	GoalActionPark,
	GoalActionResume,
	GoalActionFinish,
	GoalActionPivot,
}

func (v GoalAction) IsValid() bool {
	return slices.Contains(AllGoalActions, v)
}

// GoalActiveInterval records one active [FromSeq..ToSeq] / [FromMs..ToMs] span for a GoalEntry,
// preserving separate spans when a parked goal is later resumed.
type GoalActiveInterval struct {
	FromSeq int64 `json:"fromSeq,omitempty"`
	ToSeq   int64 `json:"toSeq,omitempty"`
	FromMs  int64 `json:"fromMs"`
	ToMs    int64 `json:"toMs,omitempty"`
}

// GoalEntry represents one explicit or initial goal node along a top-level task's GoalTrail.
type GoalEntry struct {
	ID              string               `json:"id"`
	Title           string               `json:"title"`
	State           GoalState            `json:"state"`
	UpdatedAt       int64                `json:"updatedAt"`
	PreviousGoalID  string               `json:"previousGoalId,omitempty"`
	InputID         string               `json:"inputId,omitempty"`
	StartSeq        int64                `json:"startSeq,omitempty"`
	EndSeq          int64                `json:"endSeq,omitempty"`
	ActiveIntervals []GoalActiveInterval `json:"activeIntervals,omitempty"`
}

// GoalTrailView is returned by GET/POST /api/tasks/{taskId}/context/goals.
type GoalTrailView struct {
	GoalTrail    []GoalEntry `json:"goalTrail"`
	ActiveGoalID string      `json:"activeGoalId,omitempty"`
}

// UpdateTaskGoalRequest mutates a top-level task's GoalTrail via POST /api/tasks/{taskId}/context/goals.
type UpdateTaskGoalRequest struct {
	Action  GoalAction `json:"action"`
	GoalID  string     `json:"goalId,omitempty"`
	Title   string     `json:"title,omitempty"`
	InputID string     `json:"inputId,omitempty"`
}

// NormalizeNodeTags trims, deduplicates (preserving order), and caps fold/rollover node tags at maxCount (default 6).
func NormalizeNodeTags(raw []string, maxCount int) []string {
	if maxCount <= 0 {
		maxCount = MaxRolloverNodeTags
	}
	if len(raw) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, min(len(raw), maxCount))
	for _, item := range raw {
		t := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(item), "#"))
		if t == "" {
			continue
		}
		if runes := []rune(t); len(runes) > MaxTaskTagRunes {
			t = string(runes[:MaxTaskTagRunes])
		}
		key := strings.ToLower(t)
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, t)
		if len(out) >= maxCount {
			break
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}
