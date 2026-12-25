package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"regexp"
	"strings"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

type pipelineRouteSnapshot struct {
	InputDeliveryID        string                     `json:"inputDeliveryId,omitempty"`
	MachineID              string                     `json:"machineId,omitempty"`
	PartID                 string                     `json:"partId,omitempty"`
	LocationID             string                     `json:"locationId,omitempty"`
	Isolation              protocol.LocationIsolation `json:"isolation,omitempty"`
	RequiredCapability     string                     `json:"requiredCapability,omitempty"`
	Adapter                protocol.Adapter           `json:"adapter,omitempty"`
	Mode                   string                     `json:"mode,omitempty"`
	ExplicitFullPermission bool                       `json:"explicitFullPermission,omitempty"`
	SwarmIdleTimeoutMs     int64                      `json:"swarmIdleTimeoutMs,omitempty"`
}

type terminalAttemptEvent struct {
	TaskID    string
	AttemptID string
	State     protocol.AttemptState
}

var reviewVerdictTagRe = regexp.MustCompile(`(?is)<review_verdict\s+status\s*=\s*["'](approved|changes_requested)["']\s*(?:/>|>(.*?)</review_verdict>)`)

// parseReviewVerdict extracts the final <review_verdict status="approved|changes_requested"> tag
// from Reviewer's assistant reply. Taking the last match avoids false hits when the reviewer
// quotes the verdict template earlier in its prose.
func parseReviewVerdict(reply string) (status string, detail string, ok bool) {
	matches := reviewVerdictTagRe.FindAllStringSubmatch(reply, -1)
	if len(matches) == 0 {
		return "", "", false
	}
	last := matches[len(matches)-1]
	status = strings.ToLower(strings.TrimSpace(last[1]))
	if len(last) > 2 {
		detail = truncateWakeSummary(strings.TrimSpace(last[2]), 1200)
	}
	if detail == "" {
		stripped := strings.TrimSpace(reviewVerdictTagRe.ReplaceAllString(reply, ""))
		if stripped != "" {
			detail = truncateWakeSummary(stripped, 1200)
		}
	}
	return status, detail, true
}

// settleTerminalAttempt runs all durable Wave 2 terminal-attempt orchestrations
// (ReviewGate, pipeline edges, delegation edges, and WakeGate task:<id>=<state> facts)
// and atomically clears attempts.wave2_settled = 1 once all SQLite state transitions complete.
// Idempotent: invoked both asynchronously on terminal outbox commit and by RecoverPendingOrchestration
// across restarts so a crash between terminal DB commit and Wave 2 orchestration never loses events.
func (s *Server) settleTerminalAttempt(ctx context.Context, tev terminalAttemptEvent) {
	if strings.TrimSpace(tev.TaskID) == "" {
		return
	}
	if strings.TrimSpace(tev.AttemptID) != "" {
		shouldSettle, err := s.store.ShouldSettleTerminalAttempt(ctx, tev.AttemptID, tev.State)
		if err != nil || !shouldSettle {
			return
		}
	}
	if tev.State == protocol.AttemptCancelled && tev.AttemptID != "" {
		isCont, err := s.store.IsAttemptCancelledForContinuation(ctx, tev.TaskID, tev.AttemptID)
		if err != nil {
			return
		}
		if isCont {
			_ = s.store.MarkAttemptOrchestrationSettled(ctx, tev.AttemptID)
			return
		}
	}

	ok := true
	if !s.handleReviewGateOnAttemptFinished(ctx, tev) {
		ok = false
	}
	if !s.handlePipelineEdgesOnAttemptFinished(ctx, tev) {
		ok = false
	}
	_, triggeredGates, err := s.signalWakeGateFact(ctx, fmt.Sprintf("task:%s=%s", tev.TaskID, tev.State), fmt.Sprintf("attempt %s ended with %s", tev.AttemptID, tev.State))
	if err != nil {
		log.Printf("hub dag: signalWakeGateFact(task:%s=%s) failed: %v", tev.TaskID, tev.State, err)
		ok = false
	}
	if !s.handleDelegationEdgesOnAttemptFinished(ctx, tev, triggeredGates) {
		ok = false
	}
	if ok && ctx.Err() == nil && strings.TrimSpace(tev.AttemptID) != "" {
		if err := s.store.MarkAttemptOrchestrationSettled(ctx, tev.AttemptID); err != nil {
			log.Printf("hub dag: MarkAttemptOrchestrationSettled(%s) failed: %v", tev.AttemptID, err)
		} else {
			s.retryUndeliveredDelegationEdges(ctx)
			s.triggerChildNotificationDrainAsync()
		}
	}
}

