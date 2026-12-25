package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

func TestCommentaryContinuationCannotReplaceAnswer(t *testing.T) {
	t.Parallel()
	var p replyProjection
	p.append("answer", assistantChunk{Text: "All checks passed.", MessageID: "answer"})
	p.append("progress", assistantChunk{Text: "Preparing ", MessageID: "note", Phase: protocol.PhaseCommentary})
	p.append("continuation", assistantChunk{Text: "the log", MessageID: "note"})
	if got := p.answer(); got.eventID != "answer" || got.text != "All checks passed." {
		t.Fatalf("commentary replaced the answer: %+v", got)
	}
}

func TestAnswerSelectionPreservesChunksAndExcludesCommentary(t *testing.T) {
	t.Parallel()
	var p replyProjection
	p.append("progress", assistantChunk{Text: "before tool"})
	p.flush()
	p.append("start", assistantChunk{Text: "First", MessageID: "message"})
	p.append("end", assistantChunk{Text: " paragraph", MessageID: "message"})
	p.append("tail", assistantChunk{Text: "side update", Unsolicited: true})
	if got := p.answer(); got.eventID != "start" || got.text != "First paragraph" {
		t.Fatal(got)
	}
	p.append("answer", assistantChunk{Text: "Result", MessageID: "answer", Phase: protocol.PhaseFinalAnswer})
	p.append("continuation", assistantChunk{Text: " preserved", MessageID: "answer"})
	p.append("note", assistantChunk{Text: "status", Phase: protocol.PhaseCommentary})
	p.append("another", assistantChunk{Text: "metadata"})
	if got := p.answer(); got.eventID != "answer" || got.text != "Result preserved" {
		t.Fatal(got)
	}
}

func TestBusSayClearsPriorUnclassifiedProseAndAllowsPostSayResponse(t *testing.T) {
	t.Parallel()

	// Pre-Say unclassified prose must NOT preempt a subsequent bus_say.
	var onlySay replyProjection
	onlySay.append("pre_prose", assistantChunk{Text: "Let me check the files first."})
	onlySay.append("say_1", assistantChunk{Text: "All checks passed.", Source: "bus_say"})
	if got := onlySay.answer(); got.eventID != "say_1" || got.text != "All checks passed." {
		t.Fatalf("expected bus_say to beat pre-say prose, got %+v", got)
	}

	// Post-Say prose (when bus_say did not pass end=true) becomes the complementary formal Response.
	var sayPlusResponse replyProjection
	sayPlusResponse.append("pre_prose", assistantChunk{Text: "Checking logs..."})
	sayPlusResponse.append("say_lead", assistantChunk{Text: "Comparison table below:", Source: "bus_say"})
	sayPlusResponse.append("post_response", assistantChunk{Text: "| A | B |\n| - | - |"})
	if got := sayPlusResponse.answer(); got.eventID != "post_response" {
		t.Fatalf("expected post-say response to win when bus_say is not final, got %+v", got)
	}

	// Explicit bus_say(end=true) beats trailing model epilogue prose.
	var finalSayWins replyProjection
	finalSayWins.append("say_end", assistantChunk{Text: "Fixed and verified.", Source: "bus_say", Phase: protocol.PhaseFinalAnswer})
	finalSayWins.append("epilogue", assistantChunk{Text: "I have informed the user."})
	if got := finalSayWins.answer(); got.eventID != "say_end" {
		t.Fatalf("expected final bus_say to beat trailing epilogue, got %+v", got)
	}
}

