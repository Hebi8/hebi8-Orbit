package store

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"regexp"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"
)

// sha256Hex computes lowercase hex SHA-256 of s.
func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// ClassifyInitialContinuityTier assigns the initial continuity tier strictly from Hub-trusted
// creation/dispatch provenance (never blindly from legacy tasks.created_by == "human").
func ClassifyInitialContinuityTier(
	projectID string,
	parentTaskID string,
	delegatedByTaskID string,
	actorKind protocol.ActorKind,
	provenance protocol.InputProvenanceKind,
) protocol.ContinuityTier {
	if strings.TrimSpace(projectID) == protocol.PAProjectID {
		return protocol.ContinuityTierHebi8
	}
	if strings.TrimSpace(parentTaskID) != "" || strings.TrimSpace(delegatedByTaskID) != "" {
		return protocol.ContinuityTierWorker
	}
	if actorKind != protocol.ActorHuman || !provenance.IsTrustedHuman() {
		return protocol.ContinuityTierWorker
	}
	return protocol.ContinuityTierInteractive
}

// InferInputProvenance derives Hub-trusted InputProvenanceKind when a caller does not set one explicitly.
func InferInputProvenance(
	actorKind protocol.ActorKind,
	actorID string,
	triggerKind protocol.TriggerKind,
	payloadExtra map[string]any,
	hasRunnerGuard bool,
	hasChildNotif bool,
	hasReviewGate bool,
	hasBusWakeReceipt bool,
) protocol.InputProvenanceKind {
	if hasChildNotif || triggerKind == protocol.TriggerChildResult {
		return protocol.InputProvenanceChildResult
	}
	if hasReviewGate || strings.HasPrefix(strings.TrimSpace(actorID), "review_gate:") {
		return protocol.InputProvenanceReviewGate
	}
	if hasRunnerGuard || actorKind == protocol.ActorAgent {
		return protocol.InputProvenanceAgentDelegation
	}
	if actorKind == protocol.ActorPA {
		return protocol.InputProvenancePADispatch
	}
	aid := strings.ToLower(strings.TrimSpace(actorID))
	wakeReason := strings.ToLower(strings.TrimSpace(stringField(payloadExtra, "busWakeReason")))
	if strings.HasPrefix(aid, "bus:spawn:") || hasBusWakeReceipt {
		if isScheduleReason(wakeReason) || isScheduleReason(aid) {
			return protocol.InputProvenanceScheduleTrigger
		}
		return protocol.InputProvenanceBusSpawn
	}
	if strings.HasPrefix(aid, "bus:") || stringField(payloadExtra, "busWakeTicketId") != "" {
		if isScheduleReason(wakeReason) || isScheduleReason(aid) {
			return protocol.InputProvenanceScheduleTrigger
		}
		return protocol.InputProvenanceBusWake
	}
	if triggerKind == protocol.TriggerAnnotationBatch {
		if actorKind == protocol.ActorHuman {
			return protocol.InputProvenanceHumanAnnotation
		}
		return protocol.InputProvenanceSystem
	}
	if actorKind == protocol.ActorHuman {
		return protocol.InputProvenanceHumanDirect
	}
	return protocol.InputProvenanceSystem
}

func isScheduleReason(s string) bool {
	return strings.Contains(s, "schedule") ||
		strings.Contains(s, "cron") ||
		strings.Contains(s, "timer") ||
		strings.Contains(s, "wake_gate") ||
		strings.Contains(s, "webhook")
}

func nonHumanPartKindForProvenance(p protocol.InputProvenanceKind) protocol.InputPartKind {
	switch p {
	case protocol.InputProvenanceChildResult, protocol.InputProvenanceAgentDelegation:
		return protocol.InputPartDelegationReceipt
	case protocol.InputProvenanceBusWake, protocol.InputProvenanceBusSpawn:
		return protocol.InputPartBusEnvelope
	case protocol.InputProvenanceScheduleTrigger:
		return protocol.InputPartScheduleTrigger
	case protocol.InputProvenanceReviewGate:
		return protocol.InputPartReviewQuote
	default:
		return protocol.InputPartSystemDelta
	}
}

