package hub

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/oklog/ulid/v2"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

// --- WakeClaimLoop ---

func (b *BusBridge) runWakeClaimLoop(ctx context.Context) {
	leaseOwner := "orbit-hub:" + ulid.Make().String()
	backoff := 200 * time.Millisecond

	for {
		if ctx.Err() != nil {
			return
		}
		if b.server.fenced.Load() {
			select {
			case <-ctx.Done():
				return
			case <-time.After(200 * time.Millisecond):
			}
			continue
		}
		resp, err := b.ClaimWake(ctx, busClaimWakeRequest{
			HostID:     busOrbitHostID,
			LeaseOwner: leaseOwner,
			Limit:      10,
			LeaseMs:    busClaimLeaseMs,
			WaitMs:     busClaimWaitMs,
		})
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(backoff):
			}
			backoff *= 2
			if backoff > 5*time.Second {
				backoff = 5 * time.Second
			}
			continue
		}
		backoff = 200 * time.Millisecond
		for _, tk := range resp.Tickets {
			for b.server.fenced.Load() {
				select {
				case <-ctx.Done():
					return
				case <-time.After(200 * time.Millisecond):
				}
			}
			if ctx.Err() != nil {
				return
			}
			b.processWakeTicket(ctx, leaseOwner, tk)
		}
	}
}

func (b *BusBridge) nackWakeWithAlert(ctx context.Context, taskID string, tk busWakeTicket, leaseOwner, errMsg string, retryAfterMs int64) {
	nacked, nErr := b.NackWake(ctx, tk.TicketID, leaseOwner, tk.LeaseSeq, errMsg, retryAfterMs)
	if nErr != nil {
		return
	}
	if nacked.State == "failed" {
		alertTitle := "唤醒消息进入死信队列"
		alertSummary := fmt.Sprintf(
			"唤醒票 %s（原因=%s，重试 %d 次失败）已隔离为死信（failed），后续消息已自动解除队头阻塞。最后错误：%s",
			tk.TicketID, tk.Reason, nacked.Attempts, strings.TrimSpace(nacked.LastError),
		)
		if ev, aErr := b.server.store.RecordTaskBusAlert(ctx, taskID, "dlq:"+tk.TicketID, alertTitle, alertSummary, map[string]any{
			"reason":    "wake_ticket_dead_letter",
			"ticketId":  tk.TicketID,
			"mailboxId": tk.MailboxID,
			"attempts":  nacked.Attempts,
			"msgIds":    tk.MsgIDs,
			"lastError": nacked.LastError,
		}); aErr == nil && ev.Seq > 0 {
			b.server.broker.Broadcast(ev)
			b.server.mirrorHebi8ParticipatedEventsToBus(ctx, []protocol.EventRecord{ev})
		}
	}
}

