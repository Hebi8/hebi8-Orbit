package hub

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

func newTransportHub(t *testing.T) *Server {
	t.Helper()
	data := t.TempDir()
	st, err := store.Open(t.Context(), filepath.Join(data, "hub.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	s, err := NewServer(t.Context(), ServerOptions{
		HubVersion:      "v0.3.6",
		SourceRunnerDir: t.TempDir(),
		HubConfig: protocol.HubConfig{
			DataDir: data, ListenAddr: "127.0.0.1:4310", DevToken: "test",
			HubOrigin: "https://orbit.example.ts.net",
		},
		Store: st,
		WebFS: fstest.MapFS{
			"index.html":           {Data: []byte("<html>orbit</html>")},
			"sw.js":                {Data: []byte("self.addEventListener('fetch', () => {});")},
			"manifest.webmanifest": {Data: []byte(`{"name":"hebi8/orbit","display":"standalone"}`)},
			"assets/app-hash.js":   {Data: []byte("const orbit = true;")},
			"assets/app-hash.css":  {Data: []byte("body { margin: 0 }")},
			"assets/app-hash.svg":  {Data: []byte("<svg/>")},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Shutdown)
	return s
}

func transportRequest(s *Server, method, path, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, "http://127.0.0.1:4310"+path, strings.NewReader(body))
	r.RemoteAddr = "127.0.0.1:5000"
	r.Header.Set("Accept-Encoding", "br, gzip")
	r.Header.Set("X-Orbit-Request", "1")
	r.Header.Set("X-Orbit-Dev-Token", "test")
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	return w
}

func decodedResponse(t *testing.T, w *httptest.ResponseRecorder) []byte {
	t.Helper()
	if w.Code != http.StatusOK || w.Header().Get("Content-Encoding") != "gzip" ||
		w.Header().Get("Vary") != "Accept-Encoding" || w.Header().Get("Content-Length") != "" {
		t.Fatalf("unexpected compressed response: %d %v", w.Code, w.Header())
	}
	z, err := gzip.NewReader(w.Body)
	if err != nil {
		t.Fatal(err)
	}
	defer z.Close()
	body, err := io.ReadAll(z)
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func TestHubCompressionAndAssetCaching(t *testing.T) {
	t.Parallel()
	s := newTransportHub(t)
	if !json.Valid(decodedResponse(t, transportRequest(s, "GET", "/api/bootstrap", ""))) {
		t.Fatal("invalid compressed bootstrap")
	}
	for path, content := range map[string]string{
		"/assets/app-hash.js":  "const orbit = true;",
		"/assets/app-hash.css": "body { margin: 0 }",
		"/assets/app-hash.svg": "<svg/>",
	} {
		w := transportRequest(s, "GET", path, "")
		if string(decodedResponse(t, w)) != content || w.Header().Get("Cache-Control") != "public, max-age=31536000, immutable" {
			t.Fatalf("invalid immutable asset %s: %v", path, w.Header())
		}
	}
	for _, path := range []string{"/", "/index.html", "/deep/link"} {
		w := transportRequest(s, "GET", path, "")
		if string(decodedResponse(t, w)) != "<html>orbit</html>" || w.Header().Get("Cache-Control") != "no-cache" {
			t.Fatalf("invalid index at %s: %v", path, w.Header())
		}
	}
	missing := transportRequest(s, "GET", "/assets/nonexistent.js", "")
	if missing.Code != http.StatusNotFound || strings.Contains(missing.Header().Get("Content-Type"), "text/html") {
		t.Fatalf("missing asset received the SPA: %d %v", missing.Code, missing.Header())
	}
	const data = "immutable bytes"
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte(data)))
	if res := transportRequest(s, "PUT", "/api/blobs/"+digest, data); res.Code != 200 {
		t.Fatalf("upload: %d %s", res.Code, res.Body)
	}
	for _, prefix := range []string{"/api/v1/blobs/", "/api/blobs/"} {
		w := transportRequest(s, "GET", prefix+digest, "")
		if w.Code != 200 || w.Header().Get("Content-Encoding") != "" || w.Body.String() != data {
			t.Fatalf("unexpected blob: %d %v", w.Code, w.Header())
		}
	}
}

