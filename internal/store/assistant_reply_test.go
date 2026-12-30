package store

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

func strPtr(s string) *string { return &s }

func TestHasGFMStrikethrough(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		in   string
		want bool
	}{
		{name: "empty", in: "", want: false},
		{name: "plain", in: "Updated progress", want: false},
		{name: "single_tilde", in: "~not strike~", want: false},
		{name: "four_tildes_empty", in: "~~~~", want: false},
		{name: "whitespace_only_span", in: "~~   \t\n  ~~", want: false},
		{name: "unclosed", in: "~~old claim", want: false},
		{name: "tilde_fence", in: "~~~go\nfmt.Println()\n~~~", want: false},
		{name: "fenced_backtick_block", in: "```\n~~First~~\n```", want: false},
		{name: "fenced_tilde_block", in: "~~~\n~~First~~\n~~~", want: false},
		{name: "fenced_bridge_rejected", in: "~~open\n```\ncode\n```\nclose~~", want: false},
		{name: "inline_code_single_tick", in: "`~~First~~`", want: false},
		{name: "inline_code_double_tick", in: "`` `~~First~~` ``", want: false},
		{name: "escaped_both_tildes", in: `\~~First\~~`, want: false},
		{name: "escaped_closing_tilde", in: `~~First\~~`, want: false},
		{name: "across_blank_line", in: "para1 ~~stray\n\npara2 ~~end", want: false},
		{name: "across_spaced_blank_line", in: "para1 ~~stray\n   \npara2 ~~end", want: false},
		{name: "ascii_valid", in: "~~old claim~~ → verified fact", want: true},
		{name: "cjk_valid", in: "订正：~~旧结论~~ -> 实测结果", want: true},
		{name: "single_newline_valid", in: "~~line 1\nline 2~~ fixed", want: true},
		{name: "empty_then_valid", in: "~~   ~~real~~", want: true},
		{name: "stray_para_then_valid", in: "para1 ~~stray\n\npara2 ~~real~~", want: true},
		{name: "escaped_backslash_before_valid", in: `\\~~First~~ → Second`, want: true},
		{name: "escaped_backtick_before_valid", in: "\\`~~First~~ → Second", want: true},
		{name: "inline_code_inside_valid", in: "~~`oldFn()`~~ → `newFn()`", want: true},
		{name: "valid_after_closed_fence", in: "```\n~~not strike~~\n```\n~~old~~ → new", want: true},
	}
	for _, tc := range cases {
		if got := hasGFMStrikethrough(tc.in); got != tc.want {
			t.Errorf("%s: hasGFMStrikethrough(%q) = %v, want %v", tc.name, tc.in, got, tc.want)
		}
	}
}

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

