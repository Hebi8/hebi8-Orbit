package hub_test

import (
	"bytes"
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

func dialTestRunnerWSWithInject(
	t *testing.T,
	ctx context.Context,
	wsURL, machineID, instanceID, token string,
	adapters ...protocol.Adapter,
) (*websocket.Conn, <-chan protocol.AttemptDispatchFrame, <-chan protocol.AttemptInjectFrame) {
	t.Helper()
	hdr := http.Header{}
	hdr.Set("X-Orbit-Machine-Id", machineID)
	hdr.Set("Authorization", "Bearer "+token)
	conn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{HTTPHeader: hdr})
	if err != nil {
		t.Fatalf("dial runner ws: %v", err)
	}
	conn.SetReadLimit(16 << 20)
	sendRunnerJSON(t, ctx, conn, protocol.RunnerHelloFrame{
		Type:             protocol.RunnerMsgHello,
		ProtocolVersion:  1,
		MachineID:        machineID,
		RunnerInstanceID: instanceID,
		RunnerVersion:    "0.3.20-test",
		Adapters:         adapters,
		Capabilities:     []string{protocol.RunnerCapInjectV1},
	})
	readCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if _, _, err := conn.Read(readCtx); err != nil {
		t.Fatalf("read hub.welcome: %v", err)
	}
	dispatches := make(chan protocol.AttemptDispatchFrame, 64)
	injects := make(chan protocol.AttemptInjectFrame, 64)
	go func() {
		for {
			_, data, err := conn.Read(ctx)
			if err != nil {
				return
			}
			var hdr protocol.RunnerFrameHeader
			if json.Unmarshal(data, &hdr) != nil {
				continue
			}
			switch hdr.Type {
			case protocol.RunnerMsgAttemptDispatch:
				var df protocol.AttemptDispatchFrame
				if json.Unmarshal(data, &df) == nil {
					dispatches <- df
				}
			case protocol.RunnerMsgAttemptInject:
				var inf protocol.AttemptInjectFrame
				if json.Unmarshal(data, &inf) == nil {
					injects <- inf
				}
			}
		}
	}()
	return conn, dispatches, injects
}

