//go:build darwin

package runner

import (
	"bytes"
	"fmt"
	"os"
	"unsafe"

	"golang.org/x/sys/unix"
)

func openPTYPair(cols, rows int) (*os.File, *os.File, error) {
	ptmFD, err := unix.Open("/dev/ptmx", unix.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, nil, err
	}
	if _, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(ptmFD), uintptr(unix.TIOCPTYGRANT), 0); errno != 0 {
		_ = unix.Close(ptmFD)
		return nil, nil, fmt.Errorf("TIOCPTYGRANT: %w", errno)
	}
	if _, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(ptmFD), uintptr(unix.TIOCPTYUNLK), 0); errno != 0 {
		_ = unix.Close(ptmFD)
		return nil, nil, fmt.Errorf("TIOCPTYUNLK: %w", errno)
	}
	var nameBuf [128]byte
	if _, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(ptmFD), uintptr(unix.TIOCPTYGNAME), uintptr(unsafe.Pointer(&nameBuf[0]))); errno != 0 {
		_ = unix.Close(ptmFD)
		return nil, nil, fmt.Errorf("TIOCPTYGNAME: %w", errno)
	}
	end := bytes.IndexByte(nameBuf[:], 0)
	if end <= 0 {
		_ = unix.Close(ptmFD)
		return nil, nil, fmt.Errorf("TIOCPTYGNAME returned empty path")
	}
	slavePath := string(nameBuf[:end])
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
	t, err := unix.IoctlGetTermios(int(f.Fd()), unix.TIOCGETA)
	if err != nil {
		return false
	}
	return t.Lflag&unix.ICANON != 0
}
