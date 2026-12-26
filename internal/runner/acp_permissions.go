package runner

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	acp "github.com/coder/acp-go-sdk"
	"github.com/oklog/ulid/v2"
	"path/filepath"
	"strings"
	"time"
)

// handleSessionUpdate is the persistent session-level ACP SessionUpdate callback (Boundary #1).
// Never unbinds when Prompt() returns so unsolicited Swarm tail frames keep attributing to the owning Attempt.
func (r *Runner) handleSessionUpdate(ctx context.Context, note acp.SessionNotification) error {
	r.mu.Lock()
	draining := r.drainingSIDs[note.SessionId]
	attemptID := r.sessionOwner[note.SessionId]
	att := r.attempts[attemptID]
	if draining {
		r.mu.Unlock()
		return nil
	}
	if att == nil {
		var idleTarget sessionTitleTarget
		var idleTitle string
		if note.Update.AvailableCommandsUpdate != nil {
			if r.pendingCommands == nil {
				r.pendingCommands = map[acp.SessionId][]acp.AvailableCommand{}
			}
			r.pendingCommands[note.SessionId] = append([]acp.AvailableCommand(nil), note.Update.AvailableCommandsUpdate.AvailableCommands...)
		}
		if note.Update.SessionInfoUpdate != nil {
			if rawTitle, ok := note.Update.SessionInfoUpdate.Title.Value(); ok {
				if clean := protocol.SanitizeAgentSessionTitle(rawTitle); clean != "" {
					if target, bound := r.sessionTask[note.SessionId]; bound && target.TaskID != "" {
						idleTarget = target
						idleTitle = clean
					} else {
						if r.pendingTitles == nil {
							r.pendingTitles = map[acp.SessionId]string{}
						}
						r.pendingTitles[note.SessionId] = clean
					}
				}
			}
		}
		r.mu.Unlock()
		if idleTitle != "" && idleTarget.TaskID != "" {
			r.reportSessionTitle(note.SessionId, idleTitle, nil)
		}
		return nil
	}
	r.mu.Unlock()

	att.mu.Lock()
	if att.finalized {
		att.mu.Unlock()
		return nil
	}
	leaseToken := att.dispatch.LeaseToken
	unsolicited := att.promptReturned
	att.mu.Unlock()

	r.resetSwarmIdleTimerIfMonitoring(att)
	r.flushPendingSteeringOnFirstUpdate(att)

	u := note.Update
	switch {
	case u.UserMessageChunk != nil:
		// Suppress echoed steering/hook user_message_chunk frames so injected user text
		// does not render twice alongside Orbit's canonical attempt.input_injected event.
		return nil

	case u.AgentMessageChunk != nil:
		att.mu.Lock()
		att.receivedOutputFrame = true
		att.mu.Unlock()
		if u.AgentMessageChunk.Content.Text != nil {
			r.coalescer.Append(attemptID, leaseToken, protocol.EventACPMessageBatch, u.AgentMessageChunk.Content.Text.Text, messageChunkMeta(u.AgentMessageChunk, unsolicited))
		}

	case u.AgentThoughtChunk != nil:
		att.mu.Lock()
		att.receivedOutputFrame = true
		att.mu.Unlock()
		if u.AgentThoughtChunk.Content.Text != nil {
			r.coalescer.Append(attemptID, leaseToken, protocol.EventACPThoughtBatch, u.AgentThoughtChunk.Content.Text.Text, ChunkMeta{Unsolicited: unsolicited})
		}

	case u.ToolCall != nil:
		att.mu.Lock()
		att.receivedOutputFrame = true
		att.mu.Unlock()
		// B15: Flush any buffered thought/message chunks strictly BEFORE tool call events!
		r.coalescer.FlushAttempt(attemptID)
		proj := att.tracker.ObserveToolCall(u.ToolCall)
		name := ""
		if u.ToolCall.Name != nil {
			name = *u.ToolCall.Name
		}
		if !isTrackedOrbitBuiltinMCPTool(att, u.ToolCall.ToolCallId) && isNonReadOnlyToolCall(u.ToolCall.Kind, name, u.ToolCall.Title) {
			att.markNonReadOnlyTool()
		}
		evPayload := map[string]any{
			"toolCallId":  string(u.ToolCall.ToolCallId),
			"name":        name,
			"title":       u.ToolCall.Title,
			"status":      string(u.ToolCall.Status),
			"unsolicited": unsolicited,
		}
		if wn := att.tracker.WorkerNameForToolCall(string(u.ToolCall.ToolCallId)); wn != "" {
			evPayload["workerName"] = wn
		}
		_, _ = r.enqueueOutbox(r.runCtx, attemptID, leaseToken, protocol.OutboxFrameEvents, map[string]any{
			"kind":       string(protocol.EventACPToolCall),
			"visibility": string(protocol.VisibilityRawACP),
			"actorKind":  string(protocol.ActorAgent),
			"actorId":    string(att.dispatch.Adapter),
			"payload":    evPayload,
		})
		r.emitSwarmProjections(attemptID, leaseToken, proj)

	case u.ToolCallUpdate != nil:
		att.mu.Lock()
		att.receivedOutputFrame = true
		att.mu.Unlock()
		r.coalescer.FlushAttempt(attemptID)
		proj := att.tracker.ObserveToolCallUpdate(u.ToolCallUpdate)
		evPayload := map[string]any{
			"toolCallId":  string(u.ToolCallUpdate.ToolCallId),
			"unsolicited": unsolicited,
		}
		var updKind acp.ToolKind
		var updName, updTitle string
		if v, ok := u.ToolCallUpdate.Kind.Value(); ok {
			updKind = v
		}
		if v, ok := u.ToolCallUpdate.Name.Value(); ok {
			updName = v
			evPayload["name"] = v
		}
		if v, ok := u.ToolCallUpdate.Title.Value(); ok {
			updTitle = v
			evPayload["title"] = v
		}
		if updKind != "" || updName != "" || updTitle != "" {
			if !isTrackedOrbitBuiltinMCPTool(att, u.ToolCallUpdate.ToolCallId) && isNonReadOnlyToolCall(updKind, updName, updTitle) {
				att.markNonReadOnlyTool()
			}
		}
		if v, ok := u.ToolCallUpdate.Status.Value(); ok {
			evPayload["status"] = string(v)
		}
		if wn := att.tracker.WorkerNameForToolCall(string(u.ToolCallUpdate.ToolCallId)); wn != "" {
			evPayload["workerName"] = wn
		}
		_, _ = r.enqueueOutbox(r.runCtx, attemptID, leaseToken, protocol.OutboxFrameEvents, map[string]any{
			"kind":       string(protocol.EventACPToolCall),
			"visibility": string(protocol.VisibilityRawACP),
			"actorKind":  string(protocol.ActorAgent),
			"actorId":    string(att.dispatch.Adapter),
			"payload":    evPayload,
		})
		r.emitSwarmProjections(attemptID, leaseToken, proj)

	case u.CurrentModeUpdate != nil:
		newMode := strings.TrimSpace(string(u.CurrentModeUpdate.CurrentModeId))
		att.mu.Lock()
		newMode = agyPresentedMode(att.driver, att.dispatch.DesiredConfig["mode"], newMode)
		att.appliedMode = newMode
		slot := att.slot
		att.mu.Unlock()
		if slot != nil {
			slot.mu.Lock()
			slot.appliedMode = newMode
			if slot.sessionModes != nil {
				slot.sessionModes.CurrentModeId = u.CurrentModeUpdate.CurrentModeId
			}
			slot.mu.Unlock()
		}

	case u.ConfigOptionUpdate != nil:
		newMode := currentSessionMode(u.ConfigOptionUpdate.ConfigOptions, nil)
		att.mu.Lock()
		newMode = agyPresentedMode(att.driver, att.dispatch.DesiredConfig["mode"], newMode)
		slot := att.slot
		att.mu.Unlock()
		effectiveMode := newMode
		if slot != nil {
			slot.mu.Lock()
			slot.sessionOpts = u.ConfigOptionUpdate.ConfigOptions
			if effectiveMode == "" && slot.sessionModes != nil && strings.TrimSpace(string(slot.sessionModes.CurrentModeId)) != "" {
				effectiveMode = strings.TrimSpace(string(slot.sessionModes.CurrentModeId))
			}
			slot.appliedMode = effectiveMode
			slot.mu.Unlock()
		}
		att.mu.Lock()
		att.appliedMode = effectiveMode
		att.mu.Unlock()

	case u.UsageUpdate != nil:
		att.mu.Lock()
		att.usageUpdated = true
		att.receivedOutputFrame = true
		att.mu.Unlock()
		r.mu.Lock()
		if r.usageBySession == nil {
			r.usageBySession = map[acp.SessionId]int64{}
		}
		r.usageBySession[note.SessionId] = u.UsageUpdate.Used
		r.mu.Unlock()
		r.coalescer.FlushAttempt(attemptID)
		kind := protocol.EventACPUsage
		if unsolicited {
			kind = protocol.EventACPUnsolicitedUpdate
		}
		_, _ = r.enqueueOutbox(r.runCtx, attemptID, leaseToken, protocol.OutboxFrameEvents, map[string]any{
			"kind":       string(kind),
			"visibility": string(protocol.VisibilityRawACP),
			"actorKind":  string(protocol.ActorAgent),
			"actorId":    string(att.dispatch.Adapter),
			"payload": map[string]any{
				"used":        u.UsageUpdate.Used,
				"size":        u.UsageUpdate.Size,
				"unsolicited": unsolicited,
			},
		})
	case u.AvailableCommandsUpdate != nil:
		att.commandsMu.Lock()
		att.liveCommandsSeen = true
		r.emitCommandsUpdateLocked(attemptID, leaseToken, att.dispatch.Adapter, u.AvailableCommandsUpdate.AvailableCommands)
		att.commandsMu.Unlock()

	case u.SessionInfoUpdate != nil:
		if rawTitle, ok := u.SessionInfoUpdate.Title.Value(); ok {
			r.reportSessionTitle(note.SessionId, rawTitle, att)
		}
	}
	return nil
}

