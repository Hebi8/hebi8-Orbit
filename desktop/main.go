package main

import (
	"context"
	_ "embed"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/speech"
	"github.com/Hebi8/hebi8-Orbit/internal/updater"
	"github.com/Hebi8/hebi8-Orbit/web"
	"github.com/egoist/mygo"
)

// Version metadata injected via -ldflags at release time.
var (
	Version   = "0.2.0-dev"
	Commit    = "none"
	BuildDate = "unknown"
)

//go:embed setup.html
var setupHTML []byte

//go:embed appicon.png
var appIconPNG []byte

func main() {
	if len(os.Args) > 1 && os.Args[1] == "--update-helper" {
		if err := updater.RunDesktopUpdateHelper(os.Args[2:]); err != nil {
			log.Print(err)
		}
		return
	}
	var (
		urlFlag     = flag.String("url", "", "Hub URL override (e.g. https://orbit.example.ts.net)")
		configDir   = flag.String("config-dir", "", "hebi8/orbit config directory (default ~/.config/hebi8-orbit)")
		forceSetup  = flag.Bool("setup", false, "open the Hub connection setup screen")
		showVersion = flag.Bool("version", false, "print h8o-client version and exit")
	)
	flag.Parse()
	if _, err := ensureTempDir(); err != nil {
		log.Printf("h8o-client: temporary directory: %v", err)
	}

	if *showVersion {
		fmt.Printf("h8o-client %s (commit=%s built=%s)\n", Version, Commit, BuildDate)
		return
	}

	cfg, err := LoadClientConfig(*configDir, *urlFlag)
	if err != nil {
		log.Printf("h8o-client: warning loading config: %v", err)
	}

	runtimeMgr := NewRuntimeManager(*configDir)

	var mu sync.RWMutex
	currentHubURL := cfg.HubURL
	currentMode := cfg.Mode

	getHubURL := func() string {
		mu.RLock()
		defer mu.RUnlock()
		return currentHubURL
	}
	setHubState := func(u, mode string) {
		mu.Lock()
		currentHubURL = u
		currentMode = mode
		mu.Unlock()
	}

	// Dedicated loopback workbench gateway (separate listener/origin from setupOrigin).
	distFS, dErr := web.DistFS()
	if dErr != nil {
		log.Printf("h8o-client: embedded web dist unavailable: %v", dErr)
	}
	gwCacheBase := expandHome(*configDir)
	if gwCacheBase == "" {
		gwCacheBase = defaultConfigDir()
	}
	speechMgr := speech.NewManager()
	defer speechMgr.Close()

	gateway, err := NewLoopbackGateway(LoopbackGatewayOptions{
		CacheDir:          filepath.Join(gwCacheBase, "cache"),
		PortFile:          filepath.Join(gwCacheBase, "gateway-port"),
		DistFS:            distFS,
		GetSetupPort:      runtimeMgr.DesktopHelperPort,
		GetLocalMachineID: func(hubURL string) string { return resolveLocalRunnerMachineID(*configDir, hubURL) },
		SpeechManager:     speechMgr,
	})
	if err != nil {
		log.Fatalf("h8o-client: start loopback gateway: %v", err)
	}
	defer gateway.Close()

	// Loopback setup and desktop helper endpoints.
	bridge := newDesktopBridge(*configDir, runtimeMgr, getHubURL)
	bridge.workbenchOrigin = gateway.Origin()
	setHubState = func(u, mode string) {
		var latest ClientConfig
		var hasLatest bool
		if u != "" {
			if loaded, lErr := LoadClientConfig(*configDir, *urlFlag); lErr == nil && sameOriginStrings(loaded.HubURL, u) {
				latest = loaded
				hasLatest = true
			}
		}
		mu.Lock()
		currentHubURL = u
		currentMode = mode
		tok := ""
		isDevToken := false
		if u != "" {
			src := ClientConfig{}
			if hasLatest {
				src = latest
			} else if sameOriginStrings(cfg.HubURL, u) {
				src = cfg
			}
			if src.ClientToken != "" {
				tok = src.ClientToken
				isDevToken = false
			} else if src.DevToken != "" {
				tok = src.DevToken
				isDevToken = true
			}
		}
		gateway.SetTargetWithCred(u, tok, mode, isDevToken)
		mu.Unlock()
	}
	bridge.gateway = gateway
	bridge.speechMgr = speechMgr

	setupOrigin, closeSetupSrv, err := startSetupServer(bridge, func() string {
		mu.RLock()
		defer mu.RUnlock()
		return currentMode
	}, setHubState)
	if err != nil {
		log.Fatalf("h8o-client: start setup server: %v", err)
	}
	defer closeSetupSrv()

	initialURL := setupOrigin + "/"
	if *forceSetup {
		// Initialize gateway target even when --setup forces initial navigation so reopen works.
		if cfg.HubURL != "" {
			setHubState(cfg.HubURL, cfg.Mode)
		}
	} else {
		if cfg.HubURL == "" {
			// Fresh machine: quickly check if an Orbit network already exists on Tailscale.
			// If a remote Orbit Hub is found, open the setup screen so the user can join it directly
			// (avoiding accidental split-brain standalone Hubs); otherwise launch zero-fork locally.
			disc := DiscoverNetworks(context.Background(), false, 1800*time.Millisecond)
			hasRemote := false
			for _, h := range disc.Hubs {
				if !h.IsSelf && h.Via == "tailscale" {
					hasRemote = true
					break
				}
			}
			if !hasRemote {
				if hubURL, _, _, sErr := runtimeMgr.StartOrAttachLocal(context.Background(), *configDir); sErr == nil && hubURL != "" {
					setHubState(hubURL, "local")
					initialURL = gateway.BootURL("/")
				} else if sErr != nil {
					log.Printf("h8o-client: auto-start local hub unavailable (%v); showing setup screen", sErr)
				}
			}
		} else if cfg.Mode == "remote" {
			setHubState(cfg.HubURL, "remote")
			initialURL = gateway.BootURL("/")
			if cfg.RunLocalRunner {
				go func() {
					runtimeMgr.switchMu.Lock()
					defer runtimeMgr.switchMu.Unlock()
					if rErr := runtimeMgr.EnsureRemoteRunner(*configDir); rErr != nil {
						log.Printf("h8o-client: warning restoring remote runner: %v", rErr)
					}
				}()
			}
		} else {
			if cfg.Mode == "local" {
				// Always check local Hub & local Runner independently (even if Hub is already attached).
				if hubURL, _, _, sErr := runtimeMgr.StartOrAttachLocal(context.Background(), *configDir); sErr == nil {
					setHubState(hubURL, "local")
				} else {
					setHubState(cfg.HubURL, "local")
				}
			} else {
				setHubState(cfg.HubURL, cfg.Mode)
			}
			initialURL = gateway.BootURL("/")
		}
	}

	mygo.BindAs("OrbitDesktop", bridge)
	mygo.App.SetName("hebi8/orbit")
	mygo.App.SetVersion(Version)
	if runtime.GOOS == "darwin" {
		mygo.App.OnWindowAllClosed(func() {})
	}

	var mainWin *mygo.Window
	var readyMu sync.Mutex
	var appReady bool
	var pendingNotifHash string

	openMainWindow := func(targetURL string) {
		if mainWin != nil {
			mainWin.Show()
			mainWin.Focus()
			if targetURL != "" {
				_ = mainWin.Page().LoadURL(targetURL)
			}
			return
		}
		w := mygo.NewWindow(mygo.WindowOptions{
			Title: "hebi8/orbit",
			URL:   targetURL,
			// The active Hub can change without recreating the window. Each binding checks the live origin.
			Page:            mygo.PageOptions{TrustedOrigins: []string{"*"}},
			Width:           1360,
			Height:          860,
			MinWidth:        960,
			MinHeight:       620,
			TitleBarStyle:   mygo.TitleBarHiddenInset,
			BackgroundColor: "light-dark(#f6f8fb, #10141c)",
		})
		_ = w.SetIcon(appIconPNG)
		mainWin = w

		page := w.Page()
		page.SetPermissionHandler(func(req mygo.PermissionRequest) bool {
			return allowDesktopPagePermission(req, gateway.Origin())
		})
		notifyDownload := func(d *mygo.Download) {
			script := desktopDownloadScript(d)
			mygo.RunOnMain(func() {
				_, _ = page.Eval(script)
			})
		}
		page.OnWillDownload(func(e *mygo.DownloadEvent) {
			// Keep mygo's unique Downloads path. An empty path cancels before OnDownloadDone.
			if e.Path == "" {
				notifyDownload(&mygo.Download{Path: e.SuggestedName, Err: fmt.Errorf("无法访问下载文件夹")})
			}
		})
		page.OnDownloadDone(notifyDownload)
		// Hand off IDE deep-links (cursor://, vscode://, zed://, antigravity://) and cross-origin URLs
		// (e.g. Ryugi :8443 canvases) natively via OS shell with zero browser prompt friction.
		page.OnWillNavigate(func(e *mygo.NavigateEvent) {
			if strings.HasPrefix(e.URL, "orbit-desktop://setup") {
				e.PreventDefault()
				target := setupOrigin + "/"
				if u, pErr := url.Parse(e.URL); pErr == nil && u.RawQuery != "" {
					target = setupOrigin + "/?" + u.RawQuery
				}
				_ = page.LoadURL(target)
				return
			}
			if extURL, ok := resolveGatewayArmExternalURL(e.URL, gateway.Origin(), getHubURL()); ok {
				e.PreventDefault()
				go func(target string) {
					if err := openExternal(target); err != nil {
						log.Printf("h8o-client: open external arm %s: %v", target, err)
					}
				}(extURL)
				return
			}
			if sameOriginStrings(e.URL, gateway.Origin()) {
				return
			}
			if ShouldOpenExternally(e.URL, getHubURL(), setupOrigin) {
				e.PreventDefault()
				go func(target string) {
					if err := openExternal(target); err != nil {
						log.Printf("h8o-client: open external %s: %v", target, err)
					}
				}(e.URL)
			}
		})
		page.SetWindowOpenHandler(func(req mygo.WindowOpenRequest) *mygo.WindowOptions {
			if opts := resolveDesktopSurfaceWindowOptions(req, gateway.Origin(), getHubURL()); opts != nil {
				return opts
			}
			target := strings.TrimSpace(req.URL)
			if target != "" {
				if extURL, ok := resolveGatewayArmExternalURL(target, gateway.Origin(), getHubURL()); ok {
					target = extURL
				}
				go func(t string) {
					if err := openExternal(t); err != nil {
						log.Printf("h8o-client: open external popup %s: %v", t, err)
					}
				}(target)
			}
			return nil
		})
		page.OnDidFailLoad(func(loadErr *mygo.LoadError) {
			if shouldFallbackToSetupOnLoadFail(loadErr, page.URL(), setupOrigin, getHubURL()) {
				log.Printf("h8o-client: load failed while unpaired (%v); falling back to setup screen", loadErr)
				_ = page.LoadURL(setupOrigin + "/")
			} else if loadErr != nil {
				log.Printf("h8o-client: transient load error ignored while paired (%v)", loadErr)
			}
		})
		w.OnClose(func(_ *mygo.CloseEvent) {
			speechMgr.CancelActive()
			mainWin = nil
		})
	}

	navigateWorkbenchHash := func(hash string) {
		mygo.App.Focus()
		hub := getHubURL()
		if hub == "" {
			openMainWindow(setupOrigin + "/")
			return
		}
		var page *mygo.Page
		if mainWin != nil {
			page = mainWin.Page()
		}
		sameActive := page != nil && (sameOriginStrings(page.URL(), hub) || sameOriginStrings(page.URL(), gateway.Origin()))
		if sameActive {
			openMainWindow("")
			fragment, _ := json.Marshal(hash)
			_, _ = page.Eval("window.location.hash = " + string(fragment))
			return
		}
		openMainWindow(gateway.BootURL("/" + hash))
	}

	bridge.onNavigateHash = func(hash string) {
		readyMu.Lock()
		ready := appReady
		if !ready {
			pendingNotifHash = hash
		}
		readyMu.Unlock()
		if !ready {
			return
		}
		mygo.RunOnMain(func() {
			navigateWorkbenchHash(hash)
		})
	}
	mygo.App.OnNotificationClick(bridge.handleNotificationClick)

	watchCtx, stopWatch := context.WithCancel(context.Background())
	defer stopWatch()
	mygo.App.WhenReady(func() {
		if err := installBundledCLI(); err != nil {
			log.Printf("h8o-client: CLI link: %v", err)
		}
		go watchMigrationFrames(watchCtx, *configDir)
		mygo.App.SetMenu(buildAppMenuWithGateway(*configDir, runtimeMgr, getHubURL, setupOrigin, gateway, func() *mygo.Window { return mainWin }, openMainWindow))
		readyMu.Lock()
		appReady = true
		launchHash := pendingNotifHash
		pendingNotifHash = ""
		readyMu.Unlock()
		startURL := initialURL
		if launchHash != "" && getHubURL() != "" {
			startURL = gateway.BootURL("/" + launchHash)
		}
		openMainWindow(startURL)
		// A local Runner persists hub.migrated in client.yaml. Follow that change
		// while the WebView is open, preserving the current page fragment.
		go func() {
			ticker := time.NewTicker(2 * time.Second)
			defer ticker.Stop()
			for {
				select {
				case <-watchCtx.Done():
					return
				case <-ticker.C:
				}
				updated, err := LoadClientConfig(*configDir, *urlFlag)
				if err != nil || !safeMigrationURL(updated.HubURL) || sameOriginStrings(updated.HubURL, getHubURL()) {
					continue
				}
				if !isOrbitHealthOK(context.Background(), updated.HubURL) {
					continue
				}
				fragment := ""
				mygo.RunOnMain(func() {
					if mainWin != nil {
						if pageURL, err := url.Parse(mainWin.Page().URL()); err == nil && pageURL.Fragment != "" {
							fragment = "#" + pageURL.Fragment
						}
					}
				})
				mygo.RunOnMain(func() {
					if sameOriginStrings(updated.HubURL, getHubURL()) {
						return
					}
					setHubState(updated.HubURL, updated.Mode)
					if mainWin != nil {
						_ = mainWin.Page().LoadURL(gateway.BootURL("/" + fragment))
					}
				})
			}
		}()

		// Best-effort global shortcut to summon Orbit straight to PA
		if sc := strings.TrimSpace(cfg.PAShortcut); sc != "" {
			if err := mygo.GlobalShortcut.Register(sc, func() {
				hub := getHubURL()
				target := setupOrigin + "/"
				if hub != "" {
					target = gateway.BootURL("/#/hebi8")
				}
				mygo.App.Focus()
				openMainWindow(target)
			}); err != nil {
				log.Printf("h8o-client: global shortcut %q unavailable: %v", sc, err)
			}
		}
	})

	mygo.App.OnActivate(func(hasVisibleWindows bool) {
		if !hasVisibleWindows {
			hub := getHubURL()
			if hub != "" {
				openMainWindow(gateway.BootURL("/"))
			} else {
				openMainWindow(setupOrigin + "/")
			}
		}
	})

	if err := mygo.App.Run(); err != nil {
		log.Fatalf("h8o-client: %v", err)
	}
}

