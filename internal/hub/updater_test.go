package hub

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
	"github.com/Hebi8/hebi8-Orbit/internal/updater"
)

func buildHubTestTar(files map[string]string) []byte {
	var b bytes.Buffer
	gz := gzip.NewWriter(&b)
	tw := tar.NewWriter(gz)
	for name, body := range files {
		_ = tw.WriteHeader(&tar.Header{Name: name, Mode: 0o755, Size: int64(len(body))})
		_, _ = tw.Write([]byte(body))
	}
	_ = tw.Close()
	_ = gz.Close()
	return b.Bytes()
}

func newUpdateTestServer(t *testing.T, version, executable string, restart func()) (*Server, *store.Store, context.CancelFunc) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	dataDir := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(dataDir, "orbit.sqlite"))
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	srv, err := NewServer(ctx, ServerOptions{
		HubVersion: version,
		Executable: executable,
		Restart:    restart,
		HubConfig: protocol.HubConfig{
			ListenAddr: "127.0.0.1:4310",
			DataDir:    dataDir,
			DevOpen:    true,
		},
		Store: st,
	})
	if err != nil {
		st.Close()
		cancel()
		t.Fatal(err)
	}
	return srv, st, cancel
}

func TestFleetRunnersFinishBeforeHub(t *testing.T) {
	t.Parallel()
	nodes := []protocol.NodeUpdateStatus{{MachineID: "node-a"}, {MachineID: "node-b"}, {MachineID: "node-c"}, {MachineID: "node-d"}}
	var mu sync.Mutex
	finished := map[string]bool{}
	hubCalled := false
	runFleetOrdered(context.Background(), nodes, func(n protocol.NodeUpdateStatus) {
		time.Sleep(10 * time.Millisecond)
		mu.Lock()
		finished[n.MachineID] = true
		mu.Unlock()
	}, func() {
		mu.Lock()
		defer mu.Unlock()
		hubCalled = true
		if len(finished) != len(nodes) {
			t.Fatalf("hub started after %d/%d runners", len(finished), len(nodes))
		}
	})
	if !hubCalled {
		t.Fatal("hub not called")
	}
}

func TestHubFetchDownloadsWebManifestOnce(t *testing.T) {
	t.Parallel()
	const releases = "/Hebi8/hebi8-Orbit/releases/"
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer api.Close()
	name := updater.AssetName("desktop", "v0.3.8", "darwin", "arm64")
	sum := sha256.Sum256([]byte("desktop"))
	sha := hex.EncodeToString(sum[:])
	var downloads atomic.Int32
	web := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case releases + "latest":
			http.Redirect(w, r, "http://"+r.Host+releases+"tag/v0.3.8", http.StatusFound)
		case releases + "download/v0.3.8/SHA256SUMS.txt":
			downloads.Add(1)
			_, _ = w.Write([]byte(sha + "  " + name + "\n"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer web.Close()
	srv, st, cancel := newUpdateTestServer(t, "v0.3.7", "", nil)
	defer func() {
		cancel()
		srv.Shutdown()
		_ = st.Close()
	}()
	srv.updates.client = updater.Client{BaseURL: api.URL, WebBaseURL: web.URL + "/", HTTP: api.Client()}
	if err := srv.fetchUpdate(context.Background()); err != nil {
		t.Fatal(err)
	}
	latest := srv.updateStatus(context.Background()).Latest
	asset, err := updater.SelectAsset(latest, "desktop", "darwin", "arm64")
	if err != nil || asset.SHA256 != sha || downloads.Load() != 1 {
		t.Fatalf("web release asset=%+v err=%v downloads=%d", asset, err, downloads.Load())
	}
}

func TestHubFetchPreservesCachedReleaseOnErrorAndBackoff(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("unix core test")
	}
	name := updater.AssetName("core", "v0.4.0", runtime.GOOS, runtime.GOARCH)
	archive := buildHubTestTar(map[string]string{"release/h8o-hub": "new"})
	sum := sha256.Sum256(archive)
	sha := hex.EncodeToString(sum[:])
	assetPath := "/Hebi8/hebi8-Orbit/releases/download/v0.4.0/" + name
	sumsPath := "/Hebi8/hebi8-Orbit/releases/download/v0.4.0/SHA256SUMS.txt"

	var failNext sync.Mutex
	shouldFail := false
	var mock *httptest.Server
	mock = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		failNext.Lock()
		f := shouldFail
		failNext.Unlock()
		if r.URL.Path == "/repos/Hebi8/hebi8-Orbit/releases/latest" {
			if f {
				w.Header().Set("Retry-After", "120")
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tag_name": "v0.4.0",
				"assets": []map[string]any{
					{"name": name, "browser_download_url": mock.URL + assetPath},
					{"name": "SHA256SUMS.txt", "browser_download_url": mock.URL + sumsPath},
				},
			})
			return
		}
		if r.URL.Path == sumsPath {
			_, _ = w.Write([]byte(sha + "  " + name + "\n"))
			return
		}
		w.WriteHeader(404)
	}))
	defer mock.Close()

	dir := t.TempDir()
	hubBin := filepath.Join(dir, "h8o-hub")
	_ = os.WriteFile(hubBin, []byte("old"), 0o755)
	srv, st, cancel := newUpdateTestServer(t, "v0.3.2", hubBin, nil)
	defer func() {
		cancel()
		srv.Shutdown()
		_ = st.Close()
	}()
	srv.updates.client = updater.Client{BaseURL: mock.URL, HTTP: mock.Client()}

	if err := srv.fetchUpdate(context.Background()); err != nil {
		t.Fatalf("first fetch failed: %v", err)
	}
	failNext.Lock()
	shouldFail = true
	failNext.Unlock()

	err := srv.fetchUpdate(context.Background())
	if err == nil {
		t.Fatal("expected second fetch to fail with 429")
	}
	stResp := srv.updateStatus(context.Background())
	if stResp.Latest == nil || stResp.Latest.Tag != "v0.4.0" || len(stResp.Latest.Assets) == 0 {
		t.Fatalf("cached release metadata lost on transient error: %+v", stResp.Latest)
	}
	if stResp.Latest.Error == "" {
		t.Fatal("expected Latest.Error to record transient failure")
	}

	// Verify poll backoff honors Retry-After and exponential backoff.
	if got := nextPollDelay(30*time.Second, 1, err); got != 120*time.Second {
		t.Fatalf("nextPollDelay with Retry-After=120 = %v, want 2m", got)
	}
	if got := nextPollDelay(30*time.Minute, 2, errors.New("network error")); got != 2*time.Hour {
		t.Fatalf("nextPollDelay exp backoff = %v, want 2h", got)
	}
	if got := nextPollDelay(30*time.Minute, 10, errors.New("network error")); got != maxUpdatePollBackoff {
		t.Fatalf("nextPollDelay cap = %v, want %v", got, maxUpdatePollBackoff)
	}
}

