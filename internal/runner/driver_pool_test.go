package runner

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

func TestRetireAdapterDriverIdleInFlightAndAgyYolo(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	drvIdle := &hookableStubDriver{stubAdapterDriver: &stubAdapterDriver{nextSeq: 0}}
	drvBusy := &hookableStubDriver{stubAdapterDriver: &stubAdapterDriver{nextSeq: 10}}
	drvAgy := &hookableStubDriver{stubAdapterDriver: &stubAdapterDriver{nextSeq: 20}}
	drvYolo := &hookableStubDriver{stubAdapterDriver: &stubAdapterDriver{nextSeq: 30}}

	r, err := New(ctx, Config{
		MachineID:  "mac-node",
		DataDir:    t.TempDir(),
		SocketPath: "none",
		Drivers: map[protocol.Adapter]AcpAdapterDriver{
			protocol.AdapterPi:    drvIdle,
			protocol.AdapterCodex: drvBusy,
			protocol.AdapterAgy:   drvAgy,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close(context.Background()) }()

	_ = drvIdle.Start(ctx, r.handleSessionUpdate, r.handlePermissionRequest)
	_ = drvBusy.Start(ctx, r.handleSessionUpdate, r.handlePermissionRequest)
	_ = drvAgy.Start(ctx, r.handleSessionUpdate, r.handlePermissionRequest)
	_ = drvYolo.Start(ctx, r.handleSessionUpdate, r.handlePermissionRequest)

	r.driverMu.Lock()
	r.driverStarted[protocol.AdapterPi] = true
	r.driverBins[protocol.AdapterPi] = "pi-sig-1"
	r.driverStarted[protocol.AdapterCodex] = true
	r.driverBins[protocol.AdapterCodex] = "codex-sig-1"
	r.driverStarted[protocol.AdapterAgy] = true
	r.driverBins[protocol.AdapterAgy] = "agy-sig-1"
	r.agyYoloDriver = drvYolo
	r.agyYoloStarted = true
	r.driverMu.Unlock()

	// 1. Idle started driver is moved to retiredDrivers, cleared from active map, and closed immediately.
	r.retireAdapterDriver(protocol.AdapterPi)

	r.driverMu.Lock()
	_, hasPi := r.drivers[protocol.AdapterPi]
	_, hasPiBin := r.driverBins[protocol.AdapterPi]
	_, hasPiStarted := r.driverStarted[protocol.AdapterPi]
	r.driverMu.Unlock()
	if hasPi || hasPiBin || hasPiStarted {
		t.Fatalf("expected Pi driver slot cleared after retireAdapterDriver (drv=%v bin=%v started=%v)", hasPi, hasPiBin, hasPiStarted)
	}
	drvIdle.mu.Lock()
	closedIdle := drvIdle.closeCount
	drvIdle.mu.Unlock()
	if closedIdle != 1 {
		t.Fatalf("expected idle retired Pi driver closed once, got %d", closedIdle)
	}

	// 2. Active in-flight attempt keeps retired driver open until finalized, then sweep closes it.
	slot := r.getOrCreateSessionSlot("ses_retire_busy")
	slot.mu.Lock()
	slot.adapter = protocol.AdapterCodex
	slot.driver = drvBusy
	slot.providerSessionID = "sid_retire_busy"
	slot.runtimeState = protocol.SessionLive
	slot.inFlightPrompt = true
	slot.mu.Unlock()
	att := &attemptContext{
		dispatch: protocol.AttemptDispatchFrame{
			AttemptID:   "att_retire_busy",
			TaskID:      "tsk_retire_busy",
			WBSessionID: "ses_retire_busy",
			Adapter:     protocol.AdapterCodex,
		},
		slot:             slot,
		driver:           drvBusy,
		state:            protocol.AttemptRunning,
		finalized:        false,
		pendingApprovals: map[string]*pendingApprovalHandle{},
		doneCh:           make(chan struct{}),
	}
	r.mu.Lock()
	r.attempts[att.dispatch.AttemptID] = att
	r.mu.Unlock()

	r.retireAdapterDriver(protocol.AdapterCodex)

	drvBusy.mu.Lock()
	closedWhileBusy := drvBusy.closeCount
	drvBusy.mu.Unlock()
	if closedWhileBusy != 0 {
		t.Fatalf("in-flight retired Codex driver must stay open while active, got closeCount=%d", closedWhileBusy)
	}

	// Finish attempt + idle session, then sweep must close retired driver cleanly.
	att.mu.Lock()
	att.finalized = true
	att.mu.Unlock()
	slot.mu.Lock()
	slot.inFlightPrompt = false
	slot.runtimeState = protocol.SessionDead
	slot.mu.Unlock()
	r.sweepRetiredDrivers()

	drvBusy.mu.Lock()
	closedAfterDrain := drvBusy.closeCount
	drvBusy.mu.Unlock()
	if closedAfterDrain != 1 {
		t.Fatalf("expected drained Codex driver closed after sweep, got %d", closedAfterDrain)
	}

	// 3. AdapterAgy retirement must also retire and close agyYoloDriver.
	r.retireAdapterDriver(protocol.AdapterAgy)
	drvAgy.mu.Lock()
	closedAgy := drvAgy.closeCount
	drvAgy.mu.Unlock()
	drvYolo.mu.Lock()
	closedYolo := drvYolo.closeCount
	drvYolo.mu.Unlock()
	if closedAgy != 1 || closedYolo != 1 {
		t.Fatalf("expected AdapterAgy retirement to close both standard (%d) and YOLO (%d) drivers", closedAgy, closedYolo)
	}
}

func TestReprobeAdapterAfterAuthRotatesWarmDriver(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("shell script fixture requires Unix")
	}
	ctx := t.Context()
	tmpDir := t.TempDir()
	fakePiBin := filepath.Join(tmpDir, "pi-acp")
	if err := os.WriteFile(fakePiBin, []byte(buildFakeACPScript(t, fakeACPScriptOpts{Tag: "pi-v1", Version: "0.3.6"})), 0o755); err != nil {
		t.Fatal(err)
	}

	agentMgr := NewAgentManager(AgentManagerConfig{
		DataDir:       tmpDir,
		RunnerVersion: "0.3.22",
		FlagBins:      map[protocol.Adapter]string{protocol.AdapterPi: fakePiBin},
	})
	_ = agentMgr.ProbeAll(ctx)

	r, err := New(ctx, Config{
		MachineID:    "mac-node",
		DataDir:      tmpDir,
		SocketPath:   "none",
		AgentManager: agentMgr,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close(context.Background()) }()

	// Install a started warm Pi driver with matching signature so syncDriversFromAgentManager alone would have kept it!
	warmDrv := &hookableStubDriver{stubAdapterDriver: &stubAdapterDriver{nextSeq: 40}}
	_ = warmDrv.Start(ctx, r.handleSessionUpdate, r.handlePermissionRequest)
	sig, ok := agentMgr.DriverSignatureFor(protocol.AdapterPi)
	if !ok || sig == "" {
		t.Fatalf("expected non-empty DriverSignatureFor(pi)")
	}
	r.driverMu.Lock()
	r.drivers[protocol.AdapterPi] = warmDrv
	r.driverBins[protocol.AdapterPi] = sig
	r.driverStarted[protocol.AdapterPi] = true
	r.driverMu.Unlock()

	probe, checked := r.reprobeAdapterAfterAuth(ctx, protocol.AdapterPi)
	if !checked || probe.State != protocol.AgentStateReady {
		t.Fatalf("reprobeAdapterAfterAuth = (%+v, %v), want ready", probe, checked)
	}

	warmDrv.mu.Lock()
	warmClosed := warmDrv.closeCount
	warmDrv.mu.Unlock()
	if warmClosed != 1 {
		t.Fatalf("expected pre-auth warm Pi driver rotated and closed once, got closeCount=%d", warmClosed)
	}

	r.driverMu.Lock()
	newDrv := r.drivers[protocol.AdapterPi]
	started := r.driverStarted[protocol.AdapterPi]
	r.driverMu.Unlock()
	if newDrv == nil || newDrv == warmDrv || started {
		t.Fatalf("expected fresh unstarted Pi driver after auth reprobe (same=%v started=%v)", newDrv == warmDrv, started)
	}
}

func TestHelloAdvertisesAgentAuthV2AndHeartbeatAckOffloadsBgCancel(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	tmpDir := t.TempDir()

	// 1. Verify buildRunnerHello advertises both agent_auth.v1 and agent_auth.v2 when AgentAuthManager is present.
	agentMgr := NewAgentManager(AgentManagerConfig{DataDir: tmpDir, RunnerVersion: "0.3.22"})
	r, err := New(ctx, Config{
		MachineID:    "mac-node",
		DataDir:      tmpDir,
		SocketPath:   "none",
		AgentManager: agentMgr,
	})
	if err != nil {
		t.Fatal(err)
	}
	hello := r.buildRunnerHello(ctx)
	if !slices.Contains(hello.Capabilities, protocol.RunnerCapAgentAuthV1) || !slices.Contains(hello.Capabilities, protocol.RunnerCapAgentAuthV2) {
		t.Fatalf("expected RunnerHello capabilities to include agent_auth.v1 and agent_auth.v2, got %v", hello.Capabilities)
	}

	// 2. Verify WS RunnerMsgHeartbeatAck offloads AbortBgTaskIDs cancellation off the WS read loop:
	//    a subsequent RPC frame must still be processed while CancelTaskBgJobs waits on waitDone.
	killStarted := make(chan struct{})
	waitDone := make(chan struct{})
	rpcReplied := make(chan protocol.RunnerRPCResultFrame, 1)
	bgDone := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		conn, err := websocket.Accept(w, req, nil)
		if err != nil {
			return
		}
		defer conn.Close(websocket.StatusNormalClosure, "done")
		if _, _, err := conn.Read(req.Context()); err != nil {
			return
		}
		welcome, _ := json.Marshal(protocol.HubWelcomeFrame{
			Type:                protocol.RunnerMsgHubWelcome,
			ServerTime:          time.Now().UnixMilli(),
			HeartbeatIntervalMs: 30000,
			LeaseTtlMs:          60000,
		})
		_ = conn.Write(req.Context(), websocket.MessageText, welcome)

		ack, _ := json.Marshal(protocol.HubHeartbeatAckFrame{
			Type:           protocol.RunnerMsgHeartbeatAck,
			ServerTime:     time.Now().UnixMilli(),
			LeaseTtlMs:     60000,
			AbortBgTaskIDs: []string{"tsk_bg_abort_ws"},
		})
		_ = conn.Write(req.Context(), websocket.MessageText, ack)

		// Send an RPC immediately after heartbeat_ack; if CancelTaskBgJobs blocked the WS loop,
		// the runner would not read or reply to this RPC until waitDone unblocks (3s).
		rpcReq, _ := json.Marshal(protocol.RunnerRPCFrame{
			Type:      protocol.RunnerMsgRPC,
			RequestID: "rpc_nonblock_1",
			Op:        "unknown_ping_op",
		})
		_ = conn.Write(req.Context(), websocket.MessageText, rpcReq)

		for {
			_, raw, err := conn.Read(req.Context())
			if err != nil {
				return
			}
			var res protocol.RunnerRPCResultFrame
			if json.Unmarshal(raw, &res) == nil && res.Type == protocol.RunnerMsgRPCResult && res.RequestID == "rpc_nonblock_1" {
				rpcReplied <- res
				<-bgDone
				return
			}
		}
	}))
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	r2, err := New(ctx, Config{
		MachineID:  "mac-node",
		HubWSURL:   wsURL,
		DataDir:    t.TempDir(),
		SocketPath: "none",
		Drivers: map[protocol.Adapter]AcpAdapterDriver{
			protocol.AdapterAgy: &hookableStubDriver{stubAdapterDriver: &stubAdapterDriver{}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	job := &bgJob{
		jobID:    "bg_ws_nonblock_1",
		taskID:   "tsk_bg_abort_ws",
		state:    protocol.BgJobRunning,
		tree:     &managedProcessTree{killFn: func() { close(killStarted) }},
		waitDone: waitDone,
	}
	r2.bgMgr.mu.Lock()
	r2.bgMgr.jobs[job.jobID] = job
	r2.bgMgr.order = append(r2.bgMgr.order, job.jobID)
	r2.bgMgr.mu.Unlock()

	if err := r2.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() {
		close(bgDone)
		_ = r2.Close(context.Background())
	}()

	select {
	case <-killStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for off-loop bg cancel to start")
	}
	// While waitDone is STILL open (CancelTaskBgJobs still blocked off-loop), the subsequent RPC MUST reply promptly!
	select {
	case <-rpcReplied:
	case <-time.After(1 * time.Second):
		close(waitDone)
		t.Fatal("WS read loop stalled while AbortBgTaskIDs cancellation was waiting")
	}
	close(waitDone)
}
