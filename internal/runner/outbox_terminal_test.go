package runner

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	acp "github.com/coder/acp-go-sdk"
)

func newDeliveryRunner(t *testing.T, drv AcpAdapterDriver, hub string) *Runner {
	t.Helper()
	r, err := New(t.Context(), Config{MachineID: "hub-node", DataDir: t.TempDir(), Driver: drv, SocketPath: "none", HubHTTPURL: hub, DeliveryRetryInterval: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close(context.Background()) })
	return r
}

func singleTerminal(t *testing.T, r *Runner, id string) protocol.OutboxItem {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	if err := r.WaitAttemptDone(ctx, id); err != nil {
		t.Fatal(err)
	}
	_, items, err := r.outbox.ReadUnacked(ctx, id, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	var terminal protocol.OutboxItem
	for _, item := range items {
		if item.FrameType != protocol.OutboxFrameState {
			continue
		}
		if terminal.OutboxSeq != 0 {
			t.Fatalf("state after terminal: %+v", items)
		}
		if terminalState(item.Payload) != "" {
			terminal = item
		}
	}
	if terminal.OutboxSeq == 0 {
		t.Fatalf("missing terminal: %+v", items)
	}
	return terminal
}

type cancelledSessionDriver struct {
	stubAdapterDriver
	preparing chan struct{}
}

func (d *cancelledSessionDriver) NewSession(ctx context.Context, _, _ string) (acp.NewSessionResponse, error) {
	close(d.preparing)
	<-ctx.Done()
	return acp.NewSessionResponse{}, ctx.Err()
}

func TestCancelDuringPreparationEmitsOneTerminal(t *testing.T) {
	t.Parallel()
	for _, stage := range []string{"worktree", "session"} {
		t.Run(stage, func(t *testing.T) {
			t.Parallel()
			drv := &cancelledSessionDriver{preparing: make(chan struct{})}
			r := newDeliveryRunner(t, drv, "")
			frame := protocol.AttemptDispatchFrame{AttemptID: "att", TaskID: "task", ProjectID: protocol.ScratchProjectID, LeaseToken: "lease", Adapter: protocol.AdapterAgy}
			if stage == "worktree" {
				frame.WorktreePath = filepath.Join(t.TempDir(), "file")
				if err := os.WriteFile(frame.WorktreePath, nil, 0600); err != nil {
					t.Fatal(err)
				}
			}
			r.HandleDispatch(frame)
			if stage == "session" {
				select {
				case <-drv.preparing:
				case <-time.After(3 * time.Second):
					t.Fatal("session preparation did not start")
				}
			}
			start := time.Now()
			r.HandleCancel(protocol.AttemptCancelFrame{AttemptID: "att", LeaseToken: "lease"})
			if elapsed := time.Since(start); elapsed > 700*time.Millisecond {
				t.Fatalf("waited for unsent prompt: %s", elapsed)
			}
			item := singleTerminal(t, r, "att")
			if item.Payload["promptNotDelivered"] != true || item.Payload["tokenUsage"] != nil {
				t.Fatalf("unexpected preparation result %+v", item)
			}
		})
	}
}

func TestOutboxTerminalSurvivesAckAndDeliveryRetry(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "outbox.db")
	o, err := OpenLocalOutbox(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	if err := o.RecordCancelledAttempt(ctx, "a", "l"); err != nil {
		t.Fatal(err)
	}
	first, err := o.Enqueue(ctx, "a", "l", "failed", protocol.OutboxFrameState, map[string]any{"state": "failed"})
	if err != nil || first.OutboxSeq != 1 {
		t.Fatalf("first terminal %+v, %v", first, err)
	}
	if err := o.AckUpTo(ctx, "a", 1); err != nil {
		t.Fatal(err)
	}
	if err := o.Close(); err != nil {
		t.Fatal(err)
	}
	o, err = OpenLocalOutbox(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer o.Close()
	for _, state := range []string{"cancelled", "running"} {
		if _, _, err := o.EnqueueIdempotent(ctx, "a", "l", state, protocol.OutboxFrameState, map[string]any{"state": state}); err != nil {
			t.Fatal(err)
		}
	}
	if err := o.SavePendingDelivery(ctx, PendingDelivery{DeliveryID: "d", AttemptID: "a", LeaseToken: "l", IsFinal: true}); err != nil {
		t.Fatal(err)
	}
	ok, finalOK, err := o.EmitPendingDeliveryAtomically(ctx, "d", "a", "l", "publish", map[string]any{"deliveryId": "d"}, true, "success", map[string]any{"state": "succeeded"})
	if err != nil || !ok || finalOK {
		t.Fatalf("publish = (%v, %v), %v; want (true, false), nil", ok, finalOK, err)
	}
	_, items, err := o.ReadUnacked(ctx, "a", 0, 10)
	if err != nil || len(items) != 1 || items[0].OutboxSeq != 2 || items[0].FrameType != protocol.OutboxFrameDeliveryPublished {
		t.Fatalf("after ack: %+v, %v", items, err)
	}
}

func TestDeliveryRetryAfterCancellationPreservesCheckpoint(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	repo, _, base := initTestGitRepoAndMirror(t)
	var online atomic.Bool
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method == http.MethodGet {
			w.Write([]byte(`{"heads":[]}`))
			return
		}
		if !online.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Write([]byte(`{"ok":true}`))
	}))
	defer hub.Close()
	drv := &stubAdapterDriver{}
	r := newDeliveryRunner(t, drv, hub.URL)
	pending := make(chan error, 1)
	drv.onPrompt = func(ctx context.Context, _ acp.SessionId, wt, _ string) (acp.PromptResponse, error) {
		if err := os.WriteFile(filepath.Join(wt, "progress.txt"), []byte("checkpoint"), 0600); err != nil {
			t.Error(err)
		}
		_, err := r.HandleLocalDeliver(ctx, LocalDeliverRequest{AttemptID: "a", DeliveryID: "dlv_progress"})
		pending <- err
		<-ctx.Done()
		return acp.PromptResponse{StopReason: acp.StopReasonCancelled, Usage: &acp.Usage{InputTokens: 17}}, nil
	}
	r.HandleDispatch(protocol.AttemptDispatchFrame{AttemptID: "a", TaskID: "task", ProjectID: "demo", LeaseToken: "l", Adapter: protocol.AdapterAgy, Isolation: protocol.IsolationWorktree, RepoPath: repo, BaseSHA: base, MirrorBarePath: "orbit-hub://demo"})
	select {
	case err := <-pending:
		if err == nil {
			t.Fatal("upload unexpectedly succeeded")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no checkpoint")
	}
	r.HandleCancel(protocol.AttemptCancelFrame{AttemptID: "a", LeaseToken: "l"})
	terminal := singleTerminal(t, r, "a")
	pd, found, err := r.outbox.GetPendingDelivery(ctx, "dlv_progress")
	if err != nil || !found || pd.Emitted || pd.IsFinal || pd.TokenUsage == nil || pd.TokenUsage.Input != 17 {
		t.Fatalf("pending checkpoint %+v, %v", pd, err)
	}
	online.Store(true)
	r.retryPendingDeliveries(ctx)
	_, items, err := r.outbox.ReadUnacked(ctx, "a", terminal.OutboxSeq, 10)
	if err != nil || len(items) != 1 || items[0].FrameType != protocol.OutboxFrameDeliveryPublished || items[0].Payload["deliveryId"] != "dlv_progress" {
		t.Fatalf("late publish %+v, %v", items, err)
	}
}

