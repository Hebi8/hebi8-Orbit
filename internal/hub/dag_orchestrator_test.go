package hub

import (
	"bytes"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

// TestCrossMachineAdapterAwareReviewGateArbiterAndChildSpawn verifies L1 cross-machine routing
// across bound project Locations when machines advertise disjoint adapters (hub-node=agy,
// mac-node=codex, aux-node=claude):
//  1. orbit_spawn_child(adapter="codex") routes to mac-node without an explicit machineId.
//  2. Review Gate spawns reviewer(adapter="codex") on mac-node instead of default hub-node.
//  3. Arbiter canRoute picks aux-node (claude) across bound locations even when workerTask
//     carries RequiredCapability="primary-dev".
func TestCrossMachineAdapterAwareReviewGateArbiterAndChildSpawn(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	tmpDir := t.TempDir()
	dataDir := filepath.Join(tmpDir, "data")
	cfgDir := filepath.Join(tmpDir, "config")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatal(err)
	}

	const runnerTok = "cross-machine-runner-token"
	sum := sha256.Sum256([]byte(runnerTok))
	tokHash := "sha256:" + hex.EncodeToString(sum[:])

	machinesYAML := "schemaVersion: 1\nmachines:\n" +
		"  hub-node:\n    displayName: Hub\n    transport: local_ws\n    tokenHash: \"" + tokHash + "\"\n    capabilities: [primary-dev]\n" +
		"  mac-node:\n    displayName: Mac\n    transport: remote_ws\n    tokenHash: \"" + tokHash + "\"\n    capabilities: [primary-dev]\n" +
		"  aux-node:\n    displayName: Aux\n    transport: remote_ws\n    tokenHash: \"" + tokHash + "\"\n    capabilities: [primary-dev]\n"
	if err := os.WriteFile(filepath.Join(cfgDir, "machines.yaml"), []byte(machinesYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	projectsYAML := `schemaVersion: 1
projects:
  demo-app:
    displayName: Demo App
    repoIdentity: git:demo-app
    defaultBranch: master
    defaultCapability: primary-dev
    anchors:
      primary-dev:
        machine: hub-node
        repoPath: /home/orbit/demo
`
	if err := os.WriteFile(filepath.Join(cfgDir, "projects.yaml"), []byte(projectsYAML), 0o600); err != nil {
		t.Fatal(err)
	}

	st, err := store.Open(ctx, filepath.Join(dataDir, "orbit.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	hubCfg := protocol.DefaultHubConfig()
	hubCfg.DataDir = dataDir
	hubCfg.ConfigDir = cfgDir
	hubCfg.DevOpen = true
	srv, err := NewServer(ctx, ServerOptions{HubConfig: hubCfg, Store: st, DisableAutoBus: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Shutdown)

	// Register three online runners with disjoint adapters (in-process L1 gateway state).
	for _, m := range []struct {
		id       string
		adapters []protocol.Adapter
	}{
		{"hub-node", []protocol.Adapter{protocol.AdapterAgy}},
		{"mac-node", []protocol.Adapter{protocol.AdapterCodex}},
		{"aux-node", []protocol.Adapter{protocol.AdapterClaude}},
	} {
		rc := newRunnerConn(m.id, "inst_"+m.id, m.adapters, []string{protocol.RunnerCapAgentsV1}, nil)
		srv.runners.mu.Lock()
		srv.runners.conns[m.id] = rc
		srv.runners.mu.Unlock()
	}
	t.Cleanup(func() {
		srv.runners.mu.Lock()
		clear(srv.runners.conns)
		srv.runners.mu.Unlock()
	})

	// Bind additional Locations on mac-node and aux-node to the bootstrapped default part.
	proj, err := st.GetProject(ctx, "demo-app")
	if err != nil || len(proj.Parts) == 0 {
		t.Fatalf("GetProject(demo-app): parts=%d err=%v", len(proj.Parts), err)
	}
	partID := proj.Parts[0].PartID
	for _, loc := range []protocol.CreateProjectLocationRequest{
		{MachineID: "mac-node", AbsPath: "/home/orbit/mac-demo"},
		{MachineID: "aux-node", AbsPath: "/home/orbit/aux-demo"},
	} {
		proj, _, _, err = st.CreateProjectLocation(ctx, "demo-app", partID, loc, nil, "git:demo-app", "human")
		if err != nil {
			t.Fatalf("CreateProjectLocation(%s): %v", loc.MachineID, err)
		}
	}

	// Parent task runs on hub-node with agy.
	parentCR, err := st.CreateTask(ctx, store.CreateTaskParams{
		ProjectID:          "demo-app",
		Title:              "Parent",
		Goal:               "Coordinate cross-machine work",
		RequiredCapability: "primary-dev",
		MachineID:          "hub-node",
		Adapter:            protocol.AdapterAgy,
		CreateAttempt:      true,
		ActorKind:          protocol.ActorHuman,
		ActorID:            "human",
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. orbit_spawn_child(adapter="codex") without explicit machineId must route to mac-node.
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	payload, _ := json.Marshal(map[string]any{
		"parentTaskId":    parentCR.Task.TaskID,
		"parentAttemptId": parentCR.Attempt.AttemptID,
		"title":           "Codex Child",
		"goal":            "Run codex cross-machine",
		"adapter":         "codex",
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, ts.URL+"/api/runner/delegate/spawn", bytes.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+runnerTok)
	req.Header.Set("X-Orbit-Machine-Id", "hub-node")
	req.Header.Set("X-Orbit-Runner-Instance-Id", "inst_hub-node")
	req.Header.Set("X-Orbit-Request", "1")
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("delegate spawn failed (%d): %s", resp.StatusCode, string(body))
	}
	var spawnResp protocol.CreateTaskResponse
	if err := json.Unmarshal(body, &spawnResp); err != nil {
		t.Fatal(err)
	}
	if spawnResp.Attempt == nil || spawnResp.Attempt.MachineID != "mac-node" || spawnResp.Attempt.Adapter != protocol.AdapterCodex {
		t.Fatalf("expected orbit_spawn_child(codex) on mac-node, got attempt=%+v", spawnResp.Attempt)
	}

	// 2. Review Gate reviewer(adapter="codex") spawns on mac-node while worker ran on hub-node(agy).
	workerCR, err := st.CreateTask(ctx, store.CreateTaskParams{
		ProjectID:            "demo-app",
		Title:                "Agy Worker",
		Goal:                 "Implement feature",
		ParentTaskID:         parentCR.Task.TaskID,
		DelegatedByAttemptID: parentCR.Attempt.AttemptID,
		DelegatedRole:        "worker",
		RequiredCapability:   "primary-dev",
		MachineID:            "hub-node",
		Adapter:              protocol.AdapterAgy,
		CreateAttempt:        true,
		ActorKind:            protocol.ActorAgent,
		ActorID:              "agent:parent",
		ReviewGate: &protocol.ReviewGateSpec{
			Adapter:   protocol.AdapterCodex,
			MaxRounds: 2,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.WithWriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE attempts SET state = 'succeeded', finished_at = 2000 WHERE attempt_id = ?`, workerCR.Attempt.AttemptID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE tasks SET state = 'in_review', active_attempt_id = NULL WHERE task_id = ?`, workerCR.Task.TaskID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE task_review_gates SET state = 'in_review', current_round = 1, pending_step = 'spawn_or_wake_reviewer' WHERE worker_task_id = ?`, workerCR.Task.TaskID)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	gate, ok, err := st.GetReviewGateByWorker(ctx, workerCR.Task.TaskID)
	if err != nil || !ok {
		t.Fatalf("GetReviewGateByWorker: ok=%v err=%v", ok, err)
	}

	srv.executeReviewGatePendingStep(ctx, gate)

	updatedGate, ok, err := st.GetReviewGateByWorker(ctx, workerCR.Task.TaskID)
	if err != nil || !ok || updatedGate.ReviewerTaskID == "" {
		t.Fatalf("expected Review Gate to spawn reviewer, got gate=%+v ok=%v err=%v", updatedGate, ok, err)
	}
	revAttID, err := st.GetLatestAttemptIDForTask(ctx, updatedGate.ReviewerTaskID)
	if err != nil || revAttID == "" {
		t.Fatalf("GetLatestAttemptIDForTask(reviewer): id=%q err=%v", revAttID, err)
	}
	revAtt, err := st.GetAttemptRecord(ctx, revAttID)
	if err != nil {
		t.Fatalf("GetAttempt(reviewer): %v", err)
	}
	if revAtt.MachineID != "mac-node" || revAtt.Adapter != protocol.AdapterCodex {
		t.Fatalf("expected Review Gate reviewer on mac-node/codex, got machine=%q adapter=%q", revAtt.MachineID, revAtt.Adapter)
	}

	// 3. Arbiter canRoute picks aux-node (claude) distinct from worker(agy) & reviewer(codex)
	//    even though workerTask.RequiredCapability == "primary-dev".
	workerTask, err := st.GetTask(ctx, workerCR.Task.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	arbAdp, arbRoute, err := srv.resolveArbiterRoute(proj, workerTask, updatedGate)
	if err != nil {
		t.Fatalf("resolveArbiterRoute failed: %v", err)
	}
	if arbAdp != protocol.AdapterClaude || arbRoute.MachineID != "aux-node" {
		t.Fatalf("expected Arbiter on aux-node/claude, got adapter=%q machine=%q loc=%q", arbAdp, arbRoute.MachineID, arbRoute.LocationID)
	}
}
