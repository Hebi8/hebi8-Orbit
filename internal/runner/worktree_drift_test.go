package runner_test

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	acp "github.com/coder/acp-go-sdk"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/runner"
)

func TestDriftedWorktreeCreatesCleanWorktreeAtInputDeliverySHA(t *testing.T) {
	env := newTestEnv(t)
	drv := NewFakeAcpDriver()
	var runRef *runner.Runner
	var curAttID atomic.Value
	var turn int32

	drv.OnPrompt = func(ctx context.Context, d *FakeAcpDriver, sid acp.SessionId, promptText string) (acp.PromptResponse, error) {
		n := atomic.AddInt32(&turn, 1)
		id := curAttID.Load().(string)
		d.mu.Lock()
		wtPath := d.sessionCWD[sid]
		d.mu.Unlock()
		if n == 1 {
			_ = os.WriteFile(filepath.Join(wtPath, "app.go"), []byte("package main\n// turn1 frozen\nfunc main() {}\n"), 0o644)
			_, _ = runRef.HandleLocalDeliver(context.Background(), runner.LocalDeliverRequest{
				AttemptID: id, Summary: "T1", Final: true,
			})
			return acp.PromptResponse{StopReason: acp.StopReasonEndTurn}, nil
		}
		// Turn 2: verify app.go in the session's ACTUAL CWD matches frozen T1 (NOT drifted post-delivery edit!)
		b, _ := os.ReadFile(filepath.Join(wtPath, "app.go"))
		if !strings.Contains(string(b), "turn1 frozen") || strings.Contains(string(b), "DRIFTED_MUTATION") {
			t.Errorf("Turn 2 saw drifted worktree instead of frozen InputDelivery! cwd=%s content=%q", wtPath, string(b))
		}
		_ = os.WriteFile(filepath.Join(wtPath, "app.go"), []byte("package main\n// turn2 clean\nfunc main() {}\n"), 0o644)
		_, _ = runRef.HandleLocalDeliver(context.Background(), runner.LocalDeliverRequest{
			AttemptID: id, Summary: "T2", Final: true,
		})
		return acp.PromptResponse{StopReason: acp.StopReasonEndTurn}, nil
	}

	runRef = env.startRunner("hub-node", "", "", drv, nil)
	_, raw := env.apiReq(http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{Goal: "b14 drift"}, nil)
	var cr protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &cr)
	curAttID.Store(cr.Attempt.AttemptID)

	eventually(t, 3*time.Second, func() bool {
		rec, err := env.st.GetAttemptRecord(context.Background(), cr.Attempt.AttemptID)
		return err == nil && rec.State == protocol.AttemptSucceeded
	}, "turn 1 did not finish")
	att1Rec, _ := env.st.GetAttemptRecord(context.Background(), cr.Attempt.AttemptID)

	// Drift the old worktree AFTER Turn 1 froze its delivery!
	if err := os.WriteFile(filepath.Join(att1Rec.WorktreePath, "app.go"), []byte("package main\n// DRIFTED_MUTATION\nfunc main() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Trigger Turn 2 -> PrepareWorktree MUST preserve drifted dir AND spawn a fresh clean worktree at T1 SHA!
	_, rawF2 := env.apiReq(http.MethodPost, "/api/tasks/"+cr.Task.TaskID+"/followup", protocol.FollowupTaskRequest{
		Message: "continue cleanly", Mode: protocol.FollowupModeQueue,
	}, nil)
	var f2 protocol.FollowupTaskResponse
	_ = json.Unmarshal(rawF2, &f2)
	curAttID.Store(f2.Attempt.AttemptID)

	eventually(t, 3*time.Second, func() bool {
		rec, err := env.st.GetAttemptRecord(context.Background(), f2.Attempt.AttemptID)
		return err == nil && rec.State == protocol.AttemptSucceeded
	}, "turn 2 did not succeed")
	att2Rec, _ := env.st.GetAttemptRecord(context.Background(), f2.Attempt.AttemptID)
	if att2Rec.WorktreePath == att1Rec.WorktreePath {
		t.Fatalf("expected fresh clean worktree on drifted reuse, got same path %s", att2Rec.WorktreePath)
	}
	// Original drifted directory must remain untouched!
	origBytes, _ := os.ReadFile(filepath.Join(att1Rec.WorktreePath, "app.go"))
	if !strings.Contains(string(origBytes), "DRIFTED_MUTATION") {
		t.Fatalf("original drifted directory was unexpectedly modified")
	}
}
