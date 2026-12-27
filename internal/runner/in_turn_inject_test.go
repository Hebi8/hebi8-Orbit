package runner

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	acp "github.com/coder/acp-go-sdk"
)

type steeringTestAgent struct {
	acp.Agent
	mu           sync.Mutex
	outcome      SteerOutcome
	steerCalls   []string
	promptBlock  chan struct{}
	sendUserEcho bool
	conn         *acp.AgentSideConnection
}

func (a *steeringTestAgent) Initialize(_ context.Context, _ acp.InitializeRequest) (acp.InitializeResponse, error) {
	meta, _ := acp.NewMeta(map[string]any{
		"steering": map[string]any{"supported": true},
	})
	return acp.InitializeResponse{
		ProtocolVersion: acp.ProtocolVersionNumber,
		Meta:            meta,
	}, nil
}

func (a *steeringTestAgent) Authenticate(_ context.Context, _ acp.AuthenticateRequest) (acp.AuthenticateResponse, error) {
	return acp.AuthenticateResponse{}, nil
}

func (a *steeringTestAgent) NewSession(_ context.Context, _ acp.NewSessionRequest) (acp.NewSessionResponse, error) {
	return acp.NewSessionResponse{SessionId: "sess_steer_1"}, nil
}

func (a *steeringTestAgent) Prompt(ctx context.Context, req acp.PromptRequest) (acp.PromptResponse, error) {
	if a.conn != nil {
		_ = a.conn.SessionUpdate(ctx, acp.SessionNotification{
			SessionId: req.SessionId,
			Update:    acp.UpdateAgentMessageText("working..."),
		})
	}
	if a.promptBlock != nil {
		select {
		case <-a.promptBlock:
		case <-ctx.Done():
			return acp.PromptResponse{StopReason: acp.StopReasonCancelled}, ctx.Err()
		}
	}
	return acp.PromptResponse{StopReason: acp.StopReasonEndTurn}, nil
}

func (a *steeringTestAgent) Cancel(_ context.Context, _ acp.CancelNotification) error { return nil }

func (a *steeringTestAgent) SetSessionMode(_ context.Context, _ acp.SetSessionModeRequest) (acp.SetSessionModeResponse, error) {
	return acp.SetSessionModeResponse{}, nil
}

func (a *steeringTestAgent) HandleExtensionMethod(ctx context.Context, method string, params json.RawMessage) (any, error) {
	if method != "_session/steering" {
		return nil, acp.NewMethodNotFound(method)
	}
	var p struct {
		SessionID string `json:"sessionId"`
		Prompt    []struct {
			Text string `json:"text"`
		} `json:"prompt"`
		Meta struct {
			Steering struct {
				IdleBehavior string `json:"idleBehavior"`
			} `json:"steering"`
		} `json:"_meta"`
	}
	_ = json.Unmarshal(params, &p)
	a.mu.Lock()
	if len(p.Prompt) > 0 {
		a.steerCalls = append(a.steerCalls, p.Prompt[0].Text)
	}
	outcome := a.outcome
	sendEcho := a.sendUserEcho
	conn := a.conn
	a.mu.Unlock()

	if sendEcho && conn != nil && outcome == SteerOutcomeInjected {
		_ = conn.SessionUpdate(ctx, acp.SessionNotification{
			SessionId: acp.SessionId(p.SessionID),
			Update:    acp.UpdateUserMessageText("echoed steering text"),
		})
	}
	return map[string]any{
		"outcome":      string(outcome),
		"idleBehavior": p.Meta.Steering.IdleBehavior,
	}, nil
}

