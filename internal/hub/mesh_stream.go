package hub

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"github.com/go-chi/chi/v5"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

const (
	meshPendingJoinTimeout = 15 * time.Second
	meshSpliceBufferSize   = 32 << 10
)

type pendingMeshState int

const (
	pendingWaiting pendingMeshState = iota
	pendingJoined
	pendingTaken
	pendingAborted
)

type pendingMeshStream struct {
	streamID        string
	joinToken       string
	callerMachineID string
	targetMachineID string
	kind            protocol.MeshStreamKind
	expiresAt       time.Time

	mu         sync.Mutex
	state      pendingMeshState
	joinedConn *websocket.Conn
	ready      chan struct{}
	closeOnce  sync.Once
}

func (p *pendingMeshStream) closeReady() {
	p.closeOnce.Do(func() {
		close(p.ready)
	})
}

// deliverRunnerConn pairs conn with the waiting caller or closes conn immediately if aborted/already joined.
func (p *pendingMeshStream) deliverRunnerConn(conn *websocket.Conn) bool {
	p.mu.Lock()
	if p.state != pendingWaiting {
		p.mu.Unlock()
		_ = conn.CloseNow()
		return false
	}
	p.state = pendingJoined
	p.joinedConn = conn
	p.mu.Unlock()
	p.closeReady()
	return true
}

// abort marks the pending entry aborted and immediately closes any arrived Runner WS connection
// unless the dialer has already taken ownership via takeConn.
func (p *pendingMeshStream) abort() {
	p.mu.Lock()
	if p.state == pendingTaken || p.state == pendingAborted {
		p.mu.Unlock()
		return
	}
	p.state = pendingAborted
	conn := p.joinedConn
	p.joinedConn = nil
	p.mu.Unlock()
	p.closeReady()
	if conn != nil {
		_ = conn.CloseNow()
	}
}

func (p *pendingMeshStream) takeConn() (*websocket.Conn, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.state != pendingJoined || p.joinedConn == nil {
		return nil, false
	}
	p.state = pendingTaken
	conn := p.joinedConn
	p.joinedConn = nil
	return conn, true
}

type meshPendingRegistry struct {
	mu      sync.Mutex
	entries map[string]*pendingMeshStream
}

func newMeshPendingRegistry() *meshPendingRegistry {
	return &meshPendingRegistry{
		entries: map[string]*pendingMeshStream{},
	}
}

func (r *meshPendingRegistry) register(p *pendingMeshStream) {
	now := time.Now()
	var expired []*pendingMeshStream
	r.mu.Lock()
	for id, e := range r.entries {
		if now.After(e.expiresAt) {
			expired = append(expired, e)
			delete(r.entries, id)
		}
	}
	r.entries[p.streamID] = p
	r.mu.Unlock()
	for _, e := range expired {
		e.abort()
	}
}

func (r *meshPendingRegistry) remove(streamID string) {
	r.mu.Lock()
	delete(r.entries, streamID)
	r.mu.Unlock()
}

// claim atomically verifies the single-use joinToken and burns the pending entry.
func (r *meshPendingRegistry) claim(streamID, joinToken string) (*pendingMeshStream, bool) {
	now := time.Now()
	r.mu.Lock()
	e, ok := r.entries[streamID]
	if !ok {
		r.mu.Unlock()
		return nil, false
	}
	if now.After(e.expiresAt) {
		delete(r.entries, streamID)
		r.mu.Unlock()
		e.abort()
		return nil, false
	}
	if subtle.ConstantTimeCompare([]byte(e.joinToken), []byte(joinToken)) != 1 {
		r.mu.Unlock()
		return nil, false
	}
	delete(r.entries, streamID)
	r.mu.Unlock()
	return e, true
}

func generateMeshIDAndToken() (streamID, joinToken string, err error) {
	var idBytes [16]byte
	if _, err := rand.Read(idBytes[:]); err != nil {
		return "", "", err
	}
	var tokBytes [32]byte
	if _, err := rand.Read(tokBytes[:]); err != nil {
		return "", "", err
	}
	return hex.EncodeToString(idBytes[:]), base64.RawURLEncoding.EncodeToString(tokBytes[:]), nil
}

// meshTouchWriter wraps an io.Writer and throttles TouchMachine calls on non-empty writes.
type meshTouchWriter struct {
	w         io.Writer
	interval  int64 // nanoseconds
	lastTouch *atomic.Int64
	touch     func() bool
	onExpired func()
}

func (m *meshTouchWriter) Write(p []byte) (int, error) {
	n, err := m.w.Write(p)
	if n > 0 && m.touch != nil {
		now := time.Now().UnixNano()
		last := m.lastTouch.Load()
		if now-last >= m.interval && m.lastTouch.CompareAndSwap(last, now) {
			if !m.touch() {
				if m.onExpired != nil {
					m.onExpired()
				}
				return n, io.ErrClosedPipe
			}
		}
	}
	return n, err
}

