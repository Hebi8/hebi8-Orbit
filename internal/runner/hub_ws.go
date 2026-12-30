package runner

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/Hebi8/hebi8-Orbit/internal/discovery"
	"github.com/Hebi8/hebi8-Orbit/internal/gitops"
	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/oklog/ulid/v2"
	"net/http"
	"os"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"
)

func (r *Runner) flushCoalescedChunk(attemptID, leaseToken string, kind protocol.EventKind, text string, meta ChunkMeta) {
	payload := map[string]any{"text": text, "unsolicited": meta.Unsolicited}
	if meta.MessageID != "" {
		payload["messageId"] = meta.MessageID
	}
	if meta.Phase != "" {
		payload["phase"] = string(meta.Phase)
	}
	_, _ = r.enqueueOutbox(context.Background(), attemptID, leaseToken, protocol.OutboxFrameEvents, map[string]any{
		"kind":       string(kind),
		"visibility": string(protocol.VisibilityRawACP),
		"actorKind":  string(protocol.ActorAgent),
		"actorId":    "acp",
		"payload":    payload,
	})
}

func (r *Runner) enqueueOutbox(
	ctx context.Context,
	attemptID, leaseToken string,
	frameType protocol.OutboxFrameType,
	payload map[string]any,
) (protocol.OutboxItem, error) {
	if ctx == nil || ctx.Err() != nil {
		ctx = context.Background()
	}
	evID := "evt_" + ulid.Make().String()
	item, err := r.outbox.Enqueue(ctx, attemptID, leaseToken, evID, frameType, payload)
	if err != nil {
		return item, err
	}
	r.wakeOutboxPump()
	return item, nil
}

func (r *Runner) wakeOutboxPump() {
	select {
	case r.outboxWakeCh <- struct{}{}:
	default:
	}
}

func (r *Runner) wakeHeartbeat() {
	select {
	case r.heartbeatWakeCh <- struct{}{}:
	default:
	}
}

func (r *Runner) wakeDeliveryRetry() {
	select {
	case r.deliveryRetryWakeCh <- struct{}{}:
	default:
	}
}

func (r *Runner) wsReconnectLoop() {
	defer r.wg.Done()
	delay := r.cfg.ReconnectInitialDelay
	for {
		if r.runCtx.Err() != nil {
			return
		}
		r.followPending(r.runCtx)
		err := r.connectAndServeWS(r.runCtx)
		if r.runCtx.Err() != nil {
			return
		}
		if err == nil {
			delay = r.cfg.ReconnectInitialDelay
		}
		select {
		case <-r.runCtx.Done():
			return
		case <-time.After(delay):
		}
		delay *= 2
		if delay > r.cfg.ReconnectMaxDelay {
			delay = r.cfg.ReconnectMaxDelay
		}
	}
}

