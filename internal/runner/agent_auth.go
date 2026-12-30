package runner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/oklog/ulid/v2"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

const (
	defaultAgentAuthTimeout       = 5 * time.Minute
	defaultAgentAuthCancelGrace   = 3 * time.Second
	defaultACPAuthProbeTimeout    = 12 * time.Second
	maxAgentAuthOutputBufferBytes = 32 * 1024
	maxAgentAuthInputBytes        = 4096
	maxAgentAuthFormFields        = 16
	maxAgentAuthFormOptions       = 64
	maxRetainedAgentAuthSessions  = 32
)

// Sentinel errors returned by AgentAuthManager for structured RPC/HTTP error mapping.
var (
	ErrAgentAuthNotFound         = errors.New("agent auth session not found")
	ErrAgentAuthInvalidInput     = errors.New("invalid agent auth input")
	ErrAgentAuthConflict         = errors.New("agent auth session state conflict")
	ErrAgentAuthUnsupported      = errors.New("unsupported adapter for agent auth")
	ErrAgentAuthDisabled         = errors.New("adapter is disabled")
	ErrAgentAuthClosed           = errors.New("agent auth manager is shutting down")
	ErrAgentAuthTerminalRequired = errors.New("interactive terminal login required")
)

// Controlled error codes surfaced in AgentAuthSessionView.ErrorCode (never raw external output).
const (
	AuthErrTimeout             = "auth_timeout"
	AuthErrCLINotFound         = "auth_cli_not_found"
	AuthErrStartFailed         = "auth_start_failed"
	AuthErrProcessFailed       = "auth_process_failed"
	AuthErrACPFailed           = "auth_acp_failed"
	AuthErrInvalidMethod       = "auth_invalid_method"
	AuthErrInputDeliveryFailed = "auth_input_delivery_failed"
	AuthErrReprobeNeedsLogin   = "auth_reprobe_needs_login"
	AuthErrReprobeFailed       = "auth_reprobe_failed"
	AuthErrAdapterDisabled     = "auth_adapter_disabled"
	AuthErrUnsafeURL           = "auth_unsafe_url"
	AuthErrTerminalRequired    = "auth_terminal_required"
)

// CLIAuthLaunchSpec describes a controlled CLI login command to run in a dedicated process group.
type CLIAuthLaunchSpec struct {
	Bin         string
	Args        []string
	ExtraEnv    []string
	AcceptsCode bool
	NeedsAPIKey bool
	MethodID    string
	Message     string
}

// AgentAuthManagerConfig configures interactive built-in Agent authentication on a Runner.
type AgentAuthManagerConfig struct {
	MachineID               string
	AgentMgr                *AgentManager
	Timeout                 time.Duration
	CancelGrace             time.Duration
	OnUpdate                func(protocol.AgentAuthSessionView)
	OnAuthenticated         func(ctx context.Context, adp protocol.Adapter) (protocol.AgentProbe, bool)
	ProbeACPFn              func(ctx context.Context, adp protocol.Adapter) (ACPAuthHandle, error)
	ResolveCLILoginFn       func(adp protocol.Adapter, methodID string) (CLIAuthLaunchSpec, error)
	OnBeforeRegisterProcess func() // Test hook invoked right after cmd.Start() before process registration.
}

type agentAuthSession struct {
	id      string
	adapter protocol.Adapter

	ctx          context.Context
	cancel       context.CancelFunc
	startedAt    time.Time
	timerMu      sync.Mutex
	timeout      time.Duration
	timer        *time.Timer
	timerStopped bool
	cancelled    atomic.Bool
	timedOut     atomic.Bool
	done         chan struct{}

	mu   sync.Mutex
	view protocol.AgentAuthSessionView

	procMu        sync.Mutex
	terminated    bool
	cmd           *exec.Cmd
	tree          *managedProcessTree
	stdin         io.WriteCloser
	codeSubmitted bool
	acpHandle     ACPAuthHandle

	methodCh chan string
	formCh   chan map[string]string
}

func (s *agentAuthSession) armTimeoutLocked(d time.Duration) {
	if s.timer != nil {
		s.timer.Stop()
	}
	s.timeout = d
	remaining := time.Until(s.startedAt.Add(d))
	if remaining <= 0 {
		remaining = time.Millisecond
	}
	expected := d
	s.timer = time.AfterFunc(remaining, func() {
		s.timerMu.Lock()
		if s.timerStopped || s.timeout != expected {
			s.timerMu.Unlock()
			return
		}
		s.timerMu.Unlock()
		if !s.cancelled.Load() {
			s.timedOut.Store(true)
		}
		s.cancel()
		s.terminateResources()
	})
}

func (s *agentAuthSession) extendTimeout(target time.Duration) {
	s.timerMu.Lock()
	defer s.timerMu.Unlock()
	if s.timerStopped || target <= s.timeout || s.cancelled.Load() || s.timedOut.Load() || s.ctx.Err() != nil {
		return
	}
	s.armTimeoutLocked(target)
}

func (s *agentAuthSession) stopTimer() {
	s.timerMu.Lock()
	s.timerStopped = true
	t := s.timer
	s.timer = nil
	s.timerMu.Unlock()
	if t != nil {
		t.Stop()
	}
}

func (s *agentAuthSession) snapshot() protocol.AgentAuthSessionView {
	s.mu.Lock()
	defer s.mu.Unlock()
	return copyAuthView(s.view)
}

func (s *agentAuthSession) registerProcess(cmd *exec.Cmd, tree *managedProcessTree, stdin io.WriteCloser) bool {
	s.procMu.Lock()
	if s.terminated || s.cancelled.Load() || s.timedOut.Load() || s.ctx.Err() != nil {
		s.terminated = true
		s.procMu.Unlock()
		if stdin != nil {
			_ = stdin.Close()
		}
		if tree != nil {
			tree.Terminate()
		}
		reapCommandBounded(cmd, tree, 2*time.Second)
		if tree != nil {
			tree.Release()
		}
		return false
	}
	s.cmd, s.tree, s.stdin, s.codeSubmitted = cmd, tree, stdin, false
	s.procMu.Unlock()
	return true
}

