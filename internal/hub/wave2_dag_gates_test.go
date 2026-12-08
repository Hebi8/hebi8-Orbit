package hub_test

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

// wave2DispatchCollector buffers all AttemptDispatchFrames from env.dispatches without ever
// dropping frames destined for sibling/reviewer/downstream tasks.
type wave2DispatchCollector struct {
	env *busHubTestEnv
	buf []protocol.AttemptDispatchFrame
}

func newWave2Collector(env *busHubTestEnv) *wave2DispatchCollector {
	return &wave2DispatchCollector{env: env}
}

func (c *wave2DispatchCollector) waitFor(t *testing.T, timeout time.Duration, pred func(protocol.AttemptDispatchFrame) bool, desc string) protocol.AttemptDispatchFrame {
	t.Helper()
	for i, df := range c.buf {
		if pred(df) {
			c.buf = append(c.buf[:i], c.buf[i+1:]...)
			return df
		}
	}
	deadline := time.After(timeout)
	for {
		select {
		case df := <-c.env.dispatches:
			if pred(df) {
				return df
			}
			c.buf = append(c.buf, df)
		case <-deadline:
			t.Fatalf("timed out waiting for dispatch (%s); buffered=%d", desc, len(c.buf))
			return protocol.AttemptDispatchFrame{}
		}
	}
}

func (c *wave2DispatchCollector) waitTask(t *testing.T, taskID string, timeout time.Duration) protocol.AttemptDispatchFrame {
	return c.waitFor(t, timeout, func(df protocol.AttemptDispatchFrame) bool {
		return df.TaskID == taskID
	}, "task="+taskID)
}

