package mcpserver

import (
	"bytes"
	"context"
	"io"
	"strings"
	"testing"
)

type readBackend struct {
	output    *bytes.Buffer
	confirmed int
	t         *testing.T
}

func (b *readBackend) CallDelegate(_ context.Context, action string, payload map[string]any) ([]byte, error) {
	if action != "bus-read" {
		b.t.Fatal(action)
	}
	if payload["ack"] != nil {
		if !strings.Contains(b.output.String(), "user correction") || strings.Contains(b.output.String(), "body_sha256") {
			b.t.Fatal("premature receipt or metadata leak")
		}
		b.confirmed++
		return []byte(`{"ok":true}`), nil
	}
	if payload["defer_ack"] != true {
		b.t.Fatal("MCP requested a destructive read")
	}
	return []byte(`{"messages":[{"body":"user correction"}],"input_receipts":[{"attempt_id":"a","msg_id":"m","body_sha256":"test"}]}`), nil
}

type shortOutput struct{}

func (shortOutput) Write(p []byte) (int, error) { return len(p) - 1, nil }

func TestBusReadConfirmsOnlyAfterCompleteMCPWrite(t *testing.T) {
	const req = `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"bus_read","arguments":{}}}` + "\n"
	var output bytes.Buffer
	backend := &readBackend{output: &output, t: t}
	s := New(backend, io.Discard)
	if err := s.ServeStdio(t.Context(), strings.NewReader(req), shortOutput{}); err != io.ErrShortWrite || backend.confirmed != 0 {
		t.Fatalf("failed write: %v, %d", err, backend.confirmed)
	}
	if err := s.ServeStdio(t.Context(), strings.NewReader(req), &output); err != nil || backend.confirmed != 1 {
		t.Fatalf("successful write: %v, %d", err, backend.confirmed)
	}
}