func (r *Runner) reportSessionTitle(sid acp.SessionId, rawTitle string, att *attemptContext) (string, int64) {
	title := protocol.SanitizeAgentSessionTitle(rawTitle)
	if title == "" {
		return "", 0
	}
	var (
		target sessionTitleTarget
		slot   *sessionSlot
	)
	r.mu.Lock()
	target = r.sessionTask[sid]
	if target.WBSessionID != "" {
		slot = r.sessions[target.WBSessionID]
	}
	r.mu.Unlock()

	if att != nil {
		att.mu.Lock()
		if att.dispatch.TriggerKind.IsInternalRollover() {
			att.mu.Unlock()
			return "", 0
		}
		if target.TaskID == "" {
			target = sessionTitleTarget{
				TaskID:      att.dispatch.TaskID,
				WBSessionID: att.dispatch.WBSessionID,
				Adapter:     att.dispatch.Adapter,
			}
		}
		if slot == nil {
			slot = att.slot
		}
		att.mu.Unlock()
	}
	if target.TaskID == "" {
		return "", 0
	}

	var observedAt int64
	needSend := true
	if slot != nil {
		slot.mu.Lock()
		if slot.lastTitle == title && slot.lastTitleAt > 0 {
			observedAt = slot.lastTitleAt
		} else {
			now := time.Now().UnixMilli()
			if now <= slot.lastTitleAt {
				now = slot.lastTitleAt + 1
			}
			observedAt = now
			slot.lastTitle = title
			slot.lastTitleAt = observedAt
		}
		needSend = slot.lastReportedTitle != title
		slot.mu.Unlock()
	} else {
		observedAt = time.Now().UnixMilli()
	}

	if att != nil {
		att.mu.Lock()
		if observedAt >= att.sessionTitleAt {
			att.sessionTitle = title
			att.sessionTitleAt = observedAt
		}
		att.mu.Unlock()
	}

	if needSend {
		if err := r.sendSessionTitle(target, string(sid), title, observedAt); err == nil && slot != nil {
			slot.mu.Lock()
			if slot.lastTitle == title {
				slot.lastReportedTitle = title
			}
			slot.mu.Unlock()
		}
	}
	return title, observedAt
}

func (r *Runner) emitCommandsUpdateLocked(attemptID, leaseToken string, adapter protocol.Adapter, raw []acp.AvailableCommand) {
	r.coalescer.FlushAttempt(attemptID)
	commands := ensureAdapterSlashCommands(adapter, agentSlashCommands(raw))
	_, _ = r.enqueueOutbox(r.runCtx, attemptID, leaseToken, protocol.OutboxFrameEvents, map[string]any{
		"kind": string(protocol.EventACPCommandsUpdate), "visibility": string(protocol.VisibilityRawACP),
		"actorKind": string(protocol.ActorAgent), "actorId": string(adapter),
		"payload": map[string]any{"commands": commands},
	})
}

func (r *Runner) emitSwarmProjections(attemptID, leaseToken string, proj SwarmProjection) {
	for _, m := range proj.Members {
		_, _ = r.enqueueOutbox(r.runCtx, attemptID, leaseToken, protocol.OutboxFrameBoardMember, m)
	}
	for _, msg := range proj.Messages {
		_, _ = r.enqueueOutbox(r.runCtx, attemptID, leaseToken, protocol.OutboxFrameBoardMessage, msg)
	}
}

