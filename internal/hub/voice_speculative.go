package hub

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

const (
	defaultVoiceSpecWaitTimeout          = 20 * time.Second
	defaultVoiceTailInFlightPollInterval = 25 * time.Millisecond
	defaultVoiceTailInFlightWaitTimeout  = 1500 * time.Millisecond
	voiceSpecGateTTL                     = 60 * time.Second
	voiceSpecParkedAckTimeout            = 2 * time.Second
	rawVoiceAudioPromptCue               = `[Raw user voice audio is attached alongside the local ASR reference transcript below: evaluate actual pronunciation, stress, rhythm, linking, and any mispronounced or dropped words directly from the attached audio waveform rather than trusting ASR auto-correction.]`
	voiceTailCheckInstruction              = `User finished speaking with voice_tail above (your unpublished draft was NOT shown or spoken, and write restrictions for this utterance are now lifted). Branch 1: If voice_tail does NOT materially invalidate your draft, immediately call bus_say(to="user", ...) with the ready answer (incorporating any minor constraint). Branch 2: If voice_tail changes direction or requires new investigation/reorganization, FIRST immediately call bus_say(to="user", ...) with one short spoken sentence letting the user know you caught the change and are reorganizing, THEN compute and send the updated answer.`
	voiceTailConcurrentConsumedInstruction = `A concurrent bus_say call already consumed the user's voice_tail above (this pre-tail unpublished draft was NOT shown or spoken). Do NOT resend this stale draft blindly; reconcile with the full utterance (prefix + voice_tail) and send only one updated bus_say(to="user", ...) if still needed.`
)

type voiceSpeculativeState struct {
	mu                   sync.Mutex
	gates                map[string]*voiceSpeculativeUtterance
	waitTimeout          time.Duration
	inFlightPollInterval time.Duration
	inFlightWaitTimeout  time.Duration
}

type voiceSpeculativeUtterance struct {
	utteranceID       string
	attemptID         string
	prefixText        string
	tailText          string
	tailInputID       string
	committed         bool
	trivialTail       bool
	canceled          bool
	tailConsumed      bool
	busSayWaiting     bool
	busSayWaiters     int
	commitCh          chan struct{}
	commitClosed      bool
	tailConsumedAckCh chan bool
	createdAt         time.Time
}

func (g *voiceSpeculativeUtterance) closeCommitChLocked() {
	if g != nil && !g.commitClosed && g.commitCh != nil {
		g.commitClosed = true
		close(g.commitCh)
	}
}

var trivialVoiceTailClosers = map[string]struct{}{
	"嗯": {}, "嗯嗯": {}, "好": {}, "好的": {}, "好吧": {},
	"对": {}, "对的": {}, "对啊": {}, "行": {}, "行吧": {},
	"就这样": {}, "就这样吧": {}, "就这些": {}, "差不多": {}, "差不多就这样": {},
	"没了": {}, "没有了": {}, "谢谢": {}, "谢了": {},
	"okay": {}, "ok": {}, "alright": {}, "right": {}, "yeah": {},
	"yep": {}, "yes": {}, "yup": {}, "thanks": {}, "thank you": {},
	"that's it": {}, "thats it": {}, "that is it": {},
	"はい": {}, "うん": {}, "いいよ": {}, "以上": {}, "以上です": {}, "ありがとう": {},
}

func isTrivialVoiceTail(raw string) bool {
	trimmed := strings.TrimFunc(strings.TrimSpace(raw), func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsPunct(r) || unicode.IsSymbol(r)
	})
	if trimmed == "" {
		return true
	}
	norm := strings.ToLower(strings.Join(strings.Fields(trimmed), " "))
	_, ok := trivialVoiceTailClosers[norm]
	return ok
}

func normalizeVoiceStreamNote(note *protocol.VoiceStreamNote) (*protocol.VoiceStreamNote, error) {
	if note == nil {
		return nil, nil
	}
	uid := strings.TrimSpace(note.UtteranceID)
	if uid == "" || !note.Stage.IsValid() {
		return nil, fmt.Errorf("voiceStream requires valid utteranceId and stage (prefix|commit)")
	}
	return &protocol.VoiceStreamNote{
		UtteranceID: truncateVoiceRunes(uid, 128),
		Stage:       note.Stage,
		FullText:    truncateVoiceRunes(note.FullText, protocol.MaxVoiceSpokenRunes),
	}, nil
}

