package hub

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"sort"
	"strings"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

func isChildUpdateTriggerEvent(kind protocol.EventKind) bool {
	switch kind {
	case protocol.EventAttemptStarted,
		protocol.EventAttemptFinished,
		protocol.EventAttemptStateChanged,
		protocol.EventApprovalRequested,
		protocol.EventApprovalDecided,
		protocol.EventApprovalExpired,
		protocol.EventDeliveryPublished,
		protocol.EventTaskCancelled:
		return true
	default:
		return false
	}
}

func isWakeableChildTerminalState(st protocol.AttemptState) bool {
	switch st {
	case protocol.AttemptSucceeded,
		protocol.AttemptFailed,
		protocol.AttemptCancelled,
		protocol.AttemptNeedsVerification,
		protocol.AttemptExpired:
		return true
	default:
		return false
	}
}

func extractEventAttemptState(payload map[string]any) protocol.AttemptState {
	if payload == nil {
		return ""
	}
	switch v := payload["state"].(type) {
	case protocol.AttemptState:
		return v
	case string:
		return protocol.AttemptState(v)
	default:
		return ""
	}
}

// notifyChildTaskProgressAsync inspects committed events for any task and orchestrates:
// 1. task.child_updated emission to parent streams
// 2. Hub-managed Worker <-> Reviewer review_gate transitions
// 3. Serial after_task_id pipeline edge advancement / failure cascade cancel
// 4. Top-level delegation wakeup_edges notification to upstream root/Hebi8
// 5. Endogenous wake_gates fact signaling (task:<taskId>=<state>)
// 6. Durable child_parent_notifications drain (with fan-in barrier aggregation)
// Runs in a detached background goroutine tracked by bgWG so it never delays outbox acks or HTTP replies.
func (s *Server) notifyChildTaskProgressAsync(events []protocol.EventRecord) {
	if len(events) == 0 {
		return
	}
	updateTargets := map[string]string{} // taskID -> latest attemptID
	var terminalEvents []terminalAttemptEvent
	seenTerminal := map[string]bool{}
	triggerDrain := false

	var hebi8MirrorEvents []protocol.EventRecord

	for _, ev := range events {
		if isHebi8InboxMirrorEvent(ev) {
			hebi8MirrorEvents = append(hebi8MirrorEvents, ev)
		}
		if ev.TaskID == "" || !isChildUpdateTriggerEvent(ev.Kind) {
			continue
		}
		if ev.Visibility == protocol.VisibilityAudit {
			continue
		}
		if late, ok := ev.Payload["late_arrival"].(bool); ok && late {
			continue
		}
		updateTargets[ev.TaskID] = ev.AttemptID

		if ev.Kind == protocol.EventAttemptFinished && ev.AttemptID != "" {
			st := extractEventAttemptState(ev.Payload)
			if isWakeableChildTerminalState(st) {
				triggerDrain = true
				key := ev.TaskID + ":" + ev.AttemptID + ":" + string(st)
				if !seenTerminal[key] {
					seenTerminal[key] = true
					terminalEvents = append(terminalEvents, terminalAttemptEvent{
						TaskID:    ev.TaskID,
						AttemptID: ev.AttemptID,
						State:     st,
					})
				}
			}
		} else if ev.Kind == protocol.EventTaskCancelled {
			triggerDrain = true
			key := ev.TaskID + ":" + ev.AttemptID + ":cancelled"
			if !seenTerminal[key] {
				seenTerminal[key] = true
				terminalEvents = append(terminalEvents, terminalAttemptEvent{
					TaskID:    ev.TaskID,
					AttemptID: ev.AttemptID,
					State:     protocol.AttemptCancelled,
				})
			}
		}
	}

	if len(updateTargets) == 0 && len(terminalEvents) == 0 && len(hebi8MirrorEvents) == 0 && !triggerDrain {
		return
	}

	s.startBG(func() {
		if !s.enterWrite() {
			return
		}
		defer s.writeGate.RUnlock()
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()

		for childTaskID, attID := range updateTargets {
			if ev, err := s.store.EmitTaskChildUpdated(ctx, childTaskID, attID); err != nil {
				log.Printf("hub: emit task.child_updated for %s failed: %v", childTaskID, err)
			} else if ev != nil {
				s.broker.Broadcast(*ev)
			}
		}

		for _, tev := range terminalEvents {
			s.settleTerminalAttempt(ctx, tev)
		}

		if len(hebi8MirrorEvents) > 0 {
			s.mirrorHebi8ParticipatedEventsToBus(ctx, hebi8MirrorEvents)
		}

		if triggerDrain || len(terminalEvents) > 0 {
			s.ProcessPendingChildNotifications(ctx)
		}
	})
}

func singleChildReceiptIdempotencyKey(item store.PendingChildParentNotification, silent bool) string {
	prefix := "child_receipt:"
	if silent {
		prefix = "child_milestone_silent:"
	}
	if item.ChildState == protocol.AttemptExpired {
		return fmt.Sprintf("%s%s:expired:%d", prefix, item.ChildAttemptID, item.NotifSeq)
	}
	return prefix + item.ChildAttemptID
}

// triggerDeferredOrchestrationRecoveryAsync runs Wave 2 terminal-attempt and pipeline recovery
// once a Runner reconnect or heartbeat definitively closes a previously recoverable expiry.
func (s *Server) triggerDeferredOrchestrationRecoveryAsync() {
	s.startBG(func() {
		if !s.enterWrite() {
			return
		}
		defer s.writeGate.RUnlock()
		ctx, cancel := context.WithTimeout(s.lifeCtx, 20*time.Second)
		defer cancel()
		s.RecoverPendingOrchestration(ctx)
	})
}

// triggerChildNotificationDrainAsync schedules a background drain of durable pending child notifications
// (e.g., immediately after a parent task's needs_verification block is cleared via verifiedSite=true).
func (s *Server) triggerChildNotificationDrainAsync() {
	s.startBG(func() {
		if !s.enterWrite() {
			return
		}
		defer s.writeGate.RUnlock()
		ctx, cancel := context.WithTimeout(s.lifeCtx, 90*time.Second)
		defer cancel()
		s.ProcessPendingChildNotifications(ctx)
	})
}

type childNotifOutcome int

const (
	childNotifDone childNotifOutcome = iota
	childNotifHeld
	childNotifDeferredError
)

// ProcessPendingChildNotifications serially consumes durable pending rows from child_parent_notifications
// in notif_seq ASC order with cursor pagination, per-parent head-of-line isolation, review_gate holding,
// pipeline handoff suppression, and fan-in barrier aggregation.
func (s *Server) ProcessPendingChildNotifications(ctx context.Context) {
	s.childNotifMu.Lock()
	defer s.childNotifMu.Unlock()

	const pageSize = 64
	nowMs := time.Now().UnixMilli()
	var afterSeq int64
	blockedParents := map[string]bool{}
	handledAttempts := map[string]bool{}

	for {
		if ctx.Err() != nil {
			return
		}
		pending, err := s.store.ListPendingChildParentNotifications(ctx, nowMs, afterSeq, pageSize)
		if err != nil {
			log.Printf("hub: list pending child_parent_notifications failed: %v", err)
			return
		}
		if len(pending) == 0 {
			return
		}
		for _, item := range pending {
			if item.NotifSeq > afterSeq {
				afterSeq = item.NotifSeq
			}
			if ctx.Err() != nil {
				return
			}
			if handledAttempts[item.ChildAttemptID] || blockedParents[item.ParentTaskID] {
				continue
			}
			outcome := s.deliverOneChildNotification(ctx, item, nowMs, handledAttempts)
			if outcome == childNotifDeferredError {
				blockedParents[item.ParentTaskID] = true
			}
		}
		if len(pending) < pageSize {
			return
		}
	}
}

