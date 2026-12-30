package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"

	acp "github.com/coder/acp-go-sdk"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

const (
	maxAgentAuthTimeout     = 15 * time.Minute
	defaultAuthLogoutWait   = 15 * time.Second
	maxAuthPendingLineBytes = 8192
)

// SanitizeAuthOutputTail delegates to the shared protocol sanitizer so Runner and Hub
// enforce identical redaction rules across CLI/ACP tails and live-test diagnostics.
func SanitizeAuthOutputTail(raw string) string {
	return protocol.SanitizeAuthOutputTail(raw)
}

// sanitizeCompleteAuthOutputLines sanitizes only newline-terminated lines from raw so
// secret tokens or URL parameters split across chunk reads are never emitted mid-line.
func sanitizeCompleteAuthOutputLines(raw string) string {
	idx := strings.LastIndexByte(raw, '\n')
	if idx < 0 {
		return ""
	}
	return protocol.SanitizeAuthOutputTail(raw[:idx+1])
}

// authLineTailBuffer frames arbitrary stream chunks into complete newline-terminated lines
// before writing to a boundedTailBuffer, holding partial fragments until `\n` or Flush on EOF.
type authLineTailBuffer struct {
	dst     *boundedTailBuffer
	pending strings.Builder
}

func (b *authLineTailBuffer) WriteChunk(chunk string) {
	b.pending.WriteString(chunk)
	s := b.pending.String()
	if idx := strings.LastIndexByte(s, '\n'); idx >= 0 {
		_, _ = b.dst.Write([]byte(s[:idx+1]))
		b.pending.Reset()
		b.pending.WriteString(s[idx+1:])
	} else if b.pending.Len() > maxAuthPendingLineBytes {
		// Bound pathological newline-less streams while keeping the latest suffix.
		kept := s[len(s)-maxAuthPendingLineBytes:]
		b.pending.Reset()
		b.pending.WriteString(kept)
	}
}

func (b *authLineTailBuffer) Flush() {
	if b.pending.Len() > 0 {
		_, _ = b.dst.Write([]byte(b.pending.String() + "\n"))
		b.pending.Reset()
	}
}

func consumeACPAuthStderr(r io.Reader, dst *boundedTailBuffer, parser *AgentAuthOutputParser, emit func(ParsedAgentAuthorization)) {
	buf := make([]byte, 4096)
	lb := &authLineTailBuffer{dst: dst}
	for {
		n, rerr := r.Read(buf)
		if n > 0 {
			chunk := string(buf[:n])
			lb.WriteChunk(chunk)
			if parser != nil && emit != nil {
				if parsed, updated := parser.Push(chunk); updated {
					emit(*parsed)
				}
			}
		}
		if rerr != nil {
			lb.Flush()
			if parser != nil && emit != nil {
				if parsed, updated := parser.Flush(); updated {
					emit(*parsed)
				}
			}
			return
		}
	}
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
	return sanitizeCompleteAuthOutputLines(h.stderrTail.String())
}

func (c *acpAuthClient) HandleExtensionMethod(_ context.Context, method string, _ json.RawMessage) (any, error) {
	if method == "_auth/status_update" {
		// Acknowledge pi-acp status notifications during login; authoritative providers are
		// collected by reprobeAdapterAfterAuth once authentication finishes.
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
