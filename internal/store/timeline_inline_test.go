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
