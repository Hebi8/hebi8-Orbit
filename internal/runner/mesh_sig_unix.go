//go:build unix

package runner

import (
	"os/exec"
	"strings"
	"syscall"
)

func sendProcessGroupSignal(cmd *exec.Cmd, tree *managedProcessTree, sigName string) {
	var sig syscall.Signal
	switch strings.ToUpper(strings.TrimSpace(sigName)) {
	case "SIGINT", "INT":
		sig = syscall.SIGINT
	case "SIGTERM", "TERM":
		sig = syscall.SIGTERM
	case "SIGHUP", "HUP":
		sig = syscall.SIGHUP
	case "SIGKILL", "KILL":
		sig = syscall.SIGKILL
	case "SIGQUIT", "QUIT":
		sig = syscall.SIGQUIT
	default:
		return
	}
	if tree != nil && tree.pgid > 0 {
		_ = syscall.Kill(-tree.pgid, sig)
		return
	}
	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Signal(sig)
	}
}
