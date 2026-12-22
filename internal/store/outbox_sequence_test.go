package store_test

import (
	"context"
	"testing"
	"time"

	_ "github.com/ncruces/go-sqlite3/driver"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

func TestStore_OutboxGapAndLateHistoryIsolation(t *testing.T) {
	t.Parallel()
	s := openTestStore(t)
	ctx := context.Background()
	mirrorPath, workRepo, baseSHA := setupRealMirror(t, s, "proj-a")
	headBase := pushMirrorCommit(t, mirrorPath, workRepo, "dlv_base", "package main\n// base delivery\nfunc main() {}\n")
	headLate := pushMirrorCommit(t, mirrorPath, workRepo, "dlv_late_att1", "package main\n// late delivery\nfunc main() {}\n")

	// Seed task with att_1
	created, err := s.CreateTask(ctx, store.CreateTaskParams{
		ProjectID:     "proj-a",
		Goal:          "R4a store test",
		MachineID:     "mac-node",
		Adapter:       protocol.AdapterAgy,
		CreateAttempt: true,
		LeaseTTLMs:    45000,
	})
	if err != nil {
		t.Fatal(err)
	}
	tid := created.Task.TaskID
	att1 := created.Attempt

	// 1. Send outboxSeq = 1 -> acked=1
	r1, err := s.IngestOutboxBatch(ctx, "mac-node", "run_1", protocol.AttemptOutboxBatchFrame{
		AttemptID:  att1.AttemptID,
		LeaseToken: att1.LeaseToken,
		Items: []protocol.OutboxItem{
			{OutboxSeq: 1, EventID: "ev_1", FrameType: protocol.OutboxFrameState, Payload: map[string]any{"state": "running", "baseSha": baseSHA}},
		},
	})
	if err != nil || r1.AckedOutboxSeq != 1 || r1.AcceptedMode != protocol.OutboxModeActive {
		t.Fatalf("unexpected seq 1 ingest: %+v err=%v", r1, err)
	}

	// 2. Skip seq=2 and send seq=3 -> Hub MUST refuse to jump gap and stay at acked=1!
	rGap, err := s.IngestOutboxBatch(ctx, "mac-node", "run_1", protocol.AttemptOutboxBatchFrame{
		AttemptID:  att1.AttemptID,
		LeaseToken: att1.LeaseToken,
		Items: []protocol.OutboxItem{
			{OutboxSeq: 3, EventID: "ev_3", FrameType: protocol.OutboxFrameEvents, Payload: map[string]any{"kind": "acp.message_batch", "visibility": "raw_acp", "payload": map[string]any{"text": "gap"}}},
		},
	})
	if err != nil || rGap.AckedOutboxSeq != 1 {
		t.Fatalf("gap protection failed: expected acked=1, got %+v err=%v", rGap, err)
	}

	// 3. Deliver seq=1 (dup), 2, 3 -> advances strictly to 3
	rFill, err := s.IngestOutboxBatch(ctx, "mac-node", "run_1", protocol.AttemptOutboxBatchFrame{
		AttemptID:  att1.AttemptID,
		LeaseToken: att1.LeaseToken,
		Items: []protocol.OutboxItem{
			{OutboxSeq: 1, EventID: "ev_1", FrameType: protocol.OutboxFrameState, Payload: map[string]any{"state": "running"}},
			{OutboxSeq: 2, EventID: "ev_2", FrameType: protocol.OutboxFrameDeliveryPublished, Payload: map[string]any{
				"deliveryId": "dlv_base",
				"baseSha":    baseSHA,
				"headSha":    headBase,
				"summary":    "initial delivery",
			}},
			{OutboxSeq: 3, EventID: "ev_3", FrameType: protocol.OutboxFrameEvents, Payload: map[string]any{"kind": "acp.message_batch", "visibility": "raw_acp", "payload": map[string]any{"text": "filled"}}},
		},
	})
	if err != nil || rFill.AckedOutboxSeq != 3 {
		t.Fatalf("expected acked=3 after filling gap, got %+v err=%v", rFill, err)
	}

	// Create an open annotation anchored on dlv_base
	ann, _, _, err := s.CreateAnnotation(ctx, store.CreateAnnotationParams{
		DeliveryID: "dlv_base",
		Source:     protocol.AnnotationSourceDiffDrawer,
		Anchor:     protocol.AnnotationAnchor{Path: "main.go", StartLine: 1, EndLine: 2},
		Body:       "Fix edge case",
	})
	if err != nil {
		t.Fatal(err)
	}

	// 4. Expire att_1 via lease timeout scanner
	if err := s.UpdateAttemptLeaseExpiry(ctx, att1.AttemptID, time.Now().UnixMilli()-5000); err != nil {
		t.Fatal(err)
	}
	expired, _, err := s.ScanExpiredAttempts(ctx, time.Now().UnixMilli())
	if err != nil || len(expired) != 1 || expired[0] != att1.AttemptID {
		t.Fatalf("expected att1 expired, got %v err=%v", expired, err)
	}

	// 5. Dispatch annotation -> starts att_2 owning ann (status='queued', triggered_attempt_id=att_2)
	dispRes, err := s.DispatchAnnotations(ctx, store.DispatchAnnotationsParams{
		TaskID:        tid,
		AnnotationIDs: []string{ann.AnnotationID},
		MachineID:     "mac-node",
		Adapter:       protocol.AdapterAgy,
	})
	if err != nil || dispRes.Attempt == nil {
		t.Fatalf("DispatchAnnotations failed: %+v err=%v", dispRes, err)
	}
	att2 := dispRes.Attempt

	// 6. Late arrival from expired att_1 (delivery_published + state=succeeded)
	usage := protocol.TokenUsage{Input: 321, Output: 9, CachedRead: 11, CachedWrite: 23, Thought: 5}
	lateRes, err := s.IngestOutboxBatch(ctx, "mac-node", "run_1", protocol.AttemptOutboxBatchFrame{
		AttemptID:  att1.AttemptID,
		LeaseToken: att1.LeaseToken,
		Items: []protocol.OutboxItem{
			{OutboxSeq: 4, EventID: "ev_late_dlv", FrameType: protocol.OutboxFrameDeliveryPublished, Payload: map[string]any{
				"deliveryId": "dlv_late_att1",
				"baseSha":    baseSHA,
				"headSha":    headLate,
				"summary":    "late delivery from att1",
			}},
			{OutboxSeq: 5, EventID: "ev_late_done", FrameType: protocol.OutboxFrameState, Payload: map[string]any{
				"state":            "succeeded",
				"tokenUsage":       usage,
				"completionSource": "explicit_deliver",
			}},
		},
	})
	if err != nil {
		t.Fatalf("late_history ingest failed: %v", err)
	}
	if lateRes.AcceptedMode != protocol.OutboxModeLateHistory || lateRes.AckedOutboxSeq != 5 {
		t.Fatalf("expected late_history acked=5, got %+v", lateRes)
	}

	lateAttempt, err := s.GetAttemptRecord(ctx, att1.AttemptID)
	if err != nil || lateAttempt.TokenUsage == nil || *lateAttempt.TokenUsage != usage {
		t.Fatalf("late usage = %+v, err=%v", lateAttempt.TokenUsage, err)
	}
	if len(lateRes.Events) == 0 || lateRes.Events[len(lateRes.Events)-1].Payload["tokenUsage"] == nil {
		t.Fatal("missing usage in late audit event")
	}

	// Verify ALL strict R4a invariants:
	// (a) Late delivery archived with late_arrival=1
	lateDlv, _, _, _, err := s.GetDeliveryDetail(ctx, "dlv_late_att1")
	if err != nil || !lateDlv.LateArrival {
		t.Fatalf("expected late delivery archived with late_arrival=true, got %+v err=%v", lateDlv, err)
	}
	// (b) tasks.active_attempt_id STILL points to att_2 and latest_delivery_id STILL points to dlv_base!
	taskNow, err := s.GetTask(ctx, tid)
	if err != nil {
		t.Fatal(err)
	}
	if taskNow.ActiveAttemptID != att2.AttemptID {
		t.Fatalf("late arrival overwrote active_attempt_id: want %s, got %s", att2.AttemptID, taskNow.ActiveAttemptID)
	}
	if taskNow.LatestDeliveryID != "dlv_base" {
		t.Fatalf("late arrival overwrote latest_delivery_id: want dlv_base, got %s", taskNow.LatestDeliveryID)
	}
	// (c) NO inbox card created for dlv_late_att1
	var lateInboxCount int
	if err := s.ReadDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM inbox_items WHERE inbox_id = 'inb:dlv:dlv_late_att1'`).Scan(&lateInboxCount); err != nil {
		t.Fatal(err)
	}
	if lateInboxCount != 0 {
		t.Fatalf("late arrival illegally created inbox card")
	}
	// (d) att_2's queued annotation MUST remain 'queued' (NEVER marked addressed by att_1!)
	var annStatus string
	var trigAtt string
	if err := s.ReadDB().QueryRowContext(ctx, `SELECT status, triggered_attempt_id FROM annotations WHERE annotation_id = ?`, ann.AnnotationID).Scan(&annStatus, &trigAtt); err != nil {
		t.Fatal(err)
	}
	if annStatus != string(protocol.AnnotationQueued) || trigAtt != att2.AttemptID {
		t.Fatalf("late arrival corrupted att_2 annotation: status=%s triggered_attempt_id=%s", annStatus, trigAtt)
	}
}

func TestStore_LateCancelUsageAndConditionalSessionLock(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	setupRealMirror(t, s, "proj-a")

	created, err := s.CreateTask(ctx, store.CreateTaskParams{
		ProjectID:     "proj-a",
		Goal:          "late cancel backfill",
		MachineID:     "mac-node",
		Adapter:       protocol.AdapterAgy,
		CreateAttempt: true,
		LeaseTTLMs:    45000,
	})
	if err != nil {
		t.Fatal(err)
	}
	att := created.Attempt

	// Move attempt to running with old provider session id, then cancel it.
	if _, err := s.IngestOutboxBatch(ctx, "mac-node", "run_1", protocol.AttemptOutboxBatchFrame{
		AttemptID:  att.AttemptID,
		LeaseToken: att.LeaseToken,
		Items: []protocol.OutboxItem{
			{OutboxSeq: 1, EventID: "ev_run", FrameType: protocol.OutboxFrameState, Payload: map[string]any{"state": "running", "providerSessionId": "old-sid"}},
			{OutboxSeq: 2, EventID: "ev_cancel", FrameType: protocol.OutboxFrameState, Payload: map[string]any{"state": "cancelled", "sessionLocked": false}},
		},
	}); err != nil {
		t.Fatal(err)
	}

	// Late usage event backfills attempts.token_usage_json without altering state.
	usage := protocol.TokenUsage{Input: 42, Output: 8, CachedRead: 100}
	if _, err := s.IngestOutboxBatch(ctx, "mac-node", "run_1", protocol.AttemptOutboxBatchFrame{
		AttemptID:  att.AttemptID,
		LeaseToken: att.LeaseToken,
		Items: []protocol.OutboxItem{
			{OutboxSeq: 3, EventID: "evt_cancel_usage_" + att.AttemptID, FrameType: protocol.OutboxFrameEvents, Payload: map[string]any{
				"kind":       string(protocol.EventAttemptStateChanged),
				"visibility": string(protocol.VisibilityAudit),
				"actorKind":  string(protocol.ActorSystem),
				"actorId":    "runner",
				"payload": map[string]any{
					"tokenUsage":        usage,
					"providerSessionId": "old-sid",
				},
			}},
		},
	}); err != nil {
		t.Fatal(err)
	}
	gotAtt, err := s.GetAttemptRecord(ctx, att.AttemptID)
	if err != nil || gotAtt.State != protocol.AttemptCancelled || gotAtt.TokenUsage == nil || *gotAtt.TokenUsage != usage {
		t.Fatalf("unexpected attempt after late usage: state=%s usage=%+v err=%v", gotAtt.State, gotAtt.TokenUsage, err)
	}

	// Simulate a newer provider session already bound to the same wb_session_id.
	if _, err := s.WriteDB().ExecContext(ctx, `UPDATE agent_sessions SET provider_session_id = 'new-sid', locked = 0, runtime_state = 'live' WHERE wb_session_id = ?`, att.WBSessionID); err != nil {
		t.Fatal(err)
	}

	// Late lock targeting old-sid MUST NOT clobber new-sid.
	if _, err := s.IngestOutboxBatch(ctx, "mac-node", "run_1", protocol.AttemptOutboxBatchFrame{
		AttemptID:  att.AttemptID,
		LeaseToken: att.LeaseToken,
		Items: []protocol.OutboxItem{
			{OutboxSeq: 4, EventID: "evt_cancel_lock_" + att.AttemptID, FrameType: protocol.OutboxFrameEvents, Payload: map[string]any{
				"kind":       string(protocol.EventAttemptStateChanged),
				"visibility": string(protocol.VisibilityAudit),
				"actorKind":  string(protocol.ActorSystem),
				"actorId":    "runner",
				"payload": map[string]any{
					"sessionLocked":     true,
					"providerSessionId": "old-sid",
				},
			}},
		},
	}); err != nil {
		t.Fatal(err)
	}
	var locked int
	var runtimeState, provSID string
	if err := s.ReadDB().QueryRowContext(ctx, `SELECT locked, runtime_state, provider_session_id FROM agent_sessions WHERE wb_session_id = ?`, att.WBSessionID).Scan(&locked, &runtimeState, &provSID); err != nil {
		t.Fatal(err)
	}
	if locked != 0 || runtimeState != "live" || provSID != "new-sid" {
		t.Fatalf("late lock clobbered newer session: locked=%d state=%s sid=%q", locked, runtimeState, provSID)
	}

	// Late lock matching the current provider_session_id MUST lock it.
	if _, err := s.IngestOutboxBatch(ctx, "mac-node", "run_1", protocol.AttemptOutboxBatchFrame{
		AttemptID:  att.AttemptID,
		LeaseToken: att.LeaseToken,
		Items: []protocol.OutboxItem{
			{OutboxSeq: 5, EventID: "evt_cancel_lock_match", FrameType: protocol.OutboxFrameEvents, Payload: map[string]any{
				"kind":       string(protocol.EventAttemptStateChanged),
				"visibility": string(protocol.VisibilityAudit),
				"actorKind":  string(protocol.ActorSystem),
				"actorId":    "runner",
				"payload": map[string]any{
					"sessionLocked":     true,
					"providerSessionId": "new-sid",
				},
			}},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.ReadDB().QueryRowContext(ctx, `SELECT locked, runtime_state FROM agent_sessions WHERE wb_session_id = ?`, att.WBSessionID).Scan(&locked, &runtimeState); err != nil {
		t.Fatal(err)
	}
	if locked != 1 || runtimeState != "dead" {
		t.Fatalf("expected matching session locked dead, got locked=%d state=%s", locked, runtimeState)
	}
}
