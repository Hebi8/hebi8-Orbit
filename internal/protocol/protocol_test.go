package protocol_test

import (
	"encoding/json"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

func TestSQLInClauseAndEnums(t *testing.T) {
	clause := protocol.SQLInClause(protocol.AllApprovalDecidedBy)
	if clause != "'human', 'policy'" {
		t.Fatalf("unexpected SQLInClause: %s", clause)
	}
	if protocol.ApprovalDecidedBy("pa").IsValid() {
		t.Fatalf("expected 'pa' to be invalid ApprovalDecidedBy")
	}
	if !protocol.AttemptWaitingResource.IsValid() {
		t.Fatalf("expected waiting_resource to be valid AttemptState")
	}
	if len(protocol.ExportedEnums()) < 20 {
		t.Fatalf("expected all protocol enums exported, got %d", len(protocol.ExportedEnums()))
	}
	if len(protocol.ExportedDTOTypes()) < 20 {
		t.Fatalf("expected all protocol DTOs exported, got %d", len(protocol.ExportedDTOTypes()))
	}
}

func TestLoadExampleConfigs(t *testing.T) {
	root := filepath.Join("..", "..", "configs")

	hubCfg, err := protocol.LoadHubConfig(filepath.Join(root, "hub.example.yaml"))
	if err != nil {
		t.Fatalf("LoadHubConfig failed: %v", err)
	}
	if hubCfg.ListenAddr != "127.0.0.1:4310" || !strings.Contains(hubCfg.HubOrigin, "example.ts.net") {
		t.Fatalf("unexpected hub example config: %+v", hubCfg)
	}

	machinesCfg, err := protocol.LoadMachinesConfig(filepath.Join(root, "machines.example.yaml"))
	if err != nil {
		t.Fatalf("LoadMachinesConfig failed: %v", err)
	}
	if len(machinesCfg.Machines) != 4 {
		t.Fatalf("expected 4 example machines, got %d", len(machinesCfg.Machines))
	}
	if machinesCfg.Machines["deploy-vps"].Transport != protocol.TransportSSHOutbound {
		t.Fatalf("expected deploy-vps ssh_outbound transport")
	}

	projectsCfg, err := protocol.LoadProjectsConfig(filepath.Join(root, "projects.example.yaml"))
	if err != nil {
		t.Fatalf("LoadProjectsConfig failed: %v", err)
	}
	if len(projectsCfg.Projects) != 2 {
		t.Fatalf("expected 2 example projects, got %d", len(projectsCfg.Projects))
	}
	if projectsCfg.Projects["demo-app"].IDEScheme != protocol.IDECursor {
		t.Fatalf("expected demo-app ideScheme cursor")
	}
}

func TestNormalizeFullBypassModeForAdapter(t *testing.T) {
	cases := []struct {
		adapter protocol.Adapter
		mode    string
		want    string
	}{
		{protocol.AdapterAgy, "full", "yolo"},
		{protocol.AdapterAgy, " YOLO ", "yolo"},
		{protocol.AdapterAgy, "bypassPermissions", "bypassPermissions"},
		{protocol.AdapterCodex, "yolo", "full"},
		{protocol.AdapterCodex, "agent-full-access", "agent-full-access"},
		{protocol.AdapterClaude, "yolo", "full"},
		{protocol.AdapterClaude, "bypassPermissions", "bypassPermissions"},
		{protocol.AdapterOpenCode, "yolo", "full"},
		{protocol.AdapterPi, "yolo", "yolo"},
		{protocol.AdapterPi, " YOLO ", "yolo"},
		{protocol.AdapterPi, "full", "full"},
		{protocol.AdapterAgy, "auto", "auto"},
	}
	for _, tc := range cases {
		if got := protocol.NormalizeFullBypassModeForAdapter(tc.adapter, tc.mode); got != tc.want {
			t.Errorf("NormalizeFullBypassModeForAdapter(%s, %q) = %q, want %q", tc.adapter, tc.mode, got, tc.want)
		}
	}
	if protocol.IsAgyYoloMode(protocol.AdapterPi, "yolo") {
		t.Fatal("Pi yolo mode must not be treated as persistent Agy YOLO mode")
	}
}

func TestValidateAgentEnvKeyAndValue(t *testing.T) {
	t.Parallel()
	validKeys := []string{"OLLAMA_HOST", "OPENAI_API_KEY", "_PRIVATE_1", "a", strings.Repeat("A", 128), "  TRIMMED_KEY  "}
	for _, k := range validKeys {
		if err := protocol.ValidateAgentEnvKey(k); err != nil {
			t.Errorf("expected valid env key %q, got error: %v", k, err)
		}
	}
	invalidKeys := []string{
		"",
		"   ",
		"1STARTS_WITH_DIGIT",
		"BAD-DASH",
		"BAD=EQ",
		strings.Repeat("A", 129),
		"PATH",
		"path",
		"ORBIT_RUNNER_SOCK",
		"orbit_custom",
		"LD_PRELOAD",
		"ld_preload",
		"LD_LIBRARY_PATH",
		"DYLD_INSERT_LIBRARIES",
		"dyld_library_path",
		"NODE_OPTIONS",
		"BASH_ENV",
		"ENV",
		"ZDOTDIR",
	}
	for _, k := range invalidKeys {
		if err := protocol.ValidateAgentEnvKey(k); err == nil {
			t.Errorf("expected invalid/reserved env key %q to fail validation", k)
		}
	}
	if err := protocol.ValidateAgentEnvValue("http://127.0.0.1:11434"); err != nil {
		t.Errorf("unexpected error for normal env value: %v", err)
	}
	if err := protocol.ValidateAgentEnvValue("bad\x00value"); err == nil {
		t.Errorf("expected NUL byte env value to fail validation")
	}
}

func TestSanitizeAgentSessionTitle(t *testing.T) {
	if got := protocol.SanitizeAgentSessionTitle("  Fix   auth\nretry loop  "); got != "Fix auth retry loop" {
		t.Fatalf("unexpected sanitized title: %q", got)
	}
	for _, rejected := range []string{"", "Untitled", "New Conversation", "<orbit_contract> x", "<spine_context> y", "hebi8-Orbit Execution Context: z"} {
		if got := protocol.SanitizeAgentSessionTitle(rejected); got != "" {
			t.Errorf("expected rejected title %q to sanitize to empty, got %q", rejected, got)
		}
	}
	if got := protocol.SanitizeAgentSessionTitle(strings.Repeat("a", 150)); len([]rune(got)) != 120 {
		t.Fatalf("expected truncated length 120, got %d", len([]rune(got)))
	}
}

func TestMCPNameNormalization(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		csv     string
		want    []string
		wantCSV string
	}{
		{
			name:    "empty",
			csv:     " ,  , ",
			want:    nil,
			wantCSV: "",
		},
		{
			name:    "dedupe_sort_case_preserving",
			csv:     " postgres-ro, Chrome.DevTools , postgres-ro , alpha_1 ",
			want:    []string{"Chrome.DevTools", "alpha_1", "postgres-ro"},
			wantCSV: "Chrome.DevTools,alpha_1,postgres-ro",
		},
		{
			name:    "reject_reserved_and_invalid_allow_prefixed",
			csv:     "orbit,ORBIT,orbit2916b2c1,orbitabcdef01,bad name,foo/bar,orbit-docs,mcp:bad,valid.name-1",
			want:    []string{"orbit-docs", "valid.name-1"},
			wantCSV: "orbit-docs,valid.name-1",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := protocol.NormalizeMCPNamesCSV(tc.csv)
			if len(got) != len(tc.want) {
				t.Fatalf("NormalizeMCPNamesCSV(%q) = %v, want %v", tc.csv, got, tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Fatalf("NormalizeMCPNamesCSV(%q)[%d] = %q, want %q", tc.csv, i, got[i], tc.want[i])
				}
			}
			if gotCSV := protocol.FormatMCPNamesCSV(got); gotCSV != tc.wantCSV {
				t.Fatalf("FormatMCPNamesCSV(%v) = %q, want %q", got, gotCSV, tc.wantCSV)
			}
		})
	}
}

