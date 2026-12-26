package runner

import (
	"context"
	"errors"
	"fmt"
	"github.com/Hebi8/hebi8-Orbit/internal/gitops"
	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	acp "github.com/coder/acp-go-sdk"
	"maps"
	"slices"
	"sort"
	"strings"
	"time"
)

// HandleDispatch accepts an attempt.dispatch frame (deduplicated by attemptId) and starts execution.
// B10: Rejects any attemptId already cancelled locally (in-memory or persisted in Outbox cancelled_attempts).
func (r *Runner) HandleDispatch(dispatch protocol.AttemptDispatchFrame) {
	if cancelled, err := r.outbox.IsAttemptCancelled(r.runCtx, dispatch.AttemptID); err == nil && cancelled {
		return
	}
	r.mu.Lock()
	if r.cancelledAttempts[dispatch.AttemptID] {
		r.mu.Unlock()
		return
	}
	if _, exists := r.attempts[dispatch.AttemptID]; exists {
		r.mu.Unlock()
		return
	}
	actx, cancel := context.WithCancel(r.runCtx)
	swarmTimeout := r.cfg.DefaultSwarmIdleTimeout
	if dispatch.SwarmIdleTimeoutMs > 0 {
		swarmTimeout = time.Duration(dispatch.SwarmIdleTimeoutMs) * time.Millisecond
	}
	recvNow := time.Now()
	refSrvMs := dispatch.ServerTime
	if refSrvMs <= 0 {
		refSrvMs = dispatch.DispatchedAt
	}
	deadline, wallDeadlineMs, tracked := r.translateServerExpiryBoundsWithAnchor(refSrvMs, dispatch.LeaseExpiresAt, time.Time{}, recvNow)
	att := &attemptContext{
		dispatch:               dispatch,
		state:                  protocol.AttemptLeased,
		promptDoneCh:           make(chan struct{}),
		tracker:                NewActiveSwarmTracker(dispatch.AttemptID),
		pendingApprovals:       map[string]*pendingApprovalHandle{},
		boardDelivered:         map[string]bool{},
		boardQueuedIDs:         map[string]bool{},
		steeringSeen:           map[string]bool{},
		swarmIdleTimeout:       swarmTimeout,
		receivedAtMs:           recvNow.UnixMilli(),
		leaseExpiresAtServerMs: dispatch.LeaseExpiresAt,
		leaseWallDeadlineMs:    wallDeadlineMs,
		leaseDeadline:          deadline,
		leaseTracked:           tracked,
		cancelFn:               cancel,
		doneCh:                 make(chan struct{}),
	}
	r.attempts[dispatch.AttemptID] = att
	r.mu.Unlock()

	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		defer func() {
			close(att.doneCh)
			r.pruneFinalizedAttemptIfDrained(context.Background(), dispatch.AttemptID)
		}()
		r.executeAttempt(actx, att)
	}()
}

// Each serialized prompt (including board turns) owns its completion channel.
func (att *attemptContext) finishPromptLocked(err error) {
	if errors.Is(err, errPromptCancelGraceExpired) {
		att.promptGraceExpired = true
	}
	att.promptErr = err
	att.inFlightPrompts--
	att.promptReturned = att.inFlightPrompts == 0
	if att.promptReturned {
		att.steeringQueue = nil
	}
	close(att.promptDoneCh)
}

