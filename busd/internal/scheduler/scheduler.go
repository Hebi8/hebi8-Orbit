package scheduler

import (
	"context"
	"sync"
	"time"

	"github.com/Hebi8/hebi8-Orbit/busd/internal/store"
)

const maxIdleWait = 30 * time.Second

// Runner executes due once/interval/cron schedules stored in Store without busy polling.
type Runner struct {
	store      *store.Store
	fenceMu    sync.RWMutex
	fenceCheck func() bool
}

func New(st *store.Store) *Runner {
	return &Runner{store: st}
}

// SetFenceCheck installs a callback that pauses schedule firing while busd is fenced for handover.
func (r *Runner) SetFenceCheck(fn func() bool) {
	r.fenceMu.Lock()
	r.fenceCheck = fn
	r.fenceMu.Unlock()
}

func (r *Runner) isFenced() bool {
	r.fenceMu.RLock()
	fn := r.fenceCheck
	r.fenceMu.RUnlock()
	return fn != nil && fn()
}

// Start launches the background scheduler loop tracked by wg until ctx is cancelled.
func (r *Runner) Start(ctx context.Context, wg *sync.WaitGroup) {
	wg.Add(1)
	go func() {
		defer wg.Done()
		r.Run(ctx)
	}()
}

// Run fires due schedules and sleeps precisely until the earliest upcoming schedule
// or a store schedule-change notification.
func (r *Runner) Run(ctx context.Context) {
	for {
		if ctx.Err() != nil {
			return
		}
		if r.isFenced() {
			timer := time.NewTimer(200 * time.Millisecond)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-r.store.ScheduleNotify():
				timer.Stop()
			case <-timer.C:
			}
			continue
		}
		_, _ = r.store.FireDueSchedules(ctx)

		wait := maxIdleWait
		if nextMs, found, err := r.store.NextDueScheduleAt(ctx); err == nil && found {
			diff := time.Until(time.UnixMilli(nextMs))
			if diff <= 0 {
				diff = 10 * time.Millisecond
			}
			if diff < wait {
				wait = diff
			}
		}

		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-r.store.ScheduleNotify():
			timer.Stop()
		case <-timer.C:
		}
	}
}
