package hub

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

// Exercise the independent daemon over its actual transport. Stop only the Hub claim
// loop so that tests own the leases and can compare stable snapshots over HTTP.
func TestBusAdminRealDaemon(t *testing.T) {
	dir, err := os.MkdirTemp("", "w2a-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	bin := filepath.Join(dir, "h8o-busd.exe")
	cmd := exec.Command("go", "build", "-o", bin, "./cmd/h8o-busd")
	cmd.Dir = filepath.Join("..", "..", "busd")
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build busd: %s (%v)", output, err)
	}
	for name, config := range map[string]string{
		"machines.yaml": `schemaVersion: 1
machines:
  mac-node: {transport: remote_ws, capabilities: [primary-dev]}
  aux-node: {transport: remote_ws, capabilities: [deploy-node]}
  deploy-vps: {transport: ssh_outbound, capabilities: [deploy-node]}
`,
		"projects.yaml": `schemaVersion: 1
projects:
  orbit:
    displayName: "Orbit"
    repoIdentity: "folder:orbit"
    defaultCapability: primary-dev
    defaultAdapter: agy
    anchors:
      primary-dev: {machine: mac-node, repoPath: /home/orbit/project}
  archived: {displayName: Archived, repoIdentity: "folder:archived"}
  standalone: {displayName: Standalone, repoIdentity: "folder:standalone"}
`,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(config), 0600); err != nil {
			t.Fatal(err)
		}
	}
	start := func() (*Server, func()) {
		t.Helper()
		db, err := store.Open(t.Context(), filepath.Join(dir, "hub.sqlite"))
		if err != nil {
			t.Fatal(err)
		}
		cfg := protocol.DefaultHubConfig()
		cfg.DataDir, cfg.ConfigDir, cfg.DevToken = dir, dir, "test"
		s, err := NewServer(t.Context(), ServerOptions{HubConfig: cfg, Store: db, BusBin: bin})
		if err != nil {
			_ = db.Close()
			t.Fatal(err)
		}
		stop := sync.OnceFunc(func() {
			s.Shutdown()
			_ = db.Close()
		})
		t.Cleanup(stop)
		if err := s.bus.Start(t.Context()); err != nil {
			t.Fatal(err)
		}
		s.bus.loopCancel()
		s.bus.loopWG.Wait()
		return s, stop
	}
	first, stop := start()
	configureWebhookSource(t, first)
	stop()

	s, _ := start()
	for _, id := range []string{"alpha", "beta", "gates"} {
		if _, err := s.store.WriteDB().Exec(`INSERT INTO tasks(task_id,project_id,title,goal,required_capability,state,created_by,created_at,updated_at)
				VALUES(?,'orbit',?,'Test','primary-dev','done','human',1,1)`, id, "Title "+id); err != nil {
			t.Fatal(err)
		}
		if err := s.bus.SyncTaskFromStoreErr(t.Context(), id); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("passive", func(t *testing.T) { checkPassiveAdmin(t, s) })
	t.Run("RSS", func(t *testing.T) { checkRSSAdmin(t, s) })
	t.Run("HMAC", func(t *testing.T) { checkWebhookAdmin(t, s) })
	t.Run("gates", func(t *testing.T) { checkGateAdmin(t, s) })
}