func TestReadableAgentEnvAndAuthURLValidation(t *testing.T) {
	t.Parallel()

	readableCases := []struct {
		key  string
		val  string
		want bool
	}{
		{"OLLAMA_HOST", "127.0.0.1:11434", true},
		{"OLLAMA_HOST", "localhost:11434", true},
		{"OLLAMA_HOST", "[::1]:11434", true},
		{"OLLAMA_HOST", "http://127.0.0.1:11434", true},
		{"OPENAI_BASE_URL", "https://api.example.com/v1", true},
		{"ANTHROPIC_BASE_URL", "https://proxy.example.com:8443/v1", true},
		{"CUSTOM_ENDPOINT", "https://gateway.example.com", true},
		{"LOCAL_URL", "http://localhost:8080/api", true},
		// Sensitive key substrings rejected
		{"OPENAI_API_KEY_URL", "https://api.example.com", false},
		{"AUTH_URL", "https://api.example.com", false},
		{"TOKEN_ENDPOINT", "https://api.example.com", false},
		{"SECRET_HOST", "127.0.0.1:11434", false},
		{"PASSWORD_URL", "https://api.example.com", false},
		{"PASSWD_URL", "https://api.example.com", false},
		{"CREDENTIAL_ENDPOINT", "https://api.example.com", false},
		{"HEADER_URL", "https://api.example.com", false},
		{"COOKIE_HOST", "127.0.0.1:11434", false},
		// Non-endpoint suffix or reserved key rejected
		{"OPENAI_MODEL", "https://api.example.com", false},
		{"ORBIT_BASE_URL", "https://api.example.com", false},
		// Unsafe values rejected
		{"OPENAI_BASE_URL", "https://user:pass@example.com/v1", false},
		{"OPENAI_BASE_URL", "https://api.example.com/v1?key=abc", false},
		{"OPENAI_BASE_URL", "https://api.example.com/v1#frag", false},
		{"OPENAI_BASE_URL", "ftp://api.example.com", false},
		{"OLLAMA_HOST", "127.0.0.1:70000", false},
		{"OLLAMA_HOST", "127.0.0.1:0", false},
		{"OLLAMA_HOST", "127.0.0.1:11434/path", false},
		{"OLLAMA_HOST", "127.0.0.1:11434 bad", false},
		{"OPENAI_BASE_URL", "https://api.example.com/" + strings.Repeat("a", 512), false},
	}
	for _, tc := range readableCases {
		if got := protocol.IsReadableAgentEnvValue(tc.key, tc.val); got != tc.want {
			t.Errorf("IsReadableAgentEnvValue(%q, %q) = %v, want %v", tc.key, tc.val, got, tc.want)
		}
	}

	extracted := protocol.ExtractReadableAgentEnv(map[string]string{
		"OLLAMA_HOST":     " 127.0.0.1:11434 ",
		"OPENAI_API_KEY":  "sk-secret-123",
		"OPENAI_BASE_URL": "https://api.example.com/v1",
		"AUTH_URL":        "https://auth.example.com",
	})
	if len(extracted) != 2 || extracted["OLLAMA_HOST"] != "127.0.0.1:11434" || extracted["OPENAI_BASE_URL"] != "https://api.example.com/v1" {
		t.Fatalf("unexpected ExtractReadableAgentEnv: %+v", extracted)
	}

	// Verify agent_auth capability flags remain distinct and stable.
	if protocol.RunnerCapAgentAuthV1 != "agent_auth.v1" || protocol.RunnerCapAgentAuthV2 != "agent_auth.v2" {
		t.Fatalf("unexpected agent_auth capabilities: v1=%q v2=%q", protocol.RunnerCapAgentAuthV1, protocol.RunnerCapAgentAuthV2)
	}

	// Structured ACP URL elicitation validation
	for _, okURL := range []string{
		"https://accounts.example.com/login",
		"https://api.example.com:443/oauth/start?client_id=1",
		"http://127.0.0.1:43210/deadbeef01234567",
		"http://localhost:1455/callback",
		"http://[::1]:9000/token",
	} {
		if _, ok := protocol.ValidateACPAuthElicitationURL(okURL); !ok {
			t.Errorf("expected ValidateACPAuthElicitationURL(%q) accepted", okURL)
		}
	}
	for _, badURL := range []string{
		"http://remote.example.com/login",
		"https://remote.example.com:8443/login",
		"https://user:pass@example.com/login",
		"https://example.com/login#frag",
		"javascript:alert(1)",
		"http://127.0.0.1:99999/cb",
	} {
		if _, ok := protocol.ValidateACPAuthElicitationURL(badURL); ok {
			t.Errorf("expected ValidateACPAuthElicitationURL(%q) rejected", badURL)
		}
	}

	// Multi-provider Pi / OpenCode URL validation
	for _, adp := range []protocol.Adapter{protocol.AdapterPi, protocol.AdapterOpenCode} {
		for _, okURL := range []string{
			"http://127.0.0.1:51234/randomhex998877",
			"https://github.com/login/device",
			"https://openrouter.ai/auth?callback_url=http%3A%2F%2F127.0.0.1%3A3000",
			"https://accounts.x.ai/sign-in",
			"https://kimi.com/oauth/start",
			"https://provider.example.com/oauth2/authorize?client_id=demo",
		} {
			if _, ok := protocol.ValidateAgentAuthURL(adp, "", okURL); !ok {
				t.Errorf("ValidateAgentAuthURL(%s, %q) expected accepted", adp, okURL)
			}
		}
		for _, badURL := range []string{
			"https://provider.example.com/docs/changelog",
			"http://provider.example.com/oauth/authorize",
			"https://provider.example.com:8443/oauth/authorize",
		} {
			if _, ok := protocol.ValidateAgentAuthURL(adp, "", badURL); ok {
				t.Errorf("ValidateAgentAuthURL(%s, %q) expected rejected", adp, badURL)
			}
		}
	}
}

