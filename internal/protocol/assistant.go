package protocol

import (
	"strings"
	"unicode/utf8"
)

// MaxVoiceSpokenRunes caps optional TTS spoken scripts attached to bus_say(to="user") events.
const MaxVoiceSpokenRunes = 4000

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
// Optional spoken carries the natural TTS spoken script when it differs from body.
func SayPayload(body, replyTo string, end bool, spoken ...string) map[string]any {
	p := map[string]any{"source": "bus_say", "text": strings.TrimSpace(body) + "\n\n"}
	if replyTo = strings.TrimSpace(replyTo); replyTo != "" {
		p["replyTo"] = replyTo
	}
	if end {
		p["phase"] = string(PhaseFinalAnswer)
	}
	if len(spoken) > 0 {
		if sp := strings.TrimSpace(spoken[0]); sp != "" && utf8.RuneCountInString(sp) <= MaxVoiceSpokenRunes {
			p["spoken"] = sp
		}
	}
	return p
}
