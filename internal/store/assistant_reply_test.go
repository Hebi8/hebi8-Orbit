package store

import (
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
