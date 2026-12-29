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
	Attachments            []protocol.PromptAttachment `json:"attachments,omitempty"`
}

type terminalAttemptEvent struct {
	TaskID    string
	AttemptID string
	State     protocol.AttemptState
}

var (
	reviewVerdictTagRe  = regexp.MustCompile(`(?is)<review_verdict\s+status\s*=\s*["'](approved|changes_requested)["']\s*(?:/>|>(.*?)</review_verdict>)`)
	reviewDisputeTagRe  = regexp.MustCompile(`(?is)<review_dispute>(.*?)</review_dispute>`)
	arbiterVerdictTagRe = regexp.MustCompile(`(?is)<arbiter_verdict\s+ruling\s*=\s*["'](uphold_worker|uphold_reviewer|split)["']\s*(?:/>|>(.*?)</arbiter_verdict>)`)
)

// parseReviewDispute extracts the final non-empty <review_dispute>...</review_dispute> block
// emitted by a revising Worker when Reviewer's blocking demands contradict ClosedDecisions or AllowedFiles.
func parseReviewDispute(reply string) (string, bool) {
	matches := reviewDisputeTagRe.FindAllStringSubmatch(reply, -1)
	for i := len(matches) - 1; i >= 0; i-- {
		if len(matches[i]) > 1 {
			if body := truncateWakeSummary(strings.TrimSpace(matches[i][1]), 1200); body != "" {
				return body, true
			}
		}
	}
	return "", false
}

// parseArbiterVerdict extracts the final <arbiter_verdict ruling="uphold_worker|uphold_reviewer|split">
// tag from the 1-shot 3rd-party Arbiter's reply.
func parseArbiterVerdict(reply string) (ruling string, detail string, ok bool) {
	matches := arbiterVerdictTagRe.FindAllStringSubmatch(reply, -1)
	if len(matches) == 0 {
		return "", "", false
	}
	last := matches[len(matches)-1]
	ruling = strings.ToLower(strings.TrimSpace(last[1]))
	if len(last) > 2 {
		detail = truncateWakeSummary(strings.TrimSpace(last[2]), 1200)
	}
	if detail == "" {
		stripped := strings.TrimSpace(arbiterVerdictTagRe.ReplaceAllString(reply, ""))
		if stripped != "" {
			detail = truncateWakeSummary(stripped, 1200)
		}
	}
	return ruling, detail, true
}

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
	evidence := fmt.Sprintf("attempt %s ended with %s", tev.AttemptID, tev.State)
	if tev.State != protocol.AttemptSucceeded && strings.TrimSpace(tev.AttemptID) != "" {
		if att, aErr := s.store.GetAttemptRecord(ctx, tev.AttemptID); aErr == nil {
			if errSummary := store.FormatAttemptError(att.ErrorCode, att.ErrorDetail); errSummary != "" {
				evidence = fmt.Sprintf("attempt %s ended with %s: %s", tev.AttemptID, tev.State, errSummary)
			}
		}
	}
	_, triggeredGates, err := s.signalWakeGateFact(ctx, fmt.Sprintf("task:%s=%s", tev.TaskID, tev.State), evidence)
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

func isTerminalReviewGateState(state string) bool {
	return state == "approved" || state == "escalated" || state == "cancelled"
}

func (s *Server) broadcastIdleClosedSessions(sessions []store.AgentSessionRecord) {
	if s == nil || s.runners == nil || len(sessions) == 0 {
		return
	}
	for _, rec := range sessions {
		if rec.MachineID == "" || rec.WBSessionID == "" || !s.runners.IsConnected(rec.MachineID) {
			continue
		}
		_ = s.runners.CloseSession(rec.MachineID, protocol.SessionCloseFrame{
			Type:              protocol.RunnerMsgSessionClose,
			WBSessionID:       rec.WBSessionID,
			ProviderSessionID: rec.ProviderSessionID,
		})
	}
}

func (s *Server) idleCloseTaskAgentSessions(ctx context.Context, taskIDs ...string) {
	if s == nil || s.store == nil || len(taskIDs) == 0 {
		return
	}
	sessions, err := s.store.IdleCloseTaskAgentSessions(ctx, taskIDs...)
	if err != nil {
		log.Printf("hub dag: IdleCloseTaskAgentSessions(%v) failed: %v", taskIDs, err)
		return
	}
	s.broadcastIdleClosedSessions(sessions)
}

func (s *Server) sweepSettledReviewGateHelperSessions(ctx context.Context) {
	if s == nil || s.store == nil {
		return
	}
	sessions, err := s.store.IdleCloseSettledReviewGateHelperSessions(ctx)
	if err != nil {
		if !errors.Is(err, context.Canceled) {
			log.Printf("hub dag: IdleCloseSettledReviewGateHelperSessions failed: %v", err)
		}
		return
	}
	s.broadcastIdleClosedSessions(sessions)
}

