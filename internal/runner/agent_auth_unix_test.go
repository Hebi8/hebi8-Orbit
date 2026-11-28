//go:build unix

package runner

import (
	"errors"
	"fmt"
	"os"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
)

func waitProcessDead(t *testing.T, pid int, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		err := syscall.Kill(pid, 0)
		if errors.Is(err, syscall.ESRCH) {
			return
		}
		if runtime.GOOS == "linux" {
			if status, rerr := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid)); rerr == nil {
				if strings.Contains(string(status), "State:\tZ") {
					return
				}
			} else if os.IsNotExist(rerr) {
				return
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("process %d is still alive after %s (orphan process leak)", pid, timeout)
}
