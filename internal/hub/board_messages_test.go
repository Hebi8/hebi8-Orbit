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

func TestHub_BoardIdempotencyIsolatedByRealBoardID(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, st, ts, runnerToken := setupSubsessionHub(t)

	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws/runner"
	conn := dialTestRunnerWS(t, ctx, wsURL, "hub-node", "run_idemp_1", runnerToken)
	defer conn.CloseNow()

	doRunnerReqWithIdemp := func(path, idempKey string, body any) (*http.Response, []byte) {
		hdr := map[string]string{
			"Authorization":      "Bearer " + runnerToken,
			"X-Orbit-Machine-Id": "hub-node",
		}
		if idempKey != "" {
			hdr["Idempotency-Key"] = idempKey
		}
		return doJSONReq(t, http.MethodPost, ts.URL+path, body, hdr)
	}

	createParentAndChild := func(prefix string) (string, string, string) {
		rp, bp := doJSONReq(t, http.MethodPost, ts.URL+"/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
			Title: prefix + " Parent",
			Goal:  "coordinate",
		}, nil)
		if rp.StatusCode != http.StatusCreated {
			t.Fatalf("create parent %s: %d %s", prefix, rp.StatusCode, bp)
		}
		var parent protocol.CreateTaskResponse
		_ = json.Unmarshal(bp, &parent)
		_, _ = st.TryBindAttemptDispatched(ctx, parent.Attempt.AttemptID, "run_idemp_1")

		rc, bc := doJSONReq(t, http.MethodPost, ts.URL+"/api/tasks/"+parent.Task.TaskID+"/children", protocol.CreateChildTaskRequest{
			Title: prefix + " Child",
			Goal:  "work",
		}, nil)
		if rc.StatusCode != http.StatusCreated {
			t.Fatalf("create child %s: %d %s", prefix, rc.StatusCode, bc)
		}
		var child protocol.CreateTaskResponse
		_ = json.Unmarshal(bc, &child)
		_, _ = st.TryBindAttemptDispatched(ctx, child.Attempt.AttemptID, "run_idemp_1")
		return parent.Task.TaskID, child.Task.TaskID, child.Attempt.AttemptID
	}

	parentA, childA, attChildA := createParentAndChild("GroupA")
	parentB, childB, attChildB := createParentAndChild("GroupB")

	// 1. Two independent task groups post via Runner delegate using the SAME Idempotency-Key.
	rA, bA := doRunnerReqWithIdemp("/api/runner/delegate/board-post", "biz-sync-1", map[string]any{
		"parentTaskId":    childA,
		"parentAttemptId": attChildA,
		"body":            "Group A update",
	})
	if rA.StatusCode != http.StatusCreated {
		t.Fatalf("group A runner board-post status=%d body=%s", rA.StatusCode, bA)
	}
	var msgA protocol.BoardMessage
	_ = json.Unmarshal(bA, &msgA)

	rB, bB := doRunnerReqWithIdemp("/api/runner/delegate/board-post", "biz-sync-1", map[string]any{
		"parentTaskId":    childB,
		"parentAttemptId": attChildB,
		"body":            "Group B update",
	})
	if rB.StatusCode != http.StatusCreated {
		t.Fatalf("group B runner board-post status=%d body=%s", rB.StatusCode, bB)
	}
	var msgB protocol.BoardMessage
	_ = json.Unmarshal(bB, &msgB)

	if msgA.TaskID != parentA || msgB.TaskID != parentB || msgA.MessageID == msgB.MessageID {
		t.Fatalf("idempotency key leaked across boards: msgA=%+v msgB=%+v", msgA, msgB)
	}
	if msgB.Body != "Group B update" {
		t.Fatalf("expected Group B message body, got %+v", msgB)
	}

	// 2. Replaying the same Idempotency-Key on the SAME board (Group A) returns the existing message.
	rAReplay, bAReplay := doRunnerReqWithIdemp("/api/runner/delegate/board-post", "biz-sync-1", map[string]any{
		"parentTaskId":    childA,
		"parentAttemptId": attChildA,
		"body":            "Group A duplicate retry",
	})
	if rAReplay.StatusCode != http.StatusCreated {
		t.Fatalf("group A replay status=%d body=%s", rAReplay.StatusCode, bAReplay)
	}
	var msgAReplay protocol.BoardMessage
	_ = json.Unmarshal(bAReplay, &msgAReplay)
	if msgAReplay.MessageID != msgA.MessageID || msgAReplay.Body != "Group A update" {
		t.Fatalf("expected idempotent replay of msgA (%s), got %+v", msgA.MessageID, msgAReplay)
	}

	// 3. Two independent boards posting via Web REST API with identical Idempotency-Key also stay isolated.
	rWA, bWA := doJSONReq(t, http.MethodPost, ts.URL+"/api/tasks/"+parentA+"/board/messages", protocol.PostBoardMessageRequest{
		Body: "Web A",
	}, map[string]string{"Idempotency-Key": "web-same-1"})
	rWB, bWB := doJSONReq(t, http.MethodPost, ts.URL+"/api/tasks/"+parentB+"/board/messages", protocol.PostBoardMessageRequest{
		Body: "Web B",
	}, map[string]string{"Idempotency-Key": "web-same-1"})
	if rWA.StatusCode != http.StatusCreated || rWB.StatusCode != http.StatusCreated {
		t.Fatalf("web board posts failed: A=%d(%s) B=%d(%s)", rWA.StatusCode, bWA, rWB.StatusCode, bWB)
	}
	var wMsgA, wMsgB protocol.BoardMessage
	_ = json.Unmarshal(bWA, &wMsgA)
	_ = json.Unmarshal(bWB, &wMsgB)
	if wMsgA.MessageID == wMsgB.MessageID || wMsgA.TaskID != parentA || wMsgB.TaskID != parentB {
		t.Fatalf("web board idempotency leaked across boards: A=%+v B=%+v", wMsgA, wMsgB)
	}

	// 4. Raw keys "sync" vs "board:sync" on the SAME board MUST NOT collide.
	rK1, bK1 := doJSONReq(t, http.MethodPost, ts.URL+"/api/tasks/"+parentA+"/board/messages", protocol.PostBoardMessageRequest{
		Body: "key sync",
	}, map[string]string{"Idempotency-Key": "sync"})
	rK2, bK2 := doJSONReq(t, http.MethodPost, ts.URL+"/api/tasks/"+parentA+"/board/messages", protocol.PostBoardMessageRequest{
		Body: "key board:sync",
	}, map[string]string{"Idempotency-Key": "board:sync"})
	if rK1.StatusCode != http.StatusCreated || rK2.StatusCode != http.StatusCreated {
		t.Fatalf("board key distinction failed: k1=%d(%s) k2=%d(%s)", rK1.StatusCode, bK1, rK2.StatusCode, bK2)
	}
	var mK1, mK2 protocol.BoardMessage
	_ = json.Unmarshal(bK1, &mK1)
	_ = json.Unmarshal(bK2, &mK2)
	if mK1.MessageID == mK2.MessageID || mK1.Body == mK2.Body {
		t.Fatalf("raw key 'sync' collided with 'board:sync': m1=%+v m2=%+v", mK1, mK2)
	}
}

