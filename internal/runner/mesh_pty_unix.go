//go:build linux || darwin

package runner

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

func resolveDefaultUnixShell() string {
	if sh := strings.TrimSpace(os.Getenv("SHELL")); sh != "" {
		if info, err := os.Stat(sh); err == nil && !info.IsDir() && info.Mode()&0o111 != 0 {
			return sh
		}
	}
	if _, err := os.Stat("/bin/bash"); err == nil {
		return "/bin/bash"
	}
	return "/bin/sh"
}

func (r *Runner) handleMeshPTY(ctx context.Context, mc *protocol.MeshConn, spec protocol.MeshDialSpec) error {
	argv := spec.Argv
	interactive := false
	if len(argv) == 0 {
		interactive = true
		argv = []string{resolveDefaultUnixShell(), "-l"}
	}
	if argv[0] == "" {
		return mc.WriteExit(1, "pty requires non-empty executable")
	}

	cwd := expandMeshPath(spec.CWD)
	if cwd == "" && interactive {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			cwd = home
		}
	}
	env, err := buildMeshEnv(spec.Env, "xterm-256color")
	if err != nil {
		return mc.WriteExit(1, err.Error())
	}

	cols, rows := spec.Cols, spec.Rows
	if cols <= 0 {
		cols = 80
	}
	if rows <= 0 {
		rows = 24
	}

	ptm, pts, err := openPTYPair(cols, rows)
	if err != nil {
		return mc.WriteExit(1, "open pty: "+err.Error())
	}

	cmd := exec.Command(argv[0], argv[1:]...)
	if cwd != "" {
		cmd.Dir = cwd
	}
	cmd.Env = env
	cmd.Stdin = pts
	cmd.Stdout = pts
	cmd.Stderr = pts
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setsid:  true,
		Setctty: true,
		Ctty:    0,
	}

	if err := cmd.Start(); err != nil {
		_ = pts.Close()
		_ = ptm.Close()
		return mc.WriteExit(1, err.Error())
	}
	_ = pts.Close()

	ptyPGID := cmd.Process.Pid
	lowerChildProcessGroupPriority(cmd, ptyPGID)
	ptyCtx, cancelPTY := context.WithCancel(ctx)
	defer cancelPTY()

	killGroup := func() {
		if ptyPGID > 0 {
			_ = syscall.Kill(-ptyPGID, syscall.SIGHUP)
			time.Sleep(100 * time.Millisecond)
			_ = syscall.Kill(-ptyPGID, syscall.SIGKILL)
		}
	}
	exited := make(chan struct{})
	stopWatcher := context.AfterFunc(ptyCtx, func() {
		select {
		case <-exited:
			return
		default:
			_ = ptm.Close()
			killGroup()
		}
	})
	defer stopWatcher()

	var (
		lastOutputNano atomic.Int64
		writingToWS    atomic.Bool
	)
	lastOutputNano.Store(time.Now().UnixNano())

	pumpDone := make(chan struct{})
	go func() {
		defer close(pumpDone)
		buf := make([]byte, meshIOChunkSize)
		for {
			n, rerr := ptm.Read(buf)
			if n > 0 {
				lastOutputNano.Store(time.Now().UnixNano())
				writingToWS.Store(true)
				_, werr := mc.WriteData(buf[:n])
				writingToWS.Store(false)
				lastOutputNano.Store(time.Now().UnixNano())
				if werr != nil {
					return
				}
			}
			if rerr != nil {
				if errors.Is(rerr, io.EOF) || errors.Is(rerr, syscall.EIO) || errors.Is(rerr, os.ErrClosed) {
					return
				}
				return
			}
		}
	}()

	// Dedicated PTY stdin writer goroutine so blocked writes never stall WS ReadFrame / disconnect / signals.
	stdinCh := make(chan stdinMsg, meshStdinQueueCap)
	go func() {
		var totalBytes int64
		var lastByte byte
		for {
			select {
			case <-ptyCtx.Done():
				return
			case <-exited:
				return
			case msg, ok := <-stdinCh:
				if !ok {
					return
				}
				if msg.eof {
					if isPTYCanonMode(ptm) {
						eofBytes := []byte{0x04}
						if totalBytes > 0 && lastByte != '\n' && lastByte != '\r' {
							eofBytes = []byte{0x04, 0x04}
						}
						_, _ = ptm.Write(eofBytes)
					}
					continue
				}
				if len(msg.data) > 0 {
					if n, werr := ptm.Write(msg.data); werr != nil {
						return
					} else if n > 0 {
						totalBytes += int64(n)
						lastByte = msg.data[n-1]
					}
				}
			}
		}
	}()

	go func() {
		for {
			frame, rerr := mc.ReadFrame()
			if rerr != nil {
				select {
				case <-exited:
				default:
					cancelPTY()
				}
				return
			}
			switch frame.Channel {
			case protocol.MeshChanData:
				if len(frame.Payload) > 0 {
					select {
					case stdinCh <- stdinMsg{data: frame.Payload}:
					case <-ptyCtx.Done():
						return
					case <-exited:
						return
					}
				}
			case protocol.MeshChanEOF:
				select {
				case stdinCh <- stdinMsg{eof: true}:
				case <-ptyCtx.Done():
				case <-exited:
				}
			case protocol.MeshChanResize:
				if c, rw, ok := parseMeshResizePayload(frame.Payload); ok {
					_ = setPTYWinsize(ptm, c, rw)
					if ptyPGID > 0 {
						_ = syscall.Kill(-ptyPGID, syscall.SIGWINCH)
					}
				}
			case protocol.MeshChanSignal:
				sigName := strings.TrimSpace(string(frame.Payload))
				if sigName != "" {
					sendProcessGroupSignal(cmd, &managedProcessTree{cmd: cmd, pgid: ptyPGID}, sigName)
				}
			}
		}
	}()

	waitErr := cmd.Wait()
	close(exited)

	// Drain PTY output without fixed-timer truncation: wait as long as bytes keep arriving or a WS write is active,
	// force-closing ptm & killing leftover silent background jobs only after 250ms of idle silence.
	const idleDrainTimeout = 250 * time.Millisecond
	lastOutputNano.Store(time.Now().UnixNano())
	ticker := time.NewTicker(50 * time.Millisecond)
drainLoop:
	for {
		select {
		case <-pumpDone:
			break drainLoop
		case <-ticker.C:
			if writingToWS.Load() {
				continue
			}
			idle := time.Since(time.Unix(0, lastOutputNano.Load()))
			if idle >= idleDrainTimeout {
				_ = ptm.Close()
				if ptyPGID > 0 {
					_ = syscall.Kill(-ptyPGID, syscall.SIGKILL)
				}
				<-pumpDone
				break drainLoop
			}
		}
	}
	ticker.Stop()
	_ = ptm.Close()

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