func (r *Runner) connectAndServeWS(ctx context.Context) error {
	hdr := http.Header{}
	hdr.Set("X-Orbit-Machine-Id", r.cfg.MachineID)
	if strings.TrimSpace(r.cfg.BearerToken) != "" {
		hdr.Set("Authorization", "Bearer "+strings.TrimSpace(r.cfg.BearerToken))
	}

	dialCtx, cancelDial := context.WithTimeout(ctx, 10*time.Second)
	conn, _, err := websocket.Dial(dialCtx, r.currentHubWSURL(), &websocket.DialOptions{HTTPHeader: hdr})
	cancelDial()
	if err != nil {
		return err
	}
	conn.SetReadLimit(16 << 20)
	defer conn.CloseNow()

	// Build and send runner.hello
	hello := r.buildRunnerHello(ctx)
	helloBytes, err := json.Marshal(hello)
	if err != nil {
		return err
	}
	helloSentNow := time.Now()
	wctx, wcancel := context.WithTimeout(ctx, 10*time.Second)
	err = conn.Write(wctx, websocket.MessageText, helloBytes)
	wcancel()
	if err != nil {
		return err
	}

	// Read hub.welcome
	rctx, rcancel := context.WithTimeout(ctx, 10*time.Second)
	_, rawWelcome, err := conn.Read(rctx)
	rcancel()
	if err != nil {
		return err
	}
	var welcome protocol.HubWelcomeFrame
	if err := json.Unmarshal(rawWelcome, &welcome); err != nil {
		return err
	}
	if welcome.Type == protocol.RunnerMsgRPC {
		// A fenced source can request only an idempotent confirmation. Never
		// reconcile or discard a prepared generation on this short-lived link.
		var req protocol.RunnerRPCFrame
		if json.Unmarshal(rawWelcome, &req) != nil || req.Op != protocol.RPCHandoverActivate || req.Args["phase"] != "confirm" {
			return errors.New("unexpected RPC before hub.welcome")
		}
		_, err := r.primaryRPC(ctx, req)
		reply := protocol.RunnerRPCResultFrame{Type: protocol.RunnerMsgRPCResult, RequestID: req.RequestID, OK: err == nil}
		if err != nil {
			reply.Error = err.Error()
		}
		return wsjson.Write(ctx, conn, reply)
	}
	if welcome.Type != protocol.RunnerMsgHubWelcome {
		return fmt.Errorf("expected hub.welcome, got %s", welcome.Type)
	}

	// A non-retired source admits new runner handshakes only after rollback.
	if err := r.reconcilePrepared(ctx); err != nil {
		return err
	}
	// Register active WS connection + dual priority send queues (heartbeats/RPCs ahead of bulk Outbox)
	highPrioCh := make(chan []byte, 64)
	sendCh := make(chan []byte, 256)
	doneCh := make(chan struct{})
	welcomeRecvNow := time.Now()
	r.connMu.Lock()
	r.wsConn = conn
	r.wsConnEpoch++
	r.wsHighPrioCh = highPrioCh
	r.wsSendCh = sendCh
	r.wsDone = doneCh
	r.lastReportedProbes = append([]protocol.AgentProbe(nil), hello.AgentProbes...)
	if welcome.HeartbeatIntervalMs > 0 {
		r.hbPeriod = time.Duration(welcome.HeartbeatIntervalMs) * time.Millisecond
	}
	r.leaseV2Active = slices.Contains(welcome.Capabilities, protocol.RunnerCapLeaseV2)
	r.hbSentMono = map[int64]time.Time{}
	r.lastHbSentMono = time.Time{}
	r.lastHubInboundMono = welcomeRecvNow
	hbPeriod := r.hbPeriod
	r.connMu.Unlock()
	r.recordHubClockSync(welcome.ServerTime, welcome.LeaseTtlMs, helloSentNow, welcomeRecvNow)

	defer func() {
		r.connMu.Lock()
		if r.wsConn == conn {
			r.wsConn = nil
			r.wsHighPrioCh = nil
			r.wsSendCh = nil
			r.wsDone = nil
			r.leaseV2Active = false
			r.lastReportedProbes = nil
		}
		r.connMu.Unlock()
		close(doneCh)
	}()

	// Apply hub.welcome reconciliation
	for aid, ackedSeq := range welcome.Reconcile.AckedOutboxByAttempt {
		_ = r.outbox.AckUpTo(ctx, aid, ackedSeq)
		r.outboxTracker.clearOnAck(aid, ackedSeq)
		r.pruneFinalizedAttemptIfDrained(ctx, aid)
	}
	for aid, expMs := range welcome.Reconcile.LeaseExpiresByAttempt {
		r.updateAttemptLeaseFromServerWithAnchor(aid, welcome.ServerTime, expMs, helloSentNow, welcomeRecvNow)
	}
	for _, abortID := range welcome.Reconcile.AbortAttemptIDs {
		r.HandleCancel(protocol.AttemptCancelFrame{AttemptID: abortID})
	}
	for _, redeliver := range welcome.Reconcile.RedeliverApprovals {
		r.HandleApprovalDecision(redeliver)
	}

	connCtx, cancelConn := context.WithCancel(ctx)
	defer cancelConn()

	var ioWG sync.WaitGroup
	// Serialized config-apply & periodic re-probe worker bound to this connection's lifecycle
	var configCh chan protocol.RunnerConfigFrame
	if r.agentMgr != nil {
		configCh = make(chan protocol.RunnerConfigFrame, 16)
		if welcome.Config != nil {
			r.agentMgr.ApplyHubConfig(*welcome.Config)
			configCh <- protocol.RunnerConfigFrame{
				Type:      protocol.RunnerMsgConfig,
				ConfigRev: welcome.Config.ConfigRev,
				Agents:    welcome.Config.Agents,
			}
		}
		ioWG.Add(1)
		go func() {
			defer ioWG.Done()
			ticker := time.NewTicker(10 * time.Minute)
			defer ticker.Stop()
			for {
				select {
				case <-connCtx.Done():
					return
				case cfg := <-configCh:
					// Drain any coalesced newer config frames queued behind cfg so we apply monotonically
					latest := cfg
					for {
						select {
						case next := <-configCh:
							if next.ConfigRev >= latest.ConfigRev {
								latest = next
							}
						default:
							goto applyLatest
						}
					}
				applyLatest:
					if applied, _ := r.agentMgr.ApplyHubConfig(protocol.RunnerConfigPayload{
						ConfigRev: latest.ConfigRev,
						Agents:    latest.Agents,
					}); !applied {
						continue
					}
					if probes, rev, fresh := r.agentMgr.ProbeAllWithRev(connCtx); fresh {
						r.syncDriversFromAgentManager(probes)
						_ = r.sendAgentsReport(probes, rev)
					}
				case <-ticker.C:
					if probes, rev, fresh := r.agentMgr.ProbeAllWithRev(connCtx); fresh {
						r.syncDriversFromAgentManager(probes)
						if !probesSemanticallyEqual(r.getLastReportedProbes(), probes) {
							_ = r.sendAgentsReport(probes, rev)
						}
					}
				}
			}
		}()
	}
	if r.quotaCollector != nil {
		if curQuotas := r.quotaCollector.Snapshot(); len(curQuotas) > 0 && !reflect.DeepEqual(curQuotas, hello.AgentQuotas) {
			r.sendQuotasReport(curQuotas)
		}
		if r.runCtx != nil && r.runCtx.Err() == nil {
			r.initialQuotaOnce.Do(func() {
				r.wg.Add(1)
				go func() {
					defer r.wg.Done()
					// Collect baseline quotas once under the Runner lifetime context so WS flaps never abort or repeat startup spawns.
					qctx, qcancel := context.WithTimeout(r.runCtx, 25*time.Second)
					defer qcancel()
					r.refreshAndReportQuotas(qctx, false)
				}()
			})
		}
	}
	// Write pump: always drain highPrioCh (heartbeats & RPC replies) ahead of bulk Outbox data frames
	ioWG.Add(1)
	go func() {
		defer ioWG.Done()
		defer cancelConn()
		writeMsg := func(msg []byte) bool {
			wctx, cancel := context.WithTimeout(connCtx, 10*time.Second)
			err := conn.Write(wctx, websocket.MessageText, msg)
			cancel()
			return err == nil
		}
		for {
			select {
			case <-connCtx.Done():
				return
			case msg := <-highPrioCh:
				if !writeMsg(msg) {
					return
				}
				continue
			default:
			}
			select {
			case <-connCtx.Done():
				return
			case msg := <-highPrioCh:
				if !writeMsg(msg) {
					return
				}
			case msg := <-sendCh:
				var outboxHdr struct {
					Type      protocol.RunnerWSMessageType `json:"type"`
					AttemptID string                       `json:"attemptId"`
				}
				if json.Unmarshal(msg, &outboxHdr) == nil &&
					outboxHdr.Type == protocol.RunnerMsgOutboxBatch &&
					r.shouldHoldOutboxForLeaseRenewal(outboxHdr.AttemptID, time.Now()) {
					r.outboxTracker.dropAttempt(outboxHdr.AttemptID)
					r.wakeHeartbeat()
					continue
				}
				if !writeMsg(msg) {
					return
				}
			}
		}
	}()

	// Heartbeat loop (started BEFORE async delivery retries so slow blob/bundle uploads never starve lease renewals)
	ioWG.Add(1)
	go func() {
		defer ioWG.Done()
		expectAck := slices.Contains(welcome.Capabilities, protocol.RunnerCapLeaseV2)
		inboundTimeout := max(2*hbPeriod+hbPeriod/2, 250*time.Millisecond)
		minWakeGap := min(max(hbPeriod/4, 25*time.Millisecond), 200*time.Millisecond)
		var deferredWakeTimer *time.Timer
		var deferredWakeCh <-chan time.Time
		defer func() {
			if deferredWakeTimer != nil {
				deferredWakeTimer.Stop()
			}
		}()
		armDeferredWake := func(d time.Duration) {
			if d <= 0 {
				d = time.Millisecond
			}
			if deferredWakeTimer == nil {
				deferredWakeTimer = time.NewTimer(d)
			} else {
				if !deferredWakeTimer.Stop() {
					select {
					case <-deferredWakeTimer.C:
					default:
					}
				}
				deferredWakeTimer.Reset(d)
			}
			deferredWakeCh = deferredWakeTimer.C
		}
		sendTick := func(manualWake bool) bool {
			// A half-open TCP connection can still accept writes into its local buffer.
			if expectAck {
				r.connMu.Lock()
				lastInbound := r.lastHubInboundMono
				lastSent := r.lastHbSentMono
				r.connMu.Unlock()
				if time.Since(lastInbound) >= inboundTimeout {
					cancelConn()
					return false
				}
				if manualWake && !lastSent.IsZero() {
					now := time.Now()
					elapsed := now.Sub(lastSent)
					if wallMs := now.UnixMilli() - lastSent.UnixMilli(); wallMs > elapsed.Milliseconds()+1000 {
						elapsed = time.Duration(wallMs) * time.Millisecond
					}
					if elapsed < minWakeGap {
						armDeferredWake(minWakeGap - elapsed)
						return true
					}
				}
			}
			deferredWakeCh = nil
			hb := r.buildHeartbeat(connCtx)
			if err := r.sendHighPrioWSJSON(hb); err != nil {
				cancelConn()
				return false
			}
			return true
		}
		ticker := time.NewTicker(hbPeriod)
		defer ticker.Stop()
		for {
			select {
			case <-connCtx.Done():
				return
			case <-ticker.C:
				if !sendTick(false) {
					return
				}
			case <-r.heartbeatWakeCh:
				if !sendTick(true) {
					return
				}
			case <-deferredWakeCh:
				deferredWakeCh = nil
				if !sendTick(true) {
					return
				}
			}
		}
	}()

	// Wake Runner-lifetime pending delivery retry worker non-blockingly so WS disconnect/reconnect
	// never stalls ioWG.Wait() behind a slow blob/bundle upload holding deliverMu.
	r.wakeDeliveryRetry()
	r.wakeOutboxPump()
	r.wakeBusSpoolDrain()

	// Read loop
	for {
		_, data, err := conn.Read(connCtx)
		if err != nil {
			break
		}
		r.connMu.Lock()
		r.lastHubInboundMono = time.Now()
		r.connMu.Unlock()
		var hdr protocol.RunnerFrameHeader
		if err := json.Unmarshal(data, &hdr); err != nil {
			continue
		}
		switch hdr.Type {
		case protocol.RunnerMsgHubMigrated:
			var f protocol.HubMigratedFrame
			if json.Unmarshal(data, &f) == nil {
				if err := r.applyHubMigration(f); err == nil {
					cancelConn()
				} else {
					fmt.Fprintf(os.Stderr, "h8o-runner: hub migration ignored: %v\n", err)
				}
			}
		case protocol.RunnerMsgAttemptDispatch:
			var f protocol.AttemptDispatchFrame
			if json.Unmarshal(data, &f) == nil {
				r.HandleDispatch(f)
			}
		case protocol.RunnerMsgAttemptCancel:
			var f protocol.AttemptCancelFrame
			if json.Unmarshal(data, &f) == nil {
				r.HandleCancel(f)
			}
		case protocol.RunnerMsgAttemptInject:
			var f protocol.AttemptInjectFrame
			if json.Unmarshal(data, &f) == nil {
				r.HandleInject(f)
			}
		case protocol.RunnerMsgApprovalDecide:
			var f protocol.ApprovalDecisionFrame
			if json.Unmarshal(data, &f) == nil {
				r.HandleApprovalDecision(protocol.ApprovalDecisionPayload{
					ApprovalID:    f.ApprovalID,
					DecisionID:    f.DecisionID,
					AttemptID:     f.AttemptID,
					PayloadSHA256: f.PayloadSHA256,
					OptionID:      f.OptionID,
					DecidedBy:     f.DecidedBy,
					Expired:       f.Expired,
					Elicitation:   f.Elicitation,
				})
			}
		case protocol.RunnerMsgSessionClose:
			var f protocol.SessionCloseFrame
			if json.Unmarshal(data, &f) == nil {
				go func(wbID string) {
					_, _ = r.CloseSessionSafely(r.runCtx, wbID)
				}(f.WBSessionID)
			}
		case protocol.RunnerMsgHeartbeatAck:
			var f protocol.HubHeartbeatAckFrame
			if json.Unmarshal(data, &f) == nil {
				var abortBgIDs []string
				if len(f.AbortBgTaskIDs) > 0 && r.bgMgr != nil {
					abortBgIDs = append([]string(nil), f.AbortBgTaskIDs...)
					f.AbortBgTaskIDs = nil
				}
				r.handleHubHeartbeatAck(f)
				if len(abortBgIDs) > 0 {
					ioWG.Add(1)
					go func(ids []string) {
						defer ioWG.Done()
						for _, id := range ids {
							r.bgMgr.CancelTaskBgJobs(id, "hub_heartbeat_abort")
						}
					}(abortBgIDs)
				}
			}
		case protocol.RunnerMsgOutboxAck:
			var f protocol.HubOutboxAckFrame
			if json.Unmarshal(data, &f) == nil {
				if f.AcceptedMode == protocol.OutboxModeLateHistory {
					r.markAttemptLeaseLostByID(f.AttemptID)
				}
				_ = r.outbox.AckUpTo(ctx, f.AttemptID, f.AckedOutboxSeq)
				r.outboxTracker.clearOnAck(f.AttemptID, f.AckedOutboxSeq)
				r.pruneFinalizedAttemptIfDrained(ctx, f.AttemptID)
				r.wakeOutboxPump()
			}
		case protocol.RunnerMsgConfig:
			var f protocol.RunnerConfigFrame
			if json.Unmarshal(data, &f) == nil && configCh != nil {
				// Apply Hub config revision immediately in order, then queue serialized re-probe.
				r.agentMgr.ApplyHubConfig(protocol.RunnerConfigPayload{
					ConfigRev: f.ConfigRev,
					Agents:    f.Agents,
				})
				select {
				case configCh <- f:
				default:
					// Drop stale queued item and enqueue latest
					select {
					case <-configCh:
					default:
					}
					select {
					case configCh <- f:
					default:
					}
				}
			}
		case protocol.RunnerMsgRPC:
			var f protocol.RunnerRPCFrame
			if json.Unmarshal(data, &f) == nil {
				ioWG.Add(1)
				go func(req protocol.RunnerRPCFrame) {
					defer ioWG.Done()
					r.handleRunnerRPC(connCtx, req)
				}(f)
			}
		case protocol.RunnerMsgBgCancelTask:
			var f protocol.BgCancelTaskFrame
			if json.Unmarshal(data, &f) == nil && r.bgMgr != nil {
				ioWG.Add(1)
				go func(tid, reason string) {
					defer ioWG.Done()
					r.bgMgr.CancelTaskBgJobs(tid, reason)
				}(f.TaskID, f.Reason)
			}
		}
	}

	cancelConn()
	_ = conn.Close(websocket.StatusNormalClosure, "reconnect")
	ioWG.Wait()
	return nil
}

