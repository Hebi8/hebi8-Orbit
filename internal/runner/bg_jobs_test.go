package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	acp "github.com/coder/acp-go-sdk"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

type bgTestHubRecorder struct {
	mu                 sync.Mutex
	completes          []protocol.RunnerBgCompleteRequest
	acks               []protocol.RunnerBgAckRequest
	replays            []string
	events             []string
	completeStatusCode atomic.Int32
	ackStatusCode      atomic.Int32
	onCompleteHook     func(r *http.Request)
	onAckHook          func(r *http.Request)
	down               atomic.Bool
	srv                *httptest.Server
}

func newBgTestHubRecorder(t *testing.T) *bgTestHubRecorder {
	t.Helper()
	rec := &bgTestHubRecorder{}
	rec.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if rec.down.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":"hub unavailable"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/runner/bg/complete":
			rec.mu.Lock()
			hook := rec.onCompleteHook
			rec.mu.Unlock()
			if hook != nil {
				hook(r)
			}
			if st := int(rec.completeStatusCode.Load()); st != 0 && st != http.StatusOK {
				w.WriteHeader(st)
				_, _ = w.Write([]byte(`{"error":"injected complete error"}`))
				return
			}
			var req protocol.RunnerBgCompleteRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			rec.mu.Lock()
			rec.completes = append(rec.completes, req)
			rec.replays = append(rec.replays, r.Header.Get("X-Orbit-Spool-Replay"))
			rec.events = append(rec.events, "complete:"+req.JobID)
			rec.mu.Unlock()
			_ = json.NewEncoder(w).Encode(protocol.RunnerBgCompleteResponse{
				Delivered:   true,
				WakeAllowed: true,
				WakeCount:   1,
				MsgID:       "msg_" + req.JobID,
			})
		case "/api/runner/bg/ack":
			rec.mu.Lock()
			ackHook := rec.onAckHook
			rec.mu.Unlock()
			if ackHook != nil {
				ackHook(r)
			}
			if st := int(rec.ackStatusCode.Load()); st != 0 && st != http.StatusOK {
				w.WriteHeader(st)
				_, _ = w.Write([]byte(`{"error":"injected ack error"}`))
				return
			}
			var req protocol.RunnerBgAckRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			rec.mu.Lock()
			rec.acks = append(rec.acks, req)
			rec.events = append(rec.events, "ack:"+req.JobID)
			rec.mu.Unlock()
			_ = json.NewEncoder(w).Encode(protocol.RunnerBgAckResponse{MarkedRead: 1})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(rec.srv.Close)
	return rec
}

func (h *bgTestHubRecorder) waitCompletes(t *testing.T, want int, timeout time.Duration) []protocol.RunnerBgCompleteRequest {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		h.mu.Lock()
		n := len(h.completes)
		if n >= want {
			out := append([]protocol.RunnerBgCompleteRequest(nil), h.completes...)
			h.mu.Unlock()
			return out
		}
		h.mu.Unlock()
		time.Sleep(25 * time.Millisecond)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	t.Fatalf("timed out waiting for %d bg completions, got %d: %+v", want, len(h.completes), h.completes)
	return nil
}

func (h *bgTestHubRecorder) completeCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.completes)
}

func (h *bgTestHubRecorder) waitAcks(t *testing.T, want int, timeout time.Duration) []protocol.RunnerBgAckRequest {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		h.mu.Lock()
		if len(h.acks) >= want {
			out := append([]protocol.RunnerBgAckRequest(nil), h.acks...)
			h.mu.Unlock()
			return out
		}
		h.mu.Unlock()
		time.Sleep(25 * time.Millisecond)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	t.Fatalf("timed out waiting for %d bg acks, got %d", want, len(h.acks))
	return nil
}

func bgUnixClient(sockPath string) *http.Client {
	return &http.Client{
		Timeout: 15 * time.Second,
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, "unix", sockPath)
			},
		},
	}
}

func postBgSocket(t *testing.T, cli *http.Client, action string, body any) (int, []byte) {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, "http://orbit-runner/bg/"+action, bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := cli.Do(req)
	if err != nil {
		t.Fatalf("POST /bg/%s failed: %v", action, err)
	}
	defer resp.Body.Close()
	out, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, out
}

func waitFilePID(t *testing.T, path string, timeout time.Duration) int {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if raw, err := os.ReadFile(path); err == nil {
			if pid, pErr := strconv.Atoi(strings.TrimSpace(string(raw))); pErr == nil && pid > 0 {
				return pid
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for pid file %s", path)
	return 0
}

func isUnixProcessAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	return exec.Command("kill", "-0", strconv.Itoa(pid)).Run() == nil
}

func waitUnixProcessDead(t *testing.T, pid int, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if !isUnixProcessAlive(pid) {
			return
		}
		time.Sleep(30 * time.Millisecond)
	}
	t.Fatalf("expected process pid=%d to be terminated, still alive", pid)
}

func newBgTestSocketPath(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "h8obg*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return filepath.Join(dir, "r.sock")
}

func registerActiveTestAttempt(r *Runner, taskID, attemptID, worktreePath, mode string, projEnv map[string]string) *attemptContext {
	slot := &sessionSlot{
		wbSessionID:  "ses_" + attemptID,
		appliedMode:  mode,
		runtimeState: protocol.SessionLive,
	}
	att := &attemptContext{
		dispatch: protocol.AttemptDispatchFrame{
			AttemptID:     attemptID,
			TaskID:        taskID,
			ProjectID:     "demo-app",
			LeaseToken:    "lease_" + attemptID,
			WBSessionID:   slot.wbSessionID,
			DesiredConfig: map[string]string{"mode": mode},
			ProjectEnv:    projEnv,
		},
		slot:         slot,
		worktreePath: worktreePath,
		appliedMode:  mode,
		state:        protocol.AttemptRunning,
		doneCh:       make(chan struct{}),
	}
	r.mu.Lock()
	r.sessions[slot.wbSessionID] = slot
	r.attempts[attemptID] = att
	r.mu.Unlock()
	return att
}

