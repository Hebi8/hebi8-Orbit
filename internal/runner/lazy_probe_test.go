package runner

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

func countLinesInFile(path string) int {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	s := strings.TrimSpace(string(b))
	if s == "" {
		return 0
	}
	return len(strings.Split(s, "\n"))
}

func TestAgentManager_FingerprintLazyProbeAcross10mAndForceClear(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell fixture")
	}
	tmp := t.TempDir()
	binDir := filepath.Join(tmp, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+"/usr/bin"+string(os.PathListSeparator)+"/bin")
	t.Setenv("SHELL", "/nonexistent-shell")

	agyCountFile := filepath.Join(tmp, "agy-spawns.log")
	claudeCountFile := filepath.Join(tmp, "claude-spawns.log")
	agyBin := filepath.Join(binDir, "agy")
	claudeBridgeBin := filepath.Join(binDir, "claude-agent-acp")

	writeAgyScript := func(version string) {
		t.Helper()
		script := fmt.Sprintf(`#!/bin/sh
echo x >> %q
while IFS= read -r line; do
  id=$(printf '%%s' "$line" | sed -n 's/.*"id":\([0-9]*\).*/\1/p')
  case "$line" in
    *'"initialize"'*)
      printf '{"jsonrpc":"2.0","id":%%s,"result":{"protocolVersion":1,"agentCapabilities":{},"agentInfo":{"name":"agy","version":%q}}}\n' "$id"
      ;;
    *'"session/new"'*)
      printf '{"jsonrpc":"2.0","id":%%s,"result":{"sessionId":"s1","models":{"currentModelId":"gemini-4-carbon","availableModels":[{"modelId":"gemini-4-carbon","name":"Carbon"}]}}}\n' "$id"
      ;;
  esac
done
`, agyCountFile, version)
		if err := os.WriteFile(agyBin, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	claudeNeedsLoginScript := fmt.Sprintf(`#!/bin/sh
echo x >> %q
while IFS= read -r line; do
  id=$(printf '%%s' "$line" | sed -n 's/.*"id":\([0-9]*\).*/\1/p')
  case "$line" in
    *'"initialize"'*)
      printf '{"jsonrpc":"2.0","id":%%s,"result":{"protocolVersion":1,"agentCapabilities":{},"agentInfo":{"name":"claude-acp","version":"0.9.0"}}}\n' "$id"
      ;;
    *'"session/new"'*)
      printf '{"jsonrpc":"2.0","id":%%s,"error":{"code":-32000,"message":"authentication required"}}\n' "$id"
      ;;
  esac
done
`, claudeCountFile)
	if err := os.WriteFile(claudeBridgeBin, []byte(claudeNeedsLoginScript), 0o755); err != nil {
		t.Fatal(err)
	}
	writeAgyScript("1.5.26")

	var clockMu sync.Mutex
	curNow := time.Date(2026, 12, 8, 5, 0, 0, 0, time.UTC)
	am := NewAgentManager(AgentManagerConfig{
		DataDir: filepath.Join(tmp, "data"),
		FlagBins: map[protocol.Adapter]string{
			protocol.AdapterAgy:    agyBin,
			protocol.AdapterClaude: claudeBridgeBin,
		},
		NowFn: func() time.Time {
			clockMu.Lock()
			defer clockMu.Unlock()
			return curNow
		},
	})

	disabled := false
	am.ApplyHubConfig(protocol.RunnerConfigPayload{
		ConfigRev: 1,
		Agents: map[string]protocol.RunnerAgentConfig{
			string(protocol.AdapterCodex): {Enabled: &disabled},
		},
	})

	ctx := context.Background()
	probes1, _, fresh := am.ProbeAllWithRev(ctx)
	if !fresh {
		t.Fatal("expected initial ProbeAllWithRev to be fresh")
	}
	if got := countLinesInFile(agyCountFile); got != 1 {
		t.Fatalf("expected 1 initial agy probe spawn, got %d", got)
	}
	if got := countLinesInFile(claudeCountFile); got != 1 {
		t.Fatalf("expected 1 initial claude probe spawn, got %d", got)
	}

	// Advance clock by 30 minutes (3x the 10-minute background ticker) without changing binaries on disk.
	clockMu.Lock()
	curNow = curNow.Add(30 * time.Minute)
	clockMu.Unlock()

	probes2, _, fresh := am.ProbeAllWithRev(ctx)
	if !fresh {
		t.Fatal("expected second ProbeAllWithRev to succeed")
	}
	if got := countLinesInFile(agyCountFile); got != 1 {
		t.Fatalf("expected 0 extra agy spawns when binary fingerprint unchanged across 30m, got total=%d", got)
	}
	if got := countLinesInFile(claudeCountFile); got != 1 {
		t.Fatalf("expected 0 extra claude (needs_login) spawns when binary fingerprint unchanged across 30m, got total=%d", got)
	}
	if !probesSemanticallyEqual(probes1, probes2) {
		t.Fatalf("expected cached probes to be semantically equal: %+v vs %+v", probes1, probes2)
	}

	// Simulate in-place upgrade of agy binary (size & mtime change) -> fingerprint changes -> only agy re-spawns.
	writeAgyScript("1.5.27-upgraded")
	future := time.Now().Add(5 * time.Second)
	_ = os.Chtimes(agyBin, future, future)

	probes3, _, _ := am.ProbeAllWithRev(ctx)
	if got := countLinesInFile(agyCountFile); got != 2 {
		t.Fatalf("expected agy to re-probe once after binary fingerprint changed, got total=%d", got)
	}
	if got := countLinesInFile(claudeCountFile); got != 1 {
		t.Fatalf("expected unchanged claude binary to remain cached, got total=%d", got)
	}
	var agyVer string
	for _, p := range probes3 {
		if p.Adapter == protocol.AdapterAgy {
			agyVer = p.BridgeVersion
		}
	}
	if agyVer != "1.5.27-upgraded" {
		t.Fatalf("expected upgraded bridgeVersion 1.5.27-upgraded, got %q", agyVer)
	}

	// Explicit ClearAllCapCache (used by manual probe_agents RPC) forces live subprocess re-probe for all adapters.
	am.ClearAllCapCache()
	_, _, _ = am.ProbeAllWithRev(ctx)
	if got := countLinesInFile(agyCountFile); got != 3 {
		t.Fatalf("expected manual ClearAllCapCache to force agy live probe, got total=%d", got)
	}
	if got := countLinesInFile(claudeCountFile); got != 2 {
		t.Fatalf("expected manual ClearAllCapCache to force claude live probe, got total=%d", got)
	}
}

func TestRunner_ScopedQuotaRPCAndPostTurnRefresh(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell fixture")
	}
	tmp := t.TempDir()
	agyRuns := filepath.Join(tmp, "agy-quota.log")
	codexRuns := filepath.Join(tmp, "codex-quota.log")
	fakeAgy := filepath.Join(tmp, "agy")
	fakeCodex := filepath.Join(tmp, "codex")

	agyScript := fmt.Sprintf(`#!/bin/sh
echo x >> %q
cat <<'EOF'
{"status":"SUCCESS","command":{"name":"/usage","data":{"groups":[{"name":"Gemini","description":"Models: Gemini","buckets":[{"id":"g5h","window":"5h","remaining_fraction":0.8,"reset_time":"2099-01-01T00:00:00Z"}]}]}}}
EOF
`, agyRuns)
	if err := os.WriteFile(fakeAgy, []byte(agyScript), 0o755); err != nil {
		t.Fatal(err)
	}

	codexScript := fmt.Sprintf(`#!/bin/sh
echo x >> %q
while IFS= read -r line; do
  id=$(printf '%%s' "$line" | sed -n 's/.*"id":\([0-9]*\).*/\1/p')
  case "$line" in
    *'"initialize"'*)
      printf '{"jsonrpc":"2.0","id":%%s,"result":{"userAgent":"codex-test"}}\n' "$id"
      ;;
    *'"account/rateLimits/read"'*)
      printf '{"jsonrpc":"2.0","id":%%s,"result":{"rateLimits":{"primary":{"usedPercent":35,"windowDurationMins":300,"resetsAt":1899999999}}}}\n' "$id"
      exit 0
      ;;
  esac
done
`, codexRuns)
	if err := os.WriteFile(fakeCodex, []byte(codexScript), 0o755); err != nil {
		t.Fatal(err)
	}

	qc := NewQuotaCollector(QuotaCollectorConfig{
		TTL: 5 * time.Minute,
		ResolveMainCLI: func(adp protocol.Adapter) string {
			switch adp {
			case protocol.AdapterAgy:
				return fakeAgy
			case protocol.AdapterCodex:
				return fakeCodex
			default:
				return ""
			}
		},
		ClaudeTokenFn: func(context.Context) string { return "" },
	})

	runCtx, cancel := context.WithCancel(context.Background())
	defer cancel()

	r := &Runner{
		cfg:                    Config{MachineID: "dev-node"},
		runCtx:                 runCtx,
		quotaCollector:         qc,
		sessions:               map[string]*sessionSlot{},
		attempts:               map[string]*attemptContext{},
		lastPostQuotaByAdapter: map[protocol.Adapter]time.Time{},
	}

	// 1. Seed initial baseline collection once (simulating startup).
	initial := r.refreshAndReportQuotas(runCtx, false)
	if len(initial) == 0 {
		t.Fatal("expected initial quota snapshots")
	}
	if got := countLinesInFile(agyRuns); got != 1 {
		t.Fatalf("expected 1 startup agy quota run, got %d", got)
	}
	if got := countLinesInFile(codexRuns); got != 1 {
		t.Fatalf("expected 1 startup codex quota run, got %d", got)
	}

	// 2. Scoped probe_quotas RPC for codex refreshes ONLY codex (0 extra agy spawns) and returns merged snapshot.
	var captured []byte
	r.connMu.Lock()
	sendCh := make(chan []byte, 8)
	r.wsSendCh = sendCh
	r.wsDone = make(chan struct{})
	r.connMu.Unlock()

	r.handleRunnerRPC(runCtx, protocol.RunnerRPCFrame{
		Type:      protocol.RunnerMsgRPC,
		RequestID: "rpc_scoped_codex",
		Op:        "probe_quotas",
		Args:      map[string]any{"adapter": "codex", "force": true},
	})
	select {
	case captured = <-sendCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for probe_quotas RPC response")
	}
	if got := countLinesInFile(agyRuns); got != 1 {
		t.Fatalf("scoped codex probe_quotas must NOT spawn agy, got agy runs=%d", got)
	}
	if got := countLinesInFile(codexRuns); got != 2 {
		t.Fatalf("expected codex runs=2 after scoped probe_quotas, got %d", got)
	}
	var rpcRes protocol.RunnerRPCResultFrame
	if err := json.Unmarshal(captured, &rpcRes); err != nil || !rpcRes.OK {
		t.Fatalf("unexpected RPC result: err=%v res=%+v", err, rpcRes)
	}
	rawQuotas, _ := json.Marshal(rpcRes.Data["agentQuotas"])
	var gotQuotas []protocol.AgentQuotaSnapshot
	_ = json.Unmarshal(rawQuotas, &gotQuotas)
	if len(gotQuotas) != 1 || gotQuotas[0].Adapter != protocol.AdapterCodex || !gotQuotas[0].Available {
		t.Fatalf("expected scoped probe_quotas to return only refreshed codex snapshot (avoiding stale sibling rollback), got %+v", gotQuotas)
	}

	// 3. Finishing a codex attempt refreshes ONLY codex (0 agy spawns).
	att := &attemptContext{
		dispatch: protocol.AttemptDispatchFrame{
			AttemptID: "att_codex_1",
			TaskID:    "tsk_codex_1",
			Adapter:   protocol.AdapterCodex,
		},
	}
	r.completeInMemoryFinalize(att, protocol.AttemptSucceeded)
	r.wg.Wait()

	if got := countLinesInFile(agyRuns); got != 1 {
		t.Fatalf("finishing a codex attempt must NOT spawn agy quota probe, got agy runs=%d", got)
	}
	if got := countLinesInFile(codexRuns); got != 3 {
		t.Fatalf("expected codex post-turn quota refresh (total=3), got %d", got)
	}
}
