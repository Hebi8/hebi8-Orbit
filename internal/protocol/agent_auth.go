package protocol

import (
	"net/url"
	"slices"
	"strconv"
	"strings"
)

// AgentAuthStatus represents the lifecycle state of a built-in interactive Agent login session.
type AgentAuthStatus string

const (
	AgentAuthStarting      AgentAuthStatus = "starting"
	AgentAuthMethods       AgentAuthStatus = "auth_methods"
	AgentAuthAuthorization AgentAuthStatus = "authorization"
	AgentAuthInputRequired AgentAuthStatus = "input_required"
	AgentAuthAuthenticated AgentAuthStatus = "authenticated"
	AgentAuthCancelled     AgentAuthStatus = "cancelled"
	AgentAuthError         AgentAuthStatus = "error"
)

var AllAgentAuthStatuses = []AgentAuthStatus{
	AgentAuthStarting,
	AgentAuthMethods,
	AgentAuthAuthorization,
	AgentAuthInputRequired,
	AgentAuthAuthenticated,
	AgentAuthCancelled,
	AgentAuthError,
}

func (v AgentAuthStatus) IsValid() bool { return slices.Contains(AllAgentAuthStatuses, v) }

// IsTerminal reports whether the authentication session has reached a final state.
func (v AgentAuthStatus) IsTerminal() bool {
	return v == AgentAuthAuthenticated || v == AgentAuthCancelled || v == AgentAuthError
}

// AgentAuthMethod describes one selectable authentication method advertised by an adapter.
type AgentAuthMethod struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Kind        string `json:"kind,omitempty"` // acp | terminal | oauth | device_code | api_key
}

// AgentAuthSessionView is the UI-safe, credential-free snapshot of an Agent authentication session.
// Sensitive inputs (API keys, OAuth tokens, authorization codes, cookies) and raw subprocess output
// are never placed in this view.
type AgentAuthSessionView struct {
	SessionID        string            `json:"sessionId"`
	MachineID        string            `json:"machineId"`
	Adapter          Adapter           `json:"adapter"`
	Status           AgentAuthStatus   `json:"status"`
	Version          int64             `json:"version"`
	SelectedMethodID string            `json:"selectedMethodId,omitempty"`
	AuthMethods      []AgentAuthMethod `json:"authMethods,omitempty"`
	AuthorizationURL string            `json:"authorizationUrl,omitempty"`
	UserCode         string            `json:"userCode,omitempty"`
	AcceptsCode      bool              `json:"acceptsCode,omitempty"`
	ExpiresInSeconds int               `json:"expiresInSeconds,omitempty"`
	Message          string            `json:"message,omitempty"`
	ErrorCode        string            `json:"errorCode,omitempty"`
	Error            string            `json:"error,omitempty"`
	UpdatedAt        int64             `json:"updatedAt"`
}

// StartAgentAuthRequest initiates a built-in interactive login flow for an adapter on a machine.
type StartAgentAuthRequest struct {
	MethodID string `json:"methodId,omitempty"`
}

// SubmitAgentAuthInputRequest delivers user input (method selection, authorization code, or API key)
// to an active Agent login session. Sensitive fields must never be logged or echoed in events.
type SubmitAgentAuthInputRequest struct {
	MethodID string `json:"methodId,omitempty"`
	Code     string `json:"code,omitempty"`
	APIKey   string `json:"apiKey,omitempty"`
}

// AgentAuthSessionResponse wraps the current UI-safe state of an Agent login session.
type AgentAuthSessionResponse struct {
	Session AgentAuthSessionView `json:"session"`
}

// Runner RPC operation names for built-in Agent authentication.
const (
	RunnerRPCAgentAuthStart  = "agent_auth_start"
	RunnerRPCAgentAuthInput  = "agent_auth_input"
	RunnerRPCAgentAuthCancel = "agent_auth_cancel"
	RunnerRPCAgentAuthStatus = "agent_auth_status"
)

// RunnerAgentAuthUpdateFrame pushes asynchronous, sanitized Agent auth session progress from Runner to Hub.
type RunnerAgentAuthUpdateFrame struct {
	Type      RunnerWSMessageType  `json:"type"`
	MachineID string               `json:"machineId"`
	Session   AgentAuthSessionView `json:"session"`
}

const maxAgentAuthURLLength = 2048