// handlePermissionRequest implements Spike Boundary #4:
// - Safe worktree actions -> auto-allow + audit event.
// - Sensitive actions -> approval_request via Outbox, preserving resume_state across multi-concurrent approvals.
func (r *Runner) handlePermissionRequest(ctx context.Context, req acp.RequestPermissionRequest) (acp.RequestPermissionResponse, error) {
	r.mu.Lock()
	attemptID := r.sessionOwner[req.SessionId]
	att := r.attempts[attemptID]
	r.mu.Unlock()
	if att == nil || r.checkAndMarkLeaseLost(att) {
		return acp.RequestPermissionResponse{Outcome: acp.NewRequestPermissionOutcomeCancelled()}, nil
	}

	att.mu.Lock()
	if att.cancelRequested || att.finalized || att.finalizing {
		att.mu.Unlock()
		return acp.RequestPermissionResponse{Outcome: acp.NewRequestPermissionOutcomeCancelled()}, nil
	}
	attemptCtx := att.attemptCtx
	if attemptCtx == nil {
		attemptCtx = r.runCtx
	}
	if attemptCtx == nil {
		attemptCtx = context.Background()
	}
	att.receivedOutputFrame = true
	worktreePath := att.worktreePath
	explicitFull := att.dispatch.ExplicitFullPermission
	appliedMode := att.appliedMode
	leaseToken := att.dispatch.LeaseToken
	baseSHA := att.baseSHA
	slot := att.slot
	isInternalRollover := att.dispatch.TriggerKind.IsInternalRollover()
	cancelFn := att.cancelFn
	if isInternalRollover {
		att.rolloverPermDenied = true
	}
	att.mu.Unlock()

	// P1 #8: Hidden internal rollover turns (:seal / :renew) must NEVER invoke tools requiring permission,
	// NEVER auto-allow writes, and NEVER emit OutboxFrameApprovalRequest / user inbox cards.
	if isInternalRollover {
		r.coalescer.FlushAttempt(attemptID)
		_, _ = r.enqueueOutbox(r.runCtx, attemptID, leaseToken, protocol.OutboxFrameEvents, map[string]any{
			"kind":       string(protocol.EventApprovalConsumed),
			"visibility": string(protocol.VisibilityAudit),
			"actorKind":  string(protocol.ActorRunner),
			"actorId":    r.cfg.MachineID,
			"payload": map[string]any{
				"rolloverPermissionDenied": true,
				"toolCallId":               string(req.ToolCall.ToolCallId),
			},
		})
		if cancelFn != nil {
			cancelFn()
		}
		return acp.RequestPermissionResponse{
			Outcome: acp.NewRequestPermissionOutcomeCancelled(),
		}, nil
	}

	orbitMCPServerName, hasOrbitMCP := activeOrbitMCPServerForSlot(slot)
	matchedOrbitMCPTool := ""
	if hasOrbitMCP {
		tracked := trackedMCPForToolCall(att.tracker, req.ToolCall.ToolCallId)
		if toolName, ok := matchOrbitBuiltinMCPTool(req, orbitMCPServerName, tracked); ok {
			matchedOrbitMCPTool = toolName
		}
	}

	// P0: Auto-approve ONLY when the current turn was explicitly authorized with ExplicitFullPermission
	// AND the mode that actually took effect on the ACP session is a full-bypass mode (never inherited
	// from old turns or downgraded from full -> auto by the bridge).
	policyMode := ""
	if explicitFull && protocol.IsFullBypassMode(appliedMode) {
		policyMode = appliedMode
	}

	autoOpt, allow := r.cfg.PermissionPolicy(worktreePath, policyMode, req)
	orbitMCPTool := ""
	if (!allow || autoOpt == "") && matchedOrbitMCPTool != "" {
		if isReadOnlyOrbitMCPTool(matchedOrbitMCPTool) || !isReadOnlySessionMode(appliedMode) {
			if optID, found := selectAllowPermissionOption(req.Options); found {
				autoOpt = optID
				allow = true
				orbitMCPTool = matchedOrbitMCPTool
			}
		}
	}

	if allow && autoOpt != "" {
		if matchedOrbitMCPTool == "" && isNonReadOnlyPermissionRequest(req) {
			att.markNonReadOnlyTool()
		}
		r.coalescer.FlushAttempt(attemptID)
		auditPayload := map[string]any{
			"policyAutoAllowed": true,
			"optionId":          autoOpt,
			"toolCallId":        string(req.ToolCall.ToolCallId),
		}
		if orbitMCPTool != "" {
			auditPayload["orbitBuiltinMcpTool"] = orbitMCPTool
		}
		_, _ = r.enqueueOutbox(r.runCtx, attemptID, leaseToken, protocol.OutboxFrameEvents, map[string]any{
			"kind":       string(protocol.EventApprovalConsumed),
			"visibility": string(protocol.VisibilityAudit),
			"actorKind":  string(protocol.ActorRunner),
			"actorId":    r.cfg.MachineID,
			"payload":    auditPayload,
		})
		if (attemptCtx != nil && attemptCtx.Err() != nil) || r.checkAndMarkLeaseLost(att) {
			return acp.RequestPermissionResponse{Outcome: acp.NewRequestPermissionOutcomeCancelled()}, nil
		}
		return acp.RequestPermissionResponse{
			Outcome: acp.NewRequestPermissionOutcomeSelected(acp.PermissionOptionId(autoOpt)),
		}, nil
	}

	// Build canonical options & payload digest for human approval
	options := make([]protocol.ApprovalOption, len(req.Options))
	for i, o := range req.Options {
		options[i] = protocol.ApprovalOption{
			ID:    string(o.OptionId),
			Label: o.Name,
			Kind:  string(o.Kind),
		}
	}
	actionName := "tool_permission"
	if name, ok := req.ToolCall.Name.Value(); ok && name != "" {
		actionName = name
	} else if title, ok := req.ToolCall.Title.Value(); ok && title != "" {
		actionName = title
	}
	toolPayload := map[string]any{
		"toolCallId": string(req.ToolCall.ToolCallId),
		"actionName": actionName,
	}
	if rawIn, ok := req.ToolCall.RawInput.Value(); ok && len(rawIn) > 0 {
		var parsed any
		if err := json.Unmarshal(rawIn, &parsed); err == nil {
			toolPayload["rawInput"] = parsed
		}
	}
	canonicalBytes, _ := json.Marshal(toolPayload)
	sum := sha256.Sum256(canonicalBytes)
	payloadSHA := hex.EncodeToString(sum[:])

	writeMeta, hasWriteMeta := PermissionWriteMetaFromContext(ctx)

	approvalID := "apr_" + ulid.Make().String()
	handle := &pendingApprovalHandle{
		approvalID:    approvalID,
		attemptID:     attemptID,
		payloadSHA256: payloadSHA,
		options:       options,
		ch:            make(chan protocol.ApprovalDecisionPayload, 1),
		resolvedCh:    make(chan protocol.ApprovalState, 1),
		writeMeta:     writeMeta,
		hasWriteMeta:  hasWriteMeta,
	}

	snap := r.snapshotHubClockSync()
	nowCheck := time.Now()
	att.mu.Lock()
	if att.cancelRequested || att.finalized || att.finalizing || att.checkAndMarkLeaseLostWithSyncLocked(snap, nowCheck) {
		att.mu.Unlock()
		return acp.RequestPermissionResponse{Outcome: acp.NewRequestPermissionOutcomeCancelled()}, nil
	}
	prevState := att.state
	prevResume := att.resumeState
	firstPending := len(att.pendingApprovals) == 0
	if firstPending {
		if att.state == protocol.AttemptSwarmMonitoring {
			att.resumeState = protocol.ResumeStateSwarmMonitoring
			// B7: Pause swarm idle timer while waiting on human approval; it will be re-armed on resume.
			if att.swarmIdleTimer != nil {
				att.swarmIdleTimer.Stop()
			}
		} else {
			att.resumeState = protocol.ResumeStateRunning
		}
		att.state = protocol.AttemptWaitingApproval
	}
	resumeState := att.resumeState
	att.pendingApprovals[approvalID] = handle
	att.mu.Unlock()

	r.coalescer.FlushAttempt(attemptID)
	reqPayload := map[string]any{
		"approvalId":       approvalID,
		"kind":             string(protocol.ApprovalACPToolPermission),
		"actionName":       actionName,
		"targetEnv":        r.cfg.MachineID + ":worktree",
		"inputSha":         baseSHA,
		"payload":          toolPayload,
		"payloadSha256":    payloadSHA,
		"runnerInstanceId": r.instanceID,
		"options":          options,
		"requestedBy":      string(protocol.ApprovalRequestedByAgent),
		"resumeState":      string(resumeState),
	}
	if hasWriteMeta && writeMeta.RPCID != "" {
		reqPayload["acpRpcId"] = writeMeta.RPCID
	}
	// B19: Roll back in-memory pending approval/state if Outbox persistence fails!
	if _, err := r.enqueueOutbox(r.runCtx, attemptID, leaseToken, protocol.OutboxFrameApprovalRequest, reqPayload); err != nil {
		att.mu.Lock()
		delete(att.pendingApprovals, approvalID)
		if firstPending && len(att.pendingApprovals) == 0 {
			att.state = prevState
			att.resumeState = prevResume
		}
		slot := att.slot
		restoredSwarm := att.state == protocol.AttemptSwarmMonitoring
		att.mu.Unlock()
		if restoredSwarm {
			r.armSwarmIdleTimer(att, slot)
		}
		return acp.RequestPermissionResponse{Outcome: acp.NewRequestPermissionOutcomeCancelled()}, fmt.Errorf("persist approval_request outbox: %w", err)
	}

	reportOutcome := func(out protocol.ApprovalState) {
		if handle.resolvedCh != nil {
			select {
			case handle.resolvedCh <- out:
			default:
			}
		}
	}

	// Wait for human decision via approval.decision or hub.welcome.reconcile.redeliverApprovals
	select {
	case dec, ok := <-handle.ch:
		if !ok || attemptCtx.Err() != nil || dec.Expired || dec.OptionID == "" || r.checkAndMarkLeaseLost(att) {
			reportOutcome("")
			return acp.RequestPermissionResponse{Outcome: acp.NewRequestPermissionOutcomeCancelled()}, nil
		}
		if ctx.Err() != nil {
			reportOutcome(protocol.ApprovalExpired)
			return acp.RequestPermissionResponse{Outcome: acp.NewRequestPermissionOutcomeCancelled()}, nil
		}
		rejected := isRejectedPermissionOption(options, dec.OptionID)
		if !rejected && matchedOrbitMCPTool == "" && isNonReadOnlyPermissionRequest(req) {
			att.markNonReadOnlyTool()
		}
		if rejected {
			reportOutcome(protocol.ApprovalConsumedRejected)
		} else {
			reportOutcome(protocol.ApprovalConsumedAllowed)
		}
		return acp.RequestPermissionResponse{
			Outcome: acp.NewRequestPermissionOutcomeSelected(acp.PermissionOptionId(dec.OptionID)),
		}, nil
	case <-ctx.Done():
		removed := r.cleanupCancelledApprovalRPC(att, approvalID, handle, leaseToken, attemptCtx.Err() == nil)
		if !removed && attemptCtx.Err() == nil && !r.checkAndMarkLeaseLost(att) {
			// HandleApprovalDecision already claimed this handle concurrently before ctx.Done() fired;
			// signal ApprovalExpired so HandleApprovalDecision emits the rpcCancelled ACK to Hub.
			reportOutcome(protocol.ApprovalExpired)
		} else {
			reportOutcome("")
		}
		return acp.RequestPermissionResponse{Outcome: acp.NewRequestPermissionOutcomeCancelled()}, nil
	case <-attemptCtx.Done():
		r.cleanupCancelledApprovalRPC(att, approvalID, handle, leaseToken, false)
		reportOutcome("")
		return acp.RequestPermissionResponse{Outcome: acp.NewRequestPermissionOutcomeCancelled()}, nil
	}
}

