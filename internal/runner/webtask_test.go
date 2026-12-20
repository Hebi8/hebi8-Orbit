package runner

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestWebTaskSocketOptIn(t *testing.T) {
	if _, err := callWebTask(t.Context(), "", nil); err == nil {
		t.Fatal("implicit worker")
	}
	if runtime.GOOS == "windows" {
		t.Skip("Unix socket test")
	}
	root, err := os.MkdirTemp("", "wt-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(root)
	socket := filepath.Join(root, "worker.sock")
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	fail := make(chan string, 1)
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var q map[string]string
		if r.Method != "POST" || r.Host != "worker" || r.URL.Path != "/task" || json.NewDecoder(r.Body).Decode(&q) != nil || q["op"] != "preview" {
			fail <- "wrong endpoint"
			w.WriteHeader(400)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]bool{"ok": true})
	})}
	go srv.Serve(ln)
	defer srv.Shutdown(context.Background())
	out, err := callWebTask(t.Context(), socket, map[string]any{"op": "preview"})
	select {
	case msg := <-fail:
		t.Fatal(msg)
	default:
	}
	if err != nil || out["ok"] != true {
		t.Fatal(err, out)
	}
}