func configureWebhookSource(t *testing.T, s *Server) {
	if _, err := s.store.WriteDB().Exec(`UPDATE projects SET archived=1 WHERE project_id='archived'`); err != nil {
		t.Fatal(err)
	}
	for _, invalid := range []string{
		`"mode":"inbox","meta":{"spawn":{}}`,
		`"mode":"immediate","target_mailbox":"user","meta":{"spawn":{}}`,
		`"mode":"immediate","target_mailbox":"spawn:","meta":{"spawn":{}}`,
		`"mode":"immediate","target_mailbox":"spawn:missing","meta":{"spawn":{}}`,
		`"mode":"immediate","target_mailbox":"spawn:archived","meta":{"spawn":{}}`,
		`"mode":"immediate","target_mailbox":"spawn:_scratch","meta":{"spawn":{}}`,
		`"mode":"immediate","target_mailbox":"spawn:_pa","meta":{"spawn":{}}`,
		`"mode":"immediate","target_mailbox":"spawn:orbit","meta":{"spawn":{"machineId":"unknown"}}`,
		`"mode":"immediate","target_mailbox":"spawn:standalone","meta":{"spawn":{"machineId":"deploy-vps","adapter":"codex"}}`,
		`"mode":"immediate","target_mailbox":"spawn:standalone","meta":{"spawn":{"machineId":"aux-node"}}`,
		`"mode":"immediate","target_mailbox":"spawn:orbit","meta":{"spawn":{"adapter":"ssh_deploy"}}`,
		`"mode":"immediate","target_mailbox":"spawn:orbit","meta":{"spawn":{"adapter":"manual"}}`,
		`"mode":"immediate","target_mailbox":"spawn:orbit","meta":{"spawn":{"adapter":"unknown"}}`,
	} {
		raw := callBusAdmin(t, s, "POST", "webhooks", `{"source_id":"invalid","secret_hmac":"test-value",`+invalid+"}", 400, nil)
		if !strings.Contains(raw, "ERR_INVALID_INPUT") || strings.Contains(raw, "test-value") {
			t.Fatalf("invalid spawn: %s", raw)
		}
	}
	config := `{"source_id":"build","secret_hmac":"test-value","mode":"immediate","target_mailbox":"spawn:orbit",
			"meta":{"spawn":{"machineId":"mac-node","adapter":"codex","effort":"high","title":"Configured","tags":[" build ","build"],"unknown":"private"},"ignored":"private"}}`
	for _, body := range []string{config,
		`{"source_id":"build","mode":"immediate","target_mailbox":"spawn:orbit","enabled":false}`,
		`{"source_id":"build","mode":"immediate","target_mailbox":"spawn:orbit","enabled":true}`,
	} {
		var source store.WebhookSourceRecord
		raw := callBusAdmin(t, s, "POST", "webhooks", body, 200, &source)
		if strings.Contains(raw, "test-value") || strings.Contains(raw, "secret_hmac") || strings.Contains(raw, "private") ||
			!source.HasSecret || source.Meta == nil || source.Meta.Spawn.Title != "Configured" || len(source.Meta.Spawn.Tags) != 1 {
			t.Fatalf("bad webhook metadata response: %s", raw)
		}
	}
}

func daemonSnapshotHash(t *testing.T, b *BusBridge) [32]byte {
	t.Helper()
	status, raw, err := b.doRawJSON(t.Context(), "GET", "/v1/admin/snapshot", nil)
	if err != nil || status != 200 || len(raw) == 0 {
		t.Fatalf("snapshot: %d %v", status, err)
	}
	return sha256.Sum256(raw)
}

