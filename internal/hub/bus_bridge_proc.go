package hub

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/oklog/ulid/v2"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

// Start connects to an external h8o-busd or launches a managed sidecar h8o-busd,
// syncs all unarchived Orbit tasks, and starts WakeClaimLoop.
// MUST be called strictly after Standby Gate passes (inside StartMaintenance).
func (b *BusBridge) Start(parentCtx context.Context) error {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	if b.started || b.stopped {
		b.mu.Unlock()
		return nil
	}
	b.started = true
	b.mu.Unlock()

	extSock := strings.TrimSpace(protocol.ExpandPath(b.cfg.BusSocketPath))
	extURL := strings.TrimSpace(b.cfg.BusHTTPURL)
	extToken := strings.TrimSpace(b.cfg.BusHTTPToken)

	var (
		sockPath           string
		baseURL            string
		token              string
		managed            bool
		cmd                *exec.Cmd
		procDone           chan struct{}
		procPID            int
		pidFile            string
		expectedInstanceID string
	)

	switch {
	case extSock != "" || extURL != "":
		sockPath = extSock
		baseURL = strings.TrimRight(extURL, "/")
		token = extToken
		httpCli, claimCli, resolvedBase := buildBusHTTPClients(sockPath, baseURL)
		b.mu.Lock()
		if b.stopped {
			b.mu.Unlock()
			return nil
		}
		b.socketPath = sockPath
		b.baseURL = resolvedBase
		b.token = token
		b.httpClient = httpCli
		b.claimClient = claimCli
		b.managed = false
		b.configured = true
		b.mu.Unlock()

		waitCtx, waitCancel := context.WithTimeout(parentCtx, busHealthWaitTimeout)
		err := b.waitReady(waitCtx, nil, "")
		waitCancel()
		if err != nil {
			b.mu.Lock()
			b.started = false
			b.enabled = false
			b.mu.Unlock()
			return err
		}

	case b.cfg.DisableAutoBus:
		return nil

	default:
		binPath, explicit := b.resolveBusBinary()
		if binPath == "" {
			// Silent no-op for unit tests where Executable/BusBin are unset.
			return nil
		}
		b.mu.Lock()
		b.configured = true
		b.mu.Unlock()
		fi, err := os.Stat(binPath)
		if err != nil || fi.IsDir() {
			if explicit {
				b.mu.Lock()
				b.started = false
				b.mu.Unlock()
				return fmt.Errorf("configured h8o-busd binary not found at %s", binPath)
			}
			b.mu.Lock()
			b.started = false
			b.mu.Unlock()
			log.Printf("hub bus: sibling h8o-busd not found at %s; session bus disabled", binPath)
			b.maybeScheduleCompanionSelfHeal(parentCtx)
			return nil
		}

		busDir := filepath.Join(b.cfg.DataDir, "busd")
		logsDir := filepath.Join(b.cfg.DataDir, "logs")
		if err := os.MkdirAll(busDir, 0o700); err != nil {
			b.mu.Lock()
			b.started = false
			b.mu.Unlock()
			return fmt.Errorf("mkdir busd dir: %w", err)
		}
		if err := os.MkdirAll(logsDir, 0o755); err != nil {
			b.mu.Lock()
			b.started = false
			b.mu.Unlock()
			return fmt.Errorf("mkdir busd logs dir: %w", err)
		}

		pidFile = filepath.Join(busDir, "busd.pid")
		var launchErr error
		sockPath, baseURL, token, cmd, procDone, procPID, expectedInstanceID, launchErr = b.launchManagedBusd(parentCtx, binPath, busDir, logsDir, pidFile)
		if launchErr != nil {
			b.mu.Lock()
			b.started = false
			b.cmd = nil
			b.procDone = nil
			b.procPID = 0
			b.pidFile = ""
			b.instanceID = ""
			b.enabled = false
			b.mu.Unlock()
			return launchErr
		}
		managed = true
	}

	b.mu.Lock()
	if b.stopped {
		b.mu.Unlock()
		if managed && cmd != nil {
			terminateBusProcess(cmd, procDone)
			removePIDFileIfMatches(pidFile, procPID)
		}
		return nil
	}
	b.enabled = true
	loopCtx, loopCancel := context.WithCancel(parentCtx)
	b.loopCancel = loopCancel
	b.loopWG.Add(2)
	if managed && procDone != nil {
		b.loopWG.Add(1)
		go func(done <-chan struct{}, genInstanceID, genPIDFile string, genPID int, cancelGen context.CancelFunc) {
			defer b.loopWG.Done()
			select {
			case <-loopCtx.Done():
				return
			case <-done:
			}
			cancelGen()
			removePIDFileIfMatches(genPIDFile, genPID)
			b.mu.Lock()
			if !b.stopped && b.procDone == done && b.instanceID == genInstanceID {
				b.enabled = false
				b.started = false
				b.cmd = nil
				b.procDone = nil
				b.procPID = 0
				b.pidFile = ""
				b.instanceID = ""
				b.loopCancel = nil
			}
			b.mu.Unlock()
			log.Printf("hub bus: managed h8o-busd exited unexpectedly (pid=%d instance_id=%q); scheduled for maintenance relaunch", genPID, genInstanceID)
		}(procDone, expectedInstanceID, pidFile, procPID, loopCancel)
	}
	b.mu.Unlock()

	// Initial mailbox state sync for all unarchived Orbit tasks + any dirty queued task syncs.
	syncCtx, syncCancel := context.WithTimeout(loopCtx, 10*time.Second)
	b.syncAllUnarchivedTasks(syncCtx)
	b.FlushDirtyTaskSyncs(syncCtx)
	if b.server != nil && b.server.store != nil {
		if mainID, err := b.server.store.GetHebi8MainTaskID(syncCtx); err == nil && mainID != "" {
			_, _ = b.server.ensureHebi8BusInboxSubscription(syncCtx)
		}
	}
	syncCancel()

	// Launch WakeClaimLoop(host_id="orbit-hub").
	go func() {
		defer b.loopWG.Done()
		b.runWakeClaimLoop(loopCtx)
	}()

	// Launch unified busd change stream watcher (meta.bus_seq -> bus.state_changed).
	go func() {
		defer b.loopWG.Done()
		b.watchBusChangesLoop(loopCtx)
	}()

	log.Printf("hub bus: connected to h8o-busd (managed=%v socket=%q url=%q pid=%d instance_id=%q)", managed, sockPath, baseURL, procPID, expectedInstanceID)
	return nil
}

