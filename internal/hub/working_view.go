package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

// Unified Compact Fresh-Instance Working View budgets in standardized context units
// (1 unit = ceil(UTF-8 bytes / 3)).
const (
	WorkingViewMaxTotalUnits        = 5000
	WorkingViewMaxTaskSubtotalUnits = 3200

	WorkingViewSec1FocusCap       = 300
	WorkingViewSec2BoundariesCap  = 500
	WorkingViewSec3VerbatimCap    = 700
	WorkingViewSec4WorkingSetCap  = 750
	WorkingViewSec5OutcomesCap    = 550
	WorkingViewSec6EntrypointsCap = 400

	WorkingViewSpineInteractiveCap = 1800
	WorkingViewSpineWorkerCap      = 550

	h8sHotFetchTimeout = 12 * time.Millisecond
	h8sCacheTTL        = 30 * time.Second
	gitStatusTimeout   = 50 * time.Millisecond
)

// EstimateContextUnits returns the standardized context unit metric: ceil(UTF-8 bytes / 3).
func EstimateContextUnits(s string) int {
	if len(s) == 0 {
		return 0
	}
	return (len(s) + 2) / 3
}

// WorkingViewRequest configures one unified compact fresh-instance Working View assembly.
type WorkingViewRequest struct {
	TaskID               string
	TargetAdapter        protocol.Adapter
	Purpose              string // "hebi8_fold" | "session_renew" | "session_fallback" | "cross_adapter_handover" | "inspect"
	ExcludeAttemptID     string
	MinAttemptNo         int
	MaxAttemptNo         int
	ExistingPromptText   string
	UserHint             string
	RolloverCard         *store.SessionRolloverStateCard
	RolloverSpine        []store.SessionRolloverSpineItem
	Hebi8Nodes           []protocol.Hebi8LineNode
	Hebi8Summaries       map[string]string
	Hebi8Pins            []string
	CrossAdapterTurns    []store.CrossAdapterDeltaTurn
	Now                  time.Time
	DisableLocalGitProbe bool
}

