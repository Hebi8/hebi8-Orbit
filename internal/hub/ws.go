package hub

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

const (
	wsPageSize           = 50
	maxWatchedAttempts   = 64
	clientWSMaxReadBytes = 64 << 10
)

var (
	errWSRevoked      = errors.New("client websocket revoked")
	wsPingInterval       = 25 * time.Second
	wsPingTimeout        = 10 * time.Second
	wsPingMaxFailures    = 2
	wsWriteBarrierTimeout = 350 * time.Millisecond
	wsRevokeCloseTimeout  = 3 * time.Second
)

type brokerSub struct {
	ch       chan struct{}
	watched  map[string]struct{}
	watchGen uint64
}

// EventBroker is a pure signal-wake fan-out hub backed by SQLite's monotonic events table.
// Each subscriber receives a coalescing capacity-1 wakeup signal; actual events are always
// read sequentially from SQLite in strict ascending seq order, eliminating dropped frames,
// out-of-order concurrent commit skips, and page truncation.
type EventBroker struct {
	mu          sync.RWMutex
	subs        map[*brokerSub]struct{}
	attemptSubs map[string]map[*brokerSub]struct{}
	latestSeq   atomic.Int64
}

func NewEventBroker() *EventBroker {
	return &EventBroker{
		subs:        map[*brokerSub]struct{}{},
		attemptSubs: map[string]map[*brokerSub]struct{}{},
	}
}

// AdvanceSeq monotonically advances the broker's in-memory high-water event sequence.
func (b *EventBroker) AdvanceSeq(seq int64) {
	if b == nil || seq <= 0 {
		return
	}
	for {
		cur := b.latestSeq.Load()
		if seq <= cur {
			return
		}
		if b.latestSeq.CompareAndSwap(cur, seq) {
			return
		}
	}
}

// LatestSeq returns the highest event sequence observed in memory by the broker.
func (b *EventBroker) LatestSeq() int64 {
	if b == nil {
		return 0
	}
	return b.latestSeq.Load()
}

func (b *EventBroker) Subscribe() (<-chan struct{}, func()) {
	_, ch, unsub := b.subscribeClient()
	return ch, unsub
}

func (b *EventBroker) subscribeClient() (*brokerSub, <-chan struct{}, func()) {
	sub := &brokerSub{
		ch:      make(chan struct{}, 1),
		watched: map[string]struct{}{},
	}
	b.mu.Lock()
	b.subs[sub] = struct{}{}
	b.mu.Unlock()

	unsub := func() {
		b.mu.Lock()
		if _, ok := b.subs[sub]; ok {
			for aid := range sub.watched {
				if watchers := b.attemptSubs[aid]; watchers != nil {
					delete(watchers, sub)
					if len(watchers) == 0 {
						delete(b.attemptSubs, aid)
					}
				}
			}
			delete(b.subs, sub)
			close(sub.ch)
		}
		b.mu.Unlock()
	}
	return sub, sub.ch, unsub
}

// SetWatchedAttempts replaces the set of attemptIds whose live raw_acp streaming events wake sub.
func (b *EventBroker) SetWatchedAttempts(sub *brokerSub, attemptIDs []string) {
	if sub == nil {
		return
	}
	next := make(map[string]struct{}, len(attemptIDs))
	for _, raw := range attemptIDs {
		id := strings.TrimSpace(raw)
		if id == "" {
			continue
		}
		if _, dup := next[id]; dup {
			continue
		}
		next[id] = struct{}{}
		if len(next) >= maxWatchedAttempts {
			break
		}
	}

	b.mu.Lock()
	if _, ok := b.subs[sub]; !ok {
		b.mu.Unlock()
		return
	}
	for oldID := range sub.watched {
		if _, keep := next[oldID]; !keep {
			if watchers := b.attemptSubs[oldID]; watchers != nil {
				delete(watchers, sub)
				if len(watchers) == 0 {
					delete(b.attemptSubs, oldID)
				}
			}
		}
	}
	for newID := range next {
		if _, existed := sub.watched[newID]; !existed {
			watchers := b.attemptSubs[newID]
			if watchers == nil {
				watchers = map[*brokerSub]struct{}{}
				b.attemptSubs[newID] = watchers
			}
			watchers[sub] = struct{}{}
		}
	}
	sub.watched = next
	sub.watchGen++
	select {
	case sub.ch <- struct{}{}:
	default:
	}
	b.mu.Unlock()
}