func TestPendingDeliveryUsageWithoutLiveAttempt(t *testing.T) {
	t.Parallel()
	r := newDeliveryRunner(t, &stubAdapterDriver{}, "")
	ctx := t.Context()
	for _, state := range []string{"failed", "succeeded"} {
		pd := PendingDelivery{AttemptID: state, DeliveryID: state, LeaseToken: "lease", IsFinal: true, TokenUsage: &protocol.TokenUsage{CachedWrite: 18}}
		if err := r.outbox.SavePendingDelivery(ctx, pd); err != nil {
			t.Fatal(err)
		}
		if err := r.outbox.MarkDeliveryPushed(ctx, pd.DeliveryID); err != nil {
			t.Fatal(err)
		}
		if state == "failed" {
			saved, _, err := r.outbox.GetPendingDelivery(ctx, state)
			if err != nil {
				t.Fatal(err)
			}
			r.failPermanentPendingDelivery(ctx, saved, "REJECTED", errors.New("rejected"))
		} else {
			r.retryPendingDeliveries(ctx)
		}
		item := singleTerminal(t, r, state)
		usage, _ := item.Payload["tokenUsage"].(map[string]any)
		if item.Payload["state"] != state || usage["cachedWrite"] != float64(18) {
			t.Fatalf("terminal %+v", item)
		}
	}
}

