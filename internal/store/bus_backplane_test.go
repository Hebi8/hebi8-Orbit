package store_test

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

func TestBusBackplaneHubProjections(t *testing.T) {
	t.Parallel()
	s := openTestStore(t)
	ctx := t.Context()
	presence, err := s.SetWorkspacePresence(ctx, protocol.WorkspacePresenceSleeping, "quiet hours")
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"parent", "locked", "pipeline", "failed", "pending", "sent", "archived", "immediate"} {
		seedTask(t, s, id, "proj-a")
	}
	err = s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			UPDATE tasks SET parent_task_id='parent', notify_parent_on_finish=1, state='done', settle_policy='barrier',
			 barrier_group=CASE WHEN task_id IN ('locked','pipeline','failed','archived') THEN 'batch' ELSE task_id END
			 WHERE task_id<>'parent';
			UPDATE tasks SET archived_at=1 WHERE task_id='archived';
			UPDATE tasks SET settle_policy='immediate', state='queued' WHERE task_id='immediate';
			UPDATE tasks SET state='failed' WHERE task_id='failed';
			INSERT INTO child_parent_notifications(child_attempt_id,child_task_id,parent_task_id,child_state,status,created_at)
			 VALUES ('n1','pending','parent','succeeded','pending',1),('n2','sent','parent','succeeded','delivered',2);
			INSERT INTO task_review_gates(worker_task_id,parent_task_id,reviewer_task_id,adapter,desired_config_json,rubric,state,updated_at)
			 VALUES ('locked','parent','','codex','{"private":true}','hidden rubric','in_review',8),
			        ('failed','parent','reviewer','agy','{}','','escalated',7),
			        ('archived','parent','','agy','{}','','active',9),
			        ('sent','parent','','agy','{}','','approved',12);
			INSERT INTO wakeup_edges(edge_id,from_task_id,to_task_id,kind,policy,forward_delivery,state,created_at)
			 VALUES ('b','parent','locked','delegation','on_terminal_once',0,'active',2),
			        ('a','pipeline','sent','pipeline','on_succeeded_once',1,'active',2),
			        ('z','sent','parent','root_return','bidirectional',0,'active',1),
			        ('unused','locked','parent','custom','bidirectional',0,'active',1),
			        ('fired','failed','sent','pipeline','on_succeeded_once',1,'fired',1);
			INSERT INTO wake_gates(gate_id,target_mailbox,title,required_facts_json,satisfied_facts_json,
			 not_during_presence_json,wake_prompt,state,created_at,updated_at)
			 VALUES ('armed1','task:parent','First','["ready"]','{}','[]','private prompt','armed',10,20),
			        ('armed2','task:parent','Second','["ready"]','{"ready":"yes"}','["sleeping"]','private prompt','armed',11,11),
			        ('cancelled','task:parent','Old','["ready"]','{}','[]','old','cancelled',12,12);
			WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<24)
			INSERT INTO wake_gates(gate_id,target_mailbox,title,required_facts_json,wake_prompt,state,bus_delivered,created_at,updated_at,triggered_at)
			 SELECT 'trig'||i,'task:parent','Triggered','["ready"]','private prompt','triggered',i NOT IN (1,22),100-i,i,i FROM n;
			INSERT INTO attempts(attempt_id, task_id, project_id, attempt_no, machine_id, adapter, trigger_kind, state, lease_token, lease_expires_at, started_at)
			 VALUES ('a1','failed','proj-a',1,'mac-node','agy','initial','needs_verification','test',100,1);
			INSERT INTO approvals(approval_id,project_id,task_id,attempt_id,kind,action_name,target_env,input_sha,payload_json,
			 payload_sha256,options_json,requested_by,state,expires_at,created_at)
			 VALUES ('approval1','proj-a','failed','a1','acp_tool_permission','check','','','{}','','[]','agent','uncertain',100,1);
		`)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, "UPDATE task_review_gates SET last_verdict_summary=? WHERE worker_task_id='locked'", strings.Repeat("🌗", 161))
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	out, err := s.BusBackplane(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if out.Presence != presence || out.Counts.Armed != 2 || len(out.WakeGates) != 23 ||
		out.WakeGates[0].GateID != "armed2" || out.WakeGates[0].SatisfiedFacts["ready"] != "yes" ||
		!reflect.DeepEqual(out.WakeGates[0].NotDuringPresence, []protocol.WorkspacePresenceStatus{protocol.WorkspacePresenceSleeping}) ||
		out.WakeGates[1].GateID != "armed1" || out.WakeGates[2].GateID != "trig24" ||
		out.WakeGates[21].GateID != "trig5" || out.WakeGates[22].GateID != "trig1" ||
		out.WakeGates[22].BusDelivered || *out.WakeGates[22].TriggeredAt != 1 {
		t.Fatalf("wrong gate window or presence: %+v %+v", out.Presence, out.WakeGates)
	}
	if len(out.ReviewGates) != 2 || out.ReviewGates[0].WorkerTaskID != "locked" || out.ReviewGates[0].ReviewerTaskID != "" ||
		out.ReviewGates[0].LastVerdictSummary != strings.Repeat("🌗", 160) || out.ReviewGates[1].ReviewerTaskID != "reviewer" {
		t.Fatalf("wrong review gates: %+v", out.ReviewGates)
	}
	if len(out.Barriers) != 2 || out.Barriers[0].BarrierGroup != "batch" || !out.Barriers[0].ShortCircuit ||
		!out.Barriers[0].Ready || out.Barriers[0].TotalCount != 3 || out.Barriers[0].InFlightCount != 2 ||
		!reflect.DeepEqual(out.Barriers[0].InFlightTaskIDs, []string{"locked", "pipeline"}) ||
		out.Barriers[1].BarrierGroup != "pending" || out.Barriers[1].InFlightTaskIDs == nil || !out.Barriers[1].Ready {
		t.Fatalf("unexpected barriers: %+v", out.Barriers)
	}
	if len(out.WakeupEdges) != 3 || out.WakeupEdges[0].EdgeID != "z" || out.WakeupEdges[1].EdgeID != "a" ||
		!out.WakeupEdges[1].ForwardDelivery || out.WakeupEdges[2].EdgeID != "b" {
		t.Fatalf("wrong live edges: %+v", out.WakeupEdges)
	}
	if len(out.RunnerSpools) != 2 || out.RunnerSpools[0].MachineID != "hub-node" || out.RunnerSpools[1].MachineID != "mac-node" ||
		out.RunnerSpools[1].UncertainApprovalCount != 1 {
		t.Fatalf("runner set and approval counts: %+v", out.RunnerSpools)
	}
	raw, err := json.Marshal(out)
	if err != nil || strings.Contains(string(raw), "private") || strings.Contains(string(raw), "rubric") ||
		strings.Contains(string(raw), `"reviewerTaskId":""`) || strings.Contains(string(raw), ":null") {
		t.Fatalf("unexpected private or null fields: %s (%v)", raw, err)
	}
	titles, err := s.BusMailboxTitles(ctx, []string{"task:locked", "spawn:proj-b", "task:locked", "task:gone", "user"})
	if err != nil || len(titles) != 2 || titles["task:locked"].TaskTitle != "Task Title" ||
		titles["task:locked"].ProjectTitle != "Project A" || titles["spawn:proj-b"].ProjectID != "proj-b" ||
		titles["spawn:proj-b"].ProjectTitle != "Project B" || titles["spawn:proj-b"].TaskTitle != "" {
		t.Fatalf("batch titles: %+v, %v", titles, err)
	}
}

func TestBusBackplaneAlertWindowAndInbox(t *testing.T) {
	t.Parallel()
	s := openTestStore(t)
	ctx := t.Context()
	seedTask(t, s, "worker", "proj-a")
	for i := 1; i <= 36; i++ {
		payload := map[string]any{"reason": "hop_ttl_circuit_breaker", "autoHopCount": 5, "traceId": "trace", "msgIds": []string{"msg"}}
		if i == 2 || i == 36 {
			payload = map[string]any{"reason": "wake_ticket_dead_letter", "ticketId": "ticket"}
		}
		if i == 35 {
			payload["reason"] = "other"
		}
		if _, err := s.RecordTaskBusAlert(ctx, "worker", fmt.Sprintf("alert-%d", i), "Title", "Summary", payload); err != nil {
			t.Fatal(err)
		}
	}
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			UPDATE inbox_items SET state='resolved' WHERE ref_id NOT IN ('alert-1','alert-2','alert-34','alert-35','alert-36');
			DELETE FROM inbox_items WHERE ref_id='alert-33';
			INSERT INTO events(event_id,stream_id,project_id,task_id,actor_kind,actor_id,kind,visibility,payload_json,created_at)
			 SELECT 'repeat',stream_id,project_id,task_id,actor_kind,actor_id,kind,visibility,payload_json,created_at+1
			 FROM events WHERE event_id='evt_busalert_alert-1';
			UPDATE events SET actor_id='other' WHERE event_id='evt_busalert_alert-32';
		`)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	out, err := s.BusBackplane(ctx)
	if err != nil {
		t.Fatal(err)
	}
	alerts := out.RecentAlerts
	if len(alerts) != 31 || out.Counts.OpenHopAlerts != 2 || alerts[0].AlertKey != "alert-1" || alerts[0].AutoHopCount != 5 ||
		alerts[0].TraceID != "trace" || len(alerts[0].MsgIDs) != 1 || alerts[0].TaskID != "worker" ||
		alerts[1].AlertKey != "alert-36" || alerts[1].TicketID != "ticket" || alerts[1].MsgIDs == nil || !alerts[1].Open ||
		alerts[3].AlertKey != "alert-33" || alerts[3].Open || alerts[len(alerts)-1].AlertKey != "alert-2" {
		t.Fatalf("alert window, open count %d: %+v", out.Counts.OpenHopAlerts, alerts)
	}
	seen := map[string]bool{}
	for i, a := range alerts {
		if seen[a.AlertKey] || (i > 0 && alerts[i-1].Seq <= a.Seq) || a.AlertKey == "alert-32" || a.AlertKey == "alert-35" {
			t.Fatalf("wrong order or duplicate alert: %+v", a)
		}
		seen[a.AlertKey] = true
	}
	var open int
	if err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM inbox_items WHERE state='open'").Scan(&open)
	}); err != nil || open != 5 {
		t.Fatalf("open inbox after browsing: %d %v", open, err)
	}
}

