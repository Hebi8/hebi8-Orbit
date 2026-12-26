package hub

import (
	"context"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

func TestStalledRunnerSendQueueSaturatedFastReturn(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dataDir := t.TempDir()
	st, err := store.Open(ctx, dataDir+"/orbit.sqlite")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	srv, err := NewServer(ctx, ServerOptions{
		Store: st,
		HubConfig: protocol.HubConfig{
			DataDir:    dataDir,
			ConfigDir:  t.TempDir(),
			ListenAddr: "127.0.0.1:0",
		},
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	rc := &runnerConn{
		machineID:        "stalled-box",
		runnerInstanceID: "inst-stalled",
		sendCh:           make(chan outboundFrame, 1),
		done:             make(chan struct{}),
		pumpDone:         make(chan struct{}),
		pendingRPC:       map[string]chan protocol.RunnerRPCResultFrame{},
	}
	// Deterministically saturate sendCh with no write pump draining it.
	rc.sendCh <- outboundFrame{data: []byte(`{"type":"noop"}`)}
	srv.runners.register(rc)
	defer func() {
		close(rc.done)
		close(rc.pumpDone)
	}()

	att := store.AttemptRecord{
		AttemptID: "att_stalled_01",
		TaskID:    "tsk_stalled_01",
		MachineID: "stalled-box",
		State:     protocol.AttemptLeased,
	}
	start := time.Now()
	dispatched, pending := srv.dispatchAttemptFastReturnStatus(ctx, att, attemptDispatchMeta{})
	elapsed := time.Since(start)
	if dispatched {
		t.Fatalf("expected dispatched=false when runner sendCh is saturated")
	}
	if pending {
		t.Fatalf("expected pending=false (proven unsent) when sendCh is saturated, got pending=true")
	}
	if elapsed > 250*time.Millisecond {
		t.Fatalf("expected fast return in <=250ms, took %v", elapsed)
	}
}
