package hub

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/oklog/ulid/v2"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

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

func isDelegationBatchFlushMetaRaw(raw json.RawMessage) bool {
	if len(raw) == 0 {
		return false
	}
	var doc struct {
		DelegationBatchFlush bool `json:"delegation_batch_flush"`
	}
	return json.Unmarshal(raw, &doc) == nil && doc.DelegationBatchFlush
}

func isDelegationBatchedMetaRaw(raw json.RawMessage) bool {
	if len(raw) == 0 {
		return false
	}
	var doc struct {
		DelegationBatched bool `json:"delegation_batched"`
	}
	return json.Unmarshal(raw, &doc) == nil && doc.DelegationBatched
}

func hasSuppressedByWakeGateMetaRaw(raw json.RawMessage) bool {
	if len(raw) == 0 {
		return false
	}
	var doc struct {
		SuppressedByWakeGate string `json:"suppressed_by_wake_gate"`
	}
	return json.Unmarshal(raw, &doc) == nil && strings.TrimSpace(doc.SuppressedByWakeGate) != ""
}

func isDelegationReceiptMessage(m busDirectMessage, excludeIdempKey string) bool {
	if excludeIdempKey != "" && strings.TrimSpace(m.IdempotencyKey) == excludeIdempKey {
		return false
	}
	if hasSuppressedByWakeGateMetaRaw(m.Meta) {
		return false
	}
	if strings.HasPrefix(strings.TrimSpace(m.IdempotencyKey), "delegation_edge:") {
		return true
	}
	if len(m.Meta) == 0 {
		return false
	}
	var doc struct {
		DelegatedTaskID string `json:"delegated_task_id"`
	}
	return json.Unmarshal(m.Meta, &doc) == nil && strings.TrimSpace(doc.DelegatedTaskID) != ""
}

func stripNoWakeFromMetaRaw(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 {
		return raw
	}
	var obj map[string]any
	if json.Unmarshal(raw, &obj) != nil || obj == nil {
		return raw
	}
	delete(obj, "no_wake")
	out, err := json.Marshal(obj)
	if err != nil {
		return raw
	}
	return out
}

type unconsumedMailboxScan struct {
	delegations      []busDirectMessage
	batched          []busDirectMessage
	wakeableUnreadID map[string]bool
}

func (s *Server) scanUnconsumedMailboxMessages(ctx context.Context, toTaskID, excludeIdempKey string) (unconsumedMailboxScan, error) {
	var res unconsumedMailboxScan
	if s.bus == nil || !s.bus.Enabled() {
		return res, nil
	}
	mb := taskMailboxID(toTaskID)
	var afterSeq int64
	var rawMsgs []busDirectMessage
	const pageSize = 100
	for {
		peek, err := s.bus.PeekUnreadMessagesAfter(ctx, mb, pageSize, afterSeq)
		if err != nil {
			errLower := strings.ToLower(err.Error())
			if strings.Contains(errLower, "not_found") || strings.Contains(errLower, "not found") || strings.Contains(errLower, "(404)") || strings.Contains(errLower, "status 404") {
				return res, nil
			}
			return res, err
		}
		if len(peek.Messages) == 0 {
			break
		}
		for _, m := range peek.Messages {
			if extractPendingInputIDFromMeta(m.Meta) != "" {
				continue
			}
			rawMsgs = append(rawMsgs, m)
		}
		nextAfter := peek.Messages[len(peek.Messages)-1].MsgSeq
		if nextAfter <= afterSeq {
			break
		}
		afterSeq = nextAfter
	}
	if len(rawMsgs) == 0 {
		return res, nil
	}
	candIDs := make([]string, 0, len(rawMsgs))
	for _, m := range rawMsgs {
		candIDs = append(candIDs, m.MsgID)
	}
	delivered, _ := s.store.FindBusWakeDeliveredMsgIDs(ctx, toTaskID, candIDs)
	injected, _ := s.store.FindBusInjectedMsgAckModes(ctx, toTaskID, candIDs)
	for _, m := range rawMsgs {
		if delivered[m.MsgID] || injected[m.MsgID] == "ack" {
			continue
		}
		if isDelegationReceiptMessage(m, excludeIdempKey) {
			res.delegations = append(res.delegations, m)
		}
		if isDelegationBatchedMetaRaw(m.Meta) {
			res.batched = append(res.batched, m)
			continue
		}
		if !isNoWakeMetaRaw(m.Meta) && injected[m.MsgID] != "suppress_wake" {
			if res.wakeableUnreadID == nil {
				res.wakeableUnreadID = map[string]bool{}
			}
			res.wakeableUnreadID[m.MsgID] = true
		}
	}
	return res, nil
}

