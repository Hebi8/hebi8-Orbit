package runner

import (
	"time"
)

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