// idleCloseReviewGateHelperSessions immediately idle-closes warm ACP sessions belonging to
// terminal ReviewGate helper tasks (Reviewer and Arbiter) while leaving the Worker's session
// untouched and preserving provider_session_id so manual human follow-ups can still LoadSession.
func (s *Server) idleCloseReviewGateHelperSessions(ctx context.Context, gate store.TaskReviewGateRecord) {
	workerID := strings.TrimSpace(gate.WorkerTaskID)
	ids := make([]string, 0, 2)
	if revID := strings.TrimSpace(gate.ReviewerTaskID); revID != "" && revID != workerID {
		ids = append(ids, revID)
	}
	if arbID := strings.TrimSpace(gate.ArbiterTaskID); arbID != "" && arbID != workerID {
		ids = append(ids, arbID)
	}
	s.idleCloseTaskAgentSessions(ctx, ids...)
}

func (s *Server) idleCloseSettledReviewGateHelpersForTask(ctx context.Context, taskID string) {
	if s == nil || s.store == nil || strings.TrimSpace(taskID) == "" {
		return
	}
	if gate, found, err := s.store.GetReviewGateByWorker(ctx, taskID); err == nil && found && isTerminalReviewGateState(gate.State) {
		s.idleCloseReviewGateHelperSessions(ctx, gate)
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
			if isTerminalReviewGateState(gate.State) {
				s.idleCloseReviewGateHelperSessions(ctx, gate)
			}
			return true
		}
		if ev.State != protocol.AttemptSucceeded {
			reason := fmt.Sprintf("worker %s attempt %s ended with %s", ev.TaskID, ev.AttemptID, ev.State)
			updatedGate, transitioned, mErr := s.store.MarkReviewGateEscalatedForWorkerAttempt(ctx, ev.TaskID, ev.AttemptID, reason)
			if mErr != nil {
				log.Printf("hub dag: MarkReviewGateEscalatedForWorkerAttempt(%s, %s) failed: %v", ev.TaskID, ev.AttemptID, mErr)
				return false
			}
			if !transitioned {
				return true
			}
			s.idleCloseReviewGateHelperSessions(ctx, updatedGate)
			s.cancelDownstreamPipeline(ctx, ev.TaskID, reason)
			s.triggerChildNotificationDrainAsync()
			return true
		}

		if gate.State == "revising" {
			fullReply, _ := s.store.GetAttemptFullAssistantReply(ctx, ev.AttemptID)
			if dispute, hasDispute := parseReviewDispute(fullReply); hasDispute {
				if !gate.ArbiterConfig.Disabled && strings.TrimSpace(gate.ArbiterTaskID) == "" {
					updatedGate, transitioned, aErr := s.store.BeginReviewGateArbitration(ctx, ev.TaskID, "revising", ev.AttemptID, dispute, "")
					if aErr != nil {
						log.Printf("hub dag: BeginReviewGateArbitration(%s) failed: %v", ev.TaskID, aErr)
						return false
					}
					if !transitioned {
						return true
					}
					s.executeReviewGatePendingStep(ctx, updatedGate)
					return true
				}
				updatedGate, transitioned, mErr := s.store.MarkReviewGateEscalatedForWorkerDispute(ctx, ev.TaskID, ev.AttemptID, dispute)
				if mErr != nil {
					log.Printf("hub dag: MarkReviewGateEscalatedForWorkerDispute(%s, %s) failed: %v", ev.TaskID, ev.AttemptID, mErr)
					return false
				}
				if !transitioned {
					return true
				}
				s.idleCloseReviewGateHelperSessions(ctx, updatedGate)
				s.cancelDownstreamPipeline(ctx, ev.TaskID, fmt.Sprintf("worker disputed review: %s", truncateWakeSummary(dispute, 240)))
				s.triggerChildNotificationDrainAsync()
				return true
			}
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
	if found {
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
			s.idleCloseReviewGateHelperSessions(ctx, gate)
			return true
		}
		if gate.State != "in_review" {
			if isTerminalReviewGateState(gate.State) {
				s.idleCloseReviewGateHelperSessions(ctx, gate)
			}
			return true
		}

		if ev.State != protocol.AttemptSucceeded {
			reason := fmt.Sprintf("reviewer %s attempt %s ended with %s", gate.ReviewerTaskID, ev.AttemptID, ev.State)
			updatedGate, transitioned, mErr := s.store.MarkReviewGateEscalatedForReviewerAttempt(ctx, gate.WorkerTaskID, ev.AttemptID, reason)
			if mErr != nil {
				log.Printf("hub dag: MarkReviewGateEscalatedForReviewerAttempt(%s, %s) failed: %v", gate.WorkerTaskID, ev.AttemptID, mErr)
				return false
			}
			if !transitioned {
				return true
			}
			s.idleCloseReviewGateHelperSessions(ctx, updatedGate)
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
		detail = s.appendReadOnlyRoleDirtyWarning(ctx, gate.ReviewerTaskID, ev.AttemptID, detail)

		if verdict == "approved" {
			updatedGate, transitioned, triggeredGates, busEv, mErr := s.store.MarkReviewGateApprovedForReviewerAttemptWithEvent(ctx, gate.WorkerTaskID, ev.AttemptID, detail)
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
					s.idleCloseReviewGateHelperSessions(ctx, gNow)
				}
				return true
			}
			s.idleCloseReviewGateHelperSessions(ctx, updatedGate)
			if workerAttID, _, hasAtt, aErr := s.store.GetLatestSucceededAttemptForTask(ctx, gate.WorkerTaskID); aErr == nil && hasAtt {
				s.advancePipelineEdgesForTask(ctx, gate.WorkerTaskID, workerAttID)
			}
			s.triggerChildNotificationDrainAsync()
			return true
		}

		// Verdict is changes_requested: loop back to Worker if below max_rounds, else arbitrate (1-shot) or escalate.
		if gate.CurrentRound < gate.MaxRounds {
			updatedGate, transitioned, mErr := s.store.MarkReviewGateRevisingForReviewerAttempt(ctx, gate.WorkerTaskID, ev.AttemptID, detail)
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

		if !gate.ArbiterConfig.Disabled && strings.TrimSpace(gate.ArbiterTaskID) == "" {
			updatedGate, transitioned, aErr := s.store.BeginReviewGateArbitration(ctx, gate.WorkerTaskID, "in_review", ev.AttemptID, "", detail)
			if aErr != nil {
				log.Printf("hub dag: BeginReviewGateArbitration(%s) failed: %v", gate.WorkerTaskID, aErr)
				return false
			}
			if !transitioned {
				return true
			}
			s.executeReviewGatePendingStep(ctx, updatedGate)
			return true
		}

		// Circuit breaker: reached max_rounds with changes_requested -> escalate to Parent.
		updatedGate, transitioned, mErr := s.store.MarkReviewGateEscalatedForReviewerAttempt(ctx, gate.WorkerTaskID, ev.AttemptID, detail)
		if mErr != nil {
			log.Printf("hub dag: MarkReviewGateEscalated(%s) failed: %v", gate.WorkerTaskID, mErr)
			return false
		}
		if !transitioned {
			return true
		}
		s.idleCloseReviewGateHelperSessions(ctx, updatedGate)
		s.cancelDownstreamPipeline(ctx, gate.WorkerTaskID, fmt.Sprintf("review gate escalated after %d round(s): %s", gate.CurrentRound, truncateWakeSummary(detail, 240)))
		s.triggerChildNotificationDrainAsync()
		return true
	}

	// Branch 3: Finished task is a sibling 1-shot 3rd-party Arbiter for a Worker's review_gate.
	gate, found, err = s.store.GetReviewGateByArbiter(ctx, ev.TaskID)
	if err != nil {
		log.Printf("hub dag: GetReviewGateByArbiter(%s) failed: %v", ev.TaskID, err)
		return false
	}
	if !found {
		return true
	}
	if gate.State != "arbitrating" {
		if isTerminalReviewGateState(gate.State) {
			s.idleCloseReviewGateHelperSessions(ctx, gate)
		}
		return true
	}
	if ev.State != protocol.AttemptSucceeded {
		reason := fmt.Sprintf("arbiter %s ended with %s", ev.TaskID, ev.State)
		updatedGate, transitioned, cErr := s.store.CompleteReviewGateArbitration(ctx, gate.WorkerTaskID, "unavailable", reason)
		if cErr != nil {
			log.Printf("hub dag: CompleteReviewGateArbitration(%s) failed: %v", gate.WorkerTaskID, cErr)
			return false
		}
		if transitioned {
			s.idleCloseReviewGateHelperSessions(ctx, updatedGate)
			s.cancelDownstreamPipeline(ctx, gate.WorkerTaskID, reason)
			s.triggerChildNotificationDrainAsync()
		}
		return true
	}

	fullReply, _ := s.store.GetAttemptFullAssistantReply(ctx, ev.AttemptID)
	ruling, detail, ok := parseArbiterVerdict(fullReply)
	if !ok {
		ruling = "split"
		detail = truncateWakeSummary(strings.TrimSpace(fullReply), 1200)
		if detail == "" {
			detail = "Arbiter 未输出 <arbiter_verdict ruling=\"uphold_worker|uphold_reviewer|split\"> 裁决标签"
		}
	}
	detail = s.appendReadOnlyRoleDirtyWarning(ctx, ev.TaskID, ev.AttemptID, detail)
	updatedGate, transitioned, cErr := s.store.CompleteReviewGateArbitration(ctx, gate.WorkerTaskID, ruling, detail)
	if cErr != nil {
		log.Printf("hub dag: CompleteReviewGateArbitration(%s) failed: %v", gate.WorkerTaskID, cErr)
		return false
	}
	if !transitioned {
		return true
	}
	s.idleCloseReviewGateHelperSessions(ctx, updatedGate)
	s.cancelDownstreamPipeline(ctx, gate.WorkerTaskID, fmt.Sprintf("review gate escalated after arbitration (%s): %s", ruling, truncateWakeSummary(detail, 240)))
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
		escalateInReview := func(reason string) {
			if updatedGate, transitioned, _ := s.store.MarkReviewGateEscalated(ctx, gate.WorkerTaskID, reason); transitioned {
				s.idleCloseReviewGateHelperSessions(ctx, updatedGate)
			} else {
				s.idleCloseReviewGateHelperSessions(ctx, gate)
			}
			s.cancelDownstreamPipeline(ctx, gate.WorkerTaskID, reason)
			s.triggerChildNotificationDrainAsync()
		}
		workerTask, wErr := s.store.GetTask(ctx, gate.WorkerTaskID)
		if wErr != nil || workerTask.ArchivedAt != nil || workerTask.State == protocol.TaskStateCancelled {
			reason := fmt.Sprintf("worker task %s unavailable during review step", gate.WorkerTaskID)
			if wErr != nil {
				reason = fmt.Sprintf("load worker task failed: %v", wErr)
			}
			escalateInReview(reason)
			return
		}
		workerAttID, _, hasAtt, aErr := s.store.GetLatestSucceededAttemptForTask(ctx, gate.WorkerTaskID)
		if aErr != nil || !hasAtt {
			reason := fmt.Sprintf("worker %s has no succeeded attempt for review round %d", gate.WorkerTaskID, gate.CurrentRound)
			escalateInReview(reason)
			return
		}
		resCtx, rErr := s.store.GetAttemptChildResultContext(ctx, gate.WorkerTaskID, workerAttID)
		if rErr != nil {
			reason := fmt.Sprintf("load worker result failed: %v", rErr)
			escalateInReview(reason)
			return
		}

		anatomy, violations := s.inspectDeliveryAnatomy(ctx, workerTask.ProjectID, resCtx.DeliveryID, resCtx.FolderChanges, gate.AllowedFiles, workerTask.DelegatedRole)
		reviewPrompt := buildReviewGateReviewerPrompt(workerTask, resCtx, gate, anatomy, violations)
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
			_, _, _, _, cErr := s.createTaskInternal(ctx, workerTask.ProjectID, revReq, createTaskOptions{
				ActorKind: protocol.ActorSystem,
				ActorID:   "review_gate:" + gate.WorkerTaskID,
				ReviewGateBind: &store.ReviewGateBindSpec{
					WorkerTaskID:         gate.WorkerTaskID,
					ExpectedRound:        gate.CurrentRound,
					ParentFullPermission: gateParentFull,
				},
			})
			if cErr != nil {
				reason := fmt.Sprintf("failed to spawn reviewer: %v", cErr)
				log.Printf("hub dag: review gate %s spawn reviewer failed: %v", gate.WorkerTaskID, cErr)
				escalateInReview(reason)
			}
			return
		}

		// Round 2+: reuse the existing live sibling Reviewer session and clear pending_step atomically.
		_, _, _, _, fErr := s.followupTaskInternal(
			ctx,
			reviewerID,
			protocol.FollowupTaskRequest{
				Message: reviewPrompt,
				Mode:    protocol.FollowupModeQueue,
			},
			followupTaskOptions{
				ActorKind: protocol.ActorSystem,
				ActorID:   "review_gate:" + gate.WorkerTaskID,
				PayloadExtra: map[string]any{
					"reviewInputDeliveryId":  resCtx.DeliveryID,
					"reviewGateWorkerTaskId": gate.WorkerTaskID,
					"reviewGateRound":        gate.CurrentRound,
				},
				ReviewGateClear: &store.ReviewGateStepClearSpec{
					WorkerTaskID:        gate.WorkerTaskID,
					ExpectedState:       "in_review",
					ExpectedRound:       gate.CurrentRound,
					ExpectedPendingStep: "spawn_or_wake_reviewer",
				},
			},
		)
		if fErr != nil {
			reason := fmt.Sprintf("failed to send round %d to reviewer %s: %v", gate.CurrentRound, reviewerID, fErr)
			log.Printf("hub dag: review gate %s followup reviewer failed: %v", gate.WorkerTaskID, fErr)
			escalateInReview(reason)
		}

	case gate.State == "revising" && gate.PendingStep == "wake_worker_revise":
		prevWorkerAttID, _, _, _ := s.store.GetLatestSucceededAttemptForTask(ctx, gate.WorkerTaskID)
		revisionPrompt := buildReviewGateRevisionPrompt(gate, gate.LastVerdictSummary)
		_, _, _, _, fErr := s.followupTaskInternal(
			ctx,
			gate.WorkerTaskID,
			protocol.FollowupTaskRequest{
				Message: revisionPrompt,
				Mode:    protocol.FollowupModeQueue,
			},
			followupTaskOptions{
				ActorKind: protocol.ActorSystem,
				ActorID:   "review_gate:" + gate.ReviewerTaskID,
				PayloadExtra: map[string]any{
					"reviewGateReviewerTaskId": gate.ReviewerTaskID,
					"reviewGateRound":          gate.CurrentRound,
				},
				ReviewGateClear: &store.ReviewGateStepClearSpec{
					WorkerTaskID:           gate.WorkerTaskID,
					ExpectedState:          "revising",
					ExpectedRound:          gate.CurrentRound,
					ExpectedPendingStep:    "wake_worker_revise",
					SkipWorkerAttemptNotif: prevWorkerAttID,
				},
			},
		)
		if fErr != nil {
			reason := fmt.Sprintf("failed to dispatch revision round to worker %s: %v", gate.WorkerTaskID, fErr)
			log.Printf("hub dag: review gate %s revision followup failed: %v", gate.WorkerTaskID, fErr)
			if updatedGate, transitioned, _ := s.store.MarkReviewGateEscalated(ctx, gate.WorkerTaskID, reason); transitioned {
				s.idleCloseReviewGateHelperSessions(ctx, updatedGate)
			} else {
				s.idleCloseReviewGateHelperSessions(ctx, gate)
			}
			s.cancelDownstreamPipeline(ctx, gate.WorkerTaskID, reason)
			s.triggerChildNotificationDrainAsync()
		}

	case gate.State == "arbitrating" && gate.PendingStep == "spawn_arbiter":
		failOpenEscalation := func(reason string) {
			log.Printf("hub dag: review gate %s arbiter fail-open escalation: %s", gate.WorkerTaskID, reason)
			if updatedGate, transitioned, _ := s.store.CompleteReviewGateArbitration(ctx, gate.WorkerTaskID, "unavailable", reason); transitioned {
				s.idleCloseReviewGateHelperSessions(ctx, updatedGate)
			} else {
				s.idleCloseReviewGateHelperSessions(ctx, gate)
			}
			s.cancelDownstreamPipeline(ctx, gate.WorkerTaskID, reason)
			s.triggerChildNotificationDrainAsync()
		}

		workerTask, wErr := s.store.GetTask(ctx, gate.WorkerTaskID)
		if wErr != nil || workerTask.ArchivedAt != nil || workerTask.State == protocol.TaskStateCancelled {
			reason := fmt.Sprintf("worker task %s unavailable for arbitration", gate.WorkerTaskID)
			if wErr != nil {
				reason = fmt.Sprintf("load worker task for arbitration failed: %v", wErr)
			}
			failOpenEscalation(reason)
			return
		}
		proj, pErr := s.store.GetProject(ctx, workerTask.ProjectID)
		if pErr != nil {
			failOpenEscalation(fmt.Sprintf("load project %s for arbitration failed: %v", workerTask.ProjectID, pErr))
			return
		}
		workerAttID, _, hasAtt, aErr := s.store.GetLatestSucceededAttemptForTask(ctx, gate.WorkerTaskID)
		if aErr != nil || !hasAtt {
			failOpenEscalation(fmt.Sprintf("worker %s has no succeeded attempt for arbitration", gate.WorkerTaskID))
			return
		}
		resCtx, rErr := s.store.GetAttemptChildResultContext(ctx, gate.WorkerTaskID, workerAttID)
		if rErr != nil {
			failOpenEscalation(fmt.Sprintf("load worker result for arbitration failed: %v", rErr))
			return
		}

		arbiterAdapter, arbRoute, routeErr := s.resolveArbiterRoute(proj, workerTask, gate)
		if routeErr != nil {
			failOpenEscalation(routeErr.Error())
			return
		}

		revCfg := map[string]string{}
		if strings.TrimSpace(gate.DesiredConfigJSON) != "" {
			_ = json.Unmarshal([]byte(gate.DesiredConfigJSON), &revCfg)
		}
		var gateParentFull *bool
		if rawFull, has := revCfg["_parent_full_permission"]; has {
			v := strings.EqualFold(strings.TrimSpace(rawFull), "true")
			gateParentFull = &v
		}

		arbCfg := map[string]string{}
		if m := strings.TrimSpace(gate.ArbiterConfig.Model); m != "" {
			arbCfg["model"] = m
		}
		if ef := strings.TrimSpace(gate.ArbiterConfig.Effort); ef != "" {
			arbCfg["thought_level"] = ef
		}

		delegatedByAttemptID := strings.TrimSpace(workerTask.DelegatedByAttemptID)
		if delegatedByAttemptID == "" && strings.TrimSpace(gate.ParentTaskID) != "" {
			if latestAttID, lErr := s.store.GetLatestAttemptIDForTask(ctx, gate.ParentTaskID); lErr == nil {
				delegatedByAttemptID = strings.TrimSpace(latestAttID)
			}
		}

		anatomy, violations := s.inspectDeliveryAnatomy(ctx, workerTask.ProjectID, resCtx.DeliveryID, resCtx.FolderChanges, gate.AllowedFiles, workerTask.DelegatedRole)
		arbiterPrompt := buildReviewGateArbiterPrompt(workerTask, resCtx, gate, anatomy, violations)

		notifyFalse := false
		arbReq := protocol.CreateTaskRequest{
			Title:                fmt.Sprintf("Arbiter · %s", truncateWakeSummary(workerTask.Title, 48)),
			Goal:                 arbiterPrompt,
			ParentTaskID:         gate.ParentTaskID,
			DelegatedByAttemptID: delegatedByAttemptID,
			DelegatedRole:        "arbiter",
			NotifyParent:         &notifyFalse,
			SettlePolicy:         "immediate",
			MachineID:            arbRoute.MachineID,
			PartID:               arbRoute.PartID,
			LocationID:           arbRoute.LocationID,
			Adapter:              arbiterAdapter,
			Config:               arbCfg,
			InputDeliveryID:      resCtx.DeliveryID,
			IdempotencyKey:       fmt.Sprintf("revgate:%s:arbiter", gate.WorkerTaskID),
		}
		_, _, _, _, cErr := s.createTaskInternal(ctx, workerTask.ProjectID, arbReq, createTaskOptions{
			ActorKind: protocol.ActorSystem,
			ActorID:   "review_gate:" + gate.WorkerTaskID,
			ArbiterBind: &store.ReviewGateArbiterBindSpec{
				WorkerTaskID:         gate.WorkerTaskID,
				ParentFullPermission: gateParentFull,
			},
		})
		if cErr != nil {
			failOpenEscalation(fmt.Sprintf("failed to spawn arbiter: %v", cErr))
		}
	}
}

