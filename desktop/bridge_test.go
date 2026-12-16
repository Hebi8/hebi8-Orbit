package main

import (
	"context"
	"encoding/json/v2"
	"strings"
	"testing"
)

func TestDesktopBridgeLiveOrigin(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	const origin = "https://orbit.example.ts.net"
	hub := origin
	b := newDesktopBridge(dir, NewRuntimeManager(dir), func() string { return hub })
	b.setupOrigin = "http://127.0.0.1:4321"
	ctx := t.Context()
	rejectAll := func() {
		t.Helper()
		_, status := b.GetUpdateStatus(ctx)
		_, apply := b.ApplyUpdate(ctx, desktopUpdateRequest{})
		_, core := b.GetLocalCore(ctx)
		_, action := b.ManageLocalCore(ctx, "stop")
		_, cli := b.InstallCLI(ctx)
		_, ssh := b.GetSSHCandidates(ctx, "mac-node")
		_, handoff := b.RequestAuthHandoff(ctx)
		reveal := b.RevealDownload(ctx, "missing")
		for i, err := range []error{status, apply, core, action, cli, ssh, handoff, reveal} {
			if err == nil || err.Error() != "forbidden origin" {
				t.Errorf("method %d did not reject %q: %v", i, b.callerURL(ctx), err)
			}
		}
	}
	rejectAll() // No mygo.CallerPage on a regular context.
	caller := ""
	b.callerURL = func(context.Context) string { return caller }
	for _, url := range []string{"https://evil.example", origin + ".evil.example", origin + ":8443", "http://orbit.example.ts.net", "http://127.0.0.1:4322", "about:blank"} {
		caller = url
		rejectAll()
	}
	caller = origin + "/#/settings?section=updates"
	if status, err := b.GetUpdateStatus(ctx); err != nil || status.CurrentVersion != Version {
		t.Fatalf("HTTPS status: %+v %v", status, err)
	}
	for _, run := range []bool{true, false} {
		cfg := ClientConfig{HubURL: hub, MachineID: "mac-node", Mode: "remote", RunLocalRunner: run}
		if err := SaveClientConfig(dir, cfg); err != nil {
			t.Fatal(err)
		}
		want := ""
		if run {
			want = cfg.MachineID
		}
		status, err := b.GetUpdateStatus(ctx)
		if err != nil || status.LocalRunnerID == nil || *status.LocalRunnerID != want {
			t.Fatalf("runLocalRunner=%t, status: %+v %v", run, status, err)
		}
		// mygo uses JSON v2, where omitempty would drop even a non-nil pointer to "".
		wire, err := json.Marshal(status)
		if err != nil || !strings.Contains(string(wire), `"localRunnerId":"`+want+`"`) {
			t.Fatalf("missing native profile identity: %s %v", wire, err)
		}
	}
	if _, err := b.ApplyUpdate(ctx, desktopUpdateRequest{}); err == nil || !strings.Contains(err.Error(), "version") {
		t.Fatalf("update validation: %v", err)
	}
	if _, err := b.GetLocalCore(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := b.ManageLocalCore(ctx, "restart"); err == nil {
		t.Fatal("restart is not a bound core action")
	}
	if status, err := b.ManageLocalCore(ctx, "stop"); err != nil || status.Running {
		t.Fatalf("stop: %+v %v", status, err)
	}
	if result, err := b.GetSSHCandidates(ctx, "orbit.example.ts.net"); err != nil || result.LocalConfigAvailable {
		t.Fatalf("SSH result: %+v %v", result, err)
	}
	if err := b.RevealDownload(ctx, "relative"); err == nil {
		t.Fatal("revealed file outside Downloads")
	}

	hub = "https://hub.example.org"
	rejectAll() // Old page immediately loses access, even before navigation.
	for _, url := range []string{hub + "/#/hebi8", b.setupOrigin + "/?origin=example"} {
		caller = url
		if _, err := b.GetUpdateStatus(ctx); err != nil {
			t.Errorf("current origin rejected: %s: %v", url, err)
		}
	}
}
