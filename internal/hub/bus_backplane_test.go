package hub

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

const adminBusPath = "/api/v1/bus/"

func callBusAdmin(t *testing.T, s *Server, method, path, body string, status int, dest any) string {
	t.Helper()
	r := httptest.NewRequest(method, adminBusPath+path, strings.NewReader(body))
	r.RemoteAddr = "127.0.0.1:5000"
	r.Header.Set("X-Orbit-Request", "1")
	r.Header.Set("X-Orbit-Dev-Token", "test")
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	if w.Code != status {
		t.Fatalf("%s %s: got %d, want %d: %s", method, path, w.Code, status, w.Body)
	}
	if dest != nil {
		if err := json.Unmarshal(w.Body.Bytes(), dest); err != nil {
			t.Fatalf("%s: %v: %s", path, err, w.Body)
		}
	}
	return w.Body.String()
}

func TestBackplaneAuthParametersDisabledAndStoreFailure(t *testing.T) {
	t.Parallel()
	s := newTransportHub(t)
	s.bus.cfg.DisableAutoBus = true
	if err := s.bus.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, endpoint := range []struct{ method, path string }{
		{"GET", "backplane"}, {"GET", "messages/peek?mailboxId=task:a"}, {"GET", "subscriptions"}, {"DELETE", "rss/source"},
	} {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(endpoint.method, adminBusPath+endpoint.path, nil)
		r.RemoteAddr = "127.0.0.1:5000"
		r.Header.Set("X-Orbit-Request", "1")
		s.Handler().ServeHTTP(w, r)
		if w.Code != 401 {
			t.Fatalf("unauthenticated %s: %d", endpoint.path, w.Code)
		}
		if endpoint.path != "backplane" {
			raw := callBusAdmin(t, s, endpoint.method, endpoint.path, "", 503, nil)
			if !strings.Contains(raw, "ERR_BUS_UNAVAILABLE") {
				t.Fatalf("disabled: %s", raw)
			}
		}
	}
	for _, path := range []string{
		"backplane?includeSettled=true", "backplane?includeSettled=2", "backplane?includeSettled=",
		"backplane?feedLimit=0", "backplane?feedLimit=101", "backplane?ticketLimit=201",
		"backplane?ticketLimit=0", "backplane?ticketLimit=-1", "backplane?ticketLimit=bad",
		"backplane?ticketLimit=1&ticketLimit=2", "backplane?feedLimit=1.5", "backplane?state=failed",
		"messages/peek", "messages/peek?mailboxId=%20", "messages/peek?mailboxId=a&afterSeq=-1",
		"messages/peek?mailboxId=a&afterSeq=9223372036854775808", "messages/peek?mailboxId=a&afterSeq=",
		"messages/peek?mailboxId=a&limit=0", "messages/peek?mailboxId=a&limit=101",
		"messages/peek?mailboxId=a&msgId=", "messages/peek?mailboxId=a&msgId=b&limit=1",
		"messages/peek?mailboxId=a&msgId=b&afterSeq=0", "messages/peek?mailboxId=a&peek=0",
		"subscriptions?include_inactive=true", "subscriptions?include_inactive=2",
	} {
		if raw := callBusAdmin(t, s, "GET", path, "", 400, nil); !strings.Contains(raw, "ERR_INVALID_INPUT") {
			t.Fatalf("%s: %s", path, raw)
		}
	}
	if _, err := s.store.CreateWakeGate(t.Context(), store.CreateWakeGateParams{
		TargetMailbox: "user", RequiredFacts: []string{"ready"}, WakePrompt: "private",
	}); err != nil {
		t.Fatal(err)
	}
	var disabled protocol.BusBackplaneResponse
	raw := callBusAdmin(t, s, "GET", "backplane?feedLimit=100&ticketLimit=200&includeSettled=0", "", 200, &disabled)
	if disabled.BusStatus.Enabled || disabled.BusStatus.Healthy || disabled.BusStatus.Fenced != nil ||
		disabled.Counts.Armed != 1 || len(disabled.WakeGates) != 1 || disabled.Presence.Status != protocol.WorkspacePresenceOnline ||
		!slices.Equal(disabled.Unavailable, []string{"wakeTickets", "mailboxes", "subscriptions", "schedules", "recentFeedItems", "rss"}) ||
		disabled.WakeTickets == nil || disabled.Mailboxes == nil || disabled.RecentFeedItems == nil || disabled.Subscriptions == nil || disabled.Schedules == nil ||
		strings.Contains(raw, ":null") || strings.Contains(raw, `"pending":`) || strings.Contains(raw, "rssFailing") {
		t.Fatalf("disabled backplane contract: %s", raw)
	}
	if _, err := s.store.WriteDB().Exec("DROP TABLE wake_gates"); err != nil {
		t.Fatal(err)
	}
	if raw := callBusAdmin(t, s, "GET", "backplane", "", 500, nil); !strings.Contains(raw, "ERR_BUS_BACKPLANE") {
		t.Fatalf("store error: %s", raw)
	}
}