func (r *Runner) executeAttempt(ctx context.Context, att *attemptContext) {
	dispatch := att.dispatch
	// B19: Resources are released by completeInMemoryFinalize strictly AFTER durable Outbox persistence;
	// this defer only cleans up temporary worker reservations or shutdown exits when Runner itself stops.
	defer func() {
		r.releaseWorkerReservation(att)
		if r.runCtx.Err() != nil {
			r.releaseAttemptResources(att)
		}
	}()

	// Wave 3C-1: Pre-start lease check & active lease watchdog BEFORE touching resources, worktrees, or ACP sessions.
	if r.abortIfLeaseExpiredBeforeStart(att) {
		return
	}
	r.startAttemptLeaseWatchdog(ctx, att)

	// B18: Reject unsupported session adapters explicitly instead of silently running agy.
	supported := r.supportedAdapters()
	if protocol.SessionAdapter(dispatch.Adapter).IsValid() && !slices.Contains(supported, dispatch.Adapter) {
		r.finalizeAttemptDurable(att, protocol.AttemptFailed, map[string]any{
			"state":       string(protocol.AttemptFailed),
			"errorCode":   "UNSUPPORTED_ADAPTER",
			"errorDetail": fmt.Sprintf("runner %s does not support adapter %q (supported: %v)", r.cfg.MachineID, dispatch.Adapter, supported),
		})
		return
	}

	// 1. Transition to preparing (carrying runnerReceivedAt telemetry)
	r.setAttemptState(att, protocol.AttemptPreparing, map[string]any{
		"state":            string(protocol.AttemptPreparing),
		"runnerReceivedAt": att.receivedAtMs,
	})

	// 2. Acquire explicitly configured exclusive machine resources atomically in lexicographical order
	isInternalRollover := dispatch.TriggerKind.IsInternalRollover()
	isInPlace := dispatch.IsPlainFolder || dispatch.Isolation == protocol.IsolationInPlace
	reqResources := append([]string(nil), dispatch.RequiredResources...)
	if len(reqResources) > 0 {
		waited := false
		lastWaitingReason := ""
		for {
			if r.abortIfLeaseExpiredBeforeStart(att) {
				return
			}
			if err := ctx.Err(); err != nil {
				if r.abortIfLeaseExpiredBeforeStart(att) {
					return
				}
				r.finalizeAttemptDurable(att, protocol.AttemptCancelled, map[string]any{
					"state":       string(protocol.AttemptCancelled),
					"errorCode":   "CANCELLED",
					"errorDetail": "cancelled while waiting for resources",
				})
				return
			}
			ok, reason := r.tryAcquireResources(ctx, att, reqResources)
			if ok {
				break
			}
			if !waited || reason != lastWaitingReason {
				waited = true
				lastWaitingReason = reason
				r.setAttemptState(att, protocol.AttemptWaitingResource, map[string]any{
					"state":         string(protocol.AttemptWaitingResource),
					"waitingReason": reason,
				})
			}
			select {
			case <-ctx.Done():
				if r.abortIfLeaseExpiredBeforeStart(att) {
					return
				}
				r.finalizeAttemptDurable(att, protocol.AttemptCancelled, map[string]any{
					"state":       string(protocol.AttemptCancelled),
					"errorCode":   "CANCELLED",
					"errorDetail": "cancelled while waiting for resources",
				})
				return
			case <-time.After(r.cfg.ResourcePollInterval):
			}
		}
		if waited {
			r.setAttemptState(att, protocol.AttemptPreparing, map[string]any{
				"state": string(protocol.AttemptPreparing),
			})
		}
	}

	if r.abortIfLeaseExpiredBeforeStart(att) {
		return
	}
	// 3. Prepare isolated worktree and fixed review base SHA
	worktreePath, baseSHA, err := prepareWorktree(ctx, dispatch, r.cfg.DataDir, r.downloadInputDeliveryBundle)
	if err != nil {
		if r.abortIfLeaseExpiredBeforeStart(att) {
			return
		}
		r.finalizeAttemptDurable(att, protocol.AttemptFailed, map[string]any{
			"state":       string(protocol.AttemptFailed),
			"errorCode":   "WORKTREE_PREPARE_FAILED",
			"errorDetail": err.Error(),
		})
		return
	}
	autoDeliver := !isInternalRollover && !protocol.IsVirtualProjectID(dispatch.ProjectID) && !isInPlace && strings.TrimSpace(dispatch.MirrorBarePath) != ""
	var beforeSnap *gitops.FolderSnapshot
	if isInPlace && !isInternalRollover {
		r.registerInPlaceAttempt(att, worktreePath)
		defer r.unregisterInPlaceAttempt(att)
		if snap, snapErr := gitops.CaptureFolderSnapshot(worktreePath); snapErr == nil {
			beforeSnap = snap
		}
	}
	att.mu.Lock()
	att.worktreePath = worktreePath
	att.baseSHA = baseSHA
	att.beforeFolderSnap = beforeSnap
	att.mu.Unlock()

	var stagedAttachments []stagedPromptAttachment
	if len(dispatch.Attachments) > 0 {
		stageDir, staged, stageErr := r.stageAttemptAttachments(ctx, dispatch.AttemptID, worktreePath, dispatch.Attachments)
		if stageErr != nil {
			if r.abortIfLeaseExpiredBeforeStart(att) {
				return
			}
			r.finalizeAttemptDurable(att, protocol.AttemptFailed, map[string]any{
				"state":        string(protocol.AttemptFailed),
				"worktreePath": worktreePath,
				"baseSha":      baseSHA,
				"errorCode":    "ATTACHMENT_STAGE_FAILED",
				"errorDetail":  stageErr.Error(),
			})
			return
		}
		stagedAttachments = staged
		defer removeStagedAttachmentsDir(stageDir)
	}

	// 4. Per-wbSessionId single-flight serialization (prevents close vs dispatch race!)
	wbSessionID := dispatch.WBSessionID
	if wbSessionID == "" {
		wbSessionID = "ses_" + dispatch.AttemptID
	}
	if dispatch.ForceNewProviderSession {
		// Detach/close any existing session on wbSessionID BEFORE worker slot reservation
		// so MaxLiveWorkers==1 does not deadlock against the session being replaced.
		_, _ = r.CloseSessionSafely(ctx, wbSessionID)
	}
	// S1: Atomically enforce effective MaxLiveWorkers hard cap (per-agent setting or runner config).
	if r.effectiveMaxLiveWorkers(dispatch.Adapter) > 0 {
		if err := r.reserveLiveWorkerSlot(ctx, att, wbSessionID); err != nil {
			if r.abortIfLeaseExpiredBeforeStart(att) {
				return
			}
			r.finalizeAttemptDurable(att, protocol.AttemptCancelled, map[string]any{
				"state":       string(protocol.AttemptCancelled),
				"errorCode":   "CANCELLED",
				"errorDetail": "cancelled while waiting for available worker slot",
			})
			return
		}
	}
	if r.abortIfLeaseExpiredBeforeStart(att) {
		return
	}
	slot := r.getOrCreateSessionSlot(wbSessionID)
	for {
		slot.mu.Lock()
		drainingDone := slot.drainingDone
		if drainingDone == nil {
			break
		}
		slot.mu.Unlock()
		select {
		case <-drainingDone:
		case <-ctx.Done():
			r.releaseWorkerReservation(att)
			if r.abortIfLeaseExpiredBeforeStart(att) {
				return
			}
			r.finalizeAttemptDurable(att, protocol.AttemptCancelled, map[string]any{
				"state":       string(protocol.AttemptCancelled),
				"errorCode":   "CANCELLED",
				"errorDetail": "cancelled while waiting for previous session drain",
			})
			return
		}
	}
	if r.checkAndMarkLeaseLost(att) {
		slot.mu.Unlock()
		r.releaseWorkerReservation(att)
		r.abortIfLeaseExpiredBeforeStart(att)
		return
	}
	sid, promptText, needsRetiredSweep, restoreThoughtOptID, restoreThoughtOptVal, err := r.ensureSessionReadyLocked(ctx, att, slot)
	if err != nil {
		if !switchingSessionDirectory(dispatch, worktreePath) {
			slot.runtimeState = protocol.SessionDead
			r.revokeSessionDelegateTokenLocked(slot)
			r.syncSlotMetaLocked(slot)
		}
		slot.mu.Unlock()
		r.sweepRetiredDrivers()
		r.releaseWorkerReservation(att)
		if r.abortIfLeaseExpiredBeforeStart(att) {
			return
		}
		errCode := "SESSION_PREPARE_FAILED"
		if strings.Contains(err.Error(), "CONFIG_APPLY_FAILED") {
			errCode = "CONFIG_APPLY_FAILED"
		}
		r.finalizeAttemptDurable(att, protocol.AttemptFailed, map[string]any{
			"state":        string(protocol.AttemptFailed),
			"worktreePath": worktreePath,
			"baseSha":      baseSHA,
			"errorCode":    errCode,
			"errorDetail":  err.Error(),
		})
		return
	}

	slot.adapter = dispatch.Adapter
	if slot.adapter == "" {
		slot.adapter = protocol.AdapterAgy
	}
	if slot.providerSessionID != sid {
		slot.lastTitle = ""
		slot.lastReportedTitle = ""
	}
	slot.providerSessionID = sid
	slot.cwd = worktreePath
	slot.locked = false
	slot.runtimeState = protocol.SessionLive
	slot.inFlightPrompt = true
	slot.promptOwnerAttemptID = dispatch.AttemptID
	slot.lastOwnerAttemptID = dispatch.AttemptID
	slot.lastActivityAt = time.Now()

	att.mu.Lock()
	att.slot = slot
	att.providerSessionID = sid
	att.inFlightPrompts++
	att.promptReturned = false
	att.promptAdjudicatedClean = false
	att.usageUpdated = false
	drv := att.driver
	att.mu.Unlock()

	// Drain any commands/title buffered during LoadSession before checking r.pending* and binding sessionOwner.
	var startupCmds []acp.AvailableCommand
	hasStartupCmds := false
	if source, ok := drv.(interface {
		TakePendingCommands(acp.SessionId) ([]acp.AvailableCommand, bool)
	}); ok {
		if cmds, found := source.TakePendingCommands(sid); found {
			startupCmds = cmds
			hasStartupCmds = true
		}
	}
	var startupTitle string
	if source, ok := drv.(interface {
		TakePendingTitle(acp.SessionId) (string, bool)
	}); ok {
		if t, found := source.TakePendingTitle(sid); found {
			startupTitle = t
		}
	}

	r.mu.Lock()
	if pending, ok := r.pendingCommands[sid]; ok {
		startupCmds = pending
		hasStartupCmds = true
		delete(r.pendingCommands, sid)
	}
	if pendingTitle, ok := r.pendingTitles[sid]; ok {
		if pendingTitle != "" {
			startupTitle = pendingTitle
		}
		delete(r.pendingTitles, sid)
	}
	r.sessionOwner[sid] = dispatch.AttemptID
	if !dispatch.TriggerKind.IsInternalRollover() {
		r.sessionTask[sid] = sessionTitleTarget{
			TaskID:      dispatch.TaskID,
			WBSessionID: wbSessionID,
			Adapter:     slot.adapter,
		}
	}
	r.slotMeta[wbSessionID] = liveSlotMeta{
		adapter:    slot.adapter,
		live:       true,
		inFlight:   true,
		locked:     slot.locked,
		lastActive: slot.lastActivityAt,
	}
	r.mu.Unlock()
	slot.mu.Unlock()
	if startupTitle != "" {
		r.reportSessionTitle(sid, startupTitle, att)
	}
	if needsRetiredSweep {
		r.sweepRetiredDrivers()
	}
	// Session is now live and counted under slotMeta -> release pre-creation reservation
	r.releaseWorkerReservation(att)

	// Final pre-prompt lease gate right before entering running / sending ACP prompt
	if r.checkAndMarkLeaseLost(att) {
		slot.mu.Lock()
		if slot.promptOwnerAttemptID == dispatch.AttemptID {
			slot.inFlightPrompt = false
			slot.promptOwnerAttemptID = ""
		}
		r.syncSlotMetaLocked(slot)
		slot.mu.Unlock()
		att.mu.Lock()
		att.finishPromptLocked(nil)
		att.mu.Unlock()
		r.mu.Lock()
		if r.sessionOwner[sid] == dispatch.AttemptID {
			delete(r.sessionOwner, sid)
		}
		r.mu.Unlock()
		r.abortIfLeaseExpiredBeforeStart(att)
		return
	}
	r.startAttemptLeaseWatchdog(ctx, att)

	// 5. Enter running state and send ACP session/prompt
	runningPayload := map[string]any{
		"state":             string(protocol.AttemptRunning),
		"providerSessionId": string(sid),
		"worktreePath":      worktreePath,
		"baseSha":           baseSHA,
	}
	att.mu.Lock()
	resetReason := att.sessionResetReason
	att.mu.Unlock()
	if resetReason != "" {
		runningPayload["sessionResetReason"] = string(resetReason)
	}
	r.setAttemptState(att, protocol.AttemptRunning, runningPayload)

	if hasStartupCmds {
		att.commandsMu.Lock()
		if !att.liveCommandsSeen {
			r.emitCommandsUpdateLocked(dispatch.AttemptID, dispatch.LeaseToken, dispatch.Adapter, startupCmds)
		}
		att.commandsMu.Unlock()
	}
	var drvErr error
	if drv == nil {
		drv, drvErr = r.driverForSession(dispatch.Adapter, sid)
	}
	var preTurn worktreeSnapshot
	var promptResp acp.PromptResponse
	var promptErr error
	explicitCompact := !isInternalRollover && isExplicitCompactPrompt(dispatch.Prompt)
	r.mu.Lock()
	usedBefore, hasUsedBefore := r.usageBySession[sid]
	r.mu.Unlock()
	if drvErr != nil {
		promptErr = drvErr
	} else {
		// Include writes made while waiting for a worker or restoring ACP in the
		// starting snapshot, so a read-only turn cannot publish them.
		var snapshotErr error
		if autoDeliver && continuesWorktree(dispatch, worktreePath) {
			preTurn, snapshotErr = snapshotWorktree(ctx, worktreePath)
			frozen := dispatch.InputDelivery != nil && !dispatch.InputDelivery.AllowWorktreeDrift
			if !frozen && snapshotErr == nil && shouldRebaseUnpinnedBase(ctx, worktreePath, worktreePath, baseSHA, preTurn.head, dispatch) {
				baseSHA = preTurn.head
				att.mu.Lock()
				att.baseSHA = preTurn.head
				att.mu.Unlock()
			}
		}
		snap := r.snapshotHubClockSync()
		now := time.Now()
		att.mu.Lock()
		canPrompt := snapshotErr == nil && !att.cancelRequested && !att.finalized && !att.finalizing && !att.checkAndMarkLeaseLostWithSyncLocked(snap, now)
		if canPrompt {
			att.promptSent = true
		}
		att.mu.Unlock()
		if !canPrompt {
			slot.mu.Lock()
			if slot.promptOwnerAttemptID == dispatch.AttemptID {
				slot.inFlightPrompt = false
				slot.promptOwnerAttemptID = ""
			}
			r.syncSlotMetaLocked(slot)
			slot.mu.Unlock()
			att.mu.Lock()
			att.finishPromptLocked(nil)
			att.mu.Unlock()
			r.mu.Lock()
			if r.sessionOwner[sid] == dispatch.AttemptID {
				delete(r.sessionOwner, sid)
			}
			r.mu.Unlock()
			if !r.abortIfLeaseExpiredBeforeStart(att) && snapshotErr != nil {
				r.finalizeAttemptDurable(att, protocol.AttemptFailed, map[string]any{
					"state":       string(protocol.AttemptFailed),
					"errorCode":   "WORKTREE_CHECK_FAILED",
					"errorDetail": snapshotErr.Error(),
				})
			}
			return
		}
		if agyDrv, ok := drv.(*AgyAcpDriver); ok {
			agyDrv.SetCancelDrainTimeout(r.cfg.CancelDrainTimeout)
		}
		if len(stagedAttachments) > 0 {
			promptResp, promptErr = drv.PromptBlocks(ctx, sid, buildAttachmentPromptBlocks(promptText, stagedAttachments, drv.SupportsImagePrompt()))
		} else {
			promptResp, promptErr = drv.Prompt(ctx, sid, promptText)
		}
		r.recordPromptUsage(att, promptResp.Usage)
		if restoreThoughtOptID != "" && restoreThoughtOptVal != "" && r.runCtx.Err() == nil {
			rctx, rcancel := context.WithTimeout(r.runCtx, r.cfg.ConfigApplyTimeout)
			if resp, rErr := drv.SetConfigOption(rctx, sid, restoreThoughtOptID, restoreThoughtOptVal); rErr == nil && len(resp.ConfigOptions) > 0 {
				slot.mu.Lock()
				if slot.providerSessionID == sid {
					slot.sessionOpts = resp.ConfigOptions
				}
				slot.mu.Unlock()
			}
			rcancel()
		}
	}
	if explicitCompact {
		completed := promptErr == nil && (promptResp.StopReason == acp.StopReasonEndTurn || promptResp.StopReason == "")
		status, summary := "completed", "上下文压缩已完成"
		if !completed {
			status, summary = "failed", "上下文压缩未完成"
		}
		payload := map[string]any{"status": status, "summary": summary, "adapter": string(dispatch.Adapter)}
		if hasUsedBefore {
			payload["usedBefore"] = usedBefore
		}
		r.mu.Lock()
		usedAfter, hasUsedAfter := r.usageBySession[sid]
		r.mu.Unlock()
		att.mu.Lock()
		usageUpdated := att.usageUpdated
		att.mu.Unlock()
		if hasUsedAfter && usageUpdated {
			payload["usedAfter"] = usedAfter
		}
		r.coalescer.FlushAttempt(dispatch.AttemptID)
		_, _ = r.enqueueOutbox(r.runCtx, dispatch.AttemptID, dispatch.LeaseToken, protocol.OutboxFrameEvents, map[string]any{
			"kind": string(protocol.EventACPCompactDone), "visibility": string(protocol.VisibilityTimeline),
			"actorKind": string(protocol.ActorAgent), "actorId": string(dispatch.Adapter), "payload": payload,
		})
	}

	// B2: Only clear slot.inFlightPrompt if THIS attempt still owns the in-flight prompt!
	slot.mu.Lock()
	if slot.promptOwnerAttemptID == dispatch.AttemptID {
		slot.inFlightPrompt = false
		slot.promptOwnerAttemptID = ""
	}
	slot.lastActivityAt = time.Now()
	r.syncSlotMetaLocked(slot)
	slot.mu.Unlock()

	att.mu.Lock()
	// The caller stopping the prompt owns the terminal frame, including delivery failures.
	stopping := att.finalized || att.cancelRequested
	att.finishPromptLocked(promptErr)
	att.lastStopReason = promptResp.StopReason
	att.mu.Unlock()

	r.waitInFlightSteering(att)

	if stopping {
		return
	}

	// P1 #8: Hidden internal rollover turns MUST fail cleanly if they attempted to request tool permission,
	// even if the ACP driver swallowed cancellation and returned end_turn.
	att.mu.Lock()
	rolloverPermDenied := att.rolloverPermDenied
	att.mu.Unlock()
	if rolloverPermDenied {
		sessionLocked := errors.Is(promptErr, errPromptCancelGraceExpired)
		if sessionLocked {
			att.cancelIsolation.Do(func() { r.isolateAndCloseSession(slot, sid) })
		}
		r.finalizeAttemptDurable(att, protocol.AttemptFailed, map[string]any{
			"sessionLocked": sessionLocked,
			"state":         string(protocol.AttemptFailed),
			"errorCode":     "ROLLOVER_PERMISSION_DENIED",
			"errorDetail":   "internal rollover turn requested tool permission; aborted for safe fallback",
		})
		return
	}

	// B1: ALWAYS adjudicate promptErr and ACP StopReason FIRST — an earlier in-flight `orbit deliver --final`
	// MUST NEVER promote an errored, cancelled, refused, or truncated prompt into `succeeded`!
	att.mu.Lock()
	leaseLostDuringPrompt := att.leaseLost
	att.mu.Unlock()
	if leaseLostDuringPrompt {
		r.coalescer.FlushAttempt(dispatch.AttemptID)
		r.isolateAndCloseSessionIfOwnedByAttempt(dispatch.AttemptID, slot, sid)
		r.finalizeAttemptDurable(att, protocol.AttemptExpired, map[string]any{
			"state":                string(protocol.AttemptExpired),
			"sessionLocked":        true,
			"errorCode":            "LEASE_EXPIRED_DURING_EXECUTION",
			"errorDetail":          "Hub 已确认租约失效，已停止发起后续工作，请先核对现场",
			"executionDisposition": string(protocol.ExecutionPossiblyExecuted),
		})
		return
	}
	if promptErr != nil {
		r.coalescer.FlushAttempt(dispatch.AttemptID)
		if errors.Is(ctx.Err(), context.Canceled) {
			sessionLocked := false
			if errors.Is(promptErr, errPromptCancelGraceExpired) || att.tracker.HasActiveWorkers() {
				att.cancelIsolation.Do(func() { r.isolateAndCloseSession(slot, sid) })
				sessionLocked = true
			}
			r.finalizeAttemptDurable(att, protocol.AttemptCancelled, map[string]any{
				"state":         string(protocol.AttemptCancelled),
				"sessionLocked": sessionLocked,
				"errorCode":     "CANCELLED",
				"errorDetail":   "attempt cancelled",
			})
			return
		}
		att.mu.Lock()
		sawOutput := att.receivedOutputFrame || att.hasDelivery
		att.mu.Unlock()
		failPayload := map[string]any{
			"state":       string(protocol.AttemptFailed),
			"errorCode":   "ACP_PROMPT_FAILED",
			"errorDetail": promptErr.Error(),
		}
		if !sawOutput {
			failPayload["promptNotDelivered"] = true
		}
		r.finalizeAttemptDurable(att, protocol.AttemptFailed, failPayload)
		return
	}

	// B1: Explicitly adjudicate ACP StopReason — refusal / max_tokens / max_turn_requests CANNOT succeed!
	switch promptResp.StopReason {
	case acp.StopReasonCancelled:
		r.coalescer.FlushAttempt(dispatch.AttemptID)
		sessionLocked := false
		if att.tracker.HasActiveWorkers() {
			att.cancelIsolation.Do(func() { r.isolateAndCloseSession(slot, sid) })
			sessionLocked = true
		}
		r.finalizeAttemptDurable(att, protocol.AttemptCancelled, map[string]any{
			"state":         string(protocol.AttemptCancelled),
			"stopReason":    string(promptResp.StopReason),
			"sessionLocked": sessionLocked,
			"errorCode":     "CANCELLED",
			"errorDetail":   "acp stopReason=cancelled",
		})
		return

	case acp.StopReasonRefusal, acp.StopReasonMaxTokens, acp.StopReasonMaxTurnRequests:
		r.coalescer.FlushAttempt(dispatch.AttemptID)
		r.finalizeAttemptDurable(att, protocol.AttemptFailed, map[string]any{
			"state":       string(protocol.AttemptFailed),
			"stopReason":  string(promptResp.StopReason),
			"errorCode":   "ABNORMAL_STOP_REASON",
			"errorDetail": fmt.Sprintf("agent stopped with %s", promptResp.StopReason),
		})
		return

	case acp.StopReasonEndTurn, "":
		// Proceed with explicit final delivery / swarm monitoring / normal completion checks below.

	default:
		r.coalescer.FlushAttempt(dispatch.AttemptID)
		r.finalizeAttemptDurable(att, protocol.AttemptFailed, map[string]any{
			"state":       string(protocol.AttemptFailed),
			"stopReason":  string(promptResp.StopReason),
			"errorCode":   "UNKNOWN_STOP_REASON",
			"errorDetail": fmt.Sprintf("unexpected stopReason %q", promptResp.StopReason),
		})
		return
	}

	att.mu.Lock()
	if att.cancelRequested || att.finalized || att.finalizing {
		att.mu.Unlock()
		return
	}
	att.promptAdjudicatedClean = att.inFlightPrompts == 0 && !att.leaseLost
	finalReq := att.finalRequested
	explicitDlvID := att.explicitFinalDeliveryID
	hasDelivery := att.hasDelivery
	att.mu.Unlock()

	// B2: If `orbit deliver --final` ran during the in-flight Prompt() AND the prompt ended cleanly (end_turn),
	// finalize now after Prompt() has released exclusive sessionOwner ownership.
	if finalReq {
		r.finalizeExplicitDelivery(att, slot, sid, explicitDlvID)
		return
	}

	// 6. Spike Boundary #1: Check if native Swarm workers are still active after end_turn
	if !isInternalRollover && att.tracker.HasActiveWorkers() {
		r.setAttemptState(att, protocol.AttemptSwarmMonitoring, map[string]any{
			"state":          string(protocol.AttemptSwarmMonitoring),
			"promptObserved": true,
			"activeWorkers":  att.tracker.ActiveWorkerNames(),
		})
		r.armSwarmIdleTimer(att, slot)
		// Stay alive keeping sessionOwner[sid] bound until explicit `orbit deliver --final`, cancel, Hub fencing, or swarm_idle_timeout!
		<-ctx.Done()
		att.mu.Lock()
		alreadyFinalSwarm := att.finalized
		att.mu.Unlock()
		if !alreadyFinalSwarm && r.checkAndMarkLeaseLost(att) {
			r.coalescer.FlushAttempt(dispatch.AttemptID)
			r.isolateAndCloseSessionIfOwnedByAttempt(dispatch.AttemptID, slot, sid)
			r.finalizeAttemptDurable(att, protocol.AttemptExpired, map[string]any{
				"state":                string(protocol.AttemptExpired),
				"sessionLocked":        true,
				"errorCode":            "LEASE_EXPIRED_DURING_EXECUTION",
				"errorDetail":          "Hub 已确认租约失效，已停止发起后续工作，请先核对现场",
				"executionDisposition": string(protocol.ExecutionPossiblyExecuted),
			})
		}
		return
	}

	// Normal single-turn end_turn completion (record Boundary #5 counters honestly)
	// Wait for any in-flight approval_ack outbox writes so approval_ack strictly precedes terminal state.
	att.ackPendingWG.Wait()
	r.coalescer.FlushAttempt(dispatch.AttemptID)
	_, _, rejCount, nonZeroCount := att.tracker.Stats()
	unresRej, unresNonZero := att.tracker.UnresolvedCounts()

	// Orbit infra auto-wrapup: for isolated Git worktree turns, automatically package and publish
	// a checkpoint delivery whenever files changed vs baseSHA — including follow-up edits made
	// AFTER an earlier mid-turn `orbit deliver`. Never treat worktree check failures as clean!
	autoDeliveryID := ""
	if autoDeliver {
		if hasPendingFinal, err := r.outbox.HasUnemittedFinalDelivery(ctx, dispatch.AttemptID); err == nil && hasPendingFinal {
			r.waitPendingDeliveryOrSettleLeaseLoss(ctx, att, slot, sid)
			return
		}
		att.mu.Lock()
		lastDeliveredFP := att.lastDeliveredFingerprint
		att.mu.Unlock()

		var (
			changed bool
			chkErr  error
		)
		if !hasDelivery {
			changed, chkErr = worktreeHasChanges(ctx, worktreePath, baseSHA, preTurn)
		} else {
			curFP, fpErr := worktreeStateFingerprint(ctx, worktreePath)
			if fpErr != nil {
				chkErr = fpErr
			} else {
				changed = (lastDeliveredFP == "" || curFP != lastDeliveredFP)
			}
		}
		if chkErr != nil {
			r.finalizeAttemptDurable(att, protocol.AttemptFailed, map[string]any{
				"state":                       string(protocol.AttemptFailed),
				"stopReason":                  string(acp.StopReasonEndTurn),
				"errorCode":                   "WORKTREE_CHECK_FAILED",
				"errorDetail":                 fmt.Sprintf("检查工作树状态失败: %v", chkErr),
				"rejectedToolCount":           rejCount,
				"nonZeroExitCount":            nonZeroCount,
				"unresolvedRejectedToolCount": unresRej,
				"unresolvedNonZeroExitCount":  unresNonZero,
			})
			return
		}
		if changed {
			termState := protocol.AttemptSucceeded
			termErrCode := ""
			termErrDetail := ""
			var finalPayload map[string]any
			if unresRej > 0 {
				termState = protocol.AttemptNeedsVerification
				termErrCode = "UNRESOLVED_TOOL_FAILURE"
				termErrDetail = "本轮存在未解决的工具审批拒绝，请人工核对后再决定是否续跑"
				finalPayload = map[string]any{
					"state":                       string(protocol.AttemptNeedsVerification),
					"stopReason":                  string(acp.StopReasonEndTurn),
					"completionSource":            string(protocol.CompletionPromptEndTurn),
					"promptObserved":              true,
					"sessionLocked":               true,
					"errorCode":                   termErrCode,
					"errorDetail":                 termErrDetail,
					"rejectedToolCount":           rejCount,
					"nonZeroExitCount":            nonZeroCount,
					"unresolvedRejectedToolCount": unresRej,
					"unresolvedNonZeroExitCount":  unresNonZero,
				}
			} else {
				finalPayload = map[string]any{
					"state":                       string(protocol.AttemptSucceeded),
					"stopReason":                  string(acp.StopReasonEndTurn),
					"completionSource":            string(protocol.CompletionPromptEndTurn),
					"promptObserved":              true,
					"rejectedToolCount":           rejCount,
					"nonZeroExitCount":            nonZeroCount,
					"unresolvedRejectedToolCount": unresRej,
					"unresolvedNonZeroExitCount":  unresNonZero,
				}
			}
			dlvID, pendingRetry, finalizedAtomically, dlvErr := r.autoDeliverWorktree(ctx, att, slot, sid, hasDelivery, termState, termErrCode, termErrDetail, finalPayload)
			if dlvErr != nil {
				r.finalizeAttemptDurable(att, protocol.AttemptFailed, map[string]any{
					"state":                       string(protocol.AttemptFailed),
					"stopReason":                  string(acp.StopReasonEndTurn),
					"errorCode":                   "AUTO_DELIVERY_FAILED",
					"errorDetail":                 fmt.Sprintf("自动打包工作树变更失败: %v", dlvErr),
					"rejectedToolCount":           rejCount,
					"nonZeroExitCount":            nonZeroCount,
					"unresolvedRejectedToolCount": unresRej,
					"unresolvedNonZeroExitCount":  unresNonZero,
				})
				return
			}
			if pendingRetry {
				// Transient network failure after checkpoint was durably saved to pending_deliveries:
				// wait for retryPendingDeliveries to publish the delivery FIRST and then emit the
				// persisted terminal state (succeeded OR needs_verification) atomically, or settle on lease loss.
				r.waitPendingDeliveryOrSettleLeaseLoss(ctx, att, slot, sid)
				return
			}
			if finalizedAtomically {
				return
			}
			autoDeliveryID = dlvID
		}
	}
	if unresRej > 0 {
		r.isolateAndCloseSession(slot, sid)
		nvPayload := map[string]any{
			"state":                       string(protocol.AttemptNeedsVerification),
			"stopReason":                  string(acp.StopReasonEndTurn),
			"completionSource":            string(protocol.CompletionPromptEndTurn),
			"promptObserved":              true,
			"sessionLocked":               true,
			"errorCode":                   "UNRESOLVED_TOOL_FAILURE",
			"errorDetail":                 "本轮存在未解决的工具审批拒绝，请人工核对后再决定是否续跑",
			"rejectedToolCount":           rejCount,
			"nonZeroExitCount":            nonZeroCount,
			"unresolvedRejectedToolCount": unresRej,
			"unresolvedNonZeroExitCount":  unresNonZero,
		}
		if autoDeliveryID != "" {
			nvPayload["deliveryId"] = autoDeliveryID
		}
		r.finalizeAttemptDurable(att, protocol.AttemptNeedsVerification, nvPayload)
		return
	}

	payload := map[string]any{
		"state":                       string(protocol.AttemptSucceeded),
		"stopReason":                  string(acp.StopReasonEndTurn),
		"completionSource":            string(protocol.CompletionPromptEndTurn),
		"promptObserved":              true,
		"rejectedToolCount":           rejCount,
		"nonZeroExitCount":            nonZeroCount,
		"unresolvedRejectedToolCount": unresRej,
		"unresolvedNonZeroExitCount":  unresNonZero,
	}
	if autoDeliveryID != "" {
		payload["deliveryId"] = autoDeliveryID
	}
	if !isInternalRollover && isInPlace {
		att.mu.Lock()
		bSnap := att.beforeFolderSnap
		wt := att.worktreePath
		overlap := att.concurrentInPlaceOverlap
		wroteOrExec := att.performedNonReadOnlyTool
		att.mu.Unlock()
		if !overlap || wroteOrExec {
			if afterSnap, snapErr := gitops.CaptureFolderSnapshot(wt); snapErr == nil {
				att.mu.Lock()
				overlap = att.concurrentInPlaceOverlap
				wroteOrExec = att.performedNonReadOnlyTool
				att.mu.Unlock()
				if !overlap || wroteOrExec {
					fc := gitops.DiffFolderSnapshots(bSnap, afterSnap)
					if len(fc.Files) > 0 {
						if overlap {
							fc.ConcurrentSharedDir = true
							fc.ConcurrentNotice = "共享目录存在并发运行，以下变更清单可能包含同期其他会话的修改"
						}
						payload["folderChanges"] = fc
					}
				}
			}
		}
	}
	r.finalizeAttemptDurable(att, protocol.AttemptSucceeded, payload)
}