func (s *Server) deliverOneChildNotification(
	ctx context.Context,
	item store.PendingChildParentNotification,
	nowMs int64,
	handledAttempts map[string]bool,
) childNotifOutcome {
	parentTask, err := s.store.GetTask(ctx, item.ParentTaskID)
	if errors.Is(err, store.ErrNotFound) {
		_ = s.store.MarkChildParentNotificationSkippedAtSeq(ctx, item.ChildAttemptID, item.NotifSeq, "parent task deleted")
		handledAttempts[item.ChildAttemptID] = true
		return childNotifDone
	}
	if err != nil {
		_ = s.store.RecordChildParentNotificationErrorAtSeq(ctx, item.ChildAttemptID, item.NotifSeq, err.Error(), nowMs)
		return childNotifDeferredError
	}
	if s.bus != nil && s.bus.Configured() && !s.bus.Enabled() {
		_ = s.store.RecordChildParentNotificationErrorAtSeq(ctx, item.ChildAttemptID, item.NotifSeq, errBusUnavailable.Error(), nowMs)
		return childNotifDeferredError
	}
	if parentTask.ArchivedAt != nil || ((s.bus == nil || !s.bus.Configured()) && parentTask.State == protocol.TaskStateCancelled) {
		reason := "parent task cancelled"
		if parentTask.ArchivedAt != nil {
			reason = "parent task archived"
		}
		_ = s.store.MarkChildParentNotificationSkippedAtSeq(ctx, item.ChildAttemptID, item.NotifSeq, reason)
		handledAttempts[item.ChildAttemptID] = true
		return childNotifDone
	}

	childTask, err := s.store.GetTask(ctx, item.ChildTaskID)
	if errors.Is(err, store.ErrNotFound) {
		_ = s.store.MarkChildParentNotificationSkippedAtSeq(ctx, item.ChildAttemptID, item.NotifSeq, "child task deleted")
		handledAttempts[item.ChildAttemptID] = true
		return childNotifDone
	}
	if err != nil {
		_ = s.store.RecordChildParentNotificationErrorAtSeq(ctx, item.ChildAttemptID, item.NotifSeq, err.Error(), nowMs)
		return childNotifDeferredError
	}
	if childTask.ArchivedAt != nil {
		_ = s.store.MarkChildParentNotificationSkippedAtSeq(ctx, item.ChildAttemptID, item.NotifSeq, "child task archived")
		handledAttempts[item.ChildAttemptID] = true
		return childNotifDone
	}

	// If this notification was already bound to an immutable receipt_batch_key before a crash/retry,
	// replay that exact locked cohort without recomputing barrier membership!
	if batchKey := strings.TrimSpace(item.ReceiptBatchKey); batchKey != "" {
		if strings.HasPrefix(batchKey, "child_barrier_receipt:") {
			lockedRows, bErr := s.store.ListPendingChildNotificationsByBatchKey(ctx, item.ParentTaskID, batchKey)
			if bErr != nil {
				_ = s.store.RecordChildParentNotificationErrorAtSeq(ctx, item.ChildAttemptID, item.NotifSeq, bErr.Error(), nowMs)
				return childNotifDeferredError
			}
			batch := make([]store.PendingChildParentNotification, 0, len(lockedRows))
			for _, n := range lockedRows {
				if !handledAttempts[n.ChildAttemptID] {
					batch = append(batch, n)
				}
			}
			if len(batch) == 0 {
				return childNotifDone
			}
			group := strings.TrimSpace(childTask.BarrierGroup)
			if group == "" {
				group = "default"
			}
			eval, _ := s.store.EvaluateChildBarrierGroup(ctx, item.ParentTaskID, group)
			return s.deliverBarrierBatchNotificationWithKey(ctx, item.ParentTaskID, group, batchKey, eval, batch, nowMs, handledAttempts)
		}
		return s.deliverSingleChildNotification(ctx, item, nowMs, handledAttempts)
	}

	// Hold silently while this child has an unfinished review_gate or active outgoing pipeline edge.
	if locked, lErr := s.store.TaskHasLockedParentBypassGate(ctx, item.ChildTaskID); lErr == nil && locked {
		return childNotifHeld
	}

	// Fan-in barrier cohort evaluation: hold silently until all unarchived siblings in the group settle,
	// or short-circuit immediately if any sibling failed / needs_verification / escalated.
	if childTask.SettlePolicy == "barrier" {
		group := strings.TrimSpace(childTask.BarrierGroup)
		if group == "" {
			group = "default"
		}
		eval, eErr := s.store.EvaluateChildBarrierGroup(ctx, item.ParentTaskID, group)
		if eErr != nil {
			_ = s.store.RecordChildParentNotificationErrorAtSeq(ctx, item.ChildAttemptID, item.NotifSeq, eErr.Error(), nowMs)
			return childNotifDeferredError
		}
		if !eval.Ready {
			return childNotifHeld
		}
		batch := make([]store.PendingChildParentNotification, 0, len(eval.ReadyNotifications))
		for _, n := range eval.ReadyNotifications {
			if !handledAttempts[n.ChildAttemptID] {
				batch = append(batch, n)
			}
		}
		if len(batch) == 0 {
			return childNotifHeld
		}
		if len(batch) > 1 {
			return s.deliverBarrierBatchNotification(ctx, item.ParentTaskID, group, eval, batch, nowMs, handledAttempts)
		}
		// Exactly 1 ready item in this barrier batch (e.g. short-circuit [A] or 1-member milestone barrier):
		// determine milestone suppression first so the locked single-item key matches the authoritative send key!
		item = batch[0]
		silentKey := false
		if rcPre, rcErr := s.store.GetAttemptChildResultContext(ctx, item.ChildTaskID, item.ChildAttemptID); rcErr == nil {
			if rcPre.AttemptState == protocol.AttemptSucceeded && !strings.EqualFold(strings.TrimSpace(rcPre.ReviewGateState), "escalated") {
				_, sup, waitForSettlement, gErr := s.store.InspectSingleReturnMilestoneGate(ctx, item.ChildTaskID, item.ParentTaskID, item.ChildAttemptID)
				if gErr != nil {
					_ = s.store.RecordChildParentNotificationErrorAtSeq(ctx, item.ChildAttemptID, item.NotifSeq, gErr.Error(), nowMs)
					return childNotifDeferredError
				}
				if waitForSettlement {
					return childNotifHeld
				}
				silentKey = sup
			}
		}
		singleKey := singleChildReceiptIdempotencyKey(item, silentKey)
		singleSeq := map[string]int64{item.ChildAttemptID: item.NotifSeq}
		if bErr := s.store.BindChildReceiptBatchKeyAtSeq(ctx, item.ParentTaskID, singleKey, []string{item.ChildAttemptID}, singleSeq); bErr != nil {
			if errors.Is(bErr, store.ErrConflict) {
				handledAttempts[item.ChildAttemptID] = true
				return childNotifDone
			}
			_ = s.store.RecordChildParentNotificationErrorAtSeq(ctx, item.ChildAttemptID, item.NotifSeq, bErr.Error(), nowMs)
			return childNotifDeferredError
		}
		item.ReceiptBatchKey = singleKey
	}

	return s.deliverSingleChildNotification(ctx, item, nowMs, handledAttempts)
}