func attachTestDaemon(t *testing.T, s *Server, handler http.HandlerFunc) {
	t.Helper()
	daemon := httptest.NewServer(handler)
	t.Cleanup(daemon.Close)
	s.bus.enabled = true
	s.bus.baseURL = daemon.URL
	s.bus.httpClient = daemon.Client()
	s.bus.token = "test-only"
}

func TestBackplaneParallelSamplesAndDegradation(t *testing.T) {
	t.Parallel()
	s := newTransportHub(t)
	if err := s.store.WithWriteTx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.Exec(`
			INSERT INTO projects(project_id,display_name,repo_identity,mirror_bare_path,config_json,updated_at)
			 VALUES('orbit','Orbit','folder:orbit','','{}',1);
			INSERT INTO tasks(task_id,project_id,title,goal,required_capability,state,created_by,created_at,updated_at)
			 VALUES('worker','orbit','Live title','Delivery','primary-dev','done','human',1,1);
			INSERT INTO machines(machine_id,transport_mode,status,capabilities_json,updated_at)
			 VALUES('mac-node','remote_ws','online','[]',1),('aux-node','remote_ws','offline','[]',1),
			        ('deploy-vps','ssh_outbound','offline','[]',1);
			INSERT INTO attempts(attempt_id,task_id,project_id,attempt_no,machine_id,adapter,trigger_kind,state,lease_token,lease_expires_at,started_at)
			 VALUES('linked','worker','orbit',1,'mac-node','agy','initial','succeeded','',0,1),
			       ('latest','worker','orbit',2,'mac-node','agy','followup','failed','',0,2);
			INSERT INTO pa_action_receipts(idempotency_key,action,param_hash,result_json,created_at)
			 VALUES('bus_wake:t4','bus_wake','linked','{}',1);`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	conn := newRunnerConn("mac-node", "sample", nil, nil, nil)
	s.runners.register(conn)
	defer s.runners.unregister(conn)
	zero := 0
	s.runners.recordSpool(conn, "sample", &zero, nil)

	var probes, reads atomic.Int32
	var failure atomic.Value
	failure.Store("")
	ready := make(chan struct{})
	attachTestDaemon(t, s, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.Header.Get("Authorization") != "Bearer test-only" {
			t.Errorf("wrong daemon operation: %s %s", r.Method, r.URL)
		}
		q := r.URL.Query()
		if r.URL.Path == "/v1/healthz" {
			probes.Add(1)
			if failure.Load() == r.URL.Path {
				http.Error(w, "/home/orbit/private.sock https://orbit.example.ts.net Bearer test-only", 503)
				return
			}
			fmt.Fprint(w, `{"status":"ok","pid":77,"instance_id":"snapshot","fenced":true}`)
			return
		}
		// All six reads must reach the server before any response is released.
		if reads.Add(1) == 6 {
			ctx, cancel := context.WithTimeout(r.Context(), time.Second)
			defer cancel()
			if _, err := s.store.SetWorkspacePresence(ctx, protocol.WorkspacePresenceAway, "round"); err != nil {
				t.Errorf("Hub writer was blocked during daemon HTTP: %v", err)
			}
			close(ready)
		}
		select {
		case <-ready:
		case <-r.Context().Done():
			return
		}
		if failure.Load() == r.URL.Path {
			http.Error(w, "private error", 503)
			return
		}
		switch r.URL.Path {
		case "/v1/wake/list":
			if q.Get("view") != "backplane" || q.Get("include_settled") != "1" || q.Get("limit") != "17" || q.Get("host_id") != busOrbitHostID {
				t.Errorf("wake query: %v", q)
			}
			fmt.Fprint(w, `{"counts":{"pending":88,"leased":0,"failed":3},"tickets":[
				{"ticket_id":"t1","mailbox_id":"task:worker","state":"pending","priority":"urgent","reason":"direct_message","available_at_ms":12,"updated_at":22,"summary":"private body"},
				{"ticket_id":"t2","mailbox_id":"spawn:orbit","state":"leased","lease_until_ms":333},
				{"ticket_id":"t3","mailbox_id":"task:gone","state":"failed","last_error":"failed","attempts":5},
				{"ticket_id":"t4","mailbox_id":"task:worker","state":"acked","feed_seqs":[900,899],"msg_ids":["private-id"]}]}`)
		case "/v1/mailboxes/list":
			if q.Get("stats") != "1" || q.Get("host_id") != busOrbitHostID || q.Get("lifecycle") != "active" {
				t.Errorf("mailboxes query: %v", q)
			}
			fmt.Fprint(w, `{"mailboxes":[{"mailbox_id":"task:worker","title":"Old title","unread_direct":2,"presence":"idle","wake_policy":"auto","machine_id":"mac-node"},
				{"mailbox_id":"task:gone","title":"Stale","unread_direct":0},{"mailbox_id":"spawn:orbit","unread_direct":0}]}`)
		case "/v1/subscriptions/list":
			if q.Get("all") != "1" || q.Get("host_id") != busOrbitHostID || q.Has("mailbox_id") {
				t.Errorf("subscription query: %v", q)
			}
			fmt.Fprint(w, `{"subscriptions":[{"mailbox_id":"task:worker","topic_id":"z","cursor_seq":18,"active":true,"unread":2},
				{"mailbox_id":"task:worker","topic_id":"a","active":true,"wake_mode":"always","wake_filter":"build"}]}`)
		case "/v1/schedules/list":
			if q.Get("state") != "active" {
				t.Errorf("schedules query: %v", q)
			}
			fmt.Fprint(w, `{"schedules":[{"schedule_id":"sc1","owner_mailbox_id":"task:worker","target_kind":"direct","target_id":"task:worker","rule_kind":"interval","interval_sec":300,"priority":"normal","title":"Watch CI","body":"Check CI","state":"active","next_run_at":5000,"run_count":1,"max_runs":0}]}`)
		case "/v1/topics/recent":
			if q.Get("limit") != "7" {
				t.Errorf("feed query: %v", q)
			}
			fmt.Fprint(w, `{"items":[{"item_seq":900,"topic_id":"z","severity":"important","title":"Latest","published_at":6,"dedup_key":"item","summary":"private feed"}]}`)
		case "/v1/rss/list":
			if q.Get("enabled_only") != "1" {
				t.Errorf("rss query: %v", q)
			}
			fmt.Fprint(w, `{"sources":[{"consecutive_failures":2},{"consecutive_failures":3},{"consecutive_failures":4}]}`)
		default:
			t.Errorf("unexpected call: %s", r.URL)
		}
	})
	const path = "backplane?ticketLimit=17&feedLimit=7&includeSettled=1"
	var out protocol.BusBackplaneResponse
	raw := callBusAdmin(t, s, "GET", path, "", 200, &out)
	if probes.Load() != 1 || reads.Load() != 6 || out.Unavailable == nil || len(out.Unavailable) != 0 ||
		!out.BusStatus.Healthy || out.BusStatus.Mode != "url" || out.BusStatus.PID != 77 || out.BusStatus.InstanceID != "snapshot" ||
		out.BusStatus.Fenced == nil || !*out.BusStatus.Fenced || out.SampledAt <= 0 || strings.Contains(raw, "private") ||
		strings.Contains(raw, "http://") || strings.Contains(raw, ":null") {
		t.Fatalf("round well-formedness: %s", raw)
	}
	if len(out.Schedules) != 1 || out.Schedules[0].ScheduleID != "sc1" ||
		out.Schedules[0].TaskTitle != "Live title" || out.Schedules[0].ProjectID != "orbit" || out.Schedules[0].ProjectTitle != "Orbit" {
		t.Fatalf("schedules projection: %+v", out.Schedules)
	}
	if *out.Counts.Pending != 88 || *out.Counts.Leased != 0 || *out.Counts.Failed != 3 || *out.Counts.RSSFailing != 2 ||
		out.WakeTickets[0].ProjectID != "orbit" || out.WakeTickets[0].TaskTitle != "Live title" ||
		out.WakeTickets[1].ProjectTitle != "Orbit" || out.WakeTickets[1].LeaseUntilMs != 333 ||
		out.WakeTickets[2].ProjectID != "" || out.WakeTickets[2].Attempts != 5 || out.RecentFeedItems[0].ItemSeq != 900 {
		t.Fatalf("counts, titles or items: %s", raw)
	}
	if ticket := out.WakeTickets[3]; !slices.Equal(ticket.FeedTitles, []string{"Latest"}) ||
		len(ticket.Runs) != 1 || ticket.Runs[0].AttemptID != "linked" || ticket.Runs[0].State != protocol.AttemptSucceeded {
		t.Fatalf("expected the delivered turn, independent of later activity: %+v", ticket)
	}
	if out.Mailboxes[0].Title != "Orbit" || out.Mailboxes[1].Title != "task:gone" || out.Mailboxes[2].Title != "Live title" ||
		*out.Mailboxes[0].ActiveSubscriptions != 0 || *out.Mailboxes[0].CursorLag != 0 || *out.Mailboxes[2].ActiveSubscriptions != 2 ||
		*out.Mailboxes[2].CursorLag != 2 || out.Subscriptions[0].TopicID != "a" || out.Subscriptions[0].CursorLag != 0 ||
		out.Subscriptions[1].CursorLag != 2 {
		t.Fatalf("mailbox aggregation: %s", raw)
	}
	if len(out.RunnerSpools) != 2 || out.RunnerSpools[0].MachineID != "aux-node" || out.RunnerSpools[0].SampledAt != nil ||
		!out.RunnerSpools[1].Connected || out.RunnerSpools[1].SampledAt == nil || *out.RunnerSpools[1].BusSpoolPending != 0 ||
		out.RunnerSpools[1].OutboxPending != nil {
		t.Fatalf("runner samples: %s", raw)
	}
	for endpoint, section := range map[string]string{
		"/v1/wake/list": "wakeTickets", "/v1/subscriptions/list": "subscriptions", "/v1/schedules/list": "schedules",
		"/v1/mailboxes/list": "mailboxes", "/v1/topics/recent": "recentFeedItems", "/v1/rss/list": "rss",
	} {
		failure.Store(endpoint)
		var degraded protocol.BusBackplaneResponse
		raw := callBusAdmin(t, s, "GET", path, "", 200, &degraded)
		if !degraded.BusStatus.Healthy || !slices.Equal(degraded.Unavailable, []string{section}) ||
			(degraded.Counts.Pending == nil) != (section == "wakeTickets") ||
			(degraded.Counts.Leased == nil) != (section == "wakeTickets") || (degraded.Counts.Failed == nil) != (section == "wakeTickets") ||
			(degraded.Counts.RSSFailing == nil) != (section == "rss") || (len(degraded.Mailboxes) == 0) != (section == "mailboxes") ||
			(len(degraded.RecentFeedItems) == 0) != (section == "recentFeedItems") || (len(degraded.Subscriptions) == 0) != (section == "subscriptions") ||
			(len(degraded.Schedules) == 0) != (section == "schedules") ||
			strings.Contains(raw, "private") {
			t.Fatalf("partial %s: %s", section, raw)
		}
		if section == "subscriptions" && (degraded.Mailboxes[0].ActiveSubscriptions != nil || degraded.Mailboxes[0].CursorLag != nil) {
			t.Fatalf("unobserved subscription stats: %s", raw)
		}
	}
	failure.Store("/v1/healthz")
	var failed protocol.BusBackplaneResponse
	raw = callBusAdmin(t, s, "GET", path, "", 200, &failed)
	if probes.Load() != 8 || reads.Load() != 42 || !failed.BusStatus.Enabled || failed.BusStatus.Healthy || failed.BusStatus.Fenced != nil ||
		failed.BusStatus.Error == "" || len(failed.Unavailable) != 6 || failed.Presence.Status != protocol.WorkspacePresenceAway ||
		strings.Contains(raw, "test-only") || strings.Contains(raw, "private") || strings.Contains(raw, "http") || strings.Contains(raw, "Bearer") {
		t.Fatalf("probe count, redaction or Hub-only data: %s", raw)
	}
}

