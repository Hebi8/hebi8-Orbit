package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/updater"
)

const maxUpdatePollBackoff = 6 * time.Hour

type updateManager struct {
	mu                sync.Mutex
	checkMu           sync.Mutex
	stopOnce          sync.Once
	stopped           bool
	stopCtx           context.Context
	stopCancel        context.CancelFunc
	client            updater.Client
	config            protocol.UpdateConfig
	latest            *protocol.ReleaseInfo
	job               *protocol.FleetUpdateJobStatus
	history           []protocol.FleetUpdateJobStatus
	previousInstances map[string]string
	nodes             map[string]protocol.NodeUpdateStatus
	version           string
	executable        string
	restart           func()
	stop              chan struct{}
	configChanged     chan struct{}
	running           bool
	reconnectTimeout  time.Duration
	reconnectInterval time.Duration
}

func resolveHubExecutable(exe string) string {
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

func (s *Server) initUpdates(version, executable string, restart func()) {
	cfg := protocol.UpdateConfig{AutoCheck: true, CheckIntervalMinutes: 30, Repo: updater.DefaultRepo, Channel: "stable"}
	if raw, ok, e := s.store.GetHubSetting(s.lifeCtx, "update_config"); e == nil && ok {
		_ = json.Unmarshal([]byte(raw), &cfg)
	}
	if cfg.CheckIntervalMinutes < 1 {
		cfg.CheckIntervalMinutes = 30
	}
	if cfg.Repo == "" {
		cfg.Repo = updater.DefaultRepo
	}
	stopCtx, stopCancel := context.WithCancel(s.lifeCtx)
	u := &updateManager{
		stopCtx:           stopCtx,
		stopCancel:        stopCancel,
		config:            cfg,
		client:            updater.Client{Repo: cfg.Repo},
		nodes:             map[string]protocol.NodeUpdateStatus{},
		previousInstances: map[string]string{},
		version:           version,
		executable:        resolveHubExecutable(executable),
		restart:           restart,
		stop:              make(chan struct{}),
		configChanged:     make(chan struct{}, 1),
		reconnectTimeout:  90 * time.Second,
		reconnectInterval: 2 * time.Second,
	}
	s.updates = u
	s.restoreUpdateHistory()
	s.bgWG.Add(1)
	go func() {
		defer s.bgWG.Done()
		s.updatePoller()
	}()
}

func nextPollDelay(base time.Duration, consecutiveErrors int, err error) time.Duration {
	if base <= 0 {
		base = 30 * time.Minute
	}
	if err == nil || consecutiveErrors <= 0 {
		return base
	}
	shift := consecutiveErrors
	if shift > 4 {
		shift = 4
	}
	delay := base << shift
	if delay > maxUpdatePollBackoff || delay < base {
		delay = maxUpdatePollBackoff
	}
	var fe *updater.FetchError
	if errors.As(err, &fe) && fe.RetryAfter > delay {
		delay = fe.RetryAfter
		if delay > maxUpdatePollBackoff {
			delay = maxUpdatePollBackoff
		}
	}
	return delay
}

func (s *Server) updatePoller() {
	u := s.updates
	timer := time.NewTimer(2 * time.Second)
	defer timer.Stop()
	consecutiveErrors := 0
	for {
		select {
		case <-u.stopCtx.Done():
			return
		case <-u.configChanged:
			consecutiveErrors = 0
			u.mu.Lock()
			cfg := u.config
			u.mu.Unlock()
			timer.Reset(time.Duration(cfg.CheckIntervalMinutes) * time.Minute)
		case <-timer.C:
			u.mu.Lock()
			cfg := u.config
			u.mu.Unlock()
			base := time.Duration(cfg.CheckIntervalMinutes) * time.Minute
			delay := base
			if cfg.AutoCheck {
				ctx, cancel := context.WithTimeout(u.stopCtx, 20*time.Second)
				err := s.fetchUpdate(ctx)
				cancel()
				if err != nil {
					consecutiveErrors++
					delay = nextPollDelay(base, consecutiveErrors, err)
				} else {
					consecutiveErrors = 0
				}
			} else {
				consecutiveErrors = 0
			}
			timer.Reset(delay)
		}
	}
}

func (s *Server) fetchUpdate(ctx context.Context) error {
	u := s.updates
	u.checkMu.Lock()
	defer u.checkMu.Unlock()
	rel, err := u.client.Latest(ctx)
	if err == nil {
		if rel.ChecksumsURL == "" {
			err = errors.New("release checksum manifest missing")
		} else if !u.client.TrustedReleaseURL(rel.ChecksumsURL) {
			err = errors.New("untrusted release checksums URL")
		} else if !updater.HasAssetChecksums(rel.Assets) {
			var sums []byte
			sums, err = u.client.Download(ctx, rel.ChecksumsURL)
			if err == nil {
				for i := range rel.Assets {
					if rel.Assets[i].Name == "SHA256SUMS.txt" {
						continue
					}
					rel.Assets[i].SHA256, err = updater.ChecksumFor(sums, rel.Assets[i].Name)
					if err != nil {
						break
					}
				}
			}
		}
	}
	u.mu.Lock()
	if err != nil {
		if u.latest != nil && u.latest.Tag != "" {
			prev := updater.CloneReleaseInfo(u.latest)
			prev.CheckedAt = time.Now().UnixMilli()
			prev.Error = err.Error()
			u.latest = prev
		} else {
			u.latest = &protocol.ReleaseInfo{CheckedAt: time.Now().UnixMilli(), Error: err.Error()}
		}
	} else {
		prevTag := ""
		if u.latest != nil {
			prevTag = u.latest.Tag
		}
		rel.Error = ""
		u.latest = updater.CloneReleaseInfo(rel)
		if prevTag != "" && prevTag != rel.Tag && !u.running {
			u.nodes = map[string]protocol.NodeUpdateStatus{}
			clear(u.previousInstances)
		}
	}
	u.mu.Unlock()
	s.publishUpdates()
	return err
}

func isUpToDate(current string, latest *protocol.ReleaseInfo) bool {
	if latest == nil || latest.Tag == "" {
		return false
	}
	cmp, ok := updater.CompareVersion(current, latest.Tag)
	return ok && cmp >= 0
}

func isUpdateAvailable(current string, latest *protocol.ReleaseInfo) bool {
	if latest == nil || latest.Tag == "" {
		return false
	}
	return !isUpToDate(current, latest)
}

func applyStoredNodeState(n *protocol.NodeUpdateStatus, old protocol.NodeUpdateStatus, tag string) bool {
	if tag != "" && old.TargetVersion != "" && old.TargetVersion != tag {
		return false
	}
	if old.State == protocol.UpdateUnsupported && n.CanSelfUpdate {
		return false
	}
	if old.State == protocol.UpdateUpToDate && (!n.CanSelfUpdate || n.UpdateAvailable) {
		return false
	}
	// A restarting Runner temporarily loses its live capability advertisement.
	if !n.Online && old.State == protocol.UpdateRestarting {
		n.AppBundle = old.AppBundle
	}
	n.State = old.State
	n.Detail = old.Detail
	n.TargetVersion = old.TargetVersion
	n.UpdatedAt = old.UpdatedAt
	return true
}

func (s *Server) hubInAppBundle() bool {
	if s.updates == nil {
		return false
	}
	return updater.InAppBundle(s.updates.executable)
}

func (s *Server) hubCanSelfUpdate() bool {
	return !s.hubInAppBundle() && runtime.GOOS != "windows" && updater.SupportedCorePlatform(runtime.GOOS, runtime.GOARCH)
}

func (s *Server) hubUnsupportedReason() string {
	if s.hubInAppBundle() {
		return "managed by macOS app bundle; update through the desktop helper"
	}
	if runtime.GOOS == "windows" {
		return "Windows Hub self-update is unsupported"
	}
	if !updater.SupportedCorePlatform(runtime.GOOS, runtime.GOARCH) {
		return fmt.Sprintf("unsupported Hub platform %s/%s", runtime.GOOS, runtime.GOARCH)
	}
	return "Hub self-update unsupported"
}

func (s *Server) nodeUnsupportedReason(n protocol.NodeUpdateStatus) string {
	if n.IsPrimaryHub {
		return s.hubUnsupportedReason()
	}
	if !n.Online {
		return "runner offline"
	}
	if n.AppBundle {
		return fmt.Sprintf("no app bundle available for %s/%s", n.OS, n.Arch)
	}
	if n.OS == "windows" {
		return "Windows runner self-update is unsupported"
	}
	if n.Arch == "" {
		return "runner architecture unknown"
	}
	if !updater.SupportedCorePlatform(n.OS, n.Arch) {
		return fmt.Sprintf("unsupported platform %s/%s", n.OS, n.Arch)
	}
	return "self-update unsupported"
}

func (s *Server) updateStatus(ctx context.Context) protocol.FleetUpdateStatusResponse {
	st, _, _ := s.fleetSnapshot(ctx)
	return st
}

func (s *Server) fleetSnapshot(ctx context.Context) (protocol.FleetUpdateStatusResponse, []protocol.MachineView, error) {
	u := s.updates
	u.mu.Lock()
	cfg := u.config
	latest := updater.CloneReleaseInfo(u.latest)
	job := cloneUpdateJob(u.job)
	history := slices.Clone(u.history)
	states := maps.Clone(u.nodes)
	previous := maps.Clone(u.previousInstances)
	u.mu.Unlock()

	boot, err := s.store.Bootstrap(ctx, s.effectiveYAMLMachines())
	nodes := []protocol.NodeUpdateStatus{}
	host := s.buildHubHostView(boot.Machines)
	hubCan, hubBundle := host.CanSelfUpdate, s.hubInAppBundle()
	hubMachine := host.MachineID
	hubName := host.DisplayAlias
	if hubName == "" {
		hubName = host.DisplayName
	}
	tag := latestTag(latest)
	hasLatest := tag != ""
	var staleNodeIDs []string

	if err == nil {
		for _, m := range boot.Machines {
			goos, arch := s.runners.Platform(m.MachineID)
			if goos == "" {
				goos = m.OS
			}
			primary := host.Mode == protocol.HubHostModeHubRunner && m.MachineID == hubMachine
			if primary {
				goos, arch = runtime.GOOS, runtime.GOARCH
			}
			current := m.RunnerVersion
			if primary {
				current = u.version
			}
			upToDate := isUpToDate(current, latest)
			available := hasLatest && !upToDate
			online := primary || s.runners.IsConnected(m.MachineID)
			can, bundle := hubCan, hubBundle
			if !primary {
				bundle = s.runners.HasCapability(m.MachineID, protocol.RunnerCapAppBundle)
				if bundle {
					can = online && updater.SupportedAppBundlePlatform(goos, arch)
					if can && hasLatest {
						_, err := updater.SelectAsset(latest, "desktop", goos, arch)
						can = err == nil
					}
				} else {
					can = online && updater.SupportedCorePlatform(goos, arch)
				}
			}
			state := protocol.UpdateIdle
			if !can {
				state = protocol.UpdateUnsupported
			} else if upToDate {
				state = protocol.UpdateUpToDate
			}
			n := protocol.NodeUpdateStatus{
				MachineID:       m.MachineID,
				DisplayName:     m.DisplayName,
				Kind:            protocol.UpdateKindRunner,
				CurrentVersion:  current,
				OS:              goos,
				Arch:            arch,
				Online:          online,
				AppBundle:       bundle,
				UpdateAvailable: available,
				CanSelfUpdate:   can,
				State:           state,
				UpdatedAt:       m.UpdatedAt,
				IsPrimaryHub:    primary,
			}
			if primary {
				n.Kind = protocol.UpdateKindHub
				n.DisplayName = hubName
			}
			if old, ok := states[m.MachineID]; ok {
				if s.runnerRecovered(n, old, previous[m.MachineID]) || !applyStoredNodeState(&n, old, tag) {
					staleNodeIDs = append(staleNodeIDs, m.MachineID)
				}
			}
			nodes = append(nodes, n)
		}
	}
	foundHub := false
	for _, n := range nodes {
		if n.IsPrimaryHub {
			foundHub = true
			break
		}
	}
	if !foundHub {
		upToDate := isUpToDate(u.version, latest)
		available := hasLatest && !upToDate
		state := protocol.UpdateIdle
		if !hubCan {
			state = protocol.UpdateUnsupported
		} else if upToDate {
			state = protocol.UpdateUpToDate
		}
		n := protocol.NodeUpdateStatus{
			MachineID:       hubMachine,
			DisplayName:     hubName,
			Kind:            protocol.UpdateKindHub,
			CurrentVersion:  u.version,
			OS:              runtime.GOOS,
			Arch:            runtime.GOARCH,
			Online:          true,
			UpdateAvailable: available,
			CanSelfUpdate:   hubCan,
			AppBundle:       hubBundle,
			State:           state,
			UpdatedAt:       time.Now().UnixMilli(),
			IsPrimaryHub:    true,
		}
		if old, ok := states[hubMachine]; ok {
			if !applyStoredNodeState(&n, old, tag) {
				staleNodeIDs = append(staleNodeIDs, hubMachine)
			}
		}
		nodes = append(nodes, n)
	}
	if len(staleNodeIDs) > 0 {
		u.mu.Lock()
		if !u.running {
			for _, id := range staleNodeIDs {
				if cur, ok := u.nodes[id]; ok {
					if prev, had := states[id]; had && cur == prev {
						delete(u.nodes, id)
						delete(u.previousInstances, id)
					}
				}
			}
		}
		u.mu.Unlock()
	}
	return protocol.FleetUpdateStatusResponse{
		HubVersion: u.version,
		HubOS:      runtime.GOOS,
		HubArch:    runtime.GOARCH,
		Latest:     latest,
		Config:     cfg,
		Nodes:      nodes,
		FleetJob:   job,
		History:    history,
	}, boot.Machines, err
}

func latestTag(r *protocol.ReleaseInfo) string {
	if r == nil {
		return ""
	}
	return r.Tag
}

func (s *Server) publishUpdates() {
	st := s.updateStatus(context.Background())
	s.broadcastEphemeralWS(protocol.WSServerMessage{Type: protocol.WSMessageUpdatesChanged, Updates: &st})
}

func (s *Server) setUpdateNode(id string, state protocol.NodeUpdateState, detail, version string) {
	u := s.updates
	bundle := s.runners.HasCapability(id, protocol.RunnerCapAppBundle)
	u.mu.Lock()
	if state == protocol.UpdateRestarting {
		bundle = bundle || u.nodes[id].AppBundle
	}
	u.nodes[id] = protocol.NodeUpdateStatus{
		MachineID: id, State: state, Detail: detail, TargetVersion: version,
		UpdatedAt: time.Now().UnixMilli(), AppBundle: bundle,
	}
	if u.job != nil {
		u.job.UpdatedAt = time.Now().UnixMilli()
		if state == protocol.UpdateFailed || state == protocol.UpdateSucceeded || state == protocol.UpdateUpToDate || state == protocol.UpdateRestarting {
			s.checkpointUpdateLocked()
		}
	}
	u.mu.Unlock()
	s.publishUpdates()
}

func (s *Server) handleUpdateStatus(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, s.updateStatus(r.Context()))
}

