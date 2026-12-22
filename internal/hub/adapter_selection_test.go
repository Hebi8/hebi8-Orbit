package hub_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

func pairTestRunner(t *testing.T, ts *httptest.Server, devHdrs map[string]string, proposedID string) (string, string) {
	t.Helper()
	codeResp := doOnbJSONReq(t, ts, http.MethodPost, "/api/pairing/codes", protocol.CreatePairingCodeRequest{
		Scope: protocol.PairingScopeRunner,
	}, devHdrs)
	var created protocol.CreatePairingCodeResponse
	if err := json.NewDecoder(codeResp.Body).Decode(&created); err != nil {
		t.Fatal(err)
	}
	codeResp.Body.Close()
	claimResp := doOnbJSONReq(t, ts, http.MethodPost, "/api/pairing/claim", protocol.ClaimPairingRequest{
		Code:       created.Code,
		WantRunner: true,
		Machine: &protocol.ClaimMachineInfo{
			ProposedID:  proposedID,
			DisplayName: proposedID,
			OS:          "linux",
			Arch:        "amd64",
		},
	}, map[string]string{"X-Orbit-Request": "1"})
	var claimed protocol.ClaimPairingResponse
	if err := json.NewDecoder(claimResp.Body).Decode(&claimed); err != nil {
		t.Fatal(err)
	}
	claimResp.Body.Close()
	if claimResp.StatusCode != http.StatusOK || claimed.RunnerToken == "" || claimed.MachineID == "" {
		t.Fatalf("pairTestRunner failed: status=%d resp=%+v", claimResp.StatusCode, claimed)
	}
	return claimed.MachineID, claimed.RunnerToken
}

func TestVirtualProjectAutoPicksReadyReportedAdapter(t *testing.T) {
	t.Parallel()
	_, ts, _, _ := newOnboardingTestServer(t, true)
	devHdrs := map[string]string{
		"X-Orbit-Dev-Token": "test-dev-token-secret",
		"X-Orbit-Request":   "1",
	}

	machID, runnerTok := pairTestRunner(t, ts, devHdrs, "claude-only-node")

	// Connect a runner advertising ONLY claude (no agy)
	wsBase := "ws" + strings.TrimPrefix(ts.URL, "http")
	dialCtx, dialCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer dialCancel()
	rc, _, err := websocket.Dial(dialCtx, wsBase+"/ws/runner", &websocket.DialOptions{
		HTTPHeader: http.Header{
			"X-Orbit-Machine-Id": []string{machID},
			"Authorization":      []string{"Bearer " + runnerTok},
		},
	})
	if err != nil {
		t.Fatalf("dial /ws/runner failed: %v", err)
	}
	defer rc.CloseNow()

	helloBytes, _ := json.Marshal(protocol.RunnerHelloFrame{
		Type:             protocol.RunnerMsgHello,
		ProtocolVersion:  1,
		MachineID:        machID,
		RunnerInstanceID: "run_claude_only",
		Adapters:         []protocol.Adapter{protocol.AdapterClaude},
		AgentProbes: []protocol.AgentProbe{
			{Adapter: protocol.AdapterClaude, State: protocol.AgentStateReady, Enabled: true},
		},
	})
	if err := rc.Write(dialCtx, websocket.MessageText, helloBytes); err != nil {
		t.Fatalf("send runner hello: %v", err)
	}
	// Wait for hub.welcome so runner registration is complete
	if _, _, err := rc.Read(dialCtx); err != nil {
		t.Fatalf("read hub.welcome: %v", err)
	}

	// POST /api/projects/_pa/tasks WITHOUT adapter MUST auto-pick claude instead of failing with agy!
	resp := doOnbJSONReq(t, ts, http.MethodPost, "/api/projects/_pa/tasks", protocol.CreateTaskRequest{
		Goal:      "summarize workspace",
		MachineID: machID,
	}, devHdrs)
	var created protocol.CreateTaskResponse
	_ = json.NewDecoder(resp.Body).Decode(&created)
	resp.Body.Close()
	if resp.StatusCode != http.StatusCreated || created.Attempt == nil {
		t.Fatalf("expected 201 for _pa auto-picked claude, got status=%d resp=%+v", resp.StatusCode, created)
	}
	if created.Attempt.Adapter != protocol.AdapterClaude {
		t.Fatalf("expected auto-picked adapter claude, got %q", created.Attempt.Adapter)
	}
}
