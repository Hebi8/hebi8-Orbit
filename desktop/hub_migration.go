package main

import (
	"context"
	"net"
	"net/url"
	"strings"
	"time"

	"golang.org/x/net/websocket"
)

func safeMigrationURL(raw string) bool {
	u, e := url.Parse(raw)
	return e == nil && u.Hostname() != "" && u.User == nil && u.RawQuery == "" && !u.ForceQuery && u.Fragment == "" && u.RawPath == "" && (u.Path == "" || u.Path == "/") && (u.Scheme == "https" || (u.Scheme == "http" && (u.Hostname() == "localhost" || net.ParseIP(u.Hostname()).IsLoopback())))
}

// A desktop-only peer has no runner to update client.yaml. Subscribe using its
// paired credential, requesting only future WS messages.
func watchMigrationFrames(ctx context.Context, dir string) {
	for ctx.Err() == nil {
		cfg, err := LoadClientConfig(dir, "")
		if err == nil && cfg.ClientToken != "" && safeMigrationURL(cfg.HubURL) {
			receiveMigration(ctx, dir, cfg)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Second):
		}
	}
}
func receiveMigration(ctx context.Context, dir string, cfg ClientConfig) {
	endpoint := strings.Replace(strings.TrimRight(cfg.HubURL, "/"), "http", "ws", 1) + "/ws/client?sinceSeq=9223372036854775807"
	wsCfg, err := websocket.NewConfig(endpoint, cfg.HubURL)
	if err != nil {
		return
	}
	wsCfg.Header.Set("Authorization", "Bearer "+cfg.ClientToken)
	dial, cancel := context.WithTimeout(ctx, 4*time.Second)
	conn, err := wsCfg.DialContext(dial)
	cancel()
	if err != nil {
		return
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	for {
		var msg struct{ Type, HandoverID, TargetMachineID, NewHubURL string }
		_ = conn.SetReadDeadline(time.Now().Add(45 * time.Second))
		if websocket.JSON.Receive(conn, &msg) != nil {
			return
		}
		fresh, err := LoadClientConfig(dir, "")
		if err != nil || fresh.ActiveNetworkID != cfg.ActiveNetworkID || fresh.HubURL != cfg.HubURL {
			return
		}
		if msg.Type != "hub.migrated" {
			continue
		}
		if msg.HandoverID == "" || msg.TargetMachineID == "" || !safeMigrationURL(msg.NewHubURL) || !isOrbitHealthOK(ctx, msg.NewHubURL) {
			return
		}
		fresh.HubURL = msg.NewHubURL
		for i := range fresh.Networks {
			if fresh.Networks[i].ID == fresh.ActiveNetworkID {
				fresh.Networks[i].HubURL = msg.NewHubURL
			}
		}
		_ = SaveClientConfig(dir, fresh)
		return
	}
}
