package runner

import (
	"fmt"
	"os"
	"path/filepath"
)

// executableFingerprint computes a stable on-disk identity fingerprint for binPath so
// atomic in-place replacements (rename + write + unlink) or symlink target updates
// invalidate cached driver launch signatures and ACP capability probes.
// Returns ("", false) when binPath cannot be stat'd (e.g. transient ENOENT during replacement).
func executableFingerprint(binPath string) (string, bool) {
	if binPath == "" {
		return "", false
	}
	resolved := filepath.Clean(binPath)
	if target, err := filepath.EvalSymlinks(binPath); err == nil && target != "" {
		resolved = target
	}
	fi, err := os.Stat(resolved)
	if err != nil {
		return "", false
	}
	id := fmt.Sprintf("%s|size=%d|mtime=%d", resolved, fi.Size(), fi.ModTime().UnixNano())
	if extra := fileSystemIdentity(fi); extra != "" {
		id += "|" + extra
	}
	return id, true
}