func (s *Server) handleReviewGateOnAttemptFinished(ctx context.Context, ev terminalAttemptEvent) bool {
	if strings.TrimSpace(ev.TaskID) == "" {
		return true
	}
	if ev.State == protocol.AttemptCancelled && ev.AttemptID != "" {
		isCont, err := s.store.IsAttemptCancelledForContinuation(ctx, ev.TaskID, ev.AttemptID)
		if err != nil {
			return false
		}
		if isCont {
			return true
		}
	}

	// Branch 1: Finished task is a Worker governed by a review_gate.
	gate, found, err := s.store.GetReviewGateByWorker(ctx, ev.TaskID)
	if err != nil {
		log.Printf("hub dag: GetReviewGateByWorker(%s) failed: %v", ev.TaskID, err)
		return false
	}
	if found {
		if gate.State != "active" && gate.State != "revising" {
			return true
		}
		if ev.State != protocol.AttemptSucceeded {
			reason := fmt.Sprintf("worker %s attempt %s ended with %s", ev.TaskID, ev.AttemptID, ev.State)
			_, transitioned, mErr := s.store.MarkReviewGateEscalatedForWorkerAttempt(ctx, ev.TaskID, ev.AttemptID, reason)
			if mErr != nil {
				log.Printf("hub dag: MarkReviewGateEscalatedForWorkerAttempt(%s, %s) failed: %v", ev.TaskID, ev.AttemptID, mErr)
				return false
			}
			if !transitioned {
				return true
			}
			s.cancelDownstreamPipeline(ctx, ev.TaskID, reason)
			s.triggerChildNotificationDrainAsync()
			return true
		}

		updatedGate, transitioned, err := s.store.BeginReviewGateRound(ctx, ev.TaskID, ev.AttemptID)
		if err != nil {
			log.Printf("hub dag: BeginReviewGateRound(%s) failed: %v", ev.TaskID, err)
			return false
		}
		if !transitioned {
			return true
		}
		s.executeReviewGatePendingStep(ctx, updatedGate)
		return true
	}

	// Branch 2: Finished task is a sibling Reviewer for a Worker's review_gate.
	gate, found, err = s.store.GetReviewGateByReviewer(ctx, ev.TaskID)
	if err != nil {
		log.Printf("hub dag: GetReviewGateByReviewer(%s) failed: %v", ev.TaskID, err)
		return false
	}
	if !found {
		return true
	}
	if gate.State == "approved" {
		// Idempotent replay safety (wave2_settled = 0): if state='approved' was already persisted
		// (e.g. pre-fix DB or crash between DB commit and settling), ensure the review:<worker>=approved
		// WakeGate fact is signaled before wave2_settled advances to 1.
		if ev.State == protocol.AttemptSucceeded {
			if _, _, fErr := s.signalWakeGateFact(ctx, fmt.Sprintf("review:%s=approved", gate.WorkerTaskID), gate.LastVerdictSummary); fErr != nil {
				log.Printf("hub dag: replay signalWakeGateFact(review:%s=approved) failed: %v", gate.WorkerTaskID, fErr)
				return false
			}
		}
		return true
	}
	if gate.State != "in_review" {
		return true
	}

	if ev.State != protocol.AttemptSucceeded {
		reason := fmt.Sprintf("reviewer %s attempt %s ended with %s", gate.ReviewerTaskID, ev.AttemptID, ev.State)
		if _, _, mErr := s.store.MarkReviewGateEscalated(ctx, gate.WorkerTaskID, reason); mErr != nil {
			log.Printf("hub dag: MarkReviewGateEscalated(%s) failed: %v", gate.WorkerTaskID, mErr)
			return false
		}
		s.cancelDownstreamPipeline(ctx, gate.WorkerTaskID, reason)
		s.triggerChildNotificationDrainAsync()
		return true
	}

	// Scan the FULL untruncated final assistant reply so trailing <review_verdict> tags in long
	// reports (>4000 runes) are never clipped before verdict extraction.
	fullReply, _ := s.store.GetAttemptFullAssistantReply(ctx, ev.AttemptID)
	verdict, detail, ok := parseReviewVerdict(fullReply)
	if !ok {
		verdict = "changes_requested"
		detail = truncateWakeSummary(strings.TrimSpace(fullReply), 1200)
		if detail == "" {
			detail = "Reviewer 未输出 <review_verdict status=\"approved|changes_requested\"> 裁决标签"
		}
	}

	if verdict == "approved" {
		_, transitioned, triggeredGates, busEv, mErr := s.store.MarkReviewGateApprovedWithEvent(ctx, gate.WorkerTaskID, detail)
		if mErr != nil {
			log.Printf("hub dag: MarkReviewGateApproved(%s) failed: %v", gate.WorkerTaskID, mErr)
			return false
		}
		if busEv != nil {
			s.broker.Broadcast(*busEv)
		}
		for _, wg := range triggeredGates {
			s.deliverTriggeredWakeGate(ctx, wg)
		}
		if !transitioned {
			// Concurrent/replayed approval: idempotently ensure the review fact is signaled.
			if gNow, okNow, gErr := s.store.GetReviewGateByWorker(ctx, gate.WorkerTaskID); gErr == nil && okNow && gNow.State == "approved" {
				if _, _, fErr := s.signalWakeGateFact(ctx, fmt.Sprintf("review:%s=approved", gate.WorkerTaskID), detail); fErr != nil {
					log.Printf("hub dag: replay signalWakeGateFact(review:%s=approved) failed: %v", gate.WorkerTaskID, fErr)
					return false
				}
			}
			return true
		}
		if workerAttID, _, hasAtt, aErr := s.store.GetLatestSucceededAttemptForTask(ctx, gate.WorkerTaskID); aErr == nil && hasAtt {
			s.advancePipelineEdgesForTask(ctx, gate.WorkerTaskID, workerAttID)
		}
		s.triggerChildNotificationDrainAsync()
		return true
	}

	// Verdict is changes_requested: loop back to Worker if below max_rounds, else escalate circuit breaker.
	if gate.CurrentRound < gate.MaxRounds {
		updatedGate, transitioned, mErr := s.store.MarkReviewGateRevising(ctx, gate.WorkerTaskID, detail)
		if mErr != nil {
			log.Printf("hub dag: MarkReviewGateRevising(%s) failed: %v", gate.WorkerTaskID, mErr)
			return false
		}
		if !transitioned {
			return true
		}
		s.executeReviewGatePendingStep(ctx, updatedGate)
		return true
	}

	// Circuit breaker: reached max_rounds with changes_requested -> escalate to Parent.
	_, transitioned, mErr := s.store.MarkReviewGateEscalated(ctx, gate.WorkerTaskID, detail)
	if mErr != nil {
		log.Printf("hub dag: MarkReviewGateEscalated(%s) failed: %v", gate.WorkerTaskID, mErr)
		return false
	}
	if !transitioned {
		return true
	}
	s.cancelDownstreamPipeline(ctx, gate.WorkerTaskID, fmt.Sprintf("review gate escalated after %d round(s): %s", gate.CurrentRound, truncateWakeSummary(detail, 240)))
	s.triggerChildNotificationDrainAsync()
	return true
}

