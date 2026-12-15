package hub

import (
	"context"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

// Administrative reads never register a mailbox, reconcile mirrors or acknowledge items.
func busQuery(r *http.Request, allowed ...string) (url.Values, bool) {
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return nil, false
	}
	for key, values := range q {
		if len(values) != 1 || !slices.Contains(allowed, key) {
			return nil, false
		}
	}
	return q, true
}

func busLimit(q url.Values, key string, defaultValue, maximum int) (int, bool) {
	if !q.Has(key) {
		return defaultValue, true
	}
	n, err := strconv.ParseUint(q.Get(key), 10, 32)
	return int(n), err == nil && n >= 1 && n <= uint64(maximum)
}

func busFlag(q url.Values, key string) (string, bool) {
	if !q.Has(key) {
		return "0", true
	}
	v := q.Get(key)
	return v, v == "0" || v == "1"
}

func (s *Server) handleBusRSSDelete(w http.ResponseWriter, r *http.Request) {
	if !s.bus.Enabled() {
		writeBusUpstreamError(w, errBusUnavailable)
		return
	}
	sourceID := chi.URLParam(r, "sourceId")
	if r.URL.RawPath != "" {
		sourceID, _ = url.PathUnescape(sourceID)
	}
	status, data, err := s.bus.doRawJSON(r.Context(), http.MethodPost, "/v1/rss/delete",
		map[string]string{"source_id": strings.TrimSpace(sourceID)})
	s.proxyBusRawResponse(w, status, data, err)
}

func busSubscriptionsEndpoint(mailboxID, includeInactive string) string {
	q := url.Values{"include_inactive": {includeInactive}}
	if mailboxID == "" {
		q.Set("all", "1")
		q.Set("host_id", busOrbitHostID)
	} else {
		q.Set("mailbox_id", mailboxID)
	}
	return "/v1/subscriptions/list?" + q.Encode()
}

func (s *Server) handleBusSubscriptions(w http.ResponseWriter, r *http.Request) {
	q, ok := busQuery(r, "mailbox_id", "topic_id", "include_inactive")
	include, valid := busFlag(q, "include_inactive")
	if !ok || !valid {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_INPUT", "invalid subscription filters")
		return
	}
	if !s.bus.Enabled() {
		writeBusUpstreamError(w, errBusUnavailable)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()
	endpoint := busSubscriptionsEndpoint(strings.TrimSpace(q.Get("mailbox_id")), include)
	var result busSubscriptionsResponse
	if err := s.bus.doJSON(ctx, nil, http.MethodGet, endpoint, nil, &result); err != nil {
		writeBusUpstreamError(w, err)
		return
	}
	out := busSubscriptionsResponse{Subscriptions: []busSubscription{}}
	for _, sub := range result.Subscriptions {
		if !q.Has("topic_id") || sub.TopicID == q.Get("topic_id") {
			out.Subscriptions = append(out.Subscriptions, sub)
		}
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleBusMessagesPeek(w http.ResponseWriter, r *http.Request) {
	q, ok := busQuery(r, "mailboxId", "msgId", "afterSeq", "limit")
	mailboxID := strings.TrimSpace(q.Get("mailboxId"))
	if !ok || mailboxID == "" {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_INPUT", "expected mailboxId and valid peek parameters")
		return
	}
	req := map[string]any{"mailbox_id": mailboxID, "peek": true}
	if q.Has("msgId") {
		msgID := strings.TrimSpace(q.Get("msgId"))
		if msgID == "" || q.Has("afterSeq") || q.Has("limit") {
			writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_INPUT", "msgId must be nonempty and cannot be combined with pagination")
			return
		}
		req["msg_id"] = msgID
	} else {
		var after uint64
		var err error
		if q.Has("afterSeq") {
			after, err = strconv.ParseUint(q.Get("afterSeq"), 10, 63)
		}
		limit, valid := busLimit(q, "limit", 20, 100)
		if err != nil || !valid {
			writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_INPUT", "afterSeq must be nonnegative and limit must be between 1 and 100")
			return
		}
		req["after_seq"], req["limit"], req["include_read"] = int64(after), limit, false
	}
	if !s.bus.Enabled() {
		writeBusUpstreamError(w, errBusUnavailable)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()
	var result busReadMessagesResponse
	if err := s.bus.doJSON(ctx, nil, http.MethodPost, "/v1/messages/read", req, &result); err != nil {
		writeBusUpstreamError(w, err)
		return
	}
	out := protocol.BusMessagePeekResponse{
		Messages:        make([]protocol.BusMessagePeekView, 0, len(result.Messages)),
		RemainingUnread: result.RemainingUnread,
	}
	for _, m := range result.Messages {
		out.Messages = append(out.Messages, protocol.BusMessagePeekView{
			MsgSeq: m.MsgSeq, MsgID: m.MsgID, FromMailboxID: m.FromMailboxID, ReplyToMsgID: m.ReplyToMsgID,
			Body: m.Body, NoWake: isNoWakeMetaRaw(m.Meta), State: m.State, CreatedAt: m.CreatedAt,
		})
	}
	writeJSON(w, http.StatusOK, out)
}
