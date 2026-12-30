package server

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Hebi8/hebi8-Orbit/busd/internal/model"
	"github.com/Hebi8/hebi8-Orbit/busd/internal/rss"
	"github.com/Hebi8/hebi8-Orbit/busd/internal/scheduler"
	"github.com/Hebi8/hebi8-Orbit/busd/internal/store"
)

const maxRequestBodyBytes = 4 << 20

// Options configures the busd daemon server.
type Options struct {
	Store          *store.Store
	SocketPath     string
	SocketToken    string
	HTTPListen     string
	HTTPToken      string
	InstanceID     string
	RSSPoller      *rss.Poller
	Scheduler      *scheduler.Runner
	DisableBgLoops bool
}

// Server exposes the /v1/* REST contract over Unix domain socket and/or TCP HTTP,
// and coordinates graceful draining of listeners, active HTTP handlers, long-poll claims,
// background workers, and SQLite.
type Server struct {
	store       *store.Store
	poller      *rss.Poller
	sched       *scheduler.Runner
	mux         *http.ServeMux
	opts        Options
	shutdownCh  chan struct{}
	shutdownOne sync.Once

	fenced    atomic.Bool
	writeGate sync.RWMutex
	fenceMu   sync.Mutex
	fenceCh   chan struct{}

	runCancel context.CancelFunc
	bgCancel  context.CancelFunc
	bgWG      sync.WaitGroup
	handlerWG sync.WaitGroup

	unixLn   net.Listener
	unixSrv  *http.Server
	tcpLn    net.Listener
	tcpSrv   *http.Server
	sockPath string
}

// New creates a new busd Server wired to opts.Store.
func New(opts Options) *Server {
	poller := opts.RSSPoller
	if poller == nil {
		poller = rss.NewPoller(opts.Store)
	}
	sched := opts.Scheduler
	if sched == nil {
		sched = scheduler.New(opts.Store)
	}
	s := &Server{
		store:      opts.Store,
		poller:     poller,
		sched:      sched,
		mux:        http.NewServeMux(),
		opts:       opts,
		shutdownCh: make(chan struct{}),
		fenceCh:    make(chan struct{}),
	}
	s.sched.SetFenceCheck(s.IsFenced)
	s.poller.SetFenceCheck(s.IsFenced)
	s.registerRoutes()
	return s
}

// IsFenced reports whether busd is currently fenced for handover snapshot.
func (s *Server) IsFenced() bool {
	return s.fenced.Load()
}

func (s *Server) fenceWaitCh() <-chan struct{} {
	s.fenceMu.Lock()
	ch := s.fenceCh
	s.fenceMu.Unlock()
	return ch
}

// SetFenced toggles handover write-fencing on busd. When fenced=true, all in-flight
// HTTP writes drain before returning, background scheduler/RSS loops pause, and any
// long-polling wake claims wake up immediately with 503.
func (s *Server) SetFenced(fenced bool) {
	if fenced {
		s.fenced.Store(true)
		s.fenceMu.Lock()
		close(s.fenceCh)
		s.fenceCh = make(chan struct{})
		s.fenceMu.Unlock()
		s.writeGate.Lock()
		s.writeGate.Unlock()
		return
	}
	s.fenced.Store(false)
	s.store.NotifyScheduleChanged()
	s.store.NotifyRSSChanged()
}

func (s *Server) enterWrite(w http.ResponseWriter) bool {
	if s.fenced.Load() {
		writeJSONError(w, http.StatusServiceUnavailable, "busd fenced for handover")
		return false
	}
	s.writeGate.RLock()
	if s.fenced.Load() {
		s.writeGate.RUnlock()
		writeJSONError(w, http.StatusServiceUnavailable, "busd fenced for handover")
		return false
	}
	return true
}

