package updater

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
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

func tarAsset(files map[string]string) []byte {
	var b bytes.Buffer
	gz := gzip.NewWriter(&b)
	tr := tar.NewWriter(gz)
	for name, body := range files {
		_ = tr.WriteHeader(&tar.Header{Name: name, Mode: 0o755, Size: int64(len(body))})
		_, _ = tr.Write([]byte(body))
	}
	_ = tr.Close()
	_ = gz.Close()
	return b.Bytes()
}

func zipAsset(files map[string]string) []byte {
	var b bytes.Buffer
	zw := zip.NewWriter(&b)
	for name, body := range files {
		w, _ := zw.Create(name)
		_, _ = w.Write([]byte(body))
	}
	_ = zw.Close()
	return b.Bytes()
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestReleaseClientAndVerifiedInstall(t *testing.T) {
	name := AssetName("core", "v0.3.2", "linux", "amd64")
	asset := tarAsset(map[string]string{
		"h8o-v0.3.2-linux-amd64/h8o-hub":    "new-hub",
		"h8o-v0.3.2-linux-amd64/h8o-runner": "new-runner",
		"h8o-v0.3.2-linux-amd64/h8o":        "new-cli",
	})
	sum := sha256.Sum256(asset)
	sha := hex.EncodeToString(sum[:])
	assetPath := "/Hebi8/hebi8-Orbit/releases/download/v0.3.2/" + name
	sumsPath := "/Hebi8/hebi8-Orbit/releases/download/v0.3.2/SHA256SUMS.txt"
	hits := 0
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/Hebi8/hebi8-Orbit/releases/latest":
			hits++
			if r.Header.Get("If-None-Match") == `"v1"` {
				w.WriteHeader(304)
				return
			}
			w.Header().Set("ETag", `"v1"`)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tag_name": "v0.3.2",
				"assets": []map[string]any{
					{"name": name, "browser_download_url": server.URL + assetPath},
					{"name": "SHA256SUMS.txt", "browser_download_url": server.URL + sumsPath},
				},
			})
		case assetPath:
			_, _ = w.Write(asset)
		case sumsPath:
			_, _ = w.Write([]byte(sha + "  " + name + "\n"))
		default:
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	c := &Client{BaseURL: server.URL, HTTP: server.Client()}
	rel, err := c.Latest(context.Background())
	if err != nil || rel.Tag != "v0.3.2" {
		t.Fatalf("latest: %+v %v", rel, err)
	}
	rel, err = c.Latest(context.Background())
	if err != nil || hits != 2 {
		t.Fatalf("etag fetch: %v hits=%d", err, hits)
	}
	a, err := SelectAsset(rel, "core", "linux", "amd64")
	if err != nil {
		t.Fatal(err)
	}
	got, _, err := c.DownloadVerified(context.Background(), a.URL, rel.ChecksumsURL, a.Name)
	if err != nil || !bytes.Equal(got, asset) {
		t.Fatalf("verified download: %v", err)
	}
	dir := t.TempDir()
	for _, n := range []string{"h8o-hub", "h8o-runner", "h8o"} {
		if err := os.WriteFile(filepath.Join(dir, n), []byte("old"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := InstallBinaries(got, name, dir, "h8o-hub", "h8o-runner", "h8o"); err != nil {
		t.Fatal(err)
	}
	for n, want := range map[string]string{"h8o-hub": "new-hub", "h8o-runner": "new-runner", "h8o": "new-cli"} {
		b, _ := os.ReadFile(filepath.Join(dir, n))
		if string(b) != want {
			t.Fatalf("%s = %q", n, b)
		}
		info, _ := os.Stat(filepath.Join(dir, n))
		if info.Mode().Perm() != 0o700 {
			t.Fatalf("mode %s %o", n, info.Mode().Perm())
		}
	}
}

func TestLatestFallsBackToStableWebRelease(t *testing.T) {
	const releases = "/Hebi8/hebi8-Orbit/releases/"
	const download = "https://github.com" + releases + "download/v0.3.8/"
	core := AssetName("core", "v0.3.8", "linux", "amd64")
	desktop := AssetName("desktop", "v0.3.8", "darwin", "arm64")
	sha := strings.Repeat("AB", 32)
	manifest := strings.Join([]string{
		sha + "  " + core,
		"short  invalid.zip",
		strings.Repeat("z", 64) + "  invalid.tar.gz",
		sha + "  ../outside.zip",
		sha + "  bad?name.zip",
		strings.Repeat("1", 64) + "  " + desktop,
	}, "\n")
	c := &Client{etag: `"api-etag"`}
	rateLimited := true
	c.HTTP = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		resp := &http.Response{Request: req, Header: http.Header{}, Body: http.NoBody}
		switch req.URL.String() {
		case "https://api.github.com/repos" + releases + "latest":
			if got := req.Header.Get("If-None-Match"); got != `"api-etag"` {
				t.Fatalf("unexpected API ETag: %q", got)
			}
			resp.StatusCode = http.StatusNotModified
			if rateLimited {
				resp.StatusCode = http.StatusForbidden
			}
		case "https://github.com" + releases + "latest":
			resp.StatusCode = http.StatusFound
			resp.Header.Set("Location", releases+"tag/v0.3.8")
			resp.Header.Set("ETag", `"web-etag"`)
		case download + "SHA256SUMS.txt":
			resp.StatusCode = http.StatusOK
			resp.Body = io.NopCloser(strings.NewReader(manifest))
		default:
			t.Fatalf("unexpected request to %s", req.URL)
		}
		return resp, nil
	})}
	rel, err := c.Latest(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if rel.Tag != "v0.3.8" || rel.Version != "0.3.8" || rel.HTMLURL != "https://github.com"+releases+"tag/v0.3.8" ||
		rel.ChecksumsURL != download+"SHA256SUMS.txt" || rel.CheckedAt == 0 || rel.Error != "" {
		t.Fatalf("unexpected web release: %+v", rel)
	}
	want := []protocol.ReleaseAsset{
		{Name: core, URL: download + core, SHA256: strings.ToLower(sha)},
		{Name: desktop, URL: download + desktop, SHA256: strings.Repeat("1", 64)},
	}
	if !reflect.DeepEqual(rel.Assets, want) {
		t.Fatalf("unexpected release assets: %+v", rel.Assets)
	}
	rel.Assets[0].SHA256 = "mutated by caller"
	rateLimited = false
	cached, err := c.Latest(context.Background())
	if err != nil || !reflect.DeepEqual(cached.Assets, want) {
		t.Fatalf("unexpected cached release after 304: release=%+v err=%v", cached, err)
	}
}

