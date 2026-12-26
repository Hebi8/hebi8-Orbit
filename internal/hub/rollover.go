package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/oklog/ulid/v2"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

const (
	rolloverOpeningMaxRunes          = 22500
	rolloverFallbackHeaderMaxRunes   = 4000
	rolloverTailMaxTurns             = 3
	hebi8AutoFoldUsedTokensThreshold = 200000
	hebi8AutoFoldPendingTurnsLimit   = 24
)

var rolloverCommandRegexp = regexp.MustCompile(`(?is)^/rollover(?:\s+([\s\S]*))?$`)

func parseRolloverCommand(msg string) (bool, string) {
	trimmed := strings.TrimSpace(msg)
	if trimmed == "" {
		return false, ""
	}
	m := rolloverCommandRegexp.FindStringSubmatch(trimmed)
	if m == nil {
		return false, ""
	}
	hint := ""
	if len(m) > 1 {
		hint = strings.TrimSpace(m[1])
	}
	return true, hint
}

func isRolloverEligibleTask(task protocol.TaskSummary) bool {
	if task.ArchivedAt != nil {
		return false
	}
	if task.ProjectID == protocol.PAProjectID {
		return false
	}
	if task.PreferredAdapter == protocol.AdapterSSHDeploy || task.PreferredAdapter == protocol.AdapterManual {
		return false
	}
	return true
}

func isExplicitCompactMessage(msg string) bool {
	fields := strings.Fields(strings.TrimSpace(msg))
	return len(fields) > 0 && strings.EqualFold(fields[0], "/compact")
}

func newRolloverRunID() string {
	return "rov_" + ulid.Make().String()
}

// handleGetRolloverSettings serves GET /api/v1/settings/rollover.
func (s *Server) handleGetRolloverSettings(w http.ResponseWriter, r *http.Request) {
	cfg, err := s.store.GetRolloverConfig(r.Context())
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "ERR_ROLLOVER_SETTINGS_GET", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, cfg)
}

// handleUpdateRolloverSettings serves PUT /api/v1/settings/rollover (accepts full or partial JSON patches
// atomically inside a single BEGIN IMMEDIATE write transaction to prevent concurrent lost updates).
func (s *Server) handleUpdateRolloverSettings(w http.ResponseWriter, r *http.Request) {
	var patch store.RolloverConfigPatch
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&patch); err != nil {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_JSON", "invalid request body")
		return
	}
	saved, err := s.store.UpdateRolloverConfig(r.Context(), patch)
	if errors.Is(err, store.ErrInvalidInput) {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_ROLLOVER_CONFIG", err.Error())
		return
	}
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "ERR_ROLLOVER_SETTINGS_SAVE", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, saved)
}

func truncateRolloverRunes(s string, maxRunes int) string {
	s = strings.TrimSpace(s)
	if s == "" || maxRunes <= 0 {
		return ""
	}
	if utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	runes := []rune(s)
	if maxRunes <= 1 {
		return string(runes[:maxRunes])
	}
	return string(runes[:maxRunes-1]) + "…"
}

func dedupeNonEmptyStrings(items []string, limit int) []string {
	seen := make(map[string]bool, len(items))
	out := make([]string, 0, len(items))
	for _, raw := range items {
		v := strings.TrimSpace(raw)
		if v == "" {
			continue
		}
		key := strings.ToLower(v)
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, v)
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out
}

func buildWarmSealPrompt(data store.TaskRolloverContextData, hint string, targetGen int, targetNodeID string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Internal Session Rollover Seal (preparing generation %d / %s).\n", targetGen, targetNodeID)
	b.WriteString("Do NOT invoke any tools, do NOT edit files, and do NOT reply conversationally.\n")
	b.WriteString("Output ONLY a single valid JSON object summarizing the current session state for seamless handoff to a fresh ACP session in the exact same workspace:\n")
	b.WriteString("```json\n{\n")
	b.WriteString("  \"goalAndPlan\": \"Current goal, progress, and immediate plan\",\n")
	b.WriteString("  \"lockedInvariants\": [\"Hard user constraints/invariants that MUST NOT regress\"],\n")
	b.WriteString("  \"revokedInvariants\": [\"Any prior locked invariant explicitly cancelled by the user\"],\n")
	b.WriteString("  \"decisionsAndDeadEnds\": [\"Key confirmed decisions and rejected dead ends\"],\n")
	b.WriteString("  \"workspaceFacts\": \"Verified paths, branches, symbols, files, and commands\",\n")
	b.WriteString("  \"openAndNext\": \"Pending items, blockers, and exact next actions\",\n")
	b.WriteString("  \"oneLiner\": \"<= 120 char milestone summary of this generation\"\n")
	b.WriteString("}\n```\n")
	if len(data.State.StateCard.LockedInvariants) > 0 {
		b.WriteString("\nPrior locked invariants (preserve all unless explicitly revoked by user):\n")
		for _, inv := range data.State.StateCard.LockedInvariants {
			fmt.Fprintf(&b, "- %s\n", truncateRolloverRunes(inv, 240))
		}
	}
	if strings.TrimSpace(data.WorktreePath) != "" {
		fmt.Fprintf(&b, "\nWorkspace directory: %s\n", data.WorktreePath)
	}
	if strings.TrimSpace(hint) != "" {
		fmt.Fprintf(&b, "\nUser rollover focus hint (prioritize preserving details for this): %s\n", truncateRolloverRunes(hint, 600))
	}
	return b.String()
}

func extractJSONBlock(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	start := strings.IndexByte(raw, '{')
	end := strings.LastIndexByte(raw, '}')
	if start >= 0 && end > start {
		return raw[start : end+1]
	}
	return ""
}

func parseRolloverSealJSON(raw string, prevCard store.SessionRolloverStateCard, hint string) (*store.SessionRolloverStateCard, string, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, "", false
	}
	var parsed struct {
		GoalAndPlan          string   `json:"goalAndPlan"`
		LockedInvariants     []string `json:"lockedInvariants"`
		RevokedInvariants    []string `json:"revokedInvariants"`
		DecisionsAndDeadEnds []string `json:"decisionsAndDeadEnds"`
		WorkspaceFacts       string   `json:"workspaceFacts"`
		OpenAndNext          string   `json:"openAndNext"`
		OneLiner             string   `json:"oneLiner"`
	}
	if jsonBlock := extractJSONBlock(raw); jsonBlock != "" && json.Unmarshal([]byte(jsonBlock), &parsed) == nil {
		// Merge prior locked invariants minus explicitly revoked ones (Lody Hard Trap #2).
		revoked := map[string]bool{}
		for _, rv := range parsed.RevokedInvariants {
			if k := strings.ToLower(strings.TrimSpace(rv)); k != "" {
				revoked[k] = true
			}
		}
		mergedInvariants := make([]string, 0, len(prevCard.LockedInvariants)+len(parsed.LockedInvariants))
		for _, inv := range prevCard.LockedInvariants {
			if !revoked[strings.ToLower(strings.TrimSpace(inv))] {
				mergedInvariants = append(mergedInvariants, inv)
			}
		}
		mergedInvariants = append(mergedInvariants, parsed.LockedInvariants...)

		card := &store.SessionRolloverStateCard{
			GoalAndPlan:          truncateRolloverRunes(parsed.GoalAndPlan, 1600),
			LockedInvariants:     dedupeNonEmptyStrings(mergedInvariants, 24),
			DecisionsAndDeadEnds: dedupeNonEmptyStrings(parsed.DecisionsAndDeadEnds, 24),
			WorkspaceFacts:       truncateRolloverRunes(parsed.WorkspaceFacts, 2000),
			OpenAndNext:          truncateRolloverRunes(parsed.OpenAndNext, 2000),
		}
		if card.GoalAndPlan == "" && len(card.LockedInvariants) == 0 && len(card.DecisionsAndDeadEnds) == 0 && card.WorkspaceFacts == "" && card.OpenAndNext == "" {
			return nil, "", false
		}
		oneLiner := truncateRolloverRunes(parsed.OneLiner, 140)
		if oneLiner == "" {
			oneLiner = truncateRolloverRunes(card.GoalAndPlan, 140)
		}
		return card, oneLiner, true
	}

	// Non-JSON prose fallback when warm seal returned meaningful text.
	if utf8.RuneCountInString(raw) < 40 {
		return nil, "", false
	}
	card := &store.SessionRolloverStateCard{
		GoalAndPlan:          truncateRolloverRunes(prevCard.GoalAndPlan, 1200),
		LockedInvariants:     dedupeNonEmptyStrings(prevCard.LockedInvariants, 24),
		DecisionsAndDeadEnds: dedupeNonEmptyStrings(prevCard.DecisionsAndDeadEnds, 24),
		WorkspaceFacts:       truncateRolloverRunes(prevCard.WorkspaceFacts, 1500),
		OpenAndNext:          truncateRolloverRunes(raw, 4000),
	}
	if strings.TrimSpace(hint) != "" && card.GoalAndPlan == "" {
		card.GoalAndPlan = truncateRolloverRunes(hint, 600)
	}
	return card, truncateRolloverRunes(raw, 120), true
}