func (s *agentAuthSession) clearProcess() {
	s.procMu.Lock()
	stdin, tree := s.stdin, s.tree
	s.cmd, s.tree, s.stdin = nil, nil, nil
	s.procMu.Unlock()
	if stdin != nil {
		_ = stdin.Close()
	}
	if tree != nil {
		tree.Release()
	}
}

func (s *agentAuthSession) registerACPHandle(h ACPAuthHandle) bool {
	s.procMu.Lock()
	if s.terminated || s.cancelled.Load() || s.timedOut.Load() || s.ctx.Err() != nil {
		s.terminated = true
		s.procMu.Unlock()
		if h != nil {
			_ = h.Close()
		}
		return false
	}
	s.acpHandle = h
	s.procMu.Unlock()
	return true
}

func (s *agentAuthSession) detachACPHandle() {
	s.procMu.Lock()
	s.acpHandle = nil
	s.procMu.Unlock()
}

func (s *agentAuthSession) terminateResources() {
	s.procMu.Lock()
	s.terminated = true
	tree, stdin, h := s.tree, s.stdin, s.acpHandle
	s.stdin = nil
	s.procMu.Unlock()
	if stdin != nil {
		_ = stdin.Close()
	}
	if tree != nil {
		tree.Terminate()
	}
	if h != nil {
		_ = h.Close()
	}
}

func (s *agentAuthSession) requestCancel() {
	s.cancelled.Store(true)
	s.cancel()
	s.terminateResources()
}

func reapCommandBounded(cmd *exec.Cmd, tree *managedProcessTree, grace time.Duration) {
	if cmd == nil {
		if tree != nil {
			tree.Terminate()
			tree.Release()
		}
		return
	}
	done := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(done)
	}()
	select {
	case <-done:
		if tree != nil {
			tree.Terminate()
		}
	case <-time.After(grace):
		if tree != nil {
			tree.Terminate()
		}
		<-done
	}
	if tree != nil {
		tree.Release()
	}
}

// AgentAuthManager orchestrates interactive per-adapter login flows on a Runner.
// At most one active session is allowed per adapter; starting a new one cancels and drains the prior one.
type AgentAuthManager struct {
	cfg AgentAuthManagerConfig

	baseCtx    context.Context
	baseCancel context.CancelFunc
	wg         sync.WaitGroup

	mu              sync.Mutex
	closed          bool
	activeByAdapter map[protocol.Adapter]*agentAuthSession
	sessions        map[string]*agentAuthSession
}

// NewAgentAuthManager creates a new AgentAuthManager with safe defaults.
func NewAgentAuthManager(cfg AgentAuthManagerConfig) *AgentAuthManager {
	if cfg.Timeout <= 0 {
		cfg.Timeout = defaultAgentAuthTimeout
	}
	if cfg.CancelGrace <= 0 {
		cfg.CancelGrace = defaultAgentAuthCancelGrace
	}
	baseCtx, baseCancel := context.WithCancel(context.Background())
	return &AgentAuthManager{
		cfg:             cfg,
		baseCtx:         baseCtx,
		baseCancel:      baseCancel,
		activeByAdapter: map[protocol.Adapter]*agentAuthSession{},
		sessions:        map[string]*agentAuthSession{},
	}
}

// Close stops accepting new auth sessions, cancels all active sessions, and waits for clean exit.
func (m *AgentAuthManager) Close() {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.closed = true
	active := make([]*agentAuthSession, 0, len(m.activeByAdapter))
	for _, s := range m.activeByAdapter {
		active = append(active, s)
	}
	m.mu.Unlock()
	m.baseCancel()
	for _, s := range active {
		s.requestCancel()
	}
	m.wg.Wait()
}

// Start cancels and drains any existing active auth session for adp and launches a new login session.
func (m *AgentAuthManager) Start(ctx context.Context, adp protocol.Adapter, methodID string) (protocol.AgentAuthSessionView, error) {
	if !protocol.SessionAdapter(adp).IsValid() {
		return protocol.AgentAuthSessionView{}, fmt.Errorf("%w: %s", ErrAgentAuthUnsupported, adp)
	}
	methodID = strings.TrimSpace(methodID)
	if len(methodID) > 128 {
		return protocol.AgentAuthSessionView{}, fmt.Errorf("%w: methodId too long", ErrAgentAuthInvalidInput)
	}
	if m.cfg.AgentMgr != nil && !m.cfg.AgentMgr.IsAdapterEnabled(adp) {
		return protocol.AgentAuthSessionView{}, fmt.Errorf("%w: %s", ErrAgentAuthDisabled, adp)
	}

	for {
		m.mu.Lock()
		if m.closed {
			m.mu.Unlock()
			return protocol.AgentAuthSessionView{}, ErrAgentAuthClosed
		}
		if m.cfg.AgentMgr != nil && !m.cfg.AgentMgr.IsAdapterEnabled(adp) {
			m.mu.Unlock()
			return protocol.AgentAuthSessionView{}, fmt.Errorf("%w: %s", ErrAgentAuthDisabled, adp)
		}
		prev := m.activeByAdapter[adp]
		if prev == nil {
			break
		}
		m.mu.Unlock()

		prev.requestCancel()
		timer := time.NewTimer(m.cfg.CancelGrace)
		select {
		case <-prev.done:
			timer.Stop()
		case <-timer.C:
			return protocol.AgentAuthSessionView{}, fmt.Errorf("%w: previous auth session is still terminating", ErrAgentAuthConflict)
		case <-ctx.Done():
			timer.Stop()
			return protocol.AgentAuthSessionView{}, ctx.Err()
		}
	}

	sessCtx, cancel := context.WithCancel(m.baseCtx)
	sessID := "auth_" + ulid.Make().String()
	now := time.Now()
	sess := &agentAuthSession{
		id:        sessID,
		adapter:   adp,
		ctx:       sessCtx,
		cancel:    cancel,
		startedAt: now,
		done:      make(chan struct{}),
		view: protocol.AgentAuthSessionView{
			SessionID:        sessID,
			MachineID:        m.cfg.MachineID,
			Adapter:          adp,
			Status:           protocol.AgentAuthStarting,
			Version:          1,
			SelectedMethodID: methodID,
			Message:          "正在准备登录认证...",
			UpdatedAt:        now.UnixMilli(),
		},
		methodCh: make(chan string, 1),
		formCh:   make(chan map[string]string, 1),
	}
	sess.timerMu.Lock()
	sess.armTimeoutLocked(effectiveAuthSessionTimeout(m.cfg.Timeout, methodID, nil))
	sess.timerMu.Unlock()
	m.activeByAdapter[adp] = sess
	m.sessions[sessID] = sess
	m.pruneRetainedLocked()
	initial := sess.snapshot()
	m.wg.Add(1)
	m.mu.Unlock()

	go func() {
		defer m.wg.Done()
		m.runSession(sess, methodID)
	}()
	return initial, nil
}

