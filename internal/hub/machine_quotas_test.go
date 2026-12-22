package hub_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

func TestHub_MachineQuotasReportBootstrapAndRefreshAPI(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, _, ts, runnerToken := setupSubsessionHub(t)

	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws/runner"
	hdr := http.Header{}
	hdr.Set("X-Orbit-Machine-Id", "hub-node")
	hdr.Set("Authorization", "Bearer "+runnerToken)
	conn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{HTTPHeader: hdr})
	if err != nil {
		t.Fatalf("dial runner ws: %v", err)
	}
	defer conn.CloseNow()

	baseTs := time.Now().UnixMilli()
	initialQuotas := []protocol.AgentQuotaSnapshot{
		{
			Adapter:   protocol.AdapterAgy,
			Available: true,
			FetchedAt: baseTs,
			Windows: []protocol.QuotaWindow{
				{Window: "5h", Group: "Gemini Models", UsedPercent: 25, RemainingPercent: 75},
			},
		},
	}
	refreshedQuotas := []protocol.AgentQuotaSnapshot{
		{
			Adapter:   protocol.AdapterAgy,
			Available: true,
			FetchedAt: baseTs + 1000,
			Windows: []protocol.QuotaWindow{
				{Window: "5h", Group: "Gemini Models", UsedPercent: 40, RemainingPercent: 60},
			},
		},
		{
			Adapter:   protocol.AdapterClaude,
			Available: true,
			FetchedAt: baseTs + 1000,
			Windows: []protocol.QuotaWindow{
				{Window: "5h", UsedPercent: 15, RemainingPercent: 85},
				{Window: "7d", UsedPercent: 10, RemainingPercent: 90},
			},
		},
	}

	sendRunnerJSON(t, ctx, conn, protocol.RunnerHelloFrame{
		Type:             protocol.RunnerMsgHello,
		ProtocolVersion:  1,
		MachineID:        "hub-node",
		RunnerInstanceID: "run_quota_1",
		RunnerVersion:    "0.3.2-test",
		Capabilities:     []string{protocol.RunnerCapAgentsV1, protocol.RunnerCapQuotasV1},
		Adapters:         []protocol.Adapter{protocol.AdapterAgy, protocol.AdapterClaude},
		AgentQuotas:      initialQuotas,
	})
	// Read hub.welcome
	rctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	if _, _, err := conn.Read(rctx); err != nil {
		cancel()
		t.Fatalf("read hub.welcome: %v", err)
	}
	cancel()

	var lastRPCArgs map[string]any
	var rpcMu sync.Mutex
	// Respond to probe_quotas RPC on the runner WS.
	go func() {
		for {
			_, data, err := conn.Read(ctx)
			if err != nil {
				return
			}
			var h protocol.RunnerFrameHeader
			if json.Unmarshal(data, &h) == nil && h.Type == protocol.RunnerMsgRPC {
				var rpc protocol.RunnerRPCFrame
				if json.Unmarshal(data, &rpc) == nil && rpc.Op == "probe_quotas" {
					rpcMu.Lock()
					lastRPCArgs = rpc.Args
					rpcMu.Unlock()
					replyQuotas := refreshedQuotas
					if adp, _ := rpc.Args["adapter"].(string); adp == string(protocol.AdapterCodex) {
						replyQuotas = []protocol.AgentQuotaSnapshot{
							{
								Adapter:   protocol.AdapterCodex,
								Available: true,
								FetchedAt: baseTs + 2000,
								Windows:   []protocol.QuotaWindow{{Window: "5h", UsedPercent: 55, RemainingPercent: 45}},
							},
						}
					}
					out, _ := json.Marshal(protocol.RunnerRPCResultFrame{
						Type:      protocol.RunnerMsgRPCResult,
						RequestID: rpc.RequestID,
						OK:        true,
						Data:      map[string]any{"agentQuotas": replyQuotas},
					})
					_ = conn.Write(ctx, websocket.MessageText, out)
				}
			}
		}
	}()

	// 1. Bootstrap returns initial hello quotas on both machine.agentQuotas and agents[agy].quota.
	resp, raw := doJSONReq(t, http.MethodGet, ts.URL+"/api/bootstrap", nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("bootstrap status=%d body=%s", resp.StatusCode, raw)
	}
	var boot protocol.BootstrapResponse
	_ = json.Unmarshal(raw, &boot)
	var hubM *protocol.MachineView
	for i := range boot.Machines {
		if boot.Machines[i].MachineID == "hub-node" {
			hubM = &boot.Machines[i]
			break
		}
	}
	if hubM == nil || len(hubM.AgentQuotas) != 1 || hubM.AgentQuotas[0].Windows[0].UsedPercent != 25 {
		t.Fatalf("expected initial agy quota (25%%) in bootstrap, got %+v", hubM)
	}
	foundAgentQuota := false
	for _, ag := range hubM.Agents {
		if ag.Adapter == protocol.AdapterAgy && ag.Quota != nil && len(ag.Quota.Windows) == 1 && ag.Quota.Windows[0].UsedPercent == 25 {
			foundAgentQuota = true
		}
	}
	if !foundAgentQuota {
		t.Fatalf("expected quota attached onto agents[agy].quota, got %+v", hubM.Agents)
	}

	// 2. Async runner.quotas_report updates persisted quotas.
	sendRunnerJSON(t, ctx, conn, protocol.RunnerQuotasReportFrame{
		Type:      protocol.RunnerMsgQuotasReport,
		MachineID: "hub-node",
		Quotas: []protocol.AgentQuotaSnapshot{
			{
				Adapter:   protocol.AdapterAgy,
				Available: true,
				FetchedAt: baseTs + 500,
				Windows:   []protocol.QuotaWindow{{Window: "5h", UsedPercent: 33, RemainingPercent: 67}},
			},
		},
	})
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		_, b := doJSONReq(t, http.MethodGet, ts.URL+"/api/machines", nil, nil)
		var lm protocol.ListMachinesResponse
		_ = json.Unmarshal(b, &lm)
		for _, m := range lm.Machines {
			if m.MachineID == "hub-node" && len(m.AgentQuotas) == 1 && m.AgentQuotas[0].Windows[0].UsedPercent == 33 {
				goto testRefresh
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatal("timed out waiting for runner.quotas_report persistence")

testRefresh:
	// 3. POST /api/machines/hub-node/quotas/refresh invokes probe_quotas RPC and persists updated quotas.
	rRef, bRef := doJSONReq(t, http.MethodPost, ts.URL+"/api/machines/hub-node/quotas/refresh", map[string]any{}, nil)
	if rRef.StatusCode != http.StatusOK {
		t.Fatalf("quotas refresh status=%d body=%s", rRef.StatusCode, bRef)
	}
	var qResp protocol.MachineQuotasResponse
	_ = json.Unmarshal(bRef, &qResp)
	if qResp.MachineID != "hub-node" || len(qResp.AgentQuotas) != 2 || qResp.AgentQuotas[0].Windows[0].UsedPercent != 40 {
		t.Fatalf("unexpected quotas refresh response: %+v", qResp)
	}

	// 4. Adapter-scoped refresh forwards adapter/force and merges partial response without wiping sibling agy quota.
	rScoped, bScoped := doJSONReq(t, http.MethodPost, ts.URL+"/api/machines/hub-node/quotas/refresh", map[string]any{
		"adapter": "codex",
		"force":   false,
	}, nil)
	if rScoped.StatusCode != http.StatusOK {
		t.Fatalf("scoped quotas refresh status=%d body=%s", rScoped.StatusCode, bScoped)
	}
	rpcMu.Lock()
	gotAdapter, _ := lastRPCArgs["adapter"].(string)
	gotForce, hasForce := lastRPCArgs["force"].(bool)
	rpcMu.Unlock()
	if gotAdapter != "codex" || !hasForce || gotForce {
		t.Fatalf("expected scoped RPC args adapter=codex force=false, got %+v", lastRPCArgs)
	}
	var qScoped protocol.MachineQuotasResponse
	_ = json.Unmarshal(bScoped, &qScoped)
	if len(qScoped.AgentQuotas) != 3 {
		t.Fatalf("expected merged 3 adapter quotas (agy + claude preserved + codex updated), got %+v", qScoped.AgentQuotas)
	}
	var agyUsed, claudeUsed, codexUsed float64
	for _, snap := range qScoped.AgentQuotas {
		if snap.Adapter == protocol.AdapterAgy && len(snap.Windows) > 0 {
			agyUsed = snap.Windows[0].UsedPercent
		}
		if snap.Adapter == protocol.AdapterClaude && len(snap.Windows) > 0 {
			claudeUsed = snap.Windows[0].UsedPercent
		}
		if snap.Adapter == protocol.AdapterCodex && len(snap.Windows) > 0 {
			codexUsed = snap.Windows[0].UsedPercent
		}
	}
	if agyUsed != 40 || claudeUsed != 15 || codexUsed != 55 {
		t.Fatalf("expected agy=40%% claude=15%% preserved and codex=55%% updated, got agy=%v claude=%v codex=%v", agyUsed, claudeUsed, codexUsed)
	}

	// 5. Out-of-order stale FetchedAt snapshot must NOT roll back a newer reading.
	sendRunnerJSON(t, ctx, conn, protocol.RunnerQuotasReportFrame{
		Type:      protocol.RunnerMsgQuotasReport,
		MachineID: "hub-node",
		Quotas: []protocol.AgentQuotaSnapshot{
			{
				Adapter:   protocol.AdapterAgy,
				Available: true,
				FetchedAt: 100, // older than existing FetchedAt
				Windows:   []protocol.QuotaWindow{{Window: "5h", UsedPercent: 99, RemainingPercent: 1}},
			},
			{
				Adapter:   protocol.AdapterCodex,
				Available: true,
				FetchedAt: baseTs + 5000,
				Windows:   []protocol.QuotaWindow{{Window: "5h", UsedPercent: 60, RemainingPercent: 40}},
			},
		},
	})
	deadlineStale := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadlineStale) {
		_, b := doJSONReq(t, http.MethodGet, ts.URL+"/api/machines", nil, nil)
		var lm protocol.ListMachinesResponse
		_ = json.Unmarshal(b, &lm)
		for _, m := range lm.Machines {
			if m.MachineID != "hub-node" {
				continue
			}
			var curAgy, curCodex float64
			for _, q := range m.AgentQuotas {
				if q.Adapter == protocol.AdapterAgy && len(q.Windows) > 0 {
					curAgy = q.Windows[0].UsedPercent
				}
				if q.Adapter == protocol.AdapterCodex && len(q.Windows) > 0 {
					curCodex = q.Windows[0].UsedPercent
				}
			}
			if curCodex == 60 {
				if curAgy != 40 {
					t.Fatalf("stale agy snapshot rolled back newer reading: expected 40%%, got %v%%", curAgy)
				}
				return
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatal("timed out waiting for monotonic quota merge check")
}
