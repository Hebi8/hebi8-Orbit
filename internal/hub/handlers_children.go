package hub

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

func (s *Server) createChildTaskInternal(
	ctx context.Context,
	parentTaskID string,
	req protocol.CreateChildTaskRequest,
	actorKind protocol.ActorKind,
	actorID string,
	idempHeader string,
) (protocol.CreateTaskResponse, int, string, error) {
	return s.createChildTaskInternalWithGuard(ctx, parentTaskID, req, actorKind, actorID, idempHeader, nil)
}

func (s *Server) createChildTaskInternalWithGuard(
	ctx context.Context,
	parentTaskID string,
	req protocol.CreateChildTaskRequest,
	actorKind protocol.ActorKind,
	actorID string,
	idempHeader string,
	runnerGuard *store.RunnerParentControlGuard,
) (protocol.CreateTaskResponse, int, string, error) {
	var resp protocol.CreateTaskResponse
	parentTaskID = strings.TrimSpace(parentTaskID)
	if parentTaskID == "" {
		return resp, http.StatusBadRequest, "ERR_MISSING_PARENT_TASK_ID", errors.New("parentTaskId is required")
	}
	if req.Adapter == protocol.AdapterSSHDeploy {
		return resp, http.StatusForbidden, "ERR_DEPLOY_FORBIDDEN", errors.New("child sessions cannot use ssh_deploy adapter")
	}

	parent, err := s.store.GetTask(ctx, parentTaskID)
	if errors.Is(err, store.ErrNotFound) {
		return resp, http.StatusNotFound, "ERR_TASK_NOT_FOUND", fmt.Errorf("parent task %s not found", parentTaskID)
	}
	if err != nil {
		return resp, http.StatusInternalServerError, "ERR_TASK_LOOKUP", err
	}
	if parent.ArchivedAt != nil {
		return resp, http.StatusConflict, "ERR_TASK_ARCHIVED", fmt.Errorf("parent task %s is archived", parentTaskID)
	}
	if parent.ProjectID == protocol.PAProjectID {
		return resp, http.StatusConflict, "ERR_PA_NO_SUBSESSIONS", fmt.Errorf("PA/Hebi8 session %s cannot attach child sessions", parentTaskID)
	}
	if parent.ParentTaskID != "" {
		return resp, http.StatusConflict, "ERR_MAX_SUBSESSION_DEPTH", fmt.Errorf("child session %s cannot spawn grandchild sessions (maximum depth is 1)", parentTaskID)
	}

	targetProjectID := strings.TrimSpace(req.ProjectID)
	if targetProjectID == "" {
		targetProjectID = parent.ProjectID
	}

	// Unconditionally reject routes resolving to ssh_deploy / ssh_outbound for child sessions,
	// even when requested by a human caller via POST /api/tasks/{taskId}/children.
	if proj, pErr := s.store.GetProject(ctx, targetProjectID); pErr == nil {
		if route, rErr := s.resolveExecutionRouteWithLocation(proj, req.RequiredCapability, req.Adapter, req.MachineID, req.PartID, req.LocationID); rErr == nil {
			if err := enforceChildNoDeployGuard(parentTaskID, route); err != nil {
				return resp, http.StatusForbidden, "ERR_DEPLOY_FORBIDDEN", err
			}
		}
	}

	settlePolicy := strings.TrimSpace(req.SettlePolicy)
	barrierGroup := strings.TrimSpace(req.BarrierGroup)
	delegatedByAtt := strings.TrimSpace(req.DelegatedByAttemptID)
	if settlePolicy == "" {
		if delegatedByAtt != "" {
			settlePolicy = "barrier"
			if barrierGroup == "" {
				barrierGroup = delegatedByAtt
			}
		} else {
			settlePolicy = "immediate"
		}
	}
	if settlePolicy == "barrier" && barrierGroup == "" {
		if delegatedByAtt != "" {
			barrierGroup = delegatedByAtt
		} else {
			barrierGroup = "default"
		}
	}

	createReq := protocol.CreateTaskRequest{
		Title:                strings.TrimSpace(req.Title),
		Goal:                 req.Goal,
		Tags:                 req.Tags,
		ParentTaskID:         parentTaskID,
		SettlePolicy:         settlePolicy,
		BarrierGroup:         barrierGroup,
		AfterTaskID:          strings.TrimSpace(req.AfterTaskID),
		ReviewGate:           req.ReviewGate,
		DelegatedByAttemptID: delegatedByAtt,
		DelegatedRole:        strings.TrimSpace(req.Role),
		NotifyParent:         req.NotifyParent,
		MachineID:            strings.TrimSpace(req.MachineID),
		PartID:               strings.TrimSpace(req.PartID),
		LocationID:           strings.TrimSpace(req.LocationID),
		UseWorktree:          req.UseWorktree,
		RequiredCapability:   strings.TrimSpace(req.RequiredCapability),
		Adapter:                req.Adapter,
		Config:                 req.Config,
		ExplicitFullPermission: req.ExplicitFullPermission,
		IdempotencyKey:         strings.TrimSpace(req.IdempotencyKey),
	}
	out, _, status, code, err := s.createTaskInternalWithGuards(ctx, targetProjectID, createReq, actorKind, actorID, idempHeader, nil, runnerGuard)
	return out, status, code, err
}