// cleanupCancelledApprovalRPC removes an unsettled permission/elicitation handle when its
// single ACP RPC context or the enclosing attempt context is cancelled. Returns true iff
// this call claimed and removed the handle from att.pendingApprovals. When the attempt
// itself continues running (notifyHub == true), it immediately informs Hub via approval_ack
// so pending approvals and inbox items clear without waiting for attempt completion.
func (r *Runner) cleanupCancelledApprovalRPC(
	att *attemptContext,
	approvalID string,
	handle *pendingApprovalHandle,
	leaseToken string,
	notifyHub bool,
) bool {
	att.mu.Lock()
	cur, ok := att.pendingApprovals[approvalID]
	if !ok || cur != handle {
		att.mu.Unlock()
		return false
	}
	delete(att.pendingApprovals, approvalID)
	rearmSwarm := false
	slot := att.slot
	stillRunning := !att.finalized && !att.finalizing && !att.cancelRequested
	if len(att.pendingApprovals) == 0 && att.state == protocol.AttemptWaitingApproval && stillRunning {
		if att.resumeState == protocol.ResumeStateSwarmMonitoring {
			att.state = protocol.AttemptSwarmMonitoring
			rearmSwarm = true
		} else {
			att.state = protocol.AttemptRunning
		}
	}
	att.mu.Unlock()

	if rearmSwarm {
		r.armSwarmIdleTimer(att, slot)
	}
	if notifyHub && stillRunning {
		_, _ = r.enqueueOutbox(r.runCtx, att.dispatch.AttemptID, leaseToken, protocol.OutboxFrameApprovalAck, map[string]any{
			"approvalId":   approvalID,
			"outcome":      string(protocol.ApprovalExpired),
			"rpcCancelled": true,
		})
	}
	return true
}

