package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"io/fs"
	"log"
	"mime"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/speech"
)

const (
	desktopGatewayCookieName = "__orbit_desktop_gw"
	desktopGatewayBootPath   = "/__orbit_desktop_boot"
	desktopBootNonceTTL      = 60 * time.Second
)

const desktopNoopSWJS = `self.addEventListener('install', () => { self.skipWaiting(); });
self.addEventListener('activate', (event) => {
  event.waitUntil((async () => {
    try {
      const keys = await caches.keys();
      await Promise.all(keys.map((k) => caches.delete(k)));
    } catch {}
    await self.clients.claim();
  })());
});
`

var assetAttrPattern = regexp.MustCompile(`(?:src|href)\s*=\s*["'](/assets/[^"'?#]+)`)

type bootNonceEntry struct {
	expiresAt time.Time
}

type hubAssetMeta struct {
	ETag      string `json:"etag,omitempty"`
	ActiveGen string `json:"activeGen,omitempty"`
	PrevGen   string `json:"prevGen,omitempty"`
	UpdatedAt int64  `json:"updatedAt,omitempty"`
}

// LoopbackGatewayOptions configures a dedicated 127.0.0.1 workbench gateway.
type LoopbackGatewayOptions struct {
	CacheDir          string
	PortFile          string
	DistFS            fs.FS
	GetSetupPort      func() int
	GetLocalMachineID func(hubURL string) string
	SpeechManager     *speech.Manager
	SpeechProbe       func() speech.Status
	HTTPClient        *http.Client
	WSDialer          func(ctx context.Context, scheme, hostPort, serverName string) (net.Conn, error)
}

// LoopbackGateway serves the Orbit web shell permanently from 127.0.0.1:<port>,
// injects credentials upstream with strict capability-auth guards,
// tunnels /ws/* full-duplex, and atomically hot-syncs Hub static assets to disk.
type LoopbackGateway struct {
	ln                net.Listener
	srv               *http.Server
	origin            string
	cacheDir          string
	distFS            fs.FS
	getSetupPort      func() int
	getLocalMachineID func(hubURL string) string
	speechMgr         *speech.Manager
	ownsSpeechMgr     bool
	speechProbe       func() speech.Status
	httpClient        *http.Client
	wsDialer          func(ctx context.Context, scheme, hostPort, serverName string) (net.Conn, error)

	primarySecret string

	mu          sync.RWMutex
	hubURL      string
	clientToken string
	isDevToken  bool
	mode        string
	generation  uint64
	activeWS    map[uint64]map[io.Closer]struct{}

	authMu     sync.Mutex
	bootNonces map[string]bootNonceEntry

	syncMu       sync.Mutex
	syncInFlight map[string]bool
	hubSyncLocks map[string]*sync.Mutex
	hubMetaCache map[string]hubAssetMeta
	syncWG       sync.WaitGroup

	stopCh    chan struct{}
	closeOnce sync.Once
}

func listenPersistentLoopback(portFile string) (net.Listener, error) {
	if portFile != "" {
		if raw, err := os.ReadFile(portFile); err == nil {
			if p, pErr := strconv.Atoi(strings.TrimSpace(string(raw))); pErr == nil && p > 0 && p <= 65535 {
				if ln, lErr := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", p)); lErr == nil {
					return ln, nil
				}
			}
		}
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	if portFile != "" {
		if tcpAddr, ok := ln.Addr().(*net.TCPAddr); ok && tcpAddr.Port > 0 {
			if mkErr := os.MkdirAll(filepath.Dir(portFile), 0o700); mkErr == nil {
				_ = writeFileAtomic(portFile, []byte(strconv.Itoa(tcpAddr.Port)+"\n"), 0o600)
			}
		}
	}
	return ln, nil
}

// NewLoopbackGateway creates and starts a dedicated loopback HTTP server on 127.0.0.1.
// If opts.PortFile is set, it attempts to reuse the persisted port before falling back to 127.0.0.1:0.
func NewLoopbackGateway(opts LoopbackGatewayOptions) (*LoopbackGateway, error) {
	ln, err := listenPersistentLoopback(strings.TrimSpace(opts.PortFile))
	if err != nil {
		return nil, fmt.Errorf("listen loopback gateway: %w", err)
	}
	secret, err := gatewayRandomHex(32)
	if err != nil {
		_ = ln.Close()
		return nil, fmt.Errorf("generate gateway secret: %w", err)
	}
	client := opts.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 20 * time.Second}
	}
	cacheDir := strings.TrimSpace(opts.CacheDir)
	if cacheDir == "" {
		if userCache, cErr := os.UserCacheDir(); cErr == nil && userCache != "" {
			cacheDir = filepath.Join(userCache, "hebi8-orbit")
		}
	}
	speechMgr := opts.SpeechManager
	ownsSpeechMgr := false
	if speechMgr == nil {
		speechMgr = speech.NewManager()
		ownsSpeechMgr = true
	}
	gw := &LoopbackGateway{
		ln:                ln,
		origin:            "http://" + ln.Addr().String(),
		cacheDir:          cacheDir,
		distFS:            opts.DistFS,
		getSetupPort:      opts.GetSetupPort,
		getLocalMachineID: opts.GetLocalMachineID,
		speechMgr:         speechMgr,
		ownsSpeechMgr:     ownsSpeechMgr,
		speechProbe:       opts.SpeechProbe,
		httpClient:        client,
		wsDialer:          opts.WSDialer,
		primarySecret: secret,
		activeWS:      make(map[uint64]map[io.Closer]struct{}),
		bootNonces:    make(map[string]bootNonceEntry),
		syncInFlight:  make(map[string]bool),
		hubSyncLocks:  make(map[string]*sync.Mutex),
		hubMetaCache:  make(map[string]hubAssetMeta),
		stopCh:        make(chan struct{}),
	}
	gw.srv = &http.Server{
		Handler:           gw.handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		if sErr := gw.srv.Serve(ln); sErr != nil && !errors.Is(sErr, http.ErrServerClosed) {
			log.Printf("h8o-client: loopback gateway stopped: %v", sErr)
		}
	}()
	return gw, nil
}

