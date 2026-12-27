package hub

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

func (s *Server) handleGetTaskContextGoals(w http.ResponseWriter, r *http.Request) {
	taskID := strings.TrimSpace(chi.URLParam(r, "taskId"))
	view, err := s.store.GetTaskGoalTrail(r.Context(), taskID)
	if errors.Is(err, store.ErrNotFound) {
		writeAPIError(w, http.StatusNotFound, "ERR_TASK_NOT_FOUND", err.Error())
		return
	}
	if errors.Is(err, store.ErrInvalidInput) {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_INPUT", err.Error())
		return
	}
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "ERR_CONTEXT_GOALS", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, view)
}

func (s *Server) handleUpdateTaskContextGoals(w http.ResponseWriter, r *http.Request) {
	taskID := strings.TrimSpace(chi.URLParam(r, "taskId"))
	var req protocol.UpdateTaskGoalRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<18)).Decode(&req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_JSON", "invalid request body")
		return
	}
	actorKind := actorKindFromContext(r.Context())
	if actorKind == protocol.ActorAgent {
		attemptID := strings.TrimSpace(r.Header.Get("X-Orbit-Attempt-Id"))
		if attemptID == "" {
			writeAPIError(w, http.StatusForbidden, "ERR_FORBIDDEN", "agent goal trail update requires active X-Orbit-Attempt-Id matching target task")
			return
		}
		if st, code, err := s.verifyActiveTaskAttemptOwnership(r.Context(), taskID, attemptID, ""); err != nil {
			writeAPIError(w, st, code, err.Error())
			return
		}
	}
	view, ev, err := s.store.UpdateTaskGoalTrail(
		r.Context(),
		taskID,
		actorKind,
		actorFromContext(r.Context()),
		req,
	)
	if errors.Is(err, store.ErrNotFound) {
		writeAPIError(w, http.StatusNotFound, "ERR_TASK_NOT_FOUND", err.Error())
		return
	}
	if errors.Is(err, store.ErrForbidden) {
		writeAPIError(w, http.StatusForbidden, "ERR_FORBIDDEN", err.Error())
		return
	}
	if errors.Is(err, store.ErrTaskArchived) {
		writeAPIError(w, http.StatusConflict, "ERR_TASK_ARCHIVED", err.Error())
		return
	}
	if errors.Is(err, store.ErrInvalidInput) {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_INPUT", err.Error())
		return
	}
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "ERR_CONTEXT_GOALS_UPDATE", err.Error())
		return
	}
	s.broker.Broadcast(ev)
	writeJSON(w, http.StatusOK, view)
}

type runnerDelegateContextGoalRequest struct {
	TaskID    string                         `json:"taskId"`
	AttemptID string                         `json:"attemptId"`
	Goal      protocol.UpdateTaskGoalRequest `json:"goal"`
}

func (s *Server) handleRunnerDelegateContextGoal(w http.ResponseWriter, r *http.Request) {
	runnerMachineID := strings.TrimSpace(r.Header.Get("X-Orbit-Machine-Id"))
	var req runnerDelegateContextGoalRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<18)).Decode(&req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_JSON", "invalid request body")
		return
	}
	if st, code, err := s.verifyRunnerParentControl(r.Context(), runnerMachineID, req.TaskID, req.AttemptID); err != nil {
		writeAPIError(w, st, code, err.Error())
		return
	}
	taskID := strings.TrimSpace(req.TaskID)
	task, err := s.store.GetTask(r.Context(), taskID)
	if errors.Is(err, store.ErrNotFound) {
		writeAPIError(w, http.StatusNotFound, "ERR_TASK_NOT_FOUND", err.Error())
		return
	}
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "ERR_TASK_LOOKUP", err.Error())
		return
	}
	if strings.TrimSpace(task.ParentTaskID) != "" {
		writeAPIError(w, http.StatusForbidden, "ERR_FORBIDDEN", "goal trail is forbidden on child sub-sessions")
		return
	}
	view, ev, err := s.store.UpdateTaskGoalTrail(
		r.Context(),
		taskID,
		protocol.ActorAgent,
		"agent:"+runnerMachineID,
		req.Goal,
	)
	if errors.Is(err, store.ErrNotFound) {
		writeAPIError(w, http.StatusNotFound, "ERR_TASK_NOT_FOUND", err.Error())
		return
	}
	if errors.Is(err, store.ErrForbidden) {
		writeAPIError(w, http.StatusForbidden, "ERR_FORBIDDEN", err.Error())
		return
	}
	if errors.Is(err, store.ErrTaskArchived) {
		writeAPIError(w, http.StatusConflict, "ERR_TASK_ARCHIVED", err.Error())
		return
	}
	if errors.Is(err, store.ErrInvalidInput) {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_INPUT", err.Error())
		return
	}
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "ERR_CONTEXT_GOALS_UPDATE", err.Error())
		return
	}
	s.broker.Broadcast(ev)
	s.writeDelegateJSONWithBusPiggyback(r.Context(), w, http.StatusOK, taskID, req.AttemptID, view)
}
