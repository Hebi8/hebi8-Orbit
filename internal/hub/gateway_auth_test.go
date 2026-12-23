package hub_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/Hebi8/hebi8-Orbit/internal/hub"
	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

func setupSecuredHub(t *testing.T, devToken string) (*hub.Server, *store.Store, *httptest.Server, string) {
	t.Helper()
	ctx := context.Background()
	tmp := t.TempDir()
	cfgDir := filepath.Join(tmp, "config")
	dataDir := filepath.Join(tmp, "data")
	_ = os.MkdirAll(cfgDir, 0o755)

	runnerTok := "hub-local-runner-secret"
	sum := sha256.Sum256([]byte(runnerTok))
	tokHash := "sha256:" + hex.EncodeToString(sum[:])

	machinesYAML := fmt.Sprintf(`schemaVersion: 1
machines:
  hub-node:
    displayName: "hub-node"
    transport: local_ws
    tokenHash: %q
    tailscaleHost: "orbit.example.ts.net"
    capabilities: [primary-dev]
    adapters:
      agy:
        bin: "agy"
`, tokHash)
	projectsYAML := `schemaVersion: 1
projects:
  demo-app:
    displayName: "demo-app"
    repoIdentity: "github.com/example-org/demo-app"
    defaultBranch: "main"
    defaultCapability: "primary-dev"
    defaultAdapter: "agy"
    anchors:
      primary-dev:
        machine: "hub-node"
        repoPath: "/tmp/demo-app"
`
	_ = os.WriteFile(filepath.Join(cfgDir, "machines.yaml"), []byte(machinesYAML), 0o644)
	_ = os.WriteFile(filepath.Join(cfgDir, "projects.yaml"), []byte(projectsYAML), 0o644)

	st, err := store.Open(ctx, filepath.Join(dataDir, "orbit.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	cfg := protocol.DefaultHubConfig()
	cfg.ConfigDir = cfgDir
	cfg.DataDir = dataDir
	if devToken == "" {
		cfg.DevOpen = true
	} else {
		cfg.DevOpen = false
		cfg.DevToken = devToken
	}

	srv, err := hub.NewServer(ctx, hub.ServerOptions{
		HubConfig: cfg,
		Store:     st,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Shutdown)

	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return srv, st, ts, runnerTok
}

func doHubJSON(t *testing.T, ts *httptest.Server, method, path string, body any, headers map[string]string) (*http.Response, []byte) {
	t.Helper()
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, ts.URL+path, r)
	if err != nil {
		t.Fatal(err)
	}
	if method != http.MethodGet {
		req.Header.Set("X-Orbit-Request", "1")
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	return resp, raw
}

func TestRunnerWSAuthAndOriginRejection(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, _, ts, runnerTok := setupSecuredHub(t, "")
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws/runner"

	// 1. Missing token on local_ws -> 401
	_, resp, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{"X-Orbit-Machine-Id": []string{"hub-node"}},
	})
	if err == nil || resp == nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 without bearer token on local_ws, err=%v resp=%v", err, resp)
	}

	// 2. Wrong token on local_ws -> 401
	_, resp, err = websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{
			"X-Orbit-Machine-Id": []string{"hub-node"},
			"Authorization":      []string{"Bearer wrong-secret"},
		},
	})
	if err == nil || resp == nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 with wrong token on local_ws, err=%v resp=%v", err, resp)
	}

	// 3. Valid token + browser Origin header -> 403 unconditionally rejected!
	_, resp, err = websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{
			"X-Orbit-Machine-Id": []string{"hub-node"},
			"Authorization":      []string{"Bearer " + runnerTok},
			"Origin":             []string{"http://evil.example"},
		},
	})
	if err == nil || resp == nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 when Origin header present on /ws/runner, err=%v resp=%v", err, resp)
	}

	// 4. Valid token without Origin header -> upgrades cleanly!
	conn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{
			"X-Orbit-Machine-Id": []string{"hub-node"},
			"Authorization":      []string{"Bearer " + runnerTok},
		},
	})
	if err != nil {
		t.Fatalf("expected valid local_ws runner auth to succeed, got %v", err)
	}
	conn.CloseNow()
}