func TestBackplaneTimeoutAndProbeDefaults(t *testing.T) {
	t.Parallel()
	s := newTransportHub(t)
	attachTestDaemon(t, s, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/healthz":
			fmt.Fprint(w, `{"status":"ok"}`)
		case "/v1/topics/recent":
			<-r.Context().Done()
		case "/v1/subscriptions/list":
			fmt.Fprint(w, `{"subscriptions":[]}`)
		case "/v1/schedules/list":
			fmt.Fprint(w, `{"schedules":[]}`)
		case "/v1/rss/list":
			fmt.Fprint(w, `{"sources":[]}`)
		case "/v1/mailboxes/list":
			fmt.Fprint(w, `{"mailboxes":[]}`)
		case "/v1/wake/list":
			fmt.Fprint(w, `{"tickets":[],"counts":{"pending":0,"leased":0,"failed":0}}`)
		}
	})
	s.bus.socketPath = "/home/orbit/private.sock"
	s.bus.managed = true
	s.bus.procPID = 123
	var out protocol.BusBackplaneResponse
	start := time.Now()
	raw := callBusAdmin(t, s, "GET", "backplane", "", 200, &out)
	if elapsed := time.Since(start); elapsed < 2800*time.Millisecond || elapsed > 5*time.Second {
		t.Fatalf("round timeout: %s", elapsed)
	}
	if out.BusStatus.Mode != "socket" || !out.BusStatus.Managed || out.BusStatus.PID != 123 ||
		out.BusStatus.Fenced == nil || *out.BusStatus.Fenced || !slices.Equal(out.Unavailable, []string{"recentFeedItems"}) ||
		out.Counts.RSSFailing == nil || *out.Counts.RSSFailing != 0 || strings.Contains(raw, "private") {
		t.Fatalf("health defaults: %s", raw)
	}
}

