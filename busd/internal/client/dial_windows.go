//go:build windows

package client

import (
	"context"
	"errors"
	"net"
	"net/http"
)

func newUnixTransport(sockPath string) http.RoundTripper {
	return &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return nil, errors.New("unix domain sockets are not supported on Windows; set ORBIT_BUS_URL or --url")
		},
	}
}
