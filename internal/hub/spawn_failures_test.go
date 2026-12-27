package hub_test

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

// TestFanoutSingleBranchStartupFailureDurableNotif verifies that in a fan-out
// pipeline (A -> B and A -> C), when C starts (skipping A's notification) and B fails startup,
// B gets its OWN durable child_parent_notifications row that survives parent needs_verification
// and delivers cleanly once parent is verified.
func TestFanoutSingleBranchStartupFailureDurableNotif(t *testing.T) {
	t.Parallel()
	env := setupMultiProjectBus(t)
	col := newDispatchCollector(env)
	ctx := context.Background()

	code, raw := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title:   "Fanout Parent",
		Goal:    "Coordinate fanout",
		Adapter: protocol.AdapterAgy,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create parent = %d: %s", code, string(raw))
	}
	var parent protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &parent)
	dfParent := col.waitTask(t, parent.Task.TaskID, 5*time.Second)

	// Spawn A, then fan-out C (valid) and B (will fail startup via poisoned route snapshot).
	code, raw = env.doRunnerDelegate(t, "spawn", map[string]any{
		"parentTaskId":    parent.Task.TaskID,
		"parentAttemptId": dfParent.AttemptID,
		"title":           "Stage A",
		"goal":            "Produce base",
		"adapter":         "agy",
		"settlePolicy":    "barrier",
		"barrierGroup":    "fan_bg",
	})
	if code != http.StatusCreated {
		t.Fatalf("spawn A = %d: %s", code, string(raw))
	}
	var taskA protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &taskA)
	dfA := col.waitTask(t, taskA.Task.TaskID, 5*time.Second)

	code, raw = env.doRunnerDelegate(t, "spawn", map[string]any{
		"parentTaskId":    parent.Task.TaskID,
		"parentAttemptId": dfParent.AttemptID,
		"title":           "Branch C Healthy",
		"goal":            "Run C",
		"adapter":         "agy",
		"afterTaskId":     taskA.Task.TaskID,
		"settlePolicy":    "barrier",
		"barrierGroup":    "fan_bg",
	})
	if code != http.StatusCreated {
		t.Fatalf("spawn C = %d: %s", code, string(raw))
	}
	var taskC protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &taskC)

	code, raw = env.doRunnerDelegate(t, "spawn", map[string]any{
		"parentTaskId":    parent.Task.TaskID,
		"parentAttemptId": dfParent.AttemptID,
		"title":           "Branch B Broken Route",
		"goal":            "Run B",
		"adapter":         "agy",
		"afterTaskId":     taskA.Task.TaskID,
		"settlePolicy":    "barrier",
		"barrierGroup":    "fan_bg",
	})
	if code != http.StatusCreated {
		t.Fatalf("spawn B = %d: %s", code, string(raw))
	}
	var taskB protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &taskB)

	// Poison B's pipeline edge route snapshot to an unsupported/forbidden adapter so B fails during handoff startup.
	if _, err := env.st.WriteDB().ExecContext(ctx, `
		UPDATE wakeup_edges
		SET payload_json = '{"adapter":"ssh_deploy","machineId":"hub-node"}'
		WHERE from_task_id = ? AND to_task_id = ? AND kind = 'pipeline'
	`, taskA.Task.TaskID, taskB.Task.TaskID); err != nil {
		t.Fatalf("poison B route snapshot: %v", err)
	}

	// Put parent into needs_verification BEFORE A finishes to prove a transient direct wakeup would have been lost,
	// whereas B's durable child_parent_notifications row survives and delivers once parent is verified!
	env.finishAttempt(t, dfParent, protocol.AttemptNeedsVerification)

	// Finish A -> C starts (marking A's notification skipped) AND B fails startup with its own durable notification!
	finishAttemptWithReply(t, env, dfA, "prov-a", "A completed", protocol.AttemptSucceeded)
	_ = col.waitTask(t, taskC.Task.TaskID, 5*time.Second)

	synthNotifID := store.PipelineStartFailedNotifPrefix + taskB.Task.TaskID
	waitForCondition(t, 5*time.Second, "B failed with durable pending notification", func() bool {
		var st, cState string
		err := env.st.ReadDB().QueryRowContext(ctx, `
			SELECT status, child_state FROM child_parent_notifications WHERE child_attempt_id = ? AND child_task_id = ?
		`, synthNotifID, taskB.Task.TaskID).Scan(&st, &cState)
		return err == nil && st == "pending" && cState == "failed"
	})
	// Confirm A's notification was indeed marked skipped by C starting.
	var aNotifStatus string
	if err := env.st.ReadDB().QueryRowContext(ctx, `
		SELECT status FROM child_parent_notifications WHERE child_attempt_id = ?
	`, dfA.AttemptID).Scan(&aNotifStatus); err != nil || aNotifStatus != "skipped" {
		t.Fatalf("expected A's notification skipped by C starting, got %q err=%v", aNotifStatus, err)
	}

	// Parent is still blocked by needs_verification -> human verifies parent!
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+parent.Task.TaskID+"/followup", protocol.FollowupTaskRequest{
		Message:           "Site verified, continue",
		Mode:              protocol.FollowupModeQueue,
		VerifiedSite:      true,
		VerifiedAttemptID: dfParent.AttemptID,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("verify parent = %d: %s", code, string(raw))
	}
	dfParentVer := col.waitTask(t, parent.Task.TaskID, 5*time.Second)
	env.finishAttempt(t, dfParentVer, protocol.AttemptSucceeded)

	// Durable child_parent_notifications loop now delivers B's startup failure notification to parent!
	waitForCondition(t, 5*time.Second, "B notification delivered to parent", func() bool {
		var st string
		err := env.st.ReadDB().QueryRowContext(ctx, `
			SELECT status FROM child_parent_notifications WHERE child_attempt_id = ?
		`, synthNotifID).Scan(&st)
		return err == nil && st == "delivered"
	})
	dfParentAlert := col.waitTask(t, parent.Task.TaskID, 5*time.Second)
	if !strings.Contains(dfParentAlert.Prompt, taskB.Task.TaskID) || !strings.Contains(dfParentAlert.Prompt, "failed") {
		t.Fatalf("expected parent wakeup reporting B (%s) startup failure, got: %s", taskB.Task.TaskID, dfParentAlert.Prompt)
	}
}

