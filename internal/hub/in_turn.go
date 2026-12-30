package hub

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

const (
	maxInlineBusInjectRunes   = 600
	maxPointerBusPreviewRunes = 80
	maxBusReadWaitMs          = 60000
	busReadPendingAckTTL      = 5 * time.Second
)

type busReadStandbyWaiter struct {
	attemptID string
	wakeCh    chan struct{}
	closeCh   chan struct{}
	closeOnce sync.Once
	woken     bool
	closed    bool
}

func (w *busReadStandbyWaiter) wake() {
	select {
	case w.wakeCh <- struct{}{}:
	default:
	}
}

func (w *busReadStandbyWaiter) close() {
	w.closeOnce.Do(func() {
		close(w.closeCh)
	})
}

type standbyWokenEntry struct {
	attemptID string
	at        time.Time
}

type busReadPendingAck struct {
	attemptID string
	inputs    map[string]string // pending_input_id -> raw body SHA-256
	expiresAt time.Time
}

func clampBusReadWaitMs(ms int) int {
	if ms <= 0 {
		return 0
	}
	if ms > maxBusReadWaitMs {
		return maxBusReadWaitMs
	}
	return ms
}

func isStandbyBlockedPresenceMode(mode string) bool {
	switch strings.TrimSpace(mode) {
	case protocol.TurnPresenceUnattended, protocol.TurnPresenceHebi8Patrol, protocol.TurnPresenceSubscribedWakeup:
		return true
	default:
		return false
	}
}

func (s *Server) registerBusReadStandby(taskID, attemptID string) (*busReadStandbyWaiter, func()) {
	taskID = strings.TrimSpace(taskID)
	attemptID = strings.TrimSpace(attemptID)
	w := &busReadStandbyWaiter{
		attemptID: attemptID,
		wakeCh:    make(chan struct{}, 1),
		closeCh:   make(chan struct{}),
	}
	s.standbyMu.Lock()
	if s.standbyWaiters == nil {
		s.standbyWaiters = map[string]*busReadStandbyWaiter{}
	}
	if prev := s.standbyWaiters[taskID]; prev != nil {
		prev.closed = true
		prev.close()
	}
	s.standbyWaiters[taskID] = w
	s.standbyMu.Unlock()

	var once sync.Once
	return w, func() {
		once.Do(func() {
			s.standbyMu.Lock()
			if s.standbyWaiters[taskID] == w {
				delete(s.standbyWaiters, taskID)
			}
			s.standbyMu.Unlock()
		})
	}
}

func (s *Server) finishBusReadStandbyWait(taskID string, w *busReadStandbyWaiter) bool {
	if w == nil {
		return false
	}
	taskID = strings.TrimSpace(taskID)
	s.standbyMu.Lock()
	defer s.standbyMu.Unlock()
	if s.standbyWaiters[taskID] == w {
		delete(s.standbyWaiters, taskID)
	}
	return w.woken && !w.closed
}

func (s *Server) hasBusReadStandby(taskID, attemptID string) bool {
	taskID = strings.TrimSpace(taskID)
	attemptID = strings.TrimSpace(attemptID)
	if taskID == "" {
		return false
	}
	s.standbyMu.Lock()
	defer s.standbyMu.Unlock()
	w := s.standbyWaiters[taskID]
	if w == nil || w.closed {
		return false
	}
	return attemptID == "" || w.attemptID == attemptID
}

func (s *Server) wakeBusReadStandby(taskID string) bool {
	return s.wakeBusReadStandbyForMsg(taskID, "")
}

func (s *Server) wakeBusReadStandbyForMsg(taskID, msgID string) bool {
	taskID = strings.TrimSpace(taskID)
	msgID = strings.TrimSpace(msgID)
	if taskID == "" {
		return false
	}
	s.standbyMu.Lock()
	defer s.standbyMu.Unlock()
	w := s.standbyWaiters[taskID]
	if w == nil || w.closed {
		return false
	}
	w.woken = true
	w.wake()
	if msgID != "" {
		s.recordStandbyWokenMsgLocked(msgID, w.attemptID)
	}
	return true
}