// HandleApprovalDecision applies a Hub decision idempotently by decisionId, resolves the
// waiting ACP permission handle, waits for the real ACP stdio write boundary (B6), records
// local handled_approvals, emits approval_ack via Outbox, and re-arms swarmIdleTimer (B7).
func (r *Runner) HandleApprovalDecision(dec protocol.ApprovalDecisionPayload) {
	if dec.ApprovalID == "" || dec.DecisionID == "" {
		return
	}

	// B7: Hub expiry unblock signal releases the hanging ACP RequestPermission with Cancelled outcome.
	if dec.Expired {
		r.mu.Lock()
		att := r.attempts[dec.AttemptID]
		r.mu.Unlock()
		if att == nil {
			return
		}
		att.mu.Lock()
		handle, ok := att.pendingApprovals[dec.ApprovalID]
		if !ok {
			att.mu.Unlock()
			return
		}
		delete(att.pendingApprovals, dec.ApprovalID)
		remaining := len(att.pendingApprovals)
		rearmSwarm := false
		slot := att.slot
		if remaining == 0 && att.state == protocol.AttemptWaitingApproval {
			if att.resumeState == protocol.ResumeStateSwarmMonitoring {
				att.state = protocol.AttemptSwarmMonitoring
				rearmSwarm = true
			} else {
				att.state = protocol.AttemptRunning
			}
		}
		att.mu.Unlock()
		if rearmSwarm {
			r.armSwarmIdleTimer(att, slot)
		}
		select {
		case handle.ch <- dec:
		default:
		}
		return
	}

	// 1. Idempotency check on decisionId
	if prev, found, err := r.outbox.LookupHandledApproval(r.runCtx, dec.DecisionID); err == nil && found {
		r.mu.Lock()
		att := r.attempts[dec.AttemptID]
		r.mu.Unlock()
		if att != nil && (prev.AttemptID == "" || prev.AttemptID == att.dispatch.AttemptID) {
			ackPayload := map[string]any{
				"approvalId": prev.ApprovalID,
				"decisionId": prev.DecisionID,
				"outcome":    string(prev.Outcome),
			}
			if prev.Outcome == protocol.ApprovalExpired {
				ackPayload["rpcCancelled"] = true
			}
			_, _ = r.enqueueOutbox(r.runCtx, att.dispatch.AttemptID, att.dispatch.LeaseToken, protocol.OutboxFrameApprovalAck, ackPayload)
		}
		return
	}

	// 2. Locate live pending handle
	r.mu.Lock()
	att := r.attempts[dec.AttemptID]
	r.mu.Unlock()
	if att == nil {
		return
	}

	att.mu.Lock()
	handle, ok := att.pendingApprovals[dec.ApprovalID]
	if !ok {
		att.mu.Unlock()
		return
	}
	if handle.payloadSHA256 != dec.PayloadSHA256 {
		att.mu.Unlock()
		return
	}
	var matchedOpt *protocol.ApprovalOption
	for i := range handle.options {
		if handle.options[i].ID == dec.OptionID {
			matchedOpt = &handle.options[i]
			break
		}
	}
	if matchedOpt == nil {
		att.mu.Unlock()
		return
	}

	outcome := protocol.ApprovalConsumedAllowed
	k := strings.ToLower(matchedOpt.Kind)
	idLower := strings.ToLower(matchedOpt.ID)
	if strings.HasPrefix(k, "reject") || strings.HasPrefix(k, "deny") || strings.HasPrefix(idLower, "reject") || strings.HasPrefix(idLower, "deny") {
		outcome = protocol.ApprovalConsumedRejected
	}

	delete(att.pendingApprovals, dec.ApprovalID)
	remaining := len(att.pendingApprovals)
	restoreState := att.resumeState
	rearmSwarm := false
	slot := att.slot
	if remaining == 0 && att.state == protocol.AttemptWaitingApproval {
		if restoreState == protocol.ResumeStateSwarmMonitoring {
			att.state = protocol.AttemptSwarmMonitoring
			rearmSwarm = true
		} else {
			att.state = protocol.AttemptRunning
		}
	}
	leaseToken := att.dispatch.LeaseToken
	att.ackPendingWG.Add(1)
	att.mu.Unlock()
	defer att.ackPendingWG.Done()

	// B7: Immediately re-arm swarmIdleTimer when the last pending approval settles back to swarm_monitoring!
	if rearmSwarm {
		r.armSwarmIdleTimer(att, slot)
	}

	// 3. Deliver decision to waiting ACP RequestPermission goroutine and await actual ACP outcome
	select {
	case handle.ch <- dec:
	default:
	}
	if handle.resolvedCh != nil {
		select {
		case actualOutcome := <-handle.resolvedCh:
			if actualOutcome == "" {
				// RequestPermission cancelled due to lease expiry / attempt cancellation at the boundary ->
				// do NOT persist or acknowledge ApprovalConsumedAllowed!
				return
			}
			if actualOutcome == protocol.ApprovalExpired {
				// Single tool/elicitation RPC cancelled concurrently after we claimed the handle while
				// the attempt continues running -> record and send rpcCancelled ACK so Hub exits
				// *_pending_delivery and waiting_approval immediately.
				att.mu.Lock()
				stillRunning := !att.finalized && !att.finalizing && !att.cancelRequested
				att.mu.Unlock()
				if !stillRunning {
					return
				}
				_ = r.outbox.RecordHandledApproval(r.runCtx, dec.DecisionID, dec.ApprovalID, dec.AttemptID, protocol.ApprovalExpired, "")
				_, _ = r.enqueueOutbox(r.runCtx, dec.AttemptID, leaseToken, protocol.OutboxFrameApprovalAck, map[string]any{
					"approvalId":   dec.ApprovalID,
					"decisionId":   dec.DecisionID,
					"outcome":      string(protocol.ApprovalExpired),
					"rpcCancelled": true,
				})
				return
			}
			outcome = actualOutcome
		case <-r.runCtx.Done():
			return
		case <-time.After(10 * time.Second):
			return
		}
	}
	if outcome == protocol.ApprovalConsumedRejected && handle.kind != protocol.ApprovalACPElicitation {
		att.tracker.RecordToolRejection()
	}

	// B6: When backed by a real ACP stdio connection, wait strictly until acp-go-sdk finishes
	// writing the JSON-RPC permission response bytes to the underlying stdio Writer!
	if handle.hasWriteMeta && handle.writeMeta.WriteDoneCh != nil {
		select {
		case writeErr, ok := <-handle.writeMeta.WriteDoneCh:
			if !ok || writeErr != nil {
				// Underlying ACP stdio write failed -> do NOT record handled_approvals or send approval_ack!
				return
			}
		case <-r.runCtx.Done():
			return
		case <-time.After(10 * time.Second):
			return
		}
	}

	// Deterministic R3 crash-window test hook: crash right AFTER real ACP write, BEFORE local record/ack
	if r.cfg.OnAfterACPApprovalWrite != nil && !r.cfg.OnAfterACPApprovalWrite(dec.ApprovalID) {
		return
	}

	// 4. Persist locally for decisionId idempotency & reconnect reconciliation
	if err := r.outbox.RecordHandledApproval(r.runCtx, dec.DecisionID, dec.ApprovalID, dec.AttemptID, outcome, dec.OptionID); err != nil {
		return
	}

	// 5. Emit approval_ack via ordered Outbox
	_, _ = r.enqueueOutbox(r.runCtx, dec.AttemptID, leaseToken, protocol.OutboxFrameApprovalAck, map[string]any{
		"approvalId": dec.ApprovalID,
		"decisionId": dec.DecisionID,
		"outcome":    string(outcome),
	})
}

