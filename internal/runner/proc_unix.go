//go:build unix

package runner

import (
	"errors"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"
)

const childWorkerNice = 10

func lowerChildProcessGroupPriority(cmd *exec.Cmd, pgid int) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	pid := cmd.Process.Pid
	if pid <= 0 || pid == os.Getpid() {
		return
	}
	selfPgrp := syscall.Getpgrp()
	if pgid > 0 && pgid != selfPgrp {
		if err := syscall.Setpriority(syscall.PRIO_PGRP, pgid, childWorkerNice); err == nil {
			return
		}
	}
	_ = syscall.Setpriority(syscall.PRIO_PROCESS, pid, childWorkerNice)
}

func setProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

func processGroupID(cmd *exec.Cmd) int {
	if cmd == nil || cmd.Process == nil {
		return 0
	}
	if pgid, err := syscall.Getpgid(cmd.Process.Pid); err == nil && pgid > 0 {
		return pgid
	}
	return cmd.Process.Pid
}

func killProcessGroupByID(cmd *exec.Cmd, pgid int) {
	if pgid > 0 {
		if err := syscall.Kill(-pgid, syscall.SIGTERM); errors.Is(err, syscall.ESRCH) {
			return
		}
		time.Sleep(100 * time.Millisecond)
		_ = syscall.Kill(-pgid, syscall.SIGKILL)
		return
	}
	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
}

func killProcessGroup(cmd *exec.Cmd) {
	killProcessGroupByID(cmd, processGroupID(cmd))
}

// managedProcessTree owns a started subprocess and its OS process group on Unix.
// Terminate is strictly single-shot idempotent and becomes a no-op after Release,
// preventing repeated signals against a recycled PGID.
type managedProcessTree struct {
	mu         sync.Mutex
	cmd        *exec.Cmd
	pgid       int
	terminated bool
	released   bool
	killFn     func() // optional test seam
}

func prepareManagedProcessTree(cmd *exec.Cmd) {
	setProcessGroup(cmd)
}

func startManagedProcessTree(cmd *exec.Cmd) (*managedProcessTree, error) {
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	pgid := processGroupID(cmd)
	lowerChildProcessGroupPriority(cmd, pgid)
	return &managedProcessTree{
		cmd:  cmd,
		pgid: pgid,
	}, nil
}

func (t *managedProcessTree) Terminate() {
	if t == nil {
		return
	}
	t.mu.Lock()
	if t.terminated || t.released {
		t.mu.Unlock()
		return
	}
	t.terminated = true
	cmd := t.cmd
	pgid := t.pgid
	killFn := t.killFn
	t.mu.Unlock()

	if killFn != nil {
		killFn()
		return
	}
	killProcessGroupByID(cmd, pgid)
}

func (t *managedProcessTree) Release() {
	if t == nil {
		return
	}
	t.mu.Lock()
	t.released = true
	t.mu.Unlock()
}