func buildColdStateCard(data store.TaskRolloverContextData, hint string) (store.SessionRolloverStateCard, string) {
	prev := data.State.StateCard
	var goal string
	if data.DeltaFloorAttemptNo > 0 {
		// Strict post-reset isolation: derive goal from post-reset turns or user hint only.
		if len(data.Turns) > 0 {
			goal = strings.TrimSpace(data.Turns[0].UserPrompt)
		}
		if goal == "" {
			goal = strings.TrimSpace(hint)
		}
	} else {
		goal = strings.TrimSpace(data.Task.Goal)
		if goal == "" {
			goal = strings.TrimSpace(data.Task.Title)
		}
	}
	goalAndPlan := prev.GoalAndPlan
	if goalAndPlan == "" {
		goalAndPlan = truncateRolloverRunes(goal, 1400)
	}

	var wsParts []string
	if strings.TrimSpace(data.WorktreePath) != "" {
		wsParts = append(wsParts, "Working directory: "+strings.TrimSpace(data.WorktreePath))
	}
	if strings.TrimSpace(prev.WorkspaceFacts) != "" {
		wsParts = append(wsParts, strings.TrimSpace(prev.WorkspaceFacts))
	}
	for _, dlv := range data.LatestDeliveries {
		headShort := dlv.HeadSHA
		if len(headShort) > 8 {
			headShort = headShort[:8]
		}
		wsParts = append(wsParts, fmt.Sprintf("Delivery %s (%s, %d files +%d/-%d): %s",
			dlv.DeliveryID, headShort, dlv.FilesChanged, dlv.Insertions, dlv.Deletions,
			truncateRolloverRunes(dlv.Summary, 180)))
	}

	decisions := append([]string(nil), prev.DecisionsAndDeadEnds...)
	var openParts []string
	if strings.TrimSpace(hint) != "" {
		openParts = append(openParts, "User focus hint: "+truncateRolloverRunes(hint, 800))
	}
	startIdx := 0
	if len(data.Turns) > 6 {
		startIdx = len(data.Turns) - 6
	}
	for i := startIdx; i < len(data.Turns); i++ {
		t := data.Turns[i]
		if strings.TrimSpace(t.UserPrompt) != "" {
			decisions = append(decisions, fmt.Sprintf("Turn #%d user: %s", t.AttemptNo, truncateRolloverRunes(t.UserPrompt, 240)))
		}
		if strings.TrimSpace(t.ReplyText) != "" && i >= len(data.Turns)-2 {
			openParts = append(openParts, fmt.Sprintf("Turn #%d conclusion: %s", t.AttemptNo, truncateRolloverRunes(t.ReplyText, 900)))
		}
	}

	card := store.SessionRolloverStateCard{
		GoalAndPlan:          truncateRolloverRunes(goalAndPlan, 1600),
		LockedInvariants:     dedupeNonEmptyStrings(prev.LockedInvariants, 24),
		DecisionsAndDeadEnds: dedupeNonEmptyStrings(decisions, 18),
		WorkspaceFacts:       truncateRolloverRunes(strings.Join(wsParts, "\n"), 2200),
		OpenAndNext:          truncateRolloverRunes(strings.Join(openParts, "\n\n"), 2600),
	}
	oneLiner := fmt.Sprintf("Cold handoff through turn #%d", data.MaxAttemptNo)
	if len(data.Turns) > 0 {
		lastPrompt := truncateRolloverRunes(data.Turns[len(data.Turns)-1].UserPrompt, 90)
		if lastPrompt != "" {
			oneLiner = fmt.Sprintf("Through turn #%d: %s", data.MaxAttemptNo, lastPrompt)
		}
	}
	return card, truncateRolloverRunes(oneLiner, 140)
}

func buildBoundedRolloverOpening(
	data store.TaskRolloverContextData,
	card store.SessionRolloverStateCard,
	spine []store.SessionRolloverSpineItem,
	targetGen int,
	targetNodeID string,
	hint string,
	sealMode string,
) string {
	if sealMode == "" {
		sealMode = "warm"
	}
	openTag := fmt.Sprintf("<session_rollover_handoff generation=\"%d\" node=\"%s\" mode=\"%s\">\n", targetGen, targetNodeID, sealMode)
	closeTag := "\n</session_rollover_handoff>"

	var body strings.Builder
	body.WriteString("You are continuing an ongoing Orbit session in a fresh ACP context window inside the exact same workspace.\n")
	body.WriteString("Internalize the handoff state below without repeating it back or running tools yet. Reply ONLY with a single short acknowledgement (e.g. `Ready.`) and wait for the next user message.\n")

	if goal := strings.TrimSpace(data.Task.Goal); goal != "" {
		body.WriteString("\n## Original Session Goal\n")
		body.WriteString(truncateRolloverRunes(goal, 1800))
		body.WriteString("\n")
	}

	if len(spine) > 0 {
		body.WriteString("\n## Generation Spine\n")
		for _, item := range spine {
			fmt.Fprintf(&body, "- Gen %d (%s, %s, %d turns): %s\n",
				item.Gen, item.NodeID, item.Window, item.TurnCount, truncateRolloverRunes(item.OneLiner, 140))
		}
	}

	body.WriteString("\n## Handoff State Card\n")
	if strings.TrimSpace(card.GoalAndPlan) != "" {
		body.WriteString("### Goal & Plan\n")
		body.WriteString(truncateRolloverRunes(card.GoalAndPlan, 1800))
		body.WriteString("\n")
	}
	if len(card.LockedInvariants) > 0 {
		body.WriteString("### Locked User Invariants (DO NOT REGRESS)\n")
		for _, inv := range card.LockedInvariants {
			fmt.Fprintf(&body, "- %s\n", truncateRolloverRunes(inv, 280))
		}
	}
	if len(card.DecisionsAndDeadEnds) > 0 {
		body.WriteString("### Decisions & Dead Ends\n")
		for _, dec := range card.DecisionsAndDeadEnds {
			fmt.Fprintf(&body, "- %s\n", truncateRolloverRunes(dec, 280))
		}
	}
	if strings.TrimSpace(card.WorkspaceFacts) != "" || strings.TrimSpace(data.WorktreePath) != "" || len(data.LatestDeliveries) > 0 {
		body.WriteString("### Workspace & Delivery Anchors\n")
		if strings.TrimSpace(data.WorktreePath) != "" {
			fmt.Fprintf(&body, "- Worktree / CWD: %s\n", strings.TrimSpace(data.WorktreePath))
		}
		if strings.TrimSpace(card.WorkspaceFacts) != "" {
			body.WriteString(truncateRolloverRunes(card.WorkspaceFacts, 2200))
			body.WriteString("\n")
		}
		for _, dlv := range data.LatestDeliveries {
			headShort := dlv.HeadSHA
			if len(headShort) > 8 {
				headShort = headShort[:8]
			}
			fmt.Fprintf(&body, "- Delivery %s (%s, %d files +%d/-%d): %s\n",
				dlv.DeliveryID, headShort, dlv.FilesChanged, dlv.Insertions, dlv.Deletions,
				truncateRolloverRunes(dlv.Summary, 200))
		}
	}
	if strings.TrimSpace(card.OpenAndNext) != "" {
		body.WriteString("### Open Work & Next Steps\n")
		body.WriteString(truncateRolloverRunes(card.OpenAndNext, 2600))
		body.WriteString("\n")
	}
	if strings.TrimSpace(hint) != "" {
		body.WriteString("\n## User Focus Hint\n")
		body.WriteString(truncateRolloverRunes(hint, 1000))
		body.WriteString("\n")
	}

	// Append bounded verbatim tail of the most recent visible turns while respecting strict max budget.
	if len(data.Turns) > 0 {
		start := len(data.Turns) - rolloverTailMaxTurns
		if start < 0 {
			start = 0
		}
		maxBodyRunes := rolloverOpeningMaxRunes - utf8.RuneCountInString(openTag) - utf8.RuneCountInString(closeTag)
		var tail strings.Builder
		tail.WriteString("\n## Recent Turns (Verbatim Tail)\n")
		for i := start; i < len(data.Turns); i++ {
			t := data.Turns[i]
			fmt.Fprintf(&tail, "### Turn #%d (%s)\n", t.AttemptNo, t.State)
			if strings.TrimSpace(t.UserPrompt) != "" {
				fmt.Fprintf(&tail, "User: %s\n", truncateRolloverRunes(t.UserPrompt, 1200))
			}
			if strings.TrimSpace(t.ReplyText) != "" {
				fmt.Fprintf(&tail, "Assistant: %s\n", truncateRolloverRunes(t.ReplyText, 2400))
			}
		}
		remaining := maxBodyRunes - utf8.RuneCountInString(body.String())
		if remaining > 200 {
			body.WriteString(truncateRolloverRunes(tail.String(), remaining))
		}
	}

	maxBodyRunes := rolloverOpeningMaxRunes - utf8.RuneCountInString(openTag) - utf8.RuneCountInString(closeTag)
	finalBody := truncateRolloverRunes(body.String(), maxBodyRunes)
	return openTag + finalBody + closeTag
}

func buildFallbackRolloverHeader(
	card store.SessionRolloverStateCard,
	data store.TaskRolloverContextData,
	targetGen int,
	hint string,
) string {
	openTag := fmt.Sprintf("<session_rollover_fallback generation=\"%d\">\n", targetGen)
	closeTag := "\n</session_rollover_fallback>"
	var b strings.Builder
	b.WriteString("Note: Previous session context was rolled over into this fresh ACP session (fallback mode). Continue seamlessly with the user's request below.\n")
	if strings.TrimSpace(data.Task.Goal) != "" {
		fmt.Fprintf(&b, "Original goal: %s\n", truncateRolloverRunes(data.Task.Goal, 600))
	}
	if strings.TrimSpace(card.GoalAndPlan) != "" {
		fmt.Fprintf(&b, "Current plan: %s\n", truncateRolloverRunes(card.GoalAndPlan, 700))
	}
	if len(card.LockedInvariants) > 0 {
		b.WriteString("Locked invariants:\n")
		for _, inv := range card.LockedInvariants {
			fmt.Fprintf(&b, "- %s\n", truncateRolloverRunes(inv, 180))
		}
	}
	if strings.TrimSpace(data.WorktreePath) != "" {
		fmt.Fprintf(&b, "Workspace: %s\n", strings.TrimSpace(data.WorktreePath))
	}
	if strings.TrimSpace(card.OpenAndNext) != "" {
		fmt.Fprintf(&b, "Open & next: %s\n", truncateRolloverRunes(card.OpenAndNext, 900))
	}
	if strings.TrimSpace(hint) != "" {
		fmt.Fprintf(&b, "User focus hint: %s\n", truncateRolloverRunes(hint, 400))
	}
	maxBody := rolloverFallbackHeaderMaxRunes - utf8.RuneCountInString(openTag) - utf8.RuneCountInString(closeTag)
	return openTag + truncateRolloverRunes(b.String(), maxBody) + closeTag
}

func isWorkingViewRolloverSwitch(ps *store.TaskRolloverPendingSwitch) bool {
	if ps == nil {
		return false
	}
	return ps.CandidateStateCard != nil ||
		ps.SealedThroughAttNo > 0 ||
		strings.Contains(ps.HandoffPrompt, `view="working_view_v1"`) ||
		strings.Contains(ps.FallbackHeader, `view="working_view_v1"`)
}

