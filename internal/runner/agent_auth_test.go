package runner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

func readyReprobeFn(_ context.Context, adp protocol.Adapter) (protocol.AgentProbe, bool) {
	return protocol.AgentProbe{Adapter: adp, State: protocol.AgentStateReady, Enabled: true}, true
}

func TestAgentAuthOutputParserAndStrictURLValidation(t *testing.T) {
	t.Parallel()
	// 1. ANSI stripping + chunked Codex device URL + device code + expiration extraction
	parser := NewAgentAuthOutputParser(protocol.AdapterCodex, "codex_device_auth", false)
	if _, ok := parser.Push("\x1b[32mOpen this URL:\x1b[0m https://auth.openai."); ok {
		t.Fatalf("expected incomplete URL chunk not to emit yet")
	}
	parsed, ok := parser.Push("com/codex/device\r\nEnter code: \x1b[1mABCD-12345\x1b[0m (expires in 15 minutes)\n")
	if !ok {
		t.Fatalf("expected parsed authorization after URL and code arrived")
	}
	if parsed.AuthorizationURL != "https://auth.openai.com/codex/device" {
		t.Fatalf("unexpected authorizationUrl: %q", parsed.AuthorizationURL)
	}
	if parsed.UserCode != "ABCD-12345" || parsed.ExpiresInSeconds != 900 || parsed.AcceptsCode {
		t.Fatalf("unexpected parsed codex device output: %+v", parsed)
	}
	if _, dup := parser.Push("still waiting...\n"); dup {
		t.Fatalf("expected duplicate parsed state to be deduplicated")
	}

	// 2. Realistic credential-free URL fixtures across all 4 flows (Blocker #2)
	validCases := []struct {
		name     string
		adp      protocol.Adapter
		methodID string
		raw      string
	}{
		{
			name:     "claude_subscription",
			adp:      protocol.AdapterClaude,
			methodID: "claude-ai-login",
			raw:      "https://claude.ai/oauth/authorize?code=true&client_id=9d1c250a-e61b-44d9-88ed-5944d1962f5e&response_type=code&redirect_uri=https%3A%2F%2Fplatform.claude.com%2Foauth%2Fcode%2Fcallback&scope=org%3Acreate_api_key+user%3Aprofile&code_challenge=E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM&code_challenge_method=S256&state=state_demo_123",
		},
		{
			name:     "claude_subscription_opaque_query",
			adp:      protocol.AdapterClaude,
			methodID: "claude-ai-login",
			raw:      "https://claude.ai/oauth/authorize?ABCD-1234_syntheticOpaqueTokenValue_9876543210",
		},
		{
			name:     "claude_cai_subscription",
			adp:      protocol.AdapterClaude,
			methodID: "claude-ai-login",
			raw:      "https://claude.com/cai/oauth/authorize?code=true&client_id=demo_client&response_type=code&redirect_uri=http%3A%2F%2Flocalhost%3A54321%2Fcallback&state=demo_state",
		},
		{
			name:     "claude_console",
			adp:      protocol.AdapterClaude,
			methodID: "console-login",
			raw:      "https://platform.claude.com/oauth/authorize?code=true&client_id=9d1c250a-e61b-44d9-88ed-5944d1962f5e&response_type=code&redirect_uri=https%3A%2F%2Fplatform.claude.com%2Foauth%2Fcode%2Fcallback&scope=org%3Acreate_api_key&code_challenge=E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM&code_challenge_method=S256&state=console_state_456",
		},
		{
			name:     "claude_console_opaque_query",
			adp:      protocol.AdapterClaude,
			methodID: "console-login",
			raw:      "https://platform.claude.com/oauth/authorize?SyntheticConsoleOpaqueQueryToken_0123456789ab",
		},
		{
			name:     "codex_device",
			adp:      protocol.AdapterCodex,
			methodID: "codex_device_auth",
			raw:      "https://auth.openai.com/codex/device",
		},
		{
			name:     "codex_oauth",
			adp:      protocol.AdapterCodex,
			methodID: "codex_oauth",
			raw:      "https://auth.openai.com/oauth/authorize?response_type=code&client_id=app_demo&redirect_uri=http%3A%2F%2Flocalhost%3A1455%2Fauth%2Fcallback&scope=openid+profile+email&code_challenge=abc123&code_challenge_method=S256&id_token_add_organizations=true&codex_cli_simplified_flow=true&state=codex_state&originator=codex_cli_rs",
		},
		{
			name:     "agy_google_oauth_loopback",
			adp:      protocol.AdapterAgy,
			methodID: "agy_login",
			raw:      "https://accounts.google.com/o/oauth2/auth?client_id=demo.apps.googleusercontent.com&redirect_uri=http%3A%2F%2F127.0.0.1%3A43210%2Foauth2callback&response_type=code&scope=openid+email&access_type=offline&state=agy_state_789",
		},
		{
			name:     "agy_google_oauth_official_callback",
			adp:      protocol.AdapterAgy,
			methodID: "agy_login",
			raw:      "https://accounts.google.com/o/oauth2/auth?client_id=demo.apps.googleusercontent.com&redirect_uri=https%3A%2F%2Fantigravity.google%2Foauth-callback&response_type=code&scope=openid+email&access_type=offline&state=agy_state_official",
		},
		{
			name:     "loopback_oauth",
			adp:      protocol.AdapterAgy,
			methodID: "agy_login",
			raw:      "http://127.0.0.1:43210/oauth/callback?state=abc",
		},
	}
	for _, tc := range validCases {
		if _, ok := ValidateAuthorizationURL(tc.adp, tc.methodID, tc.raw); !ok {
			t.Errorf("[%s] expected URL to be allowed (%s, method=%q): %s", tc.name, tc.adp, tc.methodID, tc.raw)
		}
	}

	// 3. Strict rejection fixtures: unknown query params, open redirect, non-default port, cross-method mismatch, bad code value
	rejectedCases := []struct {
		name     string
		adp      protocol.Adapter
		methodID string
		raw      string
	}{
		{"js_scheme", protocol.AdapterClaude, "", "javascript:alert(1)"},
		{"file_scheme", protocol.AdapterClaude, "", "file:///etc/passwd"},
		{"data_scheme", protocol.AdapterCodex, "", "data:text/html,<script>alert(1)</script>"},
		{"remote_http", protocol.AdapterCodex, "", "http://auth.openai.com/codex/device"},
		{"non_auth_loopback", protocol.AdapterCodex, "", "http://127.0.0.1:8080/healthz"},
		{"untrusted_host", protocol.AdapterClaude, "", "https://idp.example.com/oauth/authorize?client_id=1"},
		{"userinfo", protocol.AdapterClaude, "", "https://user:pass@example.com/oauth/authorize"},
		{"non_default_port", protocol.AdapterClaude, "claude-ai-login", "https://claude.ai:8443/oauth/authorize?client_id=1"},
		{"unknown_query_param", protocol.AdapterClaude, "claude-ai-login", "https://claude.ai/oauth/authorize?client_id=1&evil_param=1"},
		{"claude_code_not_true", protocol.AdapterClaude, "claude-ai-login", "https://claude.ai/oauth/authorize?code=leaked_secret_code&client_id=1"},
		{"codex_code_param", protocol.AdapterCodex, "codex_oauth", "https://auth.openai.com/oauth/authorize?code=leaked&client_id=1"},
		{"access_token_param", protocol.AdapterClaude, "claude-ai-login", "https://claude.ai/oauth/authorize?access_token=secret123"},
		{"fragment_rejected", protocol.AdapterCodex, "codex_oauth", "https://auth.openai.com/oauth/authorize#id_token=jwtval"},
		{"malformed_query", protocol.AdapterCodex, "codex_device_auth", "https://auth.openai.com/codex/device?bad=%zz"},
		{"open_redirect_claude", protocol.AdapterClaude, "console-login", "https://platform.claude.com/oauth/authorize?client_id=1&redirect_uri=https%3A%2F%2Fevil.example.com%2Fsteal"},
		{"open_redirect_codex", protocol.AdapterCodex, "codex_oauth", "https://auth.openai.com/oauth/authorize?client_id=1&redirect_uri=https%3A%2F%2Fevil.example.com%2Fsteal"},
		{"open_redirect_agy", protocol.AdapterAgy, "agy_login", "https://accounts.google.com/o/oauth2/auth?client_id=1&redirect_uri=https%3A%2F%2Fevil.example.com%2Fsteal"},
		{"agy_callback_custom_port", protocol.AdapterAgy, "agy_login", "https://accounts.google.com/o/oauth2/auth?client_id=1&redirect_uri=https%3A%2F%2Fantigravity.google%3A8443%2Foauth-callback"},
		{"agy_callback_extra_query", protocol.AdapterAgy, "agy_login", "https://accounts.google.com/o/oauth2/auth?client_id=1&redirect_uri=https%3A%2F%2Fantigravity.google%2Foauth-callback%3Fx%3D1"},
		{"agy_callback_wrong_path", protocol.AdapterAgy, "agy_login", "https://accounts.google.com/o/oauth2/auth?client_id=1&redirect_uri=https%3A%2F%2Fantigravity.google%2Fother"},
		{"claude_opaque_too_short", protocol.AdapterClaude, "claude-ai-login", "https://claude.ai/oauth/authorize?short123"},
		{"claude_opaque_too_long", protocol.AdapterClaude, "claude-ai-login", "https://claude.ai/oauth/authorize?" + strings.Repeat("a", 129)},
		{"claude_opaque_percent_injected", protocol.AdapterClaude, "claude-ai-login", "https://claude.ai/oauth/authorize?SyntheticOpaqueToken123456%20bad"},
		{"claude_opaque_cross_method_console", protocol.AdapterClaude, "console-login", "https://claude.ai/oauth/authorize?SyntheticOpaqueTokenValue_0123456789abcdef"},
		{"claude_opaque_cross_method_sub", protocol.AdapterClaude, "claude-ai-login", "https://platform.claude.com/oauth/authorize?SyntheticOpaqueTokenValue_0123456789abcdef"},
		{"codex_opaque_rejected", protocol.AdapterCodex, "codex_oauth", "https://auth.openai.com/oauth/authorize?SyntheticOpaqueTokenValue_0123456789abcdef"},
		{"agy_opaque_rejected", protocol.AdapterAgy, "agy_login", "https://accounts.google.com/o/oauth2/auth?SyntheticOpaqueTokenValue_0123456789abcdef"},
		{"loopback_opaque_rejected", protocol.AdapterClaude, "claude-ai-login", "http://127.0.0.1:43210/oauth/callback?SyntheticOpaqueTokenValue_0123456789abcdef"},
		{"cross_method_claude_console", protocol.AdapterClaude, "console-login", "https://claude.ai/oauth/authorize?client_id=1"},
		{"cross_method_claude_sub", protocol.AdapterClaude, "claude-ai-login", "https://platform.claude.com/oauth/authorize?client_id=1"},
		{"cross_method_codex_device", protocol.AdapterCodex, "codex_device_auth", "https://auth.openai.com/oauth/authorize?client_id=1"},
		{"wrong_path", protocol.AdapterCodex, "", "https://auth.openai.com/docs/readme"},
		{"cross_adapter", protocol.AdapterAgy, "", "https://claude.ai/oauth/authorize?response_type=code"},
	}
	for _, tc := range rejectedCases {
		if got, ok := ValidateAuthorizationURL(tc.adp, tc.methodID, tc.raw); ok {
			t.Errorf("[%s] expected URL to be rejected (%s, method=%q): %s -> got %s", tc.name, tc.adp, tc.methodID, tc.raw, got)
		}
	}

	// 4. Verify opaque Claude URL containing an uppercase XXXX-XXXX substring does NOT leak into UserCode.
	opaqueParser := NewAgentAuthOutputParser(protocol.AdapterClaude, "claude-ai-login", true)
	op, ok := opaqueParser.Push("Visit https://claude.ai/oauth/authorize?ABCD-1234_syntheticOpaqueTokenValue_9876543210\nPaste code:")
	if !ok {
		t.Fatalf("expected opaque Claude URL to parse")
	}
	if op.UserCode != "" {
		t.Fatalf("opaque URL token must not be misread as UserCode, got %q", op.UserCode)
	}
}

