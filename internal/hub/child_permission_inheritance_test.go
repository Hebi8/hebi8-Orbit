package hub_test

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

func TestChildSpawnInheritsParentFullPermissionAndCrossAdapterNormalization(t *testing.T) {
	t.Parallel()
	env := setupLightHubEnv(t)
	ctx := context.Background()

	sendRunnerJSON(t, ctx, env.runnerConn, protocol.RunnerAgentsReportFrame{
		Type:      protocol.RunnerMsgAgentsReport,
		MachineID: "hub-node",
		Agents: []protocol.AgentProbe{
			{Adapter: protocol.AdapterAgy, State: protocol.AgentStateReady, Enabled: true},
			{Adapter: protocol.AdapterCodex, State: protocol.AgentStateReady, Enabled: true},
			{Adapter: protocol.AdapterClaude, State: protocol.AgentStateReady, Enabled: true},
		},
	})
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		_, bRaw := env.doAPI(t, http.MethodGet, "/api/bootstrap", nil, nil)
		var boot protocol.BootstrapResponse
		if json.Unmarshal(bRaw, &boot) == nil {
			for _, m := range boot.Machines {
				if m.MachineID == "hub-node" && len(m.Agents) >= 3 && len(m.Adapters) >= 3 {
					goto ready
				}
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for hub-node agents report to advertise 3 adapters")
ready:

	// 1. Top-level AGY task with mode="full" normalizes to persistent "yolo".
	code, raw := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title:                  "Parent AGY YOLO",
		Goal:                   "Coordinate children",
		Adapter:                protocol.AdapterAgy,
		Config:                 map[string]string{"mode": "full"},
		ExplicitFullPermission: true,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create parent agy full = %d: %s", code, string(raw))
	}
	var parentAgy protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &parentAgy)
	dfParentAgy := env.waitDispatchForTask(t, parentAgy.Task.TaskID, 5*time.Second)
	if dfParentAgy.DesiredConfig["mode"] != "yolo" || !dfParentAgy.ExplicitFullPermission {
		t.Fatalf("expected parent agy normalized to yolo+explicitFull, got cfg=%v explicit=%v", dfParentAgy.DesiredConfig, dfParentAgy.ExplicitFullPermission)
	}
	sendRunnerJSON(t, ctx, env.runnerConn, protocol.AttemptOutboxBatchFrame{
		Type:       protocol.RunnerMsgOutboxBatch,
		AttemptID:  dfParentAgy.AttemptID,
		LeaseToken: dfParentAgy.LeaseToken,
		Items: []protocol.OutboxItem{
			{OutboxSeq: 1, EventID: "p_agy_run", FrameType: protocol.OutboxFrameState, Payload: map[string]any{"state": string(protocol.AttemptRunning)}},
		},
	})

	runnerHdrs := map[string]string{
		"Authorization":      "Bearer " + env.runnerToken,
		"X-Orbit-Machine-Id": "hub-node",
	}

	// 2. AGY YOLO parent spawns Codex child with omitted mode -> inherits full + explicitFullPermission.
	code, raw = env.doAPI(t, http.MethodPost, "/api/runner/delegate/spawn", map[string]any{
		"parentTaskId":    parentAgy.Task.TaskID,
		"parentAttemptId": dfParentAgy.AttemptID,
		"goal":            "Review code read-only",
		"adapter":         "codex",
	}, runnerHdrs)
	if code != http.StatusCreated {
		t.Fatalf("spawn codex child = %d: %s", code, string(raw))
	}
	var childCodex protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &childCodex)
	dfChildCodex := env.waitDispatchForTask(t, childCodex.Task.TaskID, 5*time.Second)
	if dfChildCodex.Adapter != protocol.AdapterCodex || dfChildCodex.DesiredConfig["mode"] != "full" || !dfChildCodex.ExplicitFullPermission {
		t.Fatalf("codex child lost inherited full permission: adapter=%s cfg=%v explicit=%v", dfChildCodex.Adapter, dfChildCodex.DesiredConfig, dfChildCodex.ExplicitFullPermission)
	}

	// 3. Explicit downgrade on spawn stays auto without explicitFullPermission.
	code, raw = env.doAPI(t, http.MethodPost, "/api/runner/delegate/spawn", map[string]any{
		"parentTaskId":    parentAgy.Task.TaskID,
		"parentAttemptId": dfParentAgy.AttemptID,
		"goal":            "Downgraded child",
		"adapter":         "codex",
		"config":          map[string]string{"mode": "auto"},
	}, runnerHdrs)
	if code != http.StatusCreated {
		t.Fatalf("spawn downgraded child = %d: %s", code, string(raw))
	}
	var childAuto protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &childAuto)
	dfChildAuto := env.waitDispatchForTask(t, childAuto.Task.TaskID, 5*time.Second)
	if dfChildAuto.DesiredConfig["mode"] != "auto" || dfChildAuto.ExplicitFullPermission {
		t.Fatalf("downgraded child must stay auto: cfg=%v explicit=%v", dfChildAuto.DesiredConfig, dfChildAuto.ExplicitFullPermission)
	}

	// 4. Delegated follow-up preserves full permission on subsequent rounds.
	finishChildWithSummary(t, env, dfChildCodex, "round 1 review done", protocol.AttemptSucceeded)
	code, raw = env.doAPI(t, http.MethodPost, "/api/runner/delegate/send", map[string]any{
		"parentTaskId":    parentAgy.Task.TaskID,
		"parentAttemptId": dfParentAgy.AttemptID,
		"childTaskId":     childCodex.Task.TaskID,
		"message":         "round 2 review",
	}, runnerHdrs)
	if code != http.StatusOK && code != http.StatusCreated {
		t.Fatalf("delegate send round 2 = %d: %s", code, string(raw))
	}
	dfChildCodex2 := env.waitDispatchForTask(t, childCodex.Task.TaskID, 5*time.Second)
	if dfChildCodex2.DesiredConfig["mode"] != "full" || !dfChildCodex2.ExplicitFullPermission {
		t.Fatalf("codex child turn 2 lost full permission: cfg=%v explicit=%v", dfChildCodex2.DesiredConfig, dfChildCodex2.ExplicitFullPermission)
	}

	// 5. Runner-reported parentFullPermission=false blocks inheritance onto spawned child and review gate.
	code, raw = env.doAPI(t, http.MethodPost, "/api/runner/delegate/spawn", map[string]any{
		"parentTaskId":         parentAgy.Task.TaskID,
		"parentAttemptId":      dfParentAgy.AttemptID,
		"parentFullPermission": false,
		"goal":                 "Review-gated worker under downgraded parent",
		"adapter":              "codex",
		"reviewGate":           map[string]any{"adapter": "codex", "maxRounds": 2},
	}, runnerHdrs)
	if code != http.StatusCreated {
		t.Fatalf("spawn gated worker = %d: %s", code, string(raw))
	}
	var gatedWorker protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &gatedWorker)
	dfGatedWorker := env.waitDispatchForTask(t, gatedWorker.Task.TaskID, 5*time.Second)
	if dfGatedWorker.ExplicitFullPermission || protocol.IsFullBypassMode(dfGatedWorker.DesiredConfig["mode"]) {
		t.Fatalf("gated worker under downgraded parent gained full permission: cfg=%v explicit=%v", dfGatedWorker.DesiredConfig, dfGatedWorker.ExplicitFullPermission)
	}
	finishChildWithSummary(t, env, dfGatedWorker, "worker done", protocol.AttemptSucceeded)

	var reviewerTaskID string
	revDeadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(revDeadline) {
		if g, found, gErr := env.st.GetReviewGateByWorker(ctx, gatedWorker.Task.TaskID); gErr == nil && found && g.ReviewerTaskID != "" {
			reviewerTaskID = g.ReviewerTaskID
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if reviewerTaskID == "" {
		t.Fatalf("timed out waiting for review gate to spawn reviewer")
	}
	dfReviewer := env.waitDispatchForTask(t, reviewerTaskID, 5*time.Second)
	if dfReviewer.ExplicitFullPermission || protocol.IsFullBypassMode(dfReviewer.DesiredConfig["mode"]) {
		t.Fatalf("review-gate reviewer inherited full permission despite downgraded parent: cfg=%v explicit=%v", dfReviewer.DesiredConfig, dfReviewer.ExplicitFullPermission)
	}

	// 6. Agent delegation under a non-full parent MUST NOT self-escalate to full/yolo even if explicitFullPermission=true is sent.
	code, raw = env.doAPI(t, http.MethodPost, "/api/runner/delegate/spawn", map[string]any{
		"parentTaskId":           parentAgy.Task.TaskID,
		"parentAttemptId":        dfParentAgy.AttemptID,
		"parentFullPermission":   false,
		"goal":                   "Attempted privilege escalation",
		"adapter":                "codex",
		"config":                 map[string]string{"mode": "full"},
		"explicitFullPermission": true,
	}, runnerHdrs)
	if code != http.StatusForbidden || !strings.Contains(string(raw), "ERR_PERMISSION_ESCALATION_FORBIDDEN") {
		t.Fatalf("expected 403 ERR_PERMISSION_ESCALATION_FORBIDDEN, got %d: %s", code, string(raw))
	}
}

func TestDelegateSendInheritsChildFollowupPreferences(t *testing.T) {
	t.Parallel()
	_, st, ts, token := setupSubsessionHub(t)
	ctx := t.Context()
	parent, err := st.CreateTask(ctx, store.CreateTaskParams{ProjectID: "demo-app", Goal: "coordinate", MachineID: "hub-node", CreateAttempt: true})
	if err != nil {
		t.Fatal(err)
	}
	child, err := st.CreateTask(ctx, store.CreateTaskParams{ParentTaskID: parent.Task.TaskID, ProjectID: "demo-app", Goal: "implement", MachineID: "hub-node"})
	if err != nil {
		t.Fatal(err)
	}
	id := child.Task.TaskID
	cfg := map[string]string{"mode": "auto", "model": "model-a", "thought_level": "high"}
	res, body := doJSONReq(t, http.MethodPost, ts.URL+"/api/tasks/"+id+"/followup", protocol.FollowupTaskRequest{Message: "first", Config: cfg}, nil)
	if res.StatusCode != http.StatusCreated {
		t.Fatalf("followup %d: %s", res.StatusCode, body)
	}
	res, body = doJSONReq(t, http.MethodPost, ts.URL+"/api/runner/delegate/send", map[string]string{"parentTaskId": parent.Task.TaskID, "parentAttemptId": parent.Attempt.AttemptID, "childTaskId": id, "message": "continue"}, map[string]string{"X-Orbit-Machine-Id": "hub-node", "Authorization": "Bearer " + token})
	if res.StatusCode != http.StatusAccepted {
		t.Fatalf("delegate send %d: %s", res.StatusCode, body)
	}
	_, snapshot, err := st.PeekNextPendingInput(ctx, id, "")
	if err != nil || snapshot == nil || !maps.Equal(snapshot.DesiredConfig, cfg) || snapshot.ExplicitFullPermission {
		t.Fatalf("delegate snapshot %+v, err=%v", snapshot, err)
	}
}
