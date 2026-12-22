package hub_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

func TestChildReceiptPreservesFullReplyAndHopLimitAcrossMixedWake(t *testing.T) {
	t.Parallel()
	env := setupBusHubEnv(t)
	ctx := context.Background()

	// 1. Create Parent + Child where Child finishes with a >4,500-rune reply AND Child is at auto_hop_count=4:
	//    - Full >4,500-rune reply MUST survive untruncated in both bus_read and task.child_receipt timeline event!
	//    - Single child receipt MUST increment auto_hop_count (4 -> 5), tripping the 5-hop circuit breaker instead of waking parent infinitely at hop 4!
	code, raw := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title: "Receipt parent",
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