func (s *Server) registerRoutes() {
	s.mux.HandleFunc("GET /v1/healthz", s.handleHealthz)

	s.mux.HandleFunc("POST /v1/mailboxes/upsert", s.handleUpsertMailbox)
	s.mux.HandleFunc("GET /v1/mailboxes/list", s.handleListMailboxes)
	s.mux.HandleFunc("POST /v1/mailboxes/presence", s.handleUpdatePresence)

	s.mux.HandleFunc("POST /v1/messages/say", s.handleSay)
	s.mux.HandleFunc("POST /v1/messages/read", s.handleReadMessages)
	s.mux.HandleFunc("POST /v1/messages/ack", s.handleAckMessages)
	s.mux.HandleFunc("GET /v1/hook/check", s.handleHookCheck)

	s.mux.HandleFunc("POST /v1/news/pull", s.handlePullNews)
	s.mux.HandleFunc("GET /v1/topics/recent", s.handleRecentFeedItems)
	s.mux.HandleFunc("POST /v1/subscriptions/upsert", s.handleUpsertSubscription)
	s.mux.HandleFunc("POST /v1/subscriptions/delete", s.handleDeleteSubscription)
	s.mux.HandleFunc("GET /v1/subscriptions/list", s.handleListSubscriptions)

	s.mux.HandleFunc("POST /v1/events/ingest", s.handleIngestEvent)
	s.mux.HandleFunc("GET /v1/events/wait", s.handleEventsWait)

	s.mux.HandleFunc("POST /v1/rss/upsert", s.handleUpsertRSS)
	s.mux.HandleFunc("POST /v1/rss/delete", s.handleDeleteRSS)
	s.mux.HandleFunc("GET /v1/rss/list", s.handleListRSS)
	s.mux.HandleFunc("POST /v1/rss/poll-now", s.handlePollRSSNow)

	s.mux.HandleFunc("POST /v1/schedules/create", s.handleCreateSchedule)
	s.mux.HandleFunc("GET /v1/schedules/list", s.handleListSchedules)
	s.mux.HandleFunc("POST /v1/schedules/cancel", s.handleCancelSchedule)

	s.mux.HandleFunc("POST /v1/wake/claim", s.handleWakeClaim)
	s.mux.HandleFunc("GET /v1/wake/list", s.handleWakeList)
	s.mux.HandleFunc("POST /v1/wake/inspect", s.handleWakeInspect)
	s.mux.HandleFunc("POST /v1/wake/ack", s.handleWakeAck)
	s.mux.HandleFunc("POST /v1/wake/nack", s.handleWakeNack)

	s.mux.HandleFunc("POST /v1/admin/fence", s.handleAdminFence)
	s.mux.HandleFunc("GET /v1/admin/snapshot", s.handleAdminSnapshotStream)
	s.mux.HandleFunc("POST /v1/admin/snapshot", s.handleAdminSnapshot)
}

// Handler returns the HTTP handler suitable for local Unix socket transport
// (optionally gated by opts.SocketToken if configured).
func (s *Server) Handler() http.Handler {
	if s.opts.SocketToken != "" {
		return BearerAuthMiddleware(s.opts.SocketToken, s.mux)
	}
	return s.mux
}

// TCPHandler returns the HTTP handler for TCP listeners, strictly enforcing
// constant-time Authorization: Bearer <token> validation.
func (s *Server) TCPHandler(token string) http.Handler {
	return BearerAuthMiddleware(token, s.mux)
}

// BearerAuthMiddleware enforces constant-time Authorization: Bearer <token> checks.
func BearerAuthMiddleware(token string, next http.Handler) http.Handler {
	expected := []byte(token)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if len(expected) == 0 {
			writeJSONError(w, http.StatusUnauthorized, "bearer token not configured")
			return
		}
		auth := strings.TrimSpace(r.Header.Get("Authorization"))
		const prefix = "bearer "
		if len(auth) <= len(prefix) || !strings.EqualFold(auth[:len(prefix)], prefix) {
			w.Header().Set("WWW-Authenticate", `Bearer realm="h8o-busd"`)
			writeJSONError(w, http.StatusUnauthorized, "missing bearer token")
			return
		}
		provided := []byte(strings.TrimSpace(auth[len(prefix):]))
		if subtle.ConstantTimeCompare(provided, expected) != 1 {
			w.Header().Set("WWW-Authenticate", `Bearer realm="h8o-busd"`)
			writeJSONError(w, http.StatusUnauthorized, "invalid bearer token")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// trackHandlers increments handlerWG for the duration of each HTTP request so Shutdown
// never returns while any handler may still be accessing Store.
func (s *Server) trackHandlers(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.handlerWG.Add(1)
		defer s.handlerWG.Done()
		next.ServeHTTP(w, r)
	})
}