func TestBusSayOwnsEpochAndFoldsSilentCloseToken(t *testing.T) {
	t.Parallel()

	// 1. Pre-Say prose (plain or PhaseFinalAnswer) must NOT preempt a subsequent bus_say.
	var onlySay replyProjection
	onlySay.append("pre_prose", assistantChunk{Text: "Let me check the files first."})
	onlySay.append("pre_final", assistantChunk{Text: "Early draft.", Phase: protocol.PhaseFinalAnswer})
	onlySay.append("say_1", assistantChunk{Text: "All checks passed.", Source: "bus_say"})
	if got := onlySay.answer(); got.eventID != "say_1" || got.text != "All checks passed." || !got.isBusSay {
		t.Fatalf("expected bus_say to beat pre-say prose/finalText, got %+v", got)
	}

	// 2. Non-final bus_say beats pre-tool raw chatter followed by a work boundary + Done.,
	//    while yielding to concluding post-work native streaming Detail prose/finalText.
	var sayBeatsPreToolChatter replyProjection
	sayBeatsPreToolChatter.append("pre_prose", assistantChunk{Text: "Checking logs..."})
	sayBeatsPreToolChatter.append("say_lead", assistantChunk{Text: "Investigating latency now.", Source: "bus_say"})
	sayBeatsPreToolChatter.append("mid_chatter", assistantChunk{Text: "Running benchmark query next."})
	sayBeatsPreToolChatter.onWorkBoundary()
	sayBeatsPreToolChatter.append("post_done", assistantChunk{Text: "Done."})
	if got := sayBeatsPreToolChatter.answer(); got.eventID != "say_lead" || !got.isBusSay || got.text != "Investigating latency now." {
		t.Fatalf("expected non-final bus_say to beat pre-tool chatter + work boundary + Done., got %+v", got)
	}

	var nativeDetailWins replyProjection
	nativeDetailWins.append("say_lead", assistantChunk{Text: "Investigating latency now.", Source: "bus_say"})
	nativeDetailWins.append("mid_chatter", assistantChunk{Text: "Running benchmark query next."})
	nativeDetailWins.onWorkBoundary()
	nativeDetailWins.append("detail_prose", assistantChunk{Text: "## Latency Breakdown\n\n| A | B |\n| - | - |"})
	if got := nativeDetailWins.answer(); got.eventID != "detail_prose" || got.isBusSay || !strings.Contains(got.text, "| A | B |") {
		t.Fatalf("expected concluding native Detail prose to beat non-final bus_say, got %+v", got)
	}
	nativeDetailWins.append("detail_final", assistantChunk{Text: "## Final Table", Phase: protocol.PhaseFinalAnswer})
	if got := nativeDetailWins.answer(); got.eventID != "detail_final" || got.isBusSay {
		t.Fatalf("expected concluding PhaseFinalAnswer Detail to beat non-final bus_say, got %+v", got)
	}

	// 3. In-epoch non-final edit_of clears prior pre-edit prose/finalText and beats trailing Done.
	//    while preserving root eventID, and still yields to concluding post-edit native Detail.
	var editWithoutEnd replyProjection
	editWithoutEnd.append("say_root", assistantChunk{Text: "Running checks...", Source: "bus_say"})
	editWithoutEnd.append("pre_edit_prose", assistantChunk{Text: "Checking second module...", Phase: protocol.PhaseFinalAnswer})
	editWithoutEnd.append("say_rev", assistantChunk{Text: "~~Running checks...~~ → Verified root cause.", Source: "bus_say", EditOf: "say_root"})
	editWithoutEnd.append("tail_done", assistantChunk{Text: "Done."})
	if got := editWithoutEnd.answer(); got.eventID != "say_root" || got.text != "~~Running checks...~~ → Verified root cause." || !got.isBusSay {
		t.Fatalf("expected in-epoch edit_of without end=true to clear pre-edit prose and beat Done., got %+v", got)
	}
	editWithoutEnd.append("post_edit_detail", assistantChunk{Text: "## Detailed Audit\n\nAll invariants verified."})
	if got := editWithoutEnd.answer(); got.eventID != "post_edit_detail" || got.isBusSay {
		t.Fatalf("expected concluding post-edit native Detail to beat non-final edit_of, got %+v", got)
	}

	// 4. Explicit bus_say(end=true) / PhaseFinalAnswer beats trailing epilogue prose and PhaseFinalAnswer text.
	var finalSayWins replyProjection
	finalSayWins.append("say_end", assistantChunk{Text: "Fixed and verified.", Source: "bus_say", Phase: protocol.PhaseFinalAnswer})
	finalSayWins.append("epilogue", assistantChunk{Text: "I have informed the user."})
	finalSayWins.append("epilogue_final", assistantChunk{Text: "Closing turn.", Phase: protocol.PhaseFinalAnswer})
	if got := finalSayWins.answer(); got.eventID != "say_end" || !got.isBusSay {
		t.Fatalf("expected final bus_say(end=true) to beat trailing epilogue, got %+v", got)
	}

	// 5. Silent Done./done-only turns yield empty reply; real short answers are never swallowed.
	for _, sentinel := range []string{"Done.", "done", "  DONE. \n"} {
		var silentOnly replyProjection
		silentOnly.append("evt_done", assistantChunk{Text: sentinel, Phase: protocol.PhaseFinalAnswer})
		if got := silentOnly.answer(); got.eventID != "" || got.text != "" {
			t.Fatalf("expected silent token %q to produce empty reply, got %+v", sentinel, got)
		}
	}
	for _, realShort := range []string{"OK", "Yes", "0", "Done with phase 1."} {
		var shortReply replyProjection
		shortReply.append("evt_short", assistantChunk{Text: realShort})
		if got := shortReply.answer(); got.eventID != "evt_short" || got.text != realShort {
			t.Fatalf("short real answer %q must not be swallowed, got %+v", realShort, got)
		}
	}

	// 6. Post-human-input fresh epoch: Done.-only falls back to pre-input say, while real prose wins.
	var postInput replyProjection
	postInput.append("pre_say", assistantChunk{Text: "Initial answer", Source: "bus_say"})
	postInput.resetForHumanInput()
	postInput.append("post_done", assistantChunk{Text: "Done."})
	if got := postInput.answer(); got.eventID != "pre_say" || got.text != "Initial answer" {
		t.Fatalf("expected post-input Done. to fall back to pre-input say, got %+v", got)
	}
	postInput.append("post_real", assistantChunk{Text: "OK"})
	if got := postInput.answer(); got.eventID != "post_real" || got.text != "OK" {
		t.Fatalf("expected post-input real fallback prose to win fresh epoch, got %+v", got)
	}

	// 7. SQLite selectAttemptReplyDetailTx verifies work-boundary clearing (acp.tool_call &
	//    non-human bus injection) keeps upfront bus_say over pre-boundary chatter + Done.,
	//    then selects concluding native Detail appended afterward on the same attempt.
	ctx := context.Background()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "work_boundary.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	res, err := st.CreateTask(ctx, CreateTaskParams{
		ProjectID:     protocol.ScratchProjectID,
		Goal:          "Verify work boundary reply projection",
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
		if err := st.WithWriteTx(ctx, func(tx *sql.Tx) error {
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
		}); err != nil {
			t.Fatal(err)
		}
	}
	readDetail := func() attemptReplyDetail {
		t.Helper()
		var d attemptReplyDetail
		if err := st.WithReadTx(ctx, func(tx *sql.Tx) error {
			var rErr error
			d, rErr = selectAttemptReplyDetailTx(ctx, tx, attID)
			return rErr
		}); err != nil {
			t.Fatal(err)
		}
		return d
	}

	insertEv("evt_upfront_say", protocol.EventACPMessageBatch, map[string]any{"source": "bus_say", "text": "Checking files..."})
	insertEv("evt_mid_chatter", protocol.EventACPMessageBatch, map[string]any{"text": "Let me inspect the store next."})
	insertEv("evt_tool_1", protocol.EventACPToolCall, map[string]any{"toolCallId": "tc1", "name": "read", "status": "completed"})
	insertEv("evt_silent_done", protocol.EventACPMessageBatch, map[string]any{"messageId": "done-1", "text": "Done."})

	if d := readDetail(); !d.hasBusSay || d.reply.eventID != "evt_upfront_say" || !d.reply.isBusSay {
		t.Fatalf("expected upfront bus_say to win over pre-tool chatter + Done., got %+v", d)
	}

	insertEv("evt_pre_bus_draft", protocol.EventACPMessageBatch, map[string]any{"messageId": "draft-1", "text": "Draft before bus injection."})
	if _, err := st.RecordInTurnBusInjections(ctx, res.Task.TaskID, attID, "agy_hook", []InTurnBusInjectionRecord{
		{MsgID: "msg_boundary_1", AckMode: "ack"},
	}); err != nil {
		t.Fatal(err)
	}
	if d := readDetail(); !d.hasBusSay || d.reply.eventID != "evt_upfront_say" || !d.reply.isBusSay {
		t.Fatalf("expected non-human bus injection boundary to clear draft so bus_say wins, got %+v", d)
	}

	insertEv("evt_concluding_detail", protocol.EventACPMessageBatch, map[string]any{"messageId": "detail-1", "text": "## Root Cause\n\nStreaming restored."})
	if d := readDetail(); !d.hasBusSay || d.reply.eventID != "evt_concluding_detail" || d.reply.isBusSay || d.reply.text != "## Root Cause\n\nStreaming restored." {
		t.Fatalf("expected concluding native Detail to win after work boundary, got %+v", d)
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

func TestBusSayEditOfProjectionAndAnchorPreservation(t *testing.T) {
	t.Parallel()

	// 1. Unit-test replyProjection with in-place editOf, chained editOf, and earlier-bubble preservation.
	var p replyProjection
	p.append("evt_say_1", assistantChunk{Text: "Checking logs...", Source: "bus_say"})
	p.append("evt_edit_1", assistantChunk{Text: "Checked logs: 0 errors.", Source: "bus_say", EditOf: "evt_say_1"})
	if got := p.answer(); got.eventID != "evt_say_1" || got.text != "Checked logs: 0 errors." {
		t.Fatalf("in-place editOf should preserve origEventId and update text, got %+v", got)
	}
	// Subsequent normalized edit pointing at root evt_say_1 promotes to final_answer and beats trailing prose.
	p.append("evt_edit_2", assistantChunk{Text: "All checks green.", Source: "bus_say", EditOf: "evt_say_1", Phase: protocol.PhaseFinalAnswer})
	p.append("evt_epilogue", assistantChunk{Text: "Done."})
	if got := p.answer(); got.eventID != "evt_say_1" || got.text != "All checks green." {
		t.Fatalf("chained editOf with end=true should preserve origEventId and beat trailing prose, got %+v", got)
	}

	// Editing an earlier bubble (without end=true) must NOT overwrite a newer latest bus_say.
	var pMulti replyProjection
	pMulti.append("evt_b1", assistantChunk{Text: "Bubble 1", Source: "bus_say"})
	pMulti.append("evt_b2", assistantChunk{Text: "Bubble 2", Source: "bus_say"})
	pMulti.append("evt_b1_edit", assistantChunk{Text: "Bubble 1 revised", Source: "bus_say", EditOf: "evt_b1"})
	if got := pMulti.answer(); got.eventID != "evt_b2" || got.text != "Bubble 2" {
		t.Fatalf("non-final edit of earlier bubble must not overwrite newer latest say, got %+v", got)
	}

	// Post-human-input editOf targeting a pre-input bubble (older epoch) updates ONLY fallback
	// (when no post-input reply exists) and MUST NEVER claim the post-input epoch or wipe post-input prose.
	for _, tc := range []struct {
		name  string
		phase protocol.AssistantPhase
	}{
		{name: "without_end", phase: ""},
		{name: "with_end", phase: protocol.PhaseFinalAnswer},
	} {
		var pCross replyProjection
		pCross.append("evt_pre", assistantChunk{Text: "Draft reply", Source: "bus_say"})
		pCross.resetForHumanInput()
		pCross.append("evt_pre_edit", assistantChunk{Text: "~~Draft reply~~ → Corrected draft", Source: "bus_say", EditOf: "evt_pre", Phase: tc.phase})
		if got := pCross.answer(); got.eventID != "evt_pre" || got.text != "~~Draft reply~~ → Corrected draft" {
			t.Fatalf("%s: expected fallback to reflect corrected pre-input bubble when no post-input reply exists, got %+v", tc.name, got)
		}
		pCross.append("evt_post_raw", assistantChunk{Text: "New reply below human input.", Phase: protocol.PhaseFinalAnswer})
		if got := pCross.answer(); got.eventID != "evt_post_raw" || got.text != "New reply below human input." {
			t.Fatalf("%s: cross-input editOf must NEVER claim post-input epoch over post-input reply, got %+v", tc.name, got)
		}
		// Editing the older-epoch bubble AFTER post-input prose arrives must also NOT wipe post-input prose.
		var pCrossAfterProse replyProjection
		pCrossAfterProse.append("evt_pre", assistantChunk{Text: "Draft reply", Source: "bus_say"})
		pCrossAfterProse.resetForHumanInput()
		pCrossAfterProse.append("evt_post_prose", assistantChunk{Text: "Post-input prose answer."})
		pCrossAfterProse.append("evt_pre_edit", assistantChunk{Text: "~~Draft reply~~ → Corrected", Source: "bus_say", EditOf: "evt_pre", Phase: tc.phase})
		if got := pCrossAfterProse.answer(); got.eventID != "evt_post_prose" || got.text != "Post-input prose answer." {
			t.Fatalf("%s: older-epoch editOf must NEVER wipe post-input prose, got %+v", tc.name, got)
		}
	}

	var pInterrupt replyProjection
	pInterrupt.append("evt_pre", assistantChunk{Text: "Long spoken bubble", Source: "bus_say", Phase: protocol.PhaseFinalAnswer})
	pInterrupt.resetForHumanInput()
	pInterrupt.append("evt_pre_int", assistantChunk{Text: "Long spoken…", Source: "bus_say", EditOf: "evt_pre", Phase: protocol.PhaseFinalAnswer, Interrupted: true})
	pInterrupt.append("evt_post_real", assistantChunk{Text: "New answer after barge-in."})
	if got := pInterrupt.answer(); got.eventID != "evt_post_real" || got.text != "New answer after barge-in." {
		t.Fatalf("voice interrupt on pre-input bubble must not claim post-input epoch over real reply, got %+v", got)
	}

	// 2. Store-level RecordBusSayToUserEditAndNotify + cross-attempt edit.
	ctx := context.Background()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "edit.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	res1, err := st.CreateTask(ctx, CreateTaskParams{
		ProjectID:     protocol.ScratchProjectID,
		Goal:          "Task one",
		Adapter:       protocol.AdapterAgy,
		ActorKind:     protocol.ActorHuman,
		CreateAttempt: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	res2, err := st.CreateTask(ctx, CreateTaskParams{
		ProjectID:     protocol.ScratchProjectID,
		Goal:          "Task two",
		Adapter:       protocol.AdapterAgy,
		ActorKind:     protocol.ActorHuman,
		CreateAttempt: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	origEv, _, err := st.RecordBusSayToUserWithReplyAndNotify(ctx, res1.Task.TaskID, res1.Attempt.AttemptID, "agent:hub", "Initial draft", "", "k1", false)
	if err != nil {
		t.Fatalf("RecordBusSayToUserWithReplyAndNotify: %v", err)
	}

	// Same-attempt edit
	rev1, root1, targetAtt1, _, err := st.RecordBusSayToUserEditAndNotify(ctx, res1.Task.TaskID, res1.Attempt.AttemptID, "agent:hub", origEv.EventID, "First revision", "", "k2", false)
	if err != nil {
		t.Fatalf("first edit failed: %v", err)
	}
	if root1 != origEv.EventID || targetAtt1 != res1.Attempt.AttemptID || rev1.AttemptID != res1.Attempt.AttemptID {
		t.Fatalf("unexpected edit anchors: root=%s targetAtt=%s revAtt=%s", root1, targetAtt1, rev1.AttemptID)
	}
	if _, hasEditedBy := rev1.Payload["editedByAttemptId"]; hasEditedBy {
		t.Fatalf("same-attempt edit should omit editedByAttemptId, got %+v", rev1.Payload)
	}

	// Chained edit passing revision event ID normalizes to root origEv.EventID
	rev2, root2, _, _, err := st.RecordBusSayToUserEditAndNotify(ctx, res1.Task.TaskID, res1.Attempt.AttemptID, "agent:hub", rev1.EventID, "Final polished text", "", "k3", true)
	if err != nil {
		t.Fatalf("chained edit failed: %v", err)
	}
	if root2 != origEv.EventID || rev2.Payload["editOf"] != origEv.EventID || rev2.Payload["phase"] != string(protocol.PhaseFinalAnswer) {
		t.Fatalf("chained edit must normalize editOf to root origEventId: root=%s payload=%+v", root2, rev2.Payload)
	}

	// Cross-task edit MUST fail with ErrInvalidInput
	if _, _, _, _, err := st.RecordBusSayToUserEditAndNotify(ctx, res2.Task.TaskID, res2.Attempt.AttemptID, "agent:hub", origEv.EventID, "Hijack", "", "k4", false); err == nil {
		t.Fatal("expected cross-task edit_of to fail")
	}

	// selectAttemptReplyTx projects final edited text under origEv.EventID
	var projected assistantReply
	if err := st.WithReadTx(ctx, func(tx *sql.Tx) error {
		var sErr error
		projected, sErr = selectAttemptReplyTx(ctx, tx, res1.Attempt.AttemptID)
		return sErr
	}); err != nil {
		t.Fatal(err)
	}
	if projected.eventID != origEv.EventID || projected.text != "Final polished text" {
		t.Fatalf("expected projected reply (%s, %q), got %+v", origEv.EventID, "Final polished text", projected)
	}

	// 3. Cross-human-input edit_of guard & post-input epoch isolation:
	//    Attempt A emits origNonFinal in epoch 0, receives a human mid-turn input (opening epoch 1),
	//    and finishes with evt_prose_a. Subsequent human follow-up Attempt B MUST reject unstruck
	//    overwrites of origNonFinal (and chained edits), allow ~~strikethrough~~ factual corrections,
	//    and NEVER hijack Attempt A's post-input reply anchor/transcript even with end=true.
	resCross, err := st.CreateTask(ctx, CreateTaskParams{
		ProjectID:     protocol.ScratchProjectID,
		Goal:          "Cross-human-input edit guard and epoch isolation",
		Adapter:       protocol.AdapterAgy,
		ActorKind:     protocol.ActorHuman,
		CreateAttempt: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	attA := resCross.Attempt.AttemptID
	origNonFinal, _, err := st.RecordBusSayToUserWithReplyAndNotify(ctx, resCross.Task.TaskID, attA, "agent:hub", "Initial non-final note", "", "cross-orig-1", false)
	if err != nil {
		t.Fatalf("orig non-final bus_say: %v", err)
	}
	// Pre-input same-epoch edit on Attempt A succeeds without strikethrough.
	preInputRev, _, _, _, err := st.RecordBusSayToUserEditAndNotify(ctx, resCross.Task.TaskID, attA, "agent:hub", origNonFinal.EventID, "Pre-finish non-final progress edit", "", "cross-prefin-edit", false)
	if err != nil {
		t.Fatalf("pre-finish non-final edit: %v", err)
	}
	crossInTurnPI, _, err := st.EnqueuePendingInput(
		ctx,
		resCross.Task.TaskID,
		protocol.PendingInputFollowup,
		protocol.PendingSourceHuman,
		"Please answer directly below",
		map[string]any{"mode": string(protocol.FollowupModeInject)},
		"owner",
	)
	if err != nil {
		t.Fatal(err)
	}
	if drained, _, _, err := st.DrainInTurnHumanInputs(ctx, resCross.Task.TaskID, attA, "agy_hook", 0); err != nil || len(drained) != 1 || drained[0].InputID != crossInTurnPI.InputID {
		t.Fatalf("expected human mid-turn input drained on attA, got drained=%+v err=%v", drained, err)
	}
	// Same-attempt edit AFTER an in-turn human input without real rendered ~~strikethrough~~ MUST fail
	// (including chained edit_of and Markdown code/escape literal bypasses).
	for _, tc := range []struct {
		name     string
		targetID string
		body     string
	}{
		{"plain_root", origNonFinal.EventID, "Silent overwrite after human input"},
		{"chained_rev", preInputRev.EventID, "Silent overwrite via chained edit_of"},
		{"inline_code_literal", origNonFinal.EventID, "`~~Initial~~` updated"},
		{"escaped_literal", origNonFinal.EventID, `\~~Initial\~~ updated`},
		{"fenced_code_literal", origNonFinal.EventID, "```\n~~Initial~~\n```\nupdated"},
	} {
		if _, _, _, _, err := st.RecordBusSayToUserEditAndNotify(ctx, resCross.Task.TaskID, attA, "agent:hub", tc.targetID, tc.body, "", "in-turn-bad-"+tc.name, false); !errors.Is(err, ErrInvalidInput) || !strings.Contains(err.Error(), "~~strikethrough~~") {
			t.Fatalf("%s: expected ErrInvalidInput with ~~strikethrough~~ hint, got %v", tc.name, err)
		}
	}
	// Strikethrough in detail alone (with empty body) IS accepted across a newer human input.
	if _, _, _, _, err := st.RecordBusSayToUserEditOptionalDetailAndNotify(ctx, resCross.Task.TaskID, attA, "agent:hub", origNonFinal.EventID, "", strPtr("~~old table~~\n| New |"), "", "in-turn-strike-detail", false); err != nil {
		t.Fatalf("expected strikethrough in detail to pass cross-human-input guard, got %v", err)
	}
	if err := st.WithWriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := insertEventTx(ctx, tx, eventInsert{
			EventID:    "evt_prose_a",
			StreamID:   "task:" + resCross.Task.TaskID,
			ProjectID:  protocol.ScratchProjectID,
			TaskID:     resCross.Task.TaskID,
			AttemptID:  attA,
			ActorKind:  protocol.ActorAgent,
			ActorID:    "agy",
			Kind:       protocol.EventACPMessageBatch,
			Visibility: protocol.VisibilityRawACP,
			Payload:    map[string]any{"text": "Old formal prose answer"},
		}); err != nil {
			return err
		}
		if _, err := insertEventTx(ctx, tx, eventInsert{
			EventID:    "evt_fin_a",
			StreamID:   "task:" + resCross.Task.TaskID,
			ProjectID:  protocol.ScratchProjectID,
			TaskID:     resCross.Task.TaskID,
			AttemptID:  attA,
			ActorKind:  protocol.ActorSystem,
			ActorID:    "hub",
			Kind:       protocol.EventAttemptFinished,
			Visibility: protocol.VisibilityTimeline,
			Payload:    map[string]any{"state": string(protocol.AttemptSucceeded), "replyEventId": "evt_prose_a"},
		}); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE attempts SET state = 'succeeded' WHERE attempt_id = ?`, attA)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE tasks SET state = 'in_review', active_attempt_id = NULL WHERE task_id = ?`, resCross.Task.TaskID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	tlPreCross, err := st.GetTaskTimeline(ctx, resCross.Task.TaskID, 0, false)
	if err != nil {
		t.Fatalf("GetTaskTimeline before cross-attempt edit: %v", err)
	}
	if tlPreCross.ReplyEventIDs[attA] != "evt_prose_a" {
		t.Fatalf("historical non-sentinel prose anchor must be preserved, got %+v", tlPreCross.ReplyEventIDs)
	}
	_, attB, _, err := st.CreateNextAttempt(ctx, CreateNextAttemptParams{
		TaskID:      resCross.Task.TaskID,
		Adapter:     protocol.AdapterAgy,
		TriggerKind: protocol.TriggerFollowup,
		Prompt:      "Follow up",
		ActorKind:   protocol.ActorHuman,
		ActorID:     "owner",
	})
	if err != nil {
		t.Fatal(err)
	}
	// Unstruck cross-attempt overwrite after human follow-up MUST be rejected.
	if _, _, _, _, err := st.RecordBusSayToUserEditAndNotify(ctx, resCross.Task.TaskID, attB.AttemptID, "agent:hub", origNonFinal.EventID, "Post-finish non-final revision", "", "cross-edit-rejected", false); !errors.Is(err, ErrInvalidInput) || !strings.Contains(err.Error(), "~~strikethrough~~") {
		t.Fatalf("expected unstruck cross-attempt edit to fail with ErrInvalidInput, got %v", err)
	}
	// Struck factual correction with end=true succeeds, stays anchored to attA, and MUST NOT hijack attA's post-input prose anchor/transcript.
	if _, _, _, _, err := st.RecordBusSayToUserEditAndNotify(ctx, resCross.Task.TaskID, attB.AttemptID, "agent:hub", origNonFinal.EventID, "~~Initial non-final note~~ → Verified correction", "", "cross-edit-final-strike", true); err != nil {
		t.Fatalf("cross-attempt strikethrough edit: %v", err)
	}
	tlCross, err := st.GetTaskTimeline(ctx, resCross.Task.TaskID, 0, false)
	if err != nil {
		t.Fatalf("GetTaskTimeline: %v", err)
	}
	if tlCross.ReplyEventIDs[attA] != "evt_prose_a" {
		t.Fatalf("older-epoch cross-attempt edit must NOT hijack post-input ReplyEventIDs[%s], got %+v", attA, tlCross.ReplyEventIDs)
	}
	trCross, err := st.GetTaskTranscript(ctx, resCross.Task.TaskID, 5)
	if err != nil || len(trCross.Turns) == 0 || trCross.Turns[0].Reply != "Old formal prose answer" {
		t.Fatalf("older-epoch cross-attempt edit must preserve Attempt A post-input transcript reply, got %+v err=%v", trCross.Turns, err)
	}

	// 3b. Cross-attempt guard distinguishes human follow-up (blocks unstruck, even without attempt.started)
	//     from non-human system wakeups (child_result / bus:timer / voice_prewarm stay allowed without strikethrough).
	resSys, err := st.CreateTask(ctx, CreateTaskParams{
		ProjectID: protocol.ScratchProjectID, Goal: "System vs human attempt guard",
		Adapter: protocol.AdapterAgy, ActorKind: protocol.ActorHuman, CreateAttempt: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	sysSay, _, err := st.RecordBusSayToUserWithReplyAndNotify(ctx, resSys.Task.TaskID, resSys.Attempt.AttemptID, "agent:hub", "Waiting on child", "", "sys-orig", false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.WriteDB().ExecContext(ctx, `UPDATE attempts SET state='succeeded' WHERE attempt_id=?`, resSys.Attempt.AttemptID); err != nil {
		t.Fatal(err)
	}
	if _, err := st.WriteDB().ExecContext(ctx, `UPDATE tasks SET state='in_review', active_attempt_id=NULL WHERE task_id=?`, resSys.Task.TaskID); err != nil {
		t.Fatal(err)
	}
	// System timer wakeup (TriggerFollowup + ActorSystem + busWakeReason) is NOT a human message -> unstruck edit succeeds.
	_, attSysWake, _, err := st.CreateNextAttempt(ctx, CreateNextAttemptParams{
		TaskID: resSys.Task.TaskID, Adapter: protocol.AdapterAgy, TriggerKind: protocol.TriggerFollowup,
		Prompt: "[Bus Wakeup · timer]\nping", TriggerPayload: map[string]any{"busWakeReason": "timer"},
		ActorKind: protocol.ActorSystem, ActorID: "bus:timer",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, _, err := st.RecordBusSayToUserEditAndNotify(ctx, resSys.Task.TaskID, attSysWake.AttemptID, "agent:hub", sysSay.EventID, "Timer checked: still running", "", "sys-wake-edit", false); err != nil {
		t.Fatalf("expected system timer wakeup edit without strikethrough to succeed, got %v", err)
	}
	// Synthetic human follow-up attempt inserted directly without attempt.started -> blocks unstruck edit.
	if _, err := st.WriteDB().ExecContext(ctx, `
		INSERT INTO attempts (attempt_id, task_id, project_id, attempt_no, machine_id, adapter, trigger_kind, trigger_payload_json, state, lease_token, lease_expires_at, started_at, turn_presence_mode)
		VALUES ('att_synth_human_3', ?, ?, 3, 'hub-node', 'agy', 'followup', '{}', 'succeeded', 'lt', 0, ?, '')
	`, resSys.Task.TaskID, protocol.ScratchProjectID, time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if _, _, _, _, err := st.RecordBusSayToUserEditAndNotify(ctx, resSys.Task.TaskID, attSysWake.AttemptID, "agent:hub", sysSay.EventID, "Unstruck overwrite after synthetic human followup", "", "sys-synth-bad", false); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected synthetic human followup attempt to block unstruck edit, got %v", err)
	}
	if _, _, _, _, err := st.RecordBusSayToUserEditAndNotify(ctx, resSys.Task.TaskID, attSysWake.AttemptID, "agent:hub", sysSay.EventID, "~~still running~~ → confirmed done", "", "sys-synth-ok", false); err != nil {
		t.Fatalf("expected struck edit after synthetic human followup to succeed, got %v", err)
	}

	// 4. Failed attempt with non-final bus_say, in-turn edit_of, and partial prose (no replyEventId on attempt.finished)
	//    must NOT gain a synthetic formal reply anchor in timeline.ReplyEventIDs.
	failedSay, _, err := st.RecordBusSayToUserWithReplyAndNotify(ctx, resCross.Task.TaskID, attB.AttemptID, "agent:hub", "Progress note", "", "fail-orig-1", false)
	if err != nil {
		t.Fatalf("failed turn orig bus_say: %v", err)
	}
	if _, _, _, _, err := st.RecordBusSayToUserEditAndNotify(ctx, resCross.Task.TaskID, attB.AttemptID, "agent:hub", failedSay.EventID, "Updated progress note", "", "fail-edit-1", false); err != nil {
		t.Fatalf("failed turn edit bus_say: %v", err)
	}
	if err := st.WithWriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := insertEventTx(ctx, tx, eventInsert{
			EventID:    "evt_partial_b",
			StreamID:   "task:" + resCross.Task.TaskID,
			ProjectID:  protocol.ScratchProjectID,
			TaskID:     resCross.Task.TaskID,
			AttemptID:  attB.AttemptID,
			ActorKind:  protocol.ActorAgent,
			ActorID:    "agy",
			Kind:       protocol.EventACPMessageBatch,
			Visibility: protocol.VisibilityRawACP,
			Payload:    map[string]any{"text": "Half-written partial prose before crash"},
		}); err != nil {
			return err
		}
		if _, err := insertEventTx(ctx, tx, eventInsert{
			EventID:    "evt_fin_b_failed",
			StreamID:   "task:" + resCross.Task.TaskID,
			ProjectID:  protocol.ScratchProjectID,
			TaskID:     resCross.Task.TaskID,
			AttemptID:  attB.AttemptID,
			ActorKind:  protocol.ActorSystem,
			ActorID:    "hub",
			Kind:       protocol.EventAttemptFinished,
			Visibility: protocol.VisibilityTimeline,
			Payload:    map[string]any{"state": string(protocol.AttemptFailed)},
		}); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE attempts SET state = 'failed' WHERE attempt_id = ?`, attB.AttemptID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	tlAfterFail, err := st.GetTaskTimeline(ctx, resCross.Task.TaskID, 0, false)
	if err != nil {
		t.Fatalf("GetTaskTimeline after failed attempt: %v", err)
	}
	if got := tlAfterFail.ReplyEventIDs[attB.AttemptID]; got != "" {
		t.Fatalf("failed attempt must not gain ReplyEventIDs anchor from edited bus_say, got %q", got)
	}
	if tlAfterFail.ReplyEventIDs[attA] != "evt_prose_a" {
		t.Fatalf("succeeded Attempt A anchor must remain evt_prose_a, got %+v", tlAfterFail.ReplyEventIDs)
	}
}

func TestBusSayVoiceInterruptPreservesPhaseReplyToAndZeroNotify(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "voice_interrupt.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	res1, err := st.CreateTask(ctx, CreateTaskParams{
		ProjectID:     protocol.ScratchProjectID,
		Goal:          "Voice barge-in task",
		Adapter:       protocol.AdapterAgy,
		ActorKind:     protocol.ActorHuman,
		CreateAttempt: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	res2, err := st.CreateTask(ctx, CreateTaskParams{
		ProjectID:     protocol.ScratchProjectID,
		Goal:          "Other task",
		Adapter:       protocol.AdapterAgy,
		ActorKind:     protocol.ActorHuman,
		CreateAttempt: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Enroll task 1 for human OS notifications so we can assert zero notification side effects on interrupt.
	if _, _, err := st.SetTaskHumanSubscription(ctx, res1.Task.TaskID, true, "owner"); err != nil {
		t.Fatalf("SetTaskHumanSubscription: %v", err)
	}
	origEv, _, err := st.RecordBusSayToUserWithReplyAndNotify(
		ctx, res1.Task.TaskID, res1.Attempt.AttemptID, "agent:hub",
		"第一句已经播完，第二句正在讲，第三句还没读到。", "msg_anchor_1", "k_say_1", true,
		"最初の文です。二番目の文です。三番目の文です。",
	)
	if err != nil {
		t.Fatalf("RecordBusSayToUserWithReplyAndNotify: %v", err)
	}
	// Edit once (attaching a visual detail table), then apply a body-only edit (omitting detail)
	// to verify chained 1-hop editOf normalization AND detail preservation across omitted-detail edits on interrupt.
	editEv1, _, _, _, err := st.RecordBusSayToUserEditDetailAndNotify(
		ctx, res1.Task.TaskID, res1.Attempt.AttemptID, "agent:hub",
		origEv.EventID, "第一句已经播完，第二句修订后正在讲，第三句还没读到。",
		"| Metric | Value |\n| --- | --- |\n| p95 | 11ms |",
		"msg_anchor_1", "k_edit_1", true,
		"最初の文です。修正した二番目の文です。三番目の文です。",
	)
	if err != nil {
		t.Fatalf("RecordBusSayToUserEditDetailAndNotify: %v", err)
	}
	// Body-only edit omitting detail, replyTo, and end=false verifies chained 1-hop editOf normalization,
	// monotonic final_answer preservation, non-empty replyTo preservation, and detail preservation on interrupt.
	editEv, _, _, _, err := st.RecordBusSayToUserEditAndNotify(
		ctx, res1.Task.TaskID, res1.Attempt.AttemptID, "agent:hub",
		editEv1.EventID, "第一句已经播完，第二句再次微调正在讲，第三句还没读到。",
		"", "k_edit_2", false,
		"最初の文です。修正した二番目の文です。三番目の文です。",
	)
	if err != nil {
		t.Fatalf("RecordBusSayToUserEditAndNotify: %v", err)
	}

	// Acknowledge current human notifications and snapshot human_notify_seq before interrupting.
	if _, _, err := st.AckTaskHumanNotify(ctx, res1.Task.TaskID, editEv.Seq, "owner"); err != nil {
		t.Fatalf("AckTaskHumanNotify: %v", err)
	}
	taskBefore, err := st.GetTask(ctx, res1.Task.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	var notifyEventsBefore int
	if err := st.ReadDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM events WHERE task_id = ? AND kind = ?`, res1.Task.TaskID, protocol.EventTaskHumanNotifyUpdated).Scan(&notifyEventsBefore); err != nil {
		t.Fatal(err)
	}

	// Interrupt targeting the edit revision -> normalizes to root origEv.EventID, preserves final_answer, replyTo & detail.
	intEv, rootID, targetAttID, err := st.RecordBusSayToUserInterrupt(
		ctx, res1.Task.TaskID, editEv.EventID,
		"第一句已经播完，第二句…",
		"最初の文です。修正した…",
		"idem_int_1",
	)
	if err != nil {
		t.Fatalf("RecordBusSayToUserInterrupt: %v", err)
	}
	if rootID != origEv.EventID || targetAttID != res1.Attempt.AttemptID || intEv.AttemptID != res1.Attempt.AttemptID {
		t.Fatalf("unexpected interrupt anchors: root=%s targetAtt=%s evAtt=%s", rootID, targetAttID, intEv.AttemptID)
	}
	if intEv.ActorKind != protocol.ActorHuman || intEv.ActorID != "voice_interrupt" {
		t.Fatalf("expected human/voice_interrupt actor, got %s/%s", intEv.ActorKind, intEv.ActorID)
	}
	if intEv.Payload["editOf"] != origEv.EventID || intEv.Payload["interrupted"] != true {
		t.Fatalf("expected editOf=%s & interrupted=true, got %+v", origEv.EventID, intEv.Payload)
	}
	if intEv.Payload["phase"] != string(protocol.PhaseFinalAnswer) || intEv.Payload["replyTo"] != "msg_anchor_1" || intEv.Payload["detail"] != "| Metric | Value |\n| --- | --- |\n| p95 | 11ms |\n\n" {
		t.Fatalf("expected preserved final_answer, replyTo & detail, got %+v", intEv.Payload)
	}
	if intEv.Payload["spoken"] != "最初の文です。修正した…" {
		t.Fatalf("expected preserved heardSpoken, got %+v", intEv.Payload)
	}

	// Human notification watermark and unread state MUST remain untouched!
	taskAfter, err := st.GetTask(ctx, res1.Task.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	if taskAfter.HumanNotifySeq != taskBefore.HumanNotifySeq || taskAfter.HumanUnread {
		t.Fatalf("voice interrupt must NOT advance human notify: before=%d after=%d unread=%v",
			taskBefore.HumanNotifySeq, taskAfter.HumanNotifySeq, taskAfter.HumanUnread)
	}
	var notifyEventsAfter int
	if err := st.ReadDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM events WHERE task_id = ? AND kind = ?`, res1.Task.TaskID, protocol.EventTaskHumanNotifyUpdated).Scan(&notifyEventsAfter); err != nil {
		t.Fatal(err)
	}
	if notifyEventsAfter != notifyEventsBefore {
		t.Fatalf("expected zero new human_notify_updated events, before=%d after=%d", notifyEventsBefore, notifyEventsAfter)
	}

	// Deterministic idempotent replay returns exact same eventId & seq.
	replayEv, replayRoot, _, err := st.RecordBusSayToUserInterrupt(
		ctx, res1.Task.TaskID, editEv.EventID,
		"第一句已经播完，第二句…",
		"最初の文です。修正した…",
		"idem_int_1",
	)
	if err != nil {
		t.Fatalf("idempotent replay: %v", err)
	}
	if replayEv.EventID != intEv.EventID || replayEv.Seq != intEv.Seq || replayRoot != origEv.EventID {
		t.Fatalf("idempotent replay mismatch: got (%s,%d,%s) want (%s,%d,%s)",
			replayEv.EventID, replayEv.Seq, replayRoot, intEv.EventID, intEv.Seq, origEv.EventID)
	}

	// Cross-task interrupt fails with ErrInvalidInput; unknown event fails with ErrNotFound.
	if _, _, _, err := st.RecordBusSayToUserInterrupt(ctx, res2.Task.TaskID, origEv.EventID, "截断…", "", "cross_1"); err == nil {
		t.Fatal("expected cross-task voice interrupt to fail")
	}
	if _, _, _, err := st.RecordBusSayToUserInterrupt(ctx, res1.Task.TaskID, "evt_missing", "截断…", "", "missing_1"); err == nil {
		t.Fatal("expected missing event voice interrupt to fail")
	}

	// Over-limit heardBody & heardSpoken (>4000 runes) are cleanly capped at 4000 runes.
	longRunes := make([]rune, 4050)
	for i := range longRunes {
		longRunes[i] = '字'
	}
	longBody := string(longRunes)
	cappedEv, _, _, err := st.RecordBusSayToUserInterrupt(ctx, res1.Task.TaskID, origEv.EventID, longBody, longBody, "idem_cap_1")
	if err != nil {
		t.Fatalf("capped interrupt: %v", err)
	}
	if gotRunes := len([]rune(cappedEv.Payload["spoken"].(string))); gotRunes != protocol.MaxVoiceSpokenRunes {
		t.Fatalf("expected heardSpoken capped at %d runes, got %d", protocol.MaxVoiceSpokenRunes, gotRunes)
	}

	// DrainInTurnHumanInputs exposes VoiceMode + VoiceInterrupt while keeping attempt.input_injected body pure clean text.
	_, _, err = st.EnqueuePendingInput(
		ctx, res1.Task.TaskID, protocol.PendingInputFollowup, protocol.PendingSourceHuman,
		"直接跳过第二步改第三步",
		map[string]any{
			"mode":      string(protocol.FollowupModeInject),
			"voiceMode": true,
			"voiceInterrupt": map[string]any{
				"eventId":     origEv.EventID,
				"heardBody":   "第一句已经播完，第二句…",
				"heardSpoken": "最初の文です。修正した…",
			},
		},
		"owner",
	)
	if err != nil {
		t.Fatalf("EnqueuePendingInput: %v", err)
	}
	drained, drainEvs, _, err := st.DrainInTurnHumanInputs(ctx, res1.Task.TaskID, res1.Attempt.AttemptID, "agy_hook", 0)
	if err != nil || len(drained) != 1 {
		t.Fatalf("DrainInTurnHumanInputs err=%v drained=%+v", err, drained)
	}
	if !drained[0].VoiceMode || drained[0].VoiceInterrupt == nil || drained[0].VoiceInterrupt.EventID != origEv.EventID || drained[0].VoiceInterrupt.HeardBody != "第一句已经播完，第二句…" {
		t.Fatalf("unexpected drained voice metadata: %+v", drained[0])
	}
	if drained[0].Body != "直接跳过第二步改第三步" {
		t.Fatalf("expected clean drained body, got %q", drained[0].Body)
	}
	if len(drainEvs) != 1 || drainEvs[0].Payload["body"] != "直接跳过第二步改第三步" {
		t.Fatalf("expected clean UI attempt.input_injected body, got %+v", drainEvs)
	}

	// DrainInTurnHumanInputsWithFormatter enforces maxBytes strictly against the formatted LLM payload
	// while keeping raw Body and attempt.input_injected.payload.body unmodified.
	for _, msg := range []string{"第一条短消息", "第二条短消息"} {
		if _, _, err := st.EnqueuePendingInput(
			ctx, res1.Task.TaskID, protocol.PendingInputFollowup, protocol.PendingSourceHuman,
			msg, map[string]any{"mode": string(protocol.FollowupModeInject), "voiceMode": true}, "owner",
		); err != nil {
			t.Fatalf("EnqueuePendingInput(%q): %v", msg, err)
		}
	}
	expand := func(item DrainedHumanInput) string {
		return "[Voice Mode active: " + strings.Repeat("x", 180) + "]\n\n" + item.Body
	}
	// Each formatted item is ~250 JSON bytes; a 350-byte cap fits item #1 but forces item #2 into the next drain.
	batch1, evs1, _, err := st.DrainInTurnHumanInputsWithFormatter(ctx, res1.Task.TaskID, res1.Attempt.AttemptID, "agy_hook", 350, expand)
	if err != nil {
		t.Fatalf("DrainInTurnHumanInputsWithFormatter batch1: %v", err)
	}
	if len(batch1) != 1 || batch1[0].Body != "第一条短消息" || !strings.HasPrefix(batch1[0].FormattedBody, "[Voice Mode active:") {
		t.Fatalf("expected exactly 1 formatted item in batch1, got %+v", batch1)
	}
	if len(evs1) != 1 || evs1[0].Payload["body"] != "第一条短消息" {
		t.Fatalf("expected clean raw UI body in evs1, got %+v", evs1)
	}
	batch2, _, _, err := st.DrainInTurnHumanInputsWithFormatter(ctx, res1.Task.TaskID, res1.Attempt.AttemptID, "agy_hook", 350, expand)
	if err != nil {
		t.Fatalf("DrainInTurnHumanInputsWithFormatter batch2: %v", err)
	}
	if len(batch2) != 1 || batch2[0].Body != "第二条短消息" {
		t.Fatalf("expected remaining item in batch2, got %+v", batch2)
	}
}

func TestBusSayDetailProjectionNotifyEditAndOfflineWatermark(t *testing.T) {
	t.Parallel()

	// 1. Pure projection: body+detail joins cleanly, detail-only projects, omitted detail preserves prior detail, explicit "" clears it.
	var p replyProjection
	p.append("d1", assistantChunk{Source: "bus_say", Text: "Short summary", Detail: strPtr("| A | B |\n| - | - |")})
	if got := p.answer(); got.eventID != "d1" || got.text != "Short summary\n\n| A | B |\n| - | - |" || !got.isBusSay {
		t.Fatalf("body+detail projection mismatch: %+v", got)
	}
	p.append("d2", assistantChunk{Source: "bus_say", Text: "", Detail: strPtr("Detail-only breakdown"), Phase: protocol.PhaseFinalAnswer})
	p.append("tail", assistantChunk{Text: "Done."})
	if got := p.answer(); got.eventID != "d2" || got.text != "Detail-only breakdown" || !got.isBusSay {
		t.Fatalf("detail-only final bus_say should beat trailing epilogue, got %+v", got)
	}
	p.append("d2_edit_preserve", assistantChunk{Source: "bus_say", EditOf: "d2", Text: "Body updated only", Detail: nil, Phase: protocol.PhaseFinalAnswer})
	if got := p.answer(); got.eventID != "d2" || got.text != "Body updated only\n\nDetail-only breakdown" {
		t.Fatalf("omitted detail on edit_of must preserve prior detail: %+v", got)
	}
	p.append("d2_edit", assistantChunk{Source: "bus_say", EditOf: "d2", Text: "Edited body", Detail: strPtr("Edited detail"), Phase: protocol.PhaseFinalAnswer})
	if got := p.answer(); got.eventID != "d2" || got.text != "Edited body\n\nEdited detail" {
		t.Fatalf("edit_of detail update mismatch: %+v", got)
	}
	p.append("d2_edit_clear", assistantChunk{Source: "bus_say", EditOf: "d2", Text: "Body without detail", Detail: strPtr(""), Phase: protocol.PhaseFinalAnswer})
	if got := p.answer(); got.eventID != "d2" || got.text != "Body without detail" {
		t.Fatalf("explicit empty detail on edit_of must clear prior detail: %+v", got)
	}

	// 2. Store persistence: detail-only advances human notify, sets hasBusSay, and supports edit_of updates.
	ctx := context.Background()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "orbit.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := time.Now().UnixMilli()
	if _, err := st.WriteDB().ExecContext(ctx, `INSERT INTO machines (machine_id, transport_mode, status, capabilities_json, resources_json, updated_at) VALUES ('hub-node', 'local_ws', 'online', '["primary-dev"]', '{}', ?)`, now); err != nil {
		t.Fatal(err)
	}

	res, err := st.CreateTask(ctx, CreateTaskParams{
		ProjectID:     protocol.ScratchProjectID,
		Goal:          "Inspect detail timeline",
		MachineID:     "hub-node",
		Adapter:       protocol.AdapterAgy,
		CreatedBy:     protocol.TaskCreatedByHuman,
		ActorKind:     protocol.ActorHuman,
		CreateAttempt: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.SetTaskHumanSubscription(ctx, res.Task.TaskID, true, "owner"); err != nil {
		t.Fatal(err)
	}

	if _, _, err := st.RecordBusSayToUserDetailAndNotify(ctx, res.Task.TaskID, res.Attempt.AttemptID, "agent:hub", "   ", "   ", "", "k_empty", false); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for empty body+detail, got %v", err)
	}

	detOnlyEv, notifyEv, err := st.RecordBusSayToUserDetailAndNotify(
		ctx, res.Task.TaskID, res.Attempt.AttemptID, "agent:hub",
		"", "| Service | Latency |\n| --- | --- |\n| api | 9ms |", "", "k_det_only", false,
	)
	if err != nil {
		t.Fatalf("RecordBusSayToUserDetailAndNotify(detail-only): %v", err)
	}
	if detOnlyEv.Payload["text"] != "" || detOnlyEv.Payload["detail"] != "| Service | Latency |\n| --- | --- |\n| api | 9ms |\n\n" {
		t.Fatalf("unexpected detail-only payload: %+v", detOnlyEv.Payload)
	}
	if notifyEv == nil {
		t.Fatal("expected detail-only bus_say to advance human notification watermark")
	}
	taskSnap, err := st.GetTask(ctx, res.Task.TaskID)
	if err != nil || !taskSnap.HumanUnread || !strings.Contains(taskSnap.HumanNotifySummary, "Service") {
		t.Fatalf("expected human notify summary from detail fallback, got task=%+v err=%v", taskSnap, err)
	}

	var detailOnlyReply attemptReplyDetail
	if err := st.WithReadTx(ctx, func(tx *sql.Tx) error {
		var rErr error
		detailOnlyReply, rErr = selectAttemptReplyDetailTx(ctx, tx, res.Attempt.AttemptID)
		return rErr
	}); err != nil {
		t.Fatal(err)
	}
	if !detailOnlyReply.hasBusSay || detailOnlyReply.reply.eventID != detOnlyEv.EventID || !strings.Contains(detailOnlyReply.reply.text, "api | 9ms") {
		t.Fatalf("expected hasBusSay=true & detail-only reply projection, got %+v", detailOnlyReply)
	}

	editEv, rootID, _, _, err := st.RecordBusSayToUserEditDetailAndNotify(
		ctx, res.Task.TaskID, res.Attempt.AttemptID, "agent:hub",
		detOnlyEv.EventID, "一句话总结", "## Revised Table\n| k | v |\n| - | - |\n| a | 2 |",
		"", "k_edit_det", true,
	)
	if err != nil {
		t.Fatalf("RecordBusSayToUserEditDetailAndNotify: %v", err)
	}
	if rootID != detOnlyEv.EventID || editEv.Payload["detail"] != "## Revised Table\n| k | v |\n| - | - |\n| a | 2 |" {
		t.Fatalf("unexpected edit detail payload: root=%s payload=%+v", rootID, editEv.Payload)
	}
	// Body-only edit (detail == nil) MUST omit "detail" key in payload and preserve existing detail in projection & voice interrupt.
	preserveEv, _, _, _, err := st.RecordBusSayToUserEditOptionalDetailAndNotify(
		ctx, res.Task.TaskID, res.Attempt.AttemptID, "agent:hub",
		detOnlyEv.EventID, "仅改正文摘要", nil, "", "k_edit_preserve", true,
	)
	if err != nil {
		t.Fatalf("RecordBusSayToUserEditOptionalDetailAndNotify(nil): %v", err)
	}
	if _, hasDetail := preserveEv.Payload["detail"]; hasDetail {
		t.Fatalf("omitted detail edit must not write detail key in payload: %+v", preserveEv.Payload)
	}
	var afterPreserve assistantReply
	if err := st.WithReadTx(ctx, func(tx *sql.Tx) error {
		var rErr error
		afterPreserve, rErr = selectAttemptReplyTx(ctx, tx, res.Attempt.AttemptID)
		return rErr
	}); err != nil {
		t.Fatal(err)
	}
	if afterPreserve.text != "仅改正文摘要\n\n## Revised Table\n| k | v |\n| - | - |\n| a | 2 |" {
		t.Fatalf("omitted detail edit must preserve prior detail in projection, got %q", afterPreserve.text)
	}
	// Explicit detail="" clears existing detail (writes "detail": "" in payload).
	if _, _, _, _, err := st.RecordBusSayToUserEditOptionalDetailAndNotify(
		ctx, res.Task.TaskID, res.Attempt.AttemptID, "agent:hub",
		detOnlyEv.EventID, "   ", strPtr(""), "", "k_edit_empty_both", true,
	); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput when both body and explicit detail are empty, got %v", err)
	}
	clearEv, _, _, _, err := st.RecordBusSayToUserEditOptionalDetailAndNotify(
		ctx, res.Task.TaskID, res.Attempt.AttemptID, "agent:hub",
		detOnlyEv.EventID, "清空详情后的纯气泡", strPtr(""), "", "k_edit_clear", true,
	)
	if err != nil {
		t.Fatalf("RecordBusSayToUserEditOptionalDetailAndNotify(clear): %v", err)
	}
	if rawDet, hasDetail := clearEv.Payload["detail"]; !hasDetail || rawDet != "" {
		t.Fatalf("explicit empty detail edit must write detail:\"\" in payload, got %+v", clearEv.Payload)
	}
	var afterClear assistantReply
	if err := st.WithReadTx(ctx, func(tx *sql.Tx) error {
		var rErr error
		afterClear, rErr = selectAttemptReplyTx(ctx, tx, res.Attempt.AttemptID)
		return rErr
	}); err != nil {
		t.Fatal(err)
	}
	if afterClear.text != "清空详情后的纯气泡" {
		t.Fatalf("explicit empty detail edit must clear prior detail in projection, got %q", afterClear.text)
	}

	// 3. Offline outbox replay of detail-only bus_say + subsequent cancelled approval rollback
	//    MUST both advance and restore HumanUnread/HumanNotifySeq using payload.detail fallback.
	resOff, err := st.CreateTask(ctx, CreateTaskParams{
		ProjectID:     protocol.ScratchProjectID,
		Goal:          "Offline detail-only replay and approval revoke",
		MachineID:     "hub-node",
		Adapter:       protocol.AdapterAgy,
		CreatedBy:     protocol.TaskCreatedByHuman,
		ActorKind:     protocol.ActorHuman,
		CreateAttempt: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.SetTaskHumanSubscription(ctx, resOff.Task.TaskID, true, "owner"); err != nil {
		t.Fatal(err)
	}
	_ = st.BindAttemptRunnerInstance(ctx, resOff.Attempt.AttemptID, "ri_off_det")
	if _, err := st.IngestOutboxBatch(ctx, "hub-node", "ri_off_det", protocol.AttemptOutboxBatchFrame{
		AttemptID:  resOff.Attempt.AttemptID,
		LeaseToken: resOff.Attempt.LeaseToken,
		Items: []protocol.OutboxItem{
			{
				OutboxSeq: 1,
				EventID:   "evt_bussay_offline_det_only",
				FrameType: protocol.OutboxFrameEvents,
				TS:        now,
				Payload: map[string]any{
					"eventId":    "evt_bussay_offline_det_only",
					"kind":       string(protocol.EventACPMessageBatch),
					"visibility": string(protocol.VisibilityRawACP),
					"actorKind":  string(protocol.ActorAgent),
					"actorId":    "agent:hub-node",
					"payload":    protocol.SayPayloadWithDetail("", "| Offline | Metric |\n| --- | --- |\n| ok | 100% |", "", false),
				},
			},
		},
	}); err != nil {
		t.Fatalf("IngestOutboxBatch detail-only event: %v", err)
	}
	afterOff, err := st.GetTask(ctx, resOff.Task.TaskID)
	if err != nil || !afterOff.HumanUnread || afterOff.HumanNotifyKind != "reply" || !strings.Contains(afterOff.HumanNotifySummary, "Offline") {
		t.Fatalf("expected offline detail-only outbox replay to set HumanUnread reply, got %+v err=%v", afterOff, err)
	}

	// Request an approval (raises watermark to action_required), then cancel it -> watermark MUST roll back to the unread detail-only reply!
	if _, err := st.IngestOutboxBatch(ctx, "hub-node", "ri_off_det", protocol.AttemptOutboxBatchFrame{
		AttemptID:  resOff.Attempt.AttemptID,
		LeaseToken: resOff.Attempt.LeaseToken,
		Items: []protocol.OutboxItem{{
			OutboxSeq: 2,
			EventID:   "evt_apr_req_det",
			FrameType: protocol.OutboxFrameApprovalRequest,
			TS:        now + 10,
			Payload: map[string]any{
				"approvalId": "apr_det_1", "actionName": "run_cmd", "payloadSha256": "sha_det_1",
				"options": []map[string]any{{"id": "allow", "label": "Allow", "kind": "allow_once"}},
			},
		}},
	}); err != nil {
		t.Fatalf("IngestOutboxBatch approval request: %v", err)
	}
	if _, err := st.IngestOutboxBatch(ctx, "hub-node", "ri_off_det", protocol.AttemptOutboxBatchFrame{
		AttemptID:  resOff.Attempt.AttemptID,
		LeaseToken: resOff.Attempt.LeaseToken,
		Items: []protocol.OutboxItem{{
			OutboxSeq: 3,
			EventID:   "evt_apr_cancel_det",
			FrameType: protocol.OutboxFrameApprovalAck,
			TS:        now + 20,
			Payload:   map[string]any{"approvalId": "apr_det_1", "outcome": string(protocol.ApprovalExpired), "rpcCancelled": true},
		}},
	}); err != nil {
		t.Fatalf("IngestOutboxBatch approval cancel: %v", err)
	}
	afterRevoke, err := st.GetTask(ctx, resOff.Task.TaskID)
	if err != nil || !afterRevoke.HumanUnread || afterRevoke.HumanNotifyKind != "reply" || !strings.Contains(afterRevoke.HumanNotifySummary, "Offline") {
		t.Fatalf("expected cancelled approval rollback to restore unread detail-only reply, got %+v err=%v", afterRevoke, err)
	}
}

func TestGetTaskHumanReadStatusPhaselessNativeAndConcludingDetail(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "read_status.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	res, err := st.CreateTask(ctx, CreateTaskParams{
		ProjectID:     protocol.ScratchProjectID,
		Goal:          "Verify phaseless native replies and non-final bus_say + concluding Detail read status",
		Adapter:       protocol.AdapterAgy,
		ActorKind:     protocol.ActorHuman,
		CreateAttempt: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	taskID := res.Task.TaskID
	att1 := res.Attempt.AttemptID

	appendRaw := func(attID string, kind protocol.EventKind, payload map[string]any) protocol.EventRecord {
		t.Helper()
		ev, aErr := st.AppendEvent(ctx, AppendEventParams{
			StreamID:   "task:" + taskID,
			ProjectID:  protocol.ScratchProjectID,
			TaskID:     taskID,
			AttemptID:  attID,
			ActorKind:  protocol.ActorAgent,
			ActorID:    "acp",
			Kind:       kind,
			Visibility: protocol.VisibilityRawACP,
			Payload:    payload,
		})
		if aErr != nil {
			t.Fatalf("AppendEvent(%s): %v", kind, aErr)
		}
		return ev
	}
	closeAttempt := func(attID string) {
		t.Helper()
		if wErr := st.WithWriteTx(ctx, func(tx *sql.Tx) error {
			if _, e := tx.ExecContext(ctx, `UPDATE attempts SET state = 'succeeded' WHERE attempt_id = ?`, attID); e != nil {
				return e
			}
			_, e := tx.ExecContext(ctx, `UPDATE tasks SET state = 'in_review', active_attempt_id = NULL WHERE task_id = ?`, taskID)
			return e
		}); wErr != nil {
			t.Fatalf("closeAttempt(%s): %v", attID, wErr)
		}
	}

	// 1. Phaseless native reply followed by trailing bus_read / h8s_record tool call (no bus_say) MUST count as unread.
	evNative1 := appendRaw(att1, protocol.EventACPMessageBatch, map[string]any{"text": "Phaseless formal native reply."})
	appendRaw(att1, protocol.EventACPToolCall, map[string]any{"toolCallId": "tc_standby", "name": "bus_read", "status": "completed"})
	if got, err := st.GetTaskHumanReadStatus(ctx, taskID); err != nil || got != "unread:1" {
		t.Fatalf("phaseless native + trailing tool without bus_say: got %q err=%v, want unread:1", got, err)
	}
	if _, err := st.MarkTasksSeen(ctx, []protocol.SeenTaskSyncEntry{{TaskID: taskID, SeenEventSeq: evNative1.Seq, SeenEventID: evNative1.EventID}}, "human"); err != nil {
		t.Fatal(err)
	}
	if got, err := st.GetTaskHumanReadStatus(ctx, taskID); err != nil || got != "all" {
		t.Fatalf("after marking phaseless native seen: got %q err=%v, want all", got, err)
	}
	closeAttempt(att1)

	// 2. Attempt 2: upfront bus_say(end=false) + pre-tool chatter + tool call + concluding native Detail + late tool_call_update.
	//    Pre-tool chatter clears on tool call (since epochHasSay=true), while BOTH bus_say and concluding Detail count!
	_, att2Rec, _, err := st.CreateNextAttempt(ctx, CreateNextAttemptParams{
		TaskID:      taskID,
		Adapter:     protocol.AdapterAgy,
		TriggerKind: protocol.TriggerFollowup,
		Prompt:      "Compare configs",
		ActorKind:   protocol.ActorHuman,
	})
	if err != nil {
		t.Fatal(err)
	}
	att2 := att2Rec.AttemptID
	evSay2, _, err := st.RecordBusSayToUserDetailAndNotify(ctx, taskID, att2, "agent:hub", "Checking configs now.", "", "", "say-nf", false)
	if err != nil {
		t.Fatal(err)
	}
	appendRaw(att2, protocol.EventACPMessageBatch, map[string]any{"text": "Pre-tool chatter."})
	appendRaw(att2, protocol.EventACPToolCall, map[string]any{"toolCallId": "tc_cfg", "name": "read_file", "status": "in_progress"})
	evDetail2 := appendRaw(att2, protocol.EventACPMessageBatch, map[string]any{"text": "## Comparison Table\n| A | B |\n| - | - |"})
	appendRaw(att2, protocol.EventACPToolCallUpdate, map[string]any{"toolCallId": "tc_cfg", "status": "completed"})

	if got, err := st.GetTaskHumanReadStatus(ctx, taskID); err != nil || got != "unread:2,last_seen:"+evNative1.EventID {
		t.Fatalf("non-final bus_say + concluding Detail: got %q err=%v, want unread:2,last_seen:%s", got, err, evNative1.EventID)
	}
	// Marking only evSay2 seen MUST keep concluding Detail unread!
	if _, err := st.MarkTasksSeen(ctx, []protocol.SeenTaskSyncEntry{{TaskID: taskID, SeenEventSeq: evSay2.Seq, SeenEventID: evSay2.EventID}}, "human"); err != nil {
		t.Fatal(err)
	}
	if got, err := st.GetTaskHumanReadStatus(ctx, taskID); err != nil || got != "unread:1,last_seen:"+evSay2.EventID {
		t.Fatalf("after seeing only bus_say(end=false): got %q err=%v, want unread:1,last_seen:%s", got, err, evSay2.EventID)
	}
	if _, err := st.MarkTasksSeen(ctx, []protocol.SeenTaskSyncEntry{{TaskID: taskID, SeenEventSeq: evDetail2.Seq, SeenEventID: evDetail2.EventID}}, "human"); err != nil {
		t.Fatal(err)
	}
	if got, err := st.GetTaskHumanReadStatus(ctx, taskID); err != nil || got != "all" {
		t.Fatalf("after seeing concluding Detail: got %q err=%v, want all", got, err)
	}

	// 3. Mid-turn human input starts Epoch 1: cross-epoch editOf(end=true) on Epoch 0's bus_say MUST NOT suppress Epoch 1's native reply.
	if _, _, err := st.EnqueuePendingInput(ctx, taskID, protocol.PendingInputFollowup, protocol.PendingSourceHuman, "Also check timeout", map[string]any{"mode": "inject"}, "human"); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := st.DrainInTurnHumanInputs(ctx, taskID, att2, "bus_read", 0); err != nil {
		t.Fatal(err)
	}
	if _, _, _, _, err := st.RecordBusSayToUserEditDetailAndNotify(ctx, taskID, att2, "agent:hub", evSay2.EventID, "~~Checking~~ Checked.", "", "", "say-nf-edit", true); err != nil {
		t.Fatal(err)
	}
	evEpoch1 := appendRaw(att2, protocol.EventACPMessageBatch, map[string]any{"text": "Timeout verified at 30s."})
	if got, err := st.GetTaskHumanReadStatus(ctx, taskID); err != nil || got != "unread:1,last_seen:"+evDetail2.EventID {
		t.Fatalf("cross-epoch editOf(end=true) must not suppress epoch 1 native reply: got %q err=%v", got, err)
	}
	if _, err := st.MarkTasksSeen(ctx, []protocol.SeenTaskSyncEntry{{TaskID: taskID, SeenEventSeq: evEpoch1.Seq, SeenEventID: evEpoch1.EventID}}, "human"); err != nil {
		t.Fatal(err)
	}
	if got, err := st.GetTaskHumanReadStatus(ctx, taskID); err != nil || got != "all" {
		t.Fatalf("after seeing epoch 1 reply: got %q err=%v, want all", got, err)
	}
	closeAttempt(att2)

	// 4. bus_say(end=false) + pre-tool chatter + tool call + "Done." -> pre-tool chatter cleared, only bus_say counts.
	_, att3Rec, _, err := st.CreateNextAttempt(ctx, CreateNextAttemptParams{
		TaskID:      taskID,
		Adapter:     protocol.AdapterAgy,
		TriggerKind: protocol.TriggerFollowup,
		Prompt:      "Quick check",
		ActorKind:   protocol.ActorHuman,
	})
	if err != nil {
		t.Fatal(err)
	}
	evSay3, _, err := st.RecordBusSayToUserDetailAndNotify(ctx, taskID, att3Rec.AttemptID, "agent:hub", "All healthy.", "", "", "say-3", false)
	if err != nil {
		t.Fatal(err)
	}
	appendRaw(att3Rec.AttemptID, protocol.EventACPMessageBatch, map[string]any{"text": "Pre-tool chatter."})
	appendRaw(att3Rec.AttemptID, protocol.EventACPToolCall, map[string]any{"toolCallId": "tc_3", "name": "read_file", "status": "completed"})
	appendRaw(att3Rec.AttemptID, protocol.EventACPMessageBatch, map[string]any{"text": "Done."})
	if got, err := st.GetTaskHumanReadStatus(ctx, taskID); err != nil || got != "unread:1,last_seen:"+evEpoch1.EventID {
		t.Fatalf("pre-tool chatter after bus_say + tool + Done. should fold: got %q err=%v", got, err)
	}
	if _, err := st.MarkTasksSeen(ctx, []protocol.SeenTaskSyncEntry{{TaskID: taskID, SeenEventSeq: evSay3.Seq, SeenEventID: evSay3.EventID}}, "human"); err != nil {
		t.Fatal(err)
	}
	if got, err := st.GetTaskHumanReadStatus(ctx, taskID); err != nil || got != "all" {
		t.Fatalf("after seeing say-3: got %q err=%v, want all", got, err)
	}
}
