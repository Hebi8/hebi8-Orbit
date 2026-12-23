package hub

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

const (
	// DefaultMeshArmHardTTL is the default and maximum duration an elevation lease may remain active.
	DefaultMeshArmHardTTL = 30 * time.Minute
	// DefaultMeshArmIdleTTL is the default and maximum sliding idle timeout for an elevation lease.
	DefaultMeshArmIdleTTL = 15 * time.Minute
)

var errMeshMachineUnknown = errors.New("unknown machine for role lookup")

type meshElevationLease struct {
	armedAt       time.Time
	hardExpiresAt time.Time
	lastActiveAt  time.Time
	idleTTL       time.Duration
	timer         *time.Timer
}

func (l *meshElevationLease) effectiveExpiry() time.Time {
	idleExp := l.lastActiveAt.Add(l.idleTTL)
	if idleExp.Before(l.hardExpiresAt) {
		return idleExp
	}
	return l.hardExpiresAt
}

type meshActiveStream struct {
	callerMachineID string
	targetMachineID string
	cancel          context.CancelFunc
}

// MeshElevationGate tracks temporary elevation leases for worker machines and aborts
// active mesh streams immediately upon explicit disarm, TTL expiration, or machine removal.
type MeshElevationGate struct {
	mu      sync.Mutex
	nowFn   func() time.Time
	leases  map[string]*meshElevationLease
	streams map[string]meshActiveStream // streamID -> entry
}

func newMeshElevationGate() *MeshElevationGate {
	return &MeshElevationGate{
		nowFn:   time.Now,
		leases:  map[string]*meshElevationLease{},
		streams: map[string]meshActiveStream{},
	}
}

func (g *MeshElevationGate) now() time.Time {
	if g.nowFn != nil {
		return g.nowFn()
	}
	return time.Now()
}

// ArmMachine grants or refreshes an elevation lease for machineID and returns its effective expiry (unix ms).
// hardTTL is clamped to (0, 30m] and idleTTL is clamped to (0, min(hardTTL, 15m)].
func (g *MeshElevationGate) ArmMachine(machineID string, hardTTL, idleTTL time.Duration) int64 {
	machineID = strings.TrimSpace(machineID)
	if machineID == "" {
		return 0
	}
	if hardTTL <= 0 || hardTTL > DefaultMeshArmHardTTL {
		hardTTL = DefaultMeshArmHardTTL
	}
	maxIdle := min(hardTTL, DefaultMeshArmIdleTTL)
	if idleTTL <= 0 || idleTTL > maxIdle {
		idleTTL = maxIdle
	}

	g.mu.Lock()
	defer g.mu.Unlock()
	if prev, ok := g.leases[machineID]; ok && prev.timer != nil {
		prev.timer.Stop()
	}
	now := g.now()
	lease := &meshElevationLease{
		armedAt:       now,
		hardExpiresAt: now.Add(hardTTL),
		lastActiveAt:  now,
		idleTTL:       idleTTL,
	}
	eff := lease.effectiveExpiry()
	g.leases[machineID] = lease
	lease.timer = time.AfterFunc(max(eff.Sub(now), 0), func() {
		g.onLeaseTimer(machineID, lease)
	})
	return eff.UnixMilli()
}

func (g *MeshElevationGate) onLeaseTimer(machineID string, lease *meshElevationLease) {
	var cancels []context.CancelFunc
	g.mu.Lock()
	cur, ok := g.leases[machineID]
	if !ok || cur != lease {
		g.mu.Unlock()
		return
	}
	eff := cur.effectiveExpiry()
	now := g.now()
	if now.Before(eff) {
		cur.timer = time.AfterFunc(eff.Sub(now), func() {
			g.onLeaseTimer(machineID, cur)
		})
		g.mu.Unlock()
		return
	}
	delete(g.leases, machineID)
	cancels = g.drainStreamsLocked(func(e meshActiveStream) bool {
		return e.callerMachineID == machineID
	})
	g.mu.Unlock()

	for _, cancel := range cancels {
		cancel()
	}
}

func (g *MeshElevationGate) drainStreamsLocked(match func(meshActiveStream) bool) []context.CancelFunc {
	var cancels []context.CancelFunc
	for id, e := range g.streams {
		if match(e) {
			if e.cancel != nil {
				cancels = append(cancels, e.cancel)
			}
			delete(g.streams, id)
		}
	}
	return cancels
}