// WatchSnapshot returns the monotonic watch generation and a sorted snapshot of watched attemptIds.
func (b *EventBroker) WatchSnapshot(sub *brokerSub) (uint64, []string) {
	if sub == nil {
		return 0, nil
	}
	b.mu.RLock()
	defer b.mu.RUnlock()
	gen := sub.watchGen
	if len(sub.watched) == 0 {
		return gen, nil
	}
	out := make([]string, 0, len(sub.watched))
	for id := range sub.watched {
		out = append(out, id)
	}
	sort.Strings(out)
	return gen, out
}

// WatchedAttempts returns a sorted snapshot of attemptIds currently watched by sub.
func (b *EventBroker) WatchedAttempts(sub *brokerSub) []string {
	_, out := b.WatchSnapshot(sub)
	return out
}

// AttemptWatcherCount reports how many connected clients are currently watching attemptID.
func (b *EventBroker) AttemptWatcherCount(attemptID string) int {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return len(b.attemptSubs[attemptID])
}

// Notify wakes all connected WebSocket clients to read newly committed SQLite events.
func (b *EventBroker) Notify() {
	b.mu.RLock()
	defer b.mu.RUnlock()
	for sub := range b.subs {
		select {
		case sub.ch <- struct{}{}:
		default:
			// Signal already pending; coalesced cleanly without losing any DB event
		}
	}
}

func isWatchableRawACPEvent(ev protocol.EventRecord) bool {
	if ev.Visibility != protocol.VisibilityRawACP || ev.AttemptID == "" {
		return false
	}
	switch ev.Kind {
	case protocol.EventACPMessageBatch,
		protocol.EventACPThoughtBatch,
		protocol.EventACPToolCall,
		protocol.EventACPToolCallUpdate,
		protocol.EventACPUsage,
		protocol.EventACPCommandsUpdate:
		return true
	default:
		return false
	}
}

func isBusSayEditEvent(ev protocol.EventRecord) bool {
	if ev.Kind != protocol.EventACPMessageBatch || ev.Payload == nil {
		return false
	}
	src, _ := ev.Payload["source"].(string)
	editOf, _ := ev.Payload["editOf"].(string)
	return strings.TrimSpace(src) == "bus_say" && strings.TrimSpace(editOf) != ""
}

// Broadcast notifies connected subscribers when any non-raw event (or live acp.usage / acp.commands_update /
// bus_say editOf revision) was committed, and selectively wakes clients watching a specific attemptId
// when raw_acp streaming events arrive.
func (b *EventBroker) Broadcast(events ...protocol.EventRecord) {
	for _, ev := range events {
		b.AdvanceSeq(ev.Seq)
	}
	var watchedAttemptIDs map[string]struct{}
	for _, ev := range events {
		if ev.Visibility != protocol.VisibilityRawACP ||
			ev.Kind == protocol.EventACPUsage ||
			ev.Kind == protocol.EventACPCommandsUpdate ||
			isBusSayEditEvent(ev) {
			b.Notify()
			return
		}
		if isWatchableRawACPEvent(ev) {
			if watchedAttemptIDs == nil {
				watchedAttemptIDs = map[string]struct{}{}
			}
			watchedAttemptIDs[ev.AttemptID] = struct{}{}
		}
	}
	if len(watchedAttemptIDs) == 0 {
		return
	}
	b.mu.RLock()
	defer b.mu.RUnlock()
	for aid := range watchedAttemptIDs {
		for sub := range b.attemptSubs[aid] {
			select {
			case sub.ch <- struct{}{}:
			default:
			}
		}
	}
}

// projectWSEvent converts raw acp.usage / acp.commands_update records into lightweight non-raw notifications for client WS.
func projectWSEvent(ev protocol.EventRecord) protocol.EventRecord {
	switch ev.Kind {
	case protocol.EventACPUsage:
		slim := make(map[string]any, 2)
		if v, ok := ev.Payload["used"]; ok {
			slim["used"] = v
		}
		if v, ok := ev.Payload["size"]; ok {
			slim["size"] = v
		}
		ev.Visibility = protocol.VisibilityTimeline
		ev.Payload = slim
		return ev
	case protocol.EventACPCommandsUpdate:
		ev.Visibility = protocol.VisibilityTimeline
		ev.Payload = map[string]any{}
		return ev
	default:
		return ev
	}
}

