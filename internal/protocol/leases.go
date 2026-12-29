package protocol

import "slices"

// AttemptExecutionDisposition classifies Hub's lease/execution knowledge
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
	AbortBgTaskIDs        []string            `json:"abortBgTaskIds,omitempty"`
}
