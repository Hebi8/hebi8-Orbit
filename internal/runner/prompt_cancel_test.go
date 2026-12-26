package runner_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/runner"
	acp "github.com/coder/acp-go-sdk"
)

type cancellingPipeAgent struct {
	*realPipeAgent
	cancelled chan struct{}
}

func (a *cancellingPipeAgent) Cancel(context.Context, acp.CancelNotification) error {
	select {
	case a.cancelled <- struct{}{}:
	default:
	}
	return nil
}

func TestPromptCancelGraceAndUsage(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		expire bool
	}{{"returns usage", false}, {"grace expires", true}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env := newTestEnv(t)
			agentIn, runnerOut := io.Pipe()
			runnerIn, agentOut := io.Pipe()
			t.Cleanup(func() { agentIn.Close(); agentOut.Close(); runnerIn.Close(); runnerOut.Close() })
			entered := make(chan acp.SessionId, 1)
			release := make(chan struct{})
			defer close(release)
			agent := &cancellingPipeAgent{realPipeAgent: &realPipeAgent{}, cancelled: make(chan struct{}, 1)}
			agent.onPrompt = func(_ context.Context, _ *acp.AgentSideConnection, sid acp.SessionId) (acp.PromptResponse, error) {
				entered <- sid
				select {
				case <-agent.cancelled:
				case <-release:
					return acp.PromptResponse{}, nil
				}
				if tc.expire {
					<-release
				} else {
					time.Sleep(40 * time.Millisecond)
				}
				return acp.PromptResponse{StopReason: acp.StopReasonCancelled, Usage: &acp.Usage{InputTokens: 14, OutputTokens: 5, CachedReadTokens: acp.Ptr(int64(2)), CachedWriteTokens: acp.Ptr(int64(3)), ThoughtTokens: acp.Ptr(int64(1))}}, nil
			}
			acp.NewAgentSideConnection(agent, agentOut, agentIn)
			drv := runner.NewStreamAcpDriver(runner.AgyDriverConfig{}, runnerOut, runnerIn)
			r := env.startRunner("hub-node", "", "", nil, func(c *runner.Config) {
				c.Driver = drv
				if tc.expire {
					c.CancelDrainTimeout = 200 * time.Millisecond
				}
			})
			_, raw := env.apiReq(http.MethodPost, "/api/projects/_scratch/tasks", protocol.CreateTaskRequest{Goal: "cancel prompt"}, nil)
			var created protocol.CreateTaskResponse
			if err := json.Unmarshal(raw, &created); err != nil {
				t.Fatal(err)
			}
			var sid acp.SessionId
			select {
			case sid = <-entered:
			case <-time.After(4 * time.Second):
				t.Fatal("prompt never started")
			}
			env.apiReq(http.MethodPost, "/api/tasks/"+created.Task.TaskID+"/cancel", nil, nil)
			eventually(t, 5*time.Second, func() bool {
				a, err := env.st.GetAttemptRecord(t.Context(), created.Attempt.AttemptID)
				if err != nil || a.State != protocol.AttemptCancelled {
					return false
				}
				state, got, _, locked := r.SessionStateSnapshot(a.WBSessionID)
				if locked != tc.expire || a.SessionLocked != tc.expire || got != sid {
					return false
				}
				if tc.expire {
					if state != protocol.SessionDead || drv.IsSessionLiveInMemory(sid) || a.TokenUsage != nil {
						return false
					}
				} else {
					want := protocol.TokenUsage{Input: 14, Output: 5, CachedRead: 2, CachedWrite: 3, Thought: 1}
					if !drv.IsSessionLiveInMemory(sid) || a.TokenUsage == nil || *a.TokenUsage != want {
						return false
					}
				}
				return true
			}, "cancellation did not settle")
		})
	}
}