// buildLiveRolloverPrompts rebuilds both the :renew handoff prompt and fallback header LIVE
// from current SQLite decisions, live Git/Bus state, current reset floor, and the TARGET adapter's
// native <spine_context> hook capability — strictly within <= 5,000 units without raw XML slicing.
func (s *Server) buildLiveRolloverPrompts(
	ctx context.Context,
	taskID string,
	st store.TaskRolloverState,
	pending store.TaskRolloverPendingSwitch,
	targetAdapter protocol.Adapter,
) (handoffPrompt string, fallbackHeader string, ok bool) {
	var deltaFloor int
	if wsSnap, err := s.store.LoadWorkingSetSnapshot(ctx, taskID, "", 0, pending.SealedThroughAttNo); err == nil {
		deltaFloor = wsSnap.DeltaFloorAttemptNo
	}

	var cardPtr *store.SessionRolloverStateCard
	cardPostReset := false
	if pending.CandidateStateCard != nil {
		if deltaFloor == 0 || pending.SealedThroughAttNo > deltaFloor {
			cp := *pending.CandidateStateCard
			cardPtr = &cp
			cardPostReset = deltaFloor > 0 && pending.SealedThroughAttNo > deltaFloor
		}
	}
	combinedSpine := append([]store.SessionRolloverSpineItem(nil), st.Spine...)
	if deltaFloor > 0 && st.LastSealedAttemptNo <= deltaFloor {
		combinedSpine = nil
	}
	if pending.CandidateSpineItem != nil && (deltaFloor == 0 || pending.SealedThroughAttNo > deltaFloor) {
		combinedSpine = append(combinedSpine, *pending.CandidateSpineItem)
	}

	effSealMode := pending.SealMode
	if effSealMode == "" {
		effSealMode = "warm"
	}
	openTag := fmt.Sprintf("<session_rollover_handoff generation=\"%d\" node=\"%s\" mode=\"%s\" view=\"working_view_v1\">\n",
		pending.TargetGeneration, pending.TargetNodeID, effSealMode)
	leadIn := "Internalize this compact fresh-instance Working View without repeating it back or running tools yet. Reply ONLY with a single short acknowledgement (e.g. `Ready.`) and wait for the next user message.\n\n"
	closeTag := "\n</session_rollover_handoff>"
	handoffOverhead := EstimateContextUnits(openTag) + EstimateContextUnits(leadIn) + EstimateContextUnits(closeTag) + 2

	fbOpen := fmt.Sprintf("<session_rollover_fallback generation=\"%d\" view=\"working_view_v1\">\n", pending.TargetGeneration)
	fbLead := "Previous session context rolled over into this fresh ACP session (fallback mode). Continue seamlessly with the user's request below.\n\n"
	fbClose := "\n</session_rollover_fallback>"
	turnPresenceReserve := maxTurnPresenceReserveUnits()
	fbOverhead := EstimateContextUnits(fbOpen) + EstimateContextUnits(fbLead) + EstimateContextUnits(fbClose) + turnPresenceReserve + 2

	maxOverhead := handoffOverhead
	if fbOverhead > maxOverhead {
		maxOverhead = fbOverhead
	}
	wvBudget := WorkingViewMaxTotalUnits - maxOverhead
	if wvBudget < 400 {
		wvBudget = 400
	}

	wv, err := s.AssembleWorkingView(ctx, WorkingViewRequest{
		TaskID:                taskID,
		TargetAdapter:         targetAdapter,
		Purpose:               "session_renew",
		MinAttemptNo:          deltaFloor,
		MaxAttemptNo:          pending.SealedThroughAttNo,
		UserHint:              pending.UserHint,
		RolloverCard:          cardPtr,
		RolloverCardPostReset: cardPostReset,
		RolloverSpine:         combinedSpine,
		MaxTotalUnits:         wvBudget,
		Now:                   time.Now(),
	})
	if err != nil || strings.TrimSpace(wv.Rendered) == "" {
		return "", "", false
	}
	rendered := strings.TrimSpace(wv.Rendered)
	return openTag + leadIn + rendered + closeTag, fbOpen + fbLead + rendered + fbClose, true
}

func deriveRolloverSpineMeta(
	data store.TaskRolloverContextData,
	card store.SessionRolloverStateCard,
	oneLiner, hint string,
	windowStart, windowEnd int,
	targetAdapter protocol.Adapter,
) (string, []string, string) {
	title := strings.TrimSpace(oneLiner)
	for _, t := range data.Turns {
		if t.AttemptNo >= windowStart && t.AttemptNo <= windowEnd {
			if p := strings.TrimSpace(strings.Split(strings.TrimSpace(t.UserPrompt), "\n")[0]); p != "" {
				title = p
				break
			}
		}
	}
	if title == "" {
		title = strings.TrimSpace(data.Task.Title)
	}
	if title == "" {
		title = fmt.Sprintf("段落 #%d..#%d", windowStart, windowEnd)
	}
	title = truncateRolloverRunes(strings.Join(strings.Fields(title), " "), 80)

	rawTags := append([]string{}, data.Task.Tags...)
	if targetAdapter != "" {
		rawTags = append(rawTags, string(targetAdapter))
	}
	var rawTurns []protocol.Hebi8RawTurn
	for _, t := range data.Turns {
		if t.AttemptNo >= windowStart && t.AttemptNo <= windowEnd {
			rawTurns = append(rawTurns, protocol.Hebi8RawTurn{
				AttemptNo:      t.AttemptNo,
				UserPrompt:     t.UserPrompt,
				AssistantReply: t.ReplyText,
			})
		}
	}
	if len(rawTurns) > 0 {
		rawTags = append(rawTags, deriveTagsFromTurns(rawTurns, targetAdapter)...)
	}
	tags := protocol.NormalizeNodeTags(rawTags, protocol.MaxRolloverNodeTags)

	var sumParts []string
	if gp := strings.TrimSpace(card.GoalAndPlan); gp != "" {
		sumParts = append(sumParts, truncateRolloverRunes(gp, 220))
	}
	if on := strings.TrimSpace(card.OpenAndNext); on != "" {
		sumParts = append(sumParts, truncateRolloverRunes(on, 260))
	}
	if len(sumParts) == 0 && strings.TrimSpace(oneLiner) != "" {
		sumParts = append(sumParts, truncateRolloverRunes(strings.TrimSpace(oneLiner), 220))
	}
	if strings.TrimSpace(hint) != "" {
		sumParts = append(sumParts, "提示: "+truncateRolloverRunes(strings.TrimSpace(hint), 120))
	}
	summary := truncateRolloverRunes(strings.Join(sumParts, "\n"), 480)
	return title, tags, summary
}

func (s *Server) buildPendingSwitchFromCard(
	ctx context.Context,
	data store.TaskRolloverContextData,
	card store.SessionRolloverStateCard,
	oneLiner string,
	runID string,
	trigger protocol.SessionRolloverTrigger,
	targetGen int,
	targetNodeID string,
	usedBefore int64,
	hint string,
	sealMode string,
	targetAdapter protocol.Adapter,
) store.TaskRolloverPendingSwitch {
	windowStart := data.State.LastSealedAttemptNo + 1
	if data.DeltaFloorAttemptNo >= windowStart {
		windowStart = data.DeltaFloorAttemptNo + 1
	}
	if windowStart < 1 {
		windowStart = 1
	}
	windowEnd := data.MaxAttemptNo
	if windowEnd < windowStart {
		windowEnd = windowStart
	}
	turnCount := 0
	for _, t := range data.Turns {
		if t.AttemptNo >= windowStart && t.AttemptNo <= windowEnd {
			turnCount++
		}
	}
	nodeTitle, nodeTags, nodeSummary := deriveRolloverSpineMeta(data, card, oneLiner, hint, windowStart, windowEnd, targetAdapter)
	spineItem := store.SessionRolloverSpineItem{
		Gen:       targetGen,
		NodeID:    targetNodeID,
		Window:    fmt.Sprintf("turns #%d..#%d", windowStart, windowEnd),
		TurnCount: turnCount,
		OneLiner:  truncateRolloverRunes(oneLiner, 140),
		Title:     nodeTitle,
		Tags:      nodeTags,
		Summary:   nodeSummary,
	}
	combinedSpine := append([]store.SessionRolloverSpineItem(nil), data.State.Spine...)
	combinedSpine = append(combinedSpine, spineItem)

	cardCopy := card
	spineCopy := spineItem
	pending := store.TaskRolloverPendingSwitch{
		RunID:              runID,
		Trigger:            trigger,
		TargetGeneration:   targetGen,
		TargetNodeID:       targetNodeID,
		UsedBefore:         usedBefore,
		SealMode:           sealMode,
		UserHint:           hint,
		SealedThroughAttNo: data.MaxAttemptNo,
		CandidateStateCard: &cardCopy,
		CandidateSpineItem: &spineCopy,
		CreatedAt:          time.Now().UnixMilli(),
	}
	if hp, fb, ok := s.buildLiveRolloverPrompts(ctx, data.Task.TaskID, data.State, pending, targetAdapter); ok {
		pending.HandoffPrompt = hp
		pending.FallbackHeader = fb
	} else {
		pending.HandoffPrompt = buildBoundedRolloverOpening(data, card, combinedSpine, targetGen, targetNodeID, hint, sealMode)
		pending.FallbackHeader = buildFallbackRolloverHeader(card, data, targetGen, hint)
	}
	return pending
}

func (s *Server) buildColdRolloverPendingSwitch(
	ctx context.Context,
	data store.TaskRolloverContextData,
	runID string,
	trigger protocol.SessionRolloverTrigger,
	targetGen int,
	targetNodeID string,
	usedBefore int64,
	hint string,
	targetAdapter protocol.Adapter,
) store.TaskRolloverPendingSwitch {
	card, oneLiner := buildColdStateCard(data, hint)
	return s.buildPendingSwitchFromCard(ctx, data, card, oneLiner, runID, trigger, targetGen, targetNodeID, usedBefore, hint, "cold", targetAdapter)
}

