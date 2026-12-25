package store_test

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

func openHumanNotifyStore(t *testing.T) *store.Store {
	t.Helper()
	ctx := t.Context()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "human_notify.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	now := time.Now().UnixMilli()
	for _, stmt := range []struct {
		sql  string
		args []any
	}{
		{
			`INSERT INTO projects (project_id, display_name, repo_identity, default_branch, mirror_bare_path, config_json, archived, updated_at) VALUES ('demo-app', 'demo-app', 'folder:demo-app', 'main', '', '{}', 0, ?)`,
			[]any{now},
		},
		{
			`INSERT INTO machines (machine_id, transport_mode, status, capabilities_json, resources_json, updated_at) VALUES ('hub-node', 'local_ws', 'online', '["primary-dev"]', '{}', ?)`,
			[]any{now},
		},
	} {
		if _, err := st.WriteDB().ExecContext(ctx, stmt.sql, stmt.args...); err != nil {
			t.Fatalf("seed project/machine: %v", err)
		}
	}
	return st
}

func TestHumanNotificationMigrationBackfillsHistoricalAck(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "legacy_human_notify.db")
	st1, err := store.Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	now := time.Now().UnixMilli()
	for _, stmt := range []struct {
		sql  string
		args []any
	}{
		{
			`INSERT INTO projects (project_id, display_name, repo_identity, default_branch, mirror_bare_path, config_json, archived, updated_at) VALUES ('demo-app', 'demo-app', 'folder:demo-app', 'main', '', '{}', 0, ?)`,
			[]any{now},
		},
		{
			`INSERT INTO machines (machine_id, transport_mode, status, capabilities_json, resources_json, updated_at) VALUES ('hub-node', 'local_ws', 'online', '["primary-dev"]', '{}', ?)`,
			[]any{now},
		},
		{
			`INSERT INTO tasks (task_id, project_id, title, goal, required_capability, preferred_adapter, state, created_by, created_at, updated_at) VALUES ('tsk_old', 'demo-app', 'Legacy Session', 'old goal', 'primary-dev', 'agy', 'in_review', 'human', ?, ?)`,
			[]any{now, now},
		},
		{
			`INSERT INTO human_participated_tasks (task_id, project_id, is_child, last_human_at, last_event_seq, last_summary, hebi8_ack_seq, active, human_subscribed, human_ack_seq, human_notify_seq, human_notify_kind, human_notify_summary) VALUES ('tsk_old', 'demo-app', 0, ?, 42, 'old finish', 0, 1, 1, 0, 42, 'completed', 'old finish')`,
			[]any{now},
		},
		{
			`DELETE FROM hub_settings WHERE key = 'human_notify_ack_backfill_v1'`,
			nil,
		},
	} {
		if _, err := st1.WriteDB().ExecContext(ctx, stmt.sql, stmt.args...); err != nil {
			t.Fatalf("seed legacy participated row: %v", err)
		}
	}
	_ = st1.Close()

	st2, err := store.Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("reopen db: %v", err)
	}
	defer st2.Close()

	task, err := st2.GetTask(ctx, "tsk_old")
	if err != nil {
		t.Fatalf("GetTask: %v", err)
	}
	if !task.HumanSubscribed {
		t.Fatalf("expected legacy task humanSubscribed=true")
	}
	if task.HumanUnread {
		t.Fatalf("expected legacy task humanUnread=false after backfill, got %+v", task)
	}
}

