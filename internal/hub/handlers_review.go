package hub

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/Hebi8/hebi8-Orbit/internal/gitops"
	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

func parseTaskReviewScopeParam(raw string) (string, error) {
	s := strings.ToLower(strings.TrimSpace(raw))
	switch s {
	case "", "step", "total":
		return s, nil
	default:
		return "", fmt.Errorf("scope must be step or total")
	}
}

func resolveEffectiveReviewScope(parsed, parentTaskID string) string {
	if parsed != "" {
		return parsed
	}
	if parentTaskID != "" {
		return "total"
	}
	return "step"
}

func (s *Server) handleGetTaskReview(w http.ResponseWriter, r *http.Request) {
	taskID := chi.URLParam(r, "taskId")
	parsedScope, err := parseTaskReviewScopeParam(r.URL.Query().Get("scope"))
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_SCOPE", err.Error())
		return
	}

	data, err := s.store.ComputeTaskCodeReview(r.Context(), taskID, true)
	if errors.Is(err, store.ErrNotFound) {
		writeAPIError(w, http.StatusNotFound, "ERR_TASK_NOT_FOUND", "task not found")
		return
	}
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "ERR_TASK_REVIEW", err.Error())
		return
	}

	scope := resolveEffectiveReviewScope(parsedScope, data.ParentTaskID)
	activeBase := data.Summary.StepBaseSHA
	diffFiles := data.StepFiles
	if scope == "total" {
		activeBase = data.Summary.TotalBaseSHA
		diffFiles = data.TotalFiles
	}
	if diffFiles == nil {
		diffFiles = []protocol.DiffFileStat{}
	}
	annotations := data.Annotations
	if annotations == nil {
		annotations = []protocol.AnnotationView{}
	}

	writeJSON(w, http.StatusOK, protocol.TaskCodeReviewResponse{
		TaskID:      taskID,
		Scope:       scope,
		BaseSHA:     activeBase,
		HeadSHA:     data.Summary.HeadSHA,
		Dirty:       data.Summary.Dirty,
		Summary:     data.Summary,
		DiffFiles:   diffFiles,
		Annotations: annotations,
	})
}

func (s *Server) handleGetTaskReviewDiff(w http.ResponseWriter, r *http.Request) {
	taskID := chi.URLParam(r, "taskId")
	parsedScope, err := parseTaskReviewScopeParam(r.URL.Query().Get("scope"))
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_SCOPE", err.Error())
		return
	}
	// Preserve leading/trailing whitespace in file names verbatim (no TrimSpace).
	fileParam := r.URL.Query().Get("file")
	if fileParam != "" {
		if _, err := gitops.ValidateRelativeFile(fileParam); err != nil {
			writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_FILE_PATH", err.Error())
			return
		}
	}

	data, err := s.store.ComputeTaskCodeReview(r.Context(), taskID, false)
	if errors.Is(err, store.ErrNotFound) {
		writeAPIError(w, http.StatusNotFound, "ERR_TASK_NOT_FOUND", "task not found")
		return
	}
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "ERR_TASK_REVIEW", err.Error())
		return
	}

	scope := resolveEffectiveReviewScope(parsedScope, data.ParentTaskID)
	activeBase := data.Summary.StepBaseSHA
	if scope == "total" {
		activeBase = data.Summary.TotalBaseSHA
	}

	var (
		files    []protocol.DiffFileStat
		diffText string
		headSHA  = data.Summary.HeadSHA
	)
	switch {
	case data.Source == "worktree" && activeBase != "":
		files, diffText, headSHA, _, err = gitops.ComputeWorktreeDiff(r.Context(), data.WorktreePath, activeBase, fileParam)
		if errors.Is(err, gitops.ErrInvalidPath) {
			writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_FILE_PATH", err.Error())
			return
		}
		if err != nil {
			writeAPIError(w, http.StatusInternalServerError, "ERR_DIFF_FAILED", err.Error())
			return
		}
	case data.Source == "mirror" && activeBase != "" && headSHA != "":
		files, diffText, err = gitops.ComputeMirrorDiff(r.Context(), data.MirrorBarePath, activeBase, headSHA, fileParam)
		if errors.Is(err, gitops.ErrInvalidPath) {
			writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_FILE_PATH", err.Error())
			return
		}
		if err != nil {
			writeAPIError(w, http.StatusInternalServerError, "ERR_DIFF_FAILED", err.Error())
			return
		}
	default:
		files = []protocol.DiffFileStat{}
	}
	if files == nil {
		files = []protocol.DiffFileStat{}
	}

	writeJSON(w, http.StatusOK, protocol.TaskCodeDiffResponse{
		TaskID:   taskID,
		Scope:    scope,
		BaseSHA:  activeBase,
		HeadSHA:  headSHA,
		File:     fileParam,
		Files:    files,
		DiffText: diffText,
	})
}

