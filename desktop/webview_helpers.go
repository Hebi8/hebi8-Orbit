package main

import (
	"encoding/json"
	"net/http"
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