func isReadOnlySessionMode(mode string) bool {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "plan", "read-only", "readonly":
		return true
	default:
		return false
	}
}

func (att *attemptContext) markNonReadOnlyTool() {
	if att == nil {
		return
	}
	att.mu.Lock()
	att.performedNonReadOnlyTool = true
	att.mu.Unlock()
}

func inPlaceDirsOverlap(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	if a == b {
		return true
	}
	if rel, err := filepath.Rel(a, b); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel) {
		return true
	}
	if rel, err := filepath.Rel(b, a); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel) {
		return true
	}
	return false
}

func (r *Runner) registerInPlaceAttempt(att *attemptContext, worktreePath string) {
	if att == nil || strings.TrimSpace(worktreePath) == "" {
		return
	}
	key := canonicalWorktreeCheckPath(worktreePath)
	if key == "" {
		key = filepath.Clean(worktreePath)
	}
	var others []*attemptContext
	r.mu.Lock()
	if r.inPlaceActive == nil {
		r.inPlaceActive = map[string]map[string]*attemptContext{}
	}
	for activeKey, bucket := range r.inPlaceActive {
		if !inPlaceDirsOverlap(key, activeKey) {
			continue
		}
		for id, other := range bucket {
			if id != att.dispatch.AttemptID && other != nil {
				others = append(others, other)
			}
		}
	}
	bucket := r.inPlaceActive[key]
	if bucket == nil {
		bucket = map[string]*attemptContext{}
		r.inPlaceActive[key] = bucket
	}
	bucket[att.dispatch.AttemptID] = att
	r.mu.Unlock()

	att.mu.Lock()
	att.inPlaceDir = key
	if len(others) > 0 {
		att.concurrentInPlaceOverlap = true
	}
	att.mu.Unlock()

	for _, other := range others {
		other.mu.Lock()
		other.concurrentInPlaceOverlap = true
		other.mu.Unlock()
	}
}

func (r *Runner) unregisterInPlaceAttempt(att *attemptContext) {
	if att == nil {
		return
	}
	att.mu.Lock()
	key := att.inPlaceDir
	att.inPlaceDir = ""
	att.mu.Unlock()
	if key == "" {
		return
	}
	r.mu.Lock()
	if bucket := r.inPlaceActive[key]; bucket != nil {
		delete(bucket, att.dispatch.AttemptID)
		if len(bucket) == 0 {
			delete(r.inPlaceActive, key)
		}
	}
	r.mu.Unlock()
}

var readOnlyToolNames = map[string]bool{
	"read":              true,
	"read_file":         true,
	"view_file":         true,
	"view_file_outline": true,
	"view_code_item":    true,
	"list_dir":          true,
	"list_directory":    true,
	"ls":                true,
	"find_by_name":      true,
	"find_files":        true,
	"glob":              true,
	"grep":              true,
	"grep_search":       true,
	"search":            true,
	"ripgrep":           true,
	"rg":                true,
	"search_web":        true,
	"web_search":        true,
	"fetch":             true,
	"read_url_content":  true,
	"cat":               true,
	"head":              true,
	"tail":              true,
	"stat":              true,
}

func isNonReadOnlyToolCall(kind acp.ToolKind, name, title string) bool {
	switch kind {
	case acp.ToolKindEdit, acp.ToolKindDelete, acp.ToolKindMove, acp.ToolKindExecute:
		return true
	case acp.ToolKindRead, acp.ToolKindSearch, acp.ToolKindFetch, acp.ToolKindThink:
		return false
	}

	n := strings.ToLower(strings.TrimSpace(name))
	if n != "" {
		if readOnlyToolNames[n] {
			return false
		}
		// Orbit's built-in delegation/board MCP tools never mutate the local workspace directory.
		for tool := range orbitBuiltinMCPTools {
			if n == tool || strings.HasSuffix(n, "_"+tool) || strings.HasSuffix(n, ":"+tool) || strings.HasSuffix(n, "/"+tool) || strings.HasSuffix(n, "."+tool) {
				return false
			}
		}
		return true
	}

	t := strings.ToLower(strings.TrimSpace(title))
	if t == "" {
		return false
	}
	for _, mut := range []string{"write", "edit", "patch", "replace", "delete", "remove", "mkdir", "move", "rename", "run", "exec", "bash", "shell", "command", "terminal"} {
		if strings.Contains(t, mut) {
			return true
		}
	}
	for _, ro := range []string{"read", "view", "search", "grep", "find", "list", "glob", "fetch"} {
		if strings.HasPrefix(t, ro) {
			return false
		}
	}
	return true
}

func isNonReadOnlyPermissionRequest(req acp.RequestPermissionRequest) bool {
	var kind acp.ToolKind
	var name, title string
	if v, ok := req.ToolCall.Kind.Value(); ok {
		kind = v
	}
	if v, ok := req.ToolCall.Name.Value(); ok {
		name = v
	}
	if v, ok := req.ToolCall.Title.Value(); ok {
		title = v
	}
	return isNonReadOnlyToolCall(kind, name, title)
}

func isRejectedPermissionOption(options []protocol.ApprovalOption, optionID string) bool {
	for _, opt := range options {
		if opt.ID == optionID {
			k := strings.ToLower(strings.TrimSpace(opt.Kind))
			return strings.Contains(k, "reject") || strings.Contains(k, "deny") || strings.Contains(k, "cancel")
		}
	}
	return false
}

var orbitBuiltinMCPTools = map[string]bool{
	"orbit_spawn_child":   true,
	"orbit_list_children": true,
	"orbit_send_child":    true,
	"orbit_read_child":    true,
	"orbit_cancel_child":  true,
	"orbit_board_read":    true,
	"orbit_board_post":    true,
	"bus_say":             true,
	"bus_read":            true,
	"bus_news":            true,
	"bus_subscribe":       true,
	"bus_schedule":        true,
}

func isReadOnlyOrbitMCPTool(canonical string) bool {
	return canonical == "orbit_list_children" ||
		canonical == "orbit_read_child" ||
		canonical == "orbit_board_read" ||
		canonical == "bus_read" ||
		canonical == "bus_news"
}

type trackedToolCallMCP struct {
	Name          string
	HasName       bool
	Kind          acp.ToolKind
	RawInput      json.RawMessage
	IsMCPToolCall bool
}

func activeOrbitMCPServerForAttempt(att *attemptContext) (string, bool) {
	if att == nil {
		return "", false
	}
	att.mu.Lock()
	slot := att.slot
	att.mu.Unlock()
	return activeOrbitMCPServerForSlot(slot)
}