func (s *Server) deliverSingleChildNotification(
	ctx context.Context,
	item store.PendingChildParentNotification,
	nowMs int64,
	handledAttempts map[string]bool,
) childNotifOutcome {
	resCtx, err := s.store.GetAttemptChildResultContext(ctx, item.ChildTaskID, item.ChildAttemptID)
	if errors.Is(err, store.ErrNotFound) {
		_ = s.store.MarkChildParentNotificationSkippedAtSeq(ctx, item.ChildAttemptID, item.NotifSeq, "child task or attempt deleted")
		handledAttempts[item.ChildAttemptID] = true
		return childNotifDone
	}
	if err != nil {
		_ = s.store.RecordChildParentNotificationErrorAtSeq(ctx, item.ChildAttemptID, item.NotifSeq, err.Error(), nowMs)
		return childNotifDeferredError
	}

	var (
		gateID   string
		suppress bool
	)
	lockedSingleKey := strings.TrimSpace(item.ReceiptBatchKey)
	if strings.HasPrefix(lockedSingleKey, "child_milestone_silent:") {
		suppress = true
		gateID, _, _, _ = s.store.InspectSingleReturnMilestoneGate(ctx, item.ChildTaskID, item.ParentTaskID, item.ChildAttemptID)
	} else if lockedSingleKey == "" && resCtx.AttemptState == protocol.AttemptSucceeded && !strings.EqualFold(strings.TrimSpace(resCtx.ReviewGateState), "escalated") {
		var waitForSettlement bool
		var sErr error
		gateID, suppress, waitForSettlement, sErr = s.store.InspectSingleReturnMilestoneGate(ctx, item.ChildTaskID, item.ParentTaskID, item.ChildAttemptID)
		if sErr != nil {
			_ = s.store.RecordChildParentNotificationErrorAtSeq(ctx, item.ChildAttemptID, item.NotifSeq, sErr.Error(), nowMs)
			return childNotifDeferredError
		}
		if waitForSettlement {
			return childNotifHeld
		}
	}

	resCtx.DeliveryAnatomy, resCtx.BoundaryViolations = s.inspectDeliveryAnatomy(
		ctx, resCtx.ChildProjectID, resCtx.DeliveryID, resCtx.FolderChanges, resCtx.AllowedFiles, resCtx.ChildRole,
	)

	meta := buildChildResultMeta(resCtx)
	meta.ChildAttemptID = item.ChildAttemptID
	promptMsg := formatChildResultWakeMessage(resCtx)

	if s.bus != nil && s.bus.Configured() && !s.bus.Enabled() {
		_ = s.store.RecordChildParentNotificationErrorAtSeq(ctx, item.ChildAttemptID, item.NotifSeq, errBusUnavailable.Error(), nowMs)
		return childNotifDeferredError
	}
	if s.bus != nil && s.bus.Enabled() {
		childTask, gErr := s.store.GetTask(ctx, item.ChildTaskID)
		if errors.Is(gErr, store.ErrNotFound) {
			_ = s.store.MarkChildParentNotificationSkippedAtSeq(ctx, item.ChildAttemptID, item.NotifSeq, "child task deleted")
			handledAttempts[item.ChildAttemptID] = true
			return childNotifDone
		}
		if gErr != nil {
			_ = s.store.RecordChildParentNotificationErrorAtSeq(ctx, item.ChildAttemptID, item.NotifSeq, gErr.Error(), nowMs)
			return childNotifDeferredError
		}
		if childTask.ArchivedAt != nil {
			_ = s.store.MarkChildParentNotificationSkippedAtSeq(ctx, item.ChildAttemptID, item.NotifSeq, "child task archived")
			handledAttempts[item.ChildAttemptID] = true
			return childNotifDone
		}
		if _, pPreErr := s.store.GetTask(ctx, item.ParentTaskID); errors.Is(pPreErr, store.ErrNotFound) {
			_ = s.store.MarkChildParentNotificationSkippedAtSeq(ctx, item.ChildAttemptID, item.NotifSeq, "parent task deleted")
			handledAttempts[item.ChildAttemptID] = true
			return childNotifDone
		}
		// Ensure both mailboxes exist before acquiring childReceiptLocks so lock order stays strictly taskSyncLocks -> childReceiptLocks.
		if err := s.bus.SyncTaskFromStoreErr(ctx, item.ChildTaskID); err != nil {
			_ = s.store.RecordChildParentNotificationErrorAtSeq(ctx, item.ChildAttemptID, item.NotifSeq, err.Error(), nowMs)
			return childNotifDeferredError
		}
		if err := s.bus.SyncTaskFromStoreErr(ctx, item.ParentTaskID); err != nil {
			_ = s.store.RecordChildParentNotificationErrorAtSeq(ctx, item.ChildAttemptID, item.NotifSeq, err.Error(), nowMs)
			return childNotifDeferredError
		}
		return s.withChildReceiptLock(item.ParentTaskID, func() (childNotifOutcome, string) {
			parentTask, pErr := s.store.GetTask(ctx, item.ParentTaskID)
			if errors.Is(pErr, store.ErrNotFound) {
				_ = s.store.MarkChildParentNotificationSkippedAtSeq(ctx, item.ChildAttemptID, item.NotifSeq, "parent task deleted")
				handledAttempts[item.ChildAttemptID] = true
				return childNotifDone, ""
			}
			if pErr != nil {
				_ = s.store.RecordChildParentNotificationErrorAtSeq(ctx, item.ChildAttemptID, item.NotifSeq, pErr.Error(), nowMs)
				return childNotifDeferredError, ""
			}
			if parentTask.ArchivedAt != nil {
				_ = s.store.MarkChildParentNotificationSkippedAtSeq(ctx, item.ChildAttemptID, item.NotifSeq, "parent task archived")
				handledAttempts[item.ChildAttemptID] = true
				return childNotifDone, ""
			}
			parentStopped, stopErr := s.suppressChildReceiptAfterStop(ctx, item.ParentTaskID, item)
			if stopErr != nil {
				_ = s.store.RecordChildParentNotificationErrorAtSeq(ctx, item.ChildAttemptID, item.NotifSeq, stopErr.Error(), nowMs)
				return childNotifDeferredError, ""
			}
			idempKey := lockedSingleKey
			if idempKey != "" {
				// Persisted receipt_batch_key is strictly authoritative across crash/retry replays!
				if strings.HasPrefix(idempKey, "child_milestone_silent:") {
					suppress = true
				} else if strings.HasPrefix(idempKey, "child_receipt:") {
					suppress = false
					gateID = ""
				}
			} else {
				idempKey = singleChildReceiptIdempotencyKey(item, suppress)
			}
			if !suppress && !parentStopped {
				if needsVerify, vErr := s.store.TaskNeedsVerification(ctx, item.ParentTaskID); vErr == nil && needsVerify {
					_ = s.store.RecordChildParentNotificationErrorAtSeq(ctx, item.ChildAttemptID, item.NotifSeq, "parent task requires verification before wakeup", nowMs)
					return childNotifDeferredError, ""
				}
			}
			noWake := suppress || parentStopped
			singleSeq := map[string]int64{item.ChildAttemptID: item.NotifSeq}
			if bErr := s.store.BindChildReceiptBatchKeyAtSeq(ctx, item.ParentTaskID, idempKey, []string{item.ChildAttemptID}, singleSeq); bErr != nil {
				if errors.Is(bErr, store.ErrConflict) {
					handledAttempts[item.ChildAttemptID] = true
					return childNotifDone, ""
				}
				_ = s.store.RecordChildParentNotificationErrorAtSeq(ctx, item.ChildAttemptID, item.NotifSeq, bErr.Error(), nowMs)
				return childNotifDeferredError, ""
			}
			env := s.buildAuthoritativeTaskEnvelope(ctx, childTask, true)
			extra := map[string]any{
				"kind":          "child_receipt",
				"child_receipt": meta,
			}
			if noWake {
				extra["no_wake"] = true
			}
			if suppress {
				extra["suppressed_by_wake_gate"] = gateID
			}
			if parentStopped {
				extra["suppressed_reason"] = "parent_cancelled"
			}
			metaRaw := mergeAuthoritativeBusMeta(nil, env, nil, extra)
			sayResp, err := s.bus.Say(ctx, busSayRequest{
				ToMailboxID:     taskMailboxID(item.ParentTaskID),
				FromMailboxID:   taskMailboxID(item.ChildTaskID),
				Priority:        "normal",
				NoWake:          noWake,
				SkipStandbyWake: true,
				Body:            promptMsg,
				Meta:            metaRaw,
				IdempotencyKey:  idempKey,
			})
			if err != nil {
				_ = s.store.RecordChildParentNotificationErrorAtSeq(ctx, item.ChildAttemptID, item.NotifSeq, err.Error(), nowMs)
				log.Printf("hub: child mailbox receipt %s -> parent %s deferred for retry: %v", item.ChildAttemptID, item.ParentTaskID, err)
				return childNotifDeferredError, ""
			}
			wakeMsgID := ""
			if !noWake && !sayResp.Deduplicated {
				wakeMsgID = sayResp.Message.MsgID
			}
			if sayResp.Deduplicated {
				if strings.TrimSpace(sayResp.Message.Body) != "" {
					promptMsg = sayResp.Message.Body
				}
				if isNoWakeMetaRaw(sayResp.Message.Meta) {
					noWake = true
				}
				var origSingle struct {
					SuppressedGate string                    `json:"suppressed_by_wake_gate"`
					ChildReceipt   *protocol.ChildResultMeta `json:"child_receipt"`
				}
				if len(sayResp.Message.Meta) > 0 && json.Unmarshal(sayResp.Message.Meta, &origSingle) == nil {
					if origSingle.SuppressedGate != "" && gateID == "" {
						gateID = origSingle.SuppressedGate
					}
					if origSingle.ChildReceipt != nil {
						meta = *origSingle.ChildReceipt
					}
				}
			}
			if latestChild, lcErr := s.store.GetTask(ctx, item.ChildTaskID); errors.Is(lcErr, store.ErrNotFound) || (lcErr == nil && latestChild.ArchivedAt != nil) {
				_, _ = s.bus.SuppressMessagesWake(ctx, taskMailboxID(item.ParentTaskID), []string{sayResp.Message.MsgID})
				_ = s.store.MarkChildParentNotificationSkippedAtSeq(ctx, item.ChildAttemptID, item.NotifSeq, "child task archived")
				handledAttempts[item.ChildAttemptID] = true
				return childNotifDone, ""
			}
			if !noWake {
				if stopped, err := s.suppressChildReceiptAfterStop(ctx, item.ParentTaskID, item); err == nil && stopped {
					parentStopped = true
					noWake = true
					wakeMsgID = ""
					_, _ = s.bus.SuppressMessagesWake(ctx, taskMailboxID(item.ParentTaskID), []string{sayResp.Message.MsgID})
				}
			}
			meta.MsgID = sayResp.Message.MsgID
			skipReason := ""
			if suppress {
				skipReason = "suppressed duplicate single return via milestone wake_gate " + gateID
			} else if parentStopped {
				skipReason = "parent task cancelled (retained in mailbox)"
			}
			ev, inserted, cErr := s.store.CommitChildMailboxReceipt(ctx, store.ChildReceiptCommitParams{
				ReceiptKey:        idempKey,
				ParentTaskID:      item.ParentTaskID,
				ProjectID:         parentTask.ProjectID,
				ActorID:           "child:" + item.ChildTaskID,
				ChildAttemptIDs:   []string{item.ChildAttemptID},
				NotifSeqByAttempt: singleSeq,
				MarkSkipped:       suppress || parentStopped,
				SkipReason:        skipReason,
				Payload: protocol.ChildReceiptTimelinePayload{
					ReceiptID:            idempKey,
					MsgID:                sayResp.Message.MsgID,
					ParentTaskID:         item.ParentTaskID,
					ChildAttemptID:       item.ChildAttemptID,
					ChildAttemptIDs:      []string{item.ChildAttemptID},
					NoWake:               noWake,
					SuppressedByWakeGate: gateID,
					Body:                 promptMsg,
					BodiesByChildTaskID:  map[string]string{item.ChildTaskID: promptMsg},
					BodiesByAttemptID:    map[string]string{item.ChildAttemptID: promptMsg},
					ChildResult:          &meta,
				},
				NowMs: nowMs,
			})
			if cErr != nil {
				if errors.Is(cErr, store.ErrConflict) {
					_, _ = s.bus.SuppressMessagesWake(ctx, taskMailboxID(item.ParentTaskID), []string{sayResp.Message.MsgID})
					handledAttempts[item.ChildAttemptID] = true
					return childNotifDone, ""
				}
				_ = s.store.RecordChildParentNotificationErrorAtSeq(ctx, item.ChildAttemptID, item.NotifSeq, cErr.Error(), nowMs)
				return childNotifDeferredError, wakeMsgID
			}
			if inserted && ev.Seq > 0 {
				s.broker.Broadcast(ev)
			}
			handledAttempts[item.ChildAttemptID] = true
			return childNotifDone, wakeMsgID
		})
	}

	if suppress {
		_ = s.store.RecordChildParentNotificationErrorAtSeq(ctx, item.ChildAttemptID, item.NotifSeq, errBusUnavailable.Error(), nowMs)
		return childNotifDeferredError
	}

	// Fallback ONLY when busd is disabled (--disable-bus).
	_, _, _, code, fErr := s.followupTaskInternal(
		ctx,
		item.ParentTaskID,
		protocol.FollowupTaskRequest{
			Message: promptMsg,
			Mode:    protocol.FollowupModeQueue,
		},
		followupTaskOptions{
			TriggerKind: protocol.TriggerChildResult,
			ActorKind:   protocol.ActorSystem,
			ActorID:     "child:" + item.ChildTaskID,
			PayloadExtra: map[string]any{
				"childResult": meta,
			},
			ChildNotif: &store.ChildNotificationDelivery{
				ChildAttemptID:    item.ChildAttemptID,
				NotifSeqByAttempt: map[string]int64{item.ChildAttemptID: item.NotifSeq},
			},
		},
	)
	if fErr != nil {
		if code == "ERR_TASK_NOT_FOUND" || code == "ERR_TASK_ARCHIVED" {
			_ = s.store.MarkChildParentNotificationSkippedAtSeq(ctx, item.ChildAttemptID, item.NotifSeq, fErr.Error())
			handledAttempts[item.ChildAttemptID] = true
			return childNotifDone
		}
		if ctx.Err() != nil {
			return childNotifDeferredError
		}
		_ = s.store.RecordChildParentNotificationErrorAtSeq(ctx, item.ChildAttemptID, item.NotifSeq, fErr.Error(), nowMs)
		log.Printf("hub: deliver child notification %s -> parent %s deferred for retry (%s): %v", item.ChildAttemptID, item.ParentTaskID, code, fErr)
		return childNotifDeferredError
	}
	handledAttempts[item.ChildAttemptID] = true
	return childNotifDone
}