func TestHubUpdateStatusScopingAndAppBundleFallback(t *testing.T) {
	t.Parallel()
	// Symlink resolving into a .app bundle must make !foundHub fallback mark Hub unsupported.
	root := t.TempDir()
	bundleHub := filepath.Join(root, "hebi8-Orbit.app", "Contents", "Resources", "bin", "h8o-hub")
	if err := os.MkdirAll(filepath.Dir(bundleHub), 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(bundleHub, []byte("bin"), 0o755)
	linkHub := filepath.Join(root, "h8o-hub")
	if err := os.Symlink(bundleHub, linkHub); err != nil {
		t.Fatal(err)
	}

	srv, st, cancel := newUpdateTestServer(t, "v0.3.2", linkHub, nil)
	defer func() {
		cancel()
		srv.Shutdown()
		_ = st.Close()
	}()
	srv.updates.mu.Lock()
	srv.updates.latest = &protocol.ReleaseInfo{Tag: "v0.4.0", Version: "0.4.0"}
	srv.updates.mu.Unlock()

	resp := srv.updateStatus(context.Background())
	if len(resp.Nodes) != 1 {
		t.Fatalf("expected 1 fallback hub node, got %d", len(resp.Nodes))
	}
	if !resp.Nodes[0].AppBundle || resp.Nodes[0].CanSelfUpdate || resp.Nodes[0].State != protocol.UpdateUnsupported {
		t.Fatalf("bundled hub fallback = %+v, want CanSelfUpdate=false State=unsupported", resp.Nodes[0])
	}

	// Unparseable version ("8c1a9a6") must never mark Hub up_to_date.
	plainHub := filepath.Join(root, "plain", "h8o-hub")
	_ = os.MkdirAll(filepath.Dir(plainHub), 0o755)
	_ = os.WriteFile(plainHub, []byte("bin"), 0o755)
	srv2, st2, cancel2 := newUpdateTestServer(t, "8c1a9a6", plainHub, nil)
	defer func() {
		cancel2()
		srv2.Shutdown()
		_ = st2.Close()
	}()
	hubID := srv2.buildHubHostView(nil).MachineID
	srv2.updates.mu.Lock()
	srv2.updates.latest = &protocol.ReleaseInfo{Tag: "v0.4.0", Version: "0.4.0"}
	// Seed a stale succeeded state from an older tag v0.3.9 -> must be ignored when v0.4.0 is latest.
	srv2.updates.nodes[hubID] = protocol.NodeUpdateStatus{
		MachineID:     hubID,
		State:         protocol.UpdateSucceeded,
		TargetVersion: "v0.3.9",
	}
	srv2.updates.mu.Unlock()

	resp2 := srv2.updateStatus(context.Background())
	if !resp2.Nodes[0].UpdateAvailable || resp2.Nodes[0].State != protocol.UpdateIdle {
		t.Fatalf("unparseable version + stale node = %+v, want UpdateAvailable=true State=idle", resp2.Nodes[0])
	}

	// Seed a stale UpdateUnsupported for v0.4.0 on an eligible node -> must clear to live state.
	srv2.updates.mu.Lock()
	srv2.updates.nodes[hubID] = protocol.NodeUpdateStatus{
		MachineID:     hubID,
		State:         protocol.UpdateUnsupported,
		TargetVersion: "v0.4.0",
	}
	srv2.updates.mu.Unlock()
	resp3 := srv2.updateStatus(context.Background())
	if resp3.Nodes[0].State != protocol.UpdateIdle {
		t.Fatalf("stale unsupported not cleared: %+v", resp3.Nodes[0])
	}
}

func TestHubUpdateSkipRunnerPreservesPrimaryRunnerBak(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("unix core test")
	}
	name := updater.AssetName("core", "v0.4.0", runtime.GOOS, runtime.GOARCH)
	archive := buildHubTestTar(map[string]string{
		"release/h8o-hub":    "new-hub",
		"release/h8o-runner": "new-runner-from-hub",
		"release/h8o":        "new-cli",
	})
	sum := sha256.Sum256(archive)
	sha := hex.EncodeToString(sum[:])
	assetPath := "/Hebi8/hebi8-Orbit/releases/download/v0.4.0/" + name
	sumsPath := "/Hebi8/hebi8-Orbit/releases/download/v0.4.0/SHA256SUMS.txt"

	srvMock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case assetPath:
			_, _ = w.Write(archive)
		case sumsPath:
			_, _ = w.Write([]byte(sha + "  " + name + "\n"))
		default:
			w.WriteHeader(404)
		}
	}))
	defer srvMock.Close()

	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "h8o-hub"), []byte("old-hub"), 0o755)
	_ = os.WriteFile(filepath.Join(dir, "h8o"), []byte("old-cli"), 0o755)
	_ = os.WriteFile(filepath.Join(dir, "h8o-runner"), []byte("already-updated-runner"), 0o755)
	_ = os.WriteFile(filepath.Join(dir, "h8o-runner.bak"), []byte("original-runner-backup"), 0o755)

	restarted := false
	srv, st, cancel := newUpdateTestServer(t, "v0.3.2", filepath.Join(dir, "h8o-hub"), func() { restarted = true })
	defer func() {
		cancel()
		srv.Shutdown()
		_ = st.Close()
	}()
	srv.updates.client = updater.Client{BaseURL: srvMock.URL, HTTP: srvMock.Client()}
	rel := &protocol.ReleaseInfo{
		Tag:          "v0.4.0",
		Version:      "0.4.0",
		ChecksumsURL: srvMock.URL + sumsPath,
		Assets:       []protocol.ReleaseAsset{{Name: name, URL: srvMock.URL + assetPath, SHA256: sha}},
	}
	srv.updates.mu.Lock()
	srv.updates.job = &protocol.FleetUpdateJobStatus{ID: "upd_1", Target: protocol.UpdateTargetHub, Version: "v0.4.0", State: protocol.UpdateChecking}
	srv.updates.mu.Unlock()

	srv.updateHub(context.Background(), "hub-node", rel, true /* skipRunner */)

	if !restarted {
		t.Fatal("expected Hub restart callback")
	}
	if got, _ := os.ReadFile(filepath.Join(dir, "h8o-hub")); string(got) != "new-hub" {
		t.Fatalf("h8o-hub = %q, want new-hub", got)
	}
	if got, _ := os.ReadFile(filepath.Join(dir, "h8o")); string(got) != "new-cli" {
		t.Fatalf("h8o = %q, want new-cli", got)
	}
	if got, _ := os.ReadFile(filepath.Join(dir, "h8o-runner")); string(got) != "already-updated-runner" {
		t.Fatalf("h8o-runner was re-replaced: %q", got)
	}
	if got, _ := os.ReadFile(filepath.Join(dir, "h8o-runner.bak")); string(got) != "original-runner-backup" {
		t.Fatalf("h8o-runner.bak was clobbered: %q", got)
	}
}