// fenceRequestsWithVoiceSpecBypass delegates all routes to s.fenceRequests except
// /api/runner/delegate/bus-say, which acquires s.enterWrite() inside handleRunnerDelegateBusSay
// AFTER any parked speculative tail-gate wait so handover writeGate.Lock() never stalls.
func (s *Server) fenceRequestsWithVoiceSpecBypass(next http.Handler) http.Handler {
	fenced := s.fenceRequests(next)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/runner/delegate/bus-say" {
			next.ServeHTTP(w, r)
			return
		}
		fenced.ServeHTTP(w, r)
	})
}

func hasAudioPromptAttachment(attachments []protocol.PromptAttachment) bool {
	for _, a := range attachments {
		if strings.HasPrefix(strings.ToLower(strings.TrimSpace(a.MimeType)), "audio/") {
			return true
		}
	}
	return false
}

func decorateRawVoiceAudioPrompt(message string, voiceMode bool, attachments []protocol.PromptAttachment) string {
	if !voiceMode || !hasAudioPromptAttachment(attachments) {
		return message
	}
	trimmed := strings.TrimSpace(message)
	if trimmed == "" {
		return rawVoiceAudioPromptCue
	}
	return rawVoiceAudioPromptCue + "\n" + trimmed
}

func formatVoiceSpeculativePrefixCue(vs *protocol.VoiceStreamNote) string {
	if vs == nil || vs.Stage != protocol.VoiceStreamPrefix || strings.TrimSpace(vs.UtteranceID) == "" {
		return ""
	}
	return fmt.Sprintf(
		`[Voice speculative prefix (utteranceId=%s) — user is STILL speaking their sentence tail: OVERRIDE any prior reflex-ack rule — DO NOT emit a filler ack and DO NOT modify files, run mutating commands, or spawn tasks yet. Perform read-only checks / reasoning on this core prefix and call bus_say(to="user", ...) directly with your substantive drafted answer; Hub will hold delivery until the user pauses and return any trailing words.]`,
		strings.TrimSpace(vs.UtteranceID),
	)
}

func buildVoiceSpeculativeTurnPresenceDirective(mode, spokenLang string) string {
	dir := buildTurnPresenceBaseForMode(mode, false)
	if dir == "" {
		return ""
	}
	const closeTag = "</turn_presence>"
	if !strings.HasSuffix(dir, closeTag) {
		return dir
	}
	clause := " Voice Mode is active (speculative prefix turn): (1) DO NOT emit a filler/reflex ack before tools while the user is still finishing their sentence tail; perform read-only checks/reasoning and call bus_say(to=\"user\", ...) with your substantive drafted answer (Hub holds delivery until EOT). (2) TTS speaks ONLY spoken/body—keep every body to 1-2 short natural spoken sentences (target <=45 spoken CJK/Japanese chars or <=25 English words per bubble; zero code blocks, Markdown tables, or long paths), put visual structure in detail, and call bus_read(wait_ms=45000) after your concluding bus_say."
	if lang := strings.TrimSpace(spokenLang); lang != "" {
		clause += fmt.Sprintf(" (3) TTS spoken language is %s: when it differs from the written language, write concise screen text in body and natural spoken %s in spoken; omit spoken when written and spoken languages match.", lang, lang)
	}
	return strings.TrimSuffix(dir, closeTag) + clause + closeTag
}

// decorateVoiceSpeculativeIdlePrompt prepends the speculative prefix cue and appends a
// conflict-free <turn_presence> directive (suppressing scheduler.go's reflex-ack clause)
// directly on idle-attempt dispatch prompts without modifying scheduler.go.
func (s *Server) decorateVoiceSpeculativeIdlePrompt(
	ctx context.Context,
	task protocol.TaskSummary,
	att store.AttemptRecord,
	prompt, rawMessage string,
	vs *protocol.VoiceStreamNote,
) string {
	cue := formatVoiceSpeculativePrefixCue(vs)
	if cue == "" {
		return prompt
	}
	if rawMessage != "" && strings.HasSuffix(prompt, rawMessage) {
		prefix := strings.TrimSuffix(prompt, rawMessage)
		if prefix != "" && !strings.HasSuffix(prefix, "\n\n") {
			prefix = strings.TrimRight(prefix, "\n") + "\n\n"
		}
		prompt = prefix + cue + "\n\n" + rawMessage
	} else {
		prompt = cue + "\n\n" + prompt
	}
	if !hasTurnPresenceDirective(prompt) && !strings.HasPrefix(strings.TrimSpace(rawMessage), "/") {
		humanSub := task.ProjectID != protocol.PAProjectID && task.HumanSubscribed
		turnMode := store.ResolveTurnPresenceMode(att.AttemptView, att.TriggerPayloadJSON, task.ParentTaskID, humanSub, rawMessage)
		if turnMode == protocol.TurnPresenceHumanPresent || turnMode == protocol.TurnPresenceHebi8Human {
			spokenLang := ""
			if vsCfg, err := s.store.GetVoiceSettings(ctx); err == nil {
				spokenLang = vsCfg.TTSSpokenLang
			}
			if tp := buildVoiceSpeculativeTurnPresenceDirective(turnMode, spokenLang); tp != "" {
				prompt = prompt + "\n\n" + tp
			}
		}
	}
	return prompt
}

