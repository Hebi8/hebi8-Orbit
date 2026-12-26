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
	for _, explicit := range []bool{false, true} {
		title := "Plain answer"
		if explicit {
			title = "Final Say"
		}
		t.Run(title, func(t *testing.T) {
			code, b := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{Title: title, Goal: "Inspect files"}, nil)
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
			say(strings.Repeat("Checking files. ", 30), false)
			const result = "Two files changed. Tests passed."
			raw := result
			wantID := "evt_raw_" + df.AttemptID
			if explicit {
				wantID = say(result, true)
				raw = "Redundant provider epilogue"
			}
			finishChildWithSummary(t, env, df, raw, protocol.AttemptSucceeded)
			item, ok, err := env.st.GetHumanParticipatedTask(t.Context(), id)
			if err != nil || !ok || item.LastSummary != result {
				t.Fatalf("summary: %q, %v", item.LastSummary, err)
			}
			tl, err := env.st.GetTaskTimeline(t.Context(), id, 0, false)
			if err != nil || tl.ReplyEventIDs[df.AttemptID] != wantID {
				t.Fatalf("anchor: %+v %v", tl.ReplyEventIDs, err)
			}
			if explicit {
				if _, err := env.st.ValidateTaskReactionTarget(t.Context(), id, "evt_raw_"+df.AttemptID); err == nil {
					t.Fatal("provider epilogue accepted a reaction")
				}
			}
			if ok, err := env.st.ValidateTaskReactionTarget(t.Context(), id, wantID); !ok || err != nil {
				t.Fatalf("answer rejected: %v", err)
			}
			tr, err := env.st.GetTaskTranscript(t.Context(), id, 1)
			if err != nil || len(tr.Turns) != 1 || tr.Turns[0].Reply != result {
				t.Fatalf("transcript %+v %v", tr.Turns, err)
			}
			events := fetchAttemptRawEvents(t, env, df.AttemptID)
			if len(events) < 2 || !strings.Contains(events[0].Payload["text"].(string), "Checking files.") {
				t.Fatal("lost original progress")
			}
		})
	}
}
