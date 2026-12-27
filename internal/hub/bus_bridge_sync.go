package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/oklog/ulid/v2"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

func (b *BusBridge) markTaskSyncDirty(taskID string) {
	taskID = strings.TrimSpace(taskID)
	if b == nil || taskID == "" || !b.Configured() {
		return
	}
	b.dirtySyncMu.Lock()
	b.dirtySyncTasks[taskID] = struct{}{}
	b.dirtySyncMu.Unlock()
}

func (b *BusBridge) clearTaskSyncDirty(taskID string) {
	taskID = strings.TrimSpace(taskID)
	if b == nil || taskID == "" {
		return
	}
	b.dirtySyncMu.Lock()
	delete(b.dirtySyncTasks, taskID)
	b.dirtySyncMu.Unlock()
}

// RetryStartAndFlushSyncs retries starting a configured-but-unavailable bridge with backoff
// and flushes any task mailbox presence updates that failed during transient busd unavailability.
func (b *BusBridge) RetryStartAndFlushSyncs(parentCtx context.Context) {
	if b == nil || !b.Configured() {
		return
	}
	if !b.Enabled() {
		b.mu.Lock()
		stopped := b.stopped
		started := b.started
		canTry := !stopped && !started && (b.nextStartTryAt.IsZero() || !time.Now().Before(b.nextStartTryAt))
		if canTry {
			b.nextStartTryAt = time.Now().Add(2 * time.Second)
		}
		b.mu.Unlock()
		if !canTry {
			return
		}
		if err := b.Start(parentCtx); err != nil {
			log.Printf("hub bus: retry start session bus bridge deferred: %v", err)
			return
		}
	}
	b.FlushDirtyTaskSyncs(parentCtx)
}

func (b *BusBridge) FlushDirtyTaskSyncs(ctx context.Context) {
	if b == nil || !b.Enabled() {
		return
	}
	b.dirtySyncMu.Lock()
	if len(b.dirtySyncTasks) == 0 {
		b.dirtySyncMu.Unlock()
		return
	}
	ids := make([]string, 0, len(b.dirtySyncTasks))
	for tid := range b.dirtySyncTasks {
		ids = append(ids, tid)
	}
	b.dirtySyncMu.Unlock()
	for _, tid := range ids {
		if ctx.Err() != nil || !b.Enabled() {
			return
		}
		_ = b.SyncTaskFromStoreErr(ctx, tid)
	}
}

// --- Orbit Task Mailbox Helpers & Lifecycle Sync ---

func taskMailboxID(taskID string) string {
	taskID = strings.TrimSpace(taskID)
	if strings.HasPrefix(taskID, "task:") {
		return taskID
	}
	return "task:" + taskID
}

func parseTaskMailboxID(mailboxID string) (string, bool) {
	v := strings.TrimSpace(mailboxID)
	if strings.HasPrefix(v, "task:") {
		id := strings.TrimSpace(strings.TrimPrefix(v, "task:"))
		return id, id != ""
	}
	if strings.HasPrefix(v, "tsk_") {
		return v, true
	}
	return "", false
}

func spawnMailboxID(projectID string) string {
	projectID = strings.TrimSpace(projectID)
	if strings.HasPrefix(projectID, "spawn:") {
		return projectID
	}
	return "spawn:" + projectID
}

func parseSpawnMailboxID(mailboxID string) (string, bool) {
	v := strings.TrimSpace(mailboxID)
	if strings.HasPrefix(v, "spawn:") {
		id := strings.TrimSpace(strings.TrimPrefix(v, "spawn:"))
		return id, id != ""
	}
	return "", false
}