// AssembleWorkingView builds the single unified compact fresh-instance Working View (<= 5,000 units:
// <= 3,200 task subtotal + optional <= 1,800 / <= 550 h8s Subject Snapshot) shared across Hebi8
// Fold-Rollover, Interactive Session :renew, and Cross-Adapter/Model Handover.
//
// Invariants:
//   - Strictly read-only (never advances Bus, Hebi8 inbox, or SQLite cursors).
//   - Section 3 (Pure Human Verbatim Slot) contains ONLY verified human slices with [inputId],
//     0 machine receipts, packed newest-to-oldest, rendered chronologically, with polarity-safe trimming.
//   - Section 2 projects ONLY net-active confirmed_human decisions (superseded rules removed);
//     unverified model candidates surface exclusively as explicit Evidence Gaps in Section 5.
//   - Optional h8s Subject Snapshot skips injection if target adapter already injects <spine_context>
//     via native SessionStart hook or if ExistingPromptText already contains <spine_context>,
//     and fails open in < 15ms when absent.
func (s *Server) AssembleWorkingView(ctx context.Context, req WorkingViewRequest) (protocol.WorkingViewResponse, error) {
	var resp protocol.WorkingViewResponse
	now := req.Now
	if now.IsZero() {
		now = time.Now()
	}

	snap, err := s.store.LoadWorkingSetSnapshot(ctx, req.TaskID, req.ExcludeAttemptID, req.MinAttemptNo, req.MaxAttemptNo)
	if err != nil {
		return resp, err
	}
	decResp, err := s.store.GetTaskContextDecisions(ctx, req.TaskID)
	if err != nil {
		return resp, err
	}
	humanSlices, err := s.store.ListTaskVerifiedHumanSlices(ctx, req.TaskID, req.ExcludeAttemptID, req.MinAttemptNo, req.MaxAttemptNo, 64)
	if err != nil {
		return resp, err
	}

	targetAdapter := req.TargetAdapter
	if targetAdapter == "" {
		targetAdapter = snap.Task.PreferredAdapter
	}

	// Enrich worktree state optionally via fast local git status (strictly read-only, 50ms timeout).
	if !req.DisableLocalGitProbe && snap.Worktree.WorktreePath != "" {
		if info, statErr := os.Stat(snap.Worktree.WorktreePath); statErr == nil && info.IsDir() {
			if branch, dirtyFiles, ok := probeLocalGitStatusFast(ctx, snap.Worktree.WorktreePath); ok {
				if branch != "" {
					snap.Worktree.Branch = branch
				}
				if len(dirtyFiles) > 0 {
					snap.Worktree.Dirty = true
					snap.Worktree.DirtyFiles = dirtyFiles
				}
			}
		}
	}

	// Strictly read-only Bus peek (NEVER advances Bus cursors!).
	busSummary := s.peekTaskBusReadOnly(ctx, req.TaskID)

	// Separate active set_focus from active boundary/preserve/restrict/replace rules.
	var activeFocus *protocol.ContextDecision
	var activeBoundaries []protocol.ContextDecision
	for i := range decResp.ActiveDecisions {
		d := decResp.ActiveDecisions[i]
		if d.Change == protocol.DecisionSetFocus {
			cp := d
			activeFocus = &cp
		} else {
			activeBoundaries = append(activeBoundaries, d)
		}
	}

	// Build each of the 6 sections within its strict unit budget.
	sec1Body := buildWorkingViewSec1Focus(snap, activeFocus, req.RolloverCard, req.UserHint, req.MinAttemptNo)
	sec1 := formatCappedSection("## 1. Current Focus & Immediate Why", sec1Body, WorkingViewSec1FocusCap)

	sec2Body := buildWorkingViewSec2Boundaries(activeBoundaries, req.RolloverCard)
	sec2 := formatCappedSection("## 2. Confirmed Active Boundaries & Overrides", sec2Body, WorkingViewSec2BoundariesCap)

	sec3Body := PackHumanVerbatimSlot(humanSlices, WorkingViewSec3VerbatimCap-EstimateContextUnits("## 3. Pure Human Verbatim\n"))
	sec3 := formatCappedSection("## 3. Pure Human Verbatim", sec3Body, WorkingViewSec3VerbatimCap)

	sec4Body := buildWorkingViewSec4WorkingSet(snap, busSummary)
	sec4 := formatCappedSection("## 4. Live Working Set", sec4Body, WorkingViewSec4WorkingSetCap)

	sec5Body := buildWorkingViewSec5OutcomesAndGaps(snap, decResp.UnverifiedGaps, req)
	sec5 := formatCappedSection("## 5. Recent Outcomes & Evidence Gaps", sec5Body, WorkingViewSec5OutcomesCap)

	sec6Body := buildWorkingViewSec6Entrypoints(snap, now)
	sec6 := formatCappedSection("## 6. Entrypoints & Conditions", sec6Body, WorkingViewSec6EntrypointsCap)

	sections := []*string{&sec1, &sec2, &sec3, &sec4, &sec5, &sec6}
	sectionNames := []string{
		"focus_and_why",
		"confirmed_boundaries",
		"pure_human_verbatim",
		"live_working_set",
		"outcomes_and_gaps",
		"entrypoints_and_conditions",
	}
	sectionCaps := []int{
		WorkingViewSec1FocusCap,
		WorkingViewSec2BoundariesCap,
		WorkingViewSec3VerbatimCap,
		WorkingViewSec4WorkingSetCap,
		WorkingViewSec5OutcomesCap,
		WorkingViewSec6EntrypointsCap,
	}

	joinTaskSections := func() string {
		var parts []string
		for _, sp := range sections {
			if t := strings.TrimSpace(*sp); t != "" {
				parts = append(parts, t)
			}
		}
		return strings.Join(parts, "\n\n")
	}

	taskText := joinTaskSections()
	// Enforce hard task subtotal cap (<= 3,200 units) by trimming lowest-priority sections first:
	// Sec6 -> Sec4 -> Sec5 -> Sec2 -> Sec1 -> Sec3 (human verbatim protected last!).
	if EstimateContextUnits(taskText) > WorkingViewMaxTaskSubtotalUnits {
		shrinkOrder := []int{5, 3, 4, 1, 0, 2}
		for _, idx := range shrinkOrder {
			excess := EstimateContextUnits(taskText) - WorkingViewMaxTaskSubtotalUnits
			if excess <= 0 {
				break
			}
			curUnits := EstimateContextUnits(*sections[idx])
			target := curUnits - excess - 2
			if target < 80 {
				target = 80
			}
			if idx == 5 && excess >= curUnits {
				*sections[idx] = ""
			} else {
				*sections[idx] = trimStringToUnits(*sections[idx], target, idx == 2)
			}
			taskText = joinTaskSections()
		}
	}
	if EstimateContextUnits(taskText) > WorkingViewMaxTaskSubtotalUnits {
		taskText = trimStringToUnits(taskText, WorkingViewMaxTaskSubtotalUnits, false)
	}
	taskUnits := EstimateContextUnits(taskText)

	// Optional h8s Subject Snapshot (<= 1,800 interactive/hebi8; <= 550 worker; skipped if native hook exists).
	spineCap := WorkingViewSpineInteractiveCap
	spineMode := "interactive"
	if snap.Continuity.Tier == protocol.ContinuityTierWorker {
		spineCap = WorkingViewSpineWorkerCap
		spineMode = "worker"
	}
	remainingGrandBudget := WorkingViewMaxTotalUnits - taskUnits - 4
	if remainingGrandBudget < spineCap {
		spineCap = remainingGrandBudget
	}

	spineXML, spineIncluded, spineSkipReason := s.resolveH8SSubjectSnapshot(
		ctx, targetAdapter, spineMode, snap.Worktree.WorktreePath, req.ExistingPromptText, spineCap,
	)
	spineUnits := EstimateContextUnits(spineXML)

	finalRendered := taskText
	if spineIncluded && strings.TrimSpace(spineXML) != "" {
		finalRendered = strings.TrimSpace(spineXML) + "\n\n" + taskText
	}
	if EstimateContextUnits(finalRendered) > WorkingViewMaxTotalUnits {
		// Re-trim spine first if separator pushed grand total by 1-2 units.
		allowedSpine := WorkingViewMaxTotalUnits - EstimateContextUnits(taskText) - 2
		if spineIncluded && allowedSpine > 40 {
			spineXML = trimSpineContextXML(spineXML, allowedSpine)
			spineUnits = EstimateContextUnits(spineXML)
			finalRendered = strings.TrimSpace(spineXML) + "\n\n" + taskText
		} else {
			spineIncluded = false
			spineUnits = 0
			spineSkipReason = "budget_exhausted"
			finalRendered = taskText
		}
	}

	metrics := make([]protocol.WorkingViewSectionMetric, 0, 7)
	for i, sp := range sections {
		metrics = append(metrics, protocol.WorkingViewSectionMetric{
			Name:   sectionNames[i],
			Units:  EstimateContextUnits(*sp),
			Budget: sectionCaps[i],
		})
	}
	metrics = append(metrics, protocol.WorkingViewSectionMetric{
		Name:   "h8s_subject_snapshot",
		Units:  spineUnits,
		Budget: spineCap,
	})

	resp = protocol.WorkingViewResponse{
		TaskID:               req.TaskID,
		Tier:                 snap.Continuity.Tier,
		TotalUnits:           EstimateContextUnits(finalRendered),
		TaskUnits:            taskUnits,
		SubjectUnits:         spineUnits,
		MaxUnits:             WorkingViewMaxTotalUnits,
		SubjectInjected:      spineIncluded,
		SubjectSkippedReason: spineSkipReason,
		Sections:             metrics,
		Rendered:             finalRendered,
	}
	return resp, nil
}

func buildWorkingViewSec1Focus(
	snap store.WorkingSetSnapshot,
	activeFocus *protocol.ContextDecision,
	card *store.SessionRolloverStateCard,
	userHint string,
	minAttemptNo int,
) string {
	var lines []string
	if activeFocus != nil {
		summary := strings.TrimSpace(activeFocus.Effect.Summary)
		if summary == "" {
			summary = strings.TrimSpace(activeFocus.Effect.Requirement)
		}
		if summary != "" {
			line := fmt.Sprintf("Focus [%s]: %s", activeFocus.RuleID, collapseOneLine(summary))
			if strings.TrimSpace(activeFocus.Effect.Why) != "" {
				line += " — Why: " + collapseOneLine(activeFocus.Effect.Why)
			}
			lines = append(lines, line)
		}
	}
	if card != nil && strings.TrimSpace(card.GoalAndPlan) != "" {
		lines = append(lines, "Plan: "+collapseOneLine(card.GoalAndPlan))
	}
	goal := strings.TrimSpace(snap.Task.Goal)
	// After a session reset (minAttemptNo > 0), omit pre-reset initial task goal so pre-reset history does not leak.
	if minAttemptNo > 0 {
		goal = ""
	}
	if goal != "" && snap.Continuity.OriginActorKind == protocol.ActorHuman {
		if parts, hasHuman := store.SplitContextInputParts("goal", goal, protocol.InputProvenanceHumanDirect, protocol.ActorHuman); hasHuman {
			var clean []string
			for _, pt := range parts {
				if pt.Trusted && pt.Kind == protocol.InputPartHuman && strings.TrimSpace(pt.Text) != "" {
					clean = append(clean, strings.TrimSpace(pt.Text))
				}
			}
			if len(clean) > 0 {
				goal = strings.Join(clean, " ")
			}
		}
	}
	title := strings.TrimSpace(snap.Task.Title)
	if goal != "" {
		if title != "" && title != goal && !strings.Contains(goal, title) {
			lines = append(lines, fmt.Sprintf("Task: %s — %s", collapseOneLine(title), collapseOneLine(goal)))
		} else {
			lines = append(lines, "Goal: "+collapseOneLine(goal))
		}
	} else if title != "" {
		lines = append(lines, "Task: "+collapseOneLine(title))
	}
	if strings.TrimSpace(userHint) != "" {
		lines = append(lines, "User focus hint: "+collapseOneLine(userHint))
	}
	if len(lines) == 0 {
		return "Continue the active task faithfully in the same workspace."
	}
	return strings.Join(lines, "\n")
}