// Origin returns the loopback workbench origin (e.g. "http://127.0.0.1:54321").
func (g *LoopbackGateway) Origin() string {
	return g.origin
}

// Close shuts down the gateway, closes active proxied WS connections, and waits for in-flight syncs.
func (g *LoopbackGateway) Close() {
	g.closeOnce.Do(func() {
		close(g.stopCh)
		if g.speechMgr != nil {
			if g.ownsSpeechMgr {
				g.speechMgr.Close()
			} else {
				g.speechMgr.CancelActive()
			}
		}
		g.closeAllWS()
		if g.ln != nil {
			_ = g.ln.Close()
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = g.srv.Shutdown(ctx)
		g.syncWG.Wait()
	})
}

// SetTarget updates the active upstream Hub target, inferring dev-token auth when the token lacks the "ock_" prefix.
func (g *LoopbackGateway) SetTarget(hubURL, clientToken, mode string) {
	tok := strings.TrimSpace(clientToken)
	isDev := tok != "" && !strings.HasPrefix(tok, "ock_")
	g.SetTargetWithCred(hubURL, tok, mode, isDev)
}

// SetTargetWithCred updates the active upstream Hub target with an explicit credential kind.
// If the Hub URL, token, credential kind, or mode changed, all active proxied WebSocket
// connections from previous generations are closed immediately.
func (g *LoopbackGateway) SetTargetWithCred(hubURL, token, mode string, isDevToken bool) {
	norm := strings.TrimSpace(hubURL)
	if norm != "" {
		if u, err := NormalizeHubURL(norm); err == nil {
			norm = u
		}
	}
	tok := strings.TrimSpace(token)
	m := strings.TrimSpace(mode)

	var toClose []io.Closer
	var triggerSync string
	g.mu.Lock()
	changed := g.hubURL != norm || g.clientToken != tok || g.isDevToken != isDevToken || g.mode != m
	if changed {
		g.hubURL = norm
		g.clientToken = tok
		g.isDevToken = isDevToken
		g.mode = m
		g.generation++
		for gen, set := range g.activeWS {
			if gen < g.generation {
				for c := range set {
					toClose = append(toClose, c)
				}
				delete(g.activeWS, gen)
			}
		}
	}
	if norm != "" {
		triggerSync = norm
	}
	g.mu.Unlock()

	for _, c := range toClose {
		_ = c.Close()
	}
	if triggerSync != "" {
		g.TriggerAssetSync(triggerSync)
	}
}

// Target returns a snapshot of the current upstream target and generation.
func (g *LoopbackGateway) Target() (hubURL, clientToken, mode string, gen uint64) {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.hubURL, g.clientToken, g.mode, g.generation
}

// TargetWithCred returns a snapshot including whether the credential is a local dev token.
func (g *LoopbackGateway) TargetWithCred() (hubURL, token, mode string, isDevToken bool, gen uint64) {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.hubURL, g.clientToken, g.mode, g.isDevToken, g.generation
}

// targetSnapshot atomically returns the parsed upstream URL, credential, credential kind, and generation
// under a single read lock so a concurrent SetTargetWithCred can never mix Hub A's URL with Hub B's token.
func (g *LoopbackGateway) targetSnapshot() (target *url.URL, rawHub, cred string, isDevToken bool, gen uint64, err error) {
	g.mu.RLock()
	rawHub = g.hubURL
	cred = g.clientToken
	isDevToken = g.isDevToken
	gen = g.generation
	g.mu.RUnlock()
	if rawHub == "" {
		return nil, "", cred, isDevToken, gen, nil
	}
	parsed, pErr := url.Parse(rawHub)
	if pErr != nil || parsed.Host == "" {
		return nil, rawHub, cred, isDevToken, gen, fmt.Errorf("invalid upstream hub url")
	}
	return parsed, rawHub, cred, isDevToken, gen, nil
}

func (g *LoopbackGateway) adoptRemoteBearerToken(gen uint64, rawHub, freshTok string) {
	if freshTok == "" {
		return
	}
	g.mu.Lock()
	if g.generation == gen && g.hubURL == rawHub && !g.isDevToken && g.clientToken != freshTok {
		g.clientToken = freshTok
	}
	g.mu.Unlock()
}

func (g *LoopbackGateway) clearRevokedCred(gen uint64, rawHub, staleTok string) {
	if staleTok == "" {
		return
	}
	g.mu.Lock()
	if g.generation == gen && g.hubURL == rawHub && !g.isDevToken && g.clientToken == staleTok {
		g.clientToken = ""
	}
	g.mu.Unlock()
}

// BootURL mints a single-use short-TTL nonce URL that sets the HttpOnly; SameSite=Strict
// gateway session cookie and redirects to nextPath (default "/").
func (g *LoopbackGateway) BootURL(nextPath string) string {
	nonce, err := gatewayRandomHex(32)
	if err != nil {
		return g.origin + "/"
	}
	now := time.Now()
	g.authMu.Lock()
	for k, entry := range g.bootNonces {
		if now.After(entry.expiresAt) {
			delete(g.bootNonces, k)
		}
	}
	g.bootNonces[nonce] = bootNonceEntry{expiresAt: now.Add(desktopBootNonceTTL)}
	g.authMu.Unlock()

	safeNext := sanitizeBootNext(nextPath, g.setupPort())
	q := url.Values{}
	q.Set("nonce", nonce)
	q.Set("next", safeNext)
	return g.origin + desktopGatewayBootPath + "?" + q.Encode()
}

func (g *LoopbackGateway) setupPort() int {
	if g.getSetupPort == nil {
		return 0
	}
	return g.getSetupPort()
}

func sanitizeBootNext(raw string, setupPort int) string {
	s := strings.TrimSpace(raw)
	hash := ""
	if idx := strings.Index(s, "#"); idx >= 0 {
		hash = s[idx:]
		s = s[:idx]
	}
	if s == "" {
		s = "/"
	}
	if strings.HasPrefix(s, "#") {
		hash = s
		s = "/"
	}
	if !strings.HasPrefix(s, "/") || strings.HasPrefix(s, "//") || strings.ContainsAny(s, "\\\r\n") {
		s = "/"
	}
	pathPart, rawQuery, _ := strings.Cut(s, "?")
	if pathPart == "" {
		pathPart = "/"
	}
	vals, err := url.ParseQuery(rawQuery)
	if err != nil {
		vals = url.Values{}
	}
	if vals.Get("orbitDesktop") == "" {
		vals.Set("orbitDesktop", "1")
	}
	if setupPort > 0 && vals.Get("desktopHelper") == "" {
		vals.Set("desktopHelper", strconv.Itoa(setupPort))
	}
	out := pathPart
	if enc := vals.Encode(); enc != "" {
		out += "?" + enc
	}
	return out + hash
}

func (g *LoopbackGateway) consumeBootNonce(nonce string) bool {
	if nonce == "" {
		return false
	}
	now := time.Now()
	g.authMu.Lock()
	defer g.authMu.Unlock()
	entry, ok := g.bootNonces[nonce]
	if !ok {
		return false
	}
	delete(g.bootNonces, nonce)
	return now.Before(entry.expiresAt)
}

func (g *LoopbackGateway) authorizeProxyRequest(w http.ResponseWriter, r *http.Request) bool {
	if origin := strings.TrimSpace(r.Header.Get("Origin")); origin != "" {
		if !sameOriginStrings(origin, g.origin) {
			http.Error(w, "forbidden origin", http.StatusForbidden)
			return false
		}
	}
	if sfs := strings.ToLower(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site"))); sfs != "" && sfs != "same-origin" && sfs != "none" {
		http.Error(w, "forbidden fetch site", http.StatusForbidden)
		return false
	}
	c, err := r.Cookie(desktopGatewayCookieName)
	if err != nil || subtle.ConstantTimeCompare([]byte(c.Value), []byte(g.primarySecret)) != 1 {
		http.Error(w, "forbidden gateway session", http.StatusForbidden)
		return false
	}
	return true
}

func (g *LoopbackGateway) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		switch {
		case p == desktopGatewayBootPath:
			g.handleBoot(w, r)
		case p == "/sw.js":
			w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
			w.Header().Set("Cache-Control", "no-store")
			_, _ = io.WriteString(w, desktopNoopSWJS)
		case isWSProxyPath(p):
			g.handleWSProxy(w, r)
		case strings.HasPrefix(p, "/api/local-speech/"):
			g.handleLocalSpeech(w, r)
		case isHTTPProxyPath(p):
			g.handleHTTPProxy(w, r)
		case p == "/" || p == "/index.html":
			g.handleIndex(w, r)
		case strings.HasPrefix(p, "/assets/"):
			g.handleAsset(w, r)
		default:
			g.handleStaticOrSPA(w, r)
		}
	})
}

