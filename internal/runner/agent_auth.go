package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	acp "github.com/coder/acp-go-sdk"
	"github.com/oklog/ulid/v2"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

const (
	defaultAgentAuthTimeout       = 5 * time.Minute
	defaultAgentAuthCancelGrace   = 3 * time.Second
	defaultACPAuthProbeTimeout    = 12 * time.Second
	maxAgentAuthOutputBufferBytes = 32 * 1024
	maxAgentAuthInputBytes        = 4096
	maxRetainedAgentAuthSessions  = 32
)

// Sentinel errors returned by AgentAuthManager for structured RPC/HTTP error mapping.
var (
	ErrAgentAuthNotFound     = errors.New("agent auth session not found")
	ErrAgentAuthInvalidInput = errors.New("invalid agent auth input")
	ErrAgentAuthConflict     = errors.New("agent auth session state conflict")
	ErrAgentAuthUnsupported  = errors.New("unsupported adapter for agent auth")
	ErrAgentAuthDisabled     = errors.New("adapter is disabled")
	ErrAgentAuthClosed       = errors.New("agent auth manager is shutting down")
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
)

var (
	reANSIOSC = regexp.MustCompile(`\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)`)
	reANSICSI = regexp.MustCompile(`\x1b\[[0-?]*[ -/]*[@-~]`)
	reANSIEsc = regexp.MustCompile(`\x1b[@-Z\\-_]`)

	reCandidateURL   = regexp.MustCompile(`https?://[^\s"'<>]+`)
	reDeviceUserCode = regexp.MustCompile(`\b[A-Z0-9]{4}-[A-Z0-9]{4,8}\b`)
	reStrictUserCode = regexp.MustCompile(`^[A-Za-z0-9]{3,8}(?:-[A-Za-z0-9]{3,8})+$`)
	reExpiresSeconds = regexp.MustCompile(`(?i)\bexpires in (\d+)\s*(?:s|sec|secs|seconds?)\b`)
	reExpiresMinutes = regexp.MustCompile(`(?i)\bexpires in (\d+)\s*(?:m|min|mins|minutes?)\b`)
	reCodePromptHint = regexp.MustCompile(`(?i)\b(paste (?:the )?(?:authorization )?code|enter (?:the )?authorization code|authorization code here|paste code)\b`)
)

// StripANSI removes terminal VT/ANSI escape sequences and normalizes carriage returns.
func StripANSI(s string) string {
	s = reANSIOSC.ReplaceAllString(s, "")
	s = reANSICSI.ReplaceAllString(s, "")
	s = reANSIEsc.ReplaceAllString(s, "")
	s = strings.ReplaceAll(s, "\r", "")
	return s
}

// ValidateAuthorizationURL validates raw strictly for adp and optional methodID using the shared protocol validator.
func ValidateAuthorizationURL(adp protocol.Adapter, methodID, raw string) (string, bool) {
	return protocol.ValidateAgentAuthURL(adp, methodID, raw)
}

// ParsedAgentAuthorization holds structured UI-safe authorization metadata extracted from CLI/ACP output.
type ParsedAgentAuthorization struct {
	AuthorizationURL string
	UserCode         string
	AcceptsCode      bool
	ExpiresInSeconds int
}

// AgentAuthOutputParser incrementally parses chunked stdout/stderr output from an auth process
// to extract strictly validated OAuth URLs, short device codes, expiration hints, and code-input prompts.
type AgentAuthOutputParser struct {
	adapter            protocol.Adapter
	methodID           string
	defaultAcceptsCode bool

	mu     sync.Mutex
	buf    string
	lastFP string
}

// NewAgentAuthOutputParser creates an incremental strict output parser for (adp, methodID).
func NewAgentAuthOutputParser(adp protocol.Adapter, methodID string, defaultAcceptsCode bool) *AgentAuthOutputParser {
	return &AgentAuthOutputParser{
		adapter:            adp,
		methodID:           methodID,
		defaultAcceptsCode: defaultAcceptsCode,
	}
}

// Push appends a new output chunk and returns updated parsed authorization info when new fields appear.
func (p *AgentAuthOutputParser) Push(chunk string) (*ParsedAgentAuthorization, bool) {
	if chunk == "" {
		return nil, false
	}
	p.mu.Lock()
	defer p.mu.Unlock()

	p.buf += StripANSI(chunk)
	if len(p.buf) > maxAgentAuthOutputBufferBytes {
		p.buf = p.buf[len(p.buf)-maxAgentAuthOutputBufferBytes:]
	}

	var authURL string
	for _, rawMatch := range reCandidateURL.FindAllString(p.buf, -1) {
		if valid, ok := protocol.ValidateAgentAuthURL(p.adapter, p.methodID, rawMatch); ok {
			authURL = valid
			break
		}
	}
	if authURL == "" {
		return nil, false
	}

	parsed := ParsedAgentAuthorization{
		AuthorizationURL: authURL,
		AcceptsCode:      p.defaultAcceptsCode || reCodePromptHint.MatchString(p.buf),
	}

	if u, err := url.Parse(authURL); err == nil {
		if uc := strings.TrimSpace(u.Query().Get("user_code")); uc != "" && reStrictUserCode.MatchString(uc) {
			parsed.UserCode = strings.ToUpper(uc)
		}
	}
	if parsed.UserCode == "" {
		// Strip URLs before scanning for standalone device user codes so opaque URL query tokens are never misread as user codes.
		nonURLBuf := reCandidateURL.ReplaceAllString(p.buf, " ")
		if m := reDeviceUserCode.FindString(nonURLBuf); m != "" {
			parsed.UserCode = m
		}
	}

	if m := reExpiresSeconds.FindStringSubmatch(p.buf); len(m) == 2 {
		if n, err := strconv.Atoi(m[1]); err == nil && n > 0 {
			parsed.ExpiresInSeconds = n
		}
	} else if m := reExpiresMinutes.FindStringSubmatch(p.buf); len(m) == 2 {
		if n, err := strconv.Atoi(m[1]); err == nil && n > 0 {
			parsed.ExpiresInSeconds = n * 60
		}
	}

	fpBytes, _ := json.Marshal(parsed)
	fp := string(fpBytes)
	if fp == p.lastFP {
		return nil, false
	}
	p.lastFP = fp
	return &parsed, true
}

