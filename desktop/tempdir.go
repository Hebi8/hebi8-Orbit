package main

import (
	"fmt"
	"os"
	"path/filepath"
)

func writableTempDir(dir string) bool {
	if !filepath.IsAbs(dir) {
		return false
	}
	info, err := os.Stat(dir)
	if err != nil || !info.IsDir() {
		return false
	}
	f, err := os.CreateTemp(dir, "orbit-tmp-check-*")
	if err != nil {
		return false
	}
	name := f.Name()
	_ = f.Close()
	_ = os.Remove(name)
	return true
}

// ensureTempDir repairs stale macOS launcher TMPDIR values before spawning apps or processes.
func ensureTempDir() (string, error) {
	current := os.Getenv("TMPDIR")
	if writableTempDir(current) {
		return current, nil
	}
	candidates := []string{os.TempDir(), "/tmp"}
	if filepath.IsAbs(current) {
		candidates = append([]string{filepath.Dir(filepath.Clean(current))}, candidates...)
	}
	for _, candidate := range candidates {
		if writableTempDir(candidate) {
			if err := os.Setenv("TMPDIR", candidate); err != nil {
				return "", err
			}
			return candidate, nil
		}
	}
	return "", fmt.Errorf("no writable temporary directory")
}
