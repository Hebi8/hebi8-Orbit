package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/updater"
)

func runUpdate(ctx context.Context, args []string, out io.Writer) error {
	if len(args) > 0 {
		return errors.New("usage: h8o update")
	}
	exe, err := updater.ResolveExecutable("")
	if err != nil {
		return err
	}
	return updateCLI(ctx, &updater.Client{}, exe, out)
}

func updateCLI(ctx context.Context, client *updater.Client, exe string, out io.Writer) error {
	realExe, err := updater.ResolveExecutable(exe)
	if err != nil {
		return err
	}
	if updater.InAppBundle(realExe) {
		return errors.New("h8o is managed by a macOS app bundle; update through the Orbit desktop app or Settings panel")
	}
	rel, err := client.Latest(ctx)
	if err != nil {
		return err
	}
	if cmp, ok := updater.CompareVersion(Version, rel.Tag); ok && cmp >= 0 {
		_, _ = fmt.Fprintf(out, "h8o %s is up to date\n", Version)
		return nil
	}
	asset, err := updater.SelectAsset(rel, "core", runtime.GOOS, runtime.GOARCH)
	if err != nil {
		return err
	}
	data, _, err := client.DownloadVerified(ctx, asset.URL, rel.ChecksumsURL, asset.Name)
	if err != nil {
		return err
	}
	if runtime.GOOS != "windows" {
		if filepath.Base(realExe) != "h8o" {
			return errors.New("CLI executable is not h8o")
		}
		if err = updater.InstallBinaries(data, asset.Name, filepath.Dir(realExe), "h8o"); err != nil {
			return err
		}
		_, _ = fmt.Fprintf(out, "h8o updated to %s\n", rel.Tag)
		return nil
	}
	if filepath.Base(realExe) != "h8o.exe" {
		return errors.New("CLI executable is not h8o.exe")
	}
	stageDir, err := os.MkdirTemp(filepath.Dir(realExe), ".h8o-cli-update-")
	if err != nil {
		return err
	}
	cleanupStage := true
	defer func() {
		if cleanupStage {
			_ = os.RemoveAll(stageDir)
		}
	}()
	if err = updater.Extract(data, asset.Name, stageDir); err != nil {
		return err
	}
	var binary string
	err = filepath.WalkDir(stageDir, func(p string, d os.DirEntry, e error) error {
		if e != nil {
			return e
		}
		if !d.IsDir() && d.Name() == "h8o.exe" {
			binary = p
		}
		return nil
	})
	if err != nil || binary == "" {
		return errors.New("Windows CLI binary missing")
	}
	staged := filepath.Join(stageDir, "h8o.exe")
	if binary != staged {
		b, e := os.ReadFile(binary)
		if e != nil {
			return e
		}
		if e = os.WriteFile(staged, b, 0o755); e != nil {
			return e
		}
	}
	helper, err := os.CreateTemp("", "h8o-cli-helper-*.exe")
	if err != nil {
		return err
	}
	helperPath := helper.Name()
	current, err := os.ReadFile(realExe)
	if err != nil {
		helper.Close()
		_ = os.Remove(helperPath)
		return err
	}
	if _, err = helper.Write(current); err != nil {
		helper.Close()
		_ = os.Remove(helperPath)
		return err
	}
	if err = helper.Close(); err != nil {
		_ = os.Remove(helperPath)
		return err
	}
	cmd := exec.Command(helperPath, "__update-helper", fmt.Sprint(os.Getpid()), realExe, staged)
	setDetachedProcAttr(cmd)
	if err = cmd.Start(); err != nil {
		_ = os.Remove(helperPath)
		return err
	}
	cleanupStage = false
	_, _ = fmt.Fprintf(out, "h8o %s update accepted; replacement completes after this command exits\n", rel.Tag)
	return nil
}

func runCLIUpdateHelper(args []string) error {
	if len(args) != 3 {
		return errors.New("invalid update helper arguments")
	}
	pid, err := strconv.Atoi(args[0])
	if err != nil || pid <= 0 {
		return errors.New("invalid parent PID")
	}
	target, stage := args[1], args[2]
	if filepath.Base(target) != "h8o.exe" || filepath.Base(stage) != "h8o.exe" || !strings.HasPrefix(filepath.Base(filepath.Dir(stage)), ".h8o-cli-update-") || filepath.Dir(filepath.Dir(stage)) != filepath.Dir(target) {
		return errors.New("invalid CLI update paths")
	}
	defer os.RemoveAll(filepath.Dir(stage))
	if err := waitForProcessExit(pid, 30*time.Second); err != nil {
		return err
	}
	bak := target + ".bak"
	if err := os.Remove(bak); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.Rename(target, bak); err != nil {
		return err
	}
	if err := os.Rename(stage, target); err != nil {
		_ = os.Rename(bak, target)
		return err
	}
	_ = os.Remove(bak)
	return nil
}
