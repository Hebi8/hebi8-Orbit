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
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	acp "github.com/coder/acp-go-sdk"
	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"github.com/Hebi8/hebi8-Orbit/internal/hub"
	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/runner"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

func buildBusdForRunnerLeaseTest(t *testing.T) string {
	t.Helper()
	binName := "h8o-busd"
	if runtime.GOOS == "windows" {
		binName += ".exe"
	}
	outDir, err := os.MkdirTemp("", "h8o3cb*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(outDir) })
	outPath := filepath.Join(outDir, binName)
	cmd := exec.Command("go", "build", "-o", outPath, "./cmd/h8o-busd")
	cmd.Dir = filepath.Join("..", "..", "busd")
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build h8o-busd: %v\n%s", err, string(out))
	}
	return outPath
}

type runnerLeaseEnv struct {
	t        *testing.T
	st       *store.Store
	srv      *hub.Server
	ts       *httptest.Server
	hubWSURL string
	hubTok   string
	repoDir  string
	dataDir  string
}

func setupLeaseEnv(t *testing.T, transport protocol.TransportMode, hbInterval, leaseTTL, maintInterval time.Duration) *runnerLeaseEnv {
	t.Helper()
	busBin := buildBusdForRunnerLeaseTest(t)
	ctx := context.Background()
	tmp, err := os.MkdirTemp("", "h8o3cl*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmp) })

	cfgDir := filepath.Join(tmp, "cfg")
	dataDir := filepath.Join(tmp, "d")
	repoDir := filepath.Join(tmp, "repo")
	_ = os.MkdirAll(cfgDir, 0o755)
	_ = os.MkdirAll(repoDir, 0o755)

	gitEnv := append(os.Environ(),
		"GIT_AUTHOR_NAME=Tester", "GIT_AUTHOR_EMAIL=tester@example.com",
		"GIT_COMMITTER_NAME=Tester", "GIT_COMMITTER_EMAIL=tester@example.com",
	)
	runGit := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = repoDir
		cmd.Env = gitEnv
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, string(out))
		}
	}
	runGit("init", "-b", "main")
	_ = os.WriteFile(filepath.Join(repoDir, "app.go"), []byte("package main\n\nfunc main() {}\n"), 0o644)
	runGit("add", ".")
	runGit("commit", "-m", "initial")

	hubToken := "runner-token-lease"
	sum := sha256.Sum256([]byte(hubToken))
	hubTokenHash := "sha256:" + hex.EncodeToString(sum[:])

	machinesYAML := fmt.Sprintf(`schemaVersion: 1
machines:
  hub-node:
    displayName: "hub-node"
    transport: %s
    tailscaleHost: "orbit.example.ts.net"
    tokenHash: %q
    capabilities: [primary-dev]
`, transport, hubTokenHash)
	projectsYAML := fmt.Sprintf(`schemaVersion: 1
projects:
  demo-app:
    displayName: "demo-app"
    repoIdentity: "github.com/example-org/demo-app"
    defaultBranch: "main"
    defaultCapability: "primary-dev"
    defaultAdapter: "agy"
    anchors:
      primary-dev:
        machine: "hub-node"
        repoPath: %q
`, filepath.ToSlash(repoDir))
	_ = os.WriteFile(filepath.Join(cfgDir, "machines.yaml"), []byte(machinesYAML), 0o644)
	_ = os.WriteFile(filepath.Join(cfgDir, "projects.yaml"), []byte(projectsYAML), 0o644)

	st, err := store.Open(ctx, filepath.Join(dataDir, "orbit.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	hubCfg := protocol.DefaultHubConfig()
	hubCfg.ListenAddr = "127.0.0.1:0"
	hubCfg.DataDir = dataDir
	hubCfg.ConfigDir = cfgDir
	hubCfg.DevOpen = true

	srv, err := hub.NewServer(ctx, hub.ServerOptions{
		HubConfig:           hubCfg,
		Store:               st,
		HeartbeatInterval:   hbInterval,
		LeaseTTL:            leaseTTL,
		MaintenanceInterval: maintInterval,
		BusBin:              busBin,
	})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	maintCtx, maintCancel := context.WithCancel(context.Background())
	var maintWG sync.WaitGroup
	srv.StartMaintenance(maintCtx, &maintWG)
	t.Cleanup(func() {
		maintCancel()
		maintWG.Wait()
		srv.Shutdown()
	})

	return &runnerLeaseEnv{
		t:        t,
		st:       st,
		srv:      srv,
		ts:       ts,
		hubWSURL: "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws/runner",
		hubTok:   hubToken,
		repoDir:  repoDir,
		dataDir:  dataDir,
	}
}

func (e *runnerLeaseEnv) doAPI(method, path string, body any) (int, []byte) {
	e.t.Helper()
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			e.t.Fatal(err)
		}
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, e.ts.URL+path, rdr)
	if err != nil {
		e.t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if method != http.MethodGet && method != http.MethodHead {
		req.Header.Set("X-Orbit-Request", "1")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, raw
}

func (e *runnerLeaseEnv) mailboxPresence(taskID string) string {
	e.t.Helper()
	code, raw := e.doAPI(http.MethodGet, "/api/v1/bus/backplane", nil)
	if code != http.StatusOK {
		e.t.Fatalf("GET /api/v1/bus/backplane = %d: %s", code, string(raw))
	}
	var bp protocol.BusBackplaneResponse
	if err := json.Unmarshal(raw, &bp); err != nil {
		e.t.Fatal(err)
	}
	want := "task:" + taskID
	for _, mb := range bp.Mailboxes {
		if mb.MailboxID == want {
			return mb.Presence
		}
	}
	return ""
}

// TestLeaseRenewalUnderBacklogAndDisconnect proves §4.4 `3C 租约` part 1:
//   - Single Runner running two concurrent sessions with heavy Outbox streaming backlog
//   - Short disconnect (< leaseTTL) reconnects and renews leases cleanly, recording dispatched_at / runner_received_at / last_renewed_at / reconciled_at
//   - Stopping the Runner leaves its attempt to expire and the busd mailbox to return to idle.
func TestLeaseRenewalUnderBacklogAndDisconnect(t *testing.T) {
	env := setupLeaseEnv(t, protocol.TransportLocalWS, 120*time.Millisecond, 900*time.Millisecond, 100*time.Millisecond)
	ctx := context.Background()

	drv := NewFakeAcpDriver()
	enteredA := make(chan struct{}, 1)
	enteredB := make(chan struct{}, 1)
	releaseA := make(chan struct{})
	releaseB := make(chan struct{})

	drv.OnPrompt = func(pctx context.Context, d *FakeAcpDriver, sid acp.SessionId, promptText string) (acp.PromptResponse, error) {
		// Flood Outbox with 40 streaming chunks per concurrent session to exercise heartbeat priority & throttling.
		for i := 0; i < 40; i++ {
			_ = d.EmitUpdate(pctx, sid, acp.UpdateAgentMessageText(fmt.Sprintf("chunk-%d ", i)))
		}
		if strings.Contains(promptText, "SESSION_ALPHA") {
			select {
			case enteredA <- struct{}{}:
			default:
			}
			select {
			case <-releaseA:
				_ = d.EmitUpdate(pctx, sid, acp.UpdateAgentMessageText("ALPHA_DONE"))
				return acp.PromptResponse{StopReason: acp.StopReasonEndTurn}, nil
			case <-pctx.Done():
				return acp.PromptResponse{StopReason: acp.StopReasonCancelled}, pctx.Err()
			}
		}
		select {
		case enteredB <- struct{}{}:
		default:
		}
		select {
		case <-releaseB:
			_ = d.EmitUpdate(pctx, sid, acp.UpdateAgentMessageText("BETA_DONE"))
			return acp.PromptResponse{StopReason: acp.StopReasonEndTurn}, nil
		case <-pctx.Done():
			return acp.PromptResponse{StopReason: acp.StopReasonCancelled}, pctx.Err()
		}
	}

	rDataDir, err := os.MkdirTemp("", "h8orun*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(rDataDir) })

	rn, err := runner.New(ctx, runner.Config{
		MachineID:                   "hub-node",
		HubWSURL:                    env.hubWSURL,
		HubHTTPURL:                  env.ts.URL,
		BearerToken:                 env.hubTok,
		DataDir:                     rDataDir,
		MaxLiveWorkers:              4,
		Driver:                      drv,
		ChunkCoalesceWindow:         5 * time.Millisecond,
		ReconnectInitialDelay:       60 * time.Millisecond,
		ReconnectMaxDelay:           150 * time.Millisecond,
		OutboxRetransmitMinInterval: 2 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := rn.Start(ctx); err != nil {
		t.Fatal(err)
	}
	var rnClosed atomic.Bool
	t.Cleanup(func() {
		if rnClosed.CompareAndSwap(false, true) {
			_ = rn.Close(context.Background())
		}
	})

	eventually(t, 3*time.Second, func() bool {
		return env.srv.RunnerGateway().IsConnected("hub-node")
	}, "runner connected")

	// Start two concurrent sessions on the same Runner.
	codeA, rawA := env.doAPI(http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title: "Dual Session Alpha",
		Goal:  "SESSION_ALPHA concurrent run",
	})
	if codeA != http.StatusCreated {
		t.Fatalf("create task A = %d: %s", codeA, string(rawA))
	}
	var crA protocol.CreateTaskResponse
	_ = json.Unmarshal(rawA, &crA)

	codeB, rawB := env.doAPI(http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title: "Dual Session Beta",
		Goal:  "SESSION_BETA concurrent run",
	})
	if codeB != http.StatusCreated {
		t.Fatalf("create task B = %d: %s", codeB, string(rawB))
	}
	var crB protocol.CreateTaskResponse
	_ = json.Unmarshal(rawB, &crB)

	select {
	case <-enteredA:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for Session Alpha to enter Prompt")
	}
	select {
	case <-enteredB:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for Session Beta to enter Prompt")
	}

	// Wait for at least one heartbeat lease renewal while both sessions are streaming.
	eventually(t, 3*time.Second, func() bool {
		recA, e1 := env.st.GetAttemptRecord(ctx, crA.Attempt.AttemptID)
		recB, e2 := env.st.GetAttemptRecord(ctx, crB.Attempt.AttemptID)
		return e1 == nil && e2 == nil &&
			recA.DispatchedAt > 0 && recA.RunnerReceivedAt > 0 && recA.LastRenewedAt > 0 &&
			recB.DispatchedAt > 0 && recB.RunnerReceivedAt > 0 && recB.LastRenewedAt > 0 &&
			env.mailboxPresence(crA.Task.TaskID) == "running" &&
			env.mailboxPresence(crB.Task.TaskID) == "running"
	}, "dual sessions recorded dispatch/receive/renew timestamps and running busd presence")

	// Short disconnect (< 900ms leaseTTL): Runner reconnects within ~100ms, reconciles & renews leases!
	rn.SimulateAbruptDisconnect()
	eventually(t, 3*time.Second, func() bool {
		recA, err := env.st.GetAttemptRecord(ctx, crA.Attempt.AttemptID)
		return err == nil && recA.ReconciledAt > 0 && recA.State == protocol.AttemptRunning
	}, "Session Alpha reconciled and renewed across short disconnect")

	// Complete Session Alpha cleanly after short disconnect recovery.
	close(releaseA)
	eventually(t, 4*time.Second, func() bool {
		recA, err := env.st.GetAttemptRecord(ctx, crA.Attempt.AttemptID)
		return err == nil && recA.State == protocol.AttemptSucceeded && env.mailboxPresence(crA.Task.TaskID) == "idle"
	}, "Session Alpha succeeded and synced busd presence to idle")

	// Stop the process entirely so Session Beta cannot be re-adopted.
	if rnClosed.CompareAndSwap(false, true) {
		_ = rn.Close(ctx)
	}

	eventually(t, 4*time.Second, func() bool {
		recB, err := env.st.GetAttemptRecord(ctx, crB.Attempt.AttemptID)
		if err != nil || recB.State != protocol.AttemptExpired {
			return false
		}
		if recB.ExecutionDisposition != protocol.ExecutionPossiblyExecuted {
			t.Fatalf("expected ExecutionPossiblyExecuted on expired running attempt, got %q", recB.ExecutionDisposition)
		}
		if strings.Contains(recB.ErrorDetail, "可安全重跑") {
			t.Fatalf("error detail must NOT claim 可安全重跑, got %q", recB.ErrorDetail)
		}
		tB, err := env.st.GetTask(ctx, crB.Task.TaskID)
		if err != nil || tB.ActiveAttemptID != "" {
			return false
		}
		return env.mailboxPresence(crB.Task.TaskID) == "idle"
	}, "Session Beta expired across lease TTL, marked possibly_executed without 可安全重跑, and synced busd presence to idle")

	// Verify open inbox alert also omits "可安全重跑".
	_, rawBoot := env.doAPI(http.MethodGet, "/api/bootstrap", nil)
	if strings.Contains(string(rawBoot), "可安全重跑") {
		t.Fatalf("bootstrap inbox items must not contain 可安全重跑: %s", string(rawBoot))
	}
}

// TestLeaseExpiryRejectsStaleStartAndIsolatesLateSuccess proves §4.4 `3C 租约` part 2:
//   - Pre-start expired dispatch does NOT invoke ACP Prompt and settles as confirmed_unstarted
//   - Both periodic scan expiry AND frame-ingest expiry synchronize task state and busd mailbox presence, quarantining warm providerSessionId while preserving worktreePath
//   - Late succeeded result after expiry records late_completed for lookback without overwriting successor turn, readyVersion, deliveries, or parent receipts
//   - Hidden rollover :seal downgrade to cold fallback happens strictly ONCE across repeated Runner restarts/reconciles
func TestLeaseExpiryRejectsStaleStartAndIsolatesLateSuccess(t *testing.T) {
	env := setupLeaseEnv(t, protocol.TransportLocalWS, 5*time.Second, 30*time.Second, 30*time.Second)
	ctx := context.Background()

	// 1. Pre-start expired dispatch -> Runner refuses to execute Prompt and emits confirmed_unstarted!
	var promptCount atomic.Int32
	drv := NewFakeAcpDriver()
	drv.OnPrompt = func(pctx context.Context, d *FakeAcpDriver, sid acp.SessionId, promptText string) (acp.PromptResponse, error) {
		promptCount.Add(1)
		return acp.PromptResponse{StopReason: acp.StopReasonEndTurn}, nil
	}

	rDataDir, err := os.MkdirTemp("", "h8opre*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(rDataDir) })

	rn, err := runner.New(ctx, runner.Config{
		MachineID: "hub-node",
		DataDir:   rDataDir,
		Driver:    drv,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := rn.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rn.Close(context.Background()) })

	// Create task in Store while Runner WS is offline (undispatched leased attempt).
	code1, raw1 := env.doAPI(http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title: "Pre-Start Expired Task",
		Goal:  "Should never execute ACP prompt",
	})
	if code1 != http.StatusCreated {
		t.Fatalf("create pre-start task = %d: %s", code1, string(raw1))
	}
	var crPre protocol.CreateTaskResponse
	_ = json.Unmarshal(raw1, &crPre)

	nowMs := time.Now().UnixMilli()
	rn.HandleDispatch(protocol.AttemptDispatchFrame{
		Type:           protocol.RunnerMsgAttemptDispatch,
		AttemptID:      crPre.Attempt.AttemptID,
		TaskID:         crPre.Task.TaskID,
		ProjectID:      crPre.Task.ProjectID,
		LeaseToken:     "prestart_expired_tok",
		Adapter:        protocol.AdapterAgy,
		Prompt:         "MUST_NOT_RUN",
		ServerTime:     nowMs,
		DispatchedAt:   nowMs - 50000,
		LeaseExpiresAt: nowMs - 5000, // already expired before Runner pre-start gate!
	})
	if err := rn.WaitAttemptDone(ctx, crPre.Attempt.AttemptID); err != nil {
		t.Fatal(err)
	}
	if promptCount.Load() != 0 {
		t.Fatalf("expected 0 ACP Prompt invocations on expired dispatch, got %d", promptCount.Load())
	}
	_, unstarted, err := rn.Outbox().ReadUnacked(ctx, crPre.Attempt.AttemptID, 0, 10)
	if err != nil || len(unstarted) == 0 {
		t.Fatalf("missing unstarted settlement: %v", err)
	}
	terminal := unstarted[len(unstarted)-1].Payload
	if terminal["state"] != "expired" || terminal["errorCode"] != "LEASE_EXPIRED_UNSTARTED" ||
		terminal["executionDisposition"] != string(protocol.ExecutionConfirmedUnstarted) {
		t.Fatalf("expired dispatch reported %+v", terminal)
	}

	// Verify undispatched leased attempt expired via scan is also confirmed_unstarted (not possibly_executed).
	_ = env.st.UpdateAttemptLeaseExpiry(ctx, crPre.Attempt.AttemptID, nowMs-1000)
	if _, _, err := env.st.ScanExpiredAttempts(ctx, nowMs); err != nil {
		t.Fatal(err)
	}
	recPre, err := env.st.GetAttemptRecord(ctx, crPre.Attempt.AttemptID)
	if err != nil {
		t.Fatal(err)
	}
	if recPre.State != protocol.AttemptExpired || recPre.ExecutionDisposition != protocol.ExecutionConfirmedUnstarted {
		t.Fatalf("expected undispatched scan expiry state=expired disposition=confirmed_unstarted, got state=%s disp=%q",
			recPre.State, recPre.ExecutionDisposition)
	}

	// 2. Connect raw WS Runner to exercise frame-ingest expiry (ExpiredDuringIngest) + late_completed isolation + hidden :seal one-shot downgrade.
	hdr := http.Header{"Authorization": []string{"Bearer " + env.hubTok}}
	wsConn, _, err := websocket.Dial(ctx, env.hubWSURL, &websocket.DialOptions{HTTPHeader: hdr})
	if err != nil {
		t.Fatal(err)
	}
	defer wsConn.CloseNow()

	writeWS := func(v any) {
		b, _ := json.Marshal(v)
		wctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		if err := wsConn.Write(wctx, websocket.MessageText, b); err != nil {
			t.Fatalf("ws write: %v", err)
		}
	}
	readWS := func() []byte {
		rctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		_, data, err := wsConn.Read(rctx)
		if err != nil {
			t.Fatalf("ws read: %v", err)
		}
		return data
	}

	writeWS(protocol.RunnerHelloFrame{
		Type:             protocol.RunnerMsgHello,
		ProtocolVersion:  1,
		MachineID:        "hub-node",
		RunnerInstanceID: "run_3c_raw_1",
		RunnerVersion:    "0.3.16",
		Capabilities:     []string{protocol.RunnerCapLeaseV2},
		Adapters:         []protocol.Adapter{protocol.AdapterAgy},
	})
	var welcome protocol.HubWelcomeFrame
	if err := json.Unmarshal(readWS(), &welcome); err != nil || welcome.ServerTime <= 0 {
		t.Fatalf("expected hub.welcome with serverTime > 0, got %+v err=%v", welcome, err)
	}

	// Create parent + child task so we can also prove late_completed NEVER re-triggers child->parent notifications!
	codeP, rawP := env.doAPI(http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title: "Late Result Parent",
		Goal:  "Parent watching child",
	})
	if codeP != http.StatusCreated {
		t.Fatalf("create parent = %d: %s", codeP, string(rawP))
	}
	var crParent protocol.CreateTaskResponse
	_ = json.Unmarshal(rawP, &crParent)
	var dispParent protocol.AttemptDispatchFrame
	_ = json.Unmarshal(readWS(), &dispParent)

	// Finish parent turn 1 (recording ACP providerSessionId so manual warm rollover :seal triggers later) so parent is idle.
	writeWS(protocol.AttemptOutboxBatchFrame{
		Type:       protocol.RunnerMsgOutboxBatch,
		AttemptID:  dispParent.AttemptID,
		LeaseToken: dispParent.LeaseToken,
		Items: []protocol.OutboxItem{
			{
				OutboxSeq: 1,
				EventID:   "ep_run",
				FrameType: protocol.OutboxFrameState,
				Payload: map[string]any{
					"state":             string(protocol.AttemptRunning),
					"providerSessionId": "acp_sess_parent_1",
					"worktreePath":      env.repoDir,
				},
			},
			{OutboxSeq: 2, EventID: "ep_fin", FrameType: protocol.OutboxFrameState, Payload: map[string]any{"state": string(protocol.AttemptSucceeded)}},
		},
	})
	_ = readWS() // outbox ack

	codeC, rawC := env.doAPI(http.MethodPost, "/api/tasks/"+crParent.Task.TaskID+"/children", protocol.CreateChildTaskRequest{
		Title:        "Frame-Ingest Expiry Child",
		Goal:         "Test ExpiredDuringIngest & late_completed",
		SettlePolicy: "immediate",
	})
	if codeC != http.StatusCreated {
		t.Fatalf("create child = %d: %s", codeC, string(rawC))
	}
	var crChild protocol.CreateTaskResponse
	_ = json.Unmarshal(rawC, &crChild)
	var dispChild1 protocol.AttemptDispatchFrame
	_ = json.Unmarshal(readWS(), &dispChild1)

	eventually(t, 3*time.Second, func() bool {
		return env.mailboxPresence(crChild.Task.TaskID) == "running"
	}, "child mailbox presence is running")

	// First bind warm ACP providerSessionId + worktreePath while child attempt #1's lease is valid.
	writeWS(protocol.AttemptOutboxBatchFrame{
		Type:       protocol.RunnerMsgOutboxBatch,
		AttemptID:  dispChild1.AttemptID,
		LeaseToken: dispChild1.LeaseToken,
		Items: []protocol.OutboxItem{
			{
				OutboxSeq: 1,
				EventID:   "ec1_run",
				FrameType: protocol.OutboxFrameState,
				Payload: map[string]any{
					"state":             string(protocol.AttemptRunning),
					"providerSessionId": "acp_sess_child_stale_1",
					"worktreePath":      env.repoDir,
				},
			},
		},
	})
	_ = readWS() // outbox ack

	// Now force child attempt #1's lease_expires_at into the past BEFORE maintenance scan runs, then send a non-terminal outbox batch!
	// Hub MUST expire it during ingest (ExpiredDuringIngest), quarantine the warm providerSessionId, and sync task + busd mailbox presence to idle!
	pastMs := time.Now().UnixMilli() - 10_000
	if err := env.st.UpdateAttemptLeaseExpiry(ctx, dispChild1.AttemptID, pastMs); err != nil {
		t.Fatal(err)
	}
	writeWS(protocol.AttemptOutboxBatchFrame{
		Type:                  protocol.RunnerMsgOutboxBatch,
		AttemptID:             dispChild1.AttemptID,
		LeaseToken:            dispChild1.LeaseToken,
		RunnerReceivedAt:      pastMs - 20_000,
		OldestPendingOutboxAt: pastMs - 5_000,
		Items: []protocol.OutboxItem{
			{
				OutboxSeq: 2,
				EventID:   "ec1_post_expiry_chunk",
				FrameType: protocol.OutboxFrameEvents,
				Payload: map[string]any{
					"events": []map[string]any{
						{
							"eventId":    "evt_late_chunk_1",
							"kind":       string(protocol.EventACPMessageBatch),
							"visibility": string(protocol.VisibilityRawACP),
							"actorKind":  string(protocol.ActorAgent),
							"actorId":    "agy",
							"payload":    map[string]any{"text": "LATE_CHUNK_SHOULD_NOT_REUSE_WARM_SESSION"},
							"createdAt":  time.Now().UnixMilli(),
						},
					},
				},
			},
		},
	})
	_ = readWS() // outbox ack

	eventually(t, 3*time.Second, func() bool {
		rec, err := env.st.GetAttemptRecord(ctx, dispChild1.AttemptID)
		if err != nil || rec.State != protocol.AttemptExpired || rec.ExecutionDisposition != protocol.ExecutionPossiblyExecuted {
			return false
		}
		ct, err := env.st.GetTask(ctx, crChild.Task.TaskID)
		if err != nil || ct.ActiveAttemptID != "" {
			return false
		}
		return env.mailboxPresence(crChild.Task.TaskID) == "idle"
	}, "frame-ingest expiry settled child attempt to expired/possibly_executed and synced busd presence to idle")

	// Wait for parent's single child-expired receipt wakeup and finish it so parent is back to idle.
	var dispParentExpiredWake protocol.AttemptDispatchFrame
	_ = json.Unmarshal(readWS(), &dispParentExpiredWake)
	writeWS(protocol.AttemptOutboxBatchFrame{
		Type:       protocol.RunnerMsgOutboxBatch,
		AttemptID:  dispParentExpiredWake.AttemptID,
		LeaseToken: dispParentExpiredWake.LeaseToken,
		Items: []protocol.OutboxItem{
			{OutboxSeq: 1, EventID: "ep_wake_ack", FrameType: protocol.OutboxFrameState, Payload: map[string]any{"state": string(protocol.AttemptSucceeded)}},
		},
	})
	_ = readWS()

	// Start successor turn (Attempt #2) on child: warm providerSessionId MUST be cleared (quarantined) while worktreePath is preserved!
	codeF, rawF := env.doAPI(http.MethodPost, "/api/tasks/"+crChild.Task.TaskID+"/followup", protocol.FollowupTaskRequest{
		Message: "Successor turn #2",
		Mode:    protocol.FollowupModeQueue,
	})
	if codeF != http.StatusOK && codeF != http.StatusCreated {
		t.Fatalf("followup child = %d: %s", codeF, string(rawF))
	}
	var dispChild2 protocol.AttemptDispatchFrame
	_ = json.Unmarshal(readWS(), &dispChild2)
	if dispChild2.ProviderSessionID != "" {
		t.Fatalf("expected successor turn after possibly_executed expiry to quarantine stale providerSessionId, got %q", dispChild2.ProviderSessionID)
	}
	if dispChild2.WorktreePath != env.repoDir {
		t.Fatalf("expected successor turn after possibly_executed expiry to preserve worktreePath=%q, got %q", env.repoDir, dispChild2.WorktreePath)
	}
	if strings.Contains(dispChild2.Prompt, "LATE_CHUNK_SHOULD_NOT_REUSE_WARM_SESSION") {
		t.Fatalf("expected cold-rebuild prompt on successor turn to exclude late_arrival transcript text, got:\n%s", dispChild2.Prompt)
	}
	writeWS(protocol.AttemptOutboxBatchFrame{
		Type:       protocol.RunnerMsgOutboxBatch,
		AttemptID:  dispChild2.AttemptID,
		LeaseToken: dispChild2.LeaseToken,
		Items: []protocol.OutboxItem{
			{OutboxSeq: 1, EventID: "ec2_ok", FrameType: protocol.OutboxFrameState, Payload: map[string]any{"state": string(protocol.AttemptSucceeded)}},
		},
	})
	_ = readWS()
	var dispParentSuccWake protocol.AttemptDispatchFrame
	_ = json.Unmarshal(readWS(), &dispParentSuccWake)
	writeWS(protocol.AttemptOutboxBatchFrame{
		Type:       protocol.RunnerMsgOutboxBatch,
		AttemptID:  dispParentSuccWake.AttemptID,
		LeaseToken: dispParentSuccWake.LeaseToken,
		Items: []protocol.OutboxItem{
			{OutboxSeq: 1, EventID: "ep_wake2_run", FrameType: protocol.OutboxFrameState, Payload: map[string]any{"state": string(protocol.AttemptRunning), "providerSessionId": "acp_sess_parent_1", "worktreePath": env.repoDir}}, {OutboxSeq: 2, EventID: "ep_wake2_ack", FrameType: protocol.OutboxFrameState, Payload: map[string]any{"state": string(protocol.AttemptSucceeded)}},
		},
	})
	_ = readWS()

	childBeforeLate, err := env.st.GetTask(ctx, crChild.Task.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	parentTLBeforeLate, err := env.st.GetTaskTimeline(ctx, crParent.Task.TaskID, 0, false)
	if err != nil {
		t.Fatal(err)
	}

	// Now send LATE succeeded terminal state for already-expired Attempt #1!
	writeWS(protocol.AttemptOutboxBatchFrame{
		Type:       protocol.RunnerMsgOutboxBatch,
		AttemptID:  dispChild1.AttemptID,
		LeaseToken: dispChild1.LeaseToken,
		Items: []protocol.OutboxItem{
			{OutboxSeq: 3, EventID: "ec1_late_ok", FrameType: protocol.OutboxFrameState, Payload: map[string]any{"state": string(protocol.AttemptSucceeded)}},
		},
	})
	_ = readWS()
	env.srv.ProcessPendingChildNotifications(ctx)

	recChild1AfterLate, err := env.st.GetAttemptRecord(ctx, dispChild1.AttemptID)
	if err != nil {
		t.Fatal(err)
	}
	if recChild1AfterLate.State != protocol.AttemptExpired ||
		recChild1AfterLate.ExecutionDisposition != protocol.ExecutionLateCompleted ||
		recChild1AfterLate.LateTerminalState != protocol.AttemptSucceeded ||
		recChild1AfterLate.LateCompletedAt <= 0 {
		t.Fatalf("expected expired attempt #1 to record late_completed + late_completed_at>0 without changing state, got %+v", recChild1AfterLate)
	}
	childAfterLate, _ := env.st.GetTask(ctx, crChild.Task.TaskID)
	if childAfterLate.ReadyVersion != childBeforeLate.ReadyVersion || childAfterLate.Version != childBeforeLate.Version {
		t.Fatalf("late_completed MUST NOT mutate task version/readyVersion: before=%+v after=%+v", childBeforeLate, childAfterLate)
	}
	parentTLAfterLate, _ := env.st.GetTaskTimeline(ctx, crParent.Task.TaskID, 0, false)
	if len(parentTLAfterLate.Attempts) != len(parentTLBeforeLate.Attempts) {
		t.Fatalf("late_completed MUST NOT trigger duplicate parent wakeup: before=%d after=%d",
			len(parentTLBeforeLate.Attempts), len(parentTLAfterLate.Attempts))
	}

	// 3. One-shot hidden rollover :seal cold downgrade across repeated Runner restarts!
	codeR, rawR := env.doAPI(http.MethodPost, "/api/tasks/"+crParent.Task.TaskID+"/followup", protocol.FollowupTaskRequest{Message: "/rollover", Mode: protocol.FollowupModeQueue})
	if codeR != http.StatusOK && codeR != http.StatusAccepted && codeR != http.StatusCreated {
		t.Fatalf("trigger manual rollover = %d: %s", codeR, string(rawR))
	}
	var dispSeal protocol.AttemptDispatchFrame
	_ = json.Unmarshal(readWS(), &dispSeal)
	if dispSeal.TriggerKind != protocol.TriggerRolloverSeal {
		t.Fatalf("expected rollover_seal dispatch, got %+v", dispSeal)
	}

	// Close raw WS #1 and reconnect as a NEW runnerInstanceId ("run_3c_raw_2") with 0 liveAttempts (Runner restarted mid-seal!).
	wsConn.CloseNow()
	wsConn2, _, err := websocket.Dial(ctx, env.hubWSURL, &websocket.DialOptions{HTTPHeader: hdr})
	if err != nil {
		t.Fatal(err)
	}
	defer wsConn2.CloseNow()
	bHello2, _ := json.Marshal(protocol.RunnerHelloFrame{
		Type:             protocol.RunnerMsgHello,
		ProtocolVersion:  1,
		MachineID:        "hub-node",
		RunnerInstanceID: "run_3c_raw_2",
		RunnerVersion:    "0.3.16",
		Capabilities:     []string{protocol.RunnerCapLeaseV2},
		Adapters:         []protocol.Adapter{protocol.AdapterAgy},
	})
	_ = wsConn2.Write(ctx, websocket.MessageText, bHello2)
	_, _, _ = wsConn2.Read(ctx) // hub.welcome

	eventually(t, 4*time.Second, func() bool {
		tl, err := env.st.GetTaskTimeline(ctx, crParent.Task.TaskID, 0, false)
		if err != nil || len(tl.RolloverRuns) == 0 {
			return false
		}
		run := tl.RolloverRuns[len(tl.RolloverRuns)-1]
		return strings.HasPrefix(run.Reason, "cold_fallback_") &&
			(run.Status == protocol.RolloverStatusSealed || run.Status == protocol.RolloverStatusSwitching || run.Status == protocol.RolloverStatusDone)
	}, "hidden :seal downgraded to cold_fallback_* on Runner restart")

	tlAfterFirstRestart, _ := env.st.GetTaskTimeline(ctx, crParent.Task.TaskID, 0, false)
	coldEventCount := 0
	for _, ev := range tlAfterFirstRestart.Events {
		if ev.Kind == protocol.EventSessionRollover {
			if rsn, _ := ev.Payload["reason"].(string); strings.HasPrefix(rsn, "cold_fallback_") {
				coldEventCount++
			}
		}
	}
	if coldEventCount == 0 {
		t.Fatalf("expected cold_fallback_* session.rollover event after first restart")
	}

	// Reconnect a THIRD time ("run_3c_raw_3") -> hidden :seal MUST NOT downgrade a second time!
	wsConn2.CloseNow()
	wsConn3, _, err := websocket.Dial(ctx, env.hubWSURL, &websocket.DialOptions{HTTPHeader: hdr})
	if err != nil {
		t.Fatal(err)
	}
	defer wsConn3.CloseNow()
	bHello3, _ := json.Marshal(protocol.RunnerHelloFrame{
		Type:             protocol.RunnerMsgHello,
		ProtocolVersion:  1,
		MachineID:        "hub-node",
		RunnerInstanceID: "run_3c_raw_3",
		RunnerVersion:    "0.3.16",
		Capabilities:     []string{protocol.RunnerCapLeaseV2},
		Adapters:         []protocol.Adapter{protocol.AdapterAgy},
	})
	_ = wsConn3.Write(ctx, websocket.MessageText, bHello3)
	_, _, _ = wsConn3.Read(ctx)
	time.Sleep(250 * time.Millisecond)

	tlAfterSecondRestart, _ := env.st.GetTaskTimeline(ctx, crParent.Task.TaskID, 0, false)
	coldEventCountAfterSecond := 0
	for _, ev := range tlAfterSecondRestart.Events {
		if ev.Kind == protocol.EventSessionRollover {
			if rsn, _ := ev.Payload["reason"].(string); strings.HasPrefix(rsn, "cold_fallback_") {
				coldEventCountAfterSecond++
			}
		}
	}
	if coldEventCountAfterSecond != coldEventCount || len(tlAfterSecondRestart.RolloverRuns) != len(tlAfterFirstRestart.RolloverRuns) {
		t.Fatalf("expected strictly one-shot cold downgrade across repeated Runner restarts, coldEvents %d->%d runs %d->%d",
			coldEventCount, coldEventCountAfterSecond, len(tlAfterFirstRestart.RolloverRuns), len(tlAfterSecondRestart.RolloverRuns))
	}
	eventually(t, 3*time.Second, func() bool {
		pt, err := env.st.GetTask(ctx, crParent.Task.TaskID)
		return err == nil && pt.ActiveAttemptID == "" && env.mailboxPresence(crParent.Task.TaskID) == "idle"
	}, "parent task & busd mailbox settled to idle after cold rollover recovery")
}

func startLeaseRunner(t *testing.T, wsURL, token string, drv *FakeAcpDriver) *runner.Runner {
	t.Helper()
	// Keep the socket path short even with long subtest names.
	dir, err := os.MkdirTemp("", "orbit-lease-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	r, err := runner.New(t.Context(), runner.Config{
		MachineID: "hub-node", HubWSURL: wsURL, BearerToken: token, Driver: drv, DataDir: dir,
		ReconnectInitialDelay: 20 * time.Millisecond, ReconnectMaxDelay: 80 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close(context.Background()) })
	return r
}

func TestSameRunnerRecoversAfterLeaseScan(t *testing.T) {
	for _, tc := range []struct {
		name          string
		transport     protocol.TransportMode
		finishOffline bool
	}{
		{"PromptStillRunning", protocol.TransportLocalWS, false},
		{"FinishedWhileOffline", protocol.TransportLocalWS, true},
		{"RemoteDeliveryPending", protocol.TransportRemoteWS, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			const ttl = 900 * time.Millisecond
			env := setupLeaseEnv(t, tc.transport, 120*time.Millisecond, ttl, 50*time.Millisecond)
			var offline, blockedUpload atomic.Bool
			var uploads atomic.Int32
			hubHandler := env.srv.Handler()
			link := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				disconnected := offline.Load()
				if req.Method == http.MethodPut && strings.HasSuffix(req.URL.Path, "/bundle") {
					if disconnected {
						blockedUpload.Store(true)
					} else {
						uploads.Add(1)
					}
				}
				if disconnected {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				hubHandler.ServeHTTP(w, req)
			}))
			t.Cleanup(link.Close)

			drv := NewFakeAcpDriver()
			release := make(chan struct{})
			prompts := make(chan acp.SessionId, 2)
			drv.OnPrompt = func(ctx context.Context, d *FakeAcpDriver, sid acp.SessionId, prompt string) (acp.PromptResponse, error) {
				prompts <- sid
				select {
				case <-ctx.Done():
					return acp.PromptResponse{StopReason: acp.StopReasonCancelled}, ctx.Err()
				case <-release:
					err := d.EmitUpdate(ctx, sid, acp.UpdateAgentMessageText("Turn complete"))
					return acp.PromptResponse{StopReason: acp.StopReasonEndTurn}, err
				}
			}
			r := startLeaseRunner(t, "ws"+strings.TrimPrefix(link.URL, "http")+"/ws/runner", env.hubTok, drv)
			eventually(t, 3*time.Second, func() bool {
				return env.srv.RunnerGateway().ActiveRunnerInstanceID("hub-node") == r.InstanceID()
			}, "Runner connected")
			code, body := env.doAPI(http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{Goal: "Keep the warm session"})
			var created protocol.CreateTaskResponse
			if code != http.StatusCreated || json.Unmarshal(body, &created) != nil || created.Attempt == nil {
				t.Fatalf("create task = %d: %s", code, body)
			}
			aid, tid := created.Attempt.AttemptID, created.Task.TaskID
			var sid acp.SessionId
			select {
			case sid = <-prompts:
			case <-time.After(4 * time.Second):
				t.Fatal("first prompt did not start")
			}
			eventually(t, 3*time.Second, func() bool {
				a, err := env.st.GetAttemptRecord(ctx, aid)
				return err == nil && a.State == protocol.AttemptRunning && a.ProviderSessionID == string(sid) && a.LastRenewedAt > 0
			}, "Hub bound the warm provider session")

			offline.Store(true)
			r.SimulateAbruptDisconnect()
			disconnectedAt := time.Now()
			eventually(t, 4*time.Second, func() bool {
				a, err := env.st.GetAttemptRecord(ctx, aid)
				return err == nil && a.State == protocol.AttemptExpired && time.Since(disconnectedAt) > ttl
			}, "Hub scanned the expired attempt while Runner remained offline")
			expired, err := env.st.GetAttemptRecord(ctx, aid)
			if err != nil || !expired.SessionLocked || expired.ProviderSessionID != string(sid) || !drv.IsSessionLiveInMemory(sid) {
				t.Fatalf("expected the warm session to be locked on Hub and alive locally: %+v, %v", expired, err)
			}
			checkAlert := func(want string) {
				t.Helper()
				var state string
				err := env.st.ReadDB().QueryRowContext(ctx, "SELECT state FROM inbox_items WHERE inbox_id = ?", "inb:blk:"+aid).Scan(&state)
				if err != nil || state != want {
					t.Fatalf("expiry alert state = %q, want %q, err=%v", state, want, err)
				}
			}
			checkAlert("open")
			var pendingDeliveryID string
			if tc.finishOffline {
				if err := os.WriteFile(filepath.Join(expired.WorktreePath, "app.go"), []byte("package main\n// offline change\nfunc main() {}\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				close(release)
				if tc.transport == protocol.TransportRemoteWS {
					eventually(t, 4*time.Second, blockedUpload.Load, "bundle upload blocked by the outage")
					pending, err := r.Outbox().ListUnemittedDeliveries(ctx)
					if err != nil || len(pending) != 1 || pending[0].AttemptID != aid || !pending[0].IsFinal {
						t.Fatalf("missing durable final delivery: %+v, %v", pending, err)
					}
					pendingDeliveryID = pending[0].DeliveryID
				} else {
					wait, cancel := context.WithTimeout(ctx, 4*time.Second)
					defer cancel()
					if err := r.WaitAttemptDone(wait, aid); err != nil {
						t.Fatal(err)
					}
					_, pending, err := r.Outbox().ReadUnacked(ctx, aid, 0, 100)
					if err != nil || len(pending) == 0 || pending[len(pending)-1].Payload["state"] != string(protocol.AttemptSucceeded) {
						t.Fatalf("offline completion missing from Outbox: %+v, %v", pending, err)
					}
				}
			}

			offline.Store(false)
			if !tc.finishOffline {
				eventually(t, 4*time.Second, func() bool {
					a, err := env.st.GetAttemptRecord(ctx, aid)
					return err == nil && a.State == protocol.AttemptRunning && !a.SessionLocked &&
						a.ReconciledAt > 0 && a.FinishedAt == nil && env.mailboxPresence(tid) == "running"
				}, "running attempt and bus presence restored")
				checkAlert("resolved")
				close(release)
			}
			eventually(t, 5*time.Second, func() bool {
				a, err := env.st.GetAttemptRecord(ctx, aid)
				return err == nil && a.State == protocol.AttemptSucceeded && a.RunnerInstanceID == r.InstanceID() &&
					a.ReconciledAt > 0 && a.ErrorCode == "" && a.ExecutionDisposition == "" && a.LateTerminalState == "" &&
					a.ProviderSessionID == string(sid) && !a.SessionLocked && a.LastAckedOutbox > expired.LastAckedOutbox
			}, "same-instance completion accepted as active")
			checkAlert("resolved")
			task, err := env.st.GetTask(ctx, tid)
			wantReady := created.Task.ReadyVersion + 1 // Successful terminal state.
			if tc.finishOffline {
				wantReady++ // Formal delivery published.
			}
			if err != nil || task.State != protocol.TaskStateInReview || task.ActiveAttemptID != "" || task.ReadyVersion != wantReady {
				t.Fatalf("expected one successful review on the task: %+v, %v", task, err)
			}
			if tc.finishOffline {
				dlv, _, _, _, err := env.st.GetDeliveryDetail(ctx, task.LatestDeliveryID)
				if err != nil || dlv.LateArrival || dlv.AttemptID != aid {
					t.Fatalf("offline delivery did not become the formal checkpoint: %+v, %v", dlv, err)
				}
				if tc.transport == protocol.TransportRemoteWS && (dlv.DeliveryID != pendingDeliveryID || uploads.Load() != 1) {
					t.Fatalf("expected one upload of %s, got %d uploads and delivery %s", pendingDeliveryID, uploads.Load(), dlv.DeliveryID)
				}
			}

			code, body = env.doAPI(http.MethodPost, "/api/tasks/"+tid+"/followup", protocol.FollowupTaskRequest{Message: "Continue", Mode: protocol.FollowupModeQueue})
			var followup protocol.FollowupTaskResponse
			if code/100 != 2 || json.Unmarshal(body, &followup) != nil || followup.Attempt == nil {
				t.Fatalf("followup = %d: %s", code, body)
			}
			select {
			case next := <-prompts:
				if next != sid {
					t.Fatalf("followup used %q, want warm session %q", next, sid)
				}
			case <-time.After(4 * time.Second):
				t.Fatal("followup did not start")
			}
			eventually(t, 4*time.Second, func() bool {
				a, err := env.st.GetAttemptRecord(ctx, followup.Attempt.AttemptID)
				return err == nil && a.State == protocol.AttemptSucceeded
			}, "warm followup finished")
			drv.mu.Lock()
			defer drv.mu.Unlock()
			if len(drv.cancelCalls) != 0 || len(drv.closeCalls) != 0 || len(drv.newCalls) != 1 {
				t.Fatalf("unexpected ACP teardown: cancelled %v, closed %v, new %v", drv.cancelCalls, drv.closeCalls, drv.newCalls)
			}
		})
	}
}

