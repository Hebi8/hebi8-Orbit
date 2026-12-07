package scheduler

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-Orbit/busd/internal/model"
	"github.com/Hebi8/hebi8-Orbit/busd/internal/store"
)

func TestSchedulerWakesOnCreateAndFiresOnce(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "bus.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	host := "orbit-hub"
	zero := int64(0)
	_, _ = st.UpsertMailbox(ctx, model.UpsertMailboxRequest{
		MailboxID:  "task:bg",
		HostID:     &host,
		DebounceMs: &zero,
	})

	runner := New(st)
	var wg sync.WaitGroup
	runner.Start(ctx, &wg)

	// Schedule an immediate once timer while Runner is already sleeping on maxIdleWait.
	runAt := time.Now().Add(80 * time.Millisecond).UnixMilli()
	_, err = st.CreateSchedule(ctx, model.CreateScheduleRequest{
		OwnerMailboxID: "task:bg",
		TargetKind:     model.TargetKindDirect,
		TargetID:       "task:bg",
		RuleKind:       model.RuleKindOnce,
		RunAtMs:        &runAt,
		Body:           "wake up now",
	})
	if err != nil {
		t.Fatalf("create schedule: %v", err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		readResp, err := st.ReadDirectMessages(ctx, model.ReadMessagesRequest{MailboxID: "task:bg"})
		if err != nil {
			t.Fatalf("read messages: %v", err)
		}
		if len(readResp.Messages) == 1 {
			if readResp.Messages[0].Body != "wake up now" {
				t.Fatalf("unexpected body: %q", readResp.Messages[0].Body)
			}
			cancel()
			wg.Wait()
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	cancel()
	wg.Wait()
	t.Fatalf("timed out waiting for background scheduler to fire once schedule")
}
