package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/oklog/ulid/v2"

	"github.com/Hebi8/hebi8-Orbit/internal/gitops"
	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

var safeDeliveryIDRegex = regexp.MustCompile(`^[A-Za-z0-9_-][A-Za-z0-9._-]{0,127}$`)

func isSafeDeliveryID(id string) bool {
	id = strings.TrimSpace(id)
	if !safeDeliveryIDRegex.MatchString(id) {
		return false
	}
	return !strings.Contains(id, "..")
}

type deliveryLockEntry struct {
	mu   sync.Mutex
	refs int
}

// deliveryLocker provides ref-counted per-deliveryID exclusive locks shared across Hub
// (cleanup / manual-import) and RyugiBridge (snapshot export / registration / content read).
// Lock hierarchy: syncOpMu -> bindingGate -> regFlight wait -> deliveryLocks.Lock(id) -> ensureMu -> SQLite tx.
type deliveryLocker struct {
	mu      sync.Mutex
	entries map[string]*deliveryLockEntry
}

func newDeliveryLocker() *deliveryLocker {
	return &deliveryLocker{entries: map[string]*deliveryLockEntry{}}
}

func (l *deliveryLocker) Lock(deliveryID string) func() {
	if l == nil {
		return func() {}
	}
	l.mu.Lock()
	e, ok := l.entries[deliveryID]
	if !ok {
		e = &deliveryLockEntry{}
		l.entries[deliveryID] = e
	}
	e.refs++
	l.mu.Unlock()

	e.mu.Lock()
	var once sync.Once
	return func() {
		once.Do(func() {
			e.mu.Unlock()
			l.mu.Lock()
			e.refs--
			if e.refs == 0 {
				delete(l.entries, deliveryID)
			}
			l.mu.Unlock()
		})
	}
}

func (l *deliveryLocker) TryLock(key string) (func(), bool) {
	if l == nil {
		return func() {}, true
	}
	l.mu.Lock()
	e, ok := l.entries[key]
	if !ok {
		e = &deliveryLockEntry{}
		l.entries[key] = e
	}
	if !e.mu.TryLock() {
		if e.refs == 0 {
			delete(l.entries, key)
		}
		l.mu.Unlock()
		return nil, false
	}
	e.refs++
	l.mu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			e.mu.Unlock()
			l.mu.Lock()
			e.refs--
			if e.refs == 0 {
				delete(l.entries, key)
			}
			l.mu.Unlock()
		})
	}, true
}

func (s *Server) removeFrozenDir(dir string) error {
	s.testHookMu.Lock()
	fn := s.removeFrozenDirFn
	s.testHookMu.Unlock()
	if fn != nil {
		return fn(dir)
	}
	return gitops.RemoveFrozenDir(dir)
}

func (s *Server) cleanupPendingDeliveryDir(ctx context.Context, deliveryID string) error {
	unlock := s.deliveryLocks.Lock(strings.TrimSpace(deliveryID))
	defer unlock()
	return s.cleanupPendingDeliveryDirLocked(ctx, deliveryID)
}

func (s *Server) cleanupPendingDeliveryDirLocked(ctx context.Context, deliveryID string) error {
	deliveryID = strings.TrimSpace(deliveryID)
	dataDir := s.hubConfigSnapshot().DataDir
	dir, ok := safeDeliveryFrozenDir(dataDir, deliveryID)
	if !ok {
		log.Printf("warn: skipping unsafe deliveryId %q during pending cleanup", deliveryID)
		return nil
	}
	shouldClean, err := s.store.ShouldCleanupDeliveryDir(ctx, deliveryID)
	if err != nil {
		return err
	}
	if !shouldClean {
		// Either already cleared or a new delivery row with this ID now exists: never delete its directory.
		return nil
	}
	if rmErr := s.removeFrozenDir(dir); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
		log.Printf("warn: failed to remove frozen snapshot dir %s for delivery %s: %v", dir, deliveryID, rmErr)
		return rmErr
	}
	if clErr := s.store.ClearPendingDeliveryCleanup(ctx, deliveryID); clErr != nil {
		log.Printf("warn: failed to clear pending_delivery_cleanups for %s: %v", deliveryID, clErr)
		return clErr
	}
	return nil
}

func (s *Server) retryPendingDeliveryCleanups(ctx context.Context) {
	ids, err := s.store.ListPendingDeliveryCleanups(ctx)
	if err != nil {
		log.Printf("warn: list pending_delivery_cleanups failed: %v", err)
		return
	}
	for _, id := range ids {
		_ = s.cleanupPendingDeliveryDir(ctx, id)
	}
}

func (s *Server) failUndispatchedAttemptDetached(reqCtx context.Context, attemptID, errorCode, errorDetail string) error {
	failCtx, cancel := context.WithTimeout(context.WithoutCancel(reqCtx), 5*time.Second)
	defer cancel()
	failEvents, err := s.store.FailUndispatchedAttempt(failCtx, attemptID, errorCode, errorDetail)
	if err != nil {
		log.Printf("error: FailUndispatchedAttempt(%s, %s) failed: %v", attemptID, errorCode, err)
		return err
	}
	if len(failEvents) > 0 {
		s.broker.Broadcast(failEvents...)
		s.notifyChildTaskProgressAsync(failEvents)
		seenTasks := map[string]bool{}
		for _, ev := range failEvents {
			if ev.TaskID != "" && !seenTasks[ev.TaskID] {
				seenTasks[ev.TaskID] = true
				s.syncBusTaskPresenceFromStore(failCtx, ev.TaskID)
			}
		}
	}
	return nil
}

func safeDeliveryFrozenDir(dataDir, deliveryID string) (string, bool) {
	deliveryID = strings.TrimSpace(deliveryID)
	if !isSafeDeliveryID(deliveryID) || strings.TrimSpace(dataDir) == "" {
		return "", false
	}
	base := filepath.Join(filepath.Clean(dataDir), "deliveries")
	target := filepath.Join(base, deliveryID)
	if !isSubPath(base, target) {
		return "", false
	}
	if fi, err := os.Lstat(target); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		return "", false
	}
	return target, true
}

func attemptPayloadHasExplicitFullPermission(raw string) bool {
	if strings.TrimSpace(raw) == "" {
		return false
	}
	var tp map[string]any
	if json.Unmarshal([]byte(raw), &tp) != nil {
		return false
	}
	v, ok := tp["explicitFullPermission"].(bool)
	return ok && v
}

// isTaskFullPermission reports whether taskID (preferring activeAttemptID when provided) is
// currently operating in an authorized full-permission / YOLO bypass mode.
func (s *Server) isTaskFullPermission(ctx context.Context, taskID, activeAttemptID string) bool {
	taskID = strings.TrimSpace(taskID)
	activeAttemptID = strings.TrimSpace(activeAttemptID)
	if activeAttemptID != "" {
		if att, err := s.store.GetAttemptRecord(ctx, activeAttemptID); err == nil {
			mode := att.DesiredConfig["mode"]
			return protocol.IsFullBypassMode(mode) && (attemptPayloadHasExplicitFullPermission(att.TriggerPayloadJSON) || protocol.IsAgyYoloMode(att.Adapter, mode))
		}
	}
	if taskID == "" {
		return false
	}
	if defaults, _, dErr := s.store.GetTaskExecutionDefaults(ctx, taskID); dErr == nil {
		if m := strings.TrimSpace(defaults["mode"]); m != "" && !protocol.IsFullBypassMode(m) {
			return false
		}
	}
	if task, err := s.store.GetTask(ctx, taskID); err == nil && strings.TrimSpace(task.ActiveAttemptID) != "" {
		if att, aErr := s.store.GetAttemptRecord(ctx, task.ActiveAttemptID); aErr == nil {
			mode := att.DesiredConfig["mode"]
			return protocol.IsFullBypassMode(mode) && (attemptPayloadHasExplicitFullPermission(att.TriggerPayloadJSON) || protocol.IsAgyYoloMode(att.Adapter, mode))
		}
	}
	if adp, cfg, explicitFull, found, err := s.store.GetTaskLatestAttemptPermission(ctx, taskID); err == nil && found {
		mode := cfg["mode"]
		return protocol.IsFullBypassMode(mode) && (explicitFull || protocol.IsAgyYoloMode(adp, mode))
	}
	if task, err := s.store.GetTask(ctx, taskID); err == nil {
		if defaults, _, dErr := s.store.GetTaskExecutionDefaults(ctx, taskID); dErr == nil {
			return protocol.IsAgyYoloMode(task.PreferredAdapter, defaults["mode"])
		}
	}
	return false
}

func enforceChildNoDeployGuard(parentTaskID string, route resolvedRoute) error {
	if strings.TrimSpace(parentTaskID) == "" {
		return nil
	}
	if route.Adapter == protocol.AdapterSSHDeploy ||
		route.MachineCfg.Transport == protocol.TransportSSHOutbound ||
		(route.HasAnchor && route.Anchor.DeployStrategy != nil) {
		return errors.New("child sessions cannot target ssh_deploy")
	}
	return nil
}

func (s *Server) dispatchAttemptFastReturn(ctx context.Context, att store.AttemptRecord, meta attemptDispatchMeta) bool {
	dispatched, _ := s.dispatchAttemptFastReturnStatus(ctx, att, meta)
	return dispatched
}

func (s *Server) dispatchAttemptFastReturnStatus(ctx context.Context, att store.AttemptRecord, meta attemptDispatchMeta) (dispatched bool, pending bool) {
	attCopy := att
	dispCh := make(chan bool, 1)
	go func() {
		dispCtx, dispCancel := context.WithTimeout(context.WithoutCancel(ctx), 20*time.Second)
		defer dispCancel()
		dispCh <- s.dispatchAttemptRecordWithMeta(dispCtx, attCopy, meta)
	}()
	timer := time.NewTimer(runnerFastEnqueueBudget)
	defer timer.Stop()
	select {
	case ok := <-dispCh:
		return ok, false
	case <-timer.C:
		return false, true
	}
}

func (s *Server) createTaskInternal(
	ctx context.Context,
	projectID string,
	req protocol.CreateTaskRequest,
	actorKind protocol.ActorKind,
	actorID string,
	idempHeader string,
) (protocol.CreateTaskResponse, int, string, error) {
	resp, _, status, code, err := s.createTaskInternalWithGuardsFastReturn(ctx, projectID, req, actorKind, actorID, idempHeader, nil, nil, true)
	return resp, status, code, err
}

func (s *Server) createTaskInternalWithPA(
	ctx context.Context,
	projectID string,
	req protocol.CreateTaskRequest,
	actorKind protocol.ActorKind,
	actorID string,
	idempHeader string,
	paIdemp *store.PAActionIdempotencySpec,
) (protocol.CreateTaskResponse, *protocol.PAActionResult, int, string, error) {
	return s.createTaskInternalWithGuardsFastReturn(ctx, projectID, req, actorKind, actorID, idempHeader, paIdemp, nil, false)
}

func (s *Server) createTaskInternalWithGuards(
	ctx context.Context,
	projectID string,
	req protocol.CreateTaskRequest,
	actorKind protocol.ActorKind,
	actorID string,
	idempHeader string,
	paIdemp *store.PAActionIdempotencySpec,
	runnerGuard *store.RunnerParentControlGuard,
) (protocol.CreateTaskResponse, *protocol.PAActionResult, int, string, error) {
	return s.createTaskInternalWithGuardsFastReturn(ctx, projectID, req, actorKind, actorID, idempHeader, paIdemp, runnerGuard, false)
}

func (s *Server) createTaskInternalWithGuardsFastReturn(
	ctx context.Context,
	projectID string,
	req protocol.CreateTaskRequest,
	actorKind protocol.ActorKind,
	actorID string,
	idempHeader string,
	paIdemp *store.PAActionIdempotencySpec,
	runnerGuard *store.RunnerParentControlGuard,
	fastReturn bool,
) (protocol.CreateTaskResponse, *protocol.PAActionResult, int, string, error) {
	return s.createTaskInternalWithReviewGateFastReturn(ctx, projectID, req, actorKind, actorID, idempHeader, paIdemp, runnerGuard, nil, nil, nil, fastReturn)
}

func (s *Server) createTaskInternalFull(
	ctx context.Context,
	projectID string,
	req protocol.CreateTaskRequest,
	actorKind protocol.ActorKind,
	actorID string,
	idempHeader string,
	paIdemp *store.PAActionIdempotencySpec,
	runnerGuard *store.RunnerParentControlGuard,
	busWakeReceipt *store.BusWakeReceipt,
) (protocol.CreateTaskResponse, *protocol.PAActionResult, int, string, error) {
	return s.createTaskInternalWithReviewGateFastReturn(ctx, projectID, req, actorKind, actorID, idempHeader, paIdemp, runnerGuard, busWakeReceipt, nil, nil, false)
}

func (s *Server) createTaskInternalWithReviewGate(
	ctx context.Context,
	projectID string,
	req protocol.CreateTaskRequest,
	actorKind protocol.ActorKind,
	actorID string,
	idempHeader string,
	paIdemp *store.PAActionIdempotencySpec,
	runnerGuard *store.RunnerParentControlGuard,
	busWakeReceipt *store.BusWakeReceipt,
	reviewGateBind *store.ReviewGateBindSpec,
) (protocol.CreateTaskResponse, *protocol.PAActionResult, int, string, error) {
	return s.createTaskInternalWithReviewGateFastReturn(ctx, projectID, req, actorKind, actorID, idempHeader, paIdemp, runnerGuard, busWakeReceipt, reviewGateBind, nil, false)
}

