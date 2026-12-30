package hub_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

func TestHopTTLCircuitBreakerAndClaimCheckTruncation(t *testing.T) {
	t.Parallel()
	env := setupMultiProjectBus(t)
	ctx := context.Background()

	// Create Sender Task A (running) and Receiver Task B (idle)
	code, raw := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title: "Agent Alpha",
		Goal:  "Coordinate ping-pong test",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create task A = %d: %s", code, string(raw))
	}
	var respA protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &respA)
	dfA := env.waitDispatchForTask(t, respA.Task.TaskID, 5*time.Second)

	code, raw = env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title: "Agent Beta",
		Goal:  "Wait for messages",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create task B = %d: %s", code, string(raw))
	}
	var respB protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &respB)
	dfB := env.waitDispatchForTask(t, respB.Task.TaskID, 5*time.Second)
	finishAttemptWithReply(t, env, dfB, "prov_beta_1", "ready", protocol.AttemptSucceeded)

	// DAG access control: explicitly authorize directed path A -> B for cross-task bus-say.
	if _, err := env.st.EnsureActiveWakeupEdge(ctx, respA.Task.TaskID, respB.Task.TaskID, "custom", "bidirectional", false, "{}"); err != nil {
		t.Fatalf("EnsureActiveWakeupEdge A->B: %v", err)
	}

	// 1. Claim Check anti-truncation: send a 2600-rune message with explicit claim_check -> Task B wakes with <= 8000 rune prompt,
	//    preview capped around 1600 runes, AND structured Claim Check footer pointing to bus_read(include_read=true) + msg_id + delivery_id!
	longBody := strings.Repeat("审计报告详细结论与代码引用数据。", 170) // ~2720 runes > 1600
	code, raw = env.doRunnerDelegate(t, "bus-say", map[string]any{
		"callerTaskId":    respA.Task.TaskID,
		"callerAttemptId": dfA.AttemptID,
		"to":              respB.Task.TaskID,
		"body":            longBody,
		"claim_check": map[string]any{
			"delivery_id":   "dlv_audit_99",
			"artifact_path": "reports/audit.md",
		},
	})
	if code != http.StatusOK {
		t.Fatalf("bus-say long body = %d: %s", code, string(raw))
	}
	dfB2 := env.waitDispatchForTask(t, respB.Task.TaskID, 5*time.Second)
	if n := utf8.RuneCountInString(dfB2.Prompt); n > 8000 {
		t.Fatalf("wake prompt exceeded 8000 runes: %d", n)
	}
	if strings.Contains(dfB2.Prompt, longBody) {
		t.Fatalf("expected 2720-rune body to be compacted with Claim Check, not fully inlined")
	}
	for _, want := range []string{
		"[Claim Check · 原文共",
		"bus_read(msg_id=",
		"msg_id=",
		"delivery_id=dlv_audit_99",
		"artifact_path=reports/audit.md",
		"demo-app",
	} {
		if !strings.Contains(dfB2.Prompt, want) {
			t.Fatalf("expected wake prompt to contain %q, got:\n%s", want, dfB2.Prompt)
		}
	}
	finishAttemptWithReply(t, env, dfB2, "prov_beta_1", "checked claim", protocol.AttemptSucceeded)

	// 2. Hop-TTL >= 5 circuit breaker: raise Task A's auto_hop_count to 4 -> bus-say to idle Task B produces envelope hop=5 ->
	//    WakeClaimLoop MUST NOT wake Task B, MUST record EventTaskBlocked + open inbox_items alert, AND keep message unread!
	if err := env.st.RaiseTaskAutoHopCount(ctx, respA.Task.TaskID, 4, "trc_loop_test"); err != nil {
		t.Fatalf("RaiseTaskAutoHopCount: %v", err)
	}
	code, raw = env.doRunnerDelegate(t, "bus-say", map[string]any{
		"callerTaskId":    respA.Task.TaskID,
		"callerAttemptId": dfA.AttemptID,
		"to":              respB.Task.TaskID,
		"body":            "5th consecutive autonomous hop",
	})
	if code != http.StatusOK {
		t.Fatalf("bus-say hop 5 = %d: %s", code, string(raw))
	}

	// Wait for WakeClaimLoop to trip the circuit breaker and write the open inbox alert.
	deadline := time.Now().Add(5 * time.Second)
	var inboxTitle string
	var blockedEventCount int
	for time.Now().Before(deadline) {
		_ = env.st.ReadDB().QueryRowContext(ctx, `
			SELECT title FROM inbox_items
			WHERE task_id = ? AND category = 'task_blocked' AND state = 'open'
			ORDER BY updated_at DESC LIMIT 1
		`, respB.Task.TaskID).Scan(&inboxTitle)
		_ = env.st.ReadDB().QueryRowContext(ctx, `
			SELECT COUNT(*) FROM events
			WHERE task_id = ? AND kind = ?
		`, respB.Task.TaskID, string(protocol.EventTaskBlocked)).Scan(&blockedEventCount)
		if inboxTitle != "" && blockedEventCount > 0 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if inboxTitle == "" || blockedEventCount == 0 {
		t.Fatalf("expected open task_blocked inbox alert and EventTaskBlocked for Hop-TTL circuit breaker; title=%q events=%d", inboxTitle, blockedEventCount)
	}
	// Task B MUST NOT have been woken!
	assertNoDispatchForTask(t, env, respB.Task.TaskID, 400*time.Millisecond)

	// Open Hop-TTL alert MUST surface in both /api/v1/bus/backplane and /api/hebi8/inbox!
	bpCode, bpRaw := env.doAPI(t, http.MethodGet, "/api/v1/bus/backplane", nil, nil)
	var bpResp protocol.BusBackplaneResponse
	if bpCode != http.StatusOK || json.Unmarshal(bpRaw, &bpResp) != nil {
		t.Fatalf("GET /api/v1/bus/backplane = %d: %s", bpCode, string(bpRaw))
	}
	ibCode, ibRaw := env.doAPI(t, http.MethodGet, "/api/hebi8/inbox", nil, nil)
	var ibResp protocol.Hebi8InboxResponse
	if ibCode != http.StatusOK || json.Unmarshal(ibRaw, &ibResp) != nil {
		t.Fatalf("GET /api/hebi8/inbox = %d: %s", ibCode, string(ibRaw))
	}
	foundBackplaneHop, foundInboxHop := false, false
	for _, a := range bpResp.RecentAlerts {
		if a.TaskID == respB.Task.TaskID && a.Reason == "hop_ttl_circuit_breaker" && a.Open {
			foundBackplaneHop = true
		}
	}
	for _, a := range ibResp.Alerts {
		if a.TaskID == respB.Task.TaskID && a.Reason == "hop_ttl_circuit_breaker" && a.Open {
			foundInboxHop = true
		}
	}
	if !foundBackplaneHop || !foundInboxHop {
		t.Fatalf("expected open hop_ttl_circuit_breaker alert in backplane (%v) and hebi8 inbox (%v)", foundBackplaneHop, foundInboxHop)
	}

	// Unread message must still be preserved (consume_items=false) in Task B's mailbox,
	// AND reading it via /api/v1/bus/read auto-resolves the Hop-TTL alert!
	code, raw = env.doAPI(t, http.MethodPost, "/api/v1/bus/read", map[string]any{
		"mailbox_id": respB.Task.TaskID,
	}, nil)
	if code != http.StatusOK || !strings.Contains(string(raw), "5th consecutive autonomous hop") {
		t.Fatalf("expected unread message preserved after Hop-TTL block, got %d: %s", code, string(raw))
	}
	ibCode, ibRaw = env.doAPI(t, http.MethodGet, "/api/hebi8/inbox", nil, nil)
	var ibAfterRead protocol.Hebi8InboxResponse
	_ = json.Unmarshal(ibRaw, &ibAfterRead)
	for _, a := range ibAfterRead.Alerts {
		if a.TaskID == respB.Task.TaskID && a.Reason == "hop_ttl_circuit_breaker" && a.Open {
			t.Fatalf("expected bus_read to auto-resolve Hop-TTL alert on %s, still open: %+v", respB.Task.TaskID, a)
		}
	}

	// Verify POST /api/v1/bus/alerts/resolve resolves an open dead-letter alert and rejects empty payload.
	if _, err := env.st.RecordTaskBusAlert(ctx, respB.Task.TaskID, "dlq:wt_resolve_api_1", "DLQ", "dead letter", map[string]any{
		"reason": "wake_ticket_dead_letter", "ticketId": "wt_resolve_api_1",
	}); err != nil {
		t.Fatalf("RecordTaskBusAlert dlq: %v", err)
	}
	if badCode, _ := env.doAPI(t, http.MethodPost, "/api/v1/bus/alerts/resolve", protocol.ResolveBusAlertRequest{}, nil); badCode != http.StatusBadRequest {
		t.Fatalf("expected 400 on empty /api/v1/bus/alerts/resolve, got %d", badCode)
	}
	rCode, rRaw := env.doAPI(t, http.MethodPost, "/api/v1/bus/alerts/resolve", protocol.ResolveBusAlertRequest{
		AlertKey: "dlq:wt_resolve_api_1",
	}, nil)
	var resolveResp protocol.ResolveBusAlertResponse
	if rCode != http.StatusOK || json.Unmarshal(rRaw, &resolveResp) != nil || resolveResp.ResolvedCount != 1 {
		t.Fatalf("POST /api/v1/bus/alerts/resolve = %d: %s", rCode, string(rRaw))
	}
	ibCode, ibRaw = env.doAPI(t, http.MethodGet, "/api/hebi8/inbox", nil, nil)
	var ibAfterResolve protocol.Hebi8InboxResponse
	_ = json.Unmarshal(ibRaw, &ibAfterResolve)
	for _, a := range ibAfterResolve.Alerts {
		if a.AlertKey == "dlq:wt_resolve_api_1" {
			t.Fatalf("expected resolved DLQ alert absent from /api/hebi8/inbox alerts, got %+v", a)
		}
	}

	// 3. Human intervention resets Task A's auto_hop_count back to 0!
	finishAttemptWithReply(t, env, dfA, "prov_alpha_1", "waiting for human", protocol.AttemptSucceeded)
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+respA.Task.TaskID+"/followup", protocol.FollowupTaskRequest{
		Message: "Human stepping in to break loop",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("human followup on A = %d: %s", code, string(raw))
	}
	bctx, err := env.st.GetTaskBusContext(ctx, respA.Task.TaskID)
	if err != nil || bctx.AutoHopCount != 0 {
		t.Fatalf("expected human followup to reset auto_hop_count to 0, got %+v (err=%v)", bctx, err)
	}

	// 4. Real h8o-busd E2E for h8o bg: 8 consecutive wakeups crossing 5-hop ceiling without modifying bus_bridge_wake.go,
	//    9th trips circuit breaker, human followup resets budget, fast-exit during running wakes via turn_end_unread,
	//    and /api/runner/bg/ack suppresses duplicate wakeups after mid-turn inspection!
	t.Run("BgJobExitConsecutive8WakeCapAndAckDedup", func(t *testing.T) {
		postRunnerBg := func(path string, payload any) (int, []byte) {
			t.Helper()
			return env.doAPI(t, http.MethodPost, path, payload, map[string]string{
				"X-Orbit-Machine-Id": "hub-node",
				"Authorization":      "Bearer " + env.runnerToken,
			})
		}

		// Create a dedicated idle Task C so its wake budget starts cleanly at 0.
		cCode, cRaw := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
			Title: "Bg Wake Target",
			Goal:  "Test bg wakeups",
		}, nil)
		if cCode != http.StatusCreated {
			t.Fatalf("create task C = %d: %s", cCode, string(cRaw))
		}
		var respC protocol.CreateTaskResponse
		_ = json.Unmarshal(cRaw, &respC)
		taskC := respC.Task.TaskID
		dfC := env.waitDispatchForTask(t, taskC, 5*time.Second)
		finishAttemptWithReply(t, env, dfC, "prov_c_1", "sleeping for bg", protocol.AttemptSucceeded)
		lastAttID := dfC.AttemptID

		// Jobs 1..8 sequentially wake idle Task C (crossing 5-hop ceiling with untouched bus_bridge_wake.go!).
		for i := 1; i <= 8; i++ {
			jobID := fmt.Sprintf("bg_e2e_%d", i)
			code, raw := postRunnerBg("/api/runner/bg/complete", protocol.RunnerBgCompleteRequest{
				TaskID:    taskC,
				AttemptID: lastAttID,
				JobID:     jobID,
				Label:     fmt.Sprintf("step-%d", i),
				State:     protocol.BgJobExited,
				ExitCode:  0,
				LogPath:   fmt.Sprintf("/home/orbit/bg/%s/%s.log", taskC, jobID),
				Summary:   fmt.Sprintf("BG_E2E_EXIT_%d", i),
			})
			if code != http.StatusOK {
				t.Fatalf("bg complete #%d = %d: %s", i, code, string(raw))
			}
			woken := env.waitDispatchForTask(t, taskC, 5*time.Second)
			if !strings.Contains(woken.Prompt, fmt.Sprintf("BG_E2E_EXIT_%d", i)) {
				t.Fatalf("expected wake #%d prompt to include BG_E2E_EXIT_%d, got:\n%s", i, i, woken.Prompt)
			}
			lastAttID = woken.AttemptID
			finishAttemptWithReply(t, env, woken, "prov_c_1", fmt.Sprintf("handled bg %d", i), protocol.AttemptSucceeded)
		}

		// Job #9 MUST trip the 8-wake circuit breaker: NoWake + task_blocked inbox alert + NO dispatch!
		code, raw := postRunnerBg("/api/runner/bg/complete", protocol.RunnerBgCompleteRequest{
			TaskID:    taskC,
			AttemptID: lastAttID,
			JobID:     "bg_e2e_9",
			State:     protocol.BgJobExited,
			ExitCode:  0,
			LogPath:   fmt.Sprintf("/home/orbit/bg/%s/bg_e2e_9.log", taskC),
			Summary:   "BG_E2E_EXIT_9_BLOCKED",
		})
		if code != http.StatusOK {
			t.Fatalf("bg complete #9 = %d: %s", code, string(raw))
		}
		var comp9 protocol.RunnerBgCompleteResponse
		_ = json.Unmarshal(raw, &comp9)
		if comp9.WakeAllowed || !comp9.CircuitTripped {
			t.Fatalf("expected job #9 circuit tripped, got %+v", comp9)
		}
		assertNoDispatchForTask(t, env, taskC, 450*time.Millisecond)
		var bgAlertCnt int
		_ = env.st.ReadDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM inbox_items WHERE task_id = ? AND category = 'task_blocked' AND state = 'open'`, taskC).Scan(&bgAlertCnt)
		if bgAlertCnt == 0 {
			t.Fatalf("expected open task_blocked inbox alert on 9th bg wake")
		}
		// bg_wake_circuit_breaker MUST appear in /api/v1/bus/backplane and /api/hebi8/inbox!
		bpC, bpR := env.doAPI(t, http.MethodGet, "/api/v1/bus/backplane", nil, nil)
		var bpBG protocol.BusBackplaneResponse
		_ = json.Unmarshal(bpR, &bpBG)
		ibC, ibR := env.doAPI(t, http.MethodGet, "/api/hebi8/inbox", nil, nil)
		var ibBG protocol.Hebi8InboxResponse
		_ = json.Unmarshal(ibR, &ibBG)
		foundBGBackplane, foundBGInbox := false, false
		for _, a := range bpBG.RecentAlerts {
			if a.TaskID == taskC && a.Reason == "bg_wake_circuit_breaker" && a.Open {
				foundBGBackplane = true
			}
		}
		for _, a := range ibBG.Alerts {
			if a.TaskID == taskC && a.Reason == "bg_wake_circuit_breaker" && a.Open {
				foundBGInbox = true
			}
		}
		if bpC != http.StatusOK || ibC != http.StatusOK || !foundBGBackplane || !foundBGInbox {
			t.Fatalf("expected open bg_wake_circuit_breaker in backplane (%v) and inbox (%v)", foundBGBackplane, foundBGInbox)
		}

		// Human followup resets bg wake counter AND auto-resolves the open bg_wake_circuit_breaker alert!
		code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+taskC+"/followup", protocol.FollowupTaskRequest{
			Message: "Human resets bg wake budget",
		}, nil)
		if code != http.StatusCreated {
			t.Fatalf("human followup C = %d: %s", code, string(raw))
		}
		_ = env.st.ReadDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM inbox_items WHERE task_id = ? AND inbox_id GLOB 'inb:bus:*' AND state = 'open'`, taskC).Scan(&bgAlertCnt)
		if bgAlertCnt != 0 {
			t.Fatalf("expected human followup to auto-resolve bg_wake_circuit_breaker alert, got open=%d", bgAlertCnt)
		}
		dfReset := env.waitDispatchForTask(t, taskC, 5*time.Second)

		// Post-reset replay of an old pre-reset job (bg_e2e_1) MUST be deduplicated by real h8o-busd
		// AND release its newly claimed slot so the next fresh job starts at WakeCount=1!
		code, raw = postRunnerBg("/api/runner/bg/complete", protocol.RunnerBgCompleteRequest{
			TaskID:    taskC,
			AttemptID: dfReset.AttemptID,
			JobID:     "bg_e2e_1",
			State:     protocol.BgJobExited,
			ExitCode:  0,
			LogPath:   fmt.Sprintf("/home/orbit/bg/%s/bg_e2e_1.log", taskC),
			Summary:   "STALE_REPLAY_AFTER_RESET",
		})
		var staleE2E protocol.RunnerBgCompleteResponse
		_ = json.Unmarshal(raw, &staleE2E)
		if code != http.StatusOK || !staleE2E.Deduplicated || staleE2E.WakeCount != 0 {
			t.Fatalf("expected post-reset stale replay deduplicated with wakeCount=0, got %d %+v", code, staleE2E)
		}

		// While Task C is RUNNING (dfReset):
		// Case A: Fast-exiting Job #10 completes during running -> end_turn triggers turn_end_unread wakeup (zero drop)!
		code, raw = postRunnerBg("/api/runner/bg/complete", protocol.RunnerBgCompleteRequest{
			TaskID:    taskC,
			AttemptID: dfReset.AttemptID,
			JobID:     "bg_e2e_fast_10",
			State:     protocol.BgJobExited,
			ExitCode:  0,
			LogPath:   fmt.Sprintf("/home/orbit/bg/%s/bg_e2e_fast_10.log", taskC),
			Summary:   "BG_E2E_FAST_EXIT_10",
		})
		var fast10 protocol.RunnerBgCompleteResponse
		_ = json.Unmarshal(raw, &fast10)
		if code != http.StatusOK || !fast10.WakeAllowed || fast10.WakeCount != 1 {
			t.Fatalf("bg complete fast #10 = %d %+v (want wakeCount=1)", code, fast10)
		}
		finishAttemptWithReply(t, env, dfReset, "prov_c_1", "ending turn before reading fast bg 10", protocol.AttemptSucceeded)
		dfFastWake := env.waitDispatchForTask(t, taskC, 5*time.Second)
		if !strings.Contains(dfFastWake.Prompt, "BG_E2E_FAST_EXIT_10") {
			t.Fatalf("expected turn_end_unread wake with BG_E2E_FAST_EXIT_10, got:\n%s", dfFastWake.Prompt)
		}

		// Case B: While dfFastWake is RUNNING, Job #11 exits AND task reads it via /api/runner/bg/ack ->
		//         when dfFastWake finishes end_turn, Task C MUST NOT wake a second time!
		code, raw = postRunnerBg("/api/runner/bg/complete", protocol.RunnerBgCompleteRequest{
			TaskID:    taskC,
			AttemptID: dfFastWake.AttemptID,
			JobID:     "bg_e2e_acked_11",
			State:     protocol.BgJobExited,
			ExitCode:  0,
			LogPath:   fmt.Sprintf("/home/orbit/bg/%s/bg_e2e_acked_11.log", taskC),
			Summary:   "BG_E2E_ACKED_11",
		})
		if code != http.StatusOK {
			t.Fatalf("bg complete #11 = %d: %s", code, string(raw))
		}
		code, raw = postRunnerBg("/api/runner/bg/ack", protocol.RunnerBgAckRequest{
			TaskID:    taskC,
			AttemptID: dfFastWake.AttemptID,
			JobID:     "bg_e2e_acked_11",
		})
		if code != http.StatusOK {
			t.Fatalf("bg ack #11 = %d: %s", code, string(raw))
		}
		var ack11 protocol.RunnerBgAckResponse
		_ = json.Unmarshal(raw, &ack11)
		if ack11.MarkedRead != 1 {
			t.Fatalf("expected markedRead=1 on bg ack #11, got %+v", ack11)
		}
		finishAttemptWithReply(t, env, dfFastWake, "prov_c_1", "already inspected bg 11", protocol.AttemptSucceeded)
		assertNoDispatchForTask(t, env, taskC, 500*time.Millisecond)
	})
}