func openExternal(target string) error {
	tmp, err := ensureTempDir()
	if err != nil {
		return err
	}
	if runtime.GOOS == "darwin" && strings.HasPrefix(strings.ToLower(target), "zed://") {
		// LaunchServices launches the receiving app. Pass the repaired environment to it explicitly.
		return exec.Command("/usr/bin/open", "--env", "TMPDIR="+tmp, target).Run()
	}
	return mygo.Shell.OpenExternal(target)
}

// Only fall back to setupOrigin when genuinely unpaired. Transient network/sleep
// errors or cancelled subframe loads while paired must never kick the user out of the workbench.
func shouldFallbackToSetupOnLoadFail(loadErr *mygo.LoadError, pageURL, setupOrigin, hubURL string) bool {
	if loadErr == nil {
		return false
	}
	if strings.TrimSpace(hubURL) != "" {
		return false
	}
	return setupOrigin != "" && !strings.HasPrefix(pageURL, setupOrigin)
}

func buildAppMenu(
	configDir string,
	runtimeMgr *RuntimeManager,
	getHubURL func() string,
	setupOrigin string,
	getWin func() *mygo.Window,
	openWin func(string),
) *mygo.Menu {
	return buildAppMenuWithGateway(configDir, runtimeMgr, getHubURL, setupOrigin, nil, getWin, openWin)
}

