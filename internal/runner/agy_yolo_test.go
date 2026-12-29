package runner

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	acp "github.com/coder/acp-go-sdk"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

type agyYoloStubDriver struct {
	*stubAdapterDriver
	skip           bool
	closedSessions int
	closedDriver   int
}

func (d *agyYoloStubDriver) skipsPermissions() bool { return d.skip }
func (d *agyYoloStubDriver) CloseSession(ctx context.Context, sid acp.SessionId) error {
	d.closedSessions++
	return d.stubAdapterDriver.CloseSession(ctx, sid)
}
func (d *agyYoloStubDriver) Close(ctx context.Context) error {
	d.closedDriver++
	return d.stubAdapterDriver.Close(ctx)
}

func TestAgyYoloProbeSynthesis(t *testing.T) {
	t.Parallel()
	base := []protocol.AgentModeOption{{ID: "default", Name: "Default"}}
	got := modesForAdapter(protocol.AdapterAgy, base)
	if len(got) != 2 || got[1].ID != "yolo" || got[1].Name != "YOLO" || got[1].Description == "" {
		t.Fatalf("agy modes: %+v", got)
	}
	if len(base) != 1 || len(modesForAdapter(protocol.AdapterAgy, got)) != 2 {
		t.Fatal("probe synthesis mutated input or duplicated YOLO")
	}
	if len(modesForAdapter(protocol.AdapterClaude, base)) != 1 {
		t.Fatal("non-agy probe received YOLO")
	}
	// Do NOT synthesize a lone yolo when agy returns no modes or lacks a default mode.
	if empty := modesForAdapter(protocol.AdapterAgy, nil); len(empty) != 0 {
		t.Fatalf("expected empty modes when agy returns none, got %+v", empty)
	}
	noDefault := []protocol.AgentModeOption{{ID: "plan", Name: "Plan"}}
	if gotNoDef := modesForAdapter(protocol.AdapterAgy, noDefault); len(gotNoDef) != 1 || gotNoDef[0].ID != "plan" {
		t.Fatalf("expected no lone yolo when agy lacks default mode, got %+v", gotNoDef)
	}
}

func TestAgyYoloDriverIsolationAndModeProjection(t *testing.T) {
	t.Parallel()
	standard := NewAdapterDriver(protocol.AdapterAgy, AgyDriverConfig{Args: []string{"acp", "--stdio", "--process-per-session"}})
	yolo := standard.yoloCopy()
	if standard.skipsPermissions() || !yolo.skipsPermissions() || slices.Contains(standard.cfg.Args, agySkipPermissionsArg) || !slices.Contains(yolo.cfg.Args, agySkipPermissionsArg) {
		t.Fatalf("driver args leaked: standard=%v yolo=%v", standard.cfg.Args, yolo.cfg.Args)
	}
	for _, tc := range []struct {
		driver                   AcpAdapterDriver
		desired, sent, presented string
	}{
		{standard, "default", "default", "default"},
		{yolo, "yolo", "default", "yolo"},
		{standard, "default", "default", "default"},
	} {
		if got := agyModeForAgent(tc.driver, "mode", tc.desired); got != tc.sent {
			t.Fatalf("sent %q, want %q", got, tc.sent)
		}
		if got := agyPresentedMode(tc.driver, tc.desired, "default"); got != tc.presented {
			t.Fatalf("presented %q, want %q", got, tc.presented)
		}
	}
	// A full configOptions snapshot from model or effort updates reports agy's raw default.
	for _, key := range []string{"model", "thought_level"} {
		if agyModeForAgent(yolo, key, "high") != "high" || agyPresentedMode(yolo, "yolo", "default") != "yolo" || agyPresentedMode(yolo, "yolo", "") != "yolo" {
			t.Fatalf("%s update clobbered YOLO", key)
		}
	}
}

