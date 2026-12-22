package runner

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Hebi8/hebi8-Orbit/internal/updater"
)

func buildTestCoreTar(files map[string]string) []byte {
	var b bytes.Buffer
	gz := gzip.NewWriter(&b)
	tw := tar.NewWriter(gz)
	for name, body := range files {
		_ = tw.WriteHeader(&tar.Header{Name: name, Mode: 0o755, Size: int64(len(body))})
		_, _ = tw.Write([]byte(body))
	}
	_ = tw.Close()
	_ = gz.Close()
	return b.Bytes()
}

func TestRunnerSelfUpdateSkipHubAndSymlink(t *testing.T) {
	t.Parallel()
	assetName := "hebi8-orbit-v0.4.0-linux-amd64.tar.gz"
	archive := buildTestCoreTar(map[string]string{
		"h8o-v0.4.0-linux-amd64/h8o-runner": "new-runner",
		"h8o-v0.4.0-linux-amd64/h8o-hub":    "new-hub",
		"h8o-v0.4.0-linux-amd64/h8o":        "new-cli",
	})
	sum := sha256.Sum256(archive)
	sha := hex.EncodeToString(sum[:])

	assetPath := "/Hebi8/hebi8-Orbit/releases/download/v0.4.0/" + assetName
	sumsPath := "/Hebi8/hebi8-Orbit/releases/download/v0.4.0/SHA256SUMS.txt"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case assetPath:
			_, _ = w.Write(archive)
		case sumsPath:
			_, _ = w.Write([]byte(sha + "  " + assetName + "\n"))
		default:
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()

	// Create real dir + symlink to h8o-runner so EvalSymlinks is exercised.
	root := t.TempDir()
	realDir := filepath.Join(root, "bin")
	linkDir := filepath.Join(root, "links")
	if err := os.MkdirAll(realDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(linkDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{"h8o-runner": "old-runner", "h8o-hub": "old-hub", "h8o": "old-cli"} {
		if err := os.WriteFile(filepath.Join(realDir, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	symRunner := filepath.Join(linkDir, "h8o-runner")
	if err := os.Symlink(filepath.Join(realDir, "h8o-runner"), symRunner); err != nil {
		t.Fatal(err)
	}

	r := &Runner{cfg: Config{Executable: resolveRunnerExecutable(symRunner)}}
	args := map[string]any{
		"version":      "v0.4.0",
		"assetUrl":     srv.URL + assetPath,
		"checksumsUrl": srv.URL + sumsPath,
		"sha256":       sha,
		"assetName":    assetName,
		"skipHub":      true,
	}
	if err := r.selfUpdateWithClient(context.Background(), srv.Client(), srv.URL, updater.DefaultRepo, args); err != nil {
		t.Fatalf("selfUpdate skipHub=true failed: %v", err)
	}
	if got, _ := os.ReadFile(filepath.Join(realDir, "h8o-runner")); string(got) != "new-runner" {
		t.Fatalf("h8o-runner = %q, want new-runner", got)
	}
	if got, _ := os.ReadFile(filepath.Join(realDir, "h8o")); string(got) != "new-cli" {
		t.Fatalf("h8o = %q, want new-cli", got)
	}
	// Co-located running h8o-hub MUST remain untouched when skipHub=true.
	if got, _ := os.ReadFile(filepath.Join(realDir, "h8o-hub")); string(got) != "old-hub" {
		t.Fatalf("h8o-hub overwritten despite skipHub=true: %q", got)
	}
	if _, err := os.Stat(filepath.Join(realDir, "h8o-hub.bak")); err == nil {
		t.Fatal("h8o-hub.bak created despite skipHub=true")
	}

	// Non-primary runner (skipHub=false) updates co-located standby h8o-hub too.
	args["skipHub"] = false
	if err := r.selfUpdateWithClient(context.Background(), srv.Client(), srv.URL, updater.DefaultRepo, args); err != nil {
		t.Fatalf("selfUpdate skipHub=false failed: %v", err)
	}
	if got, _ := os.ReadFile(filepath.Join(realDir, "h8o-hub")); string(got) != "new-hub" {
		t.Fatalf("h8o-hub = %q, want new-hub", got)
	}
}

func TestRunnerSelfUpdateRejectsUntrustedURLAndAppBundleSymlink(t *testing.T) {
	t.Parallel()
	// Untrusted initial URLs (release-assets.githubusercontent.com and .. traversal)
	r := &Runner{cfg: Config{Executable: "/usr/local/bin/h8o-runner"}}
	for _, badURL := range []string{
		"https://release-assets.githubusercontent.com/any/asset.tar.gz",
		"https://github.com/Hebi8/hebi8-Orbit/releases/download/../../../../evil/repo/releases/download/v1.0.0/asset.tar.gz",
	} {
		err := r.selfUpdate(context.Background(), map[string]any{
			"version":      "v0.4.0",
			"assetUrl":     badURL,
			"checksumsUrl": "https://github.com/Hebi8/hebi8-Orbit/releases/download/v0.4.0/SHA256SUMS.txt",
			"sha256":       strings.Repeat("a", 64),
			"assetName":    "asset.tar.gz",
		})
		if err == nil {
			t.Fatalf("accepted untrusted URL %q", badURL)
		}
	}

	// Symlink resolving into a macOS .app bundle must be detected as inAppBundle.
	root := t.TempDir()
	bundleBin := filepath.Join(root, "hebi8-Orbit.app", "Contents", "Resources", "bin", "h8o-runner")
	if err := os.MkdirAll(filepath.Dir(bundleBin), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bundleBin, []byte("bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	linkPath := filepath.Join(root, "h8o-runner")
	if err := os.Symlink(bundleBin, linkPath); err != nil {
		t.Fatal(err)
	}
	bundledRunner := &Runner{cfg: Config{Executable: resolveRunnerExecutable(linkPath)}}
	if !bundledRunner.inAppBundle() {
		t.Fatalf("expected symlink to .app bundle to be detected: %q", bundledRunner.cfg.Executable)
	}
}
