package hub_test

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	acp "github.com/coder/acp-go-sdk"
	"github.com/coder/websocket"

	"github.com/Hebi8/hebi8-Orbit/internal/hub"
	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/runner"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

type meshTestEnv struct {
	srv         *hub.Server
	st          *store.Store
	ts          *httptest.Server
	hubToken    string
	fullToken   string
	workerToken string
	fullClient  string
	workClient  string
	humanClient string
	runners     []*runner.Runner
}

func newMeshTestEnv(t *testing.T) *meshTestEnv {
	t.Helper()
	ctx := context.Background()
	tmp := t.TempDir()
	cfgDir := filepath.Join(tmp, "config")
	dataDir := filepath.Join(tmp, "data")
	_ = os.MkdirAll(cfgDir, 0o755)
	_ = os.MkdirAll(dataDir, 0o755)

	hashTok := func(raw string) string {
		sum := sha256.Sum256([]byte(raw))
		return "sha256:" + hex.EncodeToString(sum[:])
	}
	hubTok := "ork_hub_secret"
	fullTok := "ork_full_secret"
	workerTok := "ork_worker_secret"

	machinesYAML := fmt.Sprintf(`schemaVersion: 1
machines:
  hub-node:
    displayName: "Hub Node"
    transport: local_ws
    role: full
    tokenHash: "%s"
    capabilities: [primary-dev]
  studio-full:
    displayName: "Studio Box"
    transport: remote_ws
    role: full
    tokenHash: "%s"
    capabilities: [primary-dev]
  vps-worker:
    displayName: "VPS Worker"
    transport: remote_ws
    role: worker
    tokenHash: "%s"
    capabilities: [worker]
`, hashTok(hubTok), hashTok(fullTok), hashTok(workerTok))
	if err := os.WriteFile(filepath.Join(cfgDir, "machines.yaml"), []byte(machinesYAML), 0o644); err != nil {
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
	cfg.DevOpen = true

	srv, err := hub.NewServer(ctx, hub.ServerOptions{
		HubConfig:         cfg,
		Store:             st,
		RyugiRunner:       &fakeRyugiRunner{},
		HeartbeatInterval: 80 * time.Millisecond,
		LeaseTTL:          2 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Shutdown)

	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	workerRole := protocol.MachineRoleWorker
	if _, err := st.UpdateMachineMetadata(ctx, "vps-worker", protocol.UpdateMachineRequest{Role: &workerRole}, "test"); err != nil {
		t.Fatal(err)
	}

	// Issue human (unbound), full-bound, and worker-bound ock_ tokens.
	humanTok, _, err := st.CreateClientToken(ctx, "human-cli", "cli", "")
	if err != nil {
		t.Fatal(err)
	}
	fullClientTok, _, err := st.CreateClientToken(ctx, "studio-cli", "cli", "studio-full")
	if err != nil {
		t.Fatal(err)
	}
	workerClientTok, _, err := st.CreateClientToken(ctx, "vps-cli", "cli", "vps-worker")
	if err != nil {
		t.Fatal(err)
	}

	env := &meshTestEnv{
		srv:         srv,
		st:          st,
		ts:          ts,
		hubToken:    hubTok,
		fullToken:   fullTok,
		workerToken: workerTok,
		fullClient:  fullClientTok,
		workClient:  workerClientTok,
		humanClient: humanTok,
	}
	t.Cleanup(func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		for _, r := range env.runners {
			_ = r.Close(closeCtx)
		}
	})
	return env
}

type noopMeshDriver struct{}

func (noopMeshDriver) Start(context.Context, runner.SessionUpdateHandler, runner.PermissionHandler) error {
	return nil
}
func (noopMeshDriver) Close(context.Context) error             { return nil }
func (noopMeshDriver) SupportsResume() bool                    { return false }
func (noopMeshDriver) SupportsLoad() bool                      { return false }
func (noopMeshDriver) SupportsMetaSystemPrompt() bool          { return false }
func (noopMeshDriver) SupportsImagePrompt() bool               { return false }
func (noopMeshDriver) SupportsAudioPrompt() bool               { return false }
func (noopMeshDriver) IsSessionLiveInMemory(acp.SessionId) bool { return false }
func (noopMeshDriver) NewSession(context.Context, string, string) (acp.NewSessionResponse, error) {
	return acp.NewSessionResponse{}, nil
}
func (noopMeshDriver) ResumeSession(context.Context, acp.SessionId, string) (acp.ResumeSessionResponse, error) {
	return acp.ResumeSessionResponse{}, nil
}
func (noopMeshDriver) LoadSession(context.Context, acp.SessionId, string) (acp.LoadSessionResponse, error) {
	return acp.LoadSessionResponse{}, nil
}
func (noopMeshDriver) CloseSession(context.Context, acp.SessionId) error { return nil }
func (noopMeshDriver) SetConfigOption(context.Context, acp.SessionId, string, string) (acp.SetSessionConfigOptionResponse, error) {
	return acp.SetSessionConfigOptionResponse{}, nil
}
func (noopMeshDriver) SetSessionMode(context.Context, acp.SessionId, string) (acp.SetSessionModeResponse, error) {
	return acp.SetSessionModeResponse{}, nil
}
func (noopMeshDriver) Prompt(context.Context, acp.SessionId, string) (acp.PromptResponse, error) {
	return acp.PromptResponse{}, nil
}
func (noopMeshDriver) PromptBlocks(context.Context, acp.SessionId, []acp.ContentBlock) (acp.PromptResponse, error) {
	return acp.PromptResponse{}, nil
}
func (noopMeshDriver) Cancel(context.Context, acp.SessionId) error { return nil }

func (e *meshTestEnv) startRunner(t *testing.T, machineID, bearer string) *runner.Runner {
	t.Helper()
	wsURL := "ws" + strings.TrimPrefix(e.ts.URL, "http") + "/ws/runner"
	dataDir := t.TempDir()
	r, err := runner.New(context.Background(), runner.Config{
		MachineID:             machineID,
		HubWSURL:              wsURL,
		BearerToken:           bearer,
		DataDir:               dataDir,
		SocketPath:            "none",
		Driver:                noopMeshDriver{},
		ReconnectInitialDelay: 50 * time.Millisecond,
		ReconnectMaxDelay:     200 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("runner.New(%s): %v", machineID, err)
	}
	if err := r.Start(context.Background()); err != nil {
		t.Fatalf("runner.Start(%s): %v", machineID, err)
	}
	e.runners = append(e.runners, r)

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if e.srv.RunnerGateway().IsConnected(machineID) {
			return r
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("runner %s did not connect within 5s", machineID)
	return nil
}

func dialMesh(ctx context.Context, baseURL string, spec protocol.MeshDialSpec, hdr http.Header) (*websocket.Conn, *http.Response, error) {
	enc, err := protocol.EncodeMeshSpecHeader(spec)
	if err != nil {
		return nil, nil, err
	}
	h := hdr.Clone()
	if h == nil {
		h = http.Header{}
	}
	h.Set(protocol.MeshSpecHeader, enc)
	wsURL := "ws" + strings.TrimPrefix(baseURL, "http") + "/api/v1/mesh/dial"
	return websocket.Dial(ctx, wsURL, &websocket.DialOptions{HTTPHeader: h})
}

func assertPingStreamSHA256(t *testing.T, ctx context.Context, conn *websocket.Conn, size int) {
	t.Helper()
	conn.SetReadLimit(-1)
	nc := websocket.NetConn(ctx, conn, websocket.MessageBinary)
	mc := protocol.NewMeshConn(nc)

	payload := make([]byte, size)
	if _, err := rand.Read(payload); err != nil {
		t.Fatal(err)
	}
	want := sha256.Sum256(payload)

	writeErr := make(chan error, 1)
	go func() {
		if _, err := mc.WriteData(payload); err != nil {
			writeErr <- err
			return
		}
		writeErr <- mc.WriteEOF()
	}()

	h := sha256.New()
	var gotExit bool
	for {
		f, err := mc.ReadFrame()
		if err != nil {
			t.Fatalf("ReadFrame: %v", err)
		}
		switch f.Channel {
		case protocol.MeshChanData:
			h.Write(f.Payload)
		case protocol.MeshChanExit:
			var exit protocol.MeshExitPayload
			if err := json.Unmarshal(f.Payload, &exit); err != nil {
				t.Fatalf("decode exit: %v", err)
			}
			if exit.ExitCode != 0 {
				t.Fatalf("expected exitCode 0, got %+v", exit)
			}
			gotExit = true
		}
		if gotExit {
			break
		}
	}
	if err := <-writeErr; err != nil {
		t.Fatalf("write error: %v", err)
	}
	var got [32]byte
	copy(got[:], h.Sum(nil))
	if got != want {
		t.Fatalf("sha256 mismatch for %d bytes: got %x want %x", size, got, want)
	}
}

func TestMesh_FullNodePingMultiMiBAndHeartbeatIsolation(t *testing.T) {
	t.Parallel()
	env := newMeshTestEnv(t)
	env.startRunner(t, "studio-full", env.fullToken)

	// 1. Full node via ock_ client token transfers 8 MiB to studio-full while concurrent RPCs run.
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	spec := protocol.MeshDialSpec{Target: "studio-full", Kind: protocol.MeshStreamPing}
	hdr := http.Header{"Authorization": []string{"Bearer " + env.fullClient}}
	conn, resp, err := dialMesh(ctx, env.ts.URL, spec, hdr)
	if err != nil {
		t.Fatalf("dialMesh full ock_ failed (resp=%v): %v", resp, err)
	}
	defer conn.CloseNow()

	var rpcWG sync.WaitGroup
	rpcErrs := make(chan error, 5)
	rpcWG.Add(1)
	go func() {
		defer rpcWG.Done()
		for i := 0; i < 5; i++ {
			// Verify Hub->Runner control WS stays responsive during 8 MiB stream transfer.
			res, err := env.srv.RunnerGateway().CallRPC(ctx, "studio-full", "nonexistent_noop_probe", nil, 2*time.Second)
			if err != nil {
				rpcErrs <- fmt.Errorf("control RPC %d timed out/failed during stream: %w", i, err)
				return
			}
			_ = res // expected OK=false quickly, proving control WS is not head-of-line blocked
			if !env.srv.RunnerGateway().IsConnected("studio-full") {
				rpcErrs <- fmt.Errorf("runner disconnected during stream")
				return
			}
			time.Sleep(15 * time.Millisecond)
		}
	}()

	assertPingStreamSHA256(t, ctx, conn, 8<<20)
	rpcWG.Wait()
	close(rpcErrs)
	for err := range rpcErrs {
		t.Fatal(err)
	}
	_ = conn.Close(websocket.StatusNormalClosure, "done")

	// 2. Full node via ork_ runner token also succeeds.
	runnerHdr := http.Header{
		"X-Orbit-Machine-Id": []string{"hub-node"},
		"Authorization":      []string{"Bearer " + env.hubToken},
	}
	conn2, _, err := dialMesh(ctx, env.ts.URL, spec, runnerHdr)
	if err != nil {
		t.Fatalf("dialMesh full ork_ failed: %v", err)
	}
	defer conn2.CloseNow()
	assertPingStreamSHA256(t, ctx, conn2, 1<<20)
	_ = conn2.Close(websocket.StatusNormalClosure, "done")
}

func TestMesh_TargetResolutionAndJoinTokenSecurity(t *testing.T) {
	t.Parallel()
	env := newMeshTestEnv(t)
	env.startRunner(t, "studio-full", env.fullToken)

	// Set displayAlias on studio-full.
	alias := "MacStudioMain"
	rPatch, bPatch := doJSONReq(t, http.MethodPatch, env.ts.URL+"/api/machines/studio-full", protocol.UpdateMachineRequest{
		DisplayAlias: &alias,
	}, nil)
	if rPatch.StatusCode != http.StatusOK {
		t.Fatalf("PATCH studio-full failed: %d %s", rPatch.StatusCode, bPatch)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	hdr := http.Header{"Authorization": []string{"Bearer " + env.humanClient}}

	// Resolve by displayAlias (case-insensitive) and displayName.
	for _, ref := range []string{"macstudiomain", "Studio Box", "studio-full"} {
		conn, _, err := dialMesh(ctx, env.ts.URL, protocol.MeshDialSpec{Target: ref, Kind: protocol.MeshStreamPing}, hdr)
		if err != nil {
			t.Fatalf("dialMesh target %q failed: %v", ref, err)
		}
		assertPingStreamSHA256(t, ctx, conn, 64<<10)
		_ = conn.Close(websocket.StatusNormalClosure, "done")
	}

	// Unknown -> 404 ERR_MACHINE_NOT_FOUND
	if _, resp, err := dialMesh(ctx, env.ts.URL, protocol.MeshDialSpec{Target: "no-such-box", Kind: protocol.MeshStreamPing}, hdr); err == nil || resp == nil || resp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 for unknown target, got resp=%v err=%v", resp, err)
	}

	// Offline -> 503 ERR_MACHINE_OFFLINE
	if _, resp, err := dialMesh(ctx, env.ts.URL, protocol.MeshDialSpec{Target: "vps-worker", Kind: protocol.MeshStreamPing}, hdr); err == nil || resp == nil || resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 for offline target, got resp=%v err=%v", resp, err)
	}

	// Ambiguous displayAlias -> 409 ERR_AMBIGUOUS_MACHINE
	rPatch2, bPatch2 := doJSONReq(t, http.MethodPatch, env.ts.URL+"/api/machines/vps-worker", protocol.UpdateMachineRequest{
		DisplayAlias: &alias,
	}, nil)
	if rPatch2.StatusCode != http.StatusOK {
		t.Fatalf("PATCH vps-worker failed: %d %s", rPatch2.StatusCode, bPatch2)
	}
	if _, resp, err := dialMesh(ctx, env.ts.URL, protocol.MeshDialSpec{Target: "MacStudioMain", Kind: protocol.MeshStreamPing}, hdr); err == nil || resp == nil || resp.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 for ambiguous alias, got resp=%v err=%v", resp, err)
	}

	// Bogus join token -> 403
	joinURL := "ws" + strings.TrimPrefix(env.ts.URL, "http") + "/api/v1/mesh/join/does-not-exist"
	if _, resp, err := websocket.Dial(ctx, joinURL, &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": []string{"Bearer invalid-token"}},
	}); err == nil || resp == nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for invalid join token, got resp=%v err=%v", resp, err)
	}
}