func (s *Server) handleManualRolloverFollowup(
	ctx context.Context,
	task protocol.TaskSummary,
	proj protocol.ProjectView,
	route resolvedRoute,
	effectiveIsolation protocol.LocationIsolation,
	anchorPtr *protocol.ProjectAnchorConfig,
	req protocol.FollowupTaskRequest,
	mode protocol.FollowupMode,
	hint string,
) (protocol.FollowupTaskResponse, int, string, error) {
	var resp protocol.FollowupTaskResponse
	if task.ProjectID == protocol.PAProjectID {
		return resp, http.StatusConflict, "ERR_ROLLOVER_UNSUPPORTED", errors.New("Hebi8 会话不支持 /rollover，请使用右上角折叠功能")
	}
	if !isRolloverEligibleTask(task) || !protocol.SessionAdapter(route.Adapter).IsValid() {
		return resp, http.StatusConflict, "ERR_ROLLOVER_UNSUPPORTED", errors.New("当前会话类型不支持 /rollover")
	}

	if s.settlePendingRolloverForTask(ctx, task.TaskID) {
		if refreshed, rErr := s.store.GetTask(ctx, task.TaskID); rErr == nil {
			task = refreshed
		}
	}

	st, err := s.store.GetTaskRolloverState(ctx, task.TaskID)
	if err != nil {
		return resp, http.StatusInternalServerError, "ERR_ROLLOVER_STATE", err
	}
	if st.ActiveRunID != "" || st.PendingSettlement != nil {
		return resp, http.StatusConflict, "ERR_ROLLOVER_IN_PROGRESS", errors.New("当前会话正在整理或切换上下文，请稍候完成")
	}
	if task.ActiveAttemptID != "" {
		return resp, http.StatusConflict, "ERR_TASK_BUSY", errors.New("当前会话仍在运行中，请等待本轮完成后再执行 /rollover")
	}

	var usedBeforePtr *int64
	var usedBeforeVal int64
	if cu, cuErr := s.store.GetTaskLatestRolloverUsage(ctx, task.TaskID); cuErr == nil && cu != nil && cu.Used > 0 {
		v := cu.Used
		usedBeforePtr = &v
		usedBeforeVal = v
	}

	ctxData, err := s.store.LoadTaskRolloverContext(ctx, task.TaskID)
	if err != nil {
		return resp, http.StatusInternalServerError, "ERR_ROLLOVER_CONTEXT", err
	}

	runID := newRolloverRunID()
	targetGen := st.Generation + 1
	targetNodeID := protocol.FormatRolloverNodeID(targetGen)

	liveSess, _ := s.store.GetTaskLatestLiveSession(ctx, task.TaskID)
	canWarmSeal := !st.DegradedByNativeCompact &&
		liveSess != nil &&
		strings.TrimSpace(liveSess.ProviderSessionID) != "" &&
		liveSess.Adapter == protocol.SessionAdapter(route.Adapter) &&
		s.runners.IsConnected(liveSess.MachineID)

	if canWarmSeal {
		sealMachine := liveSess.MachineID
		sealCfg, _, _ := s.store.GetTaskExecutionDefaults(ctx, task.TaskID)
		if sealCfg == nil {
			sealCfg = map[string]string{}
		}
		explicitFull := req.ExplicitFullPermission || protocol.IsAgyYoloMode(route.Adapter, sealCfg["mode"])
		sealPrompt := buildWarmSealPrompt(ctxData, hint, targetGen, targetNodeID)

		beginRes, bErr := s.store.BeginRolloverSeal(ctx, store.BeginRolloverSealParams{
			TaskID:                    task.TaskID,
			RunID:                     runID,
			Trigger:                   protocol.RolloverTriggerManual,
			TargetGeneration:          targetGen,
			TargetNodeID:              targetNodeID,
			UsedBefore:                usedBeforePtr,
			UserHint:                  hint,
			ExpectedProviderSessionID: strings.TrimSpace(liveSess.ProviderSessionID),
			CreateWarmAttempt:         true,
			MachineID:                 sealMachine,
			Adapter:                   route.Adapter,
			PartID:                    route.PartID,
			LocationID:                route.LocationID,
			Isolation:                 effectiveIsolation,
			WorktreePath:              liveSess.CWD,
			DesiredConfig:             sealCfg,
			ExplicitFullPermission:    explicitFull,
			Anchor:                    anchorPtr,
			AnchorCapability:          route.Capability,
			SealPrompt:                sealPrompt,
			LeaseTTLMs:                s.leaseTTL.Milliseconds(),
		})
		if bErr != nil {
			stCode, errCode, mErr := mapRolloverBeginError(bErr)
			return resp, stCode, errCode, mErr
		}
		if len(beginRes.Events) > 0 {
			s.broker.Broadcast(beginRes.Events...)
		}

		dispatched := false
		pendingDisp := false
		if beginRes.Attempt != nil {
			dispatched, pendingDisp = s.dispatchAttemptFastReturnStatus(ctx, *beginRes.Attempt, attemptDispatchMeta{})
		}
		if dispatched || pendingDisp {
			updatedTask, _ := s.store.GetTask(ctx, task.TaskID)
			resp = protocol.FollowupTaskResponse{
				Mode: mode,
				Task: updatedTask,
				Rollover: &protocol.TaskRolloverSummary{
					Generation:    st.Generation,
					PendingSwitch: st.PendingSwitch != nil,
					Status:        protocol.RolloverStatusSealing,
					ActiveRunID:   runID,
				},
			}
			return resp, http.StatusOK, "", nil
		}

		// P0 #3: Distinguish real dispatch failure from already-cancelled/preempted attempt before falling back to Cold.
		if beginRes.Attempt != nil {
			attAfter, aErr := s.store.GetAttemptRecord(ctx, beginRes.Attempt.AttemptID)
			stAfter, sErr := s.store.GetTaskRolloverState(ctx, task.TaskID)
			if aErr != nil || sErr != nil ||
				attAfter.State != protocol.AttemptLeased ||
				attAfter.RunnerInstanceID != "" ||
				attAfter.CancelRequested ||
				stAfter.ActiveRunID != runID ||
				stAfter.ActivePhase != store.RolloverPhaseSealing ||
				stAfter.ActiveAttemptID != beginRes.Attempt.AttemptID {
				updatedTask, _ := s.store.GetTask(ctx, task.TaskID)
				resp = protocol.FollowupTaskResponse{
					Mode: mode,
					Task: updatedTask,
					Rollover: &protocol.TaskRolloverSummary{
						Generation:    st.Generation,
						PendingSwitch: stAfter.PendingSwitch != nil,
						Status:        protocol.RolloverStatusInterrupted,
					},
				}
				return resp, http.StatusOK, "", nil
			}
			if fEvs, _ := s.store.FailUndispatchedAttempt(ctx, beginRes.Attempt.AttemptID, "ERR_WARM_SEAL_DISPATCH", "runner unavailable for warm seal"); len(fEvs) > 0 {
				s.broker.Broadcast(fEvs...)
			}
		}
		pending := s.buildColdRolloverPendingSwitch(ctx, ctxData, runID, protocol.RolloverTriggerManual, targetGen, targetNodeID, usedBeforeVal, hint, route.Adapter)
		expAttID := ""
		if beginRes.Attempt != nil {
			expAttID = beginRes.Attempt.AttemptID
		}
		if evSealed, cErr := s.store.CommitRolloverSeal(ctx, task.TaskID, pending, expAttID, "cold_fallback_dispatch_unavailable"); cErr == nil {
			s.broker.Broadcast(evSealed)
		}
		updatedTask, _ := s.store.GetTask(ctx, task.TaskID)
		resp = protocol.FollowupTaskResponse{
			Mode: mode,
			Task: updatedTask,
			Rollover: &protocol.TaskRolloverSummary{
				Generation:    st.Generation,
				PendingSwitch: true,
				Status:        protocol.RolloverStatusSealed,
			},
		}
		return resp, http.StatusOK, "", nil
	}

	// Cold Fallback path: single atomic write transaction (no Begin->Commit gap for orphan recovery to snipe; P1 #4).
	coldReason := "cold_fallback"
	if st.DegradedByNativeCompact {
		coldReason = "cold_fallback_native_compact"
	} else if liveSess == nil || strings.TrimSpace(liveSess.ProviderSessionID) == "" {
		coldReason = "cold_fallback_no_live_session"
	}
	pending := s.buildColdRolloverPendingSwitch(ctx, ctxData, runID, protocol.RolloverTriggerManual, targetGen, targetNodeID, usedBeforeVal, hint, route.Adapter)
	coldEvs, cErr := s.store.CommitColdRolloverSeal(ctx, store.CommitColdRolloverSealParams{
		TaskID:     task.TaskID,
		Pending:    pending,
		UsedBefore: usedBeforePtr,
		Reason:     coldReason,
	})
	if cErr != nil {
		stCode, errCode, mErr := mapRolloverBeginError(cErr)
		return resp, stCode, errCode, mErr
	}
	if len(coldEvs) > 0 {
		s.broker.Broadcast(coldEvs...)
	}

	updatedTask, _ := s.store.GetTask(ctx, task.TaskID)
	resp = protocol.FollowupTaskResponse{
		Mode: mode,
		Task: updatedTask,
		Rollover: &protocol.TaskRolloverSummary{
			Generation:    st.Generation,
			PendingSwitch: true,
			Status:        protocol.RolloverStatusSealed,
		},
	}
	return resp, http.StatusOK, "", nil
}

func mapRolloverBeginError(err error) (int, string, error) {
	switch {
	case errors.Is(err, store.ErrNotFound):
		return http.StatusNotFound, "ERR_TASK_NOT_FOUND", err
	case errors.Is(err, store.ErrTaskArchived):
		return http.StatusConflict, "ERR_TASK_ARCHIVED", errors.New("该会话已归档，请先恢复后再继续执行")
	case errors.Is(err, store.ErrTaskActive):
		return http.StatusConflict, "ERR_TASK_BUSY", errors.New("当前会话仍在运行中，请等待本轮完成后再执行 /rollover")
	case errors.Is(err, store.ErrVerificationRequired):
		return http.StatusConflict, "ERR_VERIFICATION_REQUIRED", err
	case errors.Is(err, store.ErrForbidden):
		return http.StatusConflict, "ERR_ROLLOVER_UNSUPPORTED", err
	case errors.Is(err, store.ErrConflict):
		return http.StatusConflict, "ERR_ROLLOVER_CONFLICT", err
	default:
		return http.StatusInternalServerError, "ERR_ROLLOVER_SEAL", err
	}
}

func (s *Server) closePriorSessionsOnRunners(sessions []store.AgentSessionRecord) {
	for _, rec := range sessions {
		if rec.MachineID == "" || rec.WBSessionID == "" {
			continue
		}
		_ = s.runners.CloseSession(rec.MachineID, protocol.SessionCloseFrame{
			WBSessionID:       rec.WBSessionID,
			ProviderSessionID: rec.ProviderSessionID,
		})
	}
}