func (b *BusBridge) processWakeTicket(ctx context.Context, leaseOwner string, tk busWakeTicket) {
	if !b.server.enterWrite() {
		return
	}
	defer b.server.writeGate.RUnlock()

	if projectID, isSpawn := parseSpawnMailboxID(tk.MailboxID); isSpawn {
		b.processSpawnWakeTicket(ctx, leaseOwner, tk, projectID)
		return
	}

	taskID, ok := parseTaskMailboxID(tk.MailboxID)
	if !ok {
		_ = b.AckWake(ctx, tk.TicketID, leaseOwner, tk.LeaseSeq, false)
		return
	}

	// Serialize WakeClaimLoop delivery with bus_read on the same task mailbox so a direct
	// message can never be both inspected/delivered by WakeClaimLoop and consumed by bus_read.
	unlockMailbox := b.lockTaskMailbox(taskID)
	defer unlockMailbox()

	// Crash-recovery idempotency guard: if this ticket was already durably committed to Orbit Store
	// before a prior crash (prior to AckWake), replay the exact saved consumed subset without double delivery.
	if receipt, delivered, dErr := b.server.store.GetBusWakeReceipt(ctx, tk.TicketID); dErr != nil {
		b.nackWakeWithAlert(ctx, taskID, tk, leaseOwner, dErr.Error(), 3000)
		return
	} else if delivered {
		if receipt.HasExplicitSet {
			_ = b.AckWakeSubset(ctx, tk.TicketID, leaseOwner, tk.LeaseSeq, receipt.ConsumedMsgIDs, receipt.ConsumedFeedSeqs, receipt.RequeueRemaining)
			if len(receipt.ConsumedMsgIDs) > 0 {
				_, _ = b.AckMessages(ctx, tk.MailboxID, receipt.ConsumedMsgIDs, nil)
			}
		} else {
			_ = b.AckWake(ctx, tk.TicketID, leaseOwner, tk.LeaseSeq, true)
		}
		return
	}

	task, err := b.server.store.GetTask(ctx, taskID)
	if errors.Is(err, store.ErrNotFound) {
		b.SyncTaskFromStore(ctx, taskID)
		_ = b.AckWake(ctx, tk.TicketID, leaseOwner, tk.LeaseSeq, false)
		return
	}
	if err != nil {
		b.nackWakeWithAlert(ctx, taskID, tk, leaseOwner, err.Error(), 5000)
		return
	}
	if task.ArchivedAt != nil || task.State == protocol.TaskStateCancelled {
		b.SyncTaskFromStore(ctx, taskID)
		_ = b.AckWake(ctx, tk.TicketID, leaseOwner, tk.LeaseSeq, false)
		return
	}

	// Strictly read-only per-ticket inspection (zero state mutation on busd!).
	inspected, iErr := b.InspectWake(ctx, tk.TicketID, leaseOwner, tk.LeaseSeq)
	if iErr != nil {
		var apiErr *busAPIError
		if errors.As(iErr, &apiErr) && (apiErr.StatusCode == http.StatusConflict || apiErr.StatusCode == http.StatusNotFound) {
			return
		}
		b.nackWakeWithAlert(ctx, taskID, tk, leaseOwner, iErr.Error(), 3000)
		return
	}

	if len(inspected.FeedItems) > 0 {
		filtered := inspected.FeedItems[:0]
		for _, item := range inspected.FeedItems {
			if item.TopicID != busHebi8InboxTopicID {
				filtered = append(filtered, item)
			}
		}
		inspected.FeedItems = filtered
	}

	// Classify ticket messages:
	// - terminal pending_input:* mirrors -> cleanupMsgIDs (mark read on ack)
	// - non-terminal pending_input:* mirrors / already no_wake messages -> skip without consuming
	// - Hop-TTL >= maxAutoWakeHops -> blockedMsgs (suppress_wake=true while keeping state='unread')
	// - remaining direct messages -> allowedMsgs
	ticketMsgIDs := make([]string, 0, len(inspected.Messages))
	for _, m := range inspected.Messages {
		if extractPendingInputIDFromMeta(m.Meta) == "" {
			ticketMsgIDs = append(ticketMsgIDs, m.MsgID)
		}
	}
	injectedAckModes, _ := b.server.store.FindBusInjectedMsgAckModes(ctx, taskID, ticketMsgIDs)

	allowedMsgs := make([]busDirectMessage, 0, len(inspected.Messages))
	blockedMsgs := make([]busDirectMessage, 0)
	cleanupMsgIDs := make([]string, 0)
	msgByID := make(map[string]busDirectMessage, len(inspected.Messages))
	for _, m := range inspected.Messages {
		if pendingID := extractPendingInputIDFromMeta(m.Meta); pendingID != "" {
			if _, terminal, _, pErr := b.server.store.InspectPendingInputForHook(ctx, taskID, pendingID, ""); pErr == nil && terminal {
				cleanupMsgIDs = append(cleanupMsgIDs, m.MsgID)
			}
			continue
		}
		if injectedAckModes[m.MsgID] == "ack" {
			cleanupMsgIDs = append(cleanupMsgIDs, m.MsgID)
			continue
		}
		if injectedAckModes[m.MsgID] == "suppress_wake" || isNoWakeMetaRaw(m.Meta) {
			continue
		}
		env, hasEnv := parseBusMessageEnvelope(m.Meta)
		if hasEnv && env.AutoHopCount >= maxAutoWakeHops {
			blockedMsgs = append(blockedMsgs, m)
			continue
		}
		allowedMsgs = append(allowedMsgs, m)
		msgByID[m.MsgID] = m
	}
	if len(blockedMsgs) > 0 {
		senders := make([]string, 0, len(blockedMsgs))
		blockedIDs := make([]string, 0, len(blockedMsgs))
		blockedTrace := ""
		maxBlockedHop := maxAutoWakeHops
		for _, bm := range blockedMsgs {
			senders = append(senders, formatBusSenderLabel(bm.FromMailboxID, bm.Meta))
			blockedIDs = append(blockedIDs, bm.MsgID)
			if env, ok := parseBusMessageEnvelope(bm.Meta); ok {
				if env.AutoHopCount > maxBlockedHop {
					maxBlockedHop = env.AutoHopCount
				}
				if blockedTrace == "" && env.TraceID != "" {
					blockedTrace = env.TraceID
				}
			}
		}
		alertTitle := "自动唤醒跳数熔断（Hop-TTL）"
		alertSummary := fmt.Sprintf(
			"已拦截自动唤醒（auto_hop_count=%d >= 上限 %d，trace=%s），来源：%s。请人工介入核查或发送消息重置链路。",
			maxBlockedHop, maxAutoWakeHops, blockedTrace, strings.Join(senders, "; "),
		)
		if ev, aErr := b.server.store.RecordTaskBusAlert(ctx, taskID, "hop:"+taskID+":"+blockedMsgs[0].MsgID, alertTitle, alertSummary, map[string]any{
			"reason":       "hop_ttl_circuit_breaker",
			"ticketId":     tk.TicketID,
			"autoHopCount": maxBlockedHop,
			"maxHops":      maxAutoWakeHops,
			"traceId":      blockedTrace,
			"msgIds":       blockedIDs,
			"senders":      senders,
		}); aErr == nil && ev.Seq > 0 {
			b.server.broker.Broadcast(ev)
			b.server.mirrorHebi8ParticipatedEventsToBus(ctx, []protocol.EventRecord{ev})
		}
		// Mark blocked messages no_wake=true while keeping state='unread' so humans or manual
		// bus_read can inspect them, yet subsequent running->idle never re-tickets them in a loop.
		if _, sErr := b.SuppressMessagesWake(ctx, tk.MailboxID, blockedIDs); sErr != nil {
			b.nackWakeWithAlert(ctx, taskID, tk, leaseOwner, sErr.Error(), 3000)
			return
		}
		if len(allowedMsgs) == 0 && len(inspected.FeedItems) == 0 {
			// Physically block wakeup without calling followupTaskWithTrigger; only ack terminal pending_input cleanup IDs.
			_ = b.AckWakeSubset(ctx, tk.TicketID, leaseOwner, tk.LeaseSeq, cleanupMsgIDs, nil, false)
			return
		}
	}
	var batchedMsgSet map[string]bool
	if len(allowedMsgs) > 0 || len(inspected.FeedItems) > 0 {
		allowedMsgs, cleanupMsgIDs, batchedMsgSet = b.mergeBatchedDelegationReceiptsForWake(ctx, taskID, tk.MailboxID, allowedMsgs, cleanupMsgIDs, msgByID)
	}
	inspected.Messages = allowedMsgs

	built := b.buildWakePromptReadOnly(tk, inspected)
	if !built.HasContent {
		// All items referenced by this ticket require no wake; only mark terminal pending_input cleanup IDs read.
		_ = b.AckWakeSubset(ctx, tk.TicketID, leaseOwner, tk.LeaseSeq, cleanupMsgIDs, nil, false)
		return
	}

	// If an active attempt just started on this task while the wake ticket was in flight,
	// sync presence="running" and defer (defer_only=true, NEVER incrementing attempts or dead-lettering).
	if strings.TrimSpace(task.ActiveAttemptID) != "" {
		b.SyncTaskFromStore(ctx, taskID)
		_, _ = b.DeferWake(ctx, tk.TicketID, leaseOwner, tk.LeaseSeq, "task has active attempt", 3000)
		return
	}

	// Pre-check verification barrier before delivering; defer cleanly without burning DLQ attempts.
	if needsVerify, vErr := b.server.store.TaskNeedsVerification(ctx, taskID); vErr == nil && needsVerify {
		_, _ = b.DeferWake(ctx, tk.TicketID, leaseOwner, tk.LeaseSeq, "task requires verification before wakeup", 10000)
		return
	}

	// Compute Hop-TTL & trace lineage strictly from messages actually included in this prompt.
	maxAllowedHop := 0
	hasHumanMsg := false
	traceID := ""
	for _, mid := range built.IncludedMsgIDs {
		m, ok := msgByID[mid]
		if !ok {
			continue
		}
		if env, hasEnv := parseBusMessageEnvelope(m.Meta); hasEnv {
			if env.Tier == "human" || env.AutoHopCount == 0 {
				hasHumanMsg = true
			} else if env.AutoHopCount > maxAllowedHop {
				maxAllowedHop = env.AutoHopCount
			}
			if strings.TrimSpace(env.TraceID) != "" {
				traceID = strings.TrimSpace(env.TraceID)
			}
		}
	}
	nextHop := maxAllowedHop
	if hasHumanMsg {
		nextHop = 0
	}

	consumedMsgIDs := make([]string, 0, len(built.IncludedMsgIDs)+len(cleanupMsgIDs))
	seenConsumed := make(map[string]struct{}, len(built.IncludedMsgIDs)+len(cleanupMsgIDs))
	for _, id := range built.IncludedMsgIDs {
		if _, dup := seenConsumed[id]; !dup {
			seenConsumed[id] = struct{}{}
			consumedMsgIDs = append(consumedMsgIDs, id)
		}
	}
	for _, id := range cleanupMsgIDs {
		if _, dup := seenConsumed[id]; !dup {
			seenConsumed[id] = struct{}{}
			consumedMsgIDs = append(consumedMsgIDs, id)
		}
	}

	extraPayload := map[string]any{
		"busWakeTicketId":               tk.TicketID,
		"busWakeReason":                 tk.Reason,
		"busWakeAutoHopCount":           nextHop,
		"busWakeConsumedMsgIds":         consumedMsgIDs,
		"busWakeConsumedFeedSeqs":       built.IncludedFeedSeqs,
		"busWakeHasExplicitSet":         true,
		"busWakeRequeueRemaining":       built.HasOverflow,
		"busWakeRequireIdleUncancelled": true,
	}
	if traceID != "" {
		extraPayload["busWakeTraceId"] = traceID
	}
	triggerKind := protocol.TriggerFollowup
	if len(built.ChildResults) > 0 {
		extraPayload["childResults"] = built.ChildResults
		extraPayload["childResult"] = built.ChildResults[len(built.ChildResults)-1]
		if built.OnlyChildReceipts {
			triggerKind = protocol.TriggerChildResult
		}
	}

	_, _, status, code, fErr := b.server.followupTaskInternal(
		ctx,
		taskID,
		protocol.FollowupTaskRequest{
			Message: built.Prompt,
			Mode:    protocol.FollowupModeQueue,
		},
		followupTaskOptions{
			TriggerKind:  triggerKind,
			ActorKind:    protocol.ActorSystem,
			ActorID:      "bus:" + tk.Reason,
			PayloadExtra: extraPayload,
		},
	)
	if fErr != nil {
		if status == http.StatusNotFound || code == "ERR_TASK_NOT_FOUND" || code == "ERR_TASK_ARCHIVED" {
			b.SyncTaskFromStore(ctx, taskID)
			_ = b.AckWake(ctx, tk.TicketID, leaseOwner, tk.LeaseSeq, false)
			return
		}
		if code == "ERR_TASK_BUSY" {
			b.SyncTaskFromStore(ctx, taskID)
			_, _ = b.DeferWake(ctx, tk.TicketID, leaseOwner, tk.LeaseSeq, fErr.Error(), 3000)
			return
		}
		if code == "ERR_TASK_CANCELLED" {
			b.SyncTaskFromStore(ctx, taskID)
			_ = b.AckWakeSubset(ctx, tk.TicketID, leaseOwner, tk.LeaseSeq, cleanupMsgIDs, nil, false)
			return
		}
		if code == "ERR_VERIFICATION_REQUIRED" {
			_, _ = b.DeferWake(ctx, tk.TicketID, leaseOwner, tk.LeaseSeq, fErr.Error(), 10000)
			return
		}
		// Direct messages remain unread and feed cursors/consumed items remain untouched on NackWake!
		b.nackWakeWithAlert(ctx, taskID, tk, leaseOwner, fErr.Error(), 5000)
		return
	}

	// Only AFTER followupTaskWithTrigger has durably committed to Orbit Store:
	// atomically ack the ticket AND consume ONLY the exact subset included in this prompt
	// (plus terminal pending_input cleanup IDs), requeuing any 8000-rune overflow tail cleanly.
	_ = b.AckWakeSubset(ctx, tk.TicketID, leaseOwner, tk.LeaseSeq, consumedMsgIDs, built.IncludedFeedSeqs, built.HasOverflow)
	b.ackIncludedBatchedMessages(ctx, tk.MailboxID, built.IncludedMsgIDs, batchedMsgSet)
}

