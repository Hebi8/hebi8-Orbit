//go:build windows

package hub

import "os"

func busSupportsUnixSocket() bool { return false }

func busBinaryName() string { return "h8o-busd.exe" }

func signalBusGraceful(proc *os.Process) error {
	if proc == nil {
		return nil
	}
	return proc.Kill()
}

func signalBusPIDGraceful(pid int) error {
	if pid <= 0 || pid == os.Getpid() {
		return nil
	}
	p, err := os.FindProcess(pid)
	if err != nil {
		return err
	}
	return p.Kill()
}
