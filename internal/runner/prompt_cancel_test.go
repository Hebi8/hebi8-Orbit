package runner_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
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
	for _, tc := range []struct {
		name   string
		expire bool
	}{{"returns usage", false}, {"grace expires", true}} {
		t.Run(tc.name, func(t *testing.T) {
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
			r := env.startRunner("hub-node", "", "", nil, func(c *runner.Config) { c.Driver = drv })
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
					t.Fatalf("SID %q, runtime %s, locked runner=%v store=%v", got, state, locked, a.SessionLocked)
				}
				if tc.expire {
					if state != protocol.SessionDead || drv.IsSessionLiveInMemory(sid) || a.TokenUsage != nil {
						t.Fatalf("unsettled SID %s, usage %+v", state, a.TokenUsage)
					}
				} else {
					want := protocol.TokenUsage{Input: 14, Output: 5, CachedRead: 2, CachedWrite: 3, Thought: 1}
					if !drv.IsSessionLiveInMemory(sid) || a.TokenUsage == nil || *a.TokenUsage != want {
						t.Fatalf("settled SID %s, usage %+v", state, a.TokenUsage)
					}
				}
				return true
			}, "cancellation did not settle")
		})
	}
}