// Status returns the current UI-safe snapshot of sessionID for adp.
func (m *AgentAuthManager) Status(sessionID string, adp protocol.Adapter) (protocol.AgentAuthSessionView, error) {
	sess, err := m.lookupSession(sessionID, adp)
	if err != nil {
		return protocol.AgentAuthSessionView{}, err
	}
	return sess.snapshot(), nil
}

// Cancel terminates an active auth session and kills its entire subprocess group.
func (m *AgentAuthManager) Cancel(sessionID string, adp protocol.Adapter) (protocol.AgentAuthSessionView, error) {
	sess, err := m.lookupSession(sessionID, adp)
	if err != nil {
		return protocol.AgentAuthSessionView{}, err
	}
	snap := sess.snapshot()
	if snap.Status.IsTerminal() {
		return snap, nil
	}
	sess.requestCancel()
	timer := time.NewTimer(m.cfg.CancelGrace)
	defer timer.Stop()
	select {
	case <-sess.done:
	case <-timer.C:
	}
	return sess.snapshot(), nil
}

// CancelActive cancels any active interactive login session for adp and waits boundedly for cleanup.
func (m *AgentAuthManager) CancelActive(adp protocol.Adapter) {
	if m == nil {
		return
	}
	m.mu.Lock()
	sess := m.activeByAdapter[adp]
	m.mu.Unlock()
	if sess == nil {
		return
	}
	sess.requestCancel()
	timer := time.NewTimer(m.cfg.CancelGrace)
	defer timer.Stop()
	select {
	case <-sess.done:
	case <-timer.C:
	}
}

// SubmitInput delivers user method selection, authorization code, API key, or structured form content
// to an active session. Sensitive inputs are never logged, stored in view state, or emitted in events.
func (m *AgentAuthManager) SubmitInput(sessionID string, adp protocol.Adapter, req protocol.SubmitAgentAuthInputRequest) (protocol.AgentAuthSessionView, error) {
	sess, err := m.lookupSession(sessionID, adp)
	if err != nil {
		return protocol.AgentAuthSessionView{}, err
	}
	methodID, code, apiKey := strings.TrimSpace(req.MethodID), strings.TrimSpace(req.Code), strings.TrimSpace(req.APIKey)
	cleanContent, err := sanitizeSubmittedContent(req.Content)
	if err != nil {
		return protocol.AgentAuthSessionView{}, err
	}
	if methodID == "" && code == "" && apiKey == "" && len(cleanContent) == 0 {
		return protocol.AgentAuthSessionView{}, fmt.Errorf("%w: methodId, code, apiKey, or content is required", ErrAgentAuthInvalidInput)
	}
	if err := validateSecretLine("code", code); err != nil {
		return protocol.AgentAuthSessionView{}, err
	}
	if err := validateSecretLine("apiKey", apiKey); err != nil {
		return protocol.AgentAuthSessionView{}, err
	}

	sess.mu.Lock()
	if sess.view.Status.IsTerminal() {
		sess.mu.Unlock()
		return protocol.AgentAuthSessionView{}, fmt.Errorf("%w: session already finished", ErrAgentAuthConflict)
	}

	switch sess.view.Status {
	case protocol.AgentAuthMethods:
		if methodID == "" {
			sess.mu.Unlock()
			return protocol.AgentAuthSessionView{}, fmt.Errorf("%w: methodId is required", ErrAgentAuthInvalidInput)
		}
		if !slices.ContainsFunc(sess.view.AuthMethods, func(opt protocol.AgentAuthMethod) bool { return opt.ID == methodID }) {
			sess.mu.Unlock()
			return protocol.AgentAuthSessionView{}, fmt.Errorf("%w: unknown authentication method", ErrAgentAuthInvalidInput)
		}
		select {
		case sess.methodCh <- methodID:
		default:
			sess.mu.Unlock()
			return protocol.AgentAuthSessionView{}, fmt.Errorf("%w: method already selected", ErrAgentAuthConflict)
		}
		sess.view.Status = protocol.AgentAuthStarting
		sess.view.Version++
		sess.view.SelectedMethodID = methodID
		sess.view.AuthMethods, sess.view.Form = nil, nil
		sess.view.Message, sess.view.ErrorCode, sess.view.Error = "已选择认证方式，正在启动登录...", "", ""
		sess.view.UpdatedAt = time.Now().UnixMilli()
		snap := copyAuthView(sess.view)
		sess.mu.Unlock()
		m.emitUpdate(snap)
		return snap, nil

	case protocol.AgentAuthInputRequired:
		submitted, verr := buildSubmittedFormValues(sess.view.Form, cleanContent, apiKey, code)
		if verr != nil {
			sess.mu.Unlock()
			return protocol.AgentAuthSessionView{}, verr
		}
		select {
		case sess.formCh <- submitted:
		default:
			sess.mu.Unlock()
			return protocol.AgentAuthSessionView{}, fmt.Errorf("%w: input already submitted", ErrAgentAuthConflict)
		}
		sess.view.Status = protocol.AgentAuthStarting
		sess.view.Version++
		sess.view.Form = nil
		sess.view.Message, sess.view.ErrorCode, sess.view.Error = "已提交凭据，正在完成认证...", "", ""
		sess.view.UpdatedAt = time.Now().UnixMilli()
		snap := copyAuthView(sess.view)
		sess.mu.Unlock()
		m.emitUpdate(snap)
		return snap, nil

	case protocol.AgentAuthAuthorization:
		if code == "" {
			sess.mu.Unlock()
			return protocol.AgentAuthSessionView{}, fmt.Errorf("%w: authorization code is required", ErrAgentAuthInvalidInput)
		}
		if !sess.view.AcceptsCode {
			sess.mu.Unlock()
			return protocol.AgentAuthSessionView{}, fmt.Errorf("%w: flow does not accept manual code input", ErrAgentAuthConflict)
		}
		sess.mu.Unlock()

		sess.procMu.Lock()
		if sess.codeSubmitted {
			sess.procMu.Unlock()
			return protocol.AgentAuthSessionView{}, fmt.Errorf("%w: authorization code already submitted", ErrAgentAuthConflict)
		}
		stdin := sess.stdin
		if stdin == nil || sess.terminated {
			sess.procMu.Unlock()
			return protocol.AgentAuthSessionView{}, fmt.Errorf("%w: process is no longer accepting input", ErrAgentAuthConflict)
		}
		sess.codeSubmitted = true
		_, writeErr := io.WriteString(stdin, code+"\n")
		_ = stdin.Close()
		sess.stdin = nil
		sess.procMu.Unlock()
		if writeErr != nil {
			return protocol.AgentAuthSessionView{}, fmt.Errorf("%w: failed to deliver authorization code", ErrAgentAuthConflict)
		}
		return m.updateView(sess, func(v *protocol.AgentAuthSessionView) {
			if !v.Status.IsTerminal() {
				v.AcceptsCode = false
				v.Message = "已提交授权码，正在完成认证..."
			}
		}), nil

	default:
		sess.mu.Unlock()
		return protocol.AgentAuthSessionView{}, fmt.Errorf("%w: session is not awaiting input", ErrAgentAuthConflict)
	}
}