func (s *Server) deliverBarrierBatchNotification(
	ctx context.Context,
	parentTaskID, barrierGroup string,
	eval store.BarrierGroupEvaluation,
	batch []store.PendingChildParentNotification,
	nowMs int64,
	handledAttempts map[string]bool,
) childNotifOutcome {
	return s.deliverBarrierBatchNotificationWithKey(ctx, parentTaskID, barrierGroup, "", eval, batch, nowMs, handledAttempts)
}

func (s *Server) deliverBarrierBatchNotificationWithKey(
	ctx context.Context,
	parentTaskID, barrierGroup, lockedKey string,
	eval store.BarrierGroupEvaluation,
	batch []store.PendingChildParentNotification,
	nowMs int64,
	handledAttempts map[string]bool,
) childNotifOutcome {
	contexts := make([]store.ChildResultContext, 0, len(batch))
	attemptIDs := make([]string, 0, len(batch))
	notifSeqByAttempt := make(map[string]int64, len(batch))
	kohortTokens := make([]string, 0, len(batch))
	metas := make([]protocol.ChildResultMeta, 0, len(batch))

	for _, n := range batch {
		resCtx, err := s.store.GetAttemptChildResultContext(ctx, n.ChildTaskID, n.ChildAttemptID)
		if errors.Is(err, store.ErrNotFound) {
			_ = s.store.MarkChildParentNotificationSkippedAtSeq(ctx, n.ChildAttemptID, n.NotifSeq, "child task or attempt deleted")
			handledAttempts[n.ChildAttemptID] = true
			continue
		}
		if err != nil {
			_ = s.store.RecordChildParentNotificationErrorAtSeq(ctx, n.ChildAttemptID, n.NotifSeq, err.Error(), nowMs)
			return childNotifDeferredError
		}
		resCtx.DeliveryAnatomy, resCtx.BoundaryViolations = s.inspectDeliveryAnatomy(
			ctx, resCtx.ChildProjectID, resCtx.DeliveryID, resCtx.FolderChanges, resCtx.AllowedFiles, resCtx.ChildRole,
		)
		contexts = append(contexts, resCtx)
		attemptIDs = append(attemptIDs, n.ChildAttemptID)
		notifSeqByAttempt[n.ChildAttemptID] = n.NotifSeq
		if n.ChildState == protocol.AttemptExpired {
			kohortTokens = append(kohortTokens, fmt.Sprintf("%s:expired:%d", n.ChildAttemptID, n.NotifSeq))
		} else {
			kohortTokens = append(kohortTokens, n.ChildAttemptID)
		}
		m := buildChildResultMeta(resCtx)
		m.ChildAttemptID = n.ChildAttemptID
		metas = append(metas, m)
	}
	if len(contexts) == 0 {
		return childNotifDone
	}

	promptMsg := formatMergedBarrierWakeMessage(barrierGroup, eval, contexts)
	bodiesByChildTask := make(map[string]string, len(contexts))
	bodiesByAttempt := make(map[string]string, len(contexts))
	for idx, rc := range contexts {
		fullChildBody := formatChildResultWakeMessage(rc)
		if rc.ChildTaskID != "" {
			bodiesByChildTask[rc.ChildTaskID] = fullChildBody
		}
		if idx < len(attemptIDs) && attemptIDs[idx] != "" {
			bodiesByAttempt[attemptIDs[idx]] = fullChildBody
		}
	}

	if s.bus != nil && s.bus.Configured() && !s.bus.Enabled() {
		_ = s.store.RecordChildParentNotificationsErrorAtSeq(ctx, attemptIDs, notifSeqByAttempt, errBusUnavailable.Error(), nowMs)
		return childNotifDeferredError
	}
	if s.bus != nil && s.bus.Enabled() {
		firstChildID := contexts[0].ChildTaskID
		firstChildTask, gErr := s.store.GetTask(ctx, firstChildID)
		if gErr != nil && !errors.Is(gErr, store.ErrNotFound) {
			_ = s.store.RecordChildParentNotificationsErrorAtSeq(ctx, attemptIDs, notifSeqByAttempt, gErr.Error(), nowMs)
			return childNotifDeferredError
		}
		if _, pPreErr := s.store.GetTask(ctx, parentTaskID); errors.Is(pPreErr, store.ErrNotFound) {
			for _, aid := range attemptIDs {
				_ = s.store.MarkChildParentNotificationSkippedAtSeq(ctx, aid, notifSeqByAttempt[aid], "parent task deleted")
				handledAttempts[aid] = true
			}
			return childNotifDone
		}
		// Ensure mailboxes exist before acquiring childReceiptLocks so lock order stays strictly taskSyncLocks -> childReceiptLocks.
		_ = s.bus.SyncTaskFromStoreErr(ctx, firstChildID)
		if err := s.bus.SyncTaskFromStoreErr(ctx, parentTaskID); err != nil {
			_ = s.store.RecordChildParentNotificationsErrorAtSeq(ctx, attemptIDs, notifSeqByAttempt, err.Error(), nowMs)
			return childNotifDeferredError
		}
		return s.withChildReceiptLock(parentTaskID, func() (childNotifOutcome, string) {
			parentTask, pErr := s.store.GetTask(ctx, parentTaskID)
			if errors.Is(pErr, store.ErrNotFound) {
				for _, aid := range attemptIDs {
					_ = s.store.MarkChildParentNotificationSkippedAtSeq(ctx, aid, notifSeqByAttempt[aid], "parent task deleted")
					handledAttempts[aid] = true
				}
				return childNotifDone, ""
			}
			if pErr != nil {
				_ = s.store.RecordChildParentNotificationsErrorAtSeq(ctx, attemptIDs, notifSeqByAttempt, pErr.Error(), nowMs)
				return childNotifDeferredError, ""
			}
			if parentTask.ArchivedAt != nil {
				for _, aid := range attemptIDs {
					_ = s.store.MarkChildParentNotificationSkippedAtSeq(ctx, aid, notifSeqByAttempt[aid], "parent task archived")
					handledAttempts[aid] = true
				}
				return childNotifDone, ""
			}
			parentStopped, stopErr := s.suppressChildReceiptAfterStop(ctx, parentTaskID, batch...)
			if stopErr != nil {
				_ = s.store.RecordChildParentNotificationsErrorAtSeq(ctx, attemptIDs, notifSeqByAttempt, stopErr.Error(), nowMs)
				return childNotifDeferredError, ""
			}
			if !parentStopped {
				if needsVerify, vErr := s.store.TaskNeedsVerification(ctx, parentTaskID); vErr == nil && needsVerify {
					_ = s.store.RecordChildParentNotificationsErrorAtSeq(ctx, attemptIDs, notifSeqByAttempt, "parent task requires verification before wakeup", nowMs)
					return childNotifDeferredError, ""
				}
			}
			idempKey := strings.TrimSpace(lockedKey)
			if idempKey == "" {
				sortedIDs := append([]string(nil), kohortTokens...)
				sort.Strings(sortedIDs)
				sum := sha256.Sum256([]byte(strings.Join(sortedIDs, ",")))
				idempKey = fmt.Sprintf("child_barrier_receipt:%s:%s:%s", parentTaskID, barrierGroup, hex.EncodeToString(sum[:8]))
			}
			if bErr := s.store.BindChildReceiptBatchKeyAtSeq(ctx, parentTaskID, idempKey, attemptIDs, notifSeqByAttempt); bErr != nil {
				if errors.Is(bErr, store.ErrConflict) {
					if strings.TrimSpace(lockedKey) != "" {
						_ = s.store.ResetPendingChildReceiptBatchKey(ctx, parentTaskID, lockedKey)
					}
					// Cohort member was concurrently archived/skipped; let the next evaluation recompute live unarchived members cleanly.
					return childNotifHeld, ""
				}
				_ = s.store.RecordChildParentNotificationsErrorAtSeq(ctx, attemptIDs, notifSeqByAttempt, bErr.Error(), nowMs)
				return childNotifDeferredError, ""
			}
			env := s.buildAuthoritativeTaskEnvelope(ctx, firstChildTask, false)
			maxChildHop := 0
			maxTraceID := ""
			for _, rc := range contexts {
				if bctx, bErr := s.store.GetTaskBusContext(ctx, rc.ChildTaskID); bErr == nil {
					if bctx.AutoHopCount > maxChildHop {
						maxChildHop = bctx.AutoHopCount
						if strings.TrimSpace(bctx.TraceID) != "" {
							maxTraceID = strings.TrimSpace(bctx.TraceID)
						}
					} else if maxTraceID == "" && strings.TrimSpace(bctx.TraceID) != "" {
						maxTraceID = strings.TrimSpace(bctx.TraceID)
					}
				}
			}
			env.AutoHopCount = maxChildHop + 1
			if maxTraceID != "" {
				env.TraceID = maxTraceID
			}
			extra := map[string]any{
				"kind": "child_barrier_receipt",
				"child_barrier_receipt": map[string]any{
					"barrier_group":           barrierGroup,
					"short_circuit":           eval.ShortCircuit,
					"total_count":             eval.TotalCount,
					"in_flight_count":         eval.InFlightCount,
					"child_results":           metas,
					"child_attempt_ids":       attemptIDs,
					"bodies_by_attempt_id":    bodiesByAttempt,
					"bodies_by_child_task_id": bodiesByChildTask,
				},
			}
			if parentStopped {
				extra["no_wake"] = true
				extra["suppressed_reason"] = "parent_cancelled"
			}
			metaRaw := mergeAuthoritativeBusMeta(nil, env, nil, extra)
			sayResp, err := s.bus.Say(ctx, busSayRequest{
				ToMailboxID:     taskMailboxID(parentTaskID),
				FromMailboxID:   taskMailboxID(firstChildID),
				Priority:        "normal",
				NoWake:          parentStopped,
				SkipStandbyWake: true,
				Body:            promptMsg,
				Meta:            metaRaw,
				IdempotencyKey:  idempKey,
			})
			if err != nil {
				_ = s.store.RecordChildParentNotificationsErrorAtSeq(ctx, attemptIDs, notifSeqByAttempt, err.Error(), nowMs)
				log.Printf("hub: deliver barrier mailbox receipt (%s, %d items) -> parent %s deferred: %v", barrierGroup, len(attemptIDs), parentTaskID, err)
				return childNotifDeferredError, ""
			}
			wakeMsgID := ""
			if !parentStopped && !sayResp.Deduplicated {
				wakeMsgID = sayResp.Message.MsgID
			}
			effShortCircuit := eval.ShortCircuit
			if sayResp.Deduplicated {
				if strings.TrimSpace(sayResp.Message.Body) != "" {
					promptMsg = sayResp.Message.Body
				}
				if isNoWakeMetaRaw(sayResp.Message.Meta) {
					parentStopped = true
				}
				var origMeta struct {
					Barrier *struct {
						ShortCircuit        bool                       `json:"short_circuit"`
						ChildResults        []protocol.ChildResultMeta `json:"child_results"`
						BodiesByAttemptID   map[string]string          `json:"bodies_by_attempt_id"`
						BodiesByChildTaskID map[string]string          `json:"bodies_by_child_task_id"`
					} `json:"child_barrier_receipt"`
				}
				if len(sayResp.Message.Meta) > 0 && json.Unmarshal(sayResp.Message.Meta, &origMeta) == nil && origMeta.Barrier != nil {
					effShortCircuit = origMeta.Barrier.ShortCircuit
					if len(origMeta.Barrier.ChildResults) > 0 {
						metas = origMeta.Barrier.ChildResults
					}
					if len(origMeta.Barrier.BodiesByAttemptID) > 0 {
						bodiesByAttempt = origMeta.Barrier.BodiesByAttemptID
					}
					if len(origMeta.Barrier.BodiesByChildTaskID) > 0 {
						bodiesByChildTask = origMeta.Barrier.BodiesByChildTaskID
					}
				}
			}
			if !parentStopped {
				if stopped, err := s.suppressChildReceiptAfterStop(ctx, parentTaskID, batch...); err == nil && stopped {
					parentStopped = true
					wakeMsgID = ""
					_, _ = s.bus.SuppressMessagesWake(ctx, taskMailboxID(parentTaskID), []string{sayResp.Message.MsgID})
				}
			}
			for i := range metas {
				metas[i].MsgID = sayResp.Message.MsgID
			}
			lastMeta := metas[len(metas)-1]
			skipReason := ""
			if parentStopped {
				skipReason = "parent task cancelled (retained in mailbox)"
			}
			ev, inserted, cErr := s.store.CommitChildMailboxReceipt(ctx, store.ChildReceiptCommitParams{
				ReceiptKey:        idempKey,
				ParentTaskID:      parentTaskID,
				ProjectID:         parentTask.ProjectID,
				ActorID:           "barrier:" + barrierGroup,
				ChildAttemptIDs:   attemptIDs,
				NotifSeqByAttempt: notifSeqByAttempt,
				MarkSkipped:       parentStopped,
				SkipReason:        skipReason,
				Payload: protocol.ChildReceiptTimelinePayload{
					ReceiptID:           idempKey,
					MsgID:               sayResp.Message.MsgID,
					ParentTaskID:        parentTaskID,
					ChildAttemptIDs:     attemptIDs,
					BarrierGroup:        barrierGroup,
					BarrierCount:        len(metas),
					ShortCircuit:        effShortCircuit,
					NoWake:              parentStopped,
					Body:                promptMsg,
					BodiesByChildTaskID: bodiesByChildTask,
					BodiesByAttemptID:   bodiesByAttempt,
					ChildResult:         &lastMeta,
					ChildResults:        metas,
				},
				NowMs: nowMs,
			})
			if cErr != nil {
				if errors.Is(cErr, store.ErrConflict) {
					_, _ = s.bus.SuppressMessagesWake(ctx, taskMailboxID(parentTaskID), []string{sayResp.Message.MsgID})
					for _, aid := range attemptIDs {
						handledAttempts[aid] = true
					}
					return childNotifDone, ""
				}
				_ = s.store.RecordChildParentNotificationsErrorAtSeq(ctx, attemptIDs, notifSeqByAttempt, cErr.Error(), nowMs)
				return childNotifDeferredError, wakeMsgID
			}
			if inserted && ev.Seq > 0 {
				s.broker.Broadcast(ev)
			}
			for _, aid := range attemptIDs {
				handledAttempts[aid] = true
			}
			return childNotifDone, wakeMsgID
		})
	}

	payloadExtra := map[string]any{
		"barrierGroup": barrierGroup,
		"barrierCount": len(contexts),
		"childResults": metas,
		"childResult":  metas[len(metas)-1],
	}

	_, _, _, code, fErr := s.followupTaskInternal(
		ctx,
		parentTaskID,
		protocol.FollowupTaskRequest{
			Message: promptMsg,
			Mode:    protocol.FollowupModeQueue,
		},
		followupTaskOptions{
			TriggerKind:  protocol.TriggerChildResult,
			ActorKind:    protocol.ActorSystem,
			ActorID:      "barrier:" + barrierGroup,
			PayloadExtra: payloadExtra,
			ChildNotif: &store.ChildNotificationDelivery{
				ChildAttemptIDs:   attemptIDs,
				NotifSeqByAttempt: notifSeqByAttempt,
			},
		},
	)
	if fErr != nil {
		if code == "ERR_TASK_NOT_FOUND" || code == "ERR_TASK_ARCHIVED" {
			for _, aid := range attemptIDs {
				_ = s.store.MarkChildParentNotificationSkippedAtSeq(ctx, aid, notifSeqByAttempt[aid], fErr.Error())
				handledAttempts[aid] = true
			}
			return childNotifDone
		}
		_ = s.store.RecordChildParentNotificationsErrorAtSeq(ctx, attemptIDs, notifSeqByAttempt, fErr.Error(), nowMs)
		log.Printf("hub: deliver barrier batch (%s, %d items) -> parent %s deferred for retry (%s): %v", barrierGroup, len(attemptIDs), parentTaskID, code, fErr)
		return childNotifDeferredError
	}
	for _, aid := range attemptIDs {
		handledAttempts[aid] = true
	}
	return childNotifDone
}

