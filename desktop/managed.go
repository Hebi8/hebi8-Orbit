package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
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
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/updater"
	"gopkg.in/yaml.v3"
)

// The identity pairs the PID with its OS start time to reject recycled PIDs.
type managedPID struct {
	PID      int    `json:"pid"`
	Identity string `json:"identity"`
	Version  string `json:"version,omitempty"`
}

type binaryFingerprint struct {
	path          string
	modTime, size int64
}

var binaryVersions sync.Map

func probeBinaryVersion(binPath string) string {
	info, err := os.Stat(binPath)
	if err != nil {
		return ""
	}
	key := binaryFingerprint{binPath, info.ModTime().UnixNano(), info.Size()}
	if version, ok := binaryVersions.Load(key); ok {
		return version.(string)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, binPath, "--version")
	cmd.WaitDelay = 100 * time.Millisecond
	out, err := cmd.Output()
	fields := strings.Fields(string(out))
	if err != nil || len(fields) < 2 || !strings.HasPrefix(fields[0], "h8o") {
		return ""
	}
	binaryVersions.Store(key, fields[1])
	return fields[1]
}

// RuntimeManager manages optional local h8o-hub / h8o-runner child processes
// for the desktop shell, always preferring to attach to an already-running service.
type RuntimeManager struct {
	mu                sync.Mutex
	switchMu          sync.Mutex
	pidDir            string
	desktopHelperPort int
}

func NewRuntimeManager(configDir string) *RuntimeManager {
	if configDir == "" {
		configDir = defaultConfigDir()
	}
	return &RuntimeManager{pidDir: filepath.Join(expandHome(configDir), "desktop-core")}
}

// SetDesktopHelperPort records the local loopback setup/helper server port so BuildDesktopOpenURL
// can pass ?desktopHelper=<port> to the embedded WebView for local ~/.ssh/config matching.
func (m *RuntimeManager) SetDesktopHelperPort(port int) {
	m.mu.Lock()
	m.desktopHelperPort = port
	m.mu.Unlock()
}

// DesktopHelperPort returns the recorded local loopback helper server port (0 if unset).
func (m *RuntimeManager) DesktopHelperPort() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.desktopHelperPort
}

func (m *RuntimeManager) readPID(name string) (managedPID, error) {
	var rec managedPID
	raw, err := os.ReadFile(filepath.Join(m.pidDir, name+".pid"))
	if err != nil {
		return rec, err
	}
	if err = json.Unmarshal(raw, &rec); err != nil {
		return rec, err
	}
	if rec.PID <= 1 || rec.Identity == "" {
		return rec, fmt.Errorf("invalid PID record for %s", name)
	}
	return rec, nil
}

func (m *RuntimeManager) hasManaged(name string) bool {
	rec, err := m.readPID(name)
	if err != nil {
		return false
	}
	identity, err := processIdentity(rec.PID)
	return err == nil && identity == rec.Identity
}

// Serialize PID-file transitions across client instances, including a client reopening
// while a previous instance is finishing a menu action.
func (m *RuntimeManager) lockService(name string) (*os.File, error) {
	if err := os.MkdirAll(m.pidDir, 0700); err != nil {
		return nil, err
	}
	return lockCoreFile(filepath.Join(m.pidDir, name+".lock"))
}

func (m *RuntimeManager) stopManaged(name string) error {
	_, err := m.stopManagedExcept(name, "")
	return err
}

// Compare the version under the same service lock as the stop. Another desktop
// instance may already have replaced the process while we probed the binary.
func (m *RuntimeManager) stopManagedExcept(name, keepVersion string) (bool, error) {
	lock, err := m.lockService(name)
	if err != nil {
		return false, err
	}
	defer lock.Close()
	rec, err := m.readPID(name)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if keepVersion != "" && rec.Version == keepVersion {
		return false, nil
	}
	if err = stopDetachedPID(rec); err != nil {
		return false, err
	}
	return true, os.Remove(filepath.Join(m.pidDir, name+".pid"))
}

func (m *RuntimeManager) stopOutdated(name, binary string) (bool, error) {
	binPath, err := LocateBinary(binary)
	if err != nil {
		return false, nil
	}
	version := probeBinaryVersion(binPath)
	if version == "" {
		return false, nil
	}
	return m.stopManagedExcept(name, version)
}

func (m *RuntimeManager) recordPID(name string, pid int, version string) error {
	identity, err := processIdentity(pid)
	if err != nil {
		return err
	}
	if identity == "" {
		return fmt.Errorf("%s exited before registration", name)
	}
	if err := os.MkdirAll(m.pidDir, 0700); err != nil {
		return err
	}
	file, err := os.CreateTemp(m.pidDir, name+"-")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	err = json.NewEncoder(file).Encode(managedPID{PID: pid, Identity: identity, Version: version})
	closeErr := file.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(file.Name(), filepath.Join(m.pidDir, name+".pid"))
}

func (m *RuntimeManager) startManaged(name, binPath string, args []string, logPath string) error {
	lock, err := m.lockService(name)
	if err != nil {
		return err
	}
	defer lock.Close()
	if m.hasManaged(name) {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
		return err
	}
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}

	defer logFile.Close()
	if _, err := ensureTempDir(); err != nil {
		return err
	}
	version := probeBinaryVersion(binPath)
	cmd := exec.Command(binPath, args...)
	setChildProcGroup(cmd)
	cmd.Stdout, cmd.Stderr = logFile, logFile
	cmd.Env = buildDesktopChildEnv(filepath.Dir(binPath))
	if err := cmd.Start(); err != nil {
		return err
	}
	if err := m.recordPID(name, cmd.Process.Pid, version); err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return err
	}
	go func() { _ = cmd.Wait() }()

	return nil
}

// LocalCoreRuntimeState summarizes the managed local background Core processes.
type LocalCoreRuntimeState struct {
	Running       bool `json:"running"`
	HubRunning    bool `json:"hubRunning"`
	RunnerRunning bool `json:"runnerRunning"`
}

