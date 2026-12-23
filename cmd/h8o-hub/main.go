package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/handover"
	"github.com/Hebi8/hebi8-Orbit/internal/hub"
	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
	"github.com/Hebi8/hebi8-Orbit/internal/updater"
	"github.com/Hebi8/hebi8-Orbit/web"
)

// Version metadata injected via -ldflags at release time.
var (
	Version   = "0.2.0-dev"
	Commit    = "none"
	BuildDate = "unknown"
)

func main() {
	if len(os.Args) >= 2 && os.Args[1] == "passkey-setup" {
		if err := runPasskeySetupCLI(context.Background(), os.Args[2:], os.Stdout, os.Stderr); err != nil {
			fmt.Fprintf(os.Stderr, "h8o-hub passkey-setup: %v\n", err)
			os.Exit(1)
		}
		return
	}
	var (
		handoverPointer   = flag.String("handover-pointer", "", "standby generation decision file")
		configDir         = flag.String("config-dir", "~/.config/hebi8-orbit", "directory containing hub.yaml, machines.yaml, projects.yaml")
		hubConfigPath     = flag.String("hub-config", "", "explicit path to hub.yaml (overrides --config-dir/hub.yaml)")
		dataDir           = flag.String("data-dir", "", "override data directory (default from hub.yaml or ~/.local/share/hebi8-orbit)")
		listenAddr        = flag.String("listen", "", "override listen address (default 127.0.0.1:4310)")
		hubOrigin         = flag.String("hub-origin", "", "override allowed browser Origin")
		devOpen           = flag.Bool("dev-open", false, "allow unauthenticated loopback access for local development")
		devToken          = flag.String("dev-token", "", "loopback X-Orbit-Dev-Token for local CLI/testing")
		ryugiBin          = flag.String("ryugi-bin", "", "override ryugi CLI executable path")
		ryugiServerHome   = flag.String("ryugi-server-home", "", "override RYUGI_SERVER_HOME for isolated sidecar state")
		ryugiPort         = flag.Int("ryugi-port", -1, "override ryugi server port (0 = default)")
		ryugiPublicOrigin = flag.String("ryugi-public-origin", "", "override public origin for ryugi Open URLs")
		ryugiPollSec      = flag.Int("ryugi-poll-seconds", -1, "override ryugi polling interval seconds (0 disables background poller)")
		busBin            = flag.String("bus-bin", "", "override h8o-busd executable path")
		busSocket         = flag.String("bus-socket", "", "connect to an external h8o-busd Unix domain socket")
		busURL            = flag.String("bus-url", "", "connect to an external h8o-busd HTTP base URL")
		busToken          = flag.String("bus-token", "", "Bearer token for external h8o-busd")
		disableBus        = flag.Bool("disable-bus", false, "disable automatic h8o-busd sidecar hosting")
		parentPID         = flag.Int("parent-pid", 0, "optional parent PID to watch; exits cleanly if parent disappears")
		showVersion       = flag.Bool("version", false, "print h8o-hub version and exit")
	)
	restartDelay := flag.Duration("update-restart-delay", 0, "internal update restart delay")
	flag.Parse()
	if *restartDelay > 0 {
		time.Sleep(*restartDelay)
	}

	if *showVersion {
		fmt.Printf("h8o-hub %s (commit=%s built=%s)\n", Version, Commit, BuildDate)
		return
	}

	origExe, exeErr := updater.ResolveExecutable("")
	if exeErr != nil {
		origExe, _ = os.Executable()
	}

	expConfigDir := protocol.ExpandPath(*configDir)
	if *handoverPointer == "" {
		pointer := filepath.Join(expConfigDir, handover.Pointer)
		if raw, e := os.ReadFile(pointer); e == nil {
			expConfigDir = filepath.Join(string(raw), "config")
			*handoverPointer = pointer
		} else if !os.IsNotExist(e) {
			log.Fatal(e)
		}
	}
	cfgPath := *hubConfigPath
	if cfgPath == "" || *handoverPointer != "" {
		cfgPath = filepath.Join(expConfigDir, "hub.yaml")
	}

	cfg, err := protocol.LoadHubConfig(cfgPath)
	if err != nil {
		log.Fatalf("load hub config: %v", err)
	}
	cfg.ConfigDir = expConfigDir
	if *dataDir != "" && *handoverPointer == "" {
		cfg.DataDir = *dataDir
	}
	if *listenAddr != "" {
		cfg.ListenAddr = *listenAddr
	}
	if *hubOrigin != "" {
		cfg.HubOrigin = *hubOrigin
	}
	if *devOpen {
		cfg.DevOpen = true
	}
	if *devToken != "" {
		cfg.DevToken = *devToken
	}
	if *ryugiBin != "" {
		cfg.RyugiBin = *ryugiBin
	}
	if *ryugiServerHome != "" {
		cfg.RyugiServerHome = *ryugiServerHome
	}
	if *ryugiPort >= 0 {
		cfg.RyugiPort = *ryugiPort
	}
	if *ryugiPublicOrigin != "" {
		cfg.RyugiPublicOrigin = *ryugiPublicOrigin
	}
	if *ryugiPollSec >= 0 {
		cfg.RyugiPollIntervalSeconds = *ryugiPollSec
	}
	if *busBin != "" {
		cfg.BusBin = *busBin
	}
	if *busSocket != "" {
		cfg.BusSocketPath = *busSocket
	}
	if *busURL != "" {
		cfg.BusHTTPURL = *busURL
	}
	if *busToken != "" {
		cfg.BusHTTPToken = *busToken
	}
	if *disableBus {
		cfg.DisableAutoBus = true
	}

	cfg.DataDir = protocol.ExpandPath(cfg.DataDir)
	cfg.RyugiServerHome = protocol.ExpandPath(cfg.RyugiServerHome)
	cfg.BusBin = protocol.ExpandPath(cfg.BusBin)
	cfg.BusSocketPath = protocol.ExpandPath(cfg.BusSocketPath)

	// Unconditionally enforce loopback-only listenAddr (even when --dev-open is set)
	if err := hub.ValidateListenAddr(cfg); err != nil {
		log.Fatalf("invalid hub listen configuration: %v", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	var updateRestart atomic.Bool
	defer stop()

	if *parentPID > 0 {
		protocol.StartParentWatchdog(ctx, *parentPID, func() {
			log.Printf("h8o-hub: parent pid %d exited; shutting down", *parentPID)
			stop()
		})
	}

	hubLock, err := protocol.AcquireFileLock(filepath.Join(cfg.DataDir, "hub.lock"))
	if err != nil {
		log.Fatalf("h8o-hub single-instance lock: %v", err)
	}
	defer hubLock.Release()

	if handover.IsRetired(cfg.DataDir) {
		var decision handover.Decision
		raw, e := os.ReadFile(filepath.Join(cfg.DataDir, handover.Retired))
		if e != nil {
			log.Fatal(e)
		}
		if e = json.Unmarshal(raw, &decision); e != nil {
			log.Fatal(e)
		}
		if decision.RunnerOnly && decision.Capability != "" {
			if e = serveRetiredRelay(ctx, cfg, decision); e != nil {
				log.Fatal(e)
			}
			return
		}
		if e = decision.Replay(ctx, cfg.DataDir); e != nil {
			log.Print(e)
		}
		if ctx.Err() == nil {
			resumeDemotedRunner(cfg.DataDir, origExe)
		}
		log.Print("primary generation retired")
		return
	}
	if cfg.DevOpen {
		log.Printf("WARNING: h8o-hub running with --dev-open (development only)")
	}

	dbPath := filepath.Join(cfg.DataDir, "orbit.sqlite")
	st, err := store.Open(ctx, dbPath)
	if err != nil {
		log.Fatalf("open sqlite store %s: %v", dbPath, err)
	}
	var closeStoreOnce sync.Once
	closeStore := func() {
		closeStoreOnce.Do(func() { _ = st.Close() })
	}
	defer closeStore()

	webFS, err := web.DistFS()
	if err != nil {
		log.Fatalf("load embedded web fs: %v", err)
	}

	sourceRunnerDir := expConfigDir
	if *handoverPointer != "" {
		raw, e := os.ReadFile(filepath.Join(filepath.Dir(expConfigDir), "runner-directory"))
		if e != nil {
			log.Fatal(e)
		}
		sourceRunnerDir = string(raw)
	}
	srv, err := hub.NewServer(ctx, hub.ServerOptions{
		HubConfig:       cfg,
		HubVersion:      Version,
		Executable:      origExe,
		Restart:         func() { updateRestart.Store(true); stop() },
		SourceRunnerDir: sourceRunnerDir,
		Store:           st,
		WebFS:           webFS,
		BusBin:          cfg.BusBin,
		BusSocketPath:   cfg.BusSocketPath,
		BusHTTPURL:      cfg.BusHTTPURL,
		BusHTTPToken:    cfg.BusHTTPToken,
		DisableAutoBus:  cfg.DisableAutoBus,
	})
	if err != nil {
		log.Fatalf("init hub server: %v", err)
	}

	var pollerWG sync.WaitGroup
	pollerCtx, cancelPoller := context.WithCancel(ctx)
	discID, err := st.EnsureDiscoveryID(ctx)
	if err != nil {
		log.Fatal(err)
	}
	gate := handover.Standby{Dir: filepath.Dir(expConfigDir), Pointer: *handoverPointer, DB: st.ReadDB(), DiscoveryID: discID}
	pollerWG.Add(1)
	go func() {
		defer pollerWG.Done()
		for !gate.Active() {
			if _, err := os.Stat(filepath.Join(gate.Dir, "discard")); err == nil {
				stop()
				return
			}
			select {
			case <-pollerCtx.Done():
				return
			case <-time.After(100 * time.Millisecond):
			}
		}
		if cfg.RyugiPollIntervalSeconds > 0 {
			srv.RyugiBridge().StartPoller(pollerCtx, &pollerWG)
		}
		srv.StartMaintenance(pollerCtx, &pollerWG)
		srv.RyugiBridge().EnsureActiveBindingsRegistered(pollerCtx)
	}()

	httpServer := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           gate.Handler(srv.Handler()),
		ReadHeaderTimeout: 10 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		log.Printf("h8o-hub listening on http://%s (data=%s, devOpen=%v)", cfg.ListenAddr, cfg.DataDir, cfg.DevOpen)
		if err := httpServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case <-srv.Demoted():
		resumeDemotedRunner(cfg.DataDir, origExe)
		log.Print("Hub handover complete")
	case <-ctx.Done():
		log.Printf("h8o-hub shutting down...")
	case err := <-errCh:
		if err != nil {
			cancelPoller()
			srv.Shutdown()
			pollerWG.Wait()
			log.Fatalf("http server failed: %v", err)
		}
	}

	cancelPoller()
	srv.Shutdown()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	if err := httpServer.Shutdown(shutdownCtx); err != nil {
		fmt.Fprintf(os.Stderr, "http shutdown error: %v\n", err)
	}
	cancel()
	pollerWG.Wait()
	closeStore()
	hubLock.Release()
	if updateRestart.Load() {
		if code := updater.RestartUpdatedProcess(origExe, os.Args[1:]); code != 0 {
			os.Exit(code)
		}
	}
}

func serveRetiredRelay(ctx context.Context, cfg protocol.HubConfig, decision handover.Decision) error {
	st, err := store.OpenReadOnly(ctx, filepath.Join(cfg.DataDir, "orbit.sqlite"))
	if err != nil {
		return err
	}
	defer st.Close()
	relay, err := hub.NewRetiredRelay(ctx, cfg, st, decision)
	if err != nil {
		return err
	}
	defer relay.Shutdown()
	listener := &http.Server{Addr: cfg.ListenAddr, Handler: relay.Handler(), ReadHeaderTimeout: 10 * time.Second}
	errCh := make(chan error, 1)
	go func() { errCh <- listener.ListenAndServe() }()
	log.Printf("retired Hub awaiting Runner confirmation on %s", cfg.ListenAddr)
	select {
	case <-relay.Demoted():
		log.Print("retired Hub handover confirmed")
	case <-ctx.Done():
	case err := <-errCh:
		return err
	}
	return listener.Close()
}

// The local Runner normally follows its existing socket. When it was offline,
// launch it with the durable migrated config. Its usual file lock serializes
// concurrent service-manager starts.
func resumeDemotedRunner(dir, origExe string) {
	raw, err := os.ReadFile(filepath.Join(dir, handover.Retired))
	if err != nil {
		log.Print(err)
		return
	}
	var d handover.Decision
	if err = json.Unmarshal(raw, &d); err != nil {
		log.Print(err)
		return
	}
	if !d.StartRunner {
		return
	}
	bin := "h8o-runner"
	if origExe != "" {
		p := filepath.Join(filepath.Dir(origExe), bin)
		if _, e := os.Stat(p); e == nil {
			bin = p
		}
	}
	cmd := exec.Command(bin, "--config-dir", d.SourceRunnerDir, "--machine-id", d.SourceMachineID)
	cmd.Stderr = os.Stderr
	if err = cmd.Start(); err != nil {
		log.Printf("start demoted runner: %v", err)
		return
	}
	_ = cmd.Process.Release()
	d.StartRunner = false
	if err = d.Save(dir); err != nil {
		log.Print(err)
	}
}
