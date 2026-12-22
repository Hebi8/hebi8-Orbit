package hub

import (
	"encoding/json"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

func TestHubHostIdentityAndRename(t *testing.T) {
	t.Parallel()
	s := newTransportHub(t)
	if resp := transportRequest(s, "GET", "/api/network/discover", ""); resp.Code != 503 {
		t.Fatal("pure host without a Runner must not run discovery locally")
	}
	const id = "pure-hub-node"
	if err := protocol.SaveRunnerLocalConfig(filepath.Join(s.sourceRunnerDir, "runner.yaml"), protocol.RunnerLocalConfig{MachineID: id}); err != nil {
		t.Fatal(err)
	}
	for _, alias := range []string{"Relay", ""} {
		var net protocol.NetworkSettingsView
		raw := decodedResponse(t, transportRequest(s, "PATCH", "/api/network/settings", `{"hubDisplayAlias":"  `+alias+`  "}`))
		if err := json.Unmarshal(raw, &net); err != nil {
			t.Fatal(err)
		}
		saved, err := s.store.GetDynamicNetworkSettings(t.Context())
		if err != nil || saved.HubDisplayAlias != alias {
			t.Fatalf("unexpected saved alias %q: %v", saved.HubDisplayAlias, err)
		}
		var boot protocol.BootstrapResponse
		if err := json.Unmarshal(decodedResponse(t, transportRequest(s, "GET", "/api/bootstrap", "")), &boot); err != nil {
			t.Fatal(err)
		}
		h := boot.Setup.HubHost
		if h == nil || net.HubHost == nil || *net.HubHost != *h || h.MachineID != id || h.Mode != protocol.HubHostModePureHub ||
			h.DisplayAlias != alias || h.DisplayName == "" || h.OS != runtime.GOOS || h.Arch != runtime.GOARCH ||
			h.HubVersion != "v0.3.6" || h.HubOrigin != s.effectiveHubOrigin() || len(boot.Machines) != 0 {
			t.Fatalf("network and bootstrap host mismatch: %+v %+v", net.HubHost, h)
		}
		var fleet protocol.FleetUpdateStatusResponse
		if err := json.Unmarshal(decodedResponse(t, transportRequest(s, "GET", "/api/v1/updates/status", "")), &fleet); err != nil {
			t.Fatal(err)
		}
		wantName := alias
		if wantName == "" {
			wantName = h.DisplayName
		}
		if len(fleet.Nodes) != 1 || !fleet.Nodes[0].IsPrimaryHub || fleet.Nodes[0].MachineID != id ||
			fleet.Nodes[0].DisplayName != wantName || fleet.Nodes[0].CanSelfUpdate != h.CanSelfUpdate {
			t.Fatalf("unexpected fleet identity: %+v", fleet.Nodes)
		}
	}
	decodedResponse(t, transportRequest(s, "PATCH", "/api/network/settings", `{"hubDisplayAlias":"Local fallback"}`))
	machines := []protocol.MachineView{
		{MachineID: "aux-node", TransportMode: protocol.TransportRemoteWS, Status: protocol.MachineOnline},
		{MachineID: "mac-node", DisplayName: "Desktop", Hostname: "mac-node", TransportMode: protocol.TransportLocalWS, Status: protocol.MachineOffline},
	}
	if host := s.buildHubHostView(machines); host.Mode != protocol.HubHostModeHubRunner || host.MachineID != "mac-node" ||
		host.DisplayAlias != "" || host.DisplayName != "Desktop" || host.Hostname != "mac-node" {
		t.Fatalf("local Runner takes precedence over runner.yaml: %+v", host)
	}
	machines[1].DisplayAlias = "Studio"
	if got := s.buildHubHostView(machines).DisplayAlias; got != "Studio" {
		t.Fatalf("expected local machine alias, got %q", got)
	}
	machines[1].DisplayAlias = ""
	if got := s.buildHubHostView(machines).DisplayAlias; got != "" {
		t.Fatalf("cleared machine alias resurrected %q", got)
	}
}

func TestPureHubAndRunnerHaveIndependentUpdateStates(t *testing.T) {
	t.Parallel()
	s := newTransportHub(t)
	const id = "aux-node"
	if err := protocol.SaveRunnerLocalConfig(filepath.Join(s.sourceRunnerDir, "runner.yaml"), protocol.RunnerLocalConfig{MachineID: id}); err != nil {
		t.Fatal(err)
	}
	machines := protocol.MachinesConfig{SchemaVersion: 1, Machines: map[string]protocol.MachineConfig{
		id: {Transport: protocol.TransportRemoteWS}, id + "-hub": {Transport: protocol.TransportRemoteWS},
	}}
	if err := s.store.SyncRegistry(t.Context(), s.hubCfg.DataDir, protocol.ProjectsConfig{}, machines); err != nil {
		t.Fatal(err)
	}
	s.setUpdateNode(id, protocol.UpdateFailed, "runner failure", "v0.4.0")
	states := map[string]protocol.NodeUpdateState{}
	for _, node := range s.updateStatus(t.Context()).Nodes {
		states[node.MachineID] = node.State
	}
	if len(states) != 3 || states[id] != protocol.UpdateFailed || states[id+"-hub-hub"] == protocol.UpdateFailed {
		t.Fatalf("Hub and Runner update states are not independent: %v", states)
	}
}