// ensureBusSpawnMailbox verifies that projectID exists and is unarchived (and not _pa),
// and guarantees the virtual spawn:<projectID> mailbox exists in h8o-busd bound to orbit-hub.
func (s *Server) ensureBusSpawnMailbox(ctx context.Context, projectID string) (protocol.ProjectView, int, string, error) {
	projectID = strings.TrimSpace(projectID)
	if projectID == "" {
		return protocol.ProjectView{}, http.StatusBadRequest, "ERR_INVALID_TARGET", errors.New("spawn mailbox requires a projectId")
	}
	if projectID == protocol.PAProjectID {
		return protocol.ProjectView{}, http.StatusForbidden, "ERR_FORBIDDEN", fmt.Errorf("cannot use spawn:%s for Hebi8 singleton project", projectID)
	}
	proj, err := s.store.GetProject(ctx, projectID)
	if errors.Is(err, store.ErrNotFound) {
		return protocol.ProjectView{}, http.StatusNotFound, "ERR_PROJECT_NOT_FOUND", fmt.Errorf("project %s not found", projectID)
	}
	if err != nil {
		return protocol.ProjectView{}, http.StatusInternalServerError, "ERR_PROJECT_LOOKUP", err
	}
	if proj.Archived {
		return protocol.ProjectView{}, http.StatusConflict, "ERR_PROJECT_ARCHIVED", fmt.Errorf("project %s is archived", projectID)
	}
	if err := s.registerBusSpawnMailbox(ctx, proj); err != nil {
		st := http.StatusBadGateway
		var apiErr *busAPIError
		if errors.As(err, &apiErr) && apiErr.StatusCode >= 400 && apiErr.StatusCode <= 599 {
			st = apiErr.StatusCode
		}
		return protocol.ProjectView{}, st, "ERR_BUS_UPSTREAM", err
	}
	return proj, http.StatusOK, "", nil
}

func (s *Server) registerBusSpawnMailbox(ctx context.Context, proj protocol.ProjectView) error {
	if !s.bus.Enabled() {
		return nil
	}
	title := "Spawn · " + proj.DisplayName
	if strings.TrimSpace(proj.DisplayName) == "" {
		title = "Spawn · " + proj.ProjectID
	}
	_, err := s.bus.UpsertMailbox(ctx, busUpsertMailboxRequest{
		MailboxID: spawnMailboxID(proj.ProjectID),
		Title:     &title,
		HostKind:  busStrPtr(busOrbitHostKind),
		HostID:    busStrPtr(busOrbitHostID),
		Lifecycle: busStrPtr("active"),
		Presence:  busStrPtr("idle"),
	})
	return err
}

func busStrPtr(v string) *string { return &v }

func (b *BusBridge) syncAllUnarchivedTasks(ctx context.Context) {
	if !b.Enabled() || b.server == nil {
		return
	}
	tasks, err := b.server.store.ListUnarchivedTasksForBus(ctx)
	if err != nil {
		log.Printf("hub bus: failed listing unarchived tasks for initial sync: %v", err)
		return
	}
	for _, t := range tasks {
		if ctx.Err() != nil {
			b.markTaskSyncDirty(t.TaskID)
			continue
		}
		b.SyncTaskFromStore(ctx, t.TaskID)
	}
}

// ensureBusTaskMailboxLocked guarantees task:<taskID> exists in h8o-busd bound to
// host_id="orbit-hub" with authoritative lifecycle and presence from Orbit Store.
// Callers MUST hold b.lockTaskSync(task.TaskID) and pass a fresh mailbox snapshot.
func (s *Server) ensureBusTaskMailboxLocked(ctx context.Context, task store.TaskMailboxState) error {
	if !s.bus.Enabled() {
		return nil
	}
	lifecycle := "active"
	if task.Archived {
		lifecycle = "archived"
	} else if task.State == protocol.TaskStateCancelled && !task.Steering {
		lifecycle = "cancelled"
	}
	presence := "idle"
	if task.ActiveAttemptID != "" || task.Steering {
		presence = "running"
	}
	if !task.Archived && (task.Stopped || task.ResumedAt > 0) {
		if err := s.suppressOrdinaryChildReceiptsWakeUpTo(ctx, task.TaskID, task.Stopped, task.ResumedAt-1); err != nil {
			return err
		}
	}
	_, err := s.bus.UpsertMailbox(ctx, busUpsertMailboxRequest{
		MailboxID: taskMailboxID(task.TaskID),
		Title:     &task.Title,
		HostKind:  busStrPtr(busOrbitHostKind),
		HostID:    busStrPtr(busOrbitHostID),
		Lifecycle: &lifecycle,
		Presence:  &presence,
	})
	return err
}

// lockTaskMailbox acquires the outer per-task mutex serializing WakeClaimLoop ticket
// delivery against concurrent bus_read calls on the same task mailbox.
func (b *BusBridge) lockTaskMailbox(taskID string) func() {
	b.taskMailboxMu.Lock()
	mu, ok := b.taskMailboxLocks[taskID]
	if !ok {
		mu = &sync.Mutex{}
		b.taskMailboxLocks[taskID] = mu
	}
	b.taskMailboxMu.Unlock()
	mu.Lock()
	return mu.Unlock
}