func (s *Server) dispatchRenewOrFallback(ctx context.Context, taskID string, renewRes store.StartRolloverRenewResult) bool {
	if len(renewRes.Events) > 0 {
		s.broker.Broadcast(renewRes.Events...)
	}
	s.closePriorSessionsOnRunners(renewRes.ClosedSessions)
	if renewRes.RenewAttempt == nil {
		return false
	}
	if dispatched, pending := s.dispatchAttemptFastReturnStatus(ctx, *renewRes.RenewAttempt, attemptDispatchMeta{}); dispatched || pending {
		return true
	}
	// Only fall back immediately if the target runner is connected and dispatch itself failed
	// (not if the attempt was concurrently cancelled/steered before dispatch).
	if s.runners.IsConnected(renewRes.RenewAttempt.MachineID) {
		attAfter, aErr := s.store.GetAttemptRecord(ctx, renewRes.RenewAttempt.AttemptID)
		if aErr == nil && attAfter.State == protocol.AttemptLeased && attAfter.RunnerInstanceID == "" && !attAfter.CancelRequested {
			if fEvs, _ := s.store.FailUndispatchedAttempt(ctx, renewRes.RenewAttempt.AttemptID, "ERR_RENEW_DISPATCH", "failed to dispatch rollover renew"); len(fEvs) > 0 {
				s.broker.Broadcast(fEvs...)
			}
			s.settlePendingRolloverForTask(ctx, taskID)
		}
	}
	return false
}

// maybeStartLazyRolloverRenewForFollowup intercepts an incoming user followup on an idle task with a
// staged pendingSwitch and kicks off Form B lazy :renew while holding the user's message at position 1.
func (s *Server) maybeStartLazyRolloverRenewForFollowup(
	ctx context.Context,
	task protocol.TaskSummary,
	route resolvedRoute,
	effectiveIsolation protocol.LocationIsolation,
	routeExplicit bool,
	anchorPtr *protocol.ProjectAnchorConfig,
	holdParams store.SubmitFollowupParams,
) (protocol.FollowupTaskResponse, bool, int, string, error) {
	var resp protocol.FollowupTaskResponse
	if !isRolloverEligibleTask(task) || task.ActiveAttemptID != "" || holdParams.Mode == protocol.FollowupModeForkNewSession {
		return resp, false, 0, "", nil
	}
	if !protocol.SessionAdapter(route.Adapter).IsValid() {
		return resp, false, 0, "", nil
	}
	st, err := s.store.GetTaskRolloverState(ctx, task.TaskID)
	if err != nil || st.PendingSwitch == nil || st.ActiveRunID != "" {
		return resp, false, 0, "", nil
	}

	var liveHandoff, liveFallback string
	if isWorkingViewRolloverSwitch(st.PendingSwitch) {
		if hp, fb, ok := s.buildLiveRolloverPrompts(ctx, task.TaskID, st, *st.PendingSwitch, route.Adapter); ok {
			liveHandoff, liveFallback = hp, fb
		}
	}

	renewRes, err := s.store.StartRolloverRenew(ctx, store.StartRolloverRenewParams{
		TaskID:                 task.TaskID,
		HoldFollowup:           &holdParams,
		MachineID:              route.MachineID,
		Adapter:                route.Adapter,
		PartID:                 route.PartID,
		LocationID:             route.LocationID,
		Isolation:              effectiveIsolation,
		RouteExplicit:          routeExplicit,
		DesiredConfig:          holdParams.DesiredConfig,
		ExplicitFullPermission: holdParams.ExplicitFullPermission,
		RequiredResources:      holdParams.RequiredResources,
		Anchor:                 anchorPtr,
		AnchorCapability:       route.Capability,
		LeaseTTLMs:             s.leaseTTL.Milliseconds(),
		HandoffPromptOverride:  liveHandoff,
		FallbackHeaderOverride: liveFallback,
	})
	if err != nil {
		switch {
		case errors.Is(err, store.ErrNotFound):
			return resp, true, http.StatusNotFound, "ERR_TASK_NOT_FOUND", err
		case errors.Is(err, store.ErrTaskArchived):
			return resp, true, http.StatusConflict, "ERR_TASK_ARCHIVED", errors.New("该会话已归档，请先恢复后再继续执行")
		case errors.Is(err, store.ErrTaskBusy):
			return resp, true, http.StatusConflict, "ERR_TASK_BUSY", err
		case errors.Is(err, store.ErrTaskCancelled):
			return resp, true, http.StatusConflict, "ERR_TASK_CANCELLED", err
		case errors.Is(err, store.ErrVerificationRequired):
			return resp, true, http.StatusConflict, "ERR_VERIFICATION_REQUIRED", err
		case errors.Is(err, store.ErrConflict):
			return resp, true, http.StatusConflict, "ERR_CONFLICT", err
		default:
			return resp, true, http.StatusInternalServerError, "ERR_ROLLOVER_RENEW", err
		}
	}
	if renewRes.BusWakeAlreadyDelivered {
		return resp, true, http.StatusOK, "", nil
	}
	if !renewRes.Started {
		return resp, false, 0, "", nil
	}
	dispatched := s.dispatchRenewOrFallback(ctx, task.TaskID, renewRes)
	resp = protocol.FollowupTaskResponse{
		Mode:         holdParams.Mode,
		Task:         renewRes.Task,
		PendingInput: renewRes.HeldInput,
		Dispatched:   dispatched,
		Rollover: &protocol.TaskRolloverSummary{
			Generation:    st.Generation,
			PendingSwitch: true,
			Status:        protocol.RolloverStatusSwitching,
			ActiveRunID:   st.PendingSwitch.RunID,
		},
	}
	return resp, true, http.StatusAccepted, "", nil
}

// maybeStartLazyRolloverRenewForAnnotations intercepts an incoming annotation batch on an idle task
// with a staged pendingSwitch and runs Form B lazy :renew first.
func (s *Server) maybeStartLazyRolloverRenewForAnnotations(
	ctx context.Context,
	task protocol.TaskSummary,
	route resolvedRoute,
	anchorPtr *protocol.ProjectAnchorConfig,
	holdParams store.DispatchAnnotationsParams,
) (protocol.DispatchAnnotationsResponse, bool, int, string, error) {
	var resp protocol.DispatchAnnotationsResponse
	if !isRolloverEligibleTask(task) || task.ActiveAttemptID != "" || holdParams.ForceNewSession {
		return resp, false, 0, "", nil
	}
	if !protocol.SessionAdapter(route.Adapter).IsValid() {
		return resp, false, 0, "", nil
	}
	st, err := s.store.GetTaskRolloverState(ctx, task.TaskID)
	if err != nil || st.PendingSwitch == nil || st.ActiveRunID != "" {
		return resp, false, 0, "", nil
	}

	var liveHandoff, liveFallback string
	if isWorkingViewRolloverSwitch(st.PendingSwitch) {
		if hp, fb, ok := s.buildLiveRolloverPrompts(ctx, task.TaskID, st, *st.PendingSwitch, route.Adapter); ok {
			liveHandoff, liveFallback = hp, fb
		}
	}

	renewRes, err := s.store.StartRolloverRenew(ctx, store.StartRolloverRenewParams{
		TaskID:                 task.TaskID,
		HoldAnnotations:        &holdParams,
		MachineID:              route.MachineID,
		Adapter:                route.Adapter,
		PartID:                 route.PartID,
		LocationID:             route.LocationID,
		Isolation:              route.Isolation,
		ExplicitFullPermission: holdParams.ExplicitFullPermission,
		RequiredResources:      holdParams.RequiredResources,
		Anchor:                 anchorPtr,
		AnchorCapability:       route.Capability,
		LeaseTTLMs:             s.leaseTTL.Milliseconds(),
		HandoffPromptOverride:  liveHandoff,
		FallbackHeaderOverride: liveFallback,
	})
	if err != nil {
		switch {
		case errors.Is(err, store.ErrNotFound):
			return resp, true, http.StatusNotFound, "ERR_TASK_NOT_FOUND", err
		case errors.Is(err, store.ErrTaskArchived):
			return resp, true, http.StatusConflict, "ERR_TASK_ARCHIVED", errors.New("该会话已归档，请先恢复后再继续执行")
		case errors.Is(err, store.ErrInvalidInput):
			return resp, true, http.StatusBadRequest, "ERR_INVALID_INPUT", err
		case errors.Is(err, store.ErrVerificationRequired):
			return resp, true, http.StatusConflict, "ERR_VERIFICATION_REQUIRED", err
		case errors.Is(err, store.ErrConflict):
			return resp, true, http.StatusConflict, "ERR_ANNOTATION_CONFLICT", err
		default:
			return resp, true, http.StatusInternalServerError, "ERR_ROLLOVER_RENEW", err
		}
	}
	if renewRes.BusWakeAlreadyDelivered {
		return resp, true, http.StatusOK, "", nil
	}
	if !renewRes.Started {
		return resp, false, 0, "", nil
	}
	dispatched := s.dispatchRenewOrFallback(ctx, task.TaskID, renewRes)
	resp = protocol.DispatchAnnotationsResponse{
		TaskID:       task.TaskID,
		QueuedCount:  renewRes.QueuedAnnCount,
		PendingInput: renewRes.HeldInput,
		Dispatched:   dispatched,
	}
	return resp, true, http.StatusOK, "", nil
}

// maybeStartLazyRolloverRenewForQueue checks whether an idle task draining a queued input has a
// staged pendingSwitch and, if so, starts Form B lazy :renew before consuming the queued input.
func (s *Server) maybeStartLazyRolloverRenewForQueue(
	ctx context.Context,
	task protocol.TaskSummary,
	route resolvedRoute,
	effectiveIsolation protocol.LocationIsolation,
	anchorPtr *protocol.ProjectAnchorConfig,
	headPI *protocol.PendingInput,
	headRoute *store.PendingInputRoute,
) bool {
	if !isRolloverEligibleTask(task) || task.ActiveAttemptID != "" || headPI == nil {
		return false
	}
	if !protocol.SessionAdapter(route.Adapter).IsValid() {
		return false
	}
	if headRoute != nil && headRoute.ForceNewSession {
		return false
	}
	st, err := s.store.GetTaskRolloverState(ctx, task.TaskID)
	if err != nil || st.PendingSwitch == nil || st.ActiveRunID != "" {
		return false
	}

	var liveHandoff, liveFallback string
	if isWorkingViewRolloverSwitch(st.PendingSwitch) {
		if hp, fb, ok := s.buildLiveRolloverPrompts(ctx, task.TaskID, st, *st.PendingSwitch, route.Adapter); ok {
			liveHandoff, liveFallback = hp, fb
		}
	}

	var desiredCfg map[string]string
	explicitFull := false
	var reqRes []string
	if headRoute != nil {
		desiredCfg = headRoute.DesiredConfig
		explicitFull = headRoute.ExplicitFullPermission
		reqRes = headRoute.RequiredResources
	}
	renewRes, err := s.store.StartRolloverRenew(ctx, store.StartRolloverRenewParams{
		TaskID:                 task.TaskID,
		ExistingHeldInputID:    headPI.InputID,
		MachineID:              route.MachineID,
		Adapter:                route.Adapter,
		PartID:                 route.PartID,
		LocationID:             route.LocationID,
		Isolation:              effectiveIsolation,
		DesiredConfig:          desiredCfg,
		ExplicitFullPermission: explicitFull,
		RequiredResources:      reqRes,
		Anchor:                 anchorPtr,
		AnchorCapability:       route.Capability,
		LeaseTTLMs:             s.leaseTTL.Milliseconds(),
		HandoffPromptOverride:  liveHandoff,
		FallbackHeaderOverride: liveFallback,
	})
	if err != nil || !renewRes.Started {
		return false
	}
	s.dispatchRenewOrFallback(ctx, task.TaskID, renewRes)
	return true
}

