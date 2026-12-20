// Package testutil provides fixtures shared by Orbit's Go tests.
package testutil

import (
	"os"
	"path/filepath"
	"testing"
)

// TempDir leaves room for Unix socket names even with long test names.
// Git, SQLite and child processes can report the canonical macOS /private path.
func TempDir(t testing.TB) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "h8o-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(dir); err != nil {
			t.Error(err)
		}
	})
	path, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	return path
}