func (r *Runner) armSwarmIdleTimer(att *attemptContext, slot *sessionSlot) {
	att.mu.Lock()
	defer att.mu.Unlock()
	if att.cancelRequested || att.finalized || att.finalizing || att.state != protocol.AttemptSwarmMonitoring {
		return
	}
	if att.swarmIdleTimer != nil {
		att.swarmIdleTimer.Stop()
	}
	timeout := att.swarmIdleTimeout
	att.swarmIdleTimer = time.AfterFunc(timeout, func() {
		r.onSwarmIdleTimeout(att, slot)
	})
}

func (r *Runner) resetSwarmIdleTimerIfMonitoring(att *attemptContext) {
	att.mu.Lock()
	if att.cancelRequested || att.finalized || att.finalizing || att.state != protocol.AttemptSwarmMonitoring || att.swarmIdleTimer == nil {
		att.mu.Unlock()
		return
	}
	att.swarmIdleTimer.Reset(att.swarmIdleTimeout)
	att.mu.Unlock()
}

func (r *Runner) onSwarmIdleTimeout(att *attemptContext, slot *sessionSlot) {
	att.mu.Lock()
	if att.cancelRequested || att.finalized || att.finalizing || att.state != protocol.AttemptSwarmMonitoring {
		att.mu.Unlock()
		return
	}
	sid := att.providerSessionID
	att.mu.Unlock()

	// Lock & close the session so future attempts NEVER silently reuse a timed-out swarm session and no worker leaks (S1)!
	r.isolateAndCloseSession(slot, sid)

	r.coalescer.FlushAttempt(att.dispatch.AttemptID)
	r.finalizeAttemptDurable(att, protocol.AttemptNeedsVerification, map[string]any{
		"state":            string(protocol.AttemptNeedsVerification),
		"completionSource": string(protocol.CompletionQuietTimeout),
		"sessionLocked":    true,
		"errorCode":        "SWARM_IDLE_TIMEOUT",
		"errorDetail":      "Swarm 静默超时未收到显式 h8o deliver --final，已保留全部尾帧并锁定旧会话，请人工核对时间线",
	})
}

