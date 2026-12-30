package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"github.com/oklog/ulid/v2"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

var (
	runnerPingTimeout       = 10 * time.Second
	runnerPingMaxFailures   = 2
	runnerFastEnqueueBudget = 200 * time.Millisecond
	approvalFastSendBudget  = 200 * time.Millisecond
)

type outboundFrame struct {
	data           []byte
	build          func() ([]byte, error)
	onStart        func() error
	onFail         func(writeErr error)
	onProvenUnsent func(writeErr error)
	errCh          chan error
}

type runnerConn struct {
	machineID         string
	hostname          string
	goos              string
	arch              string
	runnerInstanceID  string
	metaMu            sync.RWMutex
	adapters          []protocol.Adapter
	hasExplicitReport bool
	capabilities      []string
	availableMCPs     []string
	rpcMu             sync.Mutex
	pendingRPC        map[string]chan protocol.RunnerRPCResultFrame
	conn              *websocket.Conn
	sendCh            chan outboundFrame
	done              chan struct{}
	pumpDone          chan struct{}
	pumpCloseOnce     sync.Once
	closeOnce         sync.Once
	latencyMs         atomic.Int64
	lastInboundNano   atomic.Int64
	activeInbound     atomic.Int32
}

func newRunnerConn(machineID, runnerInstanceID string, adapters []protocol.Adapter, capabilities []string, conn *websocket.Conn) *runnerConn {
	rc := &runnerConn{
		machineID:         machineID,
		runnerInstanceID:  runnerInstanceID,
		adapters:          append([]protocol.Adapter(nil), adapters...),
		hasExplicitReport: slices.Contains(capabilities, protocol.RunnerCapAgentsV1),
		capabilities:      append([]string(nil), capabilities...),
		pendingRPC:        map[string]chan protocol.RunnerRPCResultFrame{},
		conn:              conn,
		sendCh:            make(chan outboundFrame, 256),
		done:              make(chan struct{}),
		pumpDone:          make(chan struct{}),
	}
	rc.lastInboundNano.Store(time.Now().UnixNano())
	return rc
}

func (rc *runnerConn) markPumpDone() {
	rc.pumpCloseOnce.Do(func() {
		close(rc.pumpDone)
	})
}

func (rc *runnerConn) setAdapters(adapters []protocol.Adapter) {
	rc.metaMu.Lock()
	rc.adapters = append([]protocol.Adapter(nil), adapters...)
	rc.hasExplicitReport = true
	rc.metaMu.Unlock()
}

func (rc *runnerConn) hasExplicitAdapterReport() bool {
	rc.metaMu.RLock()
	defer rc.metaMu.RUnlock()
	return rc.hasExplicitReport
}

func (rc *runnerConn) getAdapters() []protocol.Adapter {
	rc.metaMu.RLock()
	defer rc.metaMu.RUnlock()
	if len(rc.adapters) == 0 {
		return nil
	}
	return append([]protocol.Adapter(nil), rc.adapters...)
}

func (rc *runnerConn) getCapabilities() []string {
	rc.metaMu.RLock()
	defer rc.metaMu.RUnlock()
	if len(rc.capabilities) == 0 {
		return nil
	}
	return append([]string(nil), rc.capabilities...)
}

func (rc *runnerConn) setAvailableMCPs(mcps []string) bool {
	norm := protocol.NormalizeMCPNames(mcps)
	rc.metaMu.Lock()
	changed := !slices.Equal(rc.availableMCPs, norm)
	rc.availableMCPs = norm
	rc.metaMu.Unlock()
	return changed
}

func (rc *runnerConn) getAvailableMCPs() []string {
	rc.metaMu.RLock()
	defer rc.metaMu.RUnlock()
	if len(rc.availableMCPs) == 0 {
		return nil
	}
	return append([]string(nil), rc.availableMCPs...)
}

func (rc *runnerConn) hasCapability(cap string) bool {
	rc.metaMu.RLock()
	defer rc.metaMu.RUnlock()
	return slices.Contains(rc.capabilities, cap)
}

func (rc *runnerConn) resolveRPC(res protocol.RunnerRPCResultFrame) {
	rc.rpcMu.Lock()
	ch, ok := rc.pendingRPC[res.RequestID]
	if ok {
		delete(rc.pendingRPC, res.RequestID)
	}
	rc.rpcMu.Unlock()
	if ok {
		select {
		case ch <- res:
		default:
		}
		close(ch)
	}
}

func (rc *runnerConn) sendJSON(v any) error {
	return rc.sendJSONWithTimeout(v, 5*time.Second, nil)
}

// ErrRunnerFrameProvenUnsent indicates a frame was definitely NOT placed into the runner's
// outbound send queue (disconnected, closed, or queue full before enqueue).
var ErrRunnerFrameProvenUnsent = errors.New("runner frame proven unsent")

func (rc *runnerConn) sendJSONWithTimeout(v any, queueTimeout time.Duration, onStart func() error) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	timer := time.NewTimer(queueTimeout)
	defer timer.Stop()
	select {
	case <-rc.done:
		return fmt.Errorf("%w: runner connection closed", ErrRunnerFrameProvenUnsent)
	case rc.sendCh <- outboundFrame{data: data, onStart: onStart}:
		return nil
	case <-timer.C:
		return fmt.Errorf("%w: runner send queue full", ErrRunnerFrameProvenUnsent)
	}
}

func (rc *runnerConn) sendJSONSync(v any, onStart func() error, onFail func(error)) error {
	return rc.sendJSONSyncWithTimeout(v, onStart, onFail, 5*time.Second, 12*time.Second)
}

