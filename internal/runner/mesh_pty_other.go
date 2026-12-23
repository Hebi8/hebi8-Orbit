//go:build !linux && !darwin

package runner

import (
	"context"
	"os/exec"
	"runtime"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

func (r *Runner) handleMeshPTY(ctx context.Context, mc *protocol.MeshConn, spec protocol.MeshDialSpec) error {
	if len(spec.Argv) == 0 {
		if runtime.GOOS == "windows" {
			if _, err := exec.LookPath("powershell.exe"); err == nil {
				spec.Argv = []string{"powershell.exe", "-NoLogo"}
			} else {
				spec.Argv = []string{"cmd.exe"}
			}
		} else {
			spec.Argv = []string{"/bin/sh", "-i"}
		}
	}
	return r.handleMeshExec(ctx, mc, spec)
}
