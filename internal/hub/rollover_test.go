package hub_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/coder/websocket"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

type capturedRunnerFrames struct {
	dispatches chan protocol.AttemptDispatchFrame
	cancels    chan protocol.AttemptCancelFrame
	closes     chan protocol.SessionCloseFrame
}

func dialRolloverTestRunner(t *testing.T, ctx context.Context, wsURL, machineID, instanceID, token string) (*websocket.Conn, *capturedRunnerFrames) {
	t.Helper()
	hdr := http.Header{}
	hdr.Set("X-Orbit-Machine-Id", machineID)
	hdr.Set("Authorization", "Bearer "+token)
	conn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{HTTPHeader: hdr})
	if err != nil {
		t.Fatalf("dial runner ws: %v", err)
	}
	sendRunnerJSON(t, ctx, conn, protocol.RunnerHelloFrame{
		Type:             protocol.RunnerMsgHello,
		ProtocolVersion:  1,
		MachineID:        machineID,
		RunnerInstanceID: instanceID,
		RunnerVersion:    "0.3.2-test",
		Adapters:         []protocol.Adapter{protocol.AdapterAgy},
	})
	readCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if _, _, err := conn.Read(readCtx); err != nil {
		t.Fatalf("read hub.welcome: %v", err)
	}
	frames := &capturedRunnerFrames{
		dispatches: make(chan protocol.AttemptDispatchFrame, 32),
		cancels:    make(chan protocol.AttemptCancelFrame, 16),
		closes:     make(chan protocol.SessionCloseFrame, 16),
	}
	go func() {
		for {
			_, data, err := conn.Read(ctx)
			if err != nil {
				return
			}
			var h protocol.RunnerFrameHeader
			if json.Unmarshal(data, &h) != nil {
				continue
			}
			switch h.Type {
			case protocol.RunnerMsgAttemptDispatch:
				var f protocol.AttemptDispatchFrame
				if json.Unmarshal(data, &f) == nil {
					frames.dispatches <- f
				}
			case protocol.RunnerMsgAttemptCancel:
				var f protocol.AttemptCancelFrame
				if json.Unmarshal(data, &f) == nil {
					frames.cancels <- f
				}
			case protocol.RunnerMsgSessionClose:
				var f protocol.SessionCloseFrame
				if json.Unmarshal(data, &f) == nil {
					frames.closes <- f
				}
			}
		}
	}()
	return conn, frames
}

func waitDispatch(t *testing.T, ch <-chan protocol.AttemptDispatchFrame) protocol.AttemptDispatchFrame {
	t.Helper()
	select {
	case df := <-ch:
		return df
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for attempt.dispatch")
		return protocol.AttemptDispatchFrame{}
	}
}

func waitCancel(t *testing.T, ch <-chan protocol.AttemptCancelFrame) protocol.AttemptCancelFrame {
	t.Helper()
	select {
	case cf := <-ch:
		return cf
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for attempt.cancel")
		return protocol.AttemptCancelFrame{}
	}
}

func sendOutboxTurnResult(
	t *testing.T,
	ctx context.Context,
	conn *websocket.Conn,
	df protocol.AttemptDispatchFrame,
	provSID string,
	worktree string,
	replyText string,
	usageUsed int64,
	usageSize int64,
	finalState protocol.AttemptState,
) {
	t.Helper()
	seq := int64(1)
	items := []protocol.OutboxItem{
		{
			OutboxSeq: seq,
			EventID:   df.AttemptID + ":run",
			FrameType: protocol.OutboxFrameState,
			Payload: map[string]any{
				"state":             string(protocol.AttemptRunning),
				"providerSessionId": provSID,
				"worktreePath":      worktree,
			},
		},
	}
	seq++
	if replyText != "" {
		items = append(items, protocol.OutboxItem{
			OutboxSeq: seq,
			EventID:   df.AttemptID + ":msg",
			FrameType: protocol.OutboxFrameEvents,
			Payload: map[string]any{
				"kind":       string(protocol.EventACPMessageBatch),
				"visibility": string(protocol.VisibilityRawACP),
				"actorKind":  string(protocol.ActorAgent),
				"actorId":    string(df.Adapter),
				"payload":    map[string]any{"text": replyText},
			},
		})
		seq++
	}
	if usageUsed > 0 || usageSize > 0 {
		items = append(items, protocol.OutboxItem{
			OutboxSeq: seq,
			EventID:   df.AttemptID + ":usage",
			FrameType: protocol.OutboxFrameEvents,
			Payload: map[string]any{
				"kind":       string(protocol.EventACPUsage),
				"visibility": string(protocol.VisibilityRawACP),
				"actorKind":  string(protocol.ActorAgent),
				"actorId":    string(df.Adapter),
				"payload":    map[string]any{"used": usageUsed, "size": usageSize},
			},
		})
		seq++
	}
	finPayload := map[string]any{
		"state":             string(finalState),
		"providerSessionId": provSID,
		"worktreePath":      worktree,
	}
	if finalState == protocol.AttemptSucceeded {
		finPayload["stopReason"] = "end_turn"
	} else {
		finPayload["errorCode"] = "TEST_ERR"
		finPayload["errorDetail"] = "simulated failure"
	}
	items = append(items, protocol.OutboxItem{
		OutboxSeq: seq,
		EventID:   df.AttemptID + ":fin",
		FrameType: protocol.OutboxFrameState,
		Payload:   finPayload,
	})
	sendRunnerJSON(t, ctx, conn, protocol.AttemptOutboxBatchFrame{
		Type:       protocol.RunnerMsgOutboxBatch,
		AttemptID:  df.AttemptID,
		LeaseToken: df.LeaseToken,
		Items:      items,
	})
}


func waitRolloverAttemptFinal(t *testing.T, ctx context.Context, st *store.Store, attemptID string, want protocol.AttemptState) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		att, err := st.GetAttemptRecord(ctx, attemptID)
		if err == nil && att.State == want {
			return
		}
		time.Sleep(8 * time.Millisecond)
	}
	t.Fatalf("attempt %s did not reach state %s", attemptID, want)
}

func waitRolloverStatuses(t *testing.T, tsURL, taskID string, want []string) protocol.TaskTimelineResponse {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	wantJoined := strings.Join(want, ",")
	var last protocol.TaskTimelineResponse
	var got []string
	for time.Now().Before(deadline) {
		resp, body := doJSONReq(t, http.MethodGet, tsURL+"/api/tasks/"+taskID+"/timeline", nil, nil)
		if resp.StatusCode == http.StatusOK && json.Unmarshal(body, &last) == nil {
			got = nil
			for _, ev := range last.Events {
				if ev.Kind == protocol.EventSessionRollover {
					if st, ok := ev.Payload["status"].(string); ok {
						got = append(got, st)
					}
				}
			}
			if strings.Join(got, ",") == wantJoined {
				return last
			}
		}
		time.Sleep(8 * time.Millisecond)
	}
	t.Fatalf("rollover statuses = %v, want %v", got, want)
	return last
}

func TestHubRolloverSettingsAPI(t *testing.T) {
	t.Parallel()
	_, _, ts, _ := setupSubsessionHub(t)

	// GET returns canonical defaults
	resp, body := doJSONReq(t, http.MethodGet, ts.URL+"/api/v1/settings/rollover", nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET rollover settings failed (%d): %s", resp.StatusCode, string(body))
	}
	var cfg protocol.SessionRolloverConfig
	if err := json.Unmarshal(body, &cfg); err != nil {
		t.Fatal(err)
	}
	if cfg != protocol.DefaultSessionRolloverConfig() {
		t.Fatalf("default settings mismatch: got %+v", cfg)
	}

	// Partial PUT updates only specified fields and persists
	resp, body = doJSONReq(t, http.MethodPut, ts.URL+"/api/v1/settings/rollover", map[string]any{
		"minTokens":      250000,
		"minDeltaTokens": 60000,
	}, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PUT rollover settings failed (%d): %s", resp.StatusCode, string(body))
	}
	_ = json.Unmarshal(body, &cfg)
	if cfg.MinTokens != 250000 || cfg.MinDeltaTokens != 60000 || cfg.MaxTokens != 350000 || !cfg.Enabled {
		t.Fatalf("unexpected updated config: %+v", cfg)
	}

	// Invalid PUT rejected with 400
	resp, body = doJSONReq(t, http.MethodPut, ts.URL+"/api/v1/settings/rollover", map[string]any{
		"minTokens": 500000,
		"maxTokens": 300000,
	}, nil)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid rollover settings, got %d: %s", resp.StatusCode, string(body))
	}
}

