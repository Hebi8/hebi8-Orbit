package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

func (s *Server) taskOwnsBusMessage(ctx context.Context, taskID, msgID string) (bool, error) {
	if strings.TrimSpace(taskID) == "" || strings.TrimSpace(msgID) == "" {
		return false, nil
	}
	if !s.bus.Enabled() {
		return false, errBusUnavailable
	}
	var resp busReadMessagesResponse
	err := s.bus.doJSON(ctx, nil, http.MethodPost, "/v1/messages/read", busReadMessagesRequest{
		MailboxID: taskMailboxID(taskID),
		Peek:      true,
		MsgID:     strings.TrimSpace(msgID),
	}, &resp)
	if err != nil {
		if isDefiniteBus4xxReject(err) {
			return false, nil
		}
		return false, err
	}
	for _, m := range resp.Messages {
		if strings.TrimSpace(m.MsgID) == strings.TrimSpace(msgID) {
			return true, nil
		}
	}
	return false, nil
}

func isDefiniteBus4xxReject(err error) bool {
	var apiErr *busAPIError
	return errors.As(err, &apiErr) && apiErr.StatusCode >= 400 && apiErr.StatusCode < 500
}

func (s *Server) deliverAndCommitHumanReaction(
	ctx context.Context,
	act store.PendingTaskReactionAction,
	abortOnPreDeliveryFail bool,
) (protocol.TaskReactionResponse, int, string, error) {
	var out protocol.TaskReactionResponse
	req := protocol.TaskReactionRequest{
		TargetID: act.TargetID,
		Emoji:    act.Emoji,
		Active:   act.Active,
		ActionID: act.ActionID,
	}

	// Skip archived or deleted tasks BEFORE touching busd, committing journal cleanup separately.
	if err := s.store.CheckTaskActiveOrPurgeReactionAction(ctx, act.TaskID, act.ActionID); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return out, http.StatusNotFound, "ERR_TASK_NOT_FOUND", err
		}
		if errors.Is(err, store.ErrTaskArchived) {
			return out, http.StatusConflict, "ERR_TASK_ARCHIVED", err
		}
		return out, http.StatusInternalServerError, "ERR_REACTION_VALIDATE", err
	}

	if err := s.bus.SyncTaskFromStoreErr(ctx, act.TaskID); err != nil {
		if abortOnPreDeliveryFail && !act.DeliveryAttempted && act.MsgID == "" {
			_ = s.store.AbortUncommittedTaskReactionAction(ctx, act.TaskID, act.ActionID)
		}
		return out, 0, "BUS_UPSTREAM", err
	}

	if !act.DeliveryAttempted {
		if err := s.store.MarkTaskReactionDeliveryAttempted(ctx, act.TaskID, act.ActionID); err != nil {
			return out, http.StatusInternalServerError, "ERR_REACTION_BEGIN", err
		}
		act.DeliveryAttempted = true
	}

	actionWord := "removed"
	if act.Active {
		actionWord = "added"
	}
	env := s.buildAuthoritativeActorEnvelope(protocol.ActorHuman)
	metaRaw := mergeAuthoritativeBusMeta(nil, env, nil, map[string]any{
		"no_wake": true,
		"reaction": map[string]any{
			"targetId": act.TargetID,
			"emoji":    string(act.Emoji),
			"active":   act.Active,
			"actionId": act.ActionID,
		},
	})
	sayResp, err := s.bus.Say(ctx, busSayRequest{
		ToMailboxID:    taskMailboxID(act.TaskID),
		FromMailboxID:  "human:owner",
		Priority:       "normal",
		NoWake:         true,
		Body:           fmt.Sprintf("%s %s (%s)", act.Emoji, actionWord, act.TargetID),
		Meta:           metaRaw,
		IdempotencyKey: "reaction:" + act.TaskID + ":" + act.ActionID,
	})
	if err != nil {
		// Retain ambiguous delivery outcomes (transport drop, decode failure, timeout, 5xx) for
		// idempotent reconciliation; abort ONLY when busd explicitly rejected with 4xx and no msg_id exists.
		if act.MsgID == "" && isDefiniteBus4xxReject(err) {
			_ = s.store.AbortDefinitivelyRejectedTaskReactionAction(ctx, act.TaskID, act.ActionID)
		}
		return out, 0, "BUS_UPSTREAM", err
	}

	ev, dedup, err := s.store.RecordHumanTaskReaction(ctx, act.TaskID, act.ActorID, req, sayResp.Message.MsgID)
	if errors.Is(err, store.ErrNotFound) {
		return out, http.StatusNotFound, "ERR_TASK_NOT_FOUND", err
	}
	if errors.Is(err, store.ErrTaskArchived) {
		return out, http.StatusConflict, "ERR_TASK_ARCHIVED", err
	}
	if err != nil {
		return out, http.StatusInternalServerError, "ERR_REACTION_RECORD", err
	}
	if !dedup {
		s.broker.Broadcast(ev)
	}
	out = protocol.TaskReactionResponse{
		Event:        ev,
		MsgID:        sayResp.Message.MsgID,
		Deduplicated: dedup || sayResp.Deduplicated,
	}
	return out, http.StatusOK, "", nil
}