func (s *Server) handleCreateChildTask(w http.ResponseWriter, r *http.Request) {
	parentTaskID := chi.URLParam(r, "taskId")
	var req protocol.CreateChildTaskRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 2<<20)).Decode(&req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_JSON", "invalid request body")
		return
	}
	resp, status, code, err := s.createChildTaskInternal(
		r.Context(),
		parentTaskID,
		req,
		actorKindFromContext(r.Context()),
		actorFromContext(r.Context()),
		r.Header.Get("Idempotency-Key"),
	)
	if err != nil {
		writeAPIError(w, status, code, err.Error())
		return
	}
	writeJSON(w, status, resp)
}

func (s *Server) handleListChildTasks(w http.ResponseWriter, r *http.Request) {
	parentTaskID := chi.URLParam(r, "taskId")
	includeArchived := r.URL.Query().Get("includeArchived") == "1" || strings.EqualFold(r.URL.Query().Get("includeArchived"), "true")
	children, err := s.store.ListChildTasks(r.Context(), parentTaskID, includeArchived)
	if errors.Is(err, store.ErrNotFound) {
		writeAPIError(w, http.StatusNotFound, "ERR_TASK_NOT_FOUND", err.Error())
		return
	}
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "ERR_LIST_CHILDREN", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, protocol.ListChildrenResponse{
		ParentTaskID: parentTaskID,
		Children:     children,
	})
}

func (s *Server) handleGetTaskTranscript(w http.ResponseWriter, r *http.Request) {
	taskID := chi.URLParam(r, "taskId")
	limit := 10
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		v, err := strconv.Atoi(raw)
		if err != nil || v <= 0 {
			writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_LIMIT", "limit must be a positive integer")
			return
		}
		limit = v
	}
	resp, err := s.store.GetTaskTranscript(r.Context(), taskID, limit)
	if errors.Is(err, store.ErrNotFound) {
		writeAPIError(w, http.StatusNotFound, "ERR_TASK_NOT_FOUND", err.Error())
		return
	}
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "ERR_TASK_TRANSCRIPT", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

type runnerDelegateSpawnRequest struct {
	ParentTaskID         string `json:"parentTaskId"`
	ParentAttemptID      string `json:"parentAttemptId,omitempty"`
	ParentFullPermission *bool  `json:"parentFullPermission,omitempty"`
	protocol.CreateChildTaskRequest
}

type runnerDelegateListRequest struct {
	ParentTaskID    string `json:"parentTaskId"`
	ParentAttemptID string `json:"parentAttemptId"`
	IncludeArchived bool   `json:"includeArchived,omitempty"`
	IncludeTargets  bool   `json:"includeTargets,omitempty"`
}

type delegateMachineTarget struct {
	MachineID    string             `json:"machineId"`
	DisplayName  string             `json:"displayName"`
	Status       string             `json:"status"`
	Adapters     []protocol.Adapter `json:"adapters,omitempty"`
	Capabilities []string           `json:"capabilities,omitempty"`
}

type delegateProjectTarget struct {
	ProjectID         string           `json:"projectId"`
	DisplayName       string           `json:"displayName"`
	DefaultAdapter    protocol.Adapter `json:"defaultAdapter,omitempty"`
	DefaultCapability string           `json:"defaultCapability,omitempty"`
}

type runnerDelegateListResponse struct {
	ParentTaskID string                   `json:"parentTaskId"`
	Scope        string                   `json:"scope,omitempty"`
	Children     []protocol.ChildTaskView `json:"children"`
	Machines     []delegateMachineTarget  `json:"machines,omitempty"`
	Projects     []delegateProjectTarget  `json:"projects,omitempty"`
}

