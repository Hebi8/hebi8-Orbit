package protocol

import (
	"slices"
)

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

// GoalAction classifies GoalTrail mutations on POST /api/tasks/{taskId}/context/goals
// and POST /api/runner/delegate/context-goal.
type GoalAction string

const (
	GoalActionStart           GoalAction = "start"
	GoalActionPark            GoalAction = "park"
	GoalActionResume          GoalAction = "resume"
	GoalActionFinish          GoalAction = "finish"
	GoalActionPivot           GoalAction = "pivot"
	GoalActionDismissProposal GoalAction = "dismiss_proposal"
)

var AllGoalActions = []GoalAction{
	GoalActionStart,
	GoalActionPark,
	GoalActionResume,
	GoalActionFinish,
	GoalActionPivot,
	GoalActionDismissProposal,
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

// GoalProposal represents a pending GoalTrail suggestion awaiting human confirmation.
type GoalProposal struct {
	ID           string     `json:"id"`
	Action       GoalAction `json:"action"`
	Title        string     `json:"title"`
	TargetGoalID string     `json:"targetGoalId,omitempty"`
	ProposedBy   ActorKind  `json:"proposedBy"`
	UpdatedAt    int64      `json:"updatedAt"`
}

// GoalTrailView is returned by GET/POST /api/tasks/{taskId}/context/goals.
type GoalTrailView struct {
	GoalTrail       []GoalEntry   `json:"goalTrail"`
	ActiveGoalID    string        `json:"activeGoalId,omitempty"`
	PendingProposal *GoalProposal `json:"pendingProposal,omitempty"`
}

// UpdateTaskGoalRequest mutates a top-level task's GoalTrail via POST /api/tasks/{taskId}/context/goals
// or POST /api/runner/delegate/context-goal.
type UpdateTaskGoalRequest struct {
	Action  GoalAction `json:"action"`
	GoalID  string     `json:"goalId,omitempty"`
	Title   string     `json:"title,omitempty"`
	InputID string     `json:"inputId,omitempty"`
	Propose bool       `json:"propose,omitempty"`
}