func parseRolloverAttemptMeta(att store.AttemptRecord) (
	runID string,
	trigger protocol.SessionRolloverTrigger,
	targetGen int,
	targetNodeID string,
	usedBefore int64,
	userHint string,
	heldInputID string,
	expectedProvSID string,
) {
	var tp map[string]any
	if att.TriggerPayloadJSON != "" && json.Unmarshal([]byte(att.TriggerPayloadJSON), &tp) == nil {
		if v, ok := tp["rolloverRunId"].(string); ok {
			runID = strings.TrimSpace(v)
		}
		if v, ok := tp["rolloverTrigger"].(string); ok && protocol.SessionRolloverTrigger(v).IsValid() {
			trigger = protocol.SessionRolloverTrigger(v)
		}
		if v, ok := tp["rolloverTargetGen"].(float64); ok && v > 0 {
			targetGen = int(v)
		}
		if v, ok := tp["rolloverTargetNodeId"].(string); ok {
			targetNodeID = strings.TrimSpace(v)
		}
		if v, ok := tp["rolloverUsedBefore"].(float64); ok && v > 0 {
			usedBefore = int64(v)
		}
		if v, ok := tp["rolloverUserHint"].(string); ok {
			userHint = strings.TrimSpace(v)
		}
		if v, ok := tp["rolloverHeldInputId"].(string); ok {
			heldInputID = strings.TrimSpace(v)
		}
		if v, ok := tp["rolloverExpectedProviderSessionId"].(string); ok {
			expectedProvSID = strings.TrimSpace(v)
		}
	}
	if trigger == "" {
		trigger = protocol.RolloverTriggerManual
	}
	return
}

// settlePendingRolloverForTask idempotently settles any completed or orphaned internal rollover
// run for taskID from its atomically persisted PendingSettlement / terminal AttemptRecord.
// Returns true if a settlement transition occurred.
func (s *Server) settlePendingRolloverForTask(ctx context.Context, taskID string) bool {
	st, err := s.store.GetTaskRolloverState(ctx, taskID)
	if err != nil || (st.ActiveRunID == "" && st.PendingSettlement == nil) {
		return false
	}
	task, err := s.store.GetTask(ctx, taskID)
	if err != nil {
		return false
	}
	if task.ActiveAttemptID != "" && (st.ActiveAttemptID == "" || task.ActiveAttemptID == st.ActiveAttemptID) && st.PendingSettlement == nil {
		// Rollover attempt is still genuinely active on the task.
		return false
	}

	var attPtr *store.AttemptRecord
	attID := st.ActiveAttemptID
	if attID == "" && st.PendingSettlement != nil {
		attID = st.PendingSettlement.AttemptID
	}
	if attID != "" {
		if rec, aErr := s.store.GetAttemptRecord(ctx, attID); aErr == nil {
			attPtr = &rec
		}
	}
	return s.settleRolloverCandidate(ctx, store.RolloverSettlementCandidate{
		State:         st,
		ActiveAttempt: attPtr,
	})
}

