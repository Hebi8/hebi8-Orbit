package store_test

import (
	"path/filepath"
	"strings"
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

func TestDelayedInTurnDrainPreservesUnreadReply(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st := openHumanNotifyStore(t)

	created, err := st.CreateTask(ctx, store.CreateTaskParams{
		ProjectID:          "demo-app",
		Title:              "Delayed Inject Unread Guard",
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
}

func TestExpiredOrCancelledApprovalRevokesStaleActionRequiredAndPreservesPriorUnreadProse(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st := openHumanNotifyStore(t)
	now := time.Now().UnixMilli()

	// Case A: Subscribed task with NO prior unread prose requests an approval, then RPC-cancels it
	// and finishes without prose -> action_required MUST be revoked and EventTaskHumanNotifyUpdated(unread=false) emitted.
	crA, err := st.CreateTask(ctx, store.CreateTaskParams{
		ProjectID: "demo-app", Title: "Action Revoke Clean", Goal: "Run command",
		RequiredCapability: "primary-dev", Adapter: protocol.AdapterAgy,
		CreatedBy: protocol.TaskCreatedByHuman, MachineID: "hub-node",
		Isolation: protocol.IsolationInPlace, CreateAttempt: true,
		ActorKind: protocol.ActorHuman, ActorID: "human",
	})
	if err != nil {
		t.Fatalf("CreateTask A: %v", err)
	}
	_ = st.BindAttemptRunnerInstance(ctx, crA.Attempt.AttemptID, "ri_rev_a")
	if _, err := st.IngestOutboxBatch(ctx, "hub-node", "ri_rev_a", protocol.AttemptOutboxBatchFrame{
		AttemptID: crA.Attempt.AttemptID, LeaseToken: crA.Attempt.LeaseToken,
		Items: []protocol.OutboxItem{{
			OutboxSeq: 1, EventID: "rev_a_req", FrameType: protocol.OutboxFrameApprovalRequest, TS: now + 1,
			Payload: map[string]any{
				"approvalId": "apr_rev_a1", "actionName": "run_command", "payloadSha256": "sha_rev_a1",
				"options": []map[string]any{{"id": "allow", "label": "Allow", "kind": "allow_once"}},
			},
		}},
	}); err != nil {
		t.Fatalf("approval request A: %v", err)
	}
	tA, _ := st.GetTask(ctx, crA.Task.TaskID)
	if !tA.HumanUnread || tA.HumanNotifyKind != "action_required" {
		t.Fatalf("expected unread action_required on pending approval, got %+v", tA)
	}
	ingCancelA, err := st.IngestOutboxBatch(ctx, "hub-node", "ri_rev_a", protocol.AttemptOutboxBatchFrame{
		AttemptID: crA.Attempt.AttemptID, LeaseToken: crA.Attempt.LeaseToken,
		Items: []protocol.OutboxItem{{
			OutboxSeq: 2, EventID: "rev_a_cancel", FrameType: protocol.OutboxFrameApprovalAck, TS: now + 2,
			Payload: map[string]any{"approvalId": "apr_rev_a1", "outcome": string(protocol.ApprovalExpired), "rpcCancelled": true},
		}},
	})
	if err != nil {
		t.Fatalf("rpc cancel A: %v", err)
	}
	tA, _ = st.GetTask(ctx, crA.Task.TaskID)
	if tA.HumanUnread || tA.HumanNotifyKind != "" {
		t.Fatalf("revoked approval with no prior unread prose must clear humanUnread and action_required, got %+v", tA)
	}
	sawRevokeEvA := false
	for _, ev := range ingCancelA.Events {
		if ev.Kind == protocol.EventTaskHumanNotifyUpdated && ev.Payload["taskId"] == crA.Task.TaskID {
			if unread, _ := ev.Payload["humanUnread"].(bool); !unread {
				sawRevokeEvA = true
			}
		}
	}
	if !sawRevokeEvA {
		t.Fatalf("expected EventTaskHumanNotifyUpdated(humanUnread=false) on approval revoke, got %+v", ingCancelA.Events)
	}

	// Case B: Subscribed task has an unread bus_say reply BEFORE two concurrent approvals:
	// - Cancelling the first approval keeps action_required while the second approval is still live.
	// - Expiring the second approval (via AttemptSucceeded) revokes action_required AND restores the prior unread reply!
	crB, err := st.CreateTask(ctx, store.CreateTaskParams{
		ProjectID: "demo-app", Title: "Action Revoke Preserves Reply", Goal: "Investigate and run",
		RequiredCapability: "primary-dev", Adapter: protocol.AdapterAgy,
		CreatedBy: protocol.TaskCreatedByHuman, MachineID: "hub-node",
		Isolation: protocol.IsolationInPlace, CreateAttempt: true,
		ActorKind: protocol.ActorHuman, ActorID: "human",
	})
	if err != nil {
		t.Fatalf("CreateTask B: %v", err)
	}
	_ = st.BindAttemptRunnerInstance(ctx, crB.Attempt.AttemptID, "ri_rev_b")
	sayEvB, _, err := st.RecordBusSayToUserWithReplyAndNotify(ctx, crB.Task.TaskID, crB.Attempt.AttemptID, "agent:hub-node", "Found the root cause, requesting command approval", "", "idem-rev-b-say", false)
	if err != nil {
		t.Fatalf("bus_say B: %v", err)
	}
	if _, err := st.IngestOutboxBatch(ctx, "hub-node", "ri_rev_b", protocol.AttemptOutboxBatchFrame{
		AttemptID: crB.Attempt.AttemptID, LeaseToken: crB.Attempt.LeaseToken,
		Items: []protocol.OutboxItem{
			{
				OutboxSeq: 1, EventID: "rev_b_req1", FrameType: protocol.OutboxFrameApprovalRequest, TS: now + 10,
				Payload: map[string]any{
					"approvalId": "apr_rev_b1", "actionName": "cmd_one", "payloadSha256": "sha_rev_b1",
					"options": []map[string]any{{"id": "allow", "label": "Allow", "kind": "allow_once"}},
				},
			},
			{
				OutboxSeq: 2, EventID: "rev_b_req2", FrameType: protocol.OutboxFrameApprovalRequest, TS: now + 11,
				Payload: map[string]any{
					"approvalId": "apr_rev_b2", "actionName": "cmd_two", "payloadSha256": "sha_rev_b2",
					"options": []map[string]any{{"id": "allow", "label": "Allow", "kind": "allow_once"}},
				},
			},
		},
	}); err != nil {
		t.Fatalf("two approvals B: %v", err)
	}
	// Cancel only the first approval -> second approval is still live, so action_required MUST stay!
	if _, err := st.IngestOutboxBatch(ctx, "hub-node", "ri_rev_b", protocol.AttemptOutboxBatchFrame{
		AttemptID: crB.Attempt.AttemptID, LeaseToken: crB.Attempt.LeaseToken,
		Items: []protocol.OutboxItem{{
			OutboxSeq: 3, EventID: "rev_b_cancel1", FrameType: protocol.OutboxFrameApprovalAck, TS: now + 12,
			Payload: map[string]any{"approvalId": "apr_rev_b1", "outcome": string(protocol.ApprovalExpired), "rpcCancelled": true},
		}},
	}); err != nil {
		t.Fatalf("cancel first approval B: %v", err)
	}
	tBMid, _ := st.GetTask(ctx, crB.Task.TaskID)
	if !tBMid.HumanUnread || tBMid.HumanNotifyKind != "action_required" {
		t.Fatalf("expected action_required preserved while second approval is still pending, got %+v", tBMid)
	}
	// AttemptSucceeded expires the second (last) approval -> revokes action_required AND restores prior unread reply!
	ingFinB, err := st.IngestOutboxBatch(ctx, "hub-node", "ri_rev_b", protocol.AttemptOutboxBatchFrame{
		AttemptID: crB.Attempt.AttemptID, LeaseToken: crB.Attempt.LeaseToken,
		Items: []protocol.OutboxItem{{
			OutboxSeq: 4, EventID: "rev_b_fin", FrameType: protocol.OutboxFrameState, TS: now + 13,
			Payload: map[string]any{"state": string(protocol.AttemptSucceeded), "stopReason": "end_turn"},
		}},
	})
	if err != nil {
		t.Fatalf("finish B: %v", err)
	}
	tBEnd, _ := st.GetTask(ctx, crB.Task.TaskID)
	if !tBEnd.HumanUnread || tBEnd.HumanNotifyKind != "reply" || tBEnd.HumanNotifySeq != sayEvB.Seq || tBEnd.HumanNotifySummary != "Found the root cause, requesting command approval" {
		t.Fatalf("expected prior unread reply restored after last approval expired, got %+v (want seq=%d)", tBEnd, sayEvB.Seq)
	}
	sawRestoredEvB := false
	for _, ev := range ingFinB.Events {
		if ev.Kind == protocol.EventTaskHumanNotifyUpdated && ev.Payload["taskId"] == crB.Task.TaskID {
			if ev.Payload["humanNotifyKind"] == "reply" && ev.Payload["humanUnread"] == true && ev.Payload["clearedActionSeq"] != nil {
				sawRestoredEvB = true
			}
		}
	}
	if !sawRestoredEvB {
		t.Fatalf("expected EventTaskHumanNotifyUpdated restoring reply with clearedActionSeq, got %+v", ingFinB.Events)
	}

	// Case C: Historical zombie action_required left unread after approval already expired is self-healed by ScanExpiredApprovals.
	if _, err := st.WriteDB().ExecContext(ctx, `
		UPDATE human_participated_tasks
		SET human_ack_seq = 0, human_notify_seq = 999, human_notify_kind = 'action_required', human_notify_summary = 'Stale approval'
		WHERE task_id = ?
	`, crA.Task.TaskID); err != nil {
		t.Fatalf("seed stale action_required row: %v", err)
	}
	_, scanEvs, err := st.ScanExpiredApprovals(ctx, now+20)
	if err != nil {
		t.Fatalf("ScanExpiredApprovals self-heal: %v", err)
	}
	tAHealed, _ := st.GetTask(ctx, crA.Task.TaskID)
	if tAHealed.HumanUnread || tAHealed.HumanNotifyKind != "" {
		t.Fatalf("ScanExpiredApprovals must self-heal historical stale action_required row, got %+v", tAHealed)
	}
	sawHealEv := false
	for _, ev := range scanEvs {
		if ev.Kind == protocol.EventTaskHumanNotifyUpdated && ev.Payload["taskId"] == crA.Task.TaskID && ev.Payload["humanUnread"] == false {
			sawHealEv = true
		}
	}
	if !sawHealEv {
		t.Fatalf("expected ScanExpiredApprovals to emit EventTaskHumanNotifyUpdated(unread=false) for healed row, got %+v", scanEvs)
	}

	// Case D: Concurrent approvals A then B where LATEST approval B cancels while A remains pending
	// MUST roll humanNotifySummary & humanNotifySeq back to still-open A (never leaving cancelled B).
	crD, err := st.CreateTask(ctx, store.CreateTaskParams{
		ProjectID: "demo-app", Title: "Cancel Latest Concurrent Approval", Goal: "Run parallel tools",
		RequiredCapability: "primary-dev", Adapter: protocol.AdapterAgy,
		CreatedBy: protocol.TaskCreatedByHuman, MachineID: "hub-node",
		Isolation: protocol.IsolationInPlace, CreateAttempt: true,
		ActorKind: protocol.ActorHuman, ActorID: "human",
	})
	if err != nil {
		t.Fatalf("CreateTask D: %v", err)
	}
	_ = st.BindAttemptRunnerInstance(ctx, crD.Attempt.AttemptID, "ri_rev_d")
	ingDReq, err := st.IngestOutboxBatch(ctx, "hub-node", "ri_rev_d", protocol.AttemptOutboxBatchFrame{
		AttemptID: crD.Attempt.AttemptID, LeaseToken: crD.Attempt.LeaseToken,
		Items: []protocol.OutboxItem{
			{
				OutboxSeq: 1, EventID: "rev_d_req_a", FrameType: protocol.OutboxFrameApprovalRequest, TS: now + 30,
				Payload: map[string]any{
					"approvalId": "apr_rev_d_a", "actionName": "cmd_alpha", "targetEnv": "local", "payloadSha256": "sha_rev_d_a",
					"options": []map[string]any{{"id": "allow", "label": "Allow", "kind": "allow_once"}},
				},
			},
			{
				OutboxSeq: 2, EventID: "rev_d_req_b", FrameType: protocol.OutboxFrameApprovalRequest, TS: now + 31,
				Payload: map[string]any{
					"approvalId": "apr_rev_d_b", "actionName": "cmd_beta", "targetEnv": "local", "payloadSha256": "sha_rev_d_b",
					"options": []map[string]any{{"id": "allow", "label": "Allow", "kind": "allow_once"}},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("two approvals D: %v", err)
	}
	var reqASeq, reqBSeq int64
	for _, ev := range ingDReq.Events {
		if ev.Kind == protocol.EventApprovalRequested {
			switch ev.Payload["approvalId"] {
			case "apr_rev_d_a":
				reqASeq = ev.Seq
			case "apr_rev_d_b":
				reqBSeq = ev.Seq
			}
		}
	}
	ingDCancelB, err := st.IngestOutboxBatch(ctx, "hub-node", "ri_rev_d", protocol.AttemptOutboxBatchFrame{
		AttemptID: crD.Attempt.AttemptID, LeaseToken: crD.Attempt.LeaseToken,
		Items: []protocol.OutboxItem{{
			OutboxSeq: 3, EventID: "rev_d_cancel_b", FrameType: protocol.OutboxFrameApprovalAck, TS: now + 32,
			Payload: map[string]any{"approvalId": "apr_rev_d_b", "outcome": string(protocol.ApprovalExpired), "rpcCancelled": true},
		}},
	})
	if err != nil {
		t.Fatalf("cancel latest approval B in D: %v", err)
	}
	tDAfterCancelB, _ := st.GetTask(ctx, crD.Task.TaskID)
	if !tDAfterCancelB.HumanUnread || tDAfterCancelB.HumanNotifyKind != "action_required" ||
		tDAfterCancelB.HumanNotifySeq != reqASeq || !strings.Contains(tDAfterCancelB.HumanNotifySummary, "cmd_alpha") {
		t.Fatalf("expected rollback to still-open approval A (seq=%d cmd_alpha), got %+v", reqASeq, tDAfterCancelB)
	}
	sawRollbackToA := false
	for _, ev := range ingDCancelB.Events {
		if ev.Kind == protocol.EventTaskHumanNotifyUpdated && ev.Payload["taskId"] == crD.Task.TaskID {
			if ev.Payload["humanNotifySeq"] == reqASeq && ev.Payload["clearedActionSeq"] == reqBSeq {
				sawRollbackToA = true
			}
		}
	}
	if !sawRollbackToA {
		t.Fatalf("expected EventTaskHumanNotifyUpdated rolling back from B(%d) to A(%d), got %+v", reqBSeq, reqASeq, ingDCancelB.Events)
	}

	// Case E: Agent-spawned child session emits Say BEFORE first human subscription, then human subscribes,
	// then an approval is requested and cancelled -> pre-subscription Say MUST NOT be marked unread!
	crE, err := st.CreateTask(ctx, store.CreateTaskParams{
		ProjectID: "demo-app", ParentTaskID: crA.Task.TaskID,
		Title: "Pre-Subscribe Say Guard", Goal: "Background child work",
		RequiredCapability: "primary-dev", Adapter: protocol.AdapterAgy,
		CreatedBy: protocol.TaskCreatedByHuman, MachineID: "hub-node",
		Isolation: protocol.IsolationInPlace, CreateAttempt: true,
		ActorKind: protocol.ActorAgent, ActorID: "agent",
	})
	if err != nil {
		t.Fatalf("CreateTask E child: %v", err)
	}
	_ = st.BindAttemptRunnerInstance(ctx, crE.Attempt.AttemptID, "ri_rev_e")
	if _, _, err := st.RecordBusSayToUserWithReplyAndNotify(ctx, crE.Task.TaskID, crE.Attempt.AttemptID, "agent:hub-node", "Pre-subscription historical child note", "", "idem-rev-e-pre", false); err != nil {
		t.Fatalf("pre-subscribe bus_say E: %v", err)
	}
	subE, _, err := st.SetTaskHumanSubscription(ctx, crE.Task.TaskID, true, "human")
	if err != nil {
		t.Fatalf("subscribe child E: %v", err)
	}
	if !subE.HumanSubscribed || subE.HumanUnread || subE.HumanAckSeq != subE.HumanNotifySeq {
		t.Fatalf("expected clean initial subscription watermark on child E, got %+v", subE)
	}
	if _, err := st.IngestOutboxBatch(ctx, "hub-node", "ri_rev_e", protocol.AttemptOutboxBatchFrame{
		AttemptID: crE.Attempt.AttemptID, LeaseToken: crE.Attempt.LeaseToken,
		Items: []protocol.OutboxItem{
			{
				OutboxSeq: 1, EventID: "rev_e_req", FrameType: protocol.OutboxFrameApprovalRequest, TS: now + 40,
				Payload: map[string]any{
					"approvalId": "apr_rev_e1", "actionName": "cmd_e", "payloadSha256": "sha_rev_e1",
					"options": []map[string]any{{"id": "allow", "label": "Allow", "kind": "allow_once"}},
				},
			},
			{
				OutboxSeq: 2, EventID: "rev_e_cancel", FrameType: protocol.OutboxFrameApprovalAck, TS: now + 41,
				Payload: map[string]any{"approvalId": "apr_rev_e1", "outcome": string(protocol.ApprovalExpired), "rpcCancelled": true},
			},
		},
	}); err != nil {
		t.Fatalf("request+cancel approval on child E: %v", err)
	}
	tEAfter, _ := st.GetTask(ctx, crE.Task.TaskID)
	if tEAfter.HumanUnread || tEAfter.HumanNotifyKind != "" {
		t.Fatalf("pre-subscription Say must NEVER become unread after later approval cancel, got %+v", tEAfter)
	}
}

func TestHebi8HumanReplyNotifiesWhileExcludingSilentPatrolAndInbox(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st := openHumanNotifyStore(t)
	now := time.Now().UnixMilli()

	paTask, _, err := st.EnsureHebi8MainTask(ctx, protocol.AdapterAgy)
	if err != nil {
		t.Fatalf("EnsureHebi8MainTask: %v", err)
	}
	if !paTask.HumanSubscribed || paTask.HumanUnread {
		t.Fatalf("expected clean initial _pa subscription state, got %+v", paTask)
	}

	// 1. Human followup turn on Hebi8 + bus_say(to="user") emits EventTaskHumanNotifyUpdated(reply).
	subRes, err := st.SubmitFollowupAtomic(ctx, store.SubmitFollowupParams{
		TaskID:    paTask.TaskID,
		Body:      "帮我看看部署进度",
		Mode:      protocol.FollowupModeQueue,
		MachineID: "hub-node",
		Adapter:   protocol.AdapterAgy,
		ActorKind: protocol.ActorHuman,
		ActorID:   "human",
	})
	if err != nil || subRes.Attempt == nil {
		t.Fatalf("SubmitFollowupAtomic _pa: res=%+v err=%v", subRes, err)
	}
	_ = st.BindAttemptRunnerInstance(ctx, subRes.Attempt.AttemptID, "ri_pa_1")
	_, notifyEv, err := st.RecordBusSayToUserWithReplyAndNotify(
		ctx, paTask.TaskID, subRes.Attempt.AttemptID, "agent:hub-node",
		"部署已完成，所有健康检查全绿。", "", "idem-pa-say-1", true,
	)
	if err != nil {
		t.Fatalf("RecordBusSayToUserWithReplyAndNotify _pa: %v", err)
	}
	if notifyEv == nil || notifyEv.Kind != protocol.EventTaskHumanNotifyUpdated || notifyEv.Payload["humanUnread"] != true {
		t.Fatalf("expected EventTaskHumanNotifyUpdated(unread=true) for _pa Say reply, got %+v", notifyEv)
	}
	if _, err := st.IngestOutboxBatch(ctx, "hub-node", "ri_pa_1", protocol.AttemptOutboxBatchFrame{
		AttemptID: subRes.Attempt.AttemptID, LeaseToken: subRes.Attempt.LeaseToken,
		Items: []protocol.OutboxItem{
			{OutboxSeq: 1, EventID: "pa_fin_1", FrameType: protocol.OutboxFrameState, TS: now + 10, Payload: map[string]any{"state": string(protocol.AttemptSucceeded)}},
		},
	}); err != nil {
		t.Fatalf("finish _pa human turn: %v", err)
	}
	paAfterSay, err := st.GetTask(ctx, paTask.TaskID)
	if err != nil || !paAfterSay.HumanUnread || paAfterSay.HumanNotifyKind != "reply" {
		t.Fatalf("expected _pa HumanUnread=true kind=reply, got %+v err=%v", paAfterSay, err)
	}

	// _pa MUST NEVER appear inside its own ListHebi8Inbox or UpdatedTopLevelTaskCount!
	ib, err := st.ListHebi8Inbox(ctx, true)
	if err != nil {
		t.Fatalf("ListHebi8Inbox: %v", err)
	}
	for _, it := range ib.Items {
		if it.TaskID == paTask.TaskID || it.ProjectID == protocol.PAProjectID {
			t.Fatalf("_pa task leaked into ListHebi8Inbox: %+v", it)
		}
	}
	if _, updatedCount, err := st.GetHebi8ActivitySummary(ctx, paTask.TaskID); err != nil || updatedCount != 0 {
		t.Fatalf("expected GetHebi8ActivitySummary updatedCount=0 (excluding _pa), got count=%d err=%v", updatedCount, err)
	}

	// Acknowledge unread notification on _pa, then run a silent hebi8_patrol check -> MUST NOT notify!
	if _, _, err := st.AckTaskHumanNotify(ctx, paTask.TaskID, 0, "human"); err != nil {
		t.Fatalf("AckTaskHumanNotify _pa: %v", err)
	}
	_, patrolAtt, _, err := st.CreateNextAttempt(ctx, store.CreateNextAttemptParams{
		TaskID:      paTask.TaskID,
		MachineID:   "hub-node",
		Adapter:     protocol.AdapterAgy,
		TriggerKind: protocol.TriggerFollowup,
		Prompt:      "[Bus Wakeup · timer]\npatrol",
		TriggerPayload: map[string]any{
			"busWakeReason":   "timer",
			"busWakeTicketId": "wt_pa_patrol_1",
		},
		ActorKind: protocol.ActorSystem,
		ActorID:   "bus:timer",
	})
	if err != nil {
		t.Fatalf("CreateNextAttempt patrol: %v", err)
	}
	if patrolAtt.TurnPresenceMode != protocol.TurnPresenceHebi8Patrol {
		t.Fatalf("expected turn_presence_mode=hebi8_patrol, got %q", patrolAtt.TurnPresenceMode)
	}
	_ = st.BindAttemptRunnerInstance(ctx, patrolAtt.AttemptID, "ri_pa_patrol")
	ingPatrol, err := st.IngestOutboxBatch(ctx, "hub-node", "ri_pa_patrol", protocol.AttemptOutboxBatchFrame{
		AttemptID: patrolAtt.AttemptID, LeaseToken: patrolAtt.LeaseToken,
		Items: []protocol.OutboxItem{
			{OutboxSeq: 1, EventID: "pa_patrol_msg", FrameType: protocol.OutboxFrameEvents, TS: now + 20, Payload: map[string]any{"kind": string(protocol.EventACPMessageBatch), "visibility": string(protocol.VisibilityRawACP), "payload": map[string]any{"text": "Done."}}},
			{OutboxSeq: 2, EventID: "pa_patrol_fin", FrameType: protocol.OutboxFrameState, TS: now + 21, Payload: map[string]any{"state": string(protocol.AttemptSucceeded)}},
		},
	})
	if err != nil {
		t.Fatalf("finish silent patrol: %v", err)
	}
	for _, ev := range ingPatrol.Events {
		if ev.Kind == protocol.EventTaskHumanNotifyUpdated {
			t.Fatalf("silent hebi8_patrol turn must NOT emit EventTaskHumanNotifyUpdated, got %+v", ev)
		}
	}
	paAfterPatrol, _ := st.GetTask(ctx, paTask.TaskID)
	if paAfterPatrol.HumanUnread {
		t.Fatalf("silent hebi8_patrol turn must NOT mark _pa HumanUnread, got %+v", paAfterPatrol)
	}
}
