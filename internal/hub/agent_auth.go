package hub

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

const (
	maxHubAuthInputBytes       = 4096
	maxHubAuthFormFields       = 16
	maxHubAuthFormOptions      = 64
	maxHubRetainedAuthSessions = 64
	maxHubAuthOutputTailLines  = 6
	maxHubAuthOutputTailRunes  = 600
)

var (
	reHubStrictUserCode   = regexp.MustCompile(`^[A-Za-z0-9]{3,8}(?:-[A-Za-z0-9]{3,8})+$`)
	reHubANSIOSC          = regexp.MustCompile(`\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)`)
	reHubANSICSI          = regexp.MustCompile(`\x1b\[[0-?]*[ -/]*[@-~]`)
	reHubANSIEsc          = regexp.MustCompile(`\x1b[@-Z\\-_]`)
	reHubCandidateURL     = regexp.MustCompile(`https?://[^\s"'<>]+`)
	reHubHeaderSecret     = regexp.MustCompile(`(?im)^([ \t]*(?:set-)?cookie|authorization|proxy-authorization|x-api-key)\s*:\s*.*$`)
	reHubBearerToken      = regexp.MustCompile(`(?i)\b(Bearer|Basic)\s+[A-Za-z0-9._~+/=-]{6,}`)
	reHubSecretPrefix     = regexp.MustCompile(`\b(?:sk-[A-Za-z0-9_-]{8,}|sk_[A-Za-z0-9_-]{8,}|pk-[A-Za-z0-9_-]{8,}|gh[pousr]_[A-Za-z0-9]{10,}|github_pat_[A-Za-z0-9_]{10,}|AIza[A-Za-z0-9_-]{16,}|xox[baprs]-[A-Za-z0-9-]{10,}|ort_[A-Za-z0-9_-]{8,}|ock_[A-Za-z0-9_-]{8,}|eyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}(?:\.[A-Za-z0-9_-]*)?)`)
	reHubSensitiveKV      = regexp.MustCompile(`(?i)\b(api[_-]?key|access[_-]?token|refresh[_-]?token|id[_-]?token|client[_-]?secret|auth[_-]?token|bearer[_-]?token|secret[_-]?key|password|passwd|session[_-]?token|session[_-]?id)\s*([=:])\s*["']?[^\s"',;}{]+["']?`)
	reHubGenericKV        = regexp.MustCompile(`(?i)\b(token|secret|auth[_-]?code|authorization[_-]?code)\s*([=:])\s*["']?[^\s"',;}{]{6,}["']?`)
	reHubLongCodeKV       = regexp.MustCompile(`(?i)\b(code)\s*=\s*["']?([^\s"',;}{]{12,})["']?`)
)

// agentAuthCacheKey isolates cached sessions strictly by (machineId, adapter, sessionId)
// so two machines can never collide or hijack each other's session entries.
type agentAuthCacheKey struct {
	MachineID string
	Adapter   protocol.Adapter
	SessionID string
}

type agentAuthSessionSlot struct {
	publishMu sync.Mutex
}

// agentAuthHubStore maintains an in-memory, per-session serialized and monotonically versioned view
// of active and recent Agent login sessions.
type agentAuthHubStore struct {
	mu          sync.Mutex
	sessions    map[agentAuthCacheKey]protocol.AgentAuthSessionView
	slots       map[agentAuthCacheKey]*agentAuthSessionSlot
	persistHook func(ctx context.Context, machineID string, view protocol.AgentAuthSessionView) error
}

// SetAgentAuthPersistHook installs a test hook invoked before SQLite persistence in publishAgentAuthView.
func (s *Server) SetAgentAuthPersistHook(fn func(ctx context.Context, machineID string, view protocol.AgentAuthSessionView) error) {
	if s == nil || s.agentAuth == nil {
		return
	}
	s.agentAuth.mu.Lock()
	s.agentAuth.persistHook = fn
	s.agentAuth.mu.Unlock()
}

func (st *agentAuthHubStore) getPersistHook() func(ctx context.Context, machineID string, view protocol.AgentAuthSessionView) error {
	if st == nil {
		return nil
	}
	st.mu.Lock()
	fn := st.persistHook
	st.mu.Unlock()
	return fn
}

func newAgentAuthHubStore() *agentAuthHubStore {
	return &agentAuthHubStore{
		sessions: map[agentAuthCacheKey]protocol.AgentAuthSessionView{},
		slots:    map[agentAuthCacheKey]*agentAuthSessionSlot{},
	}
}

func copyHubAuthForm(f *protocol.AgentAuthForm) *protocol.AgentAuthForm {
	if f == nil {
		return nil
	}
	cp := &protocol.AgentAuthForm{
		Title:       f.Title,
		Description: f.Description,
	}
	if len(f.Fields) > 0 {
		cp.Fields = make([]protocol.AgentAuthFormField, len(f.Fields))
		for i, field := range f.Fields {
			fc := field
			if len(field.Options) > 0 {
				fc.Options = append([]protocol.AgentAuthSelectOption(nil), field.Options...)
			}
			cp.Fields[i] = fc
		}
	}
	return cp
}

