package protocol

import (
	"fmt"
	"net"
	"net/url"
	"strings"
)

// WebAuthnCompatibleOrigin validates and canonicalizes an origin URL for WebAuthn Passkey
// ceremonies and approval links. Loopback IP literals (127.0.0.1, ::1) and wildcard bind
// address 0.0.0.0 are rewritten to "localhost" preserving scheme and port.
// All other raw IP addresses and non-HTTPS non-localhost origins are rejected.
func WebAuthnCompatibleOrigin(raw string) (normOrigin string, rpID string, isHTTPS bool, err error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", "", false, fmt.Errorf("WebAuthn Passkey requires an HTTPS domain (e.g. Tailscale Serve *.ts.net) or localhost, not a raw IP address")
	}
	if !strings.Contains(trimmed, "://") {
		trimmed = "http://" + trimmed
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "", "", false, fmt.Errorf("invalid origin for WebAuthn Passkey")
	}
	scheme := strings.ToLower(u.Scheme)
	host := strings.Trim(u.Hostname(), "[]")
	port := u.Port()
	if host == "" {
		return "", "", false, fmt.Errorf("invalid origin host for WebAuthn Passkey")
	}
	if ip := net.ParseIP(host); ip != nil {
		if ip.IsLoopback() || ip.IsUnspecified() {
			host = "localhost"
		} else {
			return "", "", false, fmt.Errorf("WebAuthn Passkey requires an HTTPS domain (e.g. Tailscale Serve *.ts.net) or localhost, not a raw IP address (%s)", host)
		}
	}
	host = strings.ToLower(host)
	isLocalhost := host == "localhost"
	if scheme == "https" {
		out := "https://" + host
		if port != "" {
			out += ":" + port
		}
		return out, host, true, nil
	}
	if scheme == "http" && isLocalhost {
		out := "http://localhost"
		if port != "" {
			out += ":" + port
		}
		return out, "localhost", false, nil
	}
	return "", "", false, fmt.Errorf("WebAuthn Passkey requires an HTTPS domain (e.g. Tailscale Serve *.ts.net) or localhost")
}