func (s *Server) handleUpdateCheck(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
	defer cancel()
	if err := s.fetchUpdate(ctx); err != nil {
		writeAPIError(w, 502, "ERR_UPDATE_CHECK", err.Error())
		return
	}
	writeJSON(w, 200, s.updateStatus(r.Context()))
}

func (s *Server) handleUpdateConfig(w http.ResponseWriter, r *http.Request) {
	var patch struct {
		AutoCheck            *bool   `json:"autoCheck"`
		CheckIntervalMinutes *int    `json:"checkIntervalMinutes"`
		Channel              *string `json:"channel"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&patch); err != nil {
		writeAPIError(w, 400, "ERR_INVALID_JSON", err.Error())
		return
	}
	u := s.updates
	u.mu.Lock()
	cfg := u.config
	if patch.AutoCheck != nil {
		cfg.AutoCheck = *patch.AutoCheck
	}
	if patch.CheckIntervalMinutes != nil {
		cfg.CheckIntervalMinutes = *patch.CheckIntervalMinutes
	}
	if patch.Channel != nil {
		cfg.Channel = *patch.Channel
	}
	u.mu.Unlock()
	if cfg.CheckIntervalMinutes < 1 || cfg.CheckIntervalMinutes > 1440 || cfg.Channel != "stable" {
		writeAPIError(w, 400, "ERR_UPDATE_CONFIG", "invalid update config")
		return
	}
	if err := s.store.SetHubSetting(r.Context(), "update_config", cfg); err != nil {
		writeAPIError(w, 500, "ERR_UPDATE_CONFIG", err.Error())
		return
	}
	u.mu.Lock()
	u.config = cfg
	u.mu.Unlock()
	select {
	case u.configChanged <- struct{}{}:
	default:
	}
	s.publishUpdates()
	writeJSON(w, 200, cfg)
}

func (s *Server) activeFleetUpdateBlocker() (protocol.HandoverBlocker, bool) {
	u := s.updates
	if u == nil {
		return protocol.HandoverBlocker{}, false
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if !u.running && (u.job == nil || u.job.State != protocol.UpdateRestarting) {
		return protocol.HandoverBlocker{}, false
	}
	id := "fleet_update"
	state := "running"
	if u.job != nil {
		if u.job.ID != "" {
			id = u.job.ID
		}
		if u.job.State != "" {
			state = string(u.job.State)
		}
	}
	return protocol.HandoverBlocker{
		TaskID: id,
		Title:  "Fleet update in progress",
		State:  state,
	}, true
}

func (s *Server) handleUpdateApply(w http.ResponseWriter, r *http.Request) {
	if s.fenced.Load() {
		writeAPIError(w, 503, "ERR_HANDOVER_FENCED", "Hub handover in progress")
		return
	}
	var req protocol.TriggerUpdateRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req); err != nil {
		writeAPIError(w, 400, "ERR_INVALID_JSON", err.Error())
		return
	}
	u := s.updates
	u.mu.Lock()
	if u.stopped || s.lifeCtx.Err() != nil {
		u.mu.Unlock()
		writeAPIError(w, 503, "ERR_SHUTTING_DOWN", "hub is shutting down")
		return
	}
	if u.running || (u.job != nil && u.job.State == protocol.UpdateRestarting) {
		u.mu.Unlock()
		writeAPIError(w, 409, "ERR_UPDATE_RUNNING", "fleet update already running")
		return
	}
	rel := updater.CloneReleaseInfo(u.latest)
	if rel == nil || rel.Tag == "" || rel.ChecksumsURL == "" || !u.client.TrustedReleaseURL(rel.ChecksumsURL) {
		u.mu.Unlock()
		writeAPIError(w, 400, "ERR_UPDATE_RELEASE", "check release first")
		return
	}
	if req.Version != "" && req.Version != rel.Tag && req.Version != rel.Version {
		u.mu.Unlock()
		writeAPIError(w, 400, "ERR_UPDATE_VERSION", "requested version is not latest release")
		return
	}
	if !slices.Contains(protocol.AllUpdateTargets, req.Target) || req.Target == protocol.UpdateTargetMachine && req.MachineID == "" {
		u.mu.Unlock()
		writeAPIError(w, 400, "ERR_UPDATE_TARGET", "invalid target")
		return
	}
	now := time.Now().UnixMilli()
	job := &protocol.FleetUpdateJobStatus{
		ID:        fmt.Sprintf("upd_%d", time.Now().UnixNano()),
		Target:    req.Target,
		MachineID: req.MachineID,
		Version:   rel.Tag,
		State:     protocol.UpdateChecking,
		StartedAt: now,
		UpdatedAt: now,
	}
	if req.Target == protocol.UpdateTargetFailed {
		if u.job == nil || req.RetryJobID != u.job.ID || u.job.Version != rel.Tag || len(u.job.Failures) == 0 {
			u.mu.Unlock()
			writeAPIError(w, 409, "ERR_UPDATE_RETRY", "更新批次已变化或没有失败节点")
			return
		}
		for _, id := range u.job.MachineIDs {
			if _, failed := u.job.Failures[id]; failed {
				job.MachineIDs = append(job.MachineIDs, id)
			}
		}
		if _, failed := u.job.Failures[u.job.HubMachineID]; failed {
			job.HubMachineID = u.job.HubMachineID
		}
	}
	prev, history := u.job, u.history
	if prev != nil {
		u.history = append([]protocol.FleetUpdateJobStatus{*prev}, history...)
		if len(u.history) > fleetHistoryLimit {
			u.history = u.history[:fleetHistoryLimit]
		}
	}
	u.job = job
	if err := s.saveUpdateHistoryLocked(); err != nil {
		u.job, u.history = prev, history
		u.mu.Unlock()
		writeAPIError(w, 500, "ERR_UPDATE_HISTORY", err.Error())
		return
	}
	u.running = true
	responseJob := *cloneUpdateJob(job)
	s.bgWG.Add(1)
	u.mu.Unlock()

	s.publishUpdates()
	go func() {
		defer s.bgWG.Done()
		s.runFleetUpdate(req, rel)
	}()
	writeJSON(w, 202, protocol.TriggerUpdateResponse{Job: responseJob})
}

func (s *Server) runFleetUpdate(req protocol.TriggerUpdateRequest, rel *protocol.ReleaseInfo) {
	u := s.updates
	defer func() {
		u.mu.Lock()
		u.running = false
		u.settleJobLocked()
		u.job.UpdatedAt = time.Now().UnixMilli()
		s.checkpointUpdateLocked()
		u.mu.Unlock()
		s.publishUpdates()
	}()
	st, machines, err := s.fleetSnapshot(u.stopCtx)
	if err != nil {
		s.failUpdateJob(err.Error())
		return
	}
	u.mu.Lock()
	retryIDs := slices.Clone(u.job.MachineIDs)
	retryHub := u.job.HubMachineID
	u.mu.Unlock()
	var targets []protocol.NodeUpdateStatus
	var primary *protocol.NodeUpdateStatus
	var local *protocol.MachineView
	for i := range machines {
		if machines[i].TransportMode == protocol.TransportLocalWS {
			local = &machines[i]
			break
		}
	}
	for _, n := range st.Nodes {
		if req.Target == protocol.UpdateTargetFailed {
			if !slices.Contains(retryIDs, n.MachineID) {
				continue
			}
			if n.IsPrimaryHub != (n.MachineID == retryHub) {
				s.failUpdateJob("主控已变更，请重新选择更新目标")
				return
			}
		}
		if n.IsPrimaryHub {
			if req.Target == protocol.UpdateTargetMachine {
				continue
			}
			if !n.CanSelfUpdate && req.Target == protocol.UpdateTargetAll {
				// A signed app is installed by its local desktop helper.
				continue
			}
			if req.Target == protocol.UpdateTargetAll && isUpToDate(u.version, rel) &&
				(local == nil || isUpToDate(local.RunnerVersion, rel)) {
				continue
			}
			primary = &n
			continue
		}
		switch req.Target {
		case protocol.UpdateTargetHub:
			continue
		case protocol.UpdateTargetMachine:
			if n.MachineID != req.MachineID {
				continue
			}
		case protocol.UpdateTargetAll:
			if !n.Online || !n.CanSelfUpdate {
				s.setUpdateNode(n.MachineID, protocol.UpdateUnsupported, s.nodeUnsupportedReason(n), rel.Tag)
				continue
			}
			if isUpToDate(n.CurrentVersion, rel) {
				continue
			}
		}
		targets = append(targets, n)
	}
	if req.Target == protocol.UpdateTargetMachine && len(targets) == 0 {
		s.failUpdateJob("节点不存在或已成为主控")
		return
	}
	ids := make([]string, 0, len(targets)+1)
	for _, n := range targets {
		ids = append(ids, n.MachineID)
	}
	if primary != nil {
		ids = append(ids, primary.MachineID)
	}
	if req.Target == protocol.UpdateTargetFailed && len(ids) != len(retryIDs) {
		s.failUpdateJob("部分设备已移除，请重新选择更新目标")
		return
	}
	u.mu.Lock()
	u.job.MachineIDs = ids
	if primary != nil {
		u.job.HubMachineID = primary.MachineID
	}
	for _, id := range ids {
		u.nodes[id] = protocol.NodeUpdateStatus{MachineID: id, State: protocol.UpdateChecking, TargetVersion: rel.Tag, UpdatedAt: time.Now().UnixMilli()}
		u.previousInstances[id] = s.runners.ActiveRunnerInstanceID(id)
	}
	if err := s.saveUpdateHistoryLocked(); err != nil {
		u.mu.Unlock()
		s.failUpdateJob("无法保存更新计划：" + err.Error())
		return
	}
	u.mu.Unlock()
	s.publishUpdates()
	runFleetOrdered(u.stopCtx, targets, func(n protocol.NodeUpdateStatus) {
		// Waiting for a worker slot does not consume this machine's timeout.
		ctx, cancel := context.WithTimeout(u.stopCtx, 6*time.Minute)
		defer cancel()
		s.updateRunner(ctx, n, rel, false, n.CurrentVersion)
	}, func() {
		if primary == nil || u.stopCtx.Err() != nil {
			return
		}
		s.updatePrimary(*primary, local, rel)
	})
}

func (s *Server) updatePrimary(n protocol.NodeUpdateStatus, local *protocol.MachineView, rel *protocol.ReleaseInfo) {
	u := s.updates
	id := n.MachineID
	if !s.hubCanSelfUpdate() {
		s.setUpdateNode(id, protocol.UpdateUnsupported, s.hubUnsupportedReason(), rel.Tag)
		return
	}
	// Only a co-located standalone Runner shares installation state with this Hub.
	// Check the Hub archive before touching its companion.
	if !isUpToDate(u.version, rel) {
		if _, err := updater.SelectAsset(rel, "core", runtime.GOOS, runtime.GOARCH); err != nil {
			s.setUpdateNode(id, protocol.UpdateFailed, err.Error(), rel.Tag)
			return
		}
	}
	skipRunner := local != nil && local.MachineID == id && s.runners.IsConnected(id)
	if skipRunner && !s.runners.HasCapability(id, protocol.RunnerCapAppBundle) {
		ctx, cancel := context.WithTimeout(u.stopCtx, 6*time.Minute)
		s.updateRunner(ctx, n, rel, true, local.RunnerVersion)
		cancel()
		u.mu.Lock()
		result := u.nodes[id]
		// Runner progress is no longer accepted when the shared row becomes the Hub.
		delete(u.previousInstances, id)
		u.mu.Unlock()
		if result.State != protocol.UpdateSucceeded && result.State != protocol.UpdateUpToDate {
			return
		}
	}
	ctx, cancel := context.WithTimeout(u.stopCtx, 6*time.Minute)
	defer cancel()
	s.updateHub(ctx, id, rel, skipRunner)
}

func runFleetOrdered(ctx context.Context, nodes []protocol.NodeUpdateStatus, updateRunner func(protocol.NodeUpdateStatus), afterRunners func()) {
	var wg sync.WaitGroup
	sem := make(chan struct{}, 3)
	for _, n := range nodes {
		n := n
		wg.Add(1)
		go func() {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				return
			}
			defer func() { <-sem }()
			updateRunner(n)
		}()
	}
	wg.Wait()
	afterRunners()
}

func (s *Server) failUpdateJob(detail string) {
	u := s.updates
	u.mu.Lock()
	if u.job != nil {
		u.job.State = protocol.UpdateFailed
		u.job.Detail = detail
		u.job.UpdatedAt = time.Now().UnixMilli()
	}
	u.mu.Unlock()
	s.publishUpdates()
}

func (s *Server) updateRunner(ctx context.Context, n protocol.NodeUpdateStatus, rel *protocol.ReleaseInfo, skipHub bool, runnerVersion string) {
	u := s.updates
	id := n.MachineID
	if cmp, ok := updater.CompareVersion(runnerVersion, rel.Tag); ok && cmp >= 0 {
		s.setUpdateNode(id, protocol.UpdateUpToDate, "", rel.Tag)
		return
	}
	if !n.Online || !n.CanSelfUpdate {
		s.setUpdateNode(id, protocol.UpdateUnsupported, s.nodeUnsupportedReason(n), rel.Tag)
		return
	}
	kind := "core"
	if s.runners.HasCapability(id, protocol.RunnerCapAppBundle) {
		if n.IsPrimaryHub || !updater.SupportedAppBundlePlatform(n.OS, n.Arch) {
			s.setUpdateNode(id, protocol.UpdateUnsupported, "unsupported app bundle target", rel.Tag)
			return
		}
		kind = "desktop"
	}
	asset, err := updater.SelectAsset(rel, kind, n.OS, n.Arch)
	if err != nil {
		s.setUpdateNode(id, protocol.UpdateUnsupported, err.Error(), rel.Tag)
		return
	}
	if !u.client.TrustedReleaseURL(rel.ChecksumsURL) || !u.client.TrustedReleaseURL(asset.URL) {
		s.setUpdateNode(id, protocol.UpdateFailed, "untrusted update URL", rel.Tag)
		return
	}
	oldInstanceID := s.runners.ActiveRunnerInstanceID(id)
	u.mu.Lock()
	u.previousInstances[id] = oldInstanceID
	jobID := ""
	if u.job != nil {
		jobID = u.job.ID
	}
	u.mu.Unlock()
	s.setUpdateNode(id, protocol.UpdateDownloading, "", rel.Tag)
	sums, err := u.client.Download(ctx, rel.ChecksumsURL)
	if err != nil {
		s.setUpdateNode(id, protocol.UpdateFailed, err.Error(), rel.Tag)
		return
	}
	sha, err := updater.ChecksumFor(sums, asset.Name)
	if err != nil {
		s.setUpdateNode(id, protocol.UpdateFailed, err.Error(), rel.Tag)
		return
	}
	if asset.SHA256 != "" && !strings.EqualFold(sha, asset.SHA256) {
		s.setUpdateNode(id, protocol.UpdateFailed, "release checksum changed during update", rel.Tag)
		return
	}
	rpcArgs := map[string]any{
		"jobId":        jobID,
		"version":      rel.Tag,
		"assetUrl":     asset.URL,
		"checksumsUrl": rel.ChecksumsURL,
		"sha256":       sha,
		"assetName":    asset.Name,
		"skipHub":      skipHub,
		"bundleUpdate": kind == "desktop",
	}
	res, err := s.runners.CallRPC(ctx, id, "self_update", rpcArgs, 4*time.Minute)
	if err == nil && !res.OK {
		err = errors.New(res.Error)
	}
	if err != nil {
		s.setUpdateNode(id, protocol.UpdateFailed, err.Error(), rel.Tag)
		return
	}
	restartAck, err := s.runners.CallRPC(ctx, id, "self_update_restart", nil, 15*time.Second)
	if err == nil && !restartAck.OK {
		err = errors.New(restartAck.Error)
	}
	if err != nil {
		s.setUpdateNode(id, protocol.UpdateFailed, err.Error(), rel.Tag)
		return
	}
	s.setUpdateNode(id, protocol.UpdateRestarting, "waiting for runner reconnect", rel.Tag)
	reconnectTimeout := u.reconnectTimeout
	if reconnectTimeout <= 0 {
		reconnectTimeout = 90 * time.Second
	}
	reconnectInterval := u.reconnectInterval
	if reconnectInterval <= 0 {
		reconnectInterval = 2 * time.Second
	}
	deadline := time.NewTimer(reconnectTimeout)
	defer deadline.Stop()
	tick := time.NewTicker(reconnectInterval)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			s.setUpdateNode(id, protocol.UpdateFailed, ctx.Err().Error(), rel.Tag)
			return
		case <-deadline.C:
			s.setUpdateNode(id, protocol.UpdateFailed, "runner did not reconnect with new version", rel.Tag)
			return
		case <-tick.C:
			curInstanceID := s.runners.ActiveRunnerInstanceID(id)
			if curInstanceID == "" || (oldInstanceID != "" && curInstanceID == oldInstanceID) {
				continue
			}
			boot, e := s.store.Bootstrap(ctx, s.effectiveYAMLMachines())
			if e == nil {
				for _, m := range boot.Machines {
					if m.MachineID == id {
						if cmp, ok := updater.CompareVersion(m.RunnerVersion, rel.Tag); ok && cmp >= 0 {
							s.setUpdateNode(id, protocol.UpdateSucceeded, "", rel.Tag)
							return
						}
					}
				}
			}
		}
	}
}

func (s *Server) updateHub(ctx context.Context, id string, rel *protocol.ReleaseInfo, skipRunner bool) {
	u := s.updates
	if cmp, ok := updater.CompareVersion(u.version, rel.Tag); ok && cmp >= 0 {
		s.setUpdateNode(id, protocol.UpdateUpToDate, "", rel.Tag)
		return
	}
	exe := u.executable
	if updater.InAppBundle(exe) {
		detail := s.hubUnsupportedReason()
		s.setUpdateNode(id, protocol.UpdateUnsupported, detail, rel.Tag)
		s.failUpdateJob(detail)
		return
	}
	asset, err := updater.SelectAsset(rel, "core", runtime.GOOS, runtime.GOARCH)
	if err != nil {
		s.setUpdateNode(id, protocol.UpdateFailed, err.Error(), rel.Tag)
		s.failUpdateJob(err.Error())
		return
	}
	if !u.client.TrustedReleaseURL(rel.ChecksumsURL) || !u.client.TrustedReleaseURL(asset.URL) {
		s.setUpdateNode(id, protocol.UpdateFailed, "untrusted update URL", rel.Tag)
		s.failUpdateJob("untrusted update URL")
		return
	}
	s.setUpdateNode(id, protocol.UpdateDownloading, "", rel.Tag)
	sums, err := u.client.Download(ctx, rel.ChecksumsURL)
	if err != nil {
		s.setUpdateNode(id, protocol.UpdateFailed, err.Error(), rel.Tag)
		s.failUpdateJob(err.Error())
		return
	}
	expected, err := updater.ChecksumFor(sums, asset.Name)
	if err != nil {
		s.setUpdateNode(id, protocol.UpdateFailed, err.Error(), rel.Tag)
		s.failUpdateJob(err.Error())
		return
	}
	data, err := u.client.Download(ctx, asset.URL)
	if err == nil {
		s.setUpdateNode(id, protocol.UpdateVerifying, "", rel.Tag)
		err = updater.Verify(data, expected)
	}
	if err == nil && asset.SHA256 != "" && !strings.EqualFold(expected, asset.SHA256) {
		err = errors.New("release checksum changed during update")
	}
	if err != nil {
		s.setUpdateNode(id, protocol.UpdateFailed, err.Error(), rel.Tag)
		s.failUpdateJob(err.Error())
		return
	}
	s.setUpdateNode(id, protocol.UpdateInstalling, "", rel.Tag)
	if exe == "" {
		err = errors.New("Hub executable path unavailable")
	} else if filepath.Base(exe) != "h8o-hub" {
		err = errors.New("Hub executable path is not h8o-hub")
	}
	if err == nil {
		dir := filepath.Dir(exe)
		names := []string{"h8o-hub"}
		candidates := []string{"h8o"}
		if !skipRunner {
			candidates = append(candidates, "h8o-runner")
		}
		for _, name := range candidates {
			if info, e := os.Lstat(filepath.Join(dir, name)); e == nil && info.Mode().IsRegular() {
				names = append(names, name)
			}
		}
		if updater.ArchiveContainsBinary(data, asset.Name, "h8o-busd") {
			names = append(names, "h8o-busd")
		}
		err = updater.InstallBinaries(data, asset.Name, dir, names...)
	}
	if err != nil {
		s.setUpdateNode(id, protocol.UpdateFailed, err.Error(), rel.Tag)
		s.failUpdateJob(err.Error())
		return
	}
	s.setUpdateNode(id, protocol.UpdateRestarting, "", rel.Tag)
	u.mu.Lock()
	if u.job != nil && u.job.State != protocol.UpdateFailed {
		u.job.State = protocol.UpdateRestarting
		u.settleJobLocked()
		s.checkpointUpdateLocked()
	}
	u.mu.Unlock()
	s.publishUpdates()
	if u.restart != nil {
		time.Sleep(300 * time.Millisecond)
		u.restart()
	}
}

// selfHealBusBinary performs a one-time verified companion install of h8o-busd when a standalone
// release build of h8o-hub (e.g. right after first cross-generation Fleet self-update from an
// older Hub that did not know about h8o-busd) starts without a sibling h8o-busd binary.
func (s *Server) selfHealBusBinary(ctx context.Context) (bool, error) {
	if s.updates == nil {
		return false, nil
	}
	u := s.updates
	u.mu.Lock()
	exe := u.executable
	ver := strings.TrimSpace(u.version)
	repo := strings.TrimSpace(u.config.Repo)
	httpClient := u.client.HTTP
	baseURL := strings.TrimSpace(u.client.BaseURL)
	stopped := u.stopped
	u.mu.Unlock()

	if stopped || exe == "" || updater.InAppBundle(exe) || filepath.Base(exe) != "h8o-hub" {
		return false, nil
	}
	if runtime.GOOS == "windows" || !updater.SupportedCorePlatform(runtime.GOOS, runtime.GOARCH) {
		return false, nil
	}
	if !strings.HasPrefix(ver, "v") || strings.Contains(strings.ToLower(ver), "dev") || !updater.ValidReleaseTag(ver) {
		return false, nil
	}
	dir := filepath.Dir(exe)
	target := filepath.Join(dir, busBinaryName())
	if fi, err := os.Stat(target); err == nil && !fi.IsDir() {
		return false, nil
	}
	if repo == "" {
		repo = updater.DefaultRepo
	}
	assetName := updater.AssetName("core", ver, runtime.GOOS, runtime.GOARCH)
	if assetName == "" {
		return false, nil
	}
	base := "https://github.com"
	if baseURL != "" {
		base = strings.TrimRight(baseURL, "/")
	}
	checksumsURL := fmt.Sprintf("%s/%s/releases/download/%s/SHA256SUMS.txt", base, repo, ver)
	assetURL := fmt.Sprintf("%s/%s/releases/download/%s/%s", base, repo, ver, assetName)

	cli := updater.Client{
		HTTP:    httpClient,
		BaseURL: baseURL,
		Repo:    repo,
	}
	data, _, err := cli.DownloadVerified(ctx, assetURL, checksumsURL, assetName)
	if err != nil {
		return false, err
	}
	if !updater.ArchiveContainsBinary(data, assetName, "h8o-busd") {
		return false, fmt.Errorf("release archive %s does not contain h8o-busd", assetName)
	}
	if err := updater.InstallBinaries(data, assetName, dir, "h8o-busd"); err != nil {
		return false, err
	}
	return true, nil
}
