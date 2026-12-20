package runner

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	acp "github.com/coder/acp-go-sdk"
	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/oklog/ulid/v2"

	"github.com/Hebi8/hebi8-Orbit/internal/discovery"
	"github.com/Hebi8/hebi8-Orbit/internal/gitops"
	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

// PermissionDecisionPolicy decides whether an ACP RequestPermission call can be auto-allowed
// locally (recording an audit event) or requires explicit human approval via Hub.
type PermissionDecisionPolicy func(attWorktree string, desiredMode string, req acp.RequestPermissionRequest) (autoAllowOptionID string, autoAllow bool)

// ResourceProbeFunc probes exclusive machine resources (returns free/busy/unavailable).
type ResourceProbeFunc func(ctx context.Context) map[string]protocol.ResourceState

// Config configures a Runner instance.
type Config struct {
	HubLauncher                 HubLauncher
	MachineID                   string
	ConfigDir                   string
	HubWSURL                    string
	HubHTTPURL                  string
	BearerToken                 string
	DataDir                     string
	OutboxDBPath                string
	SocketPath                  string
	OrbitBinPath                string
	Executable                  string
	RunnerVersion               string
	Restart                     func()
	SupportedAdapters           []protocol.Adapter
	MaxLiveWorkers              int
	Driver                      AcpAdapterDriver
	Drivers                     map[protocol.Adapter]AcpAdapterDriver
	ConfigApplyTimeout          time.Duration
	ChunkCoalesceWindow         time.Duration
	DefaultSwarmIdleTimeout     time.Duration
	DeliveryRetryInterval       time.Duration
	OutboxRetransmitMinInterval time.Duration
	IdleCloseSeconds            int
	ReconnectInitialDelay       time.Duration
	ReconnectMaxDelay           time.Duration
	PermissionPolicy            PermissionDecisionPolicy
	ResourceProbe               ResourceProbeFunc
	AgentManager                *AgentManager
	QuotaCollector              *QuotaCollector
	AgentAuth                   *AgentAuthManager
	ScopedDriverFactory         func(adapter protocol.Adapter, projectEnv map[string]string) (AcpAdapterDriver, error)
	AllowedBrowseRoots          []string
	// Test hooks for deterministic R3 crash simulation
	OnAfterACPApprovalWrite func(approvalID string) bool
}

type sessionSlot struct {
	mu                   sync.Mutex
	wbSessionID          string
	adapter              protocol.Adapter
	driver               AcpAdapterDriver
	scopedDriver         bool
	driverSig            string
	projectEnvHash       string
	providerSessionID    acp.SessionId
	sessionOpts          []acp.SessionConfigOption
	sessionModes         *acp.SessionModeState
	appliedMode          string
	cwd                  string
	runtimeState         protocol.SessionRuntimeState
	inFlightPrompt       bool
	promptOwnerAttemptID string
	lastOwnerAttemptID   string
	delegateToken        string
	orbitMCPAttached     bool
	orbitMCPServerName   string
	locked               bool
	lastActivityAt       time.Time
}

type delegateTokenEntry struct {
	Token       string
	WBSessionID string
	TaskID      string
	ProjectID   string
	AttemptID   string
}

type pendingApprovalHandle struct {
	approvalID    string
	attemptID     string
	payloadSHA256 string
	options       []protocol.ApprovalOption
	ch            chan protocol.ApprovalDecisionPayload
	resolvedCh    chan protocol.ApprovalState
	writeMeta     PermissionWriteMeta
	hasWriteMeta  bool
}

type attemptContext struct {
	mu                       sync.Mutex
	dispatch                 protocol.AttemptDispatchFrame
	slot                     *sessionSlot
	driver                   AcpAdapterDriver
	worktreePath             string
	baseSHA                  string
	beforeFolderSnap         *gitops.FolderSnapshot
	inPlaceDir               string
	concurrentInPlaceOverlap bool
	performedNonReadOnlyTool bool
	state                    protocol.AttemptState
	resumeState              protocol.ResumeState
	providerSessionID        acp.SessionId
	appliedMode              string
	promptReturned           bool
	promptAdjudicatedClean   bool
	promptSent               bool
	inFlightPrompts          int
	lastStopReason           acp.StopReason
	usageUpdated             bool
	receivedOutputFrame      bool
	commandsMu               sync.Mutex
	liveCommandsSeen         bool
	promptDoneCh             chan struct{}
	promptDoneOnce           sync.Once
	hasDelivery              bool
	lastDeliveredFingerprint string
	finalRequested           bool
	explicitFinalDeliveryID  string
	finalizing               bool
	finalized                bool
	rolloverPermDenied       bool
	heldResources            []string
	reservedWorker           bool
	reservedWorkerAdapter    protocol.Adapter
	tracker                  *ActiveSwarmTracker
	pendingApprovals         map[string]*pendingApprovalHandle
	ackPendingWG             sync.WaitGroup
	boardQueue               []protocol.BoardMessageDispatchFrame
	boardDelivered           map[string]bool
	boardQueuedIDs           map[string]bool
	boardDraining            bool
	swarmIdleTimeout         time.Duration
	swarmIdleTimer           *time.Timer
	receivedAtMs             int64
	leaseExpiresAtServerMs   int64
	leaseWallDeadlineMs      int64
	leaseDeadline            time.Time
	leaseTracked             bool
	leaseLost                bool
	outboxFenceReleased      bool
	watchdogStarted          bool
	attemptCtx               context.Context
	cancelFn                 context.CancelFunc
	doneCh                   chan struct{}
}

type liveSlotMeta struct {
	adapter    protocol.Adapter
	live       bool
	inFlight   bool
	locked     bool
	lastActive time.Time
}

// Runner is the pure-Go thin ACP runner bridging Hub (/ws/runner) and AcpAdapterDriver(s).
type Runner struct {
	updateMu                   sync.Mutex
	stagedBundle               string
	primaryMu                  sync.Mutex
	prepared                   *preparedHub
	cfg                        Config
	hubURLMu                   sync.RWMutex
	hubHTTPURL                 string
	hubWSURL                   string
	instanceID                 string
	outbox                     *LocalOutbox
	driver                     AcpAdapterDriver
	drivers                    map[protocol.Adapter]AcpAdapterDriver
	driverBins                 map[protocol.Adapter]string
	retiredDrivers             []AcpAdapterDriver
	driverMu                   sync.Mutex
	driverStarted              map[protocol.Adapter]bool
	agyYoloDriver              AcpAdapterDriver
	agyYoloStarted             bool
	onBeforeSweepIdleCloseHook func() // optional test seam for deterministic sweep idle-close race testing
	onBeforeSweepCloseHook     func() // optional test seam for deterministic sweep race testing
	supportedAdps              []protocol.Adapter
	agentMgr                   *AgentManager
	quotaCollector             *QuotaCollector
	agentAuth                  *AgentAuthManager
	quotaRefreshMu             sync.Mutex
	initialQuotaOnce           sync.Once
	lastPostQuotaByAdapter     map[protocol.Adapter]time.Time
	coalescer                  *ChunkCoalescer

	sockSrv      *localSocketServer
	httpClient   *http.Client
	bundleClient *http.Client
	deliverMu    sync.Mutex

	mu                sync.Mutex
	sessions          map[string]*sessionSlot
	slotMeta          map[string]liveSlotMeta
	attempts          map[string]*attemptContext
	sessionOwner      map[acp.SessionId]string
	usageBySession    map[acp.SessionId]int64
	pendingCommands   map[acp.SessionId][]acp.AvailableCommand
	delegateTokens    map[string]*delegateTokenEntry
	resourceLocks     map[string]string                     // resourceName -> attemptID
	inPlaceActive     map[string]map[string]*attemptContext // canonical in-place dir -> attemptID -> attemptContext
	cancelledAttempts map[string]bool                       // B10: attemptID cancelled before/during dispatch
	reservedWorkers   int                                   // S1: atomic hard-cap reservation for global MaxLiveWorkers
	reservedByAdapter map[protocol.Adapter]int

	connMu             sync.Mutex
	wsConn             *websocket.Conn
	wsConnEpoch        uint64
	wsHighPrioCh       chan []byte
	wsSendCh           chan []byte
	wsDone             chan struct{}
	hbPeriod           time.Duration
	leaseTTL           time.Duration
	leaseV2Active      bool
	hasHubClockSync    bool
	hubSyncServerMs    int64
	hubSyncLowerMs     int64
	hubSyncUpperMs     int64
	hubSyncMono        time.Time
	hbSeq              int64
	hbSentMono         map[int64]time.Time
	lastHbSentMono     time.Time
	lastHubInboundMono time.Time
	lastReportedProbes []protocol.AgentProbe
	outboxTracker      *outboxInFlightTracker

	outboxWakeCh          chan struct{}
	heartbeatWakeCh       chan struct{}
	busSpoolWakeCh        chan struct{}
	deliveryRetryWakeCh   chan struct{}
	busSpoolMu            sync.Mutex
	delegateRetryBackoffs []time.Duration
	busSpoolRetryBackoffs []time.Duration
	runCtx                context.Context
	runCancel             context.CancelFunc
	wg                    sync.WaitGroup
}

// New creates and initializes a Runner with its local SQLite Outbox and chunk coalescer.
func New(ctx context.Context, cfg Config) (*Runner, error) {
	if strings.TrimSpace(cfg.MachineID) == "" {
		return nil, errors.New("machineId is required")
	}
	drivers := make(map[protocol.Adapter]AcpAdapterDriver, len(cfg.Drivers)+1)
	for adp, drv := range cfg.Drivers {
		if drv != nil {
			drivers[adp] = drv
		}
	}
	if cfg.Driver != nil {
		defaultAdp := protocol.AdapterAgy
		if len(cfg.SupportedAdapters) == 1 {
			defaultAdp = cfg.SupportedAdapters[0]
		}
		if _, exists := drivers[defaultAdp]; !exists {
			drivers[defaultAdp] = cfg.Driver
		}
	}
	if len(drivers) == 0 && cfg.AgentManager == nil {
		return nil, errors.New("at least one acp driver is required")
	}
	primaryDriver := cfg.Driver
	if primaryDriver == nil {
		if d, ok := drivers[protocol.AdapterAgy]; ok {
			primaryDriver = d
		} else {
			for _, d := range drivers {
				primaryDriver = d
				break
			}
		}
	}
	if cfg.DataDir == "" {
		cfg.DataDir = protocol.ExpandPath("~/.local/share/hebi8-orbit")
	} else {
		cfg.DataDir = protocol.ExpandPath(cfg.DataDir)
	}
	if cfg.OutboxDBPath == "" {
		cfg.OutboxDBPath = filepath.Join(cfg.DataDir, fmt.Sprintf("runner-outbox-%s.sqlite", cfg.MachineID))
	}
	if cfg.SocketPath == "" {
		cfg.SocketPath = filepath.Join(cfg.DataDir, fmt.Sprintf("runner-%s.sock", cfg.MachineID))
	}
	if cfg.RunnerVersion == "" {
		cfg.RunnerVersion = "0.2.0"
	}
	cfg.Executable = resolveRunnerExecutable(cfg.Executable)
	if cfg.ConfigApplyTimeout <= 0 {
		cfg.ConfigApplyTimeout = 10 * time.Second
	}
	if cfg.ChunkCoalesceWindow <= 0 {
		cfg.ChunkCoalesceWindow = 60 * time.Millisecond
	}
	if cfg.DefaultSwarmIdleTimeout <= 0 {
		cfg.DefaultSwarmIdleTimeout = 120 * time.Second
	}
	if cfg.DeliveryRetryInterval <= 0 {
		cfg.DeliveryRetryInterval = 2 * time.Second
	}
	if cfg.ReconnectInitialDelay <= 0 {
		cfg.ReconnectInitialDelay = 1 * time.Second
	}
	if cfg.ReconnectMaxDelay <= 0 {
		cfg.ReconnectMaxDelay = 15 * time.Second
	}
	if cfg.PermissionPolicy == nil {
		cfg.PermissionPolicy = defaultPermissionPolicy
	}
	if len(cfg.SupportedAdapters) == 0 {
		derived := make([]protocol.Adapter, 0, len(drivers))
		for _, a := range []protocol.Adapter{protocol.AdapterAgy, protocol.AdapterClaude, protocol.AdapterCodex} {
			if _, ok := drivers[a]; ok {
				derived = append(derived, a)
			}
		}
		for a := range drivers {
			if !slices.Contains(derived, a) {
				derived = append(derived, a)
			}
		}
		cfg.SupportedAdapters = derived
	}
	if strings.TrimSpace(cfg.HubHTTPURL) == "" && strings.TrimSpace(cfg.HubWSURL) != "" {
		cfg.HubHTTPURL = deriveHubHTTPURL(cfg.HubWSURL)
	}

	outbox, err := OpenLocalOutbox(ctx, cfg.OutboxDBPath)
	if err != nil {
		return nil, err
	}

	qc := cfg.QuotaCollector
	if qc == nil && cfg.AgentManager != nil {
		qc = NewQuotaCollector(QuotaCollectorConfig{
			ResolveMainCLI: cfg.AgentManager.ResolveMainCLIBin,
			MergedPATH:     cfg.AgentManager.MergedPATH(),
		})
	}

	r := &Runner{
		cfg:                    cfg,
		hubHTTPURL:             cfg.HubHTTPURL,
		hubWSURL:               cfg.HubWSURL,
		instanceID:             "run_" + ulid.Make().String(),
		outbox:                 outbox,
		driver:                 primaryDriver,
		drivers:                drivers,
		driverBins:             map[protocol.Adapter]string{},
		driverStarted:          map[protocol.Adapter]bool{},
		supportedAdps:          append([]protocol.Adapter(nil), cfg.SupportedAdapters...),
		agentMgr:               cfg.AgentManager,
		quotaCollector:         qc,
		agentAuth:              cfg.AgentAuth,
		lastPostQuotaByAdapter: map[protocol.Adapter]time.Time{},
		httpClient:             &http.Client{Timeout: 30 * time.Second},
		bundleClient:           newBundleClient(),
		sessions:               map[string]*sessionSlot{},
		slotMeta:               map[string]liveSlotMeta{},
		attempts:               map[string]*attemptContext{},
		sessionOwner:           map[acp.SessionId]string{},
		usageBySession:         map[acp.SessionId]int64{},
		pendingCommands:        map[acp.SessionId][]acp.AvailableCommand{},
		delegateTokens:         map[string]*delegateTokenEntry{},
		resourceLocks:          map[string]string{},
		cancelledAttempts:      map[string]bool{},
		reservedByAdapter:      map[protocol.Adapter]int{},
		hbPeriod:               10 * time.Second,
		outboxTracker:          newOutboxInFlightTracker(),
		outboxWakeCh:           make(chan struct{}, 1),
		heartbeatWakeCh:        make(chan struct{}, 1),
		busSpoolWakeCh:         make(chan struct{}, 1),
		deliveryRetryWakeCh:    make(chan struct{}, 1),
	}
	if r.agentAuth == nil && cfg.AgentManager != nil {
		r.agentAuth = NewAgentAuthManager(AgentAuthManagerConfig{
			MachineID:       cfg.MachineID,
			AgentMgr:        cfg.AgentManager,
			OnUpdate:        r.sendAgentAuthUpdate,
			OnAuthenticated: r.reprobeAdapterAfterAuth,
		})
	} else if r.agentAuth != nil {
		if r.agentAuth.cfg.OnUpdate == nil {
			r.agentAuth.cfg.OnUpdate = r.sendAgentAuthUpdate
		}
		if r.agentAuth.cfg.OnAuthenticated == nil && cfg.AgentManager != nil {
			r.agentAuth.cfg.OnAuthenticated = r.reprobeAdapterAfterAuth
		}
	}
	r.coalescer = NewChunkCoalescer(cfg.ChunkCoalesceWindow, r.flushCoalescedChunk)
	return r, nil
}

func deriveHubHTTPURL(wsRaw string) string {
	u, err := url.Parse(strings.TrimSpace(wsRaw))
	if err != nil || u.Host == "" {
		return ""
	}
	scheme := "http"
	if strings.EqualFold(u.Scheme, "wss") {
		scheme = "https"
	}
	return scheme + "://" + u.Host
}

func (r *Runner) supportedAdapters() []protocol.Adapter {
	r.driverMu.Lock()
	defer r.driverMu.Unlock()
	return append([]protocol.Adapter(nil), r.supportedAdps...)
}

// InstanceID returns this runner process's unique UUID (changes on every restart).
func (r *Runner) InstanceID() string { return r.instanceID }

// SocketPath returns the local Unix domain socket path for `orbit deliver`.
func (r *Runner) SocketPath() string { return r.cfg.SocketPath }