func buildAppMenuWithGateway(
	configDir string,
	runtimeMgr *RuntimeManager,
	getHubURL func() string,
	setupOrigin string,
	gateway *LoopbackGateway,
	getWin func() *mygo.Window,
	openWin func(string),
) *mygo.Menu {
	navigateHash := func(hash string) {
		hub := getHubURL()
		if hub == "" {
			openWin(setupOrigin + "/")
			return
		}
		var page *mygo.Page
		if w := getWin(); w != nil {
			page = w.Page()
		}
		sameActive := page != nil && (sameOriginStrings(page.URL(), hub) || (gateway != nil && sameOriginStrings(page.URL(), gateway.Origin())))
		if sameActive {
			// Keep the React tree (including a queued desktop update) alive across menu routes.
			openWin("")
			fragment, _ := json.Marshal(hash)
			_, _ = page.Eval("window.location.hash = " + string(fragment))
			return
		}
		if gateway != nil {
			openWin(gateway.BootURL("/" + hash))
			return
		}
		openWin(runtimeMgr.BuildDesktopDirectURL(hub, hash))
	}

	coreAction := func(label, action string) *mygo.MenuItem {
		return &mygo.MenuItem{Label: label, Click: func(_ *mygo.MenuItem, w *mygo.Window) {
			go func() {
				if err := runtimeMgr.manageLocalCore(configDir, action); err != nil {
					_, _ = mygo.Dialog.Message(mygo.MessageOptions{Parent: w, Title: label, Message: err.Error()})
				}
			}()
		}}
	}
	return mygo.NewMenu([]*mygo.MenuItem{
		{
			Label: "hebi8/orbit",
			Submenu: []*mygo.MenuItem{
				{
					Label: "检查更新…",
					Click: func(_ *mygo.MenuItem, _ *mygo.Window) {
						navigateHash("#/settings?section=updates&check=1")
					},
				},
				mygo.Separator(),
				{
					Label: "切换网络或重新连接…",
					Click: func(_ *mygo.MenuItem, _ *mygo.Window) {
						openWin(setupOrigin + "/")
					},
				},
				{
					Label: "在系统浏览器中打开",
					Click: func(_ *mygo.MenuItem, _ *mygo.Window) {
						if hub := getHubURL(); hub != "" {
							go func() {
								u := runtimeMgr.BuildOpenURL(context.Background(), configDir, hub, "")
								if err := openExternal(u); err != nil {
									log.Printf("h8o-client: open browser: %v", err)
								}
							}()
						}
					},
				},
				{Label: "安装 h8o 命令行工具", Click: func(_ *mygo.MenuItem, w *mygo.Window) {
					go func() {
						message := "已安装到 ~/.local/bin/h8o"
						if err := installBundledCLI(); err != nil {
							message = err.Error()
						}
						_, _ = mygo.Dialog.Message(mygo.MessageOptions{Parent: w, Title: "安装 h8o 命令行工具", Message: message})
					}()
				}},
				{Label: "后台核心状态", Click: func(_ *mygo.MenuItem, w *mygo.Window) {
					go func() {
						status := func(name string) string {
							if runtimeMgr.hasManaged(name) {
								return "运行中"
							}
							return "未托管"
						}
						_, _ = mygo.Dialog.Message(mygo.MessageOptions{Parent: w, Title: "本机后台服务", Message: "Hub · " + status("h8o-hub") + "\nRunner · " + status("h8o-runner-local") + "\n远程网络 Runner · " + status("h8o-runner-remote")})
					}()
				}},
				coreAction("启动本机后台服务", "start"),
				coreAction("重启本机后台服务", "restart"),
				coreAction("停止本机后台服务", "stop"),
				mygo.Separator(),
				{Role: mygo.RoleQuit},
			},
		},
		{
			Label: "编辑",
			Submenu: []*mygo.MenuItem{
				{Role: mygo.RoleUndo},
				{Role: mygo.RoleRedo},
				mygo.Separator(),
				{Role: mygo.RoleCut},
				{Role: mygo.RoleCopy},
				{Role: mygo.RolePaste},
				{Role: mygo.RoleSelectAll},
			},
		},
		{
			Label: "视图",
			Submenu: []*mygo.MenuItem{
				{
					Label:       "总览",
					Accelerator: "CmdOrCtrl+1",
					Click:       func(_ *mygo.MenuItem, _ *mygo.Window) { navigateHash("#/") },
				},
				{
					Label:       "Hebi8",
					Accelerator: "CmdOrCtrl+2",
					Click:       func(_ *mygo.MenuItem, _ *mygo.Window) { navigateHash("#/hebi8") },
				},
				{
					Label:       "Artifacts",
					Accelerator: "CmdOrCtrl+3",
					Click:       func(_ *mygo.MenuItem, _ *mygo.Window) { navigateHash("#/artifacts") },
				},
				{
					Label:       "管道",
					Accelerator: "CmdOrCtrl+4",
					Click:       func(_ *mygo.MenuItem, _ *mygo.Window) { navigateHash("#/pipelines") },
				},
				mygo.Separator(),
				{
					Label:       "刷新",
					Accelerator: "CmdOrCtrl+R",
					Click: func(_ *mygo.MenuItem, w *mygo.Window) {
						if w == nil {
							w = getWin()
						}
						if w != nil {
							w.Page().Reload()
						}
					},
				},
				{
					Label:       "开发者工具",
					Accelerator: "Alt+CmdOrCtrl+I",
					Click: func(_ *mygo.MenuItem, w *mygo.Window) {
						if w == nil {
							w = getWin()
						}
						if w != nil {
							w.Page().ToggleDevTools()
						}
					},
				},
			},
		},
	})
}

