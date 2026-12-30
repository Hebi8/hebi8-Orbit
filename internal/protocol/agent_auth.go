package protocol

import (
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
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

// AgentAuthFormFieldType classifies an interactive ACP authentication form field.
type AgentAuthFormFieldType string

const (
	AgentAuthFieldText   AgentAuthFormFieldType = "text"
	AgentAuthFieldSecret AgentAuthFormFieldType = "secret"
	AgentAuthFieldSelect AgentAuthFormFieldType = "select"
)

var AllAgentAuthFormFieldTypes = []AgentAuthFormFieldType{
	AgentAuthFieldText,
	AgentAuthFieldSecret,
	AgentAuthFieldSelect,
}

func (v AgentAuthFormFieldType) IsValid() bool { return slices.Contains(AllAgentAuthFormFieldTypes, v) }

// AgentAuthSelectOption represents one selectable value in a select-typed auth form field.
type AgentAuthSelectOption struct {
	Value string `json:"value"`
	Label string `json:"label"`
}

// AgentAuthFormField describes one structured input requested during ACP authentication.
type AgentAuthFormField struct {
	ID           string                  `json:"id"`
	Type         AgentAuthFormFieldType  `json:"type"`
	Label        string                  `json:"label"`
	Description  string                  `json:"description,omitempty"`
	Required     bool                    `json:"required,omitempty"`
	DefaultValue string                  `json:"defaultValue,omitempty"`
	Options      []AgentAuthSelectOption `json:"options,omitempty"`
}

// AgentAuthForm describes a structured ACP elicitation form requested during Agent login.
type AgentAuthForm struct {
	Title       string               `json:"title,omitempty"`
	Description string               `json:"description,omitempty"`
	Fields      []AgentAuthFormField `json:"fields"`
}

// AgentAuthMethod describes one selectable authentication method advertised by an adapter.
type AgentAuthMethod struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Kind        string `json:"kind,omitempty"` // acp | terminal | oauth | device_code | api_key
}

// AgentAuthSessionView is the UI-safe, credential-free snapshot of an Agent authentication session.
// Sensitive inputs (API keys, OAuth tokens, authorization codes, cookies) and raw unsanitized
// subprocess output are never placed in this view.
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
	Form             *AgentAuthForm    `json:"form,omitempty"`
	ExpiresInSeconds int               `json:"expiresInSeconds,omitempty"`
	Message          string            `json:"message,omitempty"`
	ErrorCode        string            `json:"errorCode,omitempty"`
	Error            string            `json:"error,omitempty"`
	OutputTail       string            `json:"outputTail,omitempty"`
	UpdatedAt        int64             `json:"updatedAt"`
}

// StartAgentAuthRequest initiates a built-in interactive login flow for an adapter on a machine.
type StartAgentAuthRequest struct {
	MethodID string `json:"methodId,omitempty"`
}

// SubmitAgentAuthInputRequest delivers user input (method selection, authorization code, API key,
// or structured form fields) to an active Agent login session. Sensitive fields must never be logged
// or echoed in events.
type SubmitAgentAuthInputRequest struct {
	MethodID string            `json:"methodId,omitempty"`
	Code     string            `json:"code,omitempty"`
	APIKey   string            `json:"apiKey,omitempty"`
	Content  map[string]string `json:"content,omitempty"`
}

// AgentAuthSessionResponse wraps the current UI-safe state of an Agent login session.
type AgentAuthSessionResponse struct {
	Session AgentAuthSessionView `json:"session"`
}

// LogoutAgentAuthRequest clears stored credentials for one provider (or all providers when ProviderID is empty).
type LogoutAgentAuthRequest struct {
	ProviderID string `json:"providerId,omitempty"`
}

// LogoutAgentAuthResponse reports cleared provider IDs and the refreshed adapter probe after logout.
type LogoutAgentAuthResponse struct {
	Cleared []string    `json:"cleared,omitempty"`
	Probe   *AgentProbe `json:"probe,omitempty"`
}

// RunnerCapAgentAuthV2 advertises multi-provider ACP form/meta authentication
// (including Pi domestic API-key providers and structured elicitation).
const RunnerCapAgentAuthV2 = "agent_auth.v2"

