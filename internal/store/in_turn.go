package store

import (
	"context"
	"database/sql"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

// A human board mention is ordered by the shared board sequence. Only a
// direct follow-up may move ahead of that stream.
func IsDirectHumanFollowup(actor protocol.ActorKind, source protocol.PendingInputSource, payload map[string]any) bool {
	return actor == protocol.ActorHuman && source == protocol.PendingSourceHuman && stringField(payload, "boardMessageId") == ""
}

// Insert after existing human inputs and explicit steering, before automatic
// follow-ups. Later manual reordering still uses the stored position.
func reserveQueuePositionTx(ctx context.Context, tx *sql.Tx, taskID string, human bool, position *int) error {
	if err := tx.QueryRowContext(ctx, `
        SELECT COALESCE(MAX(position), 0) + 1 FROM task_pending_inputs
        WHERE task_id = ? AND state = 'queued' AND (
            NOT ? OR (source = 'human' AND COALESCE(json_extract(payload_json, '$.boardMessageId'), '') = '')
            OR source IN ('diff_drawer','ryugi') OR json_extract(payload_json, '$.mode') = 'steer'
            OR input_id = (SELECT pending_steer_input_id FROM tasks WHERE task_id=?)
            OR input_id = (SELECT steer_input_id FROM attempts WHERE attempt_id=(SELECT active_attempt_id FROM tasks WHERE task_id=?))
        )
    `, taskID, human, taskID, taskID).Scan(position); err != nil {
		return err
	}
	if !human {
		return nil
	}
	_, err := tx.ExecContext(ctx, `UPDATE task_pending_inputs SET position=position+1 WHERE task_id=? AND state='queued' AND position>=?`, taskID, *position)
	return err
}

func listInTurnInputsTx(ctx context.Context, tx *sql.Tx, taskID string) ([]protocol.InTurnInput, error) {
	rows, err := tx.QueryContext(ctx, `
  SELECT i.input_id,i.dispatched_attempt_id,i.body,e.seq,i.created_at
  FROM events e JOIN task_pending_inputs i ON i.input_id=json_extract(e.payload_json,'$.inputId')
    AND i.task_id=e.task_id AND i.dispatched_attempt_id=e.attempt_id
  WHERE e.task_id=? AND e.kind='queue.updated' AND e.actor_id='bus_read'
    AND json_extract(e.payload_json,'$.consumedInTurn')=1
    AND i.source='human' AND i.state='dispatched'
  ORDER BY e.seq
 `, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var inputs []protocol.InTurnInput
	for rows.Next() {
		var i protocol.InTurnInput
		if err := rows.Scan(&i.InputID, &i.AttemptID, &i.Body, &i.Seq, &i.CreatedAt); err != nil {
			return nil, err
		}
		inputs = append(inputs, i)
	}
	return inputs, rows.Err()
}
