package runner

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	acp "github.com/coder/acp-go-sdk"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

func TestOutboxErrorDoesNotCorruptRunnerState(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	outbox, err := OpenLocalOutbox(ctx, filepath.Join(t.TempDir(), "outbox.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	r := &Runner{
		runCtx:        ctx,
		outbox:        outbox,
		coalescer:     NewChunkCoalescer(50*time.Millisecond, func(string, string, protocol.EventKind, string, ChunkMeta) {}),
		attempts:      map[string]*attemptContext{},
		sessionOwner:  map[acp.SessionId]string{"sid_b19": "att_b19"},
		sessions:      map[string]*sessionSlot{},
		resourceLocks: map[string]string{"gpu": "att_b19"},
		outboxWakeCh:  make(chan struct{}, 1),
	}
	att := &attemptContext{
		dispatch: protocol.AttemptDispatchFrame{
			AttemptID:  "att_b19",
			LeaseToken: "tok_b19",
		},
		providerSessionID: "sid_b19",
		state:             protocol.AttemptRunning,
		heldResources:     []string{"gpu"},
		tracker:           NewActiveSwarmTracker("att_b19"),
		pendingApprovals:  map[string]*pendingApprovalHandle{},
		doneCh:            make(chan struct{}),
	}
	r.attempts["att_b19"] = att

	// Close outbox DB to force enqueueOutbox failure!
	_ = outbox.Close()

	if err := r.finalizeAttempt(att, protocol.AttemptSucceeded, map[string]any{"state": "succeeded"}); err == nil {
		t.Fatal("expected finalizeAttempt to return error when outbox DB is closed")
	}
	att.mu.Lock()
	finalized := att.finalized
	att.mu.Unlock()
	if finalized {
		t.Fatal("finalizeAttempt corrupted att.finalized=true despite outbox failure!")
	}
	if r.HeldResourceOwner("gpu") != "att_b19" {
		t.Fatal("finalizeAttempt released resource despite outbox failure!")
	}
}