// Blocker #1: Login succeeds (exit 0) -> automatic post-auth re-probe fails on malformed ACP stdout + secret stderr.
// Asserts default slog/log, AgentProbe.Detail, and AgentAuthSessionView contain ZERO leaked output.
func TestAgentAuthLoginThenReprobeFailureZeroLeak(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script test requires unix")
	}

	const reprobeStdoutSecret = "REPROBE_STDOUT_UNPREFIXED_SECRET_334455"
	const reprobeStderrSecret = "REPROBE_STDERR_UNPREFIXED_SECRET_667788"

	tmp := t.TempDir()
	// Mock CLI login script exits 0 cleanly.
	loginBin := filepath.Join(tmp, "mock-login.sh")
	if err := os.WriteFile(loginBin, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	// Mock ACP bridge used during post-auth re-probe outputs malformed JSON + unprefixed secrets and exits 1.
	badBridge := filepath.Join(tmp, "bad-acp-bridge.sh")
	if err := os.WriteFile(badBridge, []byte(fmt.Sprintf(`#!/bin/sh
echo "malformed-acp-line %s"
echo "stderr-diagnostic %s" >&2
exit 1
`, reprobeStdoutSecret, reprobeStderrSecret)), 0o755); err != nil {
		t.Fatal(err)
	}

	var logBuf bytes.Buffer
	origLogOut := log.Writer()
	log.SetOutput(&logBuf)
	defer log.SetOutput(origLogOut)

	origSlog := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	defer slog.SetDefault(origSlog)

	am := NewAgentManager(AgentManagerConfig{
		DataDir:  filepath.Join(tmp, "data"),
		FlagBins: map[protocol.Adapter]string{protocol.AdapterCodex: badBridge},
	})

	var lastProbe protocol.AgentProbe
	mgr := NewAgentAuthManager(AgentAuthManagerConfig{
		MachineID: "dev-node",
		AgentMgr:  am,
		Timeout:   15 * time.Second,
		ProbeACPFn: func(context.Context, protocol.Adapter) (ACPAuthHandle, error) {
			return nil, errors.New("skip acp auth")
		},
		ResolveCLILoginFn: func(protocol.Adapter, string) (CLIAuthLaunchSpec, error) {
			return CLIAuthLaunchSpec{Bin: loginBin}, nil
		},
		OnAuthenticated: func(ctx context.Context, adp protocol.Adapter) (protocol.AgentProbe, bool) {
			am.ClearCapCache(adp)
			p := am.ProbeOne(ctx, adp)
			lastProbe = p
			return p, true
		},
	})
	defer mgr.Close()

	s, err := mgr.Start(context.Background(), protocol.AdapterCodex, "")
	if err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	errView := waitAuthStatus(t, mgr, s.SessionID, protocol.AdapterCodex, protocol.AgentAuthError, 5*time.Second)
	if errView.ErrorCode != AuthErrReprobeFailed {
		t.Fatalf("expected %s, got %+v", AuthErrReprobeFailed, errView)
	}
	if lastProbe.State != protocol.AgentStateError {
		t.Fatalf("expected reprobe state=error, got %+v", lastProbe)
	}
	for _, secret := range []string{reprobeStdoutSecret, reprobeStderrSecret} {
		if strings.Contains(logBuf.String(), secret) {
			t.Fatalf("secret %q leaked into default logs: %q", secret, logBuf.String())
		}
		if strings.Contains(lastProbe.Detail, secret) {
			t.Fatalf("secret %q leaked into AgentProbe.Detail: %q", secret, lastProbe.Detail)
		}
		if strings.Contains(errView.Error+errView.Message, secret) {
			t.Fatalf("secret %q leaked into AgentAuthSessionView: %+v", secret, errView)
		}
	}
}