func TestRunnerReconnectsWhenHubStopsAcknowledgingHeartbeats(t *testing.T) {
	const period = 120 * time.Millisecond
	const ttl = 900 * time.Millisecond
	var connections atomic.Int32
	lastAck := make(chan time.Time, 1)
	redial := make(chan time.Time, 1)
	closed := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		conn, err := websocket.Accept(w, req, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.CloseNow()
		ctx := req.Context()
		var hello protocol.RunnerHelloFrame
		if err := wsjson.Read(ctx, conn, &hello); err != nil {
			t.Error(err)
			return
		}
		n := connections.Add(1)
		if n == 2 {
			redial <- time.Now()
		}
		if err := wsjson.Write(ctx, conn, protocol.HubWelcomeFrame{
			Type: protocol.RunnerMsgHubWelcome, ServerTime: time.Now().UnixMilli(),
			HeartbeatIntervalMs: period.Milliseconds(), LeaseTtlMs: ttl.Milliseconds(),
			Capabilities: []string{protocol.RunnerCapLeaseV2},
		}); err != nil {
			return
		}
		if n == 1 {
			defer close(closed)
		}
		for i := 0; ; i++ {
			var hb protocol.RunnerHeartbeatFrame
			if wsjson.Read(ctx, conn, &hb) != nil {
				return
			}
			// Leave TCP open and keep draining writes as the return path goes silent.
			if n == 1 && i > 0 {
				continue
			}
			if n == 1 {
				lastAck <- time.Now()
			}
			if wsjson.Write(ctx, conn, protocol.HubHeartbeatAckFrame{
				Type: protocol.RunnerMsgHeartbeatAck, HeartbeatSeq: hb.HeartbeatSeq,
				ServerTime: time.Now().UnixMilli(), LeaseTtlMs: ttl.Milliseconds(),
			}) != nil {
				return
			}
		}
	}))
	t.Cleanup(server.Close)
	startLeaseRunner(t, "ws"+strings.TrimPrefix(server.URL, "http")+"/ws/runner", "", NewFakeAcpDriver())
	var sent time.Time
	select {
	case sent = <-lastAck:
	case <-time.After(3 * time.Second):
		t.Fatal("no initial heartbeat")
	}
	select {
	case reconnected := <-redial:
		if delay := reconnected.Sub(sent); delay < 2*period+period/2 || delay > 4*period {
			t.Fatalf("reconnected after %v of Hub silence, want 2.5–4 heartbeat periods", delay)
		}
	case <-time.After(ttl):
		t.Fatal("Runner waited for lease expiry on a silent connection")
	}
	select {
	case <-closed:
	case <-time.After(time.Second):
		t.Fatal("Runner left the silent socket open")
	}
}

