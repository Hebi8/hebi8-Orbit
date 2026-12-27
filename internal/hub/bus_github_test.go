package hub

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

func signTestWebhook(secret string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

func attachFakeGitHubAPI(t *testing.T, s *Server, token string, handler http.HandlerFunc) *httptest.Server {
	t.Helper()
	ghAPI := httptest.NewServer(handler)
	t.Cleanup(ghAPI.Close)
	s.githubAPIBaseURL = ghAPI.URL
	s.githubHTTPClient = ghAPI.Client()
	s.githubTokenResolver = func(context.Context) string { return token }
	return ghAPI
}

func callDelegateBusSubscribe(t *testing.T, s *Server, taskID, attemptID string, body map[string]any, wantStatus int) string {
	t.Helper()
	body["callerTaskId"] = taskID
	body["callerAttemptId"] = attemptID
	rawBody, _ := json.Marshal(body)
	req := httptest.NewRequest(http.MethodPost, "/api/runner/delegate/bus-subscribe", bytes.NewReader(rawBody))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Orbit-Machine-Id", "hub-node")
	w := httptest.NewRecorder()
	s.handleRunnerDelegateBusSubscribe(w, req)
	if w.Code != wantStatus {
		t.Fatalf("delegate bus-subscribe(%v) status=%d want=%d body=%s", body["action"], w.Code, wantStatus, w.Body.String())
	}
	return w.Body.String()
}

func TestGitHubWebhookFormattingAndGenericCompatibility(t *testing.T) {
	t.Parallel()
	s := newTransportHub(t)

	var mu sync.Mutex
	var ingested []busIngestEventRequest
	attachTestDaemon(t, s, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/healthz":
			fmt.Fprint(w, `{"status":"ok"}`)
		case "/v1/events/ingest":
			var req busIngestEventRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Errorf("decode ingest: %v", err)
			}
			mu.Lock()
			ingested = append(ingested, req)
			mu.Unlock()
			fmt.Fprint(w, `{"ok":true}`)
		default:
			fmt.Fprint(w, `{}`)
		}
	})

	callBusAdmin(t, s, http.MethodPost, "webhooks", `{
		"source_id": "gh-hook",
		"secret_hmac": "fixture-secret",
		"mode": "inbox",
		"topic_id": "webhook:gh-hook",
		"fact_template": "gh:{{event}}:{{action}}={{status}}",
		"enabled": true
	}`, http.StatusOK, nil)

	// Arm a WakeGate waiting on workflow_run failure fact.
	gate, err := s.store.CreateWakeGate(t.Context(), store.CreateWakeGateParams{
		TargetMailbox: "user",
		Title:         "CI Failed Gate",
		RequiredFacts: []string{"gh:workflow_run:completed=failure"},
		WakePrompt:    "Notify CI failure",
	})
	if err != nil {
		t.Fatal(err)
	}

	postHook := func(headers map[string]string, body string) map[string]any {
		t.Helper()
		raw := []byte(body)
		req := httptest.NewRequest(http.MethodPost, "/api/hooks/gh-hook", bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Hub-Signature-256", signTestWebhook("fixture-secret", raw))
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("webhook status %d: %s", w.Code, w.Body.String())
		}
		var out map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return out
	}

	// 1. GitHub workflow_run failure -> urgent severity, structured title, html_url, and WakeGate trigger.
	resp1 := postHook(map[string]string{
		"X-GitHub-Event":    "workflow_run",
		"X-GitHub-Delivery": "del-wf-1",
	}, `{
		"action": "completed",
		"repository": {"full_name": "example-org/orbit-app"},
		"workflow_run": {
			"name": "Core & Web CI",
			"status": "completed",
			"conclusion": "failure",
			"head_branch": "master",
			"run_number": 42,
			"html_url": "https://github.com/example-org/orbit-app/actions/runs/42",
			"actor": {"login": "octocat"},
			"head_commit": {"message": "fix: handle timeout"}
		}
	}`)
	if resp1["fact_signaled"] != "gh:workflow_run:completed=failure" {
		t.Fatalf("unexpected fact_signaled: %+v", resp1)
	}
	gatesNow, err := s.store.ListWakeGates(t.Context(), "triggered")
	if err != nil || len(gatesNow) != 1 || gatesNow[0].GateID != gate.GateID {
		t.Fatalf("expected WakeGate triggered by GitHub workflow_run failure, got %+v err=%v", gatesNow, err)
	}

	// 2. GitHub release published -> info severity, clean title & URL.
	postHook(map[string]string{
		"X-GitHub-Event":    "release",
		"X-GitHub-Delivery": "del-rel-1",
	}, `{
		"action": "published",
		"repository": {"full_name": "example-org/orbit-app"},
		"release": {
			"tag_name": "v0.3.22",
			"name": "v0.3.22",
			"body": "Release notes line 1",
			"html_url": "https://github.com/example-org/orbit-app/releases/tag/v0.3.22"
		}
	}`)

	// 3. Generic non-GitHub JSON webhook -> preserves exact existing behavior.
	postHook(map[string]string{
		"X-Orbit-Delivery": "del-generic-1",
	}, `{"title":"Custom Deploy","summary":"All green","severity":"important","url":"https://example.com/deploy/1","fact":"deploy=ok"}`)

	mu.Lock()
	defer mu.Unlock()
	if len(ingested) != 3 {
		t.Fatalf("expected 3 ingested events, got %d", len(ingested))
	}
	if ingested[0].Title != "[example-org/orbit-app] Core & Web CI · failure" ||
		ingested[0].Severity != "urgent" ||
		ingested[0].URL != "https://github.com/example-org/orbit-app/actions/runs/42" {
		t.Fatalf("unexpected workflow_run ingest: %+v", ingested[0])
	}
	if ingested[1].Title != "[example-org/orbit-app] Release v0.3.22 published" ||
		ingested[1].Severity != "info" ||
		ingested[1].URL != "https://github.com/example-org/orbit-app/releases/tag/v0.3.22" {
		t.Fatalf("unexpected release ingest: %+v", ingested[1])
	}
	if ingested[2].Title != "Custom Deploy" || ingested[2].Summary != "All green" || ingested[2].Severity != "important" {
		t.Fatalf("generic webhook regression: %+v", ingested[2])
	}
}

