package runner

import (
	"context"
	"testing"
	"time"

	acp "github.com/coder/acp-go-sdk"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

func TestRunningApprovalSurvivesLocalExpiryUntilHubFence(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	handle := &pendingApprovalHandle{ch: make(chan protocol.ApprovalDecisionPayload)}
	att := &attemptContext{
		dispatch:   protocol.AttemptDispatchFrame{AttemptID: "att_live"},
		promptSent: true, leaseTracked: true, leaseDeadline: time.Now().Add(-time.Second),
		cancelFn: cancel, pendingApprovals: map[string]*pendingApprovalHandle{"apr_live": handle},
	}
	r := &Runner{attempts: map[string]*attemptContext{att.dispatch.AttemptID: att}}
	if r.checkAndMarkLeaseLost(att) || ctx.Err() != nil || att.pendingApprovals["apr_live"] != handle {
		t.Fatal("local expiry interrupted the prompt or removed its pending approval")
	}
	select {
	case <-handle.ch:
		t.Fatal("local expiry released a pending approval")
	default:
	}

	r.handleHubHeartbeatAck(protocol.HubHeartbeatAckFrame{ExpiredAttemptIDs: []string{att.dispatch.AttemptID}})
	if !att.leaseLost || ctx.Err() != context.Canceled || len(att.pendingApprovals) != 0 {
		t.Fatal("Hub fence did not cancel the attempt and remove its pending approval")
	}
	select {
	case _, ok := <-handle.ch:
		if ok {
			t.Fatal("Hub fence granted a pending approval")
		}
	default:
		t.Fatal("Hub fence left the approval waiting")
	}
}

func TestBufferedHeartbeatAckAcrossSleepPreservesExpiry(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	now := time.Now()
	unstarted := &attemptContext{
		dispatch:               protocol.AttemptDispatchFrame{AttemptID: "att_sleep_unstarted"},
		promptSent:             false,
		leaseTracked:           true,
		leaseDeadline:          now.Add(40 * time.Second),
		leaseWallDeadlineMs:    now.Add(-75 * time.Second).UnixMilli(),
		leaseExpiresAtServerMs: 55_000,
		cancelFn:               cancel,
	}
	started := &attemptContext{
		dispatch:               protocol.AttemptDispatchFrame{AttemptID: "att_sleep_started"},
		promptSent:             true,
		leaseTracked:           true,
		leaseDeadline:          now.Add(40 * time.Second),
		leaseWallDeadlineMs:    now.Add(-75 * time.Second).UnixMilli(),
		leaseExpiresAtServerMs: 55_000,
	}
	r := &Runner{
		leaseV2Active:   true,
		hasHubClockSync: true,
		hubSyncLowerMs:  10_000,
		hubSyncUpperMs:  10_005,
		hubSyncMono:     now.Add(-50 * time.Millisecond),
		attempts: map[string]*attemptContext{
			"att_sleep_unstarted": unstarted,
			"att_sleep_started":   started,
		},
	}

	r.recordHubClockSync(130_010, 45_000, now.Add(-5*time.Millisecond), now)
	r.updateAttemptLeaseFromServerWithAnchor("att_sleep_unstarted", 10_010, 55_010, now.Add(-5*time.Millisecond), now)
	r.updateAttemptLeaseFromServerWithAnchor("att_sleep_started", 10_010, 55_010, now.Add(-5*time.Millisecond), now)

	if !r.shouldHoldOutboxForLeaseRenewal("att_sleep_started", time.Now()) {
		t.Fatal("expected started attempt Outbox to remain held after wake despite post-wake clock sync update")
	}
	if !r.checkAndMarkLeaseLost(unstarted) || !unstarted.leaseLost || ctx.Err() != context.Canceled {
		t.Fatalf("expected unstarted attempt to detect post-sleep expiry even with unelapsed monotonic deadline, lost=%v err=%v", unstarted.leaseLost, ctx.Err())
	}
}

func TestRepeatedFinalizedFencesKeepWarmSessionSlot(t *testing.T) {
	t.Parallel()
	now := time.Now()
	slot := &sessionSlot{
		wbSessionID:        "wbs_warm",
		providerSessionID:  acp.SessionId("prov_warm"),
		runtimeState:       protocol.SessionLive,
		lastOwnerAttemptID: "att_clean_done",
	}
	cleanFinalized := &attemptContext{
		dispatch:            protocol.AttemptDispatchFrame{AttemptID: "att_clean_done"},
		promptSent:          true,
		finalized:           true,
		leaseTracked:        true,
		leaseDeadline:       now.Add(-time.Second),
		leaseWallDeadlineMs: now.Add(-1000).UnixMilli(),
		slot:                slot,
		providerSessionID:   acp.SessionId("prov_warm"),
	}
	r := &Runner{
		leaseV2Active: true,
		sessions:      map[string]*sessionSlot{"wbs_warm": slot},
		slotMeta:      map[string]liveSlotMeta{"wbs_warm": {live: true}},
		sessionOwner:  map[acp.SessionId]string{},
		attempts:      map[string]*attemptContext{"att_clean_done": cleanFinalized},
	}

	if !r.shouldHoldOutboxForLeaseRenewal("att_clean_done", time.Now()) {
		t.Fatal("expected finalized attempt past local deadline to hold Outbox until Hub fence")
	}
	r.markAttemptLeaseLostByID("att_clean_done")
	if r.shouldHoldOutboxForLeaseRenewal("att_clean_done", time.Now()) {
		t.Fatal("expected 1st Hub fence to release held Outbox on finalized attempt")
	}
	r.markAttemptLeaseLostByID("att_clean_done")
	if slot.locked || slot.runtimeState != protocol.SessionLive || cleanFinalized.leaseLost {
		t.Fatalf("repeated post-finalization fences tore down retained warm session slot: locked=%v state=%q att.leaseLost=%v",
			slot.locked, slot.runtimeState, cleanFinalized.leaseLost)
	}
}

func TestLeaseClockRecoversAfterSlowHeartbeat(t *testing.T) {
	t.Parallel()
	r := &Runner{}
	baseMono := time.Unix(1_700_000_000, 0)

	hb1Sent := baseMono
	hb1Recv := baseMono.Add(40 * time.Second)
	r.recordHubClockSync(41_000, 45_000, hb1Sent, hb1Recv)

	dl1, _, ok := r.translateServerExpiryBoundsWithAnchor(41_000, 41_000+45_000, hb1Sent, hb1Recv)
	if !ok {
		t.Fatal("expected valid deadline on sample 1")
	}
	if rem1 := dl1.Sub(hb1Recv); rem1 < 4900*time.Millisecond || rem1 > 5100*time.Millisecond {
		t.Fatalf("expected sample 1 without prior sync to stay conservative (~5s), got %v", rem1)
	}

	hb2Sent := hb1Recv.Add(2 * time.Second)
	hb2Recv := hb2Sent.Add(10 * time.Millisecond)
	r.recordHubClockSync(43_005, 45_000, hb2Sent, hb2Recv)

	dl2, _, ok := r.translateServerExpiryBoundsWithAnchor(43_005, 43_005+45_000, hb2Sent, hb2Recv)
	if !ok {
		t.Fatal("expected valid deadline on sample 2")
	}
	if rem2 := dl2.Sub(hb2Recv); rem2 < 44_900*time.Millisecond || rem2 > 45_000*time.Millisecond {
		t.Fatalf("expected low-RTT sample 2 to eliminate earlier 40s upstream inflation and restore ~45s lease, got %v", rem2)
	}

	hb3Sent := hb2Recv.Add(5 * time.Second)
	hb3Recv := hb3Sent.Add(40 * time.Second)
	r.recordHubClockSync(88_010, 45_000, hb3Sent, hb3Recv)
	dl3Upstream, _, ok := r.translateServerExpiryBoundsWithAnchor(88_010, 88_010+45_000, hb3Sent, hb3Recv)
	if !ok {
		t.Fatal("expected valid deadline on upstream-delayed sample 3")
	}
	if rem3 := dl3Upstream.Sub(hb3Recv); rem3 < 44_800*time.Millisecond {
		t.Fatalf("expected established clock sync to preserve ~45s lease across transient upstream delay, got %v", rem3)
	}

	hb4Sent := hb3Recv.Add(1 * time.Second)
	hb4Recv := hb4Sent.Add(40 * time.Second)
	r.recordHubClockSync(89_015, 45_000, hb4Sent, hb4Recv)
	dl4Downstream, _, ok := r.translateServerExpiryBoundsWithAnchor(89_015, 89_015+45_000, hb4Sent, hb4Recv)
	if !ok {
		t.Fatal("expected valid deadline on downstream-delayed sample 4")
	}
	if rem4 := dl4Downstream.Sub(hb4Recv); rem4 > 5200*time.Millisecond {
		t.Fatalf("expected 40s downstream delay to bound remaining lease conservatively to ~5s, got %v", rem4)
	}
}