func TestHumanNotificationHighSignalFilteringAndCursorIsolation(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st := openHumanNotifyStore(t)

	created, err := st.CreateTask(ctx, store.CreateTaskParams{
		ProjectID:          "demo-app",
		Title:              "Signal Isolation Task",
		Goal:               "Implement feature",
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
	att := created.Attempt
	if !created.Task.HumanSubscribed || created.Task.HumanUnread {
		t.Fatalf("expected newly created human task subscribed=true unread=false, got %+v", created.Task)
	}

	now := time.Now().UnixMilli()
	// 1. Background noise (thought_batch, tool_call, usage, ordinary message_batch) MUST NOT advance human_notify_seq.
	if _, err := st.IngestOutboxBatch(ctx, "hub-node", "ri_1", protocol.AttemptOutboxBatchFrame{
		AttemptID:  att.AttemptID,
		LeaseToken: att.LeaseToken,
		Items: []protocol.OutboxItem{
			{
				OutboxSeq: 1,
				EventID:   "evt_noise_1",
				FrameType: protocol.OutboxFrameEvents,
				TS:        now + 1,
				Payload: map[string]any{
					"events": []any{
						map[string]any{
							"eventId":    "evt_thought_1",
							"kind":       string(protocol.EventACPThoughtBatch),
							"visibility": string(protocol.VisibilityRawACP),
							"actorKind":  string(protocol.ActorAgent),
							"actorId":    "agy",
							"payload":    map[string]any{"text": "thinking..."},
						},
						map[string]any{
							"eventId":    "evt_tool_1",
							"kind":       string(protocol.EventACPToolCall),
							"visibility": string(protocol.VisibilityRawACP),
							"actorKind":  string(protocol.ActorAgent),
							"actorId":    "agy",
							"payload":    map[string]any{"toolCallId": "tc_1", "name": "read_file"},
						},
						map[string]any{
							"eventId":    "evt_usage_1",
							"kind":       string(protocol.EventACPUsage),
							"visibility": string(protocol.VisibilityRawACP),
							"actorKind":  string(protocol.ActorAgent),
							"actorId":    "agy",
							"payload":    map[string]any{"used": 12000, "size": 200000},
						},
						map[string]any{
							"eventId":    "evt_plain_msg_1",
							"kind":       string(protocol.EventACPMessageBatch),
							"visibility": string(protocol.VisibilityRawACP),
							"actorKind":  string(protocol.ActorAgent),
							"actorId":    "agy",
							"payload":    map[string]any{"text": "streaming chunk without bus_say"},
						},
					},
				},
			},
		},
	}); err != nil {
		t.Fatalf("IngestOutboxBatch noise: %v", err)
	}
	afterNoise, err := st.GetTask(ctx, taskID)
	if err != nil {
		t.Fatalf("GetTask after noise: %v", err)
	}
	if afterNoise.HumanNotifySeq != 0 || afterNoise.HumanUnread {
		t.Fatalf("background ACP noise MUST NOT advance human_notify_seq: got %+v", afterNoise)
	}

	// 2. bus_say(to="user") -> kind="reply", humanUnread=true, emits EventTaskHumanNotifyUpdated.
	sayEv, notifyEv, err := st.RecordBusSayToUserWithReplyAndNotify(ctx, taskID, att.AttemptID, "agent:hub-node", "Mid-turn update for human", "", "idem-say-1", false)
	if err != nil {
		t.Fatalf("RecordBusSayToUserWithReplyAndNotify: %v", err)
	}
	if notifyEv == nil || notifyEv.Kind != protocol.EventTaskHumanNotifyUpdated {
		t.Fatalf("expected EventTaskHumanNotifyUpdated from bus_say, got %+v", notifyEv)
	}
	afterSay, err := st.GetTask(ctx, taskID)
	if err != nil {
		t.Fatalf("GetTask after bus_say: %v", err)
	}
	if !afterSay.HumanUnread || afterSay.HumanNotifySeq != sayEv.Seq || afterSay.HumanNotifyKind != "reply" {
		t.Fatalf("expected humanUnread=true kind=reply seq=%d, got %+v", sayEv.Seq, afterSay)
	}

	// 3. Approval requested (Codex elicitation) -> kind="action_required", humanUnread=true.
	if _, err := st.IngestOutboxBatch(ctx, "hub-node", "ri_1", protocol.AttemptOutboxBatchFrame{
		AttemptID:  att.AttemptID,
		LeaseToken: att.LeaseToken,
		Items: []protocol.OutboxItem{
			{
				OutboxSeq: 2,
				EventID:   "evt_elicit_1",
				FrameType: protocol.OutboxFrameApprovalRequest,
				TS:        now + 2,
				Payload: map[string]any{
					"approvalId":    "apr_elicit_1",
					"kind":          string(protocol.ApprovalACPElicitation),
					"actionName":    "Select database engine",
					"targetEnv":     "local",
					"payloadSha256": "sha_elicit_1",
					"resumeState":   string(protocol.ResumeStateRunning),
					"options": []map[string]any{
						{"id": "accept", "label": "Submit", "kind": "allow_once"},
						{"id": "decline", "label": "Decline", "kind": "reject_once"},
					},
				},
			},
		},
	}); err != nil {
		t.Fatalf("IngestOutboxBatch approval: %v", err)
	}
	afterApr, err := st.GetTask(ctx, taskID)
	if err != nil {
		t.Fatalf("GetTask after approval: %v", err)
	}
	if !afterApr.HumanUnread || afterApr.HumanNotifyKind != "action_required" || afterApr.HumanNotifySeq <= sayEv.Seq {
		t.Fatalf("expected action_required unread after approval.requested, got %+v", afterApr)
	}

	// 4. Hebi8 AI acknowledging its inbox MUST NOT clear human_ack_seq or humanUnread!
	if _, err := st.AckHebi8Inbox(ctx, protocol.Hebi8InboxAckRequest{All: true}); err != nil {
		t.Fatalf("AckHebi8Inbox: %v", err)
	}
	afterHebi8Ack, err := st.GetTask(ctx, taskID)
	if err != nil {
		t.Fatalf("GetTask after hebi8 ack: %v", err)
	}
	if !afterHebi8Ack.HumanUnread {
		t.Fatalf("Hebi8 AI inbox ack MUST NOT clear humanUnread: got %+v", afterHebi8Ack)
	}

	// 5. Human deciding the approval advances human_ack_seq to their decision event seq (no self-unread!).
	apList, err := st.ListApprovals(ctx, protocol.ApprovalPending)
	if err != nil || len(apList) == 0 {
		t.Fatalf("ListApprovals: len=%d err=%v", len(apList), err)
	}
	if _, err := st.DecideApproval(ctx, store.DecideApprovalParams{
		ApprovalID:            "apr_elicit_1",
		ExpectedAttemptID:     att.AttemptID,
		ExpectedPayloadSHA256: apList[0].PayloadSHA256,
		OptionID:              "accept",
		DecidedBy:             protocol.ApprovalDecidedByHuman,
		ActorID:               "human",
	}); err != nil {
		t.Fatalf("DecideApproval: %v", err)
	}
	afterDecide, err := st.GetTask(ctx, taskID)
	if err != nil {
		t.Fatalf("GetTask after decide: %v", err)
	}
	if afterDecide.HumanUnread {
		t.Fatalf("human deciding approval should clear prior unread via self-ack, got %+v", afterDecide)
	}

	// 6. Finishing a turn whose final reply was bus_say (no new formal Response card after Say)
	//    MUST NOT fire a duplicate "completed" human notification.
	if _, err := st.IngestOutboxBatch(ctx, "hub-node", "ri_1", protocol.AttemptOutboxBatchFrame{
		AttemptID:  att.AttemptID,
		LeaseToken: att.LeaseToken,
		Items: []protocol.OutboxItem{
			{
				OutboxSeq: 3,
				EventID:   "evt_fin_say_only",
				FrameType: protocol.OutboxFrameState,
				TS:        now + 3,
				Payload: map[string]any{
					"state":      string(protocol.AttemptSucceeded),
					"stopReason": "end_turn",
				},
			},
		},
	}); err != nil {
		t.Fatalf("IngestOutboxBatch finished say-only: %v", err)
	}
	afterSayOnlyFin, err := st.GetTask(ctx, taskID)
	if err != nil {
		t.Fatalf("GetTask after say-only finish: %v", err)
	}
	if afterSayOnlyFin.HumanUnread {
		t.Fatalf("bus_say-concluded turn MUST NOT fire duplicate completed notification, got %+v", afterSayOnlyFin)
	}

	// 7. A tool-only attempt with zero user-visible prose MUST NOT fire a "completed" notification.
	subToolOnly, err := st.SubmitFollowupAtomic(ctx, store.SubmitFollowupParams{
		TaskID:    taskID,
		Body:      "Run quiet check",
		Mode:      protocol.FollowupModeQueue,
		MachineID: "hub-node",
		Isolation: protocol.IsolationInPlace,
		ActorKind: protocol.ActorHuman,
		ActorID:   "human",
	})
	if err != nil {
		t.Fatalf("SubmitFollowupAtomic tool-only: %v", err)
	}
	if _, err := st.IngestOutboxBatch(ctx, "hub-node", "ri_1", protocol.AttemptOutboxBatchFrame{
		AttemptID:  subToolOnly.Attempt.AttemptID,
		LeaseToken: subToolOnly.Attempt.LeaseToken,
		Items: []protocol.OutboxItem{
			{
				OutboxSeq: 1,
				EventID:   "evt_tool_only_call",
				FrameType: protocol.OutboxFrameEvents,
				TS:        now + 4,
				Payload: map[string]any{
					"events": []any{
						map[string]any{
							"eventId":    "evt_tc_only",
							"kind":       string(protocol.EventACPToolCall),
							"visibility": string(protocol.VisibilityRawACP),
							"actorKind":  string(protocol.ActorAgent),
							"actorId":    "agy",
							"payload":    map[string]any{"toolCallId": "tc_only", "name": "run_command"},
						},
					},
				},
			},
			{
				OutboxSeq: 2,
				EventID:   "evt_tool_only_fin",
				FrameType: protocol.OutboxFrameState,
				TS:        now + 5,
				Payload:   map[string]any{"state": string(protocol.AttemptSucceeded), "stopReason": "end_turn"},
			},
		},
	}); err != nil {
		t.Fatalf("IngestOutboxBatch tool-only: %v", err)
	}
	afterToolOnly, err := st.GetTask(ctx, taskID)
	if err != nil {
		t.Fatalf("GetTask after tool-only: %v", err)
	}
	if afterToolOnly.HumanUnread {
		t.Fatalf("tool-only attempt without visible prose MUST NOT advance humanUnread, got %+v", afterToolOnly)
	}

	// 8. Standalone formal Response card + AttemptSucceeded -> kind="completed", humanUnread=true, summary from Response text.
	subResp, err := st.SubmitFollowupAtomic(ctx, store.SubmitFollowupParams{
		TaskID:    taskID,
		Body:      "Write full summary report",
		Mode:      protocol.FollowupModeQueue,
		MachineID: "hub-node",
		Isolation: protocol.IsolationInPlace,
		ActorKind: protocol.ActorHuman,
		ActorID:   "human",
	})
	if err != nil {
		t.Fatalf("SubmitFollowupAtomic response: %v", err)
	}
	if _, err := st.IngestOutboxBatch(ctx, "hub-node", "ri_1", protocol.AttemptOutboxBatchFrame{
		AttemptID:  subResp.Attempt.AttemptID,
		LeaseToken: subResp.Attempt.LeaseToken,
		Items: []protocol.OutboxItem{
			{
				OutboxSeq: 1,
				EventID:   "evt_formal_resp_msg",
				FrameType: protocol.OutboxFrameEvents,
				TS:        now + 6,
				Payload: map[string]any{
					"events": []any{
						map[string]any{
							"eventId":    "evt_resp_1",
							"kind":       string(protocol.EventACPMessageBatch),
							"visibility": string(protocol.VisibilityRawACP),
							"actorKind":  string(protocol.ActorAgent),
							"actorId":    "agy",
							"payload":    map[string]any{"text": "Migration benchmark passed across all tables.", "phase": string(protocol.PhaseFinalAnswer)},
						},
					},
				},
			},
			{
				OutboxSeq: 2,
				EventID:   "evt_fin_1",
				FrameType: protocol.OutboxFrameState,
				TS:        now + 7,
				Payload: map[string]any{
					"state":      string(protocol.AttemptSucceeded),
					"stopReason": "end_turn",
				},
			},
		},
	}); err != nil {
		t.Fatalf("IngestOutboxBatch finished formal response: %v", err)
	}
	afterFin, err := st.GetTask(ctx, taskID)
	if err != nil {
		t.Fatalf("GetTask after finish: %v", err)
	}
	if !afterFin.HumanUnread || afterFin.HumanNotifyKind != "completed" || afterFin.HumanNotifySummary != "Migration benchmark passed across all tables." {
		t.Fatalf("expected humanUnread=true kind=completed with formal response summary, got %+v", afterFin)
	}

	// 9. Human ack clears humanUnread WITHOUT advancing hebi8_ack_seq!
	ackRes, ackEv, err := st.AckTaskHumanNotify(ctx, taskID, 0, "human")
	if err != nil {
		t.Fatalf("AckTaskHumanNotify: %v", err)
	}
	if ackRes.HumanUnread || ackEv == nil || ackEv.Kind != protocol.EventTaskHumanNotifyUpdated {
		t.Fatalf("expected human ack to clear unread and emit event: res=%+v ev=%+v", ackRes, ackEv)
	}
	hebi8Inbox, err := st.ListHebi8Inbox(ctx, true)
	if err != nil {
		t.Fatalf("ListHebi8Inbox: %v", err)
	}
	if hebi8Inbox.UnreadCount == 0 {
		t.Fatalf("human ack MUST NOT clear Hebi8 AI inbox unread count")
	}

	// 10. Attempt failure / lease expiry / undispatched failure MUST NOT trigger human system notification.
	subFail, err := st.SubmitFollowupAtomic(ctx, store.SubmitFollowupParams{
		TaskID:    taskID,
		Body:      "Trigger failure",
		Mode:      protocol.FollowupModeQueue,
		MachineID: "hub-node",
		Isolation: protocol.IsolationInPlace,
		ActorKind: protocol.ActorHuman,
		ActorID:   "human",
	})
	if err != nil {
		t.Fatalf("SubmitFollowupAtomic fail: %v", err)
	}
	if _, err := st.FailUndispatchedAttempt(ctx, subFail.Attempt.AttemptID, "ERR_PREPARE", "missing worktree"); err != nil {
		t.Fatalf("FailUndispatchedAttempt: %v", err)
	}
	afterUndispFail, _ := st.GetTask(ctx, taskID)
	if afterUndispFail.HumanUnread {
		t.Fatalf("FailUndispatchedAttempt MUST NOT advance humanUnread, got %+v", afterUndispFail)
	}

	subExpire, err := st.SubmitFollowupAtomic(ctx, store.SubmitFollowupParams{
		TaskID:    taskID,
		Body:      "Trigger lease expiry",
		Mode:      protocol.FollowupModeQueue,
		MachineID: "hub-node",
		Isolation: protocol.IsolationInPlace,
		ActorKind: protocol.ActorHuman,
		ActorID:   "human",
	})
	if err != nil {
		t.Fatalf("SubmitFollowupAtomic expire: %v", err)
	}
	if err := st.UpdateAttemptLeaseExpiry(ctx, subExpire.Attempt.AttemptID, now-1000); err != nil {
		t.Fatalf("UpdateAttemptLeaseExpiry: %v", err)
	}
	if _, _, err := st.ScanExpiredAttempts(ctx, now+10); err != nil {
		t.Fatalf("ScanExpiredAttempts: %v", err)
	}
	afterExpire, _ := st.GetTask(ctx, taskID)
	if afterExpire.HumanUnread {
		t.Fatalf("lease expiry MUST NOT advance humanUnread, got %+v", afterExpire)
	}
}

func TestHumanNotificationManualMuteSurvivesInteractionsAndManualSubscribe(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st := openHumanNotifyStore(t)

	created, err := st.CreateTask(ctx, store.CreateTaskParams{
		ProjectID:          "demo-app",
		Title:              "Mute Stability Task",
		Goal:               "Initial run",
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
	att1 := created.Attempt

	// Manually mute the task.
	subRes, _, err := st.SetTaskHumanSubscription(ctx, taskID, false, "human")
	if err != nil {
		t.Fatalf("SetTaskHumanSubscription(false): %v", err)
	}
	if subRes.HumanSubscribed || subRes.HumanUnread {
		t.Fatalf("expected muted state, got %+v", subRes)
	}

	// Finish attempt 1 -> muted task MUST NOT light humanUnread.
	now := time.Now().UnixMilli()
	if _, err := st.IngestOutboxBatch(ctx, "hub-node", "ri_1", protocol.AttemptOutboxBatchFrame{
		AttemptID:  att1.AttemptID,
		LeaseToken: att1.LeaseToken,
		Items: []protocol.OutboxItem{
			{
				OutboxSeq: 1,
				EventID:   "evt_mute_fin_1",
				FrameType: protocol.OutboxFrameState,
				TS:        now + 1,
				Payload:   map[string]any{"state": string(protocol.AttemptSucceeded), "stopReason": "end_turn"},
			},
		},
	}); err != nil {
		t.Fatalf("finish att1: %v", err)
	}
	afterFin, _ := st.GetTask(ctx, taskID)
	if afterFin.HumanSubscribed || afterFin.HumanUnread {
		t.Fatalf("muted task must stay muted and unread=false after finish: %+v", afterFin)
	}

	// Regular human followup MUST NOT flip human_subscribed back to true!
	sub2, err := st.SubmitFollowupAtomic(ctx, store.SubmitFollowupParams{
		TaskID:    taskID,
		Body:      "Follow up while muted",
		Mode:      protocol.FollowupModeQueue,
		MachineID: "hub-node",
		Isolation: protocol.IsolationInPlace,
		ActorKind: protocol.ActorHuman,
		ActorID:   "human",
	})
	if err != nil {
		t.Fatalf("SubmitFollowupAtomic: %v", err)
	}
	if sub2.Task.HumanSubscribed {
		t.Fatalf("regular human followup MUST NOT re-enable manually muted subscription: %+v", sub2.Task)
	}

	// Background agent-spawned child starts unsubscribed; manual subscribe enrolls it cleanly with ack == notify.
	childRes, err := st.CreateTask(ctx, store.CreateTaskParams{
		ProjectID:          "demo-app",
		ParentTaskID:       taskID,
		Title:              "Background Child",
		Goal:               "Run checks",
		RequiredCapability: "primary-dev",
		Adapter:            protocol.AdapterAgy,
		CreatedBy:          protocol.TaskCreatedByHuman,
		MachineID:          "hub-node",
		Isolation:          protocol.IsolationInPlace,
		CreateAttempt:      true,
		ActorKind:          protocol.ActorAgent,
		ActorID:            "agent",
	})
	if err != nil {
		t.Fatalf("CreateTask child: %v", err)
	}
	childID := childRes.Task.TaskID
	if childRes.Task.HumanSubscribed {
		t.Fatalf("agent-spawned background child should not start subscribed: %+v", childRes.Task)
	}

	enrRes, _, err := st.SetTaskHumanSubscription(ctx, childID, true, "human")
	if err != nil {
		t.Fatalf("SetTaskHumanSubscription child true: %v", err)
	}
	if !enrRes.HumanSubscribed || enrRes.HumanUnread || enrRes.HumanAckSeq != enrRes.HumanNotifySeq {
		t.Fatalf("expected clean manual subscribe on unenrolled child: %+v", enrRes)
	}

	// Subsequent failure on subscribed child MUST NOT light humanUnread (failed status stays on StatusMark/inbox).
	if _, err := st.IngestOutboxBatch(ctx, "hub-node", "ri_1", protocol.AttemptOutboxBatchFrame{
		AttemptID:  childRes.Attempt.AttemptID,
		LeaseToken: childRes.Attempt.LeaseToken,
		Items: []protocol.OutboxItem{
			{
				OutboxSeq: 1,
				EventID:   "evt_child_fail",
				FrameType: protocol.OutboxFrameState,
				TS:        now + 5,
				Payload:   map[string]any{"state": string(protocol.AttemptFailed), "errorDetail": "build failed"},
			},
		},
	}); err != nil {
		t.Fatalf("fail child attempt: %v", err)
	}
	children, err := st.ListChildTasks(ctx, taskID, false)
	if err != nil {
		t.Fatalf("ListChildTasks: %v", err)
	}
	if len(children) != 1 || !children[0].HumanSubscribed || children[0].HumanUnread {
		t.Fatalf("failed attempt MUST NOT light humanUnread on subscribed child, got %+v", children)
	}

	// Visible Say on subscribed child lights humanUnread and projects through ListChildTasks.
	if _, _, err := st.RecordBusSayToUserWithReplyAndNotify(ctx, childID, childRes.Attempt.AttemptID, "agent:hub-node", "Recovered and ready for review", "", "idem-child-say-1", false); err != nil {
		t.Fatalf("child bus_say: %v", err)
	}
	children, err = st.ListChildTasks(ctx, taskID, false)
	if err != nil {
		t.Fatalf("ListChildTasks after child say: %v", err)
	}
	if len(children) != 1 || !children[0].HumanSubscribed || !children[0].HumanUnread || children[0].HumanNotifyKind != "reply" {
		t.Fatalf("expected subscribed unread reply child projection, got %+v", children)
	}
}

func TestDelayedInTurnDrainPreservesUnreadReplyAndBoardPostClearsAndEmitsSync(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st := openHumanNotifyStore(t)

	created, err := st.CreateTask(ctx, store.CreateTaskParams{
		ProjectID:          "demo-app",
		Title:              "Delayed Inject And Board Sync",
		Goal:               "Run long task",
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
	att := created.Attempt

	// 1. Human submits an in-turn inject input while attempt is active, then leaves.
	if _, err := st.SubmitFollowupAtomic(ctx, store.SubmitFollowupParams{
		TaskID:    taskID,
		Body:      "Please also check metrics",
		Mode:      protocol.FollowupModeInject,
		MachineID: "hub-node",
		Isolation: protocol.IsolationInPlace,
		ActorKind: protocol.ActorHuman,
		ActorID:   "human",
	}); err != nil {
		t.Fatalf("SubmitFollowupAtomic inject: %v", err)
	}

	// 2. Agent sends bus_say(to="user") BEFORE Runner drains the queued inject input.
	sayEv, _, err := st.RecordBusSayToUserWithReplyAndNotify(ctx, taskID, att.AttemptID, "agent:hub-node", "Early reply before drain", "", "idem-early-1", false)
	if err != nil {
		t.Fatalf("bus_say: %v", err)
	}

	// 3. Runner drains the previously queued human input later at a higher seq -> MUST NOT swallow the unread bus_say!
	drained, _, _, err := st.DrainInTurnHumanInputs(ctx, taskID, att.AttemptID, "hook", 64<<10)
	if err != nil || len(drained) != 1 {
		t.Fatalf("DrainInTurnHumanInputs: drained=%+v err=%v", drained, err)
	}
	afterDrain, err := st.GetTask(ctx, taskID)
	if err != nil {
		t.Fatalf("GetTask after drain: %v", err)
	}
	if !afterDrain.HumanUnread || afterDrain.HumanNotifySeq != sayEv.Seq {
		t.Fatalf("delayed in-turn drain MUST NOT clear unread reply sent after submission: %+v", afterDrain)
	}

	// 4. Human posts a normal board message -> self-ack clears unread AND records EventTaskHumanNotifyUpdated for other clients.
	beforeBoardSeq, err := st.MaxEventSeq(ctx)
	if err != nil {
		t.Fatalf("MaxEventSeq: %v", err)
	}
	if _, _, err := st.PostBoardMessage(ctx, taskID, "human", "", "Saw the update on board", "board-sync-1"); err != nil {
		t.Fatalf("PostBoardMessage: %v", err)
	}
	afterBoard, err := st.GetTask(ctx, taskID)
	if err != nil {
		t.Fatalf("GetTask after board post: %v", err)
	}
	if afterBoard.HumanUnread {
		t.Fatalf("board post self-ack should clear humanUnread, got %+v", afterBoard)
	}
	evs, err := st.ListEventsPage(ctx, beforeBoardSeq, 0, 20)
	if err != nil {
		t.Fatalf("ListEventsPage: %v", err)
	}
	foundSyncEv := false
	for _, ev := range evs {
		if ev.Kind == protocol.EventTaskHumanNotifyUpdated && ev.Payload["taskId"] == taskID {
			if unread, _ := ev.Payload["humanUnread"].(bool); !unread {
				foundSyncEv = true
			}
		}
	}
	if !foundSyncEv {
		t.Fatalf("expected board post self-ack to emit EventTaskHumanNotifyUpdated(humanUnread=false), got events=%+v", evs)
	}
}
