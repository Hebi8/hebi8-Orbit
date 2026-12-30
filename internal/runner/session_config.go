package runner

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	acp "github.com/coder/acp-go-sdk"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"time"
)

func (r *Runner) syncSlotMetaLocked(slot *sessionSlot) {
	if slot == nil || slot.wbSessionID == "" {
		return
	}
	meta := liveSlotMeta{
		adapter:    slot.adapter,
		live:       slot.runtimeState == protocol.SessionLive && slot.providerSessionID != "",
		inFlight:   slot.inFlightPrompt,
		locked:     slot.locked,
		lastActive: slot.lastActivityAt,
	}
	r.mu.Lock()
	if meta.live {
		r.slotMeta[slot.wbSessionID] = meta
	} else {
		delete(r.slotMeta, slot.wbSessionID)
	}
	r.mu.Unlock()
}

func (r *Runner) isolateAndCloseSession(slot *sessionSlot, sid acp.SessionId) {
	var adapter protocol.Adapter
	var pinnedDrv AcpAdapterDriver
	var isScoped bool
	if slot != nil {
		slot.mu.Lock()
		slot.locked = true
		slot.runtimeState = protocol.SessionDead
		slot.orbitMCPAttached = false
		slot.attachedMCPHash = ""
		r.revokeSessionDelegateTokenLocked(slot)
		adapter = slot.adapter
		pinnedDrv = slot.driver
		isScoped = slot.scopedDriver
		slot.driver = nil
		slot.scopedDriver = false
		slot.driverSig = ""
		slot.projectEnvHash = ""
		slot.sessionOpts = nil
		slot.sessionModes = nil
		r.revokeSessionDelegateTokenLocked(slot)
		if sid == "" {
			sid = slot.providerSessionID
		}
		r.syncSlotMetaLocked(slot)
		slot.mu.Unlock()
	}
	if sid != "" {
		r.mu.Lock()
		delete(r.pendingCommands, sid)
		delete(r.pendingTitles, sid)
		delete(r.sessionTask, sid)
		r.mu.Unlock()
		drv := pinnedDrv
		if drv == nil {
			drv, _ = r.driverForSession(adapter, sid)
		}
		if drv != nil {
			cctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			_ = drv.CloseSession(cctx, sid)
			cancel()
		}
	}
	if isScoped && pinnedDrv != nil {
		cctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = pinnedDrv.Close(cctx)
		cancel()
	}
	r.sweepRetiredDrivers()
}

func (r *Runner) releaseWorkerReservation(att *attemptContext) {
	if att == nil {
		return
	}
	att.mu.Lock()
	had := att.reservedWorker
	adp := att.reservedWorkerAdapter
	att.reservedWorker = false
	att.reservedWorkerAdapter = ""
	att.mu.Unlock()
	if !had {
		return
	}
	r.mu.Lock()
	if r.reservedWorkers > 0 {
		r.reservedWorkers--
	}
	if adp != "" && r.reservedByAdapter[adp] > 0 {
		r.reservedByAdapter[adp]--
	}
	r.mu.Unlock()
}

func (r *Runner) effectiveMaxLiveWorkers(adapter protocol.Adapter) int {
	globalCap, adapterCap := r.workerCaps(adapter)
	if adapterCap > 0 && (globalCap <= 0 || adapterCap < globalCap) {
		return adapterCap
	}
	return globalCap
}

func (r *Runner) workerCaps(adapter protocol.Adapter) (globalCap int, adapterCap int) {
	if adapter == "" {
		adapter = protocol.AdapterAgy
	}
	globalCap = r.cfg.MaxLiveWorkers
	if r.agentMgr != nil {
		adapterCap = r.agentMgr.EffectiveMaxWorkers(adapter)
	}
	return globalCap, adapterCap
}