// LocalCoreStatus reports whether the desktop-managed local Hub and/or Runner processes are running.
func (m *RuntimeManager) LocalCoreStatus() LocalCoreRuntimeState {
	if m == nil {
		return LocalCoreRuntimeState{}
	}
	hubRunning := m.hasManaged("h8o-hub")
	runnerRunning := m.hasManaged("h8o-runner-local") || m.hasManaged("h8o-runner-remote")
	return LocalCoreRuntimeState{
		Running:       hubRunning || runnerRunning,
		HubRunning:    hubRunning,
		RunnerRunning: runnerRunning,
	}
}

// ManageCore starts, restarts, or stops the local background Core services.
func (m *RuntimeManager) ManageCore(configDir, action string) error {
	return m.manageLocalCore(configDir, action)
}

// Manage the local workspace's core independently of the selected client network.
func (m *RuntimeManager) manageLocalCore(configDir, action string) error {
	m.switchMu.Lock()
	defer m.switchMu.Unlock()
	localWasRunning := m.hasManaged("h8o-hub") || m.hasManaged("h8o-runner-local")
	if action == "stop" || action == "restart" {
		for _, name := range []string{"h8o-runner-local", "h8o-runner-remote", "h8o-hub"} {
			if err := m.stopManaged(name); err != nil {
				return err
			}
		}
	}
	if action == "stop" {
		return nil
	}
	cfg, err := LoadClientConfig(configDir, "")
	if err != nil {
		return err
	}
	if cfg.Mode == "remote" && cfg.RunLocalRunner {
		if err := m.EnsureRemoteRunner(configDir); err != nil {
			return err
		}
	}
	if action == "start" || cfg.Mode != "remote" || !cfg.RunLocalRunner || localWasRunning {
		_, _, _, err = m.startOrAttachLocalLocked(context.Background(), configDir, false)
	}
	return err
}

// LocateBinary searches bundled hebi8-Orbit.app/Contents/Resources/bin, sibling dir, ~/.local/bin, Homebrew, and PATH.
// When both the bundle/sibling binary and ~/.local/bin exist, the newer version is selected.
func LocateBinary(name string) (string, error) {
	if runtime.GOOS == "windows" && !strings.HasSuffix(strings.ToLower(name), ".exe") {
		name += ".exe"
	}
	primary := []string{}
	if exe, err := os.Executable(); err == nil {
		exeDir := filepath.Dir(exe)
		primary = append(primary,
			filepath.Join(exeDir, "..", "Resources", "bin", name),
			filepath.Join(exeDir, name),
		)
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		primary = append(primary, filepath.Join(home, ".local", "bin", name))
	}
	if best, ok := updater.SelectNewerBinary(primary, probeBinaryVersion); ok {
		return best, nil
	}
	fallback := []string{}
	if runtime.GOOS == "darwin" {
		fallback = append(fallback, "/opt/homebrew/bin/"+name)
	}
	fallback = append(fallback, "/usr/local/bin/"+name)
	if best, ok := updater.SelectNewerBinary(fallback, probeBinaryVersion); ok {
		return best, nil
	}
	if found, err := exec.LookPath(name); err == nil {
		return found, nil
	}
	return "", fmt.Errorf("未找到 %s 可执行文件，请重新安装 hebi8/orbit", name)
}

func buildDesktopChildEnv(binDir string) []string {
	env := updater.SanitizeChildEnv(os.Environ())
	parts := []string{}
	add := func(d string) {
		d = strings.TrimSpace(d)
		if d == "" {
			return
		}
		for _, p := range parts {
			if p == d {
				return
			}
		}
		parts = append(parts, d)
	}
	add(binDir)
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		add(filepath.Join(home, ".local", "bin"))
		add(filepath.Join(home, ".local", "share", "fnm", "aliases", "default", "bin"))
	}
	if runtime.GOOS == "darwin" {
		add("/opt/homebrew/bin")
		add("/opt/homebrew/sbin")
	}
	add("/usr/local/bin")
	for _, p := range filepath.SplitList(os.Getenv("PATH")) {
		add(p)
	}
	newPath := strings.Join(parts, string(os.PathListSeparator))
	replaced := false
	for i, kv := range env {
		if strings.HasPrefix(kv, "PATH=") {
			env[i] = "PATH=" + newPath
			replaced = true
			break
		}
	}
	if !replaced {
		env = append(env, "PATH="+newPath)
	}
	return env
}

// StartOrAttachLocal initializes local Orbit files if needed, attaches to an existing Hub if healthy,
// or starts managed h8o-hub + h8o-runner child processes.
func (m *RuntimeManager) StartOrAttachLocal(ctx context.Context, configDir string) (hubURL, machineID string, attached bool, err error) {
	m.switchMu.Lock()
	defer m.switchMu.Unlock()
	return m.startOrAttachLocalLocked(ctx, configDir, true)
}