func sanitizeSubmittedContent(raw map[string]string) (map[string]string, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	if len(raw) > maxAgentAuthFormFields {
		return nil, fmt.Errorf("%w: too many form fields", ErrAgentAuthInvalidInput)
	}
	out := make(map[string]string, len(raw))
	for rawK, rawV := range raw {
		k, v := strings.TrimSpace(rawK), strings.TrimSpace(rawV)
		if k == "" || len(k) > 128 || strings.ContainsAny(k, "\r\n\x00") {
			return nil, fmt.Errorf("%w: invalid form field id", ErrAgentAuthInvalidInput)
		}
		if err := validateSecretLine(k, v); err != nil {
			return nil, err
		}
		out[k] = v
	}
	return out, nil
}

func buildSubmittedFormValues(form *protocol.AgentAuthForm, cleanContent map[string]string, apiKey, code string) (map[string]string, error) {
	submitted := map[string]string{}
	if len(cleanContent) > 0 {
		for k, v := range cleanContent {
			submitted[k] = v
		}
	} else {
		secret := apiKey
		if secret == "" {
			secret = code
		}
		if secret == "" {
			return nil, fmt.Errorf("%w: content, apiKey, or code is required", ErrAgentAuthInvalidInput)
		}
		targetID := "apiKey"
		if form != nil && len(form.Fields) > 0 {
			targetID = form.Fields[0].ID
		}
		submitted[targetID] = secret
	}
	if form != nil {
		for _, f := range form.Fields {
			val := strings.TrimSpace(submitted[f.ID])
			if f.Required && val == "" {
				return nil, fmt.Errorf("%w: missing required field %q", ErrAgentAuthInvalidInput, f.ID)
			}
			if f.Type == protocol.AgentAuthFieldSelect && len(f.Options) > 0 && val != "" {
				if !slices.ContainsFunc(f.Options, func(opt protocol.AgentAuthSelectOption) bool { return opt.Value == val }) {
					return nil, fmt.Errorf("%w: invalid option for field %q", ErrAgentAuthInvalidInput, f.ID)
				}
			}
		}
	}
	return submitted, nil
}

func validateSecretLine(field, val string) error {
	if val == "" {
		return nil
	}
	if len(val) > maxAgentAuthInputBytes {
		return fmt.Errorf("%w: %s exceeds maximum length", ErrAgentAuthInvalidInput, field)
	}
	if strings.ContainsAny(val, "\r\n\x00") {
		return fmt.Errorf("%w: %s must be a single line", ErrAgentAuthInvalidInput, field)
	}
	return nil
}

func (m *AgentAuthManager) lookupSession(sessionID string, adp protocol.Adapter) (*agentAuthSession, error) {
	if !protocol.SessionAdapter(adp).IsValid() {
		return nil, fmt.Errorf("%w: %s", ErrAgentAuthUnsupported, adp)
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return nil, ErrAgentAuthNotFound
	}
	m.mu.Lock()
	sess := m.sessions[sessionID]
	m.mu.Unlock()
	if sess == nil || sess.adapter != adp {
		return nil, ErrAgentAuthNotFound
	}
	return sess, nil
}

func (m *AgentAuthManager) pruneRetainedLocked() {
	excess := len(m.sessions) - maxRetainedAgentAuthSessions
	if excess <= 0 {
		return
	}
	type candidate struct {
		id        string
		updatedAt int64
	}
	var cands []candidate
	for id, sess := range m.sessions {
		if sess == nil || m.activeByAdapter[sess.adapter] == sess {
			continue
		}
		snap := sess.snapshot()
		if !snap.Status.IsTerminal() {
			continue
		}
		cands = append(cands, candidate{id: id, updatedAt: snap.UpdatedAt})
	}
	sort.Slice(cands, func(i, j int) bool {
		if cands[i].updatedAt != cands[j].updatedAt {
			return cands[i].updatedAt < cands[j].updatedAt
		}
		return cands[i].id < cands[j].id
	})
	for i := 0; i < len(cands) && i < excess; i++ {
		delete(m.sessions, cands[i].id)
	}
}

func copyAuthView(v protocol.AgentAuthSessionView) protocol.AgentAuthSessionView {
	if len(v.AuthMethods) > 0 {
		v.AuthMethods = append([]protocol.AgentAuthMethod(nil), v.AuthMethods...)
	}
	v.Form = cloneAuthForm(v.Form)
	return v
}