func (r *Runner) closeActiveWS(code websocket.StatusCode, reason string) {
	r.connMu.Lock()
	conn := r.wsConn
	r.connMu.Unlock()
	if conn != nil {
		_ = conn.Close(code, reason)
	}
}

func (r *Runner) sendWSJSON(v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	r.connMu.Lock()
	sendCh := r.wsSendCh
	doneCh := r.wsDone
	r.connMu.Unlock()
	if sendCh == nil || doneCh == nil {
		return errors.New("runner ws not connected")
	}
	select {
	case <-doneCh:
		return errors.New("runner ws closed")
	case sendCh <- data:
		return nil
	case <-time.After(3 * time.Second):
		return errors.New("runner ws send timeout")
	}
}

func (r *Runner) buildRunnerHello(ctx context.Context) protocol.RunnerHelloFrame {
	r.mu.Lock()
	type snapAtt struct {
		attemptID    string
		leaseToken   string
		state        protocol.AttemptState
		finalized    bool
		receivedAtMs int64
		approvals    []string
	}
	snaps := make([]snapAtt, 0, len(r.attempts))
	for _, a := range r.attempts {
		a.mu.Lock()
		s := snapAtt{
			attemptID:    a.dispatch.AttemptID,
			leaseToken:   a.dispatch.LeaseToken,
			state:        a.state,
			finalized:    a.finalized,
			receivedAtMs: a.receivedAtMs,
		}
		if !a.finalized {
			for aprID := range a.pendingApprovals {
				s.approvals = append(s.approvals, aprID)
			}
		}
		a.mu.Unlock()
		snaps = append(snaps, s)
	}
	r.mu.Unlock()

	liveAttempts := make([]protocol.LiveAttemptInfo, 0, len(snaps))
	liveApprovals := []string{}
	for _, s := range snaps {
		oldestPending := r.outbox.OldestUnackedTimestamp(ctx, s.attemptID)
		if !s.finalized {
			liveAttempts = append(liveAttempts, protocol.LiveAttemptInfo{
				AttemptID:             s.attemptID,
				LeaseToken:            s.leaseToken,
				State:                 s.state,
				RunnerReceivedAt:      s.receivedAtMs,
				OldestPendingOutboxAt: oldestPending,
			})
			liveApprovals = append(liveApprovals, s.approvals...)
			continue
		}
		// B3: Report locally finalized attempts that STILL have unacked outbox frames or unemitted
		// deliveries so Hub drains formal delivery/state instead of marking them expired on reconnect!
		hasUnacked, _ := r.outbox.HasUnackedItems(ctx, s.attemptID)
		hasUnemitted, _ := r.outbox.HasUnemittedDeliveriesForAttempt(ctx, s.attemptID)
		if hasUnacked || hasUnemitted {
			liveAttempts = append(liveAttempts, protocol.LiveAttemptInfo{
				AttemptID:             s.attemptID,
				LeaseToken:            s.leaseToken,
				State:                 s.state,
				PendingFinal:          true,
				RunnerReceivedAt:      s.receivedAtMs,
				OldestPendingOutboxAt: oldestPending,
			})
		}
	}

	handled, _ := r.outbox.ListRecentHandledApprovals(ctx, 50)
	if handled == nil {
		handled = []protocol.HandledApprovalDecision{}
	}
	resources := map[string]protocol.ResourceState{}
	if r.cfg.ResourceProbe != nil {
		resources = r.cfg.ResourceProbe(ctx)
	}

	hostname, _ := os.Hostname()
	var agentProbes []protocol.AgentProbe
	var agentQuotas []protocol.AgentQuotaSnapshot
	var configRev int64
	caps := []string{
		protocol.RunnerCapFSV1,
		protocol.RunnerCapBundleV1,
		protocol.RunnerCapFSPlainV1,
		protocol.RunnerCapLeaseV2,
		protocol.RunnerCapInjectV1,
		protocol.RunnerCapMCPCatalogV1,
	}
	if r.inAppBundle() {
		caps = append(caps, protocol.RunnerCapAppBundle)
	}
	if r.agentMgr != nil {
		caps = append(caps, protocol.RunnerCapAgentsV1)
		agentProbes = r.agentMgr.SnapshotProbes()
		configRev = r.agentMgr.ConfigRev()
	}
	if r.quotaCollector != nil {
		caps = append(caps, protocol.RunnerCapQuotasV1)
		agentQuotas = r.quotaCollector.Snapshot()
	}
	if r.agentAuth != nil {
		caps = append(caps, protocol.RunnerCapAgentAuthV1, protocol.RunnerCapAgentAuthV2)
	}

	busPending, outboxPending := r.outbox.sampleSpool(ctx)
	return protocol.RunnerHelloFrame{
		Type:                     protocol.RunnerMsgHello,
		ProtocolVersion:          1,
		MachineID:                r.cfg.MachineID,
		RunnerInstanceID:         r.instanceID,
		RunnerVersion:            r.cfg.RunnerVersion,
		OS:                       runtime.GOOS,
		Arch:                     runtime.GOARCH,
		Hostname:                 hostname,
		Capabilities:             caps,
		Adapters:                 r.supportedAdapters(),
		AvailableMCPs:            r.AvailableMCPNames(),
		AgentProbes:              agentProbes,
		AgentQuotas:              agentQuotas,
		ConfigRev:                configRev,
		LiveAttempts:             liveAttempts,
		LivePendingApprovalIDs:   liveApprovals,
		HandledApprovalDecisions: handled,
		Resources:                resources,
		BusSpoolPending:          busPending,
		OutboxPending:            outboxPending,
	}
}

