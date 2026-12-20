package hub_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

func finishChildWithSummary(t *testing.T, env *busHubTestEnv, df protocol.AttemptDispatchFrame, replySummary string, st protocol.AttemptState) {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UnixMilli()
	items := []protocol.OutboxItem{
		{
			OutboxSeq: 1,
			EventID:   "evt_run_" + df.AttemptID,
			FrameType: protocol.OutboxFrameState,
			Payload:   map[string]any{"state": string(protocol.AttemptRunning)},
			TS:        now,
		},
	}
	seq := int64(2)
	if replySummary != "" {
		items = append(items, protocol.OutboxItem{
			OutboxSeq: seq,
			EventID:   "evt_msg_" + df.AttemptID,
			FrameType: protocol.OutboxFrameEvents,
			Payload: map[string]any{
				"events": []map[string]any{
					{
						"eventId":    "evt_raw_" + df.AttemptID,
						"kind":       string(protocol.EventACPMessageBatch),
						"visibility": string(protocol.VisibilityRawACP),
						"actorKind":  string(protocol.ActorAgent),
						"actorId":    string(df.Adapter),
						"payload":    map[string]any{"text": replySummary},
						"createdAt":  now + 1,
					},
				},
			},
			TS: now + 1,
		})
		seq++
	}
	termPayload := map[string]any{"state": string(st)}
	if st == protocol.AttemptFailed {
		termPayload["errorCode"] = "WORKER_ERR"
		termPayload["errorDetail"] = replySummary
	}
	items = append(items, protocol.OutboxItem{
		OutboxSeq: seq,
		EventID:   "evt_fin_" + df.AttemptID,
		FrameType: protocol.OutboxFrameState,
		Payload:   termPayload,
		TS:        now + 2,
	})
	sendRunnerJSON(t, ctx, env.runnerConn, protocol.AttemptOutboxBatchFrame{
		Type:       protocol.RunnerMsgOutboxBatch,
		AttemptID:  df.AttemptID,
		LeaseToken: df.LeaseToken,
		Items:      items,
	})
	waitAttemptTerminalLocal(t, env.st, df.AttemptID)
}

