package store_test

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

func TestBootstrap_ExposesExistingHebi8MainTaskIDReadOnly(t *testing.T) {
	t.Parallel()
	s := openTestStore(t)
	ctx := context.Background()

	// 1. Fresh workspace before any _pa task exists: Hebi8MainTaskID is empty and Bootstrap creates no task.
	boot0, err := s.Bootstrap(ctx, nil)
	if err != nil {
		t.Fatalf("Bootstrap initial failed: %v", err)
	}
	if boot0.Hebi8MainTaskID != "" {
		t.Fatalf("expected empty Hebi8MainTaskID before _pa task creation, got %q", boot0.Hebi8MainTaskID)
	}

	// 2. EnsureHebi8MainTask initializes the workspace main task; Bootstrap now returns its exact ID.
	mainTask, _, err := s.EnsureHebi8MainTask(ctx, protocol.AdapterAgy)
	if err != nil {
		t.Fatalf("EnsureHebi8MainTask failed: %v", err)
	}
	boot1, err := s.Bootstrap(ctx, nil)
	if err != nil {
		t.Fatalf("Bootstrap after ensure failed: %v", err)
	}
	if boot1.Hebi8MainTaskID != mainTask.TaskID {
		t.Fatalf("expected Hebi8MainTaskID %q, got %q", mainTask.TaskID, boot1.Hebi8MainTaskID)
	}

	// 3. If the pinned main task is archived, Bootstrap falls back to remaining unarchived _pa task or empty.
	now := time.Now().UnixMilli()
	if err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		_, txErr := tx.ExecContext(ctx, `UPDATE tasks SET archived_at = ? WHERE task_id = ?`, now, mainTask.TaskID)
		return txErr
	}); err != nil {
		t.Fatalf("archive _pa task failed: %v", err)
	}
	boot2, err := s.Bootstrap(ctx, nil)
	if err != nil {
		t.Fatalf("Bootstrap after archive failed: %v", err)
	}
	if boot2.Hebi8MainTaskID != "" {
		t.Fatalf("expected empty Hebi8MainTaskID after archiving sole _pa task, got %q", boot2.Hebi8MainTaskID)
	}
}