// ACPAuthHandle abstracts a live ACP bridge process probed for native or terminal authentication,
// allowing unit tests to inject deterministic ACP auth methods and elicitation flows.
type ACPAuthHandle interface {
	Methods() []protocol.AgentAuthMethod
	TerminalLaunch(methodID string) (CLIAuthLaunchSpec, bool)
	Authenticate(
		ctx context.Context,
		methodID string,
		onAuthorization func(ParsedAgentAuthorization),
		requestInput func() (string, error),
	) error
	Close() error
}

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
	MachineID         string
	AgentMgr          *AgentManager
	Timeout           time.Duration
	CancelGrace       time.Duration
	OnUpdate          func(protocol.AgentAuthSessionView)
	OnAuthenticated   func(ctx context.Context, adp protocol.Adapter) (protocol.AgentProbe, bool)
	ProbeACPFn        func(ctx context.Context, adp protocol.Adapter) (ACPAuthHandle, error)
	ResolveCLILoginFn func(adp protocol.Adapter, methodID string) (CLIAuthLaunchSpec, error)
	// Test hook invoked right after cmd.Start() and right before atomic process registration.
	OnBeforeRegisterProcess func()
}

type agentAuthSession struct {
	id      string
	adapter protocol.Adapter

	ctx       context.Context
	cancel    context.CancelFunc
	cancelled atomic.Bool
	timedOut  atomic.Bool
	done      chan struct{}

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
	secretCh chan string
}

func (s *agentAuthSession) snapshot() protocol.AgentAuthSessionView {
	s.mu.Lock()
	defer s.mu.Unlock()
	return copyAuthView(s.view)
}

// registerProcess atomically registers a started managed subprocess tree or kills, reaps, and releases it
// immediately if the session was already cancelled/timed out/closed before registration.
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
	s.cmd = cmd
	s.tree = tree
	s.stdin = stdin
	s.codeSubmitted = false
	s.procMu.Unlock()
	return true
}

