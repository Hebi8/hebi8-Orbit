package hub

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

const (
	// GroupSharedContextMaxUnits caps the read-only <group_shared_context> block
	// projected onto every child session's SystemPromptAppend.
	GroupSharedContextMaxUnits = 800

	groupCtxMotivationCap = 260
	groupCtxBoundariesCap = 210
	groupCtxSliceCap      = 140
	groupCtxPinnedCap     = 290
)

var groupSharedContextCloseTagRe = regexp.MustCompile(`(?i)</group_shared_context>`)

func escapeGroupContextCloseTag(s string) string {
	if s == "" {
		return ""
	}
	return groupSharedContextCloseTagRe.ReplaceAllString(s, "&lt;/group_shared_context&gt;")
}

// buildGroupSharedContext builds a strictly read-only, deterministic
// <group_shared_context parent_task_id="...">...</group_shared_context> block capped at
// <= 800 context units (EstimateContextUnits) for any delegated child session.
//
// Sources:
//  1. Parent active context.goal (or cleaned parentTask.Goal) + newest verified trusted=true
//     human slices (respecting parent's DeltaFloorAttemptNo; zero machine receipts).
//  2. Parent confirmed_human ActiveDecisions (NEVER includes candidate_unverified).
//  3. Child's own ReviewGate AllowedFiles / ClosedDecisions (if attached to childTaskID).
//  4. Pinned Board Briefs & Verified Research Facts (board_messages WHERE pinned = 1).
func (s *Server) buildGroupSharedContext(ctx context.Context, parentTaskID, childTaskID string) string {
	parentTaskID = strings.TrimSpace(parentTaskID)
	childTaskID = strings.TrimSpace(childTaskID)
	if parentTaskID == "" || s == nil || s.store == nil {
		return ""
	}
	parentTask, err := s.store.GetTask(ctx, parentTaskID)
	if err != nil {
		return ""
	}
	effMinAttemptNo, _ := s.store.GetTaskDeltaFloorAttemptNo(ctx, parentTaskID)

	// 1. Parent active goal & newest verified trusted human slices.
	var activeGoalTitle string
	hasExplicitGoals := false
	if strings.TrimSpace(parentTask.ParentTaskID) == "" {
		if gv, explicit, gErr := s.store.GetTaskGoalTrailForWorkingView(ctx, parentTaskID, effMinAttemptNo > 0); gErr == nil {
			hasExplicitGoals = explicit
			if gv.ActiveGoalID != "" {
				for _, entry := range gv.GoalTrail {
					if entry.ID == gv.ActiveGoalID && entry.State == protocol.GoalStateActive && strings.TrimSpace(entry.Title) != "" {
						activeGoalTitle = strings.TrimSpace(entry.Title)
						break
					}
				}
			}
		}
	}
	humanSlices, _ := s.store.ListTaskVerifiedHumanSlices(ctx, parentTaskID, "", effMinAttemptNo, 0, 16)
	for i := range humanSlices {
		humanSlices[i].Text = escapeGroupContextCloseTag(humanSlices[i].Text)
	}

	// 2. Parent confirmed_human ActiveDecisions (never include candidate_unverified).
	var activeFocus *protocol.ContextDecision
	var activeBoundaries []protocol.ContextDecision
	if decResp, dErr := s.store.GetTaskContextDecisionsAfterResetFloor(ctx, parentTaskID, effMinAttemptNo); dErr == nil {
		for _, d := range decResp.ActiveDecisions {
			if d.Authority != protocol.AuthorityConfirmedHuman {
				continue
			}
			d.Effect.Summary = escapeGroupContextCloseTag(d.Effect.Summary)
			d.Effect.Requirement = escapeGroupContextCloseTag(d.Effect.Requirement)
			d.Effect.Why = escapeGroupContextCloseTag(d.Effect.Why)
			if d.Quote != nil {
				qCopy := *d.Quote
				qCopy.Excerpt = escapeGroupContextCloseTag(qCopy.Excerpt)
				d.Quote = &qCopy
			}
			if d.Change == protocol.DecisionSetFocus {
				cp := d
				activeFocus = &cp
			} else {
				activeBoundaries = append(activeBoundaries, d)
			}
		}
	}

	// 3. Worker's own ReviewGate AllowedFiles / ClosedDecisions (so Round 1 Worker sees its slice bounds immediately).
	var sliceAllowed, sliceClosed []string
	if childTaskID != "" {
		if rg, found, rErr := s.store.GetReviewGateByWorker(ctx, childTaskID); rErr == nil && found {
			for _, af := range rg.AllowedFiles {
				if v := escapeGroupContextCloseTag(strings.TrimSpace(af)); v != "" {
					sliceAllowed = append(sliceAllowed, v)
				}
			}
			for _, cd := range rg.ClosedDecisions {
				if v := escapeGroupContextCloseTag(strings.TrimSpace(cd)); v != "" {
					sliceClosed = append(sliceClosed, v)
				}
			}
		}
	}

	// 4. Pinned Group Brief & Verified Research Facts.
	pinnedMsgs, _ := s.store.ListPinnedBoardMessages(ctx, parentTaskID, 8)
	for i := range pinnedMsgs {
		pinnedMsgs[i].AuthorName = escapeGroupContextCloseTag(pinnedMsgs[i].AuthorName)
		pinnedMsgs[i].Body = escapeGroupContextCloseTag(pinnedMsgs[i].Body)
	}

	openTag := fmt.Sprintf("<group_shared_context parent_task_id=%q>\n", parentTaskID)
	closeTag := "\n</group_shared_context>"
	totalAvail := GroupSharedContextMaxUnits - EstimateContextUnits(openTag) - EstimateContextUnits(closeTag) - 2
	if totalAvail < 60 {
		return ""
	}

	// Reserve compact budget for Assigned Slice Bounds first when present so Round 1 Worker
	// always receives its AllowedFiles and ClosedDecisions cleanly within <= 800 units.
	secSlice := buildGroupCtxSliceBoundsSection(sliceAllowed, sliceClosed, groupCtxSliceCap)
	sliceUsed := 0
	if secSlice != "" {
		sliceUsed = EstimateContextUnits(secSlice) + 2
	}
	remForShared := totalAvail - sliceUsed
	if remForShared < 60 {
		remForShared = 60
	}

	// Compute base caps; redistribute unused budget when a section has no data,
	// while keeping total shared sections within remForShared.
	motCap := groupCtxMotivationCap
	bndCap := groupCtxBoundariesCap
	pinCap := groupCtxPinnedCap

	hasBoundaries := len(activeBoundaries) > 0
	hasPinned := len(pinnedMsgs) > 0
	if !hasBoundaries && hasPinned {
		motCap = 280
		pinCap = remForShared - motCap - 4
		if pinCap > 420 {
			pinCap = 420
		}
	} else if !hasPinned && hasBoundaries {
		motCap = 280
		bndCap = 240
	} else if !hasBoundaries && !hasPinned {
		motCap = 280
	} else if motCap+bndCap+pinCap+6 > remForShared {
		// Scale shared caps down cleanly when slice bounds are also present.
		pinCap = max(140, remForShared-motCap-bndCap-6)
		if motCap+bndCap+pinCap+6 > remForShared {
			motCap = max(140, (remForShared*36)/100)
			bndCap = max(120, (remForShared*28)/100)
			pinCap = max(120, remForShared-motCap-bndCap-6)
		}
	}

	sec1 := buildGroupCtxMotivationSection(parentTask, escapeGroupContextCloseTag(activeGoalTitle), hasExplicitGoals, activeFocus, humanSlices, effMinAttemptNo, motCap)
	sec2 := buildGroupCtxBoundariesSection(activeBoundaries, parentTaskID, bndCap)
	sec3 := buildGroupCtxPinnedSection(pinnedMsgs, pinCap)

	sections := make([]string, 0, 4)
	if sec1 != "" {
		sections = append(sections, sec1)
	}
	if sec2 != "" {
		sections = append(sections, sec2)
	}
	if secSlice != "" {
		sections = append(sections, secSlice)
	}
	if sec3 != "" {
		sections = append(sections, sec3)
	}
	if len(sections) == 0 {
		return ""
	}

	inner := escapeGroupContextCloseTag(strings.Join(sections, "\n\n"))
	if EstimateContextUnits(inner) > totalAvail {
		inner = escapeGroupContextCloseTag(trimGroupContextInner(sections, totalAvail))
	}
	rendered := openTag + strings.TrimSpace(inner) + closeTag
	for EstimateContextUnits(rendered) > GroupSharedContextMaxUnits && totalAvail > 32 {
		totalAvail -= 8
		inner = escapeGroupContextCloseTag(keepHeadUnits(strings.TrimSpace(inner), totalAvail))
		rendered = openTag + strings.TrimSpace(inner) + closeTag
	}
	return rendered
}

