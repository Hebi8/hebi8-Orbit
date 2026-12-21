package hub

import (
	"cmp"
	"context"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

func (s *Server) handleBusBackplane(w http.ResponseWriter, r *http.Request) {
	q, ok := busQuery(r, "includeSettled", "feedLimit", "ticketLimit")
	settled, flagOK := busFlag(q, "includeSettled")
	feedLimit, feedOK := busLimit(q, "feedLimit", 30, 100)
	ticketLimit, ticketOK := busLimit(q, "ticketLimit", 50, 200)
	if !ok || !flagOK || !feedOK || !ticketOK {
		writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_INPUT", "expected includeSettled=0 or 1, feedLimit=1..100 and ticketLimit=1..200")
		return
	}

	out, err := s.store.BusBackplane(r.Context())
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "ERR_BUS_BACKPLANE", "failed to read Hub bus state")
		return
	}
	for i, spool := range out.RunnerSpools {
		out.RunnerSpools[i], _ = s.runners.spoolSnapshot(spool.MachineID, spool.UncertainApprovalCount)
	}
	tickets := s.bus.sampleBackplane(r.Context(), &out, settled, feedLimit, ticketLimit)
	if err := s.resolveBackplaneTitles(r.Context(), &out, tickets); err != nil {
		writeAPIError(w, http.StatusInternalServerError, "ERR_BUS_BACKPLANE", "failed to read mailbox titles")
		return
	}
	out.SampledAt = time.Now().UnixMilli()
	writeJSON(w, http.StatusOK, out)
}

// Status contains private connection details and raw transport errors. Only project safe fields.
func backplaneStatus(raw map[string]any) protocol.BusBackplaneStatus {
	var status protocol.BusBackplaneStatus
	status.Enabled, _ = raw["enabled"].(bool)
	status.Healthy, _ = raw["healthy"].(bool)
	status.Managed, _ = raw["managed"].(bool)
	status.PID, _ = raw["pid"].(int)
	if raw["socket_path"] != nil {
		status.Mode = "socket"
	} else if raw["http_url"] != nil {
		status.Mode = "url"
	}
	if status.Healthy {
		if health, ok := raw["health"].(busHealthResponse); ok {
			if health.PID > 0 {
				status.PID = health.PID
			}
			status.InstanceID = health.InstanceID
			status.Fenced = &health.Fenced
		}
	} else if status.Enabled {
		status.Error = "busd health check failed"
	}
	return status
}

// Each request owns its result until the entire round completes. Failure of one section
// cannot zero a different section or cause a second health probe.
func (b *BusBridge) sampleBackplane(ctx context.Context, out *protocol.BusBackplaneResponse, settled string, feedLimit, ticketLimit int) []busWakeTicket {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	out.BusStatus = backplaneStatus(b.Status(ctx))
	var wake struct {
		Tickets []busWakeTicket `json:"tickets"`
		Counts  struct {
			Pending *int `json:"pending"`
			Leased  *int `json:"leased"`
			Failed  *int `json:"failed"`
		} `json:"counts"`
	}
	var boxes struct {
		Mailboxes []busMailbox `json:"mailboxes"`
	}
	var subs busSubscriptionsResponse
	var feed struct {
		Items []busFeedItem `json:"items"`
	}
	var rss struct {
		Sources []struct {
			ConsecutiveFailures int `json:"consecutive_failures"`
		} `json:"sources"`
	}
	var wakeOK, boxesOK, subsOK, feedOK, rssOK bool
	if out.BusStatus.Healthy {
		var wg sync.WaitGroup
		get := func(path string, dst any, ok *bool) {
			wg.Go(func() {
				*ok = b.doJSON(ctx, nil, http.MethodGet, path, nil, dst) == nil
			})
		}
		host := url.QueryEscape(busOrbitHostID)
		get(fmt.Sprintf("/v1/wake/list?host_id=%s&view=backplane&limit=%d&include_settled=%s", host, ticketLimit, settled), &wake, &wakeOK)
		get("/v1/mailboxes/list?lifecycle=active&host_id="+host+"&stats=1", &boxes, &boxesOK)
		get(busSubscriptionsEndpoint("", "0"), &subs, &subsOK)
		get(fmt.Sprintf("/v1/topics/recent?limit=%d", feedLimit), &feed, &feedOK)
		get("/v1/rss/list?enabled_only=1", &rss, &rssOK)
		wg.Wait()
	}

	if !wakeOK || wake.Tickets == nil || wake.Counts.Pending == nil || wake.Counts.Leased == nil || wake.Counts.Failed == nil {
		out.Unavailable = append(out.Unavailable, "wakeTickets")
	} else {
		out.Counts.Pending, out.Counts.Leased, out.Counts.Failed = wake.Counts.Pending, wake.Counts.Leased, wake.Counts.Failed
		for _, t := range wake.Tickets {
			out.WakeTickets = append(out.WakeTickets, protocol.BusWakeTicketView{
				TicketID: t.TicketID, MailboxID: t.MailboxID, Reason: t.Reason, Priority: t.Priority,
				State: t.State, Attempts: t.Attempts, AvailableAtMs: t.AvailableAtMs,
				LeaseUntilMs: t.LeaseUntilMs, LastError: t.LastError, UpdatedAt: t.UpdatedAt,
			})
		}
	}
	if !boxesOK || boxes.Mailboxes == nil || slices.ContainsFunc(boxes.Mailboxes, func(m busMailbox) bool { return m.UnreadDirect == nil }) {
		out.Unavailable = append(out.Unavailable, "mailboxes")
	} else {
		for _, m := range boxes.Mailboxes {
			out.Mailboxes = append(out.Mailboxes, protocol.BusMailboxView{
				MailboxID: m.MailboxID, Title: m.Title, MachineID: m.MachineID, Presence: m.Presence,
				WakePolicy: m.WakePolicy, UnreadDirect: *m.UnreadDirect,
			})
		}
		slices.SortFunc(out.Mailboxes, func(a, b protocol.BusMailboxView) int {
			return cmp.Compare(a.MailboxID, b.MailboxID)
		})
	}
	if !subsOK || subs.Subscriptions == nil {
		out.Unavailable = append(out.Unavailable, "subscriptions")
	} else {
		mergeBackplaneSubscriptions(out, subs.Subscriptions)
	}
	if !feedOK || feed.Items == nil {
		out.Unavailable = append(out.Unavailable, "recentFeedItems")
	} else {
		for _, item := range feed.Items {
			out.RecentFeedItems = append(out.RecentFeedItems, protocol.BusFeedItemView{
				ItemSeq: item.ItemSeq, TopicID: item.TopicID, Severity: item.Severity,
				Title: item.Title, PublishedAt: item.PublishedAt, DedupKey: item.DedupKey,
			})
		}
	}
	if !rssOK || rss.Sources == nil {
		out.Unavailable = append(out.Unavailable, "rss")
	} else {
		failing := 0
		for _, source := range rss.Sources {
			if source.ConsecutiveFailures >= 3 {
				failing++
			}
		}
		out.Counts.RSSFailing = &failing
	}
	return wake.Tickets
}