// HandleCancel cancels an active attempt (including swarm_monitoring) via ACP session/cancel.
// B2: Waits briefly for in-flight Prompt() exit and isolates/closes old SID if prompt or swarm workers remain active.
// B10: Durably records cancelled attemptId (memory + Outbox SQLite) even when HandleCancel arrives before HandleDispatch!
func (r *Runner) HandleCancel(frame protocol.AttemptCancelFrame) {
	if frame.AttemptID != "" {
		_ = r.outbox.RecordCancelledAttempt(context.Background(), frame.AttemptID, frame.LeaseToken)
	}
	r.mu.Lock()
	if frame.AttemptID != "" {
		r.cancelledAttempts[frame.AttemptID] = true
	}
	att, ok := r.attempts[frame.AttemptID]
	r.mu.Unlock()
	if !ok {
		if frame.AttemptID != "" && frame.LeaseToken != "" {
			_, _ = r.enqueueOutbox(context.Background(), frame.AttemptID, frame.LeaseToken, protocol.OutboxFrameState, map[string]any{
				"state":       string(protocol.AttemptCancelled),
				"errorCode":   "CANCELLED",
				"errorDetail": "no live attempt on runner",
			})
		}
		return
	}

	if frame.LeaseToken != "" && att.dispatch.LeaseToken != frame.LeaseToken {
		return
	}
	r.stopAndFinalizeAttempt(att, protocol.AttemptCancelled, map[string]any{
		"state":       string(protocol.AttemptCancelled),
		"errorCode":   "CANCELLED",
		"errorDetail": "cancelled by hub",
	})
}