func isWSProxyPath(p string) bool {
	return p == "/ws" || strings.HasPrefix(p, "/ws/")
}

func isHTTPProxyPath(p string) bool {
	return p == "/api" || strings.HasPrefix(p, "/api/") ||
		p == "/git" || strings.HasPrefix(p, "/git/") ||
		p == "/blobs" || strings.HasPrefix(p, "/blobs/") ||
		p == "/healthz" || p == "/readyz"
}

func (g *LoopbackGateway) handleBoot(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	nonce := strings.TrimSpace(r.URL.Query().Get("nonce"))
	if !g.consumeBootNonce(nonce) {
		http.Error(w, "invalid or expired boot nonce", http.StatusForbidden)
		return
	}
	rawNext := r.URL.Query().Get("next")
	target := sanitizeBootNext(rawNext, g.setupPort())
	http.SetCookie(w, &http.Cookie{
		Name:     desktopGatewayCookieName,
		Value:    g.primarySecret,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
	})
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Location", target)
	w.WriteHeader(http.StatusFound)
}

func (g *LoopbackGateway) handleHTTPProxy(w http.ResponseWriter, r *http.Request) {
	if !g.authorizeProxyRequest(w, r) {
		return
	}
	target, rawHub, token, isDevToken, gen, err := g.targetSnapshot()
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadGateway)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}
	if target == nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "no hub configured"})
		return
	}
	callerTok := callerBearerToken(r.Header)
	injectedStoredCred := false
	if callerTok != "" && !isDevToken {
		g.adoptRemoteBearerToken(gen, rawHub, callerTok)
	} else if !isDevToken && token != "" {
		injectedStoredCred = true
	}
	targetOrigin := target.Scheme + "://" + target.Host
	proxy := &httputil.ReverseProxy{
		FlushInterval: -1,
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(target)
			pr.Out.Host = target.Host
			if stripped := stripGatewayCookie(strings.Join(pr.Out.Header.Values("Cookie"), "; ")); stripped != "" {
				pr.Out.Header.Set("Cookie", stripped)
			} else {
				pr.Out.Header.Del("Cookie")
			}
			if callerTok != "" && !isDevToken {
				pr.Out.Header.Del("X-Orbit-Dev-Token")
				pr.Out.Header.Set("Authorization", "Bearer "+callerTok)
			} else {
				applyUpstreamAuth(pr.Out.Header, token, isDevToken)
			}
			pr.Out.Header.Set("X-Orbit-Request", "1")
			pr.Out.Header.Set("Origin", targetOrigin)
			pr.Out.Header.Del("Sec-Fetch-Site")
		},
		ModifyResponse: func(resp *http.Response) error {
			if injectedStoredCred && r.URL.Path == "/api/bootstrap" && resp.StatusCode == http.StatusUnauthorized {
				g.clearRevokedCred(gen, rawHub, token)
			}
			return nil
		},
		ErrorHandler: func(rw http.ResponseWriter, _ *http.Request, pErr error) {
			rw.Header().Set("Content-Type", "application/json")
			rw.WriteHeader(http.StatusBadGateway)
			_ = json.NewEncoder(rw).Encode(map[string]string{"error": fmt.Sprintf("upstream hub unreachable: %v", pErr)})
		},
	}
	proxy.ServeHTTP(w, r)
}