func buildGroupCtxSliceBoundsSection(allowedFiles, closedDecisions []string, capUnits int) string {
	if len(allowedFiles) == 0 && len(closedDecisions) == 0 {
		return ""
	}
	const header = "### Assigned Slice Bounds"
	avail := capUnits - EstimateContextUnits(header+"\n") - 2
	if avail < 24 {
		return ""
	}
	var lines []string
	if len(allowedFiles) > 0 {
		quoted := make([]string, 0, len(allowedFiles))
		for _, af := range allowedFiles {
			quoted = append(quoted, "`"+af+"`")
		}
		lines = append(lines, "- Allowed files: "+strings.Join(quoted, ", "))
	}
	if len(closedDecisions) > 0 {
		lines = append(lines, "- Closed decisions: "+strings.Join(closedDecisions, "; "))
	}
	body := strings.Join(lines, "\n")
	if EstimateContextUnits(body) > avail {
		body = trimHumanTurnSafely("", body, avail)
	}
	if strings.TrimSpace(body) == "" {
		return ""
	}
	return header + "\n" + body
}

func sanitizeGroupGoalText(raw string) string {
	goal := strings.TrimSpace(raw)
	if goal == "" {
		return ""
	}
	parts, hasHuman := store.SplitContextInputParts("goal", goal, protocol.InputProvenanceHumanDirect, protocol.ActorHuman)
	if !hasHuman {
		// Pure machine envelope/receipt/wake prefix (no trusted human content) — never leak into motivation.
		return ""
	}
	var clean []string
	for _, pt := range parts {
		if pt.Trusted && pt.Kind == protocol.InputPartHuman && strings.TrimSpace(pt.Text) != "" {
			clean = append(clean, strings.TrimSpace(pt.Text))
		}
	}
	return escapeGroupContextCloseTag(strings.Join(clean, " "))
}

