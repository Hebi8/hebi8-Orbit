package speech

import (
	"context"
	"errors"
	"sync"
)

// ErrManagerClosed is returned when starting a stream on a closed Manager.
var ErrManagerClosed = errors.New("speech manager is closed")

type managedSession struct {
	id            string
	gen           uint64
	startCtx      context.Context
	startCancel   context.CancelFunc
	done          chan struct{}
	session       LiveSession
	pendingStop   bool
	pendingCancel bool
}

// Manager strictly serializes live microphone sessions across generations in-process.
// At most one microphone stream is ever active at a time, and Stop/Cancel calls arriving
// during asynchronous startup are preserved and applied as soon as startup settles.
type Manager struct {
	mu      sync.Mutex
	starter StreamStarter
	gen     uint64
	active  *managedSession
	closed  bool
}

// NewManager creates a Manager backed by the platform StartLiveStream implementation.
func NewManager() *Manager {
	return NewManagerWithStarter(StartLiveStream)
}

// NewManagerWithStarter creates a Manager using a custom StreamStarter (primarily for tests).
func NewManagerWithStarter(starter StreamStarter) *Manager {
	if starter == nil {
		starter = StartLiveStream
	}
	return &Manager{starter: starter}
}

// SessionHandle represents a synchronously registered generation on a Manager.
// Stop/Cancel calls on Manager matching its sessionID are guaranteed to match
// as soon as Begin returns, before Run executes hardware startup.
type SessionHandle struct {
	mgr         *Manager
	ms          *managedSession
	prev        *managedSession
	ctx         context.Context
	opts        StreamOptions
	onEvent     func(StreamEvent)
	runOnce     sync.Once
}

// Begin synchronously registers sessionID as the active generation (cancelling any prior
// generation) and returns a SessionHandle whose Run() executes the session lifecycle.
func (m *Manager) Begin(ctx context.Context, sessionID string, opts StreamOptions, onEvent func(StreamEvent)) (*SessionHandle, error) {
	startCtx, startCancel := context.WithCancel(ctx)

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		startCancel()
		return nil, ErrManagerClosed
	}
	m.gen++
	ms := &managedSession{
		id:          sessionID,
		gen:         m.gen,
		startCtx:    startCtx,
		startCancel: startCancel,
		done:        make(chan struct{}),
	}
	prev := m.active
	m.active = ms
	if prev != nil {
		prev.pendingCancel = true
		prev.startCancel()
		if prev.session != nil {
			prev.session.Cancel()
		}
	}
	m.mu.Unlock()

	return &SessionHandle{
		mgr:     m,
		ms:      ms,
		prev:    prev,
		ctx:     ctx,
		opts:    opts,
		onEvent: onEvent,
	}, nil
}

// Run starts a serialized live microphone session for sessionID, forwards structured events
// to onEvent, and blocks until the session terminates and all resources are released.
// Starting a new session cancels and waits for any prior generation to finish teardown first.
func (m *Manager) Run(ctx context.Context, sessionID string, opts StreamOptions, onEvent func(StreamEvent)) error {
	h, err := m.Begin(ctx, sessionID, opts, onEvent)
	if err != nil {
		return err
	}
	return h.Run()
}

// Run executes the registered generation lifecycle until teardown completes.
func (h *SessionHandle) Run() error {
	var runErr error
	h.runOnce.Do(func() {
		runErr = h.run()
	})
	return runErr
}

