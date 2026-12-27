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

// CanonicalBusSayReservedTarget normalizes the three reserved conversational/upward
// bus_say targets ("user", "@parent", "@root") case-insensitively after trimming
// whitespace, while preserving original case for ordinary task IDs and selectors.
func CanonicalBusSayReservedTarget(to string) (string, bool) {
	trimmed := strings.TrimSpace(to)
	switch strings.ToLower(trimmed) {
	case "user":
		return "user", true
	case "@parent":
		return "@parent", true
	case "@root":
		return "@root", true
	default:
		return trimmed, false
	}
}

// SayPayload keeps a direct reply identical through live and offline delivery.
// An end marker selects the answer without terminating the ACP attempt.
// Optional spoken carries the natural TTS spoken script when it differs from body.
func SayPayload(body, replyTo string, end bool, spoken ...string) map[string]any {
	return SayPayloadWithDetail(body, "", replyTo, end, spoken...)
}

// SayPayloadWithDetail builds a bus_say(to="user") payload carrying an optional
// conversational bubble body and/or a full-width structured Detail block.
// When body is empty (detail-only), "text" is set to "" so TTS skips speaking it.
func SayPayloadWithDetail(body, detail, replyTo string, end bool, spoken ...string) map[string]any {
	trimmedBody := strings.TrimSpace(body)
	trimmedDetail := strings.TrimSpace(detail)
	text := ""
	if trimmedBody != "" {
		text = trimmedBody + "\n\n"
	}
	p := map[string]any{"source": "bus_say", "text": text}
	if trimmedDetail != "" {
		p["detail"] = trimmedDetail + "\n\n"
	}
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