// Allowed query parameter allowlists per provider OAuth flow (strict allowlist; unknown keys rejected).
var (
	claudeOAuthAllowedQueryKeys = map[string]bool{
		"code":                  true, // ONLY exact literal value "true" is permitted (validated below)
		"client_id":             true,
		"response_type":         true,
		"redirect_uri":          true,
		"scope":                 true,
		"code_challenge":        true,
		"code_challenge_method": true,
		"state":                 true,
		"user_code":             true,
		"prompt":                true,
		"org_uuid":              true,
		"organization":          true,
	}
	codexDeviceAllowedQueryKeys = map[string]bool{
		"user_code": true,
	}
	codexOAuthAllowedQueryKeys = map[string]bool{
		"client_id":                  true,
		"response_type":              true,
		"redirect_uri":               true,
		"scope":                      true,
		"code_challenge":             true,
		"code_challenge_method":      true,
		"state":                      true,
		"id_token_add_organizations": true,
		"codex_cli_simplified_flow":  true,
		"originator":                 true,
		"prompt":                     true,
		"audience":                   true,
		"user_code":                  true,
	}
	agyOAuthAllowedQueryKeys = map[string]bool{
		"client_id":              true,
		"response_type":          true,
		"redirect_uri":           true,
		"scope":                  true,
		"state":                  true,
		"code_challenge":         true,
		"code_challenge_method":  true,
		"access_type":            true,
		"prompt":                 true,
		"include_granted_scopes": true,
		"login_hint":             true,
		"hd":                     true,
		"user_code":              true,
	}
	loopbackOAuthAllowedQueryKeys = map[string]bool{
		"state":         true,
		"client_id":     true,
		"response_type": true,
		"scope":         true,
		"user_code":     true,
	}
)