// TestMixedHopWakeSubsetAckDeferOnlyAndClaimCheckMsgID covers Fixes #4, #5, and #6 end-to-end:
//  1. Mixed ticket with 1 Hop-TTL>=5 message + 1 valid message wakes with ONLY the valid message, marks ONLY the
//     valid message read, suppresses the blocked message (no_wake=true, still unread) so running->idle never loops,
//     yet manual bus_read still retrieves the blocked message.
//  2. Task in needs_verification causes WakeClaimLoop to call DeferWake (defer_only=true): attempts stays 0
//     and no dead-letter task_blocked alert fires.
//  3. Exact bus_read(msg_id=...) retrieves the full original Claim Check body even after >100 newer messages.
func TestMixedHopWakeSubsetAckDeferOnlyAndClaimCheckMsgID(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	env := setupMultiProjectBus(t)

	// Create Task A (running) and Task B (idle).
	code, raw := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", map[string]any{
		"title": "Mixed Sender",
		"goal":  "Send mixed messages",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create task A = %d: %s", code, string(raw))
	}
	var taskA protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &taskA)
	dfA := env.waitDispatchForTask(t, taskA.Task.TaskID, 5*time.Second)

	code, raw = env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", map[string]any{
		"title": "Mixed Receiver",
		"goal":  "Wait for mixed ticket",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create task B = %d: %s", code, string(raw))
	}
	var taskB protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &taskB)
	dfB := env.waitDispatchForTask(t, taskB.Task.TaskID, 5*time.Second)
	// Keep Task B running briefly so both messages coalesce into a SINGLE turn_end_unread wake ticket!

	// Send 1 blocked (hop=5) message and 1 valid (hop=1) message to running Task B.
	if _, err := env.st.EnsureActiveWakeupEdge(ctx, taskA.Task.TaskID, taskB.Task.TaskID, "custom", "bidirectional", false, "{}"); err != nil {
		t.Fatalf("EnsureActiveWakeupEdge A->B: %v", err)
	}
	if err := env.st.RaiseTaskAutoHopCount(ctx, taskA.Task.TaskID, 4, "trc_mixed"); err != nil {
		t.Fatalf("RaiseTaskAutoHopCount: %v", err)
	}
	code, raw = env.doRunnerDelegate(t, "bus-say", map[string]any{
		"callerTaskId":    taskA.Task.TaskID,
		"callerAttemptId": dfA.AttemptID,
		"to":              taskB.Task.TaskID,
		"body":            "BLOCKED_HOP5_MESSAGE",
	})
	if code != http.StatusOK {
		t.Fatalf("send hop5 = %d: %s", code, string(raw))
	}
	var hop5Resp struct {
		Message struct {
			MsgID string `json:"msg_id"`
		} `json:"message"`
	}
	_ = json.Unmarshal(raw, &hop5Resp)

	// Send 1 valid human message (hop=0) onto the SAME running mailbox B.
	code, raw = env.doAPI(t, http.MethodPost, "/api/v1/bus/say", map[string]any{
		"to":   taskB.Task.TaskID,
		"from": "user",
		"body": "VALID_HUMAN_MESSAGE",
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("send valid = %d: %s", code, string(raw))
	}

	// Finish Task B -> running->idle emits ONE coalesced turn_end_unread wake ticket containing BOTH messages!
	finishAttemptWithReply(t, env, dfB, "prov_b_mix", "turn 1 done", protocol.AttemptSucceeded)

	dfB2 := env.waitDispatchForTask(t, taskB.Task.TaskID, 5*time.Second)
	if !strings.Contains(dfB2.Prompt, "VALID_HUMAN_MESSAGE") {
		t.Fatalf("expected valid message in mixed wake prompt, got:\n%s", dfB2.Prompt)
	}
	if strings.Contains(dfB2.Prompt, "BLOCKED_HOP5_MESSAGE") {
		t.Fatalf("blocked hop=5 message must NOT enter mixed wake prompt, got:\n%s", dfB2.Prompt)
	}

	// Verify blocked message remained UNREAD in busd (not swallowed by AckWake!) while valid message is READ.
	// Poll briefly because processWakeTicket runs AckWakeSubset immediately after followupTaskWithTrigger returns.
	var unreadIDs []string
	ackDeadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(ackDeadline) {
		peekB, pErr := env.srv.BusBridge().PeekUnreadMessages(ctx, "task:"+taskB.Task.TaskID, 20)
		if pErr == nil {
			unreadIDs = unreadIDs[:0]
			for _, m := range peekB.Messages {
				unreadIDs = append(unreadIDs, m.MsgID)
			}
			if len(unreadIDs) == 1 && unreadIDs[0] == hop5Resp.Message.MsgID {
				break
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	if len(unreadIDs) != 1 || unreadIDs[0] != hop5Resp.Message.MsgID {
		t.Fatalf("expected strictly the 1 blocked message (%s) to remain unread, got %v", hop5Resp.Message.MsgID, unreadIDs)
	}

	// Finish Task B turn 2 (running -> idle): because blocked message was suppressed (no_wake=true),
	// Task B MUST NOT wake up again in an infinite loop!
	finishAttemptWithReply(t, env, dfB2, "prov_b_mix", "turn 2 done", protocol.AttemptSucceeded)
	select {
	case unexpected := <-env.dispatches:
		if unexpected.TaskID == taskB.Task.TaskID {
			t.Fatalf("blocked hop=5 message re-triggered infinite wake loop on running->idle: %+v", unexpected)
		}
	case <-time.After(600 * time.Millisecond):
	}

	// Fix #6: Send a 2700-rune message -> Task B wakes with Claim Check pointing to bus_read(msg_id=...) ->
	// push 105 more messages so it falls out of the 100-msg window -> bus_read(msg_id=...) returns full original!
	longBody := "EXACT_ORIGIN:" + strings.Repeat("详细审计内容数据。", 300) // ~2713 runes
	code, raw = env.doAPI(t, http.MethodPost, "/api/v1/bus/say", map[string]any{
		"to":   taskB.Task.TaskID,
		"from": "user",
		"body": longBody,
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("send longBody = %d: %s", code, string(raw))
	}
	var longResp struct {
		Message struct {
			MsgID string `json:"msg_id"`
		} `json:"message"`
	}
	_ = json.Unmarshal(raw, &longResp)

	dfB3 := env.waitDispatchForTask(t, taskB.Task.TaskID, 5*time.Second)
	wantHint := fmt.Sprintf("bus_read(msg_id=%q)", longResp.Message.MsgID)
	if !strings.Contains(dfB3.Prompt, wantHint) {
		t.Fatalf("expected Claim Check prompt to contain %s, got:\n%s", wantHint, dfB3.Prompt)
	}

	// Push 105 newer messages while Task B is active so longResp falls beyond the 100-msg window.
	for i := 0; i < 105; i++ {
		c, r := env.doAPI(t, http.MethodPost, "/api/v1/bus/say", map[string]any{
			"to":   taskB.Task.TaskID,
			"from": "user",
			"body": fmt.Sprintf("filler-%03d", i),
		}, nil)
		if c != http.StatusOK {
			t.Fatalf("filler %d = %d: %s", i, c, string(r))
		}
	}

	// Exact msg_id fetch via Runner delegate bus-read retrieves full 2713-rune body!
	code, raw = env.doRunnerDelegate(t, "bus-read", map[string]any{
		"callerTaskId":    taskB.Task.TaskID,
		"callerAttemptId": dfB3.AttemptID,
		"msg_id":          longResp.Message.MsgID,
	})
	if code != http.StatusOK {
		t.Fatalf("bus-read(msg_id) = %d: %s", code, string(raw))
	}
	var exactRead struct {
		Messages []struct {
			MsgID string `json:"msg_id"`
			Body  string `json:"body"`
		} `json:"messages"`
	}
	_ = json.Unmarshal(raw, &exactRead)
	if len(exactRead.Messages) != 1 || exactRead.Messages[0].MsgID != longResp.Message.MsgID || exactRead.Messages[0].Body != longBody {
		t.Fatalf("expected exact full body for msg_id=%s beyond 100-msg window, got len=%d", longResp.Message.MsgID, len(exactRead.Messages))
	}

	// Also verify blocked hop=5 message is still retrievable by exact msg_id AND resolves the open Hop-TTL alert!
	var hopOpenBefore int
	_ = env.st.ReadDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM inbox_items WHERE task_id = ? AND inbox_id GLOB 'inb:bus:hop:*' AND state = 'open'`, taskB.Task.TaskID).Scan(&hopOpenBefore)
	if hopOpenBefore == 0 {
		t.Fatalf("expected open hop alert on taskB before bus_read(msg_id)")
	}
	code, raw = env.doRunnerDelegate(t, "bus-read", map[string]any{
		"callerTaskId":    taskB.Task.TaskID,
		"callerAttemptId": dfB3.AttemptID,
		"msg_id":          hop5Resp.Message.MsgID,
	})
	if code != http.StatusOK || !strings.Contains(string(raw), "BLOCKED_HOP5_MESSAGE") {
		t.Fatalf("expected manual bus_read(msg_id) to inspect blocked hop5 message, got %d: %s", code, string(raw))
	}
	var hopOpenAfter int
	_ = env.st.ReadDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM inbox_items WHERE task_id = ? AND inbox_id GLOB 'inb:bus:hop:*' AND state = 'open'`, taskB.Task.TaskID).Scan(&hopOpenAfter)
	if hopOpenAfter != 0 {
		t.Fatalf("expected runner delegate bus_read(msg_id) to auto-resolve Hop-TTL alert on taskB, got open=%d", hopOpenAfter)
	}

	// Fix #5: Finish Task B into AttemptNeedsVerification -> send urgent message -> WakeClaimLoop defers with defer_only=true
	//         (no dead-letter transition, no extra task_blocked inbox item after needs_verification itself).
	finishAttemptWithReply(t, env, dfB3, "prov_b_mix", "needs check", protocol.AttemptNeedsVerification)
	var blockedBefore int
	_ = env.st.ReadDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM inbox_items WHERE task_id = ? AND category = 'task_blocked'`, taskB.Task.TaskID).Scan(&blockedBefore)

	code, raw = env.doAPI(t, http.MethodPost, "/api/v1/bus/say", map[string]any{
		"to":       taskB.Task.TaskID,
		"from":     "user",
		"priority": "urgent",
		"body":     "waiting for human verification",
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("send to needs_verification task = %d: %s", code, string(raw))
	}
	time.Sleep(1200 * time.Millisecond)
	var blockedAfter int
	_ = env.st.ReadDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM inbox_items WHERE task_id = ? AND category = 'task_blocked'`, taskB.Task.TaskID).Scan(&blockedAfter)
	if blockedAfter != blockedBefore {
		t.Fatalf("expected defer_only on needs_verification to create 0 DLQ alerts, before=%d after=%d", blockedBefore, blockedAfter)
	}
}