func (s *agentAuthSession) clearProcess() {
	s.procMu.Lock()
	stdin := s.stdin
	tree := s.tree
	s.cmd = nil
	s.tree = nil
	s.stdin = nil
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
	tree := s.tree
	stdin := s.stdin
	h := s.acpHandle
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
// Disabled adapters are rejected upfront before cancelling or creating any session.
func (m *AgentAuthManager) Start(ctx context.Context, adp protocol.Adapter, methodID string) (protocol.AgentAuthSessionView, error) {
	if !protocol.SessionAdapter(adp).IsValid() {
		return protocol.AgentAuthSessionView{}, fmt.Errorf("%w: %s", ErrAgentAuthUnsupported, adp)
	}
	methodID = strings.TrimSpace(methodID)
	if len(methodID) > 128 {
		return protocol.AgentAuthSessionView{}, fmt.Errorf("%w: methodId too long", ErrAgentAuthInvalidInput)
	}
	// Important #5: Reject disabled adapters upfront (never fall back to CLI login).
	if m.cfg.AgentMgr != nil && !m.cfg.AgentMgr.IsAdapterEnabled(adp) {
		return protocol.AgentAuthSessionView{}, fmt.Errorf("%w: %s", ErrAgentAuthDisabled, adp)
	}

	// Atomically check closed state, drain any prior active session, and register the new session + wg.Add(1).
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

	// m.mu is held here, !m.closed, adapter enabled, and m.activeByAdapter[adp] == nil.
	sessCtx, cancel := context.WithTimeout(m.baseCtx, m.cfg.Timeout)
	now := time.Now().UnixMilli()
	sessID := "auth_" + ulid.Make().String()
	sess := &agentAuthSession{
		id:      sessID,
		adapter: adp,
		ctx:     sessCtx,
		cancel:  cancel,
		done:    make(chan struct{}),
		view: protocol.AgentAuthSessionView{
			SessionID:        sessID,
			MachineID:        m.cfg.MachineID,
			Adapter:          adp,
			Status:           protocol.AgentAuthStarting,
			Version:          1,
			SelectedMethodID: methodID,
			Message:          "正在准备登录认证...",
			UpdatedAt:        now,
		},
		methodCh: make(chan string, 1),
		secretCh: make(chan string, 1),
	}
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

// SubmitInput delivers user method selection, authorization code, or API key to an active session.
// Sensitive inputs are never logged, stored in view state, or emitted in events.
func (m *AgentAuthManager) SubmitInput(sessionID string, adp protocol.Adapter, req protocol.SubmitAgentAuthInputRequest) (protocol.AgentAuthSessionView, error) {
	sess, err := m.lookupSession(sessionID, adp)
	if err != nil {
		return protocol.AgentAuthSessionView{}, err
	}

	methodID := strings.TrimSpace(req.MethodID)
	code := strings.TrimSpace(req.Code)
	apiKey := strings.TrimSpace(req.APIKey)

	if methodID == "" && code == "" && apiKey == "" {
		return protocol.AgentAuthSessionView{}, fmt.Errorf("%w: methodId, code, or apiKey is required", ErrAgentAuthInvalidInput)
	}
	if err := validateSecretLine("code", code); err != nil {
		return protocol.AgentAuthSessionView{}, err
	}
	if err := validateSecretLine("apiKey", apiKey); err != nil {
		return protocol.AgentAuthSessionView{}, err
	}

	sess.mu.Lock()
	status := sess.view.Status
	if status.IsTerminal() {
		sess.mu.Unlock()
		return protocol.AgentAuthSessionView{}, fmt.Errorf("%w: session already finished", ErrAgentAuthConflict)
	}

	switch status {
	case protocol.AgentAuthMethods:
		if methodID == "" {
			sess.mu.Unlock()
			return protocol.AgentAuthSessionView{}, fmt.Errorf("%w: methodId is required", ErrAgentAuthInvalidInput)
		}
		validMethod := false
		for _, opt := range sess.view.AuthMethods {
			if opt.ID == methodID {
				validMethod = true
				break
			}
		}
		if !validMethod {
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
		sess.view.AuthMethods = nil
		sess.view.Message = "已选择认证方式，正在启动登录..."
		sess.view.ErrorCode = ""
		sess.view.Error = ""
		sess.view.UpdatedAt = time.Now().UnixMilli()
		snap := copyAuthView(sess.view)
		sess.mu.Unlock()
		m.emitUpdate(snap)
		return snap, nil

	case protocol.AgentAuthInputRequired:
		secret := apiKey
		if secret == "" {
			secret = code
		}
		if secret == "" {
			sess.mu.Unlock()
			return protocol.AgentAuthSessionView{}, fmt.Errorf("%w: apiKey or code is required", ErrAgentAuthInvalidInput)
		}
		select {
		case sess.secretCh <- secret:
		default:
			sess.mu.Unlock()
			return protocol.AgentAuthSessionView{}, fmt.Errorf("%w: input already submitted", ErrAgentAuthConflict)
		}
		sess.view.Status = protocol.AgentAuthStarting
		sess.view.Version++
		sess.view.Message = "已提交凭据，正在完成认证..."
		sess.view.ErrorCode = ""
		sess.view.Error = ""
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
		closeErr := stdin.Close()
		sess.stdin = nil
		sess.procMu.Unlock()
		if writeErr != nil {
			return protocol.AgentAuthSessionView{}, fmt.Errorf("%w: failed to deliver authorization code", ErrAgentAuthConflict)
		}
		_ = closeErr

		snap := m.updateView(sess, func(v *protocol.AgentAuthSessionView) {
			if !v.Status.IsTerminal() {
				v.AcceptsCode = false
				v.Message = "已提交授权码，正在完成认证..."
			}
		})
		return snap, nil

	default:
		sess.mu.Unlock()
		return protocol.AgentAuthSessionView{}, fmt.Errorf("%w: session is not awaiting input", ErrAgentAuthConflict)
	}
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

// pruneRetainedLocked evicts ONLY the oldest excess terminal non-active sessions by UpdatedAt.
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
	return v
}

func (m *AgentAuthManager) updateView(sess *agentAuthSession, mutate func(*protocol.AgentAuthSessionView)) protocol.AgentAuthSessionView {
	sess.mu.Lock()
	before := sess.view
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
		len(sess.view.AuthMethods) != len(before.AuthMethods)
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

	// Watch for timeout/cancellation and promptly terminate any running subprocess group or ACP bridge.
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

	// Explicit built-in CLI method selection bypasses ACP probe directly.
	if isExplicitCLIMethod(requestedMethod) {
		m.runCLILogin(sess, requestedMethod)
		return
	}

	// Path 1: Probe ACP native and terminal authentication methods when available.
	acpHandled := m.tryACPAuth(sess, requestedMethod)
	if acpHandled || m.checkInterrupted(sess) {
		return
	}

	// Path 2: Controlled CLI / OAuth device-code login flow (including managed bridge --cli fallback).
	m.runCLILogin(sess, requestedMethod)
}

func isExplicitCLIMethod(methodID string) bool {
	switch strings.ToLower(strings.TrimSpace(methodID)) {
	case "cli_oauth", "cli_device_auth", "cli_api_key", "api_key",
		"codex_device_auth", "codex_oauth", "codex_api_key",
		"claude_oauth", "claude-ai-login", "console-login", "agy_login":
		return true
	default:
		return false
	}
}

func isCodexAPIKeyMethod(methodID string) bool {
	low := strings.ToLower(strings.TrimSpace(methodID))
	return low == "api-key" ||
		low == "api_key" ||
		low == "openai-api-key" ||
		low == "openai_api_key" ||
		low == "codex-api-key" ||
		low == "codex_api_key" ||
		low == "cli_api_key" ||
		strings.Contains(low, "api-key") ||
		strings.Contains(low, "api_key")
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
		v.AuthMethods = nil
		v.AuthorizationURL = ""
		v.UserCode = ""
		v.AcceptsCode = false
		v.ExpiresInSeconds = 0
		v.Message = "已取消登录"
		v.ErrorCode = ""
		v.Error = ""
	})
}

func (m *AgentAuthManager) finishControlledError(sess *agentAuthSession, errCode, fixedMsg string) {
	if fixedMsg == "" {
		fixedMsg = "登录认证失败，请重试"
	}
	m.updateView(sess, func(v *protocol.AgentAuthSessionView) {
		if v.Status.IsTerminal() {
			return
		}
		v.Status = protocol.AgentAuthError
		v.AuthMethods = nil
		v.AuthorizationURL = ""
		v.UserCode = ""
		v.AcceptsCode = false
		v.ExpiresInSeconds = 0
		v.Message = ""
		v.ErrorCode = errCode
		v.Error = fixedMsg
	})
}

// finishAuthenticated requires a confirmed re-probe at the current config revision reporting ready.
// Missing re-probe callback, checked=false, disabled state, needs_login, or error NEVER enter authenticated.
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
			v.AuthMethods = nil
			v.AuthorizationURL = ""
			v.UserCode = ""
			v.AcceptsCode = false
			v.ExpiresInSeconds = 0
			v.Message = "登录成功，Agent 已就绪"
			v.ErrorCode = ""
			v.Error = ""
		})
	case protocol.AgentStateDisabled:
		m.finishControlledError(sess, AuthErrAdapterDisabled, "该 Agent 已被禁用，无法完成登录")
	case protocol.AgentStateNeedsLogin:
		m.finishControlledError(sess, AuthErrReprobeNeedsLogin, "认证流程已结束，但重探校验仍显示未登录，请重试")
	default:
		m.finishControlledError(sess, AuthErrReprobeFailed, "认证流程已结束，但刷新 Agent 状态失败，请重试或手动检查")
	}
}