type runnerDelegateSendRequest struct {
	ParentTaskID    string                `json:"parentTaskId"`
	ParentAttemptID string                `json:"parentAttemptId"`
	ChildTaskID     string                `json:"childTaskId"`
	Action          string                `json:"action,omitempty"`
	InputID         string                `json:"inputId,omitempty"`
	Message         string                `json:"message"`
	Mode            protocol.FollowupMode `json:"mode,omitempty"`
	IdempotencyKey  string                `json:"idempotencyKey,omitempty"`
}

type runnerDelegateReadRequest struct {
	ParentTaskID    string `json:"parentTaskId"`
	ParentAttemptID string `json:"parentAttemptId"`
	ChildTaskID     string `json:"childTaskId"`
	Limit           int    `json:"limit,omitempty"`
}

type runnerDelegateCancelRequest struct {
	ParentTaskID    string `json:"parentTaskId"`
	ParentAttemptID string `json:"parentAttemptId"`
	ChildTaskID     string `json:"childTaskId"`
	Reason          string `json:"reason,omitempty"`
}

type runnerDelegateBoardReadRequest struct {
	ParentTaskID    string `json:"parentTaskId"`
	ParentAttemptID string `json:"parentAttemptId"`
	BoardTaskID     string `json:"boardTaskId,omitempty"`
	BeforeSeq       int64  `json:"beforeSeq,omitempty"`
	Limit           int    `json:"limit,omitempty"`
}

type runnerDelegateBoardPostRequest struct {
	ParentTaskID    string `json:"parentTaskId"`
	ParentAttemptID string `json:"parentAttemptId"`
	BoardTaskID     string `json:"boardTaskId,omitempty"`
	Body            string `json:"body"`
	TargetMention   string `json:"targetMention,omitempty"`
	Pinned          bool   `json:"pinned,omitempty"`
}

// verifyRunnerParentControl enforces live ownership across ALL 5 /api/runner/delegate/* endpoints:
// parent task exists & is unarchived, parentAttemptId is provided and currently the parent's active
// non-terminal attempt executing on runnerMachineID.
func (s *Server) verifyRunnerParentControl(ctx context.Context, runnerMachineID, parentTaskID, parentAttemptID string) (int, string, error) {
	runnerMachineID = strings.TrimSpace(runnerMachineID)
	parentTaskID = strings.TrimSpace(parentTaskID)
	parentAttemptID = strings.TrimSpace(parentAttemptID)
	if runnerMachineID == "" || parentTaskID == "" || parentAttemptID == "" {
		return http.StatusForbidden, "ERR_FORBIDDEN", errors.New("parentTaskId, parentAttemptId, and authenticated runner machine are required")
	}

	parentTask, err := s.store.GetTask(ctx, parentTaskID)
	if errors.Is(err, store.ErrNotFound) {
		return http.StatusForbidden, "ERR_FORBIDDEN", fmt.Errorf("parent task %s not found", parentTaskID)
	}
	if err != nil {
		return http.StatusInternalServerError, "ERR_TASK_LOOKUP", err
	}
	if parentTask.ArchivedAt != nil {
		return http.StatusForbidden, "ERR_FORBIDDEN", fmt.Errorf("parent task %s is archived", parentTaskID)
	}
	if parentTask.ActiveAttemptID != parentAttemptID {
		return http.StatusForbidden, "ERR_FORBIDDEN", fmt.Errorf("parentAttemptId %s is not the active attempt of %s", parentAttemptID, parentTaskID)
	}

	att, err := s.store.GetAttemptRecord(ctx, parentAttemptID)
	if errors.Is(err, store.ErrNotFound) {
		return http.StatusForbidden, "ERR_FORBIDDEN", fmt.Errorf("parentAttemptId %s not found", parentAttemptID)
	}
	if err != nil {
		return http.StatusInternalServerError, "ERR_ATTEMPT_LOOKUP", err
	}
	if att.TaskID != parentTaskID || att.MachineID != runnerMachineID {
		return http.StatusForbidden, "ERR_FORBIDDEN", errors.New("parentAttemptId does not match parentTaskId and runner machine")
	}
	if !slices.Contains(protocol.ActiveAttemptStates, att.State) {
		return http.StatusForbidden, "ERR_FORBIDDEN", fmt.Errorf("parentAttemptId %s is no longer active (state=%s)", parentAttemptID, att.State)
	}
	if att.LeaseExpiresAt < time.Now().UnixMilli() {
		return http.StatusForbidden, "ERR_FORBIDDEN", fmt.Errorf("parentAttemptId %s lease has expired", parentAttemptID)
	}
	return http.StatusOK, "", nil
}

