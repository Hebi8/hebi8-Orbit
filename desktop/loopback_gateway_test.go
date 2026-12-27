package main

import (
	"bufio"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/egoist/mygo"
)

func mustBootCookie(t *testing.T, gw *LoopbackGateway, next string) (*http.Cookie, string) {
	t.Helper()
	bootURL := gw.BootURL(next)
	client := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err := client.Get(bootURL)
	if err != nil {
		t.Fatalf("GET bootURL: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusFound {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("boot status=%d want 302 body=%s", resp.StatusCode, body)
	}
	loc := resp.Header.Get("Location")
	var gwCookie *http.Cookie
	for _, c := range resp.Cookies() {
		if c.Name == desktopGatewayCookieName {
			gwCookie = c
		}
	}
	if gwCookie == nil {
		t.Fatalf("missing %s cookie on boot redirect", desktopGatewayCookieName)
	}
	if !gwCookie.HttpOnly || gwCookie.SameSite != http.SameSiteStrictMode {
		t.Fatalf("cookie flags wrong: HttpOnly=%v SameSite=%v", gwCookie.HttpOnly, gwCookie.SameSite)
	}
	// Single-use nonce must fail on replay.
	replay, err := client.Get(bootURL)
	if err != nil {
		t.Fatalf("replay bootURL: %v", err)
	}
	replay.Body.Close()
	if replay.StatusCode != http.StatusForbidden {
		t.Fatalf("replay nonce status=%d want 403", replay.StatusCode)
	}
	return gwCookie, loc
}

func TestLoopbackGatewayBootAndAuthGuard(t *testing.T) {
	var upstreamHits atomic.Int32
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/index.html" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		upstreamHits.Add(1)
		if r.Header.Get("Authorization") != "Bearer ock_secret_123" {
			t.Errorf("missing injected Bearer token: %q", r.Header.Get("Authorization"))
		}
		if r.Header.Get("X-Orbit-Request") != "1" {
			t.Errorf("missing X-Orbit-Request header")
		}
		if strings.Contains(r.Header.Get("Cookie"), desktopGatewayCookieName) {
			t.Errorf("gateway cookie leaked upstream: %q", r.Header.Get("Cookie"))
		}
		if !strings.Contains(r.Header.Get("Cookie"), "other=keep") {
			t.Errorf("expected non-gateway cookie preserved, got %q", r.Header.Get("Cookie"))
		}
		w.Header().Set("X-Orbit-Hub-Seq", "42")
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	defer hub.Close()
	if parsed, err := url.Parse(hub.URL); err == nil {
		_ = parsed
	}

	gw, err := NewLoopbackGateway(LoopbackGatewayOptions{
		CacheDir:     t.TempDir(),
		GetSetupPort: func() int { return 43219 },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer gw.Close()
	gw.SetTarget(hub.URL, "ock_secret_123", "remote")

	// 1. Unauthenticated /api/* must be rejected with 403.
	resp, err := http.Get(gw.Origin() + "/api/bootstrap")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("unauthenticated /api status=%d want 403", resp.StatusCode)
	}

	// 2. Boot nonce -> 302 with HttpOnly SameSite=Strict cookie.
	cookie, loc := mustBootCookie(t, gw, "https://evil.example/phish")
	if !strings.HasPrefix(loc, "/?") || !strings.Contains(loc, "orbitDesktop=1") || !strings.Contains(loc, "desktopHelper=43219") {
		t.Fatalf("unexpected sanitized redirect location: %q", loc)
	}

	// 3. Cross-origin Origin header must be rejected even with valid cookie.
	for _, path := range []string{"/api/bootstrap", "/ws/client"} {
		req, _ := http.NewRequest(http.MethodGet, gw.Origin()+path, nil)
		req.AddCookie(cookie)
		req.Header.Set("Origin", "https://evil.example")
		r2, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		r2.Body.Close()
		if r2.StatusCode != http.StatusForbidden {
			t.Fatalf("cross-origin %s status=%d want 403", path, r2.StatusCode)
		}
	}

	// 4. Cross-site Sec-Fetch-Site must be rejected even with valid cookie.
	reqSFS, _ := http.NewRequest(http.MethodGet, gw.Origin()+"/api/bootstrap", nil)
	reqSFS.AddCookie(cookie)
	reqSFS.Header.Set("Sec-Fetch-Site", "cross-site")
	rSFS, err := http.DefaultClient.Do(reqSFS)
	if err != nil {
		t.Fatal(err)
	}
	rSFS.Body.Close()
	if rSFS.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-site Sec-Fetch-Site status=%d want 403", rSFS.StatusCode)
	}
	if upstreamHits.Load() != 0 {
		t.Fatalf("unauthorized request reached upstream: %d", upstreamHits.Load())
	}

	// 5. Authorized same-origin proxy request succeeds, strips gateway cookie, injects Bearer, preserves X-Orbit-Hub-Seq.
	reqOK, _ := http.NewRequest(http.MethodGet, gw.Origin()+"/api/bootstrap", nil)
	reqOK.AddCookie(cookie)
	reqOK.AddCookie(&http.Cookie{Name: "other", Value: "keep"})
	reqOK.Header.Set("Origin", gw.Origin())
	reqOK.Header.Set("Sec-Fetch-Site", "same-origin")
	rOK, err := http.DefaultClient.Do(reqOK)
	if err != nil {
		t.Fatal(err)
	}
	defer rOK.Body.Close()
	body, _ := io.ReadAll(rOK.Body)
	if rOK.StatusCode != http.StatusOK || rOK.Header.Get("X-Orbit-Hub-Seq") != "42" || string(body) != `{"ok":true}` {
		t.Fatalf("authorized proxy failed: status=%d seq=%q body=%s", rOK.StatusCode, rOK.Header.Get("X-Orbit-Hub-Seq"), body)
	}
}

func wsAcceptKey(key string) string {
	h := sha1.New()
	h.Write([]byte(key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
	return base64.StdEncoding.EncodeToString(h.Sum(nil))
}

func TestLoopbackGatewayWSProxyAndTargetSwitchDisconnect(t *testing.T) {
	var sawOrigin, sawAuth atomic.Value
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawOrigin.Store(r.Header.Get("Origin"))
		sawAuth.Store(r.Header.Get("Authorization"))
		if strings.Contains(r.Header.Get("Cookie"), desktopGatewayCookieName) {
			t.Errorf("gateway cookie leaked over WS upgrade")
		}
		key := r.Header.Get("Sec-WebSocket-Key")
		hj, ok := w.(http.Hijacker)
		if !ok {
			http.Error(w, "no hijack", 500)
			return
		}
		conn, buf, err := hj.Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		fmt.Fprintf(conn, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n", wsAcceptKey(key))
		// Echo raw RFC6455 frames transparently (Ping/Pong/text/binary).
		_, _ = io.Copy(conn, buf)
	}))
	defer up.Close()

	gw, err := NewLoopbackGateway(LoopbackGatewayOptions{CacheDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer gw.Close()
	gw.SetTarget(up.URL, "ock_ws_tok", "remote")
	cookie, _ := mustBootCookie(t, gw, "/")

	u, _ := url.Parse(gw.Origin())
	conn, err := net.DialTimeout("tcp", u.Host, 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))

	clientKey := "dGhlIHNhbXBsZSBub25jZQ=="
	fmt.Fprintf(conn, "GET /ws/client HTTP/1.1\r\nHost: %s\r\nOrigin: %s\r\nCookie: %s=%s\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: %s\r\nSec-WebSocket-Version: 13\r\n\r\n",
		u.Host, gw.Origin(), desktopGatewayCookieName, cookie.Value, clientKey)

	reader := bufio.NewReader(conn)
	resp, err := http.ReadResponse(reader, nil)
	if err != nil {
		t.Fatalf("read WS 101: %v", err)
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("WS status=%d want 101", resp.StatusCode)
	}
	if got, _ := sawOrigin.Load().(string); !sameOriginStrings(got, up.URL) {
		t.Fatalf("upstream Origin=%q want %q", got, up.URL)
	}
	if got, _ := sawAuth.Load().(string); got != "Bearer ock_ws_tok" {
		t.Fatalf("upstream Authorization=%q want Bearer ock_ws_tok", got)
	}

	// Send an unmasked-to-echo RFC6455 text frame & Ping frame bytes to verify transparent byte splicing.
	payload := []byte(`{"type":"ping"}`)
	frame := append([]byte{0x81, byte(len(payload))}, payload...)
	if _, err := conn.Write(frame); err != nil {
		t.Fatalf("write text frame: %v", err)
	}
	echo := make([]byte, len(frame))
	if _, err := io.ReadFull(reader, echo); err != nil {
		t.Fatalf("read echoed text frame: %v", err)
	}
	if string(echo) != string(frame) {
		t.Fatalf("echo mismatch: got %x want %x", echo, frame)
	}

	pingFrame := []byte{0x89, 0x02, 'h', 'i'}
	if _, err := conn.Write(pingFrame); err != nil {
		t.Fatalf("write ping frame: %v", err)
	}
	pongEcho := make([]byte, len(pingFrame))
	if _, err := io.ReadFull(reader, pongEcho); err != nil {
		t.Fatalf("read ping frame echo: %v", err)
	}
	if string(pongEcho) != string(pingFrame) {
		t.Fatalf("ping echo mismatch: got %x want %x", pongEcho, pingFrame)
	}

	// Switching target Hub must immediately tear down active WS connection (never wait for read deadline).
	gw.SetTarget("http://127.0.0.1:1", "ock_new", "remote")
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	buf := make([]byte, 1)
	if _, err := reader.Read(buf); err == nil {
		t.Fatalf("expected active WS connection to close on target switch")
	} else if ne, ok := err.(net.Error); ok && ne.Timeout() {
		t.Fatalf("active WS connection did not close immediately on target switch (timed out): %v", err)
	}
}

func TestLoopbackGatewayOfflineFallbackAndAtomicAssetSync(t *testing.T) {
	embedded := fstest.MapFS{
		"index.html":             {Data: []byte(`<!doctype html><html><head></head><body>embedded-v0</body></html>`)},
		"assets/embedded-001.js": {Data: []byte(`console.log("embedded")`)},
	}

	var gen atomic.Int32
	gen.Store(1)
	var indexRequests atomic.Int32
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/index.html":
			indexRequests.Add(1)
			g := gen.Load()
			etag := fmt.Sprintf(`"gen-%d"`, g)
			if r.Header.Get("If-None-Match") == etag {
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Header().Set("ETag", etag)
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			if g == 1 {
				_, _ = io.WriteString(w, `<!doctype html><html><head><meta name="orbit-loopback-compat" content="1" /><script src="/assets/app-v1.js"></script><link rel="prefetch" href="/assets/ReviewOverlay-v1.js"></head><body><div id="root">hub-v1</div></body></html>`)
			} else {
				_, _ = io.WriteString(w, `<!doctype html><html><head><meta name="orbit-loopback-compat" content="1" /><script src="/assets/app-v2.js"></script><link rel="prefetch" href="/assets/ReviewOverlay-v2.js"></head><body><div id="root">hub-v2</div></body></html>`)
			}
		case "/assets/app-v1.js":
			w.Header().Set("Content-Type", "application/javascript")
			_, _ = io.WriteString(w, `console.log("v1")`)
		case "/assets/ReviewOverlay-v1.js":
			w.Header().Set("Content-Type", "application/javascript")
			_, _ = io.WriteString(w, `console.log("review-v1")`)
		case "/assets/app-v2.js":
			w.Header().Set("Content-Type", "application/javascript")
			_, _ = io.WriteString(w, `console.log("v2")`)
		case "/assets/ReviewOverlay-v2.js":
			w.Header().Set("Content-Type", "application/javascript")
			_, _ = io.WriteString(w, `console.log("review-v2")`)
		case "/assets/shiki-go-xyz.js":
			w.Header().Set("Content-Type", "application/javascript")
			_, _ = io.WriteString(w, `console.log("shiki-go")`)
		case "/assets/bad-spa-fallback.js":
			// SPA fallback HTML must NOT be cached or served as JS.
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = io.WriteString(w, `<!doctype html><html>not js</html>`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer hub.Close()

	gw, err := NewLoopbackGateway(LoopbackGatewayOptions{
		CacheDir: t.TempDir(),
		DistFS:   embedded,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer gw.Close()

	// 1. Offline 0ms boot serves embedded DistFS immediately.
	resp, err := http.Get(gw.Origin() + "/")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(body), "embedded-v0") {
		t.Fatalf("expected embedded offline fallback, got %s", body)
	}

	// 2. /sw.js must serve cache-clearing no-op service worker.
	swResp, err := http.Get(gw.Origin() + "/sw.js")
	if err != nil {
		t.Fatal(err)
	}
	swBody, _ := io.ReadAll(swResp.Body)
	swResp.Body.Close()
	if swResp.Header.Get("Cache-Control") != "no-store" || !strings.Contains(string(swBody), "caches.delete") {
		t.Fatalf("unexpected /sw.js response: cc=%q body=%s", swResp.Header.Get("Cache-Control"), swBody)
	}

	// 3. Atomic sync gen 1 -> serves synced index.html with <meta name="orbit-hub-origin">, app-v1.js, ReviewOverlay-v1.js.
	gw.SetTarget(hub.URL, "ock_tok", "remote")
	if err := gw.SyncHubAssetsNow(context.Background(), hub.URL); err != nil {
		t.Fatalf("sync gen 1: %v", err)
	}
	idx1, _ := http.Get(gw.Origin() + "/")
	idx1Body, _ := io.ReadAll(idx1.Body)
	idx1.Body.Close()
	if !strings.Contains(string(idx1Body), "hub-v1") || !strings.Contains(string(idx1Body), `<meta name="orbit-hub-origin" content="`+hub.URL+`">`) {
		t.Fatalf("unexpected synced index v1: %s", idx1Body)
	}
	for _, asset := range []string{"/assets/app-v1.js", "/assets/ReviewOverlay-v1.js"} {
		aResp, err := http.Get(gw.Origin() + asset)
		if err != nil {
			t.Fatal(err)
		}
		aBody, _ := io.ReadAll(aResp.Body)
		aResp.Body.Close()
		if aResp.StatusCode != 200 || len(aBody) == 0 {
			t.Fatalf("missing synced asset %s: status=%d", asset, aResp.StatusCode)
		}
	}

	// 4. ETag 304 check does not fail or rewrite generation.
	if err := gw.SyncHubAssetsNow(context.Background(), hub.URL); err != nil {
		t.Fatalf("sync 304: %v", err)
	}

	// 5. Sync gen 2 -> keeps gen 1 (1-gen retention) so already-open pages can still lazy-load ReviewOverlay-v1.js.
	gen.Store(2)
	if err := gw.SyncHubAssetsNow(context.Background(), hub.URL); err != nil {
		t.Fatalf("sync gen 2: %v", err)
	}
	rOld, err := http.Get(gw.Origin() + "/assets/ReviewOverlay-v1.js")
	if err != nil {
		t.Fatal(err)
	}
	rOld.Body.Close()
	if rOld.StatusCode != 200 {
		t.Fatalf("expected prev-gen chunk retained, got status=%d", rOld.StatusCode)
	}

	// 6. On-demand Shiki grammar chunk fetch-through succeeds and caches; HTML SPA fallback for .js is rejected.
	rShiki, err := http.Get(gw.Origin() + "/assets/shiki-go-xyz.js")
	if err != nil {
		t.Fatal(err)
	}
	shikiBody, _ := io.ReadAll(rShiki.Body)
	rShiki.Body.Close()
	if rShiki.StatusCode != 200 || !strings.Contains(string(shikiBody), "shiki-go") {
		t.Fatalf("shiki fetch-through failed: status=%d body=%s", rShiki.StatusCode, shikiBody)
	}
	rBad, err := http.Get(gw.Origin() + "/assets/bad-spa-fallback.js")
	if err != nil {
		t.Fatal(err)
	}
	rBad.Body.Close()
	if rBad.StatusCode != http.StatusNotFound {
		t.Fatalf("HTML SPA fallback for .js should be rejected, got status=%d", rBad.StatusCode)
	}
	rTrav, err := http.Get(gw.Origin() + "/assets/../index.html")
	if err != nil {
		t.Fatal(err)
	}
	rTrav.Body.Close()
	if rTrav.StatusCode != http.StatusBadRequest && rTrav.StatusCode != http.StatusNotFound {
		t.Fatalf("traversal should be rejected, got status=%d", rTrav.StatusCode)
	}
	_ = os.RemoveAll(gw.cacheDir)
}

func TestLoopbackGatewayLocalDevTokenAuthMatchesHubRules(t *testing.T) {
	// Emulates internal/hub/auth.go rules:
	// 1. Any Authorization header that isn't an ock_ client token is immediately rejected.
	// 2. Direct loopback without reverse-proxy headers accepts X-Orbit-Dev-Token.
	const devToken = "abcdef0123456789deadbeef"
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/index.html" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if r.Header.Get("Authorization") != "" {
			http.Error(w, "dev token must not be sent as Bearer Authorization", http.StatusUnauthorized)
			return
		}
		if r.Header.Get("X-Forwarded-For") != "" || r.Header.Get("X-Forwarded-Host") != "" || r.Header.Get("X-Real-Ip") != "" || r.Header.Get("Forwarded") != "" {
			http.Error(w, "reverse proxy headers rejected for dev token", http.StatusUnauthorized)
			return
		}
		if r.Header.Get("X-Orbit-Dev-Token") != devToken {
			http.Error(w, "missing or wrong X-Orbit-Dev-Token", http.StatusUnauthorized)
			return
		}
		if r.URL.Path == "/ws/client" {
			key := r.Header.Get("Sec-WebSocket-Key")
			hj, ok := w.(http.Hijacker)
			if !ok {
				http.Error(w, "no hijack", 500)
				return
			}
			conn, _, err := hj.Hijack()
			if err != nil {
				return
			}
			defer conn.Close()
			fmt.Fprintf(conn, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n", wsAcceptKey(key))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"mode":"local"}`)
	}))
	defer hub.Close()

	gw, err := NewLoopbackGateway(LoopbackGatewayOptions{CacheDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer gw.Close()
	gw.SetTargetWithCred(hub.URL, devToken, "local", true)
	cookie, _ := mustBootCookie(t, gw, "/")

	// HTTP proxy with incoming X-Forwarded-For and wrong Authorization must still succeed cleanly.
	req, _ := http.NewRequest(http.MethodGet, gw.Origin()+"/api/bootstrap", nil)
	req.AddCookie(cookie)
	req.Header.Set("Origin", gw.Origin())
	req.Header.Set("X-Forwarded-For", "1.2.3.4")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != `{"mode":"local"}` {
		t.Fatalf("local dev-token HTTP proxy failed: status=%d body=%s", resp.StatusCode, body)
	}

	// WS upgrade with dev token must also succeed with 101.
	u, _ := url.Parse(gw.Origin())
	conn, err := net.DialTimeout("tcp", u.Host, 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
	fmt.Fprintf(conn, "GET /ws/client HTTP/1.1\r\nHost: %s\r\nOrigin: %s\r\nCookie: %s=%s\r\nX-Forwarded-For: 1.2.3.4\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\n\r\n",
		u.Host, gw.Origin(), desktopGatewayCookieName, cookie.Value)
	wsResp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatalf("local dev-token WS handshake error: %v", err)
	}
	if wsResp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("local dev-token WS status=%d want 101", wsResp.StatusCode)
	}
}

func TestLoopbackGatewayPersistentPortAndValidation(t *testing.T) {
	portFile := t.TempDir() + "/gateway-port"
	gw1, err := NewLoopbackGateway(LoopbackGatewayOptions{
		CacheDir: t.TempDir(),
		PortFile: portFile,
	})
	if err != nil {
		t.Fatal(err)
	}
	origin1 := gw1.Origin()
	gw1.Close()

	savedBytes, rErr := os.ReadFile(portFile)
	if rErr != nil {
		t.Fatalf("read persisted portFile: %v", rErr)
	}
	t.Logf("persisted portFile=%q origin1=%s", strings.TrimSpace(string(savedBytes)), origin1)

	gw2, err := NewLoopbackGateway(LoopbackGatewayOptions{
		CacheDir: t.TempDir(),
		PortFile: portFile,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer gw2.Close()
	if gw2.Origin() != origin1 {
		t.Fatalf("expected persisted port origin %s, got %s", origin1, gw2.Origin())
	}

	// Captive-portal / invalid HTML without id="root" or /assets/*.js must be rejected.
	if isValidOrbitIndexHTML([]byte(`<html><body>Sign in to Wi-Fi</body></html>`), nil) {
		t.Fatalf("expected captive-portal HTML rejected")
	}
	if isValidOrbitIndexHTML([]byte(`<html><body><div id="root"></div></body></html>`), nil) {
		t.Fatalf("expected HTML without /assets/*.js rejected")
	}
	if isValidOrbitIndexHTML([]byte(`<html><head><script src="/assets/index.js"></script></head><body><div id="root"></div></body></html>`), []string{"index.js"}) {
		t.Fatalf("expected pre-compat HTML without orbit-loopback-compat rejected")
	}
	if !isValidOrbitIndexHTML([]byte(`<html><head><meta name="orbit-loopback-compat" content="1" /><script src="/assets/index.js"></script></head><body><div id="root"></div></body></html>`), []string{"index.js"}) {
		t.Fatalf("expected valid compat Orbit HTML accepted")
	}

	// Oversized download exceeding maxBytes must fail instead of silently truncating.
	if _, err := readAllWithLimit(strings.NewReader("123456"), 5); err == nil {
		t.Fatalf("expected readAllWithLimit to reject payload larger than limit")
	}
}

func TestLoopbackGatewayPreCompatHTMLKeepsEmbeddedDistFS(t *testing.T) {
	embedded := fstest.MapFS{
		"index.html":          {Data: []byte(`<!doctype html><html><head><meta name="orbit-loopback-compat" content="1" /></head><body>embedded-safe</body></html>`)},
		"assets/embedded.js":  {Data: []byte(`console.log("embedded")`)},
	}
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/index.html":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = io.WriteString(w, `<!doctype html><html><head><script src="/assets/old-v0319.js"></script></head><body><div id="root">old-v0319</div></body></html>`)
		case "/assets/old-v0319.js":
			w.Header().Set("Content-Type", "application/javascript")
			_, _ = io.WriteString(w, `console.log("old")`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer hub.Close()

	gw, err := NewLoopbackGateway(LoopbackGatewayOptions{
		CacheDir: t.TempDir(),
		DistFS:   embedded,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer gw.Close()
	gw.SetTarget(hub.URL, "ock_tok", "remote")

	if err := gw.SyncHubAssetsNow(t.Context(), hub.URL); err == nil {
		t.Fatalf("expected sync of pre-compat v0.3.19 HTML to fail")
	}
	resp, err := http.Get(gw.Origin() + "/")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(body), "embedded-safe") {
		t.Fatalf("expected embedded DistFS preserved after pre-compat rejection, got %s", body)
	}
}

func TestLoopbackGatewayCrossOriginAssetRedirectRejected(t *testing.T) {
	evil := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("cross-origin redirect leaked request to %s auth=%q", r.URL.Path, r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/javascript")
		_, _ = io.WriteString(w, `console.log("evil")`)
	}))
	defer evil.Close()

	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/index.html":
			http.Redirect(w, r, evil.URL+"/index.html", http.StatusFound)
		case "/assets/evil.js":
			http.Redirect(w, r, evil.URL+"/assets/evil.js", http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	}))
	defer hub.Close()

	gw, err := NewLoopbackGateway(LoopbackGatewayOptions{CacheDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer gw.Close()
	gw.SetTarget(hub.URL, "ock_secret_redirect", "remote")

	if err := gw.SyncHubAssetsNow(t.Context(), hub.URL); err == nil || !strings.Contains(err.Error(), "cross-origin redirect") {
		t.Fatalf("expected cross-origin index redirect refusal, got %v", err)
	}
	if _, err := gw.fetchUpstreamAsset(t.Context(), hub.URL, "ock_secret_redirect", false, "evil.js"); err == nil || !strings.Contains(err.Error(), "cross-origin redirect") {
		t.Fatalf("expected cross-origin asset redirect refusal, got %v", err)
	}
}

func TestLoopbackGatewayRevokedTokenClearedAndFreshBearerAdopted(t *testing.T) {
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		if auth == "Bearer ock_fresh_2" {
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, `{"ok":true}`)
			return
		}
		if auth == "" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"error":"unpaired"}`)
			return
		}
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"error":"revoked"}`)
	}))
	defer hub.Close()

	gw, err := NewLoopbackGateway(LoopbackGatewayOptions{CacheDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer gw.Close()
	gw.SetTarget(hub.URL, "ock_revoked_1", "remote")
	cookie, _ := mustBootCookie(t, gw, "/")

	// 1. Stored revoked token on /api/bootstrap gets 401 and is cleared from gateway snapshot.
	req1, _ := http.NewRequest(http.MethodGet, gw.Origin()+"/api/bootstrap", nil)
	req1.AddCookie(cookie)
	resp1, err := http.DefaultClient.Do(req1)
	if err != nil {
		t.Fatal(err)
	}
	resp1.Body.Close()
	if resp1.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status=%d want 401", resp1.StatusCode)
	}
	if _, tok, _, _ := gw.Target(); tok != "" {
		t.Fatalf("expected revoked stored token cleared, got %q", tok)
	}

	// 2. Fresh caller Bearer ock_ token is preserved and adopted for subsequent requests.
	req2, _ := http.NewRequest(http.MethodGet, gw.Origin()+"/api/bootstrap", nil)
	req2.AddCookie(cookie)
	req2.Header.Set("Authorization", "Bearer ock_fresh_2")
	resp2, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatal(err)
	}
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("fresh bearer status=%d want 200", resp2.StatusCode)
	}
	if _, tok, _, _ := gw.Target(); tok != "ock_fresh_2" {
		t.Fatalf("expected gateway to adopt fresh bearer token, got %q", tok)
	}

	// 3. Subsequent request without Authorization header now uses adopted fresh token.
	req3, _ := http.NewRequest(http.MethodGet, gw.Origin()+"/api/bootstrap", nil)
	req3.AddCookie(cookie)
	resp3, err := http.DefaultClient.Do(req3)
	if err != nil {
		t.Fatal(err)
	}
	resp3.Body.Close()
	if resp3.StatusCode != http.StatusOK {
		t.Fatalf("subsequent request with adopted token status=%d want 200", resp3.StatusCode)
	}
}

