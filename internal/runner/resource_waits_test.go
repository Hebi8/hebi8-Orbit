package runner_test

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	acp "github.com/coder/acp-go-sdk"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/runner"
	"github.com/Hebi8/hebi8-Orbit/internal/testutil"
)

func TestRunner_PlainFolderAndInPlaceRunConcurrentlyWithoutLocationLock(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tmp := testutil.TempDir(t)
	sharedDir := filepath.Join(tmp, "plain-folder")
	if err := os.MkdirAll(sharedDir, 0o755); err != nil {
		t.Fatal(err)
	}

	var active atomic.Int32
	bothInside := make(chan struct{})
	var once sync.Once

	drv := NewFakeAcpDriver()
	drv.OnPrompt = func(pctx context.Context, d *FakeAcpDriver, sid acp.SessionId, promptText string) (acp.PromptResponse, error) {
		if active.Add(1) == 2 {
			once.Do(func() { close(bothInside) })
		}
		select {
		case <-bothInside:
		case <-time.After(4 * time.Second):
			t.Errorf("second attempt did not enter OnPrompt concurrently (location lock still blocking!)")
		}
		return acp.PromptResponse{StopReason: acp.StopReasonEndTurn}, nil
	}

	r, err := runner.New(ctx, runner.Config{
		MachineID: "hub-node",
		DataDir:   tmp,
		Driver:    drv,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close(context.Background()) }()

	for i, id := range []string{"att_pf_1", "att_pf_2"} {
		r.HandleDispatch(protocol.AttemptDispatchFrame{
			AttemptID:     id,
			TaskID:        "tsk_pf_" + id,
			ProjectID:     "proj_folder",
			LeaseToken:    "lease_" + id,
			Adapter:       protocol.AdapterAgy,
			WBSessionID:   "ses_pf_" + id,
			LocationID:    "loc_shared",
			Isolation:     protocol.IsolationInPlace,
			IsPlainFolder: true,
			RepoPath:      sharedDir,
			WorktreePath:  sharedDir,
			Prompt:        "parallel work " + string(rune('A'+i)),
		})
	}

	for _, id := range []string{"att_pf_1", "att_pf_2"} {
		if err := r.WaitAttemptDone(ctx, id); err != nil {
			t.Fatalf("attempt %s failed: %v", id, err)
		}
		_, items, err := r.Outbox().ReadUnacked(ctx, id, 0, 50)
		if err != nil {
			t.Fatal(err)
		}
		for _, it := range items {
			if it.FrameType == protocol.OutboxFrameState && it.Payload["state"] == string(protocol.AttemptWaitingResource) {
				t.Fatalf("attempt %s unexpectedly entered waiting_resource for shared plain folder: %+v", id, it.Payload)
			}
		}
	}
}

func TestRunner_ExplicitResourceWaitDeduplicatesEvents(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tmp := testutil.TempDir(t)

	att1Started := make(chan struct{})
	releaseAtt1 := make(chan struct{})
	var releaseOnce sync.Once
	releaseHolder := func() { releaseOnce.Do(func() { close(releaseAtt1) }) }
	drv := NewFakeAcpDriver()
	drv.OnPrompt = func(pctx context.Context, d *FakeAcpDriver, sid acp.SessionId, promptText string) (acp.PromptResponse, error) {
		if promptText == "holder" {
			close(att1Started)
			select {
			case <-releaseAtt1:
			case <-pctx.Done():
				return acp.PromptResponse{}, pctx.Err()
			}
		}
		return acp.PromptResponse{StopReason: acp.StopReasonEndTurn}, nil
	}

	r, err := runner.New(ctx, runner.Config{
		MachineID:            "hub-node",
		DataDir:              tmp,
		Driver:               drv,
		ResourcePollInterval: 35 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close(context.Background()) }()
	defer releaseHolder()

	r.HandleDispatch(protocol.AttemptDispatchFrame{
		AttemptID:         "att_res_1",
		TaskID:            "tsk_res_1",
		ProjectID:         protocol.ScratchProjectID,
		LeaseToken:        "lease_res_1",
		Adapter:           protocol.AdapterAgy,
		WBSessionID:       "ses_res_1",
		RequiredResources: []string{"xcode_sim"},
		Prompt:            "holder",
	})
	select {
	case <-att1Started:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for att_res_1 to acquire resource")
	}

	r.HandleDispatch(protocol.AttemptDispatchFrame{
		AttemptID:         "att_res_2",
		TaskID:            "tsk_res_2",
		ProjectID:         protocol.ScratchProjectID,
		LeaseToken:        "lease_res_2",
		Adapter:           protocol.AdapterAgy,
		WBSessionID:       "ses_res_2",
		RequiredResources: []string{"xcode_sim"},
		Prompt:            "waiter",
	})

	// Confirm att_res_2 actually entered AttemptWaitingResource before measuring >3 poll intervals (35ms configured).
	eventually(t, 5*time.Second, func() bool {
		_, items, err := r.Outbox().ReadUnacked(ctx, "att_res_2", 0, 100)
		if err != nil {
			return false
		}
		for _, it := range items {
			if it.FrameType == protocol.OutboxFrameState && it.Payload["state"] == string(protocol.AttemptWaitingResource) {
				return true
			}
		}
		return false
	}, "att_res_2 did not emit AttemptWaitingResource")

	// Wait across 4 poll intervals (35ms configured) to verify AttemptWaitingResource is NOT spammed.
	time.Sleep(140 * time.Millisecond)
	releaseHolder()

	if err := r.WaitAttemptDone(ctx, "att_res_1"); err != nil {
		t.Fatal(err)
	}
	if err := r.WaitAttemptDone(ctx, "att_res_2"); err != nil {
		t.Fatal(err)
	}

	_, items, err := r.Outbox().ReadUnacked(ctx, "att_res_2", 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	waitingCount := 0
	sawSucceeded := false
	for _, it := range items {
		if it.FrameType == protocol.OutboxFrameState {
			if it.Payload["state"] == string(protocol.AttemptWaitingResource) {
				waitingCount++
			}
			if it.Payload["state"] == string(protocol.AttemptSucceeded) {
				sawSucceeded = true
			}
		}
	}
	if waitingCount != 1 {
		t.Fatalf("expected exactly 1 deduplicated waiting_resource event across >2s wait, got %d", waitingCount)
	}
	if !sawSucceeded {
		t.Fatalf("expected att_res_2 to succeed after att_res_1 released xcode_sim")
	}
}