func (g *LoopbackGateway) handleWSProxy(w http.ResponseWriter, r *http.Request) {
	if !g.authorizeProxyRequest(w, r) {
		return
	}
	target, rawHub, clientToken, isDevToken, gen, err := g.targetSnapshot()
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	if target == nil {
		http.Error(w, "no hub configured", http.StatusServiceUnavailable)
		return
	}
	callerTok := callerBearerToken(r.Header)
	if callerTok != "" && !isDevToken {
		g.adoptRemoteBearerToken(gen, rawHub, callerTok)
		clientToken = callerTok
	}
	host := target.Hostname()
	port := target.Port()
	if port == "" {
		if strings.EqualFold(target.Scheme, "https") {
			port = "443"
		} else {
			port = "80"
		}
	}
	hostPort := net.JoinHostPort(host, port)
	upConn, err := g.dialUpstream(r.Context(), target.Scheme, hostPort, host)
	if err != nil {
		http.Error(w, "upstream websocket dial failed", http.StatusBadGateway)
		return
	}
	if !g.trackWS(gen, upConn) {
		_ = upConn.Close()
		http.Error(w, "upstream hub target changed", http.StatusConflict)
		return
	}
	defer g.untrackWS(gen, upConn)
	_ = upConn.SetDeadline(time.Now().Add(15 * time.Second))

	targetOrigin := target.Scheme + "://" + target.Host
	var reqBuf bytes.Buffer
	fmt.Fprintf(&reqBuf, "%s %s HTTP/1.1\r\n", r.Method, r.URL.RequestURI())
	fmt.Fprintf(&reqBuf, "Host: %s\r\n", target.Host)
	fmt.Fprintf(&reqBuf, "Origin: %s\r\n", targetOrigin)
	reqBuf.WriteString("X-Orbit-Request: 1\r\n")
	if clientToken != "" {
		if isDevToken {
			fmt.Fprintf(&reqBuf, "X-Orbit-Dev-Token: %s\r\n", clientToken)
		} else {
			fmt.Fprintf(&reqBuf, "Authorization: Bearer %s\r\n", clientToken)
		}
	}
	if stripped := stripGatewayCookie(strings.Join(r.Header.Values("Cookie"), "; ")); stripped != "" {
		fmt.Fprintf(&reqBuf, "Cookie: %s\r\n", stripped)
	}
	for name, vals := range r.Header {
		switch strings.ToLower(name) {
		case "host", "origin", "cookie", "x-orbit-request", "sec-fetch-site",
			"x-forwarded-for", "x-forwarded-host", "x-forwarded-proto", "x-real-ip", "forwarded",
			"x-orbit-dev-token":
			continue
		case "authorization":
			if clientToken != "" {
				continue
			}
		}
		for _, v := range vals {
			fmt.Fprintf(&reqBuf, "%s: %s\r\n", name, v)
		}
	}
	reqBuf.WriteString("\r\n")

	if _, err := upConn.Write(reqBuf.Bytes()); err != nil {
		http.Error(w, "upstream websocket write failed", http.StatusBadGateway)
		return
	}

	upReader := bufio.NewReader(upConn)
	resp, err := http.ReadResponse(upReader, r)
	if err != nil {
		http.Error(w, "upstream websocket handshake failed", http.StatusBadGateway)
		return
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		defer resp.Body.Close()
		for k, vals := range resp.Header {
			for _, v := range vals {
				w.Header().Add(k, v)
			}
		}
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
		return
	}
	// Handshake succeeded; clear deadline before splicing long-lived WebSocket tunnel.
	_ = upConn.SetDeadline(time.Time{})

	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "hijacking not supported", http.StatusInternalServerError)
		return
	}
	clientConn, clientBuf, err := hj.Hijack()
	if err != nil {
		return
	}

	if !g.trackWS(gen, clientConn) {
		_ = clientConn.Close()
		return
	}
	defer g.untrackWS(gen, clientConn)

	var respBuf bytes.Buffer
	respBuf.WriteString("HTTP/1.1 101 Switching Protocols\r\n")
	for k, vals := range resp.Header {
		for _, v := range vals {
			fmt.Fprintf(&respBuf, "%s: %s\r\n", k, v)
		}
	}
	respBuf.WriteString("\r\n")
	if _, err := clientConn.Write(respBuf.Bytes()); err != nil {
		return
	}

	// Flush any bytes already buffered by either side before splicing raw streams.
	if n := upReader.Buffered(); n > 0 {
		if pre, pErr := upReader.Peek(n); pErr == nil {
			if _, wErr := clientConn.Write(pre); wErr != nil {
				return
			}
		}
	}
	if n := clientBuf.Reader.Buffered(); n > 0 {
		if pre, pErr := clientBuf.Reader.Peek(n); pErr == nil {
			if _, wErr := upConn.Write(pre); wErr != nil {
				return
			}
		}
	}

	var wg sync.WaitGroup
	wg.Add(2)
	setHalfCloseDeadlines := func() {
		dl := time.Now().Add(2 * time.Second)
		_ = clientConn.SetDeadline(dl)
		_ = upConn.SetDeadline(dl)
	}
	go func() {
		defer wg.Done()
		_, _ = io.Copy(upConn, clientConn)
		closeWriteOrAll(upConn)
		setHalfCloseDeadlines()
	}()
	go func() {
		defer wg.Done()
		_, _ = io.Copy(clientConn, upConn)
		closeWriteOrAll(clientConn)
		setHalfCloseDeadlines()
	}()
	wg.Wait()
}

func closeWriteOrAll(c net.Conn) {
	type closeWriter interface {
		CloseWrite() error
	}
	if cw, ok := c.(closeWriter); ok {
		_ = cw.CloseWrite()
		return
	}
	_ = c.Close()
}

