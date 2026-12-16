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
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/updater"
)

type desktopRoundTripFunc func(*http.Request) (*http.Response, error)

func (f desktopRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func desktopAppZip(t *testing.T, extra ...string) []byte {
	t.Helper()
	const contents = "hebi8-Orbit.app/Contents/"
	entries := []string{
		contents + "Info.plist", contents + "MacOS/h8o-client",
		contents + "Resources/bin/h8o-hub", contents + "Resources/bin/h8o-runner", contents + "Resources/bin/h8o", contents + "Resources/bin/h8o-busd",
	}
	var b bytes.Buffer
	zw := zip.NewWriter(&b)
	for _, name := range append(entries, extra...) {
		header := &zip.FileHeader{Name: name}
		header.SetMode(0)
		w, e := zw.CreateHeader(header)
		if e != nil {
			t.Fatal(e)
		}
		_, _ = w.Write([]byte("fixture"))
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func TestExtractDesktopZipSkipsAppleDouble(t *testing.T) {
	const contents = "hebi8-Orbit.app/Contents/"
	data := desktopAppZip(t,
		"__MACOSX/"+contents+"metadata",
		contents+"MacOS/._h8o-client", contents+"._Info.plist",
		contents+"CodeResources", contents+"_CodeSignature/CodeResources",
	)
	dir := t.TempDir()
	bundle, err := updater.ExtractAppBundle(data, dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := filepath.WalkDir(dir, func(path string, entry os.DirEntry, err error) error {
		if err == nil && (entry.Name() == "__MACOSX" || strings.HasPrefix(entry.Name(), "._")) {
			t.Errorf("unexpected ZIP metadata on disk: %s", path)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"Contents/CodeResources", "Contents/_CodeSignature/CodeResources"} {
		if b, err := os.ReadFile(filepath.Join(bundle, name)); err != nil || string(b) != "fixture" {
			t.Errorf("missing or damaged signature resource %s: %v", name, err)
		}
	}
}

func TestDesktopAppZipDryRun(t *testing.T) {
	dir := t.TempDir()
	path, e := updater.ExtractAppBundle(desktopAppZip(t), dir)
	if e != nil {
		t.Fatal(e)
	}
	for entry, want := range map[string]os.FileMode{
		"Contents/MacOS/h8o-client":         0o755,
		"Contents/Resources/bin/h8o-hub":    0o755,
		"Contents/Resources/bin/h8o-runner": 0o755,
		"Contents/Info.plist":               0o644,
	} {
		fi, err := os.Stat(filepath.Join(path, entry))
		if err != nil {
			t.Fatal(err)
		}
		if got := fi.Mode().Perm(); got != want {
			t.Fatalf("%s permissions %o, want %o", entry, got, want)
		}
	}
	var bad bytes.Buffer
	z := zip.NewWriter(&bad)
	w, _ := z.Create("../escape")
	_, _ = w.Write([]byte("bad"))
	_ = z.Close()
	if _, e = updater.ExtractAppBundle(bad.Bytes(), t.TempDir()); e == nil {
		t.Fatal("accepted ZipSlip")
	}
}

func TestDesktopAppSwapDryRunRemovesBackupAndRollsBack(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "Orbit.app")
	stageDir := filepath.Join(root, ".h8o-desktop-test")
	staged := filepath.Join(stageDir, "hebi8-Orbit.app")
	for p, body := range map[string]string{
		filepath.Join(target, "Contents", "marker"): "old",
		filepath.Join(staged, "Contents", "marker"): "new",
	} {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := updater.SwapStaged(target, staged); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(target, "Contents", "marker"))
	if err != nil || string(got) != "new" {
		t.Fatalf("target marker = %q %v", got, err)
	}
	if _, err := os.Stat(target + ".bak"); !os.IsNotExist(err) {
		t.Fatalf("expected %s.bak to be removed after swap, stat err=%v", target, err)
	}

	// Rollback when staged path does not exist.
	if err := updater.SwapStaged(target, filepath.Join(stageDir, "missing.app")); err == nil {
		t.Fatal("expected swap with missing staged bundle to fail")
	}
	got, err = os.ReadFile(filepath.Join(target, "Contents", "marker"))
	if err != nil || string(got) != "new" {
		t.Fatalf("rollback failed: target marker = %q %v", got, err)
	}
}

func TestDesktopApplySignedAppUsesStagedRunner(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("requires macOS codesign")
	}
	const name = "h8o-client-v0.4.0-darwin-arm64.zip"
	const base = "https://github.com/Hebi8/hebi8-Orbit/releases/download/v0.4.0/"
	app, err := updater.ExtractAppBundle(desktopAppZip(t), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	plist := `<plist version="1.0"><dict>
<key>CFBundleExecutable</key><string>h8o-client</string>
<key>CFBundleIdentifier</key><string>org.example.orbit.test</string>
<key>CFBundlePackageType</key><string>APPL</string></dict></plist>`
	if err := os.WriteFile(filepath.Join(app, "Contents/Info.plist"), []byte(plist), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CGO_ENABLED", "0")
	client := filepath.Join(app, "Contents/MacOS/h8o-client")
	runner := filepath.Join(app, "Contents/Resources/bin/h8o-runner")
	for _, file := range []string{client, runner} {
		if err := os.Remove(file); err != nil {
			t.Fatal(err)
		}
	}
	archive := filepath.Join(t.TempDir(), name)
	pack := exec.Command("ditto", "-c", "-k", "--norsrc", "--keepParent", app, archive)
	for _, cmd := range []*exec.Cmd{
		exec.Command("go", "build", "-o", client, "."),
		exec.Command("go", "build", "-C", "..", "-o", runner, "./cmd/h8o-runner"),
		exec.Command("codesign", "-f", "-s", "-", "--options", "runtime", runner),
		exec.Command("codesign", "-f", "-s", "-", "--options", "runtime", app),
		pack,
	} {
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%s: %v: %s", cmd, err, out)
		}
	}
	data, err := os.ReadFile(archive)
	if err != nil {
		t.Fatal(err)
	}
	manifest := fmt.Sprintf("%x  %s\n", sha256.Sum256(data), name)
	hc := &http.Client{Transport: desktopRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		var body io.Reader = bytes.NewReader(data)
		if req.URL.String() == base+"SHA256SUMS.txt" {
			body = strings.NewReader(manifest)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(body)}, nil
	})}

	// The installed app contains placeholders. Only the staged Runner can perform the swap.
	root := t.TempDir()
	target, err := updater.ExtractAppBundle(desktopAppZip(t), root)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", root)
	t.Setenv("PATH", root+":/usr/bin:/bin")
	t.Setenv("OUTPUT", filepath.Join(root, "relaunch"))
	for _, tool := range []string{"xattr", "open"} {
		script := "#!/bin/sh\nprintf '%s\\n' \"${0##*/}\" \"$@\" >> \"$OUTPUT\"\n"
		if err := os.WriteFile(filepath.Join(root, tool), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	u := newDesktopUpdaterFor(filepath.Join(target, "Contents/MacOS/h8o-client"), "darwin", "arm64", hc, nil)
	target = u.snapshot().BundlePath
	u.startHelper = func(path string, args []string) error {
		if !strings.HasPrefix(filepath.Base(path), "h8o-desktop-helper-") || len(args) < 4 ||
			args[0] != "--desktop-update-helper" || args[1] != strconv.Itoa(os.Getpid()) || args[2] != target ||
			!slices.Equal(args[4:], os.Args[1:]) {
			t.Fatalf("unexpected desktop handoff: %s %q", path, args)
		}
		// Use a reaped PID so the helper can finish while the test stays alive.
		args[1] = strconv.Itoa(pack.Process.Pid)
		args = append(args[:4], "--config-dir", "folder with spaces")
		if out, err := exec.CommandContext(t.Context(), path, args...).CombinedOutput(); err != nil {
			t.Fatalf("detached helper: %v: %s", err, out)
		}
		for _, p := range []string{path, filepath.Dir(args[3]), target + ".bak"} {
			if _, err := os.Stat(p); !os.IsNotExist(err) {
				t.Errorf("update left %s: %v", p, err)
			}
		}
		return nil
	}
	if err := u.runApply(t.Context(), desktopUpdateRequest{Version: "v0.4.0", AssetName: name, AssetURL: base + name}); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("codesign", "--verify", "--deep", "--strict", target).CombinedOutput(); err != nil {
		t.Fatalf("installed app: %v: %s", err, out)
	}
	want := "xattr\n-dr\ncom.apple.quarantine\n" + target + "\nopen\n-n\n" + target + "\n--args\n--config-dir\nfolder with spaces\n"
	var got []byte
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		got, _ = os.ReadFile(os.Getenv("OUTPUT"))
		if string(got) == want {
			return
		}
	}
	t.Fatalf("relaunch got %q, want %q", got, want)
}

func TestDesktopURLAllowlistAndRedirects(t *testing.T) {
	valid := "https://github.com/Hebi8/hebi8-Orbit/releases/download/v0.4.0/h8o-client-v0.4.0-linux-amd64.tar.gz"
	if !trustedDesktopURL(valid) {
		t.Fatalf("rejected valid URL %q", valid)
	}
	badURLs := []string{
		"https://github.com/Hebi8/hebi8-Orbit/releases/download/../../../../attacker/evil/releases/download/v1.0.0/h8o-client-v1.0.0-linux-amd64.tar.gz",
		"https://github.com/Hebi8/hebi8-Orbit/releases/download/v0.4.0/%2e%2e/evil.tar.gz",
		"https://release-assets.githubusercontent.com/anything/h8o-client-v0.4.0-linux-amd64.tar.gz",
		"https://objects.githubusercontent.com/anything/h8o-client-v0.4.0-linux-amd64.tar.gz",
		"https://github.com/Hebi8/hebi8-Orbit/releases/download/v0.4.0/h8o-client-v0.4.0-linux-amd64.tar.gz?x=1",
		"https://github.com/Hebi8/hebi8-Orbit/releases/download/v0.4.0/h8o-client-v0.4.0-linux-amd64.tar.gz#f",
		"https://user:@github.com/Hebi8/hebi8-Orbit/releases/download/v0.4.0/h8o-client-v0.4.0-linux-amd64.tar.gz",
		"https://github.com:443/Hebi8/hebi8-Orbit/releases/download/v0.4.0/h8o-client-v0.4.0-linux-amd64.tar.gz",
		"http://github.com/Hebi8/hebi8-Orbit/releases/download/v0.4.0/h8o-client-v0.4.0-linux-amd64.tar.gz",
	}
	for _, u := range badURLs {
		if trustedDesktopURL(u) {
			t.Errorf("accepted untrusted initial desktop URL %q", u)
		}
	}

	// Verify downloadDesktop enforces CheckRedirect allowlist.
	for _, tc := range []struct {
		name       string
		redirectTo string
		wantOK     bool
	}{
		{"release-assets ok", "https://release-assets.githubusercontent.com/dl/1?jwt=abc", true},
		{"objects ok", "https://objects.githubusercontent.com/dl/1?sig=xyz", true},
		{"evil host blocked", "https://evil.example.com/client.tar.gz", false},
		{"http downgrade blocked", "http://release-assets.githubusercontent.com/dl/1", false},
		{"port blocked", "https://release-assets.githubusercontent.com:8443/dl/1", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			redirected := false
			hc := &http.Client{Transport: desktopRoundTripFunc(func(req *http.Request) (*http.Response, error) {
				if !redirected {
					redirected = true
					return &http.Response{
						StatusCode: http.StatusFound,
						Header:     http.Header{"Location": []string{tc.redirectTo}},
						Body:       io.NopCloser(strings.NewReader("")),
						Request:    req,
					}, nil
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{},
					Body:       io.NopCloser(strings.NewReader("payload")),
					Request:    req,
				}, nil
			})}
			got, err := downloadDesktop(context.Background(), hc, valid)
			if tc.wantOK && (err != nil || string(got) != "payload") {
				t.Fatalf("expected success, got %q err=%v", got, err)
			}
			if !tc.wantOK && err == nil {
				t.Fatalf("expected redirect to %q to fail", tc.redirectTo)
			}
		})
	}
}

func TestDesktopApplyVerifiesSHA256SUMSAndCleansOuterStageDir(t *testing.T) {
	assetName := "h8o-client-v0.4.0-linux-amd64.tar.gz"
	assetURL := "https://github.com/Hebi8/hebi8-Orbit/releases/download/v0.4.0/" + assetName
	sumsURL := "https://github.com/Hebi8/hebi8-Orbit/releases/download/v0.4.0/SHA256SUMS.txt"

	// Build a valid gzip-tar archive missing h8o-client so extraction fails AFTER SHA256SUMS verification.
	var badArchive bytes.Buffer
	gz := gzip.NewWriter(&badArchive)
	tw := tar.NewWriter(gz)
	_ = tw.WriteHeader(&tar.Header{Name: "other.txt", Mode: 0o644, Size: 2})
	_, _ = tw.Write([]byte("hi"))
	_ = tw.Close()
	_ = gz.Close()
	archiveBytes := badArchive.Bytes()
	sum := sha256.Sum256(archiveBytes)
	realSHA := hex.EncodeToString(sum[:])

	root := t.TempDir()
	exePath := filepath.Join(root, "h8o-client")
	_ = os.WriteFile(exePath, []byte("old-client"), 0o755)

	// 1) Caller passes mismatched SHA256 vs SHA256SUMS.txt -> must reject and set failed.
	sumsBody := realSHA + "  " + assetName + "\n"
	hc := &http.Client{Transport: desktopRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch req.URL.String() {
		case sumsURL:
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(sumsBody)), Header: http.Header{}, Request: req}, nil
		case assetURL:
			return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(archiveBytes)), Header: http.Header{}, Request: req}, nil
		default:
			return &http.Response{StatusCode: 404, Body: io.NopCloser(strings.NewReader("")), Header: http.Header{}, Request: req}, nil
		}
	})}
	u := newDesktopUpdaterFor(exePath, "linux", "amd64", hc, nil)
	if _, err := u.startApply(desktopUpdateRequest{
		Version:   "v0.4.0",
		AssetURL:  assetURL,
		AssetName: assetName,
		SHA256:    strings.Repeat("0", 64),
	}); err != nil {
		t.Fatalf("startApply failed unexpectedly: %v", err)
	}
	u.wg.Wait()
	st := u.snapshot()
	if st.State != "failed" || !strings.Contains(st.Detail, "differs from release checksums") {
		t.Fatalf("expected failed mismatch against SHA256SUMS.txt, got %+v", st)
	}

	// 2) Caller omits SHA256 -> SHA256SUMS.txt still verifies digest; extraction fails and cleans outer stageDir & sets failed.
	if _, err := u.startApply(desktopUpdateRequest{
		Version:   "v0.4.0",
		AssetURL:  assetURL,
		AssetName: assetName,
	}); err != nil {
		t.Fatalf("startApply without caller sha256 failed: %v", err)
	}
	u.wg.Wait()
	st = u.snapshot()
	if st.State != "failed" || !strings.Contains(st.Detail, "client binary missing") {
		t.Fatalf("expected failed state after extract error, got %+v", st)
	}
	entries, _ := os.ReadDir(root)
	for _, ent := range entries {
		if strings.HasPrefix(ent.Name(), ".h8o-desktop-") {
			t.Fatalf("outer stageDir leaked on error: %s", ent.Name())
		}
	}
}

