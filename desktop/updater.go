package main

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	desktopReleaseRepo    = "Hebi8/hebi8-Orbit"
	maxDesktopArchiveSize = 512 << 20
	maxDesktopBinarySize  = 128 << 20
)

var (
	errDesktopUpdateBusy      = errors.New("update already running")
	desktopReleaseTagPattern  = regexp.MustCompile(`^v\d+\.\d+\.\d+(?:-[0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*)?$`)
	desktopReleaseFilePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
)

type desktopUpdateStatus struct {
	CurrentVersion string `json:"currentVersion"`
	OS             string `json:"os"`
	Arch           string `json:"arch"`
	BundlePath     string `json:"bundlePath,omitempty"`
	CanSelfUpdate  bool   `json:"canSelfUpdate"`
	State          string `json:"state"`
	Detail         string `json:"detail,omitempty"`
	UpdatedAt      int64  `json:"updatedAt"`
}

type desktopUpdateRequest struct {
	Version   string `json:"version"`
	AssetURL  string `json:"assetUrl"`
	SHA256    string `json:"sha256"`
	AssetName string `json:"assetName"`
}

type desktopUpdater struct {
	mu          sync.Mutex
	wg          sync.WaitGroup
	status      desktopUpdateStatus
	busy        bool
	exe         string
	goos        string
	goarch      string
	httpClient  *http.Client
	startHelper func(helperPath string, args []string) error
	exit        func()
}

func resolveDesktopExecutable(exe string) (string, error) {
	if exe == "" {
		var err error
		exe, err = os.Executable()
		if err != nil {
			return "", err
		}
	}
	realPath, err := filepath.EvalSymlinks(exe)
	if err != nil {
		return "", err
	}
	return filepath.Clean(realPath), nil
}

func findAppBundle(exe string) string {
	p := filepath.Clean(exe)
	for dir := filepath.Dir(p); dir != filepath.Dir(dir); dir = filepath.Dir(dir) {
		if strings.HasSuffix(dir, ".app") {
			return dir
		}
	}
	return ""
}

func desktopExpectedAssetName(version, goos, goarch string) string {
	switch goos + "/" + goarch {
	case "darwin/arm64":
		return "h8o-client-" + version + "-darwin-arm64.zip"
	case "linux/amd64":
		return "h8o-client-" + version + "-linux-amd64.tar.gz"
	case "windows/amd64":
		return "h8o-client-" + version + "-windows-amd64.zip"
	default:
		return ""
	}
}

func newDesktopUpdater(exit func()) *desktopUpdater {
	exe, err := resolveDesktopExecutable("")
	if err != nil {
		exe, _ = os.Executable()
	}
	return newDesktopUpdaterFor(exe, runtime.GOOS, runtime.GOARCH, nil, exit)
}

func newDesktopUpdaterFor(exe, goos, goarch string, httpClient *http.Client, exit func()) *desktopUpdater {
	if realPath, err := filepath.EvalSymlinks(exe); err == nil {
		exe = filepath.Clean(realPath)
	}
	bundle := ""
	if goos == "darwin" {
		bundle = findAppBundle(exe)
	}
	target := exe
	if bundle != "" {
		target = bundle
	}
	_, statErr := os.Stat(target)
	supported := (goos == "darwin" && goarch == "arm64" && bundle != "") ||
		(goos == "linux" && goarch == "amd64") ||
		(goos == "windows" && goarch == "amd64")
	return &desktopUpdater{
		status: desktopUpdateStatus{
			CurrentVersion: Version,
			OS:             goos,
			Arch:           goarch,
			BundlePath:     bundle,
			CanSelfUpdate:  statErr == nil && supported,
			State:          "idle",
			UpdatedAt:      time.Now().UnixMilli(),
		},
		exe:        exe,
		goos:       goos,
		goarch:     goarch,
		httpClient: httpClient,
		exit:       exit,
	}
}

func (u *desktopUpdater) snapshot() desktopUpdateStatus {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.status
}

func (u *desktopUpdater) set(state, detail string) {
	u.mu.Lock()
	u.status.State = state
	u.status.Detail = detail
	u.status.UpdatedAt = time.Now().UnixMilli()
	u.mu.Unlock()
}