func (s *Server) peekUnconsumedDelegationMessages(ctx context.Context, toTaskID string, excludeIdempKey string, batchedOnly bool) ([]busDirectMessage, error) {
	scan, err := s.scanUnconsumedMailboxMessages(ctx, toTaskID, excludeIdempKey)
	if err != nil {
		return nil, err
	}
	if batchedOnly {
		return scan.batched, nil
	}
	return scan.delegations, nil
}

func (s *Server) hasGuaranteedHebi8Wakeup(ctx context.Context, hebi8Task protocol.TaskSummary, wakeableUnreadID map[string]bool) (bool, error) {
	if s.bus == nil || !s.bus.Enabled() {
		return false, nil
	}
	q := url.Values{}
	q.Set("host_id", busOrbitHostID)
	q.Set("mailbox_id", taskMailboxID(hebi8Task.TaskID))
	q.Set("state", "pending,leased,failed")
	q.Set("limit", "200")
	var out struct {
		Tickets []busWakeTicket `json:"tickets"`
	}
	if err := s.bus.doJSON(ctx, nil, http.MethodGet, "/v1/wake/list?"+q.Encode(), nil, &out); err != nil {
		return false, err
	}
	failedMsgIDs := map[string]bool{}
	for _, tk := range out.Tickets {
		if tk.State == "pending" || tk.State == "leased" {
			return true, nil
		}
		if tk.State == "failed" {
			for _, mid := range tk.MsgIDs {
				failedMsgIDs[mid] = true
			}
		}
	}
	if strings.TrimSpace(hebi8Task.ActiveAttemptID) != "" {
		for mid := range wakeableUnreadID {
			if !failedMsgIDs[mid] {
				return true, nil
			}
		}
	}
	return false, nil
}

func (b *BusBridge) mergeBatchedDelegationReceiptsForWake(
	ctx context.Context,
	taskID, mailboxID string,
	allowedMsgs []busDirectMessage,
	cleanupMsgIDs []string,
	msgByID map[string]busDirectMessage,
) ([]busDirectMessage, []string, map[string]bool) {
	buffered, err := b.server.peekUnconsumedDelegationMessages(ctx, taskID, "", true)
	if err != nil {
		return allowedMsgs, cleanupMsgIDs, nil
	}
	if len(buffered) == 0 {
		// Drop any synthetic delegation_batch_flush notice when zero buffered receipts remain
		// so Hebi8 never wakes for an empty flush after already consuming the real receipts.
		filtered := make([]busDirectMessage, 0, len(allowedMsgs))
		for _, m := range allowedMsgs {
			if isDelegationBatchFlushMetaRaw(m.Meta) {
				cleanupMsgIDs = append(cleanupMsgIDs, m.MsgID)
				delete(msgByID, m.MsgID)
				continue
			}
			filtered = append(filtered, m)
		}
		return filtered, cleanupMsgIDs, nil
	}
	batchedSet := make(map[string]bool, len(buffered))
	merged := append([]busDirectMessage(nil), allowedMsgs...)
	added := false
	for _, bm := range buffered {
		if _, already := msgByID[bm.MsgID]; already {
			continue
		}
		bmCopy := bm
		bmCopy.Meta = stripNoWakeFromMetaRaw(bm.Meta)
		merged = append(merged, bmCopy)
		msgByID[bmCopy.MsgID] = bmCopy
		batchedSet[bmCopy.MsgID] = true
		added = true
	}
	if !added {
		return allowedMsgs, cleanupMsgIDs, nil
	}
	slices.SortFunc(merged, func(a, c busDirectMessage) int {
		return cmp.Or(cmp.Compare(a.MsgSeq, c.MsgSeq), cmp.Compare(a.MsgID, c.MsgID))
	})
	return merged, cleanupMsgIDs, batchedSet
}

