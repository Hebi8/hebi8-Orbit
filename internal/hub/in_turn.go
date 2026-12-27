package hub

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

const (
	maxInlineBusInjectRunes   = 600
	maxPointerBusPreviewRunes = 80
)

// FormatBusInTurnInjection formats a cross-session bus direct message for lossless in-turn injection.
// Short messages without an explicit Claim Check payload are injected inline (and marked read on
// confirmation); long or heavy-payload messages inject a compact <=80-rune summary pointer plus
// bus_read(msg_id="...") so large background reports do not scatter coding focus.
func FormatBusInTurnInjection(senderLabel, msgID, body string, hasExplicitClaimCheck bool) (text string, ackMode string) {
	label := strings.TrimSpace(senderLabel)
	if label == "" {
		label = "bus"
	}
	trimmed := strings.TrimSpace(body)
	if !hasExplicitClaimCheck && len([]rune(trimmed)) <= maxInlineBusInjectRunes {
		return fmt.Sprintf("[来自 %s 的实时消息]: %s", label, trimmed), "ack"
	}
	preview := truncateBusPreview(trimmed, maxPointerBusPreviewRunes)
	return fmt.Sprintf("[来自 %s 的实时消息]: %s — 需要详情时请调用 bus_read(msg_id=%q)", label, preview, strings.TrimSpace(msgID)), "suppress_wake"
}

func formatCompactBusSenderLabel(fromMailboxID string, callerTask *protocol.TaskSummary, rawMeta json.RawMessage) string {
	if callerTask != nil {
		title := strings.TrimSpace(callerTask.Title)
		if title != "" && title != callerTask.TaskID {
			return fmt.Sprintf("%s (%s)", truncateBusPreview(title, 40), callerTask.TaskID)
		}
		if callerTask.TaskID != "" {
			return callerTask.TaskID
		}
	}
	if env, ok := parseBusMessageEnvelope(rawMeta); ok {
		title := strings.TrimSpace(env.SenderTitle)
		tid := strings.TrimSpace(env.SenderTaskID)
		if title != "" && tid != "" && title != tid {
			return fmt.Sprintf("%s (%s)", truncateBusPreview(title, 40), tid)
		}
		if title != "" {
			return truncateBusPreview(title, 40)
		}
		if tid != "" {
			return tid
		}
	}
	base := strings.TrimSpace(fromMailboxID)
	base = strings.TrimPrefix(base, "task:")
	if base == "" {
		return "bus"
	}
	return base
}

func hasExplicitClaimCheckMeta(rawMeta json.RawMessage) bool {
	if len(rawMeta) == 0 {
		return false
	}
	var doc struct {
		ExplicitClaimCheck bool           `json:"explicit_claim_check"`
		ClaimCheck         map[string]any `json:"claim_check"`
	}
	if json.Unmarshal(rawMeta, &doc) != nil {
		return false
	}
	if doc.ExplicitClaimCheck {
		return true
	}
	for k := range doc.ClaimCheck {
		if k != "attempt_ref" && k != "delivery_id" {
			return true
		}
	}
	return false
}

func (s *Server) pushHumanPendingInputInject(ctx context.Context, att *store.AttemptRecord, pi protocol.PendingInput) bool {
	if att == nil || att.Adapter == protocol.AdapterAgy || strings.TrimSpace(att.MachineID) == "" || strings.TrimSpace(att.AttemptID) == "" {
		return false
	}
	if !protocol.IsActiveAttemptState(att.State) || att.CancelRequested || att.TriggerKind.IsInternalRollover() {
		return false
	}
	if !s.runners.HasCapability(att.MachineID, protocol.RunnerCapInjectV1) {
		return false
	}
	spokenLang := ""
	if pi.Payload != nil {
		if vm, ok := pi.Payload["voiceMode"].(bool); ok && vm {
			if vs, vsErr := s.store.GetVoiceSettings(ctx); vsErr == nil {
				spokenLang = vs.TTSSpokenLang
			}
		}
	}
	formatted := formatVoiceInTurnPrompt(pi.Body, pi.Payload, spokenLang)
	promptBody := ""
	if formatted != pi.Body {
		promptBody = formatted
	}
	err := s.runners.InjectAttempt(att.MachineID, protocol.AttemptInjectFrame{
		Type:       protocol.RunnerMsgAttemptInject,
		InjectID:   pi.InputID,
		AttemptID:  att.AttemptID,
		LeaseToken: att.LeaseToken,
		Source:     "human",
		InputID:    pi.InputID,
		Body:       pi.Body,
		PromptBody: promptBody,
		BodySHA256: store.InputBodyHash(pi.Body),
		CreatedAt:  pi.CreatedAt,
	})
	return err == nil
}

