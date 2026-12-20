package runner

import (
	"context"
	"time"

	acp "github.com/coder/acp-go-sdk"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

type hubClockSyncSnapshot struct {
	leaseV2     bool
	hasSync     bool
	syncUpperMs int64
	syncMono    time.Time
}

func (r *Runner) snapshotHubClockSync() hubClockSyncSnapshot {
	r.connMu.Lock()
	defer r.connMu.Unlock()
	return hubClockSyncSnapshot{
		leaseV2:     r.leaseV2Active,
		hasSync:     r.hasHubClockSync,
		syncUpperMs: r.hubSyncUpperMs,
		syncMono:    r.hubSyncMono,
	}
}

func isAttemptLeaseDeadlinePassed(deadline time.Time, wallDeadlineMs, expServerMs int64, snap hubClockSyncSnapshot, now time.Time) bool {
	if !deadline.IsZero() && now.After(deadline) {
		return true
	}
	if wallDeadlineMs > 0 && now.UnixMilli() > wallDeadlineMs {
		return true
	}
	if snap.hasSync && expServerMs > 0 && !snap.syncMono.IsZero() {
		if snap.syncUpperMs+elapsedMonoOrWallMs(snap.syncMono, now) >= expServerMs {
			return true
		}
	}
	return false
}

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
	deadline, wallDeadlineMs, ok := r.translateServerExpiryBoundsWithAnchor(serverTimeMs, leaseExpiresAtMs, anchorMono, now)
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
	if !att.leaseLost && !att.outboxFenceReleased {
		wasUntracked := !att.leaseTracked || att.leaseDeadline.IsZero()
		stillLiveAtNow := deadline.After(now) && wallDeadlineMs > now.UnixMilli()
		if stillLiveAtNow {
			att.leaseTracked = true
			if leaseExpiresAtMs > att.leaseExpiresAtServerMs {
				att.leaseExpiresAtServerMs = leaseExpiresAtMs
			}
			if deadline.After(att.leaseDeadline) || att.leaseDeadline.IsZero() {
				att.leaseDeadline = deadline
			}
			if wallDeadlineMs > att.leaseWallDeadlineMs || att.leaseWallDeadlineMs == 0 {
				att.leaseWallDeadlineMs = wallDeadlineMs
			}
		} else if wasUntracked {
			att.leaseTracked = true
			att.leaseExpiresAtServerMs = leaseExpiresAtMs
			att.leaseDeadline = deadline
			att.leaseWallDeadlineMs = wallDeadlineMs
		}
		if !att.finalized && wasUntracked && att.leaseTracked && !att.promptSent && !att.watchdogStarted && att.attemptCtx != nil {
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

// shouldHoldOutboxForLeaseRenewal prevents outboxPumpLoop and the WS writer from sending frames
// across an expired local lease before heartbeat or hello reconciliation obtains Hub's lease decision.
func (r *Runner) shouldHoldOutboxForLeaseRenewal(attemptID string, now time.Time) bool {
	if attemptID == "" {
		return false
	}
	snap := r.snapshotHubClockSync()
	if !snap.leaseV2 {
		return false
	}
	r.mu.Lock()
	att := r.attempts[attemptID]
	r.mu.Unlock()
	if att == nil {
		return false
	}
	att.mu.Lock()
	released := att.leaseLost || att.outboxFenceReleased
	tracked := att.leaseTracked
	deadline := att.leaseDeadline
	wallDeadlineMs := att.leaseWallDeadlineMs
	expServerMs := att.leaseExpiresAtServerMs
	att.mu.Unlock()
	if released || !tracked || deadline.IsZero() {
		return false
	}
	return isAttemptLeaseDeadlinePassed(deadline, wallDeadlineMs, expServerMs, snap, now)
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
		// An attempt that already finalized cleanly before lease loss (att.leaseLost == false)
		// only releases its post-deadline Outbox hold so remaining frames drain as late_history;
		// repeated fences (heartbeat ExpiredAttemptIDs followed by OutboxModeLateHistory ACK)
		// MUST NEVER flip att.leaseLost or tear down the retained warm ACP session slot!
		wasExecutionLeaseLost := att.leaseLost
		att.outboxFenceReleased = true
		attemptID := att.dispatch.AttemptID
		sid := att.providerSessionID
		slot := att.slot
		promptSent := att.promptSent
		att.mu.Unlock()
		if wasExecutionLeaseLost && promptSent && slot != nil && sid != "" {
			r.isolateAndCloseSessionIfOwnedByAttempt(attemptID, slot, sid)
		}
		return
	}
	alreadyLost := att.leaseLost
	att.leaseLost = true
	att.outboxFenceReleased = true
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

// The local deadline only governs admission to the first ACP prompt. After that
// point the Hub must explicitly fence the attempt. Hold att.mu across both the
// sleep-aware deadline check and promptSent transition so the watchdog cannot race startup.
func (att *attemptContext) checkAndMarkLeaseLostWithSyncLocked(snap hubClockSyncSnapshot, now time.Time) bool {
	if !att.promptSent && !att.finalized && !att.leaseLost && att.leaseTracked &&
		isAttemptLeaseDeadlinePassed(att.leaseDeadline, att.leaseWallDeadlineMs, att.leaseExpiresAtServerMs, snap, now) {
		att.leaseLost = true
		att.outboxFenceReleased = true
		if att.cancelFn != nil {
			att.cancelFn() // Interrupt resource acquisition or session preparation.
		}
	}
	return att.leaseLost
}

func (r *Runner) checkAndMarkLeaseLost(att *attemptContext) bool {
	snap := r.snapshotHubClockSync()
	now := time.Now()
	att.mu.Lock()
	defer att.mu.Unlock()
	return att.checkAndMarkLeaseLostWithSyncLocked(snap, now)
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
	shouldStart := !att.promptSent && att.leaseTracked && !att.leaseDeadline.IsZero() && !att.watchdogStarted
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
			snap := r.snapshotHubClockSync()
			now := time.Now()
			att.mu.Lock()
			stop := att.finalized || att.promptSent || att.checkAndMarkLeaseLostWithSyncLocked(snap, now)
			deadline := att.leaseDeadline
			att.mu.Unlock()
			if stop {
				return
			}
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