func (r *Runner) getLastReportedProbes() []protocol.AgentProbe {
	r.connMu.Lock()
	defer r.connMu.Unlock()
	return append([]protocol.AgentProbe(nil), r.lastReportedProbes...)
}

func (r *Runner) sendAgentsReport(probes []protocol.AgentProbe, configRev int64) error {
	if r.agentMgr == nil {
		return nil
	}
	err := r.sendWSJSON(protocol.RunnerAgentsReportFrame{
		Type:      protocol.RunnerMsgAgentsReport,
		MachineID: r.cfg.MachineID,
		ConfigRev: configRev,
		Agents:    probes,
	})
	if err == nil {
		r.connMu.Lock()
		r.lastReportedProbes = append([]protocol.AgentProbe(nil), probes...)
		r.connMu.Unlock()
	}
	return err
}

func (r *Runner) sendQuotasReport(quotas []protocol.AgentQuotaSnapshot) {
	if r.quotaCollector == nil {
		return
	}
	_ = r.sendWSJSON(protocol.RunnerQuotasReportFrame{
		Type:      protocol.RunnerMsgQuotasReport,
		MachineID: r.cfg.MachineID,
		Quotas:    quotas,
	})
}

func (r *Runner) sendSessionTitle(target sessionTitleTarget, providerSessionID, title string, observedAt int64) error {
	if target.TaskID == "" || strings.TrimSpace(title) == "" {
		return nil
	}
	return r.sendWSJSON(protocol.RunnerSessionTitleFrame{
		Type:              protocol.RunnerMsgSessionTitle,
		MachineID:         r.cfg.MachineID,
		TaskID:            target.TaskID,
		WBSessionID:       target.WBSessionID,
		ProviderSessionID: providerSessionID,
		Adapter:           target.Adapter,
		Title:             title,
		ObservedAt:        observedAt,
	})
}