func (s *Server) maybeInjectBusMessageToRunningTask(
	ctx context.Context,
	targetTaskID string,
	msg busDirectMessage,
	senderLabel string,
	explicitClaimCheck bool,
	autoHopCount int,
	traceID string,
	noWake bool,
) bool {
	targetTaskID = strings.TrimSpace(targetTaskID)
	if targetTaskID == "" || noWake || strings.TrimSpace(msg.MsgID) == "" || strings.TrimSpace(msg.Body) == "" {
		return false
	}
	// Preserve existing child_receipt / child_barrier_receipt anti-spam coalescing & human pending_input isolation.
	if isOrdinaryChildReceiptBusMeta(msg.Meta) || isLegacyChildReceiptIdempKey(msg.IdempotencyKey) {
		return false
	}
	if extractPendingInputIDFromMeta(msg.Meta) != "" || isNoWakeMetaRaw(msg.Meta) {
		return false
	}
	task, err := s.store.GetTask(ctx, targetTaskID)
	if err != nil || task.ArchivedAt != nil || strings.TrimSpace(task.ActiveAttemptID) == "" {
		return false
	}
	att, err := s.store.GetAttemptRecord(ctx, task.ActiveAttemptID)
	if err != nil || !protocol.IsActiveAttemptState(att.State) || att.CancelRequested || att.TriggerKind.IsInternalRollover() || strings.TrimSpace(att.MachineID) == "" {
		return false
	}
	// AGY drains directly from Hub SQLite + busd on PreInvocation/Stop hooks; never push into a Runner mirror queue.
	if att.Adapter == protocol.AdapterAgy || !s.runners.HasCapability(att.MachineID, protocol.RunnerCapInjectV1) {
		return false
	}
	if modes, mErr := s.store.FindBusInjectedMsgAckModes(ctx, targetTaskID, []string{msg.MsgID}); mErr == nil && modes[msg.MsgID] != "" {
		return false
	}
	text, ackMode := FormatBusInTurnInjection(senderLabel, msg.MsgID, msg.Body, explicitClaimCheck)
	err = s.runners.InjectAttempt(att.MachineID, protocol.AttemptInjectFrame{
		Type:            protocol.RunnerMsgAttemptInject,
		InjectID:        "bus:" + msg.MsgID,
		AttemptID:       att.AttemptID,
		LeaseToken:      att.LeaseToken,
		Source:          "bus",
		BusMsgID:        msg.MsgID,
		BusAckMode:      ackMode,
		BusAutoHopCount: autoHopCount,
		BusTraceID:      strings.TrimSpace(traceID),
		Body:            text,
		CreatedAt:       msg.CreatedAt,
	})
	return err == nil
}

func (s *Server) settleInjectedBusReceipts(ctx context.Context, taskID string, receipts []store.InjectedBusReceipt) {
	if s.bus == nil || !s.bus.Enabled() || strings.TrimSpace(taskID) == "" || len(receipts) == 0 {
		return
	}
	sCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	unlockMailbox := s.bus.lockTaskMailbox(taskID)
	defer unlockMailbox()
	mb := taskMailboxID(taskID)
	var toAck []string
	var toSuppressWake []string
	for _, r := range receipts {
		id := strings.TrimSpace(r.MsgID)
		if id == "" {
			continue
		}
		if r.AckMode == "suppress_wake" {
			toSuppressWake = append(toSuppressWake, id)
		} else {
			toAck = append(toAck, id)
		}
	}
	if len(toAck) > 0 {
		if _, err := s.bus.AckMessages(sCtx, mb, toAck, nil); err != nil {
			log.Printf("hub bus: ack injected bus messages on %s failed: %v", taskID, err)
		}
	}
	if len(toSuppressWake) > 0 {
		if _, err := s.bus.SuppressMessagesWake(sCtx, mb, toSuppressWake); err != nil {
			log.Printf("hub bus: suppress wake for pointer-injected bus messages on %s failed: %v", taskID, err)
		}
	}
}

