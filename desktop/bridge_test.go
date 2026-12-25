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
		_, notifSup := b.GetNotificationSupport(ctx)
		_, notifShow := b.ShowNotification(ctx, DesktopNotificationRequest{TaskID: "tsk_1", Title: "Title"})
		for i, err := range []error{status, apply, core, action, cli, ssh, handoff, reveal, notifSup, notifShow} {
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

func TestDesktopBridgeNotificationsAndClickRouting(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	const origin = "https://orbit.example.ts.net"
	b := newDesktopBridge(dir, NewRuntimeManager(dir), func() string { return origin })
	b.callerURL = func(context.Context) string { return origin + "/#/" }

	supported := false
	b.notifSupported = func() bool { return supported }

	var shown []DesktopNotificationRequest
	var liveClicks []func()
	b.showNativeNotif = func(req DesktopNotificationRequest, onClick func()) error {
		shown = append(shown, req)
		liveClicks = append(liveClicks, onClick)
		return nil
	}

	var routed []string
	b.onNavigateHash = func(hash string) {
		routed = append(routed, hash)
	}

	ctx := t.Context()
	sup, err := b.GetNotificationSupport(ctx)
	if err != nil || sup.Supported {
		t.Fatalf("expected unsupported initially, got %+v err=%v", sup, err)
	}
	ok, err := b.ShowNotification(ctx, DesktopNotificationRequest{TaskID: "tsk_1", Title: "Build Done"})
	if err != nil || ok || len(shown) != 0 {
		t.Fatalf("unsupported ShowNotification should return false without showing: ok=%v shown=%d err=%v", ok, len(shown), err)
	}

	supported = true
	sup, err = b.GetNotificationSupport(ctx)
	if err != nil || !sup.Supported {
		t.Fatalf("expected supported=true, got %+v err=%v", sup, err)
	}

	// Blank taskId or title is ignored cleanly.
	if ok, err := b.ShowNotification(ctx, DesktopNotificationRequest{TaskID: "", Title: "No Task"}); err != nil || ok {
		t.Fatalf("empty taskId should not show: ok=%v err=%v", ok, err)
	}
	if ok, err := b.ShowNotification(ctx, DesktopNotificationRequest{TaskID: "tsk_1", Title: "   "}); err != nil || ok {
		t.Fatalf("empty title should not show: ok=%v err=%v", ok, err)
	}

	// Regular task notification defaults ID to orbit-task-<taskId> and routes to #/t/<taskId>.
	ok, err = b.ShowNotification(ctx, DesktopNotificationRequest{
		TaskID:    "tsk_alpha",
		ProjectID: "demo-app",
		Title:     "API Migration",
		Body:      "Schema updated",
	})
	if err != nil || !ok || len(shown) != 1 {
		t.Fatalf("ShowNotification regular: ok=%v shown=%+v err=%v", ok, shown, err)
	}
	if shown[0].ID != "orbit-task-tsk_alpha" || shown[0].Title != "API Migration" || shown[0].Body != "Schema updated" {
		t.Fatalf("unexpected notification payload: %+v", shown[0])
	}
	liveClicks[0]()
	// Subsequent App.OnNotificationClick for the same just-clicked ID must not double-navigate.
	b.handleNotificationClick("orbit-task-tsk_alpha")
	if len(routed) != 1 || routed[0] != "#/t/tsk_alpha" {
		t.Fatalf("expected single #/t/tsk_alpha route, got %v", routed)
	}

	// PA notification routes to #/hebi8 and App.OnNotificationClick must preserve it without overriding to #/t/...
	ok, err = b.ShowNotification(ctx, DesktopNotificationRequest{
		TaskID:    "tsk_pa_main",
		ProjectID: "_pa",
		Title:     "Hebi8",
		Body:      "Morning summary ready",
	})
	if err != nil || !ok || len(shown) != 2 {
		t.Fatalf("ShowNotification _pa: ok=%v shown=%+v err=%v", ok, shown, err)
	}
	liveClicks[1]()
	b.handleNotificationClick("orbit-task-tsk_pa_main")
	if len(routed) != 2 || routed[1] != "#/hebi8" {
		t.Fatalf("expected #/hebi8 route for _pa notification, got %v", routed)
	}

	// Relaunch fallback: notification ID from an earlier app run routes via "orbit-task-" prefix.
	b.handleNotificationClick("orbit-task-tsk_relaunch")
	b.handleNotificationClick("unrelated-id")
	if len(routed) != 3 || routed[2] != "#/t/tsk_relaunch" {
		t.Fatalf("expected fallback route #/t/tsk_relaunch, got %v", routed)
	}
}
