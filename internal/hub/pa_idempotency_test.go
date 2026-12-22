package hub_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"testing"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

func TestPAWriteIdempotencyInvalidThreadAndResetConcurrency(t *testing.T) {
	t.Parallel()
	_, st, ts, _ := setupSecuredHub(t, "")
	ctx := context.Background()

	// 1. Non-existent paThreadId with write action -> 404 BEFORE any side effect (ZERO tasks created)!
	resp, raw := doHubJSON(t, ts, http.MethodPost, "/api/pa/chat", protocol.PAChatRequest{
		ThreadID: "pat_does_not_exist",
		Message:  "create task on bad thread",
		Action: &protocol.PAChatActionRequest{
			Action: "create_task", ProjectID: "demo-app", Goal: "should not exist", IdempotencyKey: "k-bad-thread",
		},
	}, nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 for invalid paThreadId, got %d: %s", resp.StatusCode, string(raw))
	}
	var taskCount int
	_ = st.ReadDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM tasks`).Scan(&taskCount)
	if taskCount != 0 {
		t.Fatalf("invalid paThreadId leaked side effect: created %d tasks", taskCount)
	}

	// Create valid PA thread
	respTh, rawTh := doHubJSON(t, ts, http.MethodPost, "/api/pa/threads", protocol.CreatePAThreadRequest{Title: "Main PA"}, nil)
	if respTh.StatusCode != http.StatusCreated {
		t.Fatalf("create thread failed: %s", string(rawTh))
	}
	var th struct {
		Thread protocol.PAThread `json:"thread"`
	}
	_ = json.Unmarshal(rawTh, &th)

	// 2. Write action without idempotencyKey -> 400!
	resp, raw = doHubJSON(t, ts, http.MethodPost, "/api/pa/chat", protocol.PAChatRequest{
		ThreadID: th.Thread.PAThreadID,
		Message:  "missing idem key",
		Action: &protocol.PAChatActionRequest{
			Action: "create_task", ProjectID: "demo-app", Goal: "missing key",
		},
	}, nil)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 without idempotencyKey, got %d: %s", resp.StatusCode, string(raw))
	}

	// 3. First write action with idempotencyKey succeeds -> creates 1 task.
	resp, raw = doHubJSON(t, ts, http.MethodPost, "/api/pa/chat", protocol.PAChatRequest{
		ThreadID: th.Thread.PAThreadID,
		Message:  "create once",
		Action: &protocol.PAChatActionRequest{
			Action: "create_task", ProjectID: "demo-app", Goal: "idempotent task", IdempotencyKey: "pa-idem-1",
		},
	}, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("first create_task failed (%d): %s", resp.StatusCode, string(raw))
	}

	// 4. Replay with same idempotencyKey + same action -> succeeds WITHOUT creating a duplicate task!
	resp, raw = doHubJSON(t, ts, http.MethodPost, "/api/pa/chat", protocol.PAChatRequest{
		ThreadID: th.Thread.PAThreadID,
		Message:  "create replay",
		Action: &protocol.PAChatActionRequest{
			Action: "create_task", ProjectID: "demo-app", Goal: "idempotent task", IdempotencyKey: "pa-idem-1",
		},
	}, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("replay create_task failed (%d): %s", resp.StatusCode, string(raw))
	}
	_ = st.ReadDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM tasks`).Scan(&taskCount)
	if taskCount != 1 {
		t.Fatalf("idempotency replay created duplicate task: count=%d", taskCount)
	}

	// 5. Conflicting action reusing same idempotencyKey -> 409 Conflict!
	resp, raw = doHubJSON(t, ts, http.MethodPost, "/api/pa/chat", protocol.PAChatRequest{
		ThreadID: th.Thread.PAThreadID,
		Message:  "conflict action",
		Action: &protocol.PAChatActionRequest{
			Action: "cancel_task", TaskID: "tsk_fake", IdempotencyKey: "pa-idem-1",
		},
	}, nil)
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 on conflicting idempotencyKey action, got %d: %s", resp.StatusCode, string(raw))
	}

	// 6. Concurrent reset-session calls do not race!
	var wg sync.WaitGroup
	errCh := make(chan error, 4)
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req, err := http.NewRequest(http.MethodPost, ts.URL+"/api/pa/reset-session", nil)
			if err != nil {
				errCh <- err
				return
			}
			req.Header.Set("X-Orbit-Request", "1")
			req.Header.Set("Content-Type", "application/json")
			r, err := http.DefaultClient.Do(req)
			if err != nil {
				errCh <- err
				return
			}
			r.Body.Close()
			if r.StatusCode != http.StatusOK && r.StatusCode != http.StatusCreated {
				errCh <- fmt.Errorf("reset-session failed: %d", r.StatusCode)
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Error(err)
	}
}
