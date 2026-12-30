package runner

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/url"
	"os/exec"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	acp "github.com/coder/acp-go-sdk"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

var (
	reANSIOSC = regexp.MustCompile(`\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)`)
	reANSICSI = regexp.MustCompile(`\x1b\[[0-?]*[ -/]*[@-~]`)
	reANSIEsc = regexp.MustCompile(`\x1b[@-Z\\-_]`)

	reCandidateURL      = regexp.MustCompile(`https?://[^\s"'<>]+`)
	reDeviceUserCode    = regexp.MustCompile(`\b[A-Z0-9]{4,8}(?:-[A-Z0-9]{4,8})+\b`)
	reStrictUserCode    = regexp.MustCompile(`^[A-Za-z0-9]{3,8}(?:-[A-Za-z0-9]{3,8})+$`)
	reExpiresSeconds    = regexp.MustCompile(`(?i)\bexpires in (\d+)\s*(?:s|sec|secs|seconds?)\b`)
	reExpiresMinutes    = regexp.MustCompile(`(?i)\bexpires in (\d+)\s*(?:m|min|mins|minutes?)\b`)
	reCodePromptHint    = regexp.MustCompile(`(?i)\b(paste (?:the )?(?:authorization )?code|enter (?:the )?authorization code|authorization code here|paste code)\b`)
	reGenericSignInName = regexp.MustCompile(`(?i)^(?:sign\s+in\s+(?:to|with)|log\s*in\s+(?:to|with)|continue\s+with)\s+(.+)$`)
	reGenericAPIKeyName = regexp.MustCompile(`(?i)^(.+?)\s+api\s+key$`)
)

// StripANSI removes terminal VT/ANSI escape sequences and normalizes carriage returns.
func StripANSI(s string) string {
	s = reANSIOSC.ReplaceAllString(s, "")
	s = reANSICSI.ReplaceAllString(s, "")
	s = reANSIEsc.ReplaceAllString(s, "")
	return strings.ReplaceAll(s, "\r", "")
}

// ValidateAuthorizationURL validates raw strictly for adp and optional methodID using the shared protocol validator.
func ValidateAuthorizationURL(adp protocol.Adapter, methodID, raw string) (string, bool) {
	return protocol.ValidateAgentAuthURL(adp, methodID, raw)
}

// ParsedAgentAuthorization holds structured UI-safe authorization metadata extracted from CLI/ACP output.
type ParsedAgentAuthorization struct {
	AuthorizationURL   string
	UserCode           string
	AcceptsCode        bool
	ExpiresInSeconds   int
	Message            string
	FromACPElicitation bool
}

// AgentAuthOutputParser incrementally parses chunked stdout/stderr output from an auth process
// to extract strictly validated OAuth URLs, short device codes, expiration hints, and code-input prompts.
type AgentAuthOutputParser struct {
	adapter            protocol.Adapter
	methodID           string
	defaultAcceptsCode bool
	requireDelimiter   bool

	mu     sync.Mutex
	rawBuf string
	lastFP string
}

// NewAgentAuthOutputParser creates an incremental strict output parser for (adp, methodID).
func NewAgentAuthOutputParser(adp protocol.Adapter, methodID string, defaultAcceptsCode bool) *AgentAuthOutputParser {
	return &AgentAuthOutputParser{
		adapter:            adp,
		methodID:           methodID,
		defaultAcceptsCode: defaultAcceptsCode,
		requireDelimiter:   adp == protocol.AdapterAgy || adp == protocol.AdapterClaude,
	}
}

