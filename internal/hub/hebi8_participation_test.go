package hub_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

// TestHebi8ImplicitParticipationInboxFullFlow verifies the complete Hebi8 implicit
// human-participation Inbox lifecycle:
//   - Human top-level tasks + human-interacted child C1 are enrolled; pure background agent child C2 is excluded.
//   - Zero empty wakes on Hebi8 via hebi8:inbox; busd hebi8:inbox stays wake_mode="never" with wake_filter=""
//     and self-heals stale wake_mode="match" subscriptions back to "never".
//   - Standalone human tasks, unwatched Hebi8-created top-level tasks (NotifyUpstream=false), and _pa self-failures
//     record urgent hebi8:inbox entries with ZERO background wakeup on Hebi8.
//   - Explicitly watched top-level delegations (DelegatedByTaskID + NotifyUpstream=true) failing via either
//     FailUndispatchedAttempt or Runner AttemptFailed wake Hebi8 ONCE with errorCode and errorDetail.
//   - <hebi8_participated_inbox> injection is priority-ordered and strictly <= 2400 runes.
//   - hebi8_ack_seq advances ONLY when Hebi8 attempt enters running (using MIN(last_event_seq, H)
//     so concurrent H+1 events are preserved for next turn while already-read items clear to 0).
//   - REST GET /api/hebi8/inbox, POST /api/hebi8/inbox/ack, and archive/unarchive active sync work cleanly.
func TestHebi8ImplicitParticipationInboxFullFlow(t *testing.T) {
	t.Parallel()
	env := setupMultiProjectBus(t)
	col := newDispatchCollector(env)
	ctx := context.Background()

	// Ensure Hebi8 main task exists.
	code, raw := env.doAPI(t, http.MethodGet, "/api/hebi8/main", nil, nil)
	if code != http.StatusOK {
		t.Fatalf("GET /api/hebi8/main = %d: %s", code, string(raw))
	}
	var hebi8Main protocol.Hebi8MainResponse
	_ = json.Unmarshal(raw, &hebi8Main)
	hebi8TaskID := hebi8Main.Task.TaskID

	// 1. Human creates top-level task T_top.
	code, raw = env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title:   "Top Feature Session",
		Goal:    "Implement API endpoint",
		Adapter: protocol.AdapterAgy,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create T_top = %d: %s", code, string(raw))
	}
	var tTop protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &tTop)
	dfTop := col.waitTask(t, tTop.Task.TaskID, 5*time.Second)

	// 2. Parent Agent spawns TWO children: C1 (human will reply to) and C2 (pure background, untouched by human).
	code, raw = env.doRunnerDelegate(t, "spawn", map[string]any{
		"parentTaskId":    tTop.Task.TaskID,
		"parentAttemptId": dfTop.AttemptID,
		"title":           "Child C1 Human Touched",
		"goal":            "Analyze auth",
		"adapter":         "agy",
		"notifyParent":    false,
	})
	if code != http.StatusCreated {
		t.Fatalf("spawn C1 = %d: %s", code, string(raw))
	}
	var childC1 protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &childC1)
	dfC1Init := col.waitTask(t, childC1.Task.TaskID, 5*time.Second)
	finishAttemptWithReply(t, env, dfC1Init, "prov-c1-1", "Initial C1 output before human touch", protocol.AttemptSucceeded)

	code, raw = env.doRunnerDelegate(t, "spawn", map[string]any{
		"parentTaskId":    tTop.Task.TaskID,
		"parentAttemptId": dfTop.AttemptID,
		"title":           "Child C2 Background Only",
		"goal":            "Silent background lint",
		"adapter":         "agy",
		"notifyParent":    false,
	})
	if code != http.StatusCreated {
		t.Fatalf("spawn C2 = %d: %s", code, string(raw))
	}
	var childC2 protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &childC2)
	dfC2 := col.waitTask(t, childC2.Task.TaskID, 5*time.Second)
	finishAttemptWithReply(t, env, dfC2, "prov-c2", "Background C2 finished quietly", protocol.AttemptSucceeded)

	// Now human explicitly replies inside C1 -> enrolls C1 in human_participated_tasks!
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+childC1.Task.TaskID+"/followup", protocol.FollowupTaskRequest{
		Message: "Please also check OAuth token refresh",
		Mode:    protocol.FollowupModeQueue,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("human followup C1 = %d: %s", code, string(raw))
	}
	dfC1Human := col.waitTask(t, childC1.Task.TaskID, 5*time.Second)
	finishAttemptWithReply(t, env, dfC1Human, "prov-c1-2", "Verified OAuth token refresh path", protocol.AttemptSucceeded)

	// Finish T_top too.
	finishAttemptWithReply(t, env, dfTop, "prov-top-1", "Top API endpoint implemented", protocol.AttemptSucceeded)

	// 3. Create a high-priority top-level task T_urgent that enters waiting_approval.
	code, raw = env.doAPI(t, http.MethodPost, "/api/projects/billing-app/tasks", protocol.CreateTaskRequest{
		Title:   "Urgent Approval Session",
		Goal:    "Run migration check",
		Adapter: protocol.AdapterAgy,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create T_urgent = %d: %s", code, string(raw))
	}
	var tUrgent protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &tUrgent)
	dfUrg := col.waitTask(t, tUrgent.Task.TaskID, 5*time.Second)
	sendRunnerJSON(t, ctx, env.runnerConn, protocol.AttemptOutboxBatchFrame{
		Type:       protocol.RunnerMsgOutboxBatch,
		AttemptID:  dfUrg.AttemptID,
		LeaseToken: dfUrg.LeaseToken,
		Items: []protocol.OutboxItem{
			{
				OutboxSeq: 1,
				EventID:   "evt_urg_run",
				FrameType: protocol.OutboxFrameState,
				Payload:   map[string]any{"state": string(protocol.AttemptRunning)},
				TS:        time.Now().UnixMilli(),
			},
			{
				OutboxSeq: 2,
				EventID:   "evt_urg_apr",
				FrameType: protocol.OutboxFrameApprovalRequest,
				Payload: map[string]any{
					"approvalId":    "apr_w3_1",
					"actionName":    "db_migrate",
					"targetEnv":     "staging",
					"payloadSha256": "abc123",
					"options":       []map[string]any{{"id": "allow", "kind": "allow_once", "label": "Allow"}},
				},
				TS: time.Now().UnixMilli() + 1,
			},
		},
	})
	waitForCondition(t, 5*time.Second, "T_urgent waiting_approval", func() bool {
		tk, err := env.st.GetTask(ctx, tUrgent.Task.TaskID)
		return err == nil && tk.State == protocol.TaskStateWaitingApproval
	})

	// 4. Verify ZERO empty wakes on Hebi8!
	col.assertNoTask(t, hebi8TaskID, 400*time.Millisecond)

	// 5. Verify GET /api/hebi8/inbox contains ONLY top-level subscribed [T_urgent, T_top] (filtering out child C1 & C2)!
	code, raw = env.doAPI(t, http.MethodGet, "/api/hebi8/inbox", nil, nil)
	if code != http.StatusOK {
		t.Fatalf("GET /api/hebi8/inbox = %d: %s", code, string(raw))
	}
	var inboxResp protocol.Hebi8InboxResponse
	if err := json.Unmarshal(raw, &inboxResp); err != nil {
		t.Fatalf("decode /api/hebi8/inbox: %v", err)
	}
	if inboxResp.UnreadCount != 2 || len(inboxResp.Items) != 2 {
		t.Fatalf("expected 2 unread top-level subscribed items (T_urgent, T_top; excluding child C1 and C2), got %+v", inboxResp)
	}
	if inboxResp.Items[0].TaskID != tUrgent.Task.TaskID {
		t.Fatalf("expected waiting_approval task %s ranked first, got %+v", tUrgent.Task.TaskID, inboxResp.Items)
	}
	foundTop, foundC1, foundC2 := false, false, false
	for _, it := range inboxResp.Items {
		switch it.TaskID {
		case tTop.Task.TaskID:
			foundTop = true
			if it.IsChild {
				t.Fatalf("expected T_top isChild=false")
			}
		case childC1.Task.TaskID:
			foundC1 = true
		case childC2.Task.TaskID:
			foundC2 = true
		}
	}
	if !foundTop || foundC1 || foundC2 {
		t.Fatalf("unexpected inbox membership (children must be filtered out): top=%v c1=%v c2=%v", foundTop, foundC1, foundC2)
	}
	// Verify child C1 is STILL tracked in human_participated_tasks for child TaskSubscriptionBell OS notifications.
	var c1Sub int
	if err := env.st.ReadDB().QueryRowContext(ctx, `SELECT human_subscribed FROM human_participated_tasks WHERE task_id = ?`, childC1.Task.TaskID).Scan(&c1Sub); err != nil || c1Sub != 1 {
		t.Fatalf("expected child C1 retained in human_participated_tasks with human_subscribed=1, got %d err=%v", c1Sub, err)
	}

	// Muting top-level T_top removes it from /api/hebi8/inbox — even when T_top holds an active external
	// Bus subscription — keeping /api/hebi8/inbox, /api/hebi8/main, and /api/hebi8/inbox/ack consistent.
	code, raw = env.doAPI(t, http.MethodPost, "/api/v1/bus/subscribe", map[string]any{
		"action":     "subscribe",
		"mailbox_id": "task:" + tTop.Task.TaskID,
		"topic_id":   "custom:external-watch",
		"wake_mode":  "never",
	}, nil)
	if code != http.StatusOK && code != http.StatusCreated {
		t.Fatalf("subscribe T_top external topic = %d: %s", code, string(raw))
	}
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+tTop.Task.TaskID+"/subscription", protocol.UpdateTaskSubscriptionRequest{Subscribed: false}, nil)
	if code != http.StatusOK {
		t.Fatalf("mute T_top = %d: %s", code, string(raw))
	}
	code, raw = env.doAPI(t, http.MethodGet, "/api/hebi8/inbox", nil, nil)
	var mutedInbox protocol.Hebi8InboxResponse
	_ = json.Unmarshal(raw, &mutedInbox)
	codeMain, rawMain := env.doAPI(t, http.MethodGet, "/api/hebi8/main", nil, nil)
	var mutedMain protocol.Hebi8MainResponse
	_ = json.Unmarshal(rawMain, &mutedMain)
	if codeMain != http.StatusOK || mutedInbox.UnreadCount != 1 || len(mutedInbox.Items) != 1 ||
		mutedInbox.Items[0].TaskID != tUrgent.Task.TaskID || mutedMain.UpdatedTopLevelTaskCount != 1 {
		t.Fatalf("expected muted T_top with external bus sub filtered consistently across inbox (%+v) and main (%d)", mutedInbox, mutedMain.UpdatedTopLevelTaskCount)
	}
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+tTop.Task.TaskID+"/subscription", protocol.UpdateTaskSubscriptionRequest{Subscribed: true}, nil)
	if code != http.StatusOK {
		t.Fatalf("resubscribe T_top = %d: %s", code, string(raw))
	}

	// Verify GET /api/hebi8/main count matches seamlessly (drives existing frontend suggestion bar).
	code, raw = env.doAPI(t, http.MethodGet, "/api/hebi8/main", nil, nil)
	if code != http.StatusOK {
		t.Fatalf("GET /api/hebi8/main = %d: %s", code, string(raw))
	}
	var mainBefore protocol.Hebi8MainResponse
	_ = json.Unmarshal(raw, &mainBefore)
	if mainBefore.UpdatedTopLevelTaskCount != 2 {
		t.Fatalf("expected updatedTopLevelTaskCount=2, got %d", mainBefore.UpdatedTopLevelTaskCount)
	}

	// Verify busd hebi8:inbox subscription stays wake_mode="never" with empty wake_filter,
	// and automatically self-heals a stale pre-upgrade wake_mode="match" back to "never" / "".
	assertHebi8InboxSubNever := func(desc string) {
		t.Helper()
		waitForCondition(t, 5*time.Second, desc, func() bool {
			c, r := env.doAPI(t, http.MethodPost, "/api/v1/bus/subscribe", map[string]any{
				"action":     "list",
				"mailbox_id": "task:" + hebi8TaskID,
			}, nil)
			if c != http.StatusOK {
				return false
			}
			var subResp struct {
				Subscriptions []struct {
					TopicID    string `json:"topic_id"`
					WakeMode   string `json:"wake_mode"`
					WakeFilter string `json:"wake_filter"`
				} `json:"subscriptions"`
			}
			if json.Unmarshal(r, &subResp) != nil {
				return false
			}
			for _, sub := range subResp.Subscriptions {
				if sub.TopicID == "hebi8:inbox" && sub.WakeMode == "never" && sub.WakeFilter == "" {
					return true
				}
			}
			return false
		})
	}
	assertHebi8InboxSubNever("busd hebi8:inbox subscription is wake_mode=never")

	// Simulate a stale pre-upgrade subscription (wake_mode="match", wake_filter="\"state\":\"failed\"") in busd.
	code, raw = env.doAPI(t, http.MethodPost, "/api/v1/bus/subscribe", map[string]any{
		"action":      "subscribe",
		"mailbox_id":  "task:" + hebi8TaskID,
		"topic_id":    "hebi8:inbox",
		"wake_mode":   "match",
		"wake_filter": `"state":"failed"`,
	}, nil)
	if code != http.StatusOK && code != http.StatusCreated {
		t.Fatalf("poison stale hebi8:inbox sub = %d: %s", code, string(raw))
	}
	// Trigger a mirrored event (and test stale hebi8:inbox feed_alert draining if any) -> subscription must wash back to never/"".
	code, raw = env.doAPI(t, http.MethodPost, "/api/v1/bus/ingest", map[string]any{
		"topic_id":      "hebi8:inbox",
		"topic_kind":    "custom",
		"dedup_key":     "stale-upgrade-alert-1",
		"title":         "Stale pre-upgrade failure",
		"severity":      "urgent",
		"suppress_wake": false,
		"payload":       map[string]any{"task_id": tTop.Task.TaskID, "state": "failed", "event_seq": 1},
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("ingest stale hebi8:inbox alert = %d: %s", code, string(raw))
	}
	// Even a stale pre-upgrade hebi8:inbox feed_alert ticket must be drained with ZERO Hebi8 wake!
	col.assertNoTask(t, hebi8TaskID, 500*time.Millisecond)

	// 6. User chats with Hebi8 -> dispatched prompt MUST contain <hebi8_participated_inbox> <= 2400 runes
	//    with T_urgent, T_top, C1 (and NOT C2). Unread count MUST NOT drop before entering running!
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+hebi8TaskID+"/followup", protocol.FollowupTaskRequest{
		Message: "汇总一下我最近参与的会话状态",
		Mode:    protocol.FollowupModeQueue,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("followup hebi8 = %d: %s", code, string(raw))
	}
	dfHebi8 := col.waitTask(t, hebi8TaskID, 5*time.Second)

	startIdx := strings.Index(dfHebi8.Prompt, "<hebi8_participated_inbox")
	endIdx := strings.Index(dfHebi8.Prompt, "</hebi8_participated_inbox>")
	if startIdx < 0 || endIdx < 0 || endIdx <= startIdx {
		t.Fatalf("expected <hebi8_participated_inbox> block in Hebi8 prompt, got:\n%s", dfHebi8.Prompt)
	}
	inboxBlock := dfHebi8.Prompt[startIdx : endIdx+len("</hebi8_participated_inbox>")]
	if rLen := utf8.RuneCountInString(inboxBlock); rLen > 2400 {
		t.Fatalf("expected <hebi8_participated_inbox> <= 2400 runes, got %d", rLen)
	}
	if !strings.Contains(inboxBlock, tUrgent.Task.TaskID) || !strings.Contains(inboxBlock, tTop.Task.TaskID) {
		t.Fatalf("expected T_urgent and T_top inside <hebi8_participated_inbox>, got:\n%s", inboxBlock)
	}
	if strings.Contains(inboxBlock, childC1.Task.TaskID) || strings.Contains(inboxBlock, childC2.Task.TaskID) {
		t.Fatalf("child sessions C1/C2 must not leak into <hebi8_participated_inbox>:\n%s", inboxBlock)
	}

	// Before Hebi8 enters running: unreadCount is STILL 2.
	code, raw = env.doAPI(t, http.MethodGet, "/api/hebi8/inbox", nil, nil)
	var inboxBeforeRunning protocol.Hebi8InboxResponse
	_ = json.Unmarshal(raw, &inboxBeforeRunning)
	if inboxBeforeRunning.UnreadCount != 2 {
		t.Fatalf("expected unreadCount=2 before Hebi8 enters running, got %d", inboxBeforeRunning.UnreadCount)
	}

	// Simulate a CONCURRENT H+1 event on T_top BEFORE Hebi8 enters running!
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+tTop.Task.TaskID+"/followup", protocol.FollowupTaskRequest{
		Message: "Concurrent H+1 work",
		Mode:    protocol.FollowupModeQueue,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("concurrent followup T_top = %d: %s", code, string(raw))
	}
	dfTop2 := col.waitTask(t, tTop.Task.TaskID, 5*time.Second)
	finishAttemptWithReply(t, env, dfTop2, "prov-top-2", "Concurrent H+1 update landed", protocol.AttemptSucceeded)

	// Bare pre-prompt running frame MUST NOT ack Hebi8 inbox items early (crash before drv.Prompt must not lose inbox!).
	sendAttemptRunningOnly(t, env, dfHebi8, 1)

	code, raw = env.doAPI(t, http.MethodGet, "/api/hebi8/inbox", nil, nil)
	var inboxAfterBareRunning protocol.Hebi8InboxResponse
	_ = json.Unmarshal(raw, &inboxAfterBareRunning)
	if inboxAfterBareRunning.UnreadCount != 2 {
		t.Fatalf("bare pre-prompt running frame MUST NOT ack inbox early; got unread=%d want=2", inboxAfterBareRunning.UnreadCount)
	}

	// Once the driver actually observes the prompt (ACP output event), Hub atomically acks up to H
	// (clearing T_urgent & C1) while preserving T_top's concurrent H+1 update as unread!
	if _, err := env.st.IngestOutboxBatch(ctx, "hub-node", "inst-w3", protocol.AttemptOutboxBatchFrame{
		AttemptID:  dfHebi8.AttemptID,
		LeaseToken: dfHebi8.LeaseToken,
		Items: []protocol.OutboxItem{{
			OutboxSeq: 2,
			EventID:   "evt_hebi8_prompt_observed_" + dfHebi8.AttemptID,
			FrameType: protocol.OutboxFrameEvents,
			Payload: map[string]any{
				"kind":       string(protocol.EventACPMessageBatch),
				"visibility": string(protocol.VisibilityRawACP),
				"actorKind":  string(protocol.ActorAgent),
				"actorId":    string(protocol.AdapterAgy),
				"payload":    map[string]any{"text": "正在整理你的未消化进展…"},
			},
			TS: time.Now().UnixMilli(),
		}},
	}); err != nil {
		t.Fatalf("IngestOutboxBatch prompt observed: %v", err)
	}

	code, raw = env.doAPI(t, http.MethodGet, "/api/hebi8/inbox", nil, nil)
	var inboxAfterRunning protocol.Hebi8InboxResponse
	_ = json.Unmarshal(raw, &inboxAfterRunning)
	if inboxAfterRunning.UnreadCount != 1 || len(inboxAfterRunning.Items) != 1 || inboxAfterRunning.Items[0].TaskID != tTop.Task.TaskID {
		t.Fatalf("expected ONLY concurrent H+1 update on T_top remaining unread after Hebi8 prompt observation, got %+v", inboxAfterRunning)
	}

	// Explicit POST /api/hebi8/inbox/ack clears the remaining H+1 item -> unreadCount == 0 and /api/hebi8/main count == 0!
	code, raw = env.doAPI(t, http.MethodPost, "/api/hebi8/inbox/ack", protocol.Hebi8InboxAckRequest{
		UpToSeq: inboxAfterRunning.MaxEventSeq,
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("POST /api/hebi8/inbox/ack = %d: %s", code, string(raw))
	}
	var ackResp protocol.Hebi8InboxAckResponse
	_ = json.Unmarshal(raw, &ackResp)
	if ackResp.AckedCount != 1 || ackResp.UnreadCount != 0 {
		t.Fatalf("expected ackedCount=1 unreadCount=0, got %+v", ackResp)
	}
	code, raw = env.doAPI(t, http.MethodGet, "/api/hebi8/main", nil, nil)
	var mainAfterAck protocol.Hebi8MainResponse
	_ = json.Unmarshal(raw, &mainAfterAck)
	if mainAfterAck.UpdatedTopLevelTaskCount != 0 {
		t.Fatalf("expected updatedTopLevelTaskCount=0 after ack, got %d", mainAfterAck.UpdatedTopLevelTaskCount)
	}

	// Finish Hebi8 attempt cleanly and verify archive/unarchive sync on human_participated_tasks.active.
	finishRunningAttemptWithReply(t, env, dfHebi8, 3, "已为你汇总完成。", protocol.AttemptSucceeded)
	code, _ = env.doAPI(t, http.MethodPost, "/api/tasks/"+childC1.Task.TaskID+"/archive", map[string]any{}, nil)
	if code != http.StatusOK {
		t.Fatalf("archive C1 = %d", code)
	}
	var c1Active int
	if err := env.st.ReadDB().QueryRowContext(ctx, `SELECT active FROM human_participated_tasks WHERE task_id = ?`, childC1.Task.TaskID).Scan(&c1Active); err != nil || c1Active != 0 {
		t.Fatalf("expected active=0 on archived C1, got %d err=%v", c1Active, err)
	}
	code, _ = env.doAPI(t, http.MethodPost, "/api/tasks/"+childC1.Task.TaskID+"/unarchive", map[string]any{}, nil)
	if code != http.StatusOK {
		t.Fatalf("unarchive C1 = %d", code)
	}
	if err := env.st.ReadDB().QueryRowContext(ctx, `SELECT active FROM human_participated_tasks WHERE task_id = ?`, childC1.Task.TaskID).Scan(&c1Active); err != nil || c1Active != 1 {
		t.Fatalf("expected active=1 on unarchived C1, got %d err=%v", c1Active, err)
	}

	// 7. NEGATIVE CASES: standalone human tasks and unwatched Hebi8-created top-level tasks
	//    failing via FailUndispatchedAttempt or Runner AttemptFailed record urgent hebi8:inbox entries
	//    and wash any stale subscription back to wake_mode="never", with ZERO Hebi8 wakeups!
	assertMirroredUrgentFailed := func(taskID string) {
		t.Helper()
		waitForCondition(t, 5*time.Second, "urgent failed item mirrored to hebi8:inbox for "+taskID, func() bool {
			c, r := env.doAPI(t, http.MethodPost, "/api/v1/bus/news", map[string]any{
				"mailbox_id": "task:" + hebi8TaskID,
				"topic_id":   "hebi8:inbox",
				"limit":      100,
				"peek":       true,
			}, nil)
			if c != http.StatusOK {
				return false
			}
			var nr struct {
				Items []struct {
					Severity string         `json:"severity"`
					Payload  map[string]any `json:"payload"`
				} `json:"items"`
			}
			if json.Unmarshal(r, &nr) != nil {
				return false
			}
			for _, it := range nr.Items {
				if it.Payload["task_id"] == taskID && it.Payload["state"] == string(protocol.TaskStateFailed) && it.Severity == "urgent" {
					return true
				}
			}
			return false
		})
	}

	// 7a. Human standalone top-level task failing before dispatch (FailUndispatchedAttempt).
	code, raw = env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title:           "Human Standalone Pre-Dispatch Fail",
		Goal:            "Fail before dispatch",
		Adapter:         protocol.AdapterAgy,
		InputDeliveryID: "dlv_missing_human_undisp",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create human undisp-fail task = %d: %s", code, string(raw))
	}
	var humanFailUndisp protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &humanFailUndisp)
	waitForCondition(t, 5*time.Second, "human undisp-fail task failed", func() bool {
		tk, err := env.st.GetTask(ctx, humanFailUndisp.Task.TaskID)
		return err == nil && tk.State == protocol.TaskStateFailed
	})
	assertHebi8InboxSubNever("stale hebi8:inbox subscription washed back to wake_mode=never after mirror")
	assertMirroredUrgentFailed(humanFailUndisp.Task.TaskID)
	col.assertNoTask(t, hebi8TaskID, 400*time.Millisecond)

	// 7b. Human standalone top-level task failing at runtime (AttemptFailed).
	code, raw = env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title:   "Human Standalone Runtime Crash",
		Goal:    "Crash during run",
		Adapter: protocol.AdapterAgy,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create human runtime-fail task = %d: %s", code, string(raw))
	}
	var humanFailRun protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &humanFailRun)
	dfHumanRunFail := col.waitTask(t, humanFailRun.Task.TaskID, 5*time.Second)
	sendRunnerJSON(t, ctx, env.runnerConn, protocol.AttemptOutboxBatchFrame{
		Type:       protocol.RunnerMsgOutboxBatch,
		AttemptID:  dfHumanRunFail.AttemptID,
		LeaseToken: dfHumanRunFail.LeaseToken,
		Items: []protocol.OutboxItem{
			{OutboxSeq: 1, EventID: "evt_hum_rf_run", FrameType: protocol.OutboxFrameState, Payload: map[string]any{"state": string(protocol.AttemptRunning)}, TS: time.Now().UnixMilli()},
			{OutboxSeq: 2, EventID: "evt_hum_rf_fail", FrameType: protocol.OutboxFrameState, Payload: map[string]any{"state": string(protocol.AttemptFailed), "errorCode": "HUMAN_CRASH", "errorDetail": "unwatched human crash"}, TS: time.Now().UnixMilli() + 1},
		},
	})
	waitForCondition(t, 5*time.Second, "human runtime-fail task failed", func() bool {
		tk, err := env.st.GetTask(ctx, humanFailRun.Task.TaskID)
		return err == nil && tk.State == protocol.TaskStateFailed
	})
	assertMirroredUrgentFailed(humanFailRun.Task.TaskID)
	col.assertNoTask(t, hebi8TaskID, 400*time.Millisecond)

	// 7c. Hebi8-created top-level task WITHOUT NotifyUpstream (--watch omitted) failing ->
	//     NOT auto-enrolled in /api/hebi8/inbox and ZERO Hebi8 wake!
	code, raw = env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title:           "Hebi8 Unwatched Top-Level Fail",
		Goal:            "User-driven task without --watch",
		Adapter:         protocol.AdapterAgy,
		InputDeliveryID: "dlv_missing_unwatched_pa",
	}, map[string]string{"X-Orbit-Actor-Kind": string(protocol.ActorPA)})
	if code != http.StatusCreated {
		t.Fatalf("create unwatched PA task = %d: %s", code, string(raw))
	}
	var paUnwatched protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &paUnwatched)
	waitForCondition(t, 5*time.Second, "unwatched PA task failed", func() bool {
		tk, err := env.st.GetTask(ctx, paUnwatched.Task.TaskID)
		return err == nil && tk.State == protocol.TaskStateFailed
	})
	code, raw = env.doAPI(t, http.MethodGet, "/api/hebi8/inbox?all=1", nil, nil)
	var inboxAfterUnwatched protocol.Hebi8InboxResponse
	_ = json.Unmarshal(raw, &inboxAfterUnwatched)
	for _, it := range inboxAfterUnwatched.Items {
		if it.TaskID == paUnwatched.Task.TaskID {
			t.Fatalf("unwatched PA errand %s MUST NOT appear in /api/hebi8/inbox, got %+v", paUnwatched.Task.TaskID, inboxAfterUnwatched.Items)
		}
	}
	col.assertNoTask(t, hebi8TaskID, 400*time.Millisecond)

	// 8. POSITIVE CASES: explicitly watched top-level delegation (DelegatedByTaskID + NotifyUpstream=true)
	//    failing via FailUndispatchedAttempt OR Runner AttemptFailed wakes Hebi8 ONCE via delegation edge
	//    with both errorCode and errorDetail in the wake prompt!
	code, raw = env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title:             "Hebi8 Watched Pre-Dispatch Fail",
		Goal:              "Run build on missing delivery",
		Adapter:           protocol.AdapterAgy,
		DelegatedByTaskID: hebi8TaskID,
		NotifyUpstream:    true,
		InputDeliveryID:   "dlv_missing_watched_undisp",
	}, map[string]string{"X-Orbit-Actor-Kind": string(protocol.ActorPA)})
	if code != http.StatusCreated {
		t.Fatalf("create watched PA undisp-fail task = %d: %s", code, string(raw))
	}
	var paWatchedUndisp protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &paWatchedUndisp)
	waitForCondition(t, 5*time.Second, "watched PA undisp-fail task failed", func() bool {
		tk, err := env.st.GetTask(ctx, paWatchedUndisp.Task.TaskID)
		return err == nil && tk.State == protocol.TaskStateFailed
	})
	dfWatched1 := col.waitTask(t, hebi8TaskID, 8*time.Second)
	if !strings.Contains(dfWatched1.Prompt, "ERR_INPUT_DELIVERY") || !strings.Contains(dfWatched1.Prompt, "dlv_missing_watched_undisp") {
		t.Fatalf("expected ERR_INPUT_DELIVERY and missing delivery detail in delegation wake prompt, got:\n%s", dfWatched1.Prompt)
	}
	// Explicitly watched delegation task MUST appear in /api/hebi8/inbox even with human_subscribed=0.
	code, raw = env.doAPI(t, http.MethodGet, "/api/hebi8/inbox", nil, nil)
	var inboxWithWatched protocol.Hebi8InboxResponse
	_ = json.Unmarshal(raw, &inboxWithWatched)
	foundWatched1 := false
	for _, it := range inboxWithWatched.Items {
		if it.TaskID == paWatchedUndisp.Task.TaskID {
			foundWatched1 = true
		}
	}
	if !foundWatched1 {
		t.Fatalf("expected watched delegation %s in /api/hebi8/inbox, got %+v", paWatchedUndisp.Task.TaskID, inboxWithWatched.Items)
	}
	finishAttemptWithReply(t, env, dfWatched1, "prov-hebi8-watched-1", "Noted watched pre-dispatch failure.", protocol.AttemptSucceeded)
	col.assertNoTask(t, hebi8TaskID, 400*time.Millisecond)

	code, raw = env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title:             "Hebi8 Watched Runner Crash",
		Goal:              "Execute flaky watched task",
		Adapter:           protocol.AdapterAgy,
		DelegatedByTaskID: hebi8TaskID,
		NotifyUpstream:    true,
	}, map[string]string{
		"X-Orbit-Actor-Kind": string(protocol.ActorAgent),
		"X-Orbit-Attempt-Id": dfHebi8.AttemptID,
	})
	if code != http.StatusCreated {
		t.Fatalf("create watched PA runner-fail task = %d: %s", code, string(raw))
	}
	var paWatchedRun protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &paWatchedRun)
	dfRunnerFail := col.waitTask(t, paWatchedRun.Task.TaskID, 5*time.Second)
	sendRunnerJSON(t, ctx, env.runnerConn, protocol.AttemptOutboxBatchFrame{
		Type:       protocol.RunnerMsgOutboxBatch,
		AttemptID:  dfRunnerFail.AttemptID,
		LeaseToken: dfRunnerFail.LeaseToken,
		Items: []protocol.OutboxItem{
			{
				OutboxSeq: 1,
				EventID:   "evt_pa_rf_run",
				FrameType: protocol.OutboxFrameState,
				Payload:   map[string]any{"state": string(protocol.AttemptRunning)},
				TS:        time.Now().UnixMilli(),
			},
			{
				OutboxSeq: 2,
				EventID:   "evt_pa_rf_fail",
				FrameType: protocol.OutboxFrameState,
				Payload: map[string]any{
					"state":       string(protocol.AttemptFailed),
					"errorCode":   "RUNNER_CRASH",
					"errorDetail": "simulated runner terminal failure",
				},
				TS: time.Now().UnixMilli() + 1,
			},
		},
	})
	dfWatched2 := col.waitTask(t, hebi8TaskID, 8*time.Second)
	if !strings.Contains(dfWatched2.Prompt, "RUNNER_CRASH") || !strings.Contains(dfWatched2.Prompt, "simulated runner terminal failure") {
		t.Fatalf("expected errorCode and errorDetail in delegation wake prompt, got:\n%s", dfWatched2.Prompt)
	}
	finishAttemptWithReply(t, env, dfWatched2, "prov-hebi8-watched-2", "Noted watched runner crash.", protocol.AttemptSucceeded)
	col.assertNoTask(t, hebi8TaskID, 400*time.Millisecond)

	// 9. Failure on _pa (Hebi8) itself MUST NEVER self-wake Hebi8!
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+hebi8TaskID+"/followup", protocol.FollowupTaskRequest{
		Message: "Trigger self failure check",
		Mode:    protocol.FollowupModeQueue,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("followup hebi8 self-fail = %d: %s", code, string(raw))
	}
	dfHebi8SelfFail := col.waitTask(t, hebi8TaskID, 5*time.Second)
	sendRunnerJSON(t, ctx, env.runnerConn, protocol.AttemptOutboxBatchFrame{
		Type:       protocol.RunnerMsgOutboxBatch,
		AttemptID:  dfHebi8SelfFail.AttemptID,
		LeaseToken: dfHebi8SelfFail.LeaseToken,
		Items: []protocol.OutboxItem{{
			OutboxSeq: 1,
			EventID:   "evt_hebi8_self_fail",
			FrameType: protocol.OutboxFrameState,
			Payload: map[string]any{
				"state":       string(protocol.AttemptFailed),
				"errorCode":   "SELF_CRASH",
				"errorDetail": "hebi8 self failure",
			},
			TS: time.Now().UnixMilli(),
		}},
	})
	waitForCondition(t, 5*time.Second, "hebi8 self-fail reached failed", func() bool {
		tk, err := env.st.GetTask(ctx, hebi8TaskID)
		return err == nil && tk.State == protocol.TaskStateFailed
	})
	col.assertNoTask(t, hebi8TaskID, 500*time.Millisecond)

	// 10. Full inbox ACK after FailUndispatchedAttempt + AttemptFailed tasks MUST advance
	//     busd hebi8:inbox cursor cleanly to 0 unconsumed items (no un-ackable companion event jam).
	code, raw = env.doAPI(t, http.MethodGet, "/api/hebi8/inbox", nil, nil)
	if code != http.StatusOK {
		t.Fatalf("GET /api/hebi8/inbox final = %d: %s", code, string(raw))
	}
	var inboxFinal protocol.Hebi8InboxResponse
	_ = json.Unmarshal(raw, &inboxFinal)
	code, raw = env.doAPI(t, http.MethodPost, "/api/hebi8/inbox/ack", protocol.Hebi8InboxAckRequest{
		UpToSeq: inboxFinal.MaxEventSeq,
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("POST /api/hebi8/inbox/ack final = %d: %s", code, string(raw))
	}
	waitForCondition(t, 5*time.Second, "hebi8:inbox busd cursor fully drained to 0 unread items after full ack", func() bool {
		c, r := env.doAPI(t, http.MethodPost, "/api/v1/bus/news", map[string]any{
			"mailbox_id": "task:" + hebi8TaskID,
			"topic_id":   "hebi8:inbox",
			"limit":      100,
			"peek":       true,
		}, nil)
		if c != http.StatusOK {
			return false
		}
		var nr struct {
			Items []json.RawMessage `json:"items"`
		}
		return json.Unmarshal(r, &nr) == nil && len(nr.Items) == 0
	})
}