func (b *BusBridge) launchManagedBusd(parentCtx context.Context, binPath, busDir, logsDir, pidFile string) (
	sockPath, baseURL, token string,
	cmd *exec.Cmd,
	procDone chan struct{},
	procPID int,
	instanceID string,
	err error,
) {
	dbPath := filepath.Join(busDir, "bus.db")
	logPath := filepath.Join(logsDir, "busd.log")

	for attempt := 0; attempt < 2; attempt++ {
		if parentCtx.Err() != nil {
			return "", "", "", nil, nil, 0, "", parentCtx.Err()
		}
		b.mu.RLock()
		stopped := b.stopped
		b.mu.RUnlock()
		if stopped {
			return "", "", "", nil, nil, 0, "", nil
		}

		sockPath = ""
		baseURL = ""
		token = ""
		instanceID = "bus_" + ulid.Make().String()

		args := []string{
			"up",
			"--db", dbPath,
			"--parent-pid", strconv.Itoa(os.Getpid()),
			"--instance-id", instanceID,
		}
		if busSupportsUnixSocket() {
			sockPath = filepath.Join(busDir, "busd.sock")
			waitLimit := 3 * time.Second
			if attempt > 0 {
				waitLimit = 1500 * time.Millisecond
			}
			waitOrReleaseStaleManagedSocket(parentCtx, sockPath, pidFile, waitLimit)
			args = append(args, "--socket", sockPath)
		} else {
			listenAddr, aErr := allocateLoopbackAddr()
			if aErr != nil {
				return "", "", "", nil, nil, 0, "", fmt.Errorf("allocate loopback port for h8o-busd: %w", aErr)
			}
			tok, tErr := randomHexToken(16)
			if tErr != nil {
				return "", "", "", nil, nil, 0, "", fmt.Errorf("generate h8o-busd token: %w", tErr)
			}
			baseURL = "http://" + listenAddr
			token = tok
			args = append(args, "--socket=", "--http-listen", listenAddr, "--http-token", tok)
		}

		logFile, oErr := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if oErr != nil {
			return "", "", "", nil, nil, 0, "", fmt.Errorf("open busd log %s: %w", logPath, oErr)
		}

		cmd = exec.Command(binPath, args...)
		cmd.Stdout = logFile
		cmd.Stderr = logFile
		if sErr := cmd.Start(); sErr != nil {
			_ = logFile.Close()
			return "", "", "", nil, nil, 0, "", fmt.Errorf("start h8o-busd (%s): %w", binPath, sErr)
		}
		_ = logFile.Close()
		procPID = cmd.Process.Pid
		_ = os.WriteFile(pidFile, []byte(strconv.Itoa(procPID)+"\n"), 0o600)
		procDone = make(chan struct{})
		go func(c *exec.Cmd, done chan struct{}) {
			_ = c.Wait()
			close(done)
		}(cmd, procDone)

		httpCli, claimCli, resolvedBase := buildBusHTTPClients(sockPath, baseURL)
		b.mu.Lock()
		if b.stopped {
			b.mu.Unlock()
			terminateBusProcess(cmd, procDone)
			removePIDFileIfMatches(pidFile, procPID)
			return "", "", "", nil, nil, 0, "", nil
		}
		b.socketPath = sockPath
		b.baseURL = resolvedBase
		b.token = token
		b.httpClient = httpCli
		b.claimClient = claimCli
		b.managed = true
		b.cmd = cmd
		b.procDone = procDone
		b.procPID = procPID
		b.pidFile = pidFile
		b.instanceID = instanceID
		b.mu.Unlock()

		waitCtx, waitCancel := context.WithTimeout(parentCtx, busHealthWaitTimeout)
		waitErr := b.waitReady(waitCtx, procDone, instanceID)
		waitCancel()
		if waitErr == nil {
			return sockPath, baseURL, token, cmd, procDone, procPID, instanceID, nil
		}

		terminateBusProcess(cmd, procDone)
		removePIDFileIfMatches(pidFile, procPID)
		err = waitErr

		// Retry once if the child exited prematurely (e.g., transient socket/port release race after a crash-restart).
		if attempt == 0 && parentCtx.Err() == nil {
			select {
			case <-procDone:
				continue
			default:
			}
		}
		return "", "", "", nil, nil, 0, "", err
	}
	return "", "", "", nil, nil, 0, "", err
}