// executeReviewGatePendingStep executes and clears a durable review_gate pending_step
// ('spawn_or_wake_reviewer' or 'wake_worker_revise'). Called both immediately after state
// transitions and by StartMaintenance crash recovery.
func (s *Server) executeReviewGatePendingStep(ctx context.Context, initial store.TaskReviewGateRecord) {
	s.dagMu.Lock()
	defer s.dagMu.Unlock()

	gate, found, err := s.store.GetReviewGateByWorker(ctx, initial.WorkerTaskID)
	if err != nil || !found || strings.TrimSpace(gate.PendingStep) == "" {
		return
	}

	switch {
	case gate.State == "in_review" && gate.PendingStep == "spawn_or_wake_reviewer":
		workerTask, wErr := s.store.GetTask(ctx, gate.WorkerTaskID)
		if wErr != nil || workerTask.ArchivedAt != nil || workerTask.State == protocol.TaskStateCancelled {
			reason := fmt.Sprintf("worker task %s unavailable during review step", gate.WorkerTaskID)
			if wErr != nil {
				reason = fmt.Sprintf("load worker task failed: %v", wErr)
			}
			_, _, _ = s.store.MarkReviewGateEscalated(ctx, gate.WorkerTaskID, reason)
			s.cancelDownstreamPipeline(ctx, gate.WorkerTaskID, reason)
			s.triggerChildNotificationDrainAsync()
			return
		}
		workerAttID, _, hasAtt, aErr := s.store.GetLatestSucceededAttemptForTask(ctx, gate.WorkerTaskID)
		if aErr != nil || !hasAtt {
			reason := fmt.Sprintf("worker %s has no succeeded attempt for review round %d", gate.WorkerTaskID, gate.CurrentRound)
			_, _, _ = s.store.MarkReviewGateEscalated(ctx, gate.WorkerTaskID, reason)
			s.cancelDownstreamPipeline(ctx, gate.WorkerTaskID, reason)
			s.triggerChildNotificationDrainAsync()
			return
		}
		resCtx, rErr := s.store.GetAttemptChildResultContext(ctx, gate.WorkerTaskID, workerAttID)
		if rErr != nil {
			reason := fmt.Sprintf("load worker result failed: %v", rErr)
			_, _, _ = s.store.MarkReviewGateEscalated(ctx, gate.WorkerTaskID, reason)
			s.cancelDownstreamPipeline(ctx, gate.WorkerTaskID, reason)
			s.triggerChildNotificationDrainAsync()
			return
		}

		reviewPrompt := buildReviewGateReviewerPrompt(workerTask, resCtx, gate)
		revCfg := map[string]string{}
		if strings.TrimSpace(gate.DesiredConfigJSON) != "" {
			_ = json.Unmarshal([]byte(gate.DesiredConfigJSON), &revCfg)
		}
		var gateParentFull *bool
		if rawFull, has := revCfg["_parent_full_permission"]; has {
			delete(revCfg, "_parent_full_permission")
			v := strings.EqualFold(strings.TrimSpace(rawFull), "true")
			gateParentFull = &v
		}

		// If a previously bound Reviewer was archived, deleted, or cancelled while the worker was
		// revising, clear reviewer_task_id so we spawn a fresh Reviewer instead of failing or skipping review.
		reviewerID := strings.TrimSpace(gate.ReviewerTaskID)
		if reviewerID != "" {
			revTask, rtErr := s.store.GetTask(ctx, reviewerID)
			if rtErr != nil || revTask.ArchivedAt != nil || revTask.State == protocol.TaskStateCancelled {
				_ = s.store.ClearReviewGateReviewer(ctx, gate.WorkerTaskID)
				reviewerID = ""
			}
		}

		if reviewerID == "" {
			delegatedByAttemptID := strings.TrimSpace(workerTask.DelegatedByAttemptID)
			if delegatedByAttemptID == "" && strings.TrimSpace(gate.ParentTaskID) != "" {
				if latestAttID, aErr := s.store.GetLatestAttemptIDForTask(ctx, gate.ParentTaskID); aErr == nil {
					delegatedByAttemptID = strings.TrimSpace(latestAttID)
				}
			}
			notifyFalse := false
			revReq := protocol.CreateTaskRequest{
				Title:                fmt.Sprintf("Review · %s", truncateWakeSummary(workerTask.Title, 48)),
				Goal:                 reviewPrompt,
				ParentTaskID:         gate.ParentTaskID,
				DelegatedByAttemptID: delegatedByAttemptID,
				DelegatedRole:        "reviewer",
				NotifyParent:         &notifyFalse,
				SettlePolicy:         "immediate",
				Adapter:              gate.Adapter,
				Config:               revCfg,
				InputDeliveryID:      resCtx.DeliveryID,
				IdempotencyKey:       fmt.Sprintf("revgate:%s:r%d", gate.WorkerTaskID, gate.CurrentRound),
			}
			// Bind reviewer_task_id and clear pending_step atomically INSIDE store.CreateTask BEFORE
			// attempt.dispatch is sent to the Runner, eliminating the fast-finishing reviewer race.
			_, _, _, _, cErr := s.createTaskInternalWithReviewGate(
				ctx,
				workerTask.ProjectID,
				revReq,
				protocol.ActorSystem,
				"review_gate:"+gate.WorkerTaskID,
				"",
				nil,
				nil,
				nil,
				&store.ReviewGateBindSpec{
					WorkerTaskID:         gate.WorkerTaskID,
					ExpectedRound:        gate.CurrentRound,
					ParentFullPermission: gateParentFull,
				},
			)
			if cErr != nil {
				reason := fmt.Sprintf("failed to spawn reviewer: %v", cErr)
				log.Printf("hub dag: review gate %s spawn reviewer failed: %v", gate.WorkerTaskID, cErr)
				_, _, _ = s.store.MarkReviewGateEscalated(ctx, gate.WorkerTaskID, reason)
				s.cancelDownstreamPipeline(ctx, gate.WorkerTaskID, reason)
				s.triggerChildNotificationDrainAsync()
			}
			return
		}

		// Round 2+: reuse the existing live sibling Reviewer session and clear pending_step atomically.
		_, _, _, _, fErr := s.followupTaskInternalWithReviewGate(
			ctx,
			reviewerID,
			protocol.FollowupTaskRequest{
				Message: reviewPrompt,
				Mode:    protocol.FollowupModeQueue,
			},
			protocol.TriggerFollowup,
			protocol.ActorSystem,
			"review_gate:"+gate.WorkerTaskID,
			map[string]any{
				"reviewInputDeliveryId":  resCtx.DeliveryID,
				"reviewGateWorkerTaskId": gate.WorkerTaskID,
				"reviewGateRound":        gate.CurrentRound,
			},
			nil,
			nil,
			nil,
			nil,
			&store.ReviewGateStepClearSpec{
				WorkerTaskID:        gate.WorkerTaskID,
				ExpectedState:       "in_review",
				ExpectedRound:       gate.CurrentRound,
				ExpectedPendingStep: "spawn_or_wake_reviewer",
			},
		)
		if fErr != nil {
			reason := fmt.Sprintf("failed to send round %d to reviewer %s: %v", gate.CurrentRound, reviewerID, fErr)
			log.Printf("hub dag: review gate %s followup reviewer failed: %v", gate.WorkerTaskID, fErr)
			_, _, _ = s.store.MarkReviewGateEscalated(ctx, gate.WorkerTaskID, reason)
			s.cancelDownstreamPipeline(ctx, gate.WorkerTaskID, reason)
			s.triggerChildNotificationDrainAsync()
		}

	case gate.State == "revising" && gate.PendingStep == "wake_worker_revise":
		prevWorkerAttID, _, _, _ := s.store.GetLatestSucceededAttemptForTask(ctx, gate.WorkerTaskID)
		revisionPrompt := buildReviewGateRevisionPrompt(gate, gate.LastVerdictSummary)
		_, _, _, _, fErr := s.followupTaskInternalWithReviewGate(
			ctx,
			gate.WorkerTaskID,
			protocol.FollowupTaskRequest{
				Message: revisionPrompt,
				Mode:    protocol.FollowupModeQueue,
			},
			protocol.TriggerFollowup,
			protocol.ActorSystem,
			"review_gate:"+gate.ReviewerTaskID,
			map[string]any{
				"reviewGateReviewerTaskId": gate.ReviewerTaskID,
				"reviewGateRound":          gate.CurrentRound,
			},
			nil,
			nil,
			nil,
			nil,
			&store.ReviewGateStepClearSpec{
				WorkerTaskID:           gate.WorkerTaskID,
				ExpectedState:          "revising",
				ExpectedRound:          gate.CurrentRound,
				ExpectedPendingStep:    "wake_worker_revise",
				SkipWorkerAttemptNotif: prevWorkerAttID,
			},
		)
		if fErr != nil {
			reason := fmt.Sprintf("failed to dispatch revision round to worker %s: %v", gate.WorkerTaskID, fErr)
			log.Printf("hub dag: review gate %s revision followup failed: %v", gate.WorkerTaskID, fErr)
			_, _, _ = s.store.MarkReviewGateEscalated(ctx, gate.WorkerTaskID, reason)
			s.cancelDownstreamPipeline(ctx, gate.WorkerTaskID, reason)
			s.triggerChildNotificationDrainAsync()
		}
	}
}

