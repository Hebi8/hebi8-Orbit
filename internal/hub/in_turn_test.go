package hub_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

func queueUserText(t *testing.T, env *busHubTestEnv, taskID, body string) string {
	t.Helper()
	code, raw := env.doAPI(t, http.MethodPost, "/api/tasks/"+taskID+"/followup", protocol.FollowupTaskRequest{Message: body, Mode: protocol.FollowupModeQueue}, nil)
	var f protocol.FollowupTaskResponse
	if code != http.StatusAccepted || json.Unmarshal(raw, &f) != nil || f.PendingInput == nil {
		t.Fatalf("queue input: %d %s", code, raw)
	}
	return f.PendingInput.InputID
}

func TestInTurnInputPriorityReplayAndHistory(t *testing.T) {
	t.Parallel()
	env, _, parent, child := setupParentAndChild(t)
	say := func(t *testing.T) {
		t.Helper()
		code, b := env.doRunnerDelegate(t, "bus-say", map[string]any{"callerTaskId": child.TaskID, "callerAttemptId": child.AttemptID, "to": "@parent", "body": "worker report"})
		if code != 200 {
			t.Fatalf("send: %d %s", code, b)
		}
	}
	t.Run("standby_by_presence", func(t *testing.T) {
		for _, tc := range []struct {
			mode              string
			withMail, ignored bool
		}{
			{protocol.TurnPresenceUnattended, false, true},
			{protocol.TurnPresenceUnattended, true, false},
			{protocol.TurnPresenceHebi8Patrol, false, true},
			{protocol.TurnPresenceSubscribedWakeup, false, true},
			{protocol.TurnPresenceHumanPresent, false, false},
		} {
			if _, err := env.st.WriteDB().Exec("UPDATE attempts SET turn_presence_mode = ? WHERE attempt_id = ?", tc.mode, parent.AttemptID); err != nil {
				t.Fatal(err)
			}
			if tc.withMail {
				say(t)
			}
			code, raw := env.doRunnerDelegate(t, "bus-read", map[string]any{
				"callerTaskId": parent.TaskID, "callerAttemptId": parent.AttemptID, "wait_ms": 10, "defer_ack": true,
			})
			var resp struct {
				Messages []json.RawMessage `json:"messages"`
				Ignored  bool              `json:"standby_ignored"`
				Note     string            `json:"standby_note"`
			}
			if code != http.StatusOK || json.Unmarshal(raw, &resp) != nil || (len(resp.Messages) > 0) != tc.withMail || resp.Ignored != tc.ignored || (resp.Note != "") != tc.ignored {
				t.Fatalf("standby mode %+v: %d %s", tc, code, raw)
			}
		}
	})
	for range 21 {
		say(t)
	}
	const original = "Use the new draft"
	inputID := queueUserText(t, env, parent.TaskID, original)
	say(t)
	base := map[string]any{"callerTaskId": parent.TaskID, "callerAttemptId": parent.AttemptID}
	code, hint := env.doRunnerDelegate(t, "bus-hook-check", base)
	if code != 200 || !bytes.Contains(hint, []byte(original)) {
		t.Fatalf("hook omitted the correction: %d %s", code, hint)
	}
	read := func(body string) protocol.BusInputReceipt {
		t.Helper()
		code, b := env.doRunnerDelegate(t, "bus-read", map[string]any{"callerTaskId": parent.TaskID, "callerAttemptId": parent.AttemptID, "defer_ack": true, "limit": 1})
		var r struct {
			Messages []struct{ Body, Priority string }
			Receipts []protocol.BusInputReceipt `json:"input_receipts"`
		}
		if code != 200 || json.Unmarshal(b, &r) != nil || len(r.Messages) != 1 || r.Messages[0].Body != body || r.Messages[0].Priority != "urgent" || len(r.Receipts) != 1 {
			t.Fatalf("expected human input first: %d %s", code, b)
		}
		return r.Receipts[0]
	}
	ack := func(receipt protocol.BusInputReceipt) {
		t.Helper()
		code, b := env.doRunnerDelegate(t, "bus-read", map[string]any{"callerTaskId": parent.TaskID, "callerAttemptId": parent.AttemptID, "ack": []protocol.BusInputReceipt{receipt}})
		if code != 200 {
			t.Fatalf("receipt: %d %s", code, b)
		}
	}
	old := read(original)
	if read(original) != old {
		t.Fatal("unacknowledged input did not replay")
	}
	const revised = "Use the final draft"
	if code, _ := env.doAPI(t, "PATCH", "/api/tasks/"+parent.TaskID+"/queue/"+inputID, protocol.UpdatePendingInputRequest{Body: revised}, nil); code != 200 {
		t.Fatalf("edit: %d", code)
	}
	ack(old)
	current := read(revised)
	wrong := current
	wrong.AttemptID = child.AttemptID
	ack(wrong)
	wrong = current
	wrong.BodySHA256 = old.BodySHA256
	ack(wrong)
	if read(revised) != current {
		t.Fatal("stale confirmation consumed an edit")
	}
	ack(current)
	ack(current)
	tl, err := env.st.GetTaskTimeline(t.Context(), parent.TaskID, 0, false)
	if err != nil || len(tl.PendingInputs) != 0 || len(tl.InTurnInputs) != 1 {
		t.Fatalf("timeline inputs: %+v %v", tl.InTurnInputs, err)
	}
	if got := tl.InTurnInputs[0]; got.Body != revised || got.InputID != inputID || got.AttemptID != parent.AttemptID || got.Seq == 0 {
		t.Fatalf("input changed: %+v", got)
	}
	code, b := env.doRunnerDelegate(t, "bus-read", base)
	if code != 200 || bytes.Contains(b, []byte(revised)) || !bytes.Contains(b, []byte("worker report")) {
		t.Fatalf("post-ACK mailbox: %d %s", code, b)
	}
}

