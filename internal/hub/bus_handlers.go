package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

// writeDelegateJSONWithBusPiggyback encodes payload as JSON and, when the session bus
// is enabled and callerTaskID has effective unread direct messages (after filtering
// withdrawn/dispatched pending_input mirrors), attaches top-level "unread_direct" and "unread_hint".
// It also attaches a one-shot "owner_presence" notice per (callerAttemptID, updatedAt) when the
// retained workspace presence status is non-online.
func (s *Server) writeDelegateJSONWithBusPiggyback(ctx context.Context, w http.ResponseWriter, status int, callerTaskID, callerAttemptID string, payload any) {
	var (
		urgentCount  int
		unreadCount  int
		presenceLine string
	)
	if s.bus.Enabled() && strings.TrimSpace(callerTaskID) != "" {
		pCtx, cancel := context.WithTimeout(ctx, 150*time.Millisecond)
		check, err := s.reconcileBusHookCheck(pCtx, callerTaskID, callerAttemptID, true)
		cancel()
		if err == nil && check.UnreadCount > 0 {
			unreadCount = check.UnreadCount
			urgentCount = check.UrgentCount
		}
	}
	if strings.TrimSpace(callerAttemptID) != "" && s.bus != nil {
		if presence, pErr := s.store.GetWorkspacePresence(ctx); pErr == nil && presence.Status != protocol.WorkspacePresenceOnline {
			if line, ok := s.bus.claimPresenceReminder(callerAttemptID, presence); ok {
				presenceLine = line
			}
		}
	}
	if unreadCount <= 0 && presenceLine == "" {
		writeJSON(w, status, payload)
		return
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		writeJSON(w, status, payload)
		return
	}
	var obj map[string]any
	if json.Unmarshal(raw, &obj) != nil || obj == nil {
		writeJSON(w, status, payload)
		return
	}
	if unreadCount > 0 {
		obj["unread_direct"] = unreadCount
		if urgentCount > 0 {
			obj["unread_urgent"] = urgentCount
		}
		obj["unread_hint"] = fmt.Sprintf("You have %d unread direct message(s); call bus_read to inspect.", unreadCount)
	}
	if presenceLine != "" {
		obj["owner_presence"] = presenceLine
	}
	writeJSON(w, status, obj)
}

func (s *Server) reconcileBusHookCheck(ctx context.Context, callerTaskID, callerAttemptID string, peek bool) (busHookCheckResponse, error) {
	mb := taskMailboxID(callerTaskID)
	attachPresence := func(resp *busHookCheckResponse) {
		if peek || strings.TrimSpace(callerAttemptID) == "" || s.bus == nil {
			return
		}
		presence, pErr := s.store.GetWorkspacePresence(ctx)
		if pErr != nil || presence.Status == protocol.WorkspacePresenceOnline {
			return
		}
		line, ok := s.bus.claimPresenceReminder(callerAttemptID, presence)
		if !ok || line == "" {
			return
		}
		resp.ShouldRemind = true
		if strings.TrimSpace(resp.Reminder) != "" {
			resp.Reminder = line + " " + resp.Reminder
		} else {
			resp.Reminder = line
		}
	}

	quick, err := s.bus.HookCheck(ctx, mb, true)
	if err != nil {
		return busHookCheckResponse{}, err
	}
	if quick.UnreadCount <= 0 {
		attachPresence(&quick)
		return quick, nil
	}

	const (
		pageSize = 100
		maxPages = 50
	)
	var (
		afterSeq       int64
		effectiveCount int
		newUnread      int
		urgentCount    int
		hasLatest      bool
		latest         busDirectMessage
		staleMsgIDs    []string
	)
	for page := 0; page < maxPages; page++ {
		if ctx.Err() != nil {
			break
		}
		peekResp, pErr := s.bus.PeekUnreadMessagesAfter(ctx, mb, pageSize, afterSeq)
		if pErr != nil {
			return busHookCheckResponse{}, pErr
		}
		if len(peekResp.Messages) == 0 {
			break
		}
		pageCandidateIDs := make([]string, 0, len(peekResp.Messages))
		for _, m := range peekResp.Messages {
			if extractPendingInputIDFromMeta(m.Meta) == "" {
				pageCandidateIDs = append(pageCandidateIDs, m.MsgID)
			}
		}
		deliveredByWake, _ := s.store.FindBusWakeDeliveredMsgIDs(ctx, callerTaskID, pageCandidateIDs)
		injectedAckModes, _ := s.store.FindBusInjectedMsgAckModes(ctx, callerTaskID, pageCandidateIDs)
		for _, m := range peekResp.Messages {
			if pendingID := extractPendingInputIDFromMeta(m.Meta); pendingID != "" {
				eligible, terminal, liveBody, iErr := s.store.InspectPendingInputForHook(ctx, callerTaskID, pendingID, callerAttemptID)
				if iErr == nil && terminal {
					staleMsgIDs = append(staleMsgIDs, m.MsgID)
					continue
				}
				if iErr != nil || !eligible {
					continue
				}
				m.Body = liveBody
			} else if deliveredByWake[m.MsgID] || injectedAckModes[m.MsgID] == "ack" {
				staleMsgIDs = append(staleMsgIDs, m.MsgID)
				continue
			}
			effectiveCount++
			if m.NotifiedCount == 0 {
				newUnread++
			}
			if m.Priority == "urgent" {
				urgentCount++
			}
			if !hasLatest || !humanFollowup(latest) || humanFollowup(m) {
				latest = m
				hasLatest = true
			}
		}
		nextAfter := peekResp.Messages[len(peekResp.Messages)-1].MsgSeq
		if nextAfter <= afterSeq {
			break
		}
		afterSeq = nextAfter
	}

	// Clean out any terminal (deleted/dispatched/withdrawn) pending_input mirrors discovered
	// during scan so stale mirrors never accumulate and shadow subsequent real messages.
	for i := 0; i < len(staleMsgIDs); i += pageSize {
		end := i + pageSize
		if end > len(staleMsgIDs) {
			end = len(staleMsgIDs)
		}
		_, _ = s.bus.AckMessages(ctx, mb, staleMsgIDs[i:end], nil)
	}

	if effectiveCount == 0 || !hasLatest {
		emptyResp := busHookCheckResponse{
			MailboxID: mb,
		}
		attachPresence(&emptyResp)
		return emptyResp, nil
	}

	latestFromID := latest.FromMailboxID
	latestFromLabel := formatBusSenderLabel(latest.FromMailboxID, latest.Meta)
	latestPreview := formatBusHookMessagePreview(latest)

	if peek {
		return busHookCheckResponse{
			MailboxID:      mb,
			UnreadCount:    effectiveCount,
			NewUnreadCount: newUnread,
			UrgentCount:    urgentCount,
			LatestFrom:     latestFromID,
			LatestPreview:  latestPreview,
		}, nil
	}

	resp, err := s.bus.HookCheck(ctx, mb, false)
	if err != nil {
		return busHookCheckResponse{}, err
	}
	resp.UnreadCount = effectiveCount
	resp.NewUnreadCount = newUnread
	resp.UrgentCount = urgentCount
	if resp.ShouldRemind {
		resp.LatestFrom = latestFromID
		resp.LatestPreview = latestPreview
		resp.Reminder = formatBusHookReminder(effectiveCount, urgentCount, latestFromLabel, latestPreview)
	} else {
		resp.LatestFrom = ""
		resp.LatestPreview = ""
		resp.Reminder = ""
	}
	attachPresence(&resp)
	return resp, nil
}

func formatBusHookMessagePreview(m busDirectMessage) string {
	if len(m.Meta) > 0 {
		var doc struct {
			Kind         string                    `json:"kind"`
			ChildReceipt *protocol.ChildResultMeta `json:"child_receipt"`
			Barrier      *struct {
				BarrierGroup string                     `json:"barrier_group"`
				ShortCircuit bool                       `json:"short_circuit"`
				ChildResults []protocol.ChildResultMeta `json:"child_results"`
			} `json:"child_barrier_receipt"`
		}
		if json.Unmarshal(m.Meta, &doc) == nil {
			if doc.Kind == "child_receipt" || doc.ChildReceipt != nil {
				st := "settled"
				if doc.ChildReceipt != nil && doc.ChildReceipt.ChildState != "" {
					st = string(doc.ChildReceipt.ChildState)
				}
				return fmt.Sprintf("child_receipt state=%s msg_id=%s", st, m.MsgID)
			}
			if doc.Kind == "child_barrier_receipt" || doc.Barrier != nil {
				grp := "default"
				cnt := 0
				if doc.Barrier != nil {
					if doc.Barrier.BarrierGroup != "" {
						grp = doc.Barrier.BarrierGroup
					}
					cnt = len(doc.Barrier.ChildResults)
				}
				return fmt.Sprintf("child_barrier_receipt barrier=%s count=%d msg_id=%s", grp, cnt, m.MsgID)
			}
		}
	}
	if isLegacyChildReceiptIdempKey(m.IdempotencyKey) {
		return fmt.Sprintf("child_receipt state=settled msg_id=%s", m.MsgID)
	}
	return truncateBusPreview(m.Body, 80)
}

func truncateBusPreview(s string, maxRunes int) string {
	s = strings.Join(strings.Fields(strings.TrimSpace(s)), " ")
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	return string(runes[:maxRunes-1]) + "…"
}

func formatBusHookReminder(unread, urgent int, latestFrom, latestPreview string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "[busd] You have %d unread direct message(s)", unread)
	if urgent > 0 {
		fmt.Fprintf(&b, " (%d urgent)", urgent)
	}
	if latestFrom != "" {
		if latestPreview != "" {
			fmt.Fprintf(&b, ", latest from %s: %q", latestFrom, latestPreview)
		} else {
			fmt.Fprintf(&b, ", latest from %s", latestFrom)
		}
	}
	b.WriteString(". Call bus_read to inspect.")
	return b.String()
}

func writeBusUpstreamError(w http.ResponseWriter, err error) {
	if errors.Is(err, errBusUnavailable) {
		writeAPIError(w, http.StatusServiceUnavailable, "ERR_BUS_UNAVAILABLE", err.Error())
		return
	}
	var apiErr *busAPIError
	if errors.As(err, &apiErr) {
		st := apiErr.StatusCode
		if st < 400 || st > 599 {
			st = http.StatusBadGateway
		}
		writeAPIError(w, st, "ERR_BUS_UPSTREAM", apiErr.Message)
		return
	}
	writeAPIError(w, http.StatusBadGateway, "ERR_BUS_UPSTREAM", err.Error())
}