func TestAgentAuthZeroLeakOnFailureAndMalformedACPOutput(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("shell script test requires unix")
	}

	t.Run("cli_failure_unprefixed_secret_and_cookie", func(t *testing.T) {
		const rawSecret = "UNPREFIXED_RAW_CREDENTIAL_99887766"
		const cookieTail = "COOKIE_SECOND_FIELD_SECRET_445566"
		scriptPath := filepath.Join(t.TempDir(), "fail-leak.sh")
		body := fmt.Sprintf(`#!/bin/sh
echo "Cookie: a=1; session=%s; raw=%s"
echo "%s" >&2
exit 42
`, cookieTail, rawSecret, rawSecret)
		if err := os.WriteFile(scriptPath, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}

		var mu sync.Mutex
		var views []protocol.AgentAuthSessionView
		mgr := NewAgentAuthManager(AgentAuthManagerConfig{
			MachineID: "dev-node",
			Timeout:   10 * time.Second,
			OnUpdate: func(v protocol.AgentAuthSessionView) {
				mu.Lock()
				views = append(views, v)
				mu.Unlock()
			},
			OnAuthenticated: readyReprobeFn,
			ProbeACPFn: func(context.Context, protocol.Adapter) (ACPAuthHandle, error) {
				return nil, errors.New("skip acp")
			},
			ResolveCLILoginFn: func(protocol.Adapter, string) (CLIAuthLaunchSpec, error) {
				return CLIAuthLaunchSpec{Bin: scriptPath}, nil
			},
		})
		defer mgr.Close()

		startView, err := mgr.Start(context.Background(), protocol.AdapterCodex, "")
		if err != nil {
			t.Fatalf("Start failed: %v", err)
		}
		errView := waitAuthStatus(t, mgr, startView.SessionID, protocol.AdapterCodex, protocol.AgentAuthError, 5*time.Second)
		if errView.ErrorCode != AuthErrProcessFailed {
			t.Fatalf("expected errorCode=%s, got %+v", AuthErrProcessFailed, errView)
		}
		mu.Lock()
		all := append([]protocol.AgentAuthSessionView{startView, errView}, views...)
		mu.Unlock()
		for _, v := range all {
			joined := v.Message + " " + v.Error + " " + v.ErrorCode + " " + v.AuthorizationURL + " " + v.UserCode
			if strings.Contains(joined, rawSecret) || strings.Contains(joined, cookieTail) {
				t.Fatalf("raw subprocess output leaked into view: %+v", v)
			}
		}
	})

	t.Run("acp_raw_error_not_exposed", func(t *testing.T) {
		const acpSecret = "ACP_ERROR_UNPREFIXED_SECRET_554433"
		handle := &fakeACPAuthHandle{
			methods: []protocol.AgentAuthMethod{{ID: "oauth", Name: "OAuth", Kind: "acp"}},
			authFn: func(context.Context, string, func(ParsedAgentAuthorization), func() (string, error)) error {
				return errors.New("upstream failed: " + acpSecret)
			},
		}
		mgr := NewAgentAuthManager(AgentAuthManagerConfig{
			MachineID:       "dev-node",
			Timeout:         5 * time.Second,
			OnAuthenticated: readyReprobeFn,
			ProbeACPFn: func(context.Context, protocol.Adapter) (ACPAuthHandle, error) {
				return handle, nil
			},
		})
		defer mgr.Close()

		startView, err := mgr.Start(context.Background(), protocol.AdapterAgy, "")
		if err != nil {
			t.Fatalf("Start failed: %v", err)
		}
		errView := waitAuthStatus(t, mgr, startView.SessionID, protocol.AdapterAgy, protocol.AgentAuthError, 5*time.Second)
		if errView.ErrorCode != AuthErrACPFailed {
			t.Fatalf("expected %s, got %+v", AuthErrACPFailed, errView)
		}
		if strings.Contains(errView.Error, acpSecret) {
			t.Fatalf("raw ACP error leaked into AgentAuthSessionView: %+v", errView)
		}
	})
}

