package hub

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

func putTestBlob(t *testing.T, srv *Server, data []byte) string {
	t.Helper()
	sum := sha256.Sum256(data)
	hexStr := hex.EncodeToString(sum[:])
	req := httptest.NewRequest(http.MethodPut, "/api/blobs/"+hexStr, bytes.NewReader(data))
	req.RemoteAddr = "127.0.0.1:4310"
	req.Header.Set("X-Orbit-Dev-Token", "dev-secret")
	req.Header.Set("X-Orbit-Request", "1")
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("PUT /api/blobs/%s failed: %d %s", hexStr, w.Code, w.Body.String())
	}
	return hexStr
}

func doAuthedJSON(t *testing.T, srv *Server, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var raw []byte
	if body != nil {
		var err error
		if raw, err = json.Marshal(body); err != nil {
			t.Fatalf("marshal body: %v", err)
		}
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(raw))
	req.RemoteAddr = "127.0.0.1:4310"
	req.Header.Set("X-Orbit-Dev-Token", "dev-secret")
	req.Header.Set("X-Orbit-Request", "1")
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)
	return w
}

func TestValidatePromptAttachments(t *testing.T) {
	srv := newVoiceTestHub(t)
	ctx := t.Context()

	pngBytes := []byte("\x89PNG\r\n\x1a\nfake-png")
	pngSHA := putTestBlob(t, srv, pngBytes)
	oversizeSHA := strings.Repeat("b", 64)
	if err := srv.store.PutBlobRecord(ctx, oversizeSHA, protocol.MaxPromptAttachmentBytes+1, filepath.Join(t.TempDir(), oversizeSHA)); err != nil {
		t.Fatal(err)
	}

	nine := make([]protocol.PromptAttachment, protocol.MaxPromptAttachments+1)
	for i := range nine {
		nine[i] = protocol.PromptAttachment{SHA256: pngSHA, Name: "a.png"}
	}

	rejectCases := []struct {
		name string
		in   []protocol.PromptAttachment
		code string
	}{
		{"missing_blob", []protocol.PromptAttachment{{SHA256: strings.Repeat("a", 64), Name: "ghost.png"}}, "ERR_ATTACHMENT_NOT_FOUND"},
		{"invalid_hex", []protocol.PromptAttachment{{SHA256: "not-hex", Name: "bad.png"}}, "ERR_INVALID_ATTACHMENT"},
		{"uppercase_sha", []protocol.PromptAttachment{{SHA256: strings.ToUpper(pngSHA), Name: "up.png"}}, "ERR_INVALID_ATTACHMENT"},
		{"too_many", nine, "ERR_TOO_MANY_ATTACHMENTS"},
		{"too_large", []protocol.PromptAttachment{{SHA256: oversizeSHA, Name: "huge.bin"}}, "ERR_ATTACHMENT_TOO_LARGE"},
	}
	for _, tc := range rejectCases {
		t.Run(tc.name, func(t *testing.T) {
			_, status, code, err := srv.validatePromptAttachments(ctx, tc.in)
			if err == nil || status != http.StatusBadRequest || code != tc.code {
				t.Fatalf("got (%d, %q, %v), want (400, %q, non-nil)", status, code, err, tc.code)
			}
		})
	}

	got, status, code, err := srv.validatePromptAttachments(ctx, []protocol.PromptAttachment{
		{SHA256: pngSHA, Name: "../../weird/\x00shot.png", MimeType: "IMAGE/JPG; charset=utf-8", SizeBytes: 999999},
		{SHA256: pngSHA, Name: "..", MimeType: "not-a-mime", SizeBytes: -1},
	})
	if err != nil || status != 0 || code != "" || len(got) != 2 {
		t.Fatalf("unexpected validation result: got=%+v status=%d code=%q err=%v", got, status, code, err)
	}
	if got[0].Name != "shot.png" || got[0].MimeType != "image/jpeg" || got[0].SizeBytes != int64(len(pngBytes)) {
		t.Fatalf("unexpected normalized[0]: %+v", got[0])
	}
	if got[1].Name != "attachment" || got[1].MimeType != "application/octet-stream" || got[1].SizeBytes != int64(len(pngBytes)) {
		t.Fatalf("unexpected normalized[1]: %+v", got[1])
	}
}