func (b *BusBridge) lockTaskSync(taskID string) func() {
	b.taskSyncMu.Lock()
	mu, ok := b.taskSyncLocks[taskID]
	if !ok {
		mu = &sync.Mutex{}
		b.taskSyncLocks[taskID] = mu
	}
	b.taskSyncMu.Unlock()
	mu.Lock()
	return mu.Unlock
}

// SyncTaskFromStoreErr serializes mailbox state synchronization per taskID and reads the
// latest authoritative task state from Orbit SQLite so fast-finishing attempts can never
// be overwritten by an out-of-order "running" update.
func (b *BusBridge) SyncTaskFromStoreErr(ctx context.Context, taskID string) error {
	taskID = strings.TrimSpace(taskID)
	if b == nil || b.server == nil || taskID == "" {
		return nil
	}
	if !b.Enabled() {
		if b.Configured() {
			b.markTaskSyncDirty(taskID)
			return errBusUnavailable
		}
		return nil
	}
	unlock := b.lockTaskSync(taskID)
	defer unlock()
	if !b.Enabled() {
		if b.Configured() {
			b.markTaskSyncDirty(taskID)
			return errBusUnavailable
		}
		return nil
	}
	syncCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	task, err := b.server.store.GetTaskMailboxState(syncCtx, taskID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			_, uErr := b.UpsertMailbox(syncCtx, busUpsertMailboxRequest{
				MailboxID: taskMailboxID(taskID),
				HostKind:  busStrPtr(busOrbitHostKind),
				HostID:    busStrPtr(busOrbitHostID),
				Lifecycle: busStrPtr("archived"),
				Presence:  busStrPtr("idle"),
			})
			if uErr != nil {
				b.markTaskSyncDirty(taskID)
				return uErr
			}
			b.clearTaskSyncDirty(taskID)
			return nil
		}
		return err
	}
	if err := b.server.ensureBusTaskMailboxLocked(syncCtx, task); err != nil {
		b.markTaskSyncDirty(taskID)
		return err
	}
	b.clearTaskSyncDirty(taskID)
	return nil
}

// SyncTaskFromStore serializes mailbox state synchronization per taskID and queues failed updates for retry.
func (b *BusBridge) SyncTaskFromStore(ctx context.Context, taskID string) {
	if err := b.SyncTaskFromStoreErr(ctx, taskID); err != nil {
		b.markTaskSyncDirty(taskID)
		log.Printf("hub bus: sync task %s from store error (queued for retry): %v", strings.TrimSpace(taskID), err)
	}
}

// syncBusTaskPresenceFromStore reloads task state from SQLite (serialized per taskID)
// and updates busd mailbox presence/lifecycle.
func (s *Server) syncBusTaskPresenceFromStore(ctx context.Context, taskID string) {
	if s.bus == nil {
		return
	}
	s.bus.SyncTaskFromStore(ctx, taskID)
}

// syncBusTaskTreeFromStore synchronizes a parent task and all affected child tasks to busd.
func (s *Server) syncBusTaskTreeFromStore(ctx context.Context, taskIDs []string) {
	if s.bus == nil || !s.bus.Configured() {
		return
	}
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
		s.bus.SyncTaskFromStore(ctx, id)
	}
}

// mirrorPendingInputToBus mirrors a plain queued followup onto the running task's busd mailbox
// so the active turn can discover and consume it mid-flight via bus_read / hook-check / unread piggyback.
func (s *Server) mirrorPendingInputToBus(ctx context.Context, task protocol.TaskSummary, pi protocol.PendingInput, actorKind protocol.ActorKind, actorID string) {
	s.mirrorPendingInputToBusWithKey(ctx, task, pi, actorKind, actorID, "pending_input:"+pi.InputID)
}