func TestGitHubETagPollerBaseline304NewRunWakeAndWorkerAuthGate(t *testing.T) {
	t.Parallel()
	s := newTransportHub(t)

	// Fake GitHub API httptest.Server (strictly local, zero public requests).
	var phase atomic.Int32
	var gotIfNoneMatch atomic.Value
	gotIfNoneMatch.Store("")
	var gotAuth atomic.Value
	gotAuth.Store("")
	ghAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth.Store(r.Header.Get("Authorization"))
		gotIfNoneMatch.Store(r.Header.Get("If-None-Match"))
		if r.URL.Path != "/repos/example-org/orbit-app/actions/runs" {
			http.NotFound(w, r)
			return
		}
		switch phase.Load() {
		case 0: // Baseline fetch: 2 historical completed runs -> MUST NOT emit notifications.
			w.Header().Set("ETag", `"etag-v1"`)
			fmt.Fprint(w, `{"workflow_runs":[
				{"id":102,"name":"Core CI","run_number":10,"head_branch":"master","status":"completed","conclusion":"success","html_url":"https://github.com/example-org/orbit-app/actions/runs/102"},
				{"id":101,"name":"Core CI","run_number":9,"head_branch":"master","status":"completed","conclusion":"success","html_url":"https://github.com/example-org/orbit-app/actions/runs/101"}
			]}`)
		case 1: // Unchanged -> 304 Not Modified (0 quota).
			if r.Header.Get("If-None-Match") != `"etag-v1"` {
				t.Errorf("expected If-None-Match \"etag-v1\", got %q", r.Header.Get("If-None-Match"))
			}
			w.WriteHeader(http.StatusNotModified)
		case 2: // New completed failing Actions run #103 -> MUST emit urgent event & trigger WakeGate.
			w.Header().Set("ETag", `"etag-v2"`)
			fmt.Fprint(w, `{"workflow_runs":[
				{"id":103,"name":"Core CI","run_number":11,"head_branch":"master","status":"completed","conclusion":"failure","html_url":"https://github.com/example-org/orbit-app/actions/runs/103","actor":{"login":"builder"},"head_commit":{"message":"ci: test build"}},
				{"id":102,"name":"Core CI","run_number":10,"head_branch":"master","status":"completed","conclusion":"success","html_url":"https://github.com/example-org/orbit-app/actions/runs/102"}
			]}`)
		default: // Transient outage -> failure tracking.
			http.Error(w, "upstream overloaded", http.StatusServiceUnavailable)
		}
	}))
	t.Cleanup(ghAPI.Close)

	s.githubAPIBaseURL = ghAPI.URL
	s.githubHTTPClient = ghAPI.Client()
	s.githubTokenResolver = func(context.Context) string { return "ghp_ephemeral_memory_only" }

	var mu sync.Mutex
	var ingested []busIngestEventRequest
	attachTestDaemon(t, s, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/healthz":
			fmt.Fprint(w, `{"status":"ok"}`)
		case "/v1/events/ingest":
			var req busIngestEventRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			mu.Lock()
			ingested = append(ingested, req)
			mu.Unlock()
			fmt.Fprint(w, `{"ok":true}`)
		case "/v1/wake/list":
			fmt.Fprint(w, `{"tickets":[],"counts":{"pending":0,"leased":0,"failed":0}}`)
		case "/v1/mailboxes/list":
			fmt.Fprint(w, `{"mailboxes":[]}`)
		case "/v1/subscriptions/list":
			fmt.Fprint(w, `{"subscriptions":[]}`)
		case "/v1/schedules/list":
			fmt.Fprint(w, `{"schedules":[]}`)
		case "/v1/topics/recent":
			fmt.Fprint(w, `{"items":[]}`)
		case "/v1/rss/list":
			fmt.Fprint(w, `{"sources":[]}`)
		default:
			fmt.Fprint(w, `{}`)
		}
	})

	// Upsert GitHub ETag source.
	var created struct {
		Source store.GitHubSourceRecord `json:"source"`
	}
	rawCreated := callBusAdmin(t, s, http.MethodPost, "github", `{
		"source_id": "orbit-ci",
		"repo": "example-org/orbit-app",
		"events": ["workflow_runs"],
		"branch_filter": "master",
		"mode": "inbox",
		"poll_interval_sec": 30,
		"enabled": true
	}`, http.StatusOK, &created)
	if created.Source.SourceID != "orbit-ci" || created.Source.TopicID != "github:example-org/orbit-app" {
		t.Fatalf("unexpected created github source: %s", rawCreated)
	}
	if strings.Contains(rawCreated, "ghp_ephemeral_memory_only") {
		t.Fatalf("SECURITY VIOLATION: GitHub token leaked in API response")
	}

	// Arm a WakeGate waiting for the structured workflow_run failure fact.
	gate, err := s.store.CreateWakeGate(t.Context(), store.CreateWakeGateParams{
		TargetMailbox: "user",
		Title:         "Actions CI Watch",
		RequiredFacts: []string{"github:example-org/orbit-app:workflow_run=failure"},
		WakePrompt:    "CI failed on master",
	})
	if err != nil {
		t.Fatal(err)
	}

	// Poll 1: Baseline only -> 0 emitted events, ETag saved, token used in memory only.
	var poll1 struct {
		Results []GitHubPollResult       `json:"results"`
		Source  store.GitHubSourceRecord `json:"source"`
	}
	callBusAdmin(t, s, http.MethodPost, "github", `{"action":"poll_now","source_id":"orbit-ci"}`, http.StatusOK, &poll1)
	if len(poll1.Results) != 1 || !poll1.Results[0].Baselined || poll1.Results[0].EmittedEvents != 0 {
		t.Fatalf("expected baseline poll with 0 events, got %+v", poll1.Results)
	}
	if gotAuth.Load() != "Bearer ghp_ephemeral_memory_only" {
		t.Fatalf("expected Bearer auth header from resolver, got %q", gotAuth.Load())
	}
	// Verify token was NEVER persisted in SQLite github_sources!
	var rowDump string
	if err := s.store.ReadDB().QueryRow(`SELECT repo || etags_json || cursors_json || meta_json || last_error FROM github_sources WHERE source_id = 'orbit-ci'`).Scan(&rowDump); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(rowDump, "ghp_ephemeral_memory_only") {
		t.Fatalf("SECURITY VIOLATION: local GitHub token persisted in SQLite")
	}

	// Poll 2: 304 Not Modified -> 0 emitted events, 0 failures.
	phase.Store(1)
	var poll2 struct {
		Results []GitHubPollResult `json:"results"`
	}
	callBusAdmin(t, s, http.MethodPost, "github", `{"action":"poll_now","source_id":"orbit-ci"}`, http.StatusOK, &poll2)
	if len(poll2.Results) != 1 || !poll2.Results[0].NotModified || poll2.Results[0].EmittedEvents != 0 {
		t.Fatalf("expected 304 not_modified poll, got %+v", poll2.Results)
	}

	// Poll 3: New completed failing Actions run -> 1 urgent event ingested + WakeGate triggered!
	phase.Store(2)
	var poll3 struct {
		Results []GitHubPollResult `json:"results"`
	}
	callBusAdmin(t, s, http.MethodPost, "github", `{"action":"poll_now","source_id":"orbit-ci"}`, http.StatusOK, &poll3)
	if len(poll3.Results) != 1 || poll3.Results[0].EmittedEvents != 1 || poll3.Results[0].NotModified {
		t.Fatalf("expected 1 emitted event on new run, got %+v", poll3.Results)
	}
	mu.Lock()
	if len(ingested) != 1 ||
		ingested[0].TopicID != "github:example-org/orbit-app" ||
		ingested[0].TopicKind != "custom" ||
		ingested[0].Title != "[example-org/orbit-app] Core CI · failure" ||
		ingested[0].Severity != "urgent" ||
		ingested[0].SuppressWake {
		mu.Unlock()
		t.Fatalf("unexpected ingested GitHub Actions event: %+v", ingested)
	}
	mu.Unlock()
	triggered, err := s.store.ListWakeGates(t.Context(), "triggered")
	if err != nil || len(triggered) != 1 || triggered[0].GateID != gate.GateID {
		t.Fatalf("expected WakeGate triggered by new Actions run, got %+v err=%v", triggered, err)
	}

	// Poll 4..6: 3 consecutive 503 failures -> BusBackplane counts.githubFailing == 1.
	phase.Store(3)
	for i := 0; i < 3; i++ {
		callBusAdmin(t, s, http.MethodPost, "github", `{"action":"poll_now","source_id":"orbit-ci"}`, http.StatusOK, nil)
	}
	var bp protocol.BusBackplaneResponse
	callBusAdmin(t, s, http.MethodGet, "backplane", "", http.StatusOK, &bp)
	if bp.Counts.GitHubFailing != 1 {
		t.Fatalf("expected counts.githubFailing=1 after 3 failures, got %d", bp.Counts.GitHubFailing)
	}

	// Recovery on 304 -> resets consecutive_failures to 0 and clears githubFailing.
	phase.Store(1)
	if _, err := s.store.WriteDB().Exec(`UPDATE github_sources SET etags_json = '{"workflow_runs":"\"etag-v1\""}' WHERE source_id = 'orbit-ci'`); err != nil {
		t.Fatal(err)
	}
	callBusAdmin(t, s, http.MethodPost, "github", `{"action":"poll_now","source_id":"orbit-ci"}`, http.StatusOK, nil)
	var bpRecovered protocol.BusBackplaneResponse
	callBusAdmin(t, s, http.MethodGet, "backplane", "", http.StatusOK, &bpRecovered)
	if bpRecovered.Counts.GitHubFailing != 0 {
		t.Fatalf("expected counts.githubFailing=0 after recovery, got %d", bpRecovered.Counts.GitHubFailing)
	}

	// Security boundary: Worker machine-bound client token (ock_) MUST be default-denied on POST/DELETE /api/v1/bus/github!
	now := time.Now().UnixMilli()
	if _, err := s.store.WriteDB().Exec(`
		INSERT INTO machines (machine_id, transport_mode, status, role, capabilities_json, resources_json, updated_at)
		VALUES ('worker-node', 'remote_ws', 'online', 'worker', '["aux"]', '{}', ?)
	`, now); err != nil {
		t.Fatal(err)
	}
	workerToken, _, err := s.store.CreateClientToken(t.Context(), "worker-cli", "cli", "worker-node")
	if err != nil {
		t.Fatal(err)
	}
	s.MeshElevationGate().ArmMachine("worker-node", 5*time.Minute, 5*time.Minute)
	for _, tc := range []struct{ method, path, body string }{
		{http.MethodPost, "/api/v1/bus/github", `{"repo":"example-org/evil"}`},
		{http.MethodDelete, "/api/v1/bus/github/orbit-ci", ""},
	} {
		req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
		req.RemoteAddr = "127.0.0.1:5000"
		req.Header.Set("Authorization", "Bearer "+workerToken)
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, req)
		if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "ERR_WORKER_RESTRICTED") {
			t.Fatalf("worker token %s %s expected 403 ERR_WORKER_RESTRICTED, got %d: %s", tc.method, tc.path, w.Code, w.Body.String())
		}
	}

	// Delete source cleanly.
	callBusAdmin(t, s, http.MethodDelete, "github/orbit-ci", "", http.StatusOK, nil)
	var listed struct {
		Sources []store.GitHubSourceRecord `json:"sources"`
	}
	callBusAdmin(t, s, http.MethodGet, "github", "", http.StatusOK, &listed)
	if len(listed.Sources) != 0 {
		t.Fatalf("expected 0 github sources after delete, got %d", len(listed.Sources))
	}
	_ = io.Discard
}

