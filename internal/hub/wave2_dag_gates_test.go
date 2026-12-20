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
	if !strings.Contains(dfProj2.Prompt, stageB.Task.TaskID) || strings.Contains(dfProj2.Prompt, "STAGE_B_INTEGRATED") {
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
	for i, want := range []string{workerIDs[0], workerIDs[1], workerIDs[2], "bus_read"} {
		if !strings.Contains(dfP2.Prompt, want) {
			t.Fatalf("expected merged barrier reference prompt to contain %q (idx=%d), got:\n%s", want, i, dfP2.Prompt)
		}
	}
	for _, forbidden := range []string{"RESULT_SHARD_1", "RESULT_SHARD_2", "RESULT_SHARD_3"} {
		if strings.Contains(dfP2.Prompt, forbidden) {
			t.Fatalf("Wave 3C-2 forbids auto-injecting child summary %q into wakeup prompt, got:\n%s", forbidden, dfP2.Prompt)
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
	for _, want := range []string{failIDs[0], failIDs[1], "短路", "bus_read"} {
		if !strings.Contains(dfP3.Prompt, want) {
			t.Fatalf("expected short-circuit barrier reference prompt to contain %q, got:\n%s", want, dfP3.Prompt)
		}
	}
	for _, forbidden := range []string{"F1_OK", "F2_BOOM"} {
		if strings.Contains(dfP3.Prompt, forbidden) {
			t.Fatalf("Wave 3C-2 forbids auto-injecting child summary %q into wakeup prompt, got:\n%s", forbidden, dfP3.Prompt)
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
	if !strings.Contains(dfPApproved.Prompt, wantBadge) || !strings.Contains(dfPApproved.Prompt, "bus_read") || strings.Contains(dfPApproved.Prompt, "Fixed JWT exp check") {
		t.Fatalf("expected reference-only parent prompt with %q and no summary injection, got:\n%s", wantBadge, dfPApproved.Prompt)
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
		!strings.Contains(dfPEscalated.Prompt, "bus_read") ||
		strings.Contains(dfPEscalated.Prompt, "Still broken on narrow viewport") {
		t.Fatalf("expected reference-only parent prompt with ESCALATED badge and no summary injection, got:\n%s", dfPEscalated.Prompt)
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

func TestWave2R1_LongReviewVerdictSteerAndReviewerDelete(t *testing.T) {
	env := setupWave1Env(t)
	col := newWave2Collector(env)
	ctx := context.Background()

	code, raw := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title: "R1 Review Parent",
		Goal:  "Manage reviewed workers",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create parent = %d: %s", code, string(raw))
	}
	var parent protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &parent)
	dfP1 := col.waitTask(t, parent.Task.TaskID, 5*time.Second)
	finishAttemptWithReply(t, env, dfP1, "prov_r1p", "parent idle", protocol.AttemptSucceeded)

	// 1. Long Reviewer report (>4500 runes) with trailing <review_verdict status="approved"/>
	//    AND verify reviewer_task_id is already bound in SQLite BEFORE attempt.dispatch reaches Runner!
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+parent.Task.TaskID+"/children", protocol.CreateChildTaskRequest{
		Title:        "Long Verdict Worker",
		Role:         "backend",
		Goal:         "Implement parser",
		SettlePolicy: "immediate",
		ReviewGate: &protocol.ReviewGateSpec{
			Adapter:   protocol.AdapterAgy,
			Rubric:    "Zero panics on malformed inputs",
			MaxRounds: 2,
		},
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create worker 1 = %d: %s", code, string(raw))
	}
	var w1 protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &w1)
	dfW1 := col.waitTask(t, w1.Task.TaskID, 5*time.Second)
	finishAttemptWithReply(t, env, dfW1, "prov_r1w1", "parser ready", protocol.AttemptSucceeded)

	dfRev1 := col.waitFor(t, 5*time.Second, func(df protocol.AttemptDispatchFrame) bool {
		return df.TaskID != parent.Task.TaskID && df.TaskID != w1.Task.TaskID
	}, "reviewer 1 round 1")
	gateBeforeFinish, found, err := env.st.GetReviewGateByWorker(ctx, w1.Task.TaskID)
	if err != nil || !found {
		t.Fatalf("GetReviewGateByWorker: found=%v err=%v", found, err)
	}
	if gateBeforeFinish.ReviewerTaskID != dfRev1.TaskID || gateBeforeFinish.PendingStep != "" {
		t.Fatalf("expected reviewer_task_id=%s bound and pending_step cleared BEFORE dispatch, got reviewer=%q pending=%q",
			dfRev1.TaskID, gateBeforeFinish.ReviewerTaskID, gateBeforeFinish.PendingStep)
	}

	longPrefix := strings.Repeat("详细的逐行静态与动态审查报告正文内容。", 260) // > 4600 runes
	if len([]rune(longPrefix)) <= 4500 {
		t.Fatalf("expected longPrefix > 4500 runes, got %d", len([]rune(longPrefix)))
	}
	longApprovalReply := longPrefix + "\n<review_verdict status=\"approved\"/>"
	finishAttemptWithReply(t, env, dfRev1, "prov_r1rev1", longApprovalReply, protocol.AttemptSucceeded)

	dfPApproved := col.waitTask(t, parent.Task.TaskID, 5*time.Second)
	wantBadge := fmt.Sprintf("[Review Gate: APPROVED by %s (round 1)]", dfRev1.TaskID)
	if !strings.Contains(dfPApproved.Prompt, wantBadge) {
		t.Fatalf("expected long >4500-rune report with trailing approved tag to approve gate (%q), got:\n%s", wantBadge, dfPApproved.Prompt)
	}
	finishAttemptWithReply(t, env, dfPApproved, "prov_r1p", "accepted", protocol.AttemptSucceeded)

	// 2. Human Steer (mode="steer") during Worker Round 2 MUST NOT escalate review gate;
	//    replacement attempt succeeds and proceeds to Reviewer Round 2 approval!
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+parent.Task.TaskID+"/children", protocol.CreateChildTaskRequest{
		Title:        "Steered Worker",
		Role:         "backend",
		Goal:         "Implement rate limiter",
		SettlePolicy: "immediate",
		ReviewGate: &protocol.ReviewGateSpec{
			Adapter:   protocol.AdapterAgy,
			Rubric:    "Must handle burst & empty key",
			MaxRounds: 2,
		},
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create worker 2 = %d: %s", code, string(raw))
	}
	var w2 protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &w2)
	dfW2R1 := col.waitTask(t, w2.Task.TaskID, 5*time.Second)
	finishAttemptWithReply(t, env, dfW2R1, "prov_r1w2", "v1 rate limiter", protocol.AttemptSucceeded)

	dfRev2R1 := col.waitFor(t, 5*time.Second, func(df protocol.AttemptDispatchFrame) bool {
		return df.TaskID != parent.Task.TaskID && df.TaskID != w2.Task.TaskID && df.TaskID != dfRev1.TaskID
	}, "reviewer 2 round 1")
	rev2ID := dfRev2R1.TaskID
	finishAttemptWithReply(t, env, dfRev2R1, "prov_r1rev2",
		"<review_verdict status=\"changes_requested\">Handle empty bucket key</review_verdict>",
		protocol.AttemptSucceeded)

	dfW2R2 := col.waitTask(t, w2.Task.TaskID, 5*time.Second)
	// Transition Round 2 attempt into AttemptRunning so Steer uses the live-attempt cancel path.
	now := time.Now().UnixMilli()
	sendRunnerJSON(t, ctx, env.runnerConn, protocol.AttemptOutboxBatchFrame{
		Type:       protocol.RunnerMsgOutboxBatch,
		AttemptID:  dfW2R2.AttemptID,
		LeaseToken: dfW2R2.LeaseToken,
		Items: []protocol.OutboxItem{{
			OutboxSeq: 1,
			EventID:   "evt_run_" + dfW2R2.AttemptID,
			FrameType: protocol.OutboxFrameState,
			Payload:   map[string]any{"state": string(protocol.AttemptRunning)},
			TS:        now,
		}},
	})
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		att, err := env.st.GetAttemptRecord(ctx, dfW2R2.AttemptID)
		if err == nil && att.State == protocol.AttemptRunning {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	// Human sends Steer on Worker Round 2!
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+w2.Task.TaskID+"/followup", protocol.FollowupTaskRequest{
		Message: "Also add burst cap telemetry",
		Mode:    protocol.FollowupModeSteer,
	}, nil)
	if code != http.StatusAccepted {
		t.Fatalf("steer worker round 2 = %d: %s", code, string(raw))
	}
	// Runner acknowledges cancellation of dfW2R2.
	sendRunnerJSON(t, ctx, env.runnerConn, protocol.AttemptOutboxBatchFrame{
		Type:       protocol.RunnerMsgOutboxBatch,
		AttemptID:  dfW2R2.AttemptID,
		LeaseToken: dfW2R2.LeaseToken,
		Items: []protocol.OutboxItem{{
			OutboxSeq: 2,
			EventID:   "evt_steer_cancel_" + dfW2R2.AttemptID,
			FrameType: protocol.OutboxFrameState,
			Payload:   map[string]any{"state": string(protocol.AttemptCancelled), "errorDetail": "steered"},
			TS:        now + 10,
		}},
	})

	// Hub MUST NOT escalate review gate; it auto-dispatches steered replacement attempt on Worker W2!
	dfW2R2Steered := col.waitTask(t, w2.Task.TaskID, 5*time.Second)
	if !strings.Contains(dfW2R2Steered.Prompt, "Also add burst cap telemetry") {
		t.Fatalf("expected steered replacement attempt prompt, got:\n%s", dfW2R2Steered.Prompt)
	}
	col.assertNoTask(t, parent.Task.TaskID, 300*time.Millisecond)
	gateMidSteer, found, err := env.st.GetReviewGateByWorker(ctx, w2.Task.TaskID)
	if err != nil || !found || gateMidSteer.State != "revising" {
		t.Fatalf("expected review gate to stay revising across human steer, got found=%v state=%q err=%v", found, gateMidSteer.State, err)
	}

	// 3. Delete idle Reviewer rev2ID while gate is 'revising' -> gate MUST NOT be deleted or bypassed;
	//    when Worker finishes Round 2, Hub spawns a FRESH Reviewer rev2Replacement!
	code, raw = env.doAPI(t, http.MethodDelete, "/api/tasks/"+rev2ID, nil, nil)
	if code != http.StatusOK {
		t.Fatalf("delete idle reviewer during revising = %d: %s", code, string(raw))
	}
	gateAfterDel, found, err := env.st.GetReviewGateByWorker(ctx, w2.Task.TaskID)
	if err != nil || !found || gateAfterDel.State != "revising" || gateAfterDel.ReviewerTaskID != "" {
		t.Fatalf("expected review gate preserved in revising with empty reviewer_task_id after reviewer delete, got found=%v gate=%+v err=%v", found, gateAfterDel, err)
	}

	finishAttemptWithReply(t, env, dfW2R2Steered, "prov_r1w2", "Added empty key guard & burst cap telemetry", protocol.AttemptSucceeded)
	dfRev2Replacement := col.waitFor(t, 5*time.Second, func(df protocol.AttemptDispatchFrame) bool {
		return df.TaskID != parent.Task.TaskID && df.TaskID != w2.Task.TaskID && df.TaskID != rev2ID && df.TaskID != dfRev1.TaskID
	}, "replacement reviewer round 2")
	if dfRev2Replacement.TaskID == rev2ID {
		t.Fatalf("expected brand-new replacement reviewer after deleting %s", rev2ID)
	}
	finishAttemptWithReply(t, env, dfRev2Replacement, "prov_r1rev2b",
		"<review_verdict status=\"approved\">Steered revision & replacement reviewer approved</review_verdict>",
		protocol.AttemptSucceeded)

	dfP2Approved := col.waitTask(t, parent.Task.TaskID, 5*time.Second)
	wantBadge2 := fmt.Sprintf("[Review Gate: APPROVED by %s (round 2)]", dfRev2Replacement.TaskID)
	if !strings.Contains(dfP2Approved.Prompt, wantBadge2) {
		t.Fatalf("expected parent prompt with %q, got:\n%s", wantBadge2, dfP2Approved.Prompt)
	}
	finishAttemptWithReply(t, env, dfP2Approved, "prov_r1p", "done", protocol.AttemptSucceeded)

	// 4. Reviewer archived/deleted while gate is 'in_review' -> MUST explicitly escalate gate and wake parent!
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+parent.Task.TaskID+"/children", protocol.CreateChildTaskRequest{
		Title:        "Worker InReview Archive",
		Role:         "backend",
		Goal:         "Implement billing webhook",
		SettlePolicy: "immediate",
		ReviewGate:   &protocol.ReviewGateSpec{Adapter: protocol.AdapterAgy, MaxRounds: 2},
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create worker 3 = %d: %s", code, string(raw))
	}
	var w3 protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &w3)
	dfW3 := col.waitTask(t, w3.Task.TaskID, 5*time.Second)
	finishAttemptWithReply(t, env, dfW3, "prov_r1w3", "billing webhook v1", protocol.AttemptSucceeded)

	dfRev3 := col.waitFor(t, 5*time.Second, func(df protocol.AttemptDispatchFrame) bool {
		return df.TaskID != parent.Task.TaskID && df.TaskID != w3.Task.TaskID &&
			df.TaskID != dfRev1.TaskID && df.TaskID != rev2ID && df.TaskID != dfRev2Replacement.TaskID
	}, "reviewer 3 round 1")
	// Cancel Reviewer 3 -> must escalate gate and immediately unlock parent!
	finishAttemptWithReply(t, env, dfRev3, "prov_r1rev3", "cancelled by human", protocol.AttemptCancelled)
	dfP3Escalated := col.waitTask(t, parent.Task.TaskID, 5*time.Second)
	if !strings.Contains(dfP3Escalated.Prompt, "[Review Gate: ESCALATED") {
		t.Fatalf("expected parent prompt with ESCALATED badge after cancelling reviewer in_review, got:\n%s", dfP3Escalated.Prompt)
	}
	gate3, found3, _ := env.st.GetReviewGateByWorker(ctx, w3.Task.TaskID)
	if !found3 || gate3.State != "escalated" {
		t.Fatalf("expected gate3 state=escalated, got found=%v state=%q", found3, gate3.State)
	}
	finishAttemptWithReply(t, env, dfP3Escalated, "prov_r1p", "acked escalation", protocol.AttemptSucceeded)
}

func TestWave2R1_QueuedPipelineFollowupCancelArchiveDeleteAndFastPath(t *testing.T) {
	env := setupWave1Env(t)
	col := newWave2Collector(env)
	ctx := context.Background()

	code, raw := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title: "Pipeline Lifecycle Parent",
		Goal:  "Test pipeline lifecycle",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create parent = %d: %s", code, string(raw))
	}
	var parent protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &parent)
	dfP1 := col.waitTask(t, parent.Task.TaskID, 5*time.Second)
	finishAttemptWithReply(t, env, dfP1, "prov_plp", "idle", protocol.AttemptSucceeded)

	// 1. Create A -> B (with ReviewGate) -> C inside Barrier group "grp-pipe-cancel".
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+parent.Task.TaskID+"/children", protocol.CreateChildTaskRequest{
		Title:        "Pipe A",
		Goal:         "Run stage A",
		SettlePolicy: "barrier",
		BarrierGroup: "grp-pipe-cancel",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create A = %d: %s", code, string(raw))
	}
	var taskA protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &taskA)
	dfA := col.waitTask(t, taskA.Task.TaskID, 5*time.Second)

	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+parent.Task.TaskID+"/children", protocol.CreateChildTaskRequest{
		Title:        "Pipe B",
		Goal:         "Run stage B",
		SettlePolicy: "barrier",
		BarrierGroup: "grp-pipe-cancel",
		AfterTaskID:  taskA.Task.TaskID,
		ReviewGate:   &protocol.ReviewGateSpec{Adapter: protocol.AdapterAgy, MaxRounds: 2},
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create B = %d: %s", code, string(raw))
	}
	var taskB protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &taskB)

	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+parent.Task.TaskID+"/children", protocol.CreateChildTaskRequest{
		Title:        "Pipe C",
		Goal:         "Run stage C",
		SettlePolicy: "barrier",
		BarrierGroup: "grp-pipe-cancel",
		AfterTaskID:  taskB.Task.TaskID,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create C = %d: %s", code, string(raw))
	}
	var taskC protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &taskC)

	// Followup to waiting queued task B MUST enqueue into task_pending_inputs (202), NEVER jump ahead!
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+taskB.Task.TaskID+"/followup", protocol.FollowupTaskRequest{
		Message: "Remember to emit metrics",
		Mode:    protocol.FollowupModeQueue,
	}, nil)
	if code != http.StatusAccepted {
		t.Fatalf("expected 202 Accepted queuing followup on waiting queued pipeline task B, got %d: %s", code, string(raw))
	}
	col.assertNoTask(t, taskB.Task.TaskID, 250*time.Millisecond)
	bNow, _ := env.st.GetTask(ctx, taskB.Task.TaskID)
	if bNow.State != protocol.TaskStateQueued || bNow.ActiveAttemptID != "" {
		t.Fatalf("expected B to remain queued without active attempt, got state=%s active=%q", bNow.State, bNow.ActiveAttemptID)
	}

	// Direct CancelTask on waiting queued task B MUST succeed (200), close B's review gate, and cascade-cancel C!
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+taskB.Task.TaskID+"/cancel", protocol.CancelTaskRequest{
		Reason: "skip stage B",
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("expected 200 OK cancelling waiting queued task B, got %d: %s", code, string(raw))
	}
	bAfter, _ := env.st.GetTask(ctx, taskB.Task.TaskID)
	cAfter, _ := env.st.GetTask(ctx, taskC.Task.TaskID)
	if bAfter.State != protocol.TaskStateCancelled || cAfter.State != protocol.TaskStateCancelled {
		t.Fatalf("expected B and C both cancelled, got B=%s C=%s", bAfter.State, cAfter.State)
	}
	gateB, foundB, _ := env.st.GetReviewGateByWorker(ctx, taskB.Task.TaskID)
	if !foundB || gateB.State != "cancelled" {
		t.Fatalf("expected B's review gate closed to cancelled, got found=%v state=%q", foundB, gateB.State)
	}

	// Finish A -> B MUST NOT launch, and Barrier MUST immediately release and wake Parent with A's result!
	finishAttemptWithReply(t, env, dfA, "prov_pla", "STAGE_A_ONLY_RESULT", protocol.AttemptSucceeded)
	col.assertNoTask(t, taskB.Task.TaskID, 250*time.Millisecond)
	dfP2 := col.waitTask(t, parent.Task.TaskID, 5*time.Second)
	if !strings.Contains(dfP2.Prompt, taskA.Task.TaskID) || strings.Contains(dfP2.Prompt, "STAGE_A_ONLY_RESULT") {
		t.Fatalf("expected barrier to release immediately after A succeeded with cancelled B/C, got:\n%s", dfP2.Prompt)
	}
	finishAttemptWithReply(t, env, dfP2, "prov_plp", "acked", protocol.AttemptSucceeded)

	// 2. Archive middle sibling Y in X -> Y -> Z (Barrier) cascades Z; Delete middle sibling Y2 cancels Z2 AND armed wake_gate!
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+parent.Task.TaskID+"/children", protocol.CreateChildTaskRequest{
		Title:        "Mid X",
		Goal:         "Run X",
		SettlePolicy: "barrier",
		BarrierGroup: "grp-mid-arch",
	}, nil)
	var taskX protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &taskX)
	dfX := col.waitTask(t, taskX.Task.TaskID, 5*time.Second)

	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+parent.Task.TaskID+"/children", protocol.CreateChildTaskRequest{
		Title:        "Mid Y",
		Goal:         "Run Y",
		SettlePolicy: "barrier",
		BarrierGroup: "grp-mid-arch",
		AfterTaskID:  taskX.Task.TaskID,
	}, nil)
	var taskY protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &taskY)

	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+parent.Task.TaskID+"/children", protocol.CreateChildTaskRequest{
		Title:        "Mid Z",
		Goal:         "Run Z",
		SettlePolicy: "barrier",
		BarrierGroup: "grp-mid-arch",
		AfterTaskID:  taskY.Task.TaskID,
	}, nil)
	var taskZ protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &taskZ)

	// Arm a wake_gate targeting taskY, then archive Y -> Z cancelled; then delete Y -> wake_gate cancelled!
	code, raw = env.doAPI(t, http.MethodPost, "/api/v1/bus/gates", map[string]any{
		"target_mailbox": taskY.Task.TaskID,
		"title":          "Gate for Y",
		"required_facts": []string{"external:never"},
		"wake_prompt":    "should cancel on delete",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create wake_gate for Y = %d: %s", code, string(raw))
	}
	var yGate store.WakeGateRecord
	_ = json.Unmarshal(raw, &yGate)

	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+taskY.Task.TaskID+"/archive", protocol.ArchiveTaskRequest{}, nil)
	if code != http.StatusOK {
		t.Fatalf("archive middle sibling Y = %d: %s", code, string(raw))
	}
	zAfterArch, _ := env.st.GetTask(ctx, taskZ.Task.TaskID)
	if zAfterArch.State != protocol.TaskStateCancelled {
		t.Fatalf("expected downstream sibling Z cancelled on archiving Y, got %s", zAfterArch.State)
	}
	code, raw = env.doAPI(t, http.MethodDelete, "/api/tasks/"+taskY.Task.TaskID, nil, nil)
	if code != http.StatusOK {
		t.Fatalf("delete middle sibling Y = %d: %s", code, string(raw))
	}
	cancelledGates, _ := env.st.ListWakeGates(ctx, "cancelled")
	foundCancelledGate := false
	for _, g := range cancelledGates {
		if g.GateID == yGate.GateID {
			foundCancelledGate = true
			break
		}
	}
	if !foundCancelledGate {
		t.Fatalf("expected DeleteTaskWithTree to cancel armed wake_gate %s targeting deleted task %s", yGate.GateID, taskY.Task.TaskID)
	}
	finishAttemptWithReply(t, env, dfX, "prov_plx", "STAGE_X_DONE_UNBLOCKED", protocol.AttemptSucceeded)
	dfP3 := col.waitTask(t, parent.Task.TaskID, 5*time.Second)
	if !strings.Contains(dfP3.Prompt, taskX.Task.TaskID) || strings.Contains(dfP3.Prompt, "STAGE_X_DONE_UNBLOCKED") {
		t.Fatalf("expected parent barrier released after X finished, got:\n%s", dfP3.Prompt)
	}
	finishAttemptWithReply(t, env, dfP3, "prov_plp", "acked x", protocol.AttemptSucceeded)

	// 3. Fast path (predecessor already succeeded as pure-text research with NO delivery):
	//    downstream child MUST receive predecessor's text conclusion summary!
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+parent.Task.TaskID+"/children", protocol.CreateChildTaskRequest{
		Title:        "Research Fast",
		Goal:         "Investigate caching options",
		SettlePolicy: "immediate",
	}, nil)
	var resFast protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &resFast)
	dfResFast := col.waitTask(t, resFast.Task.TaskID, 5*time.Second)
	finishAttemptWithReply(t, env, dfResFast, "prov_rf", "PURE_TEXT_RESEARCH_CONCLUSION_42", protocol.AttemptSucceeded)
	dfP4 := col.waitTask(t, parent.Task.TaskID, 5*time.Second)
	finishAttemptWithReply(t, env, dfP4, "prov_plp", "spawn impl next", protocol.AttemptSucceeded)

	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+parent.Task.TaskID+"/children", protocol.CreateChildTaskRequest{
		Title:        "Impl Fast",
		Goal:         "Implement recommended cache",
		SettlePolicy: "immediate",
		AfterTaskID:  resFast.Task.TaskID,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create fast-path child = %d: %s", code, string(raw))
	}
	var implFast protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &implFast)
	dfImplFast := col.waitTask(t, implFast.Task.TaskID, 5*time.Second)
	if !strings.Contains(dfImplFast.Prompt, "PURE_TEXT_RESEARCH_CONCLUSION_42") || !strings.Contains(dfImplFast.Prompt, "Implement recommended cache") {
		t.Fatalf("expected fast-path pipeline child prompt to preserve predecessor pure-text summary, got:\n%s", dfImplFast.Prompt)
	}
	finishAttemptWithReply(t, env, dfImplFast, "prov_if", "done", protocol.AttemptSucceeded)
}