func copyHubAuthView(v protocol.AgentAuthSessionView) protocol.AgentAuthSessionView {
	if len(v.AuthMethods) > 0 {
		v.AuthMethods = append([]protocol.AgentAuthMethod(nil), v.AuthMethods...)
	}
	v.Form = copyHubAuthForm(v.Form)
	return v
}

func (st *agentAuthHubStore) slotFor(key agentAuthCacheKey) *agentAuthSessionSlot {
	st.mu.Lock()
	defer st.mu.Unlock()
	slot := st.slots[key]
	if slot == nil {
		slot = &agentAuthSessionSlot{}
		st.slots[key] = slot
	}
	return slot
}

// Read returns the cached session for key without mutating state (strictly read-only for GET).
func (st *agentAuthHubStore) Read(key agentAuthCacheKey) (protocol.AgentAuthSessionView, bool) {
	if st == nil {
		return protocol.AgentAuthSessionView{}, false
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	v, ok := st.sessions[key]
	if !ok {
		return protocol.AgentAuthSessionView{}, false
	}
	return copyHubAuthView(v), true
}

// Publish serializes version comparison, SQLite persistence, cache advancement, and WS emission
// per (machineId, adapter, sessionId). Persistence runs BEFORE advancing the cached version or
// pushing WS frames so a transient write failure never silently drops or swallows a retry of the same version.
func (st *agentAuthHubStore) Publish(
	view protocol.AgentAuthSessionView,
	persistFn func(protocol.AgentAuthSessionView) error,
	emitFn func(protocol.AgentAuthSessionView),
) protocol.AgentAuthSessionView {
	if st == nil {
		if persistFn != nil && persistFn(copyHubAuthView(view)) != nil {
			return copyHubAuthView(view)
		}
		if emitFn != nil {
			emitFn(copyHubAuthView(view))
		}
		return copyHubAuthView(view)
	}
	key := agentAuthCacheKey{
		MachineID: view.MachineID,
		Adapter:   view.Adapter,
		SessionID: view.SessionID,
	}
	slot := st.slotFor(key)
	slot.publishMu.Lock()
	defer slot.publishMu.Unlock()

	st.mu.Lock()
	cur, exists := st.sessions[key]
	if exists && view.Version <= cur.Version {
		latest := copyHubAuthView(cur)
		st.mu.Unlock()
		return latest
	}
	st.mu.Unlock()

	acceptedCopy := copyHubAuthView(view)
	if persistFn != nil {
		if err := persistFn(acceptedCopy); err != nil {
			if exists {
				return copyHubAuthView(cur)
			}
			return acceptedCopy
		}
	}

	st.mu.Lock()
	st.sessions[key] = acceptedCopy
	st.pruneLocked(key)
	st.mu.Unlock()

	if emitFn != nil {
		emitFn(copyHubAuthView(acceptedCopy))
	}
	return copyHubAuthView(acceptedCopy)
}

// pruneLocked evicts ONLY the oldest excess terminal entries by UpdatedAt (never wipes recent terminal entries).
func (st *agentAuthHubStore) pruneLocked(keepKey agentAuthCacheKey) {
	excess := len(st.sessions) - maxHubRetainedAuthSessions
	if excess <= 0 {
		return
	}
	type candidate struct {
		key       agentAuthCacheKey
		updatedAt int64
	}
	var cands []candidate
	for k, v := range st.sessions {
		if k == keepKey || !v.Status.IsTerminal() {
			continue
		}
		cands = append(cands, candidate{key: k, updatedAt: v.UpdatedAt})
	}
	sort.Slice(cands, func(i, j int) bool {
		if cands[i].updatedAt != cands[j].updatedAt {
			return cands[i].updatedAt < cands[j].updatedAt
		}
		if cands[i].key.SessionID != cands[j].key.SessionID {
			return cands[i].key.SessionID < cands[j].key.SessionID
		}
		return cands[i].key.MachineID < cands[j].key.MachineID
	})
	for i := 0; i < len(cands) && i < excess; i++ {
		delete(st.sessions, cands[i].key)
		delete(st.slots, cands[i].key)
	}
}

func (s *Server) validateAgentAuthTarget(w http.ResponseWriter, r *http.Request) (string, protocol.Adapter, bool) {
	// Important #6: Strictly require human interactive context; reject PA, runner, agent, delegate, or system contexts.
	if actorKindFromContext(r.Context()) != protocol.ActorHuman {
		writeAPIError(w, http.StatusForbidden, "ERR_FORBIDDEN", "agent authentication requires human interaction")
		return "", "", false
	}
	actor := strings.ToLower(strings.TrimSpace(actorFromContext(r.Context())))
	if actor == "" ||
		actor == "unknown" ||
		strings.HasPrefix(actor, "pa:") ||
		strings.HasPrefix(actor, "runner:") ||
		strings.HasPrefix(actor, "agent:") ||
		strings.HasPrefix(actor, "system:") ||
		strings.TrimSpace(r.Header.Get("X-Orbit-Delegate-Token")) != "" ||
		strings.TrimSpace(r.Header.Get("X-Orbit-Runner-Instance-Id")) != "" {
		writeAPIError(w, http.StatusForbidden, "ERR_FORBIDDEN", "agent authentication requires human interaction")
		return "", "", false
	}

	machineID := strings.TrimSpace(chi.URLParam(r, "machineId"))
	adp := protocol.Adapter(strings.TrimSpace(chi.URLParam(r, "adapter")))
	if !protocol.SessionAdapter(adp).IsValid() {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_ADAPTER", "unsupported adapter")
		return "", "", false
	}

	s.mu.RLock()
	mCfg, exists := s.machines.Machines[machineID]
	s.mu.RUnlock()
	if !exists {
		writeAPIError(w, http.StatusNotFound, "ERR_MACHINE_NOT_FOUND", "machine not found")
		return "", "", false
	}
	if mCfg.Transport == protocol.TransportSSHOutbound {
		writeAPIError(w, http.StatusBadRequest, "ERR_UNSUPPORTED_TRANSPORT", "ssh_outbound machines do not support built-in agent authentication")
		return "", "", false
	}
	if !s.runners.IsConnected(machineID) {
		writeAPIError(w, http.StatusServiceUnavailable, "ERR_MACHINE_OFFLINE", "machine runner is not connected")
		return "", "", false
	}
	if !s.runners.HasCapability(machineID, protocol.RunnerCapAgentAuthV1) {
		writeAPIError(w, http.StatusNotImplemented, "ERR_CAPABILITY_UNSUPPORTED", "runner version does not support built-in agent authentication")
		return "", "", false
	}
	return machineID, adp, true
}

func (s *Server) handleStartAgentAuth(w http.ResponseWriter, r *http.Request) {
	machineID, adp, ok := s.validateAgentAuthTarget(w, r)
	if !ok {
		return
	}
	if (adp == protocol.AdapterPi || adp == protocol.AdapterOpenCode) &&
		!s.runners.HasCapability(machineID, protocol.RunnerCapAgentAuthV2) {
		writeAPIError(w, http.StatusNotImplemented, "ERR_CAPABILITY_UNSUPPORTED", "runner version does not support multi-provider agent authentication")
		return
	}

	var req protocol.StartAgentAuthRequest
	if r.Body != nil {
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
			writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_JSON", "invalid request body")
			return
		}
	}
	methodID := strings.TrimSpace(req.MethodID)
	if len(methodID) > 128 {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_INPUT", "methodId is too long")
		return
	}

	rpcArgs := map[string]any{
		"adapter": string(adp),
	}
	if methodID != "" {
		rpcArgs["methodId"] = methodID
	}

	res, err := s.runners.CallRPC(r.Context(), machineID, protocol.RunnerRPCAgentAuthStart, rpcArgs, 20*time.Second)
	if err != nil {
		writeAPIError(w, http.StatusBadGateway, "ERR_RUNNER_RPC", "failed to start agent authentication on runner")
		return
	}
	if !res.OK {
		status, code, msg := mapAgentAuthRPCError(res)
		writeAPIError(w, status, code, msg)
		return
	}

	view, ok := decodeAgentAuthSessionFromRPC(res.Data, machineID, adp, "")
	if !ok {
		writeAPIError(w, http.StatusBadGateway, "ERR_AGENT_AUTH", "runner returned invalid agent auth session payload")
		return
	}
	latest := s.publishAgentAuthView(r.Context(), machineID, view)
	writeJSON(w, http.StatusOK, protocol.AgentAuthSessionResponse{Session: latest})
}