// Outbox exposes the local persistent outbox (primarily for tests/diagnostics).
func (r *Runner) Outbox() *LocalOutbox { return r.outbox }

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
	if err := drv.Start(startCtx, r.handleSessionUpdate, r.handlePermissionRequest); err != nil {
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
		if err := r.agyYoloDriver.Start(startCtx, r.handleSessionUpdate, r.handlePermissionRequest); err != nil {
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
			if err := r.agyYoloDriver.Start(startCtx, r.handleSessionUpdate, r.handlePermissionRequest); err != nil {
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
		if err := curDrv.Start(startCtx, r.handleSessionUpdate, r.handlePermissionRequest); err != nil {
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

// Start boots the primary ACP driver (or probes managed adapters lazily), opens the local Unix domain socket,
// and connects to Hub /ws/runner.
func (r *Runner) Start(ctx context.Context) error {
	if err := r.restorePrimary(ctx); err != nil {
		return fmt.Errorf("restore hosted Hub: %w", err)
	}
	r.runCtx, r.runCancel = context.WithCancel(ctx)

	if r.agentMgr != nil {
		// Probe all adapters upfront (capped ~10s) so runner.hello advertises accurate AgentProbes immediately,
		// while never failing runner startup if 0 adapters are ready yet.
		probeCtx, cancelProbe := context.WithTimeout(ctx, 15*time.Second)
		probes := r.agentMgr.ProbeAll(probeCtx)
		cancelProbe()
		r.syncDriversFromAgentManager(probes)
	} else {
		primaryAdapter := protocol.AdapterAgy
		r.driverMu.Lock()
		_, hasPrimary := r.drivers[primaryAdapter]
		if !hasPrimary && len(r.supportedAdps) > 0 {
			primaryAdapter = r.supportedAdps[0]
			_, hasPrimary = r.drivers[primaryAdapter]
		}
		r.driverMu.Unlock()
		if hasPrimary {
			if _, err := r.ensureDriverStarted(r.runCtx, primaryAdapter); err != nil {
				return err
			}
		}
	}

	if r.cfg.SocketPath != "" && r.cfg.SocketPath != "none" {
		sockSrv, err := startLocalSocketServer(r.cfg.SocketPath, r.HandleLocalDeliver, r.HandleLocalDelegate)
		if err != nil {
			_ = r.closeAllDrivers(ctx)
			return err
		}
		r.sockSrv = sockSrv
	}

	if strings.TrimSpace(r.currentHubWSURL()) != "" {
		r.wg.Add(1)
		go r.wsReconnectLoop()
	}

	r.wg.Add(1)
	go r.outboxPumpLoop()

	r.wg.Add(1)
	go r.deliveryRetryLoop()

	if r.cfg.IdleCloseSeconds > 0 {
		r.wg.Add(1)
		go r.idleSweepLoop()
	}

	return nil
}

func (r *Runner) closeAllDrivers(ctx context.Context) error {
	r.driverMu.Lock()
	toClose := make([]AcpAdapterDriver, 0, len(r.driverStarted))
	seen := map[AcpAdapterDriver]bool{}
	if r.agyYoloStarted && r.agyYoloDriver != nil {
		seen[r.agyYoloDriver] = true
		toClose = append(toClose, r.agyYoloDriver)
	}
	r.agyYoloDriver = nil
	r.agyYoloStarted = false
	for adp, started := range r.driverStarted {
		if !started {
			continue
		}
		if drv := r.drivers[adp]; drv != nil && !seen[drv] {
			seen[drv] = true
			toClose = append(toClose, drv)
		}
		delete(r.driverStarted, adp)
	}
	for _, drv := range r.retiredDrivers {
		if drv != nil && !seen[drv] {
			seen[drv] = true
			toClose = append(toClose, drv)
		}
	}
	r.retiredDrivers = nil
	r.driverMu.Unlock()

	// Also collect and close any project-scoped drivers owned by live or dead session slots.
	r.mu.Lock()
	slots := make([]*sessionSlot, 0, len(r.sessions))
	for _, slot := range r.sessions {
		slots = append(slots, slot)
	}
	r.mu.Unlock()
	for _, slot := range slots {
		slot.mu.Lock()
		if slot.scopedDriver && slot.driver != nil {
			if !seen[slot.driver] {
				seen[slot.driver] = true
				toClose = append(toClose, slot.driver)
			}
			slot.driver = nil
			slot.scopedDriver = false
			slot.driverSig = ""
			slot.projectEnvHash = ""
		}
		slot.mu.Unlock()
	}

	var errs []error
	for _, drv := range toClose {
		if err := drv.Close(ctx); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// Close gracefully terminates WS connections, active attempts, local socket, ACP subprocesses, and SQLite outbox.
func (r *Runner) Close(ctx context.Context) error {
	if r.runCancel != nil {
		r.runCancel()
	}
	r.coalescer.Close()
	if r.agentAuth != nil {
		r.agentAuth.Close()
	}

	// Cancel all active attempts cleanly
	r.mu.Lock()
	atts := make([]*attemptContext, 0, len(r.attempts))
	for _, a := range r.attempts {
		atts = append(atts, a)
	}
	r.mu.Unlock()
	for _, a := range atts {
		a.mu.Lock()
		if a.swarmIdleTimer != nil {
			a.swarmIdleTimer.Stop()
		}
		if a.cancelFn != nil {
			a.cancelFn()
		}
		a.mu.Unlock()
	}

	r.closeActiveWS(websocket.StatusGoingAway, "runner shutting down")
	r.wg.Wait()
	r.discardStagedBundle()
	r.bundleClient.CloseIdleConnections()

	r.mu.Lock()
	r.delegateTokens = map[string]*delegateTokenEntry{}
	r.mu.Unlock()

	var err1, err2, err3 error
	if r.sockSrv != nil {
		err1 = r.sockSrv.Close()
	}
	err2 = r.closeAllDrivers(ctx)
	err3 = r.outbox.Close()
	return errors.Join(err1, err2, err3)
}

// SimulateAbruptDisconnect tears down the current WS TCP connection immediately without terminating
// in-memory attempts or changing runnerInstanceId (for testing transient disconnect & redelivery in R3).
func (r *Runner) SimulateAbruptDisconnect() {
	r.connMu.Lock()
	conn := r.wsConn
	r.connMu.Unlock()
	if conn != nil {
		_ = conn.CloseNow()
	}
}

// WaitAttemptDone waits for a specific attempt goroutine to exit (helper for tests).
func (r *Runner) WaitAttemptDone(ctx context.Context, attemptID string) error {
	r.mu.Lock()
	a, ok := r.attempts[attemptID]
	r.mu.Unlock()
	if !ok {
		return nil
	}
	select {
	case <-a.doneCh:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// HeldResourceOwner returns the attemptID holding resourceName, or "" if free.
func (r *Runner) HeldResourceOwner(resourceName string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.resourceLocks[resourceName]
}

// SessionStateSnapshot inspects the internal state of wbSessionID (for concurrency tests R1/R2).
func (r *Runner) SessionStateSnapshot(wbSessionID string) (protocol.SessionRuntimeState, acp.SessionId, string, bool) {
	r.mu.Lock()
	slot, ok := r.sessions[wbSessionID]
	r.mu.Unlock()
	if !ok {
		return "", "", "", false
	}
	slot.mu.Lock()
	defer slot.mu.Unlock()
	return slot.runtimeState, slot.providerSessionID, slot.cwd, slot.locked
}

func (r *Runner) getOrCreateSessionSlot(wbSessionID string) *sessionSlot {
	r.mu.Lock()
	defer r.mu.Unlock()
	slot, ok := r.sessions[wbSessionID]
	if !ok {
		slot = &sessionSlot{
			wbSessionID:    wbSessionID,
			runtimeState:   protocol.SessionStarting,
			lastActivityAt: time.Now(),
		}
		r.sessions[wbSessionID] = slot
	}
	return slot
}

// HandleDispatch accepts an attempt.dispatch frame (deduplicated by attemptId) and starts execution.
// B10: Rejects any attemptId already cancelled locally (in-memory or persisted in Outbox cancelled_attempts).
func (r *Runner) HandleDispatch(dispatch protocol.AttemptDispatchFrame) {
	if cancelled, err := r.outbox.IsAttemptCancelled(r.runCtx, dispatch.AttemptID); err == nil && cancelled {
		return
	}
	r.mu.Lock()
	if r.cancelledAttempts[dispatch.AttemptID] {
		r.mu.Unlock()
		return
	}
	if _, exists := r.attempts[dispatch.AttemptID]; exists {
		r.mu.Unlock()
		return
	}
	actx, cancel := context.WithCancel(r.runCtx)
	swarmTimeout := r.cfg.DefaultSwarmIdleTimeout
	if dispatch.SwarmIdleTimeoutMs > 0 {
		swarmTimeout = time.Duration(dispatch.SwarmIdleTimeoutMs) * time.Millisecond
	}
	recvNow := time.Now()
	refSrvMs := dispatch.ServerTime
	if refSrvMs <= 0 {
		refSrvMs = dispatch.DispatchedAt
	}
	deadline, wallDeadlineMs, tracked := r.translateServerExpiryBoundsWithAnchor(refSrvMs, dispatch.LeaseExpiresAt, time.Time{}, recvNow)
	att := &attemptContext{
		dispatch:               dispatch,
		state:                  protocol.AttemptLeased,
		promptDoneCh:           make(chan struct{}),
		tracker:                NewActiveSwarmTracker(dispatch.AttemptID),
		pendingApprovals:       map[string]*pendingApprovalHandle{},
		boardDelivered:         map[string]bool{},
		boardQueuedIDs:         map[string]bool{},
		swarmIdleTimeout:       swarmTimeout,
		receivedAtMs:           recvNow.UnixMilli(),
		leaseExpiresAtServerMs: dispatch.LeaseExpiresAt,
		leaseWallDeadlineMs:    wallDeadlineMs,
		leaseDeadline:          deadline,
		leaseTracked:           tracked,
		cancelFn:               cancel,
		doneCh:                 make(chan struct{}),
	}
	r.attempts[dispatch.AttemptID] = att
	r.mu.Unlock()

	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		defer close(att.doneCh)
		r.executeAttempt(actx, att)
	}()
}

func (r *Runner) executeAttempt(ctx context.Context, att *attemptContext) {
	dispatch := att.dispatch
	// B19: Resources are released by completeInMemoryFinalize strictly AFTER durable Outbox persistence;
	// this defer only cleans up temporary worker reservations or shutdown exits when Runner itself stops.
	defer func() {
		r.releaseWorkerReservation(att)
		if r.runCtx.Err() != nil {
			r.releaseAttemptResources(att)
		}
	}()

	// Wave 3C-1: Pre-start lease check & active lease watchdog BEFORE touching resources, worktrees, or ACP sessions.
	if r.abortIfLeaseExpiredBeforeStart(att) {
		return
	}
	r.startAttemptLeaseWatchdog(ctx, att)

	// B18: Reject unsupported session adapters explicitly instead of silently running agy.
	supported := r.supportedAdapters()
	if protocol.SessionAdapter(dispatch.Adapter).IsValid() && !slices.Contains(supported, dispatch.Adapter) {
		r.finalizeAttemptDurable(att, protocol.AttemptFailed, map[string]any{
			"state":       string(protocol.AttemptFailed),
			"errorCode":   "UNSUPPORTED_ADAPTER",
			"errorDetail": fmt.Sprintf("runner %s does not support adapter %q (supported: %v)", r.cfg.MachineID, dispatch.Adapter, supported),
		})
		return
	}

	// 1. Transition to preparing (carrying runnerReceivedAt telemetry)
	r.setAttemptState(att, protocol.AttemptPreparing, map[string]any{
		"state":            string(protocol.AttemptPreparing),
		"runnerReceivedAt": att.receivedAtMs,
	})

	// 2. Acquire explicitly configured exclusive machine resources atomically in lexicographical order
	isInternalRollover := dispatch.TriggerKind.IsInternalRollover()
	isInPlace := dispatch.IsPlainFolder || dispatch.Isolation == protocol.IsolationInPlace
	reqResources := append([]string(nil), dispatch.RequiredResources...)
	if len(reqResources) > 0 {
		waited := false
		lastWaitingReason := ""
		for {
			if r.abortIfLeaseExpiredBeforeStart(att) {
				return
			}
			if err := ctx.Err(); err != nil {
				if r.abortIfLeaseExpiredBeforeStart(att) {
					return
				}
				r.finalizeAttemptDurable(att, protocol.AttemptCancelled, map[string]any{
					"state":       string(protocol.AttemptCancelled),
					"errorCode":   "CANCELLED",
					"errorDetail": "cancelled while waiting for resources",
				})
				return
			}
			ok, reason := r.tryAcquireResources(ctx, att, reqResources)
			if ok {
				break
			}
			if !waited || reason != lastWaitingReason {
				waited = true
				lastWaitingReason = reason
				r.setAttemptState(att, protocol.AttemptWaitingResource, map[string]any{
					"state":         string(protocol.AttemptWaitingResource),
					"waitingReason": reason,
				})
			}
			select {
			case <-ctx.Done():
				if r.abortIfLeaseExpiredBeforeStart(att) {
					return
				}
				r.finalizeAttemptDurable(att, protocol.AttemptCancelled, map[string]any{
					"state":       string(protocol.AttemptCancelled),
					"errorCode":   "CANCELLED",
					"errorDetail": "cancelled while waiting for resources",
				})
				return
			case <-time.After(1 * time.Second):
			}
		}
		if waited {
			r.setAttemptState(att, protocol.AttemptPreparing, map[string]any{
				"state": string(protocol.AttemptPreparing),
			})
		}
	}

	if r.abortIfLeaseExpiredBeforeStart(att) {
		return
	}
	// 3. Prepare isolated worktree and fixed review base SHA
	worktreePath, baseSHA, err := prepareWorktree(ctx, dispatch, r.cfg.DataDir, r.downloadInputDeliveryBundle)
	if err != nil {
		if r.abortIfLeaseExpiredBeforeStart(att) {
			return
		}
		r.finalizeAttemptDurable(att, protocol.AttemptFailed, map[string]any{
			"state":       string(protocol.AttemptFailed),
			"errorCode":   "WORKTREE_PREPARE_FAILED",
			"errorDetail": err.Error(),
		})
		return
	}
	var beforeSnap *gitops.FolderSnapshot
	if isInPlace && !isInternalRollover {
		r.registerInPlaceAttempt(att, worktreePath)
		defer r.unregisterInPlaceAttempt(att)
		if snap, snapErr := gitops.CaptureFolderSnapshot(worktreePath); snapErr == nil {
			beforeSnap = snap
		}
	}
	att.mu.Lock()
	att.worktreePath = worktreePath
	att.baseSHA = baseSHA
	att.beforeFolderSnap = beforeSnap
	att.mu.Unlock()

	// 4. Per-wbSessionId single-flight serialization (prevents close vs dispatch race!)
	wbSessionID := dispatch.WBSessionID
	if wbSessionID == "" {
		wbSessionID = "ses_" + dispatch.AttemptID
	}
	if dispatch.ForceNewProviderSession {
		// Detach/close any existing session on wbSessionID BEFORE worker slot reservation
		// so MaxLiveWorkers==1 does not deadlock against the session being replaced.
		_, _ = r.CloseSessionSafely(ctx, wbSessionID)
	}
	// S1: Atomically enforce effective MaxLiveWorkers hard cap (per-agent setting or runner config).
	if r.effectiveMaxLiveWorkers(dispatch.Adapter) > 0 {
		if err := r.reserveLiveWorkerSlot(ctx, att, wbSessionID); err != nil {
			if r.abortIfLeaseExpiredBeforeStart(att) {
				return
			}
			r.finalizeAttemptDurable(att, protocol.AttemptCancelled, map[string]any{
				"state":       string(protocol.AttemptCancelled),
				"errorCode":   "CANCELLED",
				"errorDetail": "cancelled while waiting for available worker slot",
			})
			return
		}
	}
	if r.abortIfLeaseExpiredBeforeStart(att) {
		return
	}
	slot := r.getOrCreateSessionSlot(wbSessionID)

	slot.mu.Lock()
	if r.checkAndMarkLeaseLost(att) {
		slot.mu.Unlock()
		r.releaseWorkerReservation(att)
		r.abortIfLeaseExpiredBeforeStart(att)
		return
	}
	sid, promptText, needsRetiredSweep, restoreThoughtOptID, restoreThoughtOptVal, err := r.ensureSessionReadyLocked(ctx, att, slot)
	if err != nil {
		slot.runtimeState = protocol.SessionDead
		slot.orbitMCPAttached = false
		r.revokeSessionDelegateTokenLocked(slot)
		r.syncSlotMetaLocked(slot)
		slot.mu.Unlock()
		r.sweepRetiredDrivers()
		r.releaseWorkerReservation(att)
		if r.abortIfLeaseExpiredBeforeStart(att) {
			return
		}
		errCode := "SESSION_PREPARE_FAILED"
		if strings.Contains(err.Error(), "CONFIG_APPLY_FAILED") {
			errCode = "CONFIG_APPLY_FAILED"
		}
		r.finalizeAttemptDurable(att, protocol.AttemptFailed, map[string]any{
			"state":        string(protocol.AttemptFailed),
			"worktreePath": worktreePath,
			"baseSha":      baseSHA,
			"errorCode":    errCode,
			"errorDetail":  err.Error(),
		})
		return
	}

	slot.adapter = dispatch.Adapter
	if slot.adapter == "" {
		slot.adapter = protocol.AdapterAgy
	}
	slot.providerSessionID = sid
	slot.cwd = worktreePath
	slot.runtimeState = protocol.SessionLive
	slot.inFlightPrompt = true
	slot.promptOwnerAttemptID = dispatch.AttemptID
	slot.lastOwnerAttemptID = dispatch.AttemptID
	slot.lastActivityAt = time.Now()

	att.mu.Lock()
	att.slot = slot
	att.providerSessionID = sid
	att.inFlightPrompts++
	att.promptReturned = false
	att.promptAdjudicatedClean = false
	att.usageUpdated = false
	drv := att.driver
	att.mu.Unlock()

	// Drain any commands buffered during LoadSession before checking r.pendingCommands and binding sessionOwner.
	var startupCmds []acp.AvailableCommand
	hasStartupCmds := false
	if source, ok := drv.(interface {
		TakePendingCommands(acp.SessionId) ([]acp.AvailableCommand, bool)
	}); ok {
		if cmds, found := source.TakePendingCommands(sid); found {
			startupCmds = cmds
			hasStartupCmds = true
		}
	}

	r.mu.Lock()
	if pending, ok := r.pendingCommands[sid]; ok {
		startupCmds = pending
		hasStartupCmds = true
		delete(r.pendingCommands, sid)
	}
	r.sessionOwner[sid] = dispatch.AttemptID
	r.slotMeta[wbSessionID] = liveSlotMeta{
		adapter:    slot.adapter,
		live:       true,
		inFlight:   true,
		locked:     slot.locked,
		lastActive: slot.lastActivityAt,
	}
	r.mu.Unlock()
	slot.mu.Unlock()
	if needsRetiredSweep {
		r.sweepRetiredDrivers()
	}
	// Session is now live and counted under slotMeta -> release pre-creation reservation
	r.releaseWorkerReservation(att)

	// Final pre-prompt lease gate right before entering running / sending ACP prompt
	if r.checkAndMarkLeaseLost(att) {
		slot.mu.Lock()
		if slot.promptOwnerAttemptID == dispatch.AttemptID {
			slot.inFlightPrompt = false
			slot.promptOwnerAttemptID = ""
		}
		r.syncSlotMetaLocked(slot)
		slot.mu.Unlock()
		att.mu.Lock()
		if att.inFlightPrompts > 0 {
			att.inFlightPrompts--
		}
		att.promptReturned = true
		att.mu.Unlock()
		r.mu.Lock()
		if r.sessionOwner[sid] == dispatch.AttemptID {
			delete(r.sessionOwner, sid)
		}
		r.mu.Unlock()
		r.abortIfLeaseExpiredBeforeStart(att)
		return
	}
	r.startAttemptLeaseWatchdog(ctx, att)

	// 5. Enter running state and send ACP session/prompt
	r.setAttemptState(att, protocol.AttemptRunning, map[string]any{
		"state":             string(protocol.AttemptRunning),
		"providerSessionId": string(sid),
		"worktreePath":      worktreePath,
		"baseSha":           baseSHA,
	})

	if hasStartupCmds {
		att.commandsMu.Lock()
		if !att.liveCommandsSeen {
			r.emitCommandsUpdateLocked(dispatch.AttemptID, dispatch.LeaseToken, dispatch.Adapter, startupCmds)
		}
		att.commandsMu.Unlock()
	}
	var drvErr error
	if drv == nil {
		drv, drvErr = r.driverForSession(dispatch.Adapter, sid)
	}
	var promptResp acp.PromptResponse
	var promptErr error
	explicitCompact := !isInternalRollover && isExplicitCompactPrompt(dispatch.Prompt)
	r.mu.Lock()
	usedBefore, hasUsedBefore := r.usageBySession[sid]
	r.mu.Unlock()
	if drvErr != nil {
		promptErr = drvErr
	} else {
		snap := r.snapshotHubClockSync()
		now := time.Now()
		att.mu.Lock()
		canPrompt := !att.finalized && !att.checkAndMarkLeaseLostWithSyncLocked(snap, now)
		if canPrompt {
			att.promptSent = true
		}
		att.mu.Unlock()
		if !canPrompt {
			slot.mu.Lock()
			if slot.promptOwnerAttemptID == dispatch.AttemptID {
				slot.inFlightPrompt = false
				slot.promptOwnerAttemptID = ""
			}
			r.syncSlotMetaLocked(slot)
			slot.mu.Unlock()
			att.mu.Lock()
			if att.inFlightPrompts > 0 {
				att.inFlightPrompts--
			}
			att.promptReturned = true
			att.mu.Unlock()
			att.promptDoneOnce.Do(func() { close(att.promptDoneCh) })
			r.mu.Lock()
			if r.sessionOwner[sid] == dispatch.AttemptID {
				delete(r.sessionOwner, sid)
			}
			r.mu.Unlock()
			r.abortIfLeaseExpiredBeforeStart(att)
			return
		}
		promptResp, promptErr = drv.Prompt(ctx, sid, promptText)
		if restoreThoughtOptID != "" && restoreThoughtOptVal != "" && r.runCtx.Err() == nil {
			rctx, rcancel := context.WithTimeout(r.runCtx, r.cfg.ConfigApplyTimeout)
			if resp, rErr := drv.SetConfigOption(rctx, sid, restoreThoughtOptID, restoreThoughtOptVal); rErr == nil && len(resp.ConfigOptions) > 0 {
				slot.mu.Lock()
				if slot.providerSessionID == sid {
					slot.sessionOpts = resp.ConfigOptions
				}
				slot.mu.Unlock()
			}
			rcancel()
		}
	}
	if explicitCompact {
		completed := promptErr == nil && (promptResp.StopReason == acp.StopReasonEndTurn || promptResp.StopReason == "")
		status, summary := "completed", "上下文压缩已完成"
		if !completed {
			status, summary = "failed", "上下文压缩未完成"
		}
		payload := map[string]any{"status": status, "summary": summary, "adapter": string(dispatch.Adapter)}
		if hasUsedBefore {
			payload["usedBefore"] = usedBefore
		}
		r.mu.Lock()
		usedAfter, hasUsedAfter := r.usageBySession[sid]
		r.mu.Unlock()
		att.mu.Lock()
		usageUpdated := att.usageUpdated
		att.mu.Unlock()
		if hasUsedAfter && usageUpdated {
			payload["usedAfter"] = usedAfter
		}
		r.coalescer.FlushAttempt(dispatch.AttemptID)
		_, _ = r.enqueueOutbox(r.runCtx, dispatch.AttemptID, dispatch.LeaseToken, protocol.OutboxFrameEvents, map[string]any{
			"kind": string(protocol.EventACPCompactDone), "visibility": string(protocol.VisibilityTimeline),
			"actorKind": string(protocol.ActorAgent), "actorId": string(dispatch.Adapter), "payload": payload,
		})
	}

	// B2: Only clear slot.inFlightPrompt if THIS attempt still owns the in-flight prompt!
	slot.mu.Lock()
	if slot.promptOwnerAttemptID == dispatch.AttemptID {
		slot.inFlightPrompt = false
		slot.promptOwnerAttemptID = ""
	}
	slot.lastActivityAt = time.Now()
	r.syncSlotMetaLocked(slot)
	slot.mu.Unlock()

	att.mu.Lock()
	alreadyFinal := att.finalized
	if att.inFlightPrompts > 0 {
		att.inFlightPrompts--
	}
	att.promptReturned = (att.inFlightPrompts == 0)
	att.lastStopReason = promptResp.StopReason
	finalReq := att.finalRequested
	explicitDlvID := att.explicitFinalDeliveryID
	hasDelivery := att.hasDelivery
	att.mu.Unlock()
	att.promptDoneOnce.Do(func() { close(att.promptDoneCh) })

	if alreadyFinal {
		return
	}

	// P1 #8: Hidden internal rollover turns MUST fail cleanly if they attempted to request tool permission,
	// even if the ACP driver swallowed cancellation and returned end_turn.
	att.mu.Lock()
	rolloverPermDenied := att.rolloverPermDenied
	att.mu.Unlock()
	if rolloverPermDenied {
		r.coalescer.FlushAttempt(dispatch.AttemptID)
		r.finalizeAttemptDurable(att, protocol.AttemptFailed, map[string]any{
			"state":       string(protocol.AttemptFailed),
			"errorCode":   "ROLLOVER_PERMISSION_DENIED",
			"errorDetail": "internal rollover turn requested tool permission; aborted for safe fallback",
		})
		return
	}

	// B1: ALWAYS adjudicate promptErr and ACP StopReason FIRST — an earlier in-flight `orbit deliver --final`
	// MUST NEVER promote an errored, cancelled, refused, or truncated prompt into `succeeded`!
	att.mu.Lock()
	leaseLostDuringPrompt := att.leaseLost
	att.mu.Unlock()
	if leaseLostDuringPrompt {
		r.coalescer.FlushAttempt(dispatch.AttemptID)
		r.isolateAndCloseSessionIfOwnedByAttempt(dispatch.AttemptID, slot, sid)
		r.finalizeAttemptDurable(att, protocol.AttemptExpired, map[string]any{
			"state":                string(protocol.AttemptExpired),
			"sessionLocked":        true,
			"errorCode":            "LEASE_EXPIRED_DURING_EXECUTION",
			"errorDetail":          "Hub 已确认租约失效，已停止发起后续工作，请先核对现场",
			"executionDisposition": string(protocol.ExecutionPossiblyExecuted),
		})
		return
	}
	if promptErr != nil {
		r.coalescer.FlushAttempt(dispatch.AttemptID)
		if errors.Is(ctx.Err(), context.Canceled) {
			sessionLocked := false
			if att.tracker.HasActiveWorkers() {
				r.isolateAndCloseSession(slot, sid)
				sessionLocked = true
			}
			r.finalizeAttemptDurable(att, protocol.AttemptCancelled, map[string]any{
				"state":         string(protocol.AttemptCancelled),
				"sessionLocked": sessionLocked,
				"errorCode":     "CANCELLED",
				"errorDetail":   "attempt cancelled",
			})
			return
		}
		att.mu.Lock()
		sawOutput := att.receivedOutputFrame || att.hasDelivery
		att.mu.Unlock()
		failPayload := map[string]any{
			"state":       string(protocol.AttemptFailed),
			"errorCode":   "ACP_PROMPT_FAILED",
			"errorDetail": promptErr.Error(),
		}
		if !sawOutput {
			failPayload["promptNotDelivered"] = true
		}
		r.finalizeAttemptDurable(att, protocol.AttemptFailed, failPayload)
		return
	}

	// B1: Explicitly adjudicate ACP StopReason — refusal / max_tokens / max_turn_requests CANNOT succeed!
	switch promptResp.StopReason {
	case acp.StopReasonCancelled:
		r.coalescer.FlushAttempt(dispatch.AttemptID)
		sessionLocked := false
		if att.tracker.HasActiveWorkers() {
			r.isolateAndCloseSession(slot, sid)
			sessionLocked = true
		}
		r.finalizeAttemptDurable(att, protocol.AttemptCancelled, map[string]any{
			"state":         string(protocol.AttemptCancelled),
			"stopReason":    string(promptResp.StopReason),
			"sessionLocked": sessionLocked,
			"errorCode":     "CANCELLED",
			"errorDetail":   "acp stopReason=cancelled",
		})
		return

	case acp.StopReasonRefusal, acp.StopReasonMaxTokens, acp.StopReasonMaxTurnRequests:
		r.coalescer.FlushAttempt(dispatch.AttemptID)
		r.finalizeAttemptDurable(att, protocol.AttemptFailed, map[string]any{
			"state":       string(protocol.AttemptFailed),
			"stopReason":  string(promptResp.StopReason),
			"errorCode":   "ABNORMAL_STOP_REASON",
			"errorDetail": fmt.Sprintf("agent stopped with %s", promptResp.StopReason),
		})
		return

	case acp.StopReasonEndTurn, "":
		// Proceed with explicit final delivery / swarm monitoring / normal completion checks below.

	default:
		r.coalescer.FlushAttempt(dispatch.AttemptID)
		r.finalizeAttemptDurable(att, protocol.AttemptFailed, map[string]any{
			"state":       string(protocol.AttemptFailed),
			"stopReason":  string(promptResp.StopReason),
			"errorCode":   "UNKNOWN_STOP_REASON",
			"errorDetail": fmt.Sprintf("unexpected stopReason %q", promptResp.StopReason),
		})
		return
	}

	att.mu.Lock()
	att.promptAdjudicatedClean = (att.inFlightPrompts == 0 && !att.finalized && !att.leaseLost)
	finalReq = att.finalRequested
	explicitDlvID = att.explicitFinalDeliveryID
	att.mu.Unlock()

	// B2: If `orbit deliver --final` ran during the in-flight Prompt() AND the prompt ended cleanly (end_turn),
	// finalize now after Prompt() has released exclusive sessionOwner ownership.
	if finalReq {
		att.ackPendingWG.Wait()
		r.coalescer.FlushAttempt(dispatch.AttemptID)
		activeWorkers := att.tracker.ActiveWorkerCount()
		sessionLocked := false
		if activeWorkers > 0 {
			r.isolateAndCloseSessionIfOwnedByAttempt(dispatch.AttemptID, slot, sid)
			sessionLocked = true
		}
		_, _, rejCount, nonZeroCount := att.tracker.Stats()
		unresRej, unresNonZero := att.tracker.UnresolvedCounts()
		payload := map[string]any{
			"state":                       string(protocol.AttemptSucceeded),
			"stopReason":                  string(acp.StopReasonEndTurn),
			"completionSource":            string(protocol.CompletionExplicitDeliver),
			"promptObserved":              true,
			"deliveryId":                  explicitDlvID,
			"sessionLocked":               sessionLocked,
			"rejectedToolCount":           rejCount,
			"nonZeroExitCount":            nonZeroCount,
			"unresolvedRejectedToolCount": unresRej,
			"unresolvedNonZeroExitCount":  unresNonZero,
		}
		if promptResp.Usage != nil {
			payload["tokenUsage"] = map[string]any{
				"input":      promptResp.Usage.InputTokens,
				"output":     promptResp.Usage.OutputTokens,
				"cachedRead": promptResp.Usage.CachedReadTokens,
				"thought":    promptResp.Usage.ThoughtTokens,
			}
		}
		r.finalizeAttemptDurable(att, protocol.AttemptSucceeded, payload)
		return
	}

	// 6. Spike Boundary #1: Check if native Swarm workers are still active after end_turn
	if !isInternalRollover && att.tracker.HasActiveWorkers() {
		r.setAttemptState(att, protocol.AttemptSwarmMonitoring, map[string]any{
			"state":          string(protocol.AttemptSwarmMonitoring),
			"promptObserved": true,
			"activeWorkers":  att.tracker.ActiveWorkerNames(),
		})
		r.armSwarmIdleTimer(att, slot)
		// Stay alive keeping sessionOwner[sid] bound until explicit `orbit deliver --final`, cancel, Hub fencing, or swarm_idle_timeout!
		<-ctx.Done()
		att.mu.Lock()
		alreadyFinalSwarm := att.finalized
		att.mu.Unlock()
		if !alreadyFinalSwarm && r.checkAndMarkLeaseLost(att) {
			r.coalescer.FlushAttempt(dispatch.AttemptID)
			r.isolateAndCloseSessionIfOwnedByAttempt(dispatch.AttemptID, slot, sid)
			r.finalizeAttemptDurable(att, protocol.AttemptExpired, map[string]any{
				"state":                string(protocol.AttemptExpired),
				"sessionLocked":        true,
				"errorCode":            "LEASE_EXPIRED_DURING_EXECUTION",
				"errorDetail":          "Hub 已确认租约失效，已停止发起后续工作，请先核对现场",
				"executionDisposition": string(protocol.ExecutionPossiblyExecuted),
			})
		}
		return
	}

	// Normal single-turn end_turn completion (record Boundary #5 counters honestly)
	// Wait for any in-flight approval_ack outbox writes so approval_ack strictly precedes terminal state.
	att.ackPendingWG.Wait()
	r.coalescer.FlushAttempt(dispatch.AttemptID)
	_, _, rejCount, nonZeroCount := att.tracker.Stats()
	unresRej, unresNonZero := att.tracker.UnresolvedCounts()

	// Orbit infra auto-wrapup: for isolated Git worktree turns, automatically package and publish
	// a checkpoint delivery whenever files changed vs baseSHA — including follow-up edits made
	// AFTER an earlier mid-turn `orbit deliver`. Never treat worktree check failures as clean!
	autoDeliveryID := ""
	if !isInternalRollover && !protocol.IsVirtualProjectID(dispatch.ProjectID) && !isInPlace && strings.TrimSpace(dispatch.MirrorBarePath) != "" {
		if hasPendingFinal, err := r.outbox.HasUnemittedFinalDelivery(ctx, dispatch.AttemptID); err == nil && hasPendingFinal {
			r.waitPendingDeliveryOrSettleLeaseLoss(ctx, att, slot, sid)
			return
		}
		att.mu.Lock()
		lastDeliveredFP := att.lastDeliveredFingerprint
		att.mu.Unlock()

		var (
			changed bool
			chkErr  error
		)
		if !hasDelivery {
			changed, chkErr = worktreeHasChanges(ctx, worktreePath, baseSHA)
		} else {
			curFP, fpErr := worktreeStateFingerprint(ctx, worktreePath)
			if fpErr != nil {
				chkErr = fpErr
			} else {
				changed = (lastDeliveredFP == "" || curFP != lastDeliveredFP)
			}
		}
		if chkErr != nil {
			r.finalizeAttemptDurable(att, protocol.AttemptFailed, map[string]any{
				"state":                       string(protocol.AttemptFailed),
				"stopReason":                  string(acp.StopReasonEndTurn),
				"errorCode":                   "WORKTREE_CHECK_FAILED",
				"errorDetail":                 fmt.Sprintf("检查工作树状态失败: %v", chkErr),
				"rejectedToolCount":           rejCount,
				"nonZeroExitCount":            nonZeroCount,
				"unresolvedRejectedToolCount": unresRej,
				"unresolvedNonZeroExitCount":  unresNonZero,
			})
			return
		}
		if changed {
			termState := protocol.AttemptSucceeded
			termErrCode := ""
			termErrDetail := ""
			var finalPayload map[string]any
			if unresRej > 0 {
				termState = protocol.AttemptNeedsVerification
				termErrCode = "UNRESOLVED_TOOL_FAILURE"
				termErrDetail = "本轮存在未解决的工具审批拒绝，请人工核对后再决定是否续跑"
				finalPayload = map[string]any{
					"state":                       string(protocol.AttemptNeedsVerification),
					"stopReason":                  string(acp.StopReasonEndTurn),
					"completionSource":            string(protocol.CompletionPromptEndTurn),
					"promptObserved":              true,
					"sessionLocked":               true,
					"errorCode":                   termErrCode,
					"errorDetail":                 termErrDetail,
					"rejectedToolCount":           rejCount,
					"nonZeroExitCount":            nonZeroCount,
					"unresolvedRejectedToolCount": unresRej,
					"unresolvedNonZeroExitCount":  unresNonZero,
				}
			} else {
				finalPayload = map[string]any{
					"state":                       string(protocol.AttemptSucceeded),
					"stopReason":                  string(acp.StopReasonEndTurn),
					"completionSource":            string(protocol.CompletionPromptEndTurn),
					"promptObserved":              true,
					"rejectedToolCount":           rejCount,
					"nonZeroExitCount":            nonZeroCount,
					"unresolvedRejectedToolCount": unresRej,
					"unresolvedNonZeroExitCount":  unresNonZero,
				}
				if promptResp.Usage != nil {
					finalPayload["tokenUsage"] = map[string]any{
						"input":      promptResp.Usage.InputTokens,
						"output":     promptResp.Usage.OutputTokens,
						"cachedRead": promptResp.Usage.CachedReadTokens,
						"thought":    promptResp.Usage.ThoughtTokens,
					}
				}
			}
			dlvID, pendingRetry, finalizedAtomically, dlvErr := r.autoDeliverWorktree(ctx, att, slot, sid, hasDelivery, termState, termErrCode, termErrDetail, finalPayload)
			if dlvErr != nil {
				r.finalizeAttemptDurable(att, protocol.AttemptFailed, map[string]any{
					"state":                       string(protocol.AttemptFailed),
					"stopReason":                  string(acp.StopReasonEndTurn),
					"errorCode":                   "AUTO_DELIVERY_FAILED",
					"errorDetail":                 fmt.Sprintf("自动打包工作树变更失败: %v", dlvErr),
					"rejectedToolCount":           rejCount,
					"nonZeroExitCount":            nonZeroCount,
					"unresolvedRejectedToolCount": unresRej,
					"unresolvedNonZeroExitCount":  unresNonZero,
				})
				return
			}
			if pendingRetry {
				// Transient network failure after checkpoint was durably saved to pending_deliveries:
				// wait for retryPendingDeliveries to publish the delivery FIRST and then emit the
				// persisted terminal state (succeeded OR needs_verification) atomically, or settle on lease loss.
				r.waitPendingDeliveryOrSettleLeaseLoss(ctx, att, slot, sid)
				return
			}
			if finalizedAtomically {
				return
			}
			autoDeliveryID = dlvID
		}
	}
	if unresRej > 0 {
		r.isolateAndCloseSession(slot, sid)
		nvPayload := map[string]any{
			"state":                       string(protocol.AttemptNeedsVerification),
			"stopReason":                  string(acp.StopReasonEndTurn),
			"completionSource":            string(protocol.CompletionPromptEndTurn),
			"promptObserved":              true,
			"sessionLocked":               true,
			"errorCode":                   "UNRESOLVED_TOOL_FAILURE",
			"errorDetail":                 "本轮存在未解决的工具审批拒绝，请人工核对后再决定是否续跑",
			"rejectedToolCount":           rejCount,
			"nonZeroExitCount":            nonZeroCount,
			"unresolvedRejectedToolCount": unresRej,
			"unresolvedNonZeroExitCount":  unresNonZero,
		}
		if autoDeliveryID != "" {
			nvPayload["deliveryId"] = autoDeliveryID
		}
		r.finalizeAttemptDurable(att, protocol.AttemptNeedsVerification, nvPayload)
		return
	}

	payload := map[string]any{
		"state":                       string(protocol.AttemptSucceeded),
		"stopReason":                  string(acp.StopReasonEndTurn),
		"completionSource":            string(protocol.CompletionPromptEndTurn),
		"promptObserved":              true,
		"rejectedToolCount":           rejCount,
		"nonZeroExitCount":            nonZeroCount,
		"unresolvedRejectedToolCount": unresRej,
		"unresolvedNonZeroExitCount":  unresNonZero,
	}
	if autoDeliveryID != "" {
		payload["deliveryId"] = autoDeliveryID
	}
	if !isInternalRollover && isInPlace {
		att.mu.Lock()
		bSnap := att.beforeFolderSnap
		wt := att.worktreePath
		overlap := att.concurrentInPlaceOverlap
		wroteOrExec := att.performedNonReadOnlyTool
		att.mu.Unlock()
		if !overlap || wroteOrExec {
			if afterSnap, snapErr := gitops.CaptureFolderSnapshot(wt); snapErr == nil {
				att.mu.Lock()
				overlap = att.concurrentInPlaceOverlap
				wroteOrExec = att.performedNonReadOnlyTool
				att.mu.Unlock()
				if !overlap || wroteOrExec {
					fc := gitops.DiffFolderSnapshots(bSnap, afterSnap)
					if len(fc.Files) > 0 {
						if overlap {
							fc.ConcurrentSharedDir = true
							fc.ConcurrentNotice = "共享目录存在并发运行，以下变更清单可能包含同期其他会话的修改"
						}
						payload["folderChanges"] = fc
					}
				}
			}
		}
	}
	if promptResp.Usage != nil {
		payload["tokenUsage"] = map[string]any{
			"input":      promptResp.Usage.InputTokens,
			"output":     promptResp.Usage.OutputTokens,
			"cachedRead": promptResp.Usage.CachedReadTokens,
			"thought":    promptResp.Usage.ThoughtTokens,
		}
	}
	r.finalizeAttemptDurable(att, protocol.AttemptSucceeded, payload)
}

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
	wantsAgyYolo := protocol.IsAgyYoloMode(adapter, d.DesiredConfig["mode"])
	if wantsAgyYolo && !d.ExplicitFullPermission {
		return "", "", false, "", "", errors.New("agy YOLO requires explicit full permission for this turn")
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
		slot.sessionOpts = nil
		slot.sessionModes = nil
		r.revokeSessionDelegateTokenLocked(slot)
		if oldSID != "" {
			r.mu.Lock()
			delete(r.pendingCommands, oldSID)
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
	if envChanged || adapterChanged || needReplaceScoped || modeChanged || (d.ForceNewProviderSession && (slot.driver != nil || slot.providerSessionID != "")) {
		detachOldDriver(slot.driver, slot.scopedDriver, slot.providerSessionID)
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
		if sErr := scopedDrv.Start(startCtx, r.handleSessionUpdate, r.handlePermissionRequest); sErr != nil {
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
	if d.Adapter == protocol.AdapterAgy && !d.TriggerKind.IsInternalRollover() {
		promptText = withBareCompactFocus(promptText)
	}
	prependContract := false

	reusingLiveInMemory := canReuse && !envChanged && drv.IsSessionLiveInMemory(expectedSID)
	var (
		delegateToken string
		mcpServerName string
		mcpServers    []acp.McpServer
		mcpAttached   bool
	)
	// prepareFreshSessionMCP mints a brand-new delegateToken and per-session MCP server name
	// for a single ACP session open/resume/load attempt, after revoking any prior token.
	prepareFreshSessionMCP := func() context.Context {
		r.revokeSessionDelegateTokenLocked(slot)
		delegateToken = r.ensureSessionDelegateTokenLocked(slot, d)
		mcpServerName = generateOrbitMCPServerName()
		mcpServers = r.buildOrbitMCPServers(d, delegateToken, mcpServerName)
		mcpAttached = false
		return WithSessionMCPAttachReport(WithSessionMCPServers(ctx, mcpServers), &mcpAttached)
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

	openNewSession := func() (acp.NewSessionResponse, error) {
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
				return resp, nil
			}
			r.revokeSessionDelegateTokenLocked(slot)
			if !shouldRebuildForStale(opErr) {
				return resp, opErr
			}
			if rebuildErr := rebuildStaleDriver(); rebuildErr != nil {
				return resp, fmt.Errorf("%w (stale driver rebuild failed: %v)", opErr, rebuildErr)
			}
		}
	}

	var sid acp.SessionId
	sessionOpts := slot.sessionOpts
	sessionModes := slot.sessionModes
	openedSession := false
	// P1 #6: Warm rollover :seal MUST run against the existing live/resumable providerSessionId;
	// NEVER silently open a brand-new empty ACP session for a warm seal!
	if d.TriggerKind == protocol.TriggerRolloverSeal && (!canReuse || expectedSID == "") {
		cleanupNewScoped()
		return "", "", needsRetiredSweep, "", "", errors.New("WARM_SEAL_SESSION_UNAVAILABLE: warm rollover seal requires an existing resumable provider session")
	}
	switch {
	case !canReuse:
		openedSession = true
		resp, err := openNewSession()
		if err != nil {
			r.revokeSessionDelegateTokenLocked(slot)
			cleanupNewScoped()
			return "", "", needsRetiredSweep, "", "", fmt.Errorf("new session (%s): %w", adapter, err)
		}
		sid = resp.SessionId
		sessionOpts = resp.ConfigOptions
		sessionModes = resp.Modes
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
							if d.TriggerKind == protocol.TriggerRolloverSeal {
								return "", "", needsRetiredSweep, "", "", fmt.Errorf("WARM_SEAL_RESUME_FAILED: %w (stale driver rebuild failed: %v)", err, rebuildErr)
							}
							return "", "", needsRetiredSweep, "", "", fmt.Errorf("resume session (%s): %w (stale driver rebuild failed: %v)", adapter, err, rebuildErr)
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
							if d.TriggerKind == protocol.TriggerRolloverSeal {
								return "", "", needsRetiredSweep, "", "", fmt.Errorf("WARM_SEAL_RESUME_FAILED: %w (stale driver rebuild failed: %v)", err, rebuildErr)
							}
							return "", "", needsRetiredSweep, "", "", fmt.Errorf("load session (%s): %w (stale driver rebuild failed: %v)", adapter, err, rebuildErr)
						}
						rebuiltForStale = true
					}
				}
			}
			if rebuiltForStale {
				continue
			}

			if d.TriggerKind == protocol.TriggerRolloverSeal {
				r.revokeSessionDelegateTokenLocked(slot)
				cleanupNewScoped()
				return "", "", needsRetiredSweep, "", "", fmt.Errorf("WARM_SEAL_RESUME_FAILED: failed to resume or load provider session %s for warm rollover seal", expectedSID)
			}
			if retriedStaleDriver && isStaleExecutableSessionError(lastResumeErr, driverBinPath(drv, usedSig)) {
				r.revokeSessionDelegateTokenLocked(slot)
				cleanupNewScoped()
				return "", "", needsRetiredSweep, "", "", fmt.Errorf("resume session (%s): %w", adapter, lastResumeErr)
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
					return "", "", needsRetiredSweep, "", "", fmt.Errorf("fallback new session (%s): %w (stale driver rebuild failed: %v)", adapter, err, rebuildErr)
				}
				// Rebuilt fresh driver during cold-recovery fallback: attempt ResumeSession/LoadSession
				// for expectedSID on the fresh driver FIRST before falling back to NewSession.
				continue
			}
			cleanupNewScoped()
			return "", "", needsRetiredSweep, "", "", fmt.Errorf("fallback new session (%s): %w", adapter, err)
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
		if len(mcpServers) > 0 && mcpAttached {
			slot.orbitMCPAttached = true
			slot.orbitMCPServerName = mcpServerName
		} else {
			// Driver either did not attach Orbit MCP or fell back internally to empty McpServers:
			// immediately revoke the delegate token handed to the failed initial request.
			r.revokeSessionDelegateTokenLocked(slot)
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

	// IRON LAW: Re-apply and strictly verify every desired config option before sending prompt
	updatedOpts, appliedMode, err := r.applyAndVerifyConfig(ctx, drv, sid, desiredForApply, sessionOpts, sessionModes)
	if err != nil {
		// S1: Close the leaked ACP session (and any newly created project-scoped driver) on config failure,
		// and unconditionally revoke the session delegate token.
		slot.orbitMCPAttached = false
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

	slot.appliedMode = appliedMode
	att.mu.Lock()
	att.appliedMode = appliedMode
	att.mu.Unlock()

	if prependContract && strings.TrimSpace(d.SystemPromptAppend) != "" {
		promptText = "<orbit_contract>\n" + d.SystemPromptAppend + "\n</orbit_contract>\n\n" + promptText
	}
	return sid, promptText, needsRetiredSweep, restoreThoughtOptID, restoreThoughtOptVal, nil
}

// applyTemporaryThoughtLevel best-effort lowers the thought/effort config option for a single
// internal attempt (e.g. rollover :seal / :renew) without mutating DesiredConfig or failing
// adapters that do not advertise a thought-level option.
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
		allowed := collectSelectOptionValues(matched.Options)
		if len(allowed) > 0 && !slices.Contains(allowed, resolvedVal) {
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

func currentSessionMode(opts []acp.SessionConfigOption, modes *acp.SessionModeState) string {
	for _, opt := range opts {
		if opt.Select == nil {
			continue
		}
		cat := ""
		if opt.Select.Category != nil {
			cat = configCategoryString(*opt.Select.Category)
		}
		if cat == "mode" || string(opt.Select.Id) == "mode" {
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
	appliedMode := currentSessionMode(sessionOpts, sessionModes)
	if len(desired) == 0 {
		return sessionOpts, appliedMode, nil
	}
	keys := make([]string, 0, len(desired))
	for k, v := range desired {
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

		optCtx, cancel := context.WithTimeout(ctx, r.cfg.ConfigApplyTimeout)
		resp, err := drv.SetConfigOption(optCtx, sid, resolvedID, resolvedVal)
		cancel()
		if err != nil {
			return currentOpts, appliedMode, fmt.Errorf("configId %q (resolved %q=%q) failed: %w", k, resolvedID, resolvedVal, err)
		}
		if len(resp.ConfigOptions) > 0 {
			currentOpts = resp.ConfigOptions
		}
		if !verifyConfigOptionApplied(resp.ConfigOptions, resolvedID, resolvedVal) {
			return currentOpts, appliedMode, fmt.Errorf("configId %q (resolved %q) verification mismatch (expected %q)", k, resolvedID, resolvedVal)
		}
		isModeOpt := k == "mode" || resolvedID == "mode" || (matched != nil && matched.Category != nil && configCategoryString(*matched.Category) == "mode")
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
	// 2. Category match fallback (e.g. Orbit "thought_level" or "effort" -> category "thought_level")
	if matched == nil {
		wantCat := desiredKey
		if wantCat == "effort" || wantCat == "reasoning_effort" {
			wantCat = "thought_level"
		}
		for _, o := range opts {
			if o.Select != nil && o.Select.Category != nil && configCategoryString(*o.Select.Category) == wantCat {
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
	if matched == nil {
		return nil, desiredKey, desiredVal
	}

	allowed := collectSelectOptionValues(matched.Options)
	if len(allowed) == 0 || slices.Contains(allowed, desiredVal) {
		return matched, string(matched.Id), desiredVal
	}

	// Normalized cross-adapter alias mapping ONLY when the option explicitly advertises the mapped value
	cat := ""
	if matched.Category != nil {
		cat = configCategoryString(*matched.Category)
	}
	if cat == "mode" || string(matched.Id) == "mode" {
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
		return []string{"default", "workspace-write", "read-only"}
	case "auto":
		return []string{"auto", "agent", "acceptEdits", "accept-edits"}
	case "full", "bypass", "bypasspermissions", "agent-full-access":
		return []string{"bypassPermissions", "agent-full-access", "auto"}
	case "accept-edits", "acceptedits":
		return []string{"accept-edits", "acceptEdits", "workspace-write"}
	case "plan":
		return []string{"plan", "read-only"}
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

	if slot.inFlightPrompt {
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
	r.revokeSessionDelegateTokenLocked(slot)
	drv := slot.driver
	isScoped := slot.scopedDriver
	sid := slot.providerSessionID
	slot.driver = nil
	slot.scopedDriver = false
	slot.driverSig = ""
	r.mu.Lock()
	delete(r.pendingCommands, sid)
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

// OrbitMCPServerNameForSession returns the active randomized Orbit MCP server name for wbSessionID (for diagnostics/tests).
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

func generateOrbitMCPServerName() string {
	var raw [4]byte
	_, _ = rand.Read(raw[:])
	return "orbit" + hex.EncodeToString(raw[:])
}

func isSupportedMCPNamespaceAdapter(adapter protocol.Adapter) bool {
	switch adapter {
	case protocol.AdapterAgy, protocol.AdapterClaude, protocol.AdapterCodex:
		return true
	default:
		return false
	}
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
				},
			},
		},
	}
}

// Strict caller-side DTOs for local Runner Socket /delegate/* endpoints.
// Deliberately omit parentTaskId / parentAttemptId / delegatedByAttemptId so DisallowUnknownFields
// rejects any caller attempt to inject or shadow authoritative session identity (including case variants).
type localDelegateSpawnInput struct {
	Title              string                   `json:"title,omitempty"`
	Goal               string                   `json:"goal"`
	Tags               []string                 `json:"tags,omitempty"`
	Role               string                   `json:"role,omitempty"`
	ProjectID          string                   `json:"projectId,omitempty"`
	MachineID          string                   `json:"machineId,omitempty"`
	PartID             string                   `json:"partId,omitempty"`
	LocationID         string                   `json:"locationId,omitempty"`
	UseWorktree        *bool                    `json:"useWorktree,omitempty"`
	RequiredCapability string                   `json:"requiredCapability,omitempty"`
	Adapter            protocol.Adapter         `json:"adapter,omitempty"`
	Config             map[string]string        `json:"config,omitempty"`
	NotifyParent       *bool                    `json:"notifyParent,omitempty"`
	SettlePolicy       string                   `json:"settlePolicy,omitempty"`
	BarrierGroup       string                   `json:"barrierGroup,omitempty"`
	AfterTaskID        string                   `json:"afterTaskId,omitempty"`
	ReviewGate         *protocol.ReviewGateSpec `json:"reviewGate,omitempty"`
	IdempotencyKey     string                   `json:"idempotencyKey,omitempty"`
}

type localDelegateListInput struct {
	IncludeArchived bool `json:"includeArchived,omitempty"`
	IncludeTargets  bool `json:"includeTargets,omitempty"`
}

type localDelegateSendInput struct {
	ChildTaskID    string                `json:"childTaskId"`
	Action         string                `json:"action,omitempty"`
	InputID        string                `json:"inputId,omitempty"`
	Message        string                `json:"message"`
	Mode           protocol.FollowupMode `json:"mode,omitempty"`
	IdempotencyKey string                `json:"idempotencyKey,omitempty"`
}

type localDelegateReadInput struct {
	ChildTaskID string `json:"childTaskId"`
	Limit       int    `json:"limit,omitempty"`
}

type localDelegateCancelInput struct {
	ChildTaskID string `json:"childTaskId"`
	Reason      string `json:"reason,omitempty"`
}

type localDelegateBoardReadInput struct {
	BoardTaskID string `json:"boardTaskId,omitempty"`
	BeforeSeq   int64  `json:"beforeSeq,omitempty"`
	Limit       int    `json:"limit,omitempty"`
}

type localDelegateBoardPostInput struct {
	BoardTaskID   string `json:"boardTaskId,omitempty"`
	Body          string `json:"body"`
	TargetMention string `json:"targetMention,omitempty"`
}

type hubDelegateSpawnPayload struct {
	ParentTaskID    string `json:"parentTaskId"`
	ParentAttemptID string `json:"parentAttemptId"`
	protocol.CreateChildTaskRequest
}

type hubDelegateListPayload struct {
	ParentTaskID    string `json:"parentTaskId"`
	ParentAttemptID string `json:"parentAttemptId"`
	IncludeArchived bool   `json:"includeArchived,omitempty"`
	IncludeTargets  bool   `json:"includeTargets,omitempty"`
}

type hubDelegateSendPayload struct {
	ParentTaskID    string                `json:"parentTaskId"`
	ParentAttemptID string                `json:"parentAttemptId"`
	ChildTaskID     string                `json:"childTaskId"`
	Action          string                `json:"action,omitempty"`
	InputID         string                `json:"inputId,omitempty"`
	Message         string                `json:"message"`
	Mode            protocol.FollowupMode `json:"mode,omitempty"`
	IdempotencyKey  string                `json:"idempotencyKey,omitempty"`
}

type hubDelegateReadPayload struct {
	ParentTaskID    string `json:"parentTaskId"`
	ParentAttemptID string `json:"parentAttemptId"`
	ChildTaskID     string `json:"childTaskId"`
	Limit           int    `json:"limit,omitempty"`
}

type hubDelegateCancelPayload struct {
	ParentTaskID    string `json:"parentTaskId"`
	ParentAttemptID string `json:"parentAttemptId"`
	ChildTaskID     string `json:"childTaskId"`
	Reason          string `json:"reason,omitempty"`
}

type hubDelegateBoardReadPayload struct {
	ParentTaskID    string `json:"parentTaskId"`
	ParentAttemptID string `json:"parentAttemptId"`
	BoardTaskID     string `json:"boardTaskId,omitempty"`
	BeforeSeq       int64  `json:"beforeSeq,omitempty"`
	Limit           int    `json:"limit,omitempty"`
}

type hubDelegateBoardPostPayload struct {
	ParentTaskID    string `json:"parentTaskId"`
	ParentAttemptID string `json:"parentAttemptId"`
	BoardTaskID     string `json:"boardTaskId,omitempty"`
	Body            string `json:"body"`
	TargetMention   string `json:"targetMention,omitempty"`
}

type localDelegateBusSayInput struct {
	End            bool            `json:"end,omitempty"`
	To             string          `json:"to"`
	Body           string          `json:"body"`
	ReplyTo        string          `json:"reply_to,omitempty"`
	Priority       string          `json:"priority,omitempty"`
	IdempotencyKey string          `json:"idempotency_key,omitempty"`
	Wake           bool            `json:"wake,omitempty"`
	ClaimCheck     map[string]any  `json:"claim_check,omitempty"`
	Meta           json.RawMessage `json:"meta,omitempty"`
}

type hubDelegateBusSayPayload struct {
	End             bool            `json:"end,omitempty"`
	CallerTaskID    string          `json:"callerTaskId"`
	CallerAttemptID string          `json:"callerAttemptId"`
	To              string          `json:"to"`
	Body            string          `json:"body"`
	ReplyTo         string          `json:"reply_to,omitempty"`
	Priority        string          `json:"priority,omitempty"`
	IdempotencyKey  string          `json:"idempotency_key,omitempty"`
	Wake            bool            `json:"wake,omitempty"`
	ClaimCheck      map[string]any  `json:"claim_check,omitempty"`
	Meta            json.RawMessage `json:"meta,omitempty"`
}

type localDelegateBusReadInput struct {
	DeferAck    bool                       `json:"defer_ack,omitempty"`
	Ack         []protocol.BusInputReceipt `json:"ack,omitempty"`
	Limit       int                        `json:"limit,omitempty"`
	IncludeRead bool                       `json:"include_read,omitempty"`
	MsgID       string                     `json:"msg_id,omitempty"`
}

type hubDelegateBusReadPayload struct {
	DeferAck        bool                       `json:"defer_ack,omitempty"`
	Ack             []protocol.BusInputReceipt `json:"ack,omitempty"`
	CallerTaskID    string                     `json:"callerTaskId"`
	CallerAttemptID string                     `json:"callerAttemptId"`
	Limit           int                        `json:"limit,omitempty"`
	IncludeRead     bool                       `json:"include_read,omitempty"`
	MsgID           string                     `json:"msg_id,omitempty"`
}

type localDelegateBusNewsInput struct {
	TopicID string `json:"topic_id,omitempty"`
	Limit   int    `json:"limit,omitempty"`
	Peek    bool   `json:"peek,omitempty"`
}

type hubDelegateBusNewsPayload struct {
	CallerTaskID    string `json:"callerTaskId"`
	CallerAttemptID string `json:"callerAttemptId"`
	TopicID         string `json:"topic_id,omitempty"`
	Limit           int    `json:"limit,omitempty"`
	Peek            bool   `json:"peek,omitempty"`
}

type localDelegateBusSubscribeInput struct {
	Action          string `json:"action"`
	TopicID         string `json:"topic_id,omitempty"`
	TopicKind       string `json:"topic_kind,omitempty"`
	FeedURL         string `json:"feed_url,omitempty"`
	PollIntervalSec int    `json:"poll_interval_sec,omitempty"`
	WakeMode        string `json:"wake_mode,omitempty"`
	WakeFilter      string `json:"wake_filter,omitempty"`
	Title           string `json:"title,omitempty"`
	Summary         string `json:"summary,omitempty"`
	URL             string `json:"url,omitempty"`
	Severity        string `json:"severity,omitempty"`
	DedupKey        string `json:"dedup_key,omitempty"`
}

type hubDelegateBusSubscribePayload struct {
	CallerTaskID    string `json:"callerTaskId"`
	CallerAttemptID string `json:"callerAttemptId"`
	Action          string `json:"action"`
	TopicID         string `json:"topic_id,omitempty"`
	TopicKind       string `json:"topic_kind,omitempty"`
	FeedURL         string `json:"feed_url,omitempty"`
	PollIntervalSec int    `json:"poll_interval_sec,omitempty"`
	WakeMode        string `json:"wake_mode,omitempty"`
	WakeFilter      string `json:"wake_filter,omitempty"`
	Title           string `json:"title,omitempty"`
	Summary         string `json:"summary,omitempty"`
	URL             string `json:"url,omitempty"`
	Severity        string `json:"severity,omitempty"`
	DedupKey        string `json:"dedup_key,omitempty"`
}

type localDelegateBusScheduleInput struct {
	Action         string          `json:"action"`
	ScheduleID     string          `json:"schedule_id,omitempty"`
	TargetKind     string          `json:"target_kind,omitempty"`
	TargetID       string          `json:"target_id,omitempty"`
	RuleKind       string          `json:"rule_kind,omitempty"`
	DelaySec       *int            `json:"delay_sec,omitempty"`
	RunAt          string          `json:"run_at,omitempty"`
	IntervalSec    *int            `json:"interval_sec,omitempty"`
	CronExpr       string          `json:"cron_expr,omitempty"`
	Timezone       string          `json:"timezone,omitempty"`
	Priority       string          `json:"priority,omitempty"`
	Title          string          `json:"title,omitempty"`
	Body           string          `json:"body,omitempty"`
	Meta           json.RawMessage `json:"meta,omitempty"`
	MaxRuns        int             `json:"max_runs,omitempty"`
	IdempotencyKey string          `json:"idempotency_key,omitempty"`
}

type hubDelegateBusSchedulePayload struct {
	CallerTaskID    string          `json:"callerTaskId"`
	CallerAttemptID string          `json:"callerAttemptId"`
	Action          string          `json:"action"`
	ScheduleID      string          `json:"schedule_id,omitempty"`
	TargetKind      string          `json:"target_kind,omitempty"`
	TargetID        string          `json:"target_id,omitempty"`
	RuleKind        string          `json:"rule_kind,omitempty"`
	DelaySec        *int            `json:"delay_sec,omitempty"`
	RunAt           string          `json:"run_at,omitempty"`
	IntervalSec     *int            `json:"interval_sec,omitempty"`
	CronExpr        string          `json:"cron_expr,omitempty"`
	Timezone        string          `json:"timezone,omitempty"`
	Priority        string          `json:"priority,omitempty"`
	Title           string          `json:"title,omitempty"`
	Body            string          `json:"body,omitempty"`
	Meta            json.RawMessage `json:"meta,omitempty"`
	MaxRuns         int             `json:"max_runs,omitempty"`
	IdempotencyKey  string          `json:"idempotency_key,omitempty"`
}

type localDelegateBusHookCheckInput struct {
	Peek   bool   `json:"peek,omitempty"`
	CWD    string `json:"cwd,omitempty"`
	TaskID string `json:"taskId,omitempty"`
}

type hubDelegateBusHookCheckPayload struct {
	CallerTaskID    string `json:"callerTaskId"`
	CallerAttemptID string `json:"callerAttemptId"`
	Peek            bool   `json:"peek,omitempty"`
}

func decodeStrictLocalDelegateJSON(rawBody []byte, dst any) error {
	trimmed := bytes.TrimSpace(rawBody)
	if len(trimmed) == 0 {
		return nil
	}
	// Reject duplicate keys at the top-level JSON object before strict typed decoding.
	if err := rejectDuplicateTopLevelJSONKeys(trimmed); err != nil {
		return err
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return errors.New("unexpected trailing JSON content")
	}
	return nil
}

func rejectDuplicateTopLevelJSONKeys(raw []byte) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	delim, ok := tok.(json.Delim)
	if !ok || delim != '{' {
		return errors.New("request body must be a JSON object")
	}
	seen := map[string]bool{}
	for dec.More() {
		kTok, err := dec.Token()
		if err != nil {
			return err
		}
		key, ok := kTok.(string)
		if !ok {
			return errors.New("invalid JSON object key")
		}
		lower := strings.ToLower(key)
		if seen[lower] {
			return fmt.Errorf("duplicate or conflicting JSON field %q", key)
		}
		seen[lower] = true
		var skip json.RawMessage
		if err := dec.Decode(&skip); err != nil {
			return err
		}
	}
	return nil
}

// HandleLocalDelegate validates the per-session delegate token and live session/attempt state
// on ORBIT_RUNNER_SOCK, enforces plan/read-only write guards, strictly decodes caller fields,
// and forwards a freshly constructed typed payload with authoritative parentTaskId/parentAttemptId to Hub.
func (r *Runner) HandleLocalDelegate(ctx context.Context, action, delegateToken string, rawBody []byte) (int, []byte, error) {
	delegateToken = strings.TrimSpace(delegateToken)
	if delegateToken == "" {
		// Allow read-only PostToolUse hook probe without X-Orbit-Delegate-Token by matching
		// the caller's working directory (or ORBIT_TASK_ID) to a unique active attempt in Runner memory.
		if action == "bus-hook-check" {
			return r.handleTokenlessBusHookCheck(ctx, rawBody)
		}
		return http.StatusUnauthorized, nil, errors.New("missing X-Orbit-Delegate-Token")
	}
	r.mu.Lock()
	entry, ok := r.delegateTokens[delegateToken]
	var snap delegateTokenEntry
	var slot *sessionSlot
	var att *attemptContext
	if ok && entry != nil {
		snap = *entry
		slot = r.sessions[snap.WBSessionID]
		att = r.attempts[snap.AttemptID]
	}
	r.mu.Unlock()
	if !ok || snap.TaskID == "" || snap.AttemptID == "" || slot == nil || att == nil {
		return http.StatusUnauthorized, nil, errors.New("invalid or expired delegate token")
	}

	slot.mu.Lock()
	slotLive := slot.runtimeState != protocol.SessionDead &&
		slot.runtimeState != protocol.SessionIdleClosed &&
		slot.orbitMCPAttached &&
		slot.delegateToken == delegateToken
	slotMode := slot.appliedMode
	slot.mu.Unlock()
	if !slotLive {
		return http.StatusUnauthorized, nil, errors.New("session is closed or dead")
	}

	att.mu.Lock()
	attActive := !att.finalized && slices.Contains(protocol.ActiveAttemptStates, att.state)
	if attActive {
		att.receivedOutputFrame = true
	}
	attMode := att.appliedMode
	desiredMode := att.dispatch.DesiredConfig["mode"]
	attLeaseToken := att.dispatch.LeaseToken
	att.mu.Unlock()
	if !attActive {
		return http.StatusUnauthorized, nil, errors.New("session has no active attempt")
	}
	if r.checkAndMarkLeaseLost(att) {
		return http.StatusConflict, nil, errors.New("attempt lease expired")
	}

	// Independently enforce read-only/plan session mode at the Socket execution boundary for write actions.
	effectiveMode := attMode
	if effectiveMode == "" {
		effectiveMode = slotMode
	}
	if effectiveMode == "" {
		effectiveMode = desiredMode
	}
	if (action == "spawn" || action == "cancel" || action == "board-post" || action == "bus-say") && isReadOnlySessionMode(effectiveMode) {
		return http.StatusForbidden, nil, fmt.Errorf("delegate action %q is forbidden in %s mode", action, effectiveMode)
	}

	if strings.TrimSpace(r.currentHubHTTPURL()) == "" {
		return http.StatusServiceUnavailable, nil, errors.New("hub HTTP URL is not configured on runner")
	}

	var (
		upstreamPayload  any
		delegateIdempKey string
		noAutoRetry      bool
		isBusSayToUser   bool
		busSayUserBody   string
		busSayUserIdem   string
		isSpoolable      bool
		spoolID          string
		spoolTarget      string
		spoolRowKey      string
		spoolPayloadKey  string
	)
	switch action {
	case "spawn":
		var in localDelegateSpawnInput
		if err := decodeStrictLocalDelegateJSON(rawBody, &in); err != nil {
			return http.StatusBadRequest, nil, fmt.Errorf("invalid delegate spawn JSON: %w", err)
		}
		idemKey := strings.TrimSpace(in.IdempotencyKey)
		if idemKey == "" {
			idemKey = "dlg_spawn_" + ulid.Make().String()
		}
		delegateIdempKey = idemKey
		upstreamPayload = hubDelegateSpawnPayload{
			ParentTaskID:    snap.TaskID,
			ParentAttemptID: snap.AttemptID,
			CreateChildTaskRequest: protocol.CreateChildTaskRequest{
				Title:                in.Title,
				Goal:                 in.Goal,
				Tags:                 in.Tags,
				Role:                 in.Role,
				DelegatedByAttemptID: snap.AttemptID,
				ProjectID:            in.ProjectID,
				MachineID:            in.MachineID,
				PartID:               in.PartID,
				LocationID:           in.LocationID,
				UseWorktree:          in.UseWorktree,
				RequiredCapability:   in.RequiredCapability,
				Adapter:              in.Adapter,
				Config:               in.Config,
				NotifyParent:         in.NotifyParent,
				SettlePolicy:         in.SettlePolicy,
				BarrierGroup:         in.BarrierGroup,
				AfterTaskID:          in.AfterTaskID,
				ReviewGate:           in.ReviewGate,
				IdempotencyKey:       idemKey,
			},
		}
	case "list":
		var in localDelegateListInput
		if err := decodeStrictLocalDelegateJSON(rawBody, &in); err != nil {
			return http.StatusBadRequest, nil, fmt.Errorf("invalid delegate list JSON: %w", err)
		}
		upstreamPayload = hubDelegateListPayload{
			ParentTaskID:    snap.TaskID,
			ParentAttemptID: snap.AttemptID,
			IncludeArchived: in.IncludeArchived,
			IncludeTargets:  in.IncludeTargets,
		}
	case "send":
		var in localDelegateSendInput
		if err := decodeStrictLocalDelegateJSON(rawBody, &in); err != nil {
			return http.StatusBadRequest, nil, fmt.Errorf("invalid delegate send JSON: %w", err)
		}
		subAct := strings.ToLower(strings.TrimSpace(in.Action))
		if subAct == "" {
			subAct = "send"
		}
		if isReadOnlySessionMode(effectiveMode) && subAct != "list_queue" {
			return http.StatusForbidden, nil, fmt.Errorf("delegate action %q (action=%q) is forbidden in %s mode", action, subAct, effectiveMode)
		}
		sendIdem := strings.TrimSpace(in.IdempotencyKey)
		if subAct == "send" {
			if sendIdem == "" {
				sendIdem = "dlg_send_" + ulid.Make().String()
			}
			delegateIdempKey = sendIdem
		} else if subAct == "withdraw" || subAct == "replace" {
			// Single-attempt delivery: avoid blind automatic retries overwriting concurrent edits
			// if the original HTTP response was dropped after Hub committed.
			noAutoRetry = true
		}
		upstreamPayload = hubDelegateSendPayload{
			ParentTaskID:    snap.TaskID,
			ParentAttemptID: snap.AttemptID,
			ChildTaskID:     in.ChildTaskID,
			Action:          in.Action,
			InputID:         in.InputID,
			Message:         in.Message,
			Mode:            in.Mode,
			IdempotencyKey:  sendIdem,
		}
	case "read":
		var in localDelegateReadInput
		if err := decodeStrictLocalDelegateJSON(rawBody, &in); err != nil {
			return http.StatusBadRequest, nil, fmt.Errorf("invalid delegate read JSON: %w", err)
		}
		upstreamPayload = hubDelegateReadPayload{
			ParentTaskID:    snap.TaskID,
			ParentAttemptID: snap.AttemptID,
			ChildTaskID:     in.ChildTaskID,
			Limit:           in.Limit,
		}
	case "cancel":
		var in localDelegateCancelInput
		if err := decodeStrictLocalDelegateJSON(rawBody, &in); err != nil {
			return http.StatusBadRequest, nil, fmt.Errorf("invalid delegate cancel JSON: %w", err)
		}
		upstreamPayload = hubDelegateCancelPayload{
			ParentTaskID:    snap.TaskID,
			ParentAttemptID: snap.AttemptID,
			ChildTaskID:     in.ChildTaskID,
			Reason:          in.Reason,
		}
	case "board-read":
		var in localDelegateBoardReadInput
		if err := decodeStrictLocalDelegateJSON(rawBody, &in); err != nil {
			return http.StatusBadRequest, nil, fmt.Errorf("invalid delegate board-read JSON: %w", err)
		}
		upstreamPayload = hubDelegateBoardReadPayload{
			ParentTaskID:    snap.TaskID,
			ParentAttemptID: snap.AttemptID,
			BoardTaskID:     strings.TrimSpace(in.BoardTaskID),
			BeforeSeq:       in.BeforeSeq,
			Limit:           in.Limit,
		}
	case "board-post":
		var in localDelegateBoardPostInput
		if err := decodeStrictLocalDelegateJSON(rawBody, &in); err != nil {
			return http.StatusBadRequest, nil, fmt.Errorf("invalid delegate board-post JSON: %w", err)
		}
		delegateIdempKey = "dlg_board_" + ulid.Make().String()
		upstreamPayload = hubDelegateBoardPostPayload{
			ParentTaskID:    snap.TaskID,
			ParentAttemptID: snap.AttemptID,
			BoardTaskID:     strings.TrimSpace(in.BoardTaskID),
			Body:            in.Body,
			TargetMention:   in.TargetMention,
		}
	case "bus-say":
		var in localDelegateBusSayInput
		if err := decodeStrictLocalDelegateJSON(rawBody, &in); err != nil {
			return http.StatusBadRequest, nil, fmt.Errorf("invalid delegate bus-say JSON: %w", err)
		}
		trimmedTo := strings.TrimSpace(in.To)
		if in.End && trimmedTo != "user" {
			return http.StatusBadRequest, nil, errors.New("end requires to=user")
		}
		trimmedBody := strings.TrimSpace(in.Body)
		idemKey := strings.TrimSpace(in.IdempotencyKey)
		if strings.EqualFold(trimmedTo, "user") {
			if idemKey == "" && trimmedBody != "" {
				idemKey = "bussay:" + ulid.Make().String()
			}
			isBusSayToUser = trimmedBody != ""
			busSayUserBody = trimmedBody
			busSayUserIdem = idemKey
		} else if trimmedTo != "" && trimmedBody != "" {
			isSpoolable = true
			spoolID = "spl_" + ulid.Make().String()
			if idemKey == "" {
				idemKey = "spool:" + spoolID
			}
			spoolPayloadKey = idemKey
			spoolTarget = normalizeBusSpoolMailboxTarget(trimmedTo)
			spoolRowKey = buildBusSpoolDedupKey("bus-say", spoolTarget, snap.TaskID, idemKey)
		}
		upstreamPayload = hubDelegateBusSayPayload{
			End:             in.End,
			CallerTaskID:    snap.TaskID,
			CallerAttemptID: snap.AttemptID,
			To:              in.To,
			Body:            in.Body,
			ReplyTo:         in.ReplyTo,
			Priority:        in.Priority,
			IdempotencyKey:  idemKey,
			Wake:            in.Wake,
			ClaimCheck:      in.ClaimCheck,
			Meta:            in.Meta,
		}
	case "bus-read":
		var in localDelegateBusReadInput
		if err := decodeStrictLocalDelegateJSON(rawBody, &in); err != nil {
			return http.StatusBadRequest, nil, fmt.Errorf("invalid delegate bus-read JSON: %w", err)
		}
		if in.Ack != nil && (len(in.Ack) == 0 || len(in.Ack) > 100) {
			return http.StatusBadRequest, nil, errors.New("invalid input receipt count")
		}
		noAutoRetry = len(in.Ack) == 0
		upstreamPayload = hubDelegateBusReadPayload{
			DeferAck: in.DeferAck, Ack: in.Ack,
			CallerTaskID:    snap.TaskID,
			CallerAttemptID: snap.AttemptID,
			Limit:           in.Limit,
			IncludeRead:     in.IncludeRead,
			MsgID:           strings.TrimSpace(in.MsgID),
		}
	case "bus-news":
		var in localDelegateBusNewsInput
		if err := decodeStrictLocalDelegateJSON(rawBody, &in); err != nil {
			return http.StatusBadRequest, nil, fmt.Errorf("invalid delegate bus-news JSON: %w", err)
		}
		if !in.Peek {
			noAutoRetry = true
		}
		upstreamPayload = hubDelegateBusNewsPayload{
			CallerTaskID:    snap.TaskID,
			CallerAttemptID: snap.AttemptID,
			TopicID:         in.TopicID,
			Limit:           in.Limit,
			Peek:            in.Peek,
		}
	case "bus-subscribe":
		var in localDelegateBusSubscribeInput
		if err := decodeStrictLocalDelegateJSON(rawBody, &in); err != nil {
			return http.StatusBadRequest, nil, fmt.Errorf("invalid delegate bus-subscribe JSON: %w", err)
		}
		subAct := strings.ToLower(strings.TrimSpace(in.Action))
		if isReadOnlySessionMode(effectiveMode) && subAct != "list" {
			return http.StatusForbidden, nil, fmt.Errorf("delegate action %q (action=%q) is forbidden in %s mode", action, in.Action, effectiveMode)
		}
		dedupKey := strings.TrimSpace(in.DedupKey)
		if subAct != "" && subAct != "list" {
			isSpoolable = true
			spoolID = "spl_" + ulid.Make().String()
			if subAct == "post_topic" {
				if dedupKey == "" {
					dedupKey = "spool:" + spoolID
				}
				spoolPayloadKey = dedupKey
				spoolTarget = strings.TrimSpace(in.TopicID)
				spoolRowKey = buildBusSpoolDedupKey("bus-subscribe:post_topic", spoolTarget, snap.TaskID, dedupKey)
			} else {
				spoolPayloadKey = "spool:" + spoolID
				spoolTarget = strings.TrimSpace(in.TopicID)
				if spoolTarget == "" {
					spoolTarget = strings.TrimSpace(in.FeedURL)
				}
				spoolRowKey = buildBusSpoolDedupKey("bus-subscribe:"+subAct, spoolTarget, snap.TaskID, spoolID)
			}
		}
		upstreamPayload = hubDelegateBusSubscribePayload{
			CallerTaskID:    snap.TaskID,
			CallerAttemptID: snap.AttemptID,
			Action:          in.Action,
			TopicID:         in.TopicID,
			TopicKind:       in.TopicKind,
			FeedURL:         in.FeedURL,
			PollIntervalSec: in.PollIntervalSec,
			WakeMode:        in.WakeMode,
			WakeFilter:      in.WakeFilter,
			Title:           in.Title,
			Summary:         in.Summary,
			URL:             in.URL,
			Severity:        in.Severity,
			DedupKey:        dedupKey,
		}
	case "bus-schedule":
		var in localDelegateBusScheduleInput
		if err := decodeStrictLocalDelegateJSON(rawBody, &in); err != nil {
			return http.StatusBadRequest, nil, fmt.Errorf("invalid delegate bus-schedule JSON: %w", err)
		}
		subAct := strings.ToLower(strings.TrimSpace(in.Action))
		if isReadOnlySessionMode(effectiveMode) && subAct != "list" {
			return http.StatusForbidden, nil, fmt.Errorf("delegate action %q (action=%q) is forbidden in %s mode", action, in.Action, effectiveMode)
		}
		idemKey := strings.TrimSpace(in.IdempotencyKey)
		if subAct == "create" || subAct == "cancel" {
			isSpoolable = true
			spoolID = "spl_" + ulid.Make().String()
			if subAct == "create" {
				if idemKey == "" {
					idemKey = "spool:" + spoolID
				}
				spoolPayloadKey = idemKey
				tk := strings.TrimSpace(in.TargetKind)
				if tk == "" {
					tk = "direct"
				}
				tid := strings.TrimSpace(in.TargetID)
				if tk == "direct" {
					if tid == "" {
						tid = "task:" + snap.TaskID
					} else {
						tid = normalizeBusSpoolMailboxTarget(tid)
					}
				}
				spoolTarget = tk + ":" + tid
				spoolRowKey = buildBusSpoolDedupKey("bus-schedule:create", spoolTarget, snap.TaskID, idemKey)
			} else {
				spoolPayloadKey = "spool:" + spoolID
				sid := strings.TrimSpace(in.ScheduleID)
				spoolTarget = sid
				keyPart := sid
				if keyPart == "" {
					keyPart = spoolID
				}
				spoolRowKey = buildBusSpoolDedupKey("bus-schedule:cancel", spoolTarget, snap.TaskID, keyPart)
			}
		}
		upstreamPayload = hubDelegateBusSchedulePayload{
			CallerTaskID:    snap.TaskID,
			CallerAttemptID: snap.AttemptID,
			Action:          in.Action,
			ScheduleID:      in.ScheduleID,
			TargetKind:      in.TargetKind,
			TargetID:        in.TargetID,
			RuleKind:        in.RuleKind,
			DelaySec:        in.DelaySec,
			RunAt:           in.RunAt,
			IntervalSec:     in.IntervalSec,
			CronExpr:        in.CronExpr,
			Timezone:        in.Timezone,
			Priority:        in.Priority,
			Title:           in.Title,
			Body:            in.Body,
			Meta:            in.Meta,
			MaxRuns:         in.MaxRuns,
			IdempotencyKey:  idemKey,
		}
	case "bus-hook-check":
		var in localDelegateBusHookCheckInput
		if err := decodeStrictLocalDelegateJSON(rawBody, &in); err != nil {
			return http.StatusBadRequest, nil, fmt.Errorf("invalid delegate bus-hook-check JSON: %w", err)
		}
		upstreamPayload = hubDelegateBusHookCheckPayload{
			CallerTaskID:    snap.TaskID,
			CallerAttemptID: snap.AttemptID,
			Peek:            in.Peek,
		}
	case "context-decision":
		var in protocol.RecordContextDecisionRequest
		if err := decodeStrictLocalDelegateJSON(rawBody, &in); err != nil {
			return http.StatusBadRequest, nil, fmt.Errorf("invalid delegate context-decision JSON: %w", err)
		}
		noAutoRetry = true
		upstreamPayload = map[string]any{
			"taskId":    snap.TaskID,
			"attemptId": snap.AttemptID,
			"decision":  in,
		}
	default:
		return http.StatusNotFound, nil, fmt.Errorf("unknown delegate action %q", action)
	}

	forwarded, err := json.Marshal(upstreamPayload)
	if err != nil {
		return http.StatusInternalServerError, nil, err
	}

	// Category 0: bus-hook-check must remain strict fail-open without multi-second retries.
	if action == "bus-hook-check" {
		status, respBytes, postErr := r.postHubDelegate(ctx, action, forwarded, false, "")
		if postErr != nil {
			return http.StatusBadGateway, nil, fmt.Errorf("forward delegate %s to hub: %w", action, postErr)
		}
		return status, respBytes, nil
	}

	// Category A: bus-say(to="user") falls back to the attempt's local SQLite outbox with
	// a deterministic evt_bussay_* ID so Hub reconnect ingestion deduplicates cleanly.
	if isBusSayToUser {
		status, respBytes, postErr := r.postHubDelegate(ctx, action, forwarded, false, "")
		if !isTransientDelegateHubFailure(status, postErr) {
			return status, respBytes, nil
		}
		if r.outbox != nil {
			sum := sha256.Sum256([]byte(snap.TaskID + "\x00" + snap.AttemptID + "\x00" + busSayUserIdem))
			eventID := "evt_bussay_" + hex.EncodeToString(sum[:12])
			say := upstreamPayload.(hubDelegateBusSayPayload)
			if _, _, oErr := r.outbox.EnqueueIdempotent(
				context.Background(),
				snap.AttemptID,
				attLeaseToken,
				eventID,
				protocol.OutboxFrameEvents,
				map[string]any{
					"eventId":    eventID,
					"kind":       string(protocol.EventACPMessageBatch),
					"visibility": string(protocol.VisibilityRawACP),
					"actorKind":  string(protocol.ActorAgent),
					"actorId":    "agent:" + r.cfg.MachineID,
					"payload":    protocol.SayPayload(busSayUserBody, say.ReplyTo, say.End),
				},
			); oErr == nil {
				r.wakeOutboxPump()
				body, _ := json.Marshal(map[string]any{
					"delivered":           "user",
					"queued_local_outbox": true,
					"event_id":            eventID,
					"idempotency_key":     busSayUserIdem,
				})
				return http.StatusOK, body, nil
			}
		}
		return http.StatusServiceUnavailable, hubUnreachableJSON(), nil
	}

	// Category B: Idempotent outbound bus writes (bus-say non-user, bus-schedule create/cancel,
	// bus-subscribe write actions) do a quick retry and then persist into local bus_spool.
	if isSpoolable {
		backoffs := r.effectiveBusSpoolRetryBackoffs()
		var (
			status    int
			respBytes []byte
			postErr   error
		)
		for attempt := 0; ; attempt++ {
			status, respBytes, postErr = r.postHubDelegate(ctx, action, forwarded, false, "")
			if !isTransientDelegateHubFailure(status, postErr) {
				return status, respBytes, nil
			}
			if attempt >= len(backoffs) {
				break
			}
			if !sleepWithContext(ctx, backoffs[attempt]) {
				break
			}
		}
		if r.outbox != nil {
			stored, sErr := r.outbox.EnqueueBusSpool(context.Background(), BusSpoolItem{
				SpoolID:        spoolID,
				Action:         action,
				Target:         spoolTarget,
				TaskID:         snap.TaskID,
				AttemptID:      snap.AttemptID,
				IdempotencyKey: spoolRowKey,
				PayloadJSON:    string(forwarded),
			})
			if sErr == nil {
				r.wakeBusSpoolDrain()
				body, _ := json.Marshal(map[string]any{
					"queued_local_spool": true,
					"spool_id":           stored.SpoolID,
					"idempotency_key":    spoolPayloadKey,
				})
				return http.StatusOK, body, nil
			}
		}
		return http.StatusServiceUnavailable, hubUnreachableJSON(), nil
	}

	// Stateful-consuming reads (bus-read, bus-news with peek=false) MUST NOT be auto-retried
	// after dispatch because the first request may have already marked messages read or advanced cursors.
	if noAutoRetry {
		status, respBytes, postErr := r.postHubDelegate(ctx, action, forwarded, false, delegateIdempKey)
		if isTransientDelegateHubFailure(status, postErr) {
			return http.StatusServiceUnavailable, hubUnreachableJSON(), nil
		}
		return status, respBytes, nil
	}

	// Category C: Side-effect-free reads and idempotent/keyed ops (list, read, board-read,
	// send(list_queue/withdraw/replace/keyed send), board-post, spawn, cancel, bus-news(peek=true))
	// retry up to 3 times with short backoff (~2.1s total) and then return 503 ERR_HUB_UNREACHABLE.
	backoffs := r.effectiveDelegateRetryBackoffs()
	for attempt := 0; ; attempt++ {
		status, respBytes, postErr := r.postHubDelegate(ctx, action, forwarded, false, delegateIdempKey)
		if !isTransientDelegateHubFailure(status, postErr) {
			return status, respBytes, nil
		}
		if attempt >= len(backoffs) {
			return http.StatusServiceUnavailable, hubUnreachableJSON(), nil
		}
		if !sleepWithContext(ctx, backoffs[attempt]) {
			return http.StatusServiceUnavailable, hubUnreachableJSON(), nil
		}
	}
}

func normalizeBusSpoolMailboxTarget(raw string) string {
	t := strings.TrimSpace(raw)
	if strings.HasPrefix(t, "tsk_") {
		return "task:" + t
	}
	return t
}

func buildBusSpoolDedupKey(action, target, taskID, callerKey string) string {
	raw, _ := json.Marshal([]string{
		strings.TrimSpace(action),
		strings.TrimSpace(target),
		strings.TrimSpace(taskID),
		strings.TrimSpace(callerKey),
	})
	return string(raw)
}

func (r *Runner) postHubDelegate(ctx context.Context, action string, forwarded []byte, isSpoolReplay bool, idempotencyKey string) (int, []byte, error) {
	baseURL := strings.TrimRight(r.currentHubHTTPURL(), "/")
	if baseURL == "" {
		return http.StatusServiceUnavailable, nil, errors.New("hub HTTP URL is not configured on runner")
	}
	targetURL := baseURL + "/api/runner/delegate/" + action
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(forwarded))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Orbit-Machine-Id", r.cfg.MachineID)
	if isSpoolReplay {
		req.Header.Set("X-Orbit-Spool-Replay", "1")
	}
	if idem := strings.TrimSpace(idempotencyKey); idem != "" {
		req.Header.Set("Idempotency-Key", idem)
	}
	if tok := strings.TrimSpace(r.cfg.BearerToken); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := r.httpClient.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return 0, nil, err
	}
	return resp.StatusCode, respBytes, nil
}

func isTransientDelegateHubFailure(status int, err error) bool {
	if err != nil {
		return true
	}
	return status == http.StatusBadGateway || status == http.StatusServiceUnavailable || status == http.StatusGatewayTimeout
}

func hubUnreachableJSON() []byte {
	return []byte(`{"code":"ERR_HUB_UNREACHABLE","hub_unreachable":true,"retryable":true,"error":"hub temporarily unreachable; wait for hub reconnection"}`)
}

func (r *Runner) effectiveDelegateRetryBackoffs() []time.Duration {
	if r.delegateRetryBackoffs != nil {
		return r.delegateRetryBackoffs
	}
	return []time.Duration{300 * time.Millisecond, 600 * time.Millisecond, 1200 * time.Millisecond}
}

func (r *Runner) effectiveBusSpoolRetryBackoffs() []time.Duration {
	if r.busSpoolRetryBackoffs != nil {
		return r.busSpoolRetryBackoffs
	}
	return []time.Duration{150 * time.Millisecond}
}

func sleepWithContext(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func (r *Runner) wakeBusSpoolDrain() {
	if r.busSpoolWakeCh == nil {
		return
	}
	select {
	case r.busSpoolWakeCh <- struct{}{}:
	default:
	}
}

// DrainBusSpoolOnce replays spooled outbound bus writes to Hub in strict FIFO order.
// 2xx deletes the row; deterministic 4xx (except 408/429) logs and deletes the row so
// permanently invalid/deleted/archived targets never block FIFO; transient network/5xx/408/429
// records the attempt error and stops the pass for subsequent retry.
func (r *Runner) DrainBusSpoolOnce(ctx context.Context) error {
	if r.outbox == nil || strings.TrimSpace(r.currentHubHTTPURL()) == "" {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	r.busSpoolMu.Lock()
	defer r.busSpoolMu.Unlock()

	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		items, err := r.outbox.ListBusSpool(ctx, 100)
		if err != nil {
			return err
		}
		if len(items) == 0 {
			return nil
		}
		for _, item := range items {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			callCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
			status, respBytes, postErr := r.postHubDelegate(callCtx, item.Action, []byte(item.PayloadJSON), true, "")
			cancel()

			if postErr != nil {
				_ = r.outbox.RecordBusSpoolAttemptError(ctx, item.SpoolID, postErr.Error())
				return postErr
			}
			if status >= 200 && status < 300 {
				if err := r.outbox.DeleteBusSpool(ctx, item.SpoolID); err != nil {
					return err
				}
				continue
			}
			if status == http.StatusRequestTimeout || status == http.StatusTooManyRequests || status >= 500 {
				msg := strings.TrimSpace(string(respBytes))
				if msg == "" {
					msg = fmt.Sprintf("http %d", status)
				}
				_ = r.outbox.RecordBusSpoolAttemptError(ctx, item.SpoolID, fmt.Sprintf("http %d: %s", status, msg))
				return fmt.Errorf("hub transient status %d", status)
			}
			// Deterministic 4xx (e.g. 400/403/404/409): drop so a permanently invalid or archived target never blocks FIFO.
			log.Printf("runner bus_spool: dropping deterministic http %d for spool_id=%s action=%s task=%s: %s",
				status, item.SpoolID, item.Action, item.TaskID, strings.TrimSpace(string(respBytes)))
			if err := r.outbox.DeleteBusSpool(ctx, item.SpoolID); err != nil {
				return err
			}
		}
		if len(items) < 100 {
			return nil
		}
	}
}

// handleTokenlessBusHookCheck serves read-only PostToolUse unread probes spawned inside
// agent subprocesses that inherit ORBIT_RUNNER_SOCK but not MCP-scoped ORBIT_DELEGATE_TOKEN.
// Matches a unique active attempt by worktree CWD (longest prefix, rejecting ambiguity) or taskId.
// Fails open with empty should_remind=false when no unique active attempt matches.
func (r *Runner) handleTokenlessBusHookCheck(ctx context.Context, rawBody []byte) (int, []byte, error) {
	var in localDelegateBusHookCheckInput
	if err := decodeStrictLocalDelegateJSON(rawBody, &in); err != nil {
		return http.StatusBadRequest, nil, fmt.Errorf("invalid delegate bus-hook-check JSON: %w", err)
	}
	emptyResp := []byte(`{"should_remind":false,"unread_count":0}`)

	if strings.TrimSpace(r.currentHubHTTPURL()) == "" {
		return http.StatusOK, emptyResp, nil
	}
	taskID, attemptID, ok := r.findUniqueActiveAttemptForHookCheck(in.CWD, in.TaskID)
	if !ok {
		return http.StatusOK, emptyResp, nil
	}
	forwarded, err := json.Marshal(hubDelegateBusHookCheckPayload{
		CallerTaskID:    taskID,
		CallerAttemptID: attemptID,
		Peek:            in.Peek,
	})
	if err != nil {
		return http.StatusInternalServerError, nil, err
	}
	targetURL := strings.TrimRight(r.currentHubHTTPURL(), "/") + "/api/runner/delegate/bus-hook-check"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(forwarded))
	if err != nil {
		return http.StatusInternalServerError, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Orbit-Machine-Id", r.cfg.MachineID)
	if tok := strings.TrimSpace(r.cfg.BearerToken); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := r.httpClient.Do(req)
	if err != nil {
		return http.StatusBadGateway, nil, fmt.Errorf("forward tokenless bus-hook-check to hub: %w", err)
	}
	defer resp.Body.Close()
	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return http.StatusBadGateway, nil, fmt.Errorf("read hub bus-hook-check response: %w", err)
	}
	return resp.StatusCode, respBytes, nil
}

func (r *Runner) findUniqueActiveAttemptForHookCheck(rawCWD, rawTaskID string) (taskID, attemptID string, ok bool) {
	type activeInfo struct {
		taskID    string
		attemptID string
		wt        string
	}
	r.mu.Lock()
	var active []activeInfo
	for _, a := range r.attempts {
		a.mu.Lock()
		isActive := !a.finalized && slices.Contains(protocol.ActiveAttemptStates, a.state)
		wt := a.worktreePath
		tid := a.dispatch.TaskID
		aid := a.dispatch.AttemptID
		a.mu.Unlock()
		if !isActive || tid == "" || aid == "" {
			continue
		}
		active = append(active, activeInfo{taskID: tid, attemptID: aid, wt: wt})
	}
	r.mu.Unlock()

	if len(active) == 0 {
		return "", "", false
	}

	reqTaskID := strings.TrimSpace(rawTaskID)
	if reqTaskID != "" {
		var matched *activeInfo
		for i := range active {
			if active[i].taskID == reqTaskID {
				if matched != nil {
					return "", "", false // ambiguous
				}
				matched = &active[i]
			}
		}
		if matched != nil {
			return matched.taskID, matched.attemptID, true
		}
	}

	cwd := strings.TrimSpace(rawCWD)
	if cwd == "" {
		return "", "", false
	}
	if realCWD, err := filepath.EvalSymlinks(cwd); err == nil {
		cwd = realCWD
	}
	cwd = filepath.Clean(cwd)

	var best *activeInfo
	bestLen := -1
	ambiguous := false
	for i := range active {
		wt := strings.TrimSpace(active[i].wt)
		if wt == "" {
			continue
		}
		if realWT, err := filepath.EvalSymlinks(wt); err == nil {
			wt = realWT
		}
		wt = filepath.Clean(wt)
		if cwd == wt || strings.HasPrefix(cwd, wt+string(filepath.Separator)) {
			if len(wt) > bestLen {
				best = &active[i]
				bestLen = len(wt)
				ambiguous = false
			} else if len(wt) == bestLen {
				ambiguous = true
			}
		}
	}
	if best == nil || ambiguous {
		return "", "", false
	}
	return best.taskID, best.attemptID, true
}

func (r *Runner) armSwarmIdleTimer(att *attemptContext, slot *sessionSlot) {
	att.mu.Lock()
	defer att.mu.Unlock()
	if att.finalized || att.state != protocol.AttemptSwarmMonitoring {
		return
	}
	if att.swarmIdleTimer != nil {
		att.swarmIdleTimer.Stop()
	}
	timeout := att.swarmIdleTimeout
	att.swarmIdleTimer = time.AfterFunc(timeout, func() {
		r.onSwarmIdleTimeout(att, slot)
	})
}

func (r *Runner) resetSwarmIdleTimerIfMonitoring(att *attemptContext) {
	att.mu.Lock()
	if att.finalized || att.state != protocol.AttemptSwarmMonitoring || att.swarmIdleTimer == nil {
		att.mu.Unlock()
		return
	}
	att.swarmIdleTimer.Reset(att.swarmIdleTimeout)
	att.mu.Unlock()
}

func (r *Runner) onSwarmIdleTimeout(att *attemptContext, slot *sessionSlot) {
	att.mu.Lock()
	if att.finalized || att.state != protocol.AttemptSwarmMonitoring {
		att.mu.Unlock()
		return
	}
	sid := att.providerSessionID
	att.mu.Unlock()

	// Lock & close the session so future attempts NEVER silently reuse a timed-out swarm session and no worker leaks (S1)!
	r.isolateAndCloseSession(slot, sid)

	r.coalescer.FlushAttempt(att.dispatch.AttemptID)
	r.finalizeAttemptDurable(att, protocol.AttemptNeedsVerification, map[string]any{
		"state":            string(protocol.AttemptNeedsVerification),
		"completionSource": string(protocol.CompletionQuietTimeout),
		"sessionLocked":    true,
		"errorCode":        "SWARM_IDLE_TIMEOUT",
		"errorDetail":      "Swarm 静默超时未收到显式 h8o deliver --final，已保留全部尾帧并锁定旧会话，请人工核对时间线",
	})
}

// HandleCancel cancels an active attempt (including swarm_monitoring) via ACP session/cancel.
// B2: Waits briefly for in-flight Prompt() exit and isolates/closes old SID if prompt or swarm workers remain active.
// B10: Durably records cancelled attemptId (memory + Outbox SQLite) even when HandleCancel arrives before HandleDispatch!
func (r *Runner) HandleCancel(frame protocol.AttemptCancelFrame) {
	if frame.AttemptID != "" {
		_ = r.outbox.RecordCancelledAttempt(context.Background(), frame.AttemptID, frame.LeaseToken)
	}
	r.mu.Lock()
	if frame.AttemptID != "" {
		r.cancelledAttempts[frame.AttemptID] = true
	}
	att, ok := r.attempts[frame.AttemptID]
	r.mu.Unlock()
	if !ok {
		if frame.AttemptID != "" && frame.LeaseToken != "" {
			if hasCur, err := r.outbox.HasCursor(r.runCtx, frame.AttemptID); err == nil && !hasCur {
				_, _ = r.enqueueOutbox(context.Background(), frame.AttemptID, frame.LeaseToken, protocol.OutboxFrameState, map[string]any{
					"state":       string(protocol.AttemptCancelled),
					"errorCode":   "CANCELLED",
					"errorDetail": "attempt never accepted by runner",
				})
			}
		}
		return
	}

	att.mu.Lock()
	if att.finalized {
		att.mu.Unlock()
		return
	}
	if frame.LeaseToken != "" && att.dispatch.LeaseToken != frame.LeaseToken {
		att.mu.Unlock()
		return
	}
	sid := att.providerSessionID
	slot := att.slot
	pinnedDrv := att.driver
	cancelFn := att.cancelFn
	hasInFlight := att.inFlightPrompts > 0 || !att.promptReturned
	if att.swarmIdleTimer != nil {
		att.swarmIdleTimer.Stop()
	}
	// Cancel any waiting approval channels
	for id, h := range att.pendingApprovals {
		close(h.ch)
		delete(att.pendingApprovals, id)
	}
	att.mu.Unlock()

	if sid != "" {
		drv := pinnedDrv
		if drv == nil && slot != nil {
			slot.mu.Lock()
			drv = slot.driver
			slot.mu.Unlock()
		}
		if drv == nil {
			drv, _ = r.driverForSession(att.dispatch.Adapter, sid)
		}
		if drv != nil {
			cctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			_ = drv.Cancel(cctx, sid)
			cancel()
		}
	}
	if cancelFn != nil {
		cancelFn()
	}

	// B2: Wait briefly for an in-flight Prompt() to wind down cleanly before releasing session ownership.
	if sid != "" && hasInFlight {
		select {
		case <-att.promptDoneCh:
		case <-time.After(1500 * time.Millisecond):
		}
	}

	att.mu.Lock()
	stillRunning := sid != "" && (att.inFlightPrompts > 0 || !att.promptReturned)
	att.mu.Unlock()

	sessionLocked := false
	if stillRunning || att.tracker.HasActiveWorkers() {
		// Old prompt hasn't returned or swarm workers are still active -> isolate & close old SID!
		r.isolateAndCloseSession(slot, sid)
		sessionLocked = true
	}

	r.coalescer.FlushAttempt(att.dispatch.AttemptID)
	r.finalizeAttemptDurable(att, protocol.AttemptCancelled, map[string]any{
		"state":         string(protocol.AttemptCancelled),
		"sessionLocked": sessionLocked,
		"errorCode":     "CANCELLED",
		"errorDetail":   "cancelled by hub",
	})
}

// HandleLocalDeliver handles `orbit deliver --summary "..." [--final] [--resume] [--delivery-id ...]` over ORBIT_RUNNER_SOCK.
// B2: Never tears down sessionOwner while Prompt() is still in-flight; defers --final until Prompt() returns,
// and isolates old SID if --final occurs with active swarm workers.
// B12: Stages and uploads pkg.Blobs to Hub /api/blobs/:sha256 before emitting delivery_published.
// B13: Reuses existing PendingDelivery on --resume/--delivery-id retry without re-committing, and emits
// delivery_published (+ optional terminal state) + emitted=1 atomically inside one local SQLite tx.
func (r *Runner) HandleLocalDeliver(ctx context.Context, req LocalDeliverRequest) (LocalDeliverResponse, error) {
	r.deliverMu.Lock()
	defer r.deliverMu.Unlock()

	var resp LocalDeliverResponse
	att, err := r.findAttemptForLocalDeliver(ctx, req)
	if err != nil {
		return resp, err
	}

	att.mu.Lock()
	dispatch := att.dispatch
	worktreePath := att.worktreePath
	baseSHA := att.baseSHA
	sid := att.providerSessionID
	slot := att.slot
	att.mu.Unlock()

	summary := strings.TrimSpace(req.Summary)
	if summary == "" {
		summary = "Agent delivery"
	}

	att.mu.Lock()
	attAlreadyFinalized := att.finalized
	att.mu.Unlock()

	if protocol.IsVirtualProjectID(dispatch.ProjectID) || dispatch.MirrorBarePath == "" {
		if attAlreadyFinalized || r.checkAndMarkLeaseLost(att) {
			return resp, fmt.Errorf("attempt %s lease expired or already finalized; refusing new delivery", dispatch.AttemptID)
		}
		dlvID := strings.TrimSpace(req.DeliveryID)
		if dlvID == "" {
			dlvID = "dlv_" + ulid.Make().String()
		}
		r.coalescer.FlushAttempt(dispatch.AttemptID)
		if _, err := r.enqueueOutbox(ctx, dispatch.AttemptID, dispatch.LeaseToken, protocol.OutboxFrameEvents, map[string]any{
			"kind":       string(protocol.EventDeliveryPublished),
			"visibility": string(protocol.VisibilityTimeline),
			"actorKind":  string(protocol.ActorAgent),
			"actorId":    dispatch.Adapter,
			"payload": map[string]any{
				"deliveryId": dlvID,
				"summary":    summary,
				"final":      req.Final,
			},
		}); err != nil {
			return resp, fmt.Errorf("enqueue scratch delivery event: %w", err)
		}

		activeWorkers := att.tracker.ActiveWorkerCount()
		att.mu.Lock()
		att.hasDelivery = true
		noInFlightPrompt := att.promptReturned && att.inFlightPrompts == 0
		if !noInFlightPrompt && req.Final {
			att.finalRequested = true
			att.explicitFinalDeliveryID = dlvID
		}
		att.mu.Unlock()

		finalized := false
		if noInFlightPrompt && (req.Final || activeWorkers == 0) {
			sessionLocked := false
			if activeWorkers > 0 {
				r.isolateAndCloseSession(slot, sid)
				sessionLocked = true
			}
			_, _, rejCount, nonZeroCount := att.tracker.Stats()
			unresRej, unresNonZero := att.tracker.UnresolvedCounts()
			if err := r.finalizeAttempt(att, protocol.AttemptSucceeded, map[string]any{
				"state":                       string(protocol.AttemptSucceeded),
				"stopReason":                  string(acp.StopReasonEndTurn),
				"completionSource":            string(protocol.CompletionExplicitDeliver),
				"deliveryId":                  dlvID,
				"sessionLocked":               sessionLocked,
				"rejectedToolCount":           rejCount,
				"nonZeroExitCount":            nonZeroCount,
				"unresolvedRejectedToolCount": unresRej,
				"unresolvedNonZeroExitCount":  unresNonZero,
			}); err != nil {
				return resp, fmt.Errorf("finalize scratch attempt: %w", err)
			}
			finalized = true
		}

		return LocalDeliverResponse{
			DeliveryID:  dlvID,
			AttemptID:   dispatch.AttemptID,
			TaskID:      dispatch.TaskID,
			ProjectID:   dispatch.ProjectID,
			BaseSHA:     baseSHA,
			HeadSHA:     "scratch",
			Finalized:   finalized,
			ActiveSwarm: activeWorkers,
		}, nil
	}

	// B13: Reuse previously saved PendingDelivery on --resume / matching --delivery-id without re-committing!
	var pd PendingDelivery
	reusedPending := false
	reqDlvID := strings.TrimSpace(req.DeliveryID)
	if reqDlvID != "" {
		if existing, found, err := r.outbox.GetPendingDelivery(ctx, reqDlvID); err != nil {
			return resp, fmt.Errorf("lookup pending delivery %s: %w", reqDlvID, err)
		} else if found {
			if existing.AttemptID != dispatch.AttemptID {
				return resp, fmt.Errorf("delivery %s belongs to attempt %s, not %s", reqDlvID, existing.AttemptID, dispatch.AttemptID)
			}
			pd = existing
			reusedPending = true
			if req.Final && !pd.IsFinal {
				pd.IsFinal = true
				_ = r.outbox.UpdatePendingDeliveryFinal(ctx, pd.DeliveryID, true)
			}
		}
	} else if req.Resume {
		list, err := r.outbox.ListUnemittedDeliveries(ctx)
		if err != nil {
			return resp, fmt.Errorf("list unemitted deliveries: %w", err)
		}
		for i := len(list) - 1; i >= 0; i-- {
			if list[i].AttemptID == dispatch.AttemptID {
				pd = list[i]
				reusedPending = true
				if req.Final && !pd.IsFinal {
					pd.IsFinal = true
					_ = r.outbox.UpdatePendingDeliveryFinal(ctx, pd.DeliveryID, true)
				}
				break
			}
		}
		if !reusedPending {
			return resp, fmt.Errorf("no pending unemitted delivery found to resume for attempt %s", dispatch.AttemptID)
		}
	}

	if !reusedPending {
		if attAlreadyFinalized || r.checkAndMarkLeaseLost(att) {
			return resp, fmt.Errorf("attempt %s lease expired or already finalized; refusing new checkpoint delivery", dispatch.AttemptID)
		}
		dlvID := reqDlvID
		if dlvID == "" {
			dlvID = "dlv_" + ulid.Make().String()
		}
		pkg, err := gitops.PackageCheckpoint(ctx, gitops.PackageOptions{
			RepoDir:       worktreePath,
			DeliveryID:    dlvID,
			TaskID:        dispatch.TaskID,
			AttemptID:     dispatch.AttemptID,
			ReviewBaseSHA: baseSHA,
			Attachments:   req.Attachments,
		})
		if err != nil {
			return resp, fmt.Errorf("package checkpoint: %w", err)
		}
		stagedBlobs, err := r.stagePackagedBlobs(pkg.Blobs)
		if err != nil {
			return resp, fmt.Errorf("stage delivery attachments: %w", err)
		}
		pd = PendingDelivery{
			DeliveryID:     dlvID,
			AttemptID:      dispatch.AttemptID,
			LeaseToken:     dispatch.LeaseToken,
			TaskID:         dispatch.TaskID,
			ProjectID:      dispatch.ProjectID,
			RepoRoot:       pkg.RepoRoot,
			MirrorBarePath: dispatch.MirrorBarePath,
			ReviewBaseSHA:  pkg.ReviewBaseSHA,
			HeadSHA:        pkg.HeadSHA,
			Summary:        summary,
			Manifest:       pkg.Manifest,
			StagedBlobs:    stagedBlobs,
			IsFinal:        req.Final,
		}
		if err := r.outbox.SavePendingDelivery(ctx, pd); err != nil {
			return resp, fmt.Errorf("save pending delivery: %w", err)
		}
	}

	resp = LocalDeliverResponse{
		DeliveryID:   pd.DeliveryID,
		AttemptID:    dispatch.AttemptID,
		TaskID:       dispatch.TaskID,
		ProjectID:    dispatch.ProjectID,
		BaseSHA:      pd.ReviewBaseSHA,
		HeadSHA:      pd.HeadSHA,
		FilesChanged: pd.Manifest.FilesChanged,
		Insertions:   pd.Manifest.Insertions,
		Deletions:    pd.Manifest.Deletions,
	}

	// B12: Upload all packaged blobs to Hub /api/blobs/:sha256 BEFORE emitting delivery_published!
	if err := r.uploadStagedBlobs(ctx, pd.StagedBlobs); err != nil {
		return resp, fmt.Errorf("upload delivery blobs (saved locally as %s for retry): %w", pd.DeliveryID, err)
	}

	// Push delivery ref to bare mirror (local mirror or Hub git bundle endpoint for remote_ws)
	if !pd.Pushed {
		if err := r.pushDeliveryRefOrBundle(ctx, pd.ProjectID, pd.RepoRoot, pd.MirrorBarePath, pd.DeliveryID, pd.HeadSHA); err != nil {
			return resp, fmt.Errorf("push delivery ref (saved locally as %s for retry): %w", pd.DeliveryID, err)
		}
		if err := r.outbox.MarkDeliveryPushed(ctx, pd.DeliveryID); err != nil {
			return resp, fmt.Errorf("mark delivery pushed: %w", err)
		}
		pd.Pushed = true
	}

	// Flush any buffered chunks before publishing delivery
	r.coalescer.FlushAttempt(dispatch.AttemptID)

	activeWorkers := att.tracker.ActiveWorkerCount()
	snap := r.snapshotHubClockSync()
	nowCheck := time.Now()
	att.mu.Lock()
	noInFlightPrompt := att.promptReturned && att.promptAdjudicatedClean && att.inFlightPrompts == 0
	leaseLost := att.checkAndMarkLeaseLostWithSyncLocked(snap, nowCheck)
	shouldFinalizeNow := noInFlightPrompt && !att.finalized && !att.finalizing && !leaseLost && (req.Final || pd.IsFinal || activeWorkers == 0)
	if shouldFinalizeNow {
		att.finalizing = true
	}
	att.mu.Unlock()

	dlvPayload := map[string]any{
		"deliveryId": pd.DeliveryID,
		"baseSha":    pd.ReviewBaseSHA,
		"headSha":    pd.HeadSHA,
		"gitRef":     "refs/orbit/deliveries/" + pd.DeliveryID,
		"summary":    pd.Summary,
		"manifest":   pd.Manifest,
	}

	var finalPayload map[string]any
	sessionLocked := false
	if shouldFinalizeNow {
		att.ackPendingWG.Wait()
		if activeWorkers > 0 {
			// B2: --final while swarm workers are still active -> isolate & close old SID before releasing!
			r.isolateAndCloseSessionIfOwnedByAttempt(dispatch.AttemptID, slot, sid)
			sessionLocked = true
		}
		_, _, rejCount, nonZeroCount := att.tracker.Stats()
		unresRej, unresNonZero := att.tracker.UnresolvedCounts()
		finalPayload = map[string]any{
			"state":                       string(protocol.AttemptSucceeded),
			"stopReason":                  string(acp.StopReasonEndTurn),
			"completionSource":            string(protocol.CompletionExplicitDeliver),
			"deliveryId":                  pd.DeliveryID,
			"sessionLocked":               sessionLocked,
			"rejectedToolCount":           rejCount,
			"nonZeroExitCount":            nonZeroCount,
			"unresolvedRejectedToolCount": unresRej,
			"unresolvedNonZeroExitCount":  unresNonZero,
		}
	}

	// B13 & B19: Atomically persist delivery_published (+ final state if finalizing now) + emitted=1 in ONE SQLite tx!
	if !pd.Emitted {
		emitted, err := r.outbox.EmitPendingDeliveryAtomically(
			context.Background(),
			pd.DeliveryID,
			dispatch.AttemptID,
			dispatch.LeaseToken,
			"evt_"+ulid.Make().String(),
			dlvPayload,
			shouldFinalizeNow,
			"evt_"+ulid.Make().String(),
			finalPayload,
		)
		if err != nil {
			if shouldFinalizeNow {
				att.mu.Lock()
				att.finalizing = false
				att.mu.Unlock()
			}
			return resp, fmt.Errorf("emit delivery atomically: %w", err)
		}
		if !emitted && shouldFinalizeNow {
			att.mu.Lock()
			att.finalizing = false
			att.mu.Unlock()
			shouldFinalizeNow = false
		}
		if emitted {
			r.wakeOutboxPump()
		}
	} else if shouldFinalizeNow {
		r.coalescer.FlushAttempt(dispatch.AttemptID)
		if _, err := r.enqueueOutbox(context.Background(), dispatch.AttemptID, dispatch.LeaseToken, protocol.OutboxFrameState, finalPayload); err != nil {
			att.mu.Lock()
			att.finalizing = false
			att.mu.Unlock()
			return resp, fmt.Errorf("finalize attempt: %w", err)
		}
	}

	finalized := false
	if shouldFinalizeNow {
		// Atomic transaction already persisted terminal state -> now safely finalize in-memory state & release resources!
		r.completeInMemoryFinalize(att, protocol.AttemptSucceeded)
		finalized = true
	} else {
		deliveredFP, _ := commitTreeHash(ctx, pd.RepoRoot, pd.HeadSHA)
		att.mu.Lock()
		att.hasDelivery = true
		if deliveredFP != "" {
			att.lastDeliveredFingerprint = deliveredFP
		}
		if !noInFlightPrompt && (req.Final || pd.IsFinal) {
			att.finalRequested = true
			att.explicitFinalDeliveryID = pd.DeliveryID
		}
		att.mu.Unlock()
	}

	resp = LocalDeliverResponse{
		DeliveryID:   pd.DeliveryID,
		AttemptID:    dispatch.AttemptID,
		TaskID:       dispatch.TaskID,
		ProjectID:    dispatch.ProjectID,
		BaseSHA:      pd.ReviewBaseSHA,
		HeadSHA:      pd.HeadSHA,
		Finalized:    finalized,
		ActiveSwarm:  activeWorkers,
		FilesChanged: pd.Manifest.FilesChanged,
		Insertions:   pd.Manifest.Insertions,
		Deletions:    pd.Manifest.Deletions,
	}
	return resp, nil
}

// worktreeHasChanges reports whether an isolated Git worktree has uncommitted edits, untracked files
// (even when status.showUntrackedFiles=no is set), or commits ahead of baseSHA.
// Any git error is returned (never silently treated as clean).
func worktreeHasChanges(ctx context.Context, worktreePath, baseSHA string) (bool, error) {
	if strings.TrimSpace(worktreePath) == "" {
		return false, nil
	}
	if strings.TrimSpace(baseSHA) != "" {
		curTree, err := worktreeTreeHash(ctx, worktreePath)
		if err != nil {
			return false, err
		}
		baseTree, err := commitTreeHash(ctx, worktreePath, baseSHA)
		if err != nil {
			return false, err
		}
		if curTree != baseTree {
			return true, nil
		}
		head, err := runGitCmdTrim(ctx, worktreePath, "rev-parse", "--verify", "HEAD^{commit}")
		if err != nil {
			return false, err
		}
		if head != "" && head != strings.TrimSpace(baseSHA) {
			return true, nil
		}
		return false, nil
	}
	status, err := runGitCmdTrim(ctx, worktreePath, "status", "--porcelain", "--untracked-files=all")
	if err != nil {
		return false, err
	}
	return status != "", nil
}

// autoDeliverWorktree automatically packages, uploads, pushes, and emits a checkpoint delivery
// for an isolated Git worktree turn when files changed (either with no manual deliver or after a mid-turn deliver).
// Returns (deliveryID, pendingRetry, finalizedAtomically, err):
// - When pendingRetry is true, the checkpoint has been saved durably in pending_deliveries with its target terminalState.
// - When finalizedAtomically is true, BOTH delivery_published AND the terminal state frame were written in ONE atomic outbox tx.
func (r *Runner) autoDeliverWorktree(
	ctx context.Context,
	att *attemptContext,
	slot *sessionSlot,
	sid acp.SessionId,
	hasMidDelivery bool,
	termState protocol.AttemptState,
	termErrCode, termErrDetail string,
	finalPayload map[string]any,
) (string, bool, bool, error) {
	r.deliverMu.Lock()
	defer r.deliverMu.Unlock()

	att.mu.Lock()
	dispatch := att.dispatch
	worktreePath := att.worktreePath
	baseSHA := att.baseSHA
	att.mu.Unlock()

	dlvID := "dlv_" + ulid.Make().String()
	pkg, err := gitops.PackageCheckpoint(ctx, gitops.PackageOptions{
		RepoDir:       worktreePath,
		DeliveryID:    dlvID,
		TaskID:        dispatch.TaskID,
		AttemptID:     dispatch.AttemptID,
		ReviewBaseSHA: baseSHA,
	})
	if err != nil {
		return "", false, false, fmt.Errorf("package checkpoint: %w", err)
	}
	// When no mid-turn delivery occurred and working tree matches baseSHA with zero diff, skip publishing.
	// When a mid-turn delivery ALREADY occurred and the working tree was later reverted back to baseSHA,
	// we MUST still publish this final empty-diff snapshot so latest_delivery_id reflects the clean final state!
	if !hasMidDelivery && pkg.Manifest.FilesChanged == 0 && len(pkg.Manifest.Blobs) == 0 && len(pkg.Manifest.RyugiArtifacts) == 0 && pkg.HeadSHA == pkg.ReviewBaseSHA {
		return "", false, false, nil
	}

	stagedBlobs, err := r.stagePackagedBlobs(pkg.Blobs)
	if err != nil {
		return "", false, false, fmt.Errorf("stage delivery attachments: %w", err)
	}
	summary := fmt.Sprintf("自动保存变更（%d 个文件）", pkg.Manifest.FilesChanged)
	if pkg.Manifest.FilesChanged == 0 {
		if hasMidDelivery && pkg.HeadSHA == pkg.ReviewBaseSHA {
			summary = "自动保存工作树最终状态（已恢复基线）"
		} else {
			summary = "自动保存工作树变更"
		}
	}
	if termState == "" {
		termState = protocol.AttemptSucceeded
	}
	pd := PendingDelivery{
		DeliveryID:          dlvID,
		AttemptID:           dispatch.AttemptID,
		LeaseToken:          dispatch.LeaseToken,
		TaskID:              dispatch.TaskID,
		ProjectID:           dispatch.ProjectID,
		RepoRoot:            pkg.RepoRoot,
		MirrorBarePath:      dispatch.MirrorBarePath,
		ReviewBaseSHA:       pkg.ReviewBaseSHA,
		HeadSHA:             pkg.HeadSHA,
		Summary:             summary,
		Manifest:            pkg.Manifest,
		StagedBlobs:         stagedBlobs,
		IsFinal:             true,
		TerminalState:       termState,
		TerminalErrorCode:   termErrCode,
		TerminalErrorDetail: termErrDetail,
	}
	if err := r.outbox.SavePendingDelivery(ctx, pd); err != nil {
		return "", false, false, fmt.Errorf("save pending delivery: %w", err)
	}
	if err := r.uploadStagedBlobs(ctx, pd.StagedBlobs); err != nil {
		if isPermanentBundleErr(err) {
			_ = r.outbox.MarkDeliveryEmitted(ctx, pd.DeliveryID)
			return "", false, false, fmt.Errorf("upload delivery blobs: %w", err)
		}
		return pd.DeliveryID, true, false, nil
	}
	if err := r.pushDeliveryRefOrBundle(ctx, pd.ProjectID, pd.RepoRoot, pd.MirrorBarePath, pd.DeliveryID, pd.HeadSHA); err != nil {
		if isPermanentBundleErr(err) || !isHubBundleMirror(pd.MirrorBarePath) {
			_ = r.outbox.MarkDeliveryEmitted(ctx, pd.DeliveryID)
			return "", false, false, fmt.Errorf("push delivery ref: %w", err)
		}
		return pd.DeliveryID, true, false, nil
	}
	if err := r.outbox.MarkDeliveryPushed(ctx, pd.DeliveryID); err != nil {
		return "", false, false, fmt.Errorf("mark delivery pushed: %w", err)
	}

	dlvPayload := map[string]any{
		"deliveryId": pd.DeliveryID,
		"baseSha":    pd.ReviewBaseSHA,
		"headSha":    pd.HeadSHA,
		"gitRef":     "refs/orbit/deliveries/" + pd.DeliveryID,
		"summary":    pd.Summary,
		"manifest":   pd.Manifest,
	}

	if termState == protocol.AttemptNeedsVerification {
		r.isolateAndCloseSession(slot, sid)
	}
	if finalPayload == nil {
		finalPayload = map[string]any{
			"state": string(termState),
		}
	}
	finalPayload["deliveryId"] = pd.DeliveryID

	emitted, err := r.outbox.EmitPendingDeliveryAtomically(
		context.Background(),
		pd.DeliveryID,
		dispatch.AttemptID,
		dispatch.LeaseToken,
		"evt_"+ulid.Make().String(),
		dlvPayload,
		true,
		"evt_"+ulid.Make().String(),
		finalPayload,
	)
	if err != nil {
		return "", false, false, fmt.Errorf("emit delivery atomically: %w", err)
	}
	if emitted {
		r.wakeOutboxPump()
	}
	deliveredFP, _ := commitTreeHash(ctx, pd.RepoRoot, pd.HeadSHA)
	att.mu.Lock()
	att.hasDelivery = true
	if deliveredFP != "" {
		att.lastDeliveredFingerprint = deliveredFP
	}
	att.mu.Unlock()
	r.completeInMemoryFinalize(att, termState)
	return pd.DeliveryID, false, true, nil
}

func (r *Runner) stagePackagedBlobs(blobs []gitops.PackagedBlob) ([]gitops.PackagedBlob, error) {
	if len(blobs) == 0 {
		return nil, nil
	}
	stageDir := filepath.Join(r.cfg.DataDir, "runner-staged-blobs")
	if err := os.MkdirAll(stageDir, 0o700); err != nil {
		return nil, err
	}
	out := make([]gitops.PackagedBlob, 0, len(blobs))
	for _, b := range blobs {
		dest := filepath.Join(stageDir, b.Item.SHA256)
		if fi, err := os.Stat(dest); err == nil && fi.Size() == b.Item.Size {
			out = append(out, gitops.PackagedBlob{Item: b.Item, LocalPath: dest})
			continue
		}
		src, err := os.Open(b.LocalPath)
		if err != nil {
			return nil, fmt.Errorf("open attachment %s: %w", b.LocalPath, err)
		}
		tmp := dest + ".tmp-" + ulid.Make().String()
		dst, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
		if err != nil {
			_ = src.Close()
			return nil, err
		}
		h := sha256.New()
		n, copyErr := io.Copy(io.MultiWriter(dst, h), src)
		_ = src.Close()
		closeErr := dst.Close()
		if copyErr != nil {
			_ = os.Remove(tmp)
			return nil, copyErr
		}
		if closeErr != nil {
			_ = os.Remove(tmp)
			return nil, closeErr
		}
		actual := hex.EncodeToString(h.Sum(nil))
		if actual != b.Item.SHA256 || n != b.Item.Size {
			_ = os.Remove(tmp)
			return nil, fmt.Errorf("attachment %s changed during staging", b.LocalPath)
		}
		if err := os.Rename(tmp, dest); err != nil {
			_ = os.Remove(tmp)
			return nil, err
		}
		out = append(out, gitops.PackagedBlob{Item: b.Item, LocalPath: dest})
	}
	return out, nil
}

func (r *Runner) uploadStagedBlobs(ctx context.Context, blobs []gitops.PackagedBlob) error {
	if len(blobs) == 0 {
		return nil
	}
	hubHTTP := strings.TrimRight(strings.TrimSpace(r.currentHubHTTPURL()), "/")
	if hubHTTP == "" {
		return errors.New("runner HubHTTPURL not configured; cannot upload delivery blobs")
	}
	seen := map[string]bool{}
	for _, b := range blobs {
		if seen[b.Item.SHA256] {
			continue
		}
		seen[b.Item.SHA256] = true

		blobURL := hubHTTP + "/api/blobs/" + b.Item.SHA256
		headReq, err := http.NewRequestWithContext(ctx, http.MethodHead, blobURL, nil)
		if err != nil {
			return err
		}
		r.setRunnerHTTPAuthHeaders(headReq)
		headResp, err := r.httpClient.Do(headReq)
		if err != nil {
			return fmt.Errorf("head blob %s: %w", b.Item.SHA256, err)
		}
		_ = headResp.Body.Close()
		if headResp.StatusCode == http.StatusOK {
			continue
		}
		if headResp.StatusCode == http.StatusBadRequest || headResp.StatusCode == http.StatusForbidden || headResp.StatusCode == http.StatusRequestEntityTooLarge || headResp.StatusCode == http.StatusConflict {
			return errBundlePermanent{
				status: headResp.StatusCode,
				msg:    fmt.Sprintf("head blob %s rejected (%d)", b.Item.SHA256, headResp.StatusCode),
			}
		}

		f, err := os.Open(b.LocalPath)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return errBundlePermanent{
					status: http.StatusGone,
					msg:    fmt.Sprintf("staged blob missing %s: %v", b.LocalPath, err),
				}
			}
			return fmt.Errorf("open staged blob %s: %w", b.LocalPath, err)
		}
		putReq, err := http.NewRequestWithContext(ctx, http.MethodPut, blobURL, f)
		if err != nil {
			_ = f.Close()
			return err
		}
		putReq.ContentLength = b.Item.Size
		putReq.Header.Set("Content-Type", "application/octet-stream")
		r.setRunnerHTTPAuthHeaders(putReq)
		putResp, err := r.httpClient.Do(putReq)
		_ = f.Close()
		if err != nil {
			return fmt.Errorf("put blob %s: %w", b.Item.SHA256, err)
		}
		raw, _ := io.ReadAll(putResp.Body)
		_ = putResp.Body.Close()
		if putResp.StatusCode == http.StatusBadRequest || putResp.StatusCode == http.StatusForbidden || putResp.StatusCode == http.StatusRequestEntityTooLarge || putResp.StatusCode == http.StatusConflict {
			return errBundlePermanent{
				status: putResp.StatusCode,
				msg:    fmt.Sprintf("put blob %s rejected (%d): %s", b.Item.SHA256, putResp.StatusCode, strings.TrimSpace(string(raw))),
			}
		}
		if putResp.StatusCode < 200 || putResp.StatusCode >= 300 {
			return fmt.Errorf("put blob %s failed (%d): %s", b.Item.SHA256, putResp.StatusCode, strings.TrimSpace(string(raw)))
		}
	}
	return nil
}

func (r *Runner) setRunnerHTTPAuthHeaders(req *http.Request) {
	req.Header.Set("X-Orbit-Machine-Id", r.cfg.MachineID)
	req.Header.Set("X-Orbit-Request", "1")
	if tok := strings.TrimSpace(r.cfg.BearerToken); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
}

func (r *Runner) findAttemptForLocalDeliver(ctx context.Context, req LocalDeliverRequest) (*attemptContext, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if req.AttemptID != "" {
		if a, ok := r.attempts[req.AttemptID]; ok {
			return a, nil
		}
		return nil, fmt.Errorf("active attempt %s not found on runner", req.AttemptID)
	}

	cwd := strings.TrimSpace(req.CWD)
	if cwd != "" {
		if top, err := gitops.ResolveRepoRoot(ctx, cwd); err == nil {
			cwd = top
		}
		if real, err := filepath.EvalSymlinks(cwd); err == nil {
			cwd = real
		}
		cwd = filepath.Clean(cwd)
		for _, a := range r.attempts {
			a.mu.Lock()
			wt := a.worktreePath
			finalized := a.finalized
			a.mu.Unlock()
			if finalized || wt == "" {
				continue
			}
			if realWT, err := filepath.EvalSymlinks(wt); err == nil {
				wt = realWT
			}
			wt = filepath.Clean(wt)
			if cwd == wt || strings.HasPrefix(cwd, wt+string(filepath.Separator)) {
				return a, nil
			}
		}
	}

	if req.TaskID != "" {
		for _, a := range r.attempts {
			a.mu.Lock()
			finalized := a.finalized
			a.mu.Unlock()
			if !finalized && a.dispatch.TaskID == req.TaskID {
				return a, nil
			}
		}
	}
	return nil, errors.New("could not resolve active attempt from attemptId or cwd")
}

// handleSessionUpdate is the persistent session-level ACP SessionUpdate callback (Boundary #1).
// Never unbinds when Prompt() returns so unsolicited Swarm tail frames keep attributing to the owning Attempt.
func (r *Runner) handleSessionUpdate(ctx context.Context, note acp.SessionNotification) error {
	r.mu.Lock()
	attemptID := r.sessionOwner[note.SessionId]
	att := r.attempts[attemptID]
	if att == nil {
		if note.Update.AvailableCommandsUpdate != nil {
			if r.pendingCommands == nil {
				r.pendingCommands = map[acp.SessionId][]acp.AvailableCommand{}
			}
			r.pendingCommands[note.SessionId] = append([]acp.AvailableCommand(nil), note.Update.AvailableCommandsUpdate.AvailableCommands...)
		}
		r.mu.Unlock()
		return nil
	}
	r.mu.Unlock()

	att.mu.Lock()
	if att.finalized {
		att.mu.Unlock()
		return nil
	}
	leaseToken := att.dispatch.LeaseToken
	unsolicited := att.promptReturned
	att.mu.Unlock()

	r.resetSwarmIdleTimerIfMonitoring(att)

	u := note.Update
	switch {
	case u.AgentMessageChunk != nil:
		att.mu.Lock()
		att.receivedOutputFrame = true
		att.mu.Unlock()
		if u.AgentMessageChunk.Content.Text != nil {
			r.coalescer.Append(attemptID, leaseToken, protocol.EventACPMessageBatch, u.AgentMessageChunk.Content.Text.Text, messageChunkMeta(u.AgentMessageChunk, unsolicited))
		}

	case u.AgentThoughtChunk != nil:
		att.mu.Lock()
		att.receivedOutputFrame = true
		att.mu.Unlock()
		if u.AgentThoughtChunk.Content.Text != nil {
			r.coalescer.Append(attemptID, leaseToken, protocol.EventACPThoughtBatch, u.AgentThoughtChunk.Content.Text.Text, ChunkMeta{Unsolicited: unsolicited})
		}

	case u.ToolCall != nil:
		att.mu.Lock()
		att.receivedOutputFrame = true
		att.mu.Unlock()
		// B15: Flush any buffered thought/message chunks strictly BEFORE tool call events!
		r.coalescer.FlushAttempt(attemptID)
		proj := att.tracker.ObserveToolCall(u.ToolCall)
		name := ""
		if u.ToolCall.Name != nil {
			name = *u.ToolCall.Name
		}
		if isNonReadOnlyToolCall(u.ToolCall.Kind, name, u.ToolCall.Title) {
			att.markNonReadOnlyTool()
		}
		evPayload := map[string]any{
			"toolCallId":  string(u.ToolCall.ToolCallId),
			"name":        name,
			"title":       u.ToolCall.Title,
			"status":      string(u.ToolCall.Status),
			"unsolicited": unsolicited,
		}
		if wn := att.tracker.WorkerNameForToolCall(string(u.ToolCall.ToolCallId)); wn != "" {
			evPayload["workerName"] = wn
		}
		_, _ = r.enqueueOutbox(r.runCtx, attemptID, leaseToken, protocol.OutboxFrameEvents, map[string]any{
			"kind":       string(protocol.EventACPToolCall),
			"visibility": string(protocol.VisibilityRawACP),
			"actorKind":  string(protocol.ActorAgent),
			"actorId":    string(att.dispatch.Adapter),
			"payload":    evPayload,
		})
		r.emitSwarmProjections(attemptID, leaseToken, proj)

	case u.ToolCallUpdate != nil:
		att.mu.Lock()
		att.receivedOutputFrame = true
		att.mu.Unlock()
		r.coalescer.FlushAttempt(attemptID)
		proj := att.tracker.ObserveToolCallUpdate(u.ToolCallUpdate)
		evPayload := map[string]any{
			"toolCallId":  string(u.ToolCallUpdate.ToolCallId),
			"unsolicited": unsolicited,
		}
		var updKind acp.ToolKind
		var updName, updTitle string
		if v, ok := u.ToolCallUpdate.Kind.Value(); ok {
			updKind = v
		}
		if v, ok := u.ToolCallUpdate.Name.Value(); ok {
			updName = v
			evPayload["name"] = v
		}
		if v, ok := u.ToolCallUpdate.Title.Value(); ok {
			updTitle = v
			evPayload["title"] = v
		}
		if updKind != "" || updName != "" || updTitle != "" {
			if isNonReadOnlyToolCall(updKind, updName, updTitle) {
				att.markNonReadOnlyTool()
			}
		}
		if v, ok := u.ToolCallUpdate.Status.Value(); ok {
			evPayload["status"] = string(v)
		}
		if wn := att.tracker.WorkerNameForToolCall(string(u.ToolCallUpdate.ToolCallId)); wn != "" {
			evPayload["workerName"] = wn
		}
		_, _ = r.enqueueOutbox(r.runCtx, attemptID, leaseToken, protocol.OutboxFrameEvents, map[string]any{
			"kind":       string(protocol.EventACPToolCall),
			"visibility": string(protocol.VisibilityRawACP),
			"actorKind":  string(protocol.ActorAgent),
			"actorId":    string(att.dispatch.Adapter),
			"payload":    evPayload,
		})
		r.emitSwarmProjections(attemptID, leaseToken, proj)

	case u.CurrentModeUpdate != nil:
		newMode := strings.TrimSpace(string(u.CurrentModeUpdate.CurrentModeId))
		att.mu.Lock()
		newMode = agyPresentedMode(att.driver, att.dispatch.DesiredConfig["mode"], newMode)
		att.appliedMode = newMode
		slot := att.slot
		att.mu.Unlock()
		if slot != nil {
			slot.mu.Lock()
			slot.appliedMode = newMode
			if slot.sessionModes != nil {
				slot.sessionModes.CurrentModeId = u.CurrentModeUpdate.CurrentModeId
			}
			slot.mu.Unlock()
		}

	case u.ConfigOptionUpdate != nil:
		newMode := currentSessionMode(u.ConfigOptionUpdate.ConfigOptions, nil)
		att.mu.Lock()
		newMode = agyPresentedMode(att.driver, att.dispatch.DesiredConfig["mode"], newMode)
		slot := att.slot
		att.mu.Unlock()
		effectiveMode := newMode
		if slot != nil {
			slot.mu.Lock()
			slot.sessionOpts = u.ConfigOptionUpdate.ConfigOptions
			if effectiveMode == "" && slot.sessionModes != nil && strings.TrimSpace(string(slot.sessionModes.CurrentModeId)) != "" {
				effectiveMode = strings.TrimSpace(string(slot.sessionModes.CurrentModeId))
			}
			slot.appliedMode = effectiveMode
			slot.mu.Unlock()
		}
		att.mu.Lock()
		att.appliedMode = effectiveMode
		att.mu.Unlock()

	case u.UsageUpdate != nil:
		att.mu.Lock()
		att.usageUpdated = true
		att.receivedOutputFrame = true
		att.mu.Unlock()
		r.mu.Lock()
		if r.usageBySession == nil {
			r.usageBySession = map[acp.SessionId]int64{}
		}
		r.usageBySession[note.SessionId] = u.UsageUpdate.Used
		r.mu.Unlock()
		r.coalescer.FlushAttempt(attemptID)
		kind := protocol.EventACPUsage
		if unsolicited {
			kind = protocol.EventACPUnsolicitedUpdate
		}
		_, _ = r.enqueueOutbox(r.runCtx, attemptID, leaseToken, protocol.OutboxFrameEvents, map[string]any{
			"kind":       string(kind),
			"visibility": string(protocol.VisibilityRawACP),
			"actorKind":  string(protocol.ActorAgent),
			"actorId":    string(att.dispatch.Adapter),
			"payload": map[string]any{
				"used":        u.UsageUpdate.Used,
				"size":        u.UsageUpdate.Size,
				"unsolicited": unsolicited,
			},
		})
	case u.AvailableCommandsUpdate != nil:
		att.commandsMu.Lock()
		att.liveCommandsSeen = true
		r.emitCommandsUpdateLocked(attemptID, leaseToken, att.dispatch.Adapter, u.AvailableCommandsUpdate.AvailableCommands)
		att.commandsMu.Unlock()
	}
	return nil
}

func (r *Runner) emitCommandsUpdateLocked(attemptID, leaseToken string, adapter protocol.Adapter, raw []acp.AvailableCommand) {
	r.coalescer.FlushAttempt(attemptID)
	commands := ensureAdapterSlashCommands(adapter, agentSlashCommands(raw))
	_, _ = r.enqueueOutbox(r.runCtx, attemptID, leaseToken, protocol.OutboxFrameEvents, map[string]any{
		"kind": string(protocol.EventACPCommandsUpdate), "visibility": string(protocol.VisibilityRawACP),
		"actorKind": string(protocol.ActorAgent), "actorId": string(adapter),
		"payload": map[string]any{"commands": commands},
	})
}

func (r *Runner) emitSwarmProjections(attemptID, leaseToken string, proj SwarmProjection) {
	for _, m := range proj.Members {
		_, _ = r.enqueueOutbox(r.runCtx, attemptID, leaseToken, protocol.OutboxFrameBoardMember, m)
	}
	for _, msg := range proj.Messages {
		_, _ = r.enqueueOutbox(r.runCtx, attemptID, leaseToken, protocol.OutboxFrameBoardMessage, msg)
	}
}

// handlePermissionRequest implements Spike Boundary #4:
// - Safe worktree actions -> auto-allow + audit event.
// - Sensitive actions -> approval_request via Outbox, preserving resume_state across multi-concurrent approvals.
func (r *Runner) handlePermissionRequest(ctx context.Context, req acp.RequestPermissionRequest) (acp.RequestPermissionResponse, error) {
	r.mu.Lock()
	attemptID := r.sessionOwner[req.SessionId]
	att := r.attempts[attemptID]
	r.mu.Unlock()
	if att == nil || r.checkAndMarkLeaseLost(att) {
		return acp.RequestPermissionResponse{Outcome: acp.NewRequestPermissionOutcomeCancelled()}, nil
	}

	att.mu.Lock()
	att.receivedOutputFrame = true
	worktreePath := att.worktreePath
	explicitFull := att.dispatch.ExplicitFullPermission
	appliedMode := att.appliedMode
	leaseToken := att.dispatch.LeaseToken
	baseSHA := att.baseSHA
	slot := att.slot
	isInternalRollover := att.dispatch.TriggerKind.IsInternalRollover()
	cancelFn := att.cancelFn
	if isInternalRollover {
		att.rolloverPermDenied = true
	}
	att.mu.Unlock()

	// P1 #8: Hidden internal rollover turns (:seal / :renew) must NEVER invoke tools requiring permission,
	// NEVER auto-allow writes, and NEVER emit OutboxFrameApprovalRequest / user inbox cards.
	if isInternalRollover {
		r.coalescer.FlushAttempt(attemptID)
		_, _ = r.enqueueOutbox(r.runCtx, attemptID, leaseToken, protocol.OutboxFrameEvents, map[string]any{
			"kind":       string(protocol.EventApprovalConsumed),
			"visibility": string(protocol.VisibilityAudit),
			"actorKind":  string(protocol.ActorRunner),
			"actorId":    r.cfg.MachineID,
			"payload": map[string]any{
				"rolloverPermissionDenied": true,
				"toolCallId":               string(req.ToolCall.ToolCallId),
			},
		})
		if cancelFn != nil {
			cancelFn()
		}
		return acp.RequestPermissionResponse{
			Outcome: acp.NewRequestPermissionOutcomeCancelled(),
		}, nil
	}

	hasOrbitMCP := false
	orbitMCPServerName := ""
	slotAdapter := protocol.Adapter("")
	if slot != nil {
		slot.mu.Lock()
		hasOrbitMCP = slot.orbitMCPAttached && slot.delegateToken != "" && slot.orbitMCPServerName != ""
		orbitMCPServerName = slot.orbitMCPServerName
		slotAdapter = slot.adapter
		slot.mu.Unlock()
	}

	// P0: Auto-approve ONLY when the current turn was explicitly authorized with ExplicitFullPermission
	// AND the mode that actually took effect on the ACP session is a full-bypass mode (never inherited
	// from old turns or downgraded from full -> auto by the bridge).
	policyMode := ""
	if explicitFull && protocol.IsFullBypassMode(appliedMode) {
		policyMode = appliedMode
	}

	autoOpt, allow := r.cfg.PermissionPolicy(worktreePath, policyMode, req)
	orbitMCPTool := ""
	if (!allow || autoOpt == "") && hasOrbitMCP && isSupportedMCPNamespaceAdapter(slotAdapter) {
		if toolName, ok := matchOrbitBuiltinMCPTool(req, orbitMCPServerName); ok {
			if isReadOnlyOrbitMCPTool(toolName) || !isReadOnlySessionMode(appliedMode) {
				if optID, found := selectAllowPermissionOption(req.Options); found {
					autoOpt = optID
					allow = true
					orbitMCPTool = toolName
				}
			}
		}
	}

	if allow && autoOpt != "" {
		if orbitMCPTool == "" && isNonReadOnlyPermissionRequest(req) {
			att.markNonReadOnlyTool()
		}
		r.coalescer.FlushAttempt(attemptID)
		auditPayload := map[string]any{
			"policyAutoAllowed": true,
			"optionId":          autoOpt,
			"toolCallId":        string(req.ToolCall.ToolCallId),
		}
		if orbitMCPTool != "" {
			auditPayload["orbitBuiltinMcpTool"] = orbitMCPTool
		}
		_, _ = r.enqueueOutbox(r.runCtx, attemptID, leaseToken, protocol.OutboxFrameEvents, map[string]any{
			"kind":       string(protocol.EventApprovalConsumed),
			"visibility": string(protocol.VisibilityAudit),
			"actorKind":  string(protocol.ActorRunner),
			"actorId":    r.cfg.MachineID,
			"payload":    auditPayload,
		})
		if r.checkAndMarkLeaseLost(att) {
			return acp.RequestPermissionResponse{Outcome: acp.NewRequestPermissionOutcomeCancelled()}, nil
		}
		return acp.RequestPermissionResponse{
			Outcome: acp.NewRequestPermissionOutcomeSelected(acp.PermissionOptionId(autoOpt)),
		}, nil
	}

	// Build canonical options & payload digest for human approval
	options := make([]protocol.ApprovalOption, len(req.Options))
	for i, o := range req.Options {
		options[i] = protocol.ApprovalOption{
			ID:    string(o.OptionId),
			Label: o.Name,
			Kind:  string(o.Kind),
		}
	}
	actionName := "tool_permission"
	if name, ok := req.ToolCall.Name.Value(); ok && name != "" {
		actionName = name
	} else if title, ok := req.ToolCall.Title.Value(); ok && title != "" {
		actionName = title
	}
	toolPayload := map[string]any{
		"toolCallId": string(req.ToolCall.ToolCallId),
		"actionName": actionName,
	}
	if rawIn, ok := req.ToolCall.RawInput.Value(); ok && len(rawIn) > 0 {
		var parsed any
		if err := json.Unmarshal(rawIn, &parsed); err == nil {
			toolPayload["rawInput"] = parsed
		}
	}
	canonicalBytes, _ := json.Marshal(toolPayload)
	sum := sha256.Sum256(canonicalBytes)
	payloadSHA := hex.EncodeToString(sum[:])

	writeMeta, hasWriteMeta := PermissionWriteMetaFromContext(ctx)

	approvalID := "apr_" + ulid.Make().String()
	handle := &pendingApprovalHandle{
		approvalID:    approvalID,
		attemptID:     attemptID,
		payloadSHA256: payloadSHA,
		options:       options,
		ch:            make(chan protocol.ApprovalDecisionPayload, 1),
		resolvedCh:    make(chan protocol.ApprovalState, 1),
		writeMeta:     writeMeta,
		hasWriteMeta:  hasWriteMeta,
	}

	snap := r.snapshotHubClockSync()
	nowCheck := time.Now()
	att.mu.Lock()
	if att.finalized || att.checkAndMarkLeaseLostWithSyncLocked(snap, nowCheck) {
		att.mu.Unlock()
		return acp.RequestPermissionResponse{Outcome: acp.NewRequestPermissionOutcomeCancelled()}, nil
	}
	prevState := att.state
	prevResume := att.resumeState
	firstPending := len(att.pendingApprovals) == 0
	if firstPending {
		if att.state == protocol.AttemptSwarmMonitoring {
			att.resumeState = protocol.ResumeStateSwarmMonitoring
			// B7: Pause swarm idle timer while waiting on human approval; it will be re-armed on resume.
			if att.swarmIdleTimer != nil {
				att.swarmIdleTimer.Stop()
			}
		} else {
			att.resumeState = protocol.ResumeStateRunning
		}
		att.state = protocol.AttemptWaitingApproval
	}
	resumeState := att.resumeState
	att.pendingApprovals[approvalID] = handle
	att.mu.Unlock()

	r.coalescer.FlushAttempt(attemptID)
	reqPayload := map[string]any{
		"approvalId":       approvalID,
		"kind":             string(protocol.ApprovalACPToolPermission),
		"actionName":       actionName,
		"targetEnv":        r.cfg.MachineID + ":worktree",
		"inputSha":         baseSHA,
		"payload":          toolPayload,
		"payloadSha256":    payloadSHA,
		"runnerInstanceId": r.instanceID,
		"options":          options,
		"requestedBy":      string(protocol.ApprovalRequestedByAgent),
		"resumeState":      string(resumeState),
	}
	if hasWriteMeta && writeMeta.RPCID != "" {
		reqPayload["acpRpcId"] = writeMeta.RPCID
	}
	// B19: Roll back in-memory pending approval/state if Outbox persistence fails!
	if _, err := r.enqueueOutbox(r.runCtx, attemptID, leaseToken, protocol.OutboxFrameApprovalRequest, reqPayload); err != nil {
		att.mu.Lock()
		delete(att.pendingApprovals, approvalID)
		if firstPending && len(att.pendingApprovals) == 0 {
			att.state = prevState
			att.resumeState = prevResume
		}
		slot := att.slot
		restoredSwarm := att.state == protocol.AttemptSwarmMonitoring
		att.mu.Unlock()
		if restoredSwarm {
			r.armSwarmIdleTimer(att, slot)
		}
		return acp.RequestPermissionResponse{Outcome: acp.NewRequestPermissionOutcomeCancelled()}, fmt.Errorf("persist approval_request outbox: %w", err)
	}

	reportOutcome := func(out protocol.ApprovalState) {
		if handle.resolvedCh != nil {
			select {
			case handle.resolvedCh <- out:
			default:
			}
		}
	}

	// Wait for human decision via approval.decision or hub.welcome.reconcile.redeliverApprovals
	select {
	case dec, ok := <-handle.ch:
		if !ok || dec.Expired || dec.OptionID == "" || r.checkAndMarkLeaseLost(att) {
			reportOutcome("")
			return acp.RequestPermissionResponse{Outcome: acp.NewRequestPermissionOutcomeCancelled()}, nil
		}
		rejected := isRejectedPermissionOption(options, dec.OptionID)
		if !rejected && isNonReadOnlyPermissionRequest(req) {
			att.markNonReadOnlyTool()
		}
		if rejected {
			reportOutcome(protocol.ApprovalConsumedRejected)
		} else {
			reportOutcome(protocol.ApprovalConsumedAllowed)
		}
		return acp.RequestPermissionResponse{
			Outcome: acp.NewRequestPermissionOutcomeSelected(acp.PermissionOptionId(dec.OptionID)),
		}, nil
	case <-ctx.Done():
		reportOutcome("")
		return acp.RequestPermissionResponse{Outcome: acp.NewRequestPermissionOutcomeCancelled()}, nil
	case <-r.runCtx.Done():
		reportOutcome("")
		return acp.RequestPermissionResponse{Outcome: acp.NewRequestPermissionOutcomeCancelled()}, nil
	}
}

// HandleApprovalDecision applies a Hub decision idempotently by decisionId, resolves the
// waiting ACP permission handle, waits for the real ACP stdio write boundary (B6), records
// local handled_approvals, emits approval_ack via Outbox, and re-arms swarmIdleTimer (B7).
func (r *Runner) HandleApprovalDecision(dec protocol.ApprovalDecisionPayload) {
	if dec.ApprovalID == "" || dec.DecisionID == "" {
		return
	}

	// B7: Hub expiry unblock signal releases the hanging ACP RequestPermission with Cancelled outcome.
	if dec.Expired {
		r.mu.Lock()
		att := r.attempts[dec.AttemptID]
		r.mu.Unlock()
		if att == nil {
			return
		}
		att.mu.Lock()
		handle, ok := att.pendingApprovals[dec.ApprovalID]
		if !ok {
			att.mu.Unlock()
			return
		}
		delete(att.pendingApprovals, dec.ApprovalID)
		remaining := len(att.pendingApprovals)
		rearmSwarm := false
		slot := att.slot
		if remaining == 0 && att.state == protocol.AttemptWaitingApproval {
			if att.resumeState == protocol.ResumeStateSwarmMonitoring {
				att.state = protocol.AttemptSwarmMonitoring
				rearmSwarm = true
			} else {
				att.state = protocol.AttemptRunning
			}
		}
		att.mu.Unlock()
		if rearmSwarm {
			r.armSwarmIdleTimer(att, slot)
		}
		select {
		case handle.ch <- dec:
		default:
		}
		return
	}

	// 1. Idempotency check on decisionId
	if prev, found, err := r.outbox.LookupHandledApproval(r.runCtx, dec.DecisionID); err == nil && found {
		r.mu.Lock()
		att := r.attempts[dec.AttemptID]
		r.mu.Unlock()
		if att != nil && (prev.AttemptID == "" || prev.AttemptID == att.dispatch.AttemptID) {
			_, _ = r.enqueueOutbox(r.runCtx, att.dispatch.AttemptID, att.dispatch.LeaseToken, protocol.OutboxFrameApprovalAck, map[string]any{
				"approvalId": prev.ApprovalID,
				"decisionId": prev.DecisionID,
				"outcome":    string(prev.Outcome),
			})
		}
		return
	}

	// 2. Locate live pending handle
	r.mu.Lock()
	att := r.attempts[dec.AttemptID]
	r.mu.Unlock()
	if att == nil {
		return
	}

	att.mu.Lock()
	handle, ok := att.pendingApprovals[dec.ApprovalID]
	if !ok {
		att.mu.Unlock()
		return
	}
	if handle.payloadSHA256 != dec.PayloadSHA256 {
		att.mu.Unlock()
		return
	}
	var matchedOpt *protocol.ApprovalOption
	for i := range handle.options {
		if handle.options[i].ID == dec.OptionID {
			matchedOpt = &handle.options[i]
			break
		}
	}
	if matchedOpt == nil {
		att.mu.Unlock()
		return
	}

	outcome := protocol.ApprovalConsumedAllowed
	k := strings.ToLower(matchedOpt.Kind)
	idLower := strings.ToLower(matchedOpt.ID)
	if strings.HasPrefix(k, "reject") || strings.HasPrefix(k, "deny") || strings.HasPrefix(idLower, "reject") || strings.HasPrefix(idLower, "deny") {
		outcome = protocol.ApprovalConsumedRejected
		att.tracker.RecordToolRejection()
	}

	delete(att.pendingApprovals, dec.ApprovalID)
	remaining := len(att.pendingApprovals)
	restoreState := att.resumeState
	rearmSwarm := false
	slot := att.slot
	if remaining == 0 && att.state == protocol.AttemptWaitingApproval {
		if restoreState == protocol.ResumeStateSwarmMonitoring {
			att.state = protocol.AttemptSwarmMonitoring
			rearmSwarm = true
		} else {
			att.state = protocol.AttemptRunning
		}
	}
	leaseToken := att.dispatch.LeaseToken
	att.ackPendingWG.Add(1)
	att.mu.Unlock()
	defer att.ackPendingWG.Done()

	// B7: Immediately re-arm swarmIdleTimer when the last pending approval settles back to swarm_monitoring!
	if rearmSwarm {
		r.armSwarmIdleTimer(att, slot)
	}

	// 3. Deliver decision to waiting ACP RequestPermission goroutine and await actual ACP outcome
	select {
	case handle.ch <- dec:
	default:
	}
	if handle.resolvedCh != nil {
		select {
		case actualOutcome := <-handle.resolvedCh:
			if actualOutcome == "" {
				// RequestPermission cancelled due to lease expiry / attempt cancellation at the boundary ->
				// do NOT persist or acknowledge ApprovalConsumedAllowed!
				return
			}
			outcome = actualOutcome
		case <-r.runCtx.Done():
			return
		case <-time.After(10 * time.Second):
			return
		}
	}

	// B6: When backed by a real ACP stdio connection, wait strictly until acp-go-sdk finishes
	// writing the JSON-RPC permission response bytes to the underlying stdio Writer!
	if handle.hasWriteMeta && handle.writeMeta.WriteDoneCh != nil {
		select {
		case writeErr, ok := <-handle.writeMeta.WriteDoneCh:
			if !ok || writeErr != nil {
				// Underlying ACP stdio write failed -> do NOT record handled_approvals or send approval_ack!
				return
			}
		case <-r.runCtx.Done():
			return
		case <-time.After(10 * time.Second):
			return
		}
	}

	// Deterministic R3 crash-window test hook: crash right AFTER real ACP write, BEFORE local record/ack
	if r.cfg.OnAfterACPApprovalWrite != nil && !r.cfg.OnAfterACPApprovalWrite(dec.ApprovalID) {
		return
	}

	// 4. Persist locally for decisionId idempotency & reconnect reconciliation
	if err := r.outbox.RecordHandledApproval(r.runCtx, dec.DecisionID, dec.ApprovalID, dec.AttemptID, outcome, dec.OptionID); err != nil {
		return
	}

	// 5. Emit approval_ack via ordered Outbox
	_, _ = r.enqueueOutbox(r.runCtx, dec.AttemptID, leaseToken, protocol.OutboxFrameApprovalAck, map[string]any{
		"approvalId": dec.ApprovalID,
		"decisionId": dec.DecisionID,
		"outcome":    string(outcome),
	})
}

func isReadOnlySessionMode(mode string) bool {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "plan", "read-only", "readonly":
		return true
	default:
		return false
	}
}

func (att *attemptContext) markNonReadOnlyTool() {
	if att == nil {
		return
	}
	att.mu.Lock()
	att.performedNonReadOnlyTool = true
	att.mu.Unlock()
}

func inPlaceDirsOverlap(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	if a == b {
		return true
	}
	if rel, err := filepath.Rel(a, b); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel) {
		return true
	}
	if rel, err := filepath.Rel(b, a); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel) {
		return true
	}
	return false
}

func (r *Runner) registerInPlaceAttempt(att *attemptContext, worktreePath string) {
	if att == nil || strings.TrimSpace(worktreePath) == "" {
		return
	}
	key := canonicalWorktreeCheckPath(worktreePath)
	if key == "" {
		key = filepath.Clean(worktreePath)
	}
	var others []*attemptContext
	r.mu.Lock()
	if r.inPlaceActive == nil {
		r.inPlaceActive = map[string]map[string]*attemptContext{}
	}
	for activeKey, bucket := range r.inPlaceActive {
		if !inPlaceDirsOverlap(key, activeKey) {
			continue
		}
		for id, other := range bucket {
			if id != att.dispatch.AttemptID && other != nil {
				others = append(others, other)
			}
		}
	}
	bucket := r.inPlaceActive[key]
	if bucket == nil {
		bucket = map[string]*attemptContext{}
		r.inPlaceActive[key] = bucket
	}
	bucket[att.dispatch.AttemptID] = att
	r.mu.Unlock()

	att.mu.Lock()
	att.inPlaceDir = key
	if len(others) > 0 {
		att.concurrentInPlaceOverlap = true
	}
	att.mu.Unlock()

	for _, other := range others {
		other.mu.Lock()
		other.concurrentInPlaceOverlap = true
		other.mu.Unlock()
	}
}

func (r *Runner) unregisterInPlaceAttempt(att *attemptContext) {
	if att == nil {
		return
	}
	att.mu.Lock()
	key := att.inPlaceDir
	att.inPlaceDir = ""
	att.mu.Unlock()
	if key == "" {
		return
	}
	r.mu.Lock()
	if bucket := r.inPlaceActive[key]; bucket != nil {
		delete(bucket, att.dispatch.AttemptID)
		if len(bucket) == 0 {
			delete(r.inPlaceActive, key)
		}
	}
	r.mu.Unlock()
}

var readOnlyToolNames = map[string]bool{
	"read":              true,
	"read_file":         true,
	"view_file":         true,
	"view_file_outline": true,
	"view_code_item":    true,
	"list_dir":          true,
	"list_directory":    true,
	"ls":                true,
	"find_by_name":      true,
	"find_files":        true,
	"glob":              true,
	"grep":              true,
	"grep_search":       true,
	"search":            true,
	"ripgrep":           true,
	"rg":                true,
	"search_web":        true,
	"web_search":        true,
	"fetch":             true,
	"read_url_content":  true,
	"cat":               true,
	"head":              true,
	"tail":              true,
	"stat":              true,
}

func isNonReadOnlyToolCall(kind acp.ToolKind, name, title string) bool {
	switch kind {
	case acp.ToolKindEdit, acp.ToolKindDelete, acp.ToolKindMove, acp.ToolKindExecute:
		return true
	case acp.ToolKindRead, acp.ToolKindSearch, acp.ToolKindFetch, acp.ToolKindThink:
		return false
	}

	n := strings.ToLower(strings.TrimSpace(name))
	if n != "" {
		if readOnlyToolNames[n] {
			return false
		}
		// Orbit's built-in delegation/board MCP tools never mutate the local workspace directory.
		for tool := range orbitBuiltinMCPTools {
			if n == tool || strings.HasSuffix(n, "_"+tool) || strings.HasSuffix(n, ":"+tool) || strings.HasSuffix(n, "/"+tool) || strings.HasSuffix(n, "."+tool) {
				return false
			}
		}
		return true
	}

	t := strings.ToLower(strings.TrimSpace(title))
	if t == "" {
		return false
	}
	for _, mut := range []string{"write", "edit", "patch", "replace", "delete", "remove", "mkdir", "move", "rename", "run", "exec", "bash", "shell", "command", "terminal"} {
		if strings.Contains(t, mut) {
			return true
		}
	}
	for _, ro := range []string{"read", "view", "search", "grep", "find", "list", "glob", "fetch"} {
		if strings.HasPrefix(t, ro) {
			return false
		}
	}
	return true
}

func isNonReadOnlyPermissionRequest(req acp.RequestPermissionRequest) bool {
	var kind acp.ToolKind
	var name, title string
	if v, ok := req.ToolCall.Kind.Value(); ok {
		kind = v
	}
	if v, ok := req.ToolCall.Name.Value(); ok {
		name = v
	}
	if v, ok := req.ToolCall.Title.Value(); ok {
		title = v
	}
	return isNonReadOnlyToolCall(kind, name, title)
}

func isRejectedPermissionOption(options []protocol.ApprovalOption, optionID string) bool {
	for _, opt := range options {
		if opt.ID == optionID {
			k := strings.ToLower(strings.TrimSpace(opt.Kind))
			return strings.Contains(k, "reject") || strings.Contains(k, "deny") || strings.Contains(k, "cancel")
		}
	}
	return false
}

var orbitBuiltinMCPTools = map[string]bool{
	"orbit_spawn_child":   true,
	"orbit_list_children": true,
	"orbit_send_child":    true,
	"orbit_read_child":    true,
	"orbit_cancel_child":  true,
	"orbit_board_read":    true,
	"orbit_board_post":    true,
	"bus_say":             true,
	"bus_read":            true,
	"bus_news":            true,
	"bus_subscribe":       true,
	"bus_schedule":        true,
}

func isReadOnlyOrbitMCPTool(canonical string) bool {
	return canonical == "orbit_list_children" ||
		canonical == "orbit_read_child" ||
		canonical == "orbit_board_read" ||
		canonical == "bus_read" ||
		canonical == "bus_news"
}

// matchOrbitBuiltinMCPTool recognizes only Orbit's first-party stdio MCP tools
// exposed by `h8o mcp-serve` under the session's randomized per-session server name
// (e.g. "orbit7c4e91a2", across agy/claude/codex naming conventions).
// Strictly inspects structured ToolCall.Name (never Title), requires the exact per-session
// server namespace (rejecting static "orbit" or foreign server names), and excludes
// execute/edit/delete/move tool kinds.
func matchOrbitBuiltinMCPTool(req acp.RequestPermissionRequest, serverName string) (string, bool) {
	srv := strings.ToLower(strings.TrimSpace(serverName))
	if srv == "" || srv == "orbit" {
		return "", false
	}
	if kind, ok := req.ToolCall.Kind.Value(); ok {
		switch kind {
		case acp.ToolKindExecute, acp.ToolKindEdit, acp.ToolKindDelete, acp.ToolKindMove:
			return "", false
		}
	}
	raw, ok := req.ToolCall.Name.Value()
	if !ok {
		return "", false
	}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", false
	}
	lower := strings.ToLower(raw)
	if lower == "call_mcp_tool" {
		input, ok := req.ToolCall.RawInput.Value()
		var fields map[string]json.RawMessage
		if !ok || json.Unmarshal(input, &fields) != nil {
			return "", false
		}
		field := func(keys ...string) string {
			var value string
			for _, k := range keys {
				if v, present := fields[k]; present {
					if value != "" || json.Unmarshal(v, &value) != nil {
						return ""
					}
					value = strings.ToLower(strings.TrimSpace(value))
					if value == "" {
						return ""
					}
				}
			}
			return value
		}
		tool := field("ToolName", "toolName", "tool_name")
		if field("ServerName", "serverName", "server_name") == srv && orbitBuiltinMCPTools[tool] {
			return tool, true
		}
		return "", false
	}
	matchedPrefix := false
	for _, prefix := range []string{
		"mcp_" + srv + "_",
		"mcp__" + srv + "__",
		srv + ":",
		srv + "/",
		srv + ".",
	} {
		if strings.HasPrefix(lower, prefix) {
			lower = strings.TrimPrefix(lower, prefix)
			matchedPrefix = true
			break
		}
	}
	if !matchedPrefix {
		return "", false
	}
	if orbitBuiltinMCPTools[lower] {
		return lower, true
	}
	return "", false
}

func selectAllowPermissionOption(options []acp.PermissionOption) (string, bool) {
	for _, opt := range options {
		if opt.Kind == acp.PermissionOptionKindAllowOnce {
			return string(opt.OptionId), true
		}
	}
	for _, opt := range options {
		if opt.Kind == acp.PermissionOptionKindAllowAlways {
			return string(opt.OptionId), true
		}
	}
	return "", false
}

// defaultPermissionPolicy defers permission gating to the ACP agent's own configured `mode`
// (default, accept-edits, auto, agent, plan, read-only, workspace-write, bypassPermissions, agent-full-access).
// Whenever the ACP agent sends `session/request_permission`, Orbit forwards the real request & options
// to the human operator, EXCEPT when the user explicitly authorized full-bypass mode AND that mode
// actually took effect on the session.
func defaultPermissionPolicy(_ string, effectiveFullMode string, req acp.RequestPermissionRequest) (string, bool) {
	if protocol.IsFullBypassMode(effectiveFullMode) {
		return selectAllowPermissionOption(req.Options)
	}
	return "", false
}

// canonicalWorktreeCheckPath resolves symlinks even when multiple parent directories of a new file
// do not exist yet by walking UP to the deepest existing ancestor, resolving symlinks on that ancestor,
// and rejoining the remaining path segments. Never falls back to an un-resolved path (B5).
func canonicalWorktreeCheckPath(p string) string {
	abs, err := filepath.Abs(p)
	if err != nil {
		return ""
	}
	if real, err := filepath.EvalSymlinks(abs); err == nil {
		return filepath.Clean(real)
	}
	cur := filepath.Clean(abs)
	var tail []string
	for {
		parent := filepath.Dir(cur)
		base := filepath.Base(cur)
		if parent == cur {
			// Reached filesystem root without resolving
			return ""
		}
		if base == ".." {
			return ""
		}
		tail = append([]string{base}, tail...)
		cur = parent
		if realAnc, err := filepath.EvalSymlinks(cur); err == nil {
			parts := append([]string{realAnc}, tail...)
			return filepath.Clean(filepath.Join(parts...))
		}
	}
}

func isPathWithinWorktree(canonWT, rawPath string, forbidGitInternals bool) bool {
	p := strings.TrimSpace(rawPath)
	if p == "" || canonWT == "" {
		return false
	}
	if !filepath.IsAbs(p) {
		p = filepath.Join(canonWT, p)
	}
	canonLoc := canonicalWorktreeCheckPath(p)
	if canonLoc == "" {
		return false
	}
	rel, err := filepath.Rel(canonWT, canonLoc)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return false
	}
	if forbidGitInternals {
		slashed := filepath.ToSlash(rel)
		if slashed == ".git" || strings.HasPrefix(slashed, ".git/") {
			return false
		}
	}
	return true
}

// isWhitelistedLocalCommand strictly verifies worktree-confined safe commands (B5).
// Anything whose executable, working directory, or flags cannot be positively proven confined
// to canonWT returns false so it routes to explicit human approval.
func isWhitelistedLocalCommand(req acp.RequestPermissionRequest, canonWT string) bool {
	if canonWT == "" {
		return false
	}
	rawIn, ok := req.ToolCall.RawInput.Value()
	if !ok || len(rawIn) == 0 {
		return false
	}
	var m map[string]any
	if err := json.Unmarshal(rawIn, &m); err != nil {
		return false
	}
	// If tool input specifies an explicit working directory, it MUST resolve strictly inside canonWT.
	for _, ck := range []string{"cwd", "Cwd", "workdir", "working_directory", "dir"} {
		if s, ok := m[ck].(string); ok && strings.TrimSpace(s) != "" {
			if !isPathWithinWorktree(canonWT, s, true) {
				return false
			}
		}
	}

	cmd := ""
	for _, k := range []string{"command", "cmd", "CommandLine"} {
		if s, ok := m[k].(string); ok && strings.TrimSpace(s) != "" {
			cmd = strings.TrimSpace(s)
			break
		}
	}
	if cmd == "" {
		return false
	}
	// Reject shell metacharacters, subshells, env expansion, redirection, globbing, tilde, or multi-line injection.
	for _, meta := range []string{"&&", "||", ";", "|", "`", "$", ">", "<", "\n", "\r", "(", ")", "~", "&"} {
		if strings.Contains(cmd, meta) {
			return false
		}
	}
	fields := strings.Fields(cmd)
	if len(fields) < 2 {
		return false
	}
	// Require bare trusted executable name (never ./git, /tmp/go, etc.).
	exe := fields[0]
	if strings.ContainsAny(exe, "/\\") {
		return false
	}
	sub := fields[1]
	args := fields[2:]

	// Common argument path hygiene: reject parent traversal segments (`..`) or paths outside canonWT.
	hasParentTraversal := func(s string) bool {
		if s == ".." {
			return true
		}
		norm := strings.ReplaceAll(s, "\\", "/")
		for _, seg := range strings.Split(norm, "/") {
			if seg == ".." {
				return true
			}
		}
		return false
	}
	checkArgPaths := func(argList []string, forbidGit bool) bool {
		for _, a := range argList {
			trimmed := strings.Trim(a, `"'`)
			if hasParentTraversal(trimmed) {
				return false
			}
			if strings.HasPrefix(trimmed, "/") && !isPathWithinWorktree(canonWT, trimmed, forbidGit) {
				return false
			}
			if idx := strings.Index(trimmed, "=/"); idx >= 0 {
				if !isPathWithinWorktree(canonWT, trimmed[idx+1:], forbidGit) {
					return false
				}
			}
			if idx := strings.Index(trimmed, "="); idx >= 0 {
				if hasParentTraversal(trimmed[idx+1:]) {
					return false
				}
			}
		}
		return true
	}

	switch exe {
	case "orbit":
		if sub != "deliver" && sub != "status" && sub != "brief" {
			return false
		}
		for _, a := range args {
			lower := strings.ToLower(a)
			for _, bad := range []string{"--repo", "--mirror", "--data-dir", "--config-dir", "--hub", "--sock", "--token"} {
				if lower == bad || strings.HasPrefix(lower, bad+"=") {
					return false
				}
			}
		}
		return checkArgPaths(args, true)

	case "git":
		switch sub {
		case "status", "diff", "log", "show", "rev-parse", "ls-files":
		default:
			return false
		}
		for _, a := range args {
			for _, bad := range []string{"-C", "-c", "--git-dir", "--work-tree", "--exec-path", "--output", "-o", "--ext-diff", "--textconv", "--no-index"} {
				if a == bad || strings.HasPrefix(a, bad+"=") {
					return false
				}
			}
		}
		return checkArgPaths(args, false)

	case "go":
		switch sub {
		case "test", "vet", "list":
		default:
			return false
		}
		for _, a := range args {
			for _, bad := range []string{"-exec", "-toolexec", "-o", "-C", "-overlay", "-modfile", "-pkgdir"} {
				if a == bad || strings.HasPrefix(a, bad+"=") {
					return false
				}
			}
		}
		return checkArgPaths(args, true)

	default:
		return false
	}
}

func (r *Runner) tryAcquireResources(ctx context.Context, att *attemptContext, required []string) (bool, string) {
	sorted := append([]string(nil), required...)
	sort.Strings(sorted)

	// Check dynamic probe first if configured
	if r.cfg.ResourceProbe != nil {
		probed := r.cfg.ResourceProbe(ctx)
		for _, name := range sorted {
			if st, ok := probed[name]; ok && st.State != "free" {
				reason := st.Reason
				if reason == "" {
					reason = fmt.Sprintf("等待资源 %s 就绪 (%s)", name, st.State)
				}
				return false, reason
			}
		}
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	for _, name := range sorted {
		if owner, busy := r.resourceLocks[name]; busy && owner != att.dispatch.AttemptID {
			return false, fmt.Sprintf("等待独占资源 %s（当前由 %s 占用）", name, owner)
		}
	}
	for _, name := range sorted {
		r.resourceLocks[name] = att.dispatch.AttemptID
	}
	att.mu.Lock()
	att.heldResources = sorted
	att.mu.Unlock()
	return true, ""
}

func (r *Runner) releaseAttemptResources(att *attemptContext) {
	att.mu.Lock()
	held := att.heldResources
	att.heldResources = nil
	att.mu.Unlock()
	if len(held) == 0 {
		return
	}
	r.mu.Lock()
	for _, name := range held {
		if r.resourceLocks[name] == att.dispatch.AttemptID {
			delete(r.resourceLocks, name)
		}
	}
	r.mu.Unlock()
}

func (r *Runner) setAttemptState(att *attemptContext, st protocol.AttemptState, payload map[string]any) {
	att.mu.Lock()
	if att.finalized {
		att.mu.Unlock()
		return
	}
	attemptID := att.dispatch.AttemptID
	leaseToken := att.dispatch.LeaseToken
	att.mu.Unlock()

	r.coalescer.FlushAttempt(attemptID)
	if _, err := r.enqueueOutbox(r.runCtx, attemptID, leaseToken, protocol.OutboxFrameState, payload); err != nil {
		return
	}

	att.mu.Lock()
	if !att.finalized {
		att.state = st
	}
	att.mu.Unlock()
}

// finalizeAttempt writes the terminal state frame to the local SQLite Outbox FIRST, and ONLY
// after durable persistence mutates att.finalized, releases resources, clears sessionOwner,
// and cancels the attempt context (B19).
func (r *Runner) waitPendingDeliveryOrSettleLeaseLoss(ctx context.Context, att *attemptContext, slot *sessionSlot, sid acp.SessionId) {
	r.wakeDeliveryRetry()
	<-ctx.Done()
	att.mu.Lock()
	alreadyFinal := att.finalized
	att.mu.Unlock()
	if !alreadyFinal && r.checkAndMarkLeaseLost(att) {
		r.coalescer.FlushAttempt(att.dispatch.AttemptID)
		r.isolateAndCloseSessionIfOwnedByAttempt(att.dispatch.AttemptID, slot, sid)
		r.finalizeAttemptDurable(att, protocol.AttemptExpired, map[string]any{
			"state":                string(protocol.AttemptExpired),
			"sessionLocked":        true,
			"errorCode":            "LEASE_EXPIRED_DURING_EXECUTION",
			"errorDetail":          "Hub 已确认租约失效，已停止发起后续工作，请先核对现场",
			"executionDisposition": string(protocol.ExecutionPossiblyExecuted),
		})
	}
}

func (r *Runner) finalizeAttempt(att *attemptContext, terminalState protocol.AttemptState, payload map[string]any) error {
	att.mu.Lock()
	if att.finalized {
		att.mu.Unlock()
		return nil
	}
	if att.finalizing {
		att.mu.Unlock()
		return errors.New("attempt finalization currently in progress")
	}
	att.finalizing = true
	attemptID := att.dispatch.AttemptID
	leaseToken := att.dispatch.LeaseToken
	promptNeverSent := !att.promptSent && !att.receivedOutputFrame && !att.hasDelivery
	att.mu.Unlock()

	if promptNeverSent && (terminalState == protocol.AttemptFailed || terminalState == protocol.AttemptCancelled) {
		if payload == nil {
			payload = map[string]any{"state": string(terminalState)}
		} else {
			cloned := make(map[string]any, len(payload)+1)
			for k, v := range payload {
				cloned[k] = v
			}
			payload = cloned
		}
		payload["promptNotDelivered"] = true
	}

	r.coalescer.FlushAttempt(attemptID)
	if _, err := r.enqueueOutbox(context.Background(), attemptID, leaseToken, protocol.OutboxFrameState, payload); err != nil {
		att.mu.Lock()
		att.finalizing = false
		att.mu.Unlock()
		return err
	}

	r.completeInMemoryFinalize(att, terminalState)
	return nil
}

// finalizeAttemptDurable retries persisting the terminal state to the local Outbox SQLite
// until durable persistence succeeds (or the Runner itself shuts down), ensuring a transient
// Outbox write error NEVER drops terminal state or leaks resources/heartbeat leases (B19).
func (r *Runner) finalizeAttemptDurable(att *attemptContext, terminalState protocol.AttemptState, payload map[string]any) {
	backoff := 100 * time.Millisecond
	for {
		if err := r.finalizeAttempt(att, terminalState, payload); err == nil {
			return
		}
		select {
		case <-r.runCtx.Done():
			return
		case <-time.After(backoff):
			if backoff < 500*time.Millisecond {
				backoff *= 2
			}
		}
	}
}

func (r *Runner) completeInMemoryFinalize(att *attemptContext, terminalState protocol.AttemptState) {
	att.mu.Lock()
	if att.finalized {
		att.mu.Unlock()
		return
	}
	att.finalized = true
	att.finalizing = false
	att.state = terminalState
	if att.swarmIdleTimer != nil {
		att.swarmIdleTimer.Stop()
	}
	sid := att.providerSessionID
	attemptID := att.dispatch.AttemptID
	cancelFn := att.cancelFn
	att.mu.Unlock()

	r.releaseWorkerReservation(att)
	r.releaseAttemptResources(att)

	r.mu.Lock()
	if sid != "" && r.sessionOwner[sid] == attemptID {
		delete(r.sessionOwner, sid)
	}
	r.mu.Unlock()

	if cancelFn != nil {
		cancelFn()
	}
	r.sweepRetiredDrivers()

	if r.quotaCollector != nil && r.runCtx != nil && r.runCtx.Err() == nil {
		adp := att.dispatch.Adapter
		if slices.Contains(protocol.Phase1ImplementedSessionAdapters, adp) {
			r.quotaRefreshMu.Lock()
			now := time.Now()
			shouldRefresh := now.Sub(r.lastPostQuotaByAdapter[adp]) >= 30*time.Second
			if shouldRefresh {
				r.lastPostQuotaByAdapter[adp] = now
			}
			r.quotaRefreshMu.Unlock()
			if shouldRefresh {
				r.wg.Add(1)
				go func(target protocol.Adapter) {
					defer r.wg.Done()
					qctx, qcancel := context.WithTimeout(r.runCtx, 20*time.Second)
					defer qcancel()
					r.refreshAndReportAdapterQuota(qctx, target, true)
				}(adp)
			}
		}
	}
}

// HandleBoardMessage queues a Hub board.message @mention into an active swarm_monitoring attempt
// and drains messages serially in #seq order (deduped by messageId, NEVER dropping a second message!) (B16 & B2).
func (r *Runner) HandleBoardMessage(frame protocol.BoardMessageDispatchFrame) {
	r.mu.Lock()
	att := r.attempts[frame.AttemptID]
	r.mu.Unlock()
	if att == nil {
		return
	}

	att.mu.Lock()
	if att.finalized || att.state != protocol.AttemptSwarmMonitoring || att.providerSessionID == "" || att.slot == nil {
		att.mu.Unlock()
		return
	}
	if frame.MessageID != "" {
		if att.boardDelivered[frame.MessageID] || att.boardQueuedIDs[frame.MessageID] {
			att.mu.Unlock()
			return
		}
		att.boardQueuedIDs[frame.MessageID] = true
	}
	att.boardQueue = append(att.boardQueue, frame)
	if att.boardDraining {
		att.mu.Unlock()
		return
	}
	att.boardDraining = true
	att.mu.Unlock()

	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		r.drainBoardMessages(att)
	}()
}

func (r *Runner) drainBoardMessages(att *attemptContext) {
	for {
		if r.checkAndMarkLeaseLost(att) {
			att.mu.Lock()
			att.boardDraining = false
			att.mu.Unlock()
			return
		}
		att.mu.Lock()
		if att.finalized || att.state != protocol.AttemptSwarmMonitoring || len(att.boardQueue) == 0 {
			att.boardDraining = false
			att.mu.Unlock()
			return
		}
		frame := att.boardQueue[0]
		att.boardQueue = att.boardQueue[1:]
		sid := att.providerSessionID
		slot := att.slot
		leaseToken := att.dispatch.LeaseToken
		attemptID := att.dispatch.AttemptID
		att.mu.Unlock()

		// Wait cleanly if another prompt currently holds slot.inFlightPrompt instead of dropping the message.
		acquired := false
		for !acquired {
			if r.runCtx.Err() != nil {
				att.mu.Lock()
				att.boardDraining = false
				att.mu.Unlock()
				return
			}
			att.mu.Lock()
			if att.finalized || att.state != protocol.AttemptSwarmMonitoring {
				att.boardDraining = false
				att.mu.Unlock()
				return
			}
			att.mu.Unlock()

			slot.mu.Lock()
			if slot.locked || slot.providerSessionID != sid {
				slot.mu.Unlock()
				att.mu.Lock()
				att.boardDraining = false
				att.mu.Unlock()
				return
			}
			if !slot.inFlightPrompt {
				slot.inFlightPrompt = true
				slot.promptOwnerAttemptID = attemptID
				slot.lastOwnerAttemptID = attemptID
				att.mu.Lock()
				att.inFlightPrompts++
				att.promptReturned = false
				att.promptAdjudicatedClean = false
				att.mu.Unlock()
				acquired = true
			}
			slot.mu.Unlock()
			if !acquired {
				att.mu.Lock()
				actxWait := att.attemptCtx
				att.mu.Unlock()
				if actxWait == nil {
					actxWait = r.runCtx
				}
				select {
				case <-actxWait.Done():
					att.mu.Lock()
					att.boardDraining = false
					att.mu.Unlock()
					return
				case <-r.runCtx.Done():
					att.mu.Lock()
					att.boardDraining = false
					att.mu.Unlock()
					return
				case <-time.After(30 * time.Millisecond):
				}
			}
		}

		if r.checkAndMarkLeaseLost(att) {
			slot.mu.Lock()
			if slot.promptOwnerAttemptID == attemptID {
				slot.inFlightPrompt = false
				slot.promptOwnerAttemptID = ""
			}
			r.syncSlotMetaLocked(slot)
			slot.mu.Unlock()
			att.mu.Lock()
			if att.inFlightPrompts > 0 {
				att.inFlightPrompts--
			}
			att.promptReturned = (att.inFlightPrompts == 0)
			att.boardDraining = false
			att.mu.Unlock()
			return
		}

		att.mu.Lock()
		baseCtx := att.attemptCtx
		att.mu.Unlock()
		if baseCtx == nil {
			baseCtx = r.runCtx
		}
		msgText := fmt.Sprintf("[Board Message #%d from %s targeting @%s]\n%s", frame.Seq, frame.AuthorName, frame.TargetMention, frame.Body)
		pctx, cancel := context.WithTimeout(baseCtx, 2*time.Minute)
		var resp acp.PromptResponse
		var err error
		att.mu.Lock()
		drv := att.driver
		att.mu.Unlock()
		if drv == nil {
			slot.mu.Lock()
			drv = slot.driver
			slot.mu.Unlock()
		}
		if drv == nil {
			drv, err = r.driverForSession(att.dispatch.Adapter, sid)
		}
		if err == nil && drv != nil {
			resp, err = drv.Prompt(pctx, sid, msgText)
		}
		cancel()

		slot.mu.Lock()
		if slot.promptOwnerAttemptID == attemptID {
			slot.inFlightPrompt = false
			slot.promptOwnerAttemptID = ""
		}
		slot.lastActivityAt = time.Now()
		r.syncSlotMetaLocked(slot)
		slot.mu.Unlock()

		att.mu.Lock()
		if att.inFlightPrompts > 0 {
			att.inFlightPrompts--
		}
		att.promptReturned = (att.inFlightPrompts == 0)
		finalReq := att.finalRequested
		explicitDlvID := att.explicitFinalDeliveryID
		alreadyFinal := att.finalized
		att.mu.Unlock()

		cleanTurn := err == nil && (resp.StopReason == acp.StopReasonEndTurn || resp.StopReason == "")
		if cleanTurn {
			att.mu.Lock()
			att.promptAdjudicatedClean = (att.inFlightPrompts == 0 && !att.finalized && !att.leaseLost)
			finalReq = att.finalRequested
			explicitDlvID = att.explicitFinalDeliveryID
			alreadyFinal = att.finalized
			if frame.MessageID != "" {
				att.boardDelivered[frame.MessageID] = true
				delete(att.boardQueuedIDs, frame.MessageID)
			}
			att.mu.Unlock()
			r.resetSwarmIdleTimerIfMonitoring(att)
			// B16: Advance cursor honestly — native swarm board messages are delivered into the
			// coordinator ACP session, so advance the coordinator cursor rather than fabricating
			// private target-worker consumption without evidence.
			ackMember := "coordinator"
			if strings.EqualFold(strings.TrimPrefix(strings.TrimSpace(frame.TargetMention), "@"), "coordinator") {
				ackMember = "coordinator"
			}
			_, _ = r.enqueueOutbox(r.runCtx, frame.AttemptID, leaseToken, protocol.OutboxFrameBoardAck, map[string]any{
				"messageId":  frame.MessageID,
				"memberName": ackMember,
				"seq":        frame.Seq,
			})
		} else {
			att.mu.Lock()
			att.promptAdjudicatedClean = false
			if frame.MessageID != "" {
				delete(att.boardQueuedIDs, frame.MessageID)
			}
			att.mu.Unlock()
		}

		// B2: If `orbit deliver --final` executed during this board prompt and prompt ended cleanly,
		// finalize NOW after releasing slot.inFlightPrompt so SID is never reused early!
		if finalReq && !alreadyFinal && cleanTurn {
			att.ackPendingWG.Wait()
			r.coalescer.FlushAttempt(attemptID)
			activeWorkers := att.tracker.ActiveWorkerCount()
			sessionLocked := false
			if activeWorkers > 0 {
				r.isolateAndCloseSessionIfOwnedByAttempt(attemptID, slot, sid)
				sessionLocked = true
			}
			_, _, rejCount, nonZeroCount := att.tracker.Stats()
			unresRej, unresNonZero := att.tracker.UnresolvedCounts()
			r.finalizeAttemptDurable(att, protocol.AttemptSucceeded, map[string]any{
				"state":                       string(protocol.AttemptSucceeded),
				"stopReason":                  string(acp.StopReasonEndTurn),
				"completionSource":            string(protocol.CompletionExplicitDeliver),
				"deliveryId":                  explicitDlvID,
				"sessionLocked":               sessionLocked,
				"rejectedToolCount":           rejCount,
				"nonZeroExitCount":            nonZeroCount,
				"unresolvedRejectedToolCount": unresRej,
				"unresolvedNonZeroExitCount":  unresNonZero,
			})
		}
	}
}

func (r *Runner) pruneFinalizedAttemptIfDrained(ctx context.Context, attemptID string) {
	r.mu.Lock()
	att, ok := r.attempts[attemptID]
	r.mu.Unlock()
	if !ok {
		return
	}
	att.mu.Lock()
	finalized := att.finalized
	att.mu.Unlock()
	if !finalized {
		return
	}
	select {
	case <-att.doneCh:
	default:
		return
	}
	hasUnacked, err1 := r.outbox.HasUnackedItems(ctx, attemptID)
	hasUnemitted, err2 := r.outbox.HasUnemittedDeliveriesForAttempt(ctx, attemptID)
	if err1 == nil && err2 == nil && !hasUnacked && !hasUnemitted {
		r.mu.Lock()
		if cur, exists := r.attempts[attemptID]; exists && cur == att {
			delete(r.attempts, attemptID)
		}
		r.mu.Unlock()
		r.outboxTracker.dropAttempt(attemptID)
	}
}

func (r *Runner) flushCoalescedChunk(attemptID, leaseToken string, kind protocol.EventKind, text string, meta ChunkMeta) {
	payload := map[string]any{"text": text, "unsolicited": meta.Unsolicited}
	if meta.MessageID != "" {
		payload["messageId"] = meta.MessageID
	}
	if meta.Phase != "" {
		payload["phase"] = string(meta.Phase)
	}
	_, _ = r.enqueueOutbox(context.Background(), attemptID, leaseToken, protocol.OutboxFrameEvents, map[string]any{
		"kind":       string(kind),
		"visibility": string(protocol.VisibilityRawACP),
		"actorKind":  string(protocol.ActorAgent),
		"actorId":    "acp",
		"payload":    payload,
	})
}

func (r *Runner) enqueueOutbox(
	ctx context.Context,
	attemptID, leaseToken string,
	frameType protocol.OutboxFrameType,
	payload map[string]any,
) (protocol.OutboxItem, error) {
	if ctx == nil || ctx.Err() != nil {
		ctx = context.Background()
	}
	evID := "evt_" + ulid.Make().String()
	item, err := r.outbox.Enqueue(ctx, attemptID, leaseToken, evID, frameType, payload)
	if err != nil {
		return item, err
	}
	r.wakeOutboxPump()
	return item, nil
}

func (r *Runner) wakeOutboxPump() {
	select {
	case r.outboxWakeCh <- struct{}{}:
	default:
	}
}

func (r *Runner) wakeHeartbeat() {
	select {
	case r.heartbeatWakeCh <- struct{}{}:
	default:
	}
}

func (r *Runner) wakeDeliveryRetry() {
	select {
	case r.deliveryRetryWakeCh <- struct{}{}:
	default:
	}
}

func (r *Runner) idleSweepLoop() {
	defer r.wg.Done()
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	threshold := time.Duration(r.cfg.IdleCloseSeconds) * time.Second
	for {
		select {
		case <-r.runCtx.Done():
			return
		case <-ticker.C:
			r.mu.Lock()
			ids := make([]string, 0, len(r.sessions))
			for id := range r.sessions {
				ids = append(ids, id)
			}
			r.mu.Unlock()
			now := time.Now()
			for _, id := range ids {
				r.mu.Lock()
				slot := r.sessions[id]
				r.mu.Unlock()
				if slot == nil {
					continue
				}
				slot.mu.Lock()
				idle := !slot.inFlightPrompt && slot.runtimeState == protocol.SessionLive && now.Sub(slot.lastActivityAt) >= threshold
				slot.mu.Unlock()
				if idle {
					_, _ = r.CloseSessionSafely(r.runCtx, id)
				}
			}
		}
	}
}

func (r *Runner) wsReconnectLoop() {
	defer r.wg.Done()
	delay := r.cfg.ReconnectInitialDelay
	for {
		if r.runCtx.Err() != nil {
			return
		}
		r.followPending(r.runCtx)
		err := r.connectAndServeWS(r.runCtx)
		if r.runCtx.Err() != nil {
			return
		}
		if err == nil {
			delay = r.cfg.ReconnectInitialDelay
		}
		select {
		case <-r.runCtx.Done():
			return
		case <-time.After(delay):
		}
		delay *= 2
		if delay > r.cfg.ReconnectMaxDelay {
			delay = r.cfg.ReconnectMaxDelay
		}
	}
}

func (r *Runner) connectAndServeWS(ctx context.Context) error {
	hdr := http.Header{}
	hdr.Set("X-Orbit-Machine-Id", r.cfg.MachineID)
	if strings.TrimSpace(r.cfg.BearerToken) != "" {
		hdr.Set("Authorization", "Bearer "+strings.TrimSpace(r.cfg.BearerToken))
	}

	dialCtx, cancelDial := context.WithTimeout(ctx, 10*time.Second)
	conn, _, err := websocket.Dial(dialCtx, r.currentHubWSURL(), &websocket.DialOptions{HTTPHeader: hdr})
	cancelDial()
	if err != nil {
		return err
	}
	conn.SetReadLimit(16 << 20)
	defer conn.CloseNow()

	// Build and send runner.hello
	hello := r.buildRunnerHello(ctx)
	helloBytes, err := json.Marshal(hello)
	if err != nil {
		return err
	}
	helloSentNow := time.Now()
	wctx, wcancel := context.WithTimeout(ctx, 10*time.Second)
	err = conn.Write(wctx, websocket.MessageText, helloBytes)
	wcancel()
	if err != nil {
		return err
	}

	// Read hub.welcome
	rctx, rcancel := context.WithTimeout(ctx, 10*time.Second)
	_, rawWelcome, err := conn.Read(rctx)
	rcancel()
	if err != nil {
		return err
	}
	var welcome protocol.HubWelcomeFrame
	if err := json.Unmarshal(rawWelcome, &welcome); err != nil {
		return err
	}
	if welcome.Type == protocol.RunnerMsgRPC {
		// A fenced source can request only an idempotent confirmation. Never
		// reconcile or discard a prepared generation on this short-lived link.
		var req protocol.RunnerRPCFrame
		if json.Unmarshal(rawWelcome, &req) != nil || req.Op != protocol.RPCHandoverActivate || req.Args["phase"] != "confirm" {
			return errors.New("unexpected RPC before hub.welcome")
		}
		_, err := r.primaryRPC(ctx, req)
		reply := protocol.RunnerRPCResultFrame{Type: protocol.RunnerMsgRPCResult, RequestID: req.RequestID, OK: err == nil}
		if err != nil {
			reply.Error = err.Error()
		}
		return wsjson.Write(ctx, conn, reply)
	}
	if welcome.Type != protocol.RunnerMsgHubWelcome {
		return fmt.Errorf("expected hub.welcome, got %s", welcome.Type)
	}

	// A non-retired source admits new runner handshakes only after rollback.
	if err := r.reconcilePrepared(ctx); err != nil {
		return err
	}
	// Register active WS connection + dual priority send queues (heartbeats/RPCs ahead of bulk Outbox)
	highPrioCh := make(chan []byte, 64)
	sendCh := make(chan []byte, 256)
	doneCh := make(chan struct{})
	welcomeRecvNow := time.Now()
	r.connMu.Lock()
	r.wsConn = conn
	r.wsConnEpoch++
	r.wsHighPrioCh = highPrioCh
	r.wsSendCh = sendCh
	r.wsDone = doneCh
	r.lastReportedProbes = append([]protocol.AgentProbe(nil), hello.AgentProbes...)
	if welcome.HeartbeatIntervalMs > 0 {
		r.hbPeriod = time.Duration(welcome.HeartbeatIntervalMs) * time.Millisecond
	}
	r.leaseV2Active = slices.Contains(welcome.Capabilities, protocol.RunnerCapLeaseV2)
	r.hbSentMono = map[int64]time.Time{}
	r.lastHbSentMono = time.Time{}
	r.lastHubInboundMono = welcomeRecvNow
	hbPeriod := r.hbPeriod
	r.connMu.Unlock()
	r.recordHubClockSync(welcome.ServerTime, welcome.LeaseTtlMs, helloSentNow, welcomeRecvNow)

	defer func() {
		r.connMu.Lock()
		if r.wsConn == conn {
			r.wsConn = nil
			r.wsHighPrioCh = nil
			r.wsSendCh = nil
			r.wsDone = nil
			r.leaseV2Active = false
			r.lastReportedProbes = nil
		}
		r.connMu.Unlock()
		close(doneCh)
	}()

	// Apply hub.welcome reconciliation
	for aid, ackedSeq := range welcome.Reconcile.AckedOutboxByAttempt {
		_ = r.outbox.AckUpTo(ctx, aid, ackedSeq)
		r.outboxTracker.clearOnAck(aid, ackedSeq)
		r.pruneFinalizedAttemptIfDrained(ctx, aid)
	}
	for aid, expMs := range welcome.Reconcile.LeaseExpiresByAttempt {
		r.updateAttemptLeaseFromServerWithAnchor(aid, welcome.ServerTime, expMs, helloSentNow, welcomeRecvNow)
	}
	for _, abortID := range welcome.Reconcile.AbortAttemptIDs {
		r.HandleCancel(protocol.AttemptCancelFrame{AttemptID: abortID})
	}
	for _, redeliver := range welcome.Reconcile.RedeliverApprovals {
		r.HandleApprovalDecision(redeliver)
	}
	for _, pendingBM := range welcome.Reconcile.PendingBoardMessages {
		r.HandleBoardMessage(pendingBM)
	}

	connCtx, cancelConn := context.WithCancel(ctx)
	defer cancelConn()

	var ioWG sync.WaitGroup
	// Serialized config-apply & periodic re-probe worker bound to this connection's lifecycle
	var configCh chan protocol.RunnerConfigFrame
	if r.agentMgr != nil {
		configCh = make(chan protocol.RunnerConfigFrame, 16)
		if welcome.Config != nil {
			r.agentMgr.ApplyHubConfig(*welcome.Config)
			configCh <- protocol.RunnerConfigFrame{
				Type:      protocol.RunnerMsgConfig,
				ConfigRev: welcome.Config.ConfigRev,
				Agents:    welcome.Config.Agents,
			}
		}
		ioWG.Add(1)
		go func() {
			defer ioWG.Done()
			ticker := time.NewTicker(10 * time.Minute)
			defer ticker.Stop()
			for {
				select {
				case <-connCtx.Done():
					return
				case cfg := <-configCh:
					// Drain any coalesced newer config frames queued behind cfg so we apply monotonically
					latest := cfg
					for {
						select {
						case next := <-configCh:
							if next.ConfigRev >= latest.ConfigRev {
								latest = next
							}
						default:
							goto applyLatest
						}
					}
				applyLatest:
					if applied, _ := r.agentMgr.ApplyHubConfig(protocol.RunnerConfigPayload{
						ConfigRev: latest.ConfigRev,
						Agents:    latest.Agents,
					}); !applied {
						continue
					}
					if probes, rev, fresh := r.agentMgr.ProbeAllWithRev(connCtx); fresh {
						r.syncDriversFromAgentManager(probes)
						_ = r.sendAgentsReport(probes, rev)
					}
				case <-ticker.C:
					if probes, rev, fresh := r.agentMgr.ProbeAllWithRev(connCtx); fresh {
						r.syncDriversFromAgentManager(probes)
						if !probesSemanticallyEqual(r.getLastReportedProbes(), probes) {
							_ = r.sendAgentsReport(probes, rev)
						}
					}
				}
			}
		}()
	}
	if r.quotaCollector != nil {
		if curQuotas := r.quotaCollector.Snapshot(); len(curQuotas) > 0 && !reflect.DeepEqual(curQuotas, hello.AgentQuotas) {
			r.sendQuotasReport(curQuotas)
		}
		if r.runCtx != nil && r.runCtx.Err() == nil {
			r.initialQuotaOnce.Do(func() {
				r.wg.Add(1)
				go func() {
					defer r.wg.Done()
					// Collect baseline quotas once under the Runner lifetime context so WS flaps never abort or repeat startup spawns.
					qctx, qcancel := context.WithTimeout(r.runCtx, 25*time.Second)
					defer qcancel()
					r.refreshAndReportQuotas(qctx, false)
				}()
			})
		}
	}
	// Write pump: always drain highPrioCh (heartbeats & RPC replies) ahead of bulk Outbox data frames
	ioWG.Add(1)
	go func() {
		defer ioWG.Done()
		defer cancelConn()
		writeMsg := func(msg []byte) bool {
			wctx, cancel := context.WithTimeout(connCtx, 10*time.Second)
			err := conn.Write(wctx, websocket.MessageText, msg)
			cancel()
			return err == nil
		}
		for {
			select {
			case <-connCtx.Done():
				return
			case msg := <-highPrioCh:
				if !writeMsg(msg) {
					return
				}
				continue
			default:
			}
			select {
			case <-connCtx.Done():
				return
			case msg := <-highPrioCh:
				if !writeMsg(msg) {
					return
				}
			case msg := <-sendCh:
				var outboxHdr struct {
					Type      protocol.RunnerWSMessageType `json:"type"`
					AttemptID string                       `json:"attemptId"`
				}
				if json.Unmarshal(msg, &outboxHdr) == nil &&
					outboxHdr.Type == protocol.RunnerMsgOutboxBatch &&
					r.shouldHoldOutboxForLeaseRenewal(outboxHdr.AttemptID, time.Now()) {
					r.outboxTracker.dropAttempt(outboxHdr.AttemptID)
					r.wakeHeartbeat()
					continue
				}
				if !writeMsg(msg) {
					return
				}
			}
		}
	}()

	// Heartbeat loop (started BEFORE async delivery retries so slow blob/bundle uploads never starve lease renewals)
	ioWG.Add(1)
	go func() {
		defer ioWG.Done()
		expectAck := slices.Contains(welcome.Capabilities, protocol.RunnerCapLeaseV2)
		inboundTimeout := max(2*hbPeriod+hbPeriod/2, 250*time.Millisecond)
		minWakeGap := min(max(hbPeriod/4, 25*time.Millisecond), 200*time.Millisecond)
		var deferredWakeTimer *time.Timer
		var deferredWakeCh <-chan time.Time
		defer func() {
			if deferredWakeTimer != nil {
				deferredWakeTimer.Stop()
			}
		}()
		armDeferredWake := func(d time.Duration) {
			if d <= 0 {
				d = time.Millisecond
			}
			if deferredWakeTimer == nil {
				deferredWakeTimer = time.NewTimer(d)
			} else {
				if !deferredWakeTimer.Stop() {
					select {
					case <-deferredWakeTimer.C:
					default:
					}
				}
				deferredWakeTimer.Reset(d)
			}
			deferredWakeCh = deferredWakeTimer.C
		}
		sendTick := func(manualWake bool) bool {
			// A half-open TCP connection can still accept writes into its local buffer.
			if expectAck {
				r.connMu.Lock()
				lastInbound := r.lastHubInboundMono
				lastSent := r.lastHbSentMono
				r.connMu.Unlock()
				if time.Since(lastInbound) >= inboundTimeout {
					cancelConn()
					return false
				}
				if manualWake && !lastSent.IsZero() {
					now := time.Now()
					elapsed := now.Sub(lastSent)
					if wallMs := now.UnixMilli() - lastSent.UnixMilli(); wallMs > elapsed.Milliseconds()+1000 {
						elapsed = time.Duration(wallMs) * time.Millisecond
					}
					if elapsed < minWakeGap {
						armDeferredWake(minWakeGap - elapsed)
						return true
					}
				}
			}
			deferredWakeCh = nil
			hb := r.buildHeartbeat(connCtx)
			if err := r.sendHighPrioWSJSON(hb); err != nil {
				cancelConn()
				return false
			}
			return true
		}
		ticker := time.NewTicker(hbPeriod)
		defer ticker.Stop()
		for {
			select {
			case <-connCtx.Done():
				return
			case <-ticker.C:
				if !sendTick(false) {
					return
				}
			case <-r.heartbeatWakeCh:
				if !sendTick(true) {
					return
				}
			case <-deferredWakeCh:
				deferredWakeCh = nil
				if !sendTick(true) {
					return
				}
			}
		}
	}()

	// Wake Runner-lifetime pending delivery retry worker non-blockingly so WS disconnect/reconnect
	// never stalls ioWG.Wait() behind a slow blob/bundle upload holding deliverMu.
	r.wakeDeliveryRetry()
	r.wakeOutboxPump()
	r.wakeBusSpoolDrain()

	// Read loop
	for {
		_, data, err := conn.Read(connCtx)
		if err != nil {
			break
		}
		r.connMu.Lock()
		r.lastHubInboundMono = time.Now()
		r.connMu.Unlock()
		var hdr protocol.RunnerFrameHeader
		if err := json.Unmarshal(data, &hdr); err != nil {
			continue
		}
		switch hdr.Type {
		case protocol.RunnerMsgHubMigrated:
			var f protocol.HubMigratedFrame
			if json.Unmarshal(data, &f) == nil {
				if err := r.applyHubMigration(f); err == nil {
					cancelConn()
				} else {
					fmt.Fprintf(os.Stderr, "h8o-runner: hub migration ignored: %v\n", err)
				}
			}
		case protocol.RunnerMsgAttemptDispatch:
			var f protocol.AttemptDispatchFrame
			if json.Unmarshal(data, &f) == nil {
				r.HandleDispatch(f)
			}
		case protocol.RunnerMsgAttemptCancel:
			var f protocol.AttemptCancelFrame
			if json.Unmarshal(data, &f) == nil {
				r.HandleCancel(f)
			}
		case protocol.RunnerMsgApprovalDecide:
			var f protocol.ApprovalDecisionFrame
			if json.Unmarshal(data, &f) == nil {
				r.HandleApprovalDecision(protocol.ApprovalDecisionPayload{
					ApprovalID:    f.ApprovalID,
					DecisionID:    f.DecisionID,
					AttemptID:     f.AttemptID,
					PayloadSHA256: f.PayloadSHA256,
					OptionID:      f.OptionID,
					DecidedBy:     f.DecidedBy,
					Expired:       f.Expired,
				})
			}
		case protocol.RunnerMsgBoardMessage:
			var f protocol.BoardMessageDispatchFrame
			if json.Unmarshal(data, &f) == nil {
				go r.HandleBoardMessage(f)
			}
		case protocol.RunnerMsgSessionClose:
			var f protocol.SessionCloseFrame
			if json.Unmarshal(data, &f) == nil {
				go func(wbID string) {
					_, _ = r.CloseSessionSafely(r.runCtx, wbID)
				}(f.WBSessionID)
			}
		case protocol.RunnerMsgHeartbeatAck:
			var f protocol.HubHeartbeatAckFrame
			if json.Unmarshal(data, &f) == nil {
				r.handleHubHeartbeatAck(f)
			}
		case protocol.RunnerMsgOutboxAck:
			var f protocol.HubOutboxAckFrame
			if json.Unmarshal(data, &f) == nil {
				if f.AcceptedMode == protocol.OutboxModeLateHistory {
					r.markAttemptLeaseLostByID(f.AttemptID)
				}
				_ = r.outbox.AckUpTo(ctx, f.AttemptID, f.AckedOutboxSeq)
				r.outboxTracker.clearOnAck(f.AttemptID, f.AckedOutboxSeq)
				r.pruneFinalizedAttemptIfDrained(ctx, f.AttemptID)
				r.wakeOutboxPump()
			}
		case protocol.RunnerMsgConfig:
			var f protocol.RunnerConfigFrame
			if json.Unmarshal(data, &f) == nil && configCh != nil {
				// Apply Hub config revision immediately in order, then queue serialized re-probe.
				r.agentMgr.ApplyHubConfig(protocol.RunnerConfigPayload{
					ConfigRev: f.ConfigRev,
					Agents:    f.Agents,
				})
				select {
				case configCh <- f:
				default:
					// Drop stale queued item and enqueue latest
					select {
					case <-configCh:
					default:
					}
					select {
					case configCh <- f:
					default:
					}
				}
			}
		case protocol.RunnerMsgRPC:
			var f protocol.RunnerRPCFrame
			if json.Unmarshal(data, &f) == nil {
				ioWG.Add(1)
				go func(req protocol.RunnerRPCFrame) {
					defer ioWG.Done()
					r.handleRunnerRPC(connCtx, req)
				}(f)
			}
		}
	}

	cancelConn()
	_ = conn.Close(websocket.StatusNormalClosure, "reconnect")
	ioWG.Wait()
	return nil
}

func (r *Runner) closeActiveWS(code websocket.StatusCode, reason string) {
	r.connMu.Lock()
	conn := r.wsConn
	r.connMu.Unlock()
	if conn != nil {
		_ = conn.Close(code, reason)
	}
}

func (r *Runner) sendWSJSON(v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	r.connMu.Lock()
	sendCh := r.wsSendCh
	doneCh := r.wsDone
	r.connMu.Unlock()
	if sendCh == nil || doneCh == nil {
		return errors.New("runner ws not connected")
	}
	select {
	case <-doneCh:
		return errors.New("runner ws closed")
	case sendCh <- data:
		return nil
	case <-time.After(3 * time.Second):
		return errors.New("runner ws send timeout")
	}
}

func (r *Runner) buildRunnerHello(ctx context.Context) protocol.RunnerHelloFrame {
	r.mu.Lock()
	type snapAtt struct {
		attemptID    string
		leaseToken   string
		state        protocol.AttemptState
		finalized    bool
		receivedAtMs int64
		approvals    []string
	}
	snaps := make([]snapAtt, 0, len(r.attempts))
	for _, a := range r.attempts {
		a.mu.Lock()
		s := snapAtt{
			attemptID:    a.dispatch.AttemptID,
			leaseToken:   a.dispatch.LeaseToken,
			state:        a.state,
			finalized:    a.finalized,
			receivedAtMs: a.receivedAtMs,
		}
		if !a.finalized {
			for aprID := range a.pendingApprovals {
				s.approvals = append(s.approvals, aprID)
			}
		}
		a.mu.Unlock()
		snaps = append(snaps, s)
	}
	r.mu.Unlock()

	liveAttempts := make([]protocol.LiveAttemptInfo, 0, len(snaps))
	liveApprovals := []string{}
	for _, s := range snaps {
		oldestPending := r.outbox.OldestUnackedTimestamp(ctx, s.attemptID)
		if !s.finalized {
			liveAttempts = append(liveAttempts, protocol.LiveAttemptInfo{
				AttemptID:             s.attemptID,
				LeaseToken:            s.leaseToken,
				State:                 s.state,
				RunnerReceivedAt:      s.receivedAtMs,
				OldestPendingOutboxAt: oldestPending,
			})
			liveApprovals = append(liveApprovals, s.approvals...)
			continue
		}
		// B3: Report locally finalized attempts that STILL have unacked outbox frames or unemitted
		// deliveries so Hub drains formal delivery/state instead of marking them expired on reconnect!
		hasUnacked, _ := r.outbox.HasUnackedItems(ctx, s.attemptID)
		hasUnemitted, _ := r.outbox.HasUnemittedDeliveriesForAttempt(ctx, s.attemptID)
		if hasUnacked || hasUnemitted {
			liveAttempts = append(liveAttempts, protocol.LiveAttemptInfo{
				AttemptID:             s.attemptID,
				LeaseToken:            s.leaseToken,
				State:                 s.state,
				PendingFinal:          true,
				RunnerReceivedAt:      s.receivedAtMs,
				OldestPendingOutboxAt: oldestPending,
			})
		}
	}

	handled, _ := r.outbox.ListRecentHandledApprovals(ctx, 50)
	if handled == nil {
		handled = []protocol.HandledApprovalDecision{}
	}
	resources := map[string]protocol.ResourceState{}
	if r.cfg.ResourceProbe != nil {
		resources = r.cfg.ResourceProbe(ctx)
	}

	hostname, _ := os.Hostname()
	var agentProbes []protocol.AgentProbe
	var agentQuotas []protocol.AgentQuotaSnapshot
	var configRev int64
	caps := []string{protocol.RunnerCapFSV1, protocol.RunnerCapBundleV1, protocol.RunnerCapFSPlainV1, protocol.RunnerCapLeaseV2}
	if r.inAppBundle() {
		caps = append(caps, protocol.RunnerCapAppBundle)
	}
	if r.agentMgr != nil {
		caps = append(caps, protocol.RunnerCapAgentsV1)
		agentProbes = r.agentMgr.SnapshotProbes()
		configRev = r.agentMgr.ConfigRev()
	}
	if r.quotaCollector != nil {
		caps = append(caps, protocol.RunnerCapQuotasV1)
		agentQuotas = r.quotaCollector.Snapshot()
	}
	if r.agentAuth != nil {
		caps = append(caps, protocol.RunnerCapAgentAuthV1)
	}

	busPending, outboxPending := r.outbox.sampleSpool(ctx)
	return protocol.RunnerHelloFrame{
		Type:                     protocol.RunnerMsgHello,
		ProtocolVersion:          1,
		MachineID:                r.cfg.MachineID,
		RunnerInstanceID:         r.instanceID,
		RunnerVersion:            r.cfg.RunnerVersion,
		OS:                       runtime.GOOS,
		Arch:                     runtime.GOARCH,
		Hostname:                 hostname,
		Capabilities:             caps,
		Adapters:                 r.supportedAdapters(),
		AgentProbes:              agentProbes,
		AgentQuotas:              agentQuotas,
		ConfigRev:                configRev,
		LiveAttempts:             liveAttempts,
		LivePendingApprovalIDs:   liveApprovals,
		HandledApprovalDecisions: handled,
		Resources:                resources,
		BusSpoolPending:          busPending,
		OutboxPending:            outboxPending,
	}
}

func (r *Runner) getLastReportedProbes() []protocol.AgentProbe {
	r.connMu.Lock()
	defer r.connMu.Unlock()
	return append([]protocol.AgentProbe(nil), r.lastReportedProbes...)
}

func (r *Runner) sendAgentsReport(probes []protocol.AgentProbe, configRev int64) error {
	if r.agentMgr == nil {
		return nil
	}
	err := r.sendWSJSON(protocol.RunnerAgentsReportFrame{
		Type:      protocol.RunnerMsgAgentsReport,
		MachineID: r.cfg.MachineID,
		ConfigRev: configRev,
		Agents:    probes,
	})
	if err == nil {
		r.connMu.Lock()
		r.lastReportedProbes = append([]protocol.AgentProbe(nil), probes...)
		r.connMu.Unlock()
	}
	return err
}

func (r *Runner) sendQuotasReport(quotas []protocol.AgentQuotaSnapshot) {
	if r.quotaCollector == nil {
		return
	}
	_ = r.sendWSJSON(protocol.RunnerQuotasReportFrame{
		Type:      protocol.RunnerMsgQuotasReport,
		MachineID: r.cfg.MachineID,
		Quotas:    quotas,
	})
}

func (r *Runner) sendAgentAuthUpdate(view protocol.AgentAuthSessionView) {
	if view.MachineID == "" {
		view.MachineID = r.cfg.MachineID
	}
	_ = r.sendWSJSON(protocol.RunnerAgentAuthUpdateFrame{
		Type:      protocol.RunnerMsgAgentAuthUpdate,
		MachineID: r.cfg.MachineID,
		Session:   view,
	})
}

func (r *Runner) reprobeAdapterAfterAuth(ctx context.Context, adp protocol.Adapter) (protocol.AgentProbe, bool) {
	if r.agentMgr == nil {
		return protocol.AgentProbe{}, false
	}
	// Re-probe against an exact (ConfigRev, cacheEpoch); if Hub pushed a config change or a concurrent
	// manual probe invalidated the epoch mid-probe, retry so auth is never decided from a stale snapshot.
	for attempt := 0; attempt < 3; attempt++ {
		if ctx.Err() != nil {
			return protocol.AgentProbe{}, false
		}
		probe, rev, committed := r.agentMgr.ReprobeOneFresh(ctx, adp)
		if !committed || r.agentMgr.ConfigRev() != rev {
			continue
		}
		probes := r.agentMgr.SnapshotProbes()
		r.syncDriversFromAgentManager(probes)
		_ = r.sendAgentsReport(probes, rev)
		return probe, true
	}
	return protocol.AgentProbe{}, false
}

func probesSemanticallyEqual(a, b []protocol.AgentProbe) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		x, y := a[i], b[i]
		x.ProbedAt = 0
		y.ProbedAt = 0
		if !reflect.DeepEqual(x, y) {
			return false
		}
	}
	return true
}

func (r *Runner) refreshAndReportQuotas(ctx context.Context, force bool) []protocol.AgentQuotaSnapshot {
	if r.quotaCollector == nil {
		return nil
	}
	quotas := r.quotaCollector.CollectAll(ctx, protocol.Phase1ImplementedSessionAdapters, force)
	if ctx.Err() == nil && len(quotas) > 0 {
		r.sendQuotasReport(quotas)
	}
	return quotas
}

func (r *Runner) refreshAndReportAdapterQuota(ctx context.Context, adp protocol.Adapter, force bool) []protocol.AgentQuotaSnapshot {
	if r.quotaCollector == nil {
		return nil
	}
	snap := r.quotaCollector.CollectOne(ctx, adp, force)
	quotas := []protocol.AgentQuotaSnapshot{snap}
	if ctx.Err() == nil {
		r.sendQuotasReport(quotas)
	}
	return quotas
}

func (r *Runner) handleRunnerRPC(ctx context.Context, req protocol.RunnerRPCFrame) {
	res := protocol.RunnerRPCResultFrame{
		Type:      protocol.RunnerMsgRPCResult,
		RequestID: req.RequestID,
	}

	switch req.Op {
	case protocol.RPCDiscoverNetwork:
		id, _ := req.Args["selfDiscoveryId"].(string)
		origin, _ := req.Args["selfOrigin"].(string)
		result := discovery.Discover(ctx, discovery.Options{SelfDiscoveryID: id, SelfOrigin: origin, IncludeLocal: false})
		res.OK = true
		res.Data = map[string]any{"discovery": result}
	case protocol.RPCHandoverPrepare, protocol.RPCHandoverActivate, protocol.RPCHandoverRollback:
		data, err := r.primaryRPC(ctx, req)
		if err != nil {
			res.Error = err.Error()
		} else {
			res.OK = true
			res.Data = data
		}
	case "self_update":
		if err := r.selfUpdate(ctx, req.Args); err != nil {
			res.Error = err.Error()
		} else {
			res.OK = true
			res.Data = map[string]any{"accepted": true}
		}
	case "self_update_restart":
		if err := r.prepareUpdateRestart(); err != nil {
			res.Error = err.Error()
		} else {
			res.OK = true
		}
	case "probe":
		if r.agentMgr == nil {
			res.Error = "agent manager not enabled"
		} else {
			r.agentMgr.ClearAllCapCache()
			probes, rev, fresh := r.agentMgr.ProbeAllWithRev(ctx)
			if fresh {
				r.syncDriversFromAgentManager(probes)
				r.sendAgentsReport(probes, rev)
			} else {
				probes = r.agentMgr.SnapshotProbes()
			}
			data := map[string]any{"agents": probes}
			if r.quotaCollector != nil {
				if quotas := r.quotaCollector.Snapshot(); len(quotas) > 0 {
					data["agentQuotas"] = quotas
				}
				if r.runCtx != nil && r.runCtx.Err() == nil {
					r.wg.Add(1)
					go func() {
						defer r.wg.Done()
						qctx, qcancel := context.WithTimeout(r.runCtx, 20*time.Second)
						defer qcancel()
						r.refreshAndReportQuotas(qctx, true)
					}()
				}
			}
			res.OK = true
			res.Data = data
		}

	case "probe_quotas":
		force := true
		if v, ok := req.Args["force"].(bool); ok {
			force = v
		}
		adpRaw, _ := req.Args["adapter"].(string)
		adp := protocol.Adapter(strings.TrimSpace(adpRaw))
		if adp != "" && !slices.Contains(protocol.Phase1ImplementedSessionAdapters, adp) {
			res.Error = fmt.Sprintf("unsupported adapter %q", adp)
			break
		}
		if r.quotaCollector == nil {
			res.OK = true
			res.Data = map[string]any{"agentQuotas": []protocol.AgentQuotaSnapshot{}}
		} else {
			// Return fresh snapshots directly in the RPC response; Hub persists & broadcasts once
			// without a redundant runner.quotas_report push.
			var quotas []protocol.AgentQuotaSnapshot
			if adp != "" {
				quotas = []protocol.AgentQuotaSnapshot{r.quotaCollector.CollectOne(ctx, adp, force)}
			} else {
				quotas = r.quotaCollector.CollectAll(ctx, protocol.Phase1ImplementedSessionAdapters, force)
			}
			if quotas == nil {
				quotas = []protocol.AgentQuotaSnapshot{}
			}
			res.OK = true
			res.Data = map[string]any{"agentQuotas": quotas}
		}

	case "test_agent":
		if r.agentMgr == nil {
			res.Error = "agent manager not enabled"
		} else {
			adpStr, _ := req.Args["adapter"].(string)
			probe, rev, err := r.agentMgr.TestAgent(ctx, protocol.Adapter(adpStr))
			probes := r.agentMgr.SnapshotProbes()
			if r.agentMgr.ConfigRev() == rev {
				r.syncDriversFromAgentManager(probes)
				r.sendAgentsReport(probes, rev)
			}
			res.Data = map[string]any{"probe": probe, "agents": probes}
			if err != nil {
				res.Error = err.Error()
			} else {
				res.OK = true
			}
		}

	case "install_bridge":
		if r.agentMgr == nil {
			res.Error = "agent manager not enabled"
		} else {
			adpStr, _ := req.Args["adapter"].(string)
			probe, rev, err := r.agentMgr.InstallBridge(ctx, protocol.Adapter(adpStr))
			probes := r.agentMgr.SnapshotProbes()
			if r.agentMgr.ConfigRev() == rev {
				r.syncDriversFromAgentManager(probes)
				r.sendAgentsReport(probes, rev)
			}
			res.Data = map[string]any{"probe": probe, "agents": probes}
			if err != nil {
				res.Error = err.Error()
			} else {
				res.OK = true
			}
		}

	case protocol.RunnerRPCAgentAuthStart:
		if r.agentAuth == nil {
			res.Error = "agent auth not enabled"
		} else {
			adpStr, _ := req.Args["adapter"].(string)
			methodID, _ := req.Args["methodId"].(string)
			view, err := r.agentAuth.Start(ctx, protocol.Adapter(adpStr), methodID)
			if err != nil {
				res.Error = agentAuthRPCErrorMessage(err)
				res.Data = map[string]any{"errorCode": agentAuthErrorCode(err)}
			} else {
				res.OK = true
				res.Data = map[string]any{"session": view}
			}
		}

	case protocol.RunnerRPCAgentAuthStatus:
		if r.agentAuth == nil {
			res.Error = "agent auth not enabled"
		} else {
			adpStr, _ := req.Args["adapter"].(string)
			sessionID, _ := req.Args["sessionId"].(string)
			view, err := r.agentAuth.Status(sessionID, protocol.Adapter(adpStr))
			if err != nil {
				res.Error = agentAuthRPCErrorMessage(err)
				res.Data = map[string]any{"errorCode": agentAuthErrorCode(err)}
			} else {
				res.OK = true
				res.Data = map[string]any{"session": view}
			}
		}

	case protocol.RunnerRPCAgentAuthInput:
		if r.agentAuth == nil {
			res.Error = "agent auth not enabled"
		} else {
			adpStr, _ := req.Args["adapter"].(string)
			sessionID, _ := req.Args["sessionId"].(string)
			methodID, _ := req.Args["methodId"].(string)
			code, _ := req.Args["code"].(string)
			apiKey, _ := req.Args["apiKey"].(string)
			view, err := r.agentAuth.SubmitInput(sessionID, protocol.Adapter(adpStr), protocol.SubmitAgentAuthInputRequest{
				MethodID: methodID,
				Code:     code,
				APIKey:   apiKey,
			})
			if err != nil {
				res.Error = agentAuthRPCErrorMessage(err)
				res.Data = map[string]any{"errorCode": agentAuthErrorCode(err)}
			} else {
				res.OK = true
				res.Data = map[string]any{"session": view}
			}
		}

	case protocol.RunnerRPCAgentAuthCancel:
		if r.agentAuth == nil {
			res.Error = "agent auth not enabled"
		} else {
			adpStr, _ := req.Args["adapter"].(string)
			sessionID, _ := req.Args["sessionId"].(string)
			view, err := r.agentAuth.Cancel(sessionID, protocol.Adapter(adpStr))
			if err != nil {
				res.Error = agentAuthRPCErrorMessage(err)
				res.Data = map[string]any{"errorCode": agentAuthErrorCode(err)}
			} else {
				res.OK = true
				res.Data = map[string]any{"session": view}
			}
		}

	case "list_dirs":
		pathArg, _ := req.Args["path"].(string)
		out, err := gitops.ListSubdirs(pathArg, r.effectiveBrowseRoots(req.Args), false)
		if err != nil {
			code, _ := gitops.ClassifyBrowseError(err)
			res.Error = err.Error()
			res.Data = map[string]any{"errorCode": code}
		} else {
			res.OK = true
			raw, _ := json.Marshal(out)
			_ = json.Unmarshal(raw, &res.Data)
		}

	case "check_repo":
		pathArg, _ := req.Args["path"].(string)
		out := gitops.CheckGitRepo(ctx, pathArg, r.effectiveBrowseRoots(req.Args))
		raw, _ := json.Marshal(out)
		_ = json.Unmarshal(raw, &res.Data)
		res.OK = out.Valid
		if !out.Valid {
			res.Error = out.Error
		}

	case "inspect_dir":
		pathArg, _ := req.Args["path"].(string)
		out := gitops.InspectDirectory(ctx, pathArg, r.effectiveBrowseRoots(req.Args))
		raw, _ := json.Marshal(out)
		_ = json.Unmarshal(raw, &res.Data)
		res.OK = out.Valid
		if !out.Valid {
			res.Error = out.Error
		}

	case "scan_repos":
		repos, err := gitops.ScanGitSuggestions(ctx, r.effectiveBrowseRoots(req.Args))
		if err != nil {
			res.Error = err.Error()
		} else {
			res.OK = true
			res.Data = map[string]any{"repos": repos}
		}

	case "read_folder_file":
		rootDir, _ := req.Args["rootDir"].(string)
		relPath, _ := req.Args["relPath"].(string)
		data, name, err := gitops.ReadFolderFile(rootDir, relPath, r.effectiveBrowseRoots(req.Args), 20*1024*1024)
		if err != nil {
			res.Error = err.Error()
		} else {
			res.OK = true
			res.Data = map[string]any{
				"filename":      name,
				"contentBase64": base64.StdEncoding.EncodeToString(data),
				"sizeBytes":     len(data),
			}
		}

	default:
		res.Error = fmt.Sprintf("unknown rpc op %q", req.Op)
	}

	if err := r.sendHighPrioWSJSON(res); err == nil && req.Op == "self_update_restart" && res.OK {
		r.scheduleUpdateRestart()
	}
}

func (r *Runner) effectiveBrowseRoots(args map[string]any) []string {
	if len(r.cfg.AllowedBrowseRoots) > 0 {
		return r.cfg.AllowedBrowseRoots
	}
	if rawRoots, ok := args["allowedRoots"].([]any); ok && len(rawRoots) > 0 {
		out := make([]string, 0, len(rawRoots))
		for _, item := range rawRoots {
			if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
				out = append(out, strings.TrimSpace(s))
			}
		}
		if len(out) > 0 {
			return out
		}
	}
	return r.cfg.AllowedBrowseRoots
}