// Runner RPC operation names for built-in Agent authentication.
const (
	RunnerRPCAgentAuthStart  = "agent_auth_start"
	RunnerRPCAgentAuthInput  = "agent_auth_input"
	RunnerRPCAgentAuthCancel = "agent_auth_cancel"
	RunnerRPCAgentAuthStatus = "agent_auth_status"
	RunnerRPCAgentAuthLogout = "agent_auth_logout"
)

// RunnerAgentAuthUpdateFrame pushes asynchronous, sanitized Agent auth session progress from Runner to Hub.
type RunnerAgentAuthUpdateFrame struct {
	Type      RunnerWSMessageType  `json:"type"`
	MachineID string               `json:"machineId"`
	Session   AgentAuthSessionView `json:"session"`
}

const maxAgentAuthURLLength = 2048

var reLikelyAuthURL = regexp.MustCompile(`(?i)(^|[/?&=_-])(oauth|oauth2|authorize|authorization|device|signin|sign-in|login)([/?&=_-]|$)`)

func parseSafeAuthBaseURL(raw string) (*url.URL, string, string, bool) {
	candidate := strings.TrimSpace(raw)
	candidate = strings.TrimRight(candidate, "),.;]\"'")
	if candidate == "" || len(candidate) > maxAgentAuthURLLength {
		return nil, "", "", false
	}
	for _, r := range candidate {
		if r <= 0x20 || r == 0x7f {
			return nil, "", "", false
		}
	}
	if strings.Contains(candidate, "#") {
		return nil, "", "", false
	}
	u, err := url.Parse(candidate)
	if err != nil || u.Host == "" || u.User != nil || u.Opaque != "" || u.Fragment != "" {
		return nil, "", "", false
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "https" && scheme != "http" {
		return nil, "", "", false
	}
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return nil, "", "", false
	}
	return u, scheme, host, true
}

func isLoopbackHost(host string) bool {
	return host == "localhost" || host == "127.0.0.1" || host == "::1"
}

// ValidateACPAuthElicitationURL validates a URL delivered via structured ACP elicitation/create (mode: "url").
// It accepts clean remote https:// URLs on the default port ("" or "443") and loopback http:// or https://
// URLs on any valid port 1..65535 (including random token paths like http://127.0.0.1:<port>/<hex>).
func ValidateACPAuthElicitationURL(raw string) (string, bool) {
	u, scheme, host, ok := parseSafeAuthBaseURL(raw)
	if !ok {
		return "", false
	}
	port := u.Port()
	if isLoopbackHost(host) {
		if port != "" && !isValidPort(port) {
			return "", false
		}
		return u.String(), true
	}
	if scheme != "https" || (port != "" && port != "443") {
		return "", false
	}
	return u.String(), true
}