func (s *Server) appendReadOnlyRoleDirtyWarning(ctx context.Context, taskID, attemptID, detail string) string {
	rc, err := s.store.GetAttemptChildResultContext(ctx, taskID, attemptID)
	if err != nil {
		return detail
	}
	warn := s.inspectReadOnlyRoleDirtyWarning(ctx, rc.DeliveryID, rc.FolderChanges, rc.ChildRole)
	if warn == "" {
		return detail
	}
	if strings.TrimSpace(detail) == "" {
		return warn
	}
	return strings.TrimSpace(detail) + "\n" + warn
}

func (s *Server) resolveArbiterRoute(proj protocol.ProjectView, workerTask protocol.TaskSummary, gate store.TaskReviewGateRecord) (protocol.Adapter, resolvedRoute, error) {
	canRoute := func(adp protocol.Adapter) (resolvedRoute, bool) {
		if !adp.IsValid() || adp == protocol.AdapterSSHDeploy || adp == protocol.AdapterManual {
			return resolvedRoute{}, false
		}
		route, err := s.resolveExecutionRoute(proj, workerTask.RequiredCapability, adp)
		if err != nil {
			return resolvedRoute{}, false
		}
		if err := enforceChildNoDeployGuard(gate.ParentTaskID, route); err != nil {
			return resolvedRoute{}, false
		}
		if _, _, err := s.validateAdapterSupport(route); err != nil {
			return resolvedRoute{}, false
		}
		if s.runners == nil || !s.runners.IsConnected(route.MachineID) {
			return resolvedRoute{}, false
		}
		return route, true
	}

	if explicit := protocol.Adapter(strings.TrimSpace(string(gate.ArbiterConfig.Adapter))); explicit != "" {
		route, ok := canRoute(explicit)
		if !ok {
			return "", resolvedRoute{}, fmt.Errorf("configured arbiter adapter %q route unavailable or runner offline", explicit)
		}
		return explicit, route, nil
	}

	candidates := make([]protocol.Adapter, 0, len(protocol.Phase1ImplementedSessionAdapters))
	candidates = append(candidates, protocol.AdapterClaude)
	for _, adp := range protocol.Phase1ImplementedSessionAdapters {
		if adp != protocol.AdapterClaude {
			candidates = append(candidates, adp)
		}
	}
	// Pass 1: pick the first online adapter distinct from BOTH Worker and Reviewer.
	for _, cand := range candidates {
		if cand == workerTask.PreferredAdapter || cand == gate.Adapter {
			continue
		}
		if route, ok := canRoute(cand); ok {
			return cand, route, nil
		}
	}
	// Pass 2 (2-adapter machine fallback): pick the first online adapter distinct from Reviewer
	// (runs as a brand-new zero-sunk-cost session).
	for _, cand := range candidates {
		if cand == gate.Adapter {
			continue
		}
		if route, ok := canRoute(cand); ok {
			return cand, route, nil
		}
	}
	return "", resolvedRoute{}, errors.New("no heterogeneous arbiter adapter route online")
}