func (s *Server) handleRunnerDelegateSpawn(w http.ResponseWriter, r *http.Request) {
	runnerMachineID := strings.TrimSpace(r.Header.Get("X-Orbit-Machine-Id"))
	var req runnerDelegateSpawnRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 2<<20)).Decode(&req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_JSON", "invalid request body")
		return
	}
	req.ParentTaskID = strings.TrimSpace(req.ParentTaskID)
	req.ParentAttemptID = strings.TrimSpace(req.ParentAttemptID)
	if st, code, err := s.verifyRunnerParentControl(r.Context(), runnerMachineID, req.ParentTaskID, req.ParentAttemptID); err != nil {
		writeAPIError(w, st, code, err.Error())
		return
	}
	req.DelegatedByAttemptID = req.ParentAttemptID
	guard := &store.RunnerParentControlGuard{
		MachineID:            runnerMachineID,
		ParentTaskID:         req.ParentTaskID,
		ParentAttemptID:      req.ParentAttemptID,
		ParentFullPermission: req.ParentFullPermission,
	}

	resp, status, code, err := s.createChildTaskInternalWithGuard(
		r.Context(),
		req.ParentTaskID,
		req.CreateChildTaskRequest,
		protocol.ActorAgent,
		"agent:"+runnerMachineID,
		r.Header.Get("Idempotency-Key"),
		guard,
	)
	if err != nil {
		writeAPIError(w, status, code, err.Error())
		return
	}
	s.writeDelegateJSONWithBusPiggyback(r.Context(), w, status, req.ParentTaskID, req.ParentAttemptID, resp)
}

func (s *Server) handleRunnerDelegateList(w http.ResponseWriter, r *http.Request) {
	runnerMachineID := strings.TrimSpace(r.Header.Get("X-Orbit-Machine-Id"))
	var req runnerDelegateListRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_JSON", "invalid request body")
		return
	}
	req.ParentTaskID = strings.TrimSpace(req.ParentTaskID)
	req.ParentAttemptID = strings.TrimSpace(req.ParentAttemptID)
	if st, code, err := s.verifyRunnerParentControl(r.Context(), runnerMachineID, req.ParentTaskID, req.ParentAttemptID); err != nil {
		writeAPIError(w, st, code, err.Error())
		return
	}
	callerTask, err := s.store.GetTask(r.Context(), req.ParentTaskID)
	if errors.Is(err, store.ErrNotFound) {
		writeAPIError(w, http.StatusNotFound, "ERR_TASK_NOT_FOUND", err.Error())
		return
	}
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "ERR_TASK_LOOKUP", err.Error())
		return
	}

	// Child sessions (depth = 1) list peer siblings sharing the same parent (excluding self)
	// and do not receive spawn targets because grandchild delegation is forbidden.
	if callerTask.ParentTaskID != "" {
		allSiblings, err := s.store.ListChildTasks(r.Context(), callerTask.ParentTaskID, req.IncludeArchived)
		if errors.Is(err, store.ErrNotFound) {
			writeAPIError(w, http.StatusNotFound, "ERR_TASK_NOT_FOUND", err.Error())
			return
		}
		if err != nil {
			writeAPIError(w, http.StatusInternalServerError, "ERR_LIST_CHILDREN", err.Error())
			return
		}
		peers := make([]protocol.ChildTaskView, 0, len(allSiblings))
		for _, sib := range allSiblings {
			if sib.TaskID == callerTask.TaskID {
				continue
			}
			peers = append(peers, sib)
		}
		s.writeDelegateJSONWithBusPiggyback(r.Context(), w, http.StatusOK, req.ParentTaskID, req.ParentAttemptID, runnerDelegateListResponse{
			ParentTaskID: callerTask.ParentTaskID,
			Scope:        "siblings",
			Children:     peers,
		})
		return
	}

	children, err := s.store.ListChildTasks(r.Context(), req.ParentTaskID, req.IncludeArchived)
	if errors.Is(err, store.ErrNotFound) {
		writeAPIError(w, http.StatusNotFound, "ERR_TASK_NOT_FOUND", err.Error())
		return
	}
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "ERR_LIST_CHILDREN", err.Error())
		return
	}

	out := runnerDelegateListResponse{
		ParentTaskID: req.ParentTaskID,
		Scope:        "children",
		Children:     children,
	}
	if req.IncludeTargets && callerTask.ProjectID != protocol.PAProjectID {
		yamlMachines := s.effectiveYAMLMachines()
		if boot, bErr := s.store.Bootstrap(r.Context(), yamlMachines); bErr == nil {
			machines := s.enrichMachineViews(r.Context(), boot.Machines)
			for _, m := range machines {
				if m.TransportMode == protocol.TransportSSHOutbound {
					continue
				}
				dn := m.DisplayAlias
				if dn == "" {
					dn = m.DisplayName
				}
				out.Machines = append(out.Machines, delegateMachineTarget{
					MachineID:    m.MachineID,
					DisplayName:  dn,
					Status:       string(m.Status),
					Adapters:     m.Adapters,
					Capabilities: m.Capabilities,
				})
			}
			for _, p := range boot.Projects {
				if p.ProjectID == protocol.PAProjectID {
					continue
				}
				out.Projects = append(out.Projects, delegateProjectTarget{
					ProjectID:         p.ProjectID,
					DisplayName:       p.DisplayName,
					DefaultAdapter:    p.DefaultAdapter,
					DefaultCapability: p.DefaultCapability,
				})
			}
		}
	}
	s.writeDelegateJSONWithBusPiggyback(r.Context(), w, http.StatusOK, req.ParentTaskID, req.ParentAttemptID, out)
}

