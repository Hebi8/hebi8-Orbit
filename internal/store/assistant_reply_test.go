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

	// Pre-input bus_say(end=true), then mid-turn human input -> fallback still returns pre-input say when nothing follows.
	insertEv("evt_say_before", protocol.EventACPMessageBatch, map[string]any{
		"source": "bus_say",
		"phase":  string(protocol.PhaseFinalAnswer),
		"text":   "First conclusion before interjection",
	})
	insertEv("evt_input_1", protocol.EventAttemptInputInjected, map[string]any{"inputId": "inp_1", "body": "Also include benchmarks"})

	var got assistantReply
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

	// Second consumedInTurn queue event followed by a new bus_say(end=true) selects the newest reply.
	insertEv("evt_input_2", protocol.EventQueueUpdated, map[string]any{"consumedInTurn": 1, "inputId": "inp_2"})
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