func TestAgyYoloSwitchesDriversAcrossTurns(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	catMode := acp.SessionConfigOptionCategoryMode
	catEffort := acp.SessionConfigOptionCategoryThoughtLevel
	newStub := func(skip bool) *agyYoloStubDriver {
		return &agyYoloStubDriver{stubAdapterDriver: &stubAdapterDriver{sessionOpts: []acp.SessionConfigOption{
			makeSelectOpt("mode", catMode, "default", "default", "auto"),
			makeSelectOpt("model", acp.SessionConfigOptionCategoryModel, "model-a", "model-a", "model-b"),
			makeSelectOpt("thought_level", catEffort, "medium", "medium", "high"),
		}}, skip: skip}
	}
	standard, yolo := newStub(false), newStub(true)
	r, err := New(ctx, Config{MachineID: "hub-node", DataDir: t.TempDir(), SocketPath: "none", Drivers: map[protocol.Adapter]AcpAdapterDriver{protocol.AdapterAgy: standard}})
	if err != nil {
		t.Fatal(err)
	}
	r.agyYoloDriver = yolo
	if err := r.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close(context.Background()) }()
	turns := []struct {
		id, mode string
		cfg      map[string]string
		full     bool
	}{
		{"normal", "default", map[string]string{"mode": "default"}, false},
		{"on", "yolo", map[string]string{"mode": "yolo"}, true},
		{"model", "yolo", map[string]string{"mode": "yolo", "model": "model-b"}, true},
		{"effort", "yolo", map[string]string{"mode": "yolo", "thought_level": "high"}, true},
		{"off", "default", map[string]string{"mode": "default"}, false},
	}
	for _, turn := range turns {
		id := "att_" + turn.id
		r.HandleDispatch(protocol.AttemptDispatchFrame{AttemptID: id, TaskID: "tsk_agy_switch", ProjectID: protocol.ScratchProjectID, WBSessionID: "ses_agy_switch", LeaseToken: "tok_" + turn.id, Adapter: protocol.AdapterAgy, Prompt: turn.id, DesiredConfig: turn.cfg, ExplicitFullPermission: turn.full})
		if err := r.WaitAttemptDone(ctx, id); err != nil {
			t.Fatalf("%s: %v", turn.id, err)
		}
		r.mu.Lock()
		att := r.attempts[id]
		r.mu.Unlock()
		att.mu.Lock()
		got := att.appliedMode
		att.mu.Unlock()
		if got != turn.mode {
			t.Fatalf("%s mode=%q, want %q", turn.id, got, turn.mode)
		}
	}
	if len(standard.prompts) != 2 || len(yolo.prompts) != 3 || standard.closedSessions == 0 || yolo.closedSessions == 0 {
		t.Fatalf("driver switch: standard prompts=%v closes=%d, yolo prompts=%v closes=%d", standard.prompts, standard.closedSessions, yolo.prompts, yolo.closedSessions)
	}
	for _, call := range yolo.setConfigCalls {
		if call.id == "mode" && call.val != "default" {
			t.Fatalf("sent agy native mode %q", call.val)
		}
	}
}