func (s *Server) applyVoiceInterruptForFollowup(
	ctx context.Context,
	taskID string,
	req protocol.FollowupTaskRequest,
	paIdemp *store.PAActionIdempotencySpec,
	cleanVoiceStream *protocol.VoiceStreamNote,
) *protocol.VoiceInterruptNote {
	if req.VoiceInterrupt == nil {
		return nil
	}
	evID := strings.TrimSpace(req.VoiceInterrupt.EventID)
	hb := truncateVoiceRunes(req.VoiceInterrupt.HeardBody, protocol.MaxVoiceSpokenRunes)
	hs := truncateVoiceRunes(req.VoiceInterrupt.HeardSpoken, protocol.MaxVoiceSpokenRunes)
	if evID == "" || hb == "" {
		return nil
	}
	clean := &protocol.VoiceInterruptNote{EventID: evID, HeardBody: hb, HeardSpoken: hs}
	reqIdemp := voiceInterruptIdempKeyFromContext(ctx)
	if reqIdemp == "" && paIdemp != nil {
		reqIdemp = paIdemp.Key
	}
	idemKey := voiceInterruptFollowupIdempotencyKey(taskID, reqIdemp, clean, req.Message)
	intEv, origEvID, _, intErr := s.store.RecordBusSayToUserInterrupt(
		ctx, taskID, clean.EventID, clean.HeardBody, clean.HeardSpoken, idemKey,
	)
	if intErr == nil {
		s.broker.Broadcast(intEv)
		if origEvID != "" {
			clean.EventID = origEvID
		}
	} else if !errors.Is(intErr, store.ErrNotFound) && !errors.Is(intErr, store.ErrInvalidInput) {
		log.Printf("hub: best-effort voice interrupt truncation on %s failed: %v", taskID, intErr)
	}
	if cleanVoiceStream == nil {
		s.cancelVoiceSpeculativeGate(taskID)
	}
	return clean
}

func (s *Server) openVoiceSpeculativeGate(taskID, utteranceID, prefixText string) *voiceSpeculativeUtterance {
	taskID = strings.TrimSpace(taskID)
	utteranceID = strings.TrimSpace(utteranceID)
	if taskID == "" || utteranceID == "" {
		return nil
	}
	gate := &voiceSpeculativeUtterance{
		utteranceID: utteranceID,
		prefixText:  strings.TrimSpace(prefixText),
		commitCh:    make(chan struct{}),
		createdAt:   time.Now(),
	}
	s.voiceSpec.mu.Lock()
	if s.voiceSpec.gates == nil {
		s.voiceSpec.gates = map[string]*voiceSpeculativeUtterance{}
	}
	if prev := s.voiceSpec.gates[taskID]; prev != nil {
		prev.canceled = true
		prev.closeCommitChLocked()
	}
	s.voiceSpec.gates[taskID] = gate
	s.voiceSpec.mu.Unlock()
	return gate
}

func (s *Server) bindVoiceSpeculativeGateAttempt(taskID string, gate *voiceSpeculativeUtterance, attemptID string) {
	if gate == nil || strings.TrimSpace(attemptID) == "" {
		return
	}
	s.voiceSpec.mu.Lock()
	if s.voiceSpec.gates[taskID] == gate {
		gate.attemptID = strings.TrimSpace(attemptID)
	}
	s.voiceSpec.mu.Unlock()
}

