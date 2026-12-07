//go:build windows

package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"
	"time"
)

const (
	processSynchronize = 0x00100000
	waitObject0        = 0x00000000
	waitTimeout        = 0x00000102
)

var (
	kernel32DLL             = syscall.NewLazyDLL("kernel32.dll")
	procOpenProcess         = kernel32DLL.NewProc("OpenProcess")
	procWaitForSingleObject = kernel32DLL.NewProc("WaitForSingleObject")
	procCloseHandle         = kernel32DLL.NewProc("CloseHandle")
)

func notifyShutdownContext(parent context.Context) (context.Context, context.CancelFunc) {
	return signal.NotifyContext(parent, os.Interrupt)
}

func isParentStillAlive(pid int, _ bool) bool {
	if pid <= 0 {
		return false
	}
	h, _, _ := procOpenProcess.Call(processSynchronize, 0, uintptr(uint32(pid)))
	if h == 0 {
		return false
	}
	defer procCloseHandle.Call(h)
	r1, _, _ := procWaitForSingleObject.Call(h, 0)
	return r1 == waitTimeout
}

// startParentWatchdog opens a single SYNCHRONIZE handle to parentPID once and waits on
// that kernel object until the process terminates, completely eliminating PID-reuse hazards.
func startParentWatchdog(ctx context.Context, parentPID int, interval time.Duration, onGone func()) {
	if parentPID <= 0 {
		return
	}
	h, _, _ := procOpenProcess.Call(processSynchronize, 0, uintptr(uint32(parentPID)))
	if h == 0 {
		go onGone()
		return
	}
	waitMs := uint32(250)
	if interval > 0 && interval < 250*time.Millisecond {
		if ms := uint32(interval / time.Millisecond); ms > 0 {
			waitMs = ms
		}
	}
	go func() {
		defer procCloseHandle.Call(h)
		for {
			if ctx.Err() != nil {
				return
			}
			r1, _, _ := procWaitForSingleObject.Call(h, uintptr(waitMs))
			if r1 == waitTimeout {
				continue
			}
			if ctx.Err() != nil {
				return
			}
			onGone()
			return
		}
	}()
}
