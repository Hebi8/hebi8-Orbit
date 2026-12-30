package hub_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/Hebi8/hebi8-Orbit/internal/hub"
	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/runner"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

func newAgentAuthTestHub(t *testing.T) (*hub.Server, *httptest.Server, *store.Store, string) {
	t.Helper()
	ctx := context.Background()
	tmp := t.TempDir()
	cfgDir := filepath.Join(tmp, "cfg")
	dataDir := filepath.Join(tmp, "data")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatal(err)
	}

	runnerToken := "ort_agent_auth_test_token_123456"
	sum := sha256.Sum256([]byte(runnerToken))
	tokenHash := "sha256:" + hex.EncodeToString(sum[:])

	machinesYAML := fmt.Sprintf(`schemaVersion: 1
machines:
  primary-box:
    displayName: "primary-box"
    transport: local_ws
    tokenHash: %q
    capabilities: [primary-dev]
  legacy-box:
    displayName: "legacy-box"
    transport: remote_ws
    tokenHash: %q
    capabilities: [aux-node]
  deploy-vps:
    displayName: "deploy-vps"
    transport: ssh_outbound
    capabilities: [deploy-node]
`, tokenHash, tokenHash)
	if err := os.WriteFile(filepath.Join(cfgDir, "machines.yaml"), []byte(machinesYAML), 0o600); err != nil {
		t.Fatal(err)
	}

	st, err := store.Open(ctx, filepath.Join(dataDir, "orbit.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	cfg := protocol.DefaultHubConfig()
	cfg.ConfigDir = cfgDir
	cfg.DataDir = dataDir
	cfg.DevToken = "test-dev-token-secret"
	cfg.HubOrigin = "https://orbit.example.ts.net"
	cfg.AllowedTailscaleLogins = []string{"alice@example.com"}
	cfg.RyugiPollIntervalSeconds = 0

	srv, err := hub.NewServer(ctx, hub.ServerOptions{
		HubConfig: cfg,
		Store:     st,
	})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(func() {
		srv.Shutdown()
		ts.Close()
	})
	return srv, ts, st, runnerToken
}

func connectMockRunnerWS(t *testing.T, ts *httptest.Server, machineID, bearerToken string, caps []string) (*websocket.Conn, context.CancelFunc) {
	t.Helper()
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws/runner?machineId=" + machineID
	ctx, cancel := context.WithCancel(context.Background())
	conn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{
			"Authorization": {"Bearer " + bearerToken},
		},
	})
	if err != nil {
		cancel()
		t.Fatalf("dial runner ws (%s): %v", machineID, err)
	}

	hello := protocol.RunnerHelloFrame{
		Type:                     protocol.RunnerMsgHello,
		ProtocolVersion:          1,
		MachineID:                machineID,
		RunnerInstanceID:         "run_mock_" + machineID,
		RunnerVersion:            "0.3.2",
		Capabilities:             caps,
		LiveAttempts:             []protocol.LiveAttemptInfo{},
		LivePendingApprovalIDs:   []string{},
		HandledApprovalDecisions: []protocol.HandledApprovalDecision{},
		Resources:                map[string]protocol.ResourceState{},
	}
	raw, _ := json.Marshal(hello)
	if err := conn.Write(ctx, websocket.MessageText, raw); err != nil {
		cancel()
		t.Fatalf("write runner.hello: %v", err)
	}
	if _, _, err := conn.Read(ctx); err != nil {
		cancel()
		t.Fatalf("read hub.welcome: %v", err)
	}
	t.Cleanup(func() {
		cancel()
		_ = conn.Close(websocket.StatusNormalClosure, "test done")
	})
	return conn, cancel
}

func openTestClientWS(t *testing.T, ts *httptest.Server, devHdrs map[string]string) (chan protocol.WSServerMessage, func()) {
	t.Helper()
	wsTicketResp := doOnbJSONReq(t, ts, http.MethodPost, "/api/ws-ticket", nil, devHdrs)
	if wsTicketResp.StatusCode != http.StatusOK {
		t.Fatalf("ws-ticket status: %d", wsTicketResp.StatusCode)
	}
	var ticket protocol.WSTicketResponse
	_ = json.NewDecoder(wsTicketResp.Body).Decode(&ticket)
	wsTicketResp.Body.Close()

	wsCtx, cancelWS := context.WithCancel(context.Background())
	clientWSURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws/client?ticket=" + ticket.Ticket
	clientConn, _, err := websocket.Dial(wsCtx, clientWSURL, nil)
	if err != nil {
		cancelWS()
		t.Fatalf("dial client ws: %v", err)
	}

	msgs := make(chan protocol.WSServerMessage, 256)
	go func() {
		for {
			_, raw, rerr := clientConn.Read(wsCtx)
			if rerr != nil {
				return
			}
			var msg protocol.WSServerMessage
			if json.Unmarshal(raw, &msg) == nil {
				msgs <- msg
			}
		}
	}()
	// Wait until replay_end so live Phase 2 ephemeral channel is active.
	timer := time.NewTimer(3 * time.Second)
	defer timer.Stop()
	for {
		select {
		case msg := <-msgs:
			if msg.Type == protocol.WSMessageReplayEnd {
				return msgs, func() {
					cancelWS()
					_ = clientConn.Close(websocket.StatusNormalClosure, "done")
				}
			}
		case <-timer.C:
			cancelWS()
			_ = clientConn.Close(websocket.StatusNormalClosure, "timeout")
			t.Fatalf("timed out waiting for replay_end")
		}
	}
}