func checkPassiveAdmin(t *testing.T, s *Server) {
	ctx := t.Context()
	say := func(id, body string, quiet bool) busSayResponse {
		t.Helper()
		resp, err := s.bus.Say(ctx, busSayRequest{ToMailboxID: id, FromMailboxID: "user", Body: body, NoWake: quiet, Priority: "urgent"})
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}
	claim := func(ack bool) busWakeTicket {
		t.Helper()
		got, err := s.bus.ClaimWake(ctx, busClaimWakeRequest{HostID: busOrbitHostID, LeaseOwner: "hub-node", LeaseMs: 30000, Limit: 1})
		if err != nil || len(got.Tickets) != 1 {
			t.Fatalf("claim: %+v %v", got, err)
		}
		ticket := got.Tickets[0]
		if ack {
			if err := s.bus.AckWake(ctx, ticket.TicketID, ticket.LeaseOwner, ticket.LeaseSeq, true); err != nil {
				t.Fatal(err)
			}
		}
		return ticket
	}
	var old busSayResponse
	for range 105 {
		old = say("task:alpha", "read earlier", false)
		claim(true)
	}
	const subscribe = `{"action":"subscribe","mailbox_id":"task:beta","topic_id":"news","wake_mode":"match","wake_filter":"severity:urgent"}`
	callBusAdmin(t, s, "POST", "subscribe", subscribe, 200, nil)
	for i, sev := range []string{"info", "urgent", "info"} {
		if err := s.bus.doJSON(ctx, nil, "POST", "/v1/events/ingest", busIngestEventRequest{
			TopicID: "news", Title: fmt.Sprintf("Item %d", i), Severity: sev, DedupKey: fmt.Sprint(i),
		}, nil); err != nil {
			t.Fatal(err)
		}
	}
	// Only the middle feed item is consumed, so the cursor cannot advance.
	settled := claim(true)
	callBusAdmin(t, s, "POST", "subscribe", subscribe, 200, nil)
	quiet := say("task:alpha", "quiet body", true)
	loud := say("task:alpha", "new body", false)
	lease := claim(false)
	pending := say("task:beta", "pending body", false)
	if _, err := s.bus.HookCheck(ctx, "task:alpha", false); err != nil {
		t.Fatal(err)
	}
	before := daemonSnapshotHash(t, s.bus)
	var out protocol.BusBackplaneResponse
	raw := callBusAdmin(t, s, "GET", "backplane", "", 200, &out)
	if !out.BusStatus.Healthy || out.BusStatus.Fenced == nil || *out.BusStatus.Fenced || len(out.Unavailable) > 0 ||
		*out.Counts.Pending != 1 || *out.Counts.Leased != 1 || *out.Counts.Failed != 0 ||
		len(out.WakeTickets) != 2 || out.WakeTickets[0].TicketID != pending.WakeTicketID || out.WakeTickets[1].TicketID != lease.TicketID ||
		out.WakeTickets[1].TaskTitle != "Title alpha" || out.WakeTickets[0].ProjectTitle != "Orbit" || strings.Contains(raw, "body") ||
		len(out.Subscriptions) != 1 || out.Subscriptions[0].CursorSeq != 0 || out.Subscriptions[0].CursorLag != 2 {
		t.Fatalf("actual daemon backplane: %s", raw)
	}
	var history protocol.BusBackplaneResponse
	callBusAdmin(t, s, "GET", "backplane?includeSettled=1&ticketLimit=1&feedLimit=1", "", 200, &history)
	if len(history.WakeTickets) != 3 || history.WakeTickets[2].TicketID != settled.TicketID ||
		len(history.RecentFeedItems) != 1 || history.RecentFeedItems[0].Title != "Item 2" {
		t.Fatalf("latest history: %+v", history)
	}
	var page protocol.BusMessagePeekResponse
	callBusAdmin(t, s, "GET", "messages/peek?mailboxId=task:alpha&limit=1", "", 200, &page)
	if len(page.Messages) != 1 || page.Messages[0].MsgID != quiet.Message.MsgID || !page.Messages[0].NoWake || page.RemainingUnread != 2 {
		t.Fatalf("first page: %+v", page)
	}
	callBusAdmin(t, s, "GET", fmt.Sprintf("messages/peek?mailboxId=task:alpha&afterSeq=%d&limit=100", page.Messages[0].MsgSeq), "", 200, &page)
	if len(page.Messages) != 1 || page.Messages[0].MsgID != loud.Message.MsgID || page.Messages[0].NoWake || page.RemainingUnread != 2 {
		t.Fatalf("next page: %+v", page)
	}
	callBusAdmin(t, s, "GET", "messages/peek?mailboxId=task:alpha&msgId="+old.Message.MsgID, "", 200, &page)
	if len(page.Messages) != 1 || page.Messages[0].State != "read" || page.RemainingUnread != 2 {
		t.Fatalf("exact peek: %+v", page)
	}
	callBusAdmin(t, s, "GET", "messages/peek?mailboxId=task:beta&msgId="+old.Message.MsgID, "", 200, &page)
	if len(page.Messages) != 0 || page.Messages == nil {
		t.Fatalf("cross-mailbox peek: %+v", page)
	}
	for _, filter := range []string{"?topic_id=news", "?mailbox_id=task:beta&topic_id=news"} {
		var subs busSubscriptionsResponse
		callBusAdmin(t, s, "GET", "subscriptions"+filter, "", 200, &subs)
		if len(subs.Subscriptions) != 1 || subs.Subscriptions[0].Unread != 2 {
			t.Fatalf("sparse subscription: %+v", subs)
		}
	}
	if err := s.bus.SetFence(ctx, true); err != nil {
		t.Fatal(err)
	}
	var fenced protocol.BusBackplaneResponse
	callBusAdmin(t, s, "GET", "backplane", "", 200, &fenced)
	if !fenced.BusStatus.Healthy || !*fenced.BusStatus.Fenced || len(fenced.Unavailable) > 0 {
		t.Fatalf("fenced: %+v", fenced)
	}
	callBusAdmin(t, s, "GET", "messages/peek?mailboxId=task:alpha", "", 200, &page)
	callBusAdmin(t, s, "GET", "subscriptions", "", 200, nil)
	callBusAdmin(t, s, "DELETE", "rss/unknown", "", 503, nil)
	if err := s.bus.SetFence(ctx, false); err != nil {
		t.Fatal(err)
	}
	if before != daemonSnapshotHash(t, s.bus) {
		t.Fatal("administrative reads changed the daemon snapshot")
	}
	callBusAdmin(t, s, "POST", "subscribe", `{"action":"unsubscribe","mailbox_id":"task:beta","topic_id":"news"}`, 200, nil)
	var inactive busSubscriptionsResponse
	callBusAdmin(t, s, "GET", "subscriptions?topic_id=news", "", 200, &inactive)
	if len(inactive.Subscriptions) != 0 {
		t.Fatal("inactive subscription visible by default")
	}
	callBusAdmin(t, s, "GET", "subscriptions?topic_id=news&include_inactive=1", "", 200, &inactive)
	if len(inactive.Subscriptions) != 1 || inactive.Subscriptions[0].Active || inactive.Subscriptions[0].Unread != 3 {
		t.Fatalf("unsubscribe did not clear sparse consumption: %+v", inactive)
	}
}