func TestWebhookMetaMigrationAndEdits(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "orbit.sqlite")
	open := func() *store.Store {
		s, err := store.Open(ctx, path)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	s := open()
	if err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			ALTER TABLE webhook_sources DROP COLUMN meta_json;
			INSERT INTO webhook_sources(source_id,secret_hmac,mode,target_mailbox,created_at,updated_at)
			VALUES('build','test-value','immediate','spawn:proj-a',1,2)`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = open()
	old, err := s.GetWebhookSource(ctx, "build")
	if err != nil || old.Meta != nil || !old.HasSecret || old.CreatedAt != 1 {
		t.Fatalf("old source after migration: %+v %v", old, err)
	}
	meta := &protocol.WebhookMeta{Spawn: &protocol.BusSpawnOptions{MachineID: "mac-node", Adapter: protocol.AdapterCodex, Effort: "high", Title: "Build", Tags: []string{"test"}}}
	upsert := func(mode, target string, setting *protocol.WebhookMeta, want *protocol.WebhookMeta) {
		t.Helper()
		updated, err := s.UpsertWebhookSource(ctx, store.UpsertWebhookSourceParams{SourceID: "build", Mode: mode, TargetMailbox: target, Meta: setting})
		if err != nil || !reflect.DeepEqual(updated.Meta, want) || updated.CreatedAt != 1 || updated.SecretHMAC != "test-value" {
			t.Fatalf("unexpected edit result: meta=%+v err=%v", updated.Meta, err)
		}
		raw, err := json.Marshal(updated)
		if err != nil || strings.Contains(string(raw), "test-value") || strings.Contains(string(raw), "secret_hmac") {
			t.Fatal("secret leaked")
		}
	}
	upsert("immediate", "spawn:proj-a", meta, meta)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = open()
	defer s.Close()
	sources, err := s.ListWebhookSources(ctx)
	if err != nil || len(sources) != 1 || !reflect.DeepEqual(sources[0].Meta, meta) {
		t.Fatalf("restart: %v", err)
	}
	upsert("immediate", "spawn:proj-a", nil, meta)
	upsert("immediate", "spawn:proj-a", &protocol.WebhookMeta{}, nil)
	upsert("immediate", "spawn:proj-a", meta, meta)
	upsert("immediate", "spawn:proj-b", nil, nil)
	upsert("immediate", "spawn:proj-b", meta, meta)
	upsert("inbox", "spawn:proj-b", nil, nil)
	upsert("immediate", "spawn:proj-b", nil, nil)
}

func TestBusAlertsBackplaneResolveAndAutoResolve(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st := openTestStore(t)

	cr, err := st.CreateTask(ctx, store.CreateTaskParams{
		ProjectID: "proj-a", Title: "Alert Target", Goal: "run",
		MachineID: "hub-node", Adapter: protocol.AdapterAgy, CreateAttempt: false,
	})
	if err != nil {
		t.Fatal(err)
	}
	taskID := cr.Task.TaskID

	// 1. All 3 bus alert reasons (hop_ttl_circuit_breaker, wake_ticket_dead_letter, bg_wake_circuit_breaker)
	// appear in BusBackplane().RecentAlerts and ListOpenBusAlerts().
	if _, err := st.RecordTaskBusAlert(ctx, taskID, "hop:"+taskID+":msg_a", "Hop Alert", "hop blocked", map[string]any{
		"reason": "hop_ttl_circuit_breaker", "autoHopCount": 5, "msgIds": []string{"msg_a", "msg_b"},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.RecordTaskBusAlert(ctx, taskID, "dlq:wt_1", "DLQ Alert", "dead letter", map[string]any{
		"reason": "wake_ticket_dead_letter", "ticketId": "wt_1",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.RecordTaskBusAlert(ctx, taskID, "bghop:"+taskID+":job_9", "BG Alert", "bg circuit", map[string]any{
		"reason": "bg_wake_circuit_breaker", "jobId": "job_9",
	}); err != nil {
		t.Fatal(err)
	}

	bp, err := st.BusBackplane(ctx)
	if err != nil {
		t.Fatal(err)
	}
	openAlerts, err := st.ListOpenBusAlerts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(bp.RecentAlerts) != 3 || len(openAlerts) != 3 {
		t.Fatalf("expected 3 alerts in backplane (%d) and open list (%d)", len(bp.RecentAlerts), len(openAlerts))
	}

	// 2. ResolveTaskHopAlertsForMessages matches secondary msg_b inside payload_json.msgIds without resolving DLQ/BG alerts.
	nHop, hopEvs, err := st.ResolveTaskHopAlertsForMessages(ctx, taskID, []string{"msg_b"})
	if err != nil || nHop != 1 || len(hopEvs) != 2 {
		t.Fatalf("ResolveTaskHopAlertsForMessages(msg_b) = (%d, len=%d, err=%v)", nHop, len(hopEvs), err)
	}
	openAlerts, _ = st.ListOpenBusAlerts(ctx)
	if len(openAlerts) != 2 {
		t.Fatalf("expected 2 remaining open alerts after hop resolve, got %+v", openAlerts)
	}

	// 3. ResolveBusAlerts rejects empty input, resolves single AlertKey, and resolves remaining alerts by TaskID.
	if _, _, err := st.ResolveBusAlerts(ctx, protocol.ResolveBusAlertRequest{}, protocol.ActorHuman, "human"); err == nil {
		t.Fatalf("expected ErrInvalidInput for empty ResolveBusAlertRequest")
	}
	resSingle, evsSingle, err := st.ResolveBusAlerts(ctx, protocol.ResolveBusAlertRequest{AlertKey: "dlq:wt_1", TaskID: taskID}, protocol.ActorHuman, "human")
	if err != nil || resSingle.ResolvedCount != 1 || len(evsSingle) != 2 {
		t.Fatalf("ResolveBusAlerts single = (%+v, evs=%d, err=%v)", resSingle, len(evsSingle), err)
	}
	resTask, _, err := st.ResolveBusAlerts(ctx, protocol.ResolveBusAlertRequest{TaskID: taskID}, protocol.ActorHuman, "human")
	if err != nil || resTask.ResolvedCount != 1 {
		t.Fatalf("ResolveBusAlerts by task = (%+v, err=%v)", resTask, err)
	}
	if rem, _ := st.ListOpenBusAlerts(ctx); len(rem) != 0 {
		t.Fatalf("expected 0 open alerts after explicit resolve, got %+v", rem)
	}

	// 4. Auto-resolve on human SubmitFollowupAtomic (idle), SteerPendingInput, CreateNextAttempt (retry), DispatchAnnotations.
	reopenAlert := func(key string) {
		t.Helper()
		if _, err := st.RecordTaskBusAlert(ctx, taskID, key, "Auto Alert", "open", map[string]any{"reason": "bg_wake_circuit_breaker"}); err != nil {
			t.Fatal(err)
		}
	}

	// 4a. Human SubmitFollowupAtomic (idle -> creates active attempt) auto-resolves open alert.
	reopenAlert("bghop:" + taskID + ":auto_1")
	sub1, err := st.SubmitFollowupAtomic(ctx, store.SubmitFollowupParams{
		TaskID: taskID, Body: "human stepping in", Mode: protocol.FollowupModeQueue,
		MachineID: "hub-node", Adapter: protocol.AdapterAgy, ActorKind: protocol.ActorHuman, ActorID: "human",
	})
	if err != nil || sub1.Attempt == nil {
		t.Fatalf("SubmitFollowupAtomic: %+v err=%v", sub1, err)
	}
	if rem, _ := st.ListOpenBusAlerts(ctx); len(rem) != 0 {
		t.Fatalf("expected human followup to auto-resolve alert, got %+v", rem)
	}

	// 4b. Enqueue a pending input while active, reopen alert, then SteerPendingInput auto-resolves it.
	pi, _, err := st.EnqueuePendingInput(ctx, taskID, protocol.PendingInputFollowup, protocol.PendingSourceHuman, "steer me", nil, "human")
	if err != nil {
		t.Fatal(err)
	}
	reopenAlert("bghop:" + taskID + ":auto_2")
	if _, _, _, err := st.SteerPendingInput(ctx, taskID, pi.InputID, "human"); err != nil {
		t.Fatalf("SteerPendingInput: %v", err)
	}
	if rem, _ := st.ListOpenBusAlerts(ctx); len(rem) != 0 {
		t.Fatalf("expected SteerPendingInput to auto-resolve alert, got %+v", rem)
	}

	// 4c. ConsumeNextPendingInput (human source) auto-resolves reopened alert.
	if _, err := st.WriteDB().ExecContext(ctx, `UPDATE attempts SET state = 'cancelled', finished_at = 1 WHERE task_id = ?`, taskID); err != nil {
		t.Fatal(err)
	}
	if _, err := st.WriteDB().ExecContext(ctx, `UPDATE tasks SET active_attempt_id = NULL, state = 'in_review' WHERE task_id = ?`, taskID); err != nil {
		t.Fatal(err)
	}
	reopenAlert("bghop:" + taskID + ":auto_3")
	if consumed, att, _, err := st.ConsumeNextPendingInput(ctx, store.ConsumeNextPendingInputParams{
		TaskID: taskID, MachineID: "hub-node", Adapter: protocol.AdapterAgy,
	}); err != nil || consumed == nil || att == nil {
		t.Fatalf("ConsumeNextPendingInput: consumed=%v att=%v err=%v", consumed, att, err)
	}
	if rem, _ := st.ListOpenBusAlerts(ctx); len(rem) != 0 {
		t.Fatalf("expected human ConsumeNextPendingInput to auto-resolve alert, got %+v", rem)
	}

	// 4d. CreateNextAttempt (human retry) auto-resolves reopened alert, while voice_prewarm does NOT.
	if _, err := st.WriteDB().ExecContext(ctx, `UPDATE attempts SET state = 'failed', finished_at = 2 WHERE task_id = ?`, taskID); err != nil {
		t.Fatal(err)
	}
	if _, err := st.WriteDB().ExecContext(ctx, `UPDATE tasks SET active_attempt_id = NULL, state = 'failed' WHERE task_id = ?`, taskID); err != nil {
		t.Fatal(err)
	}
	reopenAlert("bghop:" + taskID + ":auto_4")
	if _, _, _, err := st.CreateNextAttempt(ctx, store.CreateNextAttemptParams{
		TaskID: taskID, MachineID: "hub-node", Adapter: protocol.AdapterAgy,
		TriggerKind: protocol.TriggerRetry, ActorKind: protocol.ActorHuman, ActorID: "human",
	}); err != nil {
		t.Fatalf("CreateNextAttempt retry: %v", err)
	}
	if rem, _ := st.ListOpenBusAlerts(ctx); len(rem) != 0 {
		t.Fatalf("expected human retry CreateNextAttempt to auto-resolve alert, got %+v", rem)
	}

	// 4e. Human DispatchAnnotations auto-resolves reopened alert.
	if _, err := st.WriteDB().ExecContext(ctx, `
		INSERT INTO deliveries (delivery_id, project_id, task_id, attempt_id, source_machine_id, repo_identity, base_sha, head_sha, git_ref, kind, summary, manifest_json, verified_machines_json, ryugi_sync_state, late_arrival, pinned, created_at)
		SELECT 'dlv_auto_ann', 'proj-a', ?, attempt_id, 'hub-node', 'proj-a', 'a', 'b', 'refs/orbit/deliveries/dlv_auto_ann', 'code_diff', 's', '{}', '{}', 'none', 0, 1, 10
		FROM attempts WHERE task_id = ? LIMIT 1
	`, taskID, taskID); err != nil {
		t.Fatal(err)
	}
	ann, _, _, err := st.CreateAnnotation(ctx, store.CreateAnnotationParams{
		DeliveryID: "dlv_auto_ann", Source: protocol.AnnotationSourceDiffDrawer,
		Anchor: protocol.AnnotationAnchor{Path: "a.go", StartLine: 1, EndLine: 1}, Body: "fix", ActorID: "human",
	})
	if err != nil {
		t.Fatal(err)
	}
	reopenAlert("bghop:" + taskID + ":auto_5")
	if _, err := st.DispatchAnnotations(ctx, store.DispatchAnnotationsParams{
		TaskID: taskID, AnnotationIDs: []string{ann.AnnotationID},
		MachineID: "hub-node", Adapter: protocol.AdapterAgy, ActorKind: protocol.ActorHuman, ActorID: "human",
	}); err != nil {
		t.Fatalf("DispatchAnnotations: %v", err)
	}
	if rem, _ := st.ListOpenBusAlerts(ctx); len(rem) != 0 {
		t.Fatalf("expected human DispatchAnnotations to auto-resolve alert, got %+v", rem)
	}
}
