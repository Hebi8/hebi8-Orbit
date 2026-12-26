package hub_test

import (
	"context"
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

func TestCrossAdapterDeltaSyncWatermarkAndCompat(t *testing.T) {
	t.Parallel()
	env := setupLightMultiProjectHub(t)
	ctx := context.Background()

	// Turn 1: agy
	code, raw := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title:   "Cross Adapter Task",
		Goal:    "Turn 1 goal: design payment parser",
		Adapter: protocol.AdapterAgy,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create task = %d: %s", code, string(raw))
	}
	var created protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &created)
	taskID := created.Task.TaskID

	df1 := env.waitDispatchForTask(t, taskID, 5*time.Second)
	if strings.Contains(df1.Prompt, "<cross_adapter_delta>") {
		t.Fatalf("turn 1 must not contain cross_adapter_delta, got: %s", df1.Prompt)
	}
	finishAttemptWithReply(t, env, df1, "prov_agy_1", "Agy reply: designed payment parser v1", protocol.AttemptSucceeded)

	// Verify agy session watermark advanced to 1.
	var agyWatermark int
	if err := env.st.ReadDB().QueryRowContext(ctx, `SELECT last_synced_attempt_no FROM agent_sessions WHERE wb_session_id = ?`, df1.WBSessionID).Scan(&agyWatermark); err != nil {
		t.Fatalf("query agy watermark: %v", err)
	}
	if agyWatermark != 1 {
		t.Fatalf("expected agy last_synced_attempt_no=1, got %d", agyWatermark)
	}

	// Turn 2: switch to codex -> MUST inject Turn 1 into <cross_adapter_delta>
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+taskID+"/followup", protocol.FollowupTaskRequest{
		Message: "Turn 2 goal: implement parser tests",
		Adapter: protocol.AdapterCodex,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("followup turn 2 = %d: %s", code, string(raw))
	}
	df2 := env.waitDispatchForTask(t, taskID, 5*time.Second)
	if df2.Adapter != protocol.AdapterCodex {
		t.Fatalf("expected codex adapter on turn 2, got %s", df2.Adapter)
	}
	if !strings.Contains(df2.Prompt, "<cross_adapter_delta") || !strings.Contains(df2.Prompt, "Agy reply: designed payment parser v1") {
		t.Fatalf("expected turn 2 prompt to include cross_adapter_delta from turn 1, got:\n%s", df2.Prompt)
	}
	finishAttemptWithReply(t, env, df2, "prov_codex_1", "Codex reply: implemented 12 unit tests", protocol.AttemptSucceeded)

	var codexWatermark int
	if err := env.st.ReadDB().QueryRowContext(ctx, `SELECT last_synced_attempt_no FROM agent_sessions WHERE wb_session_id = ?`, df2.WBSessionID).Scan(&codexWatermark); err != nil {
		t.Fatalf("query codex watermark: %v", err)
	}
	if codexWatermark != 2 {
		t.Fatalf("expected codex last_synced_attempt_no=2, got %d", codexWatermark)
	}

	// Turn 3: switch back to agy -> MUST reuse prov_agy_1 AND inject ONLY Turn 2 (not Turn 1!)
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+taskID+"/followup", protocol.FollowupTaskRequest{
		Message: "Turn 3 goal: review tests and finalize",
		Adapter: protocol.AdapterAgy,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("followup turn 3 = %d: %s", code, string(raw))
	}
	df3 := env.waitDispatchForTask(t, taskID, 5*time.Second)
	if df3.ProviderSessionID != "prov_agy_1" {
		t.Fatalf("expected agy turn 3 to resume prov_agy_1, got %q", df3.ProviderSessionID)
	}
	if !strings.Contains(df3.Prompt, "<cross_adapter_delta") || !strings.Contains(df3.Prompt, "Codex reply: implemented 12 unit tests") {
		t.Fatalf("expected turn 3 to inject turn 2 codex delta, got:\n%s", df3.Prompt)
	}
	if strings.Contains(df3.Prompt, "Agy reply: designed payment parser v1") {
		t.Fatalf("turn 3 must NOT re-inject turn 1 from its own agy session, got:\n%s", df3.Prompt)
	}
	finishAttemptWithReply(t, env, df3, "prov_agy_1", "Agy reply: reviewed and ready", protocol.AttemptSucceeded)

	// Turn 4: preparing -> failed (never reached running / prompt_dispatched == 0) MUST NOT advance codex's last_synced_attempt_no!
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+taskID+"/followup", protocol.FollowupTaskRequest{
		Message: "Turn 4 will fail during preparing",
		Adapter: protocol.AdapterCodex,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("followup turn 4 = %d: %s", code, string(raw))
	}
	df4 := env.waitDispatchForTask(t, taskID, 5*time.Second)
	nowMs := time.Now().UnixMilli()
	sendRunnerJSON(t, ctx, env.runnerConn, protocol.AttemptOutboxBatchFrame{
		Type:       protocol.RunnerMsgOutboxBatch,
		AttemptID:  df4.AttemptID,
		LeaseToken: df4.LeaseToken,
		Items: []protocol.OutboxItem{
			{
				OutboxSeq: 1,
				EventID:   "evt_prep_" + df4.AttemptID,
				FrameType: protocol.OutboxFrameState,
				Payload:   map[string]any{"state": string(protocol.AttemptPreparing)},
				TS:        nowMs,
			},
			{
				OutboxSeq: 2,
				EventID:   "evt_fail_" + df4.AttemptID,
				FrameType: protocol.OutboxFrameState,
				Payload: map[string]any{
					"state":       string(protocol.AttemptFailed),
					"errorCode":   "ERR_PREPARE_WORKTREE",
					"errorDetail": "simulated prepare failure before prompt dispatch",
				},
				TS: nowMs + 1,
			},
		},
	})
	failDeadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(failDeadline) {
		att, err := env.st.GetAttemptRecord(ctx, df4.AttemptID)
		if err == nil && att.State == protocol.AttemptFailed {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if err := env.st.ReadDB().QueryRowContext(ctx, `SELECT last_synced_attempt_no FROM agent_sessions WHERE wb_session_id = ?`, df2.WBSessionID).Scan(&codexWatermark); err != nil {
		t.Fatalf("query codex watermark after preparing failure: %v", err)
	}
	if codexWatermark != 2 {
		t.Fatalf("preparing->failed MUST NOT advance last_synced_attempt_no: expected 2, got %d", codexWatermark)
	}

	// Turn 5: huge codex reply (> 9000 runes), then switch back to agy -> <cross_adapter_delta> MUST stay <= 6000 runes!
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+taskID+"/followup", protocol.FollowupTaskRequest{
		Message: "Turn 5 huge output",
		Adapter: protocol.AdapterCodex,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("followup turn 5 = %d: %s", code, string(raw))
	}
	df5 := env.waitDispatchForTask(t, taskID, 5*time.Second)
	finishAttemptWithReply(t, env, df5, "prov_codex_1", strings.Repeat("长输出验证内容", 1500), protocol.AttemptSucceeded)

	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+taskID+"/followup", protocol.FollowupTaskRequest{
		Message: "Turn 6 back to agy",
		Adapter: protocol.AdapterAgy,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("followup turn 6 = %d: %s", code, string(raw))
	}
	df6 := env.waitDispatchForTask(t, taskID, 5*time.Second)
	startIdx := strings.Index(df6.Prompt, "<cross_adapter_delta")
	endIdx := strings.Index(df6.Prompt, "</cross_adapter_delta>")
	if startIdx < 0 || endIdx < 0 {
		t.Fatalf("expected <cross_adapter_delta> block in turn 6, got:\n%s", df6.Prompt)
	}
	deltaBlock := df6.Prompt[startIdx : endIdx+len("</cross_adapter_delta>")]
	if n := utf8.RuneCountInString(deltaBlock); n > 6000 {
		t.Fatalf("expected <cross_adapter_delta> <= 6000 runes, got %d", n)
	}
	finishAttemptWithReply(t, env, df6, "prov_agy_1", "done", protocol.AttemptSucceeded)

	// Legacy compatibility: existing agent_session with provider_session_id != '' and last_synced_attempt_no == 0
	// must derive baseline watermark from its own prior succeeded turns and NOT re-inject them!
	code, raw = env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title:   "Legacy Compat Task",
		Goal:    "Legacy turn 1",
		Adapter: protocol.AdapterAgy,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create legacy task = %d: %s", code, string(raw))
	}
	var legacyResp protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &legacyResp)
	legDF1 := env.waitDispatchForTask(t, legacyResp.Task.TaskID, 5*time.Second)
	finishAttemptWithReply(t, env, legDF1, "prov_legacy_1", "Legacy own turn 1 reply", protocol.AttemptSucceeded)

	// Simulate pre-migration DB where last_synced_attempt_no was 0.
	if _, err := env.st.WriteDB().ExecContext(ctx, `UPDATE agent_sessions SET last_synced_attempt_no = 0 WHERE wb_session_id = ?`, legDF1.WBSessionID); err != nil {
		t.Fatalf("reset legacy watermark: %v", err)
	}
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+legacyResp.Task.TaskID+"/followup", protocol.FollowupTaskRequest{
		Message: "Legacy turn 2 same adapter",
		Adapter: protocol.AdapterAgy,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("legacy followup = %d: %s", code, string(raw))
	}
	legDF2 := env.waitDispatchForTask(t, legacyResp.Task.TaskID, 5*time.Second)
	if strings.Contains(legDF2.Prompt, "<cross_adapter_delta") {
		t.Fatalf("legacy session must not re-inject its own previous turn into cross_adapter_delta:\n%s", legDF2.Prompt)
	}
	finishAttemptWithReply(t, env, legDF2, "prov_legacy_1", "ok", protocol.AttemptSucceeded)
}

