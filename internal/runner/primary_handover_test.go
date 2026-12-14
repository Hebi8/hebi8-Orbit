package runner_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
	"gopkg.in/yaml.v3"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/runner"
)

func TestPrimaryHandoverTwoNodes(t *testing.T) {
	env := newTestEnv(t)
	post := func(dry bool) (int, protocol.HubHandoverResponse, string) {
		res, body := env.apiReq("POST", "/api/network/handover", protocol.HubHandoverRequest{TargetMachineID: "mac-node", DryRun: dry}, nil)
		var reply protocol.HubHandoverResponse
		_ = json.Unmarshal(body, &reply)
		return res.StatusCode, reply, string(body)
	}
	if status, _, _ := post(true); status != 409 {
		t.Fatalf("offline status %d", status)
	}
	dir := t.TempDir()
	cfgDir := filepath.Join(dir, "config")
	if err := os.Mkdir(cfgDir, 0700); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := listener.Addr().String()
	listener.Close()
	origin := "http://" + addr
	if err = os.WriteFile(filepath.Join(cfgDir, "hub.yaml"), []byte(fmt.Sprintf("listenAddr: %s\nhubOrigin: %s\ndevOpen: true\n", addr, origin)), 0600); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "h8o-hub")
	cmd := exec.Command("go", "build", "-o", bin, "../../cmd/h8o-hub")
	if output, e := cmd.CombinedOutput(); e != nil {
		t.Fatalf("build hub: %v %s", e, output)
	}
	var failStart atomic.Bool
	failStart.Store(true)
	launcher := func(gen, pointer string) (func() error, <-chan struct{}, error) {
		if failStart.Load() {
			res, _ := env.apiReq("PATCH", "/api/network/settings", map[string]any{"workspaceName": "incorrect"}, nil)
			if res.StatusCode != 503 {
				return nil, nil, fmt.Errorf("source write fence failed: %d", res.StatusCode)
			}
			res, _ = env.apiReq("GET", "/api/tasks", nil, nil)
			if res.StatusCode != 200 {
				return nil, nil, fmt.Errorf("source read unavailable: %d", res.StatusCode)
			}

			return nil, nil, fmt.Errorf("simulated start failure")
		}
		cmd := exec.Command(bin, "--config-dir", filepath.Join(gen, "config"), "--handover-pointer", pointer)
		cmd.Stderr = os.Stderr
		if err := cmd.Start(); err != nil {
			return nil, nil, err
		}
		done := make(chan struct{})
		go func() { cmd.Wait(); close(done) }()
		stop := func() error { _ = cmd.Process.Kill(); <-done; return nil }
		t.Cleanup(func() { stop() })
		return stop, done, nil
	}
	drv := NewFakeAcpDriver()
	env.startRunner("hub-node", "", "", drv, func(c *runner.Config) { c.ConfigDir = env.cfgDir })
	env.startRunner("mac-node", "", "", NewFakeAcpDriver(), func(c *runner.Config) { c.ConfigDir = cfgDir; c.DataDir = dir; c.HubLauncher = launcher })
	eventually(t, 10*time.Second, func() bool { return env.srv.RunnerGateway().IsConnected("mac-node") }, "target online")
	ctx := context.Background()
	worker := protocol.MachineRoleWorker
	if _, err = env.st.UpdateMachineMetadata(ctx, "mac-node", protocol.UpdateMachineRequest{Role: &worker}, "test"); err != nil {
		t.Fatal(err)
	}
	if st, _, _ := post(true); st != 409 {
		t.Fatalf("worker accepted: %d", st)
	}
	full := protocol.MachineRoleFull
	if _, err = env.st.UpdateMachineMetadata(ctx, "mac-node", protocol.UpdateMachineRequest{Role: &full}, "test"); err != nil {
		t.Fatal(err)
	}
	created, err := env.st.CreateTask(ctx, store.CreateTaskParams{ProjectID: protocol.ScratchProjectID, Title: "Busy", Goal: "test", MachineID: "mac-node", CreateAttempt: true})
	if err != nil {
		t.Fatal(err)
	}
	if st, response, _ := post(true); st != 409 || len(response.Blockers) != 1 || response.Blockers[0].Title != "Busy" || response.Blockers[0].TaskID != created.Task.TaskID || response.Blockers[0].State != "leased" {
		t.Fatalf("invalid blocker %+v", response)
	}
	if _, err = env.st.WriteDB().Exec("UPDATE attempts SET state='cancelled'; UPDATE tasks SET state='cancelled',active_attempt_id=NULL"); err != nil {
		t.Fatal(err)
	}
	if st, _, b := post(true); st != 200 {
		t.Fatalf("dry-run %d %s", st, b)
	}
	if st, _, b := post(false); st != 502 || !strings.Contains(b, "simulated start failure") {
		t.Fatalf("rollback %d %s", st, b)
	}
	if _, err = env.st.WriteDB().Exec("INSERT INTO hub_settings(key,value_json,updated_at) VALUES ('transfer_probe','123',1)"); err != nil {
		t.Fatal("source did not resume", err)
	}
	clientPath := filepath.Join(env.cfgDir, "client.yaml")
	if err = os.WriteFile(clientPath, []byte("mode: local\nhubUrl: "+protocol.DefaultHubConfig().HubOrigin+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	failStart.Store(false)
	if err = os.WriteFile(filepath.Join(env.dataDir, "blobs", "test-attachment"), []byte("transfer probe"), 0600); err != nil {
		t.Fatal(err)
	}
	st, reply, b := post(false)
	if st != 200 || reply.NewHubURL != origin {
		t.Fatalf("handover %d %s", st, b)
	}
	time.Sleep(2 * time.Millisecond)
	afterHandoverTime := time.Now().UnixMilli()
	if st, _, _ := post(false); st != 409 {
		t.Fatalf("demoted source accepted handover %d", st)
	}
	restartCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	restart := exec.CommandContext(restartCtx, bin, "--config-dir", env.cfgDir, "--data-dir", env.dataDir)
	if output, err := restart.CombinedOutput(); err != nil || !strings.Contains(string(output), "primary generation retired") {
		t.Fatalf("source restart ignored fence: %s %v", output, err)
	}
	for _, cfg := range []string{cfgDir, env.cfgDir} {
		eventually(t, 10*time.Second, func() bool {
			c, e := protocol.LoadRunnerLocalConfig(filepath.Join(cfg, "runner.yaml"))
			return e == nil && c.HubURL == origin
		}, "Runner persisted new Hub")
	}
	gen := filepath.Join(dir, "handovers", reply.HandoverID, "data")
	blob, err := os.ReadFile(filepath.Join(gen, "blobs", "test-attachment"))
	if err != nil || string(blob) != "transfer probe" {
		t.Fatalf("attachment %q %v", blob, err)
	}
	// Observe the target through its public API while both real Runner sockets reconnect.
	eventually(t, 10*time.Second, func() bool {
		resp, e := http.Get(origin + "/api/machines")
		if e != nil {
			return false
		}
		defer resp.Body.Close()
		var list struct{ Machines []protocol.MachineView }
		if json.NewDecoder(resp.Body).Decode(&list) != nil {
			return false
		}
		for _, m := range list.Machines {
			if m.MachineID == "hub-node" && m.TransportMode == protocol.TransportRemoteWS && m.Status == protocol.MachineOnline && len(m.RunnerCapabilities) > 0 && m.LastSeenAt != nil && *m.LastSeenAt > afterHandoverTime {
				return true
			}
		}
		return false
	}, "demoted runner heartbeat at new Hub")

	db, err := sql.Open("sqlite3", "file:"+filepath.Join(gen, "orbit.sqlite")+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var value string
	if err = db.QueryRow("SELECT value_json FROM hub_settings WHERE key='transfer_probe'").Scan(&value); err != nil || value != "123" {
		t.Fatalf("snapshot row %q: %v", value, err)
	}
	raw, err := os.ReadFile(clientPath)
	if err != nil {
		t.Fatal(err)
	}
	var auth struct {
		ClientToken string `yaml:"clientToken"`
	}
	if err = yaml.Unmarshal(raw, &auth); err != nil || auth.ClientToken == "" {
		t.Fatal("demoted desktop lacks remote credential")
	}
	req, err := http.NewRequest("POST", origin+"/api/projects/demo-app/tasks", strings.NewReader(`{"goal":"verify migrated runner","machineId":"hub-node"}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Orbit-Request", "1")
	req.Header.Set("Authorization", "Bearer "+auth.ClientToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var result protocol.CreateTaskResponse
	if err = json.NewDecoder(resp.Body).Decode(&result); err != nil || !result.Dispatched {
		t.Fatalf("post-migration dispatch %d, %+v %v", resp.StatusCode, result, err)
	}
	eventually(t, 10*time.Second, func() bool { drv.mu.Lock(); defer drv.mu.Unlock(); return len(drv.promptCalls) > 0 }, "migrated runner received prompt")

}
