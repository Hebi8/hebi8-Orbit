package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/testutil"
)

func TestCLIPermissionModeFlagsNormalizeAndSetExplicitFull(t *testing.T) {
	ctx := context.Background()

	var createReqs []protocol.CreateTaskRequest
	var childReqs []protocol.CreateChildTaskRequest
	var followupReqs []protocol.FollowupTaskRequest

	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/projects/demo-app/tasks", func(w http.ResponseWriter, r *http.Request) {
		var req protocol.CreateTaskRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		createReqs = append(createReqs, req)
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(protocol.CreateTaskResponse{
			Task: protocol.TaskSummary{
				TaskID:           "tsk_new_1",
				ProjectID:        "demo-app",
				State:            protocol.TaskStateQueued,
				PreferredAdapter: req.Adapter,
			},
		})
	})
	mux.HandleFunc("POST /api/tasks/tsk_parent/children", func(w http.ResponseWriter, r *http.Request) {
		var req protocol.CreateChildTaskRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		childReqs = append(childReqs, req)
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(protocol.CreateTaskResponse{
			Task: protocol.TaskSummary{
				TaskID:           "tsk_child_1",
				ProjectID:        "demo-app",
				ParentTaskID:     "tsk_parent",
				State:            protocol.TaskStateQueued,
				PreferredAdapter: req.Adapter,
			},
		})
	})
	mux.HandleFunc("POST /api/tasks/tsk_1/followup", func(w http.ResponseWriter, r *http.Request) {
		var req protocol.FollowupTaskRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		followupReqs = append(followupReqs, req)
		_ = json.NewEncoder(w).Encode(protocol.FollowupTaskResponse{
			Mode: req.Mode,
			Task: protocol.TaskSummary{TaskID: "tsk_1", ProjectID: "demo-app"},
		})
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	var stdout, stderr bytes.Buffer

	if err := runTasks(ctx, []string{"new", "--hub", srv.URL, "--project", "demo-app", "--adapter", "agy", "--mode", "full", "--goal", "ship fix"}, &stdout, &stderr); err != nil {
		t.Fatalf("tasks new agy -mode full: %v (%s)", err, stderr.String())
	}
	if err := runTasks(ctx, []string{"new", "--hub", srv.URL, "--project", "demo-app", "--adapter", "codex", "--mode", "yolo", "--goal", "review diff"}, &stdout, &stderr); err != nil {
		t.Fatalf("tasks new codex -mode yolo: %v (%s)", err, stderr.String())
	}
	if err := runTasks(ctx, []string{"new", "--hub", srv.URL, "--project", "demo-app", "--adapter", "agy", "--mode", "auto", "--goal", "safe run"}, &stdout, &stderr); err != nil {
		t.Fatalf("tasks new agy -mode auto: %v (%s)", err, stderr.String())
	}
	if len(createReqs) != 3 {
		t.Fatalf("expected 3 create task requests, got %d", len(createReqs))
	}
	if createReqs[0].Config["mode"] != "yolo" || !createReqs[0].ExplicitFullPermission {
		t.Fatalf("agy -mode full mismatch: %+v", createReqs[0])
	}
	if createReqs[1].Config["mode"] != "full" || !createReqs[1].ExplicitFullPermission {
		t.Fatalf("codex -mode yolo mismatch: %+v", createReqs[1])
	}
	if createReqs[2].Config["mode"] != "auto" || createReqs[2].ExplicitFullPermission {
		t.Fatalf("agy -mode auto mismatch: %+v", createReqs[2])
	}

	if err := runTasks(ctx, []string{"followup", "tsk_1", "--hub", srv.URL, "--message", "continue", "--adapter", "agy", "--effort", "high", "--perm-mode", "full"}, &stdout, &stderr); err != nil {
		t.Fatalf("tasks followup: %v (%s)", err, stderr.String())
	}
	if len(followupReqs) != 1 || followupReqs[0].Config["mode"] != "yolo" || followupReqs[0].Config["thought_level"] != "high" || !followupReqs[0].ExplicitFullPermission {
		t.Fatalf("followup mismatch: %+v", followupReqs)
	}

	t.Setenv("ORBIT_RUNNER_SOCK", "")
	t.Setenv("ORBIT_DELEGATE_TOKEN", "")
	if err := runChild(ctx, []string{"spawn", "--hub", srv.URL, "--parent", "tsk_parent", "--adapter", "agy", "--mode", "full", "--goal", "audit"}, &stdout, &stderr); err != nil {
		t.Fatalf("child spawn HTTP: %v (%s)", err, stderr.String())
	}
	if len(childReqs) != 1 || childReqs[0].Config["mode"] != "yolo" || !childReqs[0].ExplicitFullPermission {
		t.Fatalf("child spawn HTTP mismatch: %+v", childReqs)
	}

	sockPath := filepath.Join(testutil.TempDir(t), "runner.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	defer func() {
		_ = ln.Close()
		_ = os.Remove(sockPath)
	}()
	var sockPayload map[string]any
	sockMux := http.NewServeMux()
	sockMux.HandleFunc("/delegate/spawn", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&sockPayload)
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(protocol.CreateTaskResponse{
			Task: protocol.TaskSummary{TaskID: "tsk_child_sock", ParentTaskID: "tsk_parent", ProjectID: "demo-app", PreferredAdapter: protocol.AdapterCodex},
		})
	})
	sockSrv := &http.Server{Handler: sockMux}
	go func() { _ = sockSrv.Serve(ln) }()
	defer sockSrv.Close()

	t.Setenv("ORBIT_RUNNER_SOCK", sockPath)
	t.Setenv("ORBIT_DELEGATE_TOKEN", "tok-test")
	if err := runChild(ctx, []string{"spawn", "--adapter", "codex", "--mode", "yolo", "--goal", "review"}, &stdout, &stderr); err != nil {
		t.Fatalf("child spawn socket: %v (%s)", err, stderr.String())
	}
	cfgMap, _ := sockPayload["config"].(map[string]any)
	if cfgMap["mode"] != "full" || sockPayload["explicitFullPermission"] != true {
		t.Fatalf("child spawn socket mismatch: %+v", sockPayload)
	}
}