func (r *Runner) buildHeartbeat(ctx context.Context) protocol.RunnerHeartbeatFrame {
	r.mu.Lock()
	type snapLease struct {
		attemptID  string
		leaseToken string
		finalized  bool
	}
	snaps := make([]snapLease, 0, len(r.attempts))
	for _, a := range r.attempts {
		a.mu.Lock()
		snaps = append(snaps, snapLease{
			attemptID:  a.dispatch.AttemptID,
			leaseToken: a.dispatch.LeaseToken,
			finalized:  a.finalized,
		})
		a.mu.Unlock()
	}
	r.mu.Unlock()

	leases := make([]protocol.LiveAttemptLease, 0, len(snaps))
	for _, s := range snaps {
		if !s.finalized {
			leases = append(leases, protocol.LiveAttemptLease{
				AttemptID:             s.attemptID,
				LeaseToken:            s.leaseToken,
				OldestPendingOutboxAt: r.outbox.OldestUnackedTimestamp(ctx, s.attemptID),
			})
			continue
		}
		if hasUnacked, _ := r.outbox.HasUnackedItems(ctx, s.attemptID); hasUnacked {
			leases = append(leases, protocol.LiveAttemptLease{
				AttemptID:             s.attemptID,
				LeaseToken:            s.leaseToken,
				OldestPendingOutboxAt: r.outbox.OldestUnackedTimestamp(ctx, s.attemptID),
			})
		}
	}

	resources := map[string]protocol.ResourceState{}
	if r.cfg.ResourceProbe != nil {
		resources = r.cfg.ResourceProbe(ctx)
	}
	busPending, outboxPending := r.outbox.sampleSpool(ctx)
	hbSeq := r.nextHeartbeatSeqAndRecordSent(time.Now())
	return protocol.RunnerHeartbeatFrame{
		Type:                   protocol.RunnerMsgHeartbeat,
		HeartbeatSeq:           hbSeq,
		MachineID:              r.cfg.MachineID,
		RunnerInstanceID:       r.instanceID,
		Adapters:               r.supportedAdapters(),
		LiveAttemptLeaseTokens: leases,
		Resources:              resources,
		BusSpoolPending:        busPending,
		OutboxPending:          outboxPending,
	}
}