func validDesktopReleaseTag(tag string) bool {
	return tag != "" && !strings.Contains(tag, "..") && desktopReleaseTagPattern.MatchString(tag)
}

func validDesktopReleaseFilename(name string) bool {
	return name != "" && name != "." && name != ".." && !strings.Contains(name, "..") && desktopReleaseFilePattern.MatchString(name)
}

func isValidDesktopSHA256(sha string) bool {
	if len(sha) != 64 {
		return false
	}
	for i := 0; i < len(sha); i++ {
		c := sha[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

func desktopChecksumFor(content []byte, name string) (string, error) {
	for _, line := range strings.Split(string(content), "\n") {
		f := strings.Fields(line)
		if len(f) == 2 && strings.TrimPrefix(f[1], "*") == name && isValidDesktopSHA256(f[0]) {
			return strings.ToLower(f[0]), nil
		}
	}
	return "", fmt.Errorf("checksum missing for %s", name)
}

// trustedDesktopURL validates an initial GitHub Release download URL.
// It strictly accepts https://github.com/Hebi8/hebi8-Orbit/releases/download/<tag>/<filename>
// with no dot-segments, percent-encoded traversal, query, fragment, userinfo, or port.
func trustedDesktopURL(raw string) bool {
	if raw == "" || strings.ContainsAny(raw, "?#%\\") {
		return false
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme != "https" || parsed.User != nil || parsed.Port() != "" || strings.ToLower(parsed.Host) != "github.com" {
		return false
	}
	if parsed.RawQuery != "" || parsed.ForceQuery || parsed.Fragment != "" || parsed.RawFragment != "" {
		return false
	}
	if parsed.RawPath != "" || parsed.Path != parsed.EscapedPath() || path.Clean(parsed.Path) != parsed.Path {
		return false
	}
	segs := strings.Split(strings.TrimPrefix(parsed.Path, "/"), "/")
	if len(segs) != 6 {
		return false
	}
	return segs[0] == "Hebi8" &&
		segs[1] == "hebi8-Orbit" &&
		segs[2] == "releases" &&
		segs[3] == "download" &&
		validDesktopReleaseTag(segs[4]) &&
		validDesktopReleaseFilename(segs[5])
}

// trustedDesktopRedirectURL validates a redirect target URL during desktop release downloads.
func trustedDesktopRedirectURL(raw string) bool {
	if raw == "" || strings.Contains(raw, "\\") {
		return false
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme != "https" || parsed.User != nil || parsed.Port() != "" || strings.Contains(parsed.Host, ":") {
		return false
	}
	host := strings.ToLower(parsed.Host)
	if host == "github.com" {
		return trustedDesktopURL(raw)
	}
	if host == "release-assets.githubusercontent.com" || host == "objects.githubusercontent.com" {
		if strings.Contains(parsed.Path, "..") || strings.Contains(strings.ToLower(parsed.EscapedPath()), "%2e") {
			return false
		}
		return true
	}
	return false
}

func downloadDesktop(ctx context.Context, baseClient *http.Client, raw string) ([]byte, error) {
	if !trustedDesktopURL(raw) {
		return nil, errors.New("untrusted update URL")
	}
	req, err := http.NewRequestWithContext(ctx, "GET", raw, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "hebi8-orbit-updater")
	var client http.Client
	if baseClient != nil {
		client = *baseClient
	} else {
		client = http.Client{Timeout: 5 * time.Minute}
	}
	origRedirect := client.CheckRedirect
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		if !trustedDesktopRedirectURL(req.URL.String()) {
			return errors.New("untrusted update redirect")
		}
		if origRedirect != nil {
			return origRedirect(req, via)
		}
		return nil
	}
	res, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("download: %s", res.Status)
	}
	b, err := io.ReadAll(io.LimitReader(res.Body, maxDesktopArchiveSize+1))
	if err != nil {
		return nil, err
	}
	if len(b) > maxDesktopArchiveSize {
		return nil, errors.New("asset too large")
	}
	return b, nil
}

func extractDesktopZip(data []byte, stageDir string) (string, error) {
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return "", err
	}
	bundle := filepath.Join(stageDir, "hebi8-Orbit.app")
	var total uint64
	for _, f := range zr.File {
		clean := filepath.Clean(filepath.FromSlash(f.Name))
		if filepath.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) || strings.Contains(clean, ":") || f.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("unsafe desktop ZIP entry %q", f.Name)
		}
		if clean == "__MACOSX" || strings.HasPrefix(clean, "__MACOSX"+string(filepath.Separator)) || strings.HasPrefix(filepath.Base(clean), "._") {
			continue
		}
		if !strings.HasPrefix(clean, "hebi8-Orbit.app"+string(filepath.Separator)) && clean != "hebi8-Orbit.app" {
			return "", fmt.Errorf("unexpected desktop ZIP entry %q", f.Name)
		}
		if f.FileInfo().IsDir() {
			continue
		}
		if f.UncompressedSize64 > maxDesktopArchiveSize || total+f.UncompressedSize64 > maxDesktopArchiveSize {
			return "", errors.New("desktop ZIP entry too large")
		}
		rc, err := f.Open()
		if err != nil {
			return "", err
		}
		b, err := io.ReadAll(io.LimitReader(rc, maxDesktopArchiveSize+1))
		rc.Close()
		if err != nil {
			return "", err
		}
		if uint64(len(b)) != f.UncompressedSize64 {
			return "", errors.New("ZIP size mismatch")
		}
		total += uint64(len(b))
		dst := filepath.Join(stageDir, clean)
		if err = os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return "", err
		}
		perm := f.Mode().Perm()
		if perm == 0 {
			perm = 0o644
		}
		entry := filepath.ToSlash(clean)
		if strings.HasPrefix(entry, "hebi8-Orbit.app/Contents/MacOS/") || strings.HasPrefix(entry, "hebi8-Orbit.app/Contents/Resources/bin/") {
			perm |= 0o111
		}
		if err = os.WriteFile(dst, b, perm); err != nil {
			return "", err
		}
	}
	for _, name := range []string{"Contents/Info.plist", "Contents/MacOS/h8o-client", "Contents/Resources/bin/h8o-hub", "Contents/Resources/bin/h8o-runner", "Contents/Resources/bin/h8o"} {
		if _, err := os.Stat(filepath.Join(bundle, name)); err != nil {
			return "", fmt.Errorf("incomplete app bundle: %s", name)
		}
	}
	return bundle, nil
}

