package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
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

	// Structured human annotation batch: preserve exact human notes/annotation bodies as Trusted human parts,
	// while framing boilerplate stays InputPartAnnotationContext.
	if provenance == protocol.InputProvenanceHumanAnnotation {
		if parts, ok := splitAnnotationBatchParts(inputID, rawBody); ok {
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
	if loc := boardPrefixRegexp.FindStringIndex(rawBody); loc != nil && loc[0] == 0 {
		prefixEnd := loc[1]
		ps, pe := trimByteRange(rawBody, 0, prefixEnd)
		if pe > ps {
			machineSpans = append(machineSpans, byteSpan{start: ps, end: pe, kind: protocol.InputPartBusEnvelope})
		}
		scanFrom = prefixEnd
	}

	// Pass 1: Detect all XML-tagged machine blocks with exact matching close tags (or self-closing tags).
	pos := scanFrom
	var xmlSpans []byteSpan
	for pos < len(rawBody) {
		lt := strings.IndexByte(rawBody[pos:], '<')
		if lt < 0 {
			break
		}
		tagStart := pos + lt
		if span, matched := matchXMLMachineBlock(rawBody, tagStart); matched {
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
	allMachine := make([]byteSpan, 0, len(machineSpans)+2)
	allMachine = append(allMachine, machineSpans...)
	if scanFrom < len(rawBody) {
		allMachine = append(allMachine, scanLineAnchoredMachineSpans(rawBody, scanFrom, len(rawBody), xmlSpans)...)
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

// --- Per-task continuity state & atomic promotion ---

func isNonHumanActorIDPrefix(actorID string) bool {
	aid := strings.ToLower(strings.TrimSpace(actorID))
	for _, p := range []string{"bus:", "schedule:", "agent:", "review_gate:", "pa:", "system:", "cron:", "timer:", "webhook:"} {
		if strings.HasPrefix(aid, p) {
			return true
		}
	}
	return false
}

func defaultContinuityViewForTaskTx(ctx context.Context, tx *sql.Tx, taskID string) (protocol.TaskContinuityView, error) {
	var projectID, createdBy, parentID, delegatedByAttID string
	var createdAt int64
	err := tx.QueryRowContext(ctx, `
		SELECT project_id, COALESCE(parent_task_id, ''), COALESCE(delegated_by_attempt_id, ''), created_by, created_at
		FROM tasks WHERE task_id = ?
	`, taskID).Scan(&projectID, &parentID, &delegatedByAttID, &createdBy, &createdAt)
	if errors.Is(err, sql.ErrNoRows) {
		return protocol.TaskContinuityView{}, fmt.Errorf("%w: task %s", ErrNotFound, taskID)
	}
	if err != nil {
		return protocol.TaskContinuityView{}, err
	}

	// Inspect task.created event and initial attempt payload (if present) so pre-upgrade
	// bus:spawn:*, schedule:*, agent:*, and PA-created tasks never falsely recover as human_direct.
	var evActorKindStr, evActorID string
	evErr := tx.QueryRowContext(ctx, `
		SELECT actor_kind, actor_id
		FROM events
		WHERE task_id = ? AND kind = 'task.created'
		ORDER BY seq ASC
		LIMIT 1
	`, taskID).Scan(&evActorKindStr, &evActorID)
	if evErr != nil && !errors.Is(evErr, sql.ErrNoRows) {
		return protocol.TaskContinuityView{}, evErr
	}

	var initAttemptID, initTPJSON string
	tpErr := tx.QueryRowContext(ctx, `
		SELECT attempt_id, trigger_payload_json
		FROM attempts
		WHERE task_id = ? AND attempt_no = 1
		LIMIT 1
	`, taskID).Scan(&initAttemptID, &initTPJSON)
	if tpErr != nil && !errors.Is(tpErr, sql.ErrNoRows) {
		return protocol.TaskContinuityView{}, tpErr
	}
	var initTP map[string]any
	if strings.TrimSpace(initTPJSON) != "" {
		_ = json.Unmarshal([]byte(initTPJSON), &initTP)
	}

	var hasBusWake int
	if strings.TrimSpace(initAttemptID) != "" {
		bwErr := tx.QueryRowContext(ctx, `
			SELECT EXISTS(SELECT 1 FROM pa_action_receipts WHERE action = 'bus_wake' AND param_hash = ?)
		`, initAttemptID).Scan(&hasBusWake)
		if bwErr != nil && !errors.Is(bwErr, sql.ErrNoRows) {
			return protocol.TaskContinuityView{}, bwErr
		}
	}

	tier := protocol.ContinuityTierInteractive
	prov := protocol.InputProvenanceHumanDirect
	actorKind := protocol.ActorHuman
	actorID := strings.TrimSpace(evActorID)

	if projectID == protocol.PAProjectID {
		tier = protocol.ContinuityTierHebi8
		if actorID == "" {
			actorID = "human"
		}
	} else if strings.TrimSpace(parentID) != "" || strings.TrimSpace(delegatedByAttID) != "" {
		tier = protocol.ContinuityTierWorker
		if protocol.ActorKind(evActorKindStr) == protocol.ActorPA || protocol.TaskCreatedBy(createdBy) == protocol.TaskCreatedByPA {
			actorKind = protocol.ActorPA
			prov = protocol.InputProvenancePADispatch
		} else {
			actorKind = protocol.ActorAgent
			prov = protocol.InputProvenanceAgentDelegation
		}
	} else {
		// Top-level non-Hebi8 task: derive real actor/provenance from task.created + initial attempt + created_by.
		effActorKind := protocol.ActorKind(strings.TrimSpace(evActorKindStr))
		if effActorKind == "" {
			if initAK := strings.TrimSpace(stringField(initTP, "initiatorActorKind")); initAK != "" {
				effActorKind = protocol.ActorKind(initAK)
			}
		}
		if actorID == "" {
			actorID = strings.TrimSpace(stringField(initTP, "initiatorActorId"))
		}
		initSrc := strings.TrimSpace(stringField(initTP, "initiatorSource"))

		switch {
		case protocol.TaskCreatedBy(createdBy) == protocol.TaskCreatedByPA || effActorKind == protocol.ActorPA || initSrc == string(protocol.PendingSourcePA):
			tier = protocol.ContinuityTierWorker
			actorKind = protocol.ActorPA
			prov = protocol.InputProvenancePADispatch
		case effActorKind == protocol.ActorAgent || initSrc == string(protocol.PendingSourceAgent):
			tier = protocol.ContinuityTierWorker
			actorKind = protocol.ActorAgent
			prov = protocol.InputProvenanceAgentDelegation
		case (effActorKind != "" && effActorKind != protocol.ActorHuman) ||
			isNonHumanActorIDPrefix(actorID) ||
			hasBusWake > 0 ||
			initSrc == string(protocol.PendingSourceSystem) ||
			stringField(initTP, "busWakeTicketId") != "" ||
			stringField(initTP, "busWakeReason") != "":
			tier = protocol.ContinuityTierWorker
			actorKind = effActorKind
			if actorKind == "" || actorKind == protocol.ActorHuman {
				actorKind = protocol.ActorSystem
			}
			prov = InferInputProvenance(actorKind, actorID, protocol.TriggerInitial, initTP, false, false, false, hasBusWake > 0)
			if prov.IsTrustedHuman() {
				prov = protocol.InputProvenanceSystem
			}
		case protocol.TaskCreatedBy(createdBy) != protocol.TaskCreatedByHuman &&
			protocol.TaskCreatedBy(createdBy) != protocol.TaskCreatedByCLI &&
			protocol.TaskCreatedBy(createdBy) != protocol.TaskCreatedByTemplate &&
			protocol.TaskCreatedBy(createdBy) != protocol.TaskCreatedByAnnotation:
			// Unknown legacy origin: never default to verified human_direct.
			tier = protocol.ContinuityTierWorker
			actorKind = protocol.ActorSystem
			prov = protocol.InputProvenanceSystem
		}
	}
	if actorID == "" {
		actorID = string(actorKind)
	}
	return protocol.TaskContinuityView{
		TaskID:           taskID,
		Tier:             tier,
		OriginActorKind:  actorKind,
		OriginActorID:    actorID,
		OriginProvenance: prov,
		PolicyRev:        1,
		RuntimeEpoch:     1,
		UpdatedAt:        createdAt,
	}, nil
}

func loadTaskContinuityStateTx(ctx context.Context, tx *sql.Tx, taskID string) (protocol.TaskContinuityView, error) {
	var v protocol.TaskContinuityView
	var tierStr, originActorKind, originActorID, originProv, promotedFrom, promotedBy string
	var promotedAt sql.NullInt64
	err := tx.QueryRowContext(ctx, `
		SELECT task_id, tier, origin_actor_kind, origin_actor_id, origin_provenance,
		       policy_rev, runtime_epoch, promoted_from_tier, promoted_by_input_id, promoted_at, updated_at
		FROM task_continuity_state
		WHERE task_id = ?
	`, taskID).Scan(
		&v.TaskID, &tierStr, &originActorKind, &originActorID, &originProv,
		&v.PolicyRev, &v.RuntimeEpoch, &promotedFrom, &promotedBy, &promotedAt, &v.UpdatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return defaultContinuityViewForTaskTx(ctx, tx, taskID)
	}
	if err != nil {
		return v, err
	}
	v.Tier = protocol.ContinuityTier(tierStr)
	v.OriginActorKind = protocol.ActorKind(originActorKind)
	v.OriginActorID = originActorID
	v.OriginProvenance = protocol.InputProvenanceKind(originProv)
	v.PromotedFromTier = protocol.ContinuityTier(promotedFrom)
	v.PromotedByInputID = promotedBy
	if promotedAt.Valid && promotedAt.Int64 > 0 {
		ts := promotedAt.Int64
		v.PromotedAt = &ts
	}
	return v, nil
}

func initTaskContinuityStateTx(
	ctx context.Context,
	tx *sql.Tx,
	taskID string,
	tier protocol.ContinuityTier,
	actorKind protocol.ActorKind,
	actorID string,
	provenance protocol.InputProvenanceKind,
	now int64,
) error {
	if !tier.IsValid() {
		tier = protocol.ContinuityTierInteractive
	}
	if now <= 0 {
		now = time.Now().UnixMilli()
	}
	_, err := tx.ExecContext(ctx, `
		INSERT INTO task_continuity_state (
			task_id, tier, origin_actor_kind, origin_actor_id, origin_provenance,
			policy_rev, runtime_epoch, promoted_from_tier, promoted_by_input_id, promoted_at, updated_at
		) VALUES (?, ?, ?, ?, ?, 1, 1, '', '', NULL, ?)
		ON CONFLICT(task_id) DO NOTHING
	`, taskID, string(tier), string(actorKind), strings.TrimSpace(actorID), string(provenance), now)
	return err
}

// promoteWorkerToInteractiveTx atomically promotes a Worker task to Interactive continuity inside
// the caller's BEGIN IMMEDIATE input transaction using CAS on policy_rev. Never auto-demotes.
func promoteWorkerToInteractiveTx(
	ctx context.Context,
	tx *sql.Tx,
	taskID string,
	inputID string,
	now int64,
) (bool, error) {
	if now <= 0 {
		now = time.Now().UnixMilli()
	}
	st, err := loadTaskContinuityStateTx(ctx, tx, taskID)
	if err != nil {
		return false, err
	}
	if st.Tier != protocol.ContinuityTierWorker {
		return false, nil
	}
	// Ensure row exists before CAS update (for legacy pre-migration worker tasks).
	if err := initTaskContinuityStateTx(ctx, tx, taskID, st.Tier, st.OriginActorKind, st.OriginActorID, st.OriginProvenance, now); err != nil {
		return false, err
	}
	res, err := tx.ExecContext(ctx, `
		UPDATE task_continuity_state
		SET tier = ?,
		    policy_rev = policy_rev + 1,
		    promoted_from_tier = ?,
		    promoted_by_input_id = ?,
		    promoted_at = COALESCE(promoted_at, ?),
		    updated_at = ?
		WHERE task_id = ? AND tier = ? AND policy_rev = ?
	`, string(protocol.ContinuityTierInteractive), string(protocol.ContinuityTierWorker),
		strings.TrimSpace(inputID), now, now, taskID, string(protocol.ContinuityTierWorker), st.PolicyRev)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

func bumpTaskRuntimeEpochTx(ctx context.Context, tx *sql.Tx, taskID string, now int64) error {
	if now <= 0 {
		now = time.Now().UnixMilli()
	}
	st, err := loadTaskContinuityStateTx(ctx, tx, taskID)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		return err
	}
	if err := initTaskContinuityStateTx(ctx, tx, taskID, st.Tier, st.OriginActorKind, st.OriginActorID, st.OriginProvenance, now); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `
		UPDATE task_continuity_state
		SET runtime_epoch = runtime_epoch + 1, updated_at = ?
		WHERE task_id = ?
	`, now, taskID)
	return err
}

// GetTaskContinuityState returns the continuity tier, provenance, policy revision, and promotion metadata for taskID.
func (s *Store) GetTaskContinuityState(ctx context.Context, taskID string) (protocol.TaskContinuityView, error) {
	var out protocol.TaskContinuityView
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		var err error
		out, err = loadTaskContinuityStateTx(ctx, tx, taskID)
		return err
	})
	return out, err
}

// --- Attributed Context Inputs ---

type recordContextInputTxParams struct {
	InputID            string
	TaskID             string
	AttemptID          string
	ActorKind          protocol.ActorKind
	ActorID            string
	Provenance         protocol.InputProvenanceKind
	RawBody            string
	ExplicitHumanSpans []byteSpan
	CreatedAt          int64
	MaybeExisting      bool
}

func recordContextInputTx(ctx context.Context, tx *sql.Tx, p recordContextInputTxParams) (protocol.ContextInputRecord, error) {
	var rec protocol.ContextInputRecord
	if strings.TrimSpace(p.TaskID) == "" || p.RawBody == "" {
		return rec, nil
	}
	now := p.CreatedAt
	if now <= 0 {
		now = time.Now().UnixMilli()
	}
	inputID := strings.TrimSpace(p.InputID)
	if inputID == "" {
		inputID = newID("inp")
	}
	if p.ActorKind == "" {
		p.ActorKind = protocol.ActorSystem
	}
	if strings.TrimSpace(p.ActorID) == "" {
		p.ActorID = string(p.ActorKind)
	}
	if !p.Provenance.IsValid() {
		p.Provenance = protocol.InputProvenanceSystem
	}

	// Only check for an existing row when caller explicitly binds a previously queued inputID
	// (e.g. ConsumeNextPendingInput); fresh enqueue/create paths execute a single INSERT.
	if p.MaybeExisting {
		if attID := strings.TrimSpace(p.AttemptID); attID != "" {
			if updRes, uErr := tx.ExecContext(ctx, `
				UPDATE task_context_inputs SET attempt_id = ?
				WHERE input_id = ? AND task_id = ? AND attempt_id = ''
			`, attID, inputID, p.TaskID); uErr == nil {
				if aff, _ := updRes.RowsAffected(); aff > 0 {
					return loadContextInputByIDTx(ctx, tx, p.TaskID, inputID)
				}
			}
		}
		var existingTaskID string
		err := tx.QueryRowContext(ctx, `
			SELECT task_id FROM task_context_inputs WHERE input_id = ?
		`, inputID).Scan(&existingTaskID)
		if err == nil && existingTaskID == p.TaskID {
			return loadContextInputByIDTx(ctx, tx, p.TaskID, inputID)
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return rec, err
		}
	}

	var parts []protocol.ContextInputPart
	var hasHuman bool
	if len(p.ExplicitHumanSpans) > 0 && p.ActorKind == protocol.ActorHuman && p.Provenance.IsTrustedHuman() {
		wrapperKind := protocol.InputPartSystemDelta
		if p.Provenance == protocol.InputProvenanceHumanAnnotation {
			wrapperKind = protocol.InputPartAnnotationContext
		}
		parts = buildPartsFromExplicitHumanSpans(inputID, p.RawBody, p.ExplicitHumanSpans, wrapperKind)
		for _, pt := range parts {
			if pt.Trusted && pt.Kind == protocol.InputPartHuman && strings.TrimSpace(pt.Text) != "" {
				hasHuman = true
				break
			}
		}
	} else {
		parts, hasHuman = SplitContextInputParts(inputID, p.RawBody, p.Provenance, p.ActorKind)
	}
	partsBytes, err := json.Marshal(parts)
	if err != nil {
		return rec, err
	}
	hasHumanInt := 0
	if hasHuman {
		hasHumanInt = 1
	}
	rawSHA := sha256Hex(p.RawBody)

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO task_context_inputs (
			input_id, task_id, attempt_id, turn_no, actor_kind, actor_id, provenance,
			raw_body, raw_sha256, parts_json, has_verified_human, created_at
		) VALUES (
			?, ?, ?,
			COALESCE((SELECT MAX(turn_no) FROM task_context_inputs WHERE task_id = ?), 0) + 1,
			?, ?, ?, ?, ?, ?, ?, ?
		)
	`, inputID, p.TaskID, strings.TrimSpace(p.AttemptID), p.TaskID,
		string(p.ActorKind), strings.TrimSpace(p.ActorID), string(p.Provenance),
		p.RawBody, rawSHA, string(partsBytes), hasHumanInt, now); err != nil {
		return rec, fmt.Errorf("insert task_context_inputs: %w", err)
	}

	return protocol.ContextInputRecord{
		InputID:          inputID,
		TaskID:           p.TaskID,
		AttemptID:        strings.TrimSpace(p.AttemptID),
		ActorKind:        p.ActorKind,
		ActorID:          strings.TrimSpace(p.ActorID),
		Provenance:       p.Provenance,
		RawBody:          p.RawBody,
		RawSHA256:        rawSHA,
		Parts:            parts,
		HasVerifiedHuman: hasHuman,
		CreatedAt:        now,
	}, nil
}

func inferQueueEditorProvenance(actorKind protocol.ActorKind, actorID string) protocol.InputProvenanceKind {
	switch actorKind {
	case protocol.ActorHuman:
		return protocol.InputProvenanceHumanDirect
	case protocol.ActorPA:
		return protocol.InputProvenancePADispatch
	case protocol.ActorAgent:
		return protocol.InputProvenanceAgentDelegation
	default:
		if strings.HasPrefix(strings.ToLower(strings.TrimSpace(actorID)), "schedule") {
			return protocol.InputProvenanceScheduleTrigger
		}
		return protocol.InputProvenanceSystem
	}
}

func updatePendingContextInputTx(ctx context.Context, tx *sql.Tx, taskID, inputID, newBody string, editorActorKind protocol.ActorKind, editorActorID string) error {
	var origActorKind, origActorID, origProv string
	err := tx.QueryRowContext(ctx, `
		SELECT actor_kind, actor_id, provenance
		FROM task_context_inputs
		WHERE task_id = ? AND input_id = ? AND attempt_id = ''
	`, taskID, inputID).Scan(&origActorKind, &origActorID, &origProv)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if editorActorKind == "" {
		editorActorKind = protocol.ActorKind(origActorKind)
	}
	if strings.TrimSpace(editorActorID) == "" {
		editorActorID = origActorID
		if strings.TrimSpace(editorActorID) == "" {
			editorActorID = string(editorActorKind)
		}
	}
	effProv := protocol.InputProvenanceKind(origProv)
	if editorActorKind != protocol.ActorHuman {
		// Non-human edit of a queued item MUST overwrite provenance & strip human trust.
		effProv = inferQueueEditorProvenance(editorActorKind, editorActorID)
	} else if !effProv.IsTrustedHuman() {
		effProv = protocol.InputProvenanceHumanDirect
	}
	parts, hasHuman := SplitContextInputParts(inputID, newBody, effProv, editorActorKind)
	partsBytes, err := json.Marshal(parts)
	if err != nil {
		return err
	}
	hasHumanInt := 0
	if hasHuman {
		hasHumanInt = 1
	}
	_, err = tx.ExecContext(ctx, `
		UPDATE task_context_inputs
		SET actor_kind = ?, actor_id = ?, provenance = ?, raw_body = ?, raw_sha256 = ?, parts_json = ?, has_verified_human = ?
		WHERE task_id = ? AND input_id = ? AND attempt_id = ''
	`, string(editorActorKind), editorActorID, string(effProv), newBody, sha256Hex(newBody), string(partsBytes), hasHumanInt, taskID, inputID)
	return err
}

func deletePendingContextInputTx(ctx context.Context, tx *sql.Tx, taskID, inputID string) error {
	_, err := tx.ExecContext(ctx, `
		DELETE FROM task_context_inputs
		WHERE task_id = ? AND input_id = ? AND attempt_id = ''
	`, taskID, inputID)
	return err
}

func loadContextInputByIDTx(ctx context.Context, tx *sql.Tx, taskID, inputID string) (protocol.ContextInputRecord, error) {
	var rec protocol.ContextInputRecord
	var actorKind, prov, partsJSON string
	var hasHumanInt int
	err := tx.QueryRowContext(ctx, `
		SELECT input_id, task_id, attempt_id, turn_no, actor_kind, actor_id, provenance,
		       raw_body, raw_sha256, parts_json, has_verified_human, created_at
		FROM task_context_inputs
		WHERE task_id = ? AND input_id = ?
	`, taskID, inputID).Scan(
		&rec.InputID, &rec.TaskID, &rec.AttemptID, &rec.TurnNo,
		&actorKind, &rec.ActorID, &prov,
		&rec.RawBody, &rec.RawSHA256, &partsJSON, &hasHumanInt, &rec.CreatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return rec, fmt.Errorf("%w: input %s not found on task %s", ErrNotFound, inputID, taskID)
	}
	if err != nil {
		return rec, err
	}
	rec.ActorKind = protocol.ActorKind(actorKind)
	rec.Provenance = protocol.InputProvenanceKind(prov)
	rec.HasVerifiedHuman = hasHumanInt != 0
	if strings.TrimSpace(partsJSON) != "" {
		_ = json.Unmarshal([]byte(partsJSON), &rec.Parts)
	}
	if rec.Parts == nil {
		rec.Parts = []protocol.ContextInputPart{}
	}
	return rec, nil
}

// ListTaskContextInputs returns attributed inputs for taskID ordered chronologically (turn_no ASC).
func (s *Store) ListTaskContextInputs(ctx context.Context, taskID string, limit int) ([]protocol.ContextInputRecord, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	var out []protocol.ContextInputRecord
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		var exists string
		if err := tx.QueryRowContext(ctx, `SELECT task_id FROM tasks WHERE task_id = ?`, taskID).Scan(&exists); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("%w: task %s", ErrNotFound, taskID)
			}
			return err
		}
		rows, err := tx.QueryContext(ctx, `
			SELECT input_id, task_id, attempt_id, turn_no, actor_kind, actor_id, provenance,
			       raw_body, raw_sha256, parts_json, has_verified_human, created_at
			FROM task_context_inputs
			WHERE task_id = ?
			ORDER BY turn_no DESC, created_at DESC
			LIMIT ?
		`, taskID, limit)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var rec protocol.ContextInputRecord
			var actorKind, prov, partsJSON string
			var hasHumanInt int
			if err := rows.Scan(
				&rec.InputID, &rec.TaskID, &rec.AttemptID, &rec.TurnNo,
				&actorKind, &rec.ActorID, &prov,
				&rec.RawBody, &rec.RawSHA256, &partsJSON, &hasHumanInt, &rec.CreatedAt,
			); err != nil {
				return err
			}
			rec.ActorKind = protocol.ActorKind(actorKind)
			rec.Provenance = protocol.InputProvenanceKind(prov)
			rec.HasVerifiedHuman = hasHumanInt != 0
			if strings.TrimSpace(partsJSON) != "" {
				_ = json.Unmarshal([]byte(partsJSON), &rec.Parts)
			}
			if rec.Parts == nil {
				rec.Parts = []protocol.ContextInputPart{}
			}
			out = append(out, rec)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		// Reverse to chronological order (oldest -> newest).
		for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
			out[i], out[j] = out[j], out[i]
		}
		return nil
	})
	if out == nil {
		out = []protocol.ContextInputRecord{}
	}
	return out, err
}

// VerifiedHumanSlice represents one trusted human-only text slice extracted from an attributed input.
type VerifiedHumanSlice struct {
	InputID   string
	PartID    string
	AttemptID string
	TurnNo    int
	Text      string
	SHA256    string
	CreatedAt int64
}

// ListTaskVerifiedHumanSlices returns chronological verified human-only slices for taskID
// (excluding excludeAttemptID when provided so the current in-flight request is never duplicated).
// When minAttemptNo > 0, inputs/attempts at or before minAttemptNo (pre-reset floor) are excluded.
// When maxAttemptNo > 0, inputs/attempts after maxAttemptNo are excluded.
// Machine receipts, bus envelopes, system deltas, and child_result turns are strictly excluded.
func (s *Store) ListTaskVerifiedHumanSlices(
	ctx context.Context,
	taskID string,
	excludeAttemptID string,
	minAttemptNo int,
	maxAttemptNo int,
	limit int,
) ([]VerifiedHumanSlice, error) {
	if limit <= 0 || limit > 200 {
		limit = 64
	}
	excludeAttemptID = strings.TrimSpace(excludeAttemptID)

	type orderedSlice struct {
		slice     VerifiedHumanSlice
		attemptNo int
		orderIdx  int
	}
	var merged []orderedSlice

	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		// Strictly exclude unconsumed/undispatched mutable queue rows in task_pending_inputs
		// so future queued items never leak into an earlier attempt's Working View verbatim slot,
		// while still preserving immutable initial task goals (not in task_pending_inputs).
		rows, err := tx.QueryContext(ctx, `
			SELECT i.input_id, i.attempt_id, i.turn_no, i.parts_json, i.created_at, COALESCE(a.attempt_no, 0)
			FROM task_context_inputs i
			LEFT JOIN attempts a ON a.attempt_id = i.attempt_id
			WHERE i.task_id = ?
			  AND i.has_verified_human = 1
			  AND i.actor_kind = 'human'
			  AND NOT EXISTS (
			      SELECT 1 FROM task_pending_inputs p
			      WHERE p.input_id = i.input_id
			        AND (p.state != 'dispatched' OR i.attempt_id = '')
			  )
			ORDER BY COALESCE(a.attempt_no, i.turn_no) DESC, i.turn_no DESC, i.created_at DESC
			LIMIT ?
		`, taskID, limit*2)
		if err != nil {
			return err
		}
		type rawRow struct {
			inputID   string
			attemptID string
			turnNo    int
			partsJSON string
			createdAt int64
			attemptNo int
		}
		var fetched []rawRow
		for rows.Next() {
			var r rawRow
			if err := rows.Scan(&r.inputID, &r.attemptID, &r.turnNo, &r.partsJSON, &r.createdAt, &r.attemptNo); err != nil {
				rows.Close()
				return err
			}
			if excludeAttemptID != "" && strings.TrimSpace(r.attemptID) == excludeAttemptID {
				continue
			}
			effNo := r.attemptNo
			if effNo <= 0 {
				effNo = r.turnNo
			}
			if effNo <= 0 {
				continue
			}
			if minAttemptNo > 0 && effNo <= minAttemptNo {
				continue
			}
			if maxAttemptNo > 0 && effNo > maxAttemptNo {
				continue
			}
			fetched = append(fetched, r)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}

		// Reverse to chronological order (oldest -> newest) before unpacking parts.
		for i, j := 0, len(fetched)-1; i < j; i, j = i+1, j-1 {
			fetched[i], fetched[j] = fetched[j], fetched[i]
		}
		for _, r := range fetched {
			var parts []protocol.ContextInputPart
			if json.Unmarshal([]byte(r.partsJSON), &parts) != nil {
				continue
			}
			for pi, p := range parts {
				if !p.Trusted || p.Kind != protocol.InputPartHuman || strings.TrimSpace(p.Text) == "" {
					continue
				}
				merged = append(merged, orderedSlice{
					slice: VerifiedHumanSlice{
						InputID:   r.inputID,
						PartID:    p.PartID,
						AttemptID: r.attemptID,
						TurnNo:    r.turnNo,
						Text:      p.Text,
						SHA256:    p.SHA256,
						CreatedAt: r.createdAt,
					},
					attemptNo: r.attemptNo,
					orderIdx:  pi,
				})
			}
		}

		// Per-attempt legacy fallback: any pre-migration historical attempt that does NOT have
		// a task_context_inputs row yet (even if newer turns already wrote to task_context_inputs)
		// is split cleanly so human turns survive upgrades while machine/child_result/bus turns never enter.
		var taskParentID, taskDelegatedByAttID string
		if err := tx.QueryRowContext(ctx, `
			SELECT COALESCE(parent_task_id, ''), COALESCE(delegated_by_attempt_id, '')
			FROM tasks WHERE task_id = ?
		`, taskID).Scan(&taskParentID, &taskDelegatedByAttID); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("%w: task %s", ErrNotFound, taskID)
			}
			return err
		}
		originCont, originErr := loadTaskContinuityStateTx(ctx, tx, taskID)
		if originErr != nil {
			return originErr
		}

		aRows, qErr := tx.QueryContext(ctx, `
			SELECT a.attempt_id, a.attempt_no, a.trigger_kind, a.trigger_payload_json, a.started_at
			FROM attempts a
			WHERE a.task_id = ?
			  AND a.trigger_kind IN ('initial', 'followup', 'annotation_batch')
			  AND (? <= 0 OR a.attempt_no > ?)
			  AND (? <= 0 OR a.attempt_no <= ?)
			  AND NOT EXISTS (
			      SELECT 1 FROM task_context_inputs i
			      WHERE i.task_id = a.task_id AND i.attempt_id = a.attempt_id
			  )
			ORDER BY a.attempt_no ASC
		`, taskID, minAttemptNo, minAttemptNo, maxAttemptNo, maxAttemptNo)
		if qErr != nil {
			return qErr
		}
		defer aRows.Close()
		for aRows.Next() {
			var attID, trig, tpJSON string
			var attNo int
			var startedAt int64
			if err := aRows.Scan(&attID, &attNo, &trig, &tpJSON, &startedAt); err != nil {
				return err
			}
			if excludeAttemptID != "" && attID == excludeAttemptID {
				continue
			}
			if trig == string(protocol.TriggerInitial) {
				if strings.TrimSpace(taskParentID) != "" ||
					strings.TrimSpace(taskDelegatedByAttID) != "" ||
					originCont.OriginActorKind != protocol.ActorHuman ||
					!originCont.OriginProvenance.IsTrustedHuman() {
					continue
				}
			}
			var tp map[string]any
			_ = json.Unmarshal([]byte(tpJSON), &tp)
			initActor := strings.TrimSpace(stringField(tp, "initiatorActorKind"))
			initActorID := strings.TrimSpace(stringField(tp, "initiatorActorId"))
			initSource := strings.TrimSpace(stringField(tp, "initiatorSource"))
			if initActor != "" && initActor != string(protocol.ActorHuman) {
				continue
			}
			if isNonHumanActorIDPrefix(initActorID) ||
				stringField(tp, "busWakeTicketId") != "" ||
				stringField(tp, "busWakeReason") != "" {
				continue
			}
			if initSource != "" &&
				initSource != string(protocol.PendingSourceHuman) &&
				initSource != string(protocol.PendingSourceDiffDrawer) &&
				initSource != string(protocol.PendingSourceRyugi) {
				continue
			}
			prompt := strings.TrimSpace(extractFullPromptText(tpJSON))
			if prompt == "" {
				continue
			}
			legacyProv := protocol.InputProvenanceHumanDirect
			if trig == string(protocol.TriggerAnnotationBatch) {
				legacyProv = protocol.InputProvenanceHumanAnnotation
			}
			legacyInputID := fmt.Sprintf("att_%d", attNo)
			parts, hasHuman := SplitContextInputParts(legacyInputID, prompt, legacyProv, protocol.ActorHuman)
			if !hasHuman {
				continue
			}
			for pi, p := range parts {
				if p.Trusted && p.Kind == protocol.InputPartHuman && strings.TrimSpace(p.Text) != "" {
					merged = append(merged, orderedSlice{
						slice: VerifiedHumanSlice{
							InputID:   legacyInputID,
							PartID:    p.PartID,
							AttemptID: attID,
							TurnNo:    attNo,
							Text:      p.Text,
							SHA256:    p.SHA256,
							CreatedAt: startedAt,
						},
						attemptNo: attNo,
						orderIdx:  pi,
					})
				}
			}
		}
		return aRows.Err()
	})
	if err != nil {
		return nil, err
	}

	sort.SliceStable(merged, func(i, j int) bool {
		ai, aj := merged[i].attemptNo, merged[j].attemptNo
		if ai > 0 && aj > 0 && ai != aj {
			return ai < aj
		}
		if merged[i].slice.CreatedAt != merged[j].slice.CreatedAt {
			return merged[i].slice.CreatedAt < merged[j].slice.CreatedAt
		}
		if merged[i].slice.TurnNo != merged[j].slice.TurnNo {
			return merged[i].slice.TurnNo < merged[j].slice.TurnNo
		}
		return merged[i].orderIdx < merged[j].orderIdx
	})
	out := make([]VerifiedHumanSlice, 0, len(merged))
	for _, m := range merged {
		out = append(out, m.slice)
	}
	if len(out) > limit {
		out = out[len(out)-limit:]
	}
	return out, nil
}

// --- Append-Only context.decision Ledger & Scoped Net-Active Resolution ---

// RecordContextDecisionParams configures Hub-verified append-only context.decision recording.
type RecordContextDecisionParams struct {
	TaskID              string
	ActorKind           protocol.ActorKind
	ActorID             string
	ExplicitHumanAction bool
	Request             protocol.RecordContextDecisionRequest
}

type recordContextDecisionTxParams struct {
	EventID             string
	TaskID              string
	AttemptID           string
	ActorKind           protocol.ActorKind
	ActorID             string
	ExplicitHumanAction bool
	Idempotent          bool
	CreatedAt           int64
	Request             protocol.RecordContextDecisionRequest
}

// RecordContextDecision validates, verifies human quote/authority strictly on the Hub,
// and appends an immutable context.decision event to the existing events table.
func (s *Store) RecordContextDecision(ctx context.Context, p RecordContextDecisionParams) (protocol.ContextDecision, protocol.EventRecord, error) {
	var dec protocol.ContextDecision
	var ev protocol.EventRecord
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		var rErr error
		dec, ev, _, rErr = recordContextDecisionTx(ctx, tx, recordContextDecisionTxParams{
			TaskID:              p.TaskID,
			ActorKind:           p.ActorKind,
			ActorID:             p.ActorID,
			ExplicitHumanAction: p.ExplicitHumanAction,
			Request:             p.Request,
		})
		return rErr
	})
	return dec, ev, err
}

func recordContextDecisionTx(ctx context.Context, tx *sql.Tx, p recordContextDecisionTxParams) (protocol.ContextDecision, protocol.EventRecord, bool, error) {
	var dec protocol.ContextDecision
	var ev protocol.EventRecord

	taskID := strings.TrimSpace(p.TaskID)
	if taskID == "" {
		return dec, ev, false, fmt.Errorf("%w: taskId is required", ErrInvalidInput)
	}
	req := p.Request
	if !req.Change.IsValid() {
		return dec, ev, false, fmt.Errorf("%w: invalid decision change %q", ErrInvalidInput, req.Change)
	}
	ruleID := strings.TrimSpace(req.RuleID)
	if ruleID == "" {
		if req.Change == protocol.DecisionSetFocus {
			ruleID = "focus"
		} else {
			return dec, ev, false, fmt.Errorf("%w: ruleId is required", ErrInvalidInput)
		}
	}
	if p.ActorKind == "" {
		p.ActorKind = protocol.ActorSystem
	}
	if strings.TrimSpace(p.ActorID) == "" {
		p.ActorID = string(p.ActorKind)
	}

	scope := protocol.ContextDecisionScope{
		Task:      strings.TrimSpace(req.Scope.Task),
		Artifact:  strings.TrimSpace(req.Scope.Artifact),
		Condition: strings.TrimSpace(req.Scope.Condition),
	}
	if scope.Task == "" {
		scope.Task = taskID
	}

	effect := protocol.ContextDecisionEffect{
		Requirement: strings.TrimSpace(req.Effect.Requirement),
		Action:      strings.TrimSpace(req.Effect.Action),
		Allowed:     req.Effect.Allowed,
		Summary:     strings.TrimSpace(req.Effect.Summary),
		Why:         strings.TrimSpace(req.Effect.Why),
	}
	replaces := dedupeStrings(req.Replaces)
	now := p.CreatedAt
	if now <= 0 {
		now = time.Now().UnixMilli()
	}

	var projectID string
	var archivedAt sql.NullInt64
	if err := tx.QueryRowContext(ctx, `SELECT project_id, archived_at FROM tasks WHERE task_id = ?`, taskID).Scan(&projectID, &archivedAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return dec, ev, false, fmt.Errorf("%w: task %s", ErrNotFound, taskID)
		}
		return dec, ev, false, err
	}
	if archivedAt.Valid {
		return dec, ev, false, fmt.Errorf("%w: task %s", ErrTaskArchived, taskID)
	}

	// Verify all replaced decision IDs exist within THIS task's append-only event stream.
	for _, oldID := range replaces {
		var foundID string
		qErr := tx.QueryRowContext(ctx, `
			SELECT event_id FROM events
			WHERE task_id = ? AND kind = ? AND event_id = ?
		`, taskID, string(protocol.EventContextDecision), oldID).Scan(&foundID)
		if errors.Is(qErr, sql.ErrNoRows) {
			return dec, ev, false, fmt.Errorf("%w: replaced decision %q not found on task %s", ErrInvalidInput, oldID, taskID)
		}
		if qErr != nil {
			return dec, ev, false, qErr
		}
	}

	// Hub-enforced authority verification (client-supplied Authority NEVER grants confirmed_human!).
	inputID := strings.TrimSpace(req.InputID)
	partID := strings.TrimSpace(req.PartID)
	var verifiedQuote *protocol.ContextDecisionQuote
	authority := protocol.AuthorityCandidateUnverified

	if req.Quote != nil {
		rawRef := strings.TrimSpace(req.Quote.Ref)
		if rawRef == "" {
			return dec, ev, false, fmt.Errorf("%w: quote.ref is required when quote is provided", ErrForbidden)
		}
		refInputID, refPartHint := parseQuoteRef(rawRef)
		if refInputID == "" {
			return dec, ev, false, fmt.Errorf("%w: quote.ref %q must reference a valid inputId", ErrForbidden, req.Quote.Ref)
		}
		if inputID != "" && refInputID != inputID {
			return dec, ev, false, fmt.Errorf("%w: quote.ref %q references input %q, does not match inputId %q", ErrForbidden, req.Quote.Ref, refInputID, inputID)
		}
		qInputID := inputID
		if qInputID == "" {
			qInputID = refInputID
		}
		matchedPart, vq, vErr := verifyHumanQuoteTx(ctx, tx, taskID, qInputID, partID, refPartHint, *req.Quote)
		if vErr != nil {
			return dec, ev, false, vErr
		}
		inputID = qInputID
		partID = matchedPart.PartID
		verifiedQuote = &vq
		if req.Authority != protocol.AuthorityCandidateUnverified {
			authority = protocol.AuthorityConfirmedHuman
		}
	} else if p.ExplicitHumanAction && p.ActorKind == protocol.ActorHuman {
		if inputID != "" {
			inp, iErr := loadContextInputByIDTx(ctx, tx, taskID, inputID)
			if iErr != nil {
				return dec, ev, false, iErr
			}
			if mutable, mErr := isUnconsumedMutablePendingInputTx(ctx, tx, inputID, inp.AttemptID); mErr != nil {
				return dec, ev, false, mErr
			} else if mutable {
				return dec, ev, false, fmt.Errorf("%w: input %s is an unconsumed mutable queue item and cannot back a confirmed decision until dispatched", ErrForbidden, inputID)
			}
			if inp.ActorKind != protocol.ActorHuman || !inp.HasVerifiedHuman {
				return dec, ev, false, fmt.Errorf("%w: input %s does not contain verified human content", ErrForbidden, inputID)
			}
			var matched *protocol.ContextInputPart
			for i := range inp.Parts {
				pt := &inp.Parts[i]
				if !pt.Trusted || pt.Kind != protocol.InputPartHuman {
					continue
				}
				if partID == "" || pt.PartID == partID {
					matched = pt
					break
				}
			}
			if matched == nil {
				return dec, ev, false, fmt.Errorf("%w: no verified human part found on input %s", ErrForbidden, inputID)
			}
			partID = matched.PartID
			verifiedQuote = &protocol.ContextDecisionQuote{
				Ref:        "turn/" + inputID,
				RangeBytes: []int{matched.StartByte, matched.EndByte},
				SHA256:     matched.SHA256,
				Excerpt:    truncateRunes(matched.Text, 240),
			}
		}
		if req.Authority != protocol.AuthorityCandidateUnverified {
			authority = protocol.AuthorityConfirmedHuman
		}
	} else {
		// Model/agent/system proposal without a verified human quote ALWAYS stays candidate_unverified.
		authority = protocol.AuthorityCandidateUnverified
	}

	effectiveFrom := strings.TrimSpace(req.EffectiveFrom)
	if inputID != "" {
		if effectiveFrom != "" {
			parsedEF, _ := parseQuoteRef(effectiveFrom)
			if parsedEF != inputID {
				return dec, ev, false, fmt.Errorf("%w: effectiveFrom %q must match verified source input %q", ErrForbidden, effectiveFrom, inputID)
			}
		}
		effectiveFrom = inputID
	} else if authority != protocol.AuthorityConfirmedHuman {
		// Unquoted non-human candidates without a verified source input cannot claim synthetic effectiveFrom ordering.
		effectiveFrom = ""
	}

	decID := strings.TrimSpace(p.EventID)
	if decID == "" {
		decID = newID("dec")
	}
	payload := map[string]any{
		"id":        decID,
		"ruleId":    ruleID,
		"scope":     scope,
		"change":    req.Change,
		"effect":    effect,
		"authority": authority,
	}
	if inputID != "" {
		payload["inputId"] = inputID
	}
	if partID != "" {
		payload["partId"] = partID
	}
	if len(replaces) > 0 {
		payload["replaces"] = replaces
	}
	if verifiedQuote != nil {
		payload["quote"] = verifiedQuote
	}
	if effectiveFrom != "" {
		payload["effectiveFrom"] = effectiveFrom
	}

	evIns := eventInsert{
		EventID:    decID,
		StreamID:   "task:" + taskID,
		ProjectID:  projectID,
		TaskID:     taskID,
		AttemptID:  strings.TrimSpace(p.AttemptID),
		ActorKind:  p.ActorKind,
		ActorID:    strings.TrimSpace(p.ActorID),
		Kind:       protocol.EventContextDecision,
		Visibility: protocol.VisibilityAudit,
		Payload:    payload,
		CreatedAt:  now,
	}
	var insertedEv protocol.EventRecord
	var inserted bool
	var err error
	if p.Idempotent {
		insertedEv, inserted, err = insertEventIdempotentTx(ctx, tx, evIns)
	} else {
		insertedEv, err = insertEventTx(ctx, tx, evIns)
		inserted = err == nil
	}
	if err != nil {
		return dec, ev, false, err
	}
	ev = insertedEv
	dec = protocol.ContextDecision{
		ID:            decID,
		TaskID:        taskID,
		InputID:       inputID,
		PartID:        partID,
		RuleID:        ruleID,
		Scope:         scope,
		Change:        req.Change,
		Effect:        effect,
		Replaces:      replaces,
		Quote:         verifiedQuote,
		EffectiveFrom: effectiveFrom,
		RecordedSeq:   insertedEv.Seq,
		Authority:     authority,
		CreatedAt:     now,
	}
	return dec, ev, inserted, nil
}

func parseQuoteRef(ref string) (inputID string, partHint string) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return "", ""
	}
	ref = strings.TrimPrefix(ref, "turn/")
	ref = strings.TrimPrefix(ref, "input/")
	if hash := strings.IndexByte(ref, '#'); hash >= 0 {
		partHint = strings.TrimSpace(ref[hash+1:])
		ref = ref[:hash]
	}
	ref = strings.TrimSpace(ref)
	if ref == "" || strings.ContainsAny(ref, "/ \t\n\r") {
		return "", ""
	}
	return ref, partHint
}

func partMatchesHint(pt protocol.ContextInputPart, idx int, hint string) bool {
	if hint == "" {
		return true
	}
	if pt.PartID == hint || strconv.Itoa(idx) == hint {
		return true
	}
	return strings.HasSuffix(pt.PartID, "/"+hint)
}

func isUnconsumedMutablePendingInputTx(ctx context.Context, tx *sql.Tx, inputID, attemptID string) (bool, error) {
	if strings.TrimSpace(attemptID) != "" {
		return false, nil
	}
	var exists int
	err := tx.QueryRowContext(ctx, `
		SELECT EXISTS(
			SELECT 1 FROM task_pending_inputs
			WHERE input_id = ? AND state != 'dispatched'
		)
	`, inputID).Scan(&exists)
	if err != nil {
		return false, err
	}
	return exists > 0, nil
}

func verifyHumanQuoteTx(
	ctx context.Context,
	tx *sql.Tx,
	taskID string,
	inputID string,
	partID string,
	refPartHint string,
	quote protocol.ContextDecisionQuote,
) (protocol.ContextInputPart, protocol.ContextDecisionQuote, error) {
	inp, err := loadContextInputByIDTx(ctx, tx, taskID, inputID)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return protocol.ContextInputPart{}, protocol.ContextDecisionQuote{}, fmt.Errorf("%w: quoted input %s not found in task %s", ErrForbidden, inputID, taskID)
		}
		return protocol.ContextInputPart{}, protocol.ContextDecisionQuote{}, err
	}
	// Reject quoting unconsumed mutable queue items until they are bound/dispatched to an immutable attempt.
	if mutable, mErr := isUnconsumedMutablePendingInputTx(ctx, tx, inputID, inp.AttemptID); mErr != nil {
		return protocol.ContextInputPart{}, protocol.ContextDecisionQuote{}, mErr
	} else if mutable {
		return protocol.ContextInputPart{}, protocol.ContextDecisionQuote{}, fmt.Errorf("%w: quoted input %s is an unconsumed mutable queue item and cannot back a confirmed decision until dispatched", ErrForbidden, inputID)
	}
	if inp.ActorKind != protocol.ActorHuman || !inp.HasVerifiedHuman {
		return protocol.ContextInputPart{}, protocol.ContextDecisionQuote{}, fmt.Errorf("%w: quoted input %s is not verified human provenance (actor=%s provenance=%s)", ErrForbidden, inputID, inp.ActorKind, inp.Provenance)
	}
	if len(quote.RangeBytes) != 2 {
		return protocol.ContextInputPart{}, protocol.ContextDecisionQuote{}, fmt.Errorf("%w: quote.rangeBytes must be [start, end]", ErrInvalidInput)
	}
	start, end := quote.RangeBytes[0], quote.RangeBytes[1]
	if start < 0 || end <= start {
		return protocol.ContextInputPart{}, protocol.ContextDecisionQuote{}, fmt.Errorf("%w: invalid quote.rangeBytes [%d, %d)", ErrInvalidInput, start, end)
	}
	wantSHA := strings.ToLower(strings.TrimSpace(quote.SHA256))
	if wantSHA == "" {
		return protocol.ContextInputPart{}, protocol.ContextDecisionQuote{}, fmt.Errorf("%w: quote.sha256 is required", ErrInvalidInput)
	}

	verifySlice := func(text string, s, e int) (string, bool) {
		if s < 0 || e <= s || e > len(text) {
			return "", false
		}
		if !utf8.RuneStart(text[s]) || (e < len(text) && !utf8.RuneStart(text[e])) {
			return "", false
		}
		sub := text[s:e]
		if !utf8.ValidString(sub) {
			return "", false
		}
		if sha256Hex(sub) != wantSHA {
			return "", false
		}
		return sub, true
	}

	canonicalRef := "turn/" + inputID
	if refPartHint != "" {
		canonicalRef = canonicalRef + "#" + refPartHint
	}

	// Verify against specified (or any) Trusted human part, standardizing stored rangeBytes on canonical
	// raw input UTF-8 byte offsets [rawStart, rawEnd). Supports both canonical raw offsets (matching
	// `h8o context inputs`) and part-relative [0, len(pt.Text)] offsets even when partID is specified.
	for idx, pt := range inp.Parts {
		if partID != "" && pt.PartID != partID {
			continue
		}
		if refPartHint != "" && !partMatchesHint(pt, idx, refPartHint) {
			continue
		}
		if !pt.Trusted || pt.Kind != protocol.InputPartHuman {
			if partID != "" || refPartHint != "" {
				return protocol.ContextInputPart{}, protocol.ContextDecisionQuote{}, fmt.Errorf("%w: part %s is not a verified human slice (kind=%s)", ErrForbidden, pt.PartID, pt.Kind)
			}
			continue
		}
		// 1. Canonical raw input byte offsets strictly contained inside this Trusted human part.
		if start >= pt.StartByte && end <= pt.EndByte && end <= len(inp.RawBody) {
			if sub, ok := verifySlice(inp.RawBody, start, end); ok {
				return pt, protocol.ContextDecisionQuote{
					Ref:        canonicalRef,
					RangeBytes: []int{start, end},
					SHA256:     wantSHA,
					Excerpt:    truncateRunes(sub, 240),
				}, nil
			}
		}
		// 2. Part-relative offsets inside pt.Text -> resolve to canonical raw byte offsets.
		if sub, ok := verifySlice(pt.Text, start, end); ok {
			return pt, protocol.ContextDecisionQuote{
				Ref:        canonicalRef,
				RangeBytes: []int{pt.StartByte + start, pt.StartByte + end},
				SHA256:     wantSHA,
				Excerpt:    truncateRunes(sub, 240),
			}, nil
		}
	}

	return protocol.ContextInputPart{}, protocol.ContextDecisionQuote{}, fmt.Errorf("%w: quote byte range [%d, %d) / sha256 did not match any verified human slice on input %s", ErrForbidden, start, end, inputID)
}

type decisionScopeKey struct {
	Task      string
	Artifact  string
	Condition string
	RuleID    string
}

func normalizeDecisionScopeKey(d protocol.ContextDecision) decisionScopeKey {
	task := strings.ToLower(strings.TrimSpace(d.Scope.Task))
	if task == "" {
		task = strings.ToLower(strings.TrimSpace(d.TaskID))
	}
	return decisionScopeKey{
		Task:      task,
		Artifact:  strings.ToLower(strings.TrimSpace(d.Scope.Artifact)),
		Condition: strings.ToLower(strings.TrimSpace(d.Scope.Condition)),
		RuleID:    strings.ToLower(strings.TrimSpace(d.RuleID)),
	}
}

func canDecisionReplaceTarget(newer, older protocol.ContextDecision) bool {
	nk := normalizeDecisionScopeKey(newer)
	ok := normalizeDecisionScopeKey(older)
	if nk.Task != ok.Task {
		return false
	}
	// Never revoke a sibling rule with a different ruleId (e.g. nav/mobile layout vs review)!
	if nk.RuleID != ok.RuleID {
		return false
	}
	if nk.Artifact != "" && ok.Artifact != "" && nk.Artifact != ok.Artifact {
		return false
	}
	// A scoped condition exception (e.g. condition="mobile") MUST NOT revoke an untouched
	// baseline (condition="" or condition="desktop")!
	if nk.Condition != "" && nk.Condition != ok.Condition {
		return false
	}
	// Global override (nk.Condition == "") replacing a scoped condition requires exact artifact match.
	if nk.Condition == "" && ok.Condition != "" {
		return nk.Artifact == ok.Artifact
	}
	// Exact condition match with matching ruleId and compatible artifact.
	return nk.Artifact == ok.Artifact || nk.Artifact == "" || ok.Artifact == ""
}

type decisionInputOrder struct {
	AttemptNo      int
	TurnNo         int
	AnchorEventSeq int64
	InputRowID     int64
	CreatedAt      int64
}

type decisionEffectiveSortKey struct {
	AnchorSeq   int64
	AttemptNo   int
	TurnNo      int
	InputRowID  int64
	NatTieBreak int64
	RecordedSeq int64
	CreatedAt   int64
	ID          string
	// Temporary metadata used strictly before sorting to normalize synthetic natural-number groups.
	hasNatNum bool
	natPrefix string
	natNum    int64
}

var effectiveFromNaturalRe = regexp.MustCompile(`^(?:turn/|input/)?([A-Za-z_]*?)(\d+)$`)

func buildDecisionSortKey(d protocol.ContextDecision, idx int, inputOrders map[string]decisionInputOrder) decisionEffectiveSortKey {
	baseSeq := d.RecordedSeq
	if baseSeq <= 0 {
		baseSeq = int64(idx + 1)
	}
	k := decisionEffectiveSortKey{
		AnchorSeq:   baseSeq,
		RecordedSeq: d.RecordedSeq,
		CreatedAt:   d.CreatedAt,
		ID:          d.ID,
	}
	refID := strings.TrimSpace(d.EffectiveFrom)
	if refID != "" {
		if parsed, _ := parseQuoteRef(refID); parsed != "" {
			refID = parsed
		}
	}
	if refID == "" {
		refID = strings.TrimSpace(d.InputID)
	}
	if ord, ok := inputOrders[refID]; ok {
		k.AttemptNo = ord.AttemptNo
		k.TurnNo = ord.TurnNo
		k.InputRowID = ord.InputRowID
		if ord.AnchorEventSeq > 0 {
			k.AnchorSeq = ord.AnchorEventSeq
		}
		return k
	}
	if d.InputID != "" {
		if ord, ok := inputOrders[strings.TrimSpace(d.InputID)]; ok {
			k.AttemptNo = ord.AttemptNo
			k.TurnNo = ord.TurnNo
			k.InputRowID = ord.InputRowID
			if ord.AnchorEventSeq > 0 {
				k.AnchorSeq = ord.AnchorEventSeq
			}
			return k
		}
	}
	if ef := strings.TrimSpace(d.EffectiveFrom); ef != "" {
		if m := effectiveFromNaturalRe.FindStringSubmatch(ef); len(m) == 3 {
			if n, err := strconv.ParseInt(m[2], 10, 64); err == nil {
				k.hasNatNum = true
				k.natPrefix = strings.ToLower(m[1])
				k.natNum = n
				k.NatTieBreak = n
			}
		}
	}
	return k
}

// decisionSortKeyLess implements a strictly transitive, unconditional lexicographic strict weak ordering.
func decisionSortKeyLess(a, b decisionEffectiveSortKey) bool {
	if a.AnchorSeq != b.AnchorSeq {
		return a.AnchorSeq < b.AnchorSeq
	}
	if a.AttemptNo != b.AttemptNo {
		return a.AttemptNo < b.AttemptNo
	}
	if a.TurnNo != b.TurnNo {
		return a.TurnNo < b.TurnNo
	}
	if a.InputRowID != b.InputRowID {
		return a.InputRowID < b.InputRowID
	}
	if a.NatTieBreak != b.NatTieBreak {
		return a.NatTieBreak < b.NatTieBreak
	}
	if a.RecordedSeq != b.RecordedSeq {
		return a.RecordedSeq < b.RecordedSeq
	}
	if a.CreatedAt != b.CreatedAt {
		return a.CreatedAt < b.CreatedAt
	}
	return a.ID < b.ID
}

// ResolveContextDecisions computes the deterministic net-active confirmed decision set,
// unverified candidate gaps, and superseded decision IDs from chronological context.decision events.
//
// Invariants:
//   - Only confirmed_human decisions enter ActiveDecisions or supersede prior decisions.
//   - Implicit changes follow canonical effectiveFrom order. An explicit, scope-valid
//     replacement must replay after the confirmed decision it names.
//   - Superseded decisions are removed from ActiveDecisions (never competing in prompt attention)
//     while preserved in append-only History for audit/query.
//   - Scoped exceptions (e.g. condition="mobile") NEVER revoke an untouched baseline
//     (condition="" or "desktop") or another ruleId (e.g. "review-entry").
func ResolveContextDecisions(history []protocol.ContextDecision) (active []protocol.ContextDecision, gaps []protocol.ContextDecision, supersededIDs []string) {
	return resolveContextDecisionsWithOrder(history, nil)
}

func resolveContextDecisionsWithOrder(
	history []protocol.ContextDecision,
	inputOrders map[string]decisionInputOrder,
) (active []protocol.ContextDecision, gaps []protocol.ContextDecision, supersededIDs []string) {
	type replacementTarget struct {
		id    string
		scope decisionScopeKey
	}
	type indexedDecision struct {
		dec     protocol.ContextDecision
		key     decisionEffectiveSortKey
		targets []replacementTarget
	}
	ordered := make([]indexedDecision, len(history))
	prefixGroups := map[string][]int{}
	for i, d := range history {
		k := buildDecisionSortKey(d, i, inputOrders)
		ordered[i] = indexedDecision{
			dec: d,
			key: k,
		}
		if k.hasNatNum {
			prefixGroups[k.natPrefix] = append(prefixGroups[k.natPrefix], i)
		}
	}
	// Normalize synthetic natural-number EffectiveFrom groups (e.g. u09, u10) onto the sorted
	// representative AnchorSeqs of that prefix group before sorting, guaranteeing 100% strict
	// transitivity even when interleaved with unanchored decisions!
	for _, idxs := range prefixGroups {
		minSeqByNum := map[int64]int64{}
		for _, idx := range idxs {
			k := ordered[idx].key
			if prev, exists := minSeqByNum[k.natNum]; !exists || k.AnchorSeq < prev {
				minSeqByNum[k.natNum] = k.AnchorSeq
			}
		}
		if len(minSeqByNum) <= 1 {
			continue
		}
		nums := make([]int64, 0, len(minSeqByNum))
		repSeqs := make([]int64, 0, len(minSeqByNum))
		for num, seq := range minSeqByNum {
			nums = append(nums, num)
			repSeqs = append(repSeqs, seq)
		}
		sort.Slice(nums, func(i, j int) bool { return nums[i] < nums[j] })
		sort.Slice(repSeqs, func(i, j int) bool { return repSeqs[i] < repSeqs[j] })
		mapped := make(map[int64]int64, len(nums))
		for j, num := range nums {
			mapped[num] = repSeqs[j]
		}
		for _, idx := range idxs {
			ordered[idx].key.AnchorSeq = mapped[ordered[idx].key.natNum]
		}
	}
	// A confirmation can quote a turn before the rule it explicitly replaces.
	// Process references in append order so chains inherit their target's replay
	// position without changing the quote's effectiveFrom or the sort comparator.
	sort.SliceStable(ordered, func(i, j int) bool {
		return ordered[i].dec.RecordedSeq < ordered[j].dec.RecordedSeq
	})
	prior := make(map[string]int)
	latestConfirmedRecordedSeq := make(map[decisionScopeKey]int64)
	for i := range ordered {
		item := &ordered[i]
		d := item.dec
		if d.Authority != protocol.AuthorityConfirmedHuman {
			continue
		}
		latestConfirmedRecordedSeq[normalizeDecisionScopeKey(d)] = d.RecordedSeq
		for _, id := range d.Replaces {
			pos, ok := prior[id]
			if !ok {
				continue
			}
			old := &ordered[pos]
			if !canDecisionReplaceTarget(d, old.dec) {
				continue
			}
			item.targets = append(item.targets, replacementTarget{id, normalizeDecisionScopeKey(old.dec)})
			if d.RecordedSeq > old.dec.RecordedSeq && decisionSortKeyLess(item.key, old.key) {
				item.key = old.key
				item.key.RecordedSeq, item.key.CreatedAt, item.key.ID = d.RecordedSeq, d.CreatedAt, d.ID
			}
		}
		if d.Change != protocol.DecisionRelease {
			prior[d.ID] = i
		}
	}
	sort.SliceStable(ordered, func(i, j int) bool {
		return decisionSortKeyLess(ordered[i].key, ordered[j].key)
	})

	activeByKey := map[decisionScopeKey]indexedDecision{}
	supersededSet := map[string]bool{}
	var supersededOrder []string
	markSuperseded := func(id string) {
		if id == "" || supersededSet[id] {
			return
		}
		supersededSet[id] = true
		supersededOrder = append(supersededOrder, id)
	}

	latestConfirmedByKey := map[decisionScopeKey]decisionEffectiveSortKey{}
	var rawCandidates []indexedDecision

	for _, item := range ordered {
		d := item.dec
		if d.Authority != protocol.AuthorityConfirmedHuman {
			rawCandidates = append(rawCandidates, item)
			continue
		}
		dk := normalizeDecisionScopeKey(d)
		latestConfirmedByKey[dk] = item.key

		// Only retire the named rule, never a successor in the same scope.
		for _, target := range item.targets {
			if current, ok := activeByKey[target.scope]; ok && current.dec.ID == target.id {
				delete(activeByKey, target.scope)
				markSuperseded(target.id)
			}
		}

		// Apply the operation on this decision's exact 4-tuple scope key.
		if prev, exists := activeByKey[dk]; exists {
			markSuperseded(prev.dec.ID)
			delete(activeByKey, dk)
		}
		if d.Change == protocol.DecisionRelease {
			// Release removes the rule from active set without installing a replacement command.
			continue
		}
		activeByKey[dk] = item
	}

	activeItems := make([]indexedDecision, 0, len(activeByKey))
	for _, it := range activeByKey {
		activeItems = append(activeItems, it)
	}
	sort.Slice(activeItems, func(i, j int) bool {
		return decisionSortKeyLess(activeItems[i].key, activeItems[j].key)
	})
	active = make([]protocol.ContextDecision, len(activeItems))
	for i, it := range activeItems {
		active[i] = it.dec
	}

	// A human may settle a proposal using an earlier quote. Keep proposals
	// recorded after that action, even when the same scope was confirmed before.
	gapByKey := map[decisionScopeKey]indexedDecision{}
	for _, c := range rawCandidates {
		ck := normalizeDecisionScopeKey(c.dec)
		if c.dec.RecordedSeq > 0 && latestConfirmedRecordedSeq[ck] > c.dec.RecordedSeq {
			continue
		}
		if confKey, ok := latestConfirmedByKey[ck]; ok && decisionSortKeyLess(c.key, confKey) {
			continue
		}
		gapByKey[ck] = c
	}
	gapItems := make([]indexedDecision, 0, len(gapByKey))
	for _, g := range gapByKey {
		gapItems = append(gapItems, g)
	}
	sort.Slice(gapItems, func(i, j int) bool {
		return decisionSortKeyLess(gapItems[i].key, gapItems[j].key)
	})
	gaps = make([]protocol.ContextDecision, len(gapItems))
	for i, g := range gapItems {
		gaps[i] = g.dec
	}

	return active, gaps, supersededOrder
}

func loadTaskDecisionInputOrdersTx(ctx context.Context, tx *sql.Tx, taskID string) (map[string]decisionInputOrder, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT i.input_id,
		       COALESCE(a.attempt_no, 0),
		       i.turn_no,
		       CASE
		         WHEN i.attempt_id != '' THEN COALESCE((SELECT MIN(e.seq) FROM events e WHERE e.task_id = i.task_id AND e.attempt_id = i.attempt_id), 0)
		         ELSE COALESCE((SELECT MIN(e.seq) FROM events e WHERE e.task_id = i.task_id AND e.kind = 'task.created'), 0)
		       END,
		       i.rowid,
		       i.created_at
		FROM task_context_inputs i
		LEFT JOIN attempts a ON a.attempt_id = i.attempt_id
		WHERE i.task_id = ?
	`, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := map[string]decisionInputOrder{}
	for rows.Next() {
		var inpID string
		var ord decisionInputOrder
		if err := rows.Scan(&inpID, &ord.AttemptNo, &ord.TurnNo, &ord.AnchorEventSeq, &ord.InputRowID, &ord.CreatedAt); err != nil {
			return nil, err
		}
		out[inpID] = ord
	}
	return out, rows.Err()
}

func loadTaskContextDecisionsTx(ctx context.Context, tx *sql.Tx, taskID string) ([]protocol.ContextDecision, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT seq, event_id, actor_kind, payload_json, created_at
		FROM events
		WHERE task_id = ? AND kind = ?
		ORDER BY seq ASC
	`, taskID, string(protocol.EventContextDecision))
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []protocol.ContextDecision
	for rows.Next() {
		var seq, createdAt int64
		var eventID, actorKindStr, raw string
		if err := rows.Scan(&seq, &eventID, &actorKindStr, &raw, &createdAt); err != nil {
			return nil, err
		}
		var dec protocol.ContextDecision
		if err := json.Unmarshal([]byte(raw), &dec); err != nil {
			continue
		}
		var lateMeta struct {
			LateArrival bool `json:"late_arrival"`
		}
		_ = json.Unmarshal([]byte(raw), &lateMeta)
		if dec.ID == "" {
			dec.ID = eventID
		}
		dec.TaskID = taskID
		dec.RecordedSeq = seq
		dec.CreatedAt = createdAt
		if !dec.Authority.IsValid() {
			dec.Authority = protocol.AuthorityCandidateUnverified
		}
		// Defense-in-depth: late_arrival outbox frames and non-human decisions without a verified
		// quote can NEVER be elevated to confirmed_human on read.
		if lateMeta.LateArrival {
			dec.Authority = protocol.AuthorityCandidateUnverified
		}
		if dec.Authority == protocol.AuthorityConfirmedHuman &&
			protocol.ActorKind(actorKindStr) != protocol.ActorHuman &&
			(dec.Quote == nil || strings.TrimSpace(dec.Quote.Ref) == "" || strings.TrimSpace(dec.Quote.SHA256) == "" || len(dec.Quote.RangeBytes) != 2) {
			dec.Authority = protocol.AuthorityCandidateUnverified
		}
		out = append(out, dec)
	}
	return out, rows.Err()
}

func filterDecisionSliceAfterResetFloor(
	decisions []protocol.ContextDecision,
	effAttemptFloor int,
	effEventFloor int64,
	inputOrders map[string]decisionInputOrder,
) []protocol.ContextDecision {
	if (effAttemptFloor <= 0 && effEventFloor <= 0) || len(decisions) == 0 {
		return decisions
	}
	out := make([]protocol.ContextDecision, 0, len(decisions))
	for _, d := range decisions {
		if effEventFloor > 0 && d.RecordedSeq > 0 && d.RecordedSeq <= effEventFloor {
			continue
		}
		refID := strings.TrimSpace(d.EffectiveFrom)
		if refID != "" {
			if parsed, _ := parseQuoteRef(refID); parsed != "" {
				refID = parsed
			}
		}
		if refID == "" {
			refID = strings.TrimSpace(d.InputID)
		}
		if ord, ok := inputOrders[refID]; ok {
			if effAttemptFloor > 0 && ord.AttemptNo > 0 && ord.AttemptNo <= effAttemptFloor {
				continue
			}
			if effEventFloor > 0 && ord.AnchorEventSeq > 0 && ord.AnchorEventSeq <= effEventFloor {
				continue
			}
		}
		out = append(out, d)
	}
	return out
}

func loadTaskEffectiveResetFloorTx(ctx context.Context, tx *sql.Tx, taskID string, minAttemptNo int) (int, int64) {
	var dbAttemptFloor int
	var dbEventFloor int64
	_ = tx.QueryRowContext(ctx, `
		SELECT COALESCE(delta_floor_attempt_no, 0), COALESCE(delta_floor_event_seq, 0)
		FROM tasks WHERE task_id = ?
	`, taskID).Scan(&dbAttemptFloor, &dbEventFloor)
	effAttemptFloor := minAttemptNo
	if dbAttemptFloor > effAttemptFloor {
		effAttemptFloor = dbAttemptFloor
	}
	effEventFloor := dbEventFloor
	if effAttemptFloor > 0 {
		var attFloorSeq int64
		_ = tx.QueryRowContext(ctx, `
			SELECT COALESCE(MAX(e.seq), 0)
			FROM events e
			JOIN attempts a ON a.attempt_id = e.attempt_id
			WHERE a.task_id = ? AND a.attempt_no <= ?
		`, taskID, effAttemptFloor).Scan(&attFloorSeq)
		if attFloorSeq > effEventFloor {
			effEventFloor = attFloorSeq
		}
	}
	return effAttemptFloor, effEventFloor
}

// GetTaskContextDecisionsAfterResetFloor returns the post-reset net-active decisions, unverified gaps,
// superseded IDs, and post-reset history strictly excluding all decisions at or before the task's
// delta_floor_attempt_no / delta_floor_event_seq (including idle decisions recorded between attempts).
func (s *Store) GetTaskContextDecisionsAfterResetFloor(ctx context.Context, taskID string, minAttemptNo int) (protocol.TaskContextDecisionsResponse, error) {
	var resp protocol.TaskContextDecisionsResponse
	resp.TaskID = taskID
	resp.ActiveDecisions = []protocol.ContextDecision{}
	resp.History = []protocol.ContextDecision{}
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		cont, err := loadTaskContinuityStateTx(ctx, tx, taskID)
		if err != nil {
			return err
		}
		resp.Continuity = cont
		history, err := loadTaskContextDecisionsTx(ctx, tx, taskID)
		if err != nil {
			return err
		}
		inputOrders, err := loadTaskDecisionInputOrdersTx(ctx, tx, taskID)
		if err != nil {
			return err
		}
		effAttemptFloor, effEventFloor := loadTaskEffectiveResetFloorTx(ctx, tx, taskID, minAttemptNo)
		filteredHistory := filterDecisionSliceAfterResetFloor(history, effAttemptFloor, effEventFloor, inputOrders)
		active, gaps, superseded := resolveContextDecisionsWithOrder(filteredHistory, inputOrders)
		resp.ActiveDecisions = active
		resp.UnverifiedGaps = gaps
		resp.History = filteredHistory
		resp.SupersededIDs = superseded
		return nil
	})
	return resp, err
}

// GetTaskContextDecisions returns continuity state, net-active decisions, unverified gaps,
// superseded IDs, and full append-only decision history for taskID.
func (s *Store) GetTaskContextDecisions(ctx context.Context, taskID string) (protocol.TaskContextDecisionsResponse, error) {
	var resp protocol.TaskContextDecisionsResponse
	resp.TaskID = taskID
	resp.ActiveDecisions = []protocol.ContextDecision{}
	resp.History = []protocol.ContextDecision{}
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		cont, err := loadTaskContinuityStateTx(ctx, tx, taskID)
		if err != nil {
			return err
		}
		resp.Continuity = cont
		history, err := loadTaskContextDecisionsTx(ctx, tx, taskID)
		if err != nil {
			return err
		}
		inputOrders, err := loadTaskDecisionInputOrdersTx(ctx, tx, taskID)
		if err != nil {
			return err
		}
		active, gaps, superseded := resolveContextDecisionsWithOrder(history, inputOrders)
		resp.ActiveDecisions = active
		resp.UnverifiedGaps = gaps
		resp.History = history
		resp.SupersededIDs = superseded
		return nil
	})
	return resp, err
}

// FilterContextDecisionsAfterResetFloor removes pre-reset decisions anchored strictly at or before
// the task's effective reset floor (delta_floor_attempt_no / delta_floor_event_seq / minAttemptNo).
func (s *Store) FilterContextDecisionsAfterResetFloor(
	ctx context.Context,
	taskID string,
	decisions []protocol.ContextDecision,
	minAttemptNo int,
) []protocol.ContextDecision {
	if len(decisions) == 0 {
		return decisions
	}
	var effAttemptFloor int
	var effEventFloor int64
	var inputOrders map[string]decisionInputOrder
	_ = s.WithReadTx(ctx, func(tx *sql.Tx) error {
		effAttemptFloor, effEventFloor = loadTaskEffectiveResetFloorTx(ctx, tx, taskID, minAttemptNo)
		if effAttemptFloor > 0 || effEventFloor > 0 {
			inputOrders, _ = loadTaskDecisionInputOrdersTx(ctx, tx, taskID)
		}
		return nil
	})
	return filterDecisionSliceAfterResetFloor(decisions, effAttemptFloor, effEventFloor, inputOrders)
}

// --- Native Compaction Observation Telemetry ---

// UsageSample represents one ordered acp.usage observation from an active Outbox batch.
type UsageSample struct {
	Used int64
	Size int64
}

// CompactDetection records a detected sharp context drop caused by native adapter compaction.
type CompactDetection struct {
	Before int64
	After  int64
	Size   int64
}

// RecordTaskUsageSamplesForContinuity tracks peak_used_tokens and flags degraded_by_native_compact
// on sharp (>35% AND >40,000 token) drops, emitting an explicit acp.compact_detected telemetry event
// WITHOUT triggering any automatic cold-seal or session reset.
func (s *Store) RecordTaskUsageSamplesForContinuity(
	ctx context.Context,
	taskID string,
	attemptID string,
	samples []UsageSample,
) (bool, []protocol.EventRecord, error) {
	filtered := make([]UsageSample, 0, len(samples))
	for _, sm := range samples {
		if sm.Used > 0 {
			filtered = append(filtered, sm)
		}
	}
	if len(filtered) == 0 {
		return false, nil, nil
	}
	var degradedNow bool
	var emitted []protocol.EventRecord
	now := time.Now().UnixMilli()

	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		var projectID string
		if err := tx.QueryRowContext(ctx, `SELECT project_id FROM tasks WHERE task_id = ?`, taskID).Scan(&projectID); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return err
		}
		st, err := loadTaskRolloverStateTx(ctx, tx, taskID)
		if err != nil {
			return err
		}
		// Track peak acp.usage per runtime instance (runtime_epoch + wb_session_id + provider_session_id)
		// so switching to a fresh session/adapter never false-triggers degraded_by_native_compact.
		cont, _ := loadTaskContinuityStateTx(ctx, tx, taskID)
		var wbSessID, provSessID sql.NullString
		if strings.TrimSpace(attemptID) != "" {
			_ = tx.QueryRowContext(ctx, `
				SELECT a.wb_session_id, s.provider_session_id
				FROM attempts a
				LEFT JOIN agent_sessions s ON s.wb_session_id = a.wb_session_id
				WHERE a.attempt_id = ?
			`, strings.TrimSpace(attemptID)).Scan(&wbSessID, &provSessID)
		}
		curEpoch := cont.RuntimeEpoch
		if curEpoch <= 0 {
			curEpoch = 1
		}
		curWB := strings.TrimSpace(wbSessID.String)
		curProv := strings.TrimSpace(provSessID.String)
		curSessionKey := fmt.Sprintf("e%d:%s:%s", curEpoch, curWB, curProv)
		baseSessionPrefix := fmt.Sprintf("e%d:%s:", curEpoch, curWB)

		sameRuntimeInstance := func(prevKey, nextKey, nextBasePrefix string) bool {
			if prevKey == "" || prevKey == nextKey {
				return true
			}
			// Allow empty provider_session_id -> bound provider_session_id transition on the SAME (epoch, wb_session_id).
			if prevKey == nextBasePrefix || nextKey == nextBasePrefix {
				return strings.HasPrefix(prevKey, nextBasePrefix)
			}
			return false
		}

		changed := false
		if !sameRuntimeInstance(st.PeakUsageSessionKey, curSessionKey, baseSessionPrefix) {
			st.PeakUsedTokens = 0
			st.PeakUsageSessionKey = curSessionKey
			changed = true
		} else if st.PeakUsageSessionKey == "" || (st.PeakUsageSessionKey == baseSessionPrefix && curProv != "") {
			st.PeakUsageSessionKey = curSessionKey
			changed = true
		}
		for _, sm := range filtered {
			used := sm.Used
			if st.PeakUsedTokens > 0 && used < st.PeakUsedTokens {
				drop := st.PeakUsedTokens - used
				dropRatio := float64(drop) / float64(st.PeakUsedTokens)
				if dropRatio > 0.35 && drop > 40_000 {
					before := st.PeakUsedTokens
					if !st.DegradedByNativeCompact {
						degradedNow = true
					}
					st.DegradedByNativeCompact = true
					st.PeakUsedTokens = used
					changed = true

					payload := map[string]any{
						"before":     before,
						"after":      used,
						"source":     "usage_drop",
						"confidence": "inferred",
						"observedAt": now,
					}
					if sm.Size > 0 {
						payload["size"] = sm.Size
					}
					ev, evErr := insertEventTx(ctx, tx, eventInsert{
						StreamID:   "task:" + taskID,
						ProjectID:  projectID,
						TaskID:     taskID,
						AttemptID:  strings.TrimSpace(attemptID),
						ActorKind:  protocol.ActorSystem,
						ActorID:    "continuity",
						Kind:       protocol.EventACPCompactDetected,
						Visibility: protocol.VisibilityAudit,
						Payload:    payload,
						CreatedAt:  now,
					})
					if evErr != nil {
						return evErr
					}
					emitted = append(emitted, ev)
				}
			} else if used > st.PeakUsedTokens {
				st.PeakUsedTokens = used
				changed = true
			}
		}
		if !changed {
			return nil
		}
		return saveTaskRolloverStateTx(ctx, tx, st, now)
	})
	return degradedNow, emitted, err
}

// --- Read-Only Live Authoritative Working Set Projection ---

// WorkingSetChildItem summarizes a child task for Section 4 (Live Working Set).
type WorkingSetChildItem struct {
	TaskID           string
	Title            string
	Role             string
	State            protocol.TaskState
	LatestDeliveryID string
}

// WorkingSetReviewGate summarizes an active/recent review gate.
type WorkingSetReviewGate struct {
	WorkerTaskID   string
	ReviewerTaskID string
	State          string
	CurrentRound   int
	MaxRounds      int
}

// WorkingSetWakeupEdge summarizes a DAG dependency / delegation edge.
type WorkingSetWakeupEdge struct {
	EdgeID     string
	FromTaskID string
	ToTaskID   string
	Kind       string
	State      string
}

// WorkingSetWakeGate summarizes an armed or triggered multi-condition wake gate.
type WorkingSetWakeGate struct {
	GateID         string
	Title          string
	State          string
	RequiredCount  int
	SatisfiedCount int
}

// WorkingSetApproval summarizes a pending approval.
type WorkingSetApproval struct {
	ApprovalID string
	TaskID     string
	ActionName string
	State      protocol.ApprovalState
}

// WorkingSetWorktree captures verified SQLite location/worktree/delivery state.
type WorkingSetWorktree struct {
	WorktreePath string
	Branch       string
	HeadSHA      string
	Dirty        bool
	Ahead        int
	Behind       int
	DirtyFiles   []string
	CheckedAt    int64
}

// WorkingSetOutcome summarizes a recent verified delivery or assistant conclusion.
type WorkingSetOutcome struct {
	AttemptID    string
	AttemptNo    int
	Adapter      protocol.Adapter
	State        protocol.AttemptState
	DeliveryID   string
	HeadSHA      string
	FilesChanged int
	Insertions   int
	Deletions    int
	Summary      string
	ReplyExcerpt string
}

// WorkingSetSnapshot is a strictly read-only SQLite snapshot for assembling the Working View.
type WorkingSetSnapshot struct {
	Task                   protocol.TaskSummary
	DeltaFloorAttemptNo    int
	DeltaFloorEventSeq     int64
	Continuity             protocol.TaskContinuityView
	RolloverState          TaskRolloverState
	Children               []WorkingSetChildItem
	ReviewGates            []WorkingSetReviewGate
	WakeupEdges            []WorkingSetWakeupEdge
	WakeGates              []WorkingSetWakeGate
	PendingApprovals       []WorkingSetApproval
	Worktree               WorkingSetWorktree
	RecentOutcomes         []WorkingSetOutcome
	Hebi8UnreadCount       int
	Hebi8OpenInboxCount    int
	Hebi8ActiveProjectList []string
	Hebi8RecentTasks       []protocol.TaskSummary
}

// LoadWorkingSetSnapshot builds a live authoritative Working Set strictly inside a read-only
// SQLite transaction (zero writes, zero cursor advancement!).
func (s *Store) LoadWorkingSetSnapshot(ctx context.Context, taskID string, excludeAttemptID string, minAttemptNo, maxAttemptNo int) (WorkingSetSnapshot, error) {
	var snap WorkingSetSnapshot
	excludeAttemptID = strings.TrimSpace(excludeAttemptID)

	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		task, err := loadTaskSummaryTx(ctx, tx, taskID)
		if err != nil {
			return err
		}
		snap.Task = task

		_ = tx.QueryRowContext(ctx, `SELECT COALESCE(delta_floor_attempt_no, 0), COALESCE(delta_floor_event_seq, 0) FROM tasks WHERE task_id = ?`, taskID).Scan(&snap.DeltaFloorAttemptNo, &snap.DeltaFloorEventSeq)
		if snap.DeltaFloorAttemptNo > minAttemptNo {
			minAttemptNo = snap.DeltaFloorAttemptNo
		}

		cont, err := loadTaskContinuityStateTx(ctx, tx, taskID)
		if err != nil {
			return err
		}
		snap.Continuity = cont

		ro, err := loadTaskRolloverStateTx(ctx, tx, taskID)
		if err != nil {
			return err
		}
		snap.RolloverState = ro

		// 1. Active / recent direct children (capped)
		cRows, err := tx.QueryContext(ctx, `
			SELECT task_id, title, COALESCE(delegated_role, ''), state, COALESCE(latest_delivery_id, '')
			FROM tasks
			WHERE parent_task_id = ? AND archived_at IS NULL
			ORDER BY updated_at DESC
			LIMIT 8
		`, taskID)
		if err == nil {
			for cRows.Next() {
				var it WorkingSetChildItem
				var stStr string
				if cRows.Scan(&it.TaskID, &it.Title, &it.Role, &stStr, &it.LatestDeliveryID) == nil {
					it.State = protocol.TaskState(stStr)
					snap.Children = append(snap.Children, it)
				}
			}
			cRows.Close()
		}

		// 2. Review gates involving this task
		rgRows, err := tx.QueryContext(ctx, `
			SELECT worker_task_id, reviewer_task_id, state, current_round, max_rounds
			FROM task_review_gates
			WHERE (worker_task_id = ? OR parent_task_id = ? OR reviewer_task_id = ?)
			  AND state IN ('active', 'in_review', 'revising', 'escalated')
			ORDER BY updated_at DESC
			LIMIT 6
		`, taskID, taskID, taskID)
		if err == nil {
			for rgRows.Next() {
				var rg WorkingSetReviewGate
				if rgRows.Scan(&rg.WorkerTaskID, &rg.ReviewerTaskID, &rg.State, &rg.CurrentRound, &rg.MaxRounds) == nil {
					snap.ReviewGates = append(snap.ReviewGates, rg)
				}
			}
			rgRows.Close()
		}

		// 3. Active/fired DAG wakeup edges involving this task
		edRows, err := tx.QueryContext(ctx, `
			SELECT edge_id, from_task_id, to_task_id, kind, state
			FROM wakeup_edges
			WHERE (from_task_id = ? OR to_task_id = ?)
			  AND state IN ('active', 'fired')
			ORDER BY created_at DESC
			LIMIT 6
		`, taskID, taskID)
		if err == nil {
			for edRows.Next() {
				var ed WorkingSetWakeupEdge
				if edRows.Scan(&ed.EdgeID, &ed.FromTaskID, &ed.ToTaskID, &ed.Kind, &ed.State) == nil {
					snap.WakeupEdges = append(snap.WakeupEdges, ed)
				}
			}
			edRows.Close()
		}

		// 4. Armed/triggered wake gates targeting this task (or global for Hebi8)
		targetMB := "task:" + taskID
		wgQuery := `
			SELECT gate_id, title, state, required_facts_json, satisfied_facts_json
			FROM wake_gates
			WHERE state IN ('armed', 'triggered') AND target_mailbox = ?
			ORDER BY updated_at DESC
			LIMIT 6
		`
		wgArgs := []any{targetMB}
		if task.ProjectID == protocol.PAProjectID {
			wgQuery = `
				SELECT gate_id, title, state, required_facts_json, satisfied_facts_json
				FROM wake_gates
				WHERE state IN ('armed', 'triggered')
				ORDER BY updated_at DESC
				LIMIT 6
			`
			wgArgs = nil
		}
		wgRows, err := tx.QueryContext(ctx, wgQuery, wgArgs...)
		if err == nil {
			for wgRows.Next() {
				var wg WorkingSetWakeGate
				var reqJSON, satJSON string
				if wgRows.Scan(&wg.GateID, &wg.Title, &wg.State, &reqJSON, &satJSON) == nil {
					var reqs []string
					var sats map[string]any
					_ = json.Unmarshal([]byte(reqJSON), &reqs)
					_ = json.Unmarshal([]byte(satJSON), &sats)
					wg.RequiredCount = len(reqs)
					wg.SatisfiedCount = len(sats)
					snap.WakeGates = append(snap.WakeGates, wg)
				}
			}
			wgRows.Close()
		}

		// 5. Pending approvals
		apQuery := `
			SELECT approval_id, task_id, action_name, state
			FROM approvals
			WHERE state IN ('pending', 'approved_pending_delivery', 'rejected_pending_delivery')
			  AND task_id = ?
			ORDER BY created_at DESC
			LIMIT 6
		`
		apArgs := []any{taskID}
		if task.ProjectID == protocol.PAProjectID {
			apQuery = `
				SELECT approval_id, task_id, action_name, state
				FROM approvals
				WHERE state IN ('pending', 'approved_pending_delivery', 'rejected_pending_delivery')
				ORDER BY created_at DESC
				LIMIT 6
			`
			apArgs = nil
		}
		apRows, err := tx.QueryContext(ctx, apQuery, apArgs...)
		if err == nil {
			for apRows.Next() {
				var ap WorkingSetApproval
				var stStr string
				if apRows.Scan(&ap.ApprovalID, &ap.TaskID, &ap.ActionName, &stStr) == nil {
					ap.State = protocol.ApprovalState(stStr)
					snap.PendingApprovals = append(snap.PendingApprovals, ap)
				}
			}
			apRows.Close()
		}

		// 6. Worktree / Location runtime state / Folder changes
		var locID, wtPath, baseSHA, folderChangesJSON sql.NullString
		_ = tx.QueryRowContext(ctx, `
			SELECT location_id, worktree_path, base_sha, folder_changes_json
			FROM attempts
			WHERE task_id = ? AND trigger_kind NOT IN ('rollover_seal', 'rollover_renew')
			  AND (? <= 0 OR attempt_no > ?)
			ORDER BY attempt_no DESC
			LIMIT 1
		`, taskID, minAttemptNo, minAttemptNo).Scan(&locID, &wtPath, &baseSHA, &folderChangesJSON)
		if wtPath.Valid {
			snap.Worktree.WorktreePath = strings.TrimSpace(wtPath.String)
		}
		if snap.Worktree.WorktreePath == "" {
			snap.Worktree.WorktreePath = lookupAnyTaskWorktreeDisplayTx(ctx, tx, taskID)
		}
		if baseSHA.Valid {
			snap.Worktree.HeadSHA = strings.TrimSpace(baseSHA.String)
		}
		// Prefer the task's latest delivery HEAD SHA for isolated worktrees before falling back
		// to the project location's shared repo runtime state.
		var latestDlvHead sql.NullString
		if snap.Task.LatestDeliveryID != "" {
			_ = tx.QueryRowContext(ctx, `
				SELECT d.head_sha
				FROM deliveries d
				JOIN attempts a ON a.attempt_id = d.attempt_id
				WHERE d.delivery_id = ? AND (? <= 0 OR a.attempt_no > ?)
			`, snap.Task.LatestDeliveryID, minAttemptNo, minAttemptNo).Scan(&latestDlvHead)
			if latestDlvHead.Valid && strings.TrimSpace(latestDlvHead.String) != "" {
				snap.Worktree.HeadSHA = strings.TrimSpace(latestDlvHead.String)
			}
		}
		if locID.Valid && strings.TrimSpace(locID.String) != "" {
			var branch, headSHA string
			var dirty, ahead, behind int
			var checkedAt int64
			if tx.QueryRowContext(ctx, `
				SELECT branch, head_sha, dirty, ahead, behind, checked_at
				FROM location_runtime_state
				WHERE location_id = ?
			`, strings.TrimSpace(locID.String)).Scan(&branch, &headSHA, &dirty, &ahead, &behind, &checkedAt) == nil {
				snap.Worktree.Branch = branch
				if snap.Worktree.HeadSHA == "" && headSHA != "" {
					snap.Worktree.HeadSHA = headSHA
				}
				if snap.Worktree.WorktreePath == "" {
					snap.Worktree.Dirty = dirty != 0
					snap.Worktree.Ahead = ahead
					snap.Worktree.Behind = behind
				}
				snap.Worktree.CheckedAt = checkedAt
			}
		}
		if folderChangesJSON.Valid && strings.TrimSpace(folderChangesJSON.String) != "" {
			var fc protocol.FolderChangesSummary
			if json.Unmarshal([]byte(folderChangesJSON.String), &fc) == nil && len(fc.Files) > 0 {
				snap.Worktree.Dirty = true
				for i, f := range fc.Files {
					if i >= 6 {
						break
					}
					snap.Worktree.DirtyFiles = append(snap.Worktree.DirtyFiles, f.Kind+":"+f.Path)
				}
			}
		}

		// 7. Recent verified outcomes (deliveries + last 3 terminal non-rollover attempts)
		oRows, err := tx.QueryContext(ctx, `
			SELECT a.attempt_id, a.attempt_no, a.adapter, a.state,
			       COALESCE(a.output_delivery_id, ''), COALESCE(d.head_sha, ''),
			       COALESCE(d.summary, ''), COALESCE(d.manifest_json, ''), COALESCE(a.error_detail, '')
			FROM attempts a
			LEFT JOIN deliveries d ON d.delivery_id = a.output_delivery_id
			WHERE a.task_id = ?
			  AND a.trigger_kind NOT IN ('rollover_seal', 'rollover_renew')
			  AND a.state IN ('succeeded', 'needs_verification', 'failed', 'expired', 'cancelled')
			  AND (? <= 0 OR a.attempt_no > ?)
			  AND (? <= 0 OR a.attempt_no <= ?)
			ORDER BY a.attempt_no DESC
			LIMIT 4
		`, taskID, minAttemptNo, minAttemptNo, maxAttemptNo, maxAttemptNo)
		if err == nil {
			for oRows.Next() {
				var o WorkingSetOutcome
				var adpStr, stStr, manifestJSON, errDetail string
				if oRows.Scan(&o.AttemptID, &o.AttemptNo, &adpStr, &stStr, &o.DeliveryID, &o.HeadSHA, &o.Summary, &manifestJSON, &errDetail) == nil {
					if excludeAttemptID != "" && o.AttemptID == excludeAttemptID {
						continue
					}
					if maxAttemptNo > 0 && o.AttemptNo > maxAttemptNo {
						continue
					}
					o.Adapter = protocol.Adapter(adpStr)
					o.State = protocol.AttemptState(stStr)
					if manifestJSON != "" {
						var man protocol.DeliveryManifest
						if json.Unmarshal([]byte(manifestJSON), &man) == nil {
							o.FilesChanged = man.FilesChanged
							o.Insertions = man.Insertions
							o.Deletions = man.Deletions
						}
					}
					if o.Summary == "" && errDetail != "" {
						o.Summary = errDetail
					}
					snap.RecentOutcomes = append(snap.RecentOutcomes, o)
				}
			}
			oRows.Close()
		}
		// Attach bounded reply excerpts for the 2 most recent outcomes, then reverse to chronological order.
		for i := 0; i < len(snap.RecentOutcomes) && i < 2; i++ {
			snap.RecentOutcomes[i].ReplyExcerpt = loadAttemptAssistantReplyTx(ctx, tx, snap.RecentOutcomes[i].AttemptID, 600)
		}
		for i, j := 0, len(snap.RecentOutcomes)-1; i < j; i, j = i+1, j-1 {
			snap.RecentOutcomes[i], snap.RecentOutcomes[j] = snap.RecentOutcomes[j], snap.RecentOutcomes[i]
		}
		if len(snap.RecentOutcomes) > 0 && snap.Worktree.HeadSHA == "" {
			for i := len(snap.RecentOutcomes) - 1; i >= 0; i-- {
				if snap.RecentOutcomes[i].HeadSHA != "" {
					snap.Worktree.HeadSHA = snap.RecentOutcomes[i].HeadSHA
					break
				}
			}
		}

		// 8. Hebi8 main task global read-only workspace summary (zero cursor advancement!)
		if task.ProjectID == protocol.PAProjectID {
			_ = tx.QueryRowContext(ctx, `
				SELECT COUNT(*)
				FROM human_participated_tasks h
				JOIN tasks t ON t.task_id = h.task_id
				WHERE h.active = 1 AND t.archived_at IS NULL AND t.project_id != ?
				  AND h.last_event_seq > h.hebi8_ack_seq
			`, protocol.PAProjectID).Scan(&snap.Hebi8UnreadCount)
			_ = tx.QueryRowContext(ctx, `
				SELECT COUNT(*) FROM inbox_items WHERE state = 'open'
			`).Scan(&snap.Hebi8OpenInboxCount)
			pRows, pErr := tx.QueryContext(ctx, `
				SELECT p.display_name, p.project_id,
				       COALESCE(SUM(CASE WHEN t.state IN ('queued','running','waiting_approval','in_review') THEN 1 ELSE 0 END), 0)
				FROM projects p
				LEFT JOIN tasks t ON t.project_id = p.project_id AND t.archived_at IS NULL
				WHERE p.archived = 0 AND p.project_id NOT IN ('_scratch', '_pa')
				GROUP BY p.project_id
				ORDER BY p.display_name ASC
				LIMIT 6
			`)
			if pErr == nil {
				for pRows.Next() {
					var name, pid string
					var activeCnt int
					if pRows.Scan(&name, &pid, &activeCnt) == nil {
						snap.Hebi8ActiveProjectList = append(snap.Hebi8ActiveProjectList, fmt.Sprintf("%s(id=%s,active=%d)", name, pid, activeCnt))
					}
				}
				pRows.Close()
			}
			tRows, tErr := tx.QueryContext(ctx, `
				SELECT task_id, project_id, title, state
				FROM tasks
				WHERE archived_at IS NULL AND project_id != ?
				ORDER BY updated_at DESC
				LIMIT 6
			`, protocol.PAProjectID)
			if tErr == nil {
				for tRows.Next() {
					var ts protocol.TaskSummary
					var stStr string
					if tRows.Scan(&ts.TaskID, &ts.ProjectID, &ts.Title, &stStr) == nil {
						ts.State = protocol.TaskState(stStr)
						snap.Hebi8RecentTasks = append(snap.Hebi8RecentTasks, ts)
					}
				}
				tRows.Close()
			}
		}

		return nil
	})
	return snap, err
}

// CollectHebi8WindowMetadata collects lightweight deterministic metadata (linked tasks/deliveries,
// verified human input IDs, and recorded decision IDs) for a Hebi8 fold window [minAttemptNo, maxAttemptNo].
func (s *Store) CollectHebi8WindowMetadata(ctx context.Context, taskID string, minAttemptNo, maxAttemptNo int) (
	linkedTaskIDs []string,
	linkedDeliveryIDs []string,
	humanInputIDs []string,
	decisionIDs []string,
) {
	_ = s.WithReadTx(ctx, func(tx *sql.Tx) error {
		seenTask := map[string]bool{taskID: true}
		seenDlv := map[string]bool{}
		seenInp := map[string]bool{}
		seenDec := map[string]bool{}

		// 1. Collect verified human input IDs for attempts in window
		rows, err := tx.QueryContext(ctx, `
			SELECT i.input_id, a.trigger_payload_json
			FROM attempts a
			LEFT JOIN task_context_inputs i ON i.attempt_id = a.attempt_id AND i.has_verified_human = 1
			WHERE a.task_id = ?
			  AND a.attempt_no >= ?
			  AND (? <= 0 OR a.attempt_no <= ?)
			ORDER BY a.attempt_no ASC
		`, taskID, minAttemptNo, maxAttemptNo, maxAttemptNo)
		if err == nil {
			for rows.Next() {
				var inpID sql.NullString
				var tpJSON string
				if rows.Scan(&inpID, &tpJSON) == nil {
					if inpID.Valid && strings.TrimSpace(inpID.String) != "" && !seenInp[inpID.String] {
						seenInp[inpID.String] = true
						humanInputIDs = append(humanInputIDs, inpID.String)
					}
					if tpJSON != "" {
						var tp map[string]any
						if json.Unmarshal([]byte(tpJSON), &tp) == nil {
							if refs, ok := tp["refTasks"].([]any); ok {
								for _, item := range refs {
									if m, ok := item.(map[string]any); ok {
										if tid, _ := m["taskId"].(string); tid != "" && !seenTask[tid] {
											seenTask[tid] = true
											linkedTaskIDs = append(linkedTaskIDs, tid)
										}
									}
								}
							}
						}
					}
				}
			}
			rows.Close()
		}

		// 2. Collect decision IDs recorded since the previous fold boundary (including decisions confirmed
		//    after the last turn finished right before invoking fold!).
		var afterSeq int64
		if minAttemptNo > 1 {
			_ = tx.QueryRowContext(ctx, `
				SELECT COALESCE(MAX(seq), 0)
				FROM events
				WHERE task_id = ? AND kind = ?
			`, taskID, string(protocol.EventHebi8Folded)).Scan(&afterSeq)
		}
		dRows, dErr := tx.QueryContext(ctx, `
			SELECT event_id FROM events
			WHERE task_id = ? AND kind = ? AND seq > ?
			ORDER BY seq ASC
		`, taskID, string(protocol.EventContextDecision), afterSeq)
		if dErr == nil {
			for dRows.Next() {
				var eid string
				if dRows.Scan(&eid) == nil && eid != "" && !seenDec[eid] {
					seenDec[eid] = true
					decisionIDs = append(decisionIDs, eid)
				}
			}
			dRows.Close()
		}

		// 3. Collect any deliveries created on this task in the attempt range
		dlvRows, dlvErr := tx.QueryContext(ctx, `
			SELECT d.delivery_id
			FROM deliveries d
			JOIN attempts a ON a.attempt_id = d.attempt_id
			WHERE a.task_id = ? AND a.attempt_no >= ? AND (? <= 0 OR a.attempt_no <= ?)
			ORDER BY d.created_at ASC
		`, taskID, minAttemptNo, maxAttemptNo, maxAttemptNo)
		if dlvErr == nil {
			for dlvRows.Next() {
				var did string
				if dlvRows.Scan(&did) == nil && did != "" && !seenDlv[did] {
					seenDlv[did] = true
					linkedDeliveryIDs = append(linkedDeliveryIDs, did)
				}
			}
			dlvRows.Close()
		}
		return nil
	})
	return linkedTaskIDs, linkedDeliveryIDs, humanInputIDs, decisionIDs
}
