package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	acp "github.com/coder/acp-go-sdk"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/testutil"
)

func TestSanitizeAuthOutputTailAndDeviceCodeFlow(t *testing.T) {
	t.Parallel()

	raw := strings.Join([]string{
		"\x1b[32mline 1 ignored because over 6 lines\x1b[0m",
		"line 2 also dropped",
		"\x1b[31mCookie: sid=COOKIE_SECRET_999; raw=ABC\x1b[0m",
		"Authorization: Bearer super_secret_bearer_token_12345",
		"Open https://user:pass@example.com/oauth/authorize?code=SECRET_OAUTH_CODE_98765&state=xyz#frag",
		"Device code: ABC-12345 (also api_key=sk-ant-secret1234567890)",
		"callback code=super_long_callback_code_value_999",
		"Error: failed to exchange token=secret_token_9999",
	}, "\n")

	tail := SanitizeAuthOutputTail(raw)
	lines := strings.Split(tail, "\n")
	if len(lines) > protocol.MaxAuthOutputTailLines {
		t.Fatalf("expected <= %d lines, got %d: %q", protocol.MaxAuthOutputTailLines, len(lines), tail)
	}
	if utf8.RuneCountInString(tail) > protocol.MaxAuthOutputTailRunes {
		t.Fatalf("expected <= %d runes, got %d", protocol.MaxAuthOutputTailRunes, utf8.RuneCountInString(tail))
	}
	for _, secret := range []string{
		"COOKIE_SECRET_999",
		"super_secret_bearer_token_12345",
		"user:pass",
		"SECRET_OAUTH_CODE_98765",
		"state=xyz",
		"#frag",
		"sk-ant-secret1234567890",
		"super_long_callback_code_value_999",
		"secret_token_9999",
		"\x1b[",
	} {
		if strings.Contains(tail, secret) {
			t.Fatalf("expected %q redacted from outputTail, got:\n%s", secret, tail)
		}
	}
	for _, keep := range []string{
		"https://example.com/oauth/authorize",
		"ABC-12345",
	} {
		if !strings.Contains(tail, keep) {
			t.Fatalf("expected %q preserved in outputTail, got:\n%s", keep, tail)
		}
	}

	// Verify 3-char segment device code parsing matches Hub's {3,8} rule.
	parser := NewAgentAuthOutputParser(protocol.AdapterCodex, "codex_device_auth", false)
	parsed, ok := parser.Push("Visit https://auth.openai.com/codex/device\nEnter code: ABC-1234\nExpires in 15 minutes\n")
	if !ok || parsed == nil || parsed.UserCode != "ABC-1234" || parsed.ExpiresInSeconds != 900 {
		t.Fatalf("expected 3-char segment device code parsed, got ok=%v parsed=%+v", ok, parsed)
	}

	// Verify CLI auth flow preserves UserCode across later code-less output chunks,
	// does not leak chunk-split secrets mid-line, and exposes sanitized OutputTail on exit 1.
	if runtime.GOOS == "windows" {
		return
	}
	scriptPath := filepath.Join(t.TempDir(), "codex-device-fail.sh")
	script := `#!/bin/sh
printf 'Visit https://auth.openai.com/codex/device\n'
printf 'Enter one-time code: XYZ-9876\n'
printf 'MINIMAX_API_' >&2
sleep 0.05
printf 'KEY=dummy_split_secret_9999\n' >&2
printf '{"apiKey":"dummy_json_secret_8888"}\n' >&2
printf 'Callback antigravity://oauth-callback?code=split_cb_secret_7777\n' >&2
printf 'Authorization: Bearer leaked_bearer_token_11111\n' >&2
printf 'Still waiting... remote error 403 at https://auth.openai.com/codex/device?token=secret999\n' >&2
exit 1
`
	if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var authViews []protocol.AgentAuthSessionView
	mgr := NewAgentAuthManager(AgentAuthManagerConfig{
		MachineID: "dev-node",
		Timeout:   10 * time.Second,
		OnUpdate: func(v protocol.AgentAuthSessionView) {
			mu.Lock()
			authViews = append(authViews, v)
			mu.Unlock()
		},
		ProbeACPFn: func(context.Context, protocol.Adapter) (ACPAuthHandle, error) {
			return nil, errors.New("skip acp")
		},
		ResolveCLILoginFn: func(protocol.Adapter, string) (CLIAuthLaunchSpec, error) {
			return CLIAuthLaunchSpec{Bin: scriptPath, MethodID: "codex_device_auth"}, nil
		},
	})
	defer mgr.Close()

	startView, err := mgr.Start(context.Background(), protocol.AdapterCodex, "codex_device_auth")
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	errView := waitAuthStatus(t, mgr, startView.SessionID, protocol.AdapterCodex, protocol.AgentAuthError, 5*time.Second)
	if errView.ErrorCode != AuthErrProcessFailed {
		t.Fatalf("expected process failed error, got %+v", errView)
	}
	if !strings.Contains(errView.OutputTail, "https://auth.openai.com/codex/device") || !strings.Contains(errView.OutputTail, "antigravity://oauth-callback") {
		t.Fatalf("expected sanitized OutputTail on failure, got %q", errView.OutputTail)
	}
	mu.Lock()
	allViews := append([]protocol.AgentAuthSessionView{errView}, authViews...)
	mu.Unlock()
	for _, v := range allViews {
		for _, secret := range []string{"dummy_split_secret_9999", "dummy_json_secret_8888", "split_cb_secret_7777", "leaked_bearer_token_11111", "secret999"} {
			if strings.Contains(v.OutputTail, secret) {
				t.Fatalf("secret %q leaked into OutputTail view %+v", secret, v)
			}
		}
	}
	mu.Lock()
	sawCode := false
	for _, v := range authViews {
		if v.Status == protocol.AgentAuthAuthorization && v.UserCode == "XYZ-9876" {
			sawCode = true
		}
		if v.Status == protocol.AgentAuthAuthorization && sawCode && v.UserCode == "" {
			mu.Unlock()
			t.Fatalf("UserCode was clobbered by a later chunk: %+v", v)
		}
	}
	mu.Unlock()
	if !sawCode {
		t.Fatalf("expected Authorization view with UserCode=XYZ-9876")
	}

	// Verify ACP stderr stream line-buffering: partial chunks never emit unclosed secrets while open,
	// complete lines redact cleanly, and stream EOF flushes and redacts trailing unclosed JSON fields.
	pr, pw := io.Pipe()
	h := &realACPAuthHandle{stderrTail: newBoundedTailBuffer(maxAgentAuthOutputBufferBytes)}
	doneStderr := make(chan struct{})
	go func() {
		defer close(doneStderr)
		consumeACPAuthStderr(pr, h.stderrTail, nil, nil)
	}()

	if _, err := io.WriteString(pw, `{"apiKey":"dum`); err != nil {
		t.Fatal(err)
	}
	// Give the reader goroutine a moment to consume chunk 1, then write a sentinel complete line
	// only after checking that the partial chunk stays hidden.
	if got := h.OutputTail(); strings.Contains(got, "dum") || got != "" {
		t.Fatalf("expected partial ACP stderr chunk hidden before newline, got %q", got)
	}
	if _, err := io.WriteString(pw, "my12345678\"}\n{\"token\":\"unclosed_acp_secret_777"); err != nil {
		t.Fatal(err)
	}
	// Wait deterministically until the completed first line is visible in stderrTail.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(h.OutputTail(), `"apiKey":"[REDACTED]"`) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	midTail := h.OutputTail()
	if !strings.Contains(midTail, `"apiKey":"[REDACTED]"`) || strings.Contains(midTail, "dummy12345678") || strings.Contains(midTail, "unclosed_acp_secret_777") {
		t.Fatalf("unexpected mid-stream ACP OutputTail: %q", midTail)
	}
	_ = pw.Close()
	<-doneStderr
	finalACPTail := h.OutputTail()
	if !strings.Contains(finalACPTail, `"token":"[REDACTED]`) || strings.Contains(finalACPTail, "unclosed_acp_secret_777") || strings.Contains(finalACPTail, "dummy12345678") {
		t.Fatalf("unexpected flushed ACP OutputTail on close: %q", finalACPTail)
	}
}