func (s *Server) createTaskInternalWithReviewGateArbiter(
	ctx context.Context,
	projectID string,
	req protocol.CreateTaskRequest,
	actorKind protocol.ActorKind,
	actorID string,
	idempHeader string,
	arbiterBind *store.ReviewGateArbiterBindSpec,
) (protocol.CreateTaskResponse, *protocol.PAActionResult, int, string, error) {
	return s.createTaskInternalWithReviewGateFastReturn(ctx, projectID, req, actorKind, actorID, idempHeader, nil, nil, nil, nil, arbiterBind, false)
}

func (s *Server) createTaskInternalWithReviewGateFastReturn(
	ctx context.Context,
	projectID string,
	req protocol.CreateTaskRequest,
	actorKind protocol.ActorKind,
	actorID string,
	idempHeader string,
	paIdemp *store.PAActionIdempotencySpec,
	runnerGuard *store.RunnerParentControlGuard,
	busWakeReceipt *store.BusWakeReceipt,
	reviewGateBind *store.ReviewGateBindSpec,
	arbiterBind *store.ReviewGateArbiterBindSpec,
	fastReturn bool,
) (protocol.CreateTaskResponse, *protocol.PAActionResult, int, string, error) {
	var resp protocol.CreateTaskResponse
	req.Goal = strings.TrimSpace(req.Goal)
	validAttachments, attStatus, attCode, attErr := s.validatePromptAttachments(ctx, req.Attachments)
	if attErr != nil {
		return resp, nil, attStatus, attCode, attErr
	}
	if req.Goal == "" && len(validAttachments) == 0 {
		return resp, nil, http.StatusBadRequest, "ERR_EMPTY_GOAL", errors.New("goal or attachments is required")
	}
	if req.Adapter != "" && !req.Adapter.IsValid() {
		return resp, nil, http.StatusBadRequest, "ERR_INVALID_ADAPTER", fmt.Errorf("invalid adapter %q", req.Adapter)
	}
	if strings.TrimSpace(req.ParentTaskID) != "" && req.Adapter == protocol.AdapterSSHDeploy {
		return resp, nil, http.StatusForbidden, "ERR_DEPLOY_FORBIDDEN", errors.New("child sessions cannot use ssh_deploy adapter")
	}

	proj, err := s.store.GetProject(ctx, projectID)
	if errors.Is(err, store.ErrNotFound) {
		return resp, nil, http.StatusNotFound, "ERR_PROJECT_NOT_FOUND", fmt.Errorf("project %s not found", projectID)
	}
	if err != nil {
		return resp, nil, http.StatusInternalServerError, "ERR_PROJECT_LOOKUP", err
	}

	route, err := s.resolveExecutionRouteWithLocation(proj, req.RequiredCapability, req.Adapter, req.MachineID, req.PartID, req.LocationID)
	if err != nil {
		return resp, nil, http.StatusBadRequest, "ERR_ROUTE_FAILED", err
	}
	if err := enforceChildNoDeployGuard(req.ParentTaskID, route); err != nil {
		return resp, nil, http.StatusForbidden, "ERR_DEPLOY_FORBIDDEN", err
	}
	if err := enforcePostRouteGuard(actorKind, route); err != nil {
		return resp, nil, http.StatusForbidden, "ERR_DEPLOY_FORBIDDEN", err
	}
	if st, code, err := s.validateAdapterSupport(route); err != nil {
		return resp, nil, st, code, err
	}
	// Resolve requested worktree toggle in-memory first; only top-level tasks persist it
	// as the project-wide default inside store.CreateTask AFTER idempotency checks.
	var desiredProjectIso protocol.LocationIsolation
	if req.UseWorktree != nil && !protocol.IsVirtualProjectID(projectID) && !route.IsPlainFolder {
		reqIso := protocol.IsolationInPlace
		if *req.UseWorktree {
			reqIso = protocol.IsolationWorktree
		}
		route.Isolation = reqIso
		if strings.TrimSpace(req.ParentTaskID) == "" {
			desiredProjectIso = reqIso
		}
	}

	// If dispatching a dynamic UI remote Git project (in worktree mode) to an already-connected legacy Runner lacking bundle.v1, surface upgrade guidance early.
	if !route.IsPlainFolder && route.Isolation != protocol.IsolationInPlace && proj.Source == protocol.ProjectSourceUI &&
		route.MachineCfg.Transport != "" && route.MachineCfg.Transport != protocol.TransportLocalWS &&
		s.runners.IsConnected(route.MachineID) && !s.runners.HasCapability(route.MachineID, protocol.RunnerCapBundleV1) {
		return resp, nil, http.StatusUpgradeRequired, "ERR_RUNNER_UPGRADE_REQUIRED", fmt.Errorf(
			"machine %s is running an older h8o-runner without bundle.v1 delivery support; please upgrade h8o-runner on %s",
			route.MachineID, route.MachineID,
		)
	}

	// Merge project defaults -> machine agent defaultModel -> explicit request overrides.
	// Never apply a project's DefaultModelConfig.Model across a different adapter (e.g. agy model on claude/codex).
	desiredCfg := map[string]string{}
	s.mu.RLock()
	if pCfg, ok := s.projects.Projects[projectID]; ok {
		sameAdapter := pCfg.DefaultAdapter == "" || pCfg.DefaultAdapter == route.Adapter
		if sameAdapter && pCfg.DefaultModelConfig.Model != "" {
			desiredCfg["model"] = pCfg.DefaultModelConfig.Model
		}
		if sameAdapter && pCfg.DefaultModelConfig.ThoughtLevel != "" {
			desiredCfg["thought_level"] = pCfg.DefaultModelConfig.ThoughtLevel
		}
		if pCfg.DefaultModelConfig.Mode != "" {
			desiredCfg["mode"] = pCfg.DefaultModelConfig.Mode
		}
	}
	s.mu.RUnlock()
	if projectID == protocol.PAProjectID && desiredCfg["mode"] == "" {
		desiredCfg["mode"] = "auto"
	}
	if agentSettings, _, err := s.store.GetMachineAgentSettings(ctx, route.MachineID); err == nil {
		if ac, ok := agentSettings[string(route.Adapter)]; ok && strings.TrimSpace(ac.DefaultModel) != "" {
			desiredCfg["model"] = strings.TrimSpace(ac.DefaultModel)
		}
	}
	for k, v := range req.Config {
		if strings.TrimSpace(v) != "" {
			desiredCfg[k] = v
		}
	}
	reqMode := strings.TrimSpace(req.Config["mode"])
	parentFullEffective := false
	if strings.TrimSpace(req.ParentTaskID) != "" {
		if reviewGateBind != nil && reviewGateBind.ParentFullPermission != nil {
			parentFullEffective = *reviewGateBind.ParentFullPermission
		} else if arbiterBind != nil && arbiterBind.ParentFullPermission != nil {
			parentFullEffective = *arbiterBind.ParentFullPermission
		} else {
			runnerParentFullAllowed := runnerGuard == nil || runnerGuard.ParentFullPermission == nil || *runnerGuard.ParentFullPermission
			parentFullEffective = runnerParentFullAllowed && s.isTaskFullPermission(ctx, req.ParentTaskID, req.DelegatedByAttemptID)
		}
	}
	if parentFullEffective {
		if reqMode == "" || protocol.IsFullBypassMode(reqMode) {
			modeToNorm := reqMode
			if modeToNorm == "" || route.Adapter == protocol.AdapterAgy {
				modeToNorm = "full"
			}
			desiredCfg["mode"] = protocol.NormalizeFullBypassModeForAdapter(route.Adapter, modeToNorm)
			req.ExplicitFullPermission = true
		} else {
			desiredCfg["mode"] = reqMode
		}
	} else {
		if runnerGuard != nil && (protocol.IsFullBypassMode(reqMode) || protocol.IsFullBypassMode(desiredCfg["mode"]) || req.ExplicitFullPermission) {
			return resp, nil, http.StatusForbidden, "ERR_PERMISSION_ESCALATION_FORBIDDEN", errors.New("agent delegation cannot grant full/yolo permission exceeding parent session")
		}
		if reqMode != "" {
			desiredCfg["mode"] = protocol.NormalizeFullBypassModeForAdapter(route.Adapter, reqMode)
		}
	}
	if protocol.IsAgyYoloMode(route.Adapter, desiredCfg["mode"]) {
		desiredCfg["mode"] = "yolo"
		if !req.ExplicitFullPermission {
			return resp, nil, http.StatusBadRequest, "ERR_YOLO_REQUIRES_CONFIRMATION", errors.New("agy YOLO requires explicitFullPermission")
		}
	}

	triggerKind := protocol.TriggerInitial
	baseSHA := ""
	if req.ImportDirtyWorkspace && !protocol.IsVirtualProjectID(projectID) && strings.TrimSpace(route.Anchor.RepoPath) != "" {
		if route.MachineCfg.Transport != "" && route.MachineCfg.Transport != protocol.TransportLocalWS {
			return resp, nil, http.StatusBadRequest, "ERR_REMOTE_DIRTY_IMPORT_UNSUPPORTED", errors.New("远程机器项目暂不支持直接带入未提交改动，请先在该机器提交后再发起任务")
		}
		repoPath := protocol.ExpandPath(route.Anchor.RepoPath)
		snapID := "dlv_" + ulid.Make().String()
		pkg, err := gitops.PackageCheckpoint(ctx, gitops.PackageOptions{
			RepoDir:    repoPath,
			DeliveryID: snapID,
		})
		if err != nil {
			return resp, nil, http.StatusBadRequest, "ERR_DIRTY_IMPORT_FAILED", fmt.Errorf("import dirty workspace: %w", err)
		}
		if err := gitops.PushDeliveryRef(ctx, pkg.RepoRoot, proj.MirrorBarePath, snapID, pkg.HeadSHA); err != nil {
			return resp, nil, http.StatusInternalServerError, "ERR_DIRTY_IMPORT_PUSH", fmt.Errorf("push workspace snapshot: %w", err)
		}
		baseSHA = pkg.HeadSHA
		triggerKind = protocol.TriggerWorkspaceImport
	}

	idempKey := strings.TrimSpace(req.IdempotencyKey)
	if idempKey == "" {
		idempKey = strings.TrimSpace(idempHeader)
	}
	createdBy := protocol.TaskCreatedByHuman
	if actorKind == protocol.ActorPA {
		createdBy = protocol.TaskCreatedByPA
	}

	refMetas := s.resolveReferencedTaskMetas(ctx, req.ReferencedTaskIDs, "")
	triggerPayload := map[string]any{
		"prompt": req.Goal,
	}
	if req.ExplicitFullPermission {
		triggerPayload["explicitFullPermission"] = true
	}
	if len(refMetas) > 0 {
		triggerPayload["refTasks"] = refMetas
	}
	if len(validAttachments) > 0 {
		triggerPayload["attachments"] = validAttachments
	}
	if req.SwarmIdleTimeoutMs > 0 {
		triggerPayload["swarmIdleTimeoutMs"] = req.SwarmIdleTimeoutMs
	}

	createAttempt := route.Adapter != protocol.AdapterSSHDeploy && route.Adapter != protocol.AdapterManual

	var anchorPtr *protocol.ProjectAnchorConfig
	if route.HasAnchor {
		a := route.Anchor
		anchorPtr = &a
	}

	pipelineRoutePayload := ""
	if strings.TrimSpace(req.AfterTaskID) != "" {
		if rawPipe, mErr := json.Marshal(pipelineRouteSnapshot{
			InputDeliveryID:        strings.TrimSpace(req.InputDeliveryID),
			MachineID:              route.MachineID,
			PartID:                 route.PartID,
			LocationID:             route.LocationID,
			Isolation:              route.Isolation,
			RequiredCapability:     route.Capability,
			Adapter:                route.Adapter,
			Mode:                   desiredCfg["mode"],
			ExplicitFullPermission: req.ExplicitFullPermission,
			SwarmIdleTimeoutMs:     req.SwarmIdleTimeoutMs,
			Attachments:            validAttachments,
		}); mErr == nil {
			pipelineRoutePayload = string(rawPipe)
		}
	}

	initProv := store.InferInputProvenance(
		actorKind, actorID, triggerKind, triggerPayload,
		runnerGuard != nil, false, reviewGateBind != nil || arbiterBind != nil, busWakeReceipt != nil,
	)
	var reviewGateParentFull *bool
	if req.ReviewGate != nil {
		v := parentFullEffective
		reviewGateParentFull = &v
	}
	res, err := s.store.CreateTask(ctx, store.CreateTaskParams{
		ProjectID:                      projectID,
		ParentTaskID:                   strings.TrimSpace(req.ParentTaskID),
		DelegatedByTaskID:              strings.TrimSpace(req.DelegatedByTaskID),
		NotifyUpstream:                 req.NotifyUpstream,
		SettlePolicy:                   strings.TrimSpace(req.SettlePolicy),
		BarrierGroup:                   strings.TrimSpace(req.BarrierGroup),
		AfterTaskID:                    strings.TrimSpace(req.AfterTaskID),
		ReviewGate:                     req.ReviewGate,
		ReviewGateParentFullPermission: reviewGateParentFull,
		PipelineRoutePayload:           pipelineRoutePayload,
		DelegatedByAttemptID: strings.TrimSpace(req.DelegatedByAttemptID),
		DelegatedRole:        strings.TrimSpace(req.DelegatedRole),
		NotifyParentOnFinish: req.NotifyParent,
		Title:                req.Title,
		Goal:                 req.Goal,
		Tags:                 req.Tags,
		RequiredCapability:   route.Capability,
		RequiredResources:    req.RequiredResources,
		Adapter:              route.Adapter,
		DesiredConfig:        desiredCfg,
		CreatedBy:            createdBy,
		IdempotencyKey:       idempKey,
		Sources:              req.Sources,
		MachineID:            route.MachineID,
		PartID:               route.PartID,
		LocationID:           route.LocationID,
		Isolation:            route.Isolation,
		RouteExplicit:        true,
		ProjectGitIsolation:  desiredProjectIso,
		Anchor:               anchorPtr,
		AnchorCapability:     route.Capability,
		BaseSHA:              baseSHA,
		InputDeliveryID:      strings.TrimSpace(req.InputDeliveryID),
		Prompt:               req.Goal,
		TriggerKind:          triggerKind,
		TriggerPayload:       triggerPayload,
		CreateAttempt:        createAttempt,
		LeaseTTLMs:           s.leaseTTL.Milliseconds(),
		ActorID:              actorID,
		ActorKind:            actorKind,
		InputProvenance:      initProv,
		PAIdempotency:        paIdemp,
		RunnerParentGuard:    runnerGuard,
		BusWakeReceipt:        busWakeReceipt,
		ReviewGateBind:        reviewGateBind,
		ReviewGateArbiterBind: arbiterBind,
	})
	if errors.Is(err, store.ErrForbidden) {
		return resp, nil, http.StatusForbidden, "ERR_FORBIDDEN", err
	}
	if errors.Is(err, store.ErrNotFound) {
		return resp, nil, http.StatusNotFound, "ERR_NOT_FOUND", err
	}
	if errors.Is(err, store.ErrTaskArchived) {
		return resp, nil, http.StatusConflict, "ERR_TASK_ARCHIVED", err
	}
	if errors.Is(err, store.ErrPANoSubsessions) {
		return resp, nil, http.StatusConflict, "ERR_PA_NO_SUBSESSIONS", err
	}
	if errors.Is(err, store.ErrMaxSubsessionDepth) {
		return resp, nil, http.StatusConflict, "ERR_MAX_SUBSESSION_DEPTH", err
	}
	if errors.Is(err, store.ErrConflict) {
		return resp, nil, http.StatusConflict, "ERR_CONFLICT", err
	}
	if errors.Is(err, store.ErrInvalidInput) {
		return resp, nil, http.StatusBadRequest, "ERR_INVALID_INPUT", err
	}
	if err != nil {
		return resp, nil, http.StatusInternalServerError, "ERR_CREATE_TASK", err
	}
	if res.ReplayedReceipt != nil {
		return resp, res.ReplayedReceipt, http.StatusOK, "", nil
	}
	if res.ReviewGateAlreadyHandled {
		return resp, nil, http.StatusOK, "", nil
	}

	if len(res.Events) > 0 {
		s.broker.Broadcast(res.Events...)
		s.notifyChildTaskProgressAsync(res.Events)
	}
	if res.Created {
		s.syncBusTaskPresenceFromStore(ctx, res.Task.TaskID)
	}

	dispatched := false
	if res.Created && res.Attempt != nil {
		promptForAttempt := req.Goal
		if strings.TrimSpace(res.AttemptPrompt) != "" {
			promptForAttempt = res.AttemptPrompt
		}
		dec, decErr := s.decorateAttemptPromptWithMeta(ctx, *res.Attempt, promptForAttempt, refMetas)
		if decErr != nil {
			log.Printf("hub: failed to build prompt opening for attempt %s: %v", res.Attempt.AttemptID, decErr)
			if failErr := s.failUndispatchedAttemptDetached(ctx, res.Attempt.AttemptID, "ERR_HEBI8_OPENING", decErr.Error()); failErr != nil {
				return resp, nil, http.StatusInternalServerError, "ERR_HEBI8_OPENING", fmt.Errorf("%w (cleanup failed: %v)", decErr, failErr)
			}
			return resp, nil, http.StatusInternalServerError, "ERR_HEBI8_OPENING", decErr
		}
		meta := attemptDispatchMeta{
			promptOverride:      dec.prompt,
			rawPrompt:           promptForAttempt,
			promptPreDecorated:  true,
			hasHebi8Opening:     dec.hasHebi8Opening,
			presenceSeenAt:      dec.presenceSeenAt,
			hebi8InboxShownSeqs: dec.hebi8InboxShownSeqs,
			swarmIdleTimeoutMs:  req.SwarmIdleTimeoutMs,
		}
		if fastReturn {
			dispatched = s.dispatchAttemptFastReturn(ctx, *res.Attempt, meta)
		} else {
			dispatched = s.dispatchAttemptRecordWithMeta(ctx, *res.Attempt, meta)
		}
	}

	var attView *protocol.AttemptView
	if res.Attempt != nil {
		v := s.refreshAttemptViewIfDispatched(ctx, res.Attempt.AttemptView, dispatched)
		attView = &v
	}

	resp = protocol.CreateTaskResponse{
		Task:       res.Task,
		Attempt:    attView,
		Sources:    res.Sources,
		Created:    res.Created,
		Dispatched: dispatched,
	}
	status := http.StatusOK
	if res.Created {
		status = http.StatusCreated
	}
	return resp, nil, status, "", nil
}