func (rc *runnerConn) sendJSONSyncWithTimeout(v any, onStart func() error, onFail func(error), queueTimeout, writeTimeout time.Duration) error {
	data, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrRunnerFrameProvenUnsent, err)
	}
	errCh := make(chan error, 1)
	frame := outboundFrame{
		data:    data,
		onStart: onStart,
		onFail:  onFail,
		errCh:   errCh,
	}
	// When queueTimeout == writeTimeout (e.g. HTTP 200ms fast-return budget), share one deadline
	// across enqueue + write so the request cannot spend 2x the budget.
	sharedDeadline := time.Time{}
	if queueTimeout > 0 && queueTimeout == writeTimeout {
		sharedDeadline = time.Now().Add(queueTimeout)
	}
	qTimer := time.NewTimer(queueTimeout)
	defer qTimer.Stop()
	select {
	case <-rc.done:
		return fmt.Errorf("%w: runner connection closed", ErrRunnerFrameProvenUnsent)
	case rc.sendCh <- frame:
	case <-qTimer.C:
		return fmt.Errorf("%w: runner send queue full", ErrRunnerFrameProvenUnsent)
	}
	waitDur := writeTimeout
	if !sharedDeadline.IsZero() {
		waitDur = time.Until(sharedDeadline)
		if waitDur <= 0 {
			return errors.New("runner frame write timed out")
		}
	}
	wTimer := time.NewTimer(waitDur)
	defer wTimer.Stop()
	select {
	case err := <-errCh:
		return err
	case <-rc.done:
		return errors.New("runner connection closed before frame write")
	case <-wTimer.C:
		return errors.New("runner frame write timed out")
	}
}

func (rc *runnerConn) close(code websocket.StatusCode, reason string) {
	rc.closeOnce.Do(func() {
		close(rc.done)
		rc.rpcMu.Lock()
		for id, ch := range rc.pendingRPC {
			select {
			case ch <- protocol.RunnerRPCResultFrame{RequestID: id, OK: false, Error: "runner disconnected"}:
			default:
			}
			close(ch)
		}
		rc.pendingRPC = map[string]chan protocol.RunnerRPCResultFrame{}
		rc.rpcMu.Unlock()
		_ = rc.conn.Close(code, reason)
	})
}

// RunnerGateway tracks live WebSocket sessions for local_ws and remote_ws runners.
type RunnerGateway struct {
	mu          sync.RWMutex
	conns       map[string]*runnerConn
	spools      map[string]protocol.RunnerSpoolView
	reconnectMu map[string]*sync.Mutex
}

func NewRunnerGateway() *RunnerGateway {
	return &RunnerGateway{
		conns:       map[string]*runnerConn{},
		spools:      map[string]protocol.RunnerSpoolView{},
		reconnectMu: map[string]*sync.Mutex{},
	}
}

func (g *RunnerGateway) lockReconnect(machineID string) func() {
	g.mu.Lock()
	if g.reconnectMu == nil {
		g.reconnectMu = map[string]*sync.Mutex{}
	}
	mu := g.reconnectMu[machineID]
	if mu == nil {
		mu = &sync.Mutex{}
		g.reconnectMu[machineID] = mu
	}
	g.mu.Unlock()
	mu.Lock()
	return mu.Unlock
}

func (g *RunnerGateway) register(rc *runnerConn) *runnerConn {
	g.mu.Lock()
	prev := g.conns[rc.machineID]
	g.conns[rc.machineID] = rc
	delete(g.spools, rc.machineID)
	g.mu.Unlock()
	return prev
}

func (g *RunnerGateway) recordSpool(rc *runnerConn, instanceID string, bus, outbox *int) {
	if instanceID != rc.runnerInstanceID || (bus == nil && outbox == nil) {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.conns[rc.machineID] != rc {
		return
	}
	now := time.Now().UnixMilli()
	g.spools[rc.machineID] = protocol.RunnerSpoolView{
		MachineID: rc.machineID, SampledAt: &now, BusSpoolPending: bus, OutboxPending: outbox,
	}
}

// Merge the last sample with the current Hub count. Disconnects retain the sample until replacement.
func (g *RunnerGateway) spoolSnapshot(machineID string, uncertain int) (protocol.RunnerSpoolView, bool) {
	g.mu.RLock()
	sample, sampled := g.spools[machineID]
	sample.Connected = g.conns[machineID] != nil
	g.mu.RUnlock()
	sample.MachineID = machineID
	sample.UncertainApprovalCount = uncertain
	return sample, sampled
}

func (g *RunnerGateway) enrichSpool(mv *protocol.MachineView) {
	if mv.TransportMode == protocol.TransportSSHOutbound {
		return
	}
	var uncertain int
	if mv.Spool != nil {
		uncertain = mv.Spool.UncertainApprovalCount
	}
	if sample, sampled := g.spoolSnapshot(mv.MachineID, uncertain); sampled || mv.Spool != nil {
		mv.Spool = &sample
	}
}

func (g *RunnerGateway) unregister(rc *runnerConn) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if cur, ok := g.conns[rc.machineID]; ok && cur == rc {
		delete(g.conns, rc.machineID)
		return true
	}
	return false
}

func (g *RunnerGateway) get(machineID string) *runnerConn {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.conns[machineID]
}

// IsConnected reports whether a runner for machineID currently has an active WS link.
func (g *RunnerGateway) Platform(machineID string) (string, string) {
	if rc := g.get(machineID); rc != nil {
		return rc.goos, rc.arch
	}
	return "", ""
}

func (g *RunnerGateway) IsConnected(machineID string) bool {
	return g.get(machineID) != nil
}

// Latency returns the latest measured Hub-to-Runner WebSocket round trip.
func (g *RunnerGateway) Latency(machineID string) int64 {
	if rc := g.get(machineID); rc != nil {
		return rc.latencyMs.Load()
	}
	return 0
}

// ActiveRunnerInstanceID returns the live runnerInstanceId for machineID if connected.
func (g *RunnerGateway) ActiveRunnerInstanceID(machineID string) string {
	rc := g.get(machineID)
	if rc == nil {
		return ""
	}
	return rc.runnerInstanceID
}

// ReportedAdapters returns the live adapters reported by the connected runner for machineID.
func (g *RunnerGateway) ReportedAdapters(machineID string) []protocol.Adapter {
	rc := g.get(machineID)
	if rc == nil {
		return nil
	}
	return rc.getAdapters()
}

// HasExplicitAdapterReport reports whether the connected runner explicitly reported its agent readiness
// (so an empty ReportedAdapters slice means "0 agents ready", not "legacy runner didn't report").
func (g *RunnerGateway) HasExplicitAdapterReport(machineID string) bool {
	rc := g.get(machineID)
	return rc != nil && rc.hasExplicitAdapterReport()
}