// TestOversizedSpawnPayloadZeroSilentTailLoss verifies that a >64 KiB message sent
// to spawn:<projectId> persists the full untruncated payload to <DataDir>/blobs/<aa>/<bb>/<sha256>
// + delivery_blobs and includes a readable file path & /api/blobs/<sha256> pointer in the <=64 KiB Goal.
func TestOversizedSpawnPayloadZeroSilentTailLoss(t *testing.T) {
	t.Parallel()
	env := setupMultiProjectBus(t)
	col := newDispatchCollector(env)
	ctx := context.Background()

	const tailSentinel = "TAIL_SENTINEL_MUST_NOT_BE_DROPPED_9999"
	bigBody := "START_OF_OVERSIZED_PROMPT\n" + strings.Repeat("payload-segment-0123456789abcdef-", 2400) + "\n" + tailSentinel
	if len(bigBody) <= 64*1024 {
		t.Fatalf("expected body > 64 KiB, got %d bytes", len(bigBody))
	}

	code, raw := env.doAPI(t, http.MethodPost, "/api/v1/bus/say", map[string]any{
		"to":       "spawn:demo-app",
		"priority": "urgent",
		"body":     bigBody,
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("say to spawn:demo-app = %d: %s", code, string(raw))
	}

	df := col.waitFor(t, 8*time.Second, func(df protocol.AttemptDispatchFrame) bool {
		return df.ProjectID == "demo-app" && strings.Contains(df.Prompt, "START_OF_OVERSIZED_PROMPT")
	}, "oversized spawn dispatch")

	task, err := env.st.GetTask(ctx, df.TaskID)
	if err != nil {
		t.Fatalf("GetTask(%s): %v", df.TaskID, err)
	}
	if len(task.Goal) > 64*1024 {
		t.Fatalf("expected spawned task.Goal <= 64 KiB, got %d bytes", len(task.Goal))
	}
	if !strings.Contains(task.Goal, "/api/blobs/") || !strings.Contains(task.Goal, "sha256=") {
		t.Fatalf("expected explicit blob pointer trailer in truncated Goal, got tail: %q", task.Goal[max(0, len(task.Goal)-400):])
	}

	rePath := regexp.MustCompile(`saved to ([^\s]+) \(blob sha256=([0-9a-f]{64}), endpoint=(/api/blobs/[0-9a-f]{64})\)`)
	m := rePath.FindStringSubmatch(task.Goal)
	if len(m) != 4 {
		t.Fatalf("could not parse blob trailer from Goal tail: %q", task.Goal[max(0, len(task.Goal)-400):])
	}
	blobPath, digest, endpoint := m[1], m[2], m[3]

	// 1. Direct file read returns 100% untruncated payload including tailSentinel.
	diskRaw, err := os.ReadFile(blobPath)
	if err != nil {
		t.Fatalf("read persisted spawn blob file %s: %v", blobPath, err)
	}
	if !strings.Contains(string(diskRaw), tailSentinel) || !strings.Contains(string(diskRaw), "START_OF_OVERSIZED_PROMPT") {
		t.Fatalf("persisted blob file missing head/tail content (len=%d)", len(diskRaw))
	}

	// 2. Hub GET /api/blobs/<sha256> ALSO returns 100% untruncated payload.
	bCode, bRaw := env.doAPI(t, http.MethodGet, endpoint, nil, nil)
	if bCode != http.StatusOK {
		t.Fatalf("GET %s (sha256=%s) = %d: %s", endpoint, digest, bCode, string(bRaw))
	}
	if !strings.Contains(string(bRaw), tailSentinel) {
		t.Fatalf("HTTP blob response missing tail sentinel")
	}
}

func TestSpawnCoalescedPerItemIsolationAndFullBody(t *testing.T) {
	t.Parallel()
	env := setupMultiProjectBus(t)
	col := newDispatchCollector(env)
	ctx := context.Background()

	// Send 1 illegal ssh_deploy message + 1 legal >2500-char message back-to-back to spawn:demo-app
	// so busd coalesces BOTH into a SINGLE wake ticket!
	longBody := strings.Repeat("DETAILED_SPAWN_REQUIREMENT_BLOCK_", 80) + "UNIQUE_END_MARKER_2600"
	if len([]rune(longBody)) <= 2500 {
		t.Fatalf("expected longBody > 2500 runes, got %d", len([]rune(longBody)))
	}

	beforeTasks, _ := env.st.ListProjectTasks(ctx, "demo-app")

	code1, raw1 := env.doAPI(t, http.MethodPost, "/api/v1/bus/say", map[string]any{
		"to":       "spawn:demo-app",
		"priority": "normal",
		"body":     "Illegal deploy attempt inside coalesced spawn ticket",
		"meta":     map[string]any{"adapter": "ssh_deploy", "title": "Illegal Deploy"},
	}, nil)
	if code1 != http.StatusOK {
		t.Fatalf("say #1 (illegal ssh_deploy) = %d: %s", code1, string(raw1))
	}
	code2, raw2 := env.doAPI(t, http.MethodPost, "/api/v1/bus/say", map[string]any{
		"to":       "spawn:demo-app",
		"priority": "normal",
		"body":     longBody,
		"meta":     map[string]any{"title": "Legal Long Spawn"},
	}, nil)
	if code2 != http.StatusOK {
		t.Fatalf("say #2 (legal >2500 chars) = %d: %s", code2, string(raw2))
	}

	var resp1, resp2 struct {
		WakeTicketID string `json:"wake_ticket_id"`
	}
	_ = json.Unmarshal(raw1, &resp1)
	_ = json.Unmarshal(raw2, &resp2)
	if resp1.WakeTicketID == "" || resp1.WakeTicketID != resp2.WakeTicketID {
		t.Fatalf("expected both messages to coalesce into ONE wake ticket, got tk1=%q tk2=%q", resp1.WakeTicketID, resp2.WakeTicketID)
	}

	// Wait for the legal spawned task to dispatch (coalesce window is 2s, give 8s timeout).
	dfLegal := col.waitFor(t, 8*time.Second, func(df protocol.AttemptDispatchFrame) bool {
		return df.ProjectID == "demo-app" && strings.Contains(df.Prompt, "DETAILED_SPAWN_REQUIREMENT_BLOCK_")
	}, "legal long spawn task from coalesced ticket")

	// Verify full untruncated body arrived with tail marker AND NO Claim Check bus_read truncation!
	if !strings.Contains(dfLegal.Prompt, "UNIQUE_END_MARKER_2600") {
		t.Fatalf("expected full untruncated >2500-char body with tail marker in spawned task Goal, got len=%d:\n%s", len(dfLegal.Prompt), dfLegal.Prompt)
	}
	if strings.Contains(dfLegal.Prompt, "Claim Check") || strings.Contains(dfLegal.Prompt, "bus_read(msg_id=") {
		t.Fatalf("spawn:<projectId> MUST NOT truncate with Claim Check bus_read trailer, got:\n%s", dfLegal.Prompt)
	}

	// Verify strictly 1 new task was created (the illegal ssh_deploy item was rejected without swallowing the legal item).
	afterTasks, _ := env.st.ListProjectTasks(ctx, "demo-app")
	if len(afterTasks) != len(beforeTasks)+1 {
		t.Fatalf("expected exactly 1 new task (illegal skipped, legal spawned), before=%d after=%d", len(beforeTasks), len(afterTasks))
	}
	legalTask, err := env.st.GetTask(ctx, dfLegal.TaskID)
	if err != nil || legalTask.Title != "Legal Long Spawn" {
		t.Fatalf("expected spawned task title='Legal Long Spawn', got task=%+v err=%v", legalTask, err)
	}
	finishAttemptWithReply(t, env, dfLegal, "prov_sp_legal", "done", protocol.AttemptSucceeded)
}