func (g *LoopbackGateway) dialUpstream(ctx context.Context, scheme, hostPort, serverName string) (net.Conn, error) {
	if g.wsDialer != nil {
		return g.wsDialer(ctx, scheme, hostPort, serverName)
	}
	dialer := &net.Dialer{Timeout: 10 * time.Second}
	if strings.EqualFold(scheme, "https") || strings.EqualFold(scheme, "wss") {
		td := &tls.Dialer{
			NetDialer: dialer,
			Config:    &tls.Config{ServerName: serverName},
		}
		return td.DialContext(ctx, "tcp", hostPort)
	}
	return dialer.DialContext(ctx, "tcp", hostPort)
}

func (g *LoopbackGateway) trackWS(gen uint64, conns ...io.Closer) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.generation != gen {
		return false
	}
	select {
	case <-g.stopCh:
		return false
	default:
	}
	set := g.activeWS[gen]
	if set == nil {
		set = make(map[io.Closer]struct{})
		g.activeWS[gen] = set
	}
	for _, c := range conns {
		set[c] = struct{}{}
	}
	return true
}

func (g *LoopbackGateway) untrackWS(gen uint64, conns ...io.Closer) {
	g.mu.Lock()
	defer g.mu.Unlock()
	set := g.activeWS[gen]
	if set == nil {
		return
	}
	for _, c := range conns {
		delete(set, c)
		_ = c.Close()
	}
	if len(set) == 0 {
		delete(g.activeWS, gen)
	}
}

func (g *LoopbackGateway) closeAllWS() {
	var toClose []io.Closer
	g.mu.Lock()
	for gen, set := range g.activeWS {
		for c := range set {
			toClose = append(toClose, c)
		}
		delete(g.activeWS, gen)
	}
	g.mu.Unlock()
	for _, c := range toClose {
		_ = c.Close()
	}
}

func (g *LoopbackGateway) handleIndex(w http.ResponseWriter, r *http.Request) {
	hubURL, _, _, _ := g.Target()
	if hubURL != "" {
		g.TriggerAssetSync(hubURL)
	}
	localMachineID := ""
	if hubURL != "" && g.getLocalMachineID != nil {
		localMachineID = strings.TrimSpace(g.getLocalMachineID(hubURL))
	}
	data := g.readIndexHTML(hubURL)
	if hubURL != "" || localMachineID != "" {
		data = injectHubOriginMeta(data, hubURL, localMachineID)
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	_, _ = w.Write(data)
}

func (g *LoopbackGateway) readIndexHTML(hubURL string) []byte {
	if hubURL != "" && g.cacheDir != "" {
		meta := g.loadHubMeta(hubURL)
		if meta.ActiveGen != "" {
			p := filepath.Join(g.hubCacheDir(hubURL), "gen-"+meta.ActiveGen, "index.html")
			if data, err := os.ReadFile(p); err == nil && len(data) > 0 {
				return data
			}
		}
	}
	if g.distFS != nil {
		if data, err := fs.ReadFile(g.distFS, "index.html"); err == nil && len(data) > 0 {
			return data
		}
	}
	return []byte(`<!doctype html><html><head><meta charset="utf-8"><title>hebi8/orbit</title></head><body><div id="root">Orbit offline shell</div></body></html>`)
}

func injectHubOriginMeta(indexHTML []byte, hubURL, localMachineID string) []byte {
	var buf bytes.Buffer
	if hubURL != "" {
		buf.WriteString(`<meta name="orbit-hub-origin" content="`)
		buf.WriteString(html.EscapeString(hubURL))
		buf.WriteString(`">`)
	}
	if mid := strings.TrimSpace(localMachineID); mid != "" {
		buf.WriteString(`<meta name="orbit-local-machine-id" content="`)
		buf.WriteString(html.EscapeString(mid))
		buf.WriteString(`">`)
	}
	metaTag := buf.Bytes()
	if len(metaTag) == 0 {
		return indexHTML
	}
	lower := bytes.ToLower(indexHTML)
	if idx := bytes.Index(lower, []byte("</head>")); idx >= 0 {
		out := make([]byte, 0, len(indexHTML)+len(metaTag)+1)
		out = append(out, indexHTML[:idx]...)
		out = append(out, metaTag...)
		out = append(out, indexHTML[idx:]...)
		return out
	}
	if idx := bytes.Index(lower, []byte("<head>")); idx >= 0 {
		pos := idx + len("<head>")
		out := make([]byte, 0, len(indexHTML)+len(metaTag)+1)
		out = append(out, indexHTML[:pos]...)
		out = append(out, metaTag...)
		out = append(out, indexHTML[pos:]...)
		return out
	}
	return indexHTML
}

func (g *LoopbackGateway) handleAsset(w http.ResponseWriter, r *http.Request) {
	rel, ok := cleanAssetRelPath(r.URL.Path)
	if !ok {
		http.Error(w, "invalid asset path", http.StatusBadRequest)
		return
	}
	hubURL, clientToken, _, isDevToken, _ := g.TargetWithCred()
	// 1 & 2: Active synced generation, then previous synced generation (1-gen retention).
	if hubURL != "" && g.cacheDir != "" {
		meta := g.loadHubMeta(hubURL)
		dir := g.hubCacheDir(hubURL)
		for _, gen := range []string{meta.ActiveGen, meta.PrevGen, "fallback"} {
			if gen == "" {
				continue
			}
			p := filepath.Join(dir, "gen-"+gen, "assets", filepath.FromSlash(rel))
			if data, err := os.ReadFile(p); err == nil {
				writeAssetResponse(w, rel, data, "public, max-age=31536000, immutable")
				return
			}
		}
	}
	// 3: Embedded web.DistFS() fallback.
	if g.distFS != nil {
		if data, err := fs.ReadFile(g.distFS, "assets/"+rel); err == nil {
			writeAssetResponse(w, rel, data, "public, max-age=3600")
			return
		}
	}
	// 4: On-demand upstream fetch-through (e.g. dynamic Shiki grammar chunks from a newer Hub).
	if hubURL != "" {
		data, err := g.fetchUpstreamAsset(r.Context(), hubURL, clientToken, isDevToken, rel)
		if err == nil {
			if g.cacheDir != "" {
				meta := g.loadHubMeta(hubURL)
				gen := meta.ActiveGen
				if gen == "" {
					gen = "fallback"
				}
				dest := filepath.Join(g.hubCacheDir(hubURL), "gen-"+gen, "assets", filepath.FromSlash(rel))
				if mkErr := os.MkdirAll(filepath.Dir(dest), 0o700); mkErr == nil {
					_ = writeFileAtomic(dest, data, 0o600)
				}
			}
			writeAssetResponse(w, rel, data, "public, max-age=31536000, immutable")
			return
		}
	}
	http.NotFound(w, r)
}

func (g *LoopbackGateway) handleStaticOrSPA(w http.ResponseWriter, r *http.Request) {
	clean := strings.TrimPrefix(path.Clean("/"+r.URL.Path), "/")
	if clean != "" && !strings.Contains(clean, "..") {
		hubURL, _, _, _ := g.Target()
		if hubURL != "" && g.cacheDir != "" {
			meta := g.loadHubMeta(hubURL)
			if meta.ActiveGen != "" {
				p := filepath.Join(g.hubCacheDir(hubURL), "gen-"+meta.ActiveGen, filepath.FromSlash(clean))
				if data, err := os.ReadFile(p); err == nil {
					writeAssetResponse(w, clean, data, "public, max-age=3600")
					return
				}
			}
		}
		if g.distFS != nil {
			if data, err := fs.ReadFile(g.distFS, clean); err == nil {
				writeAssetResponse(w, clean, data, "public, max-age=3600")
				return
			}
		}
	}
	// Unknown non-API extensionless navigation falls back to index.html.
	if path.Ext(clean) == "" {
		g.handleIndex(w, r)
		return
	}
	http.NotFound(w, r)
}

func writeAssetResponse(w http.ResponseWriter, name string, data []byte, cacheControl string) {
	if ct := detectAssetContentType(name); ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	if cacheControl != "" {
		w.Header().Set("Cache-Control", cacheControl)
	}
	_, _ = w.Write(data)
}

func detectAssetContentType(name string) string {
	switch strings.ToLower(path.Ext(name)) {
	case ".js", ".mjs":
		return "application/javascript; charset=utf-8"
	case ".css":
		return "text/css; charset=utf-8"
	case ".svg":
		return "image/svg+xml"
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".webp":
		return "image/webp"
	case ".ico":
		return "image/x-icon"
	case ".json", ".webmanifest":
		return "application/json; charset=utf-8"
	case ".woff2":
		return "font/woff2"
	case ".woff":
		return "font/woff"
	case ".html":
		return "text/html; charset=utf-8"
	default:
		return mime.TypeByExtension(path.Ext(name))
	}
}

func cleanAssetRelPath(urlPath string) (string, bool) {
	if strings.Contains(urlPath, "\\") || strings.Contains(urlPath, "\x00") {
		return "", false
	}
	if !strings.HasPrefix(urlPath, "/assets/") {
		return "", false
	}
	rawRel := strings.TrimPrefix(urlPath, "/assets/")
	if rawRel == "" {
		return "", false
	}
	for _, seg := range strings.Split(rawRel, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return "", false
		}
	}
	cleaned := strings.TrimPrefix(path.Clean("/"+rawRel), "/")
	if cleaned == "" || strings.HasPrefix(cleaned, "..") || strings.Contains(cleaned, "/..") {
		return "", false
	}
	return cleaned, true
}