func (s *Server) settleRolloverCandidate(ctx context.Context, cand store.RolloverSettlementCandidate) (settled bool) {
	st := cand.State
	taskID := st.TaskID
	if taskID == "" || (st.ActiveRunID == "" && st.PendingSettlement == nil) {
		return false
	}
	unlockRaw := s.rolloverLocks.Lock(taskID)
	rolloverUnlocked := false
	releaseRolloverLock := func() {
		if !rolloverUnlocked {
			rolloverUnlocked = true
			unlockRaw()
		}
	}
	defer releaseRolloverLock()
	if freshSt, fErr := s.store.GetTaskRolloverState(ctx, taskID); fErr == nil {
		st = freshSt
		if st.ActiveRunID == "" && st.PendingSettlement == nil {
			return false
		}
	}
	defer func() {
		if settled {
			s.syncBusTaskPresenceFromStore(ctx, taskID)
		}
	}()

	// Build authoritative settlement record from PendingSettlement or terminal AttemptRecord.
	var ps *store.RolloverPendingSettlement
	if st.PendingSettlement != nil {
		cp := *st.PendingSettlement
		ps = &cp
	} else if cand.ActiveAttempt != nil && !protocol.IsActiveAttemptState(cand.ActiveAttempt.State) {
		att := *cand.ActiveAttempt
		phase := store.RolloverPhaseSealing
		if att.TriggerKind == protocol.TriggerRolloverRenew {
			phase = store.RolloverPhaseRenewing
		}
		runID := st.ActiveRunID
		if metaRun, _, _, _, _, _, _, _ := parseRolloverAttemptMeta(att); metaRun != "" {
			runID = metaRun
		}
		ps = &store.RolloverPendingSettlement{
			RunID:            runID,
			Phase:            phase,
			AttemptID:        att.AttemptID,
			TriggerKind:      att.TriggerKind,
			TerminalState:    att.State,
			CancelReasonKind: att.CancelReasonKind,
			SteerInputID:     att.SteerInputID,
			ErrorCode:        att.ErrorCode,
			ErrorDetail:      att.ErrorDetail,
		}
	}

	// True orphan (no terminal attempt record — e.g. Hub crashed right after cold BeginRolloverSeal
	// before CommitRolloverSeal, or attempt row missing).
	if ps == nil {
		if st.ActivePhase == store.RolloverPhaseRenewing || (st.PendingSwitch != nil && st.PendingSwitch.RunID == st.ActiveRunID) {
			ev, err := s.store.FailRolloverRenewAndPrepareFallback(
				ctx, taskID, st.ActiveRunID, st.ActiveAttemptID, "",
				protocol.RolloverStatusFailed, "rollover renew interrupted by timeout or restart",
			)
			if err == nil && ev != nil {
				s.broker.Broadcast(*ev)
				releaseRolloverLock()
				s.consumeAndDispatchNextPendingInput(ctx, taskID, "")
				return true
			}
			return false
		}
		targetGen := st.Generation + 1
		targetNodeID := protocol.FormatRolloverNodeID(targetGen)
		ev, err := s.store.InterruptRolloverRun(
			ctx, taskID, st.ActiveRunID, st.ActiveAttemptID,
			protocol.RolloverTriggerRecovery, targetGen, targetNodeID, nil,
			"recovered_orphaned_seal", "",
		)
		if err == nil && ev != nil {
			s.broker.Broadcast(*ev)
			return true
		}
		return false
	}

	var att store.AttemptRecord
	if cand.ActiveAttempt != nil {
		att = *cand.ActiveAttempt
	} else if ps.AttemptID != "" {
		if rec, err := s.store.GetAttemptRecord(ctx, ps.AttemptID); err == nil {
			att = rec
		}
	}

	runID, trigger, targetGen, targetNodeID, usedBefore, userHint, heldInputID, expectedProvSID := parseRolloverAttemptMeta(att)
	if runID == "" {
		runID = ps.RunID
	}
	if runID == "" {
		runID = st.ActiveRunID
	}
	var usedBeforePtr *int64
	if usedBefore > 0 {
		v := usedBefore
		usedBeforePtr = &v
	}

	switch ps.TriggerKind {
	case protocol.TriggerRolloverSeal:
		// Check explicit human Stop / Steer cancel intent FIRST (even if a buffered Runner `succeeded` frame arrived).
		sealCancelKind := strings.TrimSpace(st.CancelIntentKind)
		if sealCancelKind == "" {
			sealCancelKind = strings.TrimSpace(ps.CancelReasonKind)
		}
		if sealCancelKind == "" && att.CancelRequested {
			sealCancelKind = strings.TrimSpace(att.CancelReasonKind)
		}
		steerID := strings.TrimSpace(st.CancelSteerInputID)
		if steerID == "" {
			steerID = strings.TrimSpace(ps.SteerInputID)
		}
		if steerID == "" {
			steerID = strings.TrimSpace(att.SteerInputID)
		}
		isSteer := sealCancelKind == "steer" || steerID != ""
		isHumanStop := sealCancelKind == "human" || (ps.TerminalState == protocol.AttemptCancelled && !isSteer)
		if isHumanStop || isSteer || ps.TerminalState == protocol.AttemptCancelled {
			reason := "cancelled_by_user"
			drainTarget := ""
			if isSteer {
				reason = "preempted_by_user"
				if trigger == protocol.RolloverTriggerManual {
					reason = "steered_by_user"
				}
				drainTarget = steerID
			}
			ev, iErr := s.store.InterruptRolloverRun(
				ctx, taskID, runID, ps.AttemptID,
				trigger, targetGen, targetNodeID, usedBeforePtr,
				reason, drainTarget,
			)
			if iErr != nil || ev == nil {
				return false
			}
			s.broker.Broadcast(*ev)
			if isSteer {
				releaseRolloverLock()
				s.consumeAndDispatchNextPendingInput(ctx, taskID, drainTarget)
			}
			return true
		}

		ctxData, cErr := s.store.LoadTaskRolloverContext(ctx, taskID)
		if cErr != nil {
			if ev, fErr := s.store.FailRolloverSeal(ctx, taskID, runID, ps.AttemptID, trigger, targetGen, targetNodeID, usedBeforePtr, cErr.Error()); fErr == nil && ev != nil {
				s.broker.Broadcast(*ev)
				return true
			}
			return false
		}
		if targetGen <= 0 {
			targetGen = ctxData.State.Generation + 1
		}
		if targetNodeID == "" {
			targetNodeID = protocol.FormatRolloverNodeID(targetGen)
		}

		var pending store.TaskRolloverPendingSwitch
		commitReason := ""
		if ps.TerminalState == protocol.AttemptSucceeded {
			// P1 #6: Verify warm seal ran on the expected providerSessionId before trusting its summary.
			providerMismatch := expectedProvSID != "" &&
				strings.TrimSpace(att.ProviderSessionID) != "" &&
				strings.TrimSpace(att.ProviderSessionID) != expectedProvSID
			if providerMismatch {
				pending = s.buildColdRolloverPendingSwitch(ctx, ctxData, runID, trigger, targetGen, targetNodeID, usedBefore, userHint, att.Adapter)
				commitReason = "cold_fallback_session_mismatch"
			} else {
				replyText, _ := s.store.GetAttemptAssistantText(ctx, ps.AttemptID)
				if card, oneLiner, ok := parseRolloverSealJSON(replyText, ctxData.State.StateCard, userHint); ok && card != nil {
					pending = s.buildPendingSwitchFromCard(ctx, ctxData, *card, oneLiner, runID, trigger, targetGen, targetNodeID, usedBefore, userHint, "warm", att.Adapter)
				} else {
					pending = s.buildColdRolloverPendingSwitch(ctx, ctxData, runID, trigger, targetGen, targetNodeID, usedBefore, userHint, att.Adapter)
					commitReason = "cold_fallback_empty_warm_reply"
				}
			}
		} else {
			// Warm :seal failed/expired/permission-denied -> automatic deterministic Cold Fallback!
			pending = s.buildColdRolloverPendingSwitch(ctx, ctxData, runID, trigger, targetGen, targetNodeID, usedBefore, userHint, att.Adapter)
			commitReason = "cold_fallback_warm_seal_failed"
		}

		evSealed, err := s.store.CommitRolloverSeal(ctx, taskID, pending, ps.AttemptID, commitReason)
		if err != nil {
			if !errors.Is(err, store.ErrConflict) {
				log.Printf("hub rollover: CommitRolloverSeal(%s) error: %v", taskID, err)
			}
			return false
		}
		s.broker.Broadcast(evSealed)

		// If a user message queued while manual :seal was running, immediately transition to lazy :renew!
		if headPI, _, _ := s.store.PeekNextPendingInput(ctx, taskID, ""); headPI != nil {
			releaseRolloverLock()
			s.consumeAndDispatchNextPendingInput(ctx, taskID, headPI.InputID)
		}
		return true

	case protocol.TriggerRolloverRenew:
		// P1 #5: Check persisted human Stop / Steer cancel intent FIRST so a buffered Runner `succeeded`
		// frame arriving after an accepted Stop NEVER commits renew or dispatches heldInputID!
		renewCancelKind := strings.TrimSpace(st.CancelIntentKind)
		if renewCancelKind == "" {
			renewCancelKind = strings.TrimSpace(ps.CancelReasonKind)
		}
		if renewCancelKind == "" && att.CancelRequested {
			renewCancelKind = strings.TrimSpace(att.CancelReasonKind)
		}
		renewSteerID := strings.TrimSpace(st.CancelSteerInputID)
		if renewSteerID == "" {
			renewSteerID = strings.TrimSpace(ps.SteerInputID)
		}
		if renewSteerID == "" {
			renewSteerID = strings.TrimSpace(att.SteerInputID)
		}
		isRenewSteer := renewCancelKind == "steer" || renewSteerID != ""
		isRenewHumanStop := renewCancelKind == "human" || (ps.TerminalState == protocol.AttemptCancelled && !isRenewSteer)

		if isRenewHumanStop {
			evInt, err := s.store.CancelRolloverRenew(ctx, taskID, runID, ps.AttemptID, heldInputID, "cancelled_by_user")
			if err != nil || evInt == nil {
				return false
			}
			s.broker.Broadcast(*evInt)
			return true
		}

		if ps.TerminalState == protocol.AttemptSucceeded {
			var usedAfterPtr *int64
			if cu, cuErr := s.store.GetAttemptLatestContextUsage(ctx, ps.AttemptID); cuErr == nil && cu != nil && cu.Used > 0 {
				v := cu.Used
				usedAfterPtr = &v
			}
			// If a Steer arrived right as :renew finished cleanly on gen2, commit gen2 and drain the NEW steered input!
			drainTarget := heldInputID
			if isRenewSteer && renewSteerID != "" {
				drainTarget = renewSteerID
			}
			evDone, err := s.store.CommitRolloverRenewSuccess(ctx, taskID, runID, ps.AttemptID, drainTarget, usedAfterPtr)
			if err != nil {
				log.Printf("hub rollover: CommitRolloverRenewSuccess(%s) error: %v", taskID, err)
				return false
			}
			if evDone == nil {
				return false
			}
			s.broker.Broadcast(*evDone)
			releaseRolloverLock()
			s.consumeAndDispatchNextPendingInput(ctx, taskID, drainTarget)
			return true
		}

		if isRenewSteer {
			targetInput := renewSteerID
			if targetInput == "" {
				targetInput = heldInputID
			}
			evInt, err := s.store.FailRolloverRenewAndPrepareFallback(
				ctx, taskID, runID, ps.AttemptID, targetInput,
				protocol.RolloverStatusInterrupted, "steered_by_user",
			)
			if err != nil || evInt == nil {
				return false
			}
			s.broker.Broadcast(*evInt)
			releaseRolloverLock()
			s.consumeAndDispatchNextPendingInput(ctx, taskID, targetInput)
			return true
		}

		errReason := strings.TrimSpace(ps.ErrorDetail)
		if errReason == "" {
			errReason = strings.TrimSpace(ps.ErrorCode)
		}
		if errReason == "" {
			errReason = strings.TrimSpace(att.ErrorDetail)
		}
		if errReason == "" {
			errReason = strings.TrimSpace(att.ErrorCode)
		}
		if errReason == "" {
			errReason = fmt.Sprintf("rollover renew ended in %s", ps.TerminalState)
		}
		evFailed, err := s.store.FailRolloverRenewAndPrepareFallback(
			ctx, taskID, runID, ps.AttemptID, heldInputID,
			protocol.RolloverStatusFailed, errReason,
		)
		if err != nil {
			log.Printf("hub rollover: FailRolloverRenewAndPrepareFallback(%s) error: %v", taskID, err)
			return false
		}
		if evFailed == nil {
			return false
		}
		s.broker.Broadcast(*evFailed)
		releaseRolloverLock()
		s.consumeAndDispatchNextPendingInput(ctx, taskID, heldInputID)
		return true
	}
	return false
}

// onOutboxBatchRolloverHooks processes context usage tracking, native compact degradation detection,
// terminal rollover attempt state transitions, queue consumption, and proactive end-of-turn auto-rollover.
func (s *Server) onOutboxBatchRolloverHooks(ctx context.Context, batchAttemptID string, ingestRes store.IngestOutboxResult) {
	if ingestRes.TaskID == "" {
		return
	}

	// 1. Track native compact & ALL ordered context usage samples on active non-rollover attempts (P1 #5, Hard Trap #3).
	// Usage drops emit explicit acp.compact_detected telemetry and mark degraded_by_native_compact as observation ONLY;
	// they NEVER trigger automatic cold-seal or session reset.
	if ingestRes.AcceptedMode == protocol.OutboxModeActive && len(ingestRes.Events) > 0 {
		var usageSamples []store.UsageSample
		sawCompactCompleted := false
		for _, ev := range ingestRes.Events {
			switch ev.Kind {
			case protocol.EventACPCompactDone:
				if st, ok := ev.Payload["status"].(string); ok && st == "completed" {
					sawCompactCompleted = true
				}
			case protocol.EventACPUsage:
				if u := extractInt64FromPayload(ev.Payload, "used"); u > 0 {
					usageSamples = append(usageSamples, store.UsageSample{
						Used: u,
						Size: extractInt64FromPayload(ev.Payload, "size"),
					})
				}
			}
		}
		if sawCompactCompleted || len(usageSamples) > 0 {
			att, err := s.store.GetAttemptRecord(ctx, batchAttemptID)
			if err == nil && !att.TriggerKind.IsInternalRollover() {
				if sawCompactCompleted {
					_ = s.store.MarkTaskDegradedByNativeCompact(ctx, ingestRes.TaskID)
				}
				if len(usageSamples) > 0 {
					_, compactEvs, _ := s.store.RecordTaskUsageSamplesForContinuity(ctx, ingestRes.TaskID, batchAttemptID, usageSamples)
					if len(compactEvs) > 0 {
						s.broker.Broadcast(compactEvs...)
					}
				}
			}
		}
	}

	// 2. Hidden rollover attempt finished -> settle idempotently via unified state machine.
	if ingestRes.TerminalAttemptTrigger.IsInternalRollover() && ingestRes.TerminalAttemptID != "" {
		s.settlePendingRolloverForTask(ctx, ingestRes.TaskID)
		s.syncBusTaskPresenceFromStore(ctx, ingestRes.TaskID)
		return
	}

	// 3. Normal attempt finished: pop queued inputs FIRST (B9); only if completely idle after a
	//    normal succeeded turn, evaluate proactive end-of-turn auto-rollover.
	consumed := false
	if ingestRes.AutoConsumeQueue {
		consumed = s.consumeAndDispatchNextPendingInput(ctx, ingestRes.TaskID, ingestRes.SteerInputID)
	}
	if !consumed && ingestRes.TerminalAttemptID != "" {
		s.syncBusTaskPresenceFromStore(ctx, ingestRes.TaskID)
		if ingestRes.TerminalState == protocol.AttemptSucceeded {
			s.maybeTriggerAutoRollover(ctx, ingestRes.TaskID, ingestRes.TerminalAttemptID)
		}
	}
}

func extractInt64FromPayload(m map[string]any, key string) int64 {
	if m == nil {
		return 0
	}
	switch v := m[key].(type) {
	case int64:
		return v
	case int:
		return int64(v)
	case float64:
		return int64(v)
	default:
		return 0
	}
}