func startSetupServer(
	bridge *desktopBridge,
	getMode func() string,
	onSaved func(url, mode string),
) (string, func(), error) {
	configDir, runtimeMgr, getHubURL := bridge.configDir, bridge.runtimeMgr, bridge.getHubURL
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", nil, err
	}
	setupOrigin := "http://" + ln.Addr().String()
	bridge.setupOrigin = setupOrigin
	if tcpAddr, ok := ln.Addr().(*net.TCPAddr); ok && tcpAddr.Port > 0 && runtimeMgr != nil {
		runtimeMgr.SetDesktopHelperPort(tcpAddr.Port)
	}
	checkSetupOrigin := func(w http.ResponseWriter, r *http.Request) bool {
		if r.Header.Get("X-Orbit-Setup") != "1" {
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "missing X-Orbit-Setup header"})
			return false
		}
		origin := strings.TrimSpace(r.Header.Get("Origin"))
		if !strings.EqualFold(origin, setupOrigin) {
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "forbidden origin"})
			return false
		}
		return true
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(setupHTML)
	})
	mux.HandleFunc("GET /api/current", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{
			"hubUrl": getHubURL(),
			"mode":   getMode(),
		})
	})
	mux.HandleFunc("GET /api/networks", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		cfg, _ := LoadClientConfig(configDir, "")
		expDir := configDir
		if expDir == "" {
			expDir = defaultConfigDir()
		}
		expDir = expandHome(expDir)
		// Surface existing local workspace in the saved networks list even if user joined a remote Hub first.
		hasLocal := false
		for _, n := range cfg.Networks {
			if n.ID == "local" || n.Mode == "local" {
				hasLocal = true
				break
			}
		}
		if !hasLocal {
			if _, statErr := os.Stat(filepath.Join(expDir, "hub.yaml")); statErr == nil {
				cfg.Networks = append([]NetworkProfile{{
					ID:     "local",
					Name:   "本机工作区",
					Mode:   "local",
					HubURL: "http://127.0.0.1:4310",
				}}, cfg.Networks...)
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"activeNetworkId": cfg.ActiveNetworkID,
			"hubUrl":          getHubURL(),
			"mode":            getMode(),
			"networks":        cfg.Networks,
		})
	})
	mux.HandleFunc("GET /api/local-agents", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"agents": ProbeLocalAgentsSummary(),
		})
	})
	localSSHHandler := newLocalSSHCandidatesHandler(getHubURL, setupOrigin, SSHMatchOptions{})
	mux.HandleFunc("GET /api/local-ssh-candidates", localSSHHandler)
	mux.HandleFunc("OPTIONS /api/local-ssh-candidates", localSSHHandler)

	handoff := newLocalAuthHandoffHandler(configDir, getHubURL, setupOrigin)
	mux.HandleFunc("POST /api/local-auth/handoff", handoff)
	mux.HandleFunc("OPTIONS /api/local-auth/handoff", handoff)
	reveal := newDownloadRevealHandler(getHubURL, setupOrigin, mygo.Shell.ShowItemInFolder)
	mux.HandleFunc("POST /api/local-downloads/reveal", reveal)
	mux.HandleFunc("OPTIONS /api/local-downloads/reveal", reveal)

	ideOpen := newLocalIDEOpenHandler(getHubURL, setupOrigin, bridge.workbenchOrigin, func(ctx context.Context, req OpenIDERequest) (OpenIDEResponse, error) {
		req = downgradeSelfSSHIDERequest(req, resolveLocalRunnerMachineID(configDir, getHubURL()))
		return openIDEWithLookup(ctx, req, findIDECLI, openExternal)
	})
	mux.HandleFunc("POST /api/local-ide/open", ideOpen)
	mux.HandleFunc("OPTIONS /api/local-ide/open", ideOpen)

	revealPath := newLocalRevealPathHandler(getHubURL, setupOrigin, bridge.workbenchOrigin, mygo.Shell.ShowItemInFolder)
	mux.HandleFunc("POST /api/local-fs/reveal", revealPath)
	mux.HandleFunc("OPTIONS /api/local-fs/reveal", revealPath)

	localSpeechHandler := newSetupLocalSpeechHandler(getHubURL, setupOrigin, bridge.workbenchOrigin, bridge.speechMgr, nil)
	mux.HandleFunc("GET /api/local-speech/status", localSpeechHandler)
	mux.HandleFunc("OPTIONS /api/local-speech/status", localSpeechHandler)
	mux.HandleFunc("POST /api/local-speech/start", localSpeechHandler)
	mux.HandleFunc("OPTIONS /api/local-speech/start", localSpeechHandler)
	mux.HandleFunc("POST /api/local-speech/stop", localSpeechHandler)
	mux.HandleFunc("OPTIONS /api/local-speech/stop", localSpeechHandler)
	mux.HandleFunc("POST /api/local-speech/cancel", localSpeechHandler)
	mux.HandleFunc("OPTIONS /api/local-speech/cancel", localSpeechHandler)

	statusFn := bridge.localCoreStatus
	localUpdateHandler := newLocalUpdateHandler(getHubURL, setupOrigin, bridge.updater)
	mux.HandleFunc("GET /api/local-update/status", localUpdateHandler)
	mux.HandleFunc("OPTIONS /api/local-update/status", localUpdateHandler)
	mux.HandleFunc("POST /api/local-update/apply", localUpdateHandler)
	mux.HandleFunc("OPTIONS /api/local-update/apply", localUpdateHandler)
	localCoreStatusHandler := newLocalCoreStatusHandler(getHubURL, setupOrigin, statusFn)
	mux.HandleFunc("GET /api/local-core", localCoreStatusHandler)
	mux.HandleFunc("OPTIONS /api/local-core", localCoreStatusHandler)

	localCoreStopHandler := newLocalCoreActionHandler(getHubURL, setupOrigin, "stop", func(action string) error {
		return runtimeMgr.ManageCore(configDir, action)
	}, statusFn)
	mux.HandleFunc("POST /api/local-core/stop", localCoreStopHandler)
	mux.HandleFunc("OPTIONS /api/local-core/stop", localCoreStopHandler)

	localCoreStartHandler := newLocalCoreActionHandler(getHubURL, setupOrigin, "start", func(action string) error {
		return runtimeMgr.ManageCore(configDir, action)
	}, statusFn)
	mux.HandleFunc("POST /api/local-core/start", localCoreStartHandler)
	mux.HandleFunc("OPTIONS /api/local-core/start", localCoreStartHandler)

	installCLIHandler := newInstallCLIHandler(getHubURL, setupOrigin, installBundledCLI, statusFn)
	mux.HandleFunc("POST /api/install-cli", installCLIHandler)
	mux.HandleFunc("OPTIONS /api/install-cli", installCLIHandler)
	mux.HandleFunc("POST /api/switch", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if !checkSetupOrigin(w, r) {
			return
		}
		var body struct {
			NetworkID string `json:"networkId"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || strings.TrimSpace(body.NetworkID) == "" {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "请指定要切换的网络"})
			return
		}
		prof, err := runtimeMgr.SwitchNetwork(r.Context(), configDir, strings.TrimSpace(body.NetworkID))
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
			return
		}
		onSaved(prof.HubURL, prof.Mode)
		openURL := ""
		if bridge.gateway != nil {
			openURL = bridge.gateway.BootURL("/")
		} else {
			openURL = runtimeMgr.BuildDesktopOpenURL(r.Context(), configDir, prof.HubURL, "")
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"networkId": prof.ID,
			"hubUrl":    prof.HubURL,
			"mode":      prof.Mode,
			"openUrl":   openURL,
		})
	})
	mux.HandleFunc("POST /api/remove-network", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if !checkSetupOrigin(w, r) {
			return
		}
		var body struct {
			NetworkID string `json:"networkId"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || strings.TrimSpace(body.NetworkID) == "" {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "无效的网络 ID"})
			return
		}
		cfg, err := runtimeMgr.RemoveNetwork(configDir, strings.TrimSpace(body.NetworkID))
		if err != nil {
			status := http.StatusInternalServerError
			if strings.Contains(err.Error(), "无法移除") {
				status = http.StatusBadRequest
			}
			w.WriteHeader(status)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
			return
		}
		onSaved(cfg.HubURL, cfg.Mode)
		_ = json.NewEncoder(w).Encode(map[string]any{"removed": true, "networks": cfg.Networks})
	})
	mux.HandleFunc("GET /api/discover", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		res := DiscoverNetworks(r.Context(), true, 4000*time.Millisecond)
		_ = json.NewEncoder(w).Encode(res)
	})
	mux.HandleFunc("POST /api/discover", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if !checkSetupOrigin(w, r) {
			return
		}
		res := DiscoverNetworks(r.Context(), true, 4000*time.Millisecond)
		_ = json.NewEncoder(w).Encode(res)
	})
	mux.HandleFunc("POST /api/local-start", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if !checkSetupOrigin(w, r) {
			return
		}
		hubURL, machineID, attached, err := runtimeMgr.StartOrAttachLocal(r.Context(), configDir)
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
			return
		}
		onSaved(hubURL, "local")
		openURL := ""
		if bridge.gateway != nil {
			openURL = bridge.gateway.BootURL("/")
		} else {
			openURL = runtimeMgr.BuildDesktopOpenURL(r.Context(), configDir, hubURL, "")
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"hubUrl":    hubURL,
			"openUrl":   openURL,
			"machineId": machineID,
			"attached":  attached,
		})
	})
	mux.HandleFunc("POST /api/join", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if !checkSetupOrigin(w, r) {
			return
		}
		var body struct {
			Input    string `json:"input"`
			AsRunner bool   `json:"asRunner"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "无效的请求格式"})
			return
		}
		res, err := runtimeMgr.JoinRemote(r.Context(), configDir, body.Input, body.AsRunner)
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
			return
		}
		onSaved(res.HubURL, "remote")
		openURL := ""
		if bridge.gateway != nil {
			openURL = bridge.gateway.BootURL("/")
		} else {
			openURL = runtimeMgr.BuildDesktopOpenURL(r.Context(), configDir, res.HubURL, "")
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"hubUrl":          res.HubURL,
			"openUrl":         openURL,
			"machineId":       res.MachineID,
			"clientConnected": res.ClientConnected,
			"runnerStarted":   res.RunnerStarted,
			"runnerError":     res.RunnerError,
		})
	})
	mux.HandleFunc("POST /api/connect", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if !checkSetupOrigin(w, r) {
			return
		}
		var body struct {
			HubURL string `json:"hubUrl"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "无效的请求格式"})
			return
		}
		res, err := runtimeMgr.ConnectDirect(r.Context(), configDir, body.HubURL)
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
			return
		}
		onSaved(res.HubURL, "remote")
		openURL := ""
		if bridge.gateway != nil {
			openURL = bridge.gateway.BootURL("/")
		} else {
			openURL = runtimeMgr.BuildDesktopOpenURL(r.Context(), configDir, res.HubURL, "")
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"hubUrl": res.HubURL, "openUrl": openURL})
	})

	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	cleanup := func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	}
	return "http://" + ln.Addr().String(), cleanup, nil
}

