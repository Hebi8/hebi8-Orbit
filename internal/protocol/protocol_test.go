package protocol_test

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

func TestSQLInClauseAndEnums(t *testing.T) {
	clause := protocol.SQLInClause(protocol.AllApprovalDecidedBy)
	if clause != "'human', 'policy'" {
		t.Fatalf("unexpected SQLInClause: %s", clause)
	}
	if protocol.ApprovalDecidedBy("pa").IsValid() {
		t.Fatalf("expected 'pa' to be invalid ApprovalDecidedBy")
	}
	if !protocol.AttemptWaitingResource.IsValid() {
		t.Fatalf("expected waiting_resource to be valid AttemptState")
	}
	if len(protocol.ExportedEnums()) < 20 {
		t.Fatalf("expected all protocol enums exported, got %d", len(protocol.ExportedEnums()))
	}
	if len(protocol.ExportedDTOTypes()) < 20 {
		t.Fatalf("expected all protocol DTOs exported, got %d", len(protocol.ExportedDTOTypes()))
	}
}

func TestLoadExampleConfigs(t *testing.T) {
	root := filepath.Join("..", "..", "configs")

	hubCfg, err := protocol.LoadHubConfig(filepath.Join(root, "hub.example.yaml"))
	if err != nil {
		t.Fatalf("LoadHubConfig failed: %v", err)
	}
	if hubCfg.ListenAddr != "127.0.0.1:4310" || !strings.Contains(hubCfg.HubOrigin, "example.ts.net") {
		t.Fatalf("unexpected hub example config: %+v", hubCfg)
	}

	machinesCfg, err := protocol.LoadMachinesConfig(filepath.Join(root, "machines.example.yaml"))
	if err != nil {
		t.Fatalf("LoadMachinesConfig failed: %v", err)
	}
	if len(machinesCfg.Machines) != 4 {
		t.Fatalf("expected 4 example machines, got %d", len(machinesCfg.Machines))
	}
	if machinesCfg.Machines["deploy-vps"].Transport != protocol.TransportSSHOutbound {
		t.Fatalf("expected deploy-vps ssh_outbound transport")
	}

	projectsCfg, err := protocol.LoadProjectsConfig(filepath.Join(root, "projects.example.yaml"))
	if err != nil {
		t.Fatalf("LoadProjectsConfig failed: %v", err)
	}
	if len(projectsCfg.Projects) != 2 {
		t.Fatalf("expected 2 example projects, got %d", len(projectsCfg.Projects))
	}
	if projectsCfg.Projects["demo-app"].IDEScheme != protocol.IDECursor {
		t.Fatalf("expected demo-app ideScheme cursor")
	}
}

func TestNormalizeFullBypassModeForAdapter(t *testing.T) {
	cases := []struct {
		adapter protocol.Adapter
		mode    string
		want    string
	}{
		{protocol.AdapterAgy, "full", "yolo"},
		{protocol.AdapterAgy, " YOLO ", "yolo"},
		{protocol.AdapterAgy, "bypassPermissions", "bypassPermissions"},
		{protocol.AdapterCodex, "yolo", "full"},
		{protocol.AdapterCodex, "agent-full-access", "agent-full-access"},
		{protocol.AdapterClaude, "yolo", "full"},
		{protocol.AdapterClaude, "bypassPermissions", "bypassPermissions"},
		{protocol.AdapterAgy, "auto", "auto"},
	}
	for _, tc := range cases {
		if got := protocol.NormalizeFullBypassModeForAdapter(tc.adapter, tc.mode); got != tc.want {
			t.Errorf("NormalizeFullBypassModeForAdapter(%s, %q) = %q, want %q", tc.adapter, tc.mode, got, tc.want)
		}
	}
}

func TestSanitizeAgentSessionTitle(t *testing.T) {
	if got := protocol.SanitizeAgentSessionTitle("  Fix   auth\nretry loop  "); got != "Fix auth retry loop" {
		t.Fatalf("unexpected sanitized title: %q", got)
	}
	for _, rejected := range []string{"", "Untitled", "New Conversation", "<orbit_contract> x", "<spine_context> y", "hebi8-Orbit Execution Context: z"} {
		if got := protocol.SanitizeAgentSessionTitle(rejected); got != "" {
			t.Errorf("expected rejected title %q to sanitize to empty, got %q", rejected, got)
		}
	}
	if got := protocol.SanitizeAgentSessionTitle(strings.Repeat("a", 150)); len([]rune(got)) != 120 {
		t.Fatalf("expected truncated length 120, got %d", len([]rune(got)))
	}
}

func TestMCPNameNormalization(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		csv     string
		want    []string
		wantCSV string
	}{
		{
			name:    "empty",
			csv:     " ,  , ",
			want:    nil,
			wantCSV: "",
		},
		{
			name:    "dedupe_sort_case_preserving",
			csv:     " postgres-ro, Chrome.DevTools , postgres-ro , alpha_1 ",
			want:    []string{"Chrome.DevTools", "alpha_1", "postgres-ro"},
			wantCSV: "Chrome.DevTools,alpha_1,postgres-ro",
		},
		{
			name:    "reject_reserved_and_invalid_allow_prefixed",
			csv:     "orbit,ORBIT,orbit2916b2c1,orbitabcdef01,bad name,foo/bar,orbit-docs,mcp:bad,valid.name-1",
			want:    []string{"orbit-docs", "valid.name-1"},
			wantCSV: "orbit-docs,valid.name-1",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := protocol.NormalizeMCPNamesCSV(tc.csv)
			if len(got) != len(tc.want) {
				t.Fatalf("NormalizeMCPNamesCSV(%q) = %v, want %v", tc.csv, got, tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Fatalf("NormalizeMCPNamesCSV(%q)[%d] = %q, want %q", tc.csv, i, got[i], tc.want[i])
				}
			}
			if gotCSV := protocol.FormatMCPNamesCSV(got); gotCSV != tc.wantCSV {
				t.Fatalf("FormatMCPNamesCSV(%v) = %q, want %q", got, gotCSV, tc.wantCSV)
			}
		})
	}
}
