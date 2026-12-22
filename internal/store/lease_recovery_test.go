package store_test

import (
	"slices"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

func runningLease(t *testing.T, s *store.Store, parentID string) store.AttemptRecord {
	t.Helper()
	ctx := t.Context()
	cr, err := s.CreateTask(ctx, store.CreateTaskParams{
		ProjectID: "proj-a", ParentTaskID: parentID, Goal: "Review changes",
		MachineID: "mac-node", Adapter: protocol.AdapterAgy, CreateAttempt: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.IngestOutboxBatch(ctx, "mac-node", "run_live", protocol.AttemptOutboxBatchFrame{
		AttemptID: cr.Attempt.AttemptID, LeaseToken: cr.Attempt.LeaseToken,
		Items: []protocol.OutboxItem{{
			OutboxSeq: 1, EventID: "started", FrameType: protocol.OutboxFrameState,
			Payload: map[string]any{"state": "running", "providerSessionId": "warm"},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	att, err := s.GetAttemptRecord(ctx, cr.Attempt.AttemptID)
	if err != nil || att.RunnerInstanceID != "run_live" || att.ProviderSessionID != "warm" {
		t.Fatalf("running attempt = %+v, err=%v", att, err)
	}
	return att
}

func scanMissedLease(t *testing.T, s *store.Store, aid string) {
	t.Helper()
	ctx := t.Context()
	if err := s.UpdateAttemptLeaseExpiry(ctx, aid, time.Now().UnixMilli()-1); err != nil {
		t.Fatal(err)
	}
	ids, _, err := s.ScanExpiredAttempts(ctx, time.Now().UnixMilli())
	if err != nil || !slices.Equal(ids, []string{aid}) {
		t.Fatalf("scanned ids = %v, err=%v", ids, err)
	}
}

func TestLateHeartbeatRenewsLiveLease(t *testing.T) {
	t.Parallel()
	for _, scanned := range []bool{false, true} {
		name := "BeforeScan"
		if scanned {
			name = "AfterScan"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			s := openTestStore(t)
			att := runningLease(t, s, "")
			if scanned {
				scanMissedLease(t, s, att.AttemptID)
				// Recoverable passive expiry must defer irreversible Wave 2 terminal settlement.
				unsettledDuringOutage, err := s.ListUnsettledAttempts(ctx)
				if err != nil || len(unsettledDuringOutage) != 0 {
					t.Fatalf("expected recoverable expiry deferred from ListUnsettledAttempts, got %+v err=%v", unsettledDuringOutage, err)
				}
			} else if err := s.UpdateAttemptLeaseExpiry(ctx, att.AttemptID, time.Now().UnixMilli()-1); err != nil {
				t.Fatal(err)
			}
			now := time.Now().UnixMilli()
			lease := protocol.LiveAttemptLease{AttemptID: att.AttemptID, LeaseToken: att.LeaseToken, OldestPendingOutboxAt: now - 100}
			res, err := s.RenewMachineLeasesWithDetails(ctx, att.MachineID, att.RunnerInstanceID, []protocol.LiveAttemptLease{lease}, nil, nil, now, 45000)
			if err != nil || len(res.ExpiredAttemptIDs) != 0 || res.RenewedUntilByAttempt[att.AttemptID] != now+45000 {
				t.Fatalf("renewal = %+v, err=%v", res, err)
			}
			if scanned {
				if len(res.Events) != 2 || res.Events[0].Kind != protocol.EventAttemptStateChanged || res.Events[1].Kind != protocol.EventTaskStateChanged {
					t.Fatalf("missing recovery events: %+v", res.Events)
				}
				for _, ev := range res.Events {
					if ev.TaskID != att.TaskID || ev.AttemptID != att.AttemptID || ev.Payload["state"] != "running" {
						t.Fatalf("unexpected recovery event: %+v", ev)
					}
				}
			} else if len(res.Events) != 0 {
				t.Fatalf("renewing a running attempt produced state changes: %+v", res.Events)
			}
			got, err := s.GetAttemptRecord(ctx, att.AttemptID)
			if err != nil || got.State != protocol.AttemptRunning || got.FinishedAt != nil || got.ErrorCode != "" || got.ErrorDetail != "" ||
				got.ExecutionDisposition != "" || got.SessionLocked || got.ProviderSessionID != "warm" || got.LastRenewedAt != now ||
				got.PendingOutboxAt != lease.OldestPendingOutboxAt || got.LeaseExpiresAt != now+45000 {
				t.Fatalf("renewed attempt = %+v, err=%v", got, err)
			}
			// Pure _scratch-free completion on proj-a with delivery-exempt chat or explicit _scratch:
			// here proj-a without delivery transitions to failed(NO_DELIVERY_PRODUCED) or with delivery to succeeded;
			// verify active ingestion + Wave 2 queue entry!
			mirrorPath, workRepo, baseSHA := setupRealMirror(t, s, "proj-a")
			headSHA := pushMirrorCommit(t, mirrorPath, workRepo, "dlv_"+name, "package main\nfunc main() {}\n")
			out, err := s.IngestOutboxBatch(ctx, att.MachineID, att.RunnerInstanceID, protocol.AttemptOutboxBatchFrame{
				AttemptID: att.AttemptID, LeaseToken: att.LeaseToken,
				Items: []protocol.OutboxItem{
					{OutboxSeq: 2, EventID: "dlv_" + name, FrameType: protocol.OutboxFrameDeliveryPublished, Payload: map[string]any{
						"deliveryId": "dlv_" + name, "baseSha": baseSHA, "headSha": headSHA, "summary": "done",
					}},
					{OutboxSeq: 3, EventID: "done", FrameType: protocol.OutboxFrameState, Payload: map[string]any{"state": "succeeded"}},
				},
			})
			if err != nil || out.AcceptedMode != protocol.OutboxModeActive || !out.AttemptSucceeded {
				t.Fatalf("completion = %+v, err=%v", out, err)
			}
			unsettled, err := s.ListUnsettledAttempts(ctx)
			if err != nil || len(unsettled) != 1 || unsettled[0].AttemptID != att.AttemptID || unsettled[0].State != protocol.AttemptSucceeded {
				t.Fatalf("completion missing from orchestration queue: %+v, err=%v", unsettled, err)
			}
		})
	}
}

func TestDefinitiveLeaseLossUnlocksTerminalOrchestration(t *testing.T) {
	t.Parallel()
	for _, viaHeartbeat := range []bool{false, true} {
		name := "ViaHello"
		if viaHeartbeat {
			name = "ViaHeartbeatOmission"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			s := openTestStore(t)
			att := runningLease(t, s, "")
			scanMissedLease(t, s, att.AttemptID)

			if unsettled, err := s.ListUnsettledAttempts(ctx); err != nil || len(unsettled) != 0 {
				t.Fatalf("expected deferred Wave 2 while recoverable, got %+v err=%v", unsettled, err)
			}
			if viaHeartbeat {
				res, err := s.RenewMachineLeasesWithDetails(ctx, att.MachineID, att.RunnerInstanceID, nil, nil, nil, time.Now().UnixMilli(), 45000)
				if err != nil || res.FinalizedExpiredCount != 1 {
					t.Fatalf("expected FinalizedExpiredCount=1 on omitted heartbeat, got %+v err=%v", res, err)
				}
			} else {
				res, err := s.ReconcileRunnerHello(ctx, protocol.RunnerHelloFrame{
					MachineID: att.MachineID, RunnerInstanceID: "run_restarted",
				}, 45000)
				if err != nil || res.FinalizedExpiredCount != 1 {
					t.Fatalf("expected FinalizedExpiredCount=1 on restarted hello, got %+v err=%v", res, err)
				}
				gotAfterRestart, err := s.GetAttemptRecord(ctx, att.AttemptID)
				if err != nil || gotAfterRestart.ProviderSessionID != "" {
					t.Fatalf("expected restarted runner to clear warm provider_session_id, got %+v err=%v", gotAfterRestart, err)
				}
			}
			unsettled, err := s.ListUnsettledAttempts(ctx)
			if err != nil || len(unsettled) != 1 || unsettled[0].AttemptID != att.AttemptID || unsettled[0].State != protocol.AttemptExpired {
				t.Fatalf("expected expired attempt unlocked in ListUnsettledAttempts after definitive loss, got %+v err=%v", unsettled, err)
			}
		})
	}
}

func TestChildLeaseRecoveryReplacesPendingAndDeliveredExpiryWithCompletion(t *testing.T) {
	t.Parallel()
	for _, alreadyDelivered := range []bool{false, true} {
		name := "PendingExpiry"
		if alreadyDelivered {
			name = "AlreadyDeliveredExpiry"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			s := openTestStore(t)
			mirrorPath, workRepo, baseSHA := setupRealMirror(t, s, "proj-a")
			headSHA := pushMirrorCommit(t, mirrorPath, workRepo, "dlv_child_"+name, "package main\nfunc main() {}\n")
			seedTask(t, s, "parent", "proj-a")
			att := runningLease(t, s, "parent")
			checkReceipt := func(want protocol.AttemptState) {
				t.Helper()
				rows, err := s.ListPendingChildParentNotifications(ctx, time.Now().UnixMilli(), 0, 10)
				if err != nil {
					t.Fatal(err)
				}
				if want == "" && len(rows) == 0 {
					return
				}
				if len(rows) != 1 || rows[0].ChildAttemptID != att.AttemptID || rows[0].ChildState != want {
					t.Fatalf("pending receipts = %+v, want %q", rows, want)
				}
			}
			scanMissedLease(t, s, att.AttemptID)
			checkReceipt(protocol.AttemptExpired)
			if alreadyDelivered {
				if _, err := s.WriteDB().ExecContext(ctx, `
					UPDATE child_parent_notifications SET status = 'delivered', receipt_batch_key = ?
					WHERE child_attempt_id = ?
				`, "child_receipt:"+att.AttemptID+":expired:1", att.AttemptID); err != nil {
					t.Fatal(err)
				}
			}
			res, err := s.ReconcileRunnerHello(ctx, protocol.RunnerHelloFrame{
				MachineID: att.MachineID, RunnerInstanceID: att.RunnerInstanceID,
				LiveAttempts: []protocol.LiveAttemptInfo{{
					AttemptID: att.AttemptID, LeaseToken: att.LeaseToken, State: protocol.AttemptWaitingResource,
					RunnerReceivedAt: att.StartedAt, OldestPendingOutboxAt: att.StartedAt + 1,
				}},
			}, 45000)
			if err != nil || len(res.Reconcile.AbortAttemptIDs) != 0 || res.Reconcile.AckedOutboxByAttempt[att.AttemptID] != 1 ||
				res.Reconcile.LeaseExpiresByAttempt[att.AttemptID] <= time.Now().UnixMilli() {
				t.Fatalf("hello = %+v, err=%v", res, err)
			}
			checkReceipt("")
			task, err := s.GetTask(ctx, att.TaskID)
			if err != nil || task.ActiveAttemptID != att.AttemptID || task.State != protocol.TaskStateWaitingResource || task.WaitingReason != "" {
				t.Fatalf("resumed child = %+v, err=%v", task, err)
			}
			got, err := s.GetAttemptRecord(ctx, att.AttemptID)
			if err != nil || got.State != protocol.AttemptWaitingResource || got.RunnerReceivedAt != att.StartedAt || got.PendingOutboxAt != att.StartedAt+1 {
				t.Fatalf("resumed attempt = %+v, err=%v", got, err)
			}
			out, err := s.IngestOutboxBatch(ctx, att.MachineID, att.RunnerInstanceID, protocol.AttemptOutboxBatchFrame{
				AttemptID: att.AttemptID, LeaseToken: att.LeaseToken,
				Items: []protocol.OutboxItem{
					{OutboxSeq: 2, EventID: "dlv_child_" + name, FrameType: protocol.OutboxFrameDeliveryPublished, Payload: map[string]any{
						"deliveryId": "dlv_child_" + name, "baseSha": baseSHA, "headSha": headSHA, "summary": "child done",
					}},
					{OutboxSeq: 3, EventID: "done", FrameType: protocol.OutboxFrameState, Payload: map[string]any{"state": "succeeded"}},
				},
			})
			if err != nil || out.AcceptedMode != protocol.OutboxModeActive || !out.AttemptSucceeded {
				t.Fatalf("completion = %+v, err=%v", out, err)
			}
			checkReceipt(protocol.AttemptSucceeded)
		})
	}
}

func TestAnnotationBatchLeaseRecoveryReclaimsAndAddressesAnnotations(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s := openTestStore(t)
	mirrorPath, workRepo, baseSHA := setupRealMirror(t, s, "proj-a")
	head1 := pushMirrorCommit(t, mirrorPath, workRepo, "dlv_ann_rec_1", "package main\n// v1\nfunc main() {}\n")
	head2 := pushMirrorCommit(t, mirrorPath, workRepo, "dlv_ann_rec_2", "package main\n// v2\nfunc main() {}\n")

	cr, err := s.CreateTask(ctx, store.CreateTaskParams{
		ProjectID: "proj-a", Goal: "Initial delivery", MachineID: "mac-node", Adapter: protocol.AdapterAgy, CreateAttempt: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.IngestOutboxBatch(ctx, "mac-node", "run_live", protocol.AttemptOutboxBatchFrame{
		AttemptID: cr.Attempt.AttemptID, LeaseToken: cr.Attempt.LeaseToken,
		Items: []protocol.OutboxItem{
			{OutboxSeq: 1, EventID: "dlv1", FrameType: protocol.OutboxFrameDeliveryPublished, Payload: map[string]any{
				"deliveryId": "dlv_ann_rec_1", "baseSha": baseSHA, "headSha": head1, "summary": "v1",
			}},
			{OutboxSeq: 2, EventID: "done1", FrameType: protocol.OutboxFrameState, Payload: map[string]any{"state": "succeeded"}},
		},
	}); err != nil {
		t.Fatal(err)
	}

	ann, _, _, err := s.CreateAnnotation(ctx, store.CreateAnnotationParams{
		DeliveryID: "dlv_ann_rec_1",
		Source:     protocol.AnnotationSourceDiffDrawer,
		Anchor:     protocol.AnnotationAnchor{Path: "main.go", StartLine: 1},
		Body:       "Handle reconnect cleanly",
	})
	if err != nil {
		t.Fatal(err)
	}
	disp, err := s.DispatchAnnotations(ctx, store.DispatchAnnotationsParams{
		TaskID:        cr.Task.TaskID,
		AnnotationIDs: []string{ann.AnnotationID},
		MachineID:     "mac-node",
		Adapter:       protocol.AdapterAgy,
		LeaseTTLMs:    45000,
	})
	if err != nil || disp.Attempt == nil {
		t.Fatalf("dispatch annotations = %+v, err=%v", disp, err)
	}
	annAttID := disp.Attempt.AttemptID
	annRec, err := s.GetAttemptRecord(ctx, annAttID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.IngestOutboxBatch(ctx, "mac-node", "run_live", protocol.AttemptOutboxBatchFrame{
		AttemptID: annAttID, LeaseToken: annRec.LeaseToken,
		Items: []protocol.OutboxItem{{
			OutboxSeq: 1, EventID: "ann_run", FrameType: protocol.OutboxFrameState,
			Payload: map[string]any{"state": "running", "providerSessionId": "warm_ann"},
		}},
	}); err != nil {
		t.Fatal(err)
	}

	// Scan expires the attempt and releases the annotation back to 'open'.
	scanMissedLease(t, s, annAttID)
	var statusDuringOutage string
	if err := s.ReadDB().QueryRowContext(ctx, `SELECT status FROM annotations WHERE annotation_id = ?`, ann.AnnotationID).Scan(&statusDuringOutage); err != nil || statusDuringOutage != "open" {
		t.Fatalf("expected annotation released to open on scan expiry, got %q err=%v", statusDuringOutage, err)
	}

	// Re-adoption must atomically re-bind the still-open annotation to annAttID so completion marks it addressed!
	if _, err := s.ReconcileRunnerHello(ctx, protocol.RunnerHelloFrame{
		MachineID: "mac-node", RunnerInstanceID: "run_live",
		LiveAttempts: []protocol.LiveAttemptInfo{{AttemptID: annAttID, LeaseToken: annRec.LeaseToken, State: protocol.AttemptRunning}},
	}, 45000); err != nil {
		t.Fatal(err)
	}
	var statusAfterRecover, boundAtt string
	if err := s.ReadDB().QueryRowContext(ctx, `SELECT status, COALESCE(triggered_attempt_id, '') FROM annotations WHERE annotation_id = ?`, ann.AnnotationID).Scan(&statusAfterRecover, &boundAtt); err != nil || statusAfterRecover != "queued" || boundAtt != annAttID {
		t.Fatalf("expected annotation re-claimed to queued/%s on recovery, got %q/%q err=%v", annAttID, statusAfterRecover, boundAtt, err)
	}

	out, err := s.IngestOutboxBatch(ctx, "mac-node", "run_live", protocol.AttemptOutboxBatchFrame{
		AttemptID: annAttID, LeaseToken: annRec.LeaseToken,
		Items: []protocol.OutboxItem{
			{OutboxSeq: 2, EventID: "dlv2", FrameType: protocol.OutboxFrameDeliveryPublished, Payload: map[string]any{
				"deliveryId": "dlv_ann_rec_2", "baseSha": head1, "headSha": head2, "summary": "v2",
			}},
			{OutboxSeq: 3, EventID: "done2", FrameType: protocol.OutboxFrameState, Payload: map[string]any{"state": "succeeded"}},
		},
	})
	if err != nil || out.AcceptedMode != protocol.OutboxModeActive || !out.AttemptSucceeded {
		t.Fatalf("annotation attempt completion = %+v, err=%v", out, err)
	}
	var finalStatus, resDlv string
	if err := s.ReadDB().QueryRowContext(ctx, `SELECT status, COALESCE(resolution_delivery_id, '') FROM annotations WHERE annotation_id = ?`, ann.AnnotationID).Scan(&finalStatus, &resDlv); err != nil || finalStatus != "addressed" || resDlv != "dlv_ann_rec_2" {
		t.Fatalf("expected annotation addressed by dlv_ann_rec_2, got status=%q dlv=%q err=%v", finalStatus, resDlv, err)
	}
}

func TestReconnectWithExpiredApprovalRestoresRunningOrSwarmState(t *testing.T) {
	t.Parallel()
	for _, swarm := range []bool{false, true} {
		name := "Running"
		wantAttState := protocol.AttemptRunning
		if swarm {
			name = "SwarmMonitoring"
			wantAttState = protocol.AttemptSwarmMonitoring
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			s := openTestStore(t)
			att := runningLease(t, s, "")
			seq := int64(2)
			if swarm {
				if _, err := s.IngestOutboxBatch(ctx, att.MachineID, att.RunnerInstanceID, protocol.AttemptOutboxBatchFrame{
					AttemptID: att.AttemptID, LeaseToken: att.LeaseToken,
					Items: []protocol.OutboxItem{{OutboxSeq: seq, EventID: "swarm", FrameType: protocol.OutboxFrameState, Payload: map[string]any{"state": "swarm_monitoring"}}},
				}); err != nil {
					t.Fatal(err)
				}
				seq++
			}
			if _, err := s.IngestOutboxBatch(ctx, att.MachineID, att.RunnerInstanceID, protocol.AttemptOutboxBatchFrame{
				AttemptID: att.AttemptID, LeaseToken: att.LeaseToken,
				Items: []protocol.OutboxItem{{OutboxSeq: seq, EventID: "ask_exp", FrameType: protocol.OutboxFrameApprovalRequest, Payload: map[string]any{
					"approvalId": "apr_exp_" + name, "payloadSha256": "sha_exp",
					"options": []map[string]any{{"id": "allow_once", "name": "Allow", "kind": "allow_once"}},
				}}},
			}); err != nil {
				t.Fatal(err)
			}
			scanMissedLease(t, s, att.AttemptID)

			// Runner reconnects still reporting live State=waiting_approval + LivePendingApprovalIDs before receiving hub.welcome.
			helloRes, err := s.ReconcileRunnerHello(ctx, protocol.RunnerHelloFrame{
				MachineID: att.MachineID, RunnerInstanceID: att.RunnerInstanceID,
				LiveAttempts:           []protocol.LiveAttemptInfo{{AttemptID: att.AttemptID, LeaseToken: att.LeaseToken, State: protocol.AttemptWaitingApproval}},
				LivePendingApprovalIDs: []string{"apr_exp_" + name},
			}, 45000)
			if err != nil {
				t.Fatal(err)
			}
			if len(helloRes.Reconcile.RedeliverApprovals) != 1 || !helloRes.Reconcile.RedeliverApprovals[0].Expired {
				t.Fatalf("expected expired approval redelivered in welcome, got %+v", helloRes.Reconcile.RedeliverApprovals)
			}
			gotAtt, err := s.GetAttemptRecord(ctx, att.AttemptID)
			if err != nil || gotAtt.State != wantAttState || gotAtt.ResumeState != "" {
				t.Fatalf("expected attempt restored to %s with empty resumeState, got %+v err=%v", wantAttState, gotAtt, err)
			}
			gotTask, err := s.GetTask(ctx, att.TaskID)
			if err != nil || gotTask.State != protocol.TaskStateRunning || gotTask.ActiveAttemptID != att.AttemptID {
				t.Fatalf("expected task restored to running, got %+v err=%v", gotTask, err)
			}
		})
	}
}

func assertRecoveryDenied(t *testing.T, s *store.Store, claim store.AttemptRecord) {
	t.Helper()
	ctx := t.Context()
	before, err := s.GetTask(ctx, claim.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	stored, err := s.GetAttemptRecord(ctx, claim.AttemptID)
	if err != nil {
		t.Fatal(err)
	}
	lease := protocol.LiveAttemptLease{AttemptID: claim.AttemptID, LeaseToken: claim.LeaseToken}
	hb, err := s.RenewMachineLeasesWithDetails(ctx, claim.MachineID, claim.RunnerInstanceID, []protocol.LiveAttemptLease{lease}, nil, nil, 0, 45000)
	if err != nil || len(hb.RenewedUntilByAttempt) != 0 || len(hb.Events) != 0 || len(hb.ExpiredApprovals) != 0 {
		t.Fatalf("unexpected renewal: %+v, err=%v", hb, err)
	}
	matchesLease := claim.MachineID == stored.MachineID && claim.LeaseToken == stored.LeaseToken
	if matchesLease && !slices.Contains(hb.ExpiredAttemptIDs, claim.AttemptID) {
		t.Fatalf("missing heartbeat fence: %+v", hb)
	}
	hello, err := s.ReconcileRunnerHello(ctx, protocol.RunnerHelloFrame{
		MachineID: claim.MachineID, RunnerInstanceID: claim.RunnerInstanceID,
		LiveAttempts: []protocol.LiveAttemptInfo{{AttemptID: claim.AttemptID, LeaseToken: claim.LeaseToken, State: protocol.AttemptRunning}},
	}, 45000)
	if err != nil || len(hello.Reconcile.LeaseExpiresByAttempt) != 0 || !slices.Contains(hello.Reconcile.AbortAttemptIDs, claim.AttemptID) {
		t.Fatalf("missing reconnect fence: %+v, err=%v", hello, err)
	}
	if acked, ok := hello.Reconcile.AckedOutboxByAttempt[claim.AttemptID]; ok != matchesLease || (ok && acked != stored.LastAckedOutbox) {
		t.Fatalf("unexpected historical Outbox watermark: %+v", hello.Reconcile)
	}
	after, err := s.GetTask(ctx, claim.TaskID)
	if err != nil || after.ActiveAttemptID != before.ActiveAttemptID || after.State != before.State || after.Version != before.Version {
		t.Fatalf("stale claim changed task: %+v, err=%v", after, err)
	}
	got, err := s.GetAttemptRecord(ctx, claim.AttemptID)
	if err != nil || !got.SessionLocked || got.State != stored.State || got.LeaseExpiresAt != stored.LeaseExpiresAt {
		t.Fatalf("stale claim changed expired attempt: %+v, err=%v", got, err)
	}
}

func TestExpiredLeaseRejectsStaleOwnership(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		buildArgs func(store.AttemptRecord) (machine, instance, token string)
	}{
		{"RestartedRunner", func(att store.AttemptRecord) (string, string, string) {
			return att.MachineID, "run_new", att.LeaseToken
		}},
		{"MissingInstance", func(att store.AttemptRecord) (string, string, string) {
			return att.MachineID, "", att.LeaseToken
		}},
		{"WrongMachine", func(att store.AttemptRecord) (string, string, string) {
			return "hub-node", att.RunnerInstanceID, att.LeaseToken
		}},
		{"WrongToken", func(att store.AttemptRecord) (string, string, string) {
			return att.MachineID, att.RunnerInstanceID, "different"
		}},
		{"MissingToken", func(att store.AttemptRecord) (string, string, string) {
			return att.MachineID, att.RunnerInstanceID, ""
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := openTestStore(t)
			att := runningLease(t, s, "")
			scanMissedLease(t, s, att.AttemptID)
			claim := att
			claim.MachineID, claim.RunnerInstanceID, claim.LeaseToken = tc.buildArgs(att)
			assertRecoveryDenied(t, s, claim)
		})
	}
}

func TestArchivedTaskRefusesLeaseRecovery(t *testing.T) {
	t.Parallel()
	s := openTestStore(t)
	att := runningLease(t, s, "")
	scanMissedLease(t, s, att.AttemptID)
	if _, _, err := s.ArchiveTask(t.Context(), att.TaskID, "human"); err != nil {
		t.Fatal(err)
	}
	assertRecoveryDenied(t, s, att)
}

func TestCompletedSuccessorKeepsOldLeaseExpired(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s := openTestStore(t)
	mirrorPath, workRepo, baseSHA := setupRealMirror(t, s, "proj-a")
	headSHA := pushMirrorCommit(t, mirrorPath, workRepo, "dlv_succ_1", "package main\nfunc main() {}\n")
	att := runningLease(t, s, "")
	scanMissedLease(t, s, att.AttemptID)
	_, next, _, err := s.CreateNextAttempt(ctx, store.CreateNextAttemptParams{
		TaskID: att.TaskID, MachineID: att.MachineID, Adapter: att.Adapter, TriggerKind: protocol.TriggerRetry,
	})
	if err != nil || next.ProviderSessionID != "" || next.WBSessionID == att.WBSessionID {
		t.Fatalf("successor reused the quarantined session: %+v, err=%v", next, err)
	}
	res, err := s.IngestOutboxBatch(ctx, att.MachineID, att.RunnerInstanceID, protocol.AttemptOutboxBatchFrame{
		AttemptID: next.AttemptID, LeaseToken: next.LeaseToken,
		Items: []protocol.OutboxItem{
			{OutboxSeq: 1, EventID: "dlv_succ", FrameType: protocol.OutboxFrameDeliveryPublished, Payload: map[string]any{
				"deliveryId": "dlv_succ_1", "baseSha": baseSHA, "headSha": headSHA, "summary": "succ",
			}},
			{OutboxSeq: 2, EventID: "done", FrameType: protocol.OutboxFrameState, Payload: map[string]any{"state": "succeeded"}},
		},
	})
	if err != nil || !res.AttemptSucceeded {
		t.Fatalf("successor did not finish: %+v, err=%v", res, err)
	}
	assertRecoveryDenied(t, s, att)
}

func TestLateSettlementPreventsLeaseRecovery(t *testing.T) {
	t.Parallel()
	for name, payload := range map[string]map[string]any{
		"LateTerminal":       {"state": "succeeded"},
		"ConfirmedUnstarted": {"state": "expired", "executionDisposition": "confirmed_unstarted"},
	} {
		t.Run(name, func(t *testing.T) {
			s := openTestStore(t)
			att := runningLease(t, s, "")
			scanMissedLease(t, s, att.AttemptID)
			res, err := s.IngestOutboxBatch(t.Context(), att.MachineID, att.RunnerInstanceID, protocol.AttemptOutboxBatchFrame{
				AttemptID: att.AttemptID, LeaseToken: att.LeaseToken,
				Items: []protocol.OutboxItem{{OutboxSeq: 2, EventID: "late", FrameType: protocol.OutboxFrameState, Payload: payload}},
			})
			if err != nil || res.AcceptedMode != protocol.OutboxModeLateHistory {
				t.Fatalf("late terminal = %+v, err=%v", res, err)
			}
			assertRecoveryDenied(t, s, att)
		})
	}
}

func TestLeaseScanDiscardsUnsafeProviderSession(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		setup func(*testing.T, *store.Store, store.AttemptRecord)
		want  protocol.AttemptState
	}{
		{"Cancelled", func(t *testing.T, s *store.Store, att store.AttemptRecord) {
			if _, err := s.CancelTaskActiveAttempt(t.Context(), att.TaskID, "human", "stop", false); err != nil {
				t.Fatal(err)
			}
		}, protocol.AttemptCancelled},
		{"HiddenRollover", func(t *testing.T, s *store.Store, att store.AttemptRecord) {
			if _, err := s.WriteDB().ExecContext(t.Context(), "UPDATE attempts SET trigger_kind = 'rollover_seal' WHERE attempt_id = ?", att.AttemptID); err != nil {
				t.Fatal(err)
			}
		}, protocol.AttemptExpired},
		{"UnconfirmedApproval", func(t *testing.T, s *store.Store, att store.AttemptRecord) {
			ctx := t.Context()
			_, err := s.IngestOutboxBatch(ctx, att.MachineID, att.RunnerInstanceID, protocol.AttemptOutboxBatchFrame{
				AttemptID: att.AttemptID, LeaseToken: att.LeaseToken,
				Items: []protocol.OutboxItem{{OutboxSeq: 2, EventID: "ask", FrameType: protocol.OutboxFrameApprovalRequest, Payload: map[string]any{
					"approvalId": "apr_live", "payloadSha256": "sha_live",
					"options": []map[string]any{{"id": "allow_once", "name": "Allow", "kind": "allow_once"}},
				}}},
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := s.DecideApproval(ctx, store.DecideApprovalParams{
				ApprovalID: "apr_live", OptionID: "allow_once", ExpectedAttemptID: att.AttemptID,
				ExpectedPayloadSHA256: "sha_live", ActorID: "human", DecidedBy: protocol.ApprovalDecidedByHuman,
			}); err != nil {
				t.Fatal(err)
			}
			if err := s.MarkApprovalsDeliveryAttempted(ctx, []string{"apr_live"}); err != nil {
				t.Fatal(err)
			}
		}, protocol.AttemptNeedsVerification},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := openTestStore(t)
			att := runningLease(t, s, "")
			tc.setup(t, s, att)
			scanMissedLease(t, s, att.AttemptID)
			got, err := s.GetAttemptRecord(t.Context(), att.AttemptID)
			if err != nil || got.State != tc.want || got.ProviderSessionID != "" || !got.SessionLocked {
				t.Fatalf("unsafe provider session after scan: %+v, err=%v", got, err)
			}
			assertRecoveryDenied(t, s, att)
		})
	}
}

func TestArchiveAndUnarchivePermanentlyClosesProvisionalExpiry(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s := openTestStore(t)
	att := runningLease(t, s, "")
	scanMissedLease(t, s, att.AttemptID)

	if _, _, err := s.ArchiveTask(ctx, att.TaskID, "human"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.UnarchiveTask(ctx, att.TaskID, "human"); err != nil {
		t.Fatal(err)
	}
	assertRecoveryDenied(t, s, att)
}

func TestRestartedHelloBeforeScannerFinalizesExpiryAndClearsWarmSession(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s := openTestStore(t)
	att := runningLease(t, s, "")
	// Expire lease clock WITHOUT running ScanExpiredAttempts first.
	if err := s.UpdateAttemptLeaseExpiry(ctx, att.AttemptID, time.Now().UnixMilli()-1); err != nil {
		t.Fatal(err)
	}
	res, err := s.ReconcileRunnerHello(ctx, protocol.RunnerHelloFrame{
		MachineID: att.MachineID, RunnerInstanceID: "run_restarted_fast",
	}, 45000)
	if err != nil || res.FinalizedExpiredCount != 1 {
		t.Fatalf("expected FinalizedExpiredCount=1 when restarted hello arrives past deadline before scanner, got %+v err=%v", res, err)
	}
	got, err := s.GetAttemptRecord(ctx, att.AttemptID)
	if err != nil || got.State != protocol.AttemptExpired || got.ErrorCode != "RUNNER_RESTARTED" || got.ProviderSessionID != "" {
		t.Fatalf("expected finalized RUNNER_RESTARTED and cleared provider_session_id, got %+v err=%v", got, err)
	}
	if ok, err := s.ShouldSettleTerminalAttempt(ctx, att.AttemptID, protocol.AttemptExpired); err != nil || !ok {
		t.Fatalf("expected ShouldSettleTerminalAttempt=true after restarted hello finalization, got ok=%v err=%v", ok, err)
	}
}

func TestHeartbeatFencesTerminalSucceededAttempt(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s := openTestStore(t)
	mirrorPath, workRepo, baseSHA := setupRealMirror(t, s, "proj-a")
	headSHA := pushMirrorCommit(t, mirrorPath, workRepo, "dlv_term_fence", "package main\nfunc main() {}\n")

	doneAtt := runningLease(t, s, "")
	if _, err := s.IngestOutboxBatch(ctx, doneAtt.MachineID, doneAtt.RunnerInstanceID, protocol.AttemptOutboxBatchFrame{
		AttemptID: doneAtt.AttemptID, LeaseToken: doneAtt.LeaseToken,
		Items: []protocol.OutboxItem{
			{OutboxSeq: 2, EventID: "dlv_tf", FrameType: protocol.OutboxFrameDeliveryPublished, Payload: map[string]any{
				"deliveryId": "dlv_term_fence", "baseSha": baseSHA, "headSha": headSHA, "summary": "done",
			}},
			{OutboxSeq: 3, EventID: "ok_tf", FrameType: protocol.OutboxFrameState, Payload: map[string]any{"state": "succeeded"}},
		},
	}); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UnixMilli()
	hbFence, err := s.RenewMachineLeasesWithDetails(ctx, doneAtt.MachineID, doneAtt.RunnerInstanceID, []protocol.LiveAttemptLease{
		{AttemptID: doneAtt.AttemptID, LeaseToken: doneAtt.LeaseToken, OldestPendingOutboxAt: now - 50},
	}, nil, nil, now, 45000)
	if err != nil || !slices.Equal(hbFence.ExpiredAttemptIDs, []string{doneAtt.AttemptID}) {
		t.Fatalf("expected terminal succeeded attempt fenced in ExpiredAttemptIDs so late Outbox frames drain, got %+v err=%v", hbFence, err)
	}
}

func TestHeartbeatRestoresSwarmMonitoring(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s := openTestStore(t)
	swarmAtt := runningLease(t, s, "")
	if _, err := s.IngestOutboxBatch(ctx, swarmAtt.MachineID, swarmAtt.RunnerInstanceID, protocol.AttemptOutboxBatchFrame{
		AttemptID: swarmAtt.AttemptID, LeaseToken: swarmAtt.LeaseToken,
		Items: []protocol.OutboxItem{{
			OutboxSeq: 2, EventID: "sw_mon", FrameType: protocol.OutboxFrameState,
			Payload: map[string]any{"state": "swarm_monitoring"},
		}},
	}); err != nil {
		t.Fatal(err)
	}
	scanMissedLease(t, s, swarmAtt.AttemptID)
	now := time.Now().UnixMilli()
	hbSwarm, err := s.RenewMachineLeasesWithDetails(ctx, swarmAtt.MachineID, swarmAtt.RunnerInstanceID, []protocol.LiveAttemptLease{
		{AttemptID: swarmAtt.AttemptID, LeaseToken: swarmAtt.LeaseToken},
	}, nil, nil, now+1000, 45000)
	if err != nil || hbSwarm.RenewedUntilByAttempt[swarmAtt.AttemptID] == 0 {
		t.Fatalf("heartbeat swarm renewal failed: %+v err=%v", hbSwarm, err)
	}
	gotSwarm, err := s.GetAttemptRecord(ctx, swarmAtt.AttemptID)
	if err != nil || gotSwarm.State != protocol.AttemptSwarmMonitoring || gotSwarm.ResumeState != "" {
		t.Fatalf("expected swarm_monitoring restored on heartbeat-only recovery, got %+v err=%v", gotSwarm, err)
	}
}

func TestRetryAfterPassiveExpiryRetiresSupersededOrchestrationAndRebindsRevision(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s := openTestStore(t)
	att1 := runningLease(t, s, "")
	if _, err := s.WriteDB().ExecContext(ctx, `
		INSERT INTO task_review_gates (
			worker_task_id, parent_task_id, reviewer_task_id, adapter, desired_config_json,
			rubric, max_rounds, current_round, state, pending_step, revise_input_id, revise_attempt_id, updated_at
		) VALUES (?, 'parent-rg', 'rev-rg', 'agy', '{}', 'check', 2, 1, 'revising', '', '', ?, ?)
	`, att1.TaskID, att1.AttemptID, time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	scanMissedLease(t, s, att1.AttemptID)
	_, att2, _, err := s.CreateNextAttempt(ctx, store.CreateNextAttemptParams{
		TaskID: att1.TaskID, MachineID: att1.MachineID, Adapter: att1.Adapter, TriggerKind: protocol.TriggerRetry,
	})
	if err != nil || att2.AttemptNo != 2 {
		t.Fatalf("CreateNextAttempt = %+v, err=%v", att2, err)
	}
	if unsettled, err := s.ListUnsettledAttempts(ctx); err != nil || len(unsettled) != 0 {
		t.Fatalf("expected superseded expired attempt #1 retired from ListUnsettledAttempts, got %+v err=%v", unsettled, err)
	}
	if ok, err := s.ShouldSettleTerminalAttempt(ctx, att1.AttemptID, protocol.AttemptExpired); err != nil || ok {
		t.Fatalf("expected ShouldSettleTerminalAttempt=false for superseded attempt #1, got ok=%v err=%v", ok, err)
	}
	rg, found, err := s.GetReviewGateByWorker(ctx, att1.TaskID)
	if err != nil || !found || rg.ReviseAttemptID != att2.AttemptID {
		t.Fatalf("expected revise_attempt_id rebound to retry attempt %s, got %+v found=%v err=%v", att2.AttemptID, rg, found, err)
	}
}

func TestQueueDrainPreservesSucceededAttemptOrchestration(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s := openTestStore(t)
	mirrorPath, workRepo, baseSHA := setupRealMirror(t, s, "proj-a")
	headSHA := pushMirrorCommit(t, mirrorPath, workRepo, "dlv_succ_pres", "package main\nfunc main() {}\n")

	succAtt := runningLease(t, s, "")
	if _, _, err := s.EnqueuePendingInput(ctx, succAtt.TaskID, protocol.PendingInputFollowup, protocol.PendingSourceHuman, "Next queued followup", nil, "human"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.IngestOutboxBatch(ctx, succAtt.MachineID, succAtt.RunnerInstanceID, protocol.AttemptOutboxBatchFrame{
		AttemptID: succAtt.AttemptID, LeaseToken: succAtt.LeaseToken,
		Items: []protocol.OutboxItem{
			{OutboxSeq: 2, EventID: "dlv_sp", FrameType: protocol.OutboxFrameDeliveryPublished, Payload: map[string]any{
				"deliveryId": "dlv_succ_pres", "baseSha": baseSHA, "headSha": headSHA, "summary": "done",
			}},
			{OutboxSeq: 3, EventID: "ok_sp", FrameType: protocol.OutboxFrameState, Payload: map[string]any{"state": "succeeded"}},
		},
	}); err != nil {
		t.Fatal(err)
	}
	consumed, nextAtt, _, err := s.ConsumeNextPendingInput(ctx, store.ConsumeNextPendingInputParams{
		TaskID: succAtt.TaskID, MachineID: succAtt.MachineID, Adapter: succAtt.Adapter,
	})
	if err != nil || consumed == nil || nextAtt == nil || nextAtt.AttemptNo != 2 {
		t.Fatalf("ConsumeNextPendingInput = %+v / %+v, err=%v", consumed, nextAtt, err)
	}
	if ok, err := s.ShouldSettleTerminalAttempt(ctx, succAtt.AttemptID, protocol.AttemptSucceeded); err != nil || !ok {
		t.Fatalf("expected succeeded attempt orchestration to remain eligible after queue drain, ok=%v err=%v", ok, err)
	}
	unsettled, err := s.ListUnsettledAttempts(ctx)
	if err != nil || len(unsettled) != 1 || unsettled[0].AttemptID != succAtt.AttemptID {
		t.Fatalf("expected succeeded attempt in ListUnsettledAttempts after queue drain, got %+v err=%v", unsettled, err)
	}
}

func TestScratchProjectBindClosesProvisionalExpiry(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s := openTestStore(t)
	crScratch, err := s.CreateTask(ctx, store.CreateTaskParams{
		ProjectID: protocol.ScratchProjectID, Goal: "Scratch draft",
		MachineID: "mac-node", Adapter: protocol.AdapterAgy, CreateAttempt: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.IngestOutboxBatch(ctx, "mac-node", "run_live", protocol.AttemptOutboxBatchFrame{
		AttemptID: crScratch.Attempt.AttemptID, LeaseToken: crScratch.Attempt.LeaseToken,
		Items: []protocol.OutboxItem{{
			OutboxSeq: 1, EventID: "sc_run", FrameType: protocol.OutboxFrameState,
			Payload: map[string]any{"state": "running", "providerSessionId": "warm_scratch"},
		}},
	}); err != nil {
		t.Fatal(err)
	}
	scratchAtt, _ := s.GetAttemptRecord(ctx, crScratch.Attempt.AttemptID)
	scanMissedLease(t, s, scratchAtt.AttemptID)
	if _, _, err := s.BindScratchTaskToProject(ctx, scratchAtt.TaskID, "proj-a", "human"); err != nil {
		t.Fatalf("BindScratchTaskToProject: %v", err)
	}
	assertRecoveryDenied(t, s, scratchAtt)
}

func TestExplicitSessionLockClosesProvisionalExpiry(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s := openTestStore(t)
	foldAtt := runningLease(t, s, "")
	scanMissedLease(t, s, foldAtt.AttemptID)
	if _, err := s.LockTaskAgentSessions(ctx, foldAtt.TaskID); err != nil {
		t.Fatalf("LockTaskAgentSessions: %v", err)
	}
	assertRecoveryDenied(t, s, foldAtt)
}

func TestStaleInFlightChildReceiptRejectedWhenGenerationReplaced(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s := openTestStore(t)
	mirrorPath, workRepo, baseSHA := setupRealMirror(t, s, "proj-a")
	headSHA := pushMirrorCommit(t, mirrorPath, workRepo, "dlv_gen_guard", "package main\nfunc main() {}\n")
	seedTask(t, s, "parent-gen", "proj-a")
	att := runningLease(t, s, "parent-gen")

	scanMissedLease(t, s, att.AttemptID)
	pendingExp, err := s.ListPendingChildParentNotifications(ctx, time.Now().UnixMilli(), 0, 10)
	if err != nil || len(pendingExp) != 1 || pendingExp[0].ChildState != protocol.AttemptExpired {
		t.Fatalf("expected 1 pending expired notification, got %+v err=%v", pendingExp, err)
	}
	expNotif := pendingExp[0]
	expKey := "child_receipt:" + att.AttemptID + ":expired:1"
	if err := s.BindChildReceiptBatchKeyAtSeq(ctx, expNotif.ParentTaskID, expKey, []string{att.AttemptID}, map[string]int64{att.AttemptID: expNotif.NotifSeq}); err != nil {
		t.Fatalf("BindChildReceiptBatchKeyAtSeq: %v", err)
	}

	// While bus.Say for expNotif is in flight, Runner re-adopts via heartbeat and completes with succeeded (new notif_seq)!
	now := time.Now().UnixMilli()
	if _, err := s.RenewMachineLeasesWithDetails(ctx, att.MachineID, att.RunnerInstanceID, []protocol.LiveAttemptLease{
		{AttemptID: att.AttemptID, LeaseToken: att.LeaseToken},
	}, nil, nil, now, 45000); err != nil {
		t.Fatal(err)
	}
	if _, err := s.IngestOutboxBatch(ctx, att.MachineID, att.RunnerInstanceID, protocol.AttemptOutboxBatchFrame{
		AttemptID: att.AttemptID, LeaseToken: att.LeaseToken,
		Items: []protocol.OutboxItem{
			{OutboxSeq: 2, EventID: "dlv_gg", FrameType: protocol.OutboxFrameDeliveryPublished, Payload: map[string]any{
				"deliveryId": "dlv_gen_guard", "baseSha": baseSHA, "headSha": headSHA, "summary": "done",
			}},
			{OutboxSeq: 3, EventID: "ok_gg", FrameType: protocol.OutboxFrameState, Payload: map[string]any{"state": "succeeded"}},
		},
	}); err != nil {
		t.Fatal(err)
	}

	// Now the stale in-flight CommitChildMailboxReceipt for expNotif attempts to settle: MUST fail with ErrConflict!
	_, _, cErr := s.CommitChildMailboxReceipt(ctx, store.ChildReceiptCommitParams{
		ReceiptKey:        expKey,
		ParentTaskID:      expNotif.ParentTaskID,
		ChildAttemptIDs:   []string{att.AttemptID},
		NotifSeqByAttempt: map[string]int64{att.AttemptID: expNotif.NotifSeq},
		Payload:           protocol.ChildReceiptTimelinePayload{ReceiptID: expKey, ParentTaskID: expNotif.ParentTaskID},
		NowMs:             now + 10,
	})
	if cErr == nil {
		t.Fatal("expected CommitChildMailboxReceipt for superseded notif_seq to return ErrConflict")
	}

	// The replacement succeeded notification MUST still be pending!
	pendingAfter, err := s.ListPendingChildParentNotifications(ctx, now+20, 0, 10)
	if err != nil || len(pendingAfter) != 1 || pendingAfter[0].ChildState != protocol.AttemptSucceeded || pendingAfter[0].NotifSeq <= expNotif.NotifSeq {
		t.Fatalf("expected replacement succeeded notification to remain pending, got %+v err=%v", pendingAfter, err)
	}
}

func TestLateOutboxFinalizesProvisionalExpiryAndRollbackClearsMeta(t *testing.T) {
	t.Parallel()
	s := openTestStore(t)
	ctx := t.Context()

	// 1. Late outbox batch on a provisionally expired attempt reports FinalizedExpired=true.
	att := runningLease(t, s, "")
	scanMissedLease(t, s, att.AttemptID)
	res, err := s.IngestOutboxBatch(ctx, "mac-node", "run_live", protocol.AttemptOutboxBatchFrame{
		AttemptID: att.AttemptID, LeaseToken: att.LeaseToken,
		Items: []protocol.OutboxItem{{
			OutboxSeq: 2, EventID: "late_state", FrameType: protocol.OutboxFrameState,
			Payload: map[string]any{"state": "running"},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.AcceptedMode != protocol.OutboxModeLateHistory || !res.FinalizedExpired {
		t.Fatalf("expected OutboxModeLateHistory with FinalizedExpired=true, got %+v", res)
	}
	after, err := s.GetAttemptRecord(ctx, att.AttemptID)
	if err != nil || after.ErrorCode != "RUNNER_LEASE_LOST" {
		t.Fatalf("expected finalized error_code=RUNNER_LEASE_LOST, got %+v err=%v", after, err)
	}

	// 2. RollbackDispatchedAttemptLease clears hebi8_inbox_ack_json and dispatched_decision_seq.
	cr, err := s.CreateTask(ctx, store.CreateTaskParams{
		ProjectID: "proj-a", Goal: "Rollback meta test",
		MachineID: "mac-node", Adapter: protocol.AdapterAgy, CreateAttempt: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	dispNow := time.Now().UnixMilli()
	bound, _, err := s.TryBindAttemptDispatchedWithLease(
		ctx, cr.Attempt.AttemptID, "run_unsent", map[string]int64{"tsk_other": 42}, 9, dispNow, 45000,
	)
	if err != nil || !bound {
		t.Fatalf("TryBindAttemptDispatchedWithLease: bound=%v err=%v", bound, err)
	}
	rolledBack, err := s.RollbackDispatchedAttemptLease(ctx, cr.Attempt.AttemptID, "run_unsent", dispNow)
	if err != nil || !rolledBack {
		t.Fatalf("RollbackDispatchedAttemptLease: rolledBack=%v err=%v", rolledBack, err)
	}
	rbRec, err := s.GetAttemptRecord(ctx, cr.Attempt.AttemptID)
	if err != nil || rbRec.RunnerInstanceID != "" || rbRec.Hebi8InboxAckJSON != "" || rbRec.DispatchedDecisionSeq != 0 {
		t.Fatalf("expected clean rollback of dispatch metadata, got %+v err=%v", rbRec, err)
	}
}