func buildReviewGateReviewerPrompt(workerTask protocol.TaskSummary, resCtx store.ChildResultContext, gate store.TaskReviewGateRecord) string {
	var b strings.Builder
	fmt.Fprintf(&b, "[Orbit Review Gate · Round %d/%d]\n", gate.CurrentRound, gate.MaxRounds)
	fmt.Fprintf(&b, "请审查同级 Worker 会话 `%s`（%s）的第 %d 轮产出。\n\n", workerTask.TaskID, workerTask.Title, gate.CurrentRound)
	fmt.Fprintf(&b, "## Worker 目标\n%s\n\n", strings.TrimSpace(workerTask.Goal))
	if strings.TrimSpace(gate.Rubric) != "" {
		fmt.Fprintf(&b, "## 审查标准（Rubric）\n%s\n\n", strings.TrimSpace(gate.Rubric))
	}
	if resCtx.DeliveryID != "" || resCtx.FilesChanged > 0 {
		if resCtx.DeliveryID != "" {
			fmt.Fprintf(&b, "## 交付变更\n- Delivery ID: `%s` (%d files, +%d -%d)\n\n", resCtx.DeliveryID, resCtx.FilesChanged, resCtx.Insertions, resCtx.Deletions)
		} else {
			fmt.Fprintf(&b, "## 交付变更\n- 变更统计: %d files (+%d -%d)\n\n", resCtx.FilesChanged, resCtx.Insertions, resCtx.Deletions)
		}
	}
	summary := strings.TrimSpace(resCtx.Reply)
	if summary == "" {
		summary = strings.TrimSpace(resCtx.DeliverySummary)
	}
	if summary != "" {
		fmt.Fprintf(&b, "## Worker 本轮结论\n%s\n\n", truncateWakeSummary(summary, 2400))
	}
	b.WriteString("## 裁决输出格式（必须严格遵守）\n")
	b.WriteString("请在回复末尾输出以下 XML 标签之一：\n")
	b.WriteString("- 审查通过：`<review_verdict status=\"approved\">简要通过理由</review_verdict>`（或 `<review_verdict status=\"approved\"/>`）\n")
	b.WriteString("- 需要修改：`<review_verdict status=\"changes_requested\">明确的缺陷清单与修改要求</review_verdict>`\n")
	return b.String()
}

func buildReviewGateRevisionPrompt(gate store.TaskReviewGateRecord, critique string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "[Orbit Review Gate · 第 %d/%d 轮未通过，请按审查意见修改]\n", gate.CurrentRound, gate.MaxRounds)
	fmt.Fprintf(&b, "- Reviewer: `%s`\n", gate.ReviewerTaskID)
	if strings.TrimSpace(gate.Rubric) != "" {
		fmt.Fprintf(&b, "\n## 审查标准（Rubric）\n%s\n", strings.TrimSpace(gate.Rubric))
	}
	fmt.Fprintf(&b, "\n## Reviewer 修改意见\n%s\n", strings.TrimSpace(critique))
	b.WriteString("\n请针对上述意见完成修复并输出修改后的最终结果，Hub 将自动重新提交给 Reviewer 复审。")
	return b.String()
}