func (s *Server) handleCheckpointTaskReview(w http.ResponseWriter, r *http.Request) {
	taskID := chi.URLParam(r, "taskId")
	resp, ev, err := s.store.MarkTaskReviewCheckpoint(r.Context(), taskID, actorFromContext(r.Context()))
	if errors.Is(err, store.ErrNotFound) {
		writeAPIError(w, http.StatusNotFound, "ERR_TASK_NOT_FOUND", "task not found")
		return
	}
	if errors.Is(err, store.ErrTaskArchived) {
		writeAPIError(w, http.StatusConflict, "ERR_TASK_ARCHIVED", err.Error())
		return
	}
	if errors.Is(err, store.ErrNoCodeChanges) {
		writeAPIError(w, http.StatusConflict, "ERR_NO_CODE_CHANGES", err.Error())
		return
	}
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "ERR_CHECKPOINT_REVIEW", err.Error())
		return
	}
	if ev != nil {
		s.broker.Broadcast(*ev)
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleUncheckpointTaskReview(w http.ResponseWriter, r *http.Request) {
	taskID := chi.URLParam(r, "taskId")
	resp, ev, err := s.store.UndoTaskReviewCheckpoint(r.Context(), taskID, actorFromContext(r.Context()))
	if errors.Is(err, store.ErrNotFound) {
		writeAPIError(w, http.StatusNotFound, "ERR_TASK_NOT_FOUND", "task not found")
		return
	}
	if errors.Is(err, store.ErrTaskArchived) {
		writeAPIError(w, http.StatusConflict, "ERR_TASK_ARCHIVED", err.Error())
		return
	}
	if errors.Is(err, store.ErrCheckpointLocked) {
		writeAPIError(w, http.StatusConflict, "ERR_CHECKPOINT_LOCKED", err.Error())
		return
	}
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "ERR_UNCHECKPOINT_REVIEW", err.Error())
		return
	}
	if ev != nil {
		s.broker.Broadcast(*ev)
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleCreateTaskReviewAnnotation(w http.ResponseWriter, r *http.Request) {
	taskID := chi.URLParam(r, "taskId")
	var req protocol.CreateAnnotationRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_JSON", "invalid request body")
		return
	}
	req.Body = strings.TrimSpace(req.Body)
	if req.Body == "" {
		writeAPIError(w, http.StatusBadRequest, "ERR_EMPTY_BODY", "annotation body is required")
		return
	}
	if claimedTask := strings.TrimSpace(req.TaskID); claimedTask != "" && claimedTask != taskID {
		writeAPIError(w, http.StatusBadRequest, "ERR_OWNERSHIP_MISMATCH", fmt.Sprintf("task %s does not match route task %s", claimedTask, taskID))
		return
	}

	deliveryID, projectID, err := s.store.EnsureTaskAnnotationDeliveryID(r.Context(), taskID, strings.TrimSpace(req.ProjectID))
	if errors.Is(err, store.ErrNotFound) {
		writeAPIError(w, http.StatusNotFound, "ERR_TASK_NOT_FOUND", "task not found")
		return
	}
	if errors.Is(err, store.ErrOwnershipMismatch) {
		writeAPIError(w, http.StatusBadRequest, "ERR_OWNERSHIP_MISMATCH", err.Error())
		return
	}
	if errors.Is(err, store.ErrNoCodeChanges) {
		writeAPIError(w, http.StatusConflict, "ERR_NO_CODE_CHANGES", err.Error())
		return
	}
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "ERR_CREATE_ANNOTATION", err.Error())
		return
	}

	extKey := ""
	if idemp := strings.TrimSpace(r.Header.Get("Idempotency-Key")); idemp != "" {
		extKey = "idemp:" + idemp
	}

	ann, created, ev, err := s.store.CreateAnnotation(r.Context(), store.CreateAnnotationParams{
		DeliveryID:     deliveryID,
		ClaimedProject: projectID,
		ClaimedTask:    taskID,
		Source:         protocol.AnnotationSourceDiffDrawer,
		ExternalKey:    extKey,
		Anchor:         req.Anchor,
		Body:           req.Body,
		ActorKind:      actorKindFromContext(r.Context()),
		ActorID:        actorFromContext(r.Context()),
	})
	if errors.Is(err, store.ErrNotFound) {
		writeAPIError(w, http.StatusNotFound, "ERR_TASK_NOT_FOUND", "task or delivery anchor not found")
		return
	}
	if errors.Is(err, store.ErrOwnershipMismatch) {
		writeAPIError(w, http.StatusBadRequest, "ERR_OWNERSHIP_MISMATCH", err.Error())
		return
	}
	if errors.Is(err, store.ErrConflict) {
		writeAPIError(w, http.StatusConflict, "ERR_IDEMPOTENCY_CONFLICT", err.Error())
		return
	}
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "ERR_CREATE_ANNOTATION", err.Error())
		return
	}

	if ev != nil {
		s.broker.Broadcast(*ev)
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	writeJSON(w, status, protocol.CreateAnnotationResponse{
		Annotation: ann,
		Created:    created,
	})
}

func (s *Server) handleDeleteAnnotation(w http.ResponseWriter, r *http.Request) {
	annID := chi.URLParam(r, "annotationId")
	res, ev, err := s.store.DeleteOpenAnnotation(r.Context(), annID, actorFromContext(r.Context()))
	if errors.Is(err, store.ErrNotFound) {
		writeAPIError(w, http.StatusNotFound, "ERR_ANNOTATION_NOT_FOUND", err.Error())
		return
	}
	if errors.Is(err, store.ErrConflict) {
		writeAPIError(w, http.StatusConflict, "ERR_ANNOTATION_CONFLICT", err.Error())
		return
	}
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "ERR_ANNOTATION_DELETE", err.Error())
		return
	}
	if ev != nil {
		s.broker.Broadcast(*ev)
	}
	writeJSON(w, http.StatusOK, res)
}