func TestHubAgentAuthGuardsAndValidation(t *testing.T) {
	t.Parallel()
	_, ts, _, runnerToken := newAgentAuthTestHub(t)
	devHdrs := map[string]string{"X-Orbit-Dev-Token": "test-dev-token-secret", "X-Orbit-Request": "1"}

	// 1. Unauthenticated & Runner bearer token (ort_) -> 401
	resp := doOnbJSONReq(t, ts, http.MethodPost, "/api/machines/primary-box/agents/claude/auth/start", map[string]any{}, map[string]string{
		"X-Orbit-Request": "1",
	})
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 unauthenticated, got %d", resp.StatusCode)
	}
	resp.Body.Close()

	resp = doOnbJSONReq(t, ts, http.MethodPost, "/api/machines/primary-box/agents/claude/auth/start", map[string]any{}, map[string]string{
		"Authorization":   "Bearer " + runnerToken,
		"X-Orbit-Request": "1",
	})
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 for runner ort_ token on /api, got %d", resp.StatusCode)
	}
	resp.Body.Close()

	// 2. Missing X-Orbit-Request CSRF header on POST -> 403
	resp = doOnbJSONReq(t, ts, http.MethodPost, "/api/machines/primary-box/agents/claude/auth/start", map[string]any{}, map[string]string{
		"X-Orbit-Dev-Token": "test-dev-token-secret",
	})
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 missing X-Orbit-Request, got %d", resp.StatusCode)
	}
	resp.Body.Close()

	// 3. PA actor & delegate/runner proxy headers forbidden -> 403 (Important #6)
	for _, hdrs := range []map[string]string{
		{"X-Orbit-Dev-Token": "test-dev-token-secret", "X-Orbit-Request": "1", "X-Orbit-Actor-Kind": "pa"},
		{"X-Orbit-Dev-Token": "test-dev-token-secret", "X-Orbit-Request": "1", "X-Orbit-Delegate-Token": "del_abc"},
		{"X-Orbit-Dev-Token": "test-dev-token-secret", "X-Orbit-Request": "1", "X-Orbit-Runner-Instance-Id": "run_abc"},
	} {
		resp = doOnbJSONReq(t, ts, http.MethodPost, "/api/machines/primary-box/agents/claude/auth/start", map[string]any{}, hdrs)
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("expected 403 for non-human/proxy headers %+v, got %d", hdrs, resp.StatusCode)
		}
		resp.Body.Close()
	}

	// 4. Invalid adapter -> 400
	resp = doOnbJSONReq(t, ts, http.MethodPost, "/api/machines/primary-box/agents/ssh_deploy/auth/start", map[string]any{}, devHdrs)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 invalid adapter, got %d", resp.StatusCode)
	}
	resp.Body.Close()

	// 5. Unknown machine -> 404
	resp = doOnbJSONReq(t, ts, http.MethodPost, "/api/machines/unknown-box/agents/claude/auth/start", map[string]any{}, devHdrs)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 unknown machine, got %d", resp.StatusCode)
	}
	resp.Body.Close()

	// 6. ssh_outbound machine -> 400 ERR_UNSUPPORTED_TRANSPORT
	resp = doOnbJSONReq(t, ts, http.MethodPost, "/api/machines/deploy-vps/agents/claude/auth/start", map[string]any{}, devHdrs)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for ssh_outbound machine, got %d", resp.StatusCode)
	}
	var apiErr protocol.APIError
	_ = json.NewDecoder(resp.Body).Decode(&apiErr)
	resp.Body.Close()
	if apiErr.Code != "ERR_UNSUPPORTED_TRANSPORT" {
		t.Fatalf("expected ERR_UNSUPPORTED_TRANSPORT, got %+v", apiErr)
	}

	// 7. Offline runner -> 503
	resp = doOnbJSONReq(t, ts, http.MethodPost, "/api/machines/primary-box/agents/claude/auth/start", map[string]any{}, devHdrs)
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 offline runner, got %d", resp.StatusCode)
	}
	resp.Body.Close()

	// 8. Legacy runner without agent_auth.v1 -> 501
	connectMockRunnerWS(t, ts, "legacy-box", runnerToken, []string{protocol.RunnerCapAgentsV1})
	resp = doOnbJSONReq(t, ts, http.MethodPost, "/api/machines/legacy-box/agents/claude/auth/start", map[string]any{}, devHdrs)
	if resp.StatusCode != http.StatusNotImplemented {
		t.Fatalf("expected 501 missing capability, got %d", resp.StatusCode)
	}
	resp.Body.Close()

	// 9. Connected runner with v1-only capability: multi-provider Pi/OpenCode start returns 501 ERR_CAPABILITY_UNSUPPORTED.
	connectMockRunnerWS(t, ts, "primary-box", runnerToken, []string{protocol.RunnerCapAgentsV1, protocol.RunnerCapAgentAuthV1})
	for _, adp := range []string{"pi", "opencode"} {
		resp = doOnbJSONReq(t, ts, http.MethodPost, "/api/machines/primary-box/agents/"+adp+"/auth/start", map[string]any{}, devHdrs)
		var v2Err protocol.APIError
		_ = json.NewDecoder(resp.Body).Decode(&v2Err)
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotImplemented || v2Err.Code != "ERR_CAPABILITY_UNSUPPORTED" {
			t.Fatalf("expected 501 ERR_CAPABILITY_UNSUPPORTED for %s on v1-only runner, got %d %+v", adp, resp.StatusCode, v2Err)
		}
	}
	// Reject empty input on v1-capable runner.
	resp = doOnbJSONReq(t, ts, http.MethodPost, "/api/machines/primary-box/agents/claude/auth/auth_123/input", map[string]any{}, devHdrs)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 empty input, got %d", resp.StatusCode)
	}
	resp.Body.Close()

	// 10. Runner advertising agent_auth.v2 passes Pi start gate and forwards RunnerRPCAgentAuthStart.
	v2Conn, _ := connectMockRunnerWS(t, ts, "legacy-box", runnerToken, []string{protocol.RunnerCapAgentsV1, protocol.RunnerCapAgentAuthV1, protocol.RunnerCapAgentAuthV2})
	go func() {
		_, raw, err := v2Conn.Read(context.Background())
		if err != nil {
			return
		}
		var rpc protocol.RunnerRPCFrame
		if json.Unmarshal(raw, &rpc) == nil && rpc.Op == protocol.RunnerRPCAgentAuthStart {
			resBytes, _ := json.Marshal(protocol.RunnerRPCResultFrame{
				Type: protocol.RunnerMsgRPCResult, RequestID: rpc.RequestID, OK: true,
				Data: map[string]any{"session": protocol.AgentAuthSessionView{
					SessionID: "auth_pi_v2_01", MachineID: "legacy-box", Adapter: protocol.AdapterPi,
					Status: protocol.AgentAuthStarting, Version: 1, UpdatedAt: time.Now().UnixMilli(),
				}},
			})
			_ = v2Conn.Write(context.Background(), websocket.MessageText, resBytes)
		}
	}()
	resp = doOnbJSONReq(t, ts, http.MethodPost, "/api/machines/legacy-box/agents/pi/auth/start", map[string]any{}, devHdrs)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for Pi auth start on agent_auth.v2 runner, got %d", resp.StatusCode)
	}
}

// Important #1: GET status MUST be strictly read-only (never advance Hub cache or swallow subsequent runner push),
// and concurrent version updates must serialize in strictly ascending order across ephemeral WS & SQLite.
func TestHubAgentAuthGETReadOnlyAndSerializedOrdering(t *testing.T) {
	t.Parallel()
	_, ts, st, runnerToken := newAgentAuthTestHub(t)
	devHdrs := map[string]string{"X-Orbit-Dev-Token": "test-dev-token-secret", "X-Orbit-Request": "1"}

	runnerConn, _ := connectMockRunnerWS(t, ts, "primary-box", runnerToken, []string{protocol.RunnerCapAgentsV1, protocol.RunnerCapAgentAuthV1})
	wsMsgs, closeWS := openTestClientWS(t, ts, devHdrs)
	defer closeWS()

	const sessID = "auth_get_ro_01"
	rpcDone := make(chan struct{})
	go func() {
		defer close(rpcDone)
		_, raw, err := runnerConn.Read(context.Background())
		if err != nil {
			return
		}
		var req protocol.RunnerRPCFrame
		if json.Unmarshal(raw, &req) != nil || req.Op != protocol.RunnerRPCAgentAuthStatus {
			return
		}
		// GET returns v2 authorization BEFORE the runner pushes v2 over WS!
		res := protocol.RunnerRPCResultFrame{
			Type: protocol.RunnerMsgRPCResult, RequestID: req.RequestID, OK: true,
			Data: map[string]any{"session": protocol.AgentAuthSessionView{
				SessionID: sessID, MachineID: "primary-box", Adapter: protocol.AdapterCodex,
				Status: protocol.AgentAuthAuthorization, Version: 2, SelectedMethodID: "codex_device_auth",
				AuthorizationURL: "https://auth.openai.com/codex/device", UserCode: "GETR-2222", UpdatedAt: time.Now().UnixMilli(),
			}},
		}
		b, _ := json.Marshal(res)
		_ = runnerConn.Write(context.Background(), websocket.MessageText, b)
	}()

	getResp := doOnbJSONReq(t, ts, http.MethodGet, "/api/machines/primary-box/agents/codex/auth/"+sessID, nil, devHdrs)
	<-rpcDone
	if getResp.StatusCode != http.StatusOK {
		t.Fatalf("GET status failed: %d", getResp.StatusCode)
	}
	getResp.Body.Close()

	// Now Runner pushes v2 (authorization) and v3 (authenticated) — neither may be swallowed by the earlier GET!
	for _, view := range []protocol.AgentAuthSessionView{
		{SessionID: sessID, MachineID: "primary-box", Adapter: protocol.AdapterCodex, Status: protocol.AgentAuthAuthorization, Version: 2, SelectedMethodID: "codex_device_auth", AuthorizationURL: "https://auth.openai.com/codex/device", UserCode: "GETR-2222", UpdatedAt: time.Now().UnixMilli()},
		{SessionID: sessID, MachineID: "primary-box", Adapter: protocol.AdapterCodex, Status: protocol.AgentAuthAuthenticated, Version: 3, SelectedMethodID: "codex_device_auth", UpdatedAt: time.Now().UnixMilli() + 1},
	} {
		b, _ := json.Marshal(protocol.RunnerAgentAuthUpdateFrame{Type: protocol.RunnerMsgAgentAuthUpdate, MachineID: "primary-box", Session: view})
		if err := runnerConn.Write(context.Background(), websocket.MessageText, b); err != nil {
			t.Fatalf("write runner update: %v", err)
		}
	}

	var gotVersions []int64
	timer := time.NewTimer(4 * time.Second)
	defer timer.Stop()
	for len(gotVersions) < 2 {
		select {
		case msg := <-wsMsgs:
			if msg.Type == protocol.WSMessageAgentAuth && msg.AgentAuth != nil && msg.AgentAuth.SessionID == sessID {
				gotVersions = append(gotVersions, msg.AgentAuth.Version)
			}
		case <-timer.C:
			t.Fatalf("expected v2 and v3 ephemeral WS frames (GET must not swallow v2), got versions=%v", gotVersions)
		}
	}
	if gotVersions[0] != 2 || gotVersions[1] != 3 {
		t.Fatalf("expected strictly ascending versions [2 3], got %v", gotVersions)
	}

	// Verify SQLite events also recorded [2 3] in strictly ascending order.
	maxSeq, _ := st.MaxEventSeq(context.Background())
	events, _ := st.ListEventsPage(context.Background(), 0, maxSeq, 100)
	var dbVersions []int64
	for _, ev := range events {
		if ev.Kind == protocol.EventAgentAuthUpdated && ev.Payload["sessionId"] == sessID {
			if vf, ok := ev.Payload["version"].(float64); ok {
				dbVersions = append(dbVersions, int64(vf))
			}
		}
	}
	if len(dbVersions) != 2 || dbVersions[0] != 2 || dbVersions[1] != 3 {
		t.Fatalf("expected SQLite versions [2 3], got %v", dbVersions)
	}
}