func activeOrbitMCPServerForSlot(slot *sessionSlot) (string, bool) {
	if slot == nil {
		return "", false
	}
	slot.mu.Lock()
	ok := slot.orbitMCPAttached && slot.delegateToken != "" && slot.orbitMCPServerName != "" && isSupportedMCPNamespaceAdapter(slot.adapter)
	srv := slot.orbitMCPServerName
	slot.mu.Unlock()
	if !ok {
		return "", false
	}
	return srv, true
}

func trackedMCPForToolCall(tracker *ActiveSwarmTracker, toolCallID acp.ToolCallId) *trackedToolCallMCP {
	if tracker == nil || toolCallID == "" {
		return nil
	}
	name, hasName, kind, rawInput, isMCP, ok := tracker.ToolCallMCPContext(string(toolCallID))
	if !ok {
		return nil
	}
	return &trackedToolCallMCP{
		Name:          name,
		HasName:       hasName,
		Kind:          kind,
		RawInput:      rawInput,
		IsMCPToolCall: isMCP,
	}
}

func isTrackedOrbitBuiltinMCPTool(att *attemptContext, toolCallID acp.ToolCallId) bool {
	srv, ok := activeOrbitMCPServerForAttempt(att)
	if !ok {
		return false
	}
	tracked := trackedMCPForToolCall(att.tracker, toolCallID)
	if tracked == nil {
		return false
	}
	_, matched := matchOrbitBuiltinMCPToolUpdate(acp.ToolCallUpdate{}, nil, srv, tracked)
	return matched
}

func isForbiddenOrbitMCPToolKind(kind acp.ToolKind) bool {
	switch kind {
	case acp.ToolKindEdit, acp.ToolKindDelete, acp.ToolKindMove:
		return true
	default:
		return false
	}
}

// matchOrbitBuiltinMCPTool recognizes only Orbit's first-party stdio MCP tools
// exposed by `h8o mcp-serve` under the session's randomized per-session server name
// (e.g. "orbit7c4e91a2", across agy/claude/codex wire formats).
// Strictly inspects structured MCP identity (never Title), requires the exact per-session
// server namespace (rejecting static "orbit" or foreign server names), and excludes
// edit/delete/move tool kinds. Execute kind is permitted only when a structured MCP form matches.
func matchOrbitBuiltinMCPTool(req acp.RequestPermissionRequest, serverName string, tracked *trackedToolCallMCP) (string, bool) {
	return matchOrbitBuiltinMCPToolUpdate(req.ToolCall, req.Meta, serverName, tracked)
}

func matchOrbitBuiltinMCPToolUpdate(tc acp.ToolCallUpdate, reqMeta acp.Meta, serverName string, tracked *trackedToolCallMCP) (string, bool) {
	srv := strings.ToLower(strings.TrimSpace(serverName))
	if srv == "" || srv == "orbit" {
		return "", false
	}
	if kind, ok := tc.Kind.Value(); ok && isForbiddenOrbitMCPToolKind(kind) {
		return "", false
	}
	if tracked != nil && isForbiddenOrbitMCPToolKind(tracked.Kind) {
		return "", false
	}

	effectiveName := ""
	nameExplicitOnReq := false
	if v, ok := tc.Name.Value(); ok {
		effectiveName = strings.TrimSpace(v)
		nameExplicitOnReq = true
	} else if tracked != nil && tracked.HasName {
		effectiveName = strings.TrimSpace(tracked.Name)
	}

	var effectiveRawInput json.RawMessage
	if v, ok := tc.RawInput.Value(); ok {
		effectiveRawInput = v
	} else if tracked != nil && len(tracked.RawInput) > 0 {
		effectiveRawInput = tracked.RawInput
	}

	toolCallIsMCP := false
	if tracked != nil {
		toolCallIsMCP = tracked.IsMCPToolCall
	}
	if meta, ok := tc.Meta.Value(); ok {
		if v, present := metaBoolFlag(meta, "is_mcp_tool_call"); present {
			toolCallIsMCP = v
		}
	}
	approvalIsMCP, _ := metaBoolFlag(reqMeta, "is_mcp_tool_approval")
	effectiveIsMCPMeta := toolCallIsMCP || approvalIsMCP

	lower := strings.ToLower(effectiveName)
	if lower == "call_mcp_tool" {
		var fields map[string]json.RawMessage
		if len(effectiveRawInput) == 0 || json.Unmarshal(effectiveRawInput, &fields) != nil || len(fields) == 0 {
			return "", false
		}
		field := func(keys ...string) string {
			var value string
			seen := false
			for _, k := range keys {
				if v, present := fields[k]; present {
					if seen {
						return ""
					}
					seen = true
					if json.Unmarshal(v, &value) != nil {
						return ""
					}
					value = strings.ToLower(strings.TrimSpace(value))
					if value == "" {
						return ""
					}
				}
			}
			return value
		}
		tool := field("ToolName", "toolName", "tool_name")
		if field("ServerName", "serverName", "server_name") == srv && orbitBuiltinMCPTools[tool] {
			return tool, true
		}
		return "", false
	}
	if lower != "" {
		matchedPrefix := false
		for _, prefix := range []string{
			"mcp_" + srv + "_",
			"mcp__" + srv + "__",
			srv + ":",
			srv + "/",
			srv + ".",
		} {
			if strings.HasPrefix(lower, prefix) {
				lower = strings.TrimPrefix(lower, prefix)
				matchedPrefix = true
				break
			}
		}
		if !matchedPrefix {
			return "", false
		}
		if orbitBuiltinMCPTools[lower] {
			return lower, true
		}
		return "", false
	}

	// codex-acp nameless MCP tool call: require omitted Name (neither explicitly set on the request
	// nor explicitly set on the tracked tool call), verified _meta MCP marker, top-level string
	// {server, tool}, and absence of shell-command keys.
	if nameExplicitOnReq || (tracked != nil && tracked.HasName) {
		return "", false
	}
	if !effectiveIsMCPMeta || len(effectiveRawInput) == 0 {
		return "", false
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(effectiveRawInput, &fields) != nil || len(fields) == 0 {
		return "", false
	}
	for k := range fields {
		switch strings.ToLower(strings.TrimSpace(k)) {
		case "command", "cmd", "commandline", "command_line":
			return "", false
		case "server":
			if k != "server" {
				return "", false
			}
		case "tool":
			if k != "tool" {
				return "", false
			}
		}
	}
	rawServer, hasServer := fields["server"]
	rawTool, hasTool := fields["tool"]
	if !hasServer || !hasTool {
		return "", false
	}
	var serverVal, toolVal string
	if json.Unmarshal(rawServer, &serverVal) != nil || json.Unmarshal(rawTool, &toolVal) != nil {
		return "", false
	}
	serverVal = strings.ToLower(strings.TrimSpace(serverVal))
	toolVal = strings.ToLower(strings.TrimSpace(toolVal))
	if serverVal == srv && orbitBuiltinMCPTools[toolVal] {
		return toolVal, true
	}
	return "", false
}

func selectAllowPermissionOption(options []acp.PermissionOption) (string, bool) {
	for _, opt := range options {
		if opt.Kind == acp.PermissionOptionKindAllowOnce {
			return string(opt.OptionId), true
		}
	}
	for _, opt := range options {
		if opt.Kind == acp.PermissionOptionKindAllowAlways {
			return string(opt.OptionId), true
		}
	}
	return "", false
}

// defaultPermissionPolicy defers permission gating to the ACP agent's own configured `mode`
// (default, accept-edits, auto, agent, plan, read-only, workspace-write, bypassPermissions, agent-full-access).
// Whenever the ACP agent sends `session/request_permission`, Orbit forwards the real request & options
// to the human operator, EXCEPT when the user explicitly authorized full-bypass mode AND that mode
// actually took effect on the session.
func defaultPermissionPolicy(_ string, effectiveFullMode string, req acp.RequestPermissionRequest) (string, bool) {
	if protocol.IsFullBypassMode(effectiveFullMode) {
		return selectAllowPermissionOption(req.Options)
	}
	return "", false
}

// canonicalWorktreeCheckPath resolves symlinks even when multiple parent directories of a new file
// do not exist yet by walking UP to the deepest existing ancestor, resolving symlinks on that ancestor,
// and rejoining the remaining path segments. Never falls back to an un-resolved path (B5).
func canonicalWorktreeCheckPath(p string) string {
	abs, err := filepath.Abs(p)
	if err != nil {
		return ""
	}
	if real, err := filepath.EvalSymlinks(abs); err == nil {
		return filepath.Clean(real)
	}
	cur := filepath.Clean(abs)
	var tail []string
	for {
		parent := filepath.Dir(cur)
		base := filepath.Base(cur)
		if parent == cur {
			// Reached filesystem root without resolving
			return ""
		}
		if base == ".." {
			return ""
		}
		tail = append([]string{base}, tail...)
		cur = parent
		if realAnc, err := filepath.EvalSymlinks(cur); err == nil {
			parts := append([]string{realAnc}, tail...)
			return filepath.Clean(filepath.Join(parts...))
		}
	}
}

func isPathWithinWorktree(canonWT, rawPath string, forbidGitInternals bool) bool {
	p := strings.TrimSpace(rawPath)
	if p == "" || canonWT == "" {
		return false
	}
	if !filepath.IsAbs(p) {
		p = filepath.Join(canonWT, p)
	}
	canonLoc := canonicalWorktreeCheckPath(p)
	if canonLoc == "" {
		return false
	}
	rel, err := filepath.Rel(canonWT, canonLoc)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return false
	}
	if forbidGitInternals {
		slashed := filepath.ToSlash(rel)
		if slashed == ".git" || strings.HasPrefix(slashed, ".git/") {
			return false
		}
	}
	return true
}