func TestLatestPreservesRateLimitOnWebFailure(t *testing.T) {
	const releases = "/Hebi8/hebi8-Orbit/releases/"
	for _, tc := range []struct {
		name, location string
		wantManifest   bool
	}{
		{"missing release", "", false},
		{"prerelease", releases + "tag/v0.3.8-rc.1", false},
		{"invalid tag", releases + "tag/latest", false},
		{"other repository", "/other/project/releases/tag/v0.3.8", false},
		{"other host", "https://example.com" + releases + "tag/v0.3.8", false},
		{"invalid manifest", releases + "tag/v0.3.8", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var web, manifest atomic.Bool
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/repos" + releases + "latest":
					w.Header().Set("Retry-After", "120")
					w.WriteHeader(http.StatusTooManyRequests)
				case releases + "latest":
					web.Store(true)
					if tc.location == "" {
						http.NotFound(w, r)
						return
					}
					http.Redirect(w, r, tc.location, http.StatusFound)
				case releases + "download/v0.3.8/SHA256SUMS.txt":
					manifest.Store(true)
					_, _ = io.WriteString(w, "bad  asset.zip\n")
				default:
					t.Errorf("unexpected request to %s", r.URL)
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			c := &Client{BaseURL: server.URL + "/", HTTP: server.Client()}
			rel, err := c.Latest(context.Background())
			if !web.Load() || manifest.Load() != tc.wantManifest {
				t.Fatalf("unexpected fallback requests: web=%t manifest=%t", web.Load(), manifest.Load())
			}
			var fe *FetchError
			if rel != nil || !errors.As(err, &fe) || fe.StatusCode != http.StatusTooManyRequests || fe.RetryAfter != 120*time.Second {
				t.Fatalf("expected original 429 and retry hint, got release=%+v error=%+v", rel, err)
			}
		})
	}
}