// Important #2: Composite (machineId, adapter, sessionId) isolation prevents cross-machine collision,
// and RPC responses with mismatched sessionId/adapter/machineId are rejected with 502 ERR_AGENT_AUTH.
func TestHubAgentAuthCrossMachineIsolationAndRPCIdentityCheck(t *testing.T) {
	t.Parallel()
	_, ts, _, runnerToken := newAgentAuthTestHub(t)
	devHdrs := map[string]string{"X-Orbit-Dev-Token": "test-dev-token-secret", "X-Orbit-Request": "1"}

	connA, _ := connectMockRunnerWS(t, ts, "primary-box", runnerToken, []string{protocol.RunnerCapAgentsV1, protocol.RunnerCapAgentAuthV1})
	connB, _ := connectMockRunnerWS(t, ts, "legacy-box", runnerToken, []string{protocol.RunnerCapAgentsV1, protocol.RunnerCapAgentAuthV1})
	wsMsgs, closeWS := openTestClientWS(t, ts, devHdrs)
	defer closeWS()

	// 1. Both machines push the exact same sessionId ("auth_shared_01") — neither should overwrite/block the other.
	const sharedID = "auth_shared_01"
	for _, item := range []struct {
		conn *websocket.Conn
		mid  string
	}{
		{connA, "primary-box"},
		{connB, "legacy-box"},
	} {
		upd := protocol.RunnerAgentAuthUpdateFrame{
			Type:      protocol.RunnerMsgAgentAuthUpdate,
			MachineID: item.mid,
			Session: protocol.AgentAuthSessionView{
				SessionID:        sharedID,
				MachineID:        item.mid,
				Adapter:          protocol.AdapterCodex,
				Status:           protocol.AgentAuthAuthorization,
				Version:          2,
				SelectedMethodID: "codex_device_auth",
				AuthorizationURL: "https://auth.openai.com/codex/device",
				UserCode:         "ISOL-1234",
				UpdatedAt:        time.Now().UnixMilli(),
			},
		}
		b, _ := json.Marshal(upd)
		if err := item.conn.Write(context.Background(), websocket.MessageText, b); err != nil {
			t.Fatalf("write update for %s: %v", item.mid, err)
		}
	}

	seenMachines := map[string]bool{}
	timer := time.NewTimer(3 * time.Second)
	for len(seenMachines) < 2 {
		select {
		case msg := <-wsMsgs:
			if msg.Type == protocol.WSMessageAgentAuth && msg.AgentAuth != nil && msg.AgentAuth.SessionID == sharedID {
				seenMachines[msg.AgentAuth.MachineID] = true
			}
		case <-timer.C:
			t.Fatalf("expected both machines to publish independently for same sessionId, saw=%+v", seenMachines)
		}
	}
	timer.Stop()

	// 2. Mismatched RPC response (wrong sessionId / adapter / machineId) must be rejected with 502.
	for _, badSess := range []protocol.AgentAuthSessionView{
		{SessionID: "auth_wrong_id", MachineID: "primary-box", Adapter: protocol.AdapterCodex, Status: protocol.AgentAuthStarting, Version: 1},
		{SessionID: "auth_req_01", MachineID: "primary-box", Adapter: protocol.AdapterClaude, Status: protocol.AgentAuthStarting, Version: 1},
		{SessionID: "auth_req_01", MachineID: "legacy-box", Adapter: protocol.AdapterCodex, Status: protocol.AgentAuthStarting, Version: 1},
	} {
		done := make(chan struct{})
		bs := badSess
		go func() {
			defer close(done)
			_, raw, err := connA.Read(context.Background())
			if err != nil {
				return
			}
			var req protocol.RunnerRPCFrame
			if json.Unmarshal(raw, &req) != nil {
				return
			}
			res := protocol.RunnerRPCResultFrame{
				Type:      protocol.RunnerMsgRPCResult,
				RequestID: req.RequestID,
				OK:        true,
				Data:      map[string]any{"session": bs},
			}
			b, _ := json.Marshal(res)
			_ = connA.Write(context.Background(), websocket.MessageText, b)
		}()

		resp := doOnbJSONReq(t, ts, http.MethodGet, "/api/machines/primary-box/agents/codex/auth/auth_req_01", nil, devHdrs)
		<-done
		if resp.StatusCode != http.StatusBadGateway {
			t.Fatalf("expected 502 for mismatched RPC identity %+v, got %d", bs, resp.StatusCode)
		}
		resp.Body.Close()
	}
}

// Blocker #2 Hub per-method check: console-login accepts platform.claude.com and rejects claude.ai.
func TestHubAgentAuthEnforcesSelectedMethodURLAllowlist(t *testing.T) {
	t.Parallel()
	_, ts, _, runnerToken := newAgentAuthTestHub(t)
	devHdrs := map[string]string{"X-Orbit-Dev-Token": "test-dev-token-secret", "X-Orbit-Request": "1"}

	conn, _ := connectMockRunnerWS(t, ts, "primary-box", runnerToken, []string{protocol.RunnerCapAgentsV1, protocol.RunnerCapAgentAuthV1})
	wsMsgs, closeWS := openTestClientWS(t, ts, devHdrs)
	defer closeWS()

	// 1. console-login with platform.claude.com -> preserved; claude.ai -> stripped; agy loopback /oauth-callback -> preserved.
	nowMs := time.Now().UnixMilli()
	for _, view := range []protocol.AgentAuthSessionView{
		{SessionID: "auth_method_01", MachineID: "primary-box", Adapter: protocol.AdapterClaude, Status: protocol.AgentAuthAuthorization, Version: 2, SelectedMethodID: "console-login", AuthorizationURL: "https://platform.claude.com/oauth/authorize?code=true&client_id=demo&response_type=code&state=s1", UpdatedAt: nowMs},
		{SessionID: "auth_method_02", MachineID: "primary-box", Adapter: protocol.AdapterClaude, Status: protocol.AgentAuthAuthorization, Version: 2, SelectedMethodID: "console-login", AuthorizationURL: "https://claude.ai/oauth/authorize?code=true&client_id=demo&response_type=code&state=s2", UpdatedAt: nowMs},
		{SessionID: "auth_method_03", MachineID: "primary-box", Adapter: protocol.AdapterAgy, Status: protocol.AgentAuthAuthorization, Version: 2, SelectedMethodID: "agy_login", AuthorizationURL: "https://accounts.google.com/o/oauth2/auth?client_id=demo&redirect_uri=http%3A%2F%2F127.0.0.1%3A43210%2Foauth-callback&response_type=code&state=s3", UpdatedAt: nowMs},
	} {
		b, _ := json.Marshal(protocol.RunnerAgentAuthUpdateFrame{Type: protocol.RunnerMsgAgentAuthUpdate, MachineID: "primary-box", Session: view})
		if err := conn.Write(context.Background(), websocket.MessageText, b); err != nil {
			t.Fatalf("write update: %v", err)
		}
	}

	got := map[string]string{}
	timer := time.NewTimer(3 * time.Second)
	defer timer.Stop()
	for len(got) < 3 {
		select {
		case msg := <-wsMsgs:
			if msg.Type == protocol.WSMessageAgentAuth && msg.AgentAuth != nil {
				got[msg.AgentAuth.SessionID] = msg.AgentAuth.AuthorizationURL
			}
		case <-timer.C:
			t.Fatalf("timed out waiting for method allowlist frames: %+v", got)
		}
	}
	if !strings.HasPrefix(got["auth_method_01"], "https://platform.claude.com/oauth/authorize?") {
		t.Fatalf("expected console-login platform.claude.com URL accepted, got %q", got["auth_method_01"])
	}
	if got["auth_method_02"] != "" {
		t.Fatalf("expected console-login claude.ai URL stripped, got %q", got["auth_method_02"])
	}
	if !strings.HasPrefix(got["auth_method_03"], "https://accounts.google.com/o/oauth2/auth?") {
		t.Fatalf("expected agy loopback /oauth-callback URL accepted, got %q", got["auth_method_03"])
	}
}