func TestGetTaskTimeline_InlinesTailRecentAttemptRawOnlyWhenOptedIn(t *testing.T) {
	t.Parallel()
	s := openTestStore(t)
	ctx := context.Background()
	seedTask(t, s, "tsk_inline", "proj-a")
	now := time.Now().UnixMilli()

	// Create 8 visible attempts (1..8) plus 1 internal rollover_seal attempt (which must stay hidden):
	// - att_1..att_2: older historical turns outside the tail-6 inline window
	// - att_3: 0 raw events (empty terminal turn -> complete=true, events=[])
	// - att_4: 2 raw_acp + 1 durable timeline acp.compact_done -> complete=true, 3 events
	// - att_5: exact 500 raw_acp events -> complete=true, 500 events (no extra empty HTTP page needed)
	// - att_6: 505 raw_acp events -> complete=false, truncated to first 500 ascending events
	// - att_7: 3 raw_acp events -> complete=true
	// - att_8: running turn with 2 raw_acp events -> complete=true
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		insertAttempt := func(id string, no int, trig protocol.TriggerKind, st protocol.AttemptState) error {
			_, e := tx.ExecContext(ctx, `
				INSERT INTO attempts (
					attempt_id, task_id, project_id, attempt_no, machine_id, adapter,
					trigger_kind, state, lease_token, lease_expires_at, started_at
				) VALUES (?, 'tsk_inline', 'proj-a', ?, 'hub-node', 'agy', ?, ?, ?, ?, ?)
			`, id, no, string(trig), string(st), "lease_"+id, now+60_000, now+int64(no)*100)
			return e
		}
		for i := 1; i <= 7; i++ {
			trig := protocol.TriggerFollowup
			if i == 1 {
				trig = protocol.TriggerInitial
			}
			if e := insertAttempt(fmt.Sprintf("att_%d", i), i, trig, protocol.AttemptSucceeded); e != nil {
				return e
			}
		}
		if e := insertAttempt("att_seal_hidden", 8, protocol.TriggerRolloverSeal, protocol.AttemptSucceeded); e != nil {
			return e
		}
		if e := insertAttempt("att_8", 9, protocol.TriggerFollowup, protocol.AttemptRunning); e != nil {
			return e
		}

		evCounter := 0
		insertRaw := func(attID string, kind protocol.EventKind, vis protocol.EventVisibility, text string) error {
			evCounter++
			_, e := tx.ExecContext(ctx, `
				INSERT INTO events (
					event_id, stream_id, project_id, task_id, attempt_id,
					actor_kind, actor_id, kind, visibility, payload_json, created_at
				) VALUES (?, ?, 'proj-a', 'tsk_inline', ?, 'runner', 'hub-node', ?, ?, ?, ?)
			`, fmt.Sprintf("ev_inline_%d", evCounter), attID, attID, string(kind), string(vis), fmt.Sprintf(`{"text":%q}`, text), now+int64(evCounter))
			return e
		}

		for _, oldID := range []string{"att_1", "att_2"} {
			if e := insertRaw(oldID, protocol.EventACPMessageBatch, protocol.VisibilityRawACP, "old-"+oldID); e != nil {
				return e
			}
		}
		// att_3 intentionally has 0 events.
		// att_4: raw + durable compact_done
		if e := insertRaw("att_4", protocol.EventACPThoughtBatch, protocol.VisibilityRawACP, "think-4"); e != nil {
			return e
		}
		if e := insertRaw("att_4", protocol.EventACPCompactDone, protocol.VisibilityTimeline, "compact-4"); e != nil {
			return e
		}
		if e := insertRaw("att_4", protocol.EventACPMessageBatch, protocol.VisibilityRawACP, "reply-4"); e != nil {
			return e
		}
		// att_5: exact 500 events
		for k := 1; k <= 500; k++ {
			if e := insertRaw("att_5", protocol.EventACPMessageBatch, protocol.VisibilityRawACP, fmt.Sprintf("m5-%d", k)); e != nil {
				return e
			}
		}
		// att_6: 505 events (> 500 page cap)
		for k := 1; k <= 505; k++ {
			if e := insertRaw("att_6", protocol.EventACPMessageBatch, protocol.VisibilityRawACP, fmt.Sprintf("m6-%d", k)); e != nil {
				return e
			}
		}
		// att_7: 3 events
		for k := 1; k <= 3; k++ {
			if e := insertRaw("att_7", protocol.EventACPMessageBatch, protocol.VisibilityRawACP, fmt.Sprintf("m7-%d", k)); e != nil {
				return e
			}
		}
		// att_seal_hidden: raw event that must NOT appear in visible attempts or RecentAttemptRaw
		if e := insertRaw("att_seal_hidden", protocol.EventACPMessageBatch, protocol.VisibilityRawACP, "hidden-seal"); e != nil {
			return e
		}
		// att_8: 2 events + 1 unrelated timeline event on another task advancing global seq
		for k := 1; k <= 2; k++ {
			if e := insertRaw("att_8", protocol.EventACPMessageBatch, protocol.VisibilityRawACP, fmt.Sprintf("m8-%d", k)); e != nil {
				return e
			}
		}
		_, e := tx.ExecContext(ctx, `
			INSERT INTO events (
				event_id, stream_id, project_id, actor_kind, actor_id, kind, visibility, payload_json, created_at
			) VALUES ('ev_global_tail', 'global', 'proj-a', 'system', 'hub', 'project.changed', 'audit', '{}', ?)
		`, now+99_999)
		return e
	})
	if err != nil {
		t.Fatalf("seed inline timeline data failed: %v", err)
	}

	maxSeq, err := s.MaxEventSeq(ctx)
	if err != nil {
		t.Fatalf("MaxEventSeq failed: %v", err)
	}

	// 1. Metadata-only callers (default GetTaskTimeline) must NOT load or serialize RecentAttemptRaw.
	lightTL, err := s.GetTaskTimeline(ctx, "tsk_inline", 0, false)
	if err != nil {
		t.Fatalf("GetTaskTimeline lightweight failed: %v", err)
	}
	if len(lightTL.Attempts) != 8 {
		t.Fatalf("expected 8 visible attempts, got %d", len(lightTL.Attempts))
	}
	if len(lightTL.RecentAttemptRaw) != 0 || len(lightTL.AttemptRawComplete) != 0 {
		t.Fatalf("expected default GetTaskTimeline to omit RecentAttemptRaw, got %d / %d", len(lightTL.RecentAttemptRaw), len(lightTL.AttemptRawComplete))
	}

	// 2. Conversation consumers opting in via InlineRecentRaw=true get the tail-6 inline raw snapshot.
	tl, err := s.GetTaskTimelineWithOptions(ctx, "tsk_inline", store.TimelineOptions{InlineRecentRaw: true})
	if err != nil {
		t.Fatalf("GetTaskTimelineWithOptions(InlineRecentRaw) failed: %v", err)
	}
	if tl.SnapshotSeq != maxSeq {
		t.Fatalf("expected SnapshotSeq=%d, got %d", maxSeq, tl.SnapshotSeq)
	}
	if len(tl.Attempts) != 8 {
		t.Fatalf("expected 8 visible attempts, got %d", len(tl.Attempts))
	}
	if len(tl.RecentAttemptRaw) != store.TimelineInlineRecentAttempts {
		t.Fatalf("expected %d inlined attempts, got %d", store.TimelineInlineRecentAttempts, len(tl.RecentAttemptRaw))
	}
	for _, excluded := range []string{"att_1", "att_2", "att_seal_hidden"} {
		if _, ok := tl.RecentAttemptRaw[excluded]; ok {
			t.Fatalf("expected %s to be excluded from RecentAttemptRaw", excluded)
		}
	}

	// Verify att_3 (0 events, complete=true, non-nil slice)
	if evs, ok := tl.RecentAttemptRaw["att_3"]; !ok || evs == nil || len(evs) != 0 || !tl.AttemptRawComplete["att_3"] {
		t.Fatalf("att_3 inline mismatch: ok=%v len=%d complete=%v", ok, len(evs), tl.AttemptRawComplete["att_3"])
	}
	// Verify att_4 includes durable acp.compact_done in ascending seq order
	if evs := tl.RecentAttemptRaw["att_4"]; len(evs) != 3 || !tl.AttemptRawComplete["att_4"] || evs[1].Kind != protocol.EventACPCompactDone {
		t.Fatalf("att_4 inline mismatch: len=%d complete=%v events=%+v", len(evs), tl.AttemptRawComplete["att_4"], evs)
	}
	// Verify att_5 (exact 500 events -> complete=true!)
	if evs := tl.RecentAttemptRaw["att_5"]; len(evs) != 500 || !tl.AttemptRawComplete["att_5"] {
		t.Fatalf("att_5 exact-500 mismatch: len=%d complete=%v", len(evs), tl.AttemptRawComplete["att_5"])
	}
	// Verify att_6 (505 events -> truncated to first 500 ascending, complete=false, seamlessly continues via ListAttemptRawEvents)
	att6Inline := tl.RecentAttemptRaw["att_6"]
	if len(att6Inline) != 500 || tl.AttemptRawComplete["att_6"] {
		t.Fatalf("att_6 >500 mismatch: len=%d complete=%v", len(att6Inline), tl.AttemptRawComplete["att_6"])
	}
	for i := 1; i < len(att6Inline); i++ {
		if att6Inline[i].Seq <= att6Inline[i-1].Seq {
			t.Fatalf("att_6 inline events not strictly ascending at %d", i)
		}
	}
	att6Rest, err := s.ListAttemptRawEvents(ctx, "att_6", att6Inline[len(att6Inline)-1].Seq, 500)
	if err != nil {
		t.Fatalf("ListAttemptRawEvents continuation failed: %v", err)
	}
	if len(att6Rest) != 5 || att6Rest[4].Payload["text"] != "m6-505" {
		t.Fatalf("expected 5 remaining events ending at m6-505, got len=%d %+v", len(att6Rest), att6Rest)
	}

	// Verify pagination pass (beforeSeq > 0) or IncludeRaw=true omits RecentAttemptRaw payload bloat
	olderTL, err := s.GetTaskTimelineWithOptions(ctx, "tsk_inline", store.TimelineOptions{BeforeSeq: maxSeq, InlineRecentRaw: true})
	if err != nil {
		t.Fatalf("GetTaskTimelineWithOptions(BeforeSeq) failed: %v", err)
	}
	if len(olderTL.RecentAttemptRaw) != 0 || len(olderTL.AttemptRawComplete) != 0 {
		t.Fatalf("expected RecentAttemptRaw omitted when beforeSeq > 0, got %d", len(olderTL.RecentAttemptRaw))
	}
	rawTL, err := s.GetTaskTimelineWithOptions(ctx, "tsk_inline", store.TimelineOptions{IncludeRaw: true, InlineRecentRaw: true})
	if err != nil {
		t.Fatalf("GetTaskTimelineWithOptions(IncludeRaw) failed: %v", err)
	}
	if len(rawTL.RecentAttemptRaw) != 0 || len(rawTL.AttemptRawComplete) != 0 {
		t.Fatalf("expected RecentAttemptRaw omitted when includeRaw=true, got %d", len(rawTL.RecentAttemptRaw))
	}
}