func TestHasAssetChecksumsRequiresEveryArtifact(t *testing.T) {
	assets := []protocol.ReleaseAsset{
		{Name: "SHA256SUMS.txt"},
		{Name: "core.tar.gz", SHA256: strings.Repeat("a", 64)},
		{Name: "desktop.zip", SHA256: strings.Repeat("b", 64)},
	}
	if !HasAssetChecksums(assets) {
		t.Fatal("the checksum manifest does not need its own digest")
	}
	for _, invalid := range []string{"", "short", strings.Repeat("z", 64)} {
		assets[2].SHA256 = invalid
		if HasAssetChecksums(assets) {
			t.Errorf("accepted invalid digest %q", invalid)
		}
	}
}

func TestClientLatest304DeepCopyRace(t *testing.T) {
	hits := 0
	var mu sync.Mutex
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits++
		mu.Unlock()
		if r.Header.Get("If-None-Match") == `"etag-1"` {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", `"etag-1"`)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"tag_name": "v0.3.3",
			"assets": []map[string]any{
				{"name": "hebi8-orbit-v0.3.3-linux-amd64.tar.gz", "browser_download_url": "https://github.com/Hebi8/hebi8-Orbit/releases/download/v0.3.3/hebi8-orbit-v0.3.3-linux-amd64.tar.gz"},
				{"name": "SHA256SUMS.txt", "browser_download_url": "https://github.com/Hebi8/hebi8-Orbit/releases/download/v0.3.3/SHA256SUMS.txt"},
			},
		})
	}))
	defer server.Close()

	c := &Client{BaseURL: server.URL, HTTP: server.Client()}
	first, err := c.Latest(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	first.Assets[0].SHA256 = "mutated-first"

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			rel, err := c.Latest(context.Background())
			if err != nil {
				t.Errorf("304 latest %d: %v", idx, err)
				return
			}
			if rel.Assets[0].SHA256 != "" {
				t.Errorf("cached asset mutated across callers: %q", rel.Assets[0].SHA256)
			}
			rel.Assets[0].SHA256 = "caller-mutation"
		}(i)
	}
	wg.Wait()
}

func TestChecksumAndArchiveTraversalRejected(t *testing.T) {
	if err := Verify([]byte("payload"), strings.Repeat("0", 64)); err == nil {
		t.Fatal("accepted mismatch")
	}
	if err := Verify([]byte("payload"), strings.Repeat("z", 64)); err == nil {
		t.Fatal("accepted non-hex sha")
	}
	if _, err := ChecksumFor([]byte("bad"), "asset.tar.gz"); err == nil {
		t.Fatal("accepted missing checksum")
	}
	for _, tc := range []struct {
		name string
		data []byte
	}{
		{"bad.zip", zipAsset(map[string]string{"../outside": "bad"})},
		{"bad.tar.gz", tarAsset(map[string]string{"../outside": "bad"})},
	} {
		dir := t.TempDir()
		if err := Extract(tc.data, tc.name, dir); err == nil {
			t.Fatalf("accepted %s traversal", tc.name)
		}
		if _, err := os.Stat(filepath.Join(dir, "..", "outside")); err == nil {
			t.Fatal("wrote outside extraction root")
		}
	}
}