func TestBgJobs_ProcessTreeKillTimeoutCancelAbortAndClose(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("unix shell grandchild process tree test")
	}

	ctx := context.Background()
	tmp := t.TempDir()
	wt := filepath.Join(tmp, "wt_1")
	if err := os.MkdirAll(wt, 0o755); err != nil {
		t.Fatal(err)
	}
	hubRec := newBgTestHubRecorder(t)
	sockPath := newBgTestSocketPath(t)

	r, err := New(ctx, Config{
		MachineID:             "hub-node",
		HubHTTPURL:            hubRec.srv.URL,
		BearerToken:           "runner-bg-tok",
		DataDir:               filepath.Join(tmp, "data"),
		SocketPath:            sockPath,
		DeliveryRetryInterval: 10 * time.Second,
		Driver:                &stubAdapterDriver{},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Start(ctx); err != nil {
		t.Fatal(err)
	}
	closed := false
	t.Cleanup(func() {
		if !closed {
			_ = r.Close(context.Background())
		}
	})

	registerActiveTestAttempt(r, "tsk_bg_1", "att_bg_1", wt, "default", nil)
	cli := bgUnixClient(sockPath)

	spawnGrandchild := func(tag string, timeoutSec int) (protocol.BgJobView, int) {
		t.Helper()
		pidFile := filepath.Join(wt, tag+".pid")
		script := fmt.Sprintf("sleep 60 & echo $! > %q; wait", pidFile)
		code, raw := postBgSocket(t, cli, "run", protocol.BgRunRequest{
			CWD:        wt,
			Command:    []string{"sh", "-c", script},
			Label:      tag,
			TimeoutSec: timeoutSec,
		})
		if code != http.StatusOK {
			t.Fatalf("POST /bg/run (%s) = %d: %s", tag, code, string(raw))
		}
		var runResp protocol.BgRunResponse
		if err := json.Unmarshal(raw, &runResp); err != nil {
			t.Fatal(err)
		}
		childPID := waitFilePID(t, pidFile, 3*time.Second)
		if !isUnixProcessAlive(childPID) {
			t.Fatalf("expected grandchild pid=%d (%s) to be alive", childPID, tag)
		}
		return runResp.Job, childPID
	}

	// 1. bg kill kills parent + grandchild and emits ZERO exit wakeup.
	jobKill, grandKill := spawnGrandchild("kill", 60)
	hb := r.buildHeartbeat(ctx)
	if len(hb.ActiveBgTaskIDs) != 1 || hb.ActiveBgTaskIDs[0] != "tsk_bg_1" {
		t.Fatalf("expected heartbeat activeBgTaskIds=[tsk_bg_1], got %v", hb.ActiveBgTaskIDs)
	}
	code, raw := postBgSocket(t, cli, "kill", protocol.BgKillRequest{CWD: wt, JobID: jobKill.JobID, Reason: "manual stop"})
	if code != http.StatusOK {
		t.Fatalf("POST /bg/kill = %d: %s", code, string(raw))
	}
	var killResp protocol.BgKillResponse
	_ = json.Unmarshal(raw, &killResp)
	if killResp.Job.State != protocol.BgJobKilled || killResp.AlreadyStopped {
		t.Fatalf("unexpected kill response: %+v", killResp)
	}
	waitUnixProcessDead(t, grandKill, 3*time.Second)
	time.Sleep(150 * time.Millisecond)
	if n := hubRec.completeCount(); n != 0 {
		t.Fatalf("expected 0 completions after bg kill, got %d", n)
	}

	// 2. Timeout kills parent + grandchild, transitions to timed_out, AND emits wakeup!
	jobTO, grandTO := spawnGrandchild("timeout", 1)
	waitUnixProcessDead(t, grandTO, 5*time.Second)
	completes := hubRec.waitCompletes(t, 1, 5*time.Second)
	if completes[0].JobID != jobTO.JobID || completes[0].State != protocol.BgJobTimedOut {
		t.Fatalf("expected timed_out completion for %s, got %+v", jobTO.JobID, completes[0])
	}
	if runes := utf8.RuneCountInString(completes[0].Summary); runes == 0 || runes >= 1200 {
		t.Fatalf("expected compact summary < 1200 runes, got %d", runes)
	}

	// 3. CancelTaskBgJobs (RunnerMsgBgCancelTask) kills parent + grandchild with zero wakeup.
	_, grandCancel := spawnGrandchild("cancel_frame", 60)
	if cancelled := r.CancelTaskBgJobs("tsk_bg_1", "bg.cancel_task"); cancelled != 1 {
		t.Fatalf("expected CancelTaskBgJobs to stop 1 job, got %d", cancelled)
	}
	waitUnixProcessDead(t, grandCancel, 3*time.Second)

	// 4. HubHeartbeatAckFrame.AbortBgTaskIDs kills parent + grandchild with zero wakeup.
	_, grandAbort := spawnGrandchild("hb_abort", 60)
	r.handleHubHeartbeatAck(protocol.HubHeartbeatAckFrame{
		Type:           protocol.RunnerMsgHeartbeatAck,
		AbortBgTaskIDs: []string{"tsk_bg_1"},
	})
	waitUnixProcessDead(t, grandAbort, 3*time.Second)

	// 5. Natural parent exit with grandchild inheriting stdout/stderr MUST NOT hang until timeout
	//    (must report exited exitCode=0, preserve output, and reap the grandchild immediately)!
	detachedPIDFile := filepath.Join(wt, "detached.pid")
	detachedScript := fmt.Sprintf("printf 'INHERITED_PIPE_OK\\n'; sleep 20 & echo $! > %q; exit 0", detachedPIDFile)
	code, raw = postBgSocket(t, cli, "run", protocol.BgRunRequest{
		CWD:        wt,
		Command:    []string{"sh", "-c", detachedScript},
		Label:      "inherited-pipe-grandchild",
		TimeoutSec: 2,
	})
	if code != http.StatusOK {
		t.Fatalf("POST /bg/run (detached) = %d: %s", code, string(raw))
	}
	detachedPID := waitFilePID(t, detachedPIDFile, 3*time.Second)
	completes = hubRec.waitCompletes(t, 2, 5*time.Second)
	if completes[1].State != protocol.BgJobExited || completes[1].ExitCode != 0 || !strings.Contains(completes[1].Summary, "INHERITED_PIPE_OK") {
		t.Fatalf("expected detached parent natural exitCode=0 with preserved stdout, got %+v", completes[1])
	}
	waitUnixProcessDead(t, detachedPID, 3*time.Second)

	// 6. Runner.Close() kills remaining running process tree cleanly with zero extra wakeup.
	_, grandClose := spawnGrandchild("runner_close", 60)
	closed = true
	if err := r.Close(context.Background()); err != nil {
		t.Fatalf("Runner.Close: %v", err)
	}
	waitUnixProcessDead(t, grandClose, 3*time.Second)
	time.Sleep(150 * time.Millisecond)
	if n := hubRec.completeCount(); n != 2 {
		t.Fatalf("expected only 2 completions (timeout + natural exit; 0 from kill/cancel/abort/close), got %d", n)
	}
}

func TestBgJobs_LogFloodCap16MiBAndTailRing(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("unix shell flood test")
	}

	ctx := context.Background()
	tmp := t.TempDir()
	wt := filepath.Join(tmp, "wt_flood")
	if err := os.MkdirAll(wt, 0o755); err != nil {
		t.Fatal(err)
	}
	hubRec := newBgTestHubRecorder(t)
	sockPath := newBgTestSocketPath(t)

	r, err := New(ctx, Config{
		MachineID:             "hub-node",
		HubHTTPURL:            hubRec.srv.URL,
		BearerToken:           "runner-bg-flood",
		DataDir:               filepath.Join(tmp, "data"),
		SocketPath:            sockPath,
		DeliveryRetryInterval: 10 * time.Second,
		Driver:                &stubAdapterDriver{},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close(context.Background()) })

	registerActiveTestAttempt(r, "tsk_flood", "att_flood", wt, "default", nil)
	cli := bgUnixClient(sockPath)

	// Emit 18 MiB of bytes followed by a distinct trailing sentinel line.
	const sentinel = "FINAL_SENTINEL_AFTER_18MIB"
	script := fmt.Sprintf(`dd if=/dev/zero bs=1048576 count=18 2>/dev/null | tr '\0' 'A'; printf '\n%s\n'`, sentinel)
	code, raw := postBgSocket(t, cli, "run", protocol.BgRunRequest{
		CWD:     wt,
		Command: []string{"sh", "-c", script},
		Label:   "18mib-flood",
	})
	if code != http.StatusOK {
		t.Fatalf("POST /bg/run = %d: %s", code, string(raw))
	}
	var runResp protocol.BgRunResponse
	_ = json.Unmarshal(raw, &runResp)

	// Log path MUST live under DataDir/bg/<taskId>/ and NEVER inside worktreePath.
	if strings.HasPrefix(canonicalWorktreeCheckPath(runResp.Job.LogPath), canonicalWorktreeCheckPath(wt)) {
		t.Fatalf("bg log file %s must NOT be created inside worktree %s", runResp.Job.LogPath, wt)
	}

	completes := hubRec.waitCompletes(t, 1, 15*time.Second)
	comp := completes[0]
	if comp.State != protocol.BgJobExited || comp.ExitCode != 0 {
		t.Fatalf("expected clean exitCode=0 after 18 MiB flood, got state=%s exit=%d", comp.State, comp.ExitCode)
	}
	if !comp.LogTruncated || comp.TotalBytes <= bgLogFileMaxBytes {
		t.Fatalf("expected logTruncated=true and totalBytes > 16 MiB, got truncated=%v total=%d", comp.LogTruncated, comp.TotalBytes)
	}
	if runes := utf8.RuneCountInString(comp.Summary); runes >= 1200 {
		t.Fatalf("summary exceeded 1200 runes: %d", runes)
	}
	if !strings.Contains(comp.Summary, sentinel) || !strings.Contains(comp.Summary, "log_truncated=true") {
		t.Fatalf("expected summary to contain sentinel & log_truncated=true, got:\n%s", comp.Summary)
	}

	fi, err := os.Stat(comp.LogPath)
	if err != nil {
		t.Fatalf("stat log file: %v", err)
	}
	if fi.Size() > bgLogFileMaxBytes {
		t.Fatalf("disk log file exceeded 16 MiB cap: %d > %d", fi.Size(), bgLogFileMaxBytes)
	}

	// Inspect via /bg/logs -> must return sentinel from memory tail ring AND fire async /api/runner/bg/ack!
	code, raw = postBgSocket(t, cli, "logs", protocol.BgLogsRequest{
		CWD:   wt,
		JobID: runResp.Job.JobID,
		Tail:  10,
	})
	if code != http.StatusOK {
		t.Fatalf("POST /bg/logs = %d: %s", code, string(raw))
	}
	var logsResp protocol.BgLogsResponse
	_ = json.Unmarshal(raw, &logsResp)
	if !logsResp.LogTruncated || !strings.Contains(logsResp.Content, sentinel) {
		t.Fatalf("expected truncated logs response containing %q, got %+v", sentinel, logsResp)
	}
	acks := hubRec.waitAcks(t, 1, 5*time.Second)
	if acks[0].JobID != runResp.Job.JobID || acks[0].TaskID != "tsk_flood" {
		t.Fatalf("unexpected bg ack payload: %+v", acks[0])
	}
}

