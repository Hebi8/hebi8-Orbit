package runner_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	acp "github.com/coder/acp-go-sdk"

	"github.com/Hebi8/hebi8-Orbit/internal/hub"
	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/runner"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

// FakeAcpDriver is a deterministic, race-safe in-memory implementation of AcpAdapterDriver
// supporting scripted tool calls, unsolicited Swarm tail updates, permission prompts,
// session close hooks, and config option calibration testing.
type FakeAcpDriver struct {
	mu             sync.Mutex
	onUpdate       runner.SessionUpdateHandler
	onPerm         runner.PermissionHandler
	onElicit       runner.ElicitationHandler
	supportsResume bool
	supportsLoad   bool
	supportsMetaSP bool
	supportsImage  bool
	nextSessSeq    int
	liveSessions   map[acp.SessionId]bool
	sessionCWD     map[acp.SessionId]string
	sessionConfig  map[acp.SessionId]map[string]string
	newCalls       []string
	resumeCalls    []acp.SessionId
	closeCalls     []acp.SessionId
	configCalls    []string // "sid:key=val"
	promptCalls    []string // "sid:prompt"
	promptBlocks   [][]acp.ContentBlock
	cancelCalls    []acp.SessionId
	systemPrompts  []string

	OnNewSession        func(ctx context.Context, cwd, systemPromptAppend string)
	OnResumeSession     func(ctx context.Context, sid acp.SessionId, cwd string) error
	OnLoadSession       func(ctx context.Context, sid acp.SessionId, cwd string) error
	OnCloseSession      func(ctx context.Context, sid acp.SessionId) error
	OnSetConfigOption   func(ctx context.Context, sid acp.SessionId, key, val string) (acp.SetSessionConfigOptionResponse, error)
	OnPrompt            func(ctx context.Context, d *FakeAcpDriver, sid acp.SessionId, promptText string) (acp.PromptResponse, error)
	OnPromptBlocks      func(ctx context.Context, d *FakeAcpDriver, sid acp.SessionId, blocks []acp.ContentBlock) (acp.PromptResponse, error)
	SimulateMCPFallback bool
}

func NewFakeAcpDriver() *FakeAcpDriver {
	return &FakeAcpDriver{
		supportsResume: true,
		supportsLoad:   true,
		supportsMetaSP: true,
		supportsImage:  true,
		liveSessions:   map[acp.SessionId]bool{},
		sessionCWD:     map[acp.SessionId]string{},
		sessionConfig:  map[acp.SessionId]map[string]string{},
	}
}

func (f *FakeAcpDriver) Start(ctx context.Context, onUpdate runner.SessionUpdateHandler, onPerm runner.PermissionHandler) error {
	f.mu.Lock()
	f.onUpdate = onUpdate
	f.onPerm = onPerm
	f.mu.Unlock()
	return nil
}

func (f *FakeAcpDriver) Close(ctx context.Context) error { return nil }

func (f *FakeAcpDriver) SupportsResume() bool           { return f.supportsResume }
func (f *FakeAcpDriver) SupportsLoad() bool             { return f.supportsLoad }
func (f *FakeAcpDriver) SupportsMetaSystemPrompt() bool { return f.supportsMetaSP }
func (f *FakeAcpDriver) SupportsImagePrompt() bool      { return f.supportsImage }

func (f *FakeAcpDriver) IsSessionLiveInMemory(sid acp.SessionId) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.liveSessions[sid]
}

func (f *FakeAcpDriver) EmitUpdate(ctx context.Context, sid acp.SessionId, upd acp.SessionUpdate) error {
	f.mu.Lock()
	h := f.onUpdate
	f.mu.Unlock()
	if h == nil {
		return nil
	}
	return h(ctx, acp.SessionNotification{SessionId: sid, Update: upd})
}

func (f *FakeAcpDriver) SetElicitationHandler(h runner.ElicitationHandler) {
	f.mu.Lock()
	f.onElicit = h
	f.mu.Unlock()
}

func (f *FakeAcpDriver) AskElicitation(ctx context.Context, req acp.CreateElicitationRequest) (acp.CreateElicitationResponse, error) {
	f.mu.Lock()
	h := f.onElicit
	f.mu.Unlock()
	if h == nil {
		return acp.CreateElicitationResponse{Cancel: &acp.CreateElicitationCancel{Action: "cancel"}}, nil
	}
	return h(ctx, req)
}

