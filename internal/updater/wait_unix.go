//go:build !windows

package updater

import (
	"errors"
	"syscall"
	"time"
)

func waitForProcessExit(pid int, timeout time.Duration) error {
	if pid <= 0 {
		return errors.New("invalid pid")
	}
	deadline := time.Now().Add(timeout)
	for {
		err := syscall.Kill(pid, 0)
		if errors.Is(err, syscall.ESRCH) {
			return nil
		}
		if time.Now().After(deadline) {
			return errors.New("desktop did not exit before update timeout")
		}
		time.Sleep(100 * time.Millisecond)
	}
}