func TestHubApplyConcurrencyRaceAndOfflineSkip(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("unix core test")
	}
	name := updater.AssetName("core", "v0.4.0", runtime.GOOS, runtime.GOARCH)
	archive := buildHubTestTar(map[string]string{"release/h8o-hub": "new-hub"})
	sum := sha256.Sum256(archive)
	sha := hex.EncodeToString(sum[:])
	assetPath := "/Hebi8/hebi8-Orbit/releases/download/v0.4.0/" + name
	sumsPath := "/Hebi8/hebi8-Orbit/releases/download/v0.4.0/SHA256SUMS.txt"

	var mock *httptest.Server
	mock = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/Hebi8/hebi8-Orbit/releases/latest":
			if r.Header.Get("If-None-Match") == `"e1"` {
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Header().Set("ETag", `"e1"`)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tag_name": "v0.4.0",
				"assets": []map[string]any{
					{"name": name, "browser_download_url": mock.URL + assetPath},
					{"name": "SHA256SUMS.txt", "browser_download_url": mock.URL + sumsPath},
				},
			})
		case assetPath:
			_, _ = w.Write(archive)
		case sumsPath:
			_, _ = w.Write([]byte(sha + "  " + name + "\n"))
		default:
			w.WriteHeader(404)
		}
	}))
	defer mock.Close()

	dir := t.TempDir()
	hubBin := filepath.Join(dir, "h8o-hub")
	_ = os.WriteFile(hubBin, []byte("old-hub"), 0o755)
	srv, st, cancel := newUpdateTestServer(t, "v0.4.0", hubBin, nil)
	defer func() {
		cancel()
		srv.Shutdown()
		_ = st.Close()
	}()
	// Seed an offline non-primary machine in SQLite so target="all" skips it cleanly without failing.
	if err := st.SyncRegistry(context.Background(), filepath.Dir(dir), protocol.ProjectsConfig{SchemaVersion: 1, Projects: map[string]protocol.ProjectConfig{}}, protocol.MachinesConfig{
		SchemaVersion: 1,
		Machines: map[string]protocol.MachineConfig{
			"offline-node": {DisplayName: "Offline Node", Transport: protocol.TransportRemoteWS},
		},
	}); err != nil {
		t.Fatal(err)
	}
	srv.updates.client = updater.Client{BaseURL: mock.URL, HTTP: mock.Client()}
	if err := srv.fetchUpdate(context.Background()); err != nil {
		t.Fatal(err)
	}

	// Concurrent 304 fetches + status reads + apply request under -race.
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = srv.fetchUpdate(context.Background())
			_ = srv.updateStatus(context.Background())
		}()
	}

	req := httptest.NewRequest(http.MethodPost, "/api/v1/updates/apply", bytes.NewBufferString(`{"target":"all"}`))
	rec := httptest.NewRecorder()
	srv.handleUpdateApply(rec, req)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("apply status = %d body=%s", rec.Code, rec.Body.String())
	}
	var resp protocol.TriggerUpdateResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || resp.Job.ID == "" {
		t.Fatalf("invalid apply response: %v %s", err, rec.Body.String())
	}
	wg.Wait()

	// Wait for runFleetUpdate to complete via Shutdown (proving bgWG tracks it before st.Close()).
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		srv.updates.mu.Lock()
		running := srv.updates.running
		jobState := protocol.UpdateIdle
		if srv.updates.job != nil {
			jobState = srv.updates.job.State
		}
		offlineState := srv.updates.nodes["offline-node"]
		srv.updates.mu.Unlock()
		if !running {
			if jobState != protocol.UpdateSucceeded {
				t.Fatalf("expected fleet job succeeded when only offline node skipped, got %q", jobState)
			}
			if offlineState.State != protocol.UpdateUnsupported || offlineState.Detail != "runner offline" {
				t.Fatalf("offline node state = %+v, want unsupported/runner offline", offlineState)
			}
			status, err := json.Marshal(srv.updateStatus(t.Context()).FleetJob)
			if err != nil || !bytes.Contains(status, []byte(`"machineIds":[]`)) {
				t.Fatalf("completed selection must report an empty target list: %s (%v)", status, err)
			}
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("fleet update job did not finish in time")
}