func TestPromptAttachmentsLifecycleAndRefCountSymmetry(t *testing.T) {
	srv := newVoiceTestHub(t)
	ctx := t.Context()

	now := time.Now().UnixMilli()
	if _, err := srv.store.WriteDB().Exec(`
		INSERT OR REPLACE INTO machines (machine_id, transport_mode, status, role, capabilities_json, resources_json, updated_at)
		VALUES ('hub-node', 'local_ws', 'online', 'full', '["primary-dev"]', '{}', ?)
	`, now); err != nil {
		t.Fatal(err)
	}

	pngBytes := []byte("\x89PNG\r\n\x1a\nfake-png-payload")
	pdfBytes := []byte("%PDF-1.4\nfake-pdf-payload")
	pipeBytes := []byte("%PDF-1.4\npipeline-payload")
	pngSHA := putTestBlob(t, srv, pngBytes)
	pdfSHA := putTestBlob(t, srv, pdfBytes)
	pipeSHA := putTestBlob(t, srv, pipeBytes)

	assertRefs := func(wantPNG, wantPDF, wantPipe int) {
		t.Helper()
		r1, _ := srv.store.GetBlobRecord(ctx, pngSHA)
		r2, _ := srv.store.GetBlobRecord(ctx, pdfSHA)
		r3, _ := srv.store.GetBlobRecord(ctx, pipeSHA)
		if r1.RefCount != wantPNG || r2.RefCount != wantPDF || r3.RefCount != wantPipe {
			t.Fatalf("ref_counts=(png:%d, pdf:%d, pipe:%d), want (%d, %d, %d)",
				r1.RefCount, r2.RefCount, r3.RefCount, wantPNG, wantPDF, wantPipe)
		}
	}
	assertRefs(0, 0, 0)

	// 1. Attachment-only create with duplicate SHA increments distinct SHA once; idempotent replay stays at 1.
	createReq := protocol.CreateTaskRequest{
		IdempotencyKey: "idemp-att-create-1",
		Attachments: []protocol.PromptAttachment{
			{SHA256: pngSHA, Name: "shot.png", MimeType: "image/png"},
			{SHA256: pngSHA, Name: "dup.png", MimeType: "image/png"},
		},
	}
	wCreate := doAuthedJSON(t, srv, http.MethodPost, "/api/projects/_scratch/tasks", createReq)
	if wCreate.Code != http.StatusCreated {
		t.Fatalf("create failed: %d %s", wCreate.Code, wCreate.Body.String())
	}
	var createResp protocol.CreateTaskResponse
	_ = json.Unmarshal(wCreate.Body.Bytes(), &createResp)
	if !strings.Contains(createResp.Task.Title, "shot.png") || createResp.Attempt == nil || len(createResp.Attempt.Attachments) != 2 {
		t.Fatalf("unexpected created task/attempt: %+v", createResp)
	}
	if wReplay := doAuthedJSON(t, srv, http.MethodPost, "/api/projects/_scratch/tasks", createReq); wReplay.Code != http.StatusOK {
		t.Fatalf("expected 200 replay, got %d", wReplay.Code)
	}
	assertRefs(1, 0, 0)

	// 2. Busy followup with attachment queues cleanly (never in-turn drained or bus-mirrored); fork_new_session & /rollover guard.
	wQueued := doAuthedJSON(t, srv, http.MethodPost, "/api/tasks/"+createResp.Task.TaskID+"/followup", protocol.FollowupTaskRequest{
		Mode:        protocol.FollowupModeInject,
		Attachments: []protocol.PromptAttachment{{SHA256: pdfSHA, Name: "design.pdf", MimeType: "application/pdf"}},
	})
	if wQueued.Code != http.StatusAccepted {
		t.Fatalf("expected 202 queued followup, got %d %s", wQueued.Code, wQueued.Body.String())
	}
	var queuedResp protocol.FollowupTaskResponse
	_ = json.Unmarshal(wQueued.Body.Bytes(), &queuedResp)
	assertRefs(1, 1, 0)

	if eligible, err := srv.store.IsPendingInputBusMirrorEligible(ctx, createResp.Task.TaskID, queuedResp.PendingInput.InputID); err != nil || eligible {
		t.Fatalf("attachment input must not be bus-mirror eligible: %v %v", eligible, err)
	}
	if drained, _, _, err := srv.store.DrainInTurnHumanInputs(ctx, createResp.Task.TaskID, createResp.Attempt.AttemptID, "agy_hook", store.MaxInTurnDrainJSONBytes); err != nil || len(drained) != 0 {
		t.Fatalf("text-only drain must skip attachment input: %+v %v", drained, err)
	}

	wFork := doAuthedJSON(t, srv, http.MethodPost, "/api/tasks/"+createResp.Task.TaskID+"/followup", protocol.FollowupTaskRequest{
		Mode:        protocol.FollowupModeForkNewSession,
		Attachments: []protocol.PromptAttachment{{SHA256: pngSHA, Name: "fork.png", MimeType: "image/png"}},
	})
	if wFork.Code != http.StatusCreated {
		t.Fatalf("fork failed: %d %s", wFork.Code, wFork.Body.String())
	}
	var forkResp protocol.FollowupTaskResponse
	_ = json.Unmarshal(wFork.Body.Bytes(), &forkResp)
	assertRefs(2, 1, 0)

	wRollover := doAuthedJSON(t, srv, http.MethodPost, "/api/tasks/"+createResp.Task.TaskID+"/followup", protocol.FollowupTaskRequest{
		Message:     "/rollover summary",
		Attachments: []protocol.PromptAttachment{{SHA256: pdfSHA, Name: "design.pdf", MimeType: "application/pdf"}},
	})
	if wRollover.Code != http.StatusBadRequest || !strings.Contains(wRollover.Body.String(), "ERR_ROLLOVER_ATTACHMENTS_UNSUPPORTED") {
		t.Fatalf("expected 400 ERR_ROLLOVER_ATTACHMENTS_UNSUPPORTED, got %d %s", wRollover.Code, wRollover.Body.String())
	}
	assertRefs(2, 1, 0)

	// 3. Consume queued followup -> dispatch frame + retry inherit attachments without double-incrementing ref_count.
	_, _ = srv.store.FailUndispatchedAttempt(ctx, createResp.Attempt.AttemptID, "TEST_FAIL", "fail 1")
	_, att2, _, err := srv.store.ConsumeNextPendingInput(ctx, store.ConsumeNextPendingInputParams{
		TaskID: createResp.Task.TaskID, MachineID: "hub-node", Adapter: protocol.AdapterAgy,
	})
	if err != nil || att2 == nil || len(att2.Attachments) != 1 || att2.Attachments[0].SHA256 != pdfSHA {
		t.Fatalf("consumed attempt lost attachment: %+v err=%v", att2, err)
	}
	proj, _ := srv.store.GetProject(ctx, protocol.ScratchProjectID)
	if frame, err := srv.buildAttemptDispatchFrame(ctx, *att2, proj, protocol.ProjectAnchorConfig{}, "", 0, "", ""); err != nil || len(frame.Attachments) != 1 {
		t.Fatalf("dispatch frame missing attachment: %+v err=%v", frame, err)
	}
	_, _ = srv.store.FailUndispatchedAttempt(ctx, att2.AttemptID, "TEST_FAIL", "fail 2")
	wRetry := doAuthedJSON(t, srv, http.MethodPost, "/api/tasks/"+createResp.Task.TaskID+"/retry", protocol.RetryTaskRequest{})
	if wRetry.Code != http.StatusCreated {
		t.Fatalf("retry failed: %d %s", wRetry.Code, wRetry.Body.String())
	}
	var retryResp protocol.RetryTaskResponse
	_ = json.Unmarshal(wRetry.Body.Bytes(), &retryResp)
	if len(retryResp.Attempt.Attachments) != 1 || retryResp.Attempt.Attachments[0].SHA256 != pdfSHA {
		t.Fatalf("retry lost attachment: %+v", retryResp.Attempt)
	}
	assertRefs(2, 1, 0)

	// 4. Deferred pipeline child (AfterTaskID): active edge holds ref, cancel cascade decrements, advance transfers ownership to attempt 1.
	pipeAtt := []protocol.PromptAttachment{{SHA256: pipeSHA, Name: "spec.pdf", MimeType: "application/pdf"}}
	var childA, childA2, childB protocol.CreateTaskResponse
	_ = json.Unmarshal(doAuthedJSON(t, srv, http.MethodPost, "/api/projects/_scratch/tasks", protocol.CreateTaskRequest{
		ParentTaskID: createResp.Task.TaskID, Goal: "step A",
	}).Body.Bytes(), &childA)
	_ = json.Unmarshal(doAuthedJSON(t, srv, http.MethodPost, "/api/projects/_scratch/tasks", protocol.CreateTaskRequest{
		ParentTaskID: createResp.Task.TaskID, AfterTaskID: childA.Task.TaskID, Goal: "step B", Attachments: pipeAtt,
	}).Body.Bytes(), &childB)
	_ = json.Unmarshal(doAuthedJSON(t, srv, http.MethodPost, "/api/projects/_scratch/tasks", protocol.CreateTaskRequest{
		ParentTaskID: createResp.Task.TaskID, Goal: "step A2",
	}).Body.Bytes(), &childA2)
	_ = doAuthedJSON(t, srv, http.MethodPost, "/api/projects/_scratch/tasks", protocol.CreateTaskRequest{
		ParentTaskID: createResp.Task.TaskID, AfterTaskID: childA2.Task.TaskID, Goal: "step D", Attachments: pipeAtt,
	})
	assertRefs(2, 1, 2)

	if _, err := srv.store.CancelTaskActiveAttempt(ctx, childA2.Task.TaskID, "human", "abort A2", true); err != nil {
		t.Fatal(err)
	}
	assertRefs(2, 1, 1)

	attARec, _ := srv.store.GetAttemptRecord(ctx, childA.Attempt.AttemptID)
	if _, err := srv.store.IngestOutboxBatch(ctx, "hub-node", "run_pipe", protocol.AttemptOutboxBatchFrame{
		Type: protocol.RunnerMsgOutboxBatch, AttemptID: attARec.AttemptID, LeaseToken: attARec.LeaseToken,
		Items: []protocol.OutboxItem{{
			OutboxSeq: 1, EventID: "evt_a_done", FrameType: protocol.OutboxFrameState, TS: time.Now().UnixMilli(),
			Payload: map[string]any{"state": string(protocol.AttemptSucceeded), "completionSource": string(protocol.CompletionPromptEndTurn)},
		}},
	}); err != nil {
		t.Fatal(err)
	}
	if !srv.advancePipelineEdgesForTask(ctx, childA.Task.TaskID, childA.Attempt.AttemptID) {
		t.Fatalf("advancePipelineEdgesForTask returned false")
	}
	tlB, _ := srv.store.GetTaskTimeline(ctx, childB.Task.TaskID, 0, false)
	if len(tlB.Attempts) != 1 || len(tlB.Attempts[0].Attachments) != 1 || tlB.Attempts[0].Attachments[0].SHA256 != pipeSHA {
		t.Fatalf("pipeline child B attempt missing attachment: %+v", tlB.Attempts)
	}
	assertRefs(2, 1, 1)

	// Settle remaining active attempts and delete parent tree -> all ref_counts return to 0.
	_, _ = srv.store.FailUndispatchedAttempt(ctx, retryResp.Attempt.AttemptID, "TEST_DONE", "settle")
	_, _ = srv.store.FailUndispatchedAttempt(ctx, forkResp.Attempt.AttemptID, "TEST_DONE", "settle")
	_, _ = srv.store.FailUndispatchedAttempt(ctx, tlB.Attempts[0].AttemptID, "TEST_DONE", "settle")
	if _, _, _, _, _, err := srv.store.DeleteTaskWithTree(ctx, createResp.Task.TaskID, "human"); err != nil {
		t.Fatalf("delete tree failed: %v", err)
	}
	assertRefs(0, 0, 0)
}