func TestGetTaskTimeline_PopulatesReplyKindsAndSkipsFoldedPatrolsInInlineBudget(t *testing.T) {
	t.Parallel()
	s := openTestStore(t)
	ctx := context.Background()

	paTask, _, err := s.EnsureHebi8MainTask(ctx, protocol.AdapterAgy)
	if err != nil {
		t.Fatalf("EnsureHebi8MainTask failed: %v", err)
	}
	taskID := paTask.TaskID
	now := time.Now().UnixMilli()

	// Seed 12 attempts on _pa:
	// - pa_1..pa_3: visible human turns (bus_say / prose / bus_say)
	// - pa_4: child_result wakeup that spoke via bus_say (visible -> MUST stay in budget)
	// - pa_5: visible human turn with native Detail prose
	// - pa_6..pa_9: 4 silent background patrols (child_result / schedule wakeup, thoughts/Done. only -> ReplyKind="none", skipped)
	// - pa_10: empty terminal voice_prewarm standby shell (ReplyKind="none", skipped)
	// - pa_11: voice_prewarm turn where assistant spoke via bus_say (ReplyKind="bus_say", visible -> MUST stay in budget)
	// - pa_12: active running human turn (ReplyKind="", visible -> MUST stay in budget)
	err = s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		insertAttempt := func(id string, no int, trig protocol.TriggerKind, actor protocol.ActorKind, prompt string, st protocol.AttemptState) error {
			trigPayload := fmt.Sprintf(`{"prompt":%q,"initiatorActorKind":%q}`, prompt, string(actor))
			_, e := tx.ExecContext(ctx, `
				INSERT INTO attempts (
					attempt_id, task_id, project_id, attempt_no, machine_id, adapter,
					trigger_kind, trigger_payload_json, state,
					lease_token, lease_expires_at, started_at
				) VALUES (?, ?, '_pa', ?, 'hub-node', 'agy', ?, ?, ?, ?, ?, ?)
			`, id, taskID, no, string(trig), trigPayload, string(st), "lease_"+id, now+60_000, now+int64(no)*100)
			return e
		}
		specs := []struct {
			id     string
			no     int
			trig   protocol.TriggerKind
			actor  protocol.ActorKind
			prompt string
			state  protocol.AttemptState
		}{
			{"pa_1", 1, protocol.TriggerInitial, protocol.ActorHuman, "hi 1", protocol.AttemptSucceeded},
			{"pa_2", 2, protocol.TriggerFollowup, protocol.ActorHuman, "hi 2", protocol.AttemptSucceeded},
			{"pa_3", 3, protocol.TriggerFollowup, protocol.ActorHuman, "hi 3", protocol.AttemptSucceeded},
			{"pa_4", 4, protocol.TriggerChildResult, protocol.ActorSystem, "[Bus Wakeup · direct_message]\nchild done", protocol.AttemptSucceeded},
			{"pa_5", 5, protocol.TriggerFollowup, protocol.ActorHuman, "show table", protocol.AttemptSucceeded},
			{"pa_6", 6, protocol.TriggerChildResult, protocol.ActorSystem, "[Bus Wakeup · direct_message]\npatrol 1", protocol.AttemptSucceeded},
			{"pa_7", 7, protocol.TriggerFollowup, protocol.ActorSystem, "[Bus Wakeup · schedule]\npatrol 2", protocol.AttemptSucceeded},
			{"pa_8", 8, protocol.TriggerChildResult, protocol.ActorSystem, "[Bus Wakeup · direct_message]\npatrol 3", protocol.AttemptSucceeded},
			{"pa_9", 9, protocol.TriggerFollowup, protocol.ActorSystem, "[Bus Wakeup · schedule]\npatrol 4", protocol.AttemptSucceeded},
			{"pa_10", 10, protocol.TriggerVoicePrewarm, protocol.ActorSystem, "", protocol.AttemptSucceeded},
			{"pa_11", 11, protocol.TriggerVoicePrewarm, protocol.ActorSystem, "", protocol.AttemptSucceeded},
			{"pa_12", 12, protocol.TriggerFollowup, protocol.ActorHuman, "live question", protocol.AttemptRunning},
		}
		for _, sp := range specs {
			if e := insertAttempt(sp.id, sp.no, sp.trig, sp.actor, sp.prompt, sp.state); e != nil {
				return e
			}
		}

		seqNo := 0
		insertEv := func(attID string, kind protocol.EventKind, payload string) error {
			seqNo++
			_, e := tx.ExecContext(ctx, `
				INSERT INTO events (
					event_id, stream_id, project_id, task_id, attempt_id,
					actor_kind, actor_id, kind, visibility, payload_json, created_at
				) VALUES (?, ?, '_pa', ?, ?, 'agent', 'agy', ?, 'raw_acp', ?, ?)
			`, fmt.Sprintf("ev_pa_%d", seqNo), attID, taskID, attID, string(kind), payload, now+int64(seqNo))
			return e
		}

		if e := insertEv("pa_1", protocol.EventACPMessageBatch, `{"source":"bus_say","text":"say 1"}`); e != nil {
			return e
		}
		if e := insertEv("pa_2", protocol.EventACPMessageBatch, `{"text":"prose 2"}`); e != nil {
			return e
		}
		if e := insertEv("pa_3", protocol.EventACPMessageBatch, `{"source":"bus_say","text":"say 3"}`); e != nil {
			return e
		}
		if e := insertEv("pa_4", protocol.EventACPMessageBatch, `{"source":"bus_say","text":"child summary"}`); e != nil {
			return e
		}
		if e := insertEv("pa_5", protocol.EventACPMessageBatch, `{"text":"detail markdown"}`); e != nil {
			return e
		}
		// Silent patrols: only thoughts or silent "Done." token
		if e := insertEv("pa_6", protocol.EventACPThoughtBatch, `{"text":"all quiet"}`); e != nil {
			return e
		}
		if e := insertEv("pa_7", protocol.EventACPMessageBatch, `{"text":"Done."}`); e != nil {
			return e
		}
		if e := insertEv("pa_8", protocol.EventACPThoughtBatch, `{"text":"still quiet"}`); e != nil {
			return e
		}
		// pa_9 and pa_10 have 0 raw events.
		if e := insertEv("pa_11", protocol.EventACPMessageBatch, `{"source":"bus_say","text":"voice reply"}`); e != nil {
			return e
		}
		if e := insertEv("pa_12", protocol.EventACPThoughtBatch, `{"text":"thinking live"}`); e != nil {
			return e
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed _pa attempts failed: %v", err)
	}

	tl, err := s.GetTaskTimelineWithOptions(ctx, taskID, store.TimelineOptions{InlineRecentRaw: true})
	if err != nil {
		t.Fatalf("GetTaskTimelineWithOptions failed: %v", err)
	}

	wantReplyKind := map[string]protocol.AttemptReplyKind{
		"pa_1":  protocol.AttemptReplyBusSay,
		"pa_2":  protocol.AttemptReplyProse,
		"pa_3":  protocol.AttemptReplyBusSay,
		"pa_4":  protocol.AttemptReplyBusSay,
		"pa_5":  protocol.AttemptReplyProse,
		"pa_6":  protocol.AttemptReplyNone,
		"pa_7":  protocol.AttemptReplyNone,
		"pa_8":  protocol.AttemptReplyNone,
		"pa_9":  protocol.AttemptReplyNone,
		"pa_10": protocol.AttemptReplyNone,
		"pa_11": protocol.AttemptReplyBusSay,
		"pa_12": "",
	}
	for _, att := range tl.Attempts {
		if got, want := att.ReplyKind, wantReplyKind[att.AttemptID]; got != want {
			t.Fatalf("attempt %s ReplyKind=%q, want %q", att.AttemptID, got, want)
		}
	}

	// Tail-6 visible inline budget must skip pa_6..pa_10 and cover pa_2, pa_3, pa_4, pa_5, pa_11, pa_12.
	wantInlined := []string{"pa_2", "pa_3", "pa_4", "pa_5", "pa_11", "pa_12"}
	if len(tl.RecentAttemptRaw) != len(wantInlined) {
		t.Fatalf("RecentAttemptRaw count=%d, want %d (%v)", len(tl.RecentAttemptRaw), len(wantInlined), tl.RecentAttemptRaw)
	}
	for _, id := range wantInlined {
		if _, ok := tl.RecentAttemptRaw[id]; !ok {
			t.Fatalf("expected visible turn %s in RecentAttemptRaw", id)
		}
	}
	for _, skipped := range []string{"pa_1", "pa_6", "pa_7", "pa_8", "pa_9", "pa_10"} {
		if _, ok := tl.RecentAttemptRaw[skipped]; ok {
			t.Fatalf("expected %s excluded from RecentAttemptRaw", skipped)
		}
	}

	// Verify non-PA subscribed_wakeup inline budget: ReplyKind="none" (single or chunked Done.,
	// thoughts/commentary only) is skipped and never evicts real visible turns, while ReplyKind="prose"
	// (substantive Markdown report, including after a prior commentary message) stays in the tail-6 inline budget.
	seedTask(t, s, "tsk_sub_inline", "proj-a")
	err = s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		insertSub := func(id string, no int, mode string, actor protocol.ActorKind, prompt string) error {
			trigPayload := fmt.Sprintf(`{"prompt":%q,"initiatorActorKind":%q}`, prompt, string(actor))
			_, e := tx.ExecContext(ctx, `
				INSERT INTO attempts (
					attempt_id, task_id, project_id, attempt_no, machine_id, adapter,
					trigger_kind, trigger_payload_json, turn_presence_mode, state,
					lease_token, lease_expires_at, started_at
				) VALUES (?, 'tsk_sub_inline', 'proj-a', ?, 'hub-node', 'agy', 'followup', ?, ?, 'succeeded', ?, ?, ?)
			`, id, no, trigPayload, mode, "lease_"+id, now+60_000, now+int64(no)*100)
			return e
		}
		for i := 1; i <= 5; i++ {
			if e := insertSub(fmt.Sprintf("sub_h%d", i), i, protocol.TurnPresenceHumanPresent, protocol.ActorHuman, fmt.Sprintf("q%d", i)); e != nil {
				return e
			}
		}
		if e := insertSub("sub_prose", 6, protocol.TurnPresenceSubscribedWakeup, protocol.ActorSystem, "[Bus Wakeup · child_result]\nreport"); e != nil {
			return e
		}
		if e := insertSub("sub_silent_done", 7, protocol.TurnPresenceSubscribedWakeup, protocol.ActorSystem, "[Bus Wakeup · timer]\ncheck"); e != nil {
			return e
		}
		if e := insertSub("sub_silent_chunked", 8, protocol.TurnPresenceSubscribedWakeup, protocol.ActorSystem, "[Bus Wakeup · timer]\nchunked check"); e != nil {
			return e
		}
		if e := insertSub("sub_silent_empty", 9, protocol.TurnPresenceSubscribedWakeup, protocol.ActorSystem, "[Bus Wakeup · timer]\ncheck 2"); e != nil {
			return e
		}

		seqNo := 0
		insertSubEv := func(attID string, kind protocol.EventKind, payload string) error {
			seqNo++
			_, e := tx.ExecContext(ctx, `
				INSERT INTO events (
					event_id, stream_id, project_id, task_id, attempt_id,
					actor_kind, actor_id, kind, visibility, payload_json, created_at
				) VALUES (?, ?, 'proj-a', 'tsk_sub_inline', ?, 'agent', 'agy', ?, 'raw_acp', ?, ?)
			`, fmt.Sprintf("ev_sub_%d", seqNo), attID, attID, string(kind), payload, now+int64(seqNo))
			return e
		}
		for i := 1; i <= 5; i++ {
			if e := insertSubEv(fmt.Sprintf("sub_h%d", i), protocol.EventACPMessageBatch, fmt.Sprintf(`{"text":"ans %d"}`, i)); e != nil {
				return e
			}
		}
		// Prior commentary messageId="a" followed by unphased substantive prose messageId="b" -> ReplyKind="prose".
		if e := insertSubEv("sub_prose", protocol.EventACPMessageBatch, `{"messageId":"a","phase":"commentary","text":"Checking logs..."}`); e != nil {
			return e
		}
		if e := insertSubEv("sub_prose", protocol.EventACPMessageBatch, `{"messageId":"b","text":"## Report\nAll findings ready."}`); e != nil {
			return e
		}
		if e := insertSubEv("sub_silent_done", protocol.EventACPMessageBatch, `{"text":"Done."}`); e != nil {
			return e
		}
		// Chunked silent close ("Done" + ".") must merge before silent-close classification -> ReplyKind="none".
		if e := insertSubEv("sub_silent_chunked", protocol.EventACPMessageBatch, `{"messageId":"m_chunk","text":"Done"}`); e != nil {
			return e
		}
		if e := insertSubEv("sub_silent_chunked", protocol.EventACPMessageBatch, `{"messageId":"m_chunk","text":"."}`); e != nil {
			return e
		}
		if e := insertSubEv("sub_silent_empty", protocol.EventACPThoughtBatch, `{"text":"quiet"}`); e != nil {
			return e
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed subscribed_wakeup inline data failed: %v", err)
	}
	subTL, err := s.GetTaskTimelineWithOptions(ctx, "tsk_sub_inline", store.TimelineOptions{InlineRecentRaw: true})
	if err != nil {
		t.Fatalf("GetTaskTimelineWithOptions(tsk_sub_inline) failed: %v", err)
	}
	gotSubKinds := make(map[string]protocol.AttemptReplyKind, len(subTL.Attempts))
	for _, a := range subTL.Attempts {
		gotSubKinds[a.AttemptID] = a.ReplyKind
	}
	if gotSubKinds["sub_prose"] != protocol.AttemptReplyProse ||
		gotSubKinds["sub_silent_done"] != protocol.AttemptReplyNone ||
		gotSubKinds["sub_silent_chunked"] != protocol.AttemptReplyNone ||
		gotSubKinds["sub_silent_empty"] != protocol.AttemptReplyNone {
		t.Fatalf("unexpected subscribed_wakeup replyKinds: %+v", gotSubKinds)
	}
	// All 5 visible human turns + sub_prose = exact 6 tail slots; chunked/single Done. must not evict sub_h1.
	for _, wantID := range []string{"sub_h1", "sub_h2", "sub_h3", "sub_h4", "sub_h5", "sub_prose"} {
		if _, ok := subTL.RecentAttemptRaw[wantID]; !ok {
			t.Fatalf("expected visible turn %s in RecentAttemptRaw", wantID)
		}
	}
	for _, skipped := range []string{"sub_silent_done", "sub_silent_chunked", "sub_silent_empty"} {
		if _, ok := subTL.RecentAttemptRaw[skipped]; ok {
			t.Fatalf("expected silent subscribed_wakeup %s excluded from RecentAttemptRaw", skipped)
		}
	}
}

