package hub_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/Hebi8/hebi8-Orbit/internal/hub"
	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

type fakeBgBusMsg struct {
	MsgSeq         int64           `json:"msg_seq"`
	MsgID          string          `json:"msg_id"`
	ToMailboxID    string          `json:"to_mailbox_id"`
	FromMailboxID  string          `json:"from_mailbox_id"`
	Priority       string          `json:"priority"`
	Body           string          `json:"body"`
	Meta           json.RawMessage `json:"meta"`
	IdempotencyKey string          `json:"idempotency_key"`
	NoWake         bool            `json:"no_wake"`
	State          string          `json:"state"`
	CreatedAt      int64           `json:"created_at"`
}

type fakeBgBusd struct {
	mu          sync.Mutex
	seq         int64
	msgs        []*fakeBgBusMsg
	failNextSay atomic.Bool
	srv         *httptest.Server
}

func newFakeBgBusd(t *testing.T) *fakeBgBusd {
	t.Helper()
	fb := &fakeBgBusd{}
	fb.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/healthz":
			_, _ = w.Write([]byte(`{"status":"ok","db_rw":"ok","db_ro":"ok","instance_id":"fake_bg_bus"}`))
		case "/v1/wake/claim":
			_, _ = w.Write([]byte(`{"tickets":[]}`))
		case "/v1/messages/say":
			if fb.failNextSay.CompareAndSwap(true, false) {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"error":"transient busd 503"}`))
				return
			}
			var req struct {
				ToMailboxID    string          `json:"to_mailbox_id"`
				FromMailboxID  string          `json:"from_mailbox_id"`
				Priority       string          `json:"priority"`
				Body           string          `json:"body"`
				Meta           json.RawMessage `json:"meta"`
				IdempotencyKey string          `json:"idempotency_key"`
				NoWake         bool            `json:"no_wake"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			fb.mu.Lock()
			if req.IdempotencyKey != "" {
				for _, m := range fb.msgs {
					if m.ToMailboxID == req.ToMailboxID && m.IdempotencyKey == req.IdempotencyKey {
						cp := *m
						fb.mu.Unlock()
						_ = json.NewEncoder(w).Encode(map[string]any{"message": cp, "deduplicated": true})
						return
					}
				}
			}
			fb.seq++
			m := &fakeBgBusMsg{
				MsgSeq:         fb.seq,
				MsgID:          fmt.Sprintf("msg_bg_%d", fb.seq),
				ToMailboxID:    req.ToMailboxID,
				FromMailboxID:  req.FromMailboxID,
				Priority:       req.Priority,
				Body:           req.Body,
				Meta:           req.Meta,
				IdempotencyKey: req.IdempotencyKey,
				NoWake:         req.NoWake,
				State:          "unread",
				CreatedAt:      time.Now().UnixMilli(),
			}
			fb.msgs = append(fb.msgs, m)
			cp := *m
			fb.mu.Unlock()
			tkID := ""
			if !req.NoWake {
				tkID = fmt.Sprintf("wtk_bg_%d", cp.MsgSeq)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"message": cp, "deduplicated": false, "wake_ticket_id": tkID})
		case "/v1/messages/ack":
			var req struct {
				MailboxID       string   `json:"mailbox_id"`
				MsgIDs          []string `json:"msg_ids"`
				IdempotencyKeys []string `json:"idempotency_keys"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			fb.mu.Lock()
			marked := 0
			for _, m := range fb.msgs {
				if m.ToMailboxID != req.MailboxID || m.State != "unread" {
					continue
				}
				if slices.Contains(req.MsgIDs, m.MsgID) || (m.IdempotencyKey != "" && slices.Contains(req.IdempotencyKeys, m.IdempotencyKey)) {
					m.State = "read"
					marked++
				}
			}
			fb.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"marked_read": marked, "skipped_tickets": marked})
		default:
			_, _ = w.Write([]byte(`{"ok":true}`))
		}
	}))
	t.Cleanup(fb.srv.Close)
	return fb
}

func setupBgTestHubL1(t *testing.T, busURL string) (*hub.Server, *store.Store, *httptest.Server, string) {
	t.Helper()
	ctx := t.Context()
	srv, st, cfgDir, _ := setupTestHub(t, func(cfg *protocol.HubConfig) {
		cfg.DevOpen = true
		cfg.BusHTTPURL = busURL
		cfg.DisableAutoBus = true
	}, nil)
	t.Cleanup(srv.Shutdown)

	runnerToken := "runner-bg-l1-secret"
	sum := sha256.Sum256([]byte(runnerToken))
	if err := os.WriteFile(filepath.Join(cfgDir, "machines.yaml"), []byte(
		"schemaVersion: 1\nmachines:\n  hub-node:\n    displayName: hub-node\n    transport: local_ws\n    tokenHash: \"sha256:"+hex.EncodeToString(sum[:])+"\"\n    capabilities: [primary-dev]\n",
	), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := srv.ReloadConfig(ctx); err != nil {
		t.Fatal(err)
	}
	if err := srv.BusBridge().Start(ctx); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return srv, st, ts, runnerToken
}

func doHubTestJSON(t *testing.T, method, url string, body any, headers map[string]string) (int, []byte) {
	t.Helper()
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(context.Background(), method, url, r)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Orbit-Request", "1")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s failed: %v", method, url, err)
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, out
}

func TestHubBgCompleteAckAndEightWakeCap(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fb := newFakeBgBusd(t)
	_, st, ts, runnerToken := setupBgTestHubL1(t, fb.srv.URL)

	runnerHdrs := map[string]string{
		"X-Orbit-Machine-Id": "hub-node",
		"Authorization":      "Bearer " + runnerToken,
	}

	cr, err := st.CreateTask(ctx, store.CreateTaskParams{
		ProjectID:     "demo-app",
		Title:         "BG Worker Task",
		Goal:          "Run long builds",
		MachineID:     "hub-node",
		Adapter:       protocol.AdapterAgy,
		CreatedBy:     protocol.TaskCreatedByHuman,
		ActorKind:     protocol.ActorHuman,
		CreateAttempt: true,
		LeaseTTLMs:    45000,
	})
	if err != nil {
		t.Fatal(err)
	}
	taskID := cr.Task.TaskID
	attemptID := cr.Attempt.AttemptID

	// Finish attempt so the task is idle (the normal sleeping state when bg job exits).
	if _, err := st.IngestOutboxBatch(ctx, "hub-node", "run_l1", protocol.AttemptOutboxBatchFrame{
		AttemptID:  attemptID,
		LeaseToken: cr.Attempt.LeaseToken,
		Items: []protocol.OutboxItem{
			{OutboxSeq: 1, EventID: "evt_run_1", FrameType: protocol.OutboxFrameState, Payload: map[string]any{"state": "running"}},
			{OutboxSeq: 2, EventID: "evt_done_1", FrameType: protocol.OutboxFrameState, Payload: map[string]any{"state": "succeeded"}},
		},
	}); err != nil {
		t.Fatal(err)
	}

	// Wrong attemptId MUST be rejected with 403.
	code, _ := doHubTestJSON(t, http.MethodPost, ts.URL+"/api/runner/bg/complete", protocol.RunnerBgCompleteRequest{
		TaskID: taskID, AttemptID: "att_forged", JobID: "bg_bad", State: protocol.BgJobExited, Summary: "forged",
	}, runnerHdrs)
	if code != http.StatusForbidden {
		t.Fatalf("expected 403 for forged attemptId, got %d", code)
	}

	// Verify hop clamping: 0 -> 1, 3 -> 3, 5 -> 4, and 8 consecutive jobs wake while 9th trips circuit breaker!
	for i := 1; i <= 8; i++ {
		if i == 2 {
			_ = st.RaiseTaskAutoHopCount(ctx, taskID, 3, "trc_mid")
		} else if i == 3 {
			_ = st.RaiseTaskAutoHopCount(ctx, taskID, 5, "trc_high")
		}
		code, raw := doHubTestJSON(t, http.MethodPost, ts.URL+"/api/runner/bg/complete", protocol.RunnerBgCompleteRequest{
			TaskID:    taskID,
			AttemptID: attemptID,
			JobID:     fmt.Sprintf("bg_job_%d", i),
			Label:     fmt.Sprintf("build-%d", i),
			State:     protocol.BgJobExited,
			ExitCode:  0,
			LogPath:   fmt.Sprintf("/home/orbit/bg/%s/bg_job_%d.log", taskID, i),
			Summary:   fmt.Sprintf("job %d done", i),
		}, runnerHdrs)
		if code != http.StatusOK {
			t.Fatalf("job %d complete = %d: %s", i, code, string(raw))
		}
		var resp protocol.RunnerBgCompleteResponse
		_ = json.Unmarshal(raw, &resp)
		if !resp.WakeAllowed || resp.CircuitTripped || resp.WakeCount != i {
			t.Fatalf("unexpected job %d response: %+v", i, resp)
		}
	}

	// Check envelope clamping on first 3 recorded bus messages.
	fb.mu.Lock()
	if len(fb.msgs) != 8 {
		fb.mu.Unlock()
		t.Fatalf("expected 8 bus messages, got %d", len(fb.msgs))
	}
	wantHops := []int{1, 3, 4}
	for idx, wantHop := range wantHops {
		var meta struct {
			Kind     string `json:"kind"`
			Envelope struct {
				Tier         string `json:"tier"`
				AutoHopCount int    `json:"auto_hop_count"`
			} `json:"envelope"`
		}
		_ = json.Unmarshal(fb.msgs[idx].Meta, &meta)
		if fb.msgs[idx].FromMailboxID != "system:bg_job" || meta.Kind != "bg_job_exit" || meta.Envelope.Tier != "system" || meta.Envelope.AutoHopCount != wantHop {
			fb.mu.Unlock()
			t.Fatalf("msg[%d] mismatch: from=%s meta=%s wantHop=%d", idx, fb.msgs[idx].FromMailboxID, string(fb.msgs[idx].Meta), wantHop)
		}
	}
	fb.mu.Unlock()

	// Replaying job #3 MUST be idempotent and MUST NOT consume an extra slot!
	code, raw := doHubTestJSON(t, http.MethodPost, ts.URL+"/api/runner/bg/complete", protocol.RunnerBgCompleteRequest{
		TaskID: taskID, AttemptID: attemptID, JobID: "bg_job_3", State: protocol.BgJobExited, Summary: "replay",
	}, runnerHdrs)
	var replayResp protocol.RunnerBgCompleteResponse
	_ = json.Unmarshal(raw, &replayResp)
	if code != http.StatusOK || !replayResp.Deduplicated || !replayResp.WakeAllowed {
		t.Fatalf("expected idempotent replay for bg_job_3, got %d %+v", code, replayResp)
	}

	// Job #9 MUST trip the 8-wake circuit breaker (no_wake=true + EventTaskBlocked + open inbox alert).
	code, raw = doHubTestJSON(t, http.MethodPost, ts.URL+"/api/runner/bg/complete", protocol.RunnerBgCompleteRequest{
		TaskID: taskID, AttemptID: attemptID, JobID: "bg_job_9", State: protocol.BgJobExited, Summary: "9th job",
	}, runnerHdrs)
	if code != http.StatusOK {
		t.Fatalf("job 9 complete = %d: %s", code, string(raw))
	}
	var resp9 protocol.RunnerBgCompleteResponse
	_ = json.Unmarshal(raw, &resp9)
	if resp9.WakeAllowed || !resp9.CircuitTripped || resp9.WakeCount != 9 {
		t.Fatalf("expected circuit tripped on 9th job, got %+v", resp9)
	}
	fb.mu.Lock()
	msg9 := fb.msgs[len(fb.msgs)-1]
	fb.mu.Unlock()
	if !msg9.NoWake {
		t.Fatalf("expected no_wake=true on 9th job bus message")
	}
	var alertCount int
	_ = st.ReadDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM inbox_items WHERE task_id = ? AND category = 'task_blocked' AND state = 'open'`, taskID).Scan(&alertCount)
	if alertCount != 1 {
		t.Fatalf("expected 1 open task_blocked inbox alert on 9th bg wake, got %d", alertCount)
	}

	// /api/runner/bg/ack marks bg_exit:bg_job_8 read AND frees its slot in bg_wake_jobs_json!
	code, raw = doHubTestJSON(t, http.MethodPost, ts.URL+"/api/runner/bg/ack", protocol.RunnerBgAckRequest{
		TaskID: taskID, AttemptID: attemptID, JobID: "bg_job_8",
	}, runnerHdrs)
	if code != http.StatusOK {
		t.Fatalf("bg ack = %d: %s", code, string(raw))
	}
	var ackResp protocol.RunnerBgAckResponse
	_ = json.Unmarshal(raw, &ackResp)
	if ackResp.MarkedRead != 1 {
		t.Fatalf("expected markedRead=1 on bg ack, got %+v", ackResp)
	}

	// Because slot #8 was released by ack, bg_job_10 can claim slot #8 cleanly!
	code, raw = doHubTestJSON(t, http.MethodPost, ts.URL+"/api/runner/bg/complete", protocol.RunnerBgCompleteRequest{
		TaskID: taskID, AttemptID: attemptID, JobID: "bg_job_10", State: protocol.BgJobExited, Summary: "10th after ack",
	}, runnerHdrs)
	var resp10 protocol.RunnerBgCompleteResponse
	_ = json.Unmarshal(raw, &resp10)
	if code != http.StatusOK || !resp10.WakeAllowed || resp10.WakeCount != 8 {
		t.Fatalf("expected job 10 to claim freed slot 8, got %d %+v", code, resp10)
	}

	// Human followup resets bg_wake_jobs_json = '[]' and auto_hop_count = 0.
	code, raw = doHubTestJSON(t, http.MethodPost, ts.URL+"/api/tasks/"+taskID+"/followup", protocol.FollowupTaskRequest{
		Message: "Human stepping in",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("human followup = %d: %s", code, string(raw))
	}
	// Replaying a pre-reset job (bg_job_1) that first hits a transient busd 503 MUST rollback its claimed slot
	// so the retry still recognizes busd deduplication and leaves all 8 fresh wakeup slots intact!
	fb.failNextSay.Store(true)
	code, _ = doHubTestJSON(t, http.MethodPost, ts.URL+"/api/runner/bg/complete", protocol.RunnerBgCompleteRequest{
		TaskID: taskID, AttemptID: attemptID, JobID: "bg_job_1", State: protocol.BgJobExited, Summary: "stale replay transient 503",
	}, runnerHdrs)
	if code != http.StatusBadGateway {
		t.Fatalf("expected 502 on injected busd 503 failure, got %d", code)
	}
	code, raw = doHubTestJSON(t, http.MethodPost, ts.URL+"/api/runner/bg/complete", protocol.RunnerBgCompleteRequest{
		TaskID: taskID, AttemptID: attemptID, JobID: "bg_job_1", State: protocol.BgJobExited, Summary: "stale replay retry after 503",
	}, runnerHdrs)
	var staleReplay protocol.RunnerBgCompleteResponse
	_ = json.Unmarshal(raw, &staleReplay)
	if code != http.StatusOK || !staleReplay.Deduplicated || staleReplay.WakeCount != 0 {
		t.Fatalf("expected deduplicated post-reset replay after 503 retry with released slot (wakeCount=0), got %d %+v", code, staleReplay)
	}
	for i := 1; i <= 8; i++ {
		code, raw = doHubTestJSON(t, http.MethodPost, ts.URL+"/api/runner/bg/complete", protocol.RunnerBgCompleteRequest{
			TaskID: taskID, AttemptID: attemptID, JobID: fmt.Sprintf("bg_job_post_%d", i), State: protocol.BgJobExited, Summary: "fresh after reset",
		}, runnerHdrs)
		var freshResp protocol.RunnerBgCompleteResponse
		_ = json.Unmarshal(raw, &freshResp)
		if code != http.StatusOK || !freshResp.WakeAllowed || freshResp.CircuitTripped || freshResp.WakeCount != i {
			t.Fatalf("expected fresh post-reset job #%d to wake cleanly (wakeCount=%d), got %d %+v", i, i, code, freshResp)
		}
	}
	code, raw = doHubTestJSON(t, http.MethodPost, ts.URL+"/api/runner/bg/complete", protocol.RunnerBgCompleteRequest{
		TaskID: taskID, AttemptID: attemptID, JobID: "bg_job_post_9", State: protocol.BgJobExited, Summary: "9th after reset",
	}, runnerHdrs)
	var respPost9 protocol.RunnerBgCompleteResponse
	_ = json.Unmarshal(raw, &respPost9)
	if code != http.StatusOK || respPost9.WakeAllowed || !respPost9.CircuitTripped || respPost9.WakeCount != 9 {
		t.Fatalf("expected 9th post-reset job to trip circuit breaker, got %d %+v", code, respPost9)
	}

	// Cancelled/archived task returns 409 ERR_TASK_ARCHIVED so Runner bus_spool drops it cleanly.
	_, err = st.CancelTaskActiveAttempt(ctx, taskID, "human", "done", true)
	if err != nil {
		t.Fatal(err)
	}
	code, raw = doHubTestJSON(t, http.MethodPost, ts.URL+"/api/runner/bg/complete", protocol.RunnerBgCompleteRequest{
		TaskID: taskID, AttemptID: attemptID, JobID: "bg_job_12", State: protocol.BgJobExited, Summary: "late after cancel",
	}, runnerHdrs)
	if code != http.StatusConflict || !strings.Contains(string(raw), "ERR_TASK_ARCHIVED") {
		t.Fatalf("expected 409 ERR_TASK_ARCHIVED for cancelled task, got %d: %s", code, string(raw))
	}
}

