package protocol

// SeenTaskSyncEntry carries one task's observed readyVersion watermark for cross-device read sync.
type SeenTaskSyncEntry struct {
	TaskID       string `json:"taskId"`
	ReadyVersion int64  `json:"readyVersion"`
}

// MarkTasksSeenRequest is submitted to POST /api/tasks/seen to monotonically advance Hub's shared seenReadyVersion.
type MarkTasksSeenRequest struct {
	Entries []SeenTaskSyncEntry `json:"entries"`
}

// MarkTasksSeenResponse returns the effective Hub-clamped seenReadyVersion map for the submitted tasks.
type MarkTasksSeenResponse struct {
	SeenTasks map[string]int64    `json:"seenTasks"`
	Updated   []SeenTaskSyncEntry `json:"updated,omitempty"`
}

// TasksSeenUpdatedPayload is broadcast on EventTasksSeenUpdated ("task.seen_updated") over /ws/client
// whenever one or more tasks advance their shared seenReadyVersion on Hub.
type TasksSeenUpdatedPayload struct {
	Entries []SeenTaskSyncEntry `json:"entries"`
}
