package runner_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	acp "github.com/coder/acp-go-sdk"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/runner"
)

func TestRunner_Wave1BusSpoolOfflineReplay4xxDropAndHubUnreachable503(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()

	var hubDown atomic.Bool
	hubDown.Store(true)

	type recordedCall struct {
		Path        string
		SpoolReplay string
		Body        map[string]any
	}
	var mu sync.Mutex
	var calls []recordedCall
	var busReadAttempts atomic.Int32

	hubSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/runner/delegate/bus-read" {
			busReadAttempts.Add(1)
		}
		if hubDown.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":"hub restarting"}`))
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		calls = append(calls, recordedCall{
			Path:        r.URL.Path,
			SpoolReplay: r.Header.Get("X-Orbit-Spool-Replay"),
			Body:        body,
		})
		mu.Unlock()

		// Simulate deterministic 404 for deleted target task and 409 for archived target task.
		if r.URL.Path == "/api/runner/delegate/bus-say" {
			switch body["to"] {
			case "tsk_deleted":
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"error":"target task not found"}`))
				return
			case "tsk_archived":
				w.WriteHeader(http.StatusConflict)
				_, _ = w.Write([]byte(`{"error":"target task is archived"}`))
				return
			}
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "path": r.URL.Path})
	}))
	defer hubSrv.Close()

	fakeOrbitBin := filepath.Join(tmp, "h8o")
	if err := os.WriteFile(fakeOrbitBin, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	promptStarted := make(chan struct{})
	releasePrompt := make(chan struct{})
	drv := NewFakeAcpDriver()
	drv.OnPrompt = func(pctx context.Context, d *FakeAcpDriver, sid acp.SessionId, promptText string) (acp.PromptResponse, error) {
		close(promptStarted)
		<-releasePrompt
		return acp.PromptResponse{StopReason: acp.StopReasonEndTurn}, nil
	}

	sockDir, err := os.MkdirTemp("", "h8ospool*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sockPath := filepath.Join(sockDir, "r.sock")
	outboxPath := filepath.Join(tmp, "runner-outbox.sqlite")

	r, err := runner.New(ctx, runner.Config{
		MachineID:             "aux-node",
		HubHTTPURL:            hubSrv.URL,
		BearerToken:           "runner-tok-spool",
		DataDir:               tmp,
		OutboxDBPath:          outboxPath,
		SocketPath:            sockPath,
		OrbitBinPath:          fakeOrbitBin,
		DeliveryRetryInterval: 10 * time.Second,
		Driver:                drv,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() {
		close(releasePrompt)
		_ = r.Close(context.Background())
	}()

	r.HandleDispatch(protocol.AttemptDispatchFrame{
		AttemptID:   "att_sp_1",
		TaskID:      "tsk_sp_1",
		ProjectID:   "demo-app",
		LeaseToken:  "lease_sp_1",
		Adapter:     protocol.AdapterAgy,
		WBSessionID: "ses_sp_1",
		Prompt:      "work while hub disconnects",
	})
	select {
	case <-promptStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for prompt to start")
	}

	tok := r.DelegateTokenForSession("ses_sp_1")
	unixClient := &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "unix", sockPath)
			},
		},
	}
	postSock := func(action, body string) (int, map[string]any) {
		t.Helper()
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, "http://orbit-runner/delegate/"+action, bytes.NewReader([]byte(body)))
		req.Header.Set("X-Orbit-Delegate-Token", tok)
		resp, err := unixClient.Do(req)
		if err != nil {
			t.Fatalf("POST /delegate/%s failed: %v", action, err)
		}
		defer resp.Body.Close()
		var parsed map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&parsed)
		return resp.StatusCode, parsed
	}

	// 1. Category A: bus-say(to="user") while Hub is down -> falls back to local outbox with deterministic evt_bussay_* ID.
	st, respUser1 := postSock("bus-say", `{"to":"user","body":"Progress while offline","idempotency_key":"k-user-1"}`)
	if st != http.StatusOK || respUser1["queued_local_outbox"] != true {
		t.Fatalf("expected 200 queued_local_outbox for bus-say(user), got %d %+v", st, respUser1)
	}
	evID1, _ := respUser1["event_id"].(string)
	if !strings.HasPrefix(evID1, "evt_bussay_") {
		t.Fatalf("expected deterministic evt_bussay_* event_id, got %q", evID1)
	}
	// Repeating with same idempotency_key must be idempotent (no UNIQUE violation).
	st, respUser2 := postSock("bus-say", `{"to":"user","body":"Progress while offline","idempotency_key":"k-user-1"}`)
	if st != http.StatusOK || respUser2["event_id"] != evID1 {
		t.Fatalf("expected idempotent retry for bus-say(user), got %d %+v", st, respUser2)
	}

	// Verify outbox persisted the acp.message_batch with source="bus_say".
	ob, err := runner.OpenLocalOutbox(ctx, outboxPath)
	if err != nil {
		t.Fatalf("reopen outbox: %v", err)
	}
	defer ob.Close()
	_, unacked, err := ob.ReadUnacked(ctx, "att_sp_1", 0, 50)
	if err != nil {
		t.Fatalf("ReadUnacked: %v", err)
	}
	foundBusSayEvent := false
	for _, it := range unacked {
		if it.EventID == evID1 && it.FrameType == protocol.OutboxFrameEvents {
			inner, _ := it.Payload["payload"].(map[string]any)
			if it.Payload["kind"] == string(protocol.EventACPMessageBatch) && inner["source"] == "bus_say" {
				foundBusSayEvent = true
			}
		}
	}
	if !foundBusSayEvent {
		t.Fatalf("expected evt_bussay_* acp.message_batch in local outbox, got items: %+v", unacked)
	}

	// 2. Category B: spoolable outbound writes persist into bus_spool with deterministic idempotency_key.
	st, sp1 := postSock("bus-say", `{"to":"tsk_deleted","body":"will 404 on replay"}`)
	if st != http.StatusOK || sp1["queued_local_spool"] != true || !strings.HasPrefix(sp1["idempotency_key"].(string), "spool:") {
		t.Fatalf("expected 200 queued_local_spool for bus-say(deleted), got %d %+v", st, sp1)
	}
	st, sp2 := postSock("bus-say", `{"to":"tsk_archived","body":"will 409 on replay"}`)
	if st != http.StatusOK || sp2["queued_local_spool"] != true {
		t.Fatalf("expected 200 queued_local_spool for bus-say(archived), got %d %+v", st, sp2)
	}
	st, sp3 := postSock("bus-say", `{"to":"tsk_peer","body":"hello after reconnect"}`)
	if st != http.StatusOK || sp3["queued_local_spool"] != true {
		t.Fatalf("expected 200 queued_local_spool for bus-say(peer), got %d %+v", st, sp3)
	}
	st, sp4 := postSock("bus-schedule", `{"action":"create","rule_kind":"once","delay_sec":30,"body":"check build"}`)
	if st != http.StatusOK || sp4["queued_local_spool"] != true || !strings.HasPrefix(sp4["idempotency_key"].(string), "spool:") {
		t.Fatalf("expected 200 queued_local_spool for bus-schedule(create), got %d %+v", st, sp4)
	}
	st, sp5 := postSock("bus-subscribe", `{"action":"post_topic","topic_id":"board:g1","title":"offline finding"}`)
	if st != http.StatusOK || sp5["queued_local_spool"] != true || !strings.HasPrefix(sp5["idempotency_key"].(string), "spool:") {
		t.Fatalf("expected 200 queued_local_spool for bus-subscribe(post_topic), got %d %+v", st, sp5)
	}

	cnt, err := ob.CountBusSpool(ctx)
	if err != nil || cnt != 5 {
		t.Fatalf("expected 5 rows in bus_spool, got %d (err=%v)", cnt, err)
	}

	// 3. Category C: global-state read (bus-read) retries 3 times (4 total calls) and returns structured 503 ERR_HUB_UNREACHABLE.
	st, readResp := postSock("bus-read", `{"limit":10}`)
	if st != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 for bus-read when Hub unreachable, got %d %+v", st, readResp)
	}
	if readResp["code"] != "ERR_HUB_UNREACHABLE" || readResp["hub_unreachable"] != true || readResp["retryable"] != true {
		t.Fatalf("expected structured ERR_HUB_UNREACHABLE payload, got %+v", readResp)
	}
	if got := busReadAttempts.Load(); got != 4 {
		t.Fatalf("expected 1 initial + 3 backoff retries (=4) for bus-read, got %d", got)
	}

	// 4. Bring Hub back online and drain bus_spool:
	//    - 404 (tsk_deleted) and 409 (tsk_archived) MUST be dropped without blocking FIFO!
	//    - Remaining 3 writes MUST arrive in exact FIFO order with X-Orbit-Spool-Replay: 1 and deterministic keys.
	hubDown.Store(false)
	if err := r.DrainBusSpoolOnce(ctx); err != nil {
		t.Fatalf("DrainBusSpoolOnce failed: %v", err)
	}
	cntAfter, err := ob.CountBusSpool(ctx)
	if err != nil || cntAfter != 0 {
		t.Fatalf("expected empty bus_spool after drain, got %d (err=%v)", cntAfter, err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(calls) != 5 {
		t.Fatalf("expected 5 replayed calls on Hub, got %d: %+v", len(calls), calls)
	}
	for i, c := range calls {
		if c.SpoolReplay != "1" {
			t.Fatalf("call[%d] missing X-Orbit-Spool-Replay: 1 header", i)
		}
	}
	if calls[0].Body["to"] != "tsk_deleted" || calls[1].Body["to"] != "tsk_archived" || calls[2].Body["to"] != "tsk_peer" {
		t.Fatalf("unexpected FIFO order for bus-say replays: %+v", calls[:3])
	}
	if calls[2].Body["idempotency_key"] != sp3["idempotency_key"] {
		t.Fatalf("expected bus-say replay to preserve idempotency_key %v, got %v", sp3["idempotency_key"], calls[2].Body["idempotency_key"])
	}
	if calls[3].Path != "/api/runner/delegate/bus-schedule" || calls[3].Body["idempotency_key"] != sp4["idempotency_key"] {
		t.Fatalf("unexpected bus-schedule replay: %+v", calls[3])
	}
	if calls[4].Path != "/api/runner/delegate/bus-subscribe" || calls[4].Body["dedup_key"] != sp5["idempotency_key"] {
		t.Fatalf("unexpected bus-subscribe replay: %+v", calls[4])
	}
}

func TestRunner_Wave1PlanModeAllowsSendListQueueOnly(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()

	hubSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
	}))
	defer hubSrv.Close()

	promptStarted := make(chan struct{})
	releasePrompt := make(chan struct{})
	drv := NewFakeAcpDriver()
	drv.OnPrompt = func(pctx context.Context, d *FakeAcpDriver, sid acp.SessionId, promptText string) (acp.PromptResponse, error) {
		close(promptStarted)
		<-releasePrompt
		return acp.PromptResponse{StopReason: acp.StopReasonEndTurn}, nil
	}

	sockDir, err := os.MkdirTemp("", "h8oplan*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sockPath := filepath.Join(sockDir, "r.sock")

	r, err := runner.New(ctx, runner.Config{
		MachineID:  "hub-node",
		HubHTTPURL: hubSrv.URL,
		DataDir:    tmp,
		SocketPath: sockPath,
		Driver:     drv,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() {
		close(releasePrompt)
		_ = r.Close(context.Background())
	}()

	r.HandleDispatch(protocol.AttemptDispatchFrame{
		AttemptID:     "att_plan_q",
		TaskID:        "tsk_plan_q",
		ProjectID:     "demo-app",
		LeaseToken:    "lease_plan_q",
		Adapter:       protocol.AdapterAgy,
		WBSessionID:   "ses_plan_q",
		DesiredConfig: map[string]string{"mode": "plan"},
		Prompt:        "inspect only",
	})
	select {
	case <-promptStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for prompt")
	}

	tok := r.DelegateTokenForSession("ses_plan_q")
	if st, _, _ := r.HandleLocalDelegate(ctx, "send", tok, []byte(`{"childTaskId":"tsk_c1","action":"list_queue"}`)); st != http.StatusOK {
		t.Fatalf("expected 200 for send(list_queue) in plan mode, got %d", st)
	}
	for _, body := range []string{
		`{"childTaskId":"tsk_c1","message":"do work"}`,
		`{"childTaskId":"tsk_c1","action":"withdraw","inputId":"inp_1"}`,
		`{"childTaskId":"tsk_c1","action":"replace","inputId":"inp_1","message":"x"}`,
	} {
		if st, _, _ := r.HandleLocalDelegate(ctx, "send", tok, []byte(body)); st != http.StatusForbidden {
			t.Fatalf("expected 403 for %s in plan mode, got %d", body, st)
		}
	}
}
