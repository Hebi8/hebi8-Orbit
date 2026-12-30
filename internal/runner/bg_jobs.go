package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/oklog/ulid/v2"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

const (
	bgDefaultMaxJobsPerTask = 4
	bgMaxTerminalPerTask    = 64
	bgDefaultTimeoutSec     = 30 * 60
	bgMaxTimeoutSec         = 4 * 60 * 60
	bgSyncAckWaitTimeout    = 500 * time.Millisecond
)

type bgJob struct {
	jobID, taskID, attemptID, label, cwd, logPath, bootID string
	command                                               []string
	startedAt                                     time.Time
	timeoutSec                                    int
	logWriter                                     *boundedBgLogWriter
	persistMu                                     sync.Mutex

	mu                                                              sync.Mutex
	state                                                           protocol.BgJobState
	pid, pgid                                                       int
	exitCode                                                        *int
	finishedAt                                                      *int64
	diskTotalBytes                                                  int64
	diskLogTruncated                                                bool
	errMsg, spooledID                                               string
	tree                                                            *managedProcessTree
	timedOut, killed, wakeSuppressed, notifyStarted, ackSent, acked bool
	waitDone, notifyDone, ackDone                                   chan struct{}
}

func (j *bgJob) logStats() (totalBytes int64, truncated bool, memTail string) {
	if j.logWriter != nil {
		return j.logWriter.snapshot()
	}
	j.mu.Lock()
	tb, tr := j.diskTotalBytes, j.diskLogTruncated
	j.mu.Unlock()
	if tb == 0 && j.logPath != "" {
		if fi, err := os.Stat(j.logPath); err == nil {
			tb = fi.Size()
		}
	}
	return tb, tr, ""
}

func (j *bgJob) isRunning() bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.state == protocol.BgJobRunning
}

func (j *bgJob) view() protocol.BgJobView {
	j.mu.Lock()
	state, pid, errMsg := j.state, j.pid, j.errMsg
	var exitCode *int
	if j.exitCode != nil {
		v := *j.exitCode
		exitCode = &v
	}
	var finishedAt *int64
	durMs := time.Since(j.startedAt).Milliseconds()
	if j.finishedAt != nil {
		v := *j.finishedAt
		finishedAt = &v
		durMs = v - j.startedAt.UnixMilli()
	}
	if durMs < 0 {
		durMs = 0
	}
	j.mu.Unlock()

	totalBytes, truncated, _ := j.logStats()
	return protocol.BgJobView{
		JobID: j.jobID, TaskID: j.taskID, AttemptID: j.attemptID, Label: j.label,
		Command: append([]string(nil), j.command...), CWD: j.cwd, State: state, PID: pid,
		ExitCode: exitCode, StartedAt: j.startedAt.UnixMilli(), FinishedAt: finishedAt,
		DurationMs: durMs, TimeoutSec: j.timeoutSec, LogPath: j.logPath,
		TotalBytes: totalBytes, LogTruncated: truncated, Error: errMsg,
	}
}

func (j *bgJob) suppressAndTerminate(reason string, wait bool) bool {
	j.mu.Lock()
	j.wakeSuppressed = true
	if j.state.IsTerminal() {
		j.mu.Unlock()
		return true
	}
	j.killed = true
	if r := strings.TrimSpace(reason); r != "" {
		j.errMsg = r
	} else if j.errMsg == "" {
		j.errMsg = "killed"
	}
	tree, waitDone := j.tree, j.waitDone
	j.mu.Unlock()

	if tree != nil {
		tree.Terminate()
	}
	if wait && waitDone != nil {
		timer := time.NewTimer(3 * time.Second)
		defer timer.Stop()
		select {
		case <-waitDone:
		case <-timer.C:
		}
	}
	return false
}

func (j *bgJob) markTimedOutAndTerminate() {
	j.mu.Lock()
	if j.state.IsTerminal() || j.killed || j.timedOut {
		j.mu.Unlock()
		return
	}
	j.timedOut = true
	j.errMsg = fmt.Sprintf("timed out after %ds", j.timeoutSec)
	tree := j.tree
	j.mu.Unlock()
	if tree != nil {
		tree.Terminate()
	}
}

