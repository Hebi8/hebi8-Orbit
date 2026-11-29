package updater

import (
	"log"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"
)

// SystemdRestartExitCode is returned by systemd-supervised processes after a self-update
// so Restart=on-failure units restart cleanly while clean exits (e.g. handover demotion) stay stopped.
const SystemdRestartExitCode = 75

// SupervisionMode identifies the service manager supervising the current process.
type SupervisionMode string

const (
	SupervisionNone        SupervisionMode = "none"
	SupervisionSystemd     SupervisionMode = "systemd"
	SupervisionLaunchAgent SupervisionMode = "launchagent"
)

// DetectSupervision reports whether the process is supervised by systemd or a macOS LaunchAgent.
func DetectSupervision(goos string, getenv func(string) string) SupervisionMode {
	if getenv == nil {
		return SupervisionNone
	}
	if getenv("INVOCATION_ID") != "" {
		return SupervisionSystemd
	}
	if goos == "darwin" && strings.HasPrefix(getenv("XPC_SERVICE_NAME"), "io.github.hebi8.") {
		return SupervisionLaunchAgent
	}
	return SupervisionNone
}

// BuildRestartArgs removes any previous --update-restart-delay flags from origArgs
// and prepends a single normalized --update-restart-delay flag.
func BuildRestartArgs(origArgs []string, delay time.Duration) []string {
	cleaned := make([]string, 0, len(origArgs)+1)
	cleaned = append(cleaned, "--update-restart-delay="+delay.String())
	for i := 0; i < len(origArgs); i++ {
		arg := origArgs[i]
		if arg == "--" {
			cleaned = append(cleaned, origArgs[i:]...)
			break
		}
		if arg == "--update-restart-delay" || arg == "-update-restart-delay" {
			if i+1 < len(origArgs) {
				i++
			}
			continue
		}
		if strings.HasPrefix(arg, "--update-restart-delay=") || strings.HasPrefix(arg, "-update-restart-delay=") {
			continue
		}
		cleaned = append(cleaned, arg)
	}
	return cleaned
}

// RestartUpdatedProcess finishes a self-update restart after all locks, DB handles,
// and listeners have been released.
//   - Under systemd: returns SystemdRestartExitCode (75) without spawning a child.
//   - Under macOS LaunchAgent (KeepAlive=true): returns 0 without spawning a child.
//   - Interactive process: spawns origExe (resolved at startup before replacement)
//     with deduplicated --update-restart-delay and inherited stdout/stderr, then returns 0.
func RestartUpdatedProcess(origExe string, origArgs []string) int {
	switch DetectSupervision(runtime.GOOS, os.Getenv) {
	case SupervisionSystemd:
		return SystemdRestartExitCode
	case SupervisionLaunchAgent:
		return 0
	}
	if origExe == "" {
		log.Printf("update restart: original executable path unavailable")
		return 0
	}
	cmd := exec.Command(origExe, BuildRestartArgs(origArgs, 2*time.Second)...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		log.Printf("update restart: %v", err)
		return 0
	}
	if cmd.Process != nil {
		_ = cmd.Process.Release()
	}
	return 0
}
