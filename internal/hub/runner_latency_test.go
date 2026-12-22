package hub_test

import (
	"encoding/json"
	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"net/http"
	"strings"
	"testing"
	"time"
)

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
