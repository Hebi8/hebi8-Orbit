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

// SanitizeChildEnv removes macOS malloc debug variables that cause noisy warnings or
// overhead when inherited by long-lived child daemons (e.g. MallocStackLogging*).
func SanitizeChildEnv(env []string) []string {
	out := make([]string, 0, len(env))
	for _, kv := range env {
		key := kv
		if idx := strings.IndexByte(kv, '='); idx >= 0 {
			key = kv[:idx]
		}
		if strings.HasPrefix(key, "MallocStackLogging") {
			continue
		}
		out = append(out, kv)
	}
	return out
}

// SelectNewerBinary picks the highest-versioned existing binary among cands via CompareVersion
// (breaking ties by newer mtime when both report versions). When at most one distinct candidate
// exists, it returns immediately without invoking probeVersion.
func SelectNewerBinary(cands []string, probeVersion func(string) string) (string, bool) {
	type candEntry struct {
		path string
		info os.FileInfo
	}
	var existing []candEntry
	for _, c := range cands {
		if strings.TrimSpace(c) == "" {
			continue
		}
		fi, err := os.Stat(c)
		if err != nil || fi.IsDir() {
			continue
		}
		dup := false
		for _, prev := range existing {
			if os.SameFile(prev.info, fi) {
				dup = true
				break
			}
		}
		if !dup {
			existing = append(existing, candEntry{path: c, info: fi})
		}
	}
	if len(existing) == 0 {
		return "", false
	}
	if len(existing) == 1 || probeVersion == nil {
		return existing[0].path, true
	}
	best := existing[0]
	bestVer := probeVersion(best.path)
	for _, cur := range existing[1:] {
		curVer := probeVersion(cur.path)
		if cmp, ok := CompareVersion(curVer, bestVer); ok {
			if cmp > 0 || (cmp == 0 && cur.info.ModTime().After(best.info.ModTime())) {
				best, bestVer = cur, curVer
			}
			continue
		}
		if bestVer == "" && curVer != "" {
			best, bestVer = cur, curVer
		}
	}
	return best.path, true
}

// RestartUpdatedProcess finishes a self-update restart after all locks, DB handles,
// and listeners have been released.
//   - Under systemd or macOS LaunchAgent (KeepAlive.SuccessfulExit=false): returns
//     SystemdRestartExitCode (75) without spawning a child so the supervisor respawns cleanly.
//   - Interactive process: spawns origExe (resolved at startup before replacement)
//     with deduplicated --update-restart-delay, sanitized env, and inherited stdout/stderr, then returns 0.
func RestartUpdatedProcess(origExe string, origArgs []string) int {
	switch DetectSupervision(runtime.GOOS, os.Getenv) {
	case SupervisionSystemd, SupervisionLaunchAgent:
		return SystemdRestartExitCode
	}
	if origExe == "" {
		log.Printf("update restart: original executable path unavailable")
		return 0
	}
	cmd := exec.Command(origExe, BuildRestartArgs(origArgs, 2*time.Second)...)
	cmd.Env = SanitizeChildEnv(os.Environ())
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