// Capabilities returns the negotiated control-plane capabilities advertised by machineID.
func (g *RunnerGateway) Capabilities(machineID string) []string {
	rc := g.get(machineID)
	if rc == nil {
		return nil
	}
	return rc.getCapabilities()
}

// AvailableMCPs returns the live external MCP server names advertised by machineID.
func (g *RunnerGateway) AvailableMCPs(machineID string) []string {
	rc := g.get(machineID)
	if rc == nil {
		return nil
	}
	return rc.getAvailableMCPs()
}

// SetAvailableMCPs updates the live external MCP server names cached for machineID
// and reports whether the canonical sorted list changed.
func (g *RunnerGateway) SetAvailableMCPs(machineID string, mcps []string) bool {
	rc := g.get(machineID)
	if rc == nil {
		return false
	}
	return rc.setAvailableMCPs(mcps)
}

// HasCapability reports whether machineID is connected and advertises capName.
func (g *RunnerGateway) HasCapability(machineID, capName string) bool {
	rc := g.get(machineID)
	return rc != nil && rc.hasCapability(capName)
}

// DisconnectMachine closes any live WebSocket link for machineID immediately (e.g. after removal/revocation).
func (g *RunnerGateway) DisconnectMachine(machineID, reason string) {
	if rc := g.get(machineID); rc != nil {
		rc.close(websocket.StatusPolicyViolation, reason)
	}
}

// ConnectedMachineIDs returns the sorted list of machine IDs with an active Runner WebSocket.
func (g *RunnerGateway) ConnectedMachineIDs() []string {
	g.mu.RLock()
	out := make([]string, 0, len(g.conns))
	for id := range g.conns {
		out = append(out, id)
	}
	g.mu.RUnlock()
	slices.Sort(out)
	return out
}

// SendConfig pushes a runner.config hot-update frame to machineID.
func (g *RunnerGateway) SendConfig(machineID string, frame protocol.RunnerConfigFrame) error {
	rc := g.get(machineID)
	if rc == nil {
		return fmt.Errorf("runner %s not connected", machineID)
	}
	frame.Type = protocol.RunnerMsgConfig
	return rc.sendJSON(frame)
}

// CallRPC invokes a control-plane operation on machineID and waits for the correlated runner.rpc_result.
func (g *RunnerGateway) CallRPC(
	ctx context.Context,
	machineID, op string,
	args map[string]any,
	timeout time.Duration,
) (protocol.RunnerRPCResultFrame, error) {
	rc := g.get(machineID)
	if rc == nil {
		return protocol.RunnerRPCResultFrame{}, fmt.Errorf("runner %s not connected", machineID)
	}
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	reqID := "rpc_" + ulid.Make().String()
	ch := make(chan protocol.RunnerRPCResultFrame, 1)
	rc.rpcMu.Lock()
	select {
	case <-rc.done:
		rc.rpcMu.Unlock()
		return protocol.RunnerRPCResultFrame{}, fmt.Errorf("runner %s closed", machineID)
	default:
		rc.pendingRPC[reqID] = ch
	}
	rc.rpcMu.Unlock()

	cleanup := func() {
		rc.rpcMu.Lock()
		delete(rc.pendingRPC, reqID)
		rc.rpcMu.Unlock()
	}

	if err := rc.sendJSON(protocol.RunnerRPCFrame{
		Type:      protocol.RunnerMsgRPC,
		RequestID: reqID,
		Op:        op,
		Args:      args,
	}); err != nil {
		cleanup()
		return protocol.RunnerRPCResultFrame{}, err
	}

	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case res, ok := <-ch:
		if !ok {
			return protocol.RunnerRPCResultFrame{}, fmt.Errorf("runner %s disconnected during %s", machineID, op)
		}
		return res, nil
	case <-ctx.Done():
		cleanup()
		return protocol.RunnerRPCResultFrame{}, ctx.Err()
	case <-timer.C:
		cleanup()
		return protocol.RunnerRPCResultFrame{}, fmt.Errorf("runner rpc %s timed out after %s", op, timeout)
	}
}

// DispatchAttemptWithLeaseHook serializes onStart + dynamic frame marshaling inside the runner's
// write pump so ServerTime, DispatchedAt, and LeaseExpiresAt on the wire match SQLite down to the ms,
// and invokes onProvenUnsent if the frame fails before any bytes can be transmitted on the socket.
func (g *RunnerGateway) DispatchAttemptWithLeaseHook(
	machineID string,
	frame protocol.AttemptDispatchFrame,
	onStart func(runnerInstanceID string, frame *protocol.AttemptDispatchFrame) error,
	onProvenUnsent func(runnerInstanceID string, frame protocol.AttemptDispatchFrame),
) (string, error) {
	rc := g.get(machineID)
	if rc == nil {
		return "", fmt.Errorf("runner %s not connected", machineID)
	}
	frame.Type = protocol.RunnerMsgAttemptDispatch
	errCh := make(chan error, 1)
	instID := rc.runnerInstanceID
	fCopy := frame
	started := false
	out := outboundFrame{
		onStart: func() error {
			if onStart != nil {
				if err := onStart(instID, &fCopy); err != nil {
					return err
				}
			}
			started = true
			return nil
		},
		build: func() ([]byte, error) {
			return json.Marshal(fCopy)
		},
		onProvenUnsent: func(_ error) {
			if started && onProvenUnsent != nil {
				onProvenUnsent(instID, fCopy)
			}
		},
		errCh: errCh,
	}
	select {
	case <-rc.done:
		return "", errors.New("runner connection closed")
	case rc.sendCh <- out:
	case <-time.After(5 * time.Second):
		return "", errors.New("runner send queue full")
	}
	select {
	case err := <-errCh:
		if err != nil {
			return "", err
		}
		return instID, nil
	case <-rc.pumpDone:
		select {
		case err := <-errCh:
			if err != nil {
				return "", err
			}
			return instID, nil
		default:
		}
		return "", errors.New("runner connection closed before frame write")
	case <-time.After(12 * time.Second):
		return "", errors.New("runner frame write timed out")
	}
}