func TestCompareVersionEdgeCases(t *testing.T) {
	cases := []struct {
		a, b    string
		wantCmp int
		wantOK  bool
	}{
		{"0.3.2-dev", "v0.3.2", -1, true},
		{"v0.3.2", "0.3.1", 1, true},
		{"v0.3.2", "0.3.2", 0, true},
		// Build metadata stripped
		{"v0.3.2+build.1", "v0.3.2+build.999", 0, true},
		{"v0.3.2+20261129", "v0.3.2", 0, true},
		{"v0.3.2-rc.1+abc", "v0.3.2-rc.1+def", 0, true},
		// Numeric prerelease ordering
		{"v0.3.2-rc.2", "v0.3.2-rc.10", -1, true},
		{"v0.3.2-1", "v0.3.2-alpha", -1, true},
		{"v0.3.2-alpha", "v0.3.2-alpha.1", -1, true},
		// git describe post-tag builds: newer than base tag, older than next release
		{"v0.3.2-14-gabcdef1", "v0.3.2", 1, true},
		{"v0.3.2-14-gabcdef1-dirty", "v0.3.2", 1, true},
		{"v0.3.2-0-gabcdef1", "v0.3.2", 0, true},
		{"v0.3.2-3-g1111111", "v0.3.2-14-gabcdef1", -1, true},
		{"v0.3.2-14-gabcdef1", "v0.3.3", -1, true},
		{"v0.3.2-rc.1-5-gabcdef1", "v0.3.2-rc.1", 1, true},
		{"v0.3.2-rc.1-5-gabcdef1", "v0.3.2", -1, true},
		// Unparseable versions MUST return ok=false
		{"", "v0.3.2", 0, false},
		{"unknown", "v0.3.2", 0, false},
		{"8c1a9a6", "v0.3.2", 0, false},
		{"v0.3.2", "", 0, false},
		{"v0.3", "v0.3.2", 0, false},
		{"v0.3.2+", "v0.3.2", 0, false},
		{"v0.3.2-", "v0.3.2", 0, false},
		{"v0.3.2-rc..1", "v0.3.2", 0, false},
	}
	for _, tc := range cases {
		gotCmp, gotOK := CompareVersion(tc.a, tc.b)
		if gotOK != tc.wantOK || gotCmp != tc.wantCmp {
			t.Errorf("CompareVersion(%q, %q) = (%d, %v), want (%d, %v)", tc.a, tc.b, gotCmp, gotOK, tc.wantCmp, tc.wantOK)
		}
	}
}

func TestAssetNameAllowlist(t *testing.T) {
	if got := AssetName("desktop", "v0.3.2", "darwin", "arm64"); got != "h8o-client-v0.3.2-darwin-arm64.zip" {
		t.Fatal(got)
	}
	if got := AssetName("core", "v0.3.2", "linux", "amd64"); got != "hebi8-orbit-v0.3.2-linux-amd64.tar.gz" {
		t.Fatal(got)
	}
	if got := AssetName("core", "v0.3.2", "linux", "arm64"); got != "hebi8-orbit-v0.3.2-linux-arm64.tar.gz" {
		t.Fatal(got)
	}
	if got := AssetName("core", "v0.3.2", "darwin", "arm64"); got != "hebi8-orbit-v0.3.2-darwin-arm64.tar.gz" {
		t.Fatal(got)
	}
	if got := AssetName("core", "v0.3.2", "darwin", "amd64"); got != "hebi8-orbit-v0.3.2-darwin-amd64.tar.gz" {
		t.Fatal(got)
	}
	if got := AssetName("core", "v0.3.2", "windows", "amd64"); got != "h8o-cli-v0.3.2-windows-amd64.zip" {
		t.Fatal(got)
	}
	for _, tc := range []struct {
		kind, ver, goos, arch string
	}{
		{"core", "v0.3.2", "linux", ""},
		{"core", "v0.3.2", "linux", "riscv64"},
		{"core", "v0.3.2", "windows", "arm64"},
		{"core", "v0.3.2", "freebsd", "amd64"},
		{"core", "", "linux", "amd64"},
		{"desktop", "v0.3.2", "darwin", "amd64"},
		{"desktop", "v0.3.2", "linux", "arm64"},
	} {
		if got := AssetName(tc.kind, tc.ver, tc.goos, tc.arch); got != "" {
			t.Errorf("AssetName(%q, %q, %q, %q) = %q, want empty", tc.kind, tc.ver, tc.goos, tc.arch, got)
		}
	}
}