type xmlMachineTagDef struct {
	name string
	kind protocol.InputPartKind
}

var xmlMachineTagDefs = []xmlMachineTagDef{
	{name: "network_delta", kind: protocol.InputPartSystemDelta},
	{name: "system_delta", kind: protocol.InputPartSystemDelta},
	{name: "orbit_workspace", kind: protocol.InputPartSystemDelta},
	{name: "hebi8_participated_inbox", kind: protocol.InputPartSystemDelta},
	{name: "cross_adapter_delta", kind: protocol.InputPartSystemDelta},
	{name: "hebi8_fold_opening", kind: protocol.InputPartSystemDelta},
	{name: "session_rollover_handoff", kind: protocol.InputPartSystemDelta},
	{name: "session_rollover_fallback", kind: protocol.InputPartSystemDelta},
	{name: "orbit_working_view", kind: protocol.InputPartSystemDelta},
	{name: "orbit_presence", kind: protocol.InputPartSystemDelta},
	{name: "orbit_contract", kind: protocol.InputPartSystemDelta},
	{name: "turn_presence", kind: protocol.InputPartSystemDelta},
	{name: "spine_context", kind: protocol.InputPartSystemDelta},
	{name: "bus_envelope", kind: protocol.InputPartBusEnvelope},
	{name: "bus_wake", kind: protocol.InputPartBusEnvelope},
	{name: "bus_message", kind: protocol.InputPartBusEnvelope},
	{name: "delegation_receipt", kind: protocol.InputPartDelegationReceipt},
	{name: "child_result", kind: protocol.InputPartDelegationReceipt},
	{name: "subagent_result", kind: protocol.InputPartDelegationReceipt},
	{name: "agent_receipt", kind: protocol.InputPartDelegationReceipt},
	{name: "schedule_trigger", kind: protocol.InputPartScheduleTrigger},
	{name: "cron_trigger", kind: protocol.InputPartScheduleTrigger},
	{name: "wake_gate", kind: protocol.InputPartScheduleTrigger},
	{name: "referenced_conversations", kind: protocol.InputPartReviewQuote},
	{name: "review_quote", kind: protocol.InputPartReviewQuote},
	{name: "quoted_context", kind: protocol.InputPartReviewQuote},
}

type bracketHeaderDef struct {
	prefix          string
	kind            protocol.InputPartKind
	stopAfterHeader bool // true for leading system/bus/schedule headers that can precede human prose
}

