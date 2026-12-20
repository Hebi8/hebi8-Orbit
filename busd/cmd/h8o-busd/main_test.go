package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func TestResolveCanonicalExecutable(t *testing.T) {
	exe := resolveCanonicalExecutable()
	if exe == "" {
		t.Fatalf("expected non-empty resolved executable path")
	}
	if !filepath.IsAbs(exe) {
		t.Fatalf("expected absolute path, got %q", exe)
	}
	if _, err := os.Stat(exe); err != nil {
		t.Fatalf("resolved executable %q does not exist: %v", exe, err)
	}
}

func TestParentWatchdogTriggersWhenTargetExits(t *testing.T) {
	// Spawn a short-lived helper process that exits immediately when closed, then reap it.
	cmd := exec.Command("sh", "-c", "sleep 0.15")
	if err := cmd.Start(); err != nil {
		t.Skipf("sh unavailable: %v", err)
	}
	targetPID := cmd.Process.Pid

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	goneCh := make(chan struct{}, 1)
	startParentWatchdog(ctx, targetPID, 25*time.Millisecond, func() {
		select {
		case goneCh <- struct{}{}:
		default:
		}
	})

	// Wait and reap the watched process so PID disappears cleanly.
	if err := cmd.Wait(); err != nil {
		t.Fatalf("helper process exit: %v", err)
	}

	select {
	case <-goneCh:
	case <-time.After(2 * time.Second):
		t.Fatalf("expected parent watchdog to trigger after pid %d exited", targetPID)
	}
}

func TestCmdUpParentPIDExitsGracefullyWhenParentMissing(t *testing.T) {
	// Spawn and immediately reap a short process to get a guaranteed-dead PID.
	cmd := exec.Command("sh", "-c", "exit 0")
	if err := cmd.Start(); err != nil {
		t.Skipf("sh unavailable: %v", err)
	}
	deadPID := cmd.Process.Pid
	_ = cmd.Wait()

	// Ensure deadPID is not alive before starting cmdUp.
	if isParentStillAlive(deadPID, false) {
		t.Skipf("pid %d was immediately reused", deadPID)
	}

	dir, err := os.MkdirTemp("", "bus-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	dbPath := filepath.Join(dir, "bus.db")
	sockPath := filepath.Join(dir, "bus.sock")

	errCh := make(chan error, 1)
	go func() {
		errCh <- cmdUp([]string{"--db", dbPath, "--socket", sockPath, "--parent-pid", intToStr(deadPID)})
	}()

	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("expected clean shutdown when parent pid is dead, got: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("cmdUp did not shut down cleanly when parent pid %d was gone", deadPID)
	}

	// Verify socket was cleaned up on graceful shutdown.
	if _, err := os.Stat(sockPath); err == nil {
		t.Fatalf("expected socket %s to be removed on shutdown", sockPath)
	}
}

func intToStr(v int) string {
	if v == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	return string(buf[i:])
}