func (u *desktopUpdater) validateRequest(r desktopUpdateRequest) error {
	if !validDesktopReleaseTag(r.Version) {
		return errors.New("invalid release version")
	}
	expectedName := desktopExpectedAssetName(r.Version, u.goos, u.goarch)
	if expectedName == "" {
		return errors.New("desktop self-update unsupported on this platform")
	}
	expectedURL := "https://github.com/" + desktopReleaseRepo + "/releases/download/" + r.Version + "/" + expectedName
	if r.AssetName != expectedName || !trustedDesktopURL(r.AssetURL) || r.AssetURL != expectedURL {
		return errors.New("invalid update asset")
	}
	if r.SHA256 != "" && !isValidDesktopSHA256(r.SHA256) {
		return errors.New("invalid SHA256")
	}
	return nil
}

// startApply validates the request and acquires the update lock synchronously,
// then launches download/verification/installation asynchronously so HTTP 202 returns immediately.
func (u *desktopUpdater) startApply(r desktopUpdateRequest) (desktopUpdateStatus, error) {
	if err := u.validateRequest(r); err != nil {
		return desktopUpdateStatus{}, err
	}
	u.mu.Lock()
	if !u.status.CanSelfUpdate {
		u.mu.Unlock()
		return desktopUpdateStatus{}, errors.New("desktop self-update unsupported on this platform")
	}
	if u.busy {
		u.mu.Unlock()
		return desktopUpdateStatus{}, errDesktopUpdateBusy
	}
	u.busy = true
	u.status.State = "downloading"
	u.status.Detail = ""
	u.status.UpdatedAt = time.Now().UnixMilli()
	snap := u.status
	u.wg.Add(1)
	u.mu.Unlock()

	go func() {
		defer u.wg.Done()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		defer cancel()
		_ = u.runApply(ctx, r)
	}()
	return snap, nil
}