type clientWSConn struct {
	conn          *websocket.Conn
	cancel        context.CancelFunc
	writeMu       sync.Mutex
	writeCtx      context.Context
	writeCancel   context.CancelFunc
	clientTokenID string
	revoked       atomic.Bool
	ephemeralCh   chan protocol.WSServerMessage
}

func (c *clientWSConn) writeData(msg any, insideHook func()) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if c.revoked.Load() {
		return errWSRevoked
	}
	if insideHook != nil {
		insideHook()
	}
	if c.revoked.Load() {
		return errWSRevoked
	}
	return writeWSJSON(c.writeCtx, c.conn, msg)
}

// SetWSBeforeReplayWriteHook installs a deterministic synchronization hook invoked right before
// each replay page is passed to writeData (used by tests to verify zero post-revoke writes).
func (s *Server) SetWSBeforeReplayWriteHook(fn func()) {
	s.clientWSMu.Lock()
	s.wsBeforeReplayWriteHook = fn
	s.clientWSMu.Unlock()
}

func (s *Server) getWSBeforeReplayWriteHook() func() {
	s.clientWSMu.Lock()
	fn := s.wsBeforeReplayWriteHook
	s.clientWSMu.Unlock()
	return fn
}

// SetWSInsideWriteHook installs a deterministic test hook invoked while clientWSConn.writeMu is held
// inside writeData, used to verify concurrent revokes wait for the same write barrier.
func (s *Server) SetWSInsideWriteHook(fn func()) {
	s.clientWSMu.Lock()
	s.wsInsideWriteHook = fn
	s.clientWSMu.Unlock()
}

func (s *Server) getWSInsideWriteHook() func() {
	s.clientWSMu.Lock()
	fn := s.wsInsideWriteHook
	s.clientWSMu.Unlock()
	return fn
}

func (s *Server) registerClientWS(ctx context.Context, c *clientWSConn) bool {
	s.clientWSMu.Lock()
	if s.clientWSConns == nil {
		s.clientWSConns = map[*clientWSConn]struct{}{}
	}
	s.clientWSConns[c] = struct{}{}
	s.clientWSMu.Unlock()

	if c.clientTokenID != "" {
		active, err := s.store.IsClientTokenActive(ctx, c.clientTokenID)
		if err != nil || !active {
			s.unregisterClientWS(c)
			return false
		}
	}
	return true
}

func (s *Server) unregisterClientWS(c *clientWSConn) {
	s.clientWSMu.Lock()
	delete(s.clientWSConns, c)
	s.clientWSMu.Unlock()
}

// broadcastEphemeralWS pushes a non-persistent real-time message (such as live agent_auth
// progress containing ephemeral OAuth URLs/device codes) to connected client WebSockets
// without storing it in SQLite history.
func (s *Server) broadcastEphemeralWS(msg protocol.WSServerMessage) {
	s.clientWSMu.Lock()
	targets := make([]*clientWSConn, 0, len(s.clientWSConns))
	for c := range s.clientWSConns {
		if !c.revoked.Load() && c.ephemeralCh != nil {
			targets = append(targets, c)
		}
	}
	s.clientWSMu.Unlock()

	for _, c := range targets {
		select {
		case c.ephemeralCh <- msg:
		default:
			// Drop oldest queued ephemeral frame if a slow client lags behind.
			select {
			case <-c.ephemeralCh:
			default:
			}
			select {
			case c.ephemeralCh <- msg:
			default:
			}
		}
	}
}