// DisarmMachine revokes any active elevation lease for machineID and immediately cancels all
// active mesh streams initiated by machineID.
func (g *MeshElevationGate) DisarmMachine(machineID string) bool {
	machineID = strings.TrimSpace(machineID)
	if machineID == "" {
		return false
	}
	g.mu.Lock()
	lease, hadLease := g.leases[machineID]
	if hadLease {
		if lease.timer != nil {
			lease.timer.Stop()
		}
		delete(g.leases, machineID)
	}
	cancels := g.drainStreamsLocked(func(e meshActiveStream) bool {
		return e.callerMachineID == machineID
	})
	g.mu.Unlock()

	for _, cancel := range cancels {
		cancel()
	}
	return hadLease
}

// CloseStreamsForMachine cancels all active mesh streams where machineID is either caller or target.
func (g *MeshElevationGate) CloseStreamsForMachine(machineID string) int {
	machineID = strings.TrimSpace(machineID)
	if machineID == "" {
		return 0
	}
	g.mu.Lock()
	cancels := g.drainStreamsLocked(func(e meshActiveStream) bool {
		return e.callerMachineID == machineID || e.targetMachineID == machineID
	})
	g.mu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
	return len(cancels)
}

// touchInterval returns the throttled refresh interval for active stream traffic on machineID's lease.
func (g *MeshElevationGate) touchInterval(machineID string) time.Duration {
	const maxInterval = 5 * time.Second
	machineID = strings.TrimSpace(machineID)
	if machineID == "" {
		return maxInterval
	}
	g.mu.Lock()
	lease, ok := g.leases[machineID]
	var idle time.Duration
	if ok {
		idle = lease.idleTTL
	}
	g.mu.Unlock()
	if !ok || idle <= 0 {
		return maxInterval
	}
	iv := idle / 4
	if iv > maxInterval {
		return maxInterval
	}
	if iv < 10*time.Millisecond {
		return 10 * time.Millisecond
	}
	return iv
}

// TouchMachine checks whether machineID has an active non-expired lease and slides its idle window.
// hardExpiresAt remains an absolute ceiling. If expired, the lease is removed and active streams are cancelled.
func (g *MeshElevationGate) TouchMachine(machineID string) (bool, int64) {
	machineID = strings.TrimSpace(machineID)
	if machineID == "" {
		return false, 0
	}
	var cancels []context.CancelFunc
	g.mu.Lock()
	lease, ok := g.leases[machineID]
	if !ok {
		g.mu.Unlock()
		return false, 0
	}
	now := g.now()
	if !now.Before(lease.effectiveExpiry()) {
		if lease.timer != nil {
			lease.timer.Stop()
		}
		delete(g.leases, machineID)
		cancels = g.drainStreamsLocked(func(e meshActiveStream) bool {
			return e.callerMachineID == machineID
		})
		g.mu.Unlock()
		for _, cancel := range cancels {
			cancel()
		}
		return false, 0
	}
	lease.lastActiveAt = now
	eff := lease.effectiveExpiry()
	if lease.timer != nil {
		lease.timer.Stop()
	}
	lease.timer = time.AfterFunc(max(eff.Sub(now), 0), func() {
		g.onLeaseTimer(machineID, lease)
	})
	g.mu.Unlock()
	return true, eff.UnixMilli()
}

// MachineArmStatus reports whether machineID currently holds a valid elevation lease.
func (g *MeshElevationGate) MachineArmStatus(machineID string) (bool, int64) {
	machineID = strings.TrimSpace(machineID)
	if machineID == "" {
		return false, 0
	}
	var cancels []context.CancelFunc
	g.mu.Lock()
	lease, ok := g.leases[machineID]
	if !ok {
		g.mu.Unlock()
		return false, 0
	}
	now := g.now()
	eff := lease.effectiveExpiry()
	if !now.Before(eff) {
		if lease.timer != nil {
			lease.timer.Stop()
		}
		delete(g.leases, machineID)
		cancels = g.drainStreamsLocked(func(e meshActiveStream) bool {
			return e.callerMachineID == machineID
		})
		g.mu.Unlock()
		for _, cancel := range cancels {
			cancel()
		}
		return false, 0
	}
	g.mu.Unlock()
	return true, eff.UnixMilli()
}

