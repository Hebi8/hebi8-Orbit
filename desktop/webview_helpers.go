package main

import (
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/egoist/mygo"
)

// allowDesktopPagePermission grants WebView permissions strictly to microphone and
// notifications requests originating from the active loopback workbench gateway origin.
func allowDesktopPagePermission(req mygo.PermissionRequest, allowedOrigin string) bool {
	if strings.TrimSpace(allowedOrigin) == "" || !sameOriginStrings(req.Origin, allowedOrigin) || len(req.Permissions) == 0 {
		return false
	}
	for _, perm := range req.Permissions {
		if perm != mygo.PermissionMicrophone && perm != mygo.PermissionNotifications {
			return false
		}
	}
	return true
}

// resolveDesktopMainWindowOptions returns the primary workbench mygo.WindowOptions.
// BackgroundThrottling is disabled so SSE event streams and subscribed OS notifications
// stay responsive when the main window is minimized, occluded, or closed to the Dock,
// while PageOptions.ZoomControl remains off to prevent accidental trackpad/wheel page scaling.
func resolveDesktopMainWindowOptions(targetURL string) mygo.WindowOptions {
	return mygo.WindowOptions{
		Title: "Hebi8/Orbit",
		URL:   targetURL,
		// The active Hub can change without recreating the window. Each binding checks the live origin.
		Page: mygo.PageOptions{
			TrustedOrigins:       []string{"*"},
			BackgroundThrottling: mygo.ThrottlingOff,
		},
		Width:           1360,
		Height:          860,
		MinWidth:        960,
		MinHeight:       620,
		TitleBarStyle:   mygo.TitleBarHiddenInset,
		BackgroundColor: "light-dark(#f6f8fb, #10141c)",
	}
}

// resolveDesktopSurfaceWindowOptions returns native mygo.WindowOptions strictly for
// user-initiated same-origin pop-out requests targeting the SPA `#/surface/<taskId>/<ref>` route.
// Non-surface, cross-origin, or script-initiated requests return nil so existing behavior is preserved.
func resolveDesktopSurfaceWindowOptions(req mygo.WindowOpenRequest, gatewayOrigin, hubURL string) *mygo.WindowOptions {
	if !req.UserInitiated {
		return nil
	}
	rawURL := strings.TrimSpace(req.URL)
	if rawURL == "" {
		return nil
	}
	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return nil
	}
	isSameOrigin := (strings.TrimSpace(gatewayOrigin) != "" && sameOriginStrings(rawURL, gatewayOrigin)) ||
		(strings.TrimSpace(hubURL) != "" && sameOriginStrings(rawURL, hubURL))
	if !isSameOrigin {
		return nil
	}
	if u.Path != "" && u.Path != "/" {
		return nil
	}
	frag := u.RawFragment
	if frag == "" {
		frag = u.Fragment
	}
	if idx := strings.IndexByte(frag, '?'); idx >= 0 {
		frag = frag[:idx]
	}
	if !strings.HasPrefix(frag, "/surface/") {
		return nil
	}
	parts := strings.Split(strings.TrimPrefix(frag, "/"), "/")
	if len(parts) != 3 || strings.TrimSpace(parts[1]) == "" || strings.TrimSpace(parts[2]) == "" {
		return nil
	}
	return &mygo.WindowOptions{
		Title:           "Hebi8/Orbit · Surface",
		Width:           960,
		Height:          720,
		MinWidth:        420,
		MinHeight:       320,
		TitleBarStyle:   mygo.TitleBarHiddenInset,
		BackgroundColor: "light-dark(#f6f8fb, #10141c)",
		Page:            mygo.PageOptions{TrustedOrigins: []string{"*"}},
	}
}

func desktopDownloadScript(d *mygo.Download) string {
	phase, message := "done", ""
	if d.Err != nil {
		phase, message = "error", d.Err.Error()
	}
	detail, _ := json.Marshal(map[string]string{
		"phase": phase, "name": filepath.Base(d.Path), "path": d.Path, "error": message,
	})
	return "window.dispatchEvent(new CustomEvent('orbit:desktop-download', { detail: " + string(detail) + " }))"
}

func newLocalAuthHandoffHandler(configDir string, getHubURL func() string, setupOrigin string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// Bind the origin check and credential lookup to the same profile during a switch.
		hubURL := getHubURL()
		if !checkDesktopHelperOrigin(w, r, func() string { return hubURL }, setupOrigin, "POST, OPTIONS", true) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		code, status, err := requestAuthHandoff(r.Context(), configDir, hubURL)
		if err != nil {
			w.WriteHeader(status)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"code": code})
	}
}

// Root.Stat checks the resolved target as well as the lexical Downloads boundary.
func isDownloadedFile(dir, path string) bool {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return false
	}
	rel, err := filepath.Rel(dir, path)
	if err != nil || !filepath.IsLocal(rel) {
		return false
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return false
	}
	defer root.Close()
	info, err := root.Stat(rel)
	return err == nil && info.Mode().IsRegular()
}

func canRevealDownload(path string) bool {
	dir, err := mygo.App.Path(mygo.PathDownloads)
	return err == nil && isDownloadedFile(dir, path)
}

func newDownloadRevealHandler(getHubURL func() string, setupOrigin string, reveal func(string)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !checkDesktopHelperOrigin(w, r, getHubURL, setupOrigin, "POST, OPTIONS", true) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		var req struct {
			Path string `json:"path"`
		}
		if json.NewDecoder(r.Body).Decode(&req) != nil || !canRevealDownload(req.Path) {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "下载文件不存在或不在下载文件夹中"})
			return
		}
		reveal(req.Path)
		_ = json.NewEncoder(w).Encode(map[string]bool{"ok": true})
	}
}