func (s *Server) handleGetAgentAuthStatus(w http.ResponseWriter, r *http.Request) {
	machineID, adp, ok := s.validateAgentAuthTarget(w, r)
	if !ok {
		return
	}
	sessionID := strings.TrimSpace(chi.URLParam(r, "sessionId"))
	if sessionID == "" || len(sessionID) > 128 {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_INPUT", "invalid sessionId")
		return
	}

	res, err := s.runners.CallRPC(r.Context(), machineID, protocol.RunnerRPCAgentAuthStatus, map[string]any{
		"adapter":   string(adp),
		"sessionId": sessionID,
	}, 10*time.Second)
	if err != nil {
		writeAPIError(w, http.StatusBadGateway, "ERR_RUNNER_RPC", "failed to query agent authentication status")
		return
	}
	if !res.OK {
		status, code, msg := mapAgentAuthRPCError(res)
		writeAPIError(w, status, code, msg)
		return
	}

	view, ok := decodeAgentAuthSessionFromRPC(res.Data, machineID, adp, sessionID)
	if !ok {
		writeAPIError(w, http.StatusBadGateway, "ERR_AGENT_AUTH", "runner returned invalid agent auth session payload")
		return
	}
	// Important #1: GET status is strictly read-only — never advance Hub cache here or swallow subsequent runner pushes.
	key := agentAuthCacheKey{MachineID: machineID, Adapter: adp, SessionID: sessionID}
	if cached, found := s.agentAuth.Read(key); found && cached.Version > view.Version {
		view = cached
	}
	writeJSON(w, http.StatusOK, protocol.AgentAuthSessionResponse{Session: view})
}

