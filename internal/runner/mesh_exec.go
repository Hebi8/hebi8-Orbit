package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

const (
	meshIOChunkSize   = 32 << 10
	meshStdinQueueCap = 32
)

func (r *Runner) registerDefaultMeshHandlers() {
	r.RegisterMeshStreamHandler(protocol.MeshStreamPing, defaultMeshPingHandler)
	r.RegisterMeshStreamHandler(protocol.MeshStreamExec, r.handleMeshExec)
	r.RegisterMeshStreamHandler(protocol.MeshStreamPTY, r.handleMeshPTY)
	r.RegisterMeshStreamHandler(protocol.MeshStreamCPPush, r.handleMeshCPPush)
	r.RegisterMeshStreamHandler(protocol.MeshStreamCPPull, r.handleMeshCPPull)
	r.RegisterMeshStreamHandler(protocol.MeshStreamTCP, r.handleMeshTCP)
}

func expandMeshPath(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	if p == "~" {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			return home
		}
		return p
	}
	if strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`) {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			return filepath.Join(home, p[2:])
		}
	}
	return p
}

func resolveExecDefaultShell() []string {
	if runtime.GOOS == "windows" {
		if _, err := exec.LookPath("cmd.exe"); err == nil {
			return []string{"cmd.exe"}
		}
		return []string{"powershell.exe", "-NoLogo"}
	}
	if sh := strings.TrimSpace(os.Getenv("SHELL")); sh != "" {
		if info, err := os.Stat(sh); err == nil && !info.IsDir() && info.Mode()&0o111 != 0 {
			return []string{sh}
		}
	}
	if _, err := os.Stat("/bin/sh"); err == nil {
		return []string{"/bin/sh"}
	}
	return []string{"/bin/bash"}
}

func buildMeshEnv(extra map[string]string, defaultTERM string) ([]string, error) {
	base := os.Environ()
	if len(extra) == 0 && defaultTERM == "" {
		return base, nil
	}
	envMap := make(map[string]string, len(base)+len(extra)+1)
	order := make([]string, 0, len(base)+len(extra)+1)
	set := func(k, v string) {
		if _, exists := envMap[k]; !exists {
			order = append(order, k)
		}
		envMap[k] = v
	}
	for _, entry := range base {
		k, v, ok := strings.Cut(entry, "=")
		if ok && k != "" {
			set(k, v)
		}
	}
	for k, v := range extra {
		if k == "" || strings.ContainsAny(k, "=\x00") {
			return nil, fmt.Errorf("invalid env key %q", k)
		}
		if strings.ContainsRune(v, '\x00') {
			return nil, fmt.Errorf("invalid env value for %q: contains NUL byte", k)
		}
		set(k, v)
	}
	if defaultTERM != "" {
		if strings.TrimSpace(envMap["TERM"]) == "" {
			set("TERM", defaultTERM)
		}
	}
	out := make([]string, 0, len(order))
	for _, k := range order {
		out = append(out, k+"="+envMap[k])
	}
	return out, nil
}

type stdinMsg struct {
	data []byte
	eof  bool
}

func (r *Runner) handleMeshExec(ctx context.Context, mc *protocol.MeshConn, spec protocol.MeshDialSpec) error {
	argv := spec.Argv
	if len(argv) == 0 && optionBool(spec.Options, "shell") {
		argv = resolveExecDefaultShell()
	}
	if len(argv) == 0 || argv[0] == "" {
		return mc.WriteExit(1, "exec requires non-empty argv")
	}
	env, err := buildMeshEnv(spec.Env, "")
	if err != nil {
		return mc.WriteExit(1, err.Error())
	}
	cwd := expandMeshPath(spec.CWD)

	cmd := exec.Command(argv[0], argv[1:]...)
	if cwd != "" {
		cmd.Dir = cwd
	}
	cmd.Env = env
	prepareManagedProcessTree(cmd)

	stdinPipe, err := cmd.StdinPipe()
	if err != nil {
		return mc.WriteExit(1, err.Error())
	}
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdinPipe.Close()
		return mc.WriteExit(1, err.Error())
	}
	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		_ = stdinPipe.Close()
		_ = stdoutPipe.Close()
		return mc.WriteExit(1, err.Error())
	}

	tree, err := startManagedProcessTree(cmd)
	if err != nil {
		return mc.WriteExit(1, err.Error())
	}
	defer tree.Terminate()

	execCtx, cancelExec := context.WithCancel(ctx)
	defer cancelExec()

	stopKillWatcher := context.AfterFunc(execCtx, func() {
		_ = stdinPipe.Close()
		tree.Terminate()
	})
	defer stopKillWatcher()

	var (
		lastOutputNano atomic.Int64
		activeWrites   atomic.Int32
	)
	lastOutputNano.Store(time.Now().UnixNano())

	pumpPipe := func(src io.Reader, channel byte) {
		buf := make([]byte, meshIOChunkSize)
		for {
			n, rerr := src.Read(buf)
			if n > 0 {
				now := time.Now().UnixNano()
				lastOutputNano.Store(now)
				activeWrites.Add(1)
				_, werr := mc.DataWriter(channel).Write(buf[:n])
				activeWrites.Add(-1)
				lastOutputNano.Store(time.Now().UnixNano())
				if werr != nil {
					return
				}
			}
			if rerr != nil {
				return
			}
		}
	}

	var ioWG sync.WaitGroup
	ioWG.Add(2)
	go func() {
		defer ioWG.Done()
		pumpPipe(stdoutPipe, protocol.MeshChanData)
	}()
	go func() {
		defer ioWG.Done()
		pumpPipe(stderrPipe, protocol.MeshChanStderr)
	}()

	ioDone := make(chan struct{})
	go func() {
		ioWG.Wait()
		close(ioDone)
	}()

	// Dedicated stdin writer goroutine so a child that stops reading stdin never blocks WS ReadFrame.
	stdinCh := make(chan stdinMsg, meshStdinQueueCap)
	go func() {
		for {
			select {
			case <-execCtx.Done():
				_ = stdinPipe.Close()
				return
			case msg, ok := <-stdinCh:
				if !ok || msg.eof {
					_ = stdinPipe.Close()
					return
				}
				if len(msg.data) > 0 {
					if _, werr := stdinPipe.Write(msg.data); werr != nil {
						_ = stdinPipe.Close()
						return
					}
				}
			}
		}
	}()

	doneCh := make(chan struct{})
	go func() {
		for {
			frame, rerr := mc.ReadFrame()
			if rerr != nil {
				select {
				case <-doneCh:
				default:
					cancelExec()
				}
				return
			}
			switch frame.Channel {
			case protocol.MeshChanData:
				if len(frame.Payload) > 0 {
					select {
					case stdinCh <- stdinMsg{data: frame.Payload}:
					case <-execCtx.Done():
						return
					case <-doneCh:
						return
					}
				}
			case protocol.MeshChanEOF:
				select {
				case stdinCh <- stdinMsg{eof: true}:
				case <-execCtx.Done():
				case <-doneCh:
				}
			case protocol.MeshChanSignal:
				sigName := strings.TrimSpace(string(frame.Payload))
				if sigName != "" {
					sendProcessGroupSignal(cmd, tree, sigName)
				}
			}
		}
	}()

	// Use Process.Wait() (or wait after a short pipe drain) so background descendants holding stdout/stderr
	// never deadlock exit while normal short-lived commands still drain 100% of stdout/stderr before exit.
	waitDone := make(chan error, 1)
	go func() {
		state, werr := cmd.Process.Wait()
		if werr != nil {
			waitDone <- werr
			return
		}
		if !state.Success() {
			waitDone <- &exec.ExitError{ProcessState: state}
			return
		}
		waitDone <- nil
	}()

	var waitErr error
	select {
	case <-ioDone:
		waitErr = <-waitDone
	case waitErr = <-waitDone:
		// Main process exited; keep draining stdout/stderr while bytes flow or a WS write is active,
		// closing pipes only after 250ms of idle silence so inherited background descendants can't hang exit.
		const idleDrainTimeout = 250 * time.Millisecond
		lastOutputNano.Store(time.Now().UnixNano())
		ticker := time.NewTicker(50 * time.Millisecond)
	drainLoop:
		for {
			select {
			case <-ioDone:
				break drainLoop
			case <-ticker.C:
				if activeWrites.Load() > 0 {
					continue
				}
				if time.Since(time.Unix(0, lastOutputNano.Load())) >= idleDrainTimeout {
					_ = stdoutPipe.Close()
					_ = stderrPipe.Close()
					<-ioDone
					break drainLoop
				}
			}
		}
		ticker.Stop()
	}

	close(doneCh)
	_ = stdinPipe.Close()
	_ = stdoutPipe.Close()
	_ = stderrPipe.Close()
	tree.Release()

	exitCode := 0
	errMsg := ""
	if waitErr != nil {
		var exitErr *exec.ExitError
		if errors.As(waitErr, &exitErr) {
			exitCode = exitErr.ExitCode()
		} else {
			exitCode = 1
			errMsg = waitErr.Error()
		}
	}
	return mc.WriteExit(exitCode, errMsg)
}

func parseMeshResizePayload(raw []byte) (cols, rows int, ok bool) {
	var p protocol.MeshResizePayload
	if err := json.Unmarshal(raw, &p); err != nil {
		return 0, 0, false
	}
	if p.Cols <= 0 || p.Rows <= 0 {
		return 0, 0, false
	}
	return p.Cols, p.Rows, true
}