type spawnMailboxConfig struct {
	Title              string
	Goal               string
	Adapter            protocol.Adapter
	Config             map[string]string
	MachineID          string
	PartID             string
	LocationID         string
	RequiredCapability string
	UseWorktree        *bool
	Tags               []string
	DelegatedByTaskID  string
	NotifyUpstream     bool
}

func extractSpawnConfigFromMeta(raw json.RawMessage) spawnMailboxConfig {
	cfg := spawnMailboxConfig{Config: map[string]string{}}
	if len(raw) == 0 {
		return cfg
	}
	var root map[string]any
	if err := json.Unmarshal(raw, &root); err != nil || root == nil {
		return cfg
	}
	applyMap := func(m map[string]any) {
		if m == nil {
			return
		}
		str := func(keys ...string) string {
			for _, k := range keys {
				if v, ok := m[k].(string); ok && strings.TrimSpace(v) != "" {
					return strings.TrimSpace(v)
				}
			}
			return ""
		}
		if v := str("title"); v != "" {
			cfg.Title = v
		}
		if v := str("goal"); v != "" {
			cfg.Goal = v
		}
		if v := str("adapter"); v != "" {
			cfg.Adapter = protocol.Adapter(v)
		}
		if v := str("model"); v != "" {
			cfg.Config["model"] = v
		}
		if v := str("effort", "thought_level", "thoughtLevel"); v != "" {
			cfg.Config["thought_level"] = v
		}
		if v := str("mode"); v != "" {
			cfg.Config["mode"] = v
		}
		if cm, ok := m["config"].(map[string]any); ok {
			for k, val := range cm {
				if s, ok := val.(string); ok && strings.TrimSpace(s) != "" {
					cfg.Config[k] = strings.TrimSpace(s)
				}
			}
		}
		if v := str("machine_id", "machineId"); v != "" {
			cfg.MachineID = v
		}
		if v := str("part_id", "partId"); v != "" {
			cfg.PartID = v
		}
		if v := str("location_id", "locationId"); v != "" {
			cfg.LocationID = v
		}
		if v := str("required_capability", "requiredCapability"); v != "" {
			cfg.RequiredCapability = v
		}
		for _, k := range []string{"use_worktree", "useWorktree"} {
			if b, ok := m[k].(bool); ok {
				v := b
				cfg.UseWorktree = &v
			}
		}
		if rawTags, ok := m["tags"].([]any); ok {
			tags := make([]string, 0, len(rawTags))
			for _, item := range rawTags {
				if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
					tags = append(tags, strings.TrimSpace(s))
				}
			}
			if len(tags) > 0 {
				cfg.Tags = tags
			}
		}
		if v := str("delegated_by_task_id", "delegatedByTaskId"); v != "" {
			cfg.DelegatedByTaskID = v
		}
		for _, k := range []string{"notify_upstream", "notifyUpstream"} {
			if b, ok := m[k].(bool); ok {
				cfg.NotifyUpstream = b
			}
		}
	}
	applyMap(root)
	if nested, ok := root["spawn"].(map[string]any); ok {
		applyMap(nested)
	}
	return cfg
}

