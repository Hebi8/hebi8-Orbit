package hub

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
	"github.com/Hebi8/hebi8-Orbit/internal/updater"
)

// SetFencedForTest toggles the Hub handover fence flag in integration tests to verify
// WakeClaimLoop pause/resume behavior across handover rollbacks. When fencing, it drains
// admitted writeGate holders (matching handleHubHandover).
func (s *Server) SetFencedForTest(fenced bool) {
	s.fenced.Store(fenced)
	if fenced {
		s.writeGate.Lock()
		s.writeGate.Unlock()
	}
}

func (s *Server) SettleTerminalAttemptForTest(ctx context.Context, taskID, attemptID string, state protocol.AttemptState) {
	s.settleTerminalAttempt(ctx, terminalAttemptEvent{
		TaskID:    taskID,
		AttemptID: attemptID,
		State:     state,
	})
}

var (
	sharedFixtureRootMu sync.RWMutex
	sharedFixtureRoot   string
	sharedBusdOnce      sync.Once
	sharedBusdPath      string
	sharedBusdErr       error
)

// SetSharedTestFixtureRootForTest sets the process-wide temp directory owned by TestMain
// so shared immutable test binaries never call t.TempDir() inside sync.Once.
func SetSharedTestFixtureRootForTest(dir string) {
	sharedFixtureRootMu.Lock()
	sharedFixtureRoot = dir
	sharedFixtureRootMu.Unlock()
}

func sharedTestBusBinaryName() string {
	if runtime.GOOS == "windows" {
		return "h8o-busd.exe"
	}
	return "h8o-busd"
}

// BuildSharedBusdBinaryForTest builds ./cmd/h8o-busd at most once per test binary
// into an isolated busd/ subdirectory and returns its path.
func BuildSharedBusdBinaryForTest(t *testing.T) string {
	t.Helper()
	sharedBusdOnce.Do(func() {
		sharedFixtureRootMu.RLock()
		root := sharedFixtureRoot
		sharedFixtureRootMu.RUnlock()
		if root == "" {
			var err error
			root, err = os.MkdirTemp("", "h8o-hub-busd-")
			if err != nil {
				sharedBusdErr = err
				return
			}
		}
		busdDir := filepath.Join(root, "busd")
		if err := os.MkdirAll(busdDir, 0o755); err != nil {
			sharedBusdErr = err
			return
		}
		path := filepath.Join(busdDir, sharedTestBusBinaryName())
		cmd := exec.Command("go", "build", "-o", path, "./cmd/h8o-busd")
		cmd.Dir = filepath.Join("..", "..", "busd")
		cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
		if out, err := cmd.CombinedOutput(); err != nil {
			sharedBusdErr = &busdBuildError{err: err, out: string(out)}
			return
		}
		sharedBusdPath = path
	})
	if sharedBusdErr != nil {
		t.Fatalf("build h8o-busd: %v", sharedBusdErr)
	}
	return sharedBusdPath
}

type busdBuildError struct {
	err error
	out string
}

func (e *busdBuildError) Error() string {
	return e.err.Error() + "\n" + e.out
}