func TestAgentAuthLogoutAndLiveTestDTOsRegisteredAndOmitEmpty(t *testing.T) {
	t.Parallel()

	exported := map[reflect.Type]bool{}
	for _, typ := range protocol.ExportedDTOTypes() {
		exported[typ] = true
	}
	for _, want := range []reflect.Type{
		reflect.TypeOf(protocol.AgentAuthProviderStatus{}),
		reflect.TypeOf(protocol.LogoutAgentAuthRequest{}),
		reflect.TypeOf(protocol.LogoutAgentAuthResponse{}),
		reflect.TypeOf(protocol.TestMachineAgentRequest{}),
	} {
		if !exported[want] {
			t.Fatalf("expected %v to be registered in ExportedDTOTypes", want)
		}
	}
	if protocol.RunnerRPCAgentAuthLogout != "agent_auth_logout" {
		t.Fatalf("unexpected RunnerRPCAgentAuthLogout: %q", protocol.RunnerRPCAgentAuthLogout)
	}

	rawView, err := json.Marshal(protocol.AgentAuthSessionView{
		SessionID: "auth_1",
		MachineID: "hub-node",
		Adapter:   protocol.AdapterCodex,
		Status:    protocol.AgentAuthError,
		Version:   2,
		UpdatedAt: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(rawView), "outputTail") {
		t.Fatalf("expected empty outputTail omitted, got %s", string(rawView))
	}

	rawProbe, err := json.Marshal(protocol.AgentProbe{
		Adapter: protocol.AdapterPi,
		State:   protocol.AgentStateReady,
		Enabled: true,
		AuthProviders: []protocol.AgentAuthProviderStatus{
			{ProviderID: "minimax-cn", Name: "MiniMax CN", Kind: "api_key", Label: "API Key", Removable: true},
		},
		UnavailableModels: map[string]string{"claude-opus-5-6[1m]": "当前账号无权使用此模型"},
		LastTest:          &protocol.AgentTestResult{OK: true, At: 10, Live: true, Model: "minimax-cn/MiniMax-M2"},
	})
	if err != nil {
		t.Fatal(err)
	}
	s := string(rawProbe)
	for _, needle := range []string{`"authProviders"`, `"removable":true`, `"unavailableModels"`, `"live":true`, `"model":"minimax-cn/MiniMax-M2"`} {
		if !strings.Contains(s, needle) {
			t.Fatalf("expected %s in marshaled AgentProbe: %s", needle, s)
		}
	}

	// Unified OutputTail & live-test error sanitizer coverage (JSON keys, vendor env vars, custom-scheme URIs).
	rawDiag := strings.Join([]string{
		`{"apiKey":"dummy12345678","x-api-key":"xkey999999","accessToken":"atoken88888","cookie":"a=1; sid=cookieSecret77"}`,
		`nested {\"apiKey\":\"escapedJsonKey777\",\"token\":\"escapedTok666\"}`,
		`env MINIMAX_API_KEY=dummy12345678 ANTHROPIC_AUTH_TOKEN="tok_vendor_5555" MY_SECRET=sec_val_4444`,
		`redirect antigravity://oauth-callback?code=SECRET_CB_111&state=s1 and com.example.app:/oauth2redirect?code=SECRET_CB_222`,
		`401 invalid api key for https://example.com/v1/chat?key=SECRET_Q_333 {"tokens":42,"token":null}`,
		`Enter device code: ABCD-12345 at https://auth.openai.com/codex/device`,
	}, "\n")
	cleanDiag := protocol.SanitizeAuthOutputTail(rawDiag)
	for _, secret := range []string{
		"dummy12345678",
		"escapedJsonKey777",
		"escapedTok666",
		"xkey999999",
		"atoken88888",
		"cookieSecret77",
		"tok_vendor_5555",
		"sec_val_4444",
		"SECRET_CB_111",
		"SECRET_CB_222",
		"SECRET_Q_333",
		"state=s1",
	} {
		if strings.Contains(cleanDiag, secret) {
			t.Fatalf("expected %q redacted by protocol.SanitizeAuthOutputTail, got:\n%s", secret, cleanDiag)
		}
	}
	for _, keep := range []string{
		"antigravity://oauth-callback",
		"com.example.app:/oauth2redirect",
		"https://example.com/v1/chat",
		"401 invalid api key",
		`"tokens":42`,
		`"token":null`,
		"ABCD-12345",
		"https://auth.openai.com/codex/device",
	} {
		if !strings.Contains(cleanDiag, keep) {
			t.Fatalf("expected %q preserved by protocol.SanitizeAuthOutputTail, got:\n%s", keep, cleanDiag)
		}
	}

	// Unclosed/truncated quoted sensitive fields at EOL and hyphen-segmented sensitive values
	// (e.g. UUID-shaped tokens/keys) MUST be redacted unconditionally (never exempted as device codes),
	// while genuine 2-segment short device codes remain readable.
	uuidSecret := "12345678-1234-1234-abcd-12345678"
	edgeInputs := []struct {
		name      string
		raw       string
		mustHide  []string
		mustKeep  []string
	}{
		{
			name:     "unclosed_json_double_quote",
			raw:      `{"apiKey":"dummy12345678`,
			mustHide: []string{"dummy12345678"},
			mustKeep: []string{`"apiKey":"[REDACTED]`},
		},
		{
			name:     "unclosed_escaped_json_and_single_quote",
			raw:      "{\\\"apiKey\\\":\\\"escapedTrunc999\n{'password':'passTrunc555\n{\"token\":\"tokTrunc777",
			mustHide: []string{"escapedTrunc999", "passTrunc555", "tokTrunc777"},
			mustKeep: []string{`\"apiKey\":\"[REDACTED]`, `'password':'[REDACTED]`, `"token":"[REDACTED]`},
		},
		{
			name: "hyphen_segmented_sensitive_values_never_exempt",
			raw: strings.Join([]string{
				`{"apiKey":"` + uuidSecret + `","token":"` + uuidSecret + `","secret":"` + uuidSecret + `"}`,
				`api_key=` + uuidSecret + ` access_token=` + uuidSecret + ` refresh_token=` + uuidSecret,
				`auth_token=` + uuidSecret + ` password=` + uuidSecret + ` authorization=` + uuidSecret,
				`code=` + uuidSecret + ` Device code: ABCD-12345 code=ABCD12-345678`,
			}, "\n"),
			mustHide: []string{uuidSecret},
			mustKeep: []string{"ABCD-12345", "code=ABCD12-345678"},
		},
	}
	for _, tc := range edgeInputs {
		got := protocol.SanitizeAuthOutputTail(tc.raw)
		for _, secret := range tc.mustHide {
			if strings.Contains(got, secret) {
				t.Fatalf("%s: expected %q redacted, got:\n%s", tc.name, secret, got)
			}
		}
		for _, keep := range tc.mustKeep {
			if !strings.Contains(got, keep) {
				t.Fatalf("%s: expected %q preserved, got:\n%s", tc.name, keep, got)
			}
		}
	}
}