func (r *Runner) sendAgentAuthUpdate(view protocol.AgentAuthSessionView) {
	if view.MachineID == "" {
		view.MachineID = r.cfg.MachineID
	}
	_ = r.sendWSJSON(protocol.RunnerAgentAuthUpdateFrame{
		Type:      protocol.RunnerMsgAgentAuthUpdate,
		MachineID: r.cfg.MachineID,
		Session:   view,
	})
}

func (r *Runner) reprobeAdapterAfterAuth(ctx context.Context, adp protocol.Adapter) (protocol.AgentProbe, bool) {
	if r.agentMgr == nil {
		return protocol.AgentProbe{}, false
	}
	r.agentMgr.ClearUnavailableModels(adp)
	// Re-probe against an exact (ConfigRev, cacheEpoch); if Hub pushed a config change or a concurrent
	// manual probe invalidated the epoch mid-probe, retry so auth is never decided from a stale snapshot.
	for attempt := 0; attempt < 3; attempt++ {
		if ctx.Err() != nil {
			return protocol.AgentProbe{}, false
		}
		probe, rev, committed := r.agentMgr.ReprobeOneFresh(ctx, adp)
		if !committed || r.agentMgr.ConfigRev() != rev {
			continue
		}
		probes := r.agentMgr.SnapshotProbes()
		r.retireAdapterDriver(adp)
		r.syncDriversFromAgentManager(probes)
		_ = r.sendAgentsReport(probes, rev)
		return probe, true
	}
	return protocol.AgentProbe{}, false
}

func probesSemanticallyEqual(a, b []protocol.AgentProbe) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		x, y := a[i], b[i]
		x.ProbedAt = 0
		y.ProbedAt = 0
		if !reflect.DeepEqual(x, y) {
			return false
		}
	}
	return true
}

func (r *Runner) refreshAndReportQuotas(ctx context.Context, force bool) []protocol.AgentQuotaSnapshot {
	if r.quotaCollector == nil {
		return nil
	}
	quotas := r.quotaCollector.CollectAll(ctx, protocol.Phase1ImplementedSessionAdapters, force)
	if ctx.Err() == nil && len(quotas) > 0 {
		r.sendQuotasReport(quotas)
	}
	return quotas
}

func (r *Runner) refreshAndReportAdapterQuota(ctx context.Context, adp protocol.Adapter, force bool) []protocol.AgentQuotaSnapshot {
	if r.quotaCollector == nil {
		return nil
	}
	snap := r.quotaCollector.CollectOne(ctx, adp, force)
	quotas := []protocol.AgentQuotaSnapshot{snap}
	if ctx.Err() == nil {
		r.sendQuotasReport(quotas)
	}
	return quotas
}

