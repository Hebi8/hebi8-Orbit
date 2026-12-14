package hub

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

func (s *Server) handleGetTaskContextDecisions(w http.ResponseWriter, r *http.Request) {
	taskID := strings.TrimSpace(chi.URLParam(r, "taskId"))
	resp, err := s.store.GetTaskContextDecisions(r.Context(), taskID)
	if errors.Is(err, store.ErrNotFound) {
		writeAPIError(w, http.StatusNotFound, "ERR_TASK_NOT_FOUND", err.Error())
		return
	}
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "ERR_CONTEXT_DECISIONS", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleRecordTaskContextDecision(w http.ResponseWriter, r *http.Request) {
	taskID := strings.TrimSpace(chi.URLParam(r, "taskId"))
	var req protocol.RecordContextDecisionRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_JSON", "invalid request body")
		return
	}
	actorKind := actorKindFromContext(r.Context())
	actorID := actorFromContext(r.Context())
	dec, ev, err := s.store.RecordContextDecision(r.Context(), store.RecordContextDecisionParams{
		TaskID:              taskID,
		ActorKind:           actorKind,
		ActorID:             actorID,
		ExplicitHumanAction: actorKind == protocol.ActorHuman,
		Request:             req,
	})
	if err != nil {
		writeContextDecisionError(w, err)
		return
	}
	s.broker.Broadcast(ev)
	writeJSON(w, http.StatusCreated, dec)
}

func (s *Server) handleListTaskContextInputs(w http.ResponseWriter, r *http.Request) {
	taskID := strings.TrimSpace(chi.URLParam(r, "taskId"))
	limit := 50
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			limit = n
		}
	}
	inputs, err := s.store.ListTaskContextInputs(r.Context(), taskID, limit)
	if errors.Is(err, store.ErrNotFound) {
		writeAPIError(w, http.StatusNotFound, "ERR_TASK_NOT_FOUND", err.Error())
		return
	}
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "ERR_CONTEXT_INPUTS", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, protocol.TaskContextInputsResponse{
		TaskID: taskID,
		Inputs: inputs,
	})
}

func (s *Server) handleGetTaskWorkingView(w http.ResponseWriter, r *http.Request) {
	taskID := strings.TrimSpace(chi.URLParam(r, "taskId"))
	targetAdapter := protocol.Adapter(strings.TrimSpace(r.URL.Query().Get("adapter")))
	purpose := strings.TrimSpace(r.URL.Query().Get("purpose"))
	if purpose == "" {
		purpose = "inspect"
	}

	req := WorkingViewRequest{
		TaskID:        taskID,
		TargetAdapter: targetAdapter,
		Purpose:       purpose,
	}

	// If inspecting the Hebi8 main conversation, enrich with committed Git-Tree nodes/pins.
	if task, tErr := s.store.GetTask(r.Context(), taskID); tErr == nil && task.ProjectID == protocol.PAProjectID {
		if dbState, stErr := s.store.GetHebi8RolloverState(r.Context()); stErr == nil && dbState.Generation > 0 {
			s.hebi8Mu.Lock()
			line := s.hebi8Line()
			if hydrated, hErr := s.hydrateRolloverStateCommittedIDs(r.Context(), taskID, dbState, line); hErr == nil {
				dbState = hydrated
			}
			if nodes, pins, lErr := line.LoadCommitted(dbState); lErr == nil {
				summaries := make(map[string]string, len(nodes))
				for _, n := range nodes {
					if md, mErr := line.ReadSummary(n.ID); mErr == nil {
						summaries[n.ID] = md
					}
				}
				req.Hebi8Nodes = nodes
				req.Hebi8Summaries = summaries
				req.Hebi8Pins = pins
			}
			s.hebi8Mu.Unlock()
		}
	}

	resp, err := s.AssembleWorkingView(r.Context(), req)
	if errors.Is(err, store.ErrNotFound) {
		writeAPIError(w, http.StatusNotFound, "ERR_TASK_NOT_FOUND", err.Error())
		return
	}
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "ERR_WORKING_VIEW", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleGetHebi8Decisions(w http.ResponseWriter, r *http.Request) {
	mainTask, err := s.ensureHebi8MainTask(r.Context())
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "ERR_HEBI8_MAIN", err.Error())
		return
	}
	resp, err := s.store.GetTaskContextDecisions(r.Context(), mainTask.TaskID)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "ERR_CONTEXT_DECISIONS", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleRecordHebi8Decision(w http.ResponseWriter, r *http.Request) {
	mainTask, err := s.ensureHebi8MainTask(r.Context())
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "ERR_HEBI8_MAIN", err.Error())
		return
	}
	var req protocol.RecordContextDecisionRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_JSON", "invalid request body")
		return
	}
	actorKind := actorKindFromContext(r.Context())
	actorID := actorFromContext(r.Context())
	dec, ev, err := s.store.RecordContextDecision(r.Context(), store.RecordContextDecisionParams{
		TaskID:              mainTask.TaskID,
		ActorKind:           actorKind,
		ActorID:             actorID,
		ExplicitHumanAction: actorKind == protocol.ActorHuman,
		Request:             req,
	})
	if err != nil {
		writeContextDecisionError(w, err)
		return
	}
	s.broker.Broadcast(ev)
	writeJSON(w, http.StatusCreated, dec)
}

