package runner_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	acp "github.com/coder/acp-go-sdk"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/runner"
)

// ============================================================================
// B6 & S10: Real ACP JSON-RPC stdio stream write boundary for permissions
// ============================================================================
type gatedWriteCloser struct {
	io.WriteCloser
	mu          sync.Mutex
	gateCh      chan struct{}
	injectErr   error
	intercepted chan struct{}
}

func (g *gatedWriteCloser) Write(p []byte) (int, error) {
	// Gate ONLY permission JSON-RPC responses (contain `"outcome"`).
	if bytes.Contains(p, []byte(`"outcome"`)) {
		g.mu.Lock()
		gate := g.gateCh
		inj := g.injectErr
		inter := g.intercepted
		g.mu.Unlock()
		if inter != nil {
			select {
			case inter <- struct{}{}:
			default:
			}
		}
		if gate != nil {
			<-gate
		}
		if inj != nil {
			return 0, inj
		}
	}
	return g.WriteCloser.Write(p)
}

type realPipeAgent struct {
	mu       sync.Mutex
	conn     *acp.AgentSideConnection
	nextSeq  int
	onPrompt func(ctx context.Context, conn *acp.AgentSideConnection, sid acp.SessionId) (acp.PromptResponse, error)
}

func (a *realPipeAgent) Authenticate(context.Context, acp.AuthenticateRequest) (acp.AuthenticateResponse, error) {
	return acp.AuthenticateResponse{}, nil
}
func (a *realPipeAgent) Initialize(context.Context, acp.InitializeRequest) (acp.InitializeResponse, error) {
	return acp.InitializeResponse{ProtocolVersion: acp.ProtocolVersionNumber}, nil
}
func (a *realPipeAgent) Logout(context.Context, acp.LogoutRequest) (acp.LogoutResponse, error) {
	return acp.LogoutResponse{}, nil
}
func (a *realPipeAgent) Cancel(context.Context, acp.CancelNotification) error { return nil }
func (a *realPipeAgent) CloseSession(context.Context, acp.CloseSessionRequest) (acp.CloseSessionResponse, error) {
	return acp.CloseSessionResponse{}, nil
}
func (a *realPipeAgent) DeleteSession(context.Context, acp.DeleteSessionRequest) (acp.DeleteSessionResponse, error) {
	return acp.DeleteSessionResponse{}, nil
}
func (a *realPipeAgent) ListSessions(context.Context, acp.ListSessionsRequest) (acp.ListSessionsResponse, error) {
	return acp.ListSessionsResponse{}, nil
}
func (a *realPipeAgent) NewSession(context.Context, acp.NewSessionRequest) (acp.NewSessionResponse, error) {
	a.mu.Lock()
	a.nextSeq++
	sid := acp.SessionId(fmt.Sprintf("pipe-sid-%d", a.nextSeq))
	a.mu.Unlock()
	return acp.NewSessionResponse{SessionId: sid}, nil
}
func (a *realPipeAgent) ResumeSession(context.Context, acp.ResumeSessionRequest) (acp.ResumeSessionResponse, error) {
	return acp.ResumeSessionResponse{}, nil
}
func (a *realPipeAgent) SetSessionConfigOption(_ context.Context, req acp.SetSessionConfigOptionRequest) (acp.SetSessionConfigOptionResponse, error) {
	if req.ValueId != nil {
		opts := acp.SessionConfigSelectOptionsUngrouped{
			{Name: string(req.ValueId.Value), Value: req.ValueId.Value},
		}
		return acp.SetSessionConfigOptionResponse{
			ConfigOptions: []acp.SessionConfigOption{
				{Select: &acp.SessionConfigOptionSelect{
					Id:           req.ValueId.ConfigId,
					Name:         string(req.ValueId.ConfigId),
					Type:         "select",
					CurrentValue: req.ValueId.Value,
					Options:      acp.SessionConfigSelectOptions{Ungrouped: &opts},
				}},
			},
		}, nil
	}
	return acp.SetSessionConfigOptionResponse{}, nil
}
func (a *realPipeAgent) SetSessionMode(context.Context, acp.SetSessionModeRequest) (acp.SetSessionModeResponse, error) {
	return acp.SetSessionModeResponse{}, nil
}
func (a *realPipeAgent) Prompt(ctx context.Context, req acp.PromptRequest) (acp.PromptResponse, error) {
	if a.onPrompt != nil {
		return a.onPrompt(ctx, a.conn, req.SessionId)
	}
	return acp.PromptResponse{StopReason: acp.StopReasonEndTurn}, nil
}