func (m *AgentAuthManager) tryACPAuth(sess *agentAuthSession, requestedMethod string) bool {
	probeFn := m.cfg.ProbeACPFn
	if probeFn == nil {
		probeFn = m.defaultProbeACP
	}
	handle, err := probeFn(sess.ctx, sess.adapter)
	if err != nil || handle == nil {
		return false
	}
	if !sess.registerACPHandle(handle) {
		m.checkInterrupted(sess)
		return true
	}
	defer func() {
		sess.detachACPHandle()
		_ = handle.Close()
	}()

	rawMethods := handle.Methods()
	if len(rawMethods) == 0 {
		return false
	}
	methods := make([]protocol.AgentAuthMethod, 0, len(rawMethods))
	for _, opt := range rawMethods {
		if sess.adapter == protocol.AdapterCodex && isCodexAPIKeyMethod(opt.ID) {
			opt.Kind = "api_key"
		}
		methods = append(methods, opt)
	}

	var selected protocol.AgentAuthMethod
	if requestedMethod != "" {
		found := false
		for _, opt := range methods {
			if opt.ID == requestedMethod {
				selected = opt
				found = true
				break
			}
		}
		if !found {
			m.finishControlledError(sess, AuthErrInvalidMethod, "不支持所选的认证方式")
			return true
		}
	} else if len(methods) == 1 {
		selected = methods[0]
	} else {
		m.updateView(sess, func(v *protocol.AgentAuthSessionView) {
			v.Status = protocol.AgentAuthMethods
			v.AuthMethods = append([]protocol.AgentAuthMethod(nil), methods...)
			v.Message = "请选择认证方式"
			v.ErrorCode = ""
			v.Error = ""
		})
		select {
		case chosen := <-sess.methodCh:
			for _, opt := range methods {
				if opt.ID == chosen {
					selected = opt
					break
				}
			}
		case <-sess.ctx.Done():
			m.checkInterrupted(sess)
			return true
		}
	}

	if m.checkInterrupted(sess) {
		return true
	}

	// Codex API Key option must NOT be sent to ACP authenticate; route directly to input_required + managed codex CLI.
	if sess.adapter == protocol.AdapterCodex && (selected.Kind == "api_key" || isCodexAPIKeyMethod(selected.ID)) {
		sess.detachACPHandle()
		_ = handle.Close()
		m.runCLILogin(sess, "codex_api_key")
		return true
	}

	// Terminal auth methods advertised by managed bridges (e.g. claude-agent-acp --cli)
	// run the resolved bridge binary with controlled terminal args instead of ACP authenticate.
	if spec, ok := handle.TerminalLaunch(selected.ID); ok {
		sess.detachACPHandle()
		_ = handle.Close()
		if spec.MethodID == "" {
			spec.MethodID = selected.ID
		}
		m.runCLISpec(sess, spec)
		return true
	}

	authErr := handle.Authenticate(
		sess.ctx,
		selected.ID,
		func(parsed ParsedAgentAuthorization) {
			if sess.ctx.Err() != nil {
				return
			}
			validURL, ok := protocol.ValidateAgentAuthURL(sess.adapter, selected.ID, parsed.AuthorizationURL)
			if !ok {
				return
			}
			parsed.AuthorizationURL = validURL
			m.updateView(sess, func(v *protocol.AgentAuthSessionView) {
				if v.Status.IsTerminal() {
					return
				}
				v.Status = protocol.AgentAuthAuthorization
				v.SelectedMethodID = selected.ID
				v.AuthMethods = nil
				v.AuthorizationURL = parsed.AuthorizationURL
				v.UserCode = parsed.UserCode
				v.AcceptsCode = parsed.AcceptsCode
				v.ExpiresInSeconds = parsed.ExpiresInSeconds
				if parsed.UserCode != "" {
					v.Message = "请在浏览器打开链接并输入设备码完成登录"
				} else if parsed.AcceptsCode {
					v.Message = "请在浏览器完成授权并将授权码粘贴回此处"
				} else {
					v.Message = "请在浏览器中打开链接完成授权"
				}
				v.ErrorCode = ""
				v.Error = ""
			})
		},
		func() (string, error) {
			if sess.ctx.Err() != nil {
				return "", sess.ctx.Err()
			}
			m.updateView(sess, func(v *protocol.AgentAuthSessionView) {
				if v.Status.IsTerminal() {
					return
				}
				v.Status = protocol.AgentAuthInputRequired
				v.SelectedMethodID = selected.ID
				v.AuthMethods = nil
				v.Message = "请输入认证凭据完成登录"
				v.ErrorCode = ""
				v.Error = ""
			})
			select {
			case val := <-sess.secretCh:
				return val, nil
			case <-sess.ctx.Done():
				return "", sess.ctx.Err()
			}
		},
	)

	if m.checkInterrupted(sess) {
		return true
	}
	if authErr != nil {
		m.finishControlledError(sess, AuthErrACPFailed, "ACP 认证未完成，请重试")
		return true
	}
	m.finishAuthenticated(sess)
	return true
}

func (m *AgentAuthManager) runCLILogin(sess *agentAuthSession, requestedMethod string) {
	resolveFn := m.cfg.ResolveCLILoginFn
	if resolveFn == nil {
		resolveFn = m.defaultResolveCLILogin
	}
	spec, err := resolveFn(sess.adapter, requestedMethod)
	if err != nil {
		m.finishControlledError(sess, AuthErrCLINotFound, "未在目标机器找到对应的 CLI 或私有桥接程序，请先安装后再登录")
		return
	}
	if spec.MethodID == "" {
		spec.MethodID = requestedMethod
	}
	m.runCLISpec(sess, spec)
}