// TestDeltaWatermarksOverriddenQueueEditAndReusedPresence covers Fixes #9, #10, and #11:
//  1. Fix #9a: Legacy DB upgrade backfills prompt_dispatched=1 and removing legacyMax ensures A1->B2->A3->A4
//     picks up interposing B2 without skipping it.
//  2. Fix #9b: promptNotDelivered=true on failed attempt resets prompt_dispatched=0 and does NOT advance watermark.
//  3. Fix #9c: Idle fork_new_session initializes new agent_sessions.last_synced_attempt_no = max(attempt_no)
//     so old history is NOT re-injected, AND user prose mentioning "<cross_adapter_delta" never suppresses real delta.
//  4. Fix #10: Editing body of a queued input with adapter/config/refTasks override MUST NOT create a busd mirror
//     and MUST NOT be consumed by active turn bus_read.
//  5. Fix #11: Reused ACP session receives [Owner Presence: sleeping ...] in Prompt once per UpdatedAt,
//     does NOT repeat when unchanged, suppresses duplicate hook-check, and re-delivers when UpdatedAt advances.
func TestDeltaWatermarksOverriddenQueueEditAndReusedPresence(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	env := setupMultiProjectBus(t)

	// --- Part 1: Fix #11 (Reused ACP session Owner Presence delivery & dedup) ---
	code, raw := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", map[string]any{
		"title":   "Presence & Delta Task",
		"goal":    "Turn 1 online",
		"adapter": "codex",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create task = %d: %s", code, string(raw))
	}
	var task protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &task)
	df1 := env.waitDispatchForTask(t, task.Task.TaskID, 5*time.Second)
	if strings.Contains(df1.Prompt, "[Owner Presence:") || strings.Contains(df1.SystemPromptAppend, "[Owner Presence:") {
		t.Fatalf("expected no Owner Presence while online, got prompt=%q sys=%q", df1.Prompt, df1.SystemPromptAppend)
	}
	finishAttemptWithReply(t, env, df1, "prov_codex_1", "A1 codex done", protocol.AttemptSucceeded)

	// Switch Owner to sleeping -> Turn 2 reuses SAME codex session (df2.WBSessionID == df1.WBSessionID) ->
	// MUST inject [Owner Presence: sleeping — back at 08:00] directly into Prompt AND keep SystemPromptAppend baseline!
	code, raw = env.doAPI(t, http.MethodPut, "/api/v1/bus/presence", map[string]any{
		"status": "sleeping",
		"note":   "back at 08:00",
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("set sleeping = %d: %s", code, string(raw))
	}
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+task.Task.TaskID+"/followup", map[string]any{
		"message": "Turn 2 reused session",
		"mode":    "queue",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("followup turn 2 = %d: %s", code, string(raw))
	}
	df2 := env.waitDispatchForTask(t, task.Task.TaskID, 5*time.Second)
	if df2.WBSessionID != df1.WBSessionID || df2.ProviderSessionID != "prov_codex_1" {
		t.Fatalf("expected Turn 2 to reuse codex session %s/prov_codex_1, got %s/%s", df1.WBSessionID, df2.WBSessionID, df2.ProviderSessionID)
	}
	if !strings.Contains(df2.Prompt, "[Owner Presence: sleeping — back at 08:00]") {
		t.Fatalf("expected reused session Turn 2 Prompt to contain Owner Presence prefix, got:\n%s", df2.Prompt)
	}
	if !strings.Contains(df2.SystemPromptAppend, "[Owner Presence: sleeping — back at 08:00]") {
		t.Fatalf("expected SystemPromptAppend baseline preserved, got:\n%s", df2.SystemPromptAppend)
	}
	// Mid-turn hook-check during Turn 2 MUST NOT repeat the already-seen sleeping reminder.
	code, raw = env.doRunnerDelegate(t, "bus-hook-check", map[string]any{
		"callerTaskId":    task.Task.TaskID,
		"callerAttemptId": df2.AttemptID,
	})
	if code != http.StatusOK || strings.Contains(string(raw), "Owner Presence") {
		t.Fatalf("expected mid-turn hook-check not to duplicate Owner Presence, got %d: %s", code, string(raw))
	}

	// --- Part 2: Fix #10 (Edit overridden queued input MUST NOT create busd mirror or allow bus_read consumption) ---
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+task.Task.TaskID+"/followup", map[string]any{
		"message": "Switch to claude with override",
		"mode":    "queue",
		"adapter": "claude",
	}, nil)
	if code != http.StatusAccepted {
		t.Fatalf("queue overridden followup = %d: %s", code, string(raw))
	}
	var queuedOverride protocol.FollowupTaskResponse
	_ = json.Unmarshal(raw, &queuedOverride)
	if queuedOverride.PendingInputID == "" {
		t.Fatalf("expected PendingInputID for overridden queued followup, got: %s", string(raw))
	}
	// Edit body of the overridden queued input via PATCH /queue/{inputId}.
	code, raw = env.doAPI(t, http.MethodPatch, "/api/tasks/"+task.Task.TaskID+"/queue/"+queuedOverride.PendingInputID, map[string]any{
		"body": "Edited body still targeting claude",
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("patch overridden queue input = %d: %s", code, string(raw))
	}
	// Verify busd has ZERO unread mirrors on task AND active Turn 2 bus-read does NOT consume it!
	peekDuring, err := env.srv.BusBridge().PeekUnreadMessages(ctx, "task:"+task.Task.TaskID, 20)
	if err != nil || len(peekDuring.Messages) != 0 {
		t.Fatalf("editing overridden queued input MUST NOT create busd mirror, got %+v err=%v", peekDuring.Messages, err)
	}
	code, raw = env.doRunnerDelegate(t, "bus-read", map[string]any{
		"callerTaskId":    task.Task.TaskID,
		"callerAttemptId": df2.AttemptID,
	})
	if code != http.StatusOK || strings.Contains(string(raw), "Edited body still targeting claude") {
		t.Fatalf("active codex turn bus-read must not consume claude-overridden queued input, got %d: %s", code, string(raw))
	}
	piStill, err := env.st.GetPendingInput(ctx, task.Task.TaskID, queuedOverride.PendingInputID)
	if err != nil || piStill.State != protocol.PendingInputQueued {
		t.Fatalf("overridden queued input must remain queued, got %+v err=%v", piStill, err)
	}

	// Finish Turn 2 -> Turn 3 auto-drains the queued claude input (B3)!
	finishAttemptWithReply(t, env, df2, "prov_codex_1", "A2 codex done", protocol.AttemptSucceeded)
	dfB3 := env.waitDispatchForTask(t, task.Task.TaskID, 5*time.Second)
	if dfB3.Adapter != protocol.AdapterClaude || !strings.Contains(dfB3.Prompt, "Edited body still targeting claude") {
		t.Fatalf("expected Turn 3 to drain edited claude followup, got adapter=%s prompt=%q", dfB3.Adapter, dfB3.Prompt)
	}
	finishAttemptWithReply(t, env, dfB3, "prov_claude_1", "B3 claude secret discovery", protocol.AttemptSucceeded)

	// Switch back to codex for Turn 4 (reuses codex session, unchanged sleeping presence -> NO repeat Owner Presence in Prompt!).
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+task.Task.TaskID+"/followup", map[string]any{
		"message": "Turn 4 back to codex",
		"mode":    "queue",
		"adapter": "codex",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("followup turn 4 = %d: %s", code, string(raw))
	}
	dfA4 := env.waitDispatchForTask(t, task.Task.TaskID, 5*time.Second)
	if strings.Contains(dfA4.Prompt, "[Owner Presence:") {
		t.Fatalf("expected unchanged Owner Presence NOT to repeat on Turn 4, got:\n%s", dfA4.Prompt)
	}
	if !strings.Contains(dfA4.Prompt, "B3 claude secret discovery") {
		t.Fatalf("expected Turn 4 codex to receive B3 claude delta, got:\n%s", dfA4.Prompt)
	}
	finishAttemptWithReply(t, env, dfA4, "prov_codex_1", "A4 codex done", protocol.AttemptSucceeded)

	// Update Owner Presence to away -> Turn 5 on reused codex session MUST deliver new presence!
	code, raw = env.doAPI(t, http.MethodPut, "/api/v1/bus/presence", map[string]any{
		"status": "away",
		"note":   "lunch break",
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("set away = %d: %s", code, string(raw))
	}
	// Reset back to online after verifying Turn 5 so subsequent delta checks are uncluttered.
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+task.Task.TaskID+"/followup", map[string]any{
		"message": "Turn 5 sees away",
		"mode":    "queue",
		"adapter": "codex",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("followup turn 5 = %d: %s", code, string(raw))
	}
	dfA5 := env.waitDispatchForTask(t, task.Task.TaskID, 5*time.Second)
	if !strings.Contains(dfA5.Prompt, "[Owner Presence: away — lunch break]") {
		t.Fatalf("expected Turn 5 reused session to receive updated away presence, got:\n%s", dfA5.Prompt)
	}
	finishAttemptWithReply(t, env, dfA5, "prov_codex_1", "A5 done", protocol.AttemptSucceeded)
	_, _ = env.doAPI(t, http.MethodPut, "/api/v1/bus/presence", map[string]any{"status": "online"}, nil)

	// --- Part 3: Fix #9a (Legacy DB backfill + removing legacyMax does NOT skip interposing B3 between A2 and A5) ---
	// Simulate a DB without the context cursor backfill: zero out last_synced_attempt_no, zero out prompt_dispatched, delete backfill marker, reopen DB.
	if _, err := env.st.WriteDB().ExecContext(ctx, `UPDATE agent_sessions SET last_synced_attempt_no = 0 WHERE wb_session_id = ?`, df1.WBSessionID); err != nil {
		t.Fatalf("reset last_synced: %v", err)
	}
	if _, err := env.st.WriteDB().ExecContext(ctx, `UPDATE attempts SET prompt_dispatched = 0 WHERE task_id = ?`, task.Task.TaskID); err != nil {
		t.Fatalf("reset prompt_dispatched: %v", err)
	}
	if _, err := env.st.WriteDB().ExecContext(ctx, `DELETE FROM hub_settings WHERE key = 'post_v7_prompt_dispatched_backfill_v1'`); err != nil {
		t.Fatalf("clear backfill marker: %v", err)
	}
	reopened, err := store.Open(ctx, filepath.Join(env.dataDir, "orbit.db"))
	if err != nil {
		t.Fatalf("reopen store for migration backfill: %v", err)
	}
	_ = reopened.Close()

	var backfilledCnt int
	if err := env.st.ReadDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM attempts WHERE task_id = ? AND prompt_dispatched = 1`, task.Task.TaskID).Scan(&backfilledCnt); err != nil || backfilledCnt < 5 {
		t.Fatalf("expected migration backfill to mark all 5 succeeded attempts prompt_dispatched=1, got %d (err=%v)", backfilledCnt, err)
	}

	// Next turn A6 on codex with user prose literally mentioning "<cross_adapter_delta" MUST STILL inject B3 (Fix #9a + #9c)!
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+task.Task.TaskID+"/followup", map[string]any{
		"message": "Please explain how <cross_adapter_delta> works in Orbit",
		"mode":    "queue",
		"adapter": "codex",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("followup turn 6 = %d: %s", code, string(raw))
	}
	dfA6 := env.waitDispatchForTask(t, task.Task.TaskID, 5*time.Second)
	if !strings.Contains(dfA6.Prompt, "<cross_adapter_delta task_id=") || !strings.Contains(dfA6.Prompt, "B3 claude secret discovery") {
		t.Fatalf("expected A6 (after legacy backfill & literal <cross_adapter_delta prose) to inject interposing B3, got:\n%s", dfA6.Prompt)
	}
	if strings.Contains(dfA6.Prompt, "A1 codex done") || strings.Contains(dfA6.Prompt, "A4 codex done") {
		t.Fatalf("expected own codex turns A1/A4 excluded from delta, got:\n%s", dfA6.Prompt)
	}
	finishAttemptWithReply(t, env, dfA6, "prov_codex_1", "A6 done", protocol.AttemptSucceeded)

	// --- Part 4: Fix #9b (promptNotDelivered=true resets prompt_dispatched=0 and does NOT advance watermark) ---
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+task.Task.TaskID+"/followup", map[string]any{
		"message": "Turn 7 claude fails before delivery",
		"mode":    "queue",
		"adapter": "claude",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("followup turn 7 = %d: %s", code, string(raw))
	}
	dfB7 := env.waitDispatchForTask(t, task.Task.TaskID, 5*time.Second)
	now := time.Now().UnixMilli()
	sendRunnerJSON(t, ctx, env.runnerConn, protocol.AttemptOutboxBatchFrame{
		Type:       protocol.RunnerMsgOutboxBatch,
		AttemptID:  dfB7.AttemptID,
		LeaseToken: dfB7.LeaseToken,
		Items: []protocol.OutboxItem{
			{
				OutboxSeq: 1,
				EventID:   "evt_run_" + dfB7.AttemptID,
				FrameType: protocol.OutboxFrameState,
				Payload:   map[string]any{"state": string(protocol.AttemptRunning), "providerSessionId": "prov_claude_1"},
				TS:        now,
			},
			{
				OutboxSeq: 2,
				EventID:   "evt_fail_" + dfB7.AttemptID,
				FrameType: protocol.OutboxFrameState,
				Payload: map[string]any{
					"state":              string(protocol.AttemptFailed),
					"errorCode":          "ACP_PROMPT_FAILED",
					"errorDetail":        "immediate disconnect",
					"promptNotDelivered": true,
				},
				TS: now + 5,
			},
		},
	})
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if att, err := env.st.GetAttemptRecord(ctx, dfB7.AttemptID); err == nil && att.State == protocol.AttemptFailed {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	attB7, err := env.st.GetAttemptRecord(ctx, dfB7.AttemptID)
	if err != nil || attB7.PromptDispatched {
		t.Fatalf("expected promptNotDelivered=true to reset prompt_dispatched=0, got %+v err=%v", attB7, err)
	}
	var claudeWatermark int
	_ = env.st.ReadDB().QueryRowContext(ctx, `SELECT last_synced_attempt_no FROM agent_sessions WHERE wb_session_id = ?`, dfB7.WBSessionID).Scan(&claudeWatermark)
	if claudeWatermark >= attB7.AttemptNo {
		t.Fatalf("expected claude session watermark NOT to advance on promptNotDelivered=true (attNo=%d), got %d", attB7.AttemptNo, claudeWatermark)
	}

	// --- Part 5: Fix #9c (Idle fork_new_session initializes last_synced_attempt_no = max(attempt_no)) ---
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+task.Task.TaskID+"/followup", map[string]any{
		"message": "Fresh start via fork_new_session",
		"mode":    "fork_new_session",
		"adapter": "agy",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("fork_new_session = %d: %s", code, string(raw))
	}
	dfFork8 := env.waitDispatchForTask(t, task.Task.TaskID, 5*time.Second)
	if strings.Contains(dfFork8.Prompt, "<cross_adapter_delta") {
		t.Fatalf("idle fork_new_session MUST NOT pull old turns into fresh session, got:\n%s", dfFork8.Prompt)
	}
	var forkWatermark int
	_ = env.st.ReadDB().QueryRowContext(ctx, `SELECT last_synced_attempt_no FROM agent_sessions WHERE wb_session_id = ?`, dfFork8.WBSessionID).Scan(&forkWatermark)
	if forkWatermark != 7 {
		t.Fatalf("expected fork_new_session agent_session watermark initialized to max existing attempt_no=7, got %d", forkWatermark)
	}
	finishAttemptWithReply(t, env, dfFork8, "prov_agy_fresh", "fresh ok", protocol.AttemptSucceeded)
}

func TestSessionResetExcludesPriorHistoryOnAdapterSwitch(t *testing.T) {
	t.Parallel()
	env := setupLightMultiProjectHub(t)
	col := newDispatchCollector(env)

	code, raw := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title:   "Primary Task",
		Goal:    "Initial parent turn",
		Adapter: protocol.AdapterAgy,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create task = %d: %s", code, string(raw))
	}
	var taskA protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &taskA)
	dfA1 := col.waitTask(t, taskA.Task.TaskID, 5*time.Second)

	finishAttemptWithReply(t, env, dfA1, "prov_a_1", "ran ok", protocol.AttemptSucceeded)
	// ForceNewSession advances tasks.delta_floor_attempt_no so switching to a 2nd adapter
	//        does NOT pull pre-reset history!
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+taskA.Task.TaskID+"/followup", protocol.FollowupTaskRequest{
		Message: "Fresh session after reset",
		Mode:    protocol.FollowupModeForkNewSession,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("fork_new_session = %d: %s", code, string(raw))
	}
	dfReset := col.waitTask(t, taskA.Task.TaskID, 5*time.Second)
	finishAttemptWithReply(t, env, dfReset, "prov_a_fresh", "POST_RESET_ONLY_CONTENT", protocol.AttemptSucceeded)

	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+taskA.Task.TaskID+"/followup", protocol.FollowupTaskRequest{
		Message: "Switch to codex after reset",
		Adapter: protocol.AdapterCodex,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("switch to codex = %d: %s", code, string(raw))
	}
	dfCodex := col.waitTask(t, taskA.Task.TaskID, 5*time.Second)
	if strings.Contains(dfCodex.Prompt, "Initial parent turn") || strings.Contains(dfCodex.Prompt, "ran ok") {
		t.Fatalf("expected pre-reset history excluded by delta_floor_attempt_no, got:\n%s", dfCodex.Prompt)
	}
	if !strings.Contains(dfCodex.Prompt, "POST_RESET_ONLY_CONTENT") {
		t.Fatalf("expected post-reset turn included in delta, got:\n%s", dfCodex.Prompt)
	}
}