func (s *Server) beginBusReadPendingAck(taskID, attemptID string, inputs map[string]string) (*busReadPendingAck, []string) {
	taskID = strings.TrimSpace(taskID)
	attemptID = strings.TrimSpace(attemptID)
	if taskID == "" || attemptID == "" || len(inputs) == 0 {
		return nil, nil
	}
	now := time.Now()
	expiresAt := now.Add(busReadPendingAckTTL)
	s.standbyMu.Lock()
	defer s.standbyMu.Unlock()
	if s.standbyPendingAcks == nil {
		s.standbyPendingAcks = map[string]*busReadPendingAck{}
	}
	cur := s.standbyPendingAcks[taskID]
	if cur != nil && cur.attemptID == attemptID && now.Before(cur.expiresAt) {
		var added []string
		for k, v := range inputs {
			if _, exists := cur.inputs[k]; !exists {
				added = append(added, k)
			}
			cur.inputs[k] = v
		}
		cur.expiresAt = expiresAt
		return cur, added
	}
	copied := make(map[string]string, len(inputs))
	added := make([]string, 0, len(inputs))
	for k, v := range inputs {
		copied[k] = v
		added = append(added, k)
	}
	hold := &busReadPendingAck{
		attemptID: attemptID,
		inputs:    copied,
		expiresAt: expiresAt,
	}
	s.standbyPendingAcks[taskID] = hold
	return hold, added
}

func (s *Server) rollbackBusReadPendingAck(taskID, attemptID string, addedInputIDs []string) {
	if len(addedInputIDs) == 0 {
		return
	}
	s.releaseBusReadPendingAckInputs(taskID, attemptID, addedInputIDs)
}

func (s *Server) clearBusReadPendingAckForTask(taskID string) {
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return
	}
	s.standbyMu.Lock()
	delete(s.standbyPendingAcks, taskID)
	s.standbyMu.Unlock()
}

func (s *Server) releaseBusReadPendingAckInputs(taskID, attemptID string, inputIDs []string) {
	taskID = strings.TrimSpace(taskID)
	attemptID = strings.TrimSpace(attemptID)
	if taskID == "" || len(inputIDs) == 0 {
		return
	}
	s.standbyMu.Lock()
	cur := s.standbyPendingAcks[taskID]
	if cur != nil && (attemptID == "" || cur.attemptID == attemptID) {
		for _, id := range inputIDs {
			delete(cur.inputs, strings.TrimSpace(id))
		}
		if len(cur.inputs) == 0 {
			delete(s.standbyPendingAcks, taskID)
		}
	}
	s.standbyMu.Unlock()
}

func (s *Server) isInputHeldByPendingAck(taskID, attemptID, inputID, bodySHA256 string) bool {
	taskID = strings.TrimSpace(taskID)
	attemptID = strings.TrimSpace(attemptID)
	inputID = strings.TrimSpace(inputID)
	if taskID == "" || inputID == "" {
		return false
	}
	now := time.Now()
	s.standbyMu.Lock()
	defer s.standbyMu.Unlock()
	cur := s.standbyPendingAcks[taskID]
	if cur == nil {
		return false
	}
	if now.After(cur.expiresAt) {
		delete(s.standbyPendingAcks, taskID)
		return false
	}
	if attemptID != "" && cur.attemptID != attemptID {
		return false
	}
	heldHash, ok := cur.inputs[inputID]
	return ok && heldHash == bodySHA256
}