func (s *Server) handleMeshStatus(w http.ResponseWriter, r *http.Request) {
	caller, status, code, msg := s.authenticateMeshCaller(r)
	if status != http.StatusOK {
		writeAPIError(w, status, code, msg)
		return
	}
	role := protocol.MachineRoleFull
	armed := true
	var expiresAtMs int64
	if caller.machineID != "" {
		var err error
		role, err = s.lookupMachineRole(r.Context(), caller.machineID)
		if err != nil {
			if errors.Is(err, errMeshMachineUnknown) {
				writeAPIError(w, http.StatusForbidden, "ERR_WORKER_RESTRICTED", "unknown machine identity")
				return
			}
			writeAPIError(w, http.StatusServiceUnavailable, "ERR_ROLE_CHECK_FAILED", "failed to verify machine role")
			return
		}
		if role == protocol.MachineRoleWorker {
			armed, expiresAtMs = s.meshGate.MachineArmStatus(caller.machineID)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"machineId":   caller.machineID,
		"role":        role,
		"armed":       armed,
		"expiresAtMs": expiresAtMs,
	})
}

func (s *Server) handleMeshDial(w http.ResponseWriter, r *http.Request) {
	// 1. Authenticate caller (ock_ / dev / loopback OR ork_ runner token) and reject browser Origin BEFORE upgrade.
	caller, status, code, msg := s.authenticateMeshCaller(r)
	if status != http.StatusOK {
		writeAPIError(w, status, code, msg)
		return
	}

	// 2. Decode MeshDialSpec from header (or fallback query param) BEFORE upgrade.
	encodedSpec := strings.TrimSpace(r.Header.Get(protocol.MeshSpecHeader))
	if encodedSpec == "" {
		encodedSpec = strings.TrimSpace(r.URL.Query().Get("spec"))
	}
	spec, err := protocol.DecodeMeshSpecHeader(encodedSpec)
	if err != nil {
		errStatus := http.StatusBadRequest
		if errors.Is(err, protocol.ErrMeshSpecTooLarge) {
			errStatus = http.StatusRequestEntityTooLarge
		}
		writeAPIError(w, errStatus, "ERR_INVALID_MESH_SPEC", err.Error())
		return
	}

	// 3. Fail-closed role & temporary elevation gate for worker callers BEFORE upgrade.
	callerIsWorker := false
	if caller.machineID != "" {
		role, err := s.lookupMachineRole(r.Context(), caller.machineID)
		if err != nil {
			if errors.Is(err, errMeshMachineUnknown) {
				writeAPIError(w, http.StatusForbidden, "ERR_WORKER_RESTRICTED", "unknown machine identity")
				return
			}
			writeAPIError(w, http.StatusServiceUnavailable, "ERR_ROLE_CHECK_FAILED", "failed to verify machine role")
			return
		}
		if role == protocol.MachineRoleWorker {
			callerIsWorker = true
			if armed, _ := s.meshGate.TouchMachine(caller.machineID); !armed {
				writeAPIError(w, http.StatusForbidden, "ERR_ELEVATION_REQUIRED", "worker node requires an active elevation lease to dial mesh streams")
				return
			}
		}
	}

	// 4. Resolve target machine (exact ID or unambiguous alias/name/hostname) & online status.
	targetID, status, code, msg := s.resolveMeshTargetMachine(r.Context(), spec.Target)
	if status != http.StatusOK {
		writeAPIError(w, status, code, msg)
		return
	}

	// 5. Register single-use join token and stream cancel hook BEFORE CallRPC so removal/demotion mid-handshake aborts immediately.
	streamID, joinToken, err := generateMeshIDAndToken()
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "ERR_STREAM_ID", "failed to generate mesh stream credentials")
		return
	}
	pending := &pendingMeshStream{
		streamID:        streamID,
		joinToken:       joinToken,
		callerMachineID: caller.machineID,
		targetMachineID: targetID,
		kind:            spec.Kind,
		expiresAt:       time.Now().Add(meshPendingJoinTimeout),
		ready:           make(chan struct{}),
	}
	s.meshPending.register(pending)
	defer func() {
		s.meshPending.remove(streamID)
		pending.abort()
	}()

	streamCtx, streamCancel := context.WithCancel(s.lifeCtx)
	defer streamCancel()

	unregister := s.meshGate.RegisterStream(caller.machineID, targetID, streamID, streamCancel)
	defer unregister()

	stopPendingWatcher := context.AfterFunc(streamCtx, func() {
		pending.abort()
	})
	defer stopPendingWatcher()

	rpcPayload := protocol.MeshOpenStreamRPC{
		StreamID:  streamID,
		JoinToken: joinToken,
		Kind:      spec.Kind,
		Spec:      spec,
	}
	rawArgs, err := json.Marshal(rpcPayload)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "ERR_INVALID_MESH_SPEC", err.Error())
		return
	}
	var rpcArgs map[string]any
	_ = json.Unmarshal(rawArgs, &rpcArgs)

	res, err := s.runners.CallRPC(streamCtx, targetID, protocol.RPCMeshOpenStream, rpcArgs, 10*time.Second)
	if err != nil {
		writeAPIError(w, http.StatusBadGateway, "ERR_RUNNER_RPC", err.Error())
		return
	}
	if !res.OK {
		errMsg := strings.TrimSpace(res.Error)
		if errMsg == "" {
			errMsg = "target runner rejected mesh stream"
		}
		writeAPIError(w, http.StatusBadGateway, "ERR_MESH_REJECTED", errMsg)
		return
	}

	// 6. Upgrade caller WebSocket only after all auth/role/target/RPC checks succeed.
	callerConn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		InsecureSkipVerify: true,
	})
	if err != nil {
		return
	}
	callerConn.SetReadLimit(-1)
	defer callerConn.CloseNow()

	// 7. Wait for target Runner to open its dedicated join WebSocket.
	waitCtx, cancelWait := context.WithTimeout(r.Context(), meshPendingJoinTimeout)
	select {
	case <-pending.ready:
	case <-waitCtx.Done():
		cancelWait()
		_ = callerConn.Close(websocket.StatusGoingAway, "target runner failed to join mesh stream")
		return
	case <-streamCtx.Done():
		cancelWait()
		_ = callerConn.Close(websocket.StatusGoingAway, "mesh stream cancelled")
		return
	}
	cancelWait()

	runnerConn, ok := pending.takeConn()
	if !ok {
		_ = callerConn.Close(websocket.StatusGoingAway, "target runner join aborted")
		return
	}
	defer runnerConn.CloseNow()

	// Immediately tear down both WebSockets when streamCancel fires (disarm / demotion / TTL expiry / removal / shutdown).
	stopCloseWatcher := context.AfterFunc(streamCtx, func() {
		_ = callerConn.CloseNow()
		_ = runnerConn.CloseNow()
	})
	defer stopCloseWatcher()

	// Re-check caller role/elevation and target validity right before splicing in case disarm, demotion, or removal happened during handshake.
	if streamCtx.Err() != nil {
		return
	}
	if caller.machineID != "" {
		role, err := s.lookupMachineRole(streamCtx, caller.machineID)
		if err != nil {
			streamCancel()
			return
		}
		if role == protocol.MachineRoleWorker {
			callerIsWorker = true
			if armed, _ := s.meshGate.TouchMachine(caller.machineID); !armed {
				streamCancel()
				return
			}
		}
	}
	if _, err := s.lookupMachineRole(streamCtx, targetID); err != nil {
		streamCancel()
		return
	}

	// 9. Splice binary frames bidirectionally with throttled idle-TTL refresh on active traffic.
	callerNC := websocket.NetConn(streamCtx, callerConn, websocket.MessageBinary)
	runnerNC := websocket.NetConn(streamCtx, runnerConn, websocket.MessageBinary)

	var runnerDst io.Writer = runnerNC
	var callerDst io.Writer = callerNC
	if callerIsWorker {
		var lastTouch atomic.Int64
		lastTouch.Store(time.Now().UnixNano())
		iv := s.meshGate.touchInterval(caller.machineID).Nanoseconds()
		touchFn := func() bool {
			armed, _ := s.meshGate.TouchMachine(caller.machineID)
			return armed
		}
		runnerDst = &meshTouchWriter{
			w:         runnerNC,
			interval:  iv,
			lastTouch: &lastTouch,
			touch:     touchFn,
			onExpired: streamCancel,
		}
		callerDst = &meshTouchWriter{
			w:         callerNC,
			interval:  iv,
			lastTouch: &lastTouch,
			touch:     touchFn,
			onExpired: streamCancel,
		}
	}

	done := make(chan struct{}, 2)
	go func() {
		buf := make([]byte, meshSpliceBufferSize)
		_, _ = io.CopyBuffer(runnerDst, callerNC, buf)
		done <- struct{}{}
	}()
	go func() {
		buf := make([]byte, meshSpliceBufferSize)
		_, _ = io.CopyBuffer(callerDst, runnerNC, buf)
		done <- struct{}{}
	}()

	<-done
	streamCancel()
	_ = callerConn.CloseNow()
	_ = runnerConn.CloseNow()
	<-done
}

func (s *Server) handleMeshJoin(w http.ResponseWriter, r *http.Request) {
	if strings.TrimSpace(r.Header.Get("Origin")) != "" || strings.EqualFold(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site")), "cross-site") {
		writeAPIError(w, http.StatusForbidden, "ERR_ORIGIN_FORBIDDEN", "browser Origin header is forbidden on mesh endpoints")
		return
	}
	streamID := strings.TrimSpace(chi.URLParam(r, "streamId"))
	joinToken := extractBearerToken(r.Header.Get("Authorization"))
	if streamID == "" || joinToken == "" {
		writeAPIError(w, http.StatusUnauthorized, "ERR_UNAUTHORIZED", "missing streamId or join token")
		return
	}
	pending, ok := s.meshPending.claim(streamID, joinToken)
	if !ok {
		writeAPIError(w, http.StatusForbidden, "ERR_INVALID_STREAM_TOKEN", "invalid or expired mesh stream join token")
		return
	}

	runnerConn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		InsecureSkipVerify: true,
	})
	if err != nil {
		pending.abort()
		return
	}
	runnerConn.SetReadLimit(-1)
	pending.deliverRunnerConn(runnerConn)
}