func truncateUTF8Bytes(s string, maxBytes int) string {
	s = strings.TrimSpace(s)
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	b := []byte(s[:maxBytes])
	for len(b) > 0 && !utf8.Valid(b) {
		b = b[:len(b)-1]
	}
	return string(b)
}

func isPermanentSpawnTaskError(status int, code string) bool {
	if status == http.StatusForbidden || status == http.StatusNotFound || status == http.StatusBadRequest {
		return true
	}
	switch code {
	case "ERR_DEPLOY_FORBIDDEN", "ERR_PROJECT_NOT_FOUND", "ERR_INVALID_ADAPTER",
		"ERR_EMPTY_GOAL", "ERR_ROUTE_FAILED", "ERR_INVALID_INPUT", "ERR_YOLO_REQUIRES_CONFIRMATION":
		return true
	default:
		return false
	}
}

func (b *BusBridge) boundSpawnGoalWithBlob(ctx context.Context, fullGoal string) (string, error) {
	fullGoal = strings.TrimSpace(fullGoal)
	if len(fullGoal) <= maxSpawnGoalBytes {
		return fullGoal, nil
	}
	raw := []byte(fullGoal)
	sum := sha256.Sum256(raw)
	digest := hex.EncodeToString(sum[:])

	cfg := b.server.hubConfigSnapshot()
	destPath := filepath.Join(cfg.DataDir, "blobs", digest[0:2], digest[2:4], digest)
	if err := writeFileAtomic(destPath, raw, 0o644); err != nil {
		return "", fmt.Errorf("persist oversized spawn payload blob: %w", err)
	}
	if err := b.server.store.PutBlobRecord(ctx, digest, int64(len(raw)), destPath); err != nil {
		return "", fmt.Errorf("record oversized spawn payload blob: %w", err)
	}

	trailer := fmt.Sprintf(
		"\n\n[Truncated at 64 KiB; full untruncated payload (%d bytes) saved to %s (blob sha256=%s, endpoint=/api/blobs/%s). Read the full file before executing tail instructions.]",
		len(raw), destPath, digest, digest,
	)
	prefixBudget := maxSpawnGoalBytes - len(trailer)
	if prefixBudget < 256 {
		prefixBudget = 256
	}
	prefix := truncateUTF8Bytes(fullGoal, prefixBudget)
	return prefix + trailer, nil
}

func buildSpawnDirectMessageGoal(tk busWakeTicket, m busDirectMessage, spawnCfg spawnMailboxConfig) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "[Bus Spawn · %s]", tk.Reason)
	if m.Priority == "urgent" || tk.Priority == "urgent" {
		sb.WriteString(" [URGENT]")
	}
	sb.WriteString("\n")
	fromLabel := formatBusSenderLabel(m.FromMailboxID, m.Meta)
	fmt.Fprintf(&sb, "From: %s (msg_id=%s)\n", fromLabel, m.MsgID)
	if explicitRef := formatExplicitClaimCheckHint(m.Meta); explicitRef != "" {
		fmt.Fprintf(&sb, "%s\n", explicitRef)
	}
	body := strings.TrimSpace(m.Body)
	if spawnCfg.Goal != "" && !strings.Contains(body, spawnCfg.Goal) {
		sb.WriteString("\n")
		sb.WriteString(strings.TrimSpace(spawnCfg.Goal))
		if body != "" {
			sb.WriteString("\n\n")
			sb.WriteString(body)
		}
	} else if body != "" {
		sb.WriteString("\n")
		sb.WriteString(body)
	}
	return strings.TrimSpace(sb.String())
}

func buildSpawnFeedItemGoal(tk busWakeTicket, item busFeedItem) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "[Bus Spawn · %s]\n", tk.Reason)
	fmt.Fprintf(&sb, "[%s][%s] %s\n", item.TopicID, item.Severity, strings.TrimSpace(item.Title))
	if sum := strings.TrimSpace(item.Summary); sum != "" {
		sb.WriteString("\n")
		sb.WriteString(sum)
		sb.WriteString("\n")
	}
	if u := strings.TrimSpace(item.URL); u != "" {
		fmt.Fprintf(&sb, "\nURL: %s\n", u)
	}
	return strings.TrimSpace(sb.String())
}

