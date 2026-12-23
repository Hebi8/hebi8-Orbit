package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/handover"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

func TestPasskeySetupCanonicalizesLoopbackAndRejectsRawIP(t *testing.T) {
	tmp := t.TempDir()
	cfgDir := filepath.Join(tmp, "config")
	dataDir := filepath.Join(tmp, "data")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	hubYAML := "listenAddr: 127.0.0.1:4310\nhubOrigin: http://127.0.0.1:4310\ndataDir: " + dataDir + "\n"
	if err := os.WriteFile(filepath.Join(cfgDir, "hub.yaml"), []byte(hubYAML), 0o600); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	if err := runPasskeySetupCLI(context.Background(), []string{"--config-dir", cfgDir}, &stdout, &stderr); err != nil {
		t.Fatalf("expected loopback config canonicalized, got error: %v", err)
	}
	outURL := strings.TrimSpace(stdout.String())
	if !strings.HasPrefix(outURL, "http://localhost:4310/arm?setup=") {
		t.Fatalf("expected http://localhost:4310/arm?setup=..., got %q", outURL)
	}

	stdout.Reset()
	stderr.Reset()
	err := runPasskeySetupCLI(context.Background(), []string{"--config-dir", cfgDir, "--public-url", "http://192.168.1.10:4310"}, &stdout, &stderr)
	if err == nil || !strings.Contains(err.Error(), "localhost") {
		t.Fatalf("expected error rejecting raw LAN IP --public-url, got %v", err)
	}
}

func TestPasskeySetupHonorsHandoverPointer(t *testing.T) {
	tmp := t.TempDir()
	baseCfgDir := filepath.Join(tmp, "base-config")
	baseDataDir := filepath.Join(tmp, "base-data")
	genDir := filepath.Join(tmp, "gen-2")
	genCfgDir := filepath.Join(genDir, "config")
	genDataDir := filepath.Join(genDir, "data")
	for _, d := range []string{baseCfgDir, baseDataDir, genCfgDir, genDataDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	baseYAML := "listenAddr: 127.0.0.1:4310\nhubOrigin: http://127.0.0.1:4310\ndataDir: " + baseDataDir + "\n"
	genYAML := "listenAddr: 127.0.0.1:4311\nhubOrigin: https://hub.example.test:8443\ndataDir: " + genDataDir + "\n"
	if err := os.WriteFile(filepath.Join(baseCfgDir, "hub.yaml"), []byte(baseYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(genCfgDir, "hub.yaml"), []byte(genYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(baseCfgDir, handover.Pointer), []byte(genDir), 0o600); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	if err := runPasskeySetupCLI(context.Background(), []string{"--config-dir", baseCfgDir, "--data-dir", baseDataDir}, &stdout, &stderr); err != nil {
		t.Fatalf("passkey-setup with handover pointer and --data-dir failed: %v", err)
	}
	rawURL := strings.TrimSpace(stdout.String())
	if !strings.HasPrefix(rawURL, "https://hub.example.test:8443/arm?setup=") {
		t.Fatalf("expected active generation origin in setup URL, got %q", rawURL)
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		t.Fatal(err)
	}
	tok := u.Query().Get("setup")
	sum := sha256.Sum256([]byte(tok))
	tokHash := base64.RawURLEncoding.EncodeToString(sum[:])

	genStore, err := store.Open(context.Background(), filepath.Join(genDataDir, "orbit.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer genStore.Close()
	valid, _, err := genStore.CheckPasskeySetupToken(context.Background(), tokHash, time.Now().UnixMilli())
	if err != nil || !valid {
		t.Fatalf("expected setup token in active generation DB, valid=%v err=%v", valid, err)
	}
	if _, err := os.Stat(filepath.Join(baseDataDir, "orbit.sqlite")); !os.IsNotExist(err) {
		t.Fatalf("base data DB must not be created when handover pointer is active even if --data-dir is passed")
	}

	// Without handover pointer, explicit --data-dir overrides hub.yaml.
	noPtrCfgDir := filepath.Join(tmp, "noptr-config")
	overrideDataDir := filepath.Join(tmp, "override-data")
	for _, d := range []string{noPtrCfgDir, overrideDataDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(noPtrCfgDir, "hub.yaml"), []byte(baseYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	resolvedCfg, _, err := resolvePasskeySetupConfig(noPtrCfgDir, "", "", overrideDataDir)
	if err != nil {
		t.Fatalf("resolvePasskeySetupConfig without pointer failed: %v", err)
	}
	if resolvedCfg.DataDir != overrideDataDir {
		t.Fatalf("expected --data-dir %q to win when handover pointer is absent, got %q", overrideDataDir, resolvedCfg.DataDir)
	}
}

