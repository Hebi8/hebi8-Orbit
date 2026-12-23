package main

import (
	"archive/tar"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/coder/websocket"
	"gopkg.in/yaml.v3"

	"github.com/Hebi8/hebi8-Orbit/internal/meshcp"
	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

const meshCLIChunkSize = 32 << 10

type cliExitError struct {
	code   int
	silent bool
	msg    string
}

func (e *cliExitError) Error() string {
	if e.msg != "" {
		return e.msg
	}
	return fmt.Sprintf("exit status %d", e.code)
}

type meshCLIAuth struct {
	hubURL      string
	wsBaseURL   string
	bearerToken string
	devToken    string
	machineID   string
	isRunner    bool
}

type runnerAuthCandidate struct {
	source    string
	hubURL    string
	hubWSURL  string
	machineID string
	token     string
}

// resolveMeshCLIAuth resolves Hub URL and credentials with strict origin binding:
//   - An explicit --token always wins (never overridden by ORBIT_CLIENT_TOKEN).
//   - ORBIT_CLIENT_TOKEN / ORBIT_DEV_TOKEN env vars are NOT forwarded when --hub points
//     to a different origin than ORBIT_HUB_URL.
//   - client.yaml / hub.yaml / runner.yaml / remotes/*/runner.yaml tokens match normalized origin.
func resolveMeshCLIAuth(configDirFlag, dataDirFlag, hubURLFlag, tokenFlag string) (meshCLIAuth, error) {
	cfgDir := configDirFlag
	if cfgDir == "" {
		cfgDir = os.Getenv("ORBIT_CONFIG_DIR")
	}
	if cfgDir == "" {
		cfgDir = "~/.config/hebi8-orbit"
	}
	cfgDir = protocol.ExpandPath(cfgDir)

	hubCfg, _ := protocol.LoadHubConfig(filepath.Join(cfgDir, "hub.yaml"))
	var clientCfg cliClientConfig
	if raw, err := os.ReadFile(filepath.Join(cfgDir, "client.yaml")); err == nil {
		_ = yaml.Unmarshal(raw, &clientCfg)
	}

	explicitHub := strings.TrimRight(strings.TrimSpace(hubURLFlag), "/")
	envHub := strings.TrimRight(strings.TrimSpace(os.Getenv("ORBIT_HUB_URL")), "/")

	localHubURL := "http://127.0.0.1:4310"
	if addr := strings.TrimSpace(hubCfg.ListenAddr); addr != "" {
		if strings.HasPrefix(addr, "http://") || strings.HasPrefix(addr, "https://") {
			localHubURL = strings.TrimRight(addr, "/")
		} else {
			localHubURL = "http://" + strings.TrimRight(addr, "/")
		}
	}

	hubURL := explicitHub
	if hubURL == "" {
		hubURL = envHub
	}
	if hubURL == "" && strings.TrimSpace(clientCfg.HubURL) != "" {
		hubURL = strings.TrimRight(strings.TrimSpace(clientCfg.HubURL), "/")
	}
	if hubURL == "" {
		hubURL = localHubURL
	}

	envOriginMatch := true
	if explicitHub != "" && envHub != "" && !sameOriginURL(explicitHub, envHub) {
		envOriginMatch = false
	}

	clientOriginMatch := strings.TrimSpace(clientCfg.HubURL) != "" && sameOriginURL(hubURL, clientCfg.HubURL)
	var matchedNet *cliNetworkProfile
	for i := range clientCfg.Networks {
		if strings.TrimSpace(clientCfg.Networks[i].HubURL) != "" && sameOriginURL(hubURL, clientCfg.Networks[i].HubURL) {
			matchedNet = &clientCfg.Networks[i]
			break
		}
	}
	hubOriginMatch := sameOriginURL(hubURL, localHubURL) || (strings.TrimSpace(hubCfg.HubOrigin) != "" && sameOriginURL(hubURL, hubCfg.HubOrigin))

	var clientToken, devToken string
	tokFlagTrim := strings.TrimSpace(tokenFlag)
	if tokFlagTrim != "" {
		// Explicit --token always wins and prevents env tokens from overriding it.
		if strings.HasPrefix(tokFlagTrim, "ock_") {
			clientToken = tokFlagTrim
		} else {
			devToken = tokFlagTrim
		}
	} else {
		if envOriginMatch {
			clientToken = strings.TrimSpace(os.Getenv("ORBIT_CLIENT_TOKEN"))
			devToken = strings.TrimSpace(os.Getenv("ORBIT_DEV_TOKEN"))
		}
		if clientToken == "" && matchedNet != nil && strings.TrimSpace(matchedNet.ClientToken) != "" {
			clientToken = strings.TrimSpace(matchedNet.ClientToken)
		}
		if clientToken == "" && clientOriginMatch && strings.TrimSpace(clientCfg.ClientToken) != "" {
			clientToken = strings.TrimSpace(clientCfg.ClientToken)
		}
		if devToken == "" && matchedNet != nil && strings.TrimSpace(matchedNet.DevToken) != "" {
			devToken = strings.TrimSpace(matchedNet.DevToken)
		}
		if devToken == "" && clientOriginMatch && strings.TrimSpace(clientCfg.DevToken) != "" {
			devToken = strings.TrimSpace(clientCfg.DevToken)
		}
		if devToken == "" && hubOriginMatch {
			devToken = strings.TrimSpace(hubCfg.DevToken)
		}
	}

	_ = dataDirFlag
	if clientToken != "" || devToken != "" {
		wsBase, err := deriveWSBaseURL(hubURL)
		if err != nil {
			return meshCLIAuth{}, err
		}
		return meshCLIAuth{
			hubURL:      hubURL,
			wsBaseURL:   wsBase,
			bearerToken: clientToken,
			devToken:    devToken,
		}, nil
	}

	// Runner-only fallback: inspect <cfgDir>/runner.yaml + runner.token and <cfgDir>/remotes/*/runner.yaml + runner.token.
	var candidates []runnerAuthCandidate
	loadCandidate := func(dir, source string) {
		rc, err := protocol.LoadRunnerLocalConfig(filepath.Join(dir, "runner.yaml"))
		if err != nil || strings.TrimSpace(rc.MachineID) == "" {
			return
		}
		tokBytes, err := os.ReadFile(filepath.Join(dir, "runner.token"))
		if err != nil {
			return
		}
		tok := strings.TrimSpace(string(tokBytes))
		if tok == "" {
			return
		}
		candidates = append(candidates, runnerAuthCandidate{
			source:    source,
			hubURL:    strings.TrimRight(strings.TrimSpace(rc.HubURL), "/"),
			hubWSURL:  strings.TrimSpace(rc.HubWSURL),
			machineID: strings.TrimSpace(rc.MachineID),
			token:     tok,
		})
	}
	loadCandidate(cfgDir, "runner.yaml")
	if entries, err := os.ReadDir(filepath.Join(cfgDir, "remotes")); err == nil {
		for _, e := range entries {
			if e.IsDir() {
				loadCandidate(filepath.Join(cfgDir, "remotes", e.Name()), "remotes/"+e.Name()+"/runner.yaml")
			}
		}
	}

	matchHub := explicitHub
	if matchHub == "" {
		matchHub = envHub
	}

	var chosen *runnerAuthCandidate
	if matchHub != "" {
		for i := range candidates {
			if candidates[i].hubURL != "" && sameOriginURL(candidates[i].hubURL, matchHub) {
				if chosen != nil {
					return meshCLIAuth{}, fmt.Errorf("multiple runner profiles match hub %s", matchHub)
				}
				chosen = &candidates[i]
			}
		}
	} else {
		if len(candidates) == 1 {
			chosen = &candidates[0]
		} else if len(candidates) > 1 {
			var names []string
			for _, c := range candidates {
				names = append(names, fmt.Sprintf("%s (%s)", c.source, c.hubURL))
			}
			return meshCLIAuth{}, fmt.Errorf("multiple runner profiles found; specify --hub (%s)", strings.Join(names, ", "))
		}
	}

	if chosen != nil {
		targetHub := matchHub
		if targetHub == "" {
			targetHub = chosen.hubURL
		}
		wsBase := ""
		if chosen.hubWSURL != "" && matchHub == "" {
			u, err := url.Parse(chosen.hubWSURL)
			if err == nil && u.Host != "" {
				wsBase = u.Scheme + "://" + u.Host
			}
		}
		if wsBase == "" {
			var err error
			wsBase, err = deriveWSBaseURL(targetHub)
			if err != nil {
				return meshCLIAuth{}, err
			}
		}
		return meshCLIAuth{
			hubURL:      targetHub,
			wsBaseURL:   wsBase,
			bearerToken: chosen.token,
			machineID:   chosen.machineID,
			isRunner:    true,
		}, nil
	}

	wsBase, err := deriveWSBaseURL(hubURL)
	if err != nil {
		return meshCLIAuth{}, err
	}
	return meshCLIAuth{
		hubURL:    hubURL,
		wsBaseURL: wsBase,
	}, nil
}

func deriveWSBaseURL(httpRaw string) (string, error) {
	httpRaw = strings.TrimSpace(httpRaw)
	if httpRaw == "" {
		return "", errors.New("hub URL is required")
	}
	u, err := url.Parse(httpRaw)
	if err != nil {
		return "", fmt.Errorf("invalid hub URL %q: %w", httpRaw, err)
	}
	switch strings.ToLower(u.Scheme) {
	case "http":
		u.Scheme = "ws"
	case "https":
		u.Scheme = "wss"
	case "ws", "wss":
	default:
		return "", fmt.Errorf("unsupported hub URL scheme %q", u.Scheme)
	}
	return u.Scheme + "://" + u.Host, nil
}

func newMeshDialHTTPClient() *http.Client {
	return &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func dialMeshStreamOnce(ctx context.Context, auth meshCLIAuth, spec protocol.MeshDialSpec) (*protocol.MeshConn, *websocket.Conn, error) {
	encodedSpec, err := protocol.EncodeMeshSpecHeader(spec)
	if err != nil {
		return nil, nil, err
	}
	dialURL := strings.TrimRight(auth.wsBaseURL, "/") + "/api/v1/mesh/dial"
	hdr := http.Header{}
	hdr.Set(protocol.MeshSpecHeader, encodedSpec)
	if auth.isRunner {
		hdr.Set("Authorization", "Bearer "+auth.bearerToken)
		hdr.Set("X-Orbit-Machine-Id", auth.machineID)
	} else if auth.bearerToken != "" {
		hdr.Set("Authorization", "Bearer "+auth.bearerToken)
	} else if auth.devToken != "" {
		hdr.Set("X-Orbit-Dev-Token", auth.devToken)
	}

	conn, resp, err := websocket.Dial(ctx, dialURL, &websocket.DialOptions{
		HTTPClient: newMeshDialHTTPClient(),
		HTTPHeader: hdr,
	})
	if err != nil {
		if resp != nil {
			defer resp.Body.Close()
			if resp.StatusCode >= 300 && resp.StatusCode < 400 {
				return nil, nil, fmt.Errorf("mesh dial refused redirect (%d)", resp.StatusCode)
			}
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
			var apiErr struct {
				Error   string `json:"error"`
				Code    string `json:"code"`
				Message string `json:"message"`
			}
			_ = json.Unmarshal(body, &apiErr)
			errCode := strings.TrimSpace(apiErr.Code)
			if errCode == "" {
				errCode = strings.TrimSpace(apiErr.Error)
			}
			msg := strings.TrimSpace(apiErr.Message)
			if msg == "" {
				msg = strings.TrimSpace(string(body))
			}
			if resp.StatusCode == http.StatusForbidden && errCode == "ERR_ELEVATION_REQUIRED" {
				return nil, nil, &meshElevationRequiredError{msg: "worker node requires temporary Passkey elevation (run 'h8o arm')"}
			}
			if msg != "" {
				return nil, nil, fmt.Errorf("mesh dial failed (%d %s): %s", resp.StatusCode, errCode, msg)
			}
			return nil, nil, fmt.Errorf("mesh dial failed (%d)", resp.StatusCode)
		}
		return nil, nil, err
	}
	conn.SetReadLimit(-1)
	nc := websocket.NetConn(ctx, conn, websocket.MessageBinary)
	return protocol.NewMeshConn(nc), conn, nil
}

func dialMeshStreamWithInteractive(ctx context.Context, auth meshCLIAuth, spec protocol.MeshDialSpec, interactive bool, stderr io.Writer) (*protocol.MeshConn, *websocket.Conn, error) {
	mc, wsConn, err := dialMeshStreamOnce(ctx, auth, spec)
	if err == nil {
		return mc, wsConn, nil
	}
	var elevErr *meshElevationRequiredError
	if !errors.As(err, &elevErr) {
		return nil, nil, err
	}
	// Only auto-wait for Passkey approval when BOTH stdin and stderr are interactive terminals.
	if !interactive {
		return nil, nil, err
	}
	if armErr := requestAndWaitArm(ctx, auth, "", 30*time.Minute, 90*time.Second, stderr); armErr != nil {
		return nil, nil, armErr
	}
	return dialMeshStreamOnce(ctx, auth, spec)
}

func dialMeshStream(ctx context.Context, auth meshCLIAuth, spec protocol.MeshDialSpec) (*protocol.MeshConn, *websocket.Conn, error) {
	interactive := isTerminalFile(os.Stdin) && isTerminalFile(os.Stderr)
	return dialMeshStreamWithInteractive(ctx, auth, spec, interactive, os.Stderr)
}

func parseEnvFlags(entries []string) (map[string]string, error) {
	if len(entries) == 0 {
		return nil, nil
	}
	out := make(map[string]string, len(entries))
	for _, entry := range entries {
		k, v, ok := strings.Cut(entry, "=")
		if !ok || strings.TrimSpace(k) == "" {
			return nil, fmt.Errorf("invalid --env %q (expected KEY=VAL)", entry)
		}
		out[k] = v
	}
	return out, nil
}

func parseExecLeadingFlags(cmdName string, args []string, stderr io.Writer) (
	hubURL, configDir, dataDir, token, cwd string,
	envs []string,
	forceTTY, disableTTY bool,
	rest []string,
	err error,
) {
	fs := flag.NewFlagSet(cmdName, flag.ContinueOnError)
	fs.SetOutput(stderr)
	var envList stringListFlag
	fs.StringVar(&hubURL, "hub", "", "h8o-hub base URL")
	fs.StringVar(&configDir, "config-dir", "", "orbit config directory")
	fs.StringVar(&dataDir, "data-dir", "", "orbit data directory")
	fs.StringVar(&token, "token", "", "optional client/dev token")
	fs.StringVar(&cwd, "cwd", "", "remote working directory")
	fs.Var(&envList, "env", "environment variable KEY=VAL (repeatable)")
	fs.BoolVar(&forceTTY, "t", false, "allocate remote PTY")
	fs.BoolVar(&forceTTY, "tty", false, "allocate remote PTY")
	fs.BoolVar(&disableTTY, "T", false, "disable remote PTY allocation")

	if err = fs.Parse(args); err != nil {
		return
	}
	envs = []string(envList)
	rest = fs.Args()
	return
}

func runExec(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	hubURL, configDir, dataDir, token, cwd, envs, forceTTY, disableTTY, rest, err := parseExecLeadingFlags("exec", args, stderr)
	if err != nil {
		return err
	}
	if len(rest) < 2 {
		return errors.New("usage: h8o exec [flags] <machine> [--] <command> [args...]")
	}
	target := rest[0]
	cmdArgs := rest[1:]
	if len(cmdArgs) > 0 && cmdArgs[0] == "--" {
		cmdArgs = cmdArgs[1:]
	}
	if len(cmdArgs) == 0 {
		return errors.New("usage: h8o exec [flags] <machine> [--] <command> [args...]")
	}
	envMap, err := parseEnvFlags(envs)
	if err != nil {
		return err
	}
	auth, err := resolveMeshCLIAuth(configDir, dataDir, hubURL, token)
	if err != nil {
		return err
	}
	usePTY := forceTTY && !disableTTY
	return executeMeshCommand(ctx, auth, target, cmdArgs, cwd, envMap, usePTY, stdin, stdout, stderr)
}

func runSh(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	hubURL, configDir, dataDir, token, cwd, envs, forceTTY, disableTTY, rest, err := parseExecLeadingFlags("sh", args, stderr)
	if err != nil {
		return err
	}
	if len(rest) < 1 {
		return errors.New("usage: h8o sh [flags] <machine> [--] [command...]")
	}
	target := rest[0]
	tail := rest[1:]
	envMap, err := parseEnvFlags(envs)
	if err != nil {
		return err
	}
	auth, err := resolveMeshCLIAuth(configDir, dataDir, hubURL, token)
	if err != nil {
		return err
	}

	var argv []string
	interactive := false
	if len(tail) == 0 {
		interactive = true
		argv = nil
	} else if tail[0] == "--" {
		argv = tail[1:]
		if len(argv) == 0 {
			interactive = true
		}
	} else {
		joined := strings.Join(tail, " ")
		argv = []string{"/bin/sh", "-lc", joined}
	}

	stdinFile, isFile := stdin.(*os.File)
	isTTY := isFile && isTerminalFile(stdinFile)
	usePTY := (forceTTY || (interactive && isTTY)) && !disableTTY
	return executeMeshCommand(ctx, auth, target, argv, cwd, envMap, usePTY, stdin, stdout, stderr)
}

func executeMeshCommand(
	ctx context.Context,
	auth meshCLIAuth,
	target string,
	argv []string,
	cwd string,
	envMap map[string]string,
	usePTY bool,
	stdin io.Reader,
	stdout, stderr io.Writer,
) error {
	kind := protocol.MeshStreamExec
	cols, rows := 80, 24
	if usePTY {
		kind = protocol.MeshStreamPTY
		if f, ok := stdin.(*os.File); ok {
			if c, rw, okSize := getTerminalSize(f); okSize {
				cols, rows = c, rw
			}
		}
	}
	spec := protocol.MeshDialSpec{
		Target: target,
		Kind:   kind,
		Argv:   argv,
		CWD:    cwd,
		Env:    envMap,
		Cols:   cols,
		Rows:   rows,
	}
	if len(argv) == 0 {
		spec.Options = map[string]any{"shell": true}
	}

	streamCtx, cancelStream := context.WithCancel(ctx)
	defer cancelStream()

	mc, wsConn, err := dialMeshStream(streamCtx, auth, spec)
	if err != nil {
		return err
	}
	defer wsConn.CloseNow()
	defer mc.Close()

	if usePTY {
		if f, ok := stdin.(*os.File); ok && isTerminalFile(f) {
			if rawRestore, rerr := makeRawTerminal(f); rerr == nil {
				var once sync.Once
				restore := func() { once.Do(rawRestore) }
				defer restore()

				sigCh := make(chan os.Signal, 2)
				signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGINT)
				sigDone := make(chan struct{})
				go func() {
					select {
					case <-sigDone:
						return
					case <-sigCh:
						restore()
						cancelStream()
					}
				}()
				defer func() {
					signal.Stop(sigCh)
					close(sigDone)
				}()
			}
			stopResize := watchTerminalResize(func(c, rw int) {
				_ = mc.WriteResize(c, rw)
			})
			defer stopResize()
		}
	}

	go func() {
		if stdin == nil {
			_ = mc.WriteEOF()
			return
		}
		buf := make([]byte, meshCLIChunkSize)
		for {
			n, rerr := stdin.Read(buf)
			if n > 0 {
				if _, werr := mc.WriteData(buf[:n]); werr != nil {
					return
				}
			}
			if rerr != nil {
				if errors.Is(rerr, io.EOF) {
					_ = mc.WriteEOF()
				}
				return
			}
		}
	}()

	var exitPayload *protocol.MeshExitPayload
	for {
		frame, rerr := mc.ReadFrame()
		if rerr != nil {
			if exitPayload != nil {
				break
			}
			if errors.Is(rerr, io.EOF) {
				return errors.New("mesh stream closed before remote exit status")
			}
			return rerr
		}
		switch frame.Channel {
		case protocol.MeshChanData:
			if len(frame.Payload) > 0 {
				if _, werr := stdout.Write(frame.Payload); werr != nil {
					cancelStream()
					return fmt.Errorf("write stdout: %w", werr)
				}
			}
		case protocol.MeshChanStderr:
			if len(frame.Payload) > 0 {
				if _, werr := stderr.Write(frame.Payload); werr != nil {
					cancelStream()
					return fmt.Errorf("write stderr: %w", werr)
				}
			}
		case protocol.MeshChanExit:
			var ep protocol.MeshExitPayload
			if err := json.Unmarshal(frame.Payload, &ep); err != nil {
				return fmt.Errorf("invalid exit payload: %w", err)
			}
			exitPayload = &ep
			if exitPayload.Message != "" {
				fmt.Fprintf(stderr, "%s\n", exitPayload.Message)
			}
			if exitPayload.ExitCode != 0 {
				return &cliExitError{code: exitPayload.ExitCode, silent: true}
			}
			return nil
		}
	}
	if exitPayload != nil && exitPayload.ExitCode != 0 {
		return &cliExitError{code: exitPayload.ExitCode, silent: true}
	}
	return nil
}

type cpEndpoint struct {
	isRemote bool
	machine  string
	path     string
}

func parseCPEndpoint(raw string) cpEndpoint {
	if raw == "" {
		return cpEndpoint{}
	}
	if strings.HasPrefix(raw, "./") || strings.HasPrefix(raw, "../") || strings.HasPrefix(raw, "/") ||
		strings.HasPrefix(raw, `.\`) || strings.HasPrefix(raw, `..\`) || strings.HasPrefix(raw, `\`) {
		return cpEndpoint{path: raw}
	}
	if len(raw) >= 3 && ((raw[0] >= 'a' && raw[0] <= 'z') || (raw[0] >= 'A' && raw[0] <= 'Z')) && raw[1] == ':' && (raw[2] == '\\' || raw[2] == '/') {
		return cpEndpoint{path: raw}
	}
	colon := strings.IndexByte(raw, ':')
	if colon <= 0 {
		return cpEndpoint{path: raw}
	}
	if slash := strings.IndexAny(raw[:colon], `/\`); slash >= 0 {
		return cpEndpoint{path: raw}
	}
	machine := raw[:colon]
	remotePath := raw[colon+1:]
	if remotePath == "" {
		remotePath = "."
	}
	return cpEndpoint{
		isRemote: true,
		machine:  machine,
		path:     remotePath,
	}
}

func runCP(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("cp", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var (
		hubURL    = fs.String("hub", "", "h8o-hub base URL")
		configDir = fs.String("config-dir", "", "orbit config directory")
		dataDir   = fs.String("data-dir", "", "orbit data directory")
		token     = fs.String("token", "", "optional client/dev token")
		_         = fs.Bool("r", false, "recursive copy (enabled by default)")
	)
	if err := parseFlagsPermuted(fs, args); err != nil {
		return err
	}
	pos := fs.Args()
	if len(pos) < 2 {
		return errors.New("usage: h8o cp [flags] <src...> <dst>")
	}
	auth, err := resolveMeshCLIAuth(*configDir, *dataDir, *hubURL, *token)
	if err != nil {
		return err
	}

	rawSrcs := pos[:len(pos)-1]
	dst := parseCPEndpoint(pos[len(pos)-1])
	expectDir := len(rawSrcs) > 1

	srcs := make([]cpEndpoint, len(rawSrcs))
	allLocal := true
	for i, raw := range rawSrcs {
		srcs[i] = parseCPEndpoint(raw)
		if srcs[i].isRemote {
			allLocal = false
		}
	}

	// Fast path: all local sources -> single remote destination packed in one tar stream with expectDir.
	if allLocal && dst.isRemote {
		paths := make([]string, len(srcs))
		for i, s := range srcs {
			paths[i] = s.path
		}
		return cpLocalToRemote(ctx, auth, paths, dst, expectDir)
	}

	// Validate local destination upfront when multiple remote sources target local disk.
	if expectDir && !dst.isRemote {
		destEndsSlash := strings.HasSuffix(dst.path, "/") || strings.HasSuffix(dst.path, `\`)
		fi, serr := os.Stat(dst.path)
		if serr == nil && !fi.IsDir() {
			return fmt.Errorf("target %q is not a directory", dst.path)
		}
		if serr != nil && !destEndsSlash {
			return fmt.Errorf("target %q is not a directory", dst.path)
		}
	}

	for _, src := range srcs {
		switch {
		case !src.isRemote && dst.isRemote:
			if err := cpLocalToRemote(ctx, auth, []string{src.path}, dst, expectDir); err != nil {
				return err
			}
		case src.isRemote && !dst.isRemote:
			if err := cpRemoteToLocal(ctx, auth, src, dst.path, expectDir); err != nil {
				return err
			}
		case src.isRemote && dst.isRemote:
			if err := cpRemoteToRemote(ctx, auth, src, dst, expectDir); err != nil {
				return err
			}
		default:
			return errors.New("at least one of <src> or <dst> must be remote (<machine>:<path>)")
		}
	}
	_ = stdout
	return nil
}

func cpLocalToRemote(ctx context.Context, auth meshCLIAuth, localPaths []string, dst cpEndpoint, expectDir bool) error {
	singleFile := false
	if len(localPaths) == 1 && !expectDir {
		info, err := os.Lstat(localPaths[0])
		if err != nil {
			return err
		}
		singleFile = info.Mode().IsRegular()
	}
	spec := protocol.MeshDialSpec{
		Target: dst.machine,
		Kind:   protocol.MeshStreamCPPush,
		Path:   dst.path,
		Options: map[string]any{
			"singleFile": singleFile,
			"expectDir":  expectDir,
		},
	}
	streamCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	mc, wsConn, err := dialMeshStream(streamCtx, auth, spec)
	if err != nil {
		return err
	}
	defer wsConn.CloseNow()
	defer mc.Close()

	tw := tar.NewWriter(mc.DataWriter(protocol.MeshChanData))
	writeErr := meshcp.WritePaths(streamCtx, tw, localPaths)
	closeErr := tw.Close()
	if writeErr != nil {
		return writeErr
	}
	if closeErr != nil {
		return closeErr
	}
	if err := mc.WriteEOF(); err != nil {
		return err
	}
	return waitMeshExit(mc)
}

func cpRemoteToLocal(ctx context.Context, auth meshCLIAuth, src cpEndpoint, localDest string, expectDir bool) error {
	spec := protocol.MeshDialSpec{
		Target: src.machine,
		Kind:   protocol.MeshStreamCPPull,
		Path:   src.path,
	}
	streamCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	mc, wsConn, err := dialMeshStream(streamCtx, auth, spec)
	if err != nil {
		return err
	}
	defer wsConn.CloseNow()
	defer mc.Close()

	pr, pw := io.Pipe()
	readErrCh := make(chan error, 1)
	go func() {
		sawEOF := false
		for {
			frame, rerr := mc.ReadFrame()
			if rerr != nil {
				if errors.Is(rerr, io.EOF) {
					err := errors.New("cp_pull stream closed before remote exit confirmation")
					_ = pw.CloseWithError(err)
					readErrCh <- err
					return
				}
				_ = pw.CloseWithError(rerr)
				readErrCh <- rerr
				return
			}
			switch frame.Channel {
			case protocol.MeshChanData:
				if len(frame.Payload) > 0 {
					if _, werr := pw.Write(frame.Payload); werr != nil {
						_ = pw.CloseWithError(werr)
						readErrCh <- werr
						return
					}
				}
			case protocol.MeshChanEOF:
				sawEOF = true
				_ = pw.Close()
			case protocol.MeshChanExit:
				var ep protocol.MeshExitPayload
				if err := json.Unmarshal(frame.Payload, &ep); err != nil {
					perr := fmt.Errorf("invalid cp_pull exit payload: %w", err)
					_ = pw.CloseWithError(perr)
					readErrCh <- perr
					return
				}
				if ep.ExitCode != 0 {
					perr := fmt.Errorf("remote cp_pull failed (%d): %s", ep.ExitCode, ep.Message)
					_ = pw.CloseWithError(perr)
					readErrCh <- perr
					return
				}
				if !sawEOF {
					perr := errors.New("cp_pull exited without EOF marker")
					_ = pw.CloseWithError(perr)
					readErrCh <- perr
					return
				}
				_ = pw.Close()
				readErrCh <- nil
				return
			}
		}
	}()

	destEndsSlash := strings.HasSuffix(localDest, "/") || strings.HasSuffix(localDest, `\`)
	extractErr := meshcp.Extract(pr, localDest, meshcp.ExtractOptions{
		DestEndsSlash: destEndsSlash,
		ExpectDir:     expectDir,
	})
	if extractErr != nil {
		cancel()
		_ = pr.CloseWithError(extractErr)
		_ = wsConn.CloseNow()
		<-readErrCh
		return extractErr
	}
	_ = pr.Close()
	return <-readErrCh
}

func cpRemoteToRemote(ctx context.Context, auth meshCLIAuth, src, dst cpEndpoint, expectDir bool) error {
	pullSpec := protocol.MeshDialSpec{
		Target: src.machine,
		Kind:   protocol.MeshStreamCPPull,
		Path:   src.path,
	}
	pushSpec := protocol.MeshDialSpec{
		Target: dst.machine,
		Kind:   protocol.MeshStreamCPPush,
		Path:   dst.path,
		Options: map[string]any{
			"expectDir": expectDir,
		},
	}

	streamCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	pullMC, pullWS, err := dialMeshStream(streamCtx, auth, pullSpec)
	if err != nil {
		return err
	}
	defer pullWS.CloseNow()
	defer pullMC.Close()

	pushMC, pushWS, err := dialMeshStream(streamCtx, auth, pushSpec)
	if err != nil {
		return err
	}
	defer pushWS.CloseNow()
	defer pushMC.Close()

	// Monitor destination push exit/errors concurrently so any push failure immediately aborts pull.
	pushDone := make(chan error, 1)
	go func() {
		err := waitMeshExit(pushMC)
		if err != nil {
			cancel()
			_ = pullWS.CloseNow()
		}
		pushDone <- err
	}()

	var pullErr error
	sawEOF := false
	sawExit := false
pullLoop:
	for {
		frame, rerr := pullMC.ReadFrame()
		if rerr != nil {
			if errors.Is(rerr, io.EOF) {
				pullErr = errors.New("cp_pull stream closed before remote exit confirmation")
			} else {
				pullErr = rerr
			}
			cancel()
			_ = pushWS.CloseNow()
			break pullLoop
		}
		switch frame.Channel {
		case protocol.MeshChanData:
			if len(frame.Payload) > 0 {
				if _, werr := pushMC.WriteData(frame.Payload); werr != nil {
					pullErr = werr
					cancel()
					_ = pushWS.CloseNow()
					break pullLoop
				}
			}
		case protocol.MeshChanEOF:
			sawEOF = true
			if err := pushMC.WriteEOF(); err != nil {
				pullErr = err
				cancel()
				_ = pushWS.CloseNow()
				break pullLoop
			}
		case protocol.MeshChanExit:
			sawExit = true
			var ep protocol.MeshExitPayload
			if err := json.Unmarshal(frame.Payload, &ep); err != nil {
				pullErr = fmt.Errorf("invalid cp_pull exit payload: %w", err)
			} else if ep.ExitCode != 0 {
				pullErr = fmt.Errorf("remote cp_pull failed (%d): %s", ep.ExitCode, ep.Message)
			} else if !sawEOF {
				pullErr = errors.New("cp_pull exited without EOF marker")
			}
			if pullErr != nil {
				cancel()
				_ = pushWS.CloseNow()
			}
			break pullLoop
		}
	}

	pushErr := <-pushDone
	if pushErr != nil {
		return pushErr
	}
	if pullErr != nil {
		return pullErr
	}
	if !sawExit {
		return errors.New("cp_pull did not send exit confirmation")
	}
	return nil
}

func waitMeshExit(mc *protocol.MeshConn) error {
	for {
		frame, err := mc.ReadFrame()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return errors.New("mesh stream closed before remote exit confirmation")
			}
			return err
		}
		if frame.Channel == protocol.MeshChanExit {
			var ep protocol.MeshExitPayload
			if err := json.Unmarshal(frame.Payload, &ep); err != nil {
				return fmt.Errorf("invalid exit payload: %w", err)
			}
			if ep.ExitCode != 0 {
				if ep.Message != "" {
					return fmt.Errorf("%s", ep.Message)
				}
				return &cliExitError{code: ep.ExitCode, silent: true}
			}
			return nil
		}
	}
}

type forwardSpec struct {
	bindAddr   string
	localPort  int
	remotePort int
}

func parseForwardSpec(raw, defaultBind string) (forwardSpec, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return forwardSpec{}, errors.New("empty forward spec")
	}
	if defaultBind == "" {
		defaultBind = "127.0.0.1"
	}
	parts := strings.Split(raw, ":")
	switch len(parts) {
	case 1:
		p, err := strconv.Atoi(parts[0])
		if err != nil || p < 1 || p > 65535 {
			return forwardSpec{}, fmt.Errorf("invalid port %q", raw)
		}
		return forwardSpec{bindAddr: defaultBind, localPort: p, remotePort: p}, nil
	case 2:
		lp, err1 := strconv.Atoi(parts[0])
		rp, err2 := strconv.Atoi(parts[1])
		if err1 != nil || lp < 0 || lp > 65535 || err2 != nil || rp < 1 || rp > 65535 {
			return forwardSpec{}, fmt.Errorf("invalid forward spec %q", raw)
		}
		return forwardSpec{bindAddr: defaultBind, localPort: lp, remotePort: rp}, nil
	case 3:
		lp, err1 := strconv.Atoi(parts[1])
		rp, err2 := strconv.Atoi(parts[2])
		if err1 != nil || lp < 0 || lp > 65535 || err2 != nil || rp < 1 || rp > 65535 {
			return forwardSpec{}, fmt.Errorf("invalid forward spec %q", raw)
		}
		return forwardSpec{bindAddr: parts[0], localPort: lp, remotePort: rp}, nil
	default:
		return forwardSpec{}, fmt.Errorf("invalid forward spec %q (expected <port>, <local>:<remote>, or <bind>:<local>:<remote>)", raw)
	}
}

func runForward(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("forward", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var (
		hubURL    = fs.String("hub", "", "h8o-hub base URL")
		configDir = fs.String("config-dir", "", "orbit config directory")
		dataDir   = fs.String("data-dir", "", "orbit data directory")
		token     = fs.String("token", "", "optional client/dev token")
		bindAddr  = fs.String("bind", "127.0.0.1", "local bind address")
	)
	if err := parseFlagsPermuted(fs, args); err != nil {
		return err
	}
	pos := fs.Args()
	if len(pos) < 2 {
		return errors.New("usage: h8o forward [flags] <machine> <[bindAddr:]localPort:remotePort | remotePort>...")
	}
	target := pos[0]
	var specs []forwardSpec
	for _, raw := range pos[1:] {
		sp, err := parseForwardSpec(raw, *bindAddr)
		if err != nil {
			return err
		}
		specs = append(specs, sp)
	}
	auth, err := resolveMeshCLIAuth(*configDir, *dataDir, *hubURL, *token)
	if err != nil {
		return err
	}

	fwdCtx, cancelFwd := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer cancelFwd()

	var listeners []net.Listener
	defer func() {
		for _, ln := range listeners {
			_ = ln.Close()
		}
	}()

	var wg sync.WaitGroup
	for _, sp := range specs {
		addr := net.JoinHostPort(sp.bindAddr, strconv.Itoa(sp.localPort))
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			return fmt.Errorf("listen %s: %w", addr, err)
		}
		listeners = append(listeners, ln)
		actualAddr := ln.Addr().String()
		fmt.Fprintf(stdout, "%s -> %s:127.0.0.1:%d\n", actualAddr, target, sp.remotePort)

		wg.Add(1)
		go func(ln net.Listener, remotePort int) {
			defer wg.Done()
			for {
				conn, aerr := ln.Accept()
				if aerr != nil {
					return
				}
				wg.Add(1)
				go func(c net.Conn) {
					defer wg.Done()
					defer c.Close()
					_ = bridgeConnToMeshTCP(fwdCtx, auth, target, remotePort, c)
				}(conn)
			}
		}(ln, sp.remotePort)
	}

	<-fwdCtx.Done()
	for _, ln := range listeners {
		_ = ln.Close()
	}
	wg.Wait()
	return nil
}

func bridgeConnToMeshTCP(ctx context.Context, auth meshCLIAuth, target string, remotePort int, conn net.Conn) error {
	spec := protocol.MeshDialSpec{
		Target: target,
		Kind:   protocol.MeshStreamTCP,
		Host:   "127.0.0.1",
		Port:   remotePort,
	}
	streamCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	mc, wsConn, err := dialMeshStream(streamCtx, auth, spec)
	if err != nil {
		return err
	}
	defer wsConn.CloseNow()
	defer mc.Close()

	stopClose := context.AfterFunc(streamCtx, func() {
		_ = conn.Close()
		_ = wsConn.CloseNow()
	})
	defer stopClose()

	done := make(chan struct{}, 2)
	// Local TCP -> Mesh
	go func() {
		defer func() { done <- struct{}{} }()
		buf := make([]byte, meshCLIChunkSize)
		for {
			n, rerr := conn.Read(buf)
			if n > 0 {
				if _, werr := mc.WriteData(buf[:n]); werr != nil {
					cancel()
					return
				}
			}
			if rerr != nil {
				if errors.Is(rerr, io.EOF) {
					_ = mc.WriteEOF()
				} else {
					cancel()
				}
				return
			}
		}
	}()
	// Mesh -> Local TCP
	go func() {
		defer func() { done <- struct{}{} }()
		for {
			frame, rerr := mc.ReadFrame()
			if rerr != nil {
				cancel()
				_ = conn.Close()
				return
			}
			switch frame.Channel {
			case protocol.MeshChanData:
				if len(frame.Payload) > 0 {
					if _, werr := conn.Write(frame.Payload); werr != nil {
						cancel()
						_ = conn.Close()
						return
					}
				}
			case protocol.MeshChanEOF:
				if tc, ok := conn.(*net.TCPConn); ok {
					_ = tc.CloseWrite()
				}
			case protocol.MeshChanExit:
				cancel()
				_ = conn.Close()
				return
			}
		}
	}()
	<-done
	<-done
	return nil
}

func runDial(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("dial", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var (
		hubURL    = fs.String("hub", "", "h8o-hub base URL")
		configDir = fs.String("config-dir", "", "orbit config directory")
		dataDir   = fs.String("data-dir", "", "orbit data directory")
		token     = fs.String("token", "", "optional client/dev token")
	)
	if err := parseFlagsPermuted(fs, args); err != nil {
		return err
	}
	pos := fs.Args()
	if len(pos) != 2 {
		return errors.New("usage: h8o dial [flags] <machine> <port>")
	}
	target := pos[0]
	port, err := strconv.Atoi(pos[1])
	if err != nil || port < 1 || port > 65535 {
		return fmt.Errorf("invalid port %q", pos[1])
	}
	auth, err := resolveMeshCLIAuth(*configDir, *dataDir, *hubURL, *token)
	if err != nil {
		return err
	}
	spec := protocol.MeshDialSpec{
		Target: target,
		Kind:   protocol.MeshStreamTCP,
		Host:   "127.0.0.1",
		Port:   port,
	}
	streamCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	mc, wsConn, err := dialMeshStream(streamCtx, auth, spec)
	if err != nil {
		return err
	}
	defer wsConn.CloseNow()
	defer mc.Close()

	// stdin -> Mesh
	go func() {
		if stdin == nil {
			_ = mc.WriteEOF()
			return
		}
		buf := make([]byte, meshCLIChunkSize)
		for {
			n, rerr := stdin.Read(buf)
			if n > 0 {
				if _, werr := mc.WriteData(buf[:n]); werr != nil {
					return
				}
			}
			if rerr != nil {
				if errors.Is(rerr, io.EOF) {
					_ = mc.WriteEOF()
				}
				return
			}
		}
	}()

	// True full-duplex half-close: MeshChanEOF alone keeps reading/writing until MeshChanExit arrives.
	// When remote sends MeshChanExit (e.g. refused port or clean completion), return immediately without blocking on stdin.
	for {
		frame, rerr := mc.ReadFrame()
		if rerr != nil {
			if errors.Is(rerr, io.EOF) {
				return errors.New("mesh dial stream closed before remote exit confirmation")
			}
			return rerr
		}
		switch frame.Channel {
		case protocol.MeshChanData:
			if len(frame.Payload) > 0 {
				if _, werr := stdout.Write(frame.Payload); werr != nil {
					cancel()
					return fmt.Errorf("write stdout: %w", werr)
				}
			}
		case protocol.MeshChanEOF:
			// Remote finished sending; stay alive until stdin EOF lets remote send MeshChanExit.
		case protocol.MeshChanExit:
			var ep protocol.MeshExitPayload
			if err := json.Unmarshal(frame.Payload, &ep); err != nil {
				return fmt.Errorf("invalid dial exit payload: %w", err)
			}
			if ep.ExitCode != 0 {
				if ep.Message != "" {
					return fmt.Errorf("%s", ep.Message)
				}
				return &cliExitError{code: ep.ExitCode, silent: true}
			}
			return nil
		}
	}
}