func (s *Server) revokeClientTokenSessions(clientTokenID string) {
	clientTokenID = strings.TrimSpace(clientTokenID)
	if clientTokenID == "" {
		return
	}
	s.revokeWSTicketsForClientToken(clientTokenID)

	for {
		s.clientWSMu.Lock()
		if waitCh, busy := s.inFlightRevokes[clientTokenID]; busy {
			s.clientWSMu.Unlock()
			<-waitCh
			continue
		}
		var targets []*clientWSConn
		for c := range s.clientWSConns {
			if c.clientTokenID == clientTokenID {
				targets = append(targets, c)
				delete(s.clientWSConns, c)
				// 1. Synchronously mark revoked and cancel query ctx under clientWSMu.
				//    Defer writeCancel until any active frame finishes flushing (bounded by
				//    wsWriteBarrierTimeout) so coder/websocket does not abort a mid-write frame
				//    with CloseNow/EOF before handleClientWS flushes 1008 Policy Violation.
				c.revoked.Store(true)
				c.cancel()
			}
		}
		if len(targets) == 0 {
			s.clientWSMu.Unlock()
			return
		}
		if s.inFlightRevokes == nil {
			s.inFlightRevokes = map[string]chan struct{}{}
		}
		doneCh := make(chan struct{})
		s.inFlightRevokes[clientTokenID] = doneCh
		s.clientWSMu.Unlock()

		// 2. Parallel synchronization barrier: wait concurrently for every in-flight writeData()
		//    to release writeMu under a single shared deadline BEFORE clearing inFlightRevokes
		//    and returning (so multiple slow tabs cannot multiply past the HTTP SLA, and
		//    concurrent revokes also wait!). For any target still holding writeMu at deadline,
		//    cancel its write context and wait for release. The handler goroutine owns writing
		//    and flushing the 1008 Policy Violation close frame before CloseNow().
		deadlineCtx, deadlineCancel := context.WithTimeout(context.Background(), wsWriteBarrierTimeout)
		var wg sync.WaitGroup
		wg.Add(len(targets))
		for _, c := range targets {
			go func(target *clientWSConn) {
				defer wg.Done()
				acquired := make(chan struct{})
				go func() {
					target.writeMu.Lock()
					target.writeMu.Unlock()
					close(acquired)
				}()
				select {
				case <-acquired:
				case <-deadlineCtx.Done():
					if target.writeCancel != nil {
						target.writeCancel()
					}
					<-acquired
				}
				if target.writeCancel != nil {
					target.writeCancel()
				}
			}(c)
		}
		wg.Wait()
		deadlineCancel()

		s.clientWSMu.Lock()
		delete(s.inFlightRevokes, clientTokenID)
		s.clientWSMu.Unlock()
		close(doneCh)
	}
}

func closeRevokedClientWS(conn *websocket.Conn) {
	done := make(chan struct{})
	go func() {
		_ = conn.Close(websocket.StatusPolicyViolation, "client token revoked")
		close(done)
	}()
	timer := time.NewTimer(wsRevokeCloseTimeout)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
		_ = conn.CloseNow()
		<-done
	}
}

func (s *Server) closeAllClientWS() {
	s.clientWSMu.Lock()
	targets := make([]*clientWSConn, 0, len(s.clientWSConns))
	for c := range s.clientWSConns {
		targets = append(targets, c)
	}
	s.clientWSConns = map[*clientWSConn]struct{}{}
	s.clientWSMu.Unlock()

	for _, c := range targets {
		c.cancel()
		_ = c.conn.Close(websocket.StatusGoingAway, "server shutting down")
		_ = c.conn.CloseNow()
	}
}

