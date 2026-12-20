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