func (m *AgentAuthManager) runCLISpec(sess *agentAuthSession, spec CLIAuthLaunchSpec) {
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
			v.Message = prompt
			v.ErrorCode = ""
			v.Error = ""
		})
		select {
		case apiKeyInput = <-sess.secretCh:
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
		// Feed API key strictly via stdin and close stdin immediately; never log or store it.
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

	consumeStream := func(r io.Reader) {
		buf := make([]byte, 4096)
		for {
			n, rerr := r.Read(buf)
			if n > 0 {
				if parsed, updated := parser.Push(string(buf[:n])); updated {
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
						v.UserCode = parsed.UserCode
						v.AcceptsCode = parsed.AcceptsCode
						v.ExpiresInSeconds = parsed.ExpiresInSeconds
						if parsed.UserCode != "" {
							v.Message = "请在浏览器打开链接并输入设备码完成登录"
						} else if parsed.AcceptsCode {
							v.Message = "请在浏览器完成授权并将授权码粘贴回此处"
						} else {
							v.Message = "请在浏览器打开链接完成登录"
						}
						v.ErrorCode = ""
						v.Error = ""
					})
				}
			}
			if rerr != nil {
				return
			}
		}
	}

	var ioWG sync.WaitGroup
	ioWG.Add(2)
	go func() {
		defer ioWG.Done()
		consumeStream(stdout)
	}()
	go func() {
		defer ioWG.Done()
		consumeStream(stderr)
	}()

	waitErr := cmd.Wait()
	// Unconditionally terminate any lingering descendants in the managed process tree
	// even on normal exit, release inherited pipes before ioWG.Wait(), and release OS handles.
	tree.Terminate()
	ioWG.Wait()
	sess.clearProcess()

	if m.checkInterrupted(sess) {
		return
	}
	if waitErr != nil {
		var exitErr *exec.ExitError
		if errors.As(waitErr, &exitErr) && exitErr.ExitCode() >= 0 {
			m.finishControlledError(sess, AuthErrProcessFailed, fmt.Sprintf("登录进程未成功完成（退出码 %d），请重试", exitErr.ExitCode()))
			return
		}
		m.finishControlledError(sess, AuthErrProcessFailed, "登录认证未完成，请重试")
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
		if stripClaudeRemoteVars {
			if strings.HasPrefix(kv, "SSH_CONNECTION=") ||
				strings.HasPrefix(kv, "SSH_CLIENT=") ||
				strings.HasPrefix(kv, "SSH_TTY=") ||
				strings.HasPrefix(kv, "NO_BROWSER=") ||
				strings.HasPrefix(kv, "CLAUDE_CODE_REMOTE=") {
				continue
			}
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
	if bin := m.resolveManagedAdapterBin("codex"); bin != "" {
		return bin
	}
	if m.cfg.AgentMgr != nil {
		return m.cfg.AgentMgr.ResolveMainCLIBin(protocol.AdapterCodex)
	}
	return ""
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

func (m *AgentAuthManager) defaultResolveCLILogin(adp protocol.Adapter, methodID string) (CLIAuthLaunchSpec, error) {
	if m.cfg.AgentMgr == nil {
		return CLIAuthLaunchSpec{}, fmt.Errorf("agent manager unavailable for %s", adp)
	}
	switch adp {
	case protocol.AdapterCodex:
		bin := m.resolveCodexCLIBin()
		if bin == "" {
			return CLIAuthLaunchSpec{}, fmt.Errorf("codex cli not found")
		}
		switch strings.ToLower(strings.TrimSpace(methodID)) {
		case "codex_api_key", "cli_api_key", "api_key", "api-key", "openai-api-key", "codex-api-key":
			return CLIAuthLaunchSpec{
				Bin:         bin,
				Args:        []string{"login", "--with-api-key"},
				NeedsAPIKey: true,
				MethodID:    "codex_api_key",
				Message:     "请输入 OpenAI API Key",
			}, nil
		case "codex_oauth", "cli_oauth":
			return CLIAuthLaunchSpec{
				Bin:      bin,
				Args:     []string{"login"},
				MethodID: "codex_oauth",
			}, nil
		default:
			return CLIAuthLaunchSpec{
				Bin:      bin,
				Args:     []string{"login", "--device-auth"},
				MethodID: "codex_device_auth",
			}, nil
		}

	case protocol.AdapterClaude:
		subArgs := []string{"auth", "login", "--claudeai"}
		effectiveMethod := "claude-ai-login"
		if strings.EqualFold(strings.TrimSpace(methodID), "console-login") {
			subArgs = []string{"auth", "login", "--console"}
			effectiveMethod = "console-login"
		}
		if mainBin := m.cfg.AgentMgr.ResolveMainCLIBin(protocol.AdapterClaude); mainBin != "" {
			return CLIAuthLaunchSpec{
				Bin:         mainBin,
				Args:        subArgs,
				AcceptsCode: true,
				MethodID:    effectiveMethod,
			}, nil
		}
		if bridgeBin, _ := m.resolveClaudeBridgeBin(); bridgeBin != "" {
			args := append([]string{"--cli"}, subArgs...)
			return CLIAuthLaunchSpec{
				Bin:         bridgeBin,
				Args:        args,
				AcceptsCode: true,
				MethodID:    effectiveMethod,
			}, nil
		}
		return CLIAuthLaunchSpec{}, fmt.Errorf("claude cli and bridge not found")

	case protocol.AdapterAgy:
		bin := m.cfg.AgentMgr.ResolveMainCLIBin(protocol.AdapterAgy)
		if bin == "" {
			return CLIAuthLaunchSpec{}, fmt.Errorf("agy cli not found")
		}
		return CLIAuthLaunchSpec{
			Bin:         bin,
			Args:        []string{"acp", "--login"},
			AcceptsCode: true,
			MethodID:    "agy_login",
		}, nil

	case protocol.AdapterOpenCode:
		bin := m.cfg.AgentMgr.ResolveMainCLIBin(protocol.AdapterOpenCode)
		if bin == "" {
			return CLIAuthLaunchSpec{}, fmt.Errorf("opencode cli not found")
		}
		return CLIAuthLaunchSpec{
			Bin:         bin,
			Args:        []string{"auth", "login"},
			AcceptsCode: true,
			MethodID:    "opencode_auth_login",
		}, nil

	case protocol.AdapterPi:
		m.cfg.AgentMgr.mu.RLock()
		hubCfg := m.cfg.AgentMgr.hubConfigs[string(protocol.AdapterPi)]
		m.cfg.AgentMgr.mu.RUnlock()
		binPath, _, _, _ := m.cfg.AgentMgr.resolveBridgeBinary(protocol.AdapterPi, hubCfg)
		if binPath == "" {
			return CLIAuthLaunchSpec{}, fmt.Errorf("pi-acp bridge not found")
		}
		extraEnv := sanitizedAgentEnvPairs(hubCfg.Env)
		mainCLI, mainSrc, _ := m.cfg.AgentMgr.resolveMainCLI(protocol.AdapterPi, hubCfg)
		if bk, bv := m.cfg.AgentMgr.adapterBindingEnv(protocol.AdapterPi, hubCfg, mainCLI, mainSrc, binPath, extraEnv); bk != "" {
			extraEnv = append(extraEnv, bk+"="+bv)
		}
		return CLIAuthLaunchSpec{
			Bin:         binPath,
			Args:        []string{"--terminal-login"},
			ExtraEnv:    extraEnv,
			AcceptsCode: true,
			MethodID:    "pi_terminal_login",
		}, nil

	default:
		return CLIAuthLaunchSpec{}, fmt.Errorf("%w: %s", ErrAgentAuthUnsupported, adp)
	}
}

// gatedReader blocks Read until gate is closed, ensuring acp-go-sdk's logger is muted
// via SetLogger(slog.New(slog.DiscardHandler)) before any stdout byte can be consumed.
type gatedReader struct {
	gate <-chan struct{}
	r    io.Reader
}

func (g *gatedReader) Read(p []byte) (int, error) {
	<-g.gate
	return g.r.Read(p)
}

type realACPAuthHandle struct {
	adapter       protocol.Adapter
	cmd           *exec.Cmd
	tree          *managedProcessTree
	stdin         io.WriteCloser
	conn          *acp.ClientSideConnection
	client        *acpAuthClient
	methods       []protocol.AgentAuthMethod
	terminalSpecs map[string]CLIAuthLaunchSpec
	closeMu       sync.Mutex
	closed        bool
	stderrWG      sync.WaitGroup
}

func (h *realACPAuthHandle) Methods() []protocol.AgentAuthMethod {
	return append([]protocol.AgentAuthMethod(nil), h.methods...)
}

func (h *realACPAuthHandle) TerminalLaunch(methodID string) (CLIAuthLaunchSpec, bool) {
	spec, ok := h.terminalSpecs[methodID]
	return spec, ok
}

func (h *realACPAuthHandle) Authenticate(
	ctx context.Context,
	methodID string,
	onAuthorization func(ParsedAgentAuthorization),
	requestInput func() (string, error),
) error {
	h.client.setCallbacks(methodID, onAuthorization, requestInput)
	_, err := h.conn.Authenticate(ctx, acp.AuthenticateRequest{
		MethodId: acp.AuthMethodId(methodID),
	})
	return err
}

func (h *realACPAuthHandle) Close() error {
	h.closeMu.Lock()
	if h.closed {
		h.closeMu.Unlock()
		return nil
	}
	h.closed = true
	h.closeMu.Unlock()

	if h.stdin != nil {
		_ = h.stdin.Close()
	}
	if h.cmd != nil {
		reapCommandBounded(h.cmd, h.tree, 1*time.Second)
	} else if h.tree != nil {
		h.tree.Release()
	}
	h.stderrWG.Wait()
	return nil
}

type acpAuthClient struct {
	adapter protocol.Adapter

	mu              sync.RWMutex
	methodID        string
	onAuthorization func(ParsedAgentAuthorization)
	requestInput    func() (string, error)
}

func (c *acpAuthClient) setCallbacks(
	methodID string,
	onAuth func(ParsedAgentAuthorization),
	reqInput func() (string, error),
) {
	c.mu.Lock()
	c.methodID = methodID
	c.onAuthorization = onAuth
	c.requestInput = reqInput
	c.mu.Unlock()
}

func (c *acpAuthClient) currentMethodID() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.methodID
}

func (c *acpAuthClient) emitAuthorization(parsed ParsedAgentAuthorization) {
	c.mu.RLock()
	fn := c.onAuthorization
	c.mu.RUnlock()
	if fn != nil {
		fn(parsed)
	}
}

func (*acpAuthClient) SessionUpdate(context.Context, acp.SessionNotification) error { return nil }
func (*acpAuthClient) RequestPermission(context.Context, acp.RequestPermissionRequest) (acp.RequestPermissionResponse, error) {
	return acp.RequestPermissionResponse{Outcome: acp.NewRequestPermissionOutcomeCancelled()}, nil
}
func (*acpAuthClient) CompleteElicitation(context.Context, acp.CompleteElicitationNotification) error {
	return nil
}
func (c *acpAuthClient) CreateElicitation(_ context.Context, req acp.CreateElicitationRequest) (acp.CreateElicitationResponse, error) {
	if req.Url != nil {
		validURL, ok := protocol.ValidateAgentAuthURL(c.adapter, c.currentMethodID(), req.Url.Url)
		if !ok {
			return acp.CreateElicitationResponse{
				Decline: &acp.CreateElicitationDecline{Action: "decline"},
			}, nil
		}
		c.emitAuthorization(ParsedAgentAuthorization{AuthorizationURL: validURL})
		return acp.CreateElicitationResponse{
			Accept: &acp.CreateElicitationAccept{Action: "accept"},
		}, nil
	}
	if req.Form != nil {
		c.mu.RLock()
		reqInput := c.requestInput
		c.mu.RUnlock()
		if reqInput == nil || len(req.Form.RequestedSchema.Properties) == 0 {
			return acp.CreateElicitationResponse{
				Decline: &acp.CreateElicitationDecline{Action: "decline"},
			}, nil
		}
		val, err := reqInput()
		if err != nil {
			return acp.CreateElicitationResponse{
				Cancel: &acp.CreateElicitationCancel{Action: "cancel"},
			}, nil
		}
		content := make(map[string]acp.ElicitationContentValue, 1)
		targetKey := pickAuthFormField(req.Form.RequestedSchema)
		if targetKey == "" {
			return acp.CreateElicitationResponse{
				Decline: &acp.CreateElicitationDecline{Action: "decline"},
			}, nil
		}
		content[targetKey] = acp.NewElicitationContentValueString(val)
		return acp.CreateElicitationResponse{
			Accept: &acp.CreateElicitationAccept{
				Action:  "accept",
				Content: content,
			},
		}, nil
	}
	return acp.CreateElicitationResponse{
		Decline: &acp.CreateElicitationDecline{Action: "decline"},
	}, nil
}

func pickAuthFormField(schema acp.ElicitationSchema) string {
	for _, reqKey := range schema.Required {
		if _, ok := schema.Properties[reqKey]; ok {
			return reqKey
		}
	}
	for _, preferred := range []string{"apiKey", "api_key", "key", "token", "code"} {
		if _, ok := schema.Properties[preferred]; ok {
			return preferred
		}
	}
	for k := range schema.Properties {
		return k
	}
	return ""
}

func (*acpAuthClient) ReadTextFile(context.Context, acp.ReadTextFileRequest) (acp.ReadTextFileResponse, error) {
	return acp.ReadTextFileResponse{}, errors.New("not supported")
}
func (*acpAuthClient) WriteTextFile(context.Context, acp.WriteTextFileRequest) (acp.WriteTextFileResponse, error) {
	return acp.WriteTextFileResponse{}, errors.New("not supported")
}
func (*acpAuthClient) CreateTerminal(context.Context, acp.CreateTerminalRequest) (acp.CreateTerminalResponse, error) {
	return acp.CreateTerminalResponse{}, errors.New("not supported")
}
func (*acpAuthClient) KillTerminal(context.Context, acp.KillTerminalRequest) (acp.KillTerminalResponse, error) {
	return acp.KillTerminalResponse{}, errors.New("not supported")
}
func (*acpAuthClient) TerminalOutput(context.Context, acp.TerminalOutputRequest) (acp.TerminalOutputResponse, error) {
	return acp.TerminalOutputResponse{}, errors.New("not supported")
}
func (*acpAuthClient) ReleaseTerminal(context.Context, acp.ReleaseTerminalRequest) (acp.ReleaseTerminalResponse, error) {
	return acp.ReleaseTerminalResponse{}, errors.New("not supported")
}
func (*acpAuthClient) WaitForTerminalExit(context.Context, acp.WaitForTerminalExitRequest) (acp.WaitForTerminalExitResponse, error) {
	return acp.WaitForTerminalExitResponse{}, errors.New("not supported")
}

func (m *AgentAuthManager) defaultProbeACP(ctx context.Context, adp protocol.Adapter) (ACPAuthHandle, error) {
	if m.cfg.AgentMgr == nil {
		return nil, errors.New("agent manager unavailable")
	}
	m.cfg.AgentMgr.mu.RLock()
	hubCfg := m.cfg.AgentMgr.hubConfigs[string(adp)]
	m.cfg.AgentMgr.mu.RUnlock()
	if hubCfg.Enabled != nil && !*hubCfg.Enabled {
		return nil, errors.New("adapter is disabled")
	}
	binPath, args, _, _ := m.cfg.AgentMgr.resolveBridgeBinary(adp, hubCfg)
	if binPath == "" {
		return nil, errors.New("acp bridge binary not found")
	}
	drvArgs := effectiveAdapterArgs(adp, args)

	cmd := exec.Command(binPath, drvArgs...)
	prepareManagedProcessTree(cmd)
	extraEnv := sanitizedAgentEnvPairs(hubCfg.Env)
	mainCLI, mainSrc, _ := m.cfg.AgentMgr.resolveMainCLI(adp, hubCfg)
	if bk, bv := m.cfg.AgentMgr.adapterBindingEnv(adp, hubCfg, mainCLI, mainSrc, binPath, extraEnv); bk != "" {
		extraEnv = append(extraEnv, bk+"="+bv)
	}
	env := buildAuthProcessEnv(m.mergedPATH(), extraEnv, adp == protocol.AdapterClaude)
	cleanedEnv := make([]string, 0, len(env))
	for _, kv := range env {
		if strings.HasPrefix(kv, "TERM=") {
			continue
		}
		cleanedEnv = append(cleanedEnv, kv)
	}
	cmd.Env = cleanedEnv

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		return nil, err
	}
	tree, err := startManagedProcessTree(cmd)
	if err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		_ = stderr.Close()
		return nil, err
	}
	client := &acpAuthClient{adapter: adp}

	gate := make(chan struct{})
	conn := acp.NewClientSideConnection(client, stdin, &gatedReader{gate: gate, r: stdout})
	conn.SetLogger(slog.New(slog.DiscardHandler))
	close(gate)

	h := &realACPAuthHandle{
		adapter:       adp,
		cmd:           cmd,
		tree:          tree,
		stdin:         stdin,
		conn:          conn,
		client:        client,
		terminalSpecs: map[string]CLIAuthLaunchSpec{},
	}

	parser := NewAgentAuthOutputParser(adp, "", false)
	h.stderrWG.Add(1)
	go func() {
		defer h.stderrWG.Done()
		buf := make([]byte, 4096)
		for {
			n, rerr := stderr.Read(buf)
			if n > 0 {
				if parsed, updated := parser.Push(string(buf[:n])); updated {
					client.emitAuthorization(*parsed)
				}
			}
			if rerr != nil {
				return
			}
		}
	}()

	initCtx, cancel := context.WithTimeout(ctx, defaultACPAuthProbeTimeout)
	initResp, err := conn.Initialize(initCtx, acp.InitializeRequest{
		ProtocolVersion: acp.ProtocolVersionNumber,
		ClientCapabilities: acp.ClientCapabilities{
			Auth: acp.AuthCapabilities{Terminal: true},
			Elicitation: &acp.ElicitationCapabilities{
				Form: &acp.ElicitationFormCapabilities{},
				Url:  &acp.ElicitationUrlCapabilities{},
			},
			Fs:       acp.FileSystemCapabilities{},
			Terminal: false,
		},
		ClientInfo: &acp.Implementation{
			Name:    "hebi8-orbit-auth",
			Version: m.cfg.AgentMgr.cfg.RunnerVersion,
		},
	})
	cancel()
	if err != nil {
		_ = h.Close()
		return nil, err
	}

	var methods []protocol.AgentAuthMethod
	for _, am := range initResp.AuthMethods {
		switch {
		case am.Agent != nil:
			id := strings.TrimSpace(string(am.Agent.Id))
			if id == "" || len(id) > 128 {
				continue
			}
			kind := "acp"
			if adp == protocol.AdapterCodex && isCodexAPIKeyMethod(id) {
				kind = "api_key"
			}
			methods = append(methods, protocol.AgentAuthMethod{
				ID:          id,
				Name:        safeAuthMethodLabel(am.Agent.Name, id, 80),
				Description: safeAuthMethodDesc(am.Agent.Description, 160),
				Kind:        kind,
			})

		case am.Terminal != nil:
			id := strings.TrimSpace(string(am.Terminal.Id))
			if id == "" || len(id) > 128 {
				continue
			}
			termSpec, ok := buildControlledTerminalSpec(adp, binPath, args, am.Terminal)
			if !ok {
				continue
			}
			h.terminalSpecs[id] = termSpec
			methods = append(methods, protocol.AgentAuthMethod{
				ID:          id,
				Name:        safeAuthMethodLabel(am.Terminal.Name, id, 80),
				Description: safeAuthMethodDesc(am.Terminal.Description, 160),
				Kind:        "terminal",
			})
		}
	}
	if len(methods) == 0 {
		_ = h.Close()
		return nil, errors.New("acp bridge advertised no usable auth methods")
	}
	h.methods = methods
	return h, nil
}