func TestAgyYoloNormalizedModeAndRetiredDriverCleanup(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	catMode := acp.SessionConfigOptionCategoryMode
	newStub := func(skip bool) *agyYoloStubDriver {
		return &agyYoloStubDriver{stubAdapterDriver: &stubAdapterDriver{sessionOpts: []acp.SessionConfigOption{
			makeSelectOpt("mode", catMode, "default", "default", "auto"),
		}}, skip: skip}
	}
	standard1, yolo1 := newStub(false), newStub(true)
	r, err := New(ctx, Config{
		MachineID: "hub-node", DataDir: t.TempDir(), SocketPath: "none",
		Drivers: map[protocol.Adapter]AcpAdapterDriver{protocol.AdapterAgy: standard1},
	})
	if err != nil {
		t.Fatal(err)
	}
	r.agyYoloDriver = yolo1
	if err := r.Start(ctx); err != nil {
		t.Fatal(err)
	}

	// Turn 1: standard agy session; Turn 2: YOLO session with unnormalized " YOLO " mode.
	r.HandleDispatch(protocol.AttemptDispatchFrame{
		AttemptID: "att_std_1", TaskID: "tsk_std", ProjectID: protocol.ScratchProjectID,
		WBSessionID: "ses_std", LeaseToken: "tok_std_1", Adapter: protocol.AdapterAgy,
		Prompt: "normal", DesiredConfig: map[string]string{"mode": "default"},
	})
	if err := r.WaitAttemptDone(ctx, "att_std_1"); err != nil {
		t.Fatal(err)
	}
	r.HandleDispatch(protocol.AttemptDispatchFrame{
		AttemptID: "att_yolo_1", TaskID: "tsk_yolo", ProjectID: protocol.ScratchProjectID,
		WBSessionID: "ses_yolo", LeaseToken: "tok_yolo_1", Adapter: protocol.AdapterAgy,
		Prompt: "yolo", DesiredConfig: map[string]string{"mode": " YOLO "}, ExplicitFullPermission: true,
	})
	if err := r.WaitAttemptDone(ctx, "att_yolo_1"); err != nil {
		t.Fatal(err)
	}
	r.mu.Lock()
	attYolo := r.attempts["att_yolo_1"]
	r.mu.Unlock()
	attYolo.mu.Lock()
	applied := attYolo.appliedMode
	attYolo.mu.Unlock()
	if applied != "yolo" {
		t.Fatalf("expected normalized appliedMode=\"yolo\", got %q", applied)
	}

	// Simulate config-rev reload retiring BOTH standard1 and yolo1 while their sessions are idle.
	standard2, yolo2 := newStub(false), newStub(true)
	r.driverMu.Lock()
	r.retireAgyYoloLocked()
	r.retiredDrivers = append(r.retiredDrivers, standard1)
	r.drivers[protocol.AdapterAgy] = standard2
	delete(r.driverStarted, protocol.AdapterAgy)
	r.agyYoloDriver = yolo2
	r.driverMu.Unlock()

	r.sweepRetiredDrivers()

	if standard1.closedSessions == 0 || standard1.closedDriver == 0 {
		t.Fatalf("expected retired standard driver session+driver closed, got sessions=%d driver=%d", standard1.closedSessions, standard1.closedDriver)
	}
	if yolo1.closedSessions == 0 || yolo1.closedDriver == 0 {
		t.Fatalf("expected retired YOLO driver session+driver closed, got sessions=%d driver=%d", yolo1.closedSessions, yolo1.closedDriver)
	}

	// Run turns on the replacement drivers, then verify Runner.Close closes BOTH standard2 and yolo2.
	r.HandleDispatch(protocol.AttemptDispatchFrame{
		AttemptID: "att_std_2", TaskID: "tsk_std", ProjectID: protocol.ScratchProjectID,
		WBSessionID: "ses_std", LeaseToken: "tok_std_2", Adapter: protocol.AdapterAgy,
		Prompt: "normal 2", DesiredConfig: map[string]string{"mode": "default"},
	})
	if err := r.WaitAttemptDone(ctx, "att_std_2"); err != nil {
		t.Fatal(err)
	}
	r.HandleDispatch(protocol.AttemptDispatchFrame{
		AttemptID: "att_yolo_2", TaskID: "tsk_yolo", ProjectID: protocol.ScratchProjectID,
		WBSessionID: "ses_yolo", LeaseToken: "tok_yolo_2", Adapter: protocol.AdapterAgy,
		Prompt: "yolo 2", DesiredConfig: map[string]string{"mode": "yolo"}, ExplicitFullPermission: true,
	})
	if err := r.WaitAttemptDone(ctx, "att_yolo_2"); err != nil {
		t.Fatal(err)
	}

	// Verify CloseSessionSafely closes the YOLO session on yolo2 (not standard2).
	if closed, err := r.CloseSessionSafely(ctx, "ses_yolo"); err != nil || !closed {
		t.Fatalf("CloseSessionSafely(ses_yolo) failed: closed=%v err=%v", closed, err)
	}
	if yolo2.closedSessions == 0 {
		t.Fatal("expected CloseSessionSafely to call CloseSession on yolo2")
	}

	if err := r.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if standard2.closedDriver == 0 || yolo2.closedDriver == 0 {
		t.Fatalf("expected shutdown to close both standard2 (%d) and yolo2 (%d)", standard2.closedDriver, yolo2.closedDriver)
	}
}

func TestAgyYoloRetiredDriverClosesAfterInFlightAttemptCompletes(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	catMode := acp.SessionConfigOptionCategoryMode
	newStub := func(skip bool) *agyYoloStubDriver {
		return &agyYoloStubDriver{stubAdapterDriver: &stubAdapterDriver{sessionOpts: []acp.SessionConfigOption{
			makeSelectOpt("mode", catMode, "default", "default", "auto"),
		}}, skip: skip}
	}
	standard1, yolo1 := newStub(false), newStub(true)
	startedCh := make(chan struct{})
	releaseCh := make(chan struct{})
	yolo1.onPrompt = func(_ context.Context, _ acp.SessionId, _, _ string) (acp.PromptResponse, error) {
		close(startedCh)
		<-releaseCh
		return acp.PromptResponse{StopReason: acp.StopReasonEndTurn}, nil
	}
	r, err := New(ctx, Config{
		MachineID: "hub-node", DataDir: t.TempDir(), SocketPath: "none",
		Drivers: map[protocol.Adapter]AcpAdapterDriver{protocol.AdapterAgy: standard1},
	})
	if err != nil {
		t.Fatal(err)
	}
	r.agyYoloDriver = yolo1
	if err := r.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close(context.Background()) }()

	r.HandleDispatch(protocol.AttemptDispatchFrame{
		AttemptID: "att_inflight_yolo", TaskID: "tsk_inflight", ProjectID: protocol.ScratchProjectID,
		WBSessionID: "ses_inflight", LeaseToken: "tok_inflight", Adapter: protocol.AdapterAgy,
		Prompt: "hold", DesiredConfig: map[string]string{"mode": "yolo"}, ExplicitFullPermission: true,
	})
	<-startedCh

	// Retire yolo1 while the attempt is in flight -> must NOT close yolo1 yet.
	r.driverMu.Lock()
	r.retireAgyYoloLocked()
	r.agyYoloDriver = newStub(true)
	r.driverMu.Unlock()
	r.sweepRetiredDrivers()

	if yolo1.closedDriver != 0 || yolo1.closedSessions != 0 {
		t.Fatalf("retired yolo1 closed prematurely while in-flight: sessions=%d driver=%d", yolo1.closedSessions, yolo1.closedDriver)
	}

	// Finish attempt -> completeInMemoryFinalize must close session & retired yolo1 driver cleanly.
	close(releaseCh)
	if err := r.WaitAttemptDone(ctx, "att_inflight_yolo"); err != nil {
		t.Fatal(err)
	}
	if yolo1.closedSessions == 0 || yolo1.closedDriver == 0 {
		t.Fatalf("retired yolo1 leaked after attempt finished: sessions=%d driver=%d", yolo1.closedSessions, yolo1.closedDriver)
	}
}