// BgJobManager owns Runner-managed background process groups per task.
// Lock hierarchy is strictly m.mu -> job.mu -> logWriter.mu.
type BgJobManager struct {
	runner         *Runner
	maxJobsPerTask int

	mu                   sync.Mutex
	jobs                 map[string]*bgJob
	order                []string
	pendingWorktreeCheck map[string]bool
	wg                   sync.WaitGroup
}

func newBgJobManager(r *Runner) *BgJobManager {
	m := &BgJobManager{
		runner:               r,
		maxJobsPerTask:       bgDefaultMaxJobsPerTask,
		jobs:                 map[string]*bgJob{},
		pendingWorktreeCheck: map[string]bool{},
	}
	m.loadPersistedJobs()
	return m
}

// ActiveTaskIDs returns sorted, deduplicated taskIDs with >=1 running background job (nil if none).
func (m *BgJobManager) ActiveTaskIDs() []string {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []string
	for _, job := range m.jobs {
		if job.isRunning() {
			out = append(out, job.taskID)
		}
	}
	if len(out) == 0 {
		return nil
	}
	sort.Strings(out)
	return slices.Compact(out)
}

// ConsumePendingWorktreeCheck reports whether taskID ran a background command that may have
// modified its worktree outside a turn's preTurn..end_turn window, preserving the flag while
// other background jobs are still running for taskID.
func (m *BgJobManager) ConsumePendingWorktreeCheck(taskID string) bool {
	if m == nil || strings.TrimSpace(taskID) == "" {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.pendingWorktreeCheck[taskID] {
		return false
	}
	for _, job := range m.jobs {
		if job.taskID == taskID && job.isRunning() {
			return true
		}
	}
	delete(m.pendingWorktreeCheck, taskID)
	return true
}

// CancelTaskBgJobs suppresses wakeups and terminates all running background process groups for taskID.
func (m *BgJobManager) CancelTaskBgJobs(taskID, reason string) int {
	if taskID = strings.TrimSpace(taskID); m == nil || taskID == "" {
		return 0
	}
	if strings.TrimSpace(reason) == "" {
		reason = "task cancelled"
	}
	return m.cancelMatching(taskID, reason)
}

// CancelAll suppresses wakeups and terminates every running background process group.
func (m *BgJobManager) CancelAll(reason string) {
	if m != nil {
		if strings.TrimSpace(reason) == "" {
			reason = "runner shutting down"
		}
		m.cancelMatching("", reason)
	}
}

func (m *BgJobManager) cancelMatching(taskID, reason string) int {
	m.mu.Lock()
	var targets []*bgJob
	for _, job := range m.jobs {
		if job.isRunning() && (taskID == "" || job.taskID == taskID) {
			targets = append(targets, job)
		}
	}
	if taskID != "" {
		delete(m.pendingWorktreeCheck, taskID)
	}
	m.mu.Unlock()
	var wg sync.WaitGroup
	for _, job := range targets {
		wg.Add(1)
		go func(j *bgJob) {
			defer wg.Done()
			j.suppressAndTerminate(reason, true)
			m.persistJob(j)
		}(job)
	}
	wg.Wait()
	return len(targets)
}

// Wait waits for all background job supervisor and ack goroutines to exit (bounded).
func (m *BgJobManager) Wait() {
	if m == nil {
		return
	}
	done := make(chan struct{})
	go func() { m.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
	}
}

func (m *BgJobManager) hasRunningForTask(taskID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, job := range m.jobs {
		if job.taskID == taskID && job.isRunning() {
			return true
		}
	}
	return false
}

func (m *BgJobManager) pruneTerminalLocked(taskID string) []bgJobFileRef {
	var termIDs []string
	for _, id := range m.order {
		if job := m.jobs[id]; job != nil && job.taskID == taskID && !job.isRunning() {
			termIDs = append(termIDs, id)
		}
	}
	var dropped []bgJobFileRef
	if excess := len(termIDs) - bgMaxTerminalPerTask; excess > 0 {
		drop := make(map[string]bool, excess)
		for _, id := range termIDs[:excess] {
			if job := m.jobs[id]; job != nil {
				dropped = append(dropped, bgJobFileRef{
					metaPath: m.jobMetaPath(job.taskID, job.jobID),
					logPath:  job.logPath,
				})
			}
			delete(m.jobs, id)
			drop[id] = true
		}
		m.order = slices.DeleteFunc(m.order, func(id string) bool { return drop[id] })
	}
	return dropped
}

// CancelTaskBgJobs cancels all running background jobs owned by taskID on this Runner.
func (r *Runner) CancelTaskBgJobs(taskID, reason string) int {
	return r.bgMgr.CancelTaskBgJobs(taskID, reason)
}

type bgCallerContext struct {
	att          *attemptContext
	taskID       string
	attemptID    string
	worktreePath string
	execCWD      string
	projectEnv   map[string]string
}

func isPathWithinWorktree(target, worktree string) bool {
	if strings.TrimSpace(target) == "" || strings.TrimSpace(worktree) == "" {
		return false
	}
	cTarget := canonicalWorktreeCheckPath(target)
	cWT := canonicalWorktreeCheckPath(worktree)
	if cTarget == "" || cWT == "" {
		return false
	}
	if cTarget == cWT {
		return true
	}
	rel, err := filepath.Rel(cWT, cTarget)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

func findUniqueAttemptForTask(active []activeAttemptMatch, taskID string) (*activeAttemptMatch, error) {
	var matched *activeAttemptMatch
	for i := range active {
		if active[i].taskID == taskID {
			if matched != nil {
				return nil, fmt.Errorf("ambiguous active attempts for task %s", taskID)
			}
			matched = &active[i]
		}
	}
	if matched == nil {
		return nil, fmt.Errorf("no active attempt found for task %s", taskID)
	}
	return matched, nil
}

func (r *Runner) resolveBgCaller(rawCWD, rawTaskID string, writeAction bool, action string) (bgCallerContext, int, error) {
	reqCWD := strings.TrimSpace(rawCWD)
	reqTaskID := strings.TrimSpace(rawTaskID)
	if reqCWD == "" && reqTaskID == "" {
		return bgCallerContext{}, http.StatusForbidden, errors.New("cwd or taskId is required to identify active session")
	}

	active := r.snapshotActiveAttempts()
	if len(active) == 0 {
		return bgCallerContext{}, http.StatusForbidden, errors.New("no active session found for background job request")
	}

	var (
		matched *activeAttemptMatch
		err     error
	)
	switch {
	case reqCWD != "" && reqTaskID != "":
		matched, err = findUniqueAttemptForTask(active, reqTaskID)
		if err != nil {
			return bgCallerContext{}, http.StatusForbidden, err
		}
		if cwdMatch, ok := matchActiveAttemptByCWD(active, reqCWD); ok && cwdMatch.taskID != reqTaskID {
			return bgCallerContext{}, http.StatusForbidden, fmt.Errorf("working directory belongs to task %s, not %s", cwdMatch.taskID, reqTaskID)
		}
		if !isPathWithinWorktree(reqCWD, matched.wt) {
			return bgCallerContext{}, http.StatusForbidden, fmt.Errorf("cwd %q is outside active worktree for task %s", reqCWD, reqTaskID)
		}
	case reqCWD != "":
		var ok bool
		matched, ok = matchActiveAttemptByCWD(active, reqCWD)
		if !ok {
			return bgCallerContext{}, http.StatusForbidden, errors.New("could not uniquely identify active session from working directory; pass --task if multiple sessions share an in-place directory")
		}
		if !isPathWithinWorktree(reqCWD, matched.wt) {
			return bgCallerContext{}, http.StatusForbidden, fmt.Errorf("cwd %q is outside active worktree", reqCWD)
		}
	default:
		matched, err = findUniqueAttemptForTask(active, reqTaskID)
		if err != nil {
			return bgCallerContext{}, http.StatusForbidden, err
		}
	}

	att := matched.att
	att.mu.Lock()
	attActive := !att.finalized && slices.Contains(protocol.ActiveAttemptStates, att.state)
	if attActive {
		att.receivedOutputFrame = true
	}
	attMode, desiredMode := att.appliedMode, att.dispatch.DesiredConfig["mode"]
	worktreePath, taskID, attemptID, slot := att.worktreePath, att.dispatch.TaskID, att.dispatch.AttemptID, att.slot
	projEnv := maps.Clone(att.dispatch.ProjectEnv)
	att.mu.Unlock()

	if !attActive {
		return bgCallerContext{}, http.StatusUnauthorized, errors.New("session has no active attempt")
	}
	if r.checkAndMarkLeaseLost(att) {
		return bgCallerContext{}, http.StatusConflict, errors.New("attempt lease expired")
	}
	if strings.TrimSpace(worktreePath) == "" {
		return bgCallerContext{}, http.StatusForbidden, errors.New("active attempt worktree is not ready")
	}

	execCWD := reqCWD
	if execCWD == "" {
		execCWD = worktreePath
	}
	canonExec := canonicalWorktreeCheckPath(execCWD)
	if canonExec == "" || !isPathWithinWorktree(canonExec, worktreePath) {
		return bgCallerContext{}, http.StatusForbidden, fmt.Errorf("execution cwd %q is outside active worktree", execCWD)
	}

	effectiveMode := attMode
	if effectiveMode == "" && slot != nil {
		slot.mu.Lock()
		effectiveMode = slot.appliedMode
		slot.mu.Unlock()
	}
	if effectiveMode == "" {
		effectiveMode = desiredMode
	}
	if writeAction && isReadOnlySessionMode(effectiveMode) {
		return bgCallerContext{}, http.StatusForbidden, fmt.Errorf("bg %s is forbidden in %s mode", action, effectiveMode)
	}
	if writeAction {
		att.markNonReadOnlyTool()
	}

	return bgCallerContext{
		att: att, taskID: taskID, attemptID: attemptID,
		worktreePath: worktreePath, execCWD: canonExec, projectEnv: projEnv,
	}, http.StatusOK, nil
}

// HandleLocalBg serves POST /bg/{run,list,status,logs,kill} on ORBIT_RUNNER_SOCK.
func (r *Runner) HandleLocalBg(ctx context.Context, action string, rawBody []byte) (int, []byte, error) {
	if r.bgMgr == nil {
		return http.StatusNotImplemented, nil, errors.New("background job manager not initialized")
	}
	switch action {
	case "run":
		return r.handleBgRun(ctx, rawBody)
	case "list":
		return r.handleBgList(rawBody)
	case "status":
		return r.handleBgStatus(ctx, rawBody)
	case "logs":
		return r.handleBgLogs(ctx, rawBody)
	case "kill":
		return r.handleBgKill(rawBody)
	default:
		return http.StatusNotFound, nil, fmt.Errorf("unknown bg action %q", action)
	}
}

func marshalBgOK(v any) (int, []byte, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return http.StatusInternalServerError, nil, err
	}
	return http.StatusOK, b, nil
}

func (r *Runner) handleBgRun(_ context.Context, rawBody []byte) (int, []byte, error) {
	var req protocol.BgRunRequest
	if err := decodeStrictLocalDelegateJSON(rawBody, &req); err != nil {
		return http.StatusBadRequest, nil, fmt.Errorf("invalid bg run JSON: %w", err)
	}
	if len(req.Command) == 0 || strings.TrimSpace(req.Command[0]) == "" {
		return http.StatusBadRequest, nil, errors.New("command is required")
	}
	if req.TimeoutSec < 0 {
		return http.StatusBadRequest, nil, errors.New("timeoutSec must be non-negative")
	}
	caller, status, err := r.resolveBgCaller(req.CWD, req.TaskID, true, "run")
	if err != nil {
		return status, nil, err
	}
	if fi, statErr := os.Stat(caller.execCWD); statErr != nil || !fi.IsDir() {
		return http.StatusBadRequest, nil, fmt.Errorf("execution cwd does not exist or is not a directory: %s", caller.execCWD)
	}

	timeoutSec := req.TimeoutSec
	if timeoutSec == 0 {
		timeoutSec = bgDefaultTimeoutSec
	} else if timeoutSec > bgMaxTimeoutSec {
		timeoutSec = bgMaxTimeoutSec
	}

	m := r.bgMgr
	m.mu.Lock()
	runningCount := 0
	for _, j := range m.jobs {
		if j.taskID == caller.taskID && j.isRunning() {
			runningCount++
		}
	}
	if runningCount >= m.maxJobsPerTask {
		m.mu.Unlock()
		return http.StatusTooManyRequests, nil, fmt.Errorf("task %s already has %d running background jobs (limit %d)", caller.taskID, runningCount, m.maxJobsPerTask)
	}

	cmdCopy := append([]string(nil), req.Command...)
	childEnv := r.buildBgJobEnv(caller.projectEnv)
	resolvedExe, err := resolveBgExecutable(cmdCopy[0], caller.execCWD, lookupEnvVar(childEnv, "PATH"), lookupEnvVar(childEnv, "PATHEXT"))
	if err != nil {
		m.mu.Unlock()
		return http.StatusBadRequest, nil, fmt.Errorf("start background command: %w", err)
	}
	jobID := "bg_" + ulid.Make().String()
	logPath, err := r.bgLogPath(caller.taskID, jobID)
	if err != nil {
		m.mu.Unlock()
		return http.StatusInternalServerError, nil, err
	}
	logWriter, err := newBoundedBgLogWriter(logPath)
	if err != nil {
		m.mu.Unlock()
		return http.StatusInternalServerError, nil, err
	}
	pr, pw, err := os.Pipe()
	if err != nil {
		logWriter.Close()
		_ = os.Remove(logPath)
		m.mu.Unlock()
		return http.StatusInternalServerError, nil, fmt.Errorf("create bg output pipe: %w", err)
	}

	cmd := exec.Command(resolvedExe, cmdCopy[1:]...)
	cmd.Args[0] = cmdCopy[0]
	cmd.Dir = caller.execCWD
	cmd.Env = childEnv
	cmd.Stdout = pw
	cmd.Stderr = pw
	prepareManagedProcessTree(cmd)

	tree, err := startManagedProcessTree(cmd)
	_ = pw.Close()
	if err != nil {
		_ = pr.Close()
		logWriter.Close()
		_ = os.Remove(logPath)
		m.mu.Unlock()
		return http.StatusBadRequest, nil, fmt.Errorf("start background command: %w", err)
	}

	pid := 0
	if cmd.Process != nil {
		pid = cmd.Process.Pid
	}
	pgid := processGroupID(cmd)
	job := &bgJob{
		jobID: jobID, taskID: caller.taskID, attemptID: caller.attemptID,
		label: strings.TrimSpace(req.Label), command: cmdCopy, cwd: caller.execCWD,
		startedAt: time.Now(), timeoutSec: timeoutSec, logPath: logPath, bootID: currentBootID(),
		logWriter: logWriter, state: protocol.BgJobRunning, pid: pid, pgid: pgid, tree: tree,
		waitDone: make(chan struct{}), notifyDone: make(chan struct{}),
	}

	wasIdle := runningCount == 0
	m.jobs[jobID] = job
	m.order = append(m.order, jobID)
	m.pendingWorktreeCheck[caller.taskID] = true
	dropped := m.pruneTerminalLocked(caller.taskID)
	m.wg.Add(1)
	m.mu.Unlock()

	removeBgJobFiles(dropped)
	m.persistJob(job)
	go r.superviseBgJob(job, cmd, tree, pr)
	if wasIdle {
		r.wakeHeartbeat()
	}
	return marshalBgOK(protocol.BgRunResponse{Job: job.view()})
}

func (r *Runner) handleBgList(rawBody []byte) (int, []byte, error) {
	var req protocol.BgListRequest
	if err := decodeStrictLocalDelegateJSON(rawBody, &req); err != nil {
		return http.StatusBadRequest, nil, fmt.Errorf("invalid bg list JSON: %w", err)
	}
	caller, status, err := r.resolveBgCaller(req.CWD, req.TaskID, false, "list")
	if err != nil {
		return status, nil, err
	}
	m := r.bgMgr
	m.mu.Lock()
	var list []*bgJob
	for _, id := range m.order {
		if j := m.jobs[id]; j != nil && j.taskID == caller.taskID {
			list = append(list, j)
		}
	}
	m.mu.Unlock()

	views := make([]protocol.BgJobView, 0, len(list))
	for _, j := range list {
		views = append(views, j.view())
	}
	return marshalBgOK(protocol.BgListResponse{TaskID: caller.taskID, Jobs: views})
}

func (r *Runner) resolveJobForCaller(rawCWD, rawTaskID, rawJobID string, writeAction bool, action string) (bgCallerContext, *bgJob, int, error) {
	jobID := strings.TrimSpace(rawJobID)
	if jobID == "" {
		return bgCallerContext{}, nil, http.StatusBadRequest, errors.New("jobId is required")
	}
	caller, status, err := r.resolveBgCaller(rawCWD, rawTaskID, writeAction, action)
	if err != nil {
		return bgCallerContext{}, nil, status, err
	}
	r.bgMgr.mu.Lock()
	job := r.bgMgr.jobs[jobID]
	r.bgMgr.mu.Unlock()
	if job == nil {
		return bgCallerContext{}, nil, http.StatusNotFound, fmt.Errorf("background job %s not found", jobID)
	}
	if job.taskID != caller.taskID {
		return bgCallerContext{}, nil, http.StatusForbidden, fmt.Errorf("background job %s does not belong to task %s", jobID, caller.taskID)
	}
	return caller, job, http.StatusOK, nil
}

func (r *Runner) handleBgStatus(ctx context.Context, rawBody []byte) (int, []byte, error) {
	var req protocol.BgStatusRequest
	if err := decodeStrictLocalDelegateJSON(rawBody, &req); err != nil {
		return http.StatusBadRequest, nil, fmt.Errorf("invalid bg status JSON: %w", err)
	}
	caller, job, status, err := r.resolveJobForCaller(req.CWD, req.TaskID, req.JobID, false, "status")
	if err != nil {
		return status, nil, err
	}
	view := job.view()
	r.maybeScheduleBgJobAck(ctx, job, view.State, caller.taskID, caller.attemptID)
	return marshalBgOK(view)
}

func (r *Runner) handleBgLogs(ctx context.Context, rawBody []byte) (int, []byte, error) {
	var req protocol.BgLogsRequest
	if err := decodeStrictLocalDelegateJSON(rawBody, &req); err != nil {
		return http.StatusBadRequest, nil, fmt.Errorf("invalid bg logs JSON: %w", err)
	}
	caller, job, status, err := r.resolveJobForCaller(req.CWD, req.TaskID, req.JobID, false, "logs")
	if err != nil {
		return status, nil, err
	}

	tailLines := req.Tail
	if tailLines <= 0 {
		tailLines = bgDefaultLogTailLines
	} else if tailLines > bgMaxLogTailLines {
		tailLines = bgMaxLogTailLines
	}

	// Capture state BEFORE reading logs: terminal state is only committed after logWriter.Close(),
	// and gating ACK on this exact returned state prevents acking a job that exited right after we returned running.
	job.mu.Lock()
	state := job.state
	job.mu.Unlock()

	totalBytes, truncated, memTail := job.logStats()
	var content string
	if truncated && memTail != "" {
		content = takeLastLines(memTail, tailLines)
	} else if diskTail, readErr := readFileTailLines(job.logPath, tailLines); readErr == nil && (diskTail != "" || memTail == "") {
		content = diskTail
	} else {
		content = takeLastLines(memTail, tailLines)
	}

	r.maybeScheduleBgJobAck(ctx, job, state, caller.taskID, caller.attemptID)

	return marshalBgOK(protocol.BgLogsResponse{
		JobID: job.jobID, TaskID: job.taskID, State: state,
		LogPath: job.logPath, TotalBytes: totalBytes, LogTruncated: truncated,
		TailLines: tailLines, Content: content,
	})
}

func (r *Runner) handleBgKill(rawBody []byte) (int, []byte, error) {
	var req protocol.BgKillRequest
	if err := decodeStrictLocalDelegateJSON(rawBody, &req); err != nil {
		return http.StatusBadRequest, nil, fmt.Errorf("invalid bg kill JSON: %w", err)
	}
	_, job, status, err := r.resolveJobForCaller(req.CWD, req.TaskID, req.JobID, true, "kill")
	if err != nil {
		return status, nil, err
	}
	reason := strings.TrimSpace(req.Reason)
	if reason == "" {
		reason = "killed by h8o bg kill"
	}
	alreadyStopped := job.suppressAndTerminate(reason, true)
	r.bgMgr.persistJob(job)
	return marshalBgOK(protocol.BgKillResponse{Job: job.view(), AlreadyStopped: alreadyStopped})
}


func (r *Runner) bgBaseCtx() context.Context {
	if r.runCtx != nil {
		return r.runCtx
	}
	return context.Background()
}

func (r *Runner) superviseBgJob(job *bgJob, cmd *exec.Cmd, tree *managedProcessTree, pr *os.File) {
	defer r.bgMgr.wg.Done()
	defer close(job.notifyDone)

	pipeDone := make(chan struct{})
	go func() {
		defer close(pipeDone)
		_, _ = io.Copy(job.logWriter, pr)
		_ = pr.Close()
	}()

	baseCtx := r.bgBaseCtx()
	timeoutTimer := time.NewTimer(time.Duration(job.timeoutSec) * time.Second)
	watchDone := make(chan struct{})
	go func() {
		defer timeoutTimer.Stop()
		select {
		case <-watchDone:
			return
		case <-timeoutTimer.C:
			job.markTimedOutAndTerminate()
		case <-baseCtx.Done():
			job.suppressAndTerminate("runner shutting down", false)
		}
	}()

	waitErr := cmd.Wait()
	close(watchDone)
	// Reap remaining process group / Job Object members immediately on leader exit so grandchildren
	// inheriting stdout/stderr release the pipe write end without delaying natural completion.
	tree.Terminate()
	select {
	case <-pipeDone:
	case <-time.After(500 * time.Millisecond):
		_ = pr.Close()
		<-pipeDone
	}
	tree.Release()
	job.logWriter.Close()

	exitCode := 0
	if waitErr != nil {
		var exitErr *exec.ExitError
		if errors.As(waitErr, &exitErr) {
			exitCode = exitErr.ExitCode()
		} else {
			exitCode = -1
		}
	}
	finishedAt := time.Now().UnixMilli()

	job.mu.Lock()
	job.exitCode = &exitCode
	job.finishedAt = &finishedAt
	switch {
	case job.killed:
		job.state = protocol.BgJobKilled
	case job.timedOut:
		job.state = protocol.BgJobTimedOut
	default:
		job.state = protocol.BgJobExited
	}
	if waitErr != nil && job.errMsg == "" && job.state == protocol.BgJobExited && exitCode < 0 {
		job.errMsg = waitErr.Error()
	}
	finalState := job.state
	shouldNotify := !job.wakeSuppressed && finalState != protocol.BgJobKilled
	if shouldNotify {
		job.notifyStarted = true
	}
	close(job.waitDone)
	job.mu.Unlock()

	r.bgMgr.persistJob(job)
	if !r.bgMgr.hasRunningForTask(job.taskID) {
		r.wakeHeartbeat()
	}
	if shouldNotify {
		r.deliverBgJobCompletion(job, finalState, exitCode, finishedAt-job.startedAt.UnixMilli())
	}
}

func isTransientBgHubFailure(status int, err error) bool {
	if err != nil {
		return true
	}
	return status == http.StatusRequestTimeout || status == http.StatusTooManyRequests || status >= 500
}

func (r *Runner) deliverBgJobCompletion(job *bgJob, state protocol.BgJobState, exitCode int, durationMs int64) {
	if durationMs < 0 {
		durationMs = 0
	}
	totalBytes, truncated, memTail := job.logWriter.snapshot()
	cmdPreview := strings.Join(job.command, " ")
	summary := buildBgExitSummary(job.jobID, job.label, cmdPreview, state, exitCode, durationMs, job.logPath, totalBytes, truncated, memTail)

	raw, err := json.Marshal(protocol.RunnerBgCompleteRequest{
		TaskID: job.taskID, AttemptID: job.attemptID, JobID: job.jobID, Label: job.label,
		Command: truncateRunes(cmdPreview, 200), State: state, ExitCode: exitCode,
		DurationMs: durationMs, LogPath: job.logPath, TotalBytes: totalBytes,
		LogTruncated: truncated, Summary: summary,
	})
	if err != nil {
		return
	}

	baseCtx := r.bgBaseCtx()
	backoffs := r.effectiveBusSpoolRetryBackoffs()
	for attempt := 0; ; attempt++ {
		callCtx, cancel := context.WithTimeout(baseCtx, 15*time.Second)
		status, _, postErr := r.postHubDelegate(callCtx, "bg-complete", raw, false, "bg_exit:"+job.jobID, 0)
		cancel()
		if !isTransientBgHubFailure(status, postErr) {
			if status < 200 || status >= 300 {
				log.Printf("runner bg: completion for job=%s task=%s dropped with http %d", job.jobID, job.taskID, status)
			}
			return
		}
		if attempt >= len(backoffs) || !sleepWithContext(baseCtx, backoffs[attempt]) {
			break
		}
	}

	if r.outbox != nil {
		stored, sErr := r.outbox.EnqueueBusSpool(context.Background(), BusSpoolItem{
			SpoolID: "spl_" + ulid.Make().String(), Action: "bg-complete",
			Target: "task:" + job.taskID, TaskID: job.taskID, AttemptID: job.attemptID,
			IdempotencyKey: buildBusSpoolDedupKey("bg-complete", "task:"+job.taskID, job.taskID, "bg_exit:"+job.jobID),
			PayloadJSON:    string(raw),
		})
		if sErr == nil {
			job.mu.Lock()
			job.spooledID = stored.SpoolID
			job.mu.Unlock()
			r.wakeBusSpoolDrain()
		}
	}
}

func (r *Runner) maybeScheduleBgJobAck(ctx context.Context, job *bgJob, returnedState protocol.BgJobState, callerTaskID, callerAttemptID string) {
	if !returnedState.IsTerminal() {
		return
	}
	job.mu.Lock()
	if !job.state.IsTerminal() || !job.notifyStarted {
		job.mu.Unlock()
		return
	}
	notifyDone := job.notifyDone
	alreadyAcked := job.acked
	var ackDone chan struct{}
	startGoroutine := false
	if !job.ackSent {
		job.ackSent = true
		job.ackDone = make(chan struct{})
		ackDone = job.ackDone
		startGoroutine = true
	} else {
		ackDone = job.ackDone
	}
	job.mu.Unlock()

	if startGoroutine {
		baseCtx := r.bgBaseCtx()
		r.bgMgr.wg.Add(1)
		go func() {
			defer r.bgMgr.wg.Done()
			defer close(ackDone)
			select {
			case <-notifyDone:
			case <-baseCtx.Done():
				return
			}
			job.mu.Lock()
			spooledID := job.spooledID
			job.mu.Unlock()

			payload, err := json.Marshal(protocol.RunnerBgAckRequest{
				TaskID: callerTaskID, AttemptID: callerAttemptID, JobID: job.jobID,
			})
			if err != nil {
				return
			}

			// Serialize with DrainBusSpoolOnce via busSpoolMu so an already-dequeued bg-complete
			// replay finishes landing on Hub before bg-ack is issued, preventing ack-before-say races.
			r.busSpoolMu.Lock()
			defer r.busSpoolMu.Unlock()

			if spooledID != "" && r.outbox != nil {
				_ = r.outbox.DeleteBusSpool(context.Background(), spooledID)
			}
			if strings.TrimSpace(r.currentHubHTTPURL()) == "" {
				return
			}
			callCtx, cancel := context.WithTimeout(baseCtx, 5*time.Second)
			status, _, postErr := r.postHubDelegate(callCtx, "bg-ack", payload, false, "", 0)
			cancel()
			if isTransientBgHubFailure(status, postErr) {
				if r.outbox != nil {
					_, _ = r.outbox.EnqueueBusSpool(context.Background(), BusSpoolItem{
						SpoolID: "spl_" + ulid.Make().String(), Action: "bg-ack",
						Target: "task:" + callerTaskID, TaskID: callerTaskID, AttemptID: callerAttemptID,
						IdempotencyKey: buildBusSpoolDedupKey("bg-ack", "task:"+callerTaskID, callerTaskID, "bg_ack:"+job.jobID),
						PayloadJSON:    string(payload),
					})
					r.wakeBusSpoolDrain()
					job.mu.Lock()
					job.acked = true
					job.mu.Unlock()
					r.bgMgr.persistJob(job)
				}
				return
			}
			if status >= 200 && status < 300 {
				job.mu.Lock()
				job.acked = true
				job.mu.Unlock()
				r.bgMgr.persistJob(job)
			}
		}()
	}

	if alreadyAcked || ackDone == nil {
		return
	}
	// When completion notification has already finished, wait briefly for bg-ack before
	// returning HTTP 200 so an immediate turn end doesn't race into a duplicate turn_end_unread wakeup.
	select {
	case <-notifyDone:
	default:
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	timer := time.NewTimer(bgSyncAckWaitTimeout)
	defer timer.Stop()
	select {
	case <-ackDone:
	case <-timer.C:
	case <-ctx.Done():
	}
}