var bracketHeaderDefs = []bracketHeaderDef{
	{prefix: "[Orbit 子会话回传]", kind: protocol.InputPartDelegationReceipt, stopAfterHeader: false},
	{prefix: "[Orbit 并行子会话批次", kind: protocol.InputPartDelegationReceipt, stopAfterHeader: false},
	{prefix: "[子会话汇报", kind: protocol.InputPartDelegationReceipt, stopAfterHeader: false},
	{prefix: "[子会话回传", kind: protocol.InputPartDelegationReceipt, stopAfterHeader: false},
	{prefix: "[Delegation Receipt", kind: protocol.InputPartDelegationReceipt, stopAfterHeader: false},
	{prefix: "[Subagent Result", kind: protocol.InputPartDelegationReceipt, stopAfterHeader: false},
	{prefix: "[Child Result", kind: protocol.InputPartDelegationReceipt, stopAfterHeader: false},
	{prefix: "[Agent Receipt", kind: protocol.InputPartDelegationReceipt, stopAfterHeader: false},
	{prefix: "[Lody] This message was sent by another agent", kind: protocol.InputPartDelegationReceipt, stopAfterHeader: false},
	{prefix: "[Orbit Review Gate", kind: protocol.InputPartReviewQuote, stopAfterHeader: false},
	{prefix: "[Review Quote", kind: protocol.InputPartReviewQuote, stopAfterHeader: false},
	{prefix: "[Quoted Context", kind: protocol.InputPartReviewQuote, stopAfterHeader: false},
	{prefix: "[Bus Wake", kind: protocol.InputPartBusEnvelope, stopAfterHeader: true},
	{prefix: "[Bus Spawn", kind: protocol.InputPartBusEnvelope, stopAfterHeader: true},
	{prefix: "[Bus Message", kind: protocol.InputPartBusEnvelope, stopAfterHeader: true},
	{prefix: "[Bus Envelope", kind: protocol.InputPartBusEnvelope, stopAfterHeader: true},
	{prefix: "[WakeGate ", kind: protocol.InputPartScheduleTrigger, stopAfterHeader: true},
	{prefix: "[Schedule Trigger", kind: protocol.InputPartScheduleTrigger, stopAfterHeader: true},
	{prefix: "[Cron Trigger", kind: protocol.InputPartScheduleTrigger, stopAfterHeader: true},
	{prefix: "[Network Delta", kind: protocol.InputPartSystemDelta, stopAfterHeader: true},
	{prefix: "[System Delta", kind: protocol.InputPartSystemDelta, stopAfterHeader: true},
	{prefix: "增量同步 #", kind: protocol.InputPartSystemDelta, stopAfterHeader: true},
}

type byteSpan struct {
	start int
	end   int
	kind  protocol.InputPartKind
}

var boardPrefixRegexp = regexp.MustCompile(`^\[Board @[^\]]+\]\s*`)