func TestSteeringDriverWireOutcomeAndUserEchoSuppression(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	c2aR, c2aW := io.Pipe()
	a2cR, a2cW := io.Pipe()
	agent := &steeringTestAgent{
		outcome:      SteerOutcomeInjected,
		promptBlock:  make(chan struct{}),
		sendUserEcho: true,
	}
	agentConn := acp.NewAgentSideConnection(agent, a2cW, c2aR)
	agent.conn = agentConn
	t.Cleanup(func() {
		_ = c2aW.Close()
		_ = a2cW.Close()
	})

	drv := NewStreamAcpDriver(AgyDriverConfig{Adapter: protocol.AdapterCodex}, c2aW, a2cR)
	tmp := t.TempDir()
	r, err := New(ctx, Config{
		MachineID:         "mac-node",
		DataDir:           tmp,
		OutboxDBPath:      filepath.Join(tmp, "outbox.db"),
		SocketPath:        "none",
		Drivers:           map[protocol.Adapter]AcpAdapterDriver{protocol.AdapterCodex: drv},
		SupportedAdapters: []protocol.Adapter{protocol.AdapterCodex},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close(context.Background()) })

	if !drv.SupportsSteering() {
		t.Fatal("expected SupportsSteering() == true from InitializeResponse._meta")
	}

	att := &attemptContext{
		dispatch: protocol.AttemptDispatchFrame{
			AttemptID:  "att_steer_1",
			TaskID:     "tsk_steer_1",
			LeaseToken: "lease_1",
			Adapter:    protocol.AdapterCodex,
		},
		driver:            drv,
		providerSessionID: "sess_steer_1",
		promptSent:        true,
		steeringSeen:      map[string]bool{},
		doneCh:            make(chan struct{}),
	}
	r.mu.Lock()
	r.attempts[att.dispatch.AttemptID] = att
	r.sessionOwner["sess_steer_1"] = att.dispatch.AttemptID
	r.mu.Unlock()

	// 1. Injected outcome records OutboxFrameInputInjected with clean Body while steering the model with PromptBody.
	r.HandleInject(protocol.AttemptInjectFrame{
		InjectID:   "inp_1",
		AttemptID:  att.dispatch.AttemptID,
		LeaseToken: att.dispatch.LeaseToken,
		Source:     "human",
		InputID:    "inp_1",
		Body:       "switch to SQLite WAL",
		PromptBody: "[Voice barge-in: user interrupted your previous Say after hearing: \"Checking…\"]\n\nswitch to SQLite WAL",
		BodySHA256: "sha_1",
	})
	r.waitInFlightSteering(att)

	agent.mu.Lock()
	gotSteerCalls := append([]string(nil), agent.steerCalls...)
	agent.mu.Unlock()
	if len(gotSteerCalls) != 1 || !strings.Contains(gotSteerCalls[0], "[Voice barge-in:") || !strings.HasSuffix(gotSteerCalls[0], "switch to SQLite WAL") {
		t.Fatalf("expected PromptBody sent to _session/steering, got %+v", gotSteerCalls)
	}

	_, items, err := r.outbox.ReadUnacked(ctx, att.dispatch.AttemptID, 0, 20)
	if err != nil {
		t.Fatal(err)
	}
	var foundInjected int
	for _, it := range items {
		if it.FrameType == protocol.OutboxFrameInputInjected {
			foundInjected++
			if it.Payload["inputId"] != "inp_1" || it.Payload["mechanism"] != "steering" || it.Payload["body"] != "switch to SQLite WAL" || it.Payload["bodySha256"] != "sha_1" {
				t.Fatalf("unexpected outbox payload (must keep clean Body & BodySHA256): %+v", it.Payload)
			}
		}
		if text, _ := it.Payload["text"].(string); strings.Contains(text, "echoed steering text") {
			t.Fatalf("user_message_chunk echo should have been suppressed: %+v", it)
		}
	}
	if foundInjected != 1 {
		t.Fatalf("expected 1 OutboxFrameInputInjected, got %d (%+v)", foundInjected, items)
	}

	// 2. promptRequired keeps Hub queue intact and emits a deferred marker to unlock mutations.
	agent.mu.Lock()
	agent.outcome = SteerOutcomePromptRequired
	agent.mu.Unlock()
	r.HandleInject(protocol.AttemptInjectFrame{
		InjectID:   "inp_2",
		AttemptID:  att.dispatch.AttemptID,
		LeaseToken: att.dispatch.LeaseToken,
		Source:     "human",
		InputID:    "inp_2",
		Body:       "for next turn",
	})
	r.waitInFlightSteering(att)

	_, items, err = r.outbox.ReadUnacked(ctx, att.dispatch.AttemptID, 0, 20)
	if err != nil {
		t.Fatal(err)
	}
	foundDeferred := false
	for _, it := range items {
		if it.FrameType == protocol.OutboxFrameInputInjected && it.Payload["inputId"] == "inp_2" {
			if it.Payload["outcome"] != "deferred" {
				t.Fatalf("promptRequired must only emit deferred unlock marker, got: %+v", it)
			}
			foundDeferred = true
		}
	}
	if !foundDeferred {
		t.Fatalf("expected deferred unlock marker for inp_2, got: %+v", items)
	}
	close(agent.promptBlock)
}

