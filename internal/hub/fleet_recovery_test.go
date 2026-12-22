package hub

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/updater"
)

func TestFleetIgnoresDelayedProgressAfterFailureAndDuringRetry(t *testing.T) {
	t.Parallel()
	srv, st, cancel := newUpdateTestServer(t, "v0.3.2", "", nil)
	defer func() { cancel(); srv.Shutdown(); st.Close() }()
	const id = "worker-a"
	const tag = "v0.4.0"
	rc := newRunnerConn(id, "current", nil, nil, nil)
	srv.runners.register(rc)
	defer srv.runners.unregister(rc)
	u := srv.updates
	u.mu.Lock()
	u.running = true
	u.previousInstances[id] = rc.runnerInstanceID
	u.job = &protocol.FleetUpdateJobStatus{ID: "retry", MachineIDs: []string{id}, Version: tag, State: protocol.UpdateChecking}
	u.mu.Unlock()
	step := func(job string, state protocol.NodeUpdateState, want protocol.NodeUpdateState) {
		t.Helper()
		raw, _ := json.Marshal(protocol.RunnerUpdateProgressFrame{JobID: job, Version: tag, State: state})
		srv.handleRunnerFrame(t.Context(), rc, protocol.RunnerMsgUpdateProgress, raw)
		u.mu.Lock()
		defer u.mu.Unlock()
		if got := u.nodes[id].State; got != want {
			t.Fatalf("%s %s: got %s, want %s", job, state, got, want)
		}
	}
	srv.setUpdateNode(id, protocol.UpdateDownloading, "", tag)
	step("previous", protocol.UpdateInstalling, protocol.UpdateDownloading)
	step("retry", protocol.UpdateVerifying, protocol.UpdateVerifying)
	step("retry", protocol.UpdateDownloading, protocol.UpdateVerifying)
	srv.setUpdateNode(id, protocol.UpdateFailed, "disk full", tag)
	step("retry", protocol.UpdateInstalling, protocol.UpdateFailed)
	step("", protocol.UpdateVerifying, protocol.UpdateFailed)
	u.mu.Lock()
	u.settleJobLocked()
	job := cloneUpdateJob(u.job)
	u.mu.Unlock()
	if job.State != protocol.UpdateFailed || job.Failures[id] != "disk full" {
		t.Fatalf("%+v", job)
	}
}