// Start opens configured listeners (Unix socket and/or TCP HTTP) and launches
// the background scheduler and RSS poller loops.
func (s *Server) Start(ctx context.Context) error {
	sockPath := strings.TrimSpace(s.opts.SocketPath)
	httpAddr := strings.TrimSpace(s.opts.HTTPListen)
	if sockPath == "" && httpAddr == "" {
		return errors.New("at least one of socket path or http listen address is required")
	}
	if httpAddr != "" && strings.TrimSpace(s.opts.HTTPToken) == "" {
		return errors.New("http-token (or ORBIT_BUS_TOKEN) is required when http-listen is enabled")
	}

	runCtx, runCancel := context.WithCancel(ctx)
	baseCtxFn := func(net.Listener) context.Context { return runCtx }

	if sockPath != "" {
		ln, err := listenUnixSocket(sockPath)
		if err != nil {
			runCancel()
			return err
		}
		s.unixLn = ln
		s.sockPath = sockPath
		s.unixSrv = &http.Server{
			Handler:           s.trackHandlers(s.Handler()),
			BaseContext:       baseCtxFn,
			ReadHeaderTimeout: 10 * time.Second,
		}
	}

	if httpAddr != "" {
		ln, err := net.Listen("tcp", httpAddr)
		if err != nil {
			runCancel()
			if s.unixLn != nil {
				_ = s.unixLn.Close()
			}
			return fmt.Errorf("listen tcp %s: %w", httpAddr, err)
		}
		s.tcpLn = ln
		s.tcpSrv = &http.Server{
			Handler:           s.trackHandlers(s.TCPHandler(s.opts.HTTPToken)),
			BaseContext:       baseCtxFn,
			ReadHeaderTimeout: 10 * time.Second,
		}
	}

	s.runCancel = runCancel
	bgCtx, bgCancel := context.WithCancel(runCtx)
	s.bgCancel = bgCancel

	if !s.opts.DisableBgLoops {
		s.sched.Start(bgCtx, &s.bgWG)
		s.poller.Start(bgCtx, &s.bgWG)
	}

	if s.unixSrv != nil {
		s.bgWG.Add(1)
		go func() {
			defer s.bgWG.Done()
			_ = s.unixSrv.Serve(s.unixLn)
		}()
	}
	if s.tcpSrv != nil {
		s.bgWG.Add(1)
		go func() {
			defer s.bgWG.Done()
			_ = s.tcpSrv.Serve(s.tcpLn)
		}()
	}
	return nil
}

// TCPAddr returns the bound TCP address if HTTP listener is active.
func (s *Server) TCPAddr() string {
	if s.tcpLn == nil {
		return ""
	}
	return s.tcpLn.Addr().String()
}

// SocketPath returns the active Unix socket path if bound.
func (s *Server) SocketPath() string {
	return s.sockPath
}

// Shutdown cancels in-flight HTTP request contexts first, closes listeners (letting
// UnixListener.Close unlink its own socket once without a racy second os.Remove),
// drains background loops and ALL active HTTP handlers via WaitGroups, and only then
// returns so the caller can safely close SQLite.
func (s *Server) Shutdown(ctx context.Context) error {
	s.shutdownOne.Do(func() {
		close(s.shutdownCh)
	})
	if s.runCancel != nil {
		s.runCancel()
	}

	var errs []error
	if s.unixSrv != nil {
		if err := s.unixSrv.Shutdown(ctx); err != nil && !errors.Is(err, http.ErrServerClosed) {
			_ = s.unixSrv.Close()
			errs = append(errs, fmt.Errorf("shutdown unix server: %w", err))
		}
	}
	if s.tcpSrv != nil {
		if err := s.tcpSrv.Shutdown(ctx); err != nil && !errors.Is(err, http.ErrServerClosed) {
			_ = s.tcpSrv.Close()
			errs = append(errs, fmt.Errorf("shutdown tcp server: %w", err))
		}
	}

	if s.bgCancel != nil {
		s.bgCancel()
	}
	s.bgWG.Wait()
	s.handlerWG.Wait()
	return errors.Join(errs...)
}

// --- Handlers ---