// TestWave3C_ChildReceipts_MailboxCoalescing_ZeroSummaryInjection_Race_Restart_AndUserStop proves §4.4 `3C 回执`:
//   - Busy parent receives multiple child receipts: 0 queued followups, 0 summary text in hook-check or delegate piggyback
//   - Consuming all via bus_read -> 0 wakeups when parent finishes turn
//   - Partial bus_read -> single merged TriggerChildResult wakeup containing ONLY remaining receipts with source/status/msg_id references and 0 summary text (even inside session_recovery_opening)
//   - Concurrent bus_read vs turn-end running->idle transition: zero lost receipts, zero duplicate deliveries
//   - Hub restart / crash-between-Say-and-Commit replay & hookless idle fallback: idempotent dedup, zero duplicates
//   - User actively stops parent (cancelled): retains inspectable mailbox + timeline receipt without auto-resuming
func TestWave3C_ChildReceipts_MailboxCoalescing_ZeroSummaryInjection_Race_Restart_AndUserStop(t *testing.T) {
	env := setupBusHubEnv(t)
	ctx := context.Background()

	// 1. Start Parent Turn #1 (busy working).
	code, raw := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title: "Wave 3C Busy Parent",
		Goal:  "Coordinate parallel subsessions",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create parent = %d: %s", code, string(raw))
	}
	var parentResp protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &parentResp)
	parentID := parentResp.Task.TaskID
	dfP1 := env.waitDispatchForTask(t, parentID, 5*time.Second)

	// Mark parent Turn #1 running.
	sendRunnerJSON(t, ctx, env.runnerConn, protocol.AttemptOutboxBatchFrame{
		Type:       protocol.RunnerMsgOutboxBatch,
		AttemptID:  dfP1.AttemptID,
		LeaseToken: dfP1.LeaseToken,
		Items: []protocol.OutboxItem{
			{OutboxSeq: 1, EventID: "ep1_run", FrameType: protocol.OutboxFrameState, Payload: map[string]any{"state": string(protocol.AttemptRunning)}},
		},
	})

	// Spawn 3 immediate children while Parent is busy in Turn #1.
	childIDs := make([]string, 3)
	childSecrets := []string{"SECRET_BODY_ALPHA_101", "SECRET_BODY_BETA_202", "SECRET_BODY_GAMMA_303"}
	for i := 0; i < 3; i++ {
		cCode, cRaw := env.doAPI(t, http.MethodPost, "/api/tasks/"+parentID+"/children", protocol.CreateChildTaskRequest{
			Title:        fmt.Sprintf("Immediate Worker %d", i+1),
			Role:         fmt.Sprintf("role-%d", i+1),
			Goal:         fmt.Sprintf("Work %d", i+1),
			SettlePolicy: "immediate",
		}, nil)
		if cCode != http.StatusCreated {
			t.Fatalf("create child %d = %d: %s", i+1, cCode, string(cRaw))
		}
		var cr protocol.CreateTaskResponse
		_ = json.Unmarshal(cRaw, &cr)
		childIDs[i] = cr.Task.TaskID
		dfC := env.waitDispatchForTask(t, cr.Task.TaskID, 5*time.Second)
		finishChildWithSummary(t, env, dfC, childSecrets[i], protocol.AttemptSucceeded)
	}

	// Wait for all 3 receipts to enter parent mailbox & timeline (`task.child_receipt`).
	waitForCondition(t, 5*time.Second, "3 child receipts deposited while parent busy", func() bool {
		tl, err := env.st.GetTaskTimeline(ctx, parentID, 0, false)
		if err != nil {
			return false
		}
		rcCount := 0
		for _, ev := range tl.Events {
			if ev.Kind == protocol.EventTaskChildReceipt {
				rcCount++
			}
		}
		return rcCount == 3
	})

	// Verify ZERO queued followups (`task_pending_inputs`) while parent is busy!
	tlBusy, err := env.st.GetTaskTimeline(ctx, parentID, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(tlBusy.PendingInputs) != 0 || len(tlBusy.Attempts) != 1 {
		t.Fatalf("expected 0 queued followups and 1 active attempt while busy, got pending=%d attempts=%d",
			len(tlBusy.PendingInputs), len(tlBusy.Attempts))
	}

	// Verify Hook check & delegate tool piggyback (`unread_direct` / `unread_hint`) carry unread count + reference WITHOUT injecting any child body/summary!
	hCode, hRaw := env.doRunnerDelegate(t, "bus-hook-check", map[string]any{
		"callerTaskId":    parentID,
		"callerAttemptId": dfP1.AttemptID,
	})
	if hCode != http.StatusOK {
		t.Fatalf("bus-hook-check = %d: %s", hCode, string(hRaw))
	}
	for _, secret := range childSecrets {
		if strings.Contains(string(hRaw), secret) {
			t.Fatalf("hook-check leaked child receipt body %q: %s", secret, string(hRaw))
		}
	}
	if !strings.Contains(string(hRaw), `"unread_count":3`) || !strings.Contains(string(hRaw), "child_receipt") {
		t.Fatalf("expected unread_count=3 and child_receipt reference in hook-check, got: %s", string(hRaw))
	}

	// Check piggyback on a non-list bus action (bus-say to child 1) AND verify unread_hint has zero summary text!
	sayCode, sayRaw := env.doRunnerDelegate(t, "bus-say", map[string]any{
		"callerTaskId":    parentID,
		"callerAttemptId": dfP1.AttemptID,
		"to":              "task:" + childIDs[0],
		"body":            "ack ping",
		"noWake":          true,
	})
	if sayCode != http.StatusOK {
		t.Fatalf("delegate bus-say = %d: %s", sayCode, string(sayRaw))
	}
	for _, secret := range childSecrets {
		if strings.Contains(string(sayRaw), secret) {
			t.Fatalf("delegate piggyback leaked child receipt body %q: %s", secret, string(sayRaw))
		}
	}
	if !strings.Contains(string(sayRaw), `"unread_direct":3`) || !strings.Contains(string(sayRaw), `"unread_hint"`) {
		t.Fatalf("expected unread_direct=3 and unread_hint piggybacked on delegate tool response, got: %s", string(sayRaw))
	}

	// 2. Full bus_read while busy -> consumes all 3 receipts -> 0 wakeups when Turn #1 naturally ends!
	rCode, rRaw := env.doRunnerDelegate(t, "bus-read", map[string]any{
		"callerTaskId":    parentID,
		"callerAttemptId": dfP1.AttemptID,
		"limit":           10,
	})
	if rCode != http.StatusOK {
		t.Fatalf("delegate bus-read = %d: %s", rCode, string(rRaw))
	}
	for _, secret := range childSecrets {
		if !strings.Contains(string(rRaw), secret) {
			t.Fatalf("expected bus_read to return full receipt body %q, got: %s", secret, string(rRaw))
		}
	}

	env.finishAttempt(t, dfP1, protocol.AttemptSucceeded)
	waitAttemptTerminalLocal(t, env.st, dfP1.AttemptID)
	assertNoDispatchForTask(t, env, parentID, 450*time.Millisecond)

	// 3. Partial bus_read: start Parent Turn #2, finish 3 new children (C4, C5, C6), read ONLY C4 via bus_read(msg_id),
	//    then end Turn #2 -> Parent wakes STRICTLY ONCE with C5 & C6 merged and ZERO summary injection!
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+parentID+"/followup", protocol.FollowupTaskRequest{
		Message: "Start Turn 2 for partial read test",
		Mode:    protocol.FollowupModeQueue,
	}, nil)
	if code != http.StatusOK && code != http.StatusCreated {
		t.Fatalf("followup turn 2 = %d: %s", code, string(raw))
	}
	dfP2 := env.waitDispatchForTask(t, parentID, 5*time.Second)
	sendRunnerJSON(t, ctx, env.runnerConn, protocol.AttemptOutboxBatchFrame{
		Type:       protocol.RunnerMsgOutboxBatch,
		AttemptID:  dfP2.AttemptID,
		LeaseToken: dfP2.LeaseToken,
		Items: []protocol.OutboxItem{
			{OutboxSeq: 1, EventID: "ep2_run", FrameType: protocol.OutboxFrameState, Payload: map[string]any{"state": string(protocol.AttemptRunning)}},
		},
	})

	batch2IDs := make([]string, 3)
	batch2Secrets := []string{"PARTIAL_DELTA_404", "PARTIAL_EPSILON_505", "PARTIAL_ZETA_606"}
	for i := 0; i < 3; i++ {
		cCode, cRaw := env.doAPI(t, http.MethodPost, "/api/tasks/"+parentID+"/children", protocol.CreateChildTaskRequest{
			Title:        fmt.Sprintf("Batch2 Worker %d", i+4),
			Goal:         fmt.Sprintf("Batch2 work %d", i+4),
			SettlePolicy: "immediate",
		}, nil)
		if cCode != http.StatusCreated {
			t.Fatalf("create batch2 child = %d: %s", cCode, string(cRaw))
		}
		var cr protocol.CreateTaskResponse
		_ = json.Unmarshal(cRaw, &cr)
		batch2IDs[i] = cr.Task.TaskID
		dfC := env.waitDispatchForTask(t, cr.Task.TaskID, 5*time.Second)
		finishChildWithSummary(t, env, dfC, batch2Secrets[i], protocol.AttemptSucceeded)
	}

	var c4MsgID string
	waitForCondition(t, 5*time.Second, "locate C4 msgId from timeline receipt event", func() bool {
		tl, err := env.st.GetTaskTimeline(ctx, parentID, 0, false)
		if err != nil {
			return false
		}
		count := 0
		for _, ev := range tl.Events {
			if ev.Kind == protocol.EventTaskChildReceipt {
				count++
				if crMap, ok := ev.Payload["childResult"].(map[string]any); ok {
					if crMap["childTaskId"] == batch2IDs[0] {
						c4MsgID, _ = ev.Payload["msgId"].(string)
					}
				}
			}
		}
		return count == 6 && c4MsgID != ""
	})

	// Read ONLY C4 by msg_id during Turn #2.
	pReadCode, pReadRaw := env.doRunnerDelegate(t, "bus-read", map[string]any{
		"callerTaskId":    parentID,
		"callerAttemptId": dfP2.AttemptID,
		"msg_id":          c4MsgID,
	})
	if pReadCode != http.StatusOK || !strings.Contains(string(pReadRaw), batch2Secrets[0]) {
		t.Fatalf("partial bus_read(msg_id=%s) failed (%d): %s", c4MsgID, pReadCode, string(pReadRaw))
	}

	// Natural end of Turn #2 (also exercises hookless idle fallback for C5 & C6!).
	env.finishAttempt(t, dfP2, protocol.AttemptSucceeded)
	dfP3Merged := env.waitDispatchForTask(t, parentID, 5*time.Second)
	if dfP3Merged.TriggerKind != protocol.TriggerChildResult {
		t.Fatalf("expected merged wakeup triggerKind=child_result, got %q", dfP3Merged.TriggerKind)
	}
	wakeIdx := strings.Index(dfP3Merged.Prompt, "[Bus Wakeup")
	if wakeIdx < 0 {
		t.Fatalf("expected [Bus Wakeup ...] block in merged prompt, got:\n%s", dfP3Merged.Prompt)
	}
	wakeBlock := dfP3Merged.Prompt[wakeIdx:]
	if strings.Contains(wakeBlock, batch2IDs[0]) {
		t.Fatalf("already-read C4 (%s) MUST NOT appear in merged wakeup block:\n%s", batch2IDs[0], wakeBlock)
	}
	if !strings.Contains(wakeBlock, batch2IDs[1]) || !strings.Contains(wakeBlock, batch2IDs[2]) {
		t.Fatalf("expected remaining unread C5 (%s) and C6 (%s) merged into single wakeup block, got:\n%s",
			batch2IDs[1], batch2IDs[2], wakeBlock)
	}
	// Neither the wakeup block NOR any <session_recovery_opening> Bus peek may leak any summary/body prefix!
	if strings.Contains(dfP3Merged.Prompt, "PARTIAL_") || strings.Contains(dfP3Merged.Prompt, "结论摘要") {
		t.Fatalf("wakeup prompt (including recovery working view) MUST NOT auto-inject receipt summary, got:\n%s", dfP3Merged.Prompt)
	}
	env.finishAttempt(t, dfP3Merged, protocol.AttemptSucceeded)
	waitAttemptTerminalLocal(t, env.st, dfP3Merged.AttemptID)
	assertNoDispatchForTask(t, env, parentID, 350*time.Millisecond)

	// 4. Concurrent bus_read vs turn-end running->idle race: no lost receipt, no double delivery!
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+parentID+"/followup", protocol.FollowupTaskRequest{
		Message: "Start Turn 4 for read-vs-idle race",
		Mode:    protocol.FollowupModeQueue,
	}, nil)
	if code != http.StatusOK && code != http.StatusCreated {
		t.Fatalf("followup turn 4 = %d: %s", code, string(raw))
	}
	dfP4 := env.waitDispatchForTask(t, parentID, 5*time.Second)
	sendRunnerJSON(t, ctx, env.runnerConn, protocol.AttemptOutboxBatchFrame{
		Type:       protocol.RunnerMsgOutboxBatch,
		AttemptID:  dfP4.AttemptID,
		LeaseToken: dfP4.LeaseToken,
		Items: []protocol.OutboxItem{
			{OutboxSeq: 1, EventID: "ep4_run", FrameType: protocol.OutboxFrameState, Payload: map[string]any{"state": string(protocol.AttemptRunning)}},
		},
	})

	raceChildIDs := make([]string, 2)
	for i := 0; i < 2; i++ {
		cCode, cRaw := env.doAPI(t, http.MethodPost, "/api/tasks/"+parentID+"/children", protocol.CreateChildTaskRequest{
			Title:        fmt.Sprintf("Race Worker %d", i+1),
			Goal:         "Race work",
			SettlePolicy: "immediate",
		}, nil)
		if cCode != http.StatusCreated {
			t.Fatal(string(cRaw))
		}
		var cr protocol.CreateTaskResponse
		_ = json.Unmarshal(cRaw, &cr)
		raceChildIDs[i] = cr.Task.TaskID
		dfC := env.waitDispatchForTask(t, cr.Task.TaskID, 5*time.Second)
		finishChildWithSummary(t, env, dfC, fmt.Sprintf("RACE_BODY_%d", i+1), protocol.AttemptSucceeded)
	}
	waitForCondition(t, 5*time.Second, "2 race receipts deposited", func() bool {
		pCode, pRaw := env.doAPI(t, http.MethodGet, "/api/v1/bus/messages/peek?mailboxId=task:"+parentID+"&afterSeq=0&limit=20", nil, nil)
		if pCode != http.StatusOK {
			return false
		}
		var peek protocol.BusMessagePeekResponse
		_ = json.Unmarshal(pRaw, &peek)
		return peek.RemainingUnread >= 2
	})

	// Fire bus_read(limit=1) concurrently with turn-end finishAttempt!
	var raceWG sync.WaitGroup
	var readByToolIDs []string
	raceWG.Add(2)
	go func() {
		defer raceWG.Done()
		rc, rr := env.doRunnerDelegate(t, "bus-read", map[string]any{
			"callerTaskId":    parentID,
			"callerAttemptId": dfP4.AttemptID,
			"limit":           1,
		})
		if rc == http.StatusOK {
			var parsed struct {
				Messages []struct {
					MsgID         string `json:"msg_id"`
					FromMailboxID string `json:"from_mailbox_id"`
				} `json:"messages"`
			}
			if json.Unmarshal(rr, &parsed) == nil {
				for _, m := range parsed.Messages {
					readByToolIDs = append(readByToolIDs, strings.TrimPrefix(m.FromMailboxID, "task:"))
				}
			}
		}
	}()
	go func() {
		defer raceWG.Done()
		env.finishAttempt(t, dfP4, protocol.AttemptSucceeded)
	}()
	raceWG.Wait()

	// Wait for any wakeup dispatch on parent (if remaining unread > 0).
	var wokenChildIDs []string
	select {
	case dfWake := <-env.dispatches:
		if dfWake.TaskID == parentID {
			wIdx := strings.Index(dfWake.Prompt, "[Bus Wakeup")
			wBlock := dfWake.Prompt
			if wIdx >= 0 {
				wBlock = dfWake.Prompt[wIdx:]
			}
			for _, cid := range raceChildIDs {
				if strings.Contains(wBlock, cid) {
					wokenChildIDs = append(wokenChildIDs, cid)
				}
			}
			env.finishAttempt(t, dfWake, protocol.AttemptSucceeded)
			waitAttemptTerminalLocal(t, env.st, dfWake.AttemptID)
		}
	case <-time.After(1200 * time.Millisecond):
	}

	seenRace := map[string]int{}
	for _, cid := range readByToolIDs {
		seenRace[cid]++
	}
	for _, cid := range wokenChildIDs {
		seenRace[cid]++
	}
	for _, cid := range raceChildIDs {
		if seenRace[cid] != 1 {
			t.Fatalf("race child %s expected exact delivery count 1 across (bus_read XOR wakeup), got %d (tool=%v wake=%v)",
				cid, seenRace[cid], readByToolIDs, wokenChildIDs)
		}
	}

	// 5. Crash/Restart replay idempotency: reset a delivered child_parent_notifications row back to 'pending'
	//    after its message is already in busd -> ProcessPendingChildNotifications MUST deduplicate cleanly with 0 wakeups!
	var replayAttemptID string
	_ = env.st.ReadDB().QueryRowContext(ctx, `SELECT child_attempt_id FROM child_parent_notifications WHERE parent_task_id = ? LIMIT 1`, parentID).Scan(&replayAttemptID)
	if replayAttemptID == "" {
		t.Fatal("expected committed child_parent_notifications row")
	}
	_, err = env.st.WriteDB().ExecContext(ctx, `UPDATE child_parent_notifications SET status = 'pending', next_retry_at = 0 WHERE child_attempt_id = ?`, replayAttemptID)
	if err != nil {
		t.Fatal(err)
	}
	env.srv.ProcessPendingChildNotifications(ctx)
	assertNoDispatchForTask(t, env, parentID, 400*time.Millisecond)

	// 6. User-stopped parent (`tasks.state = 'cancelled'`): both pre-stop unread receipts and post-stop receipts
	//    stay inspectable in mailbox + timeline WITHOUT auto-resuming the stopped parent!
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+parentID+"/followup", protocol.FollowupTaskRequest{
		Message: "Start Turn before user stop",
		Mode:    protocol.FollowupModeQueue,
	}, nil)
	if code != http.StatusOK && code != http.StatusCreated {
		t.Fatal(string(raw))
	}
	dfPStop := env.waitDispatchForTask(t, parentID, 5*time.Second)

	cPreCode, cPreRaw := env.doAPI(t, http.MethodPost, "/api/tasks/"+parentID+"/children", protocol.CreateChildTaskRequest{
		Title:        "Child Before Stop",
		Goal:         "Finish before user stops parent",
		SettlePolicy: "immediate",
	}, nil)
	if cPreCode != http.StatusCreated {
		t.Fatal(string(cPreRaw))
	}
	var crPreStop protocol.CreateTaskResponse
	_ = json.Unmarshal(cPreRaw, &crPreStop)
	dfCPreStop := env.waitDispatchForTask(t, crPreStop.Task.TaskID, 5*time.Second)

	cPostCode, cPostRaw := env.doAPI(t, http.MethodPost, "/api/tasks/"+parentID+"/children", protocol.CreateChildTaskRequest{
		Title:        "Child After Stop",
		Goal:         "Finish after user stops parent",
		SettlePolicy: "immediate",
	}, nil)
	if cPostCode != http.StatusCreated {
		t.Fatal(string(cPostRaw))
	}
	var crPostStop protocol.CreateTaskResponse
	_ = json.Unmarshal(cPostRaw, &crPostStop)
	dfCPostStop := env.waitDispatchForTask(t, crPostStop.Task.TaskID, 5*time.Second)

	// Pre-stop child finishes while parent is running -> receipt deposited.
	finishChildWithSummary(t, env, dfCPreStop, "PRE_STOP_RECEIPT_707", protocol.AttemptSucceeded)
	waitForCondition(t, 5*time.Second, "pre-stop receipt deposited", func() bool {
		var st string
		_ = env.st.ReadDB().QueryRowContext(ctx, `SELECT status FROM child_parent_notifications WHERE child_attempt_id = ?`, dfCPreStop.AttemptID).Scan(&st)
		return st == "delivered"
	})

	// User actively clicks Stop on Parent!
	stopCode, stopRaw := env.doAPI(t, http.MethodPost, "/api/tasks/"+parentID+"/cancel", protocol.CancelTaskRequest{Reason: "user clicked stop"}, nil)
	if stopCode != http.StatusOK {
		t.Fatalf("cancel parent = %d: %s", stopCode, string(stopRaw))
	}
	env.finishAttempt(t, dfPStop, protocol.AttemptCancelled)
	waitAttemptTerminalLocal(t, env.st, dfPStop.AttemptID)

	// Post-stop child finishes while parent is cancelled -> receipt STILL deposited with no_wake=true!
	finishChildWithSummary(t, env, dfCPostStop, "POST_STOP_RECEIPT_808", protocol.AttemptSucceeded)
	waitForCondition(t, 5*time.Second, "post-stop receipt settled into mailbox", func() bool {
		var st string
		_ = env.st.ReadDB().QueryRowContext(ctx, `SELECT status FROM child_parent_notifications WHERE child_attempt_id = ?`, dfCPostStop.AttemptID).Scan(&st)
		return st == "skipped"
	})

	// Parent MUST NOT auto-resume!
	assertNoDispatchForTask(t, env, parentID, 500*time.Millisecond)
	pStopped, _ := env.st.GetTask(ctx, parentID)
	if pStopped.State != protocol.TaskStateCancelled {
		t.Fatalf("expected stopped parent to stay cancelled, got %s", pStopped.State)
	}

	// Both pre-stop and post-stop receipts MUST remain inspectable via read-only mailbox peek!
	peekCode, peekRaw := env.doAPI(t, http.MethodGet, "/api/v1/bus/messages/peek?mailboxId=task:"+parentID+"&afterSeq=0&limit=20", nil, nil)
	if peekCode != http.StatusOK {
		t.Fatalf("peek stopped parent mailbox = %d: %s", peekCode, string(peekRaw))
	}
	if !strings.Contains(string(peekRaw), "PRE_STOP_RECEIPT_707") || !strings.Contains(string(peekRaw), "POST_STOP_RECEIPT_808") {
		t.Fatalf("expected both pre-stop and post-stop receipts retained in mailbox, got: %s", string(peekRaw))
	}
}