func TestPromptCancelBackgroundDrainPreservesSessionAndBackfillsUsage(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	agentIn, runnerOut := io.Pipe()
	runnerIn, agentOut := io.Pipe()
	t.Cleanup(func() { agentIn.Close(); agentOut.Close(); runnerIn.Close(); runnerOut.Close() })
	entered := make(chan acp.SessionId, 4)
	releasePrompt := make(chan struct{})
	agent := &cancellingPipeAgent{realPipeAgent: &realPipeAgent{}, cancelled: make(chan struct{}, 2)}
	var callCount atomic.Int32
	agent.onPrompt = func(_ context.Context, _ *acp.AgentSideConnection, sid acp.SessionId) (acp.PromptResponse, error) {
		n := callCount.Add(1)
		entered <- sid
		if n == 1 {
			<-agent.cancelled
			<-releasePrompt
			return acp.PromptResponse{
				StopReason: acp.StopReasonCancelled,
				Usage:      &acp.Usage{InputTokens: 21, OutputTokens: 7, CachedReadTokens: acp.Ptr(int64(4))},
			}, nil
		}
		return acp.PromptResponse{StopReason: acp.StopReasonEndTurn}, nil
	}
	acp.NewAgentSideConnection(agent, agentOut, agentIn)
	drv := runner.NewStreamAcpDriver(runner.AgyDriverConfig{}, runnerOut, runnerIn)
	r := env.startRunner("hub-node", "", "", nil, func(c *runner.Config) {
		c.Driver = drv
		c.CancelSyncWait = 60 * time.Millisecond
		c.CancelDrainTimeout = 2 * time.Second
	})
	_, raw := env.apiReq(http.MethodPost, "/api/projects/_scratch/tasks", protocol.CreateTaskRequest{Goal: "slow cancel"}, nil)
	var created protocol.CreateTaskResponse
	if err := json.Unmarshal(raw, &created); err != nil {
		t.Fatal(err)
	}
	var sid acp.SessionId
	select {
	case sid = <-entered:
	case <-time.After(4 * time.Second):
		t.Fatal("prompt never started")
	}

	env.apiReq(http.MethodPost, "/api/tasks/"+created.Task.TaskID+"/cancel", nil, nil)
	// Attempt must finalize promptly as cancelled with unlocked session before prompt finishes draining.
	eventually(t, 2*time.Second, func() bool {
		a, err := env.st.GetAttemptRecord(t.Context(), created.Attempt.AttemptID)
		return err == nil && a.State == protocol.AttemptCancelled && !a.SessionLocked
	}, "attempt did not unlock promptly for background drain")

	// Start a followup while drain is still in progress; it must wait and reuse the same warm SID.
	env.apiReq(http.MethodPost, "/api/tasks/"+created.Task.TaskID+"/followup", protocol.FollowupTaskRequest{
		Message: "next turn",
		Mode:    protocol.FollowupModeQueue,
	}, nil)

	// Allow the cancelled prompt to finish cleanly.
	close(releasePrompt)

	var secondSID acp.SessionId
	select {
	case secondSID = <-entered:
	case <-time.After(4 * time.Second):
		t.Fatal("followup prompt never started after drain")
	}
	if secondSID != sid {
		t.Fatalf("expected warm SID reuse %q, got %q", sid, secondSID)
	}

	want := protocol.TokenUsage{Input: 21, Output: 7, CachedRead: 4}
	eventually(t, 4*time.Second, func() bool {
		a, err := env.st.GetAttemptRecord(t.Context(), created.Attempt.AttemptID)
		return err == nil && a.TokenUsage != nil && *a.TokenUsage == want
	}, "late usage was not backfilled after background cancel drain")

	aRec, err := env.st.GetAttemptRecord(t.Context(), created.Attempt.AttemptID)
	if err != nil {
		t.Fatal(err)
	}
	state, got, _, locked := r.SessionStateSnapshot(aRec.WBSessionID)
	if state != protocol.SessionLive || got != sid || locked {
		t.Fatalf("expected live unlocked warm session %q, got state=%s sid=%q locked=%v", sid, state, got, locked)
	}
}