func (s *Server) handleClientWS(w http.ResponseWriter, r *http.Request) {
	_, clientTokenID, statusCode, errMsg := s.validateWSRequest(r)
	if statusCode != http.StatusOK {
		code := "ERR_ORIGIN_FORBIDDEN"
		if statusCode == http.StatusUnauthorized {
			code = "ERR_UNAUTHORIZED"
		}
		writeAPIError(w, statusCode, code, errMsg)
		return
	}

	var sinceSeq int64
	if raw := r.URL.Query().Get("sinceSeq"); raw != "" {
		parsed, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || parsed < 0 {
			writeAPIError(w, http.StatusBadRequest, "ERR_INVALID_SINCE_SEQ", "sinceSeq must be a non-negative integer")
			return
		}
		sinceSeq = parsed
	}

	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		InsecureSkipVerify: true,
	})
	if err != nil {
		return
	}
	conn.SetReadLimit(clientWSMaxReadBytes)
	defer conn.CloseNow()

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	writeCtx, writeCancel := context.WithCancel(r.Context())
	defer writeCancel()

	wsEntry := &clientWSConn{
		conn:          conn,
		cancel:        cancel,
		writeCtx:      writeCtx,
		writeCancel:   writeCancel,
		clientTokenID: clientTokenID,
		ephemeralCh:   make(chan protocol.WSServerMessage, 32),
	}
	if !s.registerClientWS(ctx, wsEntry) {
		_ = conn.Close(websocket.StatusPolicyViolation, "client token revoked")
		return
	}
	defer func() {
		s.unregisterClientWS(wsEntry)
		if wsEntry.revoked.Load() {
			// Single owner close: write and flush 1008 Policy Violation before defer conn.CloseNow().
			closeRevokedClientWS(conn)
		}
	}()

	// Subscribe BEFORE locking replayHead so any commit happening during replay triggers a wakeup.
	sub, wakeCh, unsub := s.broker.subscribeClient()
	defer unsub()

	// Drain client frames to process pings/closes and lightweight watch_attempts control messages
	// using r.Context() (NOT app ctx) so synchronous app ctx cancellation on revoke does not trigger
	// coder/websocket's hard-EOF read-abort before our 1008 Policy Violation close frame is flushed.
	go func() {
		defer cancel()
		for {
			msgType, data, err := conn.Read(r.Context())
			if err != nil {
				return
			}
			if wsEntry.revoked.Load() || msgType != websocket.MessageText || len(data) == 0 {
				continue
			}
			var cm protocol.WSClientMessage
			if json.Unmarshal(data, &cm) != nil {
				continue
			}
			switch cm.Type {
			case protocol.WSClientPing:
				headSeq, _ := s.store.MaxEventSeq(ctx)
				if err := wsEntry.writeData(protocol.WSServerMessage{
					Type:       protocol.WSMessagePong,
					Seq:        headSeq,
					ServerTime: time.Now().UnixMilli(),
				}, nil); err != nil {
					return
				}
			case protocol.WSClientWatchAttempts:
				s.broker.SetWatchedAttempts(sub, cm.AttemptIDs)
			}
		}
	}()

	// Phase 1: Paginated replay of ALL committed events in (sinceSeq, replayHead]
	if wsEntry.revoked.Load() || ctx.Err() != nil {
		return
	}
	replayHead, err := s.store.MaxEventSeq(ctx)
	if err != nil {
		if wsEntry.revoked.Load() || ctx.Err() != nil {
			return
		}
		_ = conn.Close(websocket.StatusInternalError, "replay head query failed")
		return
	}

	lastSentSeq := sinceSeq
	for lastSentSeq < replayHead {
		if wsEntry.revoked.Load() || ctx.Err() != nil {
			return
		}
		batch, err := s.store.ListEventsPage(ctx, lastSentSeq, replayHead, wsPageSize)
		if err != nil {
			if wsEntry.revoked.Load() || ctx.Err() != nil {
				return
			}
			_ = conn.Close(websocket.StatusInternalError, "replay page query failed")
			return
		}
		if len(batch) == 0 {
			break
		}
		if wsEntry.revoked.Load() || ctx.Err() != nil {
			return
		}
		if hook := s.getWSBeforeReplayWriteHook(); hook != nil {
			hook()
		}
		for i := range batch {
			batch[i] = projectWSEvent(batch[i])
		}
		if err := wsEntry.writeData(protocol.WSServerMessage{
			Type:          protocol.WSMessageReplay,
			Events:        batch,
			ReplayHeadSeq: replayHead,
			ServerTime:    time.Now().UnixMilli(),
		}, s.getWSInsideWriteHook()); err != nil {
			return
		}
		lastSentSeq = batch[len(batch)-1].Seq
	}
	if wsEntry.revoked.Load() || ctx.Err() != nil {
		return
	}
	if replayHead > lastSentSeq {
		lastSentSeq = replayHead
	}

	if err := wsEntry.writeData(protocol.WSServerMessage{
		Type:          protocol.WSMessageReplayEnd,
		Seq:           lastSentSeq,
		ReplayHeadSeq: replayHead,
		ServerTime:    time.Now().UnixMilli(),
	}, nil); err != nil {
		return
	}

	var lastAckedWatchGen uint64
	flushWatchAck := func() error {
		for {
			if wsEntry.revoked.Load() || ctx.Err() != nil {
				return context.Canceled
			}
			gen, watched := s.broker.WatchSnapshot(sub)
			if gen == lastAckedWatchGen {
				return nil
			}
			ackSeq, err := s.store.MaxEventSeq(ctx)
			if err != nil {
				return err
			}
			if lastSentSeq > ackSeq {
				ackSeq = lastSentSeq
			}
			ackIDs := watched
			if ackIDs == nil {
				ackIDs = []string{}
			}
			if err := wsEntry.writeData(protocol.WSServerMessage{
				Type:       protocol.WSMessageWatchAck,
				AttemptIDs: ackIDs,
				Seq:        ackSeq,
				ServerTime: time.Now().UnixMilli(),
			}, nil); err != nil {
				return err
			}
			lastAckedWatchGen = gen
		}
	}

	// Helper: drain all newly committed SQLite events with seq > lastSentSeq in paginated ascending order
	drainLive := func() error {
		for {
			if err := flushWatchAck(); err != nil {
				return err
			}
			if wsEntry.revoked.Load() || ctx.Err() != nil {
				return context.Canceled
			}
			watched := s.broker.WatchedAttempts(sub)
			batch, err := s.store.ListEventsPageWithWatched(ctx, lastSentSeq, 0, wsPageSize, watched)
			if err != nil {
				return err
			}
			if len(batch) == 0 {
				return nil
			}
			for i := range batch {
				if wsEntry.revoked.Load() || ctx.Err() != nil {
					return context.Canceled
				}
				ev := projectWSEvent(batch[i])
				if err := wsEntry.writeData(protocol.WSServerMessage{
					Type:       protocol.WSMessageEvent,
					Event:      &ev,
					ServerTime: time.Now().UnixMilli(),
				}, nil); err != nil {
					return err
				}
				lastSentSeq = ev.Seq
			}
			if len(batch) < wsPageSize {
				return nil
			}
		}
	}

	// Catch up anything committed while replay pages were streaming
	if err := drainLive(); err != nil {
		return
	}

	ticker := time.NewTicker(wsPingInterval)
	defer ticker.Stop()

	go func() {
		pingTicker := time.NewTicker(wsPingInterval)
		defer pingTicker.Stop()
		consecutiveFailures := 0
		for {
			select {
			case <-ctx.Done():
				return
			case <-pingTicker.C:
			}
			if wsEntry.revoked.Load() || ctx.Err() != nil {
				return
			}
			pingCtx, pingCancel := context.WithTimeout(ctx, wsPingTimeout)
			err := conn.Ping(pingCtx)
			pingCancel()
			if err == nil {
				consecutiveFailures = 0
				continue
			}
			if wsEntry.revoked.Load() || ctx.Err() != nil {
				return
			}
			consecutiveFailures++
			if consecutiveFailures >= wsPingMaxFailures {
				_ = conn.Close(websocket.StatusGoingAway, "client ping timeout")
				cancel()
				return
			}
		}
	}()

	// Phase 2: Signal-driven SQLite tailing
	for {
		select {
		case <-ctx.Done():
			if !wsEntry.revoked.Load() {
				_ = conn.Close(websocket.StatusNormalClosure, "closing")
			}
			return
		case _, ok := <-wakeCh:
			if !ok {
				return
			}
			if err := drainLive(); err != nil {
				return
			}
		case emsg := <-wsEntry.ephemeralCh:
			if wsEntry.revoked.Load() || ctx.Err() != nil {
				return
			}
			if err := wsEntry.writeData(emsg, nil); err != nil {
				return
			}
		case <-ticker.C:
			if wsEntry.revoked.Load() || ctx.Err() != nil {
				return
			}
			if err := wsEntry.writeData(protocol.WSServerMessage{
				Type:       protocol.WSMessagePing,
				ServerTime: time.Now().UnixMilli(),
			}, nil); err != nil {
				return
			}
		}
	}
}

func writeWSJSON(ctx context.Context, conn *websocket.Conn, msg any) error {
	wctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	data, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	return conn.Write(wctx, websocket.MessageText, data)
}