func TestSweepRetiredDriversDoesNotCloseSessionBeforeSwarmMonitoringOrFinalize(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	catMode := acp.SessionConfigOptionCategoryMode
	newStub := func(skip bool) *agyYoloStubDriver {
		return &agyYoloStubDriver{stubAdapterDriver: &stubAdapterDriver{sessionOpts: []acp.SessionConfigOption{
			makeSelectOpt("mode", catMode, "default", "default", "auto"),
		}}, skip: skip}
	}
	standard1, yolo1 := newStub(false), newStub(true)
	r, err := New(ctx, Config{
		MachineID: "hub-node", DataDir: t.TempDir(), SocketPath: "none",
		Drivers: map[protocol.Adapter]AcpAdapterDriver{protocol.AdapterAgy: standard1},
	})
	if err != nil {
		t.Fatal(err)
	}
	r.agyYoloDriver = yolo1
	if err := r.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close(context.Background()) }()

	// Construct the exact post-prompt window: inFlightPrompt has cleared, state is still AttemptRunning
	// (before entering AttemptSwarmMonitoring), owner attempt is not yet finalized, and yolo1 was retired.
	sid := acp.SessionId("sid_pre_swarm")
	slot := r.getOrCreateSessionSlot("ses_pre_swarm")
	slot.mu.Lock()
	slot.adapter = protocol.AdapterAgy
	slot.driver = yolo1
	slot.providerSessionID = sid
	slot.runtimeState = protocol.SessionLive
	slot.inFlightPrompt = false
	slot.mu.Unlock()

	att := &attemptContext{
		dispatch: protocol.AttemptDispatchFrame{
			AttemptID:   "att_pre_swarm",
			TaskID:      "tsk_pre_swarm",
			WBSessionID: "ses_pre_swarm",
			Adapter:     protocol.AdapterAgy,
		},
		slot:              slot,
		driver:            yolo1,
		state:             protocol.AttemptRunning,
		providerSessionID: sid,
		promptReturned:    true,
		finalized:         false,
		pendingApprovals:  map[string]*pendingApprovalHandle{},
		doneCh:            make(chan struct{}),
	}

	r.mu.Lock()
	r.attempts[att.dispatch.AttemptID] = att
	r.sessionOwner[sid] = att.dispatch.AttemptID
	r.mu.Unlock()

	r.driverMu.Lock()
	r.agyYoloStarted = true
	r.retireAgyYoloLocked()
	r.agyYoloDriver = newStub(true)
	r.driverMu.Unlock()

	// Both sweepRetiredDrivers AND direct CloseSessionSafely must keep the session open while owner attempt is active.
	r.sweepRetiredDrivers()
	if closed, err := r.CloseSessionSafely(ctx, "ses_pre_swarm"); err != nil || closed {
		t.Fatalf("CloseSessionSafely closed session prematurely during post-prompt window: closed=%v err=%v", closed, err)
	}
	if yolo1.closedSessions != 0 || yolo1.closedDriver != 0 {
		t.Fatalf("retired yolo1 closed during post-prompt window before swarm_monitoring: sessions=%d driver=%d", yolo1.closedSessions, yolo1.closedDriver)
	}

	// Once the attempt completes finalization, completeInMemoryFinalize must close both the session and retired driver.
	r.completeInMemoryFinalize(att, protocol.AttemptSucceeded)
	if yolo1.closedSessions == 0 || yolo1.closedDriver == 0 {
		t.Fatalf("retired yolo1 did not close after completeInMemoryFinalize: sessions=%d driver=%d", yolo1.closedSessions, yolo1.closedDriver)
	}
}