func (f *FakeAcpDriver) AskPermission(ctx context.Context, req acp.RequestPermissionRequest) (acp.RequestPermissionResponse, error) {
	f.mu.Lock()
	h := f.onPerm
	f.mu.Unlock()
	if h == nil {
		return acp.RequestPermissionResponse{Outcome: acp.NewRequestPermissionOutcomeCancelled()}, nil
	}
	return h(ctx, req)
}

func (f *FakeAcpDriver) NewSession(ctx context.Context, cwd, systemPromptAppend string) (acp.NewSessionResponse, error) {
	f.mu.Lock()
	hook := f.OnNewSession
	f.mu.Unlock()
	if hook != nil {
		hook(ctx, cwd, systemPromptAppend)
	}
	f.mu.Lock()
	f.nextSessSeq++
	sid := acp.SessionId(fmt.Sprintf("fake-ses-%d", f.nextSessSeq))
	f.liveSessions[sid] = true
	f.sessionCWD[sid] = cwd
	f.sessionConfig[sid] = map[string]string{"model": "gemini-4-neon", "thought_level": "high", "mode": "default"}
	f.newCalls = append(f.newCalls, cwd)
	f.systemPrompts = append(f.systemPrompts, systemPromptAppend)
	attached := len(runner.SessionMCPServersFromContext(ctx)) > 0 && !f.SimulateMCPFallback
	f.mu.Unlock()
	runner.ReportSessionMCPAttached(ctx, attached)
	return acp.NewSessionResponse{SessionId: sid}, nil
}

func (f *FakeAcpDriver) ResumeSession(ctx context.Context, sid acp.SessionId, cwd string) (acp.ResumeSessionResponse, error) {
	f.mu.Lock()
	hook := f.OnResumeSession
	f.resumeCalls = append(f.resumeCalls, sid)
	f.mu.Unlock()
	if hook != nil {
		if err := hook(ctx, sid, cwd); err != nil {
			return acp.ResumeSessionResponse{}, err
		}
	}
	f.mu.Lock()
	f.liveSessions[sid] = true
	f.sessionCWD[sid] = cwd
	// Simulate real agy Spike finding: ResumeSession resets config options back to CLI defaults!
	f.sessionConfig[sid] = map[string]string{"model": "gemini-4-neon", "thought_level": "high", "mode": "default"}
	attached := len(runner.SessionMCPServersFromContext(ctx)) > 0 && !f.SimulateMCPFallback
	f.mu.Unlock()
	runner.ReportSessionMCPAttached(ctx, attached)
	return acp.ResumeSessionResponse{}, nil
}

func (f *FakeAcpDriver) LoadSession(ctx context.Context, sid acp.SessionId, cwd string) (acp.LoadSessionResponse, error) {
	f.mu.Lock()
	hook := f.OnLoadSession
	f.mu.Unlock()
	if hook != nil {
		if err := hook(ctx, sid, cwd); err != nil {
			return acp.LoadSessionResponse{}, err
		}
	}
	f.mu.Lock()
	f.liveSessions[sid] = true
	f.sessionCWD[sid] = cwd
	f.sessionConfig[sid] = map[string]string{"model": "gemini-4-neon", "thought_level": "high", "mode": "default"}
	attached := len(runner.SessionMCPServersFromContext(ctx)) > 0 && !f.SimulateMCPFallback
	f.mu.Unlock()
	runner.ReportSessionMCPAttached(ctx, attached)
	return acp.LoadSessionResponse{}, nil
}

func (f *FakeAcpDriver) CloseSession(ctx context.Context, sid acp.SessionId) error {
	f.mu.Lock()
	hook := f.OnCloseSession
	f.closeCalls = append(f.closeCalls, sid)
	f.mu.Unlock()
	if hook != nil {
		if err := hook(ctx, sid); err != nil {
			return err
		}
	}
	f.mu.Lock()
	delete(f.liveSessions, sid)
	f.mu.Unlock()
	return nil
}

func (f *FakeAcpDriver) SetConfigOption(ctx context.Context, sid acp.SessionId, configID, value string) (acp.SetSessionConfigOptionResponse, error) {
	f.mu.Lock()
	hook := f.OnSetConfigOption
	f.configCalls = append(f.configCalls, fmt.Sprintf("%s:%s=%s", sid, configID, value))
	f.mu.Unlock()
	if hook != nil {
		return hook(ctx, sid, configID, value)
	}
	f.mu.Lock()
	if f.sessionConfig[sid] == nil {
		f.sessionConfig[sid] = map[string]string{}
	}
	f.sessionConfig[sid][configID] = value
	opts := make([]acp.SessionConfigOption, 0, len(f.sessionConfig[sid]))
	for k, v := range f.sessionConfig[sid] {
		opts = append(opts, acp.SessionConfigOption{
			Select: &acp.SessionConfigOptionSelect{
				Id:           acp.SessionConfigId(k),
				Name:         k,
				Type:         "select",
				CurrentValue: acp.SessionConfigValueId(v),
			},
		})
	}
	f.mu.Unlock()
	return acp.SetSessionConfigOptionResponse{ConfigOptions: opts}, nil
}