func TestBusAdminReadRequestsAreStrictlyPassive(t *testing.T) {
	t.Parallel()
	s := newTransportHub(t)
	var calls atomic.Int32
	attachTestDaemon(t, s, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		switch r.URL.Path {
		case "/v1/messages/read":
			var req map[string]any
			if r.Method != "POST" || json.NewDecoder(r.Body).Decode(&req) != nil {
				t.Error("bad peek request")
			}
			want := map[string]any{"mailbox_id": "task:a", "peek": true}
			if req["msg_id"] != nil {
				want["msg_id"] = "old"
			} else {
				want["include_read"] = false
				want["after_seq"] = float64(0)
				want["limit"] = float64(20)
			}
			if !reflect.DeepEqual(req, want) {
				t.Errorf("unsafe peek: %v", req)
			}
			fmt.Fprint(w, `{"messages":[{"msg_seq":5,"msg_id":"old","from_mailbox_id":"task:b","reply_to_msg_id":"ref","body":"message","state":"read","meta":{"no_wake":true,"private":true},"created_at":9}],"remaining_unread":6}`)
		case "/v1/subscriptions/list":
			q := r.URL.Query()
			if r.Method != "GET" || q.Get("mailbox_id") != "task:a" || q.Get("include_inactive") != "1" || q.Has("all") || q.Has("topic_id") {
				t.Errorf("subscription query: %v", q)
			}
			fmt.Fprint(w, `{"subscriptions":[{"mailbox_id":"task:a","topic_id":"ci","active":false},{"mailbox_id":"task:a","topic_id":"ci:other","active":true}]}`)
		default:
			t.Errorf("unexpected daemon request: %s", r.URL)
		}
	})
	for _, suffix := range []string{"", "&msgId=old"} {
		var out protocol.BusMessagePeekResponse
		raw := callBusAdmin(t, s, "GET", "messages/peek?mailboxId=task%3Aa"+suffix, "", 200, &out)
		if len(out.Messages) != 1 || !out.Messages[0].NoWake || out.Messages[0].ReplyToMsgID != "ref" ||
			out.RemainingUnread != 6 || strings.Contains(raw, "private") {
			t.Fatalf("peek mapping: %s", raw)
		}
	}
	var subs busSubscriptionsResponse
	callBusAdmin(t, s, "GET", "subscriptions?mailbox_id=task%3Aa&topic_id=ci&include_inactive=1", "", 200, &subs)
	if len(subs.Subscriptions) != 1 || subs.Subscriptions[0].TopicID != "ci" || subs.Subscriptions[0].Active {
		t.Fatalf("exact filter: %+v", subs)
	}
	callBusAdmin(t, s, "GET", "subscriptions?mailbox_id=task%3Aa&topic_id=missing&include_inactive=1", "", 200, &subs)
	if subs.Subscriptions == nil || len(subs.Subscriptions) != 0 || calls.Load() != 4 {
		t.Fatalf("empty list or extra calls: %+v", subs)
	}
}

