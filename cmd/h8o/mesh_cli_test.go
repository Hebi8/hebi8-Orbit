package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	acp "github.com/coder/acp-go-sdk"

	"github.com/Hebi8/hebi8-Orbit/internal/hub"
	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/runner"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

type noopACPDriver struct{}

func (noopACPDriver) Start(context.Context, runner.SessionUpdateHandler, runner.PermissionHandler) error {
	return nil
}
func (noopACPDriver) Close(context.Context) error             { return nil }
func (noopACPDriver) SupportsResume() bool                    { return false }
func (noopACPDriver) SupportsLoad() bool                      { return false }
func (noopACPDriver) SupportsMetaSystemPrompt() bool          { return false }
func (noopACPDriver) SupportsImagePrompt() bool               { return false }
func (noopACPDriver) SupportsAudioPrompt() bool               { return false }
func (noopACPDriver) IsSessionLiveInMemory(acp.SessionId) bool { return false }
func (noopACPDriver) NewSession(context.Context, string, string) (acp.NewSessionResponse, error) {
	return acp.NewSessionResponse{}, nil
}
func (noopACPDriver) ResumeSession(context.Context, acp.SessionId, string) (acp.ResumeSessionResponse, error) {
	return acp.ResumeSessionResponse{}, nil
}
func (noopACPDriver) LoadSession(context.Context, acp.SessionId, string) (acp.LoadSessionResponse, error) {
	return acp.LoadSessionResponse{}, nil
}
func (noopACPDriver) CloseSession(context.Context, acp.SessionId) error { return nil }
func (noopACPDriver) SetConfigOption(context.Context, acp.SessionId, string, string) (acp.SetSessionConfigOptionResponse, error) {
	return acp.SetSessionConfigOptionResponse{}, nil
}
func (noopACPDriver) SetSessionMode(context.Context, acp.SessionId, string) (acp.SetSessionModeResponse, error) {
	return acp.SetSessionModeResponse{}, nil
}
func (noopACPDriver) Prompt(context.Context, acp.SessionId, string) (acp.PromptResponse, error) {
	return acp.PromptResponse{}, nil
}
func (noopACPDriver) PromptBlocks(context.Context, acp.SessionId, []acp.ContentBlock) (acp.PromptResponse, error) {
	return acp.PromptResponse{}, nil
}
func (noopACPDriver) Cancel(context.Context, acp.SessionId) error { return nil }

type meshCLITestEnv struct {
	srv         *hub.Server
	ts          *httptest.Server
	cfgDir      string
	workerCfg   string
	fullToken   string
	workerToken string
	humanToken  string
}