func (s *Server) handlePipelineEdgesOnAttemptFinished(ctx context.Context, ev terminalAttemptEvent) bool {
	if strings.TrimSpace(ev.TaskID) == "" {
		return true
	}
	if ev.State == protocol.AttemptCancelled && ev.AttemptID != "" {
		isCont, err := s.store.IsAttemptCancelledForContinuation(ctx, ev.TaskID, ev.AttemptID)
		if err != nil {
			return false
		}
		if isCont {
			return true
		}
	}
	if ev.State == protocol.AttemptSucceeded {
		return s.advancePipelineEdgesForTask(ctx, ev.TaskID, ev.AttemptID)
	}
	if gate, found, gErr := s.store.GetReviewGateByWorker(ctx, ev.TaskID); gErr != nil {
		log.Printf("hub dag: GetReviewGateByWorker(%s) for pipeline failed: %v", ev.TaskID, gErr)
		return false
	} else if found && (gate.State == "active" || gate.State == "in_review" || gate.State == "revising") {
		// While a review gate remains locked, it owns escalation and downstream cancellation
		// (prevents an unrelated in-flight human follow-up failure from cancelling downstream
		// while a queued revision round has not yet executed).
		return true
	}
	return s.cancelDownstreamPipeline(ctx, ev.TaskID, fmt.Sprintf("predecessor %s ended with %s", ev.TaskID, ev.State))
}

func (s *Server) advancePipelineEdgesForTask(ctx context.Context, predTaskID, predAttemptID string) bool {
	s.dagMu.Lock()
	defer s.dagMu.Unlock()

	edges, err := s.store.ListActivePipelineEdgesForTask(ctx, predTaskID)
	if err != nil {
		log.Printf("hub dag: ListActivePipelineEdgesForTask(%s) failed: %v", predTaskID, err)
		return false
	}
	if len(edges) == 0 {
		return true
	}

	if strings.TrimSpace(predAttemptID) == "" {
		if attID, _, hasAtt, aErr := s.store.GetLatestSucceededAttemptForTask(ctx, predTaskID); aErr == nil && hasAtt {
			predAttemptID = attID
		}
	}
	predCtx, _ := s.store.GetAttemptChildResultContext(ctx, predTaskID, predAttemptID)
	if predCtx.ChildTaskID == "" {
		predCtx.ChildTaskID = predTaskID
		if pt, pErr := s.store.GetTask(ctx, predTaskID); pErr == nil {
			predCtx.ChildProjectID = pt.ProjectID
			predCtx.ChildTitle = pt.Title
			predCtx.DeliveryID = pt.LatestDeliveryID
		}
	}

	for _, edge := range edges {
		if err := s.startQueuedPipelineChild(ctx, edge, predCtx); err != nil {
			log.Printf("hub dag: startQueuedPipelineChild(%s -> %s) failed: %v", edge.FromTaskID, edge.ToTaskID, err)
			s.failQueuedPipelineChild(ctx, edge, err.Error())
		}
	}
	return true
}

func (s *Server) failQueuedPipelineChild(ctx context.Context, edge store.WakeupEdgeRecord, reason string) {
	failRes, err := s.store.FailQueuedPipelineChild(ctx, edge.EdgeID, edge.FromTaskID, edge.ToTaskID, reason)
	if err != nil {
		log.Printf("hub dag: FailQueuedPipelineChild(%s -> %s) failed: %v", edge.FromTaskID, edge.ToTaskID, err)
		return
	}
	if len(failRes.Events) > 0 {
		s.broker.Broadcast(failRes.Events...)
		s.notifyChildTaskProgressAsync(failRes.Events)
	}
	affected := append([]string{edge.ToTaskID}, failRes.CancelledDownstreamIDs...)
	for _, cid := range affected {
		if evUpd, uErr := s.store.EmitTaskChildUpdated(ctx, cid, ""); uErr == nil && evUpd != nil {
			s.broker.Broadcast(*evUpd)
		}
		s.syncBusTaskPresenceFromStore(ctx, cid)
	}
	// FailQueuedPipelineChild atomically persisted a durable child_parent_notifications row for
	// edge.ToTaskID itself (and cleared backoff on predecessor if pending), so draining the durable
	// queue guarantees parent delivery across fan-out branches, restarts, and needs_verification gates.
	s.triggerChildNotificationDrainAsync()
}

