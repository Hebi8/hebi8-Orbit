package protocol

import "slices"

// AttemptExecutionDisposition classifies Hub's Wave 3C 3-state lease/execution knowledge
// for expired or late-arriving attempts:
//   - confirmed_unstarted: never dispatched to a Runner, or Runner rejected pre-start due to expired lease
//   - possibly_executed: dispatched to a Runner before lease expiry / restart without pre-start rejection
//   - late_completed: local execution succeeded after lease expiry (recorded for inspection only)
//   - late_terminal: local execution ended in non-succeeded terminal state after lease expiry
type AttemptExecutionDisposition string

const (
	ExecutionConfirmedUnstarted AttemptExecutionDisposition = "confirmed_unstarted"
	ExecutionPossiblyExecuted   AttemptExecutionDisposition = "possibly_executed"
	ExecutionLateCompleted      AttemptExecutionDisposition = "late_completed"
	ExecutionLateTerminal       AttemptExecutionDisposition = "late_terminal"
)

var AllAttemptExecutionDispositions = []AttemptExecutionDisposition{
	ExecutionConfirmedUnstarted,
	ExecutionPossiblyExecuted,
	ExecutionLateCompleted,
	ExecutionLateTerminal,
}

func (v AttemptExecutionDisposition) IsValid() bool {
	return slices.Contains(AllAttemptExecutionDispositions, v)
}

// HubHeartbeatAckFrame confirms authoritative lease renewals (and any already-expired attempt IDs)
// to Runners advertising RunnerCapLeaseV2 ("lease.v2").
type HubHeartbeatAckFrame struct {
	Type                  RunnerWSMessageType `json:"type"`
	HeartbeatSeq          int64               `json:"heartbeatSeq,omitempty"`
	ServerTime            int64               `json:"serverTime"`
	LeaseTtlMs            int64               `json:"leaseTtlMs"`
	RenewedUntilByAttempt map[string]int64    `json:"renewedUntilByAttempt,omitempty"`
	ExpiredAttemptIDs     []string            `json:"expiredAttemptIds,omitempty"`
}

// ChildReceiptTimelinePayload is the canonical payload of EventTaskChildReceipt ("task.child_receipt")
// appended to the parent session timeline when an automatic child (or barrier batch) receipt is
// deposited into the parent's direct mailbox (Wave 3C-2).
type ChildReceiptTimelinePayload struct {
	ReceiptID            string            `json:"receiptId"`
	MsgID                string            `json:"msgId,omitempty"`
	ParentTaskID         string            `json:"parentTaskId"`
	ChildAttemptID       string            `json:"childAttemptId,omitempty"`
	ChildAttemptIDs      []string          `json:"childAttemptIds,omitempty"`
	BarrierGroup         string            `json:"barrierGroup,omitempty"`
	BarrierCount         int               `json:"barrierCount,omitempty"`
	ShortCircuit         bool              `json:"shortCircuit,omitempty"`
	NoWake               bool              `json:"noWake,omitempty"`
	SuppressedByWakeGate string            `json:"suppressedByWakeGate,omitempty"`
	Body                 string            `json:"body"`
	BodiesByChildTaskID  map[string]string `json:"bodiesByChildTaskId,omitempty"`
	BodiesByAttemptID    map[string]string `json:"bodiesByAttemptId,omitempty"`
	ChildResult          *ChildResultMeta  `json:"childResult,omitempty"`
	ChildResults         []ChildResultMeta `json:"childResults,omitempty"`
	CreatedAt            int64             `json:"createdAt"`
}

// SeenTaskSyncEntry carries one task's observed readyVersion watermark for cross-device read sync (Wave 3C-3).
type SeenTaskSyncEntry struct {
	TaskID       string `json:"taskId"`
	ReadyVersion int64  `json:"readyVersion"`
}

// MarkTasksSeenRequest is submitted to POST /api/tasks/seen to monotonically advance Hub's shared seenReadyVersion.
type MarkTasksSeenRequest struct {
	Entries []SeenTaskSyncEntry `json:"entries"`
}

// MarkTasksSeenResponse returns the effective Hub-clamped seenReadyVersion map for the submitted tasks.
type MarkTasksSeenResponse struct {
	SeenTasks map[string]int64    `json:"seenTasks"`
	Updated   []SeenTaskSyncEntry `json:"updated,omitempty"`
}

// TasksSeenUpdatedPayload is broadcast on EventTasksSeenUpdated ("task.seen_updated") over /ws/client
// whenever one or more tasks advance their shared seenReadyVersion on Hub.
type TasksSeenUpdatedPayload struct {
	Entries []SeenTaskSyncEntry `json:"entries"`
}