// SplitContextInputParts deterministically splits an inbound input string into attributed UTF-8
// byte slices with exact [startByte, endByte) offsets and SHA-256 digests.
// Handles mixed-content turns in BOTH directions:
//  1. Human prompt followed by appended delegation/review/quote/receipt blocks;
//  2. System/network/bus/schedule delta header followed by human prompt.
//
// Machine blocks ALWAYS receive Trusted=false; non-human provenance NEVER produces Trusted=true parts.
func SplitContextInputParts(
	inputID string,
	rawBody string,
	provenance protocol.InputProvenanceKind,
	actorKind protocol.ActorKind,
) ([]protocol.ContextInputPart, bool) {
	if rawBody == "" {
		return []protocol.ContextInputPart{}, false
	}
	if inputID == "" {
		inputID = "inp"
	}

	// Non-human ingress can NEVER produce trusted human slices regardless of text content.
	if actorKind != protocol.ActorHuman || !provenance.IsTrustedHuman() {
		kind := nonHumanPartKindForProvenance(provenance)
		start, end := trimByteRange(rawBody, 0, len(rawBody))
		if end <= start {
			return []protocol.ContextInputPart{}, false
		}
		text := rawBody[start:end]
		return []protocol.ContextInputPart{{
			PartID:    fmt.Sprintf("%s/%s/0", inputID, kind),
			Kind:      kind,
			Text:      text,
			StartByte: start,
			EndByte:   end,
			SHA256:    sha256Hex(text),
			Trusted:   false,
		}}, false
	}

	// Isolate any complete trailing <turn_presence mode="...">...</turn_presence> directive FIRST
	// so it can never leak into structured annotation bodies or cause bare <turn_presence> mentions
	// inside user prose to swallow intervening text up to the trailing close tag.
	trailingTP, hasTrailingTP := findTrailingTurnPresenceSpan(rawBody)
	effectiveEnd := len(rawBody)
	if hasTrailingTP {
		effectiveEnd = trailingTP.start
	}
	effectiveBody := rawBody[:effectiveEnd]

	// Structured human annotation batch: preserve exact human notes/annotation bodies as Trusted human parts,
	// while framing boilerplate stays InputPartAnnotationContext.
	if provenance == protocol.InputProvenanceHumanAnnotation {
		if parts, ok := splitAnnotationBatchParts(inputID, effectiveBody); ok {
			if hasTrailingTP {
				tpText := rawBody[trailingTP.start:trailingTP.end]
				parts = append(parts, protocol.ContextInputPart{
					PartID:    fmt.Sprintf("%s/%s/0", inputID, protocol.InputPartSystemDelta),
					Kind:      protocol.InputPartSystemDelta,
					Text:      tpText,
					StartByte: trailingTP.start,
					EndByte:   trailingTP.end,
					SHA256:    sha256Hex(tpText),
					Trusted:   false,
				})
			}
			hasHuman := false
			for _, p := range parts {
				if p.Trusted && p.Kind == protocol.InputPartHuman {
					hasHuman = true
					break
				}
			}
			return parts, hasHuman
		}
	}

	// Special case: human Board mention message "[Board @target] <human body>"
	var machineSpans []byteSpan
	scanFrom := 0
	if loc := boardPrefixRegexp.FindStringIndex(effectiveBody); loc != nil && loc[0] == 0 {
		prefixEnd := loc[1]
		ps, pe := trimByteRange(effectiveBody, 0, prefixEnd)
		if pe > ps {
			machineSpans = append(machineSpans, byteSpan{start: ps, end: pe, kind: protocol.InputPartBusEnvelope})
		}
		scanFrom = prefixEnd
	}

	// Pass 1: Detect all XML-tagged machine blocks with exact matching close tags (or self-closing tags).
	pos := scanFrom
	var xmlSpans []byteSpan
	for pos < effectiveEnd {
		lt := strings.IndexByte(effectiveBody[pos:], '<')
		if lt < 0 {
			break
		}
		tagStart := pos + lt
		if span, matched := matchXMLMachineBlock(effectiveBody, tagStart); matched {
			xmlSpans = append(xmlSpans, span)
			machineSpans = append(machineSpans, span)
			pos = span.end
			continue
		}
		pos = tagStart + 1
	}

	// Pass 2: Scan line-anchored bracketed machine/receipt blocks across the full region while
	// preserving machine-envelope parser state across nested XML spans (e.g. <review_quote> inside
	// a child-session report so trailing machine conclusions after </review_quote> stay machine).
	allMachine := make([]byteSpan, 0, len(machineSpans)+3)
	allMachine = append(allMachine, machineSpans...)
	if scanFrom < effectiveEnd {
		allMachine = append(allMachine, scanLineAnchoredMachineSpans(effectiveBody, scanFrom, effectiveEnd, xmlSpans)...)
	}
	if hasTrailingTP {
		allMachine = append(allMachine, trailingTP)
	}

	// Normalize & merge overlapping spans cleanly in byte order.
	sort.Slice(allMachine, func(i, j int) bool {
		if allMachine[i].start != allMachine[j].start {
			return allMachine[i].start < allMachine[j].start
		}
		return allMachine[i].end < allMachine[j].end
	})
	merged := make([]byteSpan, 0, len(allMachine))
	for _, sp := range allMachine {
		if sp.end <= sp.start {
			continue
		}
		if len(merged) > 0 && sp.start < merged[len(merged)-1].end {
			if sp.end > merged[len(merged)-1].end {
				merged[len(merged)-1].end = sp.end
			}
			continue
		}
		merged = append(merged, sp)
	}

	// Build final ordered parts list from human gaps + machine spans.
	parts := make([]protocol.ContextInputPart, 0, len(merged)*2+1)
	kindCounts := map[protocol.InputPartKind]int{}
	appendPart := func(kind protocol.InputPartKind, rawStart, rawEnd int, trusted bool) {
		s, e := trimByteRange(rawBody, rawStart, rawEnd)
		if e <= s {
			return
		}
		txt := rawBody[s:e]
		idx := kindCounts[kind]
		kindCounts[kind] = idx + 1
		parts = append(parts, protocol.ContextInputPart{
			PartID:    fmt.Sprintf("%s/%s/%d", inputID, kind, idx),
			Kind:      kind,
			Text:      txt,
			StartByte: s,
			EndByte:   e,
			SHA256:    sha256Hex(txt),
			Trusted:   trusted,
		})
	}

	gapStart := 0
	for _, ms := range merged {
		if ms.start > gapStart {
			appendPart(protocol.InputPartHuman, gapStart, ms.start, true)
		}
		appendPart(ms.kind, ms.start, ms.end, false)
		gapStart = ms.end
	}
	if gapStart < len(rawBody) {
		appendPart(protocol.InputPartHuman, gapStart, len(rawBody), true)
	}

	hasHuman := false
	for _, p := range parts {
		if p.Trusted && p.Kind == protocol.InputPartHuman && strings.TrimSpace(p.Text) != "" {
			hasHuman = true
			break
		}
	}
	return parts, hasHuman
}

