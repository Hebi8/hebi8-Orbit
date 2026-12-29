package hub_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/Hebi8/hebi8-Orbit/internal/hub"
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

type fakeStandbyBusMsg struct {
	MsgSeq         int64           `json:"msg_seq"`
	MsgID          string          `json:"msg_id"`
	ToMailboxID    string          `json:"to_mailbox_id"`
	FromMailboxID  string          `json:"from_mailbox_id"`
	Priority       string          `json:"priority"`
	Body           string          `json:"body"`
	Meta           json.RawMessage `json:"meta,omitempty"`
	IdempotencyKey string          `json:"idempotency_key,omitempty"`
	State          string          `json:"state"`
	CreatedAt      int64           `json:"created_at"`
}

type fakeStandbyBusd struct {
	mu          sync.Mutex
	seq         int64
	readCount   map[string]int
	byBox       map[string][]*fakeStandbyBusMsg
	readHit     chan string
	onEmptyRead func(mailboxID string)
	srv         *httptest.Server
}

func newFakeStandbyBusd(t *testing.T) *fakeStandbyBusd {
	t.Helper()
	fb := &fakeStandbyBusd{
		readCount: map[string]int{},
		byBox:     map[string][]*fakeStandbyBusMsg{},
		readHit:   make(chan string, 64),
	}
	fb.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/healthz":
			_, _ = w.Write([]byte(`{"status":"ok","db_rw":"ok","db_ro":"ok","instance_id":"fake_standby_bus"}`))
		case "/v1/wake/claim":
			_, _ = w.Write([]byte(`{"tickets":[]}`))
		case "/v1/messages/say":
			var req struct {
				ToMailboxID    string          `json:"to_mailbox_id"`
				FromMailboxID  string          `json:"from_mailbox_id"`
				Priority       string          `json:"priority"`
				Body           string          `json:"body"`
				Meta           json.RawMessage `json:"meta"`
				IdempotencyKey string          `json:"idempotency_key"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			fb.mu.Lock()
			if req.IdempotencyKey != "" {
				for _, existing := range fb.byBox[req.ToMailboxID] {
					if existing.IdempotencyKey == req.IdempotencyKey {
						cp := *existing
						fb.mu.Unlock()
						_ = json.NewEncoder(w).Encode(map[string]any{"message": cp, "deduplicated": true})
						return
					}
				}
			}
			fb.seq++
			prio := req.Priority
			if prio == "" {
				prio = "normal"
			}
			m := &fakeStandbyBusMsg{
				MsgSeq:         fb.seq,
				MsgID:          fmt.Sprintf("msg_fake_%d", fb.seq),
				ToMailboxID:    req.ToMailboxID,
				FromMailboxID:  req.FromMailboxID,
				Priority:       prio,
				Body:           req.Body,
				Meta:           req.Meta,
				IdempotencyKey: req.IdempotencyKey,
				State:          "unread",
				CreatedAt:      time.Now().UnixMilli(),
			}
			fb.byBox[req.ToMailboxID] = append(fb.byBox[req.ToMailboxID], m)
			cp := *m
			fb.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"message": cp, "deduplicated": false})
		case "/v1/messages/read":
			var req struct {
				HoldPending bool   `json:"hold_pending"`
				MailboxID   string `json:"mailbox_id"`
				IncludeRead bool   `json:"include_read"`
				Peek        bool   `json:"peek"`
				MsgID       string `json:"msg_id"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			fb.mu.Lock()
			if !req.Peek {
				fb.readCount[req.MailboxID]++
			}
			var out []fakeStandbyBusMsg
			var marked []string
			unreadLeft := 0
			for _, m := range fb.byBox[req.MailboxID] {
				if req.MsgID != "" {
					if m.MsgID == req.MsgID {
						out = append(out, *m)
					}
					continue
				}
				if !req.IncludeRead && m.State != "unread" {
					continue
				}
				cp := *m
				out = append(out, cp)
				if !req.Peek && m.State == "unread" {
					isPending := strings.HasPrefix(m.IdempotencyKey, "pending_input:")
					if !req.HoldPending || !isPending {
						m.State = "read"
						marked = append(marked, m.MsgID)
					} else {
						unreadLeft++
					}
				}
			}
			fb.mu.Unlock()
			var emptyHook func(string)
			if len(out) == 0 && !req.Peek && req.MsgID == "" && !req.IncludeRead {
				fb.mu.Lock()
				emptyHook = fb.onEmptyRead
				fb.mu.Unlock()
				select {
				case fb.readHit <- req.MailboxID:
				default:
				}
			}
			if emptyHook != nil {
				emptyHook(req.MailboxID)
			}
			if out == nil {
				out = []fakeStandbyBusMsg{}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"messages":         out,
				"marked_read":      len(marked),
				"marked_read_ids":  marked,
				"remaining_unread": unreadLeft,
			})
		case "/v1/messages/ack":
			var req struct {
				MailboxID       string   `json:"mailbox_id"`
				MsgIDs          []string `json:"msg_ids"`
				IdempotencyKeys []string `json:"idempotency_keys"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			idSet := map[string]bool{}
			for _, id := range req.MsgIDs {
				idSet[id] = true
			}
			keySet := map[string]bool{}
			for _, k := range req.IdempotencyKeys {
				keySet[k] = true
			}
			fb.mu.Lock()
			marked := 0
			for _, m := range fb.byBox[req.MailboxID] {
				if m.State == "unread" && (idSet[m.MsgID] || (m.IdempotencyKey != "" && keySet[m.IdempotencyKey])) {
					m.State = "read"
					marked++
				}
			}
			fb.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"marked_read": marked})
		default:
			_, _ = w.Write([]byte(`{"ok":true}`))
		}
	}))
	t.Cleanup(fb.srv.Close)
	return fb
}

func (fb *fakeStandbyBusd) drainReadHits() {
	for {
		select {
		case <-fb.readHit:
		default:
			return
		}
	}
}

func (fb *fakeStandbyBusd) readsFor(mailboxID string) int {
	fb.mu.Lock()
	defer fb.mu.Unlock()
	return fb.readCount[mailboxID]
}

func (fb *fakeStandbyBusd) waitReadHit(t *testing.T, mailboxID string, timeout time.Duration) {
	t.Helper()
	deadline := time.After(timeout)
	for {
		select {
		case got := <-fb.readHit:
			if got == mailboxID {
				return
			}
		case <-deadline:
			t.Fatalf("timed out waiting for fake busd /v1/messages/read on %s", mailboxID)
		}
	}
}

func TestBusReadStandbyWakeSingleDeliveryCancelAndGuards(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	fb := newFakeStandbyBusd(t)

	tmp := t.TempDir()
	cfgDir, dataDir := filepath.Join(tmp, "cfg"), filepath.Join(tmp, "data")
	for _, dir := range []string{cfgDir, dataDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	runnerToken := "runner-standby-secret"
	sum := sha256.Sum256([]byte(runnerToken))
	if err := os.WriteFile(filepath.Join(cfgDir, "machines.yaml"), []byte(
		"schemaVersion: 1\nmachines:\n  hub-node:\n    displayName: hub-node\n    transport: local_ws\n    tokenHash: \"sha256:"+hex.EncodeToString(sum[:])+"\"\n    capabilities: [primary-dev]\n",
	), 0o644); err != nil {
		t.Fatal(err)
	}

	st, err := store.Open(ctx, filepath.Join(dataDir, "orbit.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	cfg := protocol.DefaultHubConfig()
	cfg.ListenAddr = "127.0.0.1:4310"
	cfg.DataDir = dataDir
	cfg.ConfigDir = cfgDir
	cfg.DevToken = "dev-standby-secret"
	cfg.DisableAutoBus = true
	srv, err := hub.NewServer(ctx, hub.ServerOptions{
		HubConfig:      cfg,
		Store:          st,
		BusHTTPURL:     fb.srv.URL,
		DisableAutoBus: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.BusBridge().Start(ctx); err != nil {
		srv.Shutdown()
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(func() {
		srv.Shutdown()
		ts.Close()
	})

	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws/runner"
	conn, dispatches, injects := dialTestRunnerWSWithInject(t, ctx, wsURL, "hub-node", "run_standby_1", runnerToken, protocol.AdapterAgy, protocol.AdapterCodex, protocol.AdapterClaude)
	t.Cleanup(func() { _ = conn.Close(websocket.StatusNormalClosure, "done") })

	doAPI := func(method, path string, body any, extraHdr map[string]string) (int, []byte) {
		t.Helper()
		var buf bytes.Buffer
		if body != nil {
			_ = json.NewEncoder(&buf).Encode(body)
		}
		req, err := http.NewRequestWithContext(ctx, method, ts.URL+path, &buf)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Orbit-Dev-Token", "dev-standby-secret")
		req.Header.Set("X-Orbit-Request", "1")
		for k, v := range extraHdr {
			req.Header.Set(k, v)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out bytes.Buffer
		_, _ = out.ReadFrom(resp.Body)
		return resp.StatusCode, out.Bytes()
	}
	doRunnerDelegate := func(action string, payload any) (int, []byte) {
		return doAPI(http.MethodPost, "/api/runner/delegate/"+action, payload, map[string]string{
			"X-Orbit-Machine-Id": "hub-node",
			"Authorization":      "Bearer " + runnerToken,
		})
	}
	waitDispatch := func(taskID string) protocol.AttemptDispatchFrame {
		t.Helper()
		deadline := time.After(5 * time.Second)
		for {
			select {
			case df := <-dispatches:
				if df.TaskID == taskID {
					return df
				}
			case <-deadline:
				t.Fatalf("timed out waiting for dispatch on %s", taskID)
			}
		}
	}
	createTask := func(title string, adapter protocol.Adapter) (protocol.CreateTaskResponse, protocol.AttemptDispatchFrame) {
		t.Helper()
		c, b := doAPI(http.MethodPost, "/api/projects/"+protocol.ScratchProjectID+"/tasks", protocol.CreateTaskRequest{
			Title: title, Goal: "Hold conversation", Adapter: adapter,
		}, nil)
		if c != http.StatusCreated {
			t.Fatalf("create %s task = %d: %s", adapter, c, b)
		}
		var out protocol.CreateTaskResponse
		_ = json.Unmarshal(b, &out)
		return out, waitDispatch(out.Task.TaskID)
	}
	type readResult struct {
		code int
		raw  []byte
		dur  time.Duration
	}
	startStandbyRead := func(taskID, attID string, waitMs int) <-chan readResult {
		fb.drainReadHits()
		ch := make(chan readResult, 1)
		go func() {
			t0 := time.Now()
			c, b := doRunnerDelegate("bus-read", map[string]any{
				"callerTaskId":    taskID,
				"callerAttemptId": attID,
				"defer_ack":       true,
				"wait_ms":         waitMs,
			})
			ch <- readResult{code: c, raw: b, dur: time.Since(t0)}
		}()
		fb.waitReadHit(t, "task:"+taskID, 2*time.Second)
		return ch
	}
	assertEmptyWithin := func(label string, ch <-chan readResult, after time.Time) {
		t.Helper()
		select {
		case r := <-ch:
			if d := time.Since(after); d > 200*time.Millisecond {
				t.Fatalf("%s: expected unblock in <200ms after trigger, took %v", label, d)
			}
			var out struct{ Messages []json.RawMessage `json:"messages"` }
			if r.code != http.StatusOK || json.Unmarshal(r.raw, &out) != nil || len(out.Messages) != 0 {
				t.Fatalf("%s: expected empty messages, got %d %s", label, r.code, r.raw)
			}
		case <-time.After(1 * time.Second):
			t.Fatalf("%s: timed out waiting for standby exit", label)
		}
	}

	agyTask, dfAgy := createTask("AGY Standby", protocol.AdapterAgy)
	codexTask, dfCodex := createTask("Codex Standby", protocol.AdapterCodex)

	// --- (a1) AGY concurrent standby waiters: replacement yields empty, ONLY active waiter delivers;
	//          pre-ACK in-turn/drain returns 0 items, unacked plain bus_read stays re-readable, post-ACK drains 0 ---
	w1Agy := startStandbyRead(agyTask.Task.TaskID, dfAgy.AttemptID, 5000)
	replaceAt := time.Now()
	w2Agy := startStandbyRead(agyTask.Task.TaskID, dfAgy.AttemptID, 5000)
	assertEmptyWithin("agy_replaced_waiter", w1Agy, replaceAt)

	if c, b := doAPI(http.MethodPost, "/api/tasks/"+agyTask.Task.TaskID+"/followup", protocol.FollowupTaskRequest{
		Message: "next spoken question on agy", Mode: protocol.FollowupModeInject,
	}, nil); c != http.StatusAccepted {
		t.Fatalf("agy inject = %d: %s", c, b)
	}
	afterInject := time.Now()
	res := <-w2Agy
	if wakeDur := time.Since(afterInject); wakeDur > 500*time.Millisecond {
		t.Fatalf("expected agy standby wake well under 5s wait_ms, took %v", wakeDur)
	}
	var agyRead struct {
		Messages []struct{ Body string }   `json:"messages"`
		Receipts []protocol.BusInputReceipt `json:"input_receipts"`
	}
	if res.code != http.StatusOK || json.Unmarshal(res.raw, &agyRead) != nil || len(agyRead.Messages) != 1 || agyRead.Messages[0].Body != "next spoken question on agy" || len(agyRead.Receipts) != 1 {
		t.Fatalf("unexpected agy standby read: code=%d body=%s", res.code, res.raw)
	}

	// Pre-ACK: AGY /api/runner/in-turn/drain MUST NOT duplicate-deliver the pending input before ACK arrives!
	cPreDrain, bPreDrain := doAPI(http.MethodPost, "/api/runner/in-turn/drain", map[string]string{
		"taskId": agyTask.Task.TaskID, "attemptId": dfAgy.AttemptID, "leaseToken": dfAgy.LeaseToken,
	}, map[string]string{"X-Orbit-Machine-Id": "hub-node", "Authorization": "Bearer " + runnerToken})
	var preDrained struct{ Items []any `json:"items"` }
	if cPreDrain != http.StatusOK || json.Unmarshal(bPreDrain, &preDrained) != nil || len(preDrained.Items) != 0 {
		t.Fatalf("expected zero pre-ACK PreInvocation double-drain, got %d %s", cPreDrain, bPreDrain)
	}

	// Re-readability on unacked delivery: plain bus_read(defer_ack=true, wait_ms=0) MUST still replay the input.
	cReplay, bReplay := doRunnerDelegate("bus-read", map[string]any{
		"callerTaskId":    agyTask.Task.TaskID,
		"callerAttemptId": dfAgy.AttemptID,
		"defer_ack":       true,
	})
	var replayRead struct {
		Messages []struct{ Body string }   `json:"messages"`
		Receipts []protocol.BusInputReceipt `json:"input_receipts"`
	}
	if cReplay != http.StatusOK || json.Unmarshal(bReplay, &replayRead) != nil || len(replayRead.Messages) != 1 || replayRead.Messages[0].Body != "next spoken question on agy" || len(replayRead.Receipts) != 1 {
		t.Fatalf("expected unacked input to remain re-readable on plain bus_read, got %d %s", cReplay, bReplay)
	}

	// Confirm 2-phase ACK, then verify post-ACK drain is also 0 and InTurnInputs recorded once.
	if c, b := doRunnerDelegate("bus-read", map[string]any{
		"callerTaskId":    agyTask.Task.TaskID,
		"callerAttemptId": dfAgy.AttemptID,
		"ack":             agyRead.Receipts,
	}); c != http.StatusOK {
		t.Fatalf("agy ack failed: %d %s", c, b)
	}
	cDrain, bDrain := doAPI(http.MethodPost, "/api/runner/in-turn/drain", map[string]string{
		"taskId": agyTask.Task.TaskID, "attemptId": dfAgy.AttemptID, "leaseToken": dfAgy.LeaseToken,
	}, map[string]string{"X-Orbit-Machine-Id": "hub-node", "Authorization": "Bearer " + runnerToken})
	var drained struct{ Items []any `json:"items"` }
	if cDrain != http.StatusOK || json.Unmarshal(bDrain, &drained) != nil || len(drained.Items) != 0 {
		t.Fatalf("expected zero post-ACK PreInvocation double-drain, got %d %s", cDrain, bDrain)
	}

	// --- (a2) AGY mode="inject" submitted JUST BEFORE bus_read(wait_ms=5000) is mirrored and returned immediately ---
	if c, b := doAPI(http.MethodPost, "/api/tasks/"+agyTask.Task.TaskID+"/followup", protocol.FollowupTaskRequest{
		Message: "submitted right before standby", Mode: protocol.FollowupModeInject,
	}, nil); c != http.StatusAccepted {
		t.Fatalf("agy pre-standby inject = %d: %s", c, b)
	}
	preReadsBefore := fb.readsFor("task:" + agyTask.Task.TaskID)
	preT0 := time.Now()
	cPre, bPre := doRunnerDelegate("bus-read", map[string]any{
		"callerTaskId":    agyTask.Task.TaskID,
		"callerAttemptId": dfAgy.AttemptID,
		"defer_ack":       true,
		"wait_ms":         5000,
	})
	var preRead struct {
		Messages []struct{ Body string }   `json:"messages"`
		Receipts []protocol.BusInputReceipt `json:"input_receipts"`
	}
	if fb.readsFor("task:"+agyTask.Task.TaskID)-preReadsBefore != 1 || time.Since(preT0) > 1000*time.Millisecond || cPre != http.StatusOK || json.Unmarshal(bPre, &preRead) != nil || len(preRead.Messages) != 1 || preRead.Messages[0].Body != "submitted right before standby" || len(preRead.Receipts) != 1 {
		t.Fatalf("expected immediate single-pass delivery of pre-standby agy inject, dur=%v code=%d body=%s", time.Since(preT0), cPre, bPre)
	}
	if c, b := doRunnerDelegate("bus-read", map[string]any{
		"callerTaskId":    agyTask.Task.TaskID,
		"callerAttemptId": dfAgy.AttemptID,
		"ack":             preRead.Receipts,
	}); c != http.StatusOK {
		t.Fatalf("agy pre-standby ack = %d %s", c, b)
	}

	// --- (a3 & a4) Codex concurrent standby waiters + single-delivery on human inject & peer bus_say (zero _session/steering) ---
	w1Codex := startStandbyRead(codexTask.Task.TaskID, dfCodex.AttemptID, 5000)
	replaceCodexAt := time.Now()
	w2Codex := startStandbyRead(codexTask.Task.TaskID, dfCodex.AttemptID, 5000)
	assertEmptyWithin("codex_replaced_waiter", w1Codex, replaceCodexAt)

	cCodex, bCodex := doAPI(http.MethodPost, "/api/tasks/"+codexTask.Task.TaskID+"/followup", protocol.FollowupTaskRequest{
		Message: "human inject during codex standby", Mode: protocol.FollowupModeInject,
	}, nil)
	var codexFResp protocol.FollowupTaskResponse
	if cCodex != http.StatusAccepted || json.Unmarshal(bCodex, &codexFResp) != nil || codexFResp.PendingInput == nil {
		t.Fatalf("codex inject = %d: %s", cCodex, bCodex)
	}
	if codexFResp.PendingInput.Payload["steeringInFlightAttemptId"] != nil {
		t.Fatalf("codex inject during standby must NOT set steeringInFlightAttemptId, got %+v", codexFResp.PendingInput.Payload)
	}
	afterCodexInject := time.Now()
	res = <-w2Codex
	if wakeDur := time.Since(afterCodexInject); wakeDur > 500*time.Millisecond {
		t.Fatalf("expected codex standby wake well under 5s wait_ms, took %v", wakeDur)
	}
	var codexRead struct {
		Messages []struct{ Body string }   `json:"messages"`
		Receipts []protocol.BusInputReceipt `json:"input_receipts"`
	}
	if res.code != http.StatusOK || json.Unmarshal(res.raw, &codexRead) != nil || len(codexRead.Messages) != 1 || codexRead.Messages[0].Body != "human inject during codex standby" || len(codexRead.Receipts) != 1 {
		t.Fatalf("unexpected codex standby human read: code=%d body=%s", res.code, res.raw)
	}
	if c, b := doRunnerDelegate("bus-read", map[string]any{
		"callerTaskId":    codexTask.Task.TaskID,
		"callerAttemptId": dfCodex.AttemptID,
		"ack":             codexRead.Receipts,
	}); c != http.StatusOK {
		t.Fatalf("codex ack = %d %s", c, b)
	}

	cChild, bChild := doAPI(http.MethodPost, "/api/tasks/"+codexTask.Task.TaskID+"/children", protocol.CreateChildTaskRequest{
		Title: "Codex Child", Goal: "Send peer ping", SettlePolicy: "immediate",
	}, nil)
	if cChild != http.StatusCreated {
		t.Fatalf("create child = %d: %s", cChild, bChild)
	}
	var childTask protocol.CreateTaskResponse
	_ = json.Unmarshal(bChild, &childTask)
	dfChild := waitDispatch(childTask.Task.TaskID)

	resCh := startStandbyRead(codexTask.Task.TaskID, dfCodex.AttemptID, 5000)
	if c, b := doRunnerDelegate("bus-say", map[string]any{
		"callerTaskId":    childTask.Task.TaskID,
		"callerAttemptId": dfChild.AttemptID,
		"to":              "@parent",
		"body":            "peer ping during codex standby",
	}); c != http.StatusOK {
		t.Fatalf("peer bus-say = %d %s", c, b)
	}
	afterPeer := time.Now()
	res = <-resCh
	if wakeDur := time.Since(afterPeer); wakeDur > 500*time.Millisecond {
		t.Fatalf("expected codex standby wake on peer bus_say well under 5s wait_ms, took %v", wakeDur)
	}
	if res.code != http.StatusOK || !bytes.Contains(res.raw, []byte("peer ping during codex standby")) {
		t.Fatalf("unexpected codex standby peer read: %d %s", res.code, res.raw)
	}
	select {
	case inf := <-injects:
		t.Fatalf("expected ZERO WS _session/steering push during codex standby, got %+v", inf)
	case <-time.After(60 * time.Millisecond):
	}

	// --- (b) Pre-existing next-turn DeferToNextTurn queue & pre-existing Codex native steering skip sleep (<200ms) ---
	resCh = startStandbyRead(agyTask.Task.TaskID, dfAgy.AttemptID, 10000)
	if c, b := doAPI(http.MethodPost, "/api/tasks/"+agyTask.Task.TaskID+"/followup", protocol.FollowupTaskRequest{
		Message: "defer next turn", Mode: protocol.FollowupModeQueue, DeferToNextTurn: true,
	}, nil); c != http.StatusAccepted {
		t.Fatalf("deferred queue = %d %s", c, b)
	}
	assertEmptyWithin("deferred_queue_breaks_active_standby", resCh, time.Now())

	// Subsequent bus_read(wait_ms=5000) while DeferToNextTurn=true is ALREADY queued MUST skip sleep immediately.
	deferReadsBefore := fb.readsFor("task:" + agyTask.Task.TaskID)
	tSkipDefer := time.Now()
	cSkipDefer, bSkipDefer := doRunnerDelegate("bus-read", map[string]any{
		"callerTaskId":    agyTask.Task.TaskID,
		"callerAttemptId": dfAgy.AttemptID,
		"defer_ack":       true,
		"wait_ms":         5000,
	})
	var skipDeferOut struct{ Messages []json.RawMessage `json:"messages"` }
	if fb.readsFor("task:"+agyTask.Task.TaskID)-deferReadsBefore != 1 || time.Since(tSkipDefer) > 1000*time.Millisecond || cSkipDefer != http.StatusOK || json.Unmarshal(bSkipDefer, &skipDeferOut) != nil || len(skipDeferOut.Messages) != 0 {
		t.Fatalf("pre-existing DeferToNextTurn must skip standby sleep immediately, dur=%v code=%d body=%s", time.Since(tSkipDefer), cSkipDefer, bSkipDefer)
	}

	// Pre-existing Codex native _session/steering in-flight BEFORE bus_read(wait_ms=5000) MUST skip sleep immediately.
	codexSteerTask, dfCodexSteer := createTask("Codex Steering Pre-Standby", protocol.AdapterCodex)
	if c, b := doAPI(http.MethodPost, "/api/tasks/"+codexSteerTask.Task.TaskID+"/followup", protocol.FollowupTaskRequest{
		Message: "native steering already in flight", Mode: protocol.FollowupModeInject,
	}, nil); c != http.StatusAccepted {
		t.Fatalf("codex native steering followup = %d %s", c, b)
	}
	select {
	case inf := <-injects:
		if inf.Body != "native steering already in flight" {
			t.Fatalf("unexpected steering frame: %+v", inf)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("expected native _session/steering push when codex is not in standby")
	}
	steerReadsBefore := fb.readsFor("task:" + codexSteerTask.Task.TaskID)
	tSkipSteer := time.Now()
	cSkipSteer, bSkipSteer := doRunnerDelegate("bus-read", map[string]any{
		"callerTaskId":    codexSteerTask.Task.TaskID,
		"callerAttemptId": dfCodexSteer.AttemptID,
		"defer_ack":       true,
		"wait_ms":         5000,
	})
	var skipSteerOut struct{ Messages []json.RawMessage `json:"messages"` }
	if fb.readsFor("task:"+codexSteerTask.Task.TaskID)-steerReadsBefore != 1 || time.Since(tSkipSteer) > 1000*time.Millisecond || cSkipSteer != http.StatusOK || json.Unmarshal(bSkipSteer, &skipSteerOut) != nil || len(skipSteerOut.Messages) != 0 {
		t.Fatalf("pre-existing steeringInFlight must skip standby sleep immediately, dur=%v code=%d body=%s", time.Since(tSkipSteer), cSkipSteer, bSkipSteer)
	}

	// --- (c) Plain queue, steer, and cancel break active bus_read(wait_ms=10000) in <200ms ---
	resCh = startStandbyRead(codexTask.Task.TaskID, dfCodex.AttemptID, 10000)
	cQ, bQ := doAPI(http.MethodPost, "/api/tasks/"+codexTask.Task.TaskID+"/followup", protocol.FollowupTaskRequest{
		Message: "plain queue next turn", Mode: protocol.FollowupModeQueue,
	}, nil)
	var plainQResp protocol.FollowupTaskResponse
	if cQ != http.StatusAccepted || json.Unmarshal(bQ, &plainQResp) != nil || plainQResp.PendingInput == nil {
		t.Fatalf("plain queue = %d %s", cQ, bQ)
	}
	assertEmptyWithin("plain_queue", resCh, time.Now())
	if cDel, bDel := doAPI(http.MethodDelete, "/api/tasks/"+codexTask.Task.TaskID+"/queue/"+plainQResp.PendingInput.InputID, nil, nil); cDel != http.StatusOK {
		t.Fatalf("delete plain queue = %d %s", cDel, bDel)
	}

	resCh = startStandbyRead(codexTask.Task.TaskID, dfCodex.AttemptID, 10000)
	if c, b := doAPI(http.MethodPost, "/api/tasks/"+codexTask.Task.TaskID+"/cancel", protocol.CancelTaskRequest{Reason: "stop"}, nil); c != http.StatusOK {
		t.Fatalf("cancel = %d %s", c, b)
	}
	assertEmptyWithin("cancel", resCh, time.Now())

	steerTask, dfSteer := createTask("Steer Standby", protocol.AdapterAgy)
	resCh = startStandbyRead(steerTask.Task.TaskID, dfSteer.AttemptID, 10000)
	if c, b := doAPI(http.MethodPost, "/api/tasks/"+steerTask.Task.TaskID+"/followup", protocol.FollowupTaskRequest{
		Message: "steer now", Mode: protocol.FollowupModeSteer,
	}, nil); c != http.StatusAccepted {
		t.Fatalf("steer = %d %s", c, b)
	}
	assertEmptyWithin("steer", resCh, time.Now())

	// --- (d) Server-side presence guards force wait_ms=0 on unattended, hebi8_patrol, and subscribed_wakeup ---
	for _, tc := range []struct {
		name string
		mode string
	}{
		{"unattended", protocol.TurnPresenceUnattended},
		{"hebi8_patrol", protocol.TurnPresenceHebi8Patrol},
		{"subscribed_wakeup", protocol.TurnPresenceSubscribedWakeup},
	} {
		if _, err := st.WriteDB().Exec(`UPDATE attempts SET turn_presence_mode = ? WHERE attempt_id = ?`, tc.mode, dfChild.AttemptID); err != nil {
			t.Fatal(err)
		}
		guardReadsBefore := fb.readsFor("task:" + childTask.Task.TaskID)
		t0 := time.Now()
		c, b := doRunnerDelegate("bus-read", map[string]any{
			"callerTaskId":    childTask.Task.TaskID,
			"callerAttemptId": dfChild.AttemptID,
			"defer_ack":       true,
			"wait_ms":         10000,
		})
		if fb.readsFor("task:"+childTask.Task.TaskID)-guardReadsBefore != 1 || time.Since(t0) > 1000*time.Millisecond {
			t.Fatalf("mode %q must force wait_ms=0 and return immediately, took %v", tc.mode, time.Since(t0))
		}
		var out struct{ Messages []json.RawMessage `json:"messages"` }
		if c != http.StatusOK || json.Unmarshal(b, &out) != nil || len(out.Messages) != 0 {
			t.Fatalf("mode %q unexpected response: %d %s", tc.mode, c, b)
		}
	}

	// --- (e) Concurrent TOCTOU race regressions (Reviewer R2 #1 & #2): lockTaskMailbox guarantees single delivery ---
	agyRaceTask, dfAgyRace := createTask("AGY Drain vs BusRead Race", protocol.AdapterAgy)
	for i := 0; i < 8; i++ {
		wantBody := fmt.Sprintf("agy-race-msg-%d", i)
		if c, b := doAPI(http.MethodPost, "/api/tasks/"+agyRaceTask.Task.TaskID+"/followup", protocol.FollowupTaskRequest{
			Message: wantBody, Mode: protocol.FollowupModeInject,
		}, nil); c != http.StatusAccepted {
			t.Fatalf("agy race inject %d = %d: %s", i, c, b)
		}
		startGate := make(chan struct{})
		var wg sync.WaitGroup
		var gotDrain, gotBusRead int
		var gotReceipts []protocol.BusInputReceipt
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-startGate
			cD, bD := doAPI(http.MethodPost, "/api/runner/in-turn/drain", map[string]string{
				"taskId": agyRaceTask.Task.TaskID, "attemptId": dfAgyRace.AttemptID, "leaseToken": dfAgyRace.LeaseToken,
			}, map[string]string{"X-Orbit-Machine-Id": "hub-node", "Authorization": "Bearer " + runnerToken})
			var dOut struct{ Items []struct{ Body string } `json:"items"` }
			if cD == http.StatusOK && json.Unmarshal(bD, &dOut) == nil {
				for _, it := range dOut.Items {
					if strings.Contains(it.Body, wantBody) {
						gotDrain++
					}
				}
			}
		}()
		go func() {
			defer wg.Done()
			<-startGate
			cR, bR := doRunnerDelegate("bus-read", map[string]any{
				"callerTaskId":    agyRaceTask.Task.TaskID,
				"callerAttemptId": dfAgyRace.AttemptID,
				"defer_ack":       true,
				"wait_ms":         50,
			})
			var rOut struct {
				Messages []struct{ Body string }   `json:"messages"`
				Receipts []protocol.BusInputReceipt `json:"input_receipts"`
			}
			if cR == http.StatusOK && json.Unmarshal(bR, &rOut) == nil {
				for _, m := range rOut.Messages {
					if strings.Contains(m.Body, wantBody) {
						gotBusRead++
					}
				}
				gotReceipts = rOut.Receipts
			}
		}()
		close(startGate)
		wg.Wait()
		if gotDrain+gotBusRead != 1 {
			t.Fatalf("iter %d: expected exact single delivery across AGY drain(%d) + bus_read(%d) for %q", i, gotDrain, gotBusRead, wantBody)
		}
		if len(gotReceipts) > 0 {
			if c, b := doRunnerDelegate("bus-read", map[string]any{
				"callerTaskId":    agyRaceTask.Task.TaskID,
				"callerAttemptId": dfAgyRace.AttemptID,
				"ack":             gotReceipts,
			}); c != http.StatusOK {
				t.Fatalf("iter %d ack = %d %s", i, c, b)
			}
		}
	}

	codexRaceTask, dfCodexRace := createTask("Codex Steering vs Standby BusRead Race", protocol.AdapterCodex)
	for i := 0; i < 8; i++ {
		wantBody := fmt.Sprintf("codex-race-msg-%d", i)
		startGate := make(chan struct{})
		var wg sync.WaitGroup
		var gotBusRead int
		var gotReceipts []protocol.BusInputReceipt
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-startGate
			cF, bF := doAPI(http.MethodPost, "/api/tasks/"+codexRaceTask.Task.TaskID+"/followup", protocol.FollowupTaskRequest{
				Message: wantBody, Mode: protocol.FollowupModeInject,
			}, nil)
			if cF != http.StatusAccepted {
				t.Errorf("codex race followup %d = %d: %s", i, cF, bF)
			}
		}()
		go func() {
			defer wg.Done()
			<-startGate
			cR, bR := doRunnerDelegate("bus-read", map[string]any{
				"callerTaskId":    codexRaceTask.Task.TaskID,
				"callerAttemptId": dfCodexRace.AttemptID,
				"defer_ack":       true,
				"wait_ms":         80,
			})
			var rOut struct {
				Messages []struct{ Body string }   `json:"messages"`
				Receipts []protocol.BusInputReceipt `json:"input_receipts"`
			}
			if cR == http.StatusOK && json.Unmarshal(bR, &rOut) == nil {
				for _, m := range rOut.Messages {
					if strings.Contains(m.Body, wantBody) {
						gotBusRead++
					}
				}
				gotReceipts = rOut.Receipts
			}
		}()
		close(startGate)
		wg.Wait()

		gotSteering := 0
	drainSteering:
		for {
			select {
			case inf := <-injects:
				if strings.Contains(inf.Body, wantBody) {
					gotSteering++
				}
			case <-time.After(15 * time.Millisecond):
				break drainSteering
			}
		}
		if gotSteering+gotBusRead != 1 {
			t.Fatalf("iter %d: expected exact single delivery across Codex _session/steering(%d) + bus_read(%d) for %q", i, gotSteering, gotBusRead, wantBody)
		}
		if len(gotReceipts) > 0 {
			if c, b := doRunnerDelegate("bus-read", map[string]any{
				"callerTaskId":    codexRaceTask.Task.TaskID,
				"callerAttemptId": dfCodexRace.AttemptID,
				"ack":             gotReceipts,
			}); c != http.StatusOK {
				t.Fatalf("iter %d codex ack = %d %s", i, c, b)
			}
		} else {
			// Native _session/steering won the race: clear in-flight row via simulated runner confirmation or delete so next iteration starts clean.
			items, _ := st.ListPendingInputs(context.Background(), codexRaceTask.Task.TaskID)
			for _, pi := range items {
				if pi.Body == wantBody {
					_, _, _, _ = st.ConsumePendingInputInTurn(context.Background(), codexRaceTask.Task.TaskID, pi.InputID, dfCodexRace.AttemptID, store.InputBodyHash(pi.Body))
				}
			}
		}
	}

	// CancelTask arriving while readBusMessagesOnce is still in-flight (before registerBusReadStandby)
	// must NOT leave bus_read sleeping for wait_ms on an already-cancelled attempt.
	cancelMidReadTask, dfCancelMidRead := createTask("Cancel Mid Read TOCTOU", protocol.AdapterCodex)
	midReadEntered := make(chan struct{})
	releaseMidRead := make(chan struct{})
	fb.mu.Lock()
	fb.onEmptyRead = func(mailboxID string) {
		if mailboxID == "task:"+cancelMidReadTask.Task.TaskID {
			close(midReadEntered)
			<-releaseMidRead
		}
	}
	fb.mu.Unlock()
	midReadDone := make(chan readResult, 1)
	go func() {
		t0 := time.Now()
		c, b := doRunnerDelegate("bus-read", map[string]any{
			"callerTaskId":    cancelMidReadTask.Task.TaskID,
			"callerAttemptId": dfCancelMidRead.AttemptID,
			"defer_ack":       true,
			"wait_ms":         10000,
		})
		midReadDone <- readResult{code: c, raw: b, dur: time.Since(t0)}
	}()
	<-midReadEntered
	if c, b := doAPI(http.MethodPost, "/api/tasks/"+cancelMidReadTask.Task.TaskID+"/cancel", protocol.CancelTaskRequest{Reason: "stop mid-read"}, nil); c != http.StatusOK {
		close(releaseMidRead)
		t.Fatalf("mid-read cancel = %d %s", c, b)
	}
	fb.mu.Lock()
	fb.onEmptyRead = nil
	fb.mu.Unlock()
	releasedAt := time.Now()
	close(releaseMidRead)
	assertEmptyWithin("cancel_mid_read_toctou", midReadDone, releasedAt)
}
