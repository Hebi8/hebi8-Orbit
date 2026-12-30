package hub

import (
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

const maxDelegateBusSayItems = 8

func normalizeDelegateBusSayItems(to, body, detail, editOf string, rawItems []string) ([]string, string) {
	if rawItems == nil {
		return nil, ""
	}
	if to != "user" {
		return nil, "items requires to=user"
	}
	if editOf != "" {
		return nil, "items cannot be combined with edit_of"
	}
	if detail != "" {
		return nil, "items cannot be combined with detail"
	}
	var clean []string
	for _, item := range rawItems {
		if t := strings.TrimSpace(item); t != "" {
			clean = append(clean, t)
		}
	}
	if len(clean) == 0 {
		return nil, ""
	}
	combined := make([]string, 0, len(clean)+1)
	if body != "" {
		combined = append(combined, body)
	}
	combined = append(combined, clean...)
	if len(combined) > maxDelegateBusSayItems {
		return nil, "items supports at most 8 non-empty messages"
	}
	return combined, ""
}

func (s *Server) handleBusSayToUserItemsBatch(
	w http.ResponseWriter,
	r *http.Request,
	req runnerDelegateBusSayRequest,
	runnerMachineID string,
	combinedItems []string,
	replyTo string,
	trimmedSpoken string,
) {
	baseIdem := strings.ReplaceAll(strings.TrimSpace(req.IdempotencyKey), "\x00", "")
	actorID := "agent:" + runnerMachineID
	evs := make([]protocol.EventRecord, 0, len(combinedItems))
	eventIDs := make([]string, 0, len(combinedItems))
	var lastNotifyEv *protocol.EventRecord
	broadcasted := false
	broadcastCommitted := func() {
		if broadcasted || (len(evs) == 0 && lastNotifyEv == nil) {
			return
		}
		broadcasted = true
		toBroadcast := make([]protocol.EventRecord, 0, len(evs)+1)
		toBroadcast = append(toBroadcast, evs...)
		if lastNotifyEv != nil {
			toBroadcast = append(toBroadcast, *lastNotifyEv)
		}
		s.broker.Broadcast(toBroadcast...)
	}
	defer broadcastCommitted()

	for idx, itemBody := range combinedItems {
		itemIdem := ""
		if baseIdem != "" {
			itemIdem = fmt.Sprintf("%s\x00items:%d", baseIdem, idx)
		}
		itemReplyTo := ""
		itemSpoken := ""
		if idx == 0 {
			itemReplyTo = replyTo
			itemSpoken = trimmedSpoken
		}
		itemEnd := req.End && idx == len(combinedItems)-1
		ev, notifyEv, err := s.store.RecordBusSayToUserDetailAndNotify(
			r.Context(),
			req.CallerTaskID,
			req.CallerAttemptID,
			actorID,
			itemBody,
			"",
			itemReplyTo,
			itemIdem,
			itemEnd,
			itemSpoken,
		)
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
			writeAPIError(w, http.StatusInternalServerError, "ERR_BUS_SAY_USER", err.Error())
			return
		}
		evs = append(evs, ev)
		eventIDs = append(eventIDs, ev.EventID)
		if notifyEv != nil {
			lastNotifyEv = notifyEv
		}
	}

	broadcastCommitted()

	lastEv := evs[len(evs)-1]
	s.writeDelegateJSONWithBusPiggyback(r.Context(), w, http.StatusOK, req.CallerTaskID, req.CallerAttemptID, map[string]any{
		"delivered":  "user",
		"event_id":   lastEv.EventID,
		"event_ids":  eventIDs,
		"count":      len(evs),
		"seq":        lastEv.Seq,
		"task_id":    req.CallerTaskID,
		"attempt_id": req.CallerAttemptID,
	})
}