// LocalCoreHelperResponse is shared by the native and loopback desktop helpers.
type LocalCoreHelperResponse struct {
	Running       bool   `json:"running"`
	HubRunning    bool   `json:"hubRunning"`
	RunnerRunning bool   `json:"runnerRunning"`
	CLIInstalled  bool   `json:"cliInstalled"`
	CLIPath       string `json:"cliPath,omitempty"`
	CLIVersion    string `json:"cliVersion,omitempty"`
}

func checkDesktopHelperOrigin(
	w http.ResponseWriter,
	r *http.Request,
	getHubURL func() string,
	setupOrigin string,
	methods string,
	requireOrbitRequestHeader bool,
) bool {
	return checkDesktopHelperOriginWithWorkbench(w, r, getHubURL, setupOrigin, "", methods, requireOrbitRequestHeader)
}

func checkDesktopHelperOriginWithWorkbench(
	w http.ResponseWriter,
	r *http.Request,
	getHubURL func() string,
	setupOrigin string,
	workbenchOrigin string,
	methods string,
	requireOrbitRequestHeader bool,
) bool {
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	hubURL := ""
	if getHubURL != nil {
		hubURL = strings.TrimSpace(getHubURL())
	}
	allowed := origin != "" && ((hubURL != "" && sameOriginStrings(origin, hubURL)) ||
		(setupOrigin != "" && sameOriginStrings(origin, setupOrigin)) ||
		(workbenchOrigin != "" && sameOriginStrings(origin, workbenchOrigin)))
	if !allowed {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "forbidden origin"})
		return false
	}
	w.Header().Set("Access-Control-Allow-Origin", origin)
	w.Header().Set("Vary", "Origin")
	w.Header().Set("Access-Control-Allow-Methods", methods)
	w.Header().Set("Access-Control-Allow-Headers", "Content-Type, X-Orbit-Request")
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return false
	}
	if requireOrbitRequestHeader && r.Header.Get("X-Orbit-Request") != "1" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "missing X-Orbit-Request header"})
		return false
	}
	return true
}

