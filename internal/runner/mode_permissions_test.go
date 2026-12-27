package runner

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	acp "github.com/coder/acp-go-sdk"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

func TestExplicitFullPermissionAndAppliedModeMatrix(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	runCase := func(
		t *testing.T,
		name string,
		availModes []acp.SessionMode,
		desired map[string]string,
		explicitFull bool,
		wantAutoAllow bool,
	) {
		t.Helper()
		t.Run(name, func(t *testing.T) {
			permCalled := make(chan struct{}, 1)
			drv := &stubAdapterDriver{
				sessionModes: &acp.SessionModeState{
					CurrentModeId:  availModes[0].Id,
					AvailableModes: availModes,
				},
			}
			drv.onPrompt = func(pctx context.Context, sid acp.SessionId, _, _ string) (acp.PromptResponse, error) {
				close(permCalled)
				resp, err := drv.permHandler(pctx, acp.RequestPermissionRequest{
					SessionId: sid,
					ToolCall: acp.ToolCallUpdate{
						ToolCallId: "tc_perm_matrix",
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
				if wantAutoAllow {
					if resp.Outcome.Selected == nil || string(resp.Outcome.Selected.OptionId) != "allow_once" {
						t.Errorf("expected auto-allow allow_once, got %+v", resp.Outcome)
					}
				} else {
					if resp.Outcome.Selected == nil || string(resp.Outcome.Selected.OptionId) != "reject_once" {
						t.Errorf("expected human decision reject_once, got %+v", resp.Outcome)
					}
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

			attID := "att_matrix_" + name
			r.HandleDispatch(protocol.AttemptDispatchFrame{
				AttemptID:              attID,
				TaskID:                 "tsk_matrix_" + name,
				ProjectID:              protocol.ScratchProjectID,
				WBSessionID:            "ses_matrix_" + name,
				LeaseToken:             "tok_matrix_" + name,
				Adapter:                protocol.AdapterAgy,
				DesiredConfig:          desired,
				ExplicitFullPermission: explicitFull,
				Prompt:                 "run tool",
			})

			select {
			case <-permCalled:
			case <-time.After(3 * time.Second):
				t.Fatalf("timed out waiting for permission call")
			}

			if wantAutoAllow {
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
				return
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
						t.Fatalf("case %s MUST NOT auto-allow permission", name)
					}
				}
				if approvalID == "" {
					time.Sleep(25 * time.Millisecond)
				}
			}
			if approvalID == "" {
				t.Fatalf("case %s expected human approval_request", name)
			}
			r.HandleApprovalDecision(protocol.ApprovalDecisionPayload{
				ApprovalID:    approvalID,
				DecisionID:    "dec_" + name,
				AttemptID:     attID,
				OptionID:      "reject_once",
				PayloadSHA256: payloadSHA,
			})
			if err := r.WaitAttemptDone(ctx, attID); err != nil {
				t.Fatalf("wait human-approval attempt: %v", err)
			}
		})
	}

	// 1. Inherited mode=bypassPermissions without ExplicitFullPermission -> MUST require human approval
	runCase(t, "inherited_bypass_no_explicit",
		[]acp.SessionMode{{Id: "bypassPermissions", Name: "Full"}},
		map[string]string{"mode": "bypassPermissions"},
		false,
		false,
	)

	// 2. ExplicitFullPermission=true + mode=full, but bridge only supports auto (downgraded to auto) -> MUST require human approval
	runCase(t, "explicit_full_mapped_to_auto",
		[]acp.SessionMode{{Id: "default", Name: "Default"}, {Id: "auto", Name: "Auto"}},
		map[string]string{"mode": "full"},
		true,
		false,
	)

	// 3. ExplicitFullPermission=true + mode=full AND bridge actually applies bypassPermissions -> auto-allowed!
	runCase(t, "explicit_full_applied_bypass",
		[]acp.SessionMode{{Id: "default", Name: "Default"}, {Id: "bypassPermissions", Name: "Full"}},
		map[string]string{"mode": "full"},
		true,
		true,
	)
}

func TestMidTurnModeDowngradeRevokesAutoApprove(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	runDowngrade := func(t *testing.T, name string, sendDowngrade func(drv *stubAdapterDriver, sid acp.SessionId)) {
		t.Helper()
		t.Run(name, func(t *testing.T) {
			permCalled := make(chan struct{}, 1)
			drv := &stubAdapterDriver{
				sessionModes: &acp.SessionModeState{
					CurrentModeId: "default",
					AvailableModes: []acp.SessionMode{
						{Id: "default", Name: "Default"},
						{Id: "auto", Name: "Auto"},
						{Id: "bypassPermissions", Name: "Full"},
					},
				},
			}
			drv.onPrompt = func(pctx context.Context, sid acp.SessionId, _, _ string) (acp.PromptResponse, error) {
				// 1. Mid-turn ACP downgrades the session's active mode away from full/bypass
				sendDowngrade(drv, sid)

				// 2. Subsequent permission request MUST go to human approval (NOT auto-allowed!)
				close(permCalled)
				resp, err := drv.permHandler(pctx, acp.RequestPermissionRequest{
					SessionId: sid,
					ToolCall: acp.ToolCallUpdate{
						ToolCallId: "tc_after_downgrade",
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
					t.Errorf("expected human decision reject_once after mid-turn downgrade, got %+v", resp.Outcome)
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

			attID := "att_downgrade_" + name
			// Start turn with ExplicitFullPermission=true and mode=full (applied as bypassPermissions)
			r.HandleDispatch(protocol.AttemptDispatchFrame{
				AttemptID:              attID,
				TaskID:                 "tsk_downgrade_" + name,
				ProjectID:              protocol.ScratchProjectID,
				WBSessionID:            "ses_downgrade_" + name,
				LeaseToken:             "tok_downgrade_" + name,
				Adapter:                protocol.AdapterAgy,
				DesiredConfig:          map[string]string{"mode": "full"},
				ExplicitFullPermission: true,
				Prompt:                 "start full then downgrade",
			})

			select {
			case <-permCalled:
			case <-time.After(3 * time.Second):
				t.Fatalf("timed out waiting for post-downgrade permission request")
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
						t.Fatalf("case %s MUST NOT auto-allow after mid-turn downgrade", name)
					}
				}
				if approvalID == "" {
					time.Sleep(25 * time.Millisecond)
				}
			}
			if approvalID == "" {
				t.Fatalf("case %s expected human approval_request after downgrade", name)
			}
			r.HandleApprovalDecision(protocol.ApprovalDecisionPayload{
				ApprovalID:    approvalID,
				DecisionID:    "dec_down_" + name,
				AttemptID:     attID,
				OptionID:      "reject_once",
				PayloadSHA256: payloadSHA,
			})
			if err := r.WaitAttemptDone(ctx, attID); err != nil {
				t.Fatalf("wait attempt: %v", err)
			}
		})
	}

	runDowngrade(t, "current_mode_update", func(drv *stubAdapterDriver, sid acp.SessionId) {
		_ = drv.updateHandler(ctx, acp.SessionNotification{
			SessionId: sid,
			Update: acp.SessionUpdate{
				CurrentModeUpdate: &acp.SessionCurrentModeUpdate{
					CurrentModeId: "auto",
				},
			},
		})
	})

	runDowngrade(t, "config_option_update", func(drv *stubAdapterDriver, sid acp.SessionId) {
		cat := acp.SessionConfigOptionCategoryMode
		_ = drv.updateHandler(ctx, acp.SessionNotification{
			SessionId: sid,
			Update: acp.SessionUpdate{
				ConfigOptionUpdate: &acp.SessionConfigOptionUpdate{
					ConfigOptions: []acp.SessionConfigOption{
						{
							Select: &acp.SessionConfigOptionSelect{
								Id:           "mode",
								Category:     &cat,
								CurrentValue: "default",
							},
						},
					},
				},
			},
		})
	})

	// Case 3: ConfigOption-only session (no legacy sessionModes) starts in bypassPermissions, then receives
	// a ConfigOptionUpdate that REMOVES the mode option completely -> appliedMode MUST clear to "" so
	// subsequent session/request_permission goes to human approval!
	t.Run("config_option_update_removes_mode_clears_applied_mode", func(t *testing.T) {
		permCalled := make(chan struct{}, 1)
		catMode := acp.SessionConfigOptionCategoryMode
		catModel := acp.SessionConfigOptionCategoryModel
		drv := &stubAdapterDriver{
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
		drv.onPrompt = func(pctx context.Context, sid acp.SessionId, _, _ string) (acp.PromptResponse, error) {
			// Replace ConfigOptions with a list that contains NO mode option
			_ = drv.updateHandler(ctx, acp.SessionNotification{
				SessionId: sid,
				Update: acp.SessionUpdate{
					ConfigOptionUpdate: &acp.SessionConfigOptionUpdate{
						ConfigOptions: []acp.SessionConfigOption{
							{
								Select: &acp.SessionConfigOptionSelect{
									Id:           "model",
									Category:     &catModel,
									CurrentValue: "gpt-test",
								},
							},
						},
					},
				},
			})

			close(permCalled)
			resp, err := drv.permHandler(pctx, acp.RequestPermissionRequest{
				SessionId: sid,
				ToolCall: acp.ToolCallUpdate{
					ToolCallId: "tc_after_mode_removed",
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
				t.Errorf("expected human decision reject_once after mode removed from configOptions, got %+v", resp.Outcome)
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

		attID := "att_mode_removed"
		r.HandleDispatch(protocol.AttemptDispatchFrame{
			AttemptID:              attID,
			TaskID:                 "tsk_mode_removed",
			ProjectID:              protocol.ScratchProjectID,
			WBSessionID:            "ses_mode_removed",
			LeaseToken:             "tok_mode_removed",
			Adapter:                protocol.AdapterAgy,
			DesiredConfig:          map[string]string{"mode": "full"},
			ExplicitFullPermission: true,
			Prompt:                 "start full then remove mode option",
		})

		select {
		case <-permCalled:
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for permission request")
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
					t.Fatalf("MUST NOT auto-allow after config_option_update removed mode option")
				}
			}
			if approvalID == "" {
				time.Sleep(25 * time.Millisecond)
			}
		}
		if approvalID == "" {
			t.Fatalf("expected human approval_request after mode option was removed")
		}
		r.HandleApprovalDecision(protocol.ApprovalDecisionPayload{
			ApprovalID:    approvalID,
			DecisionID:    "dec_mode_removed",
			AttemptID:     attID,
			OptionID:      "reject_once",
			PayloadSHA256: payloadSHA,
		})
		if err := r.WaitAttemptDone(ctx, attID); err != nil {
			t.Fatalf("wait attempt: %v", err)
		}
	})
}

func TestReadOnlyModeBusSayPermissionAutoAllow(t *testing.T) {
	t.Parallel()
	const srv = "orbit88aa11bb"

	cases := []struct {
		name    string
		req     acp.RequestPermissionRequest
		tracked *trackedToolCallMCP
		want    bool
	}{
		{
			name: "namespaced_user",
			req: acp.RequestPermissionRequest{ToolCall: acp.ToolCallUpdate{
				Name:     acp.PatchSet("mcp_" + srv + "_bus_say"),
				RawInput: acp.PatchSet(json.RawMessage(`{"to":"user","body":"draft plan"}`)),
			}},
			want: true,
		},
		{
			name: "namespaced_parent_case_trimmed",
			req: acp.RequestPermissionRequest{ToolCall: acp.ToolCallUpdate{
				Name:     acp.PatchSet("mcp__" + srv + "__bus_say"),
				RawInput: acp.PatchSet(json.RawMessage(`{"to":" @PARENT ","body":"clarify"}`)),
			}},
			want: true,
		},
		{
			name: "lazy_call_mcp_tool_root",
			req: acp.RequestPermissionRequest{ToolCall: acp.ToolCallUpdate{
				Name:     acp.PatchSet("call_mcp_tool"),
				RawInput: acp.PatchSet(json.RawMessage(`{"ServerName":"` + srv + `","ToolName":"bus_say","Arguments":{"to":"@root","body":"escalate"}}`)),
			}},
			want: true,
		},
		{
			name: "codex_nameless_tracked_user",
			req: acp.RequestPermissionRequest{
				Meta: acp.Meta{"is_mcp_tool_approval": json.RawMessage("true")},
				ToolCall: acp.ToolCallUpdate{
					ToolCallId: "tc_codex_say",
					Kind:       acp.PatchSet(acp.ToolKindExecute),
				},
			},
			tracked: &trackedToolCallMCP{
				Kind:          acp.ToolKindExecute,
				RawInput:      json.RawMessage(`{"server":"` + srv + `","tool":"bus_say","arguments":{"to":"user","body":"hello"}}`),
				IsMCPToolCall: true,
			},
			want: true,
		},
		{
			name: "namespaced_cross_task_blocked",
			req: acp.RequestPermissionRequest{ToolCall: acp.ToolCallUpdate{
				Name:     acp.PatchSet("mcp_" + srv + "_bus_say"),
				RawInput: acp.PatchSet(json.RawMessage(`{"to":"tsk_other","body":"ping"}`)),
			}},
			want: false,
		},
		{
			name: "lazy_fanout_blocked",
			req: acp.RequestPermissionRequest{ToolCall: acp.ToolCallUpdate{
				Name:     acp.PatchSet("call_mcp_tool"),
				RawInput: acp.PatchSet(json.RawMessage(`{"ServerName":"` + srv + `","ToolName":"bus_say","Arguments":{"to":"@all","body":"wake"}}`)),
			}},
			want: false,
		},
		{
			name: "codex_nameless_fanout_blocked",
			req: acp.RequestPermissionRequest{
				Meta: acp.Meta{"is_mcp_tool_approval": json.RawMessage("true")},
				ToolCall: acp.ToolCallUpdate{
					ToolCallId: "tc_codex_fanout",
					Kind:       acp.PatchSet(acp.ToolKindExecute),
				},
			},
			tracked: &trackedToolCallMCP{
				Kind:          acp.ToolKindExecute,
				RawInput:      json.RawMessage(`{"server":"` + srv + `","tool":"bus_say","arguments":{"to":"@proj:demo","body":"hi"}}`),
				IsMCPToolCall: true,
			},
			want: false,
		},
		{
			name: "missing_raw_input_blocked",
			req: acp.RequestPermissionRequest{ToolCall: acp.ToolCallUpdate{
				Name: acp.PatchSet("mcp_" + srv + "_bus_say"),
			}},
			want: false,
		},
		{
			name: "duplicate_case_variant_to_blocked",
			req: acp.RequestPermissionRequest{ToolCall: acp.ToolCallUpdate{
				Name:     acp.PatchSet("mcp_" + srv + "_bus_say"),
				RawInput: acp.PatchSet(json.RawMessage(`{"to":"user","To":"@all","body":"spoof"}`)),
			}},
			want: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			matched, ok := matchOrbitBuiltinMCPTool(tc.req, srv, tc.tracked)
			if !ok || matched != "bus_say" {
				t.Fatalf("expected matchOrbitBuiltinMCPTool=bus_say, got (%q, %v)", matched, ok)
			}
			got := isReadOnlyBusSayPermissionRequest(tc.req, tc.tracked)
			if got != tc.want {
				t.Fatalf("isReadOnlyBusSayPermissionRequest=%v, want %v", got, tc.want)
			}
		})
	}
}