func checkRSSAdmin(t *testing.T, s *Server) {
	feed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `<rss version="2.0"><channel><title>Channel</title><item><guid>seed</guid><title>Item</title></item></channel></rss>`)
	}))
	defer feed.Close()
	var cursor int64
	for i, enabled := range []bool{true, false, true} {
		body := fmt.Sprintf(`{"action":"upsert","source_id":"admin","title":"Channel","feed_url":%q,"poll_interval_sec":7200,"enabled":%t}`, feed.URL, enabled)
		var upsert struct {
			Source struct {
				Enabled  bool `json:"enabled"`
				Interval int  `json:"poll_interval_sec"`
			} `json:"source"`
		}
		callBusAdmin(t, s, "POST", "rss", body, 200, &upsert)
		if upsert.Source.Enabled != enabled || upsert.Source.Interval != 7200 {
			t.Fatalf("RSS toggle: %+v", upsert)
		}
		if i == 0 {
			callBusAdmin(t, s, "POST", "subscribe", `{"action":"subscribe","mailbox_id":"task:beta","topic_id":"rss:admin","topic_kind":"rss","wake_mode":"never"}`, 200, nil)
			callBusAdmin(t, s, "POST", "rss", `{"action":"poll_now","source_id":"admin"}`, 200, nil)
			pulled, err := s.bus.PullNews(t.Context(), busPullNewsRequest{MailboxID: "task:beta", TopicID: "rss:admin"})
			if err != nil || len(pulled.Items) != 1 {
				t.Fatalf("initial RSS item: %+v %v", pulled, err)
			}
			cursor = pulled.Items[0].ItemSeq
		}
		var subs busSubscriptionsResponse
		callBusAdmin(t, s, "GET", "subscriptions?topic_id=rss:admin", "", 200, &subs)
		if len(subs.Subscriptions) != 1 || subs.Subscriptions[0].CursorSeq != cursor {
			t.Fatalf("RSS cursor: %+v", subs)
		}
	}
	callBusAdmin(t, s, "DELETE", "rss/%20", "", 400, nil)
	var deleted struct {
		SourceID string `json:"source_id"`
		Deleted  bool   `json:"deleted"`
	}
	callBusAdmin(t, s, "DELETE", "rss/admin", "", 200, &deleted)
	if deleted.SourceID != "admin" || !deleted.Deleted {
		t.Fatalf("bad delete response: %+v", deleted)
	}
	callBusAdmin(t, s, "DELETE", "rss/admin", "", 404, nil)
	var subs busSubscriptionsResponse
	callBusAdmin(t, s, "GET", "subscriptions?topic_id=rss:admin", "", 200, &subs)
	if len(subs.Subscriptions) != 1 || subs.Subscriptions[0].CursorSeq != cursor {
		t.Fatalf("deleted subscription: %+v", subs)
	}
}

