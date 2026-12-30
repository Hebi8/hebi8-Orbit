package runner

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

const maxRunnerBusSayItems = 8

func normalizeRunnerBusSayItems(to, body, detail, editOf string, rawItems []string) ([]string, error) {
	if rawItems == nil {
		return nil, nil
	}
	if to != "user" {
		return nil, errors.New("items requires to=user")
	}
	if editOf != "" {
		return nil, errors.New("items cannot be combined with edit_of")
	}
	if detail != "" {
		return nil, errors.New("items cannot be combined with detail")
	}
	var clean []string
	for _, rawItem := range rawItems {
		if t := strings.TrimSpace(rawItem); t != "" {
			clean = append(clean, t)
		}
	}
	total := len(clean)
	if body != "" {
		total++
	}
	if total > maxRunnerBusSayItems {
		return nil, errors.New("items supports at most 8 non-empty messages")
	}
	return clean, nil
}

func (r *Runner) enqueueOfflineBusSayToUser(
	taskID, attemptID, leaseToken, idemKey, body string,
	say hubDelegateBusSayPayload,
) ([]byte, bool) {
	if r.outbox == nil {
		return nil, false
	}
	sayDetail := ""
	if say.Detail != nil {
		sayDetail = *say.Detail
	}
	var bodies []string
	if len(say.Items) > 0 {
		if body != "" {
			bodies = append(bodies, body)
		}
		bodies = append(bodies, say.Items...)
	} else {
		bodies = []string{body}
	}
	cleanIdem := strings.ReplaceAll(strings.TrimSpace(idemKey), "\x00", "")
	eventIDs := make([]string, 0, len(bodies))
	for idx, itemBody := range bodies {
		itemIdem := cleanIdem
		if len(say.Items) > 0 && cleanIdem != "" {
			itemIdem = fmt.Sprintf("%s\x00items:%d", cleanIdem, idx)
		}
		sum := sha256.Sum256([]byte(taskID + "\x00" + attemptID + "\x00" + itemIdem))
		evID := "evt_bussay_" + hex.EncodeToString(sum[:12])
		itemDetail, itemReply, itemSpoken := "", "", ""
		if len(say.Items) == 0 {
			itemDetail = sayDetail
		}
		if idx == 0 {
			itemReply, itemSpoken = say.ReplyTo, say.Spoken
		}
		if _, _, oErr := r.outbox.EnqueueIdempotent(
			context.Background(),
			attemptID,
			leaseToken,
			evID,
			protocol.OutboxFrameEvents,
			map[string]any{
				"eventId":    evID,
				"kind":       string(protocol.EventACPMessageBatch),
				"visibility": string(protocol.VisibilityRawACP),
				"actorKind":  string(protocol.ActorAgent),
				"actorId":    "agent:" + r.cfg.MachineID,
				"payload":    protocol.SayPayloadWithDetail(itemBody, itemDetail, itemReply, say.End && idx == len(bodies)-1, itemSpoken),
			},
		); oErr != nil {
			return nil, false
		}
		eventIDs = append(eventIDs, evID)
	}
	if len(eventIDs) == 0 {
		return nil, false
	}
	r.wakeOutboxPump()
	resp := map[string]any{
		"delivered":           "user",
		"queued_local_outbox": true,
		"event_id":            eventIDs[len(eventIDs)-1],
		"idempotency_key":     cleanIdem,
	}
	if len(say.Items) > 0 {
		resp["event_ids"] = eventIDs
		resp["count"] = len(eventIDs)
	}
	out, _ := json.Marshal(resp)
	return out, true
}