func (s *Server) handleCreateTask(w http.ResponseWriter, r *http.Request) {
	projectID := chi.URLParam(r, "projectId")
	var req protocol.CreateTaskRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 2<<20)).Decode(&req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_JSON", "invalid request body")
		return
	}
	resp, status, code, err := s.createTaskInternal(
		r.Context(),
		projectID,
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

func (s *Server) handleBindScratchTask(w http.ResponseWriter, r *http.Request) {
	taskID := chi.URLParam(r, "taskId")
	var req protocol.BindScratchTaskRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_JSON", "invalid request body")
		return
	}
	task, ev, err := s.store.BindScratchTaskToProject(r.Context(), taskID, strings.TrimSpace(req.ProjectID), actorFromContext(r.Context()))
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
		writeAPIError(w, http.StatusInternalServerError, "ERR_BIND_PROJECT", err.Error())
		return
	}
	if ev != nil {
		s.broker.Broadcast(*ev)
	}
	writeJSON(w, http.StatusOK, protocol.BindScratchTaskResponse{
		Task:          task,
		FromProjectID: protocol.ScratchProjectID,
		ToProjectID:   task.ProjectID,
	})
}

func (s *Server) handleGetAttemptRaw(w http.ResponseWriter, r *http.Request) {
	attemptID := chi.URLParam(r, "attemptId")
	var afterSeq int64
	if raw := r.URL.Query().Get("afterSeq"); raw != "" {
		v, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || v < 0 {
			writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_AFTER_SEQ", "afterSeq must be non-negative")
			return
		}
		afterSeq = v
	}
	limit := 500
	if raw := r.URL.Query().Get("limit"); raw != "" {
		if v, err := strconv.Atoi(raw); err == nil && v > 0 {
			limit = v
		}
	}
	events, err := s.store.ListAttemptRawEvents(r.Context(), attemptID, afterSeq, limit)
	if errors.Is(err, store.ErrNotFound) {
		writeAPIError(w, http.StatusNotFound, "ERR_ATTEMPT_NOT_FOUND", err.Error())
		return
	}
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "ERR_ATTEMPT_RAW", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, protocol.AttemptRawEventsResponse{
		AttemptID: attemptID,
		Events:    events,
	})
}

func (s *Server) followupTaskInternal(
	ctx context.Context,
	taskID string,
	req protocol.FollowupTaskRequest,
	actorKind protocol.ActorKind,
	actorID string,
) (protocol.FollowupTaskResponse, int, string, error) {
	return s.followupTaskWithExtra(ctx, taskID, req, actorKind, actorID, nil)
}

func (s *Server) followupTaskWithExtra(
	ctx context.Context,
	taskID string,
	req protocol.FollowupTaskRequest,
	actorKind protocol.ActorKind,
	actorID string,
	payloadExtra map[string]any,
) (protocol.FollowupTaskResponse, int, string, error) {
	resp, _, status, code, err := s.followupTaskInternalWithTrigger(ctx, taskID, req, protocol.TriggerFollowup, actorKind, actorID, payloadExtra, nil, nil, nil, nil)
	return resp, status, code, err
}

func (s *Server) followupTaskWithRunnerGuard(
	ctx context.Context,
	taskID string,
	req protocol.FollowupTaskRequest,
	actorKind protocol.ActorKind,
	actorID string,
	payloadExtra map[string]any,
	idemp *store.PAActionIdempotencySpec,
	runnerGuard *store.RunnerParentControlGuard,
	delegationSent *store.RecordDelegationSentParams,
) (protocol.FollowupTaskResponse, *protocol.PAActionResult, int, string, error) {
	return s.followupTaskInternalWithTrigger(ctx, taskID, req, protocol.TriggerFollowup, actorKind, actorID, payloadExtra, idemp, nil, runnerGuard, delegationSent)
}

func (s *Server) followupTaskWithTrigger(
	ctx context.Context,
	taskID string,
	req protocol.FollowupTaskRequest,
	triggerKind protocol.TriggerKind,
	actorKind protocol.ActorKind,
	actorID string,
	payloadExtra map[string]any,
	childNotif *store.ChildNotificationDelivery,
) (protocol.FollowupTaskResponse, int, string, error) {
	resp, _, status, code, err := s.followupTaskInternalWithTrigger(ctx, taskID, req, triggerKind, actorKind, actorID, payloadExtra, nil, childNotif, nil, nil)
	return resp, status, code, err
}

func (s *Server) followupTaskInternalWithPA(
	ctx context.Context,
	taskID string,
	req protocol.FollowupTaskRequest,
	actorKind protocol.ActorKind,
	actorID string,
	payloadExtra map[string]any,
	paIdemp *store.PAActionIdempotencySpec,
) (protocol.FollowupTaskResponse, *protocol.PAActionResult, int, string, error) {
	return s.followupTaskInternalWithTrigger(ctx, taskID, req, protocol.TriggerFollowup, actorKind, actorID, payloadExtra, paIdemp, nil, nil, nil)
}

func (s *Server) followupTaskInternalWithTrigger(
	ctx context.Context,
	taskID string,
	req protocol.FollowupTaskRequest,
	triggerKind protocol.TriggerKind,
	actorKind protocol.ActorKind,
	actorID string,
	payloadExtra map[string]any,
	paIdemp *store.PAActionIdempotencySpec,
	childNotif *store.ChildNotificationDelivery,
	runnerGuard *store.RunnerParentControlGuard,
	delegationSent *store.RecordDelegationSentParams,
) (protocol.FollowupTaskResponse, *protocol.PAActionResult, int, string, error) {
	return s.followupTaskInternalWithReviewGate(ctx, taskID, req, triggerKind, actorKind, actorID, payloadExtra, paIdemp, childNotif, runnerGuard, delegationSent, nil)
}

func (s *Server) followupTaskInternalWithReviewGate(
	ctx context.Context,
	taskID string,
	req protocol.FollowupTaskRequest,
	triggerKind protocol.TriggerKind,
	actorKind protocol.ActorKind,
	actorID string,
	payloadExtra map[string]any,
	paIdemp *store.PAActionIdempotencySpec,
	childNotif *store.ChildNotificationDelivery,
	runnerGuard *store.RunnerParentControlGuard,
	delegationSent *store.RecordDelegationSentParams,
	reviewGateClear *store.ReviewGateStepClearSpec,
) (protocol.FollowupTaskResponse, *protocol.PAActionResult, int, string, error) {
	return s.followupTaskInternalWithFastReturn(ctx, taskID, req, triggerKind, actorKind, actorID, payloadExtra, paIdemp, childNotif, runnerGuard, delegationSent, reviewGateClear, false)
}