// Important #3 & #5: Missing callback, checked=false, config drift/disabled, and disabled adapter upfront.
func TestAgentAuthReprobeRequiredAndDisabledAdapterGuards(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("shell script test requires unix")
	}

	noopBin := filepath.Join(t.TempDir(), "noop-exit0.sh")
	if err := os.WriteFile(noopBin, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	// 1. Missing OnAuthenticated callback MUST NOT enter authenticated.
	t.Run("nil_reprobe_callback_cannot_authenticate", func(t *testing.T) {
		mgr := NewAgentAuthManager(AgentAuthManagerConfig{
			MachineID: "dev-node",
			Timeout:   10 * time.Second,
			ProbeACPFn: func(context.Context, protocol.Adapter) (ACPAuthHandle, error) {
				return nil, errors.New("skip acp")
			},
			ResolveCLILoginFn: func(protocol.Adapter, string) (CLIAuthLaunchSpec, error) {
				return CLIAuthLaunchSpec{Bin: noopBin}, nil
			},
		})
		defer mgr.Close()

		s, err := mgr.Start(context.Background(), protocol.AdapterCodex, "")
		if err != nil {
			t.Fatalf("Start failed: %v", err)
		}
		v := waitAuthStatus(t, mgr, s.SessionID, protocol.AdapterCodex, protocol.AgentAuthError, 5*time.Second)
		if v.ErrorCode != AuthErrReprobeFailed {
			t.Fatalf("expected %s when OnAuthenticated is nil, got %+v", AuthErrReprobeFailed, v)
		}
	})

	// 2. checked=false (e.g. configRev drifted) MUST NOT enter authenticated.
	t.Run("unchecked_reprobe_cannot_authenticate", func(t *testing.T) {
		mgr := NewAgentAuthManager(AgentAuthManagerConfig{
			MachineID: "dev-node",
			Timeout:   10 * time.Second,
			OnAuthenticated: func(context.Context, protocol.Adapter) (protocol.AgentProbe, bool) {
				return protocol.AgentProbe{Adapter: protocol.AdapterCodex, State: protocol.AgentStateReady}, false
			},
			ProbeACPFn: func(context.Context, protocol.Adapter) (ACPAuthHandle, error) {
				return nil, errors.New("skip acp")
			},
			ResolveCLILoginFn: func(protocol.Adapter, string) (CLIAuthLaunchSpec, error) {
				return CLIAuthLaunchSpec{Bin: noopBin}, nil
			},
		})
		defer mgr.Close()

		s, err := mgr.Start(context.Background(), protocol.AdapterCodex, "")
		if err != nil {
			t.Fatalf("Start failed: %v", err)
		}
		v := waitAuthStatus(t, mgr, s.SessionID, protocol.AdapterCodex, protocol.AgentAuthError, 5*time.Second)
		if v.ErrorCode != AuthErrReprobeFailed {
			t.Fatalf("expected %s when checked=false, got %+v", AuthErrReprobeFailed, v)
		}
	})

	// 3. Adapter disabled mid-login -> re-probe at latest configRev returns AgentStateDisabled -> AuthErrAdapterDisabled.
	t.Run("adapter_disabled_during_login_reprobe", func(t *testing.T) {
		am := NewAgentManager(AgentManagerConfig{DataDir: t.TempDir()})
		disabled := false
		am.ApplyHubConfig(protocol.RunnerConfigPayload{
			ConfigRev: 1,
			Agents:    map[string]protocol.RunnerAgentConfig{},
		})

		mgr := NewAgentAuthManager(AgentAuthManagerConfig{
			MachineID: "dev-node",
			AgentMgr:  am,
			Timeout:   10 * time.Second,
			ProbeACPFn: func(context.Context, protocol.Adapter) (ACPAuthHandle, error) {
				return nil, errors.New("skip acp")
			},
			ResolveCLILoginFn: func(protocol.Adapter, string) (CLIAuthLaunchSpec, error) {
				return CLIAuthLaunchSpec{Bin: noopBin}, nil
			},
			OnAuthenticated: func(ctx context.Context, adp protocol.Adapter) (protocol.AgentProbe, bool) {
				// Hub disables adapter at configRev=2 right before re-probe settles.
				am.ApplyHubConfig(protocol.RunnerConfigPayload{
					ConfigRev: 2,
					Agents: map[string]protocol.RunnerAgentConfig{
						string(adp): {Enabled: &disabled},
					},
				})
				p := am.ProbeOne(ctx, adp)
				return p, true
			},
		})
		defer mgr.Close()

		s, err := mgr.Start(context.Background(), protocol.AdapterCodex, "")
		if err != nil {
			t.Fatalf("Start failed: %v", err)
		}
		v := waitAuthStatus(t, mgr, s.SessionID, protocol.AdapterCodex, protocol.AgentAuthError, 5*time.Second)
		if v.ErrorCode != AuthErrAdapterDisabled {
			t.Fatalf("expected %s when adapter disabled before reprobe, got %+v", AuthErrAdapterDisabled, v)
		}
	})

	// 4. Important #5: Disabled adapter rejected upfront in Start (never falls back to CLI login).
	t.Run("disabled_adapter_rejected_in_start", func(t *testing.T) {
		am := NewAgentManager(AgentManagerConfig{DataDir: t.TempDir()})
		disabled := false
		am.ApplyHubConfig(protocol.RunnerConfigPayload{
			ConfigRev: 1,
			Agents: map[string]protocol.RunnerAgentConfig{
				string(protocol.AdapterClaude): {Enabled: &disabled},
			},
		})
		cliCalled := false
		mgr := NewAgentAuthManager(AgentAuthManagerConfig{
			MachineID: "dev-node",
			AgentMgr:  am,
			ResolveCLILoginFn: func(protocol.Adapter, string) (CLIAuthLaunchSpec, error) {
				cliCalled = true
				return CLIAuthLaunchSpec{Bin: noopBin}, nil
			},
		})
		defer mgr.Close()

		if _, err := mgr.Start(context.Background(), protocol.AdapterClaude, ""); !errors.Is(err, ErrAgentAuthDisabled) {
			t.Fatalf("expected ErrAgentAuthDisabled for disabled adapter, got %v", err)
		}
		if cliCalled {
			t.Fatalf("disabled adapter must never fall back to CLI login")
		}
	})
}