func buildGroupCtxMotivationSection(
	parentTask protocol.TaskSummary,
	activeGoalTitle string,
	hasExplicitGoals bool,
	activeFocus *protocol.ContextDecision,
	humanSlices []store.VerifiedHumanSlice,
	effMinAttemptNo int,
	capUnits int,
) string {
	const header = "### Parent Motivation & Human Verbatim"
	avail := capUnits - EstimateContextUnits(header+"\n") - 2
	if avail < 24 {
		return ""
	}

	var prefixLines []string
	if cleanActive := sanitizeGroupGoalText(activeGoalTitle); cleanActive != "" {
		prefixLines = append(prefixLines, "- Active goal: "+trimHumanTurnSafely("", collapseOneLine(cleanActive), 90))
	} else if !hasExplicitGoals && effMinAttemptNo == 0 {
		if cleanGoal := sanitizeGroupGoalText(parentTask.Goal); cleanGoal != "" {
			prefixLines = append(prefixLines, "- Parent goal: "+trimHumanTurnSafely("", collapseOneLine(cleanGoal), 90))
		}
	}
	if activeFocus != nil {
		summary := strings.TrimSpace(activeFocus.Effect.Summary)
		if summary == "" {
			summary = strings.TrimSpace(activeFocus.Effect.Requirement)
		}
		if summary != "" {
			line := fmt.Sprintf("- Confirmed focus [%s]: %s", activeFocus.RuleID, collapseOneLine(summary))
			if strings.TrimSpace(activeFocus.Effect.Why) != "" {
				line += " — Why: " + collapseOneLine(activeFocus.Effect.Why)
			}
			prefixLines = append(prefixLines, trimHumanTurnSafely("", line, 90))
		}
	}

	var bodyParts []string
	used := 0
	if len(prefixLines) > 0 {
		head := strings.Join(prefixLines, "\n")
		if EstimateContextUnits(head) > avail {
			head = trimHumanTurnSafely("", head, avail)
		}
		bodyParts = append(bodyParts, head)
		used = EstimateContextUnits(head)
	}

	if len(humanSlices) > 0 {
		rem := avail - used - 2
		if rem >= 30 {
			packed := PackHumanVerbatimSlot(humanSlices, rem)
			if packed != "" && packed != "(no verified human turns yet)" {
				bodyParts = append(bodyParts, packed)
			}
		}
	}
	if len(bodyParts) == 0 {
		return ""
	}
	return header + "\n" + strings.Join(bodyParts, "\n")
}

func buildGroupCtxBoundariesSection(activeBoundaries []protocol.ContextDecision, parentTaskID string, capUnits int) string {
	if len(activeBoundaries) == 0 {
		return ""
	}
	const header = "### Confirmed Active Boundaries"
	avail := capUnits - EstimateContextUnits(header+"\n") - 2
	if avail < 24 {
		return ""
	}
	body := buildWorkingViewSec2Boundaries(activeBoundaries, avail, parentTaskID)
	if body == "" || body == "(none recorded)" {
		return ""
	}
	return header + "\n" + body
}