func (s *Server) followupTaskInternalWithFastReturn(
	ctx context.Context,
	taskID string,
	req protocol.FollowupTaskRequest,
	triggerKind protocol.TriggerKind,
	actorKind protocol.ActorKind,
	actorID string,
	payloadExtra map[string]any,
	paIdemp *store.PAActionIdempotencySpec,
	childNotif *store.ChildNotificationDelivery,
	runnerGuard *store.RunnerParentControlGuard,
	delegationSent *store.RecordDelegationSentParams,
	reviewGateClear *store.ReviewGateStepClearSpec,
	fastReturn bool,
) (protocol.FollowupTaskResponse, *protocol.PAActionResult, int, string, error) {
	var resp protocol.FollowupTaskResponse
	req.Message = strings.TrimSpace(req.Message)
	validAttachments, attStatus, attCode, attErr := s.validatePromptAttachments(ctx, req.Attachments)
	if attErr != nil {
		return resp, nil, attStatus, attCode, attErr
	}
	if req.Message == "" && len(validAttachments) == 0 {
		return resp, nil, http.StatusBadRequest, "ERR_EMPTY_MESSAGE", errors.New("message or attachments is required")
	}
	mode := req.Mode
	if mode == "" {
		mode = protocol.FollowupModeQueue
	}
	if !mode.IsValid() {
		return resp, nil, http.StatusBadRequest, "ERR_INVALID_MODE", fmt.Errorf("invalid followup mode %q", mode)
	}
	if req.Adapter != "" && !req.Adapter.IsValid() {
		return resp, nil, http.StatusBadRequest, "ERR_INVALID_ADAPTER", fmt.Errorf("invalid adapter %q", req.Adapter)
	}

	task, err := s.store.GetTask(ctx, taskID)
	if errors.Is(err, store.ErrNotFound) {
		return resp, nil, http.StatusNotFound, "ERR_TASK_NOT_FOUND", err
	}
	if err != nil {
		return resp, nil, http.StatusInternalServerError, "ERR_TASK_LOOKUP", err
	}
	if task.ArchivedAt != nil {
		return resp, nil, http.StatusConflict, "ERR_TASK_ARCHIVED", errors.New("该会话已归档，请先恢复后再继续执行")
	}

	proj, err := s.store.GetProject(ctx, task.ProjectID)
	if err != nil {
		return resp, nil, http.StatusInternalServerError, "ERR_PROJECT_LOOKUP", err
	}

	refMetas := s.resolveReferencedTaskMetas(ctx, req.ReferencedTaskIDs, taskID)
	effPayloadExtra := payloadExtra
	if len(refMetas) > 0 || len(validAttachments) > 0 {
		cloned := map[string]any{}
		for k, v := range payloadExtra {
			cloned[k] = v
		}
		if len(refMetas) > 0 {
			cloned["refTasks"] = refMetas
		}
		if len(validAttachments) > 0 {
			cloned["attachments"] = validAttachments
		}
		effPayloadExtra = cloned
	}

	// Preserve existing task machine/location/isolation pinning across follow-ups when caller didn't switch capability or machine.
	explicitMachine := strings.TrimSpace(req.MachineID)
	prevMachineID := ""
	prevPartID := ""
	prevLocID := ""
	var prevIsolation protocol.LocationIsolation
	if strings.TrimSpace(req.RequiredCapability) == "" {
		if tl, tlErr := s.store.GetTaskTimeline(ctx, taskID, 0, false); tlErr == nil && len(tl.Attempts) > 0 {
			last := tl.Attempts[len(tl.Attempts)-1]
			prevMachineID = last.MachineID
			prevPartID = last.PartID
			prevLocID = last.LocationID
			prevIsolation = last.Isolation
		}
	}
	targetMachineID := prevMachineID
	if explicitMachine != "" {
		if explicitMachine != prevMachineID {
			prevPartID = ""
			prevLocID = ""
			prevIsolation = ""
		}
		targetMachineID = explicitMachine
	}

	reqCap := strings.TrimSpace(req.RequiredCapability)
	if reqCap == "" {
		reqCap = task.RequiredCapability
	}
	reqAdapter := req.Adapter
	if reqAdapter == "" {
		reqAdapter = task.PreferredAdapter
	}
	route, err := s.resolveExecutionRouteWithLocation(proj, reqCap, reqAdapter, targetMachineID, prevPartID, prevLocID)
	if err != nil {
		if explicitMachine != "" {
			return resp, nil, http.StatusBadRequest, "ERR_ROUTE_FAILED", err
		}
		route, err = s.resolveExecutionRoute(proj, reqCap, reqAdapter)
		if err != nil {
			return resp, nil, http.StatusBadRequest, "ERR_ROUTE_FAILED", err
		}
	}
	if explicitMachine != "" && route.Adapter != protocol.AdapterManual && route.Adapter != protocol.AdapterSSHDeploy {
		if !s.runners.IsConnected(route.MachineID) {
			return resp, nil, http.StatusBadRequest, "ERR_MACHINE_OFFLINE", fmt.Errorf("machine %s is offline", route.MachineID)
		}
	}
	if err := enforcePostRouteGuard(actorKind, route); err != nil {
		return resp, nil, http.StatusForbidden, "ERR_DEPLOY_FORBIDDEN", err
	}
	if st, code, err := s.validateAdapterSupport(route); err != nil {
		return resp, nil, st, code, err
	}
	effectiveIsolation := route.Isolation
	if len(req.Config) > 0 && strings.TrimSpace(req.Config["mode"]) != "" {
		req.Config = maps.Clone(req.Config)
		req.Config["mode"] = protocol.NormalizeFullBypassModeForAdapter(route.Adapter, req.Config["mode"])
	}
	if protocol.IsAgyYoloMode(route.Adapter, req.Config["mode"]) && !req.ExplicitFullPermission {
		defaults, _, err := s.store.GetTaskExecutionDefaults(ctx, taskID)
		if err != nil {
			return resp, nil, http.StatusInternalServerError, "ERR_TASK_LOOKUP", err
		}
		if task.PreferredAdapter != protocol.AdapterAgy || !protocol.IsAgyYoloMode(route.Adapter, defaults["mode"]) {
			return resp, nil, http.StatusBadRequest, "ERR_YOLO_REQUIRES_CONFIRMATION", errors.New("agy YOLO requires explicitFullPermission")
		}
	}
	if prevIsolation != "" && !route.IsPlainFolder {
		effectiveIsolation = prevIsolation
	}
	// If dispatching a dynamic UI remote Git project (in worktree mode) to an already-connected legacy Runner lacking bundle.v1, surface upgrade guidance early.
	if !protocol.IsVirtualProjectID(task.ProjectID) && !route.IsPlainFolder &&
		effectiveIsolation != protocol.IsolationInPlace &&
		proj.Source == protocol.ProjectSourceUI &&
		route.MachineCfg.Transport != "" && route.MachineCfg.Transport != protocol.TransportLocalWS &&
		s.runners.IsConnected(route.MachineID) && !s.runners.HasCapability(route.MachineID, protocol.RunnerCapBundleV1) {
		return resp, nil, http.StatusUpgradeRequired, "ERR_RUNNER_UPGRADE_REQUIRED", fmt.Errorf(
			"machine %s is running an older h8o-runner without bundle.v1 delivery support; please upgrade h8o-runner on %s",
			route.MachineID, route.MachineID,
		)
	}

	routeExplicit := strings.TrimSpace(req.RequiredCapability) != "" || explicitMachine != ""
	var anchorPtr *protocol.ProjectAnchorConfig
	if route.HasAnchor {
		a := route.Anchor
		anchorPtr = &a
	}

	// Local intercept for manual /rollover [hint] command before normal prompt dispatch.
	if triggerKind == protocol.TriggerFollowup && paIdemp == nil && childNotif == nil && runnerGuard == nil {
		if matched, hint := parseRolloverCommand(req.Message); matched {
			if len(validAttachments) > 0 {
				return resp, nil, http.StatusBadRequest, "ERR_ROLLOVER_ATTACHMENTS_UNSUPPORTED", errors.New("/rollover does not support prompt attachments")
			}
			roResp, roStatus, roCode, roErr := s.handleManualRolloverFollowup(
				ctx, task, proj, route, effectiveIsolation, anchorPtr, req, mode, hint,
			)
			return roResp, nil, roStatus, roCode, roErr
		}
	}

	// fork_new_session while task has an active attempt creates a linked child task immediately
	// seeded from task.LatestDeliveryID so the active session remains undisturbed.
	// S2: Inherit parent task's effective DesiredConfig, RequiredResources, location, isolation, and refs.
	if mode == protocol.FollowupModeForkNewSession && task.ActiveAttemptID != "" {
		if task.ProjectID == protocol.PAProjectID {
			return resp, nil, http.StatusConflict, "ERR_PA_NO_SUBSESSIONS", fmt.Errorf("PA/Hebi8 session %s cannot spawn sub-sessions", task.TaskID)
		}
		if task.ParentTaskID != "" {
			return resp, nil, http.StatusConflict, "ERR_MAX_SUBSESSION_DEPTH", fmt.Errorf("child session %s cannot fork grandchild sessions (maximum depth is 1)", task.TaskID)
		}
		if req.Adapter == protocol.AdapterSSHDeploy {
			return resp, nil, http.StatusForbidden, "ERR_DEPLOY_FORBIDDEN", errors.New("child sessions cannot use ssh_deploy adapter")
		}
		if err := enforceChildNoDeployGuard(task.TaskID, route); err != nil {
			return resp, nil, http.StatusForbidden, "ERR_DEPLOY_FORBIDDEN", err
		}
		createdBy := protocol.TaskCreatedByHuman
		if actorKind == protocol.ActorPA {
			createdBy = protocol.TaskCreatedByPA
		}
		parentCfg, parentRes, _ := s.store.GetTaskExecutionDefaults(ctx, task.TaskID)
		forkCfg := map[string]string{}
		for k, v := range parentCfg {
			forkCfg[k] = v
		}
		for k, v := range req.Config {
			if strings.TrimSpace(v) != "" {
				forkCfg[k] = v
			}
		}
		forkExplicitFull := req.ExplicitFullPermission
		forkReqMode := strings.TrimSpace(req.Config["mode"])
		if s.isTaskFullPermission(ctx, task.TaskID, task.ActiveAttemptID) && (forkReqMode == "" || protocol.IsFullBypassMode(forkReqMode)) {
			modeToNorm := forkReqMode
			if modeToNorm == "" || route.Adapter == protocol.AdapterAgy {
				modeToNorm = "full"
			}
			forkCfg["mode"] = protocol.NormalizeFullBypassModeForAdapter(route.Adapter, modeToNorm)
			forkExplicitFull = true
		} else if strings.TrimSpace(forkCfg["mode"]) != "" {
			forkCfg["mode"] = protocol.NormalizeFullBypassModeForAdapter(route.Adapter, forkCfg["mode"])
		}
		if protocol.IsAgyYoloMode(route.Adapter, forkCfg["mode"]) {
			forkCfg["mode"] = "yolo"
		} else if protocol.IsFullBypassMode(forkCfg["mode"]) && !forkExplicitFull {
			delete(forkCfg, "mode")
		}
		forkResources := req.RequiredResources
		if forkResources == nil {
			forkResources = append([]string(nil), parentRes...)
		}
		forkPartID := route.PartID
		if forkPartID == "" {
			forkPartID = prevPartID
		}
		forkLocID := route.LocationID
		if forkLocID == "" {
			forkLocID = prevLocID
		}
		forkTriggerPayload := map[string]any{
			"prompt":           req.Message,
			"forkedFromTaskId": task.TaskID,
		}
		if forkExplicitFull || protocol.IsAgyYoloMode(route.Adapter, forkCfg["mode"]) {
			forkTriggerPayload["explicitFullPermission"] = true
		}
		if len(refMetas) > 0 {
			forkTriggerPayload["refTasks"] = refMetas
		}
		if len(validAttachments) > 0 {
			forkTriggerPayload["attachments"] = validAttachments
		}
		forkProv := store.InferInputProvenance(
			actorKind, actorID, protocol.TriggerFollowup, forkTriggerPayload,
			runnerGuard != nil, childNotif != nil, reviewGateClear != nil, false,
		)
		forkRes, err := s.store.CreateTask(ctx, store.CreateTaskParams{
			ProjectID:          task.ProjectID,
			ParentTaskID:       task.TaskID,
			Title:              task.Title + " (分支)",
			Goal:               req.Message,
			RequiredCapability: route.Capability,
			RequiredResources:  forkResources,
			Adapter:            route.Adapter,
			DesiredConfig:      forkCfg,
			CreatedBy:          createdBy,
			MachineID:          route.MachineID,
			PartID:             forkPartID,
			LocationID:         forkLocID,
			Isolation:          effectiveIsolation,
			RouteExplicit:      routeExplicit,
			Anchor:             anchorPtr,
			AnchorCapability:   route.Capability,
			InputDeliveryID:    task.LatestDeliveryID,
			Prompt:             req.Message,
			TriggerKind:        protocol.TriggerFollowup,
			TriggerPayload:     forkTriggerPayload,
			CreateAttempt:      true,
			LeaseTTLMs:         s.leaseTTL.Milliseconds(),
			ActorID:            actorID,
			ActorKind:          actorKind,
			InputProvenance:    forkProv,
			PAIdempotency:      paIdemp,
		})
		if errors.Is(err, store.ErrPANoSubsessions) {
			return resp, nil, http.StatusConflict, "ERR_PA_NO_SUBSESSIONS", err
		}
		if errors.Is(err, store.ErrMaxSubsessionDepth) {
			return resp, nil, http.StatusConflict, "ERR_MAX_SUBSESSION_DEPTH", err
		}
		if errors.Is(err, store.ErrConflict) {
			return resp, nil, http.StatusConflict, "ERR_IDEMPOTENCY_CONFLICT", err
		}
		if err != nil {
			return resp, nil, http.StatusInternalServerError, "ERR_FORK_TASK", err
		}
		if forkRes.ReplayedReceipt != nil {
			return resp, forkRes.ReplayedReceipt, http.StatusOK, "", nil
		}
		if len(forkRes.Events) > 0 {
			s.broker.Broadcast(forkRes.Events...)
		}
		dispatched := false
		var attView *protocol.AttemptView
		if forkRes.Attempt != nil {
			dec, decErr := s.decorateAttemptPromptWithMeta(ctx, *forkRes.Attempt, req.Message, refMetas)
			if decErr != nil {
				dec.prompt = s.decorateAttemptPrompt(ctx, task.ProjectID, req.Message, refMetas, task.ProjectID == protocol.PAProjectID)
			}
			meta := attemptDispatchMeta{
				promptOverride:      dec.prompt,
				rawPrompt:           req.Message,
				promptPreDecorated:  true,
				hasHebi8Opening:     dec.hasHebi8Opening,
				presenceSeenAt:      dec.presenceSeenAt,
				hebi8InboxShownSeqs: dec.hebi8InboxShownSeqs,
			}
			if fastReturn {
				dispatched = s.dispatchAttemptFastReturn(ctx, *forkRes.Attempt, meta)
			} else {
				dispatched = s.dispatchAttemptRecordWithMeta(ctx, *forkRes.Attempt, meta)
			}
			v := forkRes.Attempt.AttemptView
			attView = &v
		}
		resp = protocol.FollowupTaskResponse{
			Mode:         mode,
			Task:         forkRes.Task,
			Attempt:      attView,
			ForkedTaskID: forkRes.Task.TaskID,
			Dispatched:   dispatched,
		}
		return resp, nil, http.StatusCreated, "", nil
	}

	// B9, B11, S2, NEW-3: Single BEGIN IMMEDIATE transaction decides busy vs idle, enforces needs_verification,
	// persists steer cancellation intent, stores server-only route_json, and commits PA idempotency receipt.
	src := protocol.PendingSourceHuman
	if triggerKind == protocol.TriggerChildResult || actorKind == protocol.ActorSystem {
		src = protocol.PendingSourceSystem
	} else if actorKind == protocol.ActorPA {
		src = protocol.PendingSourcePA
	} else if actorKind == protocol.ActorAgent {
		src = protocol.PendingSourceAgent
	}
	busMirrorEligible := (mode == protocol.FollowupModeQueue || mode == protocol.FollowupModeInject) &&
		!req.DeferToNextTurn &&
		!routeExplicit &&
		req.Adapter == "" &&
		len(req.Config) == 0 &&
		!req.ExplicitFullPermission &&
		len(req.RequiredResources) == 0 &&
		len(req.ReferencedTaskIDs) == 0 &&
		len(validAttachments) == 0 &&
		triggerKind == protocol.TriggerFollowup
	inputDeliveryOverride := ""
	requireIdleUncancelled := false
	if effPayloadExtra != nil {
		if v, ok := effPayloadExtra["reviewInputDeliveryId"].(string); ok && strings.TrimSpace(v) != "" {
			inputDeliveryOverride = strings.TrimSpace(v)
		}
		if b, ok := effPayloadExtra["busWakeRequireIdleUncancelled"].(bool); ok && b {
			requireIdleUncancelled = true
			cloned := map[string]any{}
			for k, v := range effPayloadExtra {
				if k != "busWakeRequireIdleUncancelled" {
					cloned[k] = v
				}
			}
			effPayloadExtra = cloned
		}
	}
	followupProv := store.InferInputProvenance(
		actorKind, actorID, triggerKind, effPayloadExtra,
		runnerGuard != nil, childNotif != nil, reviewGateClear != nil, false,
	)
	submitParams := store.SubmitFollowupParams{
		TaskID:                 taskID,
		Body:                   req.Message,
		Mode:                   mode,
		Source:                 src,
		MachineID:              route.MachineID,
		Adapter:                route.Adapter,
		PartID:                 route.PartID,
		LocationID:             route.LocationID,
		Isolation:              effectiveIsolation,
		RouteExplicit:          routeExplicit,
		DesiredConfig:          req.Config,
		ExplicitFullPermission: req.ExplicitFullPermission,
		PreserveFullPermission: runnerGuard != nil || reviewGateClear != nil,
		RequiredResources:      req.RequiredResources,
		InputDeliveryID:        inputDeliveryOverride,
		Anchor:                 anchorPtr,
		AnchorCapability:       route.Capability,
		DisableBusMirror:       !busMirrorEligible,
		VerifiedSite:           req.VerifiedSite,
		VerifiedAttemptID:      strings.TrimSpace(req.VerifiedAttemptID),
		LeaseTTLMs:             s.leaseTTL.Milliseconds(),
		TriggerKind:            triggerKind,
		ActorKind:              actorKind,
		ActorID:                actorID,
		InputProvenance:        followupProv,
		PayloadExtra:           effPayloadExtra,
		PAIdempotency:          paIdemp,
		ChildNotification:      childNotif,
		RunnerParentGuard:      runnerGuard,
		DelegationSent:         delegationSent,
		ReviewGateStepClear:    reviewGateClear,
		RequireIdleUncancelled: requireIdleUncancelled,
	}

	// Form B lazy :renew on next normal user turn when a rollover pendingSwitch is staged on an idle task.
	if s.settlePendingRolloverForTask(ctx, task.TaskID) {
		if refreshed, rErr := s.store.GetTask(ctx, task.TaskID); rErr == nil {
			task = refreshed
		}
	}
	if paIdemp == nil && childNotif == nil && runnerGuard == nil && delegationSent == nil && reviewGateClear == nil && mode != protocol.FollowupModeForkNewSession {
		if renewResp, handled, rStatus, rCode, rErr := s.maybeStartLazyRolloverRenewForFollowup(
			ctx, task, route, effectiveIsolation, routeExplicit, anchorPtr, submitParams,
		); handled {
			return renewResp, nil, rStatus, rCode, rErr
		}
	}

	subRes, err := s.store.SubmitFollowupAtomic(ctx, submitParams)
	if errors.Is(err, store.ErrRolloverPendingSwitch) {
		// P0 #2: Seal committed pendingSwitch right between pre-check and SubmitFollowupAtomic;
		// deterministically enter Form B lazy :renew (or retry if another caller started :renew first).
		if refreshed, rErr := s.store.GetTask(ctx, task.TaskID); rErr == nil {
			task = refreshed
		}
		if renewResp, handled, rStatus, rCode, rErr := s.maybeStartLazyRolloverRenewForFollowup(
			ctx, task, route, effectiveIsolation, routeExplicit, anchorPtr, submitParams,
		); handled {
			return renewResp, nil, rStatus, rCode, rErr
		}
		subRes, err = s.store.SubmitFollowupAtomic(ctx, submitParams)
	}
	if errors.Is(err, store.ErrForbidden) {
		return resp, nil, http.StatusForbidden, "ERR_FORBIDDEN", err
	}
	if errors.Is(err, store.ErrNotFound) {
		return resp, nil, http.StatusNotFound, "ERR_TASK_NOT_FOUND", err
	}
	if errors.Is(err, store.ErrTaskArchived) {
		return resp, nil, http.StatusConflict, "ERR_TASK_ARCHIVED", errors.New("该会话已归档，请先恢复后再继续执行")
	}
	if errors.Is(err, store.ErrTaskBusy) {
		return resp, nil, http.StatusConflict, "ERR_TASK_BUSY", err
	}
	if errors.Is(err, store.ErrTaskCancelled) {
		return resp, nil, http.StatusConflict, "ERR_TASK_CANCELLED", err
	}
	if errors.Is(err, store.ErrVerificationRequired) {
		return resp, nil, http.StatusConflict, "ERR_VERIFICATION_REQUIRED", err
	}
	if errors.Is(err, store.ErrConflict) {
		return resp, nil, http.StatusConflict, "ERR_CONFLICT", err
	}
	if errors.Is(err, store.ErrInvalidInput) {
		return resp, nil, http.StatusBadRequest, "ERR_INVALID_INPUT", err
	}
	if err != nil {
		return resp, nil, http.StatusInternalServerError, "ERR_FOLLOWUP", err
	}
	if subRes.NotificationAlreadyHandled || subRes.NotificationSkipped || subRes.BusWakeAlreadyDelivered || subRes.ReviewGateAlreadyHandled {
		return resp, nil, http.StatusOK, "", nil
	}
	if subRes.ReplayedReceipt != nil {
		return resp, subRes.ReplayedReceipt, http.StatusOK, "", nil
	}

	if len(subRes.Events) > 0 {
		s.broker.Broadcast(subRes.Events...)
	}
	if req.VerifiedSite {
		s.triggerChildNotificationDrainAsync()
	}

	// If steer targeted a live dispatched attempt, send attempt.cancel immediately
	// (persisted cancel_requested=1 + steer_input_id ensures retry & auto-consume on cancel even if send fails).
	if subRes.ActiveToCancel != nil {
		pendingID := ""
		if subRes.PendingInput != nil {
			pendingID = subRes.PendingInput.InputID
			s.ackPendingInputMirrorAsync(taskID, subRes.PendingInput.InputID)
		}
		_ = s.runners.CancelAttempt(subRes.ActiveToCancel.MachineID, protocol.AttemptCancelFrame{
			AttemptID:  subRes.ActiveToCancel.AttemptID,
			LeaseToken: subRes.ActiveToCancel.LeaseToken,
		})
		resp = protocol.FollowupTaskResponse{
			Mode:           mode,
			Task:           subRes.Task,
			PendingInput:   subRes.PendingInput,
			PendingInputID: pendingID,
		}
		return resp, nil, http.StatusAccepted, "", nil
	}

	if subRes.PendingInput != nil {
		if busMirrorEligible && subRes.InjectEligible {
			handled := false
			if mode == protocol.FollowupModeInject && subRes.ActiveAttempt != nil {
				if subRes.ActiveAttempt.Adapter == protocol.AdapterAgy && s.runners.HasCapability(subRes.ActiveAttempt.MachineID, protocol.RunnerCapInjectV1) {
					// AGY pulls directly from Hub SQLite via single-stage atomic /api/runner/in-turn/drain.
					handled = true
				} else if s.runners.HasCapability(subRes.ActiveAttempt.MachineID, protocol.RunnerCapInjectV1) {
					// Lock mutations while native _session/steering push is in-flight so the model
					// never executes edited/withdrawn text out of sync with the timeline.
					_ = s.store.SetPendingInputSteeringInFlight(ctx, taskID, subRes.PendingInput.InputID, subRes.ActiveAttempt.AttemptID)
					handled = s.pushHumanPendingInputInject(ctx, subRes.ActiveAttempt, *subRes.PendingInput)
					if handled {
						if subRes.PendingInput.Payload == nil {
							subRes.PendingInput.Payload = map[string]any{}
						}
						subRes.PendingInput.Payload["steeringInFlightAttemptId"] = subRes.ActiveAttempt.AttemptID
					} else {
						_ = s.store.SetPendingInputSteeringInFlight(ctx, taskID, subRes.PendingInput.InputID, "")
					}
				}
			}
			if !handled {
				s.mirrorPendingInputToBus(ctx, subRes.Task, *subRes.PendingInput, actorKind, actorID)
			}
		}
		resp = protocol.FollowupTaskResponse{
			Mode:           mode,
			Task:           subRes.Task,
			PendingInput:   subRes.PendingInput,
			PendingInputID: subRes.PendingInput.InputID,
		}
		return resp, nil, http.StatusAccepted, "", nil
	}

	dispatched := false
	var attView *protocol.AttemptView
	if subRes.Attempt != nil {
		s.syncBusTaskPresenceFromStore(ctx, subRes.Task.TaskID)
		dec, decErr := s.decorateAttemptPromptWithMeta(ctx, *subRes.Attempt, req.Message, refMetas)
		if decErr != nil {
			log.Printf("hub: failed to build fold opening for attempt %s: %v", subRes.Attempt.AttemptID, decErr)
			if failErr := s.failUndispatchedAttemptDetached(ctx, subRes.Attempt.AttemptID, "ERR_HEBI8_OPENING", decErr.Error()); failErr != nil {
				return resp, nil, http.StatusInternalServerError, "ERR_HEBI8_OPENING", fmt.Errorf("%w (cleanup failed: %v)", decErr, failErr)
			}
			return resp, nil, http.StatusInternalServerError, "ERR_HEBI8_OPENING", decErr
		}
		meta := attemptDispatchMeta{
			promptOverride:      dec.prompt,
			rawPrompt:           req.Message,
			promptPreDecorated:  true,
			hasHebi8Opening:     dec.hasHebi8Opening,
			presenceSeenAt:      dec.presenceSeenAt,
			hebi8InboxShownSeqs: dec.hebi8InboxShownSeqs,
		}
		if fastReturn {
			dispatched = s.dispatchAttemptFastReturn(ctx, *subRes.Attempt, meta)
		} else {
			dispatched = s.dispatchAttemptRecordWithMeta(ctx, *subRes.Attempt, meta)
		}
		v := s.refreshAttemptViewIfDispatched(ctx, subRes.Attempt.AttemptView, dispatched)
		attView = &v
	}
	resp = protocol.FollowupTaskResponse{
		Mode:       mode,
		Task:       subRes.Task,
		Attempt:    attView,
		Dispatched: dispatched,
	}
	return resp, nil, http.StatusCreated, "", nil
}