func (s *Server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()

	if err := s.store.HealthCheck(ctx); err != nil {
		writeJSON(w, http.StatusServiceUnavailable, model.HealthResponse{
			Status:     "error",
			DBRW:       "error",
			DBRO:       "error",
			PID:        os.Getpid(),
			InstanceID: s.opts.InstanceID,
			Error:      err.Error(),
		})
		return
	}
	writeJSON(w, http.StatusOK, model.HealthResponse{
		Status:     "ok",
		DBRW:       "ok",
		DBRO:       "ok",
		PID:        os.Getpid(),
		InstanceID: s.opts.InstanceID,
		Fenced:     s.fenced.Load(),
	})
}

func (s *Server) handleUpsertMailbox(w http.ResponseWriter, r *http.Request) {
	if !s.enterWrite(w) {
		return
	}
	defer s.writeGate.RUnlock()
	var req model.UpsertMailboxRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}
	resp, err := s.store.UpsertMailbox(r.Context(), req)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleListMailboxes(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	list, err := s.store.ListMailboxes(r.Context(), q.Get("host_id"), q.Get("lifecycle"), q.Get("stats") == "1")
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"mailboxes": list})
}

func (s *Server) handleUpdatePresence(w http.ResponseWriter, r *http.Request) {
	if !s.enterWrite(w) {
		return
	}
	defer s.writeGate.RUnlock()
	var req model.UpdatePresenceRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}
	resp, err := s.store.UpdatePresence(r.Context(), req)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleSay(w http.ResponseWriter, r *http.Request) {
	if !s.enterWrite(w) {
		return
	}
	defer s.writeGate.RUnlock()
	var req model.SayRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}
	resp, err := s.store.SendDirectMessage(r.Context(), req)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleReadMessages(w http.ResponseWriter, r *http.Request) {
	var req model.ReadMessagesRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}
	if !req.Peek {
		if !s.enterWrite(w) {
			return
		}
		defer s.writeGate.RUnlock()
	}
	resp, err := s.store.ReadDirectMessages(r.Context(), req)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleAckMessages(w http.ResponseWriter, r *http.Request) {
	if !s.enterWrite(w) {
		return
	}
	defer s.writeGate.RUnlock()
	var req model.AckMessagesRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}
	resp, err := s.store.AckDirectMessages(r.Context(), req)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleHookCheck(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	mailboxID := strings.TrimSpace(q.Get("mailbox_id"))
	peek := q.Get("peek") == "1" || strings.EqualFold(q.Get("peek"), "true")
	if !peek {
		if !s.enterWrite(w) {
			return
		}
		defer s.writeGate.RUnlock()
	}
	resp, err := s.store.HookCheck(r.Context(), mailboxID, peek)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handlePullNews(w http.ResponseWriter, r *http.Request) {
	var req model.PullNewsRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}
	if !req.Peek {
		if !s.enterWrite(w) {
			return
		}
		defer s.writeGate.RUnlock()
	}
	resp, err := s.store.PullNews(r.Context(), req)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleUpsertSubscription(w http.ResponseWriter, r *http.Request) {
	if !s.enterWrite(w) {
		return
	}
	defer s.writeGate.RUnlock()
	var req model.UpsertSubscriptionRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}
	sub, err := s.store.UpsertSubscription(r.Context(), req)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, model.UpsertSubscriptionResponse{Subscription: sub})
}

func (s *Server) handleDeleteSubscription(w http.ResponseWriter, r *http.Request) {
	if !s.enterWrite(w) {
		return
	}
	defer s.writeGate.RUnlock()
	var req model.DeleteSubscriptionRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}
	if err := s.store.DeleteSubscription(r.Context(), req); err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleListSubscriptions(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	var subs []model.Subscription
	var err error
	if q.Get("all") == "1" {
		if q.Has("mailbox_id") || !validListFlag(q, "include_inactive") {
			writeJSONError(w, http.StatusBadRequest, "all=1 excludes mailbox_id and requires include_inactive to be 0 or 1 when set")
			return
		}
		subs, err = s.store.ListHostSubscriptions(r.Context(), q.Get("host_id"), q.Get("include_inactive") == "1")
	} else {
		includeInactive := q.Get("include_inactive") == "1" || strings.EqualFold(q.Get("include_inactive"), "true")
		subs, err = s.store.ListSubscriptions(r.Context(), q.Get("mailbox_id"), includeInactive)
	}
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, model.ListSubscriptionsResponse{Subscriptions: subs})
}

