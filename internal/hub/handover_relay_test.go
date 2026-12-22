package hub

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/oklog/ulid/v2"

	"github.com/Hebi8/hebi8-Orbit/internal/handover"
	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

func TestHandoverAcknowledgesHeartbeatWithoutRenewingLeases(t *testing.T) {
	t.Parallel()
	// The source cannot access the writer while transferring its snapshot.
	s := &Server{leaseTTL: 45 * time.Second}
	s.fenced.Store(true)
	rc := newRunnerConn("mac-node", "runner", nil, []string{protocol.RunnerCapLeaseV2}, nil)
	hb := protocol.RunnerHeartbeatFrame{
		Type: protocol.RunnerMsgHeartbeat, HeartbeatSeq: 7, MachineID: rc.machineID, RunnerInstanceID: rc.runnerInstanceID,
		LiveAttemptLeaseTokens: []protocol.LiveAttemptLease{{AttemptID: "att_live", LeaseToken: "lease"}},
	}
	data, err := json.Marshal(hb)
	if err != nil {
		t.Fatal(err)
	}
	s.handleRunnerFrame(t.Context(), rc, hb.Type, data)
	select {
	case frame := <-rc.sendCh:
		var ack protocol.HubHeartbeatAckFrame
		if err := json.Unmarshal(frame.data, &ack); err != nil {
			t.Fatal(err)
		}
		if ack.Type != protocol.RunnerMsgHeartbeatAck || ack.HeartbeatSeq != hb.HeartbeatSeq || ack.ServerTime == 0 ||
			len(ack.RenewedUntilByAttempt) != 0 || len(ack.ExpiredAttemptIDs) != 0 {
			t.Fatalf("unexpected handover heartbeat: %+v", ack)
		}
	default:
		t.Fatal("fenced source left the Runner without a heartbeat acknowledgement")
	}
}

func TestConfirmViaRunnersDoesNotWaitForStalledTarget(t *testing.T) {
	t.Parallel()
	s := newTransportHub(t)
	stalled := newRunnerConn("mac-node", "first", nil, nil, nil)
	healthy := newRunnerConn("aux-node", "second", nil, nil, nil)
	for _, rc := range []*runnerConn{stalled, healthy} {
		s.runners.register(rc)
		defer s.runners.unregister(rc)
	}
	d := handover.Decision{RunnerOnly: true, Migration: protocol.HubMigratedFrame{
		HandoverID: ulid.Make().String(), TargetMachineID: stalled.machineID,
	}}
	done := make(chan error, 1)
	go func() { done <- s.confirmViaRunners(d, []string{stalled.machineID, healthy.machineID}) }()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	for _, rc := range []*runnerConn{stalled, healthy} {
		select {
		case frame := <-rc.sendCh:
			var req protocol.RunnerRPCFrame
			if json.Unmarshal(frame.data, &req) != nil || req.Op != protocol.RPCHandoverActivate || req.Args["phase"] != "confirm" {
				t.Fatal("expected a confirmation RPC")
			}
			if rc == healthy {
				rc.resolveRPC(protocol.RunnerRPCResultFrame{RequestID: req.RequestID, OK: true})
			}
		case <-ctx.Done():
			t.Fatalf("confirmation not dispatched to %s", rc.machineID)
		}
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("the stalled target blocked sibling confirmation")
	}
	for {
		stalled.rpcMu.Lock()
		pending := len(stalled.pendingRPC)
		stalled.rpcMu.Unlock()
		if pending == 0 {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("stalled call was not cancelled")
		case <-time.After(time.Millisecond):
		}
	}
}

