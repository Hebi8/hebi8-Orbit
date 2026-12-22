package hub_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

func TestSubsession_SharedBoardReadPostAndCrossParentGuard(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	srv, st, ts, runnerToken := setupSubsessionHub(t)

	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws/runner"
	conn := dialTestRunnerWS(t, ctx, wsURL, "hub-node", "run_brd_1", runnerToken)
	defer conn.CloseNow()

	runnerHdrs := map[string]string{
		"X-Orbit-Machine-Id": "hub-node",
		"Authorization":      "Bearer " + runnerToken,
	}
	doRunnerReq := func(path string, payload any) (*http.Response, []byte) {
		return doJSONReq(t, http.MethodPost, ts.URL+path, payload, runnerHdrs)
	}

	// Create Parent A + Child A1 + Child A2, and Parent B + Child B1.
	createParent := func(title string) (string, string) {
		r, b := doJSONReq(t, http.MethodPost, ts.URL+"/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
			Title: title,
			Goal:  "work",
		}, nil)
		if r.StatusCode != http.StatusCreated {
			t.Fatalf("create parent %s: %d %s", title, r.StatusCode, b)
		}
		var out protocol.CreateTaskResponse
		_ = json.Unmarshal(b, &out)
		_, _ = st.TryBindAttemptDispatched(ctx, out.Attempt.AttemptID, "run_brd_1")
		return out.Task.TaskID, out.Attempt.AttemptID
	}
	createChild := func(parentID, title, role string) (string, string) {
		r, b := doJSONReq(t, http.MethodPost, ts.URL+"/api/tasks/"+parentID+"/children", protocol.CreateChildTaskRequest{
			Title: title,
			Role:  role,
			Goal:  "subtask",
		}, nil)
		if r.StatusCode != http.StatusCreated {
			t.Fatalf("create child %s: %d %s", title, r.StatusCode, b)
		}
		var out protocol.CreateTaskResponse
		_ = json.Unmarshal(b, &out)
		_, _ = st.TryBindAttemptDispatched(ctx, out.Attempt.AttemptID, "run_brd_1")
		return out.Task.TaskID, out.Attempt.AttemptID
	}

	parentA, attPA := createParent("Parent A")
	childA1, attA1 := createChild(parentA, "Backend Worker", "backend")
	childA2, attA2 := createChild(parentA, "Frontend Worker", "frontend")
	parentB, _ := createParent("Parent B")
	childB1, attB1 := createChild(parentB, "Other Worker", "other")

	// Subscribe to broker to confirm board.message_posted broadcast signal.
	evCh, unsub := srv.EventBroker().Subscribe()
	defer unsub()

	// 1. Parent A posts to shared board.
	r1, b1 := doRunnerReq("/api/runner/delegate/board-post", map[string]any{
		"parentTaskId":    parentA,
		"parentAttemptId": attPA,
		"body":            "API contract v1 ready",
	})
	if r1.StatusCode != http.StatusCreated {
		t.Fatalf("parent board-post status=%d body=%s", r1.StatusCode, b1)
	}
	var msg1 protocol.BoardMessage
	_ = json.Unmarshal(b1, &msg1)
	if msg1.TaskID != parentA || msg1.AuthorName != "Parent A" {
		t.Fatalf("unexpected parent board message: %+v", msg1)
	}

	// Verify broker broadcast signal AND persisted board.message_posted event.
	select {
	case <-evCh:
	case <-time.After(2 * time.Second):
		t.Fatal("expected board.message_posted event broadcast")
	}
	tlResp, tlRaw := doJSONReq(t, http.MethodGet, ts.URL+"/api/tasks/"+parentA+"/timeline", nil, nil)
	if tlResp.StatusCode != http.StatusOK {
		t.Fatalf("get timeline status=%d body=%s", tlResp.StatusCode, tlRaw)
	}
	var tl protocol.TaskTimelineResponse
	_ = json.Unmarshal(tlRaw, &tl)
	sawBoardEv := false
	for _, ev := range tl.Events {
		if ev.Kind == protocol.EventBoardMessagePosted && ev.TaskID == parentA {
			sawBoardEv = true
		}
	}
	if !sawBoardEv {
		t.Fatalf("expected board.message_posted event in task:%s timeline", parentA)
	}

	// 2. Child A1 posts mentioning Child A2 on the SAME shared board.
	r2, b2 := doRunnerReq("/api/runner/delegate/board-post", map[string]any{
		"parentTaskId":    childA1,
		"parentAttemptId": attA1,
		"targetMention":   "Frontend Worker",
		"body":            "Schema generated, ready for UI",
	})
	if r2.StatusCode != http.StatusCreated {
		t.Fatalf("child board-post status=%d body=%s", r2.StatusCode, b2)
	}
	var msg2 protocol.BoardMessage
	_ = json.Unmarshal(b2, &msg2)
	if msg2.TaskID != parentA || !strings.Contains(msg2.AuthorName, "Backend Worker") {
		t.Fatalf("expected child post on parentA board with normalized author, got %+v", msg2)
	}

	// 3. Child A2 reads shared board and sees BOTH messages.
	r3, b3 := doRunnerReq("/api/runner/delegate/board-read", map[string]any{
		"parentTaskId":    childA2,
		"parentAttemptId": attA2,
		"limit":           20,
	})
	if r3.StatusCode != http.StatusOK {
		t.Fatalf("child board-read status=%d body=%s", r3.StatusCode, b3)
	}
	var board protocol.TaskBoardResponse
	_ = json.Unmarshal(b3, &board)
	if board.TaskID != parentA || len(board.Messages) != 2 {
		t.Fatalf("expected childA2 to read 2 messages from parentA board, got taskId=%s len=%d", board.TaskID, len(board.Messages))
	}

	// 4. Cross-parent guards: Child B1 MUST NOT read or post to Parent A's board.
	rCrossRead, _ := doRunnerReq("/api/runner/delegate/board-read", map[string]any{
		"parentTaskId":    childB1,
		"parentAttemptId": attB1,
		"boardTaskId":     parentA,
	})
	if rCrossRead.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for cross-parent board-read, got %d", rCrossRead.StatusCode)
	}
	rCrossPost, _ := doRunnerReq("/api/runner/delegate/board-post", map[string]any{
		"parentTaskId":    childB1,
		"parentAttemptId": attB1,
		"boardTaskId":     parentA,
		"body":            "intrusion",
	})
	if rCrossPost.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for cross-parent board-post, got %d", rCrossPost.StatusCode)
	}
	rCrossMention, _ := doRunnerReq("/api/runner/delegate/board-post", map[string]any{
		"parentTaskId":    childA1,
		"parentAttemptId": attA1,
		"targetMention":   childB1,
		"body":            "cross mention",
	})
	if rCrossMention.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for cross-parent task mention, got %d", rCrossMention.StatusCode)
	}

	// 5. Human POST /api/tasks/{parentA}/board/messages with @Backend Worker persists, broadcasts, and queues on childA1.
	rHuman, bHuman := doJSONReq(t, http.MethodPost, ts.URL+"/api/tasks/"+parentA+"/board/messages", protocol.PostBoardMessageRequest{
		AuthorName:    "human",
		TargetMention: "Backend Worker",
		Body:          "Please double check pagination",
	}, nil)
	if rHuman.StatusCode != http.StatusCreated {
		t.Fatalf("human board post status=%d body=%s", rHuman.StatusCode, bHuman)
	}
	queuedChildA1, err := st.ListPendingInputs(ctx, childA1)
	if err != nil {
		t.Fatal(err)
	}
	if len(queuedChildA1) == 0 || !strings.Contains(queuedChildA1[0].Body, "Please double check pagination") {
		t.Fatalf("expected human @child board post to route to childA1 queue, got %+v", queuedChildA1)
	}
}