func buildControlledTerminalSpec(
	adp protocol.Adapter,
	bridgeBin string,
	baseArgs []string,
	tm *acp.AuthMethodTerminalInline,
) (CLIAuthLaunchSpec, bool) {
	if bridgeBin == "" || tm == nil {
		return CLIAuthLaunchSpec{}, false
	}
	methodID := strings.TrimSpace(string(tm.Id))
	cleanArgs := make([]string, 0, len(baseArgs)+len(tm.Args)+4)
	for _, a := range baseArgs {
		if strings.ContainsRune(a, 0) {
			return CLIAuthLaunchSpec{}, false
		}
		cleanArgs = append(cleanArgs, a)
	}
	termArgs := make([]string, 0, len(tm.Args))
	for _, a := range tm.Args {
		if strings.ContainsRune(a, 0) {
			return CLIAuthLaunchSpec{}, false
		}
		termArgs = append(termArgs, a)
	}
	if adp == protocol.AdapterClaude && len(termArgs) == 1 && termArgs[0] == "--cli" {
		termArgs = []string{"--cli", "auth", "login", "--claudeai"}
	}
	if len(termArgs) == 0 {
		return CLIAuthLaunchSpec{}, false
	}
	cleanArgs = append(cleanArgs, termArgs...)

	var extraEnv []string
	for k, v := range tm.Env {
		k = strings.TrimSpace(k)
		if k == "" || strings.ContainsAny(k, "=\x00\r\n") || strings.ContainsRune(v, 0) {
			continue
		}
		extraEnv = append(extraEnv, k+"="+v)
	}
	return CLIAuthLaunchSpec{
		Bin:         bridgeBin,
		Args:        cleanArgs,
		ExtraEnv:    extraEnv,
		AcceptsCode: adp == protocol.AdapterClaude || adp == protocol.AdapterAgy,
		MethodID:    methodID,
	}, true
}

