package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"

	acp "github.com/coder/acp-go-sdk"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

func TestApplyAndVerifyConfig_LegacyModesAliasEffortAndExplicitErrors(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// 1. Uncategorized effort/reasoning_effort IDs MUST match resolveConfigOptionTarget
	uncatEffortOpts := []acp.SessionConfigOption{
		{
			Select: &acp.SessionConfigOptionSelect{
				Id:           acp.SessionConfigId("effort"),
				Category:     nil,
				CurrentValue: acp.SessionConfigValueId("medium"),
				Options: acp.SessionConfigSelectOptions{
					Ungrouped: &acp.SessionConfigSelectOptionsUngrouped{
						{Value: "low", Name: "Low"},
						{Value: "medium", Name: "Medium"},
						{Value: "high", Name: "High"},
					},
				},
			},
		},
	}
	matched, id, val := resolveConfigOptionTarget(uncatEffortOpts, "thought_level", "high")
	if matched == nil || id != "effort" || val != "high" {
		t.Fatalf("expected uncategorized effort to match thought_level, got matched=%v id=%q val=%q", matched != nil, id, val)
	}

	// 2. Legacy Modes (SetSessionMode) when ConfigOptions does not advertise `mode`
	legacyDrv := &stubAdapterDriver{
		sessionOpts: uncatEffortOpts,
		sessionModes: &acp.SessionModeState{
			CurrentModeId: "default",
			AvailableModes: []acp.SessionMode{
				{Id: "default", Name: "Default"},
				{Id: "agent", Name: "Agent"},
			},
		},
	}
	r, err := New(ctx, Config{
		MachineID:  "test-node",
		DataDir:    t.TempDir(),
		SocketPath: "none",
		Drivers:    map[protocol.Adapter]AcpAdapterDriver{protocol.AdapterClaude: legacyDrv},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close(context.Background()) }()

	r.HandleDispatch(protocol.AttemptDispatchFrame{
		AttemptID:     "att_legacy_mode_1",
		TaskID:        "tsk_legacy_mode",
		ProjectID:     protocol.ScratchProjectID,
		WBSessionID:   "ses_legacy_mode",
		LeaseToken:    "tok_legacy_1",
		Adapter:       protocol.AdapterClaude,
		Prompt:        "hi",
		DesiredConfig: map[string]string{"mode": "auto", "thought_level": "high"},
	})
	if err := r.WaitAttemptDone(ctx, "att_legacy_mode_1"); err != nil {
		t.Fatalf("wait legacy mode attempt: %v", err)
	}
	if len(legacyDrv.setModeCalls) != 1 || legacyDrv.setModeCalls[0] != "agent" {
		t.Fatalf("expected SetSessionMode('agent') via legacy Modes, got %+v", legacyDrv.setModeCalls)
	}
	if len(legacyDrv.setConfigCalls) != 1 || legacyDrv.setConfigCalls[0].id != "effort" || legacyDrv.setConfigCalls[0].val != "high" {
		t.Fatalf("expected SetConfigOption('effort','high'), got %+v", legacyDrv.setConfigCalls)
	}

	// 3. Explicitly requested unknown config key MUST return error (not silently swallowed!)
	r.HandleDispatch(protocol.AttemptDispatchFrame{
		AttemptID:     "att_bad_cfg",
		TaskID:        "tsk_bad_cfg",
		ProjectID:     protocol.ScratchProjectID,
		WBSessionID:   "ses_bad_cfg",
		LeaseToken:    "tok_bad_cfg",
		Adapter:       protocol.AdapterClaude,
		Prompt:        "hi",
		DesiredConfig: map[string]string{"unsupported_opt": "foo"},
	})
	if err := r.WaitAttemptDone(ctx, "att_bad_cfg"); err != nil {
		t.Fatalf("wait att_bad_cfg: %v", err)
	}
	_, badItems, _ := r.outbox.ReadUnacked(ctx, "att_bad_cfg", 0, 50)
	badFinal := ""
	for _, it := range badItems {
		if it.FrameType == protocol.OutboxFrameState {
			if st, ok := it.Payload["state"].(string); ok {
				badFinal = st
			}
		}
	}
	if badFinal != string(protocol.AttemptFailed) {
		t.Fatalf("expected explicit unsupported config option to fail attempt, got %q", badFinal)
	}
}

func TestSessionSlot_ProjectEnvChangeRestartsScopedDriver(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	var (
		mu      sync.Mutex
		created []*stubAdapterDriver
		envs    []map[string]string
	)
	baseDrv := &stubAdapterDriver{}
	r, err := New(ctx, Config{
		MachineID:  "test-node",
		DataDir:    t.TempDir(),
		SocketPath: "none",
		Drivers:    map[protocol.Adapter]AcpAdapterDriver{protocol.AdapterAgy: baseDrv},
		ScopedDriverFactory: func(_ protocol.Adapter, projectEnv map[string]string) (AcpAdapterDriver, error) {
			mu.Lock()
			defer mu.Unlock()
			cp := map[string]string{}
			for k, v := range projectEnv {
				cp[k] = v
			}
			d := &stubAdapterDriver{}
			created = append(created, d)
			envs = append(envs, cp)
			return d, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close(context.Background()) }()

	sharedDir := t.TempDir()

	// Turn 1: ProjectEnv v1 -> spawns scopedDriver #1
	r.HandleDispatch(protocol.AttemptDispatchFrame{
		AttemptID:    "att_env_1",
		TaskID:       "tsk_env",
		ProjectID:    protocol.ScratchProjectID,
		WBSessionID:  "ses_env",
		WorktreePath: sharedDir,
		LeaseToken:   "tok_1",
		Adapter:      protocol.AdapterAgy,
		ProjectEnv:   map[string]string{"API_KEY": "v1"},
		Prompt:       "turn 1",
	})
	if err := r.WaitAttemptDone(ctx, "att_env_1"); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	if len(created) != 1 || created[0].closed {
		t.Fatalf("turn 1: expected 1 open scoped driver, got count=%d", len(created))
	}
	mu.Unlock()

	// Turn 2: SAME ProjectEnv v1 -> reuses scopedDriver #1
	r.HandleDispatch(protocol.AttemptDispatchFrame{
		AttemptID:    "att_env_2",
		TaskID:       "tsk_env",
		ProjectID:    protocol.ScratchProjectID,
		WBSessionID:  "ses_env",
		WorktreePath: sharedDir,
		LeaseToken:   "tok_2",
		Adapter:      protocol.AdapterAgy,
		ProjectEnv:   map[string]string{"API_KEY": "v1"},
		Prompt:       "turn 2",
	})
	if err := r.WaitAttemptDone(ctx, "att_env_2"); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	if len(created) != 1 || created[0].closed {
		t.Fatalf("turn 2: expected scoped driver #1 reused, got count=%d closed=%v", len(created), created[0].closed)
	}
	mu.Unlock()

	// Turn 3: CHANGED ProjectEnv v2 -> closes scopedDriver #1 and spawns scopedDriver #2!
	r.HandleDispatch(protocol.AttemptDispatchFrame{
		AttemptID:    "att_env_3",
		TaskID:       "tsk_env",
		ProjectID:    protocol.ScratchProjectID,
		WBSessionID:  "ses_env",
		WorktreePath: sharedDir,
		LeaseToken:   "tok_3",
		Adapter:      protocol.AdapterAgy,
		ProjectEnv:   map[string]string{"API_KEY": "v2"},
		Prompt:       "turn 3",
	})
	if err := r.WaitAttemptDone(ctx, "att_env_3"); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(created) != 2 {
		t.Fatalf("turn 3: expected new scoped driver #2 after ProjectEnv change, got count=%d", len(created))
	}
	if !created[0].closed {
		t.Fatalf("turn 3: expected old scoped driver #1 to be closed")
	}
	if created[1].closed || envs[1]["API_KEY"] != "v2" {
		t.Fatalf("turn 3: expected scoped driver #2 active with v2 env, got closed=%v env=%+v", created[1].closed, envs[1])
	}
}

func TestProbeACPCapabilities_SessionNewFailureReportsErrorNotReady(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("shell script fake ACP test is POSIX-only")
	}
	tmp := t.TempDir()

	writeFakeACP := func(name, sessionErrJSON string) string {
		p := filepath.Join(tmp, name)
		script := `#!/bin/sh
while IFS= read -r line; do
  case "$line" in
    *'"initialize"'*)
      id=$(printf '%s' "$line" | sed -n 's/.*"id":\([0-9]*\).*/\1/p')
      printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1,"agentCapabilities":{},"agentInfo":{"name":"fake","version":"0.1.0"}}}\n' "$id"
      ;;
    *'"session/new"'*)
      id=$(printf '%s' "$line" | sed -n 's/.*"id":\([0-9]*\).*/\1/p')
      printf '{"jsonrpc":"2.0","id":%s,"error":` + sessionErrJSON + `}\n' "$id"
      ;;
  esac
done
`
		if err := os.WriteFile(p, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		return p
	}

	// Case 1: Generic session/new protocol error -> MUST report AgentStateError (NOT ready!)
	errBin := writeFakeACP("fake-err-acp", `{"code":-32000,"message":"internal session bootstrap failed"}`)
	mgr1 := NewAgentManager(AgentManagerConfig{
		DataDir:  tmp,
		FlagBins: map[protocol.Adapter]string{protocol.AdapterClaude: errBin},
	})
	p1 := mgr1.ProbeOne(context.Background(), protocol.AdapterClaude)
	if p1.State != protocol.AgentStateError {
		t.Fatalf("expected AgentStateError when session/new fails, got state=%q detail=%q", p1.State, p1.Detail)
	}
	if !strings.Contains(p1.Detail, "session/new") {
		t.Fatalf("expected clear detail mentioning session/new, got %q", p1.Detail)
	}

	// Case 2: Auth error on session/new -> MUST report AgentStateNeedsLogin
	authBin := writeFakeACP("fake-auth-acp", `{"code":-32001,"message":"authentication required: please log in"}`)
	mgr2 := NewAgentManager(AgentManagerConfig{
		DataDir:  tmp,
		FlagBins: map[protocol.Adapter]string{protocol.AdapterCodex: authBin},
	})
	p2 := mgr2.ProbeOne(context.Background(), protocol.AdapterCodex)
	if p2.State != protocol.AgentStateNeedsLogin {
		t.Fatalf("expected AgentStateNeedsLogin when session/new fails with auth error, got state=%q detail=%q", p2.State, p2.Detail)
	}
	_ = json.Valid
}

func TestScopedDriverCleanedOnConfigFailureAndRunnerClose(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	var mu sync.Mutex
	var created []*stubAdapterDriver

	r, err := New(ctx, Config{
		MachineID:  "test-node",
		DataDir:    t.TempDir(),
		SocketPath: "none",
		Driver:     &stubAdapterDriver{},
		ScopedDriverFactory: func(_ protocol.Adapter, _ map[string]string) (AcpAdapterDriver, error) {
			d := &stubAdapterDriver{
				sessionOpts: []acp.SessionConfigOption{
					{
						Select: &acp.SessionConfigOptionSelect{
							Id:           "model",
							CurrentValue: "default-model",
							Options: acp.SessionConfigSelectOptions{
								Ungrouped: &acp.SessionConfigSelectOptionsUngrouped{{Value: "default-model", Name: "Default"}},
							},
						},
					},
				},
			}
			mu.Lock()
			created = append(created, d)
			mu.Unlock()
			return d, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Start(ctx); err != nil {
		t.Fatal(err)
	}

	// 1. Config apply fails -> newly started scopedDriver MUST be closed immediately!
	r.HandleDispatch(protocol.AttemptDispatchFrame{
		AttemptID:     "att_scoped_fail",
		TaskID:        "tsk_scoped_fail",
		ProjectID:     protocol.ScratchProjectID,
		WBSessionID:   "ses_scoped_fail",
		LeaseToken:    "tok_scoped_fail",
		Adapter:       protocol.AdapterAgy,
		ProjectEnv:    map[string]string{"FOO": "bar"},
		DesiredConfig: map[string]string{"unknown_key": "bad"},
		Prompt:        "fail config",
	})
	if err := r.WaitAttemptDone(ctx, "att_scoped_fail"); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	if len(created) != 1 || !created[0].closed {
		mu.Unlock()
		t.Fatalf("expected scoped driver #0 to be closed immediately on config apply failure, created=%d", len(created))
	}
	mu.Unlock()

	// 2. Successful scopedDriver stays live on slot, then Runner.Close MUST close it!
	r.HandleDispatch(protocol.AttemptDispatchFrame{
		AttemptID:   "att_scoped_ok",
		TaskID:      "tsk_scoped_ok",
		ProjectID:   protocol.ScratchProjectID,
		WBSessionID: "ses_scoped_ok",
		LeaseToken:  "tok_scoped_ok",
		Adapter:     protocol.AdapterAgy,
		ProjectEnv:  map[string]string{"FOO": "ok"},
		Prompt:      "succeed",
	})
	if err := r.WaitAttemptDone(ctx, "att_scoped_ok"); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	if len(created) != 2 || created[1].closed {
		mu.Unlock()
		t.Fatalf("expected scoped driver #1 to remain open before Runner.Close, created=%d", len(created))
	}
	mu.Unlock()

	if err := r.Close(context.Background()); err != nil {
		t.Fatalf("Runner.Close: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if !created[1].closed {
		t.Fatalf("expected Runner.Close to close remaining slot scopedDriver #1")
	}
}

func TestOpenCodeAndPiPathResolutionPiPkgDirAndEnvHotReload(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX fake CLI fixtures")
	}

	// Verify OpenCode default args are ["acp"] (never "--stdio").
	ocDrv := NewAdapterDriver(protocol.AdapterOpenCode, AgyDriverConfig{})
	if ocDrv.cfg.Bin != "opencode" || !slices.Equal(ocDrv.cfg.Args, []string{"acp"}) {
		t.Fatalf("unexpected OpenCode defaults: bin=%q args=%v", ocDrv.cfg.Bin, ocDrv.cfg.Args)
	}

	tmp := t.TempDir()
	sysBin := filepath.Join(tmp, "sysbin")
	dataDir := filepath.Join(tmp, "data")
	managedBin := filepath.Join(dataDir, "acp-adapters", "node_modules", ".bin")
	customPkg := filepath.Join(tmp, "custom-node", "lib", "node_modules", "@earendil-works", "pi-coding-agent")
	customPiTarget := filepath.Join(customPkg, "bin", "pi.js")
	for _, d := range []string{sysBin, managedBin, filepath.Dir(customPiTarget)} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	writeExec := func(path, body string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	envLog := filepath.Join(tmp, "probe-env.log")
	acpScript := fmt.Sprintf(`#!/bin/sh
if [ "$1" = "--version" ]; then echo "1.19.6"; exit 0; fi
printf 'ARGS=%%s|OLLAMA=%%s|PIPKG=%%s|PATH=%%s\n' "$*" "$OLLAMA_HOST" "$PI_ACP_PI_PACKAGE_DIR" "$PATH" >> %q
while IFS= read -r line; do
  id=$(printf '%%s' "$line" | /usr/bin/sed -n 's/.*"id":\([0-9]*\).*/\1/p')
  case "$line" in
    *'"initialize"'*) printf '{"jsonrpc":"2.0","id":%%s,"result":{"protocolVersion":1,"agentCapabilities":{},"agentInfo":{"name":"fake","version":"1.19.6"}}}\n' "$id";;
    *'"session/new"'*) printf '{"jsonrpc":"2.0","id":%%s,"result":{"sessionId":"s1","configOptions":[{"id":"approvals","name":"Approvals","type":"select","category":"_approvals","currentValue":"policy","options":[{"value":"policy","name":"Policy"},{"value":"yolo","name":"YOLO"},{"value":"readonly","name":"Read-only"}]}]}}\n' "$id";;
  esac
done
`, envLog)

	// 1. OpenCode (SingleTrack): system PATH beats managed acp-adapters.
	sysOpenCode := filepath.Join(sysBin, "opencode")
	managedOpenCode := filepath.Join(managedBin, "opencode")
	writeExec(sysOpenCode, acpScript)
	writeExec(managedOpenCode, acpScript)

	m := &AgentManager{
		cfg:        AgentManagerConfig{DataDir: dataDir, SocketPath: filepath.Join(tmp, "runner.sock")},
		mergedPATH: strings.Join([]string{sysBin, "/usr/bin", "/bin", managedBin}, string(os.PathListSeparator)),
		hubConfigs: map[string]protocol.RunnerAgentConfig{},
		probes:     map[protocol.Adapter]protocol.AgentProbe{},
		capCache:   map[string]cachedAgentCaps{},
		cacheEpoch: map[protocol.Adapter]uint64{},
	}

	ocProbe := m.ProbeOne(t.Context(), protocol.AdapterOpenCode)
	if ocProbe.State != protocol.AgentStateReady || ocProbe.BridgeBin != sysOpenCode || ocProbe.MainCLI != sysOpenCode || ocProbe.Source != "path" || !ocProbe.CanInstall || !ocProbe.ManagedInstalled {
		t.Fatalf("expected system opencode to beat managed: %+v", ocProbe)
	}
	// Remove system opencode -> falls back to managed.
	if err := os.Remove(sysOpenCode); err != nil {
		t.Fatal(err)
	}
	ocFallback := m.ProbeOne(t.Context(), protocol.AdapterOpenCode)
	if ocFallback.BridgeBin != managedOpenCode || ocFallback.Source != "managed" {
		t.Fatalf("expected fallback to managed opencode, got %+v", ocFallback)
	}

	// 2. Pi (DualTrack): Main CLI prefers system PATH (with EvalSymlinks -> PI_ACP_PI_PACKAGE_DIR),
	//    while Bridge prefers managed acp-adapters over system PATH.
	piVerCount := filepath.Join(tmp, "pi-ver.log")
	writeExec(customPiTarget, fmt.Sprintf("#!/bin/sh\necho hit >> %q\necho 1.12.0\n", piVerCount))
	if err := os.WriteFile(filepath.Join(customPkg, "package.json"), []byte(`{"name":"@earendil-works/pi-coding-agent","version":"1.12.0"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	sysPiLink := filepath.Join(sysBin, "pi")
	if err := os.Symlink(customPiTarget, sysPiLink); err != nil {
		t.Fatal(err)
	}
	writeExec(filepath.Join(managedBin, "pi"), "#!/bin/sh\necho 1.0.0\n")
	writeExec(filepath.Join(sysBin, "pi-acp"), acpScript)
	managedPiACP := filepath.Join(managedBin, "pi-acp")
	writeExec(managedPiACP, acpScript)

	// Apply machine agent Env (including reserved keys that must be filtered out).
	m.ApplyHubConfig(protocol.RunnerConfigPayload{
		ConfigRev: 1,
		Agents: map[string]protocol.RunnerAgentConfig{
			string(protocol.AdapterPi): {
				Env: map[string]string{
					"OLLAMA_HOST":       "http://127.0.0.1:11434",
					"PATH":              "/evil/path",
					"ORBIT_RUNNER_SOCK": "/evil/sock",
				},
			},
		},
	})

	piProbe := m.ProbeOne(t.Context(), protocol.AdapterPi)
	if piProbe.State != protocol.AgentStateReady || piProbe.MainCLI != sysPiLink || piProbe.MainCLIVersion != "1.12.0" || piProbe.BridgeBin != managedPiACP || piProbe.Source != "managed" {
		t.Fatalf("unexpected pi probe: %+v", piProbe)
	}
	if !slices.Equal(piProbe.EnvKeys, []string{"OLLAMA_HOST"}) {
		t.Fatalf("expected sanitized EnvKeys [OLLAMA_HOST], got %v", piProbe.EnvKeys)
	}
	if len(piProbe.Modes) != 3 || piProbe.DefaultMode != "policy" {
		t.Fatalf("expected approvals configOptions mapped to modes, got default=%q modes=%+v", piProbe.DefaultMode, piProbe.Modes)
	}

	// Second probe without binary change must NOT re-spawn `pi --version`.
	_ = m.ProbeOne(t.Context(), protocol.AdapterPi)
	if verLog, err := os.ReadFile(piVerCount); err != nil || strings.Count(string(verLog), "hit") != 1 {
		t.Fatalf("expected cached pi --version (1 hit), got %q (%v)", verLog, err)
	}

	// Check probeACPCapabilities received OLLAMA_HOST, resolved PI_ACP_PI_PACKAGE_DIR, and untouched PATH.
	rawEnvLog, err := os.ReadFile(envLog)
	if err != nil {
		t.Fatal(err)
	}
	resolvedPkgDir, _ := filepath.EvalSymlinks(customPkg)
	if !strings.Contains(string(rawEnvLog), "OLLAMA=http://127.0.0.1:11434|PIPKG="+resolvedPkgDir) &&
		!strings.Contains(string(rawEnvLog), "OLLAMA=http://127.0.0.1:11434|PIPKG="+customPkg) {
		t.Fatalf("expected probe env to carry OLLAMA_HOST and PI_ACP_PI_PACKAGE_DIR, log:\n%s", rawEnvLog)
	}
	if strings.Contains(string(rawEnvLog), "/evil/path") {
		t.Fatalf("reserved PATH override leaked into probe env:\n%s", rawEnvLog)
	}

	// Check buildDriver precedence: Machine Agent Env < ProjectEnv < Orbit isolation (PATH, ORBIT_RUNNER_SOCK).
	sig1, ok := m.DriverSignatureFor(protocol.AdapterPi)
	if !ok || sig1 == "" {
		t.Fatal("expected valid DriverSignatureFor(pi)")
	}
	drv, _, ok := m.BuildDriverWithEnvFor(protocol.AdapterPi, map[string]string{
		"OLLAMA_HOST":       "http://127.0.0.1:22434",
		"ORBIT_RUNNER_SOCK": "/evil/project-sock",
	})
	if !ok {
		t.Fatal("BuildDriverWithEnvFor(pi) failed")
	}
	drvEnv := drv.buildEnv()
	if !slices.Contains(drvEnv, "OLLAMA_HOST=http://127.0.0.1:22434") {
		t.Fatalf("expected ProjectEnv to override Machine Agent Env: %v", drvEnv)
	}
	if !slices.Contains(drvEnv, "PATH="+m.mergedPATH) {
		t.Fatalf("expected Orbit mergedPATH to win over agent/project env")
	}
	absSock, _ := filepath.Abs(m.cfg.SocketPath)
	if !slices.Contains(drvEnv, "ORBIT_RUNNER_SOCK="+absSock) {
		t.Fatalf("expected Orbit ORBIT_RUNNER_SOCK to win over project env")
	}

	// Mutating Hub Env must change DriverSignatureFor immediately.
	m.ApplyHubConfig(protocol.RunnerConfigPayload{
		ConfigRev: 2,
		Agents: map[string]protocol.RunnerAgentConfig{
			string(protocol.AdapterPi): {
				Env: map[string]string{"OLLAMA_HOST": "http://127.0.0.1:33434"},
			},
		},
	})
	sig2, ok := m.DriverSignatureFor(protocol.AdapterPi)
	if !ok || sig2 == sig1 {
		t.Fatalf("expected DriverSignatureFor to change after Env update: sig1=%q sig2=%q", sig1, sig2)
	}

	// Missing explicit MainCLIBin reports AgentStateError (hintCode: bin_not_found).
	m.ApplyHubConfig(protocol.RunnerConfigPayload{
		ConfigRev: 3,
		Agents: map[string]protocol.RunnerAgentConfig{
			string(protocol.AdapterPi): {MainCLIBin: filepath.Join(tmp, "nonexistent-pi")},
		},
	})
	missProbe := m.ProbeOne(t.Context(), protocol.AdapterPi)
	if missProbe.State != protocol.AgentStateError || missProbe.HintCode != "bin_not_found" {
		t.Fatalf("expected bin_not_found error for missing MainCLIBin, got %+v", missProbe)
	}
}

func TestOpenCodeAndPiModeMappingAndCLILoginSpecs(t *testing.T) {
	t.Parallel()
	catApprovals := acp.SessionConfigOptionCategory("_approvals")
	piOpts := []acp.SessionConfigOption{
		{
			Select: &acp.SessionConfigOptionSelect{
				Id:           "approvals",
				Category:     &catApprovals,
				CurrentValue: "policy",
				Options: acp.SessionConfigSelectOptions{
					Ungrouped: &acp.SessionConfigSelectOptionsUngrouped{
						{Value: "policy", Name: "Policy"},
						{Value: "yolo", Name: "YOLO"},
						{Value: "readonly", Name: "Read-only"},
					},
				},
			},
		},
	}
	if got := currentSessionMode(piOpts, nil); got != "policy" {
		t.Fatalf("currentSessionMode(approvals) = %q, want policy", got)
	}
	for _, tc := range []struct{ want, resolved string }{
		{"ask", "policy"},
		{"auto", "policy"},
		{"full", "yolo"},
		{"yolo", "yolo"},
		{"plan", "readonly"},
		{"read-only", "readonly"},
		{"readonly", "readonly"},
	} {
		matched, id, val := resolveConfigOptionTarget(piOpts, "mode", tc.want)
		if matched == nil || id != "approvals" || val != tc.resolved {
			t.Errorf("Pi mode %q -> (%v, %q, %q), want (approvals, %q)", tc.want, matched != nil, id, val, tc.resolved)
		}
	}

	ocModes := []acp.SessionMode{{Id: "build", Name: "Build"}, {Id: "plan", Name: "Plan"}}
	for _, tc := range []struct{ want, resolved string }{
		{"ask", "build"},
		{"auto", "build"},
		{"full", "build"},
		{"plan", "plan"},
	} {
		got, ok := resolveLegacySessionMode(ocModes, tc.want)
		if !ok || got != tc.resolved {
			t.Errorf("OpenCode mode %q -> (%q, %v), want %q", tc.want, got, ok, tc.resolved)
		}
	}

	// Verify defaultResolveCLILogin refuses headless non-PTY interactive TUI login menus for OpenCode and Pi.
	tmp := t.TempDir()
	ocBin := filepath.Join(tmp, "opencode")
	piBridge := filepath.Join(tmp, "pi-acp")
	for _, p := range []string{ocBin, piBridge} {
		if err := os.WriteFile(p, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	am := &AgentManager{
		cfg: AgentManagerConfig{
			DataDir: tmp,
			FlagBins: map[protocol.Adapter]string{
				protocol.AdapterOpenCode: ocBin,
				protocol.AdapterPi:       piBridge,
			},
		},
		mergedPATH: tmp,
		hubConfigs: map[string]protocol.RunnerAgentConfig{},
	}
	authMgr := NewAgentAuthManager(AgentAuthManagerConfig{MachineID: "test-node", AgentMgr: am})
	defer authMgr.Close()

	if _, err := authMgr.defaultResolveCLILogin(protocol.AdapterOpenCode, ""); !errors.Is(err, ErrAgentAuthTerminalRequired) {
		t.Fatalf("expected ErrAgentAuthTerminalRequired for opencode CLI login fallback, got err=%v", err)
	}
	if _, err := authMgr.defaultResolveCLILogin(protocol.AdapterPi, ""); !errors.Is(err, ErrAgentAuthTerminalRequired) {
		t.Fatalf("expected ErrAgentAuthTerminalRequired for pi CLI login fallback, got err=%v", err)
	}
}

func TestTestAgentNeverLeaksEnvSecretFromStderrOrRPCError(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX fake ACP fixture")
	}
	const secret = "MY_CUSTOM_NONPREFIX_SECRET_987654"

	// First call (probe) succeeds; second call (active TestAgent) dumps the configured Env secret
	// to stderr AND returns it in a JSON-RPC error before exiting.
	scriptTemplate := `#!/bin/sh
if [ -f %q ]; then
  echo "fatal env dump: CUSTOM_TOKEN=$CUSTOM_TOKEN" >&2
  while IFS= read -r line; do
    id=$(printf '%%s' "$line" | /usr/bin/sed -n 's/.*"id":\([0-9]*\).*/\1/p')
    case "$line" in
      *'"initialize"'*)
        if [ "$(cat %q)" = "init" ]; then exit 1; fi
        printf '{"jsonrpc":"2.0","id":%%s,"result":{"protocolVersion":1,"agentCapabilities":{},"agentInfo":{"name":"oc","version":"1.19.6"}}}\n' "$id"
        ;;
      *'"session/new"'*)
        printf '{"jsonrpc":"2.0","id":%%s,"error":{"code":-32000,"message":"rpc leaked $CUSTOM_TOKEN"}}\n' "$id"
        exit 0
        ;;
    esac
  done
  exit 1
fi
printf %q > %q
while IFS= read -r line; do
  id=$(printf '%%s' "$line" | /usr/bin/sed -n 's/.*"id":\([0-9]*\).*/\1/p')
  case "$line" in
    *'"initialize"'*) printf '{"jsonrpc":"2.0","id":%%s,"result":{"protocolVersion":1,"agentCapabilities":{},"agentInfo":{"name":"oc","version":"1.19.6"}}}\n' "$id";;
    *'"session/new"'*) printf '{"jsonrpc":"2.0","id":%%s,"result":{"sessionId":"s1"}}\n' "$id";;
  esac
done
`

	for _, failMode := range []string{"init", "session"} {
		t.Run(failMode, func(t *testing.T) {
			subDir := t.TempDir()
			subFlag := filepath.Join(subDir, "fail-next")
			subScript := fmt.Sprintf(scriptTemplate, subFlag, subFlag, failMode, subFlag)
			subBin := filepath.Join(subDir, "opencode")
			if err := os.WriteFile(subBin, []byte(subScript), 0o755); err != nil {
				t.Fatal(err)
			}
			m := &AgentManager{
				cfg: AgentManagerConfig{
					DataDir:  subDir,
					FlagBins: map[protocol.Adapter]string{protocol.AdapterOpenCode: subBin},
				},
				mergedPATH: "/usr/bin:/bin",
				hubConfigs: map[string]protocol.RunnerAgentConfig{
					string(protocol.AdapterOpenCode): {
						Env: map[string]string{"CUSTOM_TOKEN": secret},
					},
				},
				probes:     map[protocol.Adapter]protocol.AgentProbe{},
				capCache:   map[string]cachedAgentCaps{},
				cacheEpoch: map[protocol.Adapter]uint64{},
			}
			probe, _, err := m.TestAgent(t.Context(), protocol.AdapterOpenCode)
			if err == nil {
				t.Fatalf("expected TestAgent error for %s failure", failMode)
			}
			if strings.Contains(err.Error(), secret) ||
				strings.Contains(probe.Detail, secret) ||
				(probe.LastTest != nil && strings.Contains(probe.LastTest.Error, secret)) {
				t.Fatalf("TestAgent leaked env secret! err=%q detail=%q lastTest=%+v", err.Error(), probe.Detail, probe.LastTest)
			}
			if probe.State != protocol.AgentStateError || probe.HintCode != "test_error" || probe.LastTest == nil || probe.LastTest.OK {
				t.Fatalf("unexpected probe after failed TestAgent: %+v", probe)
			}
		})
	}
}

func TestMainCLIVersionConcurrentSingleFlight(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX fake CLI fixture")
	}
	tmp := t.TempDir()
	counter := filepath.Join(tmp, "hits.log")
	cli := filepath.Join(tmp, "pi")
	script := fmt.Sprintf("#!/bin/sh\n/bin/sleep 0.05\necho hit >> %q\necho 1.12.0\n", counter)
	if err := os.WriteFile(cli, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	m := &AgentManager{
		cfg:        AgentManagerConfig{DataDir: tmp},
		mergedPATH: "/usr/bin:/bin",
		hubConfigs: map[string]protocol.RunnerAgentConfig{},
	}

	const workers = 4
	results := make([]string, workers)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			results[idx] = m.mainCLIVersion(cli)
		}(i)
	}
	close(start)
	wg.Wait()

	for i, v := range results {
		if v != "1.12.0" {
			t.Fatalf("worker %d got version %q, want 1.12.0", i, v)
		}
	}
	raw, err := os.ReadFile(counter)
	if err != nil {
		t.Fatal(err)
	}
	if hits := strings.Count(string(raw), "hit"); hits != 1 {
		t.Fatalf("expected exactly 1 concurrent --version spawn, got %d", hits)
	}
}

func TestApplyCachedCapsAndHubDefaultEffortPropagation(t *testing.T) {
	t.Parallel()

	// 1. Hub-configured DefaultEffort takes precedence over probed caps.defaultEffort.
	probeWithOverride := protocol.AgentProbe{
		Adapter:       protocol.AdapterCodex,
		DefaultModel:  "gpt-5.4",
		DefaultEffort: "xhigh",
	}
	applyCachedCapsToProbe(protocol.AdapterCodex, &probeWithOverride, cachedAgentCaps{
		defaultModel:  "gpt-5.3",
		defaultEffort: "medium",
		efforts:       []string{"low", "medium", "high", "xhigh"},
	})
	if probeWithOverride.DefaultEffort != "xhigh" || probeWithOverride.DefaultModel != "gpt-5.4" {
		t.Fatalf("expected hub DefaultEffort/DefaultModel to override caps, got %+v", probeWithOverride)
	}

	// 2. When Hub DefaultEffort is empty, fall back to caps.defaultEffort.
	probeFallback := protocol.AgentProbe{
		Adapter: protocol.AdapterCodex,
	}
	applyCachedCapsToProbe(protocol.AdapterCodex, &probeFallback, cachedAgentCaps{
		defaultModel:  "gpt-5.3",
		defaultEffort: "medium",
		efforts:       []string{"low", "medium", "high"},
	})
	if probeFallback.DefaultEffort != "medium" || probeFallback.DefaultModel != "gpt-5.3" {
		t.Fatalf("expected fallback to caps.defaultEffort/defaultModel, got %+v", probeFallback)
	}
}