func isBenignCancelPromptErr(err error) bool {
	if err == nil {
		return true
	}
	if errors.Is(err, errPromptCancelGraceExpired) {
		return false
	}
	if errors.Is(err, context.Canceled) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "cancel") || strings.Contains(msg, "abort")
}

// Stop new work before sending session/cancel. Keep ownership until the prompt
// has returned its usage or the unsettled session has been isolated.
func (r *Runner) stopAndFinalizeAttempt(att *attemptContext, state protocol.AttemptState, payload map[string]any) {
	att.mu.Lock()
	if att.finalized || att.cancelRequested {
		att.mu.Unlock()
		return
	}
	sid := att.providerSessionID
	slot := att.slot
	pinnedDrv := att.driver
	cancelFn := att.cancelFn
	att.cancelRequested = true
	att.steeringQueue = nil
	promptSent := att.promptSent
	hasInFlight := promptSent && (att.inFlightPrompts > 0 || !att.promptReturned)
	promptDone := att.promptDoneCh
	if att.swarmIdleTimer != nil {
		att.swarmIdleTimer.Stop()
	}
	// Cancel any waiting approval channels
	for id, h := range att.pendingApprovals {
		close(h.ch)
		delete(att.pendingApprovals, id)
	}
	att.mu.Unlock()

	if cancelFn != nil {
		cancelFn()
	}
	if sid != "" && promptSent && (state == protocol.AttemptCancelled || hasInFlight) {
		drv := pinnedDrv
		if drv == nil && slot != nil {
			slot.mu.Lock()
			drv = slot.driver
			slot.mu.Unlock()
		}
		if drv == nil {
			drv, _ = r.driverForSession(att.dispatch.Adapter, sid)
		}
		if drv != nil {
			cctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			_ = drv.Cancel(cctx, sid)
			cancel()
		}
	}

	// Wait synchronously up to CancelSyncWait for an in-flight Prompt() to wind down cleanly.
	if sid != "" && hasInFlight {
		syncWait := r.cfg.CancelSyncWait
		if syncWait <= 0 {
			syncWait = 1200 * time.Millisecond
		}
		select {
		case <-promptDone:
		case <-time.After(syncWait):
		}
	}

	att.mu.Lock()
	stillRunning := sid != "" && (att.promptSent && (att.inFlightPrompts > 0 || !att.promptReturned))
	graceExpired := att.promptGraceExpired
	promptErrAfterWait := att.promptErr
	att.mu.Unlock()

	hasActiveWorkers := att.tracker.HasActiveWorkers()
	if graceExpired || hasActiveWorkers || (sid != "" && !stillRunning && !isBenignCancelPromptErr(promptErrAfterWait)) {
		att.cancelIsolation.Do(func() { r.isolateAndCloseSession(slot, sid) })
		payload["sessionLocked"] = true
		r.finalizeAttemptDurable(att, state, payload)
		return
	}

	if !stillRunning {
		payload["sessionLocked"] = false
		r.finalizeAttemptDurable(att, state, payload)
		return
	}

	// Background drain path: Prompt() is still winding down after CancelSyncWait.
	// Unlock UI & task state without killing the warm ACP session.
	drainingDone := make(chan struct{})
	if slot != nil {
		slot.mu.Lock()
		slot.drainingDone = drainingDone
		slot.drainingSID = sid
		slot.mu.Unlock()
	}
	r.mu.Lock()
	if r.drainingSIDs == nil {
		r.drainingSIDs = map[acp.SessionId]bool{}
	}
	r.drainingSIDs[sid] = true
	r.mu.Unlock()

	payload["sessionLocked"] = false
	r.finalizeAttemptDurable(att, state, payload)

	attemptID := att.dispatch.AttemptID
	leaseToken := att.dispatch.LeaseToken
	runDone := context.Background().Done()
	if r.runCtx != nil {
		runDone = r.runCtx.Done()
	}
	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		finishDrain := func() {
			if slot != nil {
				slot.mu.Lock()
				if slot.drainingDone == drainingDone {
					slot.drainingDone = nil
					slot.drainingSID = ""
				}
				slot.mu.Unlock()
			}
			r.mu.Lock()
			delete(r.drainingSIDs, sid)
			r.mu.Unlock()
			close(drainingDone)
		}

		select {
		case <-promptDone:
		case <-runDone:
			select {
			case <-promptDone:
			default:
				finishDrain()
				return
			}
		}

		att.mu.Lock()
		expired := att.promptGraceExpired
		pErr := att.promptErr
		att.mu.Unlock()
		broken := expired || att.tracker.HasActiveWorkers() || (pErr != nil && !isBenignCancelPromptErr(pErr))
		if broken {
			att.cancelIsolation.Do(func() { r.isolateAndCloseSession(slot, sid) })
			finishDrain()
			lockPayload := map[string]any{
				"sessionLocked":     true,
				"providerSessionId": string(sid),
			}
			if usage := att.cloneTokenUsage(); usage != nil {
				lockPayload["tokenUsage"] = usage
			}
			r.enqueueLateCancelEventDurable(attemptID, leaseToken, "evt_cancel_lock_"+attemptID, lockPayload)
			r.pruneFinalizedAttemptIfDrained(context.Background(), attemptID)
			return
		}

		if slot != nil {
			slot.mu.Lock()
			if slot.providerSessionID == sid && !slot.locked && slot.runtimeState == protocol.SessionLive {
				slot.lastActivityAt = time.Now()
			}
			r.syncSlotMetaLocked(slot)
			slot.mu.Unlock()
		}
		finishDrain()
		if usage := att.cloneTokenUsage(); usage != nil {
			r.enqueueLateCancelEventDurable(attemptID, leaseToken, "evt_cancel_usage_"+attemptID, map[string]any{
				"tokenUsage":        usage,
				"providerSessionId": string(sid),
			})
		}
		r.pruneFinalizedAttemptIfDrained(context.Background(), attemptID)
	}()
}