func TestMesh_WorkerRoleGateElevationAndImmediateTeardown(t *testing.T) {
	t.Parallel()
	env := newMeshTestEnv(t)
	env.startRunner(t, "studio-full", env.fullToken)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	spec := protocol.MeshDialSpec{Target: "studio-full", Kind: protocol.MeshStreamPing}
	workerClientHdr := http.Header{"Authorization": []string{"Bearer " + env.workClient}}
	workerRunnerHdr := http.Header{
		"X-Orbit-Machine-Id": []string{"vps-worker"},
		"Authorization":      []string{"Bearer " + env.workerToken},
	}

	// 1. Disarmed worker MUST receive 403 ERR_ELEVATION_REQUIRED for both ock_ and ork_.
	for name, h := range map[string]http.Header{"ock_": workerClientHdr, "ork_": workerRunnerHdr} {
		_, resp, err := dialMesh(ctx, env.ts.URL, spec, h)
		if err == nil || resp == nil || resp.StatusCode != http.StatusForbidden {
			t.Fatalf("disarmed worker %s expected 403, got resp=%v err=%v", name, resp, err)
		}
	}

	// 2. Arm worker, then verify worker-bound ock_ is STILL blocked from control-plane mutations.
	env.srv.MeshElevationGate().ArmMachine("vps-worker", 5*time.Minute, 5*time.Minute)
	doAuthJSON := func(method, path string, body any) (int, []byte) {
		return doJSONReqWithHeaders(t, method, env.ts.URL+path, body, map[string]string{
			"Authorization": "Bearer " + env.workClient,
		})
	}
	if code, _ := doAuthJSON(http.MethodGet, "/api/machines", nil); code != http.StatusOK {
		t.Fatalf("expected GET /api/machines 200 for worker ock_, got %d", code)
	}
	for _, tc := range []struct {
		method string
		path   string
		body   any
	}{
		{http.MethodPost, "/api/pairing/codes", map[string]any{"scope": "both"}},
		{http.MethodPatch, "/api/machines/vps-worker", map[string]any{"role": "full"}},
		{http.MethodDelete, "/api/machines/studio-full", nil},
		{http.MethodPost, "/api/projects", map[string]any{"id": "evil", "displayName": "Evil"}},
	} {
		code, raw := doAuthJSON(tc.method, tc.path, tc.body)
		if code != http.StatusForbidden || !strings.Contains(string(raw), "ERR_WORKER_RESTRICTED") {
			t.Fatalf("armed worker %s %s expected 403 ERR_WORKER_RESTRICTED, got %d %s", tc.method, tc.path, code, raw)
		}
	}

	// 3. Armed worker can open a stream; DisarmMachine immediately tears down the active stream (< 200ms).
	conn, _, err := dialMesh(ctx, env.ts.URL, spec, workerRunnerHdr)
	if err != nil {
		t.Fatalf("armed worker dialMesh failed: %v", err)
	}
	defer conn.CloseNow()
	nc := websocket.NetConn(ctx, conn, websocket.MessageBinary)
	mc := protocol.NewMeshConn(nc)
	if _, err := mc.WriteData([]byte("alive")); err != nil {
		t.Fatalf("WriteData alive: %v", err)
	}
	f, err := mc.ReadFrame()
	if err != nil || string(f.Payload) != "alive" {
		t.Fatalf("expected alive echo, got %+v err=%v", f, err)
	}

	disarmAt := time.Now()
	if !env.srv.MeshElevationGate().DisarmMachine("vps-worker") {
		t.Fatal("expected DisarmMachine to report active lease")
	}
	readErrCh := make(chan error, 1)
	go func() {
		_, err := mc.ReadFrame()
		readErrCh <- err
	}()
	select {
	case err := <-readErrCh:
		if err == nil {
			t.Fatal("expected stream read error after DisarmMachine")
		}
		if d := time.Since(disarmAt); d > 200*time.Millisecond {
			t.Fatalf("teardown took %s (> 200ms)", d)
		}
	case <-time.After(1 * time.Second):
		t.Fatal("active stream was not torn down after DisarmMachine")
	}

	// 4. Short TTL expiry tears down active stream immediately (< 200ms past expiry).
	env.srv.MeshElevationGate().ArmMachine("vps-worker", 120*time.Millisecond, 120*time.Millisecond)
	conn2, _, err := dialMesh(ctx, env.ts.URL, spec, workerClientHdr)
	if err != nil {
		t.Fatalf("short-TTL armed worker dialMesh failed: %v", err)
	}
	defer conn2.CloseNow()
	mc2 := protocol.NewMeshConn(websocket.NetConn(ctx, conn2, websocket.MessageBinary))
	errCh2 := make(chan error, 1)
	go func() {
		_, err := mc2.ReadFrame()
		errCh2 <- err
	}()
	select {
	case err := <-errCh2:
		if err == nil {
			t.Fatal("expected stream close on TTL expiry")
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("active stream was not torn down on TTL expiry")
	}
}

func TestMesh_ReviewFixesP1(t *testing.T) {
	t.Parallel()
	env := newMeshTestEnv(t)
	env.startRunner(t, "studio-full", env.fullToken)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	// P1 #2a: Hub rejects creating worker pairing code with client-only scope.
	code, raw := doJSONReqWithHeaders(t, http.MethodPost, env.ts.URL+"/api/pairing/codes", map[string]any{
		"scope": "client",
		"role":  "worker",
	}, map[string]string{
		"Authorization": "Bearer " + env.humanClient,
	})
	if code != http.StatusBadRequest || !strings.Contains(string(raw), "ERR_INVALID_SCOPE") {
		t.Fatalf("expected 400 ERR_INVALID_SCOPE for worker+client pairing code, got %d %s", code, raw)
	}

	// P1 #2b: Store rejects claiming a worker+both pairing code with WantRunner=false (prevents unbound ock_).
	codeHash := store.HashSecret("worker-both-test-code")
	if _, err := env.st.CreatePairingCode(ctx, store.CreatePairingCodeParams{
		CodeHash:   codeHash,
		Scope:      protocol.PairingScopeBoth,
		Role:       protocol.MachineRoleWorker,
		CreatedBy:  "test",
		TTLSeconds: 300,
		MaxActive:  5,
	}); err != nil {
		t.Fatalf("CreatePairingCode: %v", err)
	}
	if _, err := env.st.ClaimPairingCode(ctx, store.ClaimPairingCodeParams{
		CodeHash:   codeHash,
		WantRunner: false,
		WantClient: true,
	}); err == nil {
		t.Fatal("expected ClaimPairingCode to reject worker pairing code with WantRunner=false")
	}

	// P1 #3: Default-deny blocks /api/v1/bus/webhooks and /api/settings/voice for armed worker ock_.
	env.srv.MeshElevationGate().ArmMachine("vps-worker", 5*time.Minute, 5*time.Minute)
	for _, tc := range []struct {
		method string
		path   string
		body   any
	}{
		{http.MethodPost, "/api/v1/bus/webhooks", map[string]any{"sourceId": "evil", "projectId": "p"}},
		{http.MethodPatch, "/api/settings/voice", map[string]any{"provider": "local"}},
	} {
		st, body := doJSONReqWithHeaders(t, tc.method, env.ts.URL+tc.path, tc.body, map[string]string{
			"Authorization": "Bearer " + env.workClient,
		})
		if st != http.StatusForbidden || !strings.Contains(string(body), "ERR_WORKER_RESTRICTED") {
			t.Fatalf("armed worker %s %s expected 403 ERR_WORKER_RESTRICTED, got %d %s", tc.method, tc.path, st, body)
		}
	}

	// P1 #6: ArmMachine clamps hardTTL <= 30m and idleTTL <= min(hardTTL, 15m).
	before := time.Now()
	expMs := env.srv.MeshElevationGate().ArmMachine("vps-worker", 24*time.Hour, 10*time.Hour)
	gotTTL := time.Until(time.UnixMilli(expMs))
	if gotTTL > 15*time.Minute+5*time.Second || gotTTL < 14*time.Minute {
		t.Fatalf("expected clamped idle expiry ~15m (since %s), got %s", before, gotTTL)
	}
	env.srv.MeshElevationGate().DisarmMachine("vps-worker")

	// P1 #8: Cross-origin browser CSWSH rejected under dev-open before WS upgrade.
	spec := protocol.MeshDialSpec{Target: "studio-full", Kind: protocol.MeshStreamPing}
	_, resp, err := dialMesh(ctx, env.ts.URL, spec, http.Header{"Origin": []string{"https://evil.example"}})
	if err == nil || resp == nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for cross-origin /api/v1/mesh/dial under dev-open, got resp=%v err=%v", resp, err)
	}
	joinURL := "ws" + strings.TrimPrefix(env.ts.URL, "http") + "/api/v1/mesh/join/any"
	if _, resp2, err2 := websocket.Dial(ctx, joinURL, &websocket.DialOptions{
		HTTPHeader: http.Header{
			"Authorization": []string{"Bearer tok"},
			"Origin":        []string{"https://evil.example"},
		},
	}); err2 == nil || resp2 == nil || resp2.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for cross-origin /api/v1/mesh/join, got resp=%v err=%v", resp2, err2)
	}

	// P1 #5: Continuous stream traffic extends past idleTTL up to hardTTL.
	env.srv.MeshElevationGate().ArmMachine("vps-worker", 1600*time.Millisecond, 500*time.Millisecond)
	workerRunnerHdr := http.Header{
		"X-Orbit-Machine-Id": []string{"vps-worker"},
		"Authorization":      []string{"Bearer " + env.workerToken},
	}
	conn, _, err := dialMesh(ctx, env.ts.URL, spec, workerRunnerHdr)
	if err != nil {
		t.Fatalf("dialMesh for sliding idle test failed: %v", err)
	}
	defer conn.CloseNow()
	mc := protocol.NewMeshConn(websocket.NetConn(ctx, conn, websocket.MessageBinary))
	for i := 0; i < 6; i++ {
		if _, err := mc.WriteData([]byte("keepalive")); err != nil {
			t.Fatalf("tick %d WriteData failed before hardTTL: %v", i, err)
		}
		if _, err := mc.ReadFrame(); err != nil {
			t.Fatalf("tick %d ReadFrame failed before hardTTL: %v", i, err)
		}
		time.Sleep(120 * time.Millisecond) // 6 * 120ms = 720ms > 500ms idleTTL, < 1600ms hardTTL
	}
	// Now wait for hardTTL ceiling to terminate the stream.
	hardErrCh := make(chan error, 1)
	go func() {
		_, err := mc.ReadFrame()
		hardErrCh <- err
	}()
	select {
	case err := <-hardErrCh:
		if err == nil {
			t.Fatal("expected stream close at hardTTL ceiling")
		}
	case <-time.After(2500 * time.Millisecond):
		t.Fatal("stream stayed alive past hardTTL ceiling")
	}

	// P1 #7: Removing target machine immediately tears down active inbound mesh stream.
	hdrHuman := http.Header{"Authorization": []string{"Bearer " + env.humanClient}}
	connDel, _, err := dialMesh(ctx, env.ts.URL, spec, hdrHuman)
	if err != nil {
		t.Fatalf("dialMesh for target removal test failed: %v", err)
	}
	defer connDel.CloseNow()
	mcDel := protocol.NewMeshConn(websocket.NetConn(ctx, connDel, websocket.MessageBinary))
	if _, err := mcDel.WriteData([]byte("ping")); err != nil {
		t.Fatalf("WriteData ping: %v", err)
	}
	if _, err := mcDel.ReadFrame(); err != nil {
		t.Fatalf("ReadFrame ping: %v", err)
	}
	delErrCh := make(chan error, 1)
	go func() {
		_, err := mcDel.ReadFrame()
		delErrCh <- err
	}()
	delCode, delBody := doJSONReqWithHeaders(t, http.MethodDelete, env.ts.URL+"/api/machines/studio-full", nil, map[string]string{
		"Authorization": "Bearer " + env.humanClient,
	})
	if delCode != http.StatusOK {
		t.Fatalf("DELETE studio-full failed: %d %s", delCode, delBody)
	}
	select {
	case err := <-delErrCh:
		if err == nil {
			t.Fatal("expected inbound stream closed on target machine removal")
		}
	case <-time.After(1 * time.Second):
		t.Fatal("active stream to removed target was not torn down")
	}
}