func TestAgySingleStageAtomicDrainHumanMutationsAndBusFormatting(t *testing.T) {
	t.Parallel()
	env := setupMultiProjectBus(t)
	ctx := context.Background()

	// Upgrade runner connection to advertise inject.v1.
	wsURL := "ws" + strings.TrimPrefix(env.ts.URL, "http") + "/ws/runner"
	conn, dispatches, injects := dialTestRunnerWSWithInject(t, ctx, wsURL, "hub-node", "run_agy_inject", env.runnerToken, protocol.AdapterAgy, protocol.AdapterCodex)
	t.Cleanup(func() { _ = conn.Close(websocket.StatusNormalClosure, "done") })
	env.runnerConn = conn
	env.dispatches = dispatches

	code, raw := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title:   "AGY Parent",
		Goal:    "Work on auth refactor",
		Adapter: protocol.AdapterAgy,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create parent = %d: %s", code, raw)
	}
	var parent protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &parent)
	dfParent := env.waitDispatchForTask(t, parent.Task.TaskID, 5*time.Second)

	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+parent.Task.TaskID+"/children", protocol.CreateChildTaskRequest{
		Title:        "Researcher",
		Goal:         "Inspect auth tests",
		SettlePolicy: "immediate",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create child = %d: %s", code, raw)
	}
	var child protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &child)
	dfChild := env.waitDispatchForTask(t, child.Task.TaskID, 5*time.Second)

	submitFollowup := func(req protocol.FollowupTaskRequest) string {
		t.Helper()
		c, b := env.doAPI(t, http.MethodPost, "/api/tasks/"+parent.Task.TaskID+"/followup", req, nil)
		var f protocol.FollowupTaskResponse
		if c != http.StatusAccepted || json.Unmarshal(b, &f) != nil || f.PendingInput == nil {
			t.Fatalf("followup = %d %s", c, b)
		}
		return f.PendingInput.InputID
	}

	// Queue 3 mode="inject" human inputs + 1 deferred queue input.
	inp1 := submitFollowup(protocol.FollowupTaskRequest{Message: "first draft", Mode: protocol.FollowupModeInject})
	inp2 := submitFollowup(protocol.FollowupTaskRequest{Message: "drop me", Mode: protocol.FollowupModeInject})
	inp3 := submitFollowup(protocol.FollowupTaskRequest{Message: "priority check", Mode: protocol.FollowupModeInject})
	inpDefer := submitFollowup(protocol.FollowupTaskRequest{Message: "run next turn only", Mode: protocol.FollowupModeQueue, DeferToNextTurn: true})

	// Edit #1, withdraw #2, reorder #3 before #1 directly in Hub SQLite (zero Runner mirror queue!).
	if c, b := env.doAPI(t, http.MethodPatch, "/api/tasks/"+parent.Task.TaskID+"/queue/"+inp1, protocol.UpdatePendingInputRequest{Body: "first draft (revised)"}, nil); c != http.StatusOK {
		t.Fatalf("patch = %d %s", c, b)
	}
	if c, b := env.doAPI(t, http.MethodDelete, "/api/tasks/"+parent.Task.TaskID+"/queue/"+inp2, nil, nil); c != http.StatusOK {
		t.Fatalf("delete = %d %s", c, b)
	}
	if c, b := env.doAPI(t, http.MethodPost, "/api/tasks/"+parent.Task.TaskID+"/queue/reorder", protocol.ReorderPendingInputsRequest{
		InputIDs: []string{inp3, inp1, inpDefer},
	}, nil); c != http.StatusOK {
		t.Fatalf("reorder = %d %s", c, b)
	}

	// Send 1 short direct bus message (<=600 runes) and 1 long direct bus message (>600 runes).
	if c, b := env.doRunnerDelegate(t, "bus-say", map[string]any{
		"callerTaskId":    child.Task.TaskID,
		"callerAttemptId": dfChild.AttemptID,
		"to":              "@parent",
		"body":            "short status ping",
	}); c != http.StatusOK {
		t.Fatalf("short bus-say = %d %s", c, b)
	}
	longBody := strings.Repeat("detailed benchmark output line; ", 30)
	var longSay struct {
		Message struct {
			MsgID string `json:"msg_id"`
		} `json:"message"`
	}
	if c, b := env.doRunnerDelegate(t, "bus-say", map[string]any{
		"callerTaskId":    child.Task.TaskID,
		"callerAttemptId": dfChild.AttemptID,
		"to":              "@parent",
		"body":            longBody,
	}); c != http.StatusOK || json.Unmarshal(b, &longSay) != nil || longSay.Message.MsgID == "" {
		t.Fatalf("long bus-say = %d %s", c, b)
	}

	// AGY must NOT receive WS AttemptInjectFrames (pull-only single-stage drain).
	select {
	case inf := <-injects:
		t.Fatalf("unexpected WS attempt.inject pushed to AGY: %+v", inf)
	case <-time.After(100 * time.Millisecond):
	}

	// Single-stage atomic drain via /api/runner/in-turn/drain.
	drain := func() []struct {
		Source string `json:"source"`
		Body   string `json:"body"`
	} {
		t.Helper()
		c, b := env.doAPI(t, http.MethodPost, "/api/runner/in-turn/drain", map[string]string{
			"taskId":     parent.Task.TaskID,
			"attemptId":  dfParent.AttemptID,
			"leaseToken": dfParent.LeaseToken,
		}, map[string]string{
			"X-Orbit-Machine-Id": "hub-node",
			"Authorization":      "Bearer " + env.runnerToken,
		})
		if c != http.StatusOK {
			t.Fatalf("in-turn drain = %d %s", c, b)
		}
		var out struct {
			Items []struct {
				Source string `json:"source"`
				Body   string `json:"body"`
			} `json:"items"`
		}
		if err := json.Unmarshal(b, &out); err != nil {
			t.Fatalf("decode drain: %v (%s)", err, b)
		}
		return out.Items
	}

	items := drain()
	if len(items) != 4 {
		t.Fatalf("expected 4 drained items (2 human + 2 bus), got %d: %+v", len(items), items)
	}
	if items[0].Source != "human" || items[0].Body != "priority check" {
		t.Fatalf("expected reordered #3 first, got %+v", items[0])
	}
	if items[1].Source != "human" || items[1].Body != "first draft (revised)" {
		t.Fatalf("expected revised #1 second, got %+v", items[1])
	}
	if items[2].Source != "bus" || !strings.Contains(items[2].Body, "short status ping") || strings.Contains(items[2].Body, "bus_read(") {
		t.Fatalf("expected inline short bus message, got %+v", items[2])
	}
	if items[3].Source != "bus" || !strings.Contains(items[3].Body, "bus_read(msg_id=") {
		t.Fatalf("expected pointer format for long bus message, got %+v", items[3])
	}

	// Second drain must be empty (idempotent).
	if again := drain(); len(again) != 0 {
		t.Fatalf("expected empty second drain, got %+v", again)
	}

	// Verify deferred input stays queued while drained inputs moved to InTurnInputs with mechanism="agy_hook".
	tl, err := env.st.GetTaskTimeline(ctx, parent.Task.TaskID, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(tl.PendingInputs) != 1 || tl.PendingInputs[0].InputID != inpDefer {
		t.Fatalf("expected only deferred input remaining, got %+v", tl.PendingInputs)
	}
	if len(tl.InTurnInputs) != 2 || tl.InTurnInputs[0].InputID != inp3 || tl.InTurnInputs[0].Mechanism != "agy_hook" || tl.InTurnInputs[1].Body != "first draft (revised)" {
		t.Fatalf("unexpected InTurnInputs: %+v", tl.InTurnInputs)
	}

	// Short inline-injected bus message must be skipped by bus_read(), while long pointer message stays readable by msg_id.
	c, b := env.doRunnerDelegate(t, "bus-read", map[string]any{
		"callerTaskId":    parent.Task.TaskID,
		"callerAttemptId": dfParent.AttemptID,
	})
	if c != http.StatusOK || bytes.Contains(b, []byte("short status ping")) {
		t.Fatalf("inline-injected short bus msg should not reappear in bus_read: %d %s", c, b)
	}
	c, b = env.doRunnerDelegate(t, "bus-read", map[string]any{
		"callerTaskId":    parent.Task.TaskID,
		"callerAttemptId": dfParent.AttemptID,
		"msg_id":          longSay.Message.MsgID,
	})
	if c != http.StatusOK || !bytes.Contains(b, []byte("detailed benchmark output line")) {
		t.Fatalf("pointer-injected long bus msg should remain readable by msg_id: %d %s", c, b)
	}
}