// RegisterStream registers a stream cancel hook tracking both callerMachineID and targetMachineID.
func (g *MeshElevationGate) RegisterStream(callerMachineID, targetMachineID, streamID string, cancel context.CancelFunc) func() {
	callerMachineID = strings.TrimSpace(callerMachineID)
	targetMachineID = strings.TrimSpace(targetMachineID)
	streamID = strings.TrimSpace(streamID)
	if streamID == "" || cancel == nil {
		return func() {}
	}
	g.mu.Lock()
	g.streams[streamID] = meshActiveStream{
		callerMachineID: callerMachineID,
		targetMachineID: targetMachineID,
		cancel:          cancel,
	}
	g.mu.Unlock()
	return func() {
		g.mu.Lock()
		delete(g.streams, streamID)
		g.mu.Unlock()
	}
}

// CloseAll stops all lease timers and cancels all tracked mesh streams.
func (g *MeshElevationGate) CloseAll() {
	g.mu.Lock()
	for id, lease := range g.leases {
		if lease.timer != nil {
			lease.timer.Stop()
		}
		delete(g.leases, id)
	}
	cancels := g.drainStreamsLocked(func(meshActiveStream) bool { return true })
	g.mu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
}

// MeshElevationGate exposes the server's elevation lease manager (used by Slice 3 Passkey endpoints and tests).
func (s *Server) MeshElevationGate() *MeshElevationGate {
	return s.meshGate
}

// lookupMachineRole resolves machineID's effective MachineRole dynamically against live Hub state.
// Fails closed: returns an error if the store query fails or if a non-empty machineID cannot be found.
func (s *Server) lookupMachineRole(ctx context.Context, machineID string) (protocol.MachineRole, error) {
	machineID = strings.TrimSpace(machineID)
	if machineID == "" {
		return protocol.MachineRoleFull, nil
	}
	var yamlMachines map[string]protocol.MachineConfig
	if s.store != nil {
		yamlMachines = s.effectiveYAMLMachines()
		boot, err := s.store.Bootstrap(ctx, yamlMachines)
		if err != nil {
			return "", err
		}
		for _, m := range boot.Machines {
			if m.MachineID == machineID {
				if m.Role.IsValid() {
					return m.Role, nil
				}
				if m.TransportMode == protocol.TransportSSHOutbound {
					return protocol.MachineRoleWorker, nil
				}
				return protocol.MachineRoleFull, nil
			}
		}
		if _, inYAML := yamlMachines[machineID]; !inYAML {
			return "", errMeshMachineUnknown
		}
	}
	s.mu.RLock()
	mCfg, ok := s.machines.Machines[machineID]
	s.mu.RUnlock()
	if ok {
		if mCfg.Transport == protocol.TransportSSHOutbound {
			return protocol.MachineRoleWorker, nil
		}
		return protocol.MachineRoleFull, nil
	}
	return "", errMeshMachineUnknown
}

// isWorkerAllowedMutation is a strict default-deny allowlist for mutating HTTP methods
// called by a machine-bound worker client token (ock_). Even when armed, worker client
// tokens may only invoke explicitly safe self/mesh/elevation endpoints.
func isWorkerAllowedMutation(method, reqPath string) bool {
	if !isWriteMethod(method) {
		return true
	}
	p := strings.TrimSpace(reqPath)
	if strings.HasPrefix(p, "/api/v1/mesh/") || p == "/api/v1/mesh" {
		return true
	}
	if strings.HasPrefix(p, "/api/v1/arm/") || p == "/api/v1/arm" {
		return true
	}
	if p == "/api/auth/logout" || p == "/api/ws-ticket" {
		return true
	}
	return false
}

type meshCaller struct {
	actor     string
	actorKind protocol.ActorKind
	machineID string
	isRunner  bool
}

func (s *Server) authenticateMeshCaller(r *http.Request) (meshCaller, int, string, string) {
	// Reject browser/cross-origin handshakes outright on CLI/Runner-only mesh endpoints (prevents CSWSH under dev-open).
	if strings.TrimSpace(r.Header.Get("Origin")) != "" || strings.EqualFold(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site")), "cross-site") {
		return meshCaller{}, http.StatusForbidden, "ERR_ORIGIN_FORBIDDEN", "browser Origin header is forbidden on mesh endpoints"
	}

	machineID := strings.TrimSpace(r.Header.Get("X-Orbit-Machine-Id"))
	bearer := extractBearerToken(r.Header.Get("Authorization"))
	if machineID != "" && bearer != "" && !strings.HasPrefix(bearer, "ock_") {
		if _, statusCode, errMsg := s.verifyRunnerAuth(r, machineID); statusCode != http.StatusOK {
			code := "ERR_UNAUTHORIZED"
			if statusCode == http.StatusForbidden {
				code = "ERR_FORBIDDEN"
			}
			return meshCaller{}, statusCode, code, errMsg
		}
		return meshCaller{
			actor:     "runner:" + machineID,
			actorKind: protocol.ActorRunner,
			machineID: machineID,
			isRunner:  true,
		}, http.StatusOK, "", ""
	}

	actor, _, clientMachineID, _, ok := s.authenticate(r)
	if !ok {
		return meshCaller{}, http.StatusUnauthorized, "ERR_UNAUTHORIZED", "authentication required"
	}
	return meshCaller{
		actor:     actor,
		actorKind: protocol.ActorHuman,
		machineID: strings.TrimSpace(clientMachineID),
		isRunner:  false,
	}, http.StatusOK, "", ""
}