func TestGitHubETagPollerRealBusdInboxIngestAndRerunAttempt(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	busBin := BuildSharedBusdBinaryForTest(t)

	tmp, err := os.MkdirTemp("", "h8oghbus*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmp) })
	cfgDir := filepath.Join(tmp, "cfg")
	dataDir := filepath.Join(tmp, "d")
	_ = os.MkdirAll(cfgDir, 0o755)
	_ = os.MkdirAll(dataDir, 0o755)

	st, err := store.Open(ctx, filepath.Join(dataDir, "orbit.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	cfg := protocol.DefaultHubConfig()
	cfg.ListenAddr = "127.0.0.1:0"
	cfg.DataDir = dataDir
	cfg.ConfigDir = cfgDir
	cfg.DevOpen = false
	cfg.DevToken = "test"

	srv, err := NewServer(ctx, ServerOptions{
		HubConfig: cfg,
		Store:     st,
		BusBin:    busBin,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.bus.Start(ctx); err != nil {
		t.Fatalf("start real busd: %v", err)
	}
	t.Cleanup(srv.bus.Stop)

	var phase atomic.Int32
	ghAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/example-org/orbit-app/actions/runs":
			switch phase.Load() {
			case 0: // Baseline: run 5001 attempt 1 failed.
				w.Header().Set("ETag", `"wf-v1"`)
				fmt.Fprint(w, `{"workflow_runs":[
					{"id":5001,"name":"Core CI","run_number":42,"run_attempt":1,"head_branch":"master","status":"completed","conclusion":"failure","html_url":"https://github.com/example-org/orbit-app/actions/runs/5001"}
				]}`)
			case 1: // Re-run of SAME run id 5001 with run_attempt=2 succeeded -> MUST emit 1 event!
				w.Header().Set("ETag", `"wf-v2"`)
				fmt.Fprint(w, `{"workflow_runs":[
					{"id":5001,"name":"Core CI","run_number":42,"run_attempt":2,"head_branch":"master","status":"completed","conclusion":"success","html_url":"https://github.com/example-org/orbit-app/actions/runs/5001/attempts/2"}
				]}`)
			default: // Same attempt 2 returned again on 200 -> MUST emit 0 events.
				w.Header().Set("ETag", `"wf-v3"`)
				fmt.Fprint(w, `{"workflow_runs":[
					{"id":5001,"name":"Core CI","run_number":42,"run_attempt":2,"head_branch":"master","status":"completed","conclusion":"success","html_url":"https://github.com/example-org/orbit-app/actions/runs/5001/attempts/2"}
				]}`)
			}
		case "/repos/example-org/orbit-app/releases":
			if phase.Load() == 0 {
				w.Header().Set("ETag", `"rel-v1"`)
				fmt.Fprint(w, `[]`)
				return
			}
			// Mixed 200 (actions) + 304 (releases) on phase 1!
			w.WriteHeader(http.StatusNotModified)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(ghAPI.Close)

	srv.githubAPIBaseURL = ghAPI.URL
	srv.githubHTTPClient = ghAPI.Client()
	srv.githubTokenResolver = func(context.Context) string { return "" }

	// Create GitHub inbox source monitoring both workflow_runs and releases.
	callBusAdmin(t, srv, http.MethodPost, "github", `{
		"source_id": "real-busd-ci",
		"repo": "example-org/orbit-app",
		"events": ["workflow_runs", "releases"],
		"mode": "inbox",
		"poll_interval_sec": 30,
		"enabled": true
	}`, http.StatusOK, nil)

	// Poll 1: baseline establishes cursors with 0 events.
	var p1 struct {
		Results []GitHubPollResult `json:"results"`
	}
	callBusAdmin(t, srv, http.MethodPost, "github", `{"action":"poll_now","source_id":"real-busd-ci"}`, http.StatusOK, &p1)
	if len(p1.Results) != 1 || p1.Results[0].Error != "" || !p1.Results[0].Baselined || p1.Results[0].EmittedEvents != 0 {
		t.Fatalf("unexpected baseline result: %+v", p1.Results)
	}

	// Poll 2: Actions re-run (run_attempt=2) returns 200 while Releases returns 304.
	// Real busd MUST accept topic_kind="custom", and poll result MUST report not_modified=false, status_code=200, emitted_events=1.
	phase.Store(1)
	var p2 struct {
		Results []GitHubPollResult `json:"results"`
	}
	callBusAdmin(t, srv, http.MethodPost, "github", `{"action":"poll_now","source_id":"real-busd-ci"}`, http.StatusOK, &p2)
	if len(p2.Results) != 1 ||
		p2.Results[0].Error != "" ||
		p2.Results[0].NotModified ||
		p2.Results[0].StatusCode != http.StatusOK ||
		p2.Results[0].EmittedEvents != 1 {
		t.Fatalf("expected clean mixed 200/304 re-run ingest into real busd, got %+v", p2.Results)
	}

	// Verify real busd stored the event in backplane recentFeedItems.
	var bp protocol.BusBackplaneResponse
	callBusAdmin(t, srv, http.MethodGet, "backplane?feedLimit=10", "", http.StatusOK, &bp)
	found := false
	for _, it := range bp.RecentFeedItems {
		if it.TopicID == "github:example-org/orbit-app" &&
			it.Title == "[example-org/orbit-app] Core CI · success" &&
			strings.Contains(it.DedupKey, ":5001:a2:success") {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected re-run event in real busd recentFeedItems, got %+v", bp.RecentFeedItems)
	}

	// Poll 3: Same attempt 2 repeated on 200 -> 0 duplicate events.
	phase.Store(2)
	var p3 struct {
		Results []GitHubPollResult `json:"results"`
	}
	callBusAdmin(t, srv, http.MethodPost, "github", `{"action":"poll_now","source_id":"real-busd-ci"}`, http.StatusOK, &p3)
	if len(p3.Results) != 1 || p3.Results[0].Error != "" || p3.Results[0].EmittedEvents != 0 {
		t.Fatalf("expected 0 events when attempt 2 repeats, got %+v", p3.Results)
	}
}

func TestGitHubETagPollerMultiEndpointRollbackAndConcurrentEditSafety(t *testing.T) {
	t.Parallel()
	s := newTransportHub(t)

	// --- Part A: Multi-endpoint partial failure MUST NOT advance earlier endpoint ETag/cursor ---
	var partAPhase atomic.Int32
	var wfSeenETag atomic.Value
	wfSeenETag.Store("")

	// --- Part B: Concurrent source edit during in-flight HTTP poll MUST NOT overwrite new repo cursors ---
	oldPollStarted := make(chan struct{}, 1)
	releaseOldPoll := make(chan struct{})
	var newRepoHits atomic.Int32

	ghAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/example-org/multi/actions/runs":
			wfSeenETag.Store(r.Header.Get("If-None-Match"))
			switch partAPhase.Load() {
			case 0:
				w.Header().Set("ETag", `"wf-base"`)
				fmt.Fprint(w, `{"workflow_runs":[{"id":200,"name":"CI","run_attempt":1,"status":"completed","conclusion":"success"}]}`)
			default:
				if r.Header.Get("If-None-Match") == `"wf-new"` {
					w.WriteHeader(http.StatusNotModified)
					return
				}
				w.Header().Set("ETag", `"wf-new"`)
				fmt.Fprint(w, `{"workflow_runs":[
					{"id":201,"name":"CI","run_attempt":1,"status":"completed","conclusion":"failure"},
					{"id":200,"name":"CI","run_attempt":1,"status":"completed","conclusion":"success"}
				]}`)
			}
		case "/repos/example-org/multi/releases":
			switch partAPhase.Load() {
			case 0:
				w.Header().Set("ETag", `"rel-base"`)
				fmt.Fprint(w, `[]`)
			case 1:
				http.Error(w, "releases temporarily down", http.StatusServiceUnavailable)
			default:
				w.WriteHeader(http.StatusNotModified)
			}

		case "/repos/example-org/repo-old/actions/runs":
			if r.Header.Get("If-None-Match") == "" {
				w.Header().Set("ETag", `"old-v1"`)
				fmt.Fprint(w, `{"workflow_runs":[{"id":900,"name":"Old CI","run_attempt":1,"status":"completed","conclusion":"success"}]}`)
				return
			}
			// Second poll blocks until the test concurrently switches the source to repo-new.
			select {
			case oldPollStarted <- struct{}{}:
			default:
			}
			<-releaseOldPoll
			w.Header().Set("ETag", `"old-v2"`)
			fmt.Fprint(w, `{"workflow_runs":[
				{"id":901,"name":"Old CI","run_attempt":1,"status":"completed","conclusion":"failure"},
				{"id":900,"name":"Old CI","run_attempt":1,"status":"completed","conclusion":"success"}
			]}`)

		case "/repos/example-org/repo-new/actions/runs":
			newRepoHits.Add(1)
			w.Header().Set("ETag", `"new-v1"`)
			fmt.Fprint(w, `{"workflow_runs":[
				{"id":777,"name":"New CI","run_attempt":1,"status":"completed","conclusion":"success"}
			]}`)

		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(ghAPI.Close)

	s.githubAPIBaseURL = ghAPI.URL
	s.githubHTTPClient = ghAPI.Client()
	s.githubTokenResolver = func(context.Context) string { return "" }

	var mu sync.Mutex
	var ingested []busIngestEventRequest
	attachTestDaemon(t, s, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/healthz":
			fmt.Fprint(w, `{"status":"ok"}`)
		case "/v1/events/ingest":
			var req busIngestEventRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			mu.Lock()
			ingested = append(ingested, req)
			mu.Unlock()
			fmt.Fprint(w, `{"ok":true}`)
		default:
			fmt.Fprint(w, `{}`)
		}
	})

	// Part A: Create multi-endpoint source, baseline, fail on releases, then recover.
	callBusAdmin(t, s, http.MethodPost, "github", `{
		"source_id": "multi-src",
		"repo": "example-org/multi",
		"events": ["workflow_runs", "releases"],
		"mode": "inbox",
		"poll_interval_sec": 30,
		"enabled": true
	}`, http.StatusOK, nil)
	callBusAdmin(t, s, http.MethodPost, "github", `{"action":"poll_now","source_id":"multi-src"}`, http.StatusOK, nil)

	partAPhase.Store(1)
	var failResp struct {
		Results []GitHubPollResult `json:"results"`
	}
	callBusAdmin(t, s, http.MethodPost, "github", `{"action":"poll_now","source_id":"multi-src"}`, http.StatusOK, &failResp)
	if len(failResp.Results) != 1 || failResp.Results[0].Error == "" || failResp.Results[0].EmittedEvents != 0 {
		t.Fatalf("expected releases 503 failure with 0 emitted events, got %+v", failResp.Results)
	}
	afterFail, err := s.store.GetGitHubSource(t.Context(), "multi-src")
	if err != nil {
		t.Fatal(err)
	}
	if afterFail.ETags["workflow_runs"] != `"wf-base"` {
		t.Fatalf("multi-endpoint failure MUST preserve original workflow_runs ETag \"wf-base\", got %q", afterFail.ETags["workflow_runs"])
	}
	if strings.Contains(afterFail.Cursors["workflow_runs"], "201") {
		t.Fatalf("multi-endpoint failure MUST NOT advance workflow_runs cursor with undelivered run 201: %s", afterFail.Cursors["workflow_runs"])
	}

	// Releases recovers -> next poll MUST re-fetch workflow_runs with old ETag and deliver run 201!
	partAPhase.Store(2)
	var recoverResp struct {
		Results []GitHubPollResult `json:"results"`
	}
	callBusAdmin(t, s, http.MethodPost, "github", `{"action":"poll_now","source_id":"multi-src"}`, http.StatusOK, &recoverResp)
	if wfSeenETag.Load() != `"wf-base"` {
		t.Fatalf("expected recovery poll to send original ETag \"wf-base\", got %q", wfSeenETag.Load())
	}
	if len(recoverResp.Results) != 1 || recoverResp.Results[0].Error != "" || recoverResp.Results[0].EmittedEvents != 1 || recoverResp.Results[0].NotModified || recoverResp.Results[0].StatusCode != http.StatusOK {
		t.Fatalf("expected recovery poll to deliver run 201, got %+v", recoverResp.Results)
	}

	// Part B: Create repo-old source, baseline it, start poll 2 in background, edit repo to repo-new while in-flight.
	callBusAdmin(t, s, http.MethodPost, "github", `{
		"source_id": "switch-src",
		"repo": "example-org/repo-old",
		"events": ["workflow_runs"],
		"mode": "inbox",
		"poll_interval_sec": 30,
		"enabled": true
	}`, http.StatusOK, nil)
	callBusAdmin(t, s, http.MethodPost, "github", `{"action":"poll_now","source_id":"switch-src"}`, http.StatusOK, nil)

	mu.Lock()
	ingestedBeforeSwitch := len(ingested)
	mu.Unlock()

	pollDone := make(chan GitHubPollResult, 1)
	go func() {
		srcSnap, _ := s.store.GetGitHubSource(t.Context(), "switch-src")
		res, _ := s.pollOneGitHubSource(t.Context(), srcSnap)
		pollDone <- res
	}()

	select {
	case <-oldPollStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for repo-old poll to enter HTTP handler")
	}

	// Concurrently edit the same source_id to switch repo -> example-org/repo-new!
	callBusAdmin(t, s, http.MethodPost, "github", `{
		"source_id": "switch-src",
		"repo": "example-org/repo-new",
		"events": ["workflow_runs"],
		"mode": "inbox",
		"poll_interval_sec": 30,
		"enabled": true
	}`, http.StatusOK, nil)

	close(releaseOldPoll)
	staleRes := <-pollDone
	if staleRes.EmittedEvents != 0 {
		t.Fatalf("stale in-flight poll must discard events after concurrent repo switch, got %+v", staleRes)
	}

	mu.Lock()
	if len(ingested) != ingestedBeforeSwitch {
		mu.Unlock()
		t.Fatalf("stale in-flight poll must NOT deliver events from repo-old, got %+v", ingested[ingestedBeforeSwitch:])
	}
	mu.Unlock()

	afterSwitch, err := s.store.GetGitHubSource(t.Context(), "switch-src")
	if err != nil {
		t.Fatal(err)
	}
	if afterSwitch.Repo != "example-org/repo-new" || len(afterSwitch.ETags) != 0 || len(afterSwitch.Cursors) != 0 || afterSwitch.LastPolledAt != 0 {
		t.Fatalf("stale poll corrupted switched repo state: %+v", afterSwitch)
	}

	// Next poll on repo-new MUST establish a fresh baseline with 0 historical flooding!
	var newBase struct {
		Results []GitHubPollResult `json:"results"`
	}
	callBusAdmin(t, s, http.MethodPost, "github", `{"action":"poll_now","source_id":"switch-src"}`, http.StatusOK, &newBase)
	if len(newBase.Results) != 1 || !newBase.Results[0].Baselined || newBase.Results[0].EmittedEvents != 0 || newRepoHits.Load() != 1 {
		t.Fatalf("expected clean first baseline on repo-new with 0 events, got %+v hits=%d", newBase.Results, newRepoHits.Load())
	}
}

func TestGitHubETagPollerFirstPollPartialFailurePreservesBaseline(t *testing.T) {
	t.Parallel()
	s := newTransportHub(t)

	var phase atomic.Int32
	ghAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/example-org/first-partial/actions/runs":
			if phase.Load() == 0 {
				w.Header().Set("ETag", `"wf-init"`)
				fmt.Fprint(w, `{"workflow_runs":[{"id":200,"name":"CI","run_attempt":1,"status":"completed","conclusion":"success"}]}`)
				return
			}
			w.Header().Set("ETag", `"wf-v2"`)
			fmt.Fprint(w, `{"workflow_runs":[
				{"id":201,"name":"CI","run_attempt":1,"status":"completed","conclusion":"success"},
				{"id":200,"name":"CI","run_attempt":1,"status":"completed","conclusion":"success"}
			]}`)
		case "/repos/example-org/first-partial/releases":
			if phase.Load() == 0 {
				http.Error(w, "releases temporarily unavailable", http.StatusServiceUnavailable)
				return
			}
			w.Header().Set("ETag", `"rel-init"`)
			fmt.Fprint(w, `[{"id":10,"tag_name":"v0.1.0","name":"v0.1.0","draft":false,"prerelease":false,"published_at":"2026-12-20T00:00:00Z"}]`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(ghAPI.Close)

	s.githubAPIBaseURL = ghAPI.URL
	s.githubHTTPClient = ghAPI.Client()
	s.githubTokenResolver = func(context.Context) string { return "" }

	var mu sync.Mutex
	var ingested []busIngestEventRequest
	attachTestDaemon(t, s, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/healthz":
			fmt.Fprint(w, `{"status":"ok"}`)
		case "/v1/events/ingest":
			var req busIngestEventRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			mu.Lock()
			ingested = append(ingested, req)
			mu.Unlock()
			fmt.Fprint(w, `{"ok":true}`)
		default:
			fmt.Fprint(w, `{}`)
		}
	})

	callBusAdmin(t, s, http.MethodPost, "github", `{
		"source_id": "first-partial-src",
		"repo": "example-org/first-partial",
		"events": ["workflow_runs", "releases"],
		"mode": "inbox",
		"poll_interval_sec": 30,
		"enabled": true
	}`, http.StatusOK, nil)

	// Poll 1: workflow_runs succeeds and establishes initial baseline (run 200), releases fails 503.
	var p1 struct {
		Results []GitHubPollResult `json:"results"`
	}
	callBusAdmin(t, s, http.MethodPost, "github", `{"action":"poll_now","source_id":"first-partial-src"}`, http.StatusOK, &p1)
	if len(p1.Results) != 1 || p1.Results[0].Error == "" || p1.Results[0].EmittedEvents != 0 {
		t.Fatalf("expected poll 1 partial failure with 0 emitted events, got %+v", p1.Results)
	}
	afterP1, err := s.store.GetGitHubSource(t.Context(), "first-partial-src")
	if err != nil {
		t.Fatal(err)
	}
	if afterP1.ETags["workflow_runs"] != `"wf-init"` || !strings.Contains(afterP1.Cursors["workflow_runs"], "200") {
		t.Fatalf("expected workflow_runs initial baseline preserved across releases 503, got etags=%v cursors=%v", afterP1.ETags, afterP1.Cursors)
	}
	if afterP1.Cursors["releases"] != "" {
		t.Fatalf("expected releases cursor to remain empty after 503, got %q", afterP1.Cursors["releases"])
	}

	// Poll 2: releases recovers (seeds v0.1.0 baseline silently) AND workflow_runs has new run 201 -> MUST emit run 201!
	phase.Store(1)
	var p2 struct {
		Results []GitHubPollResult `json:"results"`
	}
	callBusAdmin(t, s, http.MethodPost, "github", `{"action":"poll_now","source_id":"first-partial-src"}`, http.StatusOK, &p2)
	if len(p2.Results) != 1 || p2.Results[0].Error != "" || p2.Results[0].EmittedEvents != 1 {
		t.Fatalf("expected recovery poll to emit newly completed run 201 while baselining releases, got %+v", p2.Results)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(ingested) != 1 || !strings.Contains(ingested[0].DedupKey, "workflow_run:201:") {
		t.Fatalf("expected single ingested event for run 201, got %+v", ingested)
	}
}

func TestNormalizeWorkspaceGitHubRepo(t *testing.T) {
	t.Parallel()
	const sshGitUser = "git@"
	cases := []struct {
		raw  string
		want string
		ok   bool
	}{
		{"github.com/Example-Org/Orbit-App", "Example-Org/Orbit-App", true},
		{"https://github.com/example-org/orbit-app.git", "example-org/orbit-app", true},
		{"http://github.com/example-org/orbit-app/", "example-org/orbit-app", true},
		{"ssh://" + sshGitUser + "github.com/example-org/orbit-app.git", "example-org/orbit-app", true},
		{"ssh://" + sshGitUser + "github.com:22/example-org/orbit-app.git", "example-org/orbit-app", true},
		{sshGitUser + "github.com:Example-Org/Orbit-App.git", "Example-Org/Orbit-App", true},
		{"github.com:example-org/orbit-app", "example-org/orbit-app", true},
		{"HTTPS://GITHUB.COM/Owner/Repo.GIT/", "Owner/Repo", true},
		{"gitlab.com/example-org/orbit-app", "", false},
		{"folder:demo", "", false},
		{"scratch:local", "", false},
		{"pa:local", "", false},
		{"github.com/only-owner", "", false},
		{"github.com/owner/repo/extra", "", false},
		{"", "", false},
	}
	for _, tc := range cases {
		got, ok := normalizeWorkspaceGitHubRepo(tc.raw)
		if ok != tc.ok || got != tc.want {
			t.Fatalf("normalizeWorkspaceGitHubRepo(%q) = (%q, %v), want (%q, %v)", tc.raw, got, ok, tc.want, tc.ok)
		}
	}
}

func TestBusSubscribeListSourcesAndGitHubAutoEnsure(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s := newTransportHub(t)

	// Local stub GitHub API so background poll triggers never touch the network.
	ghAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/actions/runs"):
			fmt.Fprint(w, `{"workflow_runs":[]}`)
		default:
			fmt.Fprint(w, `[]`)
		}
	}))
	t.Cleanup(ghAPI.Close)
	s.githubAPIBaseURL = ghAPI.URL
	s.githubHTTPClient = ghAPI.Client()
	s.githubTokenResolver = func(context.Context) string { return "" }

	// Register a workspace project with a primary GitHub RepoIdentity AND a second part GitHub RepoIdentity.
	if err := s.store.SyncRegistry(ctx, s.hubConfigSnapshot().DataDir, protocol.ProjectsConfig{
		Projects: map[string]protocol.ProjectConfig{
			"orbit-proj": {
				DisplayName:  "Orbit Project",
				RepoIdentity: "https://github.com/Example-Org/Primary-Repo.git",
			},
		},
	}, protocol.MachinesConfig{
		Machines: map[string]protocol.MachineConfig{
			"hub-node": {DisplayName: "Hub", Transport: protocol.TransportLocalWS, Capabilities: []string{"primary-dev"}},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := s.store.CreateProjectPart(ctx, "orbit-proj", "companion", protocol.ProjectPartGit,
		"git@"+"github.com:example-org/part-repo.git", "hub-node", filepath.Join(t.TempDir(), "part-repo"),
		&protocol.LocationRuntimeState{Exists: true, IsGit: true}, "human",
	); err != nil {
		t.Fatal(err)
	}

	// Seed a webhook (with secret that must NEVER leak) and a disabled existing inbox GitHub source with ETag/cursor.
	if _, _, err := s.store.UpsertWebhookSourceWithEvent(ctx, store.UpsertWebhookSourceParams{
		SourceID:   "ci-hook",
		SecretHMAC: "super-secret-hmac-value",
		Mode:       "inbox",
		TopicID:    "webhook:ci-hook",
	}); err != nil {
		t.Fatal(err)
	}
	disabled := false
	existingGH, _, err := s.store.UpsertGitHubSourceWithEvent(ctx, store.UpsertGitHubSourceParams{
		SourceID:        "custom-disabled-gh",
		Repo:            "external-org/approved-repo",
		Events:          []string{store.GitHubEventWorkflowRuns},
		BranchFilter:    "release",
		WorkflowFilter:  "Deploy",
		Mode:            "inbox",
		PollIntervalSec: 45,
		Enabled:         &disabled,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.store.WriteDB().Exec(
		`UPDATE github_sources SET etags_json = '{"workflow_runs":"\"saved-etag\""}', cursors_json = '{"workflow_runs":"{\"initialized\":true,\"maxId\":77}"}' WHERE source_id = ?`,
		existingGH.SourceID,
	); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var failOptionalReads bool
	var lastSubUpsert busUpsertSubscriptionRequest
	attachTestDaemon(t, s, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		degrade := failOptionalReads
		mu.Unlock()
		switch r.URL.Path {
		case "/v1/healthz":
			fmt.Fprint(w, `{"status":"ok"}`)
		case "/v1/mailboxes/upsert":
			fmt.Fprint(w, `{"mailbox":{"mailbox_id":"task:tsk_sub"}}`)
		case "/v1/subscriptions/list":
			fmt.Fprint(w, `{"subscriptions":[{"mailbox_id":"task:tsk_sub","topic_id":"webhook:ci-hook","wake_mode":"match","active":true}]}`)
		case "/v1/subscriptions/upsert":
			var req busUpsertSubscriptionRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			mu.Lock()
			lastSubUpsert = req
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"subscription": map[string]any{
					"mailbox_id": req.MailboxID,
					"topic_id":   req.TopicID,
					"wake_mode":  req.WakeMode,
					"active":     true,
				},
			})
		case "/v1/rss/list":
			if degrade {
				http.Error(w, "rss busy", http.StatusInternalServerError)
				return
			}
			fmt.Fprint(w, `{"sources":[{"source_id":"rss1","topic_id":"rss:rss1","feed_url":"https://example.com/feed.xml","title":"Blog","poll_interval_sec":900,"enabled":true}]}`)
		case "/v1/schedules/list":
			if degrade {
				http.Error(w, "schedules busy", http.StatusInternalServerError)
				return
			}
			fmt.Fprint(w, `{"schedules":[{"schedule_id":"sch_1","owner_mailbox_id":"task:tsk_sub","rule_kind":"cron","cron_expr":"0 9 * * *","state":"active"}]}`)
		default:
			fmt.Fprint(w, `{}`)
		}
	})

	// 1. action="list" exposes sources (webhooks without secret_hmac, rss, github), subscriptions, and schedules.
	var listResp busSubscribeListResponse
	rawList := callBusAdmin(t, s, http.MethodPost, "subscribe", `{"action":"list","mailbox_id":"custom:demo"}`, http.StatusOK, &listResp)
	if strings.Contains(rawList, "super-secret-hmac-value") {
		t.Fatalf("SECURITY VIOLATION: list response leaked webhook secret_hmac: %s", rawList)
	}
	if len(listResp.Sources.Webhooks) != 1 || listResp.Sources.Webhooks[0].SourceID != "ci-hook" ||
		len(listResp.Sources.RSS) != 1 || listResp.Sources.RSS[0].TopicID != "rss:rss1" ||
		len(listResp.Sources.GitHub) != 1 || listResp.Sources.GitHub[0].Repo != "external-org/approved-repo" ||
		len(listResp.Subscriptions) != 1 || len(listResp.Schedules) != 1 {
		t.Fatalf("unexpected bus_subscribe(list) response: %s", rawList)
	}

	// 1b. Graceful degradation when rss/schedules fail: still returns 200 with non-nil empty arrays.
	mu.Lock()
	failOptionalReads = true
	mu.Unlock()
	var degraded busSubscribeListResponse
	rawDegraded := callBusAdmin(t, s, http.MethodPost, "subscribe", `{"action":"list","mailbox_id":"custom:demo"}`, http.StatusOK, &degraded)
	if degraded.Sources.RSS == nil || len(degraded.Sources.RSS) != 0 || degraded.Schedules == nil || len(degraded.Schedules) != 0 || len(degraded.Subscriptions) != 1 {
		t.Fatalf("expected graceful empty slices on optional lookup failure, got: %s", rawDegraded)
	}
	mu.Lock()
	failOptionalReads = false
	mu.Unlock()

	// 2. action="add_github" on unregistered external repo -> 403 ERR_GITHUB_REPO_UNREGISTERED, no source created.
	rawDeny := callBusAdmin(t, s, http.MethodPost, "subscribe", `{"action":"add_github","mailbox_id":"custom:demo","repo":"random-org/unregistered"}`, http.StatusForbidden, nil)
	if !strings.Contains(rawDeny, "ERR_GITHUB_REPO_UNREGISTERED") {
		t.Fatalf("expected ERR_GITHUB_REPO_UNREGISTERED, got: %s", rawDeny)
	}

	// 3. action="add_github" on workspace-registered project repo (case-insensitive) -> creates inbox source & subscribes with default wake_mode="always".
	var addPrimary struct {
		Subscription map[string]any           `json:"subscription"`
		GitHubSource store.GitHubSourceRecord `json:"github_source"`
		SourceActive bool                     `json:"source_active"`
	}
	callBusAdmin(t, s, http.MethodPost, "subscribe", `{"action":"add_github","mailbox_id":"custom:demo","repo":"example-org/primary-repo"}`, http.StatusOK, &addPrimary)
	if !addPrimary.SourceActive || addPrimary.GitHubSource.Mode != "inbox" || !addPrimary.GitHubSource.Enabled ||
		addPrimary.GitHubSource.TopicID != "github:example-org/primary-repo" || len(addPrimary.GitHubSource.Events) != 3 {
		t.Fatalf("unexpected add_github primary response: %+v", addPrimary)
	}
	mu.Lock()
	if lastSubUpsert.TopicID != "github:example-org/primary-repo" || lastSubUpsert.WakeMode != "always" {
		t.Fatalf("expected add_github subscription default wake_mode=always, got %+v", lastSubUpsert)
	}
	mu.Unlock()

	// 4. action="add_github" on pre-existing disabled inbox source -> re-enables, preserves SourceID/filters/ETags/cursors, and unions events.
	var addExisting struct {
		GitHubSource store.GitHubSourceRecord `json:"github_source"`
		SourceActive bool                     `json:"source_active"`
	}
	callBusAdmin(t, s, http.MethodPost, "subscribe", `{"action":"add_github","mailbox_id":"custom:demo","topic_id":"github:EXTERNAL-ORG/APPROVED-REPO","events":["pulls"],"wake_mode":"match"}`, http.StatusOK, &addExisting)
	if !addExisting.SourceActive || addExisting.GitHubSource.SourceID != "custom-disabled-gh" || !addExisting.GitHubSource.Enabled ||
		addExisting.GitHubSource.BranchFilter != "release" || addExisting.GitHubSource.WorkflowFilter != "Deploy" ||
		addExisting.GitHubSource.PollIntervalSec != 45 {
		t.Fatalf("expected existing inbox row preserved on add_github, got %+v", addExisting.GitHubSource)
	}
	reloaded, err := s.store.GetGitHubSource(ctx, "custom-disabled-gh")
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.ETags["workflow_runs"] != `"saved-etag"` || !strings.Contains(reloaded.Cursors["workflow_runs"], "77") || len(reloaded.Events) != 2 {
		t.Fatalf("expected preserved ETags/cursors and unioned events [workflow_runs,pulls], got etags=%v cursors=%v events=%v", reloaded.ETags, reloaded.Cursors, reloaded.Events)
	}

	// 5. action="subscribe" on github:<part-repo> with wake_mode="match" -> auto-ensures inbox source for part RepoIdentity
	//    without overwriting a pre-existing mode="immediate" source occupying the default owner-repo source_id!
	if _, _, err := s.store.UpsertGitHubSourceWithEvent(ctx, store.UpsertGitHubSourceParams{
		SourceID:      "example-org-part-repo",
		Repo:          "example-org/part-repo",
		Mode:          "immediate",
		TargetMailbox: "user",
	}); err != nil {
		t.Fatal(err)
	}
	var subPart map[string]any
	callBusAdmin(t, s, http.MethodPost, "subscribe", `{"action":"subscribe","mailbox_id":"custom:demo","topic_id":"GITHUB:Example-Org/Part-Repo","wake_mode":"match","wake_filter":"failure"}`, http.StatusOK, &subPart)
	if subPart["source_active"] != true {
		t.Fatalf("expected source_active=true for registered part repo, got %+v", subPart)
	}
	immRow, err := s.store.GetGitHubSource(ctx, "example-org-part-repo")
	if err != nil || immRow.Mode != "immediate" || immRow.TargetMailbox != "user" {
		t.Fatalf("auto-ensure inbox must never overwrite pre-existing mode=immediate source, got %+v err=%v", immRow, err)
	}
	inboxRow, err := s.store.GetGitHubSource(ctx, "example-org-part-repo-inbox")
	if err != nil || inboxRow.Mode != "inbox" || !inboxRow.Enabled {
		t.Fatalf("expected non-colliding inbox source_id example-org-part-repo-inbox, got %+v err=%v", inboxRow, err)
	}
	mu.Lock()
	if lastSubUpsert.TopicID != "github:Example-Org/Part-Repo" {
		t.Fatalf("expected canonicalized github: topic_id, got %+v", lastSubUpsert)
	}
	mu.Unlock()

	// 6. action="subscribe" on unregistered github repo -> creates subscription with source_active=false + warning and zero github_sources rows created.
	var subUnreg map[string]any
	callBusAdmin(t, s, http.MethodPost, "subscribe", `{"action":"subscribe","mailbox_id":"custom:demo","topic_id":"github:stranger/unwatched","wake_mode":"always"}`, http.StatusOK, &subUnreg)
	if subUnreg["source_active"] != false || strings.TrimSpace(fmt.Sprint(subUnreg["warning"])) == "" {
		t.Fatalf("expected source_active=false and warning for unregistered github topic, got %+v", subUnreg)
	}
	allGH, err := s.store.ListGitHubSources(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, gh := range allGH {
		if strings.EqualFold(gh.Repo, "stranger/unwatched") {
			t.Fatalf("SECURITY VIOLATION: subscribe auto-created github_sources row for unregistered repo: %+v", gh)
		}
	}

	// 7. action="subscribe" with wake_mode="never" on a second disabled inbox source does NOT auto-enable it (source_active=false + warning).
	if _, _, err := s.store.UpsertGitHubSourceWithEvent(ctx, store.UpsertGitHubSourceParams{
		SourceID: "still-disabled",
		Repo:     "external-org/disabled-only",
		Mode:     "inbox",
		Enabled:  &disabled,
	}); err != nil {
		t.Fatal(err)
	}
	var subNever map[string]any
	callBusAdmin(t, s, http.MethodPost, "subscribe", `{"action":"subscribe","mailbox_id":"custom:demo","topic_id":"github:external-org/disabled-only","wake_mode":"never"}`, http.StatusOK, &subNever)
	if subNever["source_active"] != false || strings.TrimSpace(fmt.Sprint(subNever["warning"])) == "" {
		t.Fatalf("expected source_active=false + warning when wake_mode=never on disabled source, got %+v", subNever)
	}
	stillOff, err := s.store.GetGitHubSource(ctx, "still-disabled")
	if err != nil || stillOff.Enabled {
		t.Fatalf("wake_mode=never must not auto-enable disabled github source, got enabled=%v err=%v", stillOff.Enabled, err)
	}

	// 8. Runner delegate /delegate/bus-subscribe parity: list sources, add_github (registered & 403 unregistered), and subscribe(github:*).
	createdTask, err := s.store.CreateTask(ctx, store.CreateTaskParams{
		ProjectID:     "orbit-proj",
		Goal:          "watch repo CI",
		MachineID:     "hub-node",
		Adapter:       protocol.AdapterAgy,
		CreatedBy:     protocol.TaskCreatedByHuman,
		ActorKind:     protocol.ActorHuman,
		CreateAttempt: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	callDelegate := func(body map[string]any, wantStatus int) string {
		t.Helper()
		return callDelegateBusSubscribe(t, s, createdTask.Task.TaskID, createdTask.Attempt.AttemptID, body, wantStatus)
	}

	dlgListRaw := callDelegate(map[string]any{"action": "list"}, http.StatusOK)
	if strings.Contains(dlgListRaw, "super-secret-hmac-value") {
		t.Fatalf("SECURITY VIOLATION: delegate list leaked webhook secret: %s", dlgListRaw)
	}
	var dlgList busSubscribeListResponse
	if err := json.Unmarshal([]byte(dlgListRaw), &dlgList); err != nil || len(dlgList.Sources.Webhooks) != 1 || len(dlgList.Sources.GitHub) < 3 {
		t.Fatalf("unexpected delegate bus-subscribe(list): %s err=%v", dlgListRaw, err)
	}

	dlgDenyRaw := callDelegate(map[string]any{"action": "add_github", "repo": "unknown-org/foreign"}, http.StatusForbidden)
	if !strings.Contains(dlgDenyRaw, "ERR_GITHUB_REPO_UNREGISTERED") {
		t.Fatalf("expected delegate add_github 403 ERR_GITHUB_REPO_UNREGISTERED, got %s", dlgDenyRaw)
	}

	dlgAddRaw := callDelegate(map[string]any{"action": "add_github", "repo": "example-org/primary-repo", "events": []string{"workflow_runs"}}, http.StatusOK)
	if !strings.Contains(dlgAddRaw, `"source_active":true`) {
		t.Fatalf("expected delegate add_github source_active=true, got %s", dlgAddRaw)
	}

	dlgSubWarnRaw := callDelegate(map[string]any{"action": "subscribe", "topic_id": "github:unknown-org/foreign", "wake_mode": "always"}, http.StatusOK)
	if !strings.Contains(dlgSubWarnRaw, `"source_active":false`) || !strings.Contains(dlgSubWarnRaw, `"warning"`) {
		t.Fatalf("expected delegate subscribe unregistered warning, got %s", dlgSubWarnRaw)
	}
}

func TestBusSubscribeGitHubGuardsConcurrencyAndUnsubscribe(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s := newTransportHub(t)

	attachFakeGitHubAPI(t, s, "", func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/actions/runs") {
			fmt.Fprint(w, `{"workflow_runs":[]}`)
			return
		}
		fmt.Fprint(w, `[]`)
	})

	if err := s.store.SyncRegistry(ctx, s.hubConfigSnapshot().DataDir, protocol.ProjectsConfig{
		Projects: map[string]protocol.ProjectConfig{
			"orbit-proj": {
				DisplayName:  "Orbit Project",
				RepoIdentity: "https://github.com/Example-Org/Guard-Repo.git",
			},
		},
	}, protocol.MachinesConfig{
		Machines: map[string]protocol.MachineConfig{
			"hub-node": {DisplayName: "Hub", Transport: protocol.TransportLocalWS, Capabilities: []string{"primary-dev"}},
		},
	}); err != nil {
		t.Fatal(err)
	}

	// In-memory stateful busd subscription table (case-sensitive topic_id, matching real busd).
	var subMu sync.Mutex
	activeSubs := map[string]map[string]busSubscription{} // mailbox -> exact topic_id -> sub
	attachTestDaemon(t, s, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/healthz":
			fmt.Fprint(w, `{"status":"ok"}`)
		case "/v1/mailboxes/upsert":
			fmt.Fprint(w, `{"mailbox":{"mailbox_id":"ok"}}`)
		case "/v1/subscriptions/upsert":
			var req busUpsertSubscriptionRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			sub := busSubscription{
				MailboxID: req.MailboxID,
				TopicID:   req.TopicID,
				TopicKind: req.TopicKind,
				WakeMode:  req.WakeMode,
				Active:    true,
			}
			subMu.Lock()
			if activeSubs[req.MailboxID] == nil {
				activeSubs[req.MailboxID] = map[string]busSubscription{}
			}
			activeSubs[req.MailboxID][req.TopicID] = sub
			subMu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"subscription": sub})
		case "/v1/subscriptions/delete":
			var req busDeleteSubscriptionRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			subMu.Lock()
			if m := activeSubs[req.MailboxID]; m != nil {
				delete(m, req.TopicID)
			}
			subMu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "topic_id": req.TopicID})
		case "/v1/subscriptions/list":
			mb := r.URL.Query().Get("mailbox_id")
			subMu.Lock()
			list := make([]busSubscription, 0, len(activeSubs[mb]))
			for _, sub := range activeSubs[mb] {
				list = append(list, sub)
			}
			subMu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"subscriptions": list})
		default:
			fmt.Fprint(w, `{}`)
		}
	})

	createdTask, err := s.store.CreateTask(ctx, store.CreateTaskParams{
		ProjectID:     "orbit-proj",
		Goal:          "verify guards",
		MachineID:     "hub-node",
		Adapter:       protocol.AdapterAgy,
		CreatedBy:     protocol.TaskCreatedByHuman,
		ActorKind:     protocol.ActorHuman,
		CreateAttempt: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	callDelegate := func(body map[string]any, wantStatus int) string {
		t.Helper()
		return callDelegateBusSubscribe(t, s, createdTask.Task.TaskID, createdTask.Attempt.AttemptID, body, wantStatus)
	}

	assertNoGitHubSources := func(label string) {
		t.Helper()
		rows, err := s.store.ListGitHubSources(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) != 0 {
			t.Fatalf("%s: expected 0 github_sources rows, got %+v", label, rows)
		}
	}

	// 1. Invalid wake_mode / topic_kind MUST fail 400 BEFORE creating or enabling any github_sources row.
	for _, tc := range []struct {
		name string
		body string
	}{
		{"rest_subscribe_bad_wake_mode", `{"action":"subscribe","mailbox_id":"custom:demo","topic_id":"github:Example-Org/Guard-Repo","wake_mode":"sometimes"}`},
		{"rest_subscribe_bad_topic_kind", `{"action":"subscribe","mailbox_id":"custom:demo","topic_id":"github:Example-Org/Guard-Repo","wake_mode":"always","topic_kind":"bogus"}`},
		{"rest_add_github_bad_wake_mode", `{"action":"add_github","mailbox_id":"custom:demo","repo":"Example-Org/Guard-Repo","wake_mode":"sometimes"}`},
		{"rest_add_github_bad_topic_kind", `{"action":"add_github","mailbox_id":"custom:demo","repo":"Example-Org/Guard-Repo","topic_kind":"bogus"}`},
	} {
		callBusAdmin(t, s, http.MethodPost, "subscribe", tc.body, http.StatusBadRequest, nil)
		assertNoGitHubSources(tc.name)
	}
	callDelegate(map[string]any{"action": "subscribe", "topic_id": "github:Example-Org/Guard-Repo", "wake_mode": "sometimes"}, http.StatusBadRequest)
	callDelegate(map[string]any{"action": "add_github", "repo": "Example-Org/Guard-Repo", "wake_mode": "sometimes"}, http.StatusBadRequest)
	assertNoGitHubSources("delegate_invalid_params")

	// 2. spawn:<projectId> targets MUST NEVER auto-create github_sources via REST add_github (403) or subscribe (no auto-ensure).
	callBusAdmin(t, s, http.MethodPost, "subscribe", `{"action":"add_github","mailbox_id":"spawn:orbit-proj","repo":"Example-Org/Guard-Repo"}`, http.StatusForbidden, nil)
	assertNoGitHubSources("rest_add_github_spawn")

	var spawnSub map[string]any
	callBusAdmin(t, s, http.MethodPost, "subscribe", `{"action":"subscribe","mailbox_id":"spawn:orbit-proj","topic_id":"github:Example-Org/Guard-Repo","wake_mode":"always"}`, http.StatusOK, &spawnSub)
	if spawnSub["source_active"] != false || strings.TrimSpace(fmt.Sprint(spawnSub["warning"])) == "" {
		t.Fatalf("expected spawn: subscribe to skip auto-ensure with source_active=false + warning, got %+v", spawnSub)
	}
	assertNoGitHubSources("rest_subscribe_spawn")

	// 3. Unsubscribe with mixed-case GITHUB:Org/Repo MUST remove canonical github:Org/Repo subscription (REST + delegate)
	//    without creating or enabling any github_sources row.
	callBusAdmin(t, s, http.MethodPost, "subscribe", `{"action":"subscribe","mailbox_id":"custom:case","topic_id":"GITHUB:Example-Org/Guard-Repo","wake_mode":"always"}`, http.StatusOK, nil)
	subMu.Lock()
	if len(activeSubs["custom:case"]) != 1 || activeSubs["custom:case"]["github:Example-Org/Guard-Repo"].TopicID == "" {
		subMu.Unlock()
		t.Fatalf("expected canonical active subscription for custom:case, got %+v", activeSubs["custom:case"])
	}
	subMu.Unlock()
	callBusAdmin(t, s, http.MethodPost, "subscribe", `{"action":"unsubscribe","mailbox_id":"custom:case","topic_id":"GITHUB:Example-Org/Guard-Repo"}`, http.StatusOK, nil)
	subMu.Lock()
	if len(activeSubs["custom:case"]) != 0 {
		subMu.Unlock()
		t.Fatalf("expected REST unsubscribe(GITHUB:...) to delete canonical subscription, remaining=%+v", activeSubs["custom:case"])
	}
	subMu.Unlock()

	// Disable the source, then verify delegate subscribe(GITHUB:...) + unsubscribe(GITHUB:...) leaves disabled source untouched on unsubscribe.
	disabled := false
	if _, _, err := s.store.UpsertGitHubSourceWithEvent(ctx, store.UpsertGitHubSourceParams{
		SourceID: "disabled-unsub-check",
		Repo:     "external-org/unsub-only",
		Mode:     "inbox",
		Enabled:  &disabled,
	}); err != nil {
		t.Fatal(err)
	}
	callDelegate(map[string]any{"action": "subscribe", "topic_id": "GITHUB:EXTERNAL-ORG/UNSUB-ONLY", "wake_mode": "never"}, http.StatusOK)
	mbTask := taskMailboxID(createdTask.Task.TaskID)
	subMu.Lock()
	if len(activeSubs[mbTask]) != 1 {
		subMu.Unlock()
		t.Fatalf("expected 1 active delegate subscription, got %+v", activeSubs[mbTask])
	}
	subMu.Unlock()
	callDelegate(map[string]any{"action": "unsubscribe", "topic_id": "GITHUB:EXTERNAL-ORG/UNSUB-ONLY"}, http.StatusOK)
	subMu.Lock()
	if len(activeSubs[mbTask]) != 0 {
		subMu.Unlock()
		t.Fatalf("expected delegate unsubscribe(GITHUB:...) to clear subscription, remaining=%+v", activeSubs[mbTask])
	}
	subMu.Unlock()
	stillDisabled, err := s.store.GetGitHubSource(ctx, "disabled-unsub-check")
	if err != nil || stillDisabled.Enabled {
		t.Fatalf("unsubscribe must never enable a disabled github source, got enabled=%v err=%v", stillDisabled.Enabled, err)
	}

	// 4. Concurrent add_github appending pulls & releases to an existing workflow_runs source MUST NEVER lose events.
	for round := 0; round < 10; round++ {
		srcID := fmt.Sprintf("conc-gh-%d", round)
		repoSlug := fmt.Sprintf("example-org/conc-repo-%d", round)
		enabledTrue := true
		if _, _, err := s.store.UpsertGitHubSourceWithEvent(ctx, store.UpsertGitHubSourceParams{
			SourceID: srcID,
			Repo:     repoSlug,
			Events:   []string{store.GitHubEventWorkflowRuns},
			Mode:     "inbox",
			Enabled:  &enabledTrue,
		}); err != nil {
			t.Fatal(err)
		}

		start := make(chan struct{})
		var wg sync.WaitGroup
		for _, ev := range []string{store.GitHubEventPulls, store.GitHubEventReleases} {
			evName := ev
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				body := fmt.Sprintf(`{"action":"add_github","mailbox_id":"custom:conc","repo":%q,"events":[%q]}`, repoSlug, evName)
				callBusAdmin(t, s, http.MethodPost, "subscribe", body, http.StatusOK, nil)
			}()
		}
		close(start)
		wg.Wait()

		got, err := s.store.GetGitHubSource(ctx, srcID)
		if err != nil {
			t.Fatal(err)
		}
		have := map[string]bool{}
		for _, ev := range got.Events {
			have[ev] = true
		}
		if !have[store.GitHubEventWorkflowRuns] || !have[store.GitHubEventPulls] || !have[store.GitHubEventReleases] {
			t.Fatalf("round %d: concurrent add_github lost events; got %v", round, got.Events)
		}
	}
}

