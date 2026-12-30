package hub_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/Hebi8/hebi8-Orbit/internal/handover"
	"github.com/Hebi8/hebi8-Orbit/internal/hub"
	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

func TestBusIntegration_SidecarLifecycleAndStatus(t *testing.T) {
	t.Parallel()
	env := setupBusHubEnv(t)

	code, raw := env.doAPI(t, http.MethodGet, "/api/v1/bus/status", nil, nil)
	if code != http.StatusOK {
		t.Fatalf("GET /api/v1/bus/status = %d: %s", code, string(raw))
	}
	var stResp struct {
		Enabled    bool   `json:"enabled"`
		Managed    bool   `json:"managed"`
		Healthy    bool   `json:"healthy"`
		SocketPath string `json:"socket_path"`
		PID        int    `json:"pid"`
	}
	if err := json.Unmarshal(raw, &stResp); err != nil {
		t.Fatalf("decode status: %v", err)
	}
	if !stResp.Enabled || !stResp.Managed || !stResp.Healthy || stResp.PID <= 0 {
		t.Fatalf("unexpected bus status: %+v", stResp)
	}
	assertBusSocketPresent(t, stResp.SocketPath)

	// Shut down Hub and verify managed h8o-busd exits cleanly and cleans up its socket.
	env.maintCancel()
	env.srv.Shutdown()
	env.maintWG.Wait()

	if env.srv.BusBridge().Enabled() {
		t.Fatal("expected BusBridge to report disabled after Shutdown")
	}
	assertBusProcessExited(t, stResp.PID)
	assertBusSocketRemoved(t, stResp.SocketPath)
}

func TestBusIntegration_MidTurnUserReplyCrossSessionPiggybackAndHookCheck(t *testing.T) {
	t.Parallel()
	env := setupBusHubEnv(t)
	ctx := context.Background()

	// Create parent Task A.
	code, raw := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title: "Parent A",
		Goal:  "Coordinate work",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create task A = %d: %s", code, string(raw))
	}
	var createdA protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &createdA)
	dfA := env.waitDispatchForTask(t, createdA.Task.TaskID, 5*time.Second)

	// Spawn child Task B via delegate.
	code, raw = env.doRunnerDelegate(t, "spawn", map[string]any{
		"parentTaskId":    createdA.Task.TaskID,
		"parentAttemptId": dfA.AttemptID,
		"title":           "Child B",
		"goal":            "Inspect schema",
	})
	if code != http.StatusCreated {
		t.Fatalf("spawn child B = %d: %s", code, string(raw))
	}
	var createdB protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &createdB)
	dfB := env.waitDispatchForTask(t, createdB.Task.TaskID, 5*time.Second)

	// 1. bus_say(to="user") writes EventACPMessageBatch immediately (and is idempotent).
	code, raw = env.doRunnerDelegate(t, "bus-say", map[string]any{
		"callerTaskId":    createdA.Task.TaskID,
		"callerAttemptId": dfA.AttemptID,
		"to":              "user",
		"body":            "Step 1 complete, verifying schema",
		"idempotency_key": "step-1-update",
	})
	if code != http.StatusOK {
		t.Fatalf("bus-say to user = %d: %s", code, string(raw))
	}
	var sayUser1 map[string]any
	_ = json.Unmarshal(raw, &sayUser1)

	code, raw2 := env.doRunnerDelegate(t, "bus-say", map[string]any{
		"callerTaskId":    createdA.Task.TaskID,
		"callerAttemptId": dfA.AttemptID,
		"to":              "user",
		"body":            "Step 1 complete, verifying schema",
		"idempotency_key": "step-1-update",
	})
	if code != http.StatusOK {
		t.Fatalf("bus-say retry = %d: %s", code, string(raw2))
	}
	var sayUser2 map[string]any
	_ = json.Unmarshal(raw2, &sayUser2)
	if sayUser1["event_id"] != sayUser2["event_id"] {
		t.Fatalf("expected idempotent event_id, got %v vs %v", sayUser1["event_id"], sayUser2["event_id"])
	}

	rawEvents, err := env.st.ListAttemptRawEvents(ctx, dfA.AttemptID, 0, 50)
	if err != nil {
		t.Fatalf("ListAttemptRawEvents: %v", err)
	}
	matchedBatch := 0
	for _, ev := range rawEvents {
		if ev.Kind == protocol.EventACPMessageBatch && ev.Payload["source"] == "bus_say" {
			matchedBatch++
			if ev.Payload["text"] != "Step 1 complete, verifying schema\n\n" {
				t.Fatalf("unexpected bus_say text: %#v", ev.Payload["text"])
			}
		}
	}
	if matchedBatch != 1 {
		t.Fatalf("expected exactly 1 bus_say EventACPMessageBatch, got %d", matchedBatch)
	}

	// 2. Child B calls bus_say(to="@parent") -> delivers to Task A's busd mailbox & records EventDelegationSent on B.
	code, raw = env.doRunnerDelegate(t, "bus-say", map[string]any{
		"callerTaskId":    createdB.Task.TaskID,
		"callerAttemptId": dfB.AttemptID,
		"to":              "@parent",
		"body":            "Found mismatch in migration_04.sql",
	})
	if code != http.StatusOK {
		t.Fatalf("bus-say to @parent = %d: %s", code, string(raw))
	}

	tlB, err := env.st.GetTaskTimeline(ctx, createdB.Task.TaskID, 0, false)
	if err != nil {
		t.Fatalf("GetTaskTimeline B: %v", err)
	}
	foundDelegSent := false
	for _, ev := range tlB.Events {
		if ev.Kind == protocol.EventDelegationSent && ev.Payload["targetTaskId"] == createdA.Task.TaskID {
			foundDelegSent = true
			if ev.Payload["relation"] != "parent" {
				t.Fatalf("expected relation=parent, got %v", ev.Payload["relation"])
			}
		}
	}
	if !foundDelegSent {
		t.Fatal("expected EventDelegationSent on Child B timeline")
	}

	// 3. Cross-tool unread piggyback: Parent A calls orbit_list_children (delegate/list) -> gets unread_direct=1!
	code, raw = env.doRunnerDelegate(t, "list", map[string]any{
		"parentTaskId":    createdA.Task.TaskID,
		"parentAttemptId": dfA.AttemptID,
	})
	if code != http.StatusOK {
		t.Fatalf("delegate/list = %d: %s", code, string(raw))
	}
	var listObj map[string]any
	_ = json.Unmarshal(raw, &listObj)
	if listObj["unread_direct"] != float64(1) {
		t.Fatalf("expected unread_direct=1 piggyback on delegate/list, got: %s", string(raw))
	}
	if hint, _ := listObj["unread_hint"].(string); !strings.Contains(hint, "bus_read") {
		t.Fatalf("expected unread_hint mentioning bus_read, got: %q", hint)
	}

	// 4. bus-hook-check reminds once, then suppresses within cooldown.
	code, raw = env.doRunnerDelegate(t, "bus-hook-check", map[string]any{
		"callerTaskId":    createdA.Task.TaskID,
		"callerAttemptId": dfA.AttemptID,
	})
	if code != http.StatusOK {
		t.Fatalf("bus-hook-check = %d: %s", code, string(raw))
	}
	var hc1 struct {
		UnreadCount  int    `json:"unread_count"`
		ShouldRemind bool   `json:"should_remind"`
		Reminder     string `json:"reminder"`
	}
	_ = json.Unmarshal(raw, &hc1)
	if !hc1.ShouldRemind || hc1.UnreadCount != 1 || hc1.Reminder == "" {
		t.Fatalf("expected first hook-check to remind, got: %+v", hc1)
	}

	code, raw = env.doRunnerDelegate(t, "bus-hook-check", map[string]any{
		"callerTaskId":    createdA.Task.TaskID,
		"callerAttemptId": dfA.AttemptID,
	})
	var hc2 struct {
		ShouldRemind bool `json:"should_remind"`
	}
	_ = json.Unmarshal(raw, &hc2)
	if hc2.ShouldRemind {
		t.Fatal("expected second immediate hook-check within cooldown not to remind")
	}

	// 5. Parent A calls bus_read -> receives Child B's message and clears unread piggyback.
	code, raw = env.doRunnerDelegate(t, "bus-read", map[string]any{
		"callerTaskId":    createdA.Task.TaskID,
		"callerAttemptId": dfA.AttemptID,
	})
	if code != http.StatusOK {
		t.Fatalf("bus-read = %d: %s", code, string(raw))
	}
	var readResp struct {
		Messages []struct {
			From string `json:"from_mailbox_id"`
			Body string `json:"body"`
		} `json:"messages"`
	}
	_ = json.Unmarshal(raw, &readResp)
	if len(readResp.Messages) != 1 || readResp.Messages[0].Body != "Found mismatch in migration_04.sql" || readResp.Messages[0].From != "task:"+createdB.Task.TaskID {
		t.Fatalf("unexpected bus-read messages: %+v", readResp.Messages)
	}

	// Verify piggyback is cleared now.
	code, raw = env.doRunnerDelegate(t, "list", map[string]any{
		"parentTaskId":    createdA.Task.TaskID,
		"parentAttemptId": dfA.AttemptID,
	})
	listObj = map[string]any{}
	_ = json.Unmarshal(raw, &listObj)
	if _, has := listObj["unread_direct"]; has {
		t.Fatalf("expected unread_direct cleared after bus_read, got: %s", string(raw))
	}

	// 6. Verify Hebi8/PA session can use bus_say AND spawn hidden background children (depth 1).
	code, raw = env.doAPI(t, http.MethodGet, "/api/hebi8/main", nil, nil)
	if code != http.StatusOK {
		t.Fatalf("GET /api/hebi8/main = %d: %s", code, string(raw))
	}
	var hebiMain struct {
		Task protocol.TaskSummary `json:"task"`
	}
	_ = json.Unmarshal(raw, &hebiMain)
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+hebiMain.Task.TaskID+"/followup", protocol.FollowupTaskRequest{
		Message: "Check status",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("followup hebi8 main = %d: %s", code, string(raw))
	}
	dfPA := env.waitDispatchForTask(t, hebiMain.Task.TaskID, 5*time.Second)

	code, raw = env.doRunnerDelegate(t, "bus-say", map[string]any{
		"callerTaskId":    hebiMain.Task.TaskID,
		"callerAttemptId": dfPA.AttemptID,
		"to":              "user",
		"body":            "Hebi8 live update",
	})
	if code != http.StatusOK {
		t.Fatalf("expected PA/Hebi8 bus-say to succeed, got %d: %s", code, string(raw))
	}
	code, raw = env.doRunnerDelegate(t, "spawn", map[string]any{
		"parentTaskId":    hebiMain.Task.TaskID,
		"parentAttemptId": dfPA.AttemptID,
		"projectId":       "demo-app",
		"goal":            "Hidden background legwork for PA",
	})
	if code != http.StatusCreated {
		t.Fatalf("expected PA/Hebi8 hidden child spawn to succeed, got %d: %s", code, string(raw))
	}
	var paSpawned protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &paSpawned)
	if paSpawned.Task.ParentTaskID != hebiMain.Task.TaskID || paSpawned.Task.ProjectID != "demo-app" {
		t.Fatalf("unexpected PA child task: %+v", paSpawned.Task)
	}
	// Verify orbit_list_children(include_targets=true) returns targets for PA parent.
	code, raw = env.doRunnerDelegate(t, "list", map[string]any{
		"parentTaskId":    hebiMain.Task.TaskID,
		"parentAttemptId": dfPA.AttemptID,
		"includeTargets":  true,
	})
	if code != http.StatusOK || !strings.Contains(string(raw), `"demo-app"`) {
		t.Fatalf("expected PA delegate list(includeTargets=true) to return demo-app, got %d: %s", code, string(raw))
	}
}