// reserveLiveWorkerSlot atomically enforces BOTH per-adapter and global MaxLiveWorkers caps (S1)
// using r.slotMeta under r.mu ONLY (zero r.mu -> slot.mu nesting, eliminating ABBA deadlocks!).
func (r *Runner) reserveLiveWorkerSlot(ctx context.Context, att *attemptContext, wbSessionID string) error {
	targetAdp := att.dispatch.Adapter
	if targetAdp == "" {
		targetAdp = protocol.AdapterAgy
	}
	globalCap, adapterCap := r.workerCaps(targetAdp)
	if globalCap <= 0 && adapterCap <= 0 {
		return nil
	}
	type cand struct {
		wbID       string
		lastActive time.Time
	}
	notifiedWait := false
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		globalCap, adapterCap = r.workerCaps(targetAdp)
		if globalCap <= 0 && adapterCap <= 0 {
			return nil
		}

		r.mu.Lock()
		if meta, ok := r.slotMeta[wbSessionID]; ok && meta.live && !meta.locked && (meta.adapter == "" || meta.adapter == targetAdp) {
			r.mu.Unlock()
			return nil
		}

		totalLive := 0
		adapterLive := 0
		var allIdle []cand
		var adapterIdle []cand
		for wbID, meta := range r.slotMeta {
			if !meta.live {
				continue
			}
			totalLive++
			if meta.adapter == targetAdp {
				adapterLive++
			}
			if wbID != wbSessionID && !meta.inFlight {
				c := cand{wbID: wbID, lastActive: meta.lastActive}
				allIdle = append(allIdle, c)
				if meta.adapter == targetAdp {
					adapterIdle = append(adapterIdle, c)
				}
			}
		}

		adapterOK := adapterCap <= 0 || (adapterLive+r.reservedByAdapter[targetAdp] < adapterCap)
		globalOK := globalCap <= 0 || (totalLive+r.reservedWorkers < globalCap)
		if adapterOK && globalOK {
			r.reservedWorkers++
			r.reservedByAdapter[targetAdp]++
			r.mu.Unlock()
			att.mu.Lock()
			att.reservedWorker = true
			att.reservedWorkerAdapter = targetAdp
			att.mu.Unlock()
			if notifiedWait {
				r.setAttemptState(att, protocol.AttemptPreparing, map[string]any{
					"state": string(protocol.AttemptPreparing),
				})
			}
			return nil
		}
		r.mu.Unlock()

		// Evict only matching-adapter idle slots if per-adapter cap is full; evict any idle slot if global cap is full.
		evictPool := allIdle
		waitCap := globalCap
		if !adapterOK {
			evictPool = adapterIdle
			waitCap = adapterCap
		}
		evicted := false
		if len(evictPool) > 0 {
			sort.Slice(evictPool, func(i, j int) bool {
				return evictPool[i].lastActive.Before(evictPool[j].lastActive)
			})
			for _, c := range evictPool {
				if closed, _ := r.CloseSessionSafely(ctx, c.wbID); closed {
					evicted = true
					break
				}
			}
		}
		if evicted {
			continue
		}

		if !notifiedWait {
			notifiedWait = true
			r.setAttemptState(att, protocol.AttemptWaitingResource, map[string]any{
				"state":         string(protocol.AttemptWaitingResource),
				"waitingReason": fmt.Sprintf("等待可用 Worker 槽位（上限 %d）", waitCap),
			})
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// ensureSessionReadyLocked implements Spike Boundary #2 verbatim:
//   - Hard check: reuse requires same machine, same adapter, unlocked slot, and expectedSessionCwd == worktreePath.
//   - On ForceNewProviderSession: detach/close any existing session on slot and force a fresh NewSession.
//   - On cold restore: ResumeSession (0 replay) -> LoadSession (swallow replay) -> NewSession.
//   - IRON LAW: Always calls SetConfigOption per desired option with 10s timeout and verifies currentValue!
//   - TemporaryThoughtLevel applies for this attempt only without mutating DesiredConfig, returning optional
//     (restoreThoughtOptID, restoreThoughtOptVal) to restore after Prompt returns.
func (r *Runner) ensureSessionReadyLocked(ctx context.Context, att *attemptContext, slot *sessionSlot) (acp.SessionId, string, bool, string, string, error) {
	d := att.dispatch
	adapter := d.Adapter
	if adapter == "" {
		adapter = protocol.AdapterAgy
	}
	att.mu.Lock()
	worktreePath := att.worktreePath
	att.mu.Unlock()

	// Stage a CWD change independently. Opening or configuring the replacement
	// must not retire the live driver, session or delegate token on failure.
	var previous *sessionSlot
	if switchingSessionDirectory(d, worktreePath) {
		previous = slot
		slot = &sessionSlot{wbSessionID: previous.wbSessionID}
	}

	expectedSID := acp.SessionId(d.ProviderSessionID)
	expectedCWD := d.ExpectedSessionCWD
	if expectedSID == "" && slot.providerSessionID != "" {
		expectedSID = slot.providerSessionID
		expectedCWD = slot.cwd
	}
	if d.ForceNewProviderSession {
		expectedSID = ""
		expectedCWD = ""
	}

	desiredEnvHash := hashProjectEnv(d.ProjectEnv)
	requestedMCPNames := protocol.NormalizeMCPNamesCSV(d.DesiredConfig["mcps"])
	externalMCPs, desiredMCPHash, mcpErr := r.resolveRequestedMCPs(requestedMCPNames)
	if mcpErr != nil {
		return "", "", false, "", "", mcpErr
	}
	wantsAgyYolo := protocol.IsAgyYoloMode(adapter, d.DesiredConfig["mode"])
	if wantsAgyYolo && !d.ExplicitFullPermission {
		return "", "", false, "", "", errors.New("agy YOLO requires explicit full permission for this turn")
	}
	wantsPiYolo := adapter == protocol.AdapterPi &&
		(protocol.IsFullBypassMode(d.DesiredConfig["mode"]) ||
			protocol.IsFullBypassMode(d.DesiredConfig["approvals"]) ||
			protocol.IsFullBypassMode(d.DesiredConfig["_approvals"]))
	if wantsPiYolo && !d.ExplicitFullPermission {
		return "", "", false, "", "", errors.New("pi YOLO requires explicit full permission for this turn")
	}
	oldAgyYolo := agyDriverSkipsPermissions(slot.driver)
	modeChanged := adapter == protocol.AdapterAgy && slot.driver != nil && oldAgyYolo != wantsAgyYolo
	sameAdapter := slot.adapter == "" || slot.adapter == adapter
	canReuse := !d.ForceNewProviderSession &&
		!slot.locked &&
		sameAdapter &&
		expectedSID != "" &&
		expectedCWD != "" &&
		filepath.Clean(expectedCWD) == filepath.Clean(worktreePath)

	envChanged := slot.driver != nil && slot.projectEnvHash != desiredEnvHash
	adapterChanged := slot.driver != nil && slot.adapter != "" && slot.adapter != adapter
	existingScopedSig := slot.driverSig
	if existingScopedSig == "" {
		if d, ok := slot.driver.(*AgyAcpDriver); ok && d != nil {
			existingScopedSig = d.launchSig
		}
	}
	scopedBinChanged := false
	if slot.scopedDriver && slot.driver != nil && r.agentMgr != nil && r.cfg.ScopedDriverFactory == nil && existingScopedSig != "" {
		if curSig, ok := r.agentMgr.DriverSignatureFor(adapter); ok && curSig != existingScopedSig {
			scopedBinChanged = true
		}
	}
	needReplaceScoped := slot.scopedDriver && slot.driver != nil && (!canReuse || envChanged || modeChanged || scopedBinChanged)
	needsRetiredSweep := false
	detachOldDriver := func(oldDrv AcpAdapterDriver, oldScoped bool, oldSID acp.SessionId) {
		slot.driver = nil
		slot.scopedDriver = false
		slot.driverSig = ""
		slot.projectEnvHash = ""
		slot.providerSessionID = ""
		slot.attachedMCPHash = ""
		slot.sessionOpts = nil
		slot.sessionModes = nil
		r.revokeSessionDelegateTokenLocked(slot)
		if oldSID != "" {
			r.mu.Lock()
			delete(r.pendingCommands, oldSID)
			delete(r.pendingTitles, oldSID)
			delete(r.sessionTask, oldSID)
			r.mu.Unlock()
		}
		if oldSID != "" && oldDrv != nil {
			cctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			_ = oldDrv.CloseSession(cctx, oldSID)
			cancel()
		}
		if oldScoped && oldDrv != nil {
			cctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			_ = oldDrv.Close(cctx)
			cancel()
		}
		if !oldScoped && oldDrv != nil {
			needsRetiredSweep = true
		}
	}
	mcpChanged := slot.driver != nil &&
		slot.providerSessionID != "" &&
		slot.attachedMCPHash != desiredMCPHash
	if envChanged || adapterChanged || needReplaceScoped || modeChanged || (d.ForceNewProviderSession && (slot.driver != nil || slot.providerSessionID != "")) {
		detachOldDriver(slot.driver, slot.scopedDriver, slot.providerSessionID)
		slot.locked = false
	} else if mcpChanged {
		// Close the warm in-memory provider session without tearing down the driver process
		// so reusingLiveInMemory becomes false while canReuse preserves expectedSID and flows
		// cleanly into ResumeSession -> LoadSession -> NewSession with updated McpServers.
		oldSID := slot.providerSessionID
		oldDrv := slot.driver
		slot.providerSessionID = ""
		slot.attachedMCPHash = ""
		slot.sessionOpts = nil
		slot.sessionModes = nil
		r.revokeSessionDelegateTokenLocked(slot)
		r.mu.Lock()
		delete(r.pendingCommands, oldSID)
		delete(r.pendingTitles, oldSID)
		delete(r.sessionTask, oldSID)
		r.mu.Unlock()
		cctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = oldDrv.CloseSession(cctx, oldSID)
		cancel()
	}
	if d.ForceNewProviderSession {
		slot.locked = false
	}

	prevDrv := slot.driver
	prevScoped := slot.scopedDriver
	prevSID := slot.providerSessionID

	buildAndStartScopedDriver := func() (AcpAdapterDriver, string, error) {
		var (
			scopedDrv AcpAdapterDriver
			scopedSig string
			bErr      error
		)
		if r.cfg.ScopedDriverFactory != nil {
			scopedDrv, bErr = r.cfg.ScopedDriverFactory(adapter, d.ProjectEnv)
			if bErr != nil {
				return nil, "", fmt.Errorf("build %s acp driver with project env: %w", adapter, bErr)
			}
		} else {
			var ok bool
			scopedDrv, scopedSig, ok = r.agentMgr.BuildDriverWithEnvFor(adapter, d.ProjectEnv)
			if !ok || scopedDrv == nil {
				return nil, "", fmt.Errorf("adapter %q is not configured or disabled on runner %s", adapter, r.cfg.MachineID)
			}
		}
		if adapter == protocol.AdapterAgy && agyDriverSkipsPermissions(scopedDrv) {
			return nil, "", errors.New("standard agy scoped driver must not start with skip-permissions flag")
		}
		if wantsAgyYolo {
			base, ok := scopedDrv.(*AgyAcpDriver)
			if !ok || base.skipsPermissions() {
				return nil, "", errors.New("standard agy scoped driver is unavailable for YOLO isolation")
			}
			scopedDrv = base.yoloCopy()
		}
		startCtx := r.runCtx
		if startCtx == nil {
			startCtx = ctx
		}
		if sErr := r.startAcpDriver(startCtx, scopedDrv); sErr != nil {
			cctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			_ = scopedDrv.Close(cctx)
			cancel()
			return nil, "", fmt.Errorf("start %s acp driver with project env: %w", adapter, sErr)
		}
		return scopedDrv, scopedSig, nil
	}

	var drv AcpAdapterDriver
	var usedSig string
	var err error
	usingScoped := false
	createdScoped := false
	if canReuse && !envChanged && slot.driver != nil && slot.scopedDriver {
		drv = slot.driver
		usedSig = existingScopedSig
		usingScoped = true
	} else if len(d.ProjectEnv) > 0 && (r.cfg.ScopedDriverFactory != nil || r.agentMgr != nil) {
		scopedDrv, scopedSig, bErr := buildAndStartScopedDriver()
		if bErr != nil {
			return "", "", needsRetiredSweep, "", "", bErr
		}
		drv = scopedDrv
		usedSig = scopedSig
		slot.scopedDriver = true
		slot.driverSig = scopedSig
		usingScoped = true
		createdScoped = true
	} else {
		var retired bool
		if wantsAgyYolo {
			drv, usedSig, retired, err = r.ensureAgyYoloDriverStartedInternal(ctx, false)
		} else {
			drv, usedSig, retired, err = r.ensureDriverStartedInternal(ctx, adapter, false)
		}
		if retired {
			needsRetiredSweep = true
		}
		if err != nil {
			return "", "", needsRetiredSweep, "", "", err
		}
		// If config-rev reload or binary refresh replaced the shared standard or YOLO driver while
		// this slot still pointed to the retired driver, close the old session cleanly before binding to the new driver.
		if prevDrv != nil && prevDrv != drv {
			detachOldDriver(prevDrv, prevScoped, prevSID)
		}
		if canReuse && !envChanged && slot.driver != nil && slot.driver == drv {
			drv = slot.driver
		}
		slot.scopedDriver = false
		slot.driverSig = ""
	}
	slot.driver = drv
	slot.projectEnvHash = desiredEnvHash
	att.mu.Lock()
	att.driver = drv
	att.mu.Unlock()

	cleanupNewScoped := func() {
		if !createdScoped || drv == nil {
			return
		}
		slot.driver = nil
		slot.scopedDriver = false
		slot.driverSig = ""
		slot.projectEnvHash = ""
		slot.sessionOpts = nil
		slot.sessionModes = nil
		att.mu.Lock()
		if att.driver == drv {
			att.driver = nil
		}
		att.mu.Unlock()
		cctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = drv.Close(cctx)
		cancel()
	}

	promptText := d.Prompt
	if d.Adapter == protocol.AdapterAgy {
		promptText = withBareCompactFocus(promptText)
	}
	prependContract := false

	reusingLiveInMemory := canReuse && !envChanged && !mcpChanged && drv.IsSessionLiveInMemory(expectedSID)
	var (
		delegateToken string
		mcpServerName string
		hasOrbitMCP   bool
		mcpServers    []acp.McpServer
		mcpAttached   bool
	)
	// prepareFreshSessionMCP mints a brand-new delegateToken and resolves the deterministic
	// per-wbSessionID MCP server name for a single ACP session open/resume/load attempt,
	// after revoking any prior token, then appends resolved external MCP servers.
	externalMCPRequired := len(externalMCPs) > 0
	prepareFreshSessionMCP := func() context.Context {
		r.revokeSessionDelegateTokenLocked(slot)
		delegateToken = r.ensureSessionDelegateTokenLocked(slot, d)
		mcpServerName = r.orbitMCPServerNameForWBSession(slot.wbSessionID)
		orbitServers := r.buildOrbitMCPServers(d, delegateToken, mcpServerName)
		hasOrbitMCP = len(orbitServers) > 0
		if !hasOrbitMCP {
			r.revokeSessionDelegateTokenLocked(slot)
		}
		mcpServers = make([]acp.McpServer, 0, len(orbitServers)+len(externalMCPs))
		mcpServers = append(mcpServers, orbitServers...)
		mcpServers = append(mcpServers, externalMCPs...)
		mcpAttached = false
		sctx := WithSessionMCPAttachReport(WithSessionMCPServers(ctx, mcpServers), &mcpAttached)
		if drv != nil && drv.SupportsMetaSystemPrompt() && strings.TrimSpace(d.SystemPromptAppend) != "" {
			sctx = WithSessionSystemPromptAppend(sctx, d.SystemPromptAppend)
		}
		if externalMCPRequired {
			sctx = WithSessionMCPRequired(sctx, true)
		}
		return sctx
	}
	formatSessionOpenError := func(op string, openErr error) error {
		if len(externalMCPs) > 0 {
			return sanitizeExternalMCPSessionError(op, adapter, r.cfg.MachineID, requestedMCPNames, openErr)
		}
		return fmt.Errorf("%s (%s): %w", op, adapter, openErr)
	}
	formatSessionRebuildError := func(op string, openErr, rebuildErr error) error {
		if len(externalMCPs) > 0 {
			return fmt.Errorf("%w (stale driver rebuild failed)",
				sanitizeExternalMCPSessionError(op, adapter, r.cfg.MachineID, requestedMCPNames, openErr))
		}
		return fmt.Errorf("%s (%s): %w (stale driver rebuild failed: %v)", op, adapter, openErr, rebuildErr)
	}

	retriedStaleDriver := false
	shouldRebuildForStale := func(opErr error) bool {
		if retriedStaleDriver || opErr == nil || r.agentMgr == nil {
			return false
		}
		if ctx.Err() != nil || errors.Is(opErr, context.Canceled) {
			return false
		}
		if usingScoped && r.cfg.ScopedDriverFactory != nil {
			return false
		}
		if usedSig == "" && !isAgentManagerDriver(drv) {
			return false
		}
		curSig, ok := r.agentMgr.DriverSignatureFor(adapter)
		if !ok || curSig == "" {
			return false
		}
		if usedSig != "" && curSig != usedSig {
			return true
		}
		return isStaleExecutableSessionError(opErr, driverBinPath(drv, usedSig))
	}

	rebuildStaleDriver := func() error {
		retriedStaleDriver = true
		r.revokeSessionDelegateTokenLocked(slot)
		slot.sessionOpts = nil
		slot.sessionModes = nil

		staleDrv := drv
		if usingScoped {
			slot.driver = nil
			slot.scopedDriver = false
			slot.driverSig = ""
			slot.projectEnvHash = ""
			att.mu.Lock()
			if att.driver == staleDrv {
				att.driver = nil
			}
			att.mu.Unlock()
			drv = nil
			usedSig = ""
			createdScoped = false
			if staleDrv != nil {
				cctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				_ = staleDrv.Close(cctx)
				cancel()
			}
			newDrv, newSig, bErr := buildAndStartScopedDriver()
			if bErr != nil {
				return bErr
			}
			drv = newDrv
			usedSig = newSig
			createdScoped = true
			slot.driver = drv
			slot.scopedDriver = true
			slot.driverSig = newSig
			slot.projectEnvHash = desiredEnvHash
			att.mu.Lock()
			att.driver = drv
			att.mu.Unlock()
			return nil
		}

		needsRetiredSweep = true
		newDrv, newSig, _, rErr := r.replaceStaleSharedDriverNoSweep(ctx, adapter, wantsAgyYolo, staleDrv)
		if rErr != nil {
			slot.driver = nil
			slot.driverSig = ""
			att.mu.Lock()
			if att.driver == staleDrv {
				att.driver = nil
			}
			att.mu.Unlock()
			drv = nil
			usedSig = ""
			return rErr
		}
		drv = newDrv
		usedSig = newSig
		slot.driver = drv
		slot.scopedDriver = false
		slot.driverSig = ""
		slot.projectEnvHash = desiredEnvHash
		att.mu.Lock()
		att.driver = drv
		att.mu.Unlock()
		return nil
	}

	openNewSession := func() (acp.NewSessionResponse, error, error) {
		for {
			prependContract = false
			sysAppend := d.SystemPromptAppend
			if !drv.SupportsMetaSystemPrompt() && sysAppend != "" {
				prependContract = true
				sysAppend = ""
			}
			sessionCtx := prepareFreshSessionMCP()
			resp, opErr := drv.NewSession(sessionCtx, worktreePath, sysAppend)
			if opErr == nil {
				return resp, nil, nil
			}
			r.revokeSessionDelegateTokenLocked(slot)
			if !shouldRebuildForStale(opErr) {
				return resp, opErr, nil
			}
			if rebuildErr := rebuildStaleDriver(); rebuildErr != nil {
				return resp, opErr, rebuildErr
			}
		}
	}

	var sid acp.SessionId
	sessionOpts := slot.sessionOpts
	sessionModes := slot.sessionModes
	openedSession := false
	var resetReason protocol.SessionResetReason
	switch {
	case !canReuse:
		openedSession = true
		resp, err, rebuildErr := openNewSession()
		if err != nil {
			r.revokeSessionDelegateTokenLocked(slot)
			cleanupNewScoped()
			if rebuildErr != nil {
				return "", "", needsRetiredSweep, "", "", formatSessionRebuildError("new session", err, rebuildErr)
			}
			return "", "", needsRetiredSweep, "", "", formatSessionOpenError("new session", err)
		}
		slot.locked = false
		sid = resp.SessionId
		sessionOpts = resp.ConfigOptions
		sessionModes = resp.Modes
		if !d.ForceNewProviderSession {
			switch {
			case previous != nil || (expectedSID != "" && expectedCWD != "" && filepath.Clean(expectedCWD) != filepath.Clean(worktreePath)):
				resetReason = protocol.SessionResetWorktreeSwitched
			case expectedSID != "" && !sameAdapter:
				resetReason = protocol.SessionResetCrossAdapter
			case expectedSID != "":
				resetReason = protocol.SessionResetResumeFallback
			}
		}
		if !d.ForceNewProviderSession && expectedSID != "" && strings.TrimSpace(d.FallbackFreshPrompt) != "" {
			promptText = d.FallbackFreshPrompt
		}

	case !reusingLiveInMemory:
		openedSession = true
		resumed := false
		var lastResumeErr error
		for {
			prependContract = false
			lastResumeErr = nil
			rebuiltForStale := false
			if drv.SupportsResume() {
				sessionCtx := prepareFreshSessionMCP()
				if resp, err := drv.ResumeSession(sessionCtx, expectedSID, worktreePath); err == nil {
					sid = expectedSID
					sessionOpts = resp.ConfigOptions
					sessionModes = resp.Modes
					resumed = true
					break
				} else {
					r.revokeSessionDelegateTokenLocked(slot)
					lastResumeErr = err
					if shouldRebuildForStale(err) {
						if rebuildErr := rebuildStaleDriver(); rebuildErr != nil {
							cleanupNewScoped()
							return "", "", needsRetiredSweep, "", "", formatSessionRebuildError("resume session", err, rebuildErr)
						}
						rebuiltForStale = true
					}
				}
			}
			if rebuiltForStale {
				continue
			}
			if !resumed && drv.SupportsLoad() {
				sessionCtx := prepareFreshSessionMCP()
				if resp, err := drv.LoadSession(sessionCtx, expectedSID, worktreePath); err == nil {
					sid = expectedSID
					sessionOpts = resp.ConfigOptions
					sessionModes = resp.Modes
					resumed = true
					break
				} else {
					r.revokeSessionDelegateTokenLocked(slot)
					lastResumeErr = err
					if shouldRebuildForStale(err) {
						if rebuildErr := rebuildStaleDriver(); rebuildErr != nil {
							cleanupNewScoped()
							return "", "", needsRetiredSweep, "", "", formatSessionRebuildError("load session", err, rebuildErr)
						}
						rebuiltForStale = true
					}
				}
			}
			if rebuiltForStale {
				continue
			}

			if retriedStaleDriver && isStaleExecutableSessionError(lastResumeErr, driverBinPath(drv, usedSig)) {
				r.revokeSessionDelegateTokenLocked(slot)
				cleanupNewScoped()
				return "", "", needsRetiredSweep, "", "", formatSessionOpenError("resume session", lastResumeErr)
			}

			sysAppend := d.SystemPromptAppend
			if !drv.SupportsMetaSystemPrompt() && sysAppend != "" {
				prependContract = true
				sysAppend = ""
			}
			sessionCtx := prepareFreshSessionMCP()
			resp, err := drv.NewSession(sessionCtx, worktreePath, sysAppend)
			if err == nil {
				sid = resp.SessionId
				sessionOpts = resp.ConfigOptions
				sessionModes = resp.Modes
				resetReason = protocol.SessionResetResumeFallback
				// Cold recovery fallback (ResumeSession/LoadSession -> NewSession):
				// upgrade the bare incremental prompt to the Hub-bundled fresh Working View opening.
				if strings.TrimSpace(d.FallbackFreshPrompt) != "" {
					promptText = d.FallbackFreshPrompt
				}
				break
			}
			r.revokeSessionDelegateTokenLocked(slot)
			if shouldRebuildForStale(err) {
				if rebuildErr := rebuildStaleDriver(); rebuildErr != nil {
					cleanupNewScoped()
					return "", "", needsRetiredSweep, "", "", formatSessionRebuildError("fallback new session", err, rebuildErr)
				}
				// Rebuilt fresh driver during cold-recovery fallback: attempt ResumeSession/LoadSession
				// for expectedSID on the fresh driver FIRST before falling back to NewSession.
				continue
			}
			cleanupNewScoped()
			return "", "", needsRetiredSweep, "", "", formatSessionOpenError("fallback new session", err)
		}

	default:
		if slot.orbitMCPAttached {
			delegateToken = r.ensureSessionDelegateTokenLocked(slot, d)
		} else {
			r.revokeSessionDelegateTokenLocked(slot)
		}
		sid = expectedSID
	}
	if openedSession {
		if externalMCPRequired && !mcpAttached {
			slot.orbitMCPAttached = false
			slot.attachedMCPHash = ""
			r.revokeSessionDelegateTokenLocked(slot)
			if sid != "" && drv != nil {
				cctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				_ = drv.CloseSession(cctx, sid)
				cancel()
			}
			cleanupNewScoped()
			return "", "", needsRetiredSweep, "", "", sanitizeExternalMCPSessionError(
				"attach session",
				adapter,
				r.cfg.MachineID,
				requestedMCPNames,
				errors.New("invalid params: mcpServers unsupported"),
			)
		}
		if hasOrbitMCP && mcpAttached {
			slot.orbitMCPAttached = true
			slot.orbitMCPServerName = mcpServerName
		} else {
			// Driver either did not attach Orbit MCP or fell back internally to empty McpServers:
			// immediately revoke the delegate token handed to the failed initial request.
			r.revokeSessionDelegateTokenLocked(slot)
		}
		if len(externalMCPs) == 0 || mcpAttached {
			slot.attachedMCPHash = desiredMCPHash
		} else {
			slot.attachedMCPHash = ""
		}
	}
	slot.sessionOpts = sessionOpts
	slot.sessionModes = sessionModes

	tempThought := strings.TrimSpace(d.TemporaryThoughtLevel)
	desiredForApply := d.DesiredConfig
	var savedDesiredThoughtKey, savedDesiredThoughtVal string
	if tempThought != "" && len(d.DesiredConfig) > 0 {
		desiredForApply = make(map[string]string, len(d.DesiredConfig))
		for k, v := range d.DesiredConfig {
			if k == "thought_level" || k == "effort" || k == "reasoning_effort" {
				if strings.TrimSpace(v) != "" && savedDesiredThoughtVal == "" {
					savedDesiredThoughtKey = k
					savedDesiredThoughtVal = strings.TrimSpace(v)
				}
				continue
			}
			desiredForApply[k] = v
		}
	}

	// Pi YOLO is single-turn only: when an unauthorized follow-up reuses or resumes a Pi session
	// still in yolo mode without an explicit mode override, force reset to "policy" and verify it
	// before Prompt so pi-acp never silently skips permission gating across turns.
	if adapter == protocol.AdapterPi && !d.ExplicitFullPermission &&
		strings.TrimSpace(desiredForApply["mode"]) == "" &&
		strings.TrimSpace(desiredForApply["approvals"]) == "" &&
		strings.TrimSpace(desiredForApply["_approvals"]) == "" &&
		(protocol.IsFullBypassMode(currentSessionMode(sessionOpts, sessionModes)) || protocol.IsFullBypassMode(slot.appliedMode)) {
		cloned := make(map[string]string, len(desiredForApply)+1)
		for k, v := range desiredForApply {
			cloned[k] = v
		}
		cloned["mode"] = "policy"
		desiredForApply = cloned
	}

	// IRON LAW: Re-apply and strictly verify every desired config option before sending prompt
	updatedOpts, appliedMode, err := r.applyAndVerifyConfigForAdapter(ctx, adapter, drv, sid, desiredForApply, sessionOpts, sessionModes)
	if err != nil {
		// S1: Close the leaked ACP session (and any newly created project-scoped driver) on config failure,
		// and unconditionally revoke the session delegate token.
		slot.orbitMCPAttached = false
		slot.attachedMCPHash = ""
		r.revokeSessionDelegateTokenLocked(slot)
		cctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = drv.CloseSession(cctx, sid)
		cancel()
		cleanupNewScoped()
		return "", "", needsRetiredSweep, "", "", fmt.Errorf("CONFIG_APPLY_FAILED: %w", err)
	}
	if len(updatedOpts) > 0 {
		slot.sessionOpts = updatedOpts
		sessionOpts = updatedOpts
	}

	var restoreThoughtOptID, restoreThoughtOptVal string
	if tempThought != "" {
		var tmpOpts []acp.SessionConfigOption
		tmpOpts, restoreThoughtOptID, restoreThoughtOptVal = r.applyTemporaryThoughtLevel(ctx, drv, sid, tempThought, savedDesiredThoughtKey, savedDesiredThoughtVal, sessionOpts)
		if len(tmpOpts) > 0 {
			slot.sessionOpts = tmpOpts
		}
	}

	if previous != nil {
		ready := slot
		slot = previous
		detachOldDriver(slot.driver, slot.scopedDriver, slot.providerSessionID)
		slot.driver, slot.scopedDriver = ready.driver, ready.scopedDriver
		slot.driverSig, slot.projectEnvHash = ready.driverSig, ready.projectEnvHash
		slot.sessionOpts, slot.sessionModes = ready.sessionOpts, ready.sessionModes
		slot.delegateToken = ready.delegateToken
		slot.orbitMCPAttached, slot.orbitMCPServerName = ready.orbitMCPAttached, ready.orbitMCPServerName
		slot.attachedMCPHash = ready.attachedMCPHash
	}
	slot.appliedMode = appliedMode
	att.mu.Lock()
	att.appliedMode = appliedMode
	att.sessionResetReason = resetReason
	att.mu.Unlock()

	if prependContract && strings.TrimSpace(d.SystemPromptAppend) != "" {
		promptText = "<orbit_contract>\n" + d.SystemPromptAppend + "\n</orbit_contract>\n\n" + promptText
	}
	return sid, promptText, needsRetiredSweep, restoreThoughtOptID, restoreThoughtOptVal, nil
}

// applyTemporaryThoughtLevel best-effort lowers the thought/effort config option for a single
// attempt (e.g. Voice Mode downward-only medium effort clamp) without mutating DesiredConfig or
// failing adapters that do not advertise a thought-level option.
func (r *Runner) applyTemporaryThoughtLevel(
	ctx context.Context,
	drv AcpAdapterDriver,
	sid acp.SessionId,
	tempLevel string,
	savedDesiredKey string,
	savedDesiredVal string,
	currentOpts []acp.SessionConfigOption,
) ([]acp.SessionConfigOption, string, string) {
	tempLevel = strings.TrimSpace(tempLevel)
	if tempLevel == "" {
		return currentOpts, "", ""
	}
	lookupKey := savedDesiredKey
	if lookupKey == "" {
		lookupKey = "thought_level"
	}
	matched, resolvedID, resolvedVal := resolveConfigOptionTarget(currentOpts, lookupKey, tempLevel)
	if len(currentOpts) > 0 && matched == nil {
		// Adapter explicitly advertised options without any thought-level/effort option: skip cleanly.
		return currentOpts, "", ""
	}
	prevVal := ""
	if matched != nil {
		prevVal = strings.TrimSpace(string(matched.CurrentValue))
		if strings.EqualFold(tempLevel, "medium") && savedDesiredVal == "" {
			switch strings.ToLower(prevVal) {
			case "medium", "low", "minimal", "none", "off", "fast":
				return currentOpts, "", ""
			}
		}
		allowed := collectSelectOptionValues(matched.Options)
		if len(allowed) > 0 && !slices.Contains(allowed, resolvedVal) {
			isMediumClamp := strings.EqualFold(tempLevel, "medium")
			candidates := []string{tempLevel, "low", "minimal", "none", "off", "fast"}
			picked := ""
			for _, cand := range candidates {
				for _, av := range allowed {
					if strings.EqualFold(strings.TrimSpace(av), cand) {
						picked = av
						break
					}
				}
				if picked != "" {
					break
				}
			}
			if picked == "" {
				if isMediumClamp {
					// Voice effort clamp must never raise effort by falling back to an arbitrary allowed[0].
					return currentOpts, "", ""
				}
				picked = allowed[0]
			}
			resolvedVal = picked
		}
	}
	restoreVal := savedDesiredVal
	if restoreVal != "" && matched != nil {
		_, _, restoreVal = resolveConfigOptionTarget(currentOpts, lookupKey, restoreVal)
	}
	if restoreVal == "" {
		restoreVal = prevVal
	}
	if resolvedVal == "" || (prevVal != "" && resolvedVal == prevVal) {
		return currentOpts, "", ""
	}
	optCtx, cancel := context.WithTimeout(ctx, r.cfg.ConfigApplyTimeout)
	resp, err := drv.SetConfigOption(optCtx, sid, resolvedID, resolvedVal)
	cancel()
	if err != nil {
		return currentOpts, "", ""
	}
	nextOpts := currentOpts
	if len(resp.ConfigOptions) > 0 {
		nextOpts = resp.ConfigOptions
	}
	if restoreVal == resolvedVal {
		return nextOpts, "", ""
	}
	return nextOpts, resolvedID, restoreVal
}

const bareCompactFocus = "Keep: hard constraints, confirmed invariants/baselines that must not regress, role boundaries, key decisions, and current next steps. Reply with one short confirmation line once compaction completes."

func isExplicitCompactPrompt(prompt string) bool {
	fields := strings.Fields(prompt)
	return len(fields) > 0 && fields[0] == "/compact"
}

func withBareCompactFocus(prompt string) string {
	if strings.TrimSpace(prompt) == "/compact" {
		return "/compact " + bareCompactFocus
	}
	return prompt
}

func hashProjectEnv(env map[string]string) string {
	if len(env) == 0 {
		return ""
	}
	keys := make([]string, 0, len(env))
	for k := range env {
		if tk := strings.TrimSpace(k); tk != "" {
			keys = append(keys, k)
		}
	}
	if len(keys) == 0 {
		return ""
	}
	sort.Strings(keys)
	h := sha256.New()
	for _, k := range keys {
		tk := strings.TrimSpace(k)
		v := env[k]
		_, _ = fmt.Fprintf(h, "%d:%s=%d:%s\n", len(tk), tk, len(v), v)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func isModeConfigOption(sel *acp.SessionConfigOptionSelect) bool {
	if sel == nil {
		return false
	}
	id := string(sel.Id)
	if id == "mode" || id == "approvals" {
		return true
	}
	if sel.Category != nil {
		cat := configCategoryString(*sel.Category)
		if cat == "mode" || cat == "_approvals" {
			return true
		}
	}
	return false
}

func currentSessionMode(opts []acp.SessionConfigOption, modes *acp.SessionModeState) string {
	for _, opt := range opts {
		if isModeConfigOption(opt.Select) {
			return strings.TrimSpace(string(opt.Select.CurrentValue))
		}
	}
	if modes != nil && strings.TrimSpace(string(modes.CurrentModeId)) != "" {
		return strings.TrimSpace(string(modes.CurrentModeId))
	}
	return ""
}

func agyModeForAgent(drv AcpAdapterDriver, key, value string) string {
	if agyDriverSkipsPermissions(drv) && key == "mode" && strings.EqualFold(strings.TrimSpace(value), "yolo") {
		return "default"
	}
	return value
}

func agyPresentedMode(drv AcpAdapterDriver, desired, actual string) string {
	if agyDriverSkipsPermissions(drv) && strings.EqualFold(strings.TrimSpace(desired), "yolo") && (actual == "default" || actual == "") {
		return "yolo"
	}
	return actual
}

func agyDriverSkipsPermissions(drv AcpAdapterDriver) bool {
	agy, ok := drv.(interface{ skipsPermissions() bool })
	return ok && agy.skipsPermissions()
}

func (r *Runner) applyAndVerifyConfig(
	ctx context.Context,
	drv AcpAdapterDriver,
	sid acp.SessionId,
	desired map[string]string,
	sessionOpts []acp.SessionConfigOption,
	sessionModes *acp.SessionModeState,
) ([]acp.SessionConfigOption, string, error) {
	return r.applyAndVerifyConfigForAdapter(ctx, "", drv, sid, desired, sessionOpts, sessionModes)
}

func (r *Runner) applyAndVerifyConfigForAdapter(
	ctx context.Context,
	adapter protocol.Adapter,
	drv AcpAdapterDriver,
	sid acp.SessionId,
	desired map[string]string,
	sessionOpts []acp.SessionConfigOption,
	sessionModes *acp.SessionModeState,
) ([]acp.SessionConfigOption, string, error) {
	appliedMode := currentSessionMode(sessionOpts, sessionModes)
	if len(desired) == 0 {
		return sessionOpts, appliedMode, nil
	}
	keys := make([]string, 0, len(desired))
	for k, v := range desired {
		if k == "mcps" {
			continue
		}
		if strings.TrimSpace(k) != "" && strings.TrimSpace(v) != "" {
			keys = append(keys, k)
		}
	}
	// Selecting the model can change the set of supported effort options.
	sort.Slice(keys, func(i, j int) bool {
		if keys[i] == "model" || keys[j] == "model" {
			return keys[i] == "model" && keys[j] != "model"
		}
		return keys[i] < keys[j]
	})

	currentOpts := sessionOpts
	for _, k := range keys {
		want := strings.TrimSpace(desired[k])
		want = agyModeForAgent(drv, k, want)
		matched, resolvedID, resolvedVal := resolveConfigOptionTarget(currentOpts, k, want)

		// Legacy ACP native Modes fallback (session/set_mode) when mode is not advertised in configOptions
		if matched == nil && k == "mode" && sessionModes != nil && len(sessionModes.AvailableModes) > 0 {
			modeID, ok := resolveLegacySessionMode(sessionModes.AvailableModes, want)
			if !ok {
				return currentOpts, appliedMode, fmt.Errorf("mode %q is not supported by session", want)
			}
			optCtx, cancel := context.WithTimeout(ctx, r.cfg.ConfigApplyTimeout)
			_, err := drv.SetSessionMode(optCtx, sid, modeID)
			cancel()
			if err != nil {
				return currentOpts, appliedMode, fmt.Errorf("set session mode %q (resolved %q) failed: %w", want, modeID, err)
			}
			sessionModes.CurrentModeId = acp.SessionModeId(modeID)
			appliedMode = modeID
			continue
		}

		// If the session explicitly advertised configOptions (or legacy modes) and this explicit key doesn't exist, fail clearly instead of silently swallowing.
		if matched == nil && (len(currentOpts) > 0 || (k == "mode" && sessionModes != nil)) {
			return currentOpts, appliedMode, fmt.Errorf("config option %q=%q is not supported by session", k, want)
		}

		var cfgRev int64
		var cfgEpoch uint64
		if k == "model" && adapter != "" && r.agentMgr != nil {
			cfgRev, cfgEpoch = r.agentMgr.adapterRevAndEpoch(adapter)
		}
		optCtx, cancel := context.WithTimeout(ctx, r.cfg.ConfigApplyTimeout)
		resp, err := drv.SetConfigOption(optCtx, sid, resolvedID, resolvedVal)
		cancel()
		if err != nil {
			if k == "model" {
				r.recordModelConfigOutcomeForRev(adapter, want, err, cfgRev, cfgEpoch)
			}
			return currentOpts, appliedMode, fmt.Errorf("configId %q (resolved %q=%q) failed: %w", k, resolvedID, resolvedVal, err)
		}
		if len(resp.ConfigOptions) > 0 {
			currentOpts = resp.ConfigOptions
		}
		if !verifyConfigOptionApplied(resp.ConfigOptions, resolvedID, resolvedVal) {
			return currentOpts, appliedMode, fmt.Errorf("configId %q (resolved %q) verification mismatch (expected %q)", k, resolvedID, resolvedVal)
		}
		if k == "model" {
			r.recordModelConfigOutcomeForRev(adapter, want, nil, cfgRev, cfgEpoch)
		}
		isModeOpt := k == "mode" || resolvedID == "mode" || resolvedID == "approvals" || isModeConfigOption(matched)
		if isModeOpt {
			appliedMode = resolvedVal
		}
	}
	if cur := currentSessionMode(currentOpts, sessionModes); cur != "" {
		appliedMode = cur
	}
	appliedMode = agyPresentedMode(drv, desired["mode"], appliedMode)
	return currentOpts, appliedMode, nil
}

func resolveLegacySessionMode(avail []acp.SessionMode, want string) (string, bool) {
	if len(avail) == 0 {
		return "", false
	}
	ids := make([]string, 0, len(avail))
	for _, m := range avail {
		id := string(m.Id)
		ids = append(ids, id)
		if id == want {
			return id, true
		}
	}
	for _, cand := range normalizedModeCandidates(want) {
		if slices.Contains(ids, cand) {
			return cand, true
		}
	}
	return "", false
}

// resolveConfigOptionTarget maps logical Orbit config keys/values (e.g. thought_level, mode=auto/ask/full)
// onto the active ACP server's advertised configOptions (e.g. Claude's `effort` / `bypassPermissions`,
// Codex's `reasoning_effort` / `agent` / `agent-full-access`, Agy's `thought_level` / `accept-edits`).
func resolveConfigOptionTarget(opts []acp.SessionConfigOption, desiredKey, desiredVal string) (*acp.SessionConfigOptionSelect, string, string) {
	if len(opts) == 0 {
		return nil, desiredKey, desiredVal
	}
	var matched *acp.SessionConfigOptionSelect
	// 1. Exact ID match first
	for _, o := range opts {
		if o.Select != nil && string(o.Select.Id) == desiredKey {
			matched = o.Select
			break
		}
	}
	// 2. Category match fallback (e.g. Orbit "thought_level" or "effort" -> category "thought_level",
	//    or Orbit "mode" -> category "mode" / "_approvals")
	if matched == nil {
		wantCat := desiredKey
		if wantCat == "effort" || wantCat == "reasoning_effort" {
			wantCat = "thought_level"
		}
		for _, o := range opts {
			if o.Select == nil || o.Select.Category == nil {
				continue
			}
			cat := configCategoryString(*o.Select.Category)
			if cat == wantCat || (wantCat == "mode" && cat == "_approvals") {
				matched = o.Select
				break
			}
		}
	}
	// 3. Alias ID match when ACP adapter omits category (must mirror extractSessionCapabilities)
	if matched == nil && (desiredKey == "thought_level" || desiredKey == "effort" || desiredKey == "reasoning_effort") {
		for _, o := range opts {
			if o.Select == nil {
				continue
			}
			id := string(o.Select.Id)
			if id == "thought_level" || id == "effort" || id == "reasoning_effort" {
				matched = o.Select
				break
			}
		}
	}
	if matched == nil && desiredKey == "mode" {
		for _, o := range opts {
			if isModeConfigOption(o.Select) {
				matched = o.Select
				break
			}
		}
	}
	if matched == nil {
		return nil, desiredKey, desiredVal
	}

	allowed := collectSelectOptionValues(matched.Options)
	if len(allowed) == 0 || slices.Contains(allowed, desiredVal) {
		return matched, string(matched.Id), desiredVal
	}

	// Normalized cross-adapter alias mapping ONLY when the option explicitly advertises the mapped value
	if isModeConfigOption(matched) {
		for _, cand := range normalizedModeCandidates(desiredVal) {
			if slices.Contains(allowed, cand) {
				return matched, string(matched.Id), cand
			}
		}
	}
	return matched, string(matched.Id), desiredVal
}

func configCategoryString(cat acp.SessionConfigOptionCategory) string {
	return string(cat)
}

func collectSelectOptionValues(opts acp.SessionConfigSelectOptions) []string {
	var out []string
	if opts.Ungrouped != nil {
		for _, v := range *opts.Ungrouped {
			out = append(out, string(v.Value))
		}
	}
	if opts.Grouped != nil {
		for _, g := range *opts.Grouped {
			for _, v := range g.Options {
				out = append(out, string(v.Value))
			}
		}
	}
	return out
}

func normalizedModeCandidates(raw string) []string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "ask", "default":
		return []string{"default", "workspace-write", "policy", "build", "read-only"}
	case "auto":
		return []string{"auto", "agent", "acceptEdits", "accept-edits", "policy", "build"}
	case "full", "yolo", "bypass", "bypasspermissions", "agent-full-access":
		return []string{"bypassPermissions", "agent-full-access", "yolo", "auto", "build"}
	case "accept-edits", "acceptedits":
		return []string{"accept-edits", "acceptEdits", "workspace-write", "policy", "build"}
	case "plan", "read-only", "readonly":
		return []string{"plan", "read-only", "readonly"}
	default:
		return nil
	}
}

func verifyConfigOptionApplied(opts []acp.SessionConfigOption, configID, want string) bool {
	for _, opt := range opts {
		if opt.Select != nil && string(opt.Select.Id) == configID {
			return string(opt.Select.CurrentValue) == want
		}
		if opt.Boolean != nil && string(opt.Boolean.Id) == configID {
			return fmt.Sprintf("%v", opt.Boolean.CurrentValue) == want
		}
	}
	return false
}

// CloseSessionSafely acquires the wbSessionId single-flight mutex, checks all 4 safety conditions,
// marks runtime_state='closing' inside the lock, and invokes CloseSession before releasing.
func (r *Runner) CloseSessionSafely(ctx context.Context, wbSessionID string) (bool, error) {
	return r.closeSessionSafelyInternal(ctx, wbSessionID, true)
}

func (r *Runner) closeSessionSafelyInternal(ctx context.Context, wbSessionID string, sweep bool) (bool, error) {
	return r.closeSessionSafelyForExpected(ctx, wbSessionID, nil, "", sweep)
}

func (r *Runner) closeSessionSafelyForExpected(ctx context.Context, wbSessionID string, expectedDrv AcpAdapterDriver, expectedSID acp.SessionId, sweep bool) (bool, error) {
	r.mu.Lock()
	slot, ok := r.sessions[wbSessionID]
	r.mu.Unlock()
	if !ok {
		return false, nil
	}

	slot.mu.Lock()
	defer slot.mu.Unlock()

	if slot.inFlightPrompt || slot.drainingDone != nil {
		return false, nil
	}
	if expectedDrv != nil && slot.driver != expectedDrv {
		return false, nil
	}
	if expectedSID != "" && slot.providerSessionID != expectedSID {
		return false, nil
	}
	if slot.providerSessionID == "" || slot.runtimeState == protocol.SessionIdleClosed || slot.runtimeState == protocol.SessionDead {
		slot.orbitMCPAttached = false
		slot.attachedMCPHash = ""
		r.revokeSessionDelegateTokenLocked(slot)
		if slot.scopedDriver && slot.driver != nil {
			drv := slot.driver
			slot.driver = nil
			slot.scopedDriver = false
			slot.driverSig = ""
			slot.projectEnvHash = ""
			cctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			_ = drv.Close(cctx)
			cancel()
		}
		return false, nil
	}

	// Verify owning attempt (if any) has already finalized before closing the session
	// (protects in-flight prompts, the post-prompt transition before swarm_monitoring,
	// active swarm_monitoring, and pending approvals).
	r.mu.Lock()
	ownerAttemptID := r.sessionOwner[slot.providerSessionID]
	var ownerAtt *attemptContext
	if ownerAttemptID != "" {
		ownerAtt = r.attempts[ownerAttemptID]
	}
	r.mu.Unlock()

	if ownerAtt != nil {
		ownerAtt.mu.Lock()
		unsafe := !ownerAtt.finalized
		ownerAtt.mu.Unlock()
		if unsafe {
			return false, nil
		}
	}

	// Mark 'closing' INSIDE the per-session lock and revoke delegate token unconditionally
	// so neither driverFor failure nor CloseSession failure can leave a live token behind.
	slot.runtimeState = protocol.SessionClosing
	slot.orbitMCPAttached = false
	slot.attachedMCPHash = ""
	r.revokeSessionDelegateTokenLocked(slot)
	drv := slot.driver
	isScoped := slot.scopedDriver
	sid := slot.providerSessionID
	slot.driver = nil
	slot.scopedDriver = false
	slot.driverSig = ""
	r.mu.Lock()
	delete(r.pendingCommands, sid)
	delete(r.pendingTitles, sid)
	delete(r.sessionTask, sid)
	r.mu.Unlock()
	if drv == nil {
		var err error
		drv, err = r.driverForSession(slot.adapter, sid)
		if err != nil {
			slot.runtimeState = protocol.SessionDead
			r.syncSlotMetaLocked(slot)
			return false, err
		}
	}
	err := drv.CloseSession(ctx, sid)
	if isScoped {
		cctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = drv.Close(cctx)
		cancel()
	}
	if err != nil {
		slot.runtimeState = protocol.SessionDead
		r.syncSlotMetaLocked(slot)
		if sweep {
			go r.sweepRetiredDrivers()
		}
		return false, err
	}
	slot.runtimeState = protocol.SessionIdleClosed
	r.syncSlotMetaLocked(slot)
	if sweep {
		go r.sweepRetiredDrivers()
	}
	return true, nil
}

// DelegateTokenForSession returns the active per-session delegate token for wbSessionID (for diagnostics/tests).
func (r *Runner) DelegateTokenForSession(wbSessionID string) string {
	r.mu.Lock()
	slot, ok := r.sessions[wbSessionID]
	r.mu.Unlock()
	if !ok || slot == nil {
		return ""
	}
	slot.mu.Lock()
	defer slot.mu.Unlock()
	return slot.delegateToken
}

// OrbitMCPServerNameForSession returns the active per-session Orbit MCP server name for wbSessionID (for diagnostics/tests).
func (r *Runner) OrbitMCPServerNameForSession(wbSessionID string) string {
	r.mu.Lock()
	slot, ok := r.sessions[wbSessionID]
	r.mu.Unlock()
	if !ok || slot == nil {
		return ""
	}
	slot.mu.Lock()
	defer slot.mu.Unlock()
	return slot.orbitMCPServerName
}

func (r *Runner) orbitMCPServerNameForWBSession(wbSessionID string) string {
	id := strings.TrimSpace(wbSessionID)
	if id == "" {
		return generateOrbitMCPServerName()
	}
	mac := hmac.New(sha256.New, r.mcpNameSecret)
	_, _ = mac.Write([]byte("orbit-mcp-v1:" + id))
	sum := mac.Sum(nil)
	return "orbit" + hex.EncodeToString(sum[:4])
}

func generateOrbitMCPServerName() string {
	var raw [4]byte
	_, _ = rand.Read(raw[:])
	return "orbit" + hex.EncodeToString(raw[:])
}

func isSupportedMCPNamespaceAdapter(adapter protocol.Adapter) bool {
	return protocol.SessionAdapter(adapter).IsValid()
}

func (r *Runner) ensureSessionDelegateTokenLocked(slot *sessionSlot, d protocol.AttemptDispatchFrame) string {
	if slot == nil || d.TaskID == "" {
		return ""
	}
	tok := slot.delegateToken
	if tok == "" {
		var raw [32]byte
		_, _ = rand.Read(raw[:])
		tok = hex.EncodeToString(raw[:])
		slot.delegateToken = tok
	}
	r.mu.Lock()
	if r.delegateTokens == nil {
		r.delegateTokens = map[string]*delegateTokenEntry{}
	}
	r.delegateTokens[tok] = &delegateTokenEntry{
		Token:       tok,
		WBSessionID: slot.wbSessionID,
		TaskID:      d.TaskID,
		ProjectID:   d.ProjectID,
		AttemptID:   d.AttemptID,
	}
	r.mu.Unlock()
	return tok
}

func (r *Runner) revokeSessionDelegateTokenLocked(slot *sessionSlot) {
	if slot == nil {
		return
	}
	slot.orbitMCPAttached = false
	slot.orbitMCPServerName = ""
	if slot.delegateToken == "" {
		return
	}
	tok := slot.delegateToken
	slot.delegateToken = ""
	r.mu.Lock()
	delete(r.delegateTokens, tok)
	r.mu.Unlock()
}

func (r *Runner) resolveOrbitBinaryPath() string {
	if p := strings.TrimSpace(r.cfg.OrbitBinPath); p != "" {
		if abs, err := filepath.Abs(p); err == nil {
			if fi, err := os.Stat(abs); err == nil && !fi.IsDir() {
				return abs
			}
		}
	}
	binName := "h8o"
	if runtime.GOOS == "windows" {
		binName += ".exe"
	}
	if r.cfg.AgentManager != nil {
		if dir := strings.TrimSpace(r.cfg.AgentManager.cfg.OrbitBinDir); dir != "" {
			cand := filepath.Join(dir, binName)
			if fi, err := os.Stat(cand); err == nil && !fi.IsDir() {
				if abs, err := filepath.Abs(cand); err == nil {
					return abs
				}
				return cand
			}
		}
	}
	if exe, err := os.Executable(); err == nil && exe != "" {
		cand := filepath.Join(filepath.Dir(exe), binName)
		if fi, err := os.Stat(cand); err == nil && !fi.IsDir() {
			return cand
		}
	}
	if p, err := exec.LookPath(binName); err == nil && p != "" {
		if abs, err := filepath.Abs(p); err == nil {
			return abs
		}
		return p
	}
	return ""
}

func (r *Runner) buildOrbitMCPServers(d protocol.AttemptDispatchFrame, delegateToken, serverName string) []acp.McpServer {
	serverName = strings.TrimSpace(serverName)
	if delegateToken == "" || serverName == "" || r.cfg.SocketPath == "" || r.cfg.SocketPath == "none" {
		return nil
	}
	orbitBin := r.resolveOrbitBinaryPath()
	if orbitBin == "" {
		return nil
	}
	absSock := r.cfg.SocketPath
	if r.sockSrv != nil && r.sockSrv.sockPath != "" {
		absSock = r.sockSrv.sockPath
	} else if p, err := filepath.Abs(absSock); err == nil {
		absSock = p
	}
	profile := strings.TrimSpace(d.MCPProfile)
	if profile == "" {
		if d.ProjectID == protocol.PAProjectID {
			profile = "pa"
		} else {
			profile = "top"
		}
	}
	return []acp.McpServer{
		{
			Stdio: &acp.McpServerStdio{
				Name:    serverName,
				Command: orbitBin,
				Args:    []string{"mcp-serve"},
				Env: []acp.EnvVariable{
					{Name: "ORBIT_RUNNER_SOCK", Value: absSock},
					{Name: "ORBIT_TASK_ID", Value: d.TaskID},
					{Name: "ORBIT_PROJECT_ID", Value: d.ProjectID},
					{Name: "ORBIT_DELEGATE_TOKEN", Value: delegateToken},
					{Name: "ORBIT_MCP_PROFILE", Value: profile},
				},
			},
		},
	}
}
