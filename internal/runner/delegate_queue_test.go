package runner_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	acp "github.com/coder/acp-go-sdk"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/runner"
)

func TestRunner_PlanModeAllowsSendListQueueOnly(t *testing.T) {
	t.Parallel()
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

	fakeOrbitBin := filepath.Join(tmp, "h8o")
	if err := os.WriteFile(fakeOrbitBin, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	r, err := runner.New(ctx, runner.Config{
		MachineID:    "hub-node",
		HubHTTPURL:   hubSrv.URL,
		DataDir:      tmp,
		SocketPath:   sockPath,
		OrbitBinPath: fakeOrbitBin,
		Driver:       drv,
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

func TestRunner_SendWithdrawReplaceNoAutoRetry(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tmp := t.TempDir()

	var withdrawHits atomic.Int32
	var replaceHits atomic.Int32
	hubSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/runner/delegate/send" {
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			switch body["action"] {
			case "withdraw":
				withdrawHits.Add(1)
			case "replace":
				replaceHits.Add(1)
			}
		}
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte(`{"error":"transient 502"}`))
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

	sockDir, err := os.MkdirTemp("", "h8or2send*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })

	fakeOrbitBin := filepath.Join(tmp, "h8o")
	if err := os.WriteFile(fakeOrbitBin, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	r, err := runner.New(ctx, runner.Config{
		MachineID:    "aux-node",
		HubHTTPURL:   hubSrv.URL,
		BearerToken:  "runner-tok-r2",
		DataDir:      tmp,
		OutboxDBPath: filepath.Join(tmp, "runner-outbox.sqlite"),
		SocketPath:   filepath.Join(sockDir, "r.sock"),
		OrbitBinPath: fakeOrbitBin,
		Driver:       drv,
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
		AttemptID:   "att_r2_send",
		TaskID:      "tsk_r2_parent",
		ProjectID:   "demo-app",
		LeaseToken:  "lease_r2",
		Adapter:     protocol.AdapterAgy,
		WBSessionID: "ses_r2",
		Prompt:      "hold active",
	})
	select {
	case <-promptStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for prompt")
	}

	tok := r.DelegateTokenForSession("ses_r2")
	if tok == "" {
		t.Fatal("missing delegate token")
	}

	stW, _, _ := r.HandleLocalDelegate(ctx, "send", tok, []byte(`{"childTaskId":"tsk_c1","action":"withdraw","inputId":"inp_1"}`))
	if stW != http.StatusServiceUnavailable && stW != http.StatusBadGateway {
		t.Fatalf("expected 502/503 on withdraw, got %d", stW)
	}
	stR, _, _ := r.HandleLocalDelegate(ctx, "send", tok, []byte(`{"childTaskId":"tsk_c1","action":"replace","inputId":"inp_1","message":"edited"}`))
	if stR != http.StatusServiceUnavailable && stR != http.StatusBadGateway {
		t.Fatalf("expected 502/503 on replace, got %d", stR)
	}

	if withdrawHits.Load() != 1 || replaceHits.Load() != 1 {
		t.Fatalf("expected strictly 1 attempt (no blind auto-retry) for withdraw/replace, got withdraw=%d replace=%d",
			withdrawHits.Load(), replaceHits.Load())
	}
}
