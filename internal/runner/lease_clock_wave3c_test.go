package runner

import (
	"testing"
	"time"
)

func TestWave3C_MarzulloClockSync_RecoversFrom40sUpstreamDelayWithoutPermanentInflation(t *testing.T) {
	r := &Runner{}
	baseMono := time.Unix(1_700_000_000, 0)

	// Scenario 1: First heartbeat experiences a 40s upstream delay before Hub processes it at serverTime=41_000.
	// Sample #1 alone cannot distinguish upstream vs downstream delay, so its individual deadline is conservative (~5s),
	// BUT a subsequent low-RTT (10ms) heartbeat 2s later MUST tighten [hubSyncLowerMs, hubSyncUpperMs] and restore the full ~45s lease!
	hb1Sent := baseMono
	hb1Recv := baseMono.Add(40 * time.Second)
	r.recordHubClockSync(41_000, 45_000, hb1Sent, hb1Recv)

	dl1, ok := r.translateServerExpiryToLocalWithAnchor(41_000, 41_000+45_000, hb1Sent, hb1Recv)
	if !ok {
		t.Fatal("expected valid deadline on sample 1")
	}
	if rem1 := dl1.Sub(hb1Recv); rem1 < 4900*time.Millisecond || rem1 > 5100*time.Millisecond {
		t.Fatalf("expected sample 1 without prior sync to stay conservative (~5s), got %v", rem1)
	}

	// Sample #2 arrives 2s later with 10ms RTT: Hub time is 43_005, leaseExpiresAt is 88_005.
	hb2Sent := hb1Recv.Add(2 * time.Second)
	hb2Recv := hb2Sent.Add(10 * time.Millisecond)
	r.recordHubClockSync(43_005, 45_000, hb2Sent, hb2Recv)

	dl2, ok := r.translateServerExpiryToLocalWithAnchor(43_005, 43_005+45_000, hb2Sent, hb2Recv)
	if !ok {
		t.Fatal("expected valid deadline on sample 2")
	}
	if rem2 := dl2.Sub(hb2Recv); rem2 < 44_900*time.Millisecond || rem2 > 45_000*time.Millisecond {
		t.Fatalf("expected low-RTT sample 2 to eliminate earlier 40s upstream inflation and restore ~45s lease, got %v", rem2)
	}

	// Scenario 2: Once tight sync is established, a later 40s UPSTREAM delay does not collapse the 45s lease,
	// whereas a 40s DOWNSTREAM delay still conservatively bounds remaining time to ~5s!
	hb3Sent := hb2Recv.Add(5 * time.Second)
	hb3Recv := hb3Sent.Add(40 * time.Second) // 45s after hb2Recv -> true Hub time ~88_015
	r.recordHubClockSync(88_010, 45_000, hb3Sent, hb3Recv)
	dl3Upstream, ok := r.translateServerExpiryToLocalWithAnchor(88_010, 88_010+45_000, hb3Sent, hb3Recv)
	if !ok {
		t.Fatal("expected valid deadline on upstream-delayed sample 3")
	}
	if rem3 := dl3Upstream.Sub(hb3Recv); rem3 < 44_800*time.Millisecond {
		t.Fatalf("expected established clock sync to preserve ~45s lease across transient upstream delay, got %v", rem3)
	}

	// Downstream delay of 40s: Hub processed immediately at hb4Sent (Hub ~89_015, expires 134_015), ACK arrived 40s later (Hub ~129_015).
	hb4Sent := hb3Recv.Add(1 * time.Second)
	hb4Recv := hb4Sent.Add(40 * time.Second)
	r.recordHubClockSync(89_015, 45_000, hb4Sent, hb4Recv)
	dl4Downstream, ok := r.translateServerExpiryToLocalWithAnchor(89_015, 89_015+45_000, hb4Sent, hb4Recv)
	if !ok {
		t.Fatal("expected valid deadline on downstream-delayed sample 4")
	}
	if rem4 := dl4Downstream.Sub(hb4Recv); rem4 > 5200*time.Millisecond {
		t.Fatalf("expected 40s downstream delay to bound remaining lease conservatively to ~5s, got %v", rem4)
	}
}