func (m *RuntimeManager) startOrAttachLocalLocked(ctx context.Context, configDir string, activate bool) (hubURL, machineID string, attached bool, err error) {
	if configDir == "" {
		configDir = defaultConfigDir()
	}
	expCfgDir := expandHome(configDir)
	if err := os.MkdirAll(expCfgDir, 0o700); err != nil {
		return "", "", false, err
	}

	hubPath := filepath.Join(expCfgDir, "hub.yaml")
	listenAddr := "127.0.0.1:4310"
	dataDir := expandHome("~/.local/share/hebi8-orbit")
	devToken := ""

	if raw, rErr := os.ReadFile(hubPath); rErr == nil {
		var hc hubConfigFallback
		if yaml.Unmarshal(raw, &hc) == nil {
			if strings.TrimSpace(hc.ListenAddr) != "" {
				listenAddr = strings.TrimSpace(hc.ListenAddr)
			}
			if strings.TrimSpace(hc.DataDir) != "" {
				dataDir = expandHome(hc.DataDir)
			}
			devToken = strings.TrimSpace(hc.DevToken)
		}
	}

	hubURL = "http://" + strings.TrimPrefix(strings.TrimPrefix(listenAddr, "http://"), "https://")
	machineID = defaultLocalMachineID(expCfgDir)

	if m.hasManaged("h8o-hub") {
		if _, err := m.stopOutdated("h8o-hub", "h8o-hub"); err != nil {
			return "", "", false, err
		}
	}
	if isOrbitHealthOK(ctx, hubURL) {
		attached = true
	} else {
		if _, statErr := os.Stat(hubPath); os.IsNotExist(statErr) {
			listenAddr, err = findFreeLoopbackAddr(listenAddr)
			if err != nil {
				return "", "", false, err
			}
			hubURL = "http://" + listenAddr
			devToken, err = bootstrapLocalConfig(expCfgDir, dataDir, machineID, listenAddr)
			if err != nil {
				return "", "", false, err
			}
		} else {
			if err := ensureLocalRunnerTokenAndMachine(expCfgDir, machineID); err != nil {
				return "", "", false, err
			}
		}

		if !m.hasManaged("h8o-hub") {
			hubBin, bErr := LocateBinary("h8o-hub")
			if bErr != nil {
				return "", "", false, bErr
			}
			if err := m.startManaged("h8o-hub", hubBin, []string{"--config-dir", expCfgDir}, filepath.Join(dataDir, "logs", "hub.log")); err != nil {
				return "", "", false, fmt.Errorf("启动本机服务失败: %w", err)
			}
		}
		if !waitForHealth(ctx, hubURL, 10*time.Second) {
			return "", "", false, fmt.Errorf("本机服务启动超时，请检查日志 %s", filepath.Join(dataDir, "logs", "hub.log"))
		}
	}

	if !activate {
		return hubURL, machineID, attached, m.ensureLocalRunner(expCfgDir, dataDir, machineID)
	}

	// Persist client.yaml in local mode FIRST (preserving all saved remote networks) so a save error
	// fails cleanly without stopping the previously running remote runner or leaving state inconsistent.
	existingCfg, _ := LoadClientConfig(expCfgDir, "")
	if existingCfg.PAShortcut == "" {
		existingCfg.PAShortcut = "CmdOrCtrl+Shift+O"
	}
	existingCfg.UpsertNetwork(NetworkProfile{
		ID:             "local",
		Name:           "本机工作区",
		Mode:           "local",
		HubURL:         hubURL,
		DevToken:       devToken,
		MachineID:      machineID,
		RunLocalRunner: true,
	})
	existingCfg.ActivateNetwork("local")
	if err := SaveClientConfig(expCfgDir, existingCfg); err != nil {
		return "", "", false, err
	}

	// Start local runner if not already managed and no local socket is active
	if err := m.stopManaged("h8o-runner-remote"); err != nil {
		return "", "", false, err
	}
	if err := m.ensureLocalRunner(expCfgDir, dataDir, machineID); err != nil {
		log.Printf("h8o-client: warning starting local runner: %v", err)
	}
	return hubURL, machineID, attached, nil
}

var (
	isExternalLocalRunnerSupervisedFn = detectExternalLocalRunnerSupervised
	externalSupervisorSocketWait      = 1500 * time.Millisecond
)

func detectExternalLocalRunnerSupervised() bool {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	if runtime.GOOS == "darwin" {
		if _, err := os.Stat(filepath.Join(home, "Library", "LaunchAgents", "io.github.hebi8.h8o-runner.plist")); err != nil {
			return false
		}
		out, err := exec.CommandContext(ctx, "launchctl", "print", "gui/"+strconv.Itoa(os.Getuid())+"/io.github.hebi8.h8o-runner").Output()
		if err != nil {
			return false
		}
		text := strings.ToLower(string(out))
		return !strings.Contains(text, "state = not running") || strings.Contains(text, "pid = ")
	}
	if runtime.GOOS == "linux" {
		if _, err := os.Stat(filepath.Join(home, ".config", "systemd", "user", "h8o-runner.service")); err != nil {
			return false
		}
		out, _ := exec.CommandContext(ctx, "systemctl", "--user", "is-active", "h8o-runner.service").Output()
		st := strings.TrimSpace(string(out))
		return st == "active" || st == "activating" || st == "reloading"
	}
	return false
}

func waitForSocketAlive(sockPath string, timeout time.Duration) bool {
	for deadline := time.Now().Add(timeout); sockPath != ""; time.Sleep(100 * time.Millisecond) {
		if isSocketAlive(sockPath) {
			return true
		}
		if !time.Now().Before(deadline) {
			return false
		}
	}
	return false
}

func isLocalRunnerLockHeld(dataDir, machineID string) bool {
	lockPath := filepath.Join(dataDir, "runner-"+machineID+".lock")
	if dataDir == "" || machineID == "" {
		return false
	}
	if _, err := os.Stat(lockPath); err != nil {
		return false
	}
	l, err := protocol.AcquireFileLock(lockPath)
	if err != nil {
		return errors.Is(err, protocol.ErrLockHeld)
	}
	l.Release()
	return false
}

func (m *RuntimeManager) ensureLocalRunner(expCfgDir, dataDir, machineID string) error {
	return m.ensureRunner("h8o-runner-local", dataDir, machineID, []string{"--machine-id", machineID, "--config-dir", expCfgDir})
}

func (m *RuntimeManager) ensureRunner(name, dataDir, machineID string, args []string) error {
	if m.hasManaged(name) {
		replacing, err := m.stopOutdated(name, "h8o-runner")
		if err != nil || !replacing {
			return err
		}
		// stopDetachedPID waits for exit. A draining socket must not suppress its replacement.
	} else {
		sockPath := ""
		if machineID != "" {
			sockPath = filepath.Join(dataDir, "runner-"+machineID+".sock")
			if isSocketAlive(sockPath) {
				return nil
			}
		}
		if name == "h8o-runner-local" && isExternalLocalRunnerSupervisedFn() {
			if sockPath != "" && waitForSocketAlive(sockPath, externalSupervisorSocketWait) {
				return nil
			}
			log.Printf("h8o-client: external local runner supervisor active; skipping managed child spawn")
			return nil
		}
		if machineID != "" && isLocalRunnerLockHeld(dataDir, machineID) {
			return nil
		}
	}
	runnerBin, bErr := LocateBinary("h8o-runner")
	if bErr != nil {
		return bErr
	}
	return m.startManaged(name, runnerBin, args, filepath.Join(dataDir, "logs", "runner.log"))
}

