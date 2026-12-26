package protocol

// InTurnInput is a human follow-up delivered inside an existing attempt.
// Seq is the delivery event, and CreatedAt is when the user sent the message.
type InTurnInput struct {
	InputID   string `json:"inputId"`
	AttemptID string `json:"attemptId"`
	Body      string `json:"body"`
	Seq       int64  `json:"seq"`
	CreatedAt int64  `json:"createdAt"`
	Mechanism string `json:"mechanism,omitempty"`
	VoiceMode bool   `json:"voiceMode,omitempty"`
}

// BusInputReceipt binds the adapter's output acknowledgement to one immutable
// mailbox message and the exact queue text shown during that attempt.
type BusInputReceipt struct {
	AttemptID  string `json:"attempt_id"`
	MessageID  string `json:"msg_id"`
	BodySHA256 string `json:"body_sha256"`
}
