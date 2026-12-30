package store_test

import (
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

func TestParticipationBackfillIncludesHumanAnnotatedChild(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	migPath := filepath.Join(t.TempDir(), "legacy_v2_child_ann.db")
	st1, err := store.Open(ctx, migPath)
	if err != nil {
		t.Fatalf("open mig db: %v", err)
	}
	if _, err := st1.WriteDB().ExecContext(ctx, `
		INSERT INTO projects (project_id, display_name, repo_identity, default_branch, mirror_bare_path, config_json, archived, updated_at)
		VALUES ('demo-app', 'demo-app', 'folder:demo-app', 'main', '', '{}', 0, 1700000000000);
		INSERT INTO machines (machine_id, transport_mode, status, capabilities_json, resources_json, updated_at)
		VALUES ('hub-node', 'local_ws', 'online', '["primary-dev"]', '{}', 1700000000000);
		INSERT INTO tasks (task_id, project_id, parent_task_id, title, goal, required_capability, preferred_adapter, state, created_by, created_at, updated_at)
		VALUES ('tsk_leg_p', 'demo-app', NULL, 'Leg Parent', 'goal', 'primary-dev', 'agy', 'running', 'human', 1700000000000, 1700000000000);
		INSERT INTO tasks (task_id, project_id, parent_task_id, title, goal, required_capability, preferred_adapter, state, created_by, created_at, updated_at)
		VALUES ('tsk_leg_c', 'demo-app', 'tsk_leg_p', 'Leg Annotated Child', 'goal', 'primary-dev', 'agy', 'in_review', 'cli', 1700000000000, 1700000000000);
		INSERT INTO events (event_id, stream_id, project_id, task_id, actor_kind, actor_id, kind, visibility, payload_json, created_at)
		VALUES ('evt_leg_ann', 'task:tsk_leg_c', 'demo-app', 'tsk_leg_c', 'human', 'human', 'annotation.created', 'timeline', '{}', 1700000000001);
		INSERT INTO events (event_id, stream_id, project_id, task_id, actor_kind, actor_id, kind, visibility, payload_json, created_at)
		VALUES ('evt_leg_fin', 'task:tsk_leg_c', 'demo-app', 'tsk_leg_c', 'runner', 'hub-node', 'attempt.finished', 'timeline', '{"state":"succeeded"}', 1700000000002);
		DELETE FROM human_participated_tasks;
		DELETE FROM hub_settings WHERE key = 'wave3_human_participated_backfill_v2';
	`); err != nil {
		t.Fatalf("seed legacy child annotation: %v", err)
	}
	_ = st1.Close()

	st2, err := store.Open(ctx, migPath)
	if err != nil {
		t.Fatalf("reopen mig db for v2 backfill: %v", err)
	}
	defer st2.Close()

	// v2 backfill still enrolls human-annotated child tsk_leg_c in human_participated_tasks
	// for child TaskSubscriptionBell OS notifications, while ListHebi8Inbox filters out children.
	var childSub, childActive int
	if err := st2.ReadDB().QueryRowContext(ctx, `
		SELECT human_subscribed, active FROM human_participated_tasks WHERE task_id = 'tsk_leg_c'
	`).Scan(&childSub, &childActive); err != nil || childSub != 1 || childActive != 1 {
		t.Fatalf("expected child tsk_leg_c retained in human_participated_tasks (sub=1, active=1), got sub=%d active=%d err=%v", childSub, childActive, err)
	}

	ibMig, err := st2.ListHebi8Inbox(ctx, true)
	if err != nil {
		t.Fatalf("ListHebi8Inbox after v2 backfill: %v", err)
	}
	for _, it := range ibMig.Items {
		if it.TaskID == "tsk_leg_c" || it.IsChild {
			t.Fatalf("child session %s MUST be filtered out of ListHebi8Inbox, got items: %+v", it.TaskID, ibMig.Items)
		}
	}
	if _, found, err := st2.GetHumanParticipatedTask(ctx, "tsk_leg_c"); err != nil || found {
		t.Fatalf("GetHumanParticipatedTask must filter out child tsk_leg_c, got found=%v err=%v", found, err)
	}
}

func TestHebi8InboxEligibilityPriorityRecentReadAndAlerts(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st := openTestStore(t)

	hebi8Task, _, err := st.EnsureHebi8MainTask(ctx, protocol.AdapterAgy)
	if err != nil {
		t.Fatalf("EnsureHebi8MainTask: %v", err)
	}

	// 1. Subscribed human top-level task -> included.
	subTop, err := st.CreateTask(ctx, store.CreateTaskParams{
		ProjectID: "proj-a", Title: "Subscribed Top", Goal: "work", MachineID: "hub-node", Adapter: protocol.AdapterAgy,
	})
	if err != nil {
		t.Fatal(err)
	}
	// 2. Muted unwatched top-level task -> excluded.
	mutedTop, err := st.CreateTask(ctx, store.CreateTaskParams{
		ProjectID: "proj-a", Title: "Muted Top", Goal: "work", MachineID: "hub-node", Adapter: protocol.AdapterAgy,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.SetTaskHumanSubscription(ctx, mutedTop.Task.TaskID, false, "human"); err != nil {
		t.Fatal(err)
	}
	// 3. Unwatched PA top-level errand -> NOT enrolled and excluded.
	unwatchedPA, err := st.CreateTask(ctx, store.CreateTaskParams{
		ProjectID: "proj-a", Title: "Unwatched PA Errand", Goal: "errand",
		MachineID: "hub-node", Adapter: protocol.AdapterAgy,
		CreatedBy: protocol.TaskCreatedByPA, ActorKind: protocol.ActorPA, ActorID: "pa",
		DelegatedByTaskID: hebi8Task.TaskID, NotifyUpstream: false,
	})
	if err != nil {
		t.Fatal(err)
	}
	// 4. Explicitly watched delegation (--watch) -> enrolled with human_subscribed=0, included!
	watchedPA, err := st.CreateTask(ctx, store.CreateTaskParams{
		ProjectID: "proj-a", Title: "Watched Delegation", Goal: "watched work",
		MachineID: "hub-node", Adapter: protocol.AdapterAgy,
		CreatedBy: protocol.TaskCreatedByPA, ActorKind: protocol.ActorPA, ActorID: "pa",
		DelegatedByTaskID: hebi8Task.TaskID, NotifyUpstream: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if watchedPA.Task.HumanSubscribed {
		t.Fatalf("expected --watch PA delegation to keep human_subscribed=false, got true")
	}
	// 5. Feed-alert spawned top-level task -> enrolled with human_subscribed=0, included!
	feedSpawn, err := st.CreateTask(ctx, store.CreateTaskParams{
		ProjectID: "proj-a", Title: "Feed Alert Spawn", Goal: "feed event",
		MachineID: "hub-node", Adapter: protocol.AdapterAgy,
		ActorKind: protocol.ActorSystem, ActorID: "bus:spawn:feed_alert",
	})
	if err != nil {
		t.Fatal(err)
	}
	// 6. Urgent failed subscribed task (rank 0) & in_review with delivery (rank 2).
	urgentTop, err := st.CreateTask(ctx, store.CreateTaskParams{
		ProjectID: "proj-a", Title: "Urgent Failed Top", Goal: "fail", MachineID: "hub-node", Adapter: protocol.AdapterAgy,
	})
	if err != nil {
		t.Fatal(err)
	}
	dlvTop, err := st.CreateTask(ctx, store.CreateTaskParams{
		ProjectID: "proj-a", Title: "InReview With Delivery", Goal: "dlv", MachineID: "hub-node", Adapter: protocol.AdapterAgy,
	})
	if err != nil {
		t.Fatal(err)
	}

	now := time.Now().UnixMilli()
	for _, stmt := range []struct {
		q    string
		args []any
	}{
		{`UPDATE tasks SET state = 'failed' WHERE task_id = ?`, []any{urgentTop.Task.TaskID}},
		{`UPDATE tasks SET state = 'in_review', latest_delivery_id = 'dlv_rank_2' WHERE task_id = ?`, []any{dlvTop.Task.TaskID}},
		{`UPDATE tasks SET state = 'in_review' WHERE task_id IN (?, ?, ?)`, []any{subTop.Task.TaskID, watchedPA.Task.TaskID, feedSpawn.Task.TaskID}},
		{`UPDATE wakeup_edges SET state = 'fired', fired_at = ?, bus_delivered = 1 WHERE from_task_id = ? AND kind = 'delegation'`, []any{now, watchedPA.Task.TaskID}},
		{`UPDATE human_participated_tasks SET last_event_seq = 10, last_summary = 'sub update' WHERE task_id = ?`, []any{subTop.Task.TaskID}},
		{`UPDATE human_participated_tasks SET last_event_seq = 11, last_summary = 'muted update' WHERE task_id = ?`, []any{mutedTop.Task.TaskID}},
		{`UPDATE human_participated_tasks SET last_event_seq = 12, last_summary = 'watched fired' WHERE task_id = ?`, []any{watchedPA.Task.TaskID}},
		{`UPDATE human_participated_tasks SET last_event_seq = 13, last_summary = 'feed update' WHERE task_id = ?`, []any{feedSpawn.Task.TaskID}},
		{`UPDATE human_participated_tasks SET last_event_seq = 14, last_summary = 'urgent fail' WHERE task_id = ?`, []any{urgentTop.Task.TaskID}},
		{`UPDATE human_participated_tasks SET last_event_seq = 15, last_summary = 'dlv ready' WHERE task_id = ?`, []any{dlvTop.Task.TaskID}},
	} {
		if _, err := st.WriteDB().ExecContext(ctx, stmt.q, stmt.args...); err != nil {
			t.Fatalf("seed states (%s): %v", stmt.q, err)
		}
	}

	// Open bus alert surfaces on ListHebi8Inbox.Alerts.
	if _, err := st.RecordTaskBusAlert(ctx, subTop.Task.TaskID, "hop:"+subTop.Task.TaskID+":m1", "Hop Breaker", "Blocked", map[string]any{
		"reason": "hop_ttl_circuit_breaker", "autoHopCount": 5, "msgIds": []string{"m1"},
	}); err != nil {
		t.Fatal(err)
	}

	inbox, err := st.ListHebi8Inbox(ctx, true)
	if err != nil {
		t.Fatalf("ListHebi8Inbox(unreadOnly=true): %v", err)
	}
	if inbox.UnreadCount != 5 || len(inbox.Items) != 5 {
		t.Fatalf("expected 5 eligible unread items, got unread=%d items=%+v", inbox.UnreadCount, inbox.Items)
	}
	// Verify ranking: failed(0) -> fired delegation(1) -> in_review+delivery(2) -> in_review(3) by seq DESC.
	wantOrder := []string{
		urgentTop.Task.TaskID,
		watchedPA.Task.TaskID,
		dlvTop.Task.TaskID,
		feedSpawn.Task.TaskID,
		subTop.Task.TaskID,
	}
	for i, want := range wantOrder {
		if inbox.Items[i].TaskID != want {
			t.Fatalf("rank[%d] = %s, want %s (full: %+v)", i, inbox.Items[i].TaskID, want, inbox.Items)
		}
	}
	if len(inbox.Alerts) != 1 || inbox.Alerts[0].Reason != "hop_ttl_circuit_breaker" || !inbox.Alerts[0].Open {
		t.Fatalf("expected 1 open alert in ListHebi8Inbox.Alerts, got %+v", inbox.Alerts)
	}
	if _, found, err := st.GetHumanParticipatedTask(ctx, mutedTop.Task.TaskID); err != nil || found {
		t.Fatalf("muted task must not appear in GetHumanParticipatedTask: found=%v err=%v", found, err)
	}
	if _, found, err := st.GetHumanParticipatedTask(ctx, unwatchedPA.Task.TaskID); err != nil || found {
		t.Fatalf("unwatched PA task must not appear in GetHumanParticipatedTask: found=%v err=%v", found, err)
	}
	if _, cnt, err := st.GetHebi8ActivitySummary(ctx, hebi8Task.TaskID); err != nil || cnt != 5 {
		t.Fatalf("expected GetHebi8ActivitySummary=5 matching ListHebi8Inbox, got %d err=%v", cnt, err)
	}

	// Verify ListHebi8Inbox(unreadOnly=false): unread items precede read items, read items capped at 30,
	// and tasks with last_event_seq == 0 are excluded.
	for i := 1; i <= 35; i++ {
		tid := fmt.Sprintf("tsk_read_cap_%02d", i)
		if _, err := st.WriteDB().ExecContext(ctx, `
			INSERT INTO tasks (task_id, project_id, title, goal, required_capability, required_resources, preferred_adapter, desired_config_json, state, created_by, version, created_at, updated_at)
			VALUES (?, 'proj-a', ?, 'g', 'primary-dev', '[]', 'agy', '{}', 'done', 'human', 1, ?, ?)
		`, tid, tid, now+int64(i), now+int64(i)); err != nil {
			t.Fatalf("seed read task %d: %v", i, err)
		}
		if _, err := st.WriteDB().ExecContext(ctx, `
			INSERT INTO human_participated_tasks (task_id, project_id, is_child, last_human_at, last_event_seq, last_summary, hebi8_ack_seq, active, human_subscribed)
			VALUES (?, 'proj-a', 0, ?, ?, 'already read', ?, 1, 1)
		`, tid, now+int64(i), int64(100+i), int64(100+i)); err != nil {
			t.Fatalf("seed read hpt %d: %v", i, err)
		}
	}
	if _, err := st.CreateTask(ctx, store.CreateTaskParams{
		ProjectID: "proj-a", Title: "Zero Seq Task", Goal: "zero", MachineID: "hub-node", Adapter: protocol.AdapterAgy,
	}); err != nil {
		t.Fatal(err)
	}
	allInbox, err := st.ListHebi8Inbox(ctx, false)
	if err != nil {
		t.Fatalf("ListHebi8Inbox(unreadOnly=false): %v", err)
	}
	if allInbox.UnreadCount != 5 {
		t.Fatalf("expected UnreadCount=5 even when unreadOnly=false, got %d", allInbox.UnreadCount)
	}
	if len(allInbox.Items) != 35 {
		t.Fatalf("expected 5 unread + 30 capped read = 35 items, got %d", len(allInbox.Items))
	}
	for i := 0; i < 5; i++ {
		if allInbox.Items[i].LastEventSeq <= allInbox.Items[i].Hebi8AckSeq {
			t.Fatalf("expected item[%d] to be unread, got %+v", i, allInbox.Items[i])
		}
	}
	for i := 5; i < len(allInbox.Items); i++ {
		if allInbox.Items[i].LastEventSeq > allInbox.Items[i].Hebi8AckSeq || allInbox.Items[i].LastEventSeq <= 0 {
			t.Fatalf("expected item[%d] to be non-zero read item, got %+v", i, allInbox.Items[i])
		}
	}

	// RecordWatchedDelegationInboxItem advances last_event_seq above hebi8_ack_seq idempotently.
	if _, err := st.AckHebi8Inbox(ctx, protocol.Hebi8InboxAckRequest{All: true}); err != nil {
		t.Fatal(err)
	}
	ev1, err := st.RecordWatchedDelegationInboxItem(ctx, watchedPA.Task.TaskID, "edg_inbox_idem_1", protocol.AttemptSucceeded, "Completed cleanly")
	if err != nil || ev1 == nil {
		t.Fatalf("RecordWatchedDelegationInboxItem #1: ev=%+v err=%v", ev1, err)
	}
	afterRec, err := st.ListHebi8Inbox(ctx, true)
	if err != nil || afterRec.UnreadCount != 1 || afterRec.Items[0].TaskID != watchedPA.Task.TaskID {
		t.Fatalf("expected watched task unread after RecordWatchedDelegationInboxItem, got %+v err=%v", afterRec, err)
	}
	if _, err := st.AckHebi8Inbox(ctx, protocol.Hebi8InboxAckRequest{TaskIDs: []string{watchedPA.Task.TaskID}}); err != nil {
		t.Fatal(err)
	}
	ev2, err := st.RecordWatchedDelegationInboxItem(ctx, watchedPA.Task.TaskID, "edg_inbox_idem_1", protocol.AttemptSucceeded, "Completed cleanly")
	if err != nil || ev2 != nil {
		t.Fatalf("RecordWatchedDelegationInboxItem replay must be idempotent: ev=%+v err=%v", ev2, err)
	}
	afterReplay, err := st.ListHebi8Inbox(ctx, true)
	if err != nil || afterReplay.UnreadCount != 0 {
		t.Fatalf("replay must not re-dirty acked watched task: %+v err=%v", afterReplay, err)
	}

	// Human-created top-level task pointing DelegatedByTaskID to _pa (with or without --watch)
	// MUST remain enrolled with human_subscribed=true (never falsely muted).
	for _, watch := range []bool{false, true} {
		hFromPA, err := st.CreateTask(ctx, store.CreateTaskParams{
			ProjectID: "proj-a", Title: fmt.Sprintf("Human From PA watch=%v", watch), Goal: "human task",
			MachineID: "hub-node", Adapter: protocol.AdapterAgy,
			CreatedBy: protocol.TaskCreatedByHuman, ActorKind: protocol.ActorHuman, ActorID: "human",
			DelegatedByTaskID: hebi8Task.TaskID, NotifyUpstream: watch,
		})
		if err != nil {
			t.Fatalf("CreateTask human from _pa (watch=%v): %v", watch, err)
		}
		if !hFromPA.Task.HumanSubscribed {
			t.Fatalf("expected human-created task pointing DelegatedByTaskID=_pa (watch=%v) to keep human_subscribed=true", watch)
		}
		if _, found, err := st.GetHumanParticipatedTask(ctx, hFromPA.Task.TaskID); err != nil || !found {
			t.Fatalf("expected human-created task pointing DelegatedByTaskID=_pa (watch=%v) in GetHumanParticipatedTask, found=%v err=%v", watch, found, err)
		}
	}
}
