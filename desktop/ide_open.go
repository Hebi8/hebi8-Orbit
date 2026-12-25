package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

// OpenIDERequest describes a local or SSH-remote IDE open request anchored to a workspace.
type OpenIDERequest struct {
	Scheme          string `json:"scheme"`
	Mode            string `json:"mode"`
	TargetMachine   string `json:"targetMachine,omitempty"`
	WorkspaceRoot   string `json:"workspaceRoot,omitempty"`
	FilePath        string `json:"filePath,omitempty"`
	Line            int    `json:"line,omitempty"`
	Column          int    `json:"column,omitempty"`
	SSHHost         string `json:"sshHost,omitempty"`
	RemoteAuthority string `json:"remoteAuthority,omitempty"`
	FallbackURI     string `json:"fallbackUri,omitempty"`
}

// OpenIDEResponse reports whether the IDE was launched via native CLI or custom URI fallback.
type OpenIDEResponse struct {
	OK       bool   `json:"ok"`
	Launched string `json:"launched"` // cli | uri
}

func isAllowedIDEURI(raw string) bool {
	lower := strings.ToLower(strings.TrimSpace(raw))
	for _, prefix := range []string{"cursor://", "vscode://", "antigravity://", "zed://"} {
		if strings.HasPrefix(lower, prefix) {
			return true
		}
	}
	return false
}

func cleanIDEPath(raw string, expandLocalHome bool) string {
	s := strings.TrimSpace(raw)
	if s == "" || strings.ContainsAny(s, "\x00\r\n") {
		return ""
	}
	if expandLocalHome && (s == "~" || strings.HasPrefix(s, "~/")) {
		s = expandHome(s)
	}
	if !strings.HasPrefix(s, "/") {
		return ""
	}
	if len(s) > 1 {
		s = strings.TrimRight(s, "/")
	}
	return s
}

func formatIDEFileTarget(filePath string, line, column int) string {
	if filePath == "" || line <= 0 {
		return filePath
	}
	if column > 0 {
		return fmt.Sprintf("%s:%d:%d", filePath, line, column)
	}
	return fmt.Sprintf("%s:%d", filePath, line)
}

func normalizeLocalIDEScheme(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "vscode", "code":
		return "vscode"
	case "cursor":
		return "cursor"
	case "antigravity":
		return "antigravity"
	case "zed":
		return "zed"
	default:
		return "vscode"
	}
}

func encodeIDEURIPathSegments(rawPath string) string {
	if !strings.HasPrefix(rawPath, "/") {
		rawPath = "/" + rawPath
	}
	parts := strings.Split(rawPath, "/")
	for i := 1; i < len(parts); i++ {
		parts[i] = url.PathEscape(parts[i])
	}
	return strings.Join(parts, "/")
}

func buildLocalIDEURI(scheme, targetPath string, line, column int) string {
	encoded := encodeIDEURIPathSegments(targetPath)
	suffix := ""
	if line > 0 {
		if column > 0 {
			suffix = fmt.Sprintf(":%d:%d", line, column)
		} else {
			suffix = fmt.Sprintf(":%d", line)
		}
	}
	return fmt.Sprintf("%s://file%s%s", normalizeLocalIDEScheme(scheme), encoded, suffix)
}

// downgradeSelfSSHIDERequest converts an SSH IDE request targeting this physical machine
// (strictly verified by targetMachine == localMachineID and on-disk path existence) into a
// direct local IDE open, preventing self-SSH loops over Tailscale without ever short-circuiting
// genuine remote machines that happen to share a path like /tmp.
func downgradeSelfSSHIDERequest(req OpenIDERequest, localMachineID string) OpenIDERequest {
	if !strings.EqualFold(strings.TrimSpace(req.Mode), "ssh") {
		return req
	}
	localID := strings.TrimSpace(localMachineID)
	targetID := strings.TrimSpace(req.TargetMachine)
	if localID == "" || targetID == "" || targetID != localID {
		return req
	}
	filePath, fileOK := canRevealLocalPath(req.FilePath)
	wsRoot, wsOK := canRevealLocalPath(req.WorkspaceRoot)
	if !fileOK && !wsOK {
		return req
	}
	req.Mode = "local"
	req.SSHHost = ""
	req.RemoteAuthority = ""
	if fileOK {
		req.FilePath = filePath
	}
	if wsOK {
		req.WorkspaceRoot = wsRoot
	}
	uriPath := filePath
	uriLine, uriCol := req.Line, req.Column
	if !fileOK {
		uriPath = wsRoot
		uriLine, uriCol = 0, 0
	}
	req.FallbackURI = buildLocalIDEURI(req.Scheme, uriPath, uriLine, uriCol)
	return req
}

func findIDECLI(scheme string) string {
	var binName, macAppPath string
	switch normalizeLocalIDEScheme(scheme) {
	case "cursor":
		binName, macAppPath = "cursor", "Cursor.app/Contents/Resources/app/bin/cursor"
	case "antigravity":
		binName, macAppPath = "antigravity", "Antigravity.app/Contents/Resources/app/bin/antigravity"
	case "zed":
		binName, macAppPath = "zed", "Zed.app/Contents/MacOS/cli"
	default:
		binName, macAppPath = "code", "Visual Studio Code.app/Contents/Resources/app/bin/code"
	}
	if p, err := exec.LookPath(binName); err == nil && p != "" {
		return p
	}
	if runtime.GOOS == "darwin" {
		for _, c := range []string{"/Applications/" + macAppPath, expandHome("~/Applications/" + macAppPath), "/opt/homebrew/bin/" + binName, "/usr/local/bin/" + binName} {
			if fi, err := os.Stat(c); err == nil && !fi.IsDir() && fi.Mode()&0o111 != 0 {
				return c
			}
		}
	}
	return ""
}

