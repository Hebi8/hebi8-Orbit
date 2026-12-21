package hub

import (
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

func humanFollowup(m busDirectMessage) bool {
	return m.Priority == "urgent" && m.FromMailboxID == "user" && strings.HasPrefix(m.IdempotencyKey, "pending_input:")
}

type runnerDelegateBusReadRequest struct {
	DeferAck        bool                       `json:"defer_ack,omitempty"`
	Ack             []protocol.BusInputReceipt `json:"ack"`
	CallerTaskID    string                     `json:"callerTaskId"`
	CallerAttemptID string                     `json:"callerAttemptId"`
	Limit           int                        `json:"limit,omitempty"`
	IncludeRead     bool                       `json:"include_read,omitempty"`
	MsgID           string                     `json:"msg_id,omitempty"`
}

func (s *Server) handleRunnerDelegateBusRead(w http.ResponseWriter, r *http.Request) {
	runnerMachineID := strings.TrimSpace(r.Header.Get("X-Orbit-Machine-Id"))
	var req runnerDelegateBusReadRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 4<<20)).Decode(&req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_JSON", "invalid request body")
		return
	}
	req.CallerTaskID = strings.TrimSpace(req.CallerTaskID)
	req.CallerAttemptID = strings.TrimSpace(req.CallerAttemptID)
	if st, code, err := s.verifyRunnerParentControl(r.Context(), runnerMachineID, req.CallerTaskID, req.CallerAttemptID); err != nil {
		writeAPIError(w, st, code, err.Error())
		return
	}
	if !s.bus.Enabled() {
		writeAPIError(w, http.StatusServiceUnavailable, "ERR_BUS_UNAVAILABLE", errBusUnavailable.Error())
		return
	}

	// Serialize bus_read with WakeClaimLoop delivery on the same task mailbox.
	unlockMailbox := s.bus.lockTaskMailbox(req.CallerTaskID)
	defer unlockMailbox()

	if req.Ack != nil {
		if len(req.Ack) > 100 {
			writeAPIError(w, 400, "ERR_INVALID_INPUT", "too many receipts")
			return
		}
		if err := s.confirmInTurnInputs(r.Context(), req.CallerTaskID, req.CallerAttemptID, req.Ack); err != nil {
			writeAPIError(w, 500, "ERR_INPUT_RECEIPT", err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
		return
	}
	reqMsgID := strings.TrimSpace(req.MsgID)
	resp, err := s.bus.ReadMessages(r.Context(), taskMailboxID(req.CallerTaskID), req.Limit, req.IncludeRead, reqMsgID)
	if err != nil {
		writeBusUpstreamError(w, err)
		return
	}

	// Reconcile pending_input_id mirrors against authoritative Orbit Store task_pending_inputs,
	// suppress duplicate unread delivery of messages already committed in bus_wake receipts,
	// and carry forward Hop-TTL watermarks strictly from newly unread->read messages (resp.MarkedReadIDs).
	markedReadSet := make(map[string]bool, len(resp.MarkedReadIDs))
	for _, id := range resp.MarkedReadIDs {
		markedReadSet[id] = true
	}
	candidateIDs := make([]string, 0, len(resp.Messages))
	for _, msg := range resp.Messages {
		if extractPendingInputIDFromMeta(msg.Meta) == "" {
			candidateIDs = append(candidateIDs, msg.MsgID)
		}
	}
	deliveredByWake, _ := s.store.FindBusWakeDeliveredMsgIDs(r.Context(), req.CallerTaskID, candidateIDs)

	filtered := make([]busDirectMessage, 0, len(resp.Messages))
	maxReadHop := 0
	readTraceID := ""
	seenInputs := make(map[string]bool)
	var staleIDs []string
	var receipts []protocol.BusInputReceipt
	for _, msg := range resp.Messages {
		pendingID := extractPendingInputIDFromMeta(msg.Meta)
		if pendingID == "" {
			if deliveredByWake[msg.MsgID] {
				// Message was already delivered via WakeClaimLoop receipt (AckWakeSubset may have
				// failed transiently). Drop from default unread reads; still allow explicit
				// include_read or msg_id Claim Check lookups without re-raising auto_hop_count.
				if !req.IncludeRead && reqMsgID == "" {
					continue
				}
				filtered = append(filtered, msg)
				continue
			}
			if markedReadSet[msg.MsgID] {
				if env, ok := parseBusMessageEnvelope(msg.Meta); ok && env.AutoHopCount > maxReadHop {
					maxReadHop = env.AutoHopCount
					if env.TraceID != "" {
						readTraceID = env.TraceID
					}
				}
			}
			filtered = append(filtered, msg)
			continue
		}
		eligible, terminal, body, e := s.store.InspectPendingInputForHook(r.Context(), req.CallerTaskID, pendingID, req.CallerAttemptID)
		if e != nil {
			writeAPIError(w, 500, "ERR_PENDING_INPUT", e.Error())
			return
		}
		if terminal && msg.State == "unread" {
			staleIDs = append(staleIDs, msg.MsgID)
		}
		if eligible {
			if seenInputs[pendingID] {
				continue
			}
			seenInputs[pendingID] = true
			msg.Body = body
			filtered = append(filtered, msg)
			receipts = append(receipts, protocol.BusInputReceipt{
				MessageID: msg.MsgID, AttemptID: req.CallerAttemptID, BodySHA256: store.InputBodyHash(body),
			})
			continue
		}
		// Not currently queued: if include_read or exact msg_id lookup was requested and it was genuinely
		// dispatched before, keep latest body; if deleted/cancelled/withdrawn, drop it.
		if req.IncludeRead || reqMsgID != "" {
			if pi, gErr := s.store.GetPendingInput(r.Context(), req.CallerTaskID, pendingID); gErr == nil && pi.State == protocol.PendingInputDispatched {
				msg.Body = pi.Body
				filtered = append(filtered, msg)
			}
		}
	}
	if maxReadHop > 0 {
		_ = s.store.RaiseTaskAutoHopCount(r.Context(), req.CallerTaskID, maxReadHop, readTraceID)
	}
	if len(staleIDs) > 0 {
		_, _ = s.bus.AckMessages(r.Context(), taskMailboxID(req.CallerTaskID), staleIDs, nil)
	}
	resp.Messages = filtered
	resp.RemainingUnread = max(0, resp.RemainingUnread-len(receipts)-len(staleIDs))
	if req.DeferAck || len(receipts) == 0 {
		resp.Receipts = receipts
		writeJSON(w, http.StatusOK, resp)
		return
	}
	// A pre-acknowledgement Runner cannot confirm stdio delivery. Retain the
	// input if even the HTTP response fails, rather than losing it on read.
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	body, err := json.Marshal(resp)
	if err != nil {
		writeAPIError(w, 500, "ERR_INPUT_READ", err.Error())
		return
	}
	if n, err := w.Write(body); err != nil || n != len(body) {
		return
	}
	detCtx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 5*time.Second)
	defer cancel()
	if err := s.confirmInTurnInputs(detCtx, req.CallerTaskID, req.CallerAttemptID, receipts); err != nil {
		log.Printf("hub bus: confirm legacy in-turn read: %v", err)
	}
}

