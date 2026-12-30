package protocol

// SeenTaskSyncEntry carries one task's observed readyVersion and/or timeline event cursor for cross-device read sync.
type SeenTaskSyncEntry struct {
	TaskID       string `json:"taskId"`
	ReadyVersion int64  `json:"readyVersion,omitempty"`
	SeenEventSeq int64  `json:"seenEventSeq,omitempty"`
	SeenEventID  string `json:"seenEventId,omitempty"`
}

// SeenEventCursor identifies the highest timeline event observed by the user on a task.
type SeenEventCursor struct {
	Seq     int64  `json:"seq"`
	EventID string `json:"eventId,omitempty"`
}

// MarkTasksSeenRequest is submitted to POST /api/tasks/seen to monotonically advance Hub's shared seen cursors.
type MarkTasksSeenRequest struct {
	Entries []SeenTaskSyncEntry `json:"entries"`
}

// MarkTasksSeenResponse returns the effective Hub-clamped seenReadyVersion and seenEventCursor maps for submitted tasks.
type MarkTasksSeenResponse struct {
	SeenTasks  map[string]int64           `json:"seenTasks"`
	SeenEvents map[string]SeenEventCursor `json:"seenEvents,omitempty"`
	Updated    []SeenTaskSyncEntry        `json:"updated,omitempty"`
}

// TasksSeenUpdatedPayload is broadcast on EventTasksSeenUpdated ("task.seen_updated") over /ws/client
// whenever one or more tasks advance their shared seen watermarks on Hub.
type TasksSeenUpdatedPayload struct {
	Entries []SeenTaskSyncEntry `json:"entries"`
}