func parseIndexAssetPaths(indexHTML []byte) []string {
	matches := assetAttrPattern.FindAllSubmatch(indexHTML, -1)
	seen := make(map[string]struct{}, len(matches))
	out := make([]string, 0, len(matches))
	for _, m := range matches {
		if len(m) < 2 {
			continue
		}
		p := string(m[1])
		rel, ok := cleanAssetRelPath(p)
		if !ok {
			continue
		}
		if _, dup := seen[rel]; dup {
			continue
		}
		seen[rel] = struct{}{}
		out = append(out, rel)
	}
	return out
}

func isValidAssetResponse(rel string, resp *http.Response) bool {
	if resp.StatusCode != http.StatusOK {
		return false
	}
	ext := strings.ToLower(path.Ext(rel))
	if ext == ".js" || ext == ".mjs" || ext == ".css" {
		ct := strings.ToLower(resp.Header.Get("Content-Type"))
		if strings.Contains(ct, "text/html") {
			return false
		}
	}
	return true
}

func callerBearerToken(h http.Header) string {
	auth := strings.TrimSpace(h.Get("Authorization"))
	if len(auth) <= len("Bearer ") {
		return ""
	}
	if !strings.EqualFold(auth[:len("Bearer ")], "Bearer ") {
		return ""
	}
	tok := strings.TrimSpace(auth[len("Bearer "):])
	if !strings.HasPrefix(tok, "ock_") {
		return ""
	}
	return tok
}

func applyUpstreamAuth(h http.Header, token string, isDevToken bool) {
	if isDevToken {
		h.Del("Authorization")
		h.Del("X-Forwarded-For")
		h.Del("X-Forwarded-Host")
		h.Del("X-Forwarded-Proto")
		h.Del("X-Real-Ip")
		h.Del("Forwarded")
		if token != "" {
			h.Set("X-Orbit-Dev-Token", token)
		}
		return
	}
	h.Del("X-Orbit-Dev-Token")
	if token != "" {
		h.Set("Authorization", "Bearer "+token)
	}
}

func (g *LoopbackGateway) assetSyncHTTPClient(expectedOrigin string) *http.Client {
	timeout := 20 * time.Second
	var transport http.RoundTripper
	if g.httpClient != nil {
		if g.httpClient.Timeout > 0 {
			timeout = g.httpClient.Timeout
		}
		transport = g.httpClient.Transport
	}
	return &http.Client{
		Timeout:   timeout,
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return fmt.Errorf("too many redirects")
			}
			if !sameOrigin(req.URL, expectedOrigin) {
				return fmt.Errorf("refusing cross-origin redirect to %s", req.URL.Host)
			}
			return nil
		},
	}
}

