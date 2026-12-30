package runner

import (
	"context"
	"errors"
	"fmt"
	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	acp "github.com/coder/acp-go-sdk"
	"path/filepath"
	"strings"
	"time"
)

func (r *Runner) driverFor(adapter protocol.Adapter) (AcpAdapterDriver, error) {
	if adapter == "" {
		adapter = protocol.AdapterAgy
	}
	r.driverMu.Lock()
	defer r.driverMu.Unlock()
	if drv, ok := r.drivers[adapter]; ok && drv != nil {
		return drv, nil
	}
	return nil, fmt.Errorf("adapter %q is not configured or disabled on runner %s", adapter, r.cfg.MachineID)
}

func (r *Runner) driverForSession(adapter protocol.Adapter, sid acp.SessionId) (AcpAdapterDriver, error) {
	if sid != "" {
		r.driverMu.Lock()
		var candidates []AcpAdapterDriver
		if adapter == protocol.AdapterAgy && r.agyYoloDriver != nil {
			candidates = append(candidates, r.agyYoloDriver)
		}
		for _, drv := range r.retiredDrivers {
			if drv != nil {
				candidates = append(candidates, drv)
			}
		}
		r.driverMu.Unlock()
		for _, drv := range candidates {
			if drv.IsSessionLiveInMemory(sid) {
				return drv, nil
			}
		}
	}
	return r.driverFor(adapter)
}

func isAgentManagerDriver(drv AcpAdapterDriver) bool {
	d, ok := drv.(*AgyAcpDriver)
	return ok && d != nil && d.managedByAgentMgr
}

func driverBinPath(drv AcpAdapterDriver, sig string) string {
	if d, ok := drv.(*AgyAcpDriver); ok && d != nil && strings.TrimSpace(d.cfg.Bin) != "" {
		return d.cfg.Bin
	}
	if sig != "" {
		if idx := strings.IndexByte(sig, 0); idx > 0 {
			return sig[:idx]
		}
	}
	return ""
}

func extractForkExecTarget(lowMsg string) (string, bool) {
	const marker = "fork/exec "
	idx := strings.Index(lowMsg, marker)
	if idx < 0 {
		return "", false
	}
	rest := lowMsg[idx+len(marker):]
	if sep := strings.Index(rest, ": "); sep >= 0 {
		rest = rest[:sep]
	} else if sep := strings.IndexAny(rest, "\r\n\"'}"); sep >= 0 {
		rest = rest[:sep]
	}
	target := strings.TrimSpace(strings.Trim(rest, `"'`))
	if target == "" {
		return "", false
	}
	return target, true
}

func targetMatchesAdapterExecutable(lowTarget, binPath string, allowBasenameMatch bool) bool {
	if lowTarget == "" {
		return false
	}
	if strings.Contains(lowTarget, "(deleted)") {
		return true
	}
	if binPath == "" {
		return false
	}
	candidates := []string{filepath.Clean(binPath)}
	if target, err := filepath.EvalSymlinks(binPath); err == nil && target != "" && target != candidates[0] {
		candidates = append(candidates, target)
	}
	cleanTarget := strings.TrimSpace(strings.TrimSuffix(lowTarget, "(deleted)"))
	targetBase := strings.ToLower(filepath.Base(cleanTarget))
	for _, cand := range candidates {
		lowCand := strings.ToLower(cand)
		if lowCand == "" {
			continue
		}
		if cleanTarget == lowCand || strings.HasPrefix(cleanTarget, lowCand+".") {
			return true
		}
		if allowBasenameMatch {
			candBase := strings.ToLower(filepath.Base(lowCand))
			if candBase != "" && (targetBase == candBase || strings.HasPrefix(targetBase, candBase+".")) {
				return true
			}
		}
	}
	return false
}