func TestCodexSteeringPushAndOutboxIngestion(t *testing.T) {
	t.Parallel()
	env := setupLightMultiProjectHub(t)
	ctx := context.Background()

	wsURL := "ws" + strings.TrimPrefix(env.ts.URL, "http") + "/ws/runner"
	conn, dispatches, injects := dialTestRunnerWSWithInject(t, ctx, wsURL, "hub-node", "run_codex_inject", env.runnerToken, protocol.AdapterAgy, protocol.AdapterCodex)
	t.Cleanup(func() { _ = conn.Close(websocket.StatusNormalClosure, "done") })
	env.runnerConn = conn
	env.dispatches = dispatches

	// Start Codex task in single-turn full-permission mode (task default strips mode while active attempt retains full).
	code, raw := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title:                  "Codex Worker",
		Goal:                   "Implement parser",
		Adapter:                protocol.AdapterCodex,
		Config:                 map[string]string{"mode": "full"},
		ExplicitFullPermission: true,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create codex task = %d: %s", code, raw)
	}
	var created protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &created)
	df := env.waitDispatchForTask(t, created.Task.TaskID, 5*time.Second)

	// Send plain human mode="inject" follow-up -> must remain compatible with active full-permission turn and push AttemptInjectFrame.
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+created.Task.TaskID+"/followup", protocol.FollowupTaskRequest{
		Message: "prefer streaming decoder",
		Mode:    protocol.FollowupModeInject,
	}, nil)
	var fResp protocol.FollowupTaskResponse
	if code != http.StatusAccepted || json.Unmarshal(raw, &fResp) != nil || fResp.PendingInput == nil {
		t.Fatalf("followup = %d %s", code, raw)
	}
	if fResp.PendingInput.Payload["steeringInFlightAttemptId"] != df.AttemptID {
		t.Fatalf("expected steeringInFlightAttemptId=%s on pending input, got %+v", df.AttemptID, fResp.PendingInput.Payload)
	}

	var pushed protocol.AttemptInjectFrame
	select {
	case pushed = <-injects:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for AttemptInjectFrame on Codex full-permission attempt")
	}
	if pushed.InputID != fResp.PendingInput.InputID || pushed.Body != "prefer streaming decoder" || pushed.Source != "human" {
		t.Fatalf("unexpected pushed inject frame: %+v", pushed)
	}

	// While native steering is in-flight, PATCH and DELETE must return 409 Conflict to prevent model/timeline drift.
	if c, b := env.doAPI(t, http.MethodPatch, "/api/tasks/"+created.Task.TaskID+"/queue/"+pushed.InputID, protocol.UpdatePendingInputRequest{Body: "mutated while in-flight"}, nil); c != http.StatusConflict {
		t.Fatalf("expected 409 Conflict editing in-flight steering input, got %d %s", c, b)
	}
	if c, b := env.doAPI(t, http.MethodDelete, "/api/tasks/"+created.Task.TaskID+"/queue/"+pushed.InputID, nil, nil); c != http.StatusConflict {
		t.Fatalf("expected 409 Conflict deleting in-flight steering input, got %d %s", c, b)
	}

	// Send a second inject input and simulate promptRequired -> deferred unlock so editing resumes cleanly.
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+created.Task.TaskID+"/followup", protocol.FollowupTaskRequest{
		Message: "will defer to next turn",
		Mode:    protocol.FollowupModeInject,
	}, nil)
	var fResp2 protocol.FollowupTaskResponse
	if code != http.StatusAccepted || json.Unmarshal(raw, &fResp2) != nil || fResp2.PendingInput == nil {
		t.Fatalf("followup2 = %d %s", code, raw)
	}
	pushed2 := <-injects

	// Simulate Runner confirming #1 injected and #2 deferred via OutboxFrameInputInjected.
	now := time.Now().UnixMilli()
	sendRunnerJSON(t, ctx, conn, protocol.AttemptOutboxBatchFrame{
		Type:       protocol.RunnerMsgOutboxBatch,
		AttemptID:  df.AttemptID,
		LeaseToken: df.LeaseToken,
		Items: []protocol.OutboxItem{
			{
				OutboxSeq: 1,
				EventID:   "evt_run_" + df.AttemptID,
				FrameType: protocol.OutboxFrameState,
				Payload:   map[string]any{"state": string(protocol.AttemptRunning)},
				TS:        now,
			},
			{
				OutboxSeq: 2,
				EventID:   "evt_inj_" + df.AttemptID + "_" + pushed.InputID,
				FrameType: protocol.OutboxFrameInputInjected,
				Payload: map[string]any{
					"injectId":   pushed.InjectID,
					"inputId":    pushed.InputID,
					"source":     "human",
					"mechanism":  "steering",
					"body":       pushed.Body,
					"bodySha256": store.InputBodyHash(pushed.Body),
					"createdAt":  pushed.CreatedAt,
				},
				TS: now + 1,
			},
			{
				OutboxSeq: 3,
				EventID:   "evt_inj_def_" + df.AttemptID + "_" + pushed2.InputID,
				FrameType: protocol.OutboxFrameInputInjected,
				Payload: map[string]any{
					"injectId": pushed2.InjectID,
					"inputId":  pushed2.InputID,
					"source":   "human",
					"outcome":  "deferred",
				},
				TS: now + 2,
			},
		},
	})

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		tl, err := env.st.GetTaskTimeline(ctx, created.Task.TaskID, 0, false)
		if err == nil && len(tl.InTurnInputs) == 1 && len(tl.PendingInputs) == 1 && tl.PendingInputs[0].InputID == pushed2.InputID && tl.PendingInputs[0].Payload["steeringInFlightAttemptId"] == nil {
			if tl.InTurnInputs[0].InputID != pushed.InputID || tl.InTurnInputs[0].Mechanism != "steering" {
				t.Fatalf("unexpected InTurnInputs: %+v", tl.InTurnInputs)
			}
			// After deferred unlock, editing #2 must succeed cleanly.
			if c, b := env.doAPI(t, http.MethodPatch, "/api/tasks/"+created.Task.TaskID+"/queue/"+pushed2.InputID, protocol.UpdatePendingInputRequest{Body: "edited after defer"}, nil); c != http.StatusOK {
				t.Fatalf("expected 200 editing deferred input, got %d %s", c, b)
			}
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatal("timed out waiting for OutboxFrameInputInjected to settle #1 and unlock #2")
}

