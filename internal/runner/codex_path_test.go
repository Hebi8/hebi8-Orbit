package runner

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	acp "github.com/coder/acp-go-sdk"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

func codexTestManager(t *testing.T) (*AgentManager, string, string, string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX fake ACP bridge")
	}
	t.Setenv("CODEX_PATH", "")
	if err := os.Unsetenv("CODEX_PATH"); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	modules := filepath.Join(dir, "acp-adapters", "node_modules")
	local := filepath.Join(dir, "bin")
	managed := filepath.Join(modules, ".bin")
	bundle := filepath.Join(modules, "@openai", "codex")
	for _, path := range []string{local, managed, bundle} {
		if err := os.MkdirAll(path, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	m := NewAgentManager(AgentManagerConfig{DataDir: dir})
	m.mergedPATH = strings.Join([]string{local, "/bin", "/usr/bin", managed}, string(os.PathListSeparator))
	return m, filepath.Join(local, "codex"), filepath.Join(managed, "codex-acp"), filepath.Join(bundle, "package.json")
}

func TestCodexPathSelection(t *testing.T) {
	m, cli, bridge, pkg := codexTestManager(t)
	if got := m.codexPath(protocol.AdapterCodex, bridge, nil); got != "" {
		t.Fatalf("no CLI, got %q", got)
	}
	write := func(path, body string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	counter := filepath.Join(m.cfg.DataDir, "versions")
	script := func(v string) string {
		return fmt.Sprintf("#!/bin/sh\n[ \"$1\" = --version ] || exit 1\necho probe >> %q\necho codex-cli %s\n", counter, v)
	}
	write(cli, script("0.177.4"))
	write(filepath.Join(filepath.Dir(bridge), "codex"), script("0.171.0"))
	write(bridge, "#!/bin/sh\nexit 0\n")

	for _, tc := range []struct {
		bundled string
		want    string
	}{
		{"", cli}, {"0.99.9", cli}, {"0.177.4", cli}, {"0.177.4-beta.2", cli}, {"0.177.10", ""}, {"0.178.0", ""},
	} {
		if tc.bundled != "" {
			write(pkg, fmt.Sprintf(`{"version":%q}`, tc.bundled))
		}
		if got := m.codexPath(protocol.AdapterCodex, bridge, nil); got != tc.want {
			t.Errorf("bundled %s got %q, want %q", tc.bundled, got, tc.want)
		}
	}
	if got := m.codexPath(protocol.AdapterCodex, filepath.Join(m.cfg.DataDir, "acp-adapters-other", "codex-acp"), nil); got != cli {
		t.Fatalf("non-managed bridge got %q", got)
	}
	oldSig, _ := m.DriverSignatureFor(protocol.AdapterCodex)
	atomicReplaceExecutable(t, cli, script("0.179.0"), nil)
	drv, sig, ok := m.BuildDriverFor(protocol.AdapterCodex)
	if !ok || sig == oldSig || !slices.Contains(drv.buildEnv(), "CODEX_PATH="+cli) {
		t.Fatal("CLI replacement should refresh the driver and its environment")
	}
	atomicReplaceExecutable(t, cli, script("unknown"), nil)
	if m.codexPath(protocol.AdapterCodex, bridge, nil) != "" {
		t.Fatal("unknown CLI version must not override a known bundle")
	}
	if count, err := os.ReadFile(counter); err != nil || strings.Count(string(count), "probe") != 3 {
		t.Fatalf("expected one version probe per executable, got %q (%v)", count, err)
	}
}

func TestCodexExplicitOverrides(t *testing.T) {
	m, cli, bridge, _ := codexTestManager(t)
	if err := os.WriteFile(cli, []byte("#!/bin/sh\necho codex-cli 0.177.4\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/opt/project/codex", ""} {
		drv := m.buildDriver(protocol.AdapterCodex, bridge, nil, map[string]string{"CODEX_PATH": path})
		if !slices.Contains(drv.buildEnv(), "CODEX_PATH="+path) {
			t.Errorf("lost project override %q", path)
		}
	}
	if got := m.codexPath(protocol.AdapterClaude, bridge, nil); got != "" {
		t.Fatal("unexpected override for Claude")
	}
	for _, path := range []string{"/opt/local/codex", ""} {
		t.Setenv("CODEX_PATH", path)
		drv := m.buildDriver(protocol.AdapterCodex, bridge, nil, nil)
		if !slices.Contains(drv.buildEnv(), "CODEX_PATH="+path) {
			t.Errorf("lost process override %q", path)
		}
	}
	if m.codexCLIKey != "" {
		t.Fatal("explicit overrides should skip version probes")
	}
}

func TestCodexProbeAndActiveTestUseSameCLIAndModelEfforts(t *testing.T) {
	m, cli, bridge, _ := codexTestManager(t)
	if err := os.WriteFile(cli, []byte("#!/bin/sh\necho codex-cli 0.177.4\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(m.cfg.DataDir, "bridge.log")
	script := buildFakeACPScript(t, fakeACPScriptOpts{Tag: "codex", LogFile: logPath, EnvLogVar: "CODEX_PATH"})
	script = strings.Replace(script, `"configOptions":`, `"models":{"availableModels":[{"modelId":"gpt-6.3-astra[persistent]"}]},"configOptions":`, 1)
	if err := os.WriteFile(bridge, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	probe := m.ProbeOne(t.Context(), protocol.AdapterCodex)
	if !slices.Equal(probe.Efforts, []string{"persistent"}) {
		t.Fatalf("probe dropped model variants: %+v", probe)
	}
	tested, _, err := m.TestAgent(t.Context(), protocol.AdapterCodex)
	if err != nil || !slices.Equal(tested.Efforts, probe.Efforts) {
		t.Fatalf("active test lost model variants: %+v, %v", tested, err)
	}
	log, err := os.ReadFile(logPath)
	if err != nil || strings.Count(string(log), "session/new||"+cli+"\n") != 3 {
		t.Fatalf("unexpected probe and active test environments: %s (%v)", log, err)
	}
}

func TestExtractSessionCapabilitiesModelEfforts(t *testing.T) {
	t.Parallel()
	ids := []string{"standard", "model[high]", "gpt-6.3-astra[persistent]", "other[high]", "m[]", "m[low]x", "[x]", "m[nested[x]]", "m[ultra]"}
	for _, id := range []string{"effort", "thought_level", "reasoning_effort"} {
		resp := acp.NewSessionResponse{ConfigOptions: []acp.SessionConfigOption{makeSelectOpt(id, "", "low", "low", "high")}}
		caps := extractSessionCapabilities(resp, ids...)
		if caps.defaultEffort != "low" || !slices.Equal(caps.efforts, []string{"low", "high", "persistent", "ultra"}) {
			t.Fatalf("%s efforts: %v default %q", id, caps.efforts, caps.defaultEffort)
		}
	}
	if got := extractSessionCapabilities(acp.NewSessionResponse{}, ids...).efforts; !slices.Equal(got, []string{"high", "persistent", "ultra"}) {
		t.Fatalf("models-only efforts: %v", got)
	}
	empty := acp.NewSessionResponse{ConfigOptions: []acp.SessionConfigOption{makeSelectOpt("effort", "", "")}}
	if got := extractSessionCapabilities(empty, ids...).efforts; len(got) != 0 {
		t.Fatalf("explicitly empty effort option: %v", got)
	}
}

func TestLazyOrbitToolMatch(t *testing.T) {
	t.Parallel()
	const srv = "orbit1234abcd"
	match := func(name, server, input string, kind acp.ToolKind) (string, bool) {
		return matchOrbitBuiltinMCPTool(acp.RequestPermissionRequest{ToolCall: acp.ToolCallUpdate{
			Name: acp.PatchSet(name), Title: acp.PatchSet("call_mcp_tool"), Kind: acp.PatchSet(kind), RawInput: acp.PatchSet(json.RawMessage(input)),
		}}, server)
	}
	for tool := range orbitBuiltinMCPTools {
		for _, keys := range [][2]string{{"ServerName", "ToolName"}, {"serverName", "toolName"}, {"server_name", "tool_name"}} {
			input := fmt.Sprintf(`{%q:" ORBIT1234ABCD ",%q:" %s ","Arguments":{"x":1}}`, keys[0], keys[1], strings.ToUpper(tool))
			if got, ok := match(" Call_MCP_Tool ", srv, input, acp.ToolKindOther); !ok || got != tool {
				t.Fatalf("unexpected result for %s: %q, %t", input, got, ok)
			}
		}
	}
	const good = `{"ServerName":"orbit1234abcd","ToolName":"orbit_list_children"}`
	for _, kind := range []acp.ToolKind{acp.ToolKindExecute, acp.ToolKindEdit, acp.ToolKindMove, acp.ToolKindDelete} {
		if _, ok := match("call_mcp_tool", srv, good, kind); ok {
			t.Errorf("accepted tool kind %q", kind)
		}
	}
	for _, input := range []string{"", "{", "null", "[]", `{"Arguments":` + good + `}`,
		`{"ServerName":"orbit","ToolName":"orbit_list_children"}`,
		`{"ServerName":"orbitdeadbeef","ToolName":"orbit_list_children"}`,
		`{"ServerName":"orbit1234abcd","ToolName":"orbit_unknown"}`,
		`{"SERVERNAME":"orbit1234abcd","ToolName":"orbit_list_children"}`,
		`{"ServerName":"orbit1234abcd","ToolName":123}`,
		`{"ServerName":"orbit1234abcd","server_name":"foreign","ToolName":"bus_read"}`,
		`{"ServerName":"","server_name":"orbit1234abcd","ToolName":"bus_read"}`,
	} {
		if _, ok := match("call_mcp_tool", srv, input, acp.ToolKindOther); ok {
			t.Errorf("unexpected match for %q", input)
		}
	}
	for _, server := range []string{"", "orbit"} {
		if _, ok := match("call_mcp_tool", server, fmt.Sprintf(`{"ServerName":%q,"ToolName":"bus_read"}`, server), acp.ToolKindOther); ok {
			t.Fatalf("accepted static server %q", server)
		}
	}
	if _, ok := match("", srv, good, acp.ToolKindOther); ok {
		t.Fatal("matched Title without a structured Name")
	}
}

func TestManagedBridgeLastInShellPATH(t *testing.T) {
	m, cli, bridge, _ := codexTestManager(t)
	managed, local := filepath.Dir(bridge), filepath.Dir(cli)
	for _, p := range []string{cli, bridge, filepath.Join(managed, "codex"), filepath.Join(local, "codex-acp")} {
		if err := os.WriteFile(p, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("SHELL", filepath.Join(local, "no-login-shell"))
	t.Setenv("PATH", strings.Join([]string{managed, local, "/bin"}, string(os.PathListSeparator)))
	m.mergedPATH = resolveLoginShellPATH(m.cfg.DataDir, "")
	parts := filepath.SplitList(m.mergedPATH)
	if slices.Index(parts, managed) != len(parts)-1 || !slices.Contains(parts, local) {
		t.Fatalf("managed npm binaries must follow user paths: %v", parts)
	}
	if bin, _, source, _ := m.resolveBridgeBinary(protocol.AdapterCodex, protocol.RunnerAgentConfig{}); bin != bridge || source != "managed" {
		t.Fatalf("expected the managed bridge, got %q from %q", bin, source)
	}
}

func TestApplyAndVerifyConfigSelectsModelBeforeEffort(t *testing.T) {
	t.Parallel()
	r := &Runner{}
	for _, key := range []string{"effort", "thought_level", "reasoning_effort"} {
		t.Run(key, func(t *testing.T) {
			const model = "gpt-6.3-astra"
			// Only the model change response advertises the model's effort option.
			drv := &stubAdapterDriver{sessionOpts: []acp.SessionConfigOption{
				makeSelectOpt("model", acp.SessionConfigOptionCategoryModel, model, model),
				makeSelectOpt("reasoning_effort", acp.SessionConfigOptionCategoryThoughtLevel, "high", "high", "persistent"),
			}}
			initial := []acp.SessionConfigOption{makeSelectOpt("model", acp.SessionConfigOptionCategoryModel, "default", "default", model)}
			_, _, err := r.applyAndVerifyConfig(t.Context(), drv, "sid", map[string]string{"model": model, key: "persistent"}, initial, nil)
			if err != nil {
				t.Fatal(err)
			}
			calls := drv.setConfigCalls
			if len(calls) != 2 || calls[0].id != "model" || calls[0].val != model || calls[1].id != "reasoning_effort" || calls[1].val != "persistent" {
				t.Fatalf("unexpected config order: %+v", calls)
			}
		})
	}
}

func TestLazyOrbitPermissionDoesNotMarkFolderWrites(t *testing.T) {
	t.Parallel()
	r, err := New(t.Context(), Config{MachineID: "mac-node", DataDir: t.TempDir(), Driver: &stubAdapterDriver{}})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close(t.Context())
	att := &attemptContext{
		dispatch:    protocol.AttemptDispatchFrame{AttemptID: "att", LeaseToken: "lease"},
		appliedMode: "auto",
		slot:        &sessionSlot{adapter: protocol.AdapterAgy, orbitMCPAttached: true, orbitMCPServerName: "orbit1234abcd", delegateToken: "fixture"},
	}
	r.sessionOwner["session"] = "att"
	r.attempts["att"] = att
	for _, tool := range []string{"orbit_list_children", "orbit_board_post"} {
		input := json.RawMessage(fmt.Sprintf(`{"ServerName":"orbit1234abcd","ToolName":%q}`, tool))
		resp, err := r.handlePermissionRequest(t.Context(), acp.RequestPermissionRequest{
			SessionId: "session", ToolCall: acp.ToolCallUpdate{ToolCallId: "tool", Name: acp.PatchSet("call_mcp_tool"), RawInput: acp.PatchSet(input)},
			Options: []acp.PermissionOption{{OptionId: "once", Kind: acp.PermissionOptionKindAllowOnce}},
		})
		if err != nil || resp.Outcome.Selected == nil || att.performedNonReadOnlyTool {
			t.Fatalf("unexpected result for %s: %v %+v, marked write=%t", tool, err, resp.Outcome, att.performedNonReadOnlyTool)
		}
	}
}