func (s *Server) cancelVoiceSpeculativeGateIfSame(taskID string, gate *voiceSpeculativeUtterance) {
	if gate == nil {
		return
	}
	s.voiceSpec.mu.Lock()
	if s.voiceSpec.gates[taskID] == gate {
		delete(s.voiceSpec.gates, taskID)
	}
	gate.canceled = true
	gate.closeCommitChLocked()
	s.voiceSpec.mu.Unlock()
}

func (s *Server) cancelVoiceSpeculativeGate(taskID string) {
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return
	}
	s.voiceSpec.mu.Lock()
	if prev := s.voiceSpec.gates[taskID]; prev != nil {
		prev.canceled = true
		prev.closeCommitChLocked()
		// Retain a canceled pre-bus_say gate so the first late speculative draft on the
		// same attempt hits Case 2 (canceled_by_user) instead of leaking to timeline/TTS.
		if prev.busSayWaiting || prev.committed {
			delete(s.voiceSpec.gates, taskID)
		}
	}
	s.voiceSpec.mu.Unlock()
}

func (s *Server) clearCanceledVoiceSpeculativeGate(taskID string) {
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return
	}
	s.voiceSpec.mu.Lock()
	if prev := s.voiceSpec.gates[taskID]; prev != nil && prev.canceled {
		delete(s.voiceSpec.gates, taskID)
	}
	s.voiceSpec.mu.Unlock()
}

func (s *Server) cancelAllVoiceSpeculativeGates() {
	s.voiceSpec.mu.Lock()
	for _, g := range s.voiceSpec.gates {
		if g != nil {
			g.canceled = true
			g.closeCommitChLocked()
		}
	}
	clear(s.voiceSpec.gates)
	s.voiceSpec.mu.Unlock()
}

// handleVoiceSpeculativeCommit short-circuits empty/trivial tails (200 OK, zero duplicate
// timeline bubble, 0ms release of parked bus_say) and idempotent duplicate commits.
// All substantive tails return handled=false so they persist durably via SubmitFollowupAtomic.
func (s *Server) handleVoiceSpeculativeCommit(
	task protocol.TaskSummary,
	req protocol.FollowupTaskRequest,
	vs *protocol.VoiceStreamNote,
) (handled bool, resp protocol.FollowupTaskResponse, status int) {
	taskID := task.TaskID
	tailText := strings.TrimSpace(req.Message)
	trivial := isTrivialVoiceTail(tailText)

	s.voiceSpec.mu.Lock()
	gate := s.voiceSpec.gates[taskID]
	matched := gate != nil && gate.utteranceID == vs.UtteranceID && !gate.canceled
	if !matched {
		s.voiceSpec.mu.Unlock()
		if trivial {
			return true, protocol.FollowupTaskResponse{Mode: protocol.FollowupModeInject, Task: task}, http.StatusOK
		}
		return false, resp, 0
	}
	if gate.committed {
		s.voiceSpec.mu.Unlock()
		return true, protocol.FollowupTaskResponse{Mode: protocol.FollowupModeInject, Task: task}, http.StatusOK
	}
	if trivial {
		gate.committed = true
		gate.trivialTail = true
		gate.closeCommitChLocked()
		if !gate.busSayWaiting && s.voiceSpec.gates[taskID] == gate {
			delete(s.voiceSpec.gates, taskID)
		}
		s.voiceSpec.mu.Unlock()
		return true, protocol.FollowupTaskResponse{Mode: protocol.FollowupModeInject, Task: task}, http.StatusOK
	}
	s.voiceSpec.mu.Unlock()
	return false, resp, 0
}

func (s *Server) hasParkedVoiceSpeculativeBusSay(taskID, utteranceID string) bool {
	s.voiceSpec.mu.Lock()
	defer s.voiceSpec.mu.Unlock()
	g := s.voiceSpec.gates[taskID]
	return g != nil && g.utteranceID == utteranceID && !g.canceled && !g.committed && g.busSayWaiting
}

// handoffVoiceTailToParkedBusSay transfers an already-persisted queued tailInputID to a
// parked bus_say waiter and waits for atomic consumption confirmation. Caller MUST NOT hold
// lockTaskMailbox(taskID) while waiting. Returns true iff the parked bus_say actually
// consumed tailInputID; returning false leaves tailInputID queued so normal inject/steering
// delivers it with zero loss.
func (s *Server) bindVoiceSpeculativeAttempt(taskID string, gate *voiceSpeculativeUtterance, subRes store.SubmitFollowupResult) {
	if gate == nil {
		return
	}
	if subRes.Attempt != nil {
		s.bindVoiceSpeculativeGateAttempt(taskID, gate, subRes.Attempt.AttemptID)
	} else if subRes.ActiveAttempt != nil {
		s.bindVoiceSpeculativeGateAttempt(taskID, gate, subRes.ActiveAttempt.AttemptID)
	}
}