func (s *Server) mirrorPendingInputToBusWithKey(ctx context.Context, task protocol.TaskSummary, pi protocol.PendingInput, actorKind protocol.ActorKind, actorID, idemKey string) {
	if !s.bus.Enabled() {
		return
	}
	if pi.Kind != protocol.PendingInputFollowup || strings.TrimSpace(pi.Body) == "" {
		return
	}
	if strings.HasPrefix(strings.TrimSpace(actorID), "bus:") {
		return
	}
	mCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()

	// Serialize with presence sync and verify from Orbit Store that the task is still actively running
	// before mirroring, so we never overwrite an already-idle mailbox with stale "running".
	unlock := s.bus.lockTaskSync(task.TaskID)
	defer unlock()
	if !s.bus.Enabled() {
		return
	}
	liveTask, err := s.store.GetTaskMailboxState(mCtx, task.TaskID)
	if err != nil || liveTask.Archived {
		return
	}
	if err := s.ensureBusTaskMailboxLocked(mCtx, liveTask); err != nil {
		log.Printf("hub bus: mirror pending input ensure mailbox %s failed: %v", task.TaskID, err)
		return
	}
	if strings.TrimSpace(liveTask.ActiveAttemptID) == "" {
		return
	}
	if eligible, eErr := s.store.IsPendingInputBusMirrorEligible(mCtx, task.TaskID, pi.InputID); eErr != nil || !eligible {
		return
	}

	fromMailbox := "user"
	var env busMessageEnvelope
	if actorKind == protocol.ActorAgent {
		if delegatedFrom, _ := pi.Payload["delegatedFromTaskId"].(string); strings.TrimSpace(delegatedFrom) != "" {
			if senderTask, sErr := s.store.GetTask(mCtx, strings.TrimSpace(delegatedFrom)); sErr == nil {
				fromMailbox = taskMailboxID(senderTask.TaskID)
				env = s.buildAuthoritativeTaskEnvelope(mCtx, senderTask, false)
			}
		}
		if env.Tier == "" {
			if trimmed := strings.TrimSpace(actorID); trimmed != "" {
				fromMailbox = trimmed
			} else {
				fromMailbox = "agent"
			}
			env = s.buildAuthoritativeActorEnvelope(protocol.ActorAgent)
		}
	} else {
		switch actorKind {
		case protocol.ActorPA:
			fromMailbox = "pa"
		case protocol.ActorSystem:
			fromMailbox = "system"
		}
		env = s.buildAuthoritativeActorEnvelope(actorKind)
	}

	metaRaw := mergeAuthoritativeBusMeta(nil, env, nil, map[string]any{
		"pending_input_id": pi.InputID,
	})
	if strings.TrimSpace(idemKey) == "" {
		idemKey = "pending_input:" + pi.InputID
	}
	priority := "normal"
	if store.IsDirectHumanFollowup(actorKind, pi.Source, pi.Payload) {
		priority = "urgent"
	}
	if _, err := s.bus.Say(mCtx, busSayRequest{
		ToMailboxID:    taskMailboxID(task.TaskID),
		FromMailboxID:  fromMailbox,
		Priority:       priority,
		NoWake:         true,
		Body:           pi.Body,
		Meta:           metaRaw,
		IdempotencyKey: idemKey,
	}); err != nil {
		log.Printf("hub bus: mirror pending input %s on task %s failed: %v", pi.InputID, task.TaskID, err)
	}
}

// ackPendingInputMirror synchronously marks all unread pending_input mirror messages for inputID
// on taskID as read in busd so withdrawn/replaced/dispatched inputs never linger as stale mirrors.
func (s *Server) ackPendingInputMirror(ctx context.Context, taskID, inputID string) {
	taskID = strings.TrimSpace(taskID)
	inputID = strings.TrimSpace(inputID)
	if !s.bus.Enabled() || taskID == "" || inputID == "" {
		return
	}
	aCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()

	unlock := s.bus.lockTaskSync(taskID)
	defer unlock()
	if !s.bus.Enabled() {
		return
	}
	mb := taskMailboxID(taskID)
	var matchMsgIDs []string
	var afterSeq int64
	for page := 0; page < 20; page++ {
		peekResp, err := s.bus.PeekUnreadMessagesAfter(aCtx, mb, 100, afterSeq)
		if err != nil || len(peekResp.Messages) == 0 {
			break
		}
		for _, m := range peekResp.Messages {
			if extractPendingInputIDFromMeta(m.Meta) == inputID {
				matchMsgIDs = append(matchMsgIDs, m.MsgID)
			}
		}
		afterSeq = peekResp.Messages[len(peekResp.Messages)-1].MsgSeq
		if len(peekResp.Messages) < 100 {
			break
		}
	}
	_, _ = s.bus.AckMessages(aCtx, mb, matchMsgIDs, []string{"pending_input:" + inputID})
}

// ackPendingInputMirrorAsync best-effort marks a deleted, steered, or natively-dispatched
// pending_input mirror message as read in busd so stale mirrors do not accumulate.
func (s *Server) ackPendingInputMirrorAsync(taskID, inputID string) {
	taskID = strings.TrimSpace(taskID)
	inputID = strings.TrimSpace(inputID)
	if !s.bus.Enabled() || taskID == "" || inputID == "" {
		return
	}
	s.startBG(func() {
		s.ackPendingInputMirror(context.Background(), taskID, inputID)
	})
}

