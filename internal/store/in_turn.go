package store

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

// InjectedBusReceipt records a cross-session bus message confirmed as injected into an active attempt
// so Hub can mark it read ("ack") or suppress turn-end wakeups ("suppress_wake") after commit.
type InjectedBusReceipt struct {
	MsgID   string
	AckMode string // "ack" | "suppress_wake"
}

// DrainedHumanInput is a queued human follow-up atomically consumed for single-stage AGY in-turn injection.
type DrainedHumanInput struct {
	InputID string
	Body    string
}

// InTurnBusInjectionRecord describes a cross-session bus message drained directly for AGY in-turn injection.
type InTurnBusInjectionRecord struct {
	MsgID        string
	AckMode      string
	AutoHopCount int
	TraceID      string
}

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
  SELECT i.input_id, i.dispatched_attempt_id, i.body, e.seq, i.created_at,
         COALESCE(json_extract(e.payload_json, '$.mechanism'), CASE WHEN e.actor_id='bus_read' THEN 'bus_read' ELSE '' END)
  FROM events e JOIN task_pending_inputs i ON i.input_id=json_extract(e.payload_json,'$.inputId')
    AND i.task_id=e.task_id AND i.dispatched_attempt_id=e.attempt_id
  WHERE e.task_id=? AND (
      e.kind='attempt.input_injected'
      OR (e.kind='queue.updated' AND e.actor_id='bus_read' AND json_extract(e.payload_json,'$.consumedInTurn')=1)
  )
    AND i.source='human' AND i.state='dispatched'
  ORDER BY e.seq
 `, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var inputs []protocol.InTurnInput
	seen := make(map[string]bool)
	for rows.Next() {
		var i protocol.InTurnInput
		if err := rows.Scan(&i.InputID, &i.AttemptID, &i.Body, &i.Seq, &i.CreatedAt, &i.Mechanism); err != nil {
			return nil, err
		}
		if seen[i.InputID] {
			continue
		}
		seen[i.InputID] = true
		inputs = append(inputs, i)
	}
	return inputs, rows.Err()
}

func consumeHumanInputInTurnTx(
	ctx context.Context,
	tx *sql.Tx,
	att *AttemptRecord,
	pi protocol.PendingInput,
	eventID, injectID, mechanism string,
	ts int64,
) (protocol.EventRecord, bool, error) {
	updRes, err := tx.ExecContext(ctx, `
		UPDATE task_pending_inputs
		SET state = 'dispatched', dispatched_attempt_id = ?, updated_at = ?
		WHERE task_id = ? AND input_id = ? AND state = 'queued'
	`, att.AttemptID, ts, att.TaskID, pi.InputID)
	if err != nil {
		return protocol.EventRecord{}, false, err
	}
	if n, _ := updRes.RowsAffected(); n == 0 {
		return protocol.EventRecord{}, false, nil
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE task_context_inputs
		SET attempt_id = ?
		WHERE input_id = ? AND task_id = ? AND attempt_id = ''
	`, att.AttemptID, pi.InputID, att.TaskID); err != nil {
		return protocol.EventRecord{}, false, err
	}
	if err := syncReviewGateReviseAttemptOnCreateTx(ctx, tx, att.TaskID, pi.InputID, att.AttemptID, ts); err != nil {
		return protocol.EventRecord{}, false, err
	}
	evPayload := map[string]any{
		"injectId":            injectID,
		"inputId":             pi.InputID,
		"body":                pi.Body,
		"bodySha256":          InputBodyHash(pi.Body),
		"source":              "human",
		"mechanism":           mechanism,
		"dispatchedAttemptId": att.AttemptID,
		"consumedInTurn":      true,
		"createdAt":           pi.CreatedAt,
	}
	ev, inserted, err := insertEventIdempotentTx(ctx, tx, eventInsert{
		EventID:    eventID,
		StreamID:   "task:" + att.TaskID,
		ProjectID:  att.ProjectID,
		TaskID:     att.TaskID,
		AttemptID:  att.AttemptID,
		ActorKind:  protocol.ActorHuman,
		ActorID:    "in_turn_inject",
		Kind:       protocol.EventAttemptInputInjected,
		Visibility: protocol.VisibilityTimeline,
		Payload:    evPayload,
		CreatedAt:  ts,
	})
	return ev, inserted, err
}

