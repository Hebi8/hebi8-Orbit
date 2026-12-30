package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	acp "github.com/coder/acp-go-sdk"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

const (
	maxAgentAuthTimeout    = 15 * time.Minute
	maxAuthOutputTailLines = 6
	maxAuthOutputTailRunes = 600
	defaultAuthLogoutWait  = 15 * time.Second
)

var (
	reAuthHeaderSecret = regexp.MustCompile(`(?im)^([ \t]*(?:set-)?cookie|authorization|proxy-authorization|x-api-key)\s*:\s*.*$`)
	reAuthBearerToken  = regexp.MustCompile(`(?i)\b(Bearer|Basic)\s+[A-Za-z0-9._~+/=-]{6,}`)
	reAuthSecretPrefix = regexp.MustCompile(`\b(?:sk-[A-Za-z0-9_-]{8,}|sk_[A-Za-z0-9_-]{8,}|pk-[A-Za-z0-9_-]{8,}|gh[pousr]_[A-Za-z0-9]{10,}|github_pat_[A-Za-z0-9_]{10,}|AIza[A-Za-z0-9_-]{16,}|xox[baprs]-[A-Za-z0-9-]{10,}|ort_[A-Za-z0-9_-]{8,}|ock_[A-Za-z0-9_-]{8,}|eyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}(?:\.[A-Za-z0-9_-]*)?)`)
	reAuthSensitiveKV  = regexp.MustCompile(`(?i)\b(api[_-]?key|access[_-]?token|refresh[_-]?token|id[_-]?token|client[_-]?secret|auth[_-]?token|bearer[_-]?token|secret[_-]?key|password|passwd|session[_-]?token|session[_-]?id)\s*([=:])\s*["']?[^\s"',;}{]+["']?`)
	reAuthGenericKV    = regexp.MustCompile(`(?i)\b(token|secret|auth[_-]?code|authorization[_-]?code)\s*([=:])\s*["']?[^\s"',;}{]{6,}["']?`)
	reAuthLongCodeKV   = regexp.MustCompile(`(?i)\b(code)\s*=\s*["']?([^\s"',;}{]{12,})["']?`)
)