func (s *Server) tryHandoffVoiceTailToParkedBusSay(
	ctx context.Context,
	taskID string,
	vs *protocol.VoiceStreamNote,
	msg string,
	subRes store.SubmitFollowupResult,
	releaseMailbox func(),
) (protocol.FollowupTaskResponse, bool) {
	if vs == nil || subRes.PendingInput == nil || !s.hasParkedVoiceSpeculativeBusSay(taskID, vs.UtteranceID) {
		return protocol.FollowupTaskResponse{}, false
	}
	releaseMailbox()
	if !s.handoffVoiceTailToParkedBusSay(ctx, taskID, vs.UtteranceID, msg, subRes.PendingInput.InputID) {
		return protocol.FollowupTaskResponse{}, false
	}
	curTask := subRes.Task
	if refreshed, rErr := s.store.GetTask(ctx, taskID); rErr == nil {
		curTask = refreshed
	}
	return protocol.FollowupTaskResponse{Mode: protocol.FollowupModeInject, Task: curTask}, true
}

func (s *Server) handoffVoiceTailToParkedBusSay(
	ctx context.Context,
	taskID, utteranceID, tailText, tailInputID string,
) bool {
	taskID = strings.TrimSpace(taskID)
	utteranceID = strings.TrimSpace(utteranceID)
	tailInputID = strings.TrimSpace(tailInputID)
	if taskID == "" || utteranceID == "" || tailInputID == "" {
		return false
	}
	s.voiceSpec.mu.Lock()
	gate := s.voiceSpec.gates[taskID]
	if gate == nil || gate.utteranceID != utteranceID || gate.canceled || gate.committed || !gate.busSayWaiting {
		s.voiceSpec.mu.Unlock()
		return false
	}
	ackCh := make(chan bool, 1)
	gate.tailText = strings.TrimSpace(tailText)
	gate.tailInputID = tailInputID
	gate.tailConsumedAckCh = ackCh
	gate.committed = true
	gate.closeCommitChLocked()
	s.voiceSpec.mu.Unlock()

	timer := time.NewTimer(voiceSpecParkedAckTimeout)
	defer timer.Stop()
	select {
	case consumed := <-ackCh:
		return consumed
	case <-ctx.Done():
		return false
	case <-timer.C:
		return false
	}
}

func (s *Server) completeVoiceSpeculativeCommitWithInput(
	taskID, utteranceID, tailText, tailInputID string,
	dispatchedNewAttempt bool,
) {
	taskID = strings.TrimSpace(taskID)
	utteranceID = strings.TrimSpace(utteranceID)
	tailText = strings.TrimSpace(tailText)
	tailInputID = strings.TrimSpace(tailInputID)

	s.voiceSpec.mu.Lock()
	gate := s.voiceSpec.gates[taskID]
	if gate != nil && gate.utteranceID == utteranceID && !gate.canceled && !gate.committed {
		gate.tailText = tailText
		gate.tailInputID = tailInputID
		gate.committed = true
		if dispatchedNewAttempt && tailInputID == "" {
			gate.tailConsumed = true
			delete(s.voiceSpec.gates, taskID)
		}
		gate.closeCommitChLocked()
	}
	s.voiceSpec.mu.Unlock()
}

func buildHeldForTailCheckResponse(utteranceID, tailText, draftBody string) map[string]any {
	return map[string]any{
		"delivered":              "held_for_tail_check",
		"utterance_id":           utteranceID,
		"voice_tail":             tailText,
		"unpublished_draft_body": draftBody,
		"instruction":            voiceTailCheckInstruction,
	}
}

func buildConcurrentHeldForTailCheckResponse(utteranceID, tailText, draftBody string) map[string]any {
	return map[string]any{
		"delivered":              "held_for_tail_check",
		"utterance_id":           utteranceID,
		"voice_tail":             tailText,
		"unpublished_draft_body": draftBody,
		"tail_already_consumed":  true,
		"instruction":            voiceTailConcurrentConsumedInstruction,
	}
}

type voiceTailConsumeOutcome int

