package runner_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/runner"
)

func TestRunner_MCPCatalogCRUDAtomicSecretPreservationAndImport(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tmp := t.TempDir()
	cfgDir := filepath.Join(tmp, "cfg")
	dataDir := filepath.Join(tmp, "data")

	// Seed mcp.json with an extra top-level key and an untouched sibling server carrying custom metadata.
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	mcpPath := filepath.Join(cfgDir, "mcp.json")
	seedJSON := `{
  "customTopMeta": {"keep": true},
  "mcpServers": {
    "sibling-untouched": {
      "command": "/bin/echo",
      "args": ["keep-sibling"],
      "env": {"SIBLING_SECRET": "untouched-val-99"},
      "customField": "preserved"
    }
  }
}
`
	if err := os.WriteFile(mcpPath, []byte(seedJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	newCatalogRunner := func(dataSubdir, cDir string) *runner.Runner {
		t.Helper()
		r, err := runner.New(ctx, runner.Config{
			MachineID:  "hub-node",
			DataDir:    dataSubdir,
			ConfigDir:  cDir,
			SocketPath: "none",
			Driver:     NewFakeAcpDriver(),
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = r.Close(context.Background()) })
		return r
	}

	r := newCatalogRunner(dataDir, cfgDir)

	// 1. Create a stdio server with secrets -> verify 0600 mode, no temp files, and zero secret egress.
	cat, err := r.UpsertMCPServer("blender", protocol.UpsertMachineMCPRequest{
		Type:    protocol.MachineMCPTransportStdio,
		Enabled: true,
		Command: "uvx",
		Args:    []string{"blender-mcp"},
		SetEnv: map[string]string{
			"API_KEY": "secret-alpha-1",
			"KEEP_ME": "secret-keep-2",
		},
	})
	if err != nil {
		t.Fatalf("UpsertMCPServer create failed: %v", err)
	}
	catJSON, _ := json.Marshal(cat)
	if strings.Contains(string(catJSON), "secret-alpha-1") || strings.Contains(string(catJSON), "secret-keep-2") || strings.Contains(string(catJSON), "untouched-val-99") {
		t.Fatalf("catalog response leaked secret value: %s", string(catJSON))
	}
	if !slices.Equal(cat.AvailableMCPs, []string{"blender", "sibling-untouched"}) {
		t.Fatalf("AvailableMCPs = %v, want [blender sibling-untouched]", cat.AvailableMCPs)
	}
	if fi, err := os.Stat(mcpPath); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("mcp.json mode = %v (err=%v), want 0600", fi.Mode().Perm(), err)
	}
	dirEntries, err := os.ReadDir(cfgDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, de := range dirEntries {
		if strings.Contains(de.Name(), ".tmp-") {
			t.Fatalf("leftover temp file in cfgDir: %s", de.Name())
		}
	}

	// 2. Toggle enabled=false without sending secrets -> verify disabled persisted AND on-disk secrets preserved.
	cat, err = r.UpsertMCPServer("blender", protocol.UpsertMachineMCPRequest{
		Type:    protocol.MachineMCPTransportStdio,
		Enabled: false,
		Command: "uvx",
		Args:    []string{"blender-mcp"},
	})
	if err != nil {
		t.Fatalf("UpsertMCPServer disable failed: %v", err)
	}
	if !slices.Equal(cat.AvailableMCPs, []string{"sibling-untouched"}) {
		t.Fatalf("after disable AvailableMCPs = %v, want [sibling-untouched]", cat.AvailableMCPs)
	}
	if !slices.Equal(r.AvailableMCPNames(), []string{"sibling-untouched"}) {
		t.Fatalf("AvailableMCPNames cache stale: %v", r.AvailableMCPNames())
	}
	var foundBlender *protocol.MachineMCPServerView
	for i := range cat.Servers {
		if cat.Servers[i].Name == "blender" {
			foundBlender = &cat.Servers[i]
		}
	}
	if foundBlender == nil || foundBlender.Enabled || !slices.Equal(foundBlender.EnvKeys, []string{"API_KEY", "KEEP_ME"}) {
		t.Fatalf("disabled blender view = %+v, want enabled=false envKeys=[API_KEY KEEP_ME]", foundBlender)
	}

	// 3. Edit args + delete API_KEY + add NEW_KEY -> KEEP_ME preserved on disk, zero secret values in DTO.
	cat, err = r.UpsertMCPServer("blender", protocol.UpsertMachineMCPRequest{
		Type:          protocol.MachineMCPTransportStdio,
		Enabled:       true,
		Command:       "uvx",
		Args:          []string{"blender-mcp", "--fast"},
		DeleteEnvKeys: []string{"API_KEY"},
		SetEnv:        map[string]string{"NEW_KEY": "secret-new-3"},
	})
	if err != nil {
		t.Fatalf("UpsertMCPServer secret overlay failed: %v", err)
	}
	catJSON, _ = json.Marshal(cat)
	if strings.Contains(string(catJSON), "secret-keep-2") || strings.Contains(string(catJSON), "secret-new-3") {
		t.Fatalf("catalog response leaked secret after edit: %s", string(catJSON))
	}
	rawDisk, err := os.ReadFile(mcpPath)
	if err != nil {
		t.Fatal(err)
	}
	var diskDoc map[string]any
	if err := json.Unmarshal(rawDisk, &diskDoc); err != nil {
		t.Fatal(err)
	}
	if _, ok := diskDoc["customTopMeta"]; !ok {
		t.Fatalf("customTopMeta lost after write: %s", string(rawDisk))
	}
	mcpMap := diskDoc["mcpServers"].(map[string]any)
	sib := mcpMap["sibling-untouched"].(map[string]any)
	if sib["customField"] != "preserved" {
		t.Fatalf("untouched sibling customField lost: %+v", sib)
	}
	bld := mcpMap["blender"].(map[string]any)
	bldEnv := bld["env"].(map[string]any)
	if bldEnv["KEEP_ME"] != "secret-keep-2" || bldEnv["NEW_KEY"] != "secret-new-3" || bldEnv["API_KEY"] != nil {
		t.Fatalf("on-disk blender env = %+v, want KEEP_ME+NEW_KEY only", bldEnv)
	}
	if _, hasEnabledField := bld["enabled"]; hasEnabledField {
		t.Fatalf("canonicalized entry must omit legacy enabled field: %+v", bld)
	}

	// 4. Switch transport stdio -> http -> clears command/args/env and stores url/headers.
	cat, err = r.UpsertMCPServer("blender", protocol.UpsertMachineMCPRequest{
		Type:       protocol.MachineMCPTransportHTTP,
		Enabled:    true,
		URL:        "https://mcp.example.com/blender",
		SetHeaders: map[string]string{"Authorization": "Bearer hdr-secret-4"},
	})
	if err != nil {
		t.Fatalf("UpsertMCPServer transport switch failed: %v", err)
	}
	catJSON, _ = json.Marshal(cat)
	if strings.Contains(string(catJSON), "hdr-secret-4") {
		t.Fatalf("catalog response leaked header secret: %s", string(catJSON))
	}
	rawDisk, _ = os.ReadFile(mcpPath)
	diskDoc = nil
	_ = json.Unmarshal(rawDisk, &diskDoc)
	bld = diskDoc["mcpServers"].(map[string]any)["blender"].(map[string]any)
	if bld["command"] != nil || bld["args"] != nil || bld["env"] != nil {
		t.Fatalf("switching stdio -> http must clear command/args/env, got %+v", bld)
	}
	if bld["url"] != "https://mcp.example.com/blender" {
		t.Fatalf("unexpected url after transport switch: %+v", bld)
	}

	// 5. Validation cases (invalid/reserved names, bad transport config, hostless URLs, empty secret keys).
	invalidCases := []struct {
		name string
		req  protocol.UpsertMachineMCPRequest
	}{
		{"orbit", protocol.UpsertMachineMCPRequest{Type: protocol.MachineMCPTransportStdio, Enabled: true, Command: "uvx"}},
		{"orbitabcdef01", protocol.UpsertMachineMCPRequest{Type: protocol.MachineMCPTransportStdio, Enabled: true, Command: "uvx"}},
		{"bad name", protocol.UpsertMachineMCPRequest{Type: protocol.MachineMCPTransportStdio, Enabled: true, Command: "uvx"}},
		{"missing-cmd", protocol.UpsertMachineMCPRequest{Type: protocol.MachineMCPTransportStdio, Enabled: true, Command: "   "}},
		{"bad-url-scheme", protocol.UpsertMachineMCPRequest{Type: protocol.MachineMCPTransportHTTP, Enabled: true, URL: "javascript:alert(1)"}},
		{"bad-url-host", protocol.UpsertMachineMCPRequest{Type: protocol.MachineMCPTransportSSE, Enabled: true, URL: "https://"}},
		{"hostless-port-http", protocol.UpsertMachineMCPRequest{Type: protocol.MachineMCPTransportHTTP, Enabled: true, URL: "https://:443/mcp"}},
		{"hostless-port-sse", protocol.UpsertMachineMCPRequest{Type: protocol.MachineMCPTransportSSE, Enabled: true, URL: "http://:80/sse"}},
		{"empty-env-key", protocol.UpsertMachineMCPRequest{Type: protocol.MachineMCPTransportStdio, Enabled: true, Command: "uvx", SetEnv: map[string]string{"  ": "x"}}},
	}
	for _, tc := range invalidCases {
		if _, err := r.UpsertMCPServer(tc.name, tc.req); err == nil {
			t.Errorf("UpsertMCPServer(%q, %+v) unexpectedly succeeded", tc.name, tc.req)
		}
	}

	// 6. Table-driven JSON import parsing + atomic all-or-nothing rollback on invalid batch.
	importCases := []struct {
		desc       string
		raw        string
		wantErr    bool
		wantServer string
	}{
		{
			desc:       "standard_mcpServers_wrapper",
			raw:        `{"mcpServers":{"docs-http":{"type":"http","url":"https://mcp.example.com/docs","headers":{"X-Token":"tok-1"}}}}`,
			wantServer: "docs-http",
		},
		{
			desc:       "direct_map",
			raw:        `{"csp-tool":{"command":"npx","args":["-y","csp-mcp"]}}`,
			wantServer: "csp-tool",
		},
		{
			desc:       "readme_snippet_with_trailing_comma",
			raw:        `"sse-feed": { "type": "sse", "url": "https://mcp.example.com/sse", "disabled": true },`,
			wantServer: "sse-feed",
		},
		{
			desc:    "reject_hostless_port_url",
			raw:     `{"mcpServers":{"no-host":{"type":"http","url":"https://:443/mcp"}}}`,
			wantErr: true,
		},
		{
			desc:    "atomic_reject_mixed_valid_and_reserved",
			raw:     `{"mcpServers":{"good-one":{"command":"uvx"},"orbit":{"command":"uvx"}}}`,
			wantErr: true,
		},
		{
			desc:    "reject_oversized_payload",
			raw:     strings.Repeat(" ", protocol.MaxImportMCPJSONBytes+1),
			wantErr: true,
		},
	}
	for _, tc := range importCases {
		res, err := r.ImportMCPServers(tc.raw)
		if tc.wantErr {
			if err == nil {
				t.Fatalf("ImportMCPServers(%s) unexpectedly succeeded", tc.desc)
			}
			continue
		}
		if err != nil {
			t.Fatalf("ImportMCPServers(%s) failed: %v", tc.desc, err)
		}
		resJSON, _ := json.Marshal(res)
		if strings.Contains(string(resJSON), "tok-1") {
			t.Fatalf("ImportMCPServers(%s) leaked header secret: %s", tc.desc, string(resJSON))
		}
		found := false
		for _, s := range res.Servers {
			if s.Name == tc.wantServer {
				found = true
			}
		}
		if !found {
			t.Fatalf("ImportMCPServers(%s) missing %q in %+v", tc.desc, tc.wantServer, res.Servers)
		}
	}
	// Verify atomic failure did NOT write "good-one" to disk.
	finalCat, err := r.GetMCPCatalog()
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range finalCat.Servers {
		if s.Name == "good-one" {
			t.Fatalf("atomic import rollback violated: found partial server %q", s.Name)
		}
	}

	// 7. Delete one server while preserving siblings.
	afterDel, err := r.DeleteMCPServer("csp-tool")
	if err != nil {
		t.Fatalf("DeleteMCPServer failed: %v", err)
	}
	if slices.Contains(afterDel.AvailableMCPs, "csp-tool") {
		t.Fatalf("csp-tool still present after delete: %v", afterDel.AvailableMCPs)
	}
	if !slices.Contains(afterDel.AvailableMCPs, "sibling-untouched") {
		t.Fatalf("sibling-untouched unexpectedly deleted: %v", afterDel.AvailableMCPs)
	}

	// 8. Cold startup load and Settings RPC stay consistent when mcp.json contains a malformed sibling entry.
	parityCfgDir := filepath.Join(tmp, "parity-cfg")
	if err := os.MkdirAll(parityCfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	paritySeed := `{"mcpServers":{"bad-sibling":{"command":"/bin/echo","env":{"PORT":8080}},"good":{"command":"/bin/echo"}}}`
	if err := os.WriteFile(filepath.Join(parityCfgDir, "mcp.json"), []byte(paritySeed), 0o600); err != nil {
		t.Fatal(err)
	}
	rCold1 := newCatalogRunner(filepath.Join(tmp, "parity-data-1"), parityCfgDir)
	if got := rCold1.AvailableMCPNames(); !slices.Equal(got, []string{"good"}) {
		t.Fatalf("cold AvailableMCPNames with malformed sibling = %v, want [good]", got)
	}
	if _, err := rCold1.UpsertMCPServer("added", protocol.UpsertMachineMCPRequest{
		Type:    protocol.MachineMCPTransportStdio,
		Enabled: true,
		Command: "/bin/echo",
	}); err != nil {
		t.Fatalf("UpsertMCPServer alongside malformed sibling failed: %v", err)
	}
	rCold2 := newCatalogRunner(filepath.Join(tmp, "parity-data-2"), parityCfgDir)
	if got := rCold2.AvailableMCPNames(); !slices.Equal(got, []string{"added", "good"}) {
		t.Fatalf("restarted cold AvailableMCPNames = %v, want [added good]", got)
	}
	catCold2, err := rCold2.GetMCPCatalog()
	if err != nil {
		t.Fatalf("GetMCPCatalog after restart failed: %v", err)
	}
	if !slices.Equal(catCold2.AvailableMCPs, []string{"added", "good"}) {
		t.Fatalf("GetMCPCatalog().AvailableMCPs = %v, want [added good]", catCold2.AvailableMCPs)
	}
}
