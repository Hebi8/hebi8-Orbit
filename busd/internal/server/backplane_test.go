package server

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-Orbit/busd/internal/model"
	"github.com/Hebi8/hebi8-Orbit/busd/internal/store"
)

func backplaneServer(t *testing.T) *Server {
	t.Helper()
	st, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "bus.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return New(Options{Store: st, DisableBgLoops: true})
}

func serveBusRequest(s *Server, path, body string) *httptest.ResponseRecorder {
	method := http.MethodGet
	if body != "" {
		method = http.MethodPost
	}
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, httptest.NewRequest(method, path, strings.NewReader(body)))
	return w
}

func busRequest(t *testing.T, s *Server, path, body string, status int, out any) {
	t.Helper()
	w := serveBusRequest(s, path, body)
	if w.Code != status {
		t.Fatalf("%s: got %d, want %d: %s", path, w.Code, status, w.Body)
	}
	if out != nil {
		if err := json.Unmarshal(w.Body.Bytes(), out); err != nil {
			t.Fatalf("%s: %v", path, err)
		}
	}
}

// Include the full delivery state, including sparse consumption and lease epochs.
func deliverySnapshot(t *testing.T, st *store.Store) []string {
	t.Helper()
	var snapshot []string
	err := st.WithReadTx(t.Context(), func(tx *sql.Tx) error {
		for _, query := range []string{
			"SELECT json_array(mailbox_id, last_reminded_at) FROM mailboxes ORDER BY mailbox_id",
			"SELECT json_array(msg_id, state, notified_count, last_notified_at, read_at) FROM direct_messages ORDER BY msg_seq",
			"SELECT json_array(mailbox_id, topic_id, active, cursor_seq) FROM subscriptions ORDER BY mailbox_id, topic_id",
			"SELECT json_array(mailbox_id, topic_id, item_seq) FROM subscription_consumed_items ORDER BY mailbox_id, topic_id, item_seq",
			"SELECT json_array(ticket_id, state, attempts, lease_owner, lease_seq, lease_until_ms, available_at_ms, updated_at) FROM wake_tickets ORDER BY ticket_seq",
			"SELECT json_array(topic_id, title) FROM topics ORDER BY topic_id",
			"SELECT json_array(item_seq, topic_id, dedup_key) FROM feed_items ORDER BY item_seq",
		} {
			rows, err := tx.QueryContext(t.Context(), query)
			if err != nil {
				return err
			}
			for rows.Next() {
				var row string
				if err := rows.Scan(&row); err != nil {
					rows.Close()
					return err
				}
				snapshot = append(snapshot, row)
			}
			if err := rows.Err(); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return snapshot
}

func seedBackplane(t *testing.T, st *store.Store) {
	t.Helper()
	err := st.WithWriteTx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `
			INSERT INTO mailboxes(mailbox_id, host_id, lifecycle, last_reminded_at, created_at, updated_at) VALUES
			 ('task:a','orbit-hub','active',25,1,1), ('task:b','orbit-hub','active',0,1,1),
			 ('task:c','orbit-hub','archived',0,1,1), ('other','other-host','active',0,1,1);
			INSERT INTO direct_messages(msg_id,to_mailbox_id,from_mailbox_id,body,meta_json,state,notified_count,created_at) VALUES
			 ('read','task:a','user','old','{}','read',1,1),
			 ('quiet','task:a','user','quiet','{"no_wake":true}','unread',2,2),
			 ('new','task:a','user','new','{}','unread',0,3);
			INSERT INTO topics(topic_id,created_at,updated_at) VALUES ('rss:source',1,1),('extra',1,1);
			WITH RECURSIVE seq(x) AS (VALUES(1) UNION ALL SELECT x+1 FROM seq WHERE x<40)
			INSERT INTO feed_items(item_id,topic_id,dedup_key,title,payload_json,published_at,created_at)
			 SELECT 'item-'||x, CASE WHEN x IN (1,9,13,39) THEN 'rss:source' ELSE 'extra' END,
			        'key-'||x, 'item '||x, '{"private":true}', 200-x, 1 FROM seq;
			INSERT INTO subscriptions(mailbox_id,topic_id,cursor_seq,active,created_at,updated_at) VALUES
			 ('task:a','rss:source',1,1,1,1), ('task:a','extra',0,0,1,1),
			 ('task:b','rss:source',39,1,1,1), ('task:c','extra',0,1,1,1), ('other','extra',0,1,1,1);
			INSERT INTO subscription_consumed_items VALUES ('task:a','rss:source',13);
			WITH RECURSIVE seq(x) AS (VALUES(1) UNION ALL SELECT x+1 FROM seq WHERE x<123)
			INSERT INTO wake_tickets(ticket_id,host_id,mailbox_id,reason,state,available_at_ms,created_at,updated_at)
			 SELECT 'old-'||x,'orbit-hub','task:a','timer',CASE x%2 WHEN 0 THEN 'acked' ELSE 'skipped' END,
			        x,x,x FROM seq;
			INSERT INTO wake_tickets(ticket_id,host_id,mailbox_id,reason,state,available_at_ms,created_at,updated_at)
			 VALUES ('foreign','other-host','other','timer','pending',1,1,1);
		`)
		if err != nil {
			return err
		}
		for i := 1; i <= 55; i++ {
			for _, state := range []string{"leased", "failed", "pending"} {
				updated := i
				if i == 2 || i == 3 {
					updated = 500
				}
				_, err := tx.ExecContext(t.Context(), `
					INSERT INTO wake_tickets(ticket_id,host_id,mailbox_id,reason,state,lease_owner,
					 lease_until_ms,lease_seq,attempts,available_at_ms,created_at,updated_at)
					VALUES (?,'orbit-hub','task:a','feed_alert',?,'hub-node',99,3,2,1,1,?)`,
					fmt.Sprintf("%s-%d", state, i), state, updated)
				if err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestBackplaneReadContracts(t *testing.T) {
	s := backplaneServer(t)
	seedBackplane(t, s.store)
	before := deliverySnapshot(t, s.store)
	const wakeURL = "/v1/wake/list?host_id=orbit-hub&view=backplane"
	var legacy struct {
		Tickets []model.WakeTicket      `json:"tickets"`
		Counts  *model.WakeTicketCounts `json:"counts"`
	}
	busRequest(t, s, "/v1/wake/list?host_id=orbit-hub&limit=2", "", 200, &legacy)
	if len(legacy.Tickets) != 100 || legacy.Tickets[0].TicketID != "old-1" || legacy.Counts != nil {
		t.Fatal("legacy ticket listing changed")
	}
	var sample model.WakeBackplaneResponse
	busRequest(t, s, wakeURL, "", 200, &sample)
	counts := model.WakeTicketCounts{Pending: 55, Leased: 55, Failed: 55}
	if sample.Counts != counts || len(sample.Tickets) != 150 || sample.Tickets[49].TicketID != "pending-50" ||
		sample.Tickets[50].TicketID != "leased-1" || sample.Tickets[100].TicketID != "failed-3" {
		t.Fatalf("bad default sample, length %d, counts %+v", len(sample.Tickets), sample.Counts)
	}
	s.SetFenced(true)
	busRequest(t, s, wakeURL+"&limit=2&include_settled=1", "", 200, &sample)
	var ids []string
	for _, ticket := range sample.Tickets {
		ids = append(ids, ticket.TicketID)
	}
	if sample.Counts != counts || strings.Join(ids, ",") != "pending-1,pending-2,leased-1,leased-2,failed-3,failed-2,old-123,old-122" {
		t.Fatalf("unexpected ordered page: %v, counts %+v", ids, sample.Counts)
	}
	const boxesURL = "/v1/mailboxes/list?lifecycle=active&host_id=orbit-hub"
	var boxes struct {
		Mailboxes []model.Mailbox `json:"mailboxes"`
	}
	busRequest(t, s, boxesURL, "", 200, &boxes)
	if len(boxes.Mailboxes) != 2 || boxes.Mailboxes[0].UnreadDirect != nil {
		t.Fatal("unexpected legacy mailbox statistics")
	}
	busRequest(t, s, boxesURL+"&stats=1", "", 200, &boxes)
	for i, want := range []int{2, 0} {
		if got := boxes.Mailboxes[i].UnreadDirect; got == nil || *got != want {
			t.Fatalf("mailbox %d: unread_direct=%v, want %d", i, got, want)
		}
	}
	const subsURL = "/v1/subscriptions/list?host_id=orbit-hub&all=1"
	var subs model.ListSubscriptionsResponse
	busRequest(t, s, subsURL, "", 200, &subs)
	if len(subs.Subscriptions) != 2 || subs.Subscriptions[0].MailboxID != "task:a" ||
		subs.Subscriptions[0].Unread != 2 || subs.Subscriptions[1].MailboxID != "task:b" || subs.Subscriptions[1].Unread != 0 {
		t.Fatalf("incorrect sparse unread counts or mailbox scope: %+v", subs)
	}
	busRequest(t, s, subsURL+"&include_inactive=1", "", 200, &subs)
	if len(subs.Subscriptions) != 3 || subs.Subscriptions[0].Active {
		t.Fatalf("inactive rows: %+v", subs)
	}
	busRequest(t, s, "/v1/subscriptions/list?mailbox_id=task:a&include_inactive=true", "", 200, &subs)
	if len(subs.Subscriptions) != 2 {
		t.Fatalf("legacy rows: %+v", subs)
	}
	var feed struct {
		Items []map[string]any `json:"items"`
	}
	busRequest(t, s, "/v1/topics/recent", "", 200, &feed)
	if len(feed.Items) != 30 || len(feed.Items[0]) != 6 || feed.Items[0]["topic_id"] != "extra" ||
		feed.Items[0]["item_seq"] != float64(40) || feed.Items[1]["dedup_key"] != "key-39" ||
		feed.Items[29]["item_seq"] != float64(11) || feed.Items[0]["payload"] != nil {
		t.Fatalf("recent feed: %+v", feed)
	}
	busRequest(t, s, "/v1/topics/recent?limit=1", "", 200, &feed)
	if len(feed.Items) != 1 {
		t.Fatalf("limited feed: %+v", feed)
	}
	for _, req := range []string{
		`{"mailbox_id":"task:a","peek":true,"after_seq":0,"limit":1,"include_read":false}`,
		`{"mailbox_id":"task:a","peek":true,"msg_id":"read"}`,
	} {
		var messages model.ReadMessagesResponse
		busRequest(t, s, "/v1/messages/read", req, 200, &messages)
		if messages.RemainingUnread != 2 || len(messages.Messages) != 1 {
			t.Fatalf("peek: %+v", messages)
		}
	}
	if !reflect.DeepEqual(before, deliverySnapshot(t, s.store)) {
		t.Fatal("viewing the backplane changed delivery state")
	}
}

func TestBackplaneInputs(t *testing.T) {
	s := backplaneServer(t)
	const wake = "/v1/wake/list?host_id=orbit-hub&view=backplane"
	for _, path := range []string{
		wake + "&state=", wake + "&mailbox_id=task:a", wake + "&limit=201", wake + "&limit=0",
		wake + "&include_settled=true", wake + "&limit=", "/v1/wake/list?view=backplane",
		"/v1/topics/recent?limit=0", "/v1/topics/recent?limit=101", "/v1/topics/recent?limit=-1",
		"/v1/topics/recent?limit=bad", "/v1/topics/recent?limit=1&limit=2",
		"/v1/subscriptions/list", "/v1/subscriptions/list?all=1",
		"/v1/subscriptions/list?all=1&host_id=orbit-hub&mailbox_id=task:a",
		"/v1/subscriptions/list?all=1&host_id=orbit-hub&include_inactive=true",
	} {
		busRequest(t, s, path, "", 400, nil)
	}
	for _, path := range []string{wake + "&limit=200", "/v1/topics/recent?limit=100", "/v1/subscriptions/list?all=1&host_id=orbit-hub"} {
		var out map[string]any
		busRequest(t, s, path, "", 200, &out)
		for key, value := range out {
			if key != "counts" && !reflect.DeepEqual(value, []any{}) {
				t.Fatalf("expected [] in %s: %v", path, out)
			}
		}
		w := httptest.NewRecorder()
		s.TCPHandler("test-token").ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		if w.Code != 401 {
			t.Fatalf("unauthenticated %s: %d", path, w.Code)
		}
	}
}

func TestRSSDeleteDuringPollRetainsDeliveryState(t *testing.T) {
	s := backplaneServer(t)
	seedBackplane(t, s.store)
	started, release := make(chan struct{}), make(chan struct{})
	feed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		select {
		case <-release:
			fmt.Fprint(w, `<rss version="2.0"><channel><title>Channel</title><item><guid>after-delete</guid><title>New item</title></item></channel></rss>`)
		case <-r.Context().Done():
		}
	}))
	defer feed.Close()
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	for _, enabled := range []bool{true, false, true} {
		var result model.UpsertRSSSourceResponse
		busRequest(t, s, "/v1/rss/upsert", fmt.Sprintf(`{"source_id":"source","feed_url":%q,"title":"Test","enabled":%t,"poll_interval_sec":3600}`, feed.URL, enabled), 200, &result)
		if result.Source.Enabled != enabled || result.Source.PollIntervalSec != 3600 || result.Source.TopicID != "rss:source" {
			t.Fatalf("RSS toggle: %+v", result.Source)
		}
		var subs model.ListSubscriptionsResponse
		busRequest(t, s, "/v1/subscriptions/list?mailbox_id=task:a", "", 200, &subs)
		if len(subs.Subscriptions) != 1 || subs.Subscriptions[0].CursorSeq != 1 || subs.Subscriptions[0].Unread != 2 {
			t.Fatalf("toggle changed subscription: %+v", subs)
		}
	}
	const del = "/v1/rss/delete"
	busRequest(t, s, del, `{"source_id":"  "}`, 400, nil)
	busRequest(t, s, del, `{"source_id":"missing"}`, 404, nil)
	s.SetFenced(true)
	busRequest(t, s, del, `{"source_id":"source"}`, 503, nil)
	s.SetFenced(false)
	if _, err := s.store.UpsertSubscription(t.Context(), model.UpsertSubscriptionRequest{
		MailboxID: "task:a", TopicID: "rss:source", WakeMode: model.WakeModeAlways,
	}); err != nil {
		t.Fatal(err)
	}
	before := deliverySnapshot(t, s.store)
	select {
	case <-s.store.RSSNotify():
	default:
	}
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- serveBusRequest(s, "/v1/rss/poll-now", `{"source_id":"source"}`) }()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("poll did not reach feed server")
	}
	var deletion model.DeleteRSSSourceResponse
	busRequest(t, s, del, `{"source_id":" source "}`, 200, &deletion)
	if !deletion.Deleted || deletion.SourceID != "source" {
		t.Fatalf("delete: %+v", deletion)
	}
	select {
	case <-s.store.RSSNotify():
	default:
		t.Fatal("missing RSS change notification")
	}
	unblock()
	w := <-done
	var result model.PollRSSResponse
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &result) != nil || len(result.Results) != 1 ||
		result.Results[0].FetchedItems != 1 || result.Results[0].InsertedItems != 0 || result.Results[0].WakeTickets != 0 || result.Results[0].Error != "" {
		t.Fatalf("stale poll: %d %s", w.Code, w.Body)
	}
	busRequest(t, s, del, `{"source_id":"source"}`, 404, nil)
	if !reflect.DeepEqual(before, deliverySnapshot(t, s.store)) {
		t.Fatal("deletion or stale poll changed delivery history")
	}
	var added model.UpsertRSSSourceResponse
	busRequest(t, s, "/v1/rss/upsert", fmt.Sprintf(`{"feed_url":%q}`, feed.URL), 200, &added)
	if added.Source.SourceID == "source" || added.Source.TopicID == "rss:source" {
		t.Fatal("re-adding the URL reused the deleted source")
	}
}