// refreshPendingInputMirror replaces any stale busd mirror for pi.InputID with an up-to-date
// mirror containing the newly edited body (if taskID still has an active attempt AND pi remains
// eligible for bus mirroring without route/adapter/config/refTasks overrides).
func (s *Server) refreshPendingInputMirror(ctx context.Context, taskID string, pi protocol.PendingInput, actorKind protocol.ActorKind, actorID string) {
	if !s.bus.Enabled() || pi.Kind != protocol.PendingInputFollowup {
		return
	}
	s.ackPendingInputMirror(ctx, taskID, pi.InputID)
	eligible, eErr := s.store.IsPendingInputBusMirrorEligible(ctx, taskID, pi.InputID)
	if eErr != nil || !eligible {
		return
	}
	if task, err := s.store.GetTask(ctx, taskID); err == nil && strings.TrimSpace(task.ActiveAttemptID) != "" {
		idemKey := fmt.Sprintf("pending_input:%s:v%d", pi.InputID, pi.UpdatedAt)
		s.mirrorPendingInputToBusWithKey(ctx, task, pi, actorKind, actorID, idemKey)
	}
}

func extractPendingInputIDFromMeta(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var meta map[string]any
	if err := json.Unmarshal(raw, &meta); err != nil {
		return ""
	}
	if v, ok := meta["pending_input_id"].(string); ok {
		return strings.TrimSpace(v)
	}
	return ""
}

func isNoWakeMetaRaw(raw json.RawMessage) bool {
	if len(raw) == 0 {
		return false
	}
	var meta map[string]any
	if err := json.Unmarshal(raw, &meta); err != nil {
		return false
	}
	v, ok := meta["no_wake"].(bool)
	return ok && v
}

func parseBusMessageEnvelope(raw json.RawMessage) (*busMessageEnvelope, bool) {
	if len(raw) == 0 {
		return nil, false
	}
	var wrapper struct {
		Envelope *busMessageEnvelope `json:"envelope"`
	}
	if err := json.Unmarshal(raw, &wrapper); err != nil || wrapper.Envelope == nil {
		return nil, false
	}
	return wrapper.Envelope, true
}

func mergeAuthoritativeBusMeta(callerMeta json.RawMessage, env busMessageEnvelope, claimCheck map[string]any, extra map[string]any) json.RawMessage {
	obj := map[string]any{}
	if len(callerMeta) > 0 {
		_ = json.Unmarshal(callerMeta, &obj)
	}
	if obj == nil {
		obj = map[string]any{}
	}
	for k, v := range extra {
		obj[k] = v
	}
	if len(claimCheck) > 0 {
		obj["claim_check"] = claimCheck
	}
	// Unconditionally overwrite "envelope" so callers can NEVER forge sender identity, project, role, tier, or hop count.
	obj["envelope"] = env
	raw, err := json.Marshal(obj)
	if err != nil {
		return json.RawMessage("{}")
	}
	return raw
}

func (s *Server) resolveBusProjectName(ctx context.Context, projectID string) string {
	switch projectID {
	case protocol.PAProjectID:
		return "Hebi8"
	case protocol.ScratchProjectID:
		return "Chat"
	}
	if proj, err := s.store.GetProject(ctx, projectID); err == nil && strings.TrimSpace(proj.DisplayName) != "" {
		return strings.TrimSpace(proj.DisplayName)
	}
	return projectID
}

func (s *Server) buildAuthoritativeTaskEnvelope(ctx context.Context, task protocol.TaskSummary, incrementHop bool) busMessageEnvelope {
	tier := "top_session"
	switch {
	case strings.TrimSpace(task.ParentTaskID) != "":
		tier = "leaf_worker"
	case task.ProjectID == protocol.PAProjectID:
		tier = "hebi8"
	}
	hop := 0
	traceID := ""
	if bctx, err := s.store.GetTaskBusContext(ctx, task.TaskID); err == nil {
		hop = bctx.AutoHopCount
		traceID = strings.TrimSpace(bctx.TraceID)
	}
	if incrementHop {
		hop++
	}
	if traceID == "" {
		traceID = ulid.Make().String()
	}
	title := strings.TrimSpace(task.Title)
	if title == "" {
		title = strings.TrimSpace(strings.Split(task.Goal, "\n")[0])
	}
	return busMessageEnvelope{
		ProjectID:        task.ProjectID,
		ProjectName:      s.resolveBusProjectName(ctx, task.ProjectID),
		SenderTaskID:     task.TaskID,
		SenderTitle:      title,
		SenderRole:       strings.TrimSpace(task.DelegatedRole),
		ParentTaskID:     strings.TrimSpace(task.ParentTaskID),
		Tier:             tier,
		Tags:             task.Tags,
		LatestDeliveryID: strings.TrimSpace(task.LatestDeliveryID),
		TraceID:          traceID,
		AutoHopCount:     hop,
	}
}