func TestBgJobs_PermissionsCWDTaskSpoofEnvStripAndConcurrencyCap(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("unix shell env test")
	}

	ctx := context.Background()
	tmp := t.TempDir()
	wtA := filepath.Join(tmp, "wt_a")
	wtB := filepath.Join(tmp, "wt_b")
	wtPlan := filepath.Join(tmp, "wt_plan")
	outside := filepath.Join(tmp, "outside")
	for _, d := range []string{wtA, wtB, wtPlan, outside} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	hubRec := newBgTestHubRecorder(t)
	sockPath := newBgTestSocketPath(t)

	r, err := New(ctx, Config{
		MachineID:             "hub-node",
		HubHTTPURL:            hubRec.srv.URL,
		BearerToken:           "runner-bg-perm",
		DataDir:               filepath.Join(tmp, "data"),
		SocketPath:            sockPath,
		DeliveryRetryInterval: 10 * time.Second,
		Driver:                &stubAdapterDriver{},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close(context.Background()) })

	registerActiveTestAttempt(r, "tsk_a", "att_a", wtA, "default", map[string]string{
		"CUSTOM_BG_VAR":        "hello_env",
		"ORBIT_DELEGATE_TOKEN": "leaked_from_project_env",
	})
	registerActiveTestAttempt(r, "tsk_b", "att_b", wtB, "default", nil)
	registerActiveTestAttempt(r, "tsk_plan", "att_plan", wtPlan, "plan", nil)
	cli := bgUnixClient(sockPath)

	// 1. Read-only / plan mode forbids /bg/run and /bg/kill with 403, allows /bg/list with 200.
	if code, _ := postBgSocket(t, cli, "run", protocol.BgRunRequest{CWD: wtPlan, Command: []string{"echo", "nope"}}); code != http.StatusForbidden {
		t.Fatalf("expected 403 for /bg/run in plan mode, got %d", code)
	}
	if code, _ := postBgSocket(t, cli, "kill", protocol.BgKillRequest{CWD: wtPlan, JobID: "bg_any"}); code != http.StatusForbidden {
		t.Fatalf("expected 403 for /bg/kill in plan mode, got %d", code)
	}
	if code, _ := postBgSocket(t, cli, "list", protocol.BgListRequest{CWD: wtPlan}); code != http.StatusOK {
		t.Fatalf("expected 200 for /bg/list in plan mode, got %d", code)
	}

	// 2. Out-of-worktree CWD returns 403.
	if code, _ := postBgSocket(t, cli, "run", protocol.BgRunRequest{CWD: outside, TaskID: "tsk_a", Command: []string{"echo", "escape"}}); code != http.StatusForbidden {
		t.Fatalf("expected 403 for out-of-worktree CWD, got %d", code)
	}

	// 3. Cross-task spoofing (CWD in wtA with taskId=tsk_b) returns 403.
	if code, _ := postBgSocket(t, cli, "run", protocol.BgRunRequest{CWD: wtA, TaskID: "tsk_b", Command: []string{"echo", "spoof"}}); code != http.StatusForbidden {
		t.Fatalf("expected 403 for cross-task CWD/taskId mismatch, got %d", code)
	}

	// 4. Child environment strips ORBIT_DELEGATE_TOKEN while preserving ORBIT_RUNNER_SOCK and ProjectEnv.
	code, raw := postBgSocket(t, cli, "run", protocol.BgRunRequest{
		CWD:     wtA,
		Command: []string{"sh", "-c", `printf "TOK=%s|SOCK=%s|CUSTOM=%s\n" "$ORBIT_DELEGATE_TOKEN" "$ORBIT_RUNNER_SOCK" "$CUSTOM_BG_VAR"`},
	})
	if code != http.StatusOK {
		t.Fatalf("POST /bg/run env check = %d: %s", code, string(raw))
	}
	var envJob protocol.BgRunResponse
	_ = json.Unmarshal(raw, &envJob)
	hubRec.waitCompletes(t, 1, 5*time.Second)
	code, raw = postBgSocket(t, cli, "logs", protocol.BgLogsRequest{CWD: wtA, JobID: envJob.Job.JobID})
	if code != http.StatusOK {
		t.Fatalf("POST /bg/logs = %d: %s", code, string(raw))
	}
	var envLogs protocol.BgLogsResponse
	_ = json.Unmarshal(raw, &envLogs)
	if !strings.Contains(envLogs.Content, "TOK=|SOCK="+sockPath+"|CUSTOM=hello_env") {
		t.Fatalf("unexpected child env output: %q", envLogs.Content)
	}

	// Cross-task job read MUST be rejected with 403.
	if code, _ := postBgSocket(t, cli, "status", protocol.BgStatusRequest{CWD: wtB, JobID: envJob.Job.JobID}); code != http.StatusForbidden {
		t.Fatalf("expected 403 for cross-task /bg/status, got %d", code)
	}

	// 5. Empty worktreePath (e.g. waiting_resource before PrepareWorktree) MUST return 403 (never fall back to Runner CWD).
	attWaiting := registerActiveTestAttempt(r, "tsk_wait_res", "att_wait_res", "", "default", nil)
	attWaiting.mu.Lock()
	attWaiting.state = protocol.AttemptWaitingResource
	attWaiting.mu.Unlock()
	if code, _ := postBgSocket(t, cli, "run", protocol.BgRunRequest{TaskID: "tsk_wait_res", Command: []string{"pwd"}}); code != http.StatusForbidden {
		t.Fatalf("expected 403 for empty worktreePath on waiting_resource attempt, got %d", code)
	}

	// 6. Relative ProjectEnv.PATH (anchored at execCWD) MUST resolve bare commands without falling back
	//    to Runner host PATH, AND OrbitBinDir present at the tail of PATH MUST be deduplicated & prepended!
	wtProjPath := filepath.Join(tmp, "wt_proj_path")
	projBinDir := filepath.Join(wtProjPath, "proj_bin")
	orbitBinDir := filepath.Join(tmp, "orbit_bin")
	for _, d := range []string{projBinDir, orbitBinDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	projTool := filepath.Join(projBinDir, "orbit-proj-only-tool")
	if err := os.WriteFile(projTool, []byte("#!/bin/sh\nprintf 'PROJ_TOOL_OK|PATH=%s\\n' \"$PATH\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	orbitBin := filepath.Join(orbitBinDir, "h8o")
	if err := os.WriteFile(orbitBin, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	r.cfg.OrbitBinPath = orbitBin
	rawProjPath := strings.Join([]string{"./proj_bin", "/usr/bin", "/bin", orbitBinDir}, string(os.PathListSeparator))
	registerActiveTestAttempt(r, "tsk_proj_path", "att_proj_path", wtProjPath, "default", map[string]string{
		"PATH": rawProjPath,
	})
	code, raw = postBgSocket(t, cli, "run", protocol.BgRunRequest{
		CWD:     wtProjPath,
		Command: []string{"orbit-proj-only-tool"},
	})
	if code != http.StatusOK {
		t.Fatalf("expected 200 executing bare command from relative ProjectEnv.PATH, got %d: %s", code, string(raw))
	}
	var projPathJob protocol.BgRunResponse
	_ = json.Unmarshal(raw, &projPathJob)
	hubRec.waitCompletes(t, 2, 5*time.Second)
	code, raw = postBgSocket(t, cli, "logs", protocol.BgLogsRequest{CWD: wtProjPath, JobID: projPathJob.Job.JobID})
	if code != http.StatusOK {
		t.Fatalf("POST /bg/logs proj tool = %d: %s", code, string(raw))
	}
	var projLogs protocol.BgLogsResponse
	_ = json.Unmarshal(raw, &projLogs)
	wantDedupPath := strings.Join([]string{orbitBinDir, "./proj_bin", "/usr/bin", "/bin"}, string(os.PathListSeparator))
	if !strings.Contains(projLogs.Content, "PROJ_TOOL_OK|PATH="+wantDedupPath) {
		t.Fatalf("expected OrbitBinDir deduplicated and prepended ahead of relative ProjectEnv.PATH (want %q), got %q", wantDedupPath, projLogs.Content)
	}
	// Command missing from session PATH MUST fail with 400 (no silent fallback to Runner host PATH).
	registerActiveTestAttempt(r, "tsk_min_path", "att_min_path", wtProjPath, "default", map[string]string{
		"PATH": "./proj_bin",
	})
	if code, _ := postBgSocket(t, cli, "run", protocol.BgRunRequest{
		CWD:     wtProjPath,
		TaskID:  "tsk_min_path",
		Command: []string{"uname"},
	}); code != http.StatusBadRequest {
		t.Fatalf("expected 400 when command is absent from session PATH, got %d", code)
	}

	// 7. Per-task concurrency cap (4 allowed, 5th returns 429).
	for i := 0; i < 4; i++ {
		c, b := postBgSocket(t, cli, "run", protocol.BgRunRequest{CWD: wtB, Command: []string{"sleep", "30"}})
		if c != http.StatusOK {
			t.Fatalf("job #%d failed (%d): %s", i+1, c, string(b))
		}
	}
	if c, _ := postBgSocket(t, cli, "run", protocol.BgRunRequest{CWD: wtB, Command: []string{"sleep", "30"}}); c != http.StatusTooManyRequests {
		t.Fatalf("expected 429 on 5th concurrent job, got %d", c)
	}
	r.CancelTaskBgJobs("tsk_b", "cleanup")
}

func TestBgJobs_OfflineBusSpoolReplay(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("unix shell test")
	}

	ctx := context.Background()
	tmp := t.TempDir()
	wt := filepath.Join(tmp, "wt_spool")
	if err := os.MkdirAll(wt, 0o755); err != nil {
		t.Fatal(err)
	}
	hubRec := newBgTestHubRecorder(t)
	hubRec.down.Store(true)
	sockPath := newBgTestSocketPath(t)

	r, err := New(ctx, Config{
		MachineID:             "hub-node",
		HubHTTPURL:            hubRec.srv.URL,
		BearerToken:           "runner-bg-spool",
		DataDir:               filepath.Join(tmp, "data"),
		SocketPath:            sockPath,
		DeliveryRetryInterval: 10 * time.Second,
		Driver:                &stubAdapterDriver{},
	})
	if err != nil {
		t.Fatal(err)
	}
	r.busSpoolRetryBackoffs = []time.Duration{10 * time.Millisecond}
	if err := r.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close(context.Background()) })

	registerActiveTestAttempt(r, "tsk_sp_bg", "att_sp_bg", wt, "default", nil)
	cli := bgUnixClient(sockPath)

	code, raw := postBgSocket(t, cli, "run", protocol.BgRunRequest{
		CWD:     wt,
		Command: []string{"sh", "-c", "echo spooled-output"},
	})
	if code != http.StatusOK {
		t.Fatalf("POST /bg/run = %d: %s", code, string(raw))
	}
	var runResp protocol.BgRunResponse
	_ = json.Unmarshal(raw, &runResp)

	// Wait until failure falls back into bus_spool.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cnt, _ := r.outbox.CountBusSpool(ctx); cnt == 1 {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if cnt, _ := r.outbox.CountBusSpool(ctx); cnt != 1 {
		t.Fatalf("expected 1 spooled bg-complete item while Hub is down, got %d", cnt)
	}

	// Bring Hub back online and drain bus_spool.
	hubRec.down.Store(false)
	if err := r.DrainBusSpoolOnce(ctx); err != nil {
		t.Fatalf("DrainBusSpoolOnce: %v", err)
	}
	if cnt, _ := r.outbox.CountBusSpool(ctx); cnt != 0 {
		t.Fatalf("expected 0 remaining bus_spool items after drain, got %d", cnt)
	}
	completes := hubRec.waitCompletes(t, 1, 3*time.Second)
	if completes[0].JobID != runResp.Job.JobID || !strings.Contains(completes[0].Summary, "spooled-output") {
		t.Fatalf("unexpected replayed bg completion: %+v", completes[0])
	}
	hubRec.mu.Lock()
	replayHdr := hubRec.replays[0]
	hubRec.mu.Unlock()
	if replayHdr != "1" {
		t.Fatalf("expected X-Orbit-Spool-Replay=1 on drained item, got %q", replayHdr)
	}

	// 2. Initial HTTP 500 on /api/runner/bg/complete MUST also spool to bus_spool (never drop ticket!).
	hubRec.completeStatusCode.Store(http.StatusInternalServerError)
	code, raw = postBgSocket(t, cli, "run", protocol.BgRunRequest{
		CWD:     wt,
		Command: []string{"sh", "-c", "echo http-500-spooled"},
	})
	if code != http.StatusOK {
		t.Fatalf("POST /bg/run (500) = %d: %s", code, string(raw))
	}
	var run500 protocol.BgRunResponse
	_ = json.Unmarshal(raw, &run500)

	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cnt, _ := r.outbox.CountBusSpool(ctx); cnt == 1 {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if cnt, _ := r.outbox.CountBusSpool(ctx); cnt != 1 {
		t.Fatalf("expected HTTP 500 initial completion to spool into bus_spool, got count=%d", cnt)
	}

	// 3. Serialize paused in-flight bus_spool replay with /bg/status ACK:
	//    Even if /bg/status runs while the dequeued bg-complete HTTP replay is paused in-flight,
	//    bg-ack MUST wait via busSpoolMu and land STRICTLY AFTER bg-complete (never ack-before-complete!).
	//    Also inject transient 503 on bg-ack -> spools bg-ack -> replays cleanly on DrainBusSpoolOnce!
	replayEntered := make(chan struct{}, 1)
	releaseReplay := make(chan struct{})
	hubRec.mu.Lock()
	hubRec.onCompleteHook = func(req *http.Request) {
		if req.Header.Get("X-Orbit-Spool-Replay") == "1" {
			select {
			case replayEntered <- struct{}{}:
			default:
			}
			<-releaseReplay
		}
	}
	hubRec.mu.Unlock()
	hubRec.completeStatusCode.Store(http.StatusOK)
	hubRec.ackStatusCode.Store(http.StatusServiceUnavailable)

	drainDone := make(chan error, 1)
	go func() { drainDone <- r.DrainBusSpoolOnce(ctx) }()
	select {
	case <-replayEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for paused bg-complete replay to enter Hub handler")
	}

	// Read terminal status while bg-complete replay is paused in-flight.
	code, raw = postBgSocket(t, cli, "status", protocol.BgStatusRequest{CWD: wt, JobID: run500.Job.JobID})
	if code != http.StatusOK {
		t.Fatalf("POST /bg/status during paused replay = %d: %s", code, string(raw))
	}
	// Release paused replay; bg-complete finishes FIRST, then bg-ack runs, hits 503, and spools bg-ack!
	close(releaseReplay)
	if err := <-drainDone; err != nil {
		t.Fatalf("DrainBusSpoolOnce paused replay: %v", err)
	}
	// Wait for the transient 503 bg-ack to be persisted in bus_spool, then restore 200 and drain!
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cnt, _ := r.outbox.CountBusSpool(ctx); cnt == 1 {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if cnt, _ := r.outbox.CountBusSpool(ctx); cnt != 1 {
		t.Fatalf("expected transient 503 bg-ack to spool into bus_spool, got count=%d", cnt)
	}
	hubRec.ackStatusCode.Store(http.StatusOK)
	if err := r.DrainBusSpoolOnce(ctx); err != nil {
		t.Fatalf("DrainBusSpoolOnce bg-ack: %v", err)
	}
	hubRec.waitAcks(t, 1, 3*time.Second)

	hubRec.mu.Lock()
	events := append([]string(nil), hubRec.events...)
	hubRec.mu.Unlock()
	compIdx, ackIdx := -1, -1
	for i, ev := range events {
		if ev == "complete:"+run500.Job.JobID {
			compIdx = i
		}
		if ev == "ack:"+run500.Job.JobID {
			ackIdx = i
		}
	}
	if compIdx < 0 || ackIdx < 0 || compIdx >= ackIdx {
		t.Fatalf("expected complete:%s strictly before ack:%s, got order %v", run500.Job.JobID, run500.Job.JobID, events)
	}
}

func TestBgJobs_IdleWorktreeModificationTriggersNextTurnAutoDelivery(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("unix shell test")
	}

	ctx := context.Background()
	repoDir, mirrorDir, baseSHA := initTestGitRepoAndMirror(t)
	dataDir := t.TempDir()
	hubRec := newBgTestHubRecorder(t)
	sockPath := newBgTestSocketPath(t)

	drv := &stubAdapterDriver{}
	r, err := New(ctx, Config{
		MachineID:             "hub-node",
		HubHTTPURL:            hubRec.srv.URL,
		BearerToken:           "runner-bg-wt",
		DataDir:               dataDir,
		SocketPath:            sockPath,
		DeliveryRetryInterval: 10 * time.Second,
		Driver:                drv,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close(context.Background()) })

	cli := bgUnixClient(sockPath)
	var capturedWT string
	turn := 0
	drv.onPrompt = func(pctx context.Context, _ acp.SessionId, wt, _ string) (acp.PromptResponse, error) {
		turn++
		capturedWT = wt
		if turn == 1 {
			// Start a bg job that writes a file AFTER Turn 1 ends while task is idle.
			code, raw := postBgSocket(t, cli, "run", protocol.BgRunRequest{
				CWD:     wt,
				Command: []string{"sh", "-c", "sleep 0.35 && printf 'generated-while-idle\n' > bg_artifact.txt"},
			})
			if code != http.StatusOK {
				t.Errorf("Turn 1 /bg/run = %d: %s", code, string(raw))
			}
			return acp.PromptResponse{StopReason: acp.StopReasonEndTurn}, nil
		}
		// Turn 2: Pure read-only turn (no writes during Turn 2 itself).
		return acp.PromptResponse{StopReason: acp.StopReasonEndTurn}, nil
	}

	r.HandleDispatch(protocol.AttemptDispatchFrame{
		AttemptID:      "att_bg_wt_1",
		TaskID:         "tsk_bg_wt",
		ProjectID:      "proj_bg_wt",
		WBSessionID:    "ses_bg_wt",
		LeaseToken:     "tok_bg_wt_1",
		Adapter:        protocol.AdapterAgy,
		Isolation:      protocol.IsolationWorktree,
		RepoPath:       repoDir,
		MirrorBarePath: mirrorDir,
		BaseSHA:        baseSHA,
		Prompt:         "start bg build and sleep",
	})
	if err := r.WaitAttemptDone(ctx, "att_bg_wt_1"); err != nil {
		t.Fatalf("wait att_bg_wt_1: %v", err)
	}

	// Wait for the background job to finish modifying the worktree while idle.
	hubRec.waitCompletes(t, 1, 5*time.Second)
	if _, err := os.Stat(filepath.Join(capturedWT, "bg_artifact.txt")); err != nil {
		t.Fatalf("expected bg_artifact.txt written in worktree while idle: %v", err)
	}

	// Turn 2 reuses the worktree without making any new edits; auto-delivery MUST still package bg_artifact.txt!
	r.HandleDispatch(protocol.AttemptDispatchFrame{
		AttemptID:          "att_bg_wt_2",
		TaskID:             "tsk_bg_wt",
		ProjectID:          "proj_bg_wt",
		WBSessionID:        "ses_bg_wt",
		LeaseToken:         "tok_bg_wt_2",
		Adapter:            protocol.AdapterAgy,
		Isolation:          protocol.IsolationWorktree,
		RepoPath:           repoDir,
		MirrorBarePath:     mirrorDir,
		WorktreePath:       capturedWT,
		ExpectedSessionCWD: capturedWT,
		ReuseWorktree:      true,
		BaseSHA:            baseSHA,
		Prompt:             "bg job exited; summarize",
	})
	if err := r.WaitAttemptDone(ctx, "att_bg_wt_2"); err != nil {
		t.Fatalf("wait att_bg_wt_2: %v", err)
	}

	_, items, err := r.outbox.ReadUnacked(ctx, "att_bg_wt_2", 0, 100)
	if err != nil {
		t.Fatalf("read att_bg_wt_2 outbox: %v", err)
	}
	foundDelivery := false
	for _, it := range items {
		if it.FrameType == protocol.OutboxFrameDeliveryPublished {
			foundDelivery = true
		}
	}
	if !foundDelivery {
		t.Fatalf("expected Turn 2 end_turn to auto-package bg_artifact.txt modified while idle, got items: %+v", items)
	}
}