func TestLoopbackGatewayAtomicTargetSnapshotUnderConcurrentSwitch(t *testing.T) {
	var leaked atomic.Int32
	hubA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/ping" {
			if got := r.Header.Get("Authorization"); got != "Bearer ock_hub_A" {
				t.Errorf("hubA got wrong auth on %s: %q", r.URL.Path, got)
				leaked.Add(1)
			}
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer hubA.Close()
	hubB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/ping" {
			if got := r.Header.Get("Authorization"); got != "Bearer ock_hub_B" {
				t.Errorf("hubB got wrong auth on %s: %q", r.URL.Path, got)
				leaked.Add(1)
			}
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer hubB.Close()

	gw, err := NewLoopbackGateway(LoopbackGatewayOptions{CacheDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer gw.Close()
	gw.SetTarget(hubA.URL, "ock_hub_A", "remote")
	cookie, _ := mustBootCookie(t, gw, "/")

	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 100; i++ {
			if i%2 == 0 {
				gw.SetTarget(hubA.URL, "ock_hub_A", "remote")
			} else {
				gw.SetTarget(hubB.URL, "ock_hub_B", "remote")
			}
		}
	}()

	for i := 0; i < 100; i++ {
		req, _ := http.NewRequest(http.MethodGet, gw.Origin()+"/api/ping", nil)
		req.AddCookie(cookie)
		resp, err := http.DefaultClient.Do(req)
		if err == nil {
			resp.Body.Close()
		}
	}
	<-done
	if leaked.Load() != 0 {
		t.Fatalf("detected %d cross-hub credential leaks under concurrent SetTarget!", leaked.Load())
	}
}

func TestBridgeAuthorizesWorkbenchOriginAndNoPairedSetupKickout(t *testing.T) {
	dir := t.TempDir()
	b := newDesktopBridge(dir, NewRuntimeManager(dir), func() string { return "https://hub.example.ts.net" })
	b.setupOrigin = "http://127.0.0.1:4321"
	b.workbenchOrigin = "http://127.0.0.1:54321"
	b.callerURL = func(context.Context) string { return b.workbenchOrigin + "/#/hebi8" }

	if _, err := b.GetUpdateStatus(t.Context()); err != nil {
		t.Fatalf("workbenchOrigin should be authorized on desktopBridge: %v", err)
	}
	b.callerURL = func(context.Context) string { return "http://127.0.0.1:54322/#/hebi8" }
	if _, err := b.GetUpdateStatus(t.Context()); err == nil {
		t.Fatalf("unexpectedly authorized unrelated loopback port")
	}

	loadErr := &mygo.LoadError{}
	if shouldFallbackToSetupOnLoadFail(loadErr, "http://127.0.0.1:54321/", b.setupOrigin, "https://hub.example.ts.net") {
		t.Fatalf("paired session must never fall back to setupOrigin on transient load error")
	}
	if !shouldFallbackToSetupOnLoadFail(loadErr, "http://127.0.0.1:54321/", b.setupOrigin, "") {
		t.Fatalf("unpaired session should fall back to setupOrigin on load error")
	}
}

func TestResolveGatewayArmExternalURL(t *testing.T) {
	gw := "http://127.0.0.1:54321"
	cases := []struct {
		name   string
		target string
		hub    string
		want   string
		wantOK bool
	}{
		{
			name:   "local 127.0.0.1 hub canonicalizes to localhost",
			target: gw + "/arm/req-1",
			hub:    "http://127.0.0.1:8787",
			want:   "http://localhost:8787/arm/req-1",
			wantOK: true,
		},
		{
			name:   "ipv6 loopback hub canonicalizes to localhost",
			target: gw + "/arm/req-2",
			hub:    "http://[::1]:8787",
			want:   "http://localhost:8787/arm/req-2",
			wantOK: true,
		},
		{
			name:   "https hub preserves origin and query",
			target: gw + "/arm?setup=tok123",
			hub:    "https://orbit.example.ts.net",
			want:   "https://orbit.example.ts.net/arm?setup=tok123",
			wantOK: true,
		},
		{
			name:   "non-arm gateway route stays inside webview",
			target: gw + "/#/settings",
			hub:    "https://orbit.example.ts.net",
			want:   "",
			wantOK: false,
		},
		{
			name:   "non-gateway origin is ignored",
			target: "https://orbit.example.ts.net/arm/req-1",
			hub:    "https://orbit.example.ts.net",
			want:   "",
			wantOK: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := resolveGatewayArmExternalURL(tc.target, gw, tc.hub)
			if ok != tc.wantOK || got != tc.want {
				t.Fatalf("resolveGatewayArmExternalURL(%q, %q, %q) = (%q, %v), want (%q, %v)", tc.target, gw, tc.hub, got, ok, tc.want, tc.wantOK)
			}
		})
	}
}

