//go:build !windows

package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"
)

func lockCoreFile(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

func processIdentity(pid int) (string, error) {
	group, err := syscall.Getpgid(pid)
	if errors.Is(err, syscall.ESRCH) || (err == nil && group != pid) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	// Both Darwin and Linux ps expose the start time and full command line.
	cmd := exec.Command("/bin/ps", "-ww", "-p", strconv.Itoa(pid), "-o", "lstart=", "-o", "command=")
	cmd.Env = append(os.Environ(), "LC_ALL=C", "TZ=UTC")
	out, err := cmd.Output()
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 {
		return "", nil
	}
	return strings.TrimSpace(string(out)), err
}

func stopDetachedPID(rec managedPID) error {
	for i := 0; i < 70; i++ {
		current, err := processIdentity(rec.PID)
		if err != nil {
			return err
		}
		if current != rec.Identity {
			return nil
		}
		if i == 0 || i == 50 {
			signal := syscall.SIGTERM
			if i == 50 {
				signal = syscall.SIGKILL
			}
			if err := syscall.Kill(-rec.PID, signal); err != nil && !errors.Is(err, syscall.ESRCH) {
				return err
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	return fmt.Errorf("process %d did not stop", rec.PID)
}

func setChildProcGroup(cmd *exec.Cmd) { cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true} }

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