func buildGroupCtxPinnedSection(pinnedMsgs []protocol.BoardMessage, capUnits int) string {
	if len(pinnedMsgs) == 0 {
		return ""
	}
	const header = "### Pinned Group Brief & Verified Research Facts"
	avail := capUnits - EstimateContextUnits(header+"\n") - 2
	if avail < 24 {
		return ""
	}

	type packedPin struct {
		line  string
		units int
	}
	// Pack newest-first so latest verified facts and updated briefs always fit;
	// render chronologically (seq ASC).
	var chosenRev []packedPin
	used := 0
	for i := len(pinnedMsgs) - 1; i >= 0; i-- {
		m := pinnedMsgs[i]
		body := strings.TrimSpace(m.Body)
		if body == "" {
			continue
		}
		author := strings.TrimSpace(m.AuthorName)
		if author == "" {
			author = "board"
		}
		prefix := fmt.Sprintf("- [#%d %s] ", m.Seq, author)
		fullLine := prefix + body
		u := EstimateContextUnits(fullLine)
		sep := 0
		if len(chosenRev) > 0 {
			sep = 1
		}
		if used+sep+u <= avail {
			chosenRev = append(chosenRev, packedPin{line: fullLine, units: u})
			used += sep + u
			continue
		}
		if len(chosenRev) == 0 {
			textBudget := avail - EstimateContextUnits(prefix) - 1
			if textBudget < 20 {
				textBudget = 20
			}
			trimmed := trimHumanTurnSafely("", body, textBudget)
			if trimmed != "" {
				ln := prefix + trimmed
				chosenRev = append(chosenRev, packedPin{line: ln, units: EstimateContextUnits(ln)})
			}
			break
		}
		rem := avail - used - sep - EstimateContextUnits(prefix) - 1
		if rem >= 50 {
			trimmed := trimHumanTurnSafely("", body, rem)
			if trimmed != "" {
				ln := prefix + trimmed
				if used+sep+EstimateContextUnits(ln) <= avail {
					chosenRev = append(chosenRev, packedPin{line: ln, units: EstimateContextUnits(ln)})
				}
			}
		}
		break
	}
	if len(chosenRev) == 0 {
		return ""
	}
	lines := make([]string, 0, len(chosenRev))
	for i := len(chosenRev) - 1; i >= 0; i-- {
		lines = append(lines, chosenRev[i].line)
	}
	return header + "\n" + strings.Join(lines, "\n")
}

func trimGroupContextInner(sections []string, maxUnits int) string {
	joined := strings.Join(sections, "\n\n")
	if EstimateContextUnits(joined) <= maxUnits {
		return joined
	}
	// Trim from last section backwards so motivation, confirmed boundaries, and slice bounds stay intact.
	out := append([]string(nil), sections...)
	for i := len(out) - 1; i >= 0 && EstimateContextUnits(strings.Join(out, "\n\n")) > maxUnits; i-- {
		excess := EstimateContextUnits(strings.Join(out, "\n\n")) - maxUnits
		cur := EstimateContextUnits(out[i])
		target := cur - excess - 2
		if target < 32 {
			target = 32
		}
		out[i] = keepHeadUnits(out[i], target)
	}
	joined = strings.Join(out, "\n\n")
	if EstimateContextUnits(joined) > maxUnits {
		joined = keepHeadUnits(joined, maxUnits)
	}
	return joined
}

// buildDelegatedRoleGuidance returns concise role-perspective guidance appended under
// Delegated Child Context for researcher, worker, reviewer, and arbiter child sessions.
func buildDelegatedRoleGuidance(delegatedRole string) string {
	switch strings.ToLower(strings.TrimSpace(delegatedRole)) {
	case "researcher":
		return "- Role Perspective (Researcher · Read-Only): Run minimal real-machine verification probes for uncertain physical boundaries, distinguish verified facts from hypotheses, avoid mutating repository files unless explicitly tasked, and pin confirmed findings to the shared Board (`orbit_board_post(..., pinned=true)`)."
	case "worker":
		return "- Role Perspective (Worker · Contract-Anchored): Anchor strictly to `<group_shared_context>`, `AllowedFiles`, and `ClosedDecisions`. Fix real reproducible defects cleanly within scope; NEVER bloat code or add unauthorized compatibility shims/state machines merely to appease an out-of-scope review demand — during a review revision round, emit `<review_dispute>...</review_dispute>` if a blocking demand contradicts the Group Charter or `ClosedDecisions`."
	case "reviewer":
		return "- Role Perspective (Reviewer · Read-Only & Net-Simplification): Anchor strictly to `<group_shared_context>`, `ClosedDecisions`, and the single-user workbench premise. Treat `ClosedDecisions` as immutable non-goals, prioritize real runtime/physical path defects, boundary violations, and reproducible concurrency/data bugs over synthetic mock permutations, and recommend deleting redundant abstractions instead of piling defensive wrappers onto over-engineered code."
	case "arbiter":
		return "- Role Perspective (Arbiter · 1-Shot Independent Read-Only Adjudication): You run strictly once without modifying repository files. Evaluate the objective diff anatomy, `<group_shared_context>`, `ClosedDecisions`, Reviewer critique, and Worker dispute without sunk-cost bias, and output one decisive `<arbiter_verdict ruling=\"uphold_worker|uphold_reviewer|split\">...</arbiter_verdict>` for the Main Thread's Final Check."
	default:
		return ""
	}
}