func TestRunnerForceNewProviderSessionRespectsWorkerCap(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	catMode := acp.SessionConfigOptionCategoryMode

	var promptSessions []acp.SessionId
	drv := &agyYoloStubDriver{
		stubAdapterDriver: &stubAdapterDriver{
			sessionOpts: []acp.SessionConfigOption{
				makeSelectOpt("mode", catMode, "default", "default", "auto"),
			},
			onPrompt: func(_ context.Context, sid acp.SessionId, _, _ string) (acp.PromptResponse, error) {
				promptSessions = append(promptSessions, sid)
				return acp.PromptResponse{StopReason: acp.StopReasonEndTurn}, nil
			},
		},
		skip: false,
	}

	// Enforce MaxLiveWorkers=1 to prove ForceNewProviderSession closes the existing slot BEFORE
	// reserving a worker slot and never deadlocks.
	r, err := New(ctx, Config{
		MachineID:      "hub-node",
		DataDir:        t.TempDir(),
		SocketPath:     "none",
		MaxLiveWorkers: 1,
		Drivers:        map[protocol.Adapter]AcpAdapterDriver{protocol.AdapterAgy: drv},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close(context.Background()) }()

	r.HandleDispatch(protocol.AttemptDispatchFrame{
		AttemptID:     "att_force_1",
		TaskID:        "tsk_force_1",
		ProjectID:     protocol.ScratchProjectID,
		WBSessionID:   "ses_force_1",
		LeaseToken:    "tok_1",
		Adapter:       protocol.AdapterAgy,
		Prompt:        "first turn",
		DesiredConfig: map[string]string{"mode": "default"},
	})
	if err := r.WaitAttemptDone(ctx, "att_force_1"); err != nil {
		t.Fatalf("turn 1: %v", err)
	}
	if len(promptSessions) != 1 || drv.newSessions != 1 {
		t.Fatalf("expected 1 session after turn 1, got prompts=%v newSessions=%d", promptSessions, drv.newSessions)
	}
	firstSID := promptSessions[0]
	slotCWD := r.getOrCreateSessionSlot("ses_force_1").cwd

	// Turn 2: ForceNewProviderSession=true even if stale ProviderSessionID is passed ->
	// must close old session and open a fresh NewSession without deadlocking MaxLiveWorkers=1!
	r.HandleDispatch(protocol.AttemptDispatchFrame{
		AttemptID:               "att_force_2",
		TaskID:                  "tsk_force_1",
		ProjectID:               protocol.ScratchProjectID,
		WBSessionID:             "ses_force_1",
		ProviderSessionID:       string(firstSID),
		WorktreePath:            slotCWD,
		ForceNewProviderSession: true,
		LeaseToken:              "tok_2",
		Adapter:                 protocol.AdapterAgy,
		Prompt:                  "second turn fresh session",
		DesiredConfig:           map[string]string{"mode": "default"},
	})
	if err := r.WaitAttemptDone(ctx, "att_force_2"); err != nil {
		t.Fatalf("turn 2: %v", err)
	}
	if len(promptSessions) != 2 || promptSessions[1] == firstSID {
		t.Fatalf("ForceNewProviderSession must open a new ACP session distinct from %q, got %v", firstSID, promptSessions)
	}
	if drv.newSessions != 2 || drv.closedSessions == 0 {
		t.Fatalf("expected 2 NewSession calls and >=1 CloseSession call, got new=%d closed=%d", drv.newSessions, drv.closedSessions)
	}
}

type failingLoadStubDriver struct {
	*agyYoloStubDriver
	resumeCalls int
	loadCalls   int
}

func (f *failingLoadStubDriver) SupportsResume() bool { return true }
func (f *failingLoadStubDriver) SupportsLoad() bool   { return true }

func (f *failingLoadStubDriver) ResumeSession(_ context.Context, _ acp.SessionId, _ string) (acp.ResumeSessionResponse, error) {
	f.resumeCalls++
	return acp.ResumeSessionResponse{}, errors.New("provider session resume expired")
}

func (f *failingLoadStubDriver) LoadSession(_ context.Context, _ acp.SessionId, _ string) (acp.LoadSessionResponse, error) {
	f.loadCalls++
	return acp.LoadSessionResponse{}, errors.New("provider session evicted")
}

// When LoadSession fails and Runner falls back to NewSession, it MUST send
// FallbackFreshPrompt (the bundled fresh Working View opening) instead of the bare incremental prompt.
func TestRunnerLoadSessionFallbackUsesFallbackFreshPrompt(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	catMode := acp.SessionConfigOptionCategoryMode

	var gotPrompts []string
	base := &agyYoloStubDriver{
		stubAdapterDriver: &stubAdapterDriver{
			sessionOpts: []acp.SessionConfigOption{
				makeSelectOpt("mode", catMode, "default", "default", "auto"),
			},
			onPrompt: func(_ context.Context, _ acp.SessionId, _, prompt string) (acp.PromptResponse, error) {
				gotPrompts = append(gotPrompts, prompt)
				return acp.PromptResponse{StopReason: acp.StopReasonEndTurn}, nil
			},
		},
	}
	drv := &failingLoadStubDriver{agyYoloStubDriver: base}

	r, err := New(ctx, Config{
		MachineID:      "hub-node",
		DataDir:        t.TempDir(),
		SocketPath:     "none",
		MaxLiveWorkers: 2,
		Drivers:        map[protocol.Adapter]AcpAdapterDriver{protocol.AdapterAgy: drv},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close(context.Background()) }()

	workDir := t.TempDir()
	fallbackPrompt := "<session_recovery_opening task_id=\"tsk_fb\" reason=\"resume_fallback\" view=\"working_view_v1\">\n## 2. Confirmed Active Boundaries & Overrides\n- [restrict · nav] Keep sidebar\n</session_recovery_opening>\n\ncontinue"
	r.HandleDispatch(protocol.AttemptDispatchFrame{
		AttemptID:           "att_fb_load",
		TaskID:              "tsk_fb",
		ProjectID:           "demo-folder",
		WBSessionID:         "ses_fb_load",
		ProviderSessionID:   "prov_evicted_1",
		ExpectedSessionCWD:  workDir,
		IsPlainFolder:       true,
		Isolation:           protocol.IsolationInPlace,
		WorktreePath:        workDir,
		LeaseToken:          "tok_fb_1",
		Adapter:             protocol.AdapterAgy,
		Prompt:              "continue",
		FallbackFreshPrompt: fallbackPrompt,
		DesiredConfig:       map[string]string{"mode": "default"},
	})
	if err := r.WaitAttemptDone(ctx, "att_fb_load"); err != nil {
		t.Fatalf("WaitAttemptDone: %v", err)
	}
	if drv.loadCalls != 1 {
		t.Fatalf("expected 1 LoadSession attempt before fallback, got %d", drv.loadCalls)
	}
	if drv.newSessions != 1 {
		t.Fatalf("expected 1 fallback NewSession, got %d", drv.newSessions)
	}
	if len(gotPrompts) != 1 || !strings.Contains(gotPrompts[0], "<session_recovery_opening") || !strings.Contains(gotPrompts[0], "Keep sidebar") {
		t.Fatalf("expected LoadSession -> NewSession fallback to send FallbackFreshPrompt, got %+v", gotPrompts)
	}
}

func TestRunnerTemporaryMediumThoughtLevelClampAndFallback(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	catMode := acp.SessionConfigOptionCategoryMode
	catEffort := acp.SessionConfigOptionCategoryThoughtLevel

	// Case 1: Non-AGY adapter advertises [low, medium, high] with current=high -> clamps to medium and restores high.
	drvMed := &agyYoloStubDriver{
		stubAdapterDriver: &stubAdapterDriver{
			sessionOpts: []acp.SessionConfigOption{
				makeSelectOpt("thought_level", catEffort, "high", "low", "medium", "high"),
			},
		},
	}
	r1, err := New(ctx, Config{
		MachineID:  "hub-node",
		DataDir:    t.TempDir(),
		SocketPath: "none",
		Drivers:    map[protocol.Adapter]AcpAdapterDriver{protocol.AdapterCodex: drvMed},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := r1.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r1.Close(context.Background()) }()

	desired := map[string]string{"thought_level": "high"}
	r1.HandleDispatch(protocol.AttemptDispatchFrame{
		AttemptID:             "att_voice_med",
		TaskID:                "tsk_voice_med",
		ProjectID:             protocol.ScratchProjectID,
		WBSessionID:           "ses_voice_med",
		LeaseToken:            "tok_med",
		Adapter:               protocol.AdapterCodex,
		Prompt:                "voice turn",
		DesiredConfig:         desired,
		TemporaryThoughtLevel: "medium",
	})
	if err := r1.WaitAttemptDone(ctx, "att_voice_med"); err != nil {
		t.Fatalf("medium voice turn: %v", err)
	}
	if desired["thought_level"] != "high" {
		t.Fatalf("DesiredConfig mutated: %+v", desired)
	}
	sawMed, sawRestore := false, false
	for _, c := range drvMed.setConfigCalls {
		if c.id == "thought_level" && c.val == "medium" {
			sawMed = true
		} else if sawMed && c.id == "thought_level" && c.val == "high" {
			sawRestore = true
		}
	}
	if !sawMed || !sawRestore {
		t.Fatalf("expected medium -> restore high sequence, got %+v", drvMed.setConfigCalls)
	}

	// Case 2: Adapter advertises [low, high] (no medium) with current=low & empty DesiredConfig -> NEVER raises low!
	drvLow := &agyYoloStubDriver{
		stubAdapterDriver: &stubAdapterDriver{
			sessionOpts: []acp.SessionConfigOption{
				makeSelectOpt("thought_level", catEffort, "low", "low", "high"),
			},
		},
	}
	r2, err := New(ctx, Config{
		MachineID:  "hub-node",
		DataDir:    t.TempDir(),
		SocketPath: "none",
		Drivers:    map[protocol.Adapter]AcpAdapterDriver{protocol.AdapterCodex: drvLow},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := r2.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r2.Close(context.Background()) }()

	r2.HandleDispatch(protocol.AttemptDispatchFrame{
		AttemptID:             "att_voice_low_stay",
		TaskID:                "tsk_voice_low_stay",
		ProjectID:             protocol.ScratchProjectID,
		WBSessionID:           "ses_voice_low_stay",
		LeaseToken:            "tok_low",
		Adapter:               protocol.AdapterCodex,
		Prompt:                "voice turn on low default",
		TemporaryThoughtLevel: "medium",
	})
	if err := r2.WaitAttemptDone(ctx, "att_voice_low_stay"); err != nil {
		t.Fatalf("low default voice turn: %v", err)
	}
	if len(drvLow.setConfigCalls) != 0 {
		t.Fatalf("expected zero SetConfigOption calls when session is already low, got %+v", drvLow.setConfigCalls)
	}

	// Case 3: Adapter advertises ONLY higher levels [xhigh, max] with current=xhigh and TemporaryThoughtLevel="medium" ->
	// must NOT fall back to allowed[0] or raise effort; leaves current value untouched.
	drvHighOnly := &agyYoloStubDriver{
		stubAdapterDriver: &stubAdapterDriver{
			sessionOpts: []acp.SessionConfigOption{
				makeSelectOpt("thought_level", catEffort, "xhigh", "xhigh", "max"),
			},
		},
	}
	r3, err := New(ctx, Config{
		MachineID:  "hub-node",
		DataDir:    t.TempDir(),
		SocketPath: "none",
		Drivers:    map[protocol.Adapter]AcpAdapterDriver{protocol.AdapterCodex: drvHighOnly},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := r3.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r3.Close(context.Background()) }()

	r3.HandleDispatch(protocol.AttemptDispatchFrame{
		AttemptID:             "att_voice_high_only",
		TaskID:                "tsk_voice_high_only",
		ProjectID:             protocol.ScratchProjectID,
		WBSessionID:           "ses_voice_high_only",
		LeaseToken:            "tok_high_only",
		Adapter:               protocol.AdapterCodex,
		Prompt:                "voice turn on high-only adapter",
		TemporaryThoughtLevel: "medium",
	})
	if err := r3.WaitAttemptDone(ctx, "att_voice_high_only"); err != nil {
		t.Fatalf("high-only voice turn: %v", err)
	}
	if len(drvHighOnly.setConfigCalls) != 0 {
		t.Fatalf("expected zero SetConfigOption calls when adapter has no <=medium option, got %+v", drvHighOnly.setConfigCalls)
	}

	// Case 4: Adapter advertises ONLY mode (no thought_level / effort option) -> TemporaryThoughtLevel skips cleanly.
	drvNoEffort := &agyYoloStubDriver{
		stubAdapterDriver: &stubAdapterDriver{
			sessionOpts: []acp.SessionConfigOption{
				makeSelectOpt("mode", catMode, "default", "default", "auto"),
			},
		},
	}
	r4, err := New(ctx, Config{
		MachineID:  "hub-node",
		DataDir:    t.TempDir(),
		SocketPath: "none",
		Drivers:    map[protocol.Adapter]AcpAdapterDriver{protocol.AdapterCodex: drvNoEffort},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := r4.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r4.Close(context.Background()) }()

	r4.HandleDispatch(protocol.AttemptDispatchFrame{
		AttemptID:             "att_voice_no_effort",
		TaskID:                "tsk_voice_no_effort",
		ProjectID:             protocol.ScratchProjectID,
		WBSessionID:           "ses_voice_no_effort",
		LeaseToken:            "tok_no_effort",
		Adapter:               protocol.AdapterCodex,
		Prompt:                "voice turn on adapter without effort option",
		DesiredConfig:         map[string]string{"mode": "default"},
		TemporaryThoughtLevel: "medium",
	})
	if err := r4.WaitAttemptDone(ctx, "att_voice_no_effort"); err != nil {
		t.Fatalf("no-effort adapter voice turn: %v", err)
	}
}

func TestExtractContextInjectionMeta(t *testing.T) {
	t.Parallel()

	oversizedCJK := strings.Repeat("中文边界内容校验", 3000) // > 16384 bytes
	cases := []struct {
		name        string
		prompt      string
		wantNil     bool
		wantKind    protocol.ContextInjectionKind
		wantReason  string
		wantAdapter protocol.Adapter
		wantContain string
		wantMaxByte int
	}{
		{
			name:    "plain_prompt_emits_nothing",
			prompt:  "Please explain how <cross_adapter_delta> works in Orbit.",
			wantNil: true,
		},
		{
			name:    "orbit_contract_only_emits_nothing",
			prompt:  "<orbit_contract>Rules</orbit_contract>\n\nNormal user message",
			wantNil: true,
		},
		{
			name:        "hebi8_fold_with_contract_and_owner_presence",
			prompt:      "<orbit_contract>System</orbit_contract>\n\n[Owner Presence: away]\n\n<hebi8_fold_opening>\n## 1. Current Focus\nKeep budget tight.\n</hebi8_fold_opening>\n\nHello",
			wantKind:    protocol.ContextInjectionHebi8Fold,
			wantContain: "Keep budget tight.",
		},
		{
			name:        "cross_adapter_extracts_target_adapter",
			prompt:      "<cross_adapter_delta task_id=\"tsk_1\" target_adapter=\"codex\" view=\"working_view_v1\">\n## 1. Current Focus\nHandover to codex.\n</cross_adapter_delta>\n\nContinue",
			wantKind:    protocol.ContextInjectionCrossAdapter,
			wantAdapter: protocol.AdapterCodex,
			wantContain: "Handover to codex.",
		},
		{
			name:        "session_recovery_extracts_reason",
			prompt:      "<session_recovery_opening task_id=\"tsk_2\" reason=\"resume_fallback\" view=\"working_view_v1\">\n## 1. Current Focus\nCold recover.\n</session_recovery_opening>\n\nContinue",
			wantKind:    protocol.ContextInjectionSessionRecovery,
			wantReason:  "resume_fallback",
			wantContain: "Cold recover.",
		},
		{
			name:        "utf8_safe_truncation_cap",
			prompt:      "<session_recovery_opening reason=\"resume_fallback\">\n" + oversizedCJK + "\n</session_recovery_opening>\n\nGo",
			wantKind:    protocol.ContextInjectionSessionRecovery,
			wantReason:  "resume_fallback",
			wantContain: "中文边界内容校验",
			wantMaxByte: maxContextInjectionContentBytes,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := extractContextInjectionMeta(tc.prompt)
			if tc.wantNil {
				if got != nil {
					t.Fatalf("expected nil, got %+v", got)
				}
				return
			}
			if got == nil {
				t.Fatalf("expected non-nil ContextInjectionMeta")
			}
			if got.Kind != tc.wantKind || got.Reason != tc.wantReason || got.TargetAdapter != tc.wantAdapter {
				t.Fatalf("meta mismatch: got %+v", got)
			}
			if !strings.Contains(got.Content, tc.wantContain) || strings.Contains(got.Content, "<session_recovery_opening") || strings.Contains(got.Content, "<cross_adapter_delta") || strings.Contains(got.Content, "<hebi8_fold_opening") {
				t.Fatalf("unexpected extracted content: %q", got.Content)
			}
			if got.Units <= 0 || !utf8.ValidString(got.Content) {
				t.Fatalf("invalid units=%d or non-UTF-8 content", got.Units)
			}
			if tc.wantMaxByte > 0 && len(got.Content) > tc.wantMaxByte {
				t.Fatalf("content exceeded max bytes: %d > %d", len(got.Content), tc.wantMaxByte)
			}
		})
	}
}