// EnsureRemoteRunner starts a managed orbit-runner for the active remote profile
// (preferring its isolated remote runner directory, falling back to legacy configDir/runner.yaml).
func (m *RuntimeManager) EnsureRemoteRunner(configDir string) error {
	if configDir == "" {
		configDir = defaultConfigDir()
	}
	expCfgDir := expandHome(configDir)
	runnerDir := expCfgDir
	if cfg, err := LoadClientConfig(expCfgDir, ""); err == nil {
		if prof, ok := cfg.FindNetworkByID(cfg.ActiveNetworkID); ok && strings.TrimSpace(prof.RunnerConfigDir) != "" {
			runnerDir = expandHome(prof.RunnerConfigDir)
		}
	}
	return m.EnsureRemoteRunnerDir(runnerDir)
}

func (m *RuntimeManager) EnsureRemoteRunnerDir(runnerDir string) error {
	runnerDir = expandHome(runnerDir)
	raw, err := os.ReadFile(filepath.Join(runnerDir, "runner.yaml"))
	if err != nil {
		return err
	}
	var rc struct {
		MachineID string `yaml:"machineId"`
		DataDir   string `yaml:"dataDir"`
	}
	if err := yaml.Unmarshal(raw, &rc); err != nil {
		return err
	}
	dataDir := expandHome(rc.DataDir)
	if dataDir == "" {
		dataDir = expandHome("~/.local/share/hebi8-orbit")
	}
	return m.ensureRunner("h8o-runner-remote", dataDir, rc.MachineID, []string{"--config-dir", runnerDir})
}

// SwitchNetwork activates a previously saved network profile (or starts local workspace for "local").
func (m *RuntimeManager) SwitchNetwork(ctx context.Context, configDir, networkID string) (NetworkProfile, error) {
	m.switchMu.Lock()
	defer m.switchMu.Unlock()
	return m.switchNetworkLocked(ctx, configDir, networkID)
}

func (m *RuntimeManager) switchNetworkLocked(ctx context.Context, configDir, networkID string) (NetworkProfile, error) {
	if configDir == "" {
		configDir = defaultConfigDir()
	}
	expCfgDir := expandHome(configDir)
	if networkID == "local" {
		hubURL, _, _, err := m.startOrAttachLocalLocked(ctx, expCfgDir, true)
		if err != nil {
			return NetworkProfile{}, err
		}
		cfg, _ := LoadClientConfig(expCfgDir, "")
		if prof, ok := cfg.FindNetworkByID("local"); ok {
			return prof, nil
		}
		return NetworkProfile{ID: "local", Name: "本机工作区", Mode: "local", HubURL: hubURL}, nil
	}

	cfg, err := LoadClientConfig(expCfgDir, "")
	if err != nil {
		return NetworkProfile{}, err
	}
	prof, ok := cfg.FindNetworkByID(networkID)
	if !ok {
		return NetworkProfile{}, fmt.Errorf("未找到目标网络配置")
	}
	if prof.Mode == "local" {
		return m.switchNetworkLocked(ctx, expCfgDir, "local")
	}
	if !isOrbitHealthOK(ctx, prof.HubURL) {
		return NetworkProfile{}, fmt.Errorf("无法连接到 %s，请确认目标网络在线", prof.HubURL)
	}
	// Persist updated client.yaml BEFORE tearing down or starting remote runner so a save error
	// never leaves the runner process inconsistent with persisted active network config.
	cfg.ActivateNetwork(prof.ID)
	if err := SaveClientConfig(expCfgDir, cfg); err != nil {
		return NetworkProfile{}, err
	}
	if err := m.stopManaged("h8o-runner-remote"); err != nil {
		return NetworkProfile{}, err
	}
	if prof.RunLocalRunner {
		rDir := prof.RunnerConfigDir
		if rDir == "" {
			rDir = expCfgDir
		}
		if rErr := m.EnsureRemoteRunnerDir(rDir); rErr != nil {
			log.Printf("h8o-client: warning starting remote runner for %s: %v", prof.ID, rErr)
		}
	}
	return prof, nil
}

// RemoveNetwork removes a saved network profile under switchMu and reconciles managed remote runner state.
func (m *RuntimeManager) RemoveNetwork(configDir, networkID string) (ClientConfig, error) {
	m.switchMu.Lock()
	defer m.switchMu.Unlock()
	if configDir == "" {
		configDir = defaultConfigDir()
	}
	expCfgDir := expandHome(configDir)
	cfg, _ := LoadClientConfig(expCfgDir, "")
	targetID := strings.TrimSpace(networkID)
	wasActive := cfg.ActiveNetworkID == targetID
	if !cfg.RemoveNetwork(targetID) {
		return cfg, fmt.Errorf("无法移除该网络配置")
	}
	if err := SaveClientConfig(expCfgDir, cfg); err != nil {
		return cfg, err
	}
	if wasActive {
		if err := m.stopManaged("h8o-runner-remote"); err != nil {
			return cfg, err
		}
		if cfg.Mode == "remote" && cfg.RunLocalRunner && cfg.ActiveNetworkID != "" {
			if rErr := m.EnsureRemoteRunner(expCfgDir); rErr != nil {
				log.Printf("h8o-client: warning restoring remote runner after network removal: %v", rErr)
			}
		}
	}
	return cfg, nil
}

// JoinResult separates client connection success from optional local runner startup status.
type JoinResult struct {
	HubURL          string
	MachineID       string
	ClientConnected bool
	RunnerStarted   bool
	RunnerError     string
}

