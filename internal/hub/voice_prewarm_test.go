package hub_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/Hebi8/hebi8-Orbit/internal/hub"
	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

func dialTestRunnerWSWithCancel(
	t *testing.T,
	ctx context.Context,
	wsURL, machineID, instanceID, token string,
	adapters ...protocol.Adapter,
) (*websocket.Conn, <-chan protocol.AttemptDispatchFrame, <-chan protocol.AttemptCancelFrame) {
	t.Helper()
	hdr := http.Header{}
	hdr.Set("X-Orbit-Machine-Id", machineID)
	hdr.Set("Authorization", "Bearer "+token)
	conn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{HTTPHeader: hdr})
	if err != nil {
		t.Fatalf("dial runner ws: %v", err)
	}
	conn.SetReadLimit(16 << 20)
	sendRunnerJSON(t, ctx, conn, protocol.RunnerHelloFrame{
		Type:             protocol.RunnerMsgHello,
		ProtocolVersion:  1,
		MachineID:        machineID,
		RunnerInstanceID: instanceID,
		RunnerVersion:    "0.3.20-test",
		Adapters:         adapters,
		Capabilities:     []string{protocol.RunnerCapInjectV1},
	})
	readCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if _, _, err := conn.Read(readCtx); err != nil {
		t.Fatalf("read hub.welcome: %v", err)
	}
	dispatches := make(chan protocol.AttemptDispatchFrame, 64)
	cancels := make(chan protocol.AttemptCancelFrame, 64)
	go func() {
		for {
			_, data, err := conn.Read(ctx)
			if err != nil {
				return
			}
			var h protocol.RunnerFrameHeader
			if json.Unmarshal(data, &h) != nil {
				continue
			}
			switch h.Type {
			case protocol.RunnerMsgAttemptDispatch:
				var df protocol.AttemptDispatchFrame
				if json.Unmarshal(data, &df) == nil {
					dispatches <- df
				}
			case protocol.RunnerMsgAttemptCancel:
				var cf protocol.AttemptCancelFrame
				if json.Unmarshal(data, &cf) == nil {
					cancels <- cf
				}
			}
		}
	}()
	return conn, dispatches, cancels
}

