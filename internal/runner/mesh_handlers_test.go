package runner

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

type pipeRWC struct {
	io.Reader
	io.Writer
	closers []io.Closer
}

func (p *pipeRWC) Close() error {
	var first error
	for _, c := range p.closers {
		if err := c.Close(); err != nil && first == nil {
			first = err
		}
	}
	return first
}

func newMeshConnPair() (client *protocol.MeshConn, server *protocol.MeshConn) {
	c2sR, c2sW := io.Pipe()
	s2cR, s2cW := io.Pipe()
	client = protocol.NewMeshConn(&pipeRWC{Reader: s2cR, Writer: c2sW, closers: []io.Closer{s2cR, c2sW}})
	server = protocol.NewMeshConn(&pipeRWC{Reader: c2sR, Writer: s2cW, closers: []io.Closer{c2sR, s2cW}})
	return client, server
}

func TestMeshExecHandler_ArgvEnvCwdBinaryAndExit(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell script test")
	}
	tmp := t.TempDir()
	r := &Runner{}

	client, server := newMeshConnPair()
	defer client.Close()
	defer server.Close()

	spec := protocol.MeshDialSpec{
		Kind: protocol.MeshStreamExec,
		CWD:  tmp,
		Env:  map[string]string{"ORBIT_TEST_VAR": "hello world"},
		Argv: []string{
			"/bin/sh", "-c",
			`printf "ARG1=%s\nARG2=%s\nENV=%s\nPWD=%s\n" "$1" "$2" "$ORBIT_TEST_VAR" "$(pwd)"; printf "ERR_LINE\n" >&2; cat; exit 42`,
			"sh",
			"arg with spaces & 'quotes'",
			"$NOT_EXPANDED",
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	done := make(chan error, 1)
	go func() {
		done <- r.handleMeshExec(ctx, server, spec)
	}()

	stdinPayload := []byte{0x00, 0x01, 0x02, 0xff, 'O', 'K'}
	if _, err := client.WriteData(stdinPayload); err != nil {
		t.Fatal(err)
	}
	if err := client.WriteEOF(); err != nil {
		t.Fatal(err)
	}

	var stdoutBuf, stderrBuf bytes.Buffer
	var exitCode int
	gotExit := false
	for !gotExit {
		f, err := client.ReadFrame()
		if err != nil {
			t.Fatalf("read frame: %v", err)
		}
		switch f.Channel {
		case protocol.MeshChanData:
			stdoutBuf.Write(f.Payload)
		case protocol.MeshChanStderr:
			stderrBuf.Write(f.Payload)
		case protocol.MeshChanExit:
			var ep protocol.MeshExitPayload
			if err := json.Unmarshal(f.Payload, &ep); err != nil {
				t.Fatalf("unmarshal exit: %v", err)
			}
			exitCode = ep.ExitCode
			gotExit = true
		}
	}

	if err := <-done; err != nil {
		t.Fatalf("handler err: %v", err)
	}
	if exitCode != 42 {
		t.Fatalf("exitCode = %d, want 42", exitCode)
	}
	if !bytes.Contains(stdoutBuf.Bytes(), []byte("ARG1=arg with spaces & 'quotes'\n")) {
		t.Fatalf("stdout missing exact ARG1: %q", stdoutBuf.String())
	}
	if !bytes.Contains(stdoutBuf.Bytes(), []byte("ARG2=$NOT_EXPANDED\n")) {
		t.Fatalf("stdout missing exact ARG2: %q", stdoutBuf.String())
	}
	if !bytes.Contains(stdoutBuf.Bytes(), []byte("ENV=hello world\n")) {
		t.Fatalf("stdout missing ENV: %q", stdoutBuf.String())
	}
	if !bytes.HasSuffix(stdoutBuf.Bytes(), stdinPayload) {
		t.Fatalf("stdout did not preserve binary stdin payload suffix: %x", stdoutBuf.Bytes())
	}
	if stderrBuf.String() != "ERR_LINE\n" {
		t.Fatalf("stderr = %q, want %q", stderrBuf.String(), "ERR_LINE\n")
	}
}

func TestMeshExecHandler_RejectsEmptyArgvAndBadEnv(t *testing.T) {
	t.Parallel()
	r := &Runner{}
	ctx := context.Background()

	cases := []protocol.MeshDialSpec{
		{Kind: protocol.MeshStreamExec},
		{Kind: protocol.MeshStreamExec, Argv: []string{"/bin/true"}, Env: map[string]string{"": "x"}},
		{Kind: protocol.MeshStreamExec, Argv: []string{"/bin/true"}, Env: map[string]string{"A=B": "x"}},
		{Kind: protocol.MeshStreamExec, Argv: []string{"/bin/true"}, Env: map[string]string{"K": "v\x00x"}},
	}
	for i, spec := range cases {
		client, server := newMeshConnPair()
		done := make(chan error, 1)
		go func() { done <- r.handleMeshExec(ctx, server, spec) }()
		f, err := client.ReadFrame()
		_ = client.Close()
		_ = server.Close()
		<-done
		if err != nil {
			t.Fatalf("case %d read frame: %v", i, err)
		}
		if f.Channel != protocol.MeshChanExit {
			t.Fatalf("case %d expected exit frame, got %d", i, f.Channel)
		}
		var ep protocol.MeshExitPayload
		if err := json.Unmarshal(f.Payload, &ep); err != nil || ep.ExitCode == 0 {
			t.Fatalf("case %d expected non-zero exit, got %+v err=%v", i, ep, err)
		}
	}
}

func TestMeshPTYHandler_SessionAndResize(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "linux" {
		t.Skip("Linux PTY ioctl test")
	}
	r := &Runner{}
	client, server := newMeshConnPair()
	defer client.Close()
	defer server.Close()

	spec := protocol.MeshDialSpec{
		Kind: protocol.MeshStreamPTY,
		Cols: 100,
		Rows: 33,
		Argv: []string{"/bin/sh", "-c", "stty size; read line; stty size; echo GOT:$line; exit 7"},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	done := make(chan error, 1)
	go func() { done <- r.handleMeshPTY(ctx, server, spec) }()

	var out bytes.Buffer
	resized := false
	exitCode := -1
	for exitCode == -1 {
		f, err := client.ReadFrame()
		if err != nil {
			t.Fatalf("read frame: %v (out=%q)", err, out.String())
		}
		switch f.Channel {
		case protocol.MeshChanData:
			out.Write(f.Payload)
			if !resized && strings.Contains(out.String(), "33 100") {
				resized = true
				if err := client.WriteResize(120, 44); err != nil {
					t.Fatal(err)
				}
				time.Sleep(50 * time.Millisecond)
				if _, err := client.WriteData([]byte("ping\n")); err != nil {
					t.Fatal(err)
				}
			}
		case protocol.MeshChanExit:
			var ep protocol.MeshExitPayload
			if err := json.Unmarshal(f.Payload, &ep); err != nil {
				t.Fatal(err)
			}
			exitCode = ep.ExitCode
		}
	}
	if err := <-done; err != nil {
		t.Fatalf("pty handler err: %v", err)
	}
	if exitCode != 7 {
		t.Fatalf("exitCode = %d, want 7 (out=%q)", exitCode, out.String())
	}
	if !strings.Contains(out.String(), "33 100") || !strings.Contains(out.String(), "44 120") || !strings.Contains(out.String(), "GOT:ping") {
		t.Fatalf("unexpected PTY output: %q", out.String())
	}
}

func TestMeshExecHandler_BlockedStdinKilledOnDisconnect(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell test")
	}
	r := &Runner{}
	client, server := newMeshConnPair()
	defer server.Close()

	spec := protocol.MeshDialSpec{
		Kind: protocol.MeshStreamExec,
		Argv: []string{"/bin/sh", "-c", "sleep 30"},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	done := make(chan error, 1)
	go func() { done <- r.handleMeshExec(ctx, server, spec) }()

	// Flood stdin so child pipe buffer fills up, then close client stream abruptly.
	big := bytes.Repeat([]byte("A"), 64<<10)
	for i := 0; i < 6; i++ {
		_, _ = client.WriteData(big)
	}
	_ = client.Close()

	select {
	case <-done:
		// Handler returned promptly without hanging on blocked stdin write.
	case <-time.After(4 * time.Second):
		t.Fatal("handleMeshExec hung on blocked stdin after disconnect")
	}
}

func TestMeshPTYHandler_PipedEOFExitsCleanly(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "linux" {
		t.Skip("Linux PTY ioctl test")
	}
	r := &Runner{}
	client, server := newMeshConnPair()
	defer client.Close()
	defer server.Close()

	spec := protocol.MeshDialSpec{
		Kind: protocol.MeshStreamPTY,
		Cols: 80,
		Rows: 24,
		Argv: []string{"cat"},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	done := make(chan error, 1)
	go func() { done <- r.handleMeshPTY(ctx, server, spec) }()

	if _, err := client.WriteData([]byte("hi\n")); err != nil {
		t.Fatal(err)
	}
	if err := client.WriteEOF(); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	exitCode := -1
	for exitCode == -1 {
		f, err := client.ReadFrame()
		if err != nil {
			t.Fatalf("read frame: %v (out=%q)", err, out.String())
		}
		if f.Channel == protocol.MeshChanData {
			out.Write(f.Payload)
		} else if f.Channel == protocol.MeshChanExit {
			var ep protocol.MeshExitPayload
			if err := json.Unmarshal(f.Payload, &ep); err != nil {
				t.Fatal(err)
			}
			exitCode = ep.ExitCode
		}
	}
	if err := <-done; err != nil {
		t.Fatalf("pty handler err: %v", err)
	}
	if exitCode != 0 {
		t.Fatalf("exitCode = %d, want 0", exitCode)
	}
	if !strings.Contains(out.String(), "hi") {
		t.Fatalf("expected PTY cat output to contain 'hi', got %q", out.String())
	}
}

func TestMeshCPHandler_TruncatedPushAndMaliciousTar(t *testing.T) {
	t.Parallel()
	r := &Runner{}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	tmp := t.TempDir()

	// 1. Malicious tar with ../escape rejected by handleMeshCPPush.
	client, server := newMeshConnPair()
	done := make(chan error, 1)
	go func() {
		done <- r.handleMeshCPPush(ctx, server, protocol.MeshDialSpec{
			Kind: protocol.MeshStreamCPPush,
			Path: filepath.Join(tmp, "dest") + "/",
		})
	}()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	_ = tw.WriteHeader(&tar.Header{Name: "../escape.txt", Mode: 0o644, Size: 4, Typeflag: tar.TypeReg})
	_, _ = tw.Write([]byte("evil"))
	_ = tw.Close()
	go func() {
		_, _ = client.WriteData(buf.Bytes())
		_ = client.WriteEOF()
	}()

	f, err := client.ReadFrame()
	_ = client.Close()
	_ = server.Close()
	<-done
	if err != nil {
		t.Fatalf("read frame: %v", err)
	}
	var ep protocol.MeshExitPayload
	if f.Channel != protocol.MeshChanExit || json.Unmarshal(f.Payload, &ep) != nil || ep.ExitCode == 0 {
		t.Fatalf("expected non-zero exit for malicious tar, got channel=%d payload=%q", f.Channel, f.Payload)
	}
	if _, err := os.Stat(filepath.Join(tmp, "escape.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("escape.txt should not have been created")
	}

	// 2. Truncated cp_push without EOF frame fails with non-zero exit (or closes cleanly without success).
	client2, server2 := newMeshConnPair()
	done2 := make(chan error, 1)
	go func() {
		done2 <- r.handleMeshCPPush(ctx, server2, protocol.MeshDialSpec{
			Kind: protocol.MeshStreamCPPush,
			Path: filepath.Join(tmp, "trunc"),
		})
	}()
	_ = client2.Close()
	_ = <-done2
}

func TestMeshTCPHandler_RejectsNonLoopbackAndBridgesLoopback(t *testing.T) {
	t.Parallel()
	r := &Runner{}
	ctx := context.Background()

	// Reject non-loopback host
	client, server := newMeshConnPair()
	done := make(chan error, 1)
	go func() {
		done <- r.handleMeshTCP(ctx, server, protocol.MeshDialSpec{
			Kind: protocol.MeshStreamTCP,
			Host: "10.0.0.1",
			Port: 80,
		})
	}()
	f, err := client.ReadFrame()
	_ = client.Close()
	_ = server.Close()
	<-done
	if err != nil {
		t.Fatalf("read frame: %v", err)
	}
	if f.Channel != protocol.MeshChanExit {
		t.Fatalf("expected exit frame, got %d", f.Channel)
	}
	var ep protocol.MeshExitPayload
	if err := json.Unmarshal(f.Payload, &ep); err != nil || ep.ExitCode == 0 {
		t.Fatalf("expected non-zero exit for non-loopback host, got %+v", ep)
	}

	// Bridge to loopback echo server
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	port := ln.Addr().(*net.TCPAddr).Port
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		_, _ = io.Copy(c, c)
	}()

	client2, server2 := newMeshConnPair()
	defer client2.Close()
	defer server2.Close()
	done2 := make(chan error, 1)
	go func() {
		done2 <- r.handleMeshTCP(ctx, server2, protocol.MeshDialSpec{
			Kind: protocol.MeshStreamTCP,
			Host: "127.0.0.1",
			Port: port,
		})
	}()

	msg := []byte("echo-over-mesh-tcp")
	if _, err := client2.WriteData(msg); err != nil {
		t.Fatal(err)
	}
	if err := client2.WriteEOF(); err != nil {
		t.Fatal(err)
	}
	var got bytes.Buffer
	for {
		fr, err := client2.ReadFrame()
		if err != nil {
			t.Fatalf("read frame: %v", err)
		}
		if fr.Channel == protocol.MeshChanData {
			got.Write(fr.Payload)
		} else if fr.Channel == protocol.MeshChanExit {
			break
		}
	}
	if err := <-done2; err != nil {
		t.Fatalf("tcp handler err: %v", err)
	}
	if !bytes.Equal(got.Bytes(), msg) {
		t.Fatalf("echo = %q, want %q", got.Bytes(), msg)
	}
}
