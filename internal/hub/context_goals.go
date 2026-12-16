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
	view, ev, err := s.store.UpdateTaskGoalTrail(
		r.Context(),
		taskID,
		actorKindFromContext(r.Context()),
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
