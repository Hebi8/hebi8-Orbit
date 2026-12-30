package runner

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/testutil"
)

func TestProbeBridgeInstallWithoutMainCLI(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX npm and ACP fixtures")
	}
	dir := testutil.TempDir(t)
	m := &AgentManager{
		cfg:        AgentManagerConfig{DataDir: dir},
		mergedPATH: dir,
		hubConfigs: map[string]protocol.RunnerAgentConfig{},
		probes:     map[protocol.Adapter]protocol.AgentProbe{},
		capCache:   map[string]cachedAgentCaps{},
	}
	if probe := m.ProbeOne(context.Background(), protocol.AdapterClaude); probe.MainCLI != "" || probe.State != protocol.AgentStateNotInstalled || probe.HintCode != "missing_main_cli" {
		t.Fatalf("claude without main CLI: %+v", probe)
	}
	if probe := m.ProbeOne(context.Background(), protocol.AdapterCodex); probe.MainCLI != "" || probe.HintCode != "missing_npm" {
		t.Fatalf("codex without npm: %+v", probe)
	}
	if err := os.WriteFile(filepath.Join(dir, "npm"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if probe := m.ProbeOne(context.Background(), protocol.AdapterClaude); probe.MainCLI != "" || probe.State != protocol.AgentStateNotInstalled || probe.HintCode != "missing_main_cli" {
		t.Fatalf("claude without main CLI (with npm): %+v", probe)
	}
	if probe := m.ProbeOne(context.Background(), protocol.AdapterCodex); probe.MainCLI != "" || probe.State != protocol.AgentStateMissingBridge || probe.HintCode != "missing_bridge" {
		t.Fatalf("codex with npm: %+v", probe)
	}
	// The fake npm installs a working ACP fixture only inside the requested prefix.
	fakeNPM := `#!/bin/sh
set -eu
[ "$PWD" = "$3" ]
[ "$2" = "--prefix" ]
[ "$4" = "--no-global" ]
/bin/mkdir -p "$3/node_modules/.bin"
/bin/cp "$ORBIT_TEST_BRIDGE" "$3/node_modules/.bin/claude-agent-acp"
`
	bridge := filepath.Join(dir, "fake-acp")
	acp := `#!/bin/sh
while IFS= read -r line; do
 id=$(printf '%s' "$line" | /usr/bin/sed -n 's/.*"id":\([0-9]*\).*/\1/p')
 case "$line" in
 *'"initialize"'*) result='"result":{"protocolVersion":1,"agentCapabilities":{}}';;
 *'"session/new"'*)
   if [ -n "$ORBIT_TEST_LOGGED_IN" ]; then result='"result":{"sessionId":"test"}'
   else result='"error":{"code":-32000,"message":"authentication required"}'; fi;;
 *) continue;;
 esac
 printf '{"jsonrpc":"2.0","id":%s,%s}\n' "$id" "$result"
done
`
	t.Setenv("ORBIT_TEST_BRIDGE", bridge)
	t.Setenv("ORBIT_TEST_LOGGED_IN", "")
	if err := os.WriteFile(bridge, []byte(acp), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "npm"), []byte(fakeNPM), 0755); err != nil {
		t.Fatal(err)
	}
	p, _, err := m.InstallBridge(t.Context(), protocol.AdapterClaude)
	if err != nil || p.State != protocol.AgentStateNeedsLogin || p.MainCLI != "" {
		t.Fatalf("installed probe: %+v, %v", p, err)
	}
	t.Setenv("ORBIT_TEST_LOGGED_IN", "1")
	if p = m.ProbeOne(t.Context(), protocol.AdapterClaude); p.State != protocol.AgentStateReady {
		t.Fatalf("after login: %+v", p)
	}
}

