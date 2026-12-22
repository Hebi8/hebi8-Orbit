package hub_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Hebi8/hebi8-Orbit/internal/hub"
	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

func TestHub_DeleteYAMLAndSSHMachinesTombstoneAndOfflinePatch(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tmp := t.TempDir()
	cfgDir := filepath.Join(tmp, "config")
	dataDir := filepath.Join(tmp, "data")
	_ = os.MkdirAll(cfgDir, 0o755)

	runnerToken := "runner-secret-del"
	sum := sha256.Sum256([]byte(runnerToken))
	tokenHash := "sha256:" + hex.EncodeToString(sum[:])

	machinesYAML := `schemaVersion: 1
machines:
  hub-node:
    displayName: "hub-node"
    transport: local_ws
    tokenHash: "` + tokenHash + `"
    capabilities: [primary-dev]
  aux-node:
    displayName: "aux-node"
    transport: remote_ws
    sshAlias: "aux-old"
    capabilities: [primary-dev]
  deploy-vps:
    displayName: "deploy-vps"
    transport: ssh_outbound
    sshAlias: "vps-old"
    capabilities: [deploy-node]
`
	machPath := filepath.Join(cfgDir, "machines.yaml")
	if err := os.WriteFile(machPath, []byte(machinesYAML), 0o644); err != nil {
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
		HubConfig:   cfg,
		Store:       st,
		RyugiRunner: &fakeRyugiRunner{},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Shutdown)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	// Set explicit dutyPriority containing aux-node.
	rDuty, bDuty := doJSONReq(t, http.MethodPatch, ts.URL+"/api/network/settings", protocol.UpdateNetworkSettingsRequest{
		DutyPriority: []string{"hub-node", "aux-node"},
	}, nil)
	if rDuty.StatusCode != http.StatusOK {
		t.Fatalf("update dutyPriority status=%d body=%s", rDuty.StatusCode, bDuty)
	}

	// 1. Deleting local_ws hub-node MUST be rejected with 409 ERR_CANNOT_DELETE_LOCAL.
	rLocal, bLocal := doJSONReq(t, http.MethodDelete, ts.URL+"/api/machines/hub-node", nil, nil)
	if rLocal.StatusCode != http.StatusConflict || !strings.Contains(string(bLocal), "ERR_CANNOT_DELETE_LOCAL") {
		t.Fatalf("expected 409 ERR_CANNOT_DELETE_LOCAL for hub-node, got %d %s", rLocal.StatusCode, bLocal)
	}

	// 2. PATCH offline remote_ws (aux-node) and ssh_outbound (deploy-vps) MUST succeed without ERR_MACHINE_OFFLINE.
	auxAlias := "Aux Offline Box"
	auxRole := protocol.MachineRoleWorker
	auxSSH := "aux-new"
	rPatchAux, bPatchAux := doJSONReq(t, http.MethodPatch, ts.URL+"/api/machines/aux-node", protocol.UpdateMachineRequest{
		DisplayAlias: &auxAlias,
		Role:         &auxRole,
		AllowedRoots: []string{"/home/orbit/work"},
		SSHAlias:     &auxSSH,
	}, nil)
	if rPatchAux.StatusCode != http.StatusOK {
		t.Fatalf("PATCH offline aux-node failed: %d %s", rPatchAux.StatusCode, bPatchAux)
	}
	var lm protocol.ListMachinesResponse
	_ = json.Unmarshal(bPatchAux, &lm)
	foundAux := false
	for _, m := range lm.Machines {
		if m.MachineID == "aux-node" {
			foundAux = true
			if m.DisplayAlias != auxAlias || m.Role != auxRole || m.SSHAlias != auxSSH || !slices.Contains(m.AllowedRoots, "/home/orbit/work") {
				t.Fatalf("offline PATCH did not persist on aux-node: %+v", m)
			}
		}
	}
	if !foundAux {
		t.Fatal("aux-node missing after PATCH")
	}

	vpsAlias := "Deploy VPS Renamed"
	vpsSSH := "deploy-prod"
	rPatchVPS, bPatchVPS := doJSONReq(t, http.MethodPatch, ts.URL+"/api/machines/deploy-vps", protocol.UpdateMachineRequest{
		DisplayAlias: &vpsAlias,
		SSHAlias:     &vpsSSH,
	}, nil)
	if rPatchVPS.StatusCode != http.StatusOK {
		t.Fatalf("PATCH ssh_outbound deploy-vps failed: %d %s", rPatchVPS.StatusCode, bPatchVPS)
	}
	_ = json.Unmarshal(bPatchVPS, &lm)
	for _, m := range lm.Machines {
		if m.MachineID == "deploy-vps" && (m.DisplayAlias != vpsAlias || m.SSHAlias != vpsSSH) {
			t.Fatalf("ssh_outbound PATCH did not persist on deploy-vps: %+v", m)
		}
	}

	// 3. DELETE YAML ssh_outbound (deploy-vps) and offline YAML remote_ws (aux-node) MUST both succeed!
	for _, id := range []string{"deploy-vps", "aux-node"} {
		rDel, bDel := doJSONReq(t, http.MethodDelete, ts.URL+"/api/machines/"+id, nil, nil)
		if rDel.StatusCode != http.StatusOK {
			t.Fatalf("DELETE /api/machines/%s failed: %d %s", id, rDel.StatusCode, bDel)
		}
	}

	// Verify both are gone from /api/machines and aux-node was pruned from dutyPriority.
	_, bList := doJSONReq(t, http.MethodGet, ts.URL+"/api/machines", nil, nil)
	_ = json.Unmarshal(bList, &lm)
	for _, m := range lm.Machines {
		if m.MachineID == "aux-node" || m.MachineID == "deploy-vps" {
			t.Fatalf("deleted YAML machine %s still visible in /api/machines", m.MachineID)
		}
	}
	_, bNet := doJSONReq(t, http.MethodGet, ts.URL+"/api/network/settings", nil, nil)
	var netView protocol.NetworkSettingsView
	_ = json.Unmarshal(bNet, &netView)
	if slices.Contains(netView.DutyPriority, "aux-node") {
		t.Fatalf("deleted machine aux-node still in dutyPriority: %+v", netView.DutyPriority)
	}

	// 4. Re-write original machines.yaml (simulating read-only YAML or external sync),
	//    run ReloadConfig AND restart a brand-new Hub server -> tombstone MUST prevent resurrection!
	if err := os.WriteFile(machPath, []byte(machinesYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := srv.ReloadConfig(ctx); err != nil {
		t.Fatalf("ReloadConfig after tombstone failed: %v", err)
	}
	_, bAfterReload := doJSONReq(t, http.MethodGet, ts.URL+"/api/machines", nil, nil)
	_ = json.Unmarshal(bAfterReload, &lm)
	for _, m := range lm.Machines {
		if m.MachineID == "aux-node" || m.MachineID == "deploy-vps" {
			t.Fatalf("ReloadConfig resurrected deleted YAML machine %s!", m.MachineID)
		}
	}

	// Simulate Hub restart against the exact same SQLite + restored machines.yaml.
	srv2, err := hub.NewServer(ctx, hub.ServerOptions{
		HubConfig:   cfg,
		Store:       st,
		RyugiRunner: &fakeRyugiRunner{},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv2.Shutdown)
	ts2 := httptest.NewServer(srv2.Handler())
	t.Cleanup(ts2.Close)

	_, bRestart := doJSONReq(t, http.MethodGet, ts2.URL+"/api/bootstrap", nil, nil)
	var boot2 protocol.BootstrapResponse
	_ = json.Unmarshal(bRestart, &boot2)
	for _, m := range boot2.Machines {
		if m.MachineID == "aux-node" || m.MachineID == "deploy-vps" {
			t.Fatalf("Hub restart resurrected deleted YAML machine %s!", m.MachineID)
		}
	}

	// 5. Re-pairing a machine with ProposedID="aux-node" MUST clear the tombstone and allocate "aux-node".
	rPair, bPair := doJSONReq(t, http.MethodPost, ts2.URL+"/api/pairing/codes", protocol.CreatePairingCodeRequest{
		Scope: protocol.PairingScopeRunner,
	}, nil)
	if rPair.StatusCode != http.StatusCreated {
		t.Fatalf("create pairing code status=%d body=%s", rPair.StatusCode, bPair)
	}
	var pCode protocol.CreatePairingCodeResponse
	_ = json.Unmarshal(bPair, &pCode)

	rClaim, bClaim := doJSONReq(t, http.MethodPost, ts2.URL+"/api/pairing/claim", protocol.ClaimPairingRequest{
		Code:       pCode.Code,
		WantRunner: true,
		Machine:    &protocol.ClaimMachineInfo{ProposedID: "aux-node", DisplayName: "Aux Re-Paired"},
	}, nil)
	if rClaim.StatusCode != http.StatusOK {
		t.Fatalf("claim pairing code status=%d body=%s", rClaim.StatusCode, bClaim)
	}
	var claimed protocol.ClaimPairingResponse
	_ = json.Unmarshal(bClaim, &claimed)
	if claimed.MachineID != "aux-node" {
		t.Fatalf("expected re-paired machine to reclaim ID aux-node, got %q", claimed.MachineID)
	}

	_, bFinal := doJSONReq(t, http.MethodGet, ts2.URL+"/api/machines", nil, nil)
	_ = json.Unmarshal(bFinal, &lm)
	foundRepaired := false
	for _, m := range lm.Machines {
		if m.MachineID == "aux-node" {
			foundRepaired = true
		}
	}
	if !foundRepaired {
		t.Fatalf("re-paired aux-node missing from /api/machines: %+v", lm.Machines)
	}
}