func TestHubManualRolloverWarmSealLazyRenewAndPAExclusion(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, st, ts, runnerToken := setupSubsessionHub(t)
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws/runner"
	conn, frames := dialRolloverTestRunner(t, ctx, wsURL, "hub-node", "inst_ro_1", runnerToken)
	defer conn.Close(websocket.StatusNormalClosure, "done")

	// PA/Hebi8 task MUST reject /rollover with 409
	hebi8Task, _, err := st.EnsureHebi8MainTask(ctx, protocol.AdapterAgy)
	if err != nil {
		t.Fatal(err)
	}
	resp, body := doJSONReq(t, http.MethodPost, ts.URL+"/api/tasks/"+hebi8Task.TaskID+"/followup", protocol.FollowupTaskRequest{
		Message: "/rollover focus on invariants",
	}, nil)
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 for /rollover on PA/Hebi8, got %d: %s", resp.StatusCode, string(body))
	}

	// Create normal task & complete turn 1 on prov_gen1 (usage 320K / 1M; disable auto-rollover so manual path is tested cleanly)
	doJSONReq(t, http.MethodPut, ts.URL+"/api/v1/settings/rollover", map[string]any{"enabled": false}, nil)
	resp, body = doJSONReq(t, http.MethodPost, ts.URL+"/api/projects/_scratch/tasks", protocol.CreateTaskRequest{
		Title:   "Linear Rollover Demo",
		Goal:    "Build search indexing pipeline",
		Adapter: protocol.AdapterAgy,
	}, nil)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create task failed (%d): %s", resp.StatusCode, string(body))
	}
	var created protocol.CreateTaskResponse
	_ = json.Unmarshal(body, &created)
	taskID := created.Task.TaskID

	df1 := waitDispatch(t, frames.dispatches)
	wtPath := df1.WorktreePath
	sendOutboxTurnResult(t, ctx, conn, df1, "prov_gen1", wtPath, "Indexed phase 1 cleanly.", 320_000, 1_000_000, protocol.AttemptSucceeded)

	// Wait for turn 1 to settle
	var tl1 protocol.TaskTimelineResponse
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		r, b := doJSONReq(t, http.MethodGet, ts.URL+"/api/tasks/"+taskID+"/timeline", nil, nil)
		if r.StatusCode == http.StatusOK && json.Unmarshal(b, &tl1) == nil && tl1.Task.ActiveAttemptID == "" {
			break
		}
		time.Sleep(8 * time.Millisecond)
	}
	readyBeforeRollover := tl1.Task.ReadyVersion

	// Send manual `/rollover preserve index schema`
	resp, body = doJSONReq(t, http.MethodPost, ts.URL+"/api/tasks/"+taskID+"/followup", protocol.FollowupTaskRequest{
		Message: "/rollover preserve index schema",
	}, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("manual /rollover failed (%d): %s", resp.StatusCode, string(body))
	}
	var roResp protocol.FollowupTaskResponse
	_ = json.Unmarshal(body, &roResp)
	if roResp.Rollover == nil || roResp.Rollover.Status != protocol.RolloverStatusSealing {
		t.Fatalf("expected sealing status from manual /rollover, got %+v", roResp)
	}

	// Runner receives hidden warm rollover_seal on prov_gen1 WITHOUT TemporaryThoughtLevel on agy
	// so changing thought_level never invalidates agy's underlying prefix KV cache.
	dfSeal := waitDispatch(t, frames.dispatches)
	if dfSeal.TriggerKind != protocol.TriggerRolloverSeal || dfSeal.TemporaryThoughtLevel != "" || dfSeal.ForceNewProviderSession {
		t.Fatalf("unexpected warm seal dispatch frame: trigger=%q tempThought=%q forceNew=%v", dfSeal.TriggerKind, dfSeal.TemporaryThoughtLevel, dfSeal.ForceNewProviderSession)
	}
	if dfSeal.ProviderSessionID != "prov_gen1" {
		t.Fatalf("warm seal must run on prov_gen1, got %q", dfSeal.ProviderSessionID)
	}
	if !strings.Contains(dfSeal.Prompt, "preserve index schema") {
		t.Fatalf("warm seal prompt missing user hint: %q", dfSeal.Prompt)
	}

	// Reject second concurrent /rollover with 409
	resp2, _ := doJSONReq(t, http.MethodPost, ts.URL+"/api/tasks/"+taskID+"/followup", protocol.FollowupTaskRequest{
		Message: "/rollover",
	}, nil)
	if resp2.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 for concurrent /rollover, got %d", resp2.StatusCode)
	}

	// Complete warm :seal with structured JSON handoff
	sealJSON := `{"goalAndPlan":"Search indexing phase 2","lockedInvariants":["Keep index schema v2"],"decisionsAndDeadEnds":["Use BM25"],"workspaceFacts":"wt clean","openAndNext":"Add query ranker","oneLiner":"Phase 1 indexed"}`
	sendOutboxTurnResult(t, ctx, conn, dfSeal, "prov_gen1", wtPath, sealJSON, 325_000, 1_000_000, protocol.AttemptSucceeded)

	// Wait for sealed status; verify readyVersion NOT bumped and Attempts still == 1
	tlSealed := waitRolloverStatuses(t, ts.URL, taskID, []string{"sealing", "sealed"})
	if tlSealed.Task.ReadyVersion != readyBeforeRollover {
		t.Fatalf("warm seal bumped readyVersion: got %d want %d", tlSealed.Task.ReadyVersion, readyBeforeRollover)
	}
	if len(tlSealed.Attempts) != 1 {
		t.Fatalf("warm seal leaked into visible Attempts: %+v", tlSealed.Attempts)
	}

	// Now send next normal user message -> Form B lazy :renew starts automatically!
	resp, body = doJSONReq(t, http.MethodPost, ts.URL+"/api/tasks/"+taskID+"/followup", protocol.FollowupTaskRequest{
		Message: "Implement the BM25 ranker now",
	}, nil)
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("followup during lazy renew expected 202, got %d: %s", resp.StatusCode, string(body))
	}

	// Runner receives hidden rollover_renew with ForceNewProviderSession=true, empty ProviderSessionID, SAME worktree, and handoff brief!
	dfRenew := waitDispatch(t, frames.dispatches)
	if dfRenew.TriggerKind != protocol.TriggerRolloverRenew || !dfRenew.ForceNewProviderSession || dfRenew.ProviderSessionID != "" || dfRenew.TemporaryThoughtLevel != "low" {
		t.Fatalf("unexpected renew dispatch frame: trigger=%q forceNew=%v provSID=%q tempThought=%q", dfRenew.TriggerKind, dfRenew.ForceNewProviderSession, dfRenew.ProviderSessionID, dfRenew.TemporaryThoughtLevel)
	}
	if dfRenew.WorktreePath != wtPath {
		t.Fatalf("renew worktree mismatch: got %q want %q", dfRenew.WorktreePath, wtPath)
	}
	if !strings.Contains(dfRenew.Prompt, "<session_rollover_handoff") || !strings.Contains(dfRenew.Prompt, "Keep index schema v2") {
		t.Fatalf("renew handoff prompt missing expected tags/invariants: %q", dfRenew.Prompt)
	}
	if utf8.RuneCountInString(dfRenew.Prompt) > 22500 {
		t.Fatalf("renew handoff prompt exceeded 22500 runes: %d", utf8.RuneCountInString(dfRenew.Prompt))
	}

	// Complete :renew on brand-new ACP session prov_gen2 with 18K usage -> held user message dispatches IMMEDIATELY!
	sendOutboxTurnResult(t, ctx, conn, dfRenew, "prov_gen2", wtPath, "Ready.", 18_000, 1_000_000, protocol.AttemptSucceeded)

	dfUser2 := waitDispatch(t, frames.dispatches)
	if dfUser2.TriggerKind != protocol.TriggerFollowup || dfUser2.ProviderSessionID != "prov_gen2" || dfUser2.WorktreePath != wtPath {
		t.Fatalf("user turn 2 expected prov_gen2 in %q, got trigger=%q provSID=%q wt=%q", wtPath, dfUser2.TriggerKind, dfUser2.ProviderSessionID, dfUser2.WorktreePath)
	}
	if !strings.Contains(dfUser2.Prompt, "Implement the BM25 ranker now") {
		t.Fatalf("user turn 2 prompt mismatch: %q", dfUser2.Prompt)
	}

	// Verify timeline shows sealing -> sealed -> switching -> done with usedBefore=320000 & usedAfter=18000,
	// and visible Attempts ONLY contains turn 1 and turn 2 (zero :seal / :renew attempts!).
	tlDone := waitRolloverStatuses(t, ts.URL, taskID, []string{"sealing", "sealed", "switching", "done"})
	if len(tlDone.Attempts) != 2 {
		t.Fatalf("expected exactly 2 visible attempts, got %d: %+v", len(tlDone.Attempts), tlDone.Attempts)
	}
	var doneEv protocol.EventRecord
	for _, ev := range tlDone.Events {
		if ev.Kind == protocol.EventSessionRollover && ev.Payload["status"] == "done" {
			doneEv = ev
		}
	}
	if int64(doneEv.Payload["usedBefore"].(float64)) != 320_000 || int64(doneEv.Payload["usedAfter"].(float64)) != 18_000 {
		t.Fatalf("done event token counts mismatch: %+v", doneEv.Payload)
	}
	if int(doneEv.Payload["generation"].(float64)) != 2 {
		t.Fatalf("done event generation mismatch: %+v", doneEv.Payload)
	}
}