func (s *Server) verifyDirectChildScope(ctx context.Context, parentTaskID, childTaskID string) (int, string, error) {
	parentTaskID = strings.TrimSpace(parentTaskID)
	childTaskID = strings.TrimSpace(childTaskID)
	if parentTaskID == "" || childTaskID == "" {
		return http.StatusBadRequest, "ERR_INVALID_INPUT", errors.New("parentTaskId and childTaskId are required")
	}
	ok, err := s.store.IsDirectChildTask(ctx, parentTaskID, childTaskID)
	if err != nil {
		return http.StatusInternalServerError, "ERR_SCOPE_CHECK", err
	}
	if !ok {
		return http.StatusForbidden, "ERR_FORBIDDEN", fmt.Errorf("task %s is not a direct child of top-level parent %s", childTaskID, parentTaskID)
	}
	return http.StatusOK, "", nil
}

func (s *Server) verifyDelegateCollabScope(ctx context.Context, callerTaskID, targetTaskID string) (string, int, string, error) {
	callerTaskID = strings.TrimSpace(callerTaskID)
	targetTaskID = strings.TrimSpace(targetTaskID)
	if callerTaskID == "" || targetTaskID == "" {
		return "", http.StatusBadRequest, "ERR_INVALID_INPUT", errors.New("parentTaskId and childTaskId are required")
	}
	isDirectChild, err := s.store.IsDirectChildTask(ctx, callerTaskID, targetTaskID)
	if err != nil {
		return "", http.StatusInternalServerError, "ERR_SCOPE_CHECK", err
	}
	if isDirectChild {
		return "parent", http.StatusOK, "", nil
	}
	isSib, err := s.store.IsSiblingTask(ctx, callerTaskID, targetTaskID)
	if err != nil {
		return "", http.StatusInternalServerError, "ERR_SCOPE_CHECK", err
	}
	if isSib {
		return "sibling", http.StatusOK, "", nil
	}
	return "", http.StatusForbidden, "ERR_FORBIDDEN", fmt.Errorf("task %s is neither a direct child nor a sibling of %s", targetTaskID, callerTaskID)
}

