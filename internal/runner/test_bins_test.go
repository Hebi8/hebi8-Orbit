package runner_test

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
)

var (
	testBinDirMu sync.Mutex
	testBinDir   string

	cachedBusdBinOnce = sync.OnceValues(func() (string, error) {
		return buildCachedRunnerTestBin("busd", "h8o-busd", filepath.Join("..", "..", "busd"), "./cmd/h8o-busd", true)
	})
	cachedH8OBinOnce = sync.OnceValues(func() (string, error) {
		return buildCachedRunnerTestBin("cli", "h8o", "", "../../cmd/h8o", true)
	})
	cachedHubBinOnce = sync.OnceValues(func() (string, error) {
		return buildCachedRunnerTestBin("hub", "h8o-hub", "", "../../cmd/h8o-hub", false)
	})
)

func TestMain(m *testing.M) {
	code := m.Run()
	testBinDirMu.Lock()
	dir := testBinDir
	testBinDir = ""
	testBinDirMu.Unlock()
	if dir != "" {
		_ = os.RemoveAll(dir)
	}
	os.Exit(code)
}

func runnerTestBinDir() (string, error) {
	testBinDirMu.Lock()
	defer testBinDirMu.Unlock()
	if testBinDir != "" {
		return testBinDir, nil
	}
	dir, err := os.MkdirTemp("", "h8o-runner-testbin-*")
	if err != nil {
		return "", err
	}
	testBinDir = dir
	return dir, nil
}

func buildCachedRunnerTestBin(subDir, name, workDir, target string, cgoDisabled bool) (string, error) {
	rootDir, err := runnerTestBinDir()
	if err != nil {
		return "", err
	}
	dir := filepath.Join(rootDir, subDir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	binName := name
	if runtime.GOOS == "windows" {
		binName += ".exe"
	}
	outPath := filepath.Join(dir, binName)
	cmd := exec.Command("go", "build", "-o", outPath, target)
	if workDir != "" {
		cmd.Dir = workDir
	}
	if cgoDisabled {
		cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	}
	if out, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("build %s: %w\n%s", name, err, string(out))
	}
	return outPath, nil
}

func cachedBusdBin(t *testing.T) string {
	t.Helper()
	bin, err := cachedBusdBinOnce()
	if err != nil {
		t.Fatal(err)
	}
	return bin
}

func cachedH8OBin(t *testing.T) string {
	t.Helper()
	bin, err := cachedH8OBinOnce()
	if err != nil {
		t.Fatal(err)
	}
	return bin
}

func cachedHubBin(t *testing.T) string {
	t.Helper()
	bin, err := cachedHubBinOnce()
	if err != nil {
		t.Fatal(err)
	}
	return bin
}
