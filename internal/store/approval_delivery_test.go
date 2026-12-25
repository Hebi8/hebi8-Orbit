package store_test

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

func TestDeliveryAttemptedDistinguishesExpiredVsUncertain(t *testing.T) {
	t.Parallel()
	s := openTestStore(t)
	ctx := context.Background()

	// Case 1: approved_pending_delivery with delivery_attempted=0 (never written to WS) -> restart marks EXPIRED (not uncertain)!
	cr1, err := s.CreateTask(ctx, store.CreateTaskParams{
		ProjectID: "proj-a", Goal: "never sent", MachineID: "hub-node", Adapter: protocol.AdapterAgy,
		CreateAttempt: true, LeaseTTLMs: 45000,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.BindAttemptRunnerInstance(ctx, cr1.Attempt.AttemptID, "run_old_1"); err != nil {
		t.Fatal(err)
	}
	_, err = s.IngestOutboxBatch(ctx, "hub-node", "run_old_1", protocol.AttemptOutboxBatchFrame{
		AttemptID: cr1.Attempt.AttemptID, LeaseToken: cr1.Attempt.LeaseToken,
		Items: []protocol.OutboxItem{
			{OutboxSeq: 1, EventID: "b6_p1", FrameType: protocol.OutboxFrameApprovalRequest, Payload: map[string]any{
				"approvalId": "apr_unsent", "payloadSha256": "sha_unsent", "title": "Run tool",
				"options": []map[string]any{{"id": "allow_once", "name": "Allow", "kind": "allow_once"}},
			}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.DecideApproval(ctx, store.DecideApprovalParams{
		ApprovalID: "apr_unsent", OptionID: "allow_once", ExpectedAttemptID: cr1.Attempt.AttemptID,
		ExpectedPayloadSHA256: "sha_unsent", ActorID: "human", DecidedBy: protocol.ApprovalDecidedByHuman,
	}); err != nil {
		t.Fatal(err)
	}
	// Notice: MarkApprovalsDeliveryAttempted is NOT called! Runner restarts with new instance ID:
	if _, err := s.ReconcileRunnerHello(ctx, protocol.RunnerHelloFrame{
		MachineID: "hub-node", RunnerInstanceID: "run_new_1", RunnerVersion: "0.2.0",
	}, 45000); err != nil {
		t.Fatal(err)
	}
	ap1, _ := s.GetApproval(ctx, "apr_unsent")
	att1, _ := s.GetAttemptRecord(ctx, cr1.Attempt.AttemptID)
	if ap1.State != protocol.ApprovalExpired || att1.State != protocol.AttemptExpired {
		t.Fatalf("never-sent approval on restart must become expired (not uncertain), got ap=%s att=%s", ap1.State, att1.State)
	}

	// Case 2: approved_pending_delivery with delivery_attempted=1 -> restart marks UNCERTAIN + needs_verification!
	cr2, err := s.CreateTask(ctx, store.CreateTaskParams{
		ProjectID: "proj-a", Goal: "sent to ws", MachineID: "mac-node", Adapter: protocol.AdapterAgy,
		CreateAttempt: true, LeaseTTLMs: 45000,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.BindAttemptRunnerInstance(ctx, cr2.Attempt.AttemptID, "run_old_2"); err != nil {
		t.Fatal(err)
	}
	_, err = s.IngestOutboxBatch(ctx, "mac-node", "run_old_2", protocol.AttemptOutboxBatchFrame{
		AttemptID: cr2.Attempt.AttemptID, LeaseToken: cr2.Attempt.LeaseToken,
		Items: []protocol.OutboxItem{
			{OutboxSeq: 1, EventID: "b6_p2", FrameType: protocol.OutboxFrameApprovalRequest, Payload: map[string]any{
				"approvalId": "apr_sent", "payloadSha256": "sha_sent", "title": "Run tool",
				"options": []map[string]any{{"id": "allow_once", "name": "Allow", "kind": "allow_once"}},
			}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.DecideApproval(ctx, store.DecideApprovalParams{
		ApprovalID: "apr_sent", OptionID: "allow_once", ExpectedAttemptID: cr2.Attempt.AttemptID,
		ExpectedPayloadSHA256: "sha_sent", ActorID: "human", DecidedBy: protocol.ApprovalDecidedByHuman,
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.MarkApprovalsDeliveryAttempted(ctx, []string{"apr_sent"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ReconcileRunnerHello(ctx, protocol.RunnerHelloFrame{
		MachineID: "mac-node", RunnerInstanceID: "run_new_2", RunnerVersion: "0.2.0",
	}, 45000); err != nil {
		t.Fatal(err)
	}
	ap2, _ := s.GetApproval(ctx, "apr_sent")
	att2, _ := s.GetAttemptRecord(ctx, cr2.Attempt.AttemptID)
	if ap2.State != protocol.ApprovalUncertain || att2.State != protocol.AttemptNeedsVerification {
		t.Fatalf("attempted-delivery approval on restart must become uncertain+needs_verification, got ap=%s att=%s", ap2.State, att2.State)
	}
}

func TestDecideApprovalExpiredCommitsBeforeReturningConflict(t *testing.T) {
	t.Parallel()
	s := openTestStore(t)
	ctx := context.Background()

	cr, err := s.CreateTask(ctx, store.CreateTaskParams{
		ProjectID: "proj-a", Goal: "expired approval", MachineID: "hub-node", Adapter: protocol.AdapterAgy,
		CreateAttempt: true, LeaseTTLMs: 45000,
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.IngestOutboxBatch(ctx, "hub-node", "run_b7", protocol.AttemptOutboxBatchFrame{
		AttemptID: cr.Attempt.AttemptID, LeaseToken: cr.Attempt.LeaseToken,
		Items: []protocol.OutboxItem{
			{OutboxSeq: 1, EventID: "b7_p1", FrameType: protocol.OutboxFrameApprovalRequest, Payload: map[string]any{
				"approvalId": "apr_exp", "payloadSha256": "sha_exp", "title": "Late tool",
				"expiresAt": time.Now().UnixMilli() - 5000,
				"options":   []map[string]any{{"id": "allow_once", "name": "Allow", "kind": "allow_once"}},
			}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	res, err := s.DecideApproval(ctx, store.DecideApprovalParams{
		ApprovalID: "apr_exp", OptionID: "allow_once", ExpectedAttemptID: cr.Attempt.AttemptID,
		ExpectedPayloadSHA256: "sha_exp", ActorID: "human", DecidedBy: protocol.ApprovalDecidedByHuman,
	})
	if !errors.Is(err, store.ErrConflict) || !res.Expired || len(res.Events) == 0 {
		t.Fatalf("expected ErrConflict + Expired=true + committed events, got res=%+v err=%v", res, err)
	}
	// Re-read DB to prove expired transition was COMMITTED and NOT rolled back!
	ap, err := s.GetApproval(ctx, "apr_exp")
	if err != nil || ap.State != protocol.ApprovalExpired {
		t.Fatalf("expired approval state was rolled back! got %+v err=%v", ap, err)
	}
	var inboxState string
	_ = s.ReadDB().QueryRowContext(ctx, `SELECT state FROM inbox_items WHERE inbox_id = 'inb:apr:apr_exp'`).Scan(&inboxState)
	if inboxState != string(protocol.InboxResolved) {
		t.Fatalf("expected inbox card resolved on expiry commit, got %s", inboxState)
	}
}

func TestApprovalAckStrictBinding(t *testing.T) {
	t.Parallel()
	s := openTestStore(t)
	ctx := context.Background()

	cr1, _ := s.CreateTask(ctx, store.CreateTaskParams{
		ProjectID: "proj-a", Goal: "t1", MachineID: "hub-node", Adapter: protocol.AdapterAgy, CreateAttempt: true, LeaseTTLMs: 45000,
	})
	cr2, _ := s.CreateTask(ctx, store.CreateTaskParams{
		ProjectID: "proj-a", Goal: "t2", MachineID: "hub-node", Adapter: protocol.AdapterAgy, CreateAttempt: true, LeaseTTLMs: 45000,
	})
	_ = s.BindAttemptRunnerInstance(ctx, cr1.Attempt.AttemptID, "run_b8")
	_ = s.BindAttemptRunnerInstance(ctx, cr2.Attempt.AttemptID, "run_b8")

	_, err := s.IngestOutboxBatch(ctx, "hub-node", "run_b8", protocol.AttemptOutboxBatchFrame{
		AttemptID: cr1.Attempt.AttemptID, LeaseToken: cr1.Attempt.LeaseToken,
		Items: []protocol.OutboxItem{
			{OutboxSeq: 1, EventID: "b8_p1", FrameType: protocol.OutboxFrameApprovalRequest, Payload: map[string]any{
				"approvalId": "apr_b8", "payloadSha256": "sha_b8", "title": "Tool",
				"options": []map[string]any{{"id": "allow_once", "name": "Allow", "kind": "allow_once"}},
			}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	dec, err := s.DecideApproval(ctx, store.DecideApprovalParams{
		ApprovalID: "apr_b8", OptionID: "allow_once", ExpectedAttemptID: cr1.Attempt.AttemptID,
		ExpectedPayloadSHA256: "sha_b8", ActorID: "human", DecidedBy: protocol.ApprovalDecidedByHuman,
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Cross-attempt approval_ack from att2 MUST be ignored!
	_, _ = s.IngestOutboxBatch(ctx, "hub-node", "run_b8", protocol.AttemptOutboxBatchFrame{
		AttemptID: cr2.Attempt.AttemptID, LeaseToken: cr2.Attempt.LeaseToken,
		Items: []protocol.OutboxItem{
			{OutboxSeq: 1, EventID: "b8_cross", FrameType: protocol.OutboxFrameApprovalAck, Payload: map[string]any{
				"approvalId": "apr_b8", "decisionId": dec.Approval.DecisionID, "optionId": "allow_once",
			}},
		},
	})
	ap, _ := s.GetApproval(ctx, "apr_b8")
	if ap.State != protocol.ApprovalApprovedPendingDelivery {
		t.Fatalf("cross-attempt ACK illegally consumed approval: %s", ap.State)
	}

	// 2. Empty decisionId via outbox MUST be ignored!
	_, _ = s.IngestOutboxBatch(ctx, "hub-node", "run_b8", protocol.AttemptOutboxBatchFrame{
		AttemptID: cr1.Attempt.AttemptID, LeaseToken: cr1.Attempt.LeaseToken,
		Items: []protocol.OutboxItem{
			{OutboxSeq: 2, EventID: "b8_empty", FrameType: protocol.OutboxFrameApprovalAck, Payload: map[string]any{
				"approvalId": "apr_b8", "decisionId": "", "optionId": "allow_once",
			}},
		},
	})
	ap, _ = s.GetApproval(ctx, "apr_b8")
	if ap.State != protocol.ApprovalApprovedPendingDelivery {
		t.Fatalf("empty decisionId ACK illegally consumed approval: %s", ap.State)
	}

	// 3. Wrong machine / wrong runnerInstanceId via ReconcileRunnerHello MUST NOT consume!
	_, _ = s.ReconcileRunnerHello(ctx, protocol.RunnerHelloFrame{
		MachineID: "mac-node", RunnerInstanceID: "run_b8",
		HandledApprovalDecisions: []protocol.HandledApprovalDecision{
			{ApprovalID: "apr_b8", DecisionID: dec.Approval.DecisionID, AttemptID: cr1.Attempt.AttemptID, Outcome: protocol.ApprovalConsumedAllowed},
		},
	}, 45000)
	ap, _ = s.GetApproval(ctx, "apr_b8")
	if ap.State != protocol.ApprovalApprovedPendingDelivery {
		t.Fatalf("wrong-machine runner.hello illegally consumed approval: %s", ap.State)
	}

	// 4. Exact matching (machineID, runnerInstanceID, attemptID, decisionId) succeeds!
	_, err = s.IngestOutboxBatch(ctx, "hub-node", "run_b8", protocol.AttemptOutboxBatchFrame{
		AttemptID: cr1.Attempt.AttemptID, LeaseToken: cr1.Attempt.LeaseToken,
		Items: []protocol.OutboxItem{
			{OutboxSeq: 3, EventID: "b8_ok", FrameType: protocol.OutboxFrameApprovalAck, Payload: map[string]any{
				"approvalId": "apr_b8", "decisionId": dec.Approval.DecisionID, "optionId": "allow_once",
			}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	ap, _ = s.GetApproval(ctx, "apr_b8")
	if ap.State != protocol.ApprovalConsumedAllowed {
		t.Fatalf("exact matching ACK failed to consume approval: %s", ap.State)
	}
}

func TestLegacyV2ApprovedPendingDeliveryBackfillsDeliveryAttempted(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "legacy-v2.sqlite")
	rawDB, err := sql.Open("sqlite3", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rawDB.Exec(store.BuildSchemaDDL()); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UnixMilli()
	_, err = rawDB.Exec(`INSERT INTO schema_migrations (version, applied_at) VALUES (1, ?)`, now)
	if err != nil {
		t.Fatal(err)
	}
	_, err = rawDB.Exec(`INSERT INTO machines (machine_id, transport_mode, status, capabilities_json, resources_json, updated_at) VALUES ('hub-node', 'local_ws', 'online', '[]', '{}', ?)`, now)
	if err != nil {
		t.Fatal(err)
	}
	_, err = rawDB.Exec(`INSERT INTO projects (project_id, display_name, repo_identity, default_branch, mirror_bare_path, config_json, archived, updated_at) VALUES ('proj-a', 'proj-a', 'github.com/org/a', 'main', '/tmp/m.git', '{}', 0, ?)`, now)
	if err != nil {
		t.Fatal(err)
	}
	_, err = rawDB.Exec(`INSERT INTO tasks (task_id, project_id, title, goal, state, required_capability, preferred_adapter, created_by, version, created_at, updated_at) VALUES ('tsk_v2', 'proj-a', 'v2', 'g', 'waiting_approval', 'primary-dev', 'agy', 'human', 1, ?, ?)`, now, now)
	if err != nil {
		t.Fatal(err)
	}
	_, err = rawDB.Exec(`INSERT INTO attempts (attempt_id, task_id, project_id, attempt_no, machine_id, adapter, trigger_kind, trigger_payload_json, state, lease_token, lease_expires_at, started_at) VALUES ('att_v2', 'tsk_v2', 'proj-a', 1, 'hub-node', 'agy', 'initial', '{}', 'waiting_approval', 'lt1', ?, ?)`, now+60000, now)
	if err != nil {
		t.Fatal(err)
	}
	_, err = rawDB.Exec(`UPDATE tasks SET active_attempt_id = 'att_v2' WHERE task_id = 'tsk_v2'`)
	if err != nil {
		t.Fatal(err)
	}
	_, err = rawDB.Exec(`INSERT INTO approvals (approval_id, project_id, task_id, attempt_id, kind, action_name, target_env, input_sha, payload_json, payload_sha256, options_json, requested_by, state, decision_id, selected_option_id, decided_by, expires_at, created_at) VALUES ('apr_v2', 'proj-a', 'tsk_v2', 'att_v2', 'acp_tool_permission', 'run_command', '', '', '{}', 'sha1', '[]', 'agent', 'approved_pending_delivery', 'dec_v2', 'allow', 'human', ?, ?)`, now+60000, now)
	if err != nil {
		t.Fatal(err)
	}
	_ = rawDB.Close()

	// Open with upgraded store -> v3 migration MUST backfill delivery_attempted=1!
	s, err := store.Open(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	ap, err := s.GetApproval(ctx, "apr_v2")
	if err != nil || !ap.DeliveryAttempted {
		t.Fatalf("expected legacy v2 approved_pending_delivery backfilled with DeliveryAttempted=true, got %+v err=%v", ap, err)
	}
	// New runner instance reconnect -> MUST enter uncertain + needs_verification, NOT expired!
	_, err = s.ReconcileRunnerHello(ctx, protocol.RunnerHelloFrame{
		MachineID: "hub-node", RunnerInstanceID: "run_new",
	}, 45000)
	if err != nil {
		t.Fatal(err)
	}
	apAfter, _ := s.GetApproval(ctx, "apr_v2")
	attAfter, _ := s.GetAttemptRecord(ctx, "att_v2")
	if apAfter.State != protocol.ApprovalUncertain || attAfter.State != protocol.AttemptNeedsVerification {
		t.Fatalf("legacy v2 approval after runner restart must become uncertain/needs_verification, got ap=%s att=%s", apAfter.State, attAfter.State)
	}
}

func TestScanExpiredApprovalsAndReconcileExpiredLiveHandle(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openTestStore(t)
	_, _, _ = setupRealMirror(t, s, "proj-a")
	cr, _ := s.CreateTask(ctx, store.CreateTaskParams{
		ProjectID: "proj-a", Goal: "b7 scan", MachineID: "hub-node", Adapter: protocol.AdapterAgy,
		CreateAttempt: true, LeaseTTLMs: 60000,
	})
	att := cr.Attempt
	_ = s.BindAttemptRunnerInstance(ctx, att.AttemptID, "run_b7")
	pastExp := time.Now().Add(-5 * time.Second).UnixMilli()
	_, err := s.IngestOutboxBatch(ctx, "hub-node", "run_b7", protocol.AttemptOutboxBatchFrame{
		AttemptID: att.AttemptID, LeaseToken: att.LeaseToken,
		Items: []protocol.OutboxItem{
			{OutboxSeq: 1, EventID: "b7_req", FrameType: protocol.OutboxFrameApprovalRequest, Payload: map[string]any{
				"approvalId": "apr_b7_scan", "actionName": "run_command", "payloadSha256": "sha_b7",
				"expiresAt": pastExp, "options": []map[string]any{{"id": "allow", "label": "Allow", "kind": "allow_once"}},
			}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	notices, evs, err := s.ScanExpiredApprovals(ctx, time.Now().UnixMilli())
	if err != nil || len(notices) != 1 || notices[0].Decision.ApprovalID != "apr_b7_scan" || !notices[0].Decision.Expired || len(evs) == 0 {
		t.Fatalf("expected ScanExpiredApprovals to expire apr_b7_scan, got notices=%+v evs=%d err=%v", notices, len(evs), err)
	}
	// If runner was offline during scan and reconnects still holding apr_b7_scan live -> ReconcileRunnerHello MUST redeliver Expired=true!
	rec, err := s.ReconcileRunnerHello(ctx, protocol.RunnerHelloFrame{
		MachineID: "hub-node", RunnerInstanceID: "run_b7",
		LiveAttempts:           []protocol.LiveAttemptInfo{{AttemptID: att.AttemptID, LeaseToken: att.LeaseToken, State: protocol.AttemptWaitingApproval}},
		LivePendingApprovalIDs: []string{"apr_b7_scan"},
	}, 60000)
	if err != nil || len(rec.Reconcile.RedeliverApprovals) != 1 || !rec.Reconcile.RedeliverApprovals[0].Expired {
		t.Fatalf("expected Expired=true redeliver for live expired approval handle, got %+v err=%v", rec.Reconcile, err)
	}
}

func TestTerminalAttemptsAndRPCCancelClearApprovalsAndOrphanScanHealsZombies(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openTestStore(t)

	parent, err := s.CreateTask(ctx, store.CreateTaskParams{
		ProjectID: "proj-a", Title: "Parent", Goal: "Coordinate children", MachineID: "hub-node",
		Adapter: protocol.AdapterAgy, CreateAttempt: true, LeaseTTLMs: 60000,
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. AttemptSucceeded expires leftover pending approval, closes inb:apr:*, emits EventApprovalExpired (VisibilityInbox),
	//    and clears openApprovalCount / pendingChildApprovals.
	child1, err := s.CreateTask(ctx, store.CreateTaskParams{
		ProjectID: "proj-a", ParentTaskID: parent.Task.TaskID, Title: "Child Succeed", Goal: "Run",
		MachineID: "hub-node", Adapter: protocol.AdapterAgy, CreateAttempt: true, LeaseTTLMs: 60000,
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = s.BindAttemptRunnerInstance(ctx, child1.Attempt.AttemptID, "run_z1")
	if _, err := s.IngestOutboxBatch(ctx, "hub-node", "run_z1", protocol.AttemptOutboxBatchFrame{
		AttemptID: child1.Attempt.AttemptID, LeaseToken: child1.Attempt.LeaseToken,
		Items: []protocol.OutboxItem{
			{OutboxSeq: 1, EventID: "z1_req", FrameType: protocol.OutboxFrameApprovalRequest, Payload: map[string]any{
				"approvalId": "apr_z1", "actionName": "run_command", "payloadSha256": "sha_z1",
				"options": []map[string]any{{"id": "allow", "label": "Allow", "kind": "allow_once"}},
			}},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if pTask, _ := s.GetTask(ctx, parent.Task.TaskID); pTask.PendingChildApprovals != 1 {
		t.Fatalf("expected pendingChildApprovals=1 while active pending, got %d", pTask.PendingChildApprovals)
	}
	ing1, err := s.IngestOutboxBatch(ctx, "hub-node", "run_z1", protocol.AttemptOutboxBatchFrame{
		AttemptID: child1.Attempt.AttemptID, LeaseToken: child1.Attempt.LeaseToken,
		Items: []protocol.OutboxItem{
			{OutboxSeq: 2, EventID: "z1_fin", FrameType: protocol.OutboxFrameState, Payload: map[string]any{
				"state": string(protocol.AttemptSucceeded), "stopReason": "end_turn",
			}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	ap1, _ := s.GetApproval(ctx, "apr_z1")
	if ap1.State != protocol.ApprovalExpired {
		t.Fatalf("AttemptSucceeded must expire leftover pending approval, got %s", ap1.State)
	}
	var inb1 string
	_ = s.ReadDB().QueryRowContext(ctx, `SELECT state FROM inbox_items WHERE inbox_id = 'inb:apr:apr_z1'`).Scan(&inb1)
	if inb1 != string(protocol.InboxResolved) {
		t.Fatalf("expected inb:apr:apr_z1 resolved on AttemptSucceeded, got %s", inb1)
	}
	sawExpEv := false
	for _, ev := range ing1.Events {
		if ev.Kind == protocol.EventApprovalExpired && ev.Visibility == protocol.VisibilityInbox && ev.Payload["approvalId"] == "apr_z1" {
			sawExpEv = true
		}
	}
	if !sawExpEv {
		t.Fatalf("expected EventApprovalExpired (VisibilityInbox) on AttemptSucceeded, got %+v", ing1.Events)
	}
	if pTask, _ := s.GetTask(ctx, parent.Task.TaskID); pTask.PendingChildApprovals != 0 {
		t.Fatalf("expected pendingChildApprovals=0 after AttemptSucceeded, got %d", pTask.PendingChildApprovals)
	}
	if children, _ := s.ListChildTasks(ctx, parent.Task.TaskID, false); len(children) != 1 || children[0].OpenApprovalCount != 0 {
		t.Fatalf("expected child openApprovalCount=0 after AttemptSucceeded, got %+v", children)
	}

	// 2. AttemptNeedsVerification also expires leftover pending approval & emits EventApprovalExpired.
	child2, err := s.CreateTask(ctx, store.CreateTaskParams{
		ProjectID: "proj-a", ParentTaskID: parent.Task.TaskID, Title: "Child Verify", Goal: "Run",
		MachineID: "hub-node", Adapter: protocol.AdapterAgy, CreateAttempt: true, LeaseTTLMs: 60000,
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = s.BindAttemptRunnerInstance(ctx, child2.Attempt.AttemptID, "run_z2")
	if _, err := s.IngestOutboxBatch(ctx, "hub-node", "run_z2", protocol.AttemptOutboxBatchFrame{
		AttemptID: child2.Attempt.AttemptID, LeaseToken: child2.Attempt.LeaseToken,
		Items: []protocol.OutboxItem{
			{OutboxSeq: 1, EventID: "z2_req", FrameType: protocol.OutboxFrameApprovalRequest, Payload: map[string]any{
				"approvalId": "apr_z2", "actionName": "run_command", "payloadSha256": "sha_z2",
				"options": []map[string]any{{"id": "allow", "label": "Allow", "kind": "allow_once"}},
			}},
			{OutboxSeq: 2, EventID: "z2_nv", FrameType: protocol.OutboxFrameState, Payload: map[string]any{
				"state": string(protocol.AttemptNeedsVerification), "errorDetail": "manual check required",
			}},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if ap2, _ := s.GetApproval(ctx, "apr_z2"); ap2.State != protocol.ApprovalExpired {
		t.Fatalf("AttemptNeedsVerification must expire pending approval, got %s", ap2.State)
	}

	// 3. Runner RPC-cancelled approval_ack immediately clears approval & restores waiting_approval -> running mid-turn.
	child3, err := s.CreateTask(ctx, store.CreateTaskParams{
		ProjectID: "proj-a", ParentTaskID: parent.Task.TaskID, Title: "Child RPC Cancel", Goal: "Run",
		MachineID: "hub-node", Adapter: protocol.AdapterAgy, CreateAttempt: true, LeaseTTLMs: 60000,
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = s.BindAttemptRunnerInstance(ctx, child3.Attempt.AttemptID, "run_z3")
	if _, err := s.IngestOutboxBatch(ctx, "hub-node", "run_z3", protocol.AttemptOutboxBatchFrame{
		AttemptID: child3.Attempt.AttemptID, LeaseToken: child3.Attempt.LeaseToken,
		Items: []protocol.OutboxItem{
			{OutboxSeq: 1, EventID: "z3_req", FrameType: protocol.OutboxFrameApprovalRequest, Payload: map[string]any{
				"approvalId": "apr_z3", "actionName": "run_command", "payloadSha256": "sha_z3",
				"resumeState": string(protocol.ResumeStateRunning),
				"options":     []map[string]any{{"id": "allow", "label": "Allow", "kind": "allow_once"}},
			}},
		},
	}); err != nil {
		t.Fatal(err)
	}
	ingCancel, err := s.IngestOutboxBatch(ctx, "hub-node", "run_z3", protocol.AttemptOutboxBatchFrame{
		AttemptID: child3.Attempt.AttemptID, LeaseToken: child3.Attempt.LeaseToken,
		Items: []protocol.OutboxItem{
			{OutboxSeq: 2, EventID: "z3_rpc_cancel", FrameType: protocol.OutboxFrameApprovalAck, Payload: map[string]any{
				"approvalId": "apr_z3", "outcome": string(protocol.ApprovalExpired), "rpcCancelled": true,
			}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if ap3, _ := s.GetApproval(ctx, "apr_z3"); ap3.State != protocol.ApprovalExpired {
		t.Fatalf("rpcCancelled approval_ack must immediately expire pending approval, got %s", ap3.State)
	}
	if t3, _ := s.GetTask(ctx, child3.Task.TaskID); t3.State != protocol.TaskStateRunning {
		t.Fatalf("rpcCancelled approval_ack must restore task state to running, got %s", t3.State)
	}
	if a3, _ := s.GetAttemptRecord(ctx, child3.Attempt.AttemptID); a3.State != protocol.AttemptRunning {
		t.Fatalf("rpcCancelled approval_ack must restore attempt state to running, got %s", a3.State)
	}
	sawCancelExp := false
	for _, ev := range ingCancel.Events {
		if ev.Kind == protocol.EventApprovalExpired && ev.Visibility == protocol.VisibilityInbox && ev.Payload["approvalId"] == "apr_z3" {
			sawCancelExp = true
		}
	}
	if !sawCancelExp {
		t.Fatalf("expected EventApprovalExpired from rpcCancelled ack, got %+v", ingCancel.Events)
	}

	// 4. Historical zombie approval left pending on an already-terminated attempt with future expires_at:
	//    SQL subqueries already report 0 AND ScanExpiredApprovals self-heals the DB & inbox cleanly.
	now := time.Now().UnixMilli()
	futureExp := now + int64((30 * time.Minute).Milliseconds())
	if _, err := s.WriteDB().ExecContext(ctx, `
		INSERT INTO approvals (
			approval_id, project_id, task_id, attempt_id, kind, action_name, target_env,
			input_sha, payload_json, payload_sha256, options_json, requested_by, state, expires_at, created_at
		) VALUES ('apr_zombie_hist', 'proj-a', ?, ?, 'acp_tool_permission', 'run_command', 'hub-node:worktree',
		          '', '{}', 'sha_zombie', '[]', 'agent', 'pending', ?, ?)
	`, child1.Task.TaskID, child1.Attempt.AttemptID, futureExp, now); err != nil {
		t.Fatal(err)
	}
	if _, err := s.WriteDB().ExecContext(ctx, `
		INSERT INTO inbox_items (inbox_id, project_id, task_id, category, ref_id, title, summary, priority, state, created_at, updated_at)
		VALUES ('inb:apr:apr_zombie_hist', 'proj-a', ?, 'approval_pending', 'apr_zombie_hist', 'Zombie', 'Zombie', 1, 'open', ?, ?)
	`, child1.Task.TaskID, now, now); err != nil {
		t.Fatal(err)
	}

	// Even before scan, active-attempt SQL gate reports 0 pending approvals for terminated child1.
	if pTask, _ := s.GetTask(ctx, parent.Task.TaskID); pTask.PendingChildApprovals != 0 {
		t.Fatalf("expected pendingChildApprovals=0 for zombie on finished child, got %d", pTask.PendingChildApprovals)
	}
	if children, _ := s.ListChildTasks(ctx, parent.Task.TaskID, false); children[0].OpenApprovalCount != 0 {
		t.Fatalf("expected openApprovalCount=0 for zombie on finished child, got %d", children[0].OpenApprovalCount)
	}

	notices, evs, err := s.ScanExpiredApprovals(ctx, now)
	if err != nil {
		t.Fatalf("ScanExpiredApprovals: %v", err)
	}
	if len(notices) != 0 {
		t.Fatalf("terminal-attempt zombie scan should not emit live Runner unblock notices, got %+v", notices)
	}
	if len(evs) != 1 || evs[0].Kind != protocol.EventApprovalExpired || evs[0].Payload["approvalId"] != "apr_zombie_hist" {
		t.Fatalf("expected ScanExpiredApprovals to heal apr_zombie_hist, got evs=%+v", evs)
	}
	if apZ, _ := s.GetApproval(ctx, "apr_zombie_hist"); apZ.State != protocol.ApprovalExpired {
		t.Fatalf("expected apr_zombie_hist state=expired, got %s", apZ.State)
	}
	var inbZ string
	_ = s.ReadDB().QueryRowContext(ctx, `SELECT state FROM inbox_items WHERE inbox_id = 'inb:apr:apr_zombie_hist'`).Scan(&inbZ)
	if inbZ != string(protocol.InboxResolved) {
		t.Fatalf("expected inb:apr:apr_zombie_hist resolved by scan, got %s", inbZ)
	}
}