// isWhitelistedLocalCommand strictly verifies worktree-confined safe commands (B5).
// Anything whose executable, working directory, or flags cannot be positively proven confined
// to canonWT returns false so it routes to explicit human approval.
func isWhitelistedLocalCommand(req acp.RequestPermissionRequest, canonWT string) bool {
	if canonWT == "" {
		return false
	}
	rawIn, ok := req.ToolCall.RawInput.Value()
	if !ok || len(rawIn) == 0 {
		return false
	}
	var m map[string]any
	if err := json.Unmarshal(rawIn, &m); err != nil {
		return false
	}
	// If tool input specifies an explicit working directory, it MUST resolve strictly inside canonWT.
	for _, ck := range []string{"cwd", "Cwd", "workdir", "working_directory", "dir"} {
		if s, ok := m[ck].(string); ok && strings.TrimSpace(s) != "" {
			if !isPathWithinWorktree(canonWT, s, true) {
				return false
			}
		}
	}

	cmd := ""
	for _, k := range []string{"command", "cmd", "CommandLine"} {
		if s, ok := m[k].(string); ok && strings.TrimSpace(s) != "" {
			cmd = strings.TrimSpace(s)
			break
		}
	}
	if cmd == "" {
		return false
	}
	// Reject shell metacharacters, subshells, env expansion, redirection, globbing, tilde, or multi-line injection.
	for _, meta := range []string{"&&", "||", ";", "|", "`", "$", ">", "<", "\n", "\r", "(", ")", "~", "&"} {
		if strings.Contains(cmd, meta) {
			return false
		}
	}
	fields := strings.Fields(cmd)
	if len(fields) < 2 {
		return false
	}
	// Require bare trusted executable name (never ./git, /tmp/go, etc.).
	exe := fields[0]
	if strings.ContainsAny(exe, "/\\") {
		return false
	}
	sub := fields[1]
	args := fields[2:]

	// Common argument path hygiene: reject parent traversal segments (`..`) or paths outside canonWT.
	hasParentTraversal := func(s string) bool {
		if s == ".." {
			return true
		}
		norm := strings.ReplaceAll(s, "\\", "/")
		for _, seg := range strings.Split(norm, "/") {
			if seg == ".." {
				return true
			}
		}
		return false
	}
	checkArgPaths := func(argList []string, forbidGit bool) bool {
		for _, a := range argList {
			trimmed := strings.Trim(a, `"'`)
			if hasParentTraversal(trimmed) {
				return false
			}
			if strings.HasPrefix(trimmed, "/") && !isPathWithinWorktree(canonWT, trimmed, forbidGit) {
				return false
			}
			if idx := strings.Index(trimmed, "=/"); idx >= 0 {
				if !isPathWithinWorktree(canonWT, trimmed[idx+1:], forbidGit) {
					return false
				}
			}
			if idx := strings.Index(trimmed, "="); idx >= 0 {
				if hasParentTraversal(trimmed[idx+1:]) {
					return false
				}
			}
		}
		return true
	}

	switch exe {
	case "orbit":
		if sub != "deliver" && sub != "status" && sub != "brief" {
			return false
		}
		for _, a := range args {
			lower := strings.ToLower(a)
			for _, bad := range []string{"--repo", "--mirror", "--data-dir", "--config-dir", "--hub", "--sock", "--token"} {
				if lower == bad || strings.HasPrefix(lower, bad+"=") {
					return false
				}
			}
		}
		return checkArgPaths(args, true)

	case "git":
		switch sub {
		case "status", "diff", "log", "show", "rev-parse", "ls-files":
		default:
			return false
		}
		for _, a := range args {
			for _, bad := range []string{"-C", "-c", "--git-dir", "--work-tree", "--exec-path", "--output", "-o", "--ext-diff", "--textconv", "--no-index"} {
				if a == bad || strings.HasPrefix(a, bad+"=") {
					return false
				}
			}
		}
		return checkArgPaths(args, false)

	case "go":
		switch sub {
		case "test", "vet", "list":
		default:
			return false
		}
		for _, a := range args {
			for _, bad := range []string{"-exec", "-toolexec", "-o", "-C", "-overlay", "-modfile", "-pkgdir"} {
				if a == bad || strings.HasPrefix(a, bad+"=") {
					return false
				}
			}
		}
		return checkArgPaths(args, true)

	default:
		return false
	}
}