type runnerInTurnDrainRequest struct {
	TaskID     string `json:"taskId"`
	AttemptID  string `json:"attemptId"`
	LeaseToken string `json:"leaseToken"`
}

type runnerInTurnDrainItem struct {
	Source string `json:"source"`
	Body   string `json:"body"`
}

type runnerInTurnDrainResponse struct {
	Items []runnerInTurnDrainItem `json:"items"`
}

// handleRunnerInTurnDrain performs a single-stage atomic drain of pending human mode="inject"
// inputs (from Hub SQLite) and unread direct cross-session bus messages (from busd) for an
// active AGY attempt, keeping Hub SQLite + busd as the single queue source of truth.
func (s *Server) handleRunnerInTurnDrain(w http.ResponseWriter, r *http.Request) {
	runnerMachineID := strings.TrimSpace(r.Header.Get("X-Orbit-Machine-Id"))
	var req runnerInTurnDrainRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_JSON", "invalid request body")
		return
	}
	req.TaskID = strings.TrimSpace(req.TaskID)
	req.AttemptID = strings.TrimSpace(req.AttemptID)
	req.LeaseToken = strings.TrimSpace(req.LeaseToken)
	if req.TaskID == "" || req.AttemptID == "" || req.LeaseToken == "" {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_INPUT", "taskId, attemptId, and leaseToken are required")
		return
	}
	att, err := s.store.GetAttemptRecord(r.Context(), req.AttemptID)
	if err != nil {
		writeAPIError(w, http.StatusForbidden, "ERR_FORBIDDEN", "attempt not found")
		return
	}
	if att.TaskID != req.TaskID || att.MachineID != runnerMachineID || att.LeaseToken != req.LeaseToken {
		writeAPIError(w, http.StatusForbidden, "ERR_FORBIDDEN", "attempt ownership or leaseToken mismatch")
		return
	}
	if !protocol.IsActiveAttemptState(att.State) || att.CancelRequested || att.SteerInputID != "" || att.TriggerKind.IsInternalRollover() {
		writeJSON(w, http.StatusOK, runnerInTurnDrainResponse{Items: []runnerInTurnDrainItem{}})
		return
	}
	if r.Context().Err() != nil {
		writeJSON(w, http.StatusOK, runnerInTurnDrainResponse{Items: []runnerInTurnDrainItem{}})
		return
	}

	// 1. Read-only busd peek FIRST with a tight sub-budget so slow/stalled busd NEVER delays
	//    or loses already-committed human SQLite inputs.
	type preparedBusDrain struct {
		rec   store.InTurnBusInjectionRecord
		item  runnerInTurnDrainItem
		bytes int
	}
	var candidateBus []preparedBusDrain
	if s.bus != nil && s.bus.Enabled() {
		peekCtx, peekCancel := context.WithTimeout(r.Context(), 40*time.Millisecond)
		mb := taskMailboxID(req.TaskID)
		peek, pErr := s.bus.PeekUnreadMessages(peekCtx, mb, 20)
		peekCancel()
		if pErr == nil && len(peek.Messages) > 0 {
			candidateIDs := make([]string, 0, len(peek.Messages))
			for _, m := range peek.Messages {
				if extractPendingInputIDFromMeta(m.Meta) == "" {
					candidateIDs = append(candidateIDs, m.MsgID)
				}
			}
			deliveredByWake, _ := s.store.FindBusWakeDeliveredMsgIDs(r.Context(), req.TaskID, candidateIDs)
			injectedAckModes, _ := s.store.FindBusInjectedMsgAckModes(r.Context(), req.TaskID, candidateIDs)
			for _, m := range peek.Messages {
				if extractPendingInputIDFromMeta(m.Meta) != "" || isNoWakeMetaRaw(m.Meta) {
					continue
				}
				if isOrdinaryChildReceiptBusMeta(m.Meta) || isLegacyChildReceiptIdempKey(m.IdempotencyKey) {
					continue
				}
				if deliveredByWake[m.MsgID] || injectedAckModes[m.MsgID] != "" {
					continue
				}
				if strings.TrimSpace(m.Body) == "" {
					continue
				}
				senderLabel := formatCompactBusSenderLabel(m.FromMailboxID, nil, m.Meta)
				text, ackMode := FormatBusInTurnInjection(senderLabel, m.MsgID, m.Body, hasExplicitClaimCheckMeta(m.Meta))
				var autoHop int
				var traceID string
				if env, ok := parseBusMessageEnvelope(m.Meta); ok {
					autoHop = env.AutoHopCount
					traceID = strings.TrimSpace(env.TraceID)
				}
				candidateBus = append(candidateBus, preparedBusDrain{
					rec: store.InTurnBusInjectionRecord{
						MsgID:        m.MsgID,
						AckMode:      ackMode,
						AutoHopCount: autoHop,
						TraceID:      traceID,
					},
					item:  runnerInTurnDrainItem{Source: "bus", Body: text},
					bytes: store.EstimateInTurnDrainItemBytes("bus", text),
				})
			}
		}
	}

	// Abort before mutating SQLite if the hook caller already hit its timeout during busd peek.
	if r.Context().Err() != nil {
		writeJSON(w, http.StatusOK, runnerInTurnDrainResponse{Items: []runnerInTurnDrainItem{}})
		return
	}
	if !s.enterWrite() {
		writeJSON(w, http.StatusOK, runnerInTurnDrainResponse{Items: []runnerInTurnDrainItem{}})
		return
	}
	defer s.writeGate.RUnlock()

	items := make([]runnerInTurnDrainItem, 0, len(candidateBus)+4)

	// 2. Atomically pop eligible human mode='inject' inputs from Hub SQLite within the exact formatted JSON byte budget.
	voiceSpokenLang := ""
	if vs, vsErr := s.store.GetVoiceSettings(r.Context()); vsErr == nil {
		voiceSpokenLang = vs.TTSSpokenLang
	}
	humanDrained, humanEvents, usedBytes, err := s.store.DrainInTurnHumanInputsWithFormatter(
		r.Context(), req.TaskID, req.AttemptID, "agy_hook", store.MaxInTurnDrainJSONBytes,
		func(h store.DrainedHumanInput) string {
			return formatVoiceInTurnPromptFields(h.Body, h.VoiceMode, h.VoiceInterrupt, voiceSpokenLang)
		},
	)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "ERR_IN_TURN_DRAIN", err.Error())
		return
	}
	if len(humanEvents) > 0 {
		s.broker.Broadcast(humanEvents...)
	}
	for _, h := range humanDrained {
		items = append(items, runnerInTurnDrainItem{Source: "human", Body: h.FormattedBody})
	}

	// 3. Record durable bus injection events for bus items that fit in the remaining byte budget.
	var (
		busRecords  []store.InTurnBusInjectionRecord
		busItems    []runnerInTurnDrainItem
		busReceipts []store.InjectedBusReceipt
	)
	for _, cand := range candidateBus {
		if len(items)+len(busItems) > 0 && usedBytes+cand.bytes > store.MaxInTurnDrainJSONBytes {
			break
		}
		if len(items)+len(busItems) == 0 && cand.bytes > store.MaxInTurnSingleItemJSONBytes {
			continue
		}
		busRecords = append(busRecords, cand.rec)
		busItems = append(busItems, cand.item)
		busReceipts = append(busReceipts, store.InjectedBusReceipt{MsgID: cand.rec.MsgID, AckMode: cand.rec.AckMode})
		usedBytes += cand.bytes
	}
	if len(busRecords) > 0 {
		busEvents, rErr := s.store.RecordInTurnBusInjections(r.Context(), req.TaskID, req.AttemptID, "agy_hook", busRecords)
		if rErr == nil {
			if len(busEvents) > 0 {
				s.broker.Broadcast(busEvents...)
			}
			items = append(items, busItems...)
		} else {
			busReceipts = nil
		}
	}

	// 4. Write HTTP response IMMEDIATELY so hook latency never waits on busd settlement.
	writeJSON(w, http.StatusOK, runnerInTurnDrainResponse{Items: items})

	// 5. Off-critical-path busd settlement (SQLite already recorded durable dedup receipts above).
	if len(humanDrained) > 0 {
		for _, h := range humanDrained {
			s.ackPendingInputMirrorAsync(req.TaskID, h.InputID)
		}
	}
	if len(busReceipts) > 0 {
		taskIDCopy := req.TaskID
		receiptsCopy := append([]store.InjectedBusReceipt(nil), busReceipts...)
		s.startBG(func() {
			s.settleInjectedBusReceipts(context.Background(), taskIDCopy, receiptsCopy)
		})
	}
}

