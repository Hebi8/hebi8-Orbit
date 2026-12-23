//go:build !linux && !darwin

package main

import "os"

func isTerminalFile(_ *os.File) bool {
	return false
}

func makeRawTerminal(_ *os.File) (func(), error) {
	return func() {}, nil
}

func getTerminalSize(_ *os.File) (cols, rows int, ok bool) {
	return 80, 24, false
}

func watchTerminalResize(_ func(cols, rows int)) func() {
	return func() {}
}