// isStaleExecutableSessionError reports whether an ACP session open/resume/load error
// clearly indicates a long-lived upstream ACP binary failed to spawn a worker because its
// own executable was atomically replaced/unlinked on disk (avoiding unrelated tool/hook ENOENTs).
func isStaleExecutableSessionError(err error, binPath string) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	msg := strings.ToLower(err.Error())
	hasMissing := strings.Contains(msg, "no such file or directory") ||
		strings.Contains(msg, "(deleted)") ||
		strings.Contains(msg, "enoent") ||
		strings.Contains(msg, "cannot find the file")
	hasStartingWorker := strings.Contains(msg, "starting worker")
	if target, hasForkExec := extractForkExecTarget(msg); hasForkExec {
		if !hasMissing {
			return false
		}
		return targetMatchesAdapterExecutable(target, binPath, hasStartingWorker)
	}
	if hasStartingWorker {
		return hasMissing || strings.Contains(msg, "deleted")
	}
	return false
}

func (r *Runner) driverSigLocked(adapter protocol.Adapter, drv AcpAdapterDriver) string {
	if sig := r.driverBins[adapter]; sig != "" {
		return sig
	}
	if d, ok := drv.(*AgyAcpDriver); ok && d != nil && d.launchSig != "" {
		return d.launchSig
	}
	return ""
}

// refreshDriverIfStaleLocked checks whether the adapter's current on-disk launch signature
// changed vs the recorded/managed driver signature. When changed, it smoothly retires the
// old standard (and for agy, YOLO) driver and swaps in a freshly built driver without
// starting it yet. Caller must hold r.driverMu.
func (r *Runner) refreshDriverIfStaleLocked(adapter protocol.Adapter) bool {
	if r.agentMgr == nil {
		return false
	}
	curDrv := r.drivers[adapter]
	if curDrv == nil {
		return false
	}
	existingSig, hasSig := r.driverBins[adapter]
	managed := hasSig && existingSig != ""
	if !managed {
		if d, ok := curDrv.(*AgyAcpDriver); ok && d != nil && d.managedByAgentMgr {
			managed = true
			existingSig = d.launchSig
		}
	}
	if !managed {
		return false
	}
	curSig, ok := r.agentMgr.DriverSignatureFor(adapter)
	if !ok || curSig == "" {
		return false
	}
	if curSig == existingSig {
		if !hasSig {
			r.driverBins[adapter] = existingSig
		}
		return false
	}
	newDrv, newSig, built := r.agentMgr.BuildDriverFor(adapter)
	if !built || newDrv == nil || newSig == "" || newSig == existingSig {
		return false
	}
	retired := false
	if adapter == protocol.AdapterAgy {
		if r.retireAgyYoloLocked() {
			retired = true
		}
	}
	if r.driverStarted[adapter] {
		r.retiredDrivers = append(r.retiredDrivers, curDrv)
		retired = true
	}
	r.drivers[adapter] = newDrv
	r.driverBins[adapter] = newSig
	delete(r.driverStarted, adapter)
	return retired
}

func (r *Runner) ensureDriverStarted(ctx context.Context, adapter protocol.Adapter) (AcpAdapterDriver, error) {
	drv, _, _, err := r.ensureDriverStartedInternal(ctx, adapter, true)
	return drv, err
}

func (r *Runner) ensureDriverStartedInternal(ctx context.Context, adapter protocol.Adapter, sweep bool) (drv AcpAdapterDriver, sig string, retired bool, err error) {
	if adapter == "" {
		adapter = protocol.AdapterAgy
	}
	r.driverMu.Lock()
	defer func() {
		r.driverMu.Unlock()
		if sweep && retired {
			r.sweepRetiredDrivers()
		}
	}()
	if r.drivers[adapter] == nil {
		return nil, "", false, fmt.Errorf("adapter %q is not configured or disabled on runner %s", adapter, r.cfg.MachineID)
	}
	retired = r.refreshDriverIfStaleLocked(adapter)
	drv = r.drivers[adapter]
	sig = r.driverSigLocked(adapter, drv)
	if adapter == protocol.AdapterAgy && agyDriverSkipsPermissions(drv) {
		return nil, "", retired, errors.New("standard agy driver must not start with skip-permissions flag")
	}
	if r.driverStarted[adapter] {
		return drv, sig, retired, nil
	}
	startCtx := r.runCtx
	if startCtx == nil {
		startCtx = ctx
	}
	if err := r.startAcpDriver(startCtx, drv); err != nil {
		return nil, "", retired, fmt.Errorf("start %s acp driver: %w", adapter, err)
	}
	r.driverStarted[adapter] = true
	return drv, sig, retired, nil
}

