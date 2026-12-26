package hub_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

func TestExplicitFullPermissionNotInheritedAcrossFollowup(t *testing.T) {
	t.Parallel()
	_, ts, _, dataDir := newOnboardingTestServer(t, true)
	ctx := context.Background()
	st, err := store.Open(ctx, dataDir+"/orbit.sqlite")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	devHdrs := map[string]string{
		"X-Orbit-Dev-Token": "test-dev-token-secret",
		"X-Orbit-Request":   "1",
	}

	machID, runnerTok := pairTestRunner(t, ts, devHdrs, "perm-node")
	wsBase := "ws" + strings.TrimPrefix(ts.URL, "http")
	dialCtx, dialCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer dialCancel()
	rc, _, err := websocket.Dial(dialCtx, wsBase+"/ws/runner", &websocket.DialOptions{
		HTTPHeader: http.Header{
			"X-Orbit-Machine-Id": []string{machID},
			"Authorization":      []string{"Bearer " + runnerTok},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rc.CloseNow()
	helloBytes, _ := json.Marshal(protocol.RunnerHelloFrame{
		Type:             protocol.RunnerMsgHello,
		ProtocolVersion:  1,
		MachineID:        machID,
		RunnerInstanceID: "run_perm",
		Adapters:         []protocol.Adapter{protocol.AdapterAgy},
	})
	_ = rc.Write(dialCtx, websocket.MessageText, helloBytes)
	_, _, _ = rc.Read(dialCtx) // hub.welcome

	// Turn 1: created with ExplicitFullPermission=true and mode=bypassPermissions
	cResp := doOnbJSONReq(t, ts, http.MethodPost, "/api/projects/_scratch/tasks", protocol.CreateTaskRequest{
		Goal:                   "turn 1 full",
		MachineID:              machID,
		Config:                 map[string]string{"mode": "bypassPermissions"},
		ExplicitFullPermission: true,
	}, devHdrs)
	var created protocol.CreateTaskResponse
	_ = json.NewDecoder(cResp.Body).Decode(&created)
	cResp.Body.Close()
	if cResp.StatusCode != http.StatusCreated {
		t.Fatalf("create task status=%d", cResp.StatusCode)
	}
	_, raw1, err := rc.Read(dialCtx)
	if err != nil {
		t.Fatal(err)
	}
	var disp1 protocol.AttemptDispatchFrame
	_ = json.Unmarshal(raw1, &disp1)
	if !disp1.ExplicitFullPermission {
		t.Fatalf("expected turn 1 dispatch ExplicitFullPermission=true")
	}

	// Mark the authorized attempt done, then send a followup with no overrides.
	_, _ = st.WriteDB().ExecContext(ctx, `UPDATE attempts SET state = 'succeeded', finished_at = 1700000000000 WHERE attempt_id = ?`, created.Attempt.AttemptID)
	_, _ = st.WriteDB().ExecContext(ctx, `UPDATE tasks SET active_attempt_id = NULL, state = 'in_review' WHERE task_id = ?`, created.Task.TaskID)

	fResp := doOnbJSONReq(t, ts, http.MethodPost, "/api/tasks/"+created.Task.TaskID+"/followup", protocol.FollowupTaskRequest{
		Message: "turn 2 without explicit full",
		Mode:    protocol.FollowupModeQueue,
	}, devHdrs)
	fResp.Body.Close()
	if fResp.StatusCode != http.StatusCreated {
		t.Fatalf("followup status=%d", fResp.StatusCode)
	}
	_, raw2, err := rc.Read(dialCtx)
	if err != nil {
		t.Fatal(err)
	}
	var disp2 protocol.AttemptDispatchFrame
	_ = json.Unmarshal(raw2, &disp2)
	if disp2.ExplicitFullPermission || protocol.IsFullBypassMode(disp2.DesiredConfig["mode"]) {
		t.Fatalf("turn 2 inherited full permission: explicit=%v mode=%q", disp2.ExplicitFullPermission, disp2.DesiredConfig["mode"])
	}
}

func TestAgyYoloInheritedAcrossFollowup(t *testing.T) {
	t.Parallel()
	_, ts, _, dataDir := newOnboardingTestServer(t, true)
	ctx := context.Background()
	st, err := store.Open(ctx, dataDir+"/orbit.sqlite")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	devHdrs := map[string]string{
		"X-Orbit-Dev-Token": "test-dev-token-secret",
		"X-Orbit-Request":   "1",
	}

	machID, runnerTok := pairTestRunner(t, ts, devHdrs, "perm-node")
	wsBase := "ws" + strings.TrimPrefix(ts.URL, "http")
	dialCtx, dialCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer dialCancel()
	rc, _, err := websocket.Dial(dialCtx, wsBase+"/ws/runner", &websocket.DialOptions{
		HTTPHeader: http.Header{
			"X-Orbit-Machine-Id": []string{machID},
			"Authorization":      []string{"Bearer " + runnerTok},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rc.CloseNow()
	helloBytes, _ := json.Marshal(protocol.RunnerHelloFrame{
		Type:             protocol.RunnerMsgHello,
		ProtocolVersion:  1,
		MachineID:        machID,
		RunnerInstanceID: "run_perm",
		Adapters:         []protocol.Adapter{protocol.AdapterAgy},
	})
	_ = rc.Write(dialCtx, websocket.MessageText, helloBytes)
	_, _, _ = rc.Read(dialCtx) // hub.welcome
	badResp := doOnbJSONReq(t, ts, http.MethodPost, "/api/projects/_scratch/tasks", protocol.CreateTaskRequest{
		Goal: "unconfirmed yolo", MachineID: machID, Config: map[string]string{"mode": "yolo"},
	}, devHdrs)
	badResp.Body.Close()
	if badResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("unconfirmed agy YOLO status=%d", badResp.StatusCode)
	}

	// Turn 1: explicitly select persistent agy YOLO.
	cResp := doOnbJSONReq(t, ts, http.MethodPost, "/api/projects/_scratch/tasks", protocol.CreateTaskRequest{
		Goal:                   "turn 1 full",
		MachineID:              machID,
		Config:                 map[string]string{"mode": "yolo"},
		ExplicitFullPermission: true,
	}, devHdrs)
	var created protocol.CreateTaskResponse
	_ = json.NewDecoder(cResp.Body).Decode(&created)
	cResp.Body.Close()
	if cResp.StatusCode != http.StatusCreated {
		t.Fatalf("create task status=%d", cResp.StatusCode)
	}
	_, raw1, err := rc.Read(dialCtx)
	if err != nil {
		t.Fatal(err)
	}
	var disp1 protocol.AttemptDispatchFrame
	_ = json.Unmarshal(raw1, &disp1)
	if !disp1.ExplicitFullPermission {
		t.Fatalf("expected turn 1 dispatch ExplicitFullPermission=true")
	}

	// Mark the authorized attempt done, then send a followup with no overrides.
	_, _ = st.WriteDB().ExecContext(ctx, `UPDATE attempts SET state = 'succeeded', finished_at = 1700000000000 WHERE attempt_id = ?`, created.Attempt.AttemptID)
	_, _ = st.WriteDB().ExecContext(ctx, `UPDATE tasks SET active_attempt_id = NULL, state = 'in_review' WHERE task_id = ?`, created.Task.TaskID)

	fResp := doOnbJSONReq(t, ts, http.MethodPost, "/api/tasks/"+created.Task.TaskID+"/followup", protocol.FollowupTaskRequest{
		Message: "turn 2 inherits YOLO",
		Mode:    protocol.FollowupModeQueue,
	}, devHdrs)
	fResp.Body.Close()
	if fResp.StatusCode != http.StatusCreated {
		t.Fatalf("followup status=%d", fResp.StatusCode)
	}
	_, raw2, err := rc.Read(dialCtx)
	if err != nil {
		t.Fatal(err)
	}
	var disp2 protocol.AttemptDispatchFrame
	_ = json.Unmarshal(raw2, &disp2)
	if !disp2.ExplicitFullPermission || disp2.DesiredConfig["mode"] != "yolo" {
		t.Fatalf("turn 2 lost agy YOLO permission: explicit=%v mode=%q", disp2.ExplicitFullPermission, disp2.DesiredConfig["mode"])
	}

	// Unconfirmed unnormalized " YOLO " must be rejected with 400.
	badCaseResp := doOnbJSONReq(t, ts, http.MethodPost, "/api/projects/_scratch/tasks", protocol.CreateTaskRequest{
		Goal: "unconfirmed YOLO casing", MachineID: machID, Config: map[string]string{"mode": " YOLO "},
	}, devHdrs)
	badCaseResp.Body.Close()
	if badCaseResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("unconfirmed agy ' YOLO ' status=%d, want 400", badCaseResp.StatusCode)
	}

	// Mark turn 2 done with a delivery, add an annotation, and dispatch annotations on the idle agy YOLO task -> must carry ExplicitFullPermission=true.
	_, err = st.IngestOutboxBatch(ctx, machID, "run_perm", protocol.AttemptOutboxBatchFrame{
		AttemptID:  disp2.AttemptID,
		LeaseToken: disp2.LeaseToken,
		Items: []protocol.OutboxItem{
			{
				OutboxSeq: 1,
				EventID:   "ev_yolo_dlv",
				FrameType: protocol.OutboxFrameDeliveryPublished,
				Payload: map[string]any{
					"deliveryId": "dlv_hub_yolo_1",
					"baseSha":    "1111111111111111111111111111111111111111",
					"headSha":    "2222222222222222222222222222222222222222",
					"summary":    "turn 2 delivery",
				},
			},
			{
				OutboxSeq: 2,
				EventID:   "ev_yolo_done",
				FrameType: protocol.OutboxFrameState,
				Payload:   map[string]any{"state": "succeeded", "completionSource": "explicit_deliver"},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	ann, _, _, err := st.CreateAnnotation(ctx, store.CreateAnnotationParams{
		DeliveryID: "dlv_hub_yolo_1",
		Source:     protocol.AnnotationSourceDiffDrawer,
		Anchor:     protocol.AnnotationAnchor{Path: "app.go", StartLine: 1, EndLine: 1},
		Body:       "please review",
		ActorID:    "human",
	})
	if err != nil {
		t.Fatal(err)
	}
	annResp := doOnbJSONReq(t, ts, http.MethodPost, "/api/tasks/"+created.Task.TaskID+"/dispatch-annotations", protocol.DispatchAnnotationsRequest{
		AnnotationIDs: []string{ann.AnnotationID},
		Message:       "apply review",
	}, devHdrs)
	annResp.Body.Close()
	if annResp.StatusCode != http.StatusOK {
		t.Fatalf("dispatch-annotations status=%d", annResp.StatusCode)
	}
	_, raw3, err := rc.Read(dialCtx)
	if err != nil {
		t.Fatal(err)
	}
	var disp3 protocol.AttemptDispatchFrame
	_ = json.Unmarshal(raw3, &disp3)
	if !disp3.ExplicitFullPermission || disp3.DesiredConfig["mode"] != "yolo" {
		t.Fatalf("dispatch-annotations lost agy YOLO permission: explicit=%v mode=%q", disp3.ExplicitFullPermission, disp3.DesiredConfig["mode"])
	}
}

func TestTaskMCPsLiveCatalogSteeringGuardAndChildNonInheritance(t *testing.T) {
	t.Parallel()
	_, ts, _, dataDir := newOnboardingTestServer(t, true)
	ctx := context.Background()
	st, err := store.Open(ctx, dataDir+"/orbit.sqlite")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	devHdrs := map[string]string{
		"X-Orbit-Dev-Token": "test-dev-token-secret",
		"X-Orbit-Request":   "1",
	}

	machID, runnerTok := pairTestRunner(t, ts, devHdrs, "mcp-node")
	wsBase := "ws" + strings.TrimPrefix(ts.URL, "http")
	dialCtx, dialCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer dialCancel()
	rc, _, err := websocket.Dial(dialCtx, wsBase+"/ws/runner", &websocket.DialOptions{
		HTTPHeader: http.Header{
			"X-Orbit-Machine-Id": []string{machID},
			"Authorization":      []string{"Bearer " + runnerTok},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rc.CloseNow()

	// 1. Hello advertises sorted external MCP names only; Hub surfaces them on /api/machines and /api/bootstrap.
	helloBytes, _ := json.Marshal(protocol.RunnerHelloFrame{
		Type:             protocol.RunnerMsgHello,
		ProtocolVersion:  1,
		MachineID:        machID,
		RunnerInstanceID: "run_mcp_1",
		Capabilities:     []string{protocol.RunnerCapInjectV1},
		Adapters:         []protocol.Adapter{protocol.AdapterCodex, protocol.AdapterAgy},
		AvailableMCPs:    []string{"postgres-ro", "orbit", "chrome-devtools", "postgres-ro"},
	})
	if err := rc.Write(dialCtx, websocket.MessageText, helloBytes); err != nil {
		t.Fatal(err)
	}
	_, _, _ = rc.Read(dialCtx) // hub.welcome

	fetchMachineMCPs := func() []string {
		t.Helper()
		resp := doOnbJSONReq(t, ts, http.MethodGet, "/api/machines", nil, devHdrs)
		defer resp.Body.Close()
		var body protocol.ListMachinesResponse
		if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		for _, m := range body.Machines {
			if m.MachineID == machID {
				return m.AvailableMCPs
			}
		}
		t.Fatalf("machine %s not found in /api/machines", machID)
		return nil
	}
	if got := fetchMachineMCPs(); strings.Join(got, ",") != "chrome-devtools,postgres-ro" {
		t.Fatalf("machines availableMcps after hello = %v, want [chrome-devtools postgres-ro]", got)
	}

	// Heartbeat refreshes availableMcps live without reconnect.
	hbBytes, _ := json.Marshal(protocol.RunnerHeartbeatFrame{
		Type:                   protocol.RunnerMsgHeartbeat,
		HeartbeatSeq:           1,
		MachineID:              machID,
		RunnerInstanceID:       "run_mcp_1",
		Adapters:               []protocol.Adapter{protocol.AdapterCodex, protocol.AdapterAgy},
		AvailableMCPs:          []string{"github-ro"},
		LiveAttemptLeaseTokens: []protocol.LiveAttemptLease{},
		Resources:              map[string]protocol.ResourceState{},
	})
	if err := rc.Write(dialCtx, websocket.MessageText, hbBytes); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Join(fetchMachineMCPs(), ",") == "github-ro" {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if got := fetchMachineMCPs(); strings.Join(got, ",") != "github-ro" {
		t.Fatalf("machines availableMcps after heartbeat = %v, want [github-ro]", got)
	}

	// 2. Create running task on Codex with NO MCPs attached.
	cResp := doOnbJSONReq(t, ts, http.MethodPost, "/api/projects/_scratch/tasks", protocol.CreateTaskRequest{
		Goal:      "running turn",
		MachineID: machID,
		Adapter:   protocol.AdapterCodex,
	}, devHdrs)
	var created protocol.CreateTaskResponse
	_ = json.NewDecoder(cResp.Body).Decode(&created)
	cResp.Body.Close()
	if cResp.StatusCode != http.StatusCreated || created.Attempt == nil {
		t.Fatalf("create task failed: status=%d resp=%+v", cResp.StatusCode, created)
	}
	_, raw1, err := rc.Read(dialCtx)
	if err != nil {
		t.Fatal(err)
	}
	var disp1 protocol.AttemptDispatchFrame
	_ = json.Unmarshal(raw1, &disp1)
	if disp1.DesiredConfig["mcps"] != "" {
		t.Fatalf("expected empty mcps on turn 1, got %q", disp1.DesiredConfig["mcps"])
	}
	_, _ = st.WriteDB().ExecContext(ctx, `UPDATE attempts SET state = 'running' WHERE attempt_id = ?`, created.Attempt.AttemptID)

	// 3. In-turn steering guard (Case A): followup mode=inject with changed req.Config["mcps"] downgrades to queue.
	fInj := doOnbJSONReq(t, ts, http.MethodPost, "/api/tasks/"+created.Task.TaskID+"/followup", protocol.FollowupTaskRequest{
		Message: "use postgres next turn",
		Mode:    protocol.FollowupModeInject,
		Config:  map[string]string{"mcps": "postgres-ro"},
	}, devHdrs)
	var fInjBody protocol.FollowupTaskResponse
	_ = json.NewDecoder(fInj.Body).Decode(&fInjBody)
	fInj.Body.Close()
	if fInj.StatusCode != http.StatusAccepted || fInjBody.Mode != protocol.FollowupModeQueue {
		t.Fatalf("expected inject with mcps change downgraded to queue (202), got status=%d mode=%q", fInj.StatusCode, fInjBody.Mode)
	}

	// 4. PUT /api/tasks/{taskId}/mcps updates desired_config_json, rejects reserved names, and
	//    In-turn steering guard (Case B) also downgrades a subsequent plain mode=inject when task mcps != running attempt mcps.
	badMCP := doOnbJSONReq(t, ts, http.MethodPut, "/api/tasks/"+created.Task.TaskID+"/mcps", protocol.UpdateTaskMCPsRequest{
		MCPs: []string{"orbit1234abcd"},
	}, devHdrs)
	badMCP.Body.Close()
	if badMCP.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for reserved orbit MCP name, got %d", badMCP.StatusCode)
	}
	updResp := doOnbJSONReq(t, ts, http.MethodPut, "/api/tasks/"+created.Task.TaskID+"/mcps", protocol.UpdateTaskMCPsRequest{
		MCPs: []string{"postgres-ro", "chrome-devtools"},
	}, devHdrs)
	var updBody protocol.UpdateTaskMCPsResponse
	_ = json.NewDecoder(updResp.Body).Decode(&updBody)
	updResp.Body.Close()
	if updResp.StatusCode != http.StatusOK || updBody.RuntimeConfig["mcps"] != "chrome-devtools,postgres-ro" {
		t.Fatalf("PUT /mcps unexpected response: status=%d body=%+v", updResp.StatusCode, updBody)
	}
	fInj2 := doOnbJSONReq(t, ts, http.MethodPost, "/api/tasks/"+created.Task.TaskID+"/followup", protocol.FollowupTaskRequest{
		Message: "plain inject after mid-turn PUT /mcps",
		Mode:    protocol.FollowupModeInject,
	}, devHdrs)
	var fInj2Body protocol.FollowupTaskResponse
	_ = json.NewDecoder(fInj2.Body).Decode(&fInj2Body)
	fInj2.Body.Close()
	if fInj2.StatusCode != http.StatusAccepted || fInj2Body.Mode != protocol.FollowupModeQueue {
		t.Fatalf("expected inject after mid-turn PUT /mcps downgraded to queue (202), got status=%d mode=%q", fInj2.StatusCode, fInj2Body.Mode)
	}

	// Verify runner did NOT receive any attempt.inject frame for either downgraded followup.
	peekCtx, peekCancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
	defer peekCancel()
	if _, rawUnexpected, rErr := rc.Read(peekCtx); rErr == nil {
		t.Fatalf("runner unexpectedly received WS frame during downgraded inject: %s", string(rawUnexpected))
	}

	// 5. Child sessions spawned via CreateChildTask must NOT inherit parent external mcps by default,
	//    while explicit child config.mcps is honored.
	chDefault := doOnbJSONReq(t, ts, http.MethodPost, "/api/tasks/"+created.Task.TaskID+"/children", protocol.CreateChildTaskRequest{
		Title:     "child no inherit",
		Goal:      "do isolated work",
		MachineID: machID,
		Adapter:   protocol.AdapterAgy,
	}, devHdrs)
	var chDefaultBody protocol.CreateTaskResponse
	_ = json.NewDecoder(chDefault.Body).Decode(&chDefaultBody)
	chDefault.Body.Close()
	if chDefault.StatusCode != http.StatusCreated || chDefaultBody.Attempt == nil {
		t.Fatalf("spawn default child failed: status=%d body=%+v", chDefault.StatusCode, chDefaultBody)
	}
	chAtt, err := st.GetAttemptRecord(ctx, chDefaultBody.Attempt.AttemptID)
	if err != nil {
		t.Fatal(err)
	}
	if chAtt.DesiredConfig["mcps"] != "" {
		t.Fatalf("child task unexpectedly inherited parent mcps: %v", chAtt.DesiredConfig)
	}

	chExplicit := doOnbJSONReq(t, ts, http.MethodPost, "/api/tasks/"+created.Task.TaskID+"/children", protocol.CreateChildTaskRequest{
		Title:     "child explicit mcp",
		Goal:      "do browser work",
		MachineID: machID,
		Adapter:   protocol.AdapterAgy,
		Config:    map[string]string{"mcps": "github-ro"},
	}, devHdrs)
	var chExplicitBody protocol.CreateTaskResponse
	_ = json.NewDecoder(chExplicit.Body).Decode(&chExplicitBody)
	chExplicit.Body.Close()
	if chExplicit.StatusCode != http.StatusCreated || chExplicitBody.Attempt == nil {
		t.Fatalf("spawn explicit child failed: status=%d body=%+v", chExplicit.StatusCode, chExplicitBody)
	}
	chExpAtt, err := st.GetAttemptRecord(ctx, chExplicitBody.Attempt.AttemptID)
	if err != nil {
		t.Fatal(err)
	}
	if chExpAtt.DesiredConfig["mcps"] != "github-ro" {
		t.Fatalf("child explicit mcps = %q, want github-ro", chExpAtt.DesiredConfig["mcps"])
	}

	// 6. Archiving rejects PUT /api/tasks/{taskId}/mcps with 409.
	_, _ = st.WriteDB().ExecContext(ctx, `UPDATE attempts SET state = 'succeeded', finished_at = 1700000000000 WHERE task_id IN (?, ?, ?)`,
		created.Task.TaskID, chDefaultBody.Task.TaskID, chExplicitBody.Task.TaskID)
	_, _ = st.WriteDB().ExecContext(ctx, `UPDATE tasks SET active_attempt_id = NULL, state = 'done' WHERE task_id IN (?, ?, ?)`,
		created.Task.TaskID, chDefaultBody.Task.TaskID, chExplicitBody.Task.TaskID)
	if _, _, err := st.ArchiveTask(ctx, created.Task.TaskID, "human"); err != nil {
		t.Fatal(err)
	}
	archResp := doOnbJSONReq(t, ts, http.MethodPut, "/api/tasks/"+created.Task.TaskID+"/mcps", protocol.UpdateTaskMCPsRequest{
		MCPs: []string{"github-ro"},
	}, devHdrs)
	archResp.Body.Close()
	if archResp.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 on archived task PUT /mcps, got %d", archResp.StatusCode)
	}
}