func TestHubBgCancelOnIdleTaskArchiveDeleteAndHeartbeatReconcile(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fb := newFakeBgBusd(t)
	_, st, ts, runnerToken := setupBgTestHubL1(t, fb.srv.URL)

	// Dial runner WS capturing bg.cancel_task and hub.heartbeat_ack frames.
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws/runner"
	hdr := http.Header{}
	hdr.Set("X-Orbit-Machine-Id", "hub-node")
	hdr.Set("Authorization", "Bearer "+runnerToken)
	conn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{HTTPHeader: hdr})
	if err != nil {
		t.Fatalf("dial runner ws: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close(websocket.StatusNormalClosure, "done") })
	sendRunnerJSON(t, ctx, conn, protocol.RunnerHelloFrame{
		Type:             protocol.RunnerMsgHello,
		ProtocolVersion:  1,
		MachineID:        "hub-node",
		RunnerInstanceID: "run_bg_ws_1",
		RunnerVersion:    "0.3.22-test",
		Adapters:         []protocol.Adapter{protocol.AdapterAgy},
		Capabilities:     []string{protocol.RunnerCapLeaseV2},
	})
	if _, _, err := conn.Read(ctx); err != nil {
		t.Fatalf("read hub.welcome: %v", err)
	}

	bgCancels := make(chan protocol.BgCancelTaskFrame, 32)
	hbAcks := make(chan protocol.HubHeartbeatAckFrame, 32)
	go func() {
		for {
			_, data, rErr := conn.Read(ctx)
			if rErr != nil {
				return
			}
			var h protocol.RunnerFrameHeader
			if json.Unmarshal(data, &h) != nil {
				continue
			}
			switch h.Type {
			case protocol.RunnerMsgBgCancelTask:
				var f protocol.BgCancelTaskFrame
				if json.Unmarshal(data, &f) == nil {
					bgCancels <- f
				}
			case protocol.RunnerMsgHeartbeatAck:
				var f protocol.HubHeartbeatAckFrame
				if json.Unmarshal(data, &f) == nil {
					hbAcks <- f
				}
			}
		}
	}()

	waitBgCancel := func(wantTaskID string) {
		t.Helper()
		deadline := time.After(4 * time.Second)
		for {
			select {
			case f := <-bgCancels:
				if f.TaskID == wantTaskID {
					return
				}
			case <-deadline:
				t.Fatalf("timed out waiting for bg.cancel_task for %s", wantTaskID)
			}
		}
	}

	makeIdleTask := func(title string) string {
		t.Helper()
		cr, cErr := st.CreateTask(ctx, store.CreateTaskParams{
			ProjectID:     "demo-app",
			Title:         title,
			Goal:          title,
			MachineID:     "hub-node",
			Adapter:       protocol.AdapterAgy,
			CreatedBy:     protocol.TaskCreatedByHuman,
			ActorKind:     protocol.ActorHuman,
			CreateAttempt: false,
		})
		if cErr != nil {
			t.Fatal(cErr)
		}
		return cr.Task.TaskID
	}

	aliveID := makeIdleTask("alive")
	cancelID := makeIdleTask("to-cancel")
	archiveID := makeIdleTask("to-archive")
	deleteID := makeIdleTask("to-delete")

	// 1. Cancel an idle non-_pa task -> 200 OK, state='cancelled', EventTaskCancelled, AND bg.cancel_task pushed!
	code, raw := doHubTestJSON(t, http.MethodPost, ts.URL+"/api/tasks/"+cancelID+"/cancel", protocol.CancelTaskRequest{Reason: "stop bg"}, nil)
	if code != http.StatusOK {
		t.Fatalf("cancel idle task = %d: %s", code, string(raw))
	}
	cancelledTask, err := st.GetTask(ctx, cancelID)
	if err != nil || cancelledTask.State != protocol.TaskStateCancelled {
		t.Fatalf("expected idle task state=cancelled, got %+v err=%v", cancelledTask, err)
	}
	var cancelEvCount int
	_ = st.ReadDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM events WHERE task_id = ? AND kind = ?`, cancelID, string(protocol.EventTaskCancelled)).Scan(&cancelEvCount)
	if cancelEvCount != 1 {
		t.Fatalf("expected 1 EventTaskCancelled for idle cancel, got %d", cancelEvCount)
	}
	waitBgCancel(cancelID)

	// 2. Archive task -> bg.cancel_task pushed!
	code, raw = doHubTestJSON(t, http.MethodPost, ts.URL+"/api/tasks/"+archiveID+"/archive", protocol.ArchiveTaskRequest{}, nil)
	if code != http.StatusOK {
		t.Fatalf("archive task = %d: %s", code, string(raw))
	}
	waitBgCancel(archiveID)

	// 3. Delete task -> bg.cancel_task pushed!
	code, raw = doHubTestJSON(t, http.MethodDelete, ts.URL+"/api/tasks/"+deleteID, nil, nil)
	if code != http.StatusOK {
		t.Fatalf("delete task = %d: %s", code, string(raw))
	}
	waitBgCancel(deleteID)

	// 4. Heartbeat reconciliation: activeBgTaskIds -> abortBgTaskIds excludes aliveID and includes cancelled/archived/deleted!
	sendRunnerJSON(t, ctx, conn, protocol.RunnerHeartbeatFrame{
		Type:             protocol.RunnerMsgHeartbeat,
		HeartbeatSeq:     7,
		MachineID:        "hub-node",
		RunnerInstanceID: "run_bg_ws_1",
		ActiveBgTaskIDs:  []string{aliveID, cancelID, archiveID, deleteID},
	})
	select {
	case ack := <-hbAcks:
		want := []string{cancelID, archiveID, deleteID}
		if !slices.Equal(ack.AbortBgTaskIDs, want) {
			t.Fatalf("expected abortBgTaskIds=%v, got %v", want, ack.AbortBgTaskIDs)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("timed out waiting for hub.heartbeat_ack with abortBgTaskIds")
	}
}
