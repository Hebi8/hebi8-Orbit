package hub_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

func dialClientWS(t *testing.T, tsURL, query string) *websocket.Conn {
	t.Helper()
	wsURL := strings.Replace(tsURL, "http://", "ws://", 1) + "/ws/client"
	if query != "" {
		wsURL += "?" + query
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("dial /ws/client: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close(websocket.StatusNormalClosure, "test done") })
	return conn
}

func causalJSONReq(t *testing.T, method, url string, body any) (*http.Response, []byte) {
	t.Helper()
	var reader *bytes.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		reader = bytes.NewReader(raw)
	} else {
		reader = bytes.NewReader(nil)
	}
	req, err := http.NewRequest(method, url, reader)
	if err != nil {
		t.Fatalf("new request %s %s: %v", method, url, err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Orbit-Request", "1")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("do request %s %s: %v", method, url, err)
	}
	defer resp.Body.Close()
	buf := new(bytes.Buffer)
	_, _ = buf.ReadFrom(resp.Body)
	return resp, buf.Bytes()
}

func parseHubSeqHeader(t *testing.T, resp *http.Response) int64 {
	t.Helper()
	raw := strings.TrimSpace(resp.Header.Get("X-Orbit-Hub-Seq"))
	if raw == "" {
		t.Fatalf("missing X-Orbit-Hub-Seq header on %s %s (status %d)", resp.Request.Method, resp.Request.URL.Path, resp.StatusCode)
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || v < 0 {
		t.Fatalf("invalid X-Orbit-Hub-Seq header %q: %v", raw, err)
	}
	return v
}

func TestCausalSyncHeaderMonotonicityAndWSHeadSeq(t *testing.T) {
	t.Parallel()
	env := setupLightHubEnv(t)

	// 0. Outer /api/* wrapper covers /api/health as well.
	rHealth, _ := causalJSONReq(t, http.MethodGet, env.ts.URL+"/api/health", nil)
	if rHealth.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/health status %d", rHealth.StatusCode)
	}
	_ = parseHubSeqHeader(t, rHealth)

	// 0b. Fresh WS frames must explicitly serialize "seq": 0 (not omit it) for replay_end and pong.
	var zeroMsg protocol.WSServerMessage
	zeroMsg.Type = protocol.WSMessagePong
	zeroMsg.Seq = 0
	rawZero, err := json.Marshal(zeroMsg)
	if err != nil {
		t.Fatalf("marshal zero pong: %v", err)
	}
	if !strings.Contains(string(rawZero), `"seq":0`) {
		t.Fatalf("expected pong with Seq=0 to serialize \"seq\":0, got %s", string(rawZero))
	}
	zeroMsg.Type = protocol.WSMessageReplayEnd
	rawZeroReplay, err := json.Marshal(zeroMsg)
	if err != nil {
		t.Fatalf("marshal zero replay_end: %v", err)
	}
	if !strings.Contains(string(rawZeroReplay), `"seq":0`) {
		t.Fatalf("expected replay_end with Seq=0 to serialize \"seq\":0, got %s", string(rawZeroReplay))
	}

	// 1. Read endpoint stamps X-Orbit-Hub-Seq.
	r1, _ := causalJSONReq(t, http.MethodGet, env.ts.URL+"/api/tasks", nil)
	if r1.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/tasks status %d", r1.StatusCode)
	}
	seq1 := parseHubSeqHeader(t, r1)

	// 2. Write endpoint advances store seq and stamps a strictly greater X-Orbit-Hub-Seq.
	r2, rawCreate := causalJSONReq(t, http.MethodPost, env.ts.URL+"/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title:   "causal-seq-task",
		Goal:    "hello causal sync",
		Adapter: "agy",
	})
	if r2.StatusCode != http.StatusCreated && r2.StatusCode != http.StatusOK {
		t.Fatalf("POST create task status %d body=%s", r2.StatusCode, string(rawCreate))
	}
	seq2 := parseHubSeqHeader(t, r2)
	if seq2 <= seq1 {
		t.Fatalf("expected X-Orbit-Hub-Seq to advance after task creation: %d <= %d", seq2, seq1)
	}
	var createResp protocol.CreateTaskResponse
	if err := json.Unmarshal(rawCreate, &createResp); err != nil {
		t.Fatalf("unmarshal createResp: %v", err)
	}
	if createResp.Dispatched && (createResp.Attempt == nil || createResp.Attempt.DispatchedAt <= 0) {
		t.Fatalf("expected DispatchedAt > 0 when Dispatched=true, got %+v", createResp.Attempt)
	}

	// 3. Subsequent read preserves monotonic seq >= seq2.
	r3, _ := causalJSONReq(t, http.MethodGet, env.ts.URL+"/api/tasks", nil)
	seq3 := parseHubSeqHeader(t, r3)
	if seq3 < seq2 {
		t.Fatalf("expected X-Orbit-Hub-Seq monotonic >= %d, got %d", seq2, seq3)
	}

	// 4. /ws/client replay_end and pong both carry authoritative seq >= seq3.
	conn := dialClientWS(t, env.ts.URL, "sinceSeq=0")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var gotReplayEnd bool
	for !gotReplayEnd {
		var msg protocol.WSServerMessage
		if err := wsjson.Read(ctx, conn, &msg); err != nil {
			t.Fatalf("read replay frame: %v", err)
		}
		if msg.Type == protocol.WSMessageReplayEnd {
			gotReplayEnd = true
			if msg.Seq < seq3 {
				t.Fatalf("expected replay_end seq >= %d, got %d", seq3, msg.Seq)
			}
		}
	}

	if err := wsjson.Write(ctx, conn, protocol.WSClientMessage{Type: protocol.WSClientMessageType("ping")}); err != nil {
		t.Fatalf("write ping: %v", err)
	}
	for {
		var msg protocol.WSServerMessage
		if err := wsjson.Read(ctx, conn, &msg); err != nil {
			t.Fatalf("read pong frame: %v", err)
		}
		if msg.Type == protocol.WSMessagePong {
			if msg.Seq < seq3 {
				t.Fatalf("expected pong seq >= %d, got %d", seq3, msg.Seq)
			}
			break
		}
	}
}

