package runner

import (
	"context"
	"database/sql"
	"sync"
	"time"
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