func (c *wave2DispatchCollector) assertNoTask(t *testing.T, taskID string, wait time.Duration) {
	t.Helper()
	for _, df := range c.buf {
		if df.TaskID == taskID {
			t.Fatalf("unexpected buffered dispatch on task %s (attempt=%s prompt=%q)", taskID, df.AttemptID, df.Prompt)
		}
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	for {
		select {
		case df := <-c.env.dispatches:
			if df.TaskID == taskID {
				t.Fatalf("unexpected dispatch on task %s (attempt=%s prompt=%q)", taskID, df.AttemptID, df.Prompt)
			}
			c.buf = append(c.buf, df)
		case <-timer.C:
			return
		}
	}
}

func signWebhookBody(secret string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

func postRawWebhook(t *testing.T, baseURL, source string, body []byte, headers map[string]string) (int, []byte) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, baseURL+"/api/hooks/"+source, bytes.NewReader(body))
	if err != nil {
		t.Fatalf("new webhook request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("post webhook: %v", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, raw
}

func TestWave2_Wave1R2PolishItems(t *testing.T) {
	env := setupWave1Env(t)
	col := newWave2Collector(env)
	ctx := context.Background()

	// Create parent + child + peer task for R2 checks.
	code, raw := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title:   "R2 Primary Task",
		Goal:    "Initial R2 turn",
		Adapter: protocol.AdapterAgy,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create task = %d: %s", code, string(raw))
	}
	var taskA protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &taskA)
	dfA1 := col.waitTask(t, taskA.Task.TaskID, 5*time.Second)

	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+taskA.Task.TaskID+"/children", protocol.CreateChildTaskRequest{
		Title:        "R2 Child",
		Goal:         "Child work",
		SettlePolicy: "immediate",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create child = %d: %s", code, string(raw))
	}
	var childC protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &childC)
	dfC1 := col.waitTask(t, childC.Task.TaskID, 5*time.Second)

	// R2 #1: Explicit meta: null in bus-say MUST NOT panic in mergeAuthoritativeBusMeta.
	code, raw = env.doRunnerDelegate(t, "bus-say", map[string]any{
		"callerTaskId":    childC.Task.TaskID,
		"callerAttemptId": dfC1.AttemptID,
		"to":              "@parent",
		"body":            "Null meta resilience check",
		"meta":            nil,
	})
	if code != http.StatusOK {
		t.Fatalf("R2 #1 bus-say with meta:null failed = %d: %s", code, string(raw))
	}
	// Consume that message mid-turn via bus-read so turn_end_unread does not create a stray wake ticket on A.
	code, raw = env.doRunnerDelegate(t, "bus-read", map[string]any{
		"callerTaskId":    taskA.Task.TaskID,
		"callerAttemptId": dfA1.AttemptID,
	})
	if code != http.StatusOK || !strings.Contains(string(raw), "Null meta resilience check") {
		t.Fatalf("R2 #1 bus-read null-meta message = %d: %s", code, string(raw))
	}
	finishAttemptWithReply(t, env, dfC1, "prov_c_1", "child done", protocol.AttemptSucceeded)
	finishAttemptWithReply(t, env, dfA1, "prov_a_1", "turn 1 done", protocol.AttemptSucceeded)
	// Drain child completion followup on A.
	dfAChild := col.waitTask(t, taskA.Task.TaskID, 5*time.Second)
	finishAttemptWithReply(t, env, dfAChild, "prov_a_1", "ack child", protocol.AttemptSucceeded)

	// R2 #2: Slash command (/compact) skips [Owner Presence: ...] and does NOT mark presence seen;
	//        preparing failure BEFORE AttemptRunning also does NOT consume session presence reminder!
	code, raw = env.doAPI(t, http.MethodPut, "/api/v1/bus/presence", map[string]any{
		"status": "sleeping",
		"note":   "overnight",
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("set sleeping presence = %d: %s", code, string(raw))
	}

	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+taskA.Task.TaskID+"/followup", protocol.FollowupTaskRequest{
		Message: "/compact",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("followup /compact = %d: %s", code, string(raw))
	}
	dfCompact := col.waitTask(t, taskA.Task.TaskID, 5*time.Second)
	if !strings.HasPrefix(dfCompact.Prompt, "/compact") || strings.Contains(dfCompact.Prompt, "[Owner Presence:") {
		t.Fatalf("R2 #2 expected /compact to remain first word without presence prefix, got: %q", dfCompact.Prompt)
	}
	finishAttemptWithReply(t, env, dfCompact, "prov_a_1", "compacted", protocol.AttemptSucceeded)

	// Next normal prompt on SAME session MUST include [Owner Presence: ...],
	// then fail in preparing (BEFORE AttemptRunning) with promptNotDelivered=true!
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+taskA.Task.TaskID+"/followup", protocol.FollowupTaskRequest{
		Message: "Normal turn that fails in preparing",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("followup prep-fail = %d: %s", code, string(raw))
	}
	dfPrepFail := col.waitTask(t, taskA.Task.TaskID, 5*time.Second)
	if !strings.Contains(dfPrepFail.Prompt, "[Owner Presence: sleeping") {
		t.Fatalf("R2 #2 expected presence prefix after /compact, got: %q", dfPrepFail.Prompt)
	}
	now := time.Now().UnixMilli()
	sendRunnerJSON(t, ctx, env.runnerConn, protocol.AttemptOutboxBatchFrame{
		Type:       protocol.RunnerMsgOutboxBatch,
		AttemptID:  dfPrepFail.AttemptID,
		LeaseToken: dfPrepFail.LeaseToken,
		Items: []protocol.OutboxItem{
			{
				OutboxSeq: 1,
				EventID:   "evt_prep_" + dfPrepFail.AttemptID,
				FrameType: protocol.OutboxFrameState,
				Payload:   map[string]any{"state": string(protocol.AttemptPreparing)},
				TS:        now,
			},
			{
				OutboxSeq: 2,
				EventID:   "evt_cancel_" + dfPrepFail.AttemptID,
				FrameType: protocol.OutboxFrameState,
				Payload: map[string]any{
					"state":              string(protocol.AttemptCancelled),
					"errorDetail":        "cancelled before prompt",
					"promptNotDelivered": true,
				},
				TS: now + 1,
			},
		},
	})
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		att, err := env.st.GetAttemptRecord(ctx, dfPrepFail.AttemptID)
		if err == nil && att.State == protocol.AttemptCancelled {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}

	// R2 #3 check: AttemptCancelled with promptNotDelivered=true MUST NOT advance last_synced_attempt_no!
	var syncedBefore int
	if err := env.st.ReadDB().QueryRowContext(ctx, `SELECT last_synced_attempt_no FROM agent_sessions WHERE wb_session_id = ?`, dfPrepFail.WBSessionID).Scan(&syncedBefore); err != nil {
		t.Fatalf("query last_synced_attempt_no: %v", err)
	}
	attPrepRec, _ := env.st.GetAttemptRecord(ctx, dfPrepFail.AttemptID)
	if syncedBefore >= attPrepRec.AttemptNo {
		t.Fatalf("R2 #3 expected last_synced_attempt_no < cancelled undelivered attempt_no (%d), got %d", attPrepRec.AttemptNo, syncedBefore)
	}

	// Next turn on SAME session MUST STILL get [Owner Presence: sleeping] because dfPrepFail never entered running!
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+taskA.Task.TaskID+"/followup", protocol.FollowupTaskRequest{
		Message: "Retry normal turn after preparing cancel",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("followup retry = %d: %s", code, string(raw))
	}
	dfRunOK := col.waitTask(t, taskA.Task.TaskID, 5*time.Second)
	if !strings.Contains(dfRunOK.Prompt, "[Owner Presence: sleeping") {
		t.Fatalf("R2 #2 expected presence prefix to survive preparing failure, got: %q", dfRunOK.Prompt)
	}
	finishAttemptWithReply(t, env, dfRunOK, "prov_a_1", "ran ok", protocol.AttemptSucceeded)

	// Once dfRunOK entered running, a subsequent turn on SAME session MUST NOT repeat presence!
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+taskA.Task.TaskID+"/followup", protocol.FollowupTaskRequest{
		Message: "Second turn after confirmed running",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("followup after running = %d: %s", code, string(raw))
	}
	dfAfterRun := col.waitTask(t, taskA.Task.TaskID, 5*time.Second)
	if strings.Contains(dfAfterRun.Prompt, "[Owner Presence:") {
		t.Fatalf("R2 #2 expected presence NOT repeated after confirmed running, got: %q", dfAfterRun.Prompt)
	}

	// R2 #3 (Lease expiry): expire dfAfterRun with 0 message_batch -> MUST NOT advance last_synced_attempt_no!
	attExpRec, _ := env.st.GetAttemptRecord(ctx, dfAfterRun.AttemptID)
	past := time.Now().Add(-2 * time.Minute).UnixMilli()
	if _, err := env.st.WriteDB().ExecContext(ctx, `UPDATE attempts SET lease_expires_at = ? WHERE attempt_id = ?`, past, dfAfterRun.AttemptID); err != nil {
		t.Fatalf("backdate lease: %v", err)
	}
	if _, _, err := env.st.ScanExpiredAttempts(ctx, time.Now().UnixMilli()); err != nil {
		t.Fatalf("ScanExpiredAttempts: %v", err)
	}
	var syncedAfterExp int
	if err := env.st.ReadDB().QueryRowContext(ctx, `SELECT last_synced_attempt_no FROM agent_sessions WHERE wb_session_id = ?`, dfAfterRun.WBSessionID).Scan(&syncedAfterExp); err != nil {
		t.Fatalf("query watermark after expire: %v", err)
	}
	if syncedAfterExp >= attExpRec.AttemptNo {
		t.Fatalf("R2 #3 expected undelivered lease expiry NOT to advance watermark to %d, got %d", attExpRec.AttemptNo, syncedAfterExp)
	}

	// Reset presence to online before R2 #4/#5/#6.
	_, _ = env.doAPI(t, http.MethodPut, "/api/v1/bus/presence", map[string]any{"status": "online"}, nil)

	// R2 #4: ForceNewSession advances tasks.delta_floor_attempt_no so switching to a 2nd adapter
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
	if strings.Contains(dfCodex.Prompt, "Initial R2 turn") || strings.Contains(dfCodex.Prompt, "ran ok") {
		t.Fatalf("R2 #4 expected pre-reset history excluded by delta_floor_attempt_no, got:\n%s", dfCodex.Prompt)
	}
	if !strings.Contains(dfCodex.Prompt, "POST_RESET_ONLY_CONTENT") {
		t.Fatalf("R2 #4 expected post-reset turn included in delta, got:\n%s", dfCodex.Prompt)
	}

	// R2 #5: bus_read historical msg_id MUST NOT re-raise auto_hop_count; bus_wake receipt suppresses duplicate unread read!
	// Start childC turn first (human followup resets hop=0), then raise childC hop to 3 -> bus-say to running taskA carries hop=4!
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+childC.Task.TaskID+"/followup", protocol.FollowupTaskRequest{
		Message: "Send hop4 message",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("followup childC = %d: %s", code, string(raw))
	}
	dfC2 := col.waitTask(t, childC.Task.TaskID, 5*time.Second)
	if err := env.st.RaiseTaskAutoHopCount(ctx, childC.Task.TaskID, 3, "trc_r2_hop"); err != nil {
		t.Fatalf("RaiseTaskAutoHopCount: %v", err)
	}
	code, raw = env.doRunnerDelegate(t, "bus-say", map[string]any{
		"callerTaskId":    childC.Task.TaskID,
		"callerAttemptId": dfC2.AttemptID,
		"to":              "@parent",
		"body":            "High-hop msg for R2 #5",
	})
	if code != http.StatusOK {
		t.Fatalf("bus-say hop4 = %d: %s", code, string(raw))
	}
	var sayHopResp struct {
		Message struct {
			MsgID string `json:"msg_id"`
		} `json:"message"`
	}
	_ = json.Unmarshal(raw, &sayHopResp)

	// Read once while A is running (dfCodex) -> marks unread->read (marked_read_ids includes MsgID) -> A hop becomes 4.
	code, raw = env.doRunnerDelegate(t, "bus-read", map[string]any{
		"callerTaskId":    taskA.Task.TaskID,
		"callerAttemptId": dfCodex.AttemptID,
	})
	if code != http.StatusOK {
		t.Fatalf("bus-read #1 = %d: %s", code, string(raw))
	}
	bctx1, _ := env.st.GetTaskBusContext(ctx, taskA.Task.TaskID)
	if bctx1.AutoHopCount != 4 {
		t.Fatalf("expected taskA auto_hop_count=4 after first unread read, got %d", bctx1.AutoHopCount)
	}

	// Simulate human reset of taskA's auto_hop_count to 0, then re-read SAME historical msg_id via Claim Check!
	if _, err := env.st.WriteDB().ExecContext(ctx, `UPDATE tasks SET auto_hop_count = 0 WHERE task_id = ?`, taskA.Task.TaskID); err != nil {
		t.Fatalf("reset hop: %v", err)
	}
	code, raw = env.doRunnerDelegate(t, "bus-read", map[string]any{
		"callerTaskId":    taskA.Task.TaskID,
		"callerAttemptId": dfCodex.AttemptID,
		"msg_id":          sayHopResp.Message.MsgID,
	})
	if code != http.StatusOK {
		t.Fatalf("bus-read historical msg_id = %d: %s", code, string(raw))
	}
	bctx2, _ := env.st.GetTaskBusContext(ctx, taskA.Task.TaskID)
	if bctx2.AutoHopCount != 0 {
		t.Fatalf("R2 #5 historical bus_read(msg_id) MUST NOT re-raise auto_hop_count, got %d", bctx2.AutoHopCount)
	}

	// Simulate AckWakeSubset transient failure: send unread msg M2 to A, record it in pa_action_receipts(action='bus_wake'),
	// then call default bus-read -> M2 MUST NOT be returned as duplicate unread, while explicit bus_read(msg_id=M2) works!
	code, raw = env.doRunnerDelegate(t, "bus-say", map[string]any{
		"callerTaskId":    childC.Task.TaskID,
		"callerAttemptId": dfC2.AttemptID,
		"to":              "@parent",
		"body":            "Already delivered by wake receipt",
	})
	if code != http.StatusOK {
		t.Fatalf("bus-say M2 = %d: %s", code, string(raw))
	}
	var sayM2 struct {
		Message struct {
			MsgID string `json:"msg_id"`
		} `json:"message"`
	}
	_ = json.Unmarshal(raw, &sayM2)
	rcptJSON, _ := json.Marshal(map[string]any{
		"ticketId":       "tkt_fake_ack_fail",
		"taskId":         taskA.Task.TaskID,
		"consumedMsgIds": []string{sayM2.Message.MsgID},
		"hasExplicitSet": true,
	})
	if _, err := env.st.WriteDB().ExecContext(ctx, `
		INSERT INTO pa_action_receipts (idempotency_key, action, param_hash, result_json, created_at)
		VALUES (?, 'bus_wake', ?, ?, ?)
	`, "bus_wake:tkt_fake_ack_fail", dfCodex.AttemptID, string(rcptJSON), time.Now().UnixMilli()); err != nil {
		t.Fatalf("insert synthetic bus_wake receipt: %v", err)
	}
	code, raw = env.doRunnerDelegate(t, "bus-read", map[string]any{
		"callerTaskId":    taskA.Task.TaskID,
		"callerAttemptId": dfCodex.AttemptID,
	})
	if code != http.StatusOK {
		t.Fatalf("bus-read default = %d: %s", code, string(raw))
	}
	if strings.Contains(string(raw), "Already delivered by wake receipt") {
		t.Fatalf("R2 #5 expected default bus_read to suppress message already committed in bus_wake receipt, got: %s", string(raw))
	}
	code, raw = env.doRunnerDelegate(t, "bus-read", map[string]any{
		"callerTaskId":    taskA.Task.TaskID,
		"callerAttemptId": dfCodex.AttemptID,
		"msg_id":          sayM2.Message.MsgID,
	})
	if code != http.StatusOK || !strings.Contains(string(raw), "Already delivered by wake receipt") {
		t.Fatalf("R2 #5 expected explicit Claim Check bus_read(msg_id) to still return full body, got %d: %s", code, string(raw))
	}

	// R2 #6: @all writes workspace:announcements:top (isolated from child subscribed to workspace:announcements),
	//        @alls writes workspace:announcements, AND auto-subscribe uses create_if_missing: true!
	finishAttemptWithReply(t, env, dfCodex, "prov_codex_1", "idle A", protocol.AttemptSucceeded)
	// Subscribe idle taskA explicitly to workspace:announcements:top with custom wake_mode="match" & wake_filter="critical".
	code, raw = env.doAPI(t, http.MethodPost, "/api/v1/bus/subscribe", map[string]any{
		"action":      "subscribe",
		"task_id":     taskA.Task.TaskID,
		"topic_id":    "workspace:announcements:top",
		"wake_mode":   "match",
		"wake_filter": "critical",
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("subscribe A to top announcements = %d: %s", code, string(raw))
	}
	// Subscribe childC to workspace:announcements.
	code, raw = env.doRunnerDelegate(t, "bus-subscribe", map[string]any{
		"callerTaskId":    childC.Task.TaskID,
		"callerAttemptId": dfC2.AttemptID,
		"action":          "subscribe",
		"topic_id":        "workspace:announcements",
		"wake_mode":       "never",
	})
	if code != http.StatusOK {
		t.Fatalf("subscribe childC to workspace:announcements = %d: %s", code, string(raw))
	}
	// Send silent @all broadcast -> writes workspace:announcements:top ONLY!
	code, raw = env.doAPI(t, http.MethodPost, "/api/v1/bus/say", map[string]any{
		"to":   "@all",
		"body": "TOP_LEVEL_SECRET_ANNOUNCEMENT",
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("silent @all = %d: %s", code, string(raw))
	}
	if !strings.Contains(string(raw), `"announcement_topic":"workspace:announcements:top"`) {
		t.Fatalf("R2 #6 expected @all to use workspace:announcements:top, got: %s", string(raw))
	}
	// Child C pulling bus_news on workspace:announcements MUST NOT see TOP_LEVEL_SECRET_ANNOUNCEMENT!
	code, raw = env.doRunnerDelegate(t, "bus-news", map[string]any{
		"callerTaskId":    childC.Task.TaskID,
		"callerAttemptId": dfC2.AttemptID,
		"topic_id":        "workspace:announcements",
	})
	if code != http.StatusOK || strings.Contains(string(raw), "TOP_LEVEL_SECRET_ANNOUNCEMENT") {
		t.Fatalf("R2 #6 child session MUST NOT read @all top-only announcement via workspace:announcements, got %d: %s", code, string(raw))
	}
	// Verify taskA's pre-existing subscription wake_mode="match" & wake_filter="critical" was NOT overwritten to "never"!
	code, raw = env.doAPI(t, http.MethodPost, "/api/v1/bus/subscribe", map[string]any{
		"action":  "list",
		"task_id": taskA.Task.TaskID,
	}, nil)
	if code != http.StatusOK || !strings.Contains(string(raw), `"wake_mode":"match"`) || !strings.Contains(string(raw), `"wake_filter":"critical"`) {
		t.Fatalf("R2 #6 create_if_missing MUST preserve user's existing subscription config, got %d: %s", code, string(raw))
	}
	// Send silent @alls -> childC DOES see it on workspace:announcements!
	code, raw = env.doAPI(t, http.MethodPost, "/api/v1/bus/say", map[string]any{
		"to":   "@alls",
		"body": "ALL_SESSIONS_ANNOUNCEMENT",
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("silent @alls = %d: %s", code, string(raw))
	}
	code, raw = env.doRunnerDelegate(t, "bus-news", map[string]any{
		"callerTaskId":    childC.Task.TaskID,
		"callerAttemptId": dfC2.AttemptID,
		"topic_id":        "workspace:announcements",
	})
	if code != http.StatusOK || !strings.Contains(string(raw), "ALL_SESSIONS_ANNOUNCEMENT") {
		t.Fatalf("R2 #6 expected @alls visible on workspace:announcements, got %d: %s", code, string(raw))
	}
	finishAttemptWithReply(t, env, dfC2, "prov_c_1", "done", protocol.AttemptSucceeded)
}

func TestWave2_DirectedWakeupDAGRootLoopAndSerialPipeline(t *testing.T) {
	env := setupWave1Env(t)
	col := newWave2Collector(env)
	ctx := context.Background()

	// 1. Load Hebi8 (_pa) main session and finish one idle turn so it exists in busd.
	code, raw := env.doAPI(t, http.MethodGet, "/api/hebi8/main", nil, nil)
	if code != http.StatusOK {
		t.Fatalf("GET /api/hebi8/main = %d: %s", code, string(raw))
	}
	var hebiMain struct {
		Task protocol.TaskSummary `json:"task"`
	}
	_ = json.Unmarshal(raw, &hebiMain)
	hebiID := hebiMain.Task.TaskID

	// 2. Create two unrelated top-level tasks: verify cross-task bus-say & bus-schedule -> 403 ERR_WAKEUP_PATH_FORBIDDEN!
	code, raw = env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title: "Unrelated Alpha",
		Goal:  "Alpha work",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create alpha = %d: %s", code, string(raw))
	}
	var alpha protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &alpha)
	dfAlpha := col.waitTask(t, alpha.Task.TaskID, 5*time.Second)

	code, raw = env.doAPI(t, http.MethodPost, "/api/projects/billing-app/tasks", protocol.CreateTaskRequest{
		Title: "Unrelated Beta",
		Goal:  "Beta work",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create beta = %d: %s", code, string(raw))
	}
	var beta protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &beta)
	dfBeta := col.waitTask(t, beta.Task.TaskID, 5*time.Second)

	code, raw = env.doRunnerDelegate(t, "bus-say", map[string]any{
		"callerTaskId":    alpha.Task.TaskID,
		"callerAttemptId": dfAlpha.AttemptID,
		"to":              beta.Task.TaskID,
		"body":            "unauthorized cross-project ping",
	})
	if code != http.StatusForbidden || !strings.Contains(string(raw), "ERR_WAKEUP_PATH_FORBIDDEN") {
		t.Fatalf("expected 403 ERR_WAKEUP_PATH_FORBIDDEN for unbound bus-say, got %d: %s", code, string(raw))
	}
	code, raw = env.doRunnerDelegate(t, "bus-schedule", map[string]any{
		"callerTaskId":    alpha.Task.TaskID,
		"callerAttemptId": dfAlpha.AttemptID,
		"action":          "create",
		"target_kind":     "direct",
		"target_id":       beta.Task.TaskID,
		"rule_kind":       "once",
		"delay_sec":       60,
		"body":            "unauthorized schedule",
	})
	if code != http.StatusForbidden || !strings.Contains(string(raw), "ERR_WAKEUP_PATH_FORBIDDEN") {
		t.Fatalf("expected 403 ERR_WAKEUP_PATH_FORBIDDEN for unbound bus-schedule, got %d: %s", code, string(raw))
	}

	// Top-level task calling @root MUST fail with 400 ERR_ROOT_LOOP_LEAF_ONLY.
	code, raw = env.doRunnerDelegate(t, "bus-say", map[string]any{
		"callerTaskId":    alpha.Task.TaskID,
		"callerAttemptId": dfAlpha.AttemptID,
		"to":              "@root",
		"priority":        "urgent",
		"body":            "top-level cannot use @root",
	})
	if code != http.StatusBadRequest || !strings.Contains(string(raw), "ERR_ROOT_LOOP_LEAF_ONLY") {
		t.Fatalf("expected 400 ERR_ROOT_LOOP_LEAF_ONLY, got %d: %s", code, string(raw))
	}
	finishAttemptWithReply(t, env, dfAlpha, "prov_a", "done", protocol.AttemptSucceeded)
	finishAttemptWithReply(t, env, dfBeta, "prov_b", "done", protocol.AttemptSucceeded)

	// 3. Delegated top-level project task from Hebi8 (delegatedByTaskId + notifyUpstream):
	//    parent_task_id MUST stay "" while root_task_id == hebiID!
	code, raw = env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title:             "Hebi8 Delegated Project",
		Goal:              "Execute delegated project work",
		DelegatedByTaskID: hebiID,
		NotifyUpstream:    true,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create delegated top task = %d: %s", code, string(raw))
	}
	var projTask protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &projTask)
	if projTask.Task.ParentTaskID != "" {
		t.Fatalf("v4 invariant violated: Hebi8 delegated project task MUST have empty parentTaskId, got %q", projTask.Task.ParentTaskID)
	}
	if projTask.Task.RootTaskID != hebiID {
		t.Fatalf("expected rootTaskId=%s, got %q", hebiID, projTask.Task.RootTaskID)
	}
	dfProj := col.waitTask(t, projTask.Task.TaskID, 5*time.Second)

	// Spawn leaf child Worker A under projTask -> inherits root_task_id = hebiID!
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+projTask.Task.TaskID+"/children", protocol.CreateChildTaskRequest{
		Title:        "Stage A",
		Role:         "backend",
		Goal:         "Build stage A artifact",
		SettlePolicy: "immediate",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create stage A = %d: %s", code, string(raw))
	}
	var stageA protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &stageA)
	if stageA.Task.RootTaskID != hebiID {
		t.Fatalf("expected child stage A to inherit rootTaskId=%s, got %q", hebiID, stageA.Task.RootTaskID)
	}
	dfStageA := col.waitTask(t, stageA.Task.TaskID, 5*time.Second)

	// Spawn serial downstream child Stage B with after_task_id = stageA -> MUST start queued with NO attempt yet!
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+projTask.Task.TaskID+"/children", protocol.CreateChildTaskRequest{
		Title:        "Stage B",
		Role:         "integrator",
		Goal:         "Integrate stage A output into stage B",
		SettlePolicy: "immediate",
		AfterTaskID:  stageA.Task.TaskID,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create stage B = %d: %s", code, string(raw))
	}
	var stageB protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &stageB)
	if stageB.Attempt != nil || stageB.Task.State != protocol.TaskStateQueued || stageB.Task.AfterTaskID != stageA.Task.TaskID {
		t.Fatalf("expected stage B queued without attempt waiting on stage A, got state=%s attempt=%v after=%q", stageB.Task.State, stageB.Attempt, stageB.Task.AfterTaskID)
	}
	col.assertNoTask(t, stageB.Task.TaskID, 250*time.Millisecond)

	// Finish projTask turn #1 -> fires on_terminal_once delegation edge to Hebi8 ONCE, and makes projTask idle.
	finishAttemptWithReply(t, env, dfProj, "prov_proj_1", "waiting on pipeline", protocol.AttemptSucceeded)
	dfHebiDeleg := col.waitTask(t, hebiID, 5*time.Second)
	if !strings.Contains(dfHebiDeleg.Prompt, "Orbit 委派任务已完成") || !strings.Contains(dfHebiDeleg.Prompt, projTask.Task.TaskID) {
		t.Fatalf("expected Hebi8 to receive delegation completion wakeup for %s, got:\n%s", projTask.Task.TaskID, dfHebiDeleg.Prompt)
	}
	finishAttemptWithReply(t, env, dfHebiDeleg, "prov_hebi_1", "noted delegation", protocol.AttemptSucceeded)

	// While Stage A has active outgoing pipeline edge, normal @parent bus-say MUST NOT wake idle parent!
	code, raw = env.doRunnerDelegate(t, "bus-say", map[string]any{
		"callerTaskId":    stageA.Task.TaskID,
		"callerAttemptId": dfStageA.AttemptID,
		"to":              "@parent",
		"priority":        "normal",
		"body":            "Normal progress under active pipeline",
	})
	if code != http.StatusOK {
		t.Fatalf("stageA normal @parent = %d: %s", code, string(raw))
	}
	col.assertNoTask(t, projTask.Task.TaskID, 350*time.Millisecond)

	// Leaf @root with priority=normal MUST fail with 400 ERR_ROOT_LOOP_REQUIRES_URGENT.
	code, raw = env.doRunnerDelegate(t, "bus-say", map[string]any{
		"callerTaskId":    stageA.Task.TaskID,
		"callerAttemptId": dfStageA.AttemptID,
		"to":              "@root",
		"priority":        "normal",
		"body":            "non-urgent root ping",
	})
	if code != http.StatusBadRequest || !strings.Contains(string(raw), "ERR_ROOT_LOOP_REQUIRES_URGENT") {
		t.Fatalf("expected 400 ERR_ROOT_LOOP_REQUIRES_URGENT, got %d: %s", code, string(raw))
	}

	// Leaf @root with priority=urgent MUST wake Hebi8 (root) immediately AND activate bidirectional root_return edge!
	code, raw = env.doRunnerDelegate(t, "bus-say", map[string]any{
		"callerTaskId":    stageA.Task.TaskID,
		"callerAttemptId": dfStageA.AttemptID,
		"to":              "@root",
		"priority":        "urgent",
		"body":            "EMERGENCY_API_KEY_MISSING_ON_LEAF",
	})
	if code != http.StatusOK {
		t.Fatalf("leaf urgent @root = %d: %s", code, string(raw))
	}
	dfHebiUrgent := col.waitTask(t, hebiID, 5*time.Second)
	if !strings.Contains(dfHebiUrgent.Prompt, "EMERGENCY_API_KEY_MISSING_ON_LEAF") {
		t.Fatalf("expected Hebi8 to wake with urgent leaf alert, got:\n%s", dfHebiUrgent.Prompt)
	}
	// Verify root_return edge exists in wakeup_edges (Hebi8 -> stageA bidirectional)!
	hasReturn, err := env.st.HasActiveWakeupPath(ctx, hebiID, stageA.Task.TaskID)
	if err != nil || !hasReturn {
		t.Fatalf("expected active bidirectional root_return edge Hebi8 -> stageA, got has=%v err=%v", hasReturn, err)
	}
	finishAttemptWithReply(t, env, dfHebiUrgent, "prov_hebi_1", "acknowledged emergency", protocol.AttemptSucceeded)

	// Finish Stage A -> MUST NOT wake Parent directly, MUST launch Stage B with Stage A's summary!
	finishAttemptWithReply(t, env, dfStageA, "prov_stage_a", "STAGE_A_SCHEMA_READY", protocol.AttemptSucceeded)
	dfStageB := col.waitTask(t, stageB.Task.TaskID, 5*time.Second)
	if !strings.Contains(dfStageB.Prompt, "STAGE_A_SCHEMA_READY") || !strings.Contains(dfStageB.Prompt, "Integrate stage A output into stage B") {
		t.Fatalf("expected stage B prompt to include predecessor summary and own goal, got:\n%s", dfStageB.Prompt)
	}
	col.assertNoTask(t, projTask.Task.TaskID, 350*time.Millisecond)

	// Finish Stage B -> NOW Parent projTask wakes!
	finishAttemptWithReply(t, env, dfStageB, "prov_stage_b", "STAGE_B_INTEGRATED", protocol.AttemptSucceeded)
	dfProj2 := col.waitTask(t, projTask.Task.TaskID, 5*time.Second)
	if !strings.Contains(dfProj2.Prompt, "STAGE_B_INTEGRATED") {
		t.Fatalf("expected parent to wake with Stage B completion, got:\n%s", dfProj2.Prompt)
	}

	// 4. Serial pipeline failure cascade: Stage C fails -> queued Stage D MUST be cancelled automatically!
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+projTask.Task.TaskID+"/children", protocol.CreateChildTaskRequest{
		Title:        "Stage C",
		Goal:         "Failing stage C",
		SettlePolicy: "immediate",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create stage C = %d: %s", code, string(raw))
	}
	var stageC protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &stageC)
	dfStageC := col.waitTask(t, stageC.Task.TaskID, 5*time.Second)

	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+projTask.Task.TaskID+"/children", protocol.CreateChildTaskRequest{
		Title:        "Stage D",
		Goal:         "Downstream stage D",
		SettlePolicy: "immediate",
		AfterTaskID:  stageC.Task.TaskID,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create stage D = %d: %s", code, string(raw))
	}
	var stageD protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &stageD)

	finishAttemptWithReply(t, env, dfProj2, "prov_proj_1", "waiting C->D", protocol.AttemptSucceeded)
	finishAttemptWithReply(t, env, dfStageC, "prov_stage_c", "stage C crashed", protocol.AttemptFailed)

	// Stage D MUST transition to cancelled without ever dispatching, and Parent MUST wake with Stage C failure!
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		td, err := env.st.GetTask(ctx, stageD.Task.TaskID)
		if err == nil && td.State == protocol.TaskStateCancelled {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	td, _ := env.st.GetTask(ctx, stageD.Task.TaskID)
	if td.State != protocol.TaskStateCancelled {
		t.Fatalf("expected downstream Stage D to be cancelled after Stage C failed, got state=%s", td.State)
	}
	dfProj3 := col.waitTask(t, projTask.Task.TaskID, 5*time.Second)
	if !strings.Contains(dfProj3.Prompt, stageC.Task.TaskID) || !strings.Contains(dfProj3.Prompt, "failed") {
		t.Fatalf("expected parent to wake with Stage C failure, got:\n%s", dfProj3.Prompt)
	}
	finishAttemptWithReply(t, env, dfProj3, "prov_proj_1", "handled failure", protocol.AttemptSucceeded)
	// Delegation edge was on_terminal_once -> MUST NOT fire a second time on Hebi8!
	col.assertNoTask(t, hebiID, 350*time.Millisecond)
}