func (s *Server) handleRecentFeedItems(w http.ResponseWriter, r *http.Request) {
	limit, ok := listLimit(r.URL.Query(), 30, 100)
	if !ok {
		writeJSONError(w, http.StatusBadRequest, "limit must be between 1 and 100")
		return
	}
	items, err := s.store.RecentFeedItems(r.Context(), limit)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, model.RecentFeedItemsResponse{Items: items})
}

func (s *Server) handleIngestEvent(w http.ResponseWriter, r *http.Request) {
	if !s.enterWrite(w) {
		return
	}
	defer s.writeGate.RUnlock()
	var req model.IngestEventRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}
	resp, err := s.store.IngestEvent(r.Context(), req)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleUpsertRSS(w http.ResponseWriter, r *http.Request) {
	if !s.enterWrite(w) {
		return
	}
	defer s.writeGate.RUnlock()
	var req model.UpsertRSSSourceRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}
	resp, err := s.store.UpsertRSSSource(r.Context(), req)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleDeleteRSS(w http.ResponseWriter, r *http.Request) {
	if !s.enterWrite(w) {
		return
	}
	defer s.writeGate.RUnlock()
	var req model.DeleteRSSSourceRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}
	resp, err := s.store.DeleteRSSSource(r.Context(), req)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleListRSS(w http.ResponseWriter, r *http.Request) {
	enabledOnly := r.URL.Query().Get("enabled_only") == "1" || strings.EqualFold(r.URL.Query().Get("enabled_only"), "true")
	sources, err := s.store.ListRSSSources(r.Context(), enabledOnly)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, model.ListRSSSourcesResponse{Sources: sources})
}

func (s *Server) handlePollRSSNow(w http.ResponseWriter, r *http.Request) {
	if !s.enterWrite(w) {
		return
	}
	defer s.writeGate.RUnlock()
	var req model.PollRSSRequest
	if r.ContentLength != 0 {
		if !decodeJSONBody(w, r, &req) {
			return
		}
	}
	results, err := s.poller.PollNow(r.Context(), req.SourceID)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, model.PollRSSResponse{Results: results})
}

func (s *Server) handleCreateSchedule(w http.ResponseWriter, r *http.Request) {
	if !s.enterWrite(w) {
		return
	}
	defer s.writeGate.RUnlock()
	var req model.CreateScheduleRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}
	sc, err := s.store.CreateSchedule(r.Context(), req)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, model.CreateScheduleResponse{Schedule: sc})
}

func (s *Server) handleListSchedules(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	list, err := s.store.ListSchedules(r.Context(), q.Get("owner_mailbox_id"), q.Get("target_id"), q.Get("state"))
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, model.ListSchedulesResponse{Schedules: list})
}

func (s *Server) handleCancelSchedule(w http.ResponseWriter, r *http.Request) {
	if !s.enterWrite(w) {
		return
	}
	defer s.writeGate.RUnlock()
	var req model.CancelScheduleRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}
	sc, err := s.store.CancelSchedule(r.Context(), req)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, model.CancelScheduleResponse{Schedule: sc})
}