// settleTaskPendingReactionsLocked drains all earlier unsettled reaction actions for taskID in
// rowid ASC order while the caller holds s.reactionLocks.Lock(taskID).
func (s *Server) settleTaskPendingReactionsLocked(
	ctx context.Context,
	taskID, skipActionID string,
) (int, string, error) {
	pending, err := s.store.ListUnsettledTaskReactionActionsForTask(ctx, taskID)
	if err != nil {
		return http.StatusInternalServerError, "ERR_REACTION_LOOKUP", err
	}
	for _, act := range pending {
		if skipActionID != "" && act.ActionID == skipActionID {
			continue
		}
		if _, st, code, rErr := s.deliverAndCommitHumanReaction(ctx, act, false); rErr != nil {
			return st, code, rErr
		}
	}
	return http.StatusOK, "", nil
}

func (s *Server) reconcilePendingTaskReactions(ctx context.Context) {
	_ = s.store.PurgeInactiveUnsettledTaskReactionActions(ctx)
	if !s.bus.Enabled() {
		return
	}
	pending, err := s.store.ListUnsettledTaskReactionActions(ctx)
	if err != nil {
		if !errors.Is(err, context.Canceled) {
			log.Printf("hub: ListUnsettledTaskReactionActions failed: %v", err)
		}
		return
	}
	seenTasks := map[string]bool{}
	for _, act := range pending {
		if ctx.Err() != nil {
			return
		}
		if seenTasks[act.TaskID] {
			continue
		}
		seenTasks[act.TaskID] = true
		unlock := s.reactionLocks.Lock(act.TaskID)
		_, _, rErr := s.settleTaskPendingReactionsLocked(ctx, act.TaskID, "")
		unlock()
		if rErr != nil && !errors.Is(rErr, store.ErrTaskArchived) && !errors.Is(rErr, store.ErrNotFound) {
			log.Printf("hub: reconcile pending reactions for task %s deferred: %v", act.TaskID, rErr)
		}
	}
}

