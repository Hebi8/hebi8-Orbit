package hub_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	acp "github.com/coder/acp-go-sdk"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/runner"
)

type noopAcpDriver struct{}

func (noopAcpDriver) Start(context.Context, runner.SessionUpdateHandler, runner.PermissionHandler) error {
	return nil
}
func (noopAcpDriver) Close(context.Context) error { return nil }
func (noopAcpDriver) SupportsResume() bool        { return false }
func (noopAcpDriver) SupportsLoad() bool          { return false }
func (noopAcpDriver) SupportsMetaSystemPrompt() bool {
	return false
}
func (noopAcpDriver) SupportsImagePrompt() bool { return false }
func (noopAcpDriver) SupportsAudioPrompt() bool { return false }
func (noopAcpDriver) IsSessionLiveInMemory(acp.SessionId) bool { return false }
func (noopAcpDriver) NewSession(context.Context, string, string) (acp.NewSessionResponse, error) {
	return acp.NewSessionResponse{}, nil
}
func (noopAcpDriver) ResumeSession(context.Context, acp.SessionId, string) (acp.ResumeSessionResponse, error) {
	return acp.ResumeSessionResponse{}, nil
}
func (noopAcpDriver) LoadSession(context.Context, acp.SessionId, string) (acp.LoadSessionResponse, error) {
	return acp.LoadSessionResponse{}, nil
}
func (noopAcpDriver) CloseSession(context.Context, acp.SessionId) error { return nil }
func (noopAcpDriver) SetConfigOption(context.Context, acp.SessionId, string, string) (acp.SetSessionConfigOptionResponse, error) {
	return acp.SetSessionConfigOptionResponse{}, nil
}
func (noopAcpDriver) SetSessionMode(context.Context, acp.SessionId, string) (acp.SetSessionModeResponse, error) {
	return acp.SetSessionModeResponse{}, nil
}
func (noopAcpDriver) Prompt(context.Context, acp.SessionId, string) (acp.PromptResponse, error) {
	return acp.PromptResponse{StopReason: acp.StopReasonEndTurn}, nil
}
func (noopAcpDriver) PromptBlocks(context.Context, acp.SessionId, []acp.ContentBlock) (acp.PromptResponse, error) {
	return acp.PromptResponse{StopReason: acp.StopReasonEndTurn}, nil
}
func (noopAcpDriver) Cancel(context.Context, acp.SessionId) error { return nil }