func doJSONReqWithHeaders(t *testing.T, method, url string, body any, headers map[string]string) (int, []byte) {
	t.Helper()
	var rd *strings.Reader
	if body != nil {
		raw, _ := json.Marshal(body)
		rd = strings.NewReader(string(raw))
	} else {
		rd = strings.NewReader("")
	}
	req, err := http.NewRequest(method, url, rd)
	if err != nil {
		t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	buf := new(strings.Builder)
	var tmp [4096]byte
	for {
		n, rerr := resp.Body.Read(tmp[:])
		if n > 0 {
			buf.Write(tmp[:n])
		}
		if rerr != nil {
			break
		}
	}
	return resp.StatusCode, []byte(buf.String())
}

func TestMesh_ReviewFixesR2(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	env := newMeshTestEnv(t)
	env.startRunner(t, "vps-worker", env.workerToken)

	// R2 #1a: Pairing code bound to an existing worker machine inherits worker role when role is omitted,
	// and rejects explicit escalation to role=full with 400 ERR_INVALID_ROLE.
	hdrHumanJSON := map[string]string{"Authorization": "Bearer " + env.humanClient}
	code, body := doJSONReqWithHeaders(t, http.MethodPost, env.ts.URL+"/api/pairing/codes", protocol.CreatePairingCodeRequest{
		Scope:         protocol.PairingScopeBoth,
		BindMachineID: "vps-worker",
		Role:          protocol.MachineRoleFull,
	}, hdrHumanJSON)
	if code != http.StatusBadRequest || !strings.Contains(string(body), "ERR_INVALID_ROLE") {
		t.Fatalf("expected 400 ERR_INVALID_ROLE for bound worker with full role, got %d %s", code, body)
	}
	code, body = doJSONReqWithHeaders(t, http.MethodPost, env.ts.URL+"/api/pairing/codes", protocol.CreatePairingCodeRequest{
		Scope:         protocol.PairingScopeBoth,
		BindMachineID: "vps-worker",
	}, hdrHumanJSON)
	if code != http.StatusCreated {
		t.Fatalf("expected 201 for bound worker pairing code with omitted role, got %d %s", code, body)
	}
	var pairedResp protocol.CreatePairingCodeResponse
	if err := json.Unmarshal(body, &pairedResp); err != nil {
		t.Fatalf("unmarshal pairing response: %v", err)
	}
	if pairedResp.Role != protocol.MachineRoleWorker {
		t.Fatalf("expected inherited role=worker, got %q", pairedResp.Role)
	}

	// R2 #1b: store.ClaimPairingCode checks existing bound machine role in SQLite even if code row says full.
	boundCodeHash := store.HashSecret("R2BOUNDWORKER01")
	if _, err := env.st.CreatePairingCode(ctx, store.CreatePairingCodeParams{
		CodeHash:      boundCodeHash,
		Scope:         protocol.PairingScopeBoth,
		Role:          protocol.MachineRoleFull,
		BindMachineID: "vps-worker",
		CreatedBy:     "admin",
		TTLSeconds:    300,
		MaxActive:     10,
	}); err != nil {
		t.Fatalf("CreatePairingCode bound worker: %v", err)
	}
	if _, err := env.st.ClaimPairingCode(ctx, store.ClaimPairingCodeParams{
		CodeHash:   boundCodeHash,
		WantRunner: false,
		WantClient: true,
	}); !errors.Is(err, store.ErrPairingInvalid) {
		t.Fatalf("expected ErrPairingInvalid for client-only claim on bound worker machine, got %v", err)
	}

	// R2 #6: Oversized MeshDialSpec (> 8 KiB) rejected with 413 ERR_INVALID_MESH_SPEC before CallRPC.
	oversized := protocol.MeshDialSpec{
		Target: "studio-full",
		Kind:   protocol.MeshStreamPing,
		Path:   strings.Repeat("a", protocol.MaxMeshDialSpecBytes+128),
	}
	encBig, err := protocol.EncodeMeshSpecHeader(oversized)
	if err != nil {
		t.Fatalf("EncodeMeshSpecHeader oversized: %v", err)
	}
	bigReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, env.ts.URL+"/api/v1/mesh/dial", nil)
	bigReq.Header.Set("Authorization", "Bearer "+env.humanClient)
	bigReq.Header.Set(protocol.MeshSpecHeader, encBig)
	bigResp, err := http.DefaultClient.Do(bigReq)
	if err != nil {
		t.Fatalf("do oversized mesh dial: %v", err)
	}
	bigResp.Body.Close()
	if bigResp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 for oversized MeshDialSpec, got %d", bigResp.StatusCode)
	}

	// R2 #5: Demoting a full machine to worker via PATCH /api/machines/{id} immediately tears down active outbound streams.
	spec := protocol.MeshDialSpec{Target: "vps-worker", Kind: protocol.MeshStreamPing}
	hdrFull := http.Header{"Authorization": []string{"Bearer " + env.fullClient}}
	connOut, _, err := dialMesh(ctx, env.ts.URL, spec, hdrFull)
	if err != nil {
		t.Fatalf("dialMesh studio-full -> vps-worker failed: %v", err)
	}
	defer connOut.CloseNow()
	mcOut := protocol.NewMeshConn(websocket.NetConn(ctx, connOut, websocket.MessageBinary))
	if _, err := mcOut.WriteData([]byte("hello")); err != nil {
		t.Fatalf("WriteData hello: %v", err)
	}
	if _, err := mcOut.ReadFrame(); err != nil {
		t.Fatalf("ReadFrame hello: %v", err)
	}
	demoteErrCh := make(chan error, 1)
	go func() {
		_, err := mcOut.ReadFrame()
		demoteErrCh <- err
	}()
	workerRole := protocol.MachineRoleWorker
	patchCode, patchBody := doJSONReqWithHeaders(t, http.MethodPatch, env.ts.URL+"/api/machines/studio-full", protocol.UpdateMachineRequest{
		Role: &workerRole,
	}, hdrHumanJSON)
	if patchCode != http.StatusOK {
		t.Fatalf("PATCH studio-full -> worker failed: %d %s", patchCode, patchBody)
	}
	select {
	case err := <-demoteErrCh:
		if err == nil {
			t.Fatal("expected active outbound stream closed after role demotion to worker")
		}
	case <-time.After(1 * time.Second):
		t.Fatal("active outbound stream was not torn down after role demotion")
	}
}