func (r *Runner) ensureAgyYoloDriverStarted(ctx context.Context) (AcpAdapterDriver, error) {
	drv, _, _, err := r.ensureAgyYoloDriverStartedInternal(ctx, true)
	return drv, err
}

func (r *Runner) ensureAgyYoloDriverStartedInternal(ctx context.Context, sweep bool) (drv AcpAdapterDriver, sig string, retired bool, err error) {
	r.driverMu.Lock()
	defer func() {
		r.driverMu.Unlock()
		if sweep && retired {
			r.sweepRetiredDrivers()
		}
	}()
	if r.drivers[protocol.AdapterAgy] == nil {
		return nil, "", false, fmt.Errorf("adapter %q is not configured or disabled on runner %s", protocol.AdapterAgy, r.cfg.MachineID)
	}
	retired = r.refreshDriverIfStaleLocked(protocol.AdapterAgy)
	created := false
	if r.agyYoloDriver == nil {
		base, ok := r.drivers[protocol.AdapterAgy].(*AgyAcpDriver)
		if !ok || base.skipsPermissions() {
			return nil, "", retired, errors.New("standard agy driver is unavailable for YOLO isolation")
		}
		r.agyYoloDriver = base.yoloCopy()
		created = true
	}
	if !r.agyYoloStarted {
		startCtx := r.runCtx
		if startCtx == nil {
			startCtx = ctx
		}
		if err := r.startAcpDriver(startCtx, r.agyYoloDriver); err != nil {
			if created {
				r.agyYoloDriver = nil
			}
			return nil, "", retired, fmt.Errorf("start agy YOLO acp driver: %w", err)
		}
		r.agyYoloStarted = true
	}
	sig = r.driverSigLocked(protocol.AdapterAgy, r.agyYoloDriver)
	return r.agyYoloDriver, sig, retired, nil
}