const (
	voiceTailAlreadyConsumed voiceTailConsumeOutcome = iota
	voiceTailConsumed
	voiceTailInFlight
	voiceTailConsumeFenced
	voiceTailConsumeError
)

func (s *Server) consumeVoiceTailPendingInput(ctx context.Context, taskID, attemptID, tailInputID string) (voiceTailConsumeOutcome, string) {
	tailInputID = strings.TrimSpace(tailInputID)
	if tailInputID == "" {
		return voiceTailAlreadyConsumed, ""
	}
	if !s.enterWrite() {
		return voiceTailConsumeFenced, ""
	}
	var unlockMailbox func()
	if s.bus != nil {
		unlockMailbox = s.bus.lockTaskMailbox(taskID)
	}
	releaseLocks := func() {
		if unlockMailbox != nil {
			fn := unlockMailbox
			unlockMailbox = nil
			fn()
		}
		s.writeGate.RUnlock()
	}

	pi, err := s.store.GetPendingInput(ctx, taskID, tailInputID)
	if errors.Is(err, store.ErrNotFound) {
		releaseLocks()
		return voiceTailAlreadyConsumed, ""
	}
	if err != nil {
		releaseLocks()
		return voiceTailConsumeError, ""
	}
	if pi.State != protocol.PendingInputQueued {
		releaseLocks()
		return voiceTailAlreadyConsumed, ""
	}
	if sid, _ := pi.Payload["steeringInFlightAttemptId"].(string); strings.TrimSpace(sid) != "" {
		releaseLocks()
		return voiceTailInFlight, ""
	}
	if s.isInputHeldByPendingAck(taskID, attemptID, tailInputID, store.InputBodyHash(pi.Body)) {
		releaseLocks()
		return voiceTailInFlight, ""
	}

	status, latestBody, ev, cErr := s.store.ConsumePendingHumanInputInTurn(ctx, taskID, tailInputID, attemptID, "voice_tail_gate")
	releaseLocks()
	if cErr != nil {
		return voiceTailConsumeError, ""
	}
	switch status {
	case store.PendingHumanConsumed:
		if ev != nil {
			s.broker.Broadcast(*ev)
		}
		s.ackPendingInputMirrorAsync(taskID, tailInputID)
		return voiceTailConsumed, latestBody
	case store.PendingHumanSteeringInFlight:
		return voiceTailInFlight, ""
	default:
		return voiceTailAlreadyConsumed, ""
	}
}

func (s *Server) voiceTailInFlightTimings() (time.Duration, time.Duration) {
	s.voiceSpec.mu.Lock()
	poll := s.voiceSpec.inFlightPollInterval
	timeout := s.voiceSpec.inFlightWaitTimeout
	s.voiceSpec.mu.Unlock()
	if poll <= 0 {
		poll = defaultVoiceTailInFlightPollInterval
	}
	if timeout <= 0 {
		timeout = defaultVoiceTailInFlightWaitTimeout
	}
	return poll, timeout
}

// consumeVoiceTailPendingInputWithWait waits lock-free (neither writeGate nor task mailbox
// lock held across sleeps) when native _session/steering or bus_read defer_ack briefly owns
// tailInputID, polling until ownership resolves (deferred -> consume, injected -> deliver)
// or the bounded window/context expires.
func (s *Server) consumeVoiceTailPendingInputWithWait(
	ctx context.Context,
	taskID, attemptID, tailInputID string,
) (voiceTailConsumeOutcome, string) {
	outcome, body := s.consumeVoiceTailPendingInput(ctx, taskID, attemptID, tailInputID)
	if outcome != voiceTailInFlight {
		return outcome, body
	}
	pollInterval, maxWait := s.voiceTailInFlightTimings()
	deadline := time.NewTimer(maxWait)
	defer deadline.Stop()
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()
	var lifeDone <-chan struct{}
	if s.lifeCtx != nil {
		lifeDone = s.lifeCtx.Done()
	}
	for {
		select {
		case <-ctx.Done():
			return voiceTailInFlight, ""
		case <-s.demoted:
			return voiceTailConsumeFenced, ""
		case <-lifeDone:
			return voiceTailConsumeFenced, ""
		case <-deadline.C:
			return s.consumeVoiceTailPendingInput(ctx, taskID, attemptID, tailInputID)
		case <-ticker.C:
			outcome, body = s.consumeVoiceTailPendingInput(ctx, taskID, attemptID, tailInputID)
			if outcome != voiceTailInFlight {
				return outcome, body
			}
		}
	}
}

