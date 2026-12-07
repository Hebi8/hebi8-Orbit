//go:build windows

package hub_test

import "testing"

func testBusBinaryName() string { return "h8o-busd.exe" }

func assertBusSocketPresent(t *testing.T, _ string) {
	t.Helper()
}

func assertBusSocketRemoved(t *testing.T, _ string) {
	t.Helper()
}

func assertBusProcessExited(t *testing.T, _ int) {
	t.Helper()
}
