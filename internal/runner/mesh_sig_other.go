//go:build !unix

package runner

import (
	"os/exec"
	"strings"
)

func sendProcessGroupSignal(cmd *exec.Cmd, tree *managedProcessTree, sigName string) {
	switch strings.ToUpper(strings.TrimSpace(sigName)) {
	case "SIGINT", "INT", "SIGTERM", "TERM", "SIGHUP", "HUP", "SIGKILL", "KILL", "SIGQUIT", "QUIT":
		if tree != nil {
			tree.Terminate()
			return
		}
		if cmd != nil && cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
	}
}