func TestPromptCancelExpiredDrainUnlocksOnReplacementFollowup(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	agentIn, runnerOut := io.Pipe()
	runnerIn, agentOut := io.Pipe()
	t.Cleanup(func() { agentIn.Close(); agentOut.Close(); runnerIn.Close(); runnerOut.Close() })
	entered := make(chan acp.SessionId, 4)
	releaseWedged := make(chan struct{})
	defer close(releaseWedged)
	agent := &cancellingPipeAgent{realPipeAgent: &realPipeAgent{}, cancelled: make(chan struct{}, 2)}
	var callCount atomic.Int32
	agent.onPrompt = func(_ context.Context, _ *acp.AgentSideConnection, sid acp.SessionId) (acp.PromptResponse, error) {
		n := callCount.Add(1)
		entered <- sid
		if n == 1 {
			<-releaseWedged
			return acp.PromptResponse{StopReason: acp.StopReasonCancelled}, nil
		}
		return acp.PromptResponse{StopReason: acp.StopReasonEndTurn}, nil
	}
	acp.NewAgentSideConnection(agent, agentOut, agentIn)
	drv := runner.NewStreamAcpDriver(runner.AgyDriverConfig{}, runnerOut, runnerIn)
	r := env.startRunner("hub-node", "", "", nil, func(c *runner.Config) {
		c.Driver = drv
		c.CancelSyncWait = 40 * time.Millisecond
		c.CancelDrainTimeout = 180 * time.Millisecond
	})
	_, raw := env.apiReq(http.MethodPost, "/api/projects/_scratch/tasks", protocol.CreateTaskRequest{Goal: "wedged cancel"}, nil)
	var created protocol.CreateTaskResponse
	if err := json.Unmarshal(raw, &created); err != nil {
		t.Fatal(err)
	}
	var firstSID acp.SessionId
	select {
	case firstSID = <-entered:
	case <-time.After(4 * time.Second):
		t.Fatal("first prompt never started")
	}

	env.apiReq(http.MethodPost, "/api/tasks/"+created.Task.TaskID+"/cancel", nil, nil)
	eventually(t, 2*time.Second, func() bool {
		a, err := env.st.GetAttemptRecord(t.Context(), created.Attempt.AttemptID)
		return err == nil && a.State == protocol.AttemptCancelled
	}, "first attempt did not cancel promptly")

	// Submit followup while background drain is still pending; drain will time out and lock firstSID,
	// and the followup must recover onto a replacement SID without remaining locked locally or in Hub DB.
	_, fRaw := env.apiReq(http.MethodPost, "/api/tasks/"+created.Task.TaskID+"/followup", protocol.FollowupTaskRequest{
		Message: "recover onto fresh session",
		Mode:    protocol.FollowupModeQueue,
	}, nil)
	var fResp protocol.FollowupTaskResponse
	if err := json.Unmarshal(fRaw, &fResp); err != nil || fResp.Attempt == nil {
		t.Fatalf("followup decode: %v resp=%+v", err, fResp)
	}

	var secondSID acp.SessionId
	select {
	case secondSID = <-entered:
	case <-time.After(4 * time.Second):
		t.Fatal("replacement followup prompt never started")
	}
	if secondSID == "" || secondSID == firstSID {
		t.Fatalf("expected fresh replacement SID != %q, got %q", firstSID, secondSID)
	}

	eventually(t, 4*time.Second, func() bool {
		a2, err := env.st.GetAttemptRecord(t.Context(), fResp.Attempt.AttemptID)
		if err != nil || a2.State != protocol.AttemptSucceeded || a2.SessionResetReason != protocol.SessionResetResumeFallback {
			return false
		}
		state, got, _, locked := r.SessionStateSnapshot(a2.WBSessionID)
		if state != protocol.SessionLive || got != secondSID || locked {
			return false
		}
		var dbLocked int
		var dbState, dbSID string
		if qErr := env.st.ReadDB().QueryRowContext(t.Context(), `SELECT locked, runtime_state, COALESCE(provider_session_id, '') FROM agent_sessions WHERE wb_session_id = ?`, a2.WBSessionID).Scan(&dbLocked, &dbState, &dbSID); qErr != nil {
			return false
		}
		return dbLocked == 0 && dbState == "live" && dbSID == string(secondSID)
	}, "replacement session stayed locked after expired drain")
}
