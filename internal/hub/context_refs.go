package hub

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

const (
	maxReferencedTasks            = 8
	maxTotalRefContextRune        = 24000
	maxPerTaskRefRune             = 6000
	maxCrossAdapterDeltaRunes     = 6000
	maxHebi8ParticipatedInboxRune = 2400
)

type attemptDecorationResult struct {
	prompt              string
	presenceSeenAt      int64
	hasHebi8Opening     bool
	hebi8InboxShownSeqs map[string]int64
}

func (s *Server) resolveReferencedTaskMetas(ctx context.Context, taskIDs []string, excludeTaskID string) []protocol.ReferencedTaskMeta {
	if len(taskIDs) == 0 {
		return nil
	}
	seen := map[string]bool{}
	if excludeTaskID != "" {
		seen[excludeTaskID] = true
	}
	projNameCache := map[string]string{
		protocol.ScratchProjectID: "Chat",
		protocol.PAProjectID:      "Hebi8",
	}
	var out []protocol.ReferencedTaskMeta
	for _, raw := range taskIDs {
		id := strings.TrimSpace(raw)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		task, err := s.store.GetTask(ctx, id)
		if err != nil {
			continue
		}
		projName, ok := projNameCache[task.ProjectID]
		if !ok {
			if proj, pErr := s.store.GetProject(ctx, task.ProjectID); pErr == nil && strings.TrimSpace(proj.DisplayName) != "" {
				projName = strings.TrimSpace(proj.DisplayName)
			} else {
				projName = task.ProjectID
			}
			projNameCache[task.ProjectID] = projName
		}
		out = append(out, protocol.ReferencedTaskMeta{
			TaskID:      task.TaskID,
			Title:       task.Title,
			ProjectID:   task.ProjectID,
			ProjectName: projName,
		})
		if len(out) >= maxReferencedTasks {
			break
		}
	}
	return out
}

func (s *Server) decorateAttemptPrompt(
	ctx context.Context,
	projectID string,
	rawPrompt string,
	refs []protocol.ReferencedTaskMeta,
	includeWorkspace bool,
) string {
	var parts []string
	if includeWorkspace && projectID == protocol.PAProjectID {
		if ws := s.buildPAWorkspaceSnapshot(ctx); ws != "" {
			parts = append(parts, ws)
		}
	}
	if len(refs) > 0 {
		if refBlock := s.buildReferencedConversationsBlock(ctx, refs); refBlock != "" {
			parts = append(parts, refBlock)
		}
	}
	if len(parts) == 0 {
		return rawPrompt
	}
	parts = append(parts, rawPrompt)
	return strings.Join(parts, "\n\n")
}

// decorateAttemptPromptForAttempt decorates the prompt for an attempt, injecting:
// - A compact single-line Owner Presence notice when non-online and not yet seen by this session;
// - The deterministic 6-section Hebi8 Fold-Rollover opening on the first fresh-session turn after a fold;
// - Otherwise the standard workspace snapshot on the very first Hebi8 turn (attemptNo == 1);
// - Plus any explicitly referenced conversations.
func (s *Server) decorateAttemptPromptForAttempt(
	ctx context.Context,
	att store.AttemptRecord,
	rawPrompt string,
	refs []protocol.ReferencedTaskMeta,
) (string, error) {
	dec, err := s.decorateAttemptPromptWithMeta(ctx, att, rawPrompt, refs)
	return dec.prompt, err
}

