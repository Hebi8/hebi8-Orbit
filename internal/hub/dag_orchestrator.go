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
	MachineID              string                     `json:"machineId,omitempty"`
	PartID                 string                     `json:"partId,omitempty"`
	LocationID             string                     `json:"locationId,omitempty"`
	Isolation              protocol.LocationIsolation `json:"isolation,omitempty"`
	RequiredCapability     string                     `json:"requiredCapability,omitempty"`
	Adapter                protocol.Adapter           `json:"adapter,omitempty"`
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
		detail = strings.TrimSpace(last[2])
	}
	if detail == "" {
		stripped := strings.TrimSpace(reviewVerdictTagRe.ReplaceAllString(reply, ""))
		if stripped != "" {
			detail = truncateWakeSummary(stripped, 1200)
		}
	}
	return status, detail, true
}

func (s *Server) handleReviewGateOnAttemptFinished(ctx context.Context, ev terminalAttemptEvent) {
	if strings.TrimSpace(ev.TaskID) == "" {
		return
	}

	// Branch 1: Finished task is a Worker governed by a review_gate.
	if gate, found, err := s.store.GetReviewGateByWorker(ctx, ev.TaskID); err == nil && found {
		if gate.State != "active" && gate.State != "revising" {
			return
		}
		if ev.State != protocol.AttemptSucceeded {
			reason := fmt.Sprintf("worker %s attempt %s ended with %s", ev.TaskID, ev.AttemptID, ev.State)
			_, _, _ = s.store.MarkReviewGateEscalated(ctx, ev.TaskID, reason)
			s.cancelDownstreamPipeline(ctx, ev.TaskID, reason)
			return
		}

		updatedGate, transitioned, err := s.store.BeginReviewGateRound(ctx, ev.TaskID)
		if err != nil {
			log.Printf("hub dag: BeginReviewGateRound(%s) failed: %v", ev.TaskID, err)
			return
		}
		if !transitioned {
			return
		}

		workerTask, err := s.store.GetTask(ctx, ev.TaskID)
		if err != nil {
			_, _, _ = s.store.MarkReviewGateEscalated(ctx, ev.TaskID, fmt.Sprintf("load worker task failed: %v", err))
			s.cancelDownstreamPipeline(ctx, ev.TaskID, "review gate worker lookup failed")
			return
		}
		resCtx, err := s.store.GetAttemptChildResultContext(ctx, ev.TaskID, ev.AttemptID)
		if err != nil {
			_, _, _ = s.store.MarkReviewGateEscalated(ctx, ev.TaskID, fmt.Sprintf("load worker result failed: %v", err))
			s.cancelDownstreamPipeline(ctx, ev.TaskID, "review gate worker result lookup failed")
			return
		}

		reviewPrompt := buildReviewGateReviewerPrompt(workerTask, resCtx, updatedGate)
		revCfg := map[string]string{}
		if strings.TrimSpace(updatedGate.DesiredConfigJSON) != "" {
			_ = json.Unmarshal([]byte(updatedGate.DesiredConfigJSON), &revCfg)
		}

		if strings.TrimSpace(updatedGate.ReviewerTaskID) == "" {
			notifyFalse := false
			revReq := protocol.CreateTaskRequest{
				Title:           fmt.Sprintf("Review · %s", truncateWakeSummary(workerTask.Title, 48)),
				Goal:            reviewPrompt,
				ParentTaskID:    updatedGate.ParentTaskID,
				DelegatedRole:   "reviewer",
				NotifyParent:    &notifyFalse,
				SettlePolicy:    "immediate",
				Adapter:         updatedGate.Adapter,
				Config:          revCfg,
				InputDeliveryID: resCtx.DeliveryID,
				IdempotencyKey:  fmt.Sprintf("revgate:%s:r1", updatedGate.WorkerTaskID),
			}
			revResp, _, _, _, cErr := s.createTaskInternalWithGuards(
				ctx,
				workerTask.ProjectID,
				revReq,
				protocol.ActorSystem,
				"review_gate:"+updatedGate.WorkerTaskID,
				"",
				nil,
				nil,
			)
			if cErr != nil {
				reason := fmt.Sprintf("failed to spawn reviewer: %v", cErr)
				log.Printf("hub dag: review gate %s spawn reviewer failed: %v", updatedGate.WorkerTaskID, cErr)
				_, _, _ = s.store.MarkReviewGateEscalated(ctx, updatedGate.WorkerTaskID, reason)
				s.cancelDownstreamPipeline(ctx, updatedGate.WorkerTaskID, reason)
				return
			}
			if bErr := s.store.BindReviewGateReviewer(ctx, updatedGate.WorkerTaskID, revResp.Task.TaskID); bErr != nil {
				log.Printf("hub dag: bind reviewer %s -> worker %s failed: %v", revResp.Task.TaskID, updatedGate.WorkerTaskID, bErr)
			}
			return
		}

		// Round 2+: reuse the existing sibling Reviewer session.
		_, _, _, fErr := s.followupTaskWithTrigger(
			ctx,
			updatedGate.ReviewerTaskID,
			protocol.FollowupTaskRequest{
				Message: reviewPrompt,
				Mode:    protocol.FollowupModeQueue,
			},
			protocol.TriggerFollowup,
			protocol.ActorSystem,
			"review_gate:"+updatedGate.WorkerTaskID,
			map[string]any{
				"reviewInputDeliveryId":  resCtx.DeliveryID,
				"reviewGateWorkerTaskId": updatedGate.WorkerTaskID,
				"reviewGateRound":        updatedGate.CurrentRound,
			},
			nil,
		)
		if fErr != nil {
			reason := fmt.Sprintf("failed to send round %d to reviewer %s: %v", updatedGate.CurrentRound, updatedGate.ReviewerTaskID, fErr)
			log.Printf("hub dag: review gate %s followup reviewer failed: %v", updatedGate.WorkerTaskID, fErr)
			_, _, _ = s.store.MarkReviewGateEscalated(ctx, updatedGate.WorkerTaskID, reason)
			s.cancelDownstreamPipeline(ctx, updatedGate.WorkerTaskID, reason)
		}
		return
	}

	// Branch 2: Finished task is a sibling Reviewer for a Worker's review_gate.
	gate, found, err := s.store.GetReviewGateByReviewer(ctx, ev.TaskID)
	if err != nil || !found || gate.State != "in_review" {
		return
	}

	if ev.State != protocol.AttemptSucceeded {
		reason := fmt.Sprintf("reviewer %s attempt %s ended with %s", gate.ReviewerTaskID, ev.AttemptID, ev.State)
		_, _, _ = s.store.MarkReviewGateEscalated(ctx, gate.WorkerTaskID, reason)
		s.cancelDownstreamPipeline(ctx, gate.WorkerTaskID, reason)
		return
	}

	reply, _ := s.store.GetAttemptAssistantReply(ctx, ev.AttemptID, 4000)
	verdict, detail, ok := parseReviewVerdict(reply)
	if !ok {
		verdict = "changes_requested"
		detail = strings.TrimSpace(reply)
		if detail == "" {
			detail = "Reviewer 未输出 <review_verdict status=\"approved|changes_requested\"> 裁决标签"
		}
	}

	if verdict == "approved" {
		_, transitioned, mErr := s.store.MarkReviewGateApproved(ctx, gate.WorkerTaskID, detail)
		if mErr != nil || !transitioned {
			return
		}
		s.signalWakeGateFact(ctx, fmt.Sprintf("review:%s=approved", gate.WorkerTaskID), detail)
		if workerAttID, _, hasAtt, aErr := s.store.GetLatestSucceededAttemptForTask(ctx, gate.WorkerTaskID); aErr == nil && hasAtt {
			s.advancePipelineEdgesForTask(ctx, gate.WorkerTaskID, workerAttID)
		}
		return
	}

	// Verdict is changes_requested: loop back to Worker if below max_rounds, else escalate circuit breaker.
	if gate.CurrentRound < gate.MaxRounds {
		prevWorkerAttID, _, _, _ := s.store.GetLatestSucceededAttemptForTask(ctx, gate.WorkerTaskID)
		updatedGate, transitioned, mErr := s.store.MarkReviewGateRevising(ctx, gate.WorkerTaskID, detail)
		if mErr != nil || !transitioned {
			return
		}
		revisionPrompt := buildReviewGateRevisionPrompt(updatedGate, detail)
		_, _, _, fErr := s.followupTaskWithTrigger(
			ctx,
			updatedGate.WorkerTaskID,
			protocol.FollowupTaskRequest{
				Message: revisionPrompt,
				Mode:    protocol.FollowupModeQueue,
			},
			protocol.TriggerFollowup,
			protocol.ActorSystem,
			"review_gate:"+updatedGate.ReviewerTaskID,
			map[string]any{
				"reviewGateReviewerTaskId": updatedGate.ReviewerTaskID,
				"reviewGateRound":          updatedGate.CurrentRound,
			},
			nil,
		)
		if fErr != nil {
			reason := fmt.Sprintf("failed to dispatch revision round to worker %s: %v", updatedGate.WorkerTaskID, fErr)
			log.Printf("hub dag: review gate %s revision followup failed: %v", updatedGate.WorkerTaskID, fErr)
			_, _, _ = s.store.MarkReviewGateEscalated(ctx, updatedGate.WorkerTaskID, reason)
			s.cancelDownstreamPipeline(ctx, updatedGate.WorkerTaskID, reason)
			return
		}
		if prevWorkerAttID != "" {
			_ = s.store.MarkChildParentNotificationSkipped(ctx, prevWorkerAttID, fmt.Sprintf("review_gate round %d changes_requested; worker revising", updatedGate.CurrentRound))
		}
		return
	}

	// Circuit breaker: reached max_rounds with changes_requested -> escalate to Parent.
	_, transitioned, mErr := s.store.MarkReviewGateEscalated(ctx, gate.WorkerTaskID, detail)
	if mErr != nil || !transitioned {
		return
	}
	s.cancelDownstreamPipeline(ctx, gate.WorkerTaskID, fmt.Sprintf("review gate escalated after %d round(s): %s", gate.CurrentRound, truncateWakeSummary(detail, 240)))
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

func (s *Server) handlePipelineEdgesOnAttemptFinished(ctx context.Context, ev terminalAttemptEvent) {
	if strings.TrimSpace(ev.TaskID) == "" {
		return
	}
	if ev.State == protocol.AttemptSucceeded {
		s.advancePipelineEdgesForTask(ctx, ev.TaskID, ev.AttemptID)
		return
	}
	s.cancelDownstreamPipeline(ctx, ev.TaskID, fmt.Sprintf("predecessor %s ended with %s", ev.TaskID, ev.State))
}

func (s *Server) advancePipelineEdgesForTask(ctx context.Context, predTaskID, predAttemptID string) {
	edges, err := s.store.FireActivePipelineEdgesForTask(ctx, predTaskID)
	if err != nil {
		log.Printf("hub dag: FireActivePipelineEdgesForTask(%s) failed: %v", predTaskID, err)
		return
	}
	if len(edges) == 0 {
		return
	}

	// Suppress predecessor's standalone parent notification since downstream pipeline child(ren) now own continuation.
	if predAttemptID != "" {
		_ = s.store.MarkChildParentNotificationSkipped(ctx, predAttemptID, "forwarded to downstream pipeline child")
	} else {
		_ = s.store.MarkChildParentNotificationsSkippedByTask(ctx, predTaskID, "forwarded to downstream pipeline child")
	}

	predCtx, _ := s.store.GetAttemptChildResultContext(ctx, predTaskID, predAttemptID)
	for _, edge := range edges {
		if err := s.startQueuedPipelineChild(ctx, edge, predCtx); err != nil {
			log.Printf("hub dag: startQueuedPipelineChild(%s -> %s) failed: %v", edge.FromTaskID, edge.ToTaskID, err)
			s.cancelDownstreamPipeline(ctx, edge.ToTaskID, fmt.Sprintf("failed to launch downstream child: %v", err))
		}
	}
}

func (s *Server) startQueuedPipelineChild(ctx context.Context, edge store.WakeupEdgeRecord, predCtx store.ChildResultContext) error {
	childTask, err := s.store.GetTask(ctx, edge.ToTaskID)
	if err != nil {
		return err
	}
	if childTask.ArchivedAt != nil || childTask.State != protocol.TaskStateQueued {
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
	effIso := route.Isolation
	if snap.Isolation != "" && !route.IsPlainFolder {
		effIso = snap.Isolation
	}

	desiredCfg, _ := s.store.GetTaskDesiredConfigMap(ctx, childTask.TaskID)
	handoffPrompt := buildPipelineHandoffPrompt(childTask.Goal, predCtx)
	inputDlvID := ""
	if edge.ForwardDelivery && strings.TrimSpace(predCtx.DeliveryID) != "" {
		inputDlvID = strings.TrimSpace(predCtx.DeliveryID)
	}

	triggerPayload := map[string]any{
		"prompt":            handoffPrompt,
		"pipelineFromTask":  edge.FromTaskID,
		"pipelineEdgeId":    edge.EdgeID,
		"pipelineFromState": predCtx.AttemptState,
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

	effectivePrompt, presenceSeenAt, hasOpening, decErr := s.decorateAttemptPromptWithMeta(ctx, *startRes.Attempt, handoffPrompt, nil)
	if decErr != nil {
		_ = s.failUndispatchedAttemptDetached(ctx, startRes.Attempt.AttemptID, "ERR_PIPELINE_PROMPT", decErr.Error())
		return decErr
	}
	s.dispatchAttemptRecordWithMeta(ctx, *startRes.Attempt, attemptDispatchMeta{
		promptOverride:     effectivePrompt,
		promptPreDecorated: true,
		hasHebi8Opening:    hasOpening,
		presenceSeenAt:     presenceSeenAt,
		swarmIdleTimeoutMs: snap.SwarmIdleTimeoutMs,
	})
	return nil
}

func buildPipelineHandoffPrompt(childGoal string, predCtx store.ChildResultContext) string {
	var b strings.Builder
	fmt.Fprintf(&b, "[Orbit 流水线前置阶段已完成 · %s (%s)]\n", predCtx.ChildTitle, predCtx.ChildTaskID)
	if predCtx.DeliveryID != "" {
		fmt.Fprintf(&b, "- 前置交付: `%s` (%d files, +%d -%d)\n", predCtx.DeliveryID, predCtx.FilesChanged, predCtx.Insertions, predCtx.Deletions)
	}
	if predCtx.ReviewGateState == "approved" {
		fmt.Fprintf(&b, "- Review Gate: APPROVED by %s (round %d)\n", predCtx.ReviewerTaskID, predCtx.ReviewRound)
	}
	summary := strings.TrimSpace(predCtx.Reply)
	if summary == "" {
		summary = strings.TrimSpace(predCtx.DeliverySummary)
	}
	if summary != "" {
		fmt.Fprintf(&b, "- 前置结论摘要:\n%s\n", truncateWakeSummary(summary, 1600))
	}
	fmt.Fprintf(&b, "- 完整上下文指针: `orbit_read_child(child_task_id=%q)`\n\n", predCtx.ChildTaskID)
	b.WriteString("## 当前阶段任务目标\n")
	b.WriteString(strings.TrimSpace(childGoal))
	return b.String()
}

func (s *Server) cancelDownstreamPipeline(ctx context.Context, failedTaskID, reason string) {
	cancelledIDs, events, err := s.store.CancelDownstreamPipelineTasks(ctx, failedTaskID, reason)
	if err != nil {
		log.Printf("hub dag: CancelDownstreamPipelineTasks(%s) failed: %v", failedTaskID, err)
		return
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
}

func (s *Server) handleDelegationEdgesOnAttemptFinished(ctx context.Context, ev terminalAttemptEvent) {
	if strings.TrimSpace(ev.TaskID) == "" {
		return
	}
	edges, err := s.store.FireActiveDelegationEdgesForTask(ctx, ev.TaskID)
	if err != nil {
		log.Printf("hub dag: FireActiveDelegationEdgesForTask(%s) failed: %v", ev.TaskID, err)
		return
	}
	if len(edges) == 0 || !s.bus.Enabled() {
		return
	}

	fromTask, err := s.store.GetTask(ctx, ev.TaskID)
	if err != nil {
		return
	}
	resCtx, _ := s.store.GetAttemptChildResultContext(ctx, ev.TaskID, ev.AttemptID)
	env := s.buildAuthoritativeTaskEnvelope(ctx, fromTask, true)
	claimCheck := map[string]any{
		"attempt_ref": fmt.Sprintf("orbit://task/%s/attempt/%s", fromTask.TaskID, ev.AttemptID),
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
	fmt.Fprintf(&body, "- 终态: %s\n", ev.State)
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

	metaRaw := mergeAuthoritativeBusMeta(nil, env, claimCheck, map[string]any{
		"delegation_terminal_state": string(ev.State),
		"delegated_task_id":         fromTask.TaskID,
	})
	_ = s.bus.SyncTaskFromStoreErr(ctx, fromTask.TaskID)

	for _, edge := range edges {
		toTask, tErr := s.store.GetTask(ctx, edge.ToTaskID)
		if errors.Is(tErr, store.ErrNotFound) || tErr != nil || toTask.ArchivedAt != nil || toTask.State == protocol.TaskStateCancelled {
			continue
		}
		if err := s.bus.SyncTaskFromStoreErr(ctx, toTask.TaskID); err != nil {
			log.Printf("hub dag: sync delegation target %s failed: %v", toTask.TaskID, err)
			continue
		}
		if _, err := s.bus.Say(ctx, busSayRequest{
			ToMailboxID:    taskMailboxID(toTask.TaskID),
			FromMailboxID:  taskMailboxID(fromTask.TaskID),
			Priority:       "normal",
			Body:           body.String(),
			Meta:           metaRaw,
			IdempotencyKey: "delegation_edge:" + edge.EdgeID,
		}); err != nil {
			log.Printf("hub dag: delegation wakeup %s -> %s failed: %v", edge.FromTaskID, edge.ToTaskID, err)
		}
	}
}
