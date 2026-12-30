package runner

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

const bgOrphanStartTimeToleranceMs = 5000

type persistedBgJob struct {
	JobID        string              `json:"jobId"`
	TaskID       string              `json:"taskId"`
	AttemptID    string              `json:"attemptId"`
	Label        string              `json:"label,omitempty"`
	Command      []string            `json:"command"`
	CWD          string              `json:"cwd"`
	PID          int                 `json:"pid,omitempty"`
	PGID         int                 `json:"pgid,omitempty"`
	BootID       string              `json:"bootId,omitempty"`
	StartedAt    int64               `json:"startedAt"`
	FinishedAt   *int64              `json:"finishedAt,omitempty"`
	ExitCode     *int                `json:"exitCode,omitempty"`
	TimeoutSec   int                 `json:"timeoutSec"`
	State        protocol.BgJobState `json:"state"`
	LogPath      string              `json:"logPath"`
	TotalBytes   int64               `json:"totalBytes,omitempty"`
	LogTruncated bool                `json:"logTruncated,omitempty"`
	Error        string              `json:"error,omitempty"`
	Acked        bool                `json:"acked,omitempty"`
}

type bgJobFileRef struct {
	metaPath string
	logPath  string
}

var (
	bootIDOnce sync.Once
	bootIDVal  string
)

func currentBootID() string {
	bootIDOnce.Do(func() {
		bootIDVal = detectBootID()
	})
	return bootIDVal
}

func detectBootID() string {
	switch runtime.GOOS {
	case "linux":
		if raw, err := os.ReadFile("/proc/sys/kernel/random/boot_id"); err == nil {
			if s := strings.TrimSpace(string(raw)); s != "" {
				return "linux:" + s
			}
		}
	case "darwin":
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if out, err := exec.CommandContext(ctx, "sysctl", "-n", "kern.boottime").Output(); err == nil {
			return parseDarwinBootTime(string(out))
		}
	}
	return ""
}

func parseDarwinBootTime(raw string) string {
	idx := strings.Index(raw, "sec")
	if idx < 0 {
		return ""
	}
	rest := raw[idx+3:]
	eq := strings.IndexByte(rest, '=')
	if eq < 0 {
		return ""
	}
	rest = strings.TrimSpace(rest[eq+1:])
	end := 0
	for end < len(rest) && rest[end] >= '0' && rest[end] <= '9' {
		end++
	}
	if end == 0 {
		return ""
	}
	return "darwin:" + rest[:end]
}

// inspectUnixProcessGroupLeader queries the kernel PGID and UTC start time for pid via `ps`.
// Returns ok=false if the process does not exist or cannot be parsed cleanly.
func inspectUnixProcessGroupLeader(pid int) (actualPGID int, startedAt time.Time, ok bool) {
	if runtime.GOOS == "windows" || pid <= 1 {
		return 0, time.Time{}, false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "ps", "-o", "pgid=,lstart=", "-p", strconv.Itoa(pid))
	cmd.Env = []string{"LC_ALL=C", "TZ=UTC"}
	out, err := cmd.Output()
	if err != nil {
		return 0, time.Time{}, false
	}
	var lines []string
	for _, ln := range strings.Split(string(out), "\n") {
		if t := strings.TrimSpace(ln); t != "" {
			lines = append(lines, t)
		}
	}
	if len(lines) != 1 {
		return 0, time.Time{}, false
	}
	fields := strings.Fields(lines[0])
	if len(fields) != 6 {
		return 0, time.Time{}, false
	}
	pgid, err := strconv.Atoi(fields[0])
	if err != nil || pgid <= 0 {
		return 0, time.Time{}, false
	}
	ts, err := time.ParseInLocation("Mon Jan 2 15:04:05 2006", strings.Join(fields[1:], " "), time.UTC)
	if err != nil {
		return 0, time.Time{}, false
	}
	return pgid, ts, true
}

// shouldTerminateOrphanProcessGroup verifies strictly before sending any signal across a Runner restart:
//   - Never signals on Windows (Windows Job Objects already enforce KILL_ON_JOB_CLOSE).
//   - Never falls back to rec.PID; requires rec.PGID > 1 and disjoint from Runner's own PID/PPID/PGID.
//   - Rejects mismatched persisted bootId (machine rebooted).
//   - Confirms live kernel Getpgid(pgid) == pgid (process exists and leads that process group)
//     AND process start time matches rec.StartedAt within ±5s to prevent PID/PGID reuse kills.
func shouldTerminateOrphanProcessGroup(rec persistedBgJob, selfPID, selfPPID, selfPGID int, curBootID string) bool {
	if runtime.GOOS == "windows" {
		return false
	}
	pgid := rec.PGID
	if pgid <= 1 || pgid == selfPID || pgid == selfPPID || pgid == selfPGID {
		return false
	}
	if rec.StartedAt <= 0 {
		return false
	}
	if rec.BootID != "" && curBootID != "" && rec.BootID != curBootID {
		return false
	}
	actualPGID, procStart, ok := inspectUnixProcessGroupLeader(pgid)
	if !ok || actualPGID != pgid {
		return false
	}
	deltaMs := procStart.UnixMilli() - rec.StartedAt
	if deltaMs < 0 {
		deltaMs = -deltaMs
	}
	return deltaMs <= bgOrphanStartTimeToleranceMs
}