func (s *Server) buildAuthoritativeActorEnvelope(actorKind protocol.ActorKind) busMessageEnvelope {
	tier := "human"
	switch actorKind {
	case protocol.ActorPA:
		tier = "hebi8"
	case protocol.ActorSystem, protocol.ActorRunner:
		tier = "system"
	case protocol.ActorAgent:
		tier = "top_session"
	}
	return busMessageEnvelope{
		Tier:         tier,
		TraceID:      ulid.Make().String(),
		AutoHopCount: 0,
	}
}

func formatBusSenderLabel(fromMailboxID string, raw json.RawMessage) string {
	base := strings.TrimSpace(fromMailboxID)
	if base == "" {
		base = "unknown"
	}
	env, ok := parseBusMessageEnvelope(raw)
	if !ok {
		return base
	}
	var headParts []string
	projLabel := strings.TrimSpace(env.ProjectName)
	if projLabel == "" {
		projLabel = strings.TrimSpace(env.ProjectID)
	}
	if projLabel == "" && env.Tier != "" {
		projLabel = env.Tier
	}
	if projLabel != "" {
		headParts = append(headParts, projLabel)
	}
	if role := strings.TrimSpace(env.SenderRole); role != "" {
		headParts = append(headParts, "role="+role)
	} else if env.Tier == "leaf_worker" {
		headParts = append(headParts, "worker")
	}
	ctxText := strings.Join(headParts, " / ")
	if title := strings.TrimSpace(env.SenderTitle); title != "" {
		shortTitle := truncateBusPreview(title, 48)
		if ctxText != "" {
			ctxText += fmt.Sprintf(" · %q", shortTitle)
		} else {
			ctxText = fmt.Sprintf("%q", shortTitle)
		}
	}
	if ctxText == "" {
		return base
	}
	return fmt.Sprintf("%s [%s]", base, ctxText)
}

func parseBusClaimCheckMap(raw json.RawMessage) map[string]any {
	if len(raw) == 0 {
		return nil
	}
	var wrapper struct {
		ClaimCheck map[string]any `json:"claim_check"`
	}
	if err := json.Unmarshal(raw, &wrapper); err != nil || len(wrapper.ClaimCheck) == 0 {
		return nil
	}
	return wrapper.ClaimCheck
}

func formatBusClaimCheckPointer(raw json.RawMessage) string {
	cc := parseBusClaimCheckMap(raw)
	var parts []string
	if cc != nil {
		for _, k := range []string{"delivery_id", "blob_sha256", "artifact_path", "ref", "uri", "attempt_ref"} {
			if v, ok := cc[k].(string); ok && strings.TrimSpace(v) != "" {
				parts = append(parts, k+"="+strings.TrimSpace(v))
			}
		}
	}
	if len(parts) == 0 {
		if env, ok := parseBusMessageEnvelope(raw); ok && env.SenderTaskID != "" {
			if env.LatestDeliveryID != "" {
				parts = append(parts, "delivery_id="+env.LatestDeliveryID)
			}
			parts = append(parts, "task=orbit://task/"+env.SenderTaskID)
		}
	}
	return strings.Join(parts, ", ")
}

func formatExplicitClaimCheckHint(raw json.RawMessage) string {
	cc := parseBusClaimCheckMap(raw)
	if cc == nil {
		return ""
	}
	var parts []string
	for _, k := range []string{"delivery_id", "blob_sha256", "artifact_path", "ref", "uri"} {
		if v, ok := cc[k].(string); ok && strings.TrimSpace(v) != "" {
			parts = append(parts, k+"="+strings.TrimSpace(v))
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return "Claim Check: " + strings.Join(parts, ", ")
}

func formatWorkspacePresenceLine(p protocol.WorkspacePresence) string {
	if p.Status == "" || p.Status == protocol.WorkspacePresenceOnline {
		return ""
	}
	if note := strings.TrimSpace(p.Note); note != "" {
		return fmt.Sprintf("[Owner Presence: %s — %s]", p.Status, note)
	}
	return fmt.Sprintf("[Owner Presence: %s]", p.Status)
}
