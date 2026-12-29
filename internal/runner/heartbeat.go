package runner

import (
	"encoding/json"
	"errors"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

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

func (r *Runner) handleHubHeartbeatAck(ack protocol.HubHeartbeatAckFrame) {
	recvNow := time.Now()
	var anchorMono time.Time
	hasAnchor := false
	r.connMu.Lock()
	r.lastHubInboundMono = recvNow
	if ack.HeartbeatSeq > 0 && r.hbSentMono != nil {
		if sent, ok := r.hbSentMono[ack.HeartbeatSeq]; ok {
			anchorMono = sent
			hasAnchor = true
			delete(r.hbSentMono, ack.HeartbeatSeq)
		}
	}
	r.connMu.Unlock()

	for _, expiredID := range ack.ExpiredAttemptIDs {
		r.markAttemptLeaseLostByID(expiredID)
	}
	if r.bgMgr != nil {
		for _, abortTaskID := range ack.AbortBgTaskIDs {
			r.bgMgr.CancelTaskBgJobs(abortTaskID, "hub heartbeat reconcile")
		}
	}
	// Only apply clock sync and positive renewals when the heartbeat sequence matches an active
	// connection send timestamp (or on synthetic seq==0 unit tests), preventing evicted/stale
	// pre-sleep ACKs without a matched send anchor from corrupting clock sync or lease deadlines.
	appliedRenewals := false
	if ack.HeartbeatSeq == 0 || hasAnchor {
		r.recordHubClockSync(ack.ServerTime, ack.LeaseTtlMs, anchorMono, recvNow)
		for aid, expMs := range ack.RenewedUntilByAttempt {
			r.updateAttemptLeaseFromServerWithAnchor(aid, ack.ServerTime, expMs, anchorMono, recvNow)
		}
		appliedRenewals = len(ack.RenewedUntilByAttempt) > 0
	}
	if appliedRenewals || len(ack.ExpiredAttemptIDs) > 0 {
		r.wakeOutboxPump()
	}
}
