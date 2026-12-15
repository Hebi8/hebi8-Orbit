package runner

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/discovery"
	"github.com/Hebi8/hebi8-Orbit/internal/handover"
	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
	"github.com/oklog/ulid/v2"
)

// HubLauncher starts a standby process. stop must wait for process exit.
type HubLauncher func(generation, pointer string) (stop func() error, done <-chan struct{}, err error)
type preparedHub struct {
	serve                    *discovery.ServePlan
	id, dir, pointer, origin string
	stop                     func() error
	done                     <-chan struct{}
}

func launchHub(dir, pointer string) (func() error, <-chan struct{}, error) {
	bin := "h8o-hub"
	if exe, err := os.Executable(); err == nil {
		p := filepath.Join(filepath.Dir(exe), bin)
		if _, err := os.Stat(p); err == nil {
			bin = p
		}
	}
	cmd := exec.Command(bin, "--config-dir", filepath.Join(dir, "config"), "--handover-pointer", pointer)
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		return nil, nil, err
	}
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	return func() error {
		if err := cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
			return err
		}
		<-done
		return nil
	}, done, nil
}

func (r *Runner) localHubConfig() (protocol.HubConfig, error) {
	cfgDir := desktopConfigDir(r.cfg.ConfigDir)
	path := filepath.Join(cfgDir, "hub.yaml")
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		// A Runner paired directly to a remote workspace has no local Hub files.
		local := protocol.DefaultHubConfig()
		local.ConfigDir = cfgDir
		local.DataDir = filepath.Join(r.cfg.DataDir, "hub")
		return local, nil
	}
	return protocol.LoadHubConfig(path)
}

func (p *preparedHub) waitForOrigin(ctx context.Context, origin string) error {
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for {
		if handover.Probe(ctx, origin, p.id) == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("standby health at %s: %w", origin, ctx.Err())
		case <-p.done:
			return errors.New("standby exited")
		case <-tick.C:
		}
	}
}

