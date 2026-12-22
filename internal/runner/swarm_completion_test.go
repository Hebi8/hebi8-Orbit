package runner

import (
	"encoding/json"
	"testing"

	acp "github.com/coder/acp-go-sdk"
)

func TestActiveSwarmTrackerLateRawInputAndOutputAfterCompleted(t *testing.T) {
	t.Parallel()
	tr := NewActiveSwarmTracker("att_s3")

	// 1. ToolCall arrives as completed WITHOUT rawInput yet
	_ = tr.ObserveToolCall(&acp.SessionUpdateToolCall{
		ToolCallId: "tc-swarm-late",
		Name:       acp.Ptr("swarm"),
		Status:     acp.ToolCallStatusCompleted,
	})
	if tr.HasActiveWorkers() {
		t.Fatal("should have 0 active workers before rawInput arrives")
	}

	// 2. Late ToolCallUpdate delivers rawInput AFTER status=completed -> MUST still track worker!
	proj := tr.ObserveToolCallUpdate(&acp.SessionToolCallUpdate{
		ToolCallId: "tc-swarm-late",
		RawInput:   acp.PatchSet(json.RawMessage(`{"action":"add","name":"late-worker","brief":"work"}`)),
	})
	if !tr.HasActiveWorkers() || len(proj.Members) != 1 || proj.Members[0]["memberName"] != "late-worker" {
		t.Fatalf("late rawInput after completed was dropped! active=%v proj=%+v", tr.HasActiveWorkers(), proj)
	}

	// 3. Command tool completes first, then late rawOutput delivers non-zero exit_code -> MUST count nonZeroExit!
	_ = tr.ObserveToolCall(&acp.SessionUpdateToolCall{
		ToolCallId: "tc-cmd-late",
		Name:       acp.Ptr("run_command"),
		Status:     acp.ToolCallStatusCompleted,
	})
	_ = tr.ObserveToolCallUpdate(&acp.SessionToolCallUpdate{
		ToolCallId: "tc-cmd-late",
		RawOutput:  acp.PatchSet(json.RawMessage(`{"exit_code":2}`)),
	})
	_, _, _, nonZero := tr.Stats()
	_, unresNonZero := tr.UnresolvedCounts()
	if nonZero != 1 || unresNonZero != 1 {
		t.Fatalf("late rawOutput exit_code after completed was dropped! nonZero=%d unresNonZero=%d", nonZero, unresNonZero)
	}
}