// hasActiveBusReadPendingAck reports (while the caller holds lockTaskMailbox(taskID))
// whether a two-phase bus_read(defer_ack=true) on attemptID is currently awaiting stdio ACK.
func (s *Server) hasActiveBusReadPendingAck(taskID, attemptID string) bool {
	taskID = strings.TrimSpace(taskID)
	attemptID = strings.TrimSpace(attemptID)
	if taskID == "" || attemptID == "" {
		return false
	}
	now := time.Now()
	s.standbyMu.Lock()
	defer s.standbyMu.Unlock()
	cur := s.standbyPendingAcks[taskID]
	if cur == nil {
		return false
	}
	if now.After(cur.expiresAt) || len(cur.inputs) == 0 {
		delete(s.standbyPendingAcks, taskID)
		return false
	}
	return cur.attemptID == attemptID
}

func (s *Server) recordStandbyWokenMsgLocked(msgID, attemptID string) {
	now := time.Now()
	if s.standbyWokenMsgIDs == nil {
		s.standbyWokenMsgIDs = map[string]standbyWokenEntry{}
	}
	if len(s.standbyWokenMsgIDs) >= 256 {
		cutoff := now.Add(-30 * time.Second)
		for k, v := range s.standbyWokenMsgIDs {
			if v.at.Before(cutoff) {
				delete(s.standbyWokenMsgIDs, k)
			}
		}
		if len(s.standbyWokenMsgIDs) >= 256 {
			s.standbyWokenMsgIDs = map[string]standbyWokenEntry{}
		}
	}
	s.standbyWokenMsgIDs[msgID] = standbyWokenEntry{attemptID: attemptID, at: now}
}

func (s *Server) markStandbyDeliveredMsgs(attemptID string, msgIDs []string) {
	if len(msgIDs) == 0 {
		return
	}
	s.standbyMu.Lock()
	for _, id := range msgIDs {
		if trimmed := strings.TrimSpace(id); trimmed != "" {
			s.recordStandbyWokenMsgLocked(trimmed, attemptID)
		}
	}
	s.standbyMu.Unlock()
}

func (s *Server) consumeStandbyWokenMsg(msgID, attemptID string) bool {
	msgID = strings.TrimSpace(msgID)
	if msgID == "" {
		return false
	}
	s.standbyMu.Lock()
	defer s.standbyMu.Unlock()
	entry, ok := s.standbyWokenMsgIDs[msgID]
	if !ok {
		return false
	}
	if attemptID != "" && entry.attemptID != "" && entry.attemptID != attemptID {
		return false
	}
	delete(s.standbyWokenMsgIDs, msgID)
	return true
}

func (s *Server) closeBusReadStandby(taskID string) {
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return
	}
	s.standbyMu.Lock()
	if w := s.standbyWaiters[taskID]; w != nil {
		delete(s.standbyWaiters, taskID)
		w.closed = true
		w.close()
	}
	s.standbyMu.Unlock()
}

func (s *Server) wasBusMsgRecentlyRead(msgID string) bool {
	msgID = strings.TrimSpace(msgID)
	if msgID == "" {
		return false
	}
	s.standbyMu.Lock()
	defer s.standbyMu.Unlock()
	entry, ok := s.standbyWokenMsgIDs[msgID]
	if !ok {
		return false
	}
	if time.Since(entry.at) > 30*time.Second {
		delete(s.standbyWokenMsgIDs, msgID)
		return false
	}
	return true
}