// TestWave3C_CrossDeviceReadSync_MonotonicClamp_WSBroadcast_AndThreeWatermarksIsolation proves §4.4 `3C 已读` backend invariants:
//   - Cross-client POST /api/tasks/seen persists monotonic seenReadyVersion clamped to readyVersion and broadcasts task.seen_updated over /ws/client
//   - Late offline N-1 report never regresses Hub's N; N+1 arrival is NOT cleared by stale N confirmation
//   - Strict isolation across the 3 read watermarks: human task seenReadyVersion vs Hebi8 participated inbox ACK vs Agent bus_read
func TestWave3C_CrossDeviceReadSync_MonotonicClamp_WSBroadcast_AndThreeWatermarksIsolation(t *testing.T) {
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

func TestWave3C_Round1Regressions_StoppedParentBarrierRetention_AndImmutableBatchKey(t *testing.T) {
	env := setupBusHubEnv(t)
	ctx := context.Background()

	code, raw := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title: "Stopped Barrier Parent",
		Goal:  "Coordinate barrier children A and B",
	}, nil)
	if code != http.StatusCreated {
		t.Fatal(string(raw))
	}
	var pResp protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &pResp)
	parentID := pResp.Task.TaskID
	dfP := env.waitDispatchForTask(t, parentID, 5*time.Second)

	mkBarrierChild := func(title, group string) (string, protocol.AttemptDispatchFrame) {
		cCode, cRaw := env.doAPI(t, http.MethodPost, "/api/tasks/"+parentID+"/children", protocol.CreateChildTaskRequest{
			Title:        title,
			Goal:         "Run " + title,
			SettlePolicy: "barrier",
			BarrierGroup: group,
		}, nil)
		if cCode != http.StatusCreated {
			t.Fatalf("create barrier child %s = %d: %s", title, cCode, string(cRaw))
		}
		var cr protocol.CreateTaskResponse
		_ = json.Unmarshal(cRaw, &cr)
		return cr.Task.TaskID, env.waitDispatchForTask(t, cr.Task.TaskID, 5*time.Second)
	}

	_, dfA := mkBarrierChild("Barrier A", "grp_stop")
	_, dfB := mkBarrierChild("Barrier B", "grp_stop")

	finishChildWithSummary(t, env, dfA, "BARRIER_A_SURVIVES_PARENT_STOP", protocol.AttemptSucceeded)
	time.Sleep(150 * time.Millisecond)
	var stABeforeStop string
	_ = env.st.ReadDB().QueryRowContext(ctx, `SELECT status FROM child_parent_notifications WHERE child_attempt_id = ?`, dfA.AttemptID).Scan(&stABeforeStop)
	if stABeforeStop != "pending" {
		t.Fatalf("expected Barrier A to be pending behind running B, got %q", stABeforeStop)
	}

	stopCode, stopRaw := env.doAPI(t, http.MethodPost, "/api/tasks/"+parentID+"/cancel", protocol.CancelTaskRequest{Reason: "user stop while barrier in flight"}, nil)
	if stopCode != http.StatusOK {
		t.Fatalf("cancel parent = %d: %s", stopCode, string(stopRaw))
	}
	env.finishAttempt(t, dfP, protocol.AttemptCancelled)
	waitAttemptTerminalLocal(t, env.st, dfP.AttemptID)

	var stAAfterStop string
	_ = env.st.ReadDB().QueryRowContext(ctx, `SELECT status FROM child_parent_notifications WHERE child_attempt_id = ?`, dfA.AttemptID).Scan(&stAAfterStop)
	if stAAfterStop != "pending" {
		t.Fatalf("parent cancellation MUST NOT skip already-finished child A's pending receipt: got %q", stAAfterStop)
	}

	finishChildWithSummary(t, env, dfB, "BARRIER_B_FINISHES_AFTER_STOP", protocol.AttemptSucceeded)
	waitForCondition(t, 5*time.Second, "barrier [A, B] deposited into stopped parent mailbox", func() bool {
		pCode, pRaw := env.doAPI(t, http.MethodGet, "/api/v1/bus/messages/peek?mailboxId=task:"+parentID+"&afterSeq=0&limit=20", nil, nil)
		if pCode != http.StatusOK {
			return false
		}
		s := string(pRaw)
		return strings.Contains(s, "BARRIER_A_SURVIVES_PARENT_STOP") && strings.Contains(s, "BARRIER_B_FINISHES_AFTER_STOP")
	})
	assertNoDispatchForTask(t, env, parentID, 400*time.Millisecond)

	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+parentID+"/followup", protocol.FollowupTaskRequest{
		Message: "Resume parent for batch key test",
		Mode:    protocol.FollowupModeQueue,
	}, nil)
	if code != http.StatusOK && code != http.StatusCreated {
		t.Fatal(string(raw))
	}
	dfP2 := env.waitDispatchForTask(t, parentID, 5*time.Second)
	_, dfX := mkBarrierChild("ShortCircuit X", "grp_lock")
	_, dfY := mkBarrierChild("LateSibling Y", "grp_lock")

	env.finishAttempt(t, dfX, protocol.AttemptFailed)
	waitAttemptTerminalLocal(t, env.st, dfX.AttemptID)
	if _, err := env.st.WriteDB().ExecContext(ctx, `
		UPDATE child_parent_notifications SET status = 'pending', next_retry_at = 0, receipt_batch_key = ?
		WHERE child_attempt_id = ?
	`, "child_receipt:"+dfX.AttemptID, dfX.AttemptID); err != nil {
		t.Fatal(err)
	}
	finishChildWithSummary(t, env, dfY, "LATE_SIBLING_Y_RESULT", protocol.AttemptSucceeded)

	eval, err := env.st.EvaluateChildBarrierGroup(ctx, parentID, "grp_lock")
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range eval.ReadyNotifications {
		if n.ChildAttemptID == dfX.AttemptID {
			t.Fatalf("EvaluateChildBarrierGroup MUST NOT regroup already-locked attempt %s with late sibling Y", dfX.AttemptID)
		}
	}
	env.srv.ProcessPendingChildNotifications(ctx)
	env.finishAttempt(t, dfP2, protocol.AttemptSucceeded)

	// Verify RollbackDispatchedAttemptLease reverts proven-unsent dispatch binding so subsequent expiry settles as confirmed_unstarted,
	// and verify Outbox AttemptExpired frame routes through expireAttemptWithDispositionInTx.
	rbRes, err := env.st.CreateTask(ctx, storeCreateTaskForRollbackTest())
	if err != nil {
		t.Fatal(err)
	}
	bound, _, err := env.st.TryBindAttemptDispatchedWithLease(ctx, rbRes.Attempt.AttemptID, "runner_unsent_1", nil, 0, 10000, 45000)
	if err != nil || !bound {
		t.Fatalf("expected TryBindAttemptDispatchedWithLease bound=true, err=%v", err)
	}
	rolledBack, err := env.st.RollbackDispatchedAttemptLease(ctx, rbRes.Attempt.AttemptID, "runner_unsent_1", 10000)
	if err != nil || !rolledBack {
		t.Fatalf("expected RollbackDispatchedAttemptLease rolledBack=true, err=%v", err)
	}
	if err := env.st.UpdateAttemptLeaseExpiry(ctx, rbRes.Attempt.AttemptID, 5000); err != nil {
		t.Fatal(err)
	}
	expIDs, _, err := env.st.ScanExpiredAttempts(ctx, 9000)
	if err != nil || len(expIDs) == 0 {
		t.Fatalf("expected expired attempt after rollback, got %v err=%v", expIDs, err)
	}
	rbAtt, err := env.st.GetAttemptRecord(ctx, rbRes.Attempt.AttemptID)
	if err != nil || rbAtt.ExecutionDisposition != protocol.ExecutionConfirmedUnstarted {
		t.Fatalf("expected ExecutionConfirmedUnstarted after proven-unsent rollback, got %+v err=%v", rbAtt, err)
	}
}