func (r *Runner) tryAcquireResources(ctx context.Context, att *attemptContext, required []string) (bool, string) {
	sorted := append([]string(nil), required...)
	sort.Strings(sorted)

	// Check dynamic probe first if configured
	if r.cfg.ResourceProbe != nil {
		probed := r.cfg.ResourceProbe(ctx)
		for _, name := range sorted {
			if st, ok := probed[name]; ok && st.State != "free" {
				reason := st.Reason
				if reason == "" {
					reason = fmt.Sprintf("等待资源 %s 就绪 (%s)", name, st.State)
				}
				return false, reason
			}
		}
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	for _, name := range sorted {
		if owner, busy := r.resourceLocks[name]; busy && owner != att.dispatch.AttemptID {
			return false, fmt.Sprintf("等待独占资源 %s（当前由 %s 占用）", name, owner)
		}
	}
	for _, name := range sorted {
		r.resourceLocks[name] = att.dispatch.AttemptID
	}
	att.mu.Lock()
	att.heldResources = sorted
	att.mu.Unlock()
	return true, ""
}

func (r *Runner) releaseAttemptResources(att *attemptContext) {
	att.mu.Lock()
	held := att.heldResources
	att.heldResources = nil
	att.mu.Unlock()
	if len(held) == 0 {
		return
	}
	r.mu.Lock()
	for _, name := range held {
		if r.resourceLocks[name] == att.dispatch.AttemptID {
			delete(r.resourceLocks, name)
		}
	}
	r.mu.Unlock()
}

func (r *Runner) setAttemptState(att *attemptContext, st protocol.AttemptState, payload map[string]any) {
	att.mu.Lock()
	if att.finalized {
		att.mu.Unlock()
		return
	}
	attemptID := att.dispatch.AttemptID
	leaseToken := att.dispatch.LeaseToken
	att.mu.Unlock()

	r.coalescer.FlushAttempt(attemptID)
	if _, err := r.enqueueOutbox(r.runCtx, attemptID, leaseToken, protocol.OutboxFrameState, payload); err != nil {
		return
	}

	att.mu.Lock()
	if !att.finalized {
		att.state = st
	}
	att.mu.Unlock()
}

// finalizeAttempt writes the terminal state frame to the local SQLite Outbox FIRST, and ONLY
// after durable persistence mutates att.finalized, releases resources, clears sessionOwner,
// and cancels the attempt context (B19).
func (r *Runner) waitPendingDeliveryOrSettleLeaseLoss(ctx context.Context, att *attemptContext, slot *sessionSlot, sid acp.SessionId) {
	r.wakeDeliveryRetry()
	<-ctx.Done()
	att.mu.Lock()
	alreadyFinal := att.finalized
	att.mu.Unlock()
	if !alreadyFinal && r.checkAndMarkLeaseLost(att) {
		r.coalescer.FlushAttempt(att.dispatch.AttemptID)
		r.isolateAndCloseSessionIfOwnedByAttempt(att.dispatch.AttemptID, slot, sid)
		r.finalizeAttemptDurable(att, protocol.AttemptExpired, map[string]any{
			"state":                string(protocol.AttemptExpired),
			"sessionLocked":        true,
			"errorCode":            "LEASE_EXPIRED_DURING_EXECUTION",
			"errorDetail":          "Hub 已确认租约失效，已停止发起后续工作，请先核对现场",
			"executionDisposition": string(protocol.ExecutionPossiblyExecuted),
		})
	}
}

func (r *Runner) finalizeAttempt(att *attemptContext, terminalState protocol.AttemptState, payload map[string]any) error {
	r.waitInFlightSteering(att)
	att.mu.Lock()
	if att.finalized {
		att.mu.Unlock()
		return nil
	}
	if att.finalizing {
		att.mu.Unlock()
		return errors.New("attempt finalization currently in progress")
	}
	if att.cancelRequested && terminalState == protocol.AttemptSucceeded {
		att.mu.Unlock()
		return nil
	}
	att.finalizing = true
	payload = maps.Clone(payload)
	if payload == nil {
		payload = map[string]any{"state": string(terminalState)}
	}
	attemptID := att.dispatch.AttemptID
	leaseToken := att.dispatch.LeaseToken
	sessionTitle := att.sessionTitle
	sessionTitleAt := att.sessionTitleAt
	provSID := att.providerSessionID
	isInternalRollover := att.dispatch.TriggerKind.IsInternalRollover()
	// A newly prepared checkout is not the previous provider session's CWD.
	if att.providerSessionID == "" && switchingSessionDirectory(att.dispatch, att.worktreePath) {
		delete(payload, "worktreePath")
		delete(payload, "baseSha")
	}
	promptNeverSent := !att.promptSent && !att.receivedOutputFrame && !att.hasDelivery
	att.mu.Unlock()

	if !isInternalRollover && terminalState == protocol.AttemptSucceeded && sessionTitle != "" {
		payload["sessionTitle"] = sessionTitle
		if sessionTitleAt > 0 {
			payload["sessionTitleAt"] = sessionTitleAt
		}
		if provSID != "" && payload["providerSessionId"] == nil {
			payload["providerSessionId"] = string(provSID)
		}
	}

	if payload["tokenUsage"] == nil {
		if usage := att.cloneTokenUsage(); usage != nil {
			payload["tokenUsage"] = usage
		}
	}
	if promptNeverSent && (terminalState == protocol.AttemptFailed || terminalState == protocol.AttemptCancelled) {
		payload["promptNotDelivered"] = true
	}

	r.coalescer.FlushAttempt(attemptID)
	item, err := r.enqueueOutbox(context.Background(), attemptID, leaseToken, protocol.OutboxFrameState, payload)
	if err != nil {
		att.mu.Lock()
		att.finalizing = false
		att.mu.Unlock()
		return err
	}
	if item.OutboxSeq == 0 {
		committed, tErr := r.outbox.TerminalState(context.Background(), attemptID)
		if tErr != nil || committed == "" {
			att.mu.Lock()
			att.finalizing = false
			att.mu.Unlock()
			if tErr != nil {
				return tErr
			}
			return errors.New("outbox terminal state missing after suppressed state frame")
		}
		r.completeInMemoryFinalize(att, committed)
		return nil
	}

	r.completeInMemoryFinalize(att, terminalState)
	return nil
}

// finalizeAttemptDurable retries persisting the terminal state to the local Outbox SQLite
// until durable persistence succeeds (or the Runner itself shuts down), ensuring a transient
// Outbox write error NEVER drops terminal state or leaks resources/heartbeat leases (B19).
func (r *Runner) finalizeAttemptDurable(att *attemptContext, terminalState protocol.AttemptState, payload map[string]any) {
	backoff := 100 * time.Millisecond
	for {
		if err := r.finalizeAttempt(att, terminalState, payload); err == nil {
			return
		}
		select {
		case <-r.runCtx.Done():
			return
		case <-time.After(backoff):
			if backoff < 500*time.Millisecond {
				backoff *= 2
			}
		}
	}
}

func (r *Runner) completeInMemoryFinalize(att *attemptContext, terminalState protocol.AttemptState) {
	att.mu.Lock()
	if att.finalized {
		att.mu.Unlock()
		return
	}
	att.finalized = true
	att.finalizing = false
	att.state = terminalState
	if att.swarmIdleTimer != nil {
		att.swarmIdleTimer.Stop()
	}
	sid := att.providerSessionID
	attemptID := att.dispatch.AttemptID
	cancelFn := att.cancelFn
	att.mu.Unlock()

	r.releaseWorkerReservation(att)
	r.releaseAttemptResources(att)

	r.mu.Lock()
	if sid != "" && r.sessionOwner[sid] == attemptID {
		delete(r.sessionOwner, sid)
	}
	r.mu.Unlock()

	if cancelFn != nil {
		cancelFn()
	}
	r.sweepRetiredDrivers()

	if r.quotaCollector != nil && r.runCtx != nil && r.runCtx.Err() == nil {
		adp := att.dispatch.Adapter
		if slices.Contains(protocol.Phase1ImplementedSessionAdapters, adp) {
			r.quotaRefreshMu.Lock()
			now := time.Now()
			shouldRefresh := now.Sub(r.lastPostQuotaByAdapter[adp]) >= 30*time.Second
			if shouldRefresh {
				r.lastPostQuotaByAdapter[adp] = now
			}
			r.quotaRefreshMu.Unlock()
			if shouldRefresh {
				r.wg.Add(1)
				go func(target protocol.Adapter) {
					defer r.wg.Done()
					qctx, qcancel := context.WithTimeout(r.runCtx, 20*time.Second)
					defer qcancel()
					r.refreshAndReportAdapterQuota(qctx, target, true)
				}(adp)
			}
		}
	}
}

// HandleBoardMessage queues a Hub board.message @mention into an active swarm_monitoring attempt
// and drains messages serially in #seq order (deduped by messageId, NEVER dropping a second message!) (B16 & B2).
func (r *Runner) HandleBoardMessage(frame protocol.BoardMessageDispatchFrame) {
	r.mu.Lock()
	att := r.attempts[frame.AttemptID]
	r.mu.Unlock()
	if att == nil {
		return
	}

	att.mu.Lock()
	if att.cancelRequested || att.finalized || att.finalizing || att.state != protocol.AttemptSwarmMonitoring || att.providerSessionID == "" || att.slot == nil {
		att.mu.Unlock()
		return
	}
	if frame.MessageID != "" {
		if att.boardDelivered[frame.MessageID] || att.boardQueuedIDs[frame.MessageID] {
			att.mu.Unlock()
			return
		}
		att.boardQueuedIDs[frame.MessageID] = true
	}
	att.boardQueue = append(att.boardQueue, frame)
	if att.boardDraining {
		att.mu.Unlock()
		return
	}
	att.boardDraining = true
	att.mu.Unlock()

	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		r.drainBoardMessages(att)
	}()
}

