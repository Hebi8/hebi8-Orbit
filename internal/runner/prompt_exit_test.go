package runner_test

import (
	"encoding/json"
	"testing"

	acp "github.com/coder/acp-go-sdk"

	"github.com/Hebi8/hebi8-Orbit/internal/runner"
)

func TestUnrelatedCommandExitZeroDoesNotClearFailedTest(t *testing.T) {
	t.Parallel()
	tr := runner.NewActiveSwarmTracker("att_cmd_scope")
	tr.ObserveToolCall(&acp.SessionUpdateToolCall{
		ToolCallId: "tc-test-fail", Name: acp.Ptr("run_command"), Status: acp.ToolCallStatusCompleted,
		RawInput: json.RawMessage(`{"command":"go test ./..."}`), RawOutput: json.RawMessage(`{"exit_code":1}`),
	})
	// Unrelated command exits 0 -> MUST NOT clear failed `go test`!
	tr.ObserveToolCall(&acp.SessionUpdateToolCall{
		ToolCallId: "tc-ls-ok", Name: acp.Ptr("run_command"), Status: acp.ToolCallStatusCompleted,
		RawInput: json.RawMessage(`{"command":"ls -la"}`), RawOutput: json.RawMessage(`{"exit_code":0}`),
	})
	_, unres := tr.UnresolvedCounts()
	if unres != 1 {
		t.Fatalf("unrelated exit-0 command cleared failed go test! unresolvedNonZero=%d", unres)
	}
	// Matching `go test` exiting 0 clears it cleanly.
	tr.ObserveToolCall(&acp.SessionUpdateToolCall{
		ToolCallId: "tc-test-pass", Name: acp.Ptr("run_command"), Status: acp.ToolCallStatusCompleted,
		RawInput: json.RawMessage(`{"command":"go test ./internal/runner"}`), RawOutput: json.RawMessage(`{"exit_code":0}`),
	})
	_, unres = tr.UnresolvedCounts()
	if unres != 0 {
		t.Fatalf("expected matching go test exit-0 to clear failure, got unresolvedNonZero=%d", unres)
	}
}
