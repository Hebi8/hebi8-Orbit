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