func safeAuthMethodLabel(raw, fallback string, maxRunes int) string {
	s := strings.Join(strings.Fields(StripANSI(raw)), " ")
	if s == "" {
		s = fallback
	}
	runes := []rune(s)
	if len(runes) > maxRunes {
		return string(runes[:maxRunes])
	}
	return s
}

func safeAuthMethodDesc(ptr *string, maxRunes int) string {
	if ptr == nil {
		return ""
	}
	return safeAuthMethodLabel(*ptr, "", maxRunes)
}

// ClearCapCache clears the cached ACP probe capabilities for adp and advances its cache epoch so any
// earlier in-flight probe cannot repopulate stale pre-invalidation state.
func (m *AgentManager) ClearCapCache(adp protocol.Adapter) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.clearAdapterCapCacheLocked(adp)
	m.mu.Unlock()
}

// ClearAllCapCache clears all cached ACP probe results and advances every adapter's cache epoch so the
// next ProbeAllWithRev runs live subprocess checks and ignores stale in-flight probes.
func (m *AgentManager) ClearAllCapCache() {
	if m == nil {
		return
	}
	m.mu.Lock()
	clear(m.capCache)
	if m.cacheEpoch == nil {
		m.cacheEpoch = map[protocol.Adapter]uint64{}
	}
	for _, adp := range protocol.Phase1ImplementedSessionAdapters {
		m.cacheEpoch[adp]++
	}
	for adp := range m.cacheEpoch {
		if !slices.Contains(protocol.Phase1ImplementedSessionAdapters, adp) {
			m.cacheEpoch[adp]++
		}
	}
	m.mu.Unlock()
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
