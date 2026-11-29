//go:build windows

package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"syscall"
	"time"
)

func lockCoreFile(path string) (*os.File, error) {
	p, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	h, err := syscall.CreateFile(p, syscall.GENERIC_READ|syscall.GENERIC_WRITE, 0, nil, syscall.OPEN_ALWAYS, syscall.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(h), path), nil
}

func creationTime(h syscall.Handle) (string, error) {
	var start, end, kernel, user syscall.Filetime
	err := syscall.GetProcessTimes(h, &start, &end, &kernel, &user)
	return fmt.Sprint(start.Nanoseconds()), err
}
func processIdentity(pid int) (string, error) {
	h, err := syscall.OpenProcess(syscall.PROCESS_QUERY_INFORMATION, false, uint32(pid))
	if errors.Is(err, syscall.Errno(87)) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	defer syscall.CloseHandle(h)
	return creationTime(h)
}
func stopDetachedPID(rec managedPID) error {
	h, err := syscall.OpenProcess(syscall.PROCESS_QUERY_INFORMATION|syscall.PROCESS_TERMINATE|syscall.SYNCHRONIZE, false, uint32(rec.PID))
	if errors.Is(err, syscall.Errno(87)) {
		return nil
	}
	if err != nil {
		return err
	}
	defer syscall.CloseHandle(h)
	got, err := creationTime(h)
	if err != nil || got != rec.Identity {
		return err
	}
	if err = syscall.TerminateProcess(h, 1); err != nil {
		return err
	}
	status, err := syscall.WaitForSingleObject(h, 5000)
	if err == nil && status != syscall.WAIT_OBJECT_0 {
		return fmt.Errorf("process %d did not stop", rec.PID)
	}
	return err
}
func setChildProcGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: syscall.CREATE_NEW_PROCESS_GROUP}
}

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
		return errors.New("desktop did not exit before update timeout")
	}
	return nil
}
