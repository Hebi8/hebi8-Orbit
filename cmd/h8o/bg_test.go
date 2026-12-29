package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

func TestBgCLI_SubcommandsAndCommandNormalization(t *testing.T) {
	ctx := context.Background()

	// 1. Missing ORBIT_RUNNER_SOCK returns a clear error.
	t.Setenv("ORBIT_RUNNER_SOCK", "")
	var out, errBuf bytes.Buffer
	if err := run(ctx, []string{"bg", "ls"}, &out, &errBuf); err == nil || !strings.Contains(err.Error(), "ORBIT_RUNNER_SOCK") {
		t.Fatalf("expected ORBIT_RUNNER_SOCK error, got err=%v", err)
	}

	// 2. Spin up a local Unix socket stub to test all `h8o bg` subcommands end-to-end.
	sockDir, err := os.MkdirTemp("", "h8obgcli*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sockPath := filepath.Join(sockDir, "r.sock")

	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	var mu sync.Mutex
	var lastRunReq protocol.BgRunRequest
	var lastLogsReq protocol.BgLogsRequest
	var lastKillReq protocol.BgKillRequest

	exitZero := 0
	stubJob := protocol.BgJobView{
		JobID:      "bg_01TESTJOB",
		TaskID:     "tsk_cli_1",
		AttemptID:  "att_cli_1",
		Label:      "unit-suite",
		Command:    []string{"go", "test", "-race", "./..."},
		CWD:        sockDir,
		State:      protocol.BgJobRunning,
		PID:        4242,
		DurationMs: 1250,
		TimeoutSec: 600,
		LogPath:    "/home/orbit/bg/tsk_cli_1/bg_01TESTJOB.log",
		TotalBytes: 128,
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/bg/run", func(w http.ResponseWriter, r *http.Request) {
		var req protocol.BgRunRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		mu.Lock()
		lastRunReq = req
		mu.Unlock()
		j := stubJob
		j.Command = req.Command
		j.Label = req.Label
		if req.TimeoutSec > 0 {
			j.TimeoutSec = req.TimeoutSec
		}
		_ = json.NewEncoder(w).Encode(protocol.BgRunResponse{Job: j})
	})
	mux.HandleFunc("/bg/list", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(protocol.BgListResponse{
			TaskID: "tsk_cli_1",
			Jobs:   []protocol.BgJobView{stubJob},
		})
	})
	mux.HandleFunc("/bg/status", func(w http.ResponseWriter, r *http.Request) {
		j := stubJob
		j.State = protocol.BgJobExited
		j.ExitCode = &exitZero
		_ = json.NewEncoder(w).Encode(j)
	})
	mux.HandleFunc("/bg/logs", func(w http.ResponseWriter, r *http.Request) {
		var req protocol.BgLogsRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		mu.Lock()
		lastLogsReq = req
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(protocol.BgLogsResponse{
			JobID:      req.JobID,
			TaskID:     "tsk_cli_1",
			State:      protocol.BgJobExited,
			LogPath:    stubJob.LogPath,
			TotalBytes: 42,
			TailLines:  req.Tail,
			Content:    "line 1\nline 2\n",
		})
	})
	mux.HandleFunc("/bg/kill", func(w http.ResponseWriter, r *http.Request) {
		var req protocol.BgKillRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		mu.Lock()
		lastKillReq = req
		mu.Unlock()
		j := stubJob
		j.State = protocol.BgJobKilled
		_ = json.NewEncoder(w).Encode(protocol.BgKillResponse{Job: j})
	})

	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })

	t.Setenv("ORBIT_RUNNER_SOCK", sockPath)
	t.Setenv("ORBIT_TASK_ID", "tsk_cli_1")

	// Direct argv with `--` preserves child flags like `-race`!
	out.Reset()
	errBuf.Reset()
	if err := run(ctx, []string{"bg", "run", "--timeout", "10m", "--label", "unit-suite", "--", "go", "test", "-race", "./..."}, &out, &errBuf); err != nil {
		t.Fatalf("bg run argv failed: %v (stderr=%s)", err, errBuf.String())
	}
	if !strings.Contains(out.String(), "bg_01TESTJOB") {
		t.Fatalf("expected job ID in output, got: %s", out.String())
	}
	mu.Lock()
	gotArgv := slices.Clone(lastRunReq.Command)
	gotTimeout := lastRunReq.TimeoutSec
	gotLabel := lastRunReq.Label
	mu.Unlock()
	if !slices.Equal(gotArgv, []string{"go", "test", "-race", "./..."}) || gotTimeout != 600 || gotLabel != "unit-suite" {
		t.Fatalf("unexpected run request: cmd=%v timeout=%d label=%q", gotArgv, gotTimeout, gotLabel)
	}

	// Single shell command string wraps cleanly into `sh -c` (or `cmd /C` on Windows).
	out.Reset()
	if err := run(ctx, []string{"bg", "run", "--json", "echo a && echo b"}, &out, &errBuf); err != nil {
		t.Fatalf("bg run shell string failed: %v", err)
	}
	mu.Lock()
	gotShell := slices.Clone(lastRunReq.Command)
	mu.Unlock()
	wantShell := []string{"sh", "-c", "echo a && echo b"}
	if runtime.GOOS == "windows" {
		wantShell = []string{"cmd", "/C", "echo a && echo b"}
	}
	if !slices.Equal(gotShell, wantShell) {
		t.Fatalf("expected shell-wrapped command %v, got %v", wantShell, gotShell)
	}

	// Timeout > 4h is rejected cleanly.
	if err := run(ctx, []string{"bg", "run", "--timeout", "5h", "--", "echo", "hi"}, &out, &errBuf); err == nil {
		t.Fatal("expected error for --timeout 5h > 4h cap")
	}

	// ls, status, logs --tail, kill aliases.
	out.Reset()
	if err := run(ctx, []string{"bg", "ls"}, &out, &errBuf); err != nil || !strings.Contains(out.String(), "bg_01TESTJOB") {
		t.Fatalf("bg ls failed: err=%v out=%s", err, out.String())
	}

	out.Reset()
	if err := run(ctx, []string{"bg", "status", "bg_01TESTJOB"}, &out, &errBuf); err != nil || !strings.Contains(out.String(), "[exited]") {
		t.Fatalf("bg status failed: err=%v out=%s", err, out.String())
	}

	out.Reset()
	if err := run(ctx, []string{"bg", "logs", "bg_01TESTJOB", "--tail", "25"}, &out, &errBuf); err != nil || !strings.Contains(out.String(), "line 2") {
		t.Fatalf("bg logs failed: err=%v out=%s", err, out.String())
	}
	mu.Lock()
	gotTail := lastLogsReq.Tail
	mu.Unlock()
	if gotTail != 25 {
		t.Fatalf("expected tail=25, got %d", gotTail)
	}

	out.Reset()
	if err := run(ctx, []string{"bg", "stop", "bg_01TESTJOB", "--reason", "done"}, &out, &errBuf); err != nil || !strings.Contains(out.String(), "Killed background job bg_01TESTJOB") {
		t.Fatalf("bg stop alias failed: err=%v out=%s", err, out.String())
	}
	mu.Lock()
	gotReason := lastKillReq.Reason
	mu.Unlock()
	if gotReason != "done" {
		t.Fatalf("expected reason='done', got %q", gotReason)
	}
}