// Important #4: Parent exits 0 on stdin EOF while a background descendant stays alive -> descendant MUST be cleaned up!
func TestAgentAuthNormalExitCleansUpLingeringDescendant(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("shell script process-group test requires unix")
	}

	tmp := t.TempDir()
	childPIDFile := filepath.Join(tmp, "descendant.pid")
	script := filepath.Join(tmp, "parent-exits-on-eof.sh")
	body := fmt.Sprintf(`#!/bin/sh
sleep 30 >/dev/null 2>&1 &
printf '%%s' "$!" > %q
printf 'https://claude.ai/oauth/authorize?code=true&client_id=demo&response_type=code&state=s1\n'
printf 'Paste the authorization code here:\n'
read code
exit 0
`, childPIDFile)
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}

	mgr := NewAgentAuthManager(AgentAuthManagerConfig{
		MachineID:       "dev-node",
		Timeout:         15 * time.Second,
		OnAuthenticated: readyReprobeFn,
		ProbeACPFn: func(context.Context, protocol.Adapter) (ACPAuthHandle, error) {
			return nil, errors.New("skip acp")
		},
		ResolveCLILoginFn: func(protocol.Adapter, string) (CLIAuthLaunchSpec, error) {
			return CLIAuthLaunchSpec{Bin: script, AcceptsCode: true, MethodID: "claude-ai-login"}, nil
		},
	})
	defer mgr.Close()

	s, err := mgr.Start(context.Background(), protocol.AdapterClaude, "")
	if err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	waitAuthStatus(t, mgr, s.SessionID, protocol.AdapterClaude, protocol.AgentAuthAuthorization, 5*time.Second)
	descendantPID := readPIDFile(t, childPIDFile)

	// Delivering code writes code + closes stdin (EOF), causing parent to exit 0 while sleep 30 is still alive.
	if _, err := mgr.SubmitInput(s.SessionID, protocol.AdapterClaude, protocol.SubmitAgentAuthInputRequest{
		Code: "code-triggers-parent-exit0",
	}); err != nil {
		t.Fatalf("SubmitInput failed: %v", err)
	}
	waitAuthStatus(t, mgr, s.SessionID, protocol.AdapterClaude, protocol.AgentAuthAuthenticated, 5*time.Second)
	waitProcessDead(t, descendantPID, 3*time.Second)
}

func TestAgentAuthClaudePrivateBridgeWithoutGlobalCLI(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("shell script test requires unix")
	}

	tmp := t.TempDir()
	emptyPathDir := filepath.Join(tmp, "empty-path")
	if err := os.MkdirAll(emptyPathDir, 0o755); err != nil {
		t.Fatal(err)
	}
	dataDir := filepath.Join(tmp, "orbit-data")
	binDir := filepath.Join(dataDir, "acp-adapters", "node_modules", ".bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}

	argsRecord := filepath.Join(tmp, "bridge_args.txt")
	codeRecord := filepath.Join(tmp, "bridge_code.txt")
	bridgeBin := filepath.Join(binDir, "claude-agent-acp")
	script := fmt.Sprintf(`#!/bin/sh
if [ "$1" = "--cli" ]; then
  printf '%%s\n' "$*" > %q
  printf '%%s\n' 'https://platform.claude.com/oauth/authorize?code=true&client_id=demo&response_type=code&redirect_uri=https%%3A%%2F%%2Fplatform.claude.com%%2Foauth%%2Fcode%%2Fcallback&state=privconsole'
  printf 'Paste the authorization code here:\n'
  read code
  printf '%%s' "$code" > %q
  exit 0
fi
exit 1
`, argsRecord, codeRecord)
	if err := os.WriteFile(bridgeBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	am := NewAgentManager(AgentManagerConfig{DataDir: dataDir})
	am.mergedPATH = emptyPathDir + string(os.PathListSeparator) + binDir
	if got := am.ResolveMainCLIBin(protocol.AdapterClaude); got != "" {
		t.Fatalf("expected no global claude binary in PATH, got %q", got)
	}

	mgr := NewAgentAuthManager(AgentAuthManagerConfig{
		MachineID:       "dev-node",
		AgentMgr:        am,
		Timeout:         15 * time.Second,
		OnAuthenticated: readyReprobeFn,
	})
	defer mgr.Close()

	// Exercise console-login via private bridge without global claude binary.
	startView, err := mgr.Start(context.Background(), protocol.AdapterClaude, "console-login")
	if err != nil {
		t.Fatalf("Start claude console-login with private bridge failed: %v", err)
	}
	authView := waitAuthStatus(t, mgr, startView.SessionID, protocol.AdapterClaude, protocol.AgentAuthAuthorization, 5*time.Second)
	if authView.SelectedMethodID != "console-login" || !strings.HasPrefix(authView.AuthorizationURL, "https://platform.claude.com/oauth/authorize?") || !authView.AcceptsCode {
		t.Fatalf("unexpected console authorization view: %+v", authView)
	}

	if _, err := mgr.SubmitInput(startView.SessionID, protocol.AdapterClaude, protocol.SubmitAgentAuthInputRequest{
		Code: "private-bridge-console-code",
	}); err != nil {
		t.Fatalf("SubmitInput failed: %v", err)
	}
	waitAuthStatus(t, mgr, startView.SessionID, protocol.AdapterClaude, protocol.AgentAuthAuthenticated, 5*time.Second)

	gotArgs, _ := os.ReadFile(argsRecord)
	if strings.TrimSpace(string(gotArgs)) != "--cli auth login --console" {
		t.Fatalf("unexpected private bridge args: %q", string(gotArgs))
	}
	gotCode, _ := os.ReadFile(codeRecord)
	if string(gotCode) != "private-bridge-console-code" {
		t.Fatalf("unexpected code delivered to private bridge: %q", string(gotCode))
	}
}

func TestAgentAuthCodexAPIKeyUsesManagedBinAndInputRequired(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("shell script test requires unix")
	}

	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "orbit-data")
	managedBinDir := filepath.Join(dataDir, "acp-adapters", "node_modules", ".bin")
	pathBinDir := filepath.Join(tmp, "path-bin")
	if err := os.MkdirAll(managedBinDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(pathBinDir, 0o755); err != nil {
		t.Fatal(err)
	}

	managedKeyOut := filepath.Join(tmp, "managed_key.txt")
	managedArgsOut := filepath.Join(tmp, "managed_args.txt")
	decoyMarker := filepath.Join(tmp, "decoy_used.txt")

	managedCodex := filepath.Join(managedBinDir, "codex")
	if err := os.WriteFile(managedCodex, []byte(fmt.Sprintf(`#!/bin/sh
printf '%%s' "$*" > %q
read key
printf '%%s' "$key" > %q
exit 0
`, managedArgsOut, managedKeyOut)), 0o755); err != nil {
		t.Fatal(err)
	}
	decoyCodex := filepath.Join(pathBinDir, "codex")
	if err := os.WriteFile(decoyCodex, []byte(fmt.Sprintf(`#!/bin/sh
echo "decoy" > %q
exit 1
`, decoyMarker)), 0o755); err != nil {
		t.Fatal(err)
	}

	am := NewAgentManager(AgentManagerConfig{DataDir: dataDir})
	am.mergedPATH = pathBinDir

	acpAuthCalled := false
	handle := &fakeACPAuthHandle{
		methods: []protocol.AgentAuthMethod{
			{ID: "chatgpt", Name: "ChatGPT", Kind: "acp"},
			{ID: "openai-api-key", Name: "OpenAI API Key", Kind: "acp"},
		},
		authFn: func(context.Context, string, func(ParsedAgentAuthorization), func() (string, error)) error {
			acpAuthCalled = true
			return errors.New("CODEX_API_KEY or OPENAI_API_KEY is not set")
		},
	}

	mgr := NewAgentAuthManager(AgentAuthManagerConfig{
		MachineID:       "dev-node",
		AgentMgr:        am,
		Timeout:         15 * time.Second,
		OnAuthenticated: readyReprobeFn,
		ProbeACPFn: func(context.Context, protocol.Adapter) (ACPAuthHandle, error) {
			return handle, nil
		},
	})
	defer mgr.Close()

	startView, err := mgr.Start(context.Background(), protocol.AdapterCodex, "")
	if err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	waitAuthStatus(t, mgr, startView.SessionID, protocol.AdapterCodex, protocol.AgentAuthMethods, 5*time.Second)

	if _, err := mgr.SubmitInput(startView.SessionID, protocol.AdapterCodex, protocol.SubmitAgentAuthInputRequest{
		MethodID: "openai-api-key",
	}); err != nil {
		t.Fatalf("select openai-api-key failed: %v", err)
	}
	waitAuthStatus(t, mgr, startView.SessionID, protocol.AdapterCodex, protocol.AgentAuthInputRequired, 5*time.Second)

	const secretKey = "sk-proj-codex-managed-secret-99999"
	if _, err := mgr.SubmitInput(startView.SessionID, protocol.AdapterCodex, protocol.SubmitAgentAuthInputRequest{
		APIKey: secretKey,
	}); err != nil {
		t.Fatalf("submit apiKey failed: %v", err)
	}
	waitAuthStatus(t, mgr, startView.SessionID, protocol.AdapterCodex, protocol.AgentAuthAuthenticated, 5*time.Second)

	if acpAuthCalled {
		t.Fatalf("ACP authenticate must NOT be called for codex api-key option")
	}
	if _, err := os.Stat(decoyMarker); err == nil {
		t.Fatalf("expected managed .bin/codex to be preferred over PATH codex")
	}
	gotArgs, _ := os.ReadFile(managedArgsOut)
	if strings.TrimSpace(string(gotArgs)) != "login --with-api-key" {
		t.Fatalf("unexpected codex args: %q", string(gotArgs))
	}
	gotKey, _ := os.ReadFile(managedKeyOut)
	if string(gotKey) != secretKey {
		t.Fatalf("unexpected key piped to codex stdin: %q", string(gotKey))
	}
}