// SanitizeAuthOutputTail strips ANSI sequences, removes URL userinfo/query/fragment parameters,
// redacts bearer tokens / API keys / sensitive headers & key-value secrets, keeps short device
// codes (e.g. ABCD-12345) readable, and retains at most the last 6 non-empty lines within 600 runes.
func SanitizeAuthOutputTail(raw string) string {
	if strings.TrimSpace(raw) == "" {
		return ""
	}
	clean := StripANSI(raw)
	clean = strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' {
			return r
		}
		if r < 0x20 || r == 0x7f || !unicode.IsPrint(r) {
			return ' '
		}
		return r
	}, clean)

	clean = reCandidateURL.ReplaceAllStringFunc(clean, sanitizeAuthURLForTail)
	clean = reAuthHeaderSecret.ReplaceAllString(clean, "$1: [REDACTED]")
	clean = reAuthBearerToken.ReplaceAllString(clean, "$1 [REDACTED]")
	clean = reAuthSecretPrefix.ReplaceAllString(clean, "[REDACTED]")
	clean = reAuthSensitiveKV.ReplaceAllString(clean, "$1$2[REDACTED]")
	clean = reAuthGenericKV.ReplaceAllString(clean, "$1$2[REDACTED]")
	clean = reAuthLongCodeKV.ReplaceAllStringFunc(clean, func(match string) string {
		sub := reAuthLongCodeKV.FindStringSubmatch(match)
		if len(sub) == 3 && reStrictUserCode.MatchString(sub[2]) {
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
		trimmed := strings.TrimSpace(line)
		if trimmed != "" {
			lines = append(lines, trimmed)
		}
	}
	if len(lines) == 0 {
		return ""
	}
	if len(lines) > maxAuthOutputTailLines {
		lines = lines[len(lines)-maxAuthOutputTailLines:]
	}

	for len(lines) > 1 && utf8.RuneCountInString(strings.Join(lines, "\n")) > maxAuthOutputTailRunes {
		lines = lines[1:]
	}
	out := strings.Join(lines, "\n")
	if runes := []rune(out); len(runes) > maxAuthOutputTailRunes {
		return "..." + string(runes[len(runes)-(maxAuthOutputTailRunes-3):])
	}
	return out
}

func sanitizeAuthURLForTail(raw string) string {
	trimmed := strings.TrimRight(raw, "),.;]\"'")
	suffix := raw[len(trimmed):]
	if u, err := url.Parse(trimmed); err == nil && u.Scheme != "" && u.Host != "" {
		return u.Scheme + "://" + u.Host + u.Path + suffix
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

// effectiveAuthSessionTimeout relaxes the auth session timeout up to 15 minutes when
// parsed.ExpiresInSeconds is present or when running a device-code login flow.
func effectiveAuthSessionTimeout(baseTimeout time.Duration, methodID string, parsed *ParsedAgentAuthorization) time.Duration {
	if baseTimeout <= 0 {
		baseTimeout = defaultAgentAuthTimeout
	}
	target := baseTimeout
	isDevice := isCodexDeviceMethodID(methodID)
	expiresSec := 0
	if parsed != nil {
		expiresSec = parsed.ExpiresInSeconds
		if parsed.UserCode != "" {
			isDevice = true
		}
	}
	if expiresSec > 0 {
		cand := min(max(defaultAgentAuthTimeout, time.Duration(expiresSec)*time.Second), maxAgentAuthTimeout)
		if cand > target {
			target = cand
		}
	} else if isDevice {
		if maxAgentAuthTimeout > target {
			target = maxAgentAuthTimeout
		}
	}
	return target
}

type acpAuthTailProvider interface {
	OutputTail() string
}

func (h *realACPAuthHandle) OutputTail() string {
	if h == nil || h.stderrTail == nil {
		return ""
	}
	return SanitizeAuthOutputTail(h.stderrTail.String())
}

func (c *acpAuthClient) HandleExtensionMethod(_ context.Context, method string, params json.RawMessage) (any, error) {
	if method == "_auth/status_update" {
		_, _ = parsePiAuthStatusNotification(params)
		return nil, nil
	}
	return nil, acp.NewMethodNotFound(method)
}

func (r *Runner) handleAgentAuthLogoutRPC(ctx context.Context, req protocol.RunnerRPCFrame) protocol.RunnerRPCResultFrame {
	res := protocol.RunnerRPCResultFrame{
		Type:      protocol.RunnerMsgRPCResult,
		RequestID: req.RequestID,
	}
	if r.agentMgr == nil {
		res.Error = "agent manager not enabled"
		res.Data = map[string]any{"errorCode": "internal"}
		return res
	}
	adpStr, _ := req.Args["adapter"].(string)
	adp := protocol.Adapter(strings.TrimSpace(adpStr))
	if !protocol.SessionAdapter(adp).IsValid() {
		res.Error = agentAuthRPCErrorMessage(ErrAgentAuthUnsupported)
		res.Data = map[string]any{"errorCode": agentAuthErrorCode(ErrAgentAuthUnsupported)}
		return res
	}
	providerID, _ := req.Args["providerId"].(string)
	providerID = strings.TrimSpace(providerID)
	if len(providerID) > 128 || strings.ContainsAny(providerID, " \t\r\n\x00") {
		res.Error = agentAuthRPCErrorMessage(ErrAgentAuthInvalidInput)
		res.Data = map[string]any{"errorCode": agentAuthErrorCode(ErrAgentAuthInvalidInput)}
		return res
	}
	if !r.agentMgr.IsAdapterEnabled(adp) {
		res.Error = agentAuthRPCErrorMessage(ErrAgentAuthDisabled)
		res.Data = map[string]any{"errorCode": agentAuthErrorCode(ErrAgentAuthDisabled)}
		return res
	}

	if r.agentAuth != nil {
		r.agentAuth.CancelActive(adp)
	}

	cleared, err := r.logoutAgentAuth(ctx, adp, providerID)
	if err != nil {
		res.Error = agentAuthRPCErrorMessage(err)
		res.Data = map[string]any{"errorCode": agentAuthErrorCode(err)}
		return res
	}

	r.agentMgr.ClearUnavailableModels(adp)
	probe, checked := r.reprobeAdapterAfterAuth(ctx, adp)
	if !checked {
		probe = r.agentMgr.ProbeOne(ctx, adp)
		r.retireAdapterDriver(adp)
		probes := r.agentMgr.SnapshotProbes()
		r.syncDriversFromAgentManager(probes)
		_ = r.sendAgentsReport(probes, r.agentMgr.ConfigRev())
	}
	res.OK = true
	res.Data = map[string]any{
		"cleared": cleared,
		"probe":   probe,
		"agents":  r.agentMgr.SnapshotProbes(),
	}
	return res
}

func (r *Runner) logoutAgentAuth(ctx context.Context, adp protocol.Adapter, providerID string) ([]string, error) {
	switch adp {
	case protocol.AdapterPi:
		cleared, _, err := r.agentMgr.LogoutPiACP(ctx, providerID)
		return cleared, err

	case protocol.AdapterCodex:
		if providerID != "" {
			return nil, fmt.Errorf("%w: providerId is only supported for pi", ErrAgentAuthInvalidInput)
		}
		bin := r.agentMgr.ResolveMainCLIBin(protocol.AdapterCodex)
		if bin == "" && r.agentAuth != nil {
			bin = r.agentAuth.resolveManagedAdapterBin("codex")
		}
		if bin == "" {
			return nil, fmt.Errorf("%w: codex cli not found", ErrAgentAuthNotFound)
		}
		if err := r.runCLILogoutCommand(ctx, adp, bin, []string{"logout"}, false); err != nil {
			return nil, err
		}
		return []string{"codex"}, nil

	case protocol.AdapterClaude:
		if providerID != "" {
			return nil, fmt.Errorf("%w: providerId is only supported for pi", ErrAgentAuthInvalidInput)
		}
		var bin string
		var args []string
		if mainBin := r.agentMgr.ResolveMainCLIBin(protocol.AdapterClaude); mainBin != "" {
			bin = mainBin
			args = []string{"auth", "logout"}
		} else {
			r.agentMgr.mu.RLock()
			hubCfg := r.agentMgr.hubConfigs[string(protocol.AdapterClaude)]
			r.agentMgr.mu.RUnlock()
			if bridgeBin, _, _, _ := r.agentMgr.resolveBridgeBinary(protocol.AdapterClaude, hubCfg); bridgeBin != "" {
				bin = bridgeBin
				args = []string{"--cli", "auth", "logout"}
			}
		}
		if bin == "" {
			return nil, fmt.Errorf("%w: claude cli not found", ErrAgentAuthNotFound)
		}
		if err := r.runCLILogoutCommand(ctx, adp, bin, args, true); err != nil {
			return nil, err
		}
		return []string{"claude"}, nil

	default:
		return nil, fmt.Errorf("%w: %s", ErrAgentAuthUnsupported, adp)
	}
}

func (r *Runner) runCLILogoutCommand(ctx context.Context, adp protocol.Adapter, bin string, args []string, stripClaudeRemote bool) error {
	lctx, cancel := context.WithTimeout(ctx, defaultAuthLogoutWait)
	defer cancel()

	r.agentMgr.mu.RLock()
	hubCfg := r.agentMgr.hubConfigs[string(adp)]
	r.agentMgr.mu.RUnlock()
	extraEnv := sanitizedAgentEnvPairs(hubCfg.Env)

	cmd := exec.CommandContext(lctx, bin, args...)
	prepareManagedProcessTree(cmd)
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		cmd.Dir = home
	}
	cmd.Env = buildAuthProcessEnv(r.agentMgr.MergedPATH(), extraEnv, stripClaudeRemote)
	tree, err := startManagedProcessTree(cmd)
	if err != nil {
		return err
	}
	waitDone := make(chan error, 1)
	go func() { waitDone <- cmd.Wait() }()
	var waitErr error
	select {
	case waitErr = <-waitDone:
		tree.Terminate()
	case <-lctx.Done():
		tree.Terminate()
		waitErr = <-waitDone
		if waitErr == nil {
			waitErr = lctx.Err()
		}
	}
	tree.Release()
	if waitErr != nil {
		return errors.New("logout command failed")
	}
	return nil
}
