package hub_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

func TestParentSiblingQueueControlsAndBusMirrorSync(t *testing.T) {
	t.Parallel()
	env := setupMultiProjectBus(t)

	// Create Parent P (running) + Child C1 (running) + Sibling C2 (running)
	code, raw := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title: "Parent Coordinator",
		Goal:  "Coordinate children",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create parent = %d: %s", code, string(raw))
	}
	var parent protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &parent)
	dfP := env.waitDispatchForTask(t, parent.Task.TaskID, 5*time.Second)

	code, raw = env.doRunnerDelegate(t, "spawn", map[string]any{
		"parentTaskId":    parent.Task.TaskID,
		"parentAttemptId": dfP.AttemptID,
		"title":           "Child Worker 1",
		"goal":            "Run task 1",
		"role":            "backend",
	})
	if code != http.StatusCreated {
		t.Fatalf("spawn C1 = %d: %s", code, string(raw))
	}
	var c1 protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &c1)
	dfC1 := env.waitDispatchForTask(t, c1.Task.TaskID, 5*time.Second)

	code, raw = env.doRunnerDelegate(t, "spawn", map[string]any{
		"parentTaskId":    parent.Task.TaskID,
		"parentAttemptId": dfP.AttemptID,
		"title":           "Child Worker 2",
		"goal":            "Run task 2",
		"role":            "reviewer",
	})
	if code != http.StatusCreated {
		t.Fatalf("spawn C2 = %d: %s", code, string(raw))
	}
	var c2 protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &c2)
	dfC2 := env.waitDispatchForTask(t, c2.Task.TaskID, 5*time.Second)

	// 1. Human queues H1 on running C1
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+c1.Task.TaskID+"/followup", protocol.FollowupTaskRequest{
		Message: "Human instruction H1",
		Mode:    protocol.FollowupModeQueue,
	}, nil)
	if code != http.StatusAccepted {
		t.Fatalf("human queue H1 = %d: %s", code, string(raw))
	}
	var fH1 protocol.FollowupTaskResponse
	_ = json.Unmarshal(raw, &fH1)
	if fH1.PendingInputID == "" {
		t.Fatalf("expected non-empty pendingInputId for H1, got: %s", string(raw))
	}

	// 2. Parent queues P1 on running C1
	code, raw = env.doRunnerDelegate(t, "send", map[string]any{
		"parentTaskId":    parent.Task.TaskID,
		"parentAttemptId": dfP.AttemptID,
		"childTaskId":     c1.Task.TaskID,
		"message":         "Parent instruction P1",
		"mode":            "queue",
	})
	if code != http.StatusAccepted {
		t.Fatalf("parent queue P1 = %d: %s", code, string(raw))
	}
	var fP1 protocol.FollowupTaskResponse
	_ = json.Unmarshal(raw, &fP1)
	if fP1.PendingInputID == "" {
		t.Fatalf("expected non-empty pendingInputId for P1, got: %s", string(raw))
	}

	// 3. Sibling C2 queues S1 on running C1
	code, raw = env.doRunnerDelegate(t, "send", map[string]any{
		"parentTaskId":    c2.Task.TaskID,
		"parentAttemptId": dfC2.AttemptID,
		"childTaskId":     c1.Task.TaskID,
		"message":         "Sibling instruction S1",
		"mode":            "queue",
	})
	if code != http.StatusAccepted {
		t.Fatalf("sibling queue S1 = %d: %s", code, string(raw))
	}
	var fS1 protocol.FollowupTaskResponse
	_ = json.Unmarshal(raw, &fS1)
	if fS1.PendingInputID == "" {
		t.Fatalf("expected non-empty pendingInputId for S1, got: %s", string(raw))
	}

	// 4. Parent list_queue sees all 3; Sibling C2 list_queue sees ONLY S1!
	code, raw = env.doRunnerDelegate(t, "send", map[string]any{
		"parentTaskId":    parent.Task.TaskID,
		"parentAttemptId": dfP.AttemptID,
		"childTaskId":     c1.Task.TaskID,
		"action":          "list_queue",
	})
	if code != http.StatusOK {
		t.Fatalf("parent list_queue = %d: %s", code, string(raw))
	}
	var listResp struct {
		Items []protocol.PendingInput `json:"items"`
	}
	_ = json.Unmarshal(raw, &listResp)
	if len(listResp.Items) != 3 {
		t.Fatalf("expected parent list_queue=3, got %d: %s", len(listResp.Items), string(raw))
	}

	code, raw = env.doRunnerDelegate(t, "send", map[string]any{
		"parentTaskId":    c2.Task.TaskID,
		"parentAttemptId": dfC2.AttemptID,
		"childTaskId":     c1.Task.TaskID,
		"action":          "list_queue",
	})
	if code != http.StatusOK {
		t.Fatalf("sibling list_queue = %d: %s", code, string(raw))
	}
	listResp.Items = nil
	_ = json.Unmarshal(raw, &listResp)
	if len(listResp.Items) != 1 || listResp.Items[0].InputID != fS1.PendingInputID {
		t.Fatalf("expected sibling list_queue to return only S1, got: %s", string(raw))
	}

	// 5. Human input protection: Parent & Sibling MUST get 403 withdrawing or replacing H1!
	for _, act := range []map[string]any{
		{"parentTaskId": parent.Task.TaskID, "parentAttemptId": dfP.AttemptID, "childTaskId": c1.Task.TaskID, "action": "withdraw", "inputId": fH1.PendingInputID},
		{"parentTaskId": parent.Task.TaskID, "parentAttemptId": dfP.AttemptID, "childTaskId": c1.Task.TaskID, "action": "replace", "inputId": fH1.PendingInputID, "message": "hijack"},
		{"parentTaskId": c2.Task.TaskID, "parentAttemptId": dfC2.AttemptID, "childTaskId": c1.Task.TaskID, "action": "withdraw", "inputId": fP1.PendingInputID},
		{"parentTaskId": c2.Task.TaskID, "parentAttemptId": dfC2.AttemptID, "childTaskId": c1.Task.TaskID, "action": "replace", "inputId": fP1.PendingInputID, "message": "hijack"},
	} {
		code, raw = env.doRunnerDelegate(t, "send", act)
		if code != http.StatusForbidden {
			t.Fatalf("expected 403 for unauthorized queue op %+v, got %d: %s", act, code, string(raw))
		}
	}

	// 6. Sibling replaces S1 -> Store & busd mirror updated immediately; Parent replaces P1; Sibling withdraws S1 -> busd mirror acked!
	code, raw = env.doRunnerDelegate(t, "send", map[string]any{
		"parentTaskId":    c2.Task.TaskID,
		"parentAttemptId": dfC2.AttemptID,
		"childTaskId":     c1.Task.TaskID,
		"action":          "replace",
		"inputId":         fS1.PendingInputID,
		"message":         "Sibling instruction S1-UPDATED",
	})
	if code != http.StatusOK {
		t.Fatalf("sibling replace S1 = %d: %s", code, string(raw))
	}

	code, raw = env.doRunnerDelegate(t, "send", map[string]any{
		"parentTaskId":    parent.Task.TaskID,
		"parentAttemptId": dfP.AttemptID,
		"childTaskId":     c1.Task.TaskID,
		"action":          "replace",
		"inputId":         fP1.PendingInputID,
		"message":         "Parent instruction P1-UPDATED",
	})
	if code != http.StatusOK {
		t.Fatalf("parent replace P1 = %d: %s", code, string(raw))
	}

	code, raw = env.doRunnerDelegate(t, "send", map[string]any{
		"parentTaskId":    c2.Task.TaskID,
		"parentAttemptId": dfC2.AttemptID,
		"childTaskId":     c1.Task.TaskID,
		"action":          "withdraw",
		"inputId":         fS1.PendingInputID,
	})
	if code != http.StatusOK {
		t.Fatalf("sibling withdraw S1 = %d: %s", code, string(raw))
	}

	// C1 reads its bus mailbox: MUST see H1 and P1-UPDATED, MUST NOT see withdrawn S1 or stale P1!
	code, raw = env.doRunnerDelegate(t, "bus-read", map[string]any{
		"callerTaskId":    c1.Task.TaskID,
		"callerAttemptId": dfC1.AttemptID,
	})
	if code != http.StatusOK {
		t.Fatalf("C1 bus-read = %d: %s", code, string(raw))
	}
	bodyStr := string(raw)
	if !strings.Contains(bodyStr, "Human instruction H1") || !strings.Contains(bodyStr, "Parent instruction P1-UPDATED") {
		t.Fatalf("expected H1 and P1-UPDATED in C1 bus-read, got: %s", bodyStr)
	}
	if strings.Contains(bodyStr, "Sibling instruction S1") || strings.Contains(bodyStr, `"Parent instruction P1"`) {
		t.Fatalf("withdrawn/replaced mirrors must not linger in C1 bus-read, got: %s", bodyStr)
	}
}