func (s *Server) startQueuedPipelineChild(ctx context.Context, edge store.WakeupEdgeRecord, predCtx store.ChildResultContext) error {
	childTask, err := s.store.GetTask(ctx, edge.ToTaskID)
	if err != nil {
		return err
	}
	if childTask.ArchivedAt != nil || childTask.State != protocol.TaskStateQueued {
		// Child already settled; reconcile stale edge cleanly via StartQueuedPipelineChild guard.
		_, _ = s.store.StartQueuedPipelineChild(ctx, store.StartQueuedPipelineChildParams{
			EdgeID:     edge.EdgeID,
			PredTaskID: edge.FromTaskID,
			TaskID:     edge.ToTaskID,
		})
		return nil
	}
	proj, err := s.store.GetProject(ctx, childTask.ProjectID)
	if err != nil {
		return err
	}

	var snap pipelineRouteSnapshot
	if strings.TrimSpace(edge.PayloadJSON) != "" {
		_ = json.Unmarshal([]byte(edge.PayloadJSON), &snap)
	}
	reqCap := snap.RequiredCapability
	if reqCap == "" {
		reqCap = childTask.RequiredCapability
	}
	reqAdapter := snap.Adapter
	if reqAdapter == "" {
		reqAdapter = childTask.PreferredAdapter
	}
	route, err := s.resolveExecutionRouteWithLocation(proj, reqCap, reqAdapter, snap.MachineID, snap.PartID, snap.LocationID)
	if err != nil {
		route, err = s.resolveExecutionRoute(proj, reqCap, reqAdapter)
		if err != nil {
			return err
		}
	}
	if err := enforceChildNoDeployGuard(childTask.ParentTaskID, route); err != nil {
		return err
	}
	if _, _, err := s.validateAdapterSupport(route); err != nil {
		return err
	}
	effIso := route.Isolation
	if snap.Isolation != "" && !route.IsPlainFolder {
		effIso = snap.Isolation
	}

	desiredCfg, _ := s.store.GetTaskDesiredConfigMap(ctx, childTask.TaskID)
	if snap.ExplicitFullPermission && strings.TrimSpace(desiredCfg["mode"]) == "" && strings.TrimSpace(snap.Mode) != "" {
		if desiredCfg == nil {
			desiredCfg = map[string]string{}
		}
		desiredCfg["mode"] = protocol.NormalizeFullBypassModeForAdapter(route.Adapter, snap.Mode)
	}
	sameProject := strings.TrimSpace(predCtx.ChildProjectID) != "" &&
		strings.TrimSpace(predCtx.ChildProjectID) == strings.TrimSpace(childTask.ProjectID)
	handoffPrompt := store.BuildPipelineHandoffPrompt(childTask.Goal, predCtx, !sameProject)
	inputDlvID := snap.InputDeliveryID
	if inputDlvID == "" && edge.ForwardDelivery && sameProject && strings.TrimSpace(predCtx.DeliveryID) != "" {
		inputDlvID = strings.TrimSpace(predCtx.DeliveryID)
	}

	triggerPayload := map[string]any{
		"prompt":            handoffPrompt,
		"pipelineFromTask":  edge.FromTaskID,
		"pipelineEdgeId":    edge.EdgeID,
		"pipelineFromState": predCtx.AttemptState,
	}
	if !sameProject {
		triggerPayload["pipelineCrossProject"] = true
	}
	if strings.TrimSpace(predCtx.DeliveryID) != "" {
		triggerPayload["pipelineFromDeliveryId"] = strings.TrimSpace(predCtx.DeliveryID)
	}
	if inputDlvID != "" {
		triggerPayload["pipelineDeliveryId"] = inputDlvID
	}
	if snap.ExplicitFullPermission {
		triggerPayload["explicitFullPermission"] = true
	}
	if snap.SwarmIdleTimeoutMs > 0 {
		triggerPayload["swarmIdleTimeoutMs"] = snap.SwarmIdleTimeoutMs
	}

	var anchorPtr *protocol.ProjectAnchorConfig
	if route.HasAnchor {
		a := route.Anchor
		anchorPtr = &a
	}

	startRes, err := s.store.StartQueuedPipelineChild(ctx, store.StartQueuedPipelineChildParams{
		EdgeID:           edge.EdgeID,
		PredTaskID:       edge.FromTaskID,
		PredAttemptID:    predCtx.AttemptID,
		TaskID:           childTask.TaskID,
		MachineID:        route.MachineID,
		Adapter:          route.Adapter,
		PartID:           route.PartID,
		LocationID:       route.LocationID,
		Isolation:        effIso,
		RouteExplicit:    true,
		DesiredConfig:    desiredCfg,
		Anchor:           anchorPtr,
		AnchorCapability: route.Capability,
		InputDeliveryID:  inputDlvID,
		PinInputDelivery: snap.InputDeliveryID != "",
		Prompt:           handoffPrompt,
		TriggerPayload:   triggerPayload,
		LeaseTTLMs:       s.leaseTTL.Milliseconds(),
		ActorID:          "pipeline:" + edge.FromTaskID,
	})
	if err != nil {
		return err
	}
	if !startRes.Started || startRes.Attempt == nil {
		return nil
	}

	if len(startRes.Events) > 0 {
		s.broker.Broadcast(startRes.Events...)
		if evUpd, uErr := s.store.EmitTaskChildUpdated(ctx, childTask.TaskID, startRes.Attempt.AttemptID); uErr == nil && evUpd != nil {
			s.broker.Broadcast(*evUpd)
		}
	}
	s.syncBusTaskPresenceFromStore(ctx, childTask.TaskID)

	dec, decErr := s.decorateAttemptPromptWithMeta(ctx, *startRes.Attempt, handoffPrompt, nil)
	if decErr != nil {
		_ = s.failUndispatchedAttemptDetached(ctx, startRes.Attempt.AttemptID, "ERR_PIPELINE_PROMPT", decErr.Error())
		return nil
	}
	s.dispatchAttemptRecordWithMeta(ctx, *startRes.Attempt, attemptDispatchMeta{
		promptOverride:      dec.prompt,
		rawPrompt:           handoffPrompt,
		promptPreDecorated:  true,
		hasHebi8Opening:     dec.hasHebi8Opening,
		presenceSeenAt:      dec.presenceSeenAt,
		hebi8InboxShownSeqs: dec.hebi8InboxShownSeqs,
		swarmIdleTimeoutMs:  snap.SwarmIdleTimeoutMs,
	})
	return nil
}

func (s *Server) cancelDownstreamPipeline(ctx context.Context, failedTaskID, reason string) bool {
	cancelledIDs, events, err := s.store.CancelDownstreamPipelineTasks(ctx, failedTaskID, reason)
	if err != nil {
		log.Printf("hub dag: CancelDownstreamPipelineTasks(%s) failed: %v", failedTaskID, err)
		return false
	}
	if len(events) > 0 {
		s.broker.Broadcast(events...)
	}
	for _, cid := range cancelledIDs {
		if evUpd, uErr := s.store.EmitTaskChildUpdated(ctx, cid, ""); uErr == nil && evUpd != nil {
			s.broker.Broadcast(*evUpd)
		}
		s.syncBusTaskPresenceFromStore(ctx, cid)
	}
	if len(cancelledIDs) > 0 {
		s.triggerChildNotificationDrainAsync()
	}
	return true
}

// hasPendingWakeableBusMail reports whether taskID's busd mailbox still holds an unread
// wakeable direct message (closing the async window between child receipt commit and parent wake).
func (s *Server) hasPendingWakeableBusMail(ctx context.Context, taskID string) (bool, error) {
	if s.bus == nil {
		return false, nil
	}
	if s.bus.Configured() && !s.bus.Enabled() {
		return true, errBusUnavailable
	}
	if !s.bus.Enabled() {
		return false, nil
	}
	peek, err := s.bus.PeekUnreadMessages(ctx, taskMailboxID(taskID), 20)
	if err != nil {
		errLower := strings.ToLower(err.Error())
		if strings.Contains(errLower, "not_found") || strings.Contains(errLower, "not found") || strings.Contains(errLower, "(404)") || strings.Contains(errLower, "status 404") {
			return false, nil
		}
		return true, err
	}
	for _, m := range peek.Messages {
		if !isNoWakeMetaRaw(m.Meta) && extractPendingInputIDFromMeta(m.Meta) == "" {
			return true, nil
		}
	}
	return false, nil
}

