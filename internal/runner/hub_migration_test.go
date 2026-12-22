package runner

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Hebi8/hebi8-Orbit/internal/handover"
	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

func TestHubMigrationPersistsRunnerAndActiveDesktopOrigin(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	oldURL := "https://orbit.example.ts.net"
	newURL := "https://mac-node.example.ts.net"
	clientPath := filepath.Join(dir, "client.yaml")
	if err := os.WriteFile(clientPath, []byte("hubUrl: "+oldURL+"\nmode: remote\nclientToken: test-token\nnetworks:\n  - id: first\n    hubUrl: "+oldURL+"\n  - id: other\n    hubUrl: https://other.example.test\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	r := &Runner{cfg: Config{MachineID: "mac-node", ConfigDir: dir}, hubHTTPURL: oldURL, hubWSURL: "wss://orbit.example.ts.net/ws/runner"}
	f := protocol.HubMigratedFrame{Type: protocol.RunnerMsgHubMigrated, HandoverID: "handover-1", TargetMachineID: "mac-node", NewHubURL: newURL}
	if err := r.applyHubMigration(f); err != nil {
		t.Fatal(err)
	}
	if got := r.currentHubWSURL(); got != "wss://mac-node.example.ts.net/ws/runner" {
		t.Fatalf("WS URL = %q", got)
	}
	runnerCfg, err := protocol.LoadRunnerLocalConfig(filepath.Join(dir, "runner.yaml"))
	if err != nil || runnerCfg.HubURL != newURL || runnerCfg.MachineID != "mac-node" {
		t.Fatalf("runner.yaml = %+v, %v", runnerCfg, err)
	}
	clientRaw, err := os.ReadFile(clientPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(clientRaw), "hubUrl: "+newURL) || !strings.Contains(string(clientRaw), "clientToken: test-token") || !strings.Contains(string(clientRaw), "hubUrl: https://other.example.test") {
		t.Fatalf("client.yaml lost profile/token: %s", clientRaw)
	}
	f.NewHubURL = "http://untrusted.example.test"
	if err := r.applyHubMigration(f); err == nil || r.currentHubHTTPURL() != newURL {
		t.Fatalf("insecure redirect accepted: url=%q err=%v", r.currentHubHTTPURL(), err)
	}
}

func TestHubMigrationDemotesLocalDesktopProfile(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "client.yaml")
	oldURL := "http://127.0.0.1:4310"
	if err := os.WriteFile(path, []byte("hubUrl: "+oldURL+"\nmode: local\nactiveNetworkId: local\nnetworks:\n  - id: local\n    mode: local\n    hubUrl: "+oldURL+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := updateDesktopHubURL(path, oldURL, "https://orbit.example.ts.net"); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(raw), "mode: local") != 2 {
		t.Fatalf("demoted before remote credentials installed")
	}
	if err := handover.UpdateDesktop(path, oldURL, "https://orbit.example.ts.net", "test-client"); err != nil {
		t.Fatal(err)
	}
	raw, err = os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(raw), "mode: remote") != 2 || strings.Count(string(raw), "clientToken: test-client") != 2 {
		t.Fatalf("old local Hub would restart after migration: %s", raw)
	}
}