func TestHub_BoardMentionsUnifiedDeliveryChildParentAllAndTimelineCount(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, st, ts, runnerToken := setupSubsessionHub(t)

	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws/runner"
	conn := dialTestRunnerWS(t, ctx, wsURL, "hub-node", "run_men_1", runnerToken)
	defer conn.CloseNow()

	doRunnerReq := func(path string, body any) (*http.Response, []byte) {
		return doJSONReq(t, http.MethodPost, ts.URL+path, body, map[string]string{
			"Authorization":      "Bearer " + runnerToken,
			"X-Orbit-Machine-Id": "hub-node",
		})
	}

	// Create top-level task with NO children yet, post a board message, and verify timeline exposes BoardMessageCount=1.
	rSolo, bSolo := doJSONReq(t, http.MethodPost, ts.URL+"/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title: "Solo With Board",
		Goal:  "solo",
	}, nil)
	if rSolo.StatusCode != http.StatusCreated {
		t.Fatalf("create solo task: %d %s", rSolo.StatusCode, bSolo)
	}
	var solo protocol.CreateTaskResponse
	_ = json.Unmarshal(bSolo, &solo)
	rSoloPost, _ := doJSONReq(t, http.MethodPost, ts.URL+"/api/tasks/"+solo.Task.TaskID+"/board/messages", protocol.PostBoardMessageRequest{
		Body: "note before any child exists",
	}, nil)
	if rSoloPost.StatusCode != http.StatusCreated {
		t.Fatalf("solo board post failed: %d", rSoloPost.StatusCode)
	}
	_, soloTLRaw := doJSONReq(t, http.MethodGet, ts.URL+"/api/tasks/"+solo.Task.TaskID+"/timeline", nil, nil)
	var soloTL protocol.TaskTimelineResponse
	_ = json.Unmarshal(soloTLRaw, &soloTL)
	if soloTL.BoardMessageCount != 1 {
		t.Fatalf("expected timeline BoardMessageCount=1 for cold-start top-level session, got %d", soloTL.BoardMessageCount)
	}

	// Create parent + 3 children (one of which will be archived).
	rP, bP := doJSONReq(t, http.MethodPost, ts.URL+"/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title: "Main Coordinator",
		Goal:  "coordinate",
	}, nil)
	if rP.StatusCode != http.StatusCreated {
		t.Fatalf("create parent: %d %s", rP.StatusCode, bP)
	}
	var parent protocol.CreateTaskResponse
	_ = json.Unmarshal(bP, &parent)
	parentID, attParent := parent.Task.TaskID, parent.Attempt.AttemptID
	_, _ = st.TryBindAttemptDispatched(ctx, attParent, "run_men_1")

	spawnChild := func(title string) (string, string) {
		r, b := doJSONReq(t, http.MethodPost, ts.URL+"/api/tasks/"+parentID+"/children", protocol.CreateChildTaskRequest{
			Title: title,
			Goal:  "work",
		}, nil)
		if r.StatusCode != http.StatusCreated {
			t.Fatalf("spawn child %s: %d %s", title, r.StatusCode, b)
		}
		var out protocol.CreateTaskResponse
		_ = json.Unmarshal(b, &out)
		_, _ = st.TryBindAttemptDispatched(ctx, out.Attempt.AttemptID, "run_men_1")
		return out.Task.TaskID, out.Attempt.AttemptID
	}

	child1, attC1 := spawnChild("Backend API")
	child2, attC2 := spawnChild("Frontend UI")
	childArch, attArch := spawnChild("Archived Worker")
	archAttRec, err := st.GetAttemptRecord(ctx, attArch)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.IngestOutboxBatch(ctx, "hub-node", "run_men_1", protocol.AttemptOutboxBatchFrame{
		Type:       protocol.RunnerMsgOutboxBatch,
		AttemptID:  archAttRec.AttemptID,
		LeaseToken: archAttRec.LeaseToken,
		Items: []protocol.OutboxItem{
			{
				OutboxSeq: 1,
				EventID:   "evt_arch_done",
				FrameType: protocol.OutboxFrameState,
				Payload: map[string]any{
					"state":            string(protocol.AttemptSucceeded),
					"completionSource": string(protocol.CompletionPromptEndTurn),
				},
				TS: time.Now().UnixMilli(),
			},
		},
	}); err != nil {
		t.Fatalf("finish childArch attempt failed: %v", err)
	}
	rArch, bArch := doJSONReq(t, http.MethodPost, ts.URL+"/api/tasks/"+childArch+"/archive", protocol.ArchiveTaskRequest{}, nil)
	if rArch.StatusCode != http.StatusOK {
		t.Fatalf("archive child failed: %d %s", rArch.StatusCode, bArch)
	}

	pendingBodies := func(taskID string) []string {
		list, err := st.ListPendingInputs(ctx, taskID)
		if err != nil {
			t.Fatal(err)
		}
		out := make([]string, 0, len(list))
		for _, pi := range list {
			out = append(out, pi.Body)
		}
		return out
	}

	// 1. Runner delegate: parent posts @child2 (by taskId) -> wakes/queues child2 only.
	r1, b1 := doRunnerReq("/api/runner/delegate/board-post", map[string]any{
		"parentTaskId":    parentID,
		"parentAttemptId": attParent,
		"targetMention":   child2,
		"body":            "runner-to-child2",
	})
	if r1.StatusCode != http.StatusCreated {
		t.Fatalf("parent->child2 board-post: %d %s", r1.StatusCode, b1)
	}
	if bodies := pendingBodies(child2); len(bodies) != 1 || !strings.Contains(bodies[0], "runner-to-child2") {
		t.Fatalf("expected child2 queued with runner-to-child2, got %+v", bodies)
	}
	if bodies := pendingBodies(parentID); len(bodies) != 0 {
		t.Fatalf("parent should not be queued by parent->child2, got %+v", bodies)
	}

	// 2. Runner delegate: child1 posts @parent -> wakes/queues parentID, NOT child1, and no bogus @parent native member.
	r2, b2 := doRunnerReq("/api/runner/delegate/board-post", map[string]any{
		"parentTaskId":    child1,
		"parentAttemptId": attC1,
		"targetMention":   "@parent",
		"body":            "child1-to-parent",
	})
	if r2.StatusCode != http.StatusCreated {
		t.Fatalf("child1->parent board-post: %d %s", r2.StatusCode, b2)
	}
	if bodies := pendingBodies(parentID); len(bodies) != 1 || !strings.Contains(bodies[0], "child1-to-parent") {
		t.Fatalf("expected parent queued with child1-to-parent, got %+v", bodies)
	}
	if bodies := pendingBodies(child1); len(bodies) != 0 {
		t.Fatalf("child1 should not self-queue, got %+v", bodies)
	}

	// 3. Runner delegate: parent posts @parent -> MUST NOT self-loop!
	rSelf, _ := doRunnerReq("/api/runner/delegate/board-post", map[string]any{
		"parentTaskId":    parentID,
		"parentAttemptId": attParent,
		"targetMention":   "@parent",
		"body":            "parent-self-ping",
	})
	if rSelf.StatusCode != http.StatusCreated {
		t.Fatalf("parent->parent status=%d", rSelf.StatusCode)
	}
	if bodies := pendingBodies(parentID); len(bodies) != 1 {
		t.Fatalf("parent @parent self-mention must not queue parent again, got %+v", bodies)
	}

	// 4. Runner delegate: child1 posts @all -> wakes parentID + child2 (excludes sender child1 and archived childArch).
	rAllRunner, bAllRunner := doRunnerReq("/api/runner/delegate/board-post", map[string]any{
		"parentTaskId":    child1,
		"parentAttemptId": attC1,
		"targetMention":   "@all",
		"body":            "broadcast-from-child1",
	})
	if rAllRunner.StatusCode != http.StatusCreated {
		t.Fatalf("child1 @all failed: %d %s", rAllRunner.StatusCode, bAllRunner)
	}
	if bodies := pendingBodies(parentID); len(bodies) != 2 || !strings.Contains(bodies[1], "broadcast-from-child1") {
		t.Fatalf("expected parent to receive @all from child1, got %+v", bodies)
	}
	if bodies := pendingBodies(child2); len(bodies) != 2 || !strings.Contains(bodies[1], "broadcast-from-child1") {
		t.Fatalf("expected child2 to receive @all from child1, got %+v", bodies)
	}
	if bodies := pendingBodies(child1); len(bodies) != 0 {
		t.Fatalf("sender child1 must be excluded from @all, got %+v", bodies)
	}
	if bodies := pendingBodies(childArch); len(bodies) != 0 {
		t.Fatalf("archived child must be excluded from @all, got %+v", bodies)
	}

	// 5. Web human posts @all -> wakes parentID, child1, AND child2 (each once).
	rAllWeb, bAllWeb := doJSONReq(t, http.MethodPost, ts.URL+"/api/tasks/"+parentID+"/board/messages", protocol.PostBoardMessageRequest{
		AuthorName:    "human",
		TargetMention: "all",
		Body:          "human-broadcast-all",
	}, nil)
	if rAllWeb.StatusCode != http.StatusCreated {
		t.Fatalf("web @all failed: %d %s", rAllWeb.StatusCode, bAllWeb)
	}
	if bodies := pendingBodies(parentID); len(bodies) != 3 || !strings.Contains(bodies[2], "human-broadcast-all") {
		t.Fatalf("expected parent to receive web @all, got %+v", bodies)
	}
	if bodies := pendingBodies(child1); len(bodies) != 1 || !strings.Contains(bodies[0], "human-broadcast-all") {
		t.Fatalf("expected child1 to receive web @all once, got %+v", bodies)
	}
	if bodies := pendingBodies(child2); len(bodies) != 3 || !strings.Contains(bodies[2], "human-broadcast-all") {
		t.Fatalf("expected child2 to receive web @all once, got %+v", bodies)
	}

	// 6. Web human posts @unknown-ghost -> MUST NOT accidentally queue parentID!
	rGhost, _ := doJSONReq(t, http.MethodPost, ts.URL+"/api/tasks/"+parentID+"/board/messages", protocol.PostBoardMessageRequest{
		AuthorName:    "human",
		TargetMention: "unknown-ghost-target",
		Body:          "should not wake parent",
	}, nil)
	if rGhost.StatusCode != http.StatusCreated {
		t.Fatalf("web @unknown status=%d", rGhost.StatusCode)
	}
	if bodies := pendingBodies(parentID); len(bodies) != 3 {
		t.Fatalf("unknown @mention must not wake parent session, got %+v", bodies)
	}

	// 7. Two same-titled idle children: mentioning dup2 by taskId records consumption cursor on dup2, NOT dup1.
	finishAttempt := func(attID, evID string) {
		rec, err := st.GetAttemptRecord(ctx, attID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.IngestOutboxBatch(ctx, "hub-node", "run_men_1", protocol.AttemptOutboxBatchFrame{
			Type:       protocol.RunnerMsgOutboxBatch,
			AttemptID:  rec.AttemptID,
			LeaseToken: rec.LeaseToken,
			Items: []protocol.OutboxItem{
				{
					OutboxSeq: 1,
					EventID:   evID,
					FrameType: protocol.OutboxFrameState,
					Payload: map[string]any{
						"state":            string(protocol.AttemptSucceeded),
						"completionSource": string(protocol.CompletionPromptEndTurn),
					},
					TS: time.Now().UnixMilli(),
				},
			},
		}); err != nil {
			t.Fatalf("finish attempt %s failed: %v", attID, err)
		}
	}
	dup1, attDup1 := spawnChild("Duplicate Worker")
	dup2, attDup2 := spawnChild("Duplicate Worker")
	finishAttempt(attDup1, "evt_dup1_done")
	finishAttempt(attDup2, "evt_dup2_done")

	rDup, bDup := doJSONReq(t, http.MethodPost, ts.URL+"/api/tasks/"+parentID+"/board/messages", protocol.PostBoardMessageRequest{
		AuthorName:    "human",
		TargetMention: dup2,
		Body:          "exact target dup2",
	}, nil)
	if rDup.StatusCode != http.StatusCreated {
		t.Fatalf("mention dup2 failed: %d %s", rDup.StatusCode, bDup)
	}
	var dupMsg protocol.BoardMessage
	_ = json.Unmarshal(bDup, &dupMsg)
	boardAfterDup, err := st.GetTaskBoard(ctx, parentID)
	if err != nil {
		t.Fatal(err)
	}
	var dup1Cursor, dup2Cursor int64
	for _, m := range boardAfterDup.Members {
		if m.WorkerTaskID == dup1 {
			dup1Cursor = m.LastConsumedSeq
		}
		if m.WorkerTaskID == dup2 {
			dup2Cursor = m.LastConsumedSeq
		}
	}
	if dup2Cursor != dupMsg.Seq || dup1Cursor != 0 {
		t.Fatalf("expected dup2 cursor=%d and dup1 cursor=0, got dup2=%d dup1=%d (members=%+v)", dupMsg.Seq, dup2Cursor, dup1Cursor, boardAfterDup.Members)
	}
	_ = attC2
}
