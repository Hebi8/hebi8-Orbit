package runner

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/testutil"
	acp "github.com/coder/acp-go-sdk"
)

func TestSlashCommandProbeMappingAndBareCompactFocus(t *testing.T) {
	t.Parallel()
	client := &commandProbeClient{}
	var note acp.SessionNotification
	if err := json.Unmarshal([]byte(`{"sessionId":"sid","update":{"sessionUpdate":"available_commands_update","availableCommands":[{"name":"compact","description":"Compress context","input":{"hint":"[focus]"}}]}}`), &note); err != nil {
		t.Fatal(err)
	}
	if err := client.SessionUpdate(context.Background(), note); err != nil {
		t.Fatal(err)
	}
	got := client.snapshot()
	if len(got) != 1 || got[0].Name != "compact" || got[0].InputHint != "[focus]" || got[0].Source != "acp" {
		t.Fatalf("bad commands: %+v", got)
	}
	if !strings.HasPrefix(withBareCompactFocus("/compact \n"), "/compact Keep:") {
		t.Fatal("bare /compact missing preservation focus")
	}
	for _, input := range []string{"/compact keep files", "/compactly", "hello"} {
		if withBareCompactFocus(input) != input {
			t.Fatalf("changed custom or unrelated input: %q", input)
		}
	}
}

func TestCommandsReceivedDuringSessionLoadAreRetained(t *testing.T) {
	t.Parallel()
	drv := NewAgyAcpDriver(AgyDriverConfig{})
	sid := acp.SessionId("sid")
	drv.loadingSessions[sid] = true
	bridge := &acpClientBridge{driver: drv}
	note := acp.SessionNotification{SessionId: sid, Update: acp.SessionUpdate{AvailableCommandsUpdate: &acp.SessionAvailableCommandsUpdate{AvailableCommands: []acp.AvailableCommand{{Name: "compact"}}}}}
	if err := bridge.SessionUpdate(context.Background(), note); err != nil {
		t.Fatal(err)
	}
	commands, ok := drv.TakePendingCommands(sid)
	if !ok || len(commands) != 1 || commands[0].Name != "compact" {
		t.Fatalf("lost loading commands: %+v", commands)
	}
	if _, ok := drv.TakePendingCommands(sid); ok {
		t.Fatal("commands must drain once")
	}
}

func TestSlashCommandForwardAndSilentCompactCompletion(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	drv := &stubAdapterDriver{metaSP: true}
	r, err := New(ctx, Config{MachineID: "hub-node", DataDir: testutil.TempDir(t), Driver: drv})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close(context.Background()) }()
	drv.onPrompt = func(ctx context.Context, sid acp.SessionId, _, prompt string) (acp.PromptResponse, error) {
		if !strings.HasPrefix(prompt, "/compact Keep:") {
			t.Errorf("unexpected prompt: %q", prompt)
		}
		note := acp.SessionNotification{SessionId: sid, Update: acp.SessionUpdate{AvailableCommandsUpdate: &acp.SessionAvailableCommandsUpdate{AvailableCommands: []acp.AvailableCommand{{Name: "compact", Description: "Compress context"}}}}}
		if err := drv.updateHandler(ctx, note); err != nil {
			t.Error(err)
		}
		// The provider completes without any agent_message_chunk prose.
		return acp.PromptResponse{StopReason: acp.StopReasonEndTurn}, nil
	}
	r.HandleDispatch(protocol.AttemptDispatchFrame{AttemptID: "att_compact", TaskID: "tsk_compact", ProjectID: protocol.ScratchProjectID, WBSessionID: "ses_compact", LeaseToken: "tok_compact", Adapter: protocol.AdapterAgy, Prompt: "/compact"})
	if err := r.WaitAttemptDone(ctx, "att_compact"); err != nil {
		t.Fatal(err)
	}
	_, items, err := r.Outbox().ReadUnacked(ctx, "att_compact", 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	foundCommands, foundDone, succeeded := false, false, false
	for _, item := range items {
		if item.FrameType == protocol.OutboxFrameEvents {
			switch item.Payload["kind"] {
			case string(protocol.EventACPCommandsUpdate):
				foundCommands = true
				p, _ := item.Payload["payload"].(map[string]any)
				if p["commands"] == nil {
					t.Fatalf("missing commands payload: %+v", item.Payload)
				}
			case string(protocol.EventACPCompactDone):
				foundDone = true
				if item.Payload["visibility"] != string(protocol.VisibilityTimeline) {
					t.Fatalf("compact result must be durable timeline event: %+v", item.Payload)
				}
				p, _ := item.Payload["payload"].(map[string]any)
				if p["status"] != "completed" || p["summary"] == "" {
					t.Fatalf("bad compact result: %+v", p)
				}
			}
		}
		if item.FrameType == protocol.OutboxFrameState && item.Payload["state"] == string(protocol.AttemptSucceeded) {
			succeeded = true
		}
	}
	if !foundCommands || !foundDone || !succeeded {
		t.Fatalf("commands=%v compact=%v succeeded=%v items=%+v", foundCommands, foundDone, succeeded, items)
	}
}