func TestAgentAuthAgyUsesACPLoginSubcommand(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("unix executable permission check")
	}
	fakeAgy := filepath.Join(t.TempDir(), "agy")
	if err := os.WriteFile(fakeAgy, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	am := NewAgentManager(AgentManagerConfig{
		DataDir:  t.TempDir(),
		FlagBins: map[protocol.Adapter]string{protocol.AdapterAgy: fakeAgy},
	})
	mgr := NewAgentAuthManager(AgentAuthManagerConfig{
		MachineID: "dev-node",
		AgentMgr:  am,
	})
	defer mgr.Close()

	spec, err := mgr.defaultResolveCLILogin(protocol.AdapterAgy, "")
	if err != nil {
		t.Fatalf("defaultResolveCLILogin(agy) failed: %v", err)
	}
	if spec.Bin != fakeAgy || strings.Join(spec.Args, " ") != "acp --login" {
		t.Fatalf("expected agy acp --login, got bin=%q args=%v", spec.Bin, spec.Args)
	}
}

func TestAgentAuthRegistrationRaceSync(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("shell script process-group test requires unix")
	}

	makeSleepScript := func(t *testing.T, pidFile string) string {
		t.Helper()
		p := filepath.Join(t.TempDir(), "race-hang.sh")
		body := fmt.Sprintf(`#!/bin/sh
sleep 30 &
printf '%%s' "$!" > %q
wait
`, pidFile)
		if err := os.WriteFile(p, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
		return p
	}

	t.Run("timeout_before_register", func(t *testing.T) {
		pidFile := filepath.Join(t.TempDir(), "timeout-race.pid")
		script := makeSleepScript(t, pidFile)
		entered := make(chan struct{})
		release := make(chan struct{})

		mgr := NewAgentAuthManager(AgentAuthManagerConfig{
			MachineID:       "dev-node",
			Timeout:         200 * time.Millisecond,
			OnAuthenticated: readyReprobeFn,
			ProbeACPFn: func(context.Context, protocol.Adapter) (ACPAuthHandle, error) {
				return nil, errors.New("skip acp")
			},
			ResolveCLILoginFn: func(protocol.Adapter, string) (CLIAuthLaunchSpec, error) {
				return CLIAuthLaunchSpec{Bin: script}, nil
			},
			OnBeforeRegisterProcess: func() {
				close(entered)
				<-release
			},
		})
		defer mgr.Close()

		s, err := mgr.Start(context.Background(), protocol.AdapterCodex, "")
		if err != nil {
			t.Fatalf("Start failed: %v", err)
		}
		<-entered
		pid := readPIDFile(t, pidFile)
		time.Sleep(260 * time.Millisecond)
		close(release)

		v := waitAuthStatus(t, mgr, s.SessionID, protocol.AdapterCodex, protocol.AgentAuthError, 3*time.Second)
		if v.ErrorCode != AuthErrTimeout {
			t.Fatalf("expected timeout error code, got %+v", v)
		}
		waitProcessDead(t, pid, 3*time.Second)
	})

	t.Run("cancel_before_register", func(t *testing.T) {
		pidFile := filepath.Join(t.TempDir(), "cancel-race.pid")
		script := makeSleepScript(t, pidFile)
		entered := make(chan struct{})
		release := make(chan struct{})

		mgr := NewAgentAuthManager(AgentAuthManagerConfig{
			MachineID:       "dev-node",
			Timeout:         15 * time.Second,
			OnAuthenticated: readyReprobeFn,
			ProbeACPFn: func(context.Context, protocol.Adapter) (ACPAuthHandle, error) {
				return nil, errors.New("skip acp")
			},
			ResolveCLILoginFn: func(protocol.Adapter, string) (CLIAuthLaunchSpec, error) {
				return CLIAuthLaunchSpec{Bin: script}, nil
			},
			OnBeforeRegisterProcess: func() {
				close(entered)
				<-release
			},
		})
		defer mgr.Close()

		s, err := mgr.Start(context.Background(), protocol.AdapterCodex, "")
		if err != nil {
			t.Fatalf("Start failed: %v", err)
		}
		<-entered
		pid := readPIDFile(t, pidFile)

		cancelDone := make(chan protocol.AgentAuthSessionView, 1)
		go func() {
			v, _ := mgr.Cancel(s.SessionID, protocol.AdapterCodex)
			cancelDone <- v
		}()
		time.Sleep(50 * time.Millisecond)
		close(release)

		select {
		case v := <-cancelDone:
			if v.Status != protocol.AgentAuthCancelled {
				t.Fatalf("expected cancelled, got %+v", v)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("Cancel deadlocked")
		}
		waitProcessDead(t, pid, 3*time.Second)
	})

	t.Run("close_before_register_and_reject_new_start", func(t *testing.T) {
		pidFile := filepath.Join(t.TempDir(), "close-race.pid")
		script := makeSleepScript(t, pidFile)
		entered := make(chan struct{})
		release := make(chan struct{})

		mgr := NewAgentAuthManager(AgentAuthManagerConfig{
			MachineID:       "dev-node",
			Timeout:         15 * time.Second,
			OnAuthenticated: readyReprobeFn,
			ProbeACPFn: func(context.Context, protocol.Adapter) (ACPAuthHandle, error) {
				return nil, errors.New("skip acp")
			},
			ResolveCLILoginFn: func(protocol.Adapter, string) (CLIAuthLaunchSpec, error) {
				return CLIAuthLaunchSpec{Bin: script}, nil
			},
			OnBeforeRegisterProcess: func() {
				close(entered)
				<-release
			},
		})

		if _, err := mgr.Start(context.Background(), protocol.AdapterCodex, ""); err != nil {
			t.Fatalf("Start failed: %v", err)
		}
		<-entered
		pid := readPIDFile(t, pidFile)

		closeDone := make(chan struct{})
		go func() {
			mgr.Close()
			close(closeDone)
		}()
		time.Sleep(50 * time.Millisecond)
		if _, err := mgr.Start(context.Background(), protocol.AdapterClaude, ""); !errors.Is(err, ErrAgentAuthClosed) {
			t.Fatalf("expected ErrAgentAuthClosed during Close, got %v", err)
		}
		close(release)

		select {
		case <-closeDone:
		case <-time.After(3 * time.Second):
			t.Fatalf("Close() deadlocked")
		}
		waitProcessDead(t, pid, 3*time.Second)
	})

	t.Run("concurrent_second_start_refuses_double_start_when_stuck", func(t *testing.T) {
		pidFile := filepath.Join(t.TempDir(), "stuck-race.pid")
		script := makeSleepScript(t, pidFile)
		entered := make(chan struct{})
		release := make(chan struct{})
		var hookOnce sync.Once

		mgr := NewAgentAuthManager(AgentAuthManagerConfig{
			MachineID:       "dev-node",
			Timeout:         15 * time.Second,
			CancelGrace:     120 * time.Millisecond,
			OnAuthenticated: readyReprobeFn,
			ProbeACPFn: func(context.Context, protocol.Adapter) (ACPAuthHandle, error) {
				return nil, errors.New("skip acp")
			},
			ResolveCLILoginFn: func(protocol.Adapter, string) (CLIAuthLaunchSpec, error) {
				return CLIAuthLaunchSpec{Bin: script}, nil
			},
			OnBeforeRegisterProcess: func() {
				hookOnce.Do(func() {
					close(entered)
					<-release
				})
			},
		})
		defer mgr.Close()

		s1, err := mgr.Start(context.Background(), protocol.AdapterCodex, "")
		if err != nil {
			t.Fatalf("Start #1 failed: %v", err)
		}
		<-entered
		pid1 := readPIDFile(t, pidFile)

		if _, err := mgr.Start(context.Background(), protocol.AdapterCodex, ""); !errors.Is(err, ErrAgentAuthConflict) {
			t.Fatalf("expected ErrAgentAuthConflict while previous session is stuck, got %v", err)
		}

		close(release)
		waitAuthStatus(t, mgr, s1.SessionID, protocol.AdapterCodex, protocol.AgentAuthCancelled, 3*time.Second)
		waitProcessDead(t, pid1, 3*time.Second)
	})
}

type fakeACPAuthHandle struct {
	methods  []protocol.AgentAuthMethod
	terminal map[string]CLIAuthLaunchSpec
	authFn   func(ctx context.Context, methodID string, onAuth func(ParsedAgentAuthorization), reqInput func() (string, error)) error
	closed   bool
	mu       sync.Mutex
}

func (f *fakeACPAuthHandle) Methods() []protocol.AgentAuthMethod {
	return append([]protocol.AgentAuthMethod(nil), f.methods...)
}
func (f *fakeACPAuthHandle) TerminalLaunch(methodID string) (CLIAuthLaunchSpec, bool) {
	if f.terminal == nil {
		return CLIAuthLaunchSpec{}, false
	}
	spec, ok := f.terminal[methodID]
	return spec, ok
}
func (f *fakeACPAuthHandle) Authenticate(ctx context.Context, methodID string, onAuth func(ParsedAgentAuthorization), reqInput func() (string, error)) error {
	return f.authFn(ctx, methodID, onAuth, reqInput)
}
func (f *fakeACPAuthHandle) Close() error {
	f.mu.Lock()
	f.closed = true
	f.mu.Unlock()
	return nil
}

func TestAgentAuthACPNativeFlow(t *testing.T) {
	t.Parallel()
	var selectedMethod string
	var submittedSecret string
	handle := &fakeACPAuthHandle{
		methods: []protocol.AgentAuthMethod{
			{ID: "oauth", Name: "OAuth Browser", Kind: "acp"},
			{ID: "token", Name: "Token Login", Kind: "acp"},
		},
		authFn: func(ctx context.Context, methodID string, onAuth func(ParsedAgentAuthorization), reqInput func() (string, error)) error {
			selectedMethod = methodID
			onAuth(ParsedAgentAuthorization{
				AuthorizationURL: "https://accounts.google.com/o/oauth2/v2/auth?client_id=demo&response_type=code&state=s1",
				UserCode:         "AGY1-2345",
			})
			secret, err := reqInput()
			if err != nil {
				return err
			}
			submittedSecret = secret
			return nil
		},
	}

	mgr := NewAgentAuthManager(AgentAuthManagerConfig{
		MachineID:       "dev-node",
		Timeout:         15 * time.Second,
		OnAuthenticated: readyReprobeFn,
		ProbeACPFn: func(context.Context, protocol.Adapter) (ACPAuthHandle, error) {
			return handle, nil
		},
	})
	defer mgr.Close()

	startView, err := mgr.Start(context.Background(), protocol.AdapterAgy, "")
	if err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	waitAuthStatus(t, mgr, startView.SessionID, protocol.AdapterAgy, protocol.AgentAuthMethods, 5*time.Second)

	if _, err := mgr.SubmitInput(startView.SessionID, protocol.AdapterAgy, protocol.SubmitAgentAuthInputRequest{
		MethodID: "token",
	}); err != nil {
		t.Fatalf("SubmitInput methodId failed: %v", err)
	}
	waitAuthStatus(t, mgr, startView.SessionID, protocol.AdapterAgy, protocol.AgentAuthInputRequired, 5*time.Second)

	const secretVal = "sk-ant-acp-form-secret-88888"
	if _, err := mgr.SubmitInput(startView.SessionID, protocol.AdapterAgy, protocol.SubmitAgentAuthInputRequest{
		APIKey: secretVal,
	}); err != nil {
		t.Fatalf("SubmitInput apiKey failed: %v", err)
	}

	finalView := waitAuthStatus(t, mgr, startView.SessionID, protocol.AdapterAgy, protocol.AgentAuthAuthenticated, 5*time.Second)
	if selectedMethod != "token" || submittedSecret != secretVal || finalView.SelectedMethodID != "token" {
		t.Fatalf("unexpected ACP auth values: method=%q secret=%q view=%+v", selectedMethod, submittedSecret, finalView)
	}
}

func TestAgentAuthConcurrentStartCancelsPrevious(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("shell script test requires unix")
	}

	tmp := t.TempDir()
	pidFile1 := filepath.Join(tmp, "first.pid")
	script1 := filepath.Join(tmp, "first.sh")
	if err := os.WriteFile(script1, []byte(fmt.Sprintf(`#!/bin/sh
sleep 30 &
printf '%%s' "$!" > %q
printf 'https://auth.openai.com/codex/device\nCode: FIRST-1111\n'
wait
`, pidFile1)), 0o755); err != nil {
		t.Fatal(err)
	}
	script2 := filepath.Join(tmp, "second.sh")
	if err := os.WriteFile(script2, []byte(`#!/bin/sh
printf 'https://auth.openai.com/codex/device\nCode: SECD-2222\n'
exit 0
`), 0o755); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	calls := 0
	mgr := NewAgentAuthManager(AgentAuthManagerConfig{
		MachineID:       "dev-node",
		Timeout:         15 * time.Second,
		OnAuthenticated: readyReprobeFn,
		ProbeACPFn: func(context.Context, protocol.Adapter) (ACPAuthHandle, error) {
			return nil, errors.New("skip acp")
		},
		ResolveCLILoginFn: func(protocol.Adapter, string) (CLIAuthLaunchSpec, error) {
			mu.Lock()
			calls++
			n := calls
			mu.Unlock()
			if n == 1 {
				return CLIAuthLaunchSpec{Bin: script1, MethodID: "codex_device_auth"}, nil
			}
			return CLIAuthLaunchSpec{Bin: script2, MethodID: "codex_device_auth"}, nil
		},
	})
	defer mgr.Close()

	s1, err := mgr.Start(context.Background(), protocol.AdapterCodex, "")
	if err != nil {
		t.Fatalf("Start #1 failed: %v", err)
	}
	waitAuthStatus(t, mgr, s1.SessionID, protocol.AdapterCodex, protocol.AgentAuthAuthorization, 5*time.Second)
	pid1 := readPIDFile(t, pidFile1)

	s2, err := mgr.Start(context.Background(), protocol.AdapterCodex, "")
	if err != nil {
		t.Fatalf("Start #2 failed: %v", err)
	}
	waitAuthStatus(t, mgr, s1.SessionID, protocol.AdapterCodex, protocol.AgentAuthCancelled, 5*time.Second)
	waitProcessDead(t, pid1, 3*time.Second)
	waitAuthStatus(t, mgr, s2.SessionID, protocol.AdapterCodex, protocol.AgentAuthAuthenticated, 5*time.Second)
}