func appendContractBoundsSection(b *strings.Builder, closedDecisions, allowedFiles []string) {
	if len(closedDecisions) > 0 {
		b.WriteString("## Closed Decisions（不可推翻的既定非目标）\n")
		for _, cd := range closedDecisions {
			fmt.Fprintf(b, "- %s\n", cd)
		}
		b.WriteString("\n")
	}
	if len(allowedFiles) > 0 {
		b.WriteString("## Allowed Files（允许改动边界）\n")
		for _, af := range allowedFiles {
			fmt.Fprintf(b, "- `%s`\n", af)
		}
		b.WriteString("\n")
	}
}

func appendReviewContextSections(
	b *strings.Builder,
	workerTask protocol.TaskSummary,
	resCtx store.ChildResultContext,
	gate store.TaskReviewGateRecord,
	anatomy string,
	violations []string,
) {
	fmt.Fprintf(b, "## Worker 目标\n%s\n\n", strings.TrimSpace(workerTask.Goal))
	appendContractBoundsSection(b, gate.ClosedDecisions, gate.AllowedFiles)
	if strings.TrimSpace(gate.Rubric) != "" {
		fmt.Fprintf(b, "## 审查标准（Rubric）\n%s\n\n", strings.TrimSpace(gate.Rubric))
	}
	if resCtx.DeliveryID != "" || resCtx.FilesChanged > 0 || strings.TrimSpace(anatomy) != "" {
		b.WriteString("## 客观变更骨架（Delivery Anatomy）\n")
		if resCtx.DeliveryID != "" {
			fmt.Fprintf(b, "- Delivery ID: `%s` (%d files, +%d -%d)\n", resCtx.DeliveryID, resCtx.FilesChanged, resCtx.Insertions, resCtx.Deletions)
		} else if resCtx.FilesChanged > 0 {
			fmt.Fprintf(b, "- 变更统计: %d files (+%d -%d)\n", resCtx.FilesChanged, resCtx.Insertions, resCtx.Deletions)
		}
		if strings.TrimSpace(anatomy) != "" {
			b.WriteString(strings.TrimSpace(anatomy) + "\n")
		}
		if len(violations) > 0 && !strings.Contains(anatomy, "Boundary violations") {
			fmt.Fprintf(b, "- ⚠️ 越界文件警告 (outside allowed_files): %s\n", strings.Join(violations, ", "))
		}
		b.WriteString("\n")
	}
}

