//go:build !windows

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/updater"
)

func TestBuildDesktopChildEnvStripsMallocStackLogging(t *testing.T) {
	t.Setenv("MallocStackLogging", "1")
	t.Setenv("MallocStackLoggingNoCompact", "1")
	t.Setenv("MallocStackLoggingDirectory", "/tmp/malloc-logs")
	t.Setenv("ORBIT_KEEP_ENV", "yes")

	env := buildDesktopChildEnv("/opt/orbit/bin")
	foundKeep := false
	foundPath := false
	for _, kv := range env {
		key, val, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(key, "MallocStackLogging") {
			t.Fatalf("buildDesktopChildEnv leaked %q", kv)
		}
		if key == "ORBIT_KEEP_ENV" && val == "yes" {
			foundKeep = true
		}
		if key == "PATH" && strings.HasPrefix(val, "/opt/orbit/bin"+string(os.PathListSeparator)) {
			foundPath = true
		}
	}
	if !foundKeep || !foundPath {
		t.Fatalf("expected ORBIT_KEEP_ENV=%v and PATH prefix=%v", foundKeep, foundPath)
	}
}

func TestPickNewerDesktopBinaryPrefersNewerVersionAndMtime(t *testing.T) {
	dir := t.TempDir()
	writeFake := func(name, ver string, mod time.Time) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte("#!/bin/sh\necho 'h8o-runner "+ver+" (test)'\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, mod, mod); err != nil {
			t.Fatal(err)
		}
		return p
	}
	tOld := time.Now().Add(-2 * time.Hour).Truncate(time.Second)
	tNew := time.Now().Add(-1 * time.Hour).Truncate(time.Second)

	appBin := writeFake("app-runner", "v0.3.22", tOld)
	localBin := writeFake("local-runner", "v0.3.22-8-gabcdef1", tOld)
	got, ok := updater.SelectNewerBinary([]string{appBin, localBin}, probeBinaryVersion)
	if !ok || got != localBin {
		t.Fatalf("expected newer ~/.local/bin runner %q over bundle %q, got (%q, %v)", localBin, appBin, got, ok)
	}

	appSame := writeFake("app-same", "v0.3.22-8-g1111111", tOld)
	localSame := writeFake("local-same", "v0.3.22-8-g2222222", tNew)
	got, ok = updater.SelectNewerBinary([]string{appSame, localSame}, probeBinaryVersion)
	if !ok || got != localSame {
		t.Fatalf("expected newer-mtime binary %q, got (%q, %v)", localSame, got, ok)
	}
}

func TestEnsureLocalRunnerSkipsWhenExternalSupervisorOrLockActive(t *testing.T) {
	t.Run("external_supervisor_active_skips_local_spawn", func(t *testing.T) {
		dir, m := installTestCore(t)
		data := t.TempDir()

		origFn := isExternalLocalRunnerSupervisedFn
		origWait := externalSupervisorSocketWait
		isExternalLocalRunnerSupervisedFn = func() bool { return true }
		externalSupervisorSocketWait = 20 * time.Millisecond
		t.Cleanup(func() {
			isExternalLocalRunnerSupervisedFn = origFn
			externalSupervisorSocketWait = origWait
		})

		if err := m.ensureLocalRunner(dir, data, "mac-node"); err != nil {
			t.Fatalf("ensureLocalRunner returned error under external supervisor: %v", err)
		}
		if m.hasManaged("h8o-runner-local") {
			t.Fatalf("expected Desktop not to spawn competing h8o-runner-local while external supervisor is active")
		}

		// Remote runner must still be managed independently even when local runner has an external supervisor.
		if err := os.WriteFile(filepath.Join(dir, "runner.yaml"), []byte("machineId: remote-node\ndataDir: "+data+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := m.EnsureRemoteRunnerDir(dir); err != nil {
			t.Fatalf("EnsureRemoteRunnerDir failed: %v", err)
		}
		if !m.hasManaged("h8o-runner-remote") {
			t.Fatalf("expected h8o-runner-remote to start independently of local supervisor")
		}
	})

	t.Run("held_runner_lock_skips_competing_spawn", func(t *testing.T) {
		dir, m := installTestCore(t)
		data := t.TempDir()

		origFn := isExternalLocalRunnerSupervisedFn
		isExternalLocalRunnerSupervisedFn = func() bool { return false }
		t.Cleanup(func() { isExternalLocalRunnerSupervisedFn = origFn })

		lock, err := protocol.AcquireFileLock(filepath.Join(data, "runner-mac-node.lock"))
		if err != nil {
			t.Fatal(err)
		}
		defer lock.Release()

		if err := m.ensureLocalRunner(dir, data, "mac-node"); err != nil {
			t.Fatalf("ensureLocalRunner returned error with held lock: %v", err)
		}
		if m.hasManaged("h8o-runner-local") {
			t.Fatalf("expected Desktop not to spawn competing h8o-runner-local while runner lock is held")
		}
	})
}
