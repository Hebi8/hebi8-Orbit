//go:build !windows

package hub_test

import (
	"os"
	"syscall"
	"testing"
)

func testBusBinaryName() string { return "h8o-busd" }

func assertBusSocketPresent(t *testing.T, sockPath string) {
	t.Helper()
	if sockPath == "" {
		t.Fatal("expected non-empty Unix socket_path on non-Windows")
	}
	if _, err := os.Stat(sockPath); err != nil {
		t.Fatalf("expected managed busd socket at %s: %v", sockPath, err)
	}
}

func assertBusSocketRemoved(t *testing.T, sockPath string) {
	t.Helper()
	if sockPath == "" {
		return
	}
	if _, err := os.Stat(sockPath); !os.IsNotExist(err) {
		t.Fatalf("expected busd socket %s to be removed on shutdown, err=%v", sockPath, err)
	}
}

func assertBusProcessExited(t *testing.T, pid int) {
	t.Helper()
	if err := syscall.Kill(pid, 0); err == nil {
		t.Fatalf("expected managed h8o-busd pid %d to have exited after Hub Shutdown", pid)
	}
}
