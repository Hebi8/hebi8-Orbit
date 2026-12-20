package runner

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"sync"
	"time"

	acp "github.com/coder/acp-go-sdk"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

const defaultOutboxRetransmitMinInterval = 5 * time.Second

// OldestUnackedTimestamp returns the creation timestamp (ms) of the earliest unacked outbox item
// for attemptID, or 0 when no unacked items remain.
func (o *LocalOutbox) OldestUnackedTimestamp(ctx context.Context, attemptID string) int64 {
	if o == nil || o.db == nil || attemptID == "" {
		return 0
	}
	var ts sql.NullInt64
	err := o.db.QueryRowContext(ctx, `
		SELECT MIN(i.ts)
		FROM outbox_items i
		JOIN attempt_cursors c ON c.attempt_id = i.attempt_id
		WHERE i.attempt_id = ? AND i.outbox_seq > c.acked_seq
	`, attemptID).Scan(&ts)
	if err != nil || !ts.Valid || ts.Int64 <= 0 {
		return 0
	}
	return ts.Int64
}

type outboxBatchFlight struct {
	connEpoch uint64
	startSeq  int64
	endSeq    int64
	sentAt    time.Time
}

type outboxInFlightTracker struct {
	mu      sync.Mutex
	flights map[string]outboxBatchFlight
}

func newOutboxInFlightTracker() *outboxInFlightTracker {
	return &outboxInFlightTracker{
		flights: map[string]outboxBatchFlight{},
	}
}

