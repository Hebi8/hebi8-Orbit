package protocol

import (
	"net"
	"net/url"
	"strings"
	"unicode"
)

// GlobalAgentSettingsScope is the reserved machine_id scope in machine_agent_settings
// holding workspace-wide global defaults for each session adapter.
const GlobalAgentSettingsScope = "_global"

// GlobalAgentDefaultView exposes the UI-safe projection of one adapter's global default settings.
// Plaintext secret env values are never exposed; only sorted envKeys and strictly validated
// non-sensitive endpoint URLs in readableEnv are returned.
type GlobalAgentDefaultView struct {
	Adapter        Adapter           `json:"adapter"`
	DefaultModel   string            `json:"defaultModel,omitempty"`
	DefaultEffort  string            `json:"defaultEffort,omitempty"`
	SystemPrompt   string            `json:"systemPrompt,omitempty"`
	MaxLiveWorkers int               `json:"maxLiveWorkers,omitempty"`
	EnvKeys        []string          `json:"envKeys,omitempty"`
	ReadableEnv    map[string]string `json:"readableEnv,omitempty"`
	UpdatedAt      int64             `json:"updatedAt,omitempty"`
}

// GlobalAgentDefaultsResponse wraps workspace-wide global defaults keyed by adapter name.
type GlobalAgentDefaultsResponse struct {
	AgentDefaults map[string]GlobalAgentDefaultView `json:"agentDefaults"`
}

var readableAgentEnvSuffixes = []string{
	"_BASE_URL",
	"_URL",
	"_HOST",
	"_ENDPOINT",
}

var sensitiveAgentEnvSubstrings = []string{
	"KEY",
	"TOKEN",
	"SECRET",
	"PASSWORD",
	"PASSWD",
	"AUTH",
	"CREDENTIAL",
	"HEADER",
	"COOKIE",
}

const maxReadableAgentEnvValueBytes = 512

// IsReservedMachineID reports whether id uses the internal reserved prefix (e.g. "_global").
func IsReservedMachineID(id string) bool {
	return strings.HasPrefix(strings.TrimSpace(id), "_")
}

// IsReadableAgentEnvValue reports whether (key, val) is a non-sensitive endpoint URL or bare
// host:port safe to expose in readableEnv for UI visibility and cross-machine prefill.
func IsReadableAgentEnvValue(key, val string) bool {
	trimmedKey := strings.TrimSpace(key)
	if trimmedKey == "" || ValidateAgentEnvKey(trimmedKey) != nil {
		return false
	}
	upper := strings.ToUpper(trimmedKey)
	hasReadableSuffix := false
	for _, suffix := range readableAgentEnvSuffixes {
		if strings.HasSuffix(upper, suffix) {
			hasReadableSuffix = true
			break
		}
	}
	if !hasReadableSuffix {
		return false
	}
	for _, forbidden := range sensitiveAgentEnvSubstrings {
		if strings.Contains(upper, forbidden) {
			return false
		}
	}

	trimmedVal := strings.TrimSpace(val)
	if trimmedVal == "" || len(trimmedVal) > maxReadableAgentEnvValueBytes {
		return false
	}
	for _, r := range trimmedVal {
		if r <= 0x20 || r == 0x7f || unicode.IsSpace(r) {
			return false
		}
	}

	if strings.Contains(trimmedVal, "://") {
		if strings.ContainsAny(trimmedVal, "?#") {
			return false
		}
		u, err := url.Parse(trimmedVal)
		if err != nil || u.Host == "" || u.Opaque != "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
			return false
		}
		scheme := strings.ToLower(u.Scheme)
		if scheme != "http" && scheme != "https" {
			return false
		}
		if u.Hostname() == "" {
			return false
		}
		if port := u.Port(); port != "" && !isValidPort(port) {
			return false
		}
		return true
	}

	// Bare host:port (e.g. 127.0.0.1:11434, localhost:11434, [::1]:11434 for OLLAMA_HOST).
	if strings.ContainsAny(trimmedVal, "/?#@") {
		return false
	}
	host, port, err := net.SplitHostPort(trimmedVal)
	if err != nil || host == "" || !isValidPort(port) {
		return false
	}
	return isValidBareEndpointHost(host)
}

func isValidBareEndpointHost(host string) bool {
	if net.ParseIP(host) != nil {
		return true
	}
	if len(host) == 0 || len(host) > 253 {
		return false
	}
	if host[0] == '-' || host[0] == '.' || host[len(host)-1] == '-' || host[len(host)-1] == '.' {
		return false
	}
	prevDot := false
	for i := 0; i < len(host); i++ {
		c := host[i]
		isAlphaNum := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
		if !isAlphaNum && c != '-' && c != '.' {
			return false
		}
		if c == '.' {
			if prevDot {
				return false
			}
			prevDot = true
		} else {
			prevDot = false
		}
	}
	return true
}

// ExtractReadableAgentEnv returns a map of valid (trimmedKey, trimmedVal) pairs passing
// IsReadableAgentEnvValue, or nil if none qualify.
func ExtractReadableAgentEnv(env map[string]string) map[string]string {
	if len(env) == 0 {
		return nil
	}
	var out map[string]string
	for rawKey, rawVal := range env {
		k := strings.TrimSpace(rawKey)
		v := strings.TrimSpace(rawVal)
		if !IsReadableAgentEnvValue(k, v) {
			continue
		}
		if out == nil {
			out = make(map[string]string)
		}
		out[k] = v
	}
	return out
}
