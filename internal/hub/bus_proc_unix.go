//go:build !windows

package hub

import (
	"os"
	"syscall"
)

func busSupportsUnixSocket() bool { return true }

func busBinaryName() string { return "h8o-busd" }

func signalBusGraceful(proc *os.Process) error {
	if proc == nil {
		return nil
	}
	return proc.Signal(syscall.SIGTERM)
}

func signalBusPIDGraceful(pid int) error {
	if pid <= 0 || pid == os.Getpid() {
		return nil
	}
	return syscall.Kill(pid, syscall.SIGTERM)
}