func waitOrReleaseStaleManagedSocket(ctx context.Context, sockPath, pidFile string, maxWait time.Duration) {
	if sockPath == "" {
		return
	}
	conn, err := net.DialTimeout("unix", sockPath, 150*time.Millisecond)
	if err != nil {
		return
	}
	_ = conn.Close()

	// Probe /v1/healthz on the existing socket to identify the lingering managed busd PID.
	stalePID := 0
	probeCli, _, probeBase := buildBusHTTPClients(sockPath, "")
	probeCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	if req, rErr := http.NewRequestWithContext(probeCtx, http.MethodGet, probeBase+"/v1/healthz", nil); rErr == nil {
		if resp, dErr := probeCli.Do(req); dErr == nil {
			var h busHealthResponse
			_ = json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&h)
			_ = resp.Body.Close()
			if h.PID > 0 && h.PID != os.Getpid() {
				stalePID = h.PID
			}
		}
	}
	cancel()
	if stalePID == 0 {
		if recorded := readPIDFile(pidFile); recorded > 0 && recorded != os.Getpid() {
			stalePID = recorded
		}
	}
	if stalePID > 0 {
		_ = signalBusPIDGraceful(stalePID)
	}

	deadline := time.Now().Add(maxWait)
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			return
		}
		c, dErr := net.DialTimeout("unix", sockPath, 100*time.Millisecond)
		if dErr != nil {
			return
		}
		_ = c.Close()
		select {
		case <-ctx.Done():
			return
		case <-time.After(50 * time.Millisecond):
		}
	}
}

