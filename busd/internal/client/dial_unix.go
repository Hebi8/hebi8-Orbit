//go:build !windows

package client

import (
	"context"
	"net"
	"net/http"
)

func newUnixTransport(sockPath string) http.RoundTripper {
	return &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", sockPath)
		},
	}
}
