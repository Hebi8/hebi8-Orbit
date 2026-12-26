package hub_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

func TestHumanNotificationSubscriptionAndAckEndpointsBroadcastWS(t *testing.T) {
	t.Parallel()
	env := setupLightMultiProjectHub(t)
	col := newDispatchCollector(env)
	ctx := context.Background()

	// Connect an unwatched /ws/client subscriber (simulates user viewing a different session).
	wsURL := "ws" + strings.TrimPrefix(env.ts.URL, "http") + "/ws/client?sinceSeq=0"
	clientWS, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("dial /ws/client: %v", err)
	}
	defer clientWS.CloseNow()

	notifyCh := make(chan protocol.EventRecord, 32)
	go func() {
		for {
			_, data, err := clientWS.Read(ctx)
			if err != nil {
				return
			}
			var frame protocol.WSServerMessage
			if json.Unmarshal(data, &frame) == nil && frame.Type == protocol.WSMessageEvent && frame.Event != nil {
				if frame.Event.Kind == protocol.EventTaskHumanNotifyUpdated {
					notifyCh <- *frame.Event
				}
			}
		}
	}()

	// 1. Human creates a task -> auto-subscribed, not unread.
	code, raw := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title:   "Realtime Notify Task",
		Goal:    "Check live human notifications",
		Adapter: protocol.AdapterAgy,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create task = %d: %s", code, string(raw))
	}
	var created protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &created)
	taskID := created.Task.TaskID
	if !created.Task.HumanSubscribed || created.Task.HumanUnread {
		t.Fatalf("expected created task subscribed=true unread=false, got %+v", created.Task)
	}
	df := col.waitTask(t, taskID, 5*time.Second)

	// 2. Agent calls bus_say(to="user") -> unwatched WS client immediately receives task.human_notify_updated (kind="reply").
	sayCode, sayRaw := env.doRunnerDelegate(t, "bus-say", map[string]any{
		"callerTaskId":    taskID,
		"callerAttemptId": df.AttemptID,
		"to":              "user",
		"body":            "Schema migration is ready for review",
		"idempotency_key": "notify-say-1",
	})
	if sayCode != http.StatusOK {
		t.Fatalf("bus-say = %d: %s", sayCode, string(sayRaw))
	}

	var replyNotifyEv protocol.EventRecord
	waitNotify := func(wantUnread bool, wantKind string) protocol.EventRecord {
		t.Helper()
		deadline := time.After(4 * time.Second)
		for {
			select {
			case ev := <-notifyCh:
				if ev.Payload["taskId"] != taskID {
					continue
				}
				unread, _ := ev.Payload["humanUnread"].(bool)
				kind, _ := ev.Payload["humanNotifyKind"].(string)
				if unread == wantUnread && (wantKind == "" || kind == wantKind) {
					return ev
				}
			case <-deadline:
				t.Fatalf("timed out waiting for task.human_notify_updated unread=%v kind=%q", wantUnread, wantKind)
			}
		}
	}
	replyNotifyEv = waitNotify(true, "reply")
	if gotSub, _ := replyNotifyEv.Payload["humanSubscribed"].(bool); !gotSub {
		t.Fatalf("expected humanSubscribed=true in WS event, got %+v", replyNotifyEv.Payload)
	}

	// 3. Hebi8 inbox ack does NOT clear human unread on the task.
	hebiAckCode, hebiAckRaw := env.doAPI(t, http.MethodPost, "/api/hebi8/inbox/ack", protocol.Hebi8InboxAckRequest{All: true}, nil)
	if hebiAckCode != http.StatusOK {
		t.Fatalf("hebi8 ack = %d: %s", hebiAckCode, string(hebiAckRaw))
	}
	tlCode, tlRaw := env.doAPI(t, http.MethodGet, "/api/tasks/"+taskID+"/timeline", nil, nil)
	if tlCode != http.StatusOK {
		t.Fatalf("timeline = %d: %s", tlCode, string(tlRaw))
	}
	var tl protocol.TaskTimelineResponse
	_ = json.Unmarshal(tlRaw, &tl)
	if !tl.Task.HumanUnread || tl.Task.HumanNotifyKind != "reply" {
		t.Fatalf("expected humanUnread=true preserved after hebi8 ack, got %+v", tl.Task)
	}

	// 4. POST /api/tasks/{taskId}/human-ack clears unread and broadcasts WS sync event.
	ackCode, ackRaw := env.doAPI(t, http.MethodPost, "/api/tasks/"+taskID+"/human-ack", protocol.AckTaskHumanNotifyRequest{
		UpToSeq: tl.Task.HumanNotifySeq,
	}, nil)
	if ackCode != http.StatusOK {
		t.Fatalf("human-ack = %d: %s", ackCode, string(ackRaw))
	}
	var ackResp protocol.TaskHumanNotifyStateResponse
	_ = json.Unmarshal(ackRaw, &ackResp)
	if ackResp.HumanUnread || ackResp.HumanAckSeq < tl.Task.HumanNotifySeq {
		t.Fatalf("expected human-ack to clear unread, got %+v", ackResp)
	}
	waitNotify(false, "")

	// 5. POST /api/tasks/{taskId}/subscription { subscribed: false } mutes, and subsequent followup does NOT unmute.
	muteCode, muteRaw := env.doAPI(t, http.MethodPost, "/api/tasks/"+taskID+"/subscription", protocol.UpdateTaskSubscriptionRequest{
		Subscribed: false,
	}, nil)
	if muteCode != http.StatusOK {
		t.Fatalf("subscription false = %d: %s", muteCode, string(muteRaw))
	}
	var muteResp protocol.TaskHumanNotifyStateResponse
	_ = json.Unmarshal(muteRaw, &muteResp)
	if muteResp.HumanSubscribed {
		t.Fatalf("expected humanSubscribed=false, got %+v", muteResp)
	}

	finishAttemptWithReply(t, env, df, "prov-notify-1", "Finished round 1", protocol.AttemptSucceeded)

	fCode, fRaw := env.doAPI(t, http.MethodPost, "/api/tasks/"+taskID+"/followup", protocol.FollowupTaskRequest{
		Message: "Follow up while muted",
		Mode:    protocol.FollowupModeQueue,
	}, nil)
	if fCode != http.StatusCreated && fCode != http.StatusOK {
		t.Fatalf("followup = %d: %s", fCode, string(fRaw))
	}
	var fResp protocol.FollowupTaskResponse
	_ = json.Unmarshal(fRaw, &fResp)
	if fResp.Task.HumanSubscribed {
		t.Fatalf("followup MUST NOT re-enable manually muted subscription, got %+v", fResp.Task)
	}

	// Re-subscribing explicitly flips humanSubscribed back to true with unread=false.
	subCode, subRaw := env.doAPI(t, http.MethodPost, "/api/tasks/"+taskID+"/subscription", protocol.UpdateTaskSubscriptionRequest{
		Subscribed: true,
	}, nil)
	if subCode != http.StatusOK {
		t.Fatalf("subscription true = %d: %s", subCode, string(subRaw))
	}
	var subResp protocol.TaskHumanNotifyStateResponse
	_ = json.Unmarshal(subRaw, &subResp)
	if !subResp.HumanSubscribed || subResp.HumanUnread {
		t.Fatalf("expected humanSubscribed=true humanUnread=false after manual re-subscribe, got %+v", subResp)
	}

	// 6. Converged triggers on re-subscribed task:
	//    - Turn ending via bus_say(end=true) emits ONLY "reply" (no duplicate "completed" on AttemptSucceeded).
	//    - Turn with standalone formal Response emits "completed" with the Response summary.
	//    - Failed attempt does NOT emit a human system notification.
	df2 := col.waitTask(t, taskID, 5*time.Second)
	sayEndCode, sayEndRaw := env.doRunnerDelegate(t, "bus-say", map[string]any{
		"callerTaskId":    taskID,
		"callerAttemptId": df2.AttemptID,
		"to":              "user",
		"body":            "All checks green, done.",
		"end":             true,
		"idempotency_key": "notify-say-end-1",
	})
	if sayEndCode != http.StatusOK {
		t.Fatalf("bus-say end=true = %d: %s", sayEndCode, string(sayEndRaw))
	}
	waitNotify(true, "reply")
	finishAttemptWithReply(t, env, df2, "prov-notify-2", "Trailing filler after end=true", protocol.AttemptSucceeded)
	select {
	case ev := <-notifyCh:
		if ev.Payload["taskId"] == taskID {
			t.Fatalf("unexpected duplicate notification after bus_say(end=true) finish: %+v", ev.Payload)
		}
	case <-time.After(250 * time.Millisecond):
	}

	// Next turn emits standalone formal Response -> triggers "completed" notification with Response summary.
	f3Code, f3Raw := env.doAPI(t, http.MethodPost, "/api/tasks/"+taskID+"/followup", protocol.FollowupTaskRequest{
		Message: "Deliver formal report",
		Mode:    protocol.FollowupModeQueue,
	}, nil)
	if f3Code != http.StatusCreated && f3Code != http.StatusOK {
		t.Fatalf("followup 3 = %d: %s", f3Code, string(f3Raw))
	}
	df3 := col.waitTask(t, taskID, 5*time.Second)
	finishAttemptWithReply(t, env, df3, "prov-notify-3", "Final architecture report attached.", protocol.AttemptSucceeded)
	compEv := waitNotify(true, "completed")
	if gotSum, _ := compEv.Payload["humanNotifySummary"].(string); gotSum != "Final architecture report attached." {
		t.Fatalf("expected completed summary from Response text, got %q", gotSum)
	}

	// Failed attempt MUST NOT emit human notification.
	f4Code, f4Raw := env.doAPI(t, http.MethodPost, "/api/tasks/"+taskID+"/followup", protocol.FollowupTaskRequest{
		Message: "Run failing build",
		Mode:    protocol.FollowupModeQueue,
	}, nil)
	if f4Code != http.StatusCreated && f4Code != http.StatusOK {
		t.Fatalf("followup 4 = %d: %s", f4Code, string(f4Raw))
	}
	df4 := col.waitTask(t, taskID, 5*time.Second)
	finishAttemptWithReply(t, env, df4, "prov-notify-4", "", protocol.AttemptFailed)
	select {
	case ev := <-notifyCh:
		if ev.Payload["taskId"] == taskID && ev.Payload["humanUnread"] == true {
			t.Fatalf("failed attempt MUST NOT emit unread human notification: %+v", ev.Payload)
		}
	case <-time.After(250 * time.Millisecond):
	}
}