func syncTaskPendingDrainTx(ctx context.Context, tx *sql.Tx, taskID string, ts int64) error {
	var remaining int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM task_pending_inputs WHERE task_id = ? AND state = 'queued'`, taskID).Scan(&remaining); err != nil {
		return err
	}
	if remaining == 0 {
		_, err := tx.ExecContext(ctx, `UPDATE tasks SET pending_queue_drain = 0, updated_at = ? WHERE task_id = ?`, ts, taskID)
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE tasks SET updated_at = ? WHERE task_id = ?`, ts, taskID)
	return err
}

func recordBusInjectEventTx(
	ctx context.Context,
	tx *sql.Tx,
	att *AttemptRecord,
	eventID, injectID, mechanism string,
	rec InTurnBusInjectionRecord,
	ts int64,
) (protocol.EventRecord, bool, error) {
	ackMode := strings.TrimSpace(rec.AckMode)
	if ackMode == "" {
		ackMode = "ack"
	}
	if rec.AutoHopCount > 0 {
		if _, err := tx.ExecContext(ctx, `
			UPDATE tasks
			SET auto_hop_count = MAX(auto_hop_count, ?),
			    trace_id = CASE WHEN ? != '' THEN ? ELSE trace_id END
			WHERE task_id = ?
		`, rec.AutoHopCount, rec.TraceID, rec.TraceID, att.TaskID); err != nil {
			return protocol.EventRecord{}, false, err
		}
	}
	return insertEventIdempotentTx(ctx, tx, eventInsert{
		EventID:    eventID,
		StreamID:   "task:" + att.TaskID,
		ProjectID:  att.ProjectID,
		TaskID:     att.TaskID,
		AttemptID:  att.AttemptID,
		ActorKind:  protocol.ActorSystem,
		ActorID:    "in_turn_inject",
		Kind:       protocol.EventAttemptInputInjected,
		Visibility: protocol.VisibilityAudit,
		Payload: map[string]any{
			"injectId":   injectID,
			"busMsgId":   rec.MsgID,
			"busAckMode": ackMode,
			"source":     "bus",
			"mechanism":  mechanism,
		},
		CreatedAt: ts,
	})
}

func applyInputInjectedOutboxItemTx(
	ctx context.Context,
	tx *sql.Tx,
	att *AttemptRecord,
	item protocol.OutboxItem,
	ts int64,
	res *IngestOutboxResult,
) error {
	source := strings.TrimSpace(stringField(item.Payload, "source"))
	mechanism := strings.TrimSpace(stringField(item.Payload, "mechanism"))
	injectID := strings.TrimSpace(stringField(item.Payload, "injectId"))

	switch source {
	case "human":
		inputID := strings.TrimSpace(stringField(item.Payload, "inputId"))
		bodySHA := strings.TrimSpace(stringField(item.Payload, "bodySha256"))
		if inputID == "" {
			return nil
		}
		pi, ok, checkErr := pendingInputConsumableByAttemptTx(ctx, tx, att.TaskID, inputID, att.AttemptID)
		if checkErr != nil || !ok || (bodySHA != "" && InputBodyHash(pi.Body) != bodySHA) {
			return checkErr
		}
		ev, inserted, err := consumeHumanInputInTurnTx(ctx, tx, att, pi, item.EventID, injectID, mechanism, ts)
		if err != nil {
			return err
		}
		if err := syncTaskPendingDrainTx(ctx, tx, att.TaskID, ts); err != nil {
			return err
		}
		if inserted {
			res.Events = append(res.Events, ev)
		}
		res.InjectedHumanInputIDs = append(res.InjectedHumanInputIDs, inputID)
		return nil

	case "bus":
		busMsgID := strings.TrimSpace(stringField(item.Payload, "busMsgId"))
		if busMsgID == "" {
			return nil
		}
		ackMode := strings.TrimSpace(stringField(item.Payload, "busAckMode"))
		if ackMode == "" {
			ackMode = "ack"
		}
		ev, inserted, err := recordBusInjectEventTx(ctx, tx, att, item.EventID, injectID, mechanism, InTurnBusInjectionRecord{
			MsgID:        busMsgID,
			AckMode:      ackMode,
			AutoHopCount: int(int64Field(item.Payload, "busAutoHopCount")),
			TraceID:      strings.TrimSpace(stringField(item.Payload, "busTraceId")),
		}, ts)
		if err != nil {
			return err
		}
		if inserted {
			res.Events = append(res.Events, ev)
		}
		res.InjectedBusReceipts = append(res.InjectedBusReceipts, InjectedBusReceipt{MsgID: busMsgID, AckMode: ackMode})
		return nil
	}
	return nil
}

