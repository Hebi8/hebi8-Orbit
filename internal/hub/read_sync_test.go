package hub_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/Hebi8/hebi8-Orbit/internal/hub"
	"github.com/Hebi8/hebi8-Orbit/internal/mcpserver"
	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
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

	// Create a completed subscribed top-level task so Hebi8 participated inbox has an unread top-level item
	// while parentID remains running for the 3-watermark isolation check.
	auxCode, auxRaw := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title: "Top-Level Inbox Baseline",
		Goal:  "Produce top-level unread inbox item",
	}, nil)
	if auxCode != http.StatusCreated {
		t.Fatal(string(auxRaw))
	}
	var auxResp protocol.CreateTaskResponse
	_ = json.Unmarshal(auxRaw, &auxResp)
	dfAux := env.waitDispatchForTask(t, auxResp.Task.TaskID, 5*time.Second)
	finishChildWithSummary(t, env, dfAux, "TOP_LEVEL_INBOX_READY", protocol.AttemptSucceeded)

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

func TestReadSyncSeenEventCursorClampingHumanAckAndReadStatus(t *testing.T) {
	t.Parallel()
	env := setupLightMultiProjectHub(t)
	ctx := context.Background()

	wsURL := "ws" + strings.TrimPrefix(env.ts.URL, "http") + "/ws/client?sinceSeq=0"
	wsConn, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("dial /ws/client: %v", err)
	}
	defer wsConn.CloseNow()

	seenEventsCh := make(chan protocol.EventRecord, 16)
	replayDone := make(chan struct{})
	go func() {
		replayed := false
		for {
			_, data, rErr := wsConn.Read(ctx)
			if rErr != nil {
				return
			}
			var frame protocol.WSServerMessage
			if json.Unmarshal(data, &frame) != nil {
				continue
			}
			if frame.Type == protocol.WSMessageReplayEnd && !replayed {
				replayed = true
				close(replayDone)
				continue
			}
			if (frame.Type == protocol.WSMessageEvent || frame.Type == protocol.WSMessageReplay) && frame.Event != nil {
				if frame.Event.Kind == protocol.EventTasksSeenUpdated {
					seenEventsCh <- *frame.Event
				}
			}
		}
	}()
	select {
	case <-replayDone:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for /ws/client replay_end")
	}

	code, raw := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title: "Event Cursor Task",
		Goal:  "Verify monotonic seen_event_seq and user_read calculation",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create task = %d: %s", code, string(raw))
	}
	var created protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &created)
	taskID := created.Task.TaskID
	df1 := env.waitDispatchForTask(t, taskID, 5*time.Second)

	// Fresh task with zero user-facing assistant replies -> empty user_read status.
	if st, err := env.st.GetTaskHumanReadStatus(ctx, taskID); err != nil || st != "" {
		t.Fatalf("expected empty user_read on fresh task, got %q err=%v", st, err)
	}

	// Attempt 1 (no bus_say): consecutive final_answer chunks WITHOUT messageId merge into 1 visible reply.
	if _, err := env.st.AppendEvent(ctx, store.AppendEventParams{
		StreamID:   "task:" + taskID,
		ProjectID:  "demo-app",
		TaskID:     taskID,
		AttemptID:  df1.AttemptID,
		ActorKind:  protocol.ActorAgent,
		ActorID:    "acp",
		Kind:       protocol.EventACPMessageBatch,
		Visibility: protocol.VisibilityRawACP,
		Payload:    map[string]any{"phase": string(protocol.PhaseFinalAnswer), "text": "Part 1 "},
	}); err != nil {
		t.Fatalf("append final chunk 1: %v", err)
	}
	if _, err := env.st.AppendEvent(ctx, store.AppendEventParams{
		StreamID:   "task:" + taskID,
		ProjectID:  "demo-app",
		TaskID:     taskID,
		AttemptID:  df1.AttemptID,
		ActorKind:  protocol.ActorAgent,
		ActorID:    "acp",
		Kind:       protocol.EventACPMessageBatch,
		Visibility: protocol.VisibilityRawACP,
		Payload:    map[string]any{"phase": string(protocol.PhaseFinalAnswer), "text": "Part 2"},
	}); err != nil {
		t.Fatalf("append final chunk 2: %v", err)
	}
	if st, err := env.st.GetTaskHumanReadStatus(ctx, taskID); err != nil || st != "unread:1" {
		t.Fatalf("expected unread:1 (merged messageId-less final_answer chunks), got %q err=%v", st, err)
	}
	env.finishAttempt(t, df1, protocol.AttemptSucceeded)

	// Attempt 2 (no bus_say): silent close token "Done." MUST NOT be counted as a visible reply.
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+taskID+"/followup", protocol.FollowupTaskRequest{
		Message: "Follow-up turn 2",
		Mode:    protocol.FollowupModeQueue,
	}, nil)
	if code != http.StatusCreated && code != http.StatusOK {
		t.Fatalf("followup turn 2 = %d: %s", code, string(raw))
	}
	df2 := env.waitDispatchForTask(t, taskID, 5*time.Second)
	if _, err := env.st.AppendEvent(ctx, store.AppendEventParams{
		StreamID:   "task:" + taskID,
		ProjectID:  "demo-app",
		TaskID:     taskID,
		AttemptID:  df2.AttemptID,
		ActorKind:  protocol.ActorAgent,
		ActorID:    "acp",
		Kind:       protocol.EventACPMessageBatch,
		Visibility: protocol.VisibilityRawACP,
		Payload:    map[string]any{"phase": string(protocol.PhaseFinalAnswer), "text": "Done."},
	}); err != nil {
		t.Fatalf("append silent Done.: %v", err)
	}
	if st, err := env.st.GetTaskHumanReadStatus(ctx, taskID); err != nil || st != "unread:1" {
		t.Fatalf("expected silent Done. to keep unread:1, got %q err=%v", st, err)
	}
	env.finishAttempt(t, df2, protocol.AttemptSucceeded)

	// Attempt 3: 2 bus_say bubbles (+ 1 editOf) plus trailing final_answer "Done." and epilogue
	// on the SAME attempt epoch -> only the 2 visible bus_say bubbles count (folded trailing prose ignored),
	// and human_notify_seq sits at evSay2.Seq with HumanUnread=true.
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+taskID+"/followup", protocol.FollowupTaskRequest{
		Message: "Follow-up turn 3",
		Mode:    protocol.FollowupModeQueue,
	}, nil)
	if code != http.StatusCreated && code != http.StatusOK {
		t.Fatalf("followup turn 3 = %d: %s", code, string(raw))
	}
	df3 := env.waitDispatchForTask(t, taskID, 5*time.Second)
	evSay1, _, err := env.st.RecordBusSayToUserDetailAndNotify(ctx, taskID, df3.AttemptID, "agent:hub-node", "First update", "", "", "say-1", false)
	if err != nil {
		t.Fatalf("RecordBusSay 1: %v", err)
	}
	if _, _, _, _, err := env.st.RecordBusSayToUserEditDetailAndNotify(ctx, taskID, df3.AttemptID, "agent:hub-node", evSay1.EventID, "First update revised", "", "", "say-1-edit", false); err != nil {
		t.Fatalf("RecordBusSay edit: %v", err)
	}
	evSay2, _, err := env.st.RecordBusSayToUserDetailAndNotify(ctx, taskID, df3.AttemptID, "agent:hub-node", "Second update", "", "", "say-2", true)
	if err != nil {
		t.Fatalf("RecordBusSay 2: %v", err)
	}
	var evLastOnTask protocol.EventRecord
	for _, trailing := range []string{"Done.", "Trailing folded epilogue after bus_say"} {
		ev, aErr := env.st.AppendEvent(ctx, store.AppendEventParams{
			StreamID:   "task:" + taskID,
			ProjectID:  "demo-app",
			TaskID:     taskID,
			AttemptID:  df3.AttemptID,
			ActorKind:  protocol.ActorAgent,
			ActorID:    "acp",
			Kind:       protocol.EventACPMessageBatch,
			Visibility: protocol.VisibilityRawACP,
			Payload:    map[string]any{"phase": string(protocol.PhaseFinalAnswer), "text": trailing},
		})
		if aErr != nil {
			t.Fatalf("append trailing final_answer %q: %v", trailing, aErr)
		}
		evLastOnTask = ev
	}

	if st, err := env.st.GetTaskHumanReadStatus(ctx, taskID); err != nil || st != "unread:3" {
		t.Fatalf("expected unread:3 (1 merged final_answer in att1 + 2 bus_say in att3, Done. & folded epilogue excluded), got %q err=%v", st, err)
	}

	// 1. Mark seen up to evSay1.Seq WITHOUT supplying seenEventId -> Hub resolves evSay1.EventID,
	//    advances human_ack_seq partially without clearing unread notification, and broadcasts WS update.
	mCode, mRaw := env.doAPI(t, http.MethodPost, "/api/tasks/seen", protocol.MarkTasksSeenRequest{
		Entries: []protocol.SeenTaskSyncEntry{
			{TaskID: taskID, SeenEventSeq: evSay1.Seq},
		},
	}, nil)
	if mCode != http.StatusOK {
		t.Fatalf("POST /api/tasks/seen = %d: %s", mCode, string(mRaw))
	}
	var mResp protocol.MarkTasksSeenResponse
	_ = json.Unmarshal(mRaw, &mResp)
	gotCur, ok := mResp.SeenEvents[taskID]
	if !ok || gotCur.Seq != evSay1.Seq || gotCur.EventID != evSay1.EventID {
		t.Fatalf("expected SeenEvents[%s]={%d %s}, got %+v", taskID, evSay1.Seq, evSay1.EventID, mResp)
	}
	if len(mResp.Updated) != 1 || mResp.Updated[0].SeenEventSeq != evSay1.Seq || mResp.Updated[0].SeenEventID != evSay1.EventID {
		t.Fatalf("unexpected Updated entry: %+v", mResp.Updated)
	}

	select {
	case ev := <-seenEventsCh:
		rawB, _ := json.Marshal(ev.Payload)
		if !strings.Contains(string(rawB), `"seenEventSeq"`) || !strings.Contains(string(rawB), evSay1.EventID) {
			t.Fatalf("expected seenEventSeq and seenEventId in task.seen_updated payload, got %s", string(rawB))
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for task.seen_updated WS broadcast")
	}

	// att1's final_answer and evSay1 are both <= evSay1.Seq; only evSay2 remains unread.
	if st, err := env.st.GetTaskHumanReadStatus(ctx, taskID); err != nil || st != "unread:1,last_seen:"+evSay1.EventID {
		t.Fatalf("expected unread:1,last_seen:%s, got %q err=%v", evSay1.EventID, st, err)
	}

	// Verify TaskSummary, Timeline, and Bootstrap projections all carry SeenEventSeq/SeenEventID.
	tkMid, err := env.st.GetTask(ctx, taskID)
	if err != nil || tkMid.SeenEventSeq != evSay1.Seq || tkMid.SeenEventID != evSay1.EventID || !tkMid.HumanUnread {
		t.Fatalf("unexpected TaskSummary after partial seen: %+v err=%v", tkMid, err)
	}
	tlCode, tlRaw := env.doAPI(t, http.MethodGet, "/api/tasks/"+taskID+"/timeline", nil, nil)
	if tlCode != http.StatusOK {
		t.Fatalf("GET timeline = %d: %s", tlCode, string(tlRaw))
	}
	var tl protocol.TaskTimelineResponse
	_ = json.Unmarshal(tlRaw, &tl)
	if tl.Task.SeenEventSeq != evSay1.Seq || tl.Task.SeenEventID != evSay1.EventID {
		t.Fatalf("timeline task missing seenEvent cursor: %+v", tl.Task)
	}

	bCode, bRaw := env.doAPI(t, http.MethodGet, "/api/bootstrap", nil, nil)
	if bCode != http.StatusOK {
		t.Fatalf("GET bootstrap = %d: %s", bCode, string(bRaw))
	}
	var boot protocol.BootstrapResponse
	_ = json.Unmarshal(bRaw, &boot)
	if boot.SeenEvents[taskID].Seq != evSay1.Seq || boot.SeenEvents[taskID].EventID != evSay1.EventID {
		t.Fatalf("bootstrap SeenEvents mismatch: %+v", boot.SeenEvents)
	}

	// 2. Over-high future seq MUST clamp to task's max event seq (evLastOnTask.Seq),
	//    mark user_read="all", and advance human_ack_seq to human_notify_seq without touching hebi8_ack_seq.
	m2Code, m2Raw := env.doAPI(t, http.MethodPost, "/api/tasks/seen", protocol.MarkTasksSeenRequest{
		Entries: []protocol.SeenTaskSyncEntry{
			{TaskID: taskID, SeenEventSeq: evLastOnTask.Seq + 99999, SeenEventID: "evt_future_bogus"},
		},
	}, nil)
	if m2Code != http.StatusOK {
		t.Fatalf("POST /api/tasks/seen clamp = %d: %s", m2Code, string(m2Raw))
	}
	var m2Resp protocol.MarkTasksSeenResponse
	_ = json.Unmarshal(m2Raw, &m2Resp)
	if m2Resp.SeenEvents[taskID].Seq != evLastOnTask.Seq || m2Resp.SeenEvents[taskID].EventID != evLastOnTask.EventID {
		t.Fatalf("expected clamp to (%d, %s), got %+v", evLastOnTask.Seq, evLastOnTask.EventID, m2Resp.SeenEvents[taskID])
	}
	if st, err := env.st.GetTaskHumanReadStatus(ctx, taskID); err != nil || st != "all" {
		t.Fatalf("expected user_read=all after clamping to latest event, got %q err=%v", st, err)
	}

	var humanAck, humanNotify, hebi8Ack int64
	if err := env.st.ReadDB().QueryRowContext(ctx, `
		SELECT human_ack_seq, human_notify_seq, hebi8_ack_seq FROM human_participated_tasks WHERE task_id = ?
	`, taskID).Scan(&humanAck, &humanNotify, &hebi8Ack); err != nil {
		t.Fatalf("query human_participated_tasks: %v", err)
	}
	if humanNotify != evSay2.Seq || humanAck != evSay2.Seq {
		t.Fatalf("expected human_ack_seq=%d == human_notify_seq=%d, got ack=%d notify=%d", evSay2.Seq, evSay2.Seq, humanAck, humanNotify)
	}
	if hebi8Ack != 0 {
		t.Fatalf("seen_event_seq sync MUST NOT modify hebi8_ack_seq, got %d", hebi8Ack)
	}

	// 3. Stale lower seenEventSeq MUST NOT regress or emit update.
	m3Code, m3Raw := env.doAPI(t, http.MethodPost, "/api/tasks/seen", protocol.MarkTasksSeenRequest{
		Entries: []protocol.SeenTaskSyncEntry{
			{TaskID: taskID, SeenEventSeq: evSay1.Seq, SeenEventID: evSay1.EventID},
		},
	}, nil)
	if m3Code != http.StatusOK {
		t.Fatalf("POST /api/tasks/seen stale = %d: %s", m3Code, string(m3Raw))
	}
	var m3Resp protocol.MarkTasksSeenResponse
	_ = json.Unmarshal(m3Raw, &m3Resp)
	if len(m3Resp.Updated) != 0 || m3Resp.SeenEvents[taskID].Seq != evLastOnTask.Seq {
		t.Fatalf("stale seenEventSeq must not regress or emit update: %+v", m3Resp)
	}

	// 4. Explicit non-clamped seenEventId is sanitized (strips XML-unsafe chars including '&') and capped at <= 128 bytes.
	evAfter, err := env.st.AppendEvent(ctx, store.AppendEventParams{
		StreamID:   "task:" + taskID,
		ProjectID:  "demo-app",
		TaskID:     taskID,
		AttemptID:  df3.AttemptID,
		ActorKind:  protocol.ActorAgent,
		ActorID:    "acp",
		Kind:       protocol.EventACPMessageBatch,
		Visibility: protocol.VisibilityRawACP,
		Payload:    map[string]any{"phase": string(protocol.PhaseFinalAnswer), "text": "Follow-up reply"},
	})
	if err != nil {
		t.Fatalf("append post-seen event: %v", err)
	}
	dirtyID := `<"&evt_` + strings.Repeat("z", 160) + `">`
	m4Code, m4Raw := env.doAPI(t, http.MethodPost, "/api/tasks/seen", protocol.MarkTasksSeenRequest{
		Entries: []protocol.SeenTaskSyncEntry{
			{TaskID: taskID, SeenEventSeq: evAfter.Seq, SeenEventID: dirtyID},
		},
	}, nil)
	if m4Code != http.StatusOK {
		t.Fatalf("POST /api/tasks/seen dirty ID = %d: %s", m4Code, string(m4Raw))
	}
	var m4Resp protocol.MarkTasksSeenResponse
	_ = json.Unmarshal(m4Raw, &m4Resp)
	gotSanitized := m4Resp.SeenEvents[taskID].EventID
	if len(gotSanitized) != 128 || strings.ContainsAny(gotSanitized, `&<>"'`) || !strings.HasPrefix(gotSanitized, "evt_") {
		t.Fatalf("expected sanitized 128-byte seenEventId, got len=%d val=%q", len(gotSanitized), gotSanitized)
	}

	env.finishAttempt(t, df3, protocol.AttemptSucceeded)

	// 5. Silent subscribed_wakeup (Done. close token / empty, zero bus_say, zero human input) MUST NOT count as unread,
	//    while substantive non-silent prose on subscribed_wakeup DOES count as unread; hebi8_patrol keeps folding non-bus_say prose.
	if _, _, err := env.st.SetTaskHumanSubscription(ctx, taskID, true, "human"); err != nil {
		t.Fatalf("SetTaskHumanSubscription: %v", err)
	}
	_, silentAtt, _, err := env.st.CreateNextAttempt(ctx, store.CreateNextAttemptParams{
		TaskID:      taskID,
		MachineID:   "hub-node",
		Adapter:     protocol.AdapterAgy,
		TriggerKind: protocol.TriggerFollowup,
		Prompt:      "[Bus Wakeup · cron]\nScheduled patrol check",
		TriggerPayload: map[string]any{
			"busWakeReason": "cron",
		},
		ActorKind: protocol.ActorSystem,
		ActorID:   "bus_wake",
	})
	if err != nil {
		t.Fatalf("CreateNextAttempt subscribed_wakeup: %v", err)
	}
	if silentAtt.TurnPresenceMode != protocol.TurnPresenceSubscribedWakeup {
		t.Fatalf("expected turn_presence_mode=%q, got %q", protocol.TurnPresenceSubscribedWakeup, silentAtt.TurnPresenceMode)
	}
	if _, err := env.st.AppendEvent(ctx, store.AppendEventParams{
		StreamID:   "task:" + taskID,
		ProjectID:  "demo-app",
		TaskID:     taskID,
		AttemptID:  silentAtt.AttemptID,
		ActorKind:  protocol.ActorAgent,
		ActorID:    "acp",
		Kind:       protocol.EventACPMessageBatch,
		Visibility: protocol.VisibilityRawACP,
		Payload:    map[string]any{"phase": string(protocol.PhaseFinalAnswer), "text": "Done."},
	}); err != nil {
		t.Fatalf("append silent patrol Done.: %v", err)
	}
	if st, err := env.st.GetTaskHumanReadStatus(ctx, taskID); err != nil || st != "all" {
		t.Fatalf("expected silent subscribed_wakeup Done. to be excluded (user_read=all), got %q err=%v", st, err)
	}

	// Substantive prose on subscribed_wakeup (zero bus_say) MUST count as unread until seen.
	evWakeProse, err := env.st.AppendEvent(ctx, store.AppendEventParams{
		StreamID:   "task:" + taskID,
		ProjectID:  "demo-app",
		TaskID:     taskID,
		AttemptID:  silentAtt.AttemptID,
		ActorKind:  protocol.ActorAgent,
		ActorID:    "acp",
		Kind:       protocol.EventACPMessageBatch,
		Visibility: protocol.VisibilityRawACP,
		Payload:    map[string]any{"phase": string(protocol.PhaseFinalAnswer), "text": "## Investigation Report\nRoot cause confirmed."},
	})
	if err != nil {
		t.Fatalf("append substantive prose on subscribed_wakeup: %v", err)
	}
	if st, err := env.st.GetTaskHumanReadStatus(ctx, taskID); err != nil || st != "unread:1,last_seen:"+gotSanitized {
		t.Fatalf("expected substantive prose on subscribed_wakeup to report unread:1,last_seen:%s, got %q err=%v", gotSanitized, st, err)
	}
	if _, err := env.st.MarkTasksSeen(ctx, []protocol.SeenTaskSyncEntry{{TaskID: taskID, SeenEventSeq: evWakeProse.Seq, SeenEventID: evWakeProse.EventID}}, "human"); err != nil {
		t.Fatalf("MarkTasksSeen evWakeProse: %v", err)
	}
	if st, err := env.st.GetTaskHumanReadStatus(ctx, taskID); err != nil || st != "all" {
		t.Fatalf("expected all after seeing subscribed_wakeup prose, got %q err=%v", st, err)
	}
	gotSanitized = evWakeProse.EventID

	// If a subscribed_wakeup DOES emit bus_say(to="user"), that bus_say MUST count as unread.
	evWakeSay, _, err := env.st.RecordBusSayToUserDetailAndNotify(ctx, taskID, silentAtt.AttemptID, "agent:hub-node", "CI failed on master", "", "", "say-wake-alert", false)
	if err != nil {
		t.Fatalf("RecordBusSay on wakeup: %v", err)
	}
	if st, err := env.st.GetTaskHumanReadStatus(ctx, taskID); err != nil || st != "unread:1,last_seen:"+gotSanitized {
		t.Fatalf("expected bus_say on subscribed_wakeup to report unread:1,last_seen:%s, got %q err=%v", gotSanitized, st, err)
	}
	// Under dc4ca02, a non-final bus_say(end=false) followed by a concluding native streaming Detail
	// counts BOTH visible replies so user_read stays unread until the human reads the concluding Detail.
	evWakeDetail, err := env.st.AppendEvent(ctx, store.AppendEventParams{
		StreamID:   "task:" + taskID,
		ProjectID:  "demo-app",
		TaskID:     taskID,
		AttemptID:  silentAtt.AttemptID,
		ActorKind:  protocol.ActorAgent,
		ActorID:    "acp",
		Kind:       protocol.EventACPMessageBatch,
		Visibility: protocol.VisibilityRawACP,
		Payload:    map[string]any{"text": "## CI Failure Detail\n| Job | Status |\n| - | - |"},
	})
	if err != nil {
		t.Fatalf("append concluding native Detail after non-final bus_say: %v", err)
	}
	if st, err := env.st.GetTaskHumanReadStatus(ctx, taskID); err != nil || st != "unread:2,last_seen:"+gotSanitized {
		t.Fatalf("expected unread:2 (bus_say(end=false) + concluding native Detail), got %q err=%v", st, err)
	}
	if _, err := env.st.MarkTasksSeen(ctx, []protocol.SeenTaskSyncEntry{{TaskID: taskID, SeenEventSeq: evWakeSay.Seq, SeenEventID: evWakeSay.EventID}}, "human"); err != nil {
		t.Fatalf("MarkTasksSeen evWakeSay: %v", err)
	}
	if st, err := env.st.GetTaskHumanReadStatus(ctx, taskID); err != nil || st != "unread:1,last_seen:"+evWakeSay.EventID {
		t.Fatalf("expected concluding Detail to stay unread after seeing only bus_say(end=false), got %q err=%v", st, err)
	}
	if _, err := env.st.MarkTasksSeen(ctx, []protocol.SeenTaskSyncEntry{{TaskID: taskID, SeenEventSeq: evWakeDetail.Seq, SeenEventID: evWakeDetail.EventID}}, "human"); err != nil {
		t.Fatalf("MarkTasksSeen evWakeDetail: %v", err)
	}
	if st, err := env.st.GetTaskHumanReadStatus(ctx, taskID); err != nil || st != "all" {
		t.Fatalf("expected all after seeing concluding Detail, got %q err=%v", st, err)
	}

	// 6. Silent hebi8_patrol (zero bus_say, zero human input) preserves existing non-bus_say prose suppression.
	paTask, _, err := env.st.EnsureHebi8MainTask(ctx, protocol.AdapterAgy)
	if err != nil {
		t.Fatalf("EnsureHebi8MainTask: %v", err)
	}
	_, paPatrolAtt, _, err := env.st.CreateNextAttempt(ctx, store.CreateNextAttemptParams{
		TaskID:      paTask.TaskID,
		MachineID:   "hub-node",
		Adapter:     protocol.AdapterAgy,
		TriggerKind: protocol.TriggerFollowup,
		Prompt:      "[Bus Wakeup · cron]\nHebi8 patrol check",
		TriggerPayload: map[string]any{
			"busWakeReason": "cron",
		},
		ActorKind: protocol.ActorSystem,
		ActorID:   "bus_wake",
	})
	if err != nil {
		t.Fatalf("CreateNextAttempt hebi8_patrol: %v", err)
	}
	if paPatrolAtt.TurnPresenceMode != protocol.TurnPresenceHebi8Patrol {
		t.Fatalf("expected turn_presence_mode=%q, got %q", protocol.TurnPresenceHebi8Patrol, paPatrolAtt.TurnPresenceMode)
	}
	if _, err := env.st.AppendEvent(ctx, store.AppendEventParams{
		StreamID:   "task:" + paTask.TaskID,
		ProjectID:  protocol.PAProjectID,
		TaskID:     paTask.TaskID,
		AttemptID:  paPatrolAtt.AttemptID,
		ActorKind:  protocol.ActorAgent,
		ActorID:    "acp",
		Kind:       protocol.EventACPMessageBatch,
		Visibility: protocol.VisibilityRawACP,
		Payload:    map[string]any{"phase": string(protocol.PhaseFinalAnswer), "text": "Patrol quiet, staying silent."},
	}); err != nil {
		t.Fatalf("append hebi8_patrol prose: %v", err)
	}
	if st, err := env.st.GetTaskHumanReadStatus(ctx, paTask.TaskID); err != nil || st != "" {
		t.Fatalf("expected silent hebi8_patrol non-bus_say prose to remain excluded, got %q err=%v", st, err)
	}
}