func (u *desktopUpdater) runApply(ctx context.Context, r desktopUpdateRequest) (retErr error) {
	defer func() {
		if retErr != nil {
			u.mu.Lock()
			u.status.State = "failed"
			u.status.Detail = retErr.Error()
			u.status.UpdatedAt = time.Now().UnixMilli()
			u.busy = false
			u.mu.Unlock()
		}
	}()

	u.set("downloading", "")
	checksumsURL := "https://github.com/" + desktopReleaseRepo + "/releases/download/" + r.Version + "/SHA256SUMS.txt"
	sums, err := downloadDesktop(ctx, u.httpClient, checksumsURL)
	if err != nil {
		return fmt.Errorf("download checksums: %w", err)
	}
	expectedSHA, err := desktopChecksumFor(sums, r.AssetName)
	if err != nil {
		return err
	}
	if r.SHA256 != "" && !strings.EqualFold(expectedSHA, r.SHA256) {
		return errors.New("requested SHA256 differs from release checksums")
	}

	data, err := downloadDesktop(ctx, u.httpClient, r.AssetURL)
	if err != nil {
		return err
	}
	u.set("verifying", "")
	sum := sha256.Sum256(data)
	actualSHA := hex.EncodeToString(sum[:])
	if !strings.EqualFold(actualSHA, expectedSHA) {
		return errors.New("SHA256 mismatch")
	}
	if r.SHA256 != "" && !strings.EqualFold(actualSHA, r.SHA256) {
		return errors.New("SHA256 mismatch")
	}

	exe, err := resolveDesktopExecutable(u.exe)
	if err != nil {
		return err
	}
	target := exe
	if u.goos == "darwin" {
		target = findAppBundle(exe)
		if target == "" {
			return errors.New("not running inside an app bundle")
		}
	}
	stageDir, err := os.MkdirTemp(filepath.Dir(target), ".h8o-desktop-")
	if err != nil {
		return err
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.RemoveAll(stageDir)
		}
	}()

	var staged string
	if u.goos == "darwin" {
		staged, err = extractDesktopZip(data, stageDir)
		if err != nil {
			return err
		}
		if err = exec.CommandContext(ctx, "codesign", "--verify", "--deep", "--strict", staged).Run(); err != nil {
			return fmt.Errorf("app signature verification failed: %w", err)
		}
	} else if strings.HasSuffix(r.AssetName, ".zip") {
		staged, err = extractDesktopBinaryZip(data, stageDir)
		if err != nil {
			return err
		}
	} else {
		staged, err = extractDesktopBinaryTar(data, stageDir)
		if err != nil {
			return err
		}
	}

	u.set("installing", "")
	helperPattern := "h8o-update-helper-*"
	if u.goos == "windows" {
		helperPattern += ".exe"
	}
	helper, err := os.CreateTemp("", helperPattern)
	if err != nil {
		return err
	}
	helperPath := helper.Name()
	oldBytes, err := os.ReadFile(exe)
	if err != nil {
		helper.Close()
		_ = os.Remove(helperPath)
		return err
	}
	if _, err = helper.Write(oldBytes); err != nil {
		helper.Close()
		_ = os.Remove(helperPath)
		return err
	}
	if err = helper.Chmod(0o700); err != nil {
		helper.Close()
		_ = os.Remove(helperPath)
		return err
	}
	if err = helper.Close(); err != nil {
		_ = os.Remove(helperPath)
		return err
	}
	args := append([]string{"--update-helper", fmt.Sprint(os.Getpid()), target, staged}, os.Args[1:]...)
	startHelper := u.startHelper
	if startHelper == nil {
		startHelper = func(p string, a []string) error { return exec.Command(p, a...).Start() }
	}
	if err = startHelper(helperPath, args); err != nil {
		_ = os.Remove(helperPath)
		return err
	}
	cleanup = false
	u.set("restarting", "")
	if u.exit != nil {
		go func() { time.Sleep(300 * time.Millisecond); u.exit() }()
	}
	return nil
}

func extractDesktopBinaryTar(data []byte, stageDir string) (string, error) {
	gz, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return "", err
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", err
		}
		clean := filepath.Clean(filepath.FromSlash(h.Name))
		if filepath.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) || strings.Contains(clean, ":") {
			return "", errors.New("unsafe client archive")
		}
		if (h.Typeflag != tar.TypeReg && h.Typeflag != tar.TypeRegA) || filepath.Base(clean) != "h8o-client" {
			continue
		}
		if h.Size < 0 || h.Size > maxDesktopBinarySize {
			return "", errors.New("client binary too large")
		}
		b, err := io.ReadAll(io.LimitReader(tr, maxDesktopBinarySize+1))
		if err != nil || int64(len(b)) != h.Size {
			return "", errors.New("invalid client binary")
		}
		p := filepath.Join(stageDir, "h8o-client")
		return p, os.WriteFile(p, b, 0o755)
	}
	return "", errors.New("client binary missing")
}

