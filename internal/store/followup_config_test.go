package store_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"testing"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

func TestFollowupPreferencesAndQueuedOneShotPermission(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s := openTestStore(t)
	task, err := s.CreateTask(ctx, store.CreateTaskParams{ProjectID: "proj-a", Goal: "preferences", MachineID: "hub-node", Adapter: protocol.AdapterClaude})
	if err != nil {
		t.Fatal(err)
	}
	id := task.Task.TaskID
	submit := func(cfg map[string]string, full bool) store.SubmitFollowupResult {
		t.Helper()
		res, err := s.SubmitFollowupAtomic(ctx, store.SubmitFollowupParams{TaskID: id, Body: "continue", MachineID: "hub-node", Mode: protocol.FollowupModeQueue, DesiredConfig: cfg, ExplicitFullPermission: full})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	assertDefaults := func(want map[string]string) {
		t.Helper()
		tl, err := s.GetTaskTimeline(ctx, id, 0, false)
		if err != nil || !maps.Equal(tl.RuntimeConfig, want) {
			t.Fatalf("timeline defaults %v, want %v (%v)", tl.RuntimeConfig, want, err)
		}
	}
	done := func(att *store.AttemptRecord) {
		t.Helper()
		_, err := s.IngestOutboxBatch(ctx, "hub-node", "runner-test", protocol.AttemptOutboxBatchFrame{AttemptID: att.AttemptID, LeaseToken: att.LeaseToken, Items: []protocol.OutboxItem{{OutboxSeq: 1, EventID: "done_" + att.AttemptID, FrameType: protocol.OutboxFrameState, Payload: map[string]any{"state": "succeeded", "completionSource": "prompt_end_turn"}}}})
		if err != nil {
			t.Fatal(err)
		}
	}
	next := func(input *protocol.PendingInput) *store.AttemptRecord {
		t.Helper()
		pi, att, _, err := s.ConsumeNextPendingInput(ctx, store.ConsumeNextPendingInputParams{TaskID: id, MachineID: "hub-node"})
		if err != nil || pi == nil || att == nil || pi.InputID != input.InputID {
			t.Fatalf("consume %v, %v", pi, err)
		}
		return att
	}
	safe := map[string]string{"mode": "auto", "model": "model-a", "thought_level": "high"}
	first := submit(safe, false).Attempt
	assertDefaults(safe)
	done(first)
	inherited := submit(nil, false).Attempt
	if !maps.Equal(inherited.DesiredConfig, safe) {
		t.Fatal(inherited.DesiredConfig)
	}
	full := submit(map[string]string{"mode": "full", "extra": "turn-only"}, true).PendingInput
	assertDefaults(safe)
	updated := map[string]string{"mode": "auto", "model": "model-a", "reasoning_effort": "low"}
	later := submit(map[string]string{"reasoning_effort": "low"}, false).PendingInput
	assertDefaults(updated)
	done(inherited)
	attempt := next(full)
	var payload map[string]any
	if err := json.Unmarshal([]byte(attempt.TriggerPayloadJSON), &payload); err != nil {
		t.Fatal(err)
	}
	if attempt.DesiredConfig["mode"] != "full" || attempt.DesiredConfig["thought_level"] != "high" || payload["explicitFullPermission"] != true {
		t.Fatalf("queued full attempt: %v %v", attempt.DesiredConfig, payload)
	}
	assertDefaults(updated)
	done(attempt)
	attempt = next(later)
	if !maps.Equal(attempt.DesiredConfig, updated) {
		t.Fatalf("queued safe attempt %v", attempt.DesiredConfig)
	}
	done(attempt)
	for _, mode := range []string{"FuLL", "bYPass", "bypassPermissions", "AGENT-FULL-ACCESS", " YOLO "} {
		one := submit(map[string]string{"mode": mode}, true).Attempt
		if !protocol.IsFullBypassMode(one.DesiredConfig["mode"]) {
			t.Fatal(one.DesiredConfig)
		}
		assertDefaults(updated)
		done(one)
	}
	last := submit(nil, false).Attempt
	if !maps.Equal(last.DesiredConfig, updated) {
		t.Fatal(last.DesiredConfig)
	}
	payload = nil
	if err := json.Unmarshal([]byte(last.TriggerPayloadJSON), &payload); err != nil || payload["explicitFullPermission"] != nil {
		t.Fatal(payload, err)
	}
}

func TestAgyYoloPersistsUntilModeChanged(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s := openTestStore(t)
	task, err := s.CreateTask(ctx, store.CreateTaskParams{ProjectID: "proj-a", Goal: "agy yolo", MachineID: "hub-node", Adapter: protocol.AdapterAgy, DesiredConfig: map[string]string{"mode": "yolo"}, TriggerPayload: map[string]any{"explicitFullPermission": true}, CreateAttempt: true, Prompt: "start"})
	if err != nil {
		t.Fatal(err)
	}
	id := task.Task.TaskID
	submit := func(cfg map[string]string, full bool) *store.AttemptRecord {
		t.Helper()
		res, err := s.SubmitFollowupAtomic(ctx, store.SubmitFollowupParams{TaskID: id, Body: "continue", MachineID: "hub-node", Mode: protocol.FollowupModeQueue, DesiredConfig: cfg, ExplicitFullPermission: full})
		if err != nil {
			t.Fatal(err)
		}
		if res.Attempt == nil {
			t.Fatal("expected immediate attempt")
		}
		return res.Attempt
	}
	done := func(att *store.AttemptRecord) {
		t.Helper()
		_, err := s.IngestOutboxBatch(ctx, "hub-node", "runner-test", protocol.AttemptOutboxBatchFrame{AttemptID: att.AttemptID, LeaseToken: att.LeaseToken, Items: []protocol.OutboxItem{{OutboxSeq: 1, EventID: "done_" + att.AttemptID, FrameType: protocol.OutboxFrameState, Payload: map[string]any{"state": "succeeded", "completionSource": "prompt_end_turn"}}}})
		if err != nil {
			t.Fatal(err)
		}
	}
	first := task.Attempt
	if first == nil {
		t.Fatal("missing initial attempt")
	}
	done(first)
	for _, cfg := range []map[string]string{nil, {"model": "model-b"}, {"thought_level": "high"}} {
		att := submit(cfg, false)
		var payload map[string]any
		if err := json.Unmarshal([]byte(att.TriggerPayloadJSON), &payload); err != nil {
			t.Fatal(err)
		}
		if att.DesiredConfig["mode"] != "yolo" || payload["explicitFullPermission"] != true {
			t.Fatalf("agy YOLO lost: cfg=%v payload=%v", att.DesiredConfig, payload)
		}
		done(att)
	}
	off := submit(map[string]string{"mode": "default"}, false)
	if off.DesiredConfig["mode"] != "default" {
		t.Fatal(off.DesiredConfig)
	}
	done(off)
	later := submit(nil, false)
	if later.DesiredConfig["mode"] != "default" {
		t.Fatal(later.DesiredConfig)
	}
}

func TestAgyYoloDispatchAnnotationsCrossAdapterAndQueueNoRewind(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s := openTestStore(t)

	// 1. P0 #1 + P1 #2: Idle agy YOLO task created with unnormalized " YOLO " -> DispatchAnnotations sets explicitFullPermission=true.
	task, err := s.CreateTask(ctx, store.CreateTaskParams{
		ProjectID:      "proj-a",
		Goal:           "agy yolo review",
		MachineID:      "hub-node",
		Adapter:        protocol.AdapterAgy,
		DesiredConfig:  map[string]string{"mode": " YOLO "},
		TriggerPayload: map[string]any{"explicitFullPermission": true},
		CreateAttempt:  true,
		Prompt:         "start",
	})
	if err != nil {
		t.Fatal(err)
	}
	id := task.Task.TaskID
	if task.Attempt.DesiredConfig["mode"] != "yolo" {
		t.Fatalf("expected normalized initial mode=yolo, got %v", task.Attempt.DesiredConfig)
	}
	finishAtt := func(att *store.AttemptRecord) {
		t.Helper()
		_, err := s.IngestOutboxBatch(ctx, "hub-node", "runner-test", protocol.AttemptOutboxBatchFrame{
			AttemptID:  att.AttemptID,
			LeaseToken: att.LeaseToken,
			Items: []protocol.OutboxItem{{
				OutboxSeq: 1,
				EventID:   "done_" + att.AttemptID,
				FrameType: protocol.OutboxFrameState,
				Payload:   map[string]any{"state": "succeeded", "completionSource": "prompt_end_turn"},
			}},
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	finishAtt(task.Attempt)
	dlv, _, err := s.PromoteAttemptFolderDelivery(ctx, *task.Attempt, "folder:proj-a", "initial delivery", nil, 1, 5, 0, "human")
	if err != nil {
		t.Fatal(err)
	}

	ann, _, _, err := s.CreateAnnotation(ctx, store.CreateAnnotationParams{
		DeliveryID: dlv.DeliveryID,
		Source:     protocol.AnnotationSourceDiffDrawer,
		Anchor:     protocol.AnnotationAnchor{Path: "main.go", StartLine: 1, EndLine: 2},
		Body:       "fix this",
		ActorID:    "human",
	})
	if err != nil {
		t.Fatal(err)
	}
	dispRes, err := s.DispatchAnnotations(ctx, store.DispatchAnnotationsParams{
		TaskID:        id,
		AnnotationIDs: []string{ann.AnnotationID},
		MachineID:     "hub-node",
		Adapter:       protocol.AdapterAgy,
	})
	if err != nil {
		t.Fatal(err)
	}
	if dispRes.Attempt == nil {
		t.Fatal("expected immediate attempt for idle task annotation dispatch")
	}
	var annPayload map[string]any
	if err := json.Unmarshal([]byte(dispRes.Attempt.TriggerPayloadJSON), &annPayload); err != nil {
		t.Fatal(err)
	}
	if dispRes.Attempt.DesiredConfig["mode"] != "yolo" || annPayload["explicitFullPermission"] != true {
		t.Fatalf("DispatchAnnotations lost agy YOLO authorization: cfg=%v payload=%v", dispRes.Attempt.DesiredConfig, annPayload)
	}

	// 2. P1 #4: While busy on dispRes.Attempt, enqueue an older Claude followup, then enqueue a newer agy YOLO followup.
	// Dequeuing the older Claude item MUST NOT rewind the newer persisted agy YOLO defaults!
	claudeQueued, err := s.SubmitFollowupAtomic(ctx, store.SubmitFollowupParams{
		TaskID:        id,
		Body:          "older claude item",
		MachineID:     "hub-node",
		Adapter:       protocol.AdapterClaude,
		Mode:          protocol.FollowupModeQueue,
		DesiredConfig: map[string]string{"model": "claude-sonnet"},
	})
	if err != nil || claudeQueued.PendingInput == nil {
		t.Fatalf("enqueue claude: res=%+v err=%v", claudeQueued, err)
	}
	agyQueued, err := s.SubmitFollowupAtomic(ctx, store.SubmitFollowupParams{
		TaskID:                 id,
		Body:                   "newer agy yolo item",
		MachineID:              "hub-node",
		Adapter:                protocol.AdapterAgy,
		Mode:                   protocol.FollowupModeQueue,
		DesiredConfig:          map[string]string{"mode": " YOLO "},
		ExplicitFullPermission: true,
	})
	if err != nil || agyQueued.PendingInput == nil {
		t.Fatalf("enqueue agy yolo: res=%+v err=%v", agyQueued, err)
	}
	finishAtt(dispRes.Attempt)

	// Dequeue older Claude item (explicitly passing AdapterClaude as scheduler does).
	pi1, attClaude, _, err := s.ConsumeNextPendingInput(ctx, store.ConsumeNextPendingInputParams{
		TaskID:    id,
		MachineID: "hub-node",
		Adapter:   protocol.AdapterClaude,
	})
	if err != nil || pi1 == nil || attClaude == nil {
		t.Fatalf("consume claude item: pi=%v att=%v err=%v", pi1, attClaude, err)
	}
	if attClaude.Adapter != protocol.AdapterClaude || attClaude.DesiredConfig["mode"] != "" {
		t.Fatalf("claude item got unexpected adapter/mode: %s %v", attClaude.Adapter, attClaude.DesiredConfig)
	}
	// Newer persisted agy YOLO defaults MUST remain intact on the task!
	defaults, _, err := s.GetTaskExecutionDefaults(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if defaults["mode"] != "yolo" {
		t.Fatalf("ConsumeNextPendingInput rewound newer agy YOLO default: %v", defaults)
	}
	finishAtt(attClaude)

	// Dequeue newer agy YOLO item.
	pi2, attAgy, _, err := s.ConsumeNextPendingInput(ctx, store.ConsumeNextPendingInputParams{
		TaskID:    id,
		MachineID: "hub-node",
		Adapter:   protocol.AdapterAgy,
	})
	if err != nil || pi2 == nil || attAgy == nil {
		t.Fatalf("consume agy item: pi=%v att=%v err=%v", pi2, attAgy, err)
	}
	var agyPayload map[string]any
	_ = json.Unmarshal([]byte(attAgy.TriggerPayloadJSON), &agyPayload)
	if attAgy.DesiredConfig["mode"] != "yolo" || agyPayload["explicitFullPermission"] != true {
		t.Fatalf("newer agy item lost YOLO: cfg=%v payload=%v", attAgy.DesiredConfig, agyPayload)
	}
	finishAtt(attAgy)

	// 3. P0 #3: Cross-adapter switch updates preferred_adapter & clears incompatible config cleanly.
	task2, err := s.CreateTask(ctx, store.CreateTaskParams{
		ProjectID:     "proj-a",
		Goal:          "cross adapter",
		MachineID:     "hub-node",
		Adapter:       protocol.AdapterClaude,
		CreateAttempt: true,
		Prompt:        "claude start",
	})
	if err != nil {
		t.Fatal(err)
	}
	finishAtt(task2.Attempt)

	// Switch Claude -> agy YOLO
	swAgy, err := s.SubmitFollowupAtomic(ctx, store.SubmitFollowupParams{
		TaskID:                 task2.Task.TaskID,
		Body:                   "switch to agy yolo",
		MachineID:              "hub-node",
		Adapter:                protocol.AdapterAgy,
		Mode:                   protocol.FollowupModeQueue,
		DesiredConfig:          map[string]string{"mode": "yolo"},
		ExplicitFullPermission: true,
	})
	if err != nil || swAgy.Attempt == nil {
		t.Fatalf("switch to agy: res=%+v err=%v", swAgy, err)
	}
	tlAgy, err := s.GetTaskTimeline(ctx, task2.Task.TaskID, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	if tlAgy.Task.PreferredAdapter != protocol.AdapterAgy || tlAgy.RuntimeConfig["mode"] != "yolo" {
		t.Fatalf("expected preferredAdapter=agy & mode=yolo after switch, got adapter=%s cfg=%v", tlAgy.Task.PreferredAdapter, tlAgy.RuntimeConfig)
	}
	finishAtt(swAgy.Attempt)

	// Switch back agy YOLO -> Claude (plain followup)
	swClaude, err := s.SubmitFollowupAtomic(ctx, store.SubmitFollowupParams{
		TaskID:    task2.Task.TaskID,
		Body:      "back to claude",
		MachineID: "hub-node",
		Adapter:   protocol.AdapterClaude,
		Mode:      protocol.FollowupModeQueue,
	})
	if err != nil || swClaude.Attempt == nil {
		t.Fatalf("switch back to claude: res=%+v err=%v", swClaude, err)
	}
	tlClaude, err := s.GetTaskTimeline(ctx, task2.Task.TaskID, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	if tlClaude.Task.PreferredAdapter != protocol.AdapterClaude || tlClaude.RuntimeConfig["mode"] != "" {
		t.Fatalf("expected preferredAdapter=claude & empty mode after switch back, got adapter=%s cfg=%v", tlClaude.Task.PreferredAdapter, tlClaude.RuntimeConfig)
	}
}

func TestSlashCommandsTimelineLatestAttemptAdapterAndWSEventFilter(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s := openTestStore(t)

	task, err := s.CreateTask(ctx, store.CreateTaskParams{
		ProjectID:     "proj-a",
		Goal:          "commands discovery",
		MachineID:     "hub-node",
		Adapter:       protocol.AdapterAgy,
		CreateAttempt: true,
		Prompt:        "start",
	})
	if err != nil {
		t.Fatal(err)
	}
	// Mark initial agy attempt done and create a second attempt on claude WITHOUT updating preferred_adapter (simulates legacy DB row).
	_, err = s.IngestOutboxBatch(ctx, "hub-node", "runner-test", protocol.AttemptOutboxBatchFrame{
		AttemptID:  task.Attempt.AttemptID,
		LeaseToken: task.Attempt.LeaseToken,
		Items: []protocol.OutboxItem{
			{
				OutboxSeq: 1,
				EventID:   "ev_agy_cmds",
				FrameType: protocol.OutboxFrameEvents,
				Payload: map[string]any{
					"kind":       string(protocol.EventACPCommandsUpdate),
					"visibility": string(protocol.VisibilityRawACP),
					"actorKind":  string(protocol.ActorAgent),
					"actorId":    string(protocol.AdapterAgy),
					"payload":    map[string]any{"commands": []map[string]any{{"name": "compact", "source": "acp"}}},
				},
			},
			{
				OutboxSeq: 2,
				EventID:   "ev_agy_done",
				FrameType: protocol.OutboxFrameState,
				Payload:   map[string]any{"state": "succeeded", "completionSource": "prompt_end_turn"},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	_, att2, _, err := s.CreateNextAttempt(ctx, store.CreateNextAttemptParams{
		TaskID:      task.Task.TaskID,
		MachineID:   "hub-node",
		Adapter:     protocol.AdapterClaude,
		TriggerKind: protocol.TriggerFollowup,
		Prompt:      "claude turn",
	})
	if err != nil {
		t.Fatal(err)
	}
	afterSeq, err := s.MaxEventSeq(ctx)
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.IngestOutboxBatch(ctx, "hub-node", "runner-test", protocol.AttemptOutboxBatchFrame{
		AttemptID:  att2.AttemptID,
		LeaseToken: att2.LeaseToken,
		Items: []protocol.OutboxItem{
			{
				OutboxSeq: 1,
				EventID:   "ev_claude_cmds",
				FrameType: protocol.OutboxFrameEvents,
				Payload: map[string]any{
					"kind":       string(protocol.EventACPCommandsUpdate),
					"visibility": string(protocol.VisibilityRawACP),
					"actorKind":  string(protocol.ActorAgent),
					"actorId":    string(protocol.AdapterClaude),
					"payload":    map[string]any{"commands": []map[string]any{{"name": "review", "source": "acp"}}},
				},
			},
			{
				OutboxSeq: 2,
				EventID:   "ev_compact_tl",
				FrameType: protocol.OutboxFrameEvents,
				Payload: map[string]any{
					"kind":       string(protocol.EventACPCompactDone),
					"visibility": string(protocol.VisibilityTimeline),
					"actorKind":  string(protocol.ActorAgent),
					"actorId":    string(protocol.AdapterClaude),
					"payload":    map[string]any{"status": "completed", "summary": "done"},
				},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. GetTaskTimeline MUST use latest attempt's adapter (claude), NOT stale preferred_adapter (agy).
	tl, err := s.GetTaskTimeline(ctx, task.Task.TaskID, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	if tl.Commands == nil || len(*tl.Commands) != 1 || (*tl.Commands)[0].Name != "review" {
		t.Fatalf("expected latest attempt (claude) commands [review], got %+v", tl.Commands)
	}

	// 2. ListEventsPageWithWatched MUST include acp.commands_update & timeline acp.compact_done in BOTH unwatched and watched branches.
	unwatched, err := s.ListEventsPageWithWatched(ctx, afterSeq, 0, 50, nil)
	if err != nil {
		t.Fatal(err)
	}
	watched, err := s.ListEventsPageWithWatched(ctx, afterSeq, 0, 50, []string{att2.AttemptID})
	if err != nil {
		t.Fatal(err)
	}
	for label, page := range map[string][]protocol.EventRecord{"unwatched": unwatched, "watched": watched} {
		var sawCmd, sawCompact bool
		for _, ev := range page {
			if ev.Kind == protocol.EventACPCommandsUpdate {
				sawCmd = true
			}
			if ev.Kind == protocol.EventACPCompactDone && ev.Visibility == protocol.VisibilityTimeline {
				sawCompact = true
			}
		}
		if !sawCmd || !sawCompact {
			t.Fatalf("%s branch missing events: sawCmd=%v sawCompact=%v page=%+v", label, sawCmd, sawCompact, page)
		}
	}

	// 3. After >500 subsequent timeline events push att2's durable attempt-scoped timeline boundary
	// markers (acp.compact_done, attempt.input_injected, and consumedInTurn=1 queue.updated) past
	// GetTaskTimeline's 500-event window, ListAttemptRawEvents & inline recent raw MUST still return them
	// (while excluding non-consumed queue.updated timeline events).
	for _, row := range []struct {
		id, kind, payload string
	}{
		{"ev_bus_inj_tl", string(protocol.EventAttemptInputInjected), `{"inputId":"inp_bus_1","source":"bus","consumedInTurn":true}`},
		{"ev_bus_q_consumed", string(protocol.EventQueueUpdated), `{"inputId":"inp_bus_2","action":"dispatched","consumedInTurn":true}`},
		{"ev_bus_q_queued", string(protocol.EventQueueUpdated), `{"inputId":"inp_bus_3","action":"enqueued"}`},
	} {
		if _, err := s.WriteDB().ExecContext(ctx, `
			INSERT INTO events (event_id, stream_id, project_id, task_id, attempt_id, actor_kind, actor_id, kind, visibility, payload_json, created_at)
			VALUES (?, ?, 'proj-a', ?, ?, 'agent', 'bus_read', ?, 'timeline', ?, ?)
		`, row.id, "task:"+task.Task.TaskID, task.Task.TaskID, att2.AttemptID, row.kind, row.payload, int64(1699999999000)); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 510; i++ {
		if _, err := s.WriteDB().ExecContext(ctx, `
			INSERT INTO events (event_id, stream_id, project_id, task_id, actor_kind, actor_id, kind, visibility, payload_json, created_at)
			VALUES (?, ?, 'proj-a', ?, 'system', 'test', 'task.state_changed', 'timeline', '{}', ?)
		`, fmt.Sprintf("evt_pad_%d", i), "task:"+task.Task.TaskID, task.Task.TaskID, int64(1700000000000+i)); err != nil {
			t.Fatal(err)
		}
	}
	tlAfterPad, err := s.GetTaskTimelineWithOptions(ctx, task.Task.TaskID, store.TimelineOptions{InlineRecentRaw: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, ev := range tlAfterPad.Events {
		if ev.EventID == "ev_compact_tl" || ev.EventID == "ev_bus_inj_tl" || ev.EventID == "ev_bus_q_consumed" {
			t.Fatalf("expected %s to be aged out of latest 500-event GetTaskTimeline page", ev.EventID)
		}
	}
	rawEvents, err := s.ListAttemptRawEvents(ctx, att2.AttemptID, 0, 500)
	if err != nil {
		t.Fatal(err)
	}
	for label, list := range map[string][]protocol.EventRecord{
		"ListAttemptRawEvents": rawEvents,
		"InlineRecentRaw":      tlAfterPad.RecentAttemptRaw[att2.AttemptID],
	} {
		seen := map[string]bool{}
		for _, ev := range list {
			seen[ev.EventID] = true
		}
		for _, wantID := range []string{"ev_compact_tl", "ev_bus_inj_tl", "ev_bus_q_consumed"} {
			if !seen[wantID] {
				t.Fatalf("%s missing durable attempt-scoped timeline boundary %s after >500 timeline events: %+v", label, wantID, list)
			}
		}
		if seen["ev_bus_q_queued"] {
			t.Fatalf("%s must not include non-consumed queue.updated event: %+v", label, list)
		}
	}
}

func TestMCPConfigContinuityAndUpdate(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s := openTestStore(t)

	// 1. CreateTask normalizes mcps CSV and strips invalid/reserved names.
	created, err := s.CreateTask(ctx, store.CreateTaskParams{
		ProjectID:     "proj-a",
		Goal:          "mcp continuity",
		MachineID:     "hub-node",
		Adapter:       protocol.AdapterAgy,
		DesiredConfig: map[string]string{"mode": "auto", "model": "gemini-4-neon", "mcps": " postgres-ro, orbit, chrome-devtools, postgres-ro, orbit2916b2c1 "},
		CreateAttempt: true,
		Prompt:        "turn 1",
	})
	if err != nil {
		t.Fatal(err)
	}
	taskID := created.Task.TaskID
	if got := created.Attempt.DesiredConfig["mcps"]; got != "chrome-devtools,postgres-ro" {
		t.Fatalf("initial attempt mcps = %q, want %q", got, "chrome-devtools,postgres-ro")
	}
	if len(created.Attempt.MCPs) != 2 || created.Attempt.MCPs[0] != "chrome-devtools" || created.Attempt.MCPs[1] != "postgres-ro" {
		t.Fatalf("initial attempt view MCPs = %v, want [chrome-devtools postgres-ro]", created.Attempt.MCPs)
	}

	finishAtt := func(att *store.AttemptRecord, provSID, worktree string) {
		t.Helper()
		payload := map[string]any{"state": "succeeded", "completionSource": "prompt_end_turn"}
		if provSID != "" {
			payload["providerSessionId"] = provSID
		}
		if worktree != "" {
			payload["worktreePath"] = worktree
		}
		_, err := s.IngestOutboxBatch(ctx, "hub-node", "runner-test", protocol.AttemptOutboxBatchFrame{
			AttemptID:  att.AttemptID,
			LeaseToken: att.LeaseToken,
			Items: []protocol.OutboxItem{{
				OutboxSeq: 1,
				EventID:   "done_" + att.AttemptID,
				FrameType: protocol.OutboxFrameState,
				Payload:   payload,
			}},
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	finishAtt(created.Attempt, "prov_mcp_1", "/tmp/wt-mcp")

	// 2. Cross-adapter handoff (agy -> codex) clears model/mode/effort but preserves mcps.
	swRes, err := s.SubmitFollowupAtomic(ctx, store.SubmitFollowupParams{
		TaskID:    taskID,
		Body:      "switch to codex",
		MachineID: "hub-node",
		Adapter:   protocol.AdapterCodex,
		Mode:      protocol.FollowupModeQueue,
	})
	if err != nil || swRes.Attempt == nil {
		t.Fatalf("cross-adapter followup: res=%+v err=%v", swRes, err)
	}
	if swRes.Attempt.DesiredConfig["mcps"] != "chrome-devtools,postgres-ro" {
		t.Fatalf("cross-adapter attempt lost mcps: %v", swRes.Attempt.DesiredConfig)
	}
	if swRes.Attempt.DesiredConfig["model"] != "" || swRes.Attempt.DesiredConfig["mode"] != "" {
		t.Fatalf("cross-adapter attempt kept incompatible config: %v", swRes.Attempt.DesiredConfig)
	}
	finishAtt(swRes.Attempt, "prov_mcp_codex", "/tmp/wt-mcp")

	// 3. Explicit options["mcps"] = "" deletes "mcps" from both tasks.desired_config_json and the attempt map.
	clearRes, err := s.SubmitFollowupAtomic(ctx, store.SubmitFollowupParams{
		TaskID:        taskID,
		Body:          "clear mcps",
		MachineID:     "hub-node",
		Adapter:       protocol.AdapterCodex,
		Mode:          protocol.FollowupModeQueue,
		DesiredConfig: map[string]string{"mcps": ""},
	})
	if err != nil || clearRes.Attempt == nil {
		t.Fatalf("clear mcps followup: res=%+v err=%v", clearRes, err)
	}
	if _, exists := clearRes.Attempt.DesiredConfig["mcps"]; exists {
		t.Fatalf("expected mcps key deleted from attempt config, got %v", clearRes.Attempt.DesiredConfig)
	}
	defaults, _, err := s.GetTaskExecutionDefaults(ctx, taskID)
	if err != nil {
		t.Fatal(err)
	}
	if _, exists := defaults["mcps"]; exists {
		t.Fatalf("expected mcps key deleted from persisted task defaults, got %v", defaults)
	}
	finishAtt(clearRes.Attempt, "prov_mcp_codex", "/tmp/wt-mcp")

	// 4. UpdateTaskMCPs updates desired_config_json, bumps version, emits EventTaskUpdated, and rejects invalid/reserved names.
	beforeTask, err := s.GetTask(ctx, taskID)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := s.UpdateTaskMCPs(ctx, taskID, []string{"orbit"}, "human"); !errors.Is(err, store.ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for reserved 'orbit', got %v", err)
	}
	if _, _, _, err := s.UpdateTaskMCPs(ctx, taskID, []string{"orbit1234abcd"}, "human"); !errors.Is(err, store.ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for reserved orbit hex, got %v", err)
	}
	updTask, updCfg, updEv, err := s.UpdateTaskMCPs(ctx, taskID, []string{"postgres-ro", "chrome-devtools", "postgres-ro"}, "human")
	if err != nil {
		t.Fatalf("UpdateTaskMCPs: %v", err)
	}
	if updTask.Version != beforeTask.Version+1 {
		t.Fatalf("expected version %d, got %d", beforeTask.Version+1, updTask.Version)
	}
	if updCfg["mcps"] != "chrome-devtools,postgres-ro" {
		t.Fatalf("unexpected runtimeConfig after UpdateTaskMCPs: %v", updCfg)
	}
	if updEv == nil || updEv.Kind != protocol.EventTaskUpdated {
		t.Fatalf("expected EventTaskUpdated, got %+v", updEv)
	}

	// 5. Fresh-session followup (fork_new_session) carries desired_config_json["mcps"] forward.
	freshRes, err := s.SubmitFollowupAtomic(ctx, store.SubmitFollowupParams{
		TaskID:    taskID,
		Body:      "turn on fresh session",
		MachineID: "hub-node",
		Adapter:   protocol.AdapterCodex,
		Mode:      protocol.FollowupModeForkNewSession,
		ActorKind: protocol.ActorHuman,
		ActorID:   "human",
	})
	if err != nil || freshRes.Attempt == nil {
		t.Fatalf("SubmitFollowup fork_new_session: res=%+v err=%v", freshRes, err)
	}
	if freshRes.Attempt.DesiredConfig["mcps"] != "chrome-devtools,postgres-ro" {
		t.Fatalf("fresh-session followup lost mcps: %v", freshRes.Attempt.DesiredConfig)
	}
	finishAtt(freshRes.Attempt, "prov_mcp_gen2", "/tmp/wt-mcp")

	// 6. UpdateTaskMCPs rejects archived tasks cleanly.
	if _, _, err := s.ArchiveTask(ctx, taskID, "human"); err != nil {
		t.Fatalf("ArchiveTask: %v", err)
	}
	if _, _, _, err := s.UpdateTaskMCPs(ctx, taskID, []string{"postgres-ro"}, "human"); !errors.Is(err, store.ErrTaskArchived) {
		t.Fatalf("expected ErrTaskArchived for archived task, got %v", err)
	}
}

func TestOpenCodeAndPiCrossAdapterSessionResetReason(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s := openTestStore(t)

	created, err := s.CreateTask(ctx, store.CreateTaskParams{
		ProjectID:     "proj-a",
		Goal:          "opencode to pi cross adapter",
		MachineID:     "hub-node",
		Adapter:       protocol.AdapterOpenCode,
		CreateAttempt: true,
		Prompt:        "turn 1 on opencode",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.IngestOutboxBatch(ctx, "hub-node", "runner-test", protocol.AttemptOutboxBatchFrame{
		AttemptID:  created.Attempt.AttemptID,
		LeaseToken: created.Attempt.LeaseToken,
		Items: []protocol.OutboxItem{{
			OutboxSeq: 1,
			EventID:   "ev_oc_done",
			FrameType: protocol.OutboxFrameState,
			Payload: map[string]any{
				"state":             string(protocol.AttemptSucceeded),
				"providerSessionId": "sid-opencode-1",
				"worktreePath":      "/home/orbit/wt-oc",
			},
		}},
	}); err != nil {
		t.Fatal(err)
	}

	// Switching opencode -> pi must recognize the prior opencode session turn and emit SessionResetCrossAdapter.
	swPi, err := s.SubmitFollowupAtomic(ctx, store.SubmitFollowupParams{
		TaskID:     created.Task.TaskID,
		Body:       "switch to pi",
		Mode:       protocol.FollowupModeQueue,
		Source:     protocol.PendingSourceHuman,
		MachineID:  "hub-node",
		Adapter:    protocol.AdapterPi,
		LeaseTTLMs: 45000,
	})
	if err != nil || swPi.Attempt == nil {
		t.Fatalf("opencode -> pi followup: res=%+v err=%v", swPi, err)
	}
	if swPi.Attempt.SessionResetReason != protocol.SessionResetCrossAdapter {
		t.Fatalf("expected SessionResetCrossAdapter on opencode -> pi switch, got %q", swPi.Attempt.SessionResetReason)
	}
	if _, err := s.IngestOutboxBatch(ctx, "hub-node", "runner-test", protocol.AttemptOutboxBatchFrame{
		AttemptID:  swPi.Attempt.AttemptID,
		LeaseToken: swPi.Attempt.LeaseToken,
		Items: []protocol.OutboxItem{{
			OutboxSeq: 1,
			EventID:   "ev_pi_done",
			FrameType: protocol.OutboxFrameState,
			Payload: map[string]any{
				"state":             string(protocol.AttemptSucceeded),
				"providerSessionId": "sid-pi-1",
				"worktreePath":      "/home/orbit/wt-oc",
			},
		}},
	}); err != nil {
		t.Fatal(err)
	}

	// Same-adapter pi follow-up reporting runtime resume_fallback must persist via taskHasPriorDispatchedSessionTurnTx.
	warmPi, err := s.SubmitFollowupAtomic(ctx, store.SubmitFollowupParams{
		TaskID:     created.Task.TaskID,
		Body:       "continue on pi",
		Mode:       protocol.FollowupModeQueue,
		Source:     protocol.PendingSourceHuman,
		MachineID:  "hub-node",
		Adapter:    protocol.AdapterPi,
		LeaseTTLMs: 45000,
	})
	if err != nil || warmPi.Attempt == nil {
		t.Fatalf("pi followup: res=%+v err=%v", warmPi, err)
	}
	if _, err := s.IngestOutboxBatch(ctx, "hub-node", "runner-test", protocol.AttemptOutboxBatchFrame{
		AttemptID:  warmPi.Attempt.AttemptID,
		LeaseToken: warmPi.Attempt.LeaseToken,
		Items: []protocol.OutboxItem{
			{
				OutboxSeq: 1,
				EventID:   "ev_pi_run_fb",
				FrameType: protocol.OutboxFrameState,
				Payload: map[string]any{
					"state":              string(protocol.AttemptRunning),
					"providerSessionId":  "sid-pi-2",
					"worktreePath":       "/home/orbit/wt-oc",
					"sessionResetReason": string(protocol.SessionResetResumeFallback),
				},
			},
			{
				OutboxSeq: 2,
				EventID:   "ev_pi_done_fb",
				FrameType: protocol.OutboxFrameState,
				Payload:   map[string]any{"state": string(protocol.AttemptSucceeded)},
			},
		},
	}); err != nil {
		t.Fatal(err)
	}
	tl, err := s.GetTaskTimeline(ctx, created.Task.TaskID, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	var gotReason protocol.SessionResetReason
	for _, a := range tl.Attempts {
		if a.AttemptID == warmPi.Attempt.AttemptID {
			gotReason = a.SessionResetReason
		}
	}
	if gotReason != protocol.SessionResetResumeFallback {
		t.Fatalf("expected persisted SessionResetResumeFallback for pi follow-up after prior pi/opencode turn, got %q", gotReason)
	}
}
