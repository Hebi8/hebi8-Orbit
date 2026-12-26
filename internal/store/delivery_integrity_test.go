package store_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

func TestMirrorAndBlobVerificationAndDuplicateIdempotency(t *testing.T) {
	t.Parallel()
	s := openTestStore(t)
	ctx := context.Background()
	mirrorPath, workRepo, baseSHA := setupRealMirror(t, s, "proj-a")
	headOK := pushMirrorCommit(t, mirrorPath, workRepo, "dlv_b12_ok", "package main\n// b12\nfunc main() {}\n")

	cr, _ := s.CreateTask(ctx, store.CreateTaskParams{
		ProjectID: "proj-a", Goal: "verify delivery", MachineID: "hub-node", Adapter: protocol.AdapterAgy,
		CreateAttempt: true, LeaseTTLMs: 45000,
	})

	// 1. Missing ref / wrong SHA MUST fail with ErrDeliveryVerifyFailed
	_, err := s.IngestOutboxBatch(ctx, "hub-node", "run_b12", protocol.AttemptOutboxBatchFrame{
		AttemptID: cr.Attempt.AttemptID, LeaseToken: cr.Attempt.LeaseToken,
		Items: []protocol.OutboxItem{
			{OutboxSeq: 1, EventID: "b12_badref", FrameType: protocol.OutboxFrameDeliveryPublished, Payload: map[string]any{
				"deliveryId": "dlv_nonexistent", "baseSha": baseSHA, "headSha": headOK, "summary": "bad",
			}},
		},
	})
	if !errors.Is(err, store.ErrDeliveryVerifyFailed) {
		t.Fatalf("expected ErrDeliveryVerifyFailed for missing mirror ref, got %v", err)
	}

	// 2. Missing blob MUST fail with ErrDeliveryVerifyFailed
	blobBytes := []byte("binary-attachment-content")
	sum := sha256.Sum256(blobBytes)
	blobSHA := hex.EncodeToString(sum[:])
	_, err = s.IngestOutboxBatch(ctx, "hub-node", "run_b12", protocol.AttemptOutboxBatchFrame{
		AttemptID: cr.Attempt.AttemptID, LeaseToken: cr.Attempt.LeaseToken,
		Items: []protocol.OutboxItem{
			{OutboxSeq: 1, EventID: "b12_badblob", FrameType: protocol.OutboxFrameDeliveryPublished, Payload: map[string]any{
				"deliveryId": "dlv_b12_ok", "baseSha": baseSHA, "headSha": headOK, "summary": "with missing blob",
				"blobs": []map[string]any{{"path": "report.bin", "sha256": blobSHA, "size": len(blobBytes)}},
			}},
		},
	})
	if !errors.Is(err, store.ErrBlobMismatch) {
		t.Fatalf("expected ErrBlobMismatch for missing blob, got %v", err)
	}

	// 3. Persist blob on disk + DB -> delivery_published succeeds and increments ref_count!
	blobPath := filepath.Join(t.TempDir(), blobSHA)
	if err := os.WriteFile(blobPath, blobBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := s.PutBlobRecord(ctx, blobSHA, int64(len(blobBytes)), blobPath); err != nil {
		t.Fatal(err)
	}
	resOK, err := s.IngestOutboxBatch(ctx, "hub-node", "run_b12", protocol.AttemptOutboxBatchFrame{
		AttemptID: cr.Attempt.AttemptID, LeaseToken: cr.Attempt.LeaseToken,
		Items: []protocol.OutboxItem{
			{OutboxSeq: 1, EventID: "b12_good", FrameType: protocol.OutboxFrameDeliveryPublished, Payload: map[string]any{
				"deliveryId": "dlv_b12_ok", "baseSha": baseSHA, "headSha": headOK, "summary": "verified",
				"blobs": []map[string]any{{"path": "report.bin", "sha256": blobSHA, "size": len(blobBytes)}},
			}},
		},
	})
	if err != nil || resOK.AckedOutboxSeq != 1 {
		t.Fatalf("expected verified delivery_published to succeed, got %+v err=%v", resOK, err)
	}
	blobRec, err := s.GetBlobRecord(ctx, blobSHA)
	if err != nil || blobRec.RefCount != 1 {
		t.Fatalf("expected blob ref_count=1, got %+v err=%v", blobRec, err)
	}

	// 4. B13: Resolve inbox card via task checkpoint, then send DUPLICATE delivery_published with same (delivery_id, head_sha) ->
	// MUST be idempotent: NO duplicate event, inbox stays resolved, ref_count stays 1!
	if _, _, err := s.MarkTaskReviewCheckpoint(ctx, cr.Task.TaskID, "human"); err != nil {
		t.Fatal(err)
	}
	resDup, err := s.IngestOutboxBatch(ctx, "hub-node", "run_b12", protocol.AttemptOutboxBatchFrame{
		AttemptID: cr.Attempt.AttemptID, LeaseToken: cr.Attempt.LeaseToken,
		Items: []protocol.OutboxItem{
			{OutboxSeq: 2, EventID: "b13_dup", FrameType: protocol.OutboxFrameDeliveryPublished, Payload: map[string]any{
				"deliveryId": "dlv_b12_ok", "baseSha": baseSHA, "headSha": headOK, "summary": "verified retry",
				"blobs": []map[string]any{{"path": "report.bin", "sha256": blobSHA, "size": len(blobBytes)}},
			}},
		},
	})
	if err != nil || resDup.AckedOutboxSeq != 2 {
		t.Fatalf("duplicate delivery_published should be idempotent, got %+v err=%v", resDup, err)
	}
	var inboxState string
	_ = s.ReadDB().QueryRowContext(ctx, `SELECT state FROM inbox_items WHERE inbox_id = 'inb:dlv:dlv_b12_ok'`).Scan(&inboxState)
	if inboxState != string(protocol.InboxResolved) {
		t.Fatalf("duplicate delivery_published illegally reopened resolved inbox card: %s", inboxState)
	}
	blobRec, _ = s.GetBlobRecord(ctx, blobSHA)
	if blobRec.RefCount != 1 {
		t.Fatalf("duplicate delivery_published incremented blob ref_count to %d", blobRec.RefCount)
	}
}

func TestCrossAttemptDeliveryReuseRejected(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openTestStore(t)
	mirrorPath, workRepo, baseSHA := setupRealMirror(t, s, "proj-a")
	head1 := pushMirrorCommit(t, mirrorPath, workRepo, "dlv_new4_d1", "package main\n// n4\nfunc main() {}\n")

	cr, _ := s.CreateTask(ctx, store.CreateTaskParams{
		ProjectID: "proj-a", Goal: "n4", MachineID: "hub-node", Adapter: protocol.AdapterAgy,
		BaseSHA: baseSHA, CreateAttempt: true, LeaseTTLMs: 45000,
	})
	att1 := cr.Attempt
	_ = s.BindAttemptRunnerInstance(ctx, att1.AttemptID, "run_n4")
	_, err := s.IngestOutboxBatch(ctx, "hub-node", "run_n4", protocol.AttemptOutboxBatchFrame{
		AttemptID: att1.AttemptID, LeaseToken: att1.LeaseToken,
		Items: []protocol.OutboxItem{
			{OutboxSeq: 1, EventID: "n4_d1", FrameType: protocol.OutboxFrameDeliveryPublished, Payload: map[string]any{"deliveryId": "dlv_new4_d1", "baseSha": baseSHA, "headSha": head1, "gitRef": "refs/orbit/deliveries/dlv_new4_d1", "summary": "D1"}},
			{OutboxSeq: 2, EventID: "n4_s1", FrameType: protocol.OutboxFrameState, Payload: map[string]any{"state": "succeeded"}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	// Start Attempt 2 and try to re-publish Attempt 1's deliveryId -> MUST reject with ErrConflict!
	f2, _ := s.SubmitFollowupAtomic(ctx, store.SubmitFollowupParams{
		TaskID: cr.Task.TaskID, Body: "turn 2", MachineID: "hub-node", Adapter: protocol.AdapterAgy, LeaseTTLMs: 45000,
	})
	att2 := f2.Attempt
	_ = s.BindAttemptRunnerInstance(ctx, att2.AttemptID, "run_n4")
	_, err = s.IngestOutboxBatch(ctx, "hub-node", "run_n4", protocol.AttemptOutboxBatchFrame{
		AttemptID: att2.AttemptID, LeaseToken: att2.LeaseToken,
		Items: []protocol.OutboxItem{
			{OutboxSeq: 1, EventID: "n4_hijack", FrameType: protocol.OutboxFrameDeliveryPublished, Payload: map[string]any{"deliveryId": "dlv_new4_d1", "baseSha": baseSHA, "headSha": head1, "gitRef": "refs/orbit/deliveries/dlv_new4_d1", "summary": "hijack"}},
		},
	})
	if !errors.Is(err, store.ErrConflict) {
		t.Fatalf("expected ErrConflict when Attempt 2 reuses Attempt 1 deliveryId, got %v", err)
	}
	att2Now, _ := s.GetAttemptRecord(ctx, att2.AttemptID)
	if att2Now.OutputDeliveryID != "" {
		t.Fatalf("Attempt 2 must not bind Attempt 1's deliveryId, got %q", att2Now.OutputDeliveryID)
	}
}