func TestEnsureAgyBridgeDirAndSingleStageDrain(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	bridgeDir, err := EnsureAgyBridgeDir(tmp, "/usr/local/bin/h8o")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(bridgeDir, ".agents", "hooks.json"))
	if err != nil {
		t.Fatal(err)
	}
	var hooksDoc map[string]struct {
		PreInvocation []struct {
			Type    string `json:"type"`
			Command string `json:"command"`
			Timeout int    `json:"timeout"`
		} `json:"PreInvocation"`
		PreToolUse []struct {
			Matcher string `json:"matcher"`
			Hooks   []struct {
				Type    string `json:"type"`
				Command string `json:"command"`
				Timeout int    `json:"timeout"`
			} `json:"hooks"`
		} `json:"PreToolUse"`
		Stop []struct {
			Type    string `json:"type"`
			Command string `json:"command"`
			Timeout int    `json:"timeout"`
		} `json:"Stop"`
	}
	if err := json.Unmarshal(raw, &hooksDoc); err != nil {
		t.Fatalf("decode hooks.json: %v\n%s", err, string(raw))
	}
	hookCfg, ok := hooksDoc["orbit-in-turn-inject"]
	if !ok || len(hookCfg.PreInvocation) != 1 || len(hookCfg.Stop) != 1 || len(hookCfg.PreToolUse) != 1 {
		t.Fatalf("unexpected hooks.json structure: %+v\n%s", hooksDoc, string(raw))
	}
	wantCmd := shellQuoteExecutable("/usr/local/bin/h8o") + " bus agy-hook"
	if hookCfg.PreInvocation[0].Command != wantCmd || hookCfg.Stop[0].Command != wantCmd {
		t.Fatalf("unexpected PreInvocation/Stop command: %+v", hookCfg)
	}
	preTool := hookCfg.PreToolUse[0]
	if preTool.Matcher != "invoke_subagent|define_subagent|swarm|schedule" ||
		len(preTool.Hooks) != 1 ||
		preTool.Hooks[0].Type != "command" ||
		preTool.Hooks[0].Command != wantCmd ||
		preTool.Hooks[0].Timeout != 2 {
		t.Fatalf("unexpected PreToolUse group: %+v", preTool)
	}

	drv := NewAdapterDriver(protocol.AdapterAgy, AgyDriverConfig{AgyBridgeDir: bridgeDir})
	if !hasAddDirArg(drv.cfg.Args, bridgeDir) {
		t.Fatalf("expected --add-dir %s in args %v", bridgeDir, drv.cfg.Args)
	}

	var gotAuth, gotMachine string
	var gotBody map[string]string
	hubSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/runner/in-turn/drain" {
			http.NotFound(w, r)
			return
		}
		gotAuth = r.Header.Get("Authorization")
		gotMachine = r.Header.Get("X-Orbit-Machine-Id")
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		_ = json.NewEncoder(w).Encode(AgyHookDrainResponse{
			Items: []AgyHookDrainItem{{Source: "human", Body: "check migrations"}},
		})
	}))
	t.Cleanup(hubSrv.Close)

	r, err := New(context.Background(), Config{
		MachineID:    "mac-node",
		HubHTTPURL:   hubSrv.URL,
		BearerToken:  "secret-tok",
		DataDir:      tmp,
		OutboxDBPath: filepath.Join(tmp, "outbox.db"),
		SocketPath:   "none",
		Driver:       drv,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.outbox.Close() })

	att := &attemptContext{
		dispatch: protocol.AttemptDispatchFrame{
			AttemptID:  "att_agy_1",
			TaskID:     "tsk_agy_1",
			LeaseToken: "lease_agy_1",
			Adapter:    protocol.AdapterAgy,
		},
		doneCh: make(chan struct{}),
	}
	r.mu.Lock()
	r.attempts[att.dispatch.AttemptID] = att
	r.sessionOwner["conv_agy_1"] = att.dispatch.AttemptID
	r.mu.Unlock()

	// invocationNum=0 must no-op locally.
	if resp := r.HandleAgyHookDrain(context.Background(), AgyHookDrainRequest{
		HookEventName:  "PreInvocation",
		ConversationID: "conv_agy_1",
		InvocationNum:  0,
	}); len(resp.Items) != 0 {
		t.Fatalf("expected empty drain on invocationNum=0, got %+v", resp)
	}

	// invocationNum=1 drains directly from Hub.
	resp := r.HandleAgyHookDrain(context.Background(), AgyHookDrainRequest{
		HookEventName:  "PreInvocation",
		ConversationID: "conv_agy_1",
		InvocationNum:  1,
	})
	if len(resp.Items) != 1 || resp.Items[0].Body != "check migrations" {
		t.Fatalf("unexpected drain response: %+v", resp)
	}
	if gotAuth != "Bearer secret-tok" || gotMachine != "mac-node" || gotBody["taskId"] != "tsk_agy_1" || gotBody["leaseToken"] != "lease_agy_1" {
		t.Fatalf("unexpected Hub drain request: auth=%q machine=%q body=%+v", gotAuth, gotMachine, gotBody)
	}
}
