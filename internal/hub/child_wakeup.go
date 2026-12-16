package hub

import (
	"context"
	"errors"
	"fmt"
	"log"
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
			s.orchestrateWave2OnTerminal(ctx, tev)
		}

		if len(hebi8MirrorEvents) > 0 {
			s.mirrorHebi8ParticipatedEventsToBus(ctx, hebi8MirrorEvents)
		}

		if triggerDrain || len(terminalEvents) > 0 {
			s.ProcessPendingChildNotifications(ctx)
		}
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
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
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
		_ = s.store.MarkChildParentNotificationSkipped(ctx, item.ChildAttemptID, "parent task deleted")
		handledAttempts[item.ChildAttemptID] = true
		return childNotifDone
	}
	if err != nil {
		_ = s.store.RecordChildParentNotificationError(ctx, item.ChildAttemptID, err.Error(), nowMs)
		return childNotifDeferredError
	}
	if parentTask.ArchivedAt != nil || parentTask.State == protocol.TaskStateCancelled {
		reason := "parent task cancelled"
		if parentTask.ArchivedAt != nil {
			reason = "parent task archived"
		}
		_ = s.store.MarkChildParentNotificationSkipped(ctx, item.ChildAttemptID, reason)
		handledAttempts[item.ChildAttemptID] = true
		return childNotifDone
	}

	childTask, err := s.store.GetTask(ctx, item.ChildTaskID)
	if errors.Is(err, store.ErrNotFound) {
		_ = s.store.MarkChildParentNotificationSkipped(ctx, item.ChildAttemptID, "child task deleted")
		handledAttempts[item.ChildAttemptID] = true
		return childNotifDone
	}
	if err != nil {
		_ = s.store.RecordChildParentNotificationError(ctx, item.ChildAttemptID, err.Error(), nowMs)
		return childNotifDeferredError
	}
	if childTask.ArchivedAt != nil {
		_ = s.store.MarkChildParentNotificationSkipped(ctx, item.ChildAttemptID, "child task archived")
		handledAttempts[item.ChildAttemptID] = true
		return childNotifDone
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
			_ = s.store.RecordChildParentNotificationError(ctx, item.ChildAttemptID, eErr.Error(), nowMs)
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
		// Exactly 1 ready item in this barrier batch: fall through to single delivery for batch[0].
		item = batch[0]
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
		_ = s.store.MarkChildParentNotificationSkipped(ctx, item.ChildAttemptID, "child task or attempt deleted")
		handledAttempts[item.ChildAttemptID] = true
		return childNotifDone
	}
	if err != nil {
		_ = s.store.RecordChildParentNotificationError(ctx, item.ChildAttemptID, err.Error(), nowMs)
		return childNotifDeferredError
	}

	if resCtx.AttemptState == protocol.AttemptSucceeded && !strings.EqualFold(strings.TrimSpace(resCtx.ReviewGateState), "escalated") {
		gateID, suppress, waitWave2, sErr := s.store.InspectSingleReturnMilestoneGate(ctx, item.ChildTaskID, item.ParentTaskID, item.ChildAttemptID)
		if sErr != nil {
			_ = s.store.RecordChildParentNotificationError(ctx, item.ChildAttemptID, sErr.Error(), nowMs)
			return childNotifDeferredError
		}
		if waitWave2 {
			return childNotifHeld
		}
		if suppress {
			if !s.bus.Enabled() {
				_ = s.store.RecordChildParentNotificationError(ctx, item.ChildAttemptID, errBusUnavailable.Error(), nowMs)
				return childNotifDeferredError
			}
			childTask, gErr := s.store.GetTask(ctx, item.ChildTaskID)
			if errors.Is(gErr, store.ErrNotFound) {
				_ = s.store.MarkChildParentNotificationSkipped(ctx, item.ChildAttemptID, "child task deleted")
				handledAttempts[item.ChildAttemptID] = true
				return childNotifDone
			}
			if gErr != nil {
				_ = s.store.RecordChildParentNotificationError(ctx, item.ChildAttemptID, gErr.Error(), nowMs)
				return childNotifDeferredError
			}
			if err := s.bus.SyncTaskFromStoreErr(ctx, item.ChildTaskID); err != nil {
				_ = s.store.RecordChildParentNotificationError(ctx, item.ChildAttemptID, err.Error(), nowMs)
				return childNotifDeferredError
			}
			if err := s.bus.SyncTaskFromStoreErr(ctx, item.ParentTaskID); err != nil {
				_ = s.store.RecordChildParentNotificationError(ctx, item.ChildAttemptID, err.Error(), nowMs)
				return childNotifDeferredError
			}
			env := s.buildAuthoritativeTaskEnvelope(ctx, childTask, true)
			metaRaw := mergeAuthoritativeBusMeta(nil, env, nil, map[string]any{
				"no_wake":                 true,
				"suppressed_by_wake_gate": gateID,
			})
			if _, err := s.bus.Say(ctx, busSayRequest{
				ToMailboxID:    taskMailboxID(item.ParentTaskID),
				FromMailboxID:  taskMailboxID(item.ChildTaskID),
				Priority:       "normal",
				NoWake:         true,
				Body:           formatChildResultWakeMessage(resCtx),
				Meta:           metaRaw,
				IdempotencyKey: "child_milestone_silent:" + item.ChildAttemptID,
			}); err != nil {
				_ = s.store.RecordChildParentNotificationError(ctx, item.ChildAttemptID, err.Error(), nowMs)
				log.Printf("hub: milestone silent child delivery %s -> parent %s deferred for retry: %v", item.ChildAttemptID, item.ParentTaskID, err)
				return childNotifDeferredError
			}
			_ = s.store.MarkChildParentNotificationSkipped(ctx, item.ChildAttemptID, "suppressed duplicate single return via milestone wake_gate "+gateID)
			handledAttempts[item.ChildAttemptID] = true
			return childNotifDone
		}
	}

	meta := buildChildResultMeta(resCtx)
	promptMsg := formatChildResultWakeMessage(resCtx)

	_, _, code, fErr := s.followupTaskWithTrigger(
		ctx,
		item.ParentTaskID,
		protocol.FollowupTaskRequest{
			Message: promptMsg,
			Mode:    protocol.FollowupModeQueue,
		},
		protocol.TriggerChildResult,
		protocol.ActorSystem,
		"child:"+item.ChildTaskID,
		map[string]any{
			"childResult": meta,
		},
		&store.ChildNotificationDelivery{
			ChildAttemptID: item.ChildAttemptID,
		},
	)
	if fErr != nil {
		if code == "ERR_TASK_NOT_FOUND" || code == "ERR_TASK_ARCHIVED" {
			_ = s.store.MarkChildParentNotificationSkipped(ctx, item.ChildAttemptID, fErr.Error())
			handledAttempts[item.ChildAttemptID] = true
			return childNotifDone
		}
		_ = s.store.RecordChildParentNotificationError(ctx, item.ChildAttemptID, fErr.Error(), nowMs)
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
	contexts := make([]store.ChildResultContext, 0, len(batch))
	attemptIDs := make([]string, 0, len(batch))
	metas := make([]protocol.ChildResultMeta, 0, len(batch))

	for _, n := range batch {
		resCtx, err := s.store.GetAttemptChildResultContext(ctx, n.ChildTaskID, n.ChildAttemptID)
		if errors.Is(err, store.ErrNotFound) {
			_ = s.store.MarkChildParentNotificationSkipped(ctx, n.ChildAttemptID, "child task or attempt deleted")
			handledAttempts[n.ChildAttemptID] = true
			continue
		}
		if err != nil {
			_ = s.store.RecordChildParentNotificationError(ctx, n.ChildAttemptID, err.Error(), nowMs)
			return childNotifDeferredError
		}
		contexts = append(contexts, resCtx)
		attemptIDs = append(attemptIDs, n.ChildAttemptID)
		metas = append(metas, buildChildResultMeta(resCtx))
	}
	if len(contexts) == 0 {
		return childNotifDone
	}

	promptMsg := formatMergedBarrierWakeMessage(barrierGroup, eval, contexts)
	payloadExtra := map[string]any{
		"barrierGroup": barrierGroup,
		"barrierCount": len(contexts),
		"childResults": metas,
		"childResult":  metas[len(metas)-1],
	}

	_, _, code, fErr := s.followupTaskWithTrigger(
		ctx,
		parentTaskID,
		protocol.FollowupTaskRequest{
			Message: promptMsg,
			Mode:    protocol.FollowupModeQueue,
		},
		protocol.TriggerChildResult,
		protocol.ActorSystem,
		"barrier:"+barrierGroup,
		payloadExtra,
		&store.ChildNotificationDelivery{
			ChildAttemptIDs: attemptIDs,
		},
	)
	if fErr != nil {
		if code == "ERR_TASK_NOT_FOUND" || code == "ERR_TASK_ARCHIVED" {
			for _, aid := range attemptIDs {
				_ = s.store.MarkChildParentNotificationSkipped(ctx, aid, fErr.Error())
				handledAttempts[aid] = true
			}
			return childNotifDone
		}
		_ = s.store.RecordChildParentNotificationsError(ctx, attemptIDs, fErr.Error(), nowMs)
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
		ChildTaskID:     resCtx.ChildTaskID,
		ChildTitle:      resCtx.ChildTitle,
		ChildRole:       resCtx.ChildRole,
		ChildProjectID:  resCtx.ChildProjectID,
		ChildState:      resCtx.AttemptState,
		Summary:         truncateWakeSummary(summaryText, 600),
		ErrorDetail:     resCtx.ErrorDetail,
		DeliveryID:      resCtx.DeliveryID,
		FilesChanged:    resCtx.FilesChanged,
		Insertions:      resCtx.Insertions,
		Deletions:       resCtx.Deletions,
		ReviewGateState: resCtx.ReviewGateState,
		ReviewerTaskID:  resCtx.ReviewerTaskID,
		ReviewRound:     resCtx.ReviewRound,
	}
}

func formatReviewGateBadge(rc store.ChildResultContext) string {
	switch rc.ReviewGateState {
	case "approved":
		return fmt.Sprintf("[Review Gate: APPROVED by %s (round %d)]", rc.ReviewerTaskID, rc.ReviewRound)
	case "escalated":
		return fmt.Sprintf("[Review Gate: ESCALATED after %d round(s)]", rc.ReviewRound)
	default:
		return ""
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
	if strings.TrimSpace(rc.ReviewVerdictSummary) != "" && (rc.ReviewGateState == "approved" || rc.ReviewGateState == "escalated") {
		fmt.Fprintf(&b, "- 审查意见: %s\n", truncateWakeSummary(rc.ReviewVerdictSummary, 800))
	}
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
		if strings.TrimSpace(rc.ReviewVerdictSummary) != "" && (rc.ReviewGateState == "approved" || rc.ReviewGateState == "escalated") {
			fmt.Fprintf(&b, "- 审查意见: %s\n", truncateWakeSummary(rc.ReviewVerdictSummary, 400))
		}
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
			fmt.Fprintf(&b, "- 摘要: %s\n", truncateWakeSummary(reply, 600))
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