func (s *Server) tryFireQuietDelegationEdges(ctx context.Context, taskID string) bool {
	hasMail, mErr := s.hasPendingWakeableBusMail(ctx, taskID)
	if mErr != nil {
		log.Printf("hub dag: hasPendingWakeableBusMail(%s) failed: %v", taskID, mErr)
		return false
	}
	if hasMail {
		return true
	}
	edges, err := s.store.FireActiveDelegationEdgesIfQuiet(ctx, taskID)
	if err != nil {
		log.Printf("hub dag: FireActiveDelegationEdgesIfQuiet(%s) failed: %v", taskID, err)
		return false
	}
	for _, edge := range edges {
		s.deliverFiredDelegationEdge(ctx, edge)
	}
	return true
}

func (s *Server) handleDelegationEdgesOnAttemptFinished(ctx context.Context, ev terminalAttemptEvent, triggeredGates []store.WakeGateRecord) bool {
	if strings.TrimSpace(ev.TaskID) == "" {
		return true
	}
	if ev.State == protocol.AttemptCancelled && ev.AttemptID != "" {
		isCont, err := s.store.IsAttemptCancelledForContinuation(ctx, ev.TaskID, ev.AttemptID)
		if err != nil {
			return false
		}
		if isCont {
			return true
		}
	}
	hasMail, mErr := s.hasPendingWakeableBusMail(ctx, ev.TaskID)
	if mErr != nil {
		log.Printf("hub dag: hasPendingWakeableBusMail(%s) failed: %v", ev.TaskID, mErr)
		return false
	}
	if !hasMail {
		edges, err := s.store.FireActiveDelegationEdgesForTask(ctx, ev.TaskID, ev.AttemptID, ev.State)
		if err != nil {
			log.Printf("hub dag: FireActiveDelegationEdgesForTask(%s) failed: %v", ev.TaskID, err)
			return false
		}
		for _, edge := range edges {
			s.deliverFiredDelegationEdge(ctx, edge)
		}
	}
	excludeAncestors := make(map[string]bool, len(triggeredGates))
	for _, g := range triggeredGates {
		if tid, isTask := parseTaskMailboxID(g.TargetMailbox); isTask {
			excludeAncestors[tid] = true
		}
	}
	ancestors, aErr := s.store.ListActiveDelegationAncestors(ctx, ev.TaskID)
	if aErr != nil {
		log.Printf("hub dag: ListActiveDelegationAncestors(%s) failed: %v", ev.TaskID, aErr)
		return false
	}
	ok := true
	for _, aid := range ancestors {
		if excludeAncestors[aid] {
			continue
		}
		if !s.tryFireQuietDelegationEdges(ctx, aid) {
			ok = false
		}
	}
	return ok
}

func (s *Server) deliverFiredDelegationEdge(ctx context.Context, edge store.WakeupEdgeRecord) {
	if !s.bus.Enabled() {
		return
	}
	var edgeMeta struct {
		AttemptID     string                `json:"attemptId"`
		TerminalState protocol.AttemptState `json:"terminalState"`
	}
	if strings.TrimSpace(edge.PayloadJSON) != "" {
		_ = json.Unmarshal([]byte(edge.PayloadJSON), &edgeMeta)
	}

	fromTask, fErr := s.store.GetTask(ctx, edge.FromTaskID)
	if errors.Is(fErr, store.ErrNotFound) {
		_ = s.store.MarkWakeupEdgeBusDelivered(ctx, edge.EdgeID)
		return
	}
	if fErr != nil {
		return
	}
	toTask, tErr := s.store.GetTask(ctx, edge.ToTaskID)
	if errors.Is(tErr, store.ErrNotFound) || (tErr == nil && (toTask.ArchivedAt != nil || toTask.State == protocol.TaskStateCancelled)) {
		_ = s.store.MarkWakeupEdgeBusDelivered(ctx, edge.EdgeID)
		return
	}
	if tErr != nil {
		return
	}

	attID := strings.TrimSpace(edgeMeta.AttemptID)
	termState := edgeMeta.TerminalState
	if attID == "" {
		if latestAtt, _, ok, _ := s.store.GetLatestSucceededAttemptForTask(ctx, fromTask.TaskID); ok {
			attID = latestAtt
		}
	}
	if termState == "" {
		termState = protocol.AttemptState(fromTask.State)
	}

	var resCtx store.ChildResultContext
	if attID != "" {
		resCtx, _ = s.store.GetAttemptChildResultContext(ctx, fromTask.TaskID, attID)
	}
	env := s.buildAuthoritativeTaskEnvelope(ctx, fromTask, true)
	claimCheck := map[string]any{}
	if attID != "" {
		claimCheck["attempt_ref"] = fmt.Sprintf("orbit://task/%s/attempt/%s", fromTask.TaskID, attID)
	}
	dlvID := strings.TrimSpace(resCtx.DeliveryID)
	if dlvID == "" {
		dlvID = strings.TrimSpace(fromTask.LatestDeliveryID)
	}
	if dlvID != "" {
		claimCheck["delivery_id"] = dlvID
	}

	var body strings.Builder
	fmt.Fprintf(&body, "[Orbit 委派任务已完成] %s (%s)\n", fromTask.Title, fromTask.TaskID)
	fmt.Fprintf(&body, "- 项目: %s\n", fromTask.ProjectID)
	fmt.Fprintf(&body, "- 终态: %s\n", termState)
	if dlvID != "" {
		fmt.Fprintf(&body, "- 交付: %s (%d files, +%d -%d)\n", dlvID, resCtx.FilesChanged, resCtx.Insertions, resCtx.Deletions)
	}
	if resCtx.ErrorDetail != "" {
		fmt.Fprintf(&body, "- 错误: %s\n", resCtx.ErrorDetail)
	}
	summary := strings.TrimSpace(resCtx.Reply)
	if summary == "" {
		summary = strings.TrimSpace(resCtx.DeliverySummary)
	}
	if summary != "" {
		fmt.Fprintf(&body, "\n结论摘要:\n%s", truncateWakeSummary(summary, 1200))
	}

	suppressWake := false
	extraMeta := map[string]any{
		"delegation_terminal_state": string(termState),
		"delegated_task_id":         fromTask.TaskID,
	}
	if termState == protocol.AttemptSucceeded {
		gateID, sup, waitForSettlement, sErr := s.store.InspectSingleReturnMilestoneGate(ctx, fromTask.TaskID, toTask.TaskID, attID)
		if sErr != nil {
			log.Printf("hub dag: inspect milestone gate for delegation %s -> %s failed: %v", fromTask.TaskID, toTask.TaskID, sErr)
			return
		}
		if waitForSettlement {
			return
		}
		if sup {
			suppressWake = true
			extraMeta["no_wake"] = true
			extraMeta["suppressed_by_wake_gate"] = gateID
		}
	}
	metaRaw := mergeAuthoritativeBusMeta(nil, env, claimCheck, extraMeta)
	if err := s.bus.SyncTaskFromStoreErr(ctx, fromTask.TaskID); err != nil {
		log.Printf("hub dag: sync delegation source %s failed: %v", fromTask.TaskID, err)
		return
	}
	if err := s.bus.SyncTaskFromStoreErr(ctx, toTask.TaskID); err != nil {
		log.Printf("hub dag: sync delegation target %s failed: %v", toTask.TaskID, err)
		return
	}
	if _, err := s.bus.Say(ctx, busSayRequest{
		ToMailboxID:    taskMailboxID(toTask.TaskID),
		FromMailboxID:  taskMailboxID(fromTask.TaskID),
		Priority:       "normal",
		NoWake:         suppressWake,
		Body:           body.String(),
		Meta:           metaRaw,
		IdempotencyKey: "delegation_edge:" + edge.EdgeID,
	}); err != nil {
		log.Printf("hub dag: delegation wakeup %s -> %s failed: %v", edge.FromTaskID, edge.ToTaskID, err)
		return
	}
	_ = s.store.MarkWakeupEdgeBusDelivered(ctx, edge.EdgeID)
}