func TestFleetTimeoutDoesNotStarveOtherMachinesAndRetryIsScoped(t *testing.T) {
	t.Parallel()
	const tag = "v0.4.0"
	const name = "h8o-client-v0.4.0-darwin-arm64.zip"
	const prefix = "/Hebi8/hebi8-Orbit/releases/download/" + tag + "/"
	sha := fmt.Sprintf("%x", sha256.Sum256([]byte("bundle")))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != prefix+"SHA256SUMS.txt" {
			http.NotFound(w, r)
			return
		}
		fmt.Fprintln(w, sha, name)
	}))
	defer server.Close()
	srv, st, cancel := newUpdateTestServer(t, tag, "", nil)
	t.Cleanup(func() { cancel(); srv.Shutdown(); st.Close() })
	rel := &protocol.ReleaseInfo{Tag: tag, ChecksumsURL: server.URL + prefix + "SHA256SUMS.txt", Assets: []protocol.ReleaseAsset{{Name: name, URL: server.URL + prefix + name, SHA256: sha}}}
	u := srv.updates
	u.mu.Lock()
	u.config.AutoCheck = false
	u.client = updater.Client{BaseURL: server.URL, HTTP: server.Client()}
	u.latest = rel
	u.reconnectInterval = 5 * time.Millisecond
	u.reconnectTimeout = 1200 * time.Millisecond
	u.mu.Unlock()
	machines := map[string]protocol.MachineConfig{}
	for _, id := range []string{"node-a", "node-b", "node-c", "node-d", "node-e", "node-f"} {
		machines[id] = protocol.MachineConfig{DisplayName: id, Transport: protocol.TransportRemoteWS}
	}
	if err := st.SyncRegistry(t.Context(), t.TempDir(), protocol.ProjectsConfig{SchemaVersion: 1}, protocol.MachinesConfig{SchemaVersion: 1, Machines: machines}); err != nil {
		t.Fatal(err)
	}
	connect := func(id, instance, v string) *runnerConn {
		caps := []string{protocol.RunnerCapAppBundle}
		_, err := st.ReconcileRunnerHello(t.Context(), protocol.RunnerHelloFrame{ProtocolVersion: 1, MachineID: id, RunnerInstanceID: instance, RunnerVersion: v, OS: "darwin", Arch: "arm64", Capabilities: caps}, 45000)
		if err != nil {
			t.Errorf("connect: %v", err)
			return nil
		}
		rc := newRunnerConn(id, instance, nil, caps, nil)
		rc.goos, rc.arch = "darwin", "arm64"
		srv.runners.register(rc)
		t.Cleanup(func() { srv.runners.unregister(rc) })
		return rc
	}
	trigger := func(input string, expected int) protocol.FleetUpdateJobStatus {
		t.Helper()
		rec := httptest.NewRecorder()
		srv.handleUpdateApply(rec, httptest.NewRequest("POST", "/api/v1/updates/apply", strings.NewReader(input)))
		if rec.Code != expected {
			t.Fatalf("apply %s: %d %s", input, rec.Code, rec.Body.String())
		}
		var res protocol.TriggerUpdateResponse
		if expected == http.StatusAccepted {
			if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
				t.Fatal(err)
			}
		}
		return res.Job
	}
	wait := func() protocol.FleetUpdateStatusResponse {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			u.mu.Lock()
			running := u.running
			u.mu.Unlock()
			if !running {
				return srv.updateStatus(t.Context())
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatal("job never finished")
		return protocol.FleetUpdateStatusResponse{}
	}
	var wg sync.WaitGroup
	respond := func(rc *runnerConn, stall bool) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for _, op := range []string{"self_update", "self_update_restart"} {
				select {
				case f := <-rc.sendCh:
					var rpc protocol.RunnerRPCFrame
					if json.Unmarshal(f.data, &rpc) != nil || rpc.Op != op {
						t.Errorf("unexpected RPC %s", rpc.Op)
						return
					}
					if op == "self_update" && rpc.Args["jobId"] == "" {
						t.Error("missing job id")
					}
					rc.resolveRPC(protocol.RunnerRPCResultFrame{RequestID: rpc.RequestID, OK: true})
				case <-time.After(5 * time.Second):
					t.Errorf("%s no %s", rc.machineID, op)
					return
				}
			}
			srv.runners.unregister(rc)
			if !stall {
				connect(rc.machineID, "new-"+rc.machineID, tag)
			}
		}()
	}
	for id := range machines {
		respond(connect(id, id+"-old", "v0.3.2"), id == "node-a" || id == "node-b")
	}
	j := trigger(`{"target":"all"}`, http.StatusAccepted)
	result := wait()
	wg.Wait()
	if result.FleetJob.State != protocol.UpdatePartial || len(result.FleetJob.Failures) != 2 {
		t.Fatalf("mixed job %+v", result.FleetJob)
	}
	for _, n := range result.Nodes {
		if !n.IsPrimaryHub && n.MachineID != "node-a" && n.MachineID != "node-b" && n.State != protocol.UpdateSucceeded {
			t.Fatalf("skipped healthy machine: %+v", n)
		}
	}
	connect("node-a", "node-a-late", tag)
	for _, n := range srv.updateStatus(t.Context()).Nodes {
		if n.MachineID == "node-a" && (n.State != protocol.UpdateUpToDate || n.Detail != "") {
			t.Fatalf("stale failure: %+v", n)
		}
	}
	trigger(`{"target":"failed","retryJobId":"stale"}`, http.StatusConflict)
	respond(connect("node-b", "node-b-retry", "v0.3.2"), false)
	retry := trigger(fmt.Sprintf(`{"target":"failed","retryJobId":%q,"version":%q}`, j.ID, tag), http.StatusAccepted)
	result = wait()
	wg.Wait()
	if result.FleetJob.ID != retry.ID || result.FleetJob.State != protocol.UpdateSucceeded || len(result.History) != 1 || len(result.History[0].Failures) != 2 {
		t.Fatalf("retry %+v, history %+v", result.FleetJob, result.History)
	}
	for id := range machines {
		if rc := srv.runners.get(id); rc == nil || len(rc.sendCh) != 0 {
			t.Fatalf("unexpected second update to %s", id)
		}
	}
}