func shortHostPrefix(h string) string {
	h = strings.TrimSpace(h)
	if h == "" {
		return ""
	}
	lower := strings.ToLower(h)
	if strings.HasSuffix(lower, ".local") || strings.HasSuffix(lower, ".ts.net") {
		if short, _, ok := strings.Cut(h, "."); ok && short != "" {
			return short
		}
	}
	return ""
}

// resolveMeshTargetMachine resolves a target node by exact machineId or unambiguous case-insensitive
// match on displayAlias, displayName, or hostname (including .local / .ts.net short prefix).
func (s *Server) resolveMeshTargetMachine(ctx context.Context, ref string) (string, int, string, string) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return "", http.StatusBadRequest, "ERR_INVALID_TARGET", "target machine reference is required"
	}

	type candidate struct {
		id           string
		displayAlias string
		displayName  string
		hostname     string
	}

	var candidates []candidate
	seen := map[string]bool{}
	if s.store != nil {
		if boot, err := s.store.Bootstrap(ctx, s.effectiveYAMLMachines()); err == nil {
			for _, m := range boot.Machines {
				hn := strings.TrimSpace(m.Hostname)
				if rc := s.runners.get(m.MachineID); rc != nil && strings.TrimSpace(rc.hostname) != "" {
					hn = strings.TrimSpace(rc.hostname)
				}
				candidates = append(candidates, candidate{
					id:           m.MachineID,
					displayAlias: strings.TrimSpace(m.DisplayAlias),
					displayName:  strings.TrimSpace(m.DisplayName),
					hostname:     hn,
				})
				seen[m.MachineID] = true
			}
		}
	}
	s.mu.RLock()
	for id, m := range s.machines.Machines {
		if seen[id] {
			continue
		}
		hn := ""
		if rc := s.runners.get(id); rc != nil {
			hn = strings.TrimSpace(rc.hostname)
		}
		candidates = append(candidates, candidate{
			id:          id,
			displayName: strings.TrimSpace(m.DisplayName),
			hostname:    hn,
		})
	}
	s.mu.RUnlock()

	targetID := ""
	// 1. Exact machineId match wins immediately.
	for _, c := range candidates {
		if c.id == ref {
			targetID = c.id
			break
		}
	}

	// 2. Case-insensitive match on machineId, displayAlias, displayName, hostname, or short .local/.ts.net prefix.
	if targetID == "" {
		refLower := strings.ToLower(ref)
		matches := map[string]bool{}
		for _, c := range candidates {
			if strings.EqualFold(c.id, refLower) ||
				(c.displayAlias != "" && strings.EqualFold(c.displayAlias, refLower)) ||
				(c.displayName != "" && strings.EqualFold(c.displayName, refLower)) ||
				(c.hostname != "" && strings.EqualFold(c.hostname, refLower)) {
				matches[c.id] = true
				continue
			}
			if short := shortHostPrefix(c.hostname); short != "" && strings.EqualFold(short, refLower) {
				matches[c.id] = true
			}
		}
		if len(matches) == 0 {
			return "", http.StatusNotFound, "ERR_MACHINE_NOT_FOUND", "target machine not found"
		}
		if len(matches) > 1 {
			return "", http.StatusConflict, "ERR_AMBIGUOUS_MACHINE", "target machine name matches multiple nodes; specify exact machineId"
		}
		for id := range matches {
			targetID = id
		}
	}

	if !s.runners.IsConnected(targetID) {
		return "", http.StatusServiceUnavailable, "ERR_MACHINE_OFFLINE", "target machine runner is not connected"
	}
	return targetID, http.StatusOK, "", ""
}