func TestWave2R1_CrossProjectPipelineCheckpointIsolation(t *testing.T) {
	env := setupWave1Env(t)
	col := newWave2Collector(env)
	ctx := context.Background()

	code, raw := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title: "Cross-Project Parent",
		Goal:  "Coordinate demo-app -> billing-app pipeline",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create parent = %d: %s", code, string(raw))
	}
	var parent protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &parent)
	dfP1 := col.waitTask(t, parent.Task.TaskID, 5*time.Second)
	finishAttemptWithReply(t, env, dfP1, "prov_xpp", "idle", protocol.AttemptSucceeded)

	// Stage A in demo-app
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+parent.Task.TaskID+"/children", protocol.CreateChildTaskRequest{
		ProjectID:    "demo-app",
		Title:        "Demo API Stage",
		Goal:         "Update demo-app schema",
		SettlePolicy: "immediate",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create demo stage = %d: %s", code, string(raw))
	}
	var demoChild protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &demoChild)
	dfDemo := col.waitTask(t, demoChild.Task.TaskID, 5*time.Second)

	// Queued Stage B in billing-app (DIFFERENT project!) with after_task_id = demoChild
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+parent.Task.TaskID+"/children", protocol.CreateChildTaskRequest{
		ProjectID:    "billing-app",
		Title:        "Billing Consumer Queued",
		Goal:         "Consume demo schema in billing-app",
		SettlePolicy: "immediate",
		AfterTaskID:  demoChild.Task.TaskID,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create cross-project queued stage = %d: %s", code, string(raw))
	}
	var billingQueued protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &billingQueued)

	// Register a formal delivery on demoChild's attempt in demo-app before completing it.
	const demoDeliveryID = "dlv_demo_cross_001"
	now := time.Now().UnixMilli()
	if _, err := env.st.WriteDB().ExecContext(ctx, `
		INSERT INTO deliveries (
			delivery_id, project_id, task_id, attempt_id, source_machine_id, repo_identity,
			base_sha, head_sha, git_ref, kind, summary, manifest_json, created_at
		) VALUES (?, 'demo-app', ?, ?, 'hub-node', 'folder:demo-app', 'aaa111', 'bbb222', 'refs/deliveries/dlv_demo_cross_001', 'code_diff', 'Added /v2/invoice endpoint', '{"filesChanged":2,"insertions":40,"deletions":5}', ?)
	`, demoDeliveryID, demoChild.Task.TaskID, dfDemo.AttemptID, now); err != nil {
		t.Fatalf("insert demo delivery: %v", err)
	}
	if _, err := env.st.WriteDB().ExecContext(ctx, `UPDATE attempts SET output_delivery_id = ? WHERE attempt_id = ?`, demoDeliveryID, dfDemo.AttemptID); err != nil {
		t.Fatalf("bind attempt output_delivery_id: %v", err)
	}
	if _, err := env.st.WriteDB().ExecContext(ctx, `UPDATE tasks SET latest_delivery_id = ? WHERE task_id = ?`, demoDeliveryID, demoChild.Task.TaskID); err != nil {
		t.Fatalf("bind task latest_delivery_id: %v", err)
	}

	finishAttemptWithReply(t, env, dfDemo, "prov_demo", "DEMO_SCHEMA_READY_V2", protocol.AttemptSucceeded)

	// Queued billing-app child MUST NOT receive demo-app's delivery ID in InputDeliveryID,
	// while its handoff prompt MUST include both DEMO_SCHEMA_READY_V2 and dlv_demo_cross_001!
	dfBillingQ := col.waitTask(t, billingQueued.Task.TaskID, 5*time.Second)
	attBillingQ, _ := env.st.GetAttemptRecord(ctx, dfBillingQ.AttemptID)
	if dfBillingQ.InputDelivery != nil || attBillingQ.InputDeliveryID != "" {
		t.Fatalf("cross-project pipeline MUST NOT set InputDelivery to predecessor project's delivery, got frame=%+v db=%q", dfBillingQ.InputDelivery, attBillingQ.InputDeliveryID)
	}
	if !strings.Contains(dfBillingQ.Prompt, "DEMO_SCHEMA_READY_V2") || !strings.Contains(dfBillingQ.Prompt, demoDeliveryID) {
		t.Fatalf("expected cross-project queued handoff prompt to include summary & delivery ref, got:\n%s", dfBillingQ.Prompt)
	}
	finishAttemptWithReply(t, env, dfBillingQ, "prov_billq", "billing queued done", protocol.AttemptSucceeded)

	// Fast-path Stage C in billing-app after demoChild already succeeded:
	// MUST ALSO keep InputDelivery == nil / InputDeliveryID == "" while preserving summary & delivery ref in prompt!
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+parent.Task.TaskID+"/children", protocol.CreateChildTaskRequest{
		ProjectID:    "billing-app",
		Title:        "Billing Consumer Fast",
		Goal:         "Fast path cross-project follow-on",
		SettlePolicy: "immediate",
		AfterTaskID:  demoChild.Task.TaskID,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create cross-project fast stage = %d: %s", code, string(raw))
	}
	var billingFast protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &billingFast)
	dfBillingF := col.waitTask(t, billingFast.Task.TaskID, 5*time.Second)
	attBillingF, _ := env.st.GetAttemptRecord(ctx, dfBillingF.AttemptID)
	if dfBillingF.InputDelivery != nil || attBillingF.InputDeliveryID != "" {
		t.Fatalf("cross-project fast-path pipeline MUST NOT set InputDelivery, got frame=%+v db=%q", dfBillingF.InputDelivery, attBillingF.InputDeliveryID)
	}
	if !strings.Contains(dfBillingF.Prompt, "DEMO_SCHEMA_READY_V2") || !strings.Contains(dfBillingF.Prompt, demoDeliveryID) {
		t.Fatalf("expected cross-project fast-path handoff prompt to include summary & delivery ref, got:\n%s", dfBillingF.Prompt)
	}
	finishAttemptWithReply(t, env, dfBillingF, "prov_billf", "billing fast done", protocol.AttemptSucceeded)
}