func (s *Server) handleSubmitAgentAuthInput(w http.ResponseWriter, r *http.Request) {
	machineID, adp, ok := s.validateAgentAuthTarget(w, r)
	if !ok {
		return
	}
	sessionID := strings.TrimSpace(chi.URLParam(r, "sessionId"))
	if sessionID == "" || len(sessionID) > 128 {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_INPUT", "invalid sessionId")
		return
	}

	var req protocol.SubmitAgentAuthInputRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_JSON", "invalid request body")
		return
	}
	methodID := strings.TrimSpace(req.MethodID)
	code := strings.TrimSpace(req.Code)
	apiKey := strings.TrimSpace(req.APIKey)

	var cleanContent map[string]string
	if len(req.Content) > 0 {
		if len(req.Content) > maxHubAuthFormFields {
			writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_INPUT", "too many authentication form fields")
			return
		}
		cleanContent = make(map[string]string, len(req.Content))
		for rawK, rawV := range req.Content {
			k := strings.TrimSpace(rawK)
			v := strings.TrimSpace(rawV)
			if k == "" || len(k) > 128 || strings.ContainsAny(k, "\r\n\x00") {
				writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_INPUT", "invalid authentication form field id")
				return
			}
			if len(v) > maxHubAuthInputBytes || strings.ContainsAny(v, "\r\n\x00") {
				writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_INPUT", "authentication input must be a single line within maximum length")
				return
			}
			cleanContent[k] = v
		}
	}

	if methodID == "" && code == "" && apiKey == "" && len(cleanContent) == 0 {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_INPUT", "methodId, code, apiKey, or content is required")
		return
	}
	if len(methodID) > 128 || len(code) > maxHubAuthInputBytes || len(apiKey) > maxHubAuthInputBytes {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_INPUT", "authentication input exceeds maximum length")
		return
	}
	if strings.ContainsAny(code, "\r\n\x00") || strings.ContainsAny(apiKey, "\r\n\x00") {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_INPUT", "authentication input must be a single line")
		return
	}

	rpcArgs := map[string]any{
		"adapter":   string(adp),
		"sessionId": sessionID,
	}
	if methodID != "" {
		rpcArgs["methodId"] = methodID
	}
	if code != "" {
		rpcArgs["code"] = code
	}
	if apiKey != "" {
		rpcArgs["apiKey"] = apiKey
	}
	if len(cleanContent) > 0 {
		rpcArgs["content"] = cleanContent
	}

	res, err := s.runners.CallRPC(r.Context(), machineID, protocol.RunnerRPCAgentAuthInput, rpcArgs, 15*time.Second)
	if err != nil {
		writeAPIError(w, http.StatusBadGateway, "ERR_RUNNER_RPC", "failed to deliver agent authentication input")
		return
	}
	if !res.OK {
		status, code, msg := mapAgentAuthRPCError(res)
		writeAPIError(w, status, code, msg)
		return
	}

	view, ok := decodeAgentAuthSessionFromRPC(res.Data, machineID, adp, sessionID)
	if !ok {
		writeAPIError(w, http.StatusBadGateway, "ERR_AGENT_AUTH", "runner returned invalid agent auth session payload")
		return
	}
	latest := s.publishAgentAuthView(r.Context(), machineID, view)
	writeJSON(w, http.StatusOK, protocol.AgentAuthSessionResponse{Session: latest})
}

func (s *Server) handleCancelAgentAuth(w http.ResponseWriter, r *http.Request) {
	machineID, adp, ok := s.validateAgentAuthTarget(w, r)
	if !ok {
		return
	}
	sessionID := strings.TrimSpace(chi.URLParam(r, "sessionId"))
	if sessionID == "" || len(sessionID) > 128 {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_INPUT", "invalid sessionId")
		return
	}

	res, err := s.runners.CallRPC(r.Context(), machineID, protocol.RunnerRPCAgentAuthCancel, map[string]any{
		"adapter":   string(adp),
		"sessionId": sessionID,
	}, 15*time.Second)
	if err != nil {
		writeAPIError(w, http.StatusBadGateway, "ERR_RUNNER_RPC", "failed to cancel agent authentication")
		return
	}
	if !res.OK {
		status, code, msg := mapAgentAuthRPCError(res)
		writeAPIError(w, status, code, msg)
		return
	}

	view, ok := decodeAgentAuthSessionFromRPC(res.Data, machineID, adp, sessionID)
	if !ok {
		writeAPIError(w, http.StatusBadGateway, "ERR_AGENT_AUTH", "runner returned invalid agent auth session payload")
		return
	}
	latest := s.publishAgentAuthView(r.Context(), machineID, view)
	writeJSON(w, http.StatusOK, protocol.AgentAuthSessionResponse{Session: latest})
}