// replaceStaleSharedDriverNoSweep retires staleDrv (if it is still active), builds a fresh
// driver from r.agentMgr, and starts it. Caller holds slot.mu and MUST sweep retired drivers
// after unlocking slot.mu.
func (r *Runner) replaceStaleSharedDriverNoSweep(ctx context.Context, adapter protocol.Adapter, wantsAgyYolo bool, staleDrv AcpAdapterDriver) (drv AcpAdapterDriver, sig string, retired bool, err error) {
	if adapter == "" {
		adapter = protocol.AdapterAgy
	}
	if r.agentMgr == nil {
		return nil, "", false, errors.New("agent manager unavailable for driver rebuild")
	}
	r.driverMu.Lock()
	defer r.driverMu.Unlock()

	if wantsAgyYolo {
		if r.agyYoloDriver == staleDrv {
			newBase, newSig, built := r.agentMgr.BuildDriverFor(protocol.AdapterAgy)
			if !built || newBase == nil {
				return nil, "", false, fmt.Errorf("adapter %q is not configured or disabled on runner %s", protocol.AdapterAgy, r.cfg.MachineID)
			}
			if r.retireAgyYoloLocked() {
				retired = true
			}
			if oldStd := r.drivers[protocol.AdapterAgy]; oldStd != nil && r.driverStarted[protocol.AdapterAgy] {
				r.retiredDrivers = append(r.retiredDrivers, oldStd)
				retired = true
			}
			r.drivers[protocol.AdapterAgy] = newBase
			r.driverBins[protocol.AdapterAgy] = newSig
			delete(r.driverStarted, protocol.AdapterAgy)
		} else if r.refreshDriverIfStaleLocked(protocol.AdapterAgy) {
			retired = true
		}

		if r.drivers[protocol.AdapterAgy] == nil {
			return nil, "", retired, fmt.Errorf("adapter %q is not configured or disabled on runner %s", protocol.AdapterAgy, r.cfg.MachineID)
		}
		created := false
		if r.agyYoloDriver == nil {
			base, ok := r.drivers[protocol.AdapterAgy].(*AgyAcpDriver)
			if !ok || base.skipsPermissions() {
				return nil, "", retired, errors.New("standard agy driver is unavailable for YOLO isolation")
			}
			r.agyYoloDriver = base.yoloCopy()
			created = true
		}
		if !r.agyYoloStarted {
			startCtx := r.runCtx
			if startCtx == nil {
				startCtx = ctx
			}
			if err := r.startAcpDriver(startCtx, r.agyYoloDriver); err != nil {
				if created {
					r.agyYoloDriver = nil
				}
				return nil, "", retired, fmt.Errorf("start agy YOLO acp driver: %w", err)
			}
			r.agyYoloStarted = true
		}
		return r.agyYoloDriver, r.driverSigLocked(protocol.AdapterAgy, r.agyYoloDriver), retired, nil
	}

	if r.drivers[adapter] == staleDrv {
		newDrv, newSig, built := r.agentMgr.BuildDriverFor(adapter)
		if !built || newDrv == nil {
			return nil, "", false, fmt.Errorf("adapter %q is not configured or disabled on runner %s", adapter, r.cfg.MachineID)
		}
		if adapter == protocol.AdapterAgy {
			if r.retireAgyYoloLocked() {
				retired = true
			}
		}
		if r.driverStarted[adapter] && staleDrv != nil {
			r.retiredDrivers = append(r.retiredDrivers, staleDrv)
			retired = true
		}
		r.drivers[adapter] = newDrv
		r.driverBins[adapter] = newSig
		delete(r.driverStarted, adapter)
	} else if r.refreshDriverIfStaleLocked(adapter) {
		retired = true
	}

	curDrv := r.drivers[adapter]
	if curDrv == nil {
		return nil, "", retired, fmt.Errorf("adapter %q is not configured or disabled on runner %s", adapter, r.cfg.MachineID)
	}
	if adapter == protocol.AdapterAgy && agyDriverSkipsPermissions(curDrv) {
		return nil, "", retired, errors.New("standard agy driver must not start with skip-permissions flag")
	}
	if !r.driverStarted[adapter] {
		startCtx := r.runCtx
		if startCtx == nil {
			startCtx = ctx
		}
		if err := r.startAcpDriver(startCtx, curDrv); err != nil {
			return nil, "", retired, fmt.Errorf("start %s acp driver: %w", adapter, err)
		}
		r.driverStarted[adapter] = true
	}
	return curDrv, r.driverSigLocked(adapter, curDrv), retired, nil
}