func TestHubColdFallbackOnDegradedCompactAndWarmSealFailure(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, st, ts, runnerToken := setupSubsessionHub(t)
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws/runner"
	conn, frames := dialRolloverTestRunner(t, ctx, wsURL, "hub-node", "inst_cold", runnerToken)
	defer conn.Close(websocket.StatusNormalClosure, "done")

	doJSONReq(t, http.MethodPut, ts.URL+"/api/v1/settings/rollover", map[string]any{"enabled": false}, nil)

	// Subtest 1: Sharp usage drop >35% and >40K flags degraded_by_native_compact -> /rollover uses Cold Fallback (no warm seal attempt!)
	resp, body := doJSONReq(t, http.MethodPost, ts.URL+"/api/projects/_scratch/tasks", protocol.CreateTaskRequest{
		Title:   "Cold Fallback Degraded",
		Goal:    "Keep API v1 backwards compatible",
		Adapter: protocol.AdapterAgy,
	}, nil)
	var c1 protocol.CreateTaskResponse
	_ = json.Unmarshal(body, &c1)
	df1 := waitDispatch(t, frames.dispatches)
	// First turn peaks at 200K
	sendOutboxTurnResult(t, ctx, conn, df1, "prov_deg1", df1.WorktreePath, "Phase 1 done", 200_000, 1_000_000, protocol.AttemptSucceeded)
	waitRolloverAttemptFinal(t, ctx, st, df1.AttemptID, protocol.AttemptSucceeded)

	// Second turn reports sharp drop to 80K (>35% and >40K drop) -> marks degraded_by_native_compact=true!
	doJSONReq(t, http.MethodPost, ts.URL+"/api/tasks/"+c1.Task.TaskID+"/followup", protocol.FollowupTaskRequest{Message: "Next step"}, nil)
	df2 := waitDispatch(t, frames.dispatches)
	sendOutboxTurnResult(t, ctx, conn, df2, "prov_deg1", df1.WorktreePath, "Done after native compact", 80_000, 1_000_000, protocol.AttemptSucceeded)

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		roSt, _ := st.GetTaskRolloverState(ctx, c1.Task.TaskID)
		if roSt.DegradedByNativeCompact {
			break
		}
		time.Sleep(8 * time.Millisecond)
	}
	roSt, _ := st.GetTaskRolloverState(ctx, c1.Task.TaskID)
	if !roSt.DegradedByNativeCompact {
		t.Fatal("expected degraded_by_native_compact=true after >35% & >40K usage drop")
	}

	// Now /rollover MUST skip warm :seal and commit Cold Fallback immediately!
	resp, body = doJSONReq(t, http.MethodPost, ts.URL+"/api/tasks/"+c1.Task.TaskID+"/followup", protocol.FollowupTaskRequest{
		Message: "/rollover keep backwards compat",
	}, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("cold /rollover failed (%d): %s", resp.StatusCode, string(body))
	}
	waitRolloverStatuses(t, ts.URL, c1.Task.TaskID, []string{"sealing", "sealed"})
	roSt, _ = st.GetTaskRolloverState(ctx, c1.Task.TaskID)
	if roSt.PendingSwitch == nil || roSt.PendingSwitch.SealMode != "cold" {
		t.Fatalf("expected cold pendingSwitch, got %+v", roSt.PendingSwitch)
	}
	if !strings.Contains(roSt.PendingSwitch.HandoffPrompt, "Keep API v1 backwards compatible") ||
		!strings.Contains(roSt.PendingSwitch.HandoffPrompt, "keep backwards compat") {
		t.Fatalf("cold handoff prompt missing goal or hint: %q", roSt.PendingSwitch.HandoffPrompt)
	}
	if utf8.RuneCountInString(roSt.PendingSwitch.HandoffPrompt) > 22500 {
		t.Fatalf("cold handoff prompt exceeded 22500 runes: %d", utf8.RuneCountInString(roSt.PendingSwitch.HandoffPrompt))
	}

	// Subtest 2: Warm :seal fails -> automatically commits Cold Fallback!
	_, body = doJSONReq(t, http.MethodPost, ts.URL+"/api/projects/_scratch/tasks", protocol.CreateTaskRequest{
		Title:   "Warm Seal Fail Fallback",
		Goal:    "Migrate storage layer",
		Adapter: protocol.AdapterAgy,
	}, nil)
	var c2 protocol.CreateTaskResponse
	_ = json.Unmarshal(body, &c2)
	dfA := waitDispatch(t, frames.dispatches)
	sendOutboxTurnResult(t, ctx, conn, dfA, "prov_wf1", dfA.WorktreePath, "Storage analyzed", 150_000, 1_000_000, protocol.AttemptSucceeded)
	waitRolloverAttemptFinal(t, ctx, st, dfA.AttemptID, protocol.AttemptSucceeded)

	doJSONReq(t, http.MethodPost, ts.URL+"/api/tasks/"+c2.Task.TaskID+"/followup", protocol.FollowupTaskRequest{Message: "/rollover"}, nil)
	dfSealFail := waitDispatch(t, frames.dispatches)
	if dfSealFail.TriggerKind != protocol.TriggerRolloverSeal {
		t.Fatalf("expected warm seal dispatch, got %q", dfSealFail.TriggerKind)
	}
	sendOutboxTurnResult(t, ctx, conn, dfSealFail, "prov_wf1", dfA.WorktreePath, "", 0, 0, protocol.AttemptFailed)

	waitRolloverStatuses(t, ts.URL, c2.Task.TaskID, []string{"sealing", "sealed"})
	roSt2, _ := st.GetTaskRolloverState(ctx, c2.Task.TaskID)
	if roSt2.PendingSwitch == nil || roSt2.PendingSwitch.SealMode != "cold" {
		t.Fatalf("expected cold fallback after warm seal failure, got %+v", roSt2.PendingSwitch)
	}
}

func TestHubProactiveAutoRolloverPreemptionAndRenewFailureFallback(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, st, ts, runnerToken := setupSubsessionHub(t)
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws/runner"
	conn, frames := dialRolloverTestRunner(t, ctx, wsURL, "hub-node", "inst_auto", runnerToken)
	defer conn.Close(websocket.StatusNormalClosure, "done")

	// Enable auto-rollover with default thresholds (for 1M window -> 350K threshold, minDelta=80K).
	doJSONReq(t, http.MethodPut, ts.URL+"/api/v1/settings/rollover", protocol.DefaultSessionRolloverConfig(), nil)

	_, body := doJSONReq(t, http.MethodPost, ts.URL+"/api/projects/_scratch/tasks", protocol.CreateTaskRequest{
		Title:   "Auto Rollover + Preempt",
		Goal:    "Refactor router",
		Adapter: protocol.AdapterAgy,
	}, nil)
	var created protocol.CreateTaskResponse
	_ = json.Unmarshal(body, &created)
	taskID := created.Task.TaskID

	// Turn 1 finishes at 360K / 1M (>= 350K threshold and >= 80K delta) -> automatically starts background auto :seal!
	df1 := waitDispatch(t, frames.dispatches)
	wt := df1.WorktreePath
	sendOutboxTurnResult(t, ctx, conn, df1, "prov_auto1", wt, "Router step 1 done", 360_000, 1_000_000, protocol.AttemptSucceeded)

	dfAutoSeal := waitDispatch(t, frames.dispatches)
	if dfAutoSeal.TriggerKind != protocol.TriggerRolloverSeal {
		t.Fatalf("expected proactive auto rollover_seal dispatch, got %q", dfAutoSeal.TriggerKind)
	}

	// Preemption: user sends a normal message while auto :seal is in flight!
	resp, body := doJSONReq(t, http.MethodPost, ts.URL+"/api/tasks/"+taskID+"/followup", protocol.FollowupTaskRequest{
		Message: "Quick question before rollover",
		Mode:    protocol.FollowupModeQueue,
	}, nil)
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("preempting followup expected 202, got %d: %s", resp.StatusCode, string(body))
	}
	cf := waitCancel(t, frames.cancels)
	if cf.AttemptID != dfAutoSeal.AttemptID {
		t.Fatalf("expected cancel for auto seal %s, got %s", dfAutoSeal.AttemptID, cf.AttemptID)
	}

	// Runner confirms cancellation of auto :seal -> Hub emits silent interrupted (auto) AND dispatches user's message immediately!
	sendOutboxTurnResult(t, ctx, conn, dfAutoSeal, "prov_auto1", wt, "", 0, 0, protocol.AttemptCancelled)

	dfUserPreempt := waitDispatch(t, frames.dispatches)
	if dfUserPreempt.TriggerKind != protocol.TriggerFollowup || !strings.Contains(dfUserPreempt.Prompt, "Quick question before rollover") {
		t.Fatalf("expected preempting user message to dispatch immediately, got trigger=%q prompt=%q", dfUserPreempt.TriggerKind, dfUserPreempt.Prompt)
	}
	// Verify pendingSwitch was NOT armed and interrupted event has trigger="auto"
	tlInt := waitRolloverStatuses(t, ts.URL, taskID, []string{"sealing", "interrupted"})
	var intEv protocol.EventRecord
	for _, ev := range tlInt.Events {
		if ev.Kind == protocol.EventSessionRollover && ev.Payload["status"] == "interrupted" {
			intEv = ev
		}
	}
	if intEv.Payload["trigger"] != "auto" {
		t.Fatalf("expected trigger=auto on interrupted event, got %+v", intEv.Payload)
	}

	// Now finish dfUserPreempt at 370K / 1M -> auto :seal kicks off again; let it succeed this time!
	sendOutboxTurnResult(t, ctx, conn, dfUserPreempt, "prov_auto1", wt, "Answered quick question", 370_000, 1_000_000, protocol.AttemptSucceeded)
	dfAutoSeal2 := waitDispatch(t, frames.dispatches)
	if dfAutoSeal2.TriggerKind != protocol.TriggerRolloverSeal {
		t.Fatalf("expected second auto seal, got %q", dfAutoSeal2.TriggerKind)
	}
	sendOutboxTurnResult(t, ctx, conn, dfAutoSeal2, "prov_auto1", wt, `{"goalAndPlan":"Finish router","lockedInvariants":["Zero downtime"],"openAndNext":"Test routes","oneLiner":"Router step 2"}`, 372_000, 1_000_000, protocol.AttemptSucceeded)
	waitRolloverStatuses(t, ts.URL, taskID, []string{"sealing", "interrupted", "sealing", "sealed"})

	// Now send next user message -> lazy :renew starts -> SIMULATE :renew FAILURE!
	doJSONReq(t, http.MethodPost, ts.URL+"/api/tasks/"+taskID+"/followup", protocol.FollowupTaskRequest{
		Message: "Run integration tests now",
	}, nil)
	dfRenewFail := waitDispatch(t, frames.dispatches)
	if dfRenewFail.TriggerKind != protocol.TriggerRolloverRenew || !dfRenewFail.ForceNewProviderSession {
		t.Fatalf("expected rollover_renew dispatch, got %+v", dfRenewFail)
	}
	sendOutboxTurnResult(t, ctx, conn, dfRenewFail, "", wt, "", 0, 0, protocol.AttemptFailed)

	// User MUST NOT be stuck! Hub emits status=failed, clears pendingSwitch, and immediately dispatches
	// the held user message with <session_rollover_fallback> header on a fresh session!
	dfFallbackUser := waitDispatch(t, frames.dispatches)
	if dfFallbackUser.TriggerKind != protocol.TriggerFollowup || !dfFallbackUser.ForceNewProviderSession || dfFallbackUser.ProviderSessionID != "" {
		t.Fatalf("fallback user turn expected fresh session, got trigger=%q forceNew=%v provSID=%q", dfFallbackUser.TriggerKind, dfFallbackUser.ForceNewProviderSession, dfFallbackUser.ProviderSessionID)
	}
	if !strings.Contains(dfFallbackUser.Prompt, "<session_rollover_fallback") || !strings.Contains(dfFallbackUser.Prompt, "Run integration tests now") {
		t.Fatalf("fallback user turn missing fallback header or user message: %q", dfFallbackUser.Prompt)
	}
	waitRolloverStatuses(t, ts.URL, taskID, []string{"sealing", "interrupted", "sealing", "sealed", "switching", "failed"})
	roSt, _ := st.GetTaskRolloverState(ctx, taskID)
	if roSt.PendingSwitch != nil || roSt.ActiveRunID != "" {
		t.Fatalf("expected cleared pendingSwitch and activeRunId after renew failure fallback, got %+v", roSt)
	}
}