func (s *Server) handleRunnerDelegateSend(w http.ResponseWriter, r *http.Request) {
	runnerMachineID := strings.TrimSpace(r.Header.Get("X-Orbit-Machine-Id"))
	var req runnerDelegateSendRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_JSON", "invalid request body")
		return
	}
	if st, code, err := s.verifyRunnerParentControl(r.Context(), runnerMachineID, req.ParentTaskID, req.ParentAttemptID); err != nil {
		writeAPIError(w, st, code, err.Error())
		return
	}
	relation, st, code, err := s.verifyDelegateCollabScope(r.Context(), req.ParentTaskID, req.ChildTaskID)
	if err != nil {
		writeAPIError(w, st, code, err.Error())
		return
	}
	action := strings.ToLower(strings.TrimSpace(req.Action))
	if action == "" {
		action = "send"
	}
	guard := &store.RunnerParentControlGuard{
		MachineID:       runnerMachineID,
		ParentTaskID:    strings.TrimSpace(req.ParentTaskID),
		ParentAttemptID: strings.TrimSpace(req.ParentAttemptID),
		AllowSibling:    true,
	}
	childTaskID := strings.TrimSpace(req.ChildTaskID)
	actorID := "agent:" + runnerMachineID

	switch action {
	case "list_queue":
		items, err := s.store.ListDelegatePendingInputs(r.Context(), guard, childTaskID)
		if errors.Is(err, store.ErrForbidden) {
			writeAPIError(w, http.StatusForbidden, "ERR_FORBIDDEN", err.Error())
			return
		}
		if errors.Is(err, store.ErrNotFound) {
			writeAPIError(w, http.StatusNotFound, "ERR_TASK_NOT_FOUND", err.Error())
			return
		}
		if errors.Is(err, store.ErrInvalidInput) {
			writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_INPUT", err.Error())
			return
		}
		if err != nil {
			writeAPIError(w, http.StatusInternalServerError, "ERR_QUEUE_LIST", err.Error())
			return
		}
		s.writeDelegateJSONWithBusPiggyback(r.Context(), w, http.StatusOK, req.ParentTaskID, req.ParentAttemptID, map[string]any{
			"action":      "list_queue",
			"childTaskId": childTaskID,
			"relation":    relation,
			"items":       items,
		})
		return

	case "withdraw":
		inputID := strings.TrimSpace(req.InputID)
		ev, err := s.store.WithdrawDelegatePendingInput(r.Context(), guard, childTaskID, inputID, actorID)
		if errors.Is(err, store.ErrForbidden) {
			writeAPIError(w, http.StatusForbidden, "ERR_FORBIDDEN", err.Error())
			return
		}
		if errors.Is(err, store.ErrNotFound) {
			writeAPIError(w, http.StatusNotFound, "ERR_NOT_FOUND", err.Error())
			return
		}
		if errors.Is(err, store.ErrConflict) {
			writeAPIError(w, http.StatusConflict, "ERR_CONFLICT", err.Error())
			return
		}
		if errors.Is(err, store.ErrInvalidInput) {
			writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_INPUT", err.Error())
			return
		}
		if err != nil {
			writeAPIError(w, http.StatusInternalServerError, "ERR_QUEUE_WITHDRAW", err.Error())
			return
		}
		if ev != nil {
			s.broker.Broadcast(*ev)
		}
		s.ackPendingInputMirror(r.Context(), childTaskID, inputID)
		s.reconcileTaskQueueAfterEdit(r.Context(), childTaskID)
		s.triggerChildNotificationDrainAsync()
		s.writeDelegateJSONWithBusPiggyback(r.Context(), w, http.StatusOK, req.ParentTaskID, req.ParentAttemptID, map[string]any{
			"action":      "withdraw",
			"childTaskId": childTaskID,
			"inputId":     inputID,
			"withdrawn":   true,
		})
		return

	case "replace":
		inputID := strings.TrimSpace(req.InputID)
		pi, ev, err := s.store.ReplaceDelegatePendingInput(r.Context(), guard, childTaskID, inputID, strings.TrimSpace(req.Message), actorID)
		if errors.Is(err, store.ErrForbidden) {
			writeAPIError(w, http.StatusForbidden, "ERR_FORBIDDEN", err.Error())
			return
		}
		if errors.Is(err, store.ErrNotFound) {
			writeAPIError(w, http.StatusNotFound, "ERR_NOT_FOUND", err.Error())
			return
		}
		if errors.Is(err, store.ErrConflict) {
			writeAPIError(w, http.StatusConflict, "ERR_CONFLICT", err.Error())
			return
		}
		if errors.Is(err, store.ErrInvalidInput) {
			writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_INPUT", err.Error())
			return
		}
		if err != nil {
			writeAPIError(w, http.StatusInternalServerError, "ERR_QUEUE_REPLACE", err.Error())
			return
		}
		if ev != nil {
			s.broker.Broadcast(*ev)
		}
		s.refreshPendingInputMirror(r.Context(), childTaskID, pi, protocol.ActorAgent, actorID)
		s.writeDelegateJSONWithBusPiggyback(r.Context(), w, http.StatusOK, req.ParentTaskID, req.ParentAttemptID, map[string]any{
			"action":         "replace",
			"childTaskId":    childTaskID,
			"inputId":        pi.InputID,
			"pendingInputId": pi.InputID,
			"pendingInput":   pi,
		})
		return

	case "send":
		mode := req.Mode
		if mode == "" {
			mode = protocol.FollowupModeQueue
		}
		if mode != protocol.FollowupModeQueue && mode != protocol.FollowupModeSteer {
			writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_MODE", "mode must be queue or steer")
			return
		}
		idemKey := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
		if idemKey == "" {
			idemKey = strings.TrimSpace(req.IdempotencyKey)
		}
		var sendIdemp *store.PAActionIdempotencySpec
		if idemKey != "" {
			paramSum := sha256.Sum256([]byte(childTaskID + "\x00" + string(mode) + "\x00" + strings.TrimSpace(req.Message)))
			sendIdemp = &store.PAActionIdempotencySpec{
				Key:       "delegate_send:" + runnerMachineID + ":" + strings.TrimSpace(req.ParentTaskID) + ":" + idemKey,
				Action:    "delegate_send",
				ParamHash: hex.EncodeToString(paramSum[:]),
			}
		}
		resp, replayed, status, code, err := s.followupTaskWithRunnerGuard(
			r.Context(),
			childTaskID,
			protocol.FollowupTaskRequest{
				Message: req.Message,
				Mode:    mode,
			},
			protocol.ActorAgent,
			actorID,
			map[string]any{
				"delegatedFromTaskId": strings.TrimSpace(req.ParentTaskID),
				"delegatedRelation":   relation,
			},
			sendIdemp,
			guard,
			&store.RecordDelegationSentParams{
				SenderTaskID:    strings.TrimSpace(req.ParentTaskID),
				SenderAttemptID: strings.TrimSpace(req.ParentAttemptID),
				TargetTaskID:    childTaskID,
				Relation:        relation,
				Mode:            mode,
				Summary:         strings.TrimSpace(req.Message),
				ActorID:         actorID,
			},
		)
		if err != nil {
			writeAPIError(w, status, code, err.Error())
			return
		}
		if replayed != nil {
			resp = protocol.FollowupTaskResponse{Mode: mode}
			if taskSummary, tErr := s.store.GetTask(r.Context(), childTaskID); tErr == nil {
				resp.Task = taskSummary
			}
			if inpID, _ := replayed.Data["inputId"].(string); strings.TrimSpace(inpID) != "" {
				resp.PendingInputID = strings.TrimSpace(inpID)
				if pi, pErr := s.store.GetPendingInput(r.Context(), childTaskID, resp.PendingInputID); pErr == nil {
					resp.PendingInput = &pi
				}
			}
			if attID, _ := replayed.Data["attemptId"].(string); strings.TrimSpace(attID) != "" {
				if attRec, aErr := s.store.GetAttemptRecord(r.Context(), strings.TrimSpace(attID)); aErr == nil {
					v := attRec.AttemptView
					resp.Attempt = &v
				}
			}
		}
		s.writeDelegateJSONWithBusPiggyback(r.Context(), w, status, req.ParentTaskID, req.ParentAttemptID, resp)
		return

	default:
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_ACTION", "action must be send, list_queue, withdraw, or replace")
		return
	}
}