func checkWebhookAdmin(t *testing.T, s *Server) {
	var list struct {
		Webhooks []store.WebhookSourceRecord `json:"webhooks"`
	}
	raw := callBusAdmin(t, s, "GET", "webhooks", "", 200, &list)
	if len(list.Webhooks) != 1 || list.Webhooks[0].Meta == nil || list.Webhooks[0].Meta.Spawn.Title != "Configured" ||
		strings.Contains(raw, "test-value") || strings.Contains(raw, "secret_hmac") {
		t.Fatalf("reopened webhook sources: %s", raw)
	}
	send := func(source, secret, delivery string, want int) busSayResponse {
		t.Helper()
		const body = `{"title":"Build","summary":"Run checks","spawn":{"adapter":"agy","model":"payload-model","title":"Payload","config":{"mode":"invalid"}},"envelope":{"tier":"forged"}}`
		mac := hmac.New(sha256.New, []byte(secret))
		_, _ = mac.Write([]byte(body))
		req := httptest.NewRequest("POST", "/api/hooks/"+source, strings.NewReader(body))
		req.Header.Set("X-Orbit-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
		req.Header.Set("X-Orbit-Delivery", delivery)
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, req)
		if w.Code != want || strings.Contains(w.Body.String(), "test-value") {
			t.Fatalf("webhook: %d %s", w.Code, w.Body)
		}
		var resp busSayResponse
		if want == http.StatusUnauthorized {
			if !strings.Contains(w.Body.String(), "ERR_WEBHOOK_SIGNATURE") {
				t.Fatalf("missing signature error: %s", w.Body)
			}
			return resp
		}
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		return resp
	}
	send("build", "wrong", "signed", 401)
	resp := send("build", "test-value", "signed", 200)
	cfg := extractSpawnConfigFromMeta(resp.Message.Meta)
	envelope, ok := parseBusMessageEnvelope(resp.Message.Meta)
	if !ok || envelope.Tier != "system" || envelope.TraceID == "" || resp.Message.FromMailboxID != "webhook:build" ||
		resp.Message.ToMailboxID != "spawn:orbit" || cfg.Title != "Configured" || cfg.Adapter != protocol.AdapterCodex ||
		cfg.MachineID != "mac-node" || !reflect.DeepEqual(cfg.Tags, []string{"build"}) ||
		!reflect.DeepEqual(cfg.Config, map[string]string{"thought_level": "high"}) || resp.WakeTicketID == "" {
		t.Fatalf("configured spawn mixed with payload or lost identity: %s", resp.Message.Meta)
	}
	if !send("build", "test-value", "signed", 200).Deduplicated {
		t.Fatal("delivery was not deduplicated")
	}
	callBusAdmin(t, s, "POST", "webhooks", `{"source_id":"build","mode":"immediate","target_mailbox":"spawn:orbit","meta":{"spawn":{}}}`, 200, nil)
	empty := extractSpawnConfigFromMeta(send("build", "test-value", "empty", 200).Message.Meta)
	if empty.Adapter != "" || empty.Title != "" || len(empty.Config) != 0 {
		t.Fatalf("empty binding was not authoritative: %+v", empty)
	}
	callBusAdmin(t, s, "POST", "webhooks", `{"source_id":"build","mode":"immediate","target_mailbox":"spawn:orbit","meta":{}}`, 200, nil)
	legacy := extractSpawnConfigFromMeta(send("build", "test-value", "legacy", 200).Message.Meta)
	if legacy.Title != "Payload" || legacy.Config["model"] != "payload-model" {
		t.Fatalf("legacy payload lost: %+v", legacy)
	}
	callBusAdmin(t, s, "POST", "webhooks", `{"source_id":"build","mode":"inbox","topic_id":"webhook:build"}`, 200, nil)
	callBusAdmin(t, s, "POST", "subscribe", `{"action":"subscribe","mailbox_id":"task:gates","topic_id":"webhook:build","wake_mode":"always"}`, 200, nil)
	send("build", "test-value", "inbox", 200)
	var out protocol.BusBackplaneResponse
	callBusAdmin(t, s, "GET", "backplane", "", 200, &out)
	if len(out.RecentFeedItems) == 0 || out.RecentFeedItems[0].TopicID != "webhook:build" {
		t.Fatalf("missing inbox item: %+v", out.RecentFeedItems)
	}
	for _, ticket := range out.WakeTickets {
		if ticket.MailboxID == "task:gates" {
			t.Fatal("inbox-only webhook woke a subscriber")
		}
	}
}

