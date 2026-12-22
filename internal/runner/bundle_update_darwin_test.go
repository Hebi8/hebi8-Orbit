package runner

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/testutil"
	"github.com/Hebi8/hebi8-Orbit/internal/updater"
)

func writeBundleFile(t *testing.T, path string, body []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, body, 0o755); err != nil {
		t.Fatal(err)
	}
}

func signedBundleZip(t *testing.T, tamper bool) []byte {
	t.Helper()
	parent := t.TempDir()
	app := filepath.Join(parent, "hebi8-Orbit.app")
	contents := filepath.Join(app, "Contents")
	client, err := os.ReadFile("/bin/sleep")
	if err != nil {
		t.Fatal(err)
	}
	writeBundleFile(t, filepath.Join(contents, "MacOS/h8o-client"), client)
	writeBundleFile(t, filepath.Join(contents, "Info.plist"), []byte(`<plist version="1.0"><dict>
<key>CFBundleExecutable</key><string>h8o-client</string>
<key>CFBundleIdentifier</key><string>org.example.orbit.test</string>
<key>CFBundlePackageType</key><string>APPL</string></dict></plist>`))
	for _, name := range []string{"h8o", "h8o-hub", "h8o-runner", "h8o-busd"} {
		writeBundleFile(t, filepath.Join(contents, "Resources/bin", name), []byte("#!/bin/sh\nexit 0\n"))
	}
	if out, err := exec.Command("codesign", "--force", "--sign", "-", app).CombinedOutput(); err != nil {
		t.Fatalf("sign test bundle: %v: %s", err, out)
	}
	if tamper {
		writeBundleFile(t, filepath.Join(contents, "Resources/bin/h8o"), []byte("changed"))
	}
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	if err := zw.AddFS(os.DirFS(parent)); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestRunnerStagesVerifiedAppUntilRestart(t *testing.T) {
	t.Parallel()
	if runtime.GOARCH != "arm64" {
		t.Skip("only Apple Silicon app bundles are published")
	}
	const name = "h8o-client-v0.4.0-darwin-arm64.zip"
	const base = "/Hebi8/hebi8-Orbit/releases/download/v0.4.0/"
	archive := signedBundleZip(t, false)
	broken := signedBundleZip(t, true)
	dir := testutil.TempDir(t)
	apps := filepath.Join(dir, "Applications")
	exe := filepath.Join(apps, "Orbit.app", "Contents/Resources/bin/h8o-runner")
	writeBundleFile(t, exe, []byte("original"))
	r, err := New(t.Context(), Config{MachineID: "mac-node", DataDir: dir, Executable: exe, Driver: &stubAdapterDriver{},
		Restart: func() { t.Error("restarted before second RPC") }})
	if err != nil {
		t.Fatal(err)
	}
	r.wsSendCh, r.wsDone = make(chan []byte, 32), make(chan struct{})
	stage := func(data []byte, manifestSHA, requestedSHA, asset string) error {
		t.Helper()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			switch req.URL.Path {
			case base + name:
				_, _ = w.Write(data)
			case base + "SHA256SUMS.txt":
				fmt.Fprintln(w, manifestSHA, name)
			default:
				t.Errorf("unexpected download: %s", req.URL.Path)
				http.NotFound(w, req)
			}
		}))
		defer srv.Close()
		return r.selfUpdateWithClient(t.Context(), srv.Client(), srv.URL, updater.DefaultRepo, map[string]any{
			"version": "v0.4.0", "bundleUpdate": true, "assetName": asset, "sha256": requestedSHA,
			"assetUrl": srv.URL + base + asset, "checksumsUrl": srv.URL + base + "SHA256SUMS.txt",
		})
	}
	sha := fmt.Sprintf("%x", sha256.Sum256(archive))
	other := fmt.Sprintf("%x", sha256.Sum256(broken))
	if os.Geteuid() != 0 {
		if err := os.Chmod(apps, 0o555); err != nil {
			t.Fatal(err)
		}
		stageErr := stage(archive, sha, sha, name)
		if err := os.Chmod(apps, 0o755); err != nil {
			t.Fatal(err)
		}
		if stageErr == nil || !errors.Is(stageErr, os.ErrPermission) || len(r.wsSendCh) != 0 {
			t.Fatalf("expected permission failure before download, got %v", stageErr)
		}
	}
	for _, tc := range []struct {
		asset, manifest, requested string
		data                       []byte
		want                       string
	}{
		{"core.tar.gz", sha, sha, archive, "invalid app bundle"},
		{name, other, other, archive, "sha256"},
		{name, sha, other, archive, "requested sha256"},
		{name, other, other, broken, "signature verification failed"},
	} {
		err := stage(tc.data, tc.manifest, tc.requested, tc.asset)
		if err == nil || !strings.Contains(strings.ToLower(err.Error()), tc.want) {
			t.Fatalf("want %q, got %v", tc.want, err)
		}
		if dirs, _ := filepath.Glob(filepath.Join(apps, ".h8o-desktop-*")); len(dirs) != 0 || r.stagedBundle != "" {
			t.Fatalf("unverified stage retained: %v", dirs)
		}
	}
	if err := r.prepareUpdateRestart(); err == nil {
		t.Fatal("restart accepted without a verified stage")
	}
	r.wsSendCh = make(chan []byte, 8)
	if err := stage(archive, sha, sha, name); err != nil {
		t.Fatal(err)
	}
	for _, want := range []protocol.NodeUpdateState{protocol.UpdateDownloading, protocol.UpdateVerifying, protocol.UpdateInstalling} {
		var frame protocol.RunnerUpdateProgressFrame
		if len(r.wsSendCh) == 0 || json.Unmarshal(<-r.wsSendCh, &frame) != nil || frame.State != want || frame.Version != "v0.4.0" {
			t.Fatalf("expected %s, got %+v", want, frame)
		}
	}
	if got, _ := os.ReadFile(exe); string(got) != "original" {
		t.Fatal("phase one changed the installed app")
	}
	prev := filepath.Dir(r.stagedBundle)
	if filepath.Dir(prev) != apps || !strings.HasPrefix(filepath.Base(prev), ".h8o-desktop-") {
		t.Fatalf("not staged alongside target: %q", prev)
	}
	if err := stage(archive, sha, sha, name); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(prev); !os.IsNotExist(err) {
		t.Fatal("superseded stage not cleaned up")
	}
	last := filepath.Dir(r.stagedBundle)
	if err := r.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(last); !os.IsNotExist(err) {
		t.Fatal("unconsumed stage not removed at shutdown")
	}
}