// maybeTriggerAutoRollover evaluates Lody Phase 2 + 4bc981408 proactive end-of-turn auto-rollover
// under strict idleness and safety gates, and also runs idle auto-fold for the Hebi8 (_pa) session.
func (s *Server) maybeTriggerAutoRollover(ctx context.Context, taskID, finishedAttemptID string) {
	cfg, err := s.store.GetRolloverConfig(ctx)
	if err != nil || !cfg.Enabled {
		return
	}
	task, err := s.store.GetTask(ctx, taskID)
	if err != nil {
		return
	}
	if task.ProjectID == protocol.PAProjectID {
		s.maybeTriggerHebi8AutoFold(ctx, task, finishedAttemptID)
		return
	}
	if !isRolloverEligibleTask(task) {
		return
	}
	// Context Continuity Tiering:
	// Worker tasks trust native adapter compaction & bounded task scopes — never auto-seal proactively.
	// Hebi8 uses explicit Git-Tree Fold-Rollover. Only Interactive tasks (including promoted workers)
	// participate in turn-end ceiling auto-rollover.
	cont, err := s.store.GetTaskContinuityState(ctx, taskID)
	if err != nil || cont.Tier != protocol.ContinuityTierInteractive {
		return
	}
	if task.ActiveAttemptID != "" || task.QueuedInputCount > 0 {
		return
	}
	att, err := s.store.GetAttemptRecord(ctx, finishedAttemptID)
	if err != nil || att.TriggerKind.IsInternalRollover() {
		return
	}
	if !protocol.SessionAdapter(att.Adapter).IsValid() {
		return
	}
	// Explicit /compact marks the session degraded by native compact and does not immediately auto-rollover on the same turn.
	if isExplicitCompactMessage(att.PromptText) {
		_ = s.store.MarkTaskDegradedByNativeCompact(ctx, taskID)
		return
	}
	if openAp, err := s.store.CountTaskOpenApprovals(ctx, taskID); err != nil || openAp > 0 {
		return
	}
	if hasSwarm, err := s.store.HasActiveNativeSwarmMembers(ctx, taskID); err != nil || hasSwarm {
		return
	}
	st, err := s.store.GetTaskRolloverState(ctx, taskID)
	if err != nil || st.ActiveRunID != "" || st.PendingSwitch != nil || st.PendingSettlement != nil {
		return
	}

	// P1 #14: Accept used > 0 even when window size == 0 so SessionRolloverThreshold(0, cfg)
	// applies Lody's maxTokens fallback (e.g. 350K).
	cu, err := s.store.GetTaskLatestRolloverUsage(ctx, taskID)
	if err != nil || cu == nil || cu.Used <= 0 {
		return
	}
	threshold := protocol.SessionRolloverThreshold(cu.Size, cfg)
	if threshold <= 0 || cu.Used < threshold {
		return
	}
	if (cu.Used - st.LastRolloverUsedTokens) < int64(cfg.MinDeltaTokens) {
		return
	}

	ctxData, err := s.store.LoadTaskRolloverContext(ctx, taskID)
	if err != nil {
		return
	}
	runID := newRolloverRunID()
	targetGen := st.Generation + 1
	targetNodeID := protocol.FormatRolloverNodeID(targetGen)
	usedBeforeVal := cu.Used
	usedBeforePtr := &usedBeforeVal

	liveSess, _ := s.store.GetTaskLatestLiveSession(ctx, taskID)
	canWarmSeal := !st.DegradedByNativeCompact &&
		liveSess != nil &&
		strings.TrimSpace(liveSess.ProviderSessionID) != "" &&
		liveSess.Adapter == protocol.SessionAdapter(att.Adapter) &&
		s.runners.IsConnected(liveSess.MachineID)

	if canWarmSeal {
		sealCfg, _, _ := s.store.GetTaskExecutionDefaults(ctx, taskID)
		if sealCfg == nil {
			sealCfg = map[string]string{}
		}
		explicitFull := protocol.IsAgyYoloMode(att.Adapter, sealCfg["mode"])
		sealPrompt := buildWarmSealPrompt(ctxData, "", targetGen, targetNodeID)
		beginRes, bErr := s.store.BeginRolloverSeal(ctx, store.BeginRolloverSealParams{
			TaskID:                    taskID,
			RunID:                     runID,
			Trigger:                   protocol.RolloverTriggerAuto,
			TargetGeneration:          targetGen,
			TargetNodeID:              targetNodeID,
			UsedBefore:                usedBeforePtr,
			ExpectedProviderSessionID: strings.TrimSpace(liveSess.ProviderSessionID),
			RequireNoPendingSwitch:    true,
			RequireIdleQueue:          true,
			CreateWarmAttempt:         true,
			MachineID:                 liveSess.MachineID,
			Adapter:                   att.Adapter,
			PartID:                    att.PartID,
			LocationID:                att.LocationID,
			Isolation:                 att.Isolation,
			WorktreePath:              liveSess.CWD,
			DesiredConfig:             sealCfg,
			ExplicitFullPermission:    explicitFull,
			Anchor:                    att.Anchor,
			AnchorCapability:          att.AnchorCapability,
			SealPrompt:                sealPrompt,
			LeaseTTLMs:                s.leaseTTL.Milliseconds(),
		})
		if bErr != nil {
			return
		}
		if len(beginRes.Events) > 0 {
			s.broker.Broadcast(beginRes.Events...)
		}
		if beginRes.Attempt != nil && s.dispatchAttemptRecord(ctx, *beginRes.Attempt, "", 0) {
			return
		}
		// P0 #3: Only fall back to Cold when dispatch genuinely failed while the seal run is STILL
		// owned in sealing phase (never resurrect a preempted/cancelled auto-seal!).
		expAttID := ""
		if beginRes.Attempt != nil {
			expAttID = beginRes.Attempt.AttemptID
			attAfter, aErr := s.store.GetAttemptRecord(ctx, beginRes.Attempt.AttemptID)
			stAfter, sErr := s.store.GetTaskRolloverState(ctx, taskID)
			if aErr != nil || sErr != nil ||
				attAfter.State != protocol.AttemptLeased ||
				attAfter.RunnerInstanceID != "" ||
				attAfter.CancelRequested ||
				stAfter.ActiveRunID != runID ||
				stAfter.ActivePhase != store.RolloverPhaseSealing ||
				stAfter.ActiveAttemptID != beginRes.Attempt.AttemptID {
				return
			}
			if fEvs, _ := s.store.FailUndispatchedAttempt(ctx, beginRes.Attempt.AttemptID, "ERR_WARM_SEAL_DISPATCH", "runner unavailable for auto warm seal"); len(fEvs) > 0 {
				s.broker.Broadcast(fEvs...)
			}
		}
		pending := s.buildColdRolloverPendingSwitch(ctx, ctxData, runID, protocol.RolloverTriggerAuto, targetGen, targetNodeID, usedBeforeVal, "", att.Adapter)
		if evSealed, cErr := s.store.CommitRolloverSeal(ctx, taskID, pending, expAttID, "cold_fallback_auto_dispatch"); cErr == nil {
			s.broker.Broadcast(evSealed)
		}
		return
	}

	// Cold auto-seal: single atomic write transaction so concurrent orphan recovery can never snipe it (P1 #4).
	coldReason := "cold_fallback_auto"
	if st.DegradedByNativeCompact {
		coldReason = "cold_fallback_native_compact"
	}
	pending := s.buildColdRolloverPendingSwitch(ctx, ctxData, runID, protocol.RolloverTriggerAuto, targetGen, targetNodeID, usedBeforeVal, "", att.Adapter)
	coldEvs, cErr := s.store.CommitColdRolloverSeal(ctx, store.CommitColdRolloverSealParams{
		TaskID:                 taskID,
		Pending:                pending,
		UsedBefore:             usedBeforePtr,
		Reason:                 coldReason,
		RequireNoPendingSwitch: true,
		RequireIdleQueue:       true,
	})
	if cErr == nil && len(coldEvs) > 0 {
		s.broker.Broadcast(coldEvs...)
	}
}

// maybeTriggerHebi8AutoFold triggers deterministic Hebi8 Fold-Rollover once the _pa main session
// finishes a non-slash turn idle and reaches either >= 200K context tokens or >= 24 pending turns.
func (s *Server) maybeTriggerHebi8AutoFold(ctx context.Context, task protocol.TaskSummary, finishedAttemptID string) {
	if task.ArchivedAt != nil || task.ActiveAttemptID != "" || task.QueuedInputCount > 0 {
		return
	}
	if mainTaskID, err := s.store.GetHebi8MainTaskID(ctx); err != nil || (mainTaskID != "" && mainTaskID != task.TaskID) {
		return
	}
	att, err := s.store.GetAttemptRecord(ctx, finishedAttemptID)
	if err != nil || att.TriggerKind.IsInternalRollover() {
		return
	}
	if !protocol.SessionAdapter(att.Adapter).IsValid() {
		return
	}
	if strings.HasPrefix(strings.TrimSpace(att.PromptText), "/") {
		return
	}
	if openAp, err := s.store.CountTaskOpenApprovals(ctx, task.TaskID); err != nil || openAp > 0 {
		return
	}

	shouldFold := false
	if cu, cuErr := s.store.GetTaskLatestRolloverUsage(ctx, task.TaskID); cuErr == nil && cu != nil && cu.Used >= hebi8AutoFoldUsedTokensThreshold {
		shouldFold = true
	}
	if !shouldFold {
		dbState, stErr := s.store.GetHebi8RolloverState(ctx)
		if stErr != nil {
			return
		}
		rows, rErr := s.store.ListTaskAttemptsFullPrompts(ctx, task.TaskID, dbState.LastFoldedAttemptNo+1, 0)
		if rErr != nil {
			return
		}
		pendingTurns := 0
		for _, row := range rows {
			if isTerminalAttemptStateHub(row.State) {
				pendingTurns++
			}
		}
		if pendingTurns < hebi8AutoFoldPendingTurnsLimit {
			return
		}
	}
	if _, statusCode, errCode, foldErr := s.performHebi8Fold(ctx, protocol.Hebi8FoldRequest{}); foldErr != nil {
		log.Printf("hub hebi8: auto-fold task=%s skipped/failed (status=%d code=%s): %v", task.TaskID, statusCode, errCode, foldErr)
	}
}

// recoverOrphanedRolloverRuns reconciles any task_rollover_state needing settlement after
// outbox commit, expired lease, or Hub restart by replaying from real terminal attempt state.
func (s *Server) recoverOrphanedRolloverRuns(ctx context.Context) {
	cands, err := s.store.ListRolloverTasksNeedingSettlement(ctx)
	if err != nil || len(cands) == 0 {
		return
	}
	for _, cand := range cands {
		s.settleRolloverCandidate(ctx, cand)
	}
}
