package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/egoist/mygo"
)

func TestDirectOpenAndLocalAuthHandoff(t *testing.T) {
	t.Setenv("ORBIT_CLIENT_TOKEN", "")
	t.Setenv("ORBIT_DEV_TOKEN", "")
	t.Setenv("ORBIT_HUB_URL", "")
	dir := t.TempDir()
	var calls atomic.Int32
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method != "POST" || r.URL.Path != "/api/auth/handoff" || r.Header.Get("X-Orbit-Request") != "1" {
			t.Error("unexpected Hub handoff request")
		}
		switch {
		case r.Header.Get("Authorization") == "Bearer client-test" && r.Header.Get("X-Orbit-Dev-Token") == "":
			_, _ = io.WriteString(w, `{"code":"client-code","expiresAt":123}`)
		case r.Header.Get("X-Orbit-Dev-Token") == "dev-test":
			_, _ = io.WriteString(w, `{"code":"dev-code"}`)
		default:
			w.WriteHeader(http.StatusUnauthorized)
		}
	}))
	defer remote.Close()
	m := NewRuntimeManager(dir)
	bridge := newDesktopBridge(dir, m, func() string { return remote.URL })
	origin, stop, err := startSetupServer(bridge, func() string { return "remote" }, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	cfg := ClientConfig{Mode: "remote", HubURL: remote.URL, ClientToken: "client-test", DevToken: "dev-test"}
	if err := SaveClientConfig(dir, cfg); err != nil {
		t.Fatal(err)
	}
	base := remote.URL + "/?orbitDesktop=1&desktopHelper=" + strconv.Itoa(m.DesktopHelperPort())
	if got := m.BuildDesktopDirectURL(remote.URL+"/", "#/hebi8"); got != base+"#/hebi8" || calls.Load() != 0 {
		t.Fatalf("unexpected direct open: %s, requests=%d", got, calls.Load())
	}
	request := func(path, method, caller string, header bool, want int) string {
		t.Helper()
		req, err := http.NewRequest(method, origin+path, strings.NewReader("{}"))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Origin", caller)
		if header {
			req.Header.Set("X-Orbit-Request", "1")
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		data, err := io.ReadAll(resp.Body)
		if err != nil || resp.StatusCode != want || (method == "POST" && !json.Valid(data)) {
			t.Fatalf("%s %s: %d %s, %v", method, path, resp.StatusCode, data, err)
		}
		if method == "OPTIONS" && (resp.Header.Get("Access-Control-Allow-Origin") != caller || resp.Header.Get("Access-Control-Allow-Methods") != "POST, OPTIONS") {
			t.Fatal("invalid desktop preflight")
		}
		return strings.TrimSpace(string(data))
	}
	const auth = "/api/local-auth/handoff"
	for _, path := range []string{auth, "/api/local-downloads/reveal"} {
		request(path, "OPTIONS", remote.URL, false, 204)
		request(path, "POST", "https://other.example.com", true, 403)
		request(path, "POST", remote.URL, false, 403)
	}
	if calls.Load() != 0 {
		t.Fatal("unauthorized request reached the Hub")
	}
	if got := request(auth, "POST", remote.URL, true, 200); got != `{"code":"client-code"}` {
		t.Fatalf("unexpected helper response %s", got)
	}
	bridge.callerURL = func(context.Context) string { return remote.URL + "/#/auth" }
	if got, err := bridge.RequestAuthHandoff(t.Context()); err != nil || len(got) != 1 || got["code"] != "client-code" {
		t.Fatalf("native handoff: %v %v", got, err)
	}
	if got := m.BuildDesktopOpenURL(t.Context(), dir, remote.URL, ""); got != base+"#/auth/client-code" {
		t.Fatalf("explicit desktop switch did not use handoff: %s", got)
	}
	if got := m.BuildOpenURL(t.Context(), dir, remote.URL, ""); got != remote.URL+"/#/auth/client-code" {
		t.Fatalf("external browser did not use handoff: %s", got)
	}
	cfg.ClientToken = ""
	if err := SaveClientConfig(dir, cfg); err != nil {
		t.Fatal(err)
	}
	if got := request(auth, "POST", remote.URL, true, 200); got != `{"code":"dev-code"}` {
		t.Fatalf("unexpected dev handoff %s", got)
	}
	cfg.DevToken = "expired"
	if err := SaveClientConfig(dir, cfg); err != nil {
		t.Fatal(err)
	}
	if got := request(auth, "POST", remote.URL, true, 401); !strings.Contains(got, "error") {
		t.Fatal("missing error for rejected handoff")
	}
	before := calls.Load()
	cfg.HubURL = "https://other.example.com"
	if err := SaveClientConfig(dir, cfg); err != nil {
		t.Fatal(err)
	}
	request(auth, "POST", remote.URL, true, 401)
	if calls.Load() != before {
		t.Fatal("sent another network's credentials")
	}
}

func TestDesktopDownloadScriptAndRevealBoundary(t *testing.T) {
	dir := t.TempDir()
	downloads := filepath.Join(dir, "Downloads")
	if err := os.Mkdir(downloads, 0o700); err != nil {
		t.Fatal(err)
	}
	mygo.App.SetPath(mygo.PathDownloads, downloads)
	t.Cleanup(func() { mygo.App.SetPath(mygo.PathDownloads, "") })
	file := filepath.Join(downloads, "orbit (2).png")
	outside := filepath.Join(dir, "outside.png")
	for _, path := range []string{file, outside} {
		if err := os.WriteFile(path, []byte("sample"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	link := filepath.Join(downloads, "link")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	const hub = "https://orbit.example.ts.net"
	var revealed string
	handler := newDownloadRevealHandler(func() string { return hub }, "", func(path string) { revealed = path })
	for _, path := range []string{outside, downloads + "/../outside.png", "relative", downloads, link, filepath.Join(downloads, "missing"), file} {
		revealed = ""
		req := httptest.NewRequest("POST", "/api/local-downloads/reveal", strings.NewReader(fmt.Sprintf(`{"path":%q}`, path)))
		req.Header.Set("Origin", hub)
		req.Header.Set("X-Orbit-Request", "1")
		w := httptest.NewRecorder()
		handler(w, req)
		if path == file {
			if w.Code != 200 || revealed != file {
				t.Fatalf("download not revealed: %d %s", w.Code, revealed)
			}
		} else if w.Code != 400 || revealed != "" {
			t.Fatalf("revealed invalid download %s", path)
		}
	}
	for _, d := range []*mygo.Download{
		{Path: file},
		{Path: filepath.Join(downloads, "quoted' \"name\".svg"), Err: errors.New("cannot write\n</script>")},
	} {
		js := desktopDownloadScript(d)
		raw := strings.TrimSuffix(strings.TrimPrefix(js, "window.dispatchEvent(new CustomEvent('orbit:desktop-download', { detail: "), " }))")
		var detail map[string]string
		if json.Unmarshal([]byte(raw), &detail) != nil || detail["name"] != filepath.Base(d.Path) || detail["path"] != d.Path || strings.Contains(js, "</script>") {
			t.Fatalf("invalid escaped download event: %s", js)
		}
		if d.Err == nil && (detail["phase"] != "done" || detail["error"] != "") ||
			d.Err != nil && (detail["phase"] != "error" || detail["error"] != d.Err.Error()) {
			t.Fatalf("unexpected download phase: %v", detail)
		}
	}
}

func TestCheckUpdatesMenu(t *testing.T) {
	dir := t.TempDir()
	mgr := NewRuntimeManager(dir)
	mgr.SetDesktopHelperPort(4321)
	const setup = "http://127.0.0.1:4321"
	hub := "https://orbit.example.ts.net"
	var got string
	var win *mygo.Window
	menu := buildAppMenu(dir, mgr, func() string { return hub }, setup, func() *mygo.Window { return win }, func(target string) { got = target })
	first := menu.Items()[0].Submenu[0]
	if first.Label != "检查更新…" {
		t.Fatalf("unexpected first menu item: %q", first.Label)
	}
	first.Click(first, win)
	const route = "#/settings?section=updates&check=1"
	if got != hub+"/?orbitDesktop=1&desktopHelper=4321"+route {
		t.Fatalf("cold update route missing helper: %s", got)
	}
	win = &mygo.Window{}
	first.Click(first, win)
	if got != hub+"/?orbitDesktop=1&desktopHelper=4321"+route {
		t.Fatalf("unexpected update route: %s", got)
	}
	for i, hash := range []string{"#/", "#/hebi8", "#/artifacts", "#/pipelines"} {
		item := menu.Items()[2].Submenu[i]
		item.Click(item, win)
		if got != hub+"/?orbitDesktop=1&desktopHelper=4321"+hash {
			t.Errorf("menu %q lost desktop context: %s", item.Label, got)
		}
	}
	hub = ""
	first.Click(first, win)
	if got != setup+"/" {
		t.Fatalf("missing setup route: %s", got)
	}
}

func TestAllowDesktopPagePermission(t *testing.T) {
	const gw = "http://127.0.0.1:54321"
	cases := []struct {
		name    string
		origin  string
		allowed string
		perms   []mygo.Permission
		want    bool
	}{
		{"same origin mic", gw, gw, []mygo.Permission{mygo.PermissionMicrophone}, true},
		{"normalized same origin mic", "HTTP://127.0.0.1:54321/", gw, []mygo.Permission{mygo.PermissionMicrophone}, true},
		{"same origin notifications", gw, gw, []mygo.Permission{mygo.PermissionNotifications}, true},
		{"normalized same origin notifications", "HTTP://127.0.0.1:54321/", gw, []mygo.Permission{mygo.PermissionNotifications}, true},
		{"same origin mic plus notifications", gw, gw, []mygo.Permission{mygo.PermissionMicrophone, mygo.PermissionNotifications}, true},
		{"camera denied", gw, gw, []mygo.Permission{mygo.PermissionCamera}, false},
		{"camera plus mic denied", gw, gw, []mygo.Permission{mygo.PermissionCamera, mygo.PermissionMicrophone}, false},
		{"camera plus notifications denied", gw, gw, []mygo.Permission{mygo.PermissionCamera, mygo.PermissionNotifications}, false},
		{"empty perms denied", gw, gw, nil, false},
		{"different port denied", "http://127.0.0.1:4310", gw, []mygo.Permission{mygo.PermissionMicrophone}, false},
		{"different port notifications denied", "http://127.0.0.1:4310", gw, []mygo.Permission{mygo.PermissionNotifications}, false},
		{"external origin denied", "https://untrusted.example.com", gw, []mygo.Permission{mygo.PermissionMicrophone}, false},
		{"external origin notifications denied", "https://untrusted.example.com", gw, []mygo.Permission{mygo.PermissionNotifications}, false},
		{"empty allowed origin denied", gw, "", []mygo.Permission{mygo.PermissionMicrophone}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := allowDesktopPagePermission(mygo.PermissionRequest{Origin: tc.origin, Permissions: tc.perms}, tc.allowed)
			if got != tc.want {
				t.Fatalf("allowDesktopPagePermission(%q, %v, allowed=%q) = %v, want %v", tc.origin, tc.perms, tc.allowed, got, tc.want)
			}
		})
	}
}

func TestResolveDesktopSurfaceWindowOptions(t *testing.T) {
	const gw = "http://127.0.0.1:54321"
	const hub = "https://orbit.example.ts.net"
	cases := []struct {
		name    string
		req     mygo.WindowOpenRequest
		gw      string
		hub     string
		wantWin bool
	}{
		{
			name:    "same-origin gateway surface route",
			req:     mygo.WindowOpenRequest{URL: gw + "/#/surface/tsk_1/evt_1%3Apricing-sim", UserInitiated: true},
			gw:      gw,
			hub:     hub,
			wantWin: true,
		},
		{
			name:    "same-origin gateway with desktop query",
			req:     mygo.WindowOpenRequest{URL: gw + "/?orbitDesktop=1&desktopHelper=4321#/surface/lunar/event-12%3Abudget-sim", UserInitiated: true},
			gw:      gw,
			hub:     hub,
			wantWin: true,
		},
		{
			name:    "same-origin hub surface route",
			req:     mygo.WindowOpenRequest{URL: hub + "/#/surface/tsk_2/evt_2%3Ablk-0", UserInitiated: true},
			gw:      gw,
			hub:     hub,
			wantWin: true,
		},
		{
			name:    "non-user-initiated denied",
			req:     mygo.WindowOpenRequest{URL: gw + "/#/surface/tsk_1/evt_1%3Apricing-sim", UserInitiated: false},
			gw:      gw,
			hub:     hub,
			wantWin: false,
		},
		{
			name:    "cross-origin surface denied",
			req:     mygo.WindowOpenRequest{URL: "https://untrusted.example.com/#/surface/tsk_1/evt_1%3Apricing-sim", UserInitiated: true},
			gw:      gw,
			hub:     hub,
			wantWin: false,
		},
		{
			name:    "same-origin non-surface hash denied",
			req:     mygo.WindowOpenRequest{URL: gw + "/#/t/lunar", UserInitiated: true},
			gw:      gw,
			hub:     hub,
			wantWin: false,
		},
		{
			name:    "non-root path with surface fragment denied",
			req:     mygo.WindowOpenRequest{URL: gw + "/arm#/surface/tsk_1/evt_1%3Ablk-0", UserInitiated: true},
			gw:      gw,
			hub:     hub,
			wantWin: false,
		},
		{
			name:    "incomplete surface fragment denied",
			req:     mygo.WindowOpenRequest{URL: gw + "/#/surface/tsk_1", UserInitiated: true},
			gw:      gw,
			hub:     hub,
			wantWin: false,
		},
		{
			name:    "empty surface ref segment denied",
			req:     mygo.WindowOpenRequest{URL: gw + "/#/surface/tsk_1/", UserInitiated: true},
			gw:      gw,
			hub:     hub,
			wantWin: false,
		},
		{
			name:    "empty origins denied",
			req:     mygo.WindowOpenRequest{URL: gw + "/#/surface/tsk_1/evt_1%3Ablk-0", UserInitiated: true},
			gw:      "",
			hub:     "",
			wantWin: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := resolveDesktopSurfaceWindowOptions(tc.req, tc.gw, tc.hub)
			if !tc.wantWin {
				if got != nil {
					t.Fatalf("resolveDesktopSurfaceWindowOptions(%+v) = %+v, want nil", tc.req, got)
				}
				return
			}
			if got == nil {
				t.Fatalf("resolveDesktopSurfaceWindowOptions(%+v) = nil, want non-nil WindowOptions", tc.req)
			}
			if got.Title != "Hebi8/Orbit · Surface" ||
				got.Width != 960 || got.Height != 720 ||
				got.MinWidth != 420 || got.MinHeight != 320 ||
				got.TitleBarStyle != mygo.TitleBarHiddenInset ||
				got.BackgroundColor != "light-dark(#f6f8fb, #10141c)" ||
				len(got.Page.TrustedOrigins) != 1 || got.Page.TrustedOrigins[0] != "*" ||
				got.Page.BackgroundThrottling != mygo.ThrottlingOn ||
				got.Page.ZoomControl {
				t.Fatalf("unexpected WindowOptions: %+v", got)
			}
		})
	}
}

func TestResolveDesktopMainWindowOptions(t *testing.T) {
	const target = "http://127.0.0.1:54321/?orbitDesktop=1"
	got := resolveDesktopMainWindowOptions(target)
	if got.Title != "Hebi8/Orbit" ||
		got.URL != target ||
		got.Width != 1360 || got.Height != 860 ||
		got.MinWidth != 960 || got.MinHeight != 620 ||
		got.TitleBarStyle != mygo.TitleBarHiddenInset ||
		got.BackgroundColor != "light-dark(#f6f8fb, #10141c)" ||
		len(got.Page.TrustedOrigins) != 1 || got.Page.TrustedOrigins[0] != "*" ||
		got.Page.BackgroundThrottling != mygo.ThrottlingOff ||
		got.Page.ZoomControl {
		t.Fatalf("unexpected main WindowOptions: %+v", got)
	}
}
