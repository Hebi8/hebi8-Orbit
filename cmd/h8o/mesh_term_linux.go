//go:build linux

package main

import "golang.org/x/sys/unix"

const (
	termIoctlGetTermios = unix.TCGETS
	termIoctlSetTermios = unix.TCSETS
)