func TestAuthSessionTimeoutRelaxationAndCodexCLIBinPriority(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		base     time.Duration
		methodID string
		parsed   *ParsedAgentAuthorization
		want     time.Duration
	}{
		{"plain_short_test_timeout", 200 * time.Millisecond, "", nil, 200 * time.Millisecond},
		{"expires_120s_clamped_to_5m", 5 * time.Minute, "claude-ai-login", &ParsedAgentAuthorization{ExpiresInSeconds: 120}, 5 * time.Minute},
		{"expires_900s_relaxed_to_15m", 5 * time.Minute, "codex_device_auth", &ParsedAgentAuthorization{ExpiresInSeconds: 900}, 15 * time.Minute},
		{"expires_3600s_capped_at_15m", 5 * time.Minute, "codex_device_auth", &ParsedAgentAuthorization{ExpiresInSeconds: 3600}, 15 * time.Minute},
		{"device_method_without_expires_15m", 5 * time.Minute, "chat-gpt-device-code", nil, 15 * time.Minute},
		{"parsed_user_code_without_expires_15m", 5 * time.Minute, "oauth", &ParsedAgentAuthorization{UserCode: "ABCD-1234"}, 15 * time.Minute},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := effectiveAuthSessionTimeout(tc.base, tc.methodID, tc.parsed); got != tc.want {
				t.Fatalf("effectiveAuthSessionTimeout(%v, %q, %+v) = %v, want %v", tc.base, tc.methodID, tc.parsed, got, tc.want)
			}
		})
	}

	if runtime.GOOS == "windows" {
		return
	}
	dir := testutil.TempDir(t)
	sysBinDir := filepath.Join(dir, "sysbin")
	managedBinDir := filepath.Join(dir, "data", "acp-adapters", "node_modules", ".bin")
	customBinDir := filepath.Join(dir, "custom")
	for _, d := range []string{sysBinDir, managedBinDir, customBinDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeExec := func(p string) string {
		if err := os.WriteFile(p, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		return p
	}
	managedCodex := writeExec(filepath.Join(managedBinDir, "codex"))
	sysCodex := writeExec(filepath.Join(sysBinDir, "codex"))
	customCodex := writeExec(filepath.Join(customBinDir, "codex-custom"))

	am := &AgentManager{
		cfg:        AgentManagerConfig{DataDir: filepath.Join(dir, "data")},
		mergedPATH: sysBinDir + string(os.PathListSeparator) + managedBinDir,
		hubConfigs: map[string]protocol.RunnerAgentConfig{},
		probes:     map[protocol.Adapter]protocol.AgentProbe{},
		capCache:   map[string]cachedAgentCaps{},
	}
	authMgr := NewAgentAuthManager(AgentAuthManagerConfig{MachineID: "dev-node", AgentMgr: am})
	defer authMgr.Close()

	// 1. Explicit hub MainCLIBin wins over system PATH and managed bin.
	am.hubConfigs[string(protocol.AdapterCodex)] = protocol.RunnerAgentConfig{MainCLIBin: customCodex}
	if got := authMgr.resolveCodexCLIBin(); got != customCodex {
		t.Fatalf("expected explicit mainCliBin %q, got %q", customCodex, got)
	}
	// 2. Without explicit MainCLIBin, system PATH wins over managed bin.
	am.hubConfigs[string(protocol.AdapterCodex)] = protocol.RunnerAgentConfig{}
	if got := authMgr.resolveCodexCLIBin(); got != sysCodex {
		t.Fatalf("expected system PATH codex %q before managed %q, got %q", sysCodex, managedCodex, got)
	}
	// 3. When system PATH lacks codex, falls back to managed adapter bin.
	am.mergedPATH = managedBinDir
	if got := authMgr.resolveCodexCLIBin(); got != managedCodex {
		t.Fatalf("expected managed fallback codex %q, got %q", managedCodex, got)
	}
}

func TestPiDomesticMethodOrderAuthProvidersAndNativeLogout(t *testing.T) {
	t.Parallel()

	// 1. Domestic MiniMax CN strictly precedes overseas MiniMax, and both Qwen Coding Plan variants are synthesized.
	base := []protocol.AgentAuthMethod{
		{ID: "oauth:anthropic", Name: "Anthropic 账号登录", Kind: "acp"},
		localizePiAuthMethod(protocol.AgentAuthMethod{ID: "api-key:minimax", Name: "MiniMax API key", Kind: "api_key"}),
		{ID: "api-key:openai", Name: "OpenAI API Key", Kind: "api_key"},
	}
	meta := map[string]acpAPIKeyMethodInfo{}
	aug := augmentPiDomesticAPIKeyMethods(base, meta)
	idxOf := func(list []protocol.AgentAuthMethod, id string) int {
		for i, m := range list {
			if m.ID == id {
				return i
			}
		}
		return -1
	}
	cnIdx := idxOf(aug, "api-key:minimax-cn")
	intlIdx := idxOf(aug, "api-key:minimax")
	if cnIdx < 0 || intlIdx < 0 || cnIdx >= intlIdx {
		t.Fatalf("expected api-key:minimax-cn before api-key:minimax, got cn=%d intl=%d (%+v)", cnIdx, intlIdx, aug)
	}
	qTeamIdx := idxOf(aug, "api-key:qwen-token-plan-cn")
	qIndIdx := idxOf(aug, "api-key:qwen-token-plan-individual-cn")
	if qTeamIdx < 0 || aug[qTeamIdx].Name != "通义千问 Coding Plan 团队版 API Key" {
		t.Fatalf("unexpected qwen team entry: %+v", aug)
	}
	if qIndIdx < 0 || aug[qIndIdx].Name != "通义千问 Coding Plan 个人版 API Key" {
		t.Fatalf("unexpected qwen individual entry: %+v", aug)
	}
	if _, ok := meta["api-key:qwen-token-plan-individual-cn"]; !ok {
		t.Fatalf("expected synthesized qwen individual in apiKeyMethods")
	}
	// Reordering also applies when pi-acp already advertised both in overseas-first order.
	prePresent := []protocol.AgentAuthMethod{
		{ID: "api-key:minimax", Name: "MiniMax 海外站 API Key (minimax.io)", Kind: "api_key"},
		{ID: "api-key:minimax-cn", Name: "MiniMax 国内站 API Key (minimaxi.com)", Kind: "api_key"},
	}
	reordered := augmentPiDomesticAPIKeyMethods(prePresent, map[string]acpAPIKeyMethodInfo{})
	if idxOf(reordered, "api-key:minimax-cn") >= idxOf(reordered, "api-key:minimax") {
		t.Fatalf("expected minimax-cn reordered before minimax: %+v", reordered)
	}
	// Idempotency.
	if again := augmentPiDomesticAPIKeyMethods(aug, meta); !slices.Equal(again, aug) {
		t.Fatalf("augmentPiDomesticAPIKeyMethods not idempotent:\nfirst=%+v\nagain=%+v", aug, again)
	}

	// 2. Real fake pi-acp bridge emitting _auth/status_update and supporting native ACP "logout".
	if runtime.GOOS == "windows" {
		return
	}
	dir := testutil.TempDir(t)
	logoutLog := filepath.Join(dir, "logout-reqs.jsonl")
	fakePiACP := filepath.Join(dir, "pi-acp")
	bridgeScript := fmt.Sprintf(`#!/bin/sh
while IFS= read -r line; do
  id=$(printf '%%s' "$line" | /usr/bin/sed -n 's/.*"id":\([0-9]*\).*/\1/p')
  case "$line" in
    *'"method":"initialize"'*)
      printf '{"jsonrpc":"2.0","id":%%s,"result":{"protocolVersion":1,"agentCapabilities":{"auth":{"logout":{}},"_meta":{"authStatus":{}}},"agentInfo":{"name":"pi-acp","version":"0.3.6"}}}\n' "$id"
      printf '{"jsonrpc":"2.0","method":"_auth/status_update","params":{"authStatus":{"kind":"authenticated","label":"2 providers","providers":[{"providerId":"minimax","name":"MiniMax","kind":"api_key","label":"API Key"},{"providerId":"openai","name":"OpenAI","kind":"environment","label":"OPENAI_API_KEY"}]}}}\n'
      ;;
    *'"method":"session/new"'*)
      printf '{"jsonrpc":"2.0","id":%%s,"result":{"sessionId":"pi-sess-1","configOptions":[{"id":"model","name":"Model","type":"select","category":"model","currentValue":"minimax/MiniMax-M2","options":[{"value":"minimax/MiniMax-M2","name":"MiniMax M2"}]}]}}\n' "$id"
      ;;
    *'"method":"logout"'*)
      printf '%%s\n' "$line" >> %q
      case "$line" in
        *'"provider":"minimax"'*)
          printf '{"jsonrpc":"2.0","id":%%s,"result":{"_meta":{"pi":{"logout":{"cleared":["minimax"]},"authStatus":{"kind":"authenticated","label":"1 provider","providers":[{"providerId":"openai","name":"OpenAI","kind":"environment","label":"OPENAI_API_KEY"}]}}}}}\n' "$id"
          ;;
        *'"all":true'*)
          printf '{"jsonrpc":"2.0","id":%%s,"result":{"_meta":{"pi":{"logout":{"cleared":["minimax","anthropic"]},"authStatus":{"kind":"none","label":"Not logged in","providers":[]}}}}}\n' "$id"
          ;;
        *)
          printf '{"jsonrpc":"2.0","id":%%s,"error":{"code":-32602,"message":"missing logout scope"}}\n' "$id"
          ;;
      esac
      ;;
  esac
done
`, logoutLog)
	if err := os.WriteFile(fakePiACP, []byte(bridgeScript), 0o755); err != nil {
		t.Fatal(err)
	}

	am := &AgentManager{
		cfg:               AgentManagerConfig{DataDir: dir, RunnerVersion: "0.3.30"},
		mergedPATH:        dir,
		hubConfigs:        map[string]protocol.RunnerAgentConfig{},
		probes:            map[protocol.Adapter]protocol.AgentProbe{},
		capCache:          map[string]cachedAgentCaps{},
		unavailableModels: map[protocol.Adapter]map[string]string{},
	}

	probe := am.ProbeOne(context.Background(), protocol.AdapterPi)
	if probe.State != protocol.AgentStateReady || len(probe.AuthProviders) != 2 {
		t.Fatalf("expected pi probe ready with 2 authProviders, got %+v", probe)
	}
	if probe.AuthProviders[0].ProviderID != "minimax" || !probe.AuthProviders[0].Removable || probe.AuthProviders[0].Kind != "api_key" {
		t.Fatalf("expected removable api_key provider minimax, got %+v", probe.AuthProviders[0])
	}
	if probe.AuthProviders[1].ProviderID != "openai" || probe.AuthProviders[1].Removable || probe.AuthProviders[1].Kind != "environment" {
		t.Fatalf("expected non-removable env provider openai, got %+v", probe.AuthProviders[1])
	}

	cleared, remaining, err := am.LogoutPiACP(context.Background(), "minimax")
	if err != nil {
		t.Fatalf("LogoutPiACP(minimax): %v", err)
	}
	if !slices.Equal(cleared, []string{"minimax"}) || len(remaining) != 1 || remaining[0].ProviderID != "openai" {
		t.Fatalf("unexpected single logout result: cleared=%v remaining=%+v", cleared, remaining)
	}

	clearedAll, remainingAll, err := am.LogoutPiACP(context.Background(), "")
	if err != nil {
		t.Fatalf("LogoutPiACP(all): %v", err)
	}
	if !slices.Equal(clearedAll, []string{"minimax", "anthropic"}) || len(remainingAll) != 0 {
		t.Fatalf("unexpected all logout result: cleared=%v remaining=%+v", clearedAll, remainingAll)
	}

	rawReqs, err := os.ReadFile(logoutLog)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(rawReqs), `"provider":"minimax"`) || !strings.Contains(string(rawReqs), `"all":true`) {
		t.Fatalf("expected native ACP logout _meta payloads, got:\n%s", string(rawReqs))
	}

	// Verify parsePiAuthStatusFromMeta directly.
	metaObj, err := acp.NewMeta(map[string]any{
		"pi": map[string]any{
			"authStatus": map[string]any{
				"kind": "authenticated",
				"providers": []map[string]any{
					{"providerId": "minimax-cn", "name": "MiniMax CN", "kind": "api_key", "label": "API Key"},
					{"providerId": "anthropic", "name": "Anthropic", "kind": "oauth", "label": "OAuth"},
				},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	parsedProviders, ok := parsePiAuthStatusFromMeta(metaObj)
	if !ok || len(parsedProviders) != 2 || !parsedProviders[0].Removable || !parsedProviders[1].Removable {
		t.Fatalf("unexpected parsePiAuthStatusFromMeta: ok=%v providers=%+v", ok, parsedProviders)
	}
}

func TestLiveInferenceProbeAndUnavailableModelWriteback(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		return
	}

	makeFakePiBridge := func(t *testing.T, mode string) (*AgentManager, string, string) {
		t.Helper()
		dir := testutil.TempDir(t)
		envLog := filepath.Join(dir, "pi-env.log")
		setCfgLog := filepath.Join(dir, "pi-setcfg.log")
		bridgePath := filepath.Join(dir, "pi-acp")
		script := fmt.Sprintf(`#!/bin/sh
MODE=%q
printf 'PI_ACP_MODEL=%%s\nPI_ACP_SESSION_DIR=%%s\n' "${PI_ACP_MODEL:-}" "${PI_ACP_SESSION_DIR:-}" >> %q
while IFS= read -r line; do
  id=$(printf '%%s' "$line" | /usr/bin/sed -n 's/.*"id":\([0-9]*\).*/\1/p')
  case "$line" in
    *'"method":"initialize"'*)
      printf '{"jsonrpc":"2.0","id":%%s,"result":{"protocolVersion":1,"agentCapabilities":{"sessionCapabilities":{"close":{}}},"agentInfo":{"name":"pi-acp","version":"0.3.6"}}}\n' "$id"
      ;;
    *'"method":"session/new"'*)
      if [ "$MODE" = "unusable_model" ] && [ -n "${PI_ACP_MODEL:-}" ]; then
        printf '{"jsonrpc":"2.0","id":%%s,"error":{"code":-32000,"message":"UNUSABLE_MODEL: model is not available for your account"}}\n' "$id"
      elif [ "$MODE" = "wrong_model_selected" ]; then
        printf '{"jsonrpc":"2.0","id":%%s,"result":{"sessionId":"live-s1","configOptions":[{"id":"model","name":"Model","type":"select","category":"model","currentValue":"openai/gpt-5","options":[{"value":"openai/gpt-5","name":"GPT-5"}]}]}}\n' "$id"
      elif [ "$MODE" = "missing_model_opt" ]; then
        printf '{"jsonrpc":"2.0","id":%%s,"result":{"sessionId":"live-s1","configOptions":[]}}\n' "$id"
      else
        CUR="${PI_ACP_MODEL:-minimax/MiniMax-M2}"
        printf '{"jsonrpc":"2.0","id":%%s,"result":{"sessionId":"live-s1","configOptions":[{"id":"model","name":"Model","type":"select","category":"model","currentValue":"%%s","options":[{"value":"minimax/MiniMax-M2","name":"MiniMax M2"},{"value":"minimax-cn/MiniMax-M2","name":"MiniMax CN M2"},{"value":"claude-opus-5-6[1m]","name":"Opus 1M"}]}]}}\n' "$id" "$CUR"
      fi
      ;;
    *'"method":"session/set_config_option"'*)
      printf '%%s\n' "$line" >> %q
      printf '{"jsonrpc":"2.0","id":%%s,"error":{"code":-32000,"message":"pi live test must not call persistent set_config_option"}}\n' "$id"
      ;;
    *'"method":"session/prompt"'*)
      if [ "$MODE" = "ok" ]; then
        printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"live-s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"OK"}}}}\n'
        printf '{"jsonrpc":"2.0","id":%%s,"result":{"stopReason":"end_turn"}}\n' "$id"
      elif [ "$MODE" = "retry_then_401" ]; then
        printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"live-s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"_Retrying (attempt 1/3, waiting 1s): 401 invalid api key_"},"_meta":{"pi":{"notice":"auto_retry"}}}}}\n'
        printf '{"jsonrpc":"2.0","id":%%s,"error":{"code":-32000,"message":"401 unauthorized {\\"apiKey\\":\\"dummy12345678\\"} MINIMAX_API_KEY=dummy888888 for api.minimax.io"}}\n' "$id"
      fi
      ;;
    *'"method":"session/close"'*)
      printf '{"jsonrpc":"2.0","id":%%s,"result":{}}\n' "$id"
      ;;
  esac
done
`, mode, envLog, setCfgLog)
		if err := os.WriteFile(bridgePath, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		return &AgentManager{
			cfg:               AgentManagerConfig{DataDir: dir, RunnerVersion: "0.3.30"},
			mergedPATH:        dir,
			hubConfigs:        map[string]protocol.RunnerAgentConfig{},
			probes:            map[protocol.Adapter]protocol.AgentProbe{},
			capCache:          map[string]cachedAgentCaps{},
			unavailableModels: map[protocol.Adapter]map[string]string{},
		}, envLog, setCfgLog
	}

	// 1. Pi live prompt uses PI_ACP_MODEL + temp PI_ACP_SESSION_DIR, NEVER calls persistent set_config_option,
	//    and does not overwrite neutral DefaultModel with a one-off explicit test model.
	amOK, envLogOK, setCfgLogOK := makeFakePiBridge(t, "ok")
	probeOK, _, err := amOK.TestAgentWithOptions(context.Background(), protocol.AdapterPi, TestAgentOptions{
		LivePrompt: true,
		Model:      "minimax-cn/MiniMax-M2",
	})
	if err != nil {
		t.Fatalf("expected live prompt ok, got err=%v probe=%+v", err, probeOK)
	}
	if probeOK.LastTest == nil || !probeOK.LastTest.OK || !probeOK.LastTest.Live || probeOK.LastTest.Model != "minimax-cn/MiniMax-M2" {
		t.Fatalf("unexpected live LastTest: %+v", probeOK.LastTest)
	}
	if probeOK.DefaultModel != "minimax/MiniMax-M2" {
		t.Fatalf("explicit one-off Pi live test must not overwrite neutral DefaultModel, got %q", probeOK.DefaultModel)
	}
	if _, err := os.Stat(setCfgLogOK); err == nil {
		t.Fatalf("Pi live test must NOT call session/set_config_option (which persists default model globally)")
	}
	rawEnvLog, _ := os.ReadFile(envLogOK)
	if !strings.Contains(string(rawEnvLog), "PI_ACP_MODEL=minimax-cn/MiniMax-M2") || !strings.Contains(string(rawEnvLog), "pi-sessions") {
		t.Fatalf("expected PI_ACP_MODEL and isolated PI_ACP_SESSION_DIR in pi env, got:\n%s", string(rawEnvLog))
	}

	// 1b. Pi live test MUST fail when actual session model mismatches requested model or omits model option.
	for _, badMode := range []string{"wrong_model_selected", "missing_model_opt"} {
		amBad, _, _ := makeFakePiBridge(t, badMode)
		pBad, _, badErr := amBad.TestAgentWithOptions(context.Background(), protocol.AdapterPi, TestAgentOptions{
			LivePrompt: true,
			Model:      "minimax-cn/MiniMax-M2",
		})
		if badErr == nil || pBad.LastTest == nil || pBad.LastTest.OK {
			t.Fatalf("mode=%s: expected live test failure when requested model was not selected, got err=%v probe=%+v", badMode, badErr, pBad)
		}
	}

	// 2. Auto-retry notice chunk MUST NOT pass; 401 error redacts JSON/env secrets, marks needs_login,
	//    AND updates capCache so subsequent non-forced probeOneForRev does NOT revert back to ready!
	am401, _, _ := makeFakePiBridge(t, "retry_then_401")
	probe401, rev401, err := am401.TestAgentWithOptions(context.Background(), protocol.AdapterPi, TestAgentOptions{
		LivePrompt: true,
	})
	if err == nil {
		t.Fatalf("expected live prompt 401 failure, got ok probe=%+v", probe401)
	}
	if probe401.LastTest == nil || probe401.LastTest.OK || !probe401.LastTest.Live {
		t.Fatalf("expected failed live LastTest, got %+v", probe401.LastTest)
	}
	if !strings.Contains(probe401.LastTest.Error, "401") ||
		strings.Contains(probe401.LastTest.Error, "dummy12345678") ||
		strings.Contains(probe401.LastTest.Error, "dummy888888") {
		t.Fatalf("expected sanitized 401 reason without JSON/env secrets, got %q", probe401.LastTest.Error)
	}
	if probe401.State != protocol.AgentStateNeedsLogin {
		t.Fatalf("expected default-model 401 live test to mark needs_login, got %s", probe401.State)
	}
	// Periodic non-forced probe must NOT restore stale Ready from the handshake capCache.
	rechecked := am401.probeOneForRev(context.Background(), protocol.AdapterPi, rev401)
	if rechecked.State != protocol.AgentStateNeedsLogin {
		t.Fatalf("expected capCache invalidated/updated to needs_login after 401 live test, got %s", rechecked.State)
	}

	// 2b. Pre-check failure MUST emit a fresh failed LastTest instead of reusing a prior OK LastTest!
	amPreFail, _, _ := makeFakePiBridge(t, "ok")
	amPreFail.mu.Lock()
	amPreFail.probes[protocol.AdapterPi] = protocol.AgentProbe{
		Adapter:  protocol.AdapterPi,
		State:    protocol.AgentStateReady,
		Enabled:  true,
		LastTest: &protocol.AgentTestResult{OK: true, At: 1, Live: true, Model: "minimax/MiniMax-M2"},
	}
	disabled := false
	amPreFail.hubConfigs[string(protocol.AdapterPi)] = protocol.RunnerAgentConfig{Enabled: &disabled}
	amPreFail.mu.Unlock()
	preFailProbe, _, preFailErr := amPreFail.TestAgentWithOptions(context.Background(), protocol.AdapterPi, TestAgentOptions{
		LivePrompt: true,
		Model:      "minimax/MiniMax-M2",
	})
	if preFailErr == nil || preFailProbe.LastTest == nil || preFailProbe.LastTest.OK {
		t.Fatalf("expected pre-check failure to replace prior OK LastTest with failed result, got err=%v lastTest=%+v", preFailErr, preFailProbe.LastTest)
	}

	// 3. Unusable model marks probe.UnavailableModels, clears on env change, and transient SetConfigOption errors do NOT mark unavailable.
	amModel, _, _ := makeFakePiBridge(t, "unusable_model")
	probeUnavail, _, err := amModel.TestAgentWithOptions(context.Background(), protocol.AdapterPi, TestAgentOptions{
		LivePrompt: true,
		Model:      "claude-opus-5-6[1m]",
	})
	if err == nil {
		t.Fatalf("expected unusable model error")
	}
	if probeUnavail.State != protocol.AgentStateReady {
		t.Fatalf("expected adapter to remain ready when only one model is unusable, got %s", probeUnavail.State)
	}
	if probeUnavail.UnavailableModels["claude-opus-5-6[1m]"] == "" {
		t.Fatalf("expected unavailableModels entry for claude-opus-5-6[1m], got %+v", probeUnavail.UnavailableModels)
	}
	// Transient timeout errors must NOT mark models unavailable.
	if reason := classifyUnavailableModelReason(context.DeadlineExceeded); reason != "" {
		t.Fatalf("expected empty reason for DeadlineExceeded, got %q", reason)
	}
	// Switching env clears unavailableModels.
	amModel.ApplyHubConfig(protocol.RunnerConfigPayload{
		ConfigRev: 2,
		Agents: map[string]protocol.RunnerAgentConfig{
			string(protocol.AdapterPi): {Env: map[string]string{"MINIMAX_API_KEY": "new-key"}},
		},
	})
	amModel.mu.RLock()
	remainingUnavail := amModel.snapshotUnavailableModelsLocked(protocol.AdapterPi)
	amModel.mu.RUnlock()
	if len(remainingUnavail) != 0 {
		t.Fatalf("expected env change to clear unavailableModels, got %+v", remainingUnavail)
	}

	// 4. Non-Pi live test: missing model configOption or transient SetConfigOption timeout MUST fail without marking unavailable;
	//    stale revision/epoch MUST NOT pollute unavailableModels after an env change!
	r := &Runner{agentMgr: amModel, cfg: Config{ConfigApplyTimeout: 5 * time.Second}}
	fakeTimeoutDrv := &errSetConfigDriver{err: context.DeadlineExceeded}
	_, _, timeoutErr := r.applyAndVerifyConfigForAdapter(
		context.Background(),
		protocol.AdapterPi,
		fakeTimeoutDrv,
		"sid-timeout",
		map[string]string{"model": "transient-model"},
		nil,
		nil,
	)
	if timeoutErr == nil {
		t.Fatalf("expected timeout SetConfigOption error")
	}
	amModel.mu.RLock()
	if len(amModel.snapshotUnavailableModelsLocked(protocol.AdapterPi)) != 0 {
		amModel.mu.RUnlock()
		t.Fatalf("transient SetConfigOption timeout must NOT record unavailableModels")
	}
	amModel.mu.RUnlock()

	// Stale rev/epoch guard: advance configRev before calling recordModelConfigOutcomeForRev.
	oldRev, oldEpoch := amModel.adapterRevAndEpoch(protocol.AdapterPi)
	amModel.ApplyHubConfig(protocol.RunnerConfigPayload{
		ConfigRev: oldRev + 1,
		Agents: map[string]protocol.RunnerAgentConfig{
			string(protocol.AdapterPi): {Env: map[string]string{"MINIMAX_API_KEY": "newer-key"}},
		},
	})
	r.recordModelConfigOutcomeForRev(protocol.AdapterPi, "stale-model", errors.New("UNUSABLE_MODEL"), oldRev, oldEpoch)
	amModel.mu.RLock()
	if len(amModel.snapshotUnavailableModelsLocked(protocol.AdapterPi)) != 0 {
		amModel.mu.RUnlock()
		t.Fatalf("stale rev/epoch must NOT record unavailableModels after env change")
	}
	amModel.mu.RUnlock()

	// Live current rev/epoch DOES record unavailable model via Runner.applyAndVerifyConfigForAdapter.
	fakeDrv := &errSetConfigDriver{err: errors.New("not available for your account")}
	_, _, cfgErr := r.applyAndVerifyConfigForAdapter(
		context.Background(),
		protocol.AdapterPi,
		fakeDrv,
		"sid-1",
		map[string]string{"model": "claude-opus-5-6[1m]"},
		nil,
		nil,
	)
	if cfgErr == nil {
		t.Fatalf("expected SetConfigOption error")
	}
	amModel.mu.RLock()
	gotUnavail := amModel.snapshotUnavailableModelsLocked(protocol.AdapterPi)
	amModel.mu.RUnlock()
	if gotUnavail["claude-opus-5-6[1m]"] == "" {
		t.Fatalf("expected applyAndVerifyConfigForAdapter to record unavailable model, got %+v", gotUnavail)
	}
	// Non-Pi runLiveInferenceProbe MUST fail when model option is missing or returns mismatched currentValue.
	modeOpts := acp.SessionConfigSelectOptionsUngrouped{{Value: "default", Name: "Default"}}
	if _, mErr := runLiveInferenceProbe(context.Background(), protocol.AdapterCodex, &errSetConfigDriver{}, acp.NewSessionResponse{
		SessionId: "s-codex",
		ConfigOptions: []acp.SessionConfigOption{{
			Select: &acp.SessionConfigOptionSelect{
				Id: "mode", Name: "Mode", CurrentValue: "default",
				Options: acp.SessionConfigSelectOptions{Ungrouped: &modeOpts},
			},
		}},
	}, newCommandProbeClient(), "gpt-5.4", ""); mErr == nil {
		t.Fatalf("expected non-Pi live probe to fail when requested model configOption is missing")
	}
	modelOpts := acp.SessionConfigSelectOptionsUngrouped{{Value: "gpt-5.4", Name: "GPT-5.4"}}
	if _, mErr := runLiveInferenceProbe(context.Background(), protocol.AdapterCodex, &errSetConfigDriver{}, acp.NewSessionResponse{
		SessionId: "s-codex",
		ConfigOptions: []acp.SessionConfigOption{{
			Select: &acp.SessionConfigOptionSelect{
				Id: "model", Name: "Model", CurrentValue: "gpt-5.3",
				Options: acp.SessionConfigSelectOptions{Ungrouped: &modelOpts},
			},
		}},
	}, newCommandProbeClient(), "gpt-5.4", "gpt-5.3"); mErr == nil {
		t.Fatalf("expected non-Pi live probe to fail when SetConfigOption verification mismatches")
	}
	// Verify JSON marshaling of AgentProbe includes unavailableModels.
	raw, _ := json.Marshal(protocol.AgentProbe{Adapter: protocol.AdapterPi, UnavailableModels: gotUnavail})
	if !strings.Contains(string(raw), "claude-opus-5-6[1m]") {
		t.Fatalf("expected marshaled probe to contain unavailable model: %s", string(raw))
	}
}

func TestDualTrackMissingMainCLIAndNPMErrorExtraction(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		return
	}

	dir := testutil.TempDir(t)
	if err := os.WriteFile(filepath.Join(dir, "npm"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	am := &AgentManager{
		cfg:        AgentManagerConfig{DataDir: dir},
		mergedPATH: dir,
		hubConfigs: map[string]protocol.RunnerAgentConfig{},
		probes:     map[protocol.Adapter]protocol.AgentProbe{},
		capCache:   map[string]cachedAgentCaps{},
	}

	// Claude lacks main CLI and InstallPackages does not include claude -> AgentStateNotInstalled + missing_main_cli.
	claudeNoMain := am.ProbeOne(context.Background(), protocol.AdapterClaude)
	if claudeNoMain.State != protocol.AgentStateNotInstalled || claudeNoMain.HintCode != "missing_main_cli" {
		t.Fatalf("expected claude without main CLI to report not_installed/missing_main_cli, got %+v", claudeNoMain)
	}
	// Codex bundles @openai/codex and Pi installs @earendil-works/pi-coding-agent -> missing_bridge.
	for _, adp := range []protocol.Adapter{protocol.AdapterCodex, protocol.AdapterPi} {
		p := am.ProbeOne(context.Background(), adp)
		if p.State != protocol.AgentStateMissingBridge || p.HintCode != "missing_bridge" {
			t.Fatalf("expected %s to report missing_bridge, got %+v", adp, p)
		}
	}
	// Once claude main CLI exists in PATH, Claude reports missing_bridge.
	if err := os.WriteFile(filepath.Join(dir, "claude"), []byte("#!/bin/sh\necho 1.0.0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	claudeWithMain := am.ProbeOne(context.Background(), protocol.AdapterClaude)
	if claudeWithMain.State != protocol.AgentStateMissingBridge || claudeWithMain.HintCode != "missing_bridge" {
		t.Fatalf("expected claude with main CLI to report missing_bridge, got %+v", claudeWithMain)
	}

	// npm error extraction skips log-path boilerplate and surfaces real reason lines.
	npm404 := `npm error code E404
npm error 404 Not Found - GET https://registry.npmjs.org/@scope/missing - Not found
npm error 404
npm error 404  '@scope/missing@9.9.9' is not in this registry.
npm error 404
npm error 404 Note that you can also install from a
npm error 404 tarball, folder, http url, or git url.
npm error A complete log of this run can be found in: /home/orbit/.npm/_logs/2026-12-30-debug-0.log`
	got404 := extractNPMInstallError(npm404)
	if strings.Contains(got404, "complete log") || !strings.Contains(got404, "is not in this registry") {
		t.Fatalf("expected real 404 cause, got %q", got404)
	}

	npmNet := `npm ERR! code ENOTFOUND
npm ERR! syscall getaddrinfo
npm ERR! errno ENOTFOUND
npm ERR! network request to https://registry.npmjs.org/foo failed, reason: getaddrinfo ENOTFOUND registry.npmjs.org
npm ERR! network This is a problem related to network connectivity.
npm ERR! A complete log of this run can be found in:
npm ERR!     /home/orbit/.npm/_logs/2026-12-30-debug.log`
	gotNet := extractNPMInstallError(npmNet)
	if strings.Contains(gotNet, "complete log") || strings.Contains(gotNet, "_logs") || !strings.Contains(gotNet, "getaddrinfo ENOTFOUND") {
		t.Fatalf("expected real network cause, got %q", gotNet)
	}
}

func TestLiveProbe401BlocksConcurrentPeriodicProbeOverwrite(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		return
	}

	dir := testutil.TempDir(t)
	preProbeEntered := filepath.Join(dir, "preprobe-entered")
	periodicEntered := filepath.Join(dir, "periodic-entered")
	liveDone := filepath.Join(dir, "live-done")
	lockDir := filepath.Join(dir, "call-lock")
	counterFile := filepath.Join(dir, "call-count")
	bridgePath := filepath.Join(dir, "pi-acp")

	// Deterministic barrier script:
	// - Call 1 (TestAgentWithOptions pre-probe): signals preprobe-entered, waits for periodic-entered, returns Ready.
	// - Call 2 (concurrent periodic ProbeAllWithRev started in the SAME cacheEpoch): signals periodic-entered,
	//   waits for live-done (so it finishes AFTER TestAgentWithOptions commits 401), then returns handshake Ready.
	// - Call 3 (TestAgentWithOptions live session/prompt): opens session Ready, returns 401 unauthorized on prompt.
	script := fmt.Sprintf(`#!/bin/sh
PATH="/bin:/usr/bin:$PATH"
while ! mkdir %q 2>/dev/null; do sleep 0.01; done
n=0
if [ -f %q ]; then n=$(cat %q); fi
n=$((n + 1))
printf '%%s' "$n" > %q
rmdir %q

while IFS= read -r line; do
  id=$(printf '%%s' "$line" | sed -n 's/.*"id":\([0-9]*\).*/\1/p')
  case "$line" in
    *'"method":"initialize"'*)
      printf '{"jsonrpc":"2.0","id":%%s,"result":{"protocolVersion":1,"agentCapabilities":{"sessionCapabilities":{"close":{}}},"agentInfo":{"name":"pi-acp","version":"0.3.6"}}}\n' "$id"
      ;;
    *'"method":"session/new"'*)
      if [ "$n" = "1" ]; then
        : > %q
        while [ ! -f %q ]; do sleep 0.01; done
      elif [ "$n" = "2" ]; then
        : > %q
        while [ ! -f %q ]; do sleep 0.01; done
      fi
      printf '{"jsonrpc":"2.0","id":%%s,"result":{"sessionId":"s-%%s","configOptions":[{"id":"model","name":"Model","type":"select","category":"model","currentValue":"minimax/MiniMax-M2","options":[{"value":"minimax/MiniMax-M2","name":"MiniMax M2"}]}]}}\n' "$id" "$n"
      ;;
    *'"method":"session/prompt"'*)
      printf '{"jsonrpc":"2.0","id":%%s,"error":{"code":-32000,"message":"401 unauthorized invalid api key"}}\n' "$id"
      ;;
    *'"method":"session/close"'*)
      printf '{"jsonrpc":"2.0","id":%%s,"result":{}}\n' "$id"
      ;;
  esac
done
`, lockDir, counterFile, counterFile, counterFile, lockDir, preProbeEntered, periodicEntered, periodicEntered, liveDone)
	if err := os.WriteFile(bridgePath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	am := &AgentManager{
		cfg:               AgentManagerConfig{DataDir: dir, RunnerVersion: "0.3.30"},
		mergedPATH:        dir,
		hubConfigs:        map[string]protocol.RunnerAgentConfig{},
		probes:            map[protocol.Adapter]protocol.AgentProbe{},
		capCache:          map[string]cachedAgentCaps{},
		unavailableModels: map[protocol.Adapter]map[string]string{},
	}
	// Seed a stale prior Ready + LastTest{OK:true} to verify the concurrent periodic probe
	// cannot resurrect either Ready or OK=true after livePrompt fails with 401.
	am.probes[protocol.AdapterPi] = protocol.AgentProbe{
		Adapter:  protocol.AdapterPi,
		State:    protocol.AgentStateReady,
		Enabled:  true,
		LastTest: &protocol.AgentTestResult{OK: true, At: 1, Live: true},
	}

	waitForFile := func(path string) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if _, err := os.Stat(path); err == nil {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for barrier file %s", path)
	}

	type testOutcome struct {
		probe protocol.AgentProbe
		err   error
	}
	liveCh := make(chan testOutcome, 1)
	go func() {
		p, _, err := am.TestAgentWithOptions(context.Background(), protocol.AdapterPi, TestAgentOptions{LivePrompt: true})
		liveCh <- testOutcome{probe: p, err: err}
	}()

	// Wait until TestAgentWithOptions has bumped epoch and entered Call 1 (pre-probe) with empty capCache.
	waitForFile(preProbeEntered)

	// Start a concurrent periodic probe in the EXACT same epoch before TestAgentWithOptions completes.
	type periodicOutcome struct {
		fresh bool
	}
	periodicCh := make(chan periodicOutcome, 1)
	go func() {
		_, _, fresh := am.ProbeAllWithRev(context.Background())
		periodicCh <- periodicOutcome{fresh: fresh}
	}()

	// TestAgentWithOptions should finish with 401 -> NeedsLogin, LastTest{OK:false}, and bump cacheEpoch++.
	liveRes := <-liveCh
	if liveRes.err == nil || liveRes.probe.State != protocol.AgentStateNeedsLogin || liveRes.probe.LastTest == nil || liveRes.probe.LastTest.OK || !liveRes.probe.LastTest.Live {
		t.Fatalf("expected live 401 NeedsLogin with failed LastTest, got probe=%+v err=%v", liveRes.probe, liveRes.err)
	}

	// Unblock the slow periodic probe from the old epoch and wait for it to finish.
	if err := os.WriteFile(liveDone, []byte("done"), 0o644); err != nil {
		t.Fatal(err)
	}
	perRes := <-periodicCh
	if perRes.fresh {
		t.Fatalf("expected stale concurrent ProbeAllWithRev to be discarded (fresh=false)")
	}

	// Cached probe in AgentManager MUST still reflect NeedsLogin + LastTest{OK:false}.
	var piProbe protocol.AgentProbe
	for _, p := range am.SnapshotProbes() {
		if p.Adapter == protocol.AdapterPi {
			piProbe = p
		}
	}
	if piProbe.State != protocol.AgentStateNeedsLogin || piProbe.LastTest == nil || piProbe.LastTest.OK {
		t.Fatalf("concurrent periodic probe overwrote 401 live failure: %+v", piProbe)
	}

	// A subsequent periodic probe (in the new epoch) MUST hit cached NeedsLogin and preserve LastTest{OK:false}.
	nextProbes, _, nextFresh := am.ProbeAllWithRev(context.Background())
	if !nextFresh {
		t.Fatalf("expected subsequent ProbeAllWithRev to succeed cleanly")
	}
	for _, p := range nextProbes {
		if p.Adapter == protocol.AdapterPi {
			if p.State != protocol.AgentStateNeedsLogin || p.LastTest == nil || p.LastTest.OK {
				t.Fatalf("subsequent periodic sweep lost NeedsLogin/failed LastTest: %+v", p)
			}
		}
	}
}

type errSetConfigDriver struct {
	err error
}

func (*errSetConfigDriver) Start(context.Context, SessionUpdateHandler, PermissionHandler) error {
	return nil
}
func (*errSetConfigDriver) Close(context.Context) error          { return nil }
func (*errSetConfigDriver) SupportsResume() bool                 { return false }
func (*errSetConfigDriver) SupportsLoad() bool                   { return false }
func (*errSetConfigDriver) SupportsMetaSystemPrompt() bool       { return false }
func (*errSetConfigDriver) SupportsImagePrompt() bool            { return false }
func (*errSetConfigDriver) SupportsAudioPrompt() bool            { return false }
func (*errSetConfigDriver) IsSessionLiveInMemory(acp.SessionId) bool { return false }
func (*errSetConfigDriver) NewSession(context.Context, string, string) (acp.NewSessionResponse, error) {
	return acp.NewSessionResponse{}, nil
}
func (*errSetConfigDriver) ResumeSession(context.Context, acp.SessionId, string) (acp.ResumeSessionResponse, error) {
	return acp.ResumeSessionResponse{}, nil
}
func (*errSetConfigDriver) LoadSession(context.Context, acp.SessionId, string) (acp.LoadSessionResponse, error) {
	return acp.LoadSessionResponse{}, nil
}
func (*errSetConfigDriver) CloseSession(context.Context, acp.SessionId) error { return nil }
func (d *errSetConfigDriver) SetConfigOption(context.Context, acp.SessionId, string, string) (acp.SetSessionConfigOptionResponse, error) {
	return acp.SetSessionConfigOptionResponse{}, d.err
}
func (*errSetConfigDriver) SetSessionMode(context.Context, acp.SessionId, string) (acp.SetSessionModeResponse, error) {
	return acp.SetSessionModeResponse{}, nil
}
func (*errSetConfigDriver) Prompt(context.Context, acp.SessionId, string) (acp.PromptResponse, error) {
	return acp.PromptResponse{}, nil
}
func (*errSetConfigDriver) PromptBlocks(context.Context, acp.SessionId, []acp.ContentBlock) (acp.PromptResponse, error) {
	return acp.PromptResponse{}, nil
}
func (*errSetConfigDriver) Cancel(context.Context, acp.SessionId) error { return nil }
