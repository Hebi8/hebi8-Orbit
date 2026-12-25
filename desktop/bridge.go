package main

import (
	"context"
	"errors"
	"log"
	"os"

	"github.com/egoist/mygo"
)

// Only exported methods are bound. All use the same live origin and updater as the setup server.
type desktopBridge struct {
	configDir       string
	runtimeMgr      *RuntimeManager
	getHubURL       func() string
	setupOrigin     string
	workbenchOrigin string
	gateway         *LoopbackGateway
	callerURL       func(context.Context) string
	updater         *desktopUpdater
}

func newDesktopBridge(configDir string, mgr *RuntimeManager, getHubURL func() string) *desktopBridge {
	return &desktopBridge{
		configDir: configDir, runtimeMgr: mgr, getHubURL: getHubURL,
		callerURL: func(ctx context.Context) string {
			if page := mygo.CallerPage(ctx); page != nil {
				return page.URL()
			}
			return ""
		},
		updater: newDesktopUpdater(func() {
			if err := mgr.ManageCore(configDir, "stop"); err != nil {
				log.Printf("desktop update: stop managed core: %v", err)
			}
			os.Exit(0)
		}),
	}
}

// Return the authorized Hub snapshot so a concurrent profile switch cannot redirect a handoff.
func (b *desktopBridge) authorize(ctx context.Context) (string, error) {
	caller, hub := b.callerURL(ctx), b.getHubURL()
	allowed := sameOriginStrings(caller, hub) ||
		sameOriginStrings(caller, b.setupOrigin) ||
		(b.workbenchOrigin != "" && sameOriginStrings(caller, b.workbenchOrigin))
	if ctx.Err() != nil || !allowed {
		return "", errors.New("forbidden origin")
	}
	return hub, nil
}

// A viewer-only profile explicitly reports an empty ID, even if the WebView remembers
// a machine from a previous pairing. The loopback API reports null for this native hint.
func (b *desktopBridge) withLocalRunner(status desktopUpdateStatus, hub string) desktopUpdateStatus {
	cfg, err := LoadClientConfig(b.configDir, hub)
	if err == nil {
		id := ""
		if cfg.RunLocalRunner {
			id = cfg.MachineID
		}
		status.LocalRunnerID = &id
	}
	return status
}

func (b *desktopBridge) GetUpdateStatus(ctx context.Context) (desktopUpdateStatus, error) {
	hub, err := b.authorize(ctx)
	if err != nil {
		return desktopUpdateStatus{}, err
	}
	return b.withLocalRunner(b.updater.snapshot(), hub), nil
}

func (b *desktopBridge) ApplyUpdate(ctx context.Context, req desktopUpdateRequest) (desktopUpdateStatus, error) {
	hub, err := b.authorize(ctx)
	if err != nil {
		return desktopUpdateStatus{}, err
	}
	status, err := b.updater.startApply(req)
	if err != nil {
		return desktopUpdateStatus{}, err
	}
	return b.withLocalRunner(status, hub), nil
}

func (b *desktopBridge) localCoreStatus() LocalCoreHelperResponse {
	core := b.runtimeMgr.LocalCoreStatus()
	cli := checkInstalledCLI()
	status := LocalCoreHelperResponse{
		Running: core.Running, HubRunning: core.HubRunning, RunnerRunning: core.RunnerRunning,
		CLIInstalled: cli.Installed, CLIPath: cli.Path,
	}
	if cli.Bundled {
		status.CLIVersion = Version
	}
	return status
}

func (b *desktopBridge) GetLocalCore(ctx context.Context) (LocalCoreHelperResponse, error) {
	if _, err := b.authorize(ctx); err != nil {
		return LocalCoreHelperResponse{}, err
	}
	return b.localCoreStatus(), nil
}

func (b *desktopBridge) ManageLocalCore(ctx context.Context, action string) (LocalCoreHelperResponse, error) {
	if _, err := b.authorize(ctx); err != nil {
		return LocalCoreHelperResponse{}, err
	}
	if action != "start" && action != "stop" {
		return LocalCoreHelperResponse{}, errors.New("invalid local core action")
	}
	if err := b.runtimeMgr.ManageCore(b.configDir, action); err != nil {
		return LocalCoreHelperResponse{}, err
	}
	return b.localCoreStatus(), nil
}

func (b *desktopBridge) InstallCLI(ctx context.Context) (LocalCoreHelperResponse, error) {
	if _, err := b.authorize(ctx); err != nil {
		return LocalCoreHelperResponse{}, err
	}
	if err := installBundledCLI(); err != nil {
		return LocalCoreHelperResponse{}, err
	}
	return b.localCoreStatus(), nil
}

// A host alone is sufficient. The workbench also supplies the same matching hints as HTTP.
func (b *desktopBridge) GetSSHCandidates(ctx context.Context, machineHost string, hints ...SSHTarget) (SSHMatchResult, error) {
	if _, err := b.authorize(ctx); err != nil {
		return SSHMatchResult{}, err
	}
	var target SSHTarget
	if len(hints) > 0 {
		target = hints[0]
	}
	target.TailscaleHost = machineHost
	return MatchLocalSSHConfig(ctx, target, SSHMatchOptions{}), nil
}

func (b *desktopBridge) RequestAuthHandoff(ctx context.Context) (map[string]string, error) {
	hub, err := b.authorize(ctx)
	if err != nil {
		return nil, err
	}
	code, _, err := requestAuthHandoff(ctx, b.configDir, hub)
	if err != nil {
		return nil, err
	}
	return map[string]string{"code": code}, nil
}

func (b *desktopBridge) RevealDownload(ctx context.Context, path string) error {
	if _, err := b.authorize(ctx); err != nil {
		return err
	}
	if !canRevealDownload(path) {
		return errors.New("下载文件不存在或不在下载文件夹中")
	}
	mygo.Shell.ShowItemInFolder(path)
	return nil
}

func (b *desktopBridge) RevealLocalPath(ctx context.Context, path string) error {
	if _, err := b.authorize(ctx); err != nil {
		return err
	}
	target, ok := canRevealLocalPath(path)
	if !ok {
		return errors.New("本地文件或目录不存在")
	}
	mygo.Shell.ShowItemInFolder(target)
	return nil
}

func (b *desktopBridge) OpenInIDE(ctx context.Context, req OpenIDERequest) (OpenIDEResponse, error) {
	hub, err := b.authorize(ctx)
	if err != nil {
		return OpenIDEResponse{}, err
	}
	req = downgradeSelfSSHIDERequest(req, resolveLocalRunnerMachineID(b.configDir, hub))
	return openIDEWithLookup(ctx, req, findIDECLI, openExternal)
}