func TestWave2_FanInBarrierMergeAndFailureShortCircuit(t *testing.T) {
	env := setupWave1Env(t)
	col := newWave2Collector(env)

	// Create parent session P.
	code, raw := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title: "Barrier Parent",
		Goal:  "Spawn 3 parallel workers",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create parent = %d: %s", code, string(raw))
	}
	var parent protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &parent)
	dfP1 := col.waitTask(t, parent.Task.TaskID, 5*time.Second)

	// 1. Spawn 3 parallel workers via Runner delegate spawn (defaults to settle_policy="barrier", barrier_group=dfP1.AttemptID).
	workerIDs := make([]string, 3)
	workerDFs := make([]protocol.AttemptDispatchFrame, 3)
	for i := 0; i < 3; i++ {
		code, raw = env.doRunnerDelegate(t, "spawn", map[string]any{
			"parentTaskId":    parent.Task.TaskID,
			"parentAttemptId": dfP1.AttemptID,
			"title":           fmt.Sprintf("Parallel Worker %d", i+1),
			"role":            fmt.Sprintf("worker-%d", i+1),
			"goal":            fmt.Sprintf("Compute shard %d", i+1),
		})
		if code != http.StatusCreated {
			t.Fatalf("delegate spawn worker %d = %d: %s", i+1, code, string(raw))
		}
		var wResp protocol.CreateTaskResponse
		_ = json.Unmarshal(raw, &wResp)
		if wResp.Task.SettlePolicy != "barrier" || wResp.Task.BarrierGroup != dfP1.AttemptID {
			t.Fatalf("expected agent delegate spawn default barrier (%s), got policy=%q group=%q", dfP1.AttemptID, wResp.Task.SettlePolicy, wResp.Task.BarrierGroup)
		}
		workerIDs[i] = wResp.Task.TaskID
		workerDFs[i] = col.waitTask(t, wResp.Task.TaskID, 5*time.Second)
	}

	// Finish parent turn #1 so parent is idle and ready to wake.
	finishAttemptWithReply(t, env, dfP1, "prov_p_1", "all 3 spawned", protocol.AttemptSucceeded)

	// Finish Worker 1 -> parent MUST NOT wake yet!
	finishAttemptWithReply(t, env, workerDFs[0], "prov_w1", "RESULT_SHARD_1", protocol.AttemptSucceeded)
	col.assertNoTask(t, parent.Task.TaskID, 350*time.Millisecond)

	// Finish Worker 2 -> parent STILL MUST NOT wake yet!
	finishAttemptWithReply(t, env, workerDFs[1], "prov_w2", "RESULT_SHARD_2", protocol.AttemptSucceeded)
	col.assertNoTask(t, parent.Task.TaskID, 350*time.Millisecond)

	// Finish Worker 3 -> parent MUST wake STRICTLY ONCE with ALL 3 results merged!
	finishAttemptWithReply(t, env, workerDFs[2], "prov_w3", "RESULT_SHARD_3", protocol.AttemptSucceeded)
	dfP2 := col.waitTask(t, parent.Task.TaskID, 5*time.Second)
	for i, want := range []string{"RESULT_SHARD_1", "RESULT_SHARD_2", "RESULT_SHARD_3", workerIDs[0], workerIDs[1], workerIDs[2]} {
		if !strings.Contains(dfP2.Prompt, want) {
			t.Fatalf("expected merged barrier prompt to contain %q (idx=%d), got:\n%s", want, i, dfP2.Prompt)
		}
	}
	finishAttemptWithReply(t, env, dfP2, "prov_p_1", "merged all 3", protocol.AttemptSucceeded)
	col.assertNoTask(t, parent.Task.TaskID, 350*time.Millisecond)

	// 2. Short-circuit on failure: 3 workers in explicit barrier group "grp-fail";
	//    F1 succeeds (held), F2 fails while F3 is STILL running -> Parent wakes IMMEDIATELY!
	failDFs := make([]protocol.AttemptDispatchFrame, 3)
	failIDs := make([]string, 3)
	for i := 0; i < 3; i++ {
		code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+parent.Task.TaskID+"/children", protocol.CreateChildTaskRequest{
			Title:        fmt.Sprintf("FailGroup %d", i+1),
			Goal:         fmt.Sprintf("Task %d", i+1),
			SettlePolicy: "barrier",
			BarrierGroup: "grp-fail",
		}, nil)
		if code != http.StatusCreated {
			t.Fatalf("create fail group child %d = %d: %s", i+1, code, string(raw))
		}
		var r protocol.CreateTaskResponse
		_ = json.Unmarshal(raw, &r)
		failIDs[i] = r.Task.TaskID
		failDFs[i] = col.waitTask(t, r.Task.TaskID, 5*time.Second)
	}

	finishAttemptWithReply(t, env, failDFs[0], "prov_f1", "F1_OK", protocol.AttemptSucceeded)
	col.assertNoTask(t, parent.Task.TaskID, 350*time.Millisecond)

	// F2 fails while F3 is still running -> short-circuits immediately!
	finishAttemptWithReply(t, env, failDFs[1], "prov_f2", "F2_BOOM", protocol.AttemptFailed)
	dfP3 := col.waitTask(t, parent.Task.TaskID, 5*time.Second)
	for _, want := range []string{"F1_OK", "F2_BOOM", failIDs[0], failIDs[1], "短路"} {
		if !strings.Contains(dfP3.Prompt, want) {
			t.Fatalf("expected short-circuit barrier prompt to contain %q, got:\n%s", want, dfP3.Prompt)
		}
	}
	finishAttemptWithReply(t, env, dfP3, "prov_p_1", "handled short-circuit", protocol.AttemptSucceeded)
	finishAttemptWithReply(t, env, failDFs[2], "prov_f3", "F3_LATE_OK", protocol.AttemptSucceeded)
}

