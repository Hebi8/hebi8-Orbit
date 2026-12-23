package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/handover"
	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

func resolvePasskeySetupConfig(configDir, hubConfigPath, handoverPointer, dataDir string) (protocol.HubConfig, string, error) {
	expConfigDir := protocol.ExpandPath(configDir)
	ptr := strings.TrimSpace(handoverPointer)
	if ptr == "" {
		candidate := filepath.Join(expConfigDir, handover.Pointer)
		if raw, err := os.ReadFile(candidate); err == nil {
			genDir := strings.TrimSpace(string(raw))
			if genDir != "" {
				expConfigDir = filepath.Join(genDir, "config")
				ptr = candidate
			}
		} else if !os.IsNotExist(err) {
			return protocol.HubConfig{}, "", fmt.Errorf("read handover pointer %s: %w", candidate, err)
		}
	}
	cfgPath := strings.TrimSpace(hubConfigPath)
	if cfgPath == "" || ptr != "" {
		cfgPath = filepath.Join(expConfigDir, "hub.yaml")
	}
	cfg, err := protocol.LoadHubConfig(cfgPath)
	if err != nil {
		return protocol.HubConfig{}, "", fmt.Errorf("load hub config %s: %w", cfgPath, err)
	}
	cfg.ConfigDir = expConfigDir
	if strings.TrimSpace(dataDir) != "" && ptr == "" {
		cfg.DataDir = dataDir
	}
	cfg.DataDir = protocol.ExpandPath(cfg.DataDir)
	return cfg, cfgPath, nil
}

func runPasskeySetupCLI(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("passkey-setup", flag.ContinueOnError)
	fs.SetOutput(stderr)
	configDir := fs.String("config-dir", "~/.config/hebi8-orbit", "directory containing hub.yaml")
	hubConfigPath := fs.String("hub-config", "", "explicit path to hub.yaml (overrides --config-dir/hub.yaml)")
	handoverPointer := fs.String("handover-pointer", "", "standby generation decision file")
	dataDir := fs.String("data-dir", "", "override data directory (default from active hub.yaml)")
	publicURL := fs.String("public-url", "", "public Hub origin URL for /arm?setup=... link")
	ttl := fs.Duration("ttl", 10*time.Minute, "one-time setup token TTL")
	replace := fs.Bool("replace", false, "allow replacing an already-enrolled Passkey credential")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *ttl <= 0 || *ttl > 24*time.Hour {
		return fmt.Errorf("--ttl must be between 1s and 24h")
	}

	cfg, _, err := resolvePasskeySetupConfig(*configDir, *hubConfigPath, *handoverPointer, *dataDir)
	if err != nil {
		return err
	}

	var origin string
	if rawPublic := strings.TrimSpace(*publicURL); rawPublic != "" {
		norm, _, _, oErr := protocol.WebAuthnCompatibleOrigin(rawPublic)
		if oErr != nil {
			return fmt.Errorf("invalid --public-url: %w", oErr)
		}
		origin = norm
	} else {
		candidate := strings.TrimRight(strings.TrimSpace(cfg.HubOrigin), "/")
		if candidate == "" {
			addr := strings.TrimSpace(cfg.ListenAddr)
			if addr == "" {
				addr = "localhost:4310"
			}
			candidate = addr
		}
		norm, _, _, oErr := protocol.WebAuthnCompatibleOrigin(candidate)
		if oErr != nil {
			return fmt.Errorf("hub origin %q is not WebAuthn-compatible: %w", candidate, oErr)
		}
		origin = norm
	}

	dbPath := filepath.Join(cfg.DataDir, "orbit.sqlite")
	st, err := store.Open(ctx, dbPath)
	if err != nil {
		return fmt.Errorf("open sqlite store %s: %w", dbPath, err)
	}
	defer st.Close()

	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return err
	}
	tok := base64.RawURLEncoding.EncodeToString(raw[:])
	sum := sha256.Sum256([]byte(tok))
	tokHash := base64.RawURLEncoding.EncodeToString(sum[:])

	expiresAt := time.Now().Add(*ttl).UnixMilli()
	if err := st.CreatePasskeySetupToken(ctx, tokHash, *replace, expiresAt); err != nil {
		return err
	}

	armURL := origin + "/arm?setup=" + url.QueryEscape(tok)
	fmt.Fprintln(stdout, armURL)
	return nil
}