func TestAgyDrainByteBudgetSplitsLargeQueue(t *testing.T) {
	t.Parallel()
	env := setupLightMultiProjectHub(t)
	ctx := context.Background()

	wsURL := "ws" + strings.TrimPrefix(env.ts.URL, "http") + "/ws/runner"
	conn, dispatches, _ := dialTestRunnerWSWithInject(t, ctx, wsURL, "hub-node", "run_agy_budget", env.runnerToken, protocol.AdapterAgy)
	t.Cleanup(func() { _ = conn.Close(websocket.StatusNormalClosure, "done") })
	env.runnerConn = conn
	env.dispatches = dispatches

	code, raw := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title:   "AGY Large Queue",
		Goal:    "Process large specs",
		Adapter: protocol.AdapterAgy,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create task = %d: %s", code, raw)
	}
	var created protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &created)
	df := env.waitDispatchForTask(t, created.Task.TaskID, 5*time.Second)

	large1 := "A:" + strings.Repeat("x", 350*1024)
	large2 := "B:" + strings.Repeat("y", 350*1024)
	for _, body := range []string{large1, large2} {
		if c, b := env.doAPI(t, http.MethodPost, "/api/tasks/"+created.Task.TaskID+"/followup", protocol.FollowupTaskRequest{
			Message: body,
			Mode:    protocol.FollowupModeInject,
		}, nil); c != http.StatusAccepted {
			t.Fatalf("followup large = %d %s", c, b)
		}
	}

	drainOnce := func() []string {
		t.Helper()
		c, b := env.doAPI(t, http.MethodPost, "/api/runner/in-turn/drain", map[string]string{
			"taskId":     created.Task.TaskID,
			"attemptId":  df.AttemptID,
			"leaseToken": df.LeaseToken,
		}, map[string]string{
			"X-Orbit-Machine-Id": "hub-node",
			"Authorization":      "Bearer " + env.runnerToken,
		})
		if c != http.StatusOK {
			t.Fatalf("drain = %d %s", c, b)
		}
		var out struct {
			Items []struct {
				Body string `json:"body"`
			} `json:"items"`
		}
		if err := json.Unmarshal(b, &out); err != nil {
			t.Fatalf("decode drain: %v", err)
		}
		res := make([]string, 0, len(out.Items))
		for _, it := range out.Items {
			res = append(res, it.Body)
		}
		return res
	}

	first := drainOnce()
	if len(first) != 1 || !strings.HasPrefix(first[0], "A:") {
		t.Fatalf("expected first drain to return only first 350KiB item within 512KiB budget, got count=%d", len(first))
	}
	second := drainOnce()
	if len(second) != 1 || !strings.HasPrefix(second[0], "B:") {
		t.Fatalf("expected second drain to return remaining 350KiB item cleanly, got count=%d", len(second))
	}
}