func (s *Server) decorateAttemptPromptWithMeta(
	ctx context.Context,
	att store.AttemptRecord,
	rawPrompt string,
	refs []protocol.ReferencedTaskMeta,
) (attemptDecorationResult, error) {
	var res attemptDecorationResult
	var parts []string
	isSlashCmd := strings.HasPrefix(strings.TrimSpace(rawPrompt), "/")
	if !att.TriggerKind.IsInternalRollover() && !isSlashCmd {
		if presence, pErr := s.store.GetWorkspacePresence(ctx); pErr == nil && presence.Status != protocol.WorkspacePresenceOnline {
			if line := formatWorkspacePresenceLine(presence); line != "" {
				wm := presence.UpdatedAt
				if wm <= 0 {
					wm = 1
				}
				res.presenceSeenAt = wm
				if s.bus == nil || !s.bus.hasSessionSeenPresence(att.WBSessionID, att.TaskID, wm) {
					parts = append(parts, line)
				}
			}
		}
	}
	if att.ProjectID == protocol.PAProjectID {
		opening, ok, err := s.buildHebi8FoldOpeningForAttempt(ctx, att)
		if err != nil {
			return res, err
		}
		if ok && opening != "" {
			parts = append(parts, opening)
			res.hasHebi8Opening = true
		} else if att.AttemptNo == 1 {
			if ws := s.buildPAWorkspaceSnapshot(ctx); ws != "" {
				parts = append(parts, ws)
			}
		}
		if isHumanInitiatedHebi8Attempt(att, rawPrompt) {
			if inboxBlock, shownSeqs := s.buildHebi8ParticipatedInboxBlock(ctx); inboxBlock != "" {
				parts = append(parts, inboxBlock)
				res.hebi8InboxShownSeqs = shownSeqs
			}
		}
	}
	if len(refs) > 0 {
		if refBlock := s.buildReferencedConversationsBlock(ctx, refs); refBlock != "" {
			parts = append(parts, refBlock)
		}
	}
	if len(parts) == 0 {
		res.prompt = rawPrompt
		return res, nil
	}
	parts = append(parts, rawPrompt)
	res.prompt = strings.Join(parts, "\n\n")
	return res, nil
}

// isHumanInitiatedHebi8Attempt reports whether att is a genuine human-initiated Hebi8 turn
// eligible for automatic <hebi8_participated_inbox> injection and auto-acknowledgement.
// Excludes bus:/system wakeups (timers, schedules, wake gates, agent mail), child_result,
// internal rollover turns (:seal/:renew), and leading '/' slash commands.
func isHumanInitiatedHebi8Attempt(att store.AttemptRecord, rawPrompt string) bool {
	if att.ProjectID != protocol.PAProjectID {
		return false
	}
	if att.TriggerKind.IsInternalRollover() || att.TriggerKind == protocol.TriggerChildResult {
		return false
	}
	if strings.HasPrefix(strings.TrimSpace(rawPrompt), "/") {
		return false
	}
	if strings.TrimSpace(att.TriggerPayloadJSON) == "" {
		return att.TriggerKind == protocol.TriggerInitial ||
			att.TriggerKind == protocol.TriggerFollowup ||
			att.TriggerKind == protocol.TriggerRetry
	}
	var tp map[string]any
	if err := json.Unmarshal([]byte(att.TriggerPayloadJSON), &tp); err != nil || tp == nil {
		return false
	}
	if v, _ := tp["busWakeTicketId"].(string); strings.TrimSpace(v) != "" {
		return false
	}
	if v, _ := tp["busWakeReason"].(string); strings.TrimSpace(v) != "" {
		return false
	}
	if actorID, _ := tp["initiatorActorId"].(string); strings.HasPrefix(strings.TrimSpace(actorID), "bus:") {
		return false
	}
	if src, _ := tp["initiatorSource"].(string); strings.TrimSpace(src) != "" && strings.TrimSpace(src) != string(protocol.PendingSourceHuman) {
		return false
	}
	actorKind, _ := tp["initiatorActorKind"].(string)
	actorKind = strings.TrimSpace(actorKind)
	if actorKind == "" {
		return att.TriggerKind == protocol.TriggerInitial ||
			att.TriggerKind == protocol.TriggerFollowup ||
			att.TriggerKind == protocol.TriggerRetry
	}
	return actorKind == string(protocol.ActorHuman)
}