func TestBundleRestartRPC(t *testing.T) {
	root := t.TempDir()
	t.Setenv("TMPDIR", root)
	t.Setenv("XPC_SERVICE_NAME", "")
	t.Setenv("OUTPUT", filepath.Join(root, "handoff"))
	exe := filepath.Join(root, "Orbit.app/Contents/Resources/bin/h8o-runner")
	staged := filepath.Join(root, ".h8o-desktop-stage/hebi8-Orbit.app")
	writeBundleFile(t, filepath.Join(staged, "marker"), []byte("new"))
	// Inspect the exact handoff from the detached copy without exiting the test process.
	writeBundleFile(t, exe, []byte(`#!/bin/sh
[ "$1" = "--bundle-update-helper" ] && [ "$0" != "$ORIGINAL" ] || exit 1
/bin/rm "$0"
/bin/cat > "$OUTPUT"
`))
	t.Setenv("ORIGINAL", exe)
	restarted := make(chan struct{})
	r := &Runner{cfg: Config{Executable: exe, Restart: func() { close(restarted) }},
		wsSendCh: make(chan []byte, 1), wsDone: make(chan struct{}), stagedBundle: staged}
	restart := func(wantOK bool) {
		r.handleRunnerRPC(t.Context(), protocol.RunnerRPCFrame{Op: "self_update_restart", RequestID: "restart"})
		var res protocol.RunnerRPCResultFrame
		if err := json.Unmarshal(<-r.wsSendCh, &res); err != nil || res.OK != wantOK || res.RequestID != "restart" {
			t.Fatalf("restart response: %+v %v", res, err)
		}
	}
	restart(true)
	if r.stagedBundle != "" {
		t.Fatal("runner retained stage after handing off to helper")
	}
	restart(false)
	select {
	case <-restarted:
	case <-time.After(2 * time.Second):
		t.Fatal("Runner did not exit after acknowledgement")
	}
	var swap bundleSwap
	for deadline := time.Now().Add(4 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		data, err := os.ReadFile(os.Getenv("OUTPUT"))
		if err == nil && json.Unmarshal(data, &swap) == nil {
			break
		}
	}
	if swap.Staged != staged || swap.RunnerPID != os.Getpid() ||
		swap.Target != filepath.Join(root, "Orbit.app") || !slices.Equal(swap.RunnerArgs, os.Args[1:]) {
		t.Fatal("invalid detached helper handoff")
	}
}