// resolveReactionTargetForAgentReply resolves replyToMsgID to a prose/bus targetId on callerTaskID,
// falling back to a read-only busd peek validated against pending task_reaction_actions when an Agent
// replies before Hub has settled the reaction feedback's msg_id into SQLite.
func (s *Server) resolveReactionTargetForAgentReply(
	ctx context.Context,
	callerTaskID, replyToMsgID string,
) (targetID string, matched bool, upstreamRetryErr error) {
	callerTaskID = strings.TrimSpace(callerTaskID)
	replyToMsgID = strings.TrimSpace(replyToMsgID)
	if callerTaskID == "" || replyToMsgID == "" {
		return "", false, nil
	}
	if orig, ok, rErr := s.store.ResolveReactionTargetByFeedbackMsgID(ctx, callerTaskID, replyToMsgID); rErr == nil && ok && orig != "" {
		return orig, true, nil
	}
	if ok, aErr := s.store.ResolveHumanInboundAnchor(ctx, callerTaskID, replyToMsgID); aErr == nil && ok {
		return replyToMsgID, true, nil
	}
	if !s.bus.Enabled() {
		if hasUnsettled, _ := s.store.HasUnsettledTaskReactionActionsWithoutMsgID(ctx, callerTaskID); hasUnsettled {
			return "", false, errBusUnavailable
		}
		return "", false, nil
	}

	var peekResp busReadMessagesResponse
	if err := s.bus.doJSON(ctx, nil, http.MethodPost, "/v1/messages/read", busReadMessagesRequest{
		MailboxID: taskMailboxID(callerTaskID),
		Peek:      true,
		MsgID:     replyToMsgID,
	}, &peekResp); err != nil {
		if hasUnsettled, _ := s.store.HasUnsettledTaskReactionActionsWithoutMsgID(ctx, callerTaskID); hasUnsettled {
			return "", false, err
		}
		return "", false, nil
	}

	expectedMB := taskMailboxID(callerTaskID)
	for _, m := range peekResp.Messages {
		if strings.TrimSpace(m.MsgID) != replyToMsgID {
			continue
		}
		if strings.TrimSpace(m.ToMailboxID) != expectedMB || strings.TrimSpace(m.FromMailboxID) != "human:owner" {
			return "", false, nil
		}
		if len(m.Meta) == 0 {
			return "", false, nil
		}
		var metaDoc struct {
			Reaction *struct {
				TargetID string `json:"targetId"`
				Emoji    string `json:"emoji"`
				Active   bool   `json:"active"`
				ActionID string `json:"actionId"`
			} `json:"reaction"`
		}
		if json.Unmarshal(m.Meta, &metaDoc) != nil || metaDoc.Reaction == nil {
			return "", false, nil
		}
		rx := metaDoc.Reaction
		rxTarget := strings.TrimSpace(rx.TargetID)
		rxEmoji := strings.TrimSpace(rx.Emoji)
		rxAction := strings.TrimSpace(rx.ActionID)
		if rxTarget == "" || rxAction == "" || !protocol.ReactionEmoji(rxEmoji).IsValid() {
			return "", false, nil
		}
		if strings.TrimSpace(m.IdempotencyKey) != "reaction:"+callerTaskID+":"+rxAction {
			return "", false, nil
		}
		validatedTarget, ok, vErr := s.store.ValidateAndBindPendingReactionFeedback(
			ctx, callerTaskID, rxAction, rxTarget, rxEmoji, rx.Active, replyToMsgID,
		)
		if vErr != nil || !ok || validatedTarget == "" {
			return "", false, nil
		}
		// If no concurrent HTTP reaction post holds callerTaskID's lock, settle pending human reactions
		// right now so the human reaction timeline event lands ahead of the agent's reverse reply.
		if unlock, locked := s.reactionLocks.TryLock(callerTaskID); locked {
			_, _, _ = s.settleTaskPendingReactionsLocked(ctx, callerTaskID, "")
			unlock()
		}
		return validatedTarget, true, nil
	}
	return "", false, nil
}