func TestBusIntegration_PendingQueueDedupClosedLoop(t *testing.T) {
	t.Parallel()
	env := setupBusHubEnv(t)
	ctx := context.Background()

	// --- Subcase A: Mid-turn bus_read consumes edited queued followup and prevents duplicate Attempt 2 ---
	code, raw := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title: "Dedup A",
		Goal:  "Turn 1",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create task A = %d: %s", code, string(raw))
	}
	var createdA protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &createdA)
	dfA1 := env.waitDispatchForTask(t, createdA.Task.TaskID, 5*time.Second)

	// Queue followup while running.
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+createdA.Task.TaskID+"/followup", protocol.FollowupTaskRequest{
		Message: "original queued text",
		Mode:    protocol.FollowupModeQueue,
	}, nil)
	if code != http.StatusAccepted {
		t.Fatalf("queue followup A = %d: %s", code, string(raw))
	}
	var fRespA protocol.FollowupTaskResponse
	_ = json.Unmarshal(raw, &fRespA)
	if fRespA.PendingInput == nil {
		t.Fatal("expected PendingInput on queued followup")
	}
	inpID := fRespA.PendingInput.InputID

	// Edit queued input BEFORE agent calls bus_read.
	code, raw = env.doAPI(t, http.MethodPatch, "/api/tasks/"+createdA.Task.TaskID+"/queue/"+inpID, protocol.UpdatePendingInputRequest{
		Body: "edited queued text v2",
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("patch queue input = %d: %s", code, string(raw))
	}

	// Agent reads via bus_read mid-turn.
	code, raw = env.doRunnerDelegate(t, "bus-read", map[string]any{
		"callerTaskId":    createdA.Task.TaskID,
		"callerAttemptId": dfA1.AttemptID,
	})
	if code != http.StatusOK {
		t.Fatalf("bus-read A = %d: %s", code, string(raw))
	}
	var readA struct {
		Messages []struct {
			Body string `json:"body"`
		} `json:"messages"`
	}
	_ = json.Unmarshal(raw, &readA)
	if len(readA.Messages) != 1 || readA.Messages[0].Body != "edited queued text v2" {
		t.Fatalf("expected latest edited body from bus_read, got: %+v", readA.Messages)
	}

	// Verify pending input is marked dispatched to dfA1 in Orbit Store.
	pi, err := env.st.GetPendingInput(ctx, createdA.Task.TaskID, inpID)
	if err != nil {
		t.Fatalf("GetPendingInput: %v", err)
	}
	if pi.State != protocol.PendingInputDispatched || pi.DispatchedAttemptID != dfA1.AttemptID {
		t.Fatalf("expected input dispatched to %s, got state=%s att=%s", dfA1.AttemptID, pi.State, pi.DispatchedAttemptID)
	}

	// Finish Attempt 1 -> verify NO duplicate Attempt 2 is started!
	env.finishAttempt(t, dfA1, protocol.AttemptSucceeded)
	time.Sleep(400 * time.Millisecond)
	tlA, _ := env.st.GetTaskTimeline(ctx, createdA.Task.TaskID, 0, false)
	if len(tlA.Attempts) != 1 {
		t.Fatalf("expected exactly 1 attempt on Task A after mid-turn consumption, got %d", len(tlA.Attempts))
	}

	// --- Subcase B: Deleted queued followup is filtered out by bus_read ---
	code, raw = env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title: "Dedup B",
		Goal:  "Turn 1",
	}, nil)
	var createdB protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &createdB)
	dfB1 := env.waitDispatchForTask(t, createdB.Task.TaskID, 5*time.Second)

	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+createdB.Task.TaskID+"/followup", protocol.FollowupTaskRequest{
		Message: "withdrawn prompt",
		Mode:    protocol.FollowupModeQueue,
	}, nil)
	var fRespB protocol.FollowupTaskResponse
	_ = json.Unmarshal(raw, &fRespB)

	code, _ = env.doAPI(t, http.MethodDelete, "/api/tasks/"+createdB.Task.TaskID+"/queue/"+fRespB.PendingInput.InputID, nil, nil)
	if code != http.StatusOK {
		t.Fatalf("delete queue input = %d", code)
	}

	code, raw = env.doRunnerDelegate(t, "bus-read", map[string]any{
		"callerTaskId":    createdB.Task.TaskID,
		"callerAttemptId": dfB1.AttemptID,
	})
	if code != http.StatusOK {
		t.Fatalf("bus-read B = %d: %s", code, string(raw))
	}
	var readB struct {
		Messages []map[string]any `json:"messages"`
	}
	_ = json.Unmarshal(raw, &readB)
	if len(readB.Messages) != 0 {
		t.Fatalf("expected withdrawn pending input to be filtered out, got: %+v", readB.Messages)
	}
	env.finishAttempt(t, dfB1, protocol.AttemptSucceeded)

	// --- Subcase C: Agent does NOT call bus_read -> native queue executes Attempt 2 -> NO duplicate Attempt 3 ---
	code, raw = env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title: "Dedup C",
		Goal:  "Turn 1",
	}, nil)
	var createdC protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &createdC)
	dfC1 := env.waitDispatchForTask(t, createdC.Task.TaskID, 5*time.Second)

	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+createdC.Task.TaskID+"/followup", protocol.FollowupTaskRequest{
		Message: "native queue part 2",
		Mode:    protocol.FollowupModeQueue,
	}, nil)
	if code != http.StatusAccepted {
		t.Fatalf("queue followup C = %d: %s", code, string(raw))
	}

	// Finish Attempt 1 without calling bus_read -> native queue dispatches Attempt 2.
	env.finishAttempt(t, dfC1, protocol.AttemptSucceeded)
	dfC2 := env.waitDispatchForTask(t, createdC.Task.TaskID, 5*time.Second)
	if !strings.Contains(dfC2.Prompt, "native queue part 2") {
		t.Fatalf("expected Attempt 2 prompt to contain native queued message, got: %q", dfC2.Prompt)
	}

	// Finish Attempt 2 -> presence goes running->idle -> busd emits turn_end_unread for stale mirror ->
	// WakeClaimLoop MUST recognize pending input is already dispatched and NOT create Attempt 3!
	env.finishAttempt(t, dfC2, protocol.AttemptSucceeded)
	time.Sleep(800 * time.Millisecond)
	tlC, _ := env.st.GetTaskTimeline(ctx, createdC.Task.TaskID, 0, false)
	if len(tlC.Attempts) != 2 {
		t.Fatalf("expected strictly 2 attempts on Task C (no duplicate Attempt 3 from busd), got %d", len(tlC.Attempts))
	}
}