// RecoverPendingOrchestration runs startup and periodic maintenance recovery for:
// 0. Terminal non-rollover attempts whose Wave 2 orchestration has not settled (wave2_settled = 0)
// 1. Active pipeline edges whose predecessor already reached terminal state (advance or cascade-cancel)
// 2. Review gates whose next reviewer/worker attempt was interrupted before creation (pending_step != ”)
// 3. Fired top-level delegation edges whose busd delivery failed or was interrupted (bus_delivered = 0)
// 4. Triggered WakeGates whose busd delivery failed or was interrupted (bus_delivered = 0)
func (s *Server) RecoverPendingOrchestration(ctx context.Context) {
	s.recoverUnsettledAttempts(ctx)
	s.recoverPendingPipelineEdges(ctx)
	s.recoverPendingReviewGates(ctx)
	s.recoverQuietDelegationEdges(ctx)
	s.retryUndeliveredDelegationEdges(ctx)
	s.retryUndeliveredWakeGates(ctx)
	s.reconcilePendingTaskReactions(ctx)
}

func (s *Server) recoverQuietDelegationEdges(ctx context.Context) {
	taskIDs, err := s.store.ListActiveDelegationSourceTaskIDs(ctx)
	if err != nil {
		if !errors.Is(err, context.Canceled) {
			log.Printf("hub dag: ListActiveDelegationSourceTaskIDs failed: %v", err)
		}
		return
	}
	for _, tid := range taskIDs {
		if ctx.Err() != nil {
			return
		}
		s.tryFireQuietDelegationEdges(ctx, tid)
	}
}

func (s *Server) recoverUnsettledAttempts(ctx context.Context) {
	unsettled, err := s.store.ListUnsettledAttempts(ctx)
	if err != nil {
		if !errors.Is(err, context.Canceled) {
			log.Printf("hub dag: ListUnsettledAttempts failed: %v", err)
		}
		return
	}
	for _, u := range unsettled {
		if ctx.Err() != nil {
			return
		}
		s.settleTerminalAttempt(ctx, terminalAttemptEvent{
			TaskID:    u.TaskID,
			AttemptID: u.AttemptID,
			State:     u.State,
		})
	}
	if len(unsettled) > 0 && ctx.Err() == nil {
		s.ProcessPendingChildNotifications(ctx)
	}
}

func (s *Server) recoverPendingPipelineEdges(ctx context.Context) {
	items, err := s.store.ListPendingPipelineEdgesForRecovery(ctx)
	if err != nil {
		if !errors.Is(err, context.Canceled) {
			log.Printf("hub dag: ListPendingPipelineEdgesForRecovery failed: %v", err)
		}
		return
	}
	handledPred := map[string]bool{}
	for _, it := range items {
		if ctx.Err() != nil {
			return
		}
		if it.NeedsCancel {
			s.cancelDownstreamPipeline(ctx, it.Edge.FromTaskID, it.CancelReason)
			continue
		}
		if it.NeedsAdvance && !handledPred[it.Edge.FromTaskID] {
			handledPred[it.Edge.FromTaskID] = true
			s.advancePipelineEdgesForTask(ctx, it.Edge.FromTaskID, it.PredAttemptID)
		}
	}
}

func (s *Server) recoverPendingReviewGates(ctx context.Context) {
	gates, err := s.store.ListPendingStepReviewGates(ctx)
	if err != nil {
		if !errors.Is(err, context.Canceled) {
			log.Printf("hub dag: ListPendingStepReviewGates failed: %v", err)
		}
		return
	}
	for _, g := range gates {
		if ctx.Err() != nil {
			return
		}
		s.executeReviewGatePendingStep(ctx, g)
	}
}

func (s *Server) retryUndeliveredDelegationEdges(ctx context.Context) {
	if !s.bus.Enabled() {
		return
	}
	edges, err := s.store.ListUndeliveredFiredDelegationEdges(ctx)
	if err != nil {
		if !errors.Is(err, context.Canceled) {
			log.Printf("hub dag: ListUndeliveredFiredDelegationEdges failed: %v", err)
		}
		return
	}
	for _, e := range edges {
		if ctx.Err() != nil {
			return
		}
		s.deliverFiredDelegationEdge(ctx, e)
	}
}