func TestPrimaryRunnerFailureBlocksHubInstallation(t *testing.T) {
	t.Parallel()
	checkHubInstallationAfterRunnerFailure(t, protocol.UpdateTargetHub, protocol.TransportLocalWS)
}

func TestFleetRestartsHubAndRestoresRemoteFailure(t *testing.T) {
	t.Parallel()
	checkHubInstallationAfterRunnerFailure(t, protocol.UpdateTargetAll, protocol.TransportRemoteWS)
}

func checkHubInstallationAfterRunnerFailure(t *testing.T, target protocol.UpdateTarget, transport protocol.TransportMode) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("unix core test")
	}
	name := updater.AssetName("core", "v0.4.0", runtime.GOOS, runtime.GOARCH)
	archive := buildHubTestTar(map[string]string{"release/h8o-hub": "new-hub"})
	sum := sha256.Sum256(archive)
	sha := hex.EncodeToString(sum[:])
	assetPath := "/Hebi8/hebi8-Orbit/releases/download/v0.4.0/" + name
	sumsPath := "/Hebi8/hebi8-Orbit/releases/download/v0.4.0/SHA256SUMS.txt"

	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case assetPath:
			_, _ = w.Write(archive)
		case sumsPath:
			_, _ = w.Write([]byte(sha + "  " + name + "\n"))
		default:
			w.WriteHeader(404)
		}
	}))
	defer mock.Close()

	dir := t.TempDir()
	hubBin := filepath.Join(dir, "h8o-hub")
	_ = os.WriteFile(hubBin, []byte("old-hub"), 0o755)
	restarted := false
	srv, st, cancel := newUpdateTestServer(t, "v0.3.2", hubBin, func() { restarted = true })
	defer func() {
		cancel()
		srv.Shutdown()
		_ = st.Close()
	}()
	srv.updates.client = updater.Client{BaseURL: mock.URL, HTTP: mock.Client()}
	if err := st.SyncRegistry(context.Background(), filepath.Dir(dir), protocol.ProjectsConfig{SchemaVersion: 1, Projects: map[string]protocol.ProjectConfig{}}, protocol.MachinesConfig{
		SchemaVersion: 1,
		Machines: map[string]protocol.MachineConfig{
			"hub-node": {DisplayName: "Hub", Transport: transport},
		},
	}); err != nil {
		t.Fatal(err)
	}

	// Fail self_update before the Hub binary is touched.
	rc := newRunnerConn("hub-node", "run_old", nil, nil, nil)
	rc.goos, rc.arch = runtime.GOOS, runtime.GOARCH
	srv.runners.register(rc)
	defer srv.runners.unregister(rc)

	var called, seenSkipHub bool
	var rpcMu sync.Mutex
	go func() {
		for frame := range rc.sendCh {
			var req protocol.RunnerRPCFrame
			if json.Unmarshal(frame.data, &req) == nil && req.Op == "self_update" {
				rpcMu.Lock()
				called = true
				seenSkipHub, _ = req.Args["skipHub"].(bool)
				rpcMu.Unlock()
				rc.resolveRPC(protocol.RunnerRPCResultFrame{RequestID: req.RequestID, OK: false, Error: "disk full"})
				return
			}
		}
	}()

	rel := &protocol.ReleaseInfo{
		Tag:          "v0.4.0",
		Version:      "0.4.0",
		ChecksumsURL: mock.URL + sumsPath,
		Assets:       []protocol.ReleaseAsset{{Name: name, URL: mock.URL + assetPath, SHA256: sha}},
	}
	srv.updates.mu.Lock()
	srv.updates.latest = rel
	srv.updates.mu.Unlock()
	srv.updates.mu.Lock()
	srv.updates.job = &protocol.FleetUpdateJobStatus{ID: "upd_runner_fail", Target: target, Version: "v0.4.0", State: protocol.UpdateChecking}
	srv.updates.running = true
	srv.updates.mu.Unlock()

	srv.runFleetUpdate(protocol.TriggerUpdateRequest{Target: target}, rel)

	rpcMu.Lock()
	gotCall, gotSkipHub := called, seenSkipHub
	rpcMu.Unlock()
	if !gotCall || gotSkipHub != (transport == protocol.TransportLocalWS) {
		t.Fatalf("unexpected Runner update for %s: called=%v, skipHub=%v", transport, gotCall, gotSkipHub)
	}
	job := srv.updateStatus(t.Context()).FleetJob
	if job.Failures["hub-node"] != "disk full" {
		t.Fatalf("missing runner outcome: %+v", job)
	}
	got, _ := os.ReadFile(hubBin)
	if transport == protocol.TransportLocalWS {
		if restarted || string(got) != "old-hub" || job.State != protocol.UpdateFailed {
			t.Fatalf("local dependency failure must prevent Hub installation: %s, %+v", got, job)
		}
		return
	}
	if !restarted || string(got) != "new-hub" || job.State != protocol.UpdateRestarting {
		t.Fatalf("remote failure blocked the Hub: %s, %+v", got, job)
	}
	for _, tc := range []struct {
		version string
		want    protocol.NodeUpdateState
	}{{"v0.4.0", protocol.UpdatePartial}, {"v0.3.2", protocol.UpdateFailed}} {
		// Restore independently from the marker written before restart.
		srv.updates.mu.Lock()
		srv.checkpointUpdateLocked()
		srv.updates.mu.Unlock()
		recovered := &Server{lifeCtx: t.Context(), store: st, updates: &updateManager{version: tc.version, nodes: map[string]protocol.NodeUpdateStatus{}, previousInstances: map[string]string{}}}
		recovered.restoreUpdateHistory()
		r := recovered.updates.job
		if r == nil || r.ID != job.ID || r.State != tc.want || r.Failures["hub-node"] != "disk full" {
			t.Fatalf("restored Hub %s: %+v", tc.version, r)
		}
	}
}