func (m *AgentAuthManager) updateView(sess *agentAuthSession, mutate func(*protocol.AgentAuthSessionView)) protocol.AgentAuthSessionView {
	sess.mu.Lock()
	before := copyAuthView(sess.view)
	mutate(&sess.view)
	changed := sess.view.Status != before.Status ||
		sess.view.SelectedMethodID != before.SelectedMethodID ||
		sess.view.AuthorizationURL != before.AuthorizationURL ||
		sess.view.UserCode != before.UserCode ||
		sess.view.AcceptsCode != before.AcceptsCode ||
		sess.view.ExpiresInSeconds != before.ExpiresInSeconds ||
		sess.view.Message != before.Message ||
		sess.view.ErrorCode != before.ErrorCode ||
		sess.view.Error != before.Error ||
		sess.view.OutputTail != before.OutputTail ||
		!slices.Equal(sess.view.AuthMethods, before.AuthMethods) ||
		!reflect.DeepEqual(sess.view.Form, before.Form)
	if changed {
		sess.view.Version++
		sess.view.UpdatedAt = time.Now().UnixMilli()
	}
	snap := copyAuthView(sess.view)
	sess.mu.Unlock()
	if changed {
		m.emitUpdate(snap)
	}
	return snap
}

func (m *AgentAuthManager) emitUpdate(view protocol.AgentAuthSessionView) {
	if m.cfg.OnUpdate != nil {
		m.cfg.OnUpdate(view)
	}
}

func (m *AgentAuthManager) runSession(sess *agentAuthSession, requestedMethod string) {
	runDone := make(chan struct{})
	defer func() {
		close(runDone)
		sess.stopTimer()
		sess.terminateResources()
		sess.clearProcess()
		sess.cancel()
		m.mu.Lock()
		if m.activeByAdapter[sess.adapter] == sess {
			delete(m.activeByAdapter, sess.adapter)
		}
		m.mu.Unlock()
		close(sess.done)
	}()

	go func() {
		select {
		case <-sess.ctx.Done():
			if !sess.cancelled.Load() && errors.Is(sess.ctx.Err(), context.DeadlineExceeded) {
				sess.timedOut.Store(true)
			}
			sess.terminateResources()
		case <-runDone:
		}
	}()

	if m.checkInterrupted(sess) {
		return
	}
	if isExplicitCLIMethod(sess.adapter, requestedMethod) {
		m.runCLILogin(sess, explicitCLILoginMethod(sess.adapter, requestedMethod))
		return
	}
	if m.tryACPAuth(sess, requestedMethod) || m.checkInterrupted(sess) {
		return
	}
	m.runCLILogin(sess, requestedMethod)
}

func isExplicitCLIMethod(adp protocol.Adapter, methodID string) bool {
	low := strings.ToLower(strings.TrimSpace(methodID))
	switch low {
	case "cli_oauth", "cli_device_auth", "cli_api_key", "api_key",
		"codex_device_auth", "codex_oauth", "codex_api_key",
		"claude_oauth", "claude-ai-login", "console-login", "agy_login":
		return true
	}
	switch adp {
	case protocol.AdapterAgy:
		return isAgyWebLoginMethodID(low)
	case protocol.AdapterCodex:
		return isCodexDeviceMethodID(low)
	default:
		return false
	}
}

func explicitCLILoginMethod(adp protocol.Adapter, methodID string) string {
	switch adp {
	case protocol.AdapterAgy:
		if isAgyWebLoginMethodID(methodID) {
			return "agy_login"
		}
	case protocol.AdapterCodex:
		if isCodexDeviceMethodID(methodID) {
			return "codex_device_auth"
		}
	}
	return methodID
}

func resetTransientAuthFields(v *protocol.AgentAuthSessionView) {
	v.AuthMethods = nil
	v.AuthorizationURL = ""
	v.UserCode = ""
	v.AcceptsCode = false
	v.Form = nil
	v.ExpiresInSeconds = 0
}

func (m *AgentAuthManager) checkInterrupted(sess *agentAuthSession) bool {
	if sess.cancelled.Load() {
		m.finishCancelled(sess)
		return true
	}
	if sess.timedOut.Load() || errors.Is(sess.ctx.Err(), context.DeadlineExceeded) {
		sess.timedOut.Store(true)
		m.finishControlledError(sess, AuthErrTimeout, "登录认证超时，请重试")
		return true
	}
	if sess.ctx.Err() != nil {
		m.finishCancelled(sess)
		return true
	}
	return false
}

func (m *AgentAuthManager) finishCancelled(sess *agentAuthSession) {
	m.updateView(sess, func(v *protocol.AgentAuthSessionView) {
		if v.Status.IsTerminal() {
			return
		}
		v.Status = protocol.AgentAuthCancelled
		resetTransientAuthFields(v)
		v.OutputTail = ""
		v.Message, v.ErrorCode, v.Error = "已取消登录", "", ""
	})
}

func (m *AgentAuthManager) finishControlledError(sess *agentAuthSession, errCode, fixedMsg string) {
	m.finishControlledErrorWithTail(sess, errCode, fixedMsg, "")
}

func (m *AgentAuthManager) finishControlledErrorWithTail(sess *agentAuthSession, errCode, fixedMsg, outputTail string) {
	if fixedMsg == "" {
		fixedMsg = "登录认证失败，请重试"
	}
	sanitizedTail := SanitizeAuthOutputTail(outputTail)
	m.updateView(sess, func(v *protocol.AgentAuthSessionView) {
		if v.Status.IsTerminal() {
			return
		}
		v.Status = protocol.AgentAuthError
		resetTransientAuthFields(v)
		if sanitizedTail != "" {
			v.OutputTail = sanitizedTail
		}
		v.Message, v.ErrorCode, v.Error = "", errCode, fixedMsg
	})
}

