//go:build unix

package runner

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
)

func readProcessNice(which, who int) (int, error) {
	raw, err := syscall.Getpriority(which, who)
	if err != nil {
		return 0, err
	}
	if runtime.GOOS == "linux" {
		return 20 - raw, nil
	}
	return raw, nil
}

func TestManagedProcessTreeLowersChildPriorityOnly(t *testing.T) {
	t.Parallel()

	selfPID := os.Getpid()
	selfPgrp := syscall.Getpgrp()
	parentProcBefore, err := readProcessNice(syscall.PRIO_PROCESS, selfPID)
	if err != nil {
		t.Fatalf("read parent process nice: %v", err)
	}
	parentPgrpBefore, err := readProcessNice(syscall.PRIO_PGRP, selfPgrp)
	if err != nil {
		t.Fatalf("read parent pgrp nice: %v", err)
	}

	cmd := exec.Command("sleep", "5")
	prepareManagedProcessTree(cmd)
	tree, err := startManagedProcessTree(cmd)
	if err != nil {
		t.Fatalf("startManagedProcessTree: %v", err)
	}
	defer func() {
		tree.Terminate()
		_ = cmd.Wait()
		tree.Release()
	}()

	childNice, err := readProcessNice(syscall.PRIO_PROCESS, cmd.Process.Pid)
	if err != nil {
		t.Fatalf("read child process nice: %v", err)
	}
	wantNice := childWorkerNice
	if parentProcBefore > wantNice {
		wantNice = parentProcBefore
	}
	if childNice != wantNice {
		t.Fatalf("expected child nice=%d, got %d (parent nice=%d)", wantNice, childNice, parentProcBefore)
	}

	childPgrpNice, err := readProcessNice(syscall.PRIO_PGRP, tree.pgid)
	if err != nil {
		t.Fatalf("read child pgrp nice: %v", err)
	}
	if childPgrpNice != wantNice {
		t.Fatalf("expected child pgrp %d nice=%d, got %d", tree.pgid, wantNice, childPgrpNice)
	}

	parentProcAfter, err := readProcessNice(syscall.PRIO_PROCESS, selfPID)
	if err != nil {
		t.Fatalf("re-read parent process nice: %v", err)
	}
	parentPgrpAfter, err := readProcessNice(syscall.PRIO_PGRP, selfPgrp)
	if err != nil {
		t.Fatalf("re-read parent pgrp nice: %v", err)
	}
	if parentProcAfter != parentProcBefore || parentPgrpAfter != parentPgrpBefore {
		t.Fatalf("parent priority changed: proc %d->%d pgrp %d->%d",
			parentProcBefore, parentProcAfter, parentPgrpBefore, parentPgrpAfter)
	}
}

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