func (b *BusBridge) processSpawnWakeTicket(ctx context.Context, leaseOwner string, tk busWakeTicket, projectID string) {
	unlockMailbox := b.lockTaskMailbox("spawn:" + projectID)
	defer unlockMailbox()

	// Legacy whole-ticket crash-recovery guard (per-item spawn now uses tasks.idempotency_key).
	if receipt, delivered, dErr := b.server.store.GetBusWakeReceipt(ctx, tk.TicketID); dErr != nil {
		_, _ = b.NackWake(ctx, tk.TicketID, leaseOwner, tk.LeaseSeq, dErr.Error(), 3000)
		return
	} else if delivered {
		if receipt.HasExplicitSet {
			_ = b.AckWakeSubset(ctx, tk.TicketID, leaseOwner, tk.LeaseSeq, receipt.ConsumedMsgIDs, receipt.ConsumedFeedSeqs, receipt.RequeueRemaining)
			if len(receipt.ConsumedMsgIDs) > 0 {
				_, _ = b.AckMessages(ctx, tk.MailboxID, receipt.ConsumedMsgIDs, nil)
			}
		} else {
			_ = b.AckWake(ctx, tk.TicketID, leaseOwner, tk.LeaseSeq, true)
		}
		return
	}

	if projectID == protocol.PAProjectID {
		_ = b.AckWake(ctx, tk.TicketID, leaseOwner, tk.LeaseSeq, true)
		return
	}

	inspected, iErr := b.InspectWake(ctx, tk.TicketID, leaseOwner, tk.LeaseSeq)
	if iErr != nil {
		var apiErr *busAPIError
		if errors.As(iErr, &apiErr) && (apiErr.StatusCode == http.StatusConflict || apiErr.StatusCode == http.StatusNotFound) {
			return
		}
		_, _ = b.NackWake(ctx, tk.TicketID, leaseOwner, tk.LeaseSeq, iErr.Error(), 3000)
		return
	}

	validMsgs := make([]busDirectMessage, 0, len(inspected.Messages))
	for _, m := range inspected.Messages {
		if extractPendingInputIDFromMeta(m.Meta) != "" || isNoWakeMetaRaw(m.Meta) {
			continue
		}
		validMsgs = append(validMsgs, m)
	}
	feedItems := inspected.FeedItems

	if len(validMsgs) == 0 && len(feedItems) == 0 {
		// Fallback only when a synthetic ticket carries Summary with no msg_ids/feed_seqs.
		if len(tk.MsgIDs) > 0 || len(tk.FeedSeqs) > 0 || strings.TrimSpace(tk.Summary) == "" {
			_ = b.AckWakeSubset(ctx, tk.TicketID, leaseOwner, tk.LeaseSeq, nil, nil, false)
			return
		}
		goal, gErr := b.boundSpawnGoalWithBlob(ctx, fmt.Sprintf("[Bus Spawn · %s]\n\n%s", tk.Reason, strings.TrimSpace(tk.Summary)))
		if gErr != nil {
			_, _ = b.NackWake(ctx, tk.TicketID, leaseOwner, tk.LeaseSeq, gErr.Error(), 5000)
			return
		}
		_, _, status, code, cErr := b.server.createTaskInternal(ctx, projectID, protocol.CreateTaskRequest{
			Goal:           goal,
			IdempotencyKey: "bus_wake:" + tk.TicketID,
		}, createTaskOptions{
			ActorKind: protocol.ActorSystem,
			ActorID:   "bus:spawn:" + tk.Reason,
		})
		if cErr != nil && !isPermanentSpawnTaskError(status, code) {
			_, _ = b.NackWake(ctx, tk.TicketID, leaseOwner, tk.LeaseSeq, cErr.Error(), 5000)
			return
		}
		_ = b.AckWakeSubset(ctx, tk.TicketID, leaseOwner, tk.LeaseSeq, nil, nil, false)
		return
	}

	var (
		consumedMsgIDs   []string
		consumedFeedSeqs []int64
	)
	handleTransient := func(errMsg string) {
		if len(consumedMsgIDs) > 0 || len(consumedFeedSeqs) > 0 {
			// Atomically consume already-spawned items and requeue only the remaining unconsumed tail.
			_ = b.AckWakeSubset(ctx, tk.TicketID, leaseOwner, tk.LeaseSeq, consumedMsgIDs, consumedFeedSeqs, true)
			return
		}
		_, _ = b.NackWake(ctx, tk.TicketID, leaseOwner, tk.LeaseSeq, errMsg, 5000)
	}

	for _, m := range validMsgs {
		spawnCfg := extractSpawnConfigFromMeta(m.Meta)
		if fromID, ok := parseTaskMailboxID(m.FromMailboxID); spawnCfg.DelegatedByTaskID == "" && ok {
			if env, ok := parseBusMessageEnvelope(m.Meta); ok && env.ProjectID == protocol.PAProjectID {
				spawnCfg.DelegatedByTaskID = fromID
			}
		}
		// Hard guard: scheduled/event spawn:<projectId> can NEVER bypass human deploy approval via ssh_deploy.
		// Reject only this illegal message and continue processing remaining valid items in the same ticket.
		if spawnCfg.Adapter == protocol.AdapterSSHDeploy {
			log.Printf("hub bus: rejected spawn:%s msg %s in ticket %s attempting ssh_deploy", projectID, m.MsgID, tk.TicketID)
			consumedMsgIDs = append(consumedMsgIDs, m.MsgID)
			continue
		}

		goal, gErr := b.boundSpawnGoalWithBlob(ctx, buildSpawnDirectMessageGoal(tk, m, spawnCfg))
		if gErr != nil {
			handleTransient(gErr.Error())
			return
		}
		createReq := protocol.CreateTaskRequest{
			Title:              spawnCfg.Title,
			Goal:               goal,
			Tags:               spawnCfg.Tags,
			DelegatedByTaskID:  spawnCfg.DelegatedByTaskID,
			NotifyUpstream:     spawnCfg.NotifyUpstream,
			MachineID:          spawnCfg.MachineID,
			PartID:             spawnCfg.PartID,
			LocationID:         spawnCfg.LocationID,
			UseWorktree:        spawnCfg.UseWorktree,
			RequiredCapability: spawnCfg.RequiredCapability,
			Adapter:            spawnCfg.Adapter,
			Config:             spawnCfg.Config,
			IdempotencyKey:     fmt.Sprintf("bus_wake:%s:m:%s", tk.TicketID, m.MsgID),
		}
		_, _, status, code, cErr := b.server.createTaskInternal(ctx, projectID, createReq, createTaskOptions{
			ActorKind: protocol.ActorSystem,
			ActorID:   "bus:spawn:" + tk.Reason,
		})
		if cErr != nil {
			if isPermanentSpawnTaskError(status, code) {
				log.Printf("hub bus: spawn:%s msg %s in ticket %s permanently rejected (%d %s): %v", projectID, m.MsgID, tk.TicketID, status, code, cErr)
				consumedMsgIDs = append(consumedMsgIDs, m.MsgID)
				continue
			}
			handleTransient(cErr.Error())
			return
		}
		consumedMsgIDs = append(consumedMsgIDs, m.MsgID)
	}

	for _, item := range feedItems {
		goal, gErr := b.boundSpawnGoalWithBlob(ctx, buildSpawnFeedItemGoal(tk, item))
		if gErr != nil {
			handleTransient(gErr.Error())
			return
		}
		createReq := protocol.CreateTaskRequest{
			Title:          strings.TrimSpace(item.Title),
			Goal:           goal,
			IdempotencyKey: fmt.Sprintf("bus_wake:%s:f:%d", tk.TicketID, item.ItemSeq),
		}
		_, _, status, code, cErr := b.server.createTaskInternal(ctx, projectID, createReq, createTaskOptions{
			ActorKind: protocol.ActorSystem,
			ActorID:   "bus:spawn:" + tk.Reason,
		})
		if cErr != nil {
			if isPermanentSpawnTaskError(status, code) {
				log.Printf("hub bus: spawn:%s feed item %d in ticket %s permanently rejected (%d %s): %v", projectID, item.ItemSeq, tk.TicketID, status, code, cErr)
				consumedFeedSeqs = append(consumedFeedSeqs, item.ItemSeq)
				continue
			}
			handleTransient(cErr.Error())
			return
		}
		consumedFeedSeqs = append(consumedFeedSeqs, item.ItemSeq)
	}

	_ = b.AckWakeSubset(ctx, tk.TicketID, leaseOwner, tk.LeaseSeq, consumedMsgIDs, consumedFeedSeqs, false)
}