// JoinRemote connects this desktop app (and optionally registers this machine as an execution node)
// to an existing Orbit Hub via pairing code (or plain URL only when allowCodeFree is true).
func (m *RuntimeManager) JoinRemote(ctx context.Context, configDir, rawInput string, asRunner bool) (JoinResult, error) {
	return m.joinRemote(ctx, configDir, rawInput, asRunner, false)
}

func (m *RuntimeManager) ConnectDirect(ctx context.Context, configDir, rawInput string) (JoinResult, error) {
	return m.joinRemote(ctx, configDir, rawInput, false, true)
}

func (m *RuntimeManager) joinRemote(ctx context.Context, configDir, rawInput string, asRunner, allowCodeFree bool) (JoinResult, error) {
	m.switchMu.Lock()
	defer m.switchMu.Unlock()
	if configDir == "" {
		configDir = defaultConfigDir()
	}
	expCfgDir := expandHome(configDir)
	if err := os.MkdirAll(expCfgDir, 0o700); err != nil {
		return JoinResult{}, err
	}

	hubURL, code, noRunnerHint, runnerOnlyHint, err := ParseJoinInputWithScope(rawInput)
	if err != nil {
		return JoinResult{}, err
	}
	if noRunnerHint {
		asRunner = false
	}
	if runnerOnlyHint {
		return JoinResult{}, fmt.Errorf("该邀请命令仅限终端执行节点（--runner-only）")
	}

	if code == "" {
		if !allowCodeFree {
			return JoinResult{}, fmt.Errorf("请输入配对码或完整的邀请命令")
		}
		if !isOrbitHealthOK(ctx, hubURL) {
			return JoinResult{}, fmt.Errorf("无法连接到 %s", hubURL)
		}
		existingCfg, _ := LoadClientConfig(expCfgDir, "")
		if existingCfg.PAShortcut == "" {
			existingCfg.PAShortcut = "CmdOrCtrl+Shift+O"
		}
		p := existingCfg.UpsertNetwork(NetworkProfile{
			Mode:           "remote",
			HubURL:         hubURL,
			RunLocalRunner: false,
		})
		existingCfg.ActivateNetwork(p.ID)
		if err := SaveClientConfig(expCfgDir, existingCfg); err != nil {
			return JoinResult{}, err
		}
		if err := m.stopManaged("h8o-runner-remote"); err != nil {
			return JoinResult{}, err
		}
		return JoinResult{HubURL: hubURL, ClientConnected: true}, nil
	}

	// Pairing code claim flow (server-to-Hub, no Origin header)
	hostname, _ := os.Hostname()
	proposed := sanitizeLocalID(strings.Split(hostname, ".")[0])
	if proposed == "" {
		proposed = "desktop-node"
	}
	payload := map[string]any{
		"code":       code,
		"wantRunner": asRunner,
		"wantClient": true,
		"machine": map[string]any{
			"proposedId":    proposed,
			"displayName":   proposed,
			"os":            runtime.GOOS,
			"arch":          runtime.GOARCH,
			"hostname":      hostname,
			"runnerVersion": Version,
		},
	}
	rawBody, _ := json.Marshal(payload)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, hubURL+"/api/pairing/claim", bytes.NewReader(rawBody))
	if err != nil {
		return JoinResult{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Orbit-Request", "1")

	resp, err := (&http.Client{Timeout: 15 * time.Second}).Do(req)
	if err != nil {
		return JoinResult{}, fmt.Errorf("无法连接到 %s: %w", hubURL, err)
	}
	defer resp.Body.Close()
	respBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var apiErr struct {
			Message string `json:"message"`
		}
		if json.Unmarshal(respBytes, &apiErr) == nil && apiErr.Message != "" {
			return JoinResult{}, fmt.Errorf("%s", apiErr.Message)
		}
		return JoinResult{}, fmt.Errorf("配对失败 (HTTP %d)", resp.StatusCode)
	}

	var claimed struct {
		MachineID   string `json:"machineId"`
		HubOrigin   string `json:"hubOrigin"`
		WSURL       string `json:"wsUrl"`
		RunnerToken string `json:"runnerToken"`
		ClientToken string `json:"clientToken"`
	}
	if err := json.Unmarshal(respBytes, &claimed); err != nil {
		return JoinResult{}, err
	}

	runRunner := asRunner && claimed.RunnerToken != "" && claimed.MachineID != ""
	netID := networkIDFor("remote", hubURL)
	remoteRunnerDir := ""
	if runRunner {
		remoteRunnerDir = filepath.Join(expCfgDir, "remotes", netID)
	}
	existingCfg, _ := LoadClientConfig(expCfgDir, "")
	if existingCfg.PAShortcut == "" {
		existingCfg.PAShortcut = "CmdOrCtrl+Shift+O"
	}
	savedProf := existingCfg.UpsertNetwork(NetworkProfile{
		ID:              netID,
		Mode:            "remote",
		HubURL:          hubURL,
		ClientToken:     claimed.ClientToken,
		MachineID:       claimed.MachineID,
		RunLocalRunner:  runRunner,
		RunnerConfigDir: remoteRunnerDir,
	})
	existingCfg.ActivateNetwork(savedProf.ID)
	if err := SaveClientConfig(expCfgDir, existingCfg); err != nil {
		return JoinResult{}, err
	}

	res := JoinResult{
		HubURL:          hubURL,
		MachineID:       claimed.MachineID,
		ClientConnected: true,
	}

	// Always stop any previous remote runner when switching/joining a new remote network,
	// even if the new network is client-only (runRunner == false).
	if err := m.stopManaged("h8o-runner-remote"); err != nil {
		return res, err
	}

	if runRunner {
		// Isolate remote runner credentials/config so local workspace runner.token is never overwritten!
		if mkErr := os.MkdirAll(remoteRunnerDir, 0o700); mkErr != nil {
			res.RunnerError = fmt.Sprintf("创建远程执行节点目录失败: %v", mkErr)
			return res, nil
		}
		dataDir := expandHome(filepath.Join("~/.local/share/hebi8-orbit/remotes", netID))
		if err := os.WriteFile(filepath.Join(remoteRunnerDir, "runner.token"), []byte(claimed.RunnerToken+"\n"), 0o600); err != nil {
			res.RunnerError = fmt.Sprintf("写入执行节点凭据失败: %v", err)
			return res, nil
		}
		wsURL := httpToWS(hubURL) + "/ws/runner"
		runnerDoc := map[string]any{
			"schemaVersion": 1,
			"machineId":     claimed.MachineID,
			"hubUrl":        hubURL,
			"hubWsUrl":      wsURL,
			"dataDir":       dataDir,
		}
		rawYAML, yErr := yaml.Marshal(runnerDoc)
		if yErr != nil {
			res.RunnerError = fmt.Sprintf("生成执行节点配置失败: %v", yErr)
			return res, nil
		}
		if wErr := os.WriteFile(filepath.Join(remoteRunnerDir, "runner.yaml"), rawYAML, 0o600); wErr != nil {
			res.RunnerError = fmt.Sprintf("写入 runner.yaml 失败: %v", wErr)
			return res, nil
		}
		runnerBin, bErr := LocateBinary("h8o-runner")
		if bErr != nil {
			res.RunnerError = bErr.Error()
			return res, nil
		}
		if sErr := m.startManaged("h8o-runner-remote", runnerBin, []string{"--config-dir", remoteRunnerDir}, filepath.Join(dataDir, "logs", "runner.log")); sErr != nil {
			res.RunnerError = fmt.Sprintf("启动本机执行节点失败: %v", sErr)
			return res, nil
		}
		if m.waitForRunnerOnline(ctx, hubURL, claimed.ClientToken, claimed.MachineID, 5*time.Second) {
			res.RunnerStarted = true
		} else if !m.hasManaged("h8o-runner-remote") {
			res.RunnerError = "执行节点启动后已退出，请检查日志 " + filepath.Join(dataDir, "logs", "runner.log")
		} else {
			res.RunnerStarted = false
		}
	}

	return res, nil
}