func (r *Runner) failPermanentPendingDelivery(ctx context.Context, pd PendingDelivery, errorCode string, cause error) {
	r.mu.Lock()
	attFail := r.attempts[pd.AttemptID]
	r.mu.Unlock()

	leaseToken := pd.LeaseToken
	if leaseToken == "" && attFail != nil {
		leaseToken = attFail.dispatch.LeaseToken
	}
	if leaseToken == "" && pd.AttemptID != "" {
		leaseToken, _, _ = r.outbox.ReadUnacked(ctx, pd.AttemptID, 0, 1)
	}
	if pd.AttemptID != "" && leaseToken != "" {
		_, _ = r.enqueueOutbox(ctx, pd.AttemptID, leaseToken, protocol.OutboxFrameState, map[string]any{
			"state":       string(protocol.AttemptFailed),
			"errorCode":   errorCode,
			"errorDetail": cause.Error(),
		})
	}
	_ = r.outbox.MarkDeliveryEmitted(ctx, pd.DeliveryID)
	if attFail != nil {
		r.completeInMemoryFinalize(attFail, protocol.AttemptFailed)
	}
}

func (r *Runner) retryPendingDeliveries(ctx context.Context) {
	r.deliverMu.Lock()
	defer r.deliverMu.Unlock()

	list, err := r.outbox.ListUnemittedDeliveries(ctx)
	if err != nil {
		return
	}
	for _, pd := range list {
		// B12: Upload any staged blobs first before pushing / emitting.
		if err := r.uploadStagedBlobs(ctx, pd.StagedBlobs); err != nil {
			if isPermanentBundleErr(err) {
				r.failPermanentPendingDelivery(ctx, pd, "DELIVERY_BLOB_REJECTED", err)
			}
			continue
		}
		if !pd.Pushed {
			if err := r.pushDeliveryRefOrBundle(ctx, pd.ProjectID, pd.RepoRoot, pd.MirrorBarePath, pd.DeliveryID, pd.HeadSHA); err != nil {
				if isPermanentBundleErr(err) {
					// Surface permanent size/conflict failure instead of retrying forever (#8)
					r.failPermanentPendingDelivery(ctx, pd, "DELIVERY_BUNDLE_REJECTED", err)
				}
				continue
			}
			_ = r.outbox.MarkDeliveryPushed(ctx, pd.DeliveryID)
			pd.Pushed = true
		}

		r.mu.Lock()
		att := r.attempts[pd.AttemptID]
		r.mu.Unlock()

		leaseToken := pd.LeaseToken
		if leaseToken == "" && att != nil {
			leaseToken = att.dispatch.LeaseToken
		}
		if leaseToken == "" {
			leaseToken, _, _ = r.outbox.ReadUnacked(ctx, pd.AttemptID, 0, 1)
		}
		if leaseToken == "" {
			continue
		}

		dlvPayload := map[string]any{
			"deliveryId": pd.DeliveryID,
			"baseSha":    pd.ReviewBaseSHA,
			"headSha":    pd.HeadSHA,
			"gitRef":     "refs/orbit/deliveries/" + pd.DeliveryID,
			"summary":    pd.Summary,
			"manifest":   pd.Manifest,
		}

		emitFinal := false
		termState := pd.TerminalState
		if termState == "" {
			termState = protocol.AttemptSucceeded
		}
		var finalPayload map[string]any
		if pd.IsFinal {
			if att == nil {
				emitFinal = true
				finalPayload = map[string]any{
					"state":            string(termState),
					"completionSource": string(protocol.CompletionExplicitDeliver),
					"deliveryId":       pd.DeliveryID,
				}
				if termState == protocol.AttemptNeedsVerification {
					finalPayload["completionSource"] = string(protocol.CompletionPromptEndTurn)
					finalPayload["sessionLocked"] = true
					errCode := pd.TerminalErrorCode
					if errCode == "" {
						errCode = "UNRESOLVED_TOOL_FAILURE"
					}
					errDetail := pd.TerminalErrorDetail
					if errDetail == "" {
						errDetail = "本轮存在未解决的工具审批拒绝，请人工核对后再决定是否续跑"
					}
					finalPayload["errorCode"] = errCode
					finalPayload["errorDetail"] = errDetail
				}
			} else {
				snap := r.snapshotHubClockSync()
				nowCheck := time.Now()
				att.mu.Lock()
				noInFlightPrompt := att.promptReturned && att.promptAdjudicatedClean && att.inFlightPrompts == 0
				leaseLost := att.checkAndMarkLeaseLostWithSyncLocked(snap, nowCheck)
				canClaimFinal := noInFlightPrompt && !att.finalized && !att.finalizing && !leaseLost
				if canClaimFinal {
					att.finalizing = true
				}
				sid := att.providerSessionID
				slot := att.slot
				att.mu.Unlock()
				if canClaimFinal {
					emitFinal = true
					sessionLocked := false
					if termState == protocol.AttemptNeedsVerification || att.tracker.ActiveWorkerCount() > 0 {
						r.isolateAndCloseSessionIfOwnedByAttempt(pd.AttemptID, slot, sid)
						sessionLocked = true
					}
					_, _, rejCount, nonZeroCount := att.tracker.Stats()
					unresRej, unresNonZero := att.tracker.UnresolvedCounts()
					compSrc := protocol.CompletionPromptEndTurn
					att.mu.Lock()
					if att.finalRequested {
						compSrc = protocol.CompletionExplicitDeliver
					}
					att.mu.Unlock()
					finalPayload = map[string]any{
						"state":                       string(termState),
						"stopReason":                  string(acp.StopReasonEndTurn),
						"completionSource":            string(compSrc),
						"deliveryId":                  pd.DeliveryID,
						"sessionLocked":               sessionLocked,
						"rejectedToolCount":           rejCount,
						"nonZeroExitCount":            nonZeroCount,
						"unresolvedRejectedToolCount": unresRej,
						"unresolvedNonZeroExitCount":  unresNonZero,
					}
					if termState == protocol.AttemptNeedsVerification {
						errCode := pd.TerminalErrorCode
						if errCode == "" {
							errCode = "UNRESOLVED_TOOL_FAILURE"
						}
						errDetail := pd.TerminalErrorDetail
						if errDetail == "" {
							errDetail = "本轮存在未解决的工具审批拒绝，请人工核对后再决定是否续跑"
						}
						finalPayload["errorCode"] = errCode
						finalPayload["errorDetail"] = errDetail
					}
				}
			}
		}

		emitted, err := r.outbox.EmitPendingDeliveryAtomically(
			context.Background(),
			pd.DeliveryID,
			pd.AttemptID,
			leaseToken,
			"evt_"+ulid.Make().String(),
			dlvPayload,
			emitFinal,
			"evt_"+ulid.Make().String(),
			finalPayload,
		)
		if err != nil {
			if att != nil && emitFinal {
				att.mu.Lock()
				att.finalizing = false
				att.mu.Unlock()
			}
			continue
		}
		if !emitted && att != nil && emitFinal {
			att.mu.Lock()
			att.finalizing = false
			att.mu.Unlock()
		}
		if emitted {
			r.wakeOutboxPump()
		}
		if att != nil {
			if emitFinal && emitted {
				r.completeInMemoryFinalize(att, termState)
			} else {
				deliveredFP, _ := commitTreeHash(ctx, pd.RepoRoot, pd.HeadSHA)
				att.mu.Lock()
				att.hasDelivery = true
				if deliveredFP != "" {
					att.lastDeliveredFingerprint = deliveredFP
				}
				if pd.IsFinal && !(att.promptReturned && att.promptAdjudicatedClean && att.inFlightPrompts == 0) {
					att.finalRequested = true
					att.explicitFinalDeliveryID = pd.DeliveryID
				}
				att.mu.Unlock()
			}
		}
	}
}

