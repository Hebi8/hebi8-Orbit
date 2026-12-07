package client

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestResolveConfigFromEnvPrecedence(t *testing.T) {
	t.Setenv(EnvBusURL, "https://orbit.example.ts.net/bus/")
	t.Setenv(EnvBusSock, "/home/orbit/custom.sock")
	t.Setenv(EnvBusToken, "env-token")

	// 1. Env URL wins over env socket when no explicit overrides given.
	cfg := ResolveConfigFromEnv("", "", "", 5*time.Second)
	if cfg.BaseURL != "https://orbit.example.ts.net/bus" || cfg.SocketPath != "" || cfg.Token != "env-token" {
		t.Fatalf("unexpected env URL config: %+v", cfg)
	}

	// 2. Explicit --socket overrides ORBIT_BUS_URL.
	cfg2 := ResolveConfigFromEnv("/home/orbit/override.sock", "", "flag-token", 5*time.Second)
	if cfg2.BaseURL != "" || cfg2.SocketPath != "/home/orbit/override.sock" || cfg2.Token != "flag-token" {
		t.Fatalf("unexpected explicit socket config: %+v", cfg2)
	}

	// 3. Explicit --url wins over --socket.
	cfg3 := ResolveConfigFromEnv("/home/orbit/ignored.sock", "http://127.0.0.1:4320/", "", 5*time.Second)
	if cfg3.BaseURL != "http://127.0.0.1:4320" || cfg3.SocketPath != "" {
		t.Fatalf("unexpected explicit URL config: %+v", cfg3)
	}

	// 4. Default socket path when both envs cleared.
	t.Setenv(EnvBusURL, "")
	t.Setenv(EnvBusSock, "")
	cfg4 := ResolveConfigFromEnv("", "", "", 5*time.Second)
	if !strings.HasSuffix(filepath.ToSlash(cfg4.SocketPath), "/.local/share/hebi8-orbit/busd/busd.sock") {
		t.Fatalf("unexpected default socket path: %q", cfg4.SocketPath)
	}
}