func (s *Server) buildHebi8ParticipatedInboxBlock(ctx context.Context) (string, map[string]int64) {
	inbox, err := s.store.ListHebi8Inbox(ctx, true)
	if err != nil || len(inbox.Items) == 0 {
		return "", nil
	}
	footer := "</hebi8_participated_inbox>"
	const reserveOverflow = 80
	// Pre-compute max header budget so appended lines never get mid-truncated.
	headerProbe := fmt.Sprintf("<hebi8_participated_inbox unread=\"%d\" shown=\"%d\" max_seq=\"%d\">\n"+
		"以下为你近期亲自参与过的会话产生的最新未消化进展（纯后台子会话已过滤）：\n",
		len(inbox.Items), len(inbox.Items), inbox.MaxEventSeq)

	var lines []string
	shownSeqs := map[string]int64{}
	var shownMaxSeq int64
	used := len([]rune(headerProbe)) + len([]rune(footer)) + reserveOverflow
	omitted := 0

	for idx, it := range inbox.Items {
		scopeTag := "顶层"
		if it.IsChild {
			scopeTag = "参与子会话"
		}
		title := strings.TrimSpace(it.Title)
		if title == "" {
			title = it.TaskID
		}
		title = trimMetadataSnippet(title, 48)
		metaParts := []string{scopeTag, it.ProjectID, string(it.State)}
		if it.LatestDeliveryID != "" {
			metaParts = append(metaParts, "delivery="+it.LatestDeliveryID)
		}
		summary := trimMetadataSnippet(strings.Join(strings.Fields(strings.TrimSpace(it.LastSummary)), " "), 140)
		var line string
		if summary != "" {
			line = fmt.Sprintf("- [%s] [%s](#/t/%s): %s\n", strings.Join(metaParts, " · "), title, it.TaskID, summary)
		} else {
			line = fmt.Sprintf("- [%s] [%s](#/t/%s)\n", strings.Join(metaParts, " · "), title, it.TaskID)
		}
		rLen := len([]rune(line))
		if len(lines) > 0 && used+rLen > maxHebi8ParticipatedInboxRune {
			omitted = len(inbox.Items) - idx
			break
		}
		lines = append(lines, line)
		used += rLen
		if it.TaskID != "" && it.LastEventSeq > 0 {
			shownSeqs[it.TaskID] = it.LastEventSeq
			if it.LastEventSeq > shownMaxSeq {
				shownMaxSeq = it.LastEventSeq
			}
		}
	}

	header := fmt.Sprintf("<hebi8_participated_inbox unread=\"%d\" shown=\"%d\" max_seq=\"%d\">\n"+
		"以下为你近期亲自参与过的会话产生的最新未消化进展（纯后台子会话已过滤）：\n",
		len(inbox.Items), len(lines), shownMaxSeq)

	var out strings.Builder
	out.WriteString(header)
	for _, l := range lines {
		out.WriteString(l)
	}
	if omitted > 0 {
		fmt.Fprintf(&out, "... 另有 %d 条待消化进展未展开，可运行 `h8o hebi8 inbox` 查看全部。\n", omitted)
	}
	out.WriteString(footer)

	rendered := out.String()
	if len([]rune(rendered)) > maxHebi8ParticipatedInboxRune {
		innerLimit := maxHebi8ParticipatedInboxRune - len([]rune(footer)) - 1
		if innerLimit < 60 {
			innerLimit = 60
		}
		body := strings.TrimSuffix(rendered, footer)
		rendered = trimRunesMiddle(body, innerLimit) + "\n" + footer
		if r := []rune(rendered); len(r) > maxHebi8ParticipatedInboxRune {
			rendered = string(r[:maxHebi8ParticipatedInboxRune])
		}
	}
	return rendered, shownSeqs
}

