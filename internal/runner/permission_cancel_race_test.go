package runner

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	acp "github.com/coder/acp-go-sdk"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

func TestConcurrentDecisionAndRPCCancelAlwaysEmitsSingleCancelAck(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	outbox, err := OpenLocalOutbox(ctx, filepath.Join(t.TempDir(), "outbox.sqlite"))
	if err != nil {
		t.Fatalf("OpenLocalOutbox: %v", err)
	}
	t.Cleanup(func() { _ = outbox.Close() })

	r := &Runner{
		cfg: Config{
			MachineID:        "hub-node",
			PermissionPolicy: defaultPermissionPolicy,
		},
		instanceID:   "ri_race_1",
		runCtx:       ctx,
		outbox:       outbox,
		coalescer:    NewChunkCoalescer(50*time.Millisecond, func(string, string, protocol.EventKind, string, ChunkMeta) {}),
		attempts:     map[string]*attemptContext{},
		sessionOwner: map[acp.SessionId]string{},
		sessions:     map[string]*sessionSlot{},
		outboxWakeCh: make(chan struct{}, 1),
	}

	attemptCtx, cancelAttempt := context.WithCancel(ctx)
	defer cancelAttempt()

	att := &attemptContext{
		dispatch: protocol.AttemptDispatchFrame{
			AttemptID:  "att_race_1",
			TaskID:     "tsk_race_1",
			LeaseToken: "lt_race_1",
			Adapter:    protocol.AdapterAgy,
		},
		state:            protocol.AttemptRunning,
		attemptCtx:       attemptCtx,
		pendingApprovals: map[string]*pendingApprovalHandle{},
		tracker:          NewActiveSwarmTracker("att_race_1"),
	}
	r.attempts[att.dispatch.AttemptID] = att
	r.sessionOwner["sid_race_1"] = att.dispatch.AttemptID

	// Deterministic interleaving:
	// 1. HandleApprovalDecision pops the pending handle from att.pendingApprovals FIRST
	//    (simulating decision arrival right before RPC ctx cancellation).
	// 2. The permission RPC then hits ctx.Done() while attemptCtx stays alive.
	// 3. cleanupCancelledApprovalRPC returns removed=false, handlePermissionRequest reports
	//    ApprovalExpired on handle.resolvedCh, and HandleApprovalDecision persists + enqueues
	//    exactly one OutboxFrameApprovalAck(rpcCancelled=true, outcome=expired) without
	//    falsely recording a tool rejection!
	handle := &pendingApprovalHandle{
		approvalID:    "apr_race_1",
		attemptID:     att.dispatch.AttemptID,
		kind:          protocol.ApprovalACPToolPermission,
		payloadSHA256: "sha_race_1",
		options: []protocol.ApprovalOption{
			{ID: "allow_once", Label: "Allow", Kind: "allow_once"},
			{ID: "reject_once", Label: "Reject", Kind: "reject_once"},
		},
		ch:         make(chan protocol.ApprovalDecisionPayload, 1),
		resolvedCh: make(chan protocol.ApprovalState, 1),
	}
	att.state = protocol.AttemptWaitingApproval
	att.resumeState = protocol.ResumeStateRunning
	att.pendingApprovals[handle.approvalID] = handle

	decisionDone := make(chan struct{})
	go func() {
		defer close(decisionDone)
		r.HandleApprovalDecision(protocol.ApprovalDecisionPayload{
			ApprovalID:    handle.approvalID,
			DecisionID:    "dec_race_1",
			AttemptID:     att.dispatch.AttemptID,
			PayloadSHA256: handle.payloadSHA256,
			OptionID:      "reject_once",
			DecidedBy:     protocol.ApprovalDecidedByHuman,
		})
	}()

	// Wait until HandleApprovalDecision has popped handle from att.pendingApprovals and delivered dec.
	select {
	case <-handle.ch:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for HandleApprovalDecision to claim handle")
	}

	// Now simulate the RPC hitting <-ctx.Done() AFTER HandleApprovalDecision popped the handle!
	removed := r.cleanupCancelledApprovalRPC(att, handle.approvalID, handle, att.dispatch.LeaseToken, attemptCtx.Err() == nil)
	if removed {
		t.Fatal("expected handle to already have been claimed by HandleApprovalDecision")
	}
	handle.resolvedCh <- protocol.ApprovalExpired

	select {
	case <-decisionDone:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for HandleApprovalDecision to complete")
	}

	_, items, err := outbox.ReadUnacked(ctx, att.dispatch.AttemptID, 0, 10)
	if err != nil {
		t.Fatalf("ReadUnacked: %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("expected exactly 1 approval_ack outbox frame, got %d: %+v", len(items), items)
	}
	if items[0].FrameType != protocol.OutboxFrameApprovalAck {
		t.Fatalf("expected OutboxFrameApprovalAck, got %s", items[0].FrameType)
	}
	if items[0].Payload["approvalId"] != handle.approvalID ||
		items[0].Payload["decisionId"] != "dec_race_1" ||
		items[0].Payload["outcome"] != string(protocol.ApprovalExpired) ||
		items[0].Payload["rpcCancelled"] != true {
		t.Fatalf("unexpected cancel ack payload: %+v", items[0].Payload)
	}
	if unresRej, _ := att.tracker.UnresolvedCounts(); unresRej != 0 {
		t.Fatalf("cancelled RPC must not increment unresolved rejected tool count, got %d", unresRej)
	}

	// Verify local handled_approvals recorded ApprovalExpired so redeliveries also emit rpcCancelled=true.
	handled, found, err := outbox.LookupHandledApproval(ctx, "dec_race_1")
	if err != nil || !found || handled.Outcome != protocol.ApprovalExpired {
		t.Fatalf("expected handled approval Outcome=expired, got found=%v rec=%+v err=%v", found, handled, err)
	}

	// Also verify handlePermissionRequest itself returns OutcomeCancelled and signals ApprovalExpired
	// when rpcCtx is already cancelled.
	rpcCtx, cancelRPC := context.WithCancel(ctx)
	cancelRPC()
	permDone := make(chan acp.RequestPermissionResponse, 1)
	go func() {
		resp, _ := r.handlePermissionRequest(rpcCtx, acp.RequestPermissionRequest{
			SessionId: "sid_race_1",
			ToolCall:  acp.ToolCallUpdate{ToolCallId: "tc_race_2", Name: acp.PatchSet("run_command")},
			Options:   []acp.PermissionOption{{OptionId: "allow_once", Name: "Allow", Kind: acp.PermissionOptionKindAllowOnce}},
		})
		permDone <- resp
	}()
	select {
	case resp := <-permDone:
		if resp.Outcome.Cancelled == nil {
			t.Fatalf("expected OutcomeCancelled for pre-cancelled rpcCtx, got %+v", resp)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for handlePermissionRequest")
	}
}
