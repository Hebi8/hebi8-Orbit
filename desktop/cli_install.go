package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

// CLIStatus describes whether the `h8o` CLI is installed and where it resolves.
type CLIStatus struct {
	Installed bool   `json:"cliInstalled"`
	Path      string `json:"cliPath,omitempty"`
	Bundled   bool   `json:"cliBundled,omitempty"`
}

func cliBinaryName() string {
	if runtime.GOOS == "windows" {
		return "h8o.exe"
	}
	return "h8o"
}

func isExecutableFile(info os.FileInfo) bool {
	if info == nil || info.IsDir() {
		return false
	}
	if runtime.GOOS != "windows" && info.Mode().Perm()&0o111 == 0 {
		return false
	}
	return true
}

func bundledCLIPath(executable string) string {
	if strings.TrimSpace(executable) == "" {
		return ""
	}
	return filepath.Clean(filepath.Join(filepath.Dir(executable), "..", "Resources", "bin", cliBinaryName()))
}

func sameResolvedPath(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	ra, errA := filepath.EvalSymlinks(a)
	if errA != nil {
		ra = filepath.Clean(a)
	}
	rb, errB := filepath.EvalSymlinks(b)
	if errB != nil {
		rb = filepath.Clean(b)
	}
	return ra == rb
}

// inspectCLIStatus checks for an installed executable `h8o` binary without modifying the filesystem,
// and reports Bundled=true ONLY when the discovered binary resolves to the app's own bundled CLI.
func inspectCLIStatus(executable, home string, lookPath func(string) (string, error)) CLIStatus {
	name := cliBinaryName()
	bundled := bundledCLIPath(executable)
	if strings.TrimSpace(home) != "" {
		localLink := filepath.Join(home, ".local", "bin", name)
		if info, err := os.Stat(localLink); err == nil && isExecutableFile(info) {
			return CLIStatus{
				Installed: true,
				Path:      localLink,
				Bundled:   bundled != "" && sameResolvedPath(localLink, bundled),
			}
		}
	}
	if lookPath != nil {
		if found, err := lookPath(name); err == nil && strings.TrimSpace(found) != "" {
			if info, statErr := os.Stat(found); statErr == nil && isExecutableFile(info) {
				return CLIStatus{
					Installed: true,
					Path:      found,
					Bundled:   bundled != "" && sameResolvedPath(found, bundled),
				}
			}
		}
	}
	return CLIStatus{Installed: false}
}

func checkInstalledCLI() CLIStatus {
	exe, _ := os.Executable()
	home, _ := os.UserHomeDir()
	return inspectCLIStatus(exe, home, exec.LookPath)
}

// installCLILink links only the bundled CLI; an unrelated existing command is preserved.
func installCLILink(executable, home string) error {
	name := cliBinaryName()
	bin := filepath.Clean(filepath.Join(filepath.Dir(executable), "..", "Resources", "bin", name))
	if info, err := os.Stat(bin); err != nil || info.IsDir() {
		return fmt.Errorf("bundled h8o command not found")
	}
	dir := filepath.Join(home, ".local", "bin")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	link := filepath.Join(dir, name)
	if target, err := os.Readlink(link); err == nil {
		if target == bin {
			return nil
		}
		return fmt.Errorf("h8o link already points to another command")
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("h8o command already exists")
	}
	return os.Symlink(bin, link)
}

func installBundledCLI() error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	return installCLILink(exe, home)
}