func (h *SessionHandle) run() error {
	m := h.mgr
	ms := h.ms
	prev := h.prev
	ctx := h.ctx
	opts := h.opts
	onEvent := h.onEvent

	var (
		emitMu    sync.Mutex
		endedSent bool
	)
	emit := func(ev StreamEvent) {
		if onEvent == nil {
			return
		}
		emitMu.Lock()
		defer emitMu.Unlock()
		if endedSent {
			return
		}
		if ev.Type == "ended" {
			endedSent = true
		}
		onEvent(ev)
	}
	emitEnded := func() {
		emit(StreamEvent{Type: "ended"})
	}

	defer func() {
		ms.startCancel()
		m.mu.Lock()
		if m.active == ms {
			m.active = nil
		}
		m.mu.Unlock()
		emitEnded()
		close(ms.done)
	}()

	// Wait strictly for any previous generation to complete hardware teardown before opening the mic.
	if prev != nil {
		<-prev.done
	}

	// Check if Stop, Cancel, Close, or a newer generation already superseded this session while waiting.
	m.mu.Lock()
	superseded := m.closed || m.active != ms || ms.pendingCancel || ms.pendingStop
	wasCancelled := m.closed || m.active != ms || ms.pendingCancel
	m.mu.Unlock()
	if superseded || ctx.Err() != nil {
		if wasCancelled && ctx.Err() != nil {
			return ctx.Err()
		}
		return nil
	}

	sess, err := m.starter(ms.startCtx, opts, emit)
	if err != nil {
		m.mu.Lock()
		cancelled := ms.pendingCancel || m.closed || m.active != ms
		m.mu.Unlock()
		if !cancelled && !errors.Is(err, context.Canceled) {
			emit(StreamEvent{
				Type:    "error",
				Code:    ErrorCode(err),
				Message: err.Error(),
			})
		}
		return err
	}

	// Attach session and immediately honor any Stop/Cancel received while starter() was running.
	m.mu.Lock()
	ms.session = sess
	shouldCancel := ms.pendingCancel || m.closed || m.active != ms
	shouldStop := !shouldCancel && ms.pendingStop
	m.mu.Unlock()

	if shouldCancel {
		sess.Cancel()
	} else if shouldStop {
		sess.Stop()
	}

	// Bridge external ctx cancellation if starter did not already observe startCtx.
	// Wait for the watcher goroutine to exit before returning so defer ms.startCancel()
	// can never race with a completed graceful Stop() and spuriously invoke sess.Cancel().
	watchStop := make(chan struct{})
	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		select {
		case <-ms.startCtx.Done():
			select {
			case <-watchStop:
				return
			default:
			}
			sess.Cancel()
		case <-watchStop:
		}
	}()

	<-sess.Done()
	close(watchStop)
	<-watchDone
	return nil
}

// Stop gracefully stops the active session matching sessionID (or any active session if sessionID is empty).
// Returns true if an active session matched.
func (m *Manager) Stop(sessionID string) bool {
	m.mu.Lock()
	ms := m.active
	if ms == nil || (sessionID != "" && ms.id != sessionID) {
		m.mu.Unlock()
		return false
	}
	ms.pendingStop = true
	sess := ms.session
	m.mu.Unlock()

	if sess != nil {
		sess.Stop()
	}
	return true
}

// Cancel immediately aborts the active session matching sessionID (or any active session if sessionID is empty).
// Returns true if an active session matched.
func (m *Manager) Cancel(sessionID string) bool {
	m.mu.Lock()
	ms := m.active
	if ms == nil || (sessionID != "" && ms.id != sessionID) {
		m.mu.Unlock()
		return false
	}
	ms.pendingCancel = true
	ms.startCancel()
	sess := ms.session
	m.mu.Unlock()

	if sess != nil {
		sess.Cancel()
	}
	return true
}

// CancelActive immediately aborts whichever session is currently active or starting.
func (m *Manager) CancelActive() bool {
	return m.Cancel("")
}

// ActiveSessionID returns the currently active session ID, or "" if idle.
func (m *Manager) ActiveSessionID() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.active == nil {
		return ""
	}
	return m.active.id
}

// Close rejects future sessions, cancels any active session, and waits for its teardown to complete.
func (m *Manager) Close() {
	m.mu.Lock()
	m.closed = true
	ms := m.active
	var sess LiveSession
	if ms != nil {
		ms.pendingCancel = true
		ms.startCancel()
		sess = ms.session
	}
	m.mu.Unlock()

	if sess != nil {
		sess.Cancel()
	}
	if ms != nil {
		<-ms.done
	}
}