func TestHubRunnerReconnectRequiresNewInstanceIDAndValidVersion(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("unix core test")
	}
	name := updater.AssetName("core", "v0.4.0", runtime.GOOS, runtime.GOARCH)
	archive := buildHubTestTar(map[string]string{"release/h8o-runner": "new-runner"})
	sum := sha256.Sum256(archive)
	sha := hex.EncodeToString(sum[:])
	assetPath := "/Hebi8/hebi8-Orbit/releases/download/v0.4.0/" + name
	sumsPath := "/Hebi8/hebi8-Orbit/releases/download/v0.4.0/SHA256SUMS.txt"

	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case assetPath:
			_, _ = w.Write(archive)
		case sumsPath:
			_, _ = w.Write([]byte(sha + "  " + name + "\n"))
		default:
			w.WriteHeader(404)
		}
	}))
	defer mock.Close()

	dir := t.TempDir()
	hubBin := filepath.Join(dir, "h8o-hub")
	_ = os.WriteFile(hubBin, []byte("old-hub"), 0o755)
	srv, st, cancel := newUpdateTestServer(t, "v0.4.0", hubBin, nil)
	defer func() {
		cancel()
		srv.Shutdown()
		_ = st.Close()
	}()
	srv.updates.client = updater.Client{BaseURL: mock.URL, HTTP: mock.Client()}
	srv.updates.reconnectInterval = 20 * time.Millisecond
	srv.updates.reconnectTimeout = 2 * time.Second

	if err := st.SyncRegistry(context.Background(), filepath.Dir(dir), protocol.ProjectsConfig{SchemaVersion: 1, Projects: map[string]protocol.ProjectConfig{}}, protocol.MachinesConfig{
		SchemaVersion: 1,
		Machines: map[string]protocol.MachineConfig{
			"worker-1": {DisplayName: "Worker 1", Transport: protocol.TransportRemoteWS},
		},
	}); err != nil {
		t.Fatal(err)
	}
	// Seed unparseable version initially ("8c1a9a6") so reconnect cannot spuriously succeed before restart.
	if _, err := st.ReconcileRunnerHello(context.Background(), protocol.RunnerHelloFrame{
		ProtocolVersion:  1,
		MachineID:        "worker-1",
		RunnerInstanceID: "run_old",
		RunnerVersion:    "8c1a9a6",
		OS:               runtime.GOOS,
		Arch:             runtime.GOARCH,
	}, 45000); err != nil {
		t.Fatal(err)
	}

	rcOld := newRunnerConn("worker-1", "run_old", nil, nil, nil)
	rcOld.goos, rcOld.arch = runtime.GOOS, runtime.GOARCH
	srv.runners.register(rcOld)
	defer srv.runners.unregister(rcOld)

	restartedCh := make(chan struct{})
	go func() {
		for frame := range rcOld.sendCh {
			var req protocol.RunnerRPCFrame
			if json.Unmarshal(frame.data, &req) != nil {
				continue
			}
			rcOld.resolveRPC(protocol.RunnerRPCResultFrame{RequestID: req.RequestID, OK: true})
			if req.Op == "self_update_restart" {
				close(restartedCh)
				return
			}
		}
	}()

	rel := &protocol.ReleaseInfo{
		Tag:          "v0.4.0",
		Version:      "0.4.0",
		ChecksumsURL: mock.URL + sumsPath,
		Assets:       []protocol.ReleaseAsset{{Name: name, URL: mock.URL + assetPath, SHA256: sha}},
	}
	srv.updates.mu.Lock()
	srv.updates.latest = rel
	srv.updates.mu.Unlock()
	done := make(chan struct{})
	go func() {
		defer close(done)
		srv.updateRunner(context.Background(), protocol.NodeUpdateStatus{
			MachineID:      "worker-1",
			OS:             runtime.GOOS,
			Arch:           runtime.GOARCH,
			Online:         true,
			CanSelfUpdate:  true,
			CurrentVersion: "8c1a9a6",
		}, rel, false, "8c1a9a6")
	}()

	<-restartedCh
	// Wait a couple ticks while SAME instanceID is still registered (even with v0.4.0 in DB) -> must NOT finish!
	if _, err := st.ReconcileRunnerHello(context.Background(), protocol.RunnerHelloFrame{
		ProtocolVersion:  1,
		MachineID:        "worker-1",
		RunnerInstanceID: "run_old",
		RunnerVersion:    "v0.4.0",
		OS:               runtime.GOOS,
		Arch:             runtime.GOARCH,
	}, 45000); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
		t.Fatal("updateRunner succeeded while old runnerInstanceId was still connected")
	case <-time.After(80 * time.Millisecond):
	}

	// Register NEW instanceID with unparseable version -> still must NOT finish!
	if _, err := st.ReconcileRunnerHello(context.Background(), protocol.RunnerHelloFrame{
		ProtocolVersion:  1,
		MachineID:        "worker-1",
		RunnerInstanceID: "run_new_bad",
		RunnerVersion:    "unknown",
		OS:               runtime.GOOS,
		Arch:             runtime.GOARCH,
	}, 45000); err != nil {
		t.Fatal(err)
	}
	rcNewBad := newRunnerConn("worker-1", "run_new_bad", nil, nil, nil)
	rcNewBad.goos, rcNewBad.arch = runtime.GOOS, runtime.GOARCH
	srv.runners.register(rcNewBad)
	defer srv.runners.unregister(rcNewBad)
	select {
	case <-done:
		t.Fatal("updateRunner succeeded with unparseable runnerVersion")
	case <-time.After(80 * time.Millisecond):
	}

	// Now reconnect with NEW instanceID and valid v0.4.0 -> MUST succeed!
	if _, err := st.ReconcileRunnerHello(context.Background(), protocol.RunnerHelloFrame{
		ProtocolVersion:  1,
		MachineID:        "worker-1",
		RunnerInstanceID: "run_new_good",
		RunnerVersion:    "v0.4.0",
		OS:               runtime.GOOS,
		Arch:             runtime.GOARCH,
	}, 45000); err != nil {
		t.Fatal(err)
	}
	rcNewGood := newRunnerConn("worker-1", "run_new_good", nil, nil, nil)
	rcNewGood.goos, rcNewGood.arch = runtime.GOOS, runtime.GOARCH
	srv.runners.register(rcNewGood)
	defer srv.runners.unregister(rcNewGood)

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("updateRunner did not succeed after new instanceID + v0.4.0 reconnected")
	}
	srv.updates.mu.Lock()
	gotState := srv.updates.nodes["worker-1"].State
	srv.updates.mu.Unlock()
	if gotState != protocol.UpdateSucceeded {
		t.Fatalf("worker-1 final state = %q, want succeeded", gotState)
	}
}

