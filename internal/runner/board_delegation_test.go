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
	"sync"
	"testing"
	"time"

	acp "github.com/coder/acp-go-sdk"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/runner"
	"github.com/Hebi8/hebi8-Orbit/internal/testutil"
)

func TestRunner_LocalDelegateBoardReadPostAndPlanGuard(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tmp := testutil.TempDir(t)

	var mu sync.Mutex
	var lastPath string
	var lastBody map[string]any
	hubSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		lastPath = r.URL.Path
		lastBody = map[string]any{}
		_ = json.NewDecoder(r.Body).Decode(&lastBody)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/runner/delegate/board-post" {
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"messageId": "bm_1", "seq": 1})
			return
		}
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]any{"taskId": "tsk_parent", "messages": []any{}})
	}))
	defer hubSrv.Close()

	started := make(chan struct{}, 2)
	release := make(chan struct{})
	drv := NewFakeAcpDriver()
	drv.OnPrompt = func(pctx context.Context, d *FakeAcpDriver, sid acp.SessionId, promptText string) (acp.PromptResponse, error) {
		started <- struct{}{}
		<-release
		return acp.PromptResponse{StopReason: acp.StopReasonEndTurn}, nil
	}

	fakeH8oBin := filepath.Join(tmp, "h8o")
	if err := os.WriteFile(fakeH8oBin, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	sockPath := filepath.Join(tmp, "runner-board.sock")
	r, err := runner.New(ctx, runner.Config{
		MachineID:    "hub-node",
		HubHTTPURL:   hubSrv.URL,
		BearerToken:  "runner-tok-board",
		DataDir:      tmp,
		SocketPath:   sockPath,
		OrbitBinPath: fakeH8oBin,
		Driver:       drv,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() {
		close(release)
		_ = r.Close(context.Background())
	}()

	// Dispatch normal session + plan/read-only session concurrently.
	r.HandleDispatch(protocol.AttemptDispatchFrame{
		AttemptID:   "att_norm",
		TaskID:      "tsk_norm",
		ProjectID:   protocol.ScratchProjectID,
		LeaseToken:  "lease_norm",
		Adapter:     protocol.AdapterAgy,
		WBSessionID: "ses_norm",
		Prompt:      "normal",
	})
	r.HandleDispatch(protocol.AttemptDispatchFrame{
		AttemptID:     "att_plan",
		TaskID:        "tsk_plan",
		ProjectID:     protocol.ScratchProjectID,
		LeaseToken:    "lease_plan",
		Adapter:       protocol.AdapterAgy,
		WBSessionID:   "ses_plan",
		DesiredConfig: map[string]string{"mode": "plan"},
		Prompt:        "plan",
	})
	for i := 0; i < 2; i++ {
		select {
		case <-started:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for attempts to start")
		}
	}

	unixClient := &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "unix", sockPath)
			},
		},
	}

	postSock := func(tok, path, body string) int {
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, "http://orbit-runner"+path, bytes.NewReader([]byte(body)))
		req.Header.Set("X-Orbit-Delegate-Token", tok)
		resp, err := unixClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		return resp.StatusCode
	}

	tokNorm := r.DelegateTokenForSession("ses_norm")
	tokPlan := r.DelegateTokenForSession("ses_plan")

	// Spoofed parentTaskId must be rejected with 400.
	if st := postSock(tokNorm, "/delegate/board-read", `{"parentTaskId":"tsk_evil"}`); st != http.StatusBadRequest {
		t.Fatalf("expected 400 on spoofed parentTaskId, got %d", st)
	}
	// Normal session board-read with explicit boardTaskId -> forwarded while keeping authoritative parentTaskId/parentAttemptId.
	if st := postSock(tokNorm, "/delegate/board-read", `{"boardTaskId":"tsk_expected","limit":20}`); st != http.StatusOK {
		t.Fatalf("expected 200 for board-read with boardTaskId, got %d", st)
	}
	mu.Lock()
	if lastPath != "/api/runner/delegate/board-read" || lastBody["parentTaskId"] != "tsk_norm" || lastBody["parentAttemptId"] != "att_norm" || lastBody["boardTaskId"] != "tsk_expected" {
		t.Fatalf("unexpected forwarded board-read: path=%s body=%+v", lastPath, lastBody)
	}
	mu.Unlock()

	// Normal session board-post with explicit boardTaskId & pinned=true -> 201.
	if st := postSock(tokNorm, "/delegate/board-post", `{"boardTaskId":"tsk_expected","body":"shared update","targetMention":"@parent","pinned":true}`); st != http.StatusCreated {
		t.Fatalf("expected 201 for board-post, got %d", st)
	}
	mu.Lock()
	if lastPath != "/api/runner/delegate/board-post" || lastBody["parentTaskId"] != "tsk_norm" || lastBody["parentAttemptId"] != "att_norm" || lastBody["boardTaskId"] != "tsk_expected" || lastBody["body"] != "shared update" || lastBody["pinned"] != true {
		t.Fatalf("unexpected forwarded board-post: path=%s body=%+v", lastPath, lastBody)
	}
	mu.Unlock()

	// Plan/read-only session: board-read allowed (200), board-post forbidden (403) even with boardTaskId.
	if st := postSock(tokPlan, "/delegate/board-read", `{"boardTaskId":"tsk_plan"}`); st != http.StatusOK {
		t.Fatalf("expected plan mode board-read=200, got %d", st)
	}
	if st := postSock(tokPlan, "/delegate/board-post", `{"boardTaskId":"tsk_plan","body":"should block"}`); st != http.StatusForbidden {
		t.Fatalf("expected plan mode board-post=403, got %d", st)
	}
}