func buildWorkingViewSec2Boundaries(
	activeBoundaries []protocol.ContextDecision,
	card *store.SessionRolloverStateCard,
) string {
	var lines []string
	seen := map[string]bool{}

	for _, d := range activeBoundaries {
		scopeParts := []string{d.RuleID}
		if d.Scope.Artifact != "" {
			scopeParts = append(scopeParts, "artifact="+d.Scope.Artifact)
		}
		if d.Scope.Condition != "" {
			scopeParts = append(scopeParts, "when="+d.Scope.Condition)
		}
		desc := strings.TrimSpace(d.Effect.Summary)
		if desc == "" {
			var pieces []string
			if d.Effect.Requirement != "" {
				pieces = append(pieces, d.Effect.Requirement)
			}
			if d.Effect.Action != "" {
				pieces = append(pieces, "action="+d.Effect.Action)
			}
			if d.Effect.Allowed != nil {
				if *d.Effect.Allowed {
					pieces = append(pieces, "allowed=true")
				} else {
					pieces = append(pieces, "allowed=false")
				}
			}
			desc = strings.Join(pieces, "; ")
		}
		if desc == "" {
			desc = string(d.Change)
		}
		line := fmt.Sprintf("- [%s · %s] %s", d.Change, strings.Join(scopeParts, " · "), collapseOneLine(desc))
		if d.Effect.Why != "" {
			line += " (why: " + collapseOneLine(d.Effect.Why) + ")"
		}
		if len(d.Replaces) > 0 {
			line += " [replaces=" + strings.Join(d.Replaces, ",") + "]"
		}
		if d.InputID != "" {
			line += fmt.Sprintf(" [ref=%s]", d.InputID)
		}
		k := strings.ToLower(line)
		if !seen[k] {
			seen[k] = true
			lines = append(lines, line)
		}
	}

	if card != nil {
		for _, inv := range card.LockedInvariants {
			inv = collapseOneLine(inv)
			if inv == "" {
				continue
			}
			k := strings.ToLower(inv)
			if seen[k] {
				continue
			}
			seen[k] = true
			lines = append(lines, "- [invariant] "+inv)
		}
	}

	if len(lines) == 0 {
		return "(none recorded)"
	}
	return strings.Join(lines, "\n")
}

// PackHumanVerbatimSlot packs verified human-only slices newest-to-oldest into budgetUnits,
// then renders them in chronological order with [inputId] tags and polarity-safe sentence trimming.
// Machine receipts, delegation receipts, bus envelopes, and child_result turns never enter this slot.
func PackHumanVerbatimSlot(slices []store.VerifiedHumanSlice, budgetUnits int) string {
	if len(slices) == 0 || budgetUnits <= 20 {
		return "(no verified human turns yet)"
	}

	type packedEntry struct {
		line  string
		units int
	}

	var chosenRev []packedEntry
	usedUnits := 0

	for i := len(slices) - 1; i >= 0; i-- {
		sl := slices[i]
		clean := strings.TrimSpace(sl.Text)
		if clean == "" {
			continue
		}
		prefix := fmt.Sprintf("- [%s] ", sl.InputID)
		fullLine := prefix + clean
		lineUnits := EstimateContextUnits(fullLine)
		sepUnits := 0
		if len(chosenRev) > 0 {
			sepUnits = 1
		}

		if usedUnits+sepUnits+lineUnits <= budgetUnits {
			chosenRev = append(chosenRev, packedEntry{line: fullLine, units: lineUnits})
			usedUnits += sepUnits + lineUnits
			continue
		}

		// If even the newest human slice exceeds the slot budget, trim it safely preserving polarity
		// and sentence boundaries so recent reversal/negation constraints are never lost.
		if len(chosenRev) == 0 {
			availForText := budgetUnits - EstimateContextUnits(prefix) - 1
			if availForText < 20 {
				availForText = 20
			}
			trimmed := trimPreservingPolarity(clean, availForText)
			if trimmed != "" {
				entryLine := prefix + trimmed
				chosenRev = append(chosenRev, packedEntry{line: entryLine, units: EstimateContextUnits(entryLine)})
			}
			break
		}

		// Older slice does not fit completely: only include a polarity-safe trimmed slice if
		// substantial room remains (>= 80 units); otherwise stop to avoid chopping older turns.
		remForText := budgetUnits - usedUnits - sepUnits - EstimateContextUnits(prefix) - 1
		if remForText >= 80 {
			trimmed := trimPreservingPolarity(clean, remForText)
			if trimmed != "" {
				entryLine := prefix + trimmed
				if usedUnits+sepUnits+EstimateContextUnits(entryLine) <= budgetUnits {
					chosenRev = append(chosenRev, packedEntry{line: entryLine, units: EstimateContextUnits(entryLine)})
				}
			}
		}
		break
	}

	if len(chosenRev) == 0 {
		return "(no verified human turns yet)"
	}

	// Render in chronological order (oldest -> newest).
	lines := make([]string, 0, len(chosenRev))
	for i := len(chosenRev) - 1; i >= 0; i-- {
		lines = append(lines, chosenRev[i].line)
	}
	return strings.Join(lines, "\n")
}

type busReadOnlySummary struct {
	UnreadCount int
	UrgentCount int
	TopPreviews []string
	FeedTitles  []string
}