func buildChildResultMeta(resCtx store.ChildResultContext) protocol.ChildResultMeta {
	summaryText := strings.TrimSpace(resCtx.Reply)
	if summaryText == "" && resCtx.DeliverySummary != "" {
		summaryText = resCtx.DeliverySummary
	}
	if summaryText == "" && resCtx.ErrorDetail != "" {
		summaryText = resCtx.ErrorDetail
	}
	return protocol.ChildResultMeta{
		ChildTaskID:           resCtx.ChildTaskID,
		ChildTitle:            resCtx.ChildTitle,
		ChildRole:             resCtx.ChildRole,
		ChildProjectID:        resCtx.ChildProjectID,
		ChildMachineID:        resCtx.ChildMachineID,
		ChildWorktreePath:     resCtx.ChildWorktreePath,
		ChildState:            resCtx.AttemptState,
		Summary:               truncateWakeSummary(summaryText, 600),
		ErrorDetail:           resCtx.ErrorDetail,
		DeliveryID:            resCtx.DeliveryID,
		FilesChanged:          resCtx.FilesChanged,
		Insertions:            resCtx.Insertions,
		Deletions:             resCtx.Deletions,
		ReviewGateState:       resCtx.ReviewGateState,
		ReviewerTaskID:        resCtx.ReviewerTaskID,
		ReviewRound:           resCtx.ReviewRound,
		ArbiterTaskID:         resCtx.ArbiterTaskID,
		ArbiterRuling:         resCtx.ArbiterRuling,
		ArbiterVerdictSummary: resCtx.ArbiterVerdictSummary,
		DisputeSummary:        resCtx.DisputeSummary,
		BoundaryViolations:    resCtx.BoundaryViolations,
		DeliveryAnatomy:       resCtx.DeliveryAnatomy,
	}
}