func TestHeartbeatReleasesExpiredPermissionWithoutStoppingPrompt(t *testing.T) {
	ctx := t.Context()
	env := setupLeaseEnv(t, protocol.TransportLocalWS, 150*time.Millisecond, 3*time.Second, 30*time.Second)
	drv := NewFakeAcpDriver()
	released := make(chan bool, 1)
	drv.OnPrompt = func(ctx context.Context, d *FakeAcpDriver, sid acp.SessionId, prompt string) (acp.PromptResponse, error) {
		response, err := d.AskPermission(ctx, acp.RequestPermissionRequest{
			SessionId: sid,
			ToolCall: acp.ToolCallUpdate{
				ToolCallId: "test-command", Name: acp.PatchSet("run_command"),
				RawInput: acp.PatchSet(json.RawMessage(`{"cmd":"go test ./..."}`)),
			},
			Options: []acp.PermissionOption{{OptionId: "allow_once", Name: "Allow", Kind: acp.PermissionOptionKindAllowOnce}},
		})
		released <- err == nil && ctx.Err() == nil && response.Outcome.Selected == nil
		return acp.PromptResponse{StopReason: acp.StopReasonEndTurn}, err
	}
	r := startLeaseRunner(t, env.hubWSURL, env.hubTok, drv)
	eventually(t, 3*time.Second, func() bool {
		return env.srv.RunnerGateway().ActiveRunnerInstanceID("hub-node") == r.InstanceID()
	}, "Runner connected")
	code, body := env.doAPI(http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Goal: "Request permission", Config: map[string]string{"mode": "default"},
	})
	var created protocol.CreateTaskResponse
	if code != http.StatusCreated || json.Unmarshal(body, &created) != nil || created.Attempt == nil {
		t.Fatalf("create task = %d: %s", code, body)
	}
	aid := created.Attempt.AttemptID
	eventually(t, 3*time.Second, func() bool {
		a, err := env.st.GetAttemptRecord(ctx, aid)
		return err == nil && a.State == protocol.AttemptWaitingApproval
	}, "pending approval received")
	// Advance just the scanner's clock so the next heartbeat must recover on the same socket.
	if ids, _, err := env.st.ScanExpiredAttempts(ctx, time.Now().Add(time.Minute).UnixMilli()); err != nil || len(ids) != 1 || ids[0] != aid {
		t.Fatalf("expired attempts = %v, err=%v", ids, err)
	}
	select {
	case ok := <-released:
		if !ok {
			t.Fatal("an expired approval must neither grant permission nor cancel the prompt")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("permission handle still waiting after lease recovery")
	}
	eventually(t, 3*time.Second, func() bool {
		a, err := env.st.GetAttemptRecord(ctx, aid)
		return err == nil && a.State == protocol.AttemptSucceeded && !a.SessionLocked && a.LateTerminalState == ""
	}, "prompt continued after the permission expired")
}