type wakePromptBuildResult struct {
	Prompt            string
	IncludedMsgIDs    []string
	IncludedFeedSeqs  []int64
	ChildResults      []protocol.ChildResultMeta
	OnlyChildReceipts bool
	HasOverflow       bool
	HasContent        bool
}

func isOrdinaryChildReceiptBusMeta(raw json.RawMessage) bool {
	if len(raw) == 0 {
		return false
	}
	var doc struct {
		Kind string `json:"kind"`
	}
	if json.Unmarshal(raw, &doc) != nil {
		return false
	}
	return doc.Kind == "child_receipt" || doc.Kind == "child_barrier_receipt"
}

func isLegacyChildReceiptIdempKey(idempKey string) bool {
	k := strings.TrimSpace(idempKey)
	return strings.HasPrefix(k, "child_milestone_silent:") ||
		strings.HasPrefix(k, "child_receipt:") ||
		strings.HasPrefix(k, "child_barrier_receipt:")
}

func (s *Server) suppressOrdinaryChildReceiptsWakeUpTo(ctx context.Context, taskID string, suppressAll bool, maxCreatedAtMs int64) error {
	if s.bus == nil || !s.bus.Enabled() {
		return nil
	}
	if !suppressAll && maxCreatedAtMs <= 0 {
		return nil
	}
	if s.childReceiptLocks != nil {
		unlock := s.childReceiptLocks.Lock(taskID)
		defer unlock()
	}
	mb := taskMailboxID(taskID)
	var afterSeq int64
	const pageSize = 100
	var toSuppress []string
	for {
		peek, err := s.bus.PeekUnreadMessagesAfter(ctx, mb, pageSize, afterSeq)
		if err != nil {
			errLower := strings.ToLower(err.Error())
			if strings.Contains(errLower, "not_found") || strings.Contains(errLower, "not found") || strings.Contains(errLower, "(404)") || strings.Contains(errLower, "status 404") {
				return nil
			}
			return err
		}
		if len(peek.Messages) == 0 {
			break
		}
		for _, m := range peek.Messages {
			if m.Priority == "urgent" || isNoWakeMetaRaw(m.Meta) {
				continue
			}
			if !suppressAll && m.CreatedAt > maxCreatedAtMs {
				continue
			}
			if isOrdinaryChildReceiptBusMeta(m.Meta) || isLegacyChildReceiptIdempKey(m.IdempotencyKey) {
				toSuppress = append(toSuppress, m.MsgID)
			}
		}
		nextAfter := peek.Messages[len(peek.Messages)-1].MsgSeq
		if nextAfter <= afterSeq {
			break
		}
		afterSeq = nextAfter
	}
	if len(toSuppress) > 0 {
		if _, err := s.bus.SuppressMessagesWake(ctx, mb, toSuppress); err != nil {
			return err
		}
	}
	return nil
}

func formatChildReceiptRefBadge(rc protocol.ChildResultMeta) string {
	switch rc.ReviewGateState {
	case "approved":
		return fmt.Sprintf(" [Review Gate: CONVERGED by %s (round %d) · 待主线程终验]", rc.ReviewerTaskID, rc.ReviewRound)
	case "escalated":
		if strings.TrimSpace(rc.ArbiterTaskID) != "" {
			ruling := strings.TrimSpace(rc.ArbiterRuling)
			if ruling == "" {
				ruling = "split"
			}
			return fmt.Sprintf(" [Review Gate: ESCALATED (round %d) · ARBITRATED by %s (%s)]", rc.ReviewRound, strings.TrimSpace(rc.ArbiterTaskID), ruling)
		}
		return fmt.Sprintf(" [Review Gate: ESCALATED after %d round(s)]", rc.ReviewRound)
	default:
		return ""
	}
}

func appendChildReceiptRefParts(refParts []string, rc protocol.ChildResultMeta) []string {
	if rc.ChildAttemptID != "" {
		refParts = append(refParts, "child_attempt_id="+rc.ChildAttemptID)
	}
	if rc.DeliveryID != "" {
		refParts = append(refParts, "delivery_id="+rc.DeliveryID)
	}
	if len(rc.BoundaryViolations) > 0 {
		refParts = append(refParts, fmt.Sprintf("boundary_violations=%d", len(rc.BoundaryViolations)))
	}
	if rc.ChildState != protocol.AttemptSucceeded && strings.TrimSpace(rc.ErrorDetail) != "" {
		refParts = append(refParts, "error="+truncateWakeSummary(rc.ErrorDetail, 160))
	}
	return refParts
}

