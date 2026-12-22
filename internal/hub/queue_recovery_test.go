package hub_test

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

func TestBlockedQueueRouteAppearsInHebi8Inbox(t *testing.T) {
	t.Parallel()
	env := setupInboxCursor(t)
	col := newDispatchCollector(env.busHubTestEnv)
	ctx := t.Context()
	code, raw := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title:   "Queue Blocked Task",
		Goal:    "Run turn 1",
		Adapter: protocol.AdapterAgy,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create task = %d: %s", code, string(raw))
	}
	var qTask protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &qTask)
	dfQ1 := col.waitTask(t, qTask.Task.TaskID, 5*time.Second)
	sendAttemptRunningOnly(t, env.busHubTestEnv, dfQ1, 1)

	// Queue followup and poison its route_json to an unknown machine so consumeAndDispatchNextPendingInput blocks.
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+qTask.Task.TaskID+"/followup", protocol.FollowupTaskRequest{
		Message: "Followup on missing machine",
		Mode:    protocol.FollowupModeQueue,
	}, nil)
	if code != http.StatusAccepted {
		t.Fatalf("queue followup = %d: %s", code, string(raw))
	}
	var qResp protocol.FollowupTaskResponse
	_ = json.Unmarshal(raw, &qResp)
	if _, err := env.st.WriteDB().ExecContext(ctx, `
		UPDATE task_pending_inputs SET route_json = '{"machineId":"ghost-machine-missing"}' WHERE input_id = ?
	`, qResp.PendingInputID); err != nil {
		t.Fatalf("poison pending input route: %v", err)
	}

	// Finish turn 1 -> auto queue drain hits route error -> RecordPendingQueueBlocked + busd hebi8:inbox mirror!
	finishRunningAttemptWithReply(t, env.busHubTestEnv, dfQ1, 2, "Turn 1 done", protocol.AttemptSucceeded)

	waitForCondition(t, 5*time.Second, "queue blocked event mirrored to busd hebi8:inbox", func() bool {
		c, r := env.doAPI(t, http.MethodPost, "/api/v1/bus/news", map[string]any{
			"mailbox_id": env.mailbox,
			"topic_id":   "hebi8:inbox",
			"limit":      50,
			"peek":       true,
		}, nil)
		if c != http.StatusOK {
			return false
		}
		var nr struct {
			Items []struct {
				Payload map[string]any `json:"payload"`
			} `json:"items"`
		}
		if json.Unmarshal(r, &nr) != nil {
			return false
		}
		for _, it := range nr.Items {
			if it.Payload["task_id"] == qTask.Task.TaskID && it.Payload["event_kind"] == string(protocol.EventQueueUpdated) {
				return true
			}
		}
		return false
	})
}