func TestSPAShellRevalidation(t *testing.T) {
	t.Parallel()
	s := newTransportHub(t)
	for _, path := range []string{"/?orbitDesktop=1&desktopHelper=1234", "/index.html", "/deep/link", "/sw.js"} {
		t.Run(path, func(t *testing.T) {
			w := transportRequest(s, "GET", path, "")
			content := decodedResponse(t, w)
			mime := "text/html"
			if path == "/sw.js" {
				mime = "javascript"
			}
			etag := fmt.Sprintf(`"%x"`, sha256.Sum256(content))
			if w.Header().Get("ETag") != etag || w.Header().Get("Cache-Control") != "no-cache" ||
				!strings.Contains(w.Header().Get("Content-Type"), mime) {
				t.Fatalf("unexpected shell headers: %v", w.Header())
			}
			for _, match := range []string{etag, `"old", ` + etag, "*", `"old"`} {
				r := httptest.NewRequest("GET", path, nil)
				r.Header.Set("If-None-Match", match)
				r.Header.Set("Accept-Encoding", "gzip")
				w := httptest.NewRecorder()
				s.Handler().ServeHTTP(w, r)
				if match == `"old"` {
					if !bytes.Equal(decodedResponse(t, w), content) {
						t.Fatal("stale validator did not yield current content")
					}
				} else if w.Code != http.StatusNotModified || w.Body.Len() != 0 ||
					w.Header().Get("ETag") != etag || w.Header().Get("Cache-Control") != "no-cache" {
					t.Fatalf("expected empty 304 for %q, got %d %v", match, w.Code, w.Header())
				}
			}
		})
	}
	t.Run("/manifest.webmanifest", func(t *testing.T) {
		w := transportRequest(s, "GET", "/manifest.webmanifest", "")
		if w.Code != http.StatusOK || !strings.Contains(w.Header().Get("Content-Type"), "application/manifest+json") {
			t.Fatalf("unexpected manifest response: %d %v", w.Code, w.Header())
		}
	})
}

func TestGzipPassThroughAndFlush(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		path, method, accept, upgrade, encoding string
		status                                  int
	}{
		{"/ws/client", "GET", "gzip", "", "", 200},
		{"/stream", "GET", "gzip", "websocket", "", 200},
		{"/api/runner/transfer", "GET", "gzip", "", "", 200},
		{"/api/blobs/hash", "GET", "gzip", "", "", 404},
		{"/api/v1/blobs/hash", "GET", "gzip", "", "", 404},
		{"/", "HEAD", "gzip", "", "", 200},
		{"/", "GET", "gzip;q=0, br", "", "", 200},
		{"/", "GET", "gzip", "", "br", 200},
		{"/", "GET", "gzip", "", "", 204},
		{"/", "GET", "gzip", "", "", 304},
	} {
		r := httptest.NewRequest(tc.method, tc.path, nil)
		r.Header.Set("Accept-Encoding", tc.accept)
		r.Header.Set("Upgrade", tc.upgrade)
		w := httptest.NewRecorder()
		gzipMiddleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if tc.encoding != "" {
				w.Header().Set("Content-Encoding", tc.encoding)
			}
			w.WriteHeader(tc.status)
		})).ServeHTTP(w, r)
		if w.Code != tc.status || w.Header().Get("Content-Encoding") != tc.encoding || w.Body.Len() != 0 {
			t.Fatalf("did not pass through %+v: %v", tc, w.Header())
		}
	}
	w := httptest.NewRecorder()
	r := httptest.NewRequest("GET", "/", nil)
	r.Header.Set("Accept-Encoding", "gzip;q=1")
	gzipMiddleware(http.HandlerFunc(func(out http.ResponseWriter, _ *http.Request) {
		out.Header().Set("Content-Length", "6")
		_, _ = io.WriteString(out, "one")
		out.(http.Flusher).Flush()
		if !w.Flushed || w.Body.Len() == 0 {
			t.Fatal("compressed body was not flushed")
		}
		_, _ = io.WriteString(out, "two")
	})).ServeHTTP(w, r)
	if !bytes.Equal(decodedResponse(t, w), []byte("onetwo")) {
		t.Fatal("corrupt compressed stream")
	}
}

func TestGzipPreservesWebhookReadDeadline(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(gzipMiddleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		rc := http.NewResponseController(w)
		if err := rc.SetReadDeadline(time.Now().Add(15 * time.Second)); err != nil {
			t.Errorf("set webhook read deadline: %v", err)
		}
		_, _ = io.WriteString(w, "one")
		if err := rc.Flush(); err != nil {
			t.Errorf("flush compressed response: %v", err)
		}
		_, _ = io.WriteString(w, "two")
	})))
	defer server.Close()
	resp, err := server.Client().Post(server.URL+"/api/hooks/test", "application/json", http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil || !resp.Uncompressed || string(body) != "onetwo" {
		t.Fatalf("unexpected gzip stream: %q, decompressed=%v, err=%v", body, resp.Uncompressed, err)
	}
}

func TestShutdownCancelsTailscaleProbe(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX Tailscale fixture")
	}
	dir := t.TempDir()
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	bin := filepath.Join(dir, "tailscale")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n: > \"$0.started\"\nexec sleep 30\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	s := newTransportHub(t)
	deadline := time.Now().Add(2 * time.Second)
	for {
		if _, err := os.Stat(bin + ".started"); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("background probe did not start")
		}
		time.Sleep(10 * time.Millisecond)
	}
	start := time.Now()
	s.Shutdown()
	if elapsed := time.Since(start); elapsed > 2*time.Second || s.lifeCtx.Err() == nil || t.Context().Err() != nil {
		t.Fatalf("shutdown took %v, server=%v, parent=%v", elapsed, s.lifeCtx.Err(), t.Context().Err())
	}
}