func (r *Runner) handleRunnerRPC(ctx context.Context, req protocol.RunnerRPCFrame) {
	res := protocol.RunnerRPCResultFrame{
		Type:      protocol.RunnerMsgRPCResult,
		RequestID: req.RequestID,
	}

	switch req.Op {
	case protocol.RPCDiscoverNetwork:
		id, _ := req.Args["selfDiscoveryId"].(string)
		origin, _ := req.Args["selfOrigin"].(string)
		result := discovery.Discover(ctx, discovery.Options{SelfDiscoveryID: id, SelfOrigin: origin, IncludeLocal: false})
		res.OK = true
		res.Data = map[string]any{"discovery": result}
	case protocol.RPCHandoverPrepare, protocol.RPCHandoverActivate, protocol.RPCHandoverRollback:
		data, err := r.primaryRPC(ctx, req)
		if err != nil {
			res.Error = err.Error()
		} else {
			res.OK = true
			res.Data = data
		}
	case protocol.RPCMeshOpenStream:
		out, err := r.handleMeshOpenStreamRPC(req.Args)
		if err != nil {
			res.Error = err.Error()
		} else {
			res.OK = true
			res.Data = map[string]any{"accepted": out.Accepted, "message": out.Message}
		}
	case "self_update":
		if err := r.selfUpdate(ctx, req.Args); err != nil {
			res.Error = err.Error()
		} else {
			res.OK = true
			res.Data = map[string]any{"accepted": true}
		}
	case "self_update_restart":
		if err := r.prepareUpdateRestart(); err != nil {
			res.Error = err.Error()
		} else {
			res.OK = true
		}
	case "probe":
		if r.agentMgr == nil {
			res.Error = "agent manager not enabled"
		} else {
			r.agentMgr.ClearAllCapCache()
			probes, rev, fresh := r.agentMgr.ProbeAllWithRev(ctx)
			if fresh {
				r.syncDriversFromAgentManager(probes)
				r.sendAgentsReport(probes, rev)
			} else {
				probes = r.agentMgr.SnapshotProbes()
			}
			data := map[string]any{"agents": probes}
			if r.quotaCollector != nil {
				if quotas := r.quotaCollector.Snapshot(); len(quotas) > 0 {
					data["agentQuotas"] = quotas
				}
				if r.runCtx != nil && r.runCtx.Err() == nil {
					r.wg.Add(1)
					go func() {
						defer r.wg.Done()
						qctx, qcancel := context.WithTimeout(r.runCtx, 20*time.Second)
						defer qcancel()
						r.refreshAndReportQuotas(qctx, true)
					}()
				}
			}
			res.OK = true
			res.Data = data
		}

	case "probe_quotas":
		force := true
		if v, ok := req.Args["force"].(bool); ok {
			force = v
		}
		adpRaw, _ := req.Args["adapter"].(string)
		adp := protocol.Adapter(strings.TrimSpace(adpRaw))
		if adp != "" && !slices.Contains(protocol.Phase1ImplementedSessionAdapters, adp) {
			res.Error = fmt.Sprintf("unsupported adapter %q", adp)
			break
		}
		if r.quotaCollector == nil {
			res.OK = true
			res.Data = map[string]any{"agentQuotas": []protocol.AgentQuotaSnapshot{}}
		} else {
			// Return fresh snapshots directly in the RPC response; Hub persists & broadcasts once
			// without a redundant runner.quotas_report push.
			var quotas []protocol.AgentQuotaSnapshot
			if adp != "" {
				quotas = []protocol.AgentQuotaSnapshot{r.quotaCollector.CollectOne(ctx, adp, force)}
			} else {
				quotas = r.quotaCollector.CollectAll(ctx, protocol.Phase1ImplementedSessionAdapters, force)
			}
			if quotas == nil {
				quotas = []protocol.AgentQuotaSnapshot{}
			}
			res.OK = true
			res.Data = map[string]any{"agentQuotas": quotas}
		}

	case "test_agent":
		if r.agentMgr == nil {
			res.Error = "agent manager not enabled"
		} else {
			adpStr, _ := req.Args["adapter"].(string)
			livePrompt, _ := req.Args["livePrompt"].(bool)
			model, _ := req.Args["model"].(string)
			probe, rev, err := r.agentMgr.TestAgentWithOptions(ctx, protocol.Adapter(adpStr), TestAgentOptions{
				LivePrompt: livePrompt,
				Model:      strings.TrimSpace(model),
			})
			probes := r.agentMgr.SnapshotProbes()
			if r.agentMgr.ConfigRev() == rev {
				r.syncDriversFromAgentManager(probes)
				r.sendAgentsReport(probes, rev)
			}
			res.Data = map[string]any{"probe": probe, "agents": probes}
			if err != nil {
				res.Error = err.Error()
			} else {
				res.OK = true
			}
		}

	case "install_bridge":
		if r.agentMgr == nil {
			res.Error = "agent manager not enabled"
		} else {
			adpStr, _ := req.Args["adapter"].(string)
			upgrade, _ := req.Args["upgrade"].(bool)
			probe, rev, err := r.agentMgr.InstallAgentPackages(ctx, protocol.Adapter(adpStr), upgrade)
			probes := r.agentMgr.SnapshotProbes()
			if r.agentMgr.ConfigRev() == rev {
				r.syncDriversFromAgentManager(probes)
				r.sendAgentsReport(probes, rev)
			}
			res.Data = map[string]any{"probe": probe, "agents": probes}
			if err != nil {
				res.Error = err.Error()
			} else {
				res.OK = true
			}
		}

	case protocol.RunnerRPCAgentAuthStart:
		if r.agentAuth == nil {
			res.Error = "agent auth not enabled"
		} else {
			adpStr, _ := req.Args["adapter"].(string)
			methodID, _ := req.Args["methodId"].(string)
			view, err := r.agentAuth.Start(ctx, protocol.Adapter(adpStr), methodID)
			if err != nil {
				res.Error = agentAuthRPCErrorMessage(err)
				res.Data = map[string]any{"errorCode": agentAuthErrorCode(err)}
			} else {
				res.OK = true
				res.Data = map[string]any{"session": view}
			}
		}

	case protocol.RunnerRPCAgentAuthStatus:
		if r.agentAuth == nil {
			res.Error = "agent auth not enabled"
		} else {
			adpStr, _ := req.Args["adapter"].(string)
			sessionID, _ := req.Args["sessionId"].(string)
			view, err := r.agentAuth.Status(sessionID, protocol.Adapter(adpStr))
			if err != nil {
				res.Error = agentAuthRPCErrorMessage(err)
				res.Data = map[string]any{"errorCode": agentAuthErrorCode(err)}
			} else {
				res.OK = true
				res.Data = map[string]any{"session": view}
			}
		}

	case protocol.RunnerRPCAgentAuthInput:
		if r.agentAuth == nil {
			res.Error = "agent auth not enabled"
		} else {
			adpStr, _ := req.Args["adapter"].(string)
			sessionID, _ := req.Args["sessionId"].(string)
			methodID, _ := req.Args["methodId"].(string)
			code, _ := req.Args["code"].(string)
			apiKey, _ := req.Args["apiKey"].(string)
			var content map[string]string
			if rawContent, ok := req.Args["content"].(map[string]any); ok && len(rawContent) > 0 {
				content = make(map[string]string, len(rawContent))
				for k, v := range rawContent {
					if sv, ok := v.(string); ok {
						content[k] = sv
					}
				}
			}
			view, err := r.agentAuth.SubmitInput(sessionID, protocol.Adapter(adpStr), protocol.SubmitAgentAuthInputRequest{
				MethodID: methodID,
				Code:     code,
				APIKey:   apiKey,
				Content:  content,
			})
			if err != nil {
				res.Error = agentAuthRPCErrorMessage(err)
				res.Data = map[string]any{"errorCode": agentAuthErrorCode(err)}
			} else {
				res.OK = true
				res.Data = map[string]any{"session": view}
			}
		}

	case protocol.RunnerRPCAgentAuthCancel:
		if r.agentAuth == nil {
			res.Error = "agent auth not enabled"
		} else {
			adpStr, _ := req.Args["adapter"].(string)
			sessionID, _ := req.Args["sessionId"].(string)
			view, err := r.agentAuth.Cancel(sessionID, protocol.Adapter(adpStr))
			if err != nil {
				res.Error = agentAuthRPCErrorMessage(err)
				res.Data = map[string]any{"errorCode": agentAuthErrorCode(err)}
			} else {
				res.OK = true
				res.Data = map[string]any{"session": view}
			}
		}

	case protocol.RunnerRPCAgentAuthLogout:
		res = r.handleAgentAuthLogoutRPC(ctx, req)

	case "list_dirs":
		pathArg, _ := req.Args["path"].(string)
		out, err := gitops.ListSubdirs(pathArg, r.effectiveBrowseRoots(req.Args), false)
		if err != nil {
			code, _ := gitops.ClassifyBrowseError(err)
			res.Error = err.Error()
			res.Data = map[string]any{"errorCode": code}
		} else {
			res.OK = true
			raw, _ := json.Marshal(out)
			_ = json.Unmarshal(raw, &res.Data)
		}

	case "check_repo":
		pathArg, _ := req.Args["path"].(string)
		out := gitops.CheckGitRepo(ctx, pathArg, r.effectiveBrowseRoots(req.Args))
		raw, _ := json.Marshal(out)
		_ = json.Unmarshal(raw, &res.Data)
		res.OK = out.Valid
		if !out.Valid {
			res.Error = out.Error
		}

	case "inspect_dir":
		pathArg, _ := req.Args["path"].(string)
		out := gitops.InspectDirectory(ctx, pathArg, r.effectiveBrowseRoots(req.Args))
		raw, _ := json.Marshal(out)
		_ = json.Unmarshal(raw, &res.Data)
		res.OK = out.Valid
		if !out.Valid {
			res.Error = out.Error
		}

	case "scan_repos":
		repos, err := gitops.ScanGitSuggestions(ctx, r.effectiveBrowseRoots(req.Args))
		if err != nil {
			res.Error = err.Error()
		} else {
			res.OK = true
			res.Data = map[string]any{"repos": repos}
		}

	case "read_folder_file":
		rootDir, _ := req.Args["rootDir"].(string)
		relPath, _ := req.Args["relPath"].(string)
		data, name, err := gitops.ReadFolderFile(rootDir, relPath, r.effectiveBrowseRoots(req.Args), 20*1024*1024)
		if err != nil {
			res.Error = err.Error()
		} else {
			res.OK = true
			res.Data = map[string]any{
				"filename":      name,
				"contentBase64": base64.StdEncoding.EncodeToString(data),
				"sizeBytes":     len(data),
			}
		}

	case protocol.RPCGetMCPCatalog:
		out, err := r.GetMCPCatalog()
		replyMCPCatalogRPC(&res, out, err)

	case protocol.RPCUpsertMCPServer:
		name, _ := req.Args["name"].(string)
		var upsertReq protocol.UpsertMachineMCPRequest
		rawReq, hasReq := req.Args["request"]
		if !hasReq {
			res.Error = "missing MCP server request payload"
			res.Data = map[string]any{"errorCode": "ERR_INVALID_MCP_CONFIG"}
			break
		}
		b, mErr := json.Marshal(rawReq)
		if mErr != nil || json.Unmarshal(b, &upsertReq) != nil {
			res.Error = "invalid MCP server request payload"
			res.Data = map[string]any{"errorCode": "ERR_INVALID_MCP_CONFIG"}
			break
		}
		out, err := r.UpsertMCPServer(name, upsertReq)
		replyMCPCatalogRPC(&res, out, err)

	case protocol.RPCImportMCPServers:
		rawJSON, _ := req.Args["rawJson"].(string)
		out, err := r.ImportMCPServers(rawJSON)
		replyMCPCatalogRPC(&res, out, err)

	case protocol.RPCDeleteMCPServer:
		name, _ := req.Args["name"].(string)
		out, err := r.DeleteMCPServer(name)
		replyMCPCatalogRPC(&res, out, err)

	default:
		res.Error = fmt.Sprintf("unknown rpc op %q", req.Op)
	}

	if err := r.sendHighPrioWSJSON(res); err == nil && req.Op == "self_update_restart" && res.OK {
		r.scheduleUpdateRestart()
	}
}

