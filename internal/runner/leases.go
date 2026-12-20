package runner

import (
	"context"
	"time"

	acp "github.com/coder/acp-go-sdk"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

func (r *Runner) updateAttemptLeaseFromServer(attemptID string, serverTimeMs, leaseExpiresAtMs int64) {
	r.updateAttemptLeaseFromServerWithAnchor(attemptID, serverTimeMs, leaseExpiresAtMs, time.Time{}, time.Now())
}

func (r *Runner) updateAttemptLeaseFromServerWithAnchor(attemptID string, serverTimeMs, leaseExpiresAtMs int64, anchorMono, now time.Time) {
	if attemptID == "" || leaseExpiresAtMs <= 0 {
		return
	}
	if now.IsZero() {
		now = time.Now()
	}
	deadline, ok := r.translateServerExpiryToLocalWithAnchor(serverTimeMs, leaseExpiresAtMs, anchorMono, now)
	if !ok {
		return
	}
	r.mu.Lock()
	att := r.attempts[attemptID]
	r.mu.Unlock()
	if att == nil {
		return
	}
	startWatchdog := false
	var actx context.Context
	att.mu.Lock()
	if !att.finalized && !att.leaseLost {
		wasUntracked := !att.leaseTracked || att.leaseDeadline.IsZero()
		att.leaseTracked = true
		if deadline.After(att.leaseDeadline) || att.leaseDeadline.IsZero() {
			att.leaseDeadline = deadline
		}
		if wasUntracked && !att.watchdogStarted && att.attemptCtx != nil {
			att.watchdogStarted = true
			startWatchdog = true
			actx = att.attemptCtx
		}
	}
	att.mu.Unlock()
	if startWatchdog && actx != nil {
		r.spawnAttemptLeaseWatchdogGoroutine(actx, att)
	}
}

func (r *Runner) markAttemptLeaseLostByID(attemptID string) {
	if attemptID == "" {
		return
	}
	r.mu.Lock()
	att := r.attempts[attemptID]
	r.mu.Unlock()
	if att == nil {
		return
	}
	r.markAttemptLeaseLost(att)
}

// isolateAndCloseSessionIfOwnedByAttempt tears down the warm ACP session ONLY if no successor
// attempt has already claimed ownership of `slot` or `sid`.
func (r *Runner) isolateAndCloseSessionIfOwnedByAttempt(attemptID string, slot *sessionSlot, sid acp.SessionId) {
	if sid != "" {
		r.mu.Lock()
		curOwner := r.sessionOwner[sid]
		r.mu.Unlock()
		if curOwner != "" && curOwner != attemptID {
			return
		}
	}
	if slot != nil {
		slot.mu.Lock()
		if (slot.promptOwnerAttemptID != "" && slot.promptOwnerAttemptID != attemptID) ||
			(slot.lastOwnerAttemptID != "" && slot.lastOwnerAttemptID != attemptID) ||
			(sid != "" && slot.providerSessionID != "" && slot.providerSessionID != sid) {
			slot.mu.Unlock()
			return
		}
		slot.mu.Unlock()
	}
	r.isolateAndCloseSession(slot, sid)
}

func (r *Runner) teardownLeaseLostAttempt(att *attemptContext, alreadyLost, promptSent bool, sid acp.SessionId, slot *sessionSlot, pinnedDrv AcpAdapterDriver, adapter protocol.Adapter, cancelFn context.CancelFunc) {
	attemptID := ""
	if att != nil {
		attemptID = att.dispatch.AttemptID
	}
	if !alreadyLost && sid != "" {
		r.mu.Lock()
		curOwner := r.sessionOwner[sid]
		r.mu.Unlock()
		ownedByOther := curOwner != "" && attemptID != "" && curOwner != attemptID
		if !ownedByOther {
			drv := pinnedDrv
			if drv == nil && slot != nil {
				slot.mu.Lock()
				if slot.providerSessionID == "" || slot.providerSessionID == sid {
					drv = slot.driver
				}
				slot.mu.Unlock()
			}
			if drv == nil {
				drv, _ = r.driverForSession(adapter, sid)
			}
			if drv != nil {
				cctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				_ = drv.Cancel(cctx, sid)
				cancel()
			}
			if promptSent && slot != nil {
				r.isolateAndCloseSessionIfOwnedByAttempt(attemptID, slot, sid)
			}
		}
	}
	if cancelFn != nil {
		cancelFn()
	}
}

func (r *Runner) markAttemptLeaseLost(att *attemptContext) {
	if att == nil {
		return
	}
	att.mu.Lock()
	if att.finalized {
		// An attempt that already finalized cleanly before lease loss (e.g. normal succeeded turn
		// whose historical checkpoint/outbox batch later receives OutboxModeLateHistory) MUST NOT
		// retroactively tear down its retained warm session slot, which may now serve Attempt B!
		wasLeaseLost := att.leaseLost
		attemptID := att.dispatch.AttemptID
		sid := att.providerSessionID
		slot := att.slot
		promptSent := att.promptSent
		att.mu.Unlock()
		if wasLeaseLost && promptSent && slot != nil && sid != "" {
			r.isolateAndCloseSessionIfOwnedByAttempt(attemptID, slot, sid)
		}
		return
	}
	alreadyLost := att.leaseLost
	att.leaseLost = true
	promptSent := att.promptSent
	sid := att.providerSessionID
	slot := att.slot
	pinnedDrv := att.driver
	adapter := att.dispatch.Adapter
	cancelFn := att.cancelFn
	if att.swarmIdleTimer != nil {
		att.swarmIdleTimer.Stop()
	}
	for id, h := range att.pendingApprovals {
		close(h.ch)
		delete(att.pendingApprovals, id)
	}
	att.mu.Unlock()

	r.teardownLeaseLostAttempt(att, alreadyLost, promptSent, sid, slot, pinnedDrv, adapter, cancelFn)
}

// isAttemptLeaseExpired is a pure read-only predicate checking whether att has lost or exceeded its lease;
// it NEVER mutates att.leaseLost directly so markAttemptLeaseLost always executes the first-loss teardown.
func (r *Runner) isAttemptLeaseExpired(att *attemptContext) bool {
	if att == nil {
		return false
	}
	att.mu.Lock()
	defer att.mu.Unlock()
	if att.leaseLost {
		return true
	}
	if !att.leaseTracked || att.leaseDeadline.IsZero() {
		return false
	}
	return time.Now().After(att.leaseDeadline)
}

// checkAndMarkLeaseLost atomically checks deadline expiry AND latches att.leaseLost = true under
// a single att.mu critical section before running first-loss teardown, closing any TOCTOU window
// where a concurrent renewal could arrive between checking expiry and claiming lease loss.
func (r *Runner) checkAndMarkLeaseLost(att *attemptContext) bool {
	if att == nil {
		return false
	}
	att.mu.Lock()
	if att.finalized {
		lost := att.leaseLost
		att.mu.Unlock()
		return lost
	}
	if !att.leaseLost {
		if !att.leaseTracked || att.leaseDeadline.IsZero() || !time.Now().After(att.leaseDeadline) {
			att.mu.Unlock()
			return false
		}
	}
	alreadyLost := att.leaseLost
	att.leaseLost = true
	promptSent := att.promptSent
	sid := att.providerSessionID
	slot := att.slot
	pinnedDrv := att.driver
	adapter := att.dispatch.Adapter
	cancelFn := att.cancelFn
	if att.swarmIdleTimer != nil {
		att.swarmIdleTimer.Stop()
	}
	for id, h := range att.pendingApprovals {
		close(h.ch)
		delete(att.pendingApprovals, id)
	}
	att.mu.Unlock()

	r.teardownLeaseLostAttempt(att, alreadyLost, promptSent, sid, slot, pinnedDrv, adapter, cancelFn)
	return true
}

// abortIfLeaseExpiredBeforeStart enforces pre-start lease validation:
// if the lease has already expired before ACP prompt execution begins, Runner refuses to start
// work and emits an explicit confirmed_unstarted expired frame.
func (r *Runner) abortIfLeaseExpiredBeforeStart(att *attemptContext) bool {
	if !r.checkAndMarkLeaseLost(att) {
		return false
	}
	att.mu.Lock()
	if att.finalized {
		att.mu.Unlock()
		return true
	}
	recvAt := att.receivedAtMs
	worktreePath := att.worktreePath
	baseSHA := att.baseSHA
	att.mu.Unlock()

	payload := map[string]any{
		"state":                string(protocol.AttemptExpired),
		"errorCode":            "LEASE_EXPIRED_UNSTARTED",
		"errorDetail":          "租约在开工前已过期，Runner 已确认未启动执行",
		"executionDisposition": string(protocol.ExecutionConfirmedUnstarted),
		"promptNotDelivered":   true,
	}
	if recvAt > 0 {
		payload["runnerReceivedAt"] = recvAt
	}
	if worktreePath != "" {
		payload["worktreePath"] = worktreePath
	}
	if baseSHA != "" {
		payload["baseSha"] = baseSHA
	}
	r.finalizeAttemptDurable(att, protocol.AttemptExpired, payload)
	return true
}

func (r *Runner) startAttemptLeaseWatchdog(ctx context.Context, att *attemptContext) {
	att.mu.Lock()
	att.attemptCtx = ctx
	shouldStart := att.leaseTracked && !att.leaseDeadline.IsZero() && !att.watchdogStarted
	if shouldStart {
		att.watchdogStarted = true
	}
	att.mu.Unlock()
	if shouldStart {
		r.spawnAttemptLeaseWatchdogGoroutine(ctx, att)
	}
}

func (r *Runner) spawnAttemptLeaseWatchdogGoroutine(ctx context.Context, att *attemptContext) {
	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		timer := time.NewTimer(250 * time.Millisecond)
		defer timer.Stop()
		for {
			if r.checkAndMarkLeaseLost(att) {
				return
			}
			att.mu.Lock()
			finalized := att.finalized
			lost := att.leaseLost
			deadline := att.leaseDeadline
			att.mu.Unlock()
			if finalized || lost {
				return
			}
			now := time.Now()
			wait := 250 * time.Millisecond
			if !deadline.IsZero() {
				if rem := deadline.Sub(now); rem > 0 && rem < wait {
					wait = rem + 5*time.Millisecond
				}
			}
			timer.Reset(wait)
			select {
			case <-ctx.Done():
				return
			case <-r.runCtx.Done():
				return
			case <-att.doneCh:
				return
			case <-timer.C:
			}
		}
	}()
}
