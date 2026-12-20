package runner

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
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
	for _, adp := range []protocol.Adapter{protocol.AdapterClaude, protocol.AdapterCodex} {
		probe := m.ProbeOne(context.Background(), adp)
		if probe.MainCLI != "" || probe.HintCode != "missing_npm" {
			t.Fatalf("%s: %+v", adp, probe)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "npm"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, adp := range []protocol.Adapter{protocol.AdapterClaude, protocol.AdapterCodex} {
		probe := m.ProbeOne(context.Background(), adp)
		if probe.MainCLI != "" || probe.State != protocol.AgentStateMissingBridge || probe.HintCode != "missing_bridge" {
			t.Fatalf("%s: %+v", adp, probe)
		}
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