func (f *FakeAcpDriver) SetSessionMode(_ context.Context, sid acp.SessionId, modeID string) (acp.SetSessionModeResponse, error) {
	f.mu.Lock()
	f.configCalls = append(f.configCalls, fmt.Sprintf("%s:mode=%s", sid, modeID))
	if f.sessionConfig[sid] == nil {
		f.sessionConfig[sid] = map[string]string{}
	}
	f.sessionConfig[sid]["mode"] = modeID
	f.mu.Unlock()
	return acp.SetSessionModeResponse{}, nil
}

func (f *FakeAcpDriver) Prompt(ctx context.Context, sid acp.SessionId, promptText string) (acp.PromptResponse, error) {
	f.mu.Lock()
	hook := f.OnPrompt
	f.promptCalls = append(f.promptCalls, fmt.Sprintf("%s:%s", sid, promptText))
	f.mu.Unlock()
	if hook != nil {
		return hook(ctx, f, sid, promptText)
	}
	return acp.PromptResponse{StopReason: acp.StopReasonEndTurn}, nil
}

func (f *FakeAcpDriver) PromptBlocks(ctx context.Context, sid acp.SessionId, blocks []acp.ContentBlock) (acp.PromptResponse, error) {
	f.mu.Lock()
	hook := f.OnPromptBlocks
	cp := append([]acp.ContentBlock(nil), blocks...)
	f.promptBlocks = append(f.promptBlocks, cp)
	f.mu.Unlock()
	if hook != nil {
		return hook(ctx, f, sid, cp)
	}
	var parts []string
	for _, b := range cp {
		if b.Text != nil {
			parts = append(parts, b.Text.Text)
		}
	}
	return f.Prompt(ctx, sid, strings.Join(parts, "\n"))
}

func (f *FakeAcpDriver) Cancel(ctx context.Context, sid acp.SessionId) error {
	f.mu.Lock()
	f.cancelCalls = append(f.cancelCalls, sid)
	f.mu.Unlock()
	return nil
}

// --- Test Harness Helpers ---

type testEnv struct {
	t         *testing.T
	tmpDir    string
	repoDir   string
	dataDir   string
	cfgDir    string
	st        *store.Store
	srv       *hub.Server
	ts        *httptest.Server
	hubWSURL  string
	hubTok    string
	remoteTok string
}

