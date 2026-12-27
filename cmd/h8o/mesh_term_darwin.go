//go:build darwin

package main

import "golang.org/x/sys/unix"

const (
	termIoctlGetTermios = unix.TIOCGETA
	termIoctlSetTermios = unix.TIOCSETA
)