func readAllWithLimit(r io.Reader, maxBytes int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("response exceeds limit of %d bytes", maxBytes)
	}
	return data, nil
}

func hasLoopbackCompatMeta(lowerHTML []byte) bool {
	return bytes.Contains(lowerHTML, []byte(`name="orbit-loopback-compat"`)) ||
		bytes.Contains(lowerHTML, []byte(`name='orbit-loopback-compat'`))
}

func isValidOrbitIndexHTML(body []byte, assets []string) bool {
	lower := bytes.ToLower(body)
	if !bytes.Contains(lower, []byte(`id="root"`)) && !bytes.Contains(lower, []byte(`id='root'`)) {
		return false
	}
	if !hasLoopbackCompatMeta(lower) {
		return false
	}
	for _, rel := range assets {
		ext := strings.ToLower(path.Ext(rel))
		if ext == ".js" || ext == ".mjs" {
			return true
		}
	}
	return false
}

func (g *LoopbackGateway) fetchUpstreamAsset(ctx context.Context, hubURL, token string, isDevToken bool, rel string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(hubURL, "/")+"/assets/"+rel, nil)
	if err != nil {
		return nil, err
	}
	applyUpstreamAuth(req.Header, token, isDevToken)
	req.Header.Set("X-Orbit-Request", "1")
	resp, err := g.assetSyncHTTPClient(hubURL).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if !isValidAssetResponse(rel, resp) {
		return nil, fmt.Errorf("invalid asset response status=%d ct=%q for %s", resp.StatusCode, resp.Header.Get("Content-Type"), rel)
	}
	return readAllWithLimit(resp.Body, 32<<20)
}

func (g *LoopbackGateway) hubCacheDir(hubURL string) string {
	sum := sha256.Sum256([]byte(strings.ToLower(strings.TrimRight(hubURL, "/"))))
	return filepath.Join(g.cacheDir, "web-shell", hex.EncodeToString(sum[:]))
}

func (g *LoopbackGateway) loadHubMeta(hubURL string) hubAssetMeta {
	g.syncMu.Lock()
	defer g.syncMu.Unlock()
	if meta, ok := g.hubMetaCache[hubURL]; ok {
		return meta
	}
	var meta hubAssetMeta
	if raw, err := os.ReadFile(filepath.Join(g.hubCacheDir(hubURL), "meta.json")); err == nil {
		_ = json.Unmarshal(raw, &meta)
	}
	g.hubMetaCache[hubURL] = meta
	return meta
}

func (g *LoopbackGateway) saveHubMeta(hubURL string, meta hubAssetMeta) error {
	dir := g.hubCacheDir(hubURL)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	raw, err := json.Marshal(meta)
	if err != nil {
		return err
	}
	if err := writeFileAtomic(filepath.Join(dir, "meta.json"), raw, 0o600); err != nil {
		return err
	}
	g.syncMu.Lock()
	g.hubMetaCache[hubURL] = meta
	g.syncMu.Unlock()
	return nil
}

// TriggerAssetSync starts a non-blocking ETag-aware background sync of the Hub's web shell.
func (g *LoopbackGateway) TriggerAssetSync(hubURL string) {
	if g.cacheDir == "" || strings.TrimSpace(hubURL) == "" {
		return
	}
	select {
	case <-g.stopCh:
		return
	default:
	}
	norm := strings.TrimRight(strings.TrimSpace(hubURL), "/")
	g.syncMu.Lock()
	if g.syncInFlight[norm] {
		g.syncMu.Unlock()
		return
	}
	g.syncInFlight[norm] = true
	g.syncMu.Unlock()

	g.syncWG.Add(1)
	go func() {
		defer g.syncWG.Done()
		defer func() {
			g.syncMu.Lock()
			delete(g.syncInFlight, norm)
			g.syncMu.Unlock()
		}()
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		go func() {
			select {
			case <-g.stopCh:
				cancel()
			case <-ctx.Done():
			}
		}()
		_ = g.syncHubAssets(ctx, norm)
	}()
}

// SyncHubAssetsNow performs an immediate synchronous asset sync (useful in tests).
func (g *LoopbackGateway) SyncHubAssetsNow(ctx context.Context, hubURL string) error {
	if g.cacheDir == "" {
		return nil
	}
	return g.syncHubAssets(ctx, strings.TrimRight(strings.TrimSpace(hubURL), "/"))
}

func (g *LoopbackGateway) lockForHub(hubURL string) *sync.Mutex {
	g.syncMu.Lock()
	defer g.syncMu.Unlock()
	m := g.hubSyncLocks[hubURL]
	if m == nil {
		m = &sync.Mutex{}
		g.hubSyncLocks[hubURL] = m
	}
	return m
}

