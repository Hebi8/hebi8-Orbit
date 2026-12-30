package runner_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	acp "github.com/coder/acp-go-sdk"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/runner"
	"github.com/Hebi8/hebi8-Orbit/internal/testutil"
)

func TestRunner_NonZeroExitSucceedsWhileToolRejectionStillNeedsVerification(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tmp := testutil.TempDir(t)

	drv := NewFakeAcpDriver()
	drv.OnPrompt = func(pctx context.Context, d *FakeAcpDriver, sid acp.SessionId, promptText string) (acp.PromptResponse, error) {
		switch promptText {
		case "grep-exit-1":
			_ = d.EmitUpdate(pctx, sid, acp.SessionUpdate{
				ToolCallUpdate: &acp.SessionToolCallUpdate{
					ToolCallId: "tc_grep_1",
					Status:     acp.PatchSet(acp.ToolCallStatusCompleted),
					RawOutput:  acp.PatchSet(json.RawMessage(`{"exit_code":1,"stderr":"no matches"}`)),
				},
			})
			return acp.PromptResponse{StopReason: acp.StopReasonEndTurn}, nil

		case "rejected-perm":
			_, _ = d.AskPermission(pctx, acp.RequestPermissionRequest{
				SessionId: sid,
				ToolCall: acp.ToolCallUpdate{
					ToolCallId: "tc_danger_1",
				},
				Options: []acp.PermissionOption{
					{OptionId: "allow_once", Name: "Allow", Kind: acp.PermissionOptionKindAllowOnce},
					{OptionId: "reject_once", Name: "Reject", Kind: acp.PermissionOptionKindRejectOnce},
				},
			})
			return acp.PromptResponse{StopReason: acp.StopReasonEndTurn}, nil
		}
		return acp.PromptResponse{StopReason: acp.StopReasonEndTurn}, nil
	}

	r, err := runner.New(ctx, runner.Config{
		MachineID: "hub-node",
		DataDir:   tmp,
		Driver:    drv,
		PermissionPolicy: func(attWorktree string, desiredMode string, req acp.RequestPermissionRequest) (string, bool) {
			return "", false // force human approval so we can inject reject_once
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close(context.Background()) }()

	// Case 1: Non-zero exit code on normal end_turn MUST succeed cleanly without sessionLocked.
	r.HandleDispatch(protocol.AttemptDispatchFrame{
		AttemptID:   "att_nonzero_ok",
		TaskID:      "tsk_nonzero_ok",
		ProjectID:   protocol.ScratchProjectID,
		LeaseToken:  "lease_nz_1",
		Adapter:     protocol.AdapterAgy,
		WBSessionID: "ses_nz_1",
		Prompt:      "grep-exit-1",
	})
	if err := r.WaitAttemptDone(ctx, "att_nonzero_ok"); err != nil {
		t.Fatal(err)
	}
	_, items1, err := r.Outbox().ReadUnacked(ctx, "att_nonzero_ok", 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	var fin1 *protocol.OutboxItem
	for i := range items1 {
		if items1[i].FrameType == protocol.OutboxFrameState {
			st, _ := items1[i].Payload["state"].(string)
			if !protocol.IsActiveAttemptState(protocol.AttemptState(st)) {
				fin1 = &items1[i]
			}
		}
	}
	if fin1 == nil {
		t.Fatalf("missing terminal state frame for att_nonzero_ok")
	}
	if fin1.Payload["state"] != string(protocol.AttemptSucceeded) {
		t.Fatalf("expected non-zero exit on end_turn to settle as succeeded, got state=%v payload=%+v", fin1.Payload["state"], fin1.Payload)
	}
	if locked, _ := fin1.Payload["sessionLocked"].(bool); locked {
		t.Fatalf("expected sessionLocked=false for non-zero shell exit, got true")
	}
	if nz, _ := fin1.Payload["nonZeroExitCount"].(float64); nz < 1 {
		t.Fatalf("expected nonZeroExitCount telemetry >= 1, got %v", fin1.Payload["nonZeroExitCount"])
	}

	// Case 2: Explicit tool permission rejection MUST still settle as needs_verification (UNRESOLVED_TOOL_FAILURE).
	r.HandleDispatch(protocol.AttemptDispatchFrame{
		AttemptID:   "att_reject_nv",
		TaskID:      "tsk_reject_nv",
		ProjectID:   protocol.ScratchProjectID,
		LeaseToken:  "lease_rej_1",
		Adapter:     protocol.AdapterAgy,
		WBSessionID: "ses_rej_1",
		Prompt:      "rejected-perm",
	})

	// Wait for approval_request in outbox, then deliver reject_once decision.
	var aprID, payloadSHA string
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && aprID == "" {
		_, items, _ := r.Outbox().ReadUnacked(ctx, "att_reject_nv", 0, 50)
		for _, it := range items {
			if it.FrameType == protocol.OutboxFrameApprovalRequest {
				aprID, _ = it.Payload["approvalId"].(string)
				payloadSHA, _ = it.Payload["payloadSha256"].(string)
				break
			}
		}
		if aprID == "" {
			time.Sleep(25 * time.Millisecond)
		}
	}
	if aprID == "" {
		t.Fatal("timed out waiting for approval_request")
	}
	r.HandleApprovalDecision(protocol.ApprovalDecisionPayload{
		ApprovalID:    aprID,
		DecisionID:    "dec_rej_1",
		AttemptID:     "att_reject_nv",
		PayloadSHA256: payloadSHA,
		OptionID:      "reject_once",
		DecidedBy:     "human",
	})

	if err := r.WaitAttemptDone(ctx, "att_reject_nv"); err != nil {
		t.Fatal(err)
	}
	_, items2, err := r.Outbox().ReadUnacked(ctx, "att_reject_nv", 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	var fin2 *protocol.OutboxItem
	for i := range items2 {
		if items2[i].FrameType == protocol.OutboxFrameState {
			st, _ := items2[i].Payload["state"].(string)
			if !protocol.IsActiveAttemptState(protocol.AttemptState(st)) {
				fin2 = &items2[i]
			}
		}
	}
	if fin2 == nil {
		t.Fatalf("missing terminal state frame for att_reject_nv")
	}
	if fin2.Payload["state"] != string(protocol.AttemptNeedsVerification) || fin2.Payload["errorCode"] != "UNRESOLVED_TOOL_FAILURE" {
		t.Fatalf("expected explicit rejection to settle as needs_verification/UNRESOLVED_TOOL_FAILURE, got %+v", fin2.Payload)
	}
}

func TestRunner_AgyQuotaTerminalStep(t *testing.T) {
	t.Parallel()
	const banner = "⚠ Individual quota reached. Please upgrade your subscription to increase your limits. Resets in 41m18s."
	msg := func(id acp.MessageId, text string) acp.SessionUpdate {
		u := acp.UpdateAgentMessageText(text)
		u.AgentMessageChunk.MessageId = &id
		return u
	}
	warning := msg("step-1", "\n"+banner+"\n")
	for _, tc := range []struct {
		name    string
		prompt  string
		adapter protocol.Adapter
		stop    acp.StopReason
		updates []acp.SessionUpdate
		quota   bool
	}{
		{"split", "check status", protocol.AdapterAgy, acp.StopReasonEndTurn, []acp.SessionUpdate{msg("step-0", "progress"), msg("step-1", "\n"+banner[:15]), msg("step-1", banner[15:]+"\n")}, true},
		{"split_empty_id", "check status", protocol.AdapterAgy, acp.StopReasonEndTurn, []acp.SessionUpdate{msg("", banner[:15]), msg("", banner[15:])}, true},
		{"id_to_empty", "check status", protocol.AdapterAgy, acp.StopReasonEndTurn, []acp.SessionUpdate{msg("step-0", "progress"), msg("", "\n"+banner+"\n")}, true},
		{"later_image", "check status", protocol.AdapterAgy, acp.StopReasonEndTurn, []acp.SessionUpdate{warning, acp.UpdateAgentMessage(acp.ImageBlock("AA==", "image/png"))}, false},
		{"compact_quota", "/compact", protocol.AdapterAgy, acp.StopReasonEndTurn, []acp.SessionUpdate{warning}, true},
		{"empty_stop", "check status", protocol.AdapterAgy, "", []acp.SessionUpdate{warning}, true},
		{"report", "check status", protocol.AdapterAgy, acp.StopReasonEndTurn, []acp.SessionUpdate{warning, msg("step-1", "This was the prior warning.")}, false},
		{"long_report", "check status", protocol.AdapterAgy, acp.StopReasonEndTurn, []acp.SessionUpdate{msg("step-1", banner+strings.Repeat(" ", 700)+"\nReport")}, false},
		{"later_message", "check status", protocol.AdapterAgy, acp.StopReasonEndTurn, []acp.SessionUpdate{warning, msg("step-2", "Done")}, false},
		{"later_thought", "check status", protocol.AdapterAgy, acp.StopReasonEndTurn, []acp.SessionUpdate{warning, acp.UpdateAgentThoughtText("checking")}, false},
		{"later_tool", "check status", protocol.AdapterAgy, acp.StopReasonEndTurn, []acp.SessionUpdate{warning, {ToolCallUpdate: &acp.SessionToolCallUpdate{ToolCallId: "tc_1", Status: acp.PatchSet(acp.ToolCallStatusCompleted)}}}, false},
		{"codex", "check status", protocol.AdapterCodex, acp.StopReasonEndTurn, []acp.SessionUpdate{warning}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			drv := NewFakeAcpDriver()
			drv.OnPrompt = func(ctx context.Context, d *FakeAcpDriver, sid acp.SessionId, _ string) (acp.PromptResponse, error) {
				for _, update := range tc.updates {
					if err := d.EmitUpdate(ctx, sid, update); err != nil {
						return acp.PromptResponse{}, err
					}
				}
				return acp.PromptResponse{StopReason: tc.stop}, nil
			}
			r, err := runner.New(ctx, runner.Config{
				MachineID: "hub-node", DataDir: testutil.TempDir(t), Driver: drv, SupportedAdapters: []protocol.Adapter{tc.adapter},
			})
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close(context.Background())
			if err := r.Start(ctx); err != nil {
				t.Fatal(err)
			}
			r.HandleDispatch(protocol.AttemptDispatchFrame{
				AttemptID: "att_quota", TaskID: "tsk_quota", ProjectID: protocol.ScratchProjectID, LeaseToken: "lease_quota",
				Adapter: tc.adapter, WBSessionID: "ses_quota", Prompt: tc.prompt,
			})
			if err := r.WaitAttemptDone(ctx, "att_quota"); err != nil {
				t.Fatal(err)
			}
			_, items, err := r.Outbox().ReadUnacked(ctx, "att_quota", 0, 100)
			if err != nil {
				t.Fatal(err)
			}
			var final map[string]any
			var compactDone bool
			for _, item := range items {
				if item.FrameType == protocol.OutboxFrameState {
					final = item.Payload
				}
				if item.FrameType == protocol.OutboxFrameEvents && item.Payload["kind"] == string(protocol.EventACPCompactDone) {
					compactDone = true
					payload, _ := item.Payload["payload"].(map[string]any)
					if payload["status"] != "failed" {
						t.Fatalf("expected failed compact, got %v", payload)
					}
				}
			}
			if compactDone != (tc.prompt == "/compact") {
				t.Fatalf("prompt %q: compact event present=%v", tc.prompt, compactDone)
			}
			if tc.quota {
				if final["state"] != string(protocol.AttemptFailed) || final["errorCode"] != "QUOTA_EXHAUSTED" || final["errorDetail"] != banner || final["stopReason"] != string(tc.stop) {
					t.Fatalf("expected quota failure, got %v", final)
				}
			} else if final["state"] != string(protocol.AttemptSucceeded) {
				t.Fatalf("expected success, got %v", final)
			}
		})
	}
}
