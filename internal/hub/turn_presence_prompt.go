package hub

import (
	"fmt"
	"strings"
	"unicode"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

const (
	humanPresenceBodyCore    = `Human is active. Unbundle Say and Detail—never combine body with long detail in one bus_say call, and never prepend a redundant summary Say right before delivering Detail. Use bus_say(to="user", body=...) for crisp 1-3 sentence conversational bubbles (upfront framing in parallel with first tools on >=3-step work, genuine mid-turn discoveries/pivots—never file-by-file reads, or short concluding answers with end=true; post a new bus_say for new progress or replies after a new user message; reserve edit_of strictly for factual corrections preserving ~~old claim~~ → verified fact; reply_to supported; confirm write/spawn tools before reporting completion).`
	humanPresenceTextStandby = ` Text Mode Detail & Standby: stream concluding structured/long-form content (multi-section breakdowns, Markdown tables, code blocks, mermaid, orbit-ui, orbit-html) directly as your final Markdown response at turn end (live streaming Detail—no bus_say wrapper, end the turn immediately without bus_read standby); use detail-only bus_say(to="user", detail=...) (omit body) only for mid-turn visual blocks while work continues. On brief 1-3 sentence Q&A turns closed via bus_say(to="user", body=..., end=true) (zero uncommitted file edits, no concluding Detail report or orbit-ui panel), call bus_read(wait_ms=20000) to hold the live turn for immediate follow-ups.`
	backgroundWakeupBody     = `Background wakeup (timer/feed/child_result): on feed wakeups read bus_news; once done, bus_subscribe(unsubscribe,topic_id) one-off watches. Stay silent (no bus_say) if idle; else bus_say(to="user", body=...) or detail=...`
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
		return `<turn_presence mode="unattended">No human initiated this turn. Avoid chatty bus_say(to="user") progress chatter and deliver one complete final output at turn end (rendered as full-width Detail); if a human joins mid-turn via bus_read or injected input, immediately switch to interactive bus_say(to="user", body=...) updates and stream concluding Detail at turn end.</turn_presence>`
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
	base := " Voice Mode is active (full-duplex micro-beats): " + step1 + " (2) TTS speaks ONLY spoken/body—keep every body to 1-2 short natural spoken sentences (target <=45 spoken CJK/Japanese chars or <=25 English words per bubble; split multi-part answers into 2 short beats, zero code blocks, Markdown tables, or long paths). Never bundle detail with body: emit spoken bus_say(to=\"user\", body=...) first in its own call so TTS starts immediately, then send any visual tables, code, or structured breakdowns in a separate detail-only bus_say(to=\"user\", detail=...) call, and set end=true on your concluding bus_say before calling bus_read(wait_ms=45000) to hold the live turn open for the next spoken utterance until bus_read returns empty."
	if lang := strings.TrimSpace(spokenLang); lang != "" {
		base += fmt.Sprintf(" (3) TTS spoken language is %s: when it differs from the written language, write concise screen text in body and natural spoken %s in spoken; omit spoken when written and spoken languages match.", lang, lang)
	}
	return base
}

func buildTurnInteractiveSurfaceCue(mode string, voiceMode bool) string {
	if voiceMode || (mode != protocol.TurnPresenceHumanPresent && mode != protocol.TurnPresenceHebi8Human) {
		return ""
	}
	return " Prefer {{ui:...}} or orbit-ui (in Detail) over plain numbered text when offering choices/tuning, mermaid for static diagrams, and orbit-html (slot=\"right\") for data/explainer views (never mock HTML artboards for frontend UI edits—use real component ?preview=1)."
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

func sanitizeTurnPresenceAttr(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(trimmed))
	for _, r := range trimmed {
		if unicode.IsControl(r) || unicode.IsSpace(r) || r == '&' || r == '<' || r == '>' || r == '"' || r == '\'' {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// withTurnPresenceUserRead inserts user_read="..." onto a <turn_presence mode="..."> opening tag
// when userRead is non-empty, leaving the directive untouched otherwise.
func withTurnPresenceUserRead(directive, userRead string) string {
	safe := sanitizeTurnPresenceAttr(userRead)
	if directive == "" || safe == "" || !strings.HasPrefix(directive, "<turn_presence ") {
		return directive
	}
	idx := strings.IndexByte(directive, '>')
	if idx <= 0 || strings.Contains(directive[:idx], "user_read=") {
		return directive
	}
	return directive[:idx] + ` user_read="` + safe + `"` + directive[idx:]
}

// injectTurnPresenceUserRead injects user_read="..." onto an existing trailing or leading
// <turn_presence mode="..."> directive in prompt while preserving its directive body.
func injectTurnPresenceUserRead(prompt, userRead string) string {
	safe := sanitizeTurnPresenceAttr(userRead)
	if prompt == "" || safe == "" {
		return prompt
	}
	if start, end, ok := protocol.FindTrailingTurnPresenceBounds(prompt); ok {
		return prompt[:start] + withTurnPresenceUserRead(prompt[start:end], safe) + prompt[end:]
	}
	if protocol.HasLeadingTurnPresenceDirective(prompt) {
		trimmed := strings.TrimLeftFunc(prompt, unicode.IsSpace)
		leadBytes := len(prompt) - len(trimmed)
		if idx := strings.IndexByte(trimmed, '>'); idx > 0 {
			openTag := trimmed[:idx+1]
			if protocol.HasTurnPresenceModeAttr(openTag) && !strings.Contains(openTag, "user_read=") {
				return prompt[:leadBytes+idx] + ` user_read="` + safe + `"` + prompt[leadBytes+idx:]
			}
		}
	}
	return prompt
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
	worstUserRead := "unread:999999999999,last_seen:" + strings.Repeat("a", 128)
	consider := func(dir string) {
		if dir == "" {
			return
		}
		if u := EstimateContextUnits(dir + "\n\n"); u > maxUnits {
			maxUnits = u
		}
		if u := EstimateContextUnits(withTurnPresenceUserRead(dir, worstUserRead) + "\n\n"); u > maxUnits {
			maxUnits = u
		}
	}
	for _, mode := range []string{
		protocol.TurnPresenceHumanPresent,
		protocol.TurnPresenceSubscribedWakeup,
		protocol.TurnPresenceUnattended,
		protocol.TurnPresenceHebi8Human,
		protocol.TurnPresenceHebi8Patrol,
	} {
		consider(buildTurnPresenceDirectiveForMode(mode))
		consider(buildTurnPresenceDirectiveForVoiceMode(mode, false, ""))
		consider(buildTurnPresenceDirectiveForVoiceMode(mode, true, "ja-JP"))
		consider(buildTurnPresenceDirectiveForVoiceModeWithPrewarm(mode, true, "ja-JP", true))
		consider(buildVoiceSpeculativeTurnPresenceDirective(mode, "ja-JP"))
	}
	return maxUnits + 1
}