func mergeBackplaneSubscriptions(out *protocol.BusBackplaneResponse, subs []busSubscription) {
	type totals struct{ active, lag int }
	byMailbox := map[string]totals{}
	for _, sub := range subs {
		out.Subscriptions = append(out.Subscriptions, protocol.BusSubscriptionView{
			MailboxID: sub.MailboxID, TopicID: sub.TopicID, CursorSeq: sub.CursorSeq,
			CursorLag: sub.Unread, WakeMode: sub.WakeMode, WakeFilter: sub.WakeFilter,
		})
		total := byMailbox[sub.MailboxID]
		total.active++
		total.lag += sub.Unread
		byMailbox[sub.MailboxID] = total
	}
	slices.SortFunc(out.Subscriptions, func(a, b protocol.BusSubscriptionView) int {
		return cmp.Or(cmp.Compare(a.MailboxID, b.MailboxID), cmp.Compare(a.TopicID, b.TopicID))
	})
	for i := range out.Mailboxes {
		m := &out.Mailboxes[i]
		total := byMailbox[m.MailboxID]
		m.ActiveSubscriptions, m.CursorLag = &total.active, &total.lag
	}
}

func (s *Server) resolveBackplaneTitles(ctx context.Context, out *protocol.BusBackplaneResponse, tickets []busWakeTicket) error {
	ids := make([]string, 0, len(out.WakeTickets)+len(out.Mailboxes))
	for _, t := range out.WakeTickets {
		ids = append(ids, t.MailboxID)
	}
	for _, m := range out.Mailboxes {
		ids = append(ids, m.MailboxID)
	}
	titles, err := s.store.BusMailboxTitles(ctx, ids)
	if err != nil {
		return err
	}
	feedTitles := map[int64]string{}
	for _, item := range out.RecentFeedItems {
		feedTitles[item.ItemSeq] = item.Title
	}
	var keys []store.WakeRunKey
	for i, t := range out.WakeTickets {
		raw := tickets[i]
		for _, seq := range raw.FeedSeqs {
			if title := feedTitles[seq]; title != "" {
				out.WakeTickets[i].FeedTitles = append(out.WakeTickets[i].FeedTitles, title)
			}
		}
		if t.State != "acked" && t.State != "failed" {
			continue
		}
		add := func(suffix string) {
			keys = append(keys, store.WakeRunKey{TicketID: t.TicketID, MailboxID: t.MailboxID, Key: "bus_wake:" + t.TicketID + suffix})
		}
		add("")
		if strings.HasPrefix(t.MailboxID, "spawn:") {
			for _, msg := range raw.MsgIDs {
				add(":m:" + msg)
			}
			for _, seq := range raw.FeedSeqs {
				add(fmt.Sprintf(":f:%d", seq))
			}
		}
	}
	runs, err := s.store.BusWakeRuns(ctx, keys)
	if err != nil {
		return err
	}
	for i := range out.WakeTickets {
		t := &out.WakeTickets[i]
		t.Runs = runs[t.TicketID]
		title := titles[t.MailboxID]
		t.TaskTitle, t.ProjectID, t.ProjectTitle = title.TaskTitle, title.ProjectID, title.ProjectTitle
	}
	for i := range out.Mailboxes {
		m := &out.Mailboxes[i]
		title := titles[m.MailboxID]
		switch {
		case strings.HasPrefix(m.MailboxID, "task:"):
			m.Title = title.TaskTitle
		case strings.HasPrefix(m.MailboxID, "spawn:"):
			m.Title = title.ProjectTitle
		}
		if m.Title == "" {
			m.Title = m.MailboxID
		}
	}
	return nil
}