func (m *RuntimeManager) waitForRunnerOnline(ctx context.Context, hubURL, clientToken, machineID string, timeout time.Duration) bool {
	if hubURL == "" || clientToken == "" || machineID == "" {
		return false
	}
	client := originBoundHTTPClient(hubURL, 2*time.Second)
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if !m.hasManaged("h8o-runner-remote") {
			return false
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(hubURL, "/")+"/api/machines", nil)
		if err == nil {
			req.Header.Set("Authorization", "Bearer "+clientToken)
			if resp, rErr := client.Do(req); rErr == nil {
				var body struct {
					Machines []struct {
						MachineID string `json:"machineId"`
						Status    string `json:"status"`
					} `json:"machines"`
				}
				_ = json.NewDecoder(io.LimitReader(resp.Body, 1<<18)).Decode(&body)
				_ = resp.Body.Close()
				for _, mach := range body.Machines {
					if mach.MachineID == machineID && mach.Status == "online" {
						return true
					}
				}
			}
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(350 * time.Millisecond):
		}
	}
	return false
}

func originBoundHTTPClient(expectedOrigin string, timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout: timeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return fmt.Errorf("too many redirects")
			}
			if !sameOrigin(req.URL, expectedOrigin) {
				return fmt.Errorf("refusing cross-origin redirect to %s", req.URL.Host)
			}
			return nil
		},
	}
}

// BuildOpenURL exchanges stored clientToken / devToken for a 30s single-use fragment handoff URL
// for an external system browser.
func (m *RuntimeManager) BuildOpenURL(ctx context.Context, configDir, hubURL, fallbackHash string) string {
	return m.buildOpenURL(ctx, configDir, hubURL, fallbackHash, false)
}

// BuildDesktopOpenURL exchanges stored credentials for a handoff URL tagged with ?orbitDesktop=1
// so the embedded WebView knows it can invoke orbit-desktop://setup for multi-network switching.
func (m *RuntimeManager) BuildDesktopOpenURL(ctx context.Context, configDir, hubURL, fallbackHash string) string {
	return m.buildOpenURL(ctx, configDir, hubURL, fallbackHash, true)
}

// BuildDesktopDirectURL opens the WebView without waiting for a Hub round trip.
func (m *RuntimeManager) BuildDesktopDirectURL(hubURL, fallbackHash string) string {
	hubURL = strings.TrimRight(strings.TrimSpace(hubURL), "/")
	if hubURL == "" {
		return ""
	}
	base := hubURL + "/?orbitDesktop=1"
	if port := m.DesktopHelperPort(); port > 0 {
		base += "&desktopHelper=" + strconv.Itoa(port)
	}
	return base + fallbackHash
}

func (m *RuntimeManager) buildOpenURL(ctx context.Context, configDir, hubURL, fallbackHash string, forDesktop bool) string {
	hubURL = strings.TrimRight(strings.TrimSpace(hubURL), "/")
	if hubURL == "" {
		return ""
	}
	base := hubURL + "/"
	if forDesktop {
		base = m.BuildDesktopDirectURL(hubURL, "")
	}
	code, _, err := requestAuthHandoff(ctx, configDir, hubURL)
	if err != nil {
		return base + fallbackHash
	}
	return base + "#/auth/" + url.PathEscape(code)
}