func TestHubStandaloneUpdatesWhenPrimaryRunnerIsBundled(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("unix core test")
	}
	name := updater.AssetName("core", "v0.4.0", runtime.GOOS, runtime.GOARCH)
	archive := buildHubTestTar(map[string]string{
		"release/h8o-hub":    "new-hub",
		"release/h8o-runner": "new-runner-unused",
		"release/h8o":        "new-cli",
	})
	sum := sha256.Sum256(archive)
	sha := hex.EncodeToString(sum[:])
	assetPath := "/Hebi8/hebi8-Orbit/releases/download/v0.4.0/" + name
	sumsPath := "/Hebi8/hebi8-Orbit/releases/download/v0.4.0/SHA256SUMS.txt"

	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case assetPath:
			_, _ = w.Write(archive)
		case sumsPath:
			_, _ = w.Write([]byte(sha + "  " + name + "\n"))
		default:
			w.WriteHeader(404)
		}
	}))
	defer mock.Close()

	dir := t.TempDir()
	hubBin := filepath.Join(dir, "h8o-hub")
	_ = os.WriteFile(hubBin, []byte("old-hub"), 0o755)
	_ = os.WriteFile(filepath.Join(dir, "h8o"), []byte("old-cli"), 0o755)
	_ = os.WriteFile(filepath.Join(dir, "h8o-runner"), []byte("untouched-runner"), 0o755)

	restarted := false
	srv, st, cancel := newUpdateTestServer(t, "v0.3.2", hubBin, func() { restarted = true })
	defer func() {
		cancel()
		srv.Shutdown()
		_ = st.Close()
	}()
	srv.updates.client = updater.Client{BaseURL: mock.URL, HTTP: mock.Client()}
	if err := st.SyncRegistry(context.Background(), filepath.Dir(dir), protocol.ProjectsConfig{SchemaVersion: 1, Projects: map[string]protocol.ProjectConfig{}}, protocol.MachinesConfig{
		SchemaVersion: 1,
		Machines: map[string]protocol.MachineConfig{
			"hub-node": {DisplayName: "Hub", Transport: protocol.TransportLocalWS},
		},
	}); err != nil {
		t.Fatal(err)
	}

	// Register a primary Runner advertising RunnerCapAppBundle while Hub itself is standalone.
	rc := newRunnerConn("hub-node", "run_bundled", nil, []string{protocol.RunnerCapAppBundle}, nil)
	rc.goos, rc.arch = runtime.GOOS, runtime.GOARCH
	srv.runners.register(rc)
	defer srv.runners.unregister(rc)

	rel := &protocol.ReleaseInfo{
		Tag:          "v0.4.0",
		Version:      "0.4.0",
		ChecksumsURL: mock.URL + sumsPath,
		Assets:       []protocol.ReleaseAsset{{Name: name, URL: mock.URL + assetPath, SHA256: sha}},
	}
	srv.updates.mu.Lock()
	srv.updates.latest = rel
	srv.updates.job = &protocol.FleetUpdateJobStatus{ID: "upd_standalone_hub", Target: protocol.UpdateTargetHub, Version: "v0.4.0", State: protocol.UpdateChecking}
	srv.updates.running = true
	srv.updates.mu.Unlock()

	srv.runFleetUpdate(protocol.TriggerUpdateRequest{Target: protocol.UpdateTargetHub}, rel)

	select {
	case frame := <-rc.sendCh:
		t.Fatalf("bundled primary runner should not receive self_update RPC, got: %s", string(frame.data))
	default:
	}
	if !restarted {
		t.Fatal("standalone Hub should have updated and triggered restart despite bundled primary runner")
	}
	if got, _ := os.ReadFile(hubBin); string(got) != "new-hub" {
		t.Fatalf("h8o-hub = %q, want new-hub", got)
	}
	if got, _ := os.ReadFile(filepath.Join(dir, "h8o")); string(got) != "new-cli" {
		t.Fatalf("h8o = %q, want new-cli", got)
	}
	if got, _ := os.ReadFile(filepath.Join(dir, "h8o-runner")); string(got) != "untouched-runner" {
		t.Fatalf("h8o-runner should be skipped (skipRunner=true), got %q", got)
	}
	srv.updates.mu.Lock()
	jobState := srv.updates.job.State
	srv.updates.mu.Unlock()
	if jobState != protocol.UpdateRestarting {
		t.Fatalf("job state = %q, want restarting", jobState)
	}
}

