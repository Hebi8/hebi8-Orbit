package runner

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/updater"
)

func resolveRunnerExecutable(exe string) string {
	if exe != "" {
		if realPath, err := filepath.EvalSymlinks(exe); err == nil {
			return filepath.Clean(realPath)
		}
		return filepath.Clean(exe)
	}
	if realPath, err := updater.ResolveExecutable(""); err == nil {
		return realPath
	}
	raw, _ := os.Executable()
	return raw
}

func (r *Runner) inAppBundle() bool {
	return updater.InAppBundle(r.cfg.Executable)
}

func (r *Runner) selfUpdate(ctx context.Context, args map[string]any) error {
	return r.selfUpdateWithClient(ctx, nil, "", updater.DefaultRepo, args)
}

func (r *Runner) selfUpdateWithClient(ctx context.Context, httpClient *http.Client, baseURL, repo string, args map[string]any) error {
	assetURL, _ := args["assetUrl"].(string)
	sumsURL, _ := args["checksumsUrl"].(string)
	name, _ := args["assetName"].(string)
	sha, _ := args["sha256"].(string)
	version, _ := args["version"].(string)
	skipHub, _ := args["skipHub"].(bool)

	if !updater.TrustedReleaseURLForBase(assetURL, baseURL, repo) || !updater.TrustedReleaseURLForBase(sumsURL, baseURL, repo) {
		return errors.New("untrusted update URL")
	}
	if name == "" || sha == "" {
		return errors.New("missing asset name or SHA256")
	}
	uAsset, err := url.Parse(assetURL)
	if err != nil {
		return errors.New("untrusted update URL")
	}
	uSums, err := url.Parse(sumsURL)
	if err != nil {
		return errors.New("untrusted update URL")
	}
	if path.Base(uSums.Path) != "SHA256SUMS.txt" || path.Base(uAsset.Path) != name {
		return errors.New("update URL filename mismatch")
	}
	assetTag := path.Base(path.Dir(uAsset.Path))
	sumsTag := path.Base(path.Dir(uSums.Path))
	if assetTag != sumsTag || (version != "" && assetTag != version) {
		return errors.New("update URL release tag mismatch")
	}

	exe := r.cfg.Executable
	if exe == "" {
		var resolveErr error
		exe, resolveErr = updater.ResolveExecutable("")
		if resolveErr != nil {
			return resolveErr
		}
	}
	if filepath.Base(exe) != "h8o-runner" {
		return fmt.Errorf("runner executable %q cannot self-update", filepath.Base(exe))
	}
	target := updater.FindAppBundle(exe)
	bundleUpdate, _ := args["bundleUpdate"].(bool)
	if bundleUpdate && target == "" {
		return errors.New("runner is not in an app bundle")
	}
	var stageDir string
	if target != "" {
		if !updater.SupportedAppBundlePlatform(runtime.GOOS, runtime.GOARCH) || skipHub ||
			name != updater.AssetName("desktop", version, runtime.GOOS, runtime.GOARCH) {
			return errors.New("invalid app bundle update target or asset")
		}
		r.updateMu.Lock()
		defer r.updateMu.Unlock()
		r.discardStagedBundle()
		stageDir, err = os.MkdirTemp(filepath.Dir(target), ".h8o-desktop-")
		if err != nil {
			return fmt.Errorf("stage app bundle: %w", err)
		}
		defer func() {
			if r.stagedBundle == "" {
				_ = os.RemoveAll(stageDir)
			}
		}()
	}

	jobID, _ := args["jobId"].(string)
	report := func(state protocol.NodeUpdateState) {
		_ = r.sendWSJSON(protocol.RunnerUpdateProgressFrame{JobID: jobID, Type: protocol.RunnerMsgUpdateProgress, Version: version, State: state})
	}
	client := &updater.Client{HTTP: httpClient, BaseURL: baseURL, Repo: repo}
	report(protocol.UpdateDownloading)
	sums, err := client.Download(ctx, sumsURL)
	if err != nil {
		return err
	}
	expected, err := updater.ChecksumFor(sums, name)
	if err != nil {
		return err
	}
	data, err := client.Download(ctx, assetURL)
	if err != nil {
		return err
	}
	report(protocol.UpdateVerifying)
	if err := updater.Verify(data, expected); err != nil {
		return err
	}
	if !strings.EqualFold(expected, sha) {
		return errors.New("requested SHA256 differs from release checksums")
	}
	report(protocol.UpdateInstalling)
	if target != "" {
		staged, err := updater.StageAppBundle(ctx, data, stageDir)
		if err != nil {
			return err
		}
		r.stagedBundle = staged
		return nil
	}
	dir := filepath.Dir(exe)
	names := []string{"h8o-runner"}
	candidates := []string{"h8o"}
	if !skipHub {
		candidates = append(candidates, "h8o-hub")
	}
	for _, bin := range candidates {
		if info, statErr := os.Lstat(filepath.Join(dir, bin)); statErr == nil && info.Mode().IsRegular() {
			names = append(names, bin)
		}
	}
	if updater.ArchiveContainsBinary(data, name, "h8o-busd") {
		names = append(names, "h8o-busd")
	}
	return updater.InstallBinaries(data, name, dir, names...)
}

// Called with updateMu held, or after Close has joined all RPCs.
func (r *Runner) discardStagedBundle() {
	if r.stagedBundle != "" {
		_ = os.RemoveAll(filepath.Dir(r.stagedBundle))
		r.stagedBundle = ""
	}
}

// Start the detached helper before acknowledging phase two so launch errors reach the Hub.
// It cannot change the installation until the Runner has shut down after the acknowledgement.
func (r *Runner) prepareUpdateRestart() error {
	if !r.inAppBundle() {
		return nil
	}
	r.updateMu.Lock()
	defer r.updateMu.Unlock()
	if r.stagedBundle == "" || r.cfg.Restart == nil {
		return errors.New("no app bundle ready for restart")
	}
	if err := startBundleUpdateHelper(r.cfg.Executable, r.stagedBundle); err != nil {
		r.discardStagedBundle()
		return err
	}
	r.stagedBundle = "" // The helper now owns the staging directory.
	return nil
}

func (r *Runner) scheduleUpdateRestart() {
	if r.cfg.Restart == nil {
		return
	}
	go func() { time.Sleep(300 * time.Millisecond); r.cfg.Restart() }()
}