func TestHumanMidTurnInputResetsReplyEpochWithFallback(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	tmpDir := t.TempDir()
	st, err := Open(ctx, filepath.Join(tmpDir, "reply.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	res, err := st.CreateTask(ctx, CreateTaskParams{
		ProjectID:     protocol.ScratchProjectID,
		Goal:          "Check reply selection",
		Adapter:       protocol.AdapterAgy,
		ActorKind:     protocol.ActorHuman,
		CreateAttempt: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	attID := res.Attempt.AttemptID

	insertEv := func(eventID string, kind protocol.EventKind, payload map[string]any) {
		t.Helper()
		err := st.WithWriteTx(ctx, func(tx *sql.Tx) error {
			_, err := insertEventTx(ctx, tx, eventInsert{
				EventID:    eventID,
				StreamID:   "attempt:" + attID,
				ProjectID:  protocol.ScratchProjectID,
				TaskID:     res.Task.TaskID,
				AttemptID:  attID,
				ActorKind:  protocol.ActorAgent,
				ActorID:    "agy",
				Kind:       kind,
				Visibility: protocol.VisibilityRawACP,
				Payload:    payload,
			})
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}

	// Pre-input bus_say(end=true), then a cross-session source="bus" injection followed by a trailing boilerplate
	// message MUST NOT reset finalSay (matches listInTurnInputsTx which excludes source="bus").
	insertEv("evt_say_before", protocol.EventACPMessageBatch, map[string]any{
		"source": "bus_say",
		"phase":  string(protocol.PhaseFinalAnswer),
		"text":   "First conclusion before interjection",
	})
	if _, err := st.RecordInTurnBusInjections(ctx, res.Task.TaskID, attID, "agy_hook", []InTurnBusInjectionRecord{
		{MsgID: "msg_cross_bus_1", AckMode: "ack"},
	}); err != nil {
		t.Fatal(err)
	}
	insertEv("evt_epilogue_after_bus", protocol.EventACPMessageBatch, map[string]any{
		"text": "Internal boilerplate after cross-session bus notice.",
	})

	var got assistantReply
	var inTurn []protocol.InTurnInput
	if err := st.WithReadTx(ctx, func(tx *sql.Tx) error {
		var sErr error
		got, sErr = selectAttemptReplyTx(ctx, tx, attID)
		if sErr != nil {
			return sErr
		}
		inTurn, sErr = listInTurnInputsTx(ctx, tx, res.Task.TaskID)
		return sErr
	}); err != nil {
		t.Fatal(err)
	}
	if len(inTurn) != 0 {
		t.Fatalf("expected cross-session source=bus injection to stay out of inTurnInputs, got %+v", inTurn)
	}
	if got.eventID != "evt_say_before" {
		t.Fatalf("expected cross-session source=bus injection NOT to clear finalSay, got %+v", got)
	}

	// Now enqueue and consume a REAL human mid-turn input -> fallback still returns pre-input say when nothing follows.
	humanPI1, _, err := st.EnqueuePendingInput(
		ctx,
		res.Task.TaskID,
		protocol.PendingInputFollowup,
		protocol.PendingSourceHuman,
		"Also include benchmarks",
		map[string]any{"mode": string(protocol.FollowupModeInject)},
		"owner",
	)
	if err != nil {
		t.Fatal(err)
	}
	drained, _, _, err := st.DrainInTurnHumanInputs(ctx, res.Task.TaskID, attID, "agy_hook", 0)
	if err != nil || len(drained) != 1 || drained[0].InputID != humanPI1.InputID {
		t.Fatalf("expected human input drained in-turn, got drained=%+v err=%v", drained, err)
	}

	if err := st.WithReadTx(ctx, func(tx *sql.Tx) error {
		var sErr error
		got, sErr = selectAttemptReplyTx(ctx, tx, attID)
		return sErr
	}); err != nil {
		t.Fatal(err)
	}
	if got.eventID != "evt_say_before" {
		t.Fatalf("expected fallback to pre-input say when no post-input reply exists, got %+v", got)
	}

	// Post-input formal response MUST beat pre-input bus_say(end=true).
	insertEv("evt_prose_after", protocol.EventACPMessageBatch, map[string]any{
		"text": "Updated response including benchmarks.",
	})
	if err := st.WithReadTx(ctx, func(tx *sql.Tx) error {
		var sErr error
		got, sErr = selectAttemptReplyTx(ctx, tx, attID)
		return sErr
	}); err != nil {
		t.Fatal(err)
	}
	if got.eventID != "evt_prose_after" {
		t.Fatalf("expected post-input prose to beat pre-input finalSay, got %+v", got)
	}

	// Second human mid-turn input consumed via bus_read (queue.updated with actor_id='bus_read' & consumedInTurn=1)
	// followed by a new bus_say(end=true) selects the newest finalSay over trailing epilogue.
	humanPI2, _, err := st.EnqueuePendingInput(
		ctx,
		res.Task.TaskID,
		protocol.PendingInputFollowup,
		protocol.PendingSourceHuman,
		"Wrap up concisely",
		map[string]any{"mode": string(protocol.FollowupModeInject)},
		"owner",
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.WithWriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE task_pending_inputs SET state='dispatched', dispatched_attempt_id=? WHERE input_id=?`, attID, humanPI2.InputID); err != nil {
			return err
		}
		_, err := insertEventTx(ctx, tx, eventInsert{
			EventID:    "evt_input_2",
			StreamID:   "task:" + res.Task.TaskID,
			ProjectID:  protocol.ScratchProjectID,
			TaskID:     res.Task.TaskID,
			AttemptID:  attID,
			ActorKind:  protocol.ActorHuman,
			ActorID:    "bus_read",
			Kind:       protocol.EventQueueUpdated,
			Visibility: protocol.VisibilityTimeline,
			Payload:    map[string]any{"consumedInTurn": 1, "inputId": humanPI2.InputID},
		})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	insertEv("evt_say_after_2", protocol.EventACPMessageBatch, map[string]any{
		"source": "bus_say",
		"phase":  string(protocol.PhaseFinalAnswer),
		"text":   "All good now.",
	})
	insertEv("evt_epilogue_2", protocol.EventACPMessageBatch, map[string]any{
		"text": "Finished sending message.",
	})
	if err := st.WithReadTx(ctx, func(tx *sql.Tx) error {
		var sErr error
		got, sErr = selectAttemptReplyTx(ctx, tx, attID)
		return sErr
	}); err != nil {
		t.Fatal(err)
	}
	if got.eventID != "evt_say_after_2" {
		t.Fatalf("expected post-second-input finalSay to beat epilogue, got %+v", got)
	}
}