func findTrailingTurnPresenceSpan(rawBody string) (byteSpan, bool) {
	start, end, ok := protocol.FindTrailingTurnPresenceBounds(rawBody)
	if !ok {
		return byteSpan{}, false
	}
	return byteSpan{
		start: start,
		end:   end,
		kind:  protocol.InputPartSystemDelta,
	}, true
}

func matchXMLMachineBlock(s string, start int) (byteSpan, bool) {
	if start >= len(s) || s[start] != '<' {
		return byteSpan{}, false
	}
	rest := s[start+1:]
	for _, def := range xmlMachineTagDefs {
		if len(rest) <= len(def.name) || !strings.EqualFold(rest[:len(def.name)], def.name) {
			continue
		}
		nextCh := rest[len(def.name)]
		if nextCh != '>' && nextCh != ' ' && nextCh != '\t' && nextCh != '\n' && nextCh != '\r' && nextCh != '/' {
			continue
		}
		openEndRel := strings.IndexByte(rest, '>')
		if openEndRel < 0 {
			return byteSpan{}, false
		}
		openTag := rest[:openEndRel]
		if def.name == "turn_presence" && !protocol.HasTurnPresenceModeAttr(s[start:start+1+openEndRel+1]) {
			continue
		}
		// Self-closing tag: <orbit_presence .../>
		if strings.HasSuffix(strings.TrimSpace(openTag), "/") {
			return byteSpan{
				start: start,
				end:   start + 1 + openEndRel + 1,
				kind:  def.kind,
			}, true
		}
		closeTag := "</" + def.name + ">"
		afterOpen := start + 1 + openEndRel + 1
		closeRel := strings.Index(strings.ToLower(s[afterOpen:]), strings.ToLower(closeTag))
		if closeRel < 0 {
			return byteSpan{}, false
		}
		return byteSpan{
			start: start,
			end:   afterOpen + closeRel + len(closeTag),
			kind:  def.kind,
		}, true
	}
	return byteSpan{}, false
}

func findXMLSpanCoveringLine(xmlSpans []byteSpan, lineStart, lineEnd int) (byteSpan, bool) {
	for _, sp := range xmlSpans {
		if sp.start >= lineEnd {
			break
		}
		if sp.end > lineStart {
			return sp, true
		}
	}
	return byteSpan{}, false
}

func advancePastXMLSpanLine(s string, xmlEnd, regionEnd int) int {
	if xmlEnd >= regionEnd {
		return regionEnd
	}
	// If the remainder of the line after </tag> is only whitespace, advance past the newline too.
	nl := strings.IndexByte(s[xmlEnd:regionEnd], '\n')
	if nl < 0 {
		if strings.TrimSpace(s[xmlEnd:regionEnd]) == "" {
			return regionEnd
		}
		return xmlEnd
	}
	if strings.TrimSpace(s[xmlEnd:xmlEnd+nl]) == "" {
		return xmlEnd + nl + 1
	}
	return xmlEnd
}