func (s *Server) handleLogoutAgentAuth(w http.ResponseWriter, r *http.Request) {
	machineID, adp, ok := s.validateAgentAuthTarget(w, r)
	if !ok {
		return
	}

	var req protocol.LogoutAgentAuthRequest
	if r.Body != nil {
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<14)).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
			writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_JSON", "invalid request body")
			return
		}
	}
	providerID := strings.TrimSpace(req.ProviderID)
	if len(providerID) > 128 || strings.ContainsAny(providerID, " \t\r\n\x00") {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_INPUT", "invalid providerId")
		return
	}
	if providerID != "" && adp != protocol.AdapterPi {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_INPUT", "providerId is only supported for pi")
		return
	}

	rpcArgs := map[string]any{"adapter": string(adp)}
	if providerID != "" {
		rpcArgs["providerId"] = providerID
	}

	res, err := s.runners.CallRPC(r.Context(), machineID, protocol.RunnerRPCAgentAuthLogout, rpcArgs, 30*time.Second)
	if err != nil {
		writeAPIError(w, http.StatusBadGateway, "ERR_RUNNER_RPC", "failed to logout agent credentials on runner")
		return
	}
	if !res.OK {
		if strings.Contains(strings.ToLower(res.Error), "unknown rpc op") {
			writeAPIError(w, http.StatusNotImplemented, "ERR_CAPABILITY_UNSUPPORTED", "runner version does not support agent logout")
			return
		}
		status, code, msg := mapAgentAuthRPCError(res)
		writeAPIError(w, status, code, msg)
		return
	}

	cleared := decodeRPCField[[]string](res.Data, "cleared")
	probes := decodeRPCField[[]protocol.AgentProbe](res.Data, "agents")
	probe := decodeRPCField[*protocol.AgentProbe](res.Data, "probe")
	if len(probes) > 0 {
		if ev, err := s.store.SaveMachineAgentProbes(r.Context(), machineID, probes, nil); err == nil && ev != nil {
			s.broker.Broadcast(*ev)
		}
		probes = s.mergeMachineAgentsForMachine(r.Context(), machineID, probes)
		for i := range probes {
			if probes[i].Adapter == adp {
				p := probes[i]
				probe = &p
				break
			}
		}
	} else if probe != nil {
		merged := s.mergeMachineAgentsForMachine(r.Context(), machineID, []protocol.AgentProbe{*probe})
		for i := range merged {
			if merged[i].Adapter == adp {
				p := merged[i]
				probe = &p
				break
			}
		}
	}

	writeJSON(w, http.StatusOK, protocol.LogoutAgentAuthResponse{
		Cleared: cleared,
		Probe:   probe,
	})
}

func (s *Server) handleRunnerAgentAuthUpdate(ctx context.Context, machineID string, frame protocol.RunnerAgentAuthUpdateFrame) {
	view := frame.Session
	if strings.TrimSpace(view.SessionID) == "" ||
		!protocol.SessionAdapter(view.Adapter).IsValid() ||
		!view.Status.IsValid() {
		return
	}
	view.MachineID = machineID
	view = sanitizeHubAuthSessionView(view)
	s.publishAgentAuthView(ctx, machineID, view)
}

// publishAgentAuthView serializes version gating, SQLite metadata persistence (using a bounded
// request-detached context so client disconnects cannot drop persisted versions), cache advancement,
// and non-persistent ephemeral WS enqueueing per (machineId, adapter, sessionId).
func (s *Server) publishAgentAuthView(ctx context.Context, machineID string, view protocol.AgentAuthSessionView) protocol.AgentAuthSessionView {
	var persistedEv protocol.EventRecord
	return s.agentAuth.Publish(
		view,
		func(candidate protocol.AgentAuthSessionView) error {
			persistCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			if hook := s.agentAuth.getPersistHook(); hook != nil {
				if err := hook(persistCtx, machineID, candidate); err != nil {
					log.Printf("hub: persist agent auth event failed (machine=%s adapter=%s session=%s status=%s version=%d)",
						machineID, candidate.Adapter, candidate.SessionID, candidate.Status, candidate.Version)
					return err
				}
			}
			ev, err := s.store.RecordAgentAuthEvent(persistCtx, machineID, candidate)
			if err != nil {
				log.Printf("hub: persist agent auth event failed (machine=%s adapter=%s session=%s status=%s version=%d)",
					machineID, candidate.Adapter, candidate.SessionID, candidate.Status, candidate.Version)
				return err
			}
			persistedEv = ev
			return nil
		},
		func(accepted protocol.AgentAuthSessionView) {
			ephemeralCopy := copyHubAuthView(accepted)
			s.broadcastEphemeralWS(protocol.WSServerMessage{
				Type:       protocol.WSMessageAgentAuth,
				AgentAuth:  &ephemeralCopy,
				ServerTime: time.Now().UnixMilli(),
			})
			s.broker.Broadcast(persistedEv)
		},
	)
}

