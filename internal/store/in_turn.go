package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

const (
	// MaxInTurnDrainJSONBytes bounds a single AGY hook drain response well below Runner/CLI
	// reader caps so large multi-item queues drain incrementally without truncating or dropping items.
	MaxInTurnDrainJSONBytes = 512 << 10
	// MaxInTurnSingleItemJSONBytes caps a single hook-drained item; larger inputs stay queued for next turn.
	MaxInTurnSingleItemJSONBytes = 2 << 20
)

// InjectedBusReceipt records a cross-session bus message confirmed as injected into an active attempt
// so Hub can mark it read ("ack") or suppress turn-end wakeups ("suppress_wake") after commit.
type InjectedBusReceipt struct {
	MsgID   string
	AckMode string // "ack" | "suppress_wake"
}

// DrainedHumanInput is a queued human follow-up atomically consumed for single-stage AGY in-turn injection.
type DrainedHumanInput struct {
	InputID        string
	Body           string
	FormattedBody  string
	VoiceMode      bool
	VoiceInterrupt *protocol.VoiceInterruptNote
	VoiceStream    *protocol.VoiceStreamNote
}

// ExtractVoiceStreamNote extracts an optional VoiceStreamNote from a persisted payload map.
func ExtractVoiceStreamNote(payload map[string]any) *protocol.VoiceStreamNote {
	if len(payload) == 0 {
		return nil
	}
	raw, ok := payload["voiceStream"]
	if !ok || raw == nil {
		return nil
	}
	switch v := raw.(type) {
	case *protocol.VoiceStreamNote:
		if v == nil {
			return nil
		}
		uid := strings.TrimSpace(v.UtteranceID)
		if uid == "" || !v.Stage.IsValid() {
			return nil
		}
		return &protocol.VoiceStreamNote{
			UtteranceID: uid,
			Stage:       v.Stage,
			FullText:    strings.TrimSpace(v.FullText),
		}
	case protocol.VoiceStreamNote:
		uid := strings.TrimSpace(v.UtteranceID)
		if uid == "" || !v.Stage.IsValid() {
			return nil
		}
		return &protocol.VoiceStreamNote{
			UtteranceID: uid,
			Stage:       v.Stage,
			FullText:    strings.TrimSpace(v.FullText),
		}
	case map[string]any:
		uid := strings.TrimSpace(stringField(v, "utteranceId"))
		stage := protocol.VoiceStreamStage(strings.TrimSpace(stringField(v, "stage")))
		if uid == "" || !stage.IsValid() {
			return nil
		}
		return &protocol.VoiceStreamNote{
			UtteranceID: uid,
			Stage:       stage,
			FullText:    strings.TrimSpace(stringField(v, "fullText")),
		}
	}
	return nil
}

