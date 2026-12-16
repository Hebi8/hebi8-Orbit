package updater

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// StageAppBundle verifies the extracted code before either updater hands it off for restart.
func StageAppBundle(ctx context.Context, data []byte, stageDir string) (string, error) {
	bundle, err := ExtractAppBundle(data, stageDir)
	if err != nil {
		return "", err
	}
	if out, err := exec.CommandContext(ctx, "codesign", "--verify", "--deep", "--strict", bundle).CombinedOutput(); err != nil {
		return "", fmt.Errorf("app signature verification failed: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return bundle, nil
}

// ExtractAppBundle unpacks only the release app into a fresh sibling staging directory.
func ExtractAppBundle(data []byte, stageDir string) (string, error) {
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return "", err
	}
	const app = "hebi8-Orbit.app"
	var total uint64
	for _, f := range zr.File {
		name := strings.TrimSuffix(f.Name, "/")
		if name != path.Clean(name) || !filepath.IsLocal(name) || strings.ContainsAny(name, ":\\") {
			return "", fmt.Errorf("unsafe desktop ZIP entry %q", f.Name)
		}
		if name == "__MACOSX" || strings.HasPrefix(name, "__MACOSX/") || strings.HasPrefix(path.Base(name), "._") {
			continue
		}
		if name != app && !strings.HasPrefix(name, app+"/") {
			return "", fmt.Errorf("unexpected desktop ZIP entry %q", f.Name)
		}
		if f.FileInfo().IsDir() {
			continue
		}
		if !f.Mode().IsRegular() || name == app {
			return "", fmt.Errorf("unsafe desktop ZIP entry %q", f.Name)
		}
		if f.UncompressedSize64 > maxArchive-total {
			return "", errors.New("desktop ZIP entry too large")
		}
		total += f.UncompressedSize64
		dst := filepath.Join(stageDir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return "", err
		}
		perm := f.Mode().Perm()
		if perm == 0 {
			perm = 0o644
		}
		if strings.HasPrefix(name, app+"/Contents/MacOS/") || strings.HasPrefix(name, app+"/Contents/Resources/bin/") {
			perm |= 0o111
		}
		if err := extractAppFile(f, dst, perm); err != nil {
			return "", err
		}
	}
	bundle := filepath.Join(stageDir, app)
	for _, name := range []string{"Info.plist", "MacOS/h8o-client", "Resources/bin/h8o-hub", "Resources/bin/h8o-runner", "Resources/bin/h8o", "Resources/bin/h8o-busd"} {
		info, err := os.Stat(filepath.Join(bundle, "Contents", name))
		if err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
			return "", fmt.Errorf("incomplete app bundle: %s", name)
		}
	}
	return bundle, nil
}

func extractAppFile(f *zip.File, dst string, perm os.FileMode) error {
	src, err := f.Open()
	if err != nil {
		return err
	}
	defer src.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return err
	}
	n, err := io.Copy(out, io.LimitReader(src, int64(f.UncompressedSize64)+1))
	closeErr := out.Close()
	if err != nil {
		return err
	}
	if uint64(n) != f.UncompressedSize64 {
		return errors.New("ZIP size mismatch")
	}
	return closeErr
}

// CopyUpdateHelper puts a runnable copy outside the installation being replaced.
func CopyUpdateHelper(exe, pattern string) (string, error) {
	src, err := os.Open(exe)
	if err != nil {
		return "", err
	}
	defer src.Close()
	helper, err := os.CreateTemp("", pattern)
	if err != nil {
		return "", err
	}
	if _, err = io.Copy(helper, src); err == nil {
		err = helper.Chmod(0o700)
	}
	if closeErr := helper.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		_ = os.Remove(helper.Name())
		return "", err
	}
	return helper.Name(), nil
}

// SwapStaged replaces a bundle or standalone client, restoring the backup if installation fails.
func SwapStaged(target, staged string) error {
	bak := target + ".bak"
	if err := os.RemoveAll(bak); err != nil {
		return fmt.Errorf("remove previous backup: %w", err)
	}
	if err := os.Rename(target, bak); err != nil {
		return err
	}
	if err := os.Rename(staged, target); err != nil {
		if rollbackErr := os.Rename(bak, target); rollbackErr != nil {
			return fmt.Errorf("install: %w (rollback failed, backup at %s: %v)", err, bak, rollbackErr)
		}
		return err
	}
	_ = os.RemoveAll(bak)
	return nil
}

// RunDesktopUpdateHelper waits for the desktop to exit, installs the staged update and relaunches it.
func RunDesktopUpdateHelper(args []string) error {
	if len(args) < 3 {
		return errors.New("invalid helper arguments")
	}
	pid, err := strconv.Atoi(args[0])
	if err != nil || pid <= 0 {
		return errors.New("invalid desktop PID")
	}
	target, staged := args[1], args[2]
	stageDir := filepath.Dir(staged)
	if !strings.HasPrefix(filepath.Base(stageDir), ".h8o-desktop-") || filepath.Dir(stageDir) != filepath.Dir(target) {
		return errors.New("invalid update staging path")
	}
	if runtime.GOOS != "windows" {
		exe, err := os.Executable()
		if err != nil {
			return err
		}
		name := filepath.Base(exe)
		if !strings.HasPrefix(name, "h8o-desktop-helper-") && !strings.HasPrefix(name, "h8o-update-helper-") {
			return errors.New("invalid desktop helper executable")
		}
		_ = os.Remove(exe)
	}
	defer os.RemoveAll(stageDir)
	if err := waitForProcessExit(pid, 30*time.Second); err != nil {
		return err
	}
	if err := SwapStaged(target, staged); err != nil {
		return err
	}
	if strings.HasSuffix(target, ".app") {
		_ = exec.Command("xattr", "-dr", "com.apple.quarantine", target).Run()
		openArgs := []string{"-n", target}
		if len(args) > 3 {
			openArgs = append(openArgs, "--args")
			openArgs = append(openArgs, args[3:]...)
		}
		return exec.Command("open", openArgs...).Start()
	}
	return exec.Command(target, args[3:]...).Start()
}