func TestHubAgentAuthEndToEndFlowAndMinimalSQLiteHistory(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("shell script test requires unix")
	}

	srv, ts, st, runnerToken := newAgentAuthTestHub(t)
	devHdrs := map[string]string{"X-Orbit-Dev-Token": "test-dev-token-secret", "X-Orbit-Request": "1"}

	// The runner appends a directory and its machine-specific Unix socket name.
	tmp := shortTestDir(t, "h8oauth")
	codePath := filepath.Join(tmp, "code.txt")
	scriptPath := filepath.Join(tmp, "mock-claude.sh")
	const rawSubprocSecret = "RAW_SUBPROC_ECHO_SECRET_556677"
	if err := os.WriteFile(scriptPath, []byte(fmt.Sprintf(`#!/bin/sh
printf 'https://claude.ai/oauth/authorize?code=true&client_id=demo&response_type=code&state=hubtest\n'
printf 'Paste the authorization code here:\n'
read code
printf '%%s' "$code" > %q
printf 'done %s\n'
exit 0
`, codePath, rawSubprocSecret)), 0o755); err != nil {
		t.Fatal(err)
	}

	authMgr := runner.NewAgentAuthManager(runner.AgentAuthManagerConfig{
		MachineID: "primary-box",
		Timeout:   15 * time.Second,
		OnAuthenticated: func(_ context.Context, adp protocol.Adapter) (protocol.AgentProbe, bool) {
			return protocol.AgentProbe{Adapter: adp, State: protocol.AgentStateReady, Enabled: true}, true
		},
		ProbeACPFn: func(context.Context, protocol.Adapter) (runner.ACPAuthHandle, error) {
			return nil, errors.New("fallback to cli")
		},
		ResolveCLILoginFn: func(protocol.Adapter, string) (runner.CLIAuthLaunchSpec, error) {
			return runner.CLIAuthLaunchSpec{
				Bin:         scriptPath,
				AcceptsCode: true,
				MethodID:    "claude-ai-login",
			}, nil
		},
	})

	r, err := runner.New(context.Background(), runner.Config{
		MachineID:         "primary-box",
		HubWSURL:          "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws/runner",
		HubHTTPURL:        ts.URL,
		BearerToken:       runnerToken,
		DataDir:           filepath.Join(tmp, "runner-data"),
		SupportedAdapters: []protocol.Adapter{protocol.AdapterClaude},
		AgentManager:      runner.NewAgentManager(runner.AgentManagerConfig{DataDir: filepath.Join(tmp, "runner-data")}),
		QuotaCollector: runner.NewQuotaCollector(runner.QuotaCollectorConfig{
			ResolveMainCLI: func(protocol.Adapter) string { return "" },
			ClaudeTokenFn:  func(context.Context) string { return "" },
		}),
		AgentAuth: authMgr,
	})
	if err != nil {
		t.Fatalf("runner.New: %v", err)
	}
	runCtx, cancelRun := context.WithCancel(context.Background())
	if err := r.Start(runCtx); err != nil {
		cancelRun()
		t.Fatalf("runner.Start: %v", err)
	}
	t.Cleanup(func() {
		cancelRun()
		cctx, cc := context.WithTimeout(context.Background(), 5*time.Second)
		_ = r.Close(cctx)
		cc()
	})

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if srv.RunnerGateway().HasCapability("primary-box", protocol.RunnerCapAgentAuthV1) {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !srv.RunnerGateway().HasCapability("primary-box", protocol.RunnerCapAgentAuthV1) {
		t.Fatalf("runner failed to connect with agent_auth.v1")
	}

	wsMsgs, closeWS := openTestClientWS(t, ts, devHdrs)
	defer closeWS()

	startResp := doOnbJSONReq(t, ts, http.MethodPost, "/api/machines/primary-box/agents/claude/auth/start", protocol.StartAgentAuthRequest{}, devHdrs)
	if startResp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(startResp.Body)
		startResp.Body.Close()
		t.Fatalf("start auth failed (%d): %s", startResp.StatusCode, string(b))
	}
	var startBody protocol.AgentAuthSessionResponse
	_ = json.NewDecoder(startResp.Body).Decode(&startBody)
	startResp.Body.Close()
	sessID := startBody.Session.SessionID

	waitEphemeralStatus := func(want protocol.AgentAuthStatus) protocol.AgentAuthSessionView {
		t.Helper()
		timer := time.NewTimer(5 * time.Second)
		defer timer.Stop()
		for {
			select {
			case msg := <-wsMsgs:
				if msg.Type == protocol.WSMessageAgentAuth &&
					msg.AgentAuth != nil &&
					msg.AgentAuth.SessionID == sessID &&
					msg.AgentAuth.Status == want &&
					(want != protocol.AgentAuthAuthorization || msg.AgentAuth.AuthorizationURL != "") {
					return *msg.AgentAuth
				}
			case <-timer.C:
				t.Fatalf("timed out waiting for ephemeral agent_auth status=%s", want)
			}
		}
	}

	authView := waitEphemeralStatus(protocol.AgentAuthAuthorization)
	if !strings.HasPrefix(authView.AuthorizationURL, "https://claude.ai/oauth/authorize?") || !authView.AcceptsCode || authView.UserCode != "" {
		t.Fatalf("unexpected ephemeral authView: %+v", authView)
	}

	const secretCode = "super-secret-oauth-code-77777"
	inResp := doOnbJSONReq(t, ts, http.MethodPost, "/api/machines/primary-box/agents/claude/auth/"+sessID+"/input", protocol.SubmitAgentAuthInputRequest{
		Code: secretCode,
	}, devHdrs)
	if inResp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(inResp.Body)
		inResp.Body.Close()
		t.Fatalf("submit input failed (%d): %s", inResp.StatusCode, string(b))
	}
	rawInResp, _ := io.ReadAll(inResp.Body)
	inResp.Body.Close()
	if strings.Contains(string(rawInResp), secretCode) {
		t.Fatalf("secret code echoed in HTTP response")
	}

	waitEphemeralStatus(protocol.AgentAuthAuthenticated)

	maxSeq, _ := st.MaxEventSeq(context.Background())
	allEvents, err := st.ListEventsPage(context.Background(), 0, maxSeq, 200)
	if err != nil {
		t.Fatalf("ListEventsPage: %v", err)
	}
	foundAuthEvent := false
	for _, ev := range allEvents {
		raw, _ := json.Marshal(ev)
		s := string(raw)
		if strings.Contains(s, secretCode) || strings.Contains(s, rawSubprocSecret) {
			t.Fatalf("secret leaked into persisted SQLite event: %s", s)
		}
		if ev.Kind == protocol.EventAgentAuthUpdated && ev.Payload["sessionId"] == sessID {
			foundAuthEvent = true
			for _, forbidden := range []string{"authorizationUrl", "userCode", "authMethods", "message", "error", "errorCode"} {
				if _, exists := ev.Payload[forbidden]; exists {
					t.Fatalf("persistent SQLite agent.auth_updated must NOT contain %q: %+v", forbidden, ev.Payload)
				}
			}
		}
	}
	if !foundAuthEvent {
		t.Fatalf("expected minimal agent.auth_updated event in SQLite")
	}
}