func newLocalCoreStatusHandler(
	getHubURL func() string,
	setupOrigin string,
	getStatus func() LocalCoreHelperResponse,
) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !checkDesktopHelperOrigin(w, r, getHubURL, setupOrigin, "GET, OPTIONS", true) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		var res LocalCoreHelperResponse
		if getStatus != nil {
			res = getStatus()
		}
		_ = json.NewEncoder(w).Encode(res)
	}
}

func newLocalCoreActionHandler(
	getHubURL func() string,
	setupOrigin string,
	action string,
	manageFn func(string) error,
	getStatus func() LocalCoreHelperResponse,
) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !checkDesktopHelperOrigin(w, r, getHubURL, setupOrigin, "POST, OPTIONS", true) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if manageFn == nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "local core manager unavailable"})
			return
		}
		if err := manageFn(action); err != nil {
			w.WriteHeader(http.StatusBadGateway)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
			return
		}
		var res LocalCoreHelperResponse
		if getStatus != nil {
			res = getStatus()
		}
		_ = json.NewEncoder(w).Encode(res)
	}
}

func newInstallCLIHandler(
	getHubURL func() string,
	setupOrigin string,
	installFn func() error,
	getStatus func() LocalCoreHelperResponse,
) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !checkDesktopHelperOrigin(w, r, getHubURL, setupOrigin, "POST, OPTIONS", true) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if installFn == nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "CLI installer unavailable"})
			return
		}
		if err := installFn(); err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
			return
		}
		var res LocalCoreHelperResponse
		if getStatus != nil {
			res = getStatus()
		}
		_ = json.NewEncoder(w).Encode(res)
	}
}

// newLocalSSHCandidatesHandler serves local ~/.ssh/config matching ONLY to the currently
// connected Orbit Hub origin (or the embedded setupOrigin) via strict Origin + CORS checks,
// preventing arbitrary websites from probing the user's local SSH config.
func newLocalSSHCandidatesHandler(getHubURL func() string, setupOrigin string, opts SSHMatchOptions) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !checkDesktopHelperOrigin(w, r, getHubURL, setupOrigin, "GET, OPTIONS", false) {
			return
		}
		q := r.URL.Query()
		target := SSHTarget{
			MachineID:     strings.TrimSpace(q.Get("machineId")),
			DisplayName:   strings.TrimSpace(q.Get("name")),
			TailscaleHost: strings.TrimSpace(q.Get("host")),
			SSHAlias:      strings.TrimSpace(q.Get("sshAlias")),
		}
		res := MatchLocalSSHConfig(r.Context(), target, opts)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(res)
	}
}