// checkDelegateBusPathAllowed enforces Wave 2 directed-graph wakeup isolation for agent-to-agent
// bus_say / bus_schedule calls: allowed only for self, Hebi8 (_pa), direct parent/child, same-parent
// sibling, or an active directed/bidirectional edge in wakeup_edges.
func (s *Server) checkDelegateBusPathAllowed(ctx context.Context, callerTask, targetTask protocol.TaskSummary) (bool, error) {
	if callerTask.TaskID == targetTask.TaskID {
		return true, nil
	}
	if callerTask.ProjectID == protocol.PAProjectID && strings.TrimSpace(callerTask.ParentTaskID) == "" {
		return true, nil
	}
	if callerTask.ParentTaskID != "" && callerTask.ParentTaskID == targetTask.TaskID {
		return true, nil
	}
	if targetTask.ParentTaskID != "" && targetTask.ParentTaskID == callerTask.TaskID {
		return true, nil
	}
	if callerTask.ParentTaskID != "" && callerTask.ParentTaskID == targetTask.ParentTaskID {
		return true, nil
	}
	return s.store.HasActiveWakeupPath(ctx, callerTask.TaskID, targetTask.TaskID)
}

// resolveDelegateBusTarget resolves a caller-supplied target ("@root", "@parent", "tsk_...", "task:tsk_...")
// to an authoritative unarchived Orbit TaskSummary while enforcing Wave 2 directed wakeup graph access control.
func (s *Server) resolveDelegateBusTarget(ctx context.Context, callerTask protocol.TaskSummary, rawTo, priority string) (protocol.TaskSummary, bool, int, string, error) {
	to := strings.TrimSpace(rawTo)
	var targetTaskID string
	isRootLoop := false

	switch {
	case to == "@root":
		if strings.TrimSpace(callerTask.ParentTaskID) == "" {
			return protocol.TaskSummary{}, false, http.StatusBadRequest, "ERR_ROOT_LOOP_LEAF_ONLY", errors.New("@root emergency loop is restricted to leaf child sessions")
		}
		if !strings.EqualFold(strings.TrimSpace(priority), "urgent") {
			return protocol.TaskSummary{}, false, http.StatusBadRequest, "ERR_ROOT_LOOP_REQUIRES_URGENT", errors.New("@root emergency loop requires priority=\"urgent\"")
		}
		isRootLoop = true
		if rootID := strings.TrimSpace(callerTask.RootTaskID); rootID != "" {
			targetTaskID = rootID
		} else {
			targetTaskID = strings.TrimSpace(callerTask.ParentTaskID)
		}
	case to == "@parent":
		if strings.TrimSpace(callerTask.ParentTaskID) == "" {
			return protocol.TaskSummary{}, false, http.StatusBadRequest, "ERR_NO_PARENT", errors.New("current session has no parent task for @parent")
		}
		targetTaskID = strings.TrimSpace(callerTask.ParentTaskID)
	default:
		id, ok := parseTaskMailboxID(to)
		if !ok {
			return protocol.TaskSummary{}, false, http.StatusBadRequest, "ERR_INVALID_TARGET", fmt.Errorf("invalid target %q (expected \"user\", \"@parent\", \"@root\", or task ID)", to)
		}
		targetTaskID = id
	}

	targetTask, err := s.store.GetTask(ctx, targetTaskID)
	if errors.Is(err, store.ErrNotFound) {
		return protocol.TaskSummary{}, false, http.StatusNotFound, "ERR_TASK_NOT_FOUND", fmt.Errorf("target task %s not found", targetTaskID)
	}
	if err != nil {
		return protocol.TaskSummary{}, false, http.StatusInternalServerError, "ERR_TASK_LOOKUP", err
	}
	if targetTask.ArchivedAt != nil {
		return protocol.TaskSummary{}, false, http.StatusConflict, "ERR_TASK_ARCHIVED", fmt.Errorf("target task %s is archived", targetTaskID)
	}
	if isRootLoop && targetTask.State == protocol.TaskStateCancelled {
		return protocol.TaskSummary{}, false, http.StatusConflict, "ERR_TASK_CANCELLED", fmt.Errorf("root task %s is cancelled", targetTaskID)
	}

	if !isRootLoop {
		allowed, pErr := s.checkDelegateBusPathAllowed(ctx, callerTask, targetTask)
		if pErr != nil {
			return protocol.TaskSummary{}, false, http.StatusInternalServerError, "ERR_WAKEUP_PATH_CHECK", pErr
		}
		if !allowed {
			return protocol.TaskSummary{}, false, http.StatusForbidden, "ERR_WAKEUP_PATH_FORBIDDEN", fmt.Errorf("no authorized directed wakeup path from %s to %s", callerTask.TaskID, targetTask.TaskID)
		}
	}
	return targetTask, isRootLoop, http.StatusOK, "", nil
}

func inferBusRelation(callerTask, targetTask protocol.TaskSummary) string {
	if callerTask.ParentTaskID != "" && callerTask.ParentTaskID == targetTask.TaskID {
		return "parent"
	}
	if targetTask.ParentTaskID != "" && targetTask.ParentTaskID == callerTask.TaskID {
		return "child"
	}
	if callerTask.ParentTaskID != "" && callerTask.ParentTaskID == targetTask.ParentTaskID {
		return "sibling"
	}
	return "bus"
}

// --- Runner Delegate Bus Endpoints (/api/runner/delegate/bus-*) ---

func isFanoutBusSelector(to string) bool {
	to = strings.TrimSpace(to)
	return to == "@all" || to == "@alls" || strings.HasPrefix(to, "@proj:") || strings.HasPrefix(to, "@tag:")
}

func parseClaimCheckInput(raw json.RawMessage) map[string]any {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return nil
	}
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err == nil && len(obj) > 0 {
		out := map[string]any{}
		for k, v := range obj {
			if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
				out[k] = strings.TrimSpace(s)
			}
		}
		if len(out) > 0 {
			return out
		}
		return nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil && strings.TrimSpace(s) != "" {
		return map[string]any{"ref": strings.TrimSpace(s)}
	}
	return nil
}

func (s *Server) verifyRunnerBusSpoolControl(ctx context.Context, runnerMachineID, callerTaskID, callerAttemptID string, isSpoolReplay bool) (int, string, error) {
	st, code, err := s.verifyRunnerParentControl(ctx, runnerMachineID, callerTaskID, callerAttemptID)
	if err == nil || !isSpoolReplay {
		return st, code, err
	}
	// Spool replay grace: allow an authenticated Runner to drain bus_spool items generated
	// by an attempt that ran on THIS machine even if the attempt finished during Hub downtime.
	runnerMachineID = strings.TrimSpace(runnerMachineID)
	callerTaskID = strings.TrimSpace(callerTaskID)
	callerAttemptID = strings.TrimSpace(callerAttemptID)
	if runnerMachineID == "" || callerTaskID == "" || callerAttemptID == "" {
		return http.StatusForbidden, "ERR_FORBIDDEN", errors.New("callerTaskId, callerAttemptId, and authenticated runner machine are required")
	}
	task, tErr := s.store.GetTask(ctx, callerTaskID)
	if errors.Is(tErr, store.ErrNotFound) {
		return http.StatusNotFound, "ERR_TASK_NOT_FOUND", fmt.Errorf("caller task %s not found", callerTaskID)
	}
	if tErr != nil {
		return http.StatusInternalServerError, "ERR_TASK_LOOKUP", tErr
	}
	if task.ArchivedAt != nil || task.State == protocol.TaskStateCancelled {
		return http.StatusConflict, "ERR_TASK_ARCHIVED", fmt.Errorf("caller task %s is archived or cancelled", callerTaskID)
	}
	att, aErr := s.store.GetAttemptRecord(ctx, callerAttemptID)
	if errors.Is(aErr, store.ErrNotFound) {
		return http.StatusForbidden, "ERR_FORBIDDEN", fmt.Errorf("callerAttemptId %s not found", callerAttemptID)
	}
	if aErr != nil {
		return http.StatusInternalServerError, "ERR_ATTEMPT_LOOKUP", aErr
	}
	if att.TaskID != callerTaskID || att.MachineID != runnerMachineID {
		return http.StatusForbidden, "ERR_FORBIDDEN", errors.New("callerAttemptId does not match callerTaskId and runner machine")
	}
	return http.StatusOK, "", nil
}

type busFanoutTargetResult struct {
	TaskID       string `json:"task_id"`
	MailboxID    string `json:"mailbox_id"`
	Running      bool   `json:"running"`
	MsgID        string `json:"msg_id,omitempty"`
	WakeTicketID string `json:"wake_ticket_id,omitempty"`
	Deduplicated bool   `json:"deduplicated,omitempty"`
}