// Only the one-use code crosses the loopback bridge. Saved credentials stay bound
// to the selected Hub, including on redirects.
func requestAuthHandoff(ctx context.Context, configDir, hubURL string) (string, int, error) {
	cfg, err := LoadClientConfig(configDir, hubURL)
	if err != nil {
		return "", http.StatusInternalServerError, fmt.Errorf("cannot read desktop configuration")
	}
	if !sameOriginStrings(hubURL, cfg.HubURL) || (cfg.ClientToken == "" && cfg.DevToken == "") {
		return "", http.StatusUnauthorized, fmt.Errorf("no saved credentials for this Hub")
	}
	hctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(hctx, http.MethodPost, strings.TrimRight(hubURL, "/")+"/api/auth/handoff", strings.NewReader("{}"))
	if err != nil {
		return "", http.StatusBadRequest, fmt.Errorf("invalid Hub URL")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Orbit-Request", "1")
	if cfg.ClientToken != "" {
		req.Header.Set("Authorization", "Bearer "+cfg.ClientToken)
	} else {
		req.Header.Set("X-Orbit-Dev-Token", cfg.DevToken)
	}
	resp, err := originBoundHTTPClient(hubURL, 4*time.Second).Do(req)
	if err != nil {
		if hctx.Err() == context.DeadlineExceeded {
			return "", http.StatusGatewayTimeout, fmt.Errorf("Hub handoff timed out")
		}
		return "", http.StatusBadGateway, fmt.Errorf("cannot reach Hub for handoff")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", resp.StatusCode, fmt.Errorf("Hub rejected handoff")
	}
	var out struct {
		Code string `json:"code"`
	}
	if json.NewDecoder(resp.Body).Decode(&out) != nil || out.Code == "" {
		return "", http.StatusBadGateway, fmt.Errorf("invalid Hub handoff response")
	}
	return out.Code, http.StatusOK, nil
}

// LocalAgentSummary provides fast lightweight CLI + ACP adapter availability checks for the desktop setup screen.
type LocalAgentSummary struct {
	Adapter     string `json:"adapter"`
	Name        string `json:"name"`
	CLIFound    bool   `json:"cliFound"`
	BridgeFound bool   `json:"bridgeFound"`
	Status      string `json:"status"` // ready | needs_adapter | not_installed
}

func ProbeLocalAgentsSummary() []LocalAgentSummary {
	env := buildDesktopChildEnv("")
	pathVal := ""
	for _, kv := range env {
		if strings.HasPrefix(kv, "PATH=") {
			pathVal = strings.TrimPrefix(kv, "PATH=")
			break
		}
	}
	lookOnPath := func(bin string) bool {
		for _, dir := range filepath.SplitList(pathVal) {
			if dir == "" {
				continue
			}
			full := filepath.Join(dir, bin)
			if fi, err := os.Stat(full); err == nil && !fi.IsDir() {
				return true
			}
		}
		_, err := exec.LookPath(bin)
		return err == nil
	}
	managedAdapterRoot := expandHome("~/.local/share/hebi8-orbit/acp-adapters")
	checkManagedBridge := func(adapter, binName string) bool {
		if lookOnPath(binName) {
			return true
		}
		p := filepath.Join(managedAdapterRoot, adapter, "node_modules", ".bin", binName)
		if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
			return true
		}
		return false
	}

	specs := []struct {
		adapter   string
		name      string
		cli       string
		bridgeBin string
		builtin   bool
	}{
		{"agy", "Antigravity", "agy", "", true},
		{"claude", "Claude Code", "claude", "claude-agent-acp", false},
		{"codex", "Codex", "codex", "codex-acp", false},
	}

	out := make([]LocalAgentSummary, 0, len(specs))
	for _, s := range specs {
		cliFound := lookOnPath(s.cli)
		bridgeFound := false
		if s.builtin {
			bridgeFound = cliFound
		} else {
			bridgeFound = checkManagedBridge(s.adapter, s.bridgeBin)
		}
		st := "not_installed"
		if cliFound && bridgeFound {
			st = "ready"
		} else if cliFound {
			st = "needs_adapter"
		}
		out = append(out, LocalAgentSummary{
			Adapter:     s.adapter,
			Name:        s.name,
			CLIFound:    cliFound,
			BridgeFound: bridgeFound,
			Status:      st,
		})
	}
	return out
}

func isOrbitHealthOK(ctx context.Context, hubURL string) bool {
	pctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	base := strings.TrimRight(hubURL, "/")
	client := originBoundHTTPClient(base, 2*time.Second)
	req, err := http.NewRequestWithContext(pctx, http.MethodGet, base+"/api/health", nil)
	if err != nil {
		return false
	}
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false
	}
	var doc map[string]any
	if json.NewDecoder(resp.Body).Decode(&doc) != nil {
		return false
	}
	ok, _ := doc["ok"].(bool)
	if !ok {
		return false
	}
	if svc, _ := doc["service"].(string); svc == "hebi8-orbit-hub" {
		return true
	}
	// Compatibility probe for pre-v0.3 Orbit Hubs (which returned {ok:true, version:...} without service):
	// verify /api/bootstrap responds with Orbit's JSON contract (401 ERR_UNAUTHORIZED or 200 with machines).
	if ver, _ := doc["version"].(string); strings.TrimSpace(ver) == "" {
		return false
	}
	bReq, err := http.NewRequestWithContext(pctx, http.MethodGet, base+"/api/bootstrap", nil)
	if err != nil {
		return false
	}
	bResp, err := client.Do(bReq)
	if err != nil {
		return false
	}
	defer bResp.Body.Close()
	var bDoc map[string]any
	if json.NewDecoder(io.LimitReader(bResp.Body, 1<<16)).Decode(&bDoc) != nil {
		return false
	}
	if bResp.StatusCode == http.StatusUnauthorized {
		code, _ := bDoc["code"].(string)
		return code == "ERR_UNAUTHORIZED"
	}
	if bResp.StatusCode == http.StatusOK {
		_, hasMachines := bDoc["machines"]
		return hasMachines
	}
	return false
}

func waitForHealth(ctx context.Context, hubURL string, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if isOrbitHealthOK(ctx, hubURL) {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(200 * time.Millisecond):
		}
	}
	return false
}

func findFreeLoopbackAddr(preferred string) (string, error) {
	host, portStr, err := net.SplitHostPort(preferred)
	if err != nil {
		host = "127.0.0.1"
		portStr = "4310"
	}
	basePort := 4310
	_, _ = fmt.Sscanf(portStr, "%d", &basePort)
	for p := basePort; p < basePort+25; p++ {
		addr := fmt.Sprintf("%s:%d", host, p)
		ln, err := net.Listen("tcp", addr)
		if err == nil {
			_ = ln.Close()
			return addr, nil
		}
	}
	return "", fmt.Errorf("本机端口 %d 附近均被占用，请释放端口后重试", basePort)
}