// TestRealRunnerHubSpoolReplayAfter30MinAndSendIdempotency covers Fixes #1 and #2 (Hub side):
//  1. Real Runner + Real Hub + Real busd: an attempt finished >30 min ago (backdated 2h) replays its
//     local bus_spool bus-say with X-Orbit-Spool-Replay: 1 and succeeds with exact idempotency (no 403 cutoff);
//     archived caller tasks are still rejected cleanly.
//  2. Duplicate POST /api/runner/delegate/send (action="send") carrying the same Idempotency-Key header
//     never double-enqueues into task_pending_inputs.
func TestRealRunnerHubSpoolReplayAfter30MinAndSendIdempotency(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	env := setupMultiProjectBus(t)

	// Create Task A (sender) and Task B (recipient), complete Task A's attempt and keep Task B idle.
	code, raw := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", map[string]any{
		"title": "Offline Sender A",
		"goal":  "Work offline",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create task A = %d: %s", code, string(raw))
	}
	var taskA protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &taskA)
	dfA := env.waitDispatchForTask(t, taskA.Task.TaskID, 5*time.Second)
	finishAttemptWithReply(t, env, dfA, "prov_a_old", "finished offline", protocol.AttemptSucceeded)

	code, raw = env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", map[string]any{
		"title": "Recipient B",
		"goal":  "Wait for delayed replay",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create task B = %d: %s", code, string(raw))
	}
	var taskB protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &taskB)
	dfB := env.waitDispatchForTask(t, taskB.Task.TaskID, 5*time.Second)
	finishAttemptWithReply(t, env, dfB, "prov_b_1", "idle now", protocol.AttemptSucceeded)

	// DAG access control: explicitly authorize directed path A -> B for spool bus-say replay.
	if _, err := env.st.EnsureActiveWakeupEdge(ctx, taskA.Task.TaskID, taskB.Task.TaskID, "custom", "bidirectional", false, "{}"); err != nil {
		t.Fatalf("EnsureActiveWakeupEdge A->B: %v", err)
	}

	// Backdate Task A's attempt finished_at by 2 hours (> 30 min legacy cutoff).
	twoHoursAgo := time.Now().Add(-2 * time.Hour).UnixMilli()
	if _, err := env.st.WriteDB().ExecContext(ctx, `UPDATE attempts SET finished_at = ? WHERE attempt_id = ?`, twoHoursAgo, dfA.AttemptID); err != nil {
		t.Fatalf("backdate finished_at: %v", err)
	}

	// Spin up a real runner.Runner pointed at Hub HTTP URL, enqueue a local bus_spool item bound to dfA, and drain!
	runnerDir := t.TempDir()
	runnerOutboxPath := filepath.Join(runnerDir, "runner-outbox.sqlite")
	sockDir := shortTestDir(t, "h8orsp*")
	r, err := runner.New(ctx, runner.Config{
		MachineID:    "hub-node",
		HubHTTPURL:   env.ts.URL,
		BearerToken:  env.runnerToken,
		DataDir:      runnerDir,
		OutboxDBPath: runnerOutboxPath,
		SocketPath:   filepath.Join(sockDir, "r.sock"),
		Driver:       noopAcpDriver{},
	})
	if err != nil {
		t.Fatalf("runner.New: %v", err)
	}
	defer func() { _ = r.Close(context.Background()) }()

	ob, err := runner.OpenLocalOutbox(ctx, runnerOutboxPath)
	if err != nil {
		t.Fatalf("open runner outbox: %v", err)
	}
	defer ob.Close()

	spoolPayload, _ := json.Marshal(map[string]any{
		"callerTaskId":    taskA.Task.TaskID,
		"callerAttemptId": dfA.AttemptID,
		"to":              taskB.Task.TaskID,
		"body":            "Delayed report sent 2h after disconnect",
		"idempotency_key": "spool:delayed-2h-key",
	})
	if _, err := ob.EnqueueBusSpool(ctx, runner.BusSpoolItem{
		SpoolID:        "spl_delayed_1",
		Action:         "bus-say",
		Target:         "task:" + taskB.Task.TaskID,
		TaskID:         taskA.Task.TaskID,
		AttemptID:      dfA.AttemptID,
		IdempotencyKey: `["bus-say","task:` + taskB.Task.TaskID + `","` + taskA.Task.TaskID + `","spool:delayed-2h-key"]`,
		PayloadJSON:    string(spoolPayload),
	}); err != nil {
		t.Fatalf("EnqueueBusSpool: %v", err)
	}

	if err := r.DrainBusSpoolOnce(ctx); err != nil {
		t.Fatalf("DrainBusSpoolOnce (2h old attempt): %v", err)
	}
	if cnt, err := ob.CountBusSpool(ctx); err != nil || cnt != 0 {
		t.Fatalf("expected bus_spool empty after successful 2h replay, got %d (err=%v)", cnt, err)
	}

	// Recipient B MUST wake up and receive the delayed message!
	dfB2 := env.waitDispatchForTask(t, taskB.Task.TaskID, 5*time.Second)
	if !strings.Contains(dfB2.Prompt, "Delayed report sent 2h after disconnect") {
		t.Fatalf("expected recipient B to receive 2h-delayed spool message, got:\n%s", dfB2.Prompt)
	}
	finishAttemptWithReply(t, env, dfB2, "prov_b_1", "received", protocol.AttemptSucceeded)

	// Re-replaying the exact same idempotency_key MUST be idempotently deduplicated (no duplicate message/wake on B).
	if _, err := ob.EnqueueBusSpool(ctx, runner.BusSpoolItem{
		SpoolID:        "spl_delayed_2",
		Action:         "bus-say",
		Target:         "task:" + taskB.Task.TaskID,
		TaskID:         taskA.Task.TaskID,
		AttemptID:      dfA.AttemptID,
		IdempotencyKey: `["bus-say","task:` + taskB.Task.TaskID + `","` + taskA.Task.TaskID + `","spool:delayed-2h-key-retry2"]`,
		PayloadJSON:    string(spoolPayload),
	}); err != nil {
		t.Fatalf("EnqueueBusSpool dup: %v", err)
	}
	if err := r.DrainBusSpoolOnce(ctx); err != nil {
		t.Fatalf("DrainBusSpoolOnce dup: %v", err)
	}
	peekB, err := env.srv.BusBridge().PeekUnreadMessages(ctx, "task:"+taskB.Task.TaskID, 20)
	if err != nil || len(peekB.Messages) != 0 {
		t.Fatalf("expected 0 new unread messages on B after idempotent duplicate replay, got %+v err=%v", peekB.Messages, err)
	}

	// Archiving caller taskA MUST reject subsequent spool replays cleanly (409 -> dropped from spool, no delivery to B).
	if code, raw := env.doAPI(t, http.MethodPost, "/api/tasks/"+taskA.Task.TaskID+"/archive", nil, nil); code != http.StatusOK {
		t.Fatalf("archive taskA = %d: %s", code, string(raw))
	}
	archivedPayload, _ := json.Marshal(map[string]any{
		"callerTaskId":    taskA.Task.TaskID,
		"callerAttemptId": dfA.AttemptID,
		"to":              taskB.Task.TaskID,
		"body":            "Should be rejected after archive",
		"idempotency_key": "spool:after-archive-key",
	})
	if _, err := ob.EnqueueBusSpool(ctx, runner.BusSpoolItem{
		SpoolID:        "spl_archived_3",
		Action:         "bus-say",
		Target:         "task:" + taskB.Task.TaskID,
		TaskID:         taskA.Task.TaskID,
		AttemptID:      dfA.AttemptID,
		IdempotencyKey: `["bus-say","task:` + taskB.Task.TaskID + `","` + taskA.Task.TaskID + `","spool:after-archive-key"]`,
		PayloadJSON:    string(archivedPayload),
	}); err != nil {
		t.Fatalf("EnqueueBusSpool archived: %v", err)
	}
	if err := r.DrainBusSpoolOnce(ctx); err != nil {
		t.Fatalf("DrainBusSpoolOnce archived: %v", err)
	}
	if cnt, err := ob.CountBusSpool(ctx); err != nil || cnt != 0 {
		t.Fatalf("expected archived 4xx spool item dropped cleanly, got %d err=%v", cnt, err)
	}
	peekAfterArch, err := env.srv.BusBridge().PeekUnreadMessages(ctx, "task:"+taskB.Task.TaskID, 20)
	if err != nil || len(peekAfterArch.Messages) != 0 {
		t.Fatalf("expected archived caller spool replay NOT delivered to B, got %+v err=%v", peekAfterArch.Messages, err)
	}

	// Fix #2 (Hub side): Delegate /send with identical Idempotency-Key header MUST deduplicate on retry.
	code, raw = env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", map[string]any{
		"title": "Parent Sender",
		"goal":  "Coordinate child",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create parent = %d: %s", code, string(raw))
	}
	var parent protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &parent)
	dfP := env.waitDispatchForTask(t, parent.Task.TaskID, 5*time.Second)

	code, raw = env.doRunnerDelegate(t, "spawn", map[string]any{
		"parentTaskId":    parent.Task.TaskID,
		"parentAttemptId": dfP.AttemptID,
		"goal":            "Child running task",
		"title":           "Child C1",
	})
	if code != http.StatusCreated {
		t.Fatalf("spawn child = %d: %s", code, string(raw))
	}
	var child protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &child)
	_ = env.waitDispatchForTask(t, child.Task.TaskID, 5*time.Second)

	sendWithKey := func(idemKey string) (int, protocol.FollowupTaskResponse) {
		bodyBytes, _ := json.Marshal(map[string]any{
			"parentTaskId":    parent.Task.TaskID,
			"parentAttemptId": dfP.AttemptID,
			"childTaskId":     child.Task.TaskID,
			"message":         "Idempotent queued instruction",
			"mode":            "queue",
		})
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, env.ts.URL+"/api/runner/delegate/send", bytes.NewReader(bodyBytes))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Orbit-Machine-Id", "hub-node")
		req.Header.Set("Authorization", "Bearer "+env.runnerToken)
		req.Header.Set("Idempotency-Key", idemKey)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("post delegate send: %v", err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		var out protocol.FollowupTaskResponse
		_ = json.Unmarshal(b, &out)
		return resp.StatusCode, out
	}

	st1, r1 := sendWithKey("del_send_retry_01")
	st2, r2 := sendWithKey("del_send_retry_01")
	if st1 != http.StatusAccepted || (st2 != http.StatusOK && st2 != http.StatusAccepted) || r1.PendingInputID == "" || r1.PendingInputID != r2.PendingInputID {
		t.Fatalf("expected idempotent delegate send replay returning same pendingInputId, got (%d,%q) vs (%d,%q)", st1, r1.PendingInputID, st2, r2.PendingInputID)
	}
	queued, err := env.st.ListPendingInputs(ctx, child.Task.TaskID)
	if err != nil || len(queued) != 1 {
		t.Fatalf("expected strictly 1 queued pending input after duplicate send, got %d err=%v", len(queued), err)
	}
}