func (s *Server) peekTaskBusReadOnly(ctx context.Context, taskID string) busReadOnlySummary {
	var out busReadOnlySummary
	if s.bus == nil || !s.bus.Enabled() || strings.TrimSpace(taskID) == "" {
		return out
	}
	mb := taskMailboxID(taskID)
	peekCtx, cancel := context.WithTimeout(ctx, 80*time.Millisecond)
	defer cancel()

	// HookCheck with peek=true NEVER advances any read or feed cursor.
	if hc, err := s.bus.HookCheck(peekCtx, mb, true); err == nil {
		out.UnreadCount = hc.UnreadCount
		out.UrgentCount = hc.UrgentCount
	}
	// PeekUnreadMessages sends Peek: true so unread mail stays unread (RemainingUnread already counts peeked items).
	if msgs, err := s.bus.PeekUnreadMessages(peekCtx, mb, 3); err == nil {
		if msgs.RemainingUnread > out.UnreadCount {
			out.UnreadCount = msgs.RemainingUnread
		}
		if len(msgs.Messages) > out.UnreadCount {
			out.UnreadCount = len(msgs.Messages)
		}
		for _, m := range msgs.Messages {
			preview := collapseOneLine(m.Body)
			if preview == "" {
				continue
			}
			preview = trimStringToUnits(preview, 40, false)
			from := strings.TrimSpace(m.FromMailboxID)
			if from == "" {
				from = "bus"
			}
			out.TopPreviews = append(out.TopPreviews, fmt.Sprintf("%s: %s", from, preview))
		}
	}
	// PullNews with Peek: true NEVER advances topic feed cursors.
	if news, err := s.bus.PullNews(peekCtx, busPullNewsRequest{
		MailboxID: mb,
		Limit:     3,
		Peek:      true,
	}); err == nil {
		for _, item := range news.Items {
			title := collapseOneLine(item.Title)
			if title == "" {
				title = collapseOneLine(item.Summary)
			}
			if title != "" {
				out.FeedTitles = append(out.FeedTitles, trimStringToUnits(title, 35, false))
			}
		}
	}
	return out
}

func buildWorkingViewSec4WorkingSet(snap store.WorkingSetSnapshot, bus busReadOnlySummary) string {
	var lines []string
	lines = append(lines, fmt.Sprintf(
		"- Task: id=%s project=%s state=%s tier=%s epoch=%d gen=%d",
		snap.Task.TaskID, snap.Task.ProjectID, snap.Task.State,
		snap.Continuity.Tier, snap.Continuity.RuntimeEpoch, snap.RolloverState.Generation,
	))
	if snap.Worktree.WorktreePath != "" || snap.Worktree.Branch != "" || snap.Worktree.HeadSHA != "" {
		var wtParts []string
		if snap.Worktree.WorktreePath != "" {
			wtParts = append(wtParts, "cwd="+snap.Worktree.WorktreePath)
		}
		if snap.Worktree.Branch != "" {
			wtParts = append(wtParts, "branch="+snap.Worktree.Branch)
		}
		if snap.Worktree.HeadSHA != "" {
			sha := snap.Worktree.HeadSHA
			if len(sha) > 10 {
				sha = sha[:10]
			}
			wtParts = append(wtParts, "head="+sha)
		}
		if snap.Worktree.Dirty {
			wtParts = append(wtParts, "dirty=true")
		}
		if snap.Worktree.Ahead > 0 || snap.Worktree.Behind > 0 {
			wtParts = append(wtParts, fmt.Sprintf("ahead=%d/behind=%d", snap.Worktree.Ahead, snap.Worktree.Behind))
		}
		lines = append(lines, "- Workspace: "+strings.Join(wtParts, " "))
		if len(snap.Worktree.DirtyFiles) > 0 {
			lines = append(lines, "  dirty files: "+strings.Join(snap.Worktree.DirtyFiles, ", "))
		}
	}

	if len(snap.Children) > 0 {
		var cParts []string
		for _, c := range snap.Children {
			item := fmt.Sprintf("%s(%s", c.TaskID, c.State)
			if c.Role != "" {
				item += "," + c.Role
			}
			if c.LatestDeliveryID != "" {
				item += ",dlv=" + c.LatestDeliveryID
			}
			item += ")"
			cParts = append(cParts, item)
		}
		lines = append(lines, "- Children: "+strings.Join(cParts, "; "))
	}

	if len(snap.ReviewGates) > 0 {
		var rgParts []string
		for _, rg := range snap.ReviewGates {
			rgParts = append(rgParts, fmt.Sprintf("worker=%s reviewer=%s state=%s round=%d/%d",
				rg.WorkerTaskID, rg.ReviewerTaskID, rg.State, rg.CurrentRound, rg.MaxRounds))
		}
		lines = append(lines, "- Review gates: "+strings.Join(rgParts, "; "))
	}

	if len(snap.WakeupEdges) > 0 {
		var eParts []string
		for _, e := range snap.WakeupEdges {
			eParts = append(eParts, fmt.Sprintf("%s->%s(%s,%s)", e.FromTaskID, e.ToTaskID, e.Kind, e.State))
		}
		lines = append(lines, "- Wakeup edges: "+strings.Join(eParts, "; "))
	}

	if len(snap.WakeGates) > 0 {
		var gParts []string
		for _, g := range snap.WakeGates {
			gParts = append(gParts, fmt.Sprintf("%s(%s,%d/%d)", g.GateID, g.State, g.SatisfiedCount, g.RequiredCount))
		}
		lines = append(lines, "- Wake gates: "+strings.Join(gParts, "; "))
	}

	if len(snap.PendingApprovals) > 0 {
		var aParts []string
		for _, a := range snap.PendingApprovals {
			aParts = append(aParts, fmt.Sprintf("%s(%s:%s)", a.ApprovalID, a.ActionName, a.State))
		}
		lines = append(lines, "- Pending approvals: "+strings.Join(aParts, "; "))
	}

	if bus.UnreadCount > 0 || len(bus.TopPreviews) > 0 || len(bus.FeedTitles) > 0 {
		busLine := fmt.Sprintf("- Bus (read-only peek): unread=%d urgent=%d", bus.UnreadCount, bus.UrgentCount)
		if len(bus.TopPreviews) > 0 {
			busLine += " | mail: " + strings.Join(bus.TopPreviews, " ; ")
		}
		if len(bus.FeedTitles) > 0 {
			busLine += " | feeds: " + strings.Join(bus.FeedTitles, " ; ")
		}
		lines = append(lines, busLine)
	}

	if snap.Task.ProjectID == protocol.PAProjectID {
		lines = append(lines, fmt.Sprintf("- Hebi8 overview: open_inbox=%d unread_participated=%d", snap.Hebi8OpenInboxCount, snap.Hebi8UnreadCount))
		if len(snap.Hebi8ActiveProjectList) > 0 {
			lines = append(lines, "- Active projects: "+strings.Join(snap.Hebi8ActiveProjectList, ", "))
		}
		if len(snap.Hebi8RecentTasks) > 0 {
			var tParts []string
			for _, t := range snap.Hebi8RecentTasks {
				tParts = append(tParts, fmt.Sprintf("[%s] %s (%s,%s)", t.ProjectID, trimStringToUnits(collapseOneLine(t.Title), 24, false), t.TaskID, t.State))
			}
			lines = append(lines, "- Recent tasks: "+strings.Join(tParts, "; "))
		}
	}

	return strings.Join(lines, "\n")
}