func scanLineAnchoredMachineSpans(s string, regionStart, regionEnd int, xmlSpans []byteSpan) []byteSpan {
	if regionEnd <= regionStart {
		return nil
	}
	var out []byteSpan
	pos := regionStart
	for pos < regionEnd {
		lineEnd := strings.IndexByte(s[pos:regionEnd], '\n')
		var nextPos int
		if lineEnd < 0 {
			lineEnd = regionEnd
			nextPos = regionEnd
		} else {
			lineEnd = pos + lineEnd
			nextPos = lineEnd + 1
		}
		// Outside an active bracket block: skip over any XML machine block intact.
		if sp, hit := findXMLSpanCoveringLine(xmlSpans, pos, lineEnd); hit {
			if sp.start <= pos || strings.TrimSpace(s[pos:sp.start]) == "" {
				pos = advancePastXMLSpanLine(s, sp.end, regionEnd)
				continue
			}
		}
		line := strings.TrimSpace(s[pos:lineEnd])
		// Inline board mention prefix "[Board @target] <human body>" can appear at byte 0 OR after leading deltas.
		if loc := boardPrefixRegexp.FindStringIndex(s[pos:lineEnd]); loc != nil && loc[0] == 0 {
			ps, pe := trimByteRange(s, pos, pos+loc[1])
			if pe > ps {
				out = append(out, byteSpan{start: ps, end: pe, kind: protocol.InputPartBusEnvelope})
			}
			pos = nextPos
			continue
		}
		matchedDef, ok := matchBracketHeaderLine(line)
		if !ok {
			pos = nextPos
			continue
		}

		blockStart := pos
		blockEnd := nextPos
		cur := nextPos
		for cur < regionEnd {
			lEnd := strings.IndexByte(s[cur:regionEnd], '\n')
			var nPos int
			if lEnd < 0 {
				lEnd = regionEnd
				nPos = regionEnd
			} else {
				lEnd = cur + lEnd
				nPos = lEnd + 1
			}
			// Handle nested XML machine blocks (e.g. <review_quote> inside [Orbit 子会话回传]).
			if sp, hit := findXMLSpanCoveringLine(xmlSpans, cur, lEnd); hit {
				if matchedDef.stopAfterHeader {
					// Leading header ends cleanly before a standalone XML block.
					if sp.start > cur && strings.TrimSpace(s[cur:sp.start]) == "" {
						cur = sp.start
					}
					break
				}
				// Trailing delegation/review receipt: absorb the nested XML block and continue
				// scanning inside the SAME machine envelope so trailing machine lines stay machine!
				adv := advancePastXMLSpanLine(s, sp.end, regionEnd)
				if adv > blockEnd {
					blockEnd = adv
				}
				cur = adv
				continue
			}
			curLine := strings.TrimSpace(s[cur:lEnd])
			// If another recognized bracket header starts here, end current block before it.
			if _, nextHeader := matchBracketHeaderLine(curLine); nextHeader {
				break
			}
			// For leading system/bus/schedule headers (e.g. "[System Delta]\n保留入口。"),
			// stop immediately before the first non-metadata line (even with no blank separator).
			if matchedDef.stopAfterHeader && curLine != "" {
				if !isMachineMetadataContinuation(curLine) {
					break
				}
			}
			if curLine == "" {
				// Look ahead to the next non-empty line to decide whether the machine block continues.
				la := nPos
				for la < regionEnd {
					laEnd := strings.IndexByte(s[la:regionEnd], '\n')
					var laNext int
					if laEnd < 0 {
						laEnd = regionEnd
						laNext = regionEnd
					} else {
						laEnd = la + laEnd
						laNext = laEnd + 1
					}
					peek := strings.TrimSpace(s[la:laEnd])
					if peek == "" {
						la = laNext
						continue
					}
					if _, anotherHeader := matchBracketHeaderLine(peek); anotherHeader {
						// Another machine header starts after blank line -> close this block cleanly before it.
						cur = la
						goto finishBlock
					}
					if matchedDef.stopAfterHeader {
						// Leading system/bus/schedule header: only continue across blank line if next line is clearly machine metadata.
						if !isMachineMetadataContinuation(peek) {
							cur = la
							goto finishBlock
						}
					} else {
						// Trailing delegation/review receipt: continue through structured receipt sections (e.g. 结论摘要 / 如需查看)
						// until an explicit horizontal divider "---" followed by non-receipt text, or EOF.
						if peek == "---" {
							blockEnd = laNext
							cur = laNext
							goto finishBlock
						}
					}
					break
				}
				blockEnd = nPos
				cur = nPos
				continue
			}
			blockEnd = nPos
			cur = nPos
		}
	finishBlock:
		out = append(out, byteSpan{
			start: blockStart,
			end:   blockEnd,
			kind:  matchedDef.kind,
		})
		pos = cur
	}
	return out
}