func isSocketAlive(sockPath string) bool {
	conn, err := net.DialTimeout("unix", sockPath, 300*time.Millisecond)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

func httpToWS(u string) string {
	if strings.HasPrefix(u, "https://") {
		return "wss://" + strings.TrimPrefix(u, "https://")
	}
	return "ws://" + strings.TrimPrefix(u, "http://")
}

func defaultLocalMachineID(cfgDir string) string {
	if raw, err := os.ReadFile(filepath.Join(cfgDir, "machines.yaml")); err == nil {
		var m struct {
			Machines map[string]struct {
				Transport string `yaml:"transport"`
			} `yaml:"machines"`
		}
		if yaml.Unmarshal(raw, &m) == nil {
			for id, info := range m.Machines {
				if info.Transport == "local_ws" {
					return id
				}
			}
		}
	}
	h, _ := os.Hostname()
	id := sanitizeLocalID(strings.Split(h, ".")[0])
	if id == "" {
		return "local-node"
	}
	return id
}

func sanitizeLocalID(s string) string {
	s = strings.TrimSpace(s)
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
			b.WriteRune(r)
		case r == ' ' || r == '.':
			b.WriteByte('-')
		}
	}
	return strings.Trim(b.String(), "-")
}

func randomHex(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func bootstrapLocalConfig(cfgDir, dataDir, machineID, listenAddr string) (string, error) {
	devToken, err := randomHex(24)
	if err != nil {
		return "", err
	}
	origin := "http://" + listenAddr
	hubDoc := map[string]any{
		"schemaVersion":            1,
		"workspaceName":            "Home LAN",
		"listenAddr":               listenAddr,
		"dataDir":                  dataDir,
		"configDir":                cfgDir,
		"hubOrigin":                origin,
		"devToken":                 devToken,
		"ryugiBin":                 "ryugi",
		"ryugiPort":                27329,
		"ryugiPollIntervalSeconds": 6,
	}
	rawHub, _ := yaml.Marshal(hubDoc)
	if err := os.WriteFile(filepath.Join(cfgDir, "hub.yaml"), rawHub, 0o600); err != nil {
		return "", err
	}
	if err := ensureLocalRunnerTokenAndMachine(cfgDir, machineID); err != nil {
		return "", err
	}
	projPath := filepath.Join(cfgDir, "projects.yaml")
	if _, err := os.Stat(projPath); os.IsNotExist(err) {
		rawProj := []byte("schemaVersion: 1\nprojects: {}\n")
		if err := os.WriteFile(projPath, rawProj, 0o644); err != nil {
			return "", err
		}
	}
	return devToken, nil
}

// ensureLocalRunnerTokenAndMachine ensures local runner.token and machines.yaml are mutually consistent
// without ever overwriting existing multi-machine definitions or agent configs in machines.yaml (#1, #15).
func ensureLocalRunnerTokenAndMachine(cfgDir, machineID string) error {
	machPath := filepath.Join(cfgDir, "machines.yaml")
	tokPath := filepath.Join(cfgDir, "runner.token")

	rawMachBytes, machReadErr := os.ReadFile(machPath)
	if machReadErr != nil && !os.IsNotExist(machReadErr) {
		return fmt.Errorf("read machines.yaml: %w", machReadErr)
	}
	machExists := machReadErr == nil

	rawTokBytes, tokReadErr := os.ReadFile(tokPath)
	if tokReadErr != nil && !os.IsNotExist(tokReadErr) {
		return fmt.Errorf("read runner.token: %w", tokReadErr)
	}
	existingTok := strings.TrimSpace(string(rawTokBytes))
	tokExists := tokReadErr == nil && existingTok != ""

	// Preserve existing runner.token if present; otherwise mint a fresh one.
	runnerToken := existingTok
	if runnerToken == "" {
		var err error
		runnerToken, err = randomHex(24)
		if err != nil {
			return err
		}
	}
	sum := sha256.Sum256([]byte(runnerToken))
	tokenHash := "sha256:" + hex.EncodeToString(sum[:])

	caps := []string{"primary-dev", "linux-" + runtime.GOARCH}
	if runtime.GOOS == "darwin" {
		caps = []string{"macos-env", "primary-dev"}
	}

	var doc map[string]any
	if machExists {
		if err := yaml.Unmarshal(rawMachBytes, &doc); err != nil {
			return fmt.Errorf("parse existing machines.yaml: %w", err)
		}
	}
	if doc == nil {
		doc = map[string]any{"schemaVersion": 1}
	}
	machinesMap, ok := doc["machines"].(map[string]any)
	if !ok || machinesMap == nil {
		machinesMap = map[string]any{}
		doc["machines"] = machinesMap
	}

	yamlDirty := !machExists
	if existingNode, ok := machinesMap[machineID].(map[string]any); ok && existingNode != nil {
		curHash, _ := existingNode["tokenHash"].(string)
		if strings.TrimSpace(curHash) != tokenHash {
			existingNode["tokenHash"] = tokenHash
			machinesMap[machineID] = existingNode
			yamlDirty = true
		}
	} else {
		machinesMap[machineID] = map[string]any{
			"displayName":  machineID,
			"transport":    "local_ws",
			"tokenHash":    tokenHash,
			"capabilities": caps,
		}
		yamlDirty = true
	}

	if yamlDirty {
		rawMach, err := yaml.Marshal(doc)
		if err != nil {
			return err
		}
		if err := os.WriteFile(machPath, rawMach, 0o644); err != nil {
			return err
		}
	}
	if !tokExists {
		if err := os.WriteFile(tokPath, []byte(runnerToken+"\n"), 0o600); err != nil {
			return err
		}
	}
	return nil
}
