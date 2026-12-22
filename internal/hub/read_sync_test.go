package hub_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

// TestReadSyncClampsVersionsAndIsolatesWatermarks proves §4.4 `3C 已读` backend invariants:
//   - Cross-client POST /api/tasks/seen persists monotonic seenReadyVersion clamped to readyVersion and broadcasts task.seen_updated over /ws/client
//   - Late offline N-1 report never regresses Hub's N; N+1 arrival is NOT cleared by stale N confirmation
//   - Strict isolation across the 3 read watermarks: human task seenReadyVersion vs Hebi8 participated inbox ACK vs Agent bus_read
func TestReadSyncClampsVersionsAndIsolatesWatermarks(t *testing.T) {
	t.Parallel()
	env := setupBusHubEnv(t)
	ctx := context.Background()

	// Connect a live /ws/client subscriber representing Device B.
	wsURL := "ws" + strings.TrimPrefix(env.ts.URL, "http") + "/ws/client?sinceSeq=0"
	clientBWS, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("dial /ws/client: %v", err)
	}
	defer clientBWS.CloseNow()

	seenEventsCh := make(chan protocol.EventRecord, 16)
	go func() {
		for {
			_, data, err := clientBWS.Read(ctx)
			if err != nil {
				return
			}
			var frame protocol.WSServerMessage
			if json.Unmarshal(data, &frame) == nil && frame.Type == "event" && frame.Event != nil {
				if frame.Event.Kind == protocol.EventTasksSeenUpdated {
					seenEventsCh <- *frame.Event
				}
			}
		}
	}()

	// Create Parent + Child and produce reviewable outputs so readyVersion > 0, Hebi8 inbox has unread item, and Parent mailbox has unread receipt!
	code, raw := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title: "Cross-Device Sync Parent",
		Goal:  "Produce reviewable results",
	}, nil)
	if code != http.StatusCreated {
		t.Fatal(string(raw))
	}
	var parentResp protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &parentResp)
	parentID := parentResp.Task.TaskID
	dfP1 := env.waitDispatchForTask(t, parentID, 5*time.Second)

	// Spawn child while parent is running so child receipt stays UNREAD in parent's busd mailbox during our 3-watermark isolation check!
	cCode, cRaw := env.doAPI(t, http.MethodPost, "/api/tasks/"+parentID+"/children", protocol.CreateChildTaskRequest{
		Title:        "Cross-Device Child",
		Goal:         "Produce child result",
		SettlePolicy: "immediate",
	}, nil)
	if cCode != http.StatusCreated {
		t.Fatal(string(cRaw))
	}
	var childResp protocol.CreateTaskResponse
	_ = json.Unmarshal(cRaw, &childResp)
	childID := childResp.Task.TaskID
	dfC1 := env.waitDispatchForTask(t, childID, 5*time.Second)
	finishChildWithSummary(t, env, dfC1, "CHILD_RESULT_FOR_ISOLATION", protocol.AttemptSucceeded)

	// Wait for child receipt to land in parent's mailbox while parent is still running.
	waitForCondition(t, 5*time.Second, "child receipt unread in parent mailbox", func() bool {
		pCode, pRaw := env.doAPI(t, http.MethodGet, "/api/v1/bus/messages/peek?mailboxId=task:"+parentID+"&afterSeq=0&limit=10", nil, nil)
		if pCode != http.StatusOK {
			return false
		}
		var peek protocol.BusMessagePeekResponse
		_ = json.Unmarshal(pRaw, &peek)
		return peek.RemainingUnread == 1
	})

	// Run Turn #2 on child so child.readyVersion >= 2.
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+childID+"/followup", protocol.FollowupTaskRequest{
		Message: "Child Turn 2",
		Mode:    protocol.FollowupModeQueue,
	}, nil)
	if code != http.StatusOK && code != http.StatusCreated {
		t.Fatal(string(raw))
	}
	dfC2 := env.waitDispatchForTask(t, childID, 5*time.Second)
	finishChildWithSummary(t, env, dfC2, "CHILD_RESULT_V2", protocol.AttemptSucceeded)

	// Wait for second child receipt to settle into parent's mailbox before verifying isolation.
	waitForCondition(t, 5*time.Second, "second child receipt unread in parent mailbox", func() bool {
		pCode, pRaw := env.doAPI(t, http.MethodGet, "/api/v1/bus/messages/peek?mailboxId=task:"+parentID+"&afterSeq=0&limit=10", nil, nil)
		if pCode != http.StatusOK {
			return false
		}
		var peek protocol.BusMessagePeekResponse
		_ = json.Unmarshal(pRaw, &peek)
		return peek.RemainingUnread == 2
	})

	childNow, err := env.st.GetTask(ctx, childID)
	if err != nil || childNow.ReadyVersion < 2 {
		t.Fatalf("expected child readyVersion >= 2, got %+v err=%v", childNow, err)
	}
	verN := childNow.ReadyVersion

	// Also verify Hebi8 participated inbox currently has unread items > 0, and parent mailbox has remainingUnread == 2!
	_, hebiBeforeRaw := env.doAPI(t, http.MethodGet, "/api/hebi8/inbox", nil, nil)
	var hebiInboxBefore protocol.Hebi8InboxResponse
	_ = json.Unmarshal(hebiBeforeRaw, &hebiInboxBefore)
	if hebiInboxBefore.UnreadCount == 0 {
		t.Fatalf("expected Hebi8 participated inbox unreadCount > 0 before human seen sync")
	}

	// 1. Device A marks child seen up to N (and attempts an over-high N+50 which Hub MUST clamp to N!).
	mCode, mRaw := env.doAPI(t, http.MethodPost, "/api/tasks/seen", protocol.MarkTasksSeenRequest{
		Entries: []protocol.SeenTaskSyncEntry{
			{TaskID: childID, ReadyVersion: verN + 50},
		},
	}, nil)
	if mCode != http.StatusOK {
		t.Fatalf("POST /api/tasks/seen = %d: %s", mCode, string(mRaw))
	}
	var mResp protocol.MarkTasksSeenResponse
	_ = json.Unmarshal(mRaw, &mResp)
	if mResp.SeenTasks[childID] != verN {
		t.Fatalf("expected Hub to clamp seenReadyVersion to readyVersion=%d, got %+v", verN, mResp)
	}

	// Device B receives live `task.seen_updated` over WebSocket!
	select {
	case ev := <-seenEventsCh:
		rawB, _ := json.Marshal(ev.Payload)
		if !strings.Contains(string(rawB), childID) {
			t.Fatalf("expected childID %s in task.seen_updated payload, got %s", childID, string(rawB))
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for task.seen_updated WS broadcast to Device B")
	}

	// Cleared-cache reconnect on Device B: GET /api/bootstrap MUST return seenTasks[childID] == verN!
	bCode, bRaw := env.doAPI(t, http.MethodGet, "/api/bootstrap", nil, nil)
	if bCode != http.StatusOK {
		t.Fatal(string(bRaw))
	}
	var boot protocol.BootstrapResponse
	_ = json.Unmarshal(bRaw, &boot)
	if boot.SeenTasks[childID] != verN {
		t.Fatalf("expected bootstrap seenTasks[%s]=%d, got %+v", childID, verN, boot.SeenTasks)
	}

	// 2. Offline Device B later reports N-1 -> Hub MUST NOT regress below N!
	m2Code, m2Raw := env.doAPI(t, http.MethodPost, "/api/tasks/seen", protocol.MarkTasksSeenRequest{
		Entries: []protocol.SeenTaskSyncEntry{
			{TaskID: childID, ReadyVersion: verN - 1},
		},
	}, nil)
	if m2Code != http.StatusOK {
		t.Fatal(string(m2Raw))
	}
	var m2Resp protocol.MarkTasksSeenResponse
	_ = json.Unmarshal(m2Raw, &m2Resp)
	if m2Resp.SeenTasks[childID] != verN || len(m2Resp.Updated) != 0 {
		t.Fatalf("late N-1 report MUST NOT regress or emit update: got %+v", m2Resp)
	}

	// 3. Verify strict isolation of the 3 read watermarks:
	//    - Human POST /api/tasks/seen did NOT advance Hebi8 inbox ACK and did NOT consume parent's unread direct receipts!
	_, hebiAfterSeenRaw := env.doAPI(t, http.MethodGet, "/api/hebi8/inbox", nil, nil)
	var hebiInboxAfterSeen protocol.Hebi8InboxResponse
	_ = json.Unmarshal(hebiAfterSeenRaw, &hebiInboxAfterSeen)
	if hebiInboxAfterSeen.UnreadCount != hebiInboxBefore.UnreadCount {
		t.Fatalf("human blue-dot seen MUST NOT ack Hebi8 inbox: before=%d after=%d",
			hebiInboxBefore.UnreadCount, hebiInboxAfterSeen.UnreadCount)
	}

	_, peekAfterSeenRaw := env.doAPI(t, http.MethodGet, "/api/v1/bus/messages/peek?mailboxId=task:"+parentID+"&afterSeq=0&limit=10", nil, nil)
	var peekAfterSeen protocol.BusMessagePeekResponse
	_ = json.Unmarshal(peekAfterSeenRaw, &peekAfterSeen)
	if peekAfterSeen.RemainingUnread < 2 {
		t.Fatalf("human blue-dot seen MUST NOT consume agent direct receipts: remainingUnread=%d", peekAfterSeen.RemainingUnread)
	}

	//    - New N+1 output arrives on child -> stale confirmation for N MUST leave child unseen (seen=N < ready=N+1)!
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+childID+"/followup", protocol.FollowupTaskRequest{
		Message: "Child Turn 3 (N+1)",
		Mode:    protocol.FollowupModeQueue,
	}, nil)
	if code != http.StatusOK && code != http.StatusCreated {
		t.Fatal(string(raw))
	}
	dfC3 := env.waitDispatchForTask(t, childID, 5*time.Second)
	finishChildWithSummary(t, env, dfC3, "CHILD_RESULT_V3_N_PLUS_1", protocol.AttemptSucceeded)

	childNPlus1, _ := env.st.GetTask(ctx, childID)
	if childNPlus1.ReadyVersion <= verN {
		t.Fatalf("expected child readyVersion > %d after Turn 3, got %d", verN, childNPlus1.ReadyVersion)
	}
	// Stale confirmation for old verN arrives AFTER N+1:
	_, staleRaw := env.doAPI(t, http.MethodPost, "/api/tasks/seen", protocol.MarkTasksSeenRequest{
		Entries: []protocol.SeenTaskSyncEntry{{TaskID: childID, ReadyVersion: verN}},
	}, nil)
	var staleResp protocol.MarkTasksSeenResponse
	_ = json.Unmarshal(staleRaw, &staleResp)
	if staleResp.SeenTasks[childID] != verN || staleResp.SeenTasks[childID] >= childNPlus1.ReadyVersion {
		t.Fatalf("stale N ack MUST NOT clear N+1 blue dot: seen=%d ready=%d", staleResp.SeenTasks[childID], childNPlus1.ReadyVersion)
	}

	//    - ACKing Hebi8 inbox AND Agent bus_read MUST NOT mark child N+1 seen either!
	ackCode, ackRaw := env.doAPI(t, http.MethodPost, "/api/hebi8/inbox/ack", protocol.Hebi8InboxAckRequest{All: true}, nil)
	if ackCode != http.StatusOK {
		t.Fatalf("hebi8 inbox ack = %d: %s", ackCode, string(ackRaw))
	}
	rCode, rRaw := env.doRunnerDelegate(t, "bus-read", map[string]any{
		"callerTaskId":    parentID,
		"callerAttemptId": dfP1.AttemptID,
		"limit":           10,
	})
	if rCode != http.StatusOK {
		t.Fatalf("agent bus_read = %d: %s", rCode, string(rRaw))
	}

	childStillUnseen, _ := env.st.GetTask(ctx, childID)
	if childStillUnseen.SeenReadyVersion != verN || childStillUnseen.SeenReadyVersion >= childStillUnseen.ReadyVersion {
		t.Fatalf("Hebi8 inbox ACK and agent bus_read MUST NOT advance human seenReadyVersion: seen=%d ready=%d",
			childStillUnseen.SeenReadyVersion, childStillUnseen.ReadyVersion)
	}
	env.finishAttempt(t, dfP1, protocol.AttemptSucceeded)
}