func (r *Runner) effectiveBrowseRoots(args map[string]any) []string {
	if len(r.cfg.AllowedBrowseRoots) > 0 {
		return r.cfg.AllowedBrowseRoots
	}
	if rawRoots, ok := args["allowedRoots"].([]any); ok && len(rawRoots) > 0 {
		out := make([]string, 0, len(rawRoots))
		for _, item := range rawRoots {
			if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
				out = append(out, strings.TrimSpace(s))
			}
		}
		if len(out) > 0 {
			return out
		}
	}
	return r.cfg.AllowedBrowseRoots
}

func (r *Runner) buildHeartbeat(ctx context.Context) protocol.RunnerHeartbeatFrame {
	r.mu.Lock()
	type snapLease struct {
		attemptID  string
		leaseToken string
		finalized  bool
	}
	snaps := make([]snapLease, 0, len(r.attempts))
	for _, a := range r.attempts {
		a.mu.Lock()
		snaps = append(snaps, snapLease{
			attemptID:  a.dispatch.AttemptID,
			leaseToken: a.dispatch.LeaseToken,
			finalized:  a.finalized,
		})
		a.mu.Unlock()
	}
	r.mu.Unlock()

	leases := make([]protocol.LiveAttemptLease, 0, len(snaps))
	for _, s := range snaps {
		if !s.finalized {
			leases = append(leases, protocol.LiveAttemptLease{
				AttemptID:             s.attemptID,
				LeaseToken:            s.leaseToken,
				OldestPendingOutboxAt: r.outbox.OldestUnackedTimestamp(ctx, s.attemptID),
			})
			continue
		}
		if hasUnacked, _ := r.outbox.HasUnackedItems(ctx, s.attemptID); hasUnacked {
			leases = append(leases, protocol.LiveAttemptLease{
				AttemptID:             s.attemptID,
				LeaseToken:            s.leaseToken,
				OldestPendingOutboxAt: r.outbox.OldestUnackedTimestamp(ctx, s.attemptID),
			})
		}
	}

	resources := map[string]protocol.ResourceState{}
	if r.cfg.ResourceProbe != nil {
		resources = r.cfg.ResourceProbe(ctx)
	}
	busPending, outboxPending := r.outbox.sampleSpool(ctx)
	hbSeq := r.nextHeartbeatSeqAndRecordSent(time.Now())
	return protocol.RunnerHeartbeatFrame{
		Type:                   protocol.RunnerMsgHeartbeat,
		HeartbeatSeq:           hbSeq,
		MachineID:              r.cfg.MachineID,
		RunnerInstanceID:       r.instanceID,
		Adapters:               r.supportedAdapters(),
		AvailableMCPs:          r.AvailableMCPNames(),
		LiveAttemptLeaseTokens: leases,
		ActiveBgTaskIDs:        r.bgMgr.ActiveTaskIDs(),
		Resources:              resources,
		BusSpoolPending:        busPending,
		OutboxPending:          outboxPending,
	}
}