func TestLoopbackGatewayLocalMachineMetaInjection(t *testing.T) {
	baseHTML := []byte(`<!doctype html><html><head><title>Orbit</title></head><body><div id="root"></div></body></html>`)
	withLocal := string(injectHubOriginMeta(baseHTML, "https://orbit.example.ts.net", `mac-"mini"`))
	if !strings.Contains(withLocal, `<meta name="orbit-hub-origin" content="https://orbit.example.ts.net">`) {
		t.Fatalf("missing orbit-hub-origin meta: %s", withLocal)
	}
	if !strings.Contains(withLocal, `<meta name="orbit-local-machine-id" content="mac-&#34;mini&#34;">`) {
		t.Fatalf("missing escaped orbit-local-machine-id meta: %s", withLocal)
	}
	withoutLocal := string(injectHubOriginMeta(baseHTML, "https://orbit.example.ts.net", ""))
	if strings.Contains(withoutLocal, `orbit-local-machine-id`) {
		t.Fatalf("expected no orbit-local-machine-id meta when empty: %s", withoutLocal)
	}

	cfgDir := t.TempDir()
	const hubURL = "https://orbit.example.ts.net"
	gw, err := NewLoopbackGateway(LoopbackGatewayOptions{
		CacheDir: t.TempDir(),
		DistFS: fstest.MapFS{
			"index.html": {Data: baseHTML},
		},
		GetLocalMachineID: func(targetHubURL string) string {
			return resolveLocalRunnerMachineID(cfgDir, targetHubURL)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer gw.Close()
	gw.SetTarget(hubURL, "ock_test_token", "remote")

	// When RunLocalRunner=true, index.html MUST include both orbit-hub-origin and orbit-local-machine-id.
	if err := SaveClientConfig(cfgDir, ClientConfig{
		HubURL:         hubURL,
		Mode:           "remote",
		MachineID:      "mac-node",
		RunLocalRunner: true,
	}); err != nil {
		t.Fatal(err)
	}
	resp, err := http.Get(gw.Origin() + "/")
	if err != nil {
		t.Fatal(err)
	}
	body1, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(body1), `<meta name="orbit-local-machine-id" content="mac-node">`) {
		t.Fatalf("expected orbit-local-machine-id when RunLocalRunner=true, got: %s", body1)
	}

	// Viewer-only mode (RunLocalRunner=false) MUST NOT inject orbit-local-machine-id.
	if err := SaveClientConfig(cfgDir, ClientConfig{
		HubURL:         hubURL,
		Mode:           "remote",
		MachineID:      "mac-node",
		RunLocalRunner: false,
	}); err != nil {
		t.Fatal(err)
	}
	resp2, err := http.Get(gw.Origin() + "/")
	if err != nil {
		t.Fatal(err)
	}
	body2, _ := io.ReadAll(resp2.Body)
	resp2.Body.Close()
	if !strings.Contains(string(body2), `<meta name="orbit-hub-origin" content="`+hubURL+`">`) {
		t.Fatalf("missing orbit-hub-origin in viewer-only mode: %s", body2)
	}
	if strings.Contains(string(body2), `orbit-local-machine-id`) {
		t.Fatalf("unexpected orbit-local-machine-id in viewer-only mode: %s", body2)
	}
}

type hookOpenFS struct {
	base   fs.FS
	onOpen func(name string)
}

func (h hookOpenFS) Open(name string) (fs.File, error) {
	if h.onOpen != nil {
		h.onOpen(name)
	}
	return h.base.Open(name)
}

func TestLoopbackGatewayIndexDoesNotMixIdentitiesAcrossHubSwitch(t *testing.T) {
	baseHTML := []byte(`<!doctype html><html><head><title>Orbit</title></head><body><div id="root"></div></body></html>`)
	cfgDir := t.TempDir()
	const (
		hubViewer = "https://viewer-a.example.ts.net"
		hubRunner = "https://runner-b.example.ts.net"
	)

	cfg := ClientConfig{
		ActiveNetworkID: "net_viewer",
		HubURL:          hubViewer,
		Mode:            "remote",
		RunLocalRunner:  false,
		Networks: []NetworkProfile{
			{
				ID:             "net_viewer",
				Mode:           "remote",
				HubURL:         hubViewer,
				ClientToken:    "ock_viewer_token",
				RunLocalRunner: false,
			},
			{
				ID:             "net_runner",
				Mode:           "remote",
				HubURL:         hubRunner,
				ClientToken:    "ock_runner_token",
				MachineID:      "mac-node",
				RunLocalRunner: true,
			},
		},
	}
	if err := SaveClientConfig(cfgDir, cfg); err != nil {
		t.Fatal(err)
	}

	var gw *LoopbackGateway
	var switched atomic.Bool
	gw, err := NewLoopbackGateway(LoopbackGatewayOptions{
		CacheDir: t.TempDir(),
		DistFS: hookOpenFS{
			base: fstest.MapFS{
				"index.html": {Data: baseHTML},
			},
			onOpen: func(name string) {
				if name == "index.html" && switched.CompareAndSwap(false, true) {
					// Simulate switching from viewer A to runner B mid-index-read.
					cfg.ActivateNetwork("net_runner")
					_ = SaveClientConfig(cfgDir, cfg)
					gw.SetTarget(hubRunner, "ock_runner_token", "remote")
				}
			},
		},
		GetLocalMachineID: func(targetHubURL string) string {
			return resolveLocalRunnerMachineID(cfgDir, targetHubURL)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer gw.Close()
	gw.SetTarget(hubViewer, "ock_viewer_token", "remote")

	// First request started on viewer-only hubViewer and switched to runner hubRunner mid-read:
	// it must emit hubViewer's origin WITHOUT hubRunner's local machine ID.
	resp1, err := http.Get(gw.Origin() + "/")
	if err != nil {
		t.Fatal(err)
	}
	body1, _ := io.ReadAll(resp1.Body)
	resp1.Body.Close()
	s1 := string(body1)
	if !strings.Contains(s1, `<meta name="orbit-hub-origin" content="`+hubViewer+`">`) {
		t.Fatalf("expected hubViewer origin on in-flight request, got: %s", s1)
	}
	if strings.Contains(s1, `orbit-local-machine-id`) {
		t.Fatalf("cross-Hub identity leak: hubRunner machineId injected into hubViewer index: %s", s1)
	}

	// Subsequent request targets hubRunner cleanly and gets both hubRunner origin and mac-node local machine ID.
	resp2, err := http.Get(gw.Origin() + "/")
	if err != nil {
		t.Fatal(err)
	}
	body2, _ := io.ReadAll(resp2.Body)
	resp2.Body.Close()
	s2 := string(body2)
	if !strings.Contains(s2, `<meta name="orbit-hub-origin" content="`+hubRunner+`">`) ||
		!strings.Contains(s2, `<meta name="orbit-local-machine-id" content="mac-node">`) {
		t.Fatalf("expected hubRunner origin and mac-node meta after switch, got: %s", s2)
	}
}

func TestLoopbackGatewayConcurrentDynamicAssetFetchAtomic(t *testing.T) {
	payload := strings.Repeat("export const chunk = 'orbit-atomic-payload-0123456789';\n", 4096) // ~224 KiB
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/index.html":
			w.WriteHeader(http.StatusNotFound)
		case "/assets/shiki-concurrent.js":
			w.Header().Set("Content-Type", "application/javascript")
			_, _ = io.WriteString(w, payload)
		default:
			http.NotFound(w, r)
		}
	}))
	defer hub.Close()

	cacheDir := t.TempDir()
	gw, err := NewLoopbackGateway(LoopbackGatewayOptions{CacheDir: cacheDir})
	if err != nil {
		t.Fatal(err)
	}
	defer gw.Close()
	gw.SetTarget(hub.URL, "ock_tok", "remote")

	const workers = 16
	start := make(chan struct{})
	errCh := make(chan error, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			resp, err := http.Get(gw.Origin() + "/assets/shiki-concurrent.js")
			if err != nil {
				errCh <- err
				return
			}
			body, rErr := io.ReadAll(resp.Body)
			resp.Body.Close()
			if rErr != nil {
				errCh <- rErr
				return
			}
			if resp.StatusCode != http.StatusOK || string(body) != payload {
				errCh <- fmt.Errorf("status=%d len=%d want len=%d", resp.StatusCode, len(body), len(payload))
			}
		}()
	}
	close(start)
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent fetch failed: %v", err)
	}

	assetDir := filepath.Join(gw.hubCacheDir(hub.URL), "gen-fallback", "assets")
	cached, err := os.ReadFile(filepath.Join(assetDir, "shiki-concurrent.js"))
	if err != nil {
		t.Fatalf("read cached asset: %v", err)
	}
	if string(cached) != payload {
		t.Fatalf("cached asset corrupted: len=%d want %d", len(cached), len(payload))
	}
	entries, err := os.ReadDir(assetDir)
	if err != nil {
		t.Fatalf("read asset cache dir: %v", err)
	}
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".tmp") {
			t.Fatalf("leftover temp file in cache dir: %s", entry.Name())
		}
	}
}