func buildReviewGateReviewerPrompt(
	workerTask protocol.TaskSummary,
	resCtx store.ChildResultContext,
	gate store.TaskReviewGateRecord,
	anatomy string,
	violations []string,
) string {
	var b strings.Builder
	fmt.Fprintf(&b, "[Orbit Review Gate · Round %d/%d]\n", gate.CurrentRound, gate.MaxRounds)
	fmt.Fprintf(&b, "请只读审查同级 Worker 会话 `%s`（%s）的第 %d 轮产出。\n\n", workerTask.TaskID, workerTask.Title, gate.CurrentRound)
	appendReviewContextSections(&b, workerTask, resCtx, gate, anatomy, violations)
	summary := strings.TrimSpace(resCtx.Reply)
	if summary == "" {
		summary = strings.TrimSpace(resCtx.DeliverySummary)
	}
	if summary != "" {
		fmt.Fprintf(&b, "## Worker 本轮结论\n%s\n\n", truncateWakeSummary(summary, 2400))
	}
	b.WriteString("## 审查原则（锚定契约与净简化）\n")
	b.WriteString("- 严格以 `<group_shared_context>` 与 `Closed Decisions` 为不可推翻的前提，严禁对既定非目标翻案或索要单用户工作台不需要的多租户/向后兼容防御包装。\n")
	b.WriteString("- 优先核查真机物理路径断层、越界改动（`Allowed Files` 之外）及可复现的并发/数据损坏缺陷，克制脱离真实运行态的纯 Mock 排列组合假想。\n")
	b.WriteString("- 若发现 Worker 过度设计、引入冗余抽象或状态机膨胀，请明确指出如何**删除/简化**，而非顺着冗余结构继续补防守。\n\n")
	b.WriteString("## 裁决输出格式（必须严格遵守）\n")
	b.WriteString("请在回复末尾输出以下 XML 标签之一：\n")
	b.WriteString("- 审查收敛通过：`<review_verdict status=\"approved\">简要通过理由</review_verdict>`（或 `<review_verdict status=\"approved\"/>`）\n")
	b.WriteString("- 需要修改：`<review_verdict status=\"changes_requested\">明确的阻断缺陷清单与修改/删简要求</review_verdict>`\n")
	return b.String()
}