func newTestEnv(t *testing.T) *testEnv {
	t.Helper()
	ctx := context.Background()
	tmp := t.TempDir()
	cfgDir := filepath.Join(tmp, "config")
	dataDir := filepath.Join(tmp, "data")
	repoDir := filepath.Join(tmp, "repo")
	_ = os.MkdirAll(cfgDir, 0o755)
	_ = os.MkdirAll(repoDir, 0o755)

	// Initialize real git repo with an initial commit
	gitEnv := append(os.Environ(),
		"GIT_AUTHOR_NAME=Tester", "GIT_AUTHOR_EMAIL=tester@example.com",
		"GIT_COMMITTER_NAME=Tester", "GIT_COMMITTER_EMAIL=tester@example.com",
	)
	runG := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = repoDir
		cmd.Env = gitEnv
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, string(out))
		}
	}
	runG("init", "-b", "main")
	_ = os.WriteFile(filepath.Join(repoDir, "app.go"), []byte("package main\n\nfunc main() {}\n"), 0o644)
	runG("add", ".")
	runG("commit", "-m", "initial")

	hubToken := "secret-hub-test-token-456"
	hubSum := sha256.Sum256([]byte(hubToken))
	hubTokenHash := "sha256:" + hex.EncodeToString(hubSum[:])

	remoteToken := "secret-runner-test-token-123"
	sum := sha256.Sum256([]byte(remoteToken))
	tokenHash := "sha256:" + hex.EncodeToString(sum[:])

	machinesYAML := fmt.Sprintf(`schemaVersion: 1
machines:
  hub-node:
    displayName: "hub-node"
    transport: local_ws
    tailscaleHost: "orbit.example.ts.net"
    tokenHash: %q
    capabilities: [primary-dev]
  mac-node:
    displayName: "mac-node"
    transport: remote_ws
    tailscaleHost: "mac-node.example.ts.net"
    tokenHash: %q
    capabilities: [macos-env, xcode]
`, hubTokenHash, tokenHash)
	projectsYAML := fmt.Sprintf(`schemaVersion: 1
projects:
  demo-app:
    displayName: "demo-app"
    repoIdentity: "github.com/example-org/demo-app"
    defaultBranch: "main"
    defaultCapability: "primary-dev"
    defaultAdapter: "agy"
    defaultModelConfig:
      model: "gemini-4-neon"
      thought_level: "high"
      mode: "auto"
    ideScheme: "cursor"
    anchors:
      primary-dev:
        machine: "hub-node"
        repoPath: %q
        worktreeRoot: %q
      macos-env:
        machine: "mac-node"
        repoPath: %q
        worktreeRoot: %q
`, filepath.ToSlash(repoDir), filepath.ToSlash(filepath.Join(dataDir, "wt-hub")),
		filepath.ToSlash(repoDir), filepath.ToSlash(filepath.Join(dataDir, "wt-mac")))

	_ = os.WriteFile(filepath.Join(cfgDir, "machines.yaml"), []byte(machinesYAML), 0o644)
	_ = os.WriteFile(filepath.Join(cfgDir, "projects.yaml"), []byte(projectsYAML), 0o644)

	st, err := store.Open(ctx, filepath.Join(dataDir, "orbit.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	cfg := protocol.DefaultHubConfig()
	cfg.ConfigDir = cfgDir
	cfg.DataDir = dataDir
	cfg.DevOpen = true

	srv, err := hub.NewServer(ctx, hub.ServerOptions{
		HubConfig:           cfg,
		Store:               st,
		HeartbeatInterval:   200 * time.Millisecond,
		LeaseTTL:            30 * time.Second,
		MaintenanceInterval: 200 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Shutdown)

	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws/runner"
	return &testEnv{
		t:         t,
		tmpDir:    tmp,
		repoDir:   repoDir,
		dataDir:   dataDir,
		cfgDir:    cfgDir,
		st:        st,
		srv:       srv,
		ts:        ts,
		hubWSURL:  wsURL,
		hubTok:    hubToken,
		remoteTok: remoteToken,
	}
}

func (e *testEnv) startRunner(machineID, token, outboxPath string, drv *FakeAcpDriver, mutate func(*runner.Config)) *runner.Runner {
	e.t.Helper()
	if token == "" {
		if machineID == "hub-node" {
			token = e.hubTok
		} else if machineID == "mac-node" {
			token = e.remoteTok
		}
	}
	if outboxPath == "" {
		outboxPath = filepath.Join(e.dataDir, fmt.Sprintf("outbox-%s-%d.sqlite", machineID, time.Now().UnixNano()))
	}
	sockDir, err := os.MkdirTemp("", "orb-")
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	cfg := runner.Config{
		MachineID:               machineID,
		HubWSURL:                e.hubWSURL,
		HubHTTPURL:              e.ts.URL,
		BearerToken:             token,
		DataDir:                 e.dataDir,
		OutboxDBPath:            outboxPath,
		SocketPath:              filepath.Join(sockDir, "r.sock"),
		Driver:                  drv,
		ConfigApplyTimeout:      300 * time.Millisecond,
		ChunkCoalesceWindow:     20 * time.Millisecond,
		DefaultSwarmIdleTimeout: 5 * time.Second,
		ReconnectInitialDelay:   50 * time.Millisecond,
		ReconnectMaxDelay:       200 * time.Millisecond,
	}
	if mutate != nil {
		mutate(&cfg)
	}
	r, err := runner.New(context.Background(), cfg)
	if err != nil {
		e.t.Fatalf("runner.New: %v", err)
	}
	if err := r.Start(context.Background()); err != nil {
		e.t.Fatalf("runner.Start: %v", err)
	}
	e.t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = r.Close(ctx)
	})

	eventually(e.t, 3*time.Second, func() bool {
		return e.srv.RunnerGateway().ActiveRunnerInstanceID(machineID) == r.InstanceID()
	}, "runner did not connect to hub")
	return r
}

func (e *testEnv) apiReq(method, path string, body any, headers map[string]string) (*http.Response, []byte) {
	e.t.Helper()
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			e.t.Fatal(err)
		}
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, e.ts.URL+path, r)
	if err != nil {
		e.t.Fatal(err)
	}
	if method != http.MethodGet {
		req.Header.Set("X-Orbit-Request", "1")
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	return resp, raw
}

func eventually(t *testing.T, timeout time.Duration, cond func() bool, msg string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timeout after %v: %s", timeout, msg)
}
