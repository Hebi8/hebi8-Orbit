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

	"github.com/coder/acp-go-sdk"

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
	splitCodeParser := NewAgentAuthOutputParser(protocol.AdapterCodex, "codex_device_auth", false)
	partial, ok := splitCodeParser.Push("https://auth.openai.com/codex/device\nCode: UP2U-L3JB")
	if !ok || partial.UserCode != "" {
		t.Fatalf("expected URL without truncated mid-chunk device code, got ok=%v parsed=%+v", ok, partial)
	}
	fullCode, ok := splitCodeParser.Push("J\n")
	if !ok || fullCode.UserCode != "UP2U-L3JBJ" {
		t.Fatalf("expected complete device code UP2U-L3JBJ after delimiter, got ok=%v parsed=%+v", ok, fullCode)
	}

	// 2. Realistic credential-free URL fixtures across all 4 flows (Blocker #2)
	validCases := []struct {
		name     string
		adp      protocol.Adapter
		methodID string
		raw      string
	}{
		{"claude_subscription", protocol.AdapterClaude, "claude-ai-login", "https://claude.ai/oauth/authorize?code=true&client_id=9d1c250a-e61b-44d9-88ed-5944d1962f5e&response_type=code&redirect_uri=https%3A%2F%2Fplatform.claude.com%2Foauth%2Fcode%2Fcallback&scope=org%3Acreate_api_key+user%3Aprofile&code_challenge=E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM&code_challenge_method=S256&state=state_demo_123"},
		{"claude_subscription_opaque_query", protocol.AdapterClaude, "claude-ai-login", "https://claude.ai/oauth/authorize?ABCD-1234_syntheticOpaqueTokenValue_9876543210"},
		{"claude_cai_subscription", protocol.AdapterClaude, "claude-ai-login", "https://claude.com/cai/oauth/authorize?code=true&client_id=demo_client&response_type=code&redirect_uri=http%3A%2F%2Flocalhost%3A54321%2Fcallback&state=demo_state"},
		{"claude_console", protocol.AdapterClaude, "console-login", "https://platform.claude.com/oauth/authorize?code=true&client_id=9d1c250a-e61b-44d9-88ed-5944d1962f5e&response_type=code&redirect_uri=https%3A%2F%2Fplatform.claude.com%2Foauth%2Fcode%2Fcallback&scope=org%3Acreate_api_key&code_challenge=E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM&code_challenge_method=S256&state=console_state_456"},
		{"claude_console_opaque_query", protocol.AdapterClaude, "console-login", "https://platform.claude.com/oauth/authorize?SyntheticConsoleOpaqueQueryToken_0123456789ab"},
		{"codex_device", protocol.AdapterCodex, "codex_device_auth", "https://auth.openai.com/codex/device"},
		{"codex_oauth", protocol.AdapterCodex, "codex_oauth", "https://auth.openai.com/oauth/authorize?response_type=code&client_id=app_demo&redirect_uri=http%3A%2F%2Flocalhost%3A1455%2Fauth%2Fcallback&scope=openid+profile+email&code_challenge=abc123&code_challenge_method=S256&id_token_add_organizations=true&codex_cli_simplified_flow=true&state=codex_state&originator=codex_cli_rs"},
		{"agy_google_oauth_loopback", protocol.AdapterAgy, "agy_login", "https://accounts.google.com/o/oauth2/auth?client_id=demo.apps.googleusercontent.com&redirect_uri=http%3A%2F%2F127.0.0.1%3A43210%2Foauth2callback&response_type=code&scope=openid+email&access_type=offline&state=agy_state_789"},
		{"agy_google_oauth_loopback_oauth_callback", protocol.AdapterAgy, "agy_login", "https://accounts.google.com/o/oauth2/auth?client_id=demo.apps.googleusercontent.com&redirect_uri=http%3A%2F%2F127.0.0.1%3A43210%2Foauth-callback&response_type=code&scope=openid+email&state=agy_cb"},
		{"agy_google_oauth_official_callback", protocol.AdapterAgy, "agy_login", "https://accounts.google.com/o/oauth2/auth?client_id=demo.apps.googleusercontent.com&redirect_uri=https%3A%2F%2Fantigravity.google%2Foauth-callback&response_type=code&scope=openid+email&access_type=offline&state=agy_state_official"},
		{"claude_subscription_extra_upstream_query_param", protocol.AdapterClaude, "claude-ai-login", "https://claude.ai/oauth/authorize?code=true&client_id=9d1c250a&response_type=code&new_upstream_flag=cli_v2&state=state_demo_999"},
		{"loopback_oauth", protocol.AdapterAgy, "agy_login", "http://127.0.0.1:43210/oauth/callback?state=abc"},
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

	// 5. Chunk-split long OAuth URLs on agy/claude MUST NOT emit truncated mid-URL before delimiter/EOF,
	// and AcceptsCode flows MUST NOT scan reDeviceUserCode from non-URL prose.
	agyParser := NewAgentAuthOutputParser(protocol.AdapterAgy, "agy_login", true)
	if _, ok := agyParser.Push("Open: https://accounts.google.com/o/oauth2/auth?client_id=demo&response_type=code&scope=openid"); ok {
		t.Fatalf("expected agy parser to wait for whitespace delimiter before emitting long URL")
	}
	agyParsed, ok := agyParser.Push("+email&state=full_tail_123\nNotice: HTTP-2026 paste code here:\n")
	if !ok {
		t.Fatalf("expected agy parser to emit complete URL after newline delimiter")
	}
	if !strings.HasSuffix(agyParsed.AuthorizationURL, "&state=full_tail_123") {
		t.Fatalf("expected full non-truncated URL, got %q", agyParsed.AuthorizationURL)
	}
	if agyParsed.UserCode != "" {
		t.Fatalf("acceptsCode flow must not scan reDeviceUserCode from prose, got %q", agyParsed.UserCode)
	}
	eofParser := NewAgentAuthOutputParser(protocol.AdapterClaude, "claude-ai-login", true)
	if _, ok := eofParser.Push("https://claude.ai/oauth/authorize?code=true&client_id=demo&state=eof_only"); ok {
		t.Fatalf("expected claude parser to hold URL until delimiter or EOF")
	}
	eofParsed, ok := eofParser.Flush()
	if !ok || !strings.HasSuffix(eofParsed.AuthorizationURL, "&state=eof_only") {
		t.Fatalf("expected Flush() to emit buffered URL at EOF, got %+v ok=%v", eofParsed, ok)
	}

	// 6. Cross-chunk split ANSI escapes must not corrupt URLs or device-code boundaries (4..8 char segments).
	splitParser := NewAgentAuthOutputParser(protocol.AdapterCodex, "codex_device_auth", false)
	_, _ = splitParser.Push("\x1b[32mhttps://auth.openai.com/codex/device\x1b[")
	_, _ = splitParser.Push("0m\nEnter code: \x1b[1")
	splitParsed, ok := splitParser.Push("mUP2U-L3JBJ\x1b[0m\n")
	if !ok || splitParsed.AuthorizationURL != "https://auth.openai.com/codex/device" || splitParsed.UserCode != "UP2U-L3JBJ" {
		t.Fatalf("expected cross-chunk ANSI parse to recover URL and UP2U-L3JBJ, got ok=%v parsed=%+v", ok, splitParsed)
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
			authFn: func(context.Context, string, func(ParsedAgentAuthorization), func(*protocol.AgentAuthForm, string) (map[string]string, error)) error {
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
echo "decoy" > %q
exit 1
`, decoyMarker)), 0o755); err != nil {
		t.Fatal(err)
	}
	pathCodex := filepath.Join(pathBinDir, "codex")
	if err := os.WriteFile(pathCodex, []byte(fmt.Sprintf(`#!/bin/sh
printf '%%s' "$*" > %q
read key
printf '%%s' "$key" > %q
exit 0
`, managedArgsOut, managedKeyOut)), 0o755); err != nil {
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
		authFn: func(context.Context, string, func(ParsedAgentAuthorization), func(*protocol.AgentAuthForm, string) (map[string]string, error)) error {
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
		t.Fatalf("expected PATH codex to be preferred over managed .bin/codex")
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
	am.ApplyHubConfig(protocol.RunnerConfigPayload{
		ConfigRev: 1,
		Agents: map[string]protocol.RunnerAgentConfig{
			string(protocol.AdapterAgy):    {Env: map[string]string{"CUSTOM_PROXY_URL": "http://127.0.0.1:7890"}},
			string(protocol.AdapterClaude): {Env: map[string]string{"CLAUDE_CONFIG_DIR": "/tmp/custom-claude"}},
		},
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
	if spec.Bin != fakeAgy || strings.Join(spec.Args, " ") != "acp --login --disable-telemetry" {
		t.Fatalf("expected agy acp --login --disable-telemetry, got bin=%q args=%v", spec.Bin, spec.Args)
	}
	if !strings.Contains(strings.Join(spec.ExtraEnv, "\n"), "AGY_CLI_DISABLE_AUTO_UPDATE=true") ||
		!strings.Contains(strings.Join(spec.ExtraEnv, "\n"), "CUSTOM_PROXY_URL=http://127.0.0.1:7890") {
		t.Fatalf("expected AGY_CLI_DISABLE_AUTO_UPDATE and hub env in spec.ExtraEnv, got %v", spec.ExtraEnv)
	}

	// Verify buildControlledTerminalSpec prepends "acp" and "--disable-telemetry" for single-track agy
	// even when unconfigured baseArgs is nil, and preserves hubCfg.Env for claude.
	agyTerm, ok := buildControlledTerminalSpec(protocol.AdapterAgy, fakeAgy, nil, nil, &acp.AuthMethodTerminalInline{
		Id:   "terminal-login",
		Args: []string{"--login"},
	})
	if !ok || strings.Join(agyTerm.Args, " ") != "acp --login --disable-telemetry" ||
		!strings.Contains(strings.Join(agyTerm.ExtraEnv, "\n"), "AGY_CLI_DISABLE_AUTO_UPDATE=true") {
		t.Fatalf("unexpected agy terminal spec: ok=%v spec=%+v", ok, agyTerm)
	}
	claudeTerm, ok := buildControlledTerminalSpec(protocol.AdapterClaude, "/usr/local/bin/claude-agent-acp", nil, []string{"CLAUDE_CONFIG_DIR=/tmp/custom-claude"}, &acp.AuthMethodTerminalInline{
		Id:   "claude-ai-login",
		Args: []string{"--cli"},
	})
	if !ok || strings.Join(claudeTerm.Args, " ") != "--cli auth login --claudeai" ||
		!strings.Contains(strings.Join(claudeTerm.ExtraEnv, "\n"), "CLAUDE_CONFIG_DIR=/tmp/custom-claude") {
		t.Fatalf("unexpected claude terminal spec: ok=%v spec=%+v", ok, claudeTerm)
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

	startPreRegisterSession := func(t *testing.T, pidName string, timeout, cancelGrace time.Duration, autoClose bool) (*AgentAuthManager, protocol.AgentAuthSessionView, int, chan struct{}) {
		t.Helper()
		pidFile := filepath.Join(t.TempDir(), pidName)
		script := makeSleepScript(t, pidFile)
		entered := make(chan struct{})
		release := make(chan struct{})
		var hookOnce sync.Once

		mgr := NewAgentAuthManager(AgentAuthManagerConfig{
			MachineID:       "dev-node",
			Timeout:         timeout,
			CancelGrace:     cancelGrace,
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
		if autoClose {
			t.Cleanup(mgr.Close)
		}
		s, err := mgr.Start(context.Background(), protocol.AdapterCodex, "")
		if err != nil {
			t.Fatalf("Start failed: %v", err)
		}
		<-entered
		return mgr, s, readPIDFile(t, pidFile), release
	}

	t.Run("timeout_before_register", func(t *testing.T) {
		mgr, s, pid, release := startPreRegisterSession(t, "timeout-race.pid", 200*time.Millisecond, 0, true)
		time.Sleep(260 * time.Millisecond)
		close(release)

		v := waitAuthStatus(t, mgr, s.SessionID, protocol.AdapterCodex, protocol.AgentAuthError, 3*time.Second)
		if v.ErrorCode != AuthErrTimeout {
			t.Fatalf("expected timeout error code, got %+v", v)
		}
		waitProcessDead(t, pid, 3*time.Second)
	})

	t.Run("cancel_before_register", func(t *testing.T) {
		mgr, s, pid, release := startPreRegisterSession(t, "cancel-race.pid", 15*time.Second, 0, true)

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
		mgr, _, pid, release := startPreRegisterSession(t, "close-race.pid", 15*time.Second, 0, false)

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
		mgr, s1, pid1, release := startPreRegisterSession(t, "stuck-race.pid", 15*time.Second, 120*time.Millisecond, true)

		if _, err := mgr.Start(context.Background(), protocol.AdapterCodex, ""); !errors.Is(err, ErrAgentAuthConflict) {
			t.Fatalf("expected ErrAgentAuthConflict while previous session is stuck, got %v", err)
		}

		close(release)
		waitAuthStatus(t, mgr, s1.SessionID, protocol.AdapterCodex, protocol.AgentAuthCancelled, 3*time.Second)
		waitProcessDead(t, pid1, 3*time.Second)
	})
}

type fakeACPAuthHandle struct {
	methods    []protocol.AgentAuthMethod
	terminal   map[string]CLIAuthLaunchSpec
	apiKeyMeta map[string]bool
	authFn     func(ctx context.Context, methodID string, onAuth func(ParsedAgentAuthorization), reqForm func(*protocol.AgentAuthForm, string) (map[string]string, error)) error
	closed     bool
	mu         sync.Mutex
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
func (f *fakeACPAuthHandle) UsesAPIKeyMeta(methodID string) bool {
	return f.apiKeyMeta != nil && f.apiKeyMeta[methodID]
}
func (f *fakeACPAuthHandle) Authenticate(ctx context.Context, methodID string, onAuth func(ParsedAgentAuthorization), reqForm func(*protocol.AgentAuthForm, string) (map[string]string, error)) error {
	return f.authFn(ctx, methodID, onAuth, reqForm)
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
		authFn: func(ctx context.Context, methodID string, onAuth func(ParsedAgentAuthorization), reqForm func(*protocol.AgentAuthForm, string) (map[string]string, error)) error {
			selectedMethod = methodID
			onAuth(ParsedAgentAuthorization{
				AuthorizationURL: "https://accounts.google.com/o/oauth2/v2/auth?client_id=demo&response_type=code&state=s1",
				UserCode:         "AGY1-2345",
			})
			vals, err := reqForm(&protocol.AgentAuthForm{
				Title: "Token Login",
				Fields: []protocol.AgentAuthFormField{{
					ID:       "token",
					Type:     protocol.AgentAuthFieldSecret,
					Label:    "Token",
					Required: true,
				}},
			}, "Enter token")
			if err != nil {
				return err
			}
			submittedSecret = vals["token"]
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
	inView := waitAuthStatus(t, mgr, startView.SessionID, protocol.AdapterAgy, protocol.AgentAuthInputRequired, 5*time.Second)
	if inView.AuthorizationURL == "" || inView.UserCode != "AGY1-2345" || inView.Form == nil || len(inView.Form.Fields) != 1 {
		t.Fatalf("expected AuthorizationURL + UserCode + Form preserved on input_required, got %+v", inView)
	}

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

func TestAgentAuth5AdapterElicitationAndTerminalFailFast(t *testing.T) {
	t.Parallel()

	// 1. Codex URL elicitation extracts userCode from Meta and Message.
	metaWithNestedCode, _ := acp.NewMeta(map[string]any{
		"codex": map[string]any{"userCode": "META-9988"},
	})
	var gotAuth []ParsedAgentAuthorization
	client := &acpAuthClient{adapter: protocol.AdapterCodex}
	client.setCallbacks("chat-gpt-device-code", func(p ParsedAgentAuthorization) {
		gotAuth = append(gotAuth, p)
	}, nil)

	resp1, err := client.CreateElicitation(context.Background(), acp.CreateElicitationRequest{
		Url: &acp.CreateElicitationUrl{
			Url:     "https://auth.openai.com/codex/device",
			Message: "Sign in to ChatGPT and enter this code: DQGR-SB46E (expires in 15 minutes)",
		},
	})
	if err != nil || resp1.Accept == nil || len(gotAuth) != 1 || gotAuth[0].UserCode != "DQGR-SB46E" || gotAuth[0].ExpiresInSeconds != 900 {
		t.Fatalf("expected Codex message userCode extraction, got resp=%+v auth=%+v err=%v", resp1, gotAuth, err)
	}
	resp2, err := client.CreateElicitation(context.Background(), acp.CreateElicitationRequest{
		Url: &acp.CreateElicitationUrl{
			Url:  "https://auth.openai.com/codex/device",
			Meta: metaWithNestedCode,
		},
	})
	if err != nil || resp2.Accept == nil || len(gotAuth) != 2 || gotAuth[1].UserCode != "META-9988" {
		t.Fatalf("expected Codex meta userCode extraction, got resp=%+v auth=%+v err=%v", resp2, gotAuth, err)
	}

	// 2. Pi simultaneous loopback URL + multi-field Form elicitation (text, secret, select via oneOf/enum).
	piClient := &acpAuthClient{adapter: protocol.AdapterPi}
	var gotPiURL ParsedAgentAuthorization
	var gotPiForm *protocol.AgentAuthForm
	piClient.setCallbacks("oauth:anthropic", func(p ParsedAgentAuthorization) {
		gotPiURL = p
	}, func(form *protocol.AgentAuthForm, _ string) (map[string]string, error) {
		gotPiForm = form
		return map[string]string{
			"provider": "anthropic",
			"region":   "us",
			"code":     "pi-code-123#state",
			"label":    "work",
		}, nil
	})
	urlResp, _ := piClient.CreateElicitation(context.Background(), acp.CreateElicitationRequest{
		Url: &acp.CreateElicitationUrl{
			Url:     "http://127.0.0.1:43210/deadbeef0123",
			Message: "Complete OAuth in browser",
		},
	})
	if urlResp.Accept == nil || gotPiURL.AuthorizationURL != "http://127.0.0.1:43210/deadbeef0123" || !gotPiURL.FromACPElicitation {
		t.Fatalf("expected Pi loopback URL elicitation accepted, got resp=%+v auth=%+v", urlResp, gotPiURL)
	}
	codeTitle := "Authorization Code"
	secretMeta, _ := acp.NewMeta(map[string]any{"secret": true})
	formResp, err := piClient.CreateElicitation(context.Background(), acp.CreateElicitationRequest{
		Form: &acp.CreateElicitationForm{
			Message: "Paste authorization code and pick workspace",
			RequestedSchema: acp.ElicitationSchema{
				Required: []string{"provider", "code"},
				Properties: map[string]acp.ElicitationPropertySchema{
					"provider": {String: &acp.ElicitationPropertySchemaString{
						Type:  "string",
						OneOf: []acp.EnumOption{{Const: "anthropic", Title: "Anthropic"}, {Const: "openai", Title: "OpenAI"}},
					}},
					"region": {String: &acp.ElicitationPropertySchemaString{
						Type: "string",
						Enum: []string{"us", "eu"},
					}},
					"code": {String: &acp.ElicitationPropertySchemaString{
						Type:  "string",
						Title: &codeTitle,
						Meta:  secretMeta,
					}},
					"label": {String: &acp.ElicitationPropertySchemaString{
						Type: "string",
					}},
				},
			},
		},
	})
	if err != nil || formResp.Accept == nil || gotPiForm == nil || len(gotPiForm.Fields) != 4 {
		t.Fatalf("expected Pi 4-field form accepted, got resp=%+v form=%+v err=%v", formResp, gotPiForm, err)
	}
	fieldByID := map[string]protocol.AgentAuthFormField{}
	for _, f := range gotPiForm.Fields {
		fieldByID[f.ID] = f
	}
	if fieldByID["provider"].Type != protocol.AgentAuthFieldSelect || len(fieldByID["provider"].Options) != 2 ||
		fieldByID["region"].Type != protocol.AgentAuthFieldSelect || len(fieldByID["region"].Options) != 2 ||
		fieldByID["code"].Type != protocol.AgentAuthFieldSecret || !fieldByID["code"].Required ||
		fieldByID["label"].Type != protocol.AgentAuthFieldText {
		t.Fatalf("unexpected converted AgentAuthForm fields: %+v", fieldByID)
	}
	if formResp.Accept.Content["code"].String == nil || *formResp.Accept.Content["code"].String != "pi-code-123#state" ||
		formResp.Accept.Content["provider"].String == nil || *formResp.Accept.Content["provider"].String != "anthropic" {
		t.Fatalf("unexpected accepted elicitation content: %+v", formResp.Accept.Content)
	}

	// 2b. Pi form-level `_meta.pi.auth.secret` (field name "value", title "Enter PIN") maps to secret and suppresses default.
	piFormMeta, _ := acp.NewMeta(map[string]any{
		"pi": map[string]any{
			"auth": map[string]any{"secret": true},
		},
	})
	pinTitle := "Enter PIN"
	pinDefault := "000000"
	pinForm, ok := buildAgentAuthFormFromSchema(&acp.CreateElicitationForm{
		Meta:    piFormMeta,
		Message: "Enter PIN",
		RequestedSchema: acp.ElicitationSchema{
			Required: []string{"value"},
			Properties: map[string]acp.ElicitationPropertySchema{
				"value": {String: &acp.ElicitationPropertySchemaString{
					Type:    "string",
					Title:   &pinTitle,
					Default: &pinDefault,
				}},
			},
		},
	})
	if !ok || pinForm == nil || len(pinForm.Fields) != 1 ||
		pinForm.Fields[0].Type != protocol.AgentAuthFieldSecret ||
		pinForm.Fields[0].DefaultValue != "" {
		t.Fatalf("expected form-level _meta.pi.auth.secret to map value field to secret with empty default, got ok=%v form=%+v", ok, pinForm)
	}

	// 3. OpenCode & Pi fail fast with auth_terminal_required when ACP returns zero usable agent methods.
	for _, adp := range []protocol.Adapter{protocol.AdapterOpenCode, protocol.AdapterPi} {
		if supportsControlledTerminalAuth(adp) {
			t.Fatalf("expected TUI terminal auth disabled for %s", adp)
		}
		am := NewAgentManager(AgentManagerConfig{DataDir: t.TempDir()})
		mgr := NewAgentAuthManager(AgentAuthManagerConfig{
			MachineID:       "dev-node",
			AgentMgr:        am,
			Timeout:         5 * time.Second,
			OnAuthenticated: readyReprobeFn,
			ProbeACPFn: func(context.Context, protocol.Adapter) (ACPAuthHandle, error) {
				return nil, errors.New("acp bridge advertised no usable auth methods")
			},
		})
		startView, err := mgr.Start(context.Background(), adp, "")
		if err != nil {
			mgr.Close()
			t.Fatalf("Start(%s) failed: %v", adp, err)
		}
		errView := waitAuthStatus(t, mgr, startView.SessionID, adp, protocol.AgentAuthError, 3*time.Second)
		mgr.Close()
		if errView.ErrorCode != AuthErrTerminalRequired {
			t.Fatalf("%s: expected %s, got %+v", adp, AuthErrTerminalRequired, errView)
		}
	}

	// 4. ACP _meta["api-key"] detection and dual-key builder for Agy, Codex api-key, and Pi api-key:<provider>.
	metaAPIKey, _ := acp.NewMeta(map[string]any{"api-key": map[string]any{}})
	if !isACPAPIKeyMetaMethod(&acp.AuthMethodAgent{Id: "api-key"}) ||
		!isACPAPIKeyMetaMethod(&acp.AuthMethodAgent{Id: "api-key:anthropic"}) ||
		!isACPAPIKeyMetaMethod(&acp.AuthMethodAgent{Id: "gemini-api-key"}) ||
		!isACPAPIKeyMetaMethod(&acp.AuthMethodAgent{Id: "custom-api-key"}) ||
		!isACPAPIKeyMetaMethod(&acp.AuthMethodAgent{Id: "custom-key", Meta: metaAPIKey}) ||
		isACPAPIKeyMetaMethod(&acp.AuthMethodAgent{Id: "openai-api-key"}) ||
		isACPAPIKeyMetaMethod(&acp.AuthMethodAgent{Id: "codex-api-key"}) {
		t.Fatalf("unexpected isACPAPIKeyMetaMethod classification")
	}
	builtMeta, err := buildAPIKeyAuthMeta("sk-test-123")
	if err != nil {
		t.Fatalf("buildAPIKeyAuthMeta: %v", err)
	}
	var payload map[string]string
	var topAPIKey string
	if err := builtMeta.Get("api-key", &payload); err != nil || payload["apiKey"] != "sk-test-123" {
		t.Fatalf("unexpected _meta['api-key'] payload: %+v err=%v", payload, err)
	}
	if err := builtMeta.Get("apiKey", &topAPIKey); err != nil || topAPIKey != "sk-test-123" {
		t.Fatalf("unexpected top-level _meta['apiKey']: %q err=%v", topAPIKey, err)
	}
}

func TestAgentAuthWebClosureNormalizationAndRouting(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("shell script test requires unix")
	}

	// 1. Per-adapter filtering, dedup, ordering, and localization invariants.
	agyBoth := normalizeACPAuthMethods(protocol.AdapterAgy, []protocol.AgentAuthMethod{
		{ID: "agent-platform", Name: "Agent Platform", Kind: "acp"},
		{ID: "gemini-api-key", Name: "Gemini API Key", Kind: "api_key"},
		{ID: "oauth-personal", Name: "OAuth Personal", Kind: "acp"},
		{ID: "terminal-login", Name: "Terminal Login", Kind: "terminal"},
	}, nil)
	if len(agyBoth) != 2 || agyBoth[0].ID != "terminal-login" || agyBoth[0].Name != "Google 账号登录" ||
		agyBoth[1].ID != "gemini-api-key" || agyBoth[1].Name != "Gemini API Key" {
		t.Fatalf("unexpected agy normalized methods: %+v", agyBoth)
	}
	agyOnlyOAuth := normalizeACPAuthMethods(protocol.AdapterAgy, []protocol.AgentAuthMethod{
		{ID: "gemini-api-key", Name: "Gemini API Key", Kind: "api_key"},
		{ID: "oauth-personal", Name: "OAuth Personal", Kind: "acp"},
	}, nil)
	if len(agyOnlyOAuth) != 2 || agyOnlyOAuth[0].ID != "oauth-personal" || agyOnlyOAuth[0].Kind != "terminal" {
		t.Fatalf("unexpected agy oauth-personal-only methods: %+v", agyOnlyOAuth)
	}
	codexNorm := normalizeACPAuthMethods(protocol.AdapterCodex, []protocol.AgentAuthMethod{
		{ID: "api-key", Name: "API Key", Kind: "api_key"},
		{ID: "chat-gpt", Name: "ChatGPT", Kind: "acp"},
		{ID: "chat-gpt-device-code", Name: "Device Code", Kind: "acp"},
	}, nil)
	if len(codexNorm) != 2 || codexNorm[0].ID != "chat-gpt-device-code" || codexNorm[0].Kind != "device_code" ||
		codexNorm[0].Name != "ChatGPT 账号登录（设备码）" || codexNorm[1].Name != "OpenAI API Key" {
		t.Fatalf("unexpected codex normalized methods: %+v", codexNorm)
	}
	claudeNorm := normalizeACPAuthMethods(protocol.AdapterClaude, []protocol.AgentAuthMethod{
		{ID: "claude-ai-login", Name: "Claude", Kind: "terminal"},
		{ID: "console-login", Name: "Console", Kind: "terminal"},
	}, nil)
	if claudeNorm[0].Name != "Claude 订阅账号（Pro / Max / Team）" || claudeNorm[1].Name != "Anthropic Console 账号" {
		t.Fatalf("unexpected claude localized methods: %+v", claudeNorm)
	}
	piNorm := normalizeACPAuthMethods(protocol.AdapterPi, []protocol.AgentAuthMethod{
		{ID: "pi-terminal-login", Name: "Terminal", Kind: "acp"},
		{ID: "term-only", Name: "TUI", Kind: "terminal"},
		{ID: "oauth:anthropic", Name: "Sign in with Anthropic", Kind: "acp"},
		{ID: "api-key:minimax", Name: "MiniMax API key", Kind: "api_key"},
		{ID: "api-key:openai", Name: "OpenAI API key", Kind: "api_key"},
		{ID: "custom", Name: "OAuth Browser", Kind: "acp"},
	}, nil)
	if len(piNorm) != 4 || piNorm[0].Name != "Anthropic 账号登录" || piNorm[1].Name != "MiniMax 海外站 API Key (minimax.io)" || piNorm[2].Name != "OpenAI API Key" || piNorm[3].Name != "OAuth Browser" {
		t.Fatalf("unexpected pi normalized methods: %+v", piNorm)
	}
	apiKeyMeta := map[string]acpAPIKeyMethodInfo{"api-key:minimax": {Name: piNorm[1].Name, Description: piNorm[1].Description}}
	aug := augmentPiDomesticAPIKeyMethods(piNorm, apiKeyMeta)
	if len(aug) != 9 || aug[1].ID != "api-key:minimax-cn" || aug[1].Name != "MiniMax 国内站 API Key (minimaxi.com)" || aug[2].ID != "api-key:minimax" || aug[3].ID != "api-key:zai-coding-cn" || aug[4].ID != "api-key:moonshotai-cn" || aug[5].ID != "api-key:qwen-token-plan-cn" || aug[6].ID != "api-key:qwen-token-plan-individual-cn" || aug[7].ID != "api-key:openai" {
		t.Fatalf("unexpected augmented pi methods: %+v", aug)
	}
	for _, id := range []string{"api-key:minimax-cn", "api-key:zai-coding-cn", "api-key:moonshotai-cn", "api-key:qwen-token-plan-cn", "api-key:qwen-token-plan-individual-cn"} {
		if _, ok := apiKeyMeta[id]; !ok {
			t.Fatalf("synthesized %s missing from apiKeyMethods", id)
		}
	}
	if oauthOnly := augmentPiDomesticAPIKeyMethods([]protocol.AgentAuthMethod{{ID: "oauth:anthropic", Name: "Anthropic"}}, map[string]acpAPIKeyMethodInfo{}); len(oauthOnly) != 1 {
		t.Fatalf("expected no domestic synthesis without api-key:* methods, got %+v", oauthOnly)
	}
	if noDup := augmentPiDomesticAPIKeyMethods(aug, apiKeyMeta); len(noDup) != len(aug) {
		t.Fatalf("expected idempotent domestic synthesis without duplicates, got %d vs %d", len(noDup), len(aug))
	}

	// 2. Routing: Agy oauth-personal and Codex chat-gpt-device-code/chat-gpt never invoke ACP Authenticate.
	noopBin := filepath.Join(t.TempDir(), "noop.sh")
	if err := os.WriteFile(noopBin, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, reqMethod, wantCLI string
		adp                      protocol.Adapter
		methods                  []protocol.AgentAuthMethod
	}{
		{"agy_try_oauth_personal", "", "agy_login", protocol.AdapterAgy, []protocol.AgentAuthMethod{{ID: "oauth-personal", Name: "OAuth", Kind: "acp"}}},
		{"agy_direct_oauth_personal", "oauth-personal", "agy_login", protocol.AdapterAgy, nil},
		{"codex_try_device_code", "", "codex_device_auth", protocol.AdapterCodex, []protocol.AgentAuthMethod{{ID: "chat-gpt-device-code", Name: "Device", Kind: "acp"}}},
		{"codex_direct_chatgpt", "chat-gpt", "codex_device_auth", protocol.AdapterCodex, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			acpCalled := false
			var gotCLIMethod string
			mgr := NewAgentAuthManager(AgentAuthManagerConfig{
				MachineID: "dev-node", Timeout: 10 * time.Second, OnAuthenticated: readyReprobeFn,
				ProbeACPFn: func(context.Context, protocol.Adapter) (ACPAuthHandle, error) {
					return &fakeACPAuthHandle{
						methods: tc.methods,
						authFn: func(context.Context, string, func(ParsedAgentAuthorization), func(*protocol.AgentAuthForm, string) (map[string]string, error)) error {
							acpCalled = true
							return errors.New("must not call ACP Authenticate")
						},
					}, nil
				},
				ResolveCLILoginFn: func(_ protocol.Adapter, m string) (CLIAuthLaunchSpec, error) {
					gotCLIMethod = m
					return CLIAuthLaunchSpec{Bin: noopBin, MethodID: m}, nil
				},
			})
			defer mgr.Close()
			s, err := mgr.Start(context.Background(), tc.adp, tc.reqMethod)
			if err != nil {
				t.Fatalf("Start failed: %v", err)
			}
			waitAuthStatus(t, mgr, s.SessionID, tc.adp, protocol.AgentAuthAuthenticated, 5*time.Second)
			if acpCalled || gotCLIMethod != tc.wantCLI {
				t.Fatalf("acpCalled=%v gotCLIMethod=%q want=%q", acpCalled, gotCLIMethod, tc.wantCLI)
			}
		})
	}

	// 3. Pi exposing only pi-terminal-login falls through to auth_terminal_required.
	am := NewAgentManager(AgentManagerConfig{DataDir: t.TempDir()})
	piMgr := NewAgentAuthManager(AgentAuthManagerConfig{
		MachineID: "dev-node", AgentMgr: am, Timeout: 5 * time.Second, OnAuthenticated: readyReprobeFn,
		ProbeACPFn: func(context.Context, protocol.Adapter) (ACPAuthHandle, error) {
			return &fakeACPAuthHandle{methods: []protocol.AgentAuthMethod{{ID: "pi-terminal-login", Name: "Terminal", Kind: "acp"}}}, nil
		},
	})
	defer piMgr.Close()
	if s, err := piMgr.Start(context.Background(), protocol.AdapterPi, ""); err != nil {
		t.Fatalf("Start(pi) failed: %v", err)
	} else if v := waitAuthStatus(t, piMgr, s.SessionID, protocol.AdapterPi, protocol.AgentAuthError, 3*time.Second); v.ErrorCode != AuthErrTerminalRequired {
		t.Fatalf("expected %s for pi-terminal-login only, got %+v", AuthErrTerminalRequired, v)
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