func (r *Runner) drainBoardMessages(att *attemptContext) {
	for {
		if r.checkAndMarkLeaseLost(att) {
			att.mu.Lock()
			att.boardDraining = false
			att.mu.Unlock()
			return
		}
		att.mu.Lock()
		if att.cancelRequested || att.finalized || att.finalizing || att.state != protocol.AttemptSwarmMonitoring || len(att.boardQueue) == 0 {
			att.boardDraining = false
			att.mu.Unlock()
			return
		}
		frame := att.boardQueue[0]
		att.boardQueue = att.boardQueue[1:]
		sid := att.providerSessionID
		slot := att.slot
		leaseToken := att.dispatch.LeaseToken
		attemptID := att.dispatch.AttemptID
		att.mu.Unlock()

		// Wait cleanly if another prompt currently holds slot.inFlightPrompt instead of dropping the message.
		acquired := false
		for !acquired {
			if r.runCtx.Err() != nil {
				att.mu.Lock()
				att.boardDraining = false
				att.mu.Unlock()
				return
			}
			att.mu.Lock()
			if att.cancelRequested || att.finalized || att.finalizing || att.state != protocol.AttemptSwarmMonitoring {
				att.boardDraining = false
				att.mu.Unlock()
				return
			}
			att.mu.Unlock()

			slot.mu.Lock()
			if slot.locked || slot.providerSessionID != sid {
				slot.mu.Unlock()
				att.mu.Lock()
				att.boardDraining = false
				att.mu.Unlock()
				return
			}
			if !slot.inFlightPrompt {
				slot.inFlightPrompt = true
				slot.promptOwnerAttemptID = attemptID
				slot.lastOwnerAttemptID = attemptID
				att.mu.Lock()
				att.promptDoneCh = make(chan struct{})
				att.inFlightPrompts++
				att.promptReturned = false
				att.promptAdjudicatedClean = false
				att.mu.Unlock()
				acquired = true
			}
			slot.mu.Unlock()
			if !acquired {
				att.mu.Lock()
				actxWait := att.attemptCtx
				att.mu.Unlock()
				if actxWait == nil {
					actxWait = r.runCtx
				}
				select {
				case <-actxWait.Done():
					att.mu.Lock()
					att.boardDraining = false
					att.mu.Unlock()
					return
				case <-r.runCtx.Done():
					att.mu.Lock()
					att.boardDraining = false
					att.mu.Unlock()
					return
				case <-time.After(30 * time.Millisecond):
				}
			}
		}

		if r.checkAndMarkLeaseLost(att) {
			slot.mu.Lock()
			if slot.promptOwnerAttemptID == attemptID {
				slot.inFlightPrompt = false
				slot.promptOwnerAttemptID = ""
			}
			r.syncSlotMetaLocked(slot)
			slot.mu.Unlock()
			att.mu.Lock()
			att.finishPromptLocked(nil)
			att.boardDraining = false
			att.mu.Unlock()
			return
		}

		att.mu.Lock()
		baseCtx := att.attemptCtx
		att.mu.Unlock()
		if baseCtx == nil {
			baseCtx = r.runCtx
		}
		msgText := fmt.Sprintf("[Board Message #%d from %s targeting @%s]\n%s", frame.Seq, frame.AuthorName, frame.TargetMention, frame.Body)
		pctx, cancel := context.WithTimeout(baseCtx, 2*time.Minute)
		var resp acp.PromptResponse
		var err error
		att.mu.Lock()
		drv := att.driver
		att.mu.Unlock()
		if drv == nil {
			slot.mu.Lock()
			drv = slot.driver
			slot.mu.Unlock()
		}
		if drv == nil {
			drv, err = r.driverForSession(att.dispatch.Adapter, sid)
		}
		att.mu.Lock()
		canPrompt := !att.cancelRequested && !att.finalized && !att.finalizing && !att.leaseLost
		att.mu.Unlock()
		if canPrompt && err == nil && drv != nil {
			resp, err = drv.Prompt(pctx, sid, msgText)
			r.recordPromptUsage(att, resp.Usage)
		}
		cancel()

		slot.mu.Lock()
		if slot.promptOwnerAttemptID == attemptID {
			slot.inFlightPrompt = false
			slot.promptOwnerAttemptID = ""
		}
		slot.lastActivityAt = time.Now()
		r.syncSlotMetaLocked(slot)
		slot.mu.Unlock()

		att.mu.Lock()
		att.finishPromptLocked(err)
		expired := att.promptGraceExpired
		finalReq := att.finalRequested
		explicitDlvID := att.explicitFinalDeliveryID
		alreadyFinal := att.finalized
		att.mu.Unlock()

		// A board prompt can hit its own deadline without a Hub cancel.
		if expired && !alreadyFinal {
			att.cancelIsolation.Do(func() { r.isolateAndCloseSession(slot, sid) })
		}
		cleanTurn := canPrompt && err == nil && (resp.StopReason == acp.StopReasonEndTurn || resp.StopReason == "")
		if cleanTurn {
			att.mu.Lock()
			att.promptAdjudicatedClean = att.inFlightPrompts == 0 && !att.cancelRequested && !att.finalizing && !att.finalized && !att.leaseLost
			finalReq = att.finalRequested
			explicitDlvID = att.explicitFinalDeliveryID
			alreadyFinal = att.finalized
			if frame.MessageID != "" {
				att.boardDelivered[frame.MessageID] = true
				delete(att.boardQueuedIDs, frame.MessageID)
			}
			att.mu.Unlock()
			r.resetSwarmIdleTimerIfMonitoring(att)
			// B16: Advance cursor honestly — native swarm board messages are delivered into the
			// coordinator ACP session, so advance the coordinator cursor rather than fabricating
			// private target-worker consumption without evidence.
			ackMember := "coordinator"
			if strings.EqualFold(strings.TrimPrefix(strings.TrimSpace(frame.TargetMention), "@"), "coordinator") {
				ackMember = "coordinator"
			}
			_, _ = r.enqueueOutbox(r.runCtx, frame.AttemptID, leaseToken, protocol.OutboxFrameBoardAck, map[string]any{
				"messageId":  frame.MessageID,
				"memberName": ackMember,
				"seq":        frame.Seq,
			})
		} else {
			att.mu.Lock()
			att.promptAdjudicatedClean = false
			if frame.MessageID != "" {
				delete(att.boardQueuedIDs, frame.MessageID)
			}
			att.mu.Unlock()
		}

		// B2: If `orbit deliver --final` executed during this board prompt and prompt ended cleanly,
		// finalize NOW after releasing slot.inFlightPrompt so SID is never reused early!
		if finalReq && !alreadyFinal && cleanTurn {
			att.ackPendingWG.Wait()
			r.coalescer.FlushAttempt(attemptID)
			activeWorkers := att.tracker.ActiveWorkerCount()
			sessionLocked := false
			if activeWorkers > 0 {
				r.isolateAndCloseSessionIfOwnedByAttempt(attemptID, slot, sid)
				sessionLocked = true
			}
			_, _, rejCount, nonZeroCount := att.tracker.Stats()
			unresRej, unresNonZero := att.tracker.UnresolvedCounts()
			r.finalizeAttemptDurable(att, protocol.AttemptSucceeded, map[string]any{
				"state":                       string(protocol.AttemptSucceeded),
				"stopReason":                  string(acp.StopReasonEndTurn),
				"completionSource":            string(protocol.CompletionExplicitDeliver),
				"deliveryId":                  explicitDlvID,
				"sessionLocked":               sessionLocked,
				"rejectedToolCount":           rejCount,
				"nonZeroExitCount":            nonZeroCount,
				"unresolvedRejectedToolCount": unresRej,
				"unresolvedNonZeroExitCount":  unresNonZero,
			})
		}
	}
}

