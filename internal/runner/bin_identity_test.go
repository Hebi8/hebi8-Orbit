package runner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	acp "github.com/coder/acp-go-sdk"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/testutil"
)

type fakeACPScriptOpts struct {
	Tag              string
	Version          string
	OmitAgentInfo    bool
	Model            string
	LogFile          string
	FailNewSession   string
	FailResume       string
	FailLoad         string
	EnvLogVar        string
	PadToExactLength int
	SlashCommand     string
	OnCloseShell     string
}

// newIsolatedAgyAgentManager creates an AgentManager that disables claude and codex so
// ProbeAll never probes unrelated host PATH binaries during tests.
func newIsolatedAgyAgentManager(dataDir, agyBin string) *AgentManager {
	disabled := false
	mgr := NewAgentManager(AgentManagerConfig{
		DataDir:  dataDir,
		FlagBins: map[protocol.Adapter]string{protocol.AdapterAgy: agyBin},
	})
	mgr.ApplyHubConfig(protocol.RunnerConfigPayload{
		ConfigRev: 1,
		Agents: map[string]protocol.RunnerAgentConfig{
			string(protocol.AdapterClaude): {Enabled: &disabled},
			string(protocol.AdapterCodex):  {Enabled: &disabled},
		},
	})
	return mgr
}

// buildFakeACPScript builds a fast, POSIX sh fake ACP server speaking JSON-RPC over stdio.
func buildFakeACPScript(t *testing.T, opts fakeACPScriptOpts) string {
	t.Helper()
	if opts.Version == "" {
		opts.Version = "1.0.0"
	}
	if opts.Model == "" {
		opts.Model = "model-" + opts.Tag
	}
	logLine := func(method string) string {
		if opts.LogFile == "" {
			return ""
		}
		if opts.EnvLogVar != "" {
			return fmt.Sprintf(`printf '%%s|%%s|%%s|%%s\n' %q %q "$*" "$%s" >> %q`, opts.Tag, method, opts.EnvLogVar, opts.LogFile)
		}
		return fmt.Sprintf(`printf '%%s|%%s|%%s\n' %q %q "$*" >> %q`, opts.Tag, method, opts.LogFile)
	}

	cfgOptsJSON := fmt.Sprintf(
		`[{"id":"model","name":"Model","type":"select","category":"model","currentValue":%q,"options":[{"value":%q,"name":%q}]},{"id":"mode","name":"Mode","type":"select","category":"mode","currentValue":"default","options":[{"value":"default","name":"Default"}]}]`,
		opts.Model, opts.Model, opts.Model,
	)

	cmdNotify := ""
	if opts.SlashCommand != "" {
		cmdNotify = fmt.Sprintf(
			`printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"sid_%s_%%s","update":{"sessionUpdate":"available_commands_update","availableCommands":[{"name":%q,"description":"cmd from %s"}]}}}\n' "$seq"`,
			opts.Tag, opts.SlashCommand, opts.Tag,
		)
	}

	newResp := fmt.Sprintf(`printf '{"jsonrpc":"2.0","id":%%s,"result":{"sessionId":"sid_%s_%%s","configOptions":%s}}\n' "$id" "$seq"`, opts.Tag, cfgOptsJSON)
	if opts.FailNewSession != "" {
		newResp = fmt.Sprintf(`printf '{"jsonrpc":"2.0","id":%%s,"error":{"code":-32603,"message":%q}}\n' "$id"`, opts.FailNewSession)
		cmdNotify = ""
	}

	resumeResp := fmt.Sprintf(`printf '{"jsonrpc":"2.0","id":%%s,"result":{"configOptions":%s}}\n' "$id"`, cfgOptsJSON)
	if opts.FailResume != "" {
		resumeResp = fmt.Sprintf(`printf '{"jsonrpc":"2.0","id":%%s,"error":{"code":-32603,"message":%q}}\n' "$id"`, opts.FailResume)
	}

	loadResp := fmt.Sprintf(`printf '{"jsonrpc":"2.0","id":%%s,"result":{"configOptions":%s}}\n' "$id"`, cfgOptsJSON)
	if opts.FailLoad != "" {
		loadResp = fmt.Sprintf(`printf '{"jsonrpc":"2.0","id":%%s,"error":{"code":-32603,"message":%q}}\n' "$id"`, opts.FailLoad)
	}

	initResult := fmt.Sprintf(`{"protocolVersion":1,"agentCapabilities":{"loadSession":true,"sessionCapabilities":{"resume":{},"close":{}}},"agentInfo":{"name":"fake-agy","version":%q}}`, opts.Version)
	if opts.OmitAgentInfo {
		initResult = `{"protocolVersion":1,"agentCapabilities":{"loadSession":true,"sessionCapabilities":{"resume":{},"close":{}}}}`
	}

	script := fmt.Sprintf(`#!/bin/sh
seq=0
while IFS= read -r line; do
  rest=${line#*\"id\":}
  id=${rest%%%%[!0-9]*}
  case "$line" in
    *'"initialize"'*)
      %s
      printf '{"jsonrpc":"2.0","id":%%s,"result":%s}\n' "$id"
      ;;
    *'"session/new"'*)
      seq=$((seq + 1))
      %s
      %s
      %s
      ;;
    *'"session/resume"'*)
      %s
      %s
      ;;
    *'"session/load"'*)
      %s
      %s
      ;;
    *'"session/close"'*)
      %s
      %s
      printf '{"jsonrpc":"2.0","id":%%s,"result":{}}\n' "$id"
      ;;
    *'"session/set_config_option"'*)
      printf '{"jsonrpc":"2.0","id":%%s,"result":{"configOptions":%s}}\n' "$id"
      ;;
    *'"session/prompt"'*)
      %s
      printf '{"jsonrpc":"2.0","id":%%s,"result":{"stopReason":"end_turn"}}\n' "$id"
      ;;
  esac
done
`,
		logLine("initialize"), initResult,
		logLine("session/new"), newResp, cmdNotify,
		logLine("session/resume"), resumeResp,
		logLine("session/load"), loadResp,
		logLine("session/close"), opts.OnCloseShell,
		cfgOptsJSON,
		logLine("session/prompt"),
	)

	if opts.PadToExactLength > 0 {
		if len(script) > opts.PadToExactLength {
			t.Fatalf("fake ACP script len=%d exceeds PadToExactLength=%d", len(script), opts.PadToExactLength)
		}
		if pad := opts.PadToExactLength - len(script); pad > 0 {
			if pad == 1 {
				script += "\n"
			} else {
				script += "#" + strings.Repeat("x", pad-2) + "\n"
			}
		}
	}
	return script
}

func atomicReplaceExecutable(t *testing.T, binPath, content string, preserveMtime *time.Time) {
	t.Helper()
	oldPath := binPath + ".rand99.old"
	if err := os.Rename(binPath, oldPath); err != nil {
		t.Fatalf("rename %s -> %s: %v", binPath, oldPath, err)
	}
	if err := os.WriteFile(binPath, []byte(content), 0o755); err != nil {
		t.Fatalf("write replacement %s: %v", binPath, err)
	}
	if preserveMtime != nil {
		if err := os.Chtimes(binPath, *preserveMtime, *preserveMtime); err != nil {
			t.Fatalf("chtimes %s: %v", binPath, err)
		}
	}
	if err := os.Remove(oldPath); err != nil {
		t.Fatalf("remove %s: %v", oldPath, err)
	}
}

type hookableStubDriver struct {
	*stubAdapterDriver
	skip              bool
	resumeCalls       int
	loadCalls         int
	closeSessionCalls int
	closeCount        int
	onNewSession      func(ctx context.Context, cwd, sysAppend string) (acp.NewSessionResponse, error)
	onResume          func(ctx context.Context, sid acp.SessionId, cwd string) (acp.ResumeSessionResponse, error)
	onLoad            func(ctx context.Context, sid acp.SessionId, cwd string) (acp.LoadSessionResponse, error)
}

func (h *hookableStubDriver) skipsPermissions() bool { return h.skip }

func (h *hookableStubDriver) CloseSession(ctx context.Context, sid acp.SessionId) error {
	h.mu.Lock()
	h.closeSessionCalls++
	h.mu.Unlock()
	return h.stubAdapterDriver.CloseSession(ctx, sid)
}

func (h *hookableStubDriver) NewSession(ctx context.Context, cwd, sysAppend string) (acp.NewSessionResponse, error) {
	if h.onNewSession != nil {
		return h.onNewSession(ctx, cwd, sysAppend)
	}
	return h.stubAdapterDriver.NewSession(ctx, cwd, sysAppend)
}

func (h *hookableStubDriver) ResumeSession(ctx context.Context, sid acp.SessionId, cwd string) (acp.ResumeSessionResponse, error) {
	h.mu.Lock()
	h.resumeCalls++
	fn := h.onResume
	h.mu.Unlock()
	if fn != nil {
		return fn(ctx, sid, cwd)
	}
	return h.stubAdapterDriver.ResumeSession(ctx, sid, cwd)
}

func (h *hookableStubDriver) LoadSession(ctx context.Context, sid acp.SessionId, cwd string) (acp.LoadSessionResponse, error) {
	h.mu.Lock()
	h.loadCalls++
	fn := h.onLoad
	h.mu.Unlock()
	if fn != nil {
		return fn(ctx, sid, cwd)
	}
	return h.stubAdapterDriver.LoadSession(ctx, sid, cwd)
}

func (h *hookableStubDriver) Close(ctx context.Context) error {
	h.mu.Lock()
	h.closeCount++
	h.mu.Unlock()
	return h.stubAdapterDriver.Close(ctx)
}