func formatChildReceiptWakeEntry(m busDirectMessage) (string, []protocol.ChildResultMeta, bool) {
	msgID := m.MsgID
	rawMeta := m.Meta
	if len(rawMeta) > 0 {
		var doc struct {
			Kind         string                    `json:"kind"`
			ChildReceipt *protocol.ChildResultMeta `json:"child_receipt"`
			Barrier      *struct {
				BarrierGroup string                     `json:"barrier_group"`
				ShortCircuit bool                       `json:"short_circuit"`
				TotalCount   int                        `json:"total_count"`
				InFlight     int                        `json:"in_flight_count"`
				ChildResults []protocol.ChildResultMeta `json:"child_results"`
			} `json:"child_barrier_receipt"`
		}
		if json.Unmarshal(rawMeta, &doc) == nil {
			if doc.Kind == "child_receipt" && doc.ChildReceipt != nil {
				rc := *doc.ChildReceipt
				rc.MsgID = msgID
				rolePart := ""
				if strings.TrimSpace(rc.ChildRole) != "" {
					rolePart = " | role=" + strings.TrimSpace(rc.ChildRole)
				}
				refParts := appendChildReceiptRefParts([]string{"msg_id=" + msgID}, rc)
				entry := fmt.Sprintf(
					"- [子会话回执] %s (%s%s)%s | state=%s | %s [正文未自动注入: 调 bus_read(msg_id=%q) 按需取回正文]\n",
					rc.ChildTitle, rc.ChildTaskID, rolePart, formatChildReceiptRefBadge(rc), rc.ChildState, strings.Join(refParts, ", "), msgID,
				)
				return entry, []protocol.ChildResultMeta{rc}, true
			}
			if doc.Kind == "child_barrier_receipt" && doc.Barrier != nil && len(doc.Barrier.ChildResults) > 0 {
				var b strings.Builder
				modeLabel := "已收敛"
				if doc.Barrier.ShortCircuit {
					modeLabel = "失败/异常短路"
				}
				fmt.Fprintf(&b, "- [并行子会话批次回执 · %s] barrier=%s | msg_id=%s [正文未自动注入: 调 bus_read(msg_id=%q) 按需取回正文]\n",
					modeLabel, doc.Barrier.BarrierGroup, msgID, msgID)
				outMetas := make([]protocol.ChildResultMeta, 0, len(doc.Barrier.ChildResults))
				for _, item := range doc.Barrier.ChildResults {
					rc := item
					rc.MsgID = msgID
					outMetas = append(outMetas, rc)
					rolePart := ""
					if strings.TrimSpace(rc.ChildRole) != "" {
						rolePart = " | role=" + strings.TrimSpace(rc.ChildRole)
					}
					refParts := appendChildReceiptRefParts(nil, rc)
					refSuffix := ""
					if len(refParts) > 0 {
						refSuffix = " | " + strings.Join(refParts, ", ")
					}
					fmt.Fprintf(&b, "  · %s (%s%s)%s | state=%s%s\n",
						rc.ChildTitle, rc.ChildTaskID, rolePart, formatChildReceiptRefBadge(rc), rc.ChildState, refSuffix)
				}
				return b.String(), outMetas, true
			}
		}
	}
	if isLegacyChildReceiptIdempKey(m.IdempotencyKey) {
		childID, _ := parseTaskMailboxID(m.FromMailboxID)
		if childID == "" {
			childID = strings.TrimSpace(m.FromMailboxID)
		}
		title := childID
		if env, ok := parseBusMessageEnvelope(rawMeta); ok && strings.TrimSpace(env.SenderTitle) != "" {
			title = strings.TrimSpace(env.SenderTitle)
		}
		rc := protocol.ChildResultMeta{ChildTaskID: childID, ChildTitle: title, ChildState: protocol.AttemptSucceeded, MsgID: msgID}
		entry := fmt.Sprintf("- [子会话回执] %s (%s) | state=%s | msg_id=%s [正文未自动注入: 调 bus_read(msg_id=%q) 按需取回正文]\n",
			rc.ChildTitle, rc.ChildTaskID, rc.ChildState, msgID, msgID)
		return entry, []protocol.ChildResultMeta{rc}, true
	}
	return "", nil, false
}

func formatClaimCheckTrailer(msgID string, totalRunes int, pointer string) string {
	if strings.TrimSpace(pointer) != "" {
		return fmt.Sprintf("[Claim Check · 原文共 %d 字未丢失: 调 bus_read(msg_id=%q) 取回全文，关联指针=%s]", totalRunes, msgID, strings.TrimSpace(pointer))
	}
	return fmt.Sprintf("[Claim Check · 原文共 %d 字未丢失: 调 bus_read(msg_id=%q) 取回全文]", totalRunes, msgID)
}

