package hub

import (
	"fmt"
	"strings"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

const (
	humanPresenceBodyCore    = `Human is active. Communicate with the user's reception at the center via bus_say(to="user", body=..., detail=...) (1-3 sentence body; structured tables/code/diagrams/UI in repeatable detail; post a new bus_say for new progress or replies after a new user message—reserve edit_of strictly for factual corrections preserving ~~old claim~~ → verified fact; reply_to supported; confirm write/spawn tools before reporting completion). Cadence: answer 1-2 step turns directly; on >=3-step/long work, send an upfront framing bus_say in parallel with your first tools and post a new bus_say on genuine discoveries/pivots (never narrate file-by-file reads).`
	humanPresenceTextStandby = ` On brief conversational/Q&A turns (zero uncommitted file edits, no long detail report or orbit-ui decision panel), call bus_read(wait_ms=20000) after your concluding bus_say to hold the live turn for immediate follow-ups; end the turn immediately when delivering file edits, long detail reports, or orbit-ui panels.`
	backgroundWakeupBody     = `Background wakeup (timer/feed/child_result): on feed wakeups read bus_news; once done, bus_subscribe(unsubscribe,topic_id) one-off watches. Stay silent (no bus_say) if idle; else bus_say(to="user", body=..., detail=...).`
)

func buildTurnPresenceBaseForMode(mode string, includeTextStandby bool) string {
	switch mode {
	case protocol.TurnPresenceHumanPresent, protocol.TurnPresenceHebi8Human:
		body := humanPresenceBodyCore
		if includeTextStandby {
			body += humanPresenceTextStandby
		}
		return `<turn_presence mode="` + mode + `">` + body + `</turn_presence>`
	case protocol.TurnPresenceSubscribedWakeup, protocol.TurnPresenceHebi8Patrol:
		return `<turn_presence mode="` + mode + `">` + backgroundWakeupBody + `</turn_presence>`
	case protocol.TurnPresenceUnattended:
		return `<turn_presence mode="unattended">No human initiated this turn. Avoid chatty bus_say(to="user") progress chatter and deliver one complete final output at turn end (rendered as full-width Detail); if a human joins mid-turn via bus_read or injected input, immediately switch to interactive bus_say(to="user", body=..., detail=...) updates.</turn_presence>`
	default:
		return ""
	}
}

func buildTurnPresenceDirectiveForMode(mode string) string {
	return buildTurnPresenceBaseForMode(mode, true)
}

func buildVoiceModeDirectiveClause(spokenLang string) string {
	return buildVoiceModeDirectiveClauseForAttempt(spokenLang, false)
}

func buildVoiceModeDirectiveClauseForAttempt(spokenLang string, voicePrewarm bool) string {
	step1 := "(1) before calling tools or reading files, emit one ultra-short (<=15 chars) spoken reflex bus_say(to=\"user\", body=...);"
	if voicePrewarm {
		step1 = "(1) ONLY AFTER receiving a real human utterance from your initial standby bus_read(wait_ms=45000) (NEVER before that initial standby bus_read), before calling subsequent tools or reading files, emit one ultra-short (<=15 chars) spoken reflex bus_say(to=\"user\", body=...);"
	}
	base := " Voice Mode is active (full-duplex micro-beats): " + step1 + " (2) TTS speaks ONLY spoken/body—keep every body to 1-2 short natural spoken sentences (target <=45 spoken CJK/Japanese chars or <=25 English words per bubble; split multi-part answers into 2 short beats, zero code blocks, Markdown tables, or long paths), put visual tables, code, or structured breakdowns in detail, and call bus_read(wait_ms=45000) after your concluding bus_say (optionally with end=true so TTS finishes uninterrupted) to hold the live turn open for the next spoken utterance until bus_read returns empty."
	if lang := strings.TrimSpace(spokenLang); lang != "" {
		base += fmt.Sprintf(" (3) TTS spoken language is %s: when it differs from the written language, write concise screen text in body and natural spoken %s in spoken; omit spoken when written and spoken languages match.", lang, lang)
	}
	return base
}

func buildTurnInteractiveSurfaceCue(mode string, voiceMode bool) string {
	if voiceMode || (mode != protocol.TurnPresenceHumanPresent && mode != protocol.TurnPresenceHebi8Human) {
		return ""
	}
	return " Prefer {{ui:...}} or orbit-ui (in detail) over plain numbered text when offering choices/tuning, mermaid for static diagrams, and orbit-html (slot=\"right\") for data/explainer views (never mock HTML artboards for frontend UI edits—use real component ?preview=1)."
}

func buildTurnPresenceDirectiveForVoiceMode(mode string, voiceMode bool, spokenLang string) string {
	return buildTurnPresenceDirectiveForVoiceModeWithPrewarm(mode, voiceMode, spokenLang, false)
}

func buildTurnPresenceDirectiveForVoiceModeWithPrewarm(mode string, voiceMode bool, spokenLang string, voicePrewarm bool) string {
	isVoiceHuman := voiceMode && (mode == protocol.TurnPresenceHumanPresent || mode == protocol.TurnPresenceHebi8Human)
	dir := buildTurnPresenceBaseForMode(mode, !isVoiceHuman)
	if dir == "" {
		return ""
	}
	const closeTag = "</turn_presence>"
	if !strings.HasSuffix(dir, closeTag) {
		return dir
	}
	var clause string
	if isVoiceHuman {
		clause = buildVoiceModeDirectiveClauseForAttempt(spokenLang, voicePrewarm)
	} else {
		clause = buildTurnInteractiveSurfaceCue(mode, voiceMode)
	}
	if clause == "" {
		return dir
	}
	return strings.TrimSuffix(dir, closeTag) + clause + closeTag
}

// splitTrailingTurnPresence splits a complete trailing <turn_presence mode="...">...</turn_presence>
// block (at start of string or on its own trailing line) from s so body + trailing == s.
func splitTrailingTurnPresence(s string) (body string, trailing string, ok bool) {
	start, _, ok := protocol.FindTrailingTurnPresenceBounds(s)
	if !ok {
		return s, "", false
	}
	body = strings.TrimRight(s[:start], "\r\n")
	return body, s[len(body):], true
}

func hasTurnPresenceDirective(prompt string) bool {
	if _, _, ok := splitTrailingTurnPresence(prompt); ok {
		return true
	}
	return protocol.HasLeadingTurnPresenceDirective(prompt)
}

func maxTurnPresenceReserveUnits() int {
	maxUnits := 0
	for _, mode := range []string{
		protocol.TurnPresenceHumanPresent,
		protocol.TurnPresenceSubscribedWakeup,
		protocol.TurnPresenceUnattended,
		protocol.TurnPresenceHebi8Human,
		protocol.TurnPresenceHebi8Patrol,
	} {
		if u := EstimateContextUnits(buildTurnPresenceDirectiveForMode(mode) + "\n\n"); u > maxUnits {
			maxUnits = u
		}
		if u := EstimateContextUnits(buildTurnPresenceDirectiveForVoiceMode(mode, false, "") + "\n\n"); u > maxUnits {
			maxUnits = u
		}
		if u := EstimateContextUnits(buildTurnPresenceDirectiveForVoiceMode(mode, true, "ja-JP") + "\n\n"); u > maxUnits {
			maxUnits = u
		}
		if u := EstimateContextUnits(buildTurnPresenceDirectiveForVoiceModeWithPrewarm(mode, true, "ja-JP", true) + "\n\n"); u > maxUnits {
			maxUnits = u
		}
	}
	return maxUnits + 1
}
