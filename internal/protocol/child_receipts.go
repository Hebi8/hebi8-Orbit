package protocol

// ChildReceiptTimelinePayload is the canonical payload of EventTaskChildReceipt ("task.child_receipt")
// appended to the parent session timeline when an automatic child (or barrier batch) receipt is
// deposited into the parent's direct mailbox.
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