func (s *Server) buildPAWorkspaceSnapshot(ctx context.Context) string {
	yamlMach := s.effectiveYAMLMachines()
	boot, err := s.store.Bootstrap(ctx, yamlMach)
	if err != nil {
		return ""
	}
	recent, _ := s.store.ListRecentTasks(ctx, 20)

	var b strings.Builder
	b.WriteString("<orbit_workspace>\n")
	b.WriteString(fmt.Sprintf("Workspace: %s\n", s.effectiveWorkspaceName()))

	var realProjects []protocol.ProjectView
	for _, p := range boot.Projects {
		if !protocol.IsVirtualProjectID(p.ProjectID) && !p.Archived {
			realProjects = append(realProjects, p)
		}
	}
	if len(realProjects) > 0 {
		b.WriteString("Projects:\n")
		for _, p := range realProjects {
			b.WriteString(fmt.Sprintf("- %s (id=%s, active=%d)\n", p.DisplayName, p.ProjectID, p.ActiveTaskCount))
		}
	}
	if len(boot.OpenInboxItems) > 0 {
		b.WriteString(fmt.Sprintf("Open inbox items: %d\n", len(boot.OpenInboxItems)))
		for i, item := range boot.OpenInboxItems {
			if i >= 6 {
				break
			}
			b.WriteString(fmt.Sprintf("- [%s] %s\n", item.Category, item.Title))
		}
	}
	projNames := map[string]string{
		protocol.ScratchProjectID: "Chat",
		protocol.PAProjectID:      "Hebi8",
	}
	for _, p := range boot.Projects {
		projNames[p.ProjectID] = p.DisplayName
	}
	var nonPA []protocol.TaskSummary
	for _, t := range recent {
		if t.ProjectID == protocol.PAProjectID {
			continue
		}
		nonPA = append(nonPA, t)
		if len(nonPA) >= 12 {
			break
		}
	}
	if len(nonPA) > 0 {
		b.WriteString("Recent conversations:\n")
		for _, t := range nonPA {
			pLabel := projNames[t.ProjectID]
			if pLabel == "" {
				pLabel = t.ProjectID
			}
			b.WriteString(fmt.Sprintf("- [%s] %s (taskId=%s, state=%s)\n", pLabel, t.Title, t.TaskID, t.State))
		}
	}
	b.WriteString("</orbit_workspace>")
	return b.String()
}

func (s *Server) buildReferencedConversationsBlock(ctx context.Context, refs []protocol.ReferencedTaskMeta) string {
	if len(refs) == 0 {
		return ""
	}
	perBudget := maxTotalRefContextRune / len(refs)
	if perBudget > maxPerTaskRefRune {
		perBudget = maxPerTaskRefRune
	}
	if perBudget < 1200 {
		perBudget = 1200
	}

	var b strings.Builder
	b.WriteString("<referenced_conversations>\n")
	b.WriteString("The user explicitly referenced the following Orbit conversations. Use their real contents below to answer accurately.\n")

	totalRunes := 0
	for _, ref := range refs {
		if totalRunes >= maxTotalRefContextRune {
			break
		}
		section := s.renderOneReferencedConversation(ctx, ref, perBudget)
		if section == "" {
			continue
		}
		b.WriteString("\n")
		b.WriteString(section)
		b.WriteString("\n")
		totalRunes += len([]rune(section))
	}
	b.WriteString("</referenced_conversations>")
	return b.String()
}

