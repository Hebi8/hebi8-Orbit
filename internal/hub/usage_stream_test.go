package hub_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

func TestLiveACPUsagePushedOverClientWSWithoutRawFlood(t *testing.T) {
	t.Parallel()
	srv, st, ts, runnerToken := setupSubsessionHub(t)
	ctx := context.Background()

	// Connect runner WS so outbox batch goes through the real Hub runner gateway -> broker -> client WS path
	runnerWSURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws/runner"
	runnerConn := dialTestRunnerWS(t, ctx, runnerWSURL, "hub-node", "ri_usage_ws", runnerToken)
	defer runnerConn.CloseNow()

	created, err := st.CreateTask(ctx, store.CreateTaskParams{
		ProjectID:     "demo-app",
		Title:         "Live Usage Task",
		Goal:          "Stream usage",
		MachineID:     "hub-node",
		Adapter:       protocol.AdapterAgy,
		CreateAttempt: true,
		LeaseTTLMs:    60000,
	})
	if err != nil {
		t.Fatal(err)
	}
	headSeq, err := st.MaxEventSeq(ctx)
	if err != nil {
		t.Fatal(err)
	}

	// Connect client WS after current seq
	clientWSURL := fmt.Sprintf("ws%s/ws/client?sinceSeq=%d", strings.TrimPrefix(ts.URL, "http"), headSeq)
	clientConn, _, err := websocket.Dial(ctx, clientWSURL, nil)
	if err != nil {
		t.Fatalf("dial client ws: %v", err)
	}
	defer clientConn.CloseNow()

	// Wait for replay_end
	readCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	for {
		_, data, err := clientConn.Read(readCtx)
		if err != nil {
			t.Fatalf("read replay_end: %v", err)
		}
		var msg protocol.WSServerMessage
		if err := json.Unmarshal(data, &msg); err != nil {
			t.Fatal(err)
		}
		if msg.Type == protocol.WSMessageReplayEnd {
			break
		}
	}

	// Runner sends outbox batch containing BOTH raw acp.message_batch AND raw acp.usage
	now := time.Now().UnixMilli()
	sendRunnerJSON(t, ctx, runnerConn, protocol.AttemptOutboxBatchFrame{
		Type:       protocol.RunnerMsgOutboxBatch,
		AttemptID:  created.Attempt.AttemptID,
		LeaseToken: created.Attempt.LeaseToken,
		Items: []protocol.OutboxItem{
			{
				OutboxSeq: 1,
				EventID:   "ev_raw_msg_1",
				FrameType: protocol.OutboxFrameEvents,
				TS:        now,
				Payload: map[string]any{
					"kind":       string(protocol.EventACPMessageBatch),
					"visibility": string(protocol.VisibilityRawACP),
					"actorKind":  string(protocol.ActorAgent),
					"actorId":    "agy",
					"payload":    map[string]any{"text": "streaming chunk should not flood WS"},
				},
			},
			{
				OutboxSeq: 2,
				EventID:   "ev_raw_usage_1",
				FrameType: protocol.OutboxFrameEvents,
				TS:        now + 5,
				Payload: map[string]any{
					"kind":       string(protocol.EventACPUsage),
					"visibility": string(protocol.VisibilityRawACP),
					"actorKind":  string(protocol.ActorAgent),
					"actorId":    "agy",
					"payload":    map[string]any{"used": 42000, "size": 200000, "unsolicited": false},
				},
			},
		},
	})

	// Client WS MUST receive the lightweight acp.usage event (and NOT acp.message_batch!)
	gotUsage := false
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	for !gotUsage {
		rctx, rcancel := context.WithTimeout(ctx, 4*time.Second)
		_, data, err := clientConn.Read(rctx)
		rcancel()
		if err != nil {
			t.Fatalf("expected live acp.usage frame on client WS, got err: %v", err)
		}
		var msg protocol.WSServerMessage
		if err := json.Unmarshal(data, &msg); err != nil {
			t.Fatal(err)
		}
		if msg.Type != protocol.WSMessageEvent || msg.Event == nil {
			continue
		}
		if msg.Event.Kind == protocol.EventACPMessageBatch {
			t.Fatalf("raw acp.message_batch must NOT be pushed over client WS")
		}
		if msg.Event.Kind == protocol.EventACPUsage {
			if msg.Event.TaskID != created.Task.TaskID || msg.Event.Visibility == protocol.VisibilityRawACP {
				t.Fatalf("unexpected acp.usage WS event: %+v", msg.Event)
			}
			if used, _ := msg.Event.Payload["used"].(float64); int64(used) != 42000 {
				t.Fatalf("expected used=42000, got %+v", msg.Event.Payload)
			}
			if size, _ := msg.Event.Payload["size"].(float64); int64(size) != 200000 {
				t.Fatalf("expected size=200000, got %+v", msg.Event.Payload)
			}
			gotUsage = true
		}
	}
	_ = srv
}