func (r *Runner) deliveryRetryLoop() {
	defer r.wg.Done()
	deliveryRetryTicker := time.NewTicker(r.cfg.DeliveryRetryInterval)
	defer deliveryRetryTicker.Stop()
	runPass := func() {
		r.retryPendingDeliveries(r.runCtx)
		r.wakeBusSpoolDrain()
		r.wakeOutboxPump()
	}
	for {
		select {
		case <-r.runCtx.Done():
			return
		case <-r.deliveryRetryWakeCh:
			runPass()
		case <-deliveryRetryTicker.C:
			runPass()
		}
	}
}

func (r *Runner) outboxPumpLoop() {
	defer r.wg.Done()
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()

	flush := func() {
		r.connMu.Lock()
		connected := r.wsConn != nil
		connEpoch := r.wsConnEpoch
		sendCh := r.wsSendCh
		r.connMu.Unlock()
		if !connected || sendCh == nil {
			return
		}
		summaries, err := r.outbox.ListAttemptsWithUnacked(r.runCtx)
		if err != nil {
			return
		}
		minInterval := r.outboxRetransmitInterval()
		for _, s := range summaries {
			// Leave headroom in data sendCh rather than blocking the pump loop for 3s per attempt.
			if len(sendCh) >= cap(sendCh)-16 {
				break
			}
			leaseToken, items, err := r.outbox.ReadUnacked(r.runCtx, s.AttemptID, s.AckedSeq, 50)
			if err != nil || len(items) == 0 {
				continue
			}
			startSeq := items[0].OutboxSeq
			endSeq := items[len(items)-1].OutboxSeq
			now := time.Now()
			if r.shouldHoldOutboxForLeaseRenewal(s.AttemptID, now) {
				r.wakeHeartbeat()
				continue
			}
			if !r.outboxTracker.shouldSend(connEpoch, s.AttemptID, startSeq, endSeq, now, minInterval) {
				continue
			}
			var recvAt int64
			r.mu.Lock()
			if att := r.attempts[s.AttemptID]; att != nil {
				att.mu.Lock()
				recvAt = att.receivedAtMs
				att.mu.Unlock()
			}
			r.mu.Unlock()
			r.outboxTracker.markSent(connEpoch, s.AttemptID, startSeq, endSeq, now)
			if err := r.sendWSJSON(protocol.AttemptOutboxBatchFrame{
				Type:                  protocol.RunnerMsgOutboxBatch,
				AttemptID:             s.AttemptID,
				LeaseToken:            leaseToken,
				RunnerReceivedAt:      recvAt,
				OldestPendingOutboxAt: items[0].TS,
				Items:                 items,
			}); err != nil {
				r.outboxTracker.dropAttempt(s.AttemptID)
			}
		}
	}

	drainSpoolIfReady := func() {
		r.connMu.Lock()
		connected := r.wsConn != nil
		r.connMu.Unlock()
		if !connected && strings.TrimSpace(r.currentHubWSURL()) != "" {
			return
		}
		_ = r.DrainBusSpoolOnce(r.runCtx)
	}

	for {
		select {
		case <-r.runCtx.Done():
			return
		case <-r.outboxWakeCh:
			flush()
		case <-r.busSpoolWakeCh:
			drainSpoolIfReady()
		case <-ticker.C:
			flush()
		}
	}
}