func (s *Server) executeBusFanout(
	ctx context.Context,
	selector, fromMailboxID string,
	env busMessageEnvelope,
	claimCheck map[string]any,
	hasExplicitClaimCheck bool,
	callerMeta json.RawMessage,
	body, priority, idempotencyKey string,
	wake bool,
	excludeTaskID string,
) (map[string]any, int, string, error) {
	targets, err := s.store.ListBusFanoutTasks(ctx, selector, excludeTaskID)
	if errors.Is(err, store.ErrInvalidInput) {
		return nil, http.StatusBadRequest, "ERR_INVALID_TARGET", err
	}
	if err != nil {
		return nil, http.StatusInternalServerError, "ERR_FANOUT_LOOKUP", err
	}

	targetIDs := make([]string, 0, len(targets))
	for _, t := range targets {
		targetIDs = append(targetIDs, t.TaskID)
	}

	// Only workspace-wide @all / @alls silent broadcasts publish onto shared announcements feeds
	// (with suppress_wake=true): @all writes workspace:announcements:top (preventing child sessions
	// from reading top-level-only announcements via bus_news) and @alls writes workspace:announcements.
	// Project-scoped (@proj:*) and tag-scoped (@tag:*) silent broadcasts stay strictly isolated as
	// no_wake direct messages on matched recipient mailboxes only.
	isWorkspaceWide := selector == "@all" || selector == "@alls"
	announcementTopic := ""
	announcementTitle := ""
	if !wake && isWorkspaceWide {
		if selector == "@all" {
			announcementTopic = busAnnouncementsTopTopicID
			announcementTitle = "Workspace Announcements (Top-Level)"
		} else {
			announcementTopic = busAnnouncementsTopicID
			announcementTitle = "Workspace Announcements"
		}
		dedup := strings.TrimSpace(idempotencyKey)
		if dedup == "" {
			dedup = fmt.Sprintf("fanout:%s:%s", selector, env.TraceID)
		}
		annPayload, _ := json.Marshal(map[string]any{
			"selector":        selector,
			"from_mailbox_id": fromMailboxID,
			"envelope":        env,
			"target_task_ids": targetIDs,
		})
		sev := "info"
		if strings.EqualFold(strings.TrimSpace(priority), "urgent") {
			sev = "urgent"
		}
		_ = s.bus.doJSON(ctx, nil, http.MethodPost, "/v1/events/ingest", busIngestEventRequest{
			TopicID:      announcementTopic,
			TopicKind:    "custom",
			TopicTitle:   announcementTitle,
			DedupKey:     dedup,
			Title:        fmt.Sprintf("Broadcast (%s)", selector),
			Summary:      body,
			Severity:     sev,
			Payload:      annPayload,
			SuppressWake: true,
		}, nil)
	}

	results := make([]busFanoutTargetResult, 0, len(targets))
	deliveredRunning := 0
	deliveredSilent := 0
	woken := 0
	activeTrue := true

	for _, target := range targets {
		if err := s.bus.SyncTaskFromStoreErr(ctx, target.TaskID); err != nil {
			return nil, http.StatusBadGateway, "ERR_BUS_UPSTREAM", err
		}
		mb := taskMailboxID(target.TaskID)
		running := strings.TrimSpace(target.ActiveAttemptID) != ""
		if !wake && isWorkspaceWide && !running && announcementTopic != "" {
			// Ensure idle targets of workspace-wide @all/@alls broadcasts can also inspect
			// the matching announcements topic via bus_news without overwriting existing subscription config.
			_ = s.bus.doJSON(ctx, nil, http.MethodPost, "/v1/subscriptions/upsert", busUpsertSubscriptionRequest{
				MailboxID:       mb,
				TopicID:         announcementTopic,
				TopicKind:       "custom",
				TopicTitle:      announcementTitle,
				WakeMode:        "never",
				Active:          &activeTrue,
				CreateIfMissing: true,
			}, nil)
		}
		targetIdem := ""
		if base := strings.TrimSpace(idempotencyKey); base != "" {
			targetIdem = base + ":" + target.TaskID
		}
		extra := map[string]any{
			"fanout_selector": selector,
		}
		noWake := !wake
		if noWake {
			extra["no_wake"] = true
		}
		if hasExplicitClaimCheck {
			extra["explicit_claim_check"] = true
		}
		metaRaw := mergeAuthoritativeBusMeta(callerMeta, env, claimCheck, extra)
		sayResp, err := s.bus.Say(ctx, busSayRequest{
			ToMailboxID:    mb,
			FromMailboxID:  fromMailboxID,
			Priority:       strings.TrimSpace(priority),
			Body:           body,
			Meta:           metaRaw,
			IdempotencyKey: targetIdem,
			NoWake:         noWake,
		})
		if err != nil {
			return nil, http.StatusBadGateway, "ERR_BUS_UPSTREAM", err
		}
		if wake && running && !sayResp.Deduplicated {
			s.maybeInjectBusMessageToRunningTask(
				ctx, target.TaskID, sayResp.Message,
				formatCompactBusSenderLabel(fromMailboxID, nil, metaRaw),
				hasExplicitClaimCheck, env.AutoHopCount, env.TraceID, noWake,
			)
		}
		if running {
			deliveredRunning++
		} else if wake && sayResp.WakeTicketID != "" {
			woken++
		} else {
			deliveredSilent++
		}
		results = append(results, busFanoutTargetResult{
			TaskID:       target.TaskID,
			MailboxID:    mb,
			Running:      running,
			MsgID:        sayResp.Message.MsgID,
			WakeTicketID: sayResp.WakeTicketID,
			Deduplicated: sayResp.Deduplicated,
		})
	}

	out := map[string]any{
		"fanout":            true,
		"selector":          selector,
		"wake":              wake,
		"matched":           len(targets),
		"delivered_running": deliveredRunning,
		"delivered_silent":  deliveredSilent,
		"woken":             woken,
		"targets":           results,
	}
	if announcementTopic != "" {
		out["announcement_topic"] = announcementTopic
	}
	return out, http.StatusOK, "", nil
}

type runnerDelegateBusSayRequest struct {
	End             bool            `json:"end,omitempty"`
	CallerTaskID    string          `json:"callerTaskId"`
	CallerAttemptID string          `json:"callerAttemptId"`
	To              string          `json:"to"`
	Body            string          `json:"body,omitempty"`
	Detail          string          `json:"detail,omitempty"`
	EditOf          string          `json:"edit_of,omitempty"`
	Spoken          string          `json:"spoken,omitempty"`
	ReplyTo         string          `json:"reply_to,omitempty"`
	Priority        string          `json:"priority,omitempty"`
	IdempotencyKey  string          `json:"idempotency_key,omitempty"`
	Wake            bool            `json:"wake,omitempty"`
	ClaimCheck      json.RawMessage `json:"claim_check,omitempty"`
	Meta            json.RawMessage `json:"meta,omitempty"`
}