func TestHubAgentAuthMonotonicVersionPreventsStartingRegression(t *testing.T) {
	t.Parallel()
	_, ts, st, runnerToken := newAgentAuthTestHub(t)
	devHdrs := map[string]string{"X-Orbit-Dev-Token": "test-dev-token-secret", "X-Orbit-Request": "1"}

	runnerConn, _ := connectMockRunnerWS(t, ts, "primary-box", runnerToken, []string{protocol.RunnerCapAgentsV1, protocol.RunnerCapAgentAuthV1})
	_, closeWS := openTestClientWS(t, ts, devHdrs)
	defer closeWS()

	const sessID = "auth_order_test_01"
	rpcHandled := make(chan struct{})
	go func() {
		defer close(rpcHandled)
		_, raw, err := runnerConn.Read(context.Background())
		if err != nil {
			return
		}
		var req protocol.RunnerRPCFrame
		if json.Unmarshal(raw, &req) != nil || req.Op != protocol.RunnerRPCAgentAuthStart {
			return
		}
		now := time.Now().UnixMilli()
		upd := protocol.RunnerAgentAuthUpdateFrame{
			Type:      protocol.RunnerMsgAgentAuthUpdate,
			MachineID: "primary-box",
			Session: protocol.AgentAuthSessionView{
				SessionID:        sessID,
				MachineID:        "primary-box",
				Adapter:          protocol.AdapterCodex,
				Status:           protocol.AgentAuthAuthorization,
				Version:          2,
				SelectedMethodID: "codex_device_auth",
				AuthorizationURL: "https://auth.openai.com/codex/device",
				UserCode:         "ORDR-2222",
				UpdatedAt:        now,
			},
		}
		bUpd, _ := json.Marshal(upd)
		_ = runnerConn.Write(context.Background(), websocket.MessageText, bUpd)
		time.Sleep(60 * time.Millisecond)

		res := protocol.RunnerRPCResultFrame{
			Type:      protocol.RunnerMsgRPCResult,
			RequestID: req.RequestID,
			OK:        true,
			Data: map[string]any{
				"session": protocol.AgentAuthSessionView{
					SessionID: sessID,
					MachineID: "primary-box",
					Adapter:   protocol.AdapterCodex,
					Status:    protocol.AgentAuthStarting,
					Version:   1,
					UpdatedAt: now - 10,
				},
			},
		}
		bRes, _ := json.Marshal(res)
		_ = runnerConn.Write(context.Background(), websocket.MessageText, bRes)
	}()

	startResp := doOnbJSONReq(t, ts, http.MethodPost, "/api/machines/primary-box/agents/codex/auth/start", protocol.StartAgentAuthRequest{}, devHdrs)
	<-rpcHandled
	if startResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", startResp.StatusCode)
	}
	var body protocol.AgentAuthSessionResponse
	_ = json.NewDecoder(startResp.Body).Decode(&body)
	startResp.Body.Close()

	if body.Session.Status != protocol.AgentAuthAuthorization || body.Session.Version != 2 {
		t.Fatalf("expected v2 authorization (no starting regression), got %+v", body.Session)
	}

	maxSeq, _ := st.MaxEventSeq(context.Background())
	events, _ := st.ListEventsPage(context.Background(), 0, maxSeq, 100)
	for _, ev := range events {
		if ev.Kind == protocol.EventAgentAuthUpdated && ev.Payload["sessionId"] == sessID {
			if ev.Payload["status"] == string(protocol.AgentAuthStarting) {
				t.Fatalf("stale starting event must not be recorded after v2 authorization: %+v", ev.Payload)
			}
		}
	}
}

func TestHubAgentAuthDefenseInDepthSanitizesRunnerPush(t *testing.T) {
	t.Parallel()
	_, ts, st, runnerToken := newAgentAuthTestHub(t)
	devHdrs := map[string]string{"X-Orbit-Dev-Token": "test-dev-token-secret", "X-Orbit-Request": "1"}

	conn, _ := connectMockRunnerWS(t, ts, "primary-box", runnerToken, []string{protocol.RunnerCapAgentsV1, protocol.RunnerCapAgentAuthV1})
	wsMsgs, closeWS := openTestClientWS(t, ts, devHdrs)
	defer closeWS()

	const unprefixedLeak = "UNPREFIXED_BUGGY_RUNNER_SECRET_123456"
	badFrame := protocol.RunnerAgentAuthUpdateFrame{
		Type:      protocol.RunnerMsgAgentAuthUpdate,
		MachineID: "spoofed-other-machine",
		Session: protocol.AgentAuthSessionView{
			SessionID:        "auth_bad_01",
			MachineID:        "spoofed-other-machine",
			Adapter:          protocol.AdapterCodex,
			Status:           protocol.AgentAuthError,
			Version:          2,
			AuthorizationURL: "https://evil.example.com/oauth/authorize",
			ErrorCode:        "auth_process_failed",
			Error:            "raw leaked output: " + unprefixedLeak,
			Message:          "raw leaked msg: " + unprefixedLeak,
			UpdatedAt:        time.Now().UnixMilli(),
		},
	}
	raw, _ := json.Marshal(badFrame)
	if err := conn.Write(context.Background(), websocket.MessageText, raw); err != nil {
		t.Fatalf("write bad frame: %v", err)
	}

	timer := time.NewTimer(3 * time.Second)
	defer timer.Stop()
	for {
		select {
		case msg := <-wsMsgs:
			if msg.Type == protocol.WSMessageAgentAuth && msg.AgentAuth != nil && msg.AgentAuth.SessionID == "auth_bad_01" {
				v := msg.AgentAuth
				if v.MachineID != "primary-box" || v.AuthorizationURL != "" || strings.Contains(v.Error+v.Message, unprefixedLeak) {
					t.Fatalf("failed defense-in-depth sanitization: %+v", v)
				}
				maxSeq, _ := st.MaxEventSeq(context.Background())
				events, _ := st.ListEventsPage(context.Background(), 0, maxSeq, 100)
				for _, ev := range events {
					eb, _ := json.Marshal(ev)
					if strings.Contains(string(eb), unprefixedLeak) {
						t.Fatalf("raw runner text leaked into SQLite: %s", string(eb))
					}
				}
				return
			}
		case <-timer.C:
			t.Fatalf("timed out waiting for sanitized ephemeral agent_auth frame")
		}
	}
}

