package runner

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	acp "github.com/coder/acp-go-sdk"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

func startModePermRunner(t *testing.T, ctx context.Context, drv AcpAdapterDriver) *Runner {
	t.Helper()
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
	t.Cleanup(func() { _ = r.Close(context.Background()) })
	return r
}

func askRunCommandPermission(t *testing.T, drv *stubAdapterDriver, pctx context.Context, sid acp.SessionId, toolCallID, wantOption string) (acp.PromptResponse, error) {
	t.Helper()
	resp, err := drv.permHandler(pctx, acp.RequestPermissionRequest{
		SessionId: sid,
		ToolCall: acp.ToolCallUpdate{
			ToolCallId: acp.ToolCallId(toolCallID),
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
	if resp.Outcome.Selected == nil || string(resp.Outcome.Selected.OptionId) != wantOption {
		t.Errorf("expected decision %s, got %+v", wantOption, resp.Outcome)
	}
	return acp.PromptResponse{StopReason: acp.StopReasonEndTurn}, nil
}

func awaitHumanApprovalAndReject(t *testing.T, ctx context.Context, r *Runner, permCalled <-chan struct{}, attID, decisionID, label string) {
	t.Helper()
	select {
	case <-permCalled:
	case <-time.After(3 * time.Second):
		t.Fatalf("%s: timed out waiting for permission request", label)
	}

	var approvalID, payloadSHA string
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && approvalID == "" {
		_, items, _ := r.outbox.ReadUnacked(ctx, attID, 0, 50)
		for _, it := range items {
			if it.FrameType == protocol.OutboxFrameApprovalRequest {
				approvalID, _ = it.Payload["approvalId"].(string)
				payloadSHA, _ = it.Payload["payloadSha256"].(string)
				break
			}
			if it.FrameType == protocol.OutboxFrameEvents && it.Payload["kind"] == string(protocol.EventApprovalConsumed) {
				t.Fatalf("%s: MUST NOT auto-allow permission", label)
			}
		}
		if approvalID == "" {
			time.Sleep(25 * time.Millisecond)
		}
	}
	if approvalID == "" {
		t.Fatalf("%s: expected human approval_request", label)
	}
	r.HandleApprovalDecision(protocol.ApprovalDecisionPayload{
		ApprovalID:    approvalID,
		DecisionID:    decisionID,
		AttemptID:     attID,
		OptionID:      "reject_once",
		PayloadSHA256: payloadSHA,
	})
	if err := r.WaitAttemptDone(ctx, attID); err != nil {
		t.Fatalf("%s: wait attempt: %v", label, err)
	}
}

func TestExplicitFullPermissionAndAppliedModeMatrix(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	cases := []struct {
		name          string
		availModes    []acp.SessionMode
		desired       map[string]string
		explicitFull  bool
		wantAutoAllow bool
	}{
		// 0. Bridge default bypassPermissions with empty DesiredConfig -> MUST require human approval
		{
			name:         "bridge_default_bypass_empty_desired",
			availModes:   []acp.SessionMode{{Id: "bypassPermissions", Name: "Full Access"}},
			desired:      nil,
			explicitFull: false,
		},
		// 1. Inherited mode=bypassPermissions without ExplicitFullPermission -> MUST require human approval
		{
			name:         "inherited_bypass_no_explicit",
			availModes:   []acp.SessionMode{{Id: "bypassPermissions", Name: "Full"}},
			desired:      map[string]string{"mode": "bypassPermissions"},
			explicitFull: false,
		},
		// 2. ExplicitFullPermission=true + mode=full, but bridge only supports auto (downgraded to auto) -> MUST require human approval
		{
			name:         "explicit_full_mapped_to_auto",
			availModes:   []acp.SessionMode{{Id: "default", Name: "Default"}, {Id: "auto", Name: "Auto"}},
			desired:      map[string]string{"mode": "full"},
			explicitFull: true,
		},
		// 3. ExplicitFullPermission=true + mode=full AND bridge actually applies bypassPermissions -> auto-allowed!
		{
			name:          "explicit_full_applied_bypass",
			availModes:    []acp.SessionMode{{Id: "default", Name: "Default"}, {Id: "bypassPermissions", Name: "Full"}},
			desired:       map[string]string{"mode": "full"},
			explicitFull:  true,
			wantAutoAllow: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			permCalled := make(chan struct{}, 1)
			drv := &stubAdapterDriver{
				sessionModes: &acp.SessionModeState{
					CurrentModeId:  tc.availModes[0].Id,
					AvailableModes: tc.availModes,
				},
			}
			wantOpt := "reject_once"
			if tc.wantAutoAllow {
				wantOpt = "allow_once"
			}
			drv.onPrompt = func(pctx context.Context, sid acp.SessionId, _, _ string) (acp.PromptResponse, error) {
				close(permCalled)
				return askRunCommandPermission(t, drv, pctx, sid, "tc_perm_matrix", wantOpt)
			}

			r := startModePermRunner(t, ctx, drv)
			attID := "att_matrix_" + tc.name
			r.HandleDispatch(protocol.AttemptDispatchFrame{
				AttemptID:              attID,
				TaskID:                 "tsk_matrix_" + tc.name,
				ProjectID:              protocol.ScratchProjectID,
				WBSessionID:            "ses_matrix_" + tc.name,
				LeaseToken:             "tok_matrix_" + tc.name,
				Adapter:                protocol.AdapterAgy,
				DesiredConfig:          tc.desired,
				ExplicitFullPermission: tc.explicitFull,
				Prompt:                 "run tool",
			})

			if !tc.wantAutoAllow {
				awaitHumanApprovalAndReject(t, ctx, r, permCalled, attID, "dec_"+tc.name, tc.name)
				return
			}

			select {
			case <-permCalled:
			case <-time.After(3 * time.Second):
				t.Fatalf("timed out waiting for permission call")
			}
			if err := r.WaitAttemptDone(ctx, attID); err != nil {
				t.Fatalf("wait auto-allow attempt: %v", err)
			}
			_, items, _ := r.outbox.ReadUnacked(ctx, attID, 0, 50)
			sawAuto := false
			for _, it := range items {
				if it.FrameType == protocol.OutboxFrameApprovalRequest {
					t.Fatalf("did not expect human approval_request when explicitly full & applied full")
				}
				if it.FrameType == protocol.OutboxFrameEvents && it.Payload["kind"] == string(protocol.EventApprovalConsumed) {
					sawAuto = true
				}
			}
			if !sawAuto {
				t.Fatalf("expected policyAutoAllowed audit event")
			}
		})
	}
}

func TestMidTurnModeDowngradeRevokesAutoApprove(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	catMode := acp.SessionConfigOptionCategoryMode
	catModel := acp.SessionConfigOptionCategoryModel

	cases := []struct {
		name          string
		newDriver     func() *stubAdapterDriver
		sendDowngrade func(drv *stubAdapterDriver, sid acp.SessionId)
	}{
		{
			name: "current_mode_update",
			newDriver: func() *stubAdapterDriver {
				return &stubAdapterDriver{
					sessionModes: &acp.SessionModeState{
						CurrentModeId: "default",
						AvailableModes: []acp.SessionMode{
							{Id: "default", Name: "Default"},
							{Id: "auto", Name: "Auto"},
							{Id: "bypassPermissions", Name: "Full"},
						},
					},
				}
			},
			sendDowngrade: func(drv *stubAdapterDriver, sid acp.SessionId) {
				_ = drv.updateHandler(ctx, acp.SessionNotification{
					SessionId: sid,
					Update: acp.SessionUpdate{
						CurrentModeUpdate: &acp.SessionCurrentModeUpdate{CurrentModeId: "auto"},
					},
				})
			},
		},
		{
			name: "config_option_update",
			newDriver: func() *stubAdapterDriver {
				return &stubAdapterDriver{
					sessionModes: &acp.SessionModeState{
						CurrentModeId: "default",
						AvailableModes: []acp.SessionMode{
							{Id: "default", Name: "Default"},
							{Id: "auto", Name: "Auto"},
							{Id: "bypassPermissions", Name: "Full"},
						},
					},
				}
			},
			sendDowngrade: func(drv *stubAdapterDriver, sid acp.SessionId) {
				_ = drv.updateHandler(ctx, acp.SessionNotification{
					SessionId: sid,
					Update: acp.SessionUpdate{
						ConfigOptionUpdate: &acp.SessionConfigOptionUpdate{
							ConfigOptions: []acp.SessionConfigOption{
								{Select: &acp.SessionConfigOptionSelect{Id: "mode", Category: &catMode, CurrentValue: "default"}},
							},
						},
					},
				})
			},
		},
		{
			// ConfigOption-only session starts in bypassPermissions, then receives a ConfigOptionUpdate
			// removing the mode option completely -> appliedMode MUST clear so permission requires human approval.
			name: "config_option_update_removes_mode_clears_applied_mode",
			newDriver: func() *stubAdapterDriver {
				return &stubAdapterDriver{
					sessionOpts: []acp.SessionConfigOption{
						{
							Select: &acp.SessionConfigOptionSelect{
								Id:           "mode",
								Category:     &catMode,
								CurrentValue: "default",
								Options: acp.SessionConfigSelectOptions{
									Ungrouped: &acp.SessionConfigSelectOptionsUngrouped{
										{Value: "default", Name: "Default"},
										{Value: "bypassPermissions", Name: "Full"},
									},
								},
							},
						},
					},
				}
			},
			sendDowngrade: func(drv *stubAdapterDriver, sid acp.SessionId) {
				_ = drv.updateHandler(ctx, acp.SessionNotification{
					SessionId: sid,
					Update: acp.SessionUpdate{
						ConfigOptionUpdate: &acp.SessionConfigOptionUpdate{
							ConfigOptions: []acp.SessionConfigOption{
								{Select: &acp.SessionConfigOptionSelect{Id: "model", Category: &catModel, CurrentValue: "gpt-test"}},
							},
						},
					},
				})
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			permCalled := make(chan struct{}, 1)
			drv := tc.newDriver()
			drv.onPrompt = func(pctx context.Context, sid acp.SessionId, _, _ string) (acp.PromptResponse, error) {
				tc.sendDowngrade(drv, sid)
				close(permCalled)
				return askRunCommandPermission(t, drv, pctx, sid, "tc_after_"+tc.name, "reject_once")
			}

			r := startModePermRunner(t, ctx, drv)
			attID := "att_downgrade_" + tc.name
			r.HandleDispatch(protocol.AttemptDispatchFrame{
				AttemptID:              attID,
				TaskID:                 "tsk_downgrade_" + tc.name,
				ProjectID:              protocol.ScratchProjectID,
				WBSessionID:            "ses_downgrade_" + tc.name,
				LeaseToken:             "tok_downgrade_" + tc.name,
				Adapter:                protocol.AdapterAgy,
				DesiredConfig:          map[string]string{"mode": "full"},
				ExplicitFullPermission: true,
				Prompt:                 "start full then downgrade",
			})
			awaitHumanApprovalAndReject(t, ctx, r, permCalled, attID, "dec_down_"+tc.name, tc.name)
		})
	}
}

func TestReadOnlyModeBusSayPermissionAutoAllow(t *testing.T) {
	t.Parallel()
	const srv = "orbit88aa11bb"
	namedReq := func(name, raw string) acp.RequestPermissionRequest {
		tc := acp.ToolCallUpdate{Name: acp.PatchSet(name)}
		if raw != "" {
			tc.RawInput = acp.PatchSet(json.RawMessage(raw))
		}
		return acp.RequestPermissionRequest{ToolCall: tc}
	}
	codexReq := func(id string) acp.RequestPermissionRequest {
		return acp.RequestPermissionRequest{
			Meta:     acp.Meta{"is_mcp_tool_approval": json.RawMessage("true")},
			ToolCall: acp.ToolCallUpdate{ToolCallId: acp.ToolCallId(id), Kind: acp.PatchSet(acp.ToolKindExecute)},
		}
	}
	codexTrk := func(raw string) *trackedToolCallMCP {
		return &trackedToolCallMCP{Kind: acp.ToolKindExecute, RawInput: json.RawMessage(raw), IsMCPToolCall: true}
	}

	for _, tc := range []struct {
		name    string
		req     acp.RequestPermissionRequest
		tracked *trackedToolCallMCP
		want    bool
	}{
		{"namespaced_user", namedReq("mcp_"+srv+"_bus_say", `{"to":"user","body":"draft plan"}`), nil, true},
		{"namespaced_parent_case_trimmed", namedReq("mcp__"+srv+"__bus_say", `{"to":" @PARENT ","body":"clarify"}`), nil, true},
		{"lazy_call_mcp_tool_root", namedReq("call_mcp_tool", `{"ServerName":"`+srv+`","ToolName":"bus_say","Arguments":{"to":"@root","body":"escalate"}}`), nil, true},
		{"codex_nameless_tracked_user", codexReq("tc_codex_say"), codexTrk(`{"server":"` + srv + `","tool":"bus_say","arguments":{"to":"user","body":"hello"}}`), true},
		{"namespaced_cross_task_blocked", namedReq("mcp_"+srv+"_bus_say", `{"to":"tsk_other","body":"ping"}`), nil, false},
		{"lazy_fanout_blocked", namedReq("call_mcp_tool", `{"ServerName":"`+srv+`","ToolName":"bus_say","Arguments":{"to":"@all","body":"wake"}}`), nil, false},
		{"codex_nameless_fanout_blocked", codexReq("tc_codex_fanout"), codexTrk(`{"server":"` + srv + `","tool":"bus_say","arguments":{"to":"@proj:demo","body":"hi"}}`), false},
		{"missing_raw_input_blocked", namedReq("mcp_"+srv+"_bus_say", ""), nil, false},
		{"duplicate_case_variant_to_blocked", namedReq("mcp_"+srv+"_bus_say", `{"to":"user","To":"@all","body":"spoof"}`), nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if matched, ok := matchOrbitBuiltinMCPTool(tc.req, srv, tc.tracked); !ok || matched != "bus_say" {
				t.Fatalf("expected matchOrbitBuiltinMCPTool=bus_say, got (%q, %v)", matched, ok)
			}
			if got := isReadOnlyBusSayPermissionRequest(tc.req, tc.tracked); got != tc.want {
				t.Fatalf("isReadOnlyBusSayPermissionRequest=%v, want %v", got, tc.want)
			}
		})
	}
}

func TestOpenCodeUnderscoreBuiltinMCPAndPiYoloPermission(t *testing.T) {
	t.Parallel()
	const srv = "orbit1122aabb"
	for _, adp := range []protocol.Adapter{protocol.AdapterOpenCode, protocol.AdapterPi} {
		if !isSupportedMCPNamespaceAdapter(adp) {
			t.Fatalf("expected %s to support built-in MCP namespace", adp)
		}
	}
	// OpenCode names tools as `<serverName>_<toolName>`.
	req := acp.RequestPermissionRequest{
		ToolCall: acp.ToolCallUpdate{
			Name:     acp.PatchSet(srv + "_bus_say"),
			RawInput: acp.PatchSet(json.RawMessage(`{"to":"user","body":"hello"}`)),
		},
	}
	if matched, ok := matchOrbitBuiltinMCPTool(req, srv, nil); !ok || matched != "bus_say" {
		t.Fatalf("expected OpenCode <srv>_bus_say to match, got (%q, %v)", matched, ok)
	}
	// Static "orbit_bus_say" or foreign server prefix MUST be rejected.
	for _, spoof := range []string{"orbit_bus_say", "orbitdeadbeef_bus_say"} {
		spoofReq := acp.RequestPermissionRequest{ToolCall: acp.ToolCallUpdate{Name: acp.PatchSet(spoof)}}
		if matched, ok := matchOrbitBuiltinMCPTool(spoofReq, srv, nil); ok {
			t.Fatalf("spoofed tool name %q matched %q", spoof, matched)
		}
	}

	// Pi `approvals=yolo` is strictly single-turn:
	// 1. Unauthorized explicit mode=yolo or mode=full is rejected BEFORE SetConfigOption/Prompt.
	// 2. Authorized Turn 1 (full + explicitFull=true) applies approvals=yolo and auto-allows;
	//    follow-up Turn 2 on the SAME warm session omitting mode (explicitFull=false) MUST actively
	//    reset approvals=policy before Prompt and enforce human approval.
	catApprovals := acp.SessionConfigOptionCategory("_approvals")
	newPiOpts := func() []acp.SessionConfigOption {
		return []acp.SessionConfigOption{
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
	}
	ctx := context.Background()

	t.Run("unauthorized_pi_yolo_rejected_before_prompt", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			key  string
			val  string
		}{
			{"mode_yolo", "mode", "yolo"},
			{"approvals_yolo", "approvals", "yolo"},
			{"category_alias_approvals_yolo", "_approvals", "yolo"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				promptCalled := false
				drv := &stubAdapterDriver{sessionOpts: newPiOpts()}
				drv.onPrompt = func(_ context.Context, _ acp.SessionId, _, _ string) (acp.PromptResponse, error) {
					promptCalled = true
					return acp.PromptResponse{StopReason: acp.StopReasonEndTurn}, nil
				}
				r, err := New(ctx, Config{
					MachineID:  "test-node",
					DataDir:    t.TempDir(),
					SocketPath: "none",
					Drivers:    map[protocol.Adapter]AcpAdapterDriver{protocol.AdapterPi: drv},
				})
				if err != nil {
					t.Fatal(err)
				}
				if err := r.Start(ctx); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = r.Close(context.Background()) })

				attID := "att_pi_unauth_" + tc.name
				r.HandleDispatch(protocol.AttemptDispatchFrame{
					AttemptID:              attID,
					TaskID:                 "tsk_pi_unauth_" + tc.name,
					ProjectID:              protocol.ScratchProjectID,
					WBSessionID:            "ses_pi_unauth_" + tc.name,
					LeaseToken:             "tok_pi_unauth_" + tc.name,
					Adapter:                protocol.AdapterPi,
					DesiredConfig:          map[string]string{tc.key: tc.val},
					ExplicitFullPermission: false,
					Prompt:                 "must not run",
				})
				if err := r.WaitAttemptDone(ctx, attID); err != nil {
					t.Fatalf("wait attempt: %v", err)
				}
				if promptCalled || len(drv.setConfigCalls) != 0 {
					t.Fatalf("unauthorized Pi YOLO (%s=%s) must not call SetConfigOption or Prompt: prompt=%v calls=%+v", tc.key, tc.val, promptCalled, drv.setConfigCalls)
				}
				_, items, _ := r.outbox.ReadUnacked(ctx, attID, 0, 50)
				sawExpectedErr := false
				for _, it := range items {
					if it.FrameType == protocol.OutboxFrameState && it.Payload["state"] == string(protocol.AttemptFailed) {
						if detail, _ := it.Payload["errorDetail"].(string); detail == "pi YOLO requires explicit full permission for this turn" {
							sawExpectedErr = true
						}
					}
				}
				if !sawExpectedErr {
					t.Fatalf("expected pi YOLO permission error in outbox for %s=%s, got %+v", tc.key, tc.val, items)
				}
			})
		}
	})

	t.Run("pi_yolo_single_turn_resets_to_policy_on_warm_reuse", func(t *testing.T) {
		workDir := t.TempDir()
		turn := 0
		permTurn2 := make(chan struct{}, 1)
		drv := &stubAdapterDriver{sessionOpts: newPiOpts()}
		drv.onPrompt = func(pctx context.Context, sid acp.SessionId, _, _ string) (acp.PromptResponse, error) {
			turn++
			if turn == 1 {
				return askRunCommandPermission(t, drv, pctx, sid, "tc_pi_t1", "allow_once")
			}
			close(permTurn2)
			return askRunCommandPermission(t, drv, pctx, sid, "tc_pi_t2", "reject_once")
		}
		r, err := New(ctx, Config{
			MachineID:  "test-node",
			DataDir:    t.TempDir(),
			SocketPath: "none",
			Drivers:    map[protocol.Adapter]AcpAdapterDriver{protocol.AdapterPi: drv},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := r.Start(ctx); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = r.Close(context.Background()) })

		// Turn 1: authorized full -> sets approvals=yolo and auto-allows.
		r.HandleDispatch(protocol.AttemptDispatchFrame{
			AttemptID:              "att_pi_turn1",
			TaskID:                 "tsk_pi_warm",
			ProjectID:              protocol.ScratchProjectID,
			WBSessionID:            "ses_pi_warm",
			WorktreePath:           workDir,
			LeaseToken:             "tok_pi_1",
			Adapter:                protocol.AdapterPi,
			DesiredConfig:          map[string]string{"mode": "full"},
			ExplicitFullPermission: true,
			Prompt:                 "turn 1 yolo",
		})
		if err := r.WaitAttemptDone(ctx, "att_pi_turn1"); err != nil {
			t.Fatalf("wait turn 1: %v", err)
		}

		// Turn 2: reuse same warm session, omit mode & explicitFull=false -> MUST reset approvals=policy before Prompt!
		r.HandleDispatch(protocol.AttemptDispatchFrame{
			AttemptID:              "att_pi_turn2",
			TaskID:                 "tsk_pi_warm",
			ProjectID:              protocol.ScratchProjectID,
			WBSessionID:            "ses_pi_warm",
			WorktreePath:           workDir,
			ExpectedSessionCWD:     workDir,
			LeaseToken:             "tok_pi_2",
			Adapter:                protocol.AdapterPi,
			DesiredConfig:          nil,
			ExplicitFullPermission: false,
			Prompt:                 "turn 2 normal",
		})
		awaitHumanApprovalAndReject(t, ctx, r, permTurn2, "att_pi_turn2", "dec_pi_t2", "pi_turn2_reset")

		if len(drv.setConfigCalls) != 2 ||
			drv.setConfigCalls[0].id != "approvals" || drv.setConfigCalls[0].val != "yolo" ||
			drv.setConfigCalls[1].id != "approvals" || drv.setConfigCalls[1].val != "policy" {
			t.Fatalf("expected approvals sequence [yolo -> policy], got %+v", drv.setConfigCalls)
		}
	})
}