func (s *Server) handleRunnerDelegateRead(w http.ResponseWriter, r *http.Request) {
	runnerMachineID := strings.TrimSpace(r.Header.Get("X-Orbit-Machine-Id"))
	var req runnerDelegateReadRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_JSON", "invalid request body")
		return
	}
	if st, code, err := s.verifyRunnerParentControl(r.Context(), runnerMachineID, req.ParentTaskID, req.ParentAttemptID); err != nil {
		writeAPIError(w, st, code, err.Error())
		return
	}
	if _, st, code, err := s.verifyDelegateCollabScope(r.Context(), req.ParentTaskID, req.ChildTaskID); err != nil {
		writeAPIError(w, st, code, err.Error())
		return
	}
	resp, err := s.store.GetTaskTranscript(r.Context(), strings.TrimSpace(req.ChildTaskID), req.Limit)
	if errors.Is(err, store.ErrNotFound) {
		writeAPIError(w, http.StatusNotFound, "ERR_TASK_NOT_FOUND", err.Error())
		return
	}
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "ERR_TASK_TRANSCRIPT", err.Error())
		return
	}
	s.writeDelegateJSONWithBusPiggyback(r.Context(), w, http.StatusOK, req.ParentTaskID, req.ParentAttemptID, resp)
}

func (s *Server) handleRunnerDelegateCancel(w http.ResponseWriter, r *http.Request) {
	runnerMachineID := strings.TrimSpace(r.Header.Get("X-Orbit-Machine-Id"))
	var req runnerDelegateCancelRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_JSON", "invalid request body")
		return
	}
	if st, code, err := s.verifyRunnerParentControl(r.Context(), runnerMachineID, req.ParentTaskID, req.ParentAttemptID); err != nil {
		writeAPIError(w, st, code, err.Error())
		return
	}
	if st, code, err := s.verifyDirectChildScope(r.Context(), req.ParentTaskID, req.ChildTaskID); err != nil {
		writeAPIError(w, st, code, err.Error())
		return
	}
	reason := strings.TrimSpace(req.Reason)
	if reason == "" {
		reason = "cancelled by parent session " + strings.TrimSpace(req.ParentTaskID)
	}
	guard := &store.RunnerParentControlGuard{
		MachineID:       runnerMachineID,
		ParentTaskID:    strings.TrimSpace(req.ParentTaskID),
		ParentAttemptID: strings.TrimSpace(req.ParentAttemptID),
	}
	resp, _, status, code, err := s.cancelTaskInternalWithGuards(r.Context(), strings.TrimSpace(req.ChildTaskID), "agent:"+runnerMachineID, reason, nil, guard)
	if err != nil {
		writeAPIError(w, status, code, err.Error())
		return
	}
	s.writeDelegateJSONWithBusPiggyback(r.Context(), w, status, req.ParentTaskID, req.ParentAttemptID, resp)
}