func (s *Server) handleRunnerDelegateBusSay(w http.ResponseWriter, r *http.Request) {
	runnerMachineID := strings.TrimSpace(r.Header.Get("X-Orbit-Machine-Id"))
	isSpoolReplay := strings.TrimSpace(r.Header.Get("X-Orbit-Spool-Replay")) == "1"
	var req runnerDelegateBusSayRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 4<<20)).Decode(&req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_JSON", "invalid request body")
		return
	}
	req.CallerTaskID = strings.TrimSpace(req.CallerTaskID)
	req.CallerAttemptID = strings.TrimSpace(req.CallerAttemptID)
	if st, code, err := s.verifyRunnerBusSpoolControl(r.Context(), runnerMachineID, req.CallerTaskID, req.CallerAttemptID, isSpoolReplay); err != nil {
		writeAPIError(w, st, code, err.Error())
		return
	}
	req.To, _ = protocol.CanonicalBusSayReservedTarget(req.To)
	req.Body = strings.TrimSpace(req.Body)
	req.Detail = strings.TrimSpace(req.Detail)
	req.EditOf = strings.TrimSpace(req.EditOf)
	if req.To == "" {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_INPUT", "to is required")
		return
	}
	if req.End && req.To != "user" {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_INPUT", "end requires to=user")
		return
	}
	if req.EditOf != "" && req.To != "user" {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_INPUT", "edit_of requires to=user")
		return
	}
	if req.Detail != "" && req.To != "user" {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_INPUT", "detail requires to=user")
		return
	}
	if req.To == "user" {
		if req.Body == "" && req.Detail == "" {
			writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_INPUT", "body or detail is required")
			return
		}
	} else if req.Body == "" {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_INPUT", "to and body are required")
		return
	}
	// Case 1: Live mid-turn message to user -> either edit an earlier to="user" bus_say bubble in place,
	// correlate a reverse single-emoji reaction reply, or append EventACPMessageBatch (busReply).
	if req.To == "user" {
		replyTo := strings.TrimSpace(req.ReplyTo)
		trimmedSpoken := strings.TrimSpace(req.Spoken)
		if req.EditOf != "" {
			if replyTo != "" && !req.End && trimmedSpoken == "" && req.Detail == "" {
				if _, isSingleEmoji := protocol.ParseSingleReactionEmoji(req.Body); isSingleEmoji {
					origTargetID, matched, upErr := s.resolveReactionTargetForAgentReply(r.Context(), req.CallerTaskID, replyTo)
					if upErr != nil {
						writeBusUpstreamError(w, upErr)
						return
					}
					if matched && origTargetID != "" {
						writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_INPUT", "edit_of cannot be paired with single-emoji reverse reaction correlation")
						return
					}
				}
			}
			ev, origEventID, targetAttemptID, notifyEv, err := s.store.RecordBusSayToUserEditDetailAndNotify(
				r.Context(),
				req.CallerTaskID,
				req.CallerAttemptID,
				"agent:"+runnerMachineID,
				req.EditOf,
				req.Body,
				req.Detail,
				replyTo,
				req.IdempotencyKey,
				req.End,
				trimmedSpoken,
			)
			if errors.Is(err, store.ErrNotFound) {
				writeAPIError(w, http.StatusNotFound, "ERR_NOT_FOUND", err.Error())
				return
			}
			if errors.Is(err, store.ErrTaskArchived) {
				writeAPIError(w, http.StatusConflict, "ERR_TASK_ARCHIVED", err.Error())
				return
			}
			if errors.Is(err, store.ErrInvalidInput) {
				writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_INPUT", err.Error())
				return
			}
			if err != nil {
				writeAPIError(w, http.StatusInternalServerError, "ERR_BUS_SAY_USER_EDIT", err.Error())
				return
			}
			if notifyEv != nil {
				s.broker.Broadcast(ev, *notifyEv)
			} else {
				s.broker.Broadcast(ev)
			}
			s.writeDelegateJSONWithBusPiggyback(r.Context(), w, http.StatusOK, req.CallerTaskID, req.CallerAttemptID, map[string]any{
				"delivered":         "user",
				"event_id":          origEventID,
				"edit_of":           origEventID,
				"revision_event_id": ev.EventID,
				"seq":               ev.Seq,
				"task_id":           req.CallerTaskID,
				"attempt_id":        targetAttemptID,
			})
			return
		}
		if replyTo != "" && !req.End && trimmedSpoken == "" && req.Detail == "" {
			if emoji, isSingleEmoji := protocol.ParseSingleReactionEmoji(req.Body); isSingleEmoji {
				origTargetID, matched, upErr := s.resolveReactionTargetForAgentReply(r.Context(), req.CallerTaskID, replyTo)
				if upErr != nil {
					writeBusUpstreamError(w, upErr)
					return
				}
				if matched && origTargetID != "" {
					ev, err := s.store.RecordAgentReactionReply(
						r.Context(),
						req.CallerTaskID,
						req.CallerAttemptID,
						"agent:"+runnerMachineID,
						origTargetID,
						replyTo,
						emoji,
						req.IdempotencyKey,
					)
					if errors.Is(err, store.ErrNotFound) {
						writeAPIError(w, http.StatusNotFound, "ERR_TASK_NOT_FOUND", err.Error())
						return
					}
					if errors.Is(err, store.ErrTaskArchived) {
						writeAPIError(w, http.StatusConflict, "ERR_TASK_ARCHIVED", err.Error())
						return
					}
					if errors.Is(err, store.ErrInvalidInput) {
						writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_INPUT", err.Error())
						return
					}
					if err != nil {
						writeAPIError(w, http.StatusInternalServerError, "ERR_BUS_REACTION_REPLY", err.Error())
						return
					}
					s.broker.Broadcast(ev)
					s.writeDelegateJSONWithBusPiggyback(r.Context(), w, http.StatusOK, req.CallerTaskID, req.CallerAttemptID, map[string]any{
						"delivered":  "user_reaction",
						"event_id":   ev.EventID,
						"seq":        ev.Seq,
						"target_id":  origTargetID,
						"task_id":    req.CallerTaskID,
						"attempt_id": req.CallerAttemptID,
					})
					return
				}
			}
		}

		ev, notifyEv, err := s.store.RecordBusSayToUserDetailAndNotify(r.Context(), req.CallerTaskID, req.CallerAttemptID, "agent:"+runnerMachineID, req.Body, req.Detail, replyTo, req.IdempotencyKey, req.End, trimmedSpoken)
		if errors.Is(err, store.ErrNotFound) {
			writeAPIError(w, http.StatusNotFound, "ERR_TASK_NOT_FOUND", err.Error())
			return
		}
		if errors.Is(err, store.ErrTaskArchived) {
			writeAPIError(w, http.StatusConflict, "ERR_TASK_ARCHIVED", err.Error())
			return
		}
		if errors.Is(err, store.ErrInvalidInput) {
			writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_INPUT", err.Error())
			return
		}
		if err != nil {
			writeAPIError(w, http.StatusInternalServerError, "ERR_BUS_SAY_USER", err.Error())
			return
		}
		if notifyEv != nil {
			s.broker.Broadcast(ev, *notifyEv)
		} else {
			s.broker.Broadcast(ev)
		}
		s.writeDelegateJSONWithBusPiggyback(r.Context(), w, http.StatusOK, req.CallerTaskID, req.CallerAttemptID, map[string]any{
			"delivered":  "user",
			"event_id":   ev.EventID,
			"seq":        ev.Seq,
			"task_id":    req.CallerTaskID,
			"attempt_id": req.CallerAttemptID,
		})
		return
	}

	if !s.bus.Enabled() {
		writeAPIError(w, http.StatusServiceUnavailable, "ERR_BUS_UNAVAILABLE", errBusUnavailable.Error())
		return
	}

	callerTask, err := s.store.GetTask(r.Context(), req.CallerTaskID)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "ERR_TASK_LOOKUP", err.Error())
		return
	}

	// Build authoritative unforgeable envelope & Claim Check pointer.
	env := s.buildAuthoritativeTaskEnvelope(r.Context(), callerTask, true)
	claimCheck := parseClaimCheckInput(req.ClaimCheck)
	hasExplicitClaimCheck := len(claimCheck) > 0
	if claimCheck == nil {
		claimCheck = map[string]any{}
	}
	if _, ok := claimCheck["attempt_ref"]; !ok {
		claimCheck["attempt_ref"] = fmt.Sprintf("orbit://task/%s/attempt/%s", callerTask.TaskID, req.CallerAttemptID)
	}
	if _, ok := claimCheck["delivery_id"]; !ok && strings.TrimSpace(callerTask.LatestDeliveryID) != "" {
		claimCheck["delivery_id"] = strings.TrimSpace(callerTask.LatestDeliveryID)
	}

	// Case 2: Hierarchical fanout selectors (@all, @alls, @proj:*, @tag:*).
	if isFanoutBusSelector(req.To) {
		isHebi8 := callerTask.ProjectID == protocol.PAProjectID && strings.TrimSpace(callerTask.ParentTaskID) == ""
		if !isHebi8 {
			// Ordinary project/child sessions cannot broadcast globally (@all, @alls, @tag:*) or cross-project.
			if req.To == "@all" || req.To == "@alls" || strings.HasPrefix(req.To, "@tag:") || strings.TrimSpace(callerTask.ParentTaskID) != "" {
				writeAPIError(w, http.StatusForbidden, "ERR_FORBIDDEN", fmt.Sprintf("session %s is forbidden from global fanout %q (only human REST/CLI and Hebi8 may broadcast globally)", callerTask.TaskID, req.To))
				return
			}
			if strings.HasPrefix(req.To, "@proj:") {
				projTarget := strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(req.To, "@proj:"), ":alls"))
				if projTarget != callerTask.ProjectID {
					writeAPIError(w, http.StatusForbidden, "ERR_FORBIDDEN", fmt.Sprintf("session %s cannot fanout to another project %q", callerTask.TaskID, projTarget))
					return
				}
			}
		}
		if err := s.bus.SyncTaskFromStoreErr(r.Context(), callerTask.TaskID); err != nil {
			writeBusUpstreamError(w, err)
			return
		}
		fanoutResp, st, code, fErr := s.executeBusFanout(
			r.Context(), req.To, taskMailboxID(callerTask.TaskID),
			env, claimCheck, hasExplicitClaimCheck, req.Meta,
			req.Body, req.Priority, req.IdempotencyKey, req.Wake, callerTask.TaskID,
		)
		if fErr != nil {
			writeAPIError(w, st, code, fErr.Error())
			return
		}
		s.writeDelegateJSONWithBusPiggyback(r.Context(), w, http.StatusOK, req.CallerTaskID, req.CallerAttemptID, fanoutResp)
		return
	}

	// Case 3: "@root", "@parent", or "tsk_..." / "task:tsk_..."
	targetTask, isRootLoop, st, code, err := s.resolveDelegateBusTarget(r.Context(), callerTask, req.To, req.Priority)
	if err != nil {
		writeAPIError(w, st, code, err.Error())
		return
	}

	if err := s.bus.SyncTaskFromStoreErr(r.Context(), callerTask.TaskID); err != nil {
		writeBusUpstreamError(w, err)
		return
	}
	if err := s.bus.SyncTaskFromStoreErr(r.Context(), targetTask.TaskID); err != nil {
		writeBusUpstreamError(w, err)
		return
	}

	effPriority := strings.TrimSpace(req.Priority)
	noWake := false
	extraMeta := map[string]any{}

	if isRootLoop {
		effPriority = "urgent"
		// Automatically activate bidirectional root_return edge so Root/Hebi8 can reply directly to this leaf.
		if _, eErr := s.store.EnsureActiveWakeupEdge(
			r.Context(), targetTask.TaskID, callerTask.TaskID,
			"root_return", "bidirectional", false, "{}",
		); eErr != nil {
			writeAPIError(w, http.StatusInternalServerError, "ERR_WAKEUP_EDGE", eErr.Error())
			return
		}
		extraMeta["root_loop"] = true
		extraMeta["leaf_task_id"] = callerTask.TaskID
	} else if callerTask.ParentTaskID != "" && targetTask.TaskID == callerTask.ParentTaskID && !strings.EqualFold(effPriority, "urgent") {
		// While a leaf has an unlocked review_gate or active outgoing pipeline edge, normal progress
		// messages to @parent land silently (no_wake=true); only urgent messages bypass the gate.
		if locked, lErr := s.store.TaskHasLockedParentBypassGate(r.Context(), callerTask.TaskID); lErr == nil && locked {
			noWake = true
			extraMeta["no_wake"] = true
		}
	}

	if hasExplicitClaimCheck {
		extraMeta["explicit_claim_check"] = true
	}
	metaRaw := mergeAuthoritativeBusMeta(req.Meta, env, claimCheck, extraMeta)
	sayResp, err := s.bus.Say(r.Context(), busSayRequest{
		ToMailboxID:    taskMailboxID(targetTask.TaskID),
		FromMailboxID:  taskMailboxID(callerTask.TaskID),
		ReplyToMsgID:   strings.TrimSpace(req.ReplyTo),
		Priority:       effPriority,
		Body:           req.Body,
		Meta:           metaRaw,
		IdempotencyKey: strings.TrimSpace(req.IdempotencyKey),
		NoWake:         noWake,
	})
	if err != nil {
		writeBusUpstreamError(w, err)
		return
	}

	if !noWake && !sayResp.Deduplicated && targetTask.TaskID != callerTask.TaskID {
		s.maybeInjectBusMessageToRunningTask(
			r.Context(), targetTask.TaskID, sayResp.Message,
			formatCompactBusSenderLabel(taskMailboxID(callerTask.TaskID), &callerTask, metaRaw),
			hasExplicitClaimCheck, env.AutoHopCount, env.TraceID, noWake,
		)
	}

	// Record outbound communication rail on sender timeline.
	if targetTask.TaskID != callerTask.TaskID && !sayResp.Deduplicated {
		rel := inferBusRelation(callerTask, targetTask)
		if isRootLoop {
			rel = "root"
		}
		if ev, rErr := s.store.RecordDelegationSent(r.Context(), store.RecordDelegationSentParams{
			SenderTaskID:    callerTask.TaskID,
			SenderAttemptID: req.CallerAttemptID,
			TargetTaskID:    targetTask.TaskID,
			Relation:        rel,
			Mode:            protocol.FollowupModeQueue,
			Summary:         req.Body,
			ActorID:         "agent:" + runnerMachineID,
		}); rErr == nil {
			s.broker.Broadcast(ev)
		}
	}

	s.writeDelegateJSONWithBusPiggyback(r.Context(), w, http.StatusOK, req.CallerTaskID, req.CallerAttemptID, sayResp)
}

type runnerDelegateBusNewsRequest struct {
	CallerTaskID    string `json:"callerTaskId"`
	CallerAttemptID string `json:"callerAttemptId"`
	TopicID         string `json:"topic_id,omitempty"`
	Limit           int    `json:"limit,omitempty"`
	Peek            bool   `json:"peek,omitempty"`
}

func (s *Server) handleRunnerDelegateBusNews(w http.ResponseWriter, r *http.Request) {
	runnerMachineID := strings.TrimSpace(r.Header.Get("X-Orbit-Machine-Id"))
	var req runnerDelegateBusNewsRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 4<<20)).Decode(&req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_JSON", "invalid request body")
		return
	}
	req.CallerTaskID = strings.TrimSpace(req.CallerTaskID)
	req.CallerAttemptID = strings.TrimSpace(req.CallerAttemptID)
	if st, code, err := s.verifyRunnerParentControl(r.Context(), runnerMachineID, req.CallerTaskID, req.CallerAttemptID); err != nil {
		writeAPIError(w, st, code, err.Error())
		return
	}
	if !s.bus.Enabled() {
		writeAPIError(w, http.StatusServiceUnavailable, "ERR_BUS_UNAVAILABLE", errBusUnavailable.Error())
		return
	}

	resp, err := s.bus.PullNews(r.Context(), busPullNewsRequest{
		MailboxID: taskMailboxID(req.CallerTaskID),
		TopicID:   strings.TrimSpace(req.TopicID),
		Limit:     req.Limit,
		Peek:      req.Peek,
	})
	if err != nil {
		writeBusUpstreamError(w, err)
		return
	}
	s.writeDelegateJSONWithBusPiggyback(r.Context(), w, http.StatusOK, req.CallerTaskID, req.CallerAttemptID, resp)
}

