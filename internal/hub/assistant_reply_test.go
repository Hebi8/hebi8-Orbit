package hub_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

func TestInboxAndTranscriptUseSameAnswerAsTimeline(t *testing.T) {
	t.Parallel()
	env := setupLightHubEnv(t)
	cases := []struct {
		title       string
		useSay      bool
		finalEnd    bool
		trailingRaw string
	}{
		{title: "Plain answer", useSay: false, trailingRaw: "Two files changed. Tests passed."},
		{title: "Non-final Say", useSay: true, finalEnd: false, trailingRaw: "Done."},
		{title: "Final Say", useSay: true, finalEnd: true, trailingRaw: "Redundant provider epilogue"},
	}
	for _, tc := range cases {
		t.Run(tc.title, func(t *testing.T) {
			code, b := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{Title: tc.title, Goal: "Inspect files"}, nil)
			var task protocol.CreateTaskResponse
			if code != 201 || json.Unmarshal(b, &task) != nil {
				t.Fatal(code, string(b))
			}
			id := task.Task.TaskID
			df := env.waitDispatchForTask(t, id, 6*time.Second)
			say := func(text string, end bool) string {
				t.Helper()
				code, b := env.doRunnerDelegate(t, "bus-say", map[string]any{"callerTaskId": id, "callerAttemptId": df.AttemptID, "to": "user", "body": text, "end": end})
				var r struct {
					ID string `json:"event_id"`
				}
				if code != 200 || json.Unmarshal(b, &r) != nil || r.ID == "" {
					t.Fatalf("say: %d %s", code, b)
				}
				return r.ID
			}
			const result = "Two files changed. Tests passed."
			wantID := "evt_raw_" + df.AttemptID
			if tc.useSay {
				say(strings.Repeat("Checking files. ", 30), false)
				wantID = say(result, tc.finalEnd)
			}
			finishChildWithSummary(t, env, df, tc.trailingRaw, protocol.AttemptSucceeded)
			item, ok, err := env.st.GetHumanParticipatedTask(t.Context(), id)
			if err != nil || !ok || item.LastSummary != result {
				t.Fatalf("summary: %q, %v", item.LastSummary, err)
			}
			tl, err := env.st.GetTaskTimeline(t.Context(), id, 0, false)
			if err != nil || tl.ReplyEventIDs[df.AttemptID] != wantID {
				t.Fatalf("anchor: %+v %v", tl.ReplyEventIDs, err)
			}
			tr, err := env.st.GetTaskTranscript(t.Context(), id, 1)
			if err != nil || len(tr.Turns) != 1 || tr.Turns[0].Reply != result {
				t.Fatalf("transcript %+v %v", tr.Turns, err)
			}
			if tc.useSay {
				events := fetchAttemptRawEvents(t, env, df.AttemptID)
				if len(events) < 2 || !strings.Contains(events[0].Payload["text"].(string), "Checking files.") {
					t.Fatal("lost original progress")
				}
			}
		})
	}
}

