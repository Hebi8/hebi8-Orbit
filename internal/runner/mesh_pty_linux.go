//go:build linux

package runner

import (
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

func openPTYPair(cols, rows int) (*os.File, *os.File, error) {
	ptmFD, err := unix.Open("/dev/ptmx", unix.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, nil, err
	}
	if err := unix.IoctlSetPointerInt(ptmFD, unix.TIOCSPTLCK, 0); err != nil {
		_ = unix.Close(ptmFD)
		return nil, nil, fmt.Errorf("TIOCSPTLCK: %w", err)
	}
	n, err := unix.IoctlGetInt(ptmFD, unix.TIOCGPTN)
	if err != nil {
		_ = unix.Close(ptmFD)
		return nil, nil, fmt.Errorf("TIOCGPTN: %w", err)
	}
	slavePath := fmt.Sprintf("/dev/pts/%d", n)
	ptsFD, err := unix.Open(slavePath, unix.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	if err != nil {
		_ = unix.Close(ptmFD)
		return nil, nil, fmt.Errorf("open %s: %w", slavePath, err)
	}
	ptm := os.NewFile(uintptr(ptmFD), "/dev/ptmx")
	pts := os.NewFile(uintptr(ptsFD), slavePath)
	_ = setPTYWinsize(ptm, cols, rows)
	return ptm, pts, nil
}

func setPTYWinsize(f *os.File, cols, rows int) error {
	if f == nil || cols <= 0 || rows <= 0 {
		return nil
	}
	ws := &unix.Winsize{
		Row: uint16(rows),
		Col: uint16(cols),
	}
	return unix.IoctlSetWinsize(int(f.Fd()), unix.TIOCSWINSZ, ws)
}

func isPTYCanonMode(f *os.File) bool {
	if f == nil {
		return false
	}
	t, err := unix.IoctlGetTermios(int(f.Fd()), unix.TCGETS)
	if err != nil {
		return false
	}
	return t.Lflag&unix.ICANON != 0
}