func TestVoicePrewarmIdempotentLifecycleAndGuards(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	runnerToken := "runner-prewarm-secret"
	sum := sha256.Sum256([]byte(runnerToken))
	srv, st, cfgDir, _ := setupTestHub(t, func(cfg *protocol.HubConfig) {
		cfg.DevToken = "dev-prewarm-secret"
		cfg.DisableAutoBus = true
	}, nil)
	if err := os.WriteFile(filepath.Join(cfgDir, "machines.yaml"), []byte(
		"schemaVersion: 1\nmachines:\n  hub-node:\n    displayName: hub-node\n    transport: local_ws\n    tokenHash: \"sha256:"+hex.EncodeToString(sum[:])+"\"\n    capabilities: [primary-dev]\n  deploy-vps:\n    displayName: deploy-vps\n    transport: ssh_outbound\n    capabilities: [prod-deploy]\n",
	), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := srv.ReloadConfig(ctx); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(func() {
		srv.Shutdown()
		ts.Close()
	})

	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws/runner"
	conn, dispatches, _ := dialTestRunnerWSWithCancel(t, ctx, wsURL, "hub-node", "run_prewarm_1", runnerToken, protocol.AdapterAgy, protocol.AdapterCodex)
	t.Cleanup(func() { _ = conn.Close(websocket.StatusNormalClosure, "done") })

	doAPI := func(method, path string, body any, extraHdr map[string]string) (int, []byte) {
		t.Helper()
		var buf bytes.Buffer
		if body != nil {
			_ = json.NewEncoder(&buf).Encode(body)
		}
		req, err := http.NewRequestWithContext(ctx, method, ts.URL+path, &buf)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Orbit-Dev-Token", "dev-prewarm-secret")
		req.Header.Set("X-Orbit-Request", "1")
		for k, v := range extraHdr {
			req.Header.Set(k, v)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out bytes.Buffer
		_, _ = out.ReadFrom(resp.Body)
		return resp.StatusCode, out.Bytes()
	}

	// 1. Register a secondary non-default part/location on demo-app and create an idle task routed there.
	now := time.Now().UnixMilli()
	if _, err := st.WriteDB().ExecContext(ctx, `
		INSERT INTO project_parts (part_id, project_id, name, kind, repo_identity, sort_order, created_at, updated_at)
		VALUES ('part-a', 'demo-app', 'Part A', 'git', 'github.com/example-org/demo-app-a', 1, ?, ?)
	`, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := st.WriteDB().ExecContext(ctx, `
		INSERT INTO project_locations (location_id, part_id, project_id, machine_id, abs_path, is_default, isolation, created_at, updated_at)
		VALUES ('loc-a', 'part-a', 'demo-app', 'hub-node', '/home/orbit/dev/demo-app-a', 0, 'in_place', ?, ?)
	`, now, now); err != nil {
		t.Fatal(err)
	}
	created, err := st.CreateTask(ctx, store.CreateTaskParams{
		ProjectID:     "demo-app",
		Title:         "Prewarm Target",
		Goal:          "LEGACY_GOAL_MUST_NOT_REPLAY_ON_PREWARM",
		MachineID:     "hub-node",
		PartID:        "part-a",
		LocationID:    "loc-a",
		Adapter:       protocol.AdapterAgy,
		Isolation:     protocol.IsolationInPlace,
		CreateAttempt: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.WriteDB().ExecContext(ctx, `UPDATE attempts SET state = 'succeeded', finished_at = ? WHERE attempt_id = ?`, now, created.Attempt.AttemptID); err != nil {
		t.Fatal(err)
	}
	if _, err := st.WriteDB().ExecContext(ctx, `UPDATE agent_sessions SET provider_session_id = 'prov_warm_1', last_synced_attempt_no = 1 WHERE task_id = ?`, created.Task.TaskID); err != nil {
		t.Fatal(err)
	}
	if _, err := st.WriteDB().ExecContext(ctx, `UPDATE tasks SET state = 'in_review', active_attempt_id = NULL WHERE task_id = ?`, created.Task.TaskID); err != nil {
		t.Fatal(err)
	}

	// 2. Worker-bound ock_ client token MUST be rejected with 403 ERR_WORKER_RESTRICTED.
	if _, err := st.WriteDB().ExecContext(ctx, `
		INSERT INTO machines (machine_id, transport_mode, status, role, capabilities_json, resources_json, updated_at)
		VALUES ('worker-node', 'remote_ws', 'online', 'worker', '["aux"]', '{}', ?)
	`, now); err != nil {
		t.Fatal(err)
	}
	workerTok, _, err := st.CreateClientToken(ctx, "worker-browser", "browser", "worker-node")
	if err != nil {
		t.Fatal(err)
	}
	wCode, wBody := doAPI(http.MethodPost, "/api/tasks/"+created.Task.TaskID+"/voice-prewarm", map[string]any{}, map[string]string{
		"X-Orbit-Dev-Token": "",
		"Authorization":     "Bearer " + workerTok,
	})
	if wCode != http.StatusForbidden || !strings.Contains(string(wBody), "ERR_WORKER_RESTRICTED") {
		t.Fatalf("expected 403 ERR_WORKER_RESTRICTED for worker ock_ token, got %d %s", wCode, wBody)
	}

	// 3. Clean idle task -> prewarm creates TriggerVoicePrewarm attempt, dispatches without old Goal, no AGY thought clamp, zero context inputs.
	c1, b1 := doAPI(http.MethodPost, "/api/tasks/"+created.Task.TaskID+"/voice-prewarm", nil, nil)
	if c1 != http.StatusOK {
		t.Fatalf("voice-prewarm status=%d body=%s", c1, b1)
	}
	var resp1 protocol.VoicePrewarmResponse
	if err := json.Unmarshal(b1, &resp1); err != nil || !resp1.OK || !resp1.Prewarmed || resp1.AttemptID == "" {
		t.Fatalf("unexpected first prewarm response: %+v (%s)", resp1, b1)
	}

	var df protocol.AttemptDispatchFrame
	select {
	case df = <-dispatches:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for voice_prewarm AttemptDispatchFrame")
	}
	if df.AttemptID != resp1.AttemptID || df.TriggerKind != protocol.TriggerVoicePrewarm {
		t.Fatalf("unexpected dispatch frame identity: %+v", df)
	}
	if df.TemporaryThoughtLevel != "" {
		t.Fatalf("AdapterAgy voice_prewarm must NOT set TemporaryThoughtLevel, got %q", df.TemporaryThoughtLevel)
	}
	if strings.Contains(df.Prompt, "LEGACY_GOAL_MUST_NOT_REPLAY_ON_PREWARM") {
		t.Fatalf("voice_prewarm MUST NOT fall back to old task.Goal, got prompt:\n%s", df.Prompt)
	}
	if !strings.Contains(df.Prompt, "bus_read(wait_ms=45000)") || !strings.Contains(df.Prompt, `<turn_presence mode="human_present">`) {
		t.Fatalf("expected bus_read(wait_ms=45000) standby directive + human_present turn_presence, got:\n%s", df.Prompt)
	}
	if strings.Contains(df.Prompt, "(1) before calling tools or reading files") || !strings.Contains(df.Prompt, "NEVER before that initial standby bus_read") {
		t.Fatalf("voice_prewarm turn_presence must scope reflex bus_say strictly after initial standby bus_read, got:\n%s", df.Prompt)
	}
	if df.Isolation != protocol.IsolationInPlace {
		t.Fatalf("expected sticky isolation preserved, got %q", df.Isolation)
	}

	tl, err := st.GetTaskTimeline(ctx, created.Task.TaskID, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	att := tl.Attempts[len(tl.Attempts)-1]
	if att.TriggerKind != protocol.TriggerVoicePrewarm || att.PromptText != "" || !att.VoiceMode || att.InitiatorActorKind != protocol.ActorHuman || att.TurnPresenceMode != protocol.TurnPresenceHumanPresent {
		t.Fatalf("unexpected voice_prewarm AttemptView: %+v", att)
	}
	if att.PartID != "part-a" || att.LocationID != "loc-a" {
		t.Fatalf("expected sticky part/location preserved, got part=%q loc=%q", att.PartID, att.LocationID)
	}
	var ctxInputs int
	if err := st.ReadDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM task_context_inputs WHERE attempt_id = ?`, att.AttemptID).Scan(&ctxInputs); err != nil || ctxInputs != 0 {
		t.Fatalf("expected zero task_context_inputs for empty voice_prewarm prompt, got %d (err=%v)", ctxInputs, err)
	}

	// 4. Repeat call while already active -> idempotent 200 OK {prewarmed: false, attemptId: firstAttemptID}.
	c2, b2 := doAPI(http.MethodPost, "/api/tasks/"+created.Task.TaskID+"/voice-prewarm", map[string]any{}, nil)
	var resp2 protocol.VoicePrewarmResponse
	if c2 != http.StatusOK || json.Unmarshal(b2, &resp2) != nil || !resp2.OK || resp2.Prewarmed || resp2.AttemptID != resp1.AttemptID {
		t.Fatalf("expected idempotent active skip, got %d %s", c2, b2)
	}

	// 5. Guard skips: queued pending inputs, needs_verification, waiting on after_task_id, manual adapter, and archived 409.
	makeIdleTask := func(title string, adapter protocol.Adapter) (string, string) {
		t.Helper()
		r, err := st.CreateTask(ctx, store.CreateTaskParams{
			ProjectID:     protocol.ScratchProjectID,
			Title:         title,
			Goal:          title,
			MachineID:     "hub-node",
			Adapter:       adapter,
			CreateAttempt: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.WriteDB().ExecContext(ctx, `UPDATE attempts SET state = 'succeeded', finished_at = ? WHERE attempt_id = ?`, now, r.Attempt.AttemptID); err != nil {
			t.Fatal(err)
		}
		if _, err := st.WriteDB().ExecContext(ctx, `UPDATE tasks SET state = 'in_review', active_attempt_id = NULL WHERE task_id = ?`, r.Task.TaskID); err != nil {
			t.Fatal(err)
		}
		return r.Task.TaskID, r.Attempt.AttemptID
	}

	// 5a. Queued pending inputs -> prewarmed: false
	queuedTaskID, _ := makeIdleTask("Has Queued Input", protocol.AdapterAgy)
	if _, _, err := st.EnqueuePendingInputWithActor(ctx, queuedTaskID, protocol.PendingInputFollowup, protocol.PendingSourceHuman, "queued work", nil, protocol.ActorHuman, "human"); err != nil {
		t.Fatal(err)
	}
	cQ, bQ := doAPI(http.MethodPost, "/api/tasks/"+queuedTaskID+"/voice-prewarm", nil, nil)
	var rQ protocol.VoicePrewarmResponse
	if cQ != http.StatusOK || json.Unmarshal(bQ, &rQ) != nil || !rQ.OK || rQ.Prewarmed {
		t.Fatalf("expected prewarmed=false when pending input queued, got %d %s", cQ, bQ)
	}

	// 5b. Previous attempt in needs_verification -> prewarmed: false
	nvTaskID, nvAttID := makeIdleTask("Needs Verify", protocol.AdapterAgy)
	if _, err := st.WriteDB().ExecContext(ctx, `UPDATE attempts SET state = 'needs_verification' WHERE attempt_id = ?`, nvAttID); err != nil {
		t.Fatal(err)
	}
	cNV, bNV := doAPI(http.MethodPost, "/api/tasks/"+nvTaskID+"/voice-prewarm", nil, nil)
	var rNV protocol.VoicePrewarmResponse
	if cNV != http.StatusOK || json.Unmarshal(bNV, &rNV) != nil || !rNV.OK || rNV.Prewarmed {
		t.Fatalf("expected prewarmed=false on needs_verification task, got %d %s", cNV, bNV)
	}

	// 5c. Waiting on predecessor after_task_id -> prewarmed: false
	predChild, err := st.CreateTask(ctx, store.CreateTaskParams{
		ProjectID:     "demo-app",
		ParentTaskID:  created.Task.TaskID,
		Title:         "Pipeline Pred",
		Goal:          "predecessor step",
		MachineID:     "hub-node",
		Adapter:       protocol.AdapterAgy,
		CreateAttempt: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	pipeTask, err := st.CreateTask(ctx, store.CreateTaskParams{
		ProjectID:     "demo-app",
		ParentTaskID:  created.Task.TaskID,
		Title:         "Pipeline Child",
		Goal:          "wait on pred",
		AfterTaskID:   predChild.Task.TaskID,
		MachineID:     "hub-node",
		Adapter:       protocol.AdapterAgy,
		CreateAttempt: false,
	})
	if err != nil {
		t.Fatal(err)
	}
	cPipe, bPipe := doAPI(http.MethodPost, "/api/tasks/"+pipeTask.Task.TaskID+"/voice-prewarm", nil, nil)
	var rPipe protocol.VoicePrewarmResponse
	if cPipe != http.StatusOK || json.Unmarshal(bPipe, &rPipe) != nil || !rPipe.OK || rPipe.Prewarmed {
		t.Fatalf("expected prewarmed=false on after_task_id queued task, got %d %s", cPipe, bPipe)
	}

	// 5d. Manual adapter -> prewarmed: false
	manualTaskID, _ := makeIdleTask("Manual Task", protocol.AdapterManual)
	cMan, bMan := doAPI(http.MethodPost, "/api/tasks/"+manualTaskID+"/voice-prewarm", nil, nil)
	var rMan protocol.VoicePrewarmResponse
	if cMan != http.StatusOK || json.Unmarshal(bMan, &rMan) != nil || !rMan.OK || rMan.Prewarmed {
		t.Fatalf("expected prewarmed=false on manual adapter, got %d %s", cMan, bMan)
	}

	// 5e. Archived task -> 409 ERR_TASK_ARCHIVED
	archTaskID, _ := makeIdleTask("Archived Task", protocol.AdapterAgy)
	if _, err := st.WriteDB().ExecContext(ctx, `UPDATE tasks SET archived_at = ? WHERE task_id = ?`, now, archTaskID); err != nil {
		t.Fatal(err)
	}
	cArch, bArch := doAPI(http.MethodPost, "/api/tasks/"+archTaskID+"/voice-prewarm", nil, nil)
	if cArch != http.StatusConflict || !strings.Contains(string(bArch), "ERR_TASK_ARCHIVED") {
		t.Fatalf("expected 409 ERR_TASK_ARCHIVED, got %d %s", cArch, bArch)
	}
}

func TestVoicePrewarmStandbyWakeFallbackEmptyCancelAndHebi8Safety(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	fb := newFakeStandbyBusd(t)

	tmp := t.TempDir()
	cfgDir, dataDir := filepath.Join(tmp, "cfg"), filepath.Join(tmp, "data")
	for _, dir := range []string{cfgDir, dataDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	runnerToken := "runner-prewarm-standby"
	sum := sha256.Sum256([]byte(runnerToken))
	if err := os.WriteFile(filepath.Join(cfgDir, "machines.yaml"), []byte(
		"schemaVersion: 1\nmachines:\n  hub-node:\n    displayName: hub-node\n    transport: local_ws\n    tokenHash: \"sha256:"+hex.EncodeToString(sum[:])+"\"\n    capabilities: [primary-dev]\n",
	), 0o644); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(ctx, filepath.Join(dataDir, "orbit.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	cfg := protocol.DefaultHubConfig()
	cfg.ListenAddr = "127.0.0.1:4310"
	cfg.DataDir = dataDir
	cfg.ConfigDir = cfgDir
	cfg.DevToken = "dev-prewarm-standby"
	cfg.DisableAutoBus = true
	srv, err := hub.NewServer(ctx, hub.ServerOptions{
		HubConfig:      cfg,
		Store:          st,
		BusHTTPURL:     fb.srv.URL,
		DisableAutoBus: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.BusBridge().Start(ctx); err != nil {
		srv.Shutdown()
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(func() {
		srv.Shutdown()
		ts.Close()
	})

	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws/runner"
	conn, dispatches, cancels := dialTestRunnerWSWithCancel(t, ctx, wsURL, "hub-node", "run_pw_standby", runnerToken, protocol.AdapterAgy, protocol.AdapterCodex)
	t.Cleanup(func() { _ = conn.Close(websocket.StatusNormalClosure, "done") })

	doAPI := func(method, path string, body any, extraHdr map[string]string) (int, []byte) {
		t.Helper()
		var buf bytes.Buffer
		if body != nil {
			_ = json.NewEncoder(&buf).Encode(body)
		}
		req, err := http.NewRequestWithContext(ctx, method, ts.URL+path, &buf)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Orbit-Dev-Token", "dev-prewarm-standby")
		req.Header.Set("X-Orbit-Request", "1")
		for k, v := range extraHdr {
			req.Header.Set(k, v)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out bytes.Buffer
		_, _ = out.ReadFrom(resp.Body)
		return resp.StatusCode, out.Bytes()
	}
	doRunnerDelegate := func(action string, payload any) (int, []byte) {
		return doAPI(http.MethodPost, "/api/runner/delegate/"+action, payload, map[string]string{
			"X-Orbit-Machine-Id": "hub-node",
			"Authorization":      "Bearer " + runnerToken,
		})
	}
	waitDispatch := func(taskID string) protocol.AttemptDispatchFrame {
		t.Helper()
		deadline := time.After(5 * time.Second)
		for {
			select {
			case df := <-dispatches:
				if df.TaskID == taskID {
					return df
				}
			case <-deadline:
				t.Fatalf("timed out waiting for dispatch on %s", taskID)
			}
		}
	}
	type readResult struct {
		code int
		raw  []byte
	}
	startStandbyRead := func(taskID, attID string, waitMs int) <-chan readResult {
		fb.drainReadHits()
		ch := make(chan readResult, 1)
		go func() {
			c, b := doRunnerDelegate("bus-read", map[string]any{
				"callerTaskId":    taskID,
				"callerAttemptId": attID,
				"defer_ack":       true,
				"wait_ms":         waitMs,
			})
			ch <- readResult{code: c, raw: b}
		}()
		fb.waitReadHit(t, "task:"+taskID, 2*time.Second)
		return ch
	}

	makeIdleScratch := func(title string) string {
		t.Helper()
		r, err := st.CreateTask(ctx, store.CreateTaskParams{
			ProjectID:     protocol.ScratchProjectID,
			Title:         title,
			Goal:          "initial turn",
			MachineID:     "hub-node",
			Adapter:       protocol.AdapterAgy,
			CreateAttempt: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		now := time.Now().UnixMilli()
		if _, err := st.WriteDB().ExecContext(ctx, `UPDATE attempts SET state = 'succeeded', finished_at = ? WHERE attempt_id = ?`, now, r.Attempt.AttemptID); err != nil {
			t.Fatal(err)
		}
		if _, err := st.WriteDB().ExecContext(ctx, `UPDATE tasks SET state = 'in_review', active_attempt_id = NULL WHERE task_id = ?`, r.Task.TaskID); err != nil {
			t.Fatal(err)
		}
		return r.Task.TaskID
	}

	// 1. Prewarmed attempt enters bus_read standby; voice followup sent with mode="queue" MUST auto-promote to inject & wake standby!
	tWake := makeIdleScratch("Prewarm Wake Task")
	cP, bP := doAPI(http.MethodPost, "/api/tasks/"+tWake+"/voice-prewarm", nil, nil)
	var pResp protocol.VoicePrewarmResponse
	if cP != http.StatusOK || json.Unmarshal(bP, &pResp) != nil || !pResp.Prewarmed {
		t.Fatalf("prewarm = %d %s", cP, bP)
	}
	dfWake := waitDispatch(tWake)
	standbyCh := startStandbyRead(tWake, dfWake.AttemptID, 5000)

	cF, bF := doAPI(http.MethodPost, "/api/tasks/"+tWake+"/followup", protocol.FollowupTaskRequest{
		Message:   "帮我看看最新报错",
		Mode:      protocol.FollowupModeQueue,
		VoiceMode: true,
	}, nil)
	var fResp protocol.FollowupTaskResponse
	if cF != http.StatusAccepted || json.Unmarshal(bF, &fResp) != nil || fResp.Mode != protocol.FollowupModeInject {
		t.Fatalf("expected queue voice followup on voice_prewarm to promote to inject, got %d %s", cF, bF)
	}
	select {
	case rr := <-standbyCh:
		var parsed struct {
			Messages []struct{ Body string }   `json:"messages"`
			Receipts []protocol.BusInputReceipt `json:"input_receipts"`
		}
		if rr.code != http.StatusOK || json.Unmarshal(rr.raw, &parsed) != nil || len(parsed.Messages) != 1 || !strings.Contains(parsed.Messages[0].Body, "帮我看看最新报错") || len(parsed.Receipts) != 1 {
			t.Fatalf("expected standby wake with voice followup, got %d %s", rr.code, rr.raw)
		}
		if cAck, bAck := doRunnerDelegate("bus-read", map[string]any{
			"callerTaskId":    tWake,
			"callerAttemptId": dfWake.AttemptID,
			"ack":             parsed.Receipts,
		}); cAck != http.StatusOK {
			t.Fatalf("ack failed: %d %s", cAck, bAck)
		}
	case <-time.After(1 * time.Second):
		t.Fatal("timed out waiting for prewarm standby to wake on voice followup")
	}

	// Non-empty voice_prewarm (already consumed human input) MUST NOT cancel attempt on releaseStandby — only closes standby!
	standbyAfter := startStandbyRead(tWake, dfWake.AttemptID, 5000)
	cRel, bRel := doAPI(http.MethodPost, "/api/tasks/"+tWake+"/voice-interrupt", protocol.VoiceInterruptRequest{
		EventID:        "",
		HeardBody:      "",
		ReleaseStandby: true,
	}, nil)
	if cRel != http.StatusOK {
		t.Fatalf("releaseStandby on non-empty prewarm = %d %s", cRel, bRel)
	}
	select {
	case rr := <-standbyAfter:
		var out struct{ Messages []json.RawMessage `json:"messages"` }
		if rr.code != http.StatusOK || json.Unmarshal(rr.raw, &out) != nil || len(out.Messages) != 0 {
			t.Fatalf("expected empty standby exit, got %d %s", rr.code, rr.raw)
		}
	case <-time.After(1 * time.Second):
		t.Fatal("timed out waiting for standby release")
	}
	nonEmptyRec, err := st.GetAttemptRecord(ctx, dfWake.AttemptID)
	if err != nil || nonEmptyRec.CancelRequested {
		t.Fatalf("non-empty voice_prewarm must NOT be cancelled on releaseStandby, got cancelRequested=%v err=%v", nonEmptyRec.CancelRequested, err)
	}

	// 2. Empty voice_prewarm shell on releaseStandby (mute/hangup) MUST cancel ONLY the unused attempt
	// (cancel_reason_kind='prewarm_release'), restore task state to in_review (never cancelled),
	// keep mailbox lifecycle active (Stopped=false), and preserve latest real attempt / sibling pipelines!
	tEmpty := makeIdleScratch("Prewarm Empty Cancel Task")
	var origAttID string
	if origID, err := st.GetLatestAttemptIDForTask(ctx, tEmpty); err != nil || origID == "" {
		t.Fatalf("expected original succeeded attempt on %s, got %q err=%v", tEmpty, origID, err)
	} else {
		origAttID = origID
	}
	cP2, bP2 := doAPI(http.MethodPost, "/api/tasks/"+tEmpty+"/voice-prewarm", nil, nil)
	var pResp2 protocol.VoicePrewarmResponse
	if cP2 != http.StatusOK || json.Unmarshal(bP2, &pResp2) != nil || !pResp2.Prewarmed {
		t.Fatalf("prewarm empty task = %d %s", cP2, bP2)
	}
	dfEmpty := waitDispatch(tEmpty)
	emptyStandbyCh := startStandbyRead(tEmpty, dfEmpty.AttemptID, 5000)

	cRel2, bRel2 := doAPI(http.MethodPost, "/api/tasks/"+tEmpty+"/voice-interrupt", protocol.VoiceInterruptRequest{
		EventID:        "",
		HeardBody:      "",
		ReleaseStandby: true,
	}, nil)
	if cRel2 != http.StatusOK {
		t.Fatalf("releaseStandby on empty prewarm = %d %s", cRel2, bRel2)
	}
	select {
	case <-emptyStandbyCh:
	case <-time.After(1 * time.Second):
		t.Fatal("timed out waiting for empty prewarm standby to exit")
	}
	select {
	case cf := <-cancels:
		if cf.AttemptID != dfEmpty.AttemptID {
			t.Fatalf("unexpected cancel frame attemptId=%s want=%s", cf.AttemptID, dfEmpty.AttemptID)
		}
	case <-time.After(1 * time.Second):
		t.Fatal("expected AttemptCancelFrame to cancel empty voice_prewarm shell")
	}
	emptyRec, err := st.GetAttemptRecord(ctx, dfEmpty.AttemptID)
	if err != nil || !emptyRec.CancelRequested || emptyRec.CancelReasonKind != store.CancelReasonPrewarmRelease {
		t.Fatalf("expected empty voice_prewarm attempt cancel_requested=true kind=%q, got %+v err=%v", store.CancelReasonPrewarmRelease, emptyRec, err)
	}

	// Simulate Runner acknowledging AttemptCancelled over the live Runner WS outbox channel.
	sendRunnerJSON(t, ctx, conn, protocol.AttemptOutboxBatchFrame{
		Type:       protocol.RunnerMsgOutboxBatch,
		AttemptID:  dfEmpty.AttemptID,
		LeaseToken: dfEmpty.LeaseToken,
		Items: []protocol.OutboxItem{{
			OutboxSeq: 1,
			EventID:   "evt_empty_pw_cancelled",
			FrameType: protocol.OutboxFrameState,
			Payload: map[string]any{
				"state":       string(protocol.AttemptCancelled),
				"errorCode":   "CANCELLED",
				"errorDetail": "cancelled by hub",
			},
			TS: time.Now().UnixMilli(),
		}},
	})
	deadline := time.Now().Add(2 * time.Second)
	for {
		rec, rErr := st.GetAttemptRecord(ctx, dfEmpty.AttemptID)
		if rErr == nil && rec.State == protocol.AttemptCancelled {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for empty voice_prewarm AttemptCancelled ingestion (last=%+v err=%v)", rec, rErr)
		}
		time.Sleep(10 * time.Millisecond)
	}
	taskAfterRel, err := st.GetTask(ctx, tEmpty)
	if err != nil || taskAfterRel.State != protocol.TaskStateInReview || taskAfterRel.ActiveAttemptID != "" {
		t.Fatalf("released empty voice_prewarm MUST restore task to idle in_review (never cancelled), got state=%q active=%q err=%v", taskAfterRel.State, taskAfterRel.ActiveAttemptID, err)
	}
	mbAfterRel, err := st.GetTaskMailboxState(ctx, tEmpty)
	if err != nil || mbAfterRel.Stopped || mbAfterRel.Steering || mbAfterRel.State != protocol.TaskStateInReview {
		t.Fatalf("released empty voice_prewarm MUST keep mailbox active/unstopped, got %+v err=%v", mbAfterRel, err)
	}
	var taskCancelEvents int
	if err := st.ReadDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM events WHERE task_id = ? AND kind = ?`, tEmpty, string(protocol.EventTaskCancelled)).Scan(&taskCancelEvents); err != nil || taskCancelEvents != 0 {
		t.Fatalf("expected 0 task.cancelled events on prewarm release, got %d err=%v", taskCancelEvents, err)
	}
	if latestRealID, err := st.GetLatestAttemptIDForTask(ctx, tEmpty); err != nil || latestRealID != origAttID {
		t.Fatalf("expected GetLatestAttemptIDForTask to ignore released prewarm shell and return %q, got %q err=%v", origAttID, latestRealID, err)
	}

	// 2b. Natural 45s timeout ("Done." AttemptSucceeded) on a humanSubscribed task MUST NOT emit OS notification or overwrite participated summary!
	tSub := makeIdleScratch("Subscribed Prewarm Timeout Task")
	if _, err := st.WriteDB().ExecContext(ctx, `
		UPDATE human_participated_tasks
		SET human_subscribed = 1, last_summary = '真实上一轮结论', human_notify_summary = '真实上一轮结论'
		WHERE task_id = ?
	`, tSub); err != nil {
		t.Fatal(err)
	}
	var prevNotifySeq int64
	if err := st.ReadDB().QueryRowContext(ctx, `SELECT human_notify_seq FROM human_participated_tasks WHERE task_id = ?`, tSub).Scan(&prevNotifySeq); err != nil {
		t.Fatal(err)
	}
	cPSub, bPSub := doAPI(http.MethodPost, "/api/tasks/"+tSub+"/voice-prewarm", nil, nil)
	var pRespSub protocol.VoicePrewarmResponse
	if cPSub != http.StatusOK || json.Unmarshal(bPSub, &pRespSub) != nil || !pRespSub.Prewarmed {
		t.Fatalf("prewarm subscribed task = %d %s", cPSub, bPSub)
	}
	dfSub := waitDispatch(tSub)
	if _, err := st.IngestOutboxBatch(ctx, "hub-node", "run_pw_standby", protocol.AttemptOutboxBatchFrame{
		AttemptID:  dfSub.AttemptID,
		LeaseToken: dfSub.LeaseToken,
		Items: []protocol.OutboxItem{
			{
				OutboxSeq: 1,
				EventID:   "evt_sub_pw_done_msg",
				FrameType: protocol.OutboxFrameEvents,
				Payload: map[string]any{
					"kind":       string(protocol.EventACPMessageBatch),
					"visibility": string(protocol.VisibilityRawACP),
					"actorKind":  string(protocol.ActorAgent),
					"actorId":    "agy",
					"payload":    map[string]any{"text": "Done."},
				},
				TS: time.Now().UnixMilli(),
			},
			{
				OutboxSeq: 2,
				EventID:   "evt_sub_pw_done_state",
				FrameType: protocol.OutboxFrameState,
				Payload:   map[string]any{"state": string(protocol.AttemptSucceeded), "stopReason": "end_turn"},
				TS:        time.Now().UnixMilli(),
			},
		},
	}); err != nil {
		t.Fatal(err)
	}
	var afterNotifySeq int64
	var summaryAfter string
	if err := st.ReadDB().QueryRowContext(ctx, `SELECT human_notify_seq, last_summary FROM human_participated_tasks WHERE task_id = ?`, tSub).Scan(&afterNotifySeq, &summaryAfter); err != nil {
		t.Fatal(err)
	}
	if afterNotifySeq != prevNotifySeq {
		t.Fatalf("silent Done. timeout on voice_prewarm MUST NOT advance human_notify_seq, got %d want %d", afterNotifySeq, prevNotifySeq)
	}
	if summaryAfter != "真实上一轮结论" {
		t.Fatalf("silent Done. timeout on voice_prewarm MUST NOT overwrite participated last_summary, got %q", summaryAfter)
	}

	// 3. Hebi8 (_pa) safety: empty voice_prewarm MUST NOT consume unread Hebi8 inbox AND empty succeeded prewarm MUST NOT falsely mark pending fold opening delivered!
	hebi8Task, _, err := st.EnsureHebi8MainTask(ctx, protocol.AdapterAgy)
	if err != nil {
		t.Fatal(err)
	}
	// Seed an unread participated task update so Hebi8 inbox is non-empty.
	cPart, err := st.CreateTask(ctx, store.CreateTaskParams{
		ProjectID:     protocol.ScratchProjectID,
		Title:         "Unread Participated Task",
		Goal:          "finish work",
		MachineID:     "hub-node",
		Adapter:       protocol.AdapterAgy,
		CreateAttempt: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.IngestOutboxBatch(ctx, "hub-node", "run_pw_standby", protocol.AttemptOutboxBatchFrame{
		AttemptID:  cPart.Attempt.AttemptID,
		LeaseToken: cPart.Attempt.LeaseToken,
		Items: []protocol.OutboxItem{{
			OutboxSeq: 1, EventID: "evt_part_done", FrameType: protocol.OutboxFrameState,
			Payload: map[string]any{"state": string(protocol.AttemptSucceeded), "stopReason": "end_turn"},
			TS:      time.Now().UnixMilli(),
		}},
	}); err != nil {
		t.Fatal(err)
	}
	inboxBefore, err := st.ListHebi8Inbox(ctx, true)
	if err != nil || len(inboxBefore.Items) == 0 {
		t.Fatalf("expected non-empty unread Hebi8 inbox before prewarm, got len=%d err=%v", len(inboxBefore.Items), err)
	}

	// Seed a pending Hebi8 fold opening BEFORE voice_prewarm runs so we verify the real pre-fold order:
	// empty voice_prewarm MUST NOT tag hebi8OpeningGeneration, force a new session, consume unread inbox,
	// or clear pendingOpeningGen when it finishes.
	stateJSON, _ := json.Marshal(map[string]any{
		"generation":          1,
		"pendingOpeningGen":   1,
		"lastFoldedAttemptNo": 0,
	})
	if _, err := st.WriteDB().ExecContext(ctx, `
		INSERT OR REPLACE INTO hub_settings (key, value_json, updated_at)
		VALUES ('hebi8_rollover_state', ?, ?)
	`, string(stateJSON), time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}

	cPa, bPa := doAPI(http.MethodPost, "/api/tasks/"+hebi8Task.TaskID+"/voice-prewarm", nil, nil)
	var paResp protocol.VoicePrewarmResponse
	if cPa != http.StatusOK || json.Unmarshal(bPa, &paResp) != nil || !paResp.Prewarmed {
		t.Fatalf("hebi8 prewarm = %d %s", cPa, bPa)
	}
	dfPa := waitDispatch(hebi8Task.TaskID)
	if strings.Contains(dfPa.Prompt, "<hebi8_participated_inbox") {
		t.Fatalf("empty voice_prewarm on Hebi8 MUST NOT inject <hebi8_participated_inbox>, got:\n%s", dfPa.Prompt)
	}
	if !strings.Contains(dfPa.Prompt, `<turn_presence mode="hebi8_human">`) {
		t.Fatalf("expected hebi8_human turn_presence on Hebi8 prewarm, got:\n%s", dfPa.Prompt)
	}
	paRec, err := st.GetAttemptRecord(ctx, dfPa.AttemptID)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(paRec.TriggerPayloadJSON, `"hebi8OpeningGeneration"`) {
		t.Fatalf("empty voice_prewarm MUST NOT attach hebi8OpeningGeneration before a real turn, got: %s", paRec.TriggerPayloadJSON)
	}

	// Complete the empty Hebi8 prewarm attempt cleanly -> inbox must remain unread, and pending fold opening MUST survive.
	if _, err := st.IngestOutboxBatch(ctx, "hub-node", "run_pw_standby", protocol.AttemptOutboxBatchFrame{
		AttemptID:  dfPa.AttemptID,
		LeaseToken: dfPa.LeaseToken,
		Items: []protocol.OutboxItem{{
			OutboxSeq: 1, EventID: "evt_pa_pw_done", FrameType: protocol.OutboxFrameState,
			Payload: map[string]any{"state": string(protocol.AttemptSucceeded), "stopReason": "end_turn"},
			TS:      time.Now().UnixMilli(),
		}},
	}); err != nil {
		t.Fatal(err)
	}
	inboxAfter, err := st.ListHebi8Inbox(ctx, true)
	if err != nil || len(inboxAfter.Items) == 0 {
		t.Fatalf("expected Hebi8 unread inbox preserved after empty voice_prewarm, got len=%d err=%v", len(inboxAfter.Items), err)
	}

	// Next real human attempt MUST still receive hebi8OpeningGeneration=1.
	_, nextAtt, _, err := st.CreateNextAttempt(ctx, store.CreateNextAttemptParams{
		TaskID:      hebi8Task.TaskID,
		MachineID:   "hub-node",
		Adapter:     protocol.AdapterAgy,
		TriggerKind: protocol.TriggerFollowup,
		Prompt:      "real follow-up after empty prewarm",
		ActorKind:   protocol.ActorHuman,
		ActorID:     "human",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(nextAtt.TriggerPayloadJSON, `"hebi8OpeningGeneration":1`) {
		t.Fatalf("expected pending Hebi8 fold opening preserved despite prior empty voice_prewarm attempt, got payload: %s", nextAtt.TriggerPayloadJSON)
	}
}
