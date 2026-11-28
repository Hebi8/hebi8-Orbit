package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func TestEnsureTempDirRepairsRemovedLauncherDirectory(t *testing.T) {
	base := t.TempDir()
	stale := filepath.Join(base, "com.apple.shortcuts.mac-helper")
	t.Setenv("TMPDIR", stale)
	got, err := ensureTempDir()
	if err != nil || got != base || os.Getenv("TMPDIR") != base {
		t.Fatalf("got %q, err %v", got, err)
	}
}

func TestInstallCLILinkPreservesExistingCommand(t *testing.T) {
	base := t.TempDir()
	exe := filepath.Join(base, "Contents", "MacOS", "h8o-client")
	bin := filepath.Join(base, "Contents", "Resources", "bin", "h8o")
	if err := os.MkdirAll(filepath.Dir(bin), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bin, []byte("cli"), 0o755); err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(base, "home")
	if err := installCLILink(exe, home); err != nil {
		t.Fatal(err)
	}
	if err := installCLILink(exe, home); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(home, ".local", "bin", "h8o")
	if target, err := os.Readlink(link); err != nil || target != bin {
		t.Fatalf("link %q, %v", target, err)
	}
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(link, []byte("other"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := installCLILink(exe, home); err == nil {
		t.Fatal("overwrote existing command")
	}
}

func TestCoreSurvivesLauncherAndNewManagerStopsOnlyOwnedProcess(t *testing.T) {
	const launcher = "ORBIT_TEST_LAUNCH_CORE"
	const sleeper = "ORBIT_TEST_SLEEP_CORE"
	if os.Getenv(sleeper) == "1" {
		time.Sleep(30 * time.Second)
		return
	}
	dir := os.Getenv(launcher)
	if dir != "" {
		mgr := NewRuntimeManager(dir)
		t.Setenv(sleeper, "1")
		if err := mgr.startManaged("h8o-hub", os.Args[0], []string{"-test.run=^TestCoreSurvivesLauncherAndNewManagerStopsOnlyOwnedProcess$"}, filepath.Join(dir, "logs", "hub")); err != nil {
			t.Fatal(err)
		}
		return
	}
	dir = t.TempDir()
	launch := exec.Command(os.Args[0], "-test.run=^TestCoreSurvivesLauncherAndNewManagerStopsOnlyOwnedProcess$")
	launch.Env = append(os.Environ(), launcher+"="+dir)
	if out, err := launch.CombinedOutput(); err != nil {
		t.Fatalf("%s: %v", out, err)
	}
	mgr := NewRuntimeManager(dir)
	t.Cleanup(func() { _ = mgr.stopManaged("h8o-hub") })
	if !mgr.hasManaged("h8o-hub") {
		t.Fatal("lost detached core when client exited")
	}
	path := filepath.Join(mgr.pidDir, "h8o-hub.pid")
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && fi.Mode().Perm() != 0600 {
		t.Fatalf("PID mode %v", fi.Mode())
	}
	rec, err := mgr.readPID("h8o-hub")
	if err != nil {
		t.Fatal(err)
	}
	stale := rec
	stale.Identity += "-different-start"
	if err := stopDetachedPID(stale); err != nil || !mgr.hasManaged("h8o-hub") {
		t.Fatal("stale PID killed a different process", err)
	}
	if err := mgr.manageLocalCore(dir, "stop"); err != nil {
		t.Fatal(err)
	}
	if current, _ := processIdentity(rec.PID); current == rec.Identity {
		t.Fatal("detached child still running")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("stopped core retains PID file", err)
	}
}

func TestInspectCLIStatusReadOnly(t *testing.T) {
	base := t.TempDir()
	home := filepath.Join(base, "home")
	exe := filepath.Join(base, "Contents", "MacOS", "h8o-client")
	bundledBin := filepath.Join(base, "Contents", "Resources", "bin", cliBinaryName())
	if err := os.MkdirAll(filepath.Dir(bundledBin), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bundledBin, []byte("cli"), 0o755); err != nil {
		t.Fatal(err)
	}

	st := inspectCLIStatus(exe, home, func(string) (string, error) { return "", os.ErrNotExist })
	if st.Installed || st.Path != "" || st.Bundled {
		t.Fatalf("expected uninstalled, got %+v", st)
	}
	if _, err := os.Stat(filepath.Join(home, ".local")); !os.IsNotExist(err) {
		t.Fatalf("inspectCLIStatus must not create directories, err=%v", err)
	}

	// Non-executable file on Unix must NOT be reported as installed.
	localBin := filepath.Join(home, ".local", "bin", cliBinaryName())
	if err := os.MkdirAll(filepath.Dir(localBin), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(localBin, []byte("not-exec"), 0o644); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		st = inspectCLIStatus(exe, home, func(string) (string, error) { return "", os.ErrNotExist })
		if st.Installed {
			t.Fatalf("non-executable file must not be treated as installed: %+v", st)
		}
	}

	// Independent executable in ~/.local/bin -> Installed=true, Bundled=false (do not mislabel client Version).
	if err := os.Chmod(localBin, 0o755); err != nil {
		t.Fatal(err)
	}
	st = inspectCLIStatus(exe, home, func(string) (string, error) { return "", os.ErrNotExist })
	if !st.Installed || st.Path != localBin || st.Bundled {
		t.Fatalf("expected standalone installed without Bundled=true, got %+v", st)
	}

	// Symlink to bundled CLI -> Installed=true, Bundled=true.
	if err := os.Remove(localBin); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(bundledBin, localBin); err != nil {
		t.Fatal(err)
	}
	st = inspectCLIStatus(exe, home, func(string) (string, error) { return "", os.ErrNotExist })
	if !st.Installed || st.Path != localBin || !st.Bundled {
		t.Fatalf("expected bundled installed at %q, got %+v", localBin, st)
	}
}

func TestDesktopLocalCoreAndCLIHelperEndpointsAuthAndState(t *testing.T) {
	hubOrigin := "https://orbit.example.ts.net"
	setupOrigin := "http://127.0.0.1:49999"
	getHub := func() string { return hubOrigin }

	state := LocalCoreHelperResponse{
		Running:       true,
		HubRunning:    true,
		RunnerRunning: true,
		CLIInstalled:  false,
		CLIVersion:    "0.3.1",
	}
	statusFn := func() LocalCoreHelperResponse { return state }

	statusHandler := newLocalCoreStatusHandler(getHub, setupOrigin, statusFn)
	var actions []string
	stopHandler := newLocalCoreActionHandler(getHub, setupOrigin, "stop", func(a string) error {
		actions = append(actions, a)
		state.Running = false
		state.HubRunning = false
		state.RunnerRunning = false
		return nil
	}, statusFn)
	startHandler := newLocalCoreActionHandler(getHub, setupOrigin, "start", func(a string) error {
		actions = append(actions, a)
		state.Running = true
		state.HubRunning = true
		state.RunnerRunning = true
		return nil
	}, statusFn)
	installHandler := newInstallCLIHandler(getHub, setupOrigin, func() error {
		state.CLIInstalled = true
		state.CLIPath = "/home/orbit/.local/bin/h8o"
		return nil
	}, statusFn)

	// 1. Disallowed origin is rejected on GET, OPTIONS, and POST endpoints
	for _, tc := range []struct {
		name    string
		method  string
		path    string
		handler http.HandlerFunc
		origin  string
		hdr     bool
	}{
		{"get-evil", http.MethodGet, "/api/local-core", statusHandler, "https://evil.example.com", true},
		{"get-empty", http.MethodGet, "/api/local-core", statusHandler, "", true},
		{"get-no-header", http.MethodGet, "/api/local-core", statusHandler, hubOrigin, false},
		{"opt-evil", http.MethodOptions, "/api/local-core/stop", stopHandler, "https://evil.example.com", false},
		{"stop-evil", http.MethodPost, "/api/local-core/stop", stopHandler, "https://evil.example.com", true},
		{"stop-no-header", http.MethodPost, "/api/local-core/stop", stopHandler, hubOrigin, false},
		{"start-no-header", http.MethodPost, "/api/local-core/start", startHandler, hubOrigin, false},
		{"cli-no-header", http.MethodPost, "/api/install-cli", installHandler, hubOrigin, false},
		{"cli-evil", http.MethodPost, "/api/install-cli", installHandler, "https://evil.example.com", true},
	} {
		req := httptest.NewRequest(tc.method, tc.path, nil)
		if tc.origin != "" {
			req.Header.Set("Origin", tc.origin)
		}
		if tc.hdr {
			req.Header.Set("X-Orbit-Request", "1")
		}
		rec := httptest.NewRecorder()
		tc.handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("%s: expected 403, got %d (%s)", tc.name, rec.Code, rec.Body.String())
		}
	}

	// 2. Valid preflight OPTIONS succeeds with CORS headers
	optReq := httptest.NewRequest(http.MethodOptions, "/api/local-core/stop", nil)
	optReq.Header.Set("Origin", hubOrigin)
	optRec := httptest.NewRecorder()
	stopHandler.ServeHTTP(optRec, optReq)
	if optRec.Code != http.StatusNoContent {
		t.Fatalf("OPTIONS expected 204, got %d", optRec.Code)
	}
	if got := optRec.Header().Get("Access-Control-Allow-Origin"); got != hubOrigin {
		t.Fatalf("unexpected ACAO: %q", got)
	}

	// 3. Valid GET /api/local-core returns real core & CLI status (requires Origin + X-Orbit-Request: 1)
	getReq := httptest.NewRequest(http.MethodGet, "/api/local-core", nil)
	getReq.Header.Set("Origin", hubOrigin)
	getReq.Header.Set("X-Orbit-Request", "1")
	getRec := httptest.NewRecorder()
	statusHandler.ServeHTTP(getRec, getReq)
	if getRec.Code != http.StatusOK {
		t.Fatalf("GET expected 200, got %d", getRec.Code)
	}
	var got LocalCoreHelperResponse
	if err := json.Unmarshal(getRec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if !got.Running || !got.HubRunning || !got.RunnerRunning || got.CLIInstalled {
		t.Fatalf("unexpected initial status: %+v", got)
	}

	// 4. Valid POST /api/local-core/stop -> stops core
	stopReq := httptest.NewRequest(http.MethodPost, "/api/local-core/stop", nil)
	stopReq.Header.Set("Origin", hubOrigin)
	stopReq.Header.Set("X-Orbit-Request", "1")
	stopRec := httptest.NewRecorder()
	stopHandler.ServeHTTP(stopRec, stopReq)
	if stopRec.Code != http.StatusOK {
		t.Fatalf("POST stop expected 200, got %d", stopRec.Code)
	}
	if err := json.Unmarshal(stopRec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Running || got.HubRunning || got.RunnerRunning {
		t.Fatalf("expected stopped status, got %+v", got)
	}

	// 5. Valid POST /api/local-core/start -> starts core
	startReq := httptest.NewRequest(http.MethodPost, "/api/local-core/start", nil)
	startReq.Header.Set("Origin", hubOrigin)
	startReq.Header.Set("X-Orbit-Request", "1")
	startRec := httptest.NewRecorder()
	startHandler.ServeHTTP(startRec, startReq)
	if startRec.Code != http.StatusOK {
		t.Fatalf("POST start expected 200, got %d", startRec.Code)
	}
	if err := json.Unmarshal(startRec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if !got.Running || !got.HubRunning || !got.RunnerRunning {
		t.Fatalf("expected running status, got %+v", got)
	}

	// 6. Valid POST /api/install-cli -> installs CLI
	cliReq := httptest.NewRequest(http.MethodPost, "/api/install-cli", nil)
	cliReq.Header.Set("Origin", hubOrigin)
	cliReq.Header.Set("X-Orbit-Request", "1")
	cliRec := httptest.NewRecorder()
	installHandler.ServeHTTP(cliRec, cliReq)
	if cliRec.Code != http.StatusOK {
		t.Fatalf("POST install-cli expected 200, got %d", cliRec.Code)
	}
	if err := json.Unmarshal(cliRec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if !got.CLIInstalled || got.CLIPath != "/home/orbit/.local/bin/h8o" {
		t.Fatalf("expected cli installed, got %+v", got)
	}
	if len(actions) != 2 || actions[0] != "stop" || actions[1] != "start" {
		t.Fatalf("unexpected actions: %v", actions)
	}
}