func matchBracketHeaderLine(trimmedLine string) (bracketHeaderDef, bool) {
	if trimmedLine == "" {
		return bracketHeaderDef{}, false
	}
	for _, def := range bracketHeaderDefs {
		if strings.HasPrefix(trimmedLine, def.prefix) {
			return def, true
		}
	}
	return bracketHeaderDef{}, false
}

func isMachineMetadataContinuation(trimmedLine string) bool {
	if trimmedLine == "" {
		return false
	}
	prefixes := []string{
		"- ", "* ", "### ", "## ", "#",
		"From:", "To:", "URL:", "Topic:", "Msg:", "Subject:", "Reason:",
		"已满足条件:", "结论摘要:", "如需查看", "[Claim Check",
		"Source Session:", "Task:", "Attempt:",
	}
	for _, p := range prefixes {
		if strings.HasPrefix(trimmedLine, p) {
			return true
		}
	}
	return false
}

func findAnnotationItemHeader(rawBody string, searchFrom int, itemNo int) int {
	needle := fmt.Sprintf("\n\n%d. [", itemNo)
	pos := searchFrom
	for pos < len(rawBody) {
		rel := strings.Index(rawBody[pos:], needle)
		if rel < 0 {
			return -1
		}
		cand := pos + rel
		afterPrefix := cand + len(needle)
		lineEndRel := strings.IndexByte(rawBody[afterPrefix:], '\n')
		if lineEndRel >= 0 {
			headerLine := rawBody[afterPrefix : afterPrefix+lineEndRel]
			afterLine := afterPrefix + lineEndRel
			if strings.Contains(headerLine, "]") && strings.HasPrefix(rawBody[afterLine:], "\n   批注: ") {
				return cand
			}
		}
		pos = cand + 2
	}
	return -1
}

func buildPartsFromExplicitHumanSpans(inputID, rawBody string, humanSpans []byteSpan, wrapperKind protocol.InputPartKind) []protocol.ContextInputPart {
	sort.Slice(humanSpans, func(i, j int) bool { return humanSpans[i].start < humanSpans[j].start })
	parts := make([]protocol.ContextInputPart, 0, len(humanSpans)*2+1)
	kindCounts := map[protocol.InputPartKind]int{}
	appendPart := func(kind protocol.InputPartKind, rawStart, rawEnd int, trusted bool) {
		s, e := trimByteRange(rawBody, rawStart, rawEnd)
		if e <= s {
			return
		}
		txt := rawBody[s:e]
		idx := kindCounts[kind]
		kindCounts[kind] = idx + 1
		parts = append(parts, protocol.ContextInputPart{
			PartID:    fmt.Sprintf("%s/%s/%d", inputID, kind, idx),
			Kind:      kind,
			Text:      txt,
			StartByte: s,
			EndByte:   e,
			SHA256:    sha256Hex(txt),
			Trusted:   trusted,
		})
	}
	cur := 0
	for _, hs := range humanSpans {
		if hs.start > cur {
			appendPart(wrapperKind, cur, hs.start, false)
		}
		appendPart(protocol.InputPartHuman, hs.start, hs.end, true)
		if hs.end > cur {
			cur = hs.end
		}
	}
	if cur < len(rawBody) {
		appendPart(wrapperKind, cur, len(rawBody), false)
	}
	return parts
}

