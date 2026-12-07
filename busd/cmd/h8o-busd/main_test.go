package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestResolveCanonicalExecutable(t *testing.T) {
	exe := resolveCanonicalExecutable()
	if exe == "" {
		t.Fatalf("expected non-empty resolved executable path")
	}
	if !filepath.IsAbs(exe) {
		t.Fatalf("expected absolute path, got %q", exe)
	}
	if _, err := os.Stat(exe); err != nil {
		t.Fatalf("resolved executable %q does not exist: %v", exe, err)
	}
}
