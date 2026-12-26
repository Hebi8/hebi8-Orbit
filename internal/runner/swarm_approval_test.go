package runner_test

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	acp "github.com/coder/acp-go-sdk"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

// ============================================================================
// B7: Swarm idle timer pauses during waiting_approval & re-arms after resume
// ============================================================================
func TestSwarmIdleTimerRearmsAfterWaitingApproval(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	drv := NewFakeAcpDriver()

	sidCh := make(chan acp.SessionId, 1)
	drv.OnPrompt = func(ctx context.Context, d *FakeAcpDriver, sid acp.SessionId, promptText string) (acp.PromptResponse, error) {
		_ = d.EmitUpdate(ctx, sid, acp.SessionUpdate{
			ToolCall: &acp.SessionUpdateToolCall{
				ToolCallId: "tc-b7-swarm",
				Name:       acp.Ptr("swarm"),
				Status:     acp.ToolCallStatusCompleted,
				RawInput:   json.RawMessage(`{"action":"add","name":"w-b7"}`),
			},
		})
		sidCh <- sid
		return acp.PromptResponse{StopReason: acp.StopReasonEndTurn}, nil
	}

	env.startRunner("hub-node", "", "", drv, nil)
	_, raw := env.apiReq(http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Goal:               "swarm idle rearm",
		SwarmIdleTimeoutMs: 220,
		Config:             map[string]string{"mode": "default"},
	}, nil)
	var cr protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &cr)
	sid := <-sidCh

	eventually(t, 3*time.Second, func() bool {
		rec, err := env.st.GetAttemptRecord(context.Background(), cr.Attempt.AttemptID)
		return err == nil && rec.State == protocol.AttemptSwarmMonitoring
	}, "did not enter swarm_monitoring")

	// Trigger unsolicited permission request while in swarm_monitoring -> transitions to waiting_approval & PAUSES idle timer!
	go func() {
		_, _ = drv.AskPermission(context.Background(), acp.RequestPermissionRequest{
			SessionId: sid,
			ToolCall:  acp.ToolCallUpdate{ToolCallId: "tc-b7-perm", Name: acp.PatchSet("run_command")},
			Options:   []acp.PermissionOption{{OptionId: "allow_once", Name: "Allow", Kind: acp.PermissionOptionKindAllowOnce}},
		})
	}()

	var ap protocol.ApprovalView
	eventually(t, 3*time.Second, func() bool {
		list, _ := env.st.ListApprovals(context.Background(), protocol.ApprovalPending)
		if len(list) == 1 {
			ap = list[0]
			return true
		}
		return false
	}, "approval did not reach pending during swarm_monitoring")

	// Wait LONGER than SwarmIdleTimeoutMs (320ms > 220ms) while waiting_approval -> MUST NOT time out!
	time.Sleep(320 * time.Millisecond)
	recMid, _ := env.st.GetAttemptRecord(context.Background(), cr.Attempt.AttemptID)
	if recMid.State != protocol.AttemptWaitingApproval {
		t.Fatalf("swarm idle timer fired prematurely during waiting_approval! state=%s", recMid.State)
	}

	// Approve -> resumes swarm_monitoring and RE-ARMS swarm_idle_timeout -> fires quiet_timeout cleanly!
	env.apiReq(http.MethodPost, "/api/approvals/"+ap.ApprovalID+"/decide", protocol.DecideApprovalRequest{
		OptionID: "allow_once", ExpectedAttemptID: cr.Attempt.AttemptID, ExpectedPayloadSHA256: ap.PayloadSHA256,
	}, nil)

	eventually(t, 3*time.Second, func() bool {
		rec, err := env.st.GetAttemptRecord(context.Background(), cr.Attempt.AttemptID)
		return err == nil && rec.State == protocol.AttemptNeedsVerification &&
			rec.CompletionSource != nil && *rec.CompletionSource == protocol.CompletionQuietTimeout
	}, "swarm idle timer was NOT re-armed after resuming from waiting_approval!")
}