func splitAnnotationBatchParts(inputID, rawBody string) ([]protocol.ContextInputPart, bool) {
	const headerPrefix = "请逐条处理以下审阅批注"
	if !strings.HasPrefix(strings.TrimSpace(rawBody), headerPrefix) {
		return nil, false
	}
	var humanSpans []byteSpan

	firstItemIdx := findAnnotationItemHeader(rawBody, 0, 1)

	// Extract optional "补充说明: ..." block preserving multi-line paragraphs & blank lines
	// up to item #1 ("\n\n1. [...]") or EOF.
	if idx := strings.Index(rawBody, "\n补充说明: "); idx >= 0 && (firstItemIdx < 0 || idx < firstItemIdx) {
		valStart := idx + len("\n补充说明: ")
		valEnd := len(rawBody)
		if firstItemIdx >= 0 && firstItemIdx >= valStart {
			valEnd = firstItemIdx
		}
		if s, e := trimByteRange(rawBody, valStart, valEnd); e > s {
			humanSpans = append(humanSpans, byteSpan{start: s, end: e, kind: protocol.InputPartHuman})
		}
	}

	// Extract every numbered item's "   批注: ..." body preserving multi-line paragraphs & blank lines
	// up to the next numbered item header ("\n\n<N+1>. [...]") or EOF.
	const marker = "\n   批注: "
	if firstItemIdx >= 0 {
		itemIdx := firstItemIdx
		itemNo := 1
		for itemIdx >= 0 && itemIdx < len(rawBody) {
			nextItemIdx := findAnnotationItemHeader(rawBody, itemIdx+2, itemNo+1)
			itemEnd := len(rawBody)
			if nextItemIdx >= 0 {
				itemEnd = nextItemIdx
			}
			if rel := strings.Index(rawBody[itemIdx:itemEnd], marker); rel >= 0 {
				valStart := itemIdx + rel + len(marker)
				if s, e := trimByteRange(rawBody, valStart, itemEnd); e > s {
					humanSpans = append(humanSpans, byteSpan{start: s, end: e, kind: protocol.InputPartHuman})
				}
			}
			itemIdx = nextItemIdx
			itemNo++
		}
	} else {
		// Fallback for unnumbered legacy annotation text: scan marker occurrences up to next marker.
		search := 0
		for search < len(rawBody) {
			rel := strings.Index(rawBody[search:], marker)
			if rel < 0 {
				break
			}
			valStart := search + rel + len(marker)
			valEnd := len(rawBody)
			if nextRel := strings.Index(rawBody[valStart:], marker); nextRel >= 0 {
				valEnd = valStart + nextRel
			}
			if s, e := trimByteRange(rawBody, valStart, valEnd); e > s {
				humanSpans = append(humanSpans, byteSpan{start: s, end: e, kind: protocol.InputPartHuman})
			}
			search = valEnd
		}
	}
	if len(humanSpans) == 0 {
		return nil, false
	}
	return buildPartsFromExplicitHumanSpans(inputID, rawBody, humanSpans, protocol.InputPartAnnotationContext), true
}

func trimByteRange(s string, start, end int) (int, int) {
	if start < 0 {
		start = 0
	}
	if end > len(s) {
		end = len(s)
	}
	for start < end {
		r, sz := utf8.DecodeRuneInString(s[start:end])
		if !unicode.IsSpace(r) {
			break
		}
		start += sz
	}
	for end > start {
		r, sz := utf8.DecodeLastRuneInString(s[start:end])
		if !unicode.IsSpace(r) {
			break
		}
		end -= sz
	}
	return start, end
}