// ackIncludedBatchedMessages marks included delegation_batched receipts read in busd and reports
// whether any batched receipts in batchedSet were excluded (e.g. by the 8000-rune wake budget).
func (b *BusBridge) ackIncludedBatchedMessages(ctx context.Context, mailboxID string, includedMsgIDs []string, batchedSet map[string]bool) bool {
	if len(batchedSet) == 0 {
		return false
	}
	included := make(map[string]struct{}, len(includedMsgIDs))
	toAck := make([]string, 0, len(batchedSet))
	for _, id := range includedMsgIDs {
		if batchedSet[id] {
			if _, dup := included[id]; !dup {
				included[id] = struct{}{}
				toAck = append(toAck, id)
			}
		}
	}
	if len(toAck) > 0 {
		_, _ = b.AckMessages(ctx, mailboxID, toAck, nil)
	}
	return len(included) < len(batchedSet)
}

// maybeFlushBatchedDelegationsForHebi8 wakes Hebi8 cleanly when zero active/undelivered
// watched delegations remain while buffered delegation_batched receipts are waiting unread
// and no wakeable message is already queued in Hebi8's mailbox.
func (s *Server) maybeFlushBatchedDelegationsForHebi8(ctx context.Context) {
	if s.bus == nil || !s.bus.Enabled() {
		return
	}
	hebi8TaskID, err := s.store.GetHebi8MainTaskID(ctx)
	if err != nil || hebi8TaskID == "" {
		return
	}
	s.delegationBatchMu.Lock()
	defer s.delegationBatchMu.Unlock()

	pending, err := s.store.CountOtherPendingDelegationEdges(ctx, hebi8TaskID, "")
	if err != nil || pending > 0 {
		return
	}
	hebi8Task, err := s.store.GetTask(ctx, hebi8TaskID)
	if err != nil || hebi8Task.ArchivedAt != nil || hebi8Task.State == protocol.TaskStateCancelled {
		return
	}
	scan, err := s.scanUnconsumedMailboxMessages(ctx, hebi8TaskID, "")
	if err != nil || len(scan.batched) == 0 {
		return
	}
	if guaranteed, wErr := s.hasGuaranteedHebi8Wakeup(ctx, hebi8Task, scan.wakeableUnreadID); wErr != nil || guaranteed {
		return
	}
	batched := scan.batched
	ids := make([]string, 0, len(batched))
	for _, m := range batched {
		ids = append(ids, m.MsgID)
	}
	slices.Sort(ids)
	sum := sha256.Sum256([]byte(strings.Join(ids, ",")))
	idempKey := "delegation_batch_flush:" + hex.EncodeToString(sum[:8])

	env := s.buildAuthoritativeActorEnvelope(protocol.ActorSystem)
	env.AutoHopCount = 1
	env.TraceID = ulid.Make().String()
	metaRaw := mergeAuthoritativeBusMeta(nil, env, nil, map[string]any{
		"delegation_batch_flush": true,
		"batched_count":          len(batched),
	})
	if err := s.bus.SyncTaskFromStoreErr(ctx, hebi8TaskID); err != nil {
		log.Printf("hub dag: sync hebi8 %s for delegation batch flush failed: %v", hebi8TaskID, err)
		return
	}
	if _, err := s.bus.Say(ctx, busSayRequest{
		ToMailboxID:    taskMailboxID(hebi8TaskID),
		FromMailboxID:  "system:delegation_batch",
		Priority:       "normal",
		NoWake:         false,
		Body:           fmt.Sprintf("[Orbit 委派批次收口] 其余活跃监控任务已结束或取消，合并投递 %d 条已缓存的委派完工回执。", len(batched)),
		Meta:           metaRaw,
		IdempotencyKey: idempKey,
	}); err != nil {
		log.Printf("hub dag: flush batched delegations to %s failed: %v", hebi8TaskID, err)
	}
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

	// One-shot delegation completion edge MUST NOT inherit fromTask's internal child/ReviewGate hop count.
	env := s.buildAuthoritativeTaskEnvelope(ctx, fromTask, false)
	env.AutoHopCount = 1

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

	isHebi8Target := toTask.ProjectID == protocol.PAProjectID
	if isHebi8Target {
		inboxSummary := summary
		if termState != protocol.AttemptSucceeded || fromTask.State == protocol.TaskStateFailed {
			if resCtx.ErrorDetail != "" {
				inboxSummary = fmt.Sprintf("执行失败: %s", resCtx.ErrorDetail)
				if termState == protocol.AttemptNeedsVerification {
					inboxSummary = fmt.Sprintf("待核对现场: %s", resCtx.ErrorDetail)
				} else if termState == protocol.AttemptCancelled {
					inboxSummary = fmt.Sprintf("已取消: %s", resCtx.ErrorDetail)
				}
			}
		} else if inboxSummary == "" && dlvID != "" {
			inboxSummary = fmt.Sprintf("已完成并发布交付 %s", dlvID)
		}
		if ev, iErr := s.store.RecordWatchedDelegationInboxItem(ctx, fromTask.TaskID, edge.EdgeID, termState, inboxSummary); iErr != nil {
			log.Printf("hub dag: RecordWatchedDelegationInboxItem(%s) failed: %v", fromTask.TaskID, iErr)
		} else if ev != nil {
			s.broker.Broadcast(*ev)
		}
	}

	suppressWake := false
	suppressedByGate := false
	priority := "normal"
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
	isAbnormal := termState != protocol.AttemptSucceeded || fromTask.State == protocol.TaskStateFailed
	if isHebi8Target && isAbnormal && (termState == protocol.AttemptFailed || termState == protocol.AttemptExpired || fromTask.State == protocol.TaskStateFailed) {
		priority = "urgent"
	}
	if !isAbnormal {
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
			suppressedByGate = true
			extraMeta["no_wake"] = true
			extraMeta["suppressed_by_wake_gate"] = gateID
		}
	}

	idempKey := "delegation_edge:" + edge.EdgeID
	useBatchLock := isHebi8Target && !isAbnormal && !suppressedByGate
	if useBatchLock {
		s.delegationBatchMu.Lock()
		threshold := protocol.DefaultCompanionWakeBatchThreshold
		if compSettings, cErr := s.store.GetCompanionSettings(ctx); cErr == nil && compSettings.WakeBatchThreshold > 0 {
			threshold = compSettings.WakeBatchThreshold
		}
		if threshold > 1 {
			unreadMsgs, pErr := s.peekUnconsumedDelegationMessages(ctx, toTask.TaskID, idempKey, false)
			if pErr != nil {
				s.delegationBatchMu.Unlock()
				log.Printf("hub dag: peek unread delegation receipts for %s failed: %v", toTask.TaskID, pErr)
				return
			}
			otherPending, oErr := s.store.CountOtherPendingDelegationEdges(ctx, toTask.TaskID, edge.EdgeID)
			if oErr != nil {
				s.delegationBatchMu.Unlock()
				log.Printf("hub dag: CountOtherPendingDelegationEdges(%s) failed: %v", toTask.TaskID, oErr)
				return
			}
			batchCount := len(unreadMsgs) + 1
			if batchCount < threshold && otherPending > 0 {
				suppressWake = true
				extraMeta["no_wake"] = true
				extraMeta["delegation_batched"] = true
			}
		}
	}
	releaseBatchLock := func() {
		if useBatchLock {
			s.delegationBatchMu.Unlock()
			useBatchLock = false
		}
	}
	defer releaseBatchLock()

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
		Priority:       priority,
		NoWake:         suppressWake,
		Body:           body.String(),
		Meta:           metaRaw,
		IdempotencyKey: idempKey,
	}); err != nil {
		log.Printf("hub dag: delegation wakeup %s -> %s failed: %v", edge.FromTaskID, edge.ToTaskID, err)
		return
	}
	_ = s.store.MarkWakeupEdgeBusDelivered(ctx, edge.EdgeID)
	releaseBatchLock()

	if isHebi8Target && suppressedByGate {
		s.maybeFlushBatchedDelegationsForHebi8(ctx)
	}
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
