//go:build !windows

package main

import (
	"context"
	"errors"
	"os"
	"os/signal"
	"syscall"
	"time"
)

func notifyShutdownContext(parent context.Context) (context.Context, context.CancelFunc) {
	return signal.NotifyContext(parent, os.Interrupt, syscall.SIGTERM)
}

func isDirectParentPID(pid int) bool {
	return pid > 0 && os.Getppid() == pid
}

func isParentStillAlive(pid int, wasDirectParent bool) bool {
	if pid <= 0 {
		return false
	}
	if wasDirectParent && os.Getppid() != pid {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

func startParentWatchdog(ctx context.Context, parentPID int, interval time.Duration, onGone func()) {
	if parentPID <= 0 {
		return
	}
	if interval <= 0 {
		interval = 2 * time.Second
	}
	wasDirectParent := isDirectParentPID(parentPID)
	go func() {
		if !isParentStillAlive(parentPID, wasDirectParent) {
			onGone()
			return
		}
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if !isParentStillAlive(parentPID, wasDirectParent) {
					onGone()
					return
				}
			}
		}
	}()
}