// Models a dropped HTTP response after the Hub completes its database reads.
type failedReadWriter struct {
	http.ResponseWriter
	wrote bool
}

func (w *failedReadWriter) Write([]byte) (int, error) { w.wrote = true; return 0, io.ErrClosedPipe }

func TestInTurnInputFailedResponseFallsBackToNextTurn(t *testing.T) {
	t.Parallel()
	for _, deferAck := range []bool{false, true} {
		name := "legacy HTTP write"
		if deferAck {
			name = "adapter confirmation"
		}
		t.Run(name, func(t *testing.T) {
			env := setupBusHubEnv(t)
			code, b := env.doAPI(t, "POST", "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{Title: "Draft", Goal: "Review draft"}, nil)
			var created protocol.CreateTaskResponse
			if code != 201 || json.Unmarshal(b, &created) != nil {
				t.Fatal(code, string(b))
			}
			id := created.Task.TaskID
			df := env.waitDispatchForTask(t, id, 5*time.Second)
			const body = "Preserve the illustration"
			inputID := queueUserText(t, env, id, body)
			payload, _ := json.Marshal(map[string]any{"callerTaskId": id, "callerAttemptId": df.AttemptID, "defer_ack": deferAck})
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				out := &failedReadWriter{ResponseWriter: httptest.NewRecorder()}
				env.srv.Handler().ServeHTTP(out, r)
				if !out.wrote || out.ResponseWriter.(*httptest.ResponseRecorder).Code != http.StatusOK {
					t.Error("expected successful read followed by failed write")
				}
				w.WriteHeader(http.StatusBadGateway)
			}))
			defer srv.Close()
			r, err := http.NewRequestWithContext(t.Context(), "POST", srv.URL+"/api/runner/delegate/bus-read", bytes.NewReader(payload))
			if err != nil {
				t.Fatal(err)
			}
			r.Header.Set("X-Orbit-Machine-Id", "hub-node")
			r.Header.Set("Authorization", "Bearer "+env.runnerToken)
			res, err := srv.Client().Do(r)
			if err != nil {
				t.Fatal(err)
			}
			res.Body.Close()
			pi, err := env.st.GetPendingInput(t.Context(), id, inputID)
			if err != nil || pi.State != protocol.PendingInputQueued {
				t.Fatalf("lost input %+v, %v", pi, err)
			}
			env.finishAttempt(t, df, protocol.AttemptSucceeded)
			next := env.waitDispatchForTask(t, id, 5*time.Second)
			if !bytes.Contains([]byte(next.Prompt), []byte(body)) {
				t.Fatalf("missing fallback prompt: %q", next.Prompt)
			}
			env.finishAttempt(t, next, protocol.AttemptSucceeded)
			assertNoDispatchForTask(t, env, id, 350*time.Millisecond)
		})
	}
}

type cancelAfterWriteRecorder struct {
	*httptest.ResponseRecorder
	cancel context.CancelFunc
}

func (w *cancelAfterWriteRecorder) Write(b []byte) (int, error) {
	n, err := w.ResponseRecorder.Write(b)
	if w.cancel != nil {
		w.cancel()
	}
	return n, err
}

func TestInTurnLegacyReadConfirmsDespiteCanceledClientContext(t *testing.T) {
	t.Parallel()
	env := setupBusHubEnv(t)
	code, b := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title: "Legacy read", Goal: "Verify detached confirm context",
	}, nil)
	var created protocol.CreateTaskResponse
	if code != http.StatusCreated || json.Unmarshal(b, &created) != nil {
		t.Fatalf("create: %d %s", code, string(b))
	}
	taskID := created.Task.TaskID
	df := env.waitDispatchForTask(t, taskID, 5*time.Second)
	inputID := queueUserText(t, env, taskID, "Detached confirm payload")

	payload, _ := json.Marshal(map[string]any{
		"callerTaskId":    taskID,
		"callerAttemptId": df.AttemptID,
		"defer_ack":       false,
	})
	reqCtx, cancelReq := context.WithCancel(t.Context())
	defer cancelReq()
	req := httptest.NewRequest(http.MethodPost, "/api/runner/delegate/bus-read", bytes.NewReader(payload)).WithContext(reqCtx)
	req.RemoteAddr = "127.0.0.1:5000"
	req.Header.Set("X-Orbit-Machine-Id", "hub-node")
	req.Header.Set("Authorization", "Bearer "+env.runnerToken)
	rec := &cancelAfterWriteRecorder{ResponseRecorder: httptest.NewRecorder(), cancel: cancelReq}
	env.srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 OK, got %d: %s", rec.Code, rec.Body.String())
	}

	pi, err := env.st.GetPendingInput(t.Context(), taskID, inputID)
	if err != nil || pi.State != protocol.PendingInputDispatched {
		t.Fatalf("expected pending input consumed despite canceled request context, got %+v err=%v", pi, err)
	}
}
