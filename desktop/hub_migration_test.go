package main

import (
	"context"
	"golang.org/x/net/websocket"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestPairedDesktopFollowsMigrationFrame(t *testing.T) {
	t.Setenv("ORBIT_HUB_URL", "")
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"ok":true,"service":"hebi8-orbit-hub"}`))
	}))
	defer target.Close()
	source := httptest.NewServer(websocket.Handler(func(c *websocket.Conn) {
		if c.Request().Header.Get("Authorization") != "Bearer test-client" {
			t.Error("missing client auth")
		}
		websocket.JSON.Send(c, map[string]string{"type": "hub.migrated", "handoverId": "generation", "targetMachineId": "aux-node", "newHubUrl": target.URL})
	}))
	defer source.Close()
	dir := t.TempDir()
	cfg := ClientConfig{HubURL: source.URL, Mode: "remote", ClientToken: "test-client", ActiveNetworkID: "net", Networks: []NetworkProfile{{ID: "net", HubURL: source.URL, ClientToken: "test-client", Mode: "remote"}}}
	if err := SaveClientConfig(dir, cfg); err != nil {
		t.Fatal(err)
	}
	receiveMigration(context.Background(), dir, cfg)
	got, err := LoadClientConfig(dir, "")
	if err != nil || got.HubURL != target.URL || got.ClientToken != cfg.ClientToken {
		t.Fatalf("desktop URL %s, err %v", got.HubURL, err)
	}
}