// ExtractVoiceInterruptNote extracts an optional VoiceInterruptNote from a persisted payload map.
func ExtractVoiceInterruptNote(payload map[string]any) *protocol.VoiceInterruptNote {
	if len(payload) == 0 {
		return nil
	}
	raw, ok := payload["voiceInterrupt"]
	if !ok || raw == nil {
		return nil
	}
	switch v := raw.(type) {
	case *protocol.VoiceInterruptNote:
		if v == nil {
			return nil
		}
		evID := strings.TrimSpace(v.EventID)
		hb := strings.TrimSpace(v.HeardBody)
		hs := strings.TrimSpace(v.HeardSpoken)
		if evID == "" || hb == "" {
			return nil
		}
		return &protocol.VoiceInterruptNote{EventID: evID, HeardBody: hb, HeardSpoken: hs}
	case protocol.VoiceInterruptNote:
		evID := strings.TrimSpace(v.EventID)
		hb := strings.TrimSpace(v.HeardBody)
		hs := strings.TrimSpace(v.HeardSpoken)
		if evID == "" || hb == "" {
			return nil
		}
		return &protocol.VoiceInterruptNote{EventID: evID, HeardBody: hb, HeardSpoken: hs}
	case map[string]any:
		evID := strings.TrimSpace(stringField(v, "eventId"))
		hb := strings.TrimSpace(stringField(v, "heardBody"))
		hs := strings.TrimSpace(stringField(v, "heardSpoken"))
		if evID == "" || hb == "" {
			return nil
		}
		return &protocol.VoiceInterruptNote{EventID: evID, HeardBody: hb, HeardSpoken: hs}
	}
	return nil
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
         COALESCE(json_extract(e.payload_json, '$.mechanism'), CASE WHEN e.actor_id='bus_read' THEN 'bus_read' ELSE '' END),
         COALESCE(json_extract(i.payload_json, '$.voiceMode'), 0)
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
		var voiceModeInt int
		if err := rows.Scan(&i.InputID, &i.AttemptID, &i.Body, &i.Seq, &i.CreatedAt, &i.Mechanism, &voiceModeInt); err != nil {
			return nil, err
		}
		i.VoiceMode = voiceModeInt != 0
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
	if boolField(pi.Payload, "voiceMode") {
		evPayload["voiceMode"] = true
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
		outcome := strings.TrimSpace(stringField(item.Payload, "outcome"))
		if inputID == "" {
			return nil
		}
		if outcome == "deferred" {
			row := tx.QueryRowContext(ctx, `
				SELECT input_id, task_id, project_id, kind, source, body, payload_json, position, state, created_at, updated_at, dispatched_attempt_id
				FROM task_pending_inputs WHERE task_id = ? AND input_id = ? AND state = 'queued'
			`, att.TaskID, inputID)
			cur, sErr := scanPendingInput(row)
			if sErr != nil {
				return nil
			}
			if cur.Payload == nil {
				cur.Payload = map[string]any{}
			}
			delete(cur.Payload, "steeringInFlightAttemptId")
			cur.Payload["mode"] = string(protocol.FollowupModeQueue)
			payloadBytes, mErr := json.Marshal(cur.Payload)
			if mErr != nil {
				return mErr
			}
			if _, uErr := tx.ExecContext(ctx, `
				UPDATE task_pending_inputs SET payload_json = ?, updated_at = ?
				WHERE task_id = ? AND input_id = ? AND state = 'queued'
			`, string(payloadBytes), ts, att.TaskID, inputID); uErr != nil {
				return uErr
			}
			ev, inserted, eErr := insertEventIdempotentTx(ctx, tx, eventInsert{
				EventID:    item.EventID,
				StreamID:   "task:" + att.TaskID,
				ProjectID:  att.ProjectID,
				TaskID:     att.TaskID,
				AttemptID:  att.AttemptID,
				ActorKind:  protocol.ActorSystem,
				ActorID:    "in_turn_inject",
				Kind:       protocol.EventQueueUpdated,
				Visibility: protocol.VisibilityTimeline,
				Payload: map[string]any{
					"action":  "deferred",
					"inputId": inputID,
				},
				CreatedAt: ts,
			})
			if eErr != nil {
				return eErr
			}
			if inserted {
				res.Events = append(res.Events, ev)
			}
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

// EstimateInTurnDrainItemBytes returns the exact JSON-encoded byte size of one drain item plus separator overhead.
func EstimateInTurnDrainItemBytes(source, body string) int {
	b, err := json.Marshal(struct {
		Source string `json:"source"`
		Body   string `json:"body"`
	}{Source: source, Body: body})
	if err != nil {
		return len(source) + len(body) + 32
	}
	return len(b) + 2
}

// DrainInTurnHumanInputs atomically pops eligible human mode='inject' pending inputs from Hub SQLite
// for an active attempt up to maxBytes of encoded JSON (leaving any remaining inputs queued).
func (s *Store) DrainInTurnHumanInputs(ctx context.Context, taskID, attemptID, mechanism string, maxBytes int) ([]DrainedHumanInput, []protocol.EventRecord, int, error) {
	return s.DrainInTurnHumanInputsWithFormatter(ctx, taskID, attemptID, mechanism, maxBytes, nil)
}

// DrainInTurnHumanInputsWithFormatter performs the same atomic drain as DrainInTurnHumanInputs,
// using formatBody (when non-nil) to compute the exact formatted LLM body and JSON byte budget
// before consuming each input while keeping UI attempt.input_injected events strictly on pi.Body.
func (s *Store) DrainInTurnHumanInputsWithFormatter(
	ctx context.Context,
	taskID, attemptID, mechanism string,
	maxBytes int,
	formatBody func(DrainedHumanInput) string,
) ([]DrainedHumanInput, []protocol.EventRecord, int, error) {
	taskID = strings.TrimSpace(taskID)
	attemptID = strings.TrimSpace(attemptID)
	if taskID == "" || attemptID == "" {
		return nil, nil, 0, nil
	}
	if maxBytes <= 0 {
		maxBytes = MaxInTurnDrainJSONBytes
	}
	var (
		drained   []DrainedHumanInput
		events    []protocol.EventRecord
		usedBytes int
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
			candidate := DrainedHumanInput{
				InputID:        pi.InputID,
				Body:           pi.Body,
				FormattedBody:  pi.Body,
				VoiceMode:      boolField(pi.Payload, "voiceMode"),
				VoiceInterrupt: ExtractVoiceInterruptNote(pi.Payload),
				VoiceStream:    ExtractVoiceStreamNote(pi.Payload),
			}
			if formatBody != nil {
				candidate.FormattedBody = formatBody(candidate)
			}
			itemBytes := EstimateInTurnDrainItemBytes("human", candidate.FormattedBody)
			if len(drained) > 0 && usedBytes+itemBytes > maxBytes {
				break
			}
			if len(drained) == 0 && itemBytes > MaxInTurnSingleItemJSONBytes {
				// Too large for a 150ms command hook; preserve in queue for normal turn-end dispatch.
				continue
			}
			evID := fmt.Sprintf("evt_inj_%s_%s", attemptID, pi.InputID)
			ev, inserted, cErr := consumeHumanInputInTurnTx(ctx, tx, &att, pi, evID, pi.InputID, mechanism, ts)
			if cErr != nil {
				return cErr
			}
			drained = append(drained, candidate)
			usedBytes += itemBytes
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
	return drained, events, usedBytes, err
}

// PendingHumanConsumeStatus distinguishes atomic consumption from already-consumed or
// native-steering-owned pending human inputs.
type PendingHumanConsumeStatus int

const (
	PendingHumanAlreadyConsumed PendingHumanConsumeStatus = iota
	PendingHumanConsumed
	PendingHumanSteeringInFlight
)

// ConsumePendingHumanInputInTurn atomically consumes one queued human pending input into
// an active attempt by reusing consumeHumanInputInTurnTx + syncTaskPendingDrainTx, while
// refusing to steal an input currently owned by an in-flight native _session/steering push.
func (s *Store) ConsumePendingHumanInputInTurn(
	ctx context.Context,
	taskID, inputID, attemptID, mechanism string,
) (PendingHumanConsumeStatus, string, *protocol.EventRecord, error) {
	taskID = strings.TrimSpace(taskID)
	inputID = strings.TrimSpace(inputID)
	attemptID = strings.TrimSpace(attemptID)
	mechanism = strings.TrimSpace(mechanism)
	if taskID == "" || inputID == "" || attemptID == "" {
		return PendingHumanAlreadyConsumed, "", nil, nil
	}
	if mechanism == "" {
		mechanism = "voice_tail_gate"
	}
	var (
		status     = PendingHumanAlreadyConsumed
		latestBody string
		outEv      *protocol.EventRecord
	)
	ts := time.Now().UnixMilli()
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		row := tx.QueryRowContext(ctx, `
			SELECT input_id, task_id, project_id, kind, source, body, payload_json, position, state, created_at, updated_at, dispatched_attempt_id
			FROM task_pending_inputs
			WHERE task_id = ? AND input_id = ?
		`, taskID, inputID)
		cur, scanErr := scanPendingInput(row)
		if scanErr != nil {
			if scanErr == sql.ErrNoRows {
				status = PendingHumanAlreadyConsumed
				return nil
			}
			return scanErr
		}
		if cur.State != protocol.PendingInputQueued {
			status = PendingHumanAlreadyConsumed
			return nil
		}
		if strings.TrimSpace(stringField(cur.Payload, "steeringInFlightAttemptId")) != "" {
			status = PendingHumanSteeringInFlight
			return nil
		}
		pi, ok, checkErr := pendingInputConsumableByAttemptTx(ctx, tx, taskID, inputID, attemptID)
		if checkErr != nil {
			return checkErr
		}
		if !ok {
			status = PendingHumanAlreadyConsumed
			return nil
		}
		att, aErr := loadAttemptRecordTx(ctx, tx, attemptID)
		if aErr != nil {
			if aErr == sql.ErrNoRows {
				status = PendingHumanAlreadyConsumed
				return nil
			}
			return aErr
		}
		evID := fmt.Sprintf("evt_inj_%s_%s", attemptID, pi.InputID)
		ev, inserted, cErr := consumeHumanInputInTurnTx(ctx, tx, &att, pi, evID, pi.InputID, mechanism, ts)
		if cErr != nil {
			return cErr
		}
		if err := syncTaskPendingDrainTx(ctx, tx, taskID, ts); err != nil {
			return err
		}
		status = PendingHumanConsumed
		latestBody = pi.Body
		if inserted {
			outEv = &ev
		}
		return nil
	})
	return status, latestBody, outEv, err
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