func TestHubRejectsUnimplementedAdapters(t *testing.T) {
	t.Parallel()
	_, _, ts, _ := setupSecuredHub(t, "")

	// Target machine in setupSecuredHub only configures `agy`; requesting unconfigured adapters
	// (`claude`/`codex`) MUST be rejected with 400 ERR_ADAPTER_UNSUPPORTED rather than silently running agy!
	for _, adapter := range []protocol.Adapter{protocol.AdapterClaude, protocol.AdapterCodex} {
		resp, raw := doHubJSON(t, ts, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
			Title:   "Try " + string(adapter),
			Goal:    "noop",
			Adapter: adapter,
		}, nil)
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("adapter=%s expected 400 ERR_ADAPTER_UNSUPPORTED when machine lacks adapter, got %d: %s", adapter, resp.StatusCode, string(raw))
		}
	}

	// PA create_task targeting unconfigured adapter MUST also return 400!
	respTh, rawTh := doHubJSON(t, ts, http.MethodPost, "/api/pa/threads", protocol.CreatePAThreadRequest{Title: "PA"}, nil)
	if respTh.StatusCode != http.StatusCreated {
		t.Fatalf("create pa thread failed: %s", string(rawTh))
	}
	var th struct {
		Thread protocol.PAThread `json:"thread"`
	}
	_ = json.Unmarshal(rawTh, &th)

	resp, raw := doHubJSON(t, ts, http.MethodPost, "/api/pa/chat", protocol.PAChatRequest{
		ThreadID: th.Thread.PAThreadID,
		Message:  "start claude task",
		Action: &protocol.PAChatActionRequest{
			Action:         "create_task",
			ProjectID:      "demo-app",
			Goal:           "try claude",
			Adapter:        protocol.AdapterClaude,
			IdempotencyKey: "pa-b18-claude",
		},
	}, nil)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("PA create_task adapter=claude expected 400 when unconfigured, got %d: %s", resp.StatusCode, string(raw))
	}
}

func TestWriteWithoutOrbitRequestHeader(t *testing.T) {
	t.Parallel()
	_, st, ts, _ := setupSecuredHub(t, "")
	token, _, err := st.CreateClientToken(t.Context(), "mac-node", "client", "hub-node")
	if err != nil {
		t.Fatal(err)
	}
	_, _, dev, _ := setupSecuredHub(t, "dev-token")
	for _, tc := range []struct {
		name    string
		server  *httptest.Server
		headers map[string]string
		status  int
		code    string
	}{
		{"PairedScript", ts, map[string]string{"Authorization": "Bearer " + token}, http.StatusCreated, ""},
		{"PairedSameOrigin", ts, map[string]string{"Authorization": "Bearer " + token, "Origin": ts.URL}, http.StatusCreated, ""},
		{"PairedCrossSite", ts, map[string]string{"Authorization": "Bearer " + token, "Sec-Fetch-Site": "cross-site"}, http.StatusForbidden, "ERR_ORIGIN_FORBIDDEN"},
		{"PairedWrongOrigin", ts, map[string]string{"Authorization": "Bearer " + token, "Origin": "https://example.com"}, http.StatusForbidden, "ERR_ORIGIN_FORBIDDEN"},
		{"DevOpen", ts, nil, http.StatusForbidden, "ERR_MISSING_REQUEST_HEADER"},
		{"DevToken", dev, map[string]string{"X-Orbit-Dev-Token": "dev-token"}, http.StatusForbidden, "ERR_MISSING_REQUEST_HEADER"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp := doOnbJSONReq(t, tc.server, http.MethodPost, "/api/pa/threads", protocol.CreatePAThreadRequest{Title: "Test thread"}, tc.headers)
			defer resp.Body.Close()
			var result protocol.APIError
			if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
				t.Fatal(err)
			}
			if resp.StatusCode != tc.status || result.Code != tc.code {
				t.Fatalf("POST without request header = %d %s, want %d %s", resp.StatusCode, result.Code, tc.status, tc.code)
			}
		})
	}
}

func TestWSTicketSingleUseAndMachineStateEvent(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, st, ts, _ := setupSecuredHub(t, "dev-secret-ui-token")
	authHdr := map[string]string{"X-Orbit-Dev-Token": "dev-secret-ui-token"}

	// 1. Issue single-use WS ticket via POST /api/ws-ticket
	earliestExpiry := time.Now().Add(5 * time.Minute).UnixMilli()
	resp, raw := doHubJSON(t, ts, http.MethodPost, "/api/ws-ticket", nil, authHdr)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /api/ws-ticket failed (%d): %s", resp.StatusCode, string(raw))
	}
	var tick protocol.WSTicketResponse
	_ = json.Unmarshal(raw, &tick)
	if tick.Ticket == "" || tick.ExpiresAt < earliestExpiry || tick.ExpiresAt > time.Now().Add(5*time.Minute).UnixMilli() {
		t.Fatalf("invalid ws ticket response: %+v", tick)
	}

	// 2. First /ws/client?ticket=... upgrades cleanly (WITHOUT putting devToken in query string!)
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws/client?ticket=" + tick.Ticket
	conn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{"Origin": []string{ts.URL}},
	})
	if err != nil {
		t.Fatalf("first WS dial with single-use ticket failed: %v", err)
	}
	conn.CloseNow()

	// 3. Reusing the SAME ticket a second time MUST be rejected (401)!
	_, httpResp, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{"Origin": []string{ts.URL}},
	})
	if err == nil || httpResp == nil || httpResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 reusing consumed WS ticket, err=%v resp=%v", err, httpResp)
	}

	// 4. SetMachineStatus emits machine.state_changed event
	ev, err := st.SetMachineStatus(ctx, "hub-node", protocol.MachineOffline)
	if err != nil || ev == nil || ev.Kind != protocol.EventMachineStateChanged {
		t.Fatalf("expected machine.state_changed event, got ev=%+v err=%v", ev, err)
	}
}