func formatReviewGateBadge(rc store.ChildResultContext) string {
	switch rc.ReviewGateState {
	case "approved":
		return fmt.Sprintf("[Review Gate: CONVERGED by %s (round %d) · 待主线程终验]", rc.ReviewerTaskID, rc.ReviewRound)
	case "escalated":
		if strings.TrimSpace(rc.ArbiterTaskID) != "" {
			ruling := strings.TrimSpace(rc.ArbiterRuling)
			if ruling == "" {
				ruling = "split"
			}
			return fmt.Sprintf("[Review Gate: ESCALATED (round %d) · ARBITRATED by %s (%s)]", rc.ReviewRound, strings.TrimSpace(rc.ArbiterTaskID), ruling)
		}
		return fmt.Sprintf("[Review Gate: ESCALATED after %d round(s)]", rc.ReviewRound)
	default:
		return ""
	}
}

func appendWakeGateAndAnatomyDetails(b *strings.Builder, rc store.ChildResultContext) {
	if strings.TrimSpace(rc.DeliveryAnatomy) != "" || len(rc.BoundaryViolations) > 0 {
		b.WriteString("\n客观变更骨架:\n")
		if strings.TrimSpace(rc.DeliveryAnatomy) != "" {
			b.WriteString(strings.TrimSpace(rc.DeliveryAnatomy) + "\n")
		}
		if len(rc.BoundaryViolations) > 0 && !strings.Contains(rc.DeliveryAnatomy, "Boundary violations") {
			fmt.Fprintf(b, "- ⚠️ Boundary violations (outside allowed_files): %s\n", strings.Join(rc.BoundaryViolations, ", "))
		}
	}
	if strings.TrimSpace(rc.ReviewVerdictSummary) != "" && (rc.ReviewGateState == "approved" || rc.ReviewGateState == "escalated") {
		fmt.Fprintf(b, "- 审查意见: %s\n", strings.TrimSpace(rc.ReviewVerdictSummary))
	}
	if strings.TrimSpace(rc.DisputeSummary) != "" {
		fmt.Fprintf(b, "- Worker 争议声明: %s\n", strings.TrimSpace(rc.DisputeSummary))
	}
	if strings.TrimSpace(rc.ArbiterTaskID) != "" || strings.TrimSpace(rc.ArbiterRuling) != "" || strings.TrimSpace(rc.ArbiterVerdictSummary) != "" {
		b.WriteString("\n第三方异构仲裁:\n")
		if strings.TrimSpace(rc.ArbiterTaskID) != "" || strings.TrimSpace(rc.ArbiterRuling) != "" {
			ruling := strings.TrimSpace(rc.ArbiterRuling)
			if ruling == "" {
				ruling = "split"
			}
			if strings.TrimSpace(rc.ArbiterTaskID) != "" {
				fmt.Fprintf(b, "- Arbiter: %s | ruling=%s\n", strings.TrimSpace(rc.ArbiterTaskID), ruling)
			} else {
				fmt.Fprintf(b, "- ruling=%s\n", ruling)
			}
		}
		if strings.TrimSpace(rc.ArbiterVerdictSummary) != "" {
			fmt.Fprintf(b, "- 仲裁意见: %s\n", strings.TrimSpace(rc.ArbiterVerdictSummary))
		}
	}
}