func (b *BusBridge) buildWakePromptReadOnly(
	tk busWakeTicket,
	inspected busInspectWakeResponse,
) wakePromptBuildResult {
	validMsgs := make([]busDirectMessage, 0, len(inspected.Messages))
	for _, m := range inspected.Messages {
		// pending_input:* mirrors exist solely so a RUNNING turn can discover queued user
		// inputs via hook-check/bus_read; no_wake messages are silent broadcasts or Hop-TTL suppressed.
		// Never wake a task from either.
		if extractPendingInputIDFromMeta(m.Meta) != "" || isNoWakeMetaRaw(m.Meta) {
			continue
		}
		validMsgs = append(validMsgs, m)
	}

	feedItems := inspected.FeedItems
	if len(validMsgs) == 0 && len(feedItems) == 0 {
		// If this ticket originally carried msg_ids or feed_seqs (including timer tickets whose
		// direct message was already read mid-turn, or tickets containing only pending_input mirrors),
		// NEVER fall back to tk.Summary.
		if len(tk.MsgIDs) > 0 || len(tk.FeedSeqs) > 0 || strings.TrimSpace(tk.Summary) == "" {
			return wakePromptBuildResult{}
		}
	}

	const overflowNoticeReserve = 120

	var sb strings.Builder
	fmt.Fprintf(&sb, "[Bus Wakeup · %s]", tk.Reason)
	if tk.Priority == "urgent" {
		sb.WriteString(" [URGENT]")
	}
	sb.WriteString("\n")
	usedRunes := len([]rune(sb.String()))

	var (
		includedMsgIDs       []string
		includedFeedSeqs     []int64
		includedChildResults []protocol.ChildResultMeta
		allMsgsAreChildRcpts = true
		hasOverflow          bool
	)

	if len(validMsgs) > 0 {
		sectionHdr := "\nDirect messages:\n"
		sb.WriteString(sectionHdr)
		usedRunes += len([]rune(sectionHdr))

		for idx, m := range validMsgs {
			if rcEntry, rcMetas, isRc := formatChildReceiptWakeEntry(m); isRc {
				entryRunes := len([]rune(rcEntry))
				remainingCount := len(validMsgs) - idx - 1
				tailReserve := 0
				if remainingCount > 0 || len(feedItems) > 0 {
					tailReserve = overflowNoticeReserve
				}
				if len(includedMsgIDs) > 0 && usedRunes+entryRunes > maxWakeTicketTotalRunes-tailReserve {
					hasOverflow = true
					notice := fmt.Sprintf("- [另有 %d 条未读消息超出本次预算，将由下一张唤醒票继续投递或调 bus_read 查看]\n", len(validMsgs)-idx)
					if usedRunes+len([]rune(notice)) <= maxWakeTicketTotalRunes {
						sb.WriteString(notice)
						usedRunes += len([]rune(notice))
					}
					break
				}
				sb.WriteString(rcEntry)
				usedRunes += entryRunes
				includedMsgIDs = append(includedMsgIDs, m.MsgID)
				includedChildResults = append(includedChildResults, rcMetas...)
				continue
			}
			allMsgsAreChildRcpts = false
			fromLabel := formatBusSenderLabel(m.FromMailboxID, m.Meta)
			prioTag := ""
			if m.Priority == "urgent" {
				prioTag = " [urgent]"
			}
			pointer := formatBusClaimCheckPointer(m.Meta)
			fullBody := strings.TrimSpace(m.Body)
			bodyRunes := []rune(fullBody)
			totalBodyRunes := len(bodyRunes)

			// Reserve budget so subsequent messages still get compact Claim Check entries.
			remainingCount := len(validMsgs) - idx - 1
			reserve := remainingCount * 220
			if len(feedItems) > 0 {
				reserve += 400
			}
			avail := maxWakeTicketTotalRunes - usedRunes - reserve

			prefix := fmt.Sprintf("- from %s%s (msg_id=%s): ", fromLabel, prioTag, m.MsgID)
			prefixRunes := len([]rune(prefix))
			claimTrailer := formatClaimCheckTrailer(m.MsgID, totalBodyRunes, pointer)
			trailerRunes := len([]rune(claimTrailer))

			var entry string
			inlineCap := maxWakeMessageInlineRunes
			if avail-prefixRunes-trailerRunes-16 < inlineCap {
				inlineCap = avail - prefixRunes - trailerRunes - 16
			}
			if totalBodyRunes <= maxWakeMessageInlineRunes && prefixRunes+totalBodyRunes+len([]rune(pointer))+32 <= avail {
				if explicitRef := formatExplicitClaimCheckHint(m.Meta); explicitRef != "" {
					entry = fmt.Sprintf("%s%s [%s]\n", prefix, fullBody, explicitRef)
				} else {
					entry = fmt.Sprintf("%s%s\n", prefix, fullBody)
				}
			} else if inlineCap >= 120 {
				if inlineCap > totalBodyRunes {
					inlineCap = totalBodyRunes
				}
				preview := string(bodyRunes[:inlineCap])
				entry = fmt.Sprintf("%s%s…\n  %s\n", prefix, strings.TrimSpace(preview), claimTrailer)
			} else {
				entry = fmt.Sprintf("%s%s\n", prefix, claimTrailer)
			}
			entryRunes := len([]rune(entry))

			tailReserve := 0
			if remainingCount > 0 || len(feedItems) > 0 {
				tailReserve = overflowNoticeReserve
			}
			if usedRunes+entryRunes > maxWakeTicketTotalRunes-tailReserve {
				compactEntry := fmt.Sprintf("%s%s\n", prefix, claimTrailer)
				compactRunes := len([]rune(compactEntry))
				if compactRunes < entryRunes && usedRunes+compactRunes <= maxWakeTicketTotalRunes-tailReserve {
					entry = compactEntry
					entryRunes = compactRunes
				} else if len(includedMsgIDs) == 0 {
					shortPrefix := fmt.Sprintf("- from %s%s (msg_id=%s): ", truncateBusPreview(fromLabel, 48), prioTag, m.MsgID)
					shortTrailer := formatClaimCheckTrailer(m.MsgID, totalBodyRunes, truncateBusPreview(pointer, 96))
					entry = fmt.Sprintf("%s%s\n", shortPrefix, shortTrailer)
					entryRunes = len([]rune(entry))
				} else {
					// Budget exhausted: stop here and leave remaining validMsgs unconsumed for the next wake ticket!
					hasOverflow = true
					notice := fmt.Sprintf("- [另有 %d 条未读消息超出本次预算，将由下一张唤醒票继续投递或调 bus_read 查看]\n", len(validMsgs)-idx)
					if usedRunes+len([]rune(notice)) <= maxWakeTicketTotalRunes {
						sb.WriteString(notice)
						usedRunes += len([]rune(notice))
					}
					break
				}
			}
			sb.WriteString(entry)
			usedRunes += entryRunes
			includedMsgIDs = append(includedMsgIDs, m.MsgID)
		}
	}

	if len(feedItems) > 0 {
		sectionHdr := "\nSubscribed feed alerts:\n"
		hdrRunes := len([]rune(sectionHdr))
		sectionWritten := false
		for idx, item := range feedItems {
			var lineSB strings.Builder
			fmt.Fprintf(&lineSB, "- [%s][%s] %s", item.TopicID, item.Severity, strings.TrimSpace(item.Title))
			if sum := strings.TrimSpace(item.Summary); sum != "" {
				fmt.Fprintf(&lineSB, " — %s", truncateBusPreview(sum, 240))
			}
			if u := strings.TrimSpace(item.URL); u != "" {
				fmt.Fprintf(&lineSB, " (%s)", u)
			}
			lineSB.WriteString("\n")
			line := lineSB.String()
			lineRunes := len([]rune(line))

			needHdr := 0
			if !sectionWritten {
				needHdr = hdrRunes
			}
			tailReserve := 0
			if idx < len(feedItems)-1 {
				tailReserve = overflowNoticeReserve
			}
			if usedRunes+needHdr+lineRunes > maxWakeTicketTotalRunes-tailReserve {
				if len(includedMsgIDs) == 0 && len(includedFeedSeqs) == 0 {
					shortLine := fmt.Sprintf("- [%s][%s] %s\n", item.TopicID, item.Severity, truncateBusPreview(strings.TrimSpace(item.Title), 120))
					if !sectionWritten {
						sb.WriteString(sectionHdr)
						usedRunes += hdrRunes
						sectionWritten = true
					}
					sb.WriteString(shortLine)
					usedRunes += len([]rune(shortLine))
					includedFeedSeqs = append(includedFeedSeqs, item.ItemSeq)
					continue
				}
				hasOverflow = true
				notice := fmt.Sprintf("- [Claim Check · 另有 %d 条订阅动态超出预算，将由下一张票投递或调 bus_news 查看]\n", len(feedItems)-idx)
				if sectionWritten && usedRunes+len([]rune(notice)) <= maxWakeTicketTotalRunes {
					sb.WriteString(notice)
					usedRunes += len([]rune(notice))
				} else if !sectionWritten && usedRunes+hdrRunes+len([]rune(notice)) <= maxWakeTicketTotalRunes {
					sb.WriteString(sectionHdr)
					sb.WriteString(notice)
					usedRunes += hdrRunes + len([]rune(notice))
				}
				break
			}
			if !sectionWritten {
				sb.WriteString(sectionHdr)
				usedRunes += hdrRunes
				sectionWritten = true
			}
			sb.WriteString(line)
			usedRunes += lineRunes
			includedFeedSeqs = append(includedFeedSeqs, item.ItemSeq)
		}
	}

	if len(validMsgs) == 0 && len(feedItems) == 0 && strings.TrimSpace(tk.Summary) != "" {
		sb.WriteString("\n" + truncateBusPreview(strings.TrimSpace(tk.Summary), maxWakeMessageInlineRunes) + "\n")
	}

	out := strings.TrimSpace(sb.String())
	if r := []rune(out); len(r) > maxWakeTicketTotalRunes {
		out = string(r[:maxWakeTicketTotalRunes])
	}
	return wakePromptBuildResult{
		Prompt:            out,
		IncludedMsgIDs:    includedMsgIDs,
		IncludedFeedSeqs:  includedFeedSeqs,
		ChildResults:      includedChildResults,
		OnlyChildReceipts: allMsgsAreChildRcpts && len(includedMsgIDs) > 0 && len(includedFeedSeqs) == 0,
		HasOverflow:       hasOverflow,
		HasContent:        true,
	}
}
