//go:build windows

package runner

import (
	"testing"
	"time"
)

func waitProcessDead(t *testing.T, _ int, _ time.Duration) {
	t.Helper()
}