func formatChildResultWakeMessage(rc store.ChildResultContext) string {
	var b strings.Builder
	rolePart := ""
	if strings.TrimSpace(rc.ChildRole) != "" {
		rolePart = fmt.Sprintf(" | role=%s", strings.TrimSpace(rc.ChildRole))
	}
	fmt.Fprintf(&b, "[Orbit 子会话回传] %s (%s%s)\n", rc.ChildTitle, rc.ChildTaskID, rolePart)
	if badge := formatReviewGateBadge(rc); badge != "" {
		fmt.Fprintf(&b, "%s\n", badge)
	}
	fmt.Fprintf(&b, "- 状态: %s\n", rc.AttemptState)
	if rc.DeliveryID != "" || rc.FilesChanged > 0 {
		if rc.DeliveryID != "" {
			fmt.Fprintf(&b, "- 交付: %s (%d files, +%d -%d)\n", rc.DeliveryID, rc.FilesChanged, rc.Insertions, rc.Deletions)
		} else {
			fmt.Fprintf(&b, "- 变更: %d files (+%d -%d)\n", rc.FilesChanged, rc.Insertions, rc.Deletions)
		}
	}
	if rc.ErrorDetail != "" {
		fmt.Fprintf(&b, "- 错误: %s\n", rc.ErrorDetail)
	}
	appendWakeGateAndAnatomyDetails(&b, rc)
	if len(rc.FailedDownstreamNotes) > 0 {
		b.WriteString("- 下游串行流水线异常:\n")
		for _, note := range rc.FailedDownstreamNotes {
			fmt.Fprintf(&b, "  - %s\n", note)
		}
	}
	reply := strings.TrimSpace(rc.Reply)
	if reply == "" {
		reply = strings.TrimSpace(rc.DeliverySummary)
	}
	if reply != "" {
		fmt.Fprintf(&b, "\n结论摘要:\n%s\n", reply)
	}
	fmt.Fprintf(&b, "\n如需查看完整上下文或继续指令，可调用 `orbit_read_child`（child_task_id=%s）或 `orbit_send_child`。", rc.ChildTaskID)
	return b.String()
}