func TestWave2_ReviewGateRevisionApproveAndEscalationCircuitBreaker(t *testing.T) {
	env := setupWave1Env(t)
	col := newWave2Collector(env)
	ctx := context.Background()

	// Create Parent P and an observer task for WakeGate review:<worker>=approved check.
	code, raw := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title: "Review Gate Parent",
		Goal:  "Coordinate reviewed worker",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create parent = %d: %s", code, string(raw))
	}
	var parent protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &parent)
	dfP1 := col.waitTask(t, parent.Task.TaskID, 5*time.Second)
	finishAttemptWithReply(t, env, dfP1, "prov_p_1", "ready for workers", protocol.AttemptSucceeded)

	code, raw = env.doAPI(t, http.MethodPost, "/api/projects/billing-app/tasks", protocol.CreateTaskRequest{
		Title: "Gate Observer",
		Goal:  "Wait for review approval gate",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create observer = %d: %s", code, string(raw))
	}
	var observer protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &observer)
	dfObs := col.waitTask(t, observer.Task.TaskID, 5*time.Second)
	finishAttemptWithReply(t, env, dfObs, "prov_obs_1", "idle observer", protocol.AttemptSucceeded)

	// 1. Spawn Worker W1 with ReviewGate (maxRounds=2, explicit Rubric).
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+parent.Task.TaskID+"/children", protocol.CreateChildTaskRequest{
		Title:        "Reviewed Worker 1",
		Role:         "backend",
		Goal:         "Implement auth middleware",
		SettlePolicy: "immediate",
		ReviewGate: &protocol.ReviewGateSpec{
			Adapter:   protocol.AdapterAgy,
			Rubric:    "Must validate JWT expiry and include nil-guard tests",
			MaxRounds: 2,
		},
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create reviewed worker 1 = %d: %s", code, string(raw))
	}
	var w1 protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &w1)
	dfW1R1 := col.waitTask(t, w1.Task.TaskID, 5*time.Second)

	// Arm a WakeGate listening on endogenous fact review:<W1>=approved!
	code, raw = env.doAPI(t, http.MethodPost, "/api/v1/bus/gates", map[string]any{
		"target_mailbox": observer.Task.TaskID,
		"title":          "Deploy after review",
		"required_facts": []string{"review:" + w1.Task.TaskID + "=approved"},
		"wake_prompt":    "REVIEW_GATE_UNLOCKED_PROCEED",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create review wake_gate = %d: %s", code, string(raw))
	}

	// Normal @parent bus-say while review_gate is locked MUST NOT wake Parent!
	code, raw = env.doRunnerDelegate(t, "bus-say", map[string]any{
		"callerTaskId":    w1.Task.TaskID,
		"callerAttemptId": dfW1R1.AttemptID,
		"to":              "@parent",
		"priority":        "normal",
		"body":            "Interim worker note while review_gate active",
	})
	if code != http.StatusOK {
		t.Fatalf("worker normal @parent under review_gate = %d: %s", code, string(raw))
	}
	col.assertNoTask(t, parent.Task.TaskID, 300*time.Millisecond)

	// Worker finishes round 1 -> Parent MUST NOT wake; Hub spawns sibling Reviewer R1 (depth=1)!
	finishAttemptWithReply(t, env, dfW1R1, "prov_w1_1", "Draft auth middleware v1", protocol.AttemptSucceeded)
	dfRevR1 := col.waitFor(t, 5*time.Second, func(df protocol.AttemptDispatchFrame) bool {
		return df.TaskID != parent.Task.TaskID && df.TaskID != w1.Task.TaskID && df.TaskID != observer.Task.TaskID
	}, "sibling reviewer round 1")
	reviewerTaskID := dfRevR1.TaskID
	revTask, err := env.st.GetTask(ctx, reviewerTaskID)
	if err != nil {
		t.Fatalf("get reviewer task: %v", err)
	}
	if revTask.ParentTaskID != parent.Task.TaskID || revTask.DelegatedRole != "reviewer" {
		t.Fatalf("expected depth-1 sibling reviewer under parent %s, got parent=%q role=%q", parent.Task.TaskID, revTask.ParentTaskID, revTask.DelegatedRole)
	}
	if !strings.Contains(dfRevR1.Prompt, "Must validate JWT expiry") || !strings.Contains(dfRevR1.Prompt, "Draft auth middleware v1") {
		t.Fatalf("expected reviewer round 1 prompt to contain rubric & worker output, got:\n%s", dfRevR1.Prompt)
	}
	col.assertNoTask(t, parent.Task.TaskID, 300*time.Millisecond)

	// Reviewer round 1 returns changes_requested -> Parent STILL gets 0 wakeups, Worker W1 gets revision prompt!
	finishAttemptWithReply(t, env, dfRevR1, "prov_rev_1",
		"Looks mostly good, one gap.\n<review_verdict status=\"changes_requested\">Add JWT exp claim check and unit test</review_verdict>",
		protocol.AttemptSucceeded)
	dfW1R2 := col.waitTask(t, w1.Task.TaskID, 5*time.Second)
	if !strings.Contains(dfW1R2.Prompt, "Add JWT exp claim check and unit test") || !strings.Contains(dfW1R2.Prompt, "Must validate JWT expiry") {
		t.Fatalf("expected worker round 2 prompt to contain critique & rubric, got:\n%s", dfW1R2.Prompt)
	}
	col.assertNoTask(t, parent.Task.TaskID, 300*time.Millisecond)

	// Worker finishes round 2 -> SAME sibling Reviewer R1 receives round 2!
	finishAttemptWithReply(t, env, dfW1R2, "prov_w1_1", "Fixed JWT exp check and added 4 unit tests", protocol.AttemptSucceeded)
	dfRevR2 := col.waitTask(t, reviewerTaskID, 5*time.Second)
	if !strings.Contains(dfRevR2.Prompt, "Round 2/2") || !strings.Contains(dfRevR2.Prompt, "Fixed JWT exp check") {
		t.Fatalf("expected reused reviewer round 2 prompt, got:\n%s", dfRevR2.Prompt)
	}

	// Reviewer round 2 approves -> Parent wakes with [Review Gate: APPROVED by <R1> (round 2)] AND Observer WakeGate triggers!
	finishAttemptWithReply(t, env, dfRevR2, "prov_rev_1",
		"<review_verdict status=\"approved\">Clean implementation and tests pass</review_verdict>",
		protocol.AttemptSucceeded)

	dfPApproved := col.waitTask(t, parent.Task.TaskID, 5*time.Second)
	wantBadge := fmt.Sprintf("[Review Gate: APPROVED by %s (round 2)]", reviewerTaskID)
	if !strings.Contains(dfPApproved.Prompt, wantBadge) || !strings.Contains(dfPApproved.Prompt, "Fixed JWT exp check") {
		t.Fatalf("expected parent prompt with %q, got:\n%s", wantBadge, dfPApproved.Prompt)
	}
	finishAttemptWithReply(t, env, dfPApproved, "prov_p_1", "accepted approved worker", protocol.AttemptSucceeded)

	dfObsWake := col.waitTask(t, observer.Task.TaskID, 5*time.Second)
	if !strings.Contains(dfObsWake.Prompt, "REVIEW_GATE_UNLOCKED_PROCEED") {
		t.Fatalf("expected WakeGate observer woken by review:%s=approved, got:\n%s", w1.Task.TaskID, dfObsWake.Prompt)
	}
	finishAttemptWithReply(t, env, dfObsWake, "prov_obs_1", "observer ran", protocol.AttemptSucceeded)

	// 2. Escalation circuit breaker after 2 consecutive rejections (maxRounds=2):
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+parent.Task.TaskID+"/children", protocol.CreateChildTaskRequest{
		Title:        "Reviewed Worker 2",
		Role:         "frontend",
		Goal:         "Build responsive grid",
		SettlePolicy: "immediate",
		ReviewGate: &protocol.ReviewGateSpec{
			Adapter:   protocol.AdapterAgy,
			Rubric:    "Zero layout shift",
			MaxRounds: 2,
		},
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create reviewed worker 2 = %d: %s", code, string(raw))
	}
	var w2 protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &w2)
	dfW2R1 := col.waitTask(t, w2.Task.TaskID, 5*time.Second)

	// Round 1 reject
	finishAttemptWithReply(t, env, dfW2R1, "prov_w2", "grid attempt 1", protocol.AttemptSucceeded)
	dfRev2R1 := col.waitFor(t, 5*time.Second, func(df protocol.AttemptDispatchFrame) bool {
		return df.TaskID != parent.Task.TaskID && df.TaskID != w2.Task.TaskID && df.TaskID != reviewerTaskID
	}, "reviewer 2 round 1")
	rev2ID := dfRev2R1.TaskID
	finishAttemptWithReply(t, env, dfRev2R1, "prov_rev2", "<review_verdict status=\"changes_requested\">Still shifts on mobile</review_verdict>", protocol.AttemptSucceeded)

	// Round 2 reject -> escalates to Parent!
	dfW2R2 := col.waitTask(t, w2.Task.TaskID, 5*time.Second)
	finishAttemptWithReply(t, env, dfW2R2, "prov_w2", "grid attempt 2", protocol.AttemptSucceeded)
	dfRev2R2 := col.waitTask(t, rev2ID, 5*time.Second)
	finishAttemptWithReply(t, env, dfRev2R2, "prov_rev2", "<review_verdict status=\"changes_requested\">Still broken on narrow viewport</review_verdict>", protocol.AttemptSucceeded)

	dfPEscalated := col.waitTask(t, parent.Task.TaskID, 5*time.Second)
	if !strings.Contains(dfPEscalated.Prompt, "[Review Gate: ESCALATED after 2 round(s)]") ||
		!strings.Contains(dfPEscalated.Prompt, "Still broken on narrow viewport") {
		t.Fatalf("expected parent prompt with ESCALATED badge and critique, got:\n%s", dfPEscalated.Prompt)
	}
	// Verify Worker 2 does NOT get a 3rd round!
	col.assertNoTask(t, w2.Task.TaskID, 300*time.Millisecond)
	finishAttemptWithReply(t, env, dfPEscalated, "prov_p_1", "parent will resolve", protocol.AttemptSucceeded)
}