func newMeshCLITestEnv(t *testing.T) *meshCLITestEnv {
	t.Helper()
	ctx := context.Background()
	tmp := t.TempDir()
	cfgDir := filepath.Join(tmp, "config")
	dataDir := filepath.Join(tmp, "data")
	workerCfg := filepath.Join(tmp, "worker-cfg")
	_ = os.MkdirAll(cfgDir, 0o755)
	_ = os.MkdirAll(dataDir, 0o755)
	_ = os.MkdirAll(filepath.Join(workerCfg, "remotes", "net1"), 0o755)

	hashTok := func(raw string) string {
		sum := sha256.Sum256([]byte(raw))
		return "sha256:" + hex.EncodeToString(sum[:])
	}
	fullTok := "ork_full_cli_test"
	workerTok := "ork_worker_cli_test"

	machinesYAML := fmt.Sprintf(`schemaVersion: 1
machines:
  node-full:
    displayName: "Full Node"
    transport: remote_ws
    role: full
    tokenHash: "%s"
    capabilities: [primary-dev]
  node-worker:
    displayName: "Worker Node"
    transport: remote_ws
    role: worker
    tokenHash: "%s"
    capabilities: [worker]
`, hashTok(fullTok), hashTok(workerTok))
	if err := os.WriteFile(filepath.Join(cfgDir, "machines.yaml"), []byte(machinesYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	st, err := store.Open(ctx, filepath.Join(dataDir, "orbit.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	cfg := protocol.DefaultHubConfig()
	cfg.ConfigDir = cfgDir
	cfg.DataDir = dataDir
	cfg.DevOpen = false
	cfg.DevToken = ""

	srv, err := hub.NewServer(ctx, hub.ServerOptions{
		HubConfig:         cfg,
		Store:             st,
		HeartbeatInterval: 80 * time.Millisecond,
		LeaseTTL:          2 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Shutdown)

	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	workerRole := protocol.MachineRoleWorker
	if _, err := st.UpdateMachineMetadata(ctx, "node-worker", protocol.UpdateMachineRequest{Role: &workerRole}, "test"); err != nil {
		t.Fatal(err)
	}

	humanTok, _, err := st.CreateClientToken(ctx, "cli-test", "cli", "")
	if err != nil {
		t.Fatal(err)
	}

	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws/runner"
	// Write isolated remote runner profile for worker fallback auth test.
	if err := protocol.SaveRunnerLocalConfig(filepath.Join(workerCfg, "remotes", "net1", "runner.yaml"), protocol.RunnerLocalConfig{
		MachineID: "node-worker",
		HubURL:    ts.URL,
		HubWSURL:  wsURL,
	}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workerCfg, "remotes", "net1", "runner.token"), []byte(workerTok+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	for _, n := range []struct {
		id    string
		token string
	}{
		{"node-full", fullTok},
		{"node-worker", workerTok},
	} {
		rData := filepath.Join(tmp, "runner-"+n.id)
		r, err := runner.New(ctx, runner.Config{
			MachineID:             n.id,
			HubWSURL:              wsURL,
			HubHTTPURL:            ts.URL,
			BearerToken:           n.token,
			DataDir:               rData,
			SocketPath:            "none",
			Driver:                noopACPDriver{},
			SupportedAdapters:     []protocol.Adapter{protocol.AdapterAgy},
			ReconnectInitialDelay: 50 * time.Millisecond,
			ReconnectMaxDelay:     200 * time.Millisecond,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := r.Start(ctx); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			closeCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			_ = r.Close(closeCtx)
		})
	}

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		boot, err := st.Bootstrap(ctx, nil)
		if err == nil {
			online := 0
			for _, m := range boot.Machines {
				if (m.MachineID == "node-full" || m.MachineID == "node-worker") && m.Status == protocol.MachineOnline {
					online++
				}
			}
			if online == 2 {
				return &meshCLITestEnv{
					srv:         srv,
					ts:          ts,
					cfgDir:      cfgDir,
					workerCfg:   workerCfg,
					fullToken:   fullTok,
					workerToken: workerTok,
					humanToken:  humanTok,
				}
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatal("timed out waiting for both test runners to connect")
	return nil
}

func TestParseCPEndpoint(t *testing.T) {
	cases := []struct {
		raw      string
		isRemote bool
		machine  string
		path     string
	}{
		{`C:\data\file.txt`, false, "", `C:\data\file.txt`},
		{`C:/data/file.txt`, false, "", `C:/data/file.txt`},
		{`./foo:bar`, false, "", `./foo:bar`},
		{`../foo:bar`, false, "", `../foo:bar`},
		{`/abs/foo:bar`, false, "", `/abs/foo:bar`},
		{`dir/file:1`, false, "", `dir/file:1`},
		{`mini:/tmp/a.txt`, true, "mini", "/tmp/a.txt"},
		{`mini:relative/b.txt`, true, "mini", "relative/b.txt"},
		{`mini:`, true, "mini", "."},
	}
	for _, tc := range cases {
		got := parseCPEndpoint(tc.raw)
		if got.isRemote != tc.isRemote || got.machine != tc.machine || got.path != tc.path {
			t.Errorf("parseCPEndpoint(%q) = %+v, want {isRemote:%v machine:%q path:%q}",
				tc.raw, got, tc.isRemote, tc.machine, tc.path)
		}
	}
}

func TestMeshCLI_ExecAndSh(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell test")
	}
	env := newMeshCLITestEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	// 1. h8o exec with exact argv, cwd, env, stdin, binary stdout, stderr, exit 42
	cwd := t.TempDir()
	var stdout, stderr bytes.Buffer
	stdin := bytes.NewReader([]byte{0x00, 0x05, 0xff})
	err := runExec(ctx, []string{
		"--hub", env.ts.URL,
		"--token", env.humanToken,
		"--cwd", cwd,
		"--env", "MY_KEY=val with space",
		"node-full", "--",
		"/bin/sh", "-c",
		`printf "A=%s|E=%s|" "$1" "$MY_KEY"; printf "STDERR!" >&2; cat; exit 42`,
		"sh", "hello 'world' $X",
	}, stdin, &stdout, &stderr)
	var exitErr *cliExitError
	if !errors.As(err, &exitErr) || exitErr.code != 42 || !exitErr.silent {
		t.Fatalf("expected silent cliExitError(42), got %v", err)
	}
	wantPrefix := "A=hello 'world' $X|E=val with space|"
	if !bytes.HasPrefix(stdout.Bytes(), []byte(wantPrefix)) || !bytes.HasSuffix(stdout.Bytes(), []byte{0x00, 0x05, 0xff}) {
		t.Fatalf("unexpected stdout: %q", stdout.String())
	}
	if stderr.String() != "STDERR!" {
		t.Fatalf("stderr = %q, want STDERR!", stderr.String())
	}

	// 2. h8o sh <node> -- <argv...> (lody-lan compatibility)
	stdout.Reset()
	stderr.Reset()
	if err := runSh(ctx, []string{
		"--hub", env.ts.URL,
		"--token", env.humanToken,
		"node-full", "--",
		"/bin/sh", "-c", `printf "EXACT:%s" "$1"`, "sh", "a b c",
	}, nil, &stdout, &stderr); err != nil {
		t.Fatalf("runSh -- argv failed: %v (stderr=%q)", err, stderr.String())
	}
	if stdout.String() != "EXACT:a b c" {
		t.Fatalf("runSh -- argv stdout = %q, want EXACT:a b c", stdout.String())
	}

	// 3. h8o sh <node> <command...>
	stdout.Reset()
	stderr.Reset()
	if err := runSh(ctx, []string{
		"--hub", env.ts.URL,
		"--token", env.humanToken,
		"node-full", "echo", "shell-mode-ok",
	}, nil, &stdout, &stderr); err != nil {
		t.Fatalf("runSh cmd failed: %v", err)
	}
	if strings.TrimSpace(stdout.String()) != "shell-mode-ok" {
		t.Fatalf("runSh cmd stdout = %q, want shell-mode-ok", stdout.String())
	}
}

func TestMeshCLI_CP_AllDirections(t *testing.T) {
	env := newMeshCLITestEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	tmp := t.TempDir()
	// Single file Local -> Remote (mode 0755)
	srcFile := filepath.Join(tmp, "hello.sh")
	if err := os.WriteFile(srcFile, []byte("#!/bin/sh\necho hi\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	remoteFile := filepath.Join(tmp, "remote-hello.sh")
	var out, errBuf bytes.Buffer
	if err := runCP(ctx, []string{"--hub", env.ts.URL, "--token", env.humanToken, srcFile, "node-full:" + remoteFile}, &out, &errBuf); err != nil {
		t.Fatalf("cp local->remote single file failed: %v", err)
	}
	gotData, err := os.ReadFile(remoteFile)
	if err != nil || string(gotData) != "#!/bin/sh\necho hi\n" {
		t.Fatalf("remote file mismatch: %q err=%v", gotData, err)
	}
	if runtime.GOOS != "windows" {
		fi, err := os.Stat(remoteFile)
		if err != nil || fi.Mode()&0o111 == 0 {
			t.Fatalf("expected executable bit preserved, got mode %v err=%v", fi.Mode(), err)
		}
	}

	// Nested directory tree: Local -> node-full -> node-worker -> Local
	srcDir := filepath.Join(tmp, "tree")
	if err := os.MkdirAll(filepath.Join(srcDir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "root.txt"), []byte("root"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "sub", "nested.txt"), []byte("nested-data"), 0o644); err != nil {
		t.Fatal(err)
	}

	fullDest := filepath.Join(tmp, "on-full")
	workerDest := filepath.Join(tmp, "on-worker")
	localPull := filepath.Join(tmp, "pulled")

	if err := runCP(ctx, []string{"--hub", env.ts.URL, "--token", env.humanToken, "-r", srcDir, "node-full:" + fullDest}, &out, &errBuf); err != nil {
		t.Fatalf("cp local->full dir failed: %v", err)
	}
	// RemoteA -> RemoteB
	if err := runCP(ctx, []string{"--hub", env.ts.URL, "--token", env.humanToken, "node-full:" + filepath.Join(fullDest, "tree"), "node-worker:" + workerDest}, &out, &errBuf); err != nil {
		t.Fatalf("cp remoteA->remoteB dir failed: %v", err)
	}
	// Remote -> Local
	if err := runCP(ctx, []string{"--hub", env.ts.URL, "--token", env.humanToken, "node-worker:" + filepath.Join(workerDest, "tree"), localPull}, &out, &errBuf); err != nil {
		t.Fatalf("cp remote->local dir failed: %v", err)
	}

	gotNested, err := os.ReadFile(filepath.Join(localPull, "tree", "sub", "nested.txt"))
	if err != nil || string(gotNested) != "nested-data" {
		t.Fatalf("round-tripped nested file mismatch: %q err=%v", gotNested, err)
	}
}

func TestMeshCLI_ForwardAndDial(t *testing.T) {
	env := newMeshCLITestEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	// Start loopback TCP echo server representing a service on node-full.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	remotePort := ln.Addr().(*net.TCPAddr).Port
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				_, _ = io.Copy(conn, conn)
			}(c)
		}
	}()

	// 1. Test h8o forward with ephemeral port 0:<remotePort>
	pr, pw := io.Pipe()
	fwdCtx, cancelFwd := context.WithCancel(ctx)
	fwdDone := make(chan error, 1)
	go func() {
		defer pw.Close()
		fwdDone <- runForward(fwdCtx, []string{
			"--hub", env.ts.URL,
			"--token", env.humanToken,
			"node-full", fmt.Sprintf("0:%d", remotePort),
		}, pw, io.Discard)
	}()

	line, err := bufio.NewReader(pr).ReadString('\n')
	if err != nil {
		t.Fatalf("read forward bind line: %v", err)
	}
	localAddr, _, ok := strings.Cut(strings.TrimSpace(line), " -> ")
	if !ok {
		t.Fatalf("unexpected forward output line: %q", line)
	}

	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			conn, err := net.DialTimeout("tcp", localAddr, 3*time.Second)
			if err != nil {
				t.Errorf("conn %d dial: %v", id, err)
				return
			}
			defer conn.Close()
			payload := fmt.Sprintf("concurrent-%d", id)
			if _, err := conn.Write([]byte(payload)); err != nil {
				t.Errorf("conn %d write: %v", id, err)
				return
			}
			if tc, ok := conn.(*net.TCPConn); ok {
				_ = tc.CloseWrite()
			}
			resp, err := io.ReadAll(conn)
			if err != nil {
				t.Errorf("conn %d read: %v", id, err)
				return
			}
			if string(resp) != payload {
				t.Errorf("conn %d got %q want %q", id, resp, payload)
			}
		}(i)
	}
	wg.Wait()
	cancelFwd()
	<-fwdDone

	// 2. Test h8o dial
	var dialOut bytes.Buffer
	if err := runDial(ctx, []string{
		"--hub", env.ts.URL,
		"--token", env.humanToken,
		"node-full", strconv.Itoa(remotePort),
	}, strings.NewReader("raw-dial-payload"), &dialOut, io.Discard); err != nil {
		t.Fatalf("runDial failed: %v", err)
	}
	if dialOut.String() != "raw-dial-payload" {
		t.Fatalf("runDial got %q want raw-dial-payload", dialOut.String())
	}
}

func TestMeshCLI_WorkerElevationGate(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell test")
	}
	env := newMeshCLITestEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	// 1. Disarmed worker runner.yaml fallback MUST get actionable ERR_ELEVATION_REQUIRED error.
	var out, errBuf bytes.Buffer
	err := runExec(ctx, []string{
		"--config-dir", env.workerCfg,
		"node-full", "--", "/bin/sh", "-c", "echo hi",
	}, nil, &out, &errBuf)
	if err == nil || !strings.Contains(err.Error(), "h8o arm") {
		t.Fatalf("expected ERR_ELEVATION_REQUIRED actionable error, got: %v", err)
	}

	// 2. Arm worker machine -> exec & cp & forward MUST succeed.
	env.srv.MeshElevationGate().ArmMachine("node-worker", 5*time.Minute, 2*time.Minute)

	out.Reset()
	errBuf.Reset()
	if err := runExec(ctx, []string{
		"--config-dir", env.workerCfg,
		"node-full", "--", "/bin/sh", "-c", "printf OK",
	}, nil, &out, &errBuf); err != nil {
		t.Fatalf("armed worker exec failed: %v", err)
	}
	if out.String() != "OK" {
		t.Fatalf("armed worker exec stdout = %q, want OK", out.String())
	}

	// Start active forward stream and verify DisarmMachine drops it immediately.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	remotePort := ln.Addr().(*net.TCPAddr).Port
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		_, _ = io.Copy(c, c)
	}()

	pr, pw := io.Pipe()
	fwdCtx, cancelFwd := context.WithCancel(ctx)
	defer cancelFwd()
	fwdDone := make(chan error, 1)
	go func() {
		defer pw.Close()
		fwdDone <- runForward(fwdCtx, []string{
			"--config-dir", env.workerCfg,
			"node-full", fmt.Sprintf("0:%d", remotePort),
		}, pw, io.Discard)
	}()
	line, err := bufio.NewReader(pr).ReadString('\n')
	if err != nil {
		t.Fatalf("read worker forward line: %v", err)
	}
	localAddr, _, _ := strings.Cut(strings.TrimSpace(line), " -> ")
	conn, err := net.DialTimeout("tcp", localAddr, 3*time.Second)
	if err != nil {
		t.Fatalf("dial worker forward: %v", err)
	}
	defer conn.Close()
	if _, err := conn.Write([]byte("hello")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 5)
	if _, err := io.ReadFull(conn, buf); err != nil || string(buf) != "hello" {
		t.Fatalf("expected echo 'hello', got %q err=%v", buf, err)
	}

	// Disarm -> active forwarded connection MUST close immediately!
	env.srv.MeshElevationGate().DisarmMachine("node-worker")
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, readErr := conn.Read(buf)
	if readErr == nil {
		t.Fatal("expected active forwarded connection to drop on DisarmMachine")
	}
	cancelFwd()
	<-fwdDone
}

func TestResolveMeshCLIAuth_OriginScopingAndTokenPrecedence(t *testing.T) {
	cfgDir := t.TempDir()
	t.Setenv("ORBIT_HUB_URL", "http://127.0.0.1:4310")
	t.Setenv("ORBIT_CLIENT_TOKEN", "ock_env_secret")

	// Cross-origin --hub must NOT receive ORBIT_CLIENT_TOKEN.
	auth, err := resolveMeshCLIAuth(cfgDir, "", "http://127.0.0.1:9999", "")
	if err != nil {
		t.Fatal(err)
	}
	if auth.bearerToken != "" {
		t.Fatalf("expected empty bearerToken on cross-origin --hub, got %q", auth.bearerToken)
	}

	// Same-origin --hub may use ORBIT_CLIENT_TOKEN.
	authSame, err := resolveMeshCLIAuth(cfgDir, "", "http://127.0.0.1:4310", "")
	if err != nil {
		t.Fatal(err)
	}
	if authSame.bearerToken != "ock_env_secret" {
		t.Fatalf("expected env bearerToken on same-origin --hub, got %q", authSame.bearerToken)
	}

	// Explicit --token always wins over ORBIT_CLIENT_TOKEN.
	authExplicit, err := resolveMeshCLIAuth(cfgDir, "", "http://127.0.0.1:4310", "dev_override")
	if err != nil {
		t.Fatal(err)
	}
	if authExplicit.bearerToken != "" || authExplicit.devToken != "dev_override" {
		t.Fatalf("expected explicit --token to win, got bearer=%q dev=%q", authExplicit.bearerToken, authExplicit.devToken)
	}
}

func TestDialMeshStream_RejectsRedirect(t *testing.T) {
	targetHit := false
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHit = true
		w.WriteHeader(http.StatusOK)
	}))
	defer target.Close()

	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/api/v1/mesh/dial", http.StatusTemporaryRedirect)
	}))
	defer redirector.Close()

	wsBase, err := deriveWSBaseURL(redirector.URL)
	if err != nil {
		t.Fatal(err)
	}
	_, _, dialErr := dialMeshStream(context.Background(), meshCLIAuth{
		hubURL:      redirector.URL,
		wsBaseURL:   wsBase,
		bearerToken: "ock_secret",
	}, protocol.MeshDialSpec{Target: "node-full", Kind: protocol.MeshStreamPing})
	if dialErr == nil || !strings.Contains(dialErr.Error(), "redirect") {
		t.Fatalf("expected redirect rejection error, got %v", dialErr)
	}
	if targetHit {
		t.Fatal("redirect target should never have been contacted")
	}
}

