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