func TestBusCompanionSelfHealAndDevSkip(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("unix companion self-heal test")
	}

	// Reuse the shared h8o-busd binary so the self-healed BusBridge actually starts and becomes healthy.
	busdBytes, err := os.ReadFile(BuildSharedBusdBinaryForTest(t))
	if err != nil {
		t.Fatal(err)
	}

	version := "v0.9.1"
	assetName := updater.AssetName("core", version, runtime.GOOS, runtime.GOARCH)
	archive := buildHubTestTar(map[string]string{
		"release/h8o-hub":  "hub-bin",
		"release/h8o-busd": string(busdBytes),
	})
	sum := sha256.Sum256(archive)
	sha := hex.EncodeToString(sum[:])

	assetPath := "/Hebi8/hebi8-Orbit/releases/download/" + version + "/" + assetName
	sumsPath := "/Hebi8/hebi8-Orbit/releases/download/" + version + "/SHA256SUMS.txt"

	var hits atomic.Int32
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		switch r.URL.Path {
		case sumsPath:
			_, _ = w.Write([]byte(sha + "  " + assetName + "\n"))
		case assetPath:
			_, _ = w.Write(archive)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer mock.Close()

	// 1. Dev build MUST silently skip companion self-heal without hitting the network.
	devInstallDir := t.TempDir()
	devHubExe := filepath.Join(devInstallDir, "h8o-hub")
	if err := os.WriteFile(devHubExe, []byte("fake-hub"), 0o755); err != nil {
		t.Fatal(err)
	}
	devDataDir, err := os.MkdirTemp("", "h8ohealdev*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(devDataDir) })

	devCtx, devCancel := context.WithCancel(context.Background())
	devSt, err := store.Open(devCtx, filepath.Join(devDataDir, "orbit.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	devSrv, err := NewServer(devCtx, ServerOptions{
		HubVersion: "0.2.0-dev",
		Executable: devHubExe,
		HubConfig: protocol.HubConfig{
			ListenAddr: "127.0.0.1:0",
			DataDir:    devDataDir,
			DevOpen:    true,
		},
		Store: devSt,
	})
	if err != nil {
		t.Fatal(err)
	}
	devSrv.updates.client = updater.Client{BaseURL: mock.URL, HTTP: mock.Client()}
	var devWG sync.WaitGroup
	devSrv.StartMaintenance(devCtx, &devWG)
	devCancel()
	devSrv.Shutdown()
	devWG.Wait()
	_ = devSt.Close()

	if hits.Load() != 0 {
		t.Fatalf("expected dev build to skip self-heal with 0 network requests, got %d", hits.Load())
	}
	if _, err := os.Stat(filepath.Join(devInstallDir, "h8o-busd")); !os.IsNotExist(err) {
		t.Fatalf("expected dev build not to install h8o-busd, err=%v", err)
	}

	// 2. Standalone release h8o-hub missing sibling h8o-busd MUST download, verify SHA-256,
	//    install sibling h8o-busd, and automatically bring BusBridge online.
	relInstallDir := t.TempDir()
	relHubExe := filepath.Join(relInstallDir, "h8o-hub")
	if err := os.WriteFile(relHubExe, []byte("fake-hub"), 0o755); err != nil {
		t.Fatal(err)
	}
	relDataDir, err := os.MkdirTemp("", "h8ohealrel*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(relDataDir) })

	relCtx, relCancel := context.WithCancel(context.Background())
	relSt, err := store.Open(relCtx, filepath.Join(relDataDir, "orbit.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	relSrv, err := NewServer(relCtx, ServerOptions{
		HubVersion: version,
		Executable: relHubExe,
		HubConfig: protocol.HubConfig{
			ListenAddr: "127.0.0.1:0",
			DataDir:    relDataDir,
			DevOpen:    true,
		},
		Store: relSt,
	})
	if err != nil {
		t.Fatal(err)
	}
	relSrv.updates.client = updater.Client{BaseURL: mock.URL, HTTP: mock.Client()}

	var relWG sync.WaitGroup
	relSrv.StartMaintenance(relCtx, &relWG)
	defer func() {
		relCancel()
		relSrv.Shutdown()
		relWG.Wait()
		_ = relSt.Close()
	}()

	deadline := time.Now().Add(25 * time.Second)
	for time.Now().Before(deadline) {
		if relSrv.BusBridge().Enabled() {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if !relSrv.BusBridge().Enabled() {
		t.Fatal("expected BusBridge to auto-enable after companion h8o-busd self-heal")
	}
	if fi, err := os.Stat(filepath.Join(relInstallDir, "h8o-busd")); err != nil || fi.IsDir() {
		t.Fatalf("expected sibling h8o-busd installed at %s: %v", relInstallDir, err)
	}
	h, err := relSrv.BusBridge().Healthz(context.Background())
	if err != nil || h.Status != "ok" || h.InstanceID == "" {
		t.Fatalf("expected healthy self-healed busd with instance_id, got %+v err=%v", h, err)
	}
}
