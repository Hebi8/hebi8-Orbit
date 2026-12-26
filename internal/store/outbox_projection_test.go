package store_test

import (
	"context"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

func TestIngestOutboxInTxLeaseExpiryAndPerFrameProjection(t *testing.T) {
	t.Parallel()
	s := openTestStore(t)
	ctx := context.Background()
	mirrorPath, workRepo, baseSHA := setupRealMirror(t, s, "proj-a")
	headExp := pushMirrorCommit(t, mirrorPath, workRepo, "dlv_b4_exp", "package main\n// exp\nfunc main() {}\n")
	headFormal := pushMirrorCommit(t, mirrorPath, workRepo, "dlv_b4_formal", "package main\n// formal\nfunc main() {}\n")
	headPostTerm := pushMirrorCommit(t, mirrorPath, workRepo, "dlv_b4_post", "package main\n// post\nfunc main() {}\n")

	// Part A: lease already expired, scanner has NOT run yet -> IngestOutboxBatch MUST expire in-tx and route to late_history!
	crA, err := s.CreateTask(ctx, store.CreateTaskParams{
		ProjectID:     "proj-a",
		Goal:          "expired before scanner",
		MachineID:     "mac-node",
		Adapter:       protocol.AdapterAgy,
		CreateAttempt: true,
		LeaseTTLMs:    45000,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateAttemptLeaseExpiry(ctx, crA.Attempt.AttemptID, time.Now().UnixMilli()-5000); err != nil {
		t.Fatal(err)
	}
	resA, err := s.IngestOutboxBatch(ctx, "mac-node", "run_b4", protocol.AttemptOutboxBatchFrame{
		AttemptID:  crA.Attempt.AttemptID,
		LeaseToken: crA.Attempt.LeaseToken,
		Items: []protocol.OutboxItem{
			{OutboxSeq: 1, EventID: "b4_exp_dlv", FrameType: protocol.OutboxFrameDeliveryPublished, Payload: map[string]any{
				"deliveryId": "dlv_b4_exp", "baseSha": baseSHA, "headSha": headExp, "summary": "should be late",
			}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if resA.AcceptedMode != protocol.OutboxModeLateHistory {
		t.Fatalf("expected late_history for expired lease before scanner, got %s", resA.AcceptedMode)
	}
	attA, _ := s.GetAttemptRecord(ctx, crA.Attempt.AttemptID)
	if attA.State != protocol.AttemptExpired {
		t.Fatalf("expected attempt transitioned to expired in-tx, got %s", attA.State)
	}
	dlvExp, _, _, _, err := s.GetDeliveryDetail(ctx, "dlv_b4_exp")
	if err != nil || !dlvExp.LateArrival {
		t.Fatalf("expected dlv_b4_exp recorded as late_arrival=true, got %+v err=%v", dlvExp, err)
	}
	taskA, _ := s.GetTask(ctx, crA.Task.TaskID)
	if taskA.LatestDeliveryID != "" {
		t.Fatalf("expired lease delivery must NOT set latest_delivery_id, got %s", taskA.LatestDeliveryID)
	}

	// Part B: Single batch contains [delivery_published(dlv_b4_formal), state=succeeded, delivery_published(dlv_b4_post)].
	// Per-frame projection check MUST route seq=3 to late_history without overwriting latest_delivery_id!
	crB, err := s.CreateTask(ctx, store.CreateTaskParams{
		ProjectID:     "proj-a",
		Goal:          "per-frame terminal check",
		MachineID:     "mac-node",
		Adapter:       protocol.AdapterAgy,
		CreateAttempt: true,
		LeaseTTLMs:    45000,
	})
	if err != nil {
		t.Fatal(err)
	}
	resB, err := s.IngestOutboxBatch(ctx, "mac-node", "run_b4", protocol.AttemptOutboxBatchFrame{
		AttemptID:  crB.Attempt.AttemptID,
		LeaseToken: crB.Attempt.LeaseToken,
		Items: []protocol.OutboxItem{
			{OutboxSeq: 1, EventID: "b4_f1", FrameType: protocol.OutboxFrameDeliveryPublished, Payload: map[string]any{
				"deliveryId": "dlv_b4_formal", "baseSha": baseSHA, "headSha": headFormal, "summary": "formal",
			}},
			{OutboxSeq: 2, EventID: "b4_f2", FrameType: protocol.OutboxFrameState, Payload: map[string]any{
				"state": "succeeded", "completionSource": "explicit_deliver",
			}},
			{OutboxSeq: 3, EventID: "b4_f3", FrameType: protocol.OutboxFrameDeliveryPublished, Payload: map[string]any{
				"deliveryId": "dlv_b4_post", "baseSha": baseSHA, "headSha": headPostTerm, "summary": "post-terminal same batch",
			}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if resB.AckedOutboxSeq != 3 {
		t.Fatalf("expected acked=3, got %+v", resB)
	}
	taskB, _ := s.GetTask(ctx, crB.Task.TaskID)
	if taskB.LatestDeliveryID != "dlv_b4_formal" {
		t.Fatalf("post-terminal frame in same batch overwrote latest_delivery_id: got %s", taskB.LatestDeliveryID)
	}
	dlvPost, _, _, _, err := s.GetDeliveryDetail(ctx, "dlv_b4_post")
	if err != nil || !dlvPost.LateArrival {
		t.Fatalf("expected post-terminal delivery in same batch archived as late_arrival=true, got %+v err=%v", dlvPost, err)
	}

	// Part C: A followup failure after a previously-seen turn MUST increment ready_version so unseen failure rollup re-arms.
	seenRes, err := s.MarkTasksSeen(ctx, []protocol.SeenTaskSyncEntry{{TaskID: crB.Task.TaskID, ReadyVersion: taskB.ReadyVersion}}, "human")
	if err != nil || seenRes.Response.SeenTasks[crB.Task.TaskID] != taskB.ReadyVersion {
		t.Fatalf("MarkTasksSeen: res=%+v err=%v", seenRes, err)
	}
	fuRes, err := s.SubmitFollowupAtomic(ctx, store.SubmitFollowupParams{
		TaskID:          crB.Task.TaskID,
		Body:            "rerun and fail",
		Mode:            protocol.FollowupModeQueue,
		Source:          protocol.PendingSourceHuman,
		MachineID:       "mac-node",
		Adapter:         protocol.AdapterAgy,
		ActorKind:       protocol.ActorHuman,
		ActorID:         "human",
		InputProvenance: protocol.InputProvenanceHumanDirect,
		LeaseTTLMs:      45000,
	})
	if err != nil || fuRes.Attempt == nil {
		t.Fatalf("SubmitFollowupAtomic: res=%+v err=%v", fuRes, err)
	}
	if _, err := s.IngestOutboxBatch(ctx, "mac-node", "run_b4", protocol.AttemptOutboxBatchFrame{
		AttemptID:  fuRes.Attempt.AttemptID,
		LeaseToken: fuRes.Attempt.LeaseToken,
		Items: []protocol.OutboxItem{
			{OutboxSeq: 1, EventID: "b4_fail_state", FrameType: protocol.OutboxFrameState, Payload: map[string]any{
				"state": "failed", "errorCode": "EXEC_ERR", "errorDetail": "boom",
			}},
		},
	}); err != nil {
		t.Fatal(err)
	}
	taskBAfterFail, err := s.GetTask(ctx, crB.Task.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	if taskBAfterFail.State != protocol.TaskStateFailed || taskBAfterFail.ReadyVersion <= taskB.ReadyVersion || taskBAfterFail.SeenReadyVersion >= taskBAfterFail.ReadyVersion {
		t.Fatalf("expected failed followup to advance readyVersion past seenReadyVersion: before=%d after=%+v", taskB.ReadyVersion, taskBAfterFail)
	}
}
