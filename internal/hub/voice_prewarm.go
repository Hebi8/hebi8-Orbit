package hub

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

const voicePrewarmStandbyPrompt = `[Voice Prewarm Standby] The user has just started speaking and speech transcription is still in progress. Your VERY FIRST action MUST be calling bus_read(wait_ms=45000) directly with zero prior bus_say or other tool calls. Only after bus_read delivers a real human utterance should you follow Voice Mode micro-beats; if bus_read returns empty, output only "Done." and end the turn immediately.`

func (s *Server) handleVoicePrewarmTask(w http.ResponseWriter, r *http.Request) {
	taskID := strings.TrimSpace(chi.URLParam(r, "taskId"))
	if taskID == "" {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_INPUT", "taskId is required")
		return
	}
	if r.Body != nil {
		var req protocol.VoicePrewarmRequest
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
			writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_JSON", "invalid request body")
			return
		}
	}

	ctx := r.Context()
	task, err := s.store.GetTask(ctx, taskID)
	if errors.Is(err, store.ErrNotFound) {
		writeAPIError(w, http.StatusNotFound, "ERR_TASK_NOT_FOUND", err.Error())
		return
	}
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "ERR_TASK_LOOKUP", err.Error())
		return
	}
	if task.ArchivedAt != nil {
		writeAPIError(w, http.StatusConflict, "ERR_TASK_ARCHIVED", "该会话已归档，请先恢复后再继续执行")
		return
	}

	noopResp := func(attemptID string) {
		writeJSON(w, http.StatusOK, protocol.VoicePrewarmResponse{
			OK:        true,
			Prewarmed: false,
			AttemptID: strings.TrimSpace(attemptID),
		})
	}

	// Idempotent no-op when the task is already active, has queued inputs, or waits on a pipeline predecessor.
	if strings.TrimSpace(task.ActiveAttemptID) != "" {
		noopResp(task.ActiveAttemptID)
		return
	}
	if task.QueuedInputCount > 0 {
		noopResp("")
		return
	}
	if task.State == protocol.TaskStateQueued && strings.TrimSpace(task.AfterTaskID) != "" {
		noopResp("")
		return
	}

	latestAttID, err := s.store.GetLatestAttemptIDForTask(ctx, taskID)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "ERR_TASK_LOOKUP", err.Error())
		return
	}
	var lastAtt store.AttemptRecord
	hasLast := false
	if latestAttID != "" {
		rec, recErr := s.store.GetAttemptRecord(ctx, latestAttID)
		if recErr != nil && !errors.Is(recErr, store.ErrNotFound) {
			writeAPIError(w, http.StatusInternalServerError, "ERR_TASK_LOOKUP", recErr.Error())
			return
		}
		if recErr == nil {
			lastAtt = rec
			hasLast = true
		}
	}
	if hasLast && lastAtt.State == protocol.AttemptNeedsVerification {
		noopResp("")
		return
	}

	proj, err := s.store.GetProject(ctx, task.ProjectID)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "ERR_PROJECT_LOOKUP", err.Error())
		return
	}

	prevMachineID := lastAtt.MachineID
	prevPartID := lastAtt.PartID
	prevLocID := lastAtt.LocationID
	prevIsolation := lastAtt.Isolation
	if !hasLast {
		taskPartID, taskLocID, _ := s.store.GetTaskLocationTarget(ctx, taskID)
		prevPartID = taskPartID
		prevLocID = taskLocID
	}

	route, err := s.resolveExecutionRouteWithLocation(proj, task.RequiredCapability, task.PreferredAdapter, prevMachineID, prevPartID, prevLocID)
	if err != nil {
		route, err = s.resolveExecutionRoute(proj, task.RequiredCapability, task.PreferredAdapter)
		if err != nil {
			noopResp("")
			return
		}
	}
	if route.Adapter == protocol.AdapterManual ||
		route.Adapter == protocol.AdapterSSHDeploy ||
		route.MachineCfg.Transport == protocol.TransportSSHOutbound ||
		(route.HasAnchor && route.Anchor.DeployStrategy != nil) {
		noopResp("")
		return
	}
	if _, _, err := s.validateAdapterSupport(route); err != nil {
		noopResp("")
		return
	}

	effectiveIsolation := route.Isolation
	if prevIsolation != "" && !route.IsPlainFolder {
		effectiveIsolation = prevIsolation
	}
	var anchorPtr *protocol.ProjectAnchorConfig
	if route.HasAnchor {
		a := route.Anchor
		anchorPtr = &a
	}

	updatedTask, att, events, err := s.store.CreateNextAttempt(ctx, store.CreateNextAttemptParams{
		TaskID:           taskID,
		MachineID:        route.MachineID,
		Adapter:          route.Adapter,
		PartID:           route.PartID,
		LocationID:       route.LocationID,
		Isolation:        effectiveIsolation,
		TriggerKind:      protocol.TriggerVoicePrewarm,
		TriggerPayload:   map[string]any{"voiceMode": true, "voicePrewarm": true},
		Prompt:           "",
		Anchor:           anchorPtr,
		AnchorCapability: route.Capability,
		LeaseTTLMs:       s.leaseTTL.Milliseconds(),
		ActorKind:        actorKindFromContext(ctx),
		ActorID:          actorFromContext(ctx),
	})
	if errors.Is(err, store.ErrTaskArchived) {
		writeAPIError(w, http.StatusConflict, "ERR_TASK_ARCHIVED", "该会话已归档，请先恢复后再继续执行")
		return
	}
	if errors.Is(err, store.ErrVerificationRequired) || errors.Is(err, store.ErrConflict) {
		activeID := ""
		if latest, lErr := s.store.GetTask(ctx, taskID); lErr == nil {
			activeID = latest.ActiveAttemptID
		}
		noopResp(activeID)
		return
	}
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "ERR_VOICE_PREWARM", err.Error())
		return
	}
	if len(events) > 0 {
		s.broker.Broadcast(events...)
	}
	s.syncBusTaskPresenceFromStore(ctx, updatedTask.TaskID)
	dispatched := s.dispatchAttemptFastReturn(ctx, att, attemptDispatchMeta{})
	writeJSON(w, http.StatusOK, protocol.VoicePrewarmResponse{
		OK:         true,
		Prewarmed:  true,
		AttemptID:  att.AttemptID,
		Dispatched: dispatched,
	})
}

func (s *Server) maybeCancelEmptyVoicePrewarm(ctx context.Context, taskID, actorID string) bool {
	if s.bus != nil {
		unlock := s.bus.lockTaskMailbox(taskID)
		defer unlock()
	}
	res, released, err := s.store.ReleaseEmptyVoicePrewarmAttempt(ctx, taskID, actorID, "voice_prewarm_standby_released")
	if err != nil || !released {
		return false
	}
	s.closeBusReadStandby(taskID)
	s.clearBusReadPendingAckForTask(taskID)
	if len(res.Events) > 0 {
		s.broker.Broadcast(res.Events...)
	}
	if res.CancelledNow {
		consumed := false
		if res.AutoConsumeQueue {
			consumed = s.consumeAndDispatchNextPendingInput(ctx, taskID, "")
		}
		if !consumed {
			s.syncBusTaskPresenceFromStore(ctx, taskID)
		}
	}
	if res.NeedsRunnerSend && res.Attempt.MachineID != "" && s.runners.IsConnected(res.Attempt.MachineID) {
		_ = s.runners.CancelAttempt(res.Attempt.MachineID, protocol.AttemptCancelFrame{
			AttemptID:  res.Attempt.AttemptID,
			LeaseToken: res.Attempt.LeaseToken,
		})
	}
	return true
}