func buildReviewGateRevisionPrompt(gate store.TaskReviewGateRecord, critique string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "[Orbit Review Gate · 第 %d/%d 轮审查反馈]\n", gate.CurrentRound, gate.MaxRounds)
	fmt.Fprintf(&b, "- Reviewer: `%s`\n", gate.ReviewerTaskID)
	if len(gate.AllowedFiles) > 0 || len(gate.ClosedDecisions) > 0 {
		b.WriteString("\n")
		appendContractBoundsSection(&b, gate.ClosedDecisions, gate.AllowedFiles)
	}
	if strings.TrimSpace(gate.Rubric) != "" {
		fmt.Fprintf(&b, "## 审查标准（Rubric）\n%s\n\n", strings.TrimSpace(gate.Rubric))
	}
	fmt.Fprintf(&b, "## Reviewer 阻断意见\n%s\n\n", strings.TrimSpace(critique))
	b.WriteString("## 处理原则（共通契约高于同级审查迎合）\n")
	b.WriteString("1. 对真实可触发缺陷、正确性问题或越界文件，请在 `Allowed Files` 与 `Closed Decisions` 边界内干净修复并输出修改后的最终结果，Hub 将自动重新提交给 Reviewer 复审。\n")
	b.WriteString("2. 若 Reviewer 的阻断要求违背 `<group_shared_context>` / `Closed Decisions`，或迫使你越界改动 `Allowed Files` 之外、堆砌多余兼容层/新状态机，**严禁顺从堆砌代码过关**——请直接输出 `<review_dispute>具体冲突点与契约依据</review_dispute>`，Hub 将触发独立第三方异构仲裁（Arbiter）并一次性呈报主线程拍板。")
	return b.String()
}