func TestWave2_SpawnMailboxMultiConditionWakeGateAndHMACWebhooks(t *testing.T) {
	env := setupWave1Env(t)
	col := newWave2Collector(env)
	ctx := context.Background()

	// 1. spawn:<projectId> via direct message / schedule -> creates brand-new top-level project task!
	code, raw := env.doAPI(t, http.MethodPost, "/api/v1/bus/say", map[string]any{
		"to":   "spawn:demo-app",
		"body": "Run nightly dependency audit and summarize outdated crates",
		"meta": map[string]any{
			"title": "Nightly Audit",
			"tags":  []string{"nightly", "security"},
			"model": "gpt-nightly",
		},
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("bus say spawn:demo-app = %d: %s", code, string(raw))
	}
	dfSpawned := col.waitFor(t, 5*time.Second, func(df protocol.AttemptDispatchFrame) bool {
		return df.ProjectID == "demo-app" && strings.Contains(df.Prompt, "Run nightly dependency audit")
	}, "spawn:demo-app new task")
	spawnedTask, err := env.st.GetTask(ctx, dfSpawned.TaskID)
	if err != nil {
		t.Fatalf("get spawned task: %v", err)
	}
	if spawnedTask.Title != "Nightly Audit" || spawnedTask.ParentTaskID != "" {
		t.Fatalf("unexpected spawned task: title=%q parent=%q", spawnedTask.Title, spawnedTask.ParentTaskID)
	}
	if dfSpawned.DesiredConfig["model"] != "gpt-nightly" {
		t.Fatalf("expected spawned model=gpt-nightly, got %+v", dfSpawned.DesiredConfig)
	}
	finishAttemptWithReply(t, env, dfSpawned, "prov_sp_1", "audit done", protocol.AttemptSucceeded)

	// spawn:<projectId> attempting ssh_deploy MUST be strictly blocked (0 new tasks created!).
	beforeTasks, _ := env.st.ListProjectTasks(ctx, "demo-app")
	code, raw = env.doAPI(t, http.MethodPost, "/api/v1/bus/say", map[string]any{
		"to":   "spawn:demo-app",
		"body": "Attempt forbidden deploy via spawn mailbox",
		"meta": map[string]any{"adapter": "ssh_deploy"},
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("bus say spawn ssh_deploy = %d: %s", code, string(raw))
	}
	time.Sleep(400 * time.Millisecond)
	afterTasks, _ := env.st.ListProjectTasks(ctx, "demo-app")
	if len(afterTasks) != len(beforeTasks) {
		t.Fatalf("expected ssh_deploy spawn to be blocked (0 new tasks), before=%d after=%d", len(beforeTasks), len(afterTasks))
	}

	// 2. Multi-condition WakeGate (2 facts + not_during_presence=["sleeping"]) + sleeping -> online release!
	code, raw = env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title: "Dependency Job",
		Goal:  "Run dependency build",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create dep job = %d: %s", code, string(raw))
	}
	var depJob protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &depJob)
	dfDep := col.waitTask(t, depJob.Task.TaskID, 5*time.Second)

	code, raw = env.doAPI(t, http.MethodPost, "/api/projects/billing-app/tasks", protocol.CreateTaskRequest{
		Title: "Release Coordinator",
		Goal:  "Wait on multi-condition gate",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create target = %d: %s", code, string(raw))
	}
	var gateTarget protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &gateTarget)
	dfGateTarget := col.waitTask(t, gateTarget.Task.TaskID, 5*time.Second)
	finishAttemptWithReply(t, env, dfGateTarget, "prov_gt_1", "standing by", protocol.AttemptSucceeded)

	// Set owner presence = sleeping.
	code, raw = env.doAPI(t, http.MethodPut, "/api/v1/bus/presence", map[string]any{
		"status": "sleeping",
		"note":   "do not disturb overnight",
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("set sleeping = %d: %s", code, string(raw))
	}

	// Create WakeGate requiring BOTH ci:tests=green AND task:<depJob>=succeeded, blocked while sleeping!
	code, raw = env.doAPI(t, http.MethodPost, "/api/v1/bus/gates", map[string]any{
		"target_mailbox":      gateTarget.Task.TaskID,
		"title":               "Morning Release Gate",
		"required_facts":      []string{"ci:tests=green", "task:" + depJob.Task.TaskID + "=succeeded"},
		"not_during_presence": []string{"sleeping"},
		"wake_prompt":         "BOTH_FACTS_AND_OWNER_AWAKE_RELEASE_NOW",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create wake_gate = %d: %s", code, string(raw))
	}
	var createdGate store.WakeGateRecord
	_ = json.Unmarshal(raw, &createdGate)

	// Satisfy fact 1 manually -> gate stays armed!
	code, raw = env.doAPI(t, http.MethodPost, "/api/v1/bus/gates/signal", map[string]any{
		"fact":     "ci:tests=green",
		"evidence": "run #481 passed",
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("signal fact 1 = %d: %s", code, string(raw))
	}
	col.assertNoTask(t, gateTarget.Task.TaskID, 300*time.Millisecond)

	// Satisfy fact 2 endogenously by completing depJob -> BOTH facts satisfied, BUT owner is sleeping -> MUST stay armed!
	finishAttemptWithReply(t, env, dfDep, "prov_dep_1", "dep build ok", protocol.AttemptSucceeded)
	col.assertNoTask(t, gateTarget.Task.TaskID, 400*time.Millisecond)

	// Verify gate state is still "armed" with 2 satisfied facts.
	code, raw = env.doAPI(t, http.MethodGet, "/api/v1/bus/gates?state=armed", nil, nil)
	if code != http.StatusOK || !strings.Contains(string(raw), createdGate.GateID) {
		t.Fatalf("expected gate %s still armed while owner sleeping, got %d: %s", createdGate.GateID, code, string(raw))
	}

	// Owner wakes up (sleeping -> online) -> WakeGate immediately fires and wakes gateTarget!
	code, raw = env.doAPI(t, http.MethodPut, "/api/v1/bus/presence", map[string]any{
		"status": "online",
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("set online = %d: %s", code, string(raw))
	}
	dfGateWake := col.waitTask(t, gateTarget.Task.TaskID, 5*time.Second)
	if !strings.Contains(dfGateWake.Prompt, "BOTH_FACTS_AND_OWNER_AWAKE_RELEASE_NOW") ||
		!strings.Contains(dfGateWake.Prompt, "ci:tests=green") {
		t.Fatalf("expected WakeGate prompt after sleeping->online transition, got:\n%s", dfGateWake.Prompt)
	}
	finishAttemptWithReply(t, env, dfGateWake, "prov_gt_1", "released!", protocol.AttemptSucceeded)

	// 3. HMAC-SHA256 Webhooks: secret redaction on GET, 401 on missing/bad sig, inbox mode (0 wakes + news cursor + fact), immediate spawn mode!
	const inboxSecret = "whsec_inbox_super_secret_999"
	const spawnSecret = "whsec_spawn_super_secret_888"

	code, raw = env.doAPI(t, http.MethodPost, "/api/v1/bus/webhooks", map[string]any{
		"source_id":     "github-ci",
		"secret_hmac":   inboxSecret,
		"mode":          "inbox",
		"topic_id":      "webhook:github-ci",
		"fact_template": "webhook:{{source}}:{{status}}",
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("upsert inbox webhook = %d: %s", code, string(raw))
	}
	code, raw = env.doAPI(t, http.MethodPost, "/api/v1/bus/webhooks", map[string]any{
		"source_id":      "deploy-trigger",
		"secret_hmac":    spawnSecret,
		"mode":           "immediate",
		"target_mailbox": "spawn:billing-app",
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("upsert immediate webhook = %d: %s", code, string(raw))
	}

	// GET /api/v1/bus/webhooks MUST NEVER leak plaintext secrets!
	code, raw = env.doAPI(t, http.MethodGet, "/api/v1/bus/webhooks", nil, nil)
	if code != http.StatusOK {
		t.Fatalf("list webhooks = %d: %s", code, string(raw))
	}
	if strings.Contains(string(raw), inboxSecret) || strings.Contains(string(raw), spawnSecret) {
		t.Fatalf("SECURITY VIOLATION: GET /api/v1/bus/webhooks leaked plaintext secret: %s", string(raw))
	}
	if !strings.Contains(string(raw), `"has_secret":true`) {
		t.Fatalf("expected has_secret:true in webhook list, got: %s", string(raw))
	}

	// Subscribe gateTarget to webhook:github-ci with wake_mode="always" — inbox mode MUST still suppress wake (0 wakes)!
	code, raw = env.doAPI(t, http.MethodPost, "/api/v1/bus/subscribe", map[string]any{
		"action":    "subscribe",
		"task_id":   gateTarget.Task.TaskID,
		"topic_id":  "webhook:github-ci",
		"wake_mode": "always",
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("subscribe webhook topic = %d: %s", code, string(raw))
	}

	// Arm a WakeGate waiting on webhook:github-ci:passed targeting spawnedTask!
	code, raw = env.doAPI(t, http.MethodPost, "/api/v1/bus/gates", map[string]any{
		"target_mailbox": spawnedTask.TaskID,
		"title":          "CI Webhook Gate",
		"required_facts": []string{"webhook:github-ci:passed"},
		"wake_prompt":    "WEBHOOK_FACT_UNLOCKED_GATE",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create webhook wake_gate = %d: %s", code, string(raw))
	}

	inboxBody := []byte(`{"title":"Build #77 passed","summary":"All 120 checks green","status":"passed"}`)

	// Missing signature -> 401 ERR_WEBHOOK_SIGNATURE
	code, raw = postRawWebhook(t, env.ts.URL, "github-ci", inboxBody, nil)
	if code != http.StatusUnauthorized || !strings.Contains(string(raw), "ERR_WEBHOOK_SIGNATURE") {
		t.Fatalf("expected 401 ERR_WEBHOOK_SIGNATURE for missing sig, got %d: %s", code, string(raw))
	}
	// Wrong signature -> 401 ERR_WEBHOOK_SIGNATURE
	code, raw = postRawWebhook(t, env.ts.URL, "github-ci", inboxBody, map[string]string{
		"X-Hub-Signature-256": signWebhookBody("wrong-secret", inboxBody),
	})
	if code != http.StatusUnauthorized || !strings.Contains(string(raw), "ERR_WEBHOOK_SIGNATURE") {
		t.Fatalf("expected 401 ERR_WEBHOOK_SIGNATURE for wrong sig, got %d: %s", code, string(raw))
	}

	// Valid X-Hub-Signature-256 -> 200 OK, 0 wakes on gateTarget, accumulates into bus_news, AND unlocks WakeGate on spawnedTask!
	code, raw = postRawWebhook(t, env.ts.URL, "github-ci", inboxBody, map[string]string{
		"X-Hub-Signature-256": signWebhookBody(inboxSecret, inboxBody),
		"X-GitHub-Delivery":   "gh-deliv-77",
	})
	if code != http.StatusOK || !strings.Contains(string(raw), `"fact_signaled":"webhook:github-ci:passed"`) {
		t.Fatalf("valid inbox webhook = %d: %s", code, string(raw))
	}
	col.assertNoTask(t, gateTarget.Task.TaskID, 350*time.Millisecond)

	// Pull bus_news on gateTarget -> MUST contain "Build #77 passed"!
	code, raw = env.doAPI(t, http.MethodPost, "/api/v1/bus/news", map[string]any{
		"task_id":  gateTarget.Task.TaskID,
		"topic_id": "webhook:github-ci",
	}, nil)
	if code != http.StatusOK || !strings.Contains(string(raw), "Build #77 passed") {
		t.Fatalf("expected inbox webhook item in bus_news, got %d: %s", code, string(raw))
	}

	// WakeGate waiting on webhook:github-ci:passed MUST have woken spawnedTask!
	dfWHGate := col.waitTask(t, spawnedTask.TaskID, 5*time.Second)
	if !strings.Contains(dfWHGate.Prompt, "WEBHOOK_FACT_UNLOCKED_GATE") {
		t.Fatalf("expected WakeGate triggered by webhook fact, got:\n%s", dfWHGate.Prompt)
	}
	finishAttemptWithReply(t, env, dfWHGate, "prov_sp_1", "handled webhook gate", protocol.AttemptSucceeded)

	// Immediate webhook targeting spawn:billing-app with X-Orbit-Signature-256 -> spawns brand-new billing-app session!
	spawnBody := []byte(`{"title":"Stripe Invoice Alert","summary":"Investigate invoice #901","spawn":{"title":"Invoice #901 Triage","tags":["billing"]}}`)
	code, raw = postRawWebhook(t, env.ts.URL, "deploy-trigger", spawnBody, map[string]string{
		"X-Orbit-Signature-256": signWebhookBody(spawnSecret, spawnBody),
		"X-Orbit-Delivery":      "orb-deliv-901",
	})
	if code != http.StatusOK {
		t.Fatalf("valid immediate spawn webhook = %d: %s", code, string(raw))
	}
	dfWHSpawned := col.waitFor(t, 5*time.Second, func(df protocol.AttemptDispatchFrame) bool {
		return df.ProjectID == "billing-app" && strings.Contains(df.Prompt, "Investigate invoice #901")
	}, "immediate webhook spawn:billing-app")
	whTask, err := env.st.GetTask(ctx, dfWHSpawned.TaskID)
	if err != nil {
		t.Fatalf("get webhook spawned task: %v", err)
	}
	if whTask.Title != "Invoice #901 Triage" || whTask.ParentTaskID != "" {
		t.Fatalf("unexpected webhook spawned task: title=%q parent=%q", whTask.Title, whTask.ParentTaskID)
	}
	finishAttemptWithReply(t, env, dfWHSpawned, "prov_wh_1", "triaged", protocol.AttemptSucceeded)
}