func (m *AgentAuthManager) finishAuthenticated(sess *agentAuthSession) {
	if m.checkInterrupted(sess) {
		return
	}
	if m.cfg.OnAuthenticated == nil {
		m.finishControlledError(sess, AuthErrReprobeFailed, "认证流程已结束，但无法确认 Agent 就绪状态，请手动检查")
		return
	}
	probeCtx, cancel := context.WithTimeout(m.baseCtx, 25*time.Second)
	probe, checked := m.cfg.OnAuthenticated(probeCtx, sess.adapter)
	cancel()
	if m.checkInterrupted(sess) {
		return
	}
	if !checked {
		m.finishControlledError(sess, AuthErrReprobeFailed, "认证流程已结束，但刷新 Agent 状态失败，请重试或手动检查")
		return
	}
	switch probe.State {
	case protocol.AgentStateReady:
		m.updateView(sess, func(v *protocol.AgentAuthSessionView) {
			if v.Status.IsTerminal() {
				return
			}
			v.Status = protocol.AgentAuthAuthenticated
			resetTransientAuthFields(v)
			v.OutputTail = ""
			v.Message, v.ErrorCode, v.Error = "登录成功，Agent 已就绪", "", ""
		})
	case protocol.AgentStateDisabled:
		m.finishControlledError(sess, AuthErrAdapterDisabled, "该 Agent 已被禁用，无法完成登录")
	case protocol.AgentStateNeedsLogin:
		m.finishControlledError(sess, AuthErrReprobeNeedsLogin, "认证流程已结束，但重探校验仍显示未登录，请重试")
	default:
		m.finishControlledError(sess, AuthErrReprobeFailed, "认证流程已结束，但刷新 Agent 状态失败，请重试或手动检查")
	}
}

func (m *AgentAuthManager) runCLILogin(sess *agentAuthSession, requestedMethod string) {
	resolveFn := m.cfg.ResolveCLILoginFn
	if resolveFn == nil {
		resolveFn = m.defaultResolveCLILogin
	}
	spec, err := resolveFn(sess.adapter, requestedMethod)
	if err != nil {
		if errors.Is(err, ErrAgentAuthTerminalRequired) {
			if sess.adapter == protocol.AdapterPi {
				m.finishControlledError(sess, AuthErrTerminalRequired, "Pi 交互式终端登录需在目标设备终端完成，或直接在下方环境变量中配置对应 Provider API Key")
			} else {
				m.finishControlledError(sess, AuthErrTerminalRequired, "OpenCode 交互式登录需在目标设备终端运行 opencode auth login，或直接在下方环境变量中配置对应 Provider API Key")
			}
			return
		}
		m.finishControlledError(sess, AuthErrCLINotFound, "未在该机器检测到对应 Agent CLI，请先点击「一键安装」或检查路径")
		return
	}
	if spec.MethodID == "" {
		spec.MethodID = requestedMethod
	}
	m.runCLISpec(sess, spec)
}

func (m *AgentAuthManager) runCLISpec(sess *agentAuthSession, spec CLIAuthLaunchSpec) {
	sess.extendTimeout(effectiveAuthSessionTimeout(m.cfg.Timeout, spec.MethodID, nil))
	var apiKeyInput string
	if spec.NeedsAPIKey {
		prompt := spec.Message
		if prompt == "" {
			prompt = "请输入 API Key 完成登录"
		}
		m.updateView(sess, func(v *protocol.AgentAuthSessionView) {
			v.Status = protocol.AgentAuthInputRequired
			if spec.MethodID != "" {
				v.SelectedMethodID = spec.MethodID
			}
			v.AuthMethods = nil
			v.Form = buildAPIKeyForm("", prompt, "API Key")
			v.Message, v.ErrorCode, v.Error = prompt, "", ""
		})
		select {
		case vals := <-sess.formCh:
			apiKeyInput = firstSubmittedValue(vals, "apiKey")
		case <-sess.ctx.Done():
			m.checkInterrupted(sess)
			return
		}
		if m.checkInterrupted(sess) {
			return
		}
	}
	if m.checkInterrupted(sess) {
		return
	}

	cmd := exec.Command(spec.Bin, spec.Args...)
	prepareManagedProcessTree(cmd)
	if home, herr := os.UserHomeDir(); herr == nil && home != "" {
		cmd.Dir = home
	}
	cmd.Env = buildAuthProcessEnv(m.mergedPATH(), spec.ExtraEnv, sess.adapter == protocol.AdapterClaude)

	stdin, err := cmd.StdinPipe()
	if err != nil {
		m.finishControlledError(sess, AuthErrStartFailed, "无法初始化认证输入通道，请重试")
		return
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		m.finishControlledError(sess, AuthErrStartFailed, "无法初始化认证输出通道，请重试")
		return
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		m.finishControlledError(sess, AuthErrStartFailed, "无法初始化认证错误通道，请重试")
		return
	}
	tree, err := startManagedProcessTree(cmd)
	if err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		_ = stderr.Close()
		m.finishControlledError(sess, AuthErrStartFailed, "无法启动认证进程，请检查目标机器环境")
		return
	}

	if m.cfg.OnBeforeRegisterProcess != nil {
		m.cfg.OnBeforeRegisterProcess()
	}
	if !sess.registerProcess(cmd, tree, stdin) {
		_ = stdout.Close()
		_ = stderr.Close()
		m.checkInterrupted(sess)
		return
	}

	if spec.NeedsAPIKey {
		sess.procMu.Lock()
		activeStdin := sess.stdin
		sess.stdin = nil
		sess.procMu.Unlock()
		var wErr error
		if activeStdin != nil {
			_, wErr = io.WriteString(activeStdin, apiKeyInput+"\n")
			_ = activeStdin.Close()
		} else {
			wErr = errors.New("stdin closed")
		}
		apiKeyInput = ""
		if wErr != nil {
			tree.Terminate()
			reapCommandBounded(cmd, tree, 2*time.Second)
			sess.clearProcess()
			if !m.checkInterrupted(sess) {
				m.finishControlledError(sess, AuthErrInputDeliveryFailed, "提交 API Key 失败，请重试")
			}
			return
		}
	}

	parser := NewAgentAuthOutputParser(sess.adapter, spec.MethodID, spec.AcceptsCode)
	rawTail := newBoundedTailBuffer(maxAgentAuthOutputBufferBytes)
	applyParsed := func(parsed *ParsedAgentAuthorization, tail string) {
		sess.extendTimeout(effectiveAuthSessionTimeout(m.cfg.Timeout, spec.MethodID, parsed))
		sess.procMu.Lock()
		submitted := sess.codeSubmitted
		sess.procMu.Unlock()
		m.updateView(sess, func(v *protocol.AgentAuthSessionView) {
			if v.Status.IsTerminal() {
				return
			}
			v.Status = protocol.AgentAuthAuthorization
			if spec.MethodID != "" {
				v.SelectedMethodID = spec.MethodID
			}
			v.AuthMethods = nil
			v.AuthorizationURL = parsed.AuthorizationURL
			if parsed.UserCode != "" {
				v.UserCode = parsed.UserCode
			}
			v.AcceptsCode = parsed.AcceptsCode && !submitted
			if parsed.ExpiresInSeconds > 0 {
				v.ExpiresInSeconds = parsed.ExpiresInSeconds
			}
			if tail != "" {
				v.OutputTail = tail
			}
			effectiveParsed := *parsed
			if effectiveParsed.UserCode == "" {
				effectiveParsed.UserCode = v.UserCode
			}
			effectiveParsed.AcceptsCode = v.AcceptsCode
			v.Message = formatAuthAuthorizationMessage(effectiveParsed)
			v.ErrorCode, v.Error = "", ""
		})
	}
	updateTailOnly := func(tail string) {
		if tail == "" {
			return
		}
		m.updateView(sess, func(v *protocol.AgentAuthSessionView) {
			if v.Status.IsTerminal() {
				return
			}
			v.OutputTail = tail
		})
	}
	consumeStream := func(r io.Reader) {
		buf := make([]byte, 4096)
		var lineBuf strings.Builder
		const maxPendingLineBytes = 8192
		flushCompleteLines := func(chunk string) {
			lineBuf.WriteString(chunk)
			s := lineBuf.String()
			if idx := strings.LastIndexByte(s, '\n'); idx >= 0 {
				_, _ = rawTail.Write([]byte(s[:idx+1]))
				lineBuf.Reset()
				lineBuf.WriteString(s[idx+1:])
			} else if lineBuf.Len() > maxPendingLineBytes {
				// Bound pathological newline-less streams while keeping the latest suffix.
				kept := s[len(s)-maxPendingLineBytes:]
				lineBuf.Reset()
				lineBuf.WriteString(kept)
			}
		}
		for {
			n, rerr := r.Read(buf)
			if n > 0 {
				chunk := string(buf[:n])
				flushCompleteLines(chunk)
				tail := sanitizeCompleteAuthOutputLines(rawTail.String())
				if parsed, updated := parser.Push(chunk); updated {
					applyParsed(parsed, tail)
				} else {
					updateTailOnly(tail)
				}
			}
			if rerr != nil {
				if lineBuf.Len() > 0 {
					_, _ = rawTail.Write([]byte(lineBuf.String() + "\n"))
					lineBuf.Reset()
				}
				tail := SanitizeAuthOutputTail(rawTail.String())
				if parsed, updated := parser.Flush(); updated {
					applyParsed(parsed, tail)
				} else {
					updateTailOnly(tail)
				}
				return
			}
		}
	}

	var ioWG sync.WaitGroup
	ioWG.Add(2)
	go func() { defer ioWG.Done(); consumeStream(stdout) }()
	go func() { defer ioWG.Done(); consumeStream(stderr) }()

	ioWG.Wait()
	waitErr := cmd.Wait()
	tree.Terminate()
	sess.clearProcess()

	if m.checkInterrupted(sess) {
		return
	}
	finalTail := SanitizeAuthOutputTail(rawTail.String())
	if waitErr != nil {
		var exitErr *exec.ExitError
		if errors.As(waitErr, &exitErr) && exitErr.ExitCode() >= 0 {
			m.finishControlledErrorWithTail(sess, AuthErrProcessFailed, fmt.Sprintf("登录进程未成功完成（退出码 %d），请重试", exitErr.ExitCode()), finalTail)
			return
		}
		m.finishControlledErrorWithTail(sess, AuthErrProcessFailed, "登录认证未完成，请重试", finalTail)
		return
	}
	m.finishAuthenticated(sess)
}