func TestGetTaskTimeline_PopulatesAttemptInputIDsExcludingInTurnInputsAndSupportsHighContextInputLimit(t *testing.T) {
	t.Parallel()
	s := openTestStore(t)
	ctx := context.Background()
	seedTask(t, s, "tsk_inp_ids", "proj-a")
	now := time.Now().UnixMilli()

	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		insertAttempt := func(id string, no int, trig protocol.TriggerKind) error {
			_, e := tx.ExecContext(ctx, `
				INSERT INTO attempts (
					attempt_id, task_id, project_id, attempt_no, machine_id, adapter,
					trigger_kind, trigger_payload_json, state,
					lease_token, lease_expires_at, started_at
				) VALUES (?, 'tsk_inp_ids', 'proj-a', ?, 'hub-node', 'agy', ?, '{}', 'succeeded', ?, ?, ?)
			`, id, no, string(trig), "lease_"+id, now+60_000, now+int64(no)*100)
			return e
		}
		if e := insertAttempt("att_i1", 1, protocol.TriggerInitial); e != nil {
			return e
		}
		if e := insertAttempt("att_i2", 2, protocol.TriggerFollowup); e != nil {
			return e
		}
		if e := insertAttempt("att_i3", 3, protocol.TriggerFollowup); e != nil {
			return e
		}

		// att_i1: leading context input inp_lead_1 + mid-turn injected inp_mid_1 (present in task_context_inputs,
		// task_pending_inputs, and attempt.input_injected -> MUST be in InTurnInputs and EXCLUDED from att_i1.InputIDs).
		if _, e := tx.ExecContext(ctx, `
			INSERT INTO task_context_inputs (
				input_id, task_id, attempt_id, turn_no, actor_kind, actor_id, provenance,
				raw_body, raw_sha256, parts_json, has_verified_human, created_at
			) VALUES
				('inp_lead_1', 'tsk_inp_ids', 'att_i1', 1, 'human', 'user', 'human_direct', 'first msg', 'h1', '[]', 1, ?),
				('inp_mid_1',  'tsk_inp_ids', 'att_i1', 2, 'human', 'user', 'human_direct', 'mid msg',   'h2', '[]', 1, ?),
				('inp_lead_2', 'tsk_inp_ids', 'att_i2', 3, 'human', 'user', 'human_direct', 'second msg','h3', '[]', 1, ?)
		`, now+1, now+2, now+3); e != nil {
			return e
		}

		// Pending inputs:
		// - inp_mid_1: dispatched mid-turn into att_i1 (via attempt.input_injected) -> excluded from att_i1.InputIDs
		// - inp_lead_2: also dispatched into att_i2 (duplicate of task_context_inputs) -> deduplicated
		// - inp_pending_2b: second dispatched leading input on att_i2 -> appended after inp_lead_2
		// - inp_pending_3: dispatched leading input on att_i3 (only in task_pending_inputs) -> included
		// - inp_queued_4: still queued -> excluded
		if _, e := tx.ExecContext(ctx, `
			INSERT INTO task_pending_inputs (
				input_id, task_id, project_id, kind, source, body, payload_json, position, state, created_at, updated_at, dispatched_attempt_id
			) VALUES
				('inp_mid_1',      'tsk_inp_ids', 'proj-a', 'followup', 'human', 'mid msg',   '{}', 1, 'dispatched', ?, ?, 'att_i1'),
				('inp_lead_2',     'tsk_inp_ids', 'proj-a', 'followup', 'human', 'second msg','{}', 1, 'dispatched', ?, ?, 'att_i2'),
				('inp_pending_2b', 'tsk_inp_ids', 'proj-a', 'followup', 'human', 'extra msg', '{}', 2, 'dispatched', ?, ?, 'att_i2'),
				('inp_pending_3',  'tsk_inp_ids', 'proj-a', 'followup', 'human', 'third msg', '{}', 1, 'dispatched', ?, ?, 'att_i3'),
				('inp_queued_4',   'tsk_inp_ids', 'proj-a', 'followup', 'human', 'queued msg','{}', 1, 'queued',     ?, ?, NULL)
		`, now+2, now+2, now+3, now+3, now+4, now+4, now+5, now+5, now+6, now+6); e != nil {
			return e
		}

		if _, e := tx.ExecContext(ctx, `
			INSERT INTO events (
				event_id, stream_id, project_id, task_id, attempt_id,
				actor_kind, actor_id, kind, visibility, payload_json, created_at
			) VALUES (
				'ev_inj_mid_1', 'task:tsk_inp_ids', 'proj-a', 'tsk_inp_ids', 'att_i1',
				'human', 'in_turn_inject', 'attempt.input_injected', 'timeline',
				'{"inputId":"inp_mid_1","body":"mid msg","source":"human","mechanism":"hook"}', ?
			)
		`, now+2); e != nil {
			return e
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed attempt input ids failed: %v", err)
	}

	tl, err := s.GetTaskTimeline(ctx, "tsk_inp_ids", 0, false)
	if err != nil {
		t.Fatalf("GetTaskTimeline failed: %v", err)
	}
	if len(tl.InTurnInputs) != 1 || tl.InTurnInputs[0].InputID != "inp_mid_1" {
		t.Fatalf("expected inp_mid_1 in InTurnInputs, got %+v", tl.InTurnInputs)
	}

	gotByAttempt := make(map[string][]string, len(tl.Attempts))
	for _, att := range tl.Attempts {
		gotByAttempt[att.AttemptID] = att.InputIDs
	}
	wantByAttempt := map[string][]string{
		"att_i1": {"inp_lead_1"},
		"att_i2": {"inp_lead_2", "inp_pending_2b"},
		"att_i3": {"inp_pending_3"},
	}
	for aid, want := range wantByAttempt {
		got := gotByAttempt[aid]
		if len(got) != len(want) {
			t.Fatalf("attempt %s InputIDs=%v, want %v", aid, got, want)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("attempt %s InputIDs[%d]=%q, want %q (full=%v)", aid, i, got[i], want[i], got)
			}
		}
	}

	// Verify ListTaskContextInputs supports limit > 200 (up to 1000) while defaulting limit <= 0 to 50.
	seedTask(t, s, "tsk_ctx_limit", "proj-a")
	err = s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		for i := 1; i <= 250; i++ {
			if _, e := tx.ExecContext(ctx, `
				INSERT INTO task_context_inputs (
					input_id, task_id, attempt_id, turn_no, actor_kind, actor_id, provenance,
					raw_body, raw_sha256, parts_json, has_verified_human, created_at
				) VALUES (?, 'tsk_ctx_limit', '', ?, 'human', 'user', 'human_direct', ?, ?, '[]', 1, ?)
			`, fmt.Sprintf("inp_bulk_%03d", i), i, fmt.Sprintf("msg %d", i), fmt.Sprintf("sha_%d", i), now+int64(i)); e != nil {
				return e
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed 250 context inputs failed: %v", err)
	}

	defaultRecs, err := s.ListTaskContextInputs(ctx, "tsk_ctx_limit", 0)
	if err != nil {
		t.Fatalf("ListTaskContextInputs(0) failed: %v", err)
	}
	if len(defaultRecs) != 50 {
		t.Fatalf("expected default limit=50 rows, got %d", len(defaultRecs))
	}

	highRecs, err := s.ListTaskContextInputs(ctx, "tsk_ctx_limit", 250)
	if err != nil {
		t.Fatalf("ListTaskContextInputs(250) failed: %v", err)
	}
	if len(highRecs) != 250 {
		t.Fatalf("expected 250 rows when limit=250, got %d", len(highRecs))
	}
	if highRecs[0].InputID != "inp_bulk_001" || highRecs[249].InputID != "inp_bulk_250" {
		t.Fatalf("expected chronological ordering inp_bulk_001..inp_bulk_250, got %q..%q", highRecs[0].InputID, highRecs[249].InputID)
	}

	clampedRecs, err := s.ListTaskContextInputs(ctx, "tsk_ctx_limit", 2000)
	if err != nil {
		t.Fatalf("ListTaskContextInputs(2000) failed: %v", err)
	}
	if len(clampedRecs) != 250 {
		t.Fatalf("expected upper clamp=1000 to return all 250 seeded rows (not reset to 50), got %d", len(clampedRecs))
	}
}
