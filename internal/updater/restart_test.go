package updater

import (
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"testing"
	"time"
)

func TestSanitizeChildEnvStripsMallocStackLogging(t *testing.T) {
	t.Parallel()
	in := []string{
		"PATH=/usr/local/bin:/usr/bin",
		"MallocStackLogging=1",
		"MallocStackLoggingNoCompact=1",
		"MallocStackLoggingDirectory=/tmp/logs",
		"MallocStackLoggingCustom=true",
		"HOME=/home/orbit",
		"ORBIT_CONFIG_DIR=/home/orbit/.config/hebi8-orbit",
	}
	got := SanitizeChildEnv(in)
	want := []string{
		"PATH=/usr/local/bin:/usr/bin",
		"HOME=/home/orbit",
		"ORBIT_CONFIG_DIR=/home/orbit/.config/hebi8-orbit",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("SanitizeChildEnv() = %#v, want %#v", got, want)
	}
}

func TestSelectNewerBinary(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeBin := func(name string, mod time.Time) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte("bin-"+name), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, mod, mod); err != nil {
			t.Fatal(err)
		}
		return p
	}
	tOld := time.Now().Add(-2 * time.Hour).Truncate(time.Second)
	tNew := time.Now().Add(-1 * time.Hour).Truncate(time.Second)

	bundled := writeBin("bundled", tOld)
	local := writeBin("local", tNew)
	sym := filepath.Join(dir, "bundled-link")
	if err := os.Symlink(bundled, sym); err != nil {
		t.Fatal(err)
	}

	// Single distinct candidate (with symlink dup) must return immediately without probing.
	probes := 0
	got, ok := SelectNewerBinary([]string{bundled, sym}, func(string) string {
		probes++
		return "v0.3.22"
	})
	if !ok || got != bundled || probes != 0 {
		t.Fatalf("single-candidate SelectNewerBinary = (%q, %v, probes=%d), want (%q, true, 0)", got, ok, probes, bundled)
	}

	cases := []struct {
		name     string
		versions map[string]string
		want     string
	}{
		{
			name:     "git_describe_ahead_wins",
			versions: map[string]string{bundled: "v0.3.22", local: "v0.3.22-14-gabcdef1"},
			want:     local,
		},
		{
			name:     "newer_bundled_semver_wins",
			versions: map[string]string{bundled: "v0.3.23", local: "v0.3.22-14-gabcdef1"},
			want:     bundled,
		},
		{
			name:     "same_version_newer_mtime_wins",
			versions: map[string]string{bundled: "v0.3.22-5-g1111111", local: "v0.3.22-5-g2222222"},
			want:     local,
		},
		{
			name:     "unparseable_preserves_priority",
			versions: map[string]string{bundled: "", local: ""},
			want:     bundled,
		},
		{
			name:     "valid_beats_unparseable",
			versions: map[string]string{bundled: "", local: "v0.3.22"},
			want:     local,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := SelectNewerBinary([]string{bundled, local}, func(p string) string {
				return tc.versions[p]
			})
			if !ok || got != tc.want {
				t.Fatalf("SelectNewerBinary = (%q, %v), want (%q, true)", got, ok, tc.want)
			}
		})
	}
}

func TestRestartUpdatedProcessSupervisedExitCodes(t *testing.T) {
	t.Run("systemd_returns_75", func(t *testing.T) {
		t.Setenv("INVOCATION_ID", "unit-123")
		t.Setenv("XPC_SERVICE_NAME", "")
		if code := RestartUpdatedProcess("", nil); code != SystemdRestartExitCode {
			t.Fatalf("systemd RestartUpdatedProcess() = %d, want %d", code, SystemdRestartExitCode)
		}
	})
	if runtime.GOOS == "darwin" {
		t.Run("launchagent_returns_75_for_successful_exit_false", func(t *testing.T) {
			t.Setenv("INVOCATION_ID", "")
			t.Setenv("XPC_SERVICE_NAME", "io.github.hebi8.h8o-runner")
			if code := RestartUpdatedProcess("", nil); code != SystemdRestartExitCode {
				t.Fatalf("launchagent RestartUpdatedProcess() = %d, want %d", code, SystemdRestartExitCode)
			}
		})
	}
}