func buildReviewGateArbiterPrompt(
	workerTask protocol.TaskSummary,
	resCtx store.ChildResultContext,
	gate store.TaskReviewGateRecord,
	anatomy string,
	violations []string,
) string {
	var b strings.Builder
	fmt.Fprintf(&b, "[Orbit Review Gate · 第三方异构仲裁（1-Shot Read-Only Arbiter）]\n")
	fmt.Fprintf(&b, "Worker `%s`（%s）与 Reviewer `%s`（%s）在第 %d/%d 轮审查中存在分歧。你是独立第三方只读仲裁者，仅运行本 1 轮，严禁修改仓库文件；请严格对照共通契约与客观变更骨架给出清晰裁决，供主线程一次性终验拍板。\n\n",
		workerTask.TaskID, workerTask.Title, gate.ReviewerTaskID, gate.Adapter, gate.CurrentRound, gate.MaxRounds)
	appendReviewContextSections(&b, workerTask, resCtx, gate, anatomy, violations)
	if strings.TrimSpace(gate.LastVerdictSummary) != "" {
		fmt.Fprintf(&b, "## Reviewer 阻断意见（`%s`）\n%s\n\n", gate.ReviewerTaskID, strings.TrimSpace(gate.LastVerdictSummary))
	}
	if strings.TrimSpace(gate.DisputeSummary) != "" {
		fmt.Fprintf(&b, "## Worker 争议声明（`<review_dispute>`）\n%s\n\n", strings.TrimSpace(gate.DisputeSummary))
	}
	summary := strings.TrimSpace(resCtx.Reply)
	if summary == "" {
		summary = strings.TrimSpace(resCtx.DeliverySummary)
	}
	if summary != "" {
		fmt.Fprintf(&b, "## Worker 本轮结论\n%s\n\n", truncateWakeSummary(summary, 2000))
	}
	b.WriteString("## 裁决输出格式（必须严格遵守）\n")
	b.WriteString("请在回复末尾输出以下 XML 标签（仅允许三种 ruling：`uphold_worker` | `uphold_reviewer` | `split`）：\n")
	b.WriteString("`<arbiter_verdict ruling=\"uphold_worker|uphold_reviewer|split\">对照共通契约与客观 Diff 的精炼裁决及给主线程的终验建议</arbiter_verdict>`\n")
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
	} else if found && (gate.State == "active" || gate.State == "in_review" || gate.State == "revising" || gate.State == "arbitrating") {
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
	if len(snap.Attachments) > 0 {
		triggerPayload["attachments"] = snap.Attachments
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
		if latestAtt, latestState, ok, _ := s.store.GetLatestTerminalAttemptForTask(ctx, fromTask.TaskID); ok {
			attID = latestAtt
			if termState == "" {
				termState = latestState
			}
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
	if resCtx.ErrorCode != "" {
		extraMeta["error_code"] = resCtx.ErrorCode
	}
	if resCtx.ErrorDetail != "" {
		extraMeta["error_detail"] = resCtx.ErrorDetail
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
	s.sweepSettledReviewGateHelperSessions(ctx)
	s.recoverQuietDelegationEdges(ctx)
	s.retryUndeliveredDelegationEdges(ctx)
	s.retryUndeliveredWakeGates(ctx)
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