// shouldSend throttles duplicate retransmission of an already-in-flight unacknowledged prefix
// (`prev.startSeq == startSeq`) on the same WS connection until ACK progress advances `startSeq`,
// the connection epoch changes, or `minInterval` elapses.
func (t *outboxInFlightTracker) shouldSend(connEpoch uint64, attemptID string, startSeq, _ int64, now time.Time, minInterval time.Duration) bool {
	if t == nil {
		return true
	}
	if minInterval <= 0 {
		minInterval = defaultOutboxRetransmitMinInterval
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if prev, ok := t.flights[attemptID]; ok {
		if prev.connEpoch == connEpoch && prev.startSeq == startSeq && now.Sub(prev.sentAt) < minInterval {
			return false
		}
	}
	return true
}

func (t *outboxInFlightTracker) markSent(connEpoch uint64, attemptID string, startSeq, endSeq int64, now time.Time) {
	if t == nil {
		return
	}
	t.mu.Lock()
	t.flights[attemptID] = outboxBatchFlight{
		connEpoch: connEpoch,
		startSeq:  startSeq,
		endSeq:    endSeq,
		sentAt:    now,
	}
	t.mu.Unlock()
}

func (t *outboxInFlightTracker) clearOnAck(attemptID string, ackedSeq int64) {
	if t == nil {
		return
	}
	t.mu.Lock()
	if prev, ok := t.flights[attemptID]; ok {
		if ackedSeq >= prev.startSeq {
			delete(t.flights, attemptID)
		}
	}
	t.mu.Unlock()
}

func (t *outboxInFlightTracker) dropAttempt(attemptID string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	delete(t.flights, attemptID)
	t.mu.Unlock()
}

func (r *Runner) outboxRetransmitInterval() time.Duration {
	if r.cfg.OutboxRetransmitMinInterval > 0 {
		return r.cfg.OutboxRetransmitMinInterval
	}
	return defaultOutboxRetransmitMinInterval
}

// sendHighPrioWSJSON enqueues control/survival frames (heartbeats and RPC replies) onto the
// dedicated high-priority WS channel drained ahead of bulk Outbox data frames.
func (r *Runner) sendHighPrioWSJSON(v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	r.connMu.Lock()
	hpCh := r.wsHighPrioCh
	sendCh := r.wsSendCh
	doneCh := r.wsDone
	r.connMu.Unlock()
	targetCh := hpCh
	if targetCh == nil {
		targetCh = sendCh
	}
	if targetCh == nil || doneCh == nil {
		return errors.New("runner ws not connected")
	}
	select {
	case <-doneCh:
		return errors.New("runner ws closed")
	case targetCh <- data:
		return nil
	case <-time.After(3 * time.Second):
		return errors.New("runner ws high-priority send timeout")
	}
}

func (r *Runner) nextHeartbeatSeqAndRecordSent(sentAt time.Time) int64 {
	r.connMu.Lock()
	defer r.connMu.Unlock()
	r.hbSeq++
	seq := r.hbSeq
	if r.hbSentMono == nil {
		r.hbSentMono = map[int64]time.Time{}
	}
	r.hbSentMono[seq] = sentAt
	r.lastHbSentMono = sentAt
	if len(r.hbSentMono) > 32 {
		cutoff := seq - 32
		for k := range r.hbSentMono {
			if k <= cutoff {
				delete(r.hbSentMono, k)
			}
		}
	}
	return seq
}

// recordHubClockSync bounds Hub serverTime (ms) against the Runner's local monotonic time.Time
// via Marzullo interval intersection `[hubSyncLowerMs, hubSyncUpperMs]`:
//   - At `recvMono`, true Hub time lies in `[serverTimeMs, serverTimeMs + (recvMono - anchorMono)]`.
//   - Intersecting successive intervals (with 1000 ppm oscillator drift tolerance) keeps the upper bound
//     strictly conservative (>= true Hub clock) while allowing subsequent low-RTT heartbeats to tighten
//     away any earlier transient upstream delay spike instead of permanently inflating Hub time.
func (r *Runner) recordHubClockSync(serverTimeMs, leaseTTLMs int64, anchorMono, recvMono time.Time) {
	r.connMu.Lock()
	defer r.connMu.Unlock()
	if recvMono.IsZero() {
		recvMono = time.Now()
	}
	if anchorMono.IsZero() || anchorMono.After(recvMono) {
		anchorMono = recvMono
	}
	if serverTimeMs > 0 {
		rttMs := recvMono.Sub(anchorMono).Milliseconds()
		if rttMs < 0 {
			rttMs = 0
		}
		newLower := serverTimeMs
		newUpper := serverTimeMs + rttMs
		if r.hasHubClockSync {
			elapsedMs := recvMono.Sub(r.hubSyncMono).Milliseconds()
			if elapsedMs < 0 {
				elapsedMs = 0
			}
			driftSlackMs := elapsedMs / 1000
			if driftSlackMs < 5 {
				driftSlackMs = 5
			}
			projLower := r.hubSyncLowerMs + elapsedMs - driftSlackMs
			projUpper := r.hubSyncUpperMs + elapsedMs + driftSlackMs
			intLower := projLower
			if newLower > intLower {
				intLower = newLower
			}
			intUpper := projUpper
			if newUpper < intUpper {
				intUpper = newUpper
			}
			if intLower <= intUpper {
				r.hubSyncLowerMs = intLower
				r.hubSyncUpperMs = intUpper
			} else {
				// Disjoint interval indicates a genuine Hub wall-clock step -> re-anchor to the fresh sample.
				r.hubSyncLowerMs = newLower
				r.hubSyncUpperMs = newUpper
			}
		} else {
			r.hubSyncLowerMs = newLower
			r.hubSyncUpperMs = newUpper
		}
		r.hubSyncServerMs = r.hubSyncUpperMs
		r.hubSyncMono = recvMono
		r.hasHubClockSync = true
	}
	if leaseTTLMs > 0 {
		r.leaseTTL = time.Duration(leaseTTLMs) * time.Millisecond
	}
}

// translateServerExpiryToLocal translates an explicit Hub `leaseExpiresAtMs` into a conservative
// local monotonic deadline. Uses the intersected clock upper bound (`hubSyncUpperMs`) for persistent
// estimation while bounding an individual ACK with `anchorMono` against its own per-sample upper bound.
func (r *Runner) translateServerExpiryToLocal(serverTimeRefMs, leaseExpiresAtMs int64, localNow time.Time) (time.Time, bool) {
	return r.translateServerExpiryToLocalWithAnchor(serverTimeRefMs, leaseExpiresAtMs, time.Time{}, localNow)
}

func (r *Runner) translateServerExpiryToLocalWithAnchor(serverTimeRefMs, leaseExpiresAtMs int64, sampleAnchorMono, localNow time.Time) (time.Time, bool) {
	if leaseExpiresAtMs <= 0 {
		return time.Time{}, false
	}

	r.connMu.Lock()
	hasSync := r.hasHubClockSync
	syncUpperMs := r.hubSyncUpperMs
	syncMono := r.hubSyncMono
	r.connMu.Unlock()

	hasRem := false
	var remMs int64
	if hasSync {
		estHubNowUpperMs := syncUpperMs + localNow.Sub(syncMono).Milliseconds()
		remMs = leaseExpiresAtMs - estHubNowUpperMs
		hasRem = true
	}
	if serverTimeRefMs > 0 {
		sampleDelayMs := int64(0)
		if !sampleAnchorMono.IsZero() && localNow.After(sampleAnchorMono) {
			sampleDelayMs = localNow.Sub(sampleAnchorMono).Milliseconds()
		}
		bySample := (leaseExpiresAtMs - serverTimeRefMs) - sampleDelayMs
		if !hasSync {
			remMs = bySample
			hasRem = true
		} else if sampleAnchorMono.IsZero() && (leaseExpiresAtMs-serverTimeRefMs) < remMs {
			remMs = leaseExpiresAtMs - serverTimeRefMs
		}
	}
	if !hasRem {
		remMs = leaseExpiresAtMs - localNow.UnixMilli()
	}
	return localNow.Add(time.Duration(remMs) * time.Millisecond), true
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

func (r *Runner) handleHubHeartbeatAck(ack protocol.HubHeartbeatAckFrame) {
	recvNow := time.Now()
	var anchorMono time.Time
	r.connMu.Lock()
	if ack.HeartbeatSeq > 0 && r.hbSentMono != nil {
		if sent, ok := r.hbSentMono[ack.HeartbeatSeq]; ok {
			anchorMono = sent
			delete(r.hbSentMono, ack.HeartbeatSeq)
		}
	}
	if anchorMono.IsZero() && !r.lastHbSentMono.IsZero() {
		anchorMono = r.lastHbSentMono
	}
	r.connMu.Unlock()

	r.recordHubClockSync(ack.ServerTime, ack.LeaseTtlMs, anchorMono, recvNow)
	for aid, expMs := range ack.RenewedUntilByAttempt {
		r.updateAttemptLeaseFromServerWithAnchor(aid, ack.ServerTime, expMs, anchorMono, recvNow)
	}
	for _, expiredID := range ack.ExpiredAttemptIDs {
		r.markAttemptLeaseLostByID(expiredID)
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

// abortIfLeaseExpiredBeforeStart enforces Wave 3C-1 pre-start lease validation:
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