// decodeAgentAuthSessionFromRPC validates that the runner-returned view matches the requested
// machineId, adapter, and expectedSessionID (when non-empty). Mismatches are rejected.
func decodeAgentAuthSessionFromRPC(data map[string]any, expectedMachineID string, expectedAdapter protocol.Adapter, expectedSessionID string) (protocol.AgentAuthSessionView, bool) {
	rawSess, ok := data["session"]
	if !ok || rawSess == nil {
		return protocol.AgentAuthSessionView{}, false
	}
	b, err := json.Marshal(rawSess)
	if err != nil {
		return protocol.AgentAuthSessionView{}, false
	}
	var view protocol.AgentAuthSessionView
	if err := json.Unmarshal(b, &view); err != nil {
		return protocol.AgentAuthSessionView{}, false
	}
	view.SessionID = strings.TrimSpace(view.SessionID)
	view.MachineID = strings.TrimSpace(view.MachineID)
	if view.SessionID == "" || !view.Status.IsValid() {
		return protocol.AgentAuthSessionView{}, false
	}
	// Important #2: Verify identity fields match the request instead of silently overwriting mismatches.
	if expectedSessionID != "" && view.SessionID != expectedSessionID {
		return protocol.AgentAuthSessionView{}, false
	}
	if view.Adapter != expectedAdapter {
		return protocol.AgentAuthSessionView{}, false
	}
	if view.MachineID != "" && view.MachineID != expectedMachineID {
		return protocol.AgentAuthSessionView{}, false
	}
	view.MachineID = expectedMachineID
	return sanitizeHubAuthSessionView(view), true
}

func sanitizeHubAuthSessionView(v protocol.AgentAuthSessionView) protocol.AgentAuthSessionView {
	v.SessionID = strings.TrimSpace(v.SessionID)
	v.SelectedMethodID = strings.TrimSpace(v.SelectedMethodID)
	if len(v.SelectedMethodID) > 128 {
		v.SelectedMethodID = ""
	}
	if v.Version <= 0 {
		v.Version = 1
	}

	// Validate AuthorizationURL: multi-provider ACP aggregators (pi/opencode) accept
	// Runner-validated ACP URL elicitations; single-provider adapters enforce per-adapter/method hosts.
	if v.AuthorizationURL != "" {
		if v.Adapter == protocol.AdapterPi || v.Adapter == protocol.AdapterOpenCode {
			if safeURL, ok := protocol.ValidateACPAuthElicitationURL(v.AuthorizationURL); ok {
				v.AuthorizationURL = safeURL
			} else {
				v.AuthorizationURL = ""
			}
		} else if safeURL, ok := protocol.ValidateAgentAuthURL(v.Adapter, v.SelectedMethodID, v.AuthorizationURL); ok {
			v.AuthorizationURL = safeURL
		} else {
			v.AuthorizationURL = ""
		}
	}

	v.UserCode = strings.ToUpper(strings.TrimSpace(v.UserCode))
	if v.UserCode != "" && !reHubStrictUserCode.MatchString(v.UserCode) {
		v.UserCode = ""
	}
	if v.ExpiresInSeconds < 0 || v.ExpiresInSeconds > 86400 {
		v.ExpiresInSeconds = 0
	}

	if v.Status != protocol.AgentAuthAuthorization && v.Status != protocol.AgentAuthInputRequired {
		v.AuthorizationURL = ""
		v.UserCode = ""
		v.AcceptsCode = false
		v.ExpiresInSeconds = 0
	} else if v.Status != protocol.AgentAuthAuthorization {
		v.AcceptsCode = false
	}

	if v.Status == protocol.AgentAuthInputRequired && v.Form != nil {
		v.Form = sanitizeHubAuthForm(v.Form)
	} else {
		v.Form = nil
	}

	if v.Status == protocol.AgentAuthMethods && len(v.AuthMethods) > 0 {
		cleaned := make([]protocol.AgentAuthMethod, 0, len(v.AuthMethods))
		for _, m := range v.AuthMethods {
			id := strings.TrimSpace(m.ID)
			if id == "" || len(id) > 128 {
				continue
			}
			name := sanitizeHubAuthLabel(m.Name, id, 80)
			desc := sanitizeHubAuthLabel(m.Description, "", 160)
			cleaned = append(cleaned, protocol.AgentAuthMethod{
				ID:          id,
				Name:        name,
				Description: desc,
				Kind:        strings.TrimSpace(m.Kind),
			})
		}
		v.AuthMethods = cleaned
	} else {
		v.AuthMethods = nil
	}

	// Never trust or echo arbitrary raw Error/Message strings from external processes.
	if v.Status == protocol.AgentAuthError {
		v.ErrorCode, v.Error = controlledHubAuthError(v.Adapter, v.ErrorCode)
		v.Message = ""
	} else {
		v.ErrorCode = ""
		v.Error = ""
		v.Message = controlledHubAuthMessage(v)
	}

	if v.Status == protocol.AgentAuthAuthenticated || v.Status == protocol.AgentAuthCancelled {
		v.OutputTail = ""
	} else if v.OutputTail != "" {
		v.OutputTail = sanitizeHubAuthOutputTail(v.OutputTail)
	}

	if v.UpdatedAt == 0 {
		v.UpdatedAt = time.Now().UnixMilli()
	}
	return v
}