func (r *Runner) pruneFinalizedAttemptIfDrained(ctx context.Context, attemptID string) {
	r.mu.Lock()
	att, ok := r.attempts[attemptID]
	r.mu.Unlock()
	if !ok {
		return
	}
	att.mu.Lock()
	finalized := att.finalized
	att.mu.Unlock()
	if !finalized {
		return
	}
	select {
	case <-att.doneCh:
	default:
		return
	}
	hasUnacked, err1 := r.outbox.HasUnackedItems(ctx, attemptID)
	hasUnemitted, err2 := r.outbox.HasUnemittedDeliveriesForAttempt(ctx, attemptID)
	if err1 == nil && err2 == nil && !hasUnacked && !hasUnemitted {
		r.mu.Lock()
		if cur, exists := r.attempts[attemptID]; exists && cur == att {
			delete(r.attempts, attemptID)
		}
		r.mu.Unlock()
		r.outboxTracker.dropAttempt(attemptID)
	}
}

func (r *Runner) enqueueLateCancelEventDurable(attemptID, leaseToken, eventID string, subPayload map[string]any) {
	framePayload := map[string]any{
		"kind":       string(protocol.EventAttemptStateChanged),
		"visibility": string(protocol.VisibilityAudit),
		"actorKind":  string(protocol.ActorSystem),
		"actorId":    "runner",
		"payload":    subPayload,
	}
	backoff := 50 * time.Millisecond
	for i := 0; i < 6; i++ {
		if _, _, err := r.outbox.EnqueueIdempotent(context.Background(), attemptID, leaseToken, eventID, protocol.OutboxFrameEvents, framePayload); err == nil {
			r.wakeOutboxPump()
			return
		}
		if r.runCtx != nil && r.runCtx.Err() != nil {
			return
		}
		time.Sleep(backoff)
		if backoff < 250*time.Millisecond {
			backoff *= 2
		}
	}
}
