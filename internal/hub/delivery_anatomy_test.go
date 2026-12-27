package hub

import (
	"reflect"
	"strings"
	"testing"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

func TestMatchAllowedFilePattern(t *testing.T) {
	t.Parallel()
	cases := []struct {
		file string
		pat  string
		want bool
	}{
		{"cmd/h8o/child.go", "cmd/h8o/child.go", true},
		{"./cmd/h8o/child.go", "cmd/h8o/child.go", true},
		{"cmd/h8o/main.go", "cmd/h8o/child.go", false},
		{"internal/hub/group_context.go", "internal/hub/**", true},
		{"internal/hub/sub/deep.go", "internal/hub/**", true},
		{"internal/store/dag.go", "internal/hub/**", false},
		{"internal/hub/group_context.go", "internal/hub/*", true},
		{"internal/hub/sub/deep.go", "internal/hub/*", false},
		{"internal/runner/local_delegate_test.go", "internal/runner/*test.go", true},
		{"internal/runner/local_delegate.go", "internal/runner/*test.go", false},
		{"internal/hub/sub/foo.go", "internal/**/foo.go", true},
		{"internal/foo.go", "internal/**/foo.go", true},
		{"docs/active/architecture/context-continuity.md", "docs/active/", true},
	}
	for _, tc := range cases {
		if got := matchAllowedFilePattern(tc.file, tc.pat); got != tc.want {
			t.Errorf("matchAllowedFilePattern(%q, %q) = %v, want %v", tc.file, tc.pat, got, tc.want)
		}
	}
}

func TestBuildDeliveryAnatomyFromStats(t *testing.T) {
	t.Parallel()
	stats := []protocol.DiffFileStat{
		{Path: "internal/hub/group_context.go", Status: "added", Insertions: 120, Deletions: 0},
		{Path: "internal/hub/old.go", Status: "deleted", Insertions: 0, Deletions: 40},
		{Path: "web/src/App.tsx", Status: "modified", Insertions: 18, Deletions: 6},
	}
	anatomy, violations := buildDeliveryAnatomyFromStats(stats, []string{"internal/hub/**"}, "worker")
	if !reflect.DeepEqual(violations, []string{"web/src/App.tsx"}) {
		t.Fatalf("unexpected violations: %+v", violations)
	}
	for _, want := range []string{
		"Files changed: 3 (+138/-46)",
		"Added (1): internal/hub/group_context.go",
		"Deleted (1): internal/hub/old.go",
		"internal/hub/group_context.go (+120/-0)",
		"Boundary violations (outside allowed_files, 1): web/src/App.tsx",
	} {
		if !strings.Contains(anatomy, want) {
			t.Fatalf("anatomy missing %q:\n%s", want, anatomy)
		}
	}
	if strings.Contains(anatomy, "Read-only role modified workspace files") {
		t.Fatalf("worker role must not trigger read-only dirty-file warning:\n%s", anatomy)
	}
}

func TestBuildDeliveryAnatomyReadOnlyRoleDirtyWarning(t *testing.T) {
	t.Parallel()
	stats := []protocol.DiffFileStat{
		{Path: "internal/hub/scheduler.go", Status: "modified", Insertions: 4, Deletions: 2},
		{Path: "README.md", Status: "modified", Insertions: 1, Deletions: 0},
	}
	cases := []struct {
		role        string
		wantWarning bool
	}{
		{"reviewer", true},
		{" Reviewer ", true},
		{"arbiter", true},
		{"researcher", true},
		{"code-reviewer", true},
		{"security_reviewer", true},
		{"", false},
		{"worker", false},
		{"backend", false},
	}
	for _, tc := range cases {
		if got := isReadOnlyDelegatedRole(tc.role); got != tc.wantWarning {
			t.Fatalf("isReadOnlyDelegatedRole(%q) = %v, want %v", tc.role, got, tc.wantWarning)
		}
		if gotProfile := resolveOrbitMCPProfile("demo-app", "tsk_parent", tc.role); (gotProfile == "reviewer") != tc.wantWarning {
			t.Fatalf("resolveOrbitMCPProfile mismatch for role=%q: got %q", tc.role, gotProfile)
		}
		anatomy, violations := buildDeliveryAnatomyFromStats(stats, nil, tc.role)
		if len(violations) != 0 {
			t.Fatalf("role=%q: expected zero allowed_files violations when allowedFiles=nil, got %+v", tc.role, violations)
		}
		wantLine := "- ⚠️ Read-only role modified workspace files (" + strings.TrimSpace(tc.role) + ", 2 files): README.md, internal/hub/scheduler.go"
		if tc.wantWarning {
			if !strings.Contains(anatomy, wantLine) {
				t.Fatalf("role=%q: expected warning %q in anatomy:\n%s", tc.role, wantLine, anatomy)
			}
		} else if strings.Contains(anatomy, "Read-only role modified workspace files") {
			t.Fatalf("role=%q: unexpected read-only warning in anatomy:\n%s", tc.role, anatomy)
		}
		if emptyAnatomy, _ := buildDeliveryAnatomyFromStats(nil, nil, tc.role); emptyAnatomy != "" {
			t.Fatalf("role=%q: expected empty anatomy for clean workspace, got:\n%s", tc.role, emptyAnatomy)
		}
	}

	var nilSrv *Server
	folderAnatomy, folderViolations := nilSrv.inspectDeliveryAnatomy(
		t.Context(),
		"demo-app",
		"",
		&protocol.FolderChangesSummary{
			Files: []protocol.FolderChangeItem{
				{Path: "./docs/notes.md", Kind: "modified", Insertions: 3, Deletions: 1},
			},
		},
		nil,
		"researcher",
	)
	if len(folderViolations) != 0 || !strings.Contains(folderAnatomy, "- ⚠️ Read-only role modified workspace files (researcher, 1 files): docs/notes.md") {
		t.Fatalf("inspectDeliveryAnatomy folderChanges read-only warning mismatch: violations=%+v anatomy:\n%s", folderViolations, folderAnatomy)
	}
	directWarn := nilSrv.inspectReadOnlyRoleDirtyWarning(
		t.Context(),
		"",
		&protocol.FolderChangesSummary{
			Files: []protocol.FolderChangeItem{
				{Path: "./docs/notes.md", Kind: "modified", Insertions: 3, Deletions: 1},
			},
		},
		"reviewer",
	)
	if directWarn != "- ⚠️ Read-only role modified workspace files (reviewer, 1 files): docs/notes.md" {
		t.Fatalf("unexpected direct inspectReadOnlyRoleDirtyWarning: %q", directWarn)
	}
	if workerWarn := nilSrv.inspectReadOnlyRoleDirtyWarning(t.Context(), "", &protocol.FolderChangesSummary{
		Files: []protocol.FolderChangeItem{{Path: "docs/notes.md", Kind: "modified", Insertions: 1}},
	}, "worker"); workerWarn != "" {
		t.Fatalf("expected empty warning for worker role, got %q", workerWarn)
	}
}