// TestHebi8InboxHumanOnlyExactFoldedAckAndDurableCrashSafe verifies:
//   - System / bus: wakeups and '/' slash commands on Hebi8 NEVER inject or auto-ack <hebi8_participated_inbox>.
//   - When >2400 runes fold tail items, ONLY the exact shown taskId->seq map is persisted to
//     attempts.hebi8_inbox_ack_json BEFORE dispatch and atomically acknowledged inside IngestOutboxBatch's
//     first running/succeeded BEGIN IMMEDIATE tx (surviving Hub crash/restart with zero in-memory reliance).
//   - Folded/omitted items remain unread for h8o hebi8 inbox and the next human Hebi8 turn.
//   - A human Hebi8 attempt failing BEFORE entering running clears hebi8_inbox_ack_json WITHOUT acking.
func TestHebi8InboxHumanOnlyExactFoldedAckAndDurableCrashSafe(t *testing.T) {
	t.Parallel()
	env := setupMultiProjectBus(t)
	col := newDispatchCollector(env)
	ctx := context.Background()

	code, raw := env.doAPI(t, http.MethodGet, "/api/hebi8/main", nil, nil)
	if code != http.StatusOK {
		t.Fatalf("GET /api/hebi8/main = %d: %s", code, string(raw))
	}
	var hebi8Main protocol.Hebi8MainResponse
	_ = json.Unmarshal(raw, &hebi8Main)
	hebi8TaskID := hebi8Main.Task.TaskID

	// Seed 28 unread participated tasks so <hebi8_participated_inbox> hits the 2400-rune fold cap.
	const totalBulk = 28
	allBulkIDs := make([]string, 0, totalBulk)
	now := time.Now().UnixMilli()
	for i := 0; i < totalBulk; i++ {
		tid := fmt.Sprintf("tsk_fold_%02d", i)
		allBulkIDs = append(allBulkIDs, tid)
		if _, err := env.st.WriteDB().ExecContext(ctx, `
			INSERT INTO tasks (task_id, project_id, title, goal, required_capability, required_resources, preferred_adapter, desired_config_json, state, created_by, version, created_at, updated_at)
			VALUES (?, 'demo-app', ?, 'g', 'primary-dev', '[]', 'agy', '{}', 'in_review', 'human', 1, ?, ?)
		`, tid, fmt.Sprintf("Folded Inbox Task Number %02d With Detailed Context", i), now, now); err != nil {
			t.Fatalf("seed task %s: %v", tid, err)
		}
		if _, err := env.st.WriteDB().ExecContext(ctx, `
			INSERT INTO human_participated_tasks (task_id, project_id, is_child, last_human_at, last_event_seq, last_summary, hebi8_ack_seq, active)
			VALUES (?, 'demo-app', 0, ?, ?, ?, 0, 1)
		`, tid, now, int64(5000+i), strings.Repeat("详细进度报告摘要内容-", 16)); err != nil {
			t.Fatalf("seed hpt %s: %v", tid, err)
		}
	}

	// 1. Bus/system wakeup on Hebi8 MUST NOT inject <hebi8_participated_inbox> or auto-ack any items!
	code, raw = env.doAPI(t, http.MethodPost, "/api/v1/bus/say", map[string]any{
		"to":       "task:" + hebi8TaskID,
		"priority": "urgent",
		"body":     "Scheduled system status check",
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("bus say to hebi8 = %d: %s", code, string(raw))
	}
	dfBusWake := col.waitTask(t, hebi8TaskID, 8*time.Second)
	if strings.Contains(dfBusWake.Prompt, "<hebi8_participated_inbox") {
		t.Fatalf("bus wakeup on Hebi8 MUST NOT inject <hebi8_participated_inbox>, got:\n%s", dfBusWake.Prompt)
	}
	var busAckJSON string
	if err := env.st.ReadDB().QueryRowContext(ctx, `SELECT hebi8_inbox_ack_json FROM attempts WHERE attempt_id = ?`, dfBusWake.AttemptID).Scan(&busAckJSON); err != nil || busAckJSON != "" {
		t.Fatalf("expected empty hebi8_inbox_ack_json on bus wakeup attempt, got %q err=%v", busAckJSON, err)
	}
	finishAttemptWithReply(t, env, dfBusWake, "prov-h-bus", "System check done", protocol.AttemptSucceeded)
	inboxAfterBus, err := env.st.ListHebi8Inbox(ctx, true)
	if err != nil || inboxAfterBus.UnreadCount != totalBulk {
		t.Fatalf("expected all %d inbox items untouched after bus wakeup, got %d err=%v", totalBulk, inboxAfterBus.UnreadCount, err)
	}

	// 2. Leading '/' slash command on Hebi8 MUST NOT inject or auto-ack inbox items.
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+hebi8TaskID+"/followup", protocol.FollowupTaskRequest{
		Message: "/status",
		Mode:    protocol.FollowupModeQueue,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("slash command followup = %d: %s", code, string(raw))
	}
	dfSlash := col.waitTask(t, hebi8TaskID, 5*time.Second)
	if strings.Contains(dfSlash.Prompt, "<hebi8_participated_inbox") {
		t.Fatalf("slash command MUST NOT inject <hebi8_participated_inbox>")
	}
	finishAttemptWithReply(t, env, dfSlash, "prov-h-slash", "OK", protocol.AttemptSucceeded)
	inboxAfterSlash, err := env.st.ListHebi8Inbox(ctx, true)
	if err != nil || inboxAfterSlash.UnreadCount != totalBulk {
		t.Fatalf("expected all %d inbox items untouched after slash command, got %d err=%v", totalBulk, inboxAfterSlash.UnreadCount, err)
	}

	// 3. Human Hebi8 turn that FAILS before ever entering running MUST clear hebi8_inbox_ack_json WITHOUT acking!
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+hebi8TaskID+"/followup", protocol.FollowupTaskRequest{
		Message: "第一次人工汇总（派发后立刻失败）",
		Mode:    protocol.FollowupModeQueue,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("human followup pre-running fail = %d: %s", code, string(raw))
	}
	dfHumanFail := col.waitTask(t, hebi8TaskID, 5*time.Second)
	var persistedFailAck string
	if err := env.st.ReadDB().QueryRowContext(ctx, `SELECT hebi8_inbox_ack_json FROM attempts WHERE attempt_id = ?`, dfHumanFail.AttemptID).Scan(&persistedFailAck); err != nil || persistedFailAck == "" {
		t.Fatalf("expected non-empty persisted hebi8_inbox_ack_json BEFORE running, got %q err=%v", persistedFailAck, err)
	}
	// Fail directly from leased without ever sending running!
	if _, err := env.st.IngestOutboxBatch(ctx, "hub-node", "run-test", protocol.AttemptOutboxBatchFrame{
		AttemptID:  dfHumanFail.AttemptID,
		LeaseToken: dfHumanFail.LeaseToken,
		Items: []protocol.OutboxItem{{
			OutboxSeq: 1,
			EventID:   "evt_fail_before_run",
			FrameType: protocol.OutboxFrameState,
			Payload:   map[string]any{"state": string(protocol.AttemptFailed), "errorDetail": "crash before start"},
			TS:        time.Now().UnixMilli(),
		}},
	}); err != nil {
		t.Fatalf("IngestOutboxBatch pre-run fail: %v", err)
	}
	inboxAfterPreRunFail, err := env.st.ListHebi8Inbox(ctx, true)
	if err != nil || inboxAfterPreRunFail.UnreadCount != totalBulk {
		t.Fatalf("expected all %d items still unread after pre-running failure, got %d err=%v", totalBulk, inboxAfterPreRunFail.UnreadCount, err)
	}
	if err := env.st.ReadDB().QueryRowContext(ctx, `SELECT hebi8_inbox_ack_json FROM attempts WHERE attempt_id = ?`, dfHumanFail.AttemptID).Scan(&persistedFailAck); err != nil || persistedFailAck != "" {
		t.Fatalf("expected hebi8_inbox_ack_json cleared on terminal non-succeeded failure, got %q err=%v", persistedFailAck, err)
	}

	// 4. Human Hebi8 turn: verify exact shown map persisted BEFORE running, atomic ack on IngestOutboxBatch
	//    (directly via store.IngestOutboxBatch without Hub memory!), and folded items preserved unread!
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+hebi8TaskID+"/followup", protocol.FollowupTaskRequest{
		Message: "汇总我最近参与的任务",
		Mode:    protocol.FollowupModeQueue,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("human followup = %d: %s", code, string(raw))
	}
	dfHuman := col.waitTask(t, hebi8TaskID, 5*time.Second)

	sIdx := strings.Index(dfHuman.Prompt, "<hebi8_participated_inbox")
	eIdx := strings.Index(dfHuman.Prompt, "</hebi8_participated_inbox>")
	if sIdx < 0 || eIdx < 0 {
		t.Fatalf("expected <hebi8_participated_inbox> in human Hebi8 prompt")
	}
	block := dfHuman.Prompt[sIdx : eIdx+len("</hebi8_participated_inbox>")]
	if rLen := utf8.RuneCountInString(block); rLen > 2400 {
		t.Fatalf("inbox block exceeded 2400 runes: %d", rLen)
	}
	if !strings.Contains(block, "h8o hebi8 inbox") {
		t.Fatalf("expected overflow hint 'h8o hebi8 inbox' in bounded block, got:\n%s", block)
	}

	shownIDs := map[string]bool{}
	omittedIDs := map[string]bool{}
	for _, tid := range allBulkIDs {
		if strings.Contains(block, tid) {
			shownIDs[tid] = true
		} else {
			omittedIDs[tid] = true
		}
	}
	if len(shownIDs) == 0 || len(omittedIDs) == 0 {
		t.Fatalf("expected partial folding under 2400-rune cap; shown=%d omitted=%d", len(shownIDs), len(omittedIDs))
	}

	// Verify persisted attempts.hebi8_inbox_ack_json matches ONLY shownIDs BEFORE running!
	var persistedAckRaw string
	if err := env.st.ReadDB().QueryRowContext(ctx, `SELECT hebi8_inbox_ack_json FROM attempts WHERE attempt_id = ?`, dfHuman.AttemptID).Scan(&persistedAckRaw); err != nil {
		t.Fatalf("query persisted hebi8_inbox_ack_json: %v", err)
	}
	var persistedMap map[string]int64
	if err := json.Unmarshal([]byte(persistedAckRaw), &persistedMap); err != nil {
		t.Fatalf("decode persisted hebi8_inbox_ack_json %q: %v", persistedAckRaw, err)
	}
	if len(persistedMap) != len(shownIDs) {
		t.Fatalf("expected persisted ack map len=%d matching shownIDs, got %d (%v)", len(shownIDs), len(persistedMap), persistedMap)
	}
	for tid := range omittedIDs {
		if _, leaked := persistedMap[tid]; leaked {
			t.Fatalf("folded omitted task %s MUST NOT be in persisted hebi8_inbox_ack_json", tid)
		}
	}

	// Simulate crash-safe atomic ack directly at the Store layer (zero Hub in-memory map needed!):
	// 1) A bare pre-prompt running state frame MUST NOT ack Hebi8 inbox items yet!
	ingRes, err := env.st.IngestOutboxBatch(ctx, "hub-node", "run-restarted", protocol.AttemptOutboxBatchFrame{
		AttemptID:  dfHuman.AttemptID,
		LeaseToken: dfHuman.LeaseToken,
		Items: []protocol.OutboxItem{{
			OutboxSeq: 1,
			EventID:   "evt_human_run_atomic",
			FrameType: protocol.OutboxFrameState,
			Payload:   map[string]any{"state": string(protocol.AttemptRunning)},
			TS:        time.Now().UnixMilli(),
		}},
	})
	if err != nil {
		t.Fatalf("store.IngestOutboxBatch running: %v", err)
	}
	if !ingRes.EnteredRunning {
		t.Fatalf("expected EnteredRunning=true")
	}
	inboxAfterBareRun, err := env.st.ListHebi8Inbox(ctx, true)
	if err != nil || inboxAfterBareRun.UnreadCount != totalBulk {
		t.Fatalf("bare pre-prompt running frame MUST NOT ack Hebi8 inbox early; got unread=%d want=%d err=%v", inboxAfterBareRun.UnreadCount, totalBulk, err)
	}

	// 2) Once the driver actually observes the prompt (ACP output event or promptObserved=true),
	//    SQLite atomically clears attempts.hebi8_inbox_ack_json AND leaves ONLY omittedIDs unread!
	if _, err := env.st.IngestOutboxBatch(ctx, "hub-node", "run-restarted", protocol.AttemptOutboxBatchFrame{
		AttemptID:  dfHuman.AttemptID,
		LeaseToken: dfHuman.LeaseToken,
		Items: []protocol.OutboxItem{{
			OutboxSeq: 2,
			EventID:   "evt_human_prompt_observed",
			FrameType: protocol.OutboxFrameEvents,
			Payload: map[string]any{
				"kind":       string(protocol.EventACPMessageBatch),
				"visibility": string(protocol.VisibilityRawACP),
				"actorKind":  string(protocol.ActorAgent),
				"actorId":    string(protocol.AdapterAgy),
				"payload":    map[string]any{"text": "收到，正在汇总。"},
			},
			TS: time.Now().UnixMilli(),
		}},
	}); err != nil {
		t.Fatalf("store.IngestOutboxBatch prompt observed: %v", err)
	}

	// Immediately verify SQLite cleared attempts.hebi8_inbox_ack_json AND left ONLY omittedIDs unread!
	if err := env.st.ReadDB().QueryRowContext(ctx, `SELECT hebi8_inbox_ack_json FROM attempts WHERE attempt_id = ?`, dfHuman.AttemptID).Scan(&persistedAckRaw); err != nil || persistedAckRaw != "" {
		t.Fatalf("expected hebi8_inbox_ack_json cleared atomically on prompt observation, got %q err=%v", persistedAckRaw, err)
	}
	inboxAfterRun, err := env.st.ListHebi8Inbox(ctx, true)
	if err != nil {
		t.Fatalf("ListHebi8Inbox after prompt observation: %v", err)
	}
	if inboxAfterRun.UnreadCount != len(omittedIDs) || len(inboxAfterRun.Items) != len(omittedIDs) {
		t.Fatalf("expected exactly %d folded omitted items still unread, got %d", len(omittedIDs), inboxAfterRun.UnreadCount)
	}
	for _, it := range inboxAfterRun.Items {
		if !omittedIDs[it.TaskID] {
			t.Fatalf("expected already-shown item %s to be acknowledged, but still unread", it.TaskID)
		}
	}

	// Finish first human turn, then send a second human turn -> MUST display previously omitted items and NOT repeat shown ones!
	finishRunningAttemptWithReply(t, env, dfHuman, 3, "第一批已汇总。", protocol.AttemptSucceeded)
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+hebi8TaskID+"/followup", protocol.FollowupTaskRequest{
		Message: "继续汇总剩余项",
		Mode:    protocol.FollowupModeQueue,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("second human followup = %d: %s", code, string(raw))
	}
	dfHuman2 := col.waitTask(t, hebi8TaskID, 5*time.Second)
	for tid := range shownIDs {
		if strings.Contains(dfHuman2.Prompt, tid) {
			t.Fatalf("already-acknowledged item %s MUST NOT be repeated in second turn", tid)
		}
	}
	sawOmittedInSecond := false
	for tid := range omittedIDs {
		if strings.Contains(dfHuman2.Prompt, tid) {
			sawOmittedInSecond = true
			break
		}
	}
	if !sawOmittedInSecond {
		t.Fatalf("expected previously folded omitted items to appear in second human turn, got:\n%s", dfHuman2.Prompt)
	}

	// Server-side empty ack safety check (Item 7): POST /api/hebi8/inbox/ack with {} MUST be rejected with 400!
	code, raw = env.doAPI(t, http.MethodPost, "/api/hebi8/inbox/ack", protocol.Hebi8InboxAckRequest{}, nil)
	if code != http.StatusBadRequest {
		t.Fatalf("expected 400 on empty unbounded POST /api/hebi8/inbox/ack, got %d: %s", code, string(raw))
	}
}

// TestParticipationEntriesAndSingleSourceActivitySummary verifies:
//   - CreateManualImportDelivery and human CreateAnnotation enroll tasks in human_participated_tasks.
//   - Pure background spawn:<projectId> top-level tasks do NOT pollute GetHebi8ActivitySummary
//     (updatedTopLevelTaskCount) OR ListHebi8Inbox (strict single source of truth).
//   - Startup one-time backfill enrolls legacy human-created top-level tasks while excluding bus:spawn:* tasks.
func TestParticipationEntriesAndSingleSourceActivitySummary(t *testing.T) {
	t.Parallel()
	env := setupMultiProjectBus(t)
	col := newDispatchCollector(env)
	ctx := context.Background()

	code, raw := env.doAPI(t, http.MethodGet, "/api/hebi8/main", nil, nil)
	if code != http.StatusOK {
		t.Fatalf("GET /api/hebi8/main = %d: %s", code, string(raw))
	}
	var hebi8Main protocol.Hebi8MainResponse
	_ = json.Unmarshal(raw, &hebi8Main)

	// 1. Pure background spawn:<projectId> task -> finishes cleanly, MUST NOT appear in /api/hebi8/inbox OR /api/hebi8/main count!
	code, raw = env.doAPI(t, http.MethodPost, "/api/v1/bus/say", map[string]any{
		"to":       "spawn:demo-app",
		"priority": "urgent",
		"body":     "Background scheduled maintenance job",
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("bus say spawn:demo-app = %d: %s", code, string(raw))
	}
	dfSpawn := col.waitFor(t, 8*time.Second, func(df protocol.AttemptDispatchFrame) bool {
		return df.ProjectID == "demo-app" && strings.Contains(df.Prompt, "Background scheduled maintenance job")
	}, "spawn task dispatch")
	finishAttemptWithReply(t, env, dfSpawn, "prov-spawn", "Background job done", protocol.AttemptSucceeded)

	code, raw = env.doAPI(t, http.MethodGet, "/api/hebi8/inbox", nil, nil)
	var inboxSpawn protocol.Hebi8InboxResponse
	_ = json.Unmarshal(raw, &inboxSpawn)
	code, raw = env.doAPI(t, http.MethodGet, "/api/hebi8/main", nil, nil)
	var mainSpawn protocol.Hebi8MainResponse
	_ = json.Unmarshal(raw, &mainSpawn)
	if inboxSpawn.UnreadCount != 0 || mainSpawn.UpdatedTopLevelTaskCount != 0 {
		t.Fatalf("pure background spawn task MUST NOT pollute inbox (%d) or activity summary (%d)",
			inboxSpawn.UnreadCount, mainSpawn.UpdatedTopLevelTaskCount)
	}

	// 2. ManualImportDelivery enrolls its task in human_participated_tasks AND advances unread count to 1 in BOTH endpoints!
	impRes, err := env.st.CreateManualImportDelivery(ctx, store.ManualImportParams{
		DeliveryID:      "dlv_r1_manual_1",
		ProjectID:       "demo-app",
		Title:           "Manual Imported Patch",
		Summary:         "Imported hotfix patch",
		SourceMachineID: "hub-node",
		RepoIdentity:    "demo-app",
		BaseSHA:         "1111111111111111111111111111111111111111",
		HeadSHA:         "2222222222222222222222222222222222222222",
		GitRef:          "refs/orbit/deliveries/dlv_r1_manual_1",
		Kind:            protocol.DeliveryCodeDiff,
		ActorID:         "human",
	})
	if err != nil {
		t.Fatalf("CreateManualImportDelivery: %v", err)
	}
	code, raw = env.doAPI(t, http.MethodGet, "/api/hebi8/inbox", nil, nil)
	var inboxAfterManual protocol.Hebi8InboxResponse
	_ = json.Unmarshal(raw, &inboxAfterManual)
	code, raw = env.doAPI(t, http.MethodGet, "/api/hebi8/main", nil, nil)
	var mainAfterManual protocol.Hebi8MainResponse
	_ = json.Unmarshal(raw, &mainAfterManual)
	if inboxAfterManual.UnreadCount != 1 || mainAfterManual.UpdatedTopLevelTaskCount != 1 || inboxAfterManual.Items[0].TaskID != impRes.Task.TaskID {
		t.Fatalf("expected manual import task %s enrolled & unread=1 in both inbox (%+v) and main (%d)",
			impRes.Task.TaskID, inboxAfterManual, mainAfterManual.UpdatedTopLevelTaskCount)
	}

	// 3. Human CreateAnnotation on a pure background task's delivery enrolls that task in human_participated_tasks!
	// Seed a delivery directly on the background spawn task dfSpawn.TaskID (currently NOT enrolled).
	if _, foundBefore, err := env.st.GetHumanParticipatedTask(ctx, dfSpawn.TaskID); err != nil || foundBefore {
		t.Fatalf("expected spawn task not enrolled before human annotation, found=%v err=%v", foundBefore, err)
	}
	now := time.Now().UnixMilli()
	if _, err := env.st.WriteDB().ExecContext(ctx, `
		INSERT INTO deliveries (
			delivery_id, project_id, task_id, attempt_id, source_machine_id,
			repo_identity, base_sha, head_sha, git_ref, kind, summary,
			manifest_json, verified_machines_json, ryugi_sync_state, late_arrival, pinned, created_at
		) VALUES ('dlv_bg_spawn_1', 'demo-app', ?, ?, 'hub-node', 'demo-app', 'aaa', 'bbb', 'refs/orbit/deliveries/dlv_bg_spawn_1', 'code_diff', 'bg dlv', '{}', '{}', 'none', 0, 1, ?)
	`, dfSpawn.TaskID, dfSpawn.AttemptID, now); err != nil {
		t.Fatalf("seed delivery on spawn task: %v", err)
	}
	if _, _, _, err := env.st.CreateAnnotation(ctx, store.CreateAnnotationParams{
		DeliveryID: "dlv_bg_spawn_1",
		Source:     protocol.AnnotationSourceDiffDrawer,
		Anchor:     protocol.AnnotationAnchor{Path: "main.go", StartLine: 1, EndLine: 1},
		Body:       "Please tighten error check here",
		ActorID:    "human",
	}); err != nil {
		t.Fatalf("CreateAnnotation: %v", err)
	}
	if _, foundAfter, err := env.st.GetHumanParticipatedTask(ctx, dfSpawn.TaskID); err != nil || !foundAfter {
		t.Fatalf("expected spawn task enrolled in human_participated_tasks after human CreateAnnotation, found=%v err=%v", foundAfter, err)
	}

	// 4. Verify startup one-time backfill enrolls legacy human tasks and excludes legacy bus:spawn tasks.
	migDir := shortTestDir(t, "h8ow3bf*")
	migDB := filepath.Join(migDir, "orbit.sqlite")
	st1, err := store.Open(ctx, migDB)
	if err != nil {
		t.Fatalf("open mig db: %v", err)
	}
	seedStmts := []struct {
		q    string
		args []any
	}{
		{
			`INSERT INTO projects (project_id, display_name, repo_identity, default_branch, mirror_bare_path, config_json, archived, updated_at) VALUES ('demo-app', 'Demo', 'demo-app', 'main', '', '{}', 0, ?)`,
			[]any{now},
		},
		{`DELETE FROM hub_settings WHERE key = 'wave3_human_participated_backfill_v1'`, nil},
		{`DELETE FROM human_participated_tasks`, nil},
		{
			`INSERT INTO tasks (task_id, project_id, title, goal, required_capability, required_resources, preferred_adapter, desired_config_json, state, created_by, version, created_at, updated_at) VALUES ('tsk_leg_human', 'demo-app', 'Legacy Human', 'g', 'primary-dev', '[]', 'agy', '{}', 'in_review', 'human', 1, ?, ?)`,
			[]any{now, now},
		},
		{
			`INSERT INTO events (event_id, stream_id, project_id, task_id, actor_kind, actor_id, kind, visibility, payload_json, created_at) VALUES ('evt_lh_1', 'task:tsk_leg_human', 'demo-app', 'tsk_leg_human', 'human', 'human', 'task.created', 'timeline', '{}', ?)`,
			[]any{now},
		},
		{
			`INSERT INTO events (event_id, stream_id, project_id, task_id, actor_kind, actor_id, kind, visibility, payload_json, created_at) VALUES ('evt_lh_2', 'task:tsk_leg_human', 'demo-app', 'tsk_leg_human', 'runner', 'hub-node', 'attempt.finished', 'timeline', '{"state":"succeeded"}', ?)`,
			[]any{now + 1},
		},
		{
			`INSERT INTO tasks (task_id, project_id, title, goal, required_capability, required_resources, preferred_adapter, desired_config_json, state, created_by, version, created_at, updated_at) VALUES ('tsk_leg_spawn', 'demo-app', 'Legacy Spawn', 'g', 'primary-dev', '[]', 'agy', '{}', 'in_review', 'human', 1, ?, ?)`,
			[]any{now, now},
		},
		{
			`INSERT INTO events (event_id, stream_id, project_id, task_id, actor_kind, actor_id, kind, visibility, payload_json, created_at) VALUES ('evt_ls_1', 'task:tsk_leg_spawn', 'demo-app', 'tsk_leg_spawn', 'system', 'bus:spawn:direct_message', 'task.created', 'timeline', '{}', ?)`,
			[]any{now},
		},
		{
			`INSERT INTO events (event_id, stream_id, project_id, task_id, actor_kind, actor_id, kind, visibility, payload_json, created_at) VALUES ('evt_ls_2', 'task:tsk_leg_spawn', 'demo-app', 'tsk_leg_spawn', 'runner', 'hub-node', 'attempt.finished', 'timeline', '{"state":"succeeded"}', ?)`,
			[]any{now + 1},
		},
	}
	for _, st := range seedStmts {
		if _, err := st1.WriteDB().ExecContext(ctx, st.q, st.args...); err != nil {
			t.Fatalf("seed legacy backfill stmt %q: %v", st.q, err)
		}
	}
	_ = st1.Close()

	st2, err := store.Open(ctx, migDB)
	if err != nil {
		t.Fatalf("reopen mig db: %v", err)
	}
	defer st2.Close()

	migInbox, err := st2.ListHebi8Inbox(ctx, true)
	if err != nil {
		t.Fatalf("ListHebi8Inbox after backfill: %v", err)
	}
	_, migCount, err := st2.GetHebi8ActivitySummary(ctx, "tsk_hebi8_none")
	if err != nil {
		t.Fatalf("GetHebi8ActivitySummary after backfill: %v", err)
	}
	if migInbox.UnreadCount != 1 || migCount != 1 || len(migInbox.Items) != 1 || migInbox.Items[0].TaskID != "tsk_leg_human" {
		t.Fatalf("expected ONLY tsk_leg_human backfilled (excluding tsk_leg_spawn), inbox=%+v summaryCount=%d", migInbox, migCount)
	}
}