// Push appends a new output chunk to the bounded raw buffer, then strips ANSI globally
// so escape sequences split across chunks cannot corrupt URLs or device-code word boundaries.
func (p *AgentAuthOutputParser) Push(chunk string) (*ParsedAgentAuthorization, bool) {
	if chunk == "" {
		return nil, false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.rawBuf += chunk
	if len(p.rawBuf) > maxAgentAuthOutputBufferBytes {
		p.rawBuf = p.rawBuf[len(p.rawBuf)-maxAgentAuthOutputBufferBytes:]
	}
	return p.parseLocked(false)
}

// Flush parses any buffered URL at EOF even when no trailing whitespace/newline delimiter arrived.
func (p *AgentAuthOutputParser) Flush() (*ParsedAgentAuthorization, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.rawBuf == "" {
		return nil, false
	}
	return p.parseLocked(true)
}

func (p *AgentAuthOutputParser) parseLocked(flushing bool) (*ParsedAgentAuthorization, bool) {
	clean := StripANSI(p.rawBuf)
	var authURL string
	for _, span := range reCandidateURL.FindAllStringIndex(clean, -1) {
		if p.requireDelimiter && !flushing && span[1] == len(clean) {
			continue
		}
		if valid, ok := protocol.ValidateAgentAuthURL(p.adapter, p.methodID, clean[span[0]:span[1]]); ok {
			authURL = valid
			break
		}
	}
	if authURL == "" {
		return nil, false
	}

	parsed := ParsedAgentAuthorization{
		AuthorizationURL: authURL,
		AcceptsCode:      p.defaultAcceptsCode || reCodePromptHint.MatchString(clean),
	}
	if u, err := url.Parse(authURL); err == nil {
		if uc := strings.TrimSpace(u.Query().Get("user_code")); uc != "" && reStrictUserCode.MatchString(uc) {
			parsed.UserCode = strings.ToUpper(uc)
		}
	}
	if parsed.UserCode == "" && !parsed.AcceptsCode {
		nonURLBuf := reCandidateURL.ReplaceAllString(clean, " ")
		for _, span := range reDeviceUserCode.FindAllStringIndex(nonURLBuf, -1) {
			if !flushing && span[1] == len(nonURLBuf) {
				continue
			}
			parsed.UserCode = nonURLBuf[span[0]:span[1]]
			break
		}
	}
	parsed.ExpiresInSeconds = extractExpiresInFromText(clean)

	fpBytes, _ := json.Marshal(parsed)
	fp := string(fpBytes)
	if fp == p.lastFP {
		return nil, false
	}
	p.lastFP = fp
	return &parsed, true
}

func formatAuthAuthorizationMessage(parsed ParsedAgentAuthorization) string {
	if parsed.UserCode != "" {
		return "请在浏览器打开链接并输入设备码完成登录"
	}
	if parsed.AcceptsCode {
		return "请在浏览器完成授权并将授权码粘贴回此处"
	}
	if parsed.Message != "" {
		return parsed.Message
	}
	return "请在浏览器打开链接完成登录"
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

func isCodexAPIKeyMethod(methodID string) bool {
	low := strings.ToLower(strings.TrimSpace(methodID))
	return low == "api-key" || low == "api_key" || low == "openai-api-key" || low == "openai_api_key" ||
		low == "codex-api-key" || low == "codex_api_key" || low == "cli_api_key" ||
		strings.Contains(low, "api-key") || strings.Contains(low, "api_key")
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

// ACPAuthHandle abstracts a live ACP bridge process probed for native or terminal authentication,
// allowing unit tests to inject deterministic ACP auth methods and elicitation flows.
type ACPAuthHandle interface {
	Methods() []protocol.AgentAuthMethod
	TerminalLaunch(methodID string) (CLIAuthLaunchSpec, bool)
	UsesAPIKeyMeta(methodID string) bool
	Authenticate(
		ctx context.Context,
		methodID string,
		onAuthorization func(ParsedAgentAuthorization),
		requestForm func(form *protocol.AgentAuthForm, message string) (map[string]string, error),
	) error
	Close() error
}

func isAgyWebLoginMethodID(methodID string) bool {
	switch strings.ToLower(strings.TrimSpace(methodID)) {
	case "terminal-login", "oauth-personal", "agy_login":
		return true
	}
	return false
}

func isCodexDeviceMethodID(methodID string) bool {
	switch strings.ToLower(strings.TrimSpace(methodID)) {
	case "chat-gpt-device-code", "chat-gpt", "chatgpt", "codex_device_auth":
		return true
	}
	return false
}

func localizeGenericAuthMethodName(name string) string {
	trimmed := strings.TrimSpace(name)
	if m := reGenericSignInName.FindStringSubmatch(trimmed); len(m) == 2 && strings.TrimSpace(m[1]) != "" {
		return strings.TrimSpace(m[1]) + " 账号登录"
	}
	if m := reGenericAPIKeyName.FindStringSubmatch(trimmed); len(m) == 2 && strings.TrimSpace(m[1]) != "" {
		return strings.TrimSpace(m[1]) + " API Key"
	}
	return trimmed
}

func localizeACPAuthMethod(adp protocol.Adapter, opt protocol.AgentAuthMethod) protocol.AgentAuthMethod {
	low := strings.ToLower(strings.TrimSpace(opt.ID))
	switch adp {
	case protocol.AdapterAgy:
		if isAgyWebLoginMethodID(low) {
			opt.Kind, opt.Name, opt.Description = "terminal", "Google 账号登录", "打开 Google 授权页，完成后粘贴授权码或回调链接"
			return opt
		}
		if low == "gemini-api-key" {
			opt.Kind, opt.Name, opt.Description = "api_key", "Gemini API Key", "直接输入 Gemini API Key 完成认证"
			return opt
		}
	case protocol.AdapterCodex:
		if isCodexDeviceMethodID(low) {
			opt.Kind, opt.Name, opt.Description = "device_code", "ChatGPT 账号登录（设备码）", "获取一次性设备码，在浏览器或手机上完成授权"
			return opt
		}
		if opt.Kind == "api_key" || isCodexAPIKeyMethod(low) {
			opt.Kind, opt.Name, opt.Description = "api_key", "OpenAI API Key", "直接输入 OpenAI API Key 完成认证"
			return opt
		}
	case protocol.AdapterClaude:
		if low == "claude-ai-login" {
			opt.Name, opt.Description = "Claude 订阅账号（Pro / Max / Team）", "打开浏览器完成授权并粘贴授权码（也可在下方环境变量配置 ANTHROPIC_API_KEY）"
			return opt
		}
		if low == "console-login" {
			opt.Name, opt.Description = "Anthropic Console 账号", "使用 Anthropic Console 账号授权登录（也可在下方环境变量配置 ANTHROPIC_API_KEY）"
			return opt
		}
	}
	opt.Name = localizeGenericAuthMethodName(opt.Name)
	return opt
}

func normalizeACPAuthMethods(adp protocol.Adapter, rawMethods []protocol.AgentAuthMethod, handle ACPAuthHandle) []protocol.AgentAuthMethod {
	hasAgyTerminal := adp == protocol.AdapterAgy && slices.ContainsFunc(rawMethods, func(o protocol.AgentAuthMethod) bool {
		return strings.EqualFold(strings.TrimSpace(o.ID), "terminal-login")
	})
	hasCodexDevice := adp == protocol.AdapterCodex && slices.ContainsFunc(rawMethods, func(o protocol.AgentAuthMethod) bool {
		return strings.EqualFold(strings.TrimSpace(o.ID), "chat-gpt-device-code")
	})
	var primary, rest []protocol.AgentAuthMethod
	addedCodexChatGPT := false
	for _, opt := range rawMethods {
		low := strings.ToLower(strings.TrimSpace(opt.ID))
		if (adp == protocol.AdapterCodex && isCodexAPIKeyMethod(opt.ID)) || (handle != nil && handle.UsesAPIKeyMeta(opt.ID)) {
			opt.Kind = "api_key"
		}
		switch adp {
		case protocol.AdapterAgy:
			if low == "agent-platform" || (low == "oauth-personal" && hasAgyTerminal) {
				continue
			}
		case protocol.AdapterCodex:
			if low == "chat-gpt" || low == "chatgpt" || low == "chat-gpt-device-code" {
				if (low != "chat-gpt-device-code" && hasCodexDevice) || addedCodexChatGPT {
					continue
				}
				addedCodexChatGPT = true
			}
		case protocol.AdapterPi, protocol.AdapterOpenCode:
			if low == "pi-terminal-login" || strings.EqualFold(strings.TrimSpace(opt.Kind), "terminal") {
				continue
			}
		}
		opt = localizeACPAuthMethod(adp, opt)
		if (adp == protocol.AdapterAgy && isAgyWebLoginMethodID(low)) || (adp == protocol.AdapterCodex && isCodexDeviceMethodID(low)) {
			primary = append(primary, opt)
		} else {
			rest = append(rest, opt)
		}
	}
	return append(primary, rest...)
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

	methods := normalizeACPAuthMethods(sess.adapter, handle.Methods(), handle)
	if len(methods) == 0 {
		return false
	}

	var selected protocol.AgentAuthMethod
	if requestedMethod != "" {
		found := false
		for _, opt := range methods {
			if opt.ID == requestedMethod {
				selected, found = opt, true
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
			v.Message, v.ErrorCode, v.Error = "请选择认证方式", "", ""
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

	// Antigravity Google login always routes through the web-completable terminal/CLI auth-code flow.
	if sess.adapter == protocol.AdapterAgy && isAgyWebLoginMethodID(selected.ID) {
		for _, tid := range []string{selected.ID, "terminal-login"} {
			if spec, ok := handle.TerminalLaunch(tid); ok {
				sess.detachACPHandle()
				_ = handle.Close()
				if spec.MethodID == "" {
					spec.MethodID = tid
				}
				m.runCLISpec(sess, spec)
				return true
			}
		}
		sess.detachACPHandle()
		_ = handle.Close()
		m.runCLILogin(sess, "agy_login")
		return true
	}
	// Codex ChatGPT login routes through managed `codex login --device-auth`, bypassing black-box ACP auth.
	if sess.adapter == protocol.AdapterCodex && isCodexDeviceMethodID(selected.ID) {
		sess.detachACPHandle()
		_ = handle.Close()
		m.runCLILogin(sess, "codex_device_auth")
		return true
	}
	// Legacy env-only Codex API Key options (without ACP _meta["api-key"]) route to managed `codex login --with-api-key`.
	if sess.adapter == protocol.AdapterCodex && !handle.UsesAPIKeyMeta(selected.ID) &&
		(selected.Kind == "api_key" || isCodexAPIKeyMethod(selected.ID)) {
		sess.detachACPHandle()
		_ = handle.Close()
		m.runCLILogin(sess, "codex_api_key")
		return true
	}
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
			var validURL string
			var ok bool
			if parsed.FromACPElicitation && (sess.adapter == protocol.AdapterPi || sess.adapter == protocol.AdapterOpenCode) {
				validURL, ok = protocol.ValidateACPAuthElicitationURL(parsed.AuthorizationURL)
			} else {
				validURL, ok = protocol.ValidateAgentAuthURL(sess.adapter, selected.ID, parsed.AuthorizationURL)
			}
			if !ok {
				return
			}
			parsed.AuthorizationURL = validURL
			m.updateView(sess, func(v *protocol.AgentAuthSessionView) {
				if v.Status.IsTerminal() {
					return
				}
				if v.Form == nil {
					v.Status = protocol.AgentAuthAuthorization
				}
				v.SelectedMethodID, v.AuthMethods, v.AuthorizationURL = selected.ID, nil, parsed.AuthorizationURL
				if parsed.UserCode != "" {
					v.UserCode = parsed.UserCode
				}
				v.AcceptsCode = parsed.AcceptsCode
				if parsed.ExpiresInSeconds > 0 {
					v.ExpiresInSeconds = parsed.ExpiresInSeconds
				}
				v.Message = formatAuthAuthorizationMessage(parsed)
				v.ErrorCode, v.Error = "", ""
			})
		},
		func(form *protocol.AgentAuthForm, message string) (map[string]string, error) {
			if sess.ctx.Err() != nil {
				return nil, sess.ctx.Err()
			}
			effForm := cloneAuthForm(form)
			if effForm == nil || len(effForm.Fields) == 0 {
				effForm = buildAPIKeyForm("", message, "API Key")
			}
			m.updateView(sess, func(v *protocol.AgentAuthSessionView) {
				if v.Status.IsTerminal() {
					return
				}
				// Preserve already-emitted AuthorizationURL & UserCode for simultaneous OAuth + Form elicitation.
				v.Status = protocol.AgentAuthInputRequired
				v.SelectedMethodID, v.AuthMethods, v.Form = selected.ID, nil, effForm
				if msg := strings.TrimSpace(message); msg != "" {
					v.Message = msg
				} else if v.AuthorizationURL != "" {
					v.Message = "请在浏览器完成授权，并在下方填写认证表单"
				} else {
					v.Message = "请输入认证凭据完成登录"
				}
				v.ErrorCode, v.Error = "", ""
			})
			select {
			case vals := <-sess.formCh:
				return vals, nil
			case <-sess.ctx.Done():
				return nil, sess.ctx.Err()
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

type gatedReader struct {
	gate <-chan struct{}
	r    io.Reader
}

func (g *gatedReader) Read(p []byte) (int, error) {
	<-g.gate
	return g.r.Read(p)
}

type acpAPIKeyMethodInfo struct {
	Name        string
	Description string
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
	apiKeyMethods map[string]acpAPIKeyMethodInfo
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
func (h *realACPAuthHandle) UsesAPIKeyMeta(methodID string) bool {
	_, ok := h.apiKeyMethods[methodID]
	return ok
}

func (h *realACPAuthHandle) Authenticate(
	ctx context.Context,
	methodID string,
	onAuthorization func(ParsedAgentAuthorization),
	requestForm func(form *protocol.AgentAuthForm, message string) (map[string]string, error),
) error {
	h.client.setCallbacks(methodID, onAuthorization, requestForm)

	if info, isAPIKeyMeta := h.apiKeyMethods[methodID]; isAPIKeyMeta {
		if requestForm == nil {
			return errors.New("api key input callback unavailable")
		}
		vals, err := requestForm(buildAPIKeyForm(info.Name, info.Description, info.Name), info.Description)
		if err != nil {
			return err
		}
		secret := firstSubmittedValue(vals, "apiKey")
		if secret == "" {
			return errors.New("empty api key")
		}
		meta, err := buildAPIKeyAuthMeta(secret)
		if err != nil {
			return err
		}
		_, err = h.conn.Authenticate(ctx, acp.AuthenticateRequest{MethodId: acp.AuthMethodId(methodID), Meta: meta})
		return err
	}
	_, err := h.conn.Authenticate(ctx, acp.AuthenticateRequest{MethodId: acp.AuthMethodId(methodID)})
	return err
}

func buildAPIKeyAuthMeta(secret string) (acp.Meta, error) {
	return acp.NewMeta(map[string]any{
		"apiKey":  secret,
		"api-key": map[string]any{"apiKey": secret},
	})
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
	requestForm     func(form *protocol.AgentAuthForm, message string) (map[string]string, error)
}

func (c *acpAuthClient) setCallbacks(
	methodID string,
	onAuth func(ParsedAgentAuthorization),
	reqForm func(form *protocol.AgentAuthForm, message string) (map[string]string, error),
) {
	c.mu.Lock()
	c.methodID, c.onAuthorization, c.requestForm = methodID, onAuth, reqForm
	c.mu.Unlock()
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
		validURL, ok := protocol.ValidateACPAuthElicitationURL(req.Url.Url)
		if !ok {
			return acp.CreateElicitationResponse{Decline: &acp.CreateElicitationDecline{Action: "decline"}}, nil
		}
		c.emitAuthorization(ParsedAgentAuthorization{
			AuthorizationURL:   validURL,
			UserCode:           extractUserCodeFromURLElicitation(validURL, req.Url.Meta, req.Url.Message),
			ExpiresInSeconds:   extractExpiresInFromText(req.Url.Message),
			Message:            safeAuthMethodLabel(req.Url.Message, "", 200),
			FromACPElicitation: true,
		})
		return acp.CreateElicitationResponse{Accept: &acp.CreateElicitationAccept{Action: "accept"}}, nil
	}
	if req.Form != nil {
		c.mu.RLock()
		reqForm := c.requestForm
		c.mu.RUnlock()
		authForm, ok := buildAgentAuthFormFromSchema(req.Form)
		if !ok || reqForm == nil {
			return acp.CreateElicitationResponse{Decline: &acp.CreateElicitationDecline{Action: "decline"}}, nil
		}
		vals, err := reqForm(authForm, safeAuthMethodLabel(req.Form.Message, "", 240))
		if err != nil {
			return acp.CreateElicitationResponse{Cancel: &acp.CreateElicitationCancel{Action: "cancel"}}, nil
		}
		content := make(map[string]acp.ElicitationContentValue, len(authForm.Fields))
		for _, field := range authForm.Fields {
			if _, existsInSchema := req.Form.RequestedSchema.Properties[field.ID]; !existsInSchema {
				continue
			}
			val, provided := vals[field.ID]
			if !provided || (val == "" && field.Required) {
				continue
			}
			content[field.ID] = acp.NewElicitationContentValueString(val)
		}
		if len(content) == 0 {
			return acp.CreateElicitationResponse{Decline: &acp.CreateElicitationDecline{Action: "decline"}}, nil
		}
		return acp.CreateElicitationResponse{Accept: &acp.CreateElicitationAccept{Action: "accept", Content: content}}, nil
	}
	return acp.CreateElicitationResponse{Decline: &acp.CreateElicitationDecline{Action: "decline"}}, nil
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

func extractUserCodeFromURLElicitation(rawURL string, meta acp.Meta, message string) string {
	if u, err := url.Parse(rawURL); err == nil {
		if uc := strings.TrimSpace(u.Query().Get("user_code")); uc != "" && reStrictUserCode.MatchString(uc) {
			return strings.ToUpper(uc)
		}
	}
	if uc := findUserCodeInMeta(meta); uc != "" {
		return uc
	}
	if msg := StripANSI(message); msg != "" {
		if m := reDeviceUserCode.FindString(reCandidateURL.ReplaceAllString(msg, " ")); m != "" {
			return strings.ToUpper(m)
		}
	}
	return ""
}

func findUserCodeInMeta(meta acp.Meta) string {
	if len(meta) == 0 {
		return ""
	}
	keys := make([]string, 0, len(meta))
	for k := range meta {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		var val any
		if json.Unmarshal(meta[k], &val) != nil {
			continue
		}
		if uc := findUserCodeInAny(k, val, 0); uc != "" {
			return uc
		}
	}
	return ""
}

func findUserCodeInAny(key string, val any, depth int) string {
	if depth > 4 || val == nil {
		return ""
	}
	switch v := val.(type) {
	case string:
		lk := strings.ToLower(strings.TrimSpace(key))
		if lk == "usercode" || lk == "user_code" || lk == "devicecode" || lk == "device_code" {
			if t := strings.TrimSpace(v); reStrictUserCode.MatchString(t) {
				return strings.ToUpper(t)
			}
		}
	case map[string]any:
		keys := make([]string, 0, len(v))
		for k := range v {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if uc := findUserCodeInAny(k, v[k], depth+1); uc != "" {
				return uc
			}
		}
	}
	return ""
}

func extractExpiresInFromText(text string) int {
	clean := StripANSI(text)
	if m := reExpiresSeconds.FindStringSubmatch(clean); len(m) == 2 {
		if n, err := strconv.Atoi(m[1]); err == nil && n > 0 {
			return n
		}
	}
	if m := reExpiresMinutes.FindStringSubmatch(clean); len(m) == 2 {
		if n, err := strconv.Atoi(m[1]); err == nil && n > 0 {
			return n * 60
		}
	}
	return 0
}

func buildAgentAuthFormFromSchema(form *acp.CreateElicitationForm) (*protocol.AgentAuthForm, bool) {
	if form == nil || len(form.RequestedSchema.Properties) == 0 {
		return nil, false
	}
	schema := form.RequestedSchema
	// Pi ACP places sensitivity hints at form-level `_meta.pi.auth.secret` (field name e.g. "value").
	formSecret := hasSecretMetaFlag(form.Meta) || hasSecretMetaFlag(schema.Meta)
	reqSet := make(map[string]bool, len(schema.Required))
	for _, k := range schema.Required {
		reqSet[k] = true
	}

	orderedKeys := resolveElicitationFieldOrder(schema, nil)
	fields := make([]protocol.AgentAuthFormField, 0, min(len(orderedKeys), maxAgentAuthFormFields))
	for _, key := range orderedKeys {
		if len(fields) >= maxAgentAuthFormFields {
			break
		}
		cleanKey := strings.TrimSpace(key)
		if cleanKey == "" || len(cleanKey) > 128 || strings.ContainsAny(cleanKey, "\r\n\x00") {
			continue
		}
		prop, ok := schema.Properties[key]
		if !ok || prop.String == nil {
			continue
		}
		sp := prop.String
		label := safeAuthMethodDesc(sp.Title, 80)
		if label == "" {
			label = safeAuthMethodLabel(cleanKey, cleanKey, 80)
		}
		field := protocol.AgentAuthFormField{
			ID:          cleanKey,
			Label:       label,
			Description: safeAuthMethodDesc(sp.Description, 200),
			Required:    reqSet[key],
		}
		if len(sp.OneOf) > 0 {
			field.Type = protocol.AgentAuthFieldSelect
			for _, o := range sp.OneOf {
				if len(field.Options) >= maxAgentAuthFormOptions {
					break
				}
				if val := strings.TrimSpace(o.Const); val != "" && len(val) <= 128 {
					field.Options = append(field.Options, protocol.AgentAuthSelectOption{
						Value: val, Label: safeAuthMethodLabel(o.Title, val, 80),
					})
				}
			}
		} else if len(sp.Enum) > 0 {
			field.Type = protocol.AgentAuthFieldSelect
			for _, rawOpt := range sp.Enum {
				if len(field.Options) >= maxAgentAuthFormOptions {
					break
				}
				if val := strings.TrimSpace(rawOpt); val != "" && len(val) <= 128 {
					field.Options = append(field.Options, protocol.AgentAuthSelectOption{
						Value: val, Label: safeAuthMethodLabel(val, val, 80),
					})
				}
			}
		} else if formSecret || isSecretAuthFormField(cleanKey, label, sp) {
			field.Type = protocol.AgentAuthFieldSecret
		} else {
			field.Type = protocol.AgentAuthFieldText
		}
		if field.Type != protocol.AgentAuthFieldSecret && sp.Default != nil {
			field.DefaultValue = safeAuthMethodLabel(*sp.Default, "", 256)
		}
		fields = append(fields, field)
	}
	if len(fields) == 0 {
		return nil, false
	}
	desc := safeAuthMethodDesc(schema.Description, 240)
	if desc == "" {
		desc = safeAuthMethodLabel(form.Message, "", 240)
	}
	return &protocol.AgentAuthForm{Title: safeAuthMethodDesc(schema.Title, 80), Description: desc, Fields: fields}, true
}

func isSecretAuthFormField(key, label string, sp *acp.ElicitationPropertySchemaString) bool {
	if sp == nil {
		return false
	}
	if sp.Format != nil && strings.EqualFold(strings.TrimSpace(string(*sp.Format)), "password") {
		return true
	}
	if hasSecretMetaFlag(sp.Meta) {
		return true
	}
	combined := strings.ToLower(key + " " + label)
	for _, kw := range []string{"password", "passwd", "secret", "token", "apikey", "api_key", "api-key", "key", "credential", "code"} {
		if strings.Contains(combined, kw) {
			return true
		}
	}
	return false
}

func hasSecretMetaFlag(meta acp.Meta) bool {
	if len(meta) == 0 {
		return false
	}
	for k, raw := range meta {
		var val any
		if json.Unmarshal(raw, &val) == nil && hasSecretMetaValue(k, val, 0) {
			return true
		}
	}
	return false
}

func hasSecretMetaValue(key string, val any, depth int) bool {
	if depth > 4 || val == nil {
		return false
	}
	lk := strings.ToLower(strings.TrimSpace(key))
	switch v := val.(type) {
	case bool:
		return v && (lk == "secret" || lk == "sensitive" || lk == "password")
	case string:
		if lk == "format" || lk == "inputtype" || lk == "input_type" || lk == "type" {
			ls := strings.ToLower(strings.TrimSpace(v))
			return ls == "password" || ls == "secret"
		}
	case map[string]any:
		for nk, nv := range v {
			if hasSecretMetaValue(nk, nv, depth+1) {
				return true
			}
		}
	}
	return false
}

func isACPAPIKeyMetaMethod(am *acp.AuthMethodAgent) bool {
	if am == nil {
		return false
	}
	id := strings.ToLower(strings.TrimSpace(string(am.Id)))
	if id == "api-key" || strings.HasPrefix(id, "api-key:") || id == "gemini-api-key" ||
		(strings.HasSuffix(id, "-api-key") && id != "openai-api-key" && id != "codex-api-key") {
		return true
	}
	if am.Meta != nil {
		if _, ok := am.Meta["api-key"]; ok {
			return true
		}
	}
	return false
}

func supportsControlledTerminalAuth(adp protocol.Adapter) bool {
	return adp == protocol.AdapterClaude || adp == protocol.AdapterAgy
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

	cmd := exec.Command(binPath, effectiveAdapterArgs(adp, args)...)
	prepareManagedProcessTree(cmd)
	extraEnv := sanitizedAgentEnvPairs(hubCfg.Env)
	mainCLI, mainSrc, _ := m.cfg.AgentMgr.resolveMainCLI(adp, hubCfg)
	if bk, bv := m.cfg.AgentMgr.adapterBindingEnv(adp, hubCfg, mainCLI, mainSrc, binPath, extraEnv); bk != "" {
		extraEnv = append(extraEnv, bk+"="+bv)
	}
	if adp == protocol.AdapterCodex {
		extraEnv = setEnvVar(extraEnv, "NO_BROWSER", "1")
	}
	env := buildAuthProcessEnv(m.mergedPATH(), extraEnv, adp == protocol.AdapterClaude)
	cleanedEnv := make([]string, 0, len(env))
	for _, kv := range env {
		if !strings.HasPrefix(kv, "TERM=") {
			cleanedEnv = append(cleanedEnv, kv)
		}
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
		adapter: adp, cmd: cmd, tree: tree, stdin: stdin, conn: conn, client: client,
		terminalSpecs: map[string]CLIAuthLaunchSpec{},
		apiKeyMethods: map[string]acpAPIKeyMethodInfo{},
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
				if parsed, updated := parser.Flush(); updated {
					client.emitAuthorization(*parsed)
				}
				return
			}
		}
	}()

	initCtx, cancel := context.WithTimeout(ctx, defaultACPAuthProbeTimeout)
	initResp, err := conn.Initialize(initCtx, acp.InitializeRequest{
		ProtocolVersion: acp.ProtocolVersionNumber,
		ClientCapabilities: acp.ClientCapabilities{
			Auth: acp.AuthCapabilities{Terminal: supportsControlledTerminalAuth(adp)},
			Elicitation: &acp.ElicitationCapabilities{
				Form: &acp.ElicitationFormCapabilities{},
				Url:  &acp.ElicitationUrlCapabilities{},
			},
			Fs: acp.FileSystemCapabilities{}, Terminal: false,
		},
		ClientInfo: &acp.Implementation{Name: "hebi8-orbit-auth", Version: m.cfg.AgentMgr.cfg.RunnerVersion},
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
			name, desc, kind := safeAuthMethodLabel(am.Agent.Name, id, 80), safeAuthMethodDesc(am.Agent.Description, 160), "acp"
			usesMeta := isACPAPIKeyMetaMethod(am.Agent)
			if usesMeta || (adp == protocol.AdapterCodex && isCodexAPIKeyMethod(id)) {
				kind = "api_key"
			}
			opt := localizeACPAuthMethod(adp, protocol.AgentAuthMethod{ID: id, Name: name, Description: desc, Kind: kind})
			if usesMeta {
				h.apiKeyMethods[id] = acpAPIKeyMethodInfo{Name: opt.Name, Description: opt.Description}
			}
			methods = append(methods, opt)

		case am.Terminal != nil:
			if !supportsControlledTerminalAuth(adp) {
				continue
			}
			id := strings.TrimSpace(string(am.Terminal.Id))
			if id == "" || len(id) > 128 {
				continue
			}
			termSpec, ok := buildControlledTerminalSpec(adp, binPath, args, extraEnv, am.Terminal)
			if !ok {
				continue
			}
			h.terminalSpecs[id] = termSpec
			methods = append(methods, protocol.AgentAuthMethod{
				ID: id, Name: safeAuthMethodLabel(am.Terminal.Name, id, 80),
				Description: safeAuthMethodDesc(am.Terminal.Description, 160), Kind: "terminal",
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
	baseEnv []string,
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
	if adp == protocol.AdapterAgy {
		if !slices.Contains(cleanArgs, "acp") && !slices.Contains(termArgs, "acp") {
			cleanArgs = append(cleanArgs, "acp")
		}
		cleanArgs = append(cleanArgs, termArgs...)
		if !slices.Contains(cleanArgs, "--disable-telemetry") {
			cleanArgs = append(cleanArgs, "--disable-telemetry")
		}
	} else {
		cleanArgs = append(cleanArgs, termArgs...)
	}

	extraEnv := append([]string(nil), baseEnv...)
	for k, v := range tm.Env {
		k = strings.TrimSpace(k)
		if k == "" || strings.ContainsAny(k, "=\x00\r\n") || strings.ContainsRune(v, 0) {
			continue
		}
		extraEnv = setEnvVar(extraEnv, k, v)
	}
	if adp == protocol.AdapterAgy {
		extraEnv = setEnvVar(extraEnv, "AGY_CLI_DISABLE_AUTO_UPDATE", "true")
	}
	return CLIAuthLaunchSpec{
		Bin: bridgeBin, Args: cleanArgs, ExtraEnv: extraEnv,
		AcceptsCode: adp == protocol.AdapterClaude || adp == protocol.AdapterAgy, MethodID: methodID,
	}, true
}