// syncDriversFromAgentManager refreshes configured drivers and ready adapters from AgentManager probes
// without killing live running attempts; replaced/removed drivers are retired and closed once idle.
func (r *Runner) syncDriversFromAgentManager(probes []protocol.AgentProbe) {
	if r.agentMgr == nil {
		return
	}
	ready := make([]protocol.Adapter, 0, len(probes))
	r.driverMu.Lock()
	for _, p := range probes {
		if !p.Enabled || p.State != protocol.AgentStateReady {
			// Guard against transient ENOENT during periodic ProbeAllWithRev (e.g. mid-atomic-update):
			// if the adapter is enabled, already has an active driver with a recorded signature, and the
			// executable is back on disk now, keep (same sig) or rotate (new sig) instead of wiping it.
			transientMissing := p.Enabled &&
				(p.State == protocol.AgentStateNotInstalled || p.HintCode == "bin_not_found" || p.State == protocol.AgentStateMissingBridge) &&
				r.drivers[p.Adapter] != nil &&
				r.driverBins[p.Adapter] != ""
			if transientMissing {
				if curSig, ok := r.agentMgr.DriverSignatureFor(p.Adapter); ok && curSig != "" {
					ready = append(ready, p.Adapter)
					if curSig == r.driverBins[p.Adapter] {
						continue
					}
					if drv, sig, built := r.agentMgr.BuildDriverFor(p.Adapter); built && drv != nil && sig != "" {
						if sig == r.driverBins[p.Adapter] {
							continue
						}
						if p.Adapter == protocol.AdapterAgy {
							r.retireAgyYoloLocked()
						}
						if oldDrv := r.drivers[p.Adapter]; oldDrv != nil && r.driverStarted[p.Adapter] {
							r.retiredDrivers = append(r.retiredDrivers, oldDrv)
						}
						r.drivers[p.Adapter] = drv
						r.driverBins[p.Adapter] = sig
						delete(r.driverStarted, p.Adapter)
						continue
					}
					continue
				}
			}

			if p.Adapter == protocol.AdapterAgy {
				r.retireAgyYoloLocked()
			}
			// Refuse future dispatches for disabled/unready adapters while leaving in-flight sessions undisturbed.
			if oldDrv := r.drivers[p.Adapter]; oldDrv != nil && r.driverStarted[p.Adapter] {
				r.retiredDrivers = append(r.retiredDrivers, oldDrv)
			}
			delete(r.drivers, p.Adapter)
			delete(r.driverBins, p.Adapter)
			delete(r.driverStarted, p.Adapter)
			continue
		}
		ready = append(ready, p.Adapter)
		if drv, sig, ok := r.agentMgr.BuildDriverFor(p.Adapter); ok {
			if existingSig, has := r.driverBins[p.Adapter]; has && existingSig == sig && r.drivers[p.Adapter] != nil {
				continue
			}
			if p.Adapter == protocol.AdapterAgy {
				r.retireAgyYoloLocked()
			}
			if oldDrv := r.drivers[p.Adapter]; oldDrv != nil && r.driverStarted[p.Adapter] {
				r.retiredDrivers = append(r.retiredDrivers, oldDrv)
			}
			r.drivers[p.Adapter] = drv
			r.driverBins[p.Adapter] = sig
			delete(r.driverStarted, p.Adapter)
		}
	}
	r.supportedAdps = ready
	r.driverMu.Unlock()

	r.sweepRetiredDrivers()
}

// retireAdapterDriver moves any started driver for adp into retiredDrivers, clears the active slot,
// and triggers an immediate sweep so the next sync/dispatch builds a fresh ACP process (e.g. picking up
// updated credentials on disk) while any in-flight sessions drain gracefully.
func (r *Runner) retireAdapterDriver(adp protocol.Adapter) {
	if adp == "" {
		return
	}
	r.driverMu.Lock()
	if adp == protocol.AdapterAgy {
		r.retireAgyYoloLocked()
	}
	if oldDrv := r.drivers[adp]; oldDrv != nil && r.driverStarted[adp] {
		r.retiredDrivers = append(r.retiredDrivers, oldDrv)
	}
	delete(r.drivers, adp)
	delete(r.driverBins, adp)
	delete(r.driverStarted, adp)
	r.driverMu.Unlock()

	r.sweepRetiredDrivers()
}

func (r *Runner) retireAgyYoloLocked() bool {
	retired := false
	if r.agyYoloStarted && r.agyYoloDriver != nil {
		r.retiredDrivers = append(r.retiredDrivers, r.agyYoloDriver)
		retired = true
	}
	r.agyYoloDriver = nil
	r.agyYoloStarted = false
	return retired
}

