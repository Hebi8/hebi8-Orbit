package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/Hebi8/hebi8-Orbit/internal/updater"
)

func TestCLIUpdateFromVerifiedRelease(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows replacement uses detached helper")
	}
	name := updater.AssetName("core", "v9.9.9", runtime.GOOS, runtime.GOARCH)
	var archive bytes.Buffer
	gz := gzip.NewWriter(&archive)
	tw := tar.NewWriter(gz)
	body := []byte("new-cli")
	_ = tw.WriteHeader(&tar.Header{Name: "release/h8o", Mode: 0o755, Size: int64(len(body))})
	_, _ = tw.Write(body)
	_ = tw.Close()
	_ = gz.Close()
	sum := sha256.Sum256(archive.Bytes())
	sha := hex.EncodeToString(sum[:])
	assetPath := "/Hebi8/hebi8-Orbit/releases/download/v9.9.9/" + name
	sumsPath := "/Hebi8/hebi8-Orbit/releases/download/v9.9.9/SHA256SUMS.txt"

	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/Hebi8/hebi8-Orbit/releases/latest":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tag_name": "v9.9.9",
				"assets": []map[string]any{
					{"name": name, "browser_download_url": server.URL + assetPath},
					{"name": "SHA256SUMS.txt", "browser_download_url": server.URL + sumsPath},
				},
			})
		case assetPath:
			_, _ = w.Write(archive.Bytes())
		case sumsPath:
			_, _ = w.Write([]byte(sha + "  " + name + "\n"))
		default:
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	dir := t.TempDir()
	exe := filepath.Join(dir, "h8o")
	if err := os.WriteFile(exe, []byte("old-cli"), 0o755); err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	if err := updateCLI(context.Background(), &updater.Client{BaseURL: server.URL, HTTP: server.Client()}, exe, &output); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(exe)
	if err != nil || string(got) != "new-cli" {
		t.Fatalf("CLI replacement: %q %v", got, err)
	}
}

func TestCLIUpdateRefusesAppBundleSymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("macOS app bundle symlink test")
	}
	root := t.TempDir()
	bundleCLI := filepath.Join(root, "hebi8-Orbit.app", "Contents", "Resources", "bin", "h8o")
	if err := os.MkdirAll(filepath.Dir(bundleCLI), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bundleCLI, []byte("bundled-cli"), 0o755); err != nil {
		t.Fatal(err)
	}
	linkDir := filepath.Join(root, "local-bin")
	if err := os.MkdirAll(linkDir, 0o755); err != nil {
		t.Fatal(err)
	}
	symCLI := filepath.Join(linkDir, "h8o")
	if err := os.Symlink(bundleCLI, symCLI); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	err := updateCLI(context.Background(), &updater.Client{}, symCLI, &out)
	if err == nil || !strings.Contains(err.Error(), "app bundle") {
		t.Fatalf("expected app bundle refusal, got err=%v", err)
	}
	got, _ := os.ReadFile(bundleCLI)
	if string(got) != "bundled-cli" {
		t.Fatalf("bundled CLI was modified: %q", got)
	}
}

func TestCLIUpdateUnparseableVersionStillUpdates(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix CLI test")
	}
	origVersion := Version
	Version = "8c1a9a6"
	t.Cleanup(func() { Version = origVersion })

	name := updater.AssetName("core", "v0.4.0", runtime.GOOS, runtime.GOARCH)
	var archive bytes.Buffer
	gz := gzip.NewWriter(&archive)
	tw := tar.NewWriter(gz)
	body := []byte("new-from-sha")
	_ = tw.WriteHeader(&tar.Header{Name: "release/h8o", Mode: 0o755, Size: int64(len(body))})
	_, _ = tw.Write(body)
	_ = tw.Close()
	_ = gz.Close()
	sum := sha256.Sum256(archive.Bytes())
	sha := hex.EncodeToString(sum[:])
	assetPath := "/Hebi8/hebi8-Orbit/releases/download/v0.4.0/" + name
	sumsPath := "/Hebi8/hebi8-Orbit/releases/download/v0.4.0/SHA256SUMS.txt"

	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/Hebi8/hebi8-Orbit/releases/latest":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tag_name": "v0.4.0",
				"assets": []map[string]any{
					{"name": name, "browser_download_url": server.URL + assetPath},
					{"name": "SHA256SUMS.txt", "browser_download_url": server.URL + sumsPath},
				},
			})
		case assetPath:
			_, _ = w.Write(archive.Bytes())
		case sumsPath:
			_, _ = w.Write([]byte(sha + "  " + name + "\n"))
		}
	}))
	defer server.Close()

	exe := filepath.Join(t.TempDir(), "h8o")
	_ = os.WriteFile(exe, []byte("old"), 0o755)
	var output bytes.Buffer
	if err := updateCLI(context.Background(), &updater.Client{BaseURL: server.URL, HTTP: server.Client()}, exe, &output); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(exe)
	if string(got) != "new-from-sha" {
		t.Fatalf("expected unparseable SHA version to update, got %q (out=%q)", got, output.String())
	}
}