func (s *Server) handleWakeClaim(w http.ResponseWriter, r *http.Request) {
	if s.fenced.Load() {
		writeJSONError(w, http.StatusServiceUnavailable, "busd fenced for handover")
		return
	}
	var req model.ClaimWakeRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}
	if strings.TrimSpace(req.HostID) == "" || strings.TrimSpace(req.LeaseOwner) == "" {
		writeJSONError(w, http.StatusBadRequest, "host_id and lease_owner are required")
		return
	}

	waitMs := req.WaitMs
	if waitMs < 0 {
		waitMs = 0
	}
	if waitMs > model.MaxClaimWaitMs {
		waitMs = model.MaxClaimWaitMs
	}
	deadline := time.Now().Add(time.Duration(waitMs) * time.Millisecond)
	retriedZeroGap := false

	for {
		fenceCh := s.fenceWaitCh()
		if !s.enterWrite(w) {
			return
		}
		// Subscribe BEFORE querying SQLite so concurrent commits are never missed.
		notifyCh := s.store.WakeSignals().WaitCh(req.HostID)

		tickets, err := s.store.ClaimWakeTickets(r.Context(), req)
		s.writeGate.RUnlock()
		if err != nil {
			writeStoreError(w, err)
			return
		}
		if len(tickets) > 0 || waitMs == 0 {
			writeJSON(w, http.StatusOK, model.ClaimWakeResponse{Tickets: tickets})
			return
		}

		remaining := time.Until(deadline)
		if remaining <= 0 {
			writeJSON(w, http.StatusOK, model.ClaimWakeResponse{Tickets: []model.WakeTicket{}})
			return
		}

		if earliestMs, found, err := s.store.EarliestPendingWakeAt(r.Context(), req.HostID); err == nil && found {
			untilEarliest := time.Until(time.UnixMilli(earliestMs))
			if untilEarliest <= 0 {
				if !retriedZeroGap {
					retriedZeroGap = true
					continue
				}
			} else {
				retriedZeroGap = false
				if untilEarliest < remaining {
					remaining = untilEarliest
				}
			}
		} else {
			retriedZeroGap = false
		}

		timer := time.NewTimer(remaining)
		select {
		case <-r.Context().Done():
			timer.Stop()
			return
		case <-s.shutdownCh:
			timer.Stop()
			writeJSON(w, http.StatusOK, model.ClaimWakeResponse{Tickets: []model.WakeTicket{}})
			return
		case <-fenceCh:
			timer.Stop()
			writeJSONError(w, http.StatusServiceUnavailable, "busd fenced for handover")
			return
		case <-notifyCh:
			timer.Stop()
			retriedZeroGap = false
		case <-timer.C:
			retriedZeroGap = false
			if !time.Now().Before(deadline) {
				if !s.enterWrite(w) {
					return
				}
				finalTickets, fErr := s.store.ClaimWakeTickets(r.Context(), req)
				s.writeGate.RUnlock()
				if fErr != nil {
					writeStoreError(w, fErr)
					return
				}
				writeJSON(w, http.StatusOK, model.ClaimWakeResponse{Tickets: finalTickets})
				return
			}
		}
	}
}

func (s *Server) handleWakeList(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if q.Get("view") == "backplane" {
		limit, ok := listLimit(q, 50, 200)
		if !ok || q.Has("state") || q.Has("mailbox_id") || !validListFlag(q, "include_settled") {
			writeJSONError(w, http.StatusBadRequest, "invalid backplane filters, limit or include_settled")
			return
		}
		resp, err := s.store.WakeBackplane(r.Context(), q.Get("host_id"), limit, q.Get("include_settled") == "1")
		if err != nil {
			writeStoreError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, resp)
		return
	}
	limit := 100
	if strings.TrimSpace(q.Get("state")) != "" || strings.TrimSpace(q.Get("mailbox_id")) != "" {
		l, ok := listLimit(q, 100, 200)
		if !ok {
			writeJSONError(w, http.StatusBadRequest, "limit must be between 1 and 200")
			return
		}
		limit = l
	}
	list, err := s.store.ListWakeTickets(r.Context(), q.Get("host_id"), q.Get("mailbox_id"), q.Get("state"), limit)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"tickets": list})
}

func (s *Server) handleWakeInspect(w http.ResponseWriter, r *http.Request) {
	var req model.InspectWakeRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}
	resp, err := s.store.InspectWakeTicket(r.Context(), req)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleWakeAck(w http.ResponseWriter, r *http.Request) {
	if !s.enterWrite(w) {
		return
	}
	defer s.writeGate.RUnlock()
	var req model.AckWakeRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}
	t, err := s.store.AckWakeTicket(r.Context(), req)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, model.AckWakeResponse{Ticket: t})
}

func (s *Server) handleWakeNack(w http.ResponseWriter, r *http.Request) {
	if !s.enterWrite(w) {
		return
	}
	defer s.writeGate.RUnlock()
	var req model.NackWakeRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}
	t, err := s.store.NackWakeTicket(r.Context(), req)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, model.NackWakeResponse{Ticket: t})
}

func (s *Server) handleAdminFence(w http.ResponseWriter, r *http.Request) {
	var req model.FenceRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}
	s.SetFenced(req.Fenced)
	writeJSON(w, http.StatusOK, model.FenceResponse{Fenced: s.IsFenced()})
}

func (s *Server) handleAdminSnapshotStream(w http.ResponseWriter, r *http.Request) {
	s.streamSQLiteSnapshot(w, r)
}

