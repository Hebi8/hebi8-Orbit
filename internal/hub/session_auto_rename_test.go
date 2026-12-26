package hub_test

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

func TestSessionAutoRenameFromACPTitleAndTerminalState(t *testing.T) {
	t.Parallel()
	env := setupLightHubEnv(t)
	ctx := context.Background()

	sendRunnerJSON(t, ctx, env.runnerConn, protocol.RunnerAgentsReportFrame{
		Type:      protocol.RunnerMsgAgentsReport,
		MachineID: "hub-node",
		Agents: []protocol.AgentProbe{
			{Adapter: protocol.AdapterAgy, State: protocol.AgentStateReady, Enabled: true},
			{Adapter: protocol.AdapterCodex, State: protocol.AgentStateReady, Enabled: true},
		},
	})
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		_, bRaw := env.doAPI(t, http.MethodGet, "/api/bootstrap", nil, nil)
		var boot protocol.BootstrapResponse
		if json.Unmarshal(bRaw, &boot) == nil {
			for _, m := range boot.Machines {
				if m.MachineID == "hub-node" && len(m.Agents) >= 2 && len(m.Adapters) >= 2 {
					goto ready
				}
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for hub-node agents report to advertise 2 adapters")
ready:

	// 1. Untitled task auto-renames live from ACP session_info_update frame.
	code, raw := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Goal:    "Investigate intermittent websocket reconnect drops on laptop resume",
		Adapter: protocol.AdapterCodex,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create untitled task = %d: %s", code, string(raw))
	}
	var autoTask protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &autoTask)
	dfAuto := env.waitDispatchForTask(t, autoTask.Task.TaskID, 5*time.Second)

	sendRunnerJSON(t, ctx, env.runnerConn, protocol.RunnerSessionTitleFrame{
		Type:              protocol.RunnerMsgSessionTitle,
		MachineID:         "hub-node",
		TaskID:            autoTask.Task.TaskID,
		WBSessionID:       dfAuto.WBSessionID,
		ProviderSessionID: "prov_sid_1",
		Adapter:           protocol.AdapterCodex,
		Title:             "  Fix WebSocket reconnect drops  ",
		ObservedAt:        2000,
	})
	deadline = time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if got, err := env.st.GetTask(ctx, autoTask.Task.TaskID); err == nil && got.Title == "Fix WebSocket reconnect drops" {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	gotAuto, err := env.st.GetTask(ctx, autoTask.Task.TaskID)
	if err != nil || gotAuto.Title != "Fix WebSocket reconnect drops" {
		t.Fatalf("expected auto-renamed title, got %q err=%v", gotAuto.Title, err)
	}

	// Older terminal outbox frame does not roll back a newer live ACP title.
	sendRunnerJSON(t, ctx, env.runnerConn, protocol.AttemptOutboxBatchFrame{
		Type:       protocol.RunnerMsgOutboxBatch,
		AttemptID:  dfAuto.AttemptID,
		LeaseToken: dfAuto.LeaseToken,
		Items: []protocol.OutboxItem{
			{OutboxSeq: 1, EventID: "auto_run", FrameType: protocol.OutboxFrameState, Payload: map[string]any{"state": string(protocol.AttemptRunning), "providerSessionId": "prov_sid_1"}},
			{OutboxSeq: 2, EventID: "auto_fin", FrameType: protocol.OutboxFrameState, Payload: map[string]any{"state": string(protocol.AttemptSucceeded), "providerSessionId": "prov_sid_1", "sessionTitle": "Stale Turn-End Title", "sessionTitleAt": int64(1000)}},
		},
	})
	waitAttemptTerminalLocal(t, env.st, dfAuto.AttemptID)
	gotNoRollback, _ := env.st.GetTask(ctx, autoTask.Task.TaskID)
	if gotNoRollback.Title != "Fix WebSocket reconnect drops" {
		t.Fatalf("older terminal outbox rolled back newer title: got %q", gotNoRollback.Title)
	}

	// 2. Explicitly titled task is never overwritten by agent titles.
	code, raw = env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title:   "User Chosen Title",
		Goal:    "Do some background audit",
		Adapter: protocol.AdapterAgy,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create explicit task = %d: %s", code, string(raw))
	}
	var explicitTask protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &explicitTask)
	dfExplicit := env.waitDispatchForTask(t, explicitTask.Task.TaskID, 5*time.Second)

	_, changed, _, err := env.st.ApplyAgentSessionTitle(ctx, store.AgentSessionTitleParams{
		MachineID:   "hub-node",
		TaskID:      explicitTask.Task.TaskID,
		Adapter:     protocol.AdapterAgy,
		WBSessionID: dfExplicit.WBSessionID,
		Title:       "Agent Generated Override",
		ObservedAt:  3000,
	})
	if err != nil || changed {
		t.Fatalf("explicitly titled task must not be overwritten: changed=%v err=%v", changed, err)
	}
	gotExplicit, _ := env.st.GetTask(ctx, explicitTask.Task.TaskID)
	if gotExplicit.Title != "User Chosen Title" {
		t.Fatalf("expected explicit title preserved, got %q", gotExplicit.Title)
	}

	// 3. Stale session after adapter switch is rejected, while new session title applies.
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+autoTask.Task.TaskID+"/followup", protocol.FollowupTaskRequest{
		Message: "continue with agy",
		Adapter: protocol.AdapterAgy,
	}, nil)
	if code != http.StatusOK && code != http.StatusCreated {
		t.Fatalf("switch adapter followup = %d: %s", code, string(raw))
	}
	dfAutoAgy := env.waitDispatchForTask(t, autoTask.Task.TaskID, 5*time.Second)
	_, changed, _, err = env.st.ApplyAgentSessionTitle(ctx, store.AgentSessionTitleParams{
		MachineID:   "hub-node",
		TaskID:      autoTask.Task.TaskID,
		Adapter:     protocol.AdapterCodex,
		WBSessionID: dfAuto.WBSessionID,
		Title:       "Late Stale Title",
		ObservedAt:  9999,
	})
	if err != nil || changed {
		t.Fatalf("stale session title must be rejected: changed=%v err=%v", changed, err)
	}
	_, changed, _, err = env.st.ApplyAgentSessionTitle(ctx, store.AgentSessionTitleParams{
		MachineID:   "hub-node",
		TaskID:      autoTask.Task.TaskID,
		Adapter:     protocol.AdapterAgy,
		WBSessionID: dfAutoAgy.WBSessionID,
		Title:       "AGY Follow-up Title",
		ObservedAt:  1500,
	})
	if err != nil || !changed {
		t.Fatalf("new session title must apply: changed=%v err=%v", changed, err)
	}
}
