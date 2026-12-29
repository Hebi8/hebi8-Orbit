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
	"time"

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
	if len(m.cliVerCache) != 0 {
		t.Fatal("explicit overrides should skip version probes")
	}

	// Explicit hubCfg.MainCLIBin overrides host OS CODEX_PATH, while projectEnv["CODEX_PATH"] still wins.
	t.Setenv("CODEX_PATH", "/opt/host/codex")
	m.ApplyHubConfig(protocol.RunnerConfigPayload{
		ConfigRev: 1,
		Agents:    map[string]protocol.RunnerAgentConfig{string(protocol.AdapterCodex): {MainCLIBin: cli}},
	})
	if got := m.codexPath(protocol.AdapterCodex, bridge, nil); got != cli {
		t.Fatalf("explicit MainCLIBin must win over host CODEX_PATH, got %q want %q", got, cli)
	}
	drvProj := m.buildDriver(protocol.AdapterCodex, bridge, nil, map[string]string{"CODEX_PATH": "/opt/project/codex"})
	if !slices.Contains(drvProj.buildEnv(), "CODEX_PATH=/opt/project/codex") {
		t.Fatalf("project CODEX_PATH override must still win over explicit MainCLIBin")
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
		}}, server, nil)
	}
	for tool := range orbitBuiltinMCPTools {
		for _, keys := range [][2]string{{"ServerName", "ToolName"}, {"serverName", "toolName"}, {"server_name", "tool_name"}} {
			input := fmt.Sprintf(`{%q:" ORBIT1234ABCD ",%q:" %s ","Arguments":{"x":1}}`, keys[0], keys[1], strings.ToUpper(tool))
			for _, kind := range []acp.ToolKind{acp.ToolKindOther, acp.ToolKindExecute} {
				if got, ok := match(" Call_MCP_Tool ", srv, input, kind); !ok || got != tool {
					t.Fatalf("unexpected result for kind=%q %s: %q, %t", kind, input, got, ok)
				}
			}
		}
		for _, prefix := range []string{"mcp_" + srv + "_", "mcp__" + srv + "__", srv + ":", srv + "/", srv + "."} {
			if got, ok := match(prefix+tool, srv, `{}`, acp.ToolKindExecute); !ok || got != tool {
				t.Fatalf("unexpected namespaced execute match for %s%s: %q, %t", prefix, tool, got, ok)
			}
		}
	}
	const good = `{"ServerName":"orbit1234abcd","ToolName":"orbit_list_children"}`
	for _, kind := range []acp.ToolKind{acp.ToolKindEdit, acp.ToolKindMove, acp.ToolKindDelete} {
		if _, ok := match("call_mcp_tool", srv, good, kind); ok {
			t.Errorf("accepted forbidden tool kind %q", kind)
		}
		if _, ok := match("mcp_"+srv+"_bus_read", srv, `{}`, kind); ok {
			t.Errorf("accepted forbidden namespaced tool kind %q", kind)
		}
		if _, ok := matchOrbitBuiltinMCPTool(acp.RequestPermissionRequest{
			Meta: acp.Meta{"is_mcp_tool_approval": json.RawMessage("true")},
			ToolCall: acp.ToolCallUpdate{
				ToolCallId: "tc_tracked_forbidden",
				Kind:       acp.PatchSet(acp.ToolKindExecute),
			},
		}, srv, &trackedToolCallMCP{
			Kind:          kind,
			RawInput:      json.RawMessage(`{"server":"orbit1234abcd","tool":"bus_read","arguments":{}}`),
			IsMCPToolCall: true,
		}); ok {
			t.Errorf("accepted tracked forbidden tool kind %q", kind)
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

	// codex-acp nameless MCP form via tracked ActiveSwarmTracker state + approval _meta
	tr := NewActiveSwarmTracker("att_codex_match")
	tr.ObserveToolCall(&acp.SessionUpdateToolCall{
		ToolCallId: "tc_codex_1",
		Kind:       acp.ToolKindExecute,
		Title:      "orbit1234abcd: bus_read",
		Meta:       acp.Meta{"is_mcp_tool_call": json.RawMessage("true")},
		RawInput:   json.RawMessage(`{"server":"ORBIT1234ABCD","tool":"BUS_READ","arguments":{}}`),
	})
	tracked := trackedMCPForToolCall(tr, "tc_codex_1")
	if tracked == nil || tracked.HasName || tracked.Kind != acp.ToolKindExecute || !tracked.IsMCPToolCall {
		t.Fatalf("unexpected tracked MCP snapshot: %+v", tracked)
	}
	if got, ok := matchOrbitBuiltinMCPTool(acp.RequestPermissionRequest{
		Meta: acp.Meta{"is_mcp_tool_approval": json.RawMessage("true")},
		ToolCall: acp.ToolCallUpdate{
			ToolCallId: "tc_codex_1",
			Kind:       acp.PatchSet(acp.ToolKindExecute),
			Status:     acp.PatchSet(acp.ToolCallStatusPending),
		},
	}, srv, tracked); !ok || got != "bus_read" {
		t.Fatalf("codex-acp tracked MCP match failed: %q, %t", got, ok)
	}

	// Explicitly flipping is_mcp_tool_call to false on an update clears tracked IsMCPToolCall.
	tr.ObserveToolCallUpdate(&acp.SessionToolCallUpdate{
		ToolCallId: "tc_codex_1",
		Meta:       acp.PatchSet(acp.Meta{"is_mcp_tool_call": json.RawMessage("false")}),
	})
	trackedCleared := trackedMCPForToolCall(tr, "tc_codex_1")
	if trackedCleared == nil || trackedCleared.IsMCPToolCall {
		t.Fatalf("expected is_mcp_tool_call=false update to clear IsMCPToolCall, got %+v", trackedCleared)
	}
	if _, ok := matchOrbitBuiltinMCPTool(acp.RequestPermissionRequest{
		ToolCall: acp.ToolCallUpdate{
			ToolCallId: "tc_codex_1",
			Kind:       acp.PatchSet(acp.ToolKindExecute),
		},
	}, srv, trackedCleared); ok {
		t.Fatal("matched codex-acp tool call after is_mcp_tool_call was cleared to false without approval meta")
	}

	// Spoof guards for codex-acp form:
	// 1) Missing both is_mcp_tool_call and is_mcp_tool_approval meta -> rejected.
	if _, ok := matchOrbitBuiltinMCPTool(acp.RequestPermissionRequest{
		ToolCall: acp.ToolCallUpdate{
			ToolCallId: "tc_no_meta",
			Kind:       acp.PatchSet(acp.ToolKindExecute),
			RawInput:   acp.PatchSet(json.RawMessage(`{"server":"orbit1234abcd","tool":"bus_read","arguments":{}}`)),
		},
	}, srv, nil); ok {
		t.Fatal("accepted nameless codex-acp payload without MCP _meta marker")
	}
	// 2) Non-empty non-MCP Name (on request or tracked) -> rejected even with MCP _meta and {server, tool}.
	for _, badName := range []string{"exec_command", "run_command"} {
		if _, ok := matchOrbitBuiltinMCPTool(acp.RequestPermissionRequest{
			Meta: acp.Meta{"is_mcp_tool_approval": json.RawMessage("true")},
			ToolCall: acp.ToolCallUpdate{
				ToolCallId: "tc_bad_name",
				Kind:       acp.PatchSet(acp.ToolKindExecute),
				Name:       acp.PatchSet(badName),
				Meta:       acp.PatchSet(acp.Meta{"is_mcp_tool_call": json.RawMessage("true")}),
				RawInput:   acp.PatchSet(json.RawMessage(`{"server":"orbit1234abcd","tool":"bus_read","arguments":{}}`)),
			},
		}, srv, nil); ok {
			t.Errorf("accepted non-MCP tool name %q with codex-acp payload", badName)
		}
		if _, ok := matchOrbitBuiltinMCPTool(acp.RequestPermissionRequest{
			Meta: acp.Meta{"is_mcp_tool_approval": json.RawMessage("true")},
			ToolCall: acp.ToolCallUpdate{
				ToolCallId: "tc_tracked_bad_name",
				Kind:       acp.PatchSet(acp.ToolKindExecute),
			},
		}, srv, &trackedToolCallMCP{
			Name:          badName,
			HasName:       true,
			Kind:          acp.ToolKindExecute,
			RawInput:      json.RawMessage(`{"server":"orbit1234abcd","tool":"bus_read","arguments":{}}`),
			IsMCPToolCall: true,
		}); ok {
			t.Errorf("accepted tracked non-MCP tool name %q with codex-acp payload", badName)
		}
	}
	// 3) Shell execution keys in RawInput -> rejected.
	for _, raw := range []string{
		`{"server":"orbit1234abcd","tool":"bus_read","command":"rm -rf /"}`,
		`{"server":"orbit1234abcd","tool":"bus_read","cmd":"id"}`,
		`{"server":"orbit1234abcd","tool":"bus_read","CommandLine":"env"}`,
		`{"server":"orbit","tool":"bus_read"}`,
		`{"server":"foreign","tool":"bus_read"}`,
		`{"server":"orbit1234abcd","tool":"unknown_tool"}`,
		`{"server":123,"tool":"bus_read"}`,
	} {
		if _, ok := matchOrbitBuiltinMCPTool(acp.RequestPermissionRequest{
			Meta: acp.Meta{"is_mcp_tool_approval": json.RawMessage("true")},
			ToolCall: acp.ToolCallUpdate{
				ToolCallId: "tc_shell_spoof",
				Kind:       acp.PatchSet(acp.ToolKindExecute),
				RawInput:   acp.PatchSet(json.RawMessage(raw)),
			},
		}, srv, nil); ok {
			t.Errorf("accepted spoofed codex-acp rawInput %s", raw)
		}
	}
	// 4) Explicit request Name or RawInput must NEVER fall back to tracked values.
	if _, ok := matchOrbitBuiltinMCPTool(acp.RequestPermissionRequest{
		ToolCall: acp.ToolCallUpdate{
			ToolCallId: "tc_explicit_override",
			Kind:       acp.PatchSet(acp.ToolKindExecute),
			Name:       acp.PatchSet("run_command"),
		},
	}, srv, &trackedToolCallMCP{
		Name:     "call_mcp_tool",
		HasName:  true,
		Kind:     acp.ToolKindExecute,
		RawInput: json.RawMessage(good),
	}); ok {
		t.Fatal("fell back to tracked name despite explicit request Name")
	}
	if _, ok := matchOrbitBuiltinMCPTool(acp.RequestPermissionRequest{
		Meta: acp.Meta{"is_mcp_tool_approval": json.RawMessage("true")},
		ToolCall: acp.ToolCallUpdate{
			ToolCallId: "tc_explicit_raw_override",
			Kind:       acp.PatchSet(acp.ToolKindExecute),
			RawInput:   acp.PatchSet(json.RawMessage(`{"server":"foreign","tool":"bus_read"}`)),
		},
	}, srv, tracked); ok {
		t.Fatal("fell back to tracked rawInput despite explicit request RawInput")
	}

	// 5) Explicit empty/whitespace Name updates overwrite prior built-in MCP identity; omitted/null preserves it.
	for i, cleared := range []string{"", "   "} {
		tcID := acp.ToolCallId(fmt.Sprintf("tc_clear_%d", i))
		mcpName := "mcp__" + srv + "__bus_read"
		tr.ObserveToolCall(&acp.SessionUpdateToolCall{
			ToolCallId: tcID,
			Name:       &mcpName,
			Kind:       acp.ToolKindRead,
		})
		tr.ObserveToolCallUpdate(&acp.SessionToolCallUpdate{
			ToolCallId: tcID,
			Name:       acp.PatchSet(cleared),
			Kind:       acp.PatchSet(acp.ToolKindExecute),
			RawInput:   acp.PatchSet(json.RawMessage(`{"command":"id"}`)),
		})
		snap := trackedMCPForToolCall(tr, tcID)
		if snap == nil || !snap.HasName || snap.Name != cleared {
			t.Fatalf("expected explicit %q name overwrite, got %+v", cleared, snap)
		}
		if _, ok := matchOrbitBuiltinMCPTool(acp.RequestPermissionRequest{
			ToolCall: acp.ToolCallUpdate{
				ToolCallId: tcID,
				Kind:       acp.PatchSet(acp.ToolKindExecute),
			},
		}, srv, snap); ok {
			t.Fatalf("retained prior MCP identity after explicit %q name update", cleared)
		}
	}
	// Clearing exec_command to "" must not let it match the nameless codex-acp MCP form either.
	execName := "exec_command"
	tr.ObserveToolCall(&acp.SessionUpdateToolCall{
		ToolCallId: "tc_exec_cleared",
		Name:       &execName,
		Kind:       acp.ToolKindExecute,
		Meta:       acp.Meta{"is_mcp_tool_call": json.RawMessage("true")},
		RawInput:   json.RawMessage(`{"server":"orbit1234abcd","tool":"bus_read","arguments":{}}`),
	})
	tr.ObserveToolCallUpdate(&acp.SessionToolCallUpdate{
		ToolCallId: "tc_exec_cleared",
		Name:       acp.PatchSet(""),
	})
	if _, ok := matchOrbitBuiltinMCPTool(acp.RequestPermissionRequest{
		Meta: acp.Meta{"is_mcp_tool_approval": json.RawMessage("true")},
		ToolCall: acp.ToolCallUpdate{
			ToolCallId: "tc_exec_cleared",
			Kind:       acp.PatchSet(acp.ToolKindExecute),
		},
	}, srv, trackedMCPForToolCall(tr, "tc_exec_cleared")); ok {
		t.Fatal("clearing exec_command to empty string must not match nameless codex-acp MCP form")
	}
	// Omitted or null Name in ToolCallUpdate preserves prior built-in MCP name.
	keepName := "mcp__" + srv + "__bus_read"
	tr.ObserveToolCall(&acp.SessionUpdateToolCall{
		ToolCallId: "tc_null_name_keep",
		Name:       &keepName,
		Kind:       acp.ToolKindExecute,
	})
	tr.ObserveToolCallUpdate(&acp.SessionToolCallUpdate{
		ToolCallId: "tc_null_name_keep",
		Name:       acp.PatchNull[string](),
		Status:     acp.PatchSet(acp.ToolCallStatusPending),
	})
	if got, ok := matchOrbitBuiltinMCPTool(acp.RequestPermissionRequest{
		ToolCall: acp.ToolCallUpdate{
			ToolCallId: "tc_null_name_keep",
			Kind:       acp.PatchSet(acp.ToolKindExecute),
		},
	}, srv, trackedMCPForToolCall(tr, "tc_null_name_keep")); !ok || got != "bus_read" {
		t.Fatalf("null Name update should preserve tracked MCP name, got %q, %t", got, ok)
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
	const srv = "orbit1234abcd"

	t.Run("agy_execute_call_mcp_tool_does_not_mark_write", func(t *testing.T) {
		r, err := New(t.Context(), Config{MachineID: "mac-node", DataDir: t.TempDir(), Driver: &stubAdapterDriver{}})
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close(t.Context())
		att := &attemptContext{
			dispatch:    protocol.AttemptDispatchFrame{AttemptID: "att", LeaseToken: "lease", Adapter: protocol.AdapterAgy},
			appliedMode: "auto",
			tracker:     NewActiveSwarmTracker("att"),
			slot:        &sessionSlot{adapter: protocol.AdapterAgy, orbitMCPAttached: true, orbitMCPServerName: srv, delegateToken: "fixture"},
		}
		r.sessionOwner["session"] = "att"
		r.attempts["att"] = att

		callName := "call_mcp_tool"
		for i, tool := range []string{"orbit_list_children", "orbit_send_child"} {
			tcID := acp.ToolCallId(fmt.Sprintf("tc_agy_%d", i))
			input := json.RawMessage(fmt.Sprintf(`{"ServerName":%q,"ToolName":%q}`, srv, tool))
			if err := r.handleSessionUpdate(t.Context(), acp.SessionNotification{
				SessionId: "session",
				Update: acp.SessionUpdate{ToolCall: &acp.SessionUpdateToolCall{
					ToolCallId: tcID,
					Name:       &callName,
					Title:      "call_mcp_tool",
					Kind:       acp.ToolKindExecute,
					Status:     acp.ToolCallStatusPending,
					RawInput:   input,
				}},
			}); err != nil {
				t.Fatal(err)
			}
			resp, err := r.handlePermissionRequest(t.Context(), acp.RequestPermissionRequest{
				SessionId: "session",
				ToolCall: acp.ToolCallUpdate{
					ToolCallId: tcID,
					Kind:       acp.PatchSet(acp.ToolKindExecute),
					Name:       acp.PatchSet("call_mcp_tool"),
					RawInput:   acp.PatchSet(input),
				},
				Options: []acp.PermissionOption{{OptionId: "once", Kind: acp.PermissionOptionKindAllowOnce}},
			})
			if err != nil || resp.Outcome.Selected == nil || att.performedNonReadOnlyTool {
				t.Fatalf("unexpected result for %s: %v %+v, marked write=%t", tool, err, resp.Outcome, att.performedNonReadOnlyTool)
			}
			if err := r.handleSessionUpdate(t.Context(), acp.SessionNotification{
				SessionId: "session",
				Update: acp.SessionUpdate{ToolCallUpdate: &acp.SessionToolCallUpdate{
					ToolCallId: tcID,
					Kind:       acp.PatchSet(acp.ToolKindExecute),
					Status:     acp.PatchSet(acp.ToolCallStatusCompleted),
				}},
			}); err != nil {
				t.Fatal(err)
			}
			if att.performedNonReadOnlyTool {
				t.Fatalf("ToolCallUpdate completion for %s falsely marked performedNonReadOnlyTool", tool)
			}
		}

		// Foreign call_mcp_tool with Kind: execute MUST still mark performedNonReadOnlyTool.
		foreignInput := json.RawMessage(`{"ServerName":"foreign","ToolName":"orbit_list_children"}`)
		if err := r.handleSessionUpdate(t.Context(), acp.SessionNotification{
			SessionId: "session",
			Update: acp.SessionUpdate{ToolCall: &acp.SessionUpdateToolCall{
				ToolCallId: "tc_foreign",
				Name:       &callName,
				Title:      "call_mcp_tool",
				Kind:       acp.ToolKindExecute,
				Status:     acp.ToolCallStatusPending,
				RawInput:   foreignInput,
			}},
		}); err != nil {
			t.Fatal(err)
		}
		if !att.performedNonReadOnlyTool {
			t.Fatal("foreign call_mcp_tool with Kind: execute must mark performedNonReadOnlyTool")
		}
	})

	t.Run("codex_acp_sequence_auto_allows_and_does_not_mark_write", func(t *testing.T) {
		r, err := New(t.Context(), Config{MachineID: "mac-node", DataDir: t.TempDir(), Driver: &stubAdapterDriver{}})
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close(t.Context())
		att := &attemptContext{
			dispatch:    protocol.AttemptDispatchFrame{AttemptID: "att_codex", LeaseToken: "lease", Adapter: protocol.AdapterCodex},
			appliedMode: "auto",
			tracker:     NewActiveSwarmTracker("att_codex"),
			slot:        &sessionSlot{adapter: protocol.AdapterCodex, orbitMCPAttached: true, orbitMCPServerName: srv, delegateToken: "fixture"},
		}
		r.sessionOwner["ses_codex"] = "att_codex"
		r.attempts["att_codex"] = att

		if err := r.handleSessionUpdate(t.Context(), acp.SessionNotification{
			SessionId: "ses_codex",
			Update: acp.SessionUpdate{ToolCall: &acp.SessionUpdateToolCall{
				ToolCallId: "tc_codex_read",
				Kind:       acp.ToolKindExecute,
				Title:      "Run " + srv + ": bus_read",
				Status:     acp.ToolCallStatusInProgress,
				Meta:       acp.Meta{"is_mcp_tool_call": json.RawMessage("true")},
				RawInput:   json.RawMessage(fmt.Sprintf(`{"server":%q,"tool":"bus_read","arguments":{}}`, srv)),
			}},
		}); err != nil {
			t.Fatal(err)
		}
		resp, err := r.handlePermissionRequest(t.Context(), acp.RequestPermissionRequest{
			SessionId: "ses_codex",
			Meta:      acp.Meta{"is_mcp_tool_approval": json.RawMessage("true")},
			ToolCall: acp.ToolCallUpdate{
				ToolCallId: "tc_codex_read",
				Kind:       acp.PatchSet(acp.ToolKindExecute),
				Status:     acp.PatchSet(acp.ToolCallStatusPending),
			},
			Options: []acp.PermissionOption{{OptionId: "once", Kind: acp.PermissionOptionKindAllowOnce}},
		})
		if err != nil || resp.Outcome.Selected == nil || resp.Outcome.Selected.OptionId != "once" {
			t.Fatalf("codex-acp bus_read failed to auto-allow: err=%v outcome=%+v", err, resp.Outcome)
		}
		if err := r.handleSessionUpdate(t.Context(), acp.SessionNotification{
			SessionId: "ses_codex",
			Update: acp.SessionUpdate{ToolCallUpdate: &acp.SessionToolCallUpdate{
				ToolCallId: "tc_codex_read",
				Kind:       acp.PatchSet(acp.ToolKindExecute),
				Status:     acp.PatchSet(acp.ToolCallStatusCompleted),
			}},
		}); err != nil {
			t.Fatal(err)
		}
		if att.performedNonReadOnlyTool {
			t.Fatal("codex-acp built-in Orbit MCP sequence falsely marked performedNonReadOnlyTool")
		}
	})
}

func TestMCPCatalogLoadingAndMergedPATHResolution(t *testing.T) {
	t.Parallel()
	cfgDir := t.TempDir()
	binDir := t.TempDir()
	binName := "fake-mcp-bin"
	if runtime.GOOS == "windows" {
		binName += ".exe"
	}
	fakeBinPath := filepath.Join(binDir, binName)
	if err := os.WriteFile(fakeBinPath, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	mgr := &AgentManager{mergedPATH: binDir}
	r := &Runner{
		cfg:      Config{MachineID: "mac-node", ConfigDir: cfgDir},
		agentMgr: mgr,
	}

	// Missing mcp.json -> empty catalog, no error.
	if got := r.AvailableMCPNames(); len(got) != 0 {
		t.Fatalf("missing mcp.json returned %v, want empty", got)
	}
	if srvs, hash, err := r.resolveRequestedMCPs(nil); err != nil || len(srvs) != 0 || hash != "" {
		t.Fatalf("empty request = (%v, %q, %v), want empty", srvs, hash, err)
	}

	mcpPath := filepath.Join(cfgDir, "mcp.json")
	rawV1 := `{
  "mcpServers": {
    "stdio-tool": {
      "command": "` + binName + `"
    },
    "http-tool": {
      "url": "https://mcp.example.com/v1",
      "headers": {"X-Api-Key": "secret-123"}
    },
    "sse-tool": {
      "type": "sse",
      "url": "https://mcp.example.com/sse"
    },
    "disabled-a": {
      "command": "` + binName + `",
      "disabled": true
    },
    "disabled-b": {
      "command": "` + binName + `",
      "enabled": false
    },
    "orbit": {
      "command": "` + binName + `"
    },
    "orbit1234abcd": {
      "command": "` + binName + `"
    },
    "invalid name": {
      "command": "` + binName + `"
    }
  }
}`
	if err := os.WriteFile(mcpPath, []byte(rawV1), 0o600); err != nil {
		t.Fatal(err)
	}

	names := r.AvailableMCPNames()
	if want := []string{"http-tool", "sse-tool", "stdio-tool"}; !slices.Equal(names, want) {
		t.Fatalf("AvailableMCPNames() = %v, want %v", names, want)
	}

	srvs, hash1, err := r.resolveRequestedMCPs([]string{"stdio-tool", "http-tool", "sse-tool"})
	if err != nil {
		t.Fatalf("resolveRequestedMCPs: %v", err)
	}
	if len(srvs) != 3 || hash1 == "" {
		t.Fatalf("unexpected resolved servers: len=%d hash=%q", len(srvs), hash1)
	}
	// Sorted order: http-tool, sse-tool, stdio-tool.
	if srvs[0].Http == nil || srvs[0].Http.Name != "http-tool" || srvs[0].Http.Type != "http" || len(srvs[0].Http.Headers) != 1 {
		t.Fatalf("unexpected http server: %+v", srvs[0].Http)
	}
	if srvs[1].Sse == nil || srvs[1].Sse.Name != "sse-tool" || srvs[1].Sse.Type != "sse" || srvs[1].Sse.Headers == nil {
		t.Fatalf("unexpected sse server (Headers must be non-nil): %+v", srvs[1].Sse)
	}
	if srvs[2].Stdio == nil || srvs[2].Stdio.Name != "stdio-tool" || srvs[2].Stdio.Command != fakeBinPath || srvs[2].Stdio.Args == nil || srvs[2].Stdio.Env == nil {
		t.Fatalf("unexpected stdio server (Command should resolve via MergedPATH, Args/Env non-nil): %+v", srvs[2].Stdio)
	}

	// Hot-reload on (mtime, size) edit without restarting Runner.
	rawV2 := `{
  "mcpServers": {
    "stdio-tool": {
      "command": "` + binName + `",
      "args": ["--verbose"]
    }
  }
}`
	if err := os.WriteFile(mcpPath, []byte(rawV2), 0o600); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(mcpPath, future, future)

	if got := r.AvailableMCPNames(); !slices.Equal(got, []string{"stdio-tool"}) {
		t.Fatalf("hot-reloaded AvailableMCPNames() = %v, want [stdio-tool]", got)
	}
	srvs2, hash2, err := r.resolveRequestedMCPs([]string{"stdio-tool"})
	if err != nil || len(srvs2) != 1 || hash2 == "" || hash2 == hash1 {
		t.Fatalf("expected updated hash after mcp.json edit: srvs=%v hash2=%q hash1=%q err=%v", srvs2, hash2, hash1, err)
	}
}

func TestCodexExplicitMainCLIBinOverridesBundledVersionAndRefreshesSignature(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX fake CLI fixture")
	}
	dir := t.TempDir()
	local := filepath.Join(dir, "localbin")
	modules := filepath.Join(dir, "acp-adapters", "node_modules")
	managed := filepath.Join(modules, ".bin")
	bundle := filepath.Join(modules, "@openai", "codex")
	for _, p := range []string{local, managed, bundle} {
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	bridge := filepath.Join(managed, "codex-acp")
	localCLI := filepath.Join(local, "codex")
	if err := os.WriteFile(bridge, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(localCLI, []byte("#!/bin/sh\necho codex-cli 0.1.0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bundle, "package.json"), []byte(`{"version":"9.9.9"}`), 0o644); err != nil {
		t.Fatal(err)
	}

	m := &AgentManager{
		cfg:        AgentManagerConfig{DataDir: dir},
		mergedPATH: strings.Join([]string{local, "/usr/bin", "/bin", managed}, string(os.PathListSeparator)),
		hubConfigs: map[string]protocol.RunnerAgentConfig{},
		probes:     map[protocol.Adapter]protocol.AgentProbe{},
		capCache:   map[string]cachedAgentCaps{},
	}

	// 1. Auto-discovered local codex (0.1.0) loses to newer bundled (9.9.9) -> codexPath is empty.
	if got := m.codexPath(protocol.AdapterCodex, bridge, nil); got != "" {
		t.Fatalf("expected auto-discovered older codex to yield to bundled, got %q", got)
	}
	sigAuto, ok := m.DriverSignatureFor(protocol.AdapterCodex)
	if !ok || sigAuto == "" {
		t.Fatal("expected valid auto DriverSignatureFor")
	}

	// 2. Pinning the EXACT same path via explicit MainCLIBin MUST bind CODEX_PATH AND change DriverSignatureFor!
	m.ApplyHubConfig(protocol.RunnerConfigPayload{
		ConfigRev: 1,
		Agents: map[string]protocol.RunnerAgentConfig{
			string(protocol.AdapterCodex): {MainCLIBin: localCLI},
		},
	})
	if got := m.codexPath(protocol.AdapterCodex, bridge, nil); got != localCLI {
		t.Fatalf("explicit MainCLIBin must win over newer bundled codex, got %q want %q", got, localCLI)
	}
	sigExplicit, ok := m.DriverSignatureFor(protocol.AdapterCodex)
	if !ok || sigExplicit == sigAuto {
		t.Fatalf("switching auto PATH -> explicit MainCLIBin for same path must change DriverSignatureFor: auto=%q explicit=%q", sigAuto, sigExplicit)
	}
}
