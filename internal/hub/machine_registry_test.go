package hub_test

import (
	"bytes"
	"context"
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

	"github.com/Hebi8/hebi8-Orbit/internal/hub"
	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

func TestHub_NetworkSettingsPatchAtomicWithConcurrentMachineDelete(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tmp := t.TempDir()
	cfgDir := filepath.Join(tmp, "config")
	dataDir := filepath.Join(tmp, "data")
	_ = os.MkdirAll(cfgDir, 0o755)
	_ = os.MkdirAll(dataDir, 0o755)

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
	if err := os.WriteFile(filepath.Join(cfgDir, "machines.yaml"), []byte(machinesYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	st, err := store.Open(ctx, filepath.Join(dataDir, "hub.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	cfg := protocol.HubConfig{
		SchemaVersion: 1,
		ListenAddr:    "127.0.0.1:0",
		DataDir:       dataDir,
		ConfigDir:     cfgDir,
		DevOpen:       true,
	}
	srv, err := hub.NewServer(ctx, hub.ServerOptions{
		HubConfig:   cfg,
		Store:       st,
		RyugiRunner: &fakeRyugiRunner{},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Shutdown()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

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
	tmp := t.TempDir()
	cfgDir := filepath.Join(tmp, "config")
	dataDir := filepath.Join(tmp, "data")
	_ = os.MkdirAll(cfgDir, 0o755)
	_ = os.MkdirAll(dataDir, 0o755)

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
	machPath := filepath.Join(cfgDir, "machines.yaml")
	if err := os.WriteFile(machPath, []byte(machinesYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	st, err := store.Open(ctx, filepath.Join(dataDir, "hub.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	cfg := protocol.HubConfig{
		SchemaVersion: 1,
		ListenAddr:    "127.0.0.1:0",
		DataDir:       dataDir,
		ConfigDir:     cfgDir,
		DevOpen:       true,
	}
	srv, err := hub.NewServer(ctx, hub.ServerOptions{
		HubConfig:   cfg,
		Store:       st,
		RyugiRunner: &fakeRyugiRunner{},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Shutdown()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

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
	tmp := t.TempDir()
	cfgDir := filepath.Join(tmp, "config")
	dataDir := filepath.Join(tmp, "data")
	_ = os.MkdirAll(cfgDir, 0o755)
	_ = os.MkdirAll(dataDir, 0o755)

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
	machPath := filepath.Join(cfgDir, "machines.yaml")
	if err := os.WriteFile(machPath, []byte(machinesYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	st, err := store.Open(ctx, filepath.Join(dataDir, "hub.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	cfg := protocol.HubConfig{
		SchemaVersion: 1,
		ListenAddr:    "127.0.0.1:0",
		DataDir:       dataDir,
		ConfigDir:     cfgDir,
		DevOpen:       true,
	}
	srv, err := hub.NewServer(ctx, hub.ServerOptions{
		HubConfig:   cfg,
		Store:       st,
		RyugiRunner: &fakeRyugiRunner{},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Shutdown()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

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