// Nit: Pruning evicts ONLY the oldest excess terminal session(s) by UpdatedAt, keeping recent terminal sessions.
func TestAgentAuthPruneRetainsRecentTerminalSessions(t *testing.T) {
	t.Parallel()
	mgr := NewAgentAuthManager(AgentAuthManagerConfig{MachineID: "dev-node"})
	defer mgr.Close()

	mgr.mu.Lock()
	for i := 0; i < maxRetainedAgentAuthSessions+2; i++ {
		id := fmt.Sprintf("auth_hist_%02d", i)
		mgr.sessions[id] = &agentAuthSession{
			id:      id,
			adapter: protocol.AdapterCodex,
			view: protocol.AgentAuthSessionView{
				SessionID: id,
				Adapter:   protocol.AdapterCodex,
				Status:    protocol.AgentAuthAuthenticated,
				UpdatedAt: int64(1000 + i),
			},
		}
	}
	mgr.pruneRetainedLocked()
	remaining := len(mgr.sessions)
	_, hasOld0 := mgr.sessions["auth_hist_00"]
	_, hasOld1 := mgr.sessions["auth_hist_01"]
	_, hasNew := mgr.sessions[fmt.Sprintf("auth_hist_%02d", maxRetainedAgentAuthSessions+1)]
	mgr.mu.Unlock()

	if remaining != maxRetainedAgentAuthSessions {
		t.Fatalf("expected exactly %d sessions retained, got %d", maxRetainedAgentAuthSessions, remaining)
	}
	if hasOld0 || hasOld1 || !hasNew {
		t.Fatalf("expected only oldest 2 evicted (old0=%v old1=%v new=%v)", hasOld0, hasOld1, hasNew)
	}
}