func TestTrustedReleaseURLAndRedirects(t *testing.T) {
	validInitial := []string{
		"https://github.com/Hebi8/hebi8-Orbit/releases/download/v0.3.2/hebi8-orbit-v0.3.2-linux-amd64.tar.gz",
		"https://github.com/Hebi8/hebi8-Orbit/releases/download/v0.3.2-rc.1/SHA256SUMS.txt",
	}
	for _, u := range validInitial {
		if !TrustedReleaseURL(u) {
			t.Errorf("TrustedReleaseURL rejected valid URL %q", u)
		}
	}
	invalidInitial := []string{
		"",
		"http://github.com/Hebi8/hebi8-Orbit/releases/download/v0.3.2/SHA256SUMS.txt",
		"https://github.com/Hebi8/hebi8-Orbit/releases/download/../../../../attacker/evil/releases/download/v1.0.0/h8o-client-v1.0.0-linux-amd64.tar.gz",
		"https://github.com/Hebi8/hebi8-Orbit/releases/download/v0.3.2/%2e%2e/evil.tar.gz",
		"https://github.com/Hebi8/hebi8-Orbit/releases/download/v0.3.2/a..b.tar.gz",
		"https://github.com/Hebi8/hebi8-Orbit/releases/download/v0.3.2/SHA256SUMS.txt?foo=1",
		"https://github.com/Hebi8/hebi8-Orbit/releases/download/v0.3.2/SHA256SUMS.txt?",
		"https://github.com/Hebi8/hebi8-Orbit/releases/download/v0.3.2/SHA256SUMS.txt#frag",
		"https://user:@github.com/Hebi8/hebi8-Orbit/releases/download/v0.3.2/SHA256SUMS.txt",
		"https://github.com:443/Hebi8/hebi8-Orbit/releases/download/v0.3.2/SHA256SUMS.txt",
		"https://release-assets.githubusercontent.com/github-production-release-asset/12345",
		"https://objects.githubusercontent.com/github-production-release-asset/12345",
		"https://github.com/attacker/evil/releases/download/v0.3.2/SHA256SUMS.txt",
		"https://github.com/Hebi8/hebi8-Orbit/releases/download/not-a-tag/SHA256SUMS.txt",
		"https://github.com/Hebi8/hebi8-Orbit/releases/download/v0.3.2/extra/SHA256SUMS.txt",
		"https://github.com/Hebi8/hebi8-Orbit/releases/download/v0.3.2/",
	}
	for _, u := range invalidInitial {
		if TrustedReleaseURL(u) {
			t.Errorf("TrustedReleaseURL accepted untrusted initial URL %q", u)
		}
	}

	// End-to-end Download redirect allowlist tests
	initial := "https://github.com/Hebi8/hebi8-Orbit/releases/download/v0.3.2/SHA256SUMS.txt"
	for _, tc := range []struct {
		name       string
		redirectTo string
		wantOK     bool
	}{
		{"release-assets allowed", "https://release-assets.githubusercontent.com/github-production-release-asset/1?jwt=ok", true},
		{"objects allowed", "https://objects.githubusercontent.com/github-production-release-asset/1?sig=ok", true},
		{"github valid release path allowed", "https://github.com/Hebi8/hebi8-Orbit/releases/download/v0.3.2/SHA256SUMS.txt", true},
		{"evil host rejected", "https://evil.example.com/payload", false},
		{"http downgrade rejected", "http://release-assets.githubusercontent.com/downgrade", false},
		{"port rejected", "https://release-assets.githubusercontent.com:8443/asset", false},
		{"userinfo rejected", "https://user:@release-assets.githubusercontent.com/asset", false},
		{"github other repo rejected", "https://github.com/attacker/evil/releases/download/v0.3.2/SHA256SUMS.txt", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			redirected := false
			hc := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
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
					Body:       io.NopCloser(strings.NewReader("ok")),
					Request:    req,
				}, nil
			})}
			got, err := Download(context.Background(), hc, initial)
			if tc.wantOK && (err != nil || string(got) != "ok") {
				t.Fatalf("expected allowed redirect, got %q err=%v", got, err)
			}
			if !tc.wantOK && err == nil {
				t.Fatalf("expected rejected redirect to %q, got success", tc.redirectTo)
			}
		})
	}
}

