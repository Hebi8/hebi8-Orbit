package runner

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"github.com/Hebi8/hebi8-Orbit/internal/gitops"
	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	acp "github.com/coder/acp-go-sdk"
	"github.com/coder/websocket"
	"github.com/oklog/ulid/v2"
	"log/slog"
	"net/http"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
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
	CancelSyncWait              time.Duration
	CancelDrainTimeout          time.Duration
	ChunkCoalesceWindow         time.Duration
	DefaultSwarmIdleTimeout     time.Duration
	DeliveryRetryInterval       time.Duration
	OutboxRetransmitMinInterval time.Duration
	IdleCloseSeconds            int
	ReconnectInitialDelay       time.Duration
	ReconnectMaxDelay           time.Duration
	ResourcePollInterval        time.Duration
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
	drainingDone         chan struct{}
	drainingSID          acp.SessionId
	delegateToken        string
	orbitMCPAttached     bool
	orbitMCPServerName   string
	attachedMCPHash      string
	lastTitle            string
	lastTitleAt          int64
	lastReportedTitle    string
	locked               bool
	lastActivityAt       time.Time
}

type sessionTitleTarget struct {
	TaskID      string
	WBSessionID string
	Adapter     protocol.Adapter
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
	kind          protocol.ApprovalKind
	payloadSHA256 string
	options       []protocol.ApprovalOption
	ch            chan protocol.ApprovalDecisionPayload
	resolvedCh    chan protocol.ApprovalState
	writeMeta     PermissionWriteMeta
	hasWriteMeta  bool
	elicitSchema  *acp.ElicitationSchema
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
	sessionResetReason       protocol.SessionResetReason
	appliedMode              string
	promptReturned           bool
	promptAdjudicatedClean   bool
	promptSent               bool
	inFlightPrompts          int
	lastStopReason           acp.StopReason
	usageUpdated             bool
	receivedOutputFrame      bool
	lastMsgStepID            string
	lastMsgStepText          string
	lastStepWasMessage       bool
	commandsMu               sync.Mutex
	liveCommandsSeen         bool
	sessionTitle             string
	sessionTitleAt           int64
	promptDoneCh             chan struct{}
	promptErr                error
	cancelRequested          bool
	promptGraceExpired       bool
	cancelIsolation          sync.Once
	tokenUsage               *protocol.TokenUsage
	hasDelivery              bool
	lastDeliveredFingerprint string
	finalRequested           bool
	explicitFinalDeliveryID  string
	finalizing               bool
	finalized                bool
	heldResources            []string
	reservedWorker           bool
	reservedWorkerAdapter    protocol.Adapter
	tracker                  *ActiveSwarmTracker
	pendingApprovals         map[string]*pendingApprovalHandle
	ackPendingWG             sync.WaitGroup
	steeringQueue            []protocol.AttemptInjectFrame
	steeringSeen             map[string]bool
	steeringDraining         bool
	steeringDone             chan struct{}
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

func (att *attemptContext) cloneTokenUsage() *protocol.TokenUsage {
	att.mu.Lock()
	defer att.mu.Unlock()
	if att.tokenUsage == nil {
		return nil
	}
	usage := *att.tokenUsage
	return &usage
}

// normalizePromptUsage converts an ACP Usage report to non-overlapping uncached TokenUsage counters.
// Adapters differ on whether InputTokens already excludes cache read/write tokens; when TotalTokens
// is reported and cache tokens are present, subtract cache tokens only when the total confirms overlap.
func normalizePromptUsage(u *acp.Usage) protocol.TokenUsage {
	if u == nil {
		return protocol.TokenUsage{}
	}
	clamp := func(v int64) int64 {
		if v < 0 {
			return 0
		}
		return v
	}
	in := clamp(u.InputTokens)
	out := clamp(u.OutputTokens)
	tot := clamp(u.TotalTokens)
	var cr, cw, th int64
	if u.CachedReadTokens != nil {
		cr = clamp(*u.CachedReadTokens)
	}
	if u.CachedWriteTokens != nil {
		cw = clamp(*u.CachedWriteTokens)
	}
	if u.ThoughtTokens != nil {
		th = clamp(*u.ThoughtTokens)
	}
	if tot > 0 && (cr > 0 || cw > 0) {
		switch {
		case in < cr || in+cr+cw+out == tot || in+cr+cw+out+th == tot:
			// InputTokens already excludes cache tokens.
		case in >= cr+cw && (in+out == tot || in+out+th == tot):
			in -= cr + cw
		case cr > 0 && in >= cr && (in+cw+out == tot || in+cw+out+th == tot):
			in -= cr
		}
	}
	return protocol.TokenUsage{
		Input:       in,
		Output:      out,
		CachedRead:  cr,
		CachedWrite: cw,
		Thought:     th,
	}
}

func (r *Runner) recordPromptUsage(att *attemptContext, u *acp.Usage) {
	if u == nil {
		return
	}
	norm := normalizePromptUsage(u)
	att.mu.Lock()
	if att.tokenUsage == nil {
		att.tokenUsage = &protocol.TokenUsage{}
	}
	total := att.tokenUsage
	total.Input += norm.Input
	total.Output += norm.Output
	total.CachedRead += norm.CachedRead
	total.CachedWrite += norm.CachedWrite
	total.Thought += norm.Thought
	snapshot := *total
	att.mu.Unlock()
	if err := r.outbox.updatePendingUsage(context.Background(), att.dispatch.AttemptID, &snapshot); err != nil {
		slog.Error("persist pending delivery usage", "attempt", att.dispatch.AttemptID, "err", err)
	}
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
	mcpNameSecret              []byte
	mcpCatalog                 mcpCatalog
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
	bgMgr        *BgJobManager
	httpClient   *http.Client
	bundleClient *http.Client
	deliverMu    sync.Mutex

	mu                sync.Mutex
	sessions          map[string]*sessionSlot
	slotMeta          map[string]liveSlotMeta
	attempts          map[string]*attemptContext
	sessionOwner      map[acp.SessionId]string
	sessionTask       map[acp.SessionId]sessionTitleTarget
	drainingSIDs      map[acp.SessionId]bool
	usageBySession    map[acp.SessionId]int64
	pendingCommands   map[acp.SessionId][]acp.AvailableCommand
	pendingTitles     map[acp.SessionId]string
	delegateTokens    map[string]*delegateTokenEntry
	resourceLocks     map[string]string                     // resourceName -> attemptID
	inPlaceActive     map[string]map[string]*attemptContext // canonical in-place dir -> attemptID -> attemptContext
	cancelledAttempts map[string]bool                       // B10: attemptID cancelled before/during dispatch
	reservedWorkers   int                                   // S1: atomic hard-cap reservation for global MaxLiveWorkers
	reservedByAdapter map[protocol.Adapter]int

	meshMu       sync.RWMutex
	meshHandlers map[protocol.MeshStreamKind]MeshStreamHandler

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
	const (
		defaultCancelSyncWait     = 1200 * time.Millisecond
		defaultCancelDrainTimeout = 12 * time.Second
	)
	if cfg.CancelDrainTimeout <= 0 {
		cfg.CancelDrainTimeout = defaultCancelDrainTimeout
	}
	if cfg.CancelSyncWait <= 0 {
		cfg.CancelSyncWait = defaultCancelSyncWait
	}
	if cfg.CancelSyncWait > cfg.CancelDrainTimeout {
		cfg.CancelSyncWait = cfg.CancelDrainTimeout
	}
	for _, drv := range drivers {
		if agyDrv, ok := drv.(*AgyAcpDriver); ok {
			agyDrv.SetCancelDrainTimeout(cfg.CancelDrainTimeout)
		}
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
	if cfg.ResourcePollInterval <= 0 {
		cfg.ResourcePollInterval = 1 * time.Second
	}
	if cfg.PermissionPolicy == nil {
		cfg.PermissionPolicy = defaultPermissionPolicy
	}
	if len(cfg.SupportedAdapters) == 0 {
		derived := make([]protocol.Adapter, 0, len(drivers))
		for _, a := range protocol.Phase1ImplementedSessionAdapters {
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

	var mcpNameSecret []byte
	if tok := strings.TrimSpace(cfg.BearerToken); tok != "" {
		mcpNameSecret = []byte(tok)
	} else {
		mcpNameSecret = make([]byte, 32)
		_, _ = rand.Read(mcpNameSecret)
	}

	r := &Runner{
		cfg:                    cfg,
		hubHTTPURL:             cfg.HubHTTPURL,
		hubWSURL:               cfg.HubWSURL,
		instanceID:             "run_" + ulid.Make().String(),
		mcpNameSecret:          mcpNameSecret,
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
		sessionTask:            map[acp.SessionId]sessionTitleTarget{},
		drainingSIDs:           map[acp.SessionId]bool{},
		usageBySession:         map[acp.SessionId]int64{},
		pendingCommands:        map[acp.SessionId][]acp.AvailableCommand{},
		pendingTitles:          map[acp.SessionId]string{},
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
	r.bgMgr = newBgJobManager(r)
	r.coalescer = NewChunkCoalescer(cfg.ChunkCoalesceWindow, r.flushCoalescedChunk)
	r.registerDefaultMeshHandlers()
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

	if r.cfg.DataDir != "" && r.cfg.SocketPath != "" && r.cfg.SocketPath != "none" {
		_, _ = EnsureAgyBridgeDir(r.cfg.DataDir, r.resolveOrbitBinaryPath())
	}

	if r.cfg.SocketPath != "" && r.cfg.SocketPath != "none" {
		sockSrv, err := startLocalSocketServer(r.cfg.SocketPath, r.HandleLocalDeliver, r.HandleLocalDelegate, r.HandleAgyHookDrain, r.HandleLocalBg)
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
	if r.bgMgr != nil {
		r.bgMgr.CancelAll("runner shutting down")
	}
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
		// closeAllDrivers runs after wg.Wait, which includes the prompt goroutines.
		if drv, ok := a.driver.(*AgyAcpDriver); ok {
			drv.stopPrompts()
		}
		if a.cancelFn != nil {
			a.cancelFn()
		}
		a.mu.Unlock()
	}

	r.closeActiveWS(websocket.StatusGoingAway, "runner shutting down")
	r.wg.Wait()
	if r.bgMgr != nil {
		r.bgMgr.Wait()
	}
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