func buildWorkingViewSec5OutcomesAndGaps(
	snap store.WorkingSetSnapshot,
	unverifiedGaps []protocol.ContextDecision,
	req WorkingViewRequest,
) string {
	var lines []string

	// 1. Cross-adapter missed turns (ensures fresh cross-adapter handovers carry concrete prior adapter outcomes).
	if len(req.CrossAdapterTurns) > 0 {
		start := 0
		if len(req.CrossAdapterTurns) > 3 {
			start = len(req.CrossAdapterTurns) - 3
		}
		for _, t := range req.CrossAdapterTurns[start:] {
			var parts []string
			parts = append(parts, fmt.Sprintf("Turn #%d (%s, %s)", t.AttemptNo, t.Adapter, t.State))
			if strings.TrimSpace(t.ReplyText) != "" {
				parts = append(parts, collapseOneLine(trimStringToUnits(t.ReplyText, 120, false)))
			} else if strings.TrimSpace(t.ErrorDetail) != "" {
				parts = append(parts, "error="+collapseOneLine(trimStringToUnits(t.ErrorDetail, 60, false)))
			}
			if t.OutputDeliveryID != "" {
				parts = append(parts, fmt.Sprintf("[dlv=%s +%d/-%d]", t.OutputDeliveryID, t.Insertions, t.Deletions))
			}
			lines = append(lines, "- "+strings.Join(parts, ": "))
		}
	} else {
		// Standard recent verified deliveries & assistant conclusions.
		for _, o := range snap.RecentOutcomes {
			var parts []string
			parts = append(parts, fmt.Sprintf("Attempt #%d (%s, %s)", o.AttemptNo, o.Adapter, o.State))
			if o.DeliveryID != "" {
				sha := o.HeadSHA
				if len(sha) > 8 {
					sha = sha[:8]
				}
				parts = append(parts, fmt.Sprintf("dlv=%s(%s,%df,+%d/-%d)", o.DeliveryID, sha, o.FilesChanged, o.Insertions, o.Deletions))
			}
			excerpt := strings.TrimSpace(o.ReplyExcerpt)
			if excerpt == "" {
				excerpt = strings.TrimSpace(o.Summary)
			}
			if excerpt != "" {
				parts = append(parts, collapseOneLine(trimStringToUnits(excerpt, 110, false)))
			}
			lines = append(lines, "- "+strings.Join(parts, " · "))
		}
	}

	// 2. Rollover warm-seal open items & generation spine (if provided).
	if req.RolloverCard != nil {
		if strings.TrimSpace(req.RolloverCard.OpenAndNext) != "" {
			lines = append(lines, "- Next: "+collapseOneLine(trimStringToUnits(req.RolloverCard.OpenAndNext, 120, false)))
		}
		if len(req.RolloverCard.DecisionsAndDeadEnds) > 0 {
			for i, d := range req.RolloverCard.DecisionsAndDeadEnds {
				if i >= 3 {
					break
				}
				lines = append(lines, "- Note: "+collapseOneLine(trimStringToUnits(d, 70, false)))
			}
		}
	}
	if len(req.RolloverSpine) > 0 {
		last := req.RolloverSpine[len(req.RolloverSpine)-1]
		lines = append(lines, fmt.Sprintf("- Generation spine: Gen %d (%s, %s): %s",
			last.Gen, last.NodeID, last.Window, collapseOneLine(trimStringToUnits(last.OneLiner, 60, false))))
	}

	// 3. Hebi8 compact Git-Tree archive index (zero recursive LLM rewriting; expand on demand via h8o hebi8 expand).
	if len(req.Hebi8Nodes) > 0 {
		pinSet := map[string]bool{}
		for _, id := range req.Hebi8Pins {
			pinSet[id] = true
		}
		covered := map[string]bool{}
		for _, n := range req.Hebi8Nodes {
			if n.Kind == protocol.Hebi8NodeFold {
				for _, cid := range n.Covers {
					covered[cid] = true
				}
			}
		}
		var topNodes []protocol.Hebi8LineNode
		for _, n := range req.Hebi8Nodes {
			if pinSet[n.ID] || !covered[n.ID] {
				topNodes = append(topNodes, n)
			}
		}
		if len(topNodes) > 5 {
			// Keep pinned nodes plus the most recent unfolded nodes.
			var pinned, rest []protocol.Hebi8LineNode
			for _, n := range topNodes {
				if pinSet[n.ID] {
					pinned = append(pinned, n)
				} else {
					rest = append(rest, n)
				}
			}
			if len(rest) > 3 {
				rest = rest[len(rest)-3:]
			}
			topNodes = append(pinned, rest...)
		}
		for _, n := range topNodes {
			tag := n.ID
			if pinSet[n.ID] {
				tag = "PINNED:" + n.ID
			}
			line := fmt.Sprintf("- Archive [%s] %s", tag, collapseOneLine(n.Title))
			if md := strings.TrimSpace(req.Hebi8Summaries[n.ID]); md != "" {
				line += " — " + collapseOneLine(trimStringToUnits(md, 80, false))
			}
			lines = append(lines, line)
		}
	}

	// 4. Explicit Evidence Gaps for unverified model candidates (NEVER treated as active authorization!).
	for _, g := range unverifiedGaps {
		desc := strings.TrimSpace(g.Effect.Summary)
		if desc == "" {
			desc = strings.TrimSpace(g.Effect.Requirement)
		}
		lines = append(lines, fmt.Sprintf(
			"- [UNVERIFIED GAP · NOT ACTIVE] rule=%s (%s): %s — confirm with human before enforcing",
			g.RuleID, g.Change, collapseOneLine(trimStringToUnits(desc, 75, false)),
		))
	}

	// 5. Compact retrieval pointers.
	if snap.Task.ProjectID == protocol.PAProjectID {
		lines = append(lines, "- Expand details: `h8o hebi8 expand <nodeId>`, `h8o context decisions "+snap.Task.TaskID+"`, or `h8c`.")
	} else {
		lines = append(lines, fmt.Sprintf("- Retrieve evidence: `h8o context decisions %s` / `h8o context inputs %s`.", snap.Task.TaskID, snap.Task.TaskID))
	}

	return strings.Join(lines, "\n")
}

