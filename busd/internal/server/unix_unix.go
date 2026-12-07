//go:build !windows

package server

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"time"

	"github.com/Hebi8/hebi8-Orbit/busd/internal/client"
)

// SupportsUnixSocket reports whether this platform supports Unix domain sockets for busd.
func SupportsUnixSocket() bool { return true }

func listenUnixSocket(sockPath string) (net.Listener, error) {
	dir := filepath.Dir(sockPath)
	_, statErr := os.Stat(dir)
	dirExisted := statErr == nil
	if !dirExisted {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, fmt.Errorf("create socket dir %s: %w", dir, err)
		}
		_ = os.Chmod(dir, 0o700)
	} else if isDefaultBusdDir(dir) {
		_ = os.Chmod(dir, 0o700)
	}

	if fi, err := os.Lstat(sockPath); err == nil {
		if fi.Mode()&os.ModeSocket == 0 {
			return nil, fmt.Errorf("refusing to overwrite non-socket file at %s", sockPath)
		}
		if conn, dialErr := net.DialTimeout("unix", sockPath, 200*time.Millisecond); dialErr == nil {
			_ = conn.Close()
			return nil, fmt.Errorf("unix socket %s is already in use by another process", sockPath)
		}
		if err := os.Remove(sockPath); err != nil {
			return nil, fmt.Errorf("remove stale socket %s: %w", sockPath, err)
		}
	}

	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		return nil, fmt.Errorf("listen unix %s: %w", sockPath, err)
	}
	if err := os.Chmod(sockPath, 0o600); err != nil {
		_ = ln.Close()
		return nil, fmt.Errorf("chmod unix socket %s: %w", sockPath, err)
	}
	return ln, nil
}

func isDefaultBusdDir(dir string) bool {
	absDir, err1 := filepath.Abs(dir)
	absDef, err2 := filepath.Abs(client.DefaultDataDir())
	if err1 != nil || err2 != nil {
		return false
	}
	return filepath.Clean(absDir) == filepath.Clean(absDef)
}