func checkGateAdmin(t *testing.T, s *Server) {
	callBusAdmin(t, s, "PUT", "presence", `{"status":"sleeping"}`, 200, nil)
	for _, body := range []string{
		`{"target_mailbox":"task:gates","required_facts":["build"],"wake_prompt":"First"}`,
		`{"target_mailbox":"task:gates","required_facts":["build"],"not_during_presence":["sleeping"],"wake_prompt":"Second"}`,
	} {
		callBusAdmin(t, s, "POST", "gates", body, 201, nil)
	}
	signal := func(updated, triggered int) {
		t.Helper()
		var result struct {
			Updated   int                    `json:"updated"`
			Triggered []store.WakeGateRecord `json:"triggered"`
		}
		callBusAdmin(t, s, "POST", "gates/signal", `{"fact":"build","evidence":"ok"}`, 200, &result)
		if result.Updated != updated || len(result.Triggered) != triggered {
			t.Fatalf("shared fact: %+v", result)
		}
	}
	signal(2, 1)
	signal(1, 0)
	var out protocol.BusBackplaneResponse
	callBusAdmin(t, s, "GET", "backplane", "", 200, &out)
	if out.Counts.Armed != 1 || out.WakeGates[0].SatisfiedFacts["build"] != "ok" || !out.WakeGates[1].BusDelivered {
		t.Fatalf("presence did not hold the second gate: %+v", out.WakeGates)
	}
	callBusAdmin(t, s, "PUT", "presence", `{"status":"online"}`, 200, nil)
	signal(0, 0)
	callBusAdmin(t, s, "GET", "backplane", "", 200, &out)
	if out.Counts.Armed != 0 || len(out.WakeGates) != 2 || !out.WakeGates[0].BusDelivered || !out.WakeGates[1].BusDelivered {
		t.Fatalf("both gates must have been delivered: %+v", out.WakeGates)
	}
	var page protocol.BusMessagePeekResponse
	callBusAdmin(t, s, "GET", "messages/peek?mailboxId=task:gates", "", 200, &page)
	if len(page.Messages) != 2 || !strings.Contains(page.Messages[0].Body, "First") || !strings.Contains(page.Messages[1].Body, "Second") {
		t.Fatalf("expected one delivery per gate: %+v", page)
	}
}