// ValidateAgentAuthURL strictly validates an OAuth/login initiation URL for a specific adapter
// and authentication method. Enforces safe transport, host/path matching for all 5 adapters,
// open-redirect validation on redirect_uri, and secret-token query guards without brittle
// query-parameter key allowlists.
func ValidateAgentAuthURL(adp Adapter, methodID, raw string) (string, bool) {
	u, scheme, host, ok := parseSafeAuthBaseURL(raw)
	if !ok {
		return "", false
	}

	var vals url.Values
	var isClaudeOpaque bool
	if u.RawQuery != "" {
		if adp == AdapterClaude && isValidClaudeOpaqueQuery(u.RawQuery) {
			isClaudeOpaque = true
		} else {
			var err error
			vals, err = url.ParseQuery(u.RawQuery)
			if err != nil {
				return "", false
			}
		}
	}

	port := u.Port()
	path := u.Path
	isLoopback := isLoopbackHost(host)

	if isLoopback {
		if isClaudeOpaque {
			return "", false
		}
		if port != "" && !isValidPort(port) {
			return "", false
		}
		if adp == AdapterPi || adp == AdapterOpenCode {
			return u.String(), true
		}
		if !isAllowedLoopbackAuthPath(strings.ToLower(path)) {
			return "", false
		}
		if u.RawQuery != "" && !hasOnlyKeyValueQuerySegments(u.RawQuery) {
			return "", false
		}
		if !validateAuthQueryParams(adp, vals, false) {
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
			allowed = (host == "platform.claude.com" || host == "console.anthropic.com") && strings.HasPrefix(path, "/oauth/")
			allowOpaque = host == "platform.claude.com" && path == "/oauth/authorize"
		case "claude-ai-login", "claude_oauth", "claude-login":
			allowed = (host == "claude.ai" && strings.HasPrefix(path, "/oauth/")) ||
				(host == "claude.com" && (strings.HasPrefix(path, "/oauth/") || strings.HasPrefix(path, "/cai/oauth/")))
			allowOpaque = host == "claude.ai" && path == "/oauth/authorize"
		default:
			allowed = ((host == "claude.ai" || host == "platform.claude.com" || host == "console.anthropic.com") && strings.HasPrefix(path, "/oauth/")) ||
				(host == "claude.com" && (strings.HasPrefix(path, "/oauth/") || strings.HasPrefix(path, "/cai/oauth/")))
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
		if u.RawQuery != "" && !hasOnlyKeyValueQuerySegments(u.RawQuery) {
			return "", false
		}
		if !validateAuthQueryParams(adp, vals, true) {
			return "", false
		}
		return u.String(), true

	case AdapterCodex:
		if host != "auth.openai.com" {
			return "", false
		}
		switch methodLower {
		case "codex_device_auth", "cli_device_auth":
			if !strings.HasPrefix(path, "/codex/device") {
				return "", false
			}
		default:
			if !strings.HasPrefix(path, "/codex/device") && !strings.HasPrefix(path, "/oauth/authorize") {
				return "", false
			}
		}
		if u.RawQuery != "" && !hasOnlyKeyValueQuerySegments(u.RawQuery) {
			return "", false
		}
		if !validateAuthQueryParams(adp, vals, false) {
			return "", false
		}
		return u.String(), true

	case AdapterAgy:
		if host != "accounts.google.com" || (path != "/o/oauth2/auth" && path != "/o/oauth2/v2/auth") {
			return "", false
		}
		if u.RawQuery != "" && !hasOnlyKeyValueQuerySegments(u.RawQuery) {
			return "", false
		}
		if !validateAuthQueryParams(adp, vals, false) {
			return "", false
		}
		return u.String(), true

	case AdapterPi, AdapterOpenCode:
		if isKnownMultiProviderAuthURL(host, path) || isLikelyAuthorizationURL(path, u.RawQuery) {
			return u.String(), true
		}
		return "", false

	default:
		return "", false
	}
}

func isKnownMultiProviderAuthURL(host, path string) bool {
	switch host {
	case "claude.ai", "platform.claude.com", "console.anthropic.com":
		return strings.HasPrefix(path, "/oauth/")
	case "claude.com":
		return strings.HasPrefix(path, "/oauth/") || strings.HasPrefix(path, "/cai/oauth/")
	case "auth.openai.com":
		return strings.HasPrefix(path, "/codex/device") || strings.HasPrefix(path, "/oauth/authorize")
	case "accounts.google.com":
		return path == "/o/oauth2/auth" || path == "/o/oauth2/v2/auth"
	case "github.com":
		return strings.HasPrefix(path, "/login/device") || strings.HasPrefix(path, "/login/oauth")
	case "openrouter.ai":
		return strings.HasPrefix(path, "/auth")
	case "accounts.x.ai", "kimi.com", "www.kimi.com":
		return true
	default:
		return false
	}
}

func isLikelyAuthorizationURL(path, rawQuery string) bool {
	if path != "" && reLikelyAuthURL.MatchString(path) {
		return true
	}
	if rawQuery != "" && reLikelyAuthURL.MatchString(rawQuery) {
		return true
	}
	return false
}

func hasOnlyKeyValueQuerySegments(rawQuery string) bool {
	for _, seg := range strings.Split(rawQuery, "&") {
		if seg == "" {
			continue
		}
		if !strings.Contains(seg, "=") {
			return false
		}
	}
	return true
}

func validateAuthQueryParams(adp Adapter, vals url.Values, allowClaudeCodeTrue bool) bool {
	for rawKey, list := range vals {
		key := strings.ToLower(strings.TrimSpace(rawKey))
		// `code` query param is ONLY allowed on Claude OAuth URLs when exact literal value is "true".
		if key == "code" {
			if !allowClaudeCodeTrue || len(list) != 1 || list[0] != "true" {
				return false
			}
			continue
		}
		// Never allow bearer/token secrets in OAuth initiation query strings.
		if key == "access_token" || key == "id_token" || key == "refresh_token" {
			return false
		}
		if key == "redirect_uri" {
			if len(list) != 1 || !validateAuthRedirectURI(adp, list[0]) {
				return false
			}
			continue
		}
		for _, v := range list {
			if len(v) > 1024 {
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
	isLoopback := isLoopbackHost(host)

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
		lowerPath == "/oauth-callback" ||
		lowerPath == "/auth/callback" ||
		lowerPath == "/oauth2callback"
}

const (
	// MaxAuthOutputTailLines bounds the number of non-empty trailing lines retained in OutputTail.
	MaxAuthOutputTailLines = 6
	// MaxAuthOutputTailRunes bounds the total rune length retained in OutputTail.
	MaxAuthOutputTailRunes = 600
)

var (
	reAuthTailANSIOSC         = regexp.MustCompile(`\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)`)
	reAuthTailANSICSI         = regexp.MustCompile(`\x1b\[[0-?]*[ -/]*[@-~]`)
	reAuthTailANSIEsc         = regexp.MustCompile(`\x1b[@-Z\\-_]`)
	reAuthTailShortDeviceCode = regexp.MustCompile(`^[A-Za-z0-9]{3,8}-[A-Za-z0-9]{3,8}$`)

	// Matches both http(s):// and custom-scheme OAuth callback URIs (scheme://host/path?... and RFC 8252 scheme:/path?...).
	reAuthTailAnyURL = regexp.MustCompile(`[A-Za-z][A-Za-z0-9+.-]{1,63}:(?://[^\s"'<>]+|/[^\s"'<>]*[?#][^\s"'<>]*)`)

	reAuthTailHeaderSecret = regexp.MustCompile(`(?im)^([ \t]*(?:set-)?cookie|authorization|proxy-authorization|x-api-key|x-auth-token)\s*:\s*.*$`)
	reAuthTailBearerToken  = regexp.MustCompile(`(?i)\b(Bearer|Basic|Token)\s+[A-Za-z0-9._~+/=-]{6,}`)
	reAuthTailSecretPrefix = regexp.MustCompile(`\b(?:sk-[A-Za-z0-9_-]{8,}|sk_[A-Za-z0-9_-]{8,}|pk-[A-Za-z0-9_-]{8,}|gh[pousr]_[A-Za-z0-9]{10,}|github_pat_[A-Za-z0-9_]{10,}|AIza[A-Za-z0-9_-]{16,}|xox[baprs]-[A-Za-z0-9-]{10,}|ort_[A-Za-z0-9_-]{8,}|ock_[A-Za-z0-9_-]{8,}|eyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}(?:\.[A-Za-z0-9_-]*)?)`)

	// Strict sensitive key/value patterns covering JSON-quoted, JSON-escaped, and unclosed/truncated
	// end-of-line quotes ({"apiKey":"..."}, {\"apiKey\":\"...\"}, {"apiKey":"trunc), vendor-prefixed
	// env vars (MINIMAX_API_KEY=...), and plain key=val / key:val forms.
	reAuthTailSensitiveDoubleQ = regexp.MustCompile(`(?im)(\\*["']?)([A-Za-z0-9_.-]*(?:api[_-]?key|access[_-]?token|refresh[_-]?token|id[_-]?token|auth[_-]?token|bearer[_-]?token|client[_-]?secret|secret[_-]?key|access[_-]?key|private[_-]?key|session[_-]?token|session[_-]?id|password|passwd|credential|authorization|cookie))(\\*["']?)(\s*[=:]\s*)(\\*")((?:\\[^"\\\r\n]|[^"\\\r\n])+)(\\*"|\\*$)`)
	reAuthTailSensitiveSingleQ = regexp.MustCompile(`(?im)(\\*["']?)([A-Za-z0-9_.-]*(?:api[_-]?key|access[_-]?token|refresh[_-]?token|id[_-]?token|auth[_-]?token|bearer[_-]?token|client[_-]?secret|secret[_-]?key|access[_-]?key|private[_-]?key|session[_-]?token|session[_-]?id|password|passwd|credential|authorization|cookie))(\\*["']?)(\s*[=:]\s*)(\\*')((?:\\[^'\\\r\n]|[^'\\\r\n])+)(\\*'|\\*$)`)
	reAuthTailSensitiveBare    = regexp.MustCompile(`(?i)(\\*["']?)([A-Za-z0-9_.-]*(?:api[_-]?key|access[_-]?token|refresh[_-]?token|id[_-]?token|auth[_-]?token|bearer[_-]?token|client[_-]?secret|secret[_-]?key|access[_-]?key|private[_-]?key|session[_-]?token|session[_-]?id|password|passwd|credential|authorization|cookie))(\\*["']?)(\s*[=:]\s*)()([^\s"'\\,;}{]+)`)

	// Generic token/secret/auth_code keys (JSON-quoted, JSON-escaped, unclosed/truncated quotes,
	// and vendor-prefixed env vars like FOO_TOKEN=...). Sensitive values are redacted unconditionally
	// (no hyphenated device-code exemption).
	reAuthTailGenericDoubleQ = regexp.MustCompile(`(?im)(\\*["']?)([A-Za-z0-9_.-]*?(?:^|[_.-])?(?:token|secret|auth[_-]?code|authorization[_-]?code))(\\*["']?)(\s*[=:]\s*)(\\*")((?:\\[^"\\\r\n]|[^"\\\r\n])+)(\\*"|\\*$)`)
	reAuthTailGenericSingleQ = regexp.MustCompile(`(?im)(\\*["']?)([A-Za-z0-9_.-]*?(?:^|[_.-])?(?:token|secret|auth[_-]?code|authorization[_-]?code))(\\*["']?)(\s*[=:]\s*)(\\*')((?:\\[^'\\\r\n]|[^'\\\r\n])+)(\\*'|\\*$)`)
	reAuthTailGenericBare    = regexp.MustCompile(`(?i)(\\*["']?)([A-Za-z0-9_.-]*?(?:^|[_.-])?(?:token|secret|auth[_-]?code|authorization[_-]?code))(\\*["']?)(\s*[=:]\s*)()([^\s"'\\,;}{]+)`)

	// Standalone/suffixed key=... assignments with >= 8-char values (including unclosed EOL quotes).
	reAuthTailKeyDoubleQ = regexp.MustCompile(`(?im)(^|[\s,{(&"'\\])((?:[A-Za-z0-9_.-]+[_.-])?key)(\\*["']?)(\s*[=:]\s*)(\\*")((?:\\[^"\\\r\n]|[^"\\\r\n]){8,})(\\*"|\\*$)`)
	reAuthTailKeySingleQ = regexp.MustCompile(`(?im)(^|[\s,{(&"'\\])((?:[A-Za-z0-9_.-]+[_.-])?key)(\\*["']?)(\s*[=:]\s*)(\\*')((?:\\[^'\\\r\n]|[^'\\\r\n]){8,})(\\*'|\\*$)`)
	reAuthTailKeyBare    = regexp.MustCompile(`(?i)(^|[\s,{(&"'\\])((?:[A-Za-z0-9_.-]+[_.-])?key)(\\*["']?)(\s*[=:]\s*)()([^\s"'\\,;}{]{8,})`)

	// Long OAuth callback code=... values (preserving only 2-segment short device user codes like ABCD-12345).
	reAuthTailLongCodeKV = regexp.MustCompile(`(?im)(^|[\s,{(&"'])(code)(\\*["']?)(\s*[=:]\s*)(\\*["']?)([^\s"'\\,;}{]{12,})(\\*["']?)`)
)

// SanitizeAuthOutputTail is the single shared sanitizer for CLI/ACP authentication output tails
// and live-test diagnostics across Runner and Hub. It strips ANSI sequences, removes URL
// userinfo/query/fragment from both HTTP(S) and custom-scheme URIs, redacts HTTP auth headers,
// Bearer/API-key/JWT tokens, JSON-quoted (including unclosed/truncated) sensitive fields, and
// vendor-prefixed secret env vars, keeps short device codes (e.g. ABCD-12345) readable, and
// retains at most 6 non-empty lines within 600 runes.
func SanitizeAuthOutputTail(raw string) string {
	if strings.TrimSpace(raw) == "" {
		return ""
	}
	clean := reAuthTailANSIOSC.ReplaceAllString(raw, "")
	clean = reAuthTailANSICSI.ReplaceAllString(clean, "")
	clean = reAuthTailANSIEsc.ReplaceAllString(clean, "")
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

	clean = reAuthTailAnyURL.ReplaceAllStringFunc(clean, sanitizeAuthURIForTail)
	clean = reAuthTailHeaderSecret.ReplaceAllString(clean, "$1: [REDACTED]")
	clean = reAuthTailBearerToken.ReplaceAllString(clean, "$1 [REDACTED]")
	clean = reAuthTailSecretPrefix.ReplaceAllString(clean, "[REDACTED]")
	clean = redactAuthKVPattern(clean, reAuthTailSensitiveDoubleQ, false)
	clean = redactAuthKVPattern(clean, reAuthTailSensitiveSingleQ, false)
	clean = redactAuthKVPattern(clean, reAuthTailSensitiveBare, false)
	clean = redactAuthKVPattern(clean, reAuthTailGenericDoubleQ, true)
	clean = redactAuthKVPattern(clean, reAuthTailGenericSingleQ, true)
	clean = redactAuthKVPattern(clean, reAuthTailGenericBare, true)
	clean = redactAuthKVPattern(clean, reAuthTailKeyDoubleQ, true)
	clean = redactAuthKVPattern(clean, reAuthTailKeySingleQ, true)
	clean = redactAuthKVPattern(clean, reAuthTailKeyBare, true)
	clean = reAuthTailLongCodeKV.ReplaceAllStringFunc(clean, func(match string) string {
		sub := reAuthTailLongCodeKV.FindStringSubmatch(match)
		if len(sub) != 8 {
			return match
		}
		if reAuthTailShortDeviceCode.MatchString(sub[6]) {
			return match
		}
		return sub[1] + sub[2] + sub[3] + sub[4] + sub[5] + "[REDACTED]" + sub[7]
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
	if len(lines) > MaxAuthOutputTailLines {
		lines = lines[len(lines)-MaxAuthOutputTailLines:]
	}
	for len(lines) > 1 && utf8.RuneCountInString(strings.Join(lines, "\n")) > MaxAuthOutputTailRunes {
		lines = lines[1:]
	}
	out := strings.Join(lines, "\n")
	if runes := []rune(out); len(runes) > MaxAuthOutputTailRunes {
		return "..." + string(runes[len(runes)-(MaxAuthOutputTailRunes-3):])
	}
	return out
}

func redactAuthKVPattern(text string, re *regexp.Regexp, skipBenignBareLiterals bool) string {
	return re.ReplaceAllStringFunc(text, func(match string) string {
		sub := re.FindStringSubmatch(match)
		if len(sub) < 7 {
			return match
		}
		val := strings.TrimSpace(sub[6])
		if val == "[REDACTED]" {
			return match
		}
		// Never exempt quoted values or hyphen-segmented tokens (e.g. UUID-shaped keys/tokens);
		// only preserve bare unquoted JSON/code literals (null/true/false/none/undefined/small ints).
		if skipBenignBareLiterals && sub[5] == "" {
			low := strings.ToLower(val)
			if low == "null" || low == "true" || low == "false" || low == "none" || low == "undefined" || isSmallDigits(val) {
				return match
			}
		}
		closing := ""
		if len(sub) >= 8 {
			closing = sub[7]
		}
		if sub[5] != "" && !strings.ContainsAny(closing, `"'`) {
			closing = ""
		}
		return sub[1] + sub[2] + sub[3] + sub[4] + sub[5] + "[REDACTED]" + closing
	})
}

func isSmallDigits(s string) bool {
	if len(s) == 0 || len(s) > 5 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func sanitizeAuthURIForTail(raw string) string {
	trimmed := strings.TrimRight(raw, "),.;]\"'")
	suffix := raw[len(trimmed):]
	if u, err := url.Parse(trimmed); err == nil && u.Scheme != "" {
		if u.Host != "" {
			return u.Scheme + "://" + u.Host + u.Path + suffix
		}
		if strings.HasPrefix(trimmed, u.Scheme+":/") {
			return u.Scheme + ":" + u.Path + suffix
		}
	}
	if idx := strings.IndexAny(trimmed, "?#"); idx >= 0 {
		trimmed = trimmed[:idx]
	}
	if schemeIdx := strings.Index(trimmed, "://"); schemeIdx >= 0 {
		rest := trimmed[schemeIdx+3:]
		slash := strings.IndexByte(rest, '/')
		authority := rest
		pathPart := ""
		if slash >= 0 {
			authority = rest[:slash]
			pathPart = rest[slash:]
		}
		if at := strings.LastIndexByte(authority, '@'); at >= 0 {
			authority = authority[at+1:]
		}
		trimmed = trimmed[:schemeIdx+3] + authority + pathPart
	}
	return trimmed + suffix
}
