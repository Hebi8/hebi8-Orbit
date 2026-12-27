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
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/Hebi8/hebi8-Orbit/internal/hub"
	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/runner"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

func startMachineRegistryTestHub(t *testing.T, machinesYAML string, optsFn func(*hub.ServerOptions)) (*hub.Server, *store.Store, *httptest.Server, protocol.HubConfig, string) {
	t.Helper()
	ctx := t.Context()
	tmp := t.TempDir()
	cfgDir := filepath.Join(tmp, "config")
	dataDir := filepath.Join(tmp, "data")
	_ = os.MkdirAll(cfgDir, 0o755)
	_ = os.MkdirAll(dataDir, 0o755)
	if err := os.WriteFile(filepath.Join(cfgDir, "machines.yaml"), []byte(machinesYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(ctx, filepath.Join(dataDir, "hub.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	cfg := protocol.HubConfig{
		SchemaVersion: 1,
		ListenAddr:    "127.0.0.1:0",
		DataDir:       dataDir,
		ConfigDir:     cfgDir,
		DevOpen:       true,
	}
	opts := hub.ServerOptions{
		HubConfig:      cfg,
		Store:          st,
		RyugiRunner:    &fakeRyugiRunner{},
		DisableAutoBus: true,
	}
	if optsFn != nil {
		optsFn(&opts)
	}
	srv, err := hub.NewServer(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Shutdown)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return srv, st, ts, cfg, tmp
}

func TestHub_NetworkSettingsPatchAtomicWithConcurrentMachineDelete(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	machinesYAML := `schemaVersion: 1
machines:
  hub-node:
    displayName: "Local Hub"
    transport: local_ws
    capabilities: ["primary-dev"]
  aux-node:
    displayName: "Aux Worker"
    transport: remote_ws
    capabilities: ["linux-dev"]
`
	_, st, ts, _, _ := startMachineRegistryTestHub(t, machinesYAML, nil)

	// Concurrently fire PATCH /api/network/settings (including aux-node in dutyPriority)
	// alongside DELETE /api/machines/aux-node.
	var wg sync.WaitGroup
	errCh := make(chan error, 11)
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 10; i++ {
			wsName := "Concurrent LAN"
			payload, err := json.Marshal(protocol.UpdateNetworkSettingsRequest{
				WorkspaceName: &wsName,
				DutyPriority:  []string{"hub-node", "aux-node"},
			})
			if err != nil {
				errCh <- err
				continue
			}
			req, err := http.NewRequest(http.MethodPatch, ts.URL+"/api/network/settings", bytes.NewReader(payload))
			if err != nil {
				errCh <- err
				continue
			}
			req.Header.Set("X-Orbit-Request", "1")
			req.Header.Set("Content-Type", "application/json")
			r, err := http.DefaultClient.Do(req)
			if err != nil {
				errCh <- err
				continue
			}
			r.Body.Close()
			if r.StatusCode != http.StatusOK {
				errCh <- fmt.Errorf("PATCH /api/network/settings status=%d", r.StatusCode)
			}
		}
	}()
	go func() {
		defer wg.Done()
		time.Sleep(5 * time.Millisecond)
		req, err := http.NewRequest(http.MethodDelete, ts.URL+"/api/machines/aux-node", nil)
		if err != nil {
			errCh <- err
			return
		}
		req.Header.Set("X-Orbit-Request", "1")
		req.Header.Set("Content-Type", "application/json")
		r, err := http.DefaultClient.Do(req)
		if err != nil {
			errCh <- err
			return
		}
		b, _ := io.ReadAll(r.Body)
		r.Body.Close()
		if r.StatusCode != http.StatusOK {
			errCh <- fmt.Errorf("DELETE /api/machines/aux-node status=%d body=%s", r.StatusCode, b)
		}
	}()
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Error(err)
	}

	// Verify tombstone survived, dutyPriority excluded aux-node, and workspaceName persisted.
	dynNet, err := st.GetDynamicNetworkSettings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(dynNet.RemovedMachines, "aux-node") {
		t.Fatalf("concurrent PATCH clobbered removedMachines tombstone! got %+v", dynNet)
	}
	if slices.Contains(dynNet.DutyPriority, "aux-node") {
		t.Fatalf("removed machine aux-node leaked into dutyPriority: %+v", dynNet.DutyPriority)
	}
	if dynNet.WorkspaceName != "Concurrent LAN" {
		t.Fatalf("expected WorkspaceName='Concurrent LAN', got %q", dynNet.WorkspaceName)
	}
}

func TestHub_RepairSameIDPreservesRemoteWSOverStaleYAMLOnReloadAndBootstrap(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	machinesYAML := `schemaVersion: 1
machines:
  hub-node:
    displayName: "Local Hub"
    transport: local_ws
    capabilities: ["primary-dev"]
  deploy-vps:
    displayName: "Old Deploy VPS"
    transport: ssh_outbound
    sshAlias: old-vps
    capabilities: ["deploy-node"]
`
	srv, st, ts, cfg, _ := startMachineRegistryTestHub(t, machinesYAML, nil)
	machPath := filepath.Join(cfg.ConfigDir, "machines.yaml")

	// 1. Delete YAML ssh_outbound machine deploy-vps.
	rDel, bDel := doJSONReq(t, http.MethodDelete, ts.URL+"/api/machines/deploy-vps", nil, nil)
	if rDel.StatusCode != http.StatusOK {
		t.Fatalf("delete deploy-vps: %d %s", rDel.StatusCode, bDel)
	}

	// 2. Re-pair with the exact same ID "deploy-vps" as a real remote_ws runner.
	rCode, bCode := doJSONReq(t, http.MethodPost, ts.URL+"/api/pairing/codes", protocol.CreatePairingCodeRequest{
		Scope: protocol.PairingScopeRunner,
	}, nil)
	if rCode.StatusCode != http.StatusCreated {
		t.Fatalf("create pairing code: %d %s", rCode.StatusCode, bCode)
	}
	var pCode protocol.CreatePairingCodeResponse
	_ = json.Unmarshal(bCode, &pCode)

	rClaim, bClaim := doJSONReq(t, http.MethodPost, ts.URL+"/api/pairing/claim", protocol.ClaimPairingRequest{
		Code:       pCode.Code,
		WantRunner: true,
		Machine:    &protocol.ClaimMachineInfo{ProposedID: "deploy-vps", DisplayName: "Paired Remote Runner"},
	}, nil)
	if rClaim.StatusCode != http.StatusOK {
		t.Fatalf("claim pairing code: %d %s", rClaim.StatusCode, bClaim)
	}
	var claimed protocol.ClaimPairingResponse
	_ = json.Unmarshal(bClaim, &claimed)
	if claimed.MachineID != "deploy-vps" {
		t.Fatalf("expected reclaimed ID deploy-vps, got %q", claimed.MachineID)
	}

	// 3. Old machines.yaml (still containing deploy-vps: ssh_outbound) stays on disk; run ReloadConfig!
	if err := os.WriteFile(machPath, []byte(machinesYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := srv.ReloadConfig(ctx); err != nil {
		t.Fatalf("ReloadConfig failed: %v", err)
	}

	verifyPairedRemoteWS := func(label, baseURL string) {
		t.Helper()
		_, bBoot := doJSONReq(t, http.MethodGet, baseURL+"/api/bootstrap", nil, nil)
		var boot protocol.BootstrapResponse
		_ = json.Unmarshal(bBoot, &boot)
		found := false
		for _, m := range boot.Machines {
			if m.MachineID == "deploy-vps" {
				found = true
				if m.TransportMode != protocol.TransportRemoteWS {
					t.Fatalf("[%s] expected deploy-vps transportMode=remote_ws after ReloadConfig, got %s", label, m.TransportMode)
				}
				if m.Source != protocol.MachineSourcePaired {
					t.Fatalf("[%s] expected deploy-vps source=paired, got %s", label, m.Source)
				}
				if m.DisplayName != "Paired Remote Runner" {
					t.Fatalf("[%s] expected paired displayName preserved, got %q", label, m.DisplayName)
				}
			}
		}
		if !found {
			t.Fatalf("[%s] deploy-vps missing from bootstrap", label)
		}
	}

	verifyPairedRemoteWS("after-reload", ts.URL)

	// 4. Fresh server restart against the same SQLite + old machines.yaml MUST stay remote_ws & paired!
	srv2, err := hub.NewServer(ctx, hub.ServerOptions{
		HubConfig:   cfg,
		Store:       st,
		RyugiRunner: &fakeRyugiRunner{},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer srv2.Shutdown()
	ts2 := httptest.NewServer(srv2.Handler())
	defer ts2.Close()

	verifyPairedRemoteWS("after-restart", ts2.URL)
}

func TestHub_PABriefExcludesRemovedMachinesAndConcurrentYAMLDeleteSafe(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	machinesYAML := `schemaVersion: 1
machines:
  hub-node:
    displayName: "Local Hub"
    transport: local_ws
    capabilities: ["primary-dev"]
  aux-node:
    displayName: "Aux Node"
    transport: remote_ws
    capabilities: ["linux-dev"]
  mac-node:
    displayName: "Mac Node"
    transport: remote_ws
    capabilities: ["macos-env"]
  deploy-vps:
    displayName: "Deploy VPS"
    transport: ssh_outbound
    capabilities: ["deploy-node"]
`
	_, st, ts, cfg, _ := startMachineRegistryTestHub(t, machinesYAML, nil)
	cfgDir := cfg.ConfigDir
	machPath := filepath.Join(cfgDir, "machines.yaml")

	// Concurrently delete 3 YAML machines -> serialized YAML write-back with unique temp files must stay intact.
	targets := []string{"aux-node", "mac-node", "deploy-vps"}
	var wg sync.WaitGroup
	errCh := make(chan error, len(targets))
	for _, id := range targets {
		wg.Add(1)
		go func(mid string) {
			defer wg.Done()
			req, err := http.NewRequest(http.MethodDelete, ts.URL+"/api/machines/"+mid, nil)
			if err != nil {
				errCh <- err
				return
			}
			req.Header.Set("X-Orbit-Request", "1")
			req.Header.Set("Content-Type", "application/json")
			r, err := http.DefaultClient.Do(req)
			if err != nil {
				errCh <- err
				return
			}
			b, _ := io.ReadAll(r.Body)
			r.Body.Close()
			if r.StatusCode != http.StatusOK {
				errCh <- fmt.Errorf("concurrent DELETE %s failed: %d %s", mid, r.StatusCode, b)
			}
		}(id)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Error(err)
	}

	// Verify machines.yaml has ONLY hub-node left and no stray temp files remain.
	loaded, err := protocol.LoadMachinesConfig(machPath)
	if err != nil {
		t.Fatalf("machines.yaml corrupted after concurrent deletes: %v", err)
	}
	if len(loaded.Machines) != 1 {
		t.Fatalf("expected only hub-node in machines.yaml, got %+v", loaded.Machines)
	}
	if _, ok := loaded.Machines["hub-node"]; !ok {
		t.Fatalf("hub-node unexpectedly removed from machines.yaml")
	}
	entries, err := os.ReadDir(cfgDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.Contains(e.Name(), ".tmp") {
			t.Fatalf("leftover temp file in configDir: %s", e.Name())
		}
	}

	// Verify PA brief excludes all removed machines from both Machines slice and summary denominator.
	brief, err := st.BuildPABrief(ctx, 24, "", loaded.Machines)
	if err != nil {
		t.Fatalf("BuildPABrief failed: %v", err)
	}
	if len(brief.Machines) != 1 || brief.Machines[0].MachineID != "hub-node" {
		t.Fatalf("expected PA brief to include only hub-node, got %+v", brief.Machines)
	}
	if !strings.Contains(brief.Summary, "在线节点 1/1") {
		t.Fatalf("expected PA brief summary denominator 1/1 (excluding removed machines), got %q", brief.Summary)
	}
}

func TestHub_MachineMCPCatalogEndpointsSecurityGateAndHotBroadcast(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	tokFull := "tok_full_mcp_1"
	tokWorker := "tok_worker_mcp_1"
	tokLegacy := "tok_legacy_mcp_1"
	hashTok := func(raw string) string {
		sum := sha256.Sum256([]byte(raw))
		return "sha256:" + hex.EncodeToString(sum[:])
	}

	machinesYAML := fmt.Sprintf(`schemaVersion: 1
machines:
  hub-node:
    displayName: "Local Hub"
    transport: local_ws
    tokenHash: %q
    capabilities: ["primary-dev"]
  worker-node:
    displayName: "Restricted Worker"
    transport: remote_ws
    tokenHash: %q
    capabilities: ["worker-dev"]
  legacy-node:
    displayName: "Legacy Runner"
    transport: remote_ws
    tokenHash: %q
    capabilities: ["linux-dev"]
  offline-node:
    displayName: "Offline Node"
    transport: remote_ws
    capabilities: ["linux-dev"]
  deploy-vps:
    displayName: "Deploy VPS"
    transport: ssh_outbound
    capabilities: ["deploy-node"]
`, hashTok(tokFull), hashTok(tokWorker), hashTok(tokLegacy))
	srv, st, ts, _, tmp := startMachineRegistryTestHub(t, machinesYAML, func(o *hub.ServerOptions) {
		o.HeartbeatInterval = 30 * time.Second // Long heartbeat ensures immediate hot refresh is NOT waiting on heartbeats.
		o.LeaseTTL = 60 * time.Second
	})
	runnerCfgDir := filepath.Join(tmp, "runner-cfg")
	runnerDataDir := filepath.Join(tmp, "runner-data")
	_ = os.MkdirAll(runnerCfgDir, 0o700)
	_ = os.MkdirAll(runnerDataDir, 0o755)

	doReq := func(method, path string, body any) (int, []byte) {
		t.Helper()
		var rd io.Reader
		if body != nil {
			b, err := json.Marshal(body)
			if err != nil {
				t.Fatal(err)
			}
			rd = bytes.NewReader(b)
		}
		req, err := http.NewRequestWithContext(ctx, method, ts.URL+path, rd)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("X-Orbit-Request", "1")
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, raw
	}

	// Mark worker-node role=worker via PATCH /api/machines/worker-node.
	workerRole := protocol.MachineRoleWorker
	if status, raw := doReq(http.MethodPatch, "/api/machines/worker-node", protocol.UpdateMachineRequest{Role: &workerRole}); status != http.StatusOK {
		t.Fatalf("PATCH worker-node role failed: %d %s", status, raw)
	}

	// Connect real Runner on hub-node (advertises mcp_catalog_v1).
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws/runner"
	r, err := runner.New(ctx, runner.Config{
		MachineID:             "hub-node",
		HubHTTPURL:            ts.URL,
		HubWSURL:              wsURL,
		BearerToken:           tokFull,
		DataDir:               runnerDataDir,
		ConfigDir:             runnerCfgDir,
		SocketPath:            "none",
		Driver:                noopMeshDriver{},
		ReconnectInitialDelay: 50 * time.Millisecond,
		ReconnectMaxDelay:     200 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close(context.Background()) }()

	// Connect mock WS runner for worker-node (EVEN WITH mcp_catalog_v1) and legacy-node (WITHOUT mcp_catalog_v1).
	dialMock := func(machineID, token string, caps []string) *websocket.Conn {
		t.Helper()
		hdr := http.Header{}
		hdr.Set("X-Orbit-Machine-Id", machineID)
		hdr.Set("Authorization", "Bearer "+token)
		c, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{HTTPHeader: hdr})
		if err != nil {
			t.Fatalf("dial %s: %v", machineID, err)
		}
		sendRunnerJSON(t, ctx, c, protocol.RunnerHelloFrame{
			Type:             protocol.RunnerMsgHello,
			ProtocolVersion:  1,
			MachineID:        machineID,
			RunnerInstanceID: "run_" + machineID,
			RunnerVersion:    "0.3.7-test",
			Capabilities:     caps,
		})
		rctx, rcancel := context.WithTimeout(ctx, 5*time.Second)
		defer rcancel()
		if _, _, err := c.Read(rctx); err != nil {
			t.Fatalf("read welcome for %s: %v", machineID, err)
		}
		return c
	}
	workerConn := dialMock("worker-node", tokWorker, []string{protocol.RunnerCapMCPCatalogV1})
	defer workerConn.CloseNow()
	legacyConn := dialMock("legacy-node", tokLegacy, []string{protocol.RunnerCapAgentsV1})
	defer legacyConn.CloseNow()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if srv.RunnerGateway().HasCapability("hub-node", protocol.RunnerCapMCPCatalogV1) &&
			srv.RunnerGateway().IsConnected("worker-node") &&
			srv.RunnerGateway().IsConnected("legacy-node") {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !srv.RunnerGateway().HasCapability("hub-node", protocol.RunnerCapMCPCatalogV1) {
		t.Fatal("real hub-node runner did not connect with mcp_catalog_v1")
	}

	// 1. Security & availability gate across all 4 routes.
	gateCases := []struct {
		method   string
		path     string
		body     any
		wantCode int
		wantErr  string
	}{
		{http.MethodGet, "/api/machines/no-such-machine/mcps", nil, http.StatusNotFound, "ERR_MACHINE_NOT_FOUND"},
		{http.MethodGet, "/api/machines/worker-node/mcps", nil, http.StatusForbidden, "ERR_WORKER_MCP_FORBIDDEN"},
		{http.MethodPut, "/api/machines/worker-node/mcps/blender", protocol.UpsertMachineMCPRequest{Type: protocol.MachineMCPTransportStdio, Enabled: true, Command: "uvx"}, http.StatusForbidden, "ERR_WORKER_MCP_FORBIDDEN"},
		{http.MethodPost, "/api/machines/worker-node/mcps/import", protocol.ImportMachineMCPsRequest{RawJSON: `{"blender":{"command":"uvx"}}`}, http.StatusForbidden, "ERR_WORKER_MCP_FORBIDDEN"},
		{http.MethodDelete, "/api/machines/worker-node/mcps/blender", nil, http.StatusForbidden, "ERR_WORKER_MCP_FORBIDDEN"},
		{http.MethodGet, "/api/machines/deploy-vps/mcps", nil, http.StatusForbidden, "ERR_WORKER_MCP_FORBIDDEN"},
		{http.MethodGet, "/api/machines/offline-node/mcps", nil, http.StatusServiceUnavailable, "ERR_MACHINE_OFFLINE"},
		{http.MethodGet, "/api/machines/legacy-node/mcps", nil, http.StatusNotImplemented, "ERR_CAPABILITY_UNSUPPORTED"},
		{http.MethodPut, "/api/machines/hub-node/mcps/orbit", protocol.UpsertMachineMCPRequest{Type: protocol.MachineMCPTransportStdio, Enabled: true, Command: "uvx"}, http.StatusBadRequest, "ERR_INVALID_MCP_NAME"},
		{http.MethodPut, "/api/machines/hub-node/mcps/no-host", protocol.UpsertMachineMCPRequest{Type: protocol.MachineMCPTransportHTTP, Enabled: true, URL: "https://:443/mcp"}, http.StatusBadRequest, "ERR_INVALID_MCP_CONFIG"},
		{http.MethodPost, "/api/machines/hub-node/mcps/import", protocol.ImportMachineMCPsRequest{RawJSON: `{"no-host":{"type":"http","url":"https://:443/mcp"}}`}, http.StatusBadRequest, "ERR_INVALID_MCP_CONFIG"},
		{http.MethodPost, "/api/machines/hub-node/mcps/import", protocol.ImportMachineMCPsRequest{RawJSON: `{}`}, http.StatusBadRequest, "ERR_INVALID_MCP_CONFIG"},
	}
	for _, tc := range gateCases {
		status, raw := doReq(tc.method, tc.path, tc.body)
		if status != tc.wantCode {
			t.Errorf("%s %s status=%d want=%d body=%s", tc.method, tc.path, status, tc.wantCode, raw)
			continue
		}
		var apiErr protocol.APIError
		_ = json.Unmarshal(raw, &apiErr)
		if apiErr.Code != tc.wantErr {
			t.Errorf("%s %s code=%q want=%q body=%s", tc.method, tc.path, apiErr.Code, tc.wantErr, raw)
		}
	}

	// 2. End-to-end PUT, GET, POST /import, DELETE on real hub-node runner + immediate availableMcps refresh & WS broadcast.
	wakeCh, unsub := srv.EventBroker().Subscribe()
	defer unsub()

	status, raw := doReq(http.MethodPut, "/api/machines/hub-node/mcps/blender", protocol.UpsertMachineMCPRequest{
		Type:    protocol.MachineMCPTransportStdio,
		Enabled: true,
		Command: "uvx",
		Args:    []string{"blender-mcp"},
		SetEnv:  map[string]string{"BLENDER_TOKEN": "hub-secret-canary-42"},
	})
	if status != http.StatusOK {
		t.Fatalf("PUT blender failed: %d %s", status, raw)
	}
	if strings.Contains(string(raw), "hub-secret-canary-42") {
		t.Fatalf("HTTP response leaked secret: %s", raw)
	}
	var putResp protocol.MachineMCPCatalogResponse
	if err := json.Unmarshal(raw, &putResp); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(putResp.AvailableMCPs, []string{"blender"}) {
		t.Fatalf("PUT availableMcps = %v, want [blender]", putResp.AvailableMCPs)
	}

	// Verify broker wakeup fired immediately and GET /api/machines reflects availableMcps without waiting for heartbeat.
	select {
	case <-wakeCh:
	case <-time.After(2 * time.Second):
		t.Fatal("expected immediate EventBroker broadcast after PUT /mcps")
	}

	status, raw = doReq(http.MethodGet, "/api/machines", nil)
	if status != http.StatusOK {
		t.Fatalf("GET /api/machines failed: %d %s", status, raw)
	}
	var listResp protocol.ListMachinesResponse
	if err := json.Unmarshal(raw, &listResp); err != nil {
		t.Fatal(err)
	}
	var hubMV *protocol.MachineView
	for i := range listResp.Machines {
		if listResp.Machines[i].MachineID == "hub-node" {
			hubMV = &listResp.Machines[i]
		}
	}
	if hubMV == nil || !slices.Equal(hubMV.AvailableMCPs, []string{"blender"}) {
		t.Fatalf("GET /api/machines hub-node.availableMcps = %v, want [blender]", hubMV)
	}

	// Import README snippet -> verify both servers present and immediately refreshed in RunnerGateway.
	status, raw = doReq(http.MethodPost, "/api/machines/hub-node/mcps/import", protocol.ImportMachineMCPsRequest{
		RawJSON: `"csp": { "command": "npx", "args": ["-y", "csp-mcp"] },`,
	})
	if status != http.StatusOK {
		t.Fatalf("POST /mcps/import failed: %d %s", status, raw)
	}
	if !slices.Equal(srv.RunnerGateway().AvailableMCPs("hub-node"), []string{"blender", "csp"}) {
		t.Fatalf("RunnerGateway.AvailableMCPs after import = %v, want [blender csp]", srv.RunnerGateway().AvailableMCPs("hub-node"))
	}

	// Delete blender -> verify only csp remains in RunnerGateway.
	status, raw = doReq(http.MethodDelete, "/api/machines/hub-node/mcps/blender", nil)
	if status != http.StatusOK {
		t.Fatalf("DELETE /mcps/blender failed: %d %s", status, raw)
	}
	if !slices.Equal(srv.RunnerGateway().AvailableMCPs("hub-node"), []string{"csp"}) {
		t.Fatalf("RunnerGateway.AvailableMCPs after delete = %v, want [csp]", srv.RunnerGateway().AvailableMCPs("hub-node"))
	}

	// Verify SQLite events table recorded machine.agents_updated and zero secrets.
	evs, err := st.ListEventsPageWithWatched(ctx, 0, 0, 200, nil)
	if err != nil {
		t.Fatal(err)
	}
	sawMachineUpdated := false
	for _, ev := range evs {
		b, _ := json.Marshal(ev)
		if strings.Contains(string(b), "hub-secret-canary-42") {
			t.Fatalf("SQLite events table leaked MCP secret: %s", b)
		}
		if ev.Kind == protocol.EventMachineAgentsUpdated {
			if mid, _ := ev.Payload["machineId"].(string); mid == "hub-node" {
				sawMachineUpdated = true
			}
		}
	}
	if !sawMachineUpdated {
		t.Fatal("expected machine.agents_updated event for hub-node after MCP catalog mutation")
	}

	// 3. Filesystem I/O errors during Runner RPC must NOT leak raw filesystem or HOME paths in HTTP responses.
	if os.Geteuid() != 0 {
		mcpPath := filepath.Join(runnerCfgDir, "mcp.json")
		if err := os.Chmod(mcpPath, 0o000); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = os.Chmod(mcpPath, 0o600) }()
		status, raw := doReq(http.MethodGet, "/api/machines/hub-node/mcps", nil)
		if status != http.StatusBadGateway {
			t.Fatalf("unreadable mcp.json status=%d want=502 body=%s", status, raw)
		}
		var apiErr protocol.APIError
		_ = json.Unmarshal(raw, &apiErr)
		if apiErr.Code != "ERR_MCP_CATALOG" {
			t.Fatalf("unreadable mcp.json code=%q want ERR_MCP_CATALOG body=%s", apiErr.Code, raw)
		}
		if strings.Contains(string(raw), runnerCfgDir) || strings.Contains(string(raw), tmp) {
			t.Fatalf("I/O error response leaked local filesystem path: %s", raw)
		}
		if home, hErr := os.UserHomeDir(); hErr == nil && home != "" && strings.Contains(string(raw), home) {
			t.Fatalf("I/O error response leaked HOME directory: %s", raw)
		}
	}
}

func TestBootstrapOmitsCommandsButMachinesRetainsCatalog(t *testing.T) {
	t.Parallel()
	_, st, ts, _ := setupSubsessionHub(t)
	probe := protocol.AgentProbe{
		Adapter: protocol.AdapterAgy, State: protocol.AgentStateReady, Enabled: true,
		Commands: []protocol.AgentSlashCommand{{Name: "review", Description: "Review changes"}},
	}
	if _, err := st.SaveMachineAgentProbes(t.Context(), "hub-node", []protocol.AgentProbe{probe}, nil); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/api/bootstrap", "/api/machines"} {
		resp, body := doJSONReq(t, http.MethodGet, ts.URL+path, nil, nil)
		var view protocol.ListMachinesResponse
		if resp.StatusCode != 200 || json.Unmarshal(body, &view) != nil {
			t.Fatalf("invalid %s: %s", path, body)
		}
		var found bool
		for _, m := range view.Machines {
			for _, a := range m.Agents {
				if m.MachineID == "hub-node" && a.Adapter == probe.Adapter {
					found = a.State == probe.State
					if path == "/api/bootstrap" && a.Commands != nil {
						t.Fatal("bootstrap included a command catalog")
					}
					if path == "/api/machines" && (len(a.Commands) != 1 || a.Commands[0] != probe.Commands[0]) {
						t.Fatal("missing full command catalog")
					}
				}
			}
		}
		if !found {
			t.Fatalf("missing agent in %s", path)
		}
	}
}

func TestRunnerRoundTripOnMachinesAndBootstrap(t *testing.T) {
	t.Parallel()
	_, _, ts, token := setupSubsessionHub(t)
	check := func(path string, online bool) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			resp, raw := doJSONReq(t, http.MethodGet, ts.URL+path, nil, nil)
			var view struct{ Machines []protocol.MachineView }
			if resp.StatusCode != 200 || json.Unmarshal(raw, &view) != nil {
				t.Fatalf("invalid %s: %s", path, raw)
			}
			for _, m := range view.Machines {
				if m.MachineID == "hub-node" && (m.LatencyMs > 0) == online {
					return
				}
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("latency on %s did not reflect online=%v", path, online)
	}
	check("/api/machines", false)
	conn := dialTestRunnerWS(t, t.Context(), "ws"+strings.TrimPrefix(ts.URL, "http")+"/ws/runner", "hub-node", "rtt-test", token)
	defer conn.CloseNow()
	check("/api/machines", true)
	check("/api/bootstrap", true)
	_ = conn.CloseNow()
	check("/api/bootstrap", false)
}