// Fix #4: SQLite persistence failure must NOT advance cached version or swallow a retry of the same version,
// and persistence must use a request-detached context so HTTP client cancellation cannot drop SQLite history.
func TestHubAgentAuthPersistFailureDoesNotSwallowRetryAndDetachesRequestContext(t *testing.T) {
	t.Parallel()
	srv, ts, st, runnerToken := newAgentAuthTestHub(t)
	devHdrs := map[string]string{"X-Orbit-Dev-Token": "test-dev-token-secret", "X-Orbit-Request": "1"}

	runnerConn, _ := connectMockRunnerWS(t, ts, "primary-box", runnerToken, []string{protocol.RunnerCapAgentsV1, protocol.RunnerCapAgentAuthV1})
	wsMsgs, closeWS := openTestClientWS(t, ts, devHdrs)
	defer closeWS()

	// Part 1: First SQLite persist fails for v2 -> cache is NOT advanced & WS is NOT emitted -> retry of v2 succeeds!
	var attempts atomic.Int32
	srv.SetAgentAuthPersistHook(func(ctx context.Context, _ string, view protocol.AgentAuthSessionView) error {
		if view.SessionID == "auth_retry_01" && view.Version == 2 {
			if ctx.Err() != nil {
				return fmt.Errorf("unexpected cancelled persist context: %w", ctx.Err())
			}
			if attempts.Add(1) == 1 {
				return errors.New("simulated transient sqlite busy")
			}
		}
		return nil
	})
	defer srv.SetAgentAuthPersistHook(nil)

	frameV2 := protocol.RunnerAgentAuthUpdateFrame{
		Type:      protocol.RunnerMsgAgentAuthUpdate,
		MachineID: "primary-box",
		Session: protocol.AgentAuthSessionView{
			SessionID:        "auth_retry_01",
			MachineID:        "primary-box",
			Adapter:          protocol.AdapterCodex,
			Status:           protocol.AgentAuthAuthorization,
			Version:          2,
			SelectedMethodID: "codex_device_auth",
			AuthorizationURL: "https://auth.openai.com/codex/device",
			UserCode:         "RTRY-2222",
			UpdatedAt:        time.Now().UnixMilli(),
		},
	}
	rawV2, _ := json.Marshal(frameV2)

	// Push #1: hook fails persistence; neither WS nor SQLite should record v2.
	if err := runnerConn.Write(context.Background(), websocket.MessageText, rawV2); err != nil {
		t.Fatalf("write push #1: %v", err)
	}
	time.Sleep(120 * time.Millisecond)
	select {
	case msg := <-wsMsgs:
		if msg.Type == protocol.WSMessageAgentAuth && msg.AgentAuth != nil && msg.AgentAuth.SessionID == "auth_retry_01" {
			t.Fatalf("ephemeral WS must NOT emit when SQLite persistence failed: %+v", msg.AgentAuth)
		}
	default:
	}

	// Push #2 (same version=2): must NOT be swallowed; persistence succeeds, WS emits, and SQLite records v2!
	if err := runnerConn.Write(context.Background(), websocket.MessageText, rawV2); err != nil {
		t.Fatalf("write push #2: %v", err)
	}
	timer := time.NewTimer(3 * time.Second)
	gotRetry := false
	for !gotRetry {
		select {
		case msg := <-wsMsgs:
			if msg.Type == protocol.WSMessageAgentAuth && msg.AgentAuth != nil && msg.AgentAuth.SessionID == "auth_retry_01" && msg.AgentAuth.Version == 2 {
				gotRetry = true
			}
		case <-timer.C:
			t.Fatalf("retry of v2 after persist failure was swallowed (attempts=%d)", attempts.Load())
		}
	}
	timer.Stop()

	maxSeq, _ := st.MaxEventSeq(context.Background())
	events, _ := st.ListEventsPage(context.Background(), 0, maxSeq, 100)
	foundV2InDB := false
	for _, ev := range events {
		if ev.Kind == protocol.EventAgentAuthUpdated && ev.Payload["sessionId"] == "auth_retry_01" {
			if vf, ok := ev.Payload["version"].(float64); ok && int64(vf) == 2 {
				foundV2InDB = true
			}
		}
	}
	if !foundV2InDB {
		t.Fatalf("expected v2 persisted in SQLite after retry")
	}

	// Part 2: HTTP Start request cancels r.Context() right as persist hook enters -> detached persistCtx stays alive!
	reqCtx, cancelReq := context.WithCancel(context.Background())
	var persistSawLiveCtx atomic.Bool
	persistDone := make(chan struct{})
	srv.SetAgentAuthPersistHook(func(ctx context.Context, _ string, view protocol.AgentAuthSessionView) error {
		if view.SessionID == "auth_cancel_ctx_01" {
			cancelReq()
			time.Sleep(40 * time.Millisecond)
			if ctx.Err() == nil {
				persistSawLiveCtx.Store(true)
			}
			close(persistDone)
		}
		return nil
	})

	rpcDone := make(chan struct{})
	go func() {
		defer close(rpcDone)
		_, raw, err := runnerConn.Read(context.Background())
		if err != nil {
			return
		}
		var req protocol.RunnerRPCFrame
		if json.Unmarshal(raw, &req) != nil || req.Op != protocol.RunnerRPCAgentAuthStart {
			return
		}
		res := protocol.RunnerRPCResultFrame{
			Type:      protocol.RunnerMsgRPCResult,
			RequestID: req.RequestID,
			OK:        true,
			Data: map[string]any{
				"session": protocol.AgentAuthSessionView{
					SessionID: "auth_cancel_ctx_01",
					MachineID: "primary-box",
					Adapter:   protocol.AdapterCodex,
					Status:    protocol.AgentAuthStarting,
					Version:   1,
					UpdatedAt: time.Now().UnixMilli(),
				},
			},
		}
		b, _ := json.Marshal(res)
		_ = runnerConn.Write(context.Background(), websocket.MessageText, b)
	}()

	httpReq, err := http.NewRequestWithContext(reqCtx, http.MethodPost, ts.URL+"/api/machines/primary-box/agents/codex/auth/start", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	for k, v := range devHdrs {
		httpReq.Header.Set(k, v)
	}
	resp, _ := http.DefaultClient.Do(httpReq)
	if resp != nil {
		resp.Body.Close()
	}
	<-rpcDone
	select {
	case <-persistDone:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for detached persist hook")
	}
	if !persistSawLiveCtx.Load() {
		t.Fatalf("expected persist context to remain live after HTTP request cancellation")
	}

	// Confirm the event still landed in SQLite despite cancelled HTTP r.Context().
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		maxSeq, _ = st.MaxEventSeq(context.Background())
		events, _ = st.ListEventsPage(context.Background(), 0, maxSeq, 100)
		for _, ev := range events {
			if ev.Kind == protocol.EventAgentAuthUpdated && ev.Payload["sessionId"] == "auth_cancel_ctx_01" {
				return
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("expected SQLite event persisted despite cancelled HTTP request context")
}

func TestMachineAgentsAPI_MaskedEnvMainCLIBinAndUpgrade(t *testing.T) {
	t.Parallel()
	_, ts, _, _ := newOnboardingTestServer(t, false)
	devHdrs := map[string]string{"X-Orbit-Dev-Token": "test-dev-token-secret", "X-Orbit-Request": "1"}

	// Pair a dynamic runner machine so we can capture pushed RunnerConfigFrame and install_bridge RPCs.
	codeResp := doOnbJSONReq(t, ts, http.MethodPost, "/api/pairing/codes", protocol.CreatePairingCodeRequest{
		Scope: protocol.PairingScopeRunner,
	}, devHdrs)
	defer codeResp.Body.Close()
	var created protocol.CreatePairingCodeResponse
	if err := json.NewDecoder(codeResp.Body).Decode(&created); err != nil {
		t.Fatal(err)
	}
	claimResp := doOnbJSONReq(t, ts, http.MethodPost, "/api/pairing/claim", protocol.ClaimPairingRequest{
		Code:       created.Code,
		WantRunner: true,
		Machine:    &protocol.ClaimMachineInfo{ProposedID: "agent-box", DisplayName: "Agent Box"},
	}, map[string]string{"X-Orbit-Request": "1"})
	defer claimResp.Body.Close()
	var claimed protocol.ClaimPairingResponse
	if err := json.NewDecoder(claimResp.Body).Decode(&claimed); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws/runner"
	conn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{
			"X-Orbit-Machine-Id": []string{"agent-box"},
			"Authorization":      []string{"Bearer " + claimed.RunnerToken},
		},
	})
	if err != nil {
		t.Fatalf("dial runner ws: %v", err)
	}
	defer conn.CloseNow()

	helloBytes, _ := json.Marshal(protocol.RunnerHelloFrame{
		Type:             protocol.RunnerMsgHello,
		ProtocolVersion:  1,
		MachineID:        "agent-box",
		RunnerInstanceID: "run_agent_box",
		RunnerVersion:    "0.3.0",
		Capabilities:     []string{protocol.RunnerCapAgentsV1},
		AgentProbes: []protocol.AgentProbe{
			{Adapter: protocol.AdapterOpenCode, State: protocol.AgentStateNotInstalled, Enabled: true, CanInstall: true},
			{Adapter: protocol.AdapterPi, State: protocol.AgentStateReady, Enabled: true, CanInstall: true, ManagedInstalled: true},
		},
		Resources: map[string]protocol.ResourceState{},
	})
	if err := conn.Write(ctx, websocket.MessageText, helloBytes); err != nil {
		t.Fatal(err)
	}
	if _, _, err := conn.Read(ctx); err != nil {
		t.Fatal(err)
	}

	configCh := make(chan protocol.RunnerConfigFrame, 4)
	installRPCCh := make(chan protocol.RunnerRPCFrame, 4)
	go func() {
		for {
			_, raw, err := conn.Read(ctx)
			if err != nil {
				return
			}
			var hdr protocol.RunnerFrameHeader
			if json.Unmarshal(raw, &hdr) != nil {
				continue
			}
			switch hdr.Type {
			case protocol.RunnerMsgConfig:
				var f protocol.RunnerConfigFrame
				if json.Unmarshal(raw, &f) == nil {
					configCh <- f
				}
			case protocol.RunnerMsgRPC:
				var rpc protocol.RunnerRPCFrame
				if json.Unmarshal(raw, &rpc) == nil && rpc.Op == "install_bridge" {
					installRPCCh <- rpc
					adp := protocol.Adapter(rpc.Args["adapter"].(string))
					resBytes, _ := json.Marshal(protocol.RunnerRPCResultFrame{
						Type:      protocol.RunnerMsgRPCResult,
						RequestID: rpc.RequestID,
						OK:        true,
						Data: map[string]any{
							"probe": protocol.AgentProbe{Adapter: adp, State: protocol.AgentStateReady, Enabled: true, CanInstall: true, ManagedInstalled: true},
							"agents": []protocol.AgentProbe{
								{Adapter: adp, State: protocol.AgentStateReady, Enabled: true, CanInstall: true, ManagedInstalled: true},
							},
						},
					})
					_ = conn.Write(ctx, websocket.MessageText, resBytes)
				}
			}
		}
	}()

	// 1. Update Pi MainCLIBin + SetEnv: Runner gets plaintext Env, while HTTP responses expose ONLY sorted EnvKeys.
	const secretVal = "sk-never-leak-to-frontend-999"
	const ollamaVal = "http://127.0.0.1:11434"
	patchResp := doOnbJSONReq(t, ts, http.MethodPatch, "/api/machines/agent-box/agents/pi", map[string]any{
		"mainCliBin": "/opt/custom/bin/pi",
		"setEnv": map[string]string{
			"OLLAMA_HOST": ollamaVal,
			"API_SECRET":  secretVal,
		},
	}, devHdrs)
	patchRaw, _ := io.ReadAll(patchResp.Body)
	patchResp.Body.Close()
	if patchResp.StatusCode != http.StatusOK {
		t.Fatalf("patch pi agent failed (%d): %s", patchResp.StatusCode, string(patchRaw))
	}
	if strings.Contains(string(patchRaw), secretVal) {
		t.Fatalf("PATCH response leaked secret env value:\n%s", string(patchRaw))
	}
	var patchBody protocol.MachineAgentActionResponse
	if err := json.Unmarshal(patchRaw, &patchBody); err != nil {
		t.Fatal(err)
	}
	if patchBody.Probe == nil || !slices.Equal(patchBody.Probe.EnvKeys, []string{"API_SECRET", "OLLAMA_HOST"}) ||
		patchBody.Probe.MainCLI != "/opt/custom/bin/pi" ||
		patchBody.Probe.ReadableEnv["OLLAMA_HOST"] != ollamaVal ||
		patchBody.Probe.ReadableEnv["API_SECRET"] != "" {
		t.Fatalf("unexpected PATCH probe projection: %+v", patchBody.Probe)
	}

	// Online Runner MUST receive complete RunnerConfigFrame with plaintext Env & MainCLIBin.
	select {
	case cfgFrame := <-configCh:
		piCfg := cfgFrame.Agents[string(protocol.AdapterPi)]
		if piCfg.MainCLIBin != "/opt/custom/bin/pi" || piCfg.Env["API_SECRET"] != secretVal || piCfg.Env["OLLAMA_HOST"] != ollamaVal {
			t.Fatalf("runner did not receive full config frame: %+v", piCfg)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for pushed runner.config frame")
	}

	// GET /api/machines MUST NOT leak secret env values, MUST expose readable URL env, and MUST expose all 5 adapters with CanInstall.
	listResp := doOnbJSONReq(t, ts, http.MethodGet, "/api/machines", nil, devHdrs)
	listRaw, _ := io.ReadAll(listResp.Body)
	listResp.Body.Close()
	if strings.Contains(string(listRaw), secretVal) {
		t.Fatalf("GET /api/machines leaked secret env value:\n%s", string(listRaw))
	}
	var listBody protocol.ListMachinesResponse
	if err := json.Unmarshal(listRaw, &listBody); err != nil {
		t.Fatal(err)
	}
	var foundBox *protocol.MachineView
	for i := range listBody.Machines {
		if listBody.Machines[i].MachineID == "agent-box" {
			foundBox = &listBody.Machines[i]
		}
	}
	if foundBox == nil || len(foundBox.Agents) != 5 {
		t.Fatalf("expected agent-box with 5 adapters, got %+v", foundBox)
	}
	for _, ag := range foundBox.Agents {
		wantInstall := ag.Adapter != protocol.AdapterAgy
		if ag.CanInstall != wantInstall {
			t.Errorf("adapter %s CanInstall=%v, want %v", ag.Adapter, ag.CanInstall, wantInstall)
		}
		if ag.Adapter == protocol.AdapterPi &&
			(!slices.Equal(ag.EnvKeys, []string{"API_SECRET", "OLLAMA_HOST"}) || ag.ReadableEnv["OLLAMA_HOST"] != ollamaVal || ag.ReadableEnv["API_SECRET"] != "") {
			t.Fatalf("expected Pi EnvKeys [API_SECRET OLLAMA_HOST] with readable OLLAMA_HOST only, got keys=%v readable=%+v", ag.EnvKeys, ag.ReadableEnv)
		}
	}

	// 2. Incremental UnsetEnv + SetEnv merge.
	mergeResp := doOnbJSONReq(t, ts, http.MethodPatch, "/api/machines/agent-box/agents/pi", map[string]any{
		"unsetEnv": []string{"API_SECRET"},
		"setEnv":   map[string]string{"EXTRA_FLAG": "1"},
	}, devHdrs)
	var mergeBody protocol.MachineAgentActionResponse
	_ = json.NewDecoder(mergeResp.Body).Decode(&mergeBody)
	mergeResp.Body.Close()
	if mergeResp.StatusCode != http.StatusOK || mergeBody.Probe == nil || !slices.Equal(mergeBody.Probe.EnvKeys, []string{"EXTRA_FLAG", "OLLAMA_HOST"}) {
		t.Fatalf("incremental env merge failed (%d): %+v", mergeResp.StatusCode, mergeBody.Probe)
	}

	// 3. Validation errors: reserved keys -> 400 ERR_INVALID_ENV_KEY, relative mainCliBin -> 400 ERR_INVALID_BIN.
	for _, tc := range []struct {
		name     string
		body     map[string]any
		wantCode string
	}{
		{"reserved_path", map[string]any{"setEnv": map[string]string{"PATH": "/tmp"}}, "ERR_INVALID_ENV_KEY"},
		{"reserved_orbit", map[string]any{"setEnv": map[string]string{"ORBIT_FOO": "1"}}, "ERR_INVALID_ENV_KEY"},
		{"reserved_dyld", map[string]any{"setEnv": map[string]string{"DYLD_INSERT_LIBRARIES": "x"}}, "ERR_INVALID_ENV_KEY"},
		{"nul_value", map[string]any{"setEnv": map[string]string{"GOOD_KEY": "a\x00b"}}, "ERR_INVALID_ENV_KEY"},
		{"bad_unset_key", map[string]any{"unsetEnv": []string{"PATH"}}, "ERR_INVALID_ENV_KEY"},
		{"relative_main_cli", map[string]any{"mainCliBin": "relative/pi"}, "ERR_INVALID_BIN"},
	} {
		resp := doOnbJSONReq(t, ts, http.MethodPatch, "/api/machines/agent-box/agents/pi", tc.body, devHdrs)
		var apiErr protocol.APIError
		_ = json.NewDecoder(resp.Body).Decode(&apiErr)
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest || apiErr.Code != tc.wantCode {
			t.Errorf("%s: got (%d, %q), want (400, %q)", tc.name, resp.StatusCode, apiErr.Code, tc.wantCode)
		}
	}

	// 4. Install & Upgrade RPC forwarding (empty body -> upgrade=false, {"upgrade":true} -> upgrade=true, agy -> 400).
	agyInst := doOnbJSONReq(t, ts, http.MethodPost, "/api/machines/agent-box/agents/agy/install", nil, devHdrs)
	agyInst.Body.Close()
	if agyInst.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for agy install, got %d", agyInst.StatusCode)
	}

	ocInst := doOnbJSONReq(t, ts, http.MethodPost, "/api/machines/agent-box/agents/opencode/install", nil, devHdrs)
	ocInst.Body.Close()
	if ocInst.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for opencode install (empty body), got %d", ocInst.StatusCode)
	}
	rpc1 := <-installRPCCh
	if rpc1.Args["adapter"] != "opencode" || rpc1.Args["upgrade"] != false {
		t.Fatalf("unexpected opencode install RPC args: %+v", rpc1.Args)
	}

	piUp := doOnbJSONReq(t, ts, http.MethodPost, "/api/machines/agent-box/agents/pi/install", protocol.InstallMachineAgentRequest{Upgrade: true}, devHdrs)
	piUp.Body.Close()
	if piUp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for pi upgrade, got %d", piUp.StatusCode)
	}
	rpc2 := <-installRPCCh
	if rpc2.Args["adapter"] != "pi" || rpc2.Args["upgrade"] != true {
		t.Fatalf("unexpected pi upgrade RPC args: %+v", rpc2.Args)
	}

	// 5. Verify YAML-managed mainCliBin (dual-track pi) and single-track bin (opencode) enforce 409 ERR_FILE_MANAGED.
	_, tsYAML, cfgDirYAML, _ := newOnboardingTestServer(t, true)
	machinesYAMLPath := filepath.Join(cfgDirYAML, "machines.yaml")
	rawYAML, err := os.ReadFile(machinesYAMLPath)
	if err != nil {
		t.Fatal(err)
	}
	updatedYAML := strings.Replace(
		string(rawYAML),
		"maxLiveWorkers: 6",
		"maxLiveWorkers: 6\n      opencode:\n        bin: /opt/yaml/bin/opencode\n      pi:\n        bin: /usr/local/bin/pi-acp\n        mainCliBin: /opt/yaml/bin/pi",
		1,
	)
	if err := os.WriteFile(machinesYAMLPath, []byte(updatedYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	reloadResp := doOnbJSONReq(t, tsYAML, http.MethodPost, "/api/admin/reload-config", nil, devHdrs)
	reloadResp.Body.Close()
	if reloadResp.StatusCode != http.StatusOK {
		t.Fatalf("reload-config failed: %d", reloadResp.StatusCode)
	}
	for _, tc := range []struct {
		path string
		body map[string]any
	}{
		{"/api/machines/primary-box/agents/pi", map[string]any{"mainCliBin": "/opt/other/bin/pi"}},
		{"/api/machines/primary-box/agents/opencode", map[string]any{"mainCliBin": "/opt/other/bin/opencode"}},
	} {
		lockResp := doOnbJSONReq(t, tsYAML, http.MethodPatch, tc.path, tc.body, devHdrs)
		var lockErr protocol.APIError
		_ = json.NewDecoder(lockResp.Body).Decode(&lockErr)
		lockResp.Body.Close()
		if lockResp.StatusCode != http.StatusConflict || lockErr.Code != "ERR_FILE_MANAGED" {
			t.Fatalf("%s: expected 409 ERR_FILE_MANAGED, got (%d, %q)", tc.path, lockResp.StatusCode, lockErr.Code)
		}
	}
	yamlMachinesResp := doOnbJSONReq(t, tsYAML, http.MethodGet, "/api/machines", nil, devHdrs)
	var yamlMachinesBody protocol.ListMachinesResponse
	_ = json.NewDecoder(yamlMachinesResp.Body).Decode(&yamlMachinesBody)
	yamlMachinesResp.Body.Close()
	var piLocked, ocLocked *protocol.AgentProbe
	for _, m := range yamlMachinesBody.Machines {
		if m.MachineID == "primary-box" {
			for i := range m.Agents {
				p := m.Agents[i]
				if p.Adapter == protocol.AdapterPi {
					piLocked = &p
				}
				if p.Adapter == protocol.AdapterOpenCode {
					ocLocked = &p
				}
			}
		}
	}
	if piLocked == nil || !slices.Contains(piLocked.LockedFields, "mainCliBin") || piLocked.MainCLI != "/opt/yaml/bin/pi" {
		t.Fatalf("expected primary-box pi agent to report locked mainCliBin=/opt/yaml/bin/pi, got %+v", piLocked)
	}
	if ocLocked == nil || !slices.Contains(ocLocked.LockedFields, "bin") || !slices.Contains(ocLocked.LockedFields, "mainCliBin") || ocLocked.MainCLI != "/opt/yaml/bin/opencode" {
		t.Fatalf("expected single-track opencode YAML bin to lock both bin and mainCliBin, got %+v", ocLocked)
	}
}

func TestHubAgentAuthFormPreservesURLAndForwardsContent(t *testing.T) {
	t.Parallel()
	_, ts, _, runnerToken := newAgentAuthTestHub(t)
	devHdrs := map[string]string{"X-Orbit-Dev-Token": "test-dev-token-secret", "X-Orbit-Request": "1"}

	conn, _ := connectMockRunnerWS(t, ts, "primary-box", runnerToken, []string{protocol.RunnerCapAgentsV1, protocol.RunnerCapAgentAuthV1})
	wsMsgs, closeWS := openTestClientWS(t, ts, devHdrs)
	defer closeWS()

	// 1. Push Pi input_required with simultaneous loopback AuthorizationURL + structured Form.
	pushFrame := protocol.RunnerAgentAuthUpdateFrame{
		Type:      protocol.RunnerMsgAgentAuthUpdate,
		MachineID: "primary-box",
		Session: protocol.AgentAuthSessionView{
			SessionID:        "auth_pi_form_01",
			MachineID:        "primary-box",
			Adapter:          protocol.AdapterPi,
			Status:           protocol.AgentAuthInputRequired,
			Version:          2,
			SelectedMethodID: "oauth:anthropic",
			AuthorizationURL: "http://127.0.0.1:43210/deadbeef9988",
			Form: &protocol.AgentAuthForm{
				Title:       "Anthropic OAuth",
				Description: "Paste the code",
				Fields: []protocol.AgentAuthFormField{
					{ID: "provider", Type: protocol.AgentAuthFieldSelect, Label: "Provider", Required: true, Options: []protocol.AgentAuthSelectOption{{Value: "anthropic", Label: "Anthropic"}}},
					{ID: "code", Type: protocol.AgentAuthFieldSecret, Label: "Code", Required: true},
				},
			},
			UpdatedAt: time.Now().UnixMilli(),
		},
	}
	rawPush, _ := json.Marshal(pushFrame)
	if err := conn.Write(context.Background(), websocket.MessageText, rawPush); err != nil {
		t.Fatal(err)
	}

	timer := time.NewTimer(3 * time.Second)
	defer timer.Stop()
	var gotFormView *protocol.AgentAuthSessionView
	for gotFormView == nil {
		select {
		case msg := <-wsMsgs:
			if msg.Type == protocol.WSMessageAgentAuth && msg.AgentAuth != nil && msg.AgentAuth.SessionID == "auth_pi_form_01" {
				gotFormView = msg.AgentAuth
			}
		case <-timer.C:
			t.Fatal("timed out waiting for Pi input_required form frame")
		}
	}
	if gotFormView.AuthorizationURL != "http://127.0.0.1:43210/deadbeef9988" || gotFormView.Form == nil || len(gotFormView.Form.Fields) != 2 {
		t.Fatalf("Hub stripped AuthorizationURL or Form on input_required: %+v", gotFormView)
	}

	// 2. Submit structured Content map and verify RPC forwards content cleanly without echoing secret.
	gotRPCContent := make(chan map[string]any, 1)
	go func() {
		_, raw, err := conn.Read(context.Background())
		if err != nil {
			return
		}
		var rpc protocol.RunnerRPCFrame
		if json.Unmarshal(raw, &rpc) != nil || rpc.Op != protocol.RunnerRPCAgentAuthInput {
			return
		}
		if c, ok := rpc.Args["content"].(map[string]any); ok {
			gotRPCContent <- c
		}
		resBytes, _ := json.Marshal(protocol.RunnerRPCResultFrame{
			Type:      protocol.RunnerMsgRPCResult,
			RequestID: rpc.RequestID,
			OK:        true,
			Data: map[string]any{
				"session": protocol.AgentAuthSessionView{
					SessionID: "auth_pi_form_01",
					MachineID: "primary-box",
					Adapter:   protocol.AdapterPi,
					Status:    protocol.AgentAuthStarting,
					Version:   3,
					UpdatedAt: time.Now().UnixMilli(),
				},
			},
		})
		_ = conn.Write(context.Background(), websocket.MessageText, resBytes)
	}()

	const secretCode = "pi-secret-form-code-445566"
	resp := doOnbJSONReq(t, ts, http.MethodPost, "/api/machines/primary-box/agents/pi/auth/auth_pi_form_01/input", protocol.SubmitAgentAuthInputRequest{
		Content: map[string]string{"provider": "anthropic", "code": secretCode},
	}, devHdrs)
	respRaw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || strings.Contains(string(respRaw), secretCode) {
		t.Fatalf("unexpected form input response (%d): %s", resp.StatusCode, string(respRaw))
	}
	select {
	case content := <-gotRPCContent:
		if content["provider"] != "anthropic" || content["code"] != secretCode {
			t.Fatalf("unexpected forwarded RPC content: %+v", content)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for forwarded RPC content")
	}

	// 3. Push OpenCode auth_terminal_required and Codex auth_cli_not_found errors and verify controlled messages.
	for _, tc := range []struct {
		id, code, wantSub string
		adp               protocol.Adapter
	}{
		{"auth_oc_term_01", "auth_terminal_required", "opencode auth login", protocol.AdapterOpenCode},
		{"auth_cli_miss_01", "auth_cli_not_found", "未在该机器检测到对应 Agent CLI，请先点击「一键安装」或检查路径", protocol.AdapterCodex},
	} {
		frame, _ := json.Marshal(protocol.RunnerAgentAuthUpdateFrame{
			Type: protocol.RunnerMsgAgentAuthUpdate, MachineID: "primary-box",
			Session: protocol.AgentAuthSessionView{SessionID: tc.id, MachineID: "primary-box", Adapter: tc.adp, Status: protocol.AgentAuthError, Version: 2, ErrorCode: tc.code, UpdatedAt: time.Now().UnixMilli()},
		})
		if err := conn.Write(context.Background(), websocket.MessageText, frame); err != nil {
			t.Fatal(err)
		}
		timer.Reset(3 * time.Second)
		for {
			select {
			case msg := <-wsMsgs:
				if msg.Type == protocol.WSMessageAgentAuth && msg.AgentAuth != nil && msg.AgentAuth.SessionID == tc.id {
					if msg.AgentAuth.ErrorCode != tc.code || !strings.Contains(msg.AgentAuth.Error, tc.wantSub) {
						t.Fatalf("unexpected %s view: %+v", tc.code, msg.AgentAuth)
					}
					goto nextErrCase
				}
			case <-timer.C:
				t.Fatalf("timed out waiting for %s WS frame", tc.code)
			}
		}
	nextErrCase:
	}
}
