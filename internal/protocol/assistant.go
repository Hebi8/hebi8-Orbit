package protocol

import "strings"

// AssistantPhase distinguishes explicitly labelled progress from the answer.
// An empty phase means the adapter supplied no classification.
type AssistantPhase string

const (
	PhaseCommentary  AssistantPhase = "commentary"
	PhaseFinalAnswer AssistantPhase = "final_answer"
)

var AllAssistantPhases = []AssistantPhase{PhaseCommentary, PhaseFinalAnswer}

// SayPayload keeps a direct reply identical through live and offline delivery.
// An end marker selects the answer without terminating the ACP attempt.
func SayPayload(body, replyTo string, end bool) map[string]any {
	p := map[string]any{"source": "bus_say", "text": strings.TrimSpace(body) + "\n\n"}
	if replyTo = strings.TrimSpace(replyTo); replyTo != "" {
		p["replyTo"] = replyTo
	}
	if end {
		p["phase"] = string(PhaseFinalAnswer)
	}
	return p
}
