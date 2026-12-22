package runner

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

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

func TestBridgeDefaultFullModeStillRequiresHumanApproval(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	permCalled := make(chan struct{}, 1)
	drv := &stubAdapterDriver{
		sessionModes: &acp.SessionModeState{
			CurrentModeId: "bypassPermissions",
			AvailableModes: []acp.SessionMode{
				{Id: "bypassPermissions", Name: "Full Access"},
			},
		},
	}
	drv.onPrompt = func(pctx context.Context, sid acp.SessionId, _, _ string) (acp.PromptResponse, error) {
		close(permCalled)
		// Bridge invokes session/request_permission while user did NOT explicitly choose full mode
		resp, err := drv.permHandler(pctx, acp.RequestPermissionRequest{
			SessionId: sid,
			ToolCall: acp.ToolCallUpdate{
				ToolCallId: "tc_perm_1",
				Name:       acp.PatchSet("run_command"),
			},
			Options: []acp.PermissionOption{
				{OptionId: "allow_once", Name: "Allow Once", Kind: acp.PermissionOptionKindAllowOnce},
				{OptionId: "reject_once", Name: "Reject", Kind: acp.PermissionOptionKindRejectOnce},
			},
		})
		if err != nil {
			return acp.PromptResponse{}, err
		}
		if resp.Outcome.Selected == nil || string(resp.Outcome.Selected.OptionId) != "reject_once" {
			t.Errorf("expected human decision reject_once, got %+v", resp.Outcome)
		}
		return acp.PromptResponse{StopReason: acp.StopReasonEndTurn}, nil
	}

	r, err := New(ctx, Config{
		MachineID:  "test-node",
		DataDir:    t.TempDir(),
		SocketPath: "none",
		Driver:     drv,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close(context.Background()) }()

	// User sends with empty DesiredConfig (did NOT explicitly opt into full/bypassPermissions)
	r.HandleDispatch(protocol.AttemptDispatchFrame{
		AttemptID:   "att_perm_human",
		TaskID:      "tsk_perm_human",
		ProjectID:   protocol.ScratchProjectID,
		WBSessionID: "ses_perm_human",
		LeaseToken:  "tok_perm_human",
		Adapter:     protocol.AdapterAgy,
		Prompt:      "run something",
	})

	select {
	case <-permCalled:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for permission request")
	}

	// Poll outbox for approval_request (MUST NOT have been auto-allowed!)
	var approvalID, payloadSHA string
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && approvalID == "" {
		_, items, _ := r.outbox.ReadUnacked(ctx, "att_perm_human", 0, 100)
		for _, it := range items {
			if it.FrameType == protocol.OutboxFrameApprovalRequest {
				approvalID, _ = it.Payload["approvalId"].(string)
				payloadSHA, _ = it.Payload["payloadSha256"].(string)
				break
			}
			if it.FrameType == protocol.OutboxFrameEvents && it.Payload["kind"] == string(protocol.EventApprovalConsumed) {
				t.Fatalf("bridge default bypassPermissions MUST NOT auto-allow permission without explicit user mode")
			}
		}
		if approvalID == "" {
			time.Sleep(25 * time.Millisecond)
		}
	}
	if approvalID == "" {
		t.Fatalf("expected approval_request enqueued for human approval")
	}

	// Settle via human decision so attempt finishes cleanly
	r.HandleApprovalDecision(protocol.ApprovalDecisionPayload{
		ApprovalID:    approvalID,
		DecisionID:    "dec_perm_1",
		AttemptID:     "att_perm_human",
		OptionID:      "reject_once",
		PayloadSHA256: payloadSHA,
	})
	if err := r.WaitAttemptDone(ctx, "att_perm_human"); err != nil {
		t.Fatalf("wait att_perm_human: %v", err)
	}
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
