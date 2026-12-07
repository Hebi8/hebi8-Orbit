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
func (s *Server) writeDelegateJSONWithBusPiggyback(ctx context.Context, w http.ResponseWriter, status int, callerTaskID string, payload any) {
	if !s.bus.Enabled() || strings.TrimSpace(callerTaskID) == "" {
		writeJSON(w, status, payload)
		return
	}
	pCtx, cancel := context.WithTimeout(ctx, 150*time.Millisecond)
	check, err := s.reconcileBusHookCheck(pCtx, callerTaskID, "", true)
	cancel()
	if err != nil || check.UnreadCount <= 0 {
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
	obj["unread_direct"] = check.UnreadCount
	obj["unread_hint"] = fmt.Sprintf("You have %d unread direct message(s); call bus_read to inspect.", check.UnreadCount)
	writeJSON(w, status, obj)
}

func (s *Server) reconcileBusHookCheck(ctx context.Context, callerTaskID, callerAttemptID string, peek bool) (busHookCheckResponse, error) {
	mb := taskMailboxID(callerTaskID)
	quick, err := s.bus.HookCheck(ctx, mb, true)
	if err != nil {
		return busHookCheckResponse{}, err
	}
	if quick.UnreadCount <= 0 {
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
			}
			effectiveCount++
			if m.NotifiedCount == 0 {
				newUnread++
			}
			if m.Priority == "urgent" {
				urgentCount++
			}
			latest = m
			hasLatest = true
		}
		afterSeq = peekResp.Messages[len(peekResp.Messages)-1].MsgSeq
		if len(peekResp.Messages) < pageSize {
			break
		}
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
		return busHookCheckResponse{
			MailboxID: mb,
		}, nil
	}

	latestPreview := truncateBusPreview(latest.Body, 80)

	if peek {
		return busHookCheckResponse{
			MailboxID:      mb,
			UnreadCount:    effectiveCount,
			NewUnreadCount: newUnread,
			UrgentCount:    urgentCount,
			LatestFrom:     latest.FromMailboxID,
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
		resp.LatestFrom = latest.FromMailboxID
		resp.LatestPreview = latestPreview
		resp.Reminder = formatBusHookReminder(effectiveCount, urgentCount, latest.FromMailboxID, latestPreview)
	} else {
		resp.LatestFrom = ""
		resp.LatestPreview = ""
		resp.Reminder = ""
	}
	return resp, nil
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

// resolveDelegateBusTarget resolves a caller-supplied target ("@parent", "tsk_...", "task:tsk_...")
// to an authoritative unarchived Orbit TaskSummary.
func (s *Server) resolveDelegateBusTarget(ctx context.Context, callerTask protocol.TaskSummary, rawTo string) (protocol.TaskSummary, int, string, error) {
	to := strings.TrimSpace(rawTo)
	var targetTaskID string
	switch {
	case to == "@parent":
		if strings.TrimSpace(callerTask.ParentTaskID) == "" {
			return protocol.TaskSummary{}, http.StatusBadRequest, "ERR_NO_PARENT", errors.New("current session has no parent task for @parent")
		}
		targetTaskID = strings.TrimSpace(callerTask.ParentTaskID)
	default:
		id, ok := parseTaskMailboxID(to)
		if !ok {
			return protocol.TaskSummary{}, http.StatusBadRequest, "ERR_INVALID_TARGET", fmt.Errorf("invalid target %q (expected \"user\", \"@parent\", or task ID)", to)
		}
		targetTaskID = id
	}

	targetTask, err := s.store.GetTask(ctx, targetTaskID)
	if errors.Is(err, store.ErrNotFound) {
		return protocol.TaskSummary{}, http.StatusNotFound, "ERR_TASK_NOT_FOUND", fmt.Errorf("target task %s not found", targetTaskID)
	}
	if err != nil {
		return protocol.TaskSummary{}, http.StatusInternalServerError, "ERR_TASK_LOOKUP", err
	}
	if targetTask.ArchivedAt != nil {
		return protocol.TaskSummary{}, http.StatusConflict, "ERR_TASK_ARCHIVED", fmt.Errorf("target task %s is archived", targetTaskID)
	}
	return targetTask, http.StatusOK, "", nil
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

type runnerDelegateBusSayRequest struct {
	CallerTaskID    string `json:"callerTaskId"`
	CallerAttemptID string `json:"callerAttemptId"`
	To              string `json:"to"`
	Body            string `json:"body"`
	ReplyTo         string `json:"reply_to,omitempty"`
	Priority        string `json:"priority,omitempty"`
	IdempotencyKey  string `json:"idempotency_key,omitempty"`
}

func (s *Server) handleRunnerDelegateBusSay(w http.ResponseWriter, r *http.Request) {
	runnerMachineID := strings.TrimSpace(r.Header.Get("X-Orbit-Machine-Id"))
	var req runnerDelegateBusSayRequest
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
	req.To = strings.TrimSpace(req.To)
	req.Body = strings.TrimSpace(req.Body)
	if req.To == "" || req.Body == "" {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_INPUT", "to and body are required")
		return
	}

	// Case 1: Live mid-turn message to user -> directly append EventACPMessageBatch on active attempt timeline (not queued in busd).
	if req.To == "user" {
		ev, err := s.store.RecordBusSayToUser(r.Context(), req.CallerTaskID, req.CallerAttemptID, "agent:"+runnerMachineID, req.Body, req.IdempotencyKey)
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
		s.broker.Broadcast(ev)
		s.writeDelegateJSONWithBusPiggyback(r.Context(), w, http.StatusOK, req.CallerTaskID, map[string]any{
			"delivered": "user",
			"event_id":  ev.EventID,
			"seq":       ev.Seq,
			"task_id":   req.CallerTaskID,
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

	// Case 2 & 3: "@parent" or "tsk_..." / "task:tsk_..."
	targetTask, st, code, err := s.resolveDelegateBusTarget(r.Context(), callerTask, req.To)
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

	sayResp, err := s.bus.Say(r.Context(), busSayRequest{
		ToMailboxID:    taskMailboxID(targetTask.TaskID),
		FromMailboxID:  taskMailboxID(callerTask.TaskID),
		ReplyToMsgID:   strings.TrimSpace(req.ReplyTo),
		Priority:       strings.TrimSpace(req.Priority),
		Body:           req.Body,
		IdempotencyKey: strings.TrimSpace(req.IdempotencyKey),
	})
	if err != nil {
		writeBusUpstreamError(w, err)
		return
	}

	// Record outbound communication rail on sender timeline.
	if targetTask.TaskID != callerTask.TaskID && !sayResp.Deduplicated {
		if ev, rErr := s.store.RecordDelegationSent(r.Context(), store.RecordDelegationSentParams{
			SenderTaskID:    callerTask.TaskID,
			SenderAttemptID: req.CallerAttemptID,
			TargetTaskID:    targetTask.TaskID,
			Relation:        inferBusRelation(callerTask, targetTask),
			Mode:            protocol.FollowupModeQueue,
			Summary:         req.Body,
			ActorID:         "agent:" + runnerMachineID,
		}); rErr == nil {
			s.broker.Broadcast(ev)
		}
	}

	s.writeDelegateJSONWithBusPiggyback(r.Context(), w, http.StatusOK, req.CallerTaskID, sayResp)
}

type runnerDelegateBusReadRequest struct {
	CallerTaskID    string `json:"callerTaskId"`
	CallerAttemptID string `json:"callerAttemptId"`
	Limit           int    `json:"limit,omitempty"`
	IncludeRead     bool   `json:"include_read,omitempty"`
}

func (s *Server) handleRunnerDelegateBusRead(w http.ResponseWriter, r *http.Request) {
	runnerMachineID := strings.TrimSpace(r.Header.Get("X-Orbit-Machine-Id"))
	var req runnerDelegateBusReadRequest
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

	// Serialize bus_read with WakeClaimLoop delivery on the same task mailbox.
	unlockMailbox := s.bus.lockTaskMailbox(req.CallerTaskID)
	defer unlockMailbox()

	resp, err := s.bus.ReadMessages(r.Context(), taskMailboxID(req.CallerTaskID), req.Limit, req.IncludeRead)
	if err != nil {
		writeBusUpstreamError(w, err)
		return
	}

	// Reconcile pending_input_id mirrors against authoritative Orbit Store task_pending_inputs.
	filtered := make([]busDirectMessage, 0, len(resp.Messages))
	for _, msg := range resp.Messages {
		pendingID := extractPendingInputIDFromMeta(msg.Meta)
		if pendingID == "" {
			filtered = append(filtered, msg)
			continue
		}
		consumed, latestBody, ev, cErr := s.store.ConsumePendingInputInTurn(r.Context(), req.CallerTaskID, pendingID, req.CallerAttemptID)
		if cErr != nil {
			writeAPIError(w, http.StatusInternalServerError, "ERR_CONSUME_PENDING_INPUT", cErr.Error())
			return
		}
		if consumed {
			if ev != nil {
				s.broker.Broadcast(*ev)
			}
			msg.Body = latestBody
			filtered = append(filtered, msg)
			continue
		}
		// Not currently queued: if include_read was requested and it was genuinely dispatched before, keep latest body;
		// if deleted/cancelled/withdrawn (or already natively dispatched on an unread fetch), drop it.
		if req.IncludeRead {
			if pi, gErr := s.store.GetPendingInput(r.Context(), req.CallerTaskID, pendingID); gErr == nil && pi.State == protocol.PendingInputDispatched {
				msg.Body = pi.Body
				filtered = append(filtered, msg)
			}
		}
	}
	resp.Messages = filtered
	writeJSON(w, http.StatusOK, resp)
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
	s.writeDelegateJSONWithBusPiggyback(r.Context(), w, http.StatusOK, req.CallerTaskID, resp)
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
	var req runnerDelegateBusSubscribeRequest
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

	s.writeDelegateJSONWithBusPiggyback(r.Context(), w, http.StatusOK, req.CallerTaskID, out)
}

type runnerDelegateBusScheduleRequest struct {
	CallerTaskID    string `json:"callerTaskId"`
	CallerAttemptID string `json:"callerAttemptId"`
	Action          string `json:"action"`
	ScheduleID      string `json:"schedule_id,omitempty"`
	TargetKind      string `json:"target_kind,omitempty"`
	TargetID        string `json:"target_id,omitempty"`
	RuleKind        string `json:"rule_kind,omitempty"`
	DelaySec        *int   `json:"delay_sec,omitempty"`
	RunAt           string `json:"run_at,omitempty"`
	IntervalSec     *int   `json:"interval_sec,omitempty"`
	CronExpr        string `json:"cron_expr,omitempty"`
	Timezone        string `json:"timezone,omitempty"`
	Priority        string `json:"priority,omitempty"`
	Title           string `json:"title,omitempty"`
	Body            string `json:"body,omitempty"`
	MaxRuns         int    `json:"max_runs,omitempty"`
}

func (s *Server) handleRunnerDelegateBusSchedule(w http.ResponseWriter, r *http.Request) {
	runnerMachineID := strings.TrimSpace(r.Header.Get("X-Orbit-Machine-Id"))
	var req runnerDelegateBusScheduleRequest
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
		if targetKind == "direct" {
			if targetID == "" {
				targetID = mailboxID
			} else if targetID != "user" {
				targetTask, st, code, tErr := s.resolveDelegateBusTarget(r.Context(), callerTask, targetID)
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
		}
		var resp map[string]any
		if err := s.bus.doJSON(r.Context(), nil, http.MethodPost, "/v1/schedules/create", busCreateScheduleRequest{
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

	s.writeDelegateJSONWithBusPiggyback(r.Context(), w, http.StatusOK, req.CallerTaskID, out)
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
	if toRaw == "" || strings.TrimSpace(req.Body) == "" {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_INPUT", "to and body are required")
		return
	}
	toResolved, st, code, err := s.ensureRestBusMailboxIfTask(r.Context(), toRaw)
	if err != nil {
		writeAPIError(w, st, code, err.Error())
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
	if tid, isTask := parseTaskMailboxID(fromRaw); isTask {
		fromRaw = taskMailboxID(tid)
	}
	replyTo := strings.TrimSpace(req.ReplyToMsgID)
	if replyTo == "" {
		replyTo = strings.TrimSpace(req.ReplyTo)
	}

	status, data, err := s.bus.doRawJSON(r.Context(), http.MethodPost, "/v1/messages/say", busSayRequest{
		ToMailboxID:    toResolved,
		FromMailboxID:  fromRaw,
		ReplyToMsgID:   replyTo,
		Priority:       strings.TrimSpace(req.Priority),
		Body:           strings.TrimSpace(req.Body),
		Meta:           req.Meta,
		IdempotencyKey: strings.TrimSpace(req.IdempotencyKey),
	})
	s.proxyBusRawResponse(w, status, data, err)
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
	var req busIngestEventRequest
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
	}
	status, data, err := s.bus.doRawJSON(r.Context(), http.MethodPost, "/v1/events/ingest", req)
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
		Meta:           req.Meta,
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