// DrainInTurnHumanInputs atomically pops all eligible human mode='inject' pending inputs from Hub SQLite
// for an active attempt (used by AGY PreInvocation/Stop single-stage atomic drain).
func (s *Store) DrainInTurnHumanInputs(ctx context.Context, taskID, attemptID, mechanism string) ([]DrainedHumanInput, []protocol.EventRecord, error) {
	taskID = strings.TrimSpace(taskID)
	attemptID = strings.TrimSpace(attemptID)
	if taskID == "" || attemptID == "" {
		return nil, nil, nil
	}
	var (
		drained []DrainedHumanInput
		events  []protocol.EventRecord
	)
	ts := time.Now().UnixMilli()
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		att, err := loadAttemptRecordTx(ctx, tx, attemptID)
		if err != nil {
			if err == sql.ErrNoRows {
				return nil
			}
			return err
		}
		if att.TaskID != taskID || !slices.Contains(protocol.ActiveAttemptStates, att.State) || att.CancelRequested || att.SteerInputID != "" || att.TriggerKind.IsInternalRollover() {
			return nil
		}
		rows, err := tx.QueryContext(ctx, `
			SELECT input_id
			FROM task_pending_inputs
			WHERE task_id = ? AND state = 'queued' AND source = 'human' AND kind = 'followup'
			ORDER BY position ASC, created_at ASC, rowid ASC
		`, taskID)
		if err != nil {
			return err
		}
		var candidateIDs []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return err
			}
			candidateIDs = append(candidateIDs, id)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()

		for _, inputID := range candidateIDs {
			pi, ok, checkErr := pendingInputConsumableByAttemptTx(ctx, tx, taskID, inputID, attemptID)
			if checkErr != nil {
				return checkErr
			}
			if !ok {
				continue
			}
			modeStr, _ := pi.Payload["mode"].(string)
			if protocol.FollowupMode(modeStr) != protocol.FollowupModeInject {
				continue
			}
			evID := fmt.Sprintf("evt_inj_%s_%s", attemptID, pi.InputID)
			ev, inserted, cErr := consumeHumanInputInTurnTx(ctx, tx, &att, pi, evID, pi.InputID, mechanism, ts)
			if cErr != nil {
				return cErr
			}
			drained = append(drained, DrainedHumanInput{InputID: pi.InputID, Body: pi.Body})
			if inserted {
				events = append(events, ev)
			}
		}
		if len(drained) > 0 {
			if err := syncTaskPendingDrainTx(ctx, tx, taskID, ts); err != nil {
				return err
			}
		}
		return nil
	})
	return drained, events, err
}

// RecordInTurnBusInjections records durable attempt.input_injected audit events for cross-session bus
// messages drained directly into an active attempt by Hub.
func (s *Store) RecordInTurnBusInjections(ctx context.Context, taskID, attemptID, mechanism string, records []InTurnBusInjectionRecord) ([]protocol.EventRecord, error) {
	if len(records) == 0 {
		return nil, nil
	}
	var events []protocol.EventRecord
	ts := time.Now().UnixMilli()
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		att, err := loadAttemptRecordTx(ctx, tx, attemptID)
		if err != nil {
			if err == sql.ErrNoRows {
				return nil
			}
			return err
		}
		if att.TaskID != taskID {
			return nil
		}
		for _, rec := range records {
			if strings.TrimSpace(rec.MsgID) == "" {
				continue
			}
			injectID := "bus:" + strings.TrimSpace(rec.MsgID)
			evID := fmt.Sprintf("evt_inj_%s_%s", attemptID, injectID)
			ev, inserted, rErr := recordBusInjectEventTx(ctx, tx, &att, evID, injectID, mechanism, rec, ts)
			if rErr != nil {
				return rErr
			}
			if inserted {
				events = append(events, ev)
			}
		}
		return nil
	})
	return events, err
}