// Caller holds the task mailbox lock. Resolve input IDs from busd, never from
// client-provided routing. A stale ACK cannot consume an edit or a new turn.
func (s *Server) confirmInTurnInputs(ctx context.Context, taskID, attemptID string, receipts []protocol.BusInputReceipt) error {
	mb := taskMailboxID(taskID)
	var ack []string
	for _, receipt := range receipts {
		if receipt.AttemptID != attemptID || receipt.MessageID == "" {
			continue
		}
		var page busReadMessagesResponse
		if err := s.bus.doJSON(ctx, nil, http.MethodPost, "/v1/messages/read", busReadMessagesRequest{
			MailboxID: mb, Peek: true, MsgID: receipt.MessageID,
		}, &page); err != nil {
			return err
		}
		if len(page.Messages) != 1 {
			continue
		}
		m := page.Messages[0]
		pendingID := extractPendingInputIDFromMeta(m.Meta)
		if pendingID == "" || m.MsgID != receipt.MessageID {
			continue
		}
		consumed, _, ev, err := s.store.ConsumePendingInputInTurn(ctx, taskID, pendingID, attemptID, receipt.BodySHA256)
		if err != nil {
			return err
		}
		if consumed {
			s.broker.Broadcast(*ev)
			ack = append(ack, m.MsgID)
		} else {
			_, terminal, _, err := s.store.InspectPendingInputForHook(ctx, taskID, pendingID, attemptID)
			if err != nil {
				return err
			}
			if terminal {
				ack = append(ack, m.MsgID)
			}
		}
	}
	_, err := s.bus.AckMessages(ctx, mb, ack, nil)
	return err
}