// CancelAttempt sends an attempt.cancel frame to machineID if connected.
func (g *RunnerGateway) CancelAttempt(machineID string, frame protocol.AttemptCancelFrame) error {
	rc := g.get(machineID)
	if rc == nil {
		return fmt.Errorf("runner %s not connected", machineID)
	}
	frame.Type = protocol.RunnerMsgAttemptCancel
	return rc.sendJSONWithTimeout(frame, runnerFastEnqueueBudget, nil)
}

// InjectAttempt pushes a real-time mid-turn steering frame to machineID if connected.
func (g *RunnerGateway) InjectAttempt(machineID string, frame protocol.AttemptInjectFrame) error {
	rc := g.get(machineID)
	if rc == nil {
		return fmt.Errorf("runner %s not connected", machineID)
	}
	frame.Type = protocol.RunnerMsgAttemptInject
	return rc.sendJSONWithTimeout(frame, runnerFastEnqueueBudget, nil)
}

// SendApprovalDecision pushes an approval.decision frame synchronously to machineID if connected.
// Optional onStart/onFail callbacks align delivery_attempted accounting with the real WS write boundary (B6).
func (g *RunnerGateway) SendApprovalDecision(machineID string, frame protocol.ApprovalDecisionFrame) error {
	return g.SendApprovalDecisionWithHooks(machineID, frame, nil, nil)
}

// SendApprovalDecisionWithHooks pushes an approval.decision frame and invokes onStart right before
// writing to the live WS socket and onFail if the write directly errors.
func (g *RunnerGateway) SendApprovalDecisionWithHooks(
	machineID string,
	frame protocol.ApprovalDecisionFrame,
	onStart func() error,
	onFail func(error),
) error {
	return g.SendApprovalDecisionWithHooksTimeout(machineID, frame, onStart, onFail, 5*time.Second, 12*time.Second)
}

// SendApprovalDecisionWithHooksTimeout pushes an approval.decision frame with bounded queue/write wait budgets.
func (g *RunnerGateway) SendApprovalDecisionWithHooksTimeout(
	machineID string,
	frame protocol.ApprovalDecisionFrame,
	onStart func() error,
	onFail func(error),
	queueTimeout, writeTimeout time.Duration,
) error {
	rc := g.get(machineID)
	if rc == nil {
		return fmt.Errorf("runner %s not connected", machineID)
	}
	frame.Type = protocol.RunnerMsgApprovalDecide
	return rc.sendJSONSyncWithTimeout(frame, onStart, onFail, queueTimeout, writeTimeout)
}

// CloseSession sends a session.close frame to machineID if connected.
func (g *RunnerGateway) CloseSession(machineID string, frame protocol.SessionCloseFrame) error {
	rc := g.get(machineID)
	if rc == nil {
		return fmt.Errorf("runner %s not connected", machineID)
	}
	frame.Type = protocol.RunnerMsgSessionClose
	return rc.sendJSONWithTimeout(frame, runnerFastEnqueueBudget, nil)
}

// CloseAll terminates all active runner WebSocket connections cleanly on Hub shutdown.
func (g *RunnerGateway) CloseAll() {
	g.mu.Lock()
	list := make([]*runnerConn, 0, len(g.conns))
	for _, rc := range g.conns {
		list = append(list, rc)
	}
	g.conns = map[string]*runnerConn{}
	g.mu.Unlock()
	for _, rc := range list {
		rc.close(websocket.StatusGoingAway, "hub shutting down")
	}
}