type runnerDelegateContextDecisionRequest struct {
	TaskID    string                                `json:"taskId"`
	AttemptID string                                `json:"attemptId"`
	Decision  protocol.RecordContextDecisionRequest `json:"decision"`
}

// handleRunnerDelegateContextDecision allows a running agent/model session to submit a context.decision
// strictly under Hub authority enforcement (ExplicitHumanAction is ALWAYS false):
//   - With a Hub-verified exact byte-range + sha256 human quote -> confirmed_human.
//   - Without a quote (even if request claims authority="confirmed_human") -> candidate_unverified.
//   - With a forged/mismatched quote or quote targeting a machine receipt -> 403 ERR_FORBIDDEN.
func (s *Server) handleRunnerDelegateContextDecision(w http.ResponseWriter, r *http.Request) {
	runnerMachineID := strings.TrimSpace(r.Header.Get("X-Orbit-Machine-Id"))
	var req runnerDelegateContextDecisionRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_JSON", "invalid request body")
		return
	}
	if st, code, err := s.verifyRunnerParentControl(r.Context(), runnerMachineID, req.TaskID, req.AttemptID); err != nil {
		writeAPIError(w, st, code, err.Error())
		return
	}
	dec, ev, err := s.store.RecordContextDecision(r.Context(), store.RecordContextDecisionParams{
		TaskID:              strings.TrimSpace(req.TaskID),
		ActorKind:           protocol.ActorAgent,
		ActorID:             "agent:" + runnerMachineID,
		ExplicitHumanAction: false,
		Request:             req.Decision,
	})
	if err != nil {
		writeContextDecisionError(w, err)
		return
	}
	s.broker.Broadcast(ev)
	s.writeDelegateJSONWithBusPiggyback(r.Context(), w, http.StatusCreated, req.TaskID, req.AttemptID, dec)
}

func writeContextDecisionError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeAPIError(w, http.StatusNotFound, "ERR_TASK_NOT_FOUND", err.Error())
	case errors.Is(err, store.ErrTaskArchived):
		writeAPIError(w, http.StatusConflict, "ERR_TASK_ARCHIVED", err.Error())
	case errors.Is(err, store.ErrForbidden):
		writeAPIError(w, http.StatusForbidden, "ERR_FORBIDDEN", err.Error())
	case errors.Is(err, store.ErrInvalidInput):
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_INPUT", err.Error())
	default:
		writeAPIError(w, http.StatusInternalServerError, "ERR_CONTEXT_DECISION", err.Error())
	}
}