func sanitizeHubAuthOutputTail(raw string) string {
	if strings.TrimSpace(raw) == "" {
		return ""
	}
	clean := reHubANSIOSC.ReplaceAllString(raw, "")
	clean = reHubANSICSI.ReplaceAllString(clean, "")
	clean = reHubANSIEsc.ReplaceAllString(clean, "")
	clean = strings.ReplaceAll(clean, "\r", "")
	clean = strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' {
			return r
		}
		if r < 0x20 || r == 0x7f || !unicode.IsPrint(r) {
			return ' '
		}
		return r
	}, clean)
	clean = reHubCandidateURL.ReplaceAllStringFunc(clean, func(rawURL string) string {
		trimmed := strings.TrimRight(rawURL, "),.;]\"'")
		suffix := rawURL[len(trimmed):]
		if u, err := url.Parse(trimmed); err == nil && u.Scheme != "" && u.Host != "" {
			return u.Scheme + "://" + u.Host + u.Path + suffix
		}
		if idx := strings.IndexAny(trimmed, "?#"); idx >= 0 {
			trimmed = trimmed[:idx]
		}
		return trimmed + suffix
	})
	clean = reHubHeaderSecret.ReplaceAllString(clean, "$1: [REDACTED]")
	clean = reHubBearerToken.ReplaceAllString(clean, "$1 [REDACTED]")
	clean = reHubSecretPrefix.ReplaceAllString(clean, "[REDACTED]")
	clean = reHubSensitiveKV.ReplaceAllString(clean, "$1$2[REDACTED]")
	clean = reHubGenericKV.ReplaceAllString(clean, "$1$2[REDACTED]")
	clean = reHubLongCodeKV.ReplaceAllStringFunc(clean, func(match string) string {
		sub := reHubLongCodeKV.FindStringSubmatch(match)
		if len(sub) == 3 && reHubStrictUserCode.MatchString(sub[2]) {
			return match
		}
		if len(sub) >= 2 {
			return sub[1] + "=[REDACTED]"
		}
		return "code=[REDACTED]"
	})

	rawLines := strings.Split(clean, "\n")
	lines := make([]string, 0, len(rawLines))
	for _, line := range rawLines {
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			lines = append(lines, trimmed)
		}
	}
	if len(lines) == 0 {
		return ""
	}
	if len(lines) > maxHubAuthOutputTailLines {
		lines = lines[len(lines)-maxHubAuthOutputTailLines:]
	}
	for len(lines) > 1 && utf8.RuneCountInString(strings.Join(lines, "\n")) > maxHubAuthOutputTailRunes {
		lines = lines[1:]
	}
	out := strings.Join(lines, "\n")
	if runes := []rune(out); len(runes) > maxHubAuthOutputTailRunes {
		return "..." + string(runes[len(runes)-(maxHubAuthOutputTailRunes-3):])
	}
	return out
}