func TestInstallAgentPackages_OpenCodePiAndUpgradeFlag(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX npm and ACP fixtures")
	}
	dir := testutil.TempDir(t)
	logFile := filepath.Join(dir, "npm-args.log")
	bridge := filepath.Join(dir, "fake-acp")
	acpScript := `#!/bin/sh
if [ "$1" = "--version" ]; then echo "1.12.0"; exit 0; fi
while IFS= read -r line; do
  id=$(printf '%s' "$line" | /usr/bin/sed -n 's/.*"id":\([0-9]*\).*/\1/p')
  case "$line" in
    *'"initialize"'*) printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1,"agentCapabilities":{},"agentInfo":{"name":"fake","version":"0.3.6"}}}\n' "$id";;
    *'"session/new"'*) printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"s1"}}\n' "$id";;
  esac
done
`
	if err := os.WriteFile(bridge, []byte(acpScript), 0o755); err != nil {
		t.Fatal(err)
	}
	fakeNPM := fmt.Sprintf(`#!/bin/sh
set -eu
printf '%%s\n' "$*" >> %q
/bin/mkdir -p "$3/node_modules/.bin" "$3/node_modules/@earendil-works/pi-coding-agent"
case "$*" in
  *opencode-ai*)
    /bin/cp %q "$3/node_modules/.bin/opencode"
    ;;
  *pi-acp*)
    /bin/cp %q "$3/node_modules/.bin/pi-acp"
    /bin/cp %q "$3/node_modules/.bin/pi"
    printf '{"name":"@earendil-works/pi-coding-agent","version":"1.12.0"}' > "$3/node_modules/@earendil-works/pi-coding-agent/package.json"
    ;;
esac
`, logFile, bridge, bridge, bridge)
	if err := os.WriteFile(filepath.Join(dir, "npm"), []byte(fakeNPM), 0o755); err != nil {
		t.Fatal(err)
	}

	m := &AgentManager{
		cfg:        AgentManagerConfig{DataDir: dir},
		mergedPATH: dir,
		hubConfigs: map[string]protocol.RunnerAgentConfig{},
		probes:     map[protocol.Adapter]protocol.AgentProbe{},
		capCache:   map[string]cachedAgentCaps{},
		cacheEpoch: map[protocol.Adapter]uint64{},
	}

	// agy cannot be auto-installed.
	if _, _, err := m.InstallAgentPackages(t.Context(), protocol.AdapterAgy, false); err == nil {
		t.Fatal("expected error installing unsupported agy package")
	}

	// Install opencode (baseline) then upgrade.
	ocP, _, err := m.InstallAgentPackages(t.Context(), protocol.AdapterOpenCode, false)
	if err != nil || ocP.State != protocol.AgentStateReady || !ocP.CanInstall || !ocP.ManagedInstalled {
		t.Fatalf("opencode baseline install failed: probe=%+v err=%v", ocP, err)
	}
	if _, _, err := m.InstallAgentPackages(t.Context(), protocol.AdapterOpenCode, true); err != nil {
		t.Fatalf("opencode upgrade failed: %v", err)
	}

	// Install pi (dual package baseline) then upgrade.
	piP, _, err := m.InstallAgentPackages(t.Context(), protocol.AdapterPi, false)
	if err != nil || piP.State != protocol.AgentStateReady || !piP.CanInstall || !piP.ManagedInstalled {
		t.Fatalf("pi baseline install failed: probe=%+v err=%v", piP, err)
	}
	if _, _, err := m.InstallAgentPackages(t.Context(), protocol.AdapterPi, true); err != nil {
		t.Fatalf("pi upgrade failed: %v", err)
	}

	rawLog, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(rawLog)), "\n")
	if len(lines) != 4 {
		t.Fatalf("expected 4 npm install invocations, got %d:\n%s", len(lines), rawLog)
	}
	if !strings.HasSuffix(lines[0], "opencode-ai@1.19.6") ||
		!strings.HasSuffix(lines[1], "opencode-ai@^1.19.6") ||
		!strings.HasSuffix(lines[2], "@earendil-works/pi-coding-agent@1.12.0 @wenzewoo/pi-acp@0.3.6") ||
		!strings.HasSuffix(lines[3], "@earendil-works/pi-coding-agent@^1.12.0 @wenzewoo/pi-acp@^0.3.6") {
		t.Fatalf("unexpected npm install commands:\n%s", rawLog)
	}
}
