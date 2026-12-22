package hub_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

func TestPABriefChatWatermarkAndSSHDeployGuard(t *testing.T) {
	t.Parallel()
	srv, _, ts := setupProjectHub(t, t.TempDir())

	// 1. PA direct REST attempt to deploy-node MUST be blocked with 403 post-route!
	resp, raw := doJSONReq(t, http.MethodPost, ts.URL+"/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Goal:               "Deploy directly to prod",
		RequiredCapability: "deploy-node",
	}, map[string]string{"X-Orbit-Actor-Kind": "pa"})
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for PA creating deploy-node task, got %d: %s", resp.StatusCode, string(raw))
	}

	// 2. PA chat action create_task targeting deploy-node MUST also be blocked with 403!
	resp, raw = doJSONReq(t, http.MethodPost, ts.URL+"/api/pa/chat", protocol.PAChatRequest{
		Message: "Deploy now",
		Action: &protocol.PAChatActionRequest{
			Action:             "create_task",
			ProjectID:          "demo-app",
			Goal:               "Direct deploy",
			RequiredCapability: "deploy-node",
		},
	}, nil)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for PA chat deploy-node action, got %d: %s", resp.StatusCode, string(raw))
	}

	// 3. Create a normal task via PA chat -> allowed!
	resp, raw = doJSONReq(t, http.MethodPost, ts.URL+"/api/pa/chat", protocol.PAChatRequest{
		Message: "Please spin up a normal dev task",
		Action: &protocol.PAChatActionRequest{
			Action:         "create_task",
			ProjectID:      "demo-app",
			Goal:           "Refactor handler",
			IdempotencyKey: "pa-task-1",
		},
	}, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for PA normal create_task, got %d: %s", resp.StatusCode, string(raw))
	}

	// 4. Test locked upper bound H: inject an H+1 event DURING PA chat turn processing!
	// Turn A locks H, hook creates a brand new task (producing H+1 event), Turn A commits watermark STRICTLY to H,
	// and Turn B MUST observe the H+1 event without skipping it!
	injected := false
	var hookErr error
	srv.SetPABeforeCommitHook(func(fromSeq, highSeq int64) {
		if injected {
			return
		}
		injected = true
		body, err := json.Marshal(protocol.CreateTaskRequest{
			Goal:    "Concurrent H+1 event during PA thinking",
			Adapter: protocol.AdapterManual,
		})
		if err != nil {
			hookErr = err
			return
		}
		req, err := http.NewRequest(http.MethodPost, ts.URL+"/api/projects/_scratch/tasks", bytes.NewReader(body))
		if err != nil {
			hookErr = err
			return
		}
		req.Header.Set("X-Orbit-Request", "1")
		req.Header.Set("Content-Type", "application/json")
		r, err := http.DefaultClient.Do(req)
		if err != nil {
			hookErr = err
			return
		}
		r.Body.Close()
	})
	defer srv.SetPABeforeCommitHook(nil)

	resp, raw = doJSONReq(t, http.MethodPost, ts.URL+"/api/pa/chat", protocol.PAChatRequest{
		Message: "What happened so far?",
	}, nil)
	if hookErr != nil {
		t.Fatalf("PA before-commit hook request failed: %v", hookErr)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PA turn A failed (%d): %s", resp.StatusCode, string(raw))
	}
	var turnA protocol.PAChatResponse
	_ = json.Unmarshal(raw, &turnA)
	if turnA.PAState.LastReadEventSeq != turnA.DeltaToSeq {
		t.Fatalf("expected PA watermark pinned to H=%d, got %d", turnA.DeltaToSeq, turnA.PAState.LastReadEventSeq)
	}

	// Turn B must pick up the H+1 event created while Turn A was thinking!
	resp, raw = doJSONReq(t, http.MethodPost, ts.URL+"/api/pa/chat", protocol.PAChatRequest{
		ThreadID: turnA.Thread.PAThreadID,
		Message:  "Anything new?",
	}, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PA turn B failed (%d): %s", resp.StatusCode, string(raw))
	}
	var turnB protocol.PAChatResponse
	_ = json.Unmarshal(raw, &turnB)
	if turnB.DeltaToSeq <= turnA.DeltaToSeq || turnB.DeltaEventCount == 0 {
		t.Fatalf("H+1 event was skipped! turnA.H=%d turnB=(from=%d to=%d count=%d)",
			turnA.DeltaToSeq, turnB.DeltaFromSeq, turnB.DeltaToSeq, turnB.DeltaEventCount)
	}
	if !strings.Contains(turnB.AssistantMessage.Content, "task.created") {
		t.Fatalf("expected turn B delta to report concurrent task.created event, got: %s", turnB.AssistantMessage.Content)
	}

	// 5. Stateless Brief Me
	resp, raw = doJSONReq(t, http.MethodPost, ts.URL+"/api/pa/brief", protocol.PABriefRequest{SinceHours: 24}, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("brief failed (%d): %s", resp.StatusCode, string(raw))
	}
	var brief protocol.PABriefResponse
	_ = json.Unmarshal(raw, &brief)
	if brief.SnapshotSeq == 0 || len(brief.ActiveTasks) == 0 {
		t.Fatalf("unexpected brief response: %+v", brief)
	}

	// 6. List / Get / Create PA threads
	resp, raw = doJSONReq(t, http.MethodGet, ts.URL+"/api/pa/threads/"+turnA.Thread.PAThreadID, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("get PA thread failed (%d): %s", resp.StatusCode, string(raw))
	}
	var detail protocol.PAThreadDetailResponse
	_ = json.Unmarshal(raw, &detail)
	if len(detail.Messages) < 4 {
		t.Fatalf("expected >=4 PA messages across 2 turns, got %d", len(detail.Messages))
	}
}