func TestBgJobs_PersistRecoveryAndShortSyncAck(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("unix process group recovery test")
	}

	ctx := context.Background()
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	wt := filepath.Join(tmp, "wt_persist")
	if err := os.MkdirAll(wt, 0o755); err != nil {
		t.Fatal(err)
	}

	hubRec := newBgTestHubRecorder(t)
	sock1 := newBgTestSocketPath(t)
	r1, err := New(ctx, Config{
		MachineID:             "hub-node",
		HubHTTPURL:            hubRec.srv.URL,
		BearerToken:           "runner-bg-persist",
		DataDir:               dataDir,
		SocketPath:            sock1,
		DeliveryRetryInterval: 10 * time.Second,
		Driver:                &stubAdapterDriver{},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := r1.Start(ctx); err != nil {
		t.Fatal(err)
	}
	registerActiveTestAttempt(r1, "tsk_persist", "att_persist_1", wt, "default", nil)
	cli1 := bgUnixClient(sock1)

	// 1. Run job1 (completed + acked via /bg/logs) and job2 (completed, NOT acked yet).
	code, raw := postBgSocket(t, cli1, "run", protocol.BgRunRequest{
		CWD: wt, Command: []string{"sh", "-c", "printf 'PERSISTED_JOB1_LINE\\n'"}, Label: "job1",
	})
	if code != http.StatusOK {
		t.Fatalf("POST /bg/run job1 = %d: %s", code, string(raw))
	}
	var run1 protocol.BgRunResponse
	_ = json.Unmarshal(raw, &run1)

	code, raw = postBgSocket(t, cli1, "run", protocol.BgRunRequest{
		CWD: wt, Command: []string{"sh", "-c", "printf 'PERSISTED_JOB2_LINE\\n'"}, Label: "job2",
	})
	if code != http.StatusOK {
		t.Fatalf("POST /bg/run job2 = %d: %s", code, string(raw))
	}
	var run2 protocol.BgRunResponse
	_ = json.Unmarshal(raw, &run2)

	hubRec.waitCompletes(t, 2, 5*time.Second)
	// Wait for job1 notifyDone to close before testing short sync ack on /bg/logs.
	r1.bgMgr.mu.Lock()
	j1 := r1.bgMgr.jobs[run1.Job.JobID]
	r1.bgMgr.mu.Unlock()
	select {
	case <-j1.notifyDone:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for job1 notifyDone")
	}

	// Short sync ack: delay Hub /api/runner/bg/ack by 60ms -> MUST complete BEFORE /bg/logs returns HTTP 200!
	hubRec.mu.Lock()
	hubRec.onAckHook = func(_ *http.Request) { time.Sleep(60 * time.Millisecond) }
	hubRec.mu.Unlock()
	code, raw = postBgSocket(t, cli1, "logs", protocol.BgLogsRequest{CWD: wt, JobID: run1.Job.JobID})
	if code != http.StatusOK {
		t.Fatalf("POST /bg/logs job1 = %d: %s", code, string(raw))
	}
	hubRec.mu.Lock()
	ackCountImmediately := len(hubRec.acks)
	hubRec.onAckHook = nil
	hubRec.mu.Unlock()
	if ackCountImmediately != 1 {
		t.Fatalf("expected sync bg-ack to complete before /bg/logs returned HTTP 200, got ackCount=%d", ackCountImmediately)
	}

	// Close Runner #1 cleanly.
	if err := r1.Close(context.Background()); err != nil {
		t.Fatalf("r1.Close: %v", err)
	}

	// 2. Table-driven orphan recovery verification: kill ONLY when PGID leader + start time + boot ID match;
	//    never signal unrelated/reused processes on mismatch (only mark killed).
	spawnOrphanProc := func(setPGID bool) (cmd *exec.Cmd, pid, pgid int) {
		t.Helper()
		cmd = exec.Command("sleep", "60")
		if setPGID {
			prepareManagedProcessTree(cmd)
		}
		if err := cmd.Start(); err != nil {
			t.Fatalf("start test proc (setPGID=%v): %v", setPGID, err)
		}
		pid = cmd.Process.Pid
		if setPGID {
			pgid = processGroupID(cmd)
		}
		t.Cleanup(func() {
			if setPGID && pgid > 1 {
				killProcessGroupByID(cmd, pgid)
			} else if cmd.Process != nil {
				_ = cmd.Process.Kill()
			}
		})
		go func() { _ = cmd.Wait() }()
		return cmd, pid, pgid
	}

	curBoot := currentBootID()
	type orphanCase struct {
		jobID        string
		setPGID      bool
		zeroPGID     bool
		usePIDAsPGID bool
		startedAt    int64
		bootID       string
		wantKilled   bool
		pid          int
	}
	orphanCases := []orphanCase{
		{
			jobID:      "bg_orphan_match",
			setPGID:    true,
			startedAt:  time.Now().UnixMilli(),
			bootID:     curBoot,
			wantKilled: true,
		},
		{
			jobID:      "bg_orphan_stale_start",
			setPGID:    true,
			startedAt:  time.Now().Add(-2 * time.Minute).UnixMilli(),
			bootID:     curBoot,
			wantKilled: false,
		},
		{
			jobID:      "bg_orphan_wrong_boot",
			setPGID:    true,
			startedAt:  time.Now().UnixMilli(),
			bootID:     "stale-prior-boot-id",
			wantKilled: false,
		},
		{
			jobID:        "bg_orphan_non_leader",
			setPGID:      false,
			usePIDAsPGID: true,
			startedAt:    time.Now().UnixMilli(),
			bootID:       curBoot,
			wantKilled:   false,
		},
		{
			jobID:      "bg_orphan_zero_pgid",
			setPGID:    true,
			zeroPGID:   true,
			startedAt:  time.Now().UnixMilli(),
			bootID:     curBoot,
			wantKilled: false,
		},
	}

	for i := range orphanCases {
		tc := &orphanCases[i]
		_, pid, pgid := spawnOrphanProc(tc.setPGID)
		tc.pid = pid
		recPGID := pgid
		if tc.usePIDAsPGID {
			recPGID = pid
		}
		if tc.zeroPGID {
			recPGID = 0
		}
		logPath := filepath.Join(dataDir, "bg", "tsk_persist", tc.jobID+".log")
		if err := os.WriteFile(logPath, []byte("ORPHAN_OUTPUT_"+tc.jobID+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		metaPath := filepath.Join(dataDir, "bg", "tsk_persist", tc.jobID+".json")
		if err := writeBgJobMetaAtomic(metaPath, persistedBgJob{
			JobID:      tc.jobID,
			TaskID:     "tsk_persist",
			AttemptID:  "att_persist_1",
			Label:      tc.jobID,
			Command:    []string{"sh", "-c", "sleep 60"},
			CWD:        wt,
			PID:        pid,
			PGID:       recPGID,
			BootID:     tc.bootID,
			StartedAt:  tc.startedAt,
			TimeoutSec: 60,
			State:      protocol.BgJobRunning,
			LogPath:    logPath,
		}); err != nil {
			t.Fatal(err)
		}
	}

	// 3. Start Runner #2 against the SAME DataDir: must reap ONLY the verified matching orphan
	//    and leave every mismatched process untouched while marking all persisted running jobs killed.
	sock2 := newBgTestSocketPath(t)
	r2, err := New(ctx, Config{
		MachineID:             "hub-node",
		HubHTTPURL:            hubRec.srv.URL,
		BearerToken:           "runner-bg-persist",
		DataDir:               dataDir,
		SocketPath:            sock2,
		DeliveryRetryInterval: 10 * time.Second,
		Driver:                &stubAdapterDriver{},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := r2.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r2.Close(context.Background()) })
	registerActiveTestAttempt(r2, "tsk_persist", "att_persist_2", wt, "default", nil)
	cli2 := bgUnixClient(sock2)

	for _, tc := range orphanCases {
		if tc.wantKilled {
			waitUnixProcessDead(t, tc.pid, 3*time.Second)
		} else if !isUnixProcessAlive(tc.pid) {
			t.Fatalf("case %s: mismatched process pid=%d was unexpectedly killed", tc.jobID, tc.pid)
		}
		code, raw = postBgSocket(t, cli2, "status", protocol.BgStatusRequest{CWD: wt, JobID: tc.jobID})
		if code != http.StatusOK {
			t.Fatalf("Runner #2 POST /bg/status %s = %d: %s", tc.jobID, code, string(raw))
		}
		var view protocol.BgJobView
		_ = json.Unmarshal(raw, &view)
		if view.State != protocol.BgJobKilled || !strings.Contains(view.Error, "runner restart") {
			t.Fatalf("case %s: expected killed on restart, got %+v", tc.jobID, view)
		}
	}

	code, raw = postBgSocket(t, cli2, "list", protocol.BgListRequest{CWD: wt})
	if code != http.StatusOK {
		t.Fatalf("Runner #2 POST /bg/list = %d: %s", code, string(raw))
	}
	var listResp protocol.BgListResponse
	_ = json.Unmarshal(raw, &listResp)
	if len(listResp.Jobs) != 2+len(orphanCases) {
		t.Fatalf("expected %d persisted jobs loaded across restart, got %d: %+v", 2+len(orphanCases), len(listResp.Jobs), listResp.Jobs)
	}

	// Completed job1 logs survive restart AND do not emit a duplicate bg-ack.
	code, raw = postBgSocket(t, cli2, "logs", protocol.BgLogsRequest{CWD: wt, JobID: run1.Job.JobID})
	if code != http.StatusOK {
		t.Fatalf("Runner #2 POST /bg/logs job1 = %d: %s", code, string(raw))
	}
	var logs1 protocol.BgLogsResponse
	_ = json.Unmarshal(raw, &logs1)
	if !strings.Contains(logs1.Content, "PERSISTED_JOB1_LINE") || logs1.TotalBytes == 0 {
		t.Fatalf("expected persisted job1 logs across restart, got %+v", logs1)
	}
	time.Sleep(80 * time.Millisecond)
	hubRec.mu.Lock()
	if len(hubRec.acks) != 1 {
		t.Fatalf("expected no duplicate bg-ack for already-acked job1, got %d", len(hubRec.acks))
	}
	hubRec.mu.Unlock()

	// Previously unacked job2: slow blocked Hub ack (>500ms) MUST time out bounded at ~500ms and fall back async!
	ackEntered := make(chan struct{}, 1)
	releaseAck := make(chan struct{})
	hubRec.mu.Lock()
	hubRec.onAckHook = func(_ *http.Request) {
		select {
		case ackEntered <- struct{}{}:
		default:
		}
		<-releaseAck
	}
	hubRec.mu.Unlock()

	start := time.Now()
	code, raw = postBgSocket(t, cli2, "status", protocol.BgStatusRequest{CWD: wt, JobID: run2.Job.JobID})
	elapsed := time.Since(start)
	if code != http.StatusOK {
		t.Fatalf("Runner #2 POST /bg/status job2 = %d: %s", code, string(raw))
	}
	if elapsed < 400*time.Millisecond || elapsed > 1500*time.Millisecond {
		t.Fatalf("expected bounded ~500ms sync ack fallback on slow Hub, took %v", elapsed)
	}
	select {
	case <-ackEntered:
	case <-time.After(time.Second):
		t.Fatal("expected async bg-ack request for unacked job2 to reach Hub")
	}
	close(releaseAck)
	hubRec.waitAcks(t, 2, 3*time.Second)
}