func TestTailscaleBootstrapNeverWaitsForProbe(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX Tailscale fixture")
	}
	dir := t.TempDir()
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	script := `#!/bin/sh
cd "$(dirname "$0")"
case "$1 $2" in
  "status --json")
    echo probe >> calls
    while [ ! -f ready ]; do sleep 0.02; done
    echo '{"BackendState":"Running","Self":{"DNSName":"orbit.example.ts.net."}}' ;;
  "serve status")
    if [ -f enabled ]; then
      echo '{"Web":{"orbit.example.ts.net:443":{"Handlers":{"/":{"Proxy":"http://127.0.0.1:4310"}}}}}'
    else
      echo '{}'
    fi ;;
  "serve --bg") touch enabled ;;
  "serve --https=443") rm -f enabled ;;
  *) exit 1 ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "tailscale"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	s := newTransportHub(t)
	count := func() int {
		data, _ := os.ReadFile(filepath.Join(dir, "calls"))
		return bytes.Count(data, []byte("probe"))
	}
	wait := func(check func() bool) {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for !check() {
			if time.Now().After(deadline) {
				t.Fatal("timed out waiting for Tailscale probe")
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	wait(func() bool { return count() == 1 })
	bootstrap := func() protocol.SetupStatusView {
		t.Helper()
		var boot protocol.BootstrapResponse
		if err := json.Unmarshal(decodedResponse(t, transportRequest(s, "GET", "/api/bootstrap", "")), &boot); err != nil {
			t.Fatal(err)
		}
		return *boot.Setup
	}
	start := time.Now()
	for range 3 {
		if got := bootstrap(); got.TailscaleOrigin != "https://orbit.example.ts.net" || got.TailscaleShared {
			t.Fatalf("unexpected cold state: %+v", got)
		}
	}
	if time.Since(start) > 2*time.Second || count() != 1 {
		t.Fatal("bootstrap blocked or started extra CLI probes")
	}
	if err := os.WriteFile(filepath.Join(dir, "ready"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	refreshed := func() bool {
		s.tsCacheMu.Lock()
		defer s.tsCacheMu.Unlock()
		return !s.tsRefreshing && !s.tsCachedAt.IsZero()
	}
	wait(refreshed)
	settings := func(suffix string) protocol.NetworkSettingsView {
		t.Helper()
		var view protocol.NetworkSettingsView
		if err := json.Unmarshal(decodedResponse(t, transportRequest(s, "GET", "/api/network/settings"+suffix, "")), &view); err != nil {
			t.Fatal(err)
		}
		return view
	}
	if !settings("").TailscaleAvailable || count() != 1 {
		t.Fatal("settings did not reuse the fresh background result")
	}
	settings("?refresh=1")
	if count() != 2 {
		t.Fatal("explicit refresh did not run")
	}
	age := func(d time.Duration) {
		s.tsCacheMu.Lock()
		s.tsCachedAt = time.Now().Add(-d)
		s.tsCacheMu.Unlock()
	}
	age(31 * time.Second)
	bootstrap()
	if count() != 2 || !refreshed() {
		t.Fatal("bootstrap refreshed before the one-minute limit")
	}
	settings("")
	if count() != 3 {
		t.Fatal("settings did not refresh after 30 seconds")
	}
	age(61 * time.Second)
	bootstrap()
	wait(refreshed)
	if count() != 4 {
		t.Fatal("bootstrap did not refresh expired state")
	}
	decodedResponse(t, transportRequest(s, "POST", "/api/network/tailscale-enable", `{"confirm":true}`))
	if !bootstrap().TailscaleShared || !settings("").TailscaleShared {
		t.Fatal("enable did not refresh cached state")
	}
	decodedResponse(t, transportRequest(s, "POST", "/api/network/tailscale-disable", ""))
	if bootstrap().TailscaleShared || settings("").TailscaleShared {
		t.Fatal("disable did not refresh cached state")
	}
}

func TestSpoolRejectsStaleConnectionsAndWrongInstance(t *testing.T) {
	t.Parallel()
	gateway := NewRunnerGateway()
	first := newRunnerConn("mac-node", "same", nil, nil, nil)
	second := newRunnerConn("mac-node", "same", nil, nil, nil)
	gateway.register(first)
	pending := 7
	gateway.recordSpool(first, "same", &pending, nil)
	gateway.register(second)
	gateway.recordSpool(first, "same", nil, &pending)
	gateway.recordSpool(second, "wrong", &pending, nil)
	latest := protocol.MachineView{MachineID: "mac-node", TransportMode: protocol.TransportRemoteWS}
	gateway.enrichSpool(&latest)
	if latest.Spool != nil || gateway.unregister(first) {
		t.Fatal("stale connection or instance affected the new connection")
	}
	gateway.recordSpool(second, "same", nil, &pending)
	gateway.unregister(second)
	gateway.recordSpool(second, "same", &pending, nil)
	gateway.enrichSpool(&latest)
	if latest.Spool == nil || latest.Spool.BusSpoolPending != nil || latest.Spool.OutboxPending == nil ||
		*latest.Spool.OutboxPending != pending || latest.Spool.Connected {
		t.Fatalf("bad offline partial sample: %+v", latest.Spool)
	}
}