func buildWorkingViewSec6Entrypoints(snap store.WorkingSetSnapshot, now time.Time) string {
	var lines []string
	lines = append(lines, fmt.Sprintf("- Timestamp: %s", now.Format(time.RFC3339)))
	switch snap.Continuity.Tier {
	case protocol.ContinuityTierHebi8:
		lines = append(lines, "- Role: Hebi8 main assistant across projects (no attached child sessions; summaries are cache, raw transcripts are evidence).")
		lines = append(lines, "- High-risk gate: confirm with human before destructive ops, external sends, git push, or production changes.")
	case protocol.ContinuityTierWorker:
		lines = append(lines, "- Role: bounded worker session (max sub-session depth = 1; do not spawn grandchild sessions; report clear final summary).")
	default:
		lines = append(lines, "- High-risk gate: do not git push, tag releases, or modify production services without explicit human confirmation.")
	}
	return strings.Join(lines, "\n")
}

func formatCappedSection(header, body string, capUnits int) string {
	body = strings.TrimSpace(body)
	if body == "" {
		return ""
	}
	full := header + "\n" + body
	if EstimateContextUnits(full) <= capUnits {
		return full
	}
	avail := capUnits - EstimateContextUnits(header+"\n")
	if avail < 16 {
		return trimStringToUnits(full, capUnits, false)
	}
	return header + "\n" + trimStringToUnits(body, avail, false)
}

func collapseOneLine(s string) string {
	return strings.Join(strings.Fields(strings.TrimSpace(s)), " ")
}

// --- Polarity-Safe Sentence-Boundary Trimming ---

var polarityClauseMarkers = []string{
	"但是", "不过", "然而", "除非", "除了", "不要", "禁止", "不能", "不得", "严禁", "千万别", "别改", "别删", "必须保留", "必须",
	"but ", "however", "unless", "except", "never", "do not", "don't", "must not", "cannot", "can't", "only if", "not ",
}

var sentenceEndRunes = map[rune]bool{
	'。':  true,
	'！':  true,
	'？':  true,
	'；':  true,
	'\n': true,
}

func splitCompleteSentences(s string) []string {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	var out []string
	start := 0
	for i, r := range s {
		sz := utf8.RuneLen(r)
		end := i + sz
		isEnd := sentenceEndRunes[r]
		if !isEnd && (r == '.' || r == '!' || r == '?' || r == ';') {
			if end >= len(s) || s[end] == ' ' || s[end] == '\t' || s[end] == '\n' || s[end] == '\r' {
				isEnd = true
			}
		}
		if isEnd {
			seg := strings.TrimSpace(s[start:end])
			if seg != "" {
				out = append(out, seg)
			}
			start = end
		}
	}
	if start < len(s) {
		if tail := strings.TrimSpace(s[start:]); tail != "" {
			out = append(out, tail)
		}
	}
	return out
}

func containsPolarityMarker(s string) bool {
	low := strings.ToLower(s)
	for _, m := range polarityClauseMarkers {
		if strings.Contains(low, m) {
			return true
		}
	}
	return false
}

// trimPreservingPolarity trims s to <= maxUnits at complete sentence boundaries while guaranteeing
// that an adversative/negation/exception tail (e.g. "...但是不要改动移动端") is NEVER severed
// leaving behind an opposite-polarity prefix!
func trimPreservingPolarity(s string, maxUnits int) string {
	s = strings.TrimSpace(s)
	if s == "" || maxUnits <= 0 {
		return ""
	}
	if EstimateContextUnits(s) <= maxUnits {
		return s
	}

	sents := splitCompleteSentences(s)
	if len(sents) <= 1 {
		// Single long sentence: if the tail contains a negation/exception marker, keep the tail!
		if containsPolarityMarker(s) {
			return keepTailUnits(s, maxUnits)
		}
		return keepHeadUnits(s, maxUnits)
	}

	// Find how many trailing sentences contain critical polarity/exception directives.
	// Always prefer keeping complete newest/polarity-bearing sentences intact.
	var prefixPicked []string
	var suffixPicked []string
	budget := maxUnits

	// First check if the tail has polarity markers: lock the trailing polarity sentence(s) FIRST.
	tailHasPolarity := false
	for i := len(sents) - 1; i >= 0; i-- {
		if containsPolarityMarker(sents[i]) {
			tailHasPolarity = true
			break
		}
	}

	if tailHasPolarity {
		// Pack newest sentences backwards first (always preserving latest polarity clauses!),
		// then optionally add the first sentence as anchor if room remains.
		const ellipsisUnits = 2 // "… "
		used := 0
		tailStart := len(sents)
		for i := len(sents) - 1; i >= 0; i-- {
			su := EstimateContextUnits(sents[i])
			extra := 0
			if len(suffixPicked) > 0 {
				extra = 1
			}
			if used+extra+su+ellipsisUnits <= budget {
				suffixPicked = append(suffixPicked, sents[i])
				used += extra + su
				tailStart = i
			} else if len(suffixPicked) == 0 {
				// Even the last sentence alone exceeds maxUnits -> keep its tail safely.
				return keepTailUnits(sents[i], maxUnits)
			} else {
				break
			}
		}
		// Reverse suffixPicked to chronological order.
		for i, j := 0, len(suffixPicked)-1; i < j; i, j = i+1, j-1 {
			suffixPicked[i], suffixPicked[j] = suffixPicked[j], suffixPicked[i]
		}
		// If we omitted earlier sentences and sentence 0 fits without breaking polarity, prepend it with "…".
		if tailStart > 0 {
			cand := sents[0] + " … " + strings.Join(suffixPicked, " ")
			if EstimateContextUnits(cand) <= maxUnits {
				return cand
			}
			cand2 := "… " + strings.Join(suffixPicked, " ")
			if EstimateContextUnits(cand2) <= maxUnits {
				return cand2
			}
		}
		return strings.Join(suffixPicked, " ")
	}

	// No polarity flip in dropped tail -> pack complete sentences from start safely.
	used := 0
	for _, sent := range sents {
		su := EstimateContextUnits(sent)
		extra := 0
		if len(prefixPicked) > 0 {
			extra = 1
		}
		if used+extra+su <= budget-1 {
			prefixPicked = append(prefixPicked, sent)
			used += extra + su
		} else {
			break
		}
	}
	if len(prefixPicked) > 0 {
		joined := strings.Join(prefixPicked, " ")
		if EstimateContextUnits(joined+" …") <= maxUnits {
			return joined + " …"
		}
		return joined
	}
	return keepHeadUnits(sents[0], maxUnits)
}