func formatMergedBarrierWakeMessage(barrierGroup string, eval store.BarrierGroupEvaluation, contexts []store.ChildResultContext) string {
	var b strings.Builder
	if eval.ShortCircuit && eval.InFlightCount > 0 {
		fmt.Fprintf(&b, "[Orbit 并行子会话批次提前回传 · 失败/异常短路] barrier=%s (%d/%d 已结束，%d 仍在运行)\n\n",
			barrierGroup, len(contexts), eval.TotalCount, eval.InFlightCount)
	} else {
		fmt.Fprintf(&b, "[Orbit 并行子会话批次已全部收敛] barrier=%s (共 %d 个子会话)\n\n", barrierGroup, len(contexts))
	}
	for i, rc := range contexts {
		rolePart := ""
		if strings.TrimSpace(rc.ChildRole) != "" {
			rolePart = fmt.Sprintf(" | role=%s", strings.TrimSpace(rc.ChildRole))
		}
		fmt.Fprintf(&b, "### %d. %s (%s%s)\n", i+1, rc.ChildTitle, rc.ChildTaskID, rolePart)
		if badge := formatReviewGateBadge(rc); badge != "" {
			fmt.Fprintf(&b, "- %s\n", badge)
		}
		fmt.Fprintf(&b, "- 状态: %s\n", rc.AttemptState)
		if rc.DeliveryID != "" || rc.FilesChanged > 0 {
			if rc.DeliveryID != "" {
				fmt.Fprintf(&b, "- 交付: %s (%d files, +%d -%d)\n", rc.DeliveryID, rc.FilesChanged, rc.Insertions, rc.Deletions)
			} else {
				fmt.Fprintf(&b, "- 变更: %d files (+%d -%d)\n", rc.FilesChanged, rc.Insertions, rc.Deletions)
			}
		}
		if rc.ErrorDetail != "" {
			fmt.Fprintf(&b, "- 错误: %s\n", rc.ErrorDetail)
		}
		appendWakeGateAndAnatomyDetails(&b, rc)
		if len(rc.FailedDownstreamNotes) > 0 {
			for _, note := range rc.FailedDownstreamNotes {
				fmt.Fprintf(&b, "- 下游异常: %s\n", note)
			}
		}
		reply := strings.TrimSpace(rc.Reply)
		if reply == "" {
			reply = strings.TrimSpace(rc.DeliverySummary)
		}
		if reply != "" {
			fmt.Fprintf(&b, "\n结论摘要:\n%s\n", reply)
		}
		b.WriteString("\n")
	}
	b.WriteString("如需查看任一子会话完整上下文或继续指令，可调用 `orbit_read_child` 或 `orbit_send_child`。")
	return b.String()
}

func truncateWakeSummary(s string, maxRunes int) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	return string(runes[:maxRunes]) + "…"
}
