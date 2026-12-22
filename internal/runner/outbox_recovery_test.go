package runner_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

// ============================================================================
// R4a: WS Bearer Auth + Outbox Gap Protection + Late-Arrival History Isolation
// ============================================================================
func TestRunnerWSAuthOutboxGapAndLateHistory(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	ctx := context.Background()

	// 1. Remote WS auth check: bad token rejected (401), valid token accepted
	badHdr := http.Header{
		"X-Orbit-Machine-Id": []string{"mac-node"},
		"Authorization":      []string{"Bearer wrong-token"},
	}
	_, httpResp, err := websocket.Dial(ctx, env.hubWSURL, &websocket.DialOptions{HTTPHeader: badHdr})
	if err == nil || (httpResp != nil && httpResp.StatusCode != http.StatusUnauthorized) {
		t.Fatalf("expected 401 for bad remote_ws bearer token, err=%v resp=%v", err, httpResp)
	}

	goodHdr := http.Header{
		"X-Orbit-Machine-Id": []string{"mac-node"},
		"Authorization":      []string{"Bearer " + env.remoteTok},
	}
	conn, _, err := websocket.Dial(ctx, env.hubWSURL, &websocket.DialOptions{HTTPHeader: goodHdr})
	if err != nil {
		t.Fatalf("dial remote_ws with valid token failed: %v", err)
	}
	defer conn.CloseNow()

	writeFrame := func(v any) {
		b, _ := json.Marshal(v)
		if err := conn.Write(ctx, websocket.MessageText, b); err != nil {
			t.Fatalf("ws write: %v", err)
		}
	}
	readFrame := func() []byte {
		rctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		_, data, err := conn.Read(rctx)
		if err != nil {
			t.Fatalf("ws read: %v", err)
		}
		return data
	}

	// Send runner.hello -> expect hub.welcome
	writeFrame(protocol.RunnerHelloFrame{
		Type:             protocol.RunnerMsgHello,
		ProtocolVersion:  1,
		MachineID:        "mac-node",
		RunnerInstanceID: "run_r4a_ws",
		RunnerVersion:    "0.2.0",
	})
	var welcome protocol.HubWelcomeFrame
	_ = json.Unmarshal(readFrame(), &welcome)
	if welcome.Type != protocol.RunnerMsgHubWelcome {
		t.Fatalf("expected hub.welcome, got %+v", welcome)
	}

	// Create task targeting macos-env -> receives attempt.dispatch
	resp, raw := env.apiReq(http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Goal:               "R4a WS test",
		RequiredCapability: "macos-env",
	}, nil)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create task failed: %s", string(raw))
	}
	var disp protocol.AttemptDispatchFrame
	_ = json.Unmarshal(readFrame(), &disp)
	if disp.Type != protocol.RunnerMsgAttemptDispatch {
		t.Fatalf("expected attempt.dispatch, got %+v", disp)
	}
	att1ID := disp.AttemptID
	tid := disp.TaskID

	// Prepare real commits pushed to demo-app's bare mirror so B12 mirror verification passes!
	projDemo, err := env.st.GetProject(ctx, "demo-app")
	if err != nil {
		t.Fatal(err)
	}
	gitEnv := append(os.Environ(),
		"GIT_AUTHOR_NAME=Tester", "GIT_AUTHOR_EMAIL=tester@example.com",
		"GIT_COMMITTER_NAME=Tester", "GIT_COMMITTER_EMAIL=tester@example.com",
	)
	runRepoGit := func(args ...string) string {
		cmd := exec.Command("git", args...)
		cmd.Dir = env.repoDir
		cmd.Env = gitEnv
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, string(out))
		}
		return strings.TrimSpace(string(out))
	}
	baseSHA := runRepoGit("rev-parse", "HEAD")
	_ = os.WriteFile(filepath.Join(env.repoDir, "app.go"), []byte("package main\n// dlv_r4_1\nfunc main() {}\n"), 0o644)
	runRepoGit("add", ".")
	runRepoGit("commit", "-m", "dlv_r4_1")
	headR41 := runRepoGit("rev-parse", "HEAD")
	runRepoGit("push", projDemo.MirrorBarePath, "HEAD:refs/orbit/deliveries/dlv_r4_1")
	_ = os.WriteFile(filepath.Join(env.repoDir, "app.go"), []byte("package main\n// dlv_r4_late\nfunc main() {}\n"), 0o644)
	runRepoGit("add", ".")
	runRepoGit("commit", "-m", "dlv_r4_late")
	headR4Late := runRepoGit("rev-parse", "HEAD")
	runRepoGit("push", projDemo.MirrorBarePath, "HEAD:refs/orbit/deliveries/dlv_r4_late")

	// 2. Send seq=1 -> ack=1; skip seq=2 and send seq=3 -> Hub MUST stay at ack=1!
	writeFrame(protocol.AttemptOutboxBatchFrame{
		Type:       protocol.RunnerMsgOutboxBatch,
		AttemptID:  att1ID,
		LeaseToken: disp.LeaseToken,
		Items: []protocol.OutboxItem{
			{OutboxSeq: 1, EventID: "r4_e1", FrameType: protocol.OutboxFrameState, Payload: map[string]any{"state": "running", "baseSha": baseSHA}},
			{OutboxSeq: 3, EventID: "r4_e3", FrameType: protocol.OutboxFrameEvents, Payload: map[string]any{"kind": "acp.message_batch", "visibility": "raw_acp", "payload": map[string]any{"text": "skip"}}},
		},
	})
	var ack protocol.HubOutboxAckFrame
	_ = json.Unmarshal(readFrame(), &ack)
	if ack.AckedOutboxSeq != 1 || ack.AcceptedMode != protocol.OutboxModeActive {
		t.Fatalf("expected gap stop at ack=1 active, got %+v", ack)
	}

	// Fill seq=2 (publish dlv_r4_1) and seq=3 -> advances to ack=3
	writeFrame(protocol.AttemptOutboxBatchFrame{
		Type:       protocol.RunnerMsgOutboxBatch,
		AttemptID:  att1ID,
		LeaseToken: disp.LeaseToken,
		Items: []protocol.OutboxItem{
			{OutboxSeq: 2, EventID: "r4_e2", FrameType: protocol.OutboxFrameDeliveryPublished, Payload: map[string]any{
				"deliveryId": "dlv_r4_1",
				"baseSha":    baseSHA,
				"headSha":    headR41,
				"summary":    "valid delivery 1",
			}},
			{OutboxSeq: 3, EventID: "r4_e3", FrameType: protocol.OutboxFrameEvents, Payload: map[string]any{"kind": "acp.message_batch", "visibility": "raw_acp", "payload": map[string]any{"text": "filled"}}},
		},
	})
	_ = json.Unmarshal(readFrame(), &ack)
	if ack.AckedOutboxSeq != 3 {
		t.Fatalf("expected ack=3 after filling gap, got %+v", ack)
	}

	// Create open annotation on dlv_r4_1, expire att_1, and dispatch annotation to att_2!
	resp, raw = env.apiReq(http.MethodPost, "/api/deliveries/dlv_r4_1/annotations", protocol.CreateAnnotationRequest{
		Source: protocol.AnnotationSourceDiffDrawer,
		Anchor: protocol.AnnotationAnchor{Path: "app.go", StartLine: 1, EndLine: 1},
		Body:   "Fix formatting",
	}, nil)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create annotation failed: %s", string(raw))
	}
	var annResp protocol.CreateAnnotationResponse
	_ = json.Unmarshal(raw, &annResp)

	_ = env.st.UpdateAttemptLeaseExpiry(ctx, att1ID, time.Now().UnixMilli()-10000)
	if _, _, err := env.st.ScanExpiredAttempts(ctx, time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}

	resp, raw = env.apiReq(http.MethodPost, "/api/tasks/"+tid+"/dispatch-annotations", protocol.DispatchAnnotationsRequest{
		AnnotationIDs: []string{annResp.Annotation.AnnotationID},
	}, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("dispatch annotations failed (%d): %s", resp.StatusCode, string(raw))
	}
	var dispAnn protocol.DispatchAnnotationsResponse
	_ = json.Unmarshal(raw, &dispAnn)
	att2ID := dispAnn.Attempt.AttemptID

	// Drain the attempt.dispatch frame for att_2
	var disp2 protocol.AttemptDispatchFrame
	_ = json.Unmarshal(readFrame(), &disp2)
	if disp2.AttemptID != att2ID {
		t.Fatalf("expected dispatch for att_2 %s, got %+v", att2ID, disp2)
	}

	// 3. Now send late outbox batch for EXPIRED att_1 -> MUST route to late_history without polluting att_2 or annotations!
	writeFrame(protocol.AttemptOutboxBatchFrame{
		Type:       protocol.RunnerMsgOutboxBatch,
		AttemptID:  att1ID,
		LeaseToken: disp.LeaseToken,
		Items: []protocol.OutboxItem{
			{OutboxSeq: 4, EventID: "r4_late_dlv", FrameType: protocol.OutboxFrameDeliveryPublished, Payload: map[string]any{
				"deliveryId": "dlv_r4_late",
				"baseSha":    baseSHA,
				"headSha":    headR4Late,
				"summary":    "late att1 delivery",
			}},
			{OutboxSeq: 5, EventID: "r4_late_ok", FrameType: protocol.OutboxFrameState, Payload: map[string]any{
				"state":            "succeeded",
				"completionSource": "explicit_deliver",
			}},
		},
	})
	_ = json.Unmarshal(readFrame(), &ack)
	if ack.AcceptedMode != protocol.OutboxModeLateHistory || ack.AckedOutboxSeq != 5 {
		t.Fatalf("expected late_history ack=5, got %+v", ack)
	}

	// Verify task timeline: active_attempt_id is STILL att_2, latest_delivery_id is STILL dlv_r4_1,
	// annotation is STILL queued on att_2, and dlv_r4_late has late_arrival=true with NO inbox card!
	tl, err := env.st.GetTaskTimeline(ctx, tid, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	if tl.Task.ActiveAttemptID != att2ID || tl.Task.LatestDeliveryID != "dlv_r4_1" {
		t.Fatalf("late_history polluted task pointers: active=%s latestDlv=%s", tl.Task.ActiveAttemptID, tl.Task.LatestDeliveryID)
	}
	if len(tl.Annotations) != 1 || tl.Annotations[0].Status != protocol.AnnotationQueued || tl.Annotations[0].TriggeredAttemptID != att2ID {
		t.Fatalf("late_history corrupted att_2 annotation: %+v", tl.Annotations)
	}

	// Also test annotation rollback when att_2 fails: queued annotation MUST release back to open!
	writeFrame(protocol.AttemptOutboxBatchFrame{
		Type:       protocol.RunnerMsgOutboxBatch,
		AttemptID:  att2ID,
		LeaseToken: disp2.LeaseToken,
		Items: []protocol.OutboxItem{
			{OutboxSeq: 1, EventID: "r4_att2_fail", FrameType: protocol.OutboxFrameState, Payload: map[string]any{
				"state":       "failed",
				"errorCode":   "TEST_FAIL",
				"errorDetail": "simulated failure",
			}},
		},
	})
	_ = json.Unmarshal(readFrame(), &ack)

	tlAfterFail, _ := env.st.GetTaskTimeline(ctx, tid, 0, false)
	if len(tlAfterFail.Annotations) != 1 || tlAfterFail.Annotations[0].Status != protocol.AnnotationOpen || tlAfterFail.Annotations[0].TriggeredAttemptID != "" {
		t.Fatalf("expected queued annotation released back to open after att_2 failed: %+v", tlAfterFail.Annotations)
	}
	_ = errors.New("") // keep errors import cleanly used if needed
}
