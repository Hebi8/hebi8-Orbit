package hub_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/Hebi8/hebi8-Orbit/internal/hub"
	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

// Each test gets a separate Hub, database, socket and daemon. Only the immutable
// test executable is shared, so the suite pays the Go linker cost once.
var fixtureRoot string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "h8o-hub-")
	if err != nil {
		panic(err)
	}
	fixtureRoot = dir
	hub.SetSharedTestFixtureRootForTest(dir)
	// Never sample the developer's local subject data from an integration test.
	os.Setenv("H8S_BIN", filepath.Join(dir, "no-h8s"))
	os.Setenv("H8S_HOME", dir)
	os.Unsetenv("H8S_SNAPSHOT_FILE")
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

func buildRealBusdBinary(t *testing.T) string {
	t.Helper()
	return hub.BuildSharedBusdBinaryForTest(t)
}

func shortTestDir(t *testing.T, prefix string) string {
	t.Helper()
	dir, err := os.MkdirTemp("", prefix)
	if err != nil {
		t.Fatalf("mkdirtemp %s: %v", prefix, err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

type busHubTestEnv struct {
	srv           *hub.Server
	st            *store.Store
	ts            *httptest.Server
	dataDir       string
	runnerToken   string
	runnerConn    *websocket.Conn
	dispatches    <-chan protocol.AttemptDispatchFrame
	sessionCloses <-chan protocol.SessionCloseFrame
	maintCancel   context.CancelFunc
	maintWG       *sync.WaitGroup
}

func setupBusHubEnv(t *testing.T) *busHubTestEnv {
	t.Helper()
	return newHubFixture(t, false, true)
}

func setupMultiProjectBus(t *testing.T) *busHubTestEnv {
	t.Helper()
	return newHubFixture(t, true, true)
}

func setupLightHubEnv(t *testing.T) *busHubTestEnv {
	t.Helper()
	return newHubFixture(t, false, false)
}

func setupLightMultiProjectHub(t *testing.T) *busHubTestEnv {
	t.Helper()
	return newHubFixture(t, true, false)
}

func setupStoreOnlyHub(t *testing.T) *busHubTestEnv {
	t.Helper()
	env, _ := newHubCoreFixture(t, true, false)
	t.Cleanup(env.srv.Shutdown)
	return env
}

func newHubCoreFixture(t *testing.T, multiProject, withBusDaemon bool) (*busHubTestEnv, []protocol.Adapter) {
	t.Helper()
	var busBin string
	if withBusDaemon {
		busBin = buildRealBusdBinary(t)
	}

	ctx := context.Background()
	tmp := shortTestDir(t, "h8obus*")
	cfgDir := filepath.Join(tmp, "cfg")
	dataDir := filepath.Join(tmp, "d")
	repoPath := filepath.Join(tmp, "repo")
	_ = os.MkdirAll(cfgDir, 0o755)
	_ = os.MkdirAll(repoPath, 0o755)

	runnerToken := "runner-secret-bus-e2e"
	sum := sha256.Sum256([]byte(runnerToken))
	tokenHash := "sha256:" + hex.EncodeToString(sum[:])

	machinesYAML := `schemaVersion: 1
machines:
  hub-node:
    displayName: "hub-node"
    transport: local_ws
    tokenHash: "` + tokenHash + `"
    capabilities: [primary-dev]
`
	projectsYAML := `schemaVersion: 1
projects:
  demo-app:
    displayName: "demo-app"
    repoIdentity: "folder:demo-app"
    defaultBranch: "main"
    defaultCapability: "primary-dev"
    defaultAdapter: "agy"
    anchors:
      primary-dev:
        machine: "hub-node"
        repoPath: "` + filepath.ToSlash(repoPath) + `"
`
	var adapters []protocol.Adapter
	if multiProject {
		adapters = []protocol.Adapter{protocol.AdapterAgy, protocol.AdapterCodex, protocol.AdapterClaude}
		repoB := filepath.Join(tmp, "billing")
		if err := os.MkdirAll(repoB, 0755); err != nil {
			t.Fatal(err)
		}
		projectsYAML += `  billing-app:
    displayName: "billing-app"
    repoIdentity: "folder:billing-app"
    defaultBranch: "main"
    defaultCapability: "primary-dev"
    defaultAdapter: "agy"
    anchors:
      primary-dev:
        machine: "hub-node"
        repoPath: "` + filepath.ToSlash(repoB) + `"
`
	}
	_ = os.WriteFile(filepath.Join(cfgDir, "machines.yaml"), []byte(machinesYAML), 0o644)
	_ = os.WriteFile(filepath.Join(cfgDir, "projects.yaml"), []byte(projectsYAML), 0o644)

	st, err := store.Open(ctx, filepath.Join(dataDir, "orbit.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	cfg := protocol.DefaultHubConfig()
	cfg.ListenAddr = "127.0.0.1:0"
	cfg.DataDir = dataDir
	cfg.ConfigDir = cfgDir
	cfg.DevOpen = true

	opts := hub.ServerOptions{
		HubConfig:      cfg,
		Store:          st,
		RyugiRunner:    &fakeRyugiRunner{},
		BusBin:         busBin,
		DisableAutoBus: !withBusDaemon,
	}
	if withBusDaemon {
		opts.MaintenanceInterval = 200 * time.Millisecond
	}
	srv, err := hub.NewServer(ctx, opts)
	if err != nil {
		t.Fatalf("new server: %v", err)
	}

	return &busHubTestEnv{
		srv:         srv,
		st:          st,
		dataDir:     dataDir,
		runnerToken: runnerToken,
	}, adapters
}

func newHubFixture(t *testing.T, multiProject, withBusDaemon bool) *busHubTestEnv {
	t.Helper()
	ctx := context.Background()
	env, adapters := newHubCoreFixture(t, multiProject, withBusDaemon)

	ts := httptest.NewServer(env.srv.Handler())
	t.Cleanup(ts.Close)
	env.ts = ts

	if withBusDaemon {
		maintCtx, maintCancel := context.WithCancel(context.Background())
		var maintWG sync.WaitGroup
		env.srv.StartMaintenance(maintCtx, &maintWG)
		t.Cleanup(func() {
			maintCancel()
			env.srv.Shutdown()
			maintWG.Wait()
		})
		if !env.srv.BusBridge().Enabled() {
			t.Fatal("expected Hub BusBridge to be enabled after StartMaintenance")
		}
		env.maintCancel = maintCancel
		env.maintWG = &maintWG
	} else {
		t.Cleanup(env.srv.Shutdown)
	}

	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws/runner"
	conn, dispatches, sessionCloses := dialTestRunnerWSCaptureFrames(t, ctx, wsURL, "hub-node", "run_bus_1", env.runnerToken, adapters...)
	t.Cleanup(func() { _ = conn.Close(websocket.StatusNormalClosure, "done") })
	env.runnerConn = conn
	env.dispatches = dispatches
	env.sessionCloses = sessionCloses
	return env
}

func (e *busHubTestEnv) doAPI(t *testing.T, method, path string, body any, headers map[string]string) (int, []byte) {
	t.Helper()
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		r = bytes.NewReader(b)
	}
	if e.ts == nil {
		req := httptest.NewRequest(method, "http://127.0.0.1:4310"+path, r)
		req.RemoteAddr = "127.0.0.1:43100"
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		req.Header.Set("X-Orbit-Request", "1")
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		e.srv.Handler().ServeHTTP(rec, req)
		return rec.Code, rec.Body.Bytes()
	}
	req, err := http.NewRequest(method, e.ts.URL+path, r)
	if err != nil {
		t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("X-Orbit-Request", "1")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s failed: %v", method, path, err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, data
}

func fetchAttemptRawEvents(t *testing.T, env *busHubTestEnv, attemptID string) []protocol.EventRecord {
	t.Helper()
	code, raw := env.doAPI(t, http.MethodGet, "/api/attempts/"+attemptID+"/raw?afterSeq=0&limit=100", nil, nil)
	if code != http.StatusOK {
		t.Fatalf("GET /api/attempts/%s/raw = %d: %s", attemptID, code, string(raw))
	}
	var page protocol.AttemptRawEventsResponse
	if err := json.Unmarshal(raw, &page); err != nil {
		t.Fatalf("decode AttemptRawEventsResponse: %v", err)
	}
	return page.Events
}

func (e *busHubTestEnv) doRunnerDelegate(t *testing.T, action string, body any) (int, []byte) {
	t.Helper()
	return e.doAPI(t, http.MethodPost, "/api/runner/delegate/"+action, body, map[string]string{
		"X-Orbit-Machine-Id": "hub-node",
		"Authorization":      "Bearer " + e.runnerToken,
	})
}

func (e *busHubTestEnv) waitDispatchForTask(t *testing.T, taskID string, timeout time.Duration) protocol.AttemptDispatchFrame {
	t.Helper()
	deadline := time.After(timeout)
	for {
		select {
		case df := <-e.dispatches:
			if df.TaskID == taskID {
				return df
			}
		case <-deadline:
			t.Fatalf("timed out waiting for dispatch on task %s", taskID)
		}
	}
}

func (e *busHubTestEnv) finishAttempt(t *testing.T, df protocol.AttemptDispatchFrame, finalState protocol.AttemptState) {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UnixMilli()
	sendRunnerJSON(t, ctx, e.runnerConn, protocol.AttemptOutboxBatchFrame{
		Type:       protocol.RunnerMsgOutboxBatch,
		AttemptID:  df.AttemptID,
		LeaseToken: df.LeaseToken,
		Items: []protocol.OutboxItem{
			{
				OutboxSeq: 1,
				EventID:   "evt_run_" + df.AttemptID,
				FrameType: protocol.OutboxFrameState,
				Payload: map[string]any{
					"state": string(protocol.AttemptRunning),
				},
				TS: now,
			},
			{
				OutboxSeq: 2,
				EventID:   "evt_done_" + df.AttemptID,
				FrameType: protocol.OutboxFrameState,
				Payload: map[string]any{
					"state":            string(finalState),
					"stopReason":       "end_turn",
					"completionSource": string(protocol.CompletionPromptEndTurn),
				},
				TS: now + 1,
			},
		},
	})
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		att, err := e.st.GetAttemptRecord(ctx, df.AttemptID)
		if err == nil && att.State == finalState {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("attempt %s did not reach state %s", df.AttemptID, finalState)
}

func finishAttemptWithReply(t *testing.T, env *busHubTestEnv, df protocol.AttemptDispatchFrame, provSID, reply string, finalState protocol.AttemptState) {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UnixMilli()
	runPayload := map[string]any{
		"state": string(protocol.AttemptRunning),
	}
	if provSID != "" {
		runPayload["providerSessionId"] = provSID
	}
	items := []protocol.OutboxItem{
		{
			OutboxSeq: 1,
			EventID:   "evt_run_" + df.AttemptID,
			FrameType: protocol.OutboxFrameState,
			Payload:   runPayload,
			TS:        now,
		},
	}
	seq := int64(2)
	if reply != "" {
		items = append(items, protocol.OutboxItem{
			OutboxSeq: seq,
			EventID:   "evt_msg_" + df.AttemptID,
			FrameType: protocol.OutboxFrameEvents,
			Payload: map[string]any{
				"kind":       string(protocol.EventACPMessageBatch),
				"visibility": string(protocol.VisibilityRawACP),
				"actorKind":  string(protocol.ActorAgent),
				"actorId":    "acp",
				"payload":    map[string]any{"text": reply},
			},
			TS: now + 1,
		})
		seq++
	}
	items = append(items, protocol.OutboxItem{
		OutboxSeq: seq,
		EventID:   "evt_done_" + df.AttemptID,
		FrameType: protocol.OutboxFrameState,
		Payload: map[string]any{
			"state":            string(finalState),
			"stopReason":       "end_turn",
			"completionSource": string(protocol.CompletionPromptEndTurn),
		},
		TS: now + 2,
	})
	sendRunnerJSON(t, ctx, env.runnerConn, protocol.AttemptOutboxBatchFrame{
		Type:       protocol.RunnerMsgOutboxBatch,
		AttemptID:  df.AttemptID,
		LeaseToken: df.LeaseToken,
		Items:      items,
	})
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		att, err := env.st.GetAttemptRecord(ctx, df.AttemptID)
		if err == nil && att.State == finalState {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("attempt %s did not reach state %s", df.AttemptID, finalState)
}

func assertNoDispatchForTask(t *testing.T, env *busHubTestEnv, taskID string, wait time.Duration) {
	t.Helper()
	timer := time.NewTimer(wait)
	defer timer.Stop()
	for {
		select {
		case df := <-env.dispatches:
			if df.TaskID == taskID {
				t.Fatalf("unexpected wakeup/dispatch on task %s (attempt=%s prompt=%q)", taskID, df.AttemptID, df.Prompt)
			}
		case <-timer.C:
			return
		}
	}
}

func setupParentAndChild(t *testing.T) (*busHubTestEnv, *dispatchCollector, protocol.AttemptDispatchFrame, protocol.AttemptDispatchFrame) {
	t.Helper()
	env := setupMultiProjectBus(t)
	col := newDispatchCollector(env)

	// Keep both attempts live to exercise in-turn delivery.
	code, raw := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title:   "Primary Task",
		Goal:    "Initial parent turn",
		Adapter: protocol.AdapterAgy,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create task = %d: %s", code, string(raw))
	}
	var taskA protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &taskA)
	dfA1 := col.waitTask(t, taskA.Task.TaskID, 5*time.Second)

	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+taskA.Task.TaskID+"/children", protocol.CreateChildTaskRequest{
		Title:        "Child",
		Goal:         "Child work",
		SettlePolicy: "immediate",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create child = %d: %s", code, string(raw))
	}
	var childC protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &childC)
	dfC1 := col.waitTask(t, childC.Task.TaskID, 5*time.Second)

	return env, col, dfA1, dfC1
}