func TestBusReadReportsLiveUserReadAndPassesThroughMCP(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	fb := newFakeStandbyBusd(t)

	tmp := t.TempDir()
	cfgDir, dataDir := filepath.Join(tmp, "cfg"), filepath.Join(tmp, "data")
	for _, dir := range []string{cfgDir, dataDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	runnerToken := "runner-userread-secret"
	sum := sha256.Sum256([]byte(runnerToken))
	if err := os.WriteFile(filepath.Join(cfgDir, "machines.yaml"), []byte(
		"schemaVersion: 1\nmachines:\n  hub-node:\n    displayName: hub-node\n    transport: local_ws\n    tokenHash: \"sha256:"+hex.EncodeToString(sum[:])+"\"\n    capabilities: [local]\n",
	), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfgDir, "projects.yaml"), []byte(
		"schemaVersion: 1\nprojects:\n  demo-app:\n    displayName: Demo\n    repoIdentity: local:demo-app\n    defaultBranch: main\n    defaultCapability: local\n    defaultAdapter: agy\n",
	), 0o644); err != nil {
		t.Fatal(err)
	}

	st, err := store.Open(ctx, filepath.Join(dataDir, "orbit.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	cfg := protocol.DefaultHubConfig()
	cfg.ListenAddr = "127.0.0.1:4310"
	cfg.DataDir = dataDir
	cfg.ConfigDir = cfgDir
	cfg.DevOpen = true
	cfg.DisableAutoBus = true
	srv, err := hub.NewServer(ctx, hub.ServerOptions{
		HubConfig:      cfg,
		Store:          st,
		BusHTTPURL:     fb.srv.URL,
		DisableAutoBus: true,
	})
	if err != nil {
		t.Fatalf("hub.NewServer: %v", err)
	}
	if err := srv.BusBridge().Start(ctx); err != nil {
		srv.Shutdown()
		t.Fatalf("BusBridge.Start: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(func() {
		srv.Shutdown()
		ts.Close()
	})

	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws/runner"
	conn, dispatches, _ := dialTestRunnerWSWithInject(t, ctx, wsURL, "hub-node", "run_userread_1", runnerToken, protocol.AdapterAgy)
	t.Cleanup(func() { _ = conn.Close(websocket.StatusNormalClosure, "done") })

	createBody, _ := json.Marshal(protocol.CreateTaskRequest{
		Title:   "Live bus_read user_read",
		Goal:    "Check live user_read in bus_read",
		Adapter: protocol.AdapterAgy,
	})
	cReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, ts.URL+"/api/projects/demo-app/tasks", bytes.NewReader(createBody))
	cReq.Header.Set("Content-Type", "application/json")
	cReq.Header.Set("X-Orbit-Request", "1")
	cResp, err := http.DefaultClient.Do(cReq)
	if err != nil {
		t.Fatalf("create task request: %v", err)
	}
	var created protocol.CreateTaskResponse
	_ = json.NewDecoder(cResp.Body).Decode(&created)
	cResp.Body.Close()
	if cResp.StatusCode != http.StatusCreated {
		t.Fatalf("create task status = %d", cResp.StatusCode)
	}
	taskID := created.Task.TaskID

	var attID string
	select {
	case df := <-dispatches:
		attID = df.AttemptID
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for attempt dispatch")
	}

	callBusRead := func() []byte {
		t.Helper()
		body, _ := json.Marshal(map[string]any{
			"callerTaskId":    taskID,
			"callerAttemptId": attID,
			"limit":           10,
			"defer_ack":       true,
		})
		req := httptest.NewRequest(http.MethodPost, "/api/runner/delegate/bus-read", bytes.NewReader(body))
		req.RemoteAddr = "127.0.0.1:4100"
		req.Header.Set("X-Orbit-Machine-Id", "hub-node")
		req.Header.Set("Authorization", "Bearer "+runnerToken)
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		srv.Handler().ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("bus-read = %d: %s", w.Code, w.Body.String())
		}
		return w.Body.Bytes()
	}

	// 1. Fresh task -> user_read omitted.
	var r0 map[string]any
	_ = json.Unmarshal(callBusRead(), &r0)
	if _, present := r0["user_read"]; present {
		t.Fatalf("expected user_read omitted on fresh task, got %+v", r0)
	}

	// 2. Emit 2 bus_say replies -> bus_read reports unread:2.
	ev1, _, err := st.RecordBusSayToUserDetailAndNotify(ctx, taskID, attID, "agent:hub-node", "Reply 1", "", "", "br-1", false)
	if err != nil {
		t.Fatalf("say 1: %v", err)
	}
	ev2, _, err := st.RecordBusSayToUserDetailAndNotify(ctx, taskID, attID, "agent:hub-node", "Reply 2", "", "", "br-2", true)
	if err != nil {
		t.Fatalf("say 2: %v", err)
	}

	var r1 map[string]any
	_ = json.Unmarshal(callBusRead(), &r1)
	if r1["user_read"] != "unread:2" {
		t.Fatalf("expected user_read=unread:2, got %+v", r1)
	}

	// 3. Human marks ev1 seen -> bus_read reports unread:1,last_seen:<ev1>, and SplitBusRead preserves user_read.
	if _, err := st.MarkTasksSeen(ctx, []protocol.SeenTaskSyncEntry{{TaskID: taskID, SeenEventSeq: ev1.Seq, SeenEventID: ev1.EventID}}, "human"); err != nil {
		t.Fatalf("MarkTasksSeen ev1: %v", err)
	}
	raw2 := callBusRead()
	wantPartial := "unread:1,last_seen:" + ev1.EventID
	stripped, _, err := mcpserver.SplitBusRead(raw2, nil)
	if err != nil {
		t.Fatalf("SplitBusRead: %v", err)
	}
	var mcpObj map[string]any
	_ = json.Unmarshal(stripped, &mcpObj)
	if mcpObj["user_read"] != wantPartial {
		t.Fatalf("expected MCP bus_read output user_read=%q, got %+v", wantPartial, mcpObj)
	}

	// 4. Human marks ev2 seen -> bus_read reports user_read="all".
	if _, err := st.MarkTasksSeen(ctx, []protocol.SeenTaskSyncEntry{{TaskID: taskID, SeenEventSeq: ev2.Seq, SeenEventID: ev2.EventID}}, "human"); err != nil {
		t.Fatalf("MarkTasksSeen ev2: %v", err)
	}
	var r3 map[string]any
	_ = json.Unmarshal(callBusRead(), &r3)
	if r3["user_read"] != "all" {
		t.Fatalf("expected user_read=all, got %+v", r3)
	}
}