func humanFollowup(m busDirectMessage) bool {
	return m.Priority == "urgent" && m.FromMailboxID == "user" && strings.HasPrefix(m.IdempotencyKey, "pending_input:")
}

type runnerDelegateBusReadRequest struct {
	DeferAck        bool                       `json:"defer_ack,omitempty"`
	Ack             []protocol.BusInputReceipt `json:"ack"`
	CallerTaskID    string                     `json:"callerTaskId"`
	CallerAttemptID string                     `json:"callerAttemptId"`
	Limit           int                        `json:"limit,omitempty"`
	IncludeRead     bool                       `json:"include_read,omitempty"`
	MsgID           string                     `json:"msg_id,omitempty"`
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

	if req.Ack != nil {
		if len(req.Ack) > 100 {
			writeAPIError(w, 400, "ERR_INVALID_INPUT", "too many receipts")
			return
		}
		if err := s.confirmInTurnInputs(r.Context(), req.CallerTaskID, req.CallerAttemptID, req.Ack); err != nil {
			writeAPIError(w, 500, "ERR_INPUT_RECEIPT", err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
		return
	}
	reqMsgID := strings.TrimSpace(req.MsgID)
	resp, err := s.bus.ReadMessages(r.Context(), taskMailboxID(req.CallerTaskID), req.Limit, req.IncludeRead, reqMsgID)
	if err != nil {
		writeBusUpstreamError(w, err)
		return
	}

	// Reconcile pending_input_id mirrors against authoritative Orbit Store task_pending_inputs,
	// suppress duplicate unread delivery of messages already committed in bus_wake receipts,
	// and carry forward Hop-TTL watermarks strictly from newly unread->read messages (resp.MarkedReadIDs).
	markedReadSet := make(map[string]bool, len(resp.MarkedReadIDs))
	for _, id := range resp.MarkedReadIDs {
		markedReadSet[id] = true
	}
	candidateIDs := make([]string, 0, len(resp.Messages))
	for _, msg := range resp.Messages {
		if extractPendingInputIDFromMeta(msg.Meta) == "" {
			candidateIDs = append(candidateIDs, msg.MsgID)
		}
	}
	deliveredByWake, _ := s.store.FindBusWakeDeliveredMsgIDs(r.Context(), req.CallerTaskID, candidateIDs)
	injectedAckModes, _ := s.store.FindBusInjectedMsgAckModes(r.Context(), req.CallerTaskID, candidateIDs)

	filtered := make([]busDirectMessage, 0, len(resp.Messages))
	maxReadHop := 0
	readTraceID := ""
	seenInputs := make(map[string]bool)
	var staleIDs []string
	var receipts []protocol.BusInputReceipt
	voiceSpokenLang := ""
	voiceSettingsLoaded := false
	for _, msg := range resp.Messages {
		pendingID := extractPendingInputIDFromMeta(msg.Meta)
		if pendingID == "" {
			if deliveredByWake[msg.MsgID] || injectedAckModes[msg.MsgID] == "ack" {
				// Message was already delivered via WakeClaimLoop receipt or confirmed inline injection.
				// Drop from default unread reads while still allowing explicit include_read / msg_id lookups.
				if injectedAckModes[msg.MsgID] == "ack" && msg.State == "unread" {
					staleIDs = append(staleIDs, msg.MsgID)
				}
				if !req.IncludeRead && reqMsgID == "" {
					continue
				}
				filtered = append(filtered, msg)
				continue
			}
			if markedReadSet[msg.MsgID] {
				if env, ok := parseBusMessageEnvelope(msg.Meta); ok && env.AutoHopCount > maxReadHop {
					maxReadHop = env.AutoHopCount
					if env.TraceID != "" {
						readTraceID = env.TraceID
					}
				}
			}
			filtered = append(filtered, msg)
			continue
		}
		eligible, terminal, body, e := s.store.InspectPendingInputForHook(r.Context(), req.CallerTaskID, pendingID, req.CallerAttemptID)
		if e != nil {
			writeAPIError(w, 500, "ERR_PENDING_INPUT", e.Error())
			return
		}
		if terminal && msg.State == "unread" {
			staleIDs = append(staleIDs, msg.MsgID)
		}
		if eligible {
			if seenInputs[pendingID] {
				continue
			}
			seenInputs[pendingID] = true
			var payload map[string]any
			if pi, gErr := s.store.GetPendingInput(r.Context(), req.CallerTaskID, pendingID); gErr == nil {
				payload = pi.Payload
			}
			if payload != nil {
				if vm, ok := payload["voiceMode"].(bool); ok && vm && !voiceSettingsLoaded {
					voiceSettingsLoaded = true
					if vs, vsErr := s.store.GetVoiceSettings(r.Context()); vsErr == nil {
						voiceSpokenLang = vs.TTSSpokenLang
					}
				}
			}
			msg.Body = formatVoiceInTurnPrompt(body, payload, voiceSpokenLang)
			filtered = append(filtered, msg)
			receipts = append(receipts, protocol.BusInputReceipt{
				MessageID: msg.MsgID, AttemptID: req.CallerAttemptID, BodySHA256: store.InputBodyHash(body),
			})
			continue
		}
		// Not currently queued: if include_read or exact msg_id lookup was requested and it was genuinely
		// dispatched before, keep latest body; if deleted/cancelled/withdrawn, drop it.
		if req.IncludeRead || reqMsgID != "" {
			if pi, gErr := s.store.GetPendingInput(r.Context(), req.CallerTaskID, pendingID); gErr == nil && pi.State == protocol.PendingInputDispatched {
				msg.Body = pi.Body
				filtered = append(filtered, msg)
			}
		}
	}
	if maxReadHop > 0 {
		_ = s.store.RaiseTaskAutoHopCount(r.Context(), req.CallerTaskID, maxReadHop, readTraceID)
	}
	if len(staleIDs) > 0 {
		_, _ = s.bus.AckMessages(r.Context(), taskMailboxID(req.CallerTaskID), staleIDs, nil)
	}
	resp.Messages = filtered
	resp.RemainingUnread = max(0, resp.RemainingUnread-len(receipts)-len(staleIDs))
	if req.DeferAck || len(receipts) == 0 {
		resp.Receipts = receipts
		writeJSON(w, http.StatusOK, resp)
		return
	}
	// A pre-acknowledgement Runner cannot confirm stdio delivery. Retain the
	// input if even the HTTP response fails, rather than losing it on read.
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	body, err := json.Marshal(resp)
	if err != nil {
		writeAPIError(w, 500, "ERR_INPUT_READ", err.Error())
		return
	}
	if n, err := w.Write(body); err != nil || n != len(body) {
		return
	}
	detCtx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 5*time.Second)
	defer cancel()
	if err := s.confirmInTurnInputs(detCtx, req.CallerTaskID, req.CallerAttemptID, receipts); err != nil {
		log.Printf("hub bus: confirm legacy in-turn read: %v", err)
	}
}

// Caller holds the task mailbox lock. Resolve input IDs from busd, never from
// client-provided routing. A stale ACK cannot consume an edit or a new turn.
func (s *Server) confirmInTurnInputs(ctx context.Context, taskID, attemptID string, receipts []protocol.BusInputReceipt) error {
	mb := taskMailboxID(taskID)
	var ack []string
	for _, receipt := range receipts {
		if receipt.AttemptID != attemptID || receipt.MessageID == "" {
			continue
		}
		var page busReadMessagesResponse
		if err := s.bus.doJSON(ctx, nil, http.MethodPost, "/v1/messages/read", busReadMessagesRequest{
			MailboxID: mb, Peek: true, MsgID: receipt.MessageID,
		}, &page); err != nil {
			return err
		}
		if len(page.Messages) != 1 {
			continue
		}
		m := page.Messages[0]
		pendingID := extractPendingInputIDFromMeta(m.Meta)
		if pendingID == "" || m.MsgID != receipt.MessageID {
			continue
		}
		consumed, _, ev, err := s.store.ConsumePendingInputInTurn(ctx, taskID, pendingID, attemptID, receipt.BodySHA256)
		if err != nil {
			return err
		}
		if consumed {
			s.broker.Broadcast(*ev)
			ack = append(ack, m.MsgID)
		} else {
			_, terminal, _, err := s.store.InspectPendingInputForHook(ctx, taskID, pendingID, attemptID)
			if err != nil {
				return err
			}
			if terminal {
				ack = append(ack, m.MsgID)
			}
		}
	}
	_, err := s.bus.AckMessages(ctx, mb, ack, nil)
	return err
}
