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
	cachedSeedGitRepoOnce = sync.OnceValues(buildSeedGitRepo)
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

func buildSeedGitRepo() (string, error) {
	rootDir, err := runnerTestBinDir()
	if err != nil {
		return "", err
	}
	seedDir := filepath.Join(rootDir, "seed-git-repo")
	if err := os.MkdirAll(seedDir, 0o755); err != nil {
		return "", err
	}
	gitEnv := append(os.Environ(),
		"GIT_AUTHOR_NAME=Tester", "GIT_AUTHOR_EMAIL=tester@example.com",
		"GIT_COMMITTER_NAME=Tester", "GIT_COMMITTER_EMAIL=tester@example.com",
	)
	runG := func(args ...string) error {
		cmd := exec.Command("git", args...)
		cmd.Dir = seedDir
		cmd.Env = gitEnv
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("seed git %v: %w\n%s", args, err, string(out))
		}
		return nil
	}
	if err := runG("init", "-b", "main"); err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(seedDir, "app.go"), []byte("package main\n\nfunc main() {}\n"), 0o644); err != nil {
		return "", err
	}
	if err := runG("add", "."); err != nil {
		return "", err
	}
	if err := runG("commit", "-m", "initial"); err != nil {
		return "", err
	}
	return seedDir, nil
}

func copySeedGitRepo(t *testing.T, dstDir string) {
	t.Helper()
	seedDir, err := cachedSeedGitRepoOnce()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.CopyFS(dstDir, os.DirFS(seedDir)); err != nil {
		t.Fatalf("copy seed git repo: %v", err)
	}
}
