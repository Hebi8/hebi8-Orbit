package protocol

import "slices"

// BgJobState represents the lifecycle state of a Runner-managed background command.
type BgJobState string

const (
	BgJobRunning  BgJobState = "running"
	BgJobExited   BgJobState = "exited"
	BgJobTimedOut BgJobState = "timed_out"
	BgJobKilled   BgJobState = "killed"
)

var AllBgJobStates = []BgJobState{
	BgJobRunning,
	BgJobExited,
	BgJobTimedOut,
	BgJobKilled,
}

func (v BgJobState) IsValid() bool { return slices.Contains(AllBgJobStates, v) }

func (v BgJobState) IsTerminal() bool {
	return v == BgJobExited || v == BgJobTimedOut || v == BgJobKilled
}

// BgCancelTaskFrame instructs a Runner to terminate all background jobs belonging to TaskID
// without emitting exit wakeup notifications.
type BgCancelTaskFrame struct {
	Type   RunnerWSMessageType `json:"type"`
	TaskID string              `json:"taskId"`
	Reason string              `json:"reason,omitempty"`
}

// BgJobView describes one Runner-managed background job.
type BgJobView struct {
	JobID        string     `json:"jobId"`
	TaskID       string     `json:"taskId"`
	AttemptID    string     `json:"attemptId"`
	Label        string     `json:"label,omitempty"`
	Command      []string   `json:"command"`
	CWD          string     `json:"cwd"`
	State        BgJobState `json:"state"`
	PID          int        `json:"pid,omitempty"`
	ExitCode     *int       `json:"exitCode,omitempty"`
	StartedAt    int64      `json:"startedAt"`
	FinishedAt   *int64     `json:"finishedAt,omitempty"`
	DurationMs   int64      `json:"durationMs"`
	TimeoutSec   int        `json:"timeoutSec"`
	LogPath      string     `json:"logPath"`
	TotalBytes   int64      `json:"totalBytes"`
	LogTruncated bool       `json:"logTruncated,omitempty"`
	Error        string     `json:"error,omitempty"`
}

// BgRunRequest is sent by `h8o bg run` over ORBIT_RUNNER_SOCK to start a managed background job.
type BgRunRequest struct {
	TaskID     string   `json:"taskId,omitempty"`
	CWD        string   `json:"cwd,omitempty"`
	Command    []string `json:"command"`
	Label      string   `json:"label,omitempty"`
	TimeoutSec int      `json:"timeoutSec,omitempty"`
}

// BgRunResponse is returned by POST /bg/run on ORBIT_RUNNER_SOCK.
type BgRunResponse struct {
	Job BgJobView `json:"job"`
}

// BgListRequest is sent by `h8o bg ls` over ORBIT_RUNNER_SOCK.
type BgListRequest struct {
	TaskID string `json:"taskId,omitempty"`
	CWD    string `json:"cwd,omitempty"`
}

// BgListResponse is returned by POST /bg/list on ORBIT_RUNNER_SOCK.
type BgListResponse struct {
	TaskID string      `json:"taskId"`
	Jobs   []BgJobView `json:"jobs"`
}

// BgStatusRequest is sent by `h8o bg status <jobId>` over ORBIT_RUNNER_SOCK.
type BgStatusRequest struct {
	TaskID string `json:"taskId,omitempty"`
	CWD    string `json:"cwd,omitempty"`
	JobID  string `json:"jobId"`
}

// BgLogsRequest is sent by `h8o bg logs <jobId>` over ORBIT_RUNNER_SOCK.
type BgLogsRequest struct {
	TaskID string `json:"taskId,omitempty"`
	CWD    string `json:"cwd,omitempty"`
	JobID  string `json:"jobId"`
	Tail   int    `json:"tail,omitempty"`
}

// BgLogsResponse is returned by POST /bg/logs on ORBIT_RUNNER_SOCK.
type BgLogsResponse struct {
	JobID        string     `json:"jobId"`
	TaskID       string     `json:"taskId"`
	State        BgJobState `json:"state"`
	LogPath      string     `json:"logPath"`
	TotalBytes   int64      `json:"totalBytes"`
	LogTruncated bool       `json:"logTruncated,omitempty"`
	TailLines    int        `json:"tailLines"`
	Content      string     `json:"content"`
}

// BgKillRequest is sent by `h8o bg kill <jobId>` over ORBIT_RUNNER_SOCK.
type BgKillRequest struct {
	TaskID string `json:"taskId,omitempty"`
	CWD    string `json:"cwd,omitempty"`
	JobID  string `json:"jobId"`
	Reason string `json:"reason,omitempty"`
}

// BgKillResponse is returned by POST /bg/kill on ORBIT_RUNNER_SOCK.
type BgKillResponse struct {
	Job            BgJobView `json:"job"`
	AlreadyStopped bool      `json:"alreadyStopped,omitempty"`
}

// RunnerBgCompleteRequest is posted by h8o-runner to Hub POST /api/runner/bg/complete when a
// managed background job exits or times out without being killed/cancelled.
type RunnerBgCompleteRequest struct {
	TaskID       string     `json:"taskId"`
	AttemptID    string     `json:"attemptId"`
	JobID        string     `json:"jobId"`
	Label        string     `json:"label,omitempty"`
	Command      string     `json:"command,omitempty"`
	State        BgJobState `json:"state"`
	ExitCode     int        `json:"exitCode"`
	DurationMs   int64      `json:"durationMs"`
	LogPath      string     `json:"logPath"`
	TotalBytes   int64      `json:"totalBytes"`
	LogTruncated bool       `json:"logTruncated,omitempty"`
	Summary      string     `json:"summary"`
}

// RunnerBgCompleteResponse is returned by Hub POST /api/runner/bg/complete.
type RunnerBgCompleteResponse struct {
	Delivered      bool   `json:"delivered"`
	Deduplicated   bool   `json:"deduplicated,omitempty"`
	WakeAllowed    bool   `json:"wakeAllowed"`
	WakeCount      int    `json:"wakeCount,omitempty"`
	CircuitTripped bool   `json:"circuitTripped,omitempty"`
	MsgID          string `json:"msgId,omitempty"`
	WakeTicketID   string `json:"wakeTicketId,omitempty"`
}

// RunnerBgAckRequest is posted by h8o-runner to Hub POST /api/runner/bg/ack after a task
// inspects a terminal background job via /bg/status or /bg/logs.
type RunnerBgAckRequest struct {
	TaskID    string `json:"taskId"`
	AttemptID string `json:"attemptId"`
	JobID     string `json:"jobId"`
}

// RunnerBgAckResponse is returned by Hub POST /api/runner/bg/ack.
type RunnerBgAckResponse struct {
	MarkedRead     int `json:"markedRead"`
	SkippedTickets int `json:"skippedTickets,omitempty"`
}