func (m *AgentAuthManager) mergedPATH() string {
	if m.cfg.AgentMgr != nil && m.cfg.AgentMgr.MergedPATH() != "" {
		return m.cfg.AgentMgr.MergedPATH()
	}
	return os.Getenv("PATH")
}

func buildAuthProcessEnv(mergedPATH string, extra []string, stripClaudeRemoteVars bool) []string {
	env := make([]string, 0, len(os.Environ())+len(extra)+2)
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "FORCE_COLOR=") {
			continue
		}
		if stripClaudeRemoteVars && (strings.HasPrefix(kv, "SSH_CONNECTION=") ||
			strings.HasPrefix(kv, "SSH_CLIENT=") ||
			strings.HasPrefix(kv, "SSH_TTY=") ||
			strings.HasPrefix(kv, "NO_BROWSER=") ||
			strings.HasPrefix(kv, "CLAUDE_CODE_REMOTE=")) {
			continue
		}
		env = append(env, kv)
	}
	if mergedPATH != "" {
		env = setEnvVar(env, "PATH", mergedPATH)
	}
	env = setEnvVar(env, "NO_COLOR", "1")
	for _, kv := range extra {
		if k, v, ok := strings.Cut(kv, "="); ok && strings.TrimSpace(k) != "" {
			env = setEnvVar(env, strings.TrimSpace(k), v)
		}
	}
	return env
}

func (m *AgentAuthManager) resolveManagedAdapterBin(name string) string {
	if m.cfg.AgentMgr == nil || strings.TrimSpace(name) == "" {
		return ""
	}
	cand := filepath.Join(m.cfg.AgentMgr.cfg.DataDir, "acp-adapters", "node_modules", ".bin", name)
	if isExecutableFile(cand) {
		return cand
	}
	return ""
}

func (m *AgentAuthManager) resolveCodexCLIBin() string {
	if m.cfg.AgentMgr != nil {
		if bin := m.cfg.AgentMgr.ResolveMainCLIBin(protocol.AdapterCodex); bin != "" {
			return bin
		}
	}
	return m.resolveManagedAdapterBin("codex")
}

func (m *AgentAuthManager) resolveClaudeBridgeBin() (string, []string) {
	if m.cfg.AgentMgr == nil {
		return "", nil
	}
	m.cfg.AgentMgr.mu.RLock()
	hubCfg := m.cfg.AgentMgr.hubConfigs[string(protocol.AdapterClaude)]
	m.cfg.AgentMgr.mu.RUnlock()
	if binPath, args, _, _ := m.cfg.AgentMgr.resolveBridgeBinary(protocol.AdapterClaude, hubCfg); binPath != "" {
		return binPath, args
	}
	if bin := m.resolveManagedAdapterBin("claude-agent-acp"); bin != "" {
		return bin, nil
	}
	return "", nil
}

