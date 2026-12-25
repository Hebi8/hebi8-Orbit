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
	anatomy, violations := buildDeliveryAnatomyFromStats(stats, []string{"internal/hub/**"})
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
}
