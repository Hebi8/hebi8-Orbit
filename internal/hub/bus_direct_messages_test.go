package hub_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

func TestDirectMessageNullMetadataAndChildCompletion(t *testing.T) {
	t.Parallel()
	env, col, parent, child := setupParentAndChild(t)
	// Explicit meta: null in bus-say MUST NOT panic in mergeAuthoritativeBusMeta.
	code, raw := env.doRunnerDelegate(t, "bus-say", map[string]any{
		"callerTaskId":    child.TaskID,
		"callerAttemptId": child.AttemptID,
		"to":              "@parent",
		"body":            "Null meta resilience check",
		"meta":            nil,
	})
	if code != http.StatusOK {
		t.Fatalf("bus-say with meta:null failed = %d: %s", code, string(raw))
	}
	// Consume that message mid-turn via bus-read so turn_end_unread does not create a stray wake ticket on A.
	code, raw = env.doRunnerDelegate(t, "bus-read", map[string]any{
		"callerTaskId":    parent.TaskID,
		"callerAttemptId": parent.AttemptID,
	})
	if code != http.StatusOK || !strings.Contains(string(raw), "Null meta resilience check") {
		t.Fatalf("bus-read null-meta message = %d: %s", code, string(raw))
	}
	finishAttemptWithReply(t, env, child, "prov_c_1", "child done", protocol.AttemptSucceeded)
	finishAttemptWithReply(t, env, parent, "prov_a_1", "turn 1 done", protocol.AttemptSucceeded)
	// Drain child completion followup on A.
	dfAChild := col.waitTask(t, parent.TaskID, 5*time.Second)
	finishAttemptWithReply(t, env, dfAChild, "prov_a_1", "ack child", protocol.AttemptSucceeded)
}

func TestClaimCheckReadDoesNotRepeatHopOrWake(t *testing.T) {
	t.Parallel()
	env, _, parent, child := setupParentAndChild(t)
	ctx := context.Background()
	// bus_read historical msg_id MUST NOT re-raise auto_hop_count; bus_wake receipt suppresses duplicate unread read!
	if err := env.st.RaiseTaskAutoHopCount(ctx, child.TaskID, 3, "trc_r2_hop"); err != nil {
		t.Fatalf("RaiseTaskAutoHopCount: %v", err)
	}
	code, raw := env.doRunnerDelegate(t, "bus-say", map[string]any{
		"callerTaskId":    child.TaskID,
		"callerAttemptId": child.AttemptID,
		"to":              "@parent",
		"body":            "High-hop msg for R2 #5",
	})
	if code != http.StatusOK {
		t.Fatalf("bus-say hop4 = %d: %s", code, string(raw))
	}
	var sayHopResp struct {
		Message struct {
			MsgID string `json:"msg_id"`
		} `json:"message"`
	}
	_ = json.Unmarshal(raw, &sayHopResp)

	// Read once while A is running (parent) -> marks unread->read (marked_read_ids includes MsgID) -> A hop becomes 4.
	code, raw = env.doRunnerDelegate(t, "bus-read", map[string]any{
		"callerTaskId":    parent.TaskID,
		"callerAttemptId": parent.AttemptID,
	})
	if code != http.StatusOK {
		t.Fatalf("bus-read #1 = %d: %s", code, string(raw))
	}
	bctx1, _ := env.st.GetTaskBusContext(ctx, parent.TaskID)
	if bctx1.AutoHopCount != 4 {
		t.Fatalf("expected taskA auto_hop_count=4 after first unread read, got %d", bctx1.AutoHopCount)
	}

	// Simulate human reset of taskA's auto_hop_count to 0, then re-read SAME historical msg_id via Claim Check!
	if _, err := env.st.WriteDB().ExecContext(ctx, `UPDATE tasks SET auto_hop_count = 0 WHERE task_id = ?`, parent.TaskID); err != nil {
		t.Fatalf("reset hop: %v", err)
	}
	code, raw = env.doRunnerDelegate(t, "bus-read", map[string]any{
		"callerTaskId":    parent.TaskID,
		"callerAttemptId": parent.AttemptID,
		"msg_id":          sayHopResp.Message.MsgID,
	})
	if code != http.StatusOK {
		t.Fatalf("bus-read historical msg_id = %d: %s", code, string(raw))
	}
	bctx2, _ := env.st.GetTaskBusContext(ctx, parent.TaskID)
	if bctx2.AutoHopCount != 0 {
		t.Fatalf("historical bus_read(msg_id) MUST NOT re-raise auto_hop_count, got %d", bctx2.AutoHopCount)
	}

	// Simulate AckWakeSubset transient failure: send unread msg M2 to A, record it in pa_action_receipts(action='bus_wake'),
	// then call default bus-read -> M2 MUST NOT be returned as duplicate unread, while explicit bus_read(msg_id=M2) works!
	code, raw = env.doRunnerDelegate(t, "bus-say", map[string]any{
		"callerTaskId":    child.TaskID,
		"callerAttemptId": child.AttemptID,
		"to":              "@parent",
		"body":            "Already delivered by wake receipt",
	})
	if code != http.StatusOK {
		t.Fatalf("bus-say M2 = %d: %s", code, string(raw))
	}
	var sayM2 struct {
		Message struct {
			MsgID string `json:"msg_id"`
		} `json:"message"`
	}
	_ = json.Unmarshal(raw, &sayM2)
	rcptJSON, _ := json.Marshal(map[string]any{
		"ticketId":       "tkt_fake_ack_fail",
		"taskId":         parent.TaskID,
		"consumedMsgIds": []string{sayM2.Message.MsgID},
		"hasExplicitSet": true,
	})
	if _, err := env.st.WriteDB().ExecContext(ctx, `
		INSERT INTO pa_action_receipts (idempotency_key, action, param_hash, result_json, created_at)
		VALUES (?, 'bus_wake', ?, ?, ?)
	`, "bus_wake:tkt_fake_ack_fail", parent.AttemptID, string(rcptJSON), time.Now().UnixMilli()); err != nil {
		t.Fatalf("insert synthetic bus_wake receipt: %v", err)
	}
	code, raw = env.doRunnerDelegate(t, "bus-read", map[string]any{
		"callerTaskId":    parent.TaskID,
		"callerAttemptId": parent.AttemptID,
	})
	if code != http.StatusOK {
		t.Fatalf("bus-read default = %d: %s", code, string(raw))
	}
	if strings.Contains(string(raw), "Already delivered by wake receipt") {
		t.Fatalf("expected default bus_read to suppress message already committed in bus_wake receipt, got: %s", string(raw))
	}
	code, raw = env.doRunnerDelegate(t, "bus-read", map[string]any{
		"callerTaskId":    parent.TaskID,
		"callerAttemptId": parent.AttemptID,
		"msg_id":          sayM2.Message.MsgID,
	})
	if code != http.StatusOK || !strings.Contains(string(raw), "Already delivered by wake receipt") {
		t.Fatalf("expected explicit Claim Check bus_read(msg_id) to still return full body, got %d: %s", code, string(raw))
	}
}