func (s *Server) handleRunnerDelegateBoardRead(w http.ResponseWriter, r *http.Request) {
	runnerMachineID := strings.TrimSpace(r.Header.Get("X-Orbit-Machine-Id"))
	var req runnerDelegateBoardReadRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_JSON", "invalid request body")
		return
	}
	guard := &store.RunnerParentControlGuard{
		MachineID:       runnerMachineID,
		ParentTaskID:    strings.TrimSpace(req.ParentTaskID),
		ParentAttemptID: strings.TrimSpace(req.ParentAttemptID),
	}
	board, err := s.store.GetRunnerDelegateBoard(r.Context(), guard, strings.TrimSpace(req.BoardTaskID), req.BeforeSeq, req.Limit)
	if errors.Is(err, store.ErrForbidden) {
		writeAPIError(w, http.StatusForbidden, "ERR_FORBIDDEN", err.Error())
		return
	}
	if errors.Is(err, store.ErrNotFound) {
		writeAPIError(w, http.StatusNotFound, "ERR_TASK_NOT_FOUND", err.Error())
		return
	}
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "ERR_BOARD_GET", err.Error())
		return
	}
	s.writeDelegateJSONWithBusPiggyback(r.Context(), w, http.StatusOK, req.ParentTaskID, req.ParentAttemptID, board)
}

func (s *Server) handleRunnerDelegateBoardPost(w http.ResponseWriter, r *http.Request) {
	runnerMachineID := strings.TrimSpace(r.Header.Get("X-Orbit-Machine-Id"))
	var req runnerDelegateBoardPostRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_JSON", "invalid request body")
		return
	}
	guard := &store.RunnerParentControlGuard{
		MachineID:       runnerMachineID,
		ParentTaskID:    strings.TrimSpace(req.ParentTaskID),
		ParentAttemptID: strings.TrimSpace(req.ParentAttemptID),
	}
	extKey := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	msg, ev, err := s.store.PostRunnerDelegateBoardMessage(r.Context(), guard, strings.TrimSpace(req.BoardTaskID), req.Body, req.TargetMention, extKey, req.Pinned)
	if errors.Is(err, store.ErrForbidden) {
		writeAPIError(w, http.StatusForbidden, "ERR_FORBIDDEN", err.Error())
		return
	}
	if errors.Is(err, store.ErrInvalidInput) {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_INPUT", err.Error())
		return
	}
	if errors.Is(err, store.ErrNotFound) {
		writeAPIError(w, http.StatusNotFound, "ERR_TASK_NOT_FOUND", err.Error())
		return
	}
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "ERR_BOARD_POST", err.Error())
		return
	}
	if ev != nil {
		s.broker.Broadcast(*ev)
		s.deliverBoardMessageMentions(r.Context(), msg.TaskID, &msg, strings.TrimSpace(req.ParentTaskID), protocol.ActorAgent, "agent:"+runnerMachineID)
	}
	s.writeDelegateJSONWithBusPiggyback(r.Context(), w, http.StatusCreated, req.ParentTaskID, req.ParentAttemptID, msg)
}
