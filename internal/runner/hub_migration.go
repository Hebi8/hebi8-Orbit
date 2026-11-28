package runner

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/Hebi8/hebi8-Orbit/internal/handover"
	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

func (r *Runner) currentHubHTTPURL() string {
	r.hubURLMu.RLock()
	defer r.hubURLMu.RUnlock()
	return r.hubHTTPURL
}

func (r *Runner) currentHubWSURL() string {
	r.hubURLMu.RLock()
	defer r.hubURLMu.RUnlock()
	return r.hubWSURL
}

// applyHubMigration persists the new origin before the live WS reconnects. A
// restarted Runner therefore cannot silently return to a demoted Hub.
func (r *Runner) applyHubMigration(f protocol.HubMigratedFrame) error {
	if f.Type != protocol.RunnerMsgHubMigrated || f.HandoverID == "" || f.TargetMachineID == "" {
		return errors.New("invalid hub migration frame")
	}
	newURL, err := protocol.MigrationOrigin(f.NewHubURL)
	if err != nil {
		return err
	}
	wsURL := strings.Replace(newURL, "http", "ws", 1) + "/ws/runner"
	oldURL := r.currentHubHTTPURL()
	if r.cfg.ConfigDir != "" {
		path := filepath.Join(r.cfg.ConfigDir, "runner.yaml")
		cfg, err := protocol.LoadRunnerLocalConfig(path)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("load runner.yaml: %w", err)
		}
		cfg.MachineID = r.cfg.MachineID
		cfg.DataDir = r.cfg.DataDir
		cfg.HubURL = newURL
		cfg.HubWSURL = wsURL
		if err := protocol.SaveRunnerLocalConfig(path, cfg); err != nil {
			return fmt.Errorf("save runner.yaml: %w", err)
		}
		clientDir := desktopConfigDir(r.cfg.ConfigDir)
		if err := updateDesktopHubURL(filepath.Join(clientDir, "client.yaml"), oldURL, newURL); err != nil {
			fmt.Fprintf(os.Stderr, "h8o-runner: update desktop client.yaml after hub migration: %v\n", err)
		}
	}
	r.hubURLMu.Lock()
	r.hubHTTPURL = newURL
	r.hubWSURL = wsURL
	r.hubURLMu.Unlock()
	return nil
}

// updateDesktopHubURL only edits a client actively pointing at the old Hub.
// Other saved networks and tokens remain untouched.
func updateDesktopHubURL(path, oldURL, newURL string) error {
	return handover.UpdateDesktop(path, oldURL, newURL, "")
}