func TestAppBundleDetection(t *testing.T) {
	if !InAppBundle("/Applications/Orbit.app/Contents/Resources/bin/h8o-hub") {
		t.Fatal("bundle binary missed")
	}
	if InAppBundle("/usr/local/bin/h8o-hub") {
		t.Fatal("ordinary binary marked bundled")
	}
}

func TestResolveExecutableAndOrigExeBakImmunity(t *testing.T) {
	root := t.TempDir()
	realDir := filepath.Join(root, "real")
	linkDir := filepath.Join(root, "link")
	if err := os.MkdirAll(realDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(linkDir, 0o755); err != nil {
		t.Fatal(err)
	}
	realBin := filepath.Join(realDir, "h8o-hub")
	if err := os.WriteFile(realBin, []byte("v1"), 0o755); err != nil {
		t.Fatal(err)
	}
	symBin := filepath.Join(linkDir, "h8o-hub")
	if err := os.Symlink(realBin, symBin); err != nil {
		t.Fatal(err)
	}
	origExe, err := ResolveExecutable(symBin)
	if err != nil {
		t.Fatal(err)
	}
	wantReal, _ := filepath.EvalSymlinks(realBin)
	if origExe != wantReal {
		t.Fatalf("ResolveExecutable = %q, want %q", origExe, wantReal)
	}
	// Replace binary: creates origExe+".bak" and writes v2 to origExe.
	if err := Replace(origExe, []byte("v2")); err != nil {
		t.Fatal(err)
	}
	if strings.HasSuffix(origExe, ".bak") {
		t.Fatalf("origExe mutated to .bak: %q", origExe)
	}
	got, err := os.ReadFile(origExe)
	if err != nil || string(got) != "v2" {
		t.Fatalf("origExe content = %q err=%v, want v2", got, err)
	}
	bak, err := os.ReadFile(origExe + ".bak")
	if err != nil || string(bak) != "v1" {
		t.Fatalf("bak content = %q err=%v, want v1", bak, err)
	}
}

func TestSupervisionAndRestartArgs(t *testing.T) {
	envMap := func(m map[string]string) func(string) string {
		return func(k string) string { return m[k] }
	}
	if got := DetectSupervision("linux", envMap(map[string]string{"INVOCATION_ID": "abc"})); got != SupervisionSystemd {
		t.Fatalf("systemd = %q", got)
	}
	if got := DetectSupervision("darwin", envMap(map[string]string{"XPC_SERVICE_NAME": "io.github.hebi8.h8o-hub"})); got != SupervisionLaunchAgent {
		t.Fatalf("launchagent = %q", got)
	}
	if got := DetectSupervision("darwin", envMap(map[string]string{"XPC_SERVICE_NAME": "com.apple.Terminal"})); got != SupervisionNone {
		t.Fatalf("non-orbit XPC = %q", got)
	}
	if got := DetectSupervision("darwin", envMap(map[string]string{"LAUNCH_JOBKEY_LABEL": "io.github.hebi8.h8o-hub"})); got != SupervisionNone {
		t.Fatalf("LAUNCH_JOBKEY_LABEL should not trigger supervision: %q", got)
	}
	if got := DetectSupervision("linux", envMap(map[string]string{"XPC_SERVICE_NAME": "io.github.hebi8.h8o-hub"})); got != SupervisionNone {
		t.Fatalf("linux XPC_SERVICE_NAME = %q", got)
	}

	gotArgs := BuildRestartArgs([]string{
		"--update-restart-delay=2s",
		"--config-dir", "/etc/orbit",
		"-update-restart-delay", "5s",
		"--dev-open",
		"--",
		"--update-restart-delay=9s",
	}, 2*time.Second)
	wantArgs := []string{
		"--update-restart-delay=2s",
		"--config-dir", "/etc/orbit",
		"--dev-open",
		"--",
		"--update-restart-delay=9s",
	}
	if !reflect.DeepEqual(gotArgs, wantArgs) {
		t.Fatalf("BuildRestartArgs = %#v, want %#v", gotArgs, wantArgs)
	}
}

func TestInstallRollsBackEarlierBinary(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"h8o-hub", "h8o-runner"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("old"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	blockingBackup := filepath.Join(dir, "h8o-runner.bak")
	if err := os.Mkdir(blockingBackup, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(blockingBackup, "block"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	asset := tarAsset(map[string]string{"release/h8o-hub": "new", "release/h8o-runner": "new"})
	if err := InstallBinaries(asset, "release.tar.gz", dir, "h8o-hub", "h8o-runner"); err == nil {
		t.Fatal("expected second replacement to fail")
	}
	b, err := os.ReadFile(filepath.Join(dir, "h8o-hub"))
	if err != nil || string(b) != "old" {
		t.Fatalf("first binary not rolled back: %q %v", b, err)
	}
}

func TestArchiveContainsBinaryAndInstallNewCompanion(t *testing.T) {
	legacyAsset := tarAsset(map[string]string{
		"release/h8o-hub":    "new-hub",
		"release/h8o-runner": "new-runner",
	})
	if ArchiveContainsBinary(legacyAsset, "release.tar.gz", "h8o-busd") {
		t.Fatal("expected legacy archive not to report h8o-busd")
	}

	modernAsset := tarAsset(map[string]string{
		"release/h8o-hub":    "new-hub",
		"release/h8o-runner": "new-runner",
		"release/h8o-busd":   "new-busd",
	})
	if !ArchiveContainsBinary(modernAsset, "release.tar.gz", "h8o-busd") {
		t.Fatal("expected modern archive to report h8o-busd")
	}

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "h8o-hub"), []byte("old-hub"), 0o700); err != nil {
		t.Fatal(err)
	}
	// h8o-busd does not exist yet (first upgrade from legacy install).
	if err := InstallBinaries(modernAsset, "release.tar.gz", dir, "h8o-hub", "h8o-busd"); err != nil {
		t.Fatalf("InstallBinaries failed when installing new companion h8o-busd: %v", err)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "h8o-hub")); err != nil || string(b) != "new-hub" {
		t.Fatalf("h8o-hub = %q err=%v", b, err)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "h8o-busd")); err != nil || string(b) != "new-busd" {
		t.Fatalf("h8o-busd = %q err=%v", b, err)
	}

	// Verify rollback removes newly created h8o-busd if a subsequent replacement fails.
	dir2 := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir2, "h8o-runner"), []byte("old-runner"), 0o755); err != nil {
		t.Fatal(err)
	}
	blockingBackup := filepath.Join(dir2, "h8o-runner.bak")
	if err := os.Mkdir(blockingBackup, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(blockingBackup, "block"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := InstallBinaries(modernAsset, "release.tar.gz", dir2, "h8o-busd", "h8o-runner"); err == nil {
		t.Fatal("expected failure when h8o-runner replacement fails")
	}
	if _, err := os.Lstat(filepath.Join(dir2, "h8o-busd")); !os.IsNotExist(err) {
		t.Fatalf("expected newly installed h8o-busd to be removed on rollback, got err=%v", err)
	}
}

func TestAppBundleAssetAndExtraction(t *testing.T) {
	if !SupportedAppBundlePlatform("darwin", "arm64") || SupportedAppBundlePlatform("darwin", "amd64") ||
		SupportedAppBundlePlatform("linux", "arm64") || SupportedAppBundlePlatform("windows", "amd64") {
		t.Fatal("wrong signed app platforms")
	}
	const name = "h8o-client-v0.4.0-darwin-arm64.zip"
	rel := &protocol.ReleaseInfo{Tag: "v0.4.0", Assets: []protocol.ReleaseAsset{
		{Name: "hebi8-orbit-v0.4.0-darwin-arm64.tar.gz"}, {Name: name},
	}}
	if got, err := SelectAsset(rel, "desktop", "darwin", "arm64"); err != nil || got.Name != name {
		t.Fatalf("app selection: %+v %v", got, err)
	}
	const base = "hebi8-Orbit.app/Contents/"
	files := map[string]string{
		base + "Info.plist": "info", base + "MacOS/h8o-client": "client", base + "Resources/bin/h8o": "cli",
		base + "Resources/bin/h8o-runner": "runner", base + "Resources/bin/h8o-hub": "hub", base + "Resources/bin/h8o-busd": "bus",
		"__MACOSX/._Info.plist": "appledouble", base + "._Info.plist": "appledouble",
	}
	stage := t.TempDir()
	path, err := ExtractAppBundle(zipAsset(files), stage)
	if err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(path, "Contents/Resources/bin/h8o-runner")
	if FindAppBundle(exe) != path || FindAppBundle("/usr/local/bin/h8o-runner") != "" {
		t.Fatal("wrong bundle root")
	}
	if fi, err := os.Stat(exe); err != nil || fi.Mode().Perm()&0o111 != 0o111 {
		t.Fatalf("missing executable permissions: %v, %v", fi, err)
	}
	for _, sidecar := range []string{"__MACOSX", base + "._Info.plist"} {
		if _, err := os.Stat(filepath.Join(stage, sidecar)); !os.IsNotExist(err) {
			t.Fatal("extracted AppleDouble metadata")
		}
	}
	for _, bad := range []string{"../other", "other.app/file", base + "../../escape", base + "file:stream", base + "..\\outside"} {
		files[bad] = "unexpected"
		if _, err := ExtractAppBundle(zipAsset(files), t.TempDir()); err == nil {
			t.Errorf("accepted path %q", bad)
		}
		delete(files, bad)
	}
	delete(files, base+"MacOS/h8o-client")
	if _, err := ExtractAppBundle(zipAsset(files), t.TempDir()); err == nil {
		t.Fatal("accepted incomplete app")
	}
}

func TestAppBundleRejectsSymlinksAndOversizedEntries(t *testing.T) {
	for _, symlink := range []bool{false, true} {
		var buf bytes.Buffer
		zw := zip.NewWriter(&buf)
		h := &zip.FileHeader{Name: "hebi8-Orbit.app/Contents/Resources/bin/h8o"}
		want := "too large"
		if symlink {
			h.SetMode(os.ModeSymlink | 0o777)
			want = "unsafe"
		} else {
			h.UncompressedSize64 = maxArchive + 1
		}
		if _, err := zw.CreateRaw(h); err != nil {
			t.Fatal(err)
		}
		if err := zw.Close(); err != nil {
			t.Fatal(err)
		}
		if _, err := ExtractAppBundle(buf.Bytes(), t.TempDir()); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("expected %q, got %v", want, err)
		}
	}
}
