package runner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

func validateLoopbackHost(raw string) (string, error) {
	host := strings.TrimSpace(raw)
	if host == "" {
		return "127.0.0.1", nil
	}
	if strings.EqualFold(host, "localhost") {
		return "127.0.0.1", nil
	}
	ip := net.ParseIP(host)
	if ip != nil && ip.IsLoopback() {
		return host, nil
	}
	return "", fmt.Errorf("tcp mesh stream allows loopback target hosts only (got %q)", raw)
}

func (r *Runner) handleMeshTCP(ctx context.Context, mc *protocol.MeshConn, spec protocol.MeshDialSpec) error {
	if spec.Port < 1 || spec.Port > 65535 {
		return mc.WriteExit(1, fmt.Sprintf("invalid tcp port %d", spec.Port))
	}
	host, err := validateLoopbackHost(spec.Host)
	if err != nil {
		return mc.WriteExit(1, err.Error())
	}

	addr := net.JoinHostPort(host, strconv.Itoa(spec.Port))
	dialer := net.Dialer{Timeout: 10 * time.Second}
	conn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return mc.WriteExit(1, err.Error())
	}
	defer conn.Close()

	tcpCtx, cancelTCP := context.WithCancel(ctx)
	defer cancelTCP()
	stopWatcher := context.AfterFunc(tcpCtx, func() {
		_ = conn.Close()
	})
	defer stopWatcher()

	var (
		errMu    sync.Mutex
		firstErr error
	)
	recordErr := func(e error) {
		if e == nil {
			return
		}
		errMu.Lock()
		if firstErr == nil {
			firstErr = e
		}
		errMu.Unlock()
		cancelTCP()
		_ = conn.Close()
	}

	tcpDone := make(chan struct{})
	// Target TCP -> Mesh caller
	go func() {
		defer close(tcpDone)
		buf := make([]byte, meshIOChunkSize)
		for {
			n, rerr := conn.Read(buf)
			if n > 0 {
				if _, werr := mc.WriteData(buf[:n]); werr != nil {
					recordErr(werr)
					return
				}
			}
			if rerr != nil {
				if errors.Is(rerr, io.EOF) {
					_ = mc.WriteEOF()
					return
				}
				if tcpCtx.Err() == nil && !errors.Is(rerr, net.ErrClosed) {
					recordErr(rerr)
				}
				return
			}
		}
	}()

	// Mesh caller -> Target TCP. Keep reading after MeshChanEOF so abrupt WS disconnect closes conn immediately.
	wsEOF := make(chan struct{})
	var wsEOFOnce sync.Once
	markWSEOF := func() { wsEOFOnce.Do(func() { close(wsEOF) }) }

	wsDone := make(chan struct{})
	go func() {
		defer close(wsDone)
		defer markWSEOF()
		for {
			frame, rerr := mc.ReadFrame()
			if rerr != nil {
				cancelTCP()
				_ = conn.Close()
				return
			}
			switch frame.Channel {
			case protocol.MeshChanData:
				if len(frame.Payload) > 0 {
					if _, werr := conn.Write(frame.Payload); werr != nil {
						recordErr(werr)
						return
					}
				}
			case protocol.MeshChanEOF:
				if tc, ok := conn.(*net.TCPConn); ok {
					_ = tc.CloseWrite()
				} else {
					_ = conn.Close()
				}
				markWSEOF()
			}
		}
	}()

	<-tcpDone
	errMu.Lock()
	exitErr := firstErr
	errMu.Unlock()
	if exitErr == nil {
		select {
		case <-wsEOF:
		case <-tcpCtx.Done():
		}
	}

	errMu.Lock()
	exitErr = firstErr
	errMu.Unlock()
	if exitErr != nil {
		return mc.WriteExit(1, exitErr.Error())
	}
	_ = mc.WriteExit(0, "")
	return nil
}