func TestDesktopLocalUpdateHandlerAsync202And409AndJSONErrors(t *testing.T) {
	assetName := "h8o-client-v0.4.0-linux-amd64.tar.gz"
	assetURL := "https://github.com/Hebi8/hebi8-Orbit/releases/download/v0.4.0/" + assetName

	blockCh := make(chan struct{})
	startedCh := make(chan struct{}, 1)
	hc := &http.Client{Transport: desktopRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		select {
		case startedCh <- struct{}{}:
		default:
		}
		<-blockCh
		return &http.Response{StatusCode: 500, Status: "500 Internal Server Error", Body: io.NopCloser(strings.NewReader("")), Header: http.Header{}, Request: req}, nil
	})}

	exePath := filepath.Join(t.TempDir(), "h8o-client")
	_ = os.WriteFile(exePath, []byte("old-client"), 0o755)
	u := newDesktopUpdaterFor(exePath, "linux", "amd64", hc, nil)
	origin := "http://127.0.0.1:4310"
	handler := newLocalUpdateHandler(func() string { return origin }, origin, u)

	doPost := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/local-update/apply", strings.NewReader(body))
		req.Header.Set("Origin", origin)
		req.Header.Set("X-Orbit-Request", "1")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		handler(rec, req)
		return rec
	}

	// Bad JSON must return 400 JSON (not plain text).
	recBad := doPost("{not-json")
	if recBad.Code != http.StatusBadRequest {
		t.Fatalf("bad JSON status = %d, want 400", recBad.Code)
	}
	var errPayload map[string]string
	if err := json.Unmarshal(recBad.Body.Bytes(), &errPayload); err != nil || errPayload["error"] == "" {
		t.Fatalf("bad JSON did not return JSON error: %q", recBad.Body.String())
	}

	// Valid request must return 202 immediately without blocking on download.
	update := desktopUpdateRequest{Version: "v0.4.0", AssetURL: assetURL, AssetName: assetName}
	validBody, _ := json.Marshal(update)
	recOK := doPost(string(validBody))
	if recOK.Code != http.StatusAccepted {
		t.Fatalf("valid apply status = %d, want 202 body=%s", recOK.Code, recOK.Body.String())
	}
	<-startedCh

	bridge := &desktopBridge{
		configDir: t.TempDir(), updater: u,
		getHubURL: func() string { return origin },
		callerURL: func(context.Context) string { return origin },
	}
	if status, err := bridge.GetUpdateStatus(t.Context()); err != nil || status.State != "downloading" {
		t.Errorf("native status during HTTP download: %+v %v", status, err)
	}
	if _, err := bridge.ApplyUpdate(t.Context(), update); !errors.Is(err, errDesktopUpdateBusy) {
		t.Errorf("concurrent native update should share the HTTP lock: %v", err)
	}

	// Concurrent request while busy must return 409 Conflict JSON.
	recBusy := doPost(string(validBody))
	if recBusy.Code != http.StatusConflict {
		t.Fatalf("busy apply status = %d, want 409 body=%s", recBusy.Code, recBusy.Body.String())
	}
	errPayload = nil
	if err := json.Unmarshal(recBusy.Body.Bytes(), &errPayload); err != nil || errPayload["error"] == "" {
		t.Fatalf("409 response not JSON: %q", recBusy.Body.String())
	}

	close(blockCh)
	u.wg.Wait()
	st := u.snapshot()
	if st.State != "failed" || st.Detail == "" {
		t.Fatalf("expected failed transition after background error, got %+v", st)
	}
}