func TestMeshCLI_CP_MultiSourceRequiresDir(t *testing.T) {
	env := newMeshCLITestEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	tmp := t.TempDir()
	f1 := filepath.Join(tmp, "f1.txt")
	f2 := filepath.Join(tmp, "f2.txt")
	_ = os.WriteFile(f1, []byte("one"), 0o644)
	_ = os.WriteFile(f2, []byte("two"), 0o644)

	var out, errBuf bytes.Buffer
	err := runCP(ctx, []string{
		"--hub", env.ts.URL, "--token", env.humanToken,
		f1, f2, "node-full:" + filepath.Join(tmp, "nonexistent_file"),
	}, &out, &errBuf)
	if err == nil || !strings.Contains(err.Error(), "not a directory") {
		t.Fatalf("expected 'not a directory' error for multi-source cp to non-dir, got %v", err)
	}
}

func TestMeshCLI_ForwardRefusedPortAndDialFullDuplex(t *testing.T) {
	env := newMeshCLITestEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Find an unused port (closed immediately).
	lnClosed, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closedPort := lnClosed.Addr().(*net.TCPAddr).Port
	_ = lnClosed.Close()

	// 1. h8o forward to refused port closes local client socket immediately.
	pr, pw := io.Pipe()
	fwdCtx, cancelFwd := context.WithCancel(ctx)
	fwdDone := make(chan error, 1)
	go func() {
		defer pw.Close()
		fwdDone <- runForward(fwdCtx, []string{
			"--hub", env.ts.URL, "--token", env.humanToken,
			"node-full", fmt.Sprintf("0:%d", closedPort),
		}, pw, io.Discard)
	}()
	line, err := bufio.NewReader(pr).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	localAddr, _, _ := strings.Cut(strings.TrimSpace(line), " -> ")
	conn, err := net.DialTimeout("tcp", localAddr, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	buf := make([]byte, 16)
	_, rerr := conn.Read(buf)
	_ = conn.Close()
	if rerr == nil {
		t.Fatal("expected immediate EOF/close on forward to refused port")
	}
	cancelFwd()
	<-fwdDone

	// 2. h8o dial full-duplex half-close: server sends greeting and CloseWrite()s BEFORE reading client stdin.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	srvPort := ln.Addr().(*net.TCPAddr).Port
	received := make(chan string, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		_, _ = c.Write([]byte("GREET:"))
		if tc, ok := c.(*net.TCPConn); ok {
			_ = tc.CloseWrite()
		}
		data, _ := io.ReadAll(c)
		received <- string(data)
	}()

	stdinR, stdinW := io.Pipe()
	var dialOut bytes.Buffer
	dialDone := make(chan error, 1)
	go func() {
		dialDone <- runDial(ctx, []string{
			"--hub", env.ts.URL, "--token", env.humanToken,
			"node-full", strconv.Itoa(srvPort),
		}, stdinR, &dialOut, io.Discard)
	}()

	time.Sleep(150 * time.Millisecond)
	_, _ = stdinW.Write([]byte("late-client-body"))
	_ = stdinW.Close()

	if err := <-dialDone; err != nil {
		t.Fatalf("runDial full-duplex failed: %v", err)
	}
	if dialOut.String() != "GREET:" {
		t.Fatalf("dialOut = %q, want GREET:", dialOut.String())
	}
	select {
	case got := <-received:
		if got != "late-client-body" {
			t.Fatalf("server received %q, want late-client-body", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for server to receive late client stdin")
	}
}

func TestMeshCLI_Round2ClosingRegressions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell test")
	}
	env := newMeshCLITestEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	// 1. Single-file pull to new local filename & RemoteA -> RemoteB rename.
	tmp := t.TempDir()
	srcDir := filepath.Join(tmp, "src")
	_ = os.MkdirAll(srcDir, 0o755)
	srcFile := filepath.Join(srcDir, "src.txt")
	if err := os.WriteFile(srcFile, []byte("single-file-body"), 0o644); err != nil {
		t.Fatal(err)
	}
	localRenamed := filepath.Join(tmp, "brand_new_name.txt")
	remoteRenamed := filepath.Join(tmp, "renamed.txt")
	var out, errBuf bytes.Buffer
	if err := runCP(ctx, []string{"--hub", env.ts.URL, "--token", env.humanToken, "node-full:" + srcFile, localRenamed}, &out, &errBuf); err != nil {
		t.Fatalf("cp pull rename failed: %v", err)
	}
	fi, err := os.Stat(localRenamed)
	if err != nil || fi.IsDir() {
		t.Fatalf("expected regular file at %s, got fi=%v err=%v", localRenamed, fi, err)
	}
	data, _ := os.ReadFile(localRenamed)
	if string(data) != "single-file-body" {
		t.Fatalf("local renamed content = %q, want single-file-body", data)
	}

	if err := runCP(ctx, []string{"--hub", env.ts.URL, "--token", env.humanToken, "node-full:" + srcFile, "node-worker:" + remoteRenamed}, &out, &errBuf); err != nil {
		t.Fatalf("cp remoteA->remoteB rename failed: %v", err)
	}
	rfi, err := os.Stat(remoteRenamed)
	if err != nil || rfi.IsDir() {
		t.Fatalf("expected regular file at %s, got fi=%v err=%v", remoteRenamed, rfi, err)
	}
	rdata, _ := os.ReadFile(remoteRenamed)
	if string(rdata) != "single-file-body" {
		t.Fatalf("remote renamed content = %q, want single-file-body", rdata)
	}

	// 2. h8o sh -T <machine> with piped stdin script.
	out.Reset()
	errBuf.Reset()
	if err := runSh(ctx, []string{
		"--hub", env.ts.URL, "--token", env.humanToken,
		"-T", "node-full",
	}, strings.NewReader("echo piped-sh-ok\n"), &out, &errBuf); err != nil {
		t.Fatalf("runSh -T piped failed: %v (stderr=%q)", err, errBuf.String())
	}
	if strings.TrimSpace(out.String()) != "piped-sh-ok" {
		t.Fatalf("runSh -T stdout = %q, want piped-sh-ok", out.String())
	}

	// 3. h8o dial to unbound remote port with open blocking stdin returns error immediately (< 2s).
	lnClosed, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closedPort := lnClosed.Addr().(*net.TCPAddr).Port
	_ = lnClosed.Close()

	stdinR, stdinW := io.Pipe()
	defer stdinW.Close()
	dialDone := make(chan error, 1)
	go func() {
		dialDone <- runDial(ctx, []string{
			"--hub", env.ts.URL, "--token", env.humanToken,
			"node-full", strconv.Itoa(closedPort),
		}, stdinR, io.Discard, io.Discard)
	}()
	select {
	case err := <-dialDone:
		if err == nil {
			t.Fatal("expected error dialing refused remote port")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("runDial hung on refused port while stdin was open")
	}
}


