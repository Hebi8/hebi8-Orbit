package hub_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

func sendAttemptRunningOnly(t *testing.T, env *busHubTestEnv, df protocol.AttemptDispatchFrame, outboxSeq int64) {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UnixMilli()
	sendRunnerJSON(t, ctx, env.runnerConn, protocol.AttemptOutboxBatchFrame{
		Type:       protocol.RunnerMsgOutboxBatch,
		AttemptID:  df.AttemptID,
		LeaseToken: df.LeaseToken,
		Items: []protocol.OutboxItem{
			{
				OutboxSeq: outboxSeq,
				EventID:   fmt.Sprintf("evt_run_%s_%d", df.AttemptID, outboxSeq),
				FrameType: protocol.OutboxFrameState,
				Payload: map[string]any{
					"state": string(protocol.AttemptRunning),
				},
				TS: now,
			},
		},
	})
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		att, err := env.st.GetAttemptRecord(ctx, df.AttemptID)
		if err == nil && att.State == protocol.AttemptRunning {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("attempt %s did not reach running", df.AttemptID)
}

func finishRunningAttemptWithReply(t *testing.T, env *busHubTestEnv, df protocol.AttemptDispatchFrame, startOutboxSeq int64, reply string, finalState protocol.AttemptState) {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UnixMilli()
	items := []protocol.OutboxItem{}
	seq := startOutboxSeq
	if reply != "" {
		items = append(items, protocol.OutboxItem{
			OutboxSeq: seq,
			EventID:   fmt.Sprintf("evt_msg_%s_%d", df.AttemptID, seq),
			FrameType: protocol.OutboxFrameEvents,
			Payload: map[string]any{
				"events": []map[string]any{
					{
						"eventId":    fmt.Sprintf("evt_sub_%s_%d", df.AttemptID, seq),
						"kind":       string(protocol.EventACPMessageBatch),
						"visibility": string(protocol.VisibilityTimeline),
						"actorKind":  string(protocol.ActorAgent),
						"actorId":    string(df.Adapter),
						"payload": map[string]any{
							"role": "assistant",
							"text": reply,
						},
						"createdAt": now,
					},
				},
			},
			TS: now,
		})
		seq++
	}
	items = append(items, protocol.OutboxItem{
		OutboxSeq: seq,
		EventID:   fmt.Sprintf("evt_fin_%s_%d", df.AttemptID, seq),
		FrameType: protocol.OutboxFrameState,
		Payload: map[string]any{
			"state":            string(finalState),
			"stopReason":       "end_turn",
			"completionSource": string(protocol.CompletionPromptEndTurn),
		},
		TS: now + 1,
	})
	sendRunnerJSON(t, ctx, env.runnerConn, protocol.AttemptOutboxBatchFrame{
		Type:       protocol.RunnerMsgOutboxBatch,
		AttemptID:  df.AttemptID,
		LeaseToken: df.LeaseToken,
		Items:      items,
	})
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		att, err := env.st.GetAttemptRecord(ctx, df.AttemptID)
		if err == nil && att.State == finalState {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("attempt %s did not reach %s", df.AttemptID, finalState)
}

func waitForCondition(t *testing.T, timeout time.Duration, desc string, pred func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if pred() {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for condition: %s", desc)
}
