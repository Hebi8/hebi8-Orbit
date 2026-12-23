package runner

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

func TestRunnerMeshOpenStreamPingAndCustomHandler(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	joined := make(chan struct{}, 1)
	var gotAuth, gotMachine string
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/mesh/join/", func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotMachine = r.Header.Get("X-Orbit-Machine-Id")
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			t.Errorf("accept join ws: %v", err)
			return
		}
		conn.SetReadLimit(-1)
		defer conn.CloseNow()
		select {
		case joined <- struct{}{}:
		default:
		}

		nc := websocket.NetConn(r.Context(), conn, websocket.MessageBinary)
		mc := protocol.NewMeshConn(nc)
		if _, err := mc.WriteData([]byte("echo-test")); err != nil {
			t.Errorf("WriteData: %v", err)
			return
		}
		if err := mc.WriteEOF(); err != nil {
			t.Errorf("WriteEOF: %v", err)
			return
		}
		f1, err := mc.ReadFrame()
		if err != nil || f1.Channel != protocol.MeshChanData || string(f1.Payload) != "echo-test" {
			t.Errorf("unexpected echoed frame: %+v err=%v", f1, err)
			return
		}
		f2, err := mc.ReadFrame()
		if err != nil || f2.Channel != protocol.MeshChanExit {
			t.Errorf("unexpected exit frame: %+v err=%v", f2, err)
			return
		}
		var exit protocol.MeshExitPayload
		if err := json.Unmarshal(f2.Payload, &exit); err != nil || exit.ExitCode != 0 {
			t.Errorf("unexpected exit payload: %+v err=%v", exit, err)
		}
	})

	ts := httptest.NewServer(mux)
	defer ts.Close()
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws/runner"

	r := &Runner{
		cfg:      Config{MachineID: "node-target"},
		hubWSURL: wsURL,
		runCtx:   ctx,
	}

	// Missing fields rejected.
	if _, err := r.handleMeshOpenStreamRPC(map[string]any{"kind": "ping"}); err == nil {
		t.Fatal("expected error for missing streamId/joinToken")
	}
	// Unregistered non-ping kind rejected.
	if _, err := r.handleMeshOpenStreamRPC(map[string]any{
		"streamId":  "s-unreg",
		"joinToken": "tok-unreg",
		"kind":      "exec",
		"spec":      map[string]any{"kind": "exec"},
	}); err == nil {
		t.Fatal("expected error for unregistered mesh stream kind")
	}

	// Built-in ping returns immediately and connects independently.
	start := time.Now()
	res, err := r.handleMeshOpenStreamRPC(map[string]any{
		"streamId":  "stream-1",
		"joinToken": "secret-join-tok",
		"kind":      "ping",
		"spec":      map[string]any{"kind": "ping"},
	})
	if err != nil || !res.Accepted {
		t.Fatalf("handleMeshOpenStreamRPC ping: res=%+v err=%v", res, err)
	}
	if time.Since(start) > 250*time.Millisecond {
		t.Fatalf("handleMeshOpenStreamRPC blocked control plane for %s", time.Since(start))
	}

	select {
	case <-joined:
	case <-time.After(3 * time.Second):
		t.Fatal("runner did not dial /api/v1/mesh/join/stream-1")
	}
	if gotAuth != "Bearer secret-join-tok" || gotMachine != "node-target" {
		t.Fatalf("unexpected join headers: auth=%q machine=%q", gotAuth, gotMachine)
	}

	// Register custom handler for exec and verify lookup succeeds.
	called := make(chan string, 1)
	r.RegisterMeshStreamHandler(protocol.MeshStreamExec, func(_ context.Context, _ *protocol.MeshConn, spec protocol.MeshDialSpec) error {
		called <- strings.Join(spec.Argv, " ")
		return nil
	})
	if _, ok := r.meshHandlerFor(protocol.MeshStreamExec); !ok {
		t.Fatal("expected registered exec handler")
	}

	r.wg.Wait()
	_ = called
}