func TestHubUpdateStatusEmptyAndUnparseableRunnerVersions(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("unix core test")
	}
	dir := t.TempDir()
	hubBin := filepath.Join(dir, "h8o-hub")
	_ = os.WriteFile(hubBin, []byte("hub"), 0o755)

	srv, st, cancel := newUpdateTestServer(t, "v0.4.0", hubBin, nil)
	defer func() {
		cancel()
		srv.Shutdown()
		_ = st.Close()
	}()
	if err := st.SyncRegistry(context.Background(), filepath.Dir(dir), protocol.ProjectsConfig{SchemaVersion: 1, Projects: map[string]protocol.ProjectConfig{}}, protocol.MachinesConfig{
		SchemaVersion: 1,
		Machines: map[string]protocol.MachineConfig{
			"runner-empty":   {DisplayName: "Empty Version", Transport: protocol.TransportRemoteWS},
			"runner-unknown": {DisplayName: "Unknown Version", Transport: protocol.TransportRemoteWS},
			"runner-current": {DisplayName: "Current Version", Transport: protocol.TransportRemoteWS},
		},
	}); err != nil {
		t.Fatal(err)
	}
	for id, ver := range map[string]string{
		"runner-empty":   "",
		"runner-unknown": "unknown",
		"runner-current": "v0.4.0",
	} {
		if _, err := st.ReconcileRunnerHello(context.Background(), protocol.RunnerHelloFrame{
			ProtocolVersion:  1,
			MachineID:        id,
			RunnerInstanceID: "inst_" + id,
			RunnerVersion:    ver,
			OS:               runtime.GOOS,
			Arch:             runtime.GOARCH,
		}, 45000); err != nil {
			t.Fatal(err)
		}
		rc := newRunnerConn(id, "inst_"+id, nil, nil, nil)
		rc.goos, rc.arch = runtime.GOOS, runtime.GOARCH
		srv.runners.register(rc)
		defer srv.runners.unregister(rc)
	}

	srv.updates.mu.Lock()
	srv.updates.latest = &protocol.ReleaseInfo{Tag: "v0.4.0", Version: "0.4.0"}
	srv.updates.mu.Unlock()

	resp := srv.updateStatus(context.Background())
	byID := map[string]protocol.NodeUpdateStatus{}
	for _, n := range resp.Nodes {
		byID[n.MachineID] = n
	}
	for _, id := range []string{"runner-empty", "runner-unknown"} {
		n := byID[id]
		if !n.CanSelfUpdate || !n.UpdateAvailable || n.State != protocol.UpdateIdle {
			t.Fatalf("%s = %+v, want CanSelfUpdate=true UpdateAvailable=true State=idle", id, n)
		}
	}
	cur := byID["runner-current"]
	if !cur.CanSelfUpdate || cur.UpdateAvailable || cur.State != protocol.UpdateUpToDate {
		t.Fatalf("runner-current = %+v, want CanSelfUpdate=true UpdateAvailable=false State=up_to_date", cur)
	}
}
