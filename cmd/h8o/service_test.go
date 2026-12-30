package main

import (
	"encoding/xml"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/updater"
)

func TestRenderLaunchAgentPlistKeepAliveSuccessfulExitFalse(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"hub", "runner"} {
		plist := renderLaunchAgentPlist(
			kind,
			"io.github.hebi8.h8o-"+kind,
			"/home/orbit/.local/bin/h8o-"+kind,
			"/home/orbit/.config/hebi8-orbit",
			"/home/orbit/.local/share/hebi8-orbit/logs",
			"/home/orbit",
			"/usr/bin:/bin",
		)
		var doc any
		if err := xml.Unmarshal([]byte(plist), &doc); err != nil {
			t.Fatalf("%s plist invalid XML: %v", kind, err)
		}
		wantKeepAlive := "<key>KeepAlive</key>\n  <dict>\n    <key>SuccessfulExit</key>\n    <false/>\n  </dict>"
		if !strings.Contains(plist, wantKeepAlive) {
			t.Fatalf("%s plist missing KeepAlive SuccessfulExit=false dict:\n%s", kind, plist)
		}
		if strings.Contains(plist, "<key>KeepAlive</key>\n  <true/>") {
			t.Fatalf("%s plist must not use unconditional KeepAlive=true:\n%s", kind, plist)
		}
	}
}

func TestProbeAndSelectNewerOrbitBin(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("shell script fixture requires Unix")
	}
	dir := t.TempDir()
	writeFakeBin := func(name, ver string, mod time.Time) string {
		p := filepath.Join(dir, name)
		script := "#!/bin/sh\necho 'h8o-runner " + ver + " (commit=abc built=now)'\n"
		if err := os.WriteFile(p, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, mod, mod); err != nil {
			t.Fatal(err)
		}
		return p
	}
	tOld := time.Now().Add(-2 * time.Hour).Truncate(time.Second)
	tNew := time.Now().Add(-1 * time.Hour).Truncate(time.Second)

	oldSibling := writeFakeBin("sibling-old", "v0.3.22", tOld)
	newerLocal := writeFakeBin("local-new", "v0.3.22-12-gabcdef1", tOld)
	got, ok := updater.SelectNewerBinary([]string{oldSibling, newerLocal}, probeOrbitBinaryVersion)
	if !ok || got != newerLocal {
		t.Fatalf("expected newer git-describe binary %q, got (%q, %v)", newerLocal, got, ok)
	}

	sameOld := writeFakeBin("same-old", "v0.3.22-12-g1111111", tOld)
	sameNew := writeFakeBin("same-new", "v0.3.22-12-g2222222", tNew)
	got, ok = updater.SelectNewerBinary([]string{sameOld, sameNew}, probeOrbitBinaryVersion)
	if !ok || got != sameNew {
		t.Fatalf("expected newer-mtime tie-break binary %q, got (%q, %v)", sameNew, got, ok)
	}
}
