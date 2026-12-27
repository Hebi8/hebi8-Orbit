package runner_test

import (
	"context"
	"testing"
	"time"

	acp "github.com/coder/acp-go-sdk"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/runner"
)

func startStandaloneRunner(t *testing.T, drv *FakeAcpDriver, mutate func(*runner.Config)) *runner.Runner {
	t.Helper()
	cfg := runner.Config{
		MachineID:  "hub-node",
		DataDir:    t.TempDir(),
		SocketPath: "none",
		Driver:     drv,
	}
	if mutate != nil {
		mutate(&cfg)
	}
	r, err := runner.New(context.Background(), cfg)
	if err != nil {
		t.Fatalf("runner.New: %v", err)
	}
	if err := r.Start(context.Background()); err != nil {
		t.Fatalf("runner.Start: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = r.Close(ctx)
	})
	return r
}

// ============================================================================
// B18, S1: Unsupported Adapter + MaxLiveWorkers
// ============================================================================
func TestUnsupportedAdapterAndMaxWorkers(t *testing.T) {
	t.Parallel()

	t.Run("RunnerRejectsUnsupportedAdapter", func(t *testing.T) {
		t.Parallel()
		drv := NewFakeAcpDriver()
		r := startStandaloneRunner(t, drv, nil)

		r.HandleDispatch(protocol.AttemptDispatchFrame{
			AttemptID:  "att_bad_adapter",
			TaskID:     "tsk_bad",
			ProjectID:  "_scratch",
			LeaseToken: "tok_bad",
			Adapter:    protocol.AdapterCodex,
			Prompt:     "noop",
		})
		if err := r.WaitAttemptDone(context.Background(), "att_bad_adapter"); err != nil {
			t.Fatal(err)
		}
		drv.mu.Lock()
		prompted := len(drv.promptCalls)
		drv.mu.Unlock()
		if prompted != 0 {
			t.Fatalf("unsupported adapter should never invoke driver Prompt, got %d calls", prompted)
		}
	})

	t.Run("MaxLiveWorkersEvictsIdleSession", func(t *testing.T) {
		t.Parallel()
		drv := NewFakeAcpDriver()
		r := startStandaloneRunner(t, drv, func(c *runner.Config) {
			c.MaxLiveWorkers = 1
		})

		// Run session 1 on _scratch -> stays live idle
		r.HandleDispatch(protocol.AttemptDispatchFrame{
			AttemptID: "att_s1_1", TaskID: "tsk_s1_1", ProjectID: "_scratch", LeaseToken: "tok1",
			Adapter: protocol.AdapterAgy, WBSessionID: "ses_s1_1", Prompt: "hello 1",
		})
		_ = r.WaitAttemptDone(context.Background(), "att_s1_1")
		_, sid1, _, _ := r.SessionStateSnapshot("ses_s1_1")

		// Run session 2 -> MaxLiveWorkers=1 MUST evict idle ses_s1_1 via CloseSession!
		r.HandleDispatch(protocol.AttemptDispatchFrame{
			AttemptID: "att_s1_2", TaskID: "tsk_s1_2", ProjectID: "_scratch", LeaseToken: "tok2",
			Adapter: protocol.AdapterAgy, WBSessionID: "ses_s1_2", Prompt: "hello 2",
		})
		_ = r.WaitAttemptDone(context.Background(), "att_s1_2")

		drv.mu.Lock()
		closed := append([]acp.SessionId(nil), drv.closeCalls...)
		drv.mu.Unlock()
		foundClosed := false
		for _, c := range closed {
			if c == sid1 {
				foundClosed = true
			}
		}
		if !foundClosed {
			t.Fatalf("expected MaxLiveWorkers=1 to evict idle sid1=%s via CloseSession, closeCalls=%v", sid1, closed)
		}
	})
}