func TestBusIntegration_IdleAutoWakeupTimerDirectFeedRSSAndArchiveCascade(t *testing.T) {
	t.Parallel()
	env := setupBusHubEnv(t)

	// Create Task A and finish Attempt 1 so Task A is idle.
	code, raw := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title: "Idle Wake Target",
		Goal:  "Initial setup",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create task = %d: %s", code, string(raw))
	}
	var created protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &created)
	taskID := created.Task.TaskID
	df1 := env.waitDispatchForTask(t, taskID, 5*time.Second)
	env.finishAttempt(t, df1, protocol.AttemptSucceeded)

	// 1. One-shot timer wakes idle session automatically.
	code, raw = env.doAPI(t, http.MethodPost, "/api/v1/bus/schedule", map[string]any{
		"action":           "create",
		"owner_mailbox_id": taskID,
		"target_kind":      "direct",
		"target_id":        taskID,
		"rule_kind":        "once",
		"delay_sec":        1,
		"priority":         "urgent",
		"body":             "timer check build status",
	}, nil)
	if code != http.StatusCreated && code != http.StatusOK {
		t.Fatalf("schedule create = %d: %s", code, string(raw))
	}
	df2 := env.waitDispatchForTask(t, taskID, 6*time.Second)
	if !strings.Contains(df2.Prompt, "[Bus Wakeup · timer]") || !strings.Contains(df2.Prompt, "timer check build status") {
		t.Fatalf("unexpected timer wakeup prompt: %q", df2.Prompt)
	}
	env.finishAttempt(t, df2, protocol.AttemptSucceeded)

	// 2. Direct bus_say wakes idle session automatically.
	code, raw = env.doAPI(t, http.MethodPost, "/api/v1/bus/say", map[string]any{
		"to":       taskID,
		"from":     "peer-agent",
		"priority": "urgent",
		"body":     "please review hotfix #99",
	}, nil)
	if code != http.StatusCreated && code != http.StatusOK {
		t.Fatalf("bus say = %d: %s", code, string(raw))
	}
	df3 := env.waitDispatchForTask(t, taskID, 5*time.Second)
	if !strings.Contains(df3.Prompt, "[Bus Wakeup · direct_message]") || !strings.Contains(df3.Prompt, "please review hotfix #99") {
		t.Fatalf("unexpected direct wakeup prompt: %q", df3.Prompt)
	}
	env.finishAttempt(t, df3, protocol.AttemptSucceeded)

	// 3. Subscription + external ingest wakes idle session with matched feed item.
	code, raw = env.doAPI(t, http.MethodPost, "/api/v1/bus/subscribe", map[string]any{
		"action":      "subscribe",
		"mailbox_id":  taskID,
		"topic_id":    "webhook:ci",
		"topic_kind":  "webhook",
		"wake_mode":   "match",
		"wake_filter": "deploy-red",
	}, nil)
	if code != http.StatusOK && code != http.StatusCreated {
		t.Fatalf("bus subscribe = %d: %s", code, string(raw))
	}
	code, raw = env.doAPI(t, http.MethodPost, "/api/v1/bus/ingest", map[string]any{
		"topic_id":   "webhook:ci",
		"topic_kind": "webhook",
		"dedup_key":  "run-404",
		"title":      "deploy-red on main",
		"summary":    "smoke test failed with exit 1",
		"severity":   "urgent",
	}, nil)
	if code != http.StatusOK && code != http.StatusCreated {
		t.Fatalf("bus ingest = %d: %s", code, string(raw))
	}
	df4 := env.waitDispatchForTask(t, taskID, 5*time.Second)
	if !strings.Contains(df4.Prompt, "[Bus Wakeup · feed_alert]") || !strings.Contains(df4.Prompt, "deploy-red on main") {
		t.Fatalf("unexpected feed wakeup prompt: %q", df4.Prompt)
	}
	env.finishAttempt(t, df4, protocol.AttemptSucceeded)

	// 4. RSS registration + poll-now wakes idle session.
	rssSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/rss+xml")
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0"><channel><title>Release Feed</title>
<item><guid>rel-1</guid><title>Go 1.99 Security Patch</title><description>Important CVE fix</description><link>https://example.com/rel-1</link></item>
</channel></rss>`))
	}))
	defer rssSrv.Close()

	code, raw = env.doAPI(t, http.MethodPost, "/api/v1/bus/rss", map[string]any{
		"feed_url":             rssSrv.URL,
		"title":                "Release Feed",
		"poll_interval_sec":    60,
		"subscribe_mailbox_id": taskID,
		"wake_mode":            "always",
	}, nil)
	if code != http.StatusOK && code != http.StatusCreated {
		t.Fatalf("bus rss upsert = %d: %s", code, string(raw))
	}
	code, raw = env.doAPI(t, http.MethodPost, "/api/v1/bus/rss", map[string]any{
		"action": "poll_now",
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("bus rss poll-now = %d: %s", code, string(raw))
	}
	df5 := env.waitDispatchForTask(t, taskID, 5*time.Second)
	if !strings.Contains(df5.Prompt, "Go 1.99 Security Patch") {
		t.Fatalf("unexpected RSS wakeup prompt: %q", df5.Prompt)
	}
	env.finishAttempt(t, df5, protocol.AttemptSucceeded)

	// 5. Archive task -> cascade cancels schedules/subscriptions and prevents any further wakeups!
	code, raw = env.doAPI(t, http.MethodPost, "/api/v1/bus/schedule", map[string]any{
		"action":           "create",
		"owner_mailbox_id": taskID,
		"target_kind":      "direct",
		"target_id":        taskID,
		"rule_kind":        "once",
		"delay_sec":        2,
		"priority":         "urgent",
		"body":             "must never fire after archive",
	}, nil)
	if code != http.StatusCreated && code != http.StatusOK {
		t.Fatalf("schedule create before archive = %d: %s", code, string(raw))
	}

	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+taskID+"/archive", map[string]any{}, nil)
	if code != http.StatusOK {
		t.Fatalf("archive task = %d: %s", code, string(raw))
	}

	code, raw = env.doAPI(t, http.MethodGet, "/api/v1/bus/schedule?owner_mailbox_id="+taskID+"&state=active", nil, nil)
	if code != http.StatusOK {
		t.Fatalf("list schedules after archive = %d: %s", code, string(raw))
	}
	var schedList struct {
		Schedules []map[string]any `json:"schedules"`
	}
	_ = json.Unmarshal(raw, &schedList)
	if len(schedList.Schedules) != 0 {
		t.Fatalf("expected 0 active schedules after task archive cascade, got %d", len(schedList.Schedules))
	}

	select {
	case unexpected := <-env.dispatches:
		if unexpected.TaskID == taskID {
			t.Fatalf("archived task %s was unexpectedly woken: %+v", taskID, unexpected)
		}
	case <-time.After(2400 * time.Millisecond):
	}
}

func TestBusIntegration_WakeFailureNackPreservesItemsAndFeedCursor(t *testing.T) {
	t.Parallel()
	env := setupBusHubEnv(t)
	ctx := context.Background()

	// Create task and finish Attempt 1 in needs_verification state so followups fail with 409!
	code, raw := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title: "Nack Preserve Target",
		Goal:  "Initial run",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create task = %d: %s", code, string(raw))
	}
	var created protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &created)
	taskID := created.Task.TaskID
	df1 := env.waitDispatchForTask(t, taskID, 5*time.Second)
	env.finishAttempt(t, df1, protocol.AttemptNeedsVerification)

	// Subscribe to topic and ingest urgent feed alert + urgent direct message while task is blocked by needs_verification.
	code, raw = env.doAPI(t, http.MethodPost, "/api/v1/bus/subscribe", map[string]any{
		"action":     "subscribe",
		"mailbox_id": taskID,
		"topic_id":   "webhook:nack-test",
		"topic_kind": "webhook",
		"wake_mode":  "always",
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("subscribe = %d: %s", code, string(raw))
	}
	code, raw = env.doAPI(t, http.MethodPost, "/api/v1/bus/say", map[string]any{
		"to":       taskID,
		"from":     "peer-a",
		"priority": "urgent",
		"body":     "must survive nack",
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("say = %d: %s", code, string(raw))
	}
	var sayNackResp struct {
		WakeTicketID string `json:"wake_ticket_id"`
	}
	_ = json.Unmarshal(raw, &sayNackResp)
	code, raw = env.doAPI(t, http.MethodPost, "/api/v1/bus/ingest", map[string]any{
		"topic_id":  "webhook:nack-test",
		"dedup_key": "feed-1",
		"title":     "critical-alert-1",
		"severity":  "urgent",
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("ingest = %d: %s", code, string(raw))
	}

	// Wait for WakeClaimLoop to attempt and Nack due to needs_verification.
	time.Sleep(600 * time.Millisecond)

	// Verify NO attempt 2 started, direct message is STILL unread, and feed cursor is STILL 0!
	tl, _ := env.st.GetTaskTimeline(ctx, taskID, 0, false)
	if len(tl.Attempts) != 1 {
		t.Fatalf("expected 1 attempt while blocked by needs_verification, got %d", len(tl.Attempts))
	}
	peekResp, err := env.srv.BusBridge().PeekUnreadMessages(ctx, "task:"+taskID, 20)
	if err != nil {
		t.Fatalf("PeekUnreadMessages: %v", err)
	}
	if len(peekResp.Messages) != 1 || peekResp.Messages[0].Body != "must survive nack" {
		t.Fatalf("expected direct message to remain UNREAD after Nack, got %+v", peekResp.Messages)
	}
	code, raw = env.doAPI(t, http.MethodPost, "/api/v1/bus/news", map[string]any{
		"mailbox_id": taskID,
		"topic_id":   "webhook:nack-test",
		"peek":       true,
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("bus news peek = %d: %s", code, string(raw))
	}
	var newsBefore struct {
		Items []struct {
			Title string `json:"title"`
		} `json:"items"`
	}
	_ = json.Unmarshal(raw, &newsBefore)
	if len(newsBefore.Items) != 1 || newsBefore.Items[0].Title != "critical-alert-1" {
		t.Fatalf("expected feed item still unconsumed after Nack, got %+v", newsBefore.Items)
	}

	// Clear needs_verification barrier by running a verified human followup & completing it.
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+taskID+"/followup", protocol.FollowupTaskRequest{
		Message:           "verified ok",
		VerifiedSite:      true,
		VerifiedAttemptID: df1.AttemptID,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("verified followup = %d: %s", code, string(raw))
	}
	df2 := env.waitDispatchForTask(t, taskID, 5*time.Second)
	env.finishAttempt(t, df2, protocol.AttemptSucceeded)

	// Now WakeClaimLoop MUST recover and deliver the previously Nacked direct message without data loss!
	df3 := env.waitDispatchForTask(t, taskID, 12*time.Second)
	if !strings.Contains(df3.Prompt, "must survive nack") {
		t.Fatalf("expected recovered wakeup prompt to contain 'must survive nack', got: %q", df3.Prompt)
	}
	env.finishAttempt(t, df3, protocol.AttemptSucceeded)

	// Verify crash-recovery idempotency receipt was durably stored in Orbit Store for the delivered wake ticket.
	if sayNackResp.WakeTicketID != "" {
		hasReceipt, err := env.st.HasBusWakeReceipt(ctx, sayNackResp.WakeTicketID)
		if err != nil || !hasReceipt {
			t.Fatalf("expected durable bus_wake receipt for ticket %s, got has=%v err=%v", sayNackResp.WakeTicketID, hasReceipt, err)
		}
		// Re-submitting with the exact same busWakeTicketId MUST be a clean no-op (zero duplicate Attempt)!
		subRes, err := env.st.SubmitFollowupAtomic(ctx, store.SubmitFollowupParams{
			TaskID:      taskID,
			Body:        "duplicate replay after crash",
			Mode:        protocol.FollowupModeQueue,
			MachineID:   "hub-node",
			Adapter:     protocol.AdapterAgy,
			TriggerKind: protocol.TriggerFollowup,
			ActorKind:   protocol.ActorSystem,
			ActorID:     "bus:direct_message",
			PayloadExtra: map[string]any{
				"busWakeTicketId": sayNackResp.WakeTicketID,
			},
		})
		if err != nil {
			t.Fatalf("idempotent SubmitFollowupAtomic replay failed: %v", err)
		}
		if !subRes.BusWakeAlreadyDelivered || subRes.Attempt != nil || subRes.PendingInput != nil {
			t.Fatalf("expected BusWakeAlreadyDelivered no-op on replay, got %+v", subRes)
		}
	}
}

func TestBusIntegration_WakePrecision35MsgsAndEarlyReadTimer(t *testing.T) {
	t.Parallel()
	env := setupBusHubEnv(t)
	ctx := context.Background()

	// Create Task A (starts running on Attempt 1).
	code, raw := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title: "Precision 35 Msgs",
		Goal:  "Turn 1",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create task = %d: %s", code, string(raw))
	}
	var created protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &created)
	taskID := created.Task.TaskID
	df1 := env.waitDispatchForTask(t, taskID, 5*time.Second)

	// While Attempt 1 is running, send 35 direct messages to taskID (no premature wake while running).
	for i := 1; i <= 35; i++ {
		code, raw = env.doAPI(t, http.MethodPost, "/api/v1/bus/say", map[string]any{
			"to":   taskID,
			"from": "peer",
			"body": fmt.Sprintf("bulk-item-%02d", i),
		}, nil)
		if code != http.StatusOK {
			t.Fatalf("say %d = %d: %s", i, code, string(raw))
		}
	}

	// Finish Attempt 1 -> busd creates ONE turn_end_unread ticket referencing ALL 35 msg_ids!
	// WakeClaimLoop uses /v1/wake/inspect -> prompt MUST contain item #31 and #35!
	env.finishAttempt(t, df1, protocol.AttemptSucceeded)
	df2 := env.waitDispatchForTask(t, taskID, 6*time.Second)
	if !strings.Contains(df2.Prompt, "bulk-item-01") || !strings.Contains(df2.Prompt, "bulk-item-31") || !strings.Contains(df2.Prompt, "bulk-item-35") {
		t.Fatalf("expected wakeup prompt to include item #1, #31 and #35 without truncation, got len=%d", len(df2.Prompt))
	}

	// While Attempt 2 is STILL running, create a 1s direct timer to taskID, let it fire,
	// have active Attempt 2 read it early via bus_read, then finish Attempt 2 -> MUST NOT double-wake!
	code, raw = env.doAPI(t, http.MethodPost, "/api/v1/bus/schedule", map[string]any{
		"action":           "create",
		"owner_mailbox_id": taskID,
		"target_kind":      "direct",
		"target_id":        taskID,
		"rule_kind":        "once",
		"delay_sec":        1,
		"priority":         "urgent",
		"body":             "early-read timer ping",
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("schedule create = %d: %s", code, string(raw))
	}

	// Poll bus-read until Attempt 2 reads the fired timer message mid-turn.
	deadline := time.Now().Add(5 * time.Second)
	readTimer := false
	for time.Now().Before(deadline) {
		code, raw = env.doRunnerDelegate(t, "bus-read", map[string]any{
			"callerTaskId":    taskID,
			"callerAttemptId": df2.AttemptID,
		})
		if code == http.StatusOK && strings.Contains(string(raw), "early-read timer ping") {
			readTimer = true
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !readTimer {
		t.Fatal("expected active Attempt 2 to read fired timer message mid-turn")
	}

	env.finishAttempt(t, df2, protocol.AttemptSucceeded)
	time.Sleep(600 * time.Millisecond)

	tl, _ := env.st.GetTaskTimeline(ctx, taskID, 0, false)
	if len(tl.Attempts) != 2 {
		t.Fatalf("expected strictly 2 attempts (no duplicate wakeup for early-read timer), got %d", len(tl.Attempts))
	}

	// Verify 8000-rune wake budget overflow does NOT strand delegation_batched receipts:
	// fill Hebi8's mailbox with normal messages that saturate one 8000-rune wake prompt,
	// plus a trailing delegation_batched receipt (no_wake=true) that overflows past the budget.
	code, raw = env.doAPI(t, http.MethodGet, "/api/hebi8/main", nil, nil)
	if code != http.StatusOK {
		t.Fatalf("GET /api/hebi8/main = %d: %s", code, string(raw))
	}
	var hebiMain struct {
		Task protocol.TaskSummary `json:"task"`
	}
	_ = json.Unmarshal(raw, &hebiMain)
	hebiID := hebiMain.Task.TaskID
	thr := 3
	if c, b := env.doAPI(t, http.MethodPatch, "/api/settings/companion", protocol.UpdateCompanionSettingsRequest{WakeBatchThreshold: &thr}, nil); c != http.StatusOK {
		t.Fatalf("patch companion settings = %d: %s", c, string(b))
	}
	if c, b := env.doAPI(t, http.MethodPost, "/api/tasks/"+hebiID+"/followup", protocol.FollowupTaskRequest{Message: "hebi8 busy"}, nil); c != http.StatusCreated {
		t.Fatalf("hebi8 followup = %d: %s", c, string(b))
	}
	dfHebi1 := env.waitDispatchForTask(t, hebiID, 5*time.Second)
	spawnWatched := func(title string) (string, protocol.AttemptDispatchFrame) {
		c, b := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{Title: title, Goal: title, DelegatedByTaskID: hebiID, NotifyUpstream: true}, nil)
		if c != http.StatusCreated {
			t.Fatalf("create watched %s = %d: %s", title, c, string(b))
		}
		var r protocol.CreateTaskResponse
		_ = json.Unmarshal(b, &r)
		return r.Task.TaskID, env.waitDispatchForTask(t, r.Task.TaskID, 5*time.Second)
	}
	_, dfW1 := spawnWatched("Overflow Batch W1")
	w2ID, dfW2 := spawnWatched("Overflow Batch W2")
	padBody := strings.Repeat("高密度摘要内容测试。", 170)
	for i := 1; i <= 36; i++ {
		if c, b := env.doAPI(t, http.MethodPost, "/api/v1/bus/say", map[string]any{"to": hebiID, "from": "peer", "body": fmt.Sprintf("fill-%02d %s", i, padBody)}, nil); c != http.StatusOK {
			t.Fatalf("fill say %d = %d: %s", i, c, string(b))
		}
	}
	finishChildWithSummary(t, env, dfW1, "OVERFLOW_BATCHED_SENTINEL_W1", protocol.AttemptSucceeded)
	w1Buffered := false
	for dl := time.Now().Add(5 * time.Second); !w1Buffered && time.Now().Before(dl); {
		if peek, err := env.srv.BusBridge().PeekUnreadMessages(ctx, "task:"+hebiID, 100); err == nil {
			for _, m := range peek.Messages {
				if strings.Contains(string(m.Meta), `"delegation_batched":true`) {
					w1Buffered = true
					break
				}
			}
		}
		if !w1Buffered {
			time.Sleep(20 * time.Millisecond)
		}
	}
	if !w1Buffered {
		t.Fatal("expected W1 delegation_batched receipt in Hebi8 mailbox")
	}
	env.finishAttempt(t, dfW2, protocol.AttemptCancelled)
	if c, b := env.doAPI(t, http.MethodPost, "/api/tasks/"+w2ID+"/archive", nil, nil); c != http.StatusOK {
		t.Fatalf("archive W2 = %d: %s", c, string(b))
	}
	env.finishAttempt(t, dfHebi1, protocol.AttemptSucceeded)
	sawW1 := false
	for round := 0; round < 4 && !sawW1; round++ {
		dfNext := env.waitDispatchForTask(t, hebiID, 8*time.Second)
		if strings.Contains(dfNext.Prompt, "Overflow Batch W1") || strings.Contains(dfNext.Prompt, "OVERFLOW_BATCHED_SENTINEL_W1") {
			sawW1 = true
		}
		env.finishAttempt(t, dfNext, protocol.AttemptSucceeded)
	}
	if !sawW1 {
		t.Fatal("expected overflowed delegation_batched receipt W1 to be flushed and delivered to Hebi8")
	}
}

func TestBusIntegration_SteerGuardsCancellingAttemptBusReadAndHook(t *testing.T) {
	t.Parallel()
	env := setupBusHubEnv(t)
	ctx := context.Background()

	code, raw := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title: "Steer Guard Task",
		Goal:  "Turn 1",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create task = %d: %s", code, string(raw))
	}
	var created protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &created)
	taskID := created.Task.TaskID
	df1 := env.waitDispatchForTask(t, taskID, 5*time.Second)

	// 1. User queues a followup while Attempt 1 is running (mirrored to busd).
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+taskID+"/followup", protocol.FollowupTaskRequest{
		Message: "redirect to plan B",
		Mode:    protocol.FollowupModeQueue,
	}, nil)
	if code != http.StatusAccepted {
		t.Fatalf("queue followup = %d: %s", code, string(raw))
	}
	var fResp protocol.FollowupTaskResponse
	_ = json.Unmarshal(raw, &fResp)
	inpID := fResp.PendingInput.InputID

	// 2. User Steers that queued input (sets attempts.cancel_requested=1 and steer_input_id=inpID).
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+taskID+"/queue/"+inpID+"/steer", map[string]any{}, nil)
	if code != http.StatusOK {
		t.Fatalf("steer queue input = %d: %s", code, string(raw))
	}

	// 3. Before Attempt 1 exits, Attempt 1 calls bus-hook-check and bus-read -> MUST NOT see or consume inpID!
	code, raw = env.doRunnerDelegate(t, "bus-hook-check", map[string]any{
		"callerTaskId":    taskID,
		"callerAttemptId": df1.AttemptID,
	})
	if code != http.StatusOK {
		t.Fatalf("bus-hook-check = %d: %s", code, string(raw))
	}
	var hc struct {
		ShouldRemind bool `json:"should_remind"`
		UnreadCount  int  `json:"unread_count"`
	}
	_ = json.Unmarshal(raw, &hc)
	if hc.ShouldRemind || hc.UnreadCount != 0 {
		t.Fatalf("cancelling attempt must not be reminded of steered input, got %+v", hc)
	}

	code, raw = env.doRunnerDelegate(t, "bus-read", map[string]any{
		"callerTaskId":    taskID,
		"callerAttemptId": df1.AttemptID,
	})
	if code != http.StatusOK {
		t.Fatalf("bus-read = %d: %s", code, string(raw))
	}
	var readResp struct {
		Messages []map[string]any `json:"messages"`
	}
	_ = json.Unmarshal(raw, &readResp)
	if len(readResp.Messages) != 0 {
		t.Fatalf("cancelling attempt must NOT receive steered input via bus_read, got %+v", readResp.Messages)
	}

	// Verify inpID is STILL queued in Orbit Store (not stolen!).
	pi, err := env.st.GetPendingInput(ctx, taskID, inpID)
	if err != nil {
		t.Fatalf("GetPendingInput: %v", err)
	}
	if pi.State != protocol.PendingInputQueued {
		t.Fatalf("expected steered input to remain queued for Attempt 2, got state=%s", pi.State)
	}

	// 4. Attempt 1 finishes cancelled -> native steer drain MUST dispatch Attempt 2 with "redirect to plan B"!
	env.finishAttempt(t, df1, protocol.AttemptCancelled)
	df2 := env.waitDispatchForTask(t, taskID, 5*time.Second)
	if !strings.Contains(df2.Prompt, "redirect to plan B") {
		t.Fatalf("expected Attempt 2 prompt to contain steered input, got %q", df2.Prompt)
	}
	env.finishAttempt(t, df2, protocol.AttemptSucceeded)
}

func TestBusIntegration_PresenceSyncIdleAndReconcileHello(t *testing.T) {
	t.Parallel()
	env := setupBusHubEnv(t)
	ctx := context.Background()

	// --- Subcase A: Normal attempt finishes with EMPTY queue -> mailbox must transition back to idle! ---
	code, raw := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title: "Empty Queue Presence",
		Goal:  "Turn 1",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create task A = %d: %s", code, string(raw))
	}
	var createdA protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &createdA)
	taskA := createdA.Task.TaskID
	dfA1 := env.waitDispatchForTask(t, taskA, 5*time.Second)
	env.finishAttempt(t, dfA1, protocol.AttemptSucceeded)

	code, raw = env.doAPI(t, http.MethodPost, "/api/v1/bus/say", map[string]any{
		"to":       taskA,
		"from":     "peer-after-idle",
		"priority": "urgent",
		"body":     "wake after empty-queue turn",
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("bus say after idle = %d: %s", code, string(raw))
	}
	dfAfterIdle := env.waitDispatchForTask(t, taskA, 6*time.Second)
	env.finishAttempt(t, dfAfterIdle, protocol.AttemptSucceeded)

	// --- Subcase B: ReconcileRunnerHello terminates orphaned active Attempt -> mailbox must transition to idle! ---
	code, raw = env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title: "Reconcile Presence",
		Goal:  "Will crash on runner restart",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create task B = %d: %s", code, string(raw))
	}
	var createdB protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &createdB)
	taskB := createdB.Task.TaskID
	_ = env.waitDispatchForTask(t, taskB, 5*time.Second)

	// Simulate runner process crash & reconnect with a BRAND-NEW runnerInstanceId ("run_bus_restarted_2").
	_ = env.runnerConn.Close(websocket.StatusNormalClosure, "simulating crash")
	wsURL := "ws" + strings.TrimPrefix(env.ts.URL, "http") + "/ws/runner"
	conn2, dispatches2 := dialTestRunnerWSCaptureDispatches(t, ctx, wsURL, "hub-node", "run_bus_restarted_2", env.runnerToken)
	env.runnerConn = conn2
	env.dispatches = dispatches2
	t.Cleanup(func() { _ = conn2.Close(websocket.StatusNormalClosure, "done") })

	// Wait until Task B's active attempt is cleared by ReconcileRunnerHello.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		tk, err := env.st.GetTask(ctx, taskB)
		if err == nil && tk.ActiveAttemptID == "" {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}

	// Send urgent direct message -> MUST wake Task B immediately (proving mailbox is NOT stuck in running!).
	code, raw = env.doAPI(t, http.MethodPost, "/api/v1/bus/say", map[string]any{
		"to":       taskB,
		"from":     "monitor",
		"priority": "urgent",
		"body":     "wake after runner reconnect",
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("bus say after reconcile = %d: %s", code, string(raw))
	}
	dfB2 := env.waitDispatchForTask(t, taskB, 6*time.Second)
	if !strings.Contains(dfB2.Prompt, "wake after runner reconnect") {
		t.Fatalf("unexpected prompt after reconcile wakeup: %q", dfB2.Prompt)
	}
	env.finishAttempt(t, dfB2, protocol.AttemptSucceeded)
}

func TestBusIntegration_ParentTreeArchiveUnarchiveDeleteCascadesChildBus(t *testing.T) {
	t.Parallel()
	env := setupBusHubEnv(t)

	// Create parent A and spawn child B.
	code, raw := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title: "Tree Parent",
		Goal:  "Spawn child",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create parent = %d: %s", code, string(raw))
	}
	var parentResp protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &parentResp)
	parentID := parentResp.Task.TaskID
	dfP := env.waitDispatchForTask(t, parentID, 5*time.Second)

	code, raw = env.doRunnerDelegate(t, "spawn", map[string]any{
		"parentTaskId":    parentID,
		"parentAttemptId": dfP.AttemptID,
		"title":           "Tree Child",
		"goal":            "Register timer & sub",
		"notifyParent":    false,
	})
	if code != http.StatusCreated {
		t.Fatalf("spawn child = %d: %s", code, string(raw))
	}
	var childResp protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &childResp)
	childID := childResp.Task.TaskID
	dfC := env.waitDispatchForTask(t, childID, 5*time.Second)

	// Child registers a schedule and subscription.
	code, raw = env.doRunnerDelegate(t, "bus-schedule", map[string]any{
		"callerTaskId":    childID,
		"callerAttemptId": dfC.AttemptID,
		"action":          "create",
		"rule_kind":       "once",
		"delay_sec":       60,
		"body":            "child timer 1",
	})
	if code != http.StatusOK {
		t.Fatalf("child bus-schedule = %d: %s", code, string(raw))
	}
	code, raw = env.doRunnerDelegate(t, "bus-subscribe", map[string]any{
		"callerTaskId":    childID,
		"callerAttemptId": dfC.AttemptID,
		"action":          "subscribe",
		"topic_id":        "webhook:child-tree",
		"wake_mode":       "always",
	})
	if code != http.StatusOK {
		t.Fatalf("child bus-subscribe = %d: %s", code, string(raw))
	}

	// Finish both attempts so parent tree can be archived.
	env.finishAttempt(t, dfC, protocol.AttemptSucceeded)
	env.finishAttempt(t, dfP, protocol.AttemptSucceeded)

	// 1. Archive PARENT -> child's schedule & subscription MUST cascade-cancel in busd!
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+parentID+"/archive", map[string]any{}, nil)
	if code != http.StatusOK {
		t.Fatalf("archive parent = %d: %s", code, string(raw))
	}
	code, raw = env.doAPI(t, http.MethodGet, "/api/v1/bus/schedule?owner_mailbox_id="+childID+"&state=active", nil, nil)
	if code != http.StatusOK {
		t.Fatalf("list child schedules after archive = %d: %s", code, string(raw))
	}
	var schedList struct {
		Schedules []map[string]any `json:"schedules"`
	}
	_ = json.Unmarshal(raw, &schedList)
	if len(schedList.Schedules) != 0 {
		t.Fatalf("expected 0 active child schedules after parent archive, got %d", len(schedList.Schedules))
	}
	code, raw = env.doAPI(t, http.MethodPost, "/api/v1/bus/subscribe", map[string]any{
		"action":     "list",
		"mailbox_id": childID,
	}, nil)
	var subList struct {
		Subscriptions []map[string]any `json:"subscriptions"`
	}
	_ = json.Unmarshal(raw, &subList)
	if len(subList.Subscriptions) != 0 {
		t.Fatalf("expected 0 active child subscriptions after parent archive, got %d", len(subList.Subscriptions))
	}

	// 2. Unarchive PARENT -> child mailbox restored to active, can create a new schedule.
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+parentID+"/unarchive", map[string]any{}, nil)
	if code != http.StatusOK {
		t.Fatalf("unarchive parent = %d: %s", code, string(raw))
	}
	code, raw = env.doAPI(t, http.MethodPost, "/api/v1/bus/schedule", map[string]any{
		"action":           "create",
		"owner_mailbox_id": childID,
		"target_kind":      "direct",
		"target_id":        childID,
		"rule_kind":        "once",
		"delay_sec":        60,
		"body":             "child timer 2",
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("re-create child schedule after parent unarchive = %d: %s", code, string(raw))
	}

	// 3. Permanently DELETE PARENT -> child's new schedule MUST cascade-cancel in busd!
	code, raw = env.doAPI(t, http.MethodDelete, "/api/tasks/"+parentID, nil, nil)
	if code != http.StatusOK {
		t.Fatalf("delete parent = %d: %s", code, string(raw))
	}
	code, raw = env.doAPI(t, http.MethodGet, "/api/v1/bus/schedule?owner_mailbox_id="+childID+"&state=active", nil, nil)
	schedList.Schedules = nil
	_ = json.Unmarshal(raw, &schedList)
	if len(schedList.Schedules) != 0 {
		t.Fatalf("expected 0 active child schedules after parent delete, got %d", len(schedList.Schedules))
	}
}

func TestBusIntegration_HandoverSnapshotAndFenceRollbackRecovery(t *testing.T) {
	t.Parallel()
	env := setupBusHubEnv(t)
	ctx := context.Background()

	// Create Task A and let Attempt 1 finish so Task A is idle.
	code, raw := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title: "Handover & Fence Task",
		Goal:  "Initial",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create task = %d: %s", code, string(raw))
	}
	var created protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &created)
	taskID := created.Task.TaskID
	df1 := env.waitDispatchForTask(t, taskID, 5*time.Second)
	env.finishAttempt(t, df1, protocol.AttemptSucceeded)

	// --- Part 1 (P1-7): Fence Hub, wait >400ms, unfence -> WakeClaimLoop MUST resume automatically! ---
	env.srv.SetFencedForTest(true)
	time.Sleep(450 * time.Millisecond)

	// Confirm fenced Hub rejects REST write while busd stays healthy, and WakeClaimLoop stays alive paused.
	fencedCode, _ := env.doAPI(t, http.MethodPost, "/api/v1/bus/say", map[string]any{
		"to":   taskID,
		"from": "during-fence",
		"body": "should be rejected while fenced",
	}, nil)
	if fencedCode != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 while fenced, got %d", fencedCode)
	}
	if _, err := env.srv.BusBridge().Healthz(ctx); err != nil {
		t.Fatalf("busd healthz while fenced: %v", err)
	}

	// Simulate handover rollback (unfence) -> WakeClaimLoop MUST resume without restart!
	env.srv.SetFencedForTest(false)

	code, raw = env.doAPI(t, http.MethodPost, "/api/v1/bus/say", map[string]any{
		"to":       taskID,
		"from":     "post-rollback-sender",
		"priority": "urgent",
		"body":     "wake after handover fence rollback",
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("bus say after unfence = %d: %s", code, string(raw))
	}
	df2 := env.waitDispatchForTask(t, taskID, 6*time.Second)
	if !strings.Contains(df2.Prompt, "wake after handover fence rollback") {
		t.Fatalf("expected WakeClaimLoop to resume after fence rollback, got %q", df2.Prompt)
	}
	env.finishAttempt(t, df2, protocol.AttemptSucceeded)

	// --- Part 2 (P1-6): Snapshot busd into handover.Bundle, Extract into target dir, boot Target Hub -> state preserved! ---
	code, raw = env.doAPI(t, http.MethodPost, "/api/v1/bus/schedule", map[string]any{
		"action":           "create",
		"owner_mailbox_id": taskID,
		"target_kind":      "direct",
		"target_id":        taskID,
		"rule_kind":        "once",
		"delay_sec":        300,
		"body":             "survives primary handover",
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("schedule create before handover = %d: %s", code, string(raw))
	}
	code, raw = env.doAPI(t, http.MethodPost, "/api/v1/bus/subscribe", map[string]any{
		"action":      "subscribe",
		"mailbox_id":  taskID,
		"topic_id":    "webhook:handover-topic",
		"topic_kind":  "webhook",
		"wake_mode":   "match",
		"wake_filter": "alert",
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("subscribe before handover = %d: %s", code, string(raw))
	}

	// Also verify busd handover fence + streaming SnapshotTo works cleanly end-to-end!
	if err := env.srv.BusBridge().SetFence(ctx, true); err != nil {
		t.Fatalf("BusBridge.SetFence(true): %v", err)
	}
	fencedSayCode, _ := env.doAPI(t, http.MethodPost, "/api/v1/bus/say", map[string]any{
		"to":   taskID,
		"from": "blocked-by-busd-fence",
		"body": "must fail 503 while busd fenced",
	}, nil)
	if fencedSayCode != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 when busd fenced, got %d", fencedSayCode)
	}

	bundleTmp := shortTestDir(t, "h8obnd*")
	busSnapPath := filepath.Join(bundleTmp, "bus.db")
	okSnap, err := env.srv.BusBridge().SnapshotTo(ctx, busSnapPath)
	if err != nil || !okSnap {
		t.Fatalf("BusBridge.SnapshotTo while fenced failed: ok=%v err=%v", okSnap, err)
	}
	if err := env.srv.BusBridge().SetFence(ctx, false); err != nil {
		t.Fatalf("BusBridge.SetFence(false): %v", err)
	}
	writer, err := env.st.WriteDB().Conn(ctx)
	if err != nil {
		t.Fatalf("WriteDB.Conn: %v", err)
	}
	srcCfg := protocol.DefaultHubConfig()
	srcCfg.DataDir = env.dataDir
	srcCfg.ConfigDir = filepath.Join(filepath.Dir(env.dataDir), "cfg")
	bundleFile, digest, err := handover.Bundle(ctx, writer, srcCfg, bundleTmp, busSnapPath)
	_ = writer.Close()
	if err != nil {
		t.Fatalf("handover.Bundle: %v", err)
	}

	targetGenDir := shortTestDir(t, "h8otgt*")
	if err := handover.Extract(bundleFile, targetGenDir, digest); err != nil {
		t.Fatalf("handover.Extract: %v", err)
	}
	targetBusDB := filepath.Join(targetGenDir, "data", "busd", "bus.db")
	if fi, err := os.Stat(targetBusDB); err != nil || fi.Size() == 0 {
		t.Fatalf("expected extracted data/busd/bus.db at %s, err=%v", targetBusDB, err)
	}

	// Boot Target Hub on extracted generation dataDir and verify preserved schedule & subscription!
	targetSt, err := store.Open(ctx, filepath.Join(targetGenDir, "data", "orbit.sqlite"))
	if err != nil {
		t.Fatalf("open target store: %v", err)
	}
	t.Cleanup(func() { _ = targetSt.Close() })

	targetCfg := protocol.DefaultHubConfig()
	targetCfg.ListenAddr = "127.0.0.1:0"
	targetCfg.DataDir = filepath.Join(targetGenDir, "data")
	targetCfg.ConfigDir = filepath.Join(targetGenDir, "config")
	targetCfg.DevOpen = true

	busBin := buildRealBusdBinary(t)
	targetSrv, err := hub.NewServer(ctx, hub.ServerOptions{
		HubConfig:           targetCfg,
		Store:               targetSt,
		RyugiRunner:         &fakeRyugiRunner{},
		BusBin:              busBin,
		MaintenanceInterval: 200 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("new target server: %v", err)
	}
	targetTS := httptest.NewServer(targetSrv.Handler())
	t.Cleanup(targetTS.Close)

	tCtx, tCancel := context.WithCancel(context.Background())
	var tWG sync.WaitGroup
	targetSrv.StartMaintenance(tCtx, &tWG)
	t.Cleanup(func() {
		tCancel()
		targetSrv.Shutdown()
		tWG.Wait()
	})

	req, _ := http.NewRequest(http.MethodGet, targetTS.URL+"/api/v1/bus/schedule?owner_mailbox_id="+taskID+"&state=active", nil)
	req.Header.Set("X-Orbit-Request", "1")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("query target schedules: %v", err)
	}
	bodyBytes, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(bodyBytes), "survives primary handover") {
		t.Fatalf("expected target Hub busd to preserve schedule after handover, got %d: %s", resp.StatusCode, string(bodyBytes))
	}
}

func TestBusIntegration_HookPreviewTracksEditsAndSuppressesWithdrawnMirrors(t *testing.T) {
	t.Parallel()
	env := setupBusHubEnv(t)

	code, raw := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title: "Hook Preview Task",
		Goal:  "Running turn",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create task = %d: %s", code, string(raw))
	}
	var created protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &created)
	taskID := created.Task.TaskID
	df1 := env.waitDispatchForTask(t, taskID, 5*time.Second)

	// 1. Queue followup with old draft -> edit it -> hook-check MUST show latest body, NEVER stale draft!
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+taskID+"/followup", protocol.FollowupTaskRequest{
		Message: "stale-old-draft-never-leak",
		Mode:    protocol.FollowupModeQueue,
	}, nil)
	if code != http.StatusAccepted {
		t.Fatalf("queue followup = %d: %s", code, string(raw))
	}
	var fResp protocol.FollowupTaskResponse
	_ = json.Unmarshal(raw, &fResp)
	inpID := fResp.PendingInput.InputID

	code, raw = env.doAPI(t, http.MethodPatch, "/api/tasks/"+taskID+"/queue/"+inpID, protocol.UpdatePendingInputRequest{
		Body: "revised-live-instruction-v2",
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("patch queue = %d: %s", code, string(raw))
	}

	code, raw = env.doRunnerDelegate(t, "bus-hook-check", map[string]any{
		"callerTaskId":    taskID,
		"callerAttemptId": df1.AttemptID,
	})
	if code != http.StatusOK {
		t.Fatalf("bus-hook-check after edit = %d: %s", code, string(raw))
	}
	if strings.Contains(string(raw), "stale-old-draft-never-leak") || !strings.Contains(string(raw), "revised-live-instruction-v2") {
		t.Fatalf("expected hook reminder to contain live edited body only, got: %s", string(raw))
	}

	// 2. Withdraw/delete the queued item -> hook-check MUST return should_remind=false, unread_count=0,
	//    and cross-tool piggyback (delegate/list) MUST NOT advertise unread_direct!
	code, _ = env.doAPI(t, http.MethodDelete, "/api/tasks/"+taskID+"/queue/"+inpID, nil, nil)
	if code != http.StatusOK {
		t.Fatalf("delete queue = %d", code)
	}

	code, raw = env.doRunnerDelegate(t, "bus-hook-check", map[string]any{
		"callerTaskId":    taskID,
		"callerAttemptId": df1.AttemptID,
	})
	if code != http.StatusOK {
		t.Fatalf("bus-hook-check after delete = %d: %s", code, string(raw))
	}
	var hc struct {
		ShouldRemind bool   `json:"should_remind"`
		UnreadCount  int    `json:"unread_count"`
		Reminder     string `json:"reminder"`
	}
	_ = json.Unmarshal(raw, &hc)
	if hc.ShouldRemind || hc.UnreadCount != 0 || hc.Reminder != "" {
		t.Fatalf("expected silent hook-check after withdrawal, got %+v", hc)
	}

	code, raw = env.doRunnerDelegate(t, "list", map[string]any{
		"parentTaskId":    taskID,
		"parentAttemptId": df1.AttemptID,
	})
	if code != http.StatusOK {
		t.Fatalf("delegate/list = %d: %s", code, string(raw))
	}
	var listObj map[string]any
	_ = json.Unmarshal(raw, &listObj)
	if _, has := listObj["unread_direct"]; has {
		t.Fatalf("expected NO unread_direct piggyback after queue withdrawal, got: %s", string(raw))
	}
	env.finishAttempt(t, df1, protocol.AttemptSucceeded)
}

func TestBusIntegration_CrashRestartReplacesLingeringBusdByInstanceID(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("unix socket crash-restart test")
	}

	busBin := buildRealBusdBinary(t)
	tmp := shortTestDir(t, "h8ocrash*")
	dataDir := filepath.Join(tmp, "d")
	busDir := filepath.Join(dataDir, "busd")
	if err := os.MkdirAll(busDir, 0o700); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(busDir, "bus.db")
	sockPath := filepath.Join(busDir, "busd.sock")
	pidFile := filepath.Join(busDir, "busd.pid")

	// Start a lingering "old" h8o-busd bound to the exact same socket with a stale instance_id.
	oldCmd := exec.Command(busBin, "up", "--db", dbPath, "--socket", sockPath, "--instance-id", "stale-crashed-hub-inst")
	if err := oldCmd.Start(); err != nil {
		t.Fatalf("start lingering old busd: %v", err)
	}
	oldPID := oldCmd.Process.Pid
	oldDone := make(chan struct{})
	go func() {
		_ = oldCmd.Wait()
		close(oldDone)
	}()
	t.Cleanup(func() {
		select {
		case <-oldDone:
		default:
			_ = oldCmd.Process.Kill()
			<-oldDone
		}
	})
	_ = os.WriteFile(pidFile, []byte(strconv.Itoa(oldPID)+"\n"), 0o600)

	// Wait until old busd socket is live.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(sockPath); err == nil {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}

	// Boot a fresh Hub on the exact same dataDir: MUST terminate/wait for lingering old busd
	// and verify /v1/healthz matches its OWN fresh instance_id (NOT stale-crashed-hub-inst)!
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(dataDir, "orbit.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	cfg := protocol.DefaultHubConfig()
	cfg.ListenAddr = "127.0.0.1:0"
	cfg.DataDir = dataDir
	cfg.DevOpen = true

	srv, err := hub.NewServer(ctx, hub.ServerOptions{
		HubConfig:   cfg,
		Store:       st,
		RyugiRunner: &fakeRyugiRunner{},
		BusBin:      busBin,
	})
	if err != nil {
		t.Fatal(err)
	}
	maintCtx, maintCancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	srv.StartMaintenance(maintCtx, &wg)
	defer func() {
		maintCancel()
		srv.Shutdown()
		wg.Wait()
	}()

	if !srv.BusBridge().Enabled() {
		t.Fatal("expected new Hub BusBridge to become enabled after replacing lingering old busd")
	}
	select {
	case <-oldDone:
	case <-time.After(3 * time.Second):
		t.Fatal("expected lingering old busd process to have exited")
	}

	status := srv.BusBridge().Status(ctx)
	newPID, _ := status["pid"].(int)
	if newPID <= 0 || newPID == oldPID {
		t.Fatalf("expected new busd pid != old pid %d, got status=%+v", oldPID, status)
	}
	h, err := srv.BusBridge().Healthz(ctx)
	if err != nil {
		t.Fatalf("Healthz: %v", err)
	}
	if h.InstanceID == "" || h.InstanceID == "stale-crashed-hub-inst" || h.PID != newPID {
		t.Fatalf("expected fresh instance_id and pid=%d, got %+v", newPID, h)
	}
}

func TestBusIntegration_WakeIgnoresPendingInputMirrorsAndSkipsActiveAttempt(t *testing.T) {
	t.Parallel()
	env := setupBusHubEnv(t)
	ctx := context.Background()

	// Create Task A and finish Attempt 1 so Task A is idle.
	code, raw := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title: "Mirror Ignore & Active Guard",
		Goal:  "Turn 1",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create task = %d: %s", code, string(raw))
	}
	var created protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &created)
	taskID := created.Task.TaskID
	df1 := env.waitDispatchForTask(t, taskID, 5*time.Second)
	env.finishAttempt(t, df1, protocol.AttemptSucceeded)

	// --- Subcase A: A pending_input:* mirror arriving on an idle mailbox MUST NEVER trigger WakeClaimLoop followup! ---
	code, raw = env.doAPI(t, http.MethodPost, "/api/v1/bus/say", map[string]any{
		"to":              taskID,
		"from":            "user",
		"priority":        "urgent",
		"body":            "orphan pending_input mirror",
		"meta":            map[string]any{"pending_input_id": "inp_orphan_99"},
		"idempotency_key": "pending_input:inp_orphan_99",
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("say mirror = %d: %s", code, string(raw))
	}

	// Wait for WakeClaimLoop to process and ack/skip the mirror-only ticket without creating Attempt 2.
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		peek, pErr := env.srv.BusBridge().PeekUnreadMessages(ctx, "task:"+taskID, 20)
		if pErr == nil && len(peek.Messages) == 0 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	peek, err := env.srv.BusBridge().PeekUnreadMessages(ctx, "task:"+taskID, 20)
	if err != nil || len(peek.Messages) != 0 {
		t.Fatalf("expected WakeClaimLoop to ack/clean mirror-only ticket, remaining=%+v err=%v", peek.Messages, err)
	}
	tl, _ := env.st.GetTaskTimeline(ctx, taskID, 0, false)
	if len(tl.Attempts) != 1 {
		t.Fatalf("expected strictly 1 attempt (WakeClaimLoop MUST NOT wake from pending_input mirror), got %d", len(tl.Attempts))
	}

	// --- Subcase B: Race where busd thinks task is idle while Orbit Store already started Attempt 2 ---
	// Start Attempt 2 via normal human followup.
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+taskID+"/followup", protocol.FollowupTaskRequest{
		Message: "Start turn 2",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("followup turn 2 = %d: %s", code, string(raw))
	}
	df2 := env.waitDispatchForTask(t, taskID, 5*time.Second)

	// Force stale presence="idle" on busd to simulate the exact race window before presence="running" arrives!
	if err := env.srv.BusBridge().UpdatePresence(ctx, "task:"+taskID, "idle"); err != nil {
		t.Fatalf("force stale idle: %v", err)
	}

	// Send urgent direct message -> busd creates wake ticket -> WakeClaimLoop MUST see task.ActiveAttemptID != "",
	// sync presence back to "running" and NackWake WITHOUT enqueueing a duplicate PendingInput!
	code, raw = env.doAPI(t, http.MethodPost, "/api/v1/bus/say", map[string]any{
		"to":       taskID,
		"from":     "peer-race",
		"priority": "urgent",
		"body":     "race-safe direct msg",
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("say race direct = %d: %s", code, string(raw))
	}
	time.Sleep(450 * time.Millisecond)

	// Confirm ZERO pending inputs were enqueued by WakeClaimLoop while Attempt 2 is active.
	queued, err := env.st.ListPendingInputs(ctx, taskID)
	if err != nil {
		t.Fatalf("ListPendingInputs: %v", err)
	}
	for _, pi := range queued {
		if pi.State == protocol.PendingInputQueued {
			t.Fatalf("expected WakeClaimLoop NOT to enqueue followup while Attempt 2 is active, found %+v", pi)
		}
	}

	// Active Attempt 2 calls bus_read and consumes the direct message cleanly ONCE.
	code, raw = env.doRunnerDelegate(t, "bus-read", map[string]any{
		"callerTaskId":    taskID,
		"callerAttemptId": df2.AttemptID,
	})
	if code != http.StatusOK || !strings.Contains(string(raw), "race-safe direct msg") {
		t.Fatalf("expected Attempt 2 bus_read to receive direct msg once, got %d: %s", code, string(raw))
	}

	// Finish Attempt 2 -> NO Attempt 3 should spawn!
	env.finishAttempt(t, df2, protocol.AttemptSucceeded)
	time.Sleep(500 * time.Millisecond)
	tl, _ = env.st.GetTaskTimeline(ctx, taskID, 0, false)
	if len(tl.Attempts) != 2 {
		t.Fatalf("expected strictly 2 attempts (zero double-delivery after bus_read), got %d", len(tl.Attempts))
	}
}

func TestBusIntegration_HookEvictsOver100WithdrawnMirrorsAndSurfacesRealMessage(t *testing.T) {
	t.Parallel()
	env := setupBusHubEnv(t)
	ctx := context.Background()

	code, raw := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title: "Hook Cross-Page Eviction",
		Goal:  "Turn 1",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create task = %d: %s", code, string(raw))
	}
	var created protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &created)
	taskID := created.Task.TaskID
	df1 := env.waitDispatchForTask(t, taskID, 5*time.Second)

	// Inject 105 stale pending_input:* mirrors (referencing withdrawn/non-existent inputs) followed by 1 real message!
	for i := 1; i <= 105; i++ {
		inpID := fmt.Sprintf("inp_withdrawn_%03d", i)
		code, raw = env.doAPI(t, http.MethodPost, "/api/v1/bus/say", map[string]any{
			"to":              taskID,
			"from":            "user",
			"body":            fmt.Sprintf("withdrawn draft %03d", i),
			"meta":            map[string]any{"pending_input_id": inpID},
			"idempotency_key": "pending_input:" + inpID,
		}, nil)
		if code != http.StatusOK {
			t.Fatalf("inject stale mirror %d = %d: %s", i, code, string(raw))
		}
	}
	code, raw = env.doAPI(t, http.MethodPost, "/api/v1/bus/say", map[string]any{
		"to":       taskID,
		"from":     "peer-real",
		"priority": "urgent",
		"body":     "msg-106-real-alert",
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("inject real msg 106 = %d: %s", code, string(raw))
	}

	// 1. bus-hook-check MUST paginate past all 105 withdrawn mirrors, evict them via /v1/messages/ack,
	//    and surface the 1 real unread message (#106)!
	code, raw = env.doRunnerDelegate(t, "bus-hook-check", map[string]any{
		"callerTaskId":    taskID,
		"callerAttemptId": df1.AttemptID,
	})
	if code != http.StatusOK {
		t.Fatalf("bus-hook-check = %d: %s", code, string(raw))
	}
	var hc struct {
		ShouldRemind  bool   `json:"should_remind"`
		UnreadCount   int    `json:"unread_count"`
		LatestFrom    string `json:"latest_from"`
		LatestPreview string `json:"latest_preview"`
		Reminder      string `json:"reminder"`
	}
	_ = json.Unmarshal(raw, &hc)
	if !hc.ShouldRemind || hc.UnreadCount != 1 || hc.LatestFrom != "peer-real" || !strings.Contains(hc.Reminder, "msg-106-real-alert") {
		t.Fatalf("expected hook-check to evict 105 stale mirrors and surface msg #106, got %+v", hc)
	}

	// 2. Verify busd mailbox now has strictly 1 unread message left (all 105 stale mirrors acked!).
	peek, err := env.srv.BusBridge().PeekUnreadMessages(ctx, "task:"+taskID, 20)
	if err != nil || len(peek.Messages) != 1 || peek.Messages[0].Body != "msg-106-real-alert" {
		t.Fatalf("expected strictly 1 unread message left in busd after eviction, got %+v err=%v", peek.Messages, err)
	}

	// 3. Cross-tool piggyback (delegate/list) also reports unread_direct=1 accurately.
	code, raw = env.doRunnerDelegate(t, "list", map[string]any{
		"parentTaskId":    taskID,
		"parentAttemptId": df1.AttemptID,
	})
	if code != http.StatusOK {
		t.Fatalf("delegate/list = %d: %s", code, string(raw))
	}
	var listObj map[string]any
	_ = json.Unmarshal(raw, &listObj)
	if ud, _ := listObj["unread_direct"].(float64); ud != 1 {
		t.Fatalf("expected unread_direct=1 piggyback, got %s", string(raw))
	}

	env.finishAttempt(t, df1, protocol.AttemptSucceeded)
}

func TestBusSayEditOfInboundMessageAndHebi8HiddenChild(t *testing.T) {
	t.Parallel()
	env := setupLightMultiProjectHub(t)
	ctx := context.Background()

	// 1. Create a normal task in demo-app (so demo-app starts with active_count=1) and ensure Hebi8 main task.
	code, raw := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title: "Demo Root",
		Goal:  "Baseline demo task",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create demo task = %d: %s", code, string(raw))
	}
	var demoTask protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &demoTask)
	dfDemo := env.waitDispatchForTask(t, demoTask.Task.TaskID, 5*time.Second)

	code, raw = env.doAPI(t, http.MethodGet, "/api/hebi8/main", nil, nil)
	if code != http.StatusOK {
		t.Fatalf("GET /api/hebi8/main = %d: %s", code, string(raw))
	}
	var hebiMain struct {
		Task protocol.TaskSummary `json:"task"`
	}
	_ = json.Unmarshal(raw, &hebiMain)
	hebiID := hebiMain.Task.TaskID

	// 2. Human followup on Hebi8 injects <inbound_message id="inp_..." /> ONLY into dispatched Prompt,
	//    never mutating persisted attempt.PromptText.
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+hebiID+"/followup", protocol.FollowupTaskRequest{
		Message: "Check demo-app status for me",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("hebi8 followup = %d: %s", code, string(raw))
	}
	dfPA1 := env.waitDispatchForTask(t, hebiID, 5*time.Second)

	const marker = `<inbound_message id="`
	mIdx := strings.Index(dfPA1.Prompt, marker)
	if mIdx < 0 {
		t.Fatalf("expected <inbound_message id=...> in Hebi8 dispatched prompt, got:\n%s", dfPA1.Prompt)
	}
	rest := dfPA1.Prompt[mIdx+len(marker):]
	endQuote := strings.IndexByte(rest, '"')
	if endQuote <= 0 {
		t.Fatalf("malformed inbound_message header in prompt:\n%s", dfPA1.Prompt)
	}
	inboundID := rest[:endQuote]
	if !strings.HasPrefix(inboundID, "inp_") {
		t.Fatalf("expected inp_* inbound message ID, got %q", inboundID)
	}
	tlPA0, err := env.st.GetTaskTimeline(ctx, hebiID, 0, false)
	if err != nil || len(tlPA0.Attempts) == 0 {
		t.Fatalf("GetTaskTimeline(hebi8): %v", err)
	}
	if strings.Contains(tlPA0.Attempts[len(tlPA0.Attempts)-1].PromptText, "<inbound_message") {
		t.Fatalf("attempt.PromptText must stay clean for UI bubbles, got %q", tlPA0.Attempts[len(tlPA0.Attempts)-1].PromptText)
	}

	// 3. Single-emoji bus_say referencing inboundID delivers a normal bus_say bubble (reactions retired).
	mustBusSay := func(label string, payload map[string]any) map[string]any {
		t.Helper()
		c, b := env.doRunnerDelegate(t, "bus-say", payload)
		if c != http.StatusOK {
			t.Fatalf("%s = %d: %s", label, c, string(b))
		}
		var m map[string]any
		_ = json.Unmarshal(b, &m)
		return m
	}
	expectBusSayStatus := func(label string, want int, contains string, payload map[string]any) {
		t.Helper()
		c, b := env.doRunnerDelegate(t, "bus-say", payload)
		if c != want || (contains != "" && !strings.Contains(string(b), contains)) {
			t.Fatalf("%s expected %d (%s), got %d: %s", label, want, contains, c, string(b))
		}
	}
	if reactOut := mustBusSay("single-emoji", map[string]any{"callerTaskId": hebiID, "callerAttemptId": dfPA1.AttemptID, "to": "user", "reply_to": inboundID, "body": "👀", "idempotency_key": "hebi-react-1"}); reactOut["delivered"] != "user" {
		t.Fatalf("expected normal bus_say delivery (delivered=user), got %+v", reactOut)
	}

	// 4. Send initial bus_say bubble, then edit in-place, then chain-edit by revision_event_id with end=true.
	sayOrig := mustBusSay("initial bus-say", map[string]any{"callerTaskId": hebiID, "callerAttemptId": dfPA1.AttemptID, "to": "user", "reply_to": inboundID, "body": "Checking demo-app...", "idempotency_key": "hebi-say-orig"})
	origEventID, _ := sayOrig["event_id"].(string)
	if origEventID == "" {
		t.Fatalf("missing orig event_id: %+v", sayOrig)
	}
	expectBusSayStatus("non-user edit_of", http.StatusBadRequest, "ERR_INVALID_INPUT", map[string]any{"callerTaskId": hebiID, "callerAttemptId": dfPA1.AttemptID, "to": demoTask.Task.TaskID, "edit_of": origEventID, "body": "invalid target"})
	expectBusSayStatus("cross-task edit_of", http.StatusBadRequest, "ERR_INVALID_INPUT", map[string]any{"callerTaskId": demoTask.Task.TaskID, "callerAttemptId": dfDemo.AttemptID, "to": "user", "edit_of": origEventID, "body": "cross-task attempt"})
	expectBusSayStatus("missing edit_of", http.StatusNotFound, "", map[string]any{"callerTaskId": hebiID, "callerAttemptId": dfPA1.AttemptID, "to": "user", "edit_of": "evt_does_not_exist", "body": "missing target"})

	edit1 := mustBusSay("first edit_of", map[string]any{"callerTaskId": hebiID, "callerAttemptId": dfPA1.AttemptID, "to": "user", "edit_of": origEventID, "body": "Spawning background check for demo-app...", "idempotency_key": "hebi-edit-1"})
	rev1ID, _ := edit1["revision_event_id"].(string)
	if edit1["delivered"] != "user" || edit1["event_id"] != origEventID || edit1["edit_of"] != origEventID || rev1ID == "" || rev1ID == origEventID || edit1["attempt_id"] != dfPA1.AttemptID {
		t.Fatalf("unexpected edit1 response: %+v", edit1)
	}
	edit2 := mustBusSay("chained edit_of", map[string]any{"callerTaskId": hebiID, "callerAttemptId": dfPA1.AttemptID, "to": "user", "edit_of": rev1ID, "end": true, "body": "Dispatched a hidden helper on demo-app; I'll ping you once it reports back.", "idempotency_key": "hebi-edit-2"})
	if edit2["event_id"] != origEventID || edit2["edit_of"] != origEventID {
		t.Fatalf("chained edit must normalize event_id/edit_of to %s, got %+v", origEventID, edit2)
	}

	// 5. Spawn hidden background child targeting demo-app, verify demo-app project active_count stays 1 (not 2!).
	code, raw = env.doRunnerDelegate(t, "spawn", map[string]any{"parentTaskId": hebiID, "parentAttemptId": dfPA1.AttemptID, "projectId": "demo-app", "title": "Check demo-app logs", "role": "researcher", "goal": "Inspect demo-app status silently", "notifyParent": true})
	if code != http.StatusCreated {
		t.Fatalf("spawn hidden PA child = %d: %s", code, string(raw))
	}
	var paChild protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &paChild)
	dfChild := env.waitDispatchForTask(t, paChild.Task.TaskID, 5*time.Second)
	boot, err := env.st.Bootstrap(ctx, nil)
	if err != nil {
		t.Fatalf("Bootstrap: %v", err)
	}
	for _, p := range boot.Projects {
		if p.ProjectID == "demo-app" && p.ActiveTaskCount != 1 {
			t.Fatalf("expected demo-app active_count=1 (excluding hidden Hebi8 child), got %d", p.ActiveTaskCount)
		}
	}

	// Finish Hebi8 Attempt #1 with trailing Done. -> replyEventId must remain origEventID with final edited text!
	finishChildWithSummary(t, env, dfPA1, "Done.", protocol.AttemptSucceeded)
	if tlPA1, err := env.st.GetTaskTimeline(ctx, hebiID, 0, false); err != nil || tlPA1.ReplyEventIDs[dfPA1.AttemptID] != origEventID {
		t.Fatalf("expected replyEventId=%s, got %+v err=%v", origEventID, tlPA1.ReplyEventIDs, err)
	}
	if tr1, err := env.st.GetTaskTranscript(ctx, hebiID, 5); err != nil || len(tr1.Turns) == 0 || tr1.Turns[len(tr1.Turns)-1].Reply != "Dispatched a hidden helper on demo-app; I'll ping you once it reports back." {
		t.Fatalf("unexpected PA1 transcript reply: %+v err=%v", tr1.Turns, err)
	}

	// 6. Hidden child completes -> child_result wakes Hebi8; cross-attempt edit updates Attempt #1 in place and wakes live + replay WS!
	finishChildWithSummary(t, env, dfChild, "demo-app is healthy with zero errors.", protocol.AttemptSucceeded)
	dfPA2 := env.waitDispatchForTask(t, hebiID, 8*time.Second)
	if strings.Contains(dfPA2.Prompt, "<inbound_message") {
		t.Fatalf("child_result wakeup on Hebi8 must not inject <inbound_message>, got:\n%s", dfPA2.Prompt)
	}
	seqBeforeCrossEdit, err := env.st.MaxEventSeq(ctx)
	if err != nil {
		t.Fatalf("MaxEventSeq: %v", err)
	}
	liveWS := dialClientWSAtSeq(t, ctx, env.ts.URL, seqBeforeCrossEdit)
	defer liveWS.CloseNow()
	sendClientWSControl(t, ctx, liveWS, protocol.WSClientMessage{Type: protocol.WSClientWatchAttempts, AttemptIDs: []string{dfPA2.AttemptID}})
	readUntilWatchAck(t, ctx, liveWS, []string{dfPA2.AttemptID})

	editCross := mustBusSay("cross-attempt edit_of", map[string]any{"callerTaskId": hebiID, "callerAttemptId": dfPA2.AttemptID, "to": "user", "edit_of": origEventID, "end": true, "body": "Update: demo-app is healthy with zero errors.", "idempotency_key": "hebi-cross-att-edit"})
	crossRevID, _ := editCross["revision_event_id"].(string)
	if editCross["event_id"] != origEventID || editCross["attempt_id"] != dfPA1.AttemptID || crossRevID == "" {
		t.Fatalf("cross-attempt edit must stay anchored on attempt1 (%s) and origEventID (%s), got %+v", dfPA1.AttemptID, origEventID, editCross)
	}
	gotLiveCrossEdit := false
	for liveDeadline := time.Now().Add(5 * time.Second); !gotLiveCrossEdit && time.Now().Before(liveDeadline); {
		rctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		_, data, rErr := liveWS.Read(rctx)
		cancel()
		if rErr != nil {
			t.Fatalf("reading live WS for cross-attempt editOf failed: %v", rErr)
		}
		var msg protocol.WSServerMessage
		if json.Unmarshal(data, &msg) == nil && msg.Type == protocol.WSMessageEvent && msg.Event != nil && msg.Event.EventID == crossRevID {
			if msg.Event.AttemptID != dfPA1.AttemptID || msg.Event.Payload["editOf"] != origEventID || msg.Event.Payload["editedByAttemptId"] != dfPA2.AttemptID {
				t.Fatalf("unexpected live cross-attempt edit event: %+v", msg.Event)
			}
			gotLiveCrossEdit = true
		}
	}
	if !gotLiveCrossEdit {
		t.Fatalf("live WS watching only %s did not receive cross-attempt editOf event %s", dfPA2.AttemptID, crossRevID)
	}
	replayWS, _, err := websocket.Dial(ctx, fmt.Sprintf("ws%s/ws/client?sinceSeq=%d", strings.TrimPrefix(env.ts.URL, "http"), seqBeforeCrossEdit), nil)
	if err != nil {
		t.Fatalf("dial replay WS: %v", err)
	}
	defer replayWS.CloseNow()
	gotReplayCrossEdit := false
	for {
		rctx, cancel := context.WithTimeout(ctx, 4*time.Second)
		_, data, rErr := replayWS.Read(rctx)
		cancel()
		if rErr != nil {
			t.Fatalf("read replay WS: %v", rErr)
		}
		var msg protocol.WSServerMessage
		if err := json.Unmarshal(data, &msg); err != nil {
			t.Fatal(err)
		}
		if msg.Type == protocol.WSMessageReplay {
			for _, ev := range msg.Events {
				if ev.EventID == crossRevID && ev.AttemptID == dfPA1.AttemptID && ev.Payload["editOf"] == origEventID {
					gotReplayCrossEdit = true
				}
			}
		}
		if msg.Type == protocol.WSMessageReplayEnd {
			break
		}
	}
	if !gotReplayCrossEdit {
		t.Fatalf("WS replay from seq %d missed cross-attempt editOf event %s", seqBeforeCrossEdit, crossRevID)
	}
	foundCrossEdit := false
	for _, ev := range fetchAttemptRawEvents(t, env, dfPA1.AttemptID) {
		if ev.Payload["editOf"] == origEventID && ev.Payload["editedByAttemptId"] == dfPA2.AttemptID {
			foundCrossEdit = true
		}
	}
	if !foundCrossEdit {
		t.Fatalf("expected cross-attempt edit event on attempt1 with editedByAttemptId=%s", dfPA2.AttemptID)
	}
	trAfterCross, err := env.st.GetTaskTranscript(ctx, hebiID, 5)
	if err != nil {
		t.Fatalf("GetTaskTranscript after cross-attempt edit: %v", err)
	}
	matchedUpdatedTurn := false
	for _, turn := range trAfterCross.Turns {
		if turn.AttemptID == dfPA1.AttemptID && turn.Reply == "Update: demo-app is healthy with zero errors." {
			matchedUpdatedTurn = true
		}
	}
	if !matchedUpdatedTurn {
		t.Fatalf("expected Attempt #1 transcript reply updated in place, got %+v", trAfterCross.Turns)
	}

	// 7. bus_say.detail validation, detail-only delivery, edit_of detail update, and emoji+detail non-reaction guard.
	expectBusSayStatus("non-user detail", http.StatusBadRequest, "detail requires to=user", map[string]any{"callerTaskId": demoTask.Task.TaskID, "callerAttemptId": dfDemo.AttemptID, "to": hebiID, "body": "cross-agent", "detail": "| bad | target |"})
	expectBusSayStatus("empty body+detail", http.StatusBadRequest, "", map[string]any{"callerTaskId": demoTask.Task.TaskID, "callerAttemptId": dfDemo.AttemptID, "to": "user", "body": "   ", "detail": "   "})
	detOnlyResp := mustBusSay("detail-only", map[string]any{"callerTaskId": demoTask.Task.TaskID, "callerAttemptId": dfDemo.AttemptID, "to": "user", "detail": "| Col |\n| --- |\n| Val |", "idempotency_key": "demo-detail-only"})
	detOnlyEventID, _ := detOnlyResp["event_id"].(string)
	if detOnlyResp["delivered"] != "user" || detOnlyEventID == "" {
		t.Fatalf("unexpected detail-only bus-say response: %+v", detOnlyResp)
	}
	mustBusSay("edit_of detail", map[string]any{"callerTaskId": demoTask.Task.TaskID, "callerAttemptId": dfDemo.AttemptID, "to": "user", "edit_of": detOnlyEventID, "body": "Updated summary", "detail": "| Col |\n| --- |\n| Updated |", "end": true, "idempotency_key": "demo-detail-edit"})
	rawDemo := fetchAttemptRawEvents(t, env, dfDemo.AttemptID)
	sawDetOnly, sawDetEdit := false, false
	for _, ev := range rawDemo {
		if ev.EventID == detOnlyEventID && ev.Payload["text"] == "" && ev.Payload["detail"] == "| Col |\n| --- |\n| Val |\n\n" {
			sawDetOnly = true
		}
		if ev.Payload["editOf"] == detOnlyEventID && ev.Payload["text"] == "Updated summary\n\n" && ev.Payload["detail"] == "| Col |\n| --- |\n| Updated |" {
			sawDetEdit = true
		}
	}
	if !sawDetOnly || !sawDetEdit {
		t.Fatalf("expected detail-only and detail-edit events in rawDemo (detOnly=%v detEdit=%v): %+v", sawDetOnly, sawDetEdit, rawDemo)
	}
	// Body-only edit omits "detail" key (preserving existing detail); explicit detail="" writes "" to clear it.
	for _, tc := range []struct {
		key     string
		payload map[string]any
		wantKey bool
		wantVal string
	}{
		{"demo-det-preserve", map[string]any{"callerTaskId": demoTask.Task.TaskID, "callerAttemptId": dfDemo.AttemptID, "to": "user", "edit_of": detOnlyEventID, "body": "Body only", "idempotency_key": "demo-det-preserve"}, false, ""},
		{"demo-det-clear", map[string]any{"callerTaskId": demoTask.Task.TaskID, "callerAttemptId": dfDemo.AttemptID, "to": "user", "edit_of": detOnlyEventID, "body": "Cleared", "detail": "", "idempotency_key": "demo-det-clear"}, true, ""},
	} {
		resp := mustBusSay(tc.key, tc.payload)
		revID, _ := resp["revision_event_id"].(string)
		matched := false
		for _, ev := range fetchAttemptRawEvents(t, env, dfDemo.AttemptID) {
			if ev.EventID == revID {
				val, has := ev.Payload["detail"]
				if has != tc.wantKey || (tc.wantKey && val != tc.wantVal) {
					t.Fatalf("%s unexpected detail payload: has=%v val=%v", tc.key, has, val)
				}
				matched = true
			}
		}
		if !matched {
			t.Fatalf("%s missing revision event %s", tc.key, revID)
		}
	}
	// Cross-human-input edit_of without ~~strikethrough~~ returns 400 ERR_INVALID_INPUT; with ~~strikethrough~~ returns 200.
	if _, _, err := env.st.EnqueuePendingInput(ctx, demoTask.Task.TaskID, protocol.PendingInputFollowup, protocol.PendingSourceHuman, "Next question", map[string]any{"mode": string(protocol.FollowupModeInject)}, "owner"); err != nil {
		t.Fatal(err)
	}
	if drained, _, _, err := env.st.DrainInTurnHumanInputs(ctx, demoTask.Task.TaskID, dfDemo.AttemptID, "agy_hook", 0); err != nil || len(drained) != 1 {
		t.Fatalf("drain in-turn human input: %v len=%d", err, len(drained))
	}
	expectBusSayStatus("unstruck overwrite", http.StatusBadRequest, "~~strikethrough~~", map[string]any{"callerTaskId": demoTask.Task.TaskID, "callerAttemptId": dfDemo.AttemptID, "to": "user", "edit_of": detOnlyEventID, "body": "Unstruck overwrite", "idempotency_key": "demo-cross-bad"})
	mustBusSay("struck overwrite", map[string]any{"callerTaskId": demoTask.Task.TaskID, "callerAttemptId": dfDemo.AttemptID, "to": "user", "edit_of": detOnlyEventID, "body": "~~Cleared~~ → Corrected fact", "idempotency_key": "demo-cross-ok"})

	env.finishAttempt(t, dfPA2, protocol.AttemptSucceeded)
	env.finishAttempt(t, dfDemo, protocol.AttemptSucceeded)
}