func TestSlashCommandsLiveAgyKeepsSyntheticCompactAndNoDuplicateOnReuse(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	drv := &stubAdapterDriver{metaSP: true}
	r, err := New(ctx, Config{MachineID: "hub-node", DataDir: t.TempDir(), SocketPath: "none", Driver: drv})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close(context.Background()) }()

	turn := 0
	drv.onPrompt = func(ctx context.Context, sid acp.SessionId, _, _ string) (acp.PromptResponse, error) {
		turn++
		if turn == 1 {
			// Live agy update omits compact; Orbit must keep synthetic /compact available.
			note := acp.SessionNotification{
				SessionId: sid,
				Update: acp.SessionUpdate{
					AvailableCommandsUpdate: &acp.SessionAvailableCommandsUpdate{
						AvailableCommands: []acp.AvailableCommand{{Name: "plan", Description: "Plan mode"}},
					},
				},
			}
			if err := drv.updateHandler(ctx, note); err != nil {
				t.Error(err)
			}
		}
		return acp.PromptResponse{StopReason: acp.StopReasonEndTurn}, nil
	}

	r.HandleDispatch(protocol.AttemptDispatchFrame{
		AttemptID: "att_cmd_1", TaskID: "tsk_cmd", ProjectID: protocol.ScratchProjectID,
		WBSessionID: "ses_cmd", LeaseToken: "tok_1", Adapter: protocol.AdapterAgy, Prompt: "turn 1",
	})
	if err := r.WaitAttemptDone(ctx, "att_cmd_1"); err != nil {
		t.Fatal(err)
	}
	_, items1, err := r.Outbox().ReadUnacked(ctx, "att_cmd_1", 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	var gotNames []string
	for _, it := range items1 {
		if it.FrameType == protocol.OutboxFrameEvents && it.Payload["kind"] == string(protocol.EventACPCommandsUpdate) {
			p, _ := it.Payload["payload"].(map[string]any)
			rawList, _ := p["commands"].([]any)
			for _, elem := range rawList {
				if m, ok := elem.(map[string]any); ok {
					if name, ok := m["name"].(string); ok {
						gotNames = append(gotNames, name)
					}
				}
			}
		}
	}
	if len(gotNames) != 2 || gotNames[0] != "plan" || gotNames[1] != "compact" {
		t.Fatalf("expected live agy update to keep synthetic compact alongside plan, got %v", gotNames)
	}

	// Turn 2 reuses the live session without sending another AvailableCommandsUpdate -> must NOT emit duplicate.
	r.HandleDispatch(protocol.AttemptDispatchFrame{
		AttemptID: "att_cmd_2", TaskID: "tsk_cmd", ProjectID: protocol.ScratchProjectID,
		WBSessionID: "ses_cmd", LeaseToken: "tok_2", Adapter: protocol.AdapterAgy, Prompt: "turn 2",
	})
	if err := r.WaitAttemptDone(ctx, "att_cmd_2"); err != nil {
		t.Fatal(err)
	}
	_, items2, err := r.Outbox().ReadUnacked(ctx, "att_cmd_2", 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range items2 {
		if it.FrameType == protocol.OutboxFrameEvents && it.Payload["kind"] == string(protocol.EventACPCommandsUpdate) {
			t.Fatalf("unexpected duplicate acp.commands_update on reused turn 2: %+v", it)
		}
	}
}

func TestPendingCommandsBufferDoesNotDuplicateOrOverwriteLiveEmptyClear(t *testing.T) {
	t.Parallel()
	// 1. Driver bridge only buffers while loading (or nil handler); live updates clear stale pendingCommands.
	drv := NewAgyAcpDriver(AgyDriverConfig{Adapter: protocol.AdapterClaude})
	sid := acp.SessionId("sid_live_clear")
	var forwarded [][]acp.AvailableCommand
	drv.onUpdate = func(_ context.Context, note acp.SessionNotification) error {
		if note.Update.AvailableCommandsUpdate != nil {
			forwarded = append(forwarded, note.Update.AvailableCommandsUpdate.AvailableCommands)
		}
		return nil
	}
	bridge := &acpClientBridge{driver: drv}

	// Buffered during session/load
	drv.loadingSessions[sid] = true
	_ = bridge.SessionUpdate(context.Background(), acp.SessionNotification{
		SessionId: sid,
		Update: acp.SessionUpdate{
			AvailableCommandsUpdate: &acp.SessionAvailableCommandsUpdate{
				AvailableCommands: []acp.AvailableCommand{{Name: "stale"}},
			},
		},
	})
	// Loading ends; live empty-array clear arrives -> MUST clear pendingCommands and forward []
	delete(drv.loadingSessions, sid)
	_ = bridge.SessionUpdate(context.Background(), acp.SessionNotification{
		SessionId: sid,
		Update: acp.SessionUpdate{
			AvailableCommandsUpdate: &acp.SessionAvailableCommandsUpdate{
				AvailableCommands: []acp.AvailableCommand{},
			},
		},
	})
	if cmds, ok := drv.TakePendingCommands(sid); ok {
		t.Fatalf("expected stale pendingCommands cleared after live update, still got %+v", cmds)
	}
	if len(forwarded) != 1 || len(forwarded[0]) != 0 {
		t.Fatalf("expected live empty clear forwarded once, got %+v", forwarded)
	}

	// 2. In Runner: buffered startup commands must never overwrite a newer live empty-array clear on Claude.
	ctx := context.Background()
	stub := &stubAdapterDriver{metaSP: false}
	r, err := New(ctx, Config{
		MachineID: "hub-node", DataDir: t.TempDir(), SocketPath: "none",
		Drivers: map[protocol.Adapter]AcpAdapterDriver{protocol.AdapterClaude: stub},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close(context.Background()) }()

	// Seed pre-bind pending commands for sid_1 (the first SID stubAdapterDriver assigns) and verify live [] wins.
	r.mu.Lock()
	r.pendingCommands[acp.SessionId("sid_1")] = []acp.AvailableCommand{{Name: "old_cmd"}}
	r.mu.Unlock()

	stub.onPrompt = func(ctx context.Context, sid acp.SessionId, _, _ string) (acp.PromptResponse, error) {
		_ = stub.updateHandler(ctx, acp.SessionNotification{
			SessionId: sid,
			Update: acp.SessionUpdate{
				AvailableCommandsUpdate: &acp.SessionAvailableCommandsUpdate{
					AvailableCommands: []acp.AvailableCommand{},
				},
			},
		})
		return acp.PromptResponse{StopReason: acp.StopReasonEndTurn}, nil
	}
	r.HandleDispatch(protocol.AttemptDispatchFrame{
		AttemptID: "att_clear", TaskID: "tsk_clear", ProjectID: protocol.ScratchProjectID,
		WBSessionID: "ses_clear", LeaseToken: "tok_clear", Adapter: protocol.AdapterClaude, Prompt: "hi",
	})
	if err := r.WaitAttemptDone(ctx, "att_clear"); err != nil {
		t.Fatal(err)
	}
	_, items, err := r.Outbox().ReadUnacked(ctx, "att_clear", 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	var lastCommands []any
	cmdEventCount := 0
	for _, it := range items {
		if it.FrameType == protocol.OutboxFrameEvents && it.Payload["kind"] == string(protocol.EventACPCommandsUpdate) {
			cmdEventCount++
			p, _ := it.Payload["payload"].(map[string]any)
			lastCommands, _ = p["commands"].([]any)
		}
	}
	if cmdEventCount == 0 || len(lastCommands) != 0 {
		t.Fatalf("expected final commands to be empty clear [], count=%d last=%v", cmdEventCount, lastCommands)
	}
}
