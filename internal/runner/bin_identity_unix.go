//go:build unix

package runner

import (
	"fmt"
	"os"
	"syscall"
)

func fileSystemIdentity(fi os.FileInfo) string {
	if fi == nil {
		return ""
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || st == nil {
		return ""
	}
	return fmt.Sprintf("dev=%d|ino=%d", uint64(st.Dev), uint64(st.Ino))
}