func keepHeadUnits(s string, maxUnits int) string {
	if EstimateContextUnits(s) <= maxUnits {
		return s
	}
	maxBytes := maxUnits*3 - 4 // leave room for "…" (3 bytes)
	if maxBytes < 4 {
		maxBytes = maxUnits * 3
	}
	if maxBytes >= len(s) {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	res := strings.TrimSpace(s[:cut]) + "…"
	for EstimateContextUnits(res) > maxUnits && cut > 0 {
		cut--
		for cut > 0 && !utf8.RuneStart(s[cut]) {
			cut--
		}
		res = strings.TrimSpace(s[:cut]) + "…"
	}
	return res
}

func keepTailUnits(s string, maxUnits int) string {
	if EstimateContextUnits(s) <= maxUnits {
		return s
	}
	maxBytes := maxUnits*3 - 4 // leave room for "…" (3 bytes)
	if maxBytes < 4 {
		maxBytes = maxUnits * 3
	}
	if maxBytes >= len(s) {
		return s
	}
	start := len(s) - maxBytes
	for start < len(s) && !utf8.RuneStart(s[start]) {
		start++
	}
	res := "…" + strings.TrimSpace(s[start:])
	for EstimateContextUnits(res) > maxUnits && start < len(s) {
		start++
		for start < len(s) && !utf8.RuneStart(s[start]) {
			start++
		}
		res = "…" + strings.TrimSpace(s[start:])
	}
	return res
}

func trimStringToUnits(s string, maxUnits int, preservePolarity bool) string {
	s = strings.TrimSpace(s)
	if s == "" || maxUnits <= 0 {
		return ""
	}
	if EstimateContextUnits(s) <= maxUnits {
		return s
	}
	if preservePolarity {
		return trimPreservingPolarity(s, maxUnits)
	}
	// Prefer trimming at complete line boundaries for structured sections.
	lines := strings.Split(s, "\n")
	if len(lines) > 1 {
		var kept []string
		used := 0
		for _, ln := range lines {
			lu := EstimateContextUnits(ln)
			extra := 0
			if len(kept) > 0 {
				extra = 1
			}
			if used+extra+lu <= maxUnits {
				kept = append(kept, ln)
				used += extra + lu
			} else {
				break
			}
		}
		if len(kept) > 0 {
			out := strings.Join(kept, "\n")
			if EstimateContextUnits(out) <= maxUnits {
				return out
			}
		}
	}
	return keepHeadUnits(s, maxUnits)
}

// --- Fast Local Read-Only Git Probe ---

func probeLocalGitStatusFast(ctx context.Context, dir string) (branch string, dirtyFiles []string, ok bool) {
	probeCtx, cancel := context.WithTimeout(ctx, gitStatusTimeout)
	defer cancel()

	cmd := exec.CommandContext(probeCtx, "git", "--no-optional-locks", "status", "--porcelain=v1", "--branch")
	cmd.Dir = dir
	cmd.WaitDelay = 10 * time.Millisecond
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	if err := cmd.Run(); err != nil {
		return "", nil, false
	}
	lines := strings.Split(strings.TrimRight(stdout.String(), "\r\n"), "\n")
	for _, ln := range lines {
		if strings.HasPrefix(ln, "## ") {
			head := strings.TrimPrefix(ln, "## ")
			if idx := strings.Index(head, "..."); idx > 0 {
				head = head[:idx]
			}
			head = strings.TrimSpace(head)
			if head != "" && !strings.HasPrefix(head, "HEAD (no branch)") {
				branch = head
			}
			continue
		}
		if len(ln) >= 4 {
			if len(dirtyFiles) < 6 {
				code := strings.TrimSpace(ln[:2])
				path := strings.TrimSpace(ln[3:])
				if path != "" {
					dirtyFiles = append(dirtyFiles, code+":"+path)
				}
			}
		}
	}
	return branch, dirtyFiles, true
}

// --- Optional h8s Subject Snapshot Provider (<15ms fail-open, zero duplicate <spine_context>) ---

type h8sCacheEntry struct {
	xml       string
	fetchedAt time.Time
}

var (
	h8sCacheMu sync.Mutex
	h8sCache   = map[string]h8sCacheEntry{}
)

// spineSnapshotHook is an optional test hook on Server for deterministic h8s snapshot testing.
type spineSnapshotHook func(ctx context.Context, adapter protocol.Adapter, mode string, cwd string) (xml string, nativeHookActive bool, ok bool)

var spineTagRe = regexp.MustCompile(`(?is)<spine_context\b[^>]*>[\s\S]*?</spine_context>`)

func (s *Server) resolveH8SSubjectSnapshot(
	ctx context.Context,
	adapter protocol.Adapter,
	mode string,
	cwd string,
	existingPromptText string,
	maxUnits int,
) (xml string, included bool, skippedReason string) {
	if maxUnits <= 40 {
		return "", false, "budget_too_small"
	}
	if strings.Contains(existingPromptText, "<spine_context") {
		return "", false, "already_present"
	}
	if strings.EqualFold(strings.TrimSpace(os.Getenv("ORBIT_H8S_MODE")), "off") ||
		strings.EqualFold(strings.TrimSpace(os.Getenv("H8S_MODE")), "off") {
		return "", false, "disabled_by_env"
	}

	// Test hook takes precedence when installed by unit/integration tests.
	s.testHookMu.Lock()
	hook := s.spineSnapshotHook
	s.testHookMu.Unlock()
	if hook != nil {
		rawXML, nativeActive, ok := hook(ctx, adapter, mode, cwd)
		if nativeActive {
			return "", false, "native_hook_active"
		}
		if !ok || strings.TrimSpace(rawXML) == "" {
			return "", false, "unavailable"
		}
		trimmed := trimSpineContextXML(rawXML, maxUnits)
		if trimmed == "" {
			return "", false, "unavailable"
		}
		return trimmed, true, ""
	}

	// Check whether the target adapter already injects <spine_context> via native SessionStart hook.
	if adapterHasNativeSpineHook(adapter) {
		return "", false, "native_hook_active"
	}

	rawXML := fetchH8SHotSnapshotFailOpen(ctx, mode, cwd)
	if strings.TrimSpace(rawXML) == "" {
		return "", false, "unavailable"
	}
	trimmed := trimSpineContextXML(rawXML, maxUnits)
	if trimmed == "" {
		return "", false, "unavailable"
	}
	return trimmed, true, ""
}

// adapterHasNativeSpineHook detects whether the target adapter already invokes h8s/hebi8-spine
// in its native SessionStart/PreInvocation hooks so Orbit never double-injects <spine_context>.
func adapterHasNativeSpineHook(adapter protocol.Adapter) bool {
	if envList := strings.TrimSpace(os.Getenv("ORBIT_SPINE_HOOK_ADAPTERS")); envList != "" {
		if strings.EqualFold(envList, "none") {
			return false
		}
		for _, tok := range strings.Split(envList, ",") {
			if strings.EqualFold(strings.TrimSpace(tok), string(adapter)) {
				return true
			}
		}
		return false
	}

	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return false
	}

	var candidates []string
	switch adapter {
	case protocol.AdapterAgy:
		candidates = []string{
			filepath.Join(home, ".gemini", "settings.json"),
			filepath.Join(home, ".gemini", "antigravity-cli", "settings.json"),
			filepath.Join(home, ".gemini", "config", "settings.json"),
		}
	case protocol.AdapterClaude:
		candidates = []string{
			filepath.Join(home, ".claude", "settings.json"),
			filepath.Join(home, ".claude", "settings.local.json"),
		}
	case protocol.AdapterCodex:
		candidates = []string{
			filepath.Join(home, ".codex", "hooks.json"),
			filepath.Join(home, ".codex", "config.toml"),
		}
	default:
		return false
	}

	for _, path := range candidates {
		data, rErr := readBoundedFile(path, 64*1024)
		if rErr != nil || len(data) == 0 {
			continue
		}
		low := strings.ToLower(string(data))
		if strings.Contains(low, "hebi8-spine") || strings.Contains(low, "h8s hook") || strings.Contains(low, "h8s open") {
			return true
		}
	}
	return false
}