func TestBusSayItemsBatchPersistenceAndFinalEnd(t *testing.T) {
	t.Parallel()
	env := setupLightHubEnv(t)

	code, b := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title: "Paced Say Items",
		Goal:  "Verify multi-bubble bus_say items persistence",
	}, nil)
	var created protocol.CreateTaskResponse
	if code != http.StatusCreated || json.Unmarshal(b, &created) != nil {
		t.Fatalf("create task: %d %s", code, string(b))
	}
	taskID := created.Task.TaskID
	df := env.waitDispatchForTask(t, taskID, 6*time.Second)

	// 1. Validation rejections for invalid items combinations.
	for _, bad := range []struct {
		name    string
		payload map[string]any
	}{
		{
			name:    "non_user_target",
			payload: map[string]any{"callerTaskId": taskID, "callerAttemptId": df.AttemptID, "to": "@parent", "items": []string{"hi"}},
		},
		{
			name:    "with_edit_of",
			payload: map[string]any{"callerTaskId": taskID, "callerAttemptId": df.AttemptID, "to": "user", "edit_of": "evt_1", "items": []string{"hi"}},
		},
		{
			name:    "with_detail",
			payload: map[string]any{"callerTaskId": taskID, "callerAttemptId": df.AttemptID, "to": "user", "detail": "| a | b |", "items": []string{"hi"}},
		},
		{
			name:    "exceeds_8_combined",
			payload: map[string]any{"callerTaskId": taskID, "callerAttemptId": df.AttemptID, "to": "user", "body": "1", "items": []string{"2", "3", "4", "5", "6", "7", "8", "9"}},
		},
		{
			name:    "empty_items_only",
			payload: map[string]any{"callerTaskId": taskID, "callerAttemptId": df.AttemptID, "to": "user", "items": []string{"  ", ""}},
		},
	} {
		st, raw := env.doRunnerDelegate(t, "bus-say", bad.payload)
		if st != http.StatusBadRequest {
			t.Fatalf("%s: expected 400, got %d: %s", bad.name, st, string(raw))
		}
	}

	// 2. body + items batch (without end=true) prepends body ahead of non-empty items and preserves over-long item text.
	longItem := strings.Repeat("Overlong item auto-promoted by surface guard. ", 8)
	stBatch1, rawBatch1 := env.doRunnerDelegate(t, "bus-say", map[string]any{
		"callerTaskId":    taskID,
		"callerAttemptId": df.AttemptID,
		"to":              "user",
		"body":            "Opening framing",
		"items":           []string{"  ", "Mid-run beat", longItem},
		"reply_to":        "inp_anchor_1",
		"idempotency_key": "idem-batch-1",
	})
	var resp1 struct {
		EventID  string   `json:"event_id"`
		EventIDs []string `json:"event_ids"`
		Count    int      `json:"count"`
	}
	if stBatch1 != http.StatusOK || json.Unmarshal(rawBatch1, &resp1) != nil || resp1.Count != 3 || len(resp1.EventIDs) != 3 {
		t.Fatalf("body+items batch failed: %d %s", stBatch1, string(rawBatch1))
	}
	// Idempotent retry with the same idempotency_key returns the exact same 3 event IDs without duplicating rows.
	stRetry, rawRetry := env.doRunnerDelegate(t, "bus-say", map[string]any{
		"callerTaskId":    taskID,
		"callerAttemptId": df.AttemptID,
		"to":              "user",
		"body":            "Opening framing",
		"items":           []string{"Mid-run beat", longItem},
		"reply_to":        "inp_anchor_1",
		"idempotency_key": "idem-batch-1",
	})
	var respRetry struct {
		EventIDs []string `json:"event_ids"`
	}
	if stRetry != http.StatusOK || json.Unmarshal(rawRetry, &respRetry) != nil || strings.Join(respRetry.EventIDs, ",") != strings.Join(resp1.EventIDs, ",") {
		t.Fatalf("idempotent retry mismatch: got %+v want %+v", respRetry.EventIDs, resp1.EventIDs)
	}

	// 2b. Single-message idempotency keys ("idem-batch-1" and "idem-batch-1:1") must NEVER collide with batch-derived item IDs.
	for _, singleKey := range []string{"idem-batch-1", "idem-batch-1:1"} {
		stSingle, rawSingle := env.doRunnerDelegate(t, "bus-say", map[string]any{
			"callerTaskId":    taskID,
			"callerAttemptId": df.AttemptID,
			"to":              "user",
			"body":            "Distinct single " + singleKey,
			"idempotency_key": singleKey,
		})
		var respSingle struct {
			EventID string `json:"event_id"`
		}
		if stSingle != http.StatusOK || json.Unmarshal(rawSingle, &respSingle) != nil || respSingle.EventID == "" {
			t.Fatalf("single bus-say (%s) failed: %d %s", singleKey, stSingle, string(rawSingle))
		}
		for _, batchID := range resp1.EventIDs {
			if respSingle.EventID == batchID {
				t.Fatalf("single bus-say key %q collided with batch event_id %q", singleKey, batchID)
			}
		}
	}

	// 3. items-only batch with end=true marks ONLY the final item as final_answer.
	stBatch2, rawBatch2 := env.doRunnerDelegate(t, "bus-say", map[string]any{
		"callerTaskId":    taskID,
		"callerAttemptId": df.AttemptID,
		"to":              "user",
		"items":           []string{"Step 1 green", "Step 2 green", "All checks passed."},
		"end":             true,
	})
	var resp2 struct {
		EventID  string   `json:"event_id"`
		EventIDs []string `json:"event_ids"`
		Count    int      `json:"count"`
	}
	if stBatch2 != http.StatusOK || json.Unmarshal(rawBatch2, &resp2) != nil || resp2.Count != 3 || resp2.EventID != resp2.EventIDs[2] {
		t.Fatalf("items+end batch failed: %d %s", stBatch2, string(rawBatch2))
	}

	finishChildWithSummary(t, env, df, "Done.", protocol.AttemptSucceeded)

	events := fetchAttemptRawEvents(t, env, df.AttemptID)
	var sayEvents []protocol.EventRecord
	for _, ev := range events {
		if ev.Kind == protocol.EventACPMessageBatch && ev.Payload["source"] == "bus_say" {
			sayEvents = append(sayEvents, ev)
		}
	}
	if len(sayEvents) != 8 {
		t.Fatalf("expected 8 persisted bus_say events (3 + 2 + 3), got %d", len(sayEvents))
	}
	if sayEvents[0].Payload["replyTo"] != "inp_anchor_1" || sayEvents[1].Payload["replyTo"] != nil || sayEvents[2].Payload["replyTo"] != nil {
		t.Fatalf("expected replyTo anchored strictly on leading batch bubble: %+v / %+v / %+v", sayEvents[0].Payload, sayEvents[1].Payload, sayEvents[2].Payload)
	}
	if !strings.Contains(sayEvents[2].Payload["text"].(string), "Overlong item") {
		t.Fatalf("expected overlong item preserved for surface promotion, got %+v", sayEvents[2].Payload)
	}
	for i := 0; i < 7; i++ {
		if sayEvents[i].Payload["phase"] == string(protocol.PhaseFinalAnswer) {
			t.Fatalf("expected non-final phase on sayEvents[%d], got %+v", i, sayEvents[i].Payload)
		}
	}
	if sayEvents[7].Payload["phase"] != string(protocol.PhaseFinalAnswer) {
		t.Fatalf("expected final_answer phase on last item, got %+v", sayEvents[7].Payload)
	}

	tl, err := env.st.GetTaskTimeline(t.Context(), taskID, 0, false)
	if err != nil || tl.ReplyEventIDs[df.AttemptID] != resp2.EventIDs[2] {
		t.Fatalf("expected reply anchor on final item %q, got %+v (err=%v)", resp2.EventIDs[2], tl.ReplyEventIDs, err)
	}
	tr, err := env.st.GetTaskTranscript(t.Context(), taskID, 1)
	if err != nil || len(tr.Turns) != 1 || tr.Turns[0].Reply != "All checks passed." {
		t.Fatalf("expected transcript reply from final item, got %+v (err=%v)", tr.Turns, err)
	}
}