func TestExecutableFingerprintAndCapCacheInvalidateOnAtomicReplace(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX atomic rename/inode and fake shell ACP test")
	}
	tmp := t.TempDir()
	binPath := filepath.Join(tmp, "agy")
	fixedTime := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	s1 := buildFakeACPScript(t, fakeACPScriptOpts{
		Tag:              "v1",
		Version:          "1.0.0",
		Model:            "model-v1",
		PadToExactLength: 4096,
	})
	if err := os.WriteFile(binPath, []byte(s1), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(binPath, fixedTime, fixedTime); err != nil {
		t.Fatal(err)
	}

	fi1, err := os.Stat(binPath)
	if err != nil {
		t.Fatal(err)
	}

	mgr := newIsolatedAgyAgentManager(tmp, binPath)

	sig1, ok := mgr.DriverSignatureFor(protocol.AdapterAgy)
	if !ok || sig1 == "" {
		t.Fatalf("expected non-empty DriverSignatureFor before replace, got ok=%v sig=%q", ok, sig1)
	}
	_, buildSig1, ok := mgr.BuildDriverWithEnvFor(protocol.AdapterAgy, nil)
	if !ok || buildSig1 != sig1 {
		t.Fatalf("BuildDriverWithEnvFor sig mismatch: got %q want %q", buildSig1, sig1)
	}
	cap1, ok := capabilityCacheKey(protocol.AdapterAgy, binPath, nil)
	if !ok || cap1 == "" {
		t.Fatalf("expected valid capabilityCacheKey before replace, got ok=%v cap=%q", ok, cap1)
	}

	// Populate capCache via ProbeOne.
	p1 := mgr.ProbeOne(context.Background(), protocol.AdapterAgy)
	if p1.State != protocol.AgentStateReady || len(p1.Models) != 1 || p1.Models[0] != "model-v1" || p1.BridgeVersion != "1.0.0" {
		t.Fatalf("unexpected v1 probe: %+v", p1)
	}

	// Atomically replace binary with EXACT same size and EXACT same mtime (inode changes on Unix).
	s2 := buildFakeACPScript(t, fakeACPScriptOpts{
		Tag:              "v2",
		Version:          "2.0.0",
		Model:            "model-v2",
		PadToExactLength: 4096,
	})
	atomicReplaceExecutable(t, binPath, s2, &fixedTime)

	fi2, err := os.Stat(binPath)
	if err != nil {
		t.Fatal(err)
	}
	if fi1.Size() != fi2.Size() || !fi1.ModTime().Equal(fi2.ModTime()) {
		t.Fatalf("test setup invariant broken: size %d vs %d, mtime %v vs %v", fi1.Size(), fi2.Size(), fi1.ModTime(), fi2.ModTime())
	}

	sig2, ok := mgr.DriverSignatureFor(protocol.AdapterAgy)
	if !ok || sig2 == "" {
		t.Fatalf("expected non-empty DriverSignatureFor after replace, got ok=%v sig=%q", ok, sig2)
	}
	if sig2 == sig1 {
		t.Fatalf("expected DriverSignatureFor to change on same-size/same-mtime atomic inode replacement, stayed %q", sig1)
	}
	_, buildSig2, ok := mgr.BuildDriverWithEnvFor(protocol.AdapterAgy, nil)
	if !ok || buildSig2 != sig2 {
		t.Fatalf("BuildDriverWithEnvFor sig mismatch after replace: got %q want %q", buildSig2, sig2)
	}
	cap2, ok := capabilityCacheKey(protocol.AdapterAgy, binPath, nil)
	if !ok || cap2 == cap1 {
		t.Fatalf("expected capabilityCacheKey to change after atomic replacement, ok=%v cap=%q", ok, cap2)
	}

	// Immediate ProbeOne must NOT serve stale cached v1 capabilities!
	p2 := mgr.ProbeOne(context.Background(), protocol.AdapterAgy)
	if p2.State != protocol.AgentStateReady || len(p2.Models) != 1 || p2.Models[0] != "model-v2" || p2.BridgeVersion != "2.0.0" {
		t.Fatalf("expected fresh v2 capabilities after atomic replace, got %+v", p2)
	}

	// Symlink retargeting also invalidates fingerprint immediately.
	targetA := filepath.Join(tmp, "target-a")
	targetB := filepath.Join(tmp, "target-b")
	linkPath := filepath.Join(tmp, "agy-link")
	if err := os.WriteFile(targetA, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(targetB, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(targetA, linkPath); err != nil {
		t.Fatal(err)
	}
	fpA, okA := executableFingerprint(linkPath)
	_ = os.Remove(linkPath)
	if err := os.Symlink(targetB, linkPath); err != nil {
		t.Fatal(err)
	}
	fpB, okB := executableFingerprint(linkPath)
	if !okA || !okB || fpA == fpB {
		t.Fatalf("expected symlink retarget to change fingerprint, okA=%v okB=%v fpA=%q fpB=%q", okA, okB, fpA, fpB)
	}
}

func TestSyncDriversFromAgentManagerRetiresStandardAndYoloSmoothlyOnAtomicReplace(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX atomic rename/inode and fake shell ACP test")
	}
	ctx := context.Background()
	tmp := t.TempDir()
	binPath := filepath.Join(tmp, "agy")
	if err := os.WriteFile(binPath, []byte(buildFakeACPScript(t, fakeACPScriptOpts{Tag: "v1"})), 0o755); err != nil {
		t.Fatal(err)
	}

	mgr := newIsolatedAgyAgentManager(tmp, binPath)
	sig1, ok := mgr.DriverSignatureFor(protocol.AdapterAgy)
	if !ok {
		t.Fatal("expected initial sig")
	}

	catMode := acp.SessionConfigOptionCategoryMode
	newStub := func(skip bool, startSeq int) *agyYoloStubDriver {
		return &agyYoloStubDriver{
			stubAdapterDriver: &stubAdapterDriver{
				nextSeq: startSeq,
				sessionOpts: []acp.SessionConfigOption{
					makeSelectOpt("mode", catMode, "default", "default", "auto"),
				},
			},
			skip: skip,
		}
	}
	std1, yolo1 := newStub(false, 0), newStub(true, 10)
	startedCh := make(chan struct{})
	releaseCh := make(chan struct{})
	var releaseOnce sync.Once
	releasePrompt := func() { releaseOnce.Do(func() { close(releaseCh) }) }
	yolo1.onPrompt = func(_ context.Context, _ acp.SessionId, _, _ string) (acp.PromptResponse, error) {
		close(startedCh)
		<-releaseCh
		return acp.PromptResponse{StopReason: acp.StopReasonEndTurn}, nil
	}

	r, err := New(ctx, Config{
		MachineID:    "hub-node",
		DataDir:      t.TempDir(),
		SocketPath:   "none",
		AgentManager: mgr,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() {
		releasePrompt()
		_ = r.Close(context.Background())
	}()

	// Pin both started std1 and yolo1 to sig1.
	_ = std1.Start(ctx, r.handleSessionUpdate, r.handlePermissionRequest)
	_ = yolo1.Start(ctx, r.handleSessionUpdate, r.handlePermissionRequest)
	r.driverMu.Lock()
	r.drivers[protocol.AdapterAgy] = std1
	r.driverBins[protocol.AdapterAgy] = sig1
	r.driverStarted[protocol.AdapterAgy] = true
	r.agyYoloDriver = yolo1
	r.agyYoloStarted = true
	r.supportedAdps = []protocol.Adapter{protocol.AdapterAgy}
	r.driverMu.Unlock()

	// Run one completed turn on std1 (now idle) and one in-flight turn on yolo1.
	r.HandleDispatch(protocol.AttemptDispatchFrame{
		AttemptID: "att_std_idle", TaskID: "tsk_std", ProjectID: protocol.ScratchProjectID,
		WBSessionID: "ses_std_idle", LeaseToken: "tok_std", Adapter: protocol.AdapterAgy,
		Prompt: "idle turn", DesiredConfig: map[string]string{"mode": "default"},
	})
	if err := r.WaitAttemptDone(ctx, "att_std_idle"); err != nil {
		t.Fatal(err)
	}

	r.HandleDispatch(protocol.AttemptDispatchFrame{
		AttemptID: "att_yolo_busy", TaskID: "tsk_yolo", ProjectID: protocol.ScratchProjectID,
		WBSessionID: "ses_yolo_busy", LeaseToken: "tok_yolo", Adapter: protocol.AdapterAgy,
		Prompt: "busy turn", DesiredConfig: map[string]string{"mode": "yolo"}, ExplicitFullPermission: true,
	})
	<-startedCh

	// Atomically replace binary on disk -> syncDriversFromAgentManager must detect the new fingerprint.
	atomicReplaceExecutable(t, binPath, buildFakeACPScript(t, fakeACPScriptOpts{Tag: "v2", Version: "2.0.0"}), nil)
	sig2, ok := mgr.DriverSignatureFor(protocol.AdapterAgy)
	if !ok || sig2 == sig1 {
		t.Fatalf("expected sig2 != sig1 after replace")
	}

	r.syncDriversFromAgentManager([]protocol.AgentProbe{
		{Adapter: protocol.AdapterAgy, Enabled: true, State: protocol.AgentStateReady},
	})

	// Idle std1 must already be closed; active in-flight yolo1 must remain undisturbed!
	if std1.closedDriver == 0 {
		t.Fatalf("expected idle retired standard driver std1 to be swept immediately")
	}
	if yolo1.closedDriver != 0 || yolo1.closedSessions != 0 {
		t.Fatalf("active in-flight YOLO driver yolo1 closed prematurely: sessions=%d driver=%d", yolo1.closedSessions, yolo1.closedDriver)
	}
	r.driverMu.Lock()
	gotSig := r.driverBins[protocol.AdapterAgy]
	gotDrv := r.drivers[protocol.AdapterAgy]
	gotYolo := r.agyYoloDriver
	r.driverMu.Unlock()
	if gotSig != sig2 || gotDrv == std1 || gotYolo != nil {
		t.Fatalf("expected new driver installed with sig2 and nil agyYoloDriver, got sigMatch=%v sameStd=%v yolo=%v", gotSig == sig2, gotDrv == std1, gotYolo)
	}

	// Let in-flight YOLO attempt complete -> retired yolo1 must then be swept cleanly.
	releasePrompt()
	if err := r.WaitAttemptDone(ctx, "att_yolo_busy"); err != nil {
		t.Fatal(err)
	}
	if yolo1.closedSessions == 0 || yolo1.closedDriver == 0 {
		t.Fatalf("expected retired yolo1 to be closed once idle, got sessions=%d driver=%d", yolo1.closedSessions, yolo1.closedDriver)
	}
}

// P0 #1 regression: a driver retired concurrently AFTER sweepRetiredDrivers snapshots inUse
// (while actively serving an in-flight attempt) MUST NOT be closed by that sweep.
func TestSweepRetiredDriversDoesNotCloseNewlyRetiredInFlightDriver(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	drvA := &hookableStubDriver{stubAdapterDriver: &stubAdapterDriver{nextSeq: 0}}
	drvB := &hookableStubDriver{stubAdapterDriver: &stubAdapterDriver{nextSeq: 10}}
	drvC := &hookableStubDriver{stubAdapterDriver: &stubAdapterDriver{nextSeq: 20}}

	r, err := New(ctx, Config{
		MachineID:  "hub-node",
		DataDir:    t.TempDir(),
		SocketPath: "none",
		Drivers:    map[protocol.Adapter]AcpAdapterDriver{protocol.AdapterAgy: drvB},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close(context.Background()) }()

	_ = drvA.Start(ctx, r.handleSessionUpdate, r.handlePermissionRequest)
	_ = drvC.Start(ctx, r.handleSessionUpdate, r.handlePermissionRequest)

	// drvA is already retired and idle.
	r.driverMu.Lock()
	r.retiredDrivers = append(r.retiredDrivers, drvA)
	r.driverMu.Unlock()

	var attB *attemptContext
	var slotB *sessionSlot

	// Simulate exact concurrent interleaving: right AFTER sweepRetiredDrivers built its inUse
	// snapshot (which does not include drvB yet) and right BEFORE its final driverMu lock,
	// a new in-flight attempt binds drvB AND another goroutine retires drvB!
	r.onBeforeSweepCloseHook = func() {
		r.onBeforeSweepCloseHook = nil
		slotB = r.getOrCreateSessionSlot("ses_sweep_race")
		slotB.mu.Lock()
		slotB.adapter = protocol.AdapterAgy
		slotB.driver = drvB
		slotB.providerSessionID = "sid_sweep_race"
		slotB.runtimeState = protocol.SessionLive
		slotB.inFlightPrompt = true
		slotB.mu.Unlock()

		attB = &attemptContext{
			dispatch: protocol.AttemptDispatchFrame{
				AttemptID:   "att_sweep_race",
				TaskID:      "tsk_sweep_race",
				WBSessionID: "ses_sweep_race",
				Adapter:     protocol.AdapterAgy,
			},
			slot:              slotB,
			driver:            drvB,
			state:             protocol.AttemptRunning,
			providerSessionID: "sid_sweep_race",
			finalized:         false,
			pendingApprovals:  map[string]*pendingApprovalHandle{},
			doneCh:            make(chan struct{}),
		}
		r.mu.Lock()
		r.attempts[attB.dispatch.AttemptID] = attB
		r.sessionOwner[attB.providerSessionID] = attB.dispatch.AttemptID
		r.mu.Unlock()

		r.driverMu.Lock()
		r.retiredDrivers = append(r.retiredDrivers, drvB)
		r.drivers[protocol.AdapterAgy] = drvC
		r.driverMu.Unlock()
	}

	r.sweepRetiredDrivers()

	drvA.mu.Lock()
	closedA := drvA.closeCount
	drvA.mu.Unlock()
	drvB.mu.Lock()
	closedB := drvB.closeCount
	drvB.mu.Unlock()

	if closedA != 1 {
		t.Fatalf("expected already-retired idle drvA to be closed once, got %d", closedA)
	}
	if closedB != 0 {
		t.Fatalf("newly-retired in-flight drvB was closed against stale inUse snapshot (closeCount=%d)", closedB)
	}

	// Once the in-flight attempt finishes and finalizes, the next sweep must close drvB cleanly.
	slotB.mu.Lock()
	slotB.inFlightPrompt = false
	slotB.mu.Unlock()
	r.completeInMemoryFinalize(attB, protocol.AttemptSucceeded)

	drvB.mu.Lock()
	closedBAfter := drvB.closeCount
	drvB.mu.Unlock()
	if closedBAfter != 1 {
		t.Fatalf("expected drvB to close once after attempt finalized, got %d", closedBAfter)
	}
	r.driverMu.Lock()
	rem := len(r.retiredDrivers)
	r.driverMu.Unlock()
	if rem != 0 {
		t.Fatalf("expected retiredDrivers empty after final sweep, got %d", rem)
	}
}

// P1 #1 (Round 2) regression: if a session slot is rebound to a fresh driver between
// sweepRetiredDrivers' idle-candidate scan and lock re-acquisition, sweepRetiredDrivers
// MUST NOT call CloseSession on the newly-rebound driver.
func TestSweepRetiredDriversDoesNotCloseNewlyReboundDriverSession(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	oldDrv := &hookableStubDriver{stubAdapterDriver: &stubAdapterDriver{nextSeq: 0}}
	newDrv := &hookableStubDriver{stubAdapterDriver: &stubAdapterDriver{nextSeq: 10}}

	r, err := New(ctx, Config{
		MachineID:  "hub-node",
		DataDir:    t.TempDir(),
		SocketPath: "none",
		Drivers:    map[protocol.Adapter]AcpAdapterDriver{protocol.AdapterAgy: newDrv},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close(context.Background()) }()

	_ = oldDrv.Start(ctx, r.handleSessionUpdate, r.handlePermissionRequest)
	sid := acp.SessionId("sid_rebind_1")

	slot := r.getOrCreateSessionSlot("ses_rebind")
	slot.mu.Lock()
	slot.adapter = protocol.AdapterAgy
	slot.driver = oldDrv
	slot.providerSessionID = sid
	slot.runtimeState = protocol.SessionLive
	slot.inFlightPrompt = false
	slot.mu.Unlock()

	r.driverMu.Lock()
	r.retiredDrivers = append(r.retiredDrivers, oldDrv)
	r.driverMu.Unlock()

	// Right after sweepRetiredDrivers records (ses_rebind, oldDrv, sid) as idle on oldDrv,
	// simulate a dispatch rebinding the slot to newDrv with the same resumed SID and finishing.
	r.onBeforeSweepIdleCloseHook = func() {
		r.onBeforeSweepIdleCloseHook = nil
		slot.mu.Lock()
		slot.driver = newDrv
		slot.providerSessionID = sid
		slot.runtimeState = protocol.SessionLive
		slot.inFlightPrompt = false
		slot.mu.Unlock()
	}

	r.sweepRetiredDrivers()

	newDrv.mu.Lock()
	newCloseSess := newDrv.closeSessionCalls
	newCloseDrv := newDrv.closeCount
	newDrv.mu.Unlock()
	if newCloseSess != 0 || newCloseDrv != 0 {
		t.Fatalf("sweepRetiredDrivers closed newly-rebound driver/session: closeSession=%d closeDriver=%d", newCloseSess, newCloseDrv)
	}
	slot.mu.Lock()
	gotDrv := slot.driver
	gotState := slot.runtimeState
	slot.mu.Unlock()
	if gotDrv != newDrv || gotState != protocol.SessionLive {
		t.Fatalf("expected slot to stay live on newDrv, got sameDrv=%v state=%q", gotDrv == newDrv, gotState)
	}
	oldDrv.mu.Lock()
	oldClosed := oldDrv.closeCount
	oldDrv.mu.Unlock()
	if oldClosed != 1 {
		t.Fatalf("expected retired oldDrv to still be closed once, got %d", oldClosed)
	}
}

// P1 #3 (Round 2) regression: if a binary is transiently missing during ProbeAllWithRev
// (producing not_installed / bin_not_found) and is restored before syncDriversFromAgentManager,
// healthy standard & YOLO drivers must be preserved (same inode) or rotated cleanly (new inode).
func TestSyncDriversFromAgentManagerPreservesHealthyDriversOnTransientMissingProbe(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX rename and fake shell ACP test")
	}
	ctx := context.Background()
	tmp := t.TempDir()
	binPath := filepath.Join(tmp, "agy")
	asidePath := binPath + ".aside"
	if err := os.WriteFile(binPath, []byte(buildFakeACPScript(t, fakeACPScriptOpts{Tag: "v1"})), 0o755); err != nil {
		t.Fatal(err)
	}

	mgr := newIsolatedAgyAgentManager(tmp, binPath)
	sig1, ok := mgr.DriverSignatureFor(protocol.AdapterAgy)
	if !ok {
		t.Fatal("expected sig1")
	}
	r, err := New(ctx, Config{
		MachineID:    "hub-node",
		DataDir:      t.TempDir(),
		SocketPath:   "none",
		AgentManager: mgr,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close(context.Background()) }()

	std1 := &agyYoloStubDriver{stubAdapterDriver: &stubAdapterDriver{nextSeq: 0}, skip: false}
	yolo1 := &agyYoloStubDriver{stubAdapterDriver: &stubAdapterDriver{nextSeq: 10}, skip: true}
	_ = std1.Start(ctx, r.handleSessionUpdate, r.handlePermissionRequest)
	_ = yolo1.Start(ctx, r.handleSessionUpdate, r.handlePermissionRequest)
	r.driverMu.Lock()
	r.drivers[protocol.AdapterAgy] = std1
	r.driverBins[protocol.AdapterAgy] = sig1
	r.driverStarted[protocol.AdapterAgy] = true
	r.agyYoloDriver = yolo1
	r.agyYoloStarted = true
	r.supportedAdps = []protocol.Adapter{protocol.AdapterAgy}
	r.driverMu.Unlock()

	// 1. Move binary aside during ProbeAllWithRev -> probe reports missing binary (bin_not_found / not_installed).
	if err := os.Rename(binPath, asidePath); err != nil {
		t.Fatal(err)
	}
	probes, _, fresh := mgr.ProbeAllWithRev(ctx)
	if !fresh {
		t.Fatal("expected fresh probes")
	}
	var agyProbe protocol.AgentProbe
	for _, p := range probes {
		if p.Adapter == protocol.AdapterAgy {
			agyProbe = p
		}
	}
	if agyProbe.State == protocol.AgentStateReady {
		t.Fatalf("expected non-ready probe while binary was missing, got %+v", agyProbe)
	}

	// Restore exact original inode BEFORE syncDriversFromAgentManager runs.
	if err := os.Rename(asidePath, binPath); err != nil {
		t.Fatal(err)
	}
	r.syncDriversFromAgentManager(probes)

	r.driverMu.Lock()
	gotStd := r.drivers[protocol.AdapterAgy]
	gotYolo := r.agyYoloDriver
	gotSig := r.driverBins[protocol.AdapterAgy]
	gotSupported := append([]protocol.Adapter(nil), r.supportedAdps...)
	r.driverMu.Unlock()
	if gotStd != std1 || gotYolo != yolo1 || gotSig != sig1 || std1.closedDriver != 0 || yolo1.closedDriver != 0 {
		t.Fatalf("transient missing probe wiped healthy drivers: sameStd=%v sameYolo=%v sigMatch=%v closedStd=%d closedYolo=%d",
			gotStd == std1, gotYolo == yolo1, gotSig == sig1, std1.closedDriver, yolo1.closedDriver)
	}
	foundAgy := false
	for _, adp := range gotSupported {
		if adp == protocol.AdapterAgy {
			foundAgy = true
		}
	}
	if !foundAgy {
		t.Fatalf("expected agy kept in supportedAdps, got %v", gotSupported)
	}

	// 2. Now replace with a NEW inode before syncing the same transient-missing probe -> must rotate cleanly!
	atomicReplaceExecutable(t, binPath, buildFakeACPScript(t, fakeACPScriptOpts{Tag: "v2", Version: "2.0.0"}), nil)
	sig2, ok := mgr.DriverSignatureFor(protocol.AdapterAgy)
	if !ok || sig2 == sig1 {
		t.Fatal("expected new sig2 after replacement")
	}
	r.syncDriversFromAgentManager(probes)

	r.driverMu.Lock()
	gotStd2 := r.drivers[protocol.AdapterAgy]
	gotYolo2 := r.agyYoloDriver
	gotSig2 := r.driverBins[protocol.AdapterAgy]
	gotSupported2 := append([]protocol.Adapter(nil), r.supportedAdps...)
	r.driverMu.Unlock()
	if gotStd2 == nil || gotStd2 == std1 || gotYolo2 != nil || gotSig2 != sig2 {
		t.Fatalf("expected clean rotation on new inode during transient probe, got std=%v sameStd=%v yolo=%v sigMatch=%v",
			gotStd2 != nil, gotStd2 == std1, gotYolo2, gotSig2 == sig2)
	}
	if std1.closedDriver == 0 || yolo1.closedDriver == 0 {
		t.Fatalf("expected rotated idle std1 and yolo1 to be swept, got std=%d yolo=%d", std1.closedDriver, yolo1.closedDriver)
	}
	foundAgy = false
	for _, adp := range gotSupported2 {
		if adp == protocol.AdapterAgy {
			foundAgy = true
		}
	}
	if !foundAgy {
		t.Fatalf("expected agy kept in supportedAdps after rotation, got %v", gotSupported2)
	}
}

func TestProactiveRefreshInEnsureDriverStartedAndYoloAndScoped(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX atomic rename/inode and fake shell ACP test")
	}
	ctx := context.Background()
	tmp := t.TempDir()
	binPath := filepath.Join(tmp, "agy")
	logFile := filepath.Join(tmp, "acp.log")

	writeVer := func(tag string) string {
		return buildFakeACPScript(t, fakeACPScriptOpts{
			Tag:       tag,
			Version:   tag,
			LogFile:   logFile,
			EnvLogVar: "ORBIT_TEST_SCOPE",
		})
	}
	if err := os.WriteFile(binPath, []byte(writeVer("v1")), 0o755); err != nil {
		t.Fatal(err)
	}

	mgr := newIsolatedAgyAgentManager(tmp, binPath)
	r, err := New(ctx, Config{
		MachineID:    "hub-node",
		DataDir:      t.TempDir(),
		SocketPath:   "none",
		AgentManager: mgr,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close(context.Background()) }()

	// 1. Start both standard and YOLO drivers on v1.
	std1, err := r.ensureDriverStarted(ctx, protocol.AdapterAgy)
	if err != nil {
		t.Fatalf("ensureDriverStarted v1: %v", err)
	}
	yolo1, err := r.ensureAgyYoloDriverStarted(ctx)
	if err != nil {
		t.Fatalf("ensureAgyYoloDriverStarted v1: %v", err)
	}

	// Replace binary v1 -> v2 WITHOUT running any periodic probe or syncDriversFromAgentManager!
	atomicReplaceExecutable(t, binPath, writeVer("v2"), nil)

	std2, err := r.ensureDriverStarted(ctx, protocol.AdapterAgy)
	if err != nil {
		t.Fatalf("ensureDriverStarted v2: %v", err)
	}
	if std2 == std1 {
		t.Fatal("expected ensureDriverStarted to swap to fresh v2 driver")
	}
	yolo2, err := r.ensureAgyYoloDriverStarted(ctx)
	if err != nil {
		t.Fatalf("ensureAgyYoloDriverStarted v2: %v", err)
	}
	if yolo2 == yolo1 {
		t.Fatal("expected ensureAgyYoloDriverStarted to create fresh v2 YOLO driver")
	}

	// Replace binary v2 -> v3 and trigger proactive refresh directly from ensureAgyYoloDriverStarted!
	atomicReplaceExecutable(t, binPath, writeVer("v3"), nil)
	yolo3, err := r.ensureAgyYoloDriverStarted(ctx)
	if err != nil {
		t.Fatalf("ensureAgyYoloDriverStarted v3: %v", err)
	}
	if yolo3 == yolo2 {
		t.Fatal("expected ensureAgyYoloDriverStarted to swap to fresh v3 YOLO driver")
	}
	r.driverMu.Lock()
	remainingRetired := len(r.retiredDrivers)
	r.driverMu.Unlock()
	if remainingRetired != 0 {
		t.Fatalf("expected all idle retired drivers swept immediately, remaining=%d", remainingRetired)
	}

	// 2. Project-scoped driver proactive refresh between turns (no periodic probe).
	workDir := t.TempDir()
	scopeEnv := map[string]string{"ORBIT_TEST_SCOPE": "alpha"}

	r.HandleDispatch(protocol.AttemptDispatchFrame{
		AttemptID: "att_scoped_1", TaskID: "tsk_scoped", ProjectID: protocol.ScratchProjectID,
		WBSessionID: "ses_scoped_bin", WorktreePath: workDir, LeaseToken: "tok_s1",
		Adapter: protocol.AdapterAgy, ProjectEnv: scopeEnv, Prompt: "turn 1",
	})
	if err := r.WaitAttemptDone(ctx, "att_scoped_1"); err != nil {
		t.Fatalf("scoped turn 1 failed: %v", err)
	}
	slot := r.getOrCreateSessionSlot("ses_scoped_bin")
	slot.mu.Lock()
	scopedDrv1 := slot.driver
	scopedSig1 := slot.driverSig
	sid1 := slot.providerSessionID
	isScoped1 := slot.scopedDriver
	slot.mu.Unlock()
	if !isScoped1 || scopedDrv1 == nil || scopedSig1 == "" || sid1 == "" {
		t.Fatalf("expected scoped driver with sig on turn 1, got scoped=%v drv=%v sig=%q sid=%q", isScoped1, scopedDrv1, scopedSig1, sid1)
	}

	// Turn 2 with unchanged binary must reuse the exact same scoped driver.
	r.HandleDispatch(protocol.AttemptDispatchFrame{
		AttemptID: "att_scoped_2", TaskID: "tsk_scoped", ProjectID: protocol.ScratchProjectID,
		WBSessionID: "ses_scoped_bin", WorktreePath: workDir, ProviderSessionID: string(sid1), ExpectedSessionCWD: workDir,
		LeaseToken: "tok_s2", Adapter: protocol.AdapterAgy, ProjectEnv: scopeEnv, Prompt: "turn 2",
	})
	if err := r.WaitAttemptDone(ctx, "att_scoped_2"); err != nil {
		t.Fatalf("scoped turn 2 failed: %v", err)
	}
	slot.mu.Lock()
	scopedDrv2 := slot.driver
	slot.mu.Unlock()
	if scopedDrv2 != scopedDrv1 {
		t.Fatal("expected scoped driver to be reused when binary and env are unchanged")
	}

	// Atomically replace binary v3 -> v4 -> Turn 3 must detach old scoped driver, build v4 scoped driver, and resume sid1!
	atomicReplaceExecutable(t, binPath, writeVer("v4"), nil)
	sig4, ok := mgr.DriverSignatureFor(protocol.AdapterAgy)
	if !ok || sig4 == scopedSig1 {
		t.Fatal("expected new sig4 after atomic replace")
	}

	r.HandleDispatch(protocol.AttemptDispatchFrame{
		AttemptID: "att_scoped_3", TaskID: "tsk_scoped", ProjectID: protocol.ScratchProjectID,
		WBSessionID: "ses_scoped_bin", WorktreePath: workDir, ProviderSessionID: string(sid1), ExpectedSessionCWD: workDir,
		LeaseToken: "tok_s3", Adapter: protocol.AdapterAgy, ProjectEnv: scopeEnv, Prompt: "turn 3",
	})
	if err := r.WaitAttemptDone(ctx, "att_scoped_3"); err != nil {
		t.Fatalf("scoped turn 3 failed: %v", err)
	}
	slot.mu.Lock()
	scopedDrv3 := slot.driver
	scopedSig3 := slot.driverSig
	sid3 := slot.providerSessionID
	slot.mu.Unlock()
	if scopedDrv3 == scopedDrv1 || scopedDrv3 == nil {
		t.Fatal("expected Turn 3 to replace stale project-scoped driver with fresh v4 driver")
	}
	if scopedSig3 != sig4 {
		t.Fatalf("expected slot.driverSig=%q, got %q", sig4, scopedSig3)
	}
	if sid3 != sid1 {
		t.Fatalf("expected Turn 3 to resume existing sid %q on fresh v4 scoped driver, got %q", sid1, sid3)
	}

	logBytes, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatal(err)
	}
	logText := string(logBytes)
	for _, want := range []string{
		"v2|initialize|",
		"v3|initialize|acp --stdio --process-per-session --dangerously-skip-permissions|",
		"v4|session/resume|acp --stdio --process-per-session|alpha",
	} {
		if !strings.Contains(logText, want) {
			t.Fatalf("expected log to contain %q, full log:\n%s", want, logText)
		}
	}
}

// P1 #3 regression: transient missing/unstat-able executable (ENOENT) must report ok=false
// and MUST NOT falsely retire active standard/YOLO drivers or detach live project-scoped sessions.
func TestTransientStatENOENTDoesNotRetireDriverOrDetachScopedSession(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX rename and fake shell ACP test")
	}
	ctx := context.Background()
	tmp := t.TempDir()
	binPath := filepath.Join(tmp, "agy")
	asidePath := binPath + ".aside"
	if err := os.WriteFile(binPath, []byte(buildFakeACPScript(t, fakeACPScriptOpts{
		Tag:       "orig",
		EnvLogVar: "ORBIT_TEST_SCOPE",
	})), 0o755); err != nil {
		t.Fatal(err)
	}

	if fp, ok := executableFingerprint(filepath.Join(tmp, "does-not-exist")); ok || fp != "" {
		t.Fatalf("expected ok=false for missing path, got ok=%v fp=%q", ok, fp)
	}

	mgr := newIsolatedAgyAgentManager(tmp, binPath)
	r, err := New(ctx, Config{
		MachineID:    "hub-node",
		DataDir:      t.TempDir(),
		SocketPath:   "none",
		AgentManager: mgr,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close(context.Background()) }()

	std1, err := r.ensureDriverStarted(ctx, protocol.AdapterAgy)
	if err != nil {
		t.Fatal(err)
	}
	yolo1, err := r.ensureAgyYoloDriverStarted(ctx)
	if err != nil {
		t.Fatal(err)
	}

	workDir := t.TempDir()
	scopeEnv := map[string]string{"ORBIT_TEST_SCOPE": "sticky"}
	r.HandleDispatch(protocol.AttemptDispatchFrame{
		AttemptID: "att_tr_1", TaskID: "tsk_tr", ProjectID: protocol.ScratchProjectID,
		WBSessionID: "ses_tr_scoped", WorktreePath: workDir, LeaseToken: "tok_tr1",
		Adapter: protocol.AdapterAgy, ProjectEnv: scopeEnv, Prompt: "turn 1",
	})
	if err := r.WaitAttemptDone(ctx, "att_tr_1"); err != nil {
		t.Fatal(err)
	}
	slot := r.getOrCreateSessionSlot("ses_tr_scoped")
	slot.mu.Lock()
	scoped1 := slot.driver
	sig1 := slot.driverSig
	sid1 := slot.providerSessionID
	slot.mu.Unlock()

	// Move binary aside temporarily (transient ENOENT while preserving original inode).
	if err := os.Rename(binPath, asidePath); err != nil {
		t.Fatal(err)
	}
	restored := false
	defer func() {
		if !restored {
			_ = os.Rename(asidePath, binPath)
		}
	}()

	if sig, ok := mgr.DriverSignatureFor(protocol.AdapterAgy); ok || sig != "" {
		t.Fatalf("expected DriverSignatureFor ok=false on transient ENOENT, got ok=%v sig=%q", ok, sig)
	}
	if drv, sig, ok := mgr.BuildDriverFor(protocol.AdapterAgy); ok || drv != nil || sig != "" {
		t.Fatalf("expected BuildDriverFor ok=false on transient ENOENT, got ok=%v sig=%q", ok, sig)
	}

	// Proactive checks during transient ENOENT must keep existing started drivers intact.
	stdDuring, err := r.ensureDriverStarted(ctx, protocol.AdapterAgy)
	if err != nil || stdDuring != std1 {
		t.Fatalf("expected std1 kept during transient ENOENT, got same=%v err=%v", stdDuring == std1, err)
	}
	yoloDuring, err := r.ensureAgyYoloDriverStarted(ctx)
	if err != nil || yoloDuring != yolo1 {
		t.Fatalf("expected yolo1 kept during transient ENOENT, got same=%v err=%v", yoloDuring == yolo1, err)
	}

	// Live scoped session turn during transient ENOENT must NOT detach or replace scoped1.
	r.HandleDispatch(protocol.AttemptDispatchFrame{
		AttemptID: "att_tr_2", TaskID: "tsk_tr", ProjectID: protocol.ScratchProjectID,
		WBSessionID: "ses_tr_scoped", WorktreePath: workDir, ProviderSessionID: string(sid1), ExpectedSessionCWD: workDir,
		LeaseToken: "tok_tr2", Adapter: protocol.AdapterAgy, ProjectEnv: scopeEnv, Prompt: "turn 2",
	})
	if err := r.WaitAttemptDone(ctx, "att_tr_2"); err != nil {
		t.Fatal(err)
	}
	slot.mu.Lock()
	scopedDuring := slot.driver
	sidDuring := slot.providerSessionID
	slot.mu.Unlock()
	if scopedDuring != scoped1 || sidDuring != sid1 {
		t.Fatalf("transient ENOENT falsely detached live scoped session: sameDrv=%v sid=%q", scopedDuring == scoped1, sidDuring)
	}

	// Restore the exact original inode back to binPath -> everything continues reusing original drivers.
	if err := os.Rename(asidePath, binPath); err != nil {
		t.Fatal(err)
	}
	restored = true

	stdAfter, err := r.ensureDriverStarted(ctx, protocol.AdapterAgy)
	if err != nil || stdAfter != std1 {
		t.Fatalf("expected std1 reused after original inode restored, got same=%v err=%v", stdAfter == std1, err)
	}
	yoloAfter, err := r.ensureAgyYoloDriverStarted(ctx)
	if err != nil || yoloAfter != yolo1 {
		t.Fatalf("expected yolo1 reused after original inode restored, got same=%v err=%v", yoloAfter == yolo1, err)
	}

	r.HandleDispatch(protocol.AttemptDispatchFrame{
		AttemptID: "att_tr_3", TaskID: "tsk_tr", ProjectID: protocol.ScratchProjectID,
		WBSessionID: "ses_tr_scoped", WorktreePath: workDir, ProviderSessionID: string(sid1), ExpectedSessionCWD: workDir,
		LeaseToken: "tok_tr3", Adapter: protocol.AdapterAgy, ProjectEnv: scopeEnv, Prompt: "turn 3",
	})
	if err := r.WaitAttemptDone(ctx, "att_tr_3"); err != nil {
		t.Fatal(err)
	}
	slot.mu.Lock()
	scopedAfter := slot.driver
	sigAfter := slot.driverSig
	slot.mu.Unlock()
	if scopedAfter != scoped1 || sigAfter != sig1 {
		t.Fatalf("expected scoped1 reused after original inode restored: sameDrv=%v sameSig=%v", scopedAfter == scoped1, sigAfter == sig1)
	}
}

// P1 #4 regression: if the binary is atomically replaced between probeOneForRev (v1) and
// TestAgent's active session (v2), v1 probe.Commands must NEVER pollute v2's capCache.
func TestTestAgentDoesNotPolluteV2CapCacheWithV1Commands(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX atomic rename and fake shell ACP test")
	}
	tmp := t.TempDir()
	binPath := filepath.Join(tmp, "agy")
	v2StagePath := filepath.Join(tmp, "agy.v2.staged")

	v2Script := buildFakeACPScript(t, fakeACPScriptOpts{
		Tag:          "v2",
		Version:      "2.0.0",
		Model:        "model-v2",
		SlashCommand: "cmd-v2",
	})
	if err := os.WriteFile(v2StagePath, []byte(v2Script), 0o755); err != nil {
		t.Fatal(err)
	}

	// v1 atomically replaces binPath with v2 during probeOneForRev's session/close — right before
	// TestAgent launches its active test driver!
	swapShell := fmt.Sprintf(`mv %q %q && mv %q %q && rm -f %q`,
		binPath, binPath+".v1.old", v2StagePath, binPath, binPath+".v1.old")
	v1Script := buildFakeACPScript(t, fakeACPScriptOpts{
		Tag:          "v1",
		Version:      "1.0.0",
		Model:        "model-v1",
		SlashCommand: "cmd-v1",
		OnCloseShell: swapShell,
	})
	if err := os.WriteFile(binPath, []byte(v1Script), 0o755); err != nil {
		t.Fatal(err)
	}

	mgr := newIsolatedAgyAgentManager(tmp, binPath)
	probe, _, err := mgr.TestAgent(context.Background(), protocol.AdapterAgy)
	if err != nil {
		t.Fatalf("TestAgent failed: %v", err)
	}
	if probe.State != protocol.AgentStateReady || probe.BridgeVersion != "2.0.0" {
		t.Fatalf("expected ready v2 probe from TestAgent, got state=%q version=%q", probe.State, probe.BridgeVersion)
	}
	if len(probe.Models) != 1 || probe.Models[0] != "model-v2" {
		t.Fatalf("expected v2 model from TestAgent, got %+v", probe.Models)
	}
	hasCmd := func(cmds []protocol.AgentSlashCommand, name string) bool {
		for _, c := range cmds {
			if c.Name == name {
				return true
			}
		}
		return false
	}
	if hasCmd(probe.Commands, "cmd-v1") {
		t.Fatalf("TestAgent leaked v1 command into v2 result: %+v", probe.Commands)
	}
	if !hasCmd(probe.Commands, "cmd-v2") {
		t.Fatalf("expected TestAgent to collect v2 command, got %+v", probe.Commands)
	}

	// Subsequent ProbeOne hits capCache[v2] and MUST serve v2 commands (zero v1 command pollution).
	p2 := mgr.ProbeOne(context.Background(), protocol.AdapterAgy)
	if hasCmd(p2.Commands, "cmd-v1") || !hasCmd(p2.Commands, "cmd-v2") {
		t.Fatalf("v2 capCache polluted or missing v2 commands on follow-up ProbeOne: %+v", p2.Commands)
	}
}

// P1 #4 (Round 2) regression: when binary swaps v1 (version 1.0.0) -> v2 (omits AgentInfo and has
// no managed package version) between probeOneForRev and TestAgent's active driver test,
// BridgeVersion must be cleared rather than retaining stale v1 version.
func TestTestAgentClearsStaleV1BridgeVersionWhenV2OmitsAgentInfo(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX atomic rename and fake shell ACP test")
	}
	tmp := t.TempDir()
	binPath := filepath.Join(tmp, "agy")
	v2StagePath := filepath.Join(tmp, "agy.v2.noinfo")

	v2Script := buildFakeACPScript(t, fakeACPScriptOpts{
		Tag:           "v2",
		OmitAgentInfo: true,
		Model:         "model-v2",
	})
	if err := os.WriteFile(v2StagePath, []byte(v2Script), 0o755); err != nil {
		t.Fatal(err)
	}
	swapShell := fmt.Sprintf(`mv %q %q && mv %q %q && rm -f %q`,
		binPath, binPath+".v1.old", v2StagePath, binPath, binPath+".v1.old")
	v1Script := buildFakeACPScript(t, fakeACPScriptOpts{
		Tag:          "v1",
		Version:      "1.0.0",
		Model:        "model-v1",
		OnCloseShell: swapShell,
	})
	if err := os.WriteFile(binPath, []byte(v1Script), 0o755); err != nil {
		t.Fatal(err)
	}

	mgr := newIsolatedAgyAgentManager(tmp, binPath)
	probe, _, err := mgr.TestAgent(context.Background(), protocol.AdapterAgy)
	if err != nil {
		t.Fatalf("TestAgent failed: %v", err)
	}
	if probe.State != protocol.AgentStateReady {
		t.Fatalf("expected ready probe, got %+v", probe)
	}
	if len(probe.Models) != 1 || probe.Models[0] != "model-v2" {
		t.Fatalf("expected v2 model, got %+v", probe.Models)
	}
	if probe.BridgeVersion != "" {
		t.Fatalf("expected stale v1 BridgeVersion cleared when v2 omits AgentInfo, got %q", probe.BridgeVersion)
	}
}

func TestRaceWindowRetryOnNewSessionResumeSessionAndCapAtOne(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX atomic rename/inode and fake shell ACP test")
	}
	ctx := context.Background()
	staleErr := errors.New("rpc error -32603: starting worker: fork/exec /tmp/agy.abc123.old: no such file or directory")

	t.Run("NewSession_RetriesOnceAndRevokesFailedDelegateToken", func(t *testing.T) {
		t.Parallel()
		tmp := testutil.TempDir(t)
		binPath := filepath.Join(tmp, "agy")
		logFile := filepath.Join(tmp, "new_retry.log")
		fakeOrbitBin := filepath.Join(tmp, "h8o")
		if err := os.WriteFile(fakeOrbitBin, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(binPath, []byte(buildFakeACPScript(t, fakeACPScriptOpts{
			Tag:     "fresh",
			LogFile: logFile,
		})), 0o755); err != nil {
			t.Fatal(err)
		}

		mgr := newIsolatedAgyAgentManager(tmp, binPath)
		sig, ok := mgr.DriverSignatureFor(protocol.AdapterAgy)
		if !ok {
			t.Fatal("expected sig")
		}

		sockPath := filepath.Join(tmp, "runner.sock")
		r, err := New(ctx, Config{
			MachineID:    "hub-node",
			DataDir:      t.TempDir(),
			SocketPath:   sockPath,
			OrbitBinPath: fakeOrbitBin,
			AgentManager: mgr,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := r.Start(ctx); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = r.Close(context.Background()) }()

		var mu sync.Mutex
		var failedTok string
		staleDrv := &hookableStubDriver{
			stubAdapterDriver: &stubAdapterDriver{},
			onNewSession: func(sctx context.Context, _, _ string) (acp.NewSessionResponse, error) {
				for _, srv := range SessionMCPServersFromContext(sctx) {
					if srv.Stdio != nil {
						for _, ev := range srv.Stdio.Env {
							if ev.Name == "ORBIT_DELEGATE_TOKEN" {
								mu.Lock()
								failedTok = ev.Value
								mu.Unlock()
							}
						}
					}
				}
				return acp.NewSessionResponse{}, staleErr
			},
		}
		_ = staleDrv.Start(ctx, r.handleSessionUpdate, r.handlePermissionRequest)
		r.driverMu.Lock()
		r.drivers[protocol.AdapterAgy] = staleDrv
		r.driverBins[protocol.AdapterAgy] = sig
		r.driverStarted[protocol.AdapterAgy] = true
		r.supportedAdps = []protocol.Adapter{protocol.AdapterAgy}
		r.driverMu.Unlock()

		r.HandleDispatch(protocol.AttemptDispatchFrame{
			AttemptID: "att_new_retry", TaskID: "tsk_new_retry", ProjectID: protocol.ScratchProjectID,
			WBSessionID: "ses_new_retry", LeaseToken: "tok_nr", Adapter: protocol.AdapterAgy,
			Prompt: "hello fresh",
		})
		if err := r.WaitAttemptDone(ctx, "att_new_retry"); err != nil {
			t.Fatalf("expected NewSession race-window retry to succeed, got: %v", err)
		}

		r.mu.Lock()
		att := r.attempts["att_new_retry"]
		mu.Lock()
		tok1 := failedTok
		mu.Unlock()
		_, failedTokStillLive := r.delegateTokens[tok1]
		r.mu.Unlock()

		if tok1 == "" {
			t.Fatal("expected failed NewSession attempt to receive an MCP delegate token")
		}
		if failedTokStillLive {
			t.Fatalf("delegate token %q from failed stale-binary NewSession was NOT revoked", tok1)
		}
		activeTok := r.DelegateTokenForSession("ses_new_retry")
		if activeTok == "" || activeTok == tok1 {
			t.Fatalf("expected fresh distinct delegate token on retry, got active=%q old=%q", activeTok, tok1)
		}
		att.mu.Lock()
		st := att.state
		gotSID := att.providerSessionID
		att.mu.Unlock()
		if st != protocol.AttemptSucceeded || !strings.HasPrefix(string(gotSID), "sid_fresh_") {
			t.Fatalf("unexpected retry outcome: state=%q sid=%q", st, gotSID)
		}
		staleDrv.mu.Lock()
		closed := staleDrv.closeCount
		staleDrv.mu.Unlock()
		if closed == 0 {
			t.Fatal("expected retired staleDrv to be closed after retry")
		}
	})

	t.Run("ResumeSession_RetriesBeforeNewSessionFallback", func(t *testing.T) {
		t.Parallel()
		tmp := t.TempDir()
		binPath := filepath.Join(tmp, "agy")
		logFile := filepath.Join(tmp, "resume_retry.log")
		if err := os.WriteFile(binPath, []byte(buildFakeACPScript(t, fakeACPScriptOpts{
			Tag:     "fresh",
			LogFile: logFile,
		})), 0o755); err != nil {
			t.Fatal(err)
		}
		mgr := newIsolatedAgyAgentManager(tmp, binPath)
		sig, ok := mgr.DriverSignatureFor(protocol.AdapterAgy)
		if !ok {
			t.Fatal("expected sig")
		}

		r, err := New(ctx, Config{
			MachineID:    "hub-node",
			DataDir:      t.TempDir(),
			SocketPath:   "none",
			AgentManager: mgr,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := r.Start(ctx); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = r.Close(context.Background()) }()
		_ = os.Truncate(logFile, 0)

		staleDrv := &hookableStubDriver{
			stubAdapterDriver: &stubAdapterDriver{},
			onResume: func(_ context.Context, _ acp.SessionId, _ string) (acp.ResumeSessionResponse, error) {
				return acp.ResumeSessionResponse{}, staleErr
			},
		}
		_ = staleDrv.Start(ctx, r.handleSessionUpdate, r.handlePermissionRequest)
		r.driverMu.Lock()
		r.drivers[protocol.AdapterAgy] = staleDrv
		r.driverBins[protocol.AdapterAgy] = sig
		r.driverStarted[protocol.AdapterAgy] = true
		r.supportedAdps = []protocol.Adapter{protocol.AdapterAgy}
		r.driverMu.Unlock()

		workDir := t.TempDir()
		r.HandleDispatch(protocol.AttemptDispatchFrame{
			AttemptID: "att_resume_retry", TaskID: "tsk_resume_retry", ProjectID: protocol.ScratchProjectID,
			WBSessionID: "ses_resume_retry", WorktreePath: workDir,
			ProviderSessionID: "sid_existing_42", ExpectedSessionCWD: workDir,
			LeaseToken: "tok_rr", Adapter: protocol.AdapterAgy, Prompt: "continue",
		})
		if err := r.WaitAttemptDone(ctx, "att_resume_retry"); err != nil {
			t.Fatalf("expected ResumeSession race-window retry to succeed, got: %v", err)
		}

		r.mu.Lock()
		att := r.attempts["att_resume_retry"]
		r.mu.Unlock()
		att.mu.Lock()
		st := att.state
		gotSID := att.providerSessionID
		att.mu.Unlock()
		if st != protocol.AttemptSucceeded || gotSID != "sid_existing_42" {
			t.Fatalf("expected resumed sid_existing_42 with AttemptSucceeded, got state=%q sid=%q", st, gotSID)
		}
		staleDrv.mu.Lock()
		rCalls, nCalls, closes := staleDrv.resumeCalls, staleDrv.newSessions, staleDrv.closeCount
		staleDrv.mu.Unlock()
		if rCalls != 1 || nCalls != 0 || closes == 0 {
			t.Fatalf("unexpected staleDrv stats: resume=%d new=%d close=%d", rCalls, nCalls, closes)
		}

		logTextBytes, err := os.ReadFile(logFile)
		if err != nil {
			t.Fatal(err)
		}
		logText := string(logTextBytes)
		if !strings.Contains(logText, "fresh|session/resume|") {
			t.Fatalf("expected fresh driver to execute session/resume, log:\n%s", logText)
		}
		if strings.Contains(logText, "fresh|session/new|") {
			t.Fatalf("fresh driver must NOT fall back to session/new when session/resume succeeds on retry, log:\n%s", logText)
		}
	})

	// P1 #1 regression: unrelated fork/exec error on ResumeSession MUST NOT trigger a stale rebuild
	// and MUST proceed cleanly to LoadSession (both regular turns and TriggerRolloverSeal), and a fresh
	// driver after a real stale rebuild MUST also try LoadSession if ResumeSession fails.
	t.Run("UnrelatedForkExecErrorProceedsToLoadSessionAndFreshDriverTriesLoad", func(t *testing.T) {
		t.Parallel()
		tmp := t.TempDir()
		binPath := filepath.Join(tmp, "agy")
		logFile := filepath.Join(tmp, "unrelated_fork.log")
		if err := os.WriteFile(binPath, []byte(buildFakeACPScript(t, fakeACPScriptOpts{
			Tag:        "fresh",
			LogFile:    logFile,
			FailResume: "resume unavailable for legacy session",
		})), 0o755); err != nil {
			t.Fatal(err)
		}
		mgr := newIsolatedAgyAgentManager(tmp, binPath)
		sig, _ := mgr.DriverSignatureFor(protocol.AdapterAgy)
		r, err := New(ctx, Config{
			MachineID: "hub-node", DataDir: t.TempDir(), SocketPath: "none", AgentManager: mgr,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := r.Start(ctx); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = r.Close(context.Background()) }()
		_ = os.Truncate(logFile, 0)

		unrelatedErr := errors.New("fork/exec /opt/project/restore-hook: no such file or directory")
		unrelatedWorkerErr := errors.New("starting worker: fork/exec /opt/project/restore-hook: no such file or directory")
		if isStaleExecutableSessionError(unrelatedErr, binPath) {
			t.Fatal("unrelated restore-hook fork/exec error must NOT match isStaleExecutableSessionError")
		}
		if isStaleExecutableSessionError(unrelatedWorkerErr, binPath) {
			t.Fatal("starting worker + unrelated restore-hook fork/exec error must NOT match isStaleExecutableSessionError")
		}

		// 1. Regular resume & TriggerRolloverSeal with unrelated fork/exec error (both with and without
		// "starting worker:" prefix): no rebuild, LoadSession succeeds!
		for _, tc := range []struct {
			name    string
			attID   string
			sesID   string
			sid     string
			trigger protocol.TriggerKind
			resErr  error
		}{
			{"regular", "att_unrel_reg", "ses_unrel_reg", "sid_unrel_1", "", unrelatedErr},
			{"warm_seal", "att_unrel_seal", "ses_unrel_seal", "sid_unrel_2", protocol.TriggerRolloverSeal, unrelatedErr},
			{"starting_worker_unrelated", "att_unrel_sw", "ses_unrel_sw", "sid_unrel_3", "", unrelatedWorkerErr},
		} {
			drv := &hookableStubDriver{
				stubAdapterDriver: &stubAdapterDriver{},
				onResume: func(_ context.Context, _ acp.SessionId, _ string) (acp.ResumeSessionResponse, error) {
					return acp.ResumeSessionResponse{}, tc.resErr
				},
			}
			_ = drv.Start(ctx, r.handleSessionUpdate, r.handlePermissionRequest)
			r.driverMu.Lock()
			r.drivers[protocol.AdapterAgy] = drv
			r.driverBins[protocol.AdapterAgy] = sig
			r.driverStarted[protocol.AdapterAgy] = true
			r.supportedAdps = []protocol.Adapter{protocol.AdapterAgy}
			r.driverMu.Unlock()

			workDir := t.TempDir()
			r.HandleDispatch(protocol.AttemptDispatchFrame{
				AttemptID: tc.attID, TaskID: "tsk_" + tc.name, ProjectID: protocol.ScratchProjectID,
				WBSessionID: tc.sesID, WorktreePath: workDir,
				ProviderSessionID: tc.sid, ExpectedSessionCWD: workDir,
				TriggerKind: tc.trigger,
				LeaseToken:  "tok_" + tc.name, Adapter: protocol.AdapterAgy, Prompt: "hi",
			})
			if err := r.WaitAttemptDone(ctx, tc.attID); err != nil {
				t.Fatalf("%s: %v", tc.name, err)
			}
			r.mu.Lock()
			att := r.attempts[tc.attID]
			r.mu.Unlock()
			att.mu.Lock()
			st, gotSID := att.state, att.providerSessionID
			att.mu.Unlock()
			drv.mu.Lock()
			rCalls, lCalls, nCalls, closes := drv.resumeCalls, drv.loadCalls, drv.newSessions, drv.closeCount
			drv.mu.Unlock()
			if st != protocol.AttemptSucceeded || string(gotSID) != tc.sid || rCalls != 1 || lCalls != 1 || nCalls != 0 || closes != 0 {
				t.Fatalf("%s: expected LoadSession success without rebuild; state=%q sid=%q resume=%d load=%d new=%d close=%d",
					tc.name, st, gotSID, rCalls, lCalls, nCalls, closes)
			}
		}

		// 2. Real stale-binary failure on ResumeSession -> rebuild fresh driver -> fresh driver fails
		// ResumeSession and MUST proceed to LoadSession (and succeed without falling back to NewSession).
		staleDrv := &hookableStubDriver{
			stubAdapterDriver: &stubAdapterDriver{},
			onResume: func(_ context.Context, _ acp.SessionId, _ string) (acp.ResumeSessionResponse, error) {
				return acp.ResumeSessionResponse{}, staleErr
			},
		}
		_ = staleDrv.Start(ctx, r.handleSessionUpdate, r.handlePermissionRequest)
		r.driverMu.Lock()
		r.drivers[protocol.AdapterAgy] = staleDrv
		r.driverBins[protocol.AdapterAgy] = sig
		r.driverStarted[protocol.AdapterAgy] = true
		r.driverMu.Unlock()

		workDir := t.TempDir()
		r.HandleDispatch(protocol.AttemptDispatchFrame{
			AttemptID: "att_stale_then_load", TaskID: "tsk_stl", ProjectID: protocol.ScratchProjectID,
			WBSessionID: "ses_stl", WorktreePath: workDir,
			ProviderSessionID: "sid_legacy_55", ExpectedSessionCWD: workDir,
			TriggerKind: protocol.TriggerRolloverSeal,
			LeaseToken:  "tok_stl", Adapter: protocol.AdapterAgy, Prompt: "seal",
		})
		if err := r.WaitAttemptDone(ctx, "att_stale_then_load"); err != nil {
			t.Fatal(err)
		}
		r.mu.Lock()
		att := r.attempts["att_stale_then_load"]
		r.mu.Unlock()
		att.mu.Lock()
		st, gotSID := att.state, att.providerSessionID
		att.mu.Unlock()
		if st != protocol.AttemptSucceeded || gotSID != "sid_legacy_55" {
			t.Fatalf("expected fresh driver to proceed from ResumeSession to LoadSession, got state=%q sid=%q", st, gotSID)
		}
		logBytes, _ := os.ReadFile(logFile)
		logText := string(logBytes)
		if !strings.Contains(logText, "fresh|session/resume|") || !strings.Contains(logText, "fresh|session/load|") || strings.Contains(logText, "fresh|session/new|") {
			t.Fatalf("expected fresh driver resume->load without new, log:\n%s", logText)
		}
	})

	// P1 #2 regression: when cold recovery fails ResumeSession & LoadSession on old driver with
	// non-stale errors and hits stale binary during fallback NewSession, rebuilding the driver MUST
	// loop back and try ResumeSession/LoadSession for expectedSID on the fresh driver FIRST!
	t.Run("ColdRecoveryFallbackNewSessionRebuildRetriesResumeBeforeNewSession", func(t *testing.T) {
		t.Parallel()
		tmp := t.TempDir()
		binPath := filepath.Join(tmp, "agy")
		logFile := filepath.Join(tmp, "cold_fallback_rebuild.log")
		if err := os.WriteFile(binPath, []byte(buildFakeACPScript(t, fakeACPScriptOpts{
			Tag:     "fresh",
			LogFile: logFile,
		})), 0o755); err != nil {
			t.Fatal(err)
		}
		mgr := newIsolatedAgyAgentManager(tmp, binPath)
		sig, _ := mgr.DriverSignatureFor(protocol.AdapterAgy)
		r, err := New(ctx, Config{
			MachineID: "hub-node", DataDir: t.TempDir(), SocketPath: "none", AgentManager: mgr,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := r.Start(ctx); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = r.Close(context.Background()) }()
		_ = os.Truncate(logFile, 0)

		staleDrv := &hookableStubDriver{
			stubAdapterDriver: &stubAdapterDriver{metaSP: false},
			onResume: func(_ context.Context, _ acp.SessionId, _ string) (acp.ResumeSessionResponse, error) {
				return acp.ResumeSessionResponse{}, errors.New("old driver cannot resume")
			},
			onLoad: func(_ context.Context, _ acp.SessionId, _ string) (acp.LoadSessionResponse, error) {
				return acp.LoadSessionResponse{}, errors.New("old driver cannot load")
			},
			onNewSession: func(_ context.Context, _, _ string) (acp.NewSessionResponse, error) {
				return acp.NewSessionResponse{}, staleErr
			},
		}
		_ = staleDrv.Start(ctx, r.handleSessionUpdate, r.handlePermissionRequest)
		r.driverMu.Lock()
		r.drivers[protocol.AdapterAgy] = staleDrv
		r.driverBins[protocol.AdapterAgy] = sig
		r.driverStarted[protocol.AdapterAgy] = true
		r.supportedAdps = []protocol.Adapter{protocol.AdapterAgy}
		r.driverMu.Unlock()

		workDir := t.TempDir()
		r.HandleDispatch(protocol.AttemptDispatchFrame{
			AttemptID: "att_cold_fb", TaskID: "tsk_cold_fb", ProjectID: protocol.ScratchProjectID,
			WBSessionID: "ses_cold_fb", WorktreePath: workDir,
			ProviderSessionID: "sid_cold_77", ExpectedSessionCWD: workDir,
			SystemPromptAppend: "system contract",
			LeaseToken:         "tok_cold_fb", Adapter: protocol.AdapterAgy, Prompt: "continue cold",
		})
		if err := r.WaitAttemptDone(ctx, "att_cold_fb"); err != nil {
			t.Fatal(err)
		}

		r.mu.Lock()
		att := r.attempts["att_cold_fb"]
		r.mu.Unlock()
		att.mu.Lock()
		st, gotSID := att.state, att.providerSessionID
		att.mu.Unlock()
		if st != protocol.AttemptSucceeded || gotSID != "sid_cold_77" {
			t.Fatalf("expected cold-recovery rebuild to resume sid_cold_77 on fresh driver, got state=%q sid=%q", st, gotSID)
		}
		logBytes, _ := os.ReadFile(logFile)
		logText := string(logBytes)
		if !strings.Contains(logText, "fresh|session/resume|") {
			t.Fatalf("expected fresh driver to try session/resume first, log:\n%s", logText)
		}
		if strings.Contains(logText, "fresh|session/new|") {
			t.Fatalf("fresh driver must NOT skip session/resume and jump straight to session/new, log:\n%s", logText)
		}
	})

	t.Run("WarmRolloverSeal_RetriesResumeAndNeverFallsBackToNewSession", func(t *testing.T) {
		t.Parallel()
		tmp := t.TempDir()
		binPath := filepath.Join(tmp, "agy")
		logFile := filepath.Join(tmp, "seal_retry.log")
		// Fresh binary rejects resume & load (e.g. session missing on disk), so warm seal MUST fail with WARM_SEAL_RESUME_FAILED.
		if err := os.WriteFile(binPath, []byte(buildFakeACPScript(t, fakeACPScriptOpts{
			Tag:        "fresh",
			LogFile:    logFile,
			FailResume: "session not found",
			FailLoad:   "session not found",
		})), 0o755); err != nil {
			t.Fatal(err)
		}
		mgr := newIsolatedAgyAgentManager(tmp, binPath)
		sig, _ := mgr.DriverSignatureFor(protocol.AdapterAgy)
		r, err := New(ctx, Config{
			MachineID: "hub-node", DataDir: t.TempDir(), SocketPath: "none", AgentManager: mgr,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := r.Start(ctx); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = r.Close(context.Background()) }()
		_ = os.Truncate(logFile, 0)

		staleDrv := &hookableStubDriver{
			stubAdapterDriver: &stubAdapterDriver{},
			onResume: func(_ context.Context, _ acp.SessionId, _ string) (acp.ResumeSessionResponse, error) {
				return acp.ResumeSessionResponse{}, staleErr
			},
		}
		_ = staleDrv.Start(ctx, r.handleSessionUpdate, r.handlePermissionRequest)
		r.driverMu.Lock()
		r.drivers[protocol.AdapterAgy] = staleDrv
		r.driverBins[protocol.AdapterAgy] = sig
		r.driverStarted[protocol.AdapterAgy] = true
		r.supportedAdps = []protocol.Adapter{protocol.AdapterAgy}
		r.driverMu.Unlock()

		workDir := t.TempDir()
		r.HandleDispatch(protocol.AttemptDispatchFrame{
			AttemptID: "att_seal_retry", TaskID: "tsk_seal", ProjectID: protocol.ScratchProjectID,
			WBSessionID: "ses_seal", WorktreePath: workDir,
			ProviderSessionID: "sid_seal_1", ExpectedSessionCWD: workDir,
			TriggerKind: protocol.TriggerRolloverSeal,
			LeaseToken:  "tok_seal", Adapter: protocol.AdapterAgy, Prompt: "seal",
		})
		if err := r.WaitAttemptDone(ctx, "att_seal_retry"); err != nil {
			t.Fatal(err)
		}

		_, items, err := r.Outbox().ReadUnacked(ctx, "att_seal_retry", 0, 100)
		if err != nil {
			t.Fatal(err)
		}
		foundWarmSealErr := false
		for _, it := range items {
			if it.FrameType == protocol.OutboxFrameState && it.Payload["state"] == string(protocol.AttemptFailed) {
				detail, _ := it.Payload["errorDetail"].(string)
				if strings.Contains(detail, "WARM_SEAL_RESUME_FAILED") {
					foundWarmSealErr = true
				}
			}
		}
		if !foundWarmSealErr {
			t.Fatalf("expected WARM_SEAL_RESUME_FAILED state frame, items=%+v", items)
		}
		logBytes, err := os.ReadFile(logFile)
		if err != nil {
			t.Fatal(err)
		}
		logText := string(logBytes)
		if !strings.Contains(logText, "fresh|session/resume|") || strings.Contains(logText, "fresh|session/new|") {
			t.Fatalf("warm seal must retry session/resume on fresh driver and NEVER call session/new, log:\n%s", logText)
		}
	})

	t.Run("WarmRolloverSeal_SucceedsWhenFreshDriverResumes", func(t *testing.T) {
		t.Parallel()
		tmp := t.TempDir()
		binPath := filepath.Join(tmp, "agy")
		logFile := filepath.Join(tmp, "seal_retry_ok.log")
		if err := os.WriteFile(binPath, []byte(buildFakeACPScript(t, fakeACPScriptOpts{
			Tag:     "fresh",
			LogFile: logFile,
		})), 0o755); err != nil {
			t.Fatal(err)
		}
		mgr := newIsolatedAgyAgentManager(tmp, binPath)
		sig, _ := mgr.DriverSignatureFor(protocol.AdapterAgy)
		r, err := New(ctx, Config{
			MachineID: "hub-node", DataDir: t.TempDir(), SocketPath: "none", AgentManager: mgr,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := r.Start(ctx); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = r.Close(context.Background()) }()
		_ = os.Truncate(logFile, 0)

		staleDrv := &hookableStubDriver{
			stubAdapterDriver: &stubAdapterDriver{},
			onResume: func(_ context.Context, _ acp.SessionId, _ string) (acp.ResumeSessionResponse, error) {
				return acp.ResumeSessionResponse{}, staleErr
			},
		}
		_ = staleDrv.Start(ctx, r.handleSessionUpdate, r.handlePermissionRequest)
		r.driverMu.Lock()
		r.drivers[protocol.AdapterAgy] = staleDrv
		r.driverBins[protocol.AdapterAgy] = sig
		r.driverStarted[protocol.AdapterAgy] = true
		r.supportedAdps = []protocol.Adapter{protocol.AdapterAgy}
		r.driverMu.Unlock()

		workDir := t.TempDir()
		r.HandleDispatch(protocol.AttemptDispatchFrame{
			AttemptID: "att_seal_ok", TaskID: "tsk_seal_ok", ProjectID: protocol.ScratchProjectID,
			WBSessionID: "ses_seal_ok", WorktreePath: workDir,
			ProviderSessionID: "sid_seal_ok_1", ExpectedSessionCWD: workDir,
			TriggerKind: protocol.TriggerRolloverSeal,
			LeaseToken:  "tok_seal_ok", Adapter: protocol.AdapterAgy, Prompt: "seal",
		})
		if err := r.WaitAttemptDone(ctx, "att_seal_ok"); err != nil {
			t.Fatal(err)
		}
		r.mu.Lock()
		att := r.attempts["att_seal_ok"]
		r.mu.Unlock()
		att.mu.Lock()
		st, sid := att.state, att.providerSessionID
		att.mu.Unlock()
		if st != protocol.AttemptSucceeded || sid != "sid_seal_ok_1" {
			t.Fatalf("expected warm seal retry to succeed on sid_seal_ok_1, got state=%q sid=%q", st, sid)
		}
		logBytes, _ := os.ReadFile(logFile)
		logText := string(logBytes)
		if !strings.Contains(logText, "fresh|session/resume|") || strings.Contains(logText, "fresh|session/new|") {
			t.Fatalf("expected warm seal retry to run session/resume without session/new, log:\n%s", logText)
		}
	})

	t.Run("PersistentFailure_StrictlyCappedAtOneRetry", func(t *testing.T) {
		t.Parallel()
		tmp := testutil.TempDir(t)
		binPath := filepath.Join(tmp, "agy")
		logFile := filepath.Join(tmp, "persist_fail.log")
		fakeOrbitBin := filepath.Join(tmp, "h8o")
		if err := os.WriteFile(fakeOrbitBin, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		errMsg := "starting worker: fork/exec /tmp/agy.dead.old: no such file or directory"
		if err := os.WriteFile(binPath, []byte(buildFakeACPScript(t, fakeACPScriptOpts{
			Tag:            "broken",
			LogFile:        logFile,
			FailNewSession: errMsg,
			FailResume:     errMsg,
			FailLoad:       errMsg,
		})), 0o755); err != nil {
			t.Fatal(err)
		}
		mgr := newIsolatedAgyAgentManager(tmp, binPath)
		sig, ok := mgr.DriverSignatureFor(protocol.AdapterAgy)
		if !ok {
			t.Fatal("expected sig")
		}
		r, err := New(ctx, Config{
			MachineID:    "hub-node",
			DataDir:      t.TempDir(),
			SocketPath:   filepath.Join(tmp, "runner.sock"),
			OrbitBinPath: fakeOrbitBin,
			AgentManager: mgr,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := r.Start(ctx); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = r.Close(context.Background()) }()

		// Manually register broken driver (ProbeAll reported init_error on broken session/new).
		drv0, _, ok := mgr.BuildDriverFor(protocol.AdapterAgy)
		if !ok {
			t.Fatal("expected driver")
		}
		r.driverMu.Lock()
		r.drivers[protocol.AdapterAgy] = drv0
		r.driverBins[protocol.AdapterAgy] = sig
		r.supportedAdps = []protocol.Adapter{protocol.AdapterAgy}
		r.driverMu.Unlock()
		_ = os.Truncate(logFile, 0)

		// 1. NewSession persistent failure: initial driver + strictly 1 rebuild = 2 session/new calls.
		r.HandleDispatch(protocol.AttemptDispatchFrame{
			AttemptID: "att_persist_new", TaskID: "tsk_pnew", ProjectID: protocol.ScratchProjectID,
			WBSessionID: "ses_pnew", LeaseToken: "tok_pn", Adapter: protocol.AdapterAgy, Prompt: "hi",
		})
		if err := r.WaitAttemptDone(ctx, "att_persist_new"); err != nil {
			t.Fatal(err)
		}
		r.mu.Lock()
		st1 := r.attempts["att_persist_new"].state
		leakedTokens1 := len(r.delegateTokens)
		r.mu.Unlock()
		if st1 != protocol.AttemptFailed {
			t.Fatalf("expected AttemptFailed on persistent broken binary, got %q", st1)
		}
		if leakedTokens1 != 0 {
			t.Fatalf("expected 0 leaked delegate tokens after failed NewSession retry, got %d", leakedTokens1)
		}
		rawLog1, _ := os.ReadFile(logFile)
		if got := strings.Count(string(rawLog1), "broken|session/new|"); got != 2 {
			t.Fatalf("expected strictly 2 session/new calls (initial + 1 retry), got %d; log:\n%s", got, string(rawLog1))
		}
		if got := strings.Count(string(rawLog1), "broken|initialize|"); got != 2 {
			t.Fatalf("expected strictly 2 driver initializations (initial + 1 rebuild), got %d; log:\n%s", got, string(rawLog1))
		}

		// 2. ResumeSession persistent failure: initial driver + strictly 1 rebuild (2 resume + 1 load on rebuilt driver, 0 session/new!).
		_ = os.Truncate(logFile, 0)
		workDir := t.TempDir()
		r.HandleDispatch(protocol.AttemptDispatchFrame{
			AttemptID: "att_persist_resume", TaskID: "tsk_presume", ProjectID: protocol.ScratchProjectID,
			WBSessionID: "ses_presume", WorktreePath: workDir,
			ProviderSessionID: "sid_existing_99", ExpectedSessionCWD: workDir,
			LeaseToken: "tok_pr", Adapter: protocol.AdapterAgy, Prompt: "hi",
		})
		if err := r.WaitAttemptDone(ctx, "att_persist_resume"); err != nil {
			t.Fatal(err)
		}
		r.mu.Lock()
		st2 := r.attempts["att_persist_resume"].state
		leakedTokens2 := len(r.delegateTokens)
		r.mu.Unlock()
		if st2 != protocol.AttemptFailed {
			t.Fatalf("expected AttemptFailed on persistent broken resume, got %q", st2)
		}
		if leakedTokens2 != 0 {
			t.Fatalf("expected 0 leaked delegate tokens after failed ResumeSession retry, got %d", leakedTokens2)
		}
		rawLog2, _ := os.ReadFile(logFile)
		if got := strings.Count(string(rawLog2), "broken|initialize|"); got != 1 {
			t.Fatalf("expected strictly 1 driver rebuild during persistent resume failure, got %d; log:\n%s", got, string(rawLog2))
		}
		if got := strings.Count(string(rawLog2), "broken|session/resume|"); got != 2 {
			t.Fatalf("expected strictly 2 session/resume calls (initial + 1 retry), got %d; log:\n%s", got, string(rawLog2))
		}
		if got := strings.Count(string(rawLog2), "broken|session/load|"); got != 1 {
			t.Fatalf("expected 1 session/load call on rebuilt driver, got %d; log:\n%s", got, string(rawLog2))
		}
		if strings.Contains(string(rawLog2), "broken|session/new|") {
			t.Fatalf("expected 0 session/new fallback calls after persistent stale-binary resume failure, log:\n%s", string(rawLog2))
		}
	})

	t.Run("YoloAndScoped_RaceWindowRetryPreservesModeAndEnv", func(t *testing.T) {
		t.Parallel()
		tmp := t.TempDir()
		binPath := filepath.Join(tmp, "agy")
		logFile := filepath.Join(tmp, "yolo_scoped_retry.log")
		if err := os.WriteFile(binPath, []byte(buildFakeACPScript(t, fakeACPScriptOpts{
			Tag:       "fresh",
			LogFile:   logFile,
			EnvLogVar: "ORBIT_TEST_SCOPE",
		})), 0o755); err != nil {
			t.Fatal(err)
		}
		mgr := newIsolatedAgyAgentManager(tmp, binPath)
		sig, _ := mgr.DriverSignatureFor(protocol.AdapterAgy)
		r, err := New(ctx, Config{
			MachineID: "hub-node", DataDir: t.TempDir(), SocketPath: "none", AgentManager: mgr,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := r.Start(ctx); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = r.Close(context.Background()) }()
		_ = os.Truncate(logFile, 0)

		// 1. agyYoloDriver race-window retry preserves YOLO (--dangerously-skip-permissions).
		staleYolo := &hookableStubDriver{
			stubAdapterDriver: &stubAdapterDriver{},
			skip:              true,
			onNewSession: func(_ context.Context, _, _ string) (acp.NewSessionResponse, error) {
				return acp.NewSessionResponse{}, staleErr
			},
		}
		_ = staleYolo.Start(ctx, r.handleSessionUpdate, r.handlePermissionRequest)
		r.driverMu.Lock()
		r.agyYoloDriver = staleYolo
		r.agyYoloStarted = true
		r.driverBins[protocol.AdapterAgy] = sig
		r.driverMu.Unlock()

		r.HandleDispatch(protocol.AttemptDispatchFrame{
			AttemptID: "att_yolo_retry", TaskID: "tsk_yolo_r", ProjectID: protocol.ScratchProjectID,
			WBSessionID: "ses_yolo_r", LeaseToken: "tok_yr", Adapter: protocol.AdapterAgy,
			Prompt: "yolo retry", DesiredConfig: map[string]string{"mode": "yolo"}, ExplicitFullPermission: true,
		})
		if err := r.WaitAttemptDone(ctx, "att_yolo_retry"); err != nil {
			t.Fatalf("YOLO race-window retry failed: %v", err)
		}
		r.mu.Lock()
		attY := r.attempts["att_yolo_retry"]
		r.mu.Unlock()
		attY.mu.Lock()
		stY, modeY := attY.state, attY.appliedMode
		attY.mu.Unlock()
		if stY != protocol.AttemptSucceeded || modeY != "yolo" {
			t.Fatalf("expected YOLO retry AttemptSucceeded+yolo, got state=%q mode=%q", stY, modeY)
		}
		staleYolo.mu.Lock()
		yoloClosed := staleYolo.closeCount
		staleYolo.mu.Unlock()
		if yoloClosed == 0 {
			t.Fatal("expected stale YOLO driver to be closed after retry")
		}

		// 2. Project-scoped driver race-window retry preserves ProjectEnv and updates slot.driverSig.
		failScopedScript := buildFakeACPScript(t, fakeACPScriptOpts{
			Tag:        "stale-scoped",
			LogFile:    logFile,
			EnvLogVar:  "ORBIT_TEST_SCOPE",
			FailResume: "starting worker: fork/exec /tmp/agy.scoped.old: no such file or directory",
		})
		atomicReplaceExecutable(t, binPath, failScopedScript, nil)
		workDir := t.TempDir()
		scopedEnv := map[string]string{"ORBIT_TEST_SCOPE": "beta"}
		slot := r.getOrCreateSessionSlot("ses_scoped_retry")
		staleScoped := &hookableStubDriver{
			stubAdapterDriver: &stubAdapterDriver{},
			onResume: func(_ context.Context, _ acp.SessionId, _ string) (acp.ResumeSessionResponse, error) {
				// Simulate atomic replacement in the exact race window!
				atomicReplaceExecutable(t, binPath, buildFakeACPScript(t, fakeACPScriptOpts{
					Tag:       "fresh-scoped",
					LogFile:   logFile,
					EnvLogVar: "ORBIT_TEST_SCOPE",
				}), nil)
				return acp.ResumeSessionResponse{}, staleErr
			},
		}
		_ = staleScoped.Start(ctx, r.handleSessionUpdate, r.handlePermissionRequest)
		curSig, _ := mgr.DriverSignatureFor(protocol.AdapterAgy)
		slot.mu.Lock()
		slot.adapter = protocol.AdapterAgy
		slot.driver = staleScoped
		slot.scopedDriver = true
		slot.driverSig = curSig
		slot.projectEnvHash = hashProjectEnv(scopedEnv)
		slot.providerSessionID = "sid_scoped_existing"
		slot.cwd = workDir
		slot.runtimeState = protocol.SessionIdleClosed
		slot.mu.Unlock()

		r.HandleDispatch(protocol.AttemptDispatchFrame{
			AttemptID: "att_scoped_retry", TaskID: "tsk_scoped_r", ProjectID: protocol.ScratchProjectID,
			WBSessionID: "ses_scoped_retry", WorktreePath: workDir,
			ProviderSessionID: "sid_scoped_existing", ExpectedSessionCWD: workDir,
			LeaseToken: "tok_sr", Adapter: protocol.AdapterAgy, ProjectEnv: scopedEnv, Prompt: "scoped retry",
		})
		if err := r.WaitAttemptDone(ctx, "att_scoped_retry"); err != nil {
			t.Fatalf("scoped race-window retry failed: %v", err)
		}
		staleScoped.mu.Lock()
		scopedClosed := staleScoped.closeCount
		staleScoped.mu.Unlock()
		if scopedClosed == 0 {
			t.Fatal("expected stale scoped driver to be closed during race-window retry")
		}
		newSig, _ := mgr.DriverSignatureFor(protocol.AdapterAgy)
		slot.mu.Lock()
		gotScopedSig := slot.driverSig
		gotScopedSID := slot.providerSessionID
		slot.mu.Unlock()
		if gotScopedSig != newSig || gotScopedSID != "sid_scoped_existing" {
			t.Fatalf("expected updated slot.driverSig and resumed sid, got sigMatch=%v sid=%q", gotScopedSig == newSig, gotScopedSID)
		}

		logBytes, err := os.ReadFile(logFile)
		if err != nil {
			t.Fatal(err)
		}
		logText := string(logBytes)
		if !strings.Contains(logText, "fresh|session/new|acp --stdio --process-per-session --dangerously-skip-permissions|") {
			t.Fatalf("expected rebuilt YOLO driver to pass --dangerously-skip-permissions, log:\n%s", logText)
		}
		if !strings.Contains(logText, "fresh-scoped|session/resume|acp --stdio --process-per-session|beta") {
			t.Fatalf("expected rebuilt scoped driver to resume with ORBIT_TEST_SCOPE=beta, log:\n%s", logText)
		}
	})
}