func TestRetiredRelayResumesWithReadOnlyRunnerAuth(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cfg := protocol.DefaultHubConfig()
	cfg.ConfigDir, cfg.DataDir = t.TempDir(), t.TempDir()
	path := filepath.Join(cfg.DataDir, "orbit.sqlite")
	st, err := store.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	_, err = st.WriteDB().ExecContext(ctx, `
		INSERT INTO machines(machine_id, transport_mode, status, capabilities_json, updated_at)
		VALUES ('aux-node', 'remote_ws', 'offline', '[]', 1);
		INSERT INTO registry_machines(machine_id, display_name, transport_mode, created_at)
		VALUES ('aux-node', 'Aux', 'remote_ws', 1);`)
	if err != nil {
		t.Fatal(err)
	}
	_, err = st.WriteDB().ExecContext(ctx, `
		INSERT INTO machine_credentials(id, machine_id, token_hash, created_at, revoked_at)
		VALUES ('active', 'aux-node', ?, 1, NULL), ('revoked', 'aux-node', ?, 1, 2)`,
		store.HashSecret("test-active"), store.HashSecret("test-revoked"))
	if err != nil {
		t.Fatal(err)
	}
	if err = st.Close(); err != nil {
		t.Fatal(err)
	}
	yaml := fmt.Sprintf("schemaVersion: 1\nmachines:\n  mac-node:\n    transport: remote_ws\n    tokenHash: sha256:%s\n", store.HashSecret("test-yaml"))
	if err := os.WriteFile(filepath.Join(cfg.ConfigDir, "machines.yaml"), []byte(yaml), 0600); err != nil {
		t.Fatal(err)
	}

	generation := t.TempDir()
	key, digest, err := handover.NewCapability()
	if err != nil {
		t.Fatal(err)
	}
	if err := handover.Record(filepath.Join(generation, "commit-digest"), digest); err != nil {
		t.Fatal(err)
	}
	gate := handover.Standby{Dir: generation, Pointer: filepath.Join(generation, handover.Pointer)}
	target := httptest.NewServer(gate.Handler(http.NotFoundHandler()))
	defer target.Close()
	d := handover.Decision{RunnerOnly: true, Capability: key, Migration: protocol.HubMigratedFrame{
		Type: protocol.RunnerMsgHubMigrated, TargetMachineID: "mac-node", HandoverID: filepath.Base(generation), NewHubURL: target.URL,
	}}
	if err = d.Save(cfg.DataDir); err != nil {
		t.Fatal(err)
	}

	ro, err := store.OpenReadOnly(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()
	if ro.WriteDB() != nil {
		t.Fatal("retired generation opened a writer")
	}
	if _, err := ro.ReadDB().ExecContext(ctx, "UPDATE machines SET updated_at = 2"); err == nil {
		t.Fatal("retired SQLite connection accepted writes")
	}
	s, err := NewRetiredRelay(ctx, cfg, ro, d)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Shutdown()
	ts := httptest.NewServer(s.Handler())
	defer ts.Close()
	if !s.fenced.Load() || s.updates != nil || s.bus != nil || s.ryugi != nil {
		t.Fatal("retired generation started normal Hub services")
	}
	for _, path := range []string{"/", "/api/health", "/api/bootstrap", "/ws/client"} {
		resp, err := ts.Client().Get(ts.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusServiceUnavailable {
			t.Fatalf("retired route %s returned %d", path, resp.StatusCode)
		}
	}

	dial := func(id, token string) (*websocket.Conn, *http.Response, error) {
		hdr := http.Header{}
		hdr.Set("X-Orbit-Machine-Id", id)
		hdr.Set("Authorization", "Bearer "+token)
		return websocket.Dial(ctx, "ws"+strings.TrimPrefix(ts.URL, "http")+"/ws/runner", &websocket.DialOptions{HTTPHeader: hdr})
	}
	for _, token := range []string{"test-revoked", "wrong", "test-yaml"} {
		conn, resp, err := dial("aux-node", token)
		if err == nil {
			conn.CloseNow()
			t.Fatal("invalid or misbound token reached the relay")
		}
		if resp == nil || resp.StatusCode != 401 {
			t.Fatalf("unexpected authentication failure: %v", err)
		}
	}
	confirm := func(id, token string, ok bool) {
		t.Helper()
		conn, _, err := dial(id, token)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.CloseNow()
		hello := protocol.RunnerHelloFrame{Type: protocol.RunnerMsgHello, ProtocolVersion: 1, MachineID: id, RunnerInstanceID: "test-instance"}
		if err := wsjson.Write(ctx, conn, hello); err != nil {
			t.Fatal(err)
		}
		var req protocol.RunnerRPCFrame
		if err := wsjson.Read(ctx, conn, &req); err != nil || req.Type != protocol.RunnerMsgRPC || req.Op != protocol.RPCHandoverActivate ||
			req.Args["phase"] != "confirm" || req.Args["handoverId"] != d.Migration.HandoverID || req.Args["capability"] != key {
			t.Fatalf("unexpected confirmation frame: %v", err)
		}
		if ok {
			if err := d.Confirm(ctx); err != nil {
				t.Fatal(err)
			}
		}
		if err := wsjson.Write(ctx, conn, protocol.RunnerRPCResultFrame{Type: protocol.RunnerMsgRPCResult, RequestID: req.RequestID, OK: ok}); err != nil {
			t.Fatal(err)
		}
	}
	confirm("mac-node", "test-yaml", false)
	if gate.Active() || s.commitRelay.Load() == nil {
		t.Fatal("failed confirmation retired the relay")
	}
	confirm("aux-node", "test-active", true)
	select {
	case <-s.Demoted():
	case <-ctx.Done():
		t.Fatal("retired relay never completed")
	}
	var saved handover.Decision
	raw, err := os.ReadFile(filepath.Join(cfg.DataDir, handover.Retired))
	if err != nil || json.Unmarshal(raw, &saved) != nil || saved.Capability != "" || !gate.Active() || s.commitRelay.Load() != nil {
		t.Fatal("confirmation did not finish the durable retirement")
	}
}

func TestHealthVersionFencedTokenTouchAndFleetUpdateBlocker(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	srv, st, cancel := newUpdateTestServer(t, "v0.3.18-test", "", nil)
	defer cancel()

	// 1. /api/health reports configured HubVersion instead of hardcoded 0.3.2.
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "/api/health", nil)
	srv.Handler().ServeHTTP(w, r)
	var health map[string]any
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &health) != nil || health["version"] != "v0.3.18-test" {
		t.Fatalf("unexpected /api/health response (%d): %s", w.Code, w.Body.String())
	}

	// 2. While fenced, maybeTouchClientToken skips background SQLite writes without burning its throttle window.
	rawTok, tokRec, err := st.CreateClientToken(ctx, "Desktop test", "client", "")
	if err != nil || rawTok == "" {
		t.Fatalf("CreateClientToken: %v", err)
	}
	if _, err := st.WriteDB().ExecContext(ctx, `UPDATE client_tokens SET last_used_at = 0 WHERE id = ?`, tokRec); err != nil {
		t.Fatal(err)
	}
	srv.fenced.Store(true)
	srv.maybeTouchClientToken(tokRec)
	time.Sleep(50 * time.Millisecond)
	var usedWhileFenced int64
	if err := st.ReadDB().QueryRowContext(ctx, `SELECT COALESCE(last_used_at, 0) FROM client_tokens WHERE id = ?`, tokRec).Scan(&usedWhileFenced); err != nil {
		t.Fatal(err)
	}
	if usedWhileFenced != 0 {
		t.Fatalf("fenced Hub mutated client_tokens.last_used_at = %d", usedWhileFenced)
	}

	// POST /api/updates/apply while fenced is rejected with 503 ERR_HANDOVER_FENCED.
	wApply := httptest.NewRecorder()
	rApply := httptest.NewRequest(http.MethodPost, "/api/updates/apply", strings.NewReader(`{"target":"all"}`))
	rApply.Header.Set("Authorization", "Bearer "+rawTok)
	srv.Handler().ServeHTTP(wApply, rApply)
	if wApply.Code != http.StatusServiceUnavailable || !strings.Contains(wApply.Body.String(), "ERR_HANDOVER_FENCED") {
		t.Fatalf("expected 503 ERR_HANDOVER_FENCED on fenced update apply, got %d: %s", wApply.Code, wApply.Body.String())
	}
	srv.fenced.Store(false)

	// 3. Running fleet update appears in handover blockers().
	srv.updates.mu.Lock()
	srv.updates.running = true
	srv.updates.job = &protocol.FleetUpdateJobStatus{ID: "upd_active", State: protocol.UpdateChecking}
	srv.updates.mu.Unlock()
	blks, err := srv.blockers(ctx)
	srv.updates.mu.Lock()
	srv.updates.running = false
	srv.updates.job = nil
	srv.updates.mu.Unlock()
	if err != nil || len(blks) != 1 || blks[0].TaskID != "upd_active" {
		t.Fatalf("expected running fleet update handover blocker, got %+v err=%v", blks, err)
	}
}