func (r *Runner) sweepRetiredDrivers() {
	r.driverMu.Lock()
	if len(r.retiredDrivers) == 0 {
		r.driverMu.Unlock()
		return
	}
	retiredSet := make(map[AcpAdapterDriver]bool, len(r.retiredDrivers))
	for _, drv := range r.retiredDrivers {
		if drv != nil {
			retiredSet[drv] = true
		}
	}
	r.driverMu.Unlock()

	// Close any idle live sessions still pinned to a retired driver (standard or YOLO)
	// before checking active usage so replaced drivers don't stay alive indefinitely.
	// Never close a session while any unfinalized attempt still owns it (including the
	// post-prompt window before swarm_monitoring or finalization completes).
	r.mu.Lock()
	sessions := make([]*sessionSlot, 0, len(r.sessions))
	for _, s := range r.sessions {
		sessions = append(sessions, s)
	}
	activeAttempts := make([]*attemptContext, 0, len(r.attempts))
	for _, a := range r.attempts {
		activeAttempts = append(activeAttempts, a)
	}
	r.mu.Unlock()

	busySessions := map[string]bool{}
	for _, a := range activeAttempts {
		a.mu.Lock()
		active := !a.finalized
		wbID := a.dispatch.WBSessionID
		if wbID == "" && a.slot != nil {
			wbID = a.slot.wbSessionID
		}
		a.mu.Unlock()
		if active && wbID != "" {
			busySessions[wbID] = true
		}
	}

	type idleRetiredCandidate struct {
		wbSessionID string
		driver      AcpAdapterDriver
		sid         acp.SessionId
	}
	var idleRetired []idleRetiredCandidate
	for _, s := range sessions {
		if busySessions[s.wbSessionID] {
			continue
		}
		s.mu.Lock()
		if s.driver != nil && retiredSet[s.driver] && !s.inFlightPrompt && s.runtimeState == protocol.SessionLive && s.providerSessionID != "" {
			idleRetired = append(idleRetired, idleRetiredCandidate{
				wbSessionID: s.wbSessionID,
				driver:      s.driver,
				sid:         s.providerSessionID,
			})
		}
		s.mu.Unlock()
	}
	if r.onBeforeSweepIdleCloseHook != nil {
		r.onBeforeSweepIdleCloseHook()
	}
	for _, cand := range idleRetired {
		cctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		_, _ = r.closeSessionSafelyForExpected(cctx, cand.wbSessionID, cand.driver, cand.sid, false)
		cancel()
	}

	// Snapshot sessions & attempts under r.mu, then inspect slot/attempt locks OUTSIDE r.mu
	// to strictly preserve lock ordering (slot.mu / att.mu -> r.mu) and avoid ABBA deadlocks.
	r.mu.Lock()
	sessions = make([]*sessionSlot, 0, len(r.sessions))
	for _, s := range r.sessions {
		sessions = append(sessions, s)
	}
	attempts := make([]*attemptContext, 0, len(r.attempts))
	for _, a := range r.attempts {
		attempts = append(attempts, a)
	}
	r.mu.Unlock()

	inUse := map[AcpAdapterDriver]bool{}
	for _, s := range sessions {
		s.mu.Lock()
		if s.driver != nil && s.runtimeState != protocol.SessionDead && s.runtimeState != protocol.SessionIdleClosed {
			inUse[s.driver] = true
		}
		s.mu.Unlock()
	}
	for _, a := range attempts {
		a.mu.Lock()
		if a.driver != nil && !a.finalized {
			inUse[a.driver] = true
		}
		a.mu.Unlock()
	}

	if r.onBeforeSweepCloseHook != nil {
		r.onBeforeSweepCloseHook()
	}

	r.driverMu.Lock()
	var toClose []AcpAdapterDriver
	keep := r.retiredDrivers[:0]
	for _, drv := range r.retiredDrivers {
		if drv == nil {
			continue
		}
		// Only evaluate drivers that were already retired BEFORE inUse was snapshotted;
		// keep any drivers appended concurrently for the next sweep so an active newly-retired
		// driver is never closed against a stale inUse snapshot.
		if !retiredSet[drv] || inUse[drv] {
			keep = append(keep, drv)
		} else {
			toClose = append(toClose, drv)
		}
	}
	r.retiredDrivers = keep
	r.driverMu.Unlock()

	for _, drv := range toClose {
		cctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		_ = drv.Close(cctx)
		cancel()
	}
}
