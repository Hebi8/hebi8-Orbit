//go:build !windows

package main

import (
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The fake binaries run in their own process groups and never touch a user's workspace.
func installTestCore(t *testing.T) (string, *RuntimeManager) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("ORBIT_TEST_EXECUTABLE", os.Args[0])
	t.Setenv("ORBIT_HUB_URL", "")
	binDir := filepath.Join(dir, ".local", "bin")
	if err := os.MkdirAll(binDir, 0o700); err != nil {
		t.Fatal(err)
	}
	script := `#!/bin/sh
name=$(basename "$0")
if [ "$1" = "--version" ]; then
  echo "$name" >> "$HOME/probes"
  echo "$name 0.3.6 (test)"
  exit 0
fi
if [ "$name" = h8o-hub ]; then
  "$ORBIT_TEST_EXECUTABLE" -test.run='^TestManagedHubHelper$'
else
  sleep 60
fi
exit $?
`
	for _, name := range []string{"h8o-hub", "h8o-runner"} {
		path := filepath.Join(binDir, name)
		if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
		if got, err := LocateBinary(name); err != nil || got != path {
			t.Fatalf("test binary was not selected: %s, %v", got, err)
		}
	}
	m := NewRuntimeManager(dir)
	t.Cleanup(func() {
		if err := m.ManageCore(dir, "stop"); err != nil {
			t.Error(err)
		}
	})
	return dir, m
}

func TestManagedHubHelper(t *testing.T) {
	addr := os.Getenv("ORBIT_TEST_HUB_ADDR")
	if addr == "" {
		return
	}
	t.Fatal(http.ListenAndServe(addr, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, `{"ok":true,"service":"hebi8-orbit-hub"}`)
	})))
}

func TestManagedBinaryVersionCache(t *testing.T) {
	dir, _ := installTestCore(t)
	bin, _ := LocateBinary("h8o-runner")
	for range 2 {
		if v := probeBinaryVersion(bin); v != "0.3.6" {
			t.Fatalf("unexpected version %q", v)
		}
	}
	if calls, _ := os.ReadFile(filepath.Join(dir, "probes")); string(calls) != "h8o-runner\n" {
		t.Fatalf("unexpected probe log %q", calls)
	}
	if err := os.WriteFile(bin, []byte("#!/bin/sh\necho 'h8o-runner 0.3.7 (test)'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	if v := probeBinaryVersion(bin); v != "0.3.7" {
		t.Fatalf("changed binary reused version %q", v)
	}
}

func TestManagedRunnerAlignment(t *testing.T) {
	for _, mode := range []string{"local", "remote"} {
		t.Run(mode, func(t *testing.T) {
			dir, m := installTestCore(t)
			data, err := os.MkdirTemp("", "runner-")
			if err != nil {
				t.Fatal(err)
			}
			defer os.RemoveAll(data)
			if err := os.WriteFile(filepath.Join(dir, "runner.yaml"), []byte("machineId: mac-node\ndataDir: "+data+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			name := "h8o-runner-" + mode
			ensure := func() managedPID {
				t.Helper()
				var err error
				if mode == "local" {
					err = m.ensureLocalRunner(dir, data, "mac-node")
				} else {
					err = m.EnsureRemoteRunnerDir(dir)
				}
				if err != nil {
					t.Fatal(err)
				}
				rec, err := m.readPID(name)
				if err != nil || rec.Version != "0.3.6" || !m.hasManaged(name) {
					t.Fatalf("expected a current runner: %+v %v", rec, err)
				}
				return rec
			}
			current := ensure()
			sock, err := net.Listen("unix", filepath.Join(data, "runner-mac-node.sock"))
			if err != nil {
				t.Fatal(err)
			}
			defer sock.Close()
			for _, version := range []string{"0.3.5", ""} {
				if err := m.recordPID(name, current.PID, version); err != nil {
					t.Fatal(err)
				}
				next := ensure()
				if old, _ := processIdentity(current.PID); old == current.Identity || next.PID == current.PID {
					t.Fatalf("old runner %d survived version change", current.PID)
				}
				if got := ensure(); got != next {
					t.Fatal("runner was restarted despite matching versions")
				}
				current = next
			}
		})
	}
}

func TestManagedHubAlignmentPrecedesHealthCheck(t *testing.T) {
	dir, m := installTestCore(t)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := listener.Addr().String()
	listener.Close()
	t.Setenv("ORBIT_TEST_HUB_ADDR", addr)
	if _, err := bootstrapLocalConfig(dir, dir, "mac-node", addr); err != nil {
		t.Fatal(err)
	}
	start := func(wantAttached bool) managedPID {
		t.Helper()
		url, _, attached, err := m.StartOrAttachLocal(t.Context(), dir)
		if err != nil || attached != wantAttached || !isOrbitHealthOK(t.Context(), url) {
			t.Fatalf("start or attach: %s attached=%v, err=%v", url, attached, err)
		}
		rec, err := m.readPID("h8o-hub")
		if err != nil || rec.Version != "0.3.6" {
			t.Fatalf("missing managed Hub version: %+v %v", rec, err)
		}
		return rec
	}
	old := start(false)
	if err := m.recordPID("h8o-hub", old.PID, "0.3.5"); err != nil {
		t.Fatal(err)
	}
	next := start(false)
	if next.PID == old.PID || start(true) != next {
		t.Fatal("expected exactly one Hub replacement")
	}
	if err := m.stopManaged("h8o-hub"); err != nil {
		t.Fatal(err)
	}

	// An external Hub serves the same health response without a desktop PID file.
	external, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer external.Close()
	server := &http.Server{ReadHeaderTimeout: time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, `{"ok":true,"service":"hebi8-orbit-hub"}`)
	})}
	go server.Serve(external)
	defer server.Close()
	if _, err := bootstrapLocalConfig(dir, dir, "mac-node", external.Addr().String()); err != nil {
		t.Fatal(err)
	}
	url, _, attached, err := m.StartOrAttachLocal(t.Context(), dir)
	if err != nil || !attached || !strings.HasSuffix(url, external.Addr().String()) || m.hasManaged("h8o-hub") {
		t.Fatalf("unexpected external Hub ownership: %s attached=%v, err=%v", url, attached, err)
	}
}