type voiceSpecBusSayResult struct {
	action     string // "deliver" | "respond" | "error"
	payload    map[string]any
	errStatus  int
	errCode    string
	errMessage string
}

// reconcileVoiceSpeculativeBusSay intercepts bus_say(to="user") when a speculative voice prefix
// gate is active on taskID. Never holds voiceSpec.mu or writeGate across the wait.
func (s *Server) reconcileVoiceSpeculativeBusSay(
	ctx context.Context,
	taskID, attemptID, draftBody, draftDetail string,
) voiceSpecBusSayResult {
	unpublished := draftBody
	if unpublished == "" {
		unpublished = draftDetail
	}

	s.voiceSpec.mu.Lock()
	gate := s.voiceSpec.gates[taskID]
	if gate == nil {
		s.voiceSpec.mu.Unlock()
		return voiceSpecBusSayResult{action: "deliver"}
	}
	if !gate.committed && !gate.canceled && time.Since(gate.createdAt) > voiceSpecGateTTL {
		delete(s.voiceSpec.gates, taskID)
		gate.canceled = true
		gate.closeCommitChLocked()
		s.voiceSpec.mu.Unlock()
		return voiceSpecBusSayResult{action: "deliver"}
	}

	// Case 1: Gate is open -> park until EOT commit, cancel, request ctx cancel, or timeout.
	if !gate.committed && !gate.canceled {
		gate.busSayWaiters++
		gate.busSayWaiting = true
		if gate.attemptID == "" && strings.TrimSpace(attemptID) != "" {
			gate.attemptID = strings.TrimSpace(attemptID)
		}
		commitCh := gate.commitCh
		utteranceID := gate.utteranceID
		waitTimeout := s.voiceSpec.waitTimeout
		if waitTimeout <= 0 {
			waitTimeout = defaultVoiceSpecWaitTimeout
		}
		s.voiceSpec.mu.Unlock()

		timer := time.NewTimer(waitTimeout)
		defer timer.Stop()
		var lifeDone <-chan struct{}
		if s.lifeCtx != nil {
			lifeDone = s.lifeCtx.Done()
		}
		timedOut := false
		select {
		case <-commitCh:
		case <-ctx.Done():
		case <-s.demoted:
		case <-lifeDone:
		case <-timer.C:
			timedOut = true
		}

		s.voiceSpec.mu.Lock()
		if gate.busSayWaiters > 0 {
			gate.busSayWaiters--
		}
		gate.busSayWaiting = gate.busSayWaiters > 0
		ackCh := gate.tailConsumedAckCh
		gate.tailConsumedAckCh = nil
		sendAck := func(ok bool) {
			if ackCh != nil {
				select {
				case ackCh <- ok:
				default:
				}
			}
		}
		if gate.canceled || timedOut || ctx.Err() != nil || s.fenced.Load() || !gate.committed {
			if s.voiceSpec.gates[taskID] == gate {
				delete(s.voiceSpec.gates, taskID)
			}
			gate.canceled = true
			gate.closeCommitChLocked()
			s.voiceSpec.mu.Unlock()
			sendAck(false)
			return voiceSpecBusSayResult{
				action: "respond",
				payload: map[string]any{
					"delivered":    "canceled_by_user",
					"utterance_id": utteranceID,
				},
			}
		}
		if gate.trivialTail || strings.TrimSpace(gate.tailText) == "" {
			if s.voiceSpec.gates[taskID] == gate {
				delete(s.voiceSpec.gates, taskID)
			}
			s.voiceSpec.mu.Unlock()
			sendAck(true)
			return voiceSpecBusSayResult{action: "deliver"}
		}
		if gate.tailConsumed {
			tailText := gate.tailText
			if s.voiceSpec.gates[taskID] == gate {
				delete(s.voiceSpec.gates, taskID)
			}
			s.voiceSpec.mu.Unlock()
			return voiceSpecBusSayResult{
				action:  "respond",
				payload: buildConcurrentHeldForTailCheckResponse(utteranceID, tailText, unpublished),
			}
		}
		tailInputID := gate.tailInputID
		gate.tailConsumed = true
		if s.voiceSpec.gates[taskID] == gate {
			delete(s.voiceSpec.gates, taskID)
		}
		s.voiceSpec.mu.Unlock()

		outcome, actualBody := s.consumeVoiceTailPendingInputWithWait(ctx, taskID, attemptID, tailInputID)
		switch outcome {
		case voiceTailConsumed:
			sendAck(true)
			return voiceSpecBusSayResult{
				action:  "respond",
				payload: buildHeldForTailCheckResponse(utteranceID, actualBody, unpublished),
			}
		case voiceTailAlreadyConsumed:
			sendAck(false)
			return voiceSpecBusSayResult{action: "deliver"}
		case voiceTailInFlight:
			sendAck(false)
			if ctx.Err() != nil {
				return voiceSpecBusSayResult{
					action: "respond",
					payload: map[string]any{
						"delivered":    "canceled_by_user",
						"utterance_id": utteranceID,
					},
				}
			}
			return voiceSpecBusSayResult{action: "deliver"}
		case voiceTailConsumeFenced:
			sendAck(false)
			return voiceSpecBusSayResult{action: "error", errStatus: http.StatusServiceUnavailable, errCode: "ERR_HANDOVER_FENCED", errMessage: "Hub handover in progress"}
		default:
			sendAck(false)
			return voiceSpecBusSayResult{action: "error", errStatus: http.StatusInternalServerError, errCode: "ERR_VOICE_TAIL_RECONCILE", errMessage: "failed to reconcile speculative voice tail"}
		}
	}

	// Case 2: Gate was already canceled before bus_say arrived.
	if gate.canceled {
		utteranceID := gate.utteranceID
		expired := time.Since(gate.createdAt) > voiceSpecGateTTL
		trimmedAttempt := strings.TrimSpace(attemptID)
		attemptMismatch := gate.attemptID != "" && trimmedAttempt != "" && gate.attemptID != trimmedAttempt
		if s.voiceSpec.gates[taskID] == gate {
			delete(s.voiceSpec.gates, taskID)
		}
		s.voiceSpec.mu.Unlock()
		if expired || attemptMismatch {
			return voiceSpecBusSayResult{action: "deliver"}
		}
		return voiceSpecBusSayResult{
			action: "respond",
			payload: map[string]any{
				"delivered":    "canceled_by_user",
				"utterance_id": utteranceID,
			},
		}
	}

	// Case 3: Gate was already committed before bus_say arrived.
	if gate.trivialTail || strings.TrimSpace(gate.tailText) == "" {
		if s.voiceSpec.gates[taskID] == gate {
			delete(s.voiceSpec.gates, taskID)
		}
		s.voiceSpec.mu.Unlock()
		return voiceSpecBusSayResult{action: "deliver"}
	}
	if gate.tailConsumed {
		utteranceID := gate.utteranceID
		tailText := gate.tailText
		if s.voiceSpec.gates[taskID] == gate {
			delete(s.voiceSpec.gates, taskID)
		}
		s.voiceSpec.mu.Unlock()
		return voiceSpecBusSayResult{
			action:  "respond",
			payload: buildConcurrentHeldForTailCheckResponse(utteranceID, tailText, unpublished),
		}
	}
	utteranceID := gate.utteranceID
	tailInputID := gate.tailInputID
	gate.tailConsumed = true
	if s.voiceSpec.gates[taskID] == gate {
		delete(s.voiceSpec.gates, taskID)
	}
	s.voiceSpec.mu.Unlock()

	outcome, actualBody := s.consumeVoiceTailPendingInputWithWait(ctx, taskID, attemptID, tailInputID)
	switch outcome {
	case voiceTailConsumed:
		return voiceSpecBusSayResult{
			action:  "respond",
			payload: buildHeldForTailCheckResponse(utteranceID, actualBody, unpublished),
		}
	case voiceTailAlreadyConsumed:
		return voiceSpecBusSayResult{action: "deliver"}
	case voiceTailInFlight:
		if ctx.Err() != nil {
			return voiceSpecBusSayResult{
				action: "respond",
				payload: map[string]any{
					"delivered":    "canceled_by_user",
					"utterance_id": utteranceID,
				},
			}
		}
		return voiceSpecBusSayResult{action: "deliver"}
	case voiceTailConsumeFenced:
		return voiceSpecBusSayResult{action: "error", errStatus: http.StatusServiceUnavailable, errCode: "ERR_HANDOVER_FENCED", errMessage: "Hub handover in progress"}
	default:
		return voiceSpecBusSayResult{action: "error", errStatus: http.StatusInternalServerError, errCode: "ERR_VOICE_TAIL_RECONCILE", errMessage: "failed to reconcile speculative voice tail"}
	}
}