func (s *Server) handleFollowupTask(w http.ResponseWriter, r *http.Request) {
	taskID := chi.URLParam(r, "taskId")
	var req protocol.FollowupTaskRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_JSON", "invalid request body")
		return
	}
	resp, _, status, code, err := s.followupTaskInternalWithFastReturn(r.Context(), taskID, req, protocol.TriggerFollowup, actorKindFromContext(r.Context()), actorFromContext(r.Context()), nil, nil, nil, nil, nil, nil, true)
	if err != nil {
		writeAPIError(w, status, code, err.Error())
		return
	}
	writeJSON(w, status, resp)
}

func (s *Server) cancelTaskInternal(ctx context.Context, taskID, actorID, reason string) (protocol.CancelTaskResponse, int, string, error) {
	resp, _, status, code, err := s.cancelTaskInternalWithGuards(ctx, taskID, actorID, reason, nil, nil)
	return resp, status, code, err
}

func (s *Server) cancelTaskInternalWithPA(ctx context.Context, taskID, actorID, reason string, paIdemp *store.PAActionIdempotencySpec) (protocol.CancelTaskResponse, *protocol.PAActionResult, int, string, error) {
	return s.cancelTaskInternalWithGuards(ctx, taskID, actorID, reason, paIdemp, nil)
}

