package hub_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

// A human Stop can race with a buffered success or a gap between the Store
// commit and the busd update. Only work completed after resume may wake again.
func TestChildReceiptStopAndResume(t *testing.T) {
	t.Parallel()
	for _, path := range []string{"buffered success", "interrupted mailbox sync", "steer recovery"} {
		t.Run(path, func(t *testing.T) {
			env := setupBusHubEnv(t)
			ctx := t.Context()
			create := func(path string, body any) protocol.AttemptDispatchFrame {
				t.Helper()
				code, raw := env.doAPI(t, http.MethodPost, path, body, nil)
				var result protocol.CreateTaskResponse
				if code != http.StatusCreated || json.Unmarshal(raw, &result) != nil {
					t.Fatalf("create task: %d %s", code, raw)
				}
				return env.waitDispatchForTask(t, result.Task.TaskID, 5*time.Second)
			}
			parent := create("/api/projects/demo-app/tasks", protocol.CreateTaskRequest{Goal: "Coordinate"})
			base := "/api/tasks/" + parent.TaskID
			child := func(goal string) protocol.AttemptDispatchFrame {
				t.Helper()
				return create(base+"/children", protocol.CreateChildTaskRequest{Goal: goal, SettlePolicy: "immediate"})
			}
			old := child("Before stop")
			waitReceipt := func(attemptID string, silent bool) {
				t.Helper()
				waitForCondition(t, 5*time.Second, fmt.Sprintf("unread receipt %s no_wake=%t", attemptID, silent), func() bool {
					page, err := env.srv.BusBridge().PeekUnreadMessages(ctx, "task:"+parent.TaskID, 10)
					if err != nil {
						return false
					}
					for _, msg := range page.Messages {
						if msg.IdempotencyKey == "child_receipt:"+attemptID {
							var meta struct {
								NoWake bool `json:"no_wake"`
							}
							return json.Unmarshal(msg.Meta, &meta) == nil && meta.NoWake == silent
						}
					}
					return false
				})
			}
			finishChildWithSummary(t, env, old, "Earlier result", protocol.AttemptSucceeded)
			waitReceipt(old.AttemptID, false)
			var code int
			var raw []byte
			if path == "steer recovery" {
				code, raw = env.doAPI(t, http.MethodPost, "/api/v1/bus/subscribe", map[string]any{
					"action": "subscribe", "mailbox_id": parent.TaskID, "topic_id": "webhook:steer", "wake_mode": "never",
				}, nil)
				if code != http.StatusOK {
					t.Fatalf("subscribe: %d %s", code, raw)
				}
				code, raw = env.doAPI(t, http.MethodPost, base+"/followup", protocol.FollowupTaskRequest{Message: "Steer now", Mode: protocol.FollowupModeSteer}, nil)
				if code != http.StatusAccepted {
					t.Fatalf("steer: %d %s", code, raw)
				}
			} else {
				code, raw = env.doAPI(t, http.MethodPost, base+"/cancel", protocol.CancelTaskRequest{Reason: "Stop"}, nil)
				if code != http.StatusOK {
					t.Fatalf("stop: %d %s", code, raw)
				}
			}
			if path == "buffered success" {
				env.finishAttempt(t, parent, protocol.AttemptSucceeded)
				waitReceipt(old.AttemptID, true)
				assertNoDispatchForTask(t, env, parent.TaskID, 350*time.Millisecond)
			} else {
				// Cancellation commits before the sidecar learns the new presence.
				_, err := env.st.IngestOutboxBatch(ctx, "hub-node", "run_bus_1", protocol.AttemptOutboxBatchFrame{
					AttemptID: parent.AttemptID, LeaseToken: parent.LeaseToken,
					Items: []protocol.OutboxItem{
						{OutboxSeq: 1, EventID: "evt-running", FrameType: protocol.OutboxFrameState, Payload: map[string]any{"state": "running"}},
						{OutboxSeq: 2, EventID: "evt-stopped", FrameType: protocol.OutboxFrameState, Payload: map[string]any{"state": "cancelled"}},
					},
				})
				if err != nil {
					t.Fatal(err)
				}
			}

			if path == "steer recovery" {
				// On restart, mailbox sync precedes recovery of the queued turn.
				if err := env.srv.BusBridge().SyncTaskFromStoreErr(ctx, parent.TaskID); err != nil {
					t.Fatal(err)
				}
				steered := env.waitDispatchForTask(t, parent.TaskID, 5*time.Second)
				if !strings.Contains(steered.Prompt, "Steer now") {
					t.Fatal("steered input did not run first")
				}
				code, raw = env.doAPI(t, http.MethodPost, "/api/v1/bus/subscribe", map[string]any{
					"action": "list", "mailbox_id": parent.TaskID,
				}, nil)
				if code != http.StatusOK || !strings.Contains(string(raw), "webhook:steer") {
					t.Fatalf("steer dropped the active subscription: %d %s", code, raw)
				}
				waitReceipt(old.AttemptID, false)
				env.finishAttempt(t, steered, protocol.AttemptSucceeded)
				wake := env.waitDispatchForTask(t, parent.TaskID, 5*time.Second)
				if wake.TriggerKind != protocol.TriggerChildResult || !strings.Contains(wake.Prompt, old.AttemptID) {
					t.Fatal("steer lost the unconsumed receipt")
				}
				return
			}

			code, raw = env.doAPI(t, http.MethodPost, base+"/followup", protocol.FollowupTaskRequest{Message: "Resume", Mode: protocol.FollowupModeQueue}, nil)
			if code != http.StatusOK && code != http.StatusCreated {
				t.Fatalf("resume: %d %s", code, raw)
			}
			resumed := env.waitDispatchForTask(t, parent.TaskID, 5*time.Second)
			waitReceipt(old.AttemptID, true)
			fresh := child("After resume")
			finishChildWithSummary(t, env, fresh, "Fresh result", protocol.AttemptSucceeded)
			waitReceipt(fresh.AttemptID, false)
			env.finishAttempt(t, resumed, protocol.AttemptSucceeded)
			wake := env.waitDispatchForTask(t, parent.TaskID, 5*time.Second)
			_, refs, ok := strings.Cut(wake.Prompt, "[Bus Wakeup")
			if !ok || wake.TriggerKind != protocol.TriggerChildResult || !strings.Contains(refs, fresh.AttemptID) || strings.Contains(refs, old.AttemptID) {
				t.Fatalf("expected only the new child reference, got %s", wake.Prompt)
			}
			waitReceipt(old.AttemptID, true)
		})
	}
}
