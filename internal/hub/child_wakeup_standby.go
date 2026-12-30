package hub

import (
	"context"

	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

// withChildReceiptLock executes fn while holding childReceiptLocks[parentTaskID] (level 3)
// and wakes any bus_read(wait_ms>0) standby waiter strictly AFTER childReceiptLocks is released.
// This prevents AB-BA deadlocks with global lock order:
// taskMailboxLocks (1) -> taskSyncLocks (2) -> childReceiptLocks (3).
func (s *Server) withChildReceiptLock(parentTaskID string, fn func() (childNotifOutcome, string)) childNotifOutcome {
	var (
		outcome   childNotifOutcome
		wakeMsgID string
	)
	func() {
		if s.childReceiptLocks != nil {
			unlock := s.childReceiptLocks.Lock(parentTaskID)
			defer unlock()
		}
		outcome, wakeMsgID = fn()
	}()
	if wakeMsgID != "" && s.bus != nil {
		s.bus.WakeTaskStandbyAfterSay(parentTaskID, wakeMsgID)
	}
	return outcome
}

// suppressChildReceiptAfterStop preserves receipts for inspection when busd was unavailable during Stop.
// A batch may wake if at least one member settled after the parent resumed.
func (s *Server) suppressChildReceiptAfterStop(ctx context.Context, parentID string, batch ...store.PendingChildParentNotification) (bool, error) {
	receipts, err := s.store.GetTaskMailboxState(ctx, parentID)
	if err != nil || receipts.Stopped || receipts.ResumedAt == 0 {
		return receipts.Stopped, err
	}
	for _, n := range batch {
		if n.CreatedAt >= receipts.ResumedAt {
			return false, nil
		}
	}
	return true, nil
}