func TestRealACPStreamPermissionWriteBoundary(t *testing.T) {
	t.Parallel()
	runCase := func(t *testing.T, failWrite bool) {
		env := newTestEnv(t)

		agentToRunnerR, agentToRunnerW := io.Pipe()
		runnerToAgentR, runnerToAgentW := io.Pipe()

		gate := make(chan struct{})
		intercepted := make(chan struct{}, 1)
		gatedW := &gatedWriteCloser{
			WriteCloser: runnerToAgentW,
			gateCh:      gate,
			intercepted: intercepted,
		}
		if failWrite {
			gatedW.injectErr = errors.New("broken stdio pipe")
		}

		permAnswered := make(chan acp.RequestPermissionResponse, 1)
		agent := &realPipeAgent{
			onPrompt: func(ctx context.Context, conn *acp.AgentSideConnection, sid acp.SessionId) (acp.PromptResponse, error) {
				resp, err := conn.RequestPermission(ctx, acp.RequestPermissionRequest{
					SessionId: sid,
					ToolCall:  acp.ToolCallUpdate{ToolCallId: "tc-real-pipe", Name: acp.PatchSet("run_command")},
					Options: []acp.PermissionOption{
						{OptionId: "allow_once", Name: "Allow", Kind: acp.PermissionOptionKindAllowOnce},
					},
				})
				if err == nil {
					permAnswered <- resp
				}
				return acp.PromptResponse{StopReason: acp.StopReasonEndTurn}, nil
			},
		}
		agentConn := acp.NewAgentSideConnection(agent, agentToRunnerW, runnerToAgentR)
		agent.conn = agentConn
		t.Cleanup(func() {
			_ = agentToRunnerW.Close()
			_ = runnerToAgentW.Close()
			_ = agentToRunnerR.Close()
			_ = runnerToAgentR.Close()
		})

		streamDrv := runner.NewStreamAcpDriver(runner.AgyDriverConfig{}, gatedW, agentToRunnerR)
		outboxPath := filepath.Join(env.dataDir, fmt.Sprintf("pipe-outbox-%v.sqlite", failWrite))
		var afterWriteCalled atomic.Bool

		sockDir, _ := os.MkdirTemp("", "orb-pipe-")
		t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
		r, err := runner.New(context.Background(), runner.Config{
			MachineID:    "hub-node",
			HubWSURL:     env.hubWSURL,
			HubHTTPURL:   env.ts.URL,
			BearerToken:  env.hubTok,
			DataDir:      env.dataDir,
			OutboxDBPath: outboxPath,
			SocketPath:   filepath.Join(sockDir, "r.sock"),
			Driver:       streamDrv,
			OnAfterACPApprovalWrite: func(approvalID string) bool {
				afterWriteCalled.Store(true)
				return true
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := r.Start(context.Background()); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			_ = r.Close(ctx)
		})
		eventually(t, 3*time.Second, func() bool {
			return env.srv.RunnerGateway().ActiveRunnerInstanceID("hub-node") == r.InstanceID()
		}, "stream runner did not connect")

		_, raw := env.apiReq(http.MethodPost, "/api/projects/_scratch/tasks", protocol.CreateTaskRequest{
			Goal:   "real pipe perm test",
			Config: map[string]string{"mode": "default"},
		}, nil)
		var cr protocol.CreateTaskResponse
		_ = json.Unmarshal(raw, &cr)

		var ap protocol.ApprovalView
		eventually(t, 3*time.Second, func() bool {
			list, _ := env.st.ListApprovals(context.Background(), protocol.ApprovalPending)
			if len(list) == 1 {
				ap = list[0]
				return true
			}
			return false
		}, "real pipe approval did not reach pending")

		// Human approves -> Runner writes JSON-RPC response, which hits our gate BEFORE hitting the wire!
		resp, raw := env.apiReq(http.MethodPost, "/api/approvals/"+ap.ApprovalID+"/decide", protocol.DecideApprovalRequest{
			OptionID: "allow_once", ExpectedAttemptID: cr.Attempt.AttemptID, ExpectedPayloadSHA256: ap.PayloadSHA256,
		}, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("decide failed: %s", string(raw))
		}

		// Wait until JSON-RPC response bytes reach gatedW.Write (blocked at gate!)
		select {
		case <-intercepted:
		case <-time.After(3 * time.Second):
			t.Fatal("permission JSON-RPC response never reached stdio writer")
		}

		// STRICT B6 CHECK: BEFORE underlying stdio Write completes, Runner MUST NOT have fired OnAfterACPApprovalWrite or acked!
		time.Sleep(60 * time.Millisecond)
		if afterWriteCalled.Load() {
			t.Fatal("OnAfterACPApprovalWrite / approval_ack fired BEFORE stdio Write completed!")
		}
		apMid, _ := env.st.GetApproval(context.Background(), ap.ApprovalID)
		if apMid.State == protocol.ApprovalConsumedAllowed {
			t.Fatal("Hub marked approval consumed BEFORE stdio Write completed!")
		}

		// Now unblock stdio Write!
		close(gate)

		if failWrite {
			// When stdio Write fails, Runner MUST NOT record handled_approvals or send approval_ack!
			time.Sleep(150 * time.Millisecond)
			if afterWriteCalled.Load() {
				t.Fatal("OnAfterACPApprovalWrite fired despite stdio Write error!")
			}
			apAfter, _ := env.st.GetApproval(context.Background(), ap.ApprovalID)
			if apAfter.State == protocol.ApprovalConsumedAllowed {
				t.Fatal("Hub marked approval consumed despite stdio Write error!")
			}
		} else {
			// When stdio Write succeeds, real agent receives allow_once AND Hub reaches consumed_allowed!
			select {
			case ans := <-permAnswered:
				if ans.Outcome.Selected == nil || ans.Outcome.Selected.OptionId != "allow_once" {
					t.Fatalf("unexpected real agent permission response: %+v", ans)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("real agent never received permission response")
			}
			eventually(t, 3*time.Second, func() bool {
				cur, _ := env.st.GetApproval(context.Background(), ap.ApprovalID)
				return cur.State == protocol.ApprovalConsumedAllowed && afterWriteCalled.Load()
			}, "approval did not reach consumed_allowed after real stdio write succeeded")
		}
	}

	t.Run("AckStrictlyAfterStdioWriteCompletes", func(t *testing.T) { runCase(t, false) })
	t.Run("NoAckWhenStdioWriteFails", func(t *testing.T) { runCase(t, true) })
}
