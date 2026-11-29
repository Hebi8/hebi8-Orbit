//go:build windows

package main

import (
	"errors"
	"os/exec"
	"syscall"
	"time"
)

func setDetachedProcAttr(_ *exec.Cmd) {}

func waitForProcessExit(pid int, timeout time.Duration) error {
	if pid <= 0 {
		return errors.New("invalid pid")
	}
	h, err := syscall.OpenProcess(syscall.SYNCHRONIZE, false, uint32(pid))
	if errors.Is(err, syscall.Errno(87)) {
		return nil
	}
	if err != nil {
		return err
	}
	defer syscall.CloseHandle(h)
	ms := uint32(timeout.Milliseconds())
	if ms == 0 {
		ms = 1
	}
	status, err := syscall.WaitForSingleObject(h, ms)
	if err != nil {
		return err
	}
	if status != syscall.WAIT_OBJECT_0 {
		return errors.New("CLI did not exit before update timeout")
	}
	return nil
}