type runnerDelegateBusSubscribeRequest struct {
	CallerTaskID    string `json:"callerTaskId"`
	CallerAttemptID string `json:"callerAttemptId"`
	Action          string `json:"action"`
	TopicID         string `json:"topic_id,omitempty"`
	TopicKind       string `json:"topic_kind,omitempty"`
	FeedURL         string `json:"feed_url,omitempty"`
	PollIntervalSec int    `json:"poll_interval_sec,omitempty"`
	WakeMode        string `json:"wake_mode,omitempty"`
	WakeFilter      string `json:"wake_filter,omitempty"`
	Title           string `json:"title,omitempty"`
	Summary         string `json:"summary,omitempty"`
	URL             string `json:"url,omitempty"`
	Severity        string `json:"severity,omitempty"`
	DedupKey        string `json:"dedup_key,omitempty"`
}

func (s *Server) handleRunnerDelegateBusSubscribe(w http.ResponseWriter, r *http.Request) {
	runnerMachineID := strings.TrimSpace(r.Header.Get("X-Orbit-Machine-Id"))
	isSpoolReplay := strings.TrimSpace(r.Header.Get("X-Orbit-Spool-Replay")) == "1"
	var req runnerDelegateBusSubscribeRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 4<<20)).Decode(&req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_JSON", "invalid request body")
		return
	}
	req.CallerTaskID = strings.TrimSpace(req.CallerTaskID)
	req.CallerAttemptID = strings.TrimSpace(req.CallerAttemptID)
	if st, code, err := s.verifyRunnerBusSpoolControl(r.Context(), runnerMachineID, req.CallerTaskID, req.CallerAttemptID, isSpoolReplay); err != nil {
		writeAPIError(w, st, code, err.Error())
		return
	}
	if !s.bus.Enabled() {
		writeAPIError(w, http.StatusServiceUnavailable, "ERR_BUS_UNAVAILABLE", errBusUnavailable.Error())
		return
	}

	callerTask, err := s.store.GetTask(r.Context(), req.CallerTaskID)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "ERR_TASK_LOOKUP", err.Error())
		return
	}
	mailboxID := taskMailboxID(req.CallerTaskID)
	action := strings.TrimSpace(req.Action)

	var out any
	switch action {
	case "list":
		q := url.Values{}
		q.Set("mailbox_id", mailboxID)
		var resp map[string]any
		if err := s.bus.doJSON(r.Context(), nil, http.MethodGet, "/v1/subscriptions/list?"+q.Encode(), nil, &resp); err != nil {
			writeBusUpstreamError(w, err)
			return
		}
		out = resp

	case "subscribe":
		if strings.TrimSpace(req.TopicID) == "" {
			writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_INPUT", "topic_id is required for action=subscribe")
			return
		}
		if err := s.bus.SyncTaskFromStoreErr(r.Context(), callerTask.TaskID); err != nil {
			writeBusUpstreamError(w, err)
			return
		}
		active := true
		var resp map[string]any
		if err := s.bus.doJSON(r.Context(), nil, http.MethodPost, "/v1/subscriptions/upsert", busUpsertSubscriptionRequest{
			MailboxID:  mailboxID,
			TopicID:    strings.TrimSpace(req.TopicID),
			TopicKind:  strings.TrimSpace(req.TopicKind),
			TopicTitle: strings.TrimSpace(req.Title),
			WakeMode:   strings.TrimSpace(req.WakeMode),
			WakeFilter: strings.TrimSpace(req.WakeFilter),
			Active:     &active,
		}, &resp); err != nil {
			writeBusUpstreamError(w, err)
			return
		}
		out = resp

	case "unsubscribe":
		if strings.TrimSpace(req.TopicID) == "" {
			writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_INPUT", "topic_id is required for action=unsubscribe")
			return
		}
		if err := s.bus.doJSON(r.Context(), nil, http.MethodPost, "/v1/subscriptions/delete", busDeleteSubscriptionRequest{
			MailboxID: mailboxID,
			TopicID:   strings.TrimSpace(req.TopicID),
		}, nil); err != nil {
			writeBusUpstreamError(w, err)
			return
		}
		out = map[string]any{"ok": true, "topic_id": strings.TrimSpace(req.TopicID)}

	case "add_rss":
		if strings.TrimSpace(req.FeedURL) == "" {
			writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_INPUT", "feed_url is required for action=add_rss")
			return
		}
		if err := s.bus.SyncTaskFromStoreErr(r.Context(), callerTask.TaskID); err != nil {
			writeBusUpstreamError(w, err)
			return
		}
		var resp map[string]any
		if err := s.bus.doJSON(r.Context(), nil, http.MethodPost, "/v1/rss/upsert", busUpsertRSSSourceRequest{
			FeedURL:            strings.TrimSpace(req.FeedURL),
			Title:              strings.TrimSpace(req.Title),
			PollIntervalSec:    req.PollIntervalSec,
			SubscribeMailboxID: mailboxID,
			WakeMode:           strings.TrimSpace(req.WakeMode),
			WakeFilter:         strings.TrimSpace(req.WakeFilter),
		}, &resp); err != nil {
			writeBusUpstreamError(w, err)
			return
		}
		out = resp

	case "post_topic":
		if strings.TrimSpace(req.TopicID) == "" {
			writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_INPUT", "topic_id is required for action=post_topic")
			return
		}
		if strings.TrimSpace(req.Title) == "" && strings.TrimSpace(req.Summary) == "" {
			writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_INPUT", "title or summary is required for action=post_topic")
			return
		}
		payloadRaw, _ := json.Marshal(map[string]any{"author_mailbox_id": mailboxID})
		var resp map[string]any
		if err := s.bus.doJSON(r.Context(), nil, http.MethodPost, "/v1/events/ingest", busIngestEventRequest{
			TopicID:   strings.TrimSpace(req.TopicID),
			TopicKind: strings.TrimSpace(req.TopicKind),
			DedupKey:  strings.TrimSpace(req.DedupKey),
			Title:     strings.TrimSpace(req.Title),
			Summary:   strings.TrimSpace(req.Summary),
			URL:       strings.TrimSpace(req.URL),
			Severity:  strings.TrimSpace(req.Severity),
			Payload:   payloadRaw,
		}, &resp); err != nil {
			writeBusUpstreamError(w, err)
			return
		}
		out = resp

	default:
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_ACTION", fmt.Sprintf("invalid bus_subscribe action %q", action))
		return
	}

	s.writeDelegateJSONWithBusPiggyback(r.Context(), w, http.StatusOK, req.CallerTaskID, req.CallerAttemptID, out)
}

type runnerDelegateBusScheduleRequest struct {
	CallerTaskID    string          `json:"callerTaskId"`
	CallerAttemptID string          `json:"callerAttemptId"`
	Action          string          `json:"action"`
	ScheduleID      string          `json:"schedule_id,omitempty"`
	IdempotencyKey  string          `json:"idempotency_key,omitempty"`
	TargetKind      string          `json:"target_kind,omitempty"`
	TargetID        string          `json:"target_id,omitempty"`
	RuleKind        string          `json:"rule_kind,omitempty"`
	DelaySec        *int            `json:"delay_sec,omitempty"`
	RunAt           string          `json:"run_at,omitempty"`
	IntervalSec     *int            `json:"interval_sec,omitempty"`
	CronExpr        string          `json:"cron_expr,omitempty"`
	Timezone        string          `json:"timezone,omitempty"`
	Priority        string          `json:"priority,omitempty"`
	Title           string          `json:"title,omitempty"`
	Body            string          `json:"body,omitempty"`
	Meta            json.RawMessage `json:"meta,omitempty"`
	MaxRuns         int             `json:"max_runs,omitempty"`
}