func TestBundleSwapRelaunch(t *testing.T) {
	for _, mode := range []string{"client", "runner", "launchagent"} {
		t.Run(mode, func(t *testing.T) {
			root := testutil.TempDir(t)
			target := filepath.Join(root, "Orbit Test.app")
			staged := filepath.Join(root, ".h8o-desktop-stage/hebi8-Orbit.app")
			t.Setenv("PATH", root+":/usr/bin:/bin")
			t.Setenv("OUTPUT", filepath.Join(root, "relaunch"))
			for _, tool := range []string{"open", "launchctl", "xattr", "h8o-runner"} {
				dst := filepath.Join(root, tool)
				if tool == "h8o-runner" {
					dst = filepath.Join(staged, "Contents/Resources/bin", tool)
				}
				writeBundleFile(t, dst, []byte("#!/bin/sh\nprintf '%s\\n' \"${0##*/}\" \"$@\" >> \"$OUTPUT\"\n"))
			}
			writeBundleFile(t, filepath.Join(target, "old"), []byte("old"))
			runner := exec.Command("/bin/sleep", "0.15")
			if err := runner.Start(); err != nil {
				t.Fatal(err)
			}
			go runner.Wait()
			swap := bundleSwap{Target: target, Staged: staged, RunnerPID: runner.Process.Pid,
				RunnerArgs: []string{"--update-restart-delay", "3s", "--config-dir", "folder with spaces", "--update-restart-delay=2s"}}
			want := "xattr\n-dr\ncom.apple.quarantine\n" + target + "\n"
			switch mode {
			case "client":
				sleep, err := os.ReadFile("/bin/sleep")
				if err != nil {
					t.Fatal(err)
				}
				binaries := []string{"Contents/MacOS/h8o-client", "Contents/Resources/bin/h8o-hub"}
				for _, path := range binaries {
					file := filepath.Join(target, path)
					writeBundleFile(t, file, sleep)
					// Apple platform binaries hide their arguments. Sign the fixture as a user app.
					if out, err := exec.Command("codesign", "--force", "--sign", "-", file).CombinedOutput(); err != nil {
						t.Fatalf("sign test process: %v: %s", err, out)
					}
				}
				// Finish signing before a running fixture locks the bundle.
				for _, path := range binaries {
					cmd := exec.Command(filepath.Join(target, path), "12")
					if err := cmd.Start(); err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { _ = cmd.Process.Kill() })
					go cmd.Wait()
				}
				want += "open\n-n\n" + target + "\n--args\n12\n"
			case "launchagent":
				swap.LaunchAgent = "io.github.hebi8.h8o-runner"
				want += "launchctl\nkickstart\n-k\ngui/" + strconv.Itoa(os.Getuid()) + "/" + swap.LaunchAgent + "\n"
			case "runner":
				want += "h8o-runner\n--update-restart-delay=1s\n--config-dir\nfolder with spaces\n"
			}
			if err := swap.run(); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(filepath.Dir(staged)); !os.IsNotExist(err) {
				t.Fatal("stage not removed")
			}
			if _, err := os.Stat(filepath.Join(target, "old")); !os.IsNotExist(err) {
				t.Fatal("old bundle still present")
			}
			var got []byte
			for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
				got, _ = os.ReadFile(os.Getenv("OUTPUT"))
				if string(got) == want {
					return
				}
			}
			t.Fatalf("relaunch: got %q want %q", got, want)
		})
	}
}