func TestExtractDesktopBinaryZipGuards(t *testing.T) {
	// Directory named h8o-client.exe/ must be skipped while extracting the real file.
	var good bytes.Buffer
	zw := zip.NewWriter(&good)
	_, _ = zw.Create("pkg/h8o-client.exe/")
	w, _ := zw.Create("pkg/nested/h8o-client.exe")
	_, _ = w.Write([]byte("win-binary"))
	_ = zw.Close()

	gotPath, err := extractDesktopBinaryZip(good.Bytes(), t.TempDir())
	if err != nil {
		t.Fatalf("extractDesktopBinaryZip failed: %v", err)
	}
	b, _ := os.ReadFile(gotPath)
	if string(b) != "win-binary" {
		t.Fatalf("extracted = %q, want win-binary", b)
	}

	// Traversal must be rejected.
	var bad bytes.Buffer
	zw2 := zip.NewWriter(&bad)
	w2, _ := zw2.Create("../h8o-client.exe")
	_, _ = w2.Write([]byte("evil"))
	_ = zw2.Close()
	if _, err := extractDesktopBinaryZip(bad.Bytes(), t.TempDir()); err == nil {
		t.Fatal("accepted ZipSlip traversal in extractDesktopBinaryZip")
	}
}

func TestDesktopBusyHeldThroughRestartingReturns409(t *testing.T) {
	assetName := "h8o-client-v0.4.0-linux-amd64.tar.gz"
	assetURL := "https://github.com/Hebi8/hebi8-Orbit/releases/download/v0.4.0/" + assetName
	sumsURL := "https://github.com/Hebi8/hebi8-Orbit/releases/download/v0.4.0/SHA256SUMS.txt"

	var archive bytes.Buffer
	gz := gzip.NewWriter(&archive)
	tw := tar.NewWriter(gz)
	binBody := []byte("new-desktop-client")
	_ = tw.WriteHeader(&tar.Header{Name: "h8o-client-v0.4.0-linux-amd64/h8o-client", Mode: 0o755, Size: int64(len(binBody))})
	_, _ = tw.Write(binBody)
	_ = tw.Close()
	_ = gz.Close()
	archiveBytes := archive.Bytes()
	sum := sha256.Sum256(archiveBytes)
	sha := hex.EncodeToString(sum[:])

	hc := &http.Client{Transport: desktopRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch req.URL.String() {
		case sumsURL:
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(sha + "  " + assetName + "\n")), Header: http.Header{}, Request: req}, nil
		case assetURL:
			return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(archiveBytes)), Header: http.Header{}, Request: req}, nil
		default:
			return &http.Response{StatusCode: 404, Body: io.NopCloser(strings.NewReader("")), Header: http.Header{}, Request: req}, nil
		}
	})}

	exePath := filepath.Join(t.TempDir(), "h8o-client")
	_ = os.WriteFile(exePath, []byte("old-client"), 0o755)
	exitCalled := make(chan struct{})
	u := newDesktopUpdaterFor(exePath, "linux", "amd64", hc, func() { close(exitCalled) })
	u.startHelper = func(helperPath string, _ []string) error {
		_ = os.Remove(helperPath)
		return nil
	}

	origin := "http://127.0.0.1:4310"
	handler := newLocalUpdateHandler(func() string { return origin }, origin, u)
	body, _ := json.Marshal(desktopUpdateRequest{
		Version:   "v0.4.0",
		AssetURL:  assetURL,
		AssetName: assetName,
		SHA256:    sha,
	})
	doPost := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/local-update/apply", bytes.NewReader(body))
		req.Header.Set("Origin", origin)
		req.Header.Set("X-Orbit-Request", "1")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		handler(rec, req)
		return rec
	}

	rec1 := doPost()
	if rec1.Code != http.StatusAccepted {
		t.Fatalf("first apply status = %d, want 202 body=%s", rec1.Code, rec1.Body.String())
	}
	u.wg.Wait()
	if st := u.snapshot(); st.State != "restarting" {
		t.Fatalf("expected restarting state after helper launch, got %+v", st)
	}

	// Second apply during restarting MUST return 409 Conflict instead of racing on install target.
	rec2 := doPost()
	if rec2.Code != http.StatusConflict {
		t.Fatalf("second apply during restarting status = %d, want 409 body=%s", rec2.Code, rec2.Body.String())
	}
	<-exitCalled
}