func TestBusBridgeEmitsBusStateChangedFromBusd(t *testing.T) {
	t.Parallel()
	env := setupBusHubEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	conn := dialClientWS(t, env.ts.URL, "sinceSeq=0")
	for {
		var msg protocol.WSServerMessage
		if err := wsjson.Read(ctx, conn, &msg); err != nil {
			t.Fatalf("read replay: %v", err)
		}
		if msg.Type == protocol.WSMessageReplayEnd {
			break
		}
	}

	rCreate, rawCreate := causalJSONReq(t, http.MethodPost, env.ts.URL+"/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title:   "bus-seq-watch-task",
		Goal:    "trigger busd mutation",
		Adapter: "agy",
	})
	if rCreate.StatusCode != http.StatusCreated && rCreate.StatusCode != http.StatusOK {
		t.Fatalf("create task failed: %d %s", rCreate.StatusCode, string(rawCreate))
	}

	deadline := time.After(6 * time.Second)
	for {
		select {
		case <-deadline:
			t.Fatalf("timed out waiting for EventBusStateChanged (source=busd) over /ws/client")
		default:
			readCtx, readCancel := context.WithTimeout(ctx, 1*time.Second)
			var msg protocol.WSServerMessage
			err := wsjson.Read(readCtx, conn, &msg)
			readCancel()
			if err != nil {
				continue
			}
			if msg.Type == protocol.WSMessageEvent && msg.Event != nil && msg.Event.Kind == protocol.EventBusStateChanged {
				if msg.Event.Payload["source"] == "busd" {
					return
				}
			}
		}
	}
}