func (r *Runner) primaryRPC(ctx context.Context, req protocol.RunnerRPCFrame) (map[string]any, error) {
	r.primaryMu.Lock()
	defer r.primaryMu.Unlock()
	id, _ := req.Args["handoverId"].(string)
	if _, err := ulid.ParseStrict(id); err != nil {
		return nil, fmt.Errorf("invalid handover ID")
	}
	if r.cfg.ConfigDir == "" {
		return nil, fmt.Errorf("runner config directory required")
	}
	phase, _ := req.Args["phase"].(string)
	follow := phase == "follow" && req.Op == protocol.RPCHandoverPrepare
	confirm := phase == "confirm" && req.Op == protocol.RPCHandoverActivate
	if follow || confirm {
		rawURL, _ := req.Args["newHubUrl"].(string)
		target, _ := req.Args["targetMachineId"].(string)
		origin, err := protocol.MigrationOrigin(rawURL)
		if err != nil {
			return nil, err
		}
		frame := protocol.HubMigratedFrame{Type: protocol.RunnerMsgHubMigrated, HandoverID: id, NewHubURL: origin, TargetMachineID: target}
		if confirm {
			key, _ := req.Args["capability"].(string)
			decision := handover.Decision{Migration: frame, Capability: key}
			return nil, decision.Confirm(ctx)
		}
		if err = handover.Probe(ctx, origin, id); err != nil {
			return nil, fmt.Errorf("new Hub is unreachable from this runner: %w", err)
		}
		raw, _ := json.Marshal(frame)
		return nil, handover.Record(filepath.Join(r.cfg.ConfigDir, "pending-migration"), string(raw))
	}
	local, err := r.localHubConfig()
	if err != nil {
		return nil, err
	}
	p := r.prepared
	if phase == "inspect" && req.Op == protocol.RPCHandoverPrepare {
		origin := local.HubOrigin
		if !strings.HasPrefix(origin, "https://") && origin == "http://"+protocol.DefaultHubConfig().ListenAddr {
			if local.DevOpen {
				return nil, fmt.Errorf("disable devOpen before serving the target over Tailscale")
			}
			plan, e := discovery.PlanHubServe(ctx, local.ListenAddr)
			if e != nil {
				return nil, e
			}
			origin = plan.Origin
		}
		origin, err = protocol.MigrationOrigin(origin)
		if err != nil {
			return nil, fmt.Errorf("configure the target Hub HTTPS origin and reverse proxy")
		}
		return map[string]any{"newHubUrl": origin}, nil
	}
	pointer := filepath.Join(r.cfg.ConfigDir, handover.Pointer)
	dir := filepath.Join(r.cfg.DataDir, "handovers", id)
	if req.Op == protocol.RPCHandoverRollback {
		return nil, r.discardPrepared(ctx, id, dir, pointer, local.ListenAddr)
	}

	if req.Op == protocol.RPCHandoverPrepare && phase == "begin" {
		if p != nil {
			if p.id == id {
				return nil, errors.New("duplicate generation")
			}
			if err = r.discardPrepared(ctx, p.id, p.dir, p.pointer, local.ListenAddr); err != nil {
				return nil, err
			}
		}
		origin, _ := req.Args["newHubUrl"].(string)
		origin, err = protocol.MigrationOrigin(origin)
		if err != nil {
			return nil, err
		}
		if err = os.MkdirAll(filepath.Dir(dir), 0700); err != nil {
			return nil, err
		}
		if err = os.Mkdir(dir, 0700); err != nil {
			return nil, err
		}
		r.prepared = &preparedHub{id: id, dir: dir, pointer: pointer, origin: origin}
		digest, _ := req.Args["commitDigest"].(string)
		if len(digest) != 64 {
			return nil, errors.New("invalid decision digest")
		}
		if err = handover.Record(filepath.Join(dir, "commit-digest"), digest); err != nil {
			return nil, err
		}
		if err = handover.Record(filepath.Join(r.cfg.ConfigDir, "hosted-generation"), id); err != nil {
			return nil, err
		}
		return nil, nil
	}
	if p == nil || p.id != id {
		return nil, errors.New("unknown target generation")
	}
	archive := filepath.Join(dir, "bundle.zip")
	switch req.Op {
	case protocol.RPCHandoverPrepare:
		if phase == "chunk" {
			chunk, _ := req.Args["data"].(string)
			raw, err := base64.StdEncoding.DecodeString(chunk)
			if err != nil {
				return nil, err
			}
			out, err := os.OpenFile(archive, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
			if err != nil {
				return nil, err
			}
			_, err = out.Write(raw)
			cerr := out.Close()
			if err != nil {
				return nil, err
			}
			return nil, cerr
		}
		if phase != "seal" {
			return nil, errors.New("unknown prepare phase")
		}
		digest, _ := req.Args["sha256"].(string)
		if err = handover.Extract(archive, dir, digest); err != nil {
			return nil, err
		}
		if err = handover.Configure(ctx, dir, r.cfg.MachineID, p.origin, local); err != nil {
			return nil, err
		}
		if err = os.Remove(archive); err != nil {
			return nil, err
		}
		if mint, _ := req.Args["desktopMachine"].(string); mint != "" {
			st, e := store.Open(ctx, filepath.Join(dir, "data", "orbit.sqlite"))
			if e != nil {
				return nil, e
			}
			defer st.Close()
			token, _, e := st.CreateClientToken(ctx, "Migrated desktop", "client", mint)
			return map[string]any{"clientToken": token}, e
		}
		return nil, nil
	case protocol.RPCHandoverActivate:
		if phase == "commit" {
			if handover.Probe(ctx, "http://"+local.ListenAddr, id) != nil {
				return nil, errors.New("standby not running")
			}
			if err = handover.Record(pointer, dir); err != nil {
				return nil, err
			}
			r.prepared = nil
			return nil, nil
		}
		if phase != "start" || p.stop != nil {
			return nil, errors.New("invalid target start")
		}
		launcher := r.cfg.HubLauncher
		if launcher == nil {
			launcher = launchHub
		}
		if err = handover.Record(filepath.Join(dir, "runner-directory"), r.cfg.ConfigDir); err != nil {
			return nil, err
		}
		if err = handover.SyncGeneration(dir); err != nil {
			return nil, err
		}
		if err = handover.Record(filepath.Join(dir, "launch-ready"), id); err != nil {
			return nil, err
		}
		p.stop, p.done, err = launcher(dir, pointer)
		if err != nil {
			return nil, err
		}
		timeout, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		loopback := "http://" + local.ListenAddr
		if err = p.waitForOrigin(timeout, loopback); err != nil {
			return nil, err
		}
		if local.HubOrigin == "http://"+protocol.DefaultHubConfig().ListenAddr {
			plan, e := discovery.PlanHubServe(timeout, local.ListenAddr)
			if e != nil {
				return nil, e
			}
			if plan.Origin != p.origin {
				return nil, errors.New("target gateway changed during preparation")
			}
			if plan.Create {
				p.serve = &plan
				raw, _ := json.Marshal(plan)
				if err = handover.Record(filepath.Join(dir, "serve-plan"), string(raw)); err != nil {
					return nil, err
				}
				if err = plan.Enable(timeout, local.ListenAddr); err != nil {
					return nil, err
				}
			}
		}
		if p.origin != loopback {
			if err = p.waitForOrigin(timeout, p.origin); err != nil {
				return nil, err
			}
		}
		return map[string]any{"newHubUrl": p.origin}, nil
	}
	return nil, errors.New("unknown handover operation")
}

func (r *Runner) followPending(ctx context.Context) {
	if r.cfg.ConfigDir == "" {
		return
	}
	path := filepath.Join(r.cfg.ConfigDir, "pending-migration")
	b, e := os.ReadFile(path)
	if e != nil {
		return
	}
	var frame protocol.HubMigratedFrame
	if json.Unmarshal(b, &frame) != nil {
		return
	}
	if handover.Probe(ctx, frame.NewHubURL, frame.HandoverID, true) == nil {
		if r.applyHubMigration(frame) == nil {
			_ = os.Remove(path)
		}
	}
}

// restorePrimary restarts the staged or committed Hub after a machine reboot.
// A staged process still requires the source's durable decision to serve writes.
func (r *Runner) restorePrimary(ctx context.Context) error {
	if r.cfg.ConfigDir == "" {
		return nil
	}
	b, e := os.ReadFile(filepath.Join(r.cfg.ConfigDir, "hosted-generation"))
	if os.IsNotExist(e) {
		return nil
	}
	if e != nil {
		return e
	}
	id := string(b)
	if _, e = ulid.ParseStrict(id); e != nil {
		return e
	}
	dir := filepath.Join(r.cfg.DataDir, "handovers", id)
	if handover.IsRetired(filepath.Join(dir, "data")) {
		return nil
	}
	pointer := filepath.Join(r.cfg.ConfigDir, handover.Pointer)
	if _, e = os.Stat(filepath.Join(dir, "launch-ready")); os.IsNotExist(e) {
		r.prepared = &preparedHub{id: id, dir: dir, pointer: pointer}
		return nil
	} else if e != nil {
		return e
	}
	configPath := filepath.Join(dir, "config", "hub.yaml")
	if _, e = os.Stat(configPath); e != nil {
		return e
	}
	cfg, e := protocol.LoadHubConfig(configPath)
	if e != nil {
		return e
	}
	p := &preparedHub{id: id, dir: dir, pointer: pointer, origin: cfg.HubOrigin}
	if raw, e := os.ReadFile(filepath.Join(dir, "serve-plan")); e == nil {
		var plan discovery.ServePlan
		if e = json.Unmarshal(raw, &plan); e != nil {
			return e
		}
		p.serve = &plan
	}
	if handover.Probe(ctx, "http://"+cfg.ListenAddr, id) != nil {
		launcher := r.cfg.HubLauncher
		if launcher == nil {
			launcher = launchHub
		}
		p.stop, p.done, e = launcher(dir, pointer)
		if e != nil {
			return e
		}
	}
	if active, _ := os.ReadFile(pointer); string(active) != dir {
		r.prepared = p
	}
	return nil
}

func desktopConfigDir(cfgDir string) string {
	if filepath.Base(filepath.Dir(cfgDir)) == "remotes" {
		return filepath.Dir(filepath.Dir(cfgDir))
	}
	return cfgDir
}

func (r *Runner) discardPrepared(ctx context.Context, id, dir, pointer, addr string) error {
	if r.prepared == nil || r.prepared.id != id {
		return nil
	}
	if active, e := os.ReadFile(pointer); e == nil && string(active) == dir {
		return errors.New("generation already committed")
	} else if e != nil && !os.IsNotExist(e) {
		return e
	}
	if p := r.prepared; p != nil && p.id == id {
		if p.stop != nil {
			if err := p.stop(); err != nil {
				return err
			}
		} else if _, e := os.Stat(filepath.Join(dir, "launch-ready")); e == nil {
			// A standby surviving its owner observes this marker before accepting writes.
			if err := handover.Record(filepath.Join(dir, "discard"), id); err != nil {
				return err
			}
			for handover.Probe(ctx, "http://"+addr, id) == nil {
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(100 * time.Millisecond):
				}
			}
		}
		if p.serve != nil {
			if err := p.serve.Remove(ctx, addr); err != nil {
				return err
			}
		}
	}
	if hosted, _ := os.ReadFile(filepath.Join(r.cfg.ConfigDir, "hosted-generation")); string(hosted) == id {
		if err := os.Remove(filepath.Join(r.cfg.ConfigDir, "hosted-generation")); err != nil {
			return err
		}
	}
	if err := os.RemoveAll(dir); err != nil {
		return err
	}
	if r.prepared != nil && r.prepared.id == id {
		r.prepared = nil
	}
	return nil
}

func (r *Runner) reconcilePrepared(ctx context.Context) error {
	r.primaryMu.Lock()
	defer r.primaryMu.Unlock()
	if r.cfg.ConfigDir != "" {
		if e := os.Remove(filepath.Join(r.cfg.ConfigDir, "pending-migration")); e != nil && !os.IsNotExist(e) {
			return e
		}
	}
	p := r.prepared
	if p == nil {
		return nil
	}
	if active, _ := os.ReadFile(p.pointer); string(active) == p.dir {
		r.prepared = nil
		return nil
	}
	local, e := r.localHubConfig()
	if e != nil {
		return e
	}
	return r.discardPrepared(ctx, p.id, p.dir, p.pointer, local.ListenAddr)
}