func (s *Server) handlePostTaskReaction(w http.ResponseWriter, r *http.Request) {
	taskID := strings.TrimSpace(chi.URLParam(r, "taskId"))
	if actorKindFromContext(r.Context()) != protocol.ActorHuman {
		writeAPIError(w, http.StatusForbidden, "ERR_FORBIDDEN", "only authenticated human actors may post reactions")
		return
	}
	if !s.bus.Enabled() {
		writeAPIError(w, http.StatusServiceUnavailable, "ERR_BUS_UNAVAILABLE", errBusUnavailable.Error())
		return
	}
	var req protocol.TaskReactionRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_JSON", "invalid request body")
		return
	}
	req.TargetID = strings.TrimSpace(req.TargetID)
	req.ActionID = strings.TrimSpace(req.ActionID)
	if taskID == "" || req.TargetID == "" || req.ActionID == "" || !req.Emoji.IsValid() {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_INPUT", "targetId, valid emoji (👍/👀/❌), and actionId are required")
		return
	}

	// Fast path: idempotent retry by actionId returns the existing committed event without re-sending to busd.
	if existing, err := s.store.FindHumanTaskReactionEventByAction(r.Context(), taskID, req.ActionID); err != nil {
		writeAPIError(w, http.StatusInternalServerError, "ERR_REACTION_LOOKUP", err.Error())
		return
	} else if existing != nil {
		exTarget, _ := existing.Payload["targetId"].(string)
		exEmoji, _ := existing.Payload["emoji"].(string)
		exActive, _ := existing.Payload["active"].(bool)
		if exTarget != req.TargetID || exEmoji != string(req.Emoji) || exActive != req.Active {
			writeAPIError(w, http.StatusConflict, "ERR_ACTION_CONFLICT", "actionId already used for a different reaction payload")
			return
		}
		msgID, _ := existing.Payload["msgId"].(string)
		writeJSON(w, http.StatusOK, protocol.TaskReactionResponse{
			Event:        *existing,
			MsgID:        msgID,
			Deduplicated: true,
		})
		return
	}

	matchedLocalEvent, err := s.store.ValidateTaskReactionTarget(r.Context(), taskID, req.TargetID)
	if errors.Is(err, store.ErrNotFound) {
		writeAPIError(w, http.StatusNotFound, "ERR_TASK_NOT_FOUND", err.Error())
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
		writeAPIError(w, http.StatusInternalServerError, "ERR_REACTION_VALIDATE", err.Error())
		return
	}
	if !matchedLocalEvent {
		owns, bErr := s.taskOwnsBusMessage(r.Context(), taskID, req.TargetID)
		if bErr != nil {
			writeBusUpstreamError(w, bErr)
			return
		}
		if !owns {
			writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_INPUT", "targetId does not match any prose event or bus message in this session")
			return
		}
	}

	actorID := actorFromContext(r.Context())
	detCtx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 10*time.Second)
	defer cancel()

	unlock := s.reactionLocks.Lock(taskID)
	defer unlock()

	// Settle any earlier unsettled actions on this task first so a delayed add/remove can never
	// commit out of order after a newer toggle decision.
	if st, code, sErr := s.settleTaskPendingReactionsLocked(detCtx, taskID, req.ActionID); sErr != nil {
		if code == "BUS_UPSTREAM" {
			writeBusUpstreamError(w, sErr)
			return
		}
		writeAPIError(w, st, code, sErr.Error())
		return
	}

	existingEv, act, createdNew, err := s.store.PrepareHumanTaskReactionAction(detCtx, taskID, actorID, req)
	if errors.Is(err, store.ErrConflict) {
		writeAPIError(w, http.StatusConflict, "ERR_ACTION_CONFLICT", err.Error())
		return
	}
	if errors.Is(err, store.ErrNotFound) {
		writeAPIError(w, http.StatusNotFound, "ERR_TASK_NOT_FOUND", err.Error())
		return
	}
	if errors.Is(err, store.ErrTaskArchived) {
		writeAPIError(w, http.StatusConflict, "ERR_TASK_ARCHIVED", err.Error())
		return
	}
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "ERR_REACTION_BEGIN", err.Error())
		return
	}
	if existingEv != nil {
		writeJSON(w, http.StatusOK, protocol.TaskReactionResponse{
			Event:        *existingEv,
			MsgID:        act.MsgID,
			Deduplicated: true,
		})
		return
	}

	resp, status, code, err := s.deliverAndCommitHumanReaction(detCtx, act, createdNew)
	if err != nil {
		if code == "BUS_UPSTREAM" {
			writeBusUpstreamError(w, err)
			return
		}
		writeAPIError(w, status, code, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, resp)
}