func (s *Server) handleRunnerWS(w http.ResponseWriter, r *http.Request) {
	// B5: Unconditionally reject browser handshakes carrying an Origin header on /ws/runner.
	if strings.TrimSpace(r.Header.Get("Origin")) != "" {
		writeAPIError(w, http.StatusForbidden, "ERR_ORIGIN_FORBIDDEN", "browser Origin header is forbidden on /ws/runner")
		return
	}

	// B5: Require Bearer token on ALL runner connections (both local_ws and remote_ws) before upgrade.
	if extractBearerToken(r.Header.Get("Authorization")) == "" {
		writeAPIError(w, http.StatusUnauthorized, "ERR_UNAUTHORIZED", "runner bearer token required")
		return
	}

	// Pre-upgrade auth check when machineId is declared in header or query param
	claimedMachine := strings.TrimSpace(r.Header.Get("X-Orbit-Machine-Id"))
	if claimedMachine == "" {
		claimedMachine = strings.TrimSpace(r.URL.Query().Get("machineId"))
	}
	if claimedMachine != "" {
		if _, statusCode, errMsg := s.verifyRunnerAuth(r, claimedMachine); statusCode != http.StatusOK {
			code := "ERR_UNAUTHORIZED"
			if statusCode == http.StatusForbidden {
				code = "ERR_FORBIDDEN"
			}
			writeAPIError(w, statusCode, code, errMsg)
			return
		}
	}

	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		InsecureSkipVerify: true,
	})
	if err != nil {
		return
	}
	conn.SetReadLimit(16 << 20) // 16 MiB max frame for large outbox batches
	defer conn.CloseNow()

	// 1. Read runner.hello within 10 seconds
	helloCtx, cancelHello := context.WithTimeout(r.Context(), 10*time.Second)
	_, rawHello, err := conn.Read(helloCtx)
	cancelHello()
	if err != nil {
		_ = conn.Close(websocket.StatusPolicyViolation, "expected runner.hello")
		return
	}

	var hello protocol.RunnerHelloFrame
	if err := json.Unmarshal(rawHello, &hello); err != nil || hello.Type != protocol.RunnerMsgHello {
		_ = conn.Close(websocket.StatusPolicyViolation, "first frame must be runner.hello")
		return
	}
	if hello.ProtocolVersion != 1 || strings.TrimSpace(hello.MachineID) == "" || strings.TrimSpace(hello.RunnerInstanceID) == "" {
		_ = conn.Close(websocket.StatusPolicyViolation, "invalid runner.hello fields")
		return
	}
	if claimedMachine != "" && hello.MachineID != claimedMachine {
		_ = conn.Close(websocket.StatusPolicyViolation, "runner.hello machineId mismatch")
		return
	}

	// Re-verify machine auth binding against actual hello.MachineID
	if _, statusCode, errMsg := s.verifyRunnerAuth(r, hello.MachineID); statusCode != http.StatusOK {
		_ = conn.Close(websocket.StatusPolicyViolation, errMsg)
		return
	}

	if !s.enterWrite() {
		if relay := s.commitRelay.Load(); relay != nil {
			relay.confirm(conn)
		}
		return
	}
	setupLocked := true
	defer func() {
		if setupLocked {
			s.writeGate.RUnlock()
		}
	}()
	initialAdapters := hello.Adapters
	if len(hello.AgentProbes) > 0 {
		ready := make([]protocol.Adapter, 0, len(hello.AgentProbes))
		for _, p := range hello.AgentProbes {
			if p.State == protocol.AgentStateReady && p.Enabled {
				ready = append(ready, p.Adapter)
			}
		}
		initialAdapters = ready
	}
	rc := newRunnerConn(hello.MachineID, hello.RunnerInstanceID, initialAdapters, hello.Capabilities, conn)
	rc.goos, rc.arch, rc.hostname = hello.OS, hello.Arch, hello.Hostname
	rc.setAvailableMCPs(hello.AvailableMCPs)
	unlockReconnect := s.runners.lockReconnect(hello.MachineID)
	prev := s.runners.register(rc)
	s.runners.recordSpool(rc, hello.RunnerInstanceID, hello.BusSpoolPending, hello.OutboxPending)
	if prev != nil && prev != rc {
		prev.close(websocket.StatusGoingAway, "replaced by newer runner connection")
		if prev.conn != nil {
			_ = prev.conn.CloseNow()
		}
		select {
		case <-prev.pumpDone:
		case <-time.After(2 * time.Second):
		}
	}

	pumpLaunched := false
	defer func() {
		if !pumpLaunched {
			rc.markPumpDone()
		}
		rc.close(websocket.StatusNormalClosure, "closing")
		if s.runners.unregister(rc) {
			offCtx, cancelOff := context.WithTimeout(context.Background(), 2*time.Second)
			if ev, err := s.store.SetMachineStatus(offCtx, hello.MachineID, protocol.MachineOffline); err == nil && ev != nil {
				s.broker.Broadcast(*ev)
			}
			cancelOff()
		}
	}()

	if s.runners.get(rc.machineID) != rc {
		unlockReconnect()
		_ = conn.Close(websocket.StatusGoingAway, "superseded by newer runner connection")
		return
	}

	// 2. Reconcile runner liveness, outbox watermarks, and approval states in a single BEGIN IMMEDIATE tx
	// AFTER replacing/closing the previous connection so an old half-open onStart cannot race this snapshot.
	recRes, err := s.store.ReconcileRunnerHello(r.Context(), hello, s.leaseTTL.Milliseconds())
	unlockReconnect()
	if err != nil {
		_ = conn.Close(websocket.StatusInternalError, "reconcile failed")
		return
	}
	if hello.OS != "" {
		_ = s.store.UpdateMachineOS(r.Context(), hello.MachineID, hello.OS)
	}
	reconciledTaskIDs := s.publishRunnerReconcileEvents(recRes.Events)
	// Synchronize busd presence IMMEDIATELY after SQLite reconciliation commits,
	// before any fallible approval marking or hub.welcome write can return early and leave presence stale.
	for _, notice := range recRes.SteerTasksToConsume {
		if notice.TaskID != "" {
			reconciledTaskIDs = append(reconciledTaskIDs, notice.TaskID)
		}
	}
	if len(reconciledTaskIDs) > 0 {
		s.syncBusTaskTreeFromStore(r.Context(), reconciledTaskIDs)
	}
	if recRes.FinalizedExpiredCount > 0 {
		s.triggerDeferredOrchestrationRecoveryAsync()
	}
	for _, wid := range recRes.EscalatedReviewGateWorkers {
		s.idleCloseSettledReviewGateHelpersForTask(r.Context(), wid)
	}

	// 3. Send hub.welcome as the very first frame BEFORE starting dispatch of pending leased attempts.
	// B6: Mark non-expired redelivered approvals as delivery_attempted right before writing hub.welcome.
	// If marking delivery_attempted fails, STOP and close the connection rather than sending without recording!
	var redeliverFrames []protocol.ApprovalDecisionFrame
	for _, ap := range recRes.Reconcile.RedeliverApprovals {
		if ap.ApprovalID != "" && !ap.Expired {
			redeliverFrames = append(redeliverFrames, protocol.ApprovalDecisionFrame{
				ApprovalID: ap.ApprovalID,
				DecisionID: ap.DecisionID,
				Expired:    ap.Expired,
			})
		}
	}
	if len(redeliverFrames) > 0 {
		if err := s.store.MarkApprovalFramesDeliveryAttempted(r.Context(), redeliverFrames); err != nil {
			_ = conn.Close(websocket.StatusInternalError, "failed to record approval delivery attempt")
			return
		}
	}
	var cfgPayload *protocol.RunnerConfigPayload
	if agentCfg, rev, err := s.effectiveMachineAgentSettings(r.Context(), hello.MachineID); err == nil && (len(agentCfg) > 0 || rev > 0) {
		cfgPayload = &protocol.RunnerConfigPayload{
			ConfigRev: rev,
			Agents:    agentCfg,
		}
	}
	welcome := protocol.HubWelcomeFrame{
		Type:                protocol.RunnerMsgHubWelcome,
		ServerTime:          time.Now().UnixMilli(),
		HeartbeatIntervalMs: s.heartbeatInterval.Milliseconds(),
		LeaseTtlMs:          s.leaseTTL.Milliseconds(),
		Capabilities:        []string{protocol.RunnerCapAgentsV1, protocol.RunnerCapFSV1, protocol.RunnerCapFSPlainV1, protocol.RunnerCapQuotasV1, protocol.RunnerCapAgentAuthV1, protocol.RunnerCapLeaseV2, protocol.RunnerCapInjectV1, protocol.RunnerCapMCPCatalogV1},
		Config:              cfgPayload,
		Reconcile:           recRes.Reconcile,
	}
	if err := writeRunnerRawJSON(r.Context(), conn, welcome); err != nil {
		return
	}

	// 4. Start serialized write pump for all subsequent frames
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()

	var writeWG sync.WaitGroup
	pumpLaunched = true
	writeWG.Add(1)
	go func() {
		defer rc.markPumpDone()
		defer writeWG.Done()
		defer cancel()
		for {
			select {
			case <-ctx.Done():
				return
			case <-rc.done:
				return
			case msg := <-rc.sendCh:
				select {
				case <-rc.done:
					closedErr := errors.New("runner connection closed before start")
					if msg.onFail != nil {
						msg.onFail(closedErr)
					}
					if msg.errCh != nil {
						msg.errCh <- closedErr
					}
					return
				default:
				}
				if ctxErr := ctx.Err(); ctxErr != nil {
					if msg.onFail != nil {
						msg.onFail(ctxErr)
					}
					if msg.errCh != nil {
						msg.errCh <- ctxErr
					}
					return
				}
				if msg.onStart != nil {
					if err := msg.onStart(); err != nil {
						if msg.errCh != nil {
							msg.errCh <- err
						}
						continue
					}
				}
				payloadBytes := msg.data
				if msg.build != nil {
					b, bErr := msg.build()
					if bErr != nil {
						if msg.onProvenUnsent != nil {
							msg.onProvenUnsent(bErr)
						}
						if msg.errCh != nil {
							msg.errCh <- bErr
						}
						continue
					}
					payloadBytes = b
				}
				select {
				case <-rc.done:
					closedErr := errors.New("runner connection closed before write")
					if msg.onProvenUnsent != nil {
						msg.onProvenUnsent(closedErr)
					}
					if msg.onFail != nil {
						msg.onFail(closedErr)
					}
					if msg.errCh != nil {
						msg.errCh <- closedErr
					}
					return
				default:
				}
				if ctxErr := ctx.Err(); ctxErr != nil {
					if msg.onProvenUnsent != nil {
						msg.onProvenUnsent(ctxErr)
					}
					if msg.onFail != nil {
						msg.onFail(ctxErr)
					}
					if msg.errCh != nil {
						msg.errCh <- ctxErr
					}
					return
				}
				wctx, wcancel := context.WithTimeout(ctx, 10*time.Second)
				err := conn.Write(wctx, websocket.MessageText, payloadBytes)
				wcancel()
				if err != nil {
					if errors.Is(err, net.ErrClosed) && msg.onProvenUnsent != nil {
						msg.onProvenUnsent(err)
					}
					if msg.onFail != nil {
						msg.onFail(err)
					}
				}
				if msg.errCh != nil {
					msg.errCh <- err
				}
				if err != nil {
					return
				}
			}
		}
	}()

	s.writeGate.RUnlock()
	setupLocked = false

	// 5. Auto-consume steered tasks, drain pending queues, and dispatch leased attempts asynchronously
	//    so the WebSocket read loop below starts immediately and can serve runner RPCs (e.g. inspect_dir).
	steerNotices := recRes.SteerTasksToConsume
	helloMachineID := hello.MachineID
	s.startBG(func() {
		if !s.enterWrite() {
			return
		}
		defer s.writeGate.RUnlock()
		for _, notice := range steerNotices {
			s.consumeAndDispatchNextPendingInput(ctx, notice.TaskID, notice.SteerInputID)
		}
		s.drainPendingQueues(ctx)
		s.dispatchPendingLeasedForMachine(ctx, helloMachineID)
		if len(reconciledTaskIDs) > 0 {
			s.syncBusTaskTreeFromStore(ctx, reconciledTaskIDs)
		}
	})
	// 6. Read loop for runner.heartbeat and attempt.outbox_batch
	// WebSocket Ping waits for the runner's Pong while the read loop continues to serve frames.
	go func() {
		ticker := time.NewTicker(s.heartbeatInterval)
		defer ticker.Stop()
		consecutiveFailures := 0
		for {
			start := time.Now()
			pingCtx, pingCancel := context.WithTimeout(ctx, runnerPingTimeout)
			err := conn.Ping(pingCtx)
			pingCancel()
			if err == nil {
				consecutiveFailures = 0
				latency := max(1, time.Since(start).Milliseconds())
				rc.latencyMs.Store(latency)
			} else {
				rc.latencyMs.Store(0)
				if ctx.Err() != nil {
					return
				}
				lastIn := rc.lastInboundNano.Load()
				if rc.activeInbound.Load() > 0 || (lastIn > 0 && time.Since(time.Unix(0, lastIn)) < runnerPingTimeout) {
					consecutiveFailures = 0
				} else {
					consecutiveFailures++
					if consecutiveFailures >= runnerPingMaxFailures {
						log.Printf("hub: runner %s ping failed %d consecutive times (%v); closing dead connection", rc.machineID, consecutiveFailures, err)
						rc.close(websocket.StatusGoingAway, "runner ping timeout")
						cancel()
						return
					}
				}
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
	for {
		_, data, err := conn.Read(ctx)
		if err != nil {
			break
		}
		rc.lastInboundNano.Store(time.Now().UnixNano())
		var hdr protocol.RunnerFrameHeader
		if err := json.Unmarshal(data, &hdr); err != nil {
			continue
		}

		rc.activeInbound.Add(1)
		s.handleRunnerFrame(ctx, rc, hdr.Type, data)
		rc.activeInbound.Add(-1)
	}

	cancel()
	rc.close(websocket.StatusNormalClosure, "read loop exited")
	writeWG.Wait()
}

func (s *Server) publishRunnerReconcileEvents(events []protocol.EventRecord) []string {
	if len(events) == 0 {
		return nil
	}
	s.broker.Broadcast(events...)
	s.notifyChildTaskProgressAsync(events)
	var taskIDs []string
	for _, ev := range events {
		if ev.TaskID != "" {
			taskIDs = append(taskIDs, ev.TaskID)
		}
	}
	return taskIDs
}

func (s *Server) sendHeartbeatAck(rc *runnerConn, seq, now int64, renewed map[string]int64, expired []string, abortBgTaskIDs []string) {
	if rc.hasCapability(protocol.RunnerCapLeaseV2) || len(abortBgTaskIDs) > 0 {
		_ = rc.sendJSON(protocol.HubHeartbeatAckFrame{
			Type:                  protocol.RunnerMsgHeartbeatAck,
			HeartbeatSeq:          seq,
			ServerTime:            now,
			LeaseTtlMs:            s.leaseTTL.Milliseconds(),
			RenewedUntilByAttempt: renewed,
			ExpiredAttemptIDs:     expired,
			AbortBgTaskIDs:        abortBgTaskIDs,
		})
	}
}

func (s *Server) handleRunnerFrame(ctx context.Context, rc *runnerConn, kind protocol.RunnerWSMessageType, data []byte) {
	if kind != protocol.RunnerMsgRPCResult {
		if !s.enterWrite() {
			// Handover holds the writer while it still needs these sockets for
			// migration RPCs. Signal liveness without making lease decisions.
			if kind == protocol.RunnerMsgHeartbeat {
				var hb protocol.RunnerHeartbeatFrame
				if json.Unmarshal(data, &hb) == nil {
					s.sendHeartbeatAck(rc, hb.HeartbeatSeq, time.Now().UnixMilli(), nil, nil, nil)
				}
			}
			return
		}
		defer s.writeGate.RUnlock()
	}
	switch kind {
	case protocol.RunnerMsgUpdateProgress:
		var progress protocol.RunnerUpdateProgressFrame
		if json.Unmarshal(data, &progress) == nil {
			s.recordRunnerUpdateProgress(rc, progress)
		}
	case protocol.RunnerMsgHeartbeat:
		var hb protocol.RunnerHeartbeatFrame
		if err := json.Unmarshal(data, &hb); err != nil {
			return
		}
		if hb.MachineID == rc.machineID {
			rc.setAvailableMCPs(hb.AvailableMCPs)
			s.runners.recordSpool(rc, hb.RunnerInstanceID, hb.BusSpoolPending, hb.OutboxPending)
		}
		hbNow := time.Now().UnixMilli()
		renewRes, err := s.store.RenewMachineLeasesWithDetails(
			ctx,
			rc.machineID,
			rc.runnerInstanceID,
			hb.LiveAttemptLeaseTokens,
			hb.Resources,
			hb.Adapters,
			hbNow,
			s.leaseTTL.Milliseconds(),
		)
		if err == nil {
			var abortBgTaskIDs []string
			if len(hb.ActiveBgTaskIDs) > 0 {
				if aborts, bErr := s.store.ListBgAbortTaskIDs(ctx, hb.ActiveBgTaskIDs); bErr == nil {
					abortBgTaskIDs = aborts
				}
			}
			s.sendHeartbeatAck(rc, hb.HeartbeatSeq, hbNow, renewRes.RenewedUntilByAttempt, renewRes.ExpiredAttemptIDs, abortBgTaskIDs)
			// B10: Re-deliver attempt.cancel BEFORE any approval decisions for live attempts with cancel_requested=1
			for _, cid := range renewRes.CancelAttemptIDs {
				if attRec, err := s.store.GetAttemptRecord(ctx, cid); err == nil {
					_ = rc.sendJSON(protocol.AttemptCancelFrame{
						Type:       protocol.RunnerMsgAttemptCancel,
						AttemptID:  attRec.AttemptID,
						LeaseToken: attRec.LeaseToken,
					})
				}
			}
			for _, expired := range renewRes.ExpiredApprovals {
				_ = rc.sendJSONWithTimeout(expired, runnerFastEnqueueBudget, nil)
			}
			for _, pending := range renewRes.PendingApprovals {
				pf := pending
				_ = rc.sendJSONWithTimeout(pf, runnerFastEnqueueBudget, func() error {
					if s.runners.get(rc.machineID) != rc {
						return errors.New("runner connection superseded")
					}
					select {
					case <-rc.done:
						return errors.New("runner connection closed")
					default:
					}
					return s.store.MarkApprovalFramesDeliveryAttempted(ctx, []protocol.ApprovalDecisionFrame{pf})
				})
			}
			if len(renewRes.Events) > 0 {
				s.syncBusTaskTreeFromStore(ctx, s.publishRunnerReconcileEvents(renewRes.Events))
			}
			if renewRes.FinalizedExpiredCount > 0 {
				s.triggerDeferredOrchestrationRecoveryAsync()
			}
		}

	case protocol.RunnerMsgOutboxBatch:
		var batch protocol.AttemptOutboxBatchFrame
		if err := json.Unmarshal(data, &batch); err != nil {
			return
		}
		ingestRes, err := s.store.IngestOutboxBatch(ctx, rc.machineID, rc.runnerInstanceID, batch)
		if err != nil {
			log.Printf("hub: ingest outbox batch for attempt %s (%s) rejected: %v", batch.AttemptID, rc.machineID, err)
			return
		}
		if ingestRes.ProjectRegistryChanged {
			_ = s.refreshEffectiveRegistry(context.WithoutCancel(ctx))
		}
		if len(ingestRes.Events) > 0 {
			s.broker.Broadcast(ingestRes.Events...)
		}
		_ = rc.sendJSON(protocol.HubOutboxAckFrame{
			Type:           protocol.RunnerMsgOutboxAck,
			AttemptID:      batch.AttemptID,
			AckedOutboxSeq: ingestRes.AckedOutboxSeq,
			AcceptedMode:   ingestRes.AcceptedMode,
		})
		if ingestRes.AcceptedMode == protocol.OutboxModeActive {
			if ingestRes.Hebi8InboxAckedBusSeq > 0 && s.bus != nil && s.bus.Enabled() {
				s.scheduleHebi8BusInboxCursorAdvance(ingestRes.Hebi8InboxAckedBusSeq)
			}
			if s.bus != nil {
				if ingestRes.EnteredRunning {
					s.bus.confirmSessionPresenceReminded(batch.AttemptID)
				} else if ingestRes.TerminalAttemptID != "" {
					s.bus.discardStagedPresenceReminder(ingestRes.TerminalAttemptID)
				}
			}
			if len(ingestRes.Events) > 0 {
				s.notifyChildTaskProgressAsync(ingestRes.Events)
			}
		} else if ingestRes.ExpiredDuringIngest {
			// Wave 3C-1: Frame receipt detected lease expiry inside IngestOutboxBatch.
			// Even though frames routed to late_history, the expiry transition itself MUST
			// clean staged reminders, notify child progress, and sync mailbox presence via post-ingest hooks!
			if s.bus != nil && ingestRes.TerminalAttemptID != "" {
				s.bus.discardStagedPresenceReminder(ingestRes.TerminalAttemptID)
			}
			if len(ingestRes.Events) > 0 {
				s.notifyChildTaskProgressAsync(ingestRes.Events)
			}
		}
		if ingestRes.FinalizedExpired {
			s.triggerDeferredOrchestrationRecoveryAsync()
		}

		// B10: If an active attempt sending outbox frames has persisted cancel_requested=1, re-send cancel.
		if ingestRes.CancelRequested {
			_ = rc.sendJSON(protocol.AttemptCancelFrame{
				Type:       protocol.RunnerMsgAttemptCancel,
				AttemptID:  batch.AttemptID,
				LeaseToken: batch.LeaseToken,
			})
		}

		// Settle bus mirrors & cross-session bus receipts for inputs confirmed injected into the attempt.
		if len(ingestRes.InjectedHumanInputIDs) > 0 && ingestRes.TaskID != "" {
			for _, inpID := range ingestRes.InjectedHumanInputIDs {
				s.ackPendingInputMirrorAsync(ingestRes.TaskID, inpID)
			}
		}
		if len(ingestRes.InjectedBusReceipts) > 0 && ingestRes.TaskID != "" {
			s.settleInjectedBusReceipts(ctx, ingestRes.TaskID, ingestRes.InjectedBusReceipts)
		}

		// Decoupled Ryugi registration for any delivery carrying .ryugi/artifacts/
		for _, dlvNotice := range ingestRes.PublishedDeliveries {
			if len(dlvNotice.RyugiArtifacts) > 0 {
				dlvID := dlvNotice.DeliveryID
				s.startBG(func() {
					regCtx, cancelReg := context.WithTimeout(context.Background(), 30*time.Second)
					defer cancelReg()
					_, _ = s.ryugi.RegisterDelivery(regCtx, dlvID)
				})
			}
		}

		if len(ingestRes.EscalatedReviewGateWorkers) > 0 {
			for _, wid := range ingestRes.EscalatedReviewGateWorkers {
				s.idleCloseSettledReviewGateHelpersForTask(ctx, wid)
			}
			if ingestRes.TaskID != "" && !slices.Contains(ingestRes.EscalatedReviewGateWorkers, ingestRes.TaskID) {
				s.idleCloseTaskAgentSessions(ctx, ingestRes.TaskID)
			}
		}

		// Normal attempt finished: pop queued inputs FIRST (B9) off the WS read loop so remote
		// pre-dispatch RPCs (e.g. inspect_dir) never deadlock, then sync mailbox presence if idle.
		if ingestRes.TaskID != "" {
			if ingestRes.AutoConsumeQueue {
				taskID, steerID, termAttID := ingestRes.TaskID, ingestRes.SteerInputID, ingestRes.TerminalAttemptID
				if !s.startBG(func() {
					if !s.enterWrite() {
						return
					}
					defer s.writeGate.RUnlock()
					bgCtx, bgCancel := context.WithTimeout(s.lifeCtx, 20*time.Second)
					defer bgCancel()
					if !s.consumeAndDispatchNextPendingInput(bgCtx, taskID, steerID) && termAttID != "" {
						s.syncBusTaskPresenceFromStore(bgCtx, taskID)
					}
				}) && termAttID != "" {
					s.syncBusTaskPresenceFromStore(ctx, taskID)
				}
			} else if ingestRes.TerminalAttemptID != "" {
				s.syncBusTaskPresenceFromStore(ctx, ingestRes.TaskID)
			}
		}

	case protocol.RunnerMsgAgentsReport:
		var rep protocol.RunnerAgentsReportFrame
		if err := json.Unmarshal(data, &rep); err != nil {
			return
		}
		// Reject stale agent reports produced against an older effective Hub config revision
		// (covering _global defaults, machine-local overrides, and role-change rev bumps).
		if curRev, revErr := s.store.GetEffectiveAgentConfigRev(ctx, rc.machineID); revErr == nil && curRev > 0 && rep.ConfigRev < curRev {
			return
		}
		ready := make([]protocol.Adapter, 0, len(rep.Agents))
		for _, p := range rep.Agents {
			if p.State == protocol.AgentStateReady && p.Enabled {
				ready = append(ready, p.Adapter)
			}
		}
		rc.setAdapters(ready)
		if ev, err := s.store.SaveMachineAgentProbes(ctx, rc.machineID, rep.Agents, nil); err == nil && ev != nil {
			s.broker.Broadcast(*ev)
		}

	case protocol.RunnerMsgQuotasReport:
		var rep protocol.RunnerQuotasReportFrame
		if err := json.Unmarshal(data, &rep); err != nil {
			return
		}
		if _, ev, err := s.store.SaveMachineAgentQuotas(ctx, rc.machineID, rep.Quotas); err == nil && ev != nil {
			s.broker.Broadcast(*ev)
		}

	case protocol.RunnerMsgSessionTitle:
		var rep protocol.RunnerSessionTitleFrame
		if err := json.Unmarshal(data, &rep); err != nil {
			return
		}
		if _, changed, ev, err := s.store.ApplyAgentSessionTitle(ctx, store.AgentSessionTitleParams{
			MachineID:         rc.machineID,
			TaskID:            rep.TaskID,
			Adapter:           rep.Adapter,
			WBSessionID:       rep.WBSessionID,
			ProviderSessionID: rep.ProviderSessionID,
			Title:             rep.Title,
			ObservedAt:        rep.ObservedAt,
		}); err == nil && changed && ev != nil {
			s.broker.Broadcast(*ev)
		}

	case protocol.RunnerMsgAgentAuthUpdate:
		var upd protocol.RunnerAgentAuthUpdateFrame
		if err := json.Unmarshal(data, &upd); err != nil {
			return
		}
		s.handleRunnerAgentAuthUpdate(ctx, rc.machineID, upd)

	case protocol.RunnerMsgRPCResult:
		var rpcRes protocol.RunnerRPCResultFrame
		if err := json.Unmarshal(data, &rpcRes); err != nil {
			return
		}
		rc.resolveRPC(rpcRes)
	}
}

func writeRunnerRawJSON(ctx context.Context, conn *websocket.Conn, v any) error {
	wctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return conn.Write(wctx, websocket.MessageText, data)
}