func (s *Server) cancelTaskInternalWithGuards(ctx context.Context, taskID, actorID, reason string, paIdemp *store.PAActionIdempotencySpec, runnerGuard *store.RunnerParentControlGuard) (protocol.CancelTaskResponse, *protocol.PAActionResult, int, string, error) {
	var resp protocol.CancelTaskResponse
	// B10 & NEW-3: Perform idempotency check + cancel_requested=1 persistence + receipt storage in ONE tx!
	// Calling CancelTaskActiveAttemptWithGuard directly ensures replays succeed even after active_attempt_id is cleared,
	// and enforces live runner parent control + descendant scope inside the write transaction.
	res, err := s.store.CancelTaskActiveAttemptWithGuard(ctx, taskID, actorID, reason, false, paIdemp, runnerGuard)
	if errors.Is(err, store.ErrForbidden) {
		return resp, nil, http.StatusForbidden, "ERR_FORBIDDEN", err
	}
	if errors.Is(err, store.ErrNotFound) {
		return resp, nil, http.StatusNotFound, "ERR_TASK_NOT_FOUND", err
	}
	if errors.Is(err, store.ErrConflict) {
		return resp, nil, http.StatusConflict, "ERR_CONFLICT", err
	}
	if err != nil {
		return resp, nil, http.StatusInternalServerError, "ERR_CANCEL_TASK", err
	}
	if res.ReplayedReceipt != nil {
		return resp, res.ReplayedReceipt, http.StatusOK, "", nil
	}
	if len(res.Events) > 0 {
		s.broker.Broadcast(res.Events...)
		s.notifyChildTaskProgressAsync(res.Events)
	}
	if res.CancelledNow && res.Attempt.TriggerKind.IsInternalRollover() {
		s.settlePendingRolloverForTask(ctx, taskID)
	} else if res.CancelledNow {
		syncIDs := res.AffectedTaskIDs
		if len(syncIDs) == 0 {
			syncIDs = []string{taskID}
		}
		s.syncBusTaskTreeFromStore(ctx, syncIDs)
		s.triggerChildNotificationDrainAsync()
	}

	cancelSent := false
	if res.NeedsRunnerSend && res.Attempt.MachineID != "" && s.runners.IsConnected(res.Attempt.MachineID) {
		if err := s.runners.CancelAttempt(res.Attempt.MachineID, protocol.AttemptCancelFrame{
			AttemptID:  res.Attempt.AttemptID,
			LeaseToken: res.Attempt.LeaseToken,
		}); err == nil {
			cancelSent = true
		}
	}

	immState := ""
	if res.CancelledNow {
		immState = string(protocol.AttemptCancelled)
	}
	resp = protocol.CancelTaskResponse{
		TaskID:         taskID,
		AttemptID:      res.Attempt.AttemptID,
		CancelSent:     cancelSent,
		ImmediateState: immState,
	}
	return resp, nil, http.StatusOK, "", nil
}

func (s *Server) handleCancelTask(w http.ResponseWriter, r *http.Request) {
	taskID := chi.URLParam(r, "taskId")
	var req protocol.CancelTaskRequest
	_ = json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req)
	resp, status, code, err := s.cancelTaskInternal(r.Context(), taskID, actorFromContext(r.Context()), strings.TrimSpace(req.Reason))
	if err != nil {
		writeAPIError(w, status, code, err.Error())
		return
	}
	writeJSON(w, status, resp)
}

func (s *Server) handleRetryTask(w http.ResponseWriter, r *http.Request) {
	taskID := chi.URLParam(r, "taskId")
	var req protocol.RetryTaskRequest
	if r.Body != nil {
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
			writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_JSON", "invalid request body")
			return
		}
	}

	task, err := s.store.GetTask(r.Context(), taskID)
	if errors.Is(err, store.ErrNotFound) {
		writeAPIError(w, http.StatusNotFound, "ERR_TASK_NOT_FOUND", err.Error())
		return
	}
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "ERR_TASK_LOOKUP", err.Error())
		return
	}
	proj, err := s.store.GetProject(r.Context(), task.ProjectID)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "ERR_PROJECT_LOOKUP", err.Error())
		return
	}
	route, err := s.resolveExecutionRoute(proj, task.RequiredCapability, task.PreferredAdapter)
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, "ERR_ROUTE_FAILED", err.Error())
		return
	}
	if err := enforcePostRouteGuard(actorKindFromContext(r.Context()), route); err != nil {
		writeAPIError(w, http.StatusForbidden, "ERR_DEPLOY_FORBIDDEN", err.Error())
		return
	}
	if st, code, err := s.validateAdapterSupport(route); err != nil {
		writeAPIError(w, st, code, err.Error())
		return
	}

	var anchorPtr *protocol.ProjectAnchorConfig
	if route.HasAnchor {
		a := route.Anchor
		anchorPtr = &a
	}

	// B11: Pass empty Prompt so CreateNextAttempt preserves the original trigger prompt (e.g. annotation batch)
	// from the failed / needs_verification attempt and appends any retry note, falling back to task.Goal if absent.
	updatedTask, att, events, err := s.store.CreateNextAttempt(r.Context(), store.CreateNextAttemptParams{
		TaskID:            taskID,
		MachineID:         route.MachineID,
		Adapter:           route.Adapter,
		TriggerKind:       protocol.TriggerRetry,
		TriggerPayload:    map[string]any{"note": strings.TrimSpace(req.Note), "verifiedSite": req.VerifiedSite},
		Anchor:            anchorPtr,
		AnchorCapability:  route.Capability,
		VerifiedSite:      req.VerifiedSite,
		VerifiedAttemptID: strings.TrimSpace(req.VerifiedAttemptID),
		LeaseTTLMs:        s.leaseTTL.Milliseconds(),
		ActorKind:         actorKindFromContext(r.Context()),
		ActorID:           actorFromContext(r.Context()),
	})
	if errors.Is(err, store.ErrTaskArchived) {
		writeAPIError(w, http.StatusConflict, "ERR_TASK_ARCHIVED", "该会话已归档，请先恢复后再继续执行")
		return
	}
	if errors.Is(err, store.ErrVerificationRequired) {
		writeAPIError(w, http.StatusConflict, "ERR_VERIFICATION_REQUIRED", err.Error())
		return
	}
	if errors.Is(err, store.ErrConflict) {
		writeAPIError(w, http.StatusConflict, "ERR_TASK_BUSY", err.Error())
		return
	}
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "ERR_RETRY_TASK", err.Error())
		return
	}
	if len(events) > 0 {
		s.broker.Broadcast(events...)
	}
	if req.VerifiedSite {
		s.triggerChildNotificationDrainAsync()
	}
	s.syncBusTaskPresenceFromStore(r.Context(), updatedTask.TaskID)
	dispatched := s.dispatchAttemptFastReturn(r.Context(), att, attemptDispatchMeta{})
	attView := s.refreshAttemptViewIfDispatched(r.Context(), att.AttemptView, dispatched)
	writeJSON(w, http.StatusCreated, protocol.RetryTaskResponse{
		Task:       updatedTask,
		Attempt:    attView,
		Dispatched: dispatched,
	})
}

func (s *Server) handleListQueue(w http.ResponseWriter, r *http.Request) {
	taskID := chi.URLParam(r, "taskId")
	items, err := s.store.ListPendingInputs(r.Context(), taskID)
	if errors.Is(err, store.ErrNotFound) {
		writeAPIError(w, http.StatusNotFound, "ERR_TASK_NOT_FOUND", err.Error())
		return
	}
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "ERR_QUEUE_LIST", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (s *Server) handleGetQueueInput(w http.ResponseWriter, r *http.Request) {
	taskID := chi.URLParam(r, "taskId")
	inputID := chi.URLParam(r, "inputId")
	pi, err := s.store.GetPendingInput(r.Context(), taskID, inputID)
	if errors.Is(err, store.ErrNotFound) {
		writeAPIError(w, http.StatusNotFound, "ERR_NOT_FOUND", err.Error())
		return
	}
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "ERR_QUEUE_GET", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, pi)
}

func (s *Server) handleEnqueueInput(w http.ResponseWriter, r *http.Request) {
	taskID := chi.URLParam(r, "taskId")
	var req protocol.CreatePendingInputRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_JSON", "invalid request body")
		return
	}
	req.Body = strings.TrimSpace(req.Body)
	if req.Body == "" {
		writeAPIError(w, http.StatusBadRequest, "ERR_EMPTY_BODY", "body is required")
		return
	}
	pi, ev, err := s.store.EnqueuePendingInputWithActor(r.Context(), taskID, req.Kind, req.Source, req.Body, req.Payload, actorKindFromContext(r.Context()), actorFromContext(r.Context()))
	if errors.Is(err, store.ErrNotFound) {
		writeAPIError(w, http.StatusNotFound, "ERR_TASK_NOT_FOUND", err.Error())
		return
	}
	if errors.Is(err, store.ErrTaskArchived) {
		writeAPIError(w, http.StatusConflict, "ERR_TASK_ARCHIVED", "该会话已归档，请先恢复后再继续执行")
		return
	}
	if errors.Is(err, store.ErrInvalidInput) {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_INPUT", err.Error())
		return
	}
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "ERR_QUEUE_ENQUEUE", err.Error())
		return
	}
	if ev != nil {
		s.broker.Broadcast(*ev)
	}
	if pi.Kind == protocol.PendingInputFollowup {
		if eligible, eErr := s.store.IsPendingInputBusMirrorEligible(r.Context(), taskID, pi.InputID); eErr == nil && eligible {
			if task, tErr := s.store.GetTask(r.Context(), taskID); tErr == nil && task.ActiveAttemptID != "" {
				s.mirrorPendingInputToBus(r.Context(), task, pi, actorKindFromContext(r.Context()), actorFromContext(r.Context()))
			}
		}
	}
	writeJSON(w, http.StatusCreated, pi)
}

func (s *Server) handleUpdateQueueInput(w http.ResponseWriter, r *http.Request) {
	taskID := chi.URLParam(r, "taskId")
	inputID := chi.URLParam(r, "inputId")
	var req protocol.UpdatePendingInputRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_JSON", "invalid request body")
		return
	}
	pi, ev, err := s.store.UpdatePendingInputWithActor(r.Context(), taskID, inputID, strings.TrimSpace(req.Body), req.Payload, actorKindFromContext(r.Context()), actorFromContext(r.Context()))
	if errors.Is(err, store.ErrNotFound) {
		writeAPIError(w, http.StatusNotFound, "ERR_NOT_FOUND", err.Error())
		return
	}
	if errors.Is(err, store.ErrConflict) {
		writeAPIError(w, http.StatusConflict, "ERR_CONFLICT", err.Error())
		return
	}
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "ERR_QUEUE_UPDATE", err.Error())
		return
	}
	if ev != nil {
		s.broker.Broadcast(*ev)
	}
	s.refreshPendingInputMirror(r.Context(), taskID, pi, actorKindFromContext(r.Context()), actorFromContext(r.Context()))
	writeJSON(w, http.StatusOK, pi)
}

func (s *Server) handleDeleteQueueInput(w http.ResponseWriter, r *http.Request) {
	taskID := chi.URLParam(r, "taskId")
	inputID := chi.URLParam(r, "inputId")
	ev, err := s.store.DeletePendingInput(r.Context(), taskID, inputID, actorFromContext(r.Context()))
	if errors.Is(err, store.ErrNotFound) {
		writeAPIError(w, http.StatusNotFound, "ERR_NOT_FOUND", err.Error())
		return
	}
	if errors.Is(err, store.ErrConflict) {
		writeAPIError(w, http.StatusConflict, "ERR_CONFLICT", err.Error())
		return
	}
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "ERR_QUEUE_DELETE", err.Error())
		return
	}
	if ev != nil {
		s.broker.Broadcast(*ev)
	}
	s.ackPendingInputMirror(r.Context(), taskID, inputID)
	s.reconcileTaskQueueAfterEdit(r.Context(), taskID)
	s.triggerChildNotificationDrainAsync()
	writeJSON(w, http.StatusOK, map[string]any{"deleted": true, "inputId": inputID})
}

func (s *Server) handleSteerQueueInput(w http.ResponseWriter, r *http.Request) {
	taskID := chi.URLParam(r, "taskId")
	inputID := chi.URLParam(r, "inputId")
	pi, activeToCancel, events, err := s.store.SteerPendingInput(r.Context(), taskID, inputID, actorFromContext(r.Context()))
	if errors.Is(err, store.ErrNotFound) {
		writeAPIError(w, http.StatusNotFound, "ERR_NOT_FOUND", err.Error())
		return
	}
	if errors.Is(err, store.ErrTaskArchived) {
		writeAPIError(w, http.StatusConflict, "ERR_TASK_ARCHIVED", "该会话已归档，请先恢复后再继续执行")
		return
	}
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "ERR_QUEUE_STEER", err.Error())
		return
	}
	if len(events) > 0 {
		s.broker.Broadcast(events...)
	}
	s.ackPendingInputMirrorAsync(taskID, inputID)

	if activeToCancel != nil {
		_ = s.runners.CancelAttempt(activeToCancel.MachineID, protocol.AttemptCancelFrame{
			AttemptID:  activeToCancel.AttemptID,
			LeaseToken: activeToCancel.LeaseToken,
		})
	} else {
		// Idle task (or undispatched leased attempt cancelled immediately): pop & dispatch the steered input now.
		s.consumeAndDispatchNextPendingInput(r.Context(), taskID, pi.InputID)
	}
	writeJSON(w, http.StatusOK, pi)
}

