package runner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	acp "github.com/coder/acp-go-sdk"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

func TestRunnerForceNewProviderSessionAndTemporaryThoughtLevel(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	catMode := acp.SessionConfigOptionCategoryMode
	catEffort := acp.SessionConfigOptionCategoryThoughtLevel

	var promptSessions []acp.SessionId
	drv := &agyYoloStubDriver{
		stubAdapterDriver: &stubAdapterDriver{
			sessionOpts: []acp.SessionConfigOption{
				makeSelectOpt("mode", catMode, "default", "default", "auto"),
				makeSelectOpt("thought_level", catEffort, "high", "low", "medium", "high"),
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

	// Turn 1: establish initial live ACP session on ses_ro_1 with thought_level=high.
	desired1 := map[string]string{"mode": "default", "thought_level": "high"}
	r.HandleDispatch(protocol.AttemptDispatchFrame{
		AttemptID:     "att_ro_1",
		TaskID:        "tsk_ro_1",
		ProjectID:     protocol.ScratchProjectID,
		WBSessionID:   "ses_ro_1",
		LeaseToken:    "tok_1",
		Adapter:       protocol.AdapterAgy,
		Prompt:        "first turn",
		DesiredConfig: desired1,
	})
	if err := r.WaitAttemptDone(ctx, "att_ro_1"); err != nil {
		t.Fatalf("turn 1: %v", err)
	}
	if len(promptSessions) != 1 || drv.newSessions != 1 {
		t.Fatalf("expected 1 session after turn 1, got prompts=%v newSessions=%d", promptSessions, drv.newSessions)
	}
	firstSID := promptSessions[0]

	// Turn 2: warm :seal on SAME live session with TemporaryThoughtLevel="low" -> lowers thought_level
	// for this attempt only, restores "high" after Prompt returns, and NEVER mutates DesiredConfig!
	slotCWD := r.getOrCreateSessionSlot("ses_ro_1").cwd
	desiredSeal := map[string]string{"mode": "default", "thought_level": "high"}
	r.HandleDispatch(protocol.AttemptDispatchFrame{
		AttemptID:             "att_ro_seal",
		TaskID:                "tsk_ro_1",
		ProjectID:             protocol.ScratchProjectID,
		WBSessionID:           "ses_ro_1",
		ProviderSessionID:     string(firstSID),
		ExpectedSessionCWD:    slotCWD,
		WorktreePath:          slotCWD,
		LeaseToken:            "tok_seal",
		Adapter:               protocol.AdapterAgy,
		TriggerKind:           protocol.TriggerRolloverSeal,
		Prompt:                "seal summary",
		DesiredConfig:         desiredSeal,
		TemporaryThoughtLevel: "low",
	})
	if err := r.WaitAttemptDone(ctx, "att_ro_seal"); err != nil {
		t.Fatalf("seal turn: %v", err)
	}
	if desiredSeal["thought_level"] != "high" {
		t.Fatalf("TemporaryThoughtLevel mutated DesiredConfig: %+v", desiredSeal)
	}
	if len(promptSessions) != 2 || promptSessions[1] != firstSID {
		t.Fatalf("warm seal must reuse live session %q, got %v", firstSID, promptSessions)
	}
	// Verify thought_level was temporarily lowered to "low" and then restored back to "high"
	sawLow, sawRestoreHigh := false, false
	for _, call := range drv.setConfigCalls {
		if call.id == "thought_level" && call.val == "low" {
			sawLow = true
		} else if sawLow && call.id == "thought_level" && call.val == "high" {
			sawRestoreHigh = true
		}
	}
	if !sawLow || !sawRestoreHigh {
		t.Fatalf("expected thought_level low -> restore high sequence, got calls: %+v", drv.setConfigCalls)
	}

	// Turn 3: :renew with ForceNewProviderSession=true even if stale ProviderSessionID is passed ->
	// must close old session and open a fresh NewSession without deadlocking MaxLiveWorkers=1!
	r.HandleDispatch(protocol.AttemptDispatchFrame{
		AttemptID:               "att_ro_renew",
		TaskID:                  "tsk_ro_1",
		ProjectID:               protocol.ScratchProjectID,
		WBSessionID:             "ses_ro_1",
		ProviderSessionID:       string(firstSID), // deliberately pass stale ID to prove Runner ignores it
		WorktreePath:            slotCWD,
		ForceNewProviderSession: true,
		TemporaryThoughtLevel:   "low",
		TriggerKind:             protocol.TriggerRolloverRenew,
		LeaseToken:              "tok_renew",
		Adapter:                 protocol.AdapterAgy,
		Prompt:                  "<session_rollover_handoff>brief</session_rollover_handoff>",
		DesiredConfig:           map[string]string{"mode": "default", "thought_level": "high"},
	})
	if err := r.WaitAttemptDone(ctx, "att_ro_renew"); err != nil {
		t.Fatalf("renew turn: %v", err)
	}
	if len(promptSessions) != 3 || promptSessions[2] == firstSID {
		t.Fatalf("ForceNewProviderSession must open a new ACP session distinct from %q, got %v", firstSID, promptSessions)
	}
	if drv.newSessions != 2 || drv.closedSessions == 0 {
		t.Fatalf("expected 2 NewSession calls and >=1 CloseSession call, got new=%d closed=%d", drv.newSessions, drv.closedSessions)
	}
}

func TestRunnerTemporaryMediumThoughtLevelClampAndFallback(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	catEffort := acp.SessionConfigOptionCategoryThoughtLevel

	// Case 1: Adapter advertises [low, medium, high] with current=high -> clamps to medium and restores high.
	drvMed := &agyYoloStubDriver{
		stubAdapterDriver: &stubAdapterDriver{
			sessionOpts: []acp.SessionConfigOption{
				makeSelectOpt("thought_level", catEffort, "high", "low", "medium", "high"),
			},
		},
	}
	r1, err := New(ctx, Config{
		MachineID: "hub-node",
		DataDir:   t.TempDir(),
		SocketPath: "none",
		Drivers:   map[protocol.Adapter]AcpAdapterDriver{protocol.AdapterAgy: drvMed},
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
		Adapter:               protocol.AdapterAgy,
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
		MachineID: "hub-node",
		DataDir:   t.TempDir(),
		SocketPath: "none",
		Drivers:   map[protocol.Adapter]AcpAdapterDriver{protocol.AdapterAgy: drvLow},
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
		Adapter:               protocol.AdapterAgy,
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
		Drivers:    map[protocol.Adapter]AcpAdapterDriver{protocol.AdapterAgy: drvHighOnly},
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
		Adapter:               protocol.AdapterAgy,
		Prompt:                "voice turn on high-only adapter",
		TemporaryThoughtLevel: "medium",
	})
	if err := r3.WaitAttemptDone(ctx, "att_voice_high_only"); err != nil {
		t.Fatalf("high-only voice turn: %v", err)
	}
	if len(drvHighOnly.setConfigCalls) != 0 {
		t.Fatalf("expected zero SetConfigOption calls when adapter has no <=medium option, got %+v", drvHighOnly.setConfigCalls)
	}
}

func TestRunnerTemporaryThoughtLevelUnsupportedAdapterAndAgyYoloRollover(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	catMode := acp.SessionConfigOptionCategoryMode

	// Adapter advertises ONLY mode (no thought_level / effort option) — TemporaryThoughtLevel must NOT fail!
	standard := &agyYoloStubDriver{
		stubAdapterDriver: &stubAdapterDriver{
			sessionOpts: []acp.SessionConfigOption{
				makeSelectOpt("mode", catMode, "default", "default", "auto"),
			},
		},
		skip: false,
	}
	yolo := &agyYoloStubDriver{
		stubAdapterDriver: &stubAdapterDriver{
			sessionOpts: []acp.SessionConfigOption{
				makeSelectOpt("mode", catMode, "default", "default", "auto"),
			},
		},
		skip: true,
	}
	r, err := New(ctx, Config{
		MachineID:  "hub-node",
		DataDir:    t.TempDir(),
		SocketPath: "none",
		Drivers:    map[protocol.Adapter]AcpAdapterDriver{protocol.AdapterAgy: standard},
	})
	if err != nil {
		t.Fatal(err)
	}
	r.agyYoloDriver = yolo
	if err := r.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close(context.Background()) }()

	// Plain-folder in-place directory with a file written during internal rollover_renew must NOT capture folderChanges.
	folderDir := t.TempDir()
	_ = os.WriteFile(filepath.Join(folderDir, "hello.txt"), []byte("v1"), 0o644)

	r.HandleDispatch(protocol.AttemptDispatchFrame{
		AttemptID:               "att_yolo_renew",
		TaskID:                  "tsk_yolo_ro",
		ProjectID:               "demo-folder",
		WBSessionID:             "ses_yolo_ro",
		LeaseToken:              "tok_yolo_renew",
		Adapter:                 protocol.AdapterAgy,
		TriggerKind:             protocol.TriggerRolloverRenew,
		ForceNewProviderSession: true,
		TemporaryThoughtLevel:   "low",
		IsPlainFolder:           true,
		Isolation:               protocol.IsolationInPlace,
		WorktreePath:            folderDir,
		Prompt:                  "<session_rollover_handoff>yolo</session_rollover_handoff>",
		DesiredConfig:           map[string]string{"mode": "yolo"},
		ExplicitFullPermission:  true,
	})
	if err := r.WaitAttemptDone(ctx, "att_yolo_renew"); err != nil {
		t.Fatalf("agy YOLO rollover renew failed: %v", err)
	}
	r.mu.Lock()
	att := r.attempts["att_yolo_renew"]
	r.mu.Unlock()
	att.mu.Lock()
	st := att.state
	appliedMode := att.appliedMode
	att.mu.Unlock()
	if st != protocol.AttemptSucceeded {
		t.Fatalf("expected AttemptSucceeded for agy YOLO renew without thought_level option, got %q", st)
	}
	if appliedMode != "yolo" || yolo.newSessions != 1 {
		t.Fatalf("expected YOLO driver to open 1 session in yolo mode, got mode=%q newSessions=%d", appliedMode, yolo.newSessions)
	}
}

// P0 #1: Real git dirty-worktree continuity test for rollover_renew and fallback followup.
func TestRunnerPrepareWorktreeDirtyReuseForRolloverRenewAndFallback(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := runGitCmd(ctx, repoDir, "init"); err != nil {
		t.Fatalf("git init: %v", err)
	}
	if _, err := runGitCmd(ctx, repoDir, "config", "user.email", "user@example.com"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGitCmd(ctx, repoDir, "config", "user.name", "Orbit Test"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "app.txt"), []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := runGitCmd(ctx, repoDir, "add", "app.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGitCmd(ctx, repoDir, "commit", "-m", "initial"); err != nil {
		t.Fatal(err)
	}
	baseSHA, err := runGitCmdTrim(ctx, repoDir, "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}

	wtRoot := filepath.Join(tmp, "worktrees")
	wtDir := filepath.Join(wtRoot, "tsk_dirty", "att_1")

	// Initial attempt creates isolated worktree at baseSHA.
	gotWT, gotBase, err := PrepareWorktree(ctx, protocol.AttemptDispatchFrame{
		AttemptID:    "att_1",
		TaskID:       "tsk_dirty",
		ProjectID:    "demo-app",
		RepoPath:     repoDir,
		WorktreeRoot: wtRoot,
		WorktreePath: wtDir,
		BaseSHA:      baseSHA,
	}, tmp)
	if err != nil {
		t.Fatalf("initial PrepareWorktree: %v", err)
	}
	if gotBase != baseSHA {
		t.Fatalf("gotBase=%s want %s", gotBase, baseSHA)
	}

	// Make the worktree genuinely dirty (modified tracked file + untracked file).
	if err := os.WriteFile(filepath.Join(gotWT, "app.txt"), []byte("v1\nuncommitted-edit\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gotWT, "wip.txt"), []byte("work in progress\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. Ordinary fresh attempt without ReuseWorktree MUST still reject with ERR_WORKTREE_DIRTY.
	if _, _, err := PrepareWorktree(ctx, protocol.AttemptDispatchFrame{
		AttemptID:    "att_fresh_reject",
		TaskID:       "tsk_dirty",
		ProjectID:    "demo-app",
		RepoPath:     repoDir,
		WorktreeRoot: wtRoot,
		WorktreePath: gotWT,
		BaseSHA:      baseSHA,
	}, tmp); err == nil || !strings.Contains(err.Error(), "ERR_WORKTREE_DIRTY") {
		t.Fatalf("expected ERR_WORKTREE_DIRTY for fresh attempt without ReuseWorktree, got %v", err)
	}

	// 2. rollover_renew with ForceNewProviderSession=true, ProviderSessionID="", ReuseWorktree=true,
	//    and validated ExpectedSessionCWD MUST reuse the dirty worktree without ERR_WORKTREE_DIRTY!
	renewWT, _, err := PrepareWorktree(ctx, protocol.AttemptDispatchFrame{
		AttemptID:               "att_renew",
		TaskID:                  "tsk_dirty",
		ProjectID:               "demo-app",
		TriggerKind:             protocol.TriggerRolloverRenew,
		ForceNewProviderSession: true,
		ReuseWorktree:           true,
		ProviderSessionID:       "",
		ExpectedSessionCWD:      gotWT,
		RepoPath:                repoDir,
		WorktreeRoot:            wtRoot,
		WorktreePath:            gotWT,
		BaseSHA:                 baseSHA,
	}, tmp)
	if err != nil {
		t.Fatalf("rollover_renew PrepareWorktree failed on dirty worktree: %v", err)
	}
	if canonicalPath(renewWT) != canonicalPath(gotWT) {
		t.Fatalf("rollover_renew expected same worktree %s, got %s", gotWT, renewWT)
	}
	// Verify uncommitted changes are preserved intact!
	if b, err := os.ReadFile(filepath.Join(renewWT, "wip.txt")); err != nil || string(b) != "work in progress\n" {
		t.Fatalf("dirty wip.txt not preserved: err=%v content=%q", err, string(b))
	}

	// 3. Fallback followup (ForceNewProviderSession=true, ReuseWorktree=true) also reuses dirty worktree.
	fallbackWT, _, err := PrepareWorktree(ctx, protocol.AttemptDispatchFrame{
		AttemptID:               "att_fallback",
		TaskID:                  "tsk_dirty",
		ProjectID:               "demo-app",
		TriggerKind:             protocol.TriggerFollowup,
		ForceNewProviderSession: true,
		ReuseWorktree:           true,
		ProviderSessionID:       "",
		ExpectedSessionCWD:      gotWT,
		RepoPath:                repoDir,
		WorktreeRoot:            wtRoot,
		WorktreePath:            gotWT,
		BaseSHA:                 baseSHA,
	}, tmp)
	if err != nil {
		t.Fatalf("fallback followup PrepareWorktree failed on dirty worktree: %v", err)
	}
	if canonicalPath(fallbackWT) != canonicalPath(gotWT) {
		t.Fatalf("fallback followup expected same worktree %s, got %s", gotWT, fallbackWT)
	}

	// 4. With an InputDelivery commit packaged on top of baseSHA whose tree matches the dirty worktree
	//    (PackageCheckpoint style: worktree HEAD stays at baseSHA while tree matches delivery commit),
	//    ReuseWorktree=true verifies ancestry + tree equivalence and reuses gotWT!
	treeHash, err := worktreeTreeHash(ctx, gotWT)
	if err != nil {
		t.Fatalf("worktreeTreeHash: %v", err)
	}
	dlvCommit, err := runGitCmdTrim(ctx, repoDir, "commit-tree", treeHash, "-p", baseSHA, "-m", "checkpoint delivery")
	if err != nil {
		t.Fatalf("git commit-tree: %v", err)
	}
	renewWithDlvWT, _, err := PrepareWorktree(ctx, protocol.AttemptDispatchFrame{
		AttemptID:               "att_renew_dlv",
		TaskID:                  "tsk_dirty",
		ProjectID:               "demo-app",
		TriggerKind:             protocol.TriggerRolloverRenew,
		ForceNewProviderSession: true,
		ReuseWorktree:           true,
		ProviderSessionID:       "",
		ExpectedSessionCWD:      gotWT,
		RepoPath:                repoDir,
		WorktreeRoot:            wtRoot,
		WorktreePath:            gotWT,
		InputDelivery:           &protocol.InputDeliveryRef{DeliveryID: "dlv_1", HeadSHA: dlvCommit},
	}, tmp)
	if err != nil {
		t.Fatalf("rollover_renew with InputDelivery failed: %v", err)
	}
	if canonicalPath(renewWithDlvWT) != canonicalPath(gotWT) {
		t.Fatalf("rollover_renew with matching InputDelivery expected %s, got %s", gotWT, renewWithDlvWT)
	}

	// 5. Repo / SHA integrity checks MUST remain strictly enforced even when ReuseWorktree=true!
	otherRepo := filepath.Join(tmp, "other-repo")
	if err := os.MkdirAll(otherRepo, 0o755); err != nil {
		t.Fatal(err)
	}
	_, _ = runGitCmd(ctx, otherRepo, "init")
	_, _ = runGitCmd(ctx, otherRepo, "config", "user.email", "user@example.com")
	_, _ = runGitCmd(ctx, otherRepo, "config", "user.name", "Orbit Test")
	_ = os.WriteFile(filepath.Join(otherRepo, "x.txt"), []byte("other\n"), 0o644)
	_, _ = runGitCmd(ctx, otherRepo, "add", "x.txt")
	_, _ = runGitCmd(ctx, otherRepo, "commit", "-m", "other")
	if _, _, err := PrepareWorktree(ctx, protocol.AttemptDispatchFrame{
		AttemptID:               "att_wrong_repo",
		TaskID:                  "tsk_dirty",
		ProjectID:               "demo-app",
		TriggerKind:             protocol.TriggerRolloverRenew,
		ForceNewProviderSession: true,
		ReuseWorktree:           true,
		ExpectedSessionCWD:      gotWT,
		RepoPath:                otherRepo,
		WorktreeRoot:            wtRoot,
		WorktreePath:            gotWT,
	}, tmp); err == nil || !strings.Contains(err.Error(), "ERR_WORKTREE_REPO_MISMATCH") {
		t.Fatalf("expected ERR_WORKTREE_REPO_MISMATCH even with ReuseWorktree=true, got %v", err)
	}
}

type unresumableStubDriver struct {
	*stubAdapterDriver
}

func (u *unresumableStubDriver) ResumeSession(_ context.Context, _ acp.SessionId, _ string) (acp.ResumeSessionResponse, error) {
	return acp.ResumeSessionResponse{}, errors.New("session expired on provider")
}

func (u *unresumableStubDriver) LoadSession(_ context.Context, _ acp.SessionId, _ string) (acp.LoadSessionResponse, error) {
	return acp.LoadSessionResponse{}, errors.New("session not found")
}

// P1 #6: Warm rollover_seal MUST fail cleanly when the prior providerSessionId cannot be resumed/loaded,
// and MUST NEVER silently fall back to drv.NewSession on an empty session.
func TestRunnerWarmSealNeverFallsBackToNewSessionWhenUnresumable(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	catMode := acp.SessionConfigOptionCategoryMode
	base := &stubAdapterDriver{
		sessionOpts: []acp.SessionConfigOption{
			makeSelectOpt("mode", catMode, "default", "default", "auto"),
		},
	}
	drv := &unresumableStubDriver{stubAdapterDriver: base}

	r, err := New(ctx, Config{
		MachineID:  "hub-node",
		DataDir:    t.TempDir(),
		SocketPath: "none",
		Drivers:    map[protocol.Adapter]AcpAdapterDriver{protocol.AdapterAgy: drv},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close(context.Background()) }()

	wtDir := t.TempDir()
	r.HandleDispatch(protocol.AttemptDispatchFrame{
		AttemptID:             "att_warm_unresumable",
		TaskID:                "tsk_unresumable",
		ProjectID:             protocol.ScratchProjectID,
		WBSessionID:           "ses_unresumable",
		ProviderSessionID:     "prov_expired_123",
		ExpectedSessionCWD:    wtDir,
		WorktreePath:          wtDir,
		LeaseToken:            "tok_unresumable",
		Adapter:               protocol.AdapterAgy,
		TriggerKind:           protocol.TriggerRolloverSeal,
		Prompt:                "seal summary",
		DesiredConfig:         map[string]string{"mode": "default"},
		TemporaryThoughtLevel: "low",
	})
	if err := r.WaitAttemptDone(ctx, "att_warm_unresumable"); err != nil {
		t.Fatalf("WaitAttemptDone: %v", err)
	}
	r.mu.Lock()
	att := r.attempts["att_warm_unresumable"]
	r.mu.Unlock()
	att.mu.Lock()
	gotState := att.state
	att.mu.Unlock()
	if gotState != protocol.AttemptFailed {
		t.Fatalf("expected AttemptFailed for unresumable warm seal, got %q", gotState)
	}
	if base.newSessions != 0 {
		t.Fatalf("warm seal must NEVER call NewSession when resume/load fails, got newSessions=%d", base.newSessions)
	}
	if len(base.prompts) != 0 {
		t.Fatalf("warm seal must NEVER prompt a fresh empty session, got prompts=%v", base.prompts)
	}
}

// P1 #8: Hidden internal rollover turns requesting tool permission MUST immediately cancel/abort
// with AttemptFailed (ROLLOVER_PERMISSION_DENIED) and NEVER emit OutboxFrameApprovalRequest.
func TestRunnerInternalRolloverPermissionRequestAbortsWithoutApprovalFrame(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	catMode := acp.SessionConfigOptionCategoryMode

	var permOutcomeCancelled bool
	var drv *stubAdapterDriver
	drv = &stubAdapterDriver{
		sessionOpts: []acp.SessionConfigOption{
			makeSelectOpt("mode", catMode, "default", "default", "auto"),
		},
		onPrompt: func(pctx context.Context, sid acp.SessionId, _, _ string) (acp.PromptResponse, error) {
			resp, err := drv.permHandler(pctx, acp.RequestPermissionRequest{
				SessionId: sid,
				ToolCall:  acp.ToolCallUpdate{ToolCallId: "tc_ro_1"},
				Options: []acp.PermissionOption{
					{OptionId: "allow_once", Name: "Allow", Kind: acp.PermissionOptionKindAllowOnce},
					{OptionId: "reject_once", Name: "Reject", Kind: acp.PermissionOptionKindRejectOnce},
				},
			})
			if err != nil {
				return acp.PromptResponse{}, err
			}
			permOutcomeCancelled = resp.Outcome.Cancelled != nil
			// Even if the agent ignores cancellation and returns end_turn, Runner MUST still fail the attempt!
			return acp.PromptResponse{StopReason: acp.StopReasonEndTurn}, nil
		},
	}

	r, err := New(ctx, Config{
		MachineID:  "hub-node",
		DataDir:    t.TempDir(),
		SocketPath: "none",
		Drivers:    map[protocol.Adapter]AcpAdapterDriver{protocol.AdapterAgy: drv},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close(context.Background()) }()

	r.HandleDispatch(protocol.AttemptDispatchFrame{
		AttemptID:               "att_ro_perm_test",
		TaskID:                  "tsk_ro_perm",
		ProjectID:               protocol.ScratchProjectID,
		WBSessionID:             "ses_ro_perm",
		LeaseToken:              "tok_ro_perm",
		Adapter:                 protocol.AdapterAgy,
		TriggerKind:             protocol.TriggerRolloverRenew,
		ForceNewProviderSession: true,
		Prompt:                  "<session_rollover_handoff>brief</session_rollover_handoff>",
		DesiredConfig:           map[string]string{"mode": "default"},
	})
	if err := r.WaitAttemptDone(ctx, "att_ro_perm_test"); err != nil {
		t.Fatalf("WaitAttemptDone: %v", err)
	}
	if !permOutcomeCancelled {
		t.Fatal("expected internal rollover permission request to return OutcomeCancelled immediately")
	}
	r.mu.Lock()
	att := r.attempts["att_ro_perm_test"]
	r.mu.Unlock()
	att.mu.Lock()
	gotState := att.state
	att.mu.Unlock()
	if gotState != protocol.AttemptFailed {
		t.Fatalf("expected AttemptFailed after rollover permission denial, got %q", gotState)
	}

	_, items, err := r.outbox.ReadUnacked(ctx, "att_ro_perm_test", 0, 100)
	if err != nil {
		t.Fatalf("ReadUnacked: %v", err)
	}
	sawFailedCode := false
	for _, it := range items {
		if it.FrameType == protocol.OutboxFrameApprovalRequest {
			t.Fatalf("internal rollover attempt must NEVER emit OutboxFrameApprovalRequest: %+v", it)
		}
		if it.FrameType == protocol.OutboxFrameState && it.Payload["errorCode"] == "ROLLOVER_PERMISSION_DENIED" {
			sawFailedCode = true
		}
	}
	if !sawFailedCode {
		t.Fatalf("expected final state frame with ROLLOVER_PERMISSION_DENIED, got items=%+v", items)
	}
}

// Round 2 P0 #1: Real git regression test when the source repo branch advances A -> B (with no delivery yet):
// missing BaseSHA would fail ERR_WORKTREE_SHA_MISMATCH, whereas preserving verified baseSha=A allows
// warm :seal, :renew, fallback followup, and post-renew held followup to reuse the dirty worktree cleanly.
func TestRunnerPrepareWorktreeSourceBranchAdvancesAToBDuringRollover(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := runGitCmd(ctx, repoDir, "init"); err != nil {
		t.Fatalf("git init: %v", err)
	}
	if _, err := runGitCmd(ctx, repoDir, "config", "user.email", "user@example.com"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGitCmd(ctx, repoDir, "config", "user.name", "Orbit Test"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "app.txt"), []byte("commit-A\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := runGitCmd(ctx, repoDir, "add", "app.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGitCmd(ctx, repoDir, "commit", "-m", "commit A"); err != nil {
		t.Fatal(err)
	}
	shaA, err := runGitCmdTrim(ctx, repoDir, "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}

	wtRoot := filepath.Join(tmp, "worktrees")
	wtDir := filepath.Join(wtRoot, "tsk_adv", "att_1")
	gotWT, gotBase, err := PrepareWorktree(ctx, protocol.AttemptDispatchFrame{
		AttemptID:    "att_1",
		TaskID:       "tsk_adv",
		ProjectID:    "demo-app",
		RepoPath:     repoDir,
		WorktreeRoot: wtRoot,
		WorktreePath: wtDir,
		BaseSHA:      shaA,
	}, tmp)
	if err != nil || gotBase != shaA {
		t.Fatalf("initial PrepareWorktree: wt=%s base=%s err=%v", gotWT, gotBase, err)
	}
	if err := os.WriteFile(filepath.Join(gotWT, "wip.txt"), []byte("dirty-work-on-A\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Advance source repo HEAD from commit A -> commit B (no delivery published on this task!).
	if err := os.WriteFile(filepath.Join(repoDir, "app.txt"), []byte("commit-B\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := runGitCmd(ctx, repoDir, "add", "app.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGitCmd(ctx, repoDir, "commit", "-m", "commit B"); err != nil {
		t.Fatal(err)
	}
	shaB, err := runGitCmdTrim(ctx, repoDir, "rev-parse", "HEAD")
	if err != nil || shaB == shaA {
		t.Fatalf("expected distinct commit B, got shaA=%s shaB=%s err=%v", shaA, shaB, err)
	}

	// Confirm the bug reproduction: empty BaseSHA resolves to shaB and fails ERR_WORKTREE_SHA_MISMATCH!
	if _, _, err := PrepareWorktree(ctx, protocol.AttemptDispatchFrame{
		AttemptID:               "att_missing_base",
		TaskID:                  "tsk_adv",
		ProjectID:               "demo-app",
		TriggerKind:             protocol.TriggerRolloverRenew,
		ForceNewProviderSession: true,
		ReuseWorktree:           true,
		ExpectedSessionCWD:      gotWT,
		RepoPath:                repoDir,
		WorktreeRoot:            wtRoot,
		WorktreePath:            gotWT,
		BaseSHA:                 "",
	}, tmp); err == nil || !strings.Contains(err.Error(), "ERR_WORKTREE_SHA_MISMATCH") {
		t.Fatalf("expected ERR_WORKTREE_SHA_MISMATCH when BaseSHA is omitted after source branch moves A->B, got %v", err)
	}

	// With verified BaseSHA=shaA preserved by Store, ALL rollover phases reuse gotWT cleanly!
	cases := []struct {
		name  string
		frame protocol.AttemptDispatchFrame
	}{
		{
			name: "warm_seal",
			frame: protocol.AttemptDispatchFrame{
				AttemptID: "att_seal", TaskID: "tsk_adv", ProjectID: "demo-app",
				TriggerKind: protocol.TriggerRolloverSeal, ProviderSessionID: "prov_gen1",
				ExpectedSessionCWD: gotWT, RepoPath: repoDir, WorktreeRoot: wtRoot, WorktreePath: gotWT, BaseSHA: shaA,
			},
		},
		{
			name: "rollover_renew",
			frame: protocol.AttemptDispatchFrame{
				AttemptID: "att_renew", TaskID: "tsk_adv", ProjectID: "demo-app",
				TriggerKind: protocol.TriggerRolloverRenew, ForceNewProviderSession: true, ReuseWorktree: true,
				ExpectedSessionCWD: gotWT, RepoPath: repoDir, WorktreeRoot: wtRoot, WorktreePath: gotWT, BaseSHA: shaA,
			},
		},
		{
			name: "fallback_followup",
			frame: protocol.AttemptDispatchFrame{
				AttemptID: "att_fb", TaskID: "tsk_adv", ProjectID: "demo-app",
				TriggerKind: protocol.TriggerFollowup, ForceNewProviderSession: true, ReuseWorktree: true,
				ExpectedSessionCWD: gotWT, RepoPath: repoDir, WorktreeRoot: wtRoot, WorktreePath: gotWT, BaseSHA: shaA,
			},
		},
		{
			name: "post_renew_held_followup",
			frame: protocol.AttemptDispatchFrame{
				AttemptID: "att_held", TaskID: "tsk_adv", ProjectID: "demo-app",
				TriggerKind: protocol.TriggerFollowup, ProviderSessionID: "prov_gen2",
				ExpectedSessionCWD: gotWT, RepoPath: repoDir, WorktreeRoot: wtRoot, WorktreePath: gotWT, BaseSHA: shaA,
			},
		},
	}
	for _, tc := range cases {
		wt, base, err := PrepareWorktree(ctx, tc.frame, tmp)
		if err != nil {
			t.Fatalf("%s failed with preserved baseSha=%s: %v", tc.name, shaA, err)
		}
		if canonicalPath(wt) != canonicalPath(gotWT) || base != shaA {
			t.Fatalf("%s mismatch: wt=%s base=%s want %s / %s", tc.name, wt, base, gotWT, shaA)
		}
	}
	if b, err := os.ReadFile(filepath.Join(gotWT, "wip.txt")); err != nil || string(b) != "dirty-work-on-A\n" {
		t.Fatalf("dirty wip.txt not preserved after A->B rollover sequence: err=%v content=%q", err, string(b))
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

// R1 #2b: When LoadSession fails and Runner falls back to NewSession, it MUST send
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