func (s *Server) handleRunnerDelegateBusSchedule(w http.ResponseWriter, r *http.Request) {
	runnerMachineID := strings.TrimSpace(r.Header.Get("X-Orbit-Machine-Id"))
	isSpoolReplay := strings.TrimSpace(r.Header.Get("X-Orbit-Spool-Replay")) == "1"
	var req runnerDelegateBusScheduleRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 4<<20)).Decode(&req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_JSON", "invalid request body")
		return
	}
	req.CallerTaskID = strings.TrimSpace(req.CallerTaskID)
	req.CallerAttemptID = strings.TrimSpace(req.CallerAttemptID)
	if st, code, err := s.verifyRunnerBusSpoolControl(r.Context(), runnerMachineID, req.CallerTaskID, req.CallerAttemptID, isSpoolReplay); err != nil {
		writeAPIError(w, st, code, err.Error())
		return
	}
	if !s.bus.Enabled() {
		writeAPIError(w, http.StatusServiceUnavailable, "ERR_BUS_UNAVAILABLE", errBusUnavailable.Error())
		return
	}

	callerTask, err := s.store.GetTask(r.Context(), req.CallerTaskID)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "ERR_TASK_LOOKUP", err.Error())
		return
	}
	mailboxID := taskMailboxID(req.CallerTaskID)
	action := strings.TrimSpace(req.Action)

	var out any
	switch action {
	case "list":
		q := url.Values{}
		q.Set("owner_mailbox_id", mailboxID)
		q.Set("state", "active")
		var resp map[string]any
		if err := s.bus.doJSON(r.Context(), nil, http.MethodGet, "/v1/schedules/list?"+q.Encode(), nil, &resp); err != nil {
			writeBusUpstreamError(w, err)
			return
		}
		out = resp

	case "cancel":
		if strings.TrimSpace(req.ScheduleID) == "" {
			writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_INPUT", "schedule_id is required for action=cancel")
			return
		}
		var resp map[string]any
		if err := s.bus.doJSON(r.Context(), nil, http.MethodPost, "/v1/schedules/cancel", busCancelScheduleRequest{
			ScheduleID:     strings.TrimSpace(req.ScheduleID),
			OwnerMailboxID: mailboxID,
		}, &resp); err != nil {
			writeBusUpstreamError(w, err)
			return
		}
		out = resp

	case "create":
		if err := s.bus.SyncTaskFromStoreErr(r.Context(), callerTask.TaskID); err != nil {
			writeBusUpstreamError(w, err)
			return
		}
		targetKind := strings.TrimSpace(req.TargetKind)
		if targetKind == "" {
			targetKind = "direct"
		}
		targetID := strings.TrimSpace(req.TargetID)
		var metaRaw json.RawMessage
		if targetKind == "direct" {
			if targetID == "" {
				targetID = mailboxID
			} else if projID, isSpawn := parseSpawnMailboxID(targetID); isSpawn {
				if strings.TrimSpace(callerTask.ParentTaskID) != "" {
					writeAPIError(w, http.StatusForbidden, "ERR_FORBIDDEN", "child sessions cannot schedule spawn:<projectId>")
					return
				}
				if _, st, code, sErr := s.ensureBusSpawnMailbox(r.Context(), projID); sErr != nil {
					writeAPIError(w, st, code, sErr.Error())
					return
				}
				targetID = spawnMailboxID(projID)
			} else if targetID != "user" {
				targetTask, _, st, code, tErr := s.resolveDelegateBusTarget(r.Context(), callerTask, targetID, req.Priority)
				if tErr != nil {
					writeAPIError(w, st, code, tErr.Error())
					return
				}
				if err := s.bus.SyncTaskFromStoreErr(r.Context(), targetTask.TaskID); err != nil {
					writeBusUpstreamError(w, err)
					return
				}
				targetID = taskMailboxID(targetTask.TaskID)
			}
			// Inject authoritative sender envelope & hop lineage on agent-created direct schedules.
			env := s.buildAuthoritativeTaskEnvelope(r.Context(), callerTask, true)
			claimCheck := map[string]any{
				"attempt_ref": fmt.Sprintf("orbit://task/%s/attempt/%s", callerTask.TaskID, req.CallerAttemptID),
			}
			if strings.TrimSpace(callerTask.LatestDeliveryID) != "" {
				claimCheck["delivery_id"] = strings.TrimSpace(callerTask.LatestDeliveryID)
			}
			metaRaw = mergeAuthoritativeBusMeta(req.Meta, env, claimCheck, nil)
		}
		var resp map[string]any
		if err := s.bus.doJSON(r.Context(), nil, http.MethodPost, "/v1/schedules/create", busCreateScheduleRequest{
			ScheduleID:     strings.TrimSpace(req.ScheduleID),
			IdempotencyKey: strings.TrimSpace(req.IdempotencyKey),
			OwnerMailboxID: mailboxID,
			TargetKind:     targetKind,
			TargetID:       targetID,
			RuleKind:       strings.TrimSpace(req.RuleKind),
			DelaySec:       req.DelaySec,
			RunAt:          strings.TrimSpace(req.RunAt),
			IntervalSec:    req.IntervalSec,
			CronExpr:       strings.TrimSpace(req.CronExpr),
			Timezone:       strings.TrimSpace(req.Timezone),
			Priority:       strings.TrimSpace(req.Priority),
			Title:          strings.TrimSpace(req.Title),
			Body:           req.Body,
			Meta:           metaRaw,
			MaxRuns:        req.MaxRuns,
		}, &resp); err != nil {
			writeBusUpstreamError(w, err)
			return
		}
		out = resp

	default:
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_ACTION", fmt.Sprintf("invalid bus_schedule action %q", action))
		return
	}

	s.writeDelegateJSONWithBusPiggyback(r.Context(), w, http.StatusOK, req.CallerTaskID, req.CallerAttemptID, out)
}

type runnerDelegateBusHookCheckRequest struct {
	CallerTaskID    string `json:"callerTaskId"`
	CallerAttemptID string `json:"callerAttemptId"`
	Peek            bool   `json:"peek,omitempty"`
}