func (s *Server) handleReorderQueue(w http.ResponseWriter, r *http.Request) {
	taskID := chi.URLParam(r, "taskId")
	var req protocol.ReorderPendingInputsRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_JSON", "invalid request body")
		return
	}
	items, ev, err := s.store.ReorderPendingInputs(r.Context(), taskID, req.InputIDs, actorFromContext(r.Context()))
	if errors.Is(err, store.ErrNotFound) {
		writeAPIError(w, http.StatusNotFound, "ERR_TASK_NOT_FOUND", err.Error())
		return
	}
	if errors.Is(err, store.ErrTaskArchived) {
		writeAPIError(w, http.StatusConflict, "ERR_TASK_ARCHIVED", "该会话已归档，请先恢复后再继续执行")
		return
	}
	if errors.Is(err, store.ErrInvalidInput) {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_INPUT", err.Error())
		return
	}
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "ERR_QUEUE_REORDER", err.Error())
		return
	}
	if ev != nil {
		s.broker.Broadcast(*ev)
	}
	s.reconcileTaskQueueAfterEdit(r.Context(), taskID)
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (s *Server) handleDispatchAnnotations(w http.ResponseWriter, r *http.Request) {
	taskID := chi.URLParam(r, "taskId")
	var req protocol.DispatchAnnotationsRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_JSON", "invalid request body")
		return
	}

	task, err := s.store.GetTask(r.Context(), taskID)
	if errors.Is(err, store.ErrNotFound) {
		writeAPIError(w, http.StatusNotFound, "ERR_TASK_NOT_FOUND", err.Error())
		return
	}
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "ERR_TASK_LOOKUP", err.Error())
		return
	}
	proj, err := s.store.GetProject(r.Context(), task.ProjectID)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "ERR_PROJECT_LOOKUP", err.Error())
		return
	}
	route, err := s.resolveExecutionRoute(proj, task.RequiredCapability, task.PreferredAdapter)
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, "ERR_ROUTE_FAILED", err.Error())
		return
	}
	if err := enforcePostRouteGuard(actorKindFromContext(r.Context()), route); err != nil {
		writeAPIError(w, http.StatusForbidden, "ERR_DEPLOY_FORBIDDEN", err.Error())
		return
	}
	if st, code, err := s.validateAdapterSupport(route); err != nil {
		writeAPIError(w, st, code, err.Error())
		return
	}

	var anchorPtr *protocol.ProjectAnchorConfig
	if route.HasAnchor {
		a := route.Anchor
		anchorPtr = &a
	}

	dispParams := store.DispatchAnnotationsParams{
		TaskID:            taskID,
		AnnotationIDs:     req.AnnotationIDs,
		Message:           req.Message,
		MachineID:         route.MachineID,
		Adapter:           route.Adapter,
		Anchor:            anchorPtr,
		AnchorCapability:  route.Capability,
		ForceNewSession:   req.Mode == protocol.FollowupModeForkNewSession,
		VerifiedSite:      req.VerifiedSite,
		VerifiedAttemptID: strings.TrimSpace(req.VerifiedAttemptID),
		LeaseTTLMs:        s.leaseTTL.Milliseconds(),
		ActorKind:         actorKindFromContext(r.Context()),
		ActorID:           actorFromContext(r.Context()),
	}

	if s.settlePendingRolloverForTask(r.Context(), taskID) {
		if refreshed, rErr := s.store.GetTask(r.Context(), taskID); rErr == nil {
			task = refreshed
		}
	}
	if renewResp, handled, rStatus, rCode, rErr := s.maybeStartLazyRolloverRenewForAnnotations(
		r.Context(), task, route, anchorPtr, dispParams,
	); handled {
		if rErr != nil {
			writeAPIError(w, rStatus, rCode, rErr.Error())
			return
		}
		writeJSON(w, rStatus, renewResp)
		return
	}

	res, err := s.store.DispatchAnnotations(r.Context(), dispParams)
	if errors.Is(err, store.ErrRolloverPendingSwitch) {
		// P0 #2: Seal committed pendingSwitch right between pre-check and DispatchAnnotations;
		// deterministically enter Form B lazy :renew (or retry if another caller started :renew first).
		if refreshed, rErr := s.store.GetTask(r.Context(), taskID); rErr == nil {
			task = refreshed
		}
		if renewResp, handled, rStatus, rCode, rErr := s.maybeStartLazyRolloverRenewForAnnotations(
			r.Context(), task, route, anchorPtr, dispParams,
		); handled {
			if rErr != nil {
				writeAPIError(w, rStatus, rCode, rErr.Error())
				return
			}
			writeJSON(w, rStatus, renewResp)
			return
		}
		res, err = s.store.DispatchAnnotations(r.Context(), dispParams)
	}
	if errors.Is(err, store.ErrNotFound) {
		writeAPIError(w, http.StatusNotFound, "ERR_TASK_NOT_FOUND", err.Error())
		return
	}
	if errors.Is(err, store.ErrTaskArchived) {
		writeAPIError(w, http.StatusConflict, "ERR_TASK_ARCHIVED", "该会话已归档，请先恢复后再继续执行")
		return
	}
	if errors.Is(err, store.ErrInvalidInput) {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_INPUT", err.Error())
		return
	}
	if errors.Is(err, store.ErrVerificationRequired) {
		writeAPIError(w, http.StatusConflict, "ERR_VERIFICATION_REQUIRED", err.Error())
		return
	}
	if errors.Is(err, store.ErrConflict) {
		writeAPIError(w, http.StatusConflict, "ERR_ANNOTATION_CONFLICT", err.Error())
		return
	}
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "ERR_DISPATCH_ANNOTATIONS", err.Error())
		return
	}

	if len(res.Events) > 0 {
		s.broker.Broadcast(res.Events...)
		s.notifyChildTaskProgressAsync(res.Events)
	}
	if res.Attempt != nil {
		s.syncBusTaskPresenceFromStore(r.Context(), taskID)
	}
	if req.VerifiedSite {
		s.triggerChildNotificationDrainAsync()
	}

	dispatched := false
	var attView *protocol.AttemptView
	if res.Attempt != nil {
		dispatched = s.dispatchAttemptFastReturn(r.Context(), *res.Attempt, attemptDispatchMeta{})
		v := s.refreshAttemptViewIfDispatched(r.Context(), res.Attempt.AttemptView, dispatched)
		attView = &v
	}

	writeJSON(w, http.StatusOK, protocol.DispatchAnnotationsResponse{
		TaskID:       taskID,
		QueuedCount:  res.QueuedCount,
		Attempt:      attView,
		PendingInput: res.PendingInput,
		Dispatched:   dispatched,
	})
}

func (s *Server) refreshAttemptViewIfDispatched(ctx context.Context, view protocol.AttemptView, dispatched bool) protocol.AttemptView {
	if !dispatched || s == nil || s.store == nil || view.AttemptID == "" {
		return view
	}
	if fresh, err := s.store.GetAttemptRecord(ctx, view.AttemptID); err == nil {
		return fresh.AttemptView
	}
	return view
}

func (s *Server) handleGetTaskBoard(w http.ResponseWriter, r *http.Request) {
	taskID := chi.URLParam(r, "taskId")
	var beforeSeq int64
	if raw := strings.TrimSpace(r.URL.Query().Get("beforeSeq")); raw != "" {
		v, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || v < 0 {
			writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_BEFORE_SEQ", "beforeSeq must be a non-negative integer")
			return
		}
		beforeSeq = v
	}
	limit := 200
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		v, err := strconv.Atoi(raw)
		if err != nil || v <= 0 {
			writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_LIMIT", "limit must be a positive integer")
			return
		}
		limit = v
	}
	board, err := s.store.GetTaskBoardPage(r.Context(), taskID, beforeSeq, limit)
	if errors.Is(err, store.ErrNotFound) {
		writeAPIError(w, http.StatusNotFound, "ERR_TASK_NOT_FOUND", err.Error())
		return
	}
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "ERR_BOARD_GET", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, board)
}

func (s *Server) handlePostBoardMessage(w http.ResponseWriter, r *http.Request) {
	taskID := chi.URLParam(r, "taskId")
	var req protocol.PostBoardMessageRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_JSON", "invalid request body")
		return
	}
	author := strings.TrimSpace(req.AuthorName)
	if author == "" {
		author = "human"
	}
	extKey := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	msg, ev, err := s.store.PostBoardMessage(r.Context(), taskID, author, req.TargetMention, req.Body, extKey, req.Pinned)
	if errors.Is(err, store.ErrNotFound) {
		writeAPIError(w, http.StatusNotFound, "ERR_TASK_NOT_FOUND", err.Error())
		return
	}
	if errors.Is(err, store.ErrTaskArchived) {
		writeAPIError(w, http.StatusConflict, "ERR_TASK_ARCHIVED", "该会话已归档，请先恢复后再继续执行")
		return
	}
	if errors.Is(err, store.ErrInvalidInput) {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_INPUT", err.Error())
		return
	}
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "ERR_BOARD_POST", err.Error())
		return
	}
	if ev != nil {
		s.broker.Broadcast(*ev)
		s.deliverBoardMessageMentions(r.Context(), taskID, &msg, "", actorKindFromContext(r.Context()), actorFromContext(r.Context()))
	}

	writeJSON(w, http.StatusCreated, msg)
}

// deliverBoardMessageMentions routes @child, @parent, @all, and native Swarm @member board mentions
// uniformly for both Web API and Runner delegate posts. Deduplicates by (messageId, targetTaskId)
// and never wakes senderTaskID to prevent self-trigger loops.
func (s *Server) deliverBoardMessageMentions(
	ctx context.Context,
	boardTaskID string,
	msg *protocol.BoardMessage,
	senderTaskID string,
	actorKind protocol.ActorKind,
	actorID string,
) {
	if msg == nil || msg.Status != protocol.BoardMessagePosted {
		return
	}
	mention := strings.TrimPrefix(strings.TrimSpace(msg.TargetMention), "@")
	if mention == "" {
		return
	}
	boardTaskID = strings.TrimSpace(boardTaskID)
	senderTaskID = strings.TrimSpace(senderTaskID)
	delivered := map[string]bool{}
	anyConsumed := false

	budgetDeadline := time.Now().Add(runnerFastEnqueueBudget)
	deliverToTask := func(targetTaskID, boardMemberName, mentionLabel string) {
		targetTaskID = strings.TrimSpace(targetTaskID)
		if targetTaskID == "" || targetTaskID == senderTaskID {
			return
		}
		if delivered[targetTaskID] {
			return
		}
		delivered[targetTaskID] = true
		extra := map[string]any{
			"boardMessageId":  msg.MessageID,
			"boardTaskId":     boardTaskID,
			"boardMemberName": boardMemberName,
			"boardSeq":        msg.Seq,
		}
		if targetTaskID != boardTaskID {
			extra["boardWorkerTaskId"] = targetTaskID
		}
		req := protocol.FollowupTaskRequest{
			Message: fmt.Sprintf("[Board @%s] %s", mentionLabel, msg.Body),
			Mode:    protocol.FollowupModeQueue,
		}
		fResp, _, _, _, fErr := s.followupTaskInternalWithFastReturn(ctx, targetTaskID, req, protocol.TriggerFollowup, actorKind, actorID, extra, nil, nil, nil, nil, nil, true)
		if fErr == nil && fResp.Attempt != nil {
			anyConsumed = true
		}
	}

	tryForwardLiveSwarm := func(memberName string) bool {
		parentTask, err := s.store.GetTask(ctx, boardTaskID)
		if err != nil || parentTask.ActiveAttemptID == "" {
			return false
		}
		attRec, err := s.store.GetAttemptRecord(ctx, parentTask.ActiveAttemptID)
		if err != nil || attRec.State != protocol.AttemptSwarmMonitoring || !s.runners.IsConnected(attRec.MachineID) {
			return false
		}
		remaining := time.Until(budgetDeadline)
		if remaining <= 0 {
			frame := protocol.BoardMessageDispatchFrame{
				Type:          protocol.RunnerMsgBoardMessage,
				AttemptID:     attRec.AttemptID,
				TaskID:        boardTaskID,
				MessageID:     msg.MessageID,
				Seq:           msg.Seq,
				AuthorName:    msg.AuthorName,
				TargetMention: memberName,
				Body:          msg.Body,
			}
			go func(machineID string, f protocol.BoardMessageDispatchFrame) {
				_ = s.runners.SendBoardMessageWithTimeout(machineID, f, runnerFastEnqueueBudget)
			}(attRec.MachineID, frame)
			return true
		}
		sendErr := s.runners.SendBoardMessageWithTimeout(attRec.MachineID, protocol.BoardMessageDispatchFrame{
			Type:          protocol.RunnerMsgBoardMessage,
			AttemptID:     attRec.AttemptID,
			TaskID:        boardTaskID,
			MessageID:     msg.MessageID,
			Seq:           msg.Seq,
			AuthorName:    msg.AuthorName,
			TargetMention: memberName,
			Body:          msg.Body,
		}, remaining)
		if sendErr == nil {
			return true
		}
		// Only fall back to creating a followup when proven unsent (disconnected / queue full).
		// If already enqueued into sendCh and write completion timed out, do NOT duplicate.
		if !errors.Is(sendErr, ErrRunnerFrameProvenUnsent) {
			return true
		}
		return false
	}

	switch {
	case strings.EqualFold(mention, "all"):
		if children, err := s.store.ListChildTasks(ctx, boardTaskID, false); err == nil {
			for _, c := range children {
				if c.TaskID == senderTaskID {
					continue
				}
				label := strings.TrimSpace(c.Title)
				if label == "" {
					label = c.TaskID
				}
				deliverToTask(c.TaskID, label, "all")
			}
		}
		if boardTaskID != senderTaskID {
			forwardedLive := false
			if board, err := s.store.GetTaskBoardPage(ctx, boardTaskID, 0, 1); err == nil {
				for _, m := range board.Members {
					if m.WorkerTaskID == "" {
						forwardedLive = tryForwardLiveSwarm("all")
						break
					}
				}
			}
			if !forwardedLive {
				deliverToTask(boardTaskID, "", "all")
			}
		}

	case strings.EqualFold(mention, "parent") || mention == boardTaskID:
		if boardTaskID != senderTaskID {
			deliverToTask(boardTaskID, "", "parent")
		}

	default:
		target, _ := s.store.ResolveBoardTarget(ctx, boardTaskID, mention)
		if target != nil && target.WorkerTaskID != "" {
			deliverToTask(target.WorkerTaskID, target.MemberName, target.MemberName)
		} else {
			memberName := mention
			if target != nil && target.MemberName != "" {
				memberName = target.MemberName
			}
			if !tryForwardLiveSwarm(memberName) {
				if target != nil || strings.EqualFold(memberName, "coordinator") {
					deliverToTask(boardTaskID, memberName, memberName)
				}
			}
		}
	}

	if anyConsumed {
		msg.Status = protocol.BoardMessageConsumed
	}
}

