package store_test

import (
	"context"
	"errors"
	"testing"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

func TestStopReasonDeliveryRequirementAndAnnotations(t *testing.T) {
	t.Parallel()
	s := openTestStore(t)
	ctx := context.Background()
	mirrorPath, workRepo, baseSHA := setupRealMirror(t, s, "proj-a")
	head1 := pushMirrorCommit(t, mirrorPath, workRepo, "dlv_b1_1", "package main\n// b1-1\nfunc main() {}\n")

	// 1. Abnormal stopReason (refusal / max_tokens) on _scratch MUST fail, NEVER succeed.
	for _, sr := range []string{"refusal", "max_tokens", "max_turn_requests"} {
		cr, err := s.CreateTask(ctx, store.CreateTaskParams{
			ProjectID:     protocol.ScratchProjectID,
			Goal:          "test " + sr,
			MachineID:     "hub-node",
			Adapter:       protocol.AdapterAgy,
			CreateAttempt: true,
			LeaseTTLMs:    45000,
		})
		if err != nil {
			t.Fatal(err)
		}
		_, err = s.IngestOutboxBatch(ctx, "hub-node", "run_b1", protocol.AttemptOutboxBatchFrame{
			AttemptID:  cr.Attempt.AttemptID,
			LeaseToken: cr.Attempt.LeaseToken,
			Items: []protocol.OutboxItem{
				{OutboxSeq: 1, EventID: "b1_sr_" + sr, FrameType: protocol.OutboxFrameState, Payload: map[string]any{
					"state":      "succeeded",
					"stopReason": sr,
				}},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		att, _ := s.GetAttemptRecord(ctx, cr.Attempt.AttemptID)
		if att.State != protocol.AttemptFailed || att.ErrorCode != "ABNORMAL_STOP_REASON" {
			t.Fatalf("stopReason=%s expected failed(ABNORMAL_STOP_REASON), got state=%s err=%s", sr, att.State, att.ErrorCode)
		}
	}

	// 2. Pure _scratch chat turn with stopReason=end_turn and NO delivery succeeds cleanly.
	crScratch, err := s.CreateTask(ctx, store.CreateTaskParams{
		ProjectID:     protocol.ScratchProjectID,
		Goal:          "chat question",
		MachineID:     "hub-node",
		Adapter:       protocol.AdapterAgy,
		CreateAttempt: true,
		LeaseTTLMs:    45000,
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.IngestOutboxBatch(ctx, "hub-node", "run_b1", protocol.AttemptOutboxBatchFrame{
		AttemptID:  crScratch.Attempt.AttemptID,
		LeaseToken: crScratch.Attempt.LeaseToken,
		Items: []protocol.OutboxItem{
			{OutboxSeq: 1, EventID: "b1_scratch_ok", FrameType: protocol.OutboxFrameState, Payload: map[string]any{
				"state":            "succeeded",
				"stopReason":       "end_turn",
				"completionSource": "prompt_end_turn",
			}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	attScratch, _ := s.GetAttemptRecord(ctx, crScratch.Attempt.AttemptID)
	if attScratch.State != protocol.AttemptSucceeded {
		t.Fatalf("expected _scratch pure chat to succeed, got %s", attScratch.State)
	}

	// 3. Project annotation turn with NO verified delivery MUST NOT succeed and MUST release queued annotations back to open!
	crProj, err := s.CreateTask(ctx, store.CreateTaskParams{
		ProjectID:     "proj-a",
		Goal:          "initial",
		MachineID:     "hub-node",
		Adapter:       protocol.AdapterAgy,
		CreateAttempt: true,
		LeaseTTLMs:    45000,
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.IngestOutboxBatch(ctx, "hub-node", "run_b1", protocol.AttemptOutboxBatchFrame{
		AttemptID:  crProj.Attempt.AttemptID,
		LeaseToken: crProj.Attempt.LeaseToken,
		Items: []protocol.OutboxItem{
			{OutboxSeq: 1, EventID: "b1_dlv1", FrameType: protocol.OutboxFrameDeliveryPublished, Payload: map[string]any{
				"deliveryId": "dlv_b1_1", "baseSha": baseSHA, "headSha": head1, "summary": "v1",
			}},
			{OutboxSeq: 2, EventID: "b1_done1", FrameType: protocol.OutboxFrameState, Payload: map[string]any{
				"state": "succeeded", "completionSource": "explicit_deliver",
			}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	ann, _, _, err := s.CreateAnnotation(ctx, store.CreateAnnotationParams{
		DeliveryID: "dlv_b1_1",
		Source:     protocol.AnnotationSourceDiffDrawer,
		Anchor:     protocol.AnnotationAnchor{Path: "main.go", StartLine: 1},
		Body:       "Fix nil check",
	})
	if err != nil {
		t.Fatal(err)
	}
	disp, err := s.DispatchAnnotations(ctx, store.DispatchAnnotationsParams{
		TaskID:        crProj.Task.TaskID,
		AnnotationIDs: []string{ann.AnnotationID},
		MachineID:     "hub-node",
		Adapter:       protocol.AdapterAgy,
	})
	if err != nil || disp.Attempt == nil {
		t.Fatalf("DispatchAnnotations failed: %+v err=%v", disp, err)
	}
	// Attempt 2 claims succeeded WITHOUT publishing any verified delivery
	_, err = s.IngestOutboxBatch(ctx, "hub-node", "run_b1", protocol.AttemptOutboxBatchFrame{
		AttemptID:  disp.Attempt.AttemptID,
		LeaseToken: disp.Attempt.LeaseToken,
		Items: []protocol.OutboxItem{
			{OutboxSeq: 1, EventID: "b1_att2_nodlv", FrameType: protocol.OutboxFrameState, Payload: map[string]any{
				"state": "succeeded", "stopReason": "end_turn", "completionSource": "prompt_end_turn",
			}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	att2, _ := s.GetAttemptRecord(ctx, disp.Attempt.AttemptID)
	if att2.State != protocol.AttemptFailed || att2.ErrorCode != "NO_VERIFIED_DELIVERY" {
		t.Fatalf("expected NO_VERIFIED_DELIVERY failure, got state=%s err=%s", att2.State, att2.ErrorCode)
	}
	var annStatus string
	_ = s.ReadDB().QueryRowContext(ctx, `SELECT status FROM annotations WHERE annotation_id = ?`, ann.AnnotationID).Scan(&annStatus)
	if annStatus != string(protocol.AnnotationOpen) {
		t.Fatalf("expected annotation released back to open when no delivery produced, got %s", annStatus)
	}

	// 4. Unresolved tool failure with delivery -> needs_verification, NOT succeeded, annotation NOT addressed!
	head2 := pushMirrorCommit(t, mirrorPath, workRepo, "dlv_b1_2", "package main\n// b1-2\nfunc main() {}\n")
	disp3, err := s.DispatchAnnotations(ctx, store.DispatchAnnotationsParams{
		TaskID:        crProj.Task.TaskID,
		AnnotationIDs: []string{ann.AnnotationID},
		MachineID:     "hub-node",
		Adapter:       protocol.AdapterAgy,
	})
	if err != nil || disp3.Attempt == nil {
		t.Fatal(err)
	}
	_, err = s.IngestOutboxBatch(ctx, "hub-node", "run_b1", protocol.AttemptOutboxBatchFrame{
		AttemptID:  disp3.Attempt.AttemptID,
		LeaseToken: disp3.Attempt.LeaseToken,
		Items: []protocol.OutboxItem{
			{OutboxSeq: 1, EventID: "b1_dlv2", FrameType: protocol.OutboxFrameDeliveryPublished, Payload: map[string]any{
				"deliveryId": "dlv_b1_2", "baseSha": baseSHA, "headSha": head2, "summary": "v2",
			}},
			{OutboxSeq: 2, EventID: "b1_att3_unres", FrameType: protocol.OutboxFrameState, Payload: map[string]any{
				"state":                       "succeeded",
				"stopReason":                  "end_turn",
				"unresolvedRejectedToolCount": 1,
			}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	att3, _ := s.GetAttemptRecord(ctx, disp3.Attempt.AttemptID)
	if att3.State != protocol.AttemptNeedsVerification {
		t.Fatalf("expected needs_verification with unresolved tool rejection, got %s", att3.State)
	}
	_ = s.ReadDB().QueryRowContext(ctx, `SELECT status FROM annotations WHERE annotation_id = ?`, ann.AnnotationID).Scan(&annStatus)
	if annStatus == string(protocol.AnnotationAddressed) {
		t.Fatalf("annotation must NOT be marked addressed on needs_verification")
	}
}

func setupAnnotationNeedsVerification(t *testing.T) (*store.Store, *store.AttemptRecord, protocol.AnnotationView) {
	t.Helper()
	s := openTestStore(t)
	ctx := t.Context()
	mirrorPath, workRepo, baseSHA := setupRealMirror(t, s, "proj-a")
	head1 := pushMirrorCommit(t, mirrorPath, workRepo, "dlv_b11_1", "package main\n// b11\nfunc main() {}\n")

	cr, err := s.CreateTask(ctx, store.CreateTaskParams{
		ProjectID: "proj-a", Goal: "original goal", MachineID: "hub-node", Adapter: protocol.AdapterAgy,
		CreateAttempt: true, LeaseTTLMs: 45000,
	})
	if err != nil {
		t.Fatal(err)
	}
	tid := cr.Task.TaskID
	_, err = s.IngestOutboxBatch(ctx, "hub-node", "run_b11", protocol.AttemptOutboxBatchFrame{
		AttemptID: cr.Attempt.AttemptID, LeaseToken: cr.Attempt.LeaseToken,
		Items: []protocol.OutboxItem{
			{OutboxSeq: 1, EventID: "b11_d1", FrameType: protocol.OutboxFrameDeliveryPublished, Payload: map[string]any{
				"deliveryId": "dlv_b11_1", "baseSha": baseSHA, "headSha": head1, "summary": "v1",
			}},
			{OutboxSeq: 2, EventID: "b11_s1", FrameType: protocol.OutboxFrameState, Payload: map[string]any{
				"state": "succeeded", "completionSource": "explicit_deliver",
			}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	ann, _, _, err := s.CreateAnnotation(ctx, store.CreateAnnotationParams{
		DeliveryID: "dlv_b11_1", Source: protocol.AnnotationSourceDiffDrawer,
		Anchor: protocol.AnnotationAnchor{Path: "main.go", StartLine: 1}, Body: "Check error handling",
	})
	if err != nil {
		t.Fatal(err)
	}
	disp, err := s.DispatchAnnotations(ctx, store.DispatchAnnotationsParams{
		TaskID: tid, AnnotationIDs: []string{ann.AnnotationID}, MachineID: "hub-node", Adapter: protocol.AdapterAgy,
	})
	if err != nil || disp.Attempt == nil {
		t.Fatal(err)
	}
	attNV := disp.Attempt
	// Transition attNV to needs_verification (leaving ann stranded in queued on attNV!)
	_, err = s.IngestOutboxBatch(ctx, "hub-node", "run_b11", protocol.AttemptOutboxBatchFrame{
		AttemptID: attNV.AttemptID, LeaseToken: attNV.LeaseToken,
		Items: []protocol.OutboxItem{
			{OutboxSeq: 1, EventID: "b11_nv", FrameType: protocol.OutboxFrameState, Payload: map[string]any{
				"state": "needs_verification", "completionSource": "quiet_timeout",
			}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	return s, attNV, ann
}

func TestVerifiedAnnotationDispatchWithoutAttemptID(t *testing.T) {
	t.Parallel()
	s, previous, ann := setupAnnotationNeedsVerification(t)
	params := store.DispatchAnnotationsParams{
		TaskID: previous.TaskID, AnnotationIDs: []string{ann.AnnotationID},
		MachineID: "hub-node", Adapter: protocol.AdapterAgy, ActorID: "human",
	}
	if _, err := s.DispatchAnnotations(t.Context(), params); !errors.Is(err, store.ErrVerificationRequired) {
		t.Fatalf("unverified dispatch error = %v", err)
	}
	params.VerifiedSite = true
	result, err := s.DispatchAnnotations(t.Context(), params)
	if err != nil || result.Attempt == nil || result.Attempt.AttemptNo != previous.AttemptNo+1 || result.QueuedCount != 1 {
		t.Fatalf("verified dispatch = %+v, err=%v", result, err)
	}
}

func TestNeedsVerificationGateAndAnnotationTransfer(t *testing.T) {
	t.Parallel()
	s, attNV, ann := setupAnnotationNeedsVerification(t)
	ctx := t.Context()
	tid := attNV.TaskID
	// Enqueue a pending input while idle -> ConsumeNextPendingInput MUST refuse to pop while needs_verification!
	_, _, err := s.EnqueuePendingInput(ctx, tid, protocol.PendingInputFollowup, protocol.PendingSourceHuman, "queued msg", nil, "human")
	if err != nil {
		t.Fatal(err)
	}
	poppedNV, attNVPop, _, err := s.ConsumeNextPendingInput(ctx, store.ConsumeNextPendingInputParams{
		TaskID: tid, MachineID: "hub-node", Adapter: protocol.AdapterAgy,
	})
	if err != nil || poppedNV != nil || attNVPop != nil {
		t.Fatalf("expected ConsumeNextPendingInput blocked by needs_verification (nil, nil, nil), got popped=%+v att=%+v err=%v", poppedNV, attNVPop, err)
	}
	// Idle SubmitFollowupAtomic without verifiedSite MUST return ErrVerificationRequired!
	if _, err := s.SubmitFollowupAtomic(ctx, store.SubmitFollowupParams{
		TaskID: tid, Body: "bypass", Mode: protocol.FollowupModeQueue, MachineID: "hub-node", Adapter: protocol.AdapterAgy, ActorID: "human",
	}); !errors.Is(err, store.ErrVerificationRequired) {
		t.Fatalf("expected idle SubmitFollowupAtomic blocked by needs_verification, got %v", err)
	}
	// DispatchAnnotations with wrong VerifiedAttemptID MUST return ErrVerificationRequired!
	ann2, _, _, _ := s.CreateAnnotation(ctx, store.CreateAnnotationParams{
		DeliveryID: "dlv_b11_1", Source: protocol.AnnotationSourceDiffDrawer,
		Anchor: protocol.AnnotationAnchor{Path: "main.go", StartLine: 2}, Body: "Second note",
	})
	if _, err := s.DispatchAnnotations(ctx, store.DispatchAnnotationsParams{
		TaskID: tid, AnnotationIDs: []string{ann2.AnnotationID}, MachineID: "hub-node", Adapter: protocol.AdapterAgy,
		VerifiedSite: true, VerifiedAttemptID: "att_wrong",
	}); !errors.Is(err, store.ErrVerificationRequired) {
		t.Fatalf("expected DispatchAnnotations with mismatched verifiedAttemptId blocked, got %v", err)
	}

	// Verified retry targeting attNV MUST succeed, transfer stranded queued annotation, and preserve original prompt!
	_, retryAtt, _, err := s.CreateNextAttempt(ctx, store.CreateNextAttemptParams{
		TaskID: tid, MachineID: "hub-node", Adapter: protocol.AdapterAgy,
		TriggerKind: protocol.TriggerRetry, VerifiedSite: true, VerifiedAttemptID: attNV.AttemptID, ActorID: "human",
	})
	if err != nil {
		t.Fatalf("verified retry failed: %v", err)
	}
	var trigAtt, status string
	_ = s.ReadDB().QueryRowContext(ctx, `SELECT status, triggered_attempt_id FROM annotations WHERE annotation_id = ?`, ann.AnnotationID).Scan(&status, &trigAtt)
	if status != string(protocol.AnnotationQueued) || trigAtt != retryAtt.AttemptID {
		t.Fatalf("expected stranded annotation transferred to retryAtt %s, got status=%s trig=%s", retryAtt.AttemptID, status, trigAtt)
	}
	if retryAtt.TriggerPayloadJSON == "" || retryAtt.TriggerPayloadJSON == "{}" {
		t.Fatalf("expected retry attempt to preserve original trigger payload, got %q", retryAtt.TriggerPayloadJSON)
	}
}