// P0 #2: Orphan recovery running right after IngestOutboxBatch completes rollover_renew (AttemptSucceeded)
// replays from authoritative PendingSettlement, emits ONLY `done`, keeps prov_gen2 live, and prevents duplicate emission.
func TestHubOrphanRecoveryReplaysCompletedRenewWithoutFalseFailure(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	srv, st, ts, runnerToken := setupSubsessionHub(t)
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws/runner"
	conn, frames := dialRolloverTestRunner(t, ctx, wsURL, "hub-node", "inst_race2", runnerToken)
	defer conn.Close(websocket.StatusNormalClosure, "done")

	doJSONReq(t, http.MethodPut, ts.URL+"/api/v1/settings/rollover", map[string]any{"enabled": false}, nil)
	_, body := doJSONReq(t, http.MethodPost, ts.URL+"/api/projects/_scratch/tasks", protocol.CreateTaskRequest{
		Title: "Orphan Recovery Race", Goal: "Keep prov_gen2 live", Adapter: protocol.AdapterAgy,
	}, nil)
	var created protocol.CreateTaskResponse
	_ = json.Unmarshal(body, &created)
	taskID := created.Task.TaskID

	df1 := waitDispatch(t, frames.dispatches)
	wt := df1.WorktreePath
	sendOutboxTurnResult(t, ctx, conn, df1, "prov_gen1", wt, "Turn 1 done", 200_000, 1_000_000, protocol.AttemptSucceeded)
	waitRolloverAttemptFinal(t, ctx, st, df1.AttemptID, protocol.AttemptSucceeded)

	// Stage pendingSwitch via manual /rollover warm seal -> succeeded.
	doJSONReq(t, http.MethodPost, ts.URL+"/api/tasks/"+taskID+"/followup", protocol.FollowupTaskRequest{Message: "/rollover"}, nil)
	dfSeal := waitDispatch(t, frames.dispatches)
	sendOutboxTurnResult(t, ctx, conn, dfSeal, "prov_gen1", wt, `{"goalAndPlan":"Keep prov_gen2","openAndNext":"Step 2","oneLiner":"T1"}`, 205_000, 1_000_000, protocol.AttemptSucceeded)
	waitRolloverStatuses(t, ts.URL, taskID, []string{"sealing", "sealed"})

	// Start lazy :renew on user message.
	doJSONReq(t, http.MethodPost, ts.URL+"/api/tasks/"+taskID+"/followup", protocol.FollowupTaskRequest{Message: "Run step 2 on gen2"}, nil)
	dfRenew := waitDispatch(t, frames.dispatches)

	// Directly ingest renew AttemptSucceeded into Store (exact race window BEFORE onOutboxBatchRolloverHooks runs!).
	ingestRes, err := st.IngestOutboxBatch(ctx, "hub-node", "inst_race2", protocol.AttemptOutboxBatchFrame{
		AttemptID: dfRenew.AttemptID, LeaseToken: dfRenew.LeaseToken,
		Items: []protocol.OutboxItem{{
			OutboxSeq: 1, EventID: "ev_renew_race_ok", FrameType: protocol.OutboxFrameState,
			Payload: map[string]any{
				"state": string(protocol.AttemptSucceeded), "stopReason": "end_turn",
				"providerSessionId": "prov_gen2", "worktreePath": wt,
			},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Simulate periodic orphan scanner running BEFORE onOutboxBatchRolloverHooks!
	srv.RecoverOrphanedRolloverRunsForTest(ctx)
	// Then normal outbox hook runs immediately afterwards!
	srv.OnOutboxBatchRolloverHooksForTest(ctx, dfRenew.AttemptID, ingestRes)

	// Held user turn MUST dispatch on prov_gen2 (NOT fallback fresh session!), and timeline MUST show done (ZERO failed)!
	dfUser2 := waitDispatch(t, frames.dispatches)
	if dfUser2.ProviderSessionID != "prov_gen2" || dfUser2.ForceNewProviderSession {
		t.Fatalf("expected held user turn on live prov_gen2, got provSID=%q forceNew=%v", dfUser2.ProviderSessionID, dfUser2.ForceNewProviderSession)
	}
	waitRolloverStatuses(t, ts.URL, taskID, []string{"sealing", "sealed", "switching", "done"})
}

// P1 #4: Stop vs Steer semantics during manual :seal and :renew.
func TestHubRolloverStopAndSteerSemantics(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, st, ts, runnerToken := setupSubsessionHub(t)
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws/runner"
	conn, frames := dialRolloverTestRunner(t, ctx, wsURL, "hub-node", "inst_stopsteer", runnerToken)
	defer conn.Close(websocket.StatusNormalClosure, "done")

	doJSONReq(t, http.MethodPut, ts.URL+"/api/v1/settings/rollover", map[string]any{"enabled": false}, nil)

	// Case A: Human Stop during manual :seal with a queued message preserves queue WITHOUT auto-draining!
	_, body := doJSONReq(t, http.MethodPost, ts.URL+"/api/projects/_scratch/tasks", protocol.CreateTaskRequest{
		Title: "Stop During Seal", Goal: "Goal A", Adapter: protocol.AdapterAgy,
	}, nil)
	var cA protocol.CreateTaskResponse
	_ = json.Unmarshal(body, &cA)
	dfA1 := waitDispatch(t, frames.dispatches)
	sendOutboxTurnResult(t, ctx, conn, dfA1, "prov_a1", dfA1.WorktreePath, "Done A1", 120_000, 1_000_000, protocol.AttemptSucceeded)
	waitRolloverAttemptFinal(t, ctx, st, dfA1.AttemptID, protocol.AttemptSucceeded)

	doJSONReq(t, http.MethodPost, ts.URL+"/api/tasks/"+cA.Task.TaskID+"/followup", protocol.FollowupTaskRequest{Message: "/rollover"}, nil)
	dfASeal := waitDispatch(t, frames.dispatches)
	// Queue a normal followup behind the manual seal.
	doJSONReq(t, http.MethodPost, ts.URL+"/api/tasks/"+cA.Task.TaskID+"/followup", protocol.FollowupTaskRequest{
		Message: "Do not auto-run on Stop", Mode: protocol.FollowupModeQueue,
	}, nil)
	// User clicks Stop (Cancel).
	resp, _ := doJSONReq(t, http.MethodPost, ts.URL+"/api/tasks/"+cA.Task.TaskID+"/cancel", map[string]any{"reason": "user stop"}, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("cancel during seal failed: %d", resp.StatusCode)
	}
	_ = waitCancel(t, frames.cancels)
	sendOutboxTurnResult(t, ctx, conn, dfASeal, "prov_a1", dfA1.WorktreePath, "", 0, 0, protocol.AttemptCancelled)

	waitRolloverStatuses(t, ts.URL, cA.Task.TaskID, []string{"sealing", "interrupted"})
	select {
	case unexpected := <-frames.dispatches:
		t.Fatalf("human Stop during manual seal must NOT auto-drain queued message, got dispatch %+v", unexpected)
	case <-time.After(200 * time.Millisecond):
	}
	queuedA, _ := st.ListPendingInputs(ctx, cA.Task.TaskID)
	if len(queuedA) != 1 || queuedA[0].Body != "Do not auto-run on Stop" {
		t.Fatalf("queued message should remain preserved after Stop, got %+v", queuedA)
	}

	// Case B: Human Stop during :renew cancels cleanly WITHOUT running the held message!
	_, body = doJSONReq(t, http.MethodPost, ts.URL+"/api/projects/_scratch/tasks", protocol.CreateTaskRequest{
		Title: "Stop During Renew", Goal: "Goal B", Adapter: protocol.AdapterAgy,
	}, nil)
	var cB protocol.CreateTaskResponse
	_ = json.Unmarshal(body, &cB)
	dfB1 := waitDispatch(t, frames.dispatches)
	sendOutboxTurnResult(t, ctx, conn, dfB1, "prov_b1", dfB1.WorktreePath, "Done B1", 120_000, 1_000_000, protocol.AttemptSucceeded)
	waitRolloverAttemptFinal(t, ctx, st, dfB1.AttemptID, protocol.AttemptSucceeded)
	// Cold seal directly via Store then start lazy :renew.
	if _, err := st.BeginRolloverSeal(ctx, store.BeginRolloverSealParams{
		TaskID: cB.Task.TaskID, RunID: "rov_stop_b", Trigger: protocol.RolloverTriggerManual, TargetGeneration: 2, TargetNodeID: "n_0002",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CommitRolloverSeal(ctx, cB.Task.TaskID, store.TaskRolloverPendingSwitch{
		RunID: "rov_stop_b", Trigger: protocol.RolloverTriggerManual, TargetGeneration: 2, TargetNodeID: "n_0002", HandoffPrompt: "brief B", FallbackHeader: "<session_rollover_fallback>B</session_rollover_fallback>",
	}, "", ""); err != nil {
		t.Fatal(err)
	}
	doJSONReq(t, http.MethodPost, ts.URL+"/api/tasks/"+cB.Task.TaskID+"/followup", protocol.FollowupTaskRequest{Message: "Held B"}, nil)
	dfBRenew := waitDispatch(t, frames.dispatches)
	// User clicks Stop during :renew!
	doJSONReq(t, http.MethodPost, ts.URL+"/api/tasks/"+cB.Task.TaskID+"/cancel", map[string]any{"reason": "stop renew"}, nil)
	_ = waitCancel(t, frames.cancels)
	sendOutboxTurnResult(t, ctx, conn, dfBRenew, "", dfB1.WorktreePath, "", 0, 0, protocol.AttemptCancelled)

	waitRolloverStatuses(t, ts.URL, cB.Task.TaskID, []string{"sealing", "sealed", "switching", "interrupted"})
	select {
	case unexpected := <-frames.dispatches:
		t.Fatalf("human Stop during renew must NOT execute held message, got dispatch %+v", unexpected)
	case <-time.After(200 * time.Millisecond):
	}
	queuedB, _ := st.ListPendingInputs(ctx, cB.Task.TaskID)
	if len(queuedB) != 1 || queuedB[0].Body != "Held B" {
		t.Fatalf("held message should remain queued after Stop during renew, got %+v", queuedB)
	}

	// Case C: Steer during :renew prioritizes the NEW steered message over old heldInputID!
	_, body = doJSONReq(t, http.MethodPost, ts.URL+"/api/projects/_scratch/tasks", protocol.CreateTaskRequest{
		Title: "Steer During Renew", Goal: "Goal C", Adapter: protocol.AdapterAgy,
	}, nil)
	var cC protocol.CreateTaskResponse
	_ = json.Unmarshal(body, &cC)
	dfC1 := waitDispatch(t, frames.dispatches)
	sendOutboxTurnResult(t, ctx, conn, dfC1, "prov_c1", dfC1.WorktreePath, "Done C1", 120_000, 1_000_000, protocol.AttemptSucceeded)
	waitRolloverAttemptFinal(t, ctx, st, dfC1.AttemptID, protocol.AttemptSucceeded)
	if _, err := st.BeginRolloverSeal(ctx, store.BeginRolloverSealParams{
		TaskID: cC.Task.TaskID, RunID: "rov_steer_c", Trigger: protocol.RolloverTriggerManual, TargetGeneration: 2, TargetNodeID: "n_0002",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CommitRolloverSeal(ctx, cC.Task.TaskID, store.TaskRolloverPendingSwitch{
		RunID: "rov_steer_c", Trigger: protocol.RolloverTriggerManual, TargetGeneration: 2, TargetNodeID: "n_0002", HandoffPrompt: "brief C", FallbackHeader: "<session_rollover_fallback>C</session_rollover_fallback>",
	}, "", ""); err != nil {
		t.Fatal(err)
	}
	doJSONReq(t, http.MethodPost, ts.URL+"/api/tasks/"+cC.Task.TaskID+"/followup", protocol.FollowupTaskRequest{Message: "Old held message C"}, nil)
	dfCRenew := waitDispatch(t, frames.dispatches)
	// User sends Steer during :renew!
	doJSONReq(t, http.MethodPost, ts.URL+"/api/tasks/"+cC.Task.TaskID+"/followup", protocol.FollowupTaskRequest{
		Message: "URGENT STEER MESSAGE C", Mode: protocol.FollowupModeSteer,
	}, nil)
	_ = waitCancel(t, frames.cancels)
	sendOutboxTurnResult(t, ctx, conn, dfCRenew, "", dfC1.WorktreePath, "", 0, 0, protocol.AttemptCancelled)

	dfSteered := waitDispatch(t, frames.dispatches)
	if !strings.Contains(dfSteered.Prompt, "URGENT STEER MESSAGE C") {
		t.Fatalf("expected steered message to run BEFORE old held message, got prompt=%q", dfSteered.Prompt)
	}
	if !strings.Contains(dfSteered.Prompt, "<session_rollover_fallback>") || !dfSteered.ForceNewProviderSession {
		t.Fatalf("steered turn after renew interrupt missing fallback header/forceNew: forceNew=%v prompt=%q", dfSteered.ForceNewProviderSession, dfSteered.Prompt)
	}
	waitRolloverStatuses(t, ts.URL, cC.Task.TaskID, []string{"sealing", "sealed", "switching", "interrupted"})
}

// P1 #5: Same-batch usage drop (320K -> 150K) flags degraded_by_native_compact so /rollover uses Cold Fallback.
func TestHubSameBatchUsageDropMarksDegradedAndUsesColdFallback(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, st, ts, runnerToken := setupSubsessionHub(t)
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws/runner"
	conn, frames := dialRolloverTestRunner(t, ctx, wsURL, "hub-node", "inst_drop", runnerToken)
	defer conn.Close(websocket.StatusNormalClosure, "done")

	doJSONReq(t, http.MethodPut, ts.URL+"/api/v1/settings/rollover", map[string]any{"enabled": false}, nil)
	_, body := doJSONReq(t, http.MethodPost, ts.URL+"/api/projects/_scratch/tasks", protocol.CreateTaskRequest{
		Title: "Same-Batch Drop", Goal: "Detect intra-batch compact", Adapter: protocol.AdapterAgy,
	}, nil)
	var created protocol.CreateTaskResponse
	_ = json.Unmarshal(body, &created)
	taskID := created.Task.TaskID

	df1 := waitDispatch(t, frames.dispatches)
	// Send ONE outbox batch with 320K followed by 150K!
	sendRunnerJSON(t, ctx, conn, protocol.AttemptOutboxBatchFrame{
		Type: protocol.RunnerMsgOutboxBatch, AttemptID: df1.AttemptID, LeaseToken: df1.LeaseToken,
		Items: []protocol.OutboxItem{
			{OutboxSeq: 1, EventID: "sb_1", FrameType: protocol.OutboxFrameState, Payload: map[string]any{"state": string(protocol.AttemptRunning), "providerSessionId": "prov_sb", "worktreePath": df1.WorktreePath}},
			{OutboxSeq: 2, EventID: "sb_2", FrameType: protocol.OutboxFrameEvents, Payload: map[string]any{"kind": string(protocol.EventACPUsage), "visibility": string(protocol.VisibilityRawACP), "actorKind": string(protocol.ActorAgent), "actorId": "agy", "payload": map[string]any{"used": 320_000, "size": 1_000_000}}},
			{OutboxSeq: 3, EventID: "sb_3", FrameType: protocol.OutboxFrameEvents, Payload: map[string]any{"kind": string(protocol.EventACPUsage), "visibility": string(protocol.VisibilityRawACP), "actorKind": string(protocol.ActorAgent), "actorId": "agy", "payload": map[string]any{"used": 150_000, "size": 1_000_000}}},
			{OutboxSeq: 4, EventID: "sb_4", FrameType: protocol.OutboxFrameState, Payload: map[string]any{"state": string(protocol.AttemptSucceeded), "stopReason": "end_turn", "providerSessionId": "prov_sb", "worktreePath": df1.WorktreePath}},
		},
	})
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		roSt, _ := st.GetTaskRolloverState(ctx, taskID)
		if roSt.DegradedByNativeCompact {
			break
		}
		time.Sleep(8 * time.Millisecond)
	}
	roSt, _ := st.GetTaskRolloverState(ctx, taskID)
	if !roSt.DegradedByNativeCompact {
		t.Fatal("expected degraded_by_native_compact=true after same-batch 320K -> 150K drop")
	}

	// Subsequent /rollover MUST skip warm seal and commit Cold Fallback immediately!
	doJSONReq(t, http.MethodPost, ts.URL+"/api/tasks/"+taskID+"/followup", protocol.FollowupTaskRequest{Message: "/rollover"}, nil)
	waitRolloverStatuses(t, ts.URL, taskID, []string{"sealing", "sealed"})
	roSt, _ = st.GetTaskRolloverState(ctx, taskID)
	if roSt.PendingSwitch == nil || roSt.PendingSwitch.SealMode != "cold" {
		t.Fatalf("expected cold fallback after same-batch drop, got %+v", roSt.PendingSwitch)
	}
}

// P1 #6 + #8 + #13 + #14: Hub-level regressions for warm-seal session mismatch, internal approval rejection,
// concurrent partial PUT /api/v1/settings/rollover, and unknown window (size=0) auto-rollover fallback.
func TestHubRolloverMismatchApprovalConcurrentSettingsAndUnknownWindow(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, st, ts, runnerToken := setupSubsessionHub(t)
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws/runner"
	conn, frames := dialRolloverTestRunner(t, ctx, wsURL, "hub-node", "inst_misc", runnerToken)
	defer conn.Close(websocket.StatusNormalClosure, "done")

	// P1 #13: Concurrent partial PUT /api/v1/settings/rollover preserves BOTH fields with zero lost update.
	var wg sync.WaitGroup
	errCh := make(chan error, 12)
	putSetting := func(body string) {
		defer wg.Done()
		req, err := http.NewRequest(http.MethodPut, ts.URL+"/api/v1/settings/rollover", strings.NewReader(body))
		if err != nil {
			errCh <- err
			return
		}
		req.Header.Set("X-Orbit-Request", "1")
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			errCh <- err
			return
		}
		resp.Body.Close()
	}
	for i := 0; i < 6; i++ {
		wg.Add(2)
		go putSetting(`{"enabled":false}`)
		go putSetting(`{"minTokens":220000}`)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
	_, cfgBody := doJSONReq(t, http.MethodGet, ts.URL+"/api/v1/settings/rollover", nil, nil)
	var cfg protocol.SessionRolloverConfig
	_ = json.Unmarshal(cfgBody, &cfg)
	if cfg.Enabled || cfg.MinTokens != 220000 {
		t.Fatalf("concurrent partial PUT lost update: %+v", cfg)
	}

	// P1 #6: Warm seal returning mismatched providerSessionId falls back to deterministic Cold Fallback.
	_, body := doJSONReq(t, http.MethodPost, ts.URL+"/api/projects/_scratch/tasks", protocol.CreateTaskRequest{
		Title: "Session Mismatch Seal", Goal: "Verify warm session id", Adapter: protocol.AdapterAgy,
	}, nil)
	var c1 protocol.CreateTaskResponse
	_ = json.Unmarshal(body, &c1)
	df1 := waitDispatch(t, frames.dispatches)
	sendOutboxTurnResult(t, ctx, conn, df1, "prov_orig", df1.WorktreePath, "Phase 1", 100_000, 1_000_000, protocol.AttemptSucceeded)
	waitRolloverAttemptFinal(t, ctx, st, df1.AttemptID, protocol.AttemptSucceeded)

	doJSONReq(t, http.MethodPost, ts.URL+"/api/tasks/"+c1.Task.TaskID+"/followup", protocol.FollowupTaskRequest{Message: "/rollover"}, nil)
	dfSeal1 := waitDispatch(t, frames.dispatches)
	sendOutboxTurnResult(t, ctx, conn, dfSeal1, "prov_wrong_fresh", df1.WorktreePath, `{"goalAndPlan":"hallucinated","openAndNext":"wrong","oneLiner":"bad"}`, 1_000, 1_000_000, protocol.AttemptSucceeded)
	waitRolloverStatuses(t, ts.URL, c1.Task.TaskID, []string{"sealing", "sealed"})
	roSt1, _ := st.GetTaskRolloverState(ctx, c1.Task.TaskID)
	if roSt1.PendingSwitch == nil || roSt1.PendingSwitch.SealMode != "cold" {
		t.Fatalf("warm seal with mismatched providerSessionId must fall back to cold, got %+v", roSt1.PendingSwitch)
	}

	// P1 #8: Warm seal emitting OutboxFrameApprovalRequest aborts to Cold Fallback with 0 approvals & 0 inbox items.
	_, body = doJSONReq(t, http.MethodPost, ts.URL+"/api/projects/_scratch/tasks", protocol.CreateTaskRequest{
		Title: "Approval Guard Seal", Goal: "No approvals during seal", Adapter: protocol.AdapterAgy,
	}, nil)
	var c2 protocol.CreateTaskResponse
	_ = json.Unmarshal(body, &c2)
	df2 := waitDispatch(t, frames.dispatches)
	sendOutboxTurnResult(t, ctx, conn, df2, "prov_ap2", df2.WorktreePath, "Phase 1", 100_000, 1_000_000, protocol.AttemptSucceeded)
	waitRolloverAttemptFinal(t, ctx, st, df2.AttemptID, protocol.AttemptSucceeded)

	doJSONReq(t, http.MethodPost, ts.URL+"/api/tasks/"+c2.Task.TaskID+"/followup", protocol.FollowupTaskRequest{Message: "/rollover"}, nil)
	dfSeal2 := waitDispatch(t, frames.dispatches)
	sendRunnerJSON(t, ctx, conn, protocol.AttemptOutboxBatchFrame{
		Type: protocol.RunnerMsgOutboxBatch, AttemptID: dfSeal2.AttemptID, LeaseToken: dfSeal2.LeaseToken,
		Items: []protocol.OutboxItem{{
			OutboxSeq: 1, EventID: "ap_seal_bad", FrameType: protocol.OutboxFrameApprovalRequest,
			Payload: map[string]any{"approvalId": "ap_s2", "actionName": "bash", "summary": "unexpected tool"},
		}},
	})
	_ = waitCancel(t, frames.cancels)
	waitRolloverStatuses(t, ts.URL, c2.Task.TaskID, []string{"sealing", "sealed"})
	if openAp, _ := st.CountTaskOpenApprovals(ctx, c2.Task.TaskID); openAp != 0 {
		t.Fatalf("expected 0 approvals after internal rollover permission attempt, got %d", openAp)
	}
	roSt2, _ := st.GetTaskRolloverState(ctx, c2.Task.TaskID)
	if roSt2.PendingSwitch == nil || roSt2.PendingSwitch.SealMode != "cold" {
		t.Fatalf("expected cold fallback after internal rollover approval abort, got %+v", roSt2.PendingSwitch)
	}

	// P1 #14: Unknown window size (size=0, used=400K) triggers proactive auto-rollover via maxTokens (350K) fallback!
	doJSONReq(t, http.MethodPut, ts.URL+"/api/v1/settings/rollover", protocol.DefaultSessionRolloverConfig(), nil)
	_, body = doJSONReq(t, http.MethodPost, ts.URL+"/api/projects/_scratch/tasks", protocol.CreateTaskRequest{
		Title: "Unknown Window Auto", Goal: "Trigger via maxTokens", Adapter: protocol.AdapterAgy,
	}, nil)
	var c3 protocol.CreateTaskResponse
	_ = json.Unmarshal(body, &c3)
	df3 := waitDispatch(t, frames.dispatches)
	sendOutboxTurnResult(t, ctx, conn, df3, "prov_uw3", df3.WorktreePath, "Large unknown-window turn", 400_000, 0, protocol.AttemptSucceeded)

	dfAutoUW := waitDispatch(t, frames.dispatches)
	if dfAutoUW.TriggerKind != protocol.TriggerRolloverSeal {
		t.Fatalf("expected auto rollover_seal when used=400K and size=0 (maxTokens=350K fallback), got %q", dfAutoUW.TriggerKind)
	}
}

// P0 #3: Auto-seal preempted before dispatch stays interrupted and NEVER resurrects via cold fallback.
func TestHubPreemptedAutoSealBeforeDispatchNeverResurrects(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, st, ts, runnerToken := setupSubsessionHub(t)
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws/runner"
	conn, frames := dialRolloverTestRunner(t, ctx, wsURL, "hub-node", "inst_preempt3", runnerToken)
	defer conn.Close(websocket.StatusNormalClosure, "done")

	doJSONReq(t, http.MethodPut, ts.URL+"/api/v1/settings/rollover", map[string]any{"enabled": false}, nil)
	_, body := doJSONReq(t, http.MethodPost, ts.URL+"/api/projects/_scratch/tasks", protocol.CreateTaskRequest{
		Title: "Preempt Before Dispatch", Goal: "Never resurrect preempted seal", Adapter: protocol.AdapterAgy,
	}, nil)
	var created protocol.CreateTaskResponse
	_ = json.Unmarshal(body, &created)
	taskID := created.Task.TaskID
	df1 := waitDispatch(t, frames.dispatches)
	sendOutboxTurnResult(t, ctx, conn, df1, "prov_p3", df1.WorktreePath, "Phase 1", 360_000, 1_000_000, protocol.AttemptSucceeded)
	waitRolloverAttemptFinal(t, ctx, st, df1.AttemptID, protocol.AttemptSucceeded)

	// Begin an undispatched warm auto-seal attempt (RunnerInstanceID == ""), then immediately preempt it with a normal user followup!
	beginRes, err := st.BeginRolloverSeal(ctx, store.BeginRolloverSealParams{
		TaskID: taskID, RunID: "rov_p3", Trigger: protocol.RolloverTriggerAuto,
		TargetGeneration: 2, TargetNodeID: "n_0002", CreateWarmAttempt: true,
		MachineID: "hub-node", Adapter: protocol.AdapterAgy, WorktreePath: df1.WorktreePath, SealPrompt: "seal",
	})
	if err != nil || beginRes.Attempt == nil {
		t.Fatalf("BeginRolloverSeal: %v", err)
	}

	resp, fBody := doJSONReq(t, http.MethodPost, ts.URL+"/api/tasks/"+taskID+"/followup", protocol.FollowupTaskRequest{
		Message: "User preempted before seal dispatch",
		Mode:    protocol.FollowupModeQueue,
	}, nil)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("preempting undispatched auto-seal expected 201 direct dispatch, got %d: %s", resp.StatusCode, string(fBody))
	}
	dfUser := waitDispatch(t, frames.dispatches)
	if dfUser.TriggerKind != protocol.TriggerFollowup || !strings.Contains(dfUser.Prompt, "User preempted before seal dispatch") {
		t.Fatalf("expected user followup directly dispatched, got %+v", dfUser)
	}

	// Simulate the stale warm-seal caller trying to fall back to Cold after dispatch returned false -> MUST be rejected!
	if _, cErr := st.CommitRolloverSeal(ctx, taskID, store.TaskRolloverPendingSwitch{
		RunID: "rov_p3", Trigger: protocol.RolloverTriggerAuto, TargetGeneration: 2, TargetNodeID: "n_0002", HandoffPrompt: "stale cold",
	}, beginRes.Attempt.AttemptID, "cold_fallback_auto_dispatch"); cErr == nil {
		t.Fatal("stale cold fallback for preempted auto-seal must be rejected")
	}

	waitRolloverStatuses(t, ts.URL, taskID, []string{"sealing", "interrupted"})
	roSt, _ := st.GetTaskRolloverState(ctx, taskID)
	if roSt.PendingSwitch != nil || roSt.ActiveRunID != "" {
		t.Fatalf("preempted auto-seal left stale rollover state: %+v", roSt)
	}
}

// Round 2 P0 #2: Both followup and annotation dispatch deterministically enter lazy :renew when
// pendingSwitch is staged (and never dispatch directly onto the old generation).
func TestHubPendingSwitchEntersLazyRenewForFollowupAndAnnotations(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, st, ts, runnerToken := setupSubsessionHub(t)
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws/runner"
	conn, frames := dialRolloverTestRunner(t, ctx, wsURL, "hub-node", "inst_ps_race", runnerToken)
	defer conn.Close(websocket.StatusNormalClosure, "done")

	doJSONReq(t, http.MethodPut, ts.URL+"/api/v1/settings/rollover", map[string]any{"enabled": false}, nil)

	// Task A: followup with staged pendingSwitch -> enters lazy :renew (never direct gen1 followup).
	_, body := doJSONReq(t, http.MethodPost, ts.URL+"/api/projects/_scratch/tasks", protocol.CreateTaskRequest{
		Title: "Followup PendingSwitch", Goal: "Goal A", Adapter: protocol.AdapterAgy,
	}, nil)
	var cA protocol.CreateTaskResponse
	_ = json.Unmarshal(body, &cA)
	dfA1 := waitDispatch(t, frames.dispatches)
	sendOutboxTurnResult(t, ctx, conn, dfA1, "prov_a1", dfA1.WorktreePath, "Done A1", 120_000, 1_000_000, protocol.AttemptSucceeded)
	waitRolloverAttemptFinal(t, ctx, st, dfA1.AttemptID, protocol.AttemptSucceeded)

	if _, err := st.CommitColdRolloverSeal(ctx, store.CommitColdRolloverSealParams{
		TaskID: cA.Task.TaskID,
		Pending: store.TaskRolloverPendingSwitch{
			RunID: "rov_psa", Trigger: protocol.RolloverTriggerAuto, TargetGeneration: 2, TargetNodeID: "n_0002", HandoffPrompt: "brief A",
		},
		Reason: "cold",
	}); err != nil {
		t.Fatal(err)
	}
	resp, fBody := doJSONReq(t, http.MethodPost, ts.URL+"/api/tasks/"+cA.Task.TaskID+"/followup", protocol.FollowupTaskRequest{
		Message: "Followup after pendingSwitch", Mode: protocol.FollowupModeQueue,
	}, nil)
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("expected 202 lazy renew for followup, got %d: %s", resp.StatusCode, string(fBody))
	}
	dfARenew := waitDispatch(t, frames.dispatches)
	if dfARenew.TriggerKind != protocol.TriggerRolloverRenew || !dfARenew.ForceNewProviderSession {
		t.Fatalf("expected TriggerRolloverRenew, got %+v", dfARenew)
	}

	// Task B: dispatch-annotations with staged pendingSwitch -> enters lazy :renew and dispatches annotations on gen2!
	_, body = doJSONReq(t, http.MethodPost, ts.URL+"/api/projects/_scratch/tasks", protocol.CreateTaskRequest{
		Title: "Annotation PendingSwitch", Goal: "Goal B", Adapter: protocol.AdapterAgy,
	}, nil)
	var cB protocol.CreateTaskResponse
	_ = json.Unmarshal(body, &cB)
	dfB1 := waitDispatch(t, frames.dispatches)
	sendOutboxTurnResult(t, ctx, conn, dfB1, "prov_b1", dfB1.WorktreePath, "Done B1", 120_000, 1_000_000, protocol.AttemptSucceeded)
	waitRolloverAttemptFinal(t, ctx, st, dfB1.AttemptID, protocol.AttemptSucceeded)

	dlvRes, err := st.CreateManualImportDelivery(ctx, store.ManualImportParams{
		ProjectID: protocol.ScratchProjectID, TaskID: cB.Task.TaskID, SourceMachineID: "hub-node",
		RepoIdentity: "scratch",
		BaseSHA:      "1111111111111111111111111111111111111111",
		HeadSHA:      "2222222222222222222222222222222222222222",
		GitRef:       "refs/orbit/deliveries/psb",
		Kind:         protocol.DeliveryMixed,
		Summary:      "ann target",
		ActorID:      "test",
	})
	if err != nil {
		t.Fatal(err)
	}
	ann, _, _, err := st.CreateAnnotation(ctx, store.CreateAnnotationParams{
		DeliveryID: dlvRes.Delivery.DeliveryID,
		Source:     protocol.AnnotationSourceDiffDrawer,
		Anchor:     protocol.AnnotationAnchor{Path: "app.go", Side: "new", StartLine: 5, EndLine: 8},
		Body:       "Fix nil guard",
		ActorID:    "human",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CommitColdRolloverSeal(ctx, store.CommitColdRolloverSealParams{
		TaskID: cB.Task.TaskID,
		Pending: store.TaskRolloverPendingSwitch{
			RunID: "rov_psb", Trigger: protocol.RolloverTriggerAuto, TargetGeneration: 2, TargetNodeID: "n_0002", HandoffPrompt: "brief B",
		},
		Reason: "cold",
	}); err != nil {
		t.Fatal(err)
	}
	resp, aBody := doJSONReq(t, http.MethodPost, ts.URL+"/api/tasks/"+cB.Task.TaskID+"/dispatch-annotations", protocol.DispatchAnnotationsRequest{
		AnnotationIDs: []string{ann.AnnotationID},
		Message:       "Address review comments",
	}, nil)
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusAccepted {
		t.Fatalf("expected 200/202 lazy renew for dispatch-annotations, got %d: %s", resp.StatusCode, string(aBody))
	}
	dfBRenew := waitDispatch(t, frames.dispatches)
	if dfBRenew.TriggerKind != protocol.TriggerRolloverRenew || !dfBRenew.ForceNewProviderSession {
		t.Fatalf("expected TriggerRolloverRenew for annotations, got %+v", dfBRenew)
	}
	sendOutboxTurnResult(t, ctx, conn, dfBRenew, "prov_b_gen2", dfB1.WorktreePath, "READY", 12_000, 1_000_000, protocol.AttemptSucceeded)
	dfBAnn := waitDispatch(t, frames.dispatches)
	if dfBAnn.TriggerKind != protocol.TriggerAnnotationBatch || dfBAnn.ProviderSessionID != "prov_b_gen2" {
		t.Fatalf("expected annotation batch dispatched onto gen2 prov_b_gen2, got trigger=%q sid=%q", dfBAnn.TriggerKind, dfBAnn.ProviderSessionID)
	}
}

// Round 2 P1 #4: Concurrent orphan recovery MUST NEVER snipe an in-flight cold seal (CommitColdRolloverSeal is single-tx atomic).
func TestHubColdSealConcurrentOrphanRecoveryNeverSnipes(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	srv, st, ts, runnerToken := setupSubsessionHub(t)
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws/runner"
	conn, frames := dialRolloverTestRunner(t, ctx, wsURL, "hub-node", "inst_cold_race", runnerToken)
	defer conn.Close(websocket.StatusNormalClosure, "done")

	doJSONReq(t, http.MethodPut, ts.URL+"/api/v1/settings/rollover", map[string]any{"enabled": false}, nil)

	stopReaper := make(chan struct{})
	var reaperWG sync.WaitGroup
	reaperWG.Add(1)
	go func() {
		defer reaperWG.Done()
		for {
			select {
			case <-stopReaper:
				return
			default:
				srv.RecoverOrphanedRolloverRunsForTest(ctx)
			}
		}
	}()
	defer func() {
		close(stopReaper)
		reaperWG.Wait()
	}()

	for i := 0; i < 6; i++ {
		_, body := doJSONReq(t, http.MethodPost, ts.URL+"/api/projects/_scratch/tasks", protocol.CreateTaskRequest{
			Title: "Cold Race Task", Goal: "No snipe", Adapter: protocol.AdapterAgy,
		}, nil)
		var c protocol.CreateTaskResponse
		_ = json.Unmarshal(body, &c)
		df := waitDispatch(t, frames.dispatches)
		sendOutboxTurnResult(t, ctx, conn, df, "prov_cr", df.WorktreePath, "Done", 100_000, 1_000_000, protocol.AttemptSucceeded)
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			tk, _ := st.GetTask(ctx, c.Task.TaskID)
			if tk.ActiveAttemptID == "" {
				break
			}
			time.Sleep(8 * time.Millisecond)
		}
		// Force pure cold seal path via native compact degradation flag.
		if err := st.MarkTaskDegradedByNativeCompact(ctx, c.Task.TaskID); err != nil {
			t.Fatal(err)
		}
		resp, rBody := doJSONReq(t, http.MethodPost, ts.URL+"/api/tasks/"+c.Task.TaskID+"/followup", protocol.FollowupTaskRequest{
			Message: "/rollover",
		}, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("iter %d manual cold /rollover failed (%d): %s", i, resp.StatusCode, string(rBody))
		}
		waitRolloverStatuses(t, ts.URL, c.Task.TaskID, []string{"sealing", "sealed"})
		roSt, _ := st.GetTaskRolloverState(ctx, c.Task.TaskID)
		if roSt.PendingSwitch == nil || roSt.ActiveRunID != "" {
			t.Fatalf("iter %d cold seal sniped or corrupted: %+v", i, roSt)
		}
	}
}

// Round 2 P1 #5: Accepted human Stop during :renew MUST NOT be overridden by Runner's buffered
// AttemptSucceeded frame — heldInputID MUST NEVER be dispatched!
func TestHubHumanStopDuringRenewNotOverriddenByBufferedSucceededFrame(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, st, ts, runnerToken := setupSubsessionHub(t)
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws/runner"
	conn, frames := dialRolloverTestRunner(t, ctx, wsURL, "hub-node", "inst_stop_race", runnerToken)
	defer conn.Close(websocket.StatusNormalClosure, "done")

	doJSONReq(t, http.MethodPut, ts.URL+"/api/v1/settings/rollover", map[string]any{"enabled": false}, nil)
	_, body := doJSONReq(t, http.MethodPost, ts.URL+"/api/projects/_scratch/tasks", protocol.CreateTaskRequest{
		Title: "Stop Race Renew", Goal: "Stop beats buffered succeeded", Adapter: protocol.AdapterAgy,
	}, nil)
	var created protocol.CreateTaskResponse
	_ = json.Unmarshal(body, &created)
	taskID := created.Task.TaskID

	df1 := waitDispatch(t, frames.dispatches)
	sendOutboxTurnResult(t, ctx, conn, df1, "prov_sr1", df1.WorktreePath, "Phase 1 done", 310_000, 1_000_000, protocol.AttemptSucceeded)
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		tk, _ := st.GetTask(ctx, taskID)
		if tk.ActiveAttemptID == "" {
			break
		}
		time.Sleep(8 * time.Millisecond)
	}

	// Stage pendingSwitch via cold seal, then trigger lazy :renew with a held user message.
	if _, err := st.CommitColdRolloverSeal(ctx, store.CommitColdRolloverSealParams{
		TaskID: taskID,
		Pending: store.TaskRolloverPendingSwitch{
			RunID: "rov_stop_race", Trigger: protocol.RolloverTriggerManual, TargetGeneration: 2, TargetNodeID: "n_0002", HandoffPrompt: "brief",
		},
		Reason: "cold",
	}); err != nil {
		t.Fatal(err)
	}
	resp, fBody := doJSONReq(t, http.MethodPost, ts.URL+"/api/tasks/"+taskID+"/followup", protocol.FollowupTaskRequest{
		Message: "Must NOT run after Stop", Mode: protocol.FollowupModeQueue,
	}, nil)
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("expected 202 lazy renew, got %d: %s", resp.StatusCode, string(fBody))
	}
	dfRenew := waitDispatch(t, frames.dispatches)
	if dfRenew.TriggerKind != protocol.TriggerRolloverRenew {
		t.Fatalf("expected TriggerRolloverRenew, got %+v", dfRenew)
	}

	// Human clicks Stop while :renew is running -> Hub persists cancel_intent_kind='human' & sends attempt.cancel.
	cResp, cBody := doJSONReq(t, http.MethodPost, ts.URL+"/api/tasks/"+taskID+"/cancel", map[string]any{"reason": "human_stop"}, nil)
	if cResp.StatusCode != http.StatusOK && cResp.StatusCode != http.StatusAccepted {
		t.Fatalf("cancel during renew failed (%d): %s", cResp.StatusCode, string(cBody))
	}
	_ = waitCancel(t, frames.cancels)
	roMid, _ := st.GetTaskRolloverState(ctx, taskID)
	if roMid.CancelIntentKind != "human" {
		t.Fatalf("expected persisted CancelIntentKind=human, got %+v", roMid)
	}

	// Now Runner's ALREADY-BUFFERED `succeeded` frame arrives (racing ahead of attempt.cancel)!
	sendOutboxTurnResult(t, ctx, conn, dfRenew, "prov_gen2_buffered", df1.WorktreePath, "READY", 15_000, 1_000_000, protocol.AttemptSucceeded)

	waitRolloverStatuses(t, ts.URL, taskID, []string{"sealing", "sealed", "switching", "interrupted"})

	// Verify heldInputID is NEVER dispatched!
	select {
	case unexpected := <-frames.dispatches:
		t.Fatalf("held message was dispatched despite accepted human Stop: %+v", unexpected)
	case <-time.After(250 * time.Millisecond):
	}

	// Verify generation stayed at 1 and queued message is preserved for later user action.
	roFinal, _ := st.GetTaskRolloverState(ctx, taskID)
	if roFinal.Generation != 1 || roFinal.ActiveRunID != "" || roFinal.PendingSwitch != nil || roFinal.CancelIntentKind != "" {
		t.Fatalf("unexpected final rollover state after Stop vs buffered succeeded: %+v", roFinal)
	}
	queued, err := st.ListPendingInputs(ctx, taskID)
	if err != nil || len(queued) != 1 || queued[0].Body != "Must NOT run after Stop" {
		t.Fatalf("expected held message preserved in queue after Stop, got %+v err=%v", queued, err)
	}
}

func TestUninitializedSessionRecoveryRespectsResetFloor(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	srv, st, ts, token := setupSubsessionHub(t)
	srv.SetSpineSnapshotHookForTest(func(context.Context, protocol.Adapter, string, string) (string, bool, bool) {
		return "", false, false
	})
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws/runner"
	conn, frames := dialRolloverTestRunner(t, ctx, wsURL, "hub-node", "inst_recovery", token)
	defer conn.Close(websocket.StatusNormalClosure, "done")
	resp, body := doJSONReq(t, http.MethodPost, ts.URL+"/api/projects/_scratch/tasks", protocol.CreateTaskRequest{
		Goal: "Pre-reset goal", Adapter: protocol.AdapterAgy,
	}, nil)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create task (%d): %s", resp.StatusCode, body)
	}
	first := waitDispatch(t, frames.dispatches)
	follow := func(message string, mode protocol.FollowupMode) protocol.AttemptDispatchFrame {
		t.Helper()
		resp, body := doJSONReq(t, http.MethodPost, ts.URL+"/api/tasks/"+first.TaskID+"/followup", protocol.FollowupTaskRequest{
			Message: message, Mode: mode,
		}, nil)
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("followup (%d): %s", resp.StatusCode, body)
		}
		return waitDispatch(t, frames.dispatches)
	}
	failBeforePrompt := func(df protocol.AttemptDispatchFrame) {
		t.Helper()
		sendRunnerJSON(t, ctx, conn, protocol.AttemptOutboxBatchFrame{
			Type: protocol.RunnerMsgOutboxBatch, AttemptID: df.AttemptID, LeaseToken: df.LeaseToken,
			Items: []protocol.OutboxItem{
				{OutboxSeq: 1, EventID: df.AttemptID + ":prep", FrameType: protocol.OutboxFrameState,
					Payload: map[string]any{"state": "preparing"}},
				{OutboxSeq: 2, EventID: df.AttemptID + ":fail", FrameType: protocol.OutboxFrameState,
					Payload: map[string]any{"state": "failed", "errorCode": "WORKTREE_PREPARE_FAILED"}},
			},
		})
		waitAttemptTerminalLocal(t, st, df.AttemptID)
	}

	// A visible turn ran but left no provider ID and no sealed summary.
	sendOutboxTurnResult(t, ctx, conn, first, "", first.WorktreePath, "Pre-reset outcome", 0, 0, protocol.AttemptSucceeded)
	waitAttemptTerminalLocal(t, st, first.AttemptID)
	slash := follow("/compact", protocol.FollowupModeQueue)
	if slash.Prompt != "/compact" || slash.FallbackFreshPrompt != "" {
		t.Fatalf("slash command received an opening: %q", slash.Prompt)
	}
	failBeforePrompt(slash)
	next := follow("Resume the task", protocol.FollowupModeQueue)
	if !strings.HasPrefix(next.Prompt, `<session_recovery_opening task_id="`+first.TaskID+`" reason="uninitialized_session_recovery" view="working_view_v1">`) ||
		!strings.Contains(next.Prompt, "Pre-reset outcome") || !strings.HasSuffix(next.Prompt, "Resume the task") || next.FallbackFreshPrompt != "" {
		t.Fatalf("expected a direct recovery opening: %q", next.Prompt)
	}
	failBeforePrompt(next)

	// A previously committed generation supplies its card and spine until reset.
	if err := st.WithWriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO task_rollover_state (task_id, generation, last_sealed_attempt_no, state_card_json, spine_json, updated_at)
			VALUES (?, 2, 1, '{"openAndNext":"Pre-reset plan"}', '[{"gen":2,"oneLiner":"Pre-reset milestone"}]', ?)
			ON CONFLICT(task_id) DO UPDATE SET generation = 2, last_sealed_attempt_no = 1,
				state_card_json = excluded.state_card_json, spine_json = excluded.spine_json
		`, first.TaskID, time.Now().UnixMilli())
		return err
	}); err != nil {
		t.Fatal(err)
	}
	sealed := follow("Recover the sealed plan", protocol.FollowupModeQueue)
	if !strings.HasPrefix(sealed.Prompt, "<session_rollover_fallback") ||
		!strings.Contains(sealed.Prompt, "Pre-reset plan") || !strings.Contains(sealed.Prompt, "Pre-reset milestone") {
		t.Fatalf("committed rollover context missing: %s", sealed.Prompt)
	}
	failBeforePrompt(sealed)

	reset := follow("New topic", protocol.FollowupModeForkNewSession)
	if !reset.ForceNewProviderSession || reset.ReuseWorktree || reset.ExpectedSessionCWD != "" ||
		strings.Contains(reset.Prompt, "<session_recovery_opening") ||
		strings.Contains(reset.Prompt, "<session_rollover_fallback") ||
		strings.Contains(reset.Prompt, "Pre-reset") ||
		!strings.HasSuffix(reset.Prompt, "New topic") {
		t.Fatalf("reset inherited the previous session: %+v", reset)
	}
	failBeforePrompt(reset)
	clean := follow("First actual post-reset turn", protocol.FollowupModeQueue)
	if clean.WBSessionID != reset.WBSessionID ||
		strings.Contains(clean.Prompt, "<session_recovery_opening") ||
		strings.Contains(clean.Prompt, "<session_rollover_fallback") ||
		strings.Contains(clean.Prompt, "Pre-reset") ||
		!strings.HasSuffix(clean.Prompt, "First actual post-reset turn") ||
		clean.FallbackFreshPrompt != "" {
		t.Fatalf("preparing-only history triggered an opening across reset: %q", clean.Prompt)
	}
	sendOutboxTurnResult(t, ctx, conn, clean, "", clean.WorktreePath, "New outcome", 0, 0, protocol.AttemptSucceeded)
	waitAttemptTerminalLocal(t, st, clean.AttemptID)
	post := follow("Continue", protocol.FollowupModeQueue)
	if !strings.Contains(post.Prompt, "New outcome") || strings.Contains(post.Prompt, "Pre-reset") {
		t.Fatalf("recovery ignored reset floor: %s", post.Prompt)
	}
}