func TestBusChildStandbyWakeupAndShutdownUnblock(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fb := newFakeStandbyBusd(t)
	tmp := shortTestDir(t, "h8osb*")
	cfgDir, dataDir, repoDir := filepath.Join(tmp, "cfg"), filepath.Join(tmp, "d"), filepath.Join(tmp, "repo")
	for _, d := range []string{cfgDir, dataDir, repoDir} {
		_ = os.MkdirAll(d, 0o755)
	}
	const runnerToken = "runner-standby-lock-tok"
	tokSum := sha256.Sum256([]byte(runnerToken))
	_ = os.WriteFile(filepath.Join(cfgDir, "machines.yaml"), []byte("schemaVersion: 1\nmachines:\n  hub-node:\n    displayName: hub-node\n    transport: local_ws\n    tokenHash: \"sha256:"+hex.EncodeToString(tokSum[:])+"\"\n    capabilities: [primary-dev]\n"), 0o644)
	_ = os.WriteFile(filepath.Join(cfgDir, "projects.yaml"), []byte("schemaVersion: 1\nprojects:\n  demo-app:\n    displayName: demo-app\n    repoIdentity: folder:demo-app\n    defaultBranch: main\n    defaultCapability: primary-dev\n    defaultAdapter: agy\n    anchors:\n      primary-dev:\n        machine: hub-node\n        repoPath: \""+filepath.ToSlash(repoDir)+"\"\n"), 0o644)
	st, err := store.Open(ctx, filepath.Join(dataDir, "orbit.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	cfg := protocol.DefaultHubConfig()
	cfg.ListenAddr, cfg.DataDir, cfg.ConfigDir, cfg.DevOpen, cfg.DisableAutoBus = "127.0.0.1:0", dataDir, cfgDir, true, true
	srv, err := hub.NewServer(ctx, hub.ServerOptions{HubConfig: cfg, Store: st, BusHTTPURL: fb.srv.URL, DisableAutoBus: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.BusBridge().Start(ctx); err != nil {
		srv.Shutdown()
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	shutDown := false
	t.Cleanup(func() {
		if !shutDown {
			srv.Shutdown()
		}
		ts.Close()
	})
	conn, dispatches, _ := dialTestRunnerWSWithInject(t, ctx, "ws"+strings.TrimPrefix(ts.URL, "http")+"/ws/runner", "hub-node", "run_sb_1", runnerToken, protocol.AdapterAgy)
	t.Cleanup(func() { _ = conn.Close(websocket.StatusNormalClosure, "done") })
	env := &busHubTestEnv{srv: srv, st: st, ts: ts, runnerToken: runnerToken, runnerConn: conn, dispatches: dispatches}

	code, raw := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{Title: "Parent SB", Goal: "Wait child"}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create parent = %d: %s", code, raw)
	}
	var parent, child protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &parent)
	dfParent := env.waitDispatchForTask(t, parent.Task.TaskID, 5*time.Second)
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+parent.Task.TaskID+"/children", protocol.CreateChildTaskRequest{Title: "Child SB", Goal: "Return quickly", SettlePolicy: "immediate"}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create child = %d: %s", code, raw)
	}
	_ = json.Unmarshal(raw, &child)
	dfChild := env.waitDispatchForTask(t, child.Task.TaskID, 5*time.Second)
	waitReadHit := func(label string) {
		t.Helper()
		select {
		case <-fb.readHit:
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for %s standby bus_read", label)
		}
		time.Sleep(40 * time.Millisecond)
	}
	standbyRes := make(chan []byte, 1)
	go func() {
		_, b := env.doRunnerDelegate(t, "bus-read", map[string]any{"callerTaskId": parent.Task.TaskID, "callerAttemptId": dfParent.AttemptID, "wait_ms": 10000})
		standbyRes <- b
	}()
	waitReadHit("first")
	finishChildWithSummary(t, env, dfChild, "CHILD_WAKE_OK", protocol.AttemptSucceeded)
	select {
	case b := <-standbyRes:
		if !strings.Contains(string(b), "CHILD_WAKE_OK") {
			t.Fatalf("expected parent standby woken with child receipt, got %s", string(b))
		}
	case <-time.After(5 * time.Second):
		t.Fatal("parent standby bus_read did not wake on child receipt")
	}
	// Second standby bus_read(wait_ms=10000) MUST unblock promptly when srv.Shutdown cancels lifeCtx!
	shutRes := make(chan time.Duration, 1)
	go func() {
		st0 := time.Now()
		_, _ = env.doRunnerDelegate(t, "bus-read", map[string]any{"callerTaskId": parent.Task.TaskID, "callerAttemptId": dfParent.AttemptID, "wait_ms": 10000})
		shutRes <- time.Since(st0)
	}()
	waitReadHit("second")
	shutDown = true
	srv.Shutdown()
	select {
	case dur := <-shutRes:
		if dur > 2*time.Second {
			t.Fatalf("expected standby bus_read to unblock promptly on Shutdown (lifeCtx), took %v", dur)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("standby bus_read blocked on Shutdown despite lifeCtx cancellation")
	}
}
