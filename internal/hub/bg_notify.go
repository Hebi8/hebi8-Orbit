package hub

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/oklog/ulid/v2"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

const maxConsecutiveBgWakes = 8

// BroadcastBgCancelTask pushes a bg.cancel_task control frame to every connected Runner so
// orphan background process groups belonging to frame.TaskID are terminated promptly.
func (g *RunnerGateway) BroadcastBgCancelTask(frame protocol.BgCancelTaskFrame) {
	if g == nil || strings.TrimSpace(frame.TaskID) == "" {
		return
	}
	frame.Type = protocol.RunnerMsgBgCancelTask
	g.mu.RLock()
	conns := make([]*runnerConn, 0, len(g.conns))
	for _, rc := range g.conns {
		conns = append(conns, rc)
	}
	g.mu.RUnlock()
	for _, rc := range conns {
		_ = rc.sendJSONWithTimeout(frame, runnerFastEnqueueBudget, nil)
	}
}

func (s *Server) broadcastBgCancelTasks(taskIDs []string, reason string) {
	if s == nil || s.runners == nil || len(taskIDs) == 0 {
		return
	}
	reason = strings.TrimSpace(reason)
	seen := make(map[string]struct{}, len(taskIDs))
	for _, id := range taskIDs {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		s.runners.BroadcastBgCancelTask(protocol.BgCancelTaskFrame{
			Type:   protocol.RunnerMsgBgCancelTask,
			TaskID: id,
			Reason: reason,
		})
	}
}

func clampBgAutoHopCount(currentHop int) int {
	if currentHop <= 0 {
		return 1
	}
	if currentHop >= maxAutoWakeHops {
		return maxAutoWakeHops - 1
	}
	return currentHop
}

// handleRunnerBgComplete handles POST /api/runner/bg/complete from an authenticated Runner
// when a managed background command exits or times out, routing a single deduplicated direct
// message onto the task's bus mailbox under its dedicated 8-consecutive-wake circuit breaker.
func (s *Server) handleRunnerBgComplete(w http.ResponseWriter, r *http.Request) {
	var req protocol.RunnerBgCompleteRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 2<<20)).Decode(&req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_JSON", "invalid request body")
		return
	}
	req.TaskID = strings.TrimSpace(req.TaskID)
	req.AttemptID = strings.TrimSpace(req.AttemptID)
	req.JobID = strings.TrimSpace(req.JobID)
	if req.TaskID == "" || req.AttemptID == "" || req.JobID == "" {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_INPUT", "taskId, attemptId, and jobId are required")
		return
	}
	if !req.State.IsTerminal() {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_INPUT", fmt.Sprintf("invalid terminal bg job state %q", req.State))
		return
	}

	runnerMachineID := strings.TrimSpace(r.Header.Get("X-Orbit-Machine-Id"))
	if st, code, err := s.verifyRunnerBusSpoolControl(r.Context(), runnerMachineID, req.TaskID, req.AttemptID, true); err != nil {
		writeAPIError(w, st, code, err.Error())
		return
	}

	if s.bus == nil || !s.bus.Enabled() {
		writeAPIError(w, http.StatusServiceUnavailable, "ERR_BUS_UNAVAILABLE", "session bus daemon is not enabled")
		return
	}

	task, err := s.store.GetTask(r.Context(), req.TaskID)
	if errors.Is(err, store.ErrNotFound) {
		writeAPIError(w, http.StatusNotFound, "ERR_TASK_NOT_FOUND", fmt.Sprintf("task %s not found", req.TaskID))
		return
	}
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "ERR_TASK_LOOKUP", err.Error())
		return
	}
	if task.ArchivedAt != nil || task.State == protocol.TaskStateCancelled {
		writeAPIError(w, http.StatusConflict, "ERR_TASK_ARCHIVED", fmt.Sprintf("task %s is archived or cancelled", req.TaskID))
		return
	}

	if err := s.bus.SyncTaskFromStoreErr(r.Context(), req.TaskID); err != nil {
		writeAPIError(w, http.StatusBadGateway, "ERR_BUS_UPSTREAM", err.Error())
		return
	}

	allowWake, wakeCount, alreadySeen, err := s.store.ClaimTaskBgWakeSlot(r.Context(), req.TaskID, req.JobID, maxConsecutiveBgWakes)
	if errors.Is(err, store.ErrNotFound) {
		writeAPIError(w, http.StatusNotFound, "ERR_TASK_NOT_FOUND", err.Error())
		return
	}
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "ERR_BG_WAKE_SLOT", err.Error())
		return
	}

	bctx, _ := s.store.GetTaskBusContext(r.Context(), req.TaskID)
	traceID := strings.TrimSpace(bctx.TraceID)
	if traceID == "" {
		traceID = ulid.Make().String()
	}
	hop := clampBgAutoHopCount(bctx.AutoHopCount)

	env := busMessageEnvelope{
		ProjectID:    task.ProjectID,
		ProjectName:  s.resolveBusProjectName(r.Context(), task.ProjectID),
		Tier:         "system",
		TraceID:      traceID,
		AutoHopCount: hop,
	}
	extra := map[string]any{
		"kind":          "bg_job_exit",
		"job_id":        req.JobID,
		"label":         strings.TrimSpace(req.Label),
		"command":       strings.TrimSpace(req.Command),
		"state":         string(req.State),
		"exit_code":     req.ExitCode,
		"duration_ms":   req.DurationMs,
		"log_path":      strings.TrimSpace(req.LogPath),
		"total_bytes":   req.TotalBytes,
		"log_truncated": req.LogTruncated,
	}
	if !allowWake {
		extra["no_wake"] = true
	}
	metaRaw := mergeAuthoritativeBusMeta(nil, env, nil, extra)

	body := strings.TrimSpace(req.Summary)
	if body == "" {
		body = fmt.Sprintf("Background job %s %s (exit_code=%d, log=%s)", req.JobID, req.State, req.ExitCode, strings.TrimSpace(req.LogPath))
	}

	sayResp, err := s.bus.Say(r.Context(), busSayRequest{
		ToMailboxID:    taskMailboxID(req.TaskID),
		FromMailboxID:  "system:bg_job",
		Priority:       "normal",
		Body:           body,
		Meta:           metaRaw,
		IdempotencyKey: "bg_exit:" + req.JobID,
		NoWake:         !allowWake,
	})
	if err != nil {
		if allowWake && !alreadySeen {
			_ = s.store.ReleaseTaskBgWakeSlot(r.Context(), req.TaskID, req.JobID)
		}
		writeAPIError(w, http.StatusBadGateway, "ERR_BUS_UPSTREAM", err.Error())
		return
	}

	// If busd deduplicated an older job replay after a human budget reset, release the newly
	// claimed slot so historical replays never steal budget from fresh background jobs.
	if sayResp.Deduplicated && allowWake && !alreadySeen {
		_ = s.store.ReleaseTaskBgWakeSlot(r.Context(), req.TaskID, req.JobID)
		if wakeCount > 0 {
			wakeCount--
		}
	}

	if !allowWake && !alreadySeen && !sayResp.Deduplicated {
		alertTitle := "后台任务连续自动唤醒熔断（上限 8 次）"
		alertSummary := fmt.Sprintf(
			"任务 %s 连续触发 %d 次后台命令退出唤醒（上限 %d 次，job=%s，state=%s，exit=%d）。退出摘要已静默落箱（no_wake=true），请人工介入或发送追问以重置额度。",
			req.TaskID, wakeCount, maxConsecutiveBgWakes, req.JobID, req.State, req.ExitCode,
		)
		if ev, aErr := s.store.RecordTaskBusAlert(r.Context(), req.TaskID, "bghop:"+req.TaskID+":"+req.JobID, alertTitle, alertSummary, map[string]any{
			"reason":    "bg_wake_circuit_breaker",
			"jobId":     req.JobID,
			"wakeCount": wakeCount,
			"maxWakes":  maxConsecutiveBgWakes,
			"state":     string(req.State),
			"exitCode":  req.ExitCode,
			"logPath":   strings.TrimSpace(req.LogPath),
		}); aErr == nil && ev.Seq > 0 {
			s.broker.Broadcast(ev)
			s.mirrorHebi8ParticipatedEventsToBus(r.Context(), []protocol.EventRecord{ev})
		}
	} else if allowWake && !sayResp.Deduplicated {
		s.maybeInjectBusMessageToRunningTask(
			r.Context(),
			req.TaskID,
			sayResp.Message,
			formatCompactBusSenderLabel("system:bg_job", nil, metaRaw),
			false,
			hop,
			traceID,
			false,
		)
	}

	writeJSON(w, http.StatusOK, protocol.RunnerBgCompleteResponse{
		Delivered:      true,
		Deduplicated:   sayResp.Deduplicated,
		WakeAllowed:    allowWake,
		WakeCount:      wakeCount,
		CircuitTripped: !allowWake,
		MsgID:          sayResp.Message.MsgID,
		WakeTicketID:   sayResp.WakeTicketID,
	})
}