func readPIDFile(path string) int {
	if path == "" {
		return 0
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil || pid <= 0 {
		return 0
	}
	return pid
}

func removePIDFileIfMatches(path string, expectedPID int) {
	if path == "" || expectedPID <= 0 {
		return
	}
	if readPIDFile(path) == expectedPID {
		_ = os.Remove(path)
	}
}

func (b *BusBridge) maybeScheduleCompanionSelfHeal(parentCtx context.Context) {
	if b == nil || b.server == nil || b.server.updates == nil {
		return
	}
	b.selfHealOnce.Do(func() {
		b.server.startBG(func() {
			healCtx, cancel := context.WithTimeout(parentCtx, 60*time.Second)
			defer cancel()
			installed, err := b.server.selfHealBusBinary(healCtx)
			if err != nil {
				log.Printf("hub bus: companion h8o-busd self-heal skipped: %v", err)
				return
			}
			if !installed || parentCtx.Err() != nil {
				return
			}
			b.mu.RLock()
			stopped := b.stopped
			b.mu.RUnlock()
			if stopped {
				return
			}
			if startErr := b.Start(parentCtx); startErr != nil {
				log.Printf("hub bus: failed starting self-healed h8o-busd: %v", startErr)
			}
		})
	})
}

// Stop cancels WakeClaimLoop, waits for it to exit, and gracefully terminates the managed h8o-busd sidecar.
const (
	busChangeWaitMs         = 20000
	busChangeCoalesceWindow = 25 * time.Millisecond
)

func (b *BusBridge) waitEvents(ctx context.Context, afterSeq int64, waitMs int) (int64, error) {
	if afterSeq < 0 {
		afterSeq = 0
	}
	if waitMs < 0 {
		waitMs = 0
	}
	if waitMs > 25000 {
		waitMs = 25000
	}
	b.mu.RLock()
	cli := b.claimClient
	b.mu.RUnlock()
	if cli == nil {
		return 0, errors.New("bus bridge disabled")
	}
	q := url.Values{}
	q.Set("after_seq", strconv.FormatInt(afterSeq, 10))
	q.Set("wait_ms", strconv.Itoa(waitMs))
	var out struct {
		BusSeq int64 `json:"bus_seq"`
	}
	if err := b.doJSON(ctx, cli, http.MethodGet, "/v1/events/wait?"+q.Encode(), nil, &out); err != nil {
		return 0, err
	}
	return out.BusSeq, nil
}

func (b *BusBridge) watchBusChangesLoop(ctx context.Context) {
	if b == nil || b.server == nil {
		return
	}
	b.mu.RLock()
	afterSeq := b.lastBridgedBusSeq
	b.mu.RUnlock()
	seeded := false
	for {
		if ctx.Err() != nil {
			return
		}
		if !b.Enabled() {
			return
		}
		if !seeded {
			seq, err := b.waitEvents(ctx, 0, 0)
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				select {
				case <-ctx.Done():
					return
				case <-time.After(250 * time.Millisecond):
					continue
				}
			}
			seeded = true
			if seq > 0 && seq != afterSeq {
				if b.server.store != nil {
					ev, aErr := b.server.store.AppendGlobalEvent(ctx, protocol.EventBusStateChanged, protocol.ActorSystem, "busd", map[string]any{
						"source": "busd",
						"busSeq": seq,
					})
					if aErr != nil {
						if ctx.Err() != nil {
							return
						}
						seeded = false
						select {
						case <-ctx.Done():
							return
						case <-time.After(250 * time.Millisecond):
							continue
						}
					}
					b.server.broker.Broadcast(ev)
				}
				afterSeq = seq
				b.mu.Lock()
				if seq > b.lastBridgedBusSeq || seq < b.lastBridgedBusSeq {
					b.lastBridgedBusSeq = seq
				}
				b.mu.Unlock()
			}
		}

		nextSeq, err := b.waitEvents(ctx, afterSeq, busChangeWaitMs)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(250 * time.Millisecond):
				continue
			}
		}
		if nextSeq <= afterSeq {
			continue
		}

		// Coalesce rapid bursts within a short window before emitting a single Hub event.
		coalesceDeadline := time.Now().Add(busChangeCoalesceWindow)
		for {
			rem := time.Until(coalesceDeadline)
			if rem <= 0 {
				break
			}
			waitMs := int(rem.Milliseconds())
			if waitMs <= 0 {
				break
			}
			newerSeq, wErr := b.waitEvents(ctx, nextSeq, waitMs)
			if wErr != nil || newerSeq <= nextSeq {
				break
			}
			nextSeq = newerSeq
		}
		if ctx.Err() != nil {
			return
		}
		if b.server.store != nil {
			ev, aErr := b.server.store.AppendGlobalEvent(ctx, protocol.EventBusStateChanged, protocol.ActorSystem, "busd", map[string]any{
				"source": "busd",
				"busSeq": nextSeq,
			})
			if aErr != nil {
				if ctx.Err() != nil {
					return
				}
				select {
				case <-ctx.Done():
					return
				case <-time.After(250 * time.Millisecond):
					continue
				}
			}
			b.server.broker.Broadcast(ev)
		}
		afterSeq = nextSeq
		b.mu.Lock()
		b.lastBridgedBusSeq = nextSeq
		b.mu.Unlock()
	}
}