func (g *LoopbackGateway) syncHubAssets(ctx context.Context, hubURL string) error {
	hubMu := g.lockForHub(hubURL)
	hubMu.Lock()
	defer hubMu.Unlock()

	curHub, token, _, isDevToken, _ := g.TargetWithCred()
	if !sameOriginStrings(curHub, hubURL) {
		token = ""
		isDevToken = false
	}
	meta := g.loadHubMeta(hubURL)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, hubURL+"/index.html", nil)
	if err != nil {
		return err
	}
	if meta.ETag != "" && meta.ActiveGen != "" {
		req.Header.Set("If-None-Match", meta.ETag)
	}
	applyUpstreamAuth(req.Header, token, isDevToken)
	req.Header.Set("X-Orbit-Request", "1")
	resp, err := g.assetSyncHTTPClient(hubURL).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotModified {
		return nil
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("sync index.html: status %d", resp.StatusCode)
	}
	body, err := readAllWithLimit(resp.Body, 4<<20)
	if err != nil {
		return fmt.Errorf("sync index.html: %w", err)
	}
	assets := parseIndexAssetPaths(body)
	if !isValidOrbitIndexHTML(body, assets) {
		return errors.New("sync index.html: response is not a valid Orbit web shell")
	}

	sum := sha256.Sum256(body)
	genHash := hex.EncodeToString(sum[:8])
	newETag := strings.TrimSpace(resp.Header.Get("ETag"))

	if genHash == meta.ActiveGen && meta.ActiveGen != "" {
		if newETag != meta.ETag {
			meta.ETag = newETag
			meta.UpdatedAt = time.Now().UnixMilli()
			return g.saveHubMeta(hubURL, meta)
		}
		return nil
	}

	baseDir := g.hubCacheDir(hubURL)
	stageDir := filepath.Join(baseDir, "gen-"+genHash+".tmp")
	finalDir := filepath.Join(baseDir, "gen-"+genHash)
	_ = os.RemoveAll(stageDir)
	defer func() {
		_ = os.RemoveAll(stageDir)
	}()
	if err := os.MkdirAll(filepath.Join(stageDir, "assets"), 0o700); err != nil {
		return err
	}
	if err := writeFileAtomic(filepath.Join(stageDir, "index.html"), body, 0o600); err != nil {
		return err
	}

	for _, rel := range assets {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		dest := filepath.Join(stageDir, "assets", filepath.FromSlash(rel))
		// Reuse from active or previous generation if already downloaded.
		reused := false
		for _, existingGen := range []string{meta.ActiveGen, meta.PrevGen} {
			if existingGen == "" {
				continue
			}
			src := filepath.Join(baseDir, "gen-"+existingGen, "assets", filepath.FromSlash(rel))
			if data, rErr := os.ReadFile(src); rErr == nil {
				if mkErr := os.MkdirAll(filepath.Dir(dest), 0o700); mkErr == nil {
					if wErr := writeFileAtomic(dest, data, 0o600); wErr == nil {
						reused = true
						break
					}
				}
			}
		}
		if reused {
			continue
		}
		data, fErr := g.fetchUpstreamAsset(ctx, hubURL, token, isDevToken, rel)
		if fErr != nil {
			return fmt.Errorf("sync asset %s: %w", rel, fErr)
		}
		if err := os.MkdirAll(filepath.Dir(dest), 0o700); err != nil {
			return err
		}
		if err := writeFileAtomic(dest, data, 0o600); err != nil {
			return err
		}
	}

	if _, err := os.Stat(finalDir); err != nil {
		if err := os.Rename(stageDir, finalDir); err != nil {
			return err
		}
	}

	nextMeta := hubAssetMeta{
		ETag:      newETag,
		ActiveGen: genHash,
		PrevGen:   meta.ActiveGen,
		UpdatedAt: time.Now().UnixMilli(),
	}
	if err := g.saveHubMeta(hubURL, nextMeta); err != nil {
		return err
	}
	pruneOldGenerations(baseDir, nextMeta.ActiveGen, nextMeta.PrevGen)
	return nil
}

func pruneOldGenerations(baseDir, activeGen, prevGen string) {
	entries, err := os.ReadDir(baseDir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		name := entry.Name()
		if !entry.IsDir() || !strings.HasPrefix(name, "gen-") {
			continue
		}
		gen := strings.TrimPrefix(name, "gen-")
		if gen == activeGen || gen == prevGen || gen == "fallback" {
			continue
		}
		_ = os.RemoveAll(filepath.Join(baseDir, name))
	}
}

func stripGatewayCookie(raw string) string {
	if raw == "" {
		return ""
	}
	parts := strings.Split(raw, ";")
	kept := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		name, _, _ := strings.Cut(p, "=")
		if strings.TrimSpace(name) == desktopGatewayCookieName {
			continue
		}
		kept = append(kept, p)
	}
	return strings.Join(kept, "; ")
}

func writeFileAtomic(dest string, data []byte, perm os.FileMode) error {
	f, err := os.CreateTemp(filepath.Dir(dest), filepath.Base(dest)+".*.tmp")
	if err != nil {
		return err
	}
	tmpName := f.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if perm != 0 && perm != 0o600 {
		if err := os.Chmod(tmpName, perm); err != nil {
			return err
		}
	}
	if err := os.Rename(tmpName, dest); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func gatewayRandomHex(nBytes int) (string, error) {
	b := make([]byte, nBytes)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func isArmPath(p string) bool {
	return p == "/arm" || strings.HasPrefix(p, "/arm/")
}

// resolveGatewayArmExternalURL intercepts navigations or popups targeting the
// internal loopback gateway's /arm or /arm/* paths, rewrites the origin to the
// real Hub URL (canonicalizing 127.0.0.1/::1 loopback hosts to localhost for
// WebAuthn compatibility), and returns (externalURL, true).
func resolveGatewayArmExternalURL(targetURL, gatewayOrigin, hubURL string) (string, bool) {
	if strings.TrimSpace(gatewayOrigin) == "" || !sameOriginStrings(targetURL, gatewayOrigin) {
		return "", false
	}
	u, err := url.Parse(strings.TrimSpace(targetURL))
	if err != nil || !isArmPath(u.Path) {
		return "", false
	}
	hub := strings.TrimSpace(hubURL)
	if hub == "" {
		return "", false
	}
	hu, err := url.Parse(hub)
	if err != nil || hu.Scheme == "" || hu.Host == "" {
		return "", false
	}
	host := hu.Hostname()
	port := hu.Port()
	if host == "127.0.0.1" || host == "::1" || host == "0.0.0.0" {
		if port != "" {
			hu.Host = "localhost:" + port
		} else {
			hu.Host = "localhost"
		}
	}
	out := &url.URL{
		Scheme:   hu.Scheme,
		Host:     hu.Host,
		Path:     u.Path,
		RawPath:  u.RawPath,
		RawQuery: u.RawQuery,
		Fragment: u.Fragment,
	}
	return out.String(), true
}
