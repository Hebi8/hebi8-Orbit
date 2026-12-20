package runner

import (
	"time"
)

// elapsedMonoOrWallMs returns elapsed milliseconds between start and end, accounting for
// OS sleep suspension where Go's monotonic clock pauses while wall-clock jumps (>1s).
func elapsedMonoOrWallMs(start, end time.Time) int64 {
	if start.IsZero() || end.IsZero() {
		return 0
	}
	monoMs := end.Sub(start).Milliseconds()
	if monoMs < 0 {
		monoMs = 0
	}
	if wallMs := end.UnixMilli() - start.UnixMilli(); wallMs-monoMs > 1000 {
		return wallMs
	}
	return monoMs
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

// recordHubClockSync bounds Hub serverTime (ms) against the Runner's local clock
// via Marzullo interval intersection `[hubSyncLowerMs, hubSyncUpperMs]`:
//   - At `recvMono`, true Hub time lies in `[serverTimeMs, serverTimeMs + elapsed(anchorMono, recvMono)]`.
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
		rttMs := elapsedMonoOrWallMs(anchorMono, recvMono)
		newLower := serverTimeMs
		newUpper := serverTimeMs + rttMs
		if r.hasHubClockSync {
			elapsedMs := elapsedMonoOrWallMs(r.hubSyncMono, recvMono)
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

// translateServerExpiryBoundsWithAnchor translates Hub `leaseExpiresAtMs` into both a monotonic
// `time.Time` deadline and a Runner-local wall-clock deadline (`localNow.UnixMilli() + remMs`)
// so OS sleep across lid close is detected even after subsequent clock sync updates.
func (r *Runner) translateServerExpiryBoundsWithAnchor(serverTimeRefMs, leaseExpiresAtMs int64, sampleAnchorMono, localNow time.Time) (time.Time, int64, bool) {
	if leaseExpiresAtMs <= 0 {
		return time.Time{}, 0, false
	}

	r.connMu.Lock()
	hasSync := r.hasHubClockSync
	syncUpperMs := r.hubSyncUpperMs
	syncMono := r.hubSyncMono
	r.connMu.Unlock()

	hasRem := false
	var remMs int64
	if hasSync {
		estHubNowUpperMs := syncUpperMs + elapsedMonoOrWallMs(syncMono, localNow)
		remMs = leaseExpiresAtMs - estHubNowUpperMs
		hasRem = true
	}
	if serverTimeRefMs > 0 {
		sampleDelayMs := int64(0)
		if !sampleAnchorMono.IsZero() {
			sampleDelayMs = elapsedMonoOrWallMs(sampleAnchorMono, localNow)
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
	return localNow.Add(time.Duration(remMs) * time.Millisecond), localNow.UnixMilli() + remMs, true
}
