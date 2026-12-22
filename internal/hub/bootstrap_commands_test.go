package hub_test

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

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