func readBoundedFile(path string, maxBytes int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	buf := make([]byte, maxBytes)
	n, err := f.Read(buf)
	if n > 0 {
		return buf[:n], nil
	}
	return nil, err
}

func fetchH8SHotSnapshotFailOpen(ctx context.Context, mode, cwd string) string {
	// 1. Fastest path (< 1ms): check explicit local hot snapshot file if configured via H8S_SNAPSHOT_FILE or H8S_HOME.
	var fileCandidates []string
	if explicit := strings.TrimSpace(os.Getenv("H8S_SNAPSHOT_FILE")); explicit != "" {
		fileCandidates = append(fileCandidates, explicit)
	}
	if h8sHome := strings.TrimSpace(os.Getenv("H8S_HOME")); h8sHome != "" {
		fileCandidates = append(fileCandidates,
			filepath.Join(h8sHome, fmt.Sprintf("snapshot-%s.xml", mode)),
			filepath.Join(h8sHome, "snapshot.xml"),
			filepath.Join(h8sHome, "hot_snapshot.xml"),
		)
	}
	for _, path := range fileCandidates {
		if raw, err := readBoundedFile(path, 64*1024); err == nil {
			if extracted := extractSpineContextBlock(string(raw)); extracted != "" {
				return extracted
			}
		}
	}

	// 2. Check short-lived in-memory cache.
	cacheKey := mode + "|" + strings.TrimSpace(cwd)
	h8sCacheMu.Lock()
	if ent, ok := h8sCache[cacheKey]; ok && time.Since(ent.fetchedAt) < h8sCacheTTL {
		h8sCacheMu.Unlock()
		return ent.xml
	}
	h8sCacheMu.Unlock()

	// 3. Look up h8s binary (zero hardcoded paths; strictly via H8S_BIN or PATH).
	bin := strings.TrimSpace(os.Getenv("H8S_BIN"))
	if bin == "" {
		var err error
		bin, err = exec.LookPath("h8s")
		if err != nil || bin == "" {
			return ""
		}
	}

	// Strict < 15ms hot-path deadline so fresh-instance startup never stalls on h8s.
	hotCtx, cancel := context.WithTimeout(ctx, h8sHotFetchTimeout)
	defer cancel()

	args := []string{"open", "--mode", mode, "--format", "json"}
	if strings.TrimSpace(cwd) != "" {
		args = append(args, "--cwd", strings.TrimSpace(cwd))
	}
	cmd := exec.CommandContext(hotCtx, bin, args...)
	cmd.WaitDelay = 3 * time.Millisecond
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	done := make(chan error, 1)
	go func() {
		done <- cmd.Run()
	}()
	select {
	case err := <-done:
		if err != nil {
			return ""
		}
	case <-hotCtx.Done():
		return ""
	}
	xml := parseH8SOpenOutput(stdout.String())
	if xml == "" {
		return ""
	}
	h8sCacheMu.Lock()
	h8sCache[cacheKey] = h8sCacheEntry{xml: xml, fetchedAt: time.Now()}
	h8sCacheMu.Unlock()
	return xml
}

func parseH8SOpenOutput(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if strings.HasPrefix(raw, "{") {
		var obj map[string]any
		if json.Unmarshal([]byte(raw), &obj) == nil {
			for _, k := range []string{"xml", "spine_context", "spineContext", "rendered", "content", "text"} {
				if v, ok := obj[k].(string); ok && strings.TrimSpace(v) != "" {
					if blk := extractSpineContextBlock(v); blk != "" {
						return blk
					}
					return "<spine_context>\n" + strings.TrimSpace(v) + "\n</spine_context>"
				}
			}
		}
	}
	return extractSpineContextBlock(raw)
}

func extractSpineContextBlock(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if m := spineTagRe.FindString(raw); m != "" {
		return strings.TrimSpace(m)
	}
	return ""
}

// trimSpineContextXML strictly trims a <spine_context>...</spine_context> block to <= maxUnits
// at complete line/section boundaries while preserving valid closing </spine_context> XML tags.
func trimSpineContextXML(rawXML string, maxUnits int) string {
	rawXML = strings.TrimSpace(rawXML)
	if rawXML == "" || maxUnits <= 20 {
		return ""
	}
	if !strings.Contains(rawXML, "<spine_context") {
		rawXML = "<spine_context>\n" + rawXML + "\n</spine_context>"
	}
	if EstimateContextUnits(rawXML) <= maxUnits {
		return rawXML
	}
	openEnd := strings.IndexByte(rawXML, '>')
	closeIdx := strings.LastIndex(rawXML, "</spine_context>")
	if openEnd < 0 || closeIdx <= openEnd {
		return trimStringToUnits(rawXML, maxUnits, false)
	}
	openTag := rawXML[:openEnd+1]
	closeTag := "</spine_context>"
	inner := strings.TrimSpace(rawXML[openEnd+1 : closeIdx])

	availUnits := maxUnits - EstimateContextUnits(openTag+"\n\n"+closeTag) - 2
	if availUnits < 20 {
		return ""
	}
	trimmedInner := trimStringToUnits(inner, availUnits, false)
	if trimmedInner == "" {
		return ""
	}
	out := openTag + "\n" + trimmedInner + "\n" + closeTag
	if EstimateContextUnits(out) > maxUnits {
		availUnits = maxUnits - EstimateContextUnits(openTag+"\n\n"+closeTag) - 4
		if availUnits < 10 {
			return ""
		}
		out = openTag + "\n" + keepHeadUnits(inner, availUnits) + "\n" + closeTag
	}
	return out
}