func (s *Server) closeAllBusReadStandby() {
	s.standbyMu.Lock()
	for _, w := range s.standbyWaiters {
		if w != nil {
			w.closed = true
			w.close()
		}
	}
	clear(s.standbyWaiters)
	clear(s.standbyPendingAcks)
	s.standbyMu.Unlock()
}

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
	if !protocol.IsActiveAttemptState(att.State) || att.CancelRequested {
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
	if s.bus != nil {
		unlockMailbox := s.bus.lockTaskMailbox(targetTaskID)
		defer unlockMailbox()
	}
	task, err := s.store.GetTask(ctx, targetTaskID)
	if err != nil || task.ArchivedAt != nil || strings.TrimSpace(task.ActiveAttemptID) == "" {
		return false
	}
	att, err := s.store.GetAttemptRecord(ctx, task.ActiveAttemptID)
	if err != nil || !protocol.IsActiveAttemptState(att.State) || att.CancelRequested || strings.TrimSpace(att.MachineID) == "" {
		return false
	}
	if s.consumeStandbyWokenMsg(msg.MsgID, att.AttemptID) {
		return true
	}
	if s.hasBusReadStandby(targetTaskID, att.AttemptID) {
		s.wakeBusReadStandbyForMsg(targetTaskID, msg.MsgID)
		return true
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
	if !protocol.IsActiveAttemptState(att.State) || att.CancelRequested || att.SteerInputID != "" {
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

	var unlockDrainMailbox func()
	if s.bus != nil {
		unlockDrainMailbox = s.bus.lockTaskMailbox(req.TaskID)
	}
	releaseDrainMailbox := func() {
		if unlockDrainMailbox != nil {
			fn := unlockDrainMailbox
			unlockDrainMailbox = nil
			fn()
		}
	}
	defer releaseDrainMailbox()

	// Coordinate under lockTaskMailbox with any in-flight two-phase bus_read(defer_ack=true)
	// delivery on this attempt so AGY PreInvocation never double-drains prior to ACK.
	skipHumanDrain := s.hasActiveBusReadPendingAck(req.TaskID, req.AttemptID)

	items := make([]runnerInTurnDrainItem, 0, len(candidateBus)+4)

	// 2. Atomically pop eligible human mode='inject' inputs from Hub SQLite within the exact formatted JSON byte budget.
	var (
		humanDrained []store.DrainedHumanInput
		usedBytes    int
	)
	if !skipHumanDrain {
		voiceSpokenLang := ""
		if vs, vsErr := s.store.GetVoiceSettings(r.Context()); vsErr == nil {
			voiceSpokenLang = vs.TTSSpokenLang
		}
		var humanEvents []protocol.EventRecord
		humanDrained, humanEvents, usedBytes, err = s.store.DrainInTurnHumanInputsWithFormatter(
			r.Context(), req.TaskID, req.AttemptID, "agy_hook", store.MaxInTurnDrainJSONBytes,
			func(h store.DrainedHumanInput) string {
				return formatVoiceInTurnPromptFields(h.Body, h.VoiceMode, h.VoiceInterrupt, h.VoiceStream, voiceSpokenLang)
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
	}

	// 3. Record durable bus injection events for bus items that fit in the remaining byte budget,
	// re-checking under lockTaskMailbox that no concurrent bus_read consumed them during PeekUnreadMessages.
	var (
		busRecords  []store.InTurnBusInjectionRecord
		busItems    []runnerInTurnDrainItem
		busReceipts []store.InjectedBusReceipt
	)
	if len(candidateBus) > 0 {
		recheckIDs := make([]string, 0, len(candidateBus))
		for _, cand := range candidateBus {
			recheckIDs = append(recheckIDs, cand.rec.MsgID)
		}
		deliveredNow, _ := s.store.FindBusWakeDeliveredMsgIDs(r.Context(), req.TaskID, recheckIDs)
		injectedNow, _ := s.store.FindBusInjectedMsgAckModes(r.Context(), req.TaskID, recheckIDs)
		for _, cand := range candidateBus {
			if deliveredNow[cand.rec.MsgID] || injectedNow[cand.rec.MsgID] != "" || s.wasBusMsgRecentlyRead(cand.rec.MsgID) {
				continue
			}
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

	releaseDrainMailbox()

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
	WaitMs          int                        `json:"wait_ms,omitempty"`
}

// Caller holds s.bus.lockTaskMailbox(taskID) (outer); mirrorPendingInputToBus acquires
// s.bus.lockTaskSync(taskID) (inner), preserving the strict mailbox -> sync lock order.
// Returns skipStandby=true when taskID already has queued next-turn work (e.g. DeferToNextTurn,
// route/config overrides, FollowupModeQueue, or non-followup queued inputs) or a native
// _session/steering input in flight, so bus_read(wait_ms>0) exits immediately without sleeping.
func (s *Server) mirrorEligiblePendingInputsForBusRead(ctx context.Context, taskID, attemptID string) (skipStandby bool) {
	items, err := s.store.ListPendingInputs(ctx, taskID)
	if err != nil || len(items) == 0 {
		return false
	}
	var taskSummary protocol.TaskSummary
	taskLoaded := false
	for _, pi := range items {
		if pi.State != protocol.PendingInputQueued {
			continue
		}
		if pi.Payload != nil {
			if sid, _ := pi.Payload["steeringInFlightAttemptId"].(string); strings.TrimSpace(sid) != "" {
				skipStandby = true
				continue
			}
		}
		if pi.Kind != protocol.PendingInputFollowup || strings.TrimSpace(pi.Body) == "" {
			skipStandby = true
			continue
		}
		if pi.Payload != nil {
			if modeStr, _ := pi.Payload["mode"].(string); protocol.FollowupMode(modeStr) == protocol.FollowupModeQueue {
				skipStandby = true
			}
		}
		eligible, _, _, iErr := s.store.InspectPendingInputForHook(ctx, taskID, pi.InputID, attemptID)
		if iErr != nil || !eligible {
			skipStandby = true
			continue
		}
		if !taskLoaded {
			t, tErr := s.store.GetTask(ctx, taskID)
			if tErr != nil {
				return skipStandby
			}
			taskSummary = t
			taskLoaded = true
		}
		actorKind := protocol.ActorHuman
		actorID := "user"
		switch pi.Source {
		case protocol.PendingSourcePA:
			actorKind = protocol.ActorPA
			actorID = "pa"
		case protocol.PendingSourceAgent:
			actorKind = protocol.ActorAgent
			actorID = "agent"
		case protocol.PendingSourceSystem:
			actorKind = protocol.ActorSystem
			actorID = "system"
		}
		s.mirrorPendingInputToBus(ctx, taskSummary, pi, actorKind, actorID)
	}
	return skipStandby
}

type busReadPassResult struct {
	resp          busReadMessagesResponse
	receipts      []protocol.BusInputReceipt
	receiptInputs map[string]string
	skipStandby   bool
}

// Caller holds s.bus.lockTaskMailbox(req.CallerTaskID).
func (s *Server) readBusMessagesOnce(
	ctx context.Context,
	req runnerDelegateBusReadRequest,
	reqMsgID string,
	standbyMode bool,
) (busReadPassResult, int, string, error) {
	var out busReadPassResult
	if reqMsgID == "" && !req.IncludeRead {
		out.skipStandby = s.mirrorEligiblePendingInputsForBusRead(ctx, req.CallerTaskID, req.CallerAttemptID)
	}
	resp, err := s.bus.ReadMessages(ctx, taskMailboxID(req.CallerTaskID), req.Limit, req.IncludeRead, reqMsgID)
	if err != nil {
		return out, 0, "", err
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
	deliveredByWake, _ := s.store.FindBusWakeDeliveredMsgIDs(ctx, req.CallerTaskID, candidateIDs)
	injectedAckModes, _ := s.store.FindBusInjectedMsgAckModes(ctx, req.CallerTaskID, candidateIDs)

	filtered := make([]busDirectMessage, 0, len(resp.Messages))
	maxReadHop := 0
	readTraceID := ""
	seenInputs := make(map[string]bool)
	var staleIDs []string
	var receipts []protocol.BusInputReceipt
	receiptInputs := map[string]string{}
	var standbyDeliveredBusMsgIDs []string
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
				if !req.IncludeRead && reqMsgID == "" && msg.MsgID != "" {
					standbyDeliveredBusMsgIDs = append(standbyDeliveredBusMsgIDs, msg.MsgID)
				}
			} else if standbyMode && msg.MsgID != "" {
				standbyDeliveredBusMsgIDs = append(standbyDeliveredBusMsgIDs, msg.MsgID)
			}
			filtered = append(filtered, msg)
			continue
		}
		eligible, terminal, body, e := s.store.InspectPendingInputForHook(ctx, req.CallerTaskID, pendingID, req.CallerAttemptID)
		if e != nil {
			return out, http.StatusInternalServerError, "ERR_PENDING_INPUT", e
		}
		if terminal && msg.State == "unread" {
			staleIDs = append(staleIDs, msg.MsgID)
		}
		if eligible {
			var payload map[string]any
			if pi, gErr := s.store.GetPendingInput(ctx, req.CallerTaskID, pendingID); gErr == nil {
				payload = pi.Payload
				if payload != nil {
					if sid, _ := payload["steeringInFlightAttemptId"].(string); strings.TrimSpace(sid) != "" {
						continue
					}
				}
			}
			bodyHash := store.InputBodyHash(body)
			if standbyMode && s.isInputHeldByPendingAck(req.CallerTaskID, req.CallerAttemptID, pendingID, bodyHash) {
				// Another standby bus_read on this attempt already handed this input to MCP and is awaiting ACK.
				continue
			}
			if seenInputs[pendingID] {
				if msg.State == "unread" {
					staleIDs = append(staleIDs, msg.MsgID)
				}
				continue
			}
			seenInputs[pendingID] = true
			if payload != nil {
				if vm, ok := payload["voiceMode"].(bool); ok && vm && !voiceSettingsLoaded {
					voiceSettingsLoaded = true
					if vs, vsErr := s.store.GetVoiceSettings(ctx); vsErr == nil {
						voiceSpokenLang = vs.TTSSpokenLang
					}
				}
			}
			msg.Body = formatVoiceInTurnPrompt(body, payload, voiceSpokenLang)
			filtered = append(filtered, msg)
			receipts = append(receipts, protocol.BusInputReceipt{
				MessageID: msg.MsgID, AttemptID: req.CallerAttemptID, BodySHA256: bodyHash,
			})
			receiptInputs[pendingID] = bodyHash
			continue
		}
		// Not currently queued: if include_read or exact msg_id lookup was requested and it was genuinely
		// dispatched before, keep latest body; if deleted/cancelled/withdrawn, drop it.
		if req.IncludeRead || reqMsgID != "" {
			if pi, gErr := s.store.GetPendingInput(ctx, req.CallerTaskID, pendingID); gErr == nil && pi.State == protocol.PendingInputDispatched {
				msg.Body = pi.Body
				filtered = append(filtered, msg)
			}
		}
	}
	if maxReadHop > 0 {
		_ = s.store.RaiseTaskAutoHopCount(ctx, req.CallerTaskID, maxReadHop, readTraceID)
	}
	if len(staleIDs) > 0 {
		_, _ = s.bus.AckMessages(ctx, taskMailboxID(req.CallerTaskID), staleIDs, nil)
	}
	if len(standbyDeliveredBusMsgIDs) > 0 {
		s.markStandbyDeliveredMsgs(req.CallerAttemptID, standbyDeliveredBusMsgIDs)
	}
	resp.Messages = filtered
	resp.RemainingUnread = max(0, resp.RemainingUnread-len(receipts)-len(staleIDs))
	s.resolveBusReadHopAlerts(ctx, req.CallerTaskID, reqMsgID, resp)
	out.resp = resp
	out.receipts = receipts
	out.receiptInputs = receiptInputs
	return out, 0, "", nil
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

	if req.Ack != nil {
		// Serialize bus_read ack with WakeClaimLoop delivery on the same task mailbox.
		unlockMailbox := s.bus.lockTaskMailbox(req.CallerTaskID)
		defer unlockMailbox()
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
	effectiveWaitMs := clampBusReadWaitMs(req.WaitMs)
	if req.IncludeRead || reqMsgID != "" {
		effectiveWaitMs = 0
	}
	standbyRequested := effectiveWaitMs > 0
	if standbyRequested {
		att, aErr := s.store.GetAttemptRecord(r.Context(), req.CallerAttemptID)
		if aErr != nil || !protocol.IsActiveAttemptState(att.State) || att.CancelRequested || att.SteerInputID != "" {
			effectiveWaitMs = 0
		} else {
			turnMode := strings.TrimSpace(att.TurnPresenceMode)
			if turnMode == "" {
				if task, tErr := s.store.GetTask(r.Context(), req.CallerTaskID); tErr == nil {
					turnMode = store.ResolveTurnPresenceMode(att.AttemptView, att.TriggerPayloadJSON, task.ParentTaskID, task.HumanSubscribed, "")
				}
			}
			if isStandbyBlockedPresenceMode(turnMode) {
				effectiveWaitMs = 0
			}
		}
	}
	if effectiveWaitMs > 0 && s.lifeCtx != nil && s.lifeCtx.Err() != nil {
		effectiveWaitMs = 0
	}

	var (
		waiter          *busReadStandbyWaiter
		unregister      func()
		ackHold         *busReadPendingAck
		ackHoldAddedIDs []string
	)

	// Serialize bus_read with WakeClaimLoop and in-turn followup/drain delivery on the same task mailbox,
	// registering standby ONLY after the initial unread pass confirms zero messages and releasing the lock BEFORE sleeping.
	unlockMailbox := s.bus.lockTaskMailbox(req.CallerTaskID)
	if effectiveWaitMs > 0 {
		s.closeBusReadStandby(req.CallerTaskID)
	}
	pass, errStatus, errCode, err := s.readBusMessagesOnce(r.Context(), req, reqMsgID, effectiveWaitMs > 0)
	if err == nil && req.DeferAck && len(pass.receiptInputs) > 0 {
		ackHold, ackHoldAddedIDs = s.beginBusReadPendingAck(req.CallerTaskID, req.CallerAttemptID, pass.receiptInputs)
	}
	if err == nil && len(pass.resp.Messages) == 0 && effectiveWaitMs > 0 && !pass.skipStandby {
		waiter, unregister = s.registerBusReadStandby(req.CallerTaskID, req.CallerAttemptID)
		defer unregister()
		// Re-check lifecycle and attempt state AFTER publishing waiter into standbyWaiters so a concurrent
		// Shutdown / CancelTask / DeleteTask / AttemptComplete (which runs outside lockTaskMailbox and may
		// have called closeBusReadStandby while readBusMessagesOnce was in flight) can never leave
		// bus_read sleeping on a cancelled, terminal, or shutting-down server.
		if s.lifeCtx != nil && s.lifeCtx.Err() != nil {
			unregister()
			waiter = nil
		} else if att, aErr := s.store.GetAttemptRecord(r.Context(), req.CallerAttemptID); aErr != nil || !protocol.IsActiveAttemptState(att.State) || att.CancelRequested || att.SteerInputID != "" {
			unregister()
			waiter = nil
		}
	}
	unlockMailbox()
	if err != nil {
		if errStatus != 0 {
			writeAPIError(w, errStatus, errCode, err.Error())
		} else {
			writeBusUpstreamError(w, err)
		}
		return
	}

	if waiter != nil {
		timer := time.NewTimer(time.Duration(effectiveWaitMs) * time.Millisecond)
		defer timer.Stop()
		var lifeDone <-chan struct{}
		if s.lifeCtx != nil {
			lifeDone = s.lifeCtx.Done()
		}
		select {
		case <-waiter.closeCh:
		case <-lifeDone:
		case <-r.Context().Done():
		case <-timer.C:
		case <-waiter.wakeCh:
		}
		unlockPost := s.bus.lockTaskMailbox(req.CallerTaskID)
		lifeAlive := s.lifeCtx == nil || s.lifeCtx.Err() == nil
		shouldReadAfterWake := s.finishBusReadStandbyWait(req.CallerTaskID, waiter) && r.Context().Err() == nil && lifeAlive
		if shouldReadAfterWake {
			if att, aErr := s.store.GetAttemptRecord(r.Context(), req.CallerAttemptID); aErr != nil || !protocol.IsActiveAttemptState(att.State) || att.CancelRequested || att.SteerInputID != "" {
				shouldReadAfterWake = false
			}
		}
		if !shouldReadAfterWake {
			unlockPost()
			emptyResp := busReadMessagesResponse{Messages: []busDirectMessage{}}
			if r.Context().Err() == nil && lifeAlive {
				if ur, uErr := s.store.GetTaskHumanReadStatus(r.Context(), req.CallerTaskID); uErr == nil && ur != "" {
					emptyResp.UserRead = ur
				}
			}
			writeJSON(w, http.StatusOK, emptyResp)
			return
		}
		pass, errStatus, errCode, err = s.readBusMessagesOnce(r.Context(), req, reqMsgID, true)
		if err == nil && req.DeferAck && len(pass.receiptInputs) > 0 {
			ackHold, ackHoldAddedIDs = s.beginBusReadPendingAck(req.CallerTaskID, req.CallerAttemptID, pass.receiptInputs)
		}
		unlockPost()
		if err != nil {
			if errStatus != 0 {
				writeAPIError(w, errStatus, errCode, err.Error())
			} else {
				writeBusUpstreamError(w, err)
			}
			return
		}
	}
	if unregister != nil {
		unregister()
	}

	resp := pass.resp
	if standbyRequested && effectiveWaitMs == 0 && len(resp.Messages) == 0 {
		resp.StandbyIgnored = true
		resp.StandbyNote = "wait_ms standby is disabled in unattended/background turns; do not poll bus_read in a loop—end your turn (or use h8o bg run for local long commands) and Orbit will wake this session on new mail or job completion."
	}
	if ur, uErr := s.store.GetTaskHumanReadStatus(r.Context(), req.CallerTaskID); uErr == nil && ur != "" {
		resp.UserRead = ur
	}
	receipts := pass.receipts
	if req.DeferAck || len(receipts) == 0 {
		resp.Receipts = receipts
		if ackHold == nil {
			writeJSON(w, http.StatusOK, resp)
			return
		}
		body, mErr := json.Marshal(resp)
		if mErr != nil {
			s.rollbackBusReadPendingAck(req.CallerTaskID, req.CallerAttemptID, ackHoldAddedIDs)
			writeAPIError(w, http.StatusInternalServerError, "ERR_INPUT_READ", mErr.Error())
			return
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		if n, wErr := w.Write(body); wErr != nil || n != len(body) {
			s.rollbackBusReadPendingAck(req.CallerTaskID, req.CallerAttemptID, ackHoldAddedIDs)
		}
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
	unlockConfirm := s.bus.lockTaskMailbox(req.CallerTaskID)
	defer unlockConfirm()
	if err := s.confirmInTurnInputs(detCtx, req.CallerTaskID, req.CallerAttemptID, receipts); err != nil {
		log.Printf("hub bus: confirm legacy in-turn read: %v", err)
	}
}

// Caller holds the task mailbox lock. Resolve input IDs from busd, never from
// client-provided routing. A stale ACK cannot consume an edit or a new turn.
func (s *Server) confirmInTurnInputs(ctx context.Context, taskID, attemptID string, receipts []protocol.BusInputReceipt) error {
	mb := taskMailboxID(taskID)
	var ack []string
	var settledInputs []string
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
			settledInputs = append(settledInputs, pendingID)
		} else {
			_, terminal, _, err := s.store.InspectPendingInputForHook(ctx, taskID, pendingID, attemptID)
			if err != nil {
				return err
			}
			if terminal {
				ack = append(ack, m.MsgID)
				settledInputs = append(settledInputs, pendingID)
			}
		}
	}
	if len(settledInputs) > 0 {
		s.releaseBusReadPendingAckInputs(taskID, attemptID, settledInputs)
	}
	_, err := s.bus.AckMessages(ctx, mb, ack, nil)
	return err
}