func (s *Server) handleRunnerDelegateBusHookCheck(w http.ResponseWriter, r *http.Request) {
	runnerMachineID := strings.TrimSpace(r.Header.Get("X-Orbit-Machine-Id"))
	var req runnerDelegateBusHookCheckRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_JSON", "invalid request body")
		return
	}
	req.CallerTaskID = strings.TrimSpace(req.CallerTaskID)
	req.CallerAttemptID = strings.TrimSpace(req.CallerAttemptID)
	if st, code, err := s.verifyRunnerParentControl(r.Context(), runnerMachineID, req.CallerTaskID, req.CallerAttemptID); err != nil {
		writeAPIError(w, st, code, err.Error())
		return
	}
	if !s.bus.Enabled() {
		writeJSON(w, http.StatusOK, busHookCheckResponse{
			MailboxID: taskMailboxID(req.CallerTaskID),
		})
		return
	}

	resp, err := s.reconcileBusHookCheck(r.Context(), req.CallerTaskID, req.CallerAttemptID, req.Peek)
	if err != nil {
		writeBusUpstreamError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

// --- Authenticated REST API (/api/v1/bus/*) ---

func (s *Server) ensureRestBusMailboxIfTask(ctx context.Context, rawID string) (string, int, string, error) {
	trimmed := strings.TrimSpace(rawID)
	if trimmed == "" {
		return "", http.StatusOK, "", nil
	}
	if projID, isSpawn := parseSpawnMailboxID(trimmed); isSpawn {
		if _, st, code, err := s.ensureBusSpawnMailbox(ctx, projID); err != nil {
			return "", st, code, err
		}
		return spawnMailboxID(projID), http.StatusOK, "", nil
	}
	if taskID, isTask := parseTaskMailboxID(trimmed); isTask {
		task, err := s.store.GetTask(ctx, taskID)
		if errors.Is(err, store.ErrNotFound) {
			return "", http.StatusNotFound, "ERR_TASK_NOT_FOUND", fmt.Errorf("task %s not found", taskID)
		}
		if err != nil {
			return "", http.StatusInternalServerError, "ERR_TASK_LOOKUP", err
		}
		if task.ArchivedAt != nil {
			return "", http.StatusConflict, "ERR_TASK_ARCHIVED", fmt.Errorf("task %s is archived", taskID)
		}
		if err := s.bus.SyncTaskFromStoreErr(ctx, task.TaskID); err != nil {
			st := http.StatusBadGateway
			var apiErr *busAPIError
			if errors.As(err, &apiErr) && apiErr.StatusCode >= 400 && apiErr.StatusCode <= 599 {
				st = apiErr.StatusCode
			}
			return "", st, "ERR_BUS_UPSTREAM", err
		}
		return taskMailboxID(task.TaskID), http.StatusOK, "", nil
	}
	return trimmed, http.StatusOK, "", nil
}

func (s *Server) proxyBusRawResponse(w http.ResponseWriter, status int, data []byte, err error) {
	if err != nil {
		writeBusUpstreamError(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(data)
}

func (s *Server) handleBusStatus(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.bus.Status(r.Context()))
}

func (s *Server) handleBusSay(w http.ResponseWriter, r *http.Request) {
	if !s.bus.Enabled() {
		writeAPIError(w, http.StatusServiceUnavailable, "ERR_BUS_UNAVAILABLE", errBusUnavailable.Error())
		return
	}
	var req struct {
		To             string          `json:"to"`
		ToMailboxID    string          `json:"to_mailbox_id"`
		From           string          `json:"from"`
		FromMailboxID  string          `json:"from_mailbox_id"`
		ReplyTo        string          `json:"reply_to"`
		ReplyToMsgID   string          `json:"reply_to_msg_id"`
		Priority       string          `json:"priority"`
		Body           string          `json:"body"`
		Meta           json.RawMessage `json:"meta,omitempty"`
		ClaimCheck     json.RawMessage `json:"claim_check,omitempty"`
		Wake           bool            `json:"wake,omitempty"`
		IdempotencyKey string          `json:"idempotency_key,omitempty"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4<<20)).Decode(&req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_JSON", "invalid request body")
		return
	}
	toRaw := strings.TrimSpace(req.ToMailboxID)
	if toRaw == "" {
		toRaw = strings.TrimSpace(req.To)
	}
	bodyText := strings.TrimSpace(req.Body)
	if toRaw == "" || bodyText == "" {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_INPUT", "to and body are required")
		return
	}

	fromRaw := strings.TrimSpace(req.FromMailboxID)
	if fromRaw == "" {
		fromRaw = strings.TrimSpace(req.From)
	}
	if fromRaw == "" {
		fromRaw = actorFromContext(r.Context())
	}
	if fromRaw == "" {
		fromRaw = "user"
	}
	var env busMessageEnvelope
	if tid, isTask := parseTaskMailboxID(fromRaw); isTask {
		fromRaw = taskMailboxID(tid)
		if senderTask, gErr := s.store.GetTask(r.Context(), tid); gErr == nil {
			env = s.buildAuthoritativeTaskEnvelope(r.Context(), senderTask, false)
			// Human REST/CLI trigger always resets auto_hop_count to 0.
			if actorKindFromContext(r.Context()) == protocol.ActorHuman {
				env.AutoHopCount = 0
			}
		} else {
			env = s.buildAuthoritativeActorEnvelope(actorKindFromContext(r.Context()))
		}
	} else {
		env = s.buildAuthoritativeActorEnvelope(actorKindFromContext(r.Context()))
	}
	claimCheck := parseClaimCheckInput(req.ClaimCheck)
	hasExplicitClaimCheck := len(claimCheck) > 0

	if isFanoutBusSelector(toRaw) {
		fanoutResp, st, code, fErr := s.executeBusFanout(
			r.Context(), toRaw, fromRaw, env, claimCheck, hasExplicitClaimCheck, req.Meta,
			bodyText, req.Priority, req.IdempotencyKey, req.Wake, "",
		)
		if fErr != nil {
			writeAPIError(w, st, code, fErr.Error())
			return
		}
		writeJSON(w, http.StatusOK, fanoutResp)
		return
	}

	toResolved, st, code, err := s.ensureRestBusMailboxIfTask(r.Context(), toRaw)
	if err != nil {
		writeAPIError(w, st, code, err.Error())
		return
	}
	replyTo := strings.TrimSpace(req.ReplyToMsgID)
	if replyTo == "" {
		replyTo = strings.TrimSpace(req.ReplyTo)
	}
	var extraRestMeta map[string]any
	if hasExplicitClaimCheck {
		extraRestMeta = map[string]any{"explicit_claim_check": true}
	}
	metaRaw := mergeAuthoritativeBusMeta(req.Meta, env, claimCheck, extraRestMeta)

	status, data, err := s.bus.doRawJSON(r.Context(), http.MethodPost, "/v1/messages/say", busSayRequest{
		ToMailboxID:    toResolved,
		FromMailboxID:  fromRaw,
		ReplyToMsgID:   replyTo,
		Priority:       strings.TrimSpace(req.Priority),
		Body:           bodyText,
		Meta:           metaRaw,
		IdempotencyKey: strings.TrimSpace(req.IdempotencyKey),
	})
	if err == nil && status >= 200 && status < 300 {
		if targetTaskID, isTask := parseTaskMailboxID(toResolved); isTask {
			var sayResp busSayResponse
			if json.Unmarshal(data, &sayResp) == nil && !sayResp.Deduplicated {
				s.maybeInjectBusMessageToRunningTask(
					r.Context(), targetTaskID, sayResp.Message,
					formatCompactBusSenderLabel(fromRaw, nil, metaRaw),
					hasExplicitClaimCheck, env.AutoHopCount, env.TraceID, false,
				)
			}
		}
	}
	s.proxyBusRawResponse(w, status, data, err)
}

func (s *Server) handleBusGetPresence(w http.ResponseWriter, r *http.Request) {
	presence, err := s.store.GetWorkspacePresence(r.Context())
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "ERR_PRESENCE_GET", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, presence)
}

func (s *Server) handleBusSetPresence(w http.ResponseWriter, r *http.Request) {
	var req protocol.UpdateWorkspacePresenceRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_JSON", "invalid request body")
		return
	}
	presence, ev, err := s.store.SetWorkspacePresenceWithEvent(r.Context(), req.Status, req.Note, actorKindFromContext(r.Context()), actorFromContext(r.Context()))
	if errors.Is(err, store.ErrInvalidInput) {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_INPUT", err.Error())
		return
	}
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "ERR_PRESENCE_SET", err.Error())
		return
	}
	if ev != nil {
		s.broker.Broadcast(*ev)
	}
	// Publish retained workspace presence event onto workspace:presence feed topic
	// (strictly passive feed_item; NEVER wakes any idle session).
	if s.bus.Enabled() && presence.Status != protocol.WorkspacePresenceOnline {
		payloadRaw, _ := json.Marshal(presence)
		_ = s.bus.doJSON(r.Context(), nil, http.MethodPost, "/v1/events/ingest", busIngestEventRequest{
			TopicID:      busPresenceTopicID,
			TopicKind:    "custom",
			TopicTitle:   "Workspace Presence",
			DedupKey:     fmt.Sprintf("presence:%d:%s", presence.UpdatedAt, presence.Status),
			Title:        fmt.Sprintf("Owner Presence: %s", presence.Status),
			Summary:      presence.Note,
			Severity:     "info",
			Payload:      payloadRaw,
			SuppressWake: true,
		}, nil)
	}
	// Re-evaluate armed multi-condition wake_gates whenever owner presence transitions (e.g. sleeping -> online).
	_, _ = s.evaluateWakeGatesForPresence(r.Context(), presence.Status)
	writeJSON(w, http.StatusOK, presence)
}

func (s *Server) handleBusRead(w http.ResponseWriter, r *http.Request) {
	if !s.bus.Enabled() {
		writeAPIError(w, http.StatusServiceUnavailable, "ERR_BUS_UNAVAILABLE", errBusUnavailable.Error())
		return
	}
	var req struct {
		MailboxID   string `json:"mailbox_id"`
		TaskID      string `json:"task_id"`
		Limit       int    `json:"limit,omitempty"`
		IncludeRead bool   `json:"include_read,omitempty"`
		MsgID       string `json:"msg_id,omitempty"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_JSON", "invalid request body")
		return
	}
	mb := strings.TrimSpace(req.MailboxID)
	if mb == "" && strings.TrimSpace(req.TaskID) != "" {
		mb = taskMailboxID(req.TaskID)
	} else if tid, isTask := parseTaskMailboxID(mb); isTask {
		mb = taskMailboxID(tid)
	}
	if mb == "" {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_INPUT", "mailbox_id (or task_id) is required")
		return
	}
	if tid, isTask := parseTaskMailboxID(mb); isTask {
		unlockMailbox := s.bus.lockTaskMailbox(tid)
		defer unlockMailbox()
	}
	status, data, err := s.bus.doRawJSON(r.Context(), http.MethodPost, "/v1/messages/read", busReadMessagesRequest{
		MailboxID:   mb,
		Limit:       req.Limit,
		IncludeRead: req.IncludeRead,
		MsgID:       strings.TrimSpace(req.MsgID),
	})
	s.proxyBusRawResponse(w, status, data, err)
}

func (s *Server) handleBusNews(w http.ResponseWriter, r *http.Request) {
	if !s.bus.Enabled() {
		writeAPIError(w, http.StatusServiceUnavailable, "ERR_BUS_UNAVAILABLE", errBusUnavailable.Error())
		return
	}
	var req struct {
		MailboxID string `json:"mailbox_id"`
		TaskID    string `json:"task_id"`
		TopicID   string `json:"topic_id,omitempty"`
		Limit     int    `json:"limit,omitempty"`
		Peek      bool   `json:"peek,omitempty"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_JSON", "invalid request body")
		return
	}
	mb := strings.TrimSpace(req.MailboxID)
	if mb == "" && strings.TrimSpace(req.TaskID) != "" {
		mb = taskMailboxID(req.TaskID)
	} else if tid, isTask := parseTaskMailboxID(mb); isTask {
		mb = taskMailboxID(tid)
	}
	if mb == "" {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_INPUT", "mailbox_id (or task_id) is required")
		return
	}
	status, data, err := s.bus.doRawJSON(r.Context(), http.MethodPost, "/v1/news/pull", busPullNewsRequest{
		MailboxID: mb,
		TopicID:   strings.TrimSpace(req.TopicID),
		Limit:     req.Limit,
		Peek:      req.Peek,
	})
	s.proxyBusRawResponse(w, status, data, err)
}

func (s *Server) handleBusSubscribe(w http.ResponseWriter, r *http.Request) {
	if !s.bus.Enabled() {
		writeAPIError(w, http.StatusServiceUnavailable, "ERR_BUS_UNAVAILABLE", errBusUnavailable.Error())
		return
	}
	var req struct {
		Action          string `json:"action"`
		MailboxID       string `json:"mailbox_id"`
		TaskID          string `json:"task_id"`
		TopicID         string `json:"topic_id"`
		TopicKind       string `json:"topic_kind"`
		TopicTitle      string `json:"topic_title"`
		Title           string `json:"title"`
		WakeMode        string `json:"wake_mode"`
		WakeFilter      string `json:"wake_filter"`
		IncludeInactive bool   `json:"include_inactive"`
		FeedURL         string `json:"feed_url"`
		PollIntervalSec int    `json:"poll_interval_sec"`
		Summary         string `json:"summary"`
		DedupKey        string `json:"dedup_key"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_JSON", "invalid request body")
		return
	}
	mbRaw := strings.TrimSpace(req.MailboxID)
	if mbRaw == "" && strings.TrimSpace(req.TaskID) != "" {
		mbRaw = taskMailboxID(req.TaskID)
	}
	action := strings.TrimSpace(req.Action)
	if action == "" {
		action = "subscribe"
	}

	switch action {
	case "list":
		mb := mbRaw
		if tid, isTask := parseTaskMailboxID(mb); isTask {
			mb = taskMailboxID(tid)
		}
		q := url.Values{}
		if mb != "" {
			q.Set("mailbox_id", mb)
		}
		if req.IncludeInactive {
			q.Set("include_inactive", "1")
		}
		status, data, err := s.bus.doRawJSON(r.Context(), http.MethodGet, "/v1/subscriptions/list?"+q.Encode(), nil)
		s.proxyBusRawResponse(w, status, data, err)

	case "unsubscribe", "delete":
		mb := mbRaw
		if tid, isTask := parseTaskMailboxID(mb); isTask {
			mb = taskMailboxID(tid)
		}
		status, data, err := s.bus.doRawJSON(r.Context(), http.MethodPost, "/v1/subscriptions/delete", busDeleteSubscriptionRequest{
			MailboxID: mb,
			TopicID:   strings.TrimSpace(req.TopicID),
		})
		s.proxyBusRawResponse(w, status, data, err)

	case "subscribe", "upsert":
		mbResolved, st, code, err := s.ensureRestBusMailboxIfTask(r.Context(), mbRaw)
		if err != nil {
			writeAPIError(w, st, code, err.Error())
			return
		}
		title := strings.TrimSpace(req.TopicTitle)
		if title == "" {
			title = strings.TrimSpace(req.Title)
		}
		active := true
		status, data, err := s.bus.doRawJSON(r.Context(), http.MethodPost, "/v1/subscriptions/upsert", busUpsertSubscriptionRequest{
			MailboxID:  mbResolved,
			TopicID:    strings.TrimSpace(req.TopicID),
			TopicKind:  strings.TrimSpace(req.TopicKind),
			TopicTitle: title,
			WakeMode:   strings.TrimSpace(req.WakeMode),
			WakeFilter: strings.TrimSpace(req.WakeFilter),
			Active:     &active,
		})
		s.proxyBusRawResponse(w, status, data, err)

	case "add_rss":
		mbResolved, st, code, err := s.ensureRestBusMailboxIfTask(r.Context(), mbRaw)
		if err != nil {
			writeAPIError(w, st, code, err.Error())
			return
		}
		status, data, err := s.bus.doRawJSON(r.Context(), http.MethodPost, "/v1/rss/upsert", busUpsertRSSSourceRequest{
			FeedURL:            strings.TrimSpace(req.FeedURL),
			Title:              strings.TrimSpace(req.Title),
			PollIntervalSec:    req.PollIntervalSec,
			SubscribeMailboxID: mbResolved,
			WakeMode:           strings.TrimSpace(req.WakeMode),
			WakeFilter:         strings.TrimSpace(req.WakeFilter),
		})
		s.proxyBusRawResponse(w, status, data, err)

	case "post_topic":
		status, data, err := s.bus.doRawJSON(r.Context(), http.MethodPost, "/v1/events/ingest", busIngestEventRequest{
			TopicID:   strings.TrimSpace(req.TopicID),
			TopicKind: strings.TrimSpace(req.TopicKind),
			DedupKey:  strings.TrimSpace(req.DedupKey),
			Title:     strings.TrimSpace(req.Title),
			Summary:   strings.TrimSpace(req.Summary),
		})
		s.proxyBusRawResponse(w, status, data, err)

	default:
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_ACTION", fmt.Sprintf("invalid subscribe action %q", action))
	}
}

func (s *Server) handleBusIngest(w http.ResponseWriter, r *http.Request) {
	if !s.bus.Enabled() {
		writeAPIError(w, http.StatusServiceUnavailable, "ERR_BUS_UNAVAILABLE", errBusUnavailable.Error())
		return
	}
	var req struct {
		busIngestEventRequest
		Fact         string `json:"fact,omitempty"`
		FactEvidence string `json:"fact_evidence,omitempty"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4<<20)).Decode(&req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_JSON", "invalid request body")
		return
	}
	if strings.TrimSpace(req.ToMailboxID) != "" {
		toResolved, st, code, err := s.ensureRestBusMailboxIfTask(r.Context(), req.ToMailboxID)
		if err != nil {
			writeAPIError(w, st, code, err.Error())
			return
		}
		req.ToMailboxID = toResolved
		env := s.buildAuthoritativeActorEnvelope(actorKindFromContext(r.Context()))
		req.Meta = mergeAuthoritativeBusMeta(req.Meta, env, nil, nil)
	}
	status, data, err := s.bus.doRawJSON(r.Context(), http.MethodPost, "/v1/events/ingest", req.busIngestEventRequest)
	if err == nil && status >= 200 && status < 300 && strings.TrimSpace(req.Fact) != "" {
		evText := strings.TrimSpace(req.FactEvidence)
		if evText == "" {
			evText = strings.TrimSpace(req.Summary)
		}
		if evText == "" {
			evText = strings.TrimSpace(req.Title)
		}
		if evText == "" {
			evText = strings.TrimSpace(req.Body)
		}
		_, _, _ = s.signalWakeGateFact(r.Context(), req.Fact, evText)
	}
	s.proxyBusRawResponse(w, status, data, err)
}

func (s *Server) handleBusRSSPost(w http.ResponseWriter, r *http.Request) {
	if !s.bus.Enabled() {
		writeAPIError(w, http.StatusServiceUnavailable, "ERR_BUS_UNAVAILABLE", errBusUnavailable.Error())
		return
	}
	var req struct {
		Action             string `json:"action"`
		SourceID           string `json:"source_id,omitempty"`
		FeedURL            string `json:"feed_url,omitempty"`
		Title              string `json:"title,omitempty"`
		PollIntervalSec    int    `json:"poll_interval_sec,omitempty"`
		Enabled            *bool  `json:"enabled,omitempty"`
		SubscribeMailboxID string `json:"subscribe_mailbox_id,omitempty"`
		WakeMode           string `json:"wake_mode,omitempty"`
		WakeFilter         string `json:"wake_filter,omitempty"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_JSON", "invalid request body")
		return
	}
	if strings.TrimSpace(req.Action) == "poll_now" || strings.TrimSpace(req.Action) == "poll-now" {
		status, data, err := s.bus.doRawJSON(r.Context(), http.MethodPost, "/v1/rss/poll-now", map[string]any{
			"source_id": strings.TrimSpace(req.SourceID),
		})
		s.proxyBusRawResponse(w, status, data, err)
		return
	}
	subMB := strings.TrimSpace(req.SubscribeMailboxID)
	if subMB != "" {
		resolved, st, code, err := s.ensureRestBusMailboxIfTask(r.Context(), subMB)
		if err != nil {
			writeAPIError(w, st, code, err.Error())
			return
		}
		subMB = resolved
	}
	status, data, err := s.bus.doRawJSON(r.Context(), http.MethodPost, "/v1/rss/upsert", busUpsertRSSSourceRequest{
		SourceID:           strings.TrimSpace(req.SourceID),
		FeedURL:            strings.TrimSpace(req.FeedURL),
		Title:              strings.TrimSpace(req.Title),
		PollIntervalSec:    req.PollIntervalSec,
		Enabled:            req.Enabled,
		SubscribeMailboxID: subMB,
		WakeMode:           strings.TrimSpace(req.WakeMode),
		WakeFilter:         strings.TrimSpace(req.WakeFilter),
	})
	s.proxyBusRawResponse(w, status, data, err)
}

func (s *Server) handleBusRSSList(w http.ResponseWriter, r *http.Request) {
	if !s.bus.Enabled() {
		writeAPIError(w, http.StatusServiceUnavailable, "ERR_BUS_UNAVAILABLE", errBusUnavailable.Error())
		return
	}
	ep := "/v1/rss/list"
	if rawQ := r.URL.RawQuery; rawQ != "" {
		ep += "?" + rawQ
	}
	status, data, err := s.bus.doRawJSON(r.Context(), http.MethodGet, ep, nil)
	s.proxyBusRawResponse(w, status, data, err)
}

func (s *Server) handleBusSchedulePost(w http.ResponseWriter, r *http.Request) {
	if !s.bus.Enabled() {
		writeAPIError(w, http.StatusServiceUnavailable, "ERR_BUS_UNAVAILABLE", errBusUnavailable.Error())
		return
	}
	var req struct {
		Action         string          `json:"action"`
		ScheduleID     string          `json:"schedule_id,omitempty"`
		OwnerMailboxID string          `json:"owner_mailbox_id,omitempty"`
		TargetKind     string          `json:"target_kind,omitempty"`
		TargetID       string          `json:"target_id,omitempty"`
		RuleKind       string          `json:"rule_kind,omitempty"`
		DelaySec       *int            `json:"delay_sec,omitempty"`
		RunAtMs        *int64          `json:"run_at_ms,omitempty"`
		RunAt          string          `json:"run_at,omitempty"`
		IntervalSec    *int            `json:"interval_sec,omitempty"`
		CronExpr       string          `json:"cron_expr,omitempty"`
		Timezone       string          `json:"timezone,omitempty"`
		Priority       string          `json:"priority,omitempty"`
		Title          string          `json:"title,omitempty"`
		Body           string          `json:"body,omitempty"`
		Meta           json.RawMessage `json:"meta,omitempty"`
		MaxRuns        int             `json:"max_runs,omitempty"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_JSON", "invalid request body")
		return
	}
	action := strings.TrimSpace(req.Action)
	if action == "cancel" {
		owner := strings.TrimSpace(req.OwnerMailboxID)
		if tid, isTask := parseTaskMailboxID(owner); isTask {
			owner = taskMailboxID(tid)
		}
		status, data, err := s.bus.doRawJSON(r.Context(), http.MethodPost, "/v1/schedules/cancel", busCancelScheduleRequest{
			ScheduleID:     strings.TrimSpace(req.ScheduleID),
			OwnerMailboxID: owner,
		})
		s.proxyBusRawResponse(w, status, data, err)
		return
	}

	ownerResolved, st, code, err := s.ensureRestBusMailboxIfTask(r.Context(), req.OwnerMailboxID)
	if err != nil {
		writeAPIError(w, st, code, err.Error())
		return
	}
	targetKind := strings.TrimSpace(req.TargetKind)
	if targetKind == "" {
		targetKind = "direct"
	}
	targetID := strings.TrimSpace(req.TargetID)
	metaRaw := req.Meta
	if targetKind == "direct" {
		if targetID == "" {
			targetID = ownerResolved
		}
		resolved, st, code, err := s.ensureRestBusMailboxIfTask(r.Context(), targetID)
		if err != nil {
			writeAPIError(w, st, code, err.Error())
			return
		}
		targetID = resolved

		var env busMessageEnvelope
		actorKind := actorKindFromContext(r.Context())
		if tid, isTask := parseTaskMailboxID(ownerResolved); isTask {
			if ownerTask, gErr := s.store.GetTask(r.Context(), tid); gErr == nil {
				env = s.buildAuthoritativeTaskEnvelope(r.Context(), ownerTask, false)
				if actorKind == protocol.ActorHuman {
					env.AutoHopCount = 0
				}
			} else {
				env = s.buildAuthoritativeActorEnvelope(actorKind)
			}
		} else {
			env = s.buildAuthoritativeActorEnvelope(actorKind)
		}
		metaRaw = mergeAuthoritativeBusMeta(req.Meta, env, nil, nil)
	}

	status, data, err := s.bus.doRawJSON(r.Context(), http.MethodPost, "/v1/schedules/create", busCreateScheduleRequest{
		ScheduleID:     strings.TrimSpace(req.ScheduleID),
		OwnerMailboxID: ownerResolved,
		TargetKind:     targetKind,
		TargetID:       targetID,
		RuleKind:       strings.TrimSpace(req.RuleKind),
		DelaySec:       req.DelaySec,
		RunAtMs:        req.RunAtMs,
		RunAt:          strings.TrimSpace(req.RunAt),
		IntervalSec:    req.IntervalSec,
		CronExpr:       strings.TrimSpace(req.CronExpr),
		Timezone:       strings.TrimSpace(req.Timezone),
		Priority:       strings.TrimSpace(req.Priority),
		Title:          strings.TrimSpace(req.Title),
		Body:           req.Body,
		Meta:           metaRaw,
		MaxRuns:        req.MaxRuns,
	})
	s.proxyBusRawResponse(w, status, data, err)
}

func (s *Server) handleBusScheduleList(w http.ResponseWriter, r *http.Request) {
	if !s.bus.Enabled() {
		writeAPIError(w, http.StatusServiceUnavailable, "ERR_BUS_UNAVAILABLE", errBusUnavailable.Error())
		return
	}
	q := url.Values{}
	if owner := strings.TrimSpace(r.URL.Query().Get("owner_mailbox_id")); owner != "" {
		if tid, isTask := parseTaskMailboxID(owner); isTask {
			owner = taskMailboxID(tid)
		}
		q.Set("owner_mailbox_id", owner)
	}
	if target := strings.TrimSpace(r.URL.Query().Get("target_id")); target != "" {
		if tid, isTask := parseTaskMailboxID(target); isTask {
			target = taskMailboxID(tid)
		}
		q.Set("target_id", target)
	}
	if st := strings.TrimSpace(r.URL.Query().Get("state")); st != "" {
		q.Set("state", st)
	}
	ep := "/v1/schedules/list"
	if enc := q.Encode(); enc != "" {
		ep += "?" + enc
	}
	status, data, err := s.bus.doRawJSON(r.Context(), http.MethodGet, ep, nil)
	s.proxyBusRawResponse(w, status, data, err)
}
