package store_test

import (
	"encoding/json"
	"maps"
	"testing"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

func TestFollowupPreferencesAndQueuedOneShotPermission(t *testing.T) {
	ctx := t.Context()
	s := openTestStore(t)
	task, err := s.CreateTask(ctx, store.CreateTaskParams{ProjectID: "proj-a", Goal: "preferences", MachineID: "hub-node"})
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