func TestOutboxUpgradePreservesUnackedTerminal(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "outbox.db")
	o, err := OpenLocalOutbox(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := o.Enqueue(ctx, "a", "l", "done", protocol.OutboxFrameState, map[string]any{"state": "succeeded"}); err != nil {
		t.Fatal(err)
	}
	if _, err := o.db.ExecContext(ctx, `ALTER TABLE attempt_cursors DROP COLUMN terminal_state; ALTER TABLE pending_deliveries DROP COLUMN token_usage_json;`); err != nil {
		t.Fatal(err)
	}
	if err := o.Close(); err != nil {
		t.Fatal(err)
	}
	o, err = OpenLocalOutbox(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer o.Close()
	if _, err := o.Enqueue(ctx, "a", "l", "cancel", protocol.OutboxFrameState, map[string]any{"state": "cancelled"}); err != nil {
		t.Fatal(err)
	}
	_, items, err := o.ReadUnacked(ctx, "a", 0, 10)
	if err != nil || len(items) != 1 || items[0].EventID != "done" {
		t.Fatalf("after upgrade: %+v, %v", items, err)
	}
	if _, err := o.ListUnemittedDeliveries(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestFinalizeAttemptCleansMemoryWhenOutboxAlreadyTerminal(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	r := newDeliveryRunner(t, &stubAdapterDriver{}, "")
	att := &attemptContext{
		dispatch:          protocol.AttemptDispatchFrame{AttemptID: "att_won", LeaseToken: "lease_won", Adapter: protocol.AdapterAgy},
		providerSessionID: "sid_won",
		state:             protocol.AttemptRunning,
		heldResources:     []string{"gpu0"},
	}
	r.mu.Lock()
	r.attempts[att.dispatch.AttemptID] = att
	r.sessionOwner[att.providerSessionID] = att.dispatch.AttemptID
	r.resourceLocks["gpu0"] = att.dispatch.AttemptID
	r.mu.Unlock()

	if err := r.outbox.SavePendingDelivery(ctx, PendingDelivery{DeliveryID: "dlv_won", AttemptID: "att_won", LeaseToken: "lease_won", IsFinal: true}); err != nil {
		t.Fatal(err)
	}
	ok, finalOK, err := r.outbox.EmitPendingDeliveryAtomically(ctx, "dlv_won", "att_won", "lease_won", "evt_dlv", map[string]any{"deliveryId": "dlv_won"}, true, "evt_fin", map[string]any{"state": "succeeded"})
	if err != nil || !ok || !finalOK {
		t.Fatalf("atomic emit failed: ok=%v finalOK=%v err=%v", ok, finalOK, err)
	}

	if err := r.finalizeAttempt(att, protocol.AttemptCancelled, map[string]any{"state": "cancelled"}); err != nil {
		t.Fatalf("finalizeAttempt returned error: %v", err)
	}
	att.mu.Lock()
	finalized, finalizing, st := att.finalized, att.finalizing, att.state
	att.mu.Unlock()
	if !finalized || finalizing || st != protocol.AttemptSucceeded {
		t.Fatalf("expected finalized=true finalizing=false state=succeeded, got finalized=%v finalizing=%v state=%s", finalized, finalizing, st)
	}
	r.mu.Lock()
	_, stillOwnsSession := r.sessionOwner["sid_won"]
	_, stillHoldsRes := r.resourceLocks["gpu0"]
	r.mu.Unlock()
	if stillOwnsSession || stillHoldsRes {
		t.Fatalf("expected ownership and resources released, sessionOwner=%v resourceLock=%v", stillOwnsSession, stillHoldsRes)
	}
}
