package runner_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/runner"
	"github.com/Hebi8/hebi8-Orbit/internal/testutil"
)

func TestRunner_ProbeQuotasRPCDoesNotSendDuplicateQuotasReport(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Fake Claude OAuth server returning deterministic quota.
	claudeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"five_hour":{"utilization":20,"resets_at":"2099-01-01T00:00:00Z"}}`))
	}))
	defer claudeSrv.Close()

	var quotaReportCount atomic.Int32
	initialReportCh := make(chan struct{}, 1)
	rpcDone := make(chan protocol.RunnerRPCResultFrame, 1)

	hubWS := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		// Read runner.hello
		_, _, err = conn.Read(ctx)
		if err != nil {
			return
		}
		// Send hub.welcome
		welcome, _ := json.Marshal(protocol.HubWelcomeFrame{
			Type:                protocol.RunnerMsgHubWelcome,
			ServerTime:          time.Now().UnixMilli(),
			HeartbeatIntervalMs: 30000,
			LeaseTtlMs:          45000,
		})
		_ = conn.Write(ctx, websocket.MessageText, welcome)

		// Wait for the initial connect-time quotas_report to finish, reset counter, then trigger probe_quotas RPC.
		go func() {
			select {
			case <-initialReportCh:
			case <-time.After(3 * time.Second):
			}
			quotaReportCount.Store(0)
			rpcFrame, _ := json.Marshal(protocol.RunnerRPCFrame{
				Type:      protocol.RunnerMsgRPC,
				RequestID: "rpc_q_1",
				Op:        "probe_quotas",
				Args:      map[string]any{"force": true},
			})
			_ = conn.Write(ctx, websocket.MessageText, rpcFrame)
		}()

		for {
			_, data, err := conn.Read(ctx)
			if err != nil {
				return
			}
			var env struct {
				Type protocol.RunnerWSMessageType `json:"type"`
			}
			if json.Unmarshal(data, &env) != nil {
				continue
			}
			switch env.Type {
			case protocol.RunnerMsgQuotasReport:
				quotaReportCount.Add(1)
				select {
				case initialReportCh <- struct{}{}:
				default:
				}
			case protocol.RunnerMsgRPCResult:
				var res protocol.RunnerRPCResultFrame
				if json.Unmarshal(data, &res) == nil && res.RequestID == "rpc_q_1" {
					rpcDone <- res
				}
			}
		}
	}))
	defer hubWS.Close()

	// Use fast non-existent binary path so local host agy/codex binaries are never invoked.
	missingBin := filepath.Join(t.TempDir(), "nonexistent-cli")
	qc := runner.NewQuotaCollector(runner.QuotaCollectorConfig{
		ResolveMainCLI: func(protocol.Adapter) string { return missingBin },
		ClaudeTokenFn:  func(context.Context) string { return "tok_test" },
		ClaudeUsageURL: claudeSrv.URL,
	})
	drv := NewFakeAcpDriver()
	r, err := runner.New(ctx, runner.Config{
		MachineID:      "hub-node",
		HubWSURL:       "ws" + strings.TrimPrefix(hubWS.URL, "http"),
		DataDir:        testutil.TempDir(t),
		Driver:         drv,
		QuotaCollector: qc,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close(context.Background()) }()

	select {
	case res := <-rpcDone:
		if !res.OK {
			t.Fatalf("probe_quotas RPC failed: %+v", res)
		}
		if _, ok := res.Data["agentQuotas"]; !ok {
			t.Fatalf("expected agentQuotas in RPC response, got %+v", res.Data)
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for probe_quotas RPC response")
	}

	// Give any stray goroutine time to send a duplicate runner.quotas_report if buggy.
	time.Sleep(150 * time.Millisecond)
	if n := quotaReportCount.Load(); n != 0 {
		t.Fatalf("probe_quotas RPC must NOT emit a duplicate runner.quotas_report frame, got %d", n)
	}
}
