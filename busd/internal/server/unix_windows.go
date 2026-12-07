//go:build windows

package server

import (
	"errors"
	"net"
)

// SupportsUnixSocket reports whether this platform supports Unix domain sockets for busd.
func SupportsUnixSocket() bool { return false }

func listenUnixSocket(sockPath string) (net.Listener, error) {
	return nil, errors.New("unix domain sockets are not enabled on Windows; use --http-listen with --http-token")
}