func (s *Server) handleGetWorkerStream(w http.ResponseWriter, r *http.Request) {
	taskID := chi.URLParam(r, "taskId")
	workerName := chi.URLParam(r, "workerName")
	stream, err := s.store.GetWorkerStream(r.Context(), taskID, workerName)
	if errors.Is(err, store.ErrNotFound) {
		writeAPIError(w, http.StatusNotFound, "ERR_TASK_NOT_FOUND", err.Error())
		return
	}
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "ERR_WORKER_STREAM", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, stream)
}

func (s *Server) handleListTaskSources(w http.ResponseWriter, r *http.Request) {
	taskID := chi.URLParam(r, "taskId")
	sources, err := s.store.ListTaskSources(r.Context(), taskID)
	if errors.Is(err, store.ErrNotFound) {
		writeAPIError(w, http.StatusNotFound, "ERR_TASK_NOT_FOUND", err.Error())
		return
	}
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "ERR_SOURCES_LIST", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"sources": sources})
}

func (s *Server) handleAddTaskSource(w http.ResponseWriter, r *http.Request) {
	taskID := chi.URLParam(r, "taskId")
	var req protocol.CreateTaskSourceInput
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_JSON", "invalid request body")
		return
	}
	src, ev, err := s.store.AddTaskSource(r.Context(), taskID, req, actorFromContext(r.Context()))
	if errors.Is(err, store.ErrNotFound) {
		writeAPIError(w, http.StatusNotFound, "ERR_TASK_NOT_FOUND", err.Error())
		return
	}
	if errors.Is(err, store.ErrTaskArchived) {
		writeAPIError(w, http.StatusConflict, "ERR_TASK_ARCHIVED", "该会话已归档，请先恢复后再继续执行")
		return
	}
	if errors.Is(err, store.ErrInvalidInput) {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_INPUT", err.Error())
		return
	}
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "ERR_SOURCES_ADD", err.Error())
		return
	}
	if ev != nil {
		s.broker.Broadcast(*ev)
	}
	writeJSON(w, http.StatusCreated, src)
}

func (s *Server) handleDeleteTaskSource(w http.ResponseWriter, r *http.Request) {
	taskID := chi.URLParam(r, "taskId")
	sourceID := chi.URLParam(r, "sourceId")
	ev, err := s.store.DeleteTaskSource(r.Context(), taskID, sourceID, actorFromContext(r.Context()))
	if errors.Is(err, store.ErrNotFound) {
		writeAPIError(w, http.StatusNotFound, "ERR_NOT_FOUND", err.Error())
		return
	}
	if errors.Is(err, store.ErrConflict) {
		writeAPIError(w, http.StatusConflict, "ERR_SOURCE_READ_ONLY", err.Error())
		return
	}
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "ERR_SOURCES_DELETE", err.Error())
		return
	}
	if ev != nil {
		s.broker.Broadcast(*ev)
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": true, "sourceId": sourceID})
}

func (s *Server) handleArchiveTask(w http.ResponseWriter, r *http.Request) {
	taskID := chi.URLParam(r, "taskId")
	var req protocol.ArchiveTaskRequest
	if r.Body != nil {
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
			writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_JSON", "invalid request body")
			return
		}
	}
	actorID := actorFromContext(r.Context())

	cancelRequestedPending := false
	if req.CancelActive {
		// Atomically verify task-tree protection (e.g. Hebi8 main conversation) and cancel/request cancel
		// inside ONE BEGIN IMMEDIATE SQLite write transaction to eliminate TOCTOU races.
		cancelRes, cErr := s.store.CancelActiveAttemptIfArchivable(r.Context(), taskID, actorID, "归档前自动取消")
		if cErr == nil {
			if len(cancelRes.Events) > 0 {
				s.broker.Broadcast(cancelRes.Events...)
			}
			if cancelRes.NeedsRunnerSend && cancelRes.Attempt.MachineID != "" && s.runners.IsConnected(cancelRes.Attempt.MachineID) {
				_ = s.runners.CancelAttempt(cancelRes.Attempt.MachineID, protocol.AttemptCancelFrame{
					AttemptID:  cancelRes.Attempt.AttemptID,
					LeaseToken: cancelRes.Attempt.LeaseToken,
				})
			}
			if !cancelRes.CancelledNow {
				cancelRequestedPending = true
			} else {
				syncIDs := cancelRes.AffectedTaskIDs
				if len(syncIDs) == 0 {
					syncIDs = []string{taskID}
				}
				s.syncBusTaskTreeFromStore(r.Context(), syncIDs)
				s.triggerChildNotificationDrainAsync()
			}
		} else if errors.Is(cErr, store.ErrNotFound) {
			writeAPIError(w, http.StatusNotFound, "ERR_TASK_NOT_FOUND", cErr.Error())
			return
		} else if errors.Is(cErr, store.ErrProtectedTask) || errors.Is(cErr, store.ErrForbidden) {
			writeAPIError(w, http.StatusConflict, "ERR_FORBIDDEN", cErr.Error())
			return
		} else if !errors.Is(cErr, store.ErrConflict) {
			writeAPIError(w, http.StatusInternalServerError, "ERR_CANCEL_TASK", cErr.Error())
			return
		}
	}

	var unlockReceipt func()
	if preTask, preErr := s.store.GetTask(r.Context(), taskID); preErr == nil && strings.TrimSpace(preTask.ParentTaskID) != "" && s.childReceiptLocks != nil {
		unlockReceipt = s.childReceiptLocks.Lock(strings.TrimSpace(preTask.ParentTaskID))
	}
	task, affectedIDs, events, err := s.store.ArchiveTaskWithTree(r.Context(), taskID, actorID)
	if unlockReceipt != nil {
		unlockReceipt()
	}
	if errors.Is(err, store.ErrNotFound) {
		writeAPIError(w, http.StatusNotFound, "ERR_TASK_NOT_FOUND", err.Error())
		return
	}
	if errors.Is(err, store.ErrTaskActive) {
		msg := "会话正在运行中，请先停止或勾选取消后再归档"
		if cancelRequestedPending {
			msg = "已发送停止请求，请等待当前运行确认停止后再归档"
		}
		writeAPIError(w, http.StatusConflict, "ERR_TASK_ACTIVE", msg)
		return
	}
	if errors.Is(err, store.ErrForbidden) {
		writeAPIError(w, http.StatusConflict, "ERR_FORBIDDEN", err.Error())
		return
	}
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "ERR_ARCHIVE_TASK", err.Error())
		return
	}
	if len(events) > 0 {
		s.broker.Broadcast(events...)
		s.notifyChildTaskProgressAsync(events)
	}
	s.syncBusTaskTreeFromStore(r.Context(), affectedIDs)
	s.triggerChildNotificationDrainAsync()
	writeJSON(w, http.StatusOK, protocol.ArchiveTaskResponse{Task: task})
}

func (s *Server) handleUnarchiveTask(w http.ResponseWriter, r *http.Request) {
	taskID := chi.URLParam(r, "taskId")
	task, affectedIDs, ev, err := s.store.UnarchiveTaskWithTree(r.Context(), taskID, actorFromContext(r.Context()))
	if errors.Is(err, store.ErrNotFound) {
		writeAPIError(w, http.StatusNotFound, "ERR_TASK_NOT_FOUND", err.Error())
		return
	}
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "ERR_UNARCHIVE_TASK", err.Error())
		return
	}
	if ev != nil {
		s.broker.Broadcast(*ev)
	}
	s.syncBusTaskTreeFromStore(r.Context(), affectedIDs)
	writeJSON(w, http.StatusOK, protocol.ArchiveTaskResponse{Task: task})
}

func (s *Server) handleDeleteTask(w http.ResponseWriter, r *http.Request) {
	taskID := chi.URLParam(r, "taskId")
	var unlockReceipt func()
	if preTask, preErr := s.store.GetTask(r.Context(), taskID); preErr == nil && strings.TrimSpace(preTask.ParentTaskID) != "" && s.childReceiptLocks != nil {
		unlockReceipt = s.childReceiptLocks.Lock(strings.TrimSpace(preTask.ParentTaskID))
	}
	projectID, deliveryIDs, deletedIDs, cascadedIDs, events, err := s.store.DeleteTaskWithTree(r.Context(), taskID, actorFromContext(r.Context()))
	if unlockReceipt != nil {
		unlockReceipt()
	}
	if errors.Is(err, store.ErrNotFound) {
		writeAPIError(w, http.StatusNotFound, "ERR_TASK_NOT_FOUND", err.Error())
		return
	}
	if errors.Is(err, store.ErrTaskActive) {
		writeAPIError(w, http.StatusConflict, "ERR_TASK_ACTIVE", "会话正在运行中，请先停止后再永久删除")
		return
	}
	if errors.Is(err, store.ErrForbidden) {
		writeAPIError(w, http.StatusConflict, "ERR_FORBIDDEN", err.Error())
		return
	}
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "ERR_DELETE_TASK", err.Error())
		return
	}
	// Safely remove frozen delivery snapshot directories ONLY under this Hub instance's dataDir/deliveries/<deliveryId>.
	// DeleteTask already recorded every deleted deliveryID into SQLite pending_delivery_cleanups inside its write tx;
	// use a detached 30s timeout context so cleanup waits for any in-flight registration lock even if the HTTP client disconnects.
	cleanCtx, cleanCancel := context.WithTimeout(context.WithoutCancel(r.Context()), 30*time.Second)
	defer cleanCancel()
	s.retryPendingDeliveryCleanups(cleanCtx)
	_ = deliveryIDs
	if len(events) > 0 {
		s.broker.Broadcast(events...)
		s.notifyChildTaskProgressAsync(events)
	}
	syncIDs := append(append([]string(nil), deletedIDs...), cascadedIDs...)
	s.syncBusTaskTreeFromStore(r.Context(), syncIDs)
	s.triggerChildNotificationDrainAsync()
	writeJSON(w, http.StatusOK, protocol.DeleteTaskResponse{
		TaskID:    taskID,
		ProjectID: projectID,
		Deleted:   true,
	})
}

func (s *Server) handleUpdateTaskSubscription(w http.ResponseWriter, r *http.Request) {
	taskID := chi.URLParam(r, "taskId")
	var req protocol.UpdateTaskSubscriptionRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_JSON", "invalid request body")
		return
	}
	res, ev, err := s.store.SetTaskHumanSubscription(r.Context(), taskID, req.Subscribed, actorFromContext(r.Context()))
	if errors.Is(err, store.ErrNotFound) {
		writeAPIError(w, http.StatusNotFound, "ERR_TASK_NOT_FOUND", err.Error())
		return
	}
	if errors.Is(err, store.ErrInvalidInput) {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_INPUT", err.Error())
		return
	}
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "ERR_SUBSCRIPTION_UPDATE", err.Error())
		return
	}
	if ev != nil {
		s.broker.Broadcast(*ev)
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleAckTaskHumanNotify(w http.ResponseWriter, r *http.Request) {
	taskID := chi.URLParam(r, "taskId")
	var req protocol.AckTaskHumanNotifyRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_JSON", "invalid request body")
		return
	}
	if req.UpToSeq < 0 {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_INPUT", "upToSeq must be non-negative")
		return
	}
	res, ev, err := s.store.AckTaskHumanNotify(r.Context(), taskID, req.UpToSeq, actorFromContext(r.Context()))
	if errors.Is(err, store.ErrNotFound) {
		writeAPIError(w, http.StatusNotFound, "ERR_TASK_NOT_FOUND", err.Error())
		return
	}
	if errors.Is(err, store.ErrInvalidInput) {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_INPUT", err.Error())
		return
	}
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "ERR_HUMAN_ACK_FAILED", err.Error())
		return
	}
	if ev != nil {
		s.broker.Broadcast(*ev)
	}
	writeJSON(w, http.StatusOK, res)
}