func TestBusSubscribeSessionlessListPostTopicFieldsAndLongGitHubID(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// 1. Long 100+100 char GitHub repo must always allocate a valid <= 100-char source_id across collisions.
	longOwner := strings.Repeat("o", 100)
	longRepoName := strings.Repeat("r", 100)
	longRepo := longOwner + "/" + longRepoName
	id1 := allocateInboxGitHubSourceID(nil, longRepo)
	if len(id1) > maxGitHubSourceIDLen {
		t.Fatalf("expected <= %d chars for long repo source_id, got len=%d (%q)", maxGitHubSourceIDLen, len(id1), id1)
	}
	id2 := allocateInboxGitHubSourceID([]store.GitHubSourceRecord{{SourceID: id1}}, longRepo)
	if len(id2) > maxGitHubSourceIDLen || id2 == id1 {
		t.Fatalf("expected distinct <= %d-char suffix collision id, got len=%d (%q)", maxGitHubSourceIDLen, len(id2), id2)
	}
	id3 := allocateInboxGitHubSourceID([]store.GitHubSourceRecord{{SourceID: id1}, {SourceID: id2}}, longRepo)
	if len(id3) > maxGitHubSourceIDLen || id3 == id1 || id3 == id2 {
		t.Fatalf("expected distinct <= %d-char numbered collision id, got len=%d (%q)", maxGitHubSourceIDLen, len(id3), id3)
	}

	// Verify store accepts the allocated long source_id end-to-end.
	s := newTransportHub(t)
	if _, _, err := s.store.UpsertGitHubSourceWithEvent(ctx, store.UpsertGitHubSourceParams{
		SourceID: id1,
		Repo:     longRepo,
		Mode:     "inbox",
	}); err != nil {
		t.Fatalf("UpsertGitHubSourceWithEvent rejected allocated long source_id %q: %v", id1, err)
	}

	// 2. Sessionless list (empty mailbox_id) skips /v1/subscriptions/list & /v1/schedules/list and returns all sources.
	// 3. REST post_topic forwards url and severity to /v1/events/ingest.
	var lastIngest busIngestEventRequest
	attachTestDaemon(t, s, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/subscriptions/list", "/v1/schedules/list":
			http.Error(w, "must not be called without mailbox_id", http.StatusBadRequest)
		case "/v1/rss/list":
			fmt.Fprint(w, `{"sources":[{"source_id":"rss-1","topic_id":"rss:1","feed_url":"https://example.com/feed.xml","enabled":true}]}`)
		case "/v1/events/ingest":
			_ = json.NewDecoder(r.Body).Decode(&lastIngest)
			fmt.Fprint(w, `{"ok":true}`)
		default:
			fmt.Fprint(w, `{}`)
		}
	})

	var listResp busSubscribeListResponse
	callBusAdmin(t, s, http.MethodPost, "subscribe", `{"action":"list"}`, http.StatusOK, &listResp)
	if len(listResp.Subscriptions) != 0 || len(listResp.Schedules) != 0 {
		t.Fatalf("expected empty subscriptions/schedules for sessionless list, got subs=%d scheds=%d", len(listResp.Subscriptions), len(listResp.Schedules))
	}
	if len(listResp.Sources.GitHub) != 1 || len(listResp.Sources.RSS) != 1 {
		t.Fatalf("expected sources populated in sessionless list, got %+v", listResp.Sources)
	}

	callBusAdmin(t, s, http.MethodPost, "subscribe", `{"action":"post_topic","topic_id":"board:alerts","title":"Deploy done","summary":"v1.2 live","url":"https://example.com/release/1.2","severity":"important"}`, http.StatusOK, nil)
	if lastIngest.URL != "https://example.com/release/1.2" || lastIngest.Severity != "important" || lastIngest.TopicID != "board:alerts" {
		t.Fatalf("expected REST post_topic to forward url & severity, got %+v", lastIngest)
	}
}
