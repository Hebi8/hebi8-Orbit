package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

var (
	ErrTaskBusy      = errors.New("task is currently busy")
	ErrTaskCancelled = errors.New("task is cancelled")
)

// TaskMailboxState keeps mailbox lifecycle, presence and receipt suppression
// on one snapshot, including the cancelled-to-queued transition during Steer.
type TaskMailboxState struct {
	BusTaskSnapshot
	Archived  bool
	Stopped   bool
	Steering  bool
	ResumedAt int64
}

// GetTaskMailboxState uses the persisted cancellation intent. A Runner may
// acknowledge Stop with attempt.finished only, or already have buffered a
// success. Find the first subsequent ordinary turn by attempt order on the Hub.
func (s *Store) GetTaskMailboxState(ctx context.Context, taskID string) (TaskMailboxState, error) {
	var task TaskMailboxState
	var goal string
	var drain, hasStop bool
	var next sql.NullInt64
	err := s.ro.QueryRowContext(ctx, `
		SELECT t.task_id, t.project_id, t.title, t.goal, t.state, COALESCE(t.active_attempt_id, ''),
		       t.archived_at IS NOT NULL, t.pending_queue_drain, a.attempt_id IS NOT NULL, (
			SELECT r.started_at FROM attempts r
			WHERE r.task_id = t.task_id AND r.attempt_no > a.attempt_no
			  AND r.trigger_kind NOT IN ('rollover_seal', 'rollover_renew')
			  AND COALESCE(r.cancel_reason_kind, '') != 'prewarm_release'
			ORDER BY r.attempt_no LIMIT 1
		)
		FROM tasks t
		LEFT JOIN attempts a ON a.attempt_id = (
			SELECT attempt_id FROM attempts
			WHERE task_id = t.task_id AND cancel_requested = 1 AND cancel_reason_kind = 'human'
			ORDER BY attempt_no DESC LIMIT 1
		)
		WHERE t.task_id = ?
	`, taskID).Scan(&task.TaskID, &task.ProjectID, &task.Title, &goal, &task.State, &task.ActiveAttemptID,
		&task.Archived, &drain, &hasStop, &next)
	if errors.Is(err, sql.ErrNoRows) {
		return TaskMailboxState{}, fmt.Errorf("%w: task %s", ErrNotFound, taskID)
	}
	if err != nil {
		return TaskMailboxState{}, err
	}
	task.Title = busTaskTitle(task.TaskID, task.Title, goal)
	task.Steering = task.State == protocol.TaskStateCancelled && drain
	task.Stopped = (task.State == protocol.TaskStateCancelled && !drain) || (hasStop && !next.Valid)
	task.ResumedAt = next.Int64
	return task, nil
}