func TestBackplaneStatusMissingHealth(t *testing.T) {
	t.Parallel()
	st := backplaneStatus(map[string]any{"enabled": true, "healthy": true})
	if !st.Enabled || !st.Healthy || st.Fenced != nil {
		t.Fatalf("unexpected status on missing health struct: %+v", st)
	}
}

func TestBusOfflineArchiveDeleteDirtySyncAndTombstoneClear(t *testing.T) {
	t.Parallel()
	s := newTransportHub(t)
	ctx := t.Context()
	if err := s.store.WithWriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec(`INSERT INTO projects(project_id,display_name,repo_identity,mirror_bare_path,config_json,updated_at) VALUES('orbit','Orbit','folder:orbit','','{}',1)`)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	// 1. Permanently disabled bus (DisableAutoBus=true, not configured): must not enqueue dirty tasks.
	s.bus.cfg.DisableAutoBus = true
	disabledTask, err := s.store.CreateTask(ctx, store.CreateTaskParams{ProjectID: "orbit", Goal: "Disabled bus archive"})
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodPost, "/api/tasks/"+disabledTask.Task.TaskID+"/archive", strings.NewReader(`{}`))
	r.RemoteAddr = "127.0.0.1:5000"
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("X-Orbit-Request", "1")
	r.Header.Set("X-Orbit-Dev-Token", "test")
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("archive disabled-bus task: %d %s", w.Code, w.Body.String())
	}
	if len(s.bus.dirtySyncTasks) != 0 {
		t.Fatalf("disabled bus must not record dirty sync tasks, got %v", s.bus.dirtySyncTasks)
	}

	// 2. Configured bus temporarily offline: archive tree + permanent delete both enqueue dirty syncs.
	s.bus.configured = true
	s.bus.enabled = false

	parentRes, err := s.store.CreateTask(ctx, store.CreateTaskParams{ProjectID: "orbit", Goal: "Parent offline archive"})
	if err != nil {
		t.Fatal(err)
	}
	childRes, err := s.store.CreateTask(ctx, store.CreateTaskParams{
		ProjectID: "orbit", ParentTaskID: parentRes.Task.TaskID, Goal: "Child offline archive",
	})
	if err != nil {
		t.Fatal(err)
	}
	deletedRes, err := s.store.CreateTask(ctx, store.CreateTaskParams{ProjectID: "orbit", Goal: "Offline delete"})
	if err != nil {
		t.Fatal(err)
	}

	for _, call := range []struct{ method, path, body string }{
		{http.MethodPost, "/api/tasks/" + parentRes.Task.TaskID + "/archive", `{}`},
		{http.MethodDelete, "/api/tasks/" + deletedRes.Task.TaskID, ""},
	} {
		req := httptest.NewRequest(call.method, call.path, strings.NewReader(call.body))
		req.RemoteAddr = "127.0.0.1:5000"
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Orbit-Request", "1")
		req.Header.Set("X-Orbit-Dev-Token", "test")
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s %s: got %d: %s", call.method, call.path, rec.Code, rec.Body.String())
		}
	}

	for _, id := range []string{parentRes.Task.TaskID, childRes.Task.TaskID, deletedRes.Task.TaskID} {
		if _, ok := s.bus.dirtySyncTasks[id]; !ok {
			t.Fatalf("expected task %s in dirtySyncTasks while busd offline, got %v", id, s.bus.dirtySyncTasks)
		}
	}

	// 3. Reconnect busd: transient error on deleted tombstone keeps it dirty, retry succeeds and clears dirty marker.
	var failDeletedOnce atomic.Bool
	failDeletedOnce.Store(true)
	upserts := map[string]int{}
	var upsertMu atomic.Int32
	deletedMB := taskMailboxID(deletedRes.Task.TaskID)
	upsertsCh := make(chan busUpsertMailboxRequest, 16)
	attachTestDaemon(t, s, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/mailboxes/upsert" {
			http.Error(w, "unexpected path", http.StatusNotFound)
			return
		}
		var req busUpsertMailboxRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if req.MailboxID == deletedMB && failDeletedOnce.CompareAndSwap(true, false) {
			http.Error(w, "transient busd error", http.StatusServiceUnavailable)
			return
		}
		upsertMu.Add(1)
		upsertsCh <- req
		fmt.Fprint(w, `{"mailbox":{"mailbox_id":"`+req.MailboxID+`"}}`)
	})

	s.bus.FlushDirtyTaskSyncs(ctx)
	if _, stillDirty := s.bus.dirtySyncTasks[deletedRes.Task.TaskID]; !stillDirty {
		t.Fatalf("expected deleted task to remain dirty after transient upsert failure")
	}
	if _, stillDirty := s.bus.dirtySyncTasks[parentRes.Task.TaskID]; stillDirty {
		t.Fatalf("expected archived parent to clear dirty after successful flush")
	}
	if _, stillDirty := s.bus.dirtySyncTasks[childRes.Task.TaskID]; stillDirty {
		t.Fatalf("expected archived child to clear dirty after successful flush")
	}

	// Second flush retries only the deleted tombstone and clears it permanently.
	s.bus.FlushDirtyTaskSyncs(ctx)
	if len(s.bus.dirtySyncTasks) != 0 {
		t.Fatalf("expected all dirty tasks cleared after retry, remaining: %v", s.bus.dirtySyncTasks)
	}

	// Third flush must be a complete no-op (no re-upsert of deleted tombstone).
	beforeNoop := upsertMu.Load()
	s.bus.FlushDirtyTaskSyncs(ctx)
	if afterNoop := upsertMu.Load(); afterNoop != beforeNoop {
		t.Fatalf("expected 0 upserts on subsequent flush after tombstone cleared, got +%d", afterNoop-beforeNoop)
	}

	close(upsertsCh)
	for req := range upsertsCh {
		upserts[req.MailboxID]++
		if req.Lifecycle == nil || *req.Lifecycle != "archived" || req.Presence == nil || *req.Presence != "idle" {
			t.Fatalf("expected archived/idle tombstone for %s, got lifecycle=%v presence=%v", req.MailboxID, req.Lifecycle, req.Presence)
		}
	}
	for _, id := range []string{parentRes.Task.TaskID, childRes.Task.TaskID, deletedRes.Task.TaskID} {
		mb := taskMailboxID(id)
		if upserts[mb] != 1 {
			t.Fatalf("expected exactly 1 archived upsert for %s, got %d", mb, upserts[mb])
		}
	}
}