func TestOutboxPumpHoldsPastLocalDeadlineUntilHeartbeatRenews(t *testing.T) {
	ctx := t.Context()
	// Use a short lease TTL (400ms) and a longer heartbeat interval (1200ms) so local leaseDeadline
	// expires while the WS socket stays open, forcing outboxPumpLoop to wake an immediate heartbeat first.
	env := setupLeaseEnv(t, protocol.TransportLocalWS, 1200*time.Millisecond, 400*time.Millisecond, 30*time.Second)
	drv := NewFakeAcpDriver()
	finishTurn := make(chan struct{})
	drv.OnPrompt = func(ctx context.Context, d *FakeAcpDriver, sid acp.SessionId, prompt string) (acp.PromptResponse, error) {
		_ = d.EmitUpdate(ctx, sid, acp.UpdateAgentMessageText("working across sleep window"))
		select {
		case <-finishTurn:
		case <-ctx.Done():
			return acp.PromptResponse{}, ctx.Err()
		}
		_ = d.EmitUpdate(ctx, sid, acp.UpdateAgentMessageText("finished after deadline"))
		return acp.PromptResponse{StopReason: acp.StopReasonEndTurn}, nil
	}
	r := startLeaseRunner(t, env.hubWSURL, env.hubTok, drv)
	eventually(t, 3*time.Second, func() bool {
		return env.srv.RunnerGateway().ActiveRunnerInstanceID("hub-node") == r.InstanceID()
	}, "Runner connected")

	code, body := env.doAPI(http.MethodPost, "/api/projects/_scratch/tasks", protocol.CreateTaskRequest{
		Goal: "Finish after local lease deadline before scheduled heartbeat tick",
	})
	var created protocol.CreateTaskResponse
	if code != http.StatusCreated || json.Unmarshal(body, &created) != nil || created.Attempt == nil {
		t.Fatalf("create task = %d: %s", code, body)
	}
	aid := created.Attempt.AttemptID
	eventually(t, 3*time.Second, func() bool {
		a, err := env.st.GetAttemptRecord(ctx, aid)
		return err == nil && a.State == protocol.AttemptRunning
	}, "attempt running")

	// Wait past the 400ms leaseTTL (and run ScanExpiredAttempts) BEFORE the 1200ms scheduled heartbeat fires!
	time.Sleep(550 * time.Millisecond)
	if ids, _, err := env.st.ScanExpiredAttempts(ctx, time.Now().UnixMilli()); err != nil || len(ids) != 1 || ids[0] != aid {
		t.Fatalf("expected attempt scanned expired at 550ms, got ids=%v err=%v", ids, err)
	}

	// Now complete the local ACP turn immediately: outboxPumpLoop MUST hold the Outbox batch, wake heartbeat
	// to re-adopt the lease first, and settle the attempt as AttemptSucceeded (NOT LateTerminalState!).
	close(finishTurn)

	eventually(t, 4*time.Second, func() bool {
		a, err := env.st.GetAttemptRecord(ctx, aid)
		return err == nil && a.State == protocol.AttemptSucceeded && a.LateTerminalState == ""
	}, "outbox held until immediate heartbeat renewed and ingested completion actively")
}