func extractDesktopBinaryZip(data []byte, stageDir string) (string, error) {
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return "", err
	}
	for _, f := range zr.File {
		clean := filepath.Clean(filepath.FromSlash(f.Name))
		if filepath.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) || strings.Contains(clean, ":") {
			return "", errors.New("unsafe client archive")
		}
		if f.FileInfo().IsDir() || filepath.Base(clean) != "h8o-client.exe" {
			continue
		}
		if f.Mode()&os.ModeSymlink != 0 {
			return "", errors.New("unsafe client archive symlink")
		}
		if f.UncompressedSize64 > maxDesktopBinarySize {
			return "", errors.New("client binary too large")
		}
		rc, err := f.Open()
		if err != nil {
			return "", err
		}
		b, err := io.ReadAll(io.LimitReader(rc, maxDesktopBinarySize+1))
		rc.Close()
		if err != nil {
			return "", err
		}
		if len(b) > maxDesktopBinarySize {
			return "", errors.New("client binary too large")
		}
		if uint64(len(b)) != f.UncompressedSize64 {
			return "", errors.New("client binary size mismatch")
		}
		p := filepath.Join(stageDir, "h8o-client.exe")
		return p, os.WriteFile(p, b, 0o755)
	}
	return "", errors.New("client binary missing")
}

func runDesktopUpdateHelper(args []string) error {
	if len(args) < 3 {
		return errors.New("invalid helper arguments")
	}
	pid, err := strconv.Atoi(args[0])
	if err != nil || pid <= 0 {
		return errors.New("invalid desktop PID")
	}
	target, staged := args[1], args[2]
	stageDir := filepath.Dir(staged)
	if !strings.HasPrefix(filepath.Base(stageDir), ".h8o-desktop-") || filepath.Dir(stageDir) != filepath.Dir(target) {
		return errors.New("invalid update staging path")
	}
	if runtime.GOOS != "windows" {
		_ = os.Remove(os.Args[0])
	}
	defer os.RemoveAll(stageDir)
	if err := waitForProcessExit(pid, 30*time.Second); err != nil {
		return err
	}
	if err := swapDesktopBundle(target, staged); err != nil {
		return err
	}
	if strings.HasSuffix(target, ".app") {
		_ = exec.Command("xattr", "-dr", "com.apple.quarantine", target).Run()
		openArgs := []string{"-n", target}
		if len(args) > 3 {
			openArgs = append(openArgs, "--args")
			openArgs = append(openArgs, args[3:]...)
		}
		return exec.Command("open", openArgs...).Start()
	}
	return exec.Command(target, args[3:]...).Start()
}

func swapDesktopBundle(target, staged string) error {
	bak := target + ".bak"
	if err := os.RemoveAll(bak); err != nil {
		return fmt.Errorf("remove previous backup: %w", err)
	}
	if err := os.Rename(target, bak); err != nil {
		return err
	}
	if err := os.Rename(staged, target); err != nil {
		_ = os.Rename(bak, target)
		return err
	}
	_ = os.RemoveAll(bak)
	return nil
}

func newLocalUpdateHandler(getHubURL func() string, setupOrigin string, u *desktopUpdater) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !checkDesktopHelperOrigin(w, r, getHubURL, setupOrigin, "GET, POST, OPTIONS", true) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet {
			_ = json.NewEncoder(w).Encode(u.snapshot())
			return
		}
		var body desktopUpdateRequest
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&body); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
			return
		}
		snap, err := u.startApply(body)
		if err != nil {
			status := http.StatusBadRequest
			if errors.Is(err, errDesktopUpdateBusy) {
				status = http.StatusConflict
			}
			w.WriteHeader(status)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
			return
		}
		w.WriteHeader(http.StatusAccepted)
		_ = json.NewEncoder(w).Encode(snap)
	}
}