// handleRunnerBgAck handles POST /api/runner/bg/ack when a task inspects a terminal background
// job via `h8o bg status` or `h8o bg logs`, marking the corresponding `bg_exit:<jobId>` direct
// message read so it does not trigger a redundant wakeup after end_turn.
func (s *Server) handleRunnerBgAck(w http.ResponseWriter, r *http.Request) {
	var req protocol.RunnerBgAckRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 256<<10)).Decode(&req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_JSON", "invalid request body")
		return
	}
	req.TaskID = strings.TrimSpace(req.TaskID)
	req.AttemptID = strings.TrimSpace(req.AttemptID)
	req.JobID = strings.TrimSpace(req.JobID)
	if req.TaskID == "" || req.AttemptID == "" || req.JobID == "" {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_INPUT", "taskId, attemptId, and jobId are required")
		return
	}

	runnerMachineID := strings.TrimSpace(r.Header.Get("X-Orbit-Machine-Id"))
	if st, code, err := s.verifyRunnerBusSpoolControl(r.Context(), runnerMachineID, req.TaskID, req.AttemptID, true); err != nil {
		writeAPIError(w, st, code, err.Error())
		return
	}

	if s.bus == nil || !s.bus.Enabled() {
		writeJSON(w, http.StatusOK, protocol.RunnerBgAckResponse{})
		return
	}

	ackResp, err := s.bus.AckMessages(r.Context(), taskMailboxID(req.TaskID), nil, []string{"bg_exit:" + req.JobID})
	if err != nil {
		writeAPIError(w, http.StatusBadGateway, "ERR_BUS_UPSTREAM", err.Error())
		return
	}
	if ackResp.MarkedRead > 0 {
		_ = s.store.ReleaseTaskBgWakeSlot(r.Context(), req.TaskID, req.JobID)
	}
	writeJSON(w, http.StatusOK, protocol.RunnerBgAckResponse{
		MarkedRead:     ackResp.MarkedRead,
		SkippedTickets: ackResp.SkippedTickets,
	})
}
