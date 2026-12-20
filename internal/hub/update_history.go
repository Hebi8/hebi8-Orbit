package hub

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"maps"
	"slices"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/updater"
)

const fleetHistoryKey = "fleet_update_history"
const fleetHistoryLimit = 10

// One SQLite value keeps the active job, its per-machine checkpoints and the
// preceding terminal jobs together across a Hub binary replacement.
type updateHistory struct {
	Job               *protocol.FleetUpdateJobStatus       `json:"job"`
	Nodes             map[string]protocol.NodeUpdateStatus `json:"nodes"`
	PreviousInstances map[string]string                    `json:"previousInstances"`
	History           []protocol.FleetUpdateJobStatus      `json:"history"`
}

func cloneUpdateJob(job *protocol.FleetUpdateJobStatus) *protocol.FleetUpdateJobStatus {
	if job == nil {
		return nil
	}
	cp := *job
	cp.MachineIDs = slices.Clone(job.MachineIDs)
	cp.Failures = maps.Clone(job.Failures)
	return &cp
}

// Caller holds u.mu. Serialize checkpoints so an older worker cannot overwrite
// the last result or the Hub's restart marker.
func (s *Server) saveUpdateHistoryLocked() error {
	u := s.updates
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return s.store.SetHubSetting(ctx, fleetHistoryKey, updateHistory{
		Job: u.job, Nodes: u.nodes, PreviousInstances: u.previousInstances, History: u.history,
	})
}

func (s *Server) checkpointUpdateLocked() {
	if err := s.saveUpdateHistoryLocked(); err != nil {
		log.Printf("hub updates: save job checkpoint: %v", err)
	}
}

func (s *Server) restoreUpdateHistory() {
	raw, ok, err := s.store.GetHubSetting(s.lifeCtx, fleetHistoryKey)
	if err != nil {
		log.Printf("hub updates: load job checkpoint: %v", err)
		return
	}
	if !ok {
		return
	}
	var saved updateHistory
	if err := json.Unmarshal([]byte(raw), &saved); err != nil {
		log.Printf("hub updates: decode job checkpoint: %v", err)
		return
	}
	u := s.updates
	u.job = saved.Job
	u.history = saved.History
	maps.Copy(u.nodes, saved.Nodes)
	maps.Copy(u.previousInstances, saved.PreviousInstances)
	if u.job == nil || (u.job.State != protocol.UpdateRestarting && u.job.State != protocol.UpdateChecking) {
		return
	}
	// An interrupted process must never silently resume an installation. Only
	// the expected Hub restart can prove that its own installation completed.
	now := time.Now().UnixMilli()
	for _, id := range u.job.MachineIDs {
		n := u.nodes[id]
		if n.State == protocol.UpdateFailed || n.State == protocol.UpdateUnsupported {
			continue
		}
		if id == u.job.HubMachineID {
			n.State, n.Detail = protocol.UpdateFailed, "主控重启后未确认目标版本"
			if isUpToDate(u.version, &protocol.ReleaseInfo{Tag: u.job.Version}) {
				n.State, n.Detail = protocol.UpdateSucceeded, ""
			}
		} else if n.State != protocol.UpdateSucceeded && n.State != protocol.UpdateUpToDate {
			n.State, n.Detail = protocol.UpdateFailed, "更新中断，等待节点重新上报版本"
		}
		n.UpdatedAt = now
		u.nodes[id] = n
	}
	if len(u.job.MachineIDs) == 0 {
		u.job.State, u.job.Detail = protocol.UpdateFailed, "主控在分配更新前重启"
	} else {
		u.settleJobLocked()
	}
	u.job.UpdatedAt = now
	s.checkpointUpdateLocked()
}

// Results are derived from the exact selected set. Skipped offline machines
// never count as failures; a selected machine without confirmation always does.
func (u *updateManager) settleJobLocked() {
	j := u.job
	failures := make(map[string]string)
	for _, id := range j.MachineIDs {
		n := u.nodes[id]
		switch n.State {
		case protocol.UpdateSucceeded, protocol.UpdateUpToDate:
			continue
		case protocol.UpdateRestarting:
			if id == j.HubMachineID && j.State == protocol.UpdateRestarting {
				continue
			}
		}
		if n.Detail == "" {
			n.Detail = "未确认更新结果"
		}
		n.State = protocol.UpdateFailed
		u.nodes[id] = n
		failures[id] = n.Detail
	}
	j.Failures = failures
	if j.State == protocol.UpdateRestarting && u.nodes[j.HubMachineID].State == protocol.UpdateRestarting {
		return
	}
	switch {
	case j.State == protocol.UpdateFailed:
		// Hub dependencies, manifest failures and invalid targets fail the job.
	case len(failures) == 0:
		j.State, j.Detail = protocol.UpdateSucceeded, ""
	case len(failures) == len(j.MachineIDs) || failures[j.HubMachineID] != "":
		j.State, j.Detail = protocol.UpdateFailed, fmt.Sprintf("%d 台设备更新失败", len(failures))
	default:
		j.State, j.Detail = protocol.UpdatePartial, fmt.Sprintf("%d 台已完成，%d 台更新失败", len(j.MachineIDs)-len(failures), len(failures))
	}
}

func (s *Server) recordRunnerUpdateProgress(rc *runnerConn, frame protocol.RunnerUpdateProgressFrame) {
	// Older Runners send no job ID. Their RPC result still settles the node.
	if frame.JobID == "" || s.runners.get(rc.machineID) != rc {
		return
	}
	u := s.updates
	u.mu.Lock()
	n := u.nodes[rc.machineID]
	allowed := u.running && u.job != nil && u.job.ID == frame.JobID && u.job.Version == frame.Version &&
		u.previousInstances[rc.machineID] == rc.runnerInstanceID &&
		((n.State == protocol.UpdateDownloading && (frame.State == protocol.UpdateVerifying || frame.State == protocol.UpdateInstalling)) ||
			(n.State == protocol.UpdateVerifying && frame.State == protocol.UpdateInstalling))
	if allowed {
		n.State, n.Detail, n.UpdatedAt = frame.State, frame.Detail, time.Now().UnixMilli()
		u.nodes[rc.machineID] = n
		u.job.UpdatedAt = n.UpdatedAt
	}
	u.mu.Unlock()
	if allowed {
		s.publishUpdates()
	}
}

// Late, independently verified reconnects supersede a failed live row. The
// original job retains its failure detail so it can still be diagnosed.
func (s *Server) runnerRecovered(n protocol.NodeUpdateStatus, old protocol.NodeUpdateStatus, previous string) bool {
	if old.State != protocol.UpdateFailed || !n.Online || n.IsPrimaryHub || previous == "" {
		return false
	}
	current := s.runners.ActiveRunnerInstanceID(n.MachineID)
	cmp, valid := updater.CompareVersion(n.CurrentVersion, old.TargetVersion)
	return current != "" && current != previous && valid && cmp >= 0
}