func TestWave2R1_SpawnCoalescedPerItemIsolationAndFullBody(t *testing.T) {
	env := setupWave1Env(t)
	col := newWave2Collector(env)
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

func TestWave2R1_RootErrorNoFallbackAndBusDeliveredRecovery(t *testing.T) {
	env := setupWave1Env(t)
	col := newWave2Collector(env)
	ctx := context.Background()

	// 1. Create Root task R -> delegated top-level Project task P -> leaf child L (L.RootTaskID == R, L.ParentTaskID == P).
	code, raw := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title: "Root Coordinator",
		Goal:  "Root work",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create root = %d: %s", code, string(raw))
	}
	var rootTask protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &rootTask)
	dfRoot := col.waitTask(t, rootTask.Task.TaskID, 5*time.Second)

	code, raw = env.doAPI(t, http.MethodPost, "/api/projects/billing-app/tasks", protocol.CreateTaskRequest{
		Title:             "Middle Project Task",
		Goal:              "Middle work",
		DelegatedByTaskID: rootTask.Task.TaskID,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create middle task = %d: %s", code, string(raw))
	}
	var midTask protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &midTask)
	dfMid := col.waitTask(t, midTask.Task.TaskID, 5*time.Second)
	finishAttemptWithReply(t, env, dfMid, "prov_mid", "middle idle", protocol.AttemptSucceeded)

	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+midTask.Task.TaskID+"/children", protocol.CreateChildTaskRequest{
		Title:        "Leaf Worker",
		Goal:         "Leaf work",
		SettlePolicy: "immediate",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create leaf = %d: %s", code, string(raw))
	}
	var leafTask protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &leafTask)
	if leafTask.Task.RootTaskID != rootTask.Task.TaskID || leafTask.Task.ParentTaskID != midTask.Task.TaskID {
		t.Fatalf("expected leaf root=%s parent=%s, got root=%q parent=%q", rootTask.Task.TaskID, midTask.Task.TaskID, leafTask.Task.RootTaskID, leafTask.Task.ParentTaskID)
	}
	dfLeaf := col.waitTask(t, leafTask.Task.TaskID, 5*time.Second)

	// Cancel Root task R (send AttemptCancelled via Outbox) -> @root MUST return 409 ERR_TASK_CANCELLED,
	// MUST NOT silently fall back to midTask, and MUST NOT create any root_return edge!
	finishAttemptWithReply(t, env, dfRoot, "prov_root", "cancelled", protocol.AttemptCancelled)
	code, raw = env.doRunnerDelegate(t, "bus-say", map[string]any{
		"callerTaskId":    leafTask.Task.TaskID,
		"callerAttemptId": dfLeaf.AttemptID,
		"to":              "@root",
		"priority":        "urgent",
		"body":            "SOS while root cancelled",
	})
	if code != http.StatusConflict || !strings.Contains(string(raw), "ERR_TASK_CANCELLED") {
		t.Fatalf("expected 409 ERR_TASK_CANCELLED for @root on cancelled root, got %d: %s", code, string(raw))
	}
	col.assertNoTask(t, midTask.Task.TaskID, 250*time.Millisecond)
	var rootReturnCount int
	_ = env.st.ReadDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM wakeup_edges WHERE kind = 'root_return' AND to_task_id = ?`, leafTask.Task.TaskID).Scan(&rootReturnCount)
	if rootReturnCount != 0 {
		t.Fatalf("expected 0 root_return edges when @root failed on cancelled root, got %d", rootReturnCount)
	}

	// Archive Root task R -> @root MUST return 409 ERR_TASK_ARCHIVED, no fallback to midTask, 0 root_return edges!
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+rootTask.Task.TaskID+"/archive", protocol.ArchiveTaskRequest{}, nil)
	if code != http.StatusOK {
		t.Fatalf("archive root = %d: %s", code, string(raw))
	}
	code, raw = env.doRunnerDelegate(t, "bus-say", map[string]any{
		"callerTaskId":    leafTask.Task.TaskID,
		"callerAttemptId": dfLeaf.AttemptID,
		"to":              "@root",
		"priority":        "urgent",
		"body":            "SOS while root archived",
	})
	if code != http.StatusConflict || !strings.Contains(string(raw), "ERR_TASK_ARCHIVED") {
		t.Fatalf("expected 409 ERR_TASK_ARCHIVED for @root on archived root, got %d: %s", code, string(raw))
	}
	col.assertNoTask(t, midTask.Task.TaskID, 250*time.Millisecond)
	_ = env.st.ReadDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM wakeup_edges WHERE kind = 'root_return' AND to_task_id = ?`, leafTask.Task.TaskID).Scan(&rootReturnCount)
	if rootReturnCount != 0 {
		t.Fatalf("expected 0 root_return edges when @root failed on archived root, got %d", rootReturnCount)
	}
	finishAttemptWithReply(t, env, dfLeaf, "prov_leaf", "leaf done", protocol.AttemptSucceeded)
	dfMidChild := col.waitTask(t, midTask.Task.TaskID, 5*time.Second)
	finishAttemptWithReply(t, env, dfMidChild, "prov_mid", "mid done", protocol.AttemptSucceeded)

	// 2. Crash/disconnect recovery for WakeGate (bus_delivered=0) and top-level delegation edge (bus_delivered=0):
	code, raw = env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title: "Recovery Target WG",
		Goal:  "Stand by for wake gate recovery",
	}, nil)
	var targetWG protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &targetWG)
	dfTargetWG := col.waitTask(t, targetWG.Task.TaskID, 5*time.Second)
	finishAttemptWithReply(t, env, dfTargetWG, "prov_twg", "idle", protocol.AttemptSucceeded)

	code, raw = env.doAPI(t, http.MethodPost, "/api/projects/billing-app/tasks", protocol.CreateTaskRequest{
		Title: "Recovery Target Deleg",
		Goal:  "Stand by for delegation recovery",
	}, nil)
	var targetDeleg protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &targetDeleg)
	dfTargetDeleg := col.waitTask(t, targetDeleg.Task.TaskID, 5*time.Second)
	finishAttemptWithReply(t, env, dfTargetDeleg, "prov_tdel", "idle", protocol.AttemptSucceeded)

	// Insert synthetic already-triggered WakeGate (bus_delivered=0) & already-fired delegation edge (bus_delivered=0)
	// simulating Hub crash right after SQLite commit before bus.Say succeeded.
	now := time.Now().UnixMilli()
	const wgID = "wgt_recover_test_01"
	const edgID = "edg_recover_test_01"
	if _, err := env.st.WriteDB().ExecContext(ctx, `
		INSERT INTO wake_gates (
			gate_id, target_mailbox, title, required_facts_json, satisfied_facts_json,
			not_during_presence_json, wake_prompt, meta_json, state, bus_delivered, created_at, updated_at, triggered_at
		) VALUES (?, ?, 'Recovered Gate', '["f:ok"]', '{"f:ok":"done"}', '[]', 'RECOVERED_WAKE_GATE_PAYLOAD', '{}', 'triggered', 0, ?, ?, ?)
	`, wgID, "task:"+targetWG.Task.TaskID, now, now, now); err != nil {
		t.Fatalf("insert undelivered wake_gate: %v", err)
	}
	payloadJSON := fmt.Sprintf(`{"attemptId":%q,"terminalState":"succeeded"}`, dfMidChild.AttemptID)
	if _, err := env.st.WriteDB().ExecContext(ctx, `
		INSERT INTO wakeup_edges (
			edge_id, from_task_id, to_task_id, kind, policy, forward_delivery, payload_json, state, bus_delivered, created_at, fired_at
		) VALUES (?, ?, ?, 'delegation', 'on_terminal_once', 1, ?, 'fired', 0, ?, ?)
	`, edgID, midTask.Task.TaskID, targetDeleg.Task.TaskID, payloadJSON, now, now); err != nil {
		t.Fatalf("insert undelivered delegation edge: %v", err)
	}

	env.srv.RecoverPendingWave2Work(ctx)

	dfWGWoke := col.waitTask(t, targetWG.Task.TaskID, 6*time.Second)
	if !strings.Contains(dfWGWoke.Prompt, "RECOVERED_WAKE_GATE_PAYLOAD") {
		t.Fatalf("expected WakeGate recovery wakeup, got:\n%s", dfWGWoke.Prompt)
	}
	finishAttemptWithReply(t, env, dfWGWoke, "prov_twg", "wg handled", protocol.AttemptSucceeded)

	dfDelegWoke := col.waitTask(t, targetDeleg.Task.TaskID, 6*time.Second)
	if !strings.Contains(dfDelegWoke.Prompt, "Orbit 委派任务已完成") || !strings.Contains(dfDelegWoke.Prompt, midTask.Task.TaskID) {
		t.Fatalf("expected delegation edge recovery wakeup, got:\n%s", dfDelegWoke.Prompt)
	}
	finishAttemptWithReply(t, env, dfDelegWoke, "prov_tdel", "deleg handled", protocol.AttemptSucceeded)

	var wgDelivered, edgDelivered int
	_ = env.st.ReadDB().QueryRowContext(ctx, `SELECT bus_delivered FROM wake_gates WHERE gate_id = ?`, wgID).Scan(&wgDelivered)
	_ = env.st.ReadDB().QueryRowContext(ctx, `SELECT bus_delivered FROM wakeup_edges WHERE edge_id = ?`, edgID).Scan(&edgDelivered)
	if wgDelivered != 1 || edgDelivered != 1 {
		t.Fatalf("expected bus_delivered=1 for both recovered records, got wg=%d edg=%d", wgDelivered, edgDelivered)
	}

	// Running recovery a second time MUST NOT deliver duplicates!
	env.srv.RecoverPendingWave2Work(ctx)
	col.assertNoTask(t, targetWG.Task.TaskID, 300*time.Millisecond)
	col.assertNoTask(t, targetDeleg.Task.TaskID, 300*time.Millisecond)
}