func (s *Server) handleAdminSnapshot(w http.ResponseWriter, r *http.Request) {
	defer r.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxRequestBodyBytes+1))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "failed to read request body")
		return
	}
	if len(raw) > maxRequestBodyBytes {
		writeJSONError(w, http.StatusRequestEntityTooLarge, "request body too large")
		return
	}
	var req model.SnapshotRequest
	if len(strings.TrimSpace(string(raw))) > 0 {
		if err := json.Unmarshal(raw, &req); err != nil {
			writeJSONError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
			return
		}
	}
	if strings.TrimSpace(req.DestPath) == "" {
		s.streamSQLiteSnapshot(w, r)
		return
	}
	n, err := s.store.Snapshot(r.Context(), req.DestPath)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, model.SnapshotResponse{
		DestPath: req.DestPath,
		Bytes:    n,
	})
}

func (s *Server) streamSQLiteSnapshot(w http.ResponseWriter, r *http.Request) {
	tmpDir, err := os.MkdirTemp("", "h8o-busd-snap-*")
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "create snapshot temp dir: "+err.Error())
		return
	}
	defer os.RemoveAll(tmpDir)

	snapPath := filepath.Join(tmpDir, "bus.db")
	n, err := s.store.Snapshot(r.Context(), snapPath)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	f, err := os.Open(snapPath)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "open snapshot file: "+err.Error())
		return
	}
	defer f.Close()

	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.FormatInt(n, 10))
	w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(w, f)
}

// --- JSON & Error Helpers ---

func listLimit(q url.Values, defaultLimit, maxLimit int) (int, bool) {
	if !q.Has("limit") {
		return defaultLimit, true
	}
	limit, err := strconv.ParseUint(q.Get("limit"), 10, 32)
	return int(limit), len(q["limit"]) == 1 && err == nil && limit >= 1 && limit <= uint64(maxLimit)
}

func validListFlag(q url.Values, key string) bool {
	return !q.Has(key) || len(q[key]) == 1 && (q.Get(key) == "0" || q.Get(key) == "1")
}

func decodeJSONBody(w http.ResponseWriter, r *http.Request, dst any) bool {
	defer r.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxRequestBodyBytes+1))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "failed to read request body")
		return false
	}
	if len(raw) > maxRequestBodyBytes {
		writeJSONError(w, http.StatusRequestEntityTooLarge, "request body too large")
		return false
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		writeJSONError(w, http.StatusBadRequest, "empty request body")
		return false
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return false
	}
	return true
}

func writeStoreError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, store.ErrInvalidInput):
		writeJSONError(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, store.ErrNotFound):
		writeJSONError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, store.ErrForbidden):
		writeJSONError(w, http.StatusForbidden, err.Error())
	case errors.Is(err, store.ErrConflict), errors.Is(err, store.ErrMailboxClosed):
		writeJSONError(w, http.StatusConflict, err.Error())
	default:
		writeJSONError(w, http.StatusInternalServerError, err.Error())
	}
}

func writeJSONError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(payload)
}

func (s *Server) handleEventsWait(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	var afterSeq int64
	if raw := strings.TrimSpace(q.Get("after_seq")); raw != "" {
		v, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || v < 0 {
			writeJSONError(w, http.StatusBadRequest, "invalid after_seq")
			return
		}
		afterSeq = v
	}
	waitMs := 0
	if raw := strings.TrimSpace(q.Get("wait_ms")); raw != "" {
		v, err := strconv.Atoi(raw)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "invalid wait_ms")
			return
		}
		waitMs = v
	}
	if waitMs < 0 {
		waitMs = 0
	}
	if waitMs > 25000 {
		waitMs = 25000
	}

	// Obtain the broadcast channel BEFORE reading CurrentBusSeq to guarantee zero missed commits.
	waitCh := s.store.ChangeWaitCh()
	curSeq, err := s.store.CurrentBusSeq(r.Context())
	if err != nil {
		writeStoreError(w, err)
		return
	}
	if curSeq > afterSeq || waitMs == 0 {
		writeJSON(w, http.StatusOK, map[string]int64{"bus_seq": curSeq})
		return
	}

	timer := time.NewTimer(time.Duration(waitMs) * time.Millisecond)
	defer timer.Stop()
	select {
	case <-waitCh:
	case <-timer.C:
	case <-r.Context().Done():
	case <-s.shutdownCh:
	}

	curSeq, _ = s.store.CurrentBusSeq(context.Background())
	writeJSON(w, http.StatusOK, map[string]int64{"bus_seq": curSeq})
}