func sanitizeHubAuthForm(raw *protocol.AgentAuthForm) *protocol.AgentAuthForm {
	if raw == nil || len(raw.Fields) == 0 {
		return nil
	}
	fields := make([]protocol.AgentAuthFormField, 0, min(len(raw.Fields), maxHubAuthFormFields))
	seen := make(map[string]struct{}, len(raw.Fields))
	for _, f := range raw.Fields {
		if len(fields) >= maxHubAuthFormFields {
			break
		}
		id := strings.TrimSpace(f.ID)
		if id == "" || len(id) > 128 || strings.ContainsAny(id, "\r\n\x00") {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		ft := f.Type
		if !ft.IsValid() {
			ft = protocol.AgentAuthFieldText
		}
		cleanField := protocol.AgentAuthFormField{
			ID:          id,
			Type:        ft,
			Label:       sanitizeHubAuthLabel(f.Label, id, 80),
			Description: sanitizeHubAuthLabel(f.Description, "", 200),
			Required:    f.Required,
		}
		if ft != protocol.AgentAuthFieldSecret && strings.TrimSpace(f.DefaultValue) != "" {
			cleanField.DefaultValue = sanitizeHubAuthLabel(f.DefaultValue, "", 256)
		}
		if ft == protocol.AgentAuthFieldSelect && len(f.Options) > 0 {
			opts := make([]protocol.AgentAuthSelectOption, 0, min(len(f.Options), maxHubAuthFormOptions))
			for _, o := range f.Options {
				if len(opts) >= maxHubAuthFormOptions {
					break
				}
				val := strings.TrimSpace(o.Value)
				if val == "" || len(val) > 128 || strings.ContainsAny(val, "\r\n\x00") {
					continue
				}
				opts = append(opts, protocol.AgentAuthSelectOption{
					Value: val,
					Label: sanitizeHubAuthLabel(o.Label, val, 80),
				})
			}
			cleanField.Options = opts
		}
		fields = append(fields, cleanField)
	}
	if len(fields) == 0 {
		return nil
	}
	return &protocol.AgentAuthForm{
		Title:       sanitizeHubAuthLabel(raw.Title, "", 80),
		Description: sanitizeHubAuthLabel(raw.Description, "", 240),
		Fields:      fields,
	}
}

func controlledHubAuthError(adp protocol.Adapter, code string) (string, string) {
	switch strings.TrimSpace(code) {
	case "auth_timeout":
		return "auth_timeout", "登录认证超时，请重试"
	case "auth_cli_not_found":
		return "auth_cli_not_found", "未在该机器检测到对应 Agent CLI，请先点击「一键安装」或检查路径"
	case "auth_start_failed":
		return "auth_start_failed", "无法启动认证进程，请检查目标机器环境"
	case "auth_process_failed":
		return "auth_process_failed", "登录进程未成功完成，请重试"
	case "auth_acp_failed":
		return "auth_acp_failed", "ACP 认证未完成，请重试"
	case "auth_invalid_method":
		return "auth_invalid_method", "不支持所选的认证方式"
	case "auth_input_delivery_failed":
		return "auth_input_delivery_failed", "提交认证输入失败，请重试"
	case "auth_reprobe_needs_login":
		return "auth_reprobe_needs_login", "认证流程已结束，但重探校验仍显示未登录，请重试"
	case "auth_reprobe_failed":
		return "auth_reprobe_failed", "认证流程已结束，但刷新 Agent 状态失败，请重试或手动检查"
	case "auth_adapter_disabled":
		return "auth_adapter_disabled", "该 Agent 已被禁用，无法完成登录"
	case "auth_unsafe_url":
		return "auth_unsafe_url", "检测到不受信任的授权链接，已拦截"
	case "auth_terminal_required":
		if adp == protocol.AdapterPi {
			return "auth_terminal_required", "Pi 交互式终端登录需在目标设备终端完成，或直接在下方环境变量中配置对应 Provider API Key"
		}
		return "auth_terminal_required", "OpenCode 交互式登录需在目标设备终端运行 opencode auth login，或直接在下方环境变量中配置对应 Provider API Key"
	default:
		return "auth_failed", "登录认证未完成，请重试"
	}
}

func controlledHubAuthMessage(v protocol.AgentAuthSessionView) string {
	switch v.Status {
	case protocol.AgentAuthStarting:
		return "正在准备登录认证..."
	case protocol.AgentAuthMethods:
		return "请选择认证方式"
	case protocol.AgentAuthAuthorization:
		if v.UserCode != "" {
			return "请在浏览器打开链接并输入设备码完成登录"
		}
		if v.AcceptsCode {
			return "请在浏览器完成授权并将授权码粘贴回此处"
		}
		return "请在浏览器打开链接完成登录"
	case protocol.AgentAuthInputRequired:
		if v.AuthorizationURL != "" {
			if v.UserCode != "" {
				return "请在浏览器打开链接输入设备码，并在下方填写认证表单"
			}
			return "请在浏览器完成授权，并在下方填写认证表单"
		}
		if v.Form != nil && v.Form.Description != "" {
			return v.Form.Description
		}
		if v.Adapter == protocol.AdapterCodex {
			return "请输入 OpenAI API Key"
		}
		return "请输入认证凭据完成登录"
	case protocol.AgentAuthAuthenticated:
		return "登录成功，Agent 已就绪"
	case protocol.AgentAuthCancelled:
		return "已取消登录"
	default:
		return ""
	}
}

func sanitizeHubAuthLabel(raw, fallback string, maxRunes int) string {
	s := strings.Join(strings.Fields(strings.ReplaceAll(raw, "\r", "")), " ")
	if s == "" {
		s = fallback
	}
	if utf8.RuneCountInString(s) > maxRunes {
		return string([]rune(s)[:maxRunes])
	}
	return s
}

func mapAgentAuthRPCError(res protocol.RunnerRPCResultFrame) (status int, code string, msg string) {
	errCode, _ := res.Data["errorCode"].(string)
	switch strings.TrimSpace(errCode) {
	case "not_found":
		return http.StatusNotFound, "ERR_AUTH_SESSION_NOT_FOUND", "authentication session not found"
	case "invalid_input":
		return http.StatusBadRequest, "ERR_INVALID_INPUT", "invalid authentication input"
	case "unsupported":
		return http.StatusBadRequest, "ERR_INVALID_ADAPTER", "unsupported adapter"
	case "disabled":
		return http.StatusConflict, "ERR_AGENT_DISABLED", "adapter is disabled"
	case "conflict":
		return http.StatusConflict, "ERR_AUTH_SESSION_CONFLICT", "authentication session conflict"
	default:
		return http.StatusBadGateway, "ERR_AGENT_AUTH", "agent authentication request failed"
	}
}