func (m *AgentAuthManager) adapterHubEnvPairs(adp protocol.Adapter) []string {
	if m.cfg.AgentMgr == nil {
		return nil
	}
	m.cfg.AgentMgr.mu.RLock()
	hubCfg := m.cfg.AgentMgr.hubConfigs[string(adp)]
	m.cfg.AgentMgr.mu.RUnlock()
	return sanitizedAgentEnvPairs(hubCfg.Env)
}

func (m *AgentAuthManager) defaultResolveCLILogin(adp protocol.Adapter, methodID string) (CLIAuthLaunchSpec, error) {
	if m.cfg.AgentMgr == nil {
		return CLIAuthLaunchSpec{}, fmt.Errorf("agent manager unavailable for %s", adp)
	}
	extraEnv := m.adapterHubEnvPairs(adp)

	switch adp {
	case protocol.AdapterCodex:
		bin := m.resolveCodexCLIBin()
		if bin == "" {
			return CLIAuthLaunchSpec{}, fmt.Errorf("codex cli not found")
		}
		switch strings.ToLower(strings.TrimSpace(methodID)) {
		case "codex_api_key", "cli_api_key", "api_key", "api-key", "openai-api-key", "codex-api-key":
			return CLIAuthLaunchSpec{
				Bin: bin, Args: []string{"login", "--with-api-key"}, ExtraEnv: extraEnv,
				NeedsAPIKey: true, MethodID: "codex_api_key", Message: "请输入 OpenAI API Key",
			}, nil
		case "codex_oauth", "cli_oauth":
			return CLIAuthLaunchSpec{Bin: bin, Args: []string{"login"}, ExtraEnv: extraEnv, MethodID: "codex_oauth"}, nil
		default:
			return CLIAuthLaunchSpec{Bin: bin, Args: []string{"login", "--device-auth"}, ExtraEnv: extraEnv, MethodID: "codex_device_auth"}, nil
		}

	case protocol.AdapterClaude:
		subArgs, effectiveMethod := []string{"auth", "login", "--claudeai"}, "claude-ai-login"
		if strings.EqualFold(strings.TrimSpace(methodID), "console-login") {
			subArgs, effectiveMethod = []string{"auth", "login", "--console"}, "console-login"
		}
		if mainBin := m.cfg.AgentMgr.ResolveMainCLIBin(protocol.AdapterClaude); mainBin != "" {
			return CLIAuthLaunchSpec{Bin: mainBin, Args: subArgs, ExtraEnv: extraEnv, AcceptsCode: true, MethodID: effectiveMethod}, nil
		}
		if bridgeBin, _ := m.resolveClaudeBridgeBin(); bridgeBin != "" {
			return CLIAuthLaunchSpec{Bin: bridgeBin, Args: append([]string{"--cli"}, subArgs...), ExtraEnv: extraEnv, AcceptsCode: true, MethodID: effectiveMethod}, nil
		}
		return CLIAuthLaunchSpec{}, fmt.Errorf("claude cli and bridge not found")

	case protocol.AdapterAgy:
		bin := m.cfg.AgentMgr.ResolveMainCLIBin(protocol.AdapterAgy)
		if bin == "" {
			return CLIAuthLaunchSpec{}, fmt.Errorf("agy cli not found")
		}
		return CLIAuthLaunchSpec{
			Bin: bin, Args: []string{"acp", "--login", "--disable-telemetry"},
			ExtraEnv: setEnvVar(extraEnv, "AGY_CLI_DISABLE_AUTO_UPDATE", "true"), AcceptsCode: true, MethodID: "agy_login",
		}, nil

	case protocol.AdapterOpenCode, protocol.AdapterPi:
		return CLIAuthLaunchSpec{}, ErrAgentAuthTerminalRequired

	default:
		return CLIAuthLaunchSpec{}, fmt.Errorf("%w: %s", ErrAgentAuthUnsupported, adp)
	}
}

func buildAPIKeyForm(title, desc, label string) *protocol.AgentAuthForm {
	if label == "" {
		label = "API Key"
	}
	return &protocol.AgentAuthForm{
		Title:       title,
		Description: desc,
		Fields: []protocol.AgentAuthFormField{{
			ID:       "apiKey",
			Type:     protocol.AgentAuthFieldSecret,
			Label:    label,
			Required: true,
		}},
	}
}

func firstSubmittedValue(vals map[string]string, preferredKey string) string {
	if v := strings.TrimSpace(vals[preferredKey]); v != "" {
		return v
	}
	for _, v := range vals {
		if t := strings.TrimSpace(v); t != "" {
			return t
		}
	}
	return ""
}

func cloneAuthForm(f *protocol.AgentAuthForm) *protocol.AgentAuthForm {
	if f == nil {
		return nil
	}
	cp := &protocol.AgentAuthForm{Title: f.Title, Description: f.Description}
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

func agentAuthErrorCode(err error) string {
	switch {
	case errors.Is(err, ErrAgentAuthNotFound):
		return "not_found"
	case errors.Is(err, ErrAgentAuthInvalidInput):
		return "invalid_input"
	case errors.Is(err, ErrAgentAuthDisabled):
		return "disabled"
	case errors.Is(err, ErrAgentAuthConflict), errors.Is(err, ErrAgentAuthClosed):
		return "conflict"
	case errors.Is(err, ErrAgentAuthUnsupported):
		return "unsupported"
	default:
		return "internal"
	}
}

func agentAuthRPCErrorMessage(err error) string {
	switch {
	case errors.Is(err, ErrAgentAuthNotFound):
		return "authentication session not found"
	case errors.Is(err, ErrAgentAuthInvalidInput):
		return "invalid authentication input"
	case errors.Is(err, ErrAgentAuthDisabled):
		return "adapter is disabled"
	case errors.Is(err, ErrAgentAuthClosed):
		return "runner is shutting down"
	case errors.Is(err, ErrAgentAuthConflict):
		return "authentication session conflict"
	case errors.Is(err, ErrAgentAuthUnsupported):
		return "unsupported adapter"
	default:
		return "agent authentication request failed"
	}
}