// buildIDECLIArgs builds a single-window CLI invocation when a local IDE CLI is installed.
// Returns nil args when CLI launch does not apply, signaling fallback to req.FallbackURI.
func buildIDECLIArgs(req OpenIDERequest, lookupCLI func(string) string) (bin string, args []string, needsTmp bool) {
	if lookupCLI == nil {
		return "", nil, false
	}
	scheme := strings.ToLower(strings.TrimSpace(req.Scheme))
	bin = lookupCLI(scheme)
	if bin == "" {
		return "", nil, false
	}
	isSSH := strings.EqualFold(strings.TrimSpace(req.Mode), "ssh")
	ws := cleanIDEPath(req.WorkspaceRoot, !isSSH)
	file := cleanIDEPath(req.FilePath, !isSSH)
	if ws == "" && file == "" {
		return "", nil, false
	}
	hasFile := file != "" && file != ws
	target := formatIDEFileTarget(file, req.Line, req.Column)

	if scheme == "zed" {
		prefix := ""
		if isSSH {
			host := strings.TrimSpace(req.SSHHost)
			if host == "" || strings.ContainsAny(host, " \t\x00\r\n/") || strings.HasPrefix(host, "-") {
				return "", nil, false
			}
			prefix = "ssh://" + host
		}
		if ws != "" && hasFile {
			return bin, []string{prefix + ws, prefix + target}, true
		}
		if ws != "" {
			return bin, []string{prefix + ws}, true
		}
		return bin, []string{"--existing", prefix + target}, true
	}

	var prefixArgs []string
	if isSSH {
		auth := strings.TrimSpace(req.RemoteAuthority)
		if auth == "" || strings.ContainsAny(auth, " \t\x00\r\n") || strings.HasPrefix(auth, "-") {
			return "", nil, false
		}
		prefixArgs = []string{"--remote", auth}
	}
	if ws != "" && hasFile {
		if req.Line > 0 {
			return bin, append(prefixArgs, ws, "--goto", target), false
		}
		return bin, append(prefixArgs, ws, file), false
	}
	if ws != "" {
		return bin, append(prefixArgs, ws), false
	}
	if req.Line > 0 {
		return bin, append(append([]string{"--reuse-window"}, prefixArgs...), "--goto", target), false
	}
	return bin, append(append([]string{"--reuse-window"}, prefixArgs...), file), false
}

func openIDEWithLookup(ctx context.Context, req OpenIDERequest, lookupCLI func(string) string, openURI func(string) error) (OpenIDEResponse, error) {
	if err := ctx.Err(); err != nil {
		return OpenIDEResponse{}, err
	}
	if bin, args, needsTmp := buildIDECLIArgs(req, lookupCLI); bin != "" && len(args) > 0 {
		cmd := exec.Command(bin, args...)
		if needsTmp {
			if tmp, err := ensureTempDir(); err == nil && tmp != "" {
				cmd.Env = append(os.Environ(), "TMPDIR="+tmp)
			}
		}
		if err := cmd.Start(); err != nil {
			return OpenIDEResponse{}, fmt.Errorf("launch %s: %w", filepath.Base(bin), err)
		}
		go func() { _ = cmd.Wait() }()
		return OpenIDEResponse{OK: true, Launched: "cli"}, nil
	}
	uri := strings.TrimSpace(req.FallbackURI)
	if !isAllowedIDEURI(uri) {
		return OpenIDEResponse{}, errors.New("no IDE CLI found and no valid fallbackUri provided")
	}
	if err := openURI(uri); err != nil {
		return OpenIDEResponse{}, err
	}
	return OpenIDEResponse{OK: true, Launched: "uri"}, nil
}

func canRevealLocalPath(rawPath string) (string, bool) {
	cleaned := cleanIDEPath(rawPath, true)
	if cleaned == "" {
		return "", false
	}
	cleaned = filepath.Clean(cleaned)
	if !filepath.IsAbs(cleaned) {
		return "", false
	}
	if _, err := os.Stat(cleaned); err != nil {
		return "", false
	}
	return cleaned, true
}

func newLocalIDEOpenHandler(getHubURL func() string, setupOrigin, workbenchOrigin string, execFn func(context.Context, OpenIDERequest) (OpenIDEResponse, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !checkDesktopHelperOriginWithWorkbench(w, r, getHubURL, setupOrigin, workbenchOrigin, "POST, OPTIONS", true) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		var req OpenIDERequest
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<14)).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "invalid IDE open request"})
			return
		}
		res, err := execFn(r.Context(), req)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
			return
		}
		_ = json.NewEncoder(w).Encode(res)
	}
}

func newLocalRevealPathHandler(getHubURL func() string, setupOrigin, workbenchOrigin string, reveal func(string)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !checkDesktopHelperOriginWithWorkbench(w, r, getHubURL, setupOrigin, workbenchOrigin, "POST, OPTIONS", true) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		var req struct {
			Path string `json:"path"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<14)).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "invalid reveal request"})
			return
		}
		target, ok := canRevealLocalPath(req.Path)
		if !ok {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "本地文件或目录不存在"})
			return
		}
		reveal(target)
		_ = json.NewEncoder(w).Encode(map[string]bool{"ok": true})
	}
}