func (s *Server) renderOneReferencedConversation(ctx context.Context, ref protocol.ReferencedTaskMeta, maxRunes int) string {
	tl, err := s.store.GetTaskTimeline(ctx, ref.TaskID, 0, false)
	if err != nil {
		return ""
	}

	dlvByID := map[string]protocol.DeliveryView{}
	for _, d := range tl.Deliveries {
		dlvByID[d.DeliveryID] = d
	}

	var header strings.Builder
	projLabel := ref.ProjectName
	if projLabel == "" {
		projLabel = ref.ProjectID
	}
	header.WriteString(fmt.Sprintf(`<conversation taskId="%s" project="%s" title="%s" state="%s">`+"\n",
		tl.Task.TaskID, projLabel, strings.ReplaceAll(tl.Task.Title, `"`, `'`), tl.Task.State))

	// Load assistant message batches filtered by kind so thousands of non-message raw events
	// (tool calls, thought chunks, usage frames) can NEVER crowd out assistant replies.
	const (
		maxRefRecentAttempts = 12
		rawPageSize          = 500
		maxMsgEventsPerAtt   = 5000
	)
	startIdx := 0
	if len(tl.Attempts) > maxRefRecentAttempts {
		startIdx = len(tl.Attempts) - maxRefRecentAttempts
	}

	var turnBlocks []string
	for _, att := range tl.Attempts[startIdx:] {
		var msgSB strings.Builder
		var tools []string
		rawTruncated := false
		var afterSeq int64
		fetched := 0
		for fetched < maxMsgEventsPerAtt {
			page, pErr := s.store.ListAttemptRawEventsByKinds(ctx, att.AttemptID, []protocol.EventKind{protocol.EventACPMessageBatch}, afterSeq, rawPageSize)
			if pErr != nil || len(page) == 0 {
				break
			}
			for _, ev := range page {
				if ev.Seq > afterSeq {
					afterSeq = ev.Seq
				}
				if txt, ok := ev.Payload["text"].(string); ok && txt != "" {
					msgSB.WriteString(txt)
				}
			}
			fetched += len(page)
			if len(page) < rawPageSize {
				break
			}
			if fetched >= maxMsgEventsPerAtt {
				if nextPage, nErr := s.store.ListAttemptRawEventsByKinds(ctx, att.AttemptID, []protocol.EventKind{protocol.EventACPMessageBatch}, afterSeq, 1); nErr == nil && len(nextPage) > 0 {
					rawTruncated = true
				}
			}
		}

		if toolEvents, tErr := s.store.ListAttemptRawEventsByKinds(ctx, att.AttemptID, []protocol.EventKind{protocol.EventACPToolCall}, 0, 50); tErr == nil {
			for _, ev := range toolEvents {
				name, _ := ev.Payload["title"].(string)
				if name == "" {
					name, _ = ev.Payload["name"].(string)
				}
				name = strings.TrimSpace(name)
				if name != "" && !slices.Contains(tools, name) && len(tools) < 12 {
					tools = append(tools, name)
				}
			}
		}

		var tb strings.Builder
		userPrompt := strings.TrimSpace(att.PromptText)
		if userPrompt == "" && att.AttemptNo == 1 {
			userPrompt = strings.TrimSpace(tl.Task.Goal)
		}
		if userPrompt != "" {
			tb.WriteString(fmt.Sprintf("Turn %d User: %s\n", att.AttemptNo, trimRunesMiddle(userPrompt, 800)))
		}
		if len(tools) > 0 {
			tb.WriteString(fmt.Sprintf("Turn %d Tools: %s\n", att.AttemptNo, strings.Join(tools, ", ")))
		}
		if assistantText := strings.TrimSpace(msgSB.String()); assistantText != "" {
			rendered := trimRunesMiddle(assistantText, 2200)
			if rawTruncated {
				rendered += "\n[该轮事件过多已截断，回复未完整载入]"
			}
			tb.WriteString(fmt.Sprintf("Turn %d Assistant:\n%s\n", att.AttemptNo, rendered))
		} else if rawTruncated {
			tb.WriteString(fmt.Sprintf("Turn %d Assistant:\n[该轮事件过多已截断，回复未完整载入]\n", att.AttemptNo))
		} else if att.ErrorDetail != "" {
			tb.WriteString(fmt.Sprintf("Turn %d Status: %s (%s)\n", att.AttemptNo, att.State, att.ErrorDetail))
		}
		if att.OutputDeliveryID != "" {
			if dlv, ok := dlvByID[att.OutputDeliveryID]; ok {
				tb.WriteString(fmt.Sprintf("Turn %d Delivery: %s (%d files, +%d/-%d)\n",
					att.AttemptNo, dlv.Summary, dlv.Manifest.FilesChanged, dlv.Manifest.Insertions, dlv.Manifest.Deletions))
			}
		} else if att.FolderChanges != nil && len(att.FolderChanges.Files) > 0 {
			var paths []string
			for i, f := range att.FolderChanges.Files {
				if i >= 12 {
					paths = append(paths, fmt.Sprintf("...+%d more", len(att.FolderChanges.Files)-12))
					break
				}
				paths = append(paths, f.Kind+":"+f.Path)
			}
			tb.WriteString(fmt.Sprintf("Turn %d Folder Changes: %s\n", att.AttemptNo, strings.Join(paths, ", ")))
		}
		if tb.Len() > 0 {
			turnBlocks = append(turnBlocks, tb.String())
		}
	}

	if len(turnBlocks) == 0 && strings.TrimSpace(tl.Task.Goal) != "" {
		turnBlocks = append(turnBlocks, "Goal: "+trimRunesMiddle(tl.Task.Goal, 1000)+"\n")
	}

	// Keep the most recent complete turn pairs within maxRunes budget
	var selected []string
	used := len([]rune(header.String())) + 40
	for i := len(turnBlocks) - 1; i >= 0; i-- {
		rLen := len([]rune(turnBlocks[i]))
		if len(selected) > 0 && used+rLen > maxRunes {
			break
		}
		selected = append(selected, turnBlocks[i])
		used += rLen
	}
	slices.Reverse(selected)

	omittedCount := startIdx + (len(turnBlocks) - len(selected))
	var out strings.Builder
	out.WriteString(header.String())
	if omittedCount > 0 {
		out.WriteString(fmt.Sprintf("(... %d earlier turns omitted ...)\n", omittedCount))
	}
	for _, s := range selected {
		out.WriteString(s)
	}
	out.WriteString("</conversation>")
	return trimRunesMiddle(out.String(), maxRunes)
}