func (r *Runner) outboxPumpLoop() {
	defer r.wg.Done()
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()

	flush := func() {
		r.connMu.Lock()
		connected := r.wsConn != nil
		connEpoch := r.wsConnEpoch
		sendCh := r.wsSendCh
		r.connMu.Unlock()
		if !connected || sendCh == nil {
			return
		}
		summaries, err := r.outbox.ListAttemptsWithUnacked(r.runCtx)
		if err != nil {
			return
		}
		minInterval := r.outboxRetransmitInterval()
		for _, s := range summaries {
			// Leave headroom in data sendCh rather than blocking the pump loop for 3s per attempt.
			if len(sendCh) >= cap(sendCh)-16 {
				break
			}
			leaseToken, items, err := r.outbox.ReadUnacked(r.runCtx, s.AttemptID, s.AckedSeq, 50)
			if err != nil || len(items) == 0 {
				continue
			}
			startSeq := items[0].OutboxSeq
			endSeq := items[len(items)-1].OutboxSeq
			now := time.Now()
			if r.shouldHoldOutboxForLeaseRenewal(s.AttemptID, now) {
				r.wakeHeartbeat()
				continue
			}
			if !r.outboxTracker.shouldSend(connEpoch, s.AttemptID, startSeq, endSeq, now, minInterval) {
				continue
			}
			var recvAt int64
			r.mu.Lock()
			if att := r.attempts[s.AttemptID]; att != nil {
				att.mu.Lock()
				recvAt = att.receivedAtMs
				att.mu.Unlock()
			}
			r.mu.Unlock()
			r.outboxTracker.markSent(connEpoch, s.AttemptID, startSeq, endSeq, now)
			if err := r.sendWSJSON(protocol.AttemptOutboxBatchFrame{
				Type:                  protocol.RunnerMsgOutboxBatch,
				AttemptID:             s.AttemptID,
				LeaseToken:            leaseToken,
				RunnerReceivedAt:      recvAt,
				OldestPendingOutboxAt: items[0].TS,
				Items:                 items,
			}); err != nil {
				r.outboxTracker.dropAttempt(s.AttemptID)
			}
		}
	}

	drainSpoolIfReady := func() {
		r.connMu.Lock()
		connected := r.wsConn != nil
		r.connMu.Unlock()
		if !connected && strings.TrimSpace(r.currentHubWSURL()) != "" {
			return
		}
		_ = r.DrainBusSpoolOnce(r.runCtx)
	}

	for {
		select {
		case <-r.runCtx.Done():
			return
		case <-r.outboxWakeCh:
			flush()
		case <-r.busSpoolWakeCh:
			drainSpoolIfReady()
		case <-ticker.C:
			flush()
		}
	}
}