func TestHandleSessionUpdateEmitsToolCallUpdateEventKind(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	outbox, err := OpenLocalOutbox(ctx, t.TempDir()+"/outbox.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = outbox.Close() })

	r := &Runner{
		runCtx:       ctx,
		outbox:       outbox,
		coalescer:    NewChunkCoalescer(time.Minute, func(string, string, protocol.EventKind, string, ChunkMeta) {}),
		sessionOwner: map[acp.SessionId]string{},
		attempts:     map[string]*attemptContext{},
		drainingSIDs: map[acp.SessionId]bool{},
	}
	t.Cleanup(func() { r.coalescer.Close() })

	sid := acp.SessionId("sess_tc_kind")
	att := &attemptContext{
		dispatch: protocol.AttemptDispatchFrame{
			AttemptID:  "att_tc_kind",
			LeaseToken: "lease_tc_kind",
			Adapter:    protocol.AdapterAgy,
		},
		tracker: NewActiveSwarmTracker("att_tc_kind"),
	}
	r.sessionOwner[sid] = att.dispatch.AttemptID
	r.attempts[att.dispatch.AttemptID] = att

	if err := r.handleSessionUpdate(ctx, acp.SessionNotification{
		SessionId: sid,
		Update: acp.SessionUpdate{
			ToolCall: &acp.SessionUpdateToolCall{
				ToolCallId: "tc_late_upd",
				Kind:       acp.ToolKindRead,
				Title:      "README.md",
				Status:     acp.ToolCallStatusInProgress,
			},
		},
	}); err != nil {
		t.Fatalf("ToolCall update failed: %v", err)
	}
	if err := r.handleSessionUpdate(ctx, acp.SessionNotification{
		SessionId: sid,
		Update: acp.SessionUpdate{
			ToolCallUpdate: &acp.SessionToolCallUpdate{
				ToolCallId: "tc_late_upd",
				Status:     acp.PatchSet(acp.ToolCallStatusCompleted),
			},
		},
	}); err != nil {
		t.Fatalf("ToolCallUpdate failed: %v", err)
	}

	_, frames, err := outbox.ReadUnacked(ctx, att.dispatch.AttemptID, 0, 10)
	if err != nil {
		t.Fatalf("ReadUnacked: %v", err)
	}
	if len(frames) != 2 {
		t.Fatalf("expected 2 outbox frames, got %d", len(frames))
	}
	if frames[0].Payload["kind"] != string(protocol.EventACPToolCall) {
		t.Fatalf("frame 0 kind = %v, want %s", frames[0].Payload["kind"], protocol.EventACPToolCall)
	}
	if frames[1].Payload["kind"] != string(protocol.EventACPToolCallUpdate) {
		t.Fatalf("frame 1 kind = %v, want %s", frames[1].Payload["kind"], protocol.EventACPToolCallUpdate)
	}
}