// Verify managedProcessTree.Terminate is strictly single-shot idempotent under concurrent/repeated calls,
// and becomes a no-op once Release has been called (preventing kills against recycled PIDs/PGIDs).
func TestManagedProcessTreeTerminateAndReleaseIdempotent(t *testing.T) {
	t.Parallel()
	t.Run("repeated_and_concurrent_terminate_kills_once", func(t *testing.T) {
		var kills atomic.Int32
		tree := &managedProcessTree{
			killFn: func() {
				kills.Add(1)
			},
		}
		var wg sync.WaitGroup
		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				tree.Terminate()
			}()
		}
		wg.Wait()
		tree.Terminate()
		tree.Release()
		tree.Terminate()
		if got := kills.Load(); got != 1 {
			t.Fatalf("expected exactly 1 OS termination call, got %d", got)
		}
	})

	t.Run("terminate_after_release_is_noop", func(t *testing.T) {
		var kills atomic.Int32
		tree := &managedProcessTree{
			killFn: func() {
				kills.Add(1)
			},
		}
		tree.Release()
		tree.Release()
		tree.Terminate()
		tree.Terminate()
		if got := kills.Load(); got != 0 {
			t.Fatalf("expected 0 OS termination calls after Release, got %d", got)
		}
	})
}

func waitAuthStatus(t *testing.T, mgr *AgentAuthManager, sessionID string, adp protocol.Adapter, want protocol.AgentAuthStatus, timeout time.Duration) protocol.AgentAuthSessionView {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		v, err := mgr.Status(sessionID, adp)
		if err != nil {
			t.Fatalf("Status(%s) error: %v", sessionID, err)
		}
		if v.Status == want {
			return v
		}
		time.Sleep(20 * time.Millisecond)
	}
	v, _ := mgr.Status(sessionID, adp)
	t.Fatalf("timed out waiting for auth status %s, last view: %+v", want, v)
	return protocol.AgentAuthSessionView{}
}

func readPIDFile(t *testing.T, path string) int {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		b, err := os.ReadFile(path)
		if err == nil && strings.TrimSpace(string(b)) != "" {
			pid, perr := strconv.Atoi(strings.TrimSpace(string(b)))
			if perr == nil && pid > 0 {
				return pid
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out reading pid file %s", path)
	return 0
}