func isValidBgPathToken(tok string) bool {
	tok = strings.TrimSpace(tok)
	return tok != "" && !strings.ContainsAny(tok, `/\`) && !strings.Contains(tok, "..")
}

func (m *BgJobManager) bgRootDir() string {
	if m == nil || m.runner == nil {
		return ""
	}
	baseDir := strings.TrimSpace(m.runner.cfg.DataDir)
	if baseDir == "" {
		return ""
	}
	return filepath.Join(baseDir, "bg")
}

func (m *BgJobManager) taskBgDir(taskID string) string {
	root := m.bgRootDir()
	if root == "" || !isValidBgPathToken(taskID) {
		return ""
	}
	return filepath.Join(root, strings.TrimSpace(taskID))
}

func (m *BgJobManager) jobMetaPath(taskID, jobID string) string {
	dir := m.taskBgDir(taskID)
	if dir == "" || !isValidBgPathToken(jobID) {
		return ""
	}
	return filepath.Join(dir, strings.TrimSpace(jobID)+".json")
}

func (j *bgJob) toPersisted() persistedBgJob {
	j.mu.Lock()
	rec := persistedBgJob{
		JobID:      j.jobID,
		TaskID:     j.taskID,
		AttemptID:  j.attemptID,
		Label:      j.label,
		Command:    append([]string(nil), j.command...),
		CWD:        j.cwd,
		PID:        j.pid,
		PGID:       j.pgid,
		BootID:     j.bootID,
		StartedAt:  j.startedAt.UnixMilli(),
		TimeoutSec: j.timeoutSec,
		State:      j.state,
		LogPath:    j.logPath,
		Error:      j.errMsg,
		Acked:      j.acked,
	}
	if j.finishedAt != nil {
		v := *j.finishedAt
		rec.FinishedAt = &v
	}
	if j.exitCode != nil {
		v := *j.exitCode
		rec.ExitCode = &v
	}
	j.mu.Unlock()

	totalBytes, truncated, _ := j.logStats()
	rec.TotalBytes = totalBytes
	rec.LogTruncated = truncated
	return rec
}

func (m *BgJobManager) persistJob(job *bgJob) {
	if m == nil || job == nil {
		return
	}
	metaPath := m.jobMetaPath(job.taskID, job.jobID)
	if metaPath == "" {
		return
	}
	job.persistMu.Lock()
	defer job.persistMu.Unlock()
	if err := writeBgJobMetaAtomic(metaPath, job.toPersisted()); err != nil {
		log.Printf("runner bg: persist job %s metadata failed: %v", job.jobID, err)
	}
}

func writeBgJobMetaAtomic(path string, rec persistedBgJob) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	_ = os.Chmod(dir, 0o700)
	data, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".bg-meta-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func removeBgJobFiles(refs []bgJobFileRef) {
	for _, ref := range refs {
		if ref.metaPath != "" {
			_ = os.Remove(ref.metaPath)
		}
		if ref.logPath != "" {
			_ = os.Remove(ref.logPath)
		}
	}
}

func currentProcessGroupID() int {
	return processGroupID(&exec.Cmd{Process: &os.Process{Pid: os.Getpid()}})
}

func (m *BgJobManager) loadPersistedJobs() {
	root := m.bgRootDir()
	if root == "" {
		return
	}
	taskEntries, err := os.ReadDir(root)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			log.Printf("runner bg: read persisted bg root %s failed: %v", root, err)
		}
		return
	}

	selfPID := os.Getpid()
	selfPPID := os.Getppid()
	selfPGID := currentProcessGroupID()
	curBootID := currentBootID()
	nowMs := time.Now().UnixMilli()

	var loaded []*bgJob
	tasksSeen := map[string]struct{}{}

	for _, te := range taskEntries {
		if !te.IsDir() || !isValidBgPathToken(te.Name()) {
			continue
		}
		taskDir := filepath.Join(root, te.Name())
		files, fErr := os.ReadDir(taskDir)
		if fErr != nil {
			continue
		}
		for _, fe := range files {
			name := fe.Name()
			if fe.IsDir() || strings.HasPrefix(name, ".") || !strings.HasSuffix(name, ".json") {
				continue
			}
			metaPath := filepath.Join(taskDir, name)
			raw, rErr := os.ReadFile(metaPath)
			if rErr != nil {
				log.Printf("runner bg: read persisted metadata %s failed: %v", metaPath, rErr)
				continue
			}
			var rec persistedBgJob
			if err := json.Unmarshal(raw, &rec); err != nil {
				log.Printf("runner bg: decode persisted metadata %s failed: %v", metaPath, err)
				continue
			}
			rec.JobID = strings.TrimSpace(rec.JobID)
			rec.TaskID = strings.TrimSpace(rec.TaskID)
			if !isValidBgPathToken(rec.JobID) || !isValidBgPathToken(rec.TaskID) || !rec.State.IsValid() {
				continue
			}
			if rec.LogPath == "" && m.runner != nil {
				if lp, lErr := m.runner.bgLogPath(rec.TaskID, rec.JobID); lErr == nil {
					rec.LogPath = lp
				}
			}

			dirty := false
			if rec.State == protocol.BgJobRunning {
				// Any job still marked running belonged to a prior Runner process. Signal its process
				// group ONLY after confirming PGID leadership, matching start time, and matching boot ID
				// so PID/PGID reuse after reboots or long uptime can never kill an unrelated process.
				if shouldTerminateOrphanProcessGroup(rec, selfPID, selfPPID, selfPGID, curBootID) {
					killProcessGroupByID(nil, rec.PGID)
				}
				rec.State = protocol.BgJobKilled
				fin := nowMs
				rec.FinishedAt = &fin
				if rec.ExitCode == nil {
					ec := -1
					rec.ExitCode = &ec
				}
				if strings.TrimSpace(rec.Error) == "" {
					rec.Error = "interrupted by runner restart"
				}
				dirty = true
			}

			if rec.LogPath != "" {
				if fi, sErr := os.Stat(rec.LogPath); sErr == nil && fi.Size() > rec.TotalBytes {
					rec.TotalBytes = fi.Size()
				}
			}
			if dirty {
				if wErr := writeBgJobMetaAtomic(metaPath, rec); wErr != nil {
					log.Printf("runner bg: update recovered job %s metadata failed: %v", rec.JobID, wErr)
				}
			}

			waitDone := make(chan struct{})
			close(waitDone)
			notifyDone := make(chan struct{})
			close(notifyDone)
			var ackDone chan struct{}
			if rec.Acked {
				ackDone = make(chan struct{})
				close(ackDone)
			}
			notifyStarted := rec.State == protocol.BgJobExited || rec.State == protocol.BgJobTimedOut
			startedAt := time.UnixMilli(rec.StartedAt)
			if rec.StartedAt <= 0 {
				startedAt = time.UnixMilli(nowMs)
			}

			job := &bgJob{
				jobID:            rec.JobID,
				taskID:           rec.TaskID,
				attemptID:        rec.AttemptID,
				label:            rec.Label,
				cwd:              rec.CWD,
				logPath:          rec.LogPath,
				bootID:           rec.BootID,
				command:          append([]string(nil), rec.Command...),
				startedAt:        startedAt,
				timeoutSec:       rec.TimeoutSec,
				state:            rec.State,
				pid:              rec.PID,
				pgid:             rec.PGID,
				exitCode:         rec.ExitCode,
				finishedAt:       rec.FinishedAt,
				errMsg:           rec.Error,
				diskTotalBytes:   rec.TotalBytes,
				diskLogTruncated: rec.LogTruncated,
				wakeSuppressed:   rec.State == protocol.BgJobKilled,
				notifyStarted:    notifyStarted,
				acked:            rec.Acked,
				ackSent:          rec.Acked,
				waitDone:         waitDone,
				notifyDone:       notifyDone,
				ackDone:          ackDone,
			}
			loaded = append(loaded, job)
			tasksSeen[rec.TaskID] = struct{}{}
		}
	}

	if len(loaded) == 0 {
		return
	}
	slices.SortFunc(loaded, func(a, b *bgJob) int {
		return cmp.Or(cmp.Compare(a.startedAt.UnixMilli(), b.startedAt.UnixMilli()), cmp.Compare(a.jobID, b.jobID))
	})

	var dropped []bgJobFileRef
	m.mu.Lock()
	for _, job := range loaded {
		if _, exists := m.jobs[job.jobID]; exists {
			continue
		}
		m.jobs[job.jobID] = job
		m.order = append(m.order, job.jobID)
	}
	for taskID := range tasksSeen {
		dropped = append(dropped, m.pruneTerminalLocked(taskID)...)
	}
	m.mu.Unlock()
	removeBgJobFiles(dropped)
}