func storeCreateTaskForRollbackTest() store.CreateTaskParams {
	return store.CreateTaskParams{
		ProjectID:     "demo-app",
		Title:         "Proven Unsent Rollback Task",
		Goal:          "Verify dispatch rollback disposition",
		MachineID:     "hub-node",
		Adapter:       protocol.AdapterCodex,
		CreateAttempt: true,
		LeaseTTLMs:    45000,
	}
}

func TestWave3C_Round2Regressions_HopIncrement_FullReply_ReadOnlyLateDelivery_AndMixedPromptStrip(t *testing.T) {
	env := setupBusHubEnv(t)
	ctx := context.Background()

	// 1. Create Parent + Child where Child finishes with a >4,500-rune reply AND Child is at auto_hop_count=4:
	//    - Full >4,500-rune reply MUST survive untruncated in both bus_read and task.child_receipt timeline event!
	//    - Single child receipt MUST increment auto_hop_count (4 -> 5), tripping the 5-hop circuit breaker instead of waking parent infinitely at hop 4!
	code, raw := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title: "R2 Hop & Full Reply Parent",
		Goal:  "Verify 5-hop breaker & >4000 rune child reply",
	}, nil)
	if code != http.StatusCreated {
		t.Fatal(string(raw))
	}
	var pResp protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &pResp)
	parentID := pResp.Task.TaskID
	dfP1 := env.waitDispatchForTask(t, parentID, 5*time.Second)
	env.finishAttempt(t, dfP1, protocol.AttemptSucceeded)
	waitAttemptTerminalLocal(t, env.st, dfP1.AttemptID)

	cCode, cRaw := env.doAPI(t, http.MethodPost, "/api/tasks/"+parentID+"/children", protocol.CreateChildTaskRequest{
		Title:        "Hop4 Long Reply Child",
		Goal:         "Produce >4500-rune reply at hop 4",
		SettlePolicy: "immediate",
	}, nil)
	if cCode != http.StatusCreated {
		t.Fatal(string(cRaw))
	}
	var cResp protocol.CreateTaskResponse
	_ = json.Unmarshal(cRaw, &cResp)
	childID := cResp.Task.TaskID
	dfC1 := env.waitDispatchForTask(t, childID, 5*time.Second)

	// Set child's authoritative auto_hop_count = 4 before finishing!
	if err := env.st.RaiseTaskAutoHopCount(ctx, childID, 4, "trc_hop4_test"); err != nil {
		t.Fatal(err)
	}

	longSuffix := "TAIL_MARKER_BEYOND_4000_RUNES_98765"
	longReply := strings.Repeat("长回复正文验证段落-", 460) + longSuffix // > 4,600 runes
	finishChildWithSummary(t, env, dfC1, longReply, protocol.AttemptSucceeded)

	// Wait for receipt event to commit: since child was at hop 4, receipt enters mailbox at hop 5 -> trips 5-hop circuit breaker (0 parent dispatch!).
	var hop5MsgID string
	waitForCondition(t, 5*time.Second, "long child receipt committed and 5-hop circuit breaker tripped", func() bool {
		tl, err := env.st.GetTaskTimeline(ctx, parentID, 0, false)
		if err != nil {
			return false
		}
		for _, ev := range tl.Events {
			if ev.Kind == protocol.EventTaskChildReceipt {
				body, _ := ev.Payload["body"].(string)
				hop5MsgID, _ = ev.Payload["msgId"].(string)
				return hop5MsgID != "" && strings.Contains(body, longSuffix)
			}
		}
		return false
	})
	assertNoDispatchForTask(t, env, parentID, 450*time.Millisecond)

	// Peek parent's mailbox to confirm the full >4,500-rune reply is preserved untruncated in busd!
	pCode, pRaw := env.doAPI(t, http.MethodGet, "/api/v1/bus/messages/peek?mailboxId=task:"+parentID+"&afterSeq=0&limit=10", nil, nil)
	if pCode != http.StatusOK || !strings.Contains(string(pRaw), longSuffix) {
		t.Fatalf("expected untruncated >4000-rune body in mailbox peek (%d): %s", pCode, string(pRaw))
	}

	// 2. Late-arrival delivery MUST reject CreateAnnotation as read-only (409 Conflict)!
	if _, err := env.st.WriteDB().ExecContext(ctx, `
		INSERT INTO deliveries (
			delivery_id, project_id, task_id, attempt_id, source_machine_id, repo_identity,
			base_sha, head_sha, git_ref, kind, summary, manifest_json, late_arrival, created_at
		) VALUES (?, 'demo-app', ?, ?, 'hub-node', 'github.com/example-org/demo-app',
			'aaaa', 'bbbb', 'refs/orbit/deliveries/dlv_late_readonly_1', ?, 'late checkpoint', '{}', 1, ?)
	`, "dlv_late_readonly_1", parentID, dfP1.AttemptID, string(protocol.DeliveryCodeDiff), time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	annCode, annRaw := env.doAPI(t, http.MethodPost, "/api/deliveries/dlv_late_readonly_1/annotations", protocol.CreateAnnotationRequest{
		Source: protocol.AnnotationSourceDiffDrawer,
		Anchor: protocol.AnnotationAnchor{Path: "app.go", Side: "new", StartLine: 1, EndLine: 1},
		Body:   "must be rejected on late delivery",
	}, nil)
	if annCode != http.StatusConflict {
		t.Fatalf("expected 409 Conflict when creating annotation on late_arrival delivery, got %d: %s", annCode, string(annRaw))
	}

	// 3. Real end-to-end mixed Bus wakeup: while parent is running in Turn #2, read hop5MsgID (verifying auto_hop_count=5),
	//    then finish 12 immediate child tasks (>2,400 runes of receipt references) PLUS 1 peer direct message!
	//    When Turn #2 ends, WakeClaimLoop delivers a single mixed TriggerFollowup wakeup, and AttemptView.PromptText
	//    MUST strip the 12 receipt reference lines BEFORE the 2,000-rune display truncation so the peer message survives!
	fCode, fRaw := env.doAPI(t, http.MethodPost, "/api/tasks/"+parentID+"/followup", protocol.FollowupTaskRequest{
		Message: "Start Turn 2 to accumulate 12 child receipts + 1 peer direct message",
		Mode:    protocol.FollowupModeQueue,
	}, nil)
	if fCode != http.StatusOK && fCode != http.StatusCreated {
		t.Fatalf("followup turn 2 = %d: %s", fCode, string(fRaw))
	}
	dfP2 := env.waitDispatchForTask(t, parentID, 5*time.Second)
	sendRunnerJSON(t, ctx, env.runnerConn, protocol.AttemptOutboxBatchFrame{
		Type:       protocol.RunnerMsgOutboxBatch,
		AttemptID:  dfP2.AttemptID,
		LeaseToken: dfP2.LeaseToken,
		Items: []protocol.OutboxItem{
			{OutboxSeq: 1, EventID: "ep2_mixed_run", FrameType: protocol.OutboxFrameState, Payload: map[string]any{"state": string(protocol.AttemptRunning)}},
		},
	})

	// Read and verify the hop-5 receipt via bus_read (also clearing it from unread).
	bReadCode, bReadRaw := env.doRunnerDelegate(t, "bus-read", map[string]any{
		"callerTaskId":    parentID,
		"callerAttemptId": dfP2.AttemptID,
		"msg_id":          hop5MsgID,
	})
	if bReadCode != http.StatusOK || !strings.Contains(string(bReadRaw), longSuffix) || !strings.Contains(string(bReadRaw), `"auto_hop_count":5`) {
		t.Fatalf("expected untruncated >4000-rune body and auto_hop_count=5 in bus-read (%d): %s", bReadCode, string(bReadRaw))
	}

	// Reset parent's auto_hop_count back to 0 as a human followup does, then spawn & finish 12 children while parent is busy.
	var lastChildID string
	var dfLastChild protocol.AttemptDispatchFrame
	for i := 1; i <= 12; i++ {
		cc, cr := env.doAPI(t, http.MethodPost, "/api/tasks/"+parentID+"/children", protocol.CreateChildTaskRequest{
			Title:        fmt.Sprintf("Very Long Subsession Worker Title Number %02d", i),
			Role:         "verification-specialist-with-long-role-descriptor",
			Goal:         fmt.Sprintf("Worker %02d", i),
			SettlePolicy: "immediate",
		}, nil)
		if cc != http.StatusCreated {
			t.Fatal(string(cr))
		}
		var childCreated protocol.CreateTaskResponse
		_ = json.Unmarshal(cr, &childCreated)
		dfChild := env.waitDispatchForTask(t, childCreated.Task.TaskID, 5*time.Second)
		if i == 12 {
			lastChildID = childCreated.Task.TaskID
			dfLastChild = dfChild
			sendRunnerJSON(t, ctx, env.runnerConn, protocol.AttemptOutboxBatchFrame{
				Type:       protocol.RunnerMsgOutboxBatch,
				AttemptID:  dfLastChild.AttemptID,
				LeaseToken: dfLastChild.LeaseToken,
				Items: []protocol.OutboxItem{
					{OutboxSeq: 1, EventID: "ec12_run", FrameType: protocol.OutboxFrameState, Payload: map[string]any{"state": string(protocol.AttemptRunning)}},
				},
			})
		} else {
			finishChildWithSummary(t, env, dfChild, fmt.Sprintf("MIXED_WORKER_BODY_%02d", i), protocol.AttemptSucceeded)
		}
	}

	// Finish child #12 AND send a direct bus-say message AFTER the 12 child receipts!
	// Wait for children 1..11 receipts to deposit first, then finish child #12, then send human/peer direct message via /api/v1/bus/say!
	finishChildWithSummary(t, env, dfLastChild, "MIXED_WORKER_BODY_12", protocol.AttemptSucceeded)
	waitForCondition(t, 5*time.Second, "12 child receipts unread in parent mailbox", func() bool {
		pc, pr := env.doAPI(t, http.MethodGet, "/api/v1/bus/messages/peek?mailboxId=task:"+parentID+"&afterSeq=0&limit=30", nil, nil)
		if pc != http.StatusOK {
			return false
		}
		var pk protocol.BusMessagePeekResponse
		_ = json.Unmarshal(pr, &pk)
		return pk.RemainingUnread == 12
	})
	_ = lastChildID

	sayCode, sayRaw := env.doAPI(t, http.MethodPost, "/api/v1/bus/say", map[string]any{
		"to":   "task:" + parentID,
		"from": "user",
		"body": "CRITICAL_PEER_NOTE_SURVIVES_DISPLAY_TRUNCATION: Please check migration rollback.",
	}, nil)
	if sayCode != http.StatusOK {
		t.Fatalf("POST /api/v1/bus/say = %d: %s", sayCode, string(sayRaw))
	}

	// Finish Turn #2 -> WakeClaimLoop merges all 12 child receipts + 1 direct message into ONE mixed wakeup!
	env.finishAttempt(t, dfP2, protocol.AttemptSucceeded)
	dfMixed := env.waitDispatchForTask(t, parentID, 5*time.Second)
	if dfMixed.TriggerKind != protocol.TriggerFollowup {
		t.Fatalf("expected mixed wakeup triggerKind=followup, got %q", dfMixed.TriggerKind)
	}
	if len(dfMixed.Prompt) < 2200 {
		t.Fatalf("expected raw mixed wakeup prompt > 2,000 runes to exercise display truncation, got %d runes", len(dfMixed.Prompt))
	}

	tlMixed, err := env.st.GetTaskTimeline(ctx, parentID, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	lastAtt := tlMixed.Attempts[len(tlMixed.Attempts)-1]
	if !strings.Contains(lastAtt.PromptText, "CRITICAL_PEER_NOTE_SURVIVES_DISPLAY_TRUNCATION") {
		t.Fatalf("expected peer direct message to survive 2,000-rune display truncation after stripping 12 receipt lines, got:\n%s", lastAtt.PromptText)
	}
	if strings.Contains(lastAtt.PromptText, "[子会话回执]") {
		t.Fatalf("expected receipt reference lines stripped from mixed followup display promptText, got:\n%s", lastAtt.PromptText)
	}
	env.finishAttempt(t, dfMixed, protocol.AttemptSucceeded)
}

// A human Stop can race with a buffered success or a gap between the Store
// commit and the busd update. Only work completed after resume may wake again.
func TestWave3CReceiptStopAndResume(t *testing.T) {
	for _, path := range []string{"buffered success", "interrupted mailbox sync", "steer recovery"} {
		t.Run(path, func(t *testing.T) {
			env := setupBusHubEnv(t)
			ctx := t.Context()
			create := func(path string, body any) protocol.AttemptDispatchFrame {
				t.Helper()
				code, raw := env.doAPI(t, http.MethodPost, path, body, nil)
				var result protocol.CreateTaskResponse
				if code != http.StatusCreated || json.Unmarshal(raw, &result) != nil {
					t.Fatalf("create task: %d %s", code, raw)
				}
				return env.waitDispatchForTask(t, result.Task.TaskID, 5*time.Second)
			}
			parent := create("/api/projects/demo-app/tasks", protocol.CreateTaskRequest{Goal: "Coordinate"})
			base := "/api/tasks/" + parent.TaskID
			child := func(goal string) protocol.AttemptDispatchFrame {
				t.Helper()
				return create(base+"/children", protocol.CreateChildTaskRequest{Goal: goal, SettlePolicy: "immediate"})
			}
			old := child("Before stop")
			waitReceipt := func(attemptID string, silent bool) {
				t.Helper()
				waitForCondition(t, 5*time.Second, fmt.Sprintf("unread receipt %s no_wake=%t", attemptID, silent), func() bool {
					page, err := env.srv.BusBridge().PeekUnreadMessages(ctx, "task:"+parent.TaskID, 10)
					if err != nil {
						return false
					}
					for _, msg := range page.Messages {
						if msg.IdempotencyKey == "child_receipt:"+attemptID {
							var meta struct {
								NoWake bool `json:"no_wake"`
							}
							return json.Unmarshal(msg.Meta, &meta) == nil && meta.NoWake == silent
						}
					}
					return false
				})
			}
			finishChildWithSummary(t, env, old, "Earlier result", protocol.AttemptSucceeded)
			waitReceipt(old.AttemptID, false)
			var code int
			var raw []byte
			if path == "steer recovery" {
				code, raw = env.doAPI(t, http.MethodPost, "/api/v1/bus/subscribe", map[string]any{
					"action": "subscribe", "mailbox_id": parent.TaskID, "topic_id": "webhook:steer", "wake_mode": "never",
				}, nil)
				if code != http.StatusOK {
					t.Fatalf("subscribe: %d %s", code, raw)
				}
				code, raw = env.doAPI(t, http.MethodPost, base+"/followup", protocol.FollowupTaskRequest{Message: "Steer now", Mode: protocol.FollowupModeSteer}, nil)
				if code != http.StatusAccepted {
					t.Fatalf("steer: %d %s", code, raw)
				}
			} else {
				code, raw = env.doAPI(t, http.MethodPost, base+"/cancel", protocol.CancelTaskRequest{Reason: "Stop"}, nil)
				if code != http.StatusOK {
					t.Fatalf("stop: %d %s", code, raw)
				}
			}
			if path == "buffered success" {
				env.finishAttempt(t, parent, protocol.AttemptSucceeded)
				waitReceipt(old.AttemptID, true)
				assertNoDispatchForTask(t, env, parent.TaskID, 350*time.Millisecond)
			} else {
				// Cancellation commits before the sidecar learns the new presence.
				_, err := env.st.IngestOutboxBatch(ctx, "hub-node", "run_bus_1", protocol.AttemptOutboxBatchFrame{
					AttemptID: parent.AttemptID, LeaseToken: parent.LeaseToken,
					Items: []protocol.OutboxItem{
						{OutboxSeq: 1, EventID: "evt-running", FrameType: protocol.OutboxFrameState, Payload: map[string]any{"state": "running"}},
						{OutboxSeq: 2, EventID: "evt-stopped", FrameType: protocol.OutboxFrameState, Payload: map[string]any{"state": "cancelled"}},
					},
				})
				if err != nil {
					t.Fatal(err)
				}
			}

			if path == "steer recovery" {
				// On restart, mailbox sync precedes recovery of the queued turn.
				if err := env.srv.BusBridge().SyncTaskFromStoreErr(ctx, parent.TaskID); err != nil {
					t.Fatal(err)
				}
				steered := env.waitDispatchForTask(t, parent.TaskID, 5*time.Second)
				if !strings.Contains(steered.Prompt, "Steer now") {
					t.Fatal("steered input did not run first")
				}
				code, raw = env.doAPI(t, http.MethodPost, "/api/v1/bus/subscribe", map[string]any{
					"action": "list", "mailbox_id": parent.TaskID,
				}, nil)
				if code != http.StatusOK || !strings.Contains(string(raw), "webhook:steer") {
					t.Fatalf("steer dropped the active subscription: %d %s", code, raw)
				}
				waitReceipt(old.AttemptID, false)
				env.finishAttempt(t, steered, protocol.AttemptSucceeded)
				wake := env.waitDispatchForTask(t, parent.TaskID, 5*time.Second)
				if wake.TriggerKind != protocol.TriggerChildResult || !strings.Contains(wake.Prompt, old.AttemptID) {
					t.Fatal("steer lost the unconsumed receipt")
				}
				return
			}

			code, raw = env.doAPI(t, http.MethodPost, base+"/followup", protocol.FollowupTaskRequest{Message: "Resume", Mode: protocol.FollowupModeQueue}, nil)
			if code != http.StatusOK && code != http.StatusCreated {
				t.Fatalf("resume: %d %s", code, raw)
			}
			resumed := env.waitDispatchForTask(t, parent.TaskID, 5*time.Second)
			waitReceipt(old.AttemptID, true)
			fresh := child("After resume")
			finishChildWithSummary(t, env, fresh, "Fresh result", protocol.AttemptSucceeded)
			waitReceipt(fresh.AttemptID, false)
			env.finishAttempt(t, resumed, protocol.AttemptSucceeded)
			wake := env.waitDispatchForTask(t, parent.TaskID, 5*time.Second)
			_, refs, ok := strings.Cut(wake.Prompt, "[Bus Wakeup")
			if !ok || wake.TriggerKind != protocol.TriggerChildResult || !strings.Contains(refs, fresh.AttemptID) || strings.Contains(refs, old.AttemptID) {
				t.Fatalf("expected only the new child reference, got %s", wake.Prompt)
			}
			waitReceipt(old.AttemptID, true)
		})
	}
}
