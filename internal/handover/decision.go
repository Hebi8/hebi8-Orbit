package handover

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

// Decision is stored locally. Only an authenticated confirmation RPC may relay its capability.
type Decision struct {
	Migration                        protocol.HubMigratedFrame
	SourceRunnerDir, SourceMachineID string
	StartRunner                      bool
	RunnerOnly                       bool
	Capability                       string
	ClientPath, OldURL, DesktopToken string
}

func NewCapability() (string, string, error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", "", err
	}
	key := hex.EncodeToString(b[:])
	return key, fmt.Sprintf("%x", sha256.Sum256([]byte(key))), nil
}
func (d Decision) Save(dir string) error {
	raw, err := json.Marshal(d)
	if err != nil {
		return err
	}
	return Record(filepath.Join(dir, Retired), string(raw))
}
func (d Decision) Confirm(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, "POST", d.Migration.NewHubURL+"/api/network/handover/commit/"+d.Migration.HandoverID, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+d.Capability)
	c := http.Client{Timeout: 4 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := c.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		return fmt.Errorf("commit returned HTTP %d", resp.StatusCode)
	}
	return nil
}
func (d Decision) Replay(ctx context.Context, dir string) error {
	if d.RunnerOnly && d.Capability != "" {
		return fmt.Errorf("retired pure Hub awaits confirmation over a Runner connection")
	}
	for d.Capability != "" {
		if err := d.Confirm(ctx); err == nil {
			return d.Complete(dir)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
	return nil
}
func (g Standby) commit(w http.ResponseWriter, r *http.Request) {
	want, err := os.ReadFile(filepath.Join(g.Dir, "commit-digest"))
	got := fmt.Sprintf("%x", sha256.Sum256([]byte(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))))
	if err != nil || subtle.ConstantTimeCompare(want, []byte(got)) != 1 || IsRetired(filepath.Join(g.Dir, "data")) {
		http.Error(w, "invalid decision", 403)
		return
	}
	if !g.Active() {
		if err = Record(g.Pointer, g.Dir); err != nil {
			http.Error(w, "commit failed", 503)
			return
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

func (d Decision) Complete(dir string) error {
	if d.StartRunner {
		path := filepath.Join(d.SourceRunnerDir, "runner.yaml")
		cfg, err := protocol.LoadRunnerLocalConfig(path)
		if err != nil && !os.IsNotExist(err) {
			return err
		}
		cfg.MachineID = d.SourceMachineID
		cfg.HubURL = d.Migration.NewHubURL
		cfg.HubWSURL = strings.Replace(cfg.HubURL, "http", "ws", 1) + "/ws/runner"
		if err = protocol.SaveRunnerLocalConfig(path, cfg); err != nil {
			return err
		}
	}
	if d.ClientPath != "" {
		if err := UpdateDesktop(d.ClientPath, d.OldURL, d.Migration.NewHubURL, d.DesktopToken); err != nil {
			return err
		}
	}
	d.Capability = ""
	d.DesktopToken = ""
	d.ClientPath = ""
	return d.Save(dir)
}
