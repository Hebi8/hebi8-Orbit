package store_test

import (
	"testing"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

func TestSubscribedWakeupSilentSuppressionAndSelectiveNotifications(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st := openHumanNotifyStore(t)
	now := time.Now().UnixMilli()

	// 1. Human creates task (auto-subscribed, unread=false) and completes Turn 1, then acks.
	created, err := st.CreateTask(ctx, store.CreateTaskParams{
		ProjectID:          "demo-app",
		Title:              "Watched CI Session",
		Goal:               "Monitor build pipeline",
		RequiredCapability: "primary-dev",
		Adapter:            protocol.AdapterAgy,
		CreatedBy:          protocol.TaskCreatedByHuman,
		MachineID:          "hub-node",
		Isolation:          protocol.IsolationInPlace,
		CreateAttempt:      true,
		ActorKind:          protocol.ActorHuman,
		ActorID:            "human",
	})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	taskID := created.Task.TaskID
	if created.Attempt.TurnPresenceMode != protocol.TurnPresenceHumanPresent {
		t.Fatalf("expected human_present on Turn 1, got %q", created.Attempt.TurnPresenceMode)
	}
	if _, err := st.IngestOutboxBatch(ctx, "hub-node", "ri_1", protocol.AttemptOutboxBatchFrame{
		AttemptID:  created.Attempt.AttemptID,
		LeaseToken: created.Attempt.LeaseToken,
		Items: []protocol.OutboxItem{{
			OutboxSeq: 1,
			EventID:   "evt_sw_t1_fin",
			FrameType: protocol.OutboxFrameState,
			TS:        now + 1,
			Payload:   map[string]any{"state": string(protocol.AttemptSucceeded), "stopReason": "end_turn"},
		}},
	}); err != nil {
		t.Fatalf("finish Turn 1: %v", err)
	}
	if _, _, err := st.AckTaskHumanNotify(ctx, taskID, 0, "human"); err != nil {
		t.Fatalf("AckTaskHumanNotify: %v", err)
	}
	if _, err := st.AckHebi8Inbox(ctx, protocol.Hebi8InboxAckRequest{All: true}); err != nil {
		t.Fatalf("AckHebi8Inbox: %v", err)
	}
	baselineTask, err := st.GetTask(ctx, taskID)
	if err != nil {
		t.Fatalf("GetTask baseline: %v", err)
	}
	if baselineTask.HumanUnread {
		t.Fatalf("expected clean baseline humanUnread=false, got %+v", baselineTask)
	}

	// 2. Silent subscribed_wakeup check (timer wakeup, 0 bus_say, 0 human input, Done. silent close token).
	// MUST lock turn_presence_mode=subscribed_wakeup, omit replyEventId, MUST NOT advance human_notify_seq / humanUnread,
	// and MUST NOT dirty Hebi8 unread inbox.
	_, attSilent, _, err := st.CreateNextAttempt(ctx, store.CreateNextAttemptParams{
		TaskID:      taskID,
		MachineID:   "hub-node",
		Adapter:     protocol.AdapterAgy,
		TriggerKind: protocol.TriggerFollowup,
		Prompt:      "[Bus Wakeup · timer]\nCheck CI queue",
		TriggerPayload: map[string]any{
			"busWakeReason":   "timer",
			"busWakeTicketId": "wt_silent_1",
		},
		ActorKind: protocol.ActorSystem,
		ActorID:   "bus:timer",
	})
	if err != nil {
		t.Fatalf("CreateNextAttempt silent: %v", err)
	}
	if attSilent.TurnPresenceMode != protocol.TurnPresenceSubscribedWakeup {
		t.Fatalf("expected subscribed_wakeup on Turn 2, got %q", attSilent.TurnPresenceMode)
	}
	if _, err := st.IngestOutboxBatch(ctx, "hub-node", "ri_1", protocol.AttemptOutboxBatchFrame{
		AttemptID:  attSilent.AttemptID,
		LeaseToken: attSilent.LeaseToken,
		Items: []protocol.OutboxItem{
			{
				OutboxSeq: 1,
				EventID:   "evt_sw_t2_msg",
				FrameType: protocol.OutboxFrameEvents,
				TS:        now + 10,
				Payload: map[string]any{
					"events": []any{
						map[string]any{
							"eventId":    "evt_sw_t2_epilogue",
							"kind":       string(protocol.EventACPMessageBatch),
							"visibility": string(protocol.VisibilityRawACP),
							"actorKind":  string(protocol.ActorAgent),
							"actorId":    "agy",
							"payload":    map[string]any{"text": "Done."},
						},
					},
				},
			},
			{
				OutboxSeq: 2,
				EventID:   "evt_sw_t2_fin",
				FrameType: protocol.OutboxFrameState,
				TS:        now + 11,
				Payload:   map[string]any{"state": string(protocol.AttemptSucceeded), "stopReason": "end_turn"},
			},
		},
	}); err != nil {
		t.Fatalf("finish Turn 2 silent: %v", err)
	}
	afterSilent, err := st.GetTask(ctx, taskID)
	if err != nil {
		t.Fatalf("GetTask after silent: %v", err)
	}
	if afterSilent.HumanUnread || afterSilent.HumanNotifySeq != baselineTask.HumanNotifySeq {
		t.Fatalf("silent subscribed_wakeup MUST NOT advance human notify watermark: before=%+v after=%+v", baselineTask, afterSilent)
	}
	hebi8AfterSilent, err := st.ListHebi8Inbox(ctx, true)
	if err != nil {
		t.Fatalf("ListHebi8Inbox after silent: %v", err)
	}
	if hebi8AfterSilent.UnreadCount != 0 {
		t.Fatalf("silent subscribed_wakeup MUST NOT dirty Hebi8 unread inbox, got unread=%d", hebi8AfterSilent.UnreadCount)
	}
	if readSt, err := st.GetTaskHumanReadStatus(ctx, taskID); err != nil || readSt != "" {
		t.Fatalf("silent subscribed_wakeup with Done. must not produce unread replies, got %q err=%v", readSt, err)
	}
	tlAfterSilent, err := st.GetTaskTimeline(ctx, taskID, 0, false)
	if err != nil {
		t.Fatalf("GetTaskTimeline after silent: %v", err)
	}
	if rid := tlAfterSilent.ReplyEventIDs[attSilent.AttemptID]; rid != "" {
		t.Fatalf("silent subscribed_wakeup must omit replyEventId, got %q", rid)
	}

	// 2b. subscribed_wakeup WITH substantive Markdown prose (0 bus_say, 0 human input):
	// MUST NOT be treated as a silent check -> persists replyEventId, notifies human, and counts in GetTaskHumanReadStatus.
	_, attProse, _, err := st.CreateNextAttempt(ctx, store.CreateNextAttemptParams{
		TaskID:      taskID,
		MachineID:   "hub-node",
		Adapter:     protocol.AdapterAgy,
		TriggerKind: protocol.TriggerFollowup,
		Prompt:      "[Bus Wakeup · child_result]\nWorker report ready",
		TriggerPayload: map[string]any{
			"busWakeReason":   "child_result",
			"busWakeTicketId": "wt_prose_1",
		},
		ActorKind: protocol.ActorSystem,
		ActorID:   "bus:child",
	})
	if err != nil {
		t.Fatalf("CreateNextAttempt prose: %v", err)
	}
	if _, err := st.IngestOutboxBatch(ctx, "hub-node", "ri_1", protocol.AttemptOutboxBatchFrame{
		AttemptID:  attProse.AttemptID,
		LeaseToken: attProse.LeaseToken,
		Items: []protocol.OutboxItem{
			{
				OutboxSeq: 1,
				EventID:   "evt_sw_t2b_msg",
				FrameType: protocol.OutboxFrameEvents,
				TS:        now + 14,
				Payload: map[string]any{
					"events": []any{
						map[string]any{
							"eventId":    "evt_sw_t2b_report",
							"kind":       string(protocol.EventACPMessageBatch),
							"visibility": string(protocol.VisibilityRawACP),
							"actorKind":  string(protocol.ActorAgent),
							"actorId":    "agy",
							"payload":    map[string]any{"text": "## Investigation Summary\nRoot cause isolated and verified."},
						},
					},
				},
			},
			{
				OutboxSeq: 2,
				EventID:   "evt_sw_t2b_fin",
				FrameType: protocol.OutboxFrameState,
				TS:        now + 15,
				Payload:   map[string]any{"state": string(protocol.AttemptSucceeded), "stopReason": "end_turn"},
			},
		},
	}); err != nil {
		t.Fatalf("finish Turn 2b prose: %v", err)
	}
	afterProse, err := st.GetTask(ctx, taskID)
	if err != nil {
		t.Fatalf("GetTask after prose: %v", err)
	}
	if !afterProse.HumanUnread || afterProse.HumanNotifyKind != "completed" {
		t.Fatalf("substantive prose subscribed_wakeup must mark humanUnread with kind=completed, got %+v", afterProse)
	}
	tlAfterProse, err := st.GetTaskTimelineWithOptions(ctx, taskID, store.TimelineOptions{InlineRecentRaw: true})
	if err != nil {
		t.Fatalf("GetTaskTimelineWithOptions after prose: %v", err)
	}
	if got := tlAfterProse.ReplyEventIDs[attProse.AttemptID]; got != "evt_sw_t2b_report" {
		t.Fatalf("expected replyEventId=evt_sw_t2b_report for prose subscribed_wakeup, got %q", got)
	}
	if readSt, err := st.GetTaskHumanReadStatus(ctx, taskID); err != nil || readSt != "unread:1" {
		t.Fatalf("expected substantive prose subscribed_wakeup to report unread:1, got %q err=%v", readSt, err)
	}
	if _, _, err := st.AckTaskHumanNotify(ctx, taskID, 0, "human"); err != nil {
		t.Fatalf("AckTaskHumanNotify after prose: %v", err)
	}

	// 3. subscribed_wakeup WITH bus_say(to="user", end=true): notifies kind="reply" immediately,
	// and AttemptSucceeded MUST NOT overwrite "reply" with "completed".
	_, attSayEnd, _, err := st.CreateNextAttempt(ctx, store.CreateNextAttemptParams{
		TaskID:      taskID,
		MachineID:   "hub-node",
		Adapter:     protocol.AdapterAgy,
		TriggerKind: protocol.TriggerFollowup,
		Prompt:      "[Bus Wakeup · feed_alert]\nCI succeeded",
		TriggerPayload: map[string]any{
			"busWakeReason":   "feed_alert",
			"busWakeTicketId": "wt_say_end_1",
		},
		ActorKind: protocol.ActorSystem,
		ActorID:   "bus:feed",
	})
	if err != nil {
		t.Fatalf("CreateNextAttempt say_end: %v", err)
	}
	sayEv, notifyEv, err := st.RecordBusSayToUserWithReplyAndNotify(ctx, taskID, attSayEnd.AttemptID, "agent:hub-node", "CI passed on master", "", "idem-sw-say-1", true)
	if err != nil || notifyEv == nil {
		t.Fatalf("RecordBusSayToUserWithReplyAndNotify: ev=%+v notify=%+v err=%v", sayEv, notifyEv, err)
	}
	if _, err := st.IngestOutboxBatch(ctx, "hub-node", "ri_1", protocol.AttemptOutboxBatchFrame{
		AttemptID:  attSayEnd.AttemptID,
		LeaseToken: attSayEnd.LeaseToken,
		Items: []protocol.OutboxItem{{
			OutboxSeq: 1,
			EventID:   "evt_sw_t3_fin",
			FrameType: protocol.OutboxFrameState,
			TS:        now + 20,
			Payload:   map[string]any{"state": string(protocol.AttemptSucceeded), "stopReason": "end_turn"},
		}},
	}); err != nil {
		t.Fatalf("finish Turn 3 say_end: %v", err)
	}
	afterSayEnd, err := st.GetTask(ctx, taskID)
	if err != nil {
		t.Fatalf("GetTask after say_end: %v", err)
	}
	if !afterSayEnd.HumanUnread || afterSayEnd.HumanNotifyKind != "reply" || afterSayEnd.HumanNotifySeq != sayEv.Seq {
		t.Fatalf("expected kind=reply preserved without completed overwrite: got %+v (saySeq=%d)", afterSayEnd, sayEv.Seq)
	}
	if _, _, err := st.AckTaskHumanNotify(ctx, taskID, 0, "human"); err != nil {
		t.Fatalf("AckTaskHumanNotify after say_end: %v", err)
	}

	// 4. subscribed_wakeup WITH approval.requested -> immediate action_required;
	//    AttemptFailed transitions task to failed without advancing humanUnread (no visible Say/Response/pending approval).
	_, attFail, _, err := st.CreateNextAttempt(ctx, store.CreateNextAttemptParams{
		TaskID:      taskID,
		MachineID:   "hub-node",
		Adapter:     protocol.AdapterAgy,
		TriggerKind: protocol.TriggerFollowup,
		Prompt:      "[Bus Wakeup · timer]\nDeploy check",
		TriggerPayload: map[string]any{
			"busWakeReason":   "timer",
			"busWakeTicketId": "wt_fail_1",
		},
		ActorKind: protocol.ActorSystem,
		ActorID:   "bus:timer",
	})
	if err != nil {
		t.Fatalf("CreateNextAttempt fail: %v", err)
	}
	if _, err := st.IngestOutboxBatch(ctx, "hub-node", "ri_1", protocol.AttemptOutboxBatchFrame{
		AttemptID:  attFail.AttemptID,
		LeaseToken: attFail.LeaseToken,
		Items: []protocol.OutboxItem{{
			OutboxSeq: 1,
			EventID:   "evt_sw_t4_apr",
			FrameType: protocol.OutboxFrameApprovalRequest,
			TS:        now + 30,
			Payload: map[string]any{
				"approvalId":    "apr_sw_1",
				"kind":          string(protocol.ApprovalACPToolPermission),
				"actionName":    "Run release script",
				"targetEnv":     "local",
				"payloadSha256": "sha_sw_1",
				"resumeState":   string(protocol.ResumeStateRunning),
				"options": []map[string]any{
					{"id": "allow", "label": "Allow", "kind": "allow_once"},
				},
			},
		}},
	}); err != nil {
		t.Fatalf("approval on subscribed_wakeup: %v", err)
	}
	afterApr, _ := st.GetTask(ctx, taskID)
	if !afterApr.HumanUnread || afterApr.HumanNotifyKind != "action_required" {
		t.Fatalf("approval on subscribed_wakeup must notify immediately: got %+v", afterApr)
	}
	if _, _, err := st.AckTaskHumanNotify(ctx, taskID, 0, "human"); err != nil {
		t.Fatalf("AckTaskHumanNotify after apr: %v", err)
	}
	if _, err := st.IngestOutboxBatch(ctx, "hub-node", "ri_1", protocol.AttemptOutboxBatchFrame{
		AttemptID:  attFail.AttemptID,
		LeaseToken: attFail.LeaseToken,
		Items: []protocol.OutboxItem{{
			OutboxSeq: 2,
			EventID:   "evt_sw_t4_fail",
			FrameType: protocol.OutboxFrameState,
			TS:        now + 31,
			Payload:   map[string]any{"state": string(protocol.AttemptFailed), "errorDetail": "runner crashed"},
		}},
	}); err != nil {
		t.Fatalf("fail subscribed_wakeup: %v", err)
	}
	afterFail, _ := st.GetTask(ctx, taskID)
	if afterFail.State != protocol.TaskStateFailed || afterFail.HumanUnread {
		t.Fatalf("failure on subscribed_wakeup should set failed state without pushing humanUnread: got %+v", afterFail)
	}

	// 5. Toggling human_subscribed=false afterwards MUST NOT mutate persisted historical turn_presence_mode!
	if _, _, err := st.SetTaskHumanSubscription(ctx, taskID, false, "human"); err != nil {
		t.Fatalf("mute task: %v", err)
	}
	tl, err := st.GetTaskTimeline(ctx, taskID, 0, false)
	if err != nil {
		t.Fatalf("GetTaskTimeline: %v", err)
	}
	if len(tl.Attempts) != 5 {
		t.Fatalf("expected 5 attempts, got %d", len(tl.Attempts))
	}
	if tl.Attempts[0].TurnPresenceMode != protocol.TurnPresenceHumanPresent ||
		tl.Attempts[1].TurnPresenceMode != protocol.TurnPresenceSubscribedWakeup ||
		tl.Attempts[2].TurnPresenceMode != protocol.TurnPresenceSubscribedWakeup ||
		tl.Attempts[3].TurnPresenceMode != protocol.TurnPresenceSubscribedWakeup ||
		tl.Attempts[4].TurnPresenceMode != protocol.TurnPresenceSubscribedWakeup {
		t.Fatalf("historical turnPresenceMode mutated after toggling subscription: %+v", []string{
			tl.Attempts[0].TurnPresenceMode, tl.Attempts[1].TurnPresenceMode,
			tl.Attempts[2].TurnPresenceMode, tl.Attempts[3].TurnPresenceMode,
			tl.Attempts[4].TurnPresenceMode,
		})
	}
}