func TestVoiceBargeInNativeSteeringPromptBody(t *testing.T) {
	t.Parallel()
	env := setupLightMultiProjectHub(t)
	ctx := context.Background()

	// Native steering Runner (inject.v1 on Codex) receives clean Body + BodySHA256
	// alongside formatted PromptBody carrying [Voice Mode active:] & [Voice barge-in:].
	wsURL := "ws" + strings.TrimPrefix(env.ts.URL, "http") + "/ws/runner"
	conn, dispatches, injects := dialTestRunnerWSWithInject(t, ctx, wsURL, "hub-node", "run_codex_voice", env.runnerToken, protocol.AdapterCodex)
	t.Cleanup(func() { _ = conn.Close(websocket.StatusNormalClosure, "done") })
	env.runnerConn = conn
	env.dispatches = dispatches

	code, raw := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title:     "Codex Voice Steering",
		Goal:      "Analyze latency",
		Adapter:   protocol.AdapterCodex,
		VoiceMode: true,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create task = %d: %s", code, raw)
	}
	var created protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &created)
	df := env.waitDispatchForTask(t, created.Task.TaskID, 5*time.Second)

	sayEv, _, err := env.st.RecordBusSayToUserWithReplyAndNotify(
		ctx, created.Task.TaskID, df.AttemptID, "agent:hub",
		"第一句背景说明，第二句展开细节分析。", "", "codex_say_1", false,
	)
	if err != nil {
		t.Fatal(err)
	}

	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+created.Task.TaskID+"/followup", protocol.FollowupTaskRequest{
		Message:   "直接看结论就好",
		Mode:      protocol.FollowupModeInject,
		VoiceMode: true,
		VoiceInterrupt: &protocol.VoiceInterruptNote{
			EventID:   sayEv.EventID,
			HeardBody: "第一句背景说明…",
		},
	}, nil)
	if code != http.StatusAccepted {
		t.Fatalf("followup inject = %d %s", code, raw)
	}
	var pushed protocol.AttemptInjectFrame
	select {
	case pushed = <-injects:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for AttemptInjectFrame")
	}
	if pushed.Body != "直接看结论就好" {
		t.Fatalf("expected clean AttemptInjectFrame.Body, got %q", pushed.Body)
	}
	if pushed.BodySHA256 != store.InputBodyHash("直接看结论就好") {
		t.Fatalf("BodySHA256 must match clean raw body, got %q", pushed.BodySHA256)
	}
	if !strings.Contains(pushed.PromptBody, "[Voice Mode active:") ||
		!strings.Contains(pushed.PromptBody, "[Voice barge-in:") ||
		!strings.Contains(pushed.PromptBody, "第一句背景说明…") ||
		!strings.HasSuffix(pushed.PromptBody, "直接看结论就好") {
		t.Fatalf("expected voice mode + barge-in context in PromptBody, got:\n%s", pushed.PromptBody)
	}
}