func TestStalledRunnerCommandsFastReturnAndDispatchEvent(t *testing.T) {
	t.Parallel()
	env := setupLightHubEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	rCreate, rawCreate := causalJSONReq(t, http.MethodPost, env.ts.URL+"/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title:   "fast-return-task",
		Goal:    "initial prompt",
		Adapter: "agy",
	})
	if rCreate.StatusCode != http.StatusCreated && rCreate.StatusCode != http.StatusOK {
		t.Fatalf("create task failed: %d %s", rCreate.StatusCode, string(rawCreate))
	}
	var createResp protocol.CreateTaskResponse
	if err := json.Unmarshal(rawCreate, &createResp); err != nil {
		t.Fatalf("unmarshal createResp: %v", err)
	}
	taskID := createResp.Task.TaskID
	attemptID := createResp.Attempt.AttemptID

	maxSeq, err := env.st.MaxEventSeq(ctx)
	if err != nil {
		t.Fatalf("MaxEventSeq: %v", err)
	}
	events, err := env.st.ListEventsPage(ctx, 0, maxSeq, 200)
	if err != nil {
		t.Fatalf("ListEventsPage: %v", err)
	}
	var sawDispatchedEvent bool
	for _, ev := range events {
		if ev.TaskID == taskID && ev.Kind == protocol.EventAttemptStateChanged && ev.AttemptID == attemptID {
			if _, ok := ev.Payload["dispatchedAt"]; ok {
				sawDispatchedEvent = true
				break
			}
		}
	}
	if !sawDispatchedEvent {
		t.Fatalf("expected EventAttemptStateChanged with dispatchedAt payload for attempt %s", attemptID)
	}

	start := time.Now()
	rCancel, rawCancel := causalJSONReq(t, http.MethodPost, fmt.Sprintf("%s/api/tasks/%s/cancel", env.ts.URL, taskID), map[string]any{})
	if rCancel.StatusCode != http.StatusOK {
		t.Fatalf("cancel task failed: %d %s", rCancel.StatusCode, string(rawCancel))
	}
	if elapsed := time.Since(start); elapsed > 1500*time.Millisecond {
		t.Fatalf("cancel task took too long: %v", elapsed)
	}

	start = time.Now()
	rFollowup, rawFollowup := causalJSONReq(t, http.MethodPost, fmt.Sprintf("%s/api/tasks/%s/followup", env.ts.URL, taskID), protocol.FollowupTaskRequest{
		Message: "followup message",
		Mode:    protocol.FollowupModeQueue,
	})
	if rFollowup.StatusCode != http.StatusOK && rFollowup.StatusCode != http.StatusCreated && rFollowup.StatusCode != http.StatusAccepted {
		t.Fatalf("followup task failed: %d %s", rFollowup.StatusCode, string(rawFollowup))
	}
	_ = parseHubSeqHeader(t, rFollowup)
	if elapsed := time.Since(start); elapsed > 1500*time.Millisecond {
		t.Fatalf("followup task took too long: %v", elapsed)
	}

	start = time.Now()
	rRetry, _ := causalJSONReq(t, http.MethodPost, fmt.Sprintf("%s/api/tasks/%s/retry", env.ts.URL, taskID), map[string]any{})
	_ = parseHubSeqHeader(t, rRetry)
	if elapsed := time.Since(start); elapsed > 1500*time.Millisecond {
		t.Fatalf("retry task took too long: %v", elapsed)
	}

	start = time.Now()
	rBoard, _ := causalJSONReq(t, http.MethodPost, fmt.Sprintf("%s/api/tasks/%s/board/messages", env.ts.URL, taskID), protocol.PostBoardMessageRequest{
		AuthorName:    "human",
		TargetMention: "@all",
		Body:          "status check",
	})
	if rBoard.StatusCode != http.StatusCreated && rBoard.StatusCode != http.StatusOK {
		t.Fatalf("board message failed: %d", rBoard.StatusCode)
	}
	_ = parseHubSeqHeader(t, rBoard)
	if elapsed := time.Since(start); elapsed > 1500*time.Millisecond {
		t.Fatalf("board message took too long: %v", elapsed)
	}
}

func TestRollbackDispatchedAttemptEmitsCompensatingEvent(t *testing.T) {
	t.Parallel()
	env := setupLightHubEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Create a task via store directly so attempt starts clean and unstarted.
	rCreate, rawCreate := causalJSONReq(t, http.MethodPost, env.ts.URL+"/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title:   "rollback-comp-task",
		Goal:    "verify compensating event",
		Adapter: "agy",
	})
	if rCreate.StatusCode != http.StatusCreated && rCreate.StatusCode != http.StatusOK {
		t.Fatalf("create task failed: %d %s", rCreate.StatusCode, string(rawCreate))
	}
	var createResp protocol.CreateTaskResponse
	if err := json.Unmarshal(rawCreate, &createResp); err != nil {
		t.Fatalf("unmarshal createResp: %v", err)
	}
	attID := createResp.Attempt.AttemptID
	taskID := createResp.Task.TaskID

	// Test compensating event on RollbackDispatchedAttemptLeaseWithEvent by creating a fresh leased attempt.
	att, err := env.st.GetAttemptRecord(ctx, attID)
	if err != nil {
		t.Fatalf("GetAttemptRecord: %v", err)
	}
	if att.DispatchedAt <= 0 || att.RunnerInstanceID == "" {
		dispAt := time.Now().UnixMilli()
		bound, _, _, bErr := env.st.TryBindAttemptDispatchedWithLeaseEvent(ctx, attID, "inst-rb-test", nil, 0, dispAt, 60_000)
		if bErr != nil || !bound {
			t.Fatalf("bind attempt failed: bound=%v err=%v", bound, bErr)
		}
		att, err = env.st.GetAttemptRecord(ctx, attID)
		if err != nil {
			t.Fatalf("reload attempt: %v", err)
		}
	}

	ok, rbEv, err := env.st.RollbackDispatchedAttemptLeaseWithEvent(ctx, attID, att.RunnerInstanceID, att.DispatchedAt)
	if err != nil {
		t.Fatalf("RollbackDispatchedAttemptLeaseWithEvent: %v", err)
	}
	if ok {
		if rbEv == nil {
			t.Fatalf("expected compensating EventRecord when rollback succeeded")
		}
		if rbEv.Kind != protocol.EventAttemptStateChanged || rbEv.TaskID != taskID || rbEv.AttemptID != attID {
			t.Fatalf("unexpected compensating event: %+v", rbEv)
		}
		if rbEv.Payload["rolledBack"] != true {
			t.Fatalf("expected rolledBack=true payload, got %+v", rbEv.Payload)
		}
		if _, exists := rbEv.Payload["dispatchedAt"]; !exists || rbEv.Payload["dispatchedAt"] != nil {
			t.Fatalf("expected dispatchedAt=nil in compensating event payload, got %+v", rbEv.Payload)
		}
	}
}
