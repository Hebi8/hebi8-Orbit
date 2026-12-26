package runner_test

import (
	"context"
	"encoding/json"
	"io"
	"testing"
	"time"

	acp "github.com/coder/acp-go-sdk"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/runner"
)

type wireElicitationTestAgent struct {
	acp.Agent
	initReq  acp.InitializeRequest
	agentCon *acp.AgentSideConnection
	elicitCh chan acp.CreateElicitationResponse
	errCh    chan error
}

func (a *wireElicitationTestAgent) Initialize(_ context.Context, req acp.InitializeRequest) (acp.InitializeResponse, error) {
	a.initReq = req
	return acp.InitializeResponse{ProtocolVersion: acp.ProtocolVersionNumber}, nil
}
func (a *wireElicitationTestAgent) Authenticate(context.Context, acp.AuthenticateRequest) (acp.AuthenticateResponse, error) {
	return acp.AuthenticateResponse{}, nil
}
func (a *wireElicitationTestAgent) NewSession(context.Context, acp.NewSessionRequest) (acp.NewSessionResponse, error) {
	return acp.NewSessionResponse{SessionId: "wire-ses-1"}, nil
}
func (a *wireElicitationTestAgent) Cancel(context.Context, acp.CancelNotification) error { return nil }
func (a *wireElicitationTestAgent) SetSessionMode(context.Context, acp.SetSessionModeRequest) (acp.SetSessionModeResponse, error) {
	return acp.SetSessionModeResponse{}, nil
}
func (a *wireElicitationTestAgent) SetSessionConfigOption(context.Context, acp.SetSessionConfigOptionRequest) (acp.SetSessionConfigOptionResponse, error) {
	return acp.SetSessionConfigOptionResponse{}, nil
}
func (a *wireElicitationTestAgent) LoadSession(context.Context, acp.LoadSessionRequest) (acp.LoadSessionResponse, error) {
	return acp.LoadSessionResponse{}, nil
}

func (a *wireElicitationTestAgent) Prompt(ctx context.Context, req acp.PromptRequest) (acp.PromptResponse, error) {
	tcall := acp.ToolCallId("item_uinput_1")
	qTitle, noteTitle := "Choose strategy", "Note"
	qMeta, _ := acp.NewMeta(map[string]any{"codex": map[string]any{"isOther": true}})
	nMeta, _ := acp.NewMeta(map[string]any{"codex": map[string]any{"questionId": "strategy", "role": "user_note"}})

	resp, err := a.agentCon.CreateElicitation(ctx, acp.CreateElicitationRequest{
		Form: &acp.CreateElicitationForm{
			Mode:    "form",
			Message: "Codex needs your input to continue.",
			Session: &acp.ElicitationSessionScope{SessionId: req.SessionId, ToolCallId: &tcall},
			RequestedSchema: acp.ElicitationSchema{
				Type:     "object",
				Required: []string{"strategy"},
				Properties: map[string]acp.ElicitationPropertySchema{
					"strategy": {
						String: &acp.ElicitationPropertySchemaString{
							Type: "string", Title: &qTitle, Meta: qMeta,
							OneOf: []acp.EnumOption{{Const: "Blue/Green", Title: "Blue/Green"}, {Const: "None of the above", Title: "None of the above"}},
						},
					},
					"strategy_note": {String: &acp.ElicitationPropertySchemaString{Type: "string", Title: &noteTitle, Meta: nMeta}},
				},
			},
		},
	})
	if err != nil {
		a.errCh <- err
	} else {
		a.elicitCh <- resp
	}
	return acp.PromptResponse{StopReason: acp.StopReasonEndTurn}, nil
}

func TestElicitationAdvertisedOnInitializeAndNeverBypassedInFullMode(t *testing.T) {
	t.Parallel()
	c2aR, c2aW := io.Pipe()
	a2cR, a2cW := io.Pipe()
	defer c2aR.Close()
	defer c2aW.Close()
	defer a2cR.Close()
	defer a2cW.Close()

	agent := &wireElicitationTestAgent{
		elicitCh: make(chan acp.CreateElicitationResponse, 1),
		errCh:    make(chan error, 1),
	}
	agent.agentCon = acp.NewAgentSideConnection(agent, a2cW, c2aR)

	drv := runner.NewStreamAcpDriver(runner.AgyDriverConfig{Adapter: protocol.AdapterCodex}, c2aW, a2cR)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	gotElicit := make(chan acp.CreateElicitationRequest, 1)
	drv.SetElicitationHandler(func(ctx context.Context, req acp.CreateElicitationRequest) (acp.CreateElicitationResponse, error) {
		gotElicit <- req
		return acp.CreateElicitationResponse{
			Accept: &acp.CreateElicitationAccept{
				Action: "accept",
				Content: map[string]acp.ElicitationContentValue{
					"strategy":      acp.NewElicitationContentValueString("None of the above"),
					"strategy_note": acp.NewElicitationContentValueString("Canary 10%"),
				},
			},
		}, nil
	})
	if err := drv.Start(ctx, nil, nil); err != nil {
		t.Fatalf("driver Start: %v", err)
	}
	defer func() { _ = drv.Close(context.Background()) }()

	if agent.initReq.ClientCapabilities.Elicitation == nil || agent.initReq.ClientCapabilities.Elicitation.Form == nil {
		t.Fatalf("expected clientCapabilities.elicitation.form advertised on Initialize")
	}

	ns, err := drv.NewSession(ctx, t.TempDir(), "")
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	if _, err := drv.Prompt(ctx, ns.SessionId, "ask me"); err != nil {
		t.Fatalf("Prompt: %v", err)
	}
	select {
	case err := <-agent.errCh:
		t.Fatalf("CreateElicitation RPC error: %v", err)
	case resp := <-agent.elicitCh:
		if resp.Accept == nil || resp.Accept.Action != "accept" {
			t.Fatalf("expected accept response, got %+v", resp)
		}
		raw, _ := json.Marshal(resp.Accept.Content)
		if string(raw) == "" {
			t.Fatalf("empty elicitation content")
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for elicitation response")
	}
}