func trimRunesMiddle(s string, limit int) string {
	runes := []rune(s)
	if len(runes) <= limit || limit < 40 {
		return s
	}
	head := limit * 2 / 3
	tail := limit - head - 15
	if tail < 10 {
		return string(runes[:limit-1]) + "…"
	}
	return string(runes[:head]) + "\n...[omitted]...\n" + string(runes[len(runes)-tail:])
}

// buildCrossAdapterDeltaBlock formats missed terminal turns produced by other ACP sessions
// on the same task into a compact <cross_adapter_delta> block strictly bounded to <= 6000 runes.
// When starting a brand-new underlying ACP session on a switched adapter (ProviderSessionID == ""
// and SessionLastSyncedAttemptNo == 0), it renders the Unified Compact Fresh-Instance Working View
// (<= 5,000 units) inside <cross_adapter_delta ... view="working_view_v1"> so fresh adapter handovers
// share the exact same canonical context view as Hebi8 Fold-Rollover and Session :renew.
func (s *Server) buildCrossAdapterDeltaBlock(ctx context.Context, att store.AttemptRecord, existingPromptText string) string {
	turns, watermark, err := s.store.ListCrossAdapterDeltaTurns(ctx, att)
	if err != nil || len(turns) == 0 {
		return ""
	}

	isFreshAdapterHandover := strings.TrimSpace(att.ProviderSessionID) == "" && att.SessionLastSyncedAttemptNo == 0 && att.AttemptNo > 1
	if isFreshAdapterHandover {
		if wv, wErr := s.AssembleWorkingView(ctx, WorkingViewRequest{
			TaskID:             att.TaskID,
			TargetAdapter:      att.Adapter,
			Purpose:            "cross_adapter_handover",
			ExcludeAttemptID:   att.AttemptID,
			MinAttemptNo:       watermark,
			ExistingPromptText: existingPromptText,
			CrossAdapterTurns:  turns,
		}); wErr == nil && strings.TrimSpace(wv.Rendered) != "" {
			header := fmt.Sprintf("<cross_adapter_delta task_id=\"%s\" synced_after_attempt=\"%d\" target_adapter=\"%s\" view=\"working_view_v1\">\n",
				att.TaskID, watermark, att.Adapter)
			footer := "\n</cross_adapter_delta>"
			return header + strings.TrimSpace(wv.Rendered) + footer
		}
	}

	turnBlocks := make([]string, 0, len(turns))
	for _, t := range turns {
		var tb strings.Builder
		fmt.Fprintf(&tb, "<turn attempt_no=\"%d\" adapter=\"%s\" state=\"%s\" attempt_id=\"%s\">\n",
			t.AttemptNo, t.Adapter, t.State, t.AttemptID)
		if p := strings.TrimSpace(t.PromptText); p != "" {
			fmt.Fprintf(&tb, "User: %s\n", trimRunesMiddle(p, 500))
		}
		if r := strings.TrimSpace(t.ReplyText); r != "" {
			fmt.Fprintf(&tb, "Assistant: %s\n", trimRunesMiddle(r, 1200))
		} else if t.ErrorDetail != "" {
			fmt.Fprintf(&tb, "Status Detail: %s\n", trimRunesMiddle(t.ErrorDetail, 300))
		}
		if t.OutputDeliveryID != "" {
			dlvSummary := strings.TrimSpace(t.DeliverySummary)
			if dlvSummary == "" {
				dlvSummary = "code changes delivered"
			}
			fmt.Fprintf(&tb, "Delivery: %s (%d files, +%d/-%d) [claim_check: delivery_id=%s, ref=orbit://task/%s/attempt/%s]\n",
				trimRunesMiddle(dlvSummary, 160), t.FilesChanged, t.Insertions, t.Deletions,
				t.OutputDeliveryID, att.TaskID, t.AttemptID)
		} else if t.FolderChanges != nil && len(t.FolderChanges.Files) > 0 {
			var paths []string
			for i, f := range t.FolderChanges.Files {
				if i >= 10 {
					paths = append(paths, fmt.Sprintf("...+%d more", len(t.FolderChanges.Files)-10))
					break
				}
				paths = append(paths, f.Kind+":"+f.Path)
			}
			fmt.Fprintf(&tb, "Folder Changes (%d files): %s [claim_check: ref=orbit://task/%s/attempt/%s]\n",
				len(t.FolderChanges.Files), strings.Join(paths, ", "), att.TaskID, t.AttemptID)
		}
		tb.WriteString("</turn>\n")
		turnBlocks = append(turnBlocks, tb.String())
	}

	header := fmt.Sprintf("<cross_adapter_delta task_id=\"%s\" synced_after_attempt=\"%d\" target_adapter=\"%s\">\n"+
		"Context delta from other model/adapter turn(s) in this same conversation since your session's last turn:\n",
		att.TaskID, watermark, att.Adapter)
	footer := "</cross_adapter_delta>"
	overhead := len([]rune(header)) + len([]rune(footer)) + 120

	// Keep the most recent turns that fit inside maxCrossAdapterDeltaRunes in chronological order.
	selected := make([]string, 0, len(turnBlocks))
	used := overhead
	for i := len(turnBlocks) - 1; i >= 0; i-- {
		rLen := len([]rune(turnBlocks[i]))
		if len(selected) > 0 && used+rLen > maxCrossAdapterDeltaRunes {
			break
		}
		selected = append(selected, turnBlocks[i])
		used += rLen
	}
	slices.Reverse(selected)

	omitted := len(turnBlocks) - len(selected)
	var out strings.Builder
	out.WriteString(header)
	if omitted > 0 {
		fmt.Fprintf(&out, "(... %d earlier turn(s) omitted; inspect orbit://task/%s for full history ...)\n", omitted, att.TaskID)
	}
	for _, blk := range selected {
		out.WriteString(blk)
	}
	if decResp, dErr := s.store.GetTaskContextDecisions(ctx, att.TaskID); dErr == nil && len(decResp.ActiveDecisions) > 0 {
		decLines := buildWorkingViewSec2Boundaries(decResp.ActiveDecisions, nil)
		if decLines != "" && decLines != "(none recorded)" {
			decBlock := "<active_decisions>\n" + trimStringToUnits(decLines, 260, false) + "\n</active_decisions>\n"
			if len([]rune(out.String()))+len([]rune(decBlock))+len([]rune(footer)) <= maxCrossAdapterDeltaRunes {
				out.WriteString(decBlock)
			}
		}
	}
	out.WriteString(footer)

	rendered := out.String()
	if len([]rune(rendered)) > maxCrossAdapterDeltaRunes {
		// Strictly cap total block runes while preserving closing tag.
		innerLimit := maxCrossAdapterDeltaRunes - len([]rune(footer)) - 1
		if innerLimit < 60 {
			innerLimit = 60
		}
		body := strings.TrimSuffix(rendered, footer)
		rendered = trimRunesMiddle(body, innerLimit) + "\n" + footer
		if r := []rune(rendered); len(r) > maxCrossAdapterDeltaRunes {
			rendered = string(r[:maxCrossAdapterDeltaRunes])
		}
	}
	return rendered
}
