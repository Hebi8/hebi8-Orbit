package runner_test

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	acp "github.com/coder/acp-go-sdk"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/runner"
)

// ============================================================================
// R1: Swarm unsolicited tail frames + active followup queue/fork + quiet timeout
// ============================================================================
func TestSwarmOwnershipQueueForkAndTimeout(t *testing.T) {
	t.Parallel()
	t.Run("SwarmMonitoringUnsolicitedFramesQueueAndExplicitDeliver", func(t *testing.T) {
		t.Parallel()
		env := newTestEnv(t)
		drv := NewFakeAcpDriver()

		var att1SID acp.SessionId
		prompt1Entered := make(chan acp.SessionId, 1)
		prompt2Seen := make(chan string, 1)
		var promptCount atomic.Int32

		drv.OnPrompt = func(ctx context.Context, d *FakeAcpDriver, sid acp.SessionId, promptText string) (acp.PromptResponse, error) {
			n := promptCount.Add(1)
			if n == 1 {
				// Failed swarm add MUST NOT register ghost-worker!
				_ = d.EmitUpdate(ctx, sid, acp.SessionUpdate{
					ToolCall: &acp.SessionUpdateToolCall{
						ToolCallId: "tc-fail",
						Name:       acp.Ptr("swarm"),
						Status:     acp.ToolCallStatusFailed,
						RawInput:   json.RawMessage(`{"action":"add","name":"ghost-worker","brief":"bad"}`),
					},
				})
				// Completed swarm add registers ui-coder and posts board brief
				_ = d.EmitUpdate(ctx, sid, acp.SessionUpdate{
					ToolCall: &acp.SessionUpdateToolCall{
						ToolCallId: "tc-add-1",
						Name:       acp.Ptr("swarm"),
						Status:     acp.ToolCallStatusPending,
						RawInput:   json.RawMessage(`{"action":"add","name":"ui-coder","brief":"Implement navbar"}`),
					},
				})
				_ = d.EmitUpdate(ctx, sid, acp.SessionUpdate{
					ToolCallUpdate: &acp.SessionToolCallUpdate{
						ToolCallId: "tc-add-1",
						Status:     acp.PatchSet(acp.ToolCallStatusCompleted),
					},
				})
				prompt1Entered <- sid
				// Immediately returns end_turn while ui-coder keeps working in background!
				return acp.PromptResponse{StopReason: acp.StopReasonEndTurn}, nil
			}
			// Second turn (popped from task_pending_inputs after att_1 explicitly delivers --final)
			prompt2Seen <- promptText
			return acp.PromptResponse{StopReason: acp.StopReasonEndTurn}, nil
		}

		r := env.startRunner("hub-node", "", "", drv, func(c *runner.Config) {
			c.ReconnectInitialDelay = 250 * time.Millisecond
		})

		resp, raw := env.apiReq(http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
			Goal: "Build navbar with swarm",
		}, nil)
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("create task failed (%d): %s", resp.StatusCode, string(raw))
		}
		var created protocol.CreateTaskResponse
		_ = json.Unmarshal(raw, &created)
		tid := created.Task.TaskID
		att1ID := created.Attempt.AttemptID

		select {
		case att1SID = <-prompt1Entered:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for prompt 1")
		}

		// Wait until Hub observes att_1 in swarm_monitoring
		eventually(t, 3*time.Second, func() bool {
			rec, err := env.st.GetAttemptRecord(context.Background(), att1ID)
			return err == nil && rec.State == protocol.AttemptSwarmMonitoring
		}, "att_1 did not enter swarm_monitoring")

		// Verify timeline boardMembers projection has ONLY ui-coder (not ghost-worker!)
		tl, err := env.st.GetTaskTimeline(context.Background(), tid, 0, false)
		if err != nil {
			t.Fatal(err)
		}
		if len(tl.BoardMembers) != 1 || tl.BoardMembers[0].MemberName != "ui-coder" || tl.BoardMembers[0].State != protocol.BoardMemberWorking {
			t.Fatalf("unexpected board members: %+v", tl.BoardMembers)
		}

		// While att_1 is in swarm_monitoring:
		// 1. User sends followup with mode='queue' -> MUST persist in task_pending_inputs, NOT call Prompt on active session!
		resp, raw = env.apiReq(http.MethodPost, "/api/tasks/"+tid+"/followup", protocol.FollowupTaskRequest{
			Message: "Add dark mode toggle next",
			Mode:    protocol.FollowupModeQueue,
		}, nil)
		if resp.StatusCode != http.StatusAccepted {
			t.Fatalf("expected 202 queued followup during swarm_monitoring, got %d: %s", resp.StatusCode, string(raw))
		}
		if promptCount.Load() != 1 {
			t.Fatalf("queued followup illegally invoked Prompt while att_1 in swarm_monitoring")
		}

		// 2. Emit unsolicited tail frames AFTER end_turn (message chunk + board post + usage update)
		_ = drv.EmitUpdate(context.Background(), att1SID, acp.UpdateAgentMessageText("Swarm worker ui-coder finished navbar."))
		_ = drv.EmitUpdate(context.Background(), att1SID, acp.SessionUpdate{
			ToolCall: &acp.SessionUpdateToolCall{
				ToolCallId: "tc-post-1",
				Name:       acp.Ptr("post_message"),
				Status:     acp.ToolCallStatusCompleted,
				RawInput:   json.RawMessage(`{"author":"ui-coder","mention":"@coordinator","body":"Navbar ready for review"}`),
			},
		})
		_ = drv.EmitUpdate(context.Background(), att1SID, acp.SessionUpdate{
			UsageUpdate: &acp.SessionUsageUpdate{Used: 1200, Size: 200000},
		})

		// 3. Call intermediate `orbit deliver` WITHOUT --final while ui-coder is still active -> stays in swarm_monitoring!
		att1Rec, _ := env.st.GetAttemptRecord(context.Background(), att1ID)
		_ = os.WriteFile(filepath.Join(att1Rec.WorktreePath, "app.go"), []byte("package main\n// v1 preview\nfunc main() {}\n"), 0o644)
		dlvPreview, err := r.HandleLocalDeliver(context.Background(), runner.LocalDeliverRequest{
			AttemptID: att1ID,
			Summary:   "Intermediate swarm preview",
			Final:     false,
		})
		if err != nil {
			t.Fatalf("intermediate deliver failed: %v", err)
		}
		if dlvPreview.Finalized {
			t.Fatalf("expected intermediate deliver without --final while worker active to NOT finalize")
		}

		// 4. Kill ui-coder via unsolicited tool call, then call `orbit deliver --final`!
		_ = drv.EmitUpdate(context.Background(), att1SID, acp.SessionUpdate{
			ToolCall: &acp.SessionUpdateToolCall{
				ToolCallId: "tc-kill-1",
				Name:       acp.Ptr("swarm"),
				Status:     acp.ToolCallStatusCompleted,
				RawInput:   json.RawMessage(`{"action":"kill","name":"ui-coder"}`),
			},
		})
		_ = os.WriteFile(filepath.Join(att1Rec.WorktreePath, "app.go"), []byte("package main\n// v2 final\nfunc main() {}\n"), 0o644)
		dlvFinal, err := r.HandleLocalDeliver(context.Background(), runner.LocalDeliverRequest{
			AttemptID: att1ID,
			Summary:   "Final swarm delivery",
			Final:     true,
		})
		if err != nil || !dlvFinal.Finalized {
			t.Fatalf("final deliver failed: resp=%+v err=%v", dlvFinal, err)
		}

		// Verify att_1 succeeded with completion_source='explicit_deliver', unsolicited raw_acp events belong to att_1,
		// AND Hub automatically popped the queued followup to run att_2!
		eventually(t, 3*time.Second, func() bool {
			rec, err := env.st.GetAttemptRecord(context.Background(), att1ID)
			return err == nil && rec.State == protocol.AttemptSucceeded &&
				rec.CompletionSource != nil && *rec.CompletionSource == protocol.CompletionExplicitDeliver
		}, "att_1 did not reach succeeded(explicit_deliver)")

		select {
		case p2 := <-prompt2Seen:
			if !strings.HasSuffix(stripTrailingTurnPresenceForTest(p2), "Add dark mode toggle next") {
				t.Fatalf("unexpected auto-dispatched followup prompt: %q", p2)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("Hub did not auto-consume queued pending input after att_1 succeeded")
		}

		rawEvents, err := env.st.ListAttemptRawEvents(context.Background(), att1ID, 0, 500)
		if err != nil {
			t.Fatal(err)
		}
		foundUnsolicitedText := false
		for _, ev := range rawEvents {
			if txt, ok := ev.Payload["text"].(string); ok && strings.Contains(txt, "ui-coder finished navbar") {
				foundUnsolicitedText = true
			}
		}
		if !foundUnsolicitedText {
			t.Fatalf("unsolicited tail frame missing from att_1 raw_acp events: %+v", rawEvents)
		}
	})

	t.Run("SwarmActiveForkNewSessionIsolation", func(t *testing.T) {
		t.Parallel()
		env := newTestEnv(t)
		drv := NewFakeAcpDriver()

		var sessions []acp.SessionId
		var sessMu sync.Mutex
		drv.OnPrompt = func(ctx context.Context, d *FakeAcpDriver, sid acp.SessionId, promptText string) (acp.PromptResponse, error) {
			sessMu.Lock()
			sessions = append(sessions, sid)
			idx := len(sessions)
			sessMu.Unlock()
			if idx == 1 {
				_ = d.EmitUpdate(ctx, sid, acp.SessionUpdate{
					ToolCall: &acp.SessionUpdateToolCall{
						ToolCallId: "tc-fork-add",
						Name:       acp.Ptr("swarm"),
						Status:     acp.ToolCallStatusCompleted,
						RawInput:   json.RawMessage(`{"action":"add","name":"worker-a"}`),
					},
				})
			}
			return acp.PromptResponse{StopReason: acp.StopReasonEndTurn}, nil
		}
		env.startRunner("hub-node", "", "", drv, nil)

		_, raw := env.apiReq(http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
			Goal: "Main swarm task",
		}, nil)
		var created protocol.CreateTaskResponse
		_ = json.Unmarshal(raw, &created)
		tid := created.Task.TaskID
		att1ID := created.Attempt.AttemptID

		eventually(t, 3*time.Second, func() bool {
			rec, err := env.st.GetAttemptRecord(context.Background(), att1ID)
			return err == nil && rec.State == protocol.AttemptSwarmMonitoring
		}, "att_1 did not enter swarm_monitoring")

		// While att_1 is still in swarm_monitoring, request mode='fork_new_session'
		resp, raw := env.apiReq(http.MethodPost, "/api/tasks/"+tid+"/followup", protocol.FollowupTaskRequest{
			Message: "Forked branch task",
			Mode:    protocol.FollowupModeForkNewSession,
		}, nil)
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("fork_new_session failed (%d): %s", resp.StatusCode, string(raw))
		}
		var forkResp protocol.FollowupTaskResponse
		_ = json.Unmarshal(raw, &forkResp)
		if forkResp.ForkedTaskID == "" || forkResp.ForkedTaskID == tid {
			t.Fatalf("expected distinct forkedTaskId, got %+v", forkResp)
		}

		// Wait for forked attempt to run on a BRAND NEW providerSessionID
		eventually(t, 3*time.Second, func() bool {
			sessMu.Lock()
			defer sessMu.Unlock()
			return len(sessions) == 2 && sessions[0] != sessions[1]
		}, "fork_new_session did not start a separate provider session")

		// Confirm att_1 is STILL in swarm_monitoring and continues owning sessions[0]
		att1Now, _ := env.st.GetAttemptRecord(context.Background(), att1ID)
		if att1Now.State != protocol.AttemptSwarmMonitoring {
			t.Fatalf("expected att_1 still in swarm_monitoring, got %s", att1Now.State)
		}
	})

	t.Run("SwarmIdleTimeoutNeedsVerificationAndLocksSession", func(t *testing.T) {
		t.Parallel()
		env := newTestEnv(t)
		drv := NewFakeAcpDriver()

		var sids []acp.SessionId
		var mu sync.Mutex
		drv.OnPrompt = func(ctx context.Context, d *FakeAcpDriver, sid acp.SessionId, promptText string) (acp.PromptResponse, error) {
			mu.Lock()
			sids = append(sids, sid)
			n := len(sids)
			mu.Unlock()
			if n == 1 {
				_ = d.EmitUpdate(ctx, sid, acp.SessionUpdate{
					ToolCall: &acp.SessionUpdateToolCall{
						ToolCallId: "tc-timeout-add",
						Name:       acp.Ptr("swarm"),
						Status:     acp.ToolCallStatusCompleted,
						RawInput:   json.RawMessage(`{"action":"add","name":"silent-worker"}`),
					},
				})
			}
			return acp.PromptResponse{StopReason: acp.StopReasonEndTurn}, nil
		}
		env.startRunner("hub-node", "", "", drv, nil)

		_, raw := env.apiReq(http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
			Goal:               "Swarm timeout test",
			SwarmIdleTimeoutMs: 120,
		}, nil)
		var created protocol.CreateTaskResponse
		_ = json.Unmarshal(raw, &created)
		tid := created.Task.TaskID
		att1ID := created.Attempt.AttemptID

		// Wait for quiet_timeout -> needs_verification
		eventually(t, 3*time.Second, func() bool {
			rec, err := env.st.GetAttemptRecord(context.Background(), att1ID)
			return err == nil && rec.State == protocol.AttemptNeedsVerification &&
				rec.CompletionSource != nil && *rec.CompletionSource == protocol.CompletionQuietTimeout
		}, "att_1 did not transition to needs_verification on swarm_idle_timeout")

		// Blind retry without verifiedSite: true MUST return 409 Conflict!
		resp, raw := env.apiReq(http.MethodPost, "/api/tasks/"+tid+"/retry", protocol.RetryTaskRequest{
			VerifiedSite: false,
		}, nil)
		if resp.StatusCode != http.StatusConflict {
			t.Fatalf("expected 409 Conflict retrying needs_verification without verifiedSite, got %d: %s", resp.StatusCode, string(raw))
		}

		// A stale client that supplied a different attempt ID must refresh first.
		resp, raw = env.apiReq(http.MethodPost, "/api/tasks/"+tid+"/retry", protocol.RetryTaskRequest{
			VerifiedSite:      true,
			VerifiedAttemptID: "att_wrong",
		}, nil)
		if resp.StatusCode != http.StatusConflict {
			t.Fatalf("expected 409 for mismatched verifiedAttemptId, got %d: %s", resp.StatusCode, string(raw))
		}

		// A human may retry the latest attempt without echoing its ID.
		resp, raw = env.apiReq(http.MethodPost, "/api/tasks/"+tid+"/retry", protocol.RetryTaskRequest{
			VerifiedSite: true,
		}, nil)
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("expected 201 for verified retry without attempt ID, got %d: %s", resp.StatusCode, string(raw))
		}

		eventually(t, 3*time.Second, func() bool {
			mu.Lock()
			defer mu.Unlock()
			return len(sids) == 2 && sids[0] != sids[1]
		}, "retry after needs_verification illegally reused locked old provider session")
	})
}