func (b *BusBridge) Stop() {
	if b == nil {
		return
	}
	b.mu.Lock()
	if b.stopped {
		b.mu.Unlock()
		return
	}
	b.stopped = true
	b.enabled = false
	cancel := b.loopCancel
	cmd := b.cmd
	procDone := b.procDone
	procPID := b.procPID
	pidFile := b.pidFile
	managed := b.managed
	b.cmd = nil
	b.procDone = nil
	b.procPID = 0
	b.pidFile = ""
	b.instanceID = ""
	b.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	b.loopWG.Wait()

	if managed && cmd != nil {
		terminateBusProcess(cmd, procDone)
		removePIDFileIfMatches(pidFile, procPID)
	}
}

func terminateBusProcess(cmd *exec.Cmd, procDone <-chan struct{}) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	_ = signalBusGraceful(cmd.Process)
	if procDone == nil {
		return
	}
	select {
	case <-procDone:
		return
	case <-time.After(busStopGraceTimeout):
		_ = cmd.Process.Kill()
		<-procDone
	}
}

func (b *BusBridge) resolveBusBinary() (path string, explicit bool) {
	if v := strings.TrimSpace(b.cfg.BusBin); v != "" {
		return protocol.ExpandPath(v), true
	}
	if v := strings.TrimSpace(os.Getenv("ORBIT_BUSD_BIN")); v != "" {
		return protocol.ExpandPath(v), true
	}
	if exe := strings.TrimSpace(b.cfg.Executable); exe != "" {
		return filepath.Join(filepath.Dir(exe), busBinaryName()), false
	}
	return "", false
}

func buildBusHTTPClients(sockPath, baseURL string) (*http.Client, *http.Client, string) {
	var transport *http.Transport
	resolvedBase := strings.TrimRight(baseURL, "/")
	if sockPath != "" {
		resolvedBase = "http://busd.local"
		dialer := &net.Dialer{Timeout: 3 * time.Second}
		transport = &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return dialer.DialContext(ctx, "unix", sockPath)
			},
			MaxIdleConns:       16,
			IdleConnTimeout:    60 * time.Second,
			DisableCompression: false,
			ForceAttemptHTTP2:  false,
		}
	} else {
		transport = &http.Transport{
			MaxIdleConns:    16,
			IdleConnTimeout: 60 * time.Second,
		}
	}
	httpCli := &http.Client{
		Transport: transport,
		Timeout:   10 * time.Second,
	}
	claimCli := &http.Client{
		Transport: transport,
		Timeout:   35 * time.Second,
	}
	return httpCli, claimCli, resolvedBase
}

func allocateLoopbackAddr() (string, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", err
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return addr, nil
}

func randomHexToken(numBytes int) (string, error) {
	buf := make([]byte, numBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

func (b *BusBridge) waitReady(ctx context.Context, procDone <-chan struct{}, expectedInstanceID string) error {
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()

	var lastErr error
	for {
		h, err := b.Healthz(ctx)
		if err == nil && h.Status == "ok" {
			if expectedInstanceID == "" || h.InstanceID == expectedInstanceID {
				return nil
			}
			lastErr = fmt.Errorf("stale h8o-busd instance_id %q (waiting for %q)", h.InstanceID, expectedInstanceID)
		} else {
			lastErr = err
		}
		select {
		case <-ctx.Done():
			if lastErr != nil {
				return fmt.Errorf("h8o-busd did not become healthy within %s: %w", busHealthWaitTimeout, lastErr)
			}
			return fmt.Errorf("h8o-busd did not become healthy within %s: %w", busHealthWaitTimeout, ctx.Err())
		case <-procDone:
			return fmt.Errorf("h8o-busd exited prematurely during startup (last probe err: %v)", lastErr)
		case <-ticker.C:
		}
	}
}