// ValidateAgentAuthURL strictly validates an OAuth/login initiation URL for a specific adapter
// and authentication method. Enforces exact scheme, host, default port (for remote HTTPS),
// exact path, query-key allowlist, and strict redirect_uri allowlist (preventing open redirects).
func ValidateAgentAuthURL(adp Adapter, methodID, raw string) (string, bool) {
	candidate := strings.TrimSpace(raw)
	candidate = strings.TrimRight(candidate, "),.;]\"'")
	if candidate == "" || len(candidate) > maxAgentAuthURLLength {
		return "", false
	}
	for _, r := range candidate {
		if r <= 0x20 || r == 0x7f {
			return "", false
		}
	}
	// Reject fragments outright; OAuth initiation URLs never need fragments and implicit callbacks leak tokens there.
	if strings.Contains(candidate, "#") {
		return "", false
	}
	u, err := url.Parse(candidate)
	if err != nil || u.Host == "" || u.User != nil || u.Opaque != "" || u.Fragment != "" {
		return "", false
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "https" && scheme != "http" {
		return "", false
	}

	var vals url.Values
	var isClaudeOpaque bool
	if u.RawQuery != "" {
		if adp == AdapterClaude && isValidClaudeOpaqueQuery(u.RawQuery) {
			isClaudeOpaque = true
		} else {
			vals, err = url.ParseQuery(u.RawQuery)
			if err != nil {
				return "", false
			}
		}
	}

	host := strings.ToLower(u.Hostname())
	port := u.Port()
	if host == "" {
		return "", false
	}
	path := u.Path
	isLoopback := host == "localhost" || host == "127.0.0.1" || host == "::1"

	// Controlled loopback OAuth endpoint (http or https on loopback with valid port & exact callback/auth path).
	if isLoopback {
		if isClaudeOpaque {
			return "", false
		}
		if port != "" && !isValidPort(port) {
			return "", false
		}
		if !isAllowedLoopbackAuthPath(strings.ToLower(path)) {
			return "", false
		}
		if !validateAllowedQuery(adp, vals, loopbackOAuthAllowedQueryKeys, false) {
			return "", false
		}
		return u.String(), true
	}

	// Remote endpoints MUST use https on the default port (no port or :443).
	if scheme != "https" || (port != "" && port != "443") {
		return "", false
	}

	methodLower := strings.ToLower(strings.TrimSpace(methodID))
	switch adp {
	case AdapterClaude:
		allowed := false
		allowOpaque := false
		switch methodLower {
		case "console-login":
			allowed = (host == "platform.claude.com" || host == "console.anthropic.com") && path == "/oauth/authorize"
			allowOpaque = host == "platform.claude.com" && path == "/oauth/authorize"
		case "claude-ai-login", "claude_oauth", "claude-login":
			allowed = (host == "claude.ai" && path == "/oauth/authorize") ||
				(host == "claude.com" && (path == "/oauth/authorize" || path == "/cai/oauth/authorize"))
			allowOpaque = host == "claude.ai" && path == "/oauth/authorize"
		case "":
			allowed = ((host == "claude.ai" || host == "platform.claude.com" || host == "console.anthropic.com") && path == "/oauth/authorize") ||
				(host == "claude.com" && (path == "/oauth/authorize" || path == "/cai/oauth/authorize"))
			allowOpaque = (host == "claude.ai" || host == "platform.claude.com") && path == "/oauth/authorize"
		default:
			allowed = ((host == "claude.ai" || host == "platform.claude.com" || host == "console.anthropic.com") && path == "/oauth/authorize") ||
				(host == "claude.com" && (path == "/oauth/authorize" || path == "/cai/oauth/authorize"))
			allowOpaque = (host == "claude.ai" || host == "platform.claude.com") && path == "/oauth/authorize"
		}
		if !allowed {
			return "", false
		}
		if isClaudeOpaque {
			if !allowOpaque {
				return "", false
			}
			return u.String(), true
		}
		if !validateAllowedQuery(adp, vals, claudeOAuthAllowedQueryKeys, true) {
			return "", false
		}
		return u.String(), true

	case AdapterCodex:
		if host != "auth.openai.com" {
			return "", false
		}
		switch methodLower {
		case "codex_device_auth", "cli_device_auth":
			if path == "/codex/device" {
				if !validateAllowedQuery(adp, vals, codexDeviceAllowedQueryKeys, false) {
					return "", false
				}
				return u.String(), true
			}
			return "", false
		case "codex_oauth", "cli_oauth", "chatgpt", "":
			if path == "/codex/device" {
				if !validateAllowedQuery(adp, vals, codexDeviceAllowedQueryKeys, false) {
					return "", false
				}
				return u.String(), true
			}
			if path == "/oauth/authorize" {
				if !validateAllowedQuery(adp, vals, codexOAuthAllowedQueryKeys, false) {
					return "", false
				}
				return u.String(), true
			}
			return "", false
		default:
			if path == "/codex/device" {
				if !validateAllowedQuery(adp, vals, codexDeviceAllowedQueryKeys, false) {
					return "", false
				}
				return u.String(), true
			}
			if path == "/oauth/authorize" {
				if !validateAllowedQuery(adp, vals, codexOAuthAllowedQueryKeys, false) {
					return "", false
				}
				return u.String(), true
			}
			return "", false
		}

	case AdapterAgy:
		if host == "accounts.google.com" && (path == "/o/oauth2/auth" || path == "/o/oauth2/v2/auth") {
			if !validateAllowedQuery(adp, vals, agyOAuthAllowedQueryKeys, false) {
				return "", false
			}
			return u.String(), true
		}
		return "", false

	default:
		return "", false
	}
}

func validateAllowedQuery(adp Adapter, vals url.Values, allowedKeys map[string]bool, allowClaudeCodeTrue bool) bool {
	for rawKey, list := range vals {
		key := strings.ToLower(strings.TrimSpace(rawKey))
		if !allowedKeys[key] {
			return false
		}
		// `code` query param is ONLY allowed on Claude OAuth URLs when exact literal value is "true".
		if key == "code" {
			if !allowClaudeCodeTrue || len(list) != 1 || list[0] != "true" {
				return false
			}
			continue
		}
		if key == "response_type" {
			if len(list) != 1 || list[0] != "code" {
				return false
			}
			continue
		}
		if key == "redirect_uri" {
			if len(list) != 1 || !validateAuthRedirectURI(adp, list[0]) {
				return false
			}
			continue
		}
		for _, v := range list {
			if len(v) > 512 {
				return false
			}
		}
	}
	return true
}

func validateAuthRedirectURI(adp Adapter, raw string) bool {
	raw = strings.TrimSpace(raw)
	if raw == "" || len(raw) > 512 || strings.Contains(raw, "#") {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil || u.Opaque != "" || u.RawQuery != "" || u.Fragment != "" {
		return false
	}
	scheme := strings.ToLower(u.Scheme)
	host := strings.ToLower(u.Hostname())
	port := u.Port()
	path := strings.ToLower(u.Path)
	isLoopback := host == "localhost" || host == "127.0.0.1" || host == "::1"

	if isLoopback {
		if scheme != "http" {
			return false
		}
		if port != "" && !isValidPort(port) {
			return false
		}
		return isAllowedLoopbackCallbackPath(path)
	}

	if scheme != "https" || (port != "" && port != "443") {
		return false
	}
	switch adp {
	case AdapterClaude:
		return (host == "platform.claude.com" || host == "console.anthropic.com" || host == "claude.ai" || host == "claude.com") &&
			path == "/oauth/code/callback"
	case AdapterAgy:
		return host == "antigravity.google" && path == "/oauth-callback"
	default:
		return false
	}
}

// isValidClaudeOpaqueQuery validates Claude CLI's single-segment opaque authorize query token
// (e.g. `https://claude.ai/oauth/authorize?<opaque>` or `https://platform.claude.com/oauth/authorize?<opaque>`):
// strictly 16..128 URL-safe unreserved characters [A-Za-z0-9._~-], with no `=`, `&`, or `%`.
func isValidClaudeOpaqueQuery(rawQuery string) bool {
	if len(rawQuery) < 16 || len(rawQuery) > 128 {
		return false
	}
	for i := 0; i < len(rawQuery); i++ {
		c := rawQuery[i]
		isAlphaNum := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
		if !isAlphaNum && c != '-' && c != '_' && c != '.' && c != '~' {
			return false
		}
	}
	return true
}

func isValidPort(port string) bool {
	n, err := strconv.Atoi(port)
	return err == nil && n >= 1 && n <= 65535
}

func isAllowedLoopbackAuthPath(lowerPath string) bool {
	return lowerPath == "/oauth" ||
		lowerPath == "/oauth/callback" ||
		lowerPath == "/auth/callback" ||
		lowerPath == "/auth/login" ||
		lowerPath == "/callback" ||
		lowerPath == "/oauth2callback" ||
		lowerPath == "/login"
}

func isAllowedLoopbackCallbackPath(lowerPath string) bool {
	return lowerPath == "" ||
		lowerPath == "/" ||
		lowerPath == "/callback" ||
		lowerPath == "/oauth/callback" ||
		lowerPath == "/auth/callback" ||
		lowerPath == "/oauth2callback"
}
