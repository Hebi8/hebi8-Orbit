package hub

import (
	"context"
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

func TestSubscribedWakeupSelectionExclusionsAndBudgetCap(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// 1. Subscribed wakeup & hebi8_patrol directives MUST stay concise (<= 280 chars), share identical inner body, and omit Done.
	swDir := buildTurnPresenceDirectiveForMode(protocol.TurnPresenceSubscribedWakeup)
	patDir := buildTurnPresenceDirectiveForMode(protocol.TurnPresenceHebi8Patrol)
	for _, d := range []struct {
		mode string
		dir  string
	}{
		{protocol.TurnPresenceSubscribedWakeup, swDir},
		{protocol.TurnPresenceHebi8Patrol, patDir},
	} {
		if len(d.dir) == 0 || len(d.dir) > 280 {
			t.Fatalf("%s directive length = %d (want 1..280): %s", d.mode, len(d.dir), d.dir)
		}
		if !strings.Contains(d.dir, `<turn_presence mode="`+d.mode+`">`) || strings.Contains(d.dir, "Done.") {
			t.Fatalf("unexpected %s directive: %s", d.mode, d.dir)
		}
	}
	swInner := strings.TrimSuffix(strings.TrimPrefix(swDir, `<turn_presence mode="subscribed_wakeup">`), `</turn_presence>`)
	patInner := strings.TrimSuffix(strings.TrimPrefix(patDir, `<turn_presence mode="hebi8_patrol">`), `</turn_presence>`)
	if swInner != patInner {
		t.Fatalf("subscribed_wakeup and hebi8_patrol inner directive diverged:\nsw=%s\npat=%s", swInner, patInner)
	}

	// 2. maxTurnPresenceReserveUnits MUST cover every single turn presence mode.
	reserve := maxTurnPresenceReserveUnits()
	for _, mode := range []string{
		protocol.TurnPresenceHumanPresent,
		protocol.TurnPresenceSubscribedWakeup,
		protocol.TurnPresenceUnattended,
		protocol.TurnPresenceHebi8Human,
		protocol.TurnPresenceHebi8Patrol,
	} {
		need := EstimateContextUnits(buildTurnPresenceDirectiveForMode(mode)+"\n\n") + 1
		if reserve < need {
			t.Fatalf("maxTurnPresenceReserveUnits()=%d < mode %q need=%d", reserve, mode, need)
		}
	}

	dataDir := t.TempDir()
	cfgDir := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(dataDir, "orbit.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	hubCfg := protocol.DefaultHubConfig()
	hubCfg.DataDir = dataDir
	hubCfg.ConfigDir = cfgDir
	hubCfg.DevOpen = true
	srv, err := NewServer(ctx, ServerOptions{HubConfig: hubCfg, Store: st})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Shutdown()

	now := time.Now().UnixMilli()
	if _, err := st.WriteDB().ExecContext(ctx, `
		INSERT INTO projects (project_id, display_name, repo_identity, default_branch, mirror_bare_path, config_json, archived, updated_at)
		VALUES ('demo-app', 'demo-app', 'folder:demo-app', 'main', '', '{}', 0, ?)
	`, now); err != nil {
		t.Fatal(err)
	}
	if _, err := st.WriteDB().ExecContext(ctx, `
		INSERT INTO machines (machine_id, transport_mode, status, capabilities_json, resources_json, adapters_json, updated_at)
		VALUES ('hub-node', 'local_ws', 'online', '["primary-dev"]', '{}', '["agy"]', ?)
	`, now); err != nil {
		t.Fatal(err)
	}
	proj, err := st.GetProject(ctx, "demo-app")
	if err != nil {
		t.Fatal(err)
	}

	// Create top-level subscribed parent task.
	parent, err := st.CreateTask(ctx, store.CreateTaskParams{
		ProjectID:     "demo-app",
		Title:         "Parent Session",
		Goal:          "Run checks",
		MachineID:     "hub-node",
		Adapter:       protocol.AdapterAgy,
		CreatedBy:     protocol.TaskCreatedByHuman,
		ActorKind:     protocol.ActorHuman,
		CreateAttempt: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.failUndispatchedAttemptDetached(ctx, parent.Attempt.AttemptID, "TEST_DONE", "done"); err != nil {
		t.Fatal(err)
	}

	// Child session manually subscribed:
	noNotify := false
	child, err := st.CreateTask(ctx, store.CreateTaskParams{
		ProjectID:            "demo-app",
		ParentTaskID:         parent.Task.TaskID,
		DelegatedByAttemptID: parent.Attempt.AttemptID,
		DelegatedRole:        "worker",
		NotifyParentOnFinish: &noNotify,
		Title:                "Worker Child",
		Goal:                 "Implement feature",
		MachineID:            "hub-node",
		Adapter:              protocol.AdapterAgy,
		CreatedBy:            protocol.TaskCreatedByHuman,
		ActorKind:            protocol.ActorAgent,
		ActorID:              "agent",
		CreateAttempt:        true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.SetTaskHumanSubscription(ctx, child.Task.TaskID, true, "human"); err != nil {
		t.Fatal(err)
	}

	// Exclusion A: Child initial attempt (even if subscribed) MUST stay unattended.
	dfChildInit, err := srv.buildAttemptDispatchFrame(ctx, *child.Attempt, proj, protocol.ProjectAnchorConfig{}, "", 0, parent.Task.TaskID, "worker")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(dfChildInit.Prompt, `<turn_presence mode="unattended">`) {
		t.Fatalf("child initial attempt must stay unattended even when subscribed, got:\n%s", dfChildInit.Prompt)
	}
	if err := srv.failUndispatchedAttemptDetached(ctx, child.Attempt.AttemptID, "TEST_DONE", "done"); err != nil {
		t.Fatal(err)
	}

	// Exclusion B: Review Gate system-driven attempt on subscribed child MUST stay unattended.
	_, rgAtt, _, err := st.CreateNextAttempt(ctx, store.CreateNextAttemptParams{
		TaskID:      child.Task.TaskID,
		MachineID:   "hub-node",
		Adapter:     protocol.AdapterAgy,
		TriggerKind: protocol.TriggerFollowup,
		Prompt:      "[Bus Wakeup · timer]\nRevision round",
		TriggerPayload: map[string]any{
			"busWakeReason":            "timer",
			"reviewGateReviewerTaskId": "tsk_rev",
		},
		ActorKind: protocol.ActorSystem,
		ActorID:   "review_gate:tsk_rev",
	})
	if err != nil {
		t.Fatal(err)
	}
	dfRG, err := srv.buildAttemptDispatchFrame(ctx, rgAtt, proj, protocol.ProjectAnchorConfig{}, "", 0, parent.Task.TaskID, "worker")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(dfRG.Prompt, `<turn_presence mode="unattended">`) {
		t.Fatalf("review_gate attempt must stay unattended, got:\n%s", dfRG.Prompt)
	}
	if err := srv.failUndispatchedAttemptDetached(ctx, rgAtt.AttemptID, "TEST_DONE", "done"); err != nil {
		t.Fatal(err)
	}

	// Exclusion C: Explicit delegated parent/sibling followup on subscribed child MUST stay unattended.
	_, delAtt, _, err := st.CreateNextAttempt(ctx, store.CreateNextAttemptParams{
		TaskID:      child.Task.TaskID,
		MachineID:   "hub-node",
		Adapter:     protocol.AdapterAgy,
		TriggerKind: protocol.TriggerFollowup,
		Prompt:      "[Bus Wakeup · direct_message]\nPlease revise API",
		TriggerPayload: map[string]any{
			"busWakeReason":       "direct_message",
			"delegatedFromTaskId": parent.Task.TaskID,
			"delegatedRelation":   "parent",
		},
		ActorKind: protocol.ActorAgent,
		ActorID:   "agent",
	})
	if err != nil {
		t.Fatal(err)
	}
	dfDel, err := srv.buildAttemptDispatchFrame(ctx, delAtt, proj, protocol.ProjectAnchorConfig{}, "", 0, parent.Task.TaskID, "worker")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(dfDel.Prompt, `<turn_presence mode="unattended">`) {
		t.Fatalf("explicitly delegated attempt must stay unattended, got:\n%s", dfDel.Prompt)
	}

	// Eligible subscribed_wakeup: Parent receiving child_result while subscribed -> subscribed_wakeup!
	_, crAtt, _, err := st.CreateNextAttempt(ctx, store.CreateNextAttemptParams{
		TaskID:      parent.Task.TaskID,
		MachineID:   "hub-node",
		Adapter:     protocol.AdapterAgy,
		TriggerKind: protocol.TriggerChildResult,
		Prompt:      "Child completed",
		ActorKind:   protocol.ActorSystem,
		ActorID:     "system",
	})
	if err != nil {
		t.Fatal(err)
	}
	dfCR, err := srv.buildAttemptDispatchFrame(ctx, crAtt, proj, protocol.ProjectAnchorConfig{}, "", 0, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(dfCR.Prompt, `<turn_presence mode="subscribed_wakeup">`) {
		t.Fatalf("expected subscribed_wakeup on subscribed parent child_result, got:\n%s", dfCR.Prompt)
	}

	// Budget check: Heavy session recovery opening + turn_presence directive MUST stay <= WorkingViewMaxTotalUnits (5000).
	heavyGoal := strings.Repeat("Investigate cross-machine build artifacts and verify deterministic cache signatures. ", 80)
	if _, err := st.WriteDB().ExecContext(ctx, `UPDATE tasks SET goal = ? WHERE task_id = ?`, heavyGoal, parent.Task.TaskID); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 6; i++ {
		if _, err := st.SubmitFollowupAtomic(ctx, store.SubmitFollowupParams{
			TaskID:          parent.Task.TaskID,
			Body:            strings.Repeat("Keep strict SQLite single-writer WAL and pure Go constraints across rebuilds. ", 8),
			Mode:            protocol.FollowupModeQueue,
			Source:          protocol.PendingSourceHuman,
			MachineID:       "hub-node",
			Adapter:         protocol.AdapterAgy,
			ActorKind:       protocol.ActorHuman,
			ActorID:         "human",
			InputProvenance: protocol.InputProvenanceHumanDirect,
		}); err != nil {
			t.Fatal(err)
		}
	}
	for _, mode := range []string{
		protocol.TurnPresenceHumanPresent,
		protocol.TurnPresenceSubscribedWakeup,
		protocol.TurnPresenceUnattended,
		protocol.TurnPresenceHebi8Patrol,
	} {
		tp := buildTurnPresenceDirectiveForMode(mode)
		rawMsg := "Continue monitoring CI"
		decorated := tp + "\n\n" + rawMsg
		prompt, err := srv.buildSessionRecoveryPrompt(ctx, store.AttemptRecord{
			AttemptView: protocol.AttemptView{
				AttemptID: "att_budget_check",
				TaskID:    parent.Task.TaskID,
				Adapter:   protocol.AdapterAgy,
			},
		}, "", decorated, rawMsg, tp, "", "resume_fallback", store.SessionRecovery{})
		if err != nil {
			t.Fatalf("buildSessionRecoveryPrompt(%s): %v", mode, err)
		}
		envelope := strings.TrimSuffix(prompt, rawMsg)
		if units := EstimateContextUnits(envelope); units > WorkingViewMaxTotalUnits {
			t.Fatalf("session recovery + %s exceeded WorkingViewMaxTotalUnits (%d): got %d", mode, WorkingViewMaxTotalUnits, units)
		}
	}
}

func TestReviewGateInheritsWorkerDelegatedByAttemptIDAndFallsBackToParent(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newTransportHub(t)

	now := time.Now().UnixMilli()
	if _, err := s.store.WriteDB().ExecContext(ctx, `
		INSERT INTO projects (project_id, display_name, repo_identity, default_branch, mirror_bare_path, config_json, archived, updated_at)
		VALUES ('demo-app', 'demo-app', 'folder:demo-app', 'main', '', '{}', 0, ?)
	`, now); err != nil {
		t.Fatal(err)
	}
	if _, err := s.store.WriteDB().ExecContext(ctx, `
		INSERT INTO machines (machine_id, transport_mode, status, capabilities_json, resources_json, adapters_json, updated_at)
		VALUES ('hub-node', 'local_ws', 'online', '["primary-dev"]', '{}', '["agy"]', ?)
	`, now); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	s.machines.Machines["hub-node"] = protocol.MachineConfig{
		Transport:    protocol.TransportLocalWS,
		Capabilities: []string{"primary-dev"},
		Adapters: map[string]protocol.AdapterConfig{
			string(protocol.AdapterAgy): {Bin: "agy"},
		},
	}
	s.projects.Projects["demo-app"] = protocol.ProjectConfig{
		DisplayName:       "demo-app",
		RepoIdentity:      "folder:demo-app",
		DefaultCapability: "primary-dev",
		DefaultAdapter:    protocol.AdapterAgy,
		Anchors: map[string]protocol.ProjectAnchorConfig{
			"primary-dev": {Machine: "hub-node", RepoPath: t.TempDir()},
		},
	}
	s.mu.Unlock()

	parent, err := s.store.CreateTask(ctx, store.CreateTaskParams{
		ProjectID:          "demo-app",
		Title:              "Parent Task",
		Goal:               "Spawn reviewed workers",
		RequiredCapability: "primary-dev",
		Adapter:            protocol.AdapterAgy,
		MachineID:          "hub-node",
		Isolation:          protocol.IsolationInPlace,
		CreatedBy:          protocol.TaskCreatedByHuman,
		CreateAttempt:      true,
	})
	if err != nil {
		t.Fatal(err)
	}
	parentAtt1 := parent.Attempt.AttemptID

	runCase := func(name, workerDelegatedBy, wantReviewerAnchor string) {
		t.Helper()
		worker, err := s.store.CreateTask(ctx, store.CreateTaskParams{
			ProjectID:            "demo-app",
			ParentTaskID:         parent.Task.TaskID,
			DelegatedByAttemptID: workerDelegatedBy,
			DelegatedRole:        "worker",
			Title:                "Worker " + name,
			Goal:                 "Build " + name,
			RequiredCapability:   "primary-dev",
			Adapter:              protocol.AdapterAgy,
			MachineID:            "hub-node",
			Isolation:            protocol.IsolationInPlace,
			CreatedBy:            protocol.TaskCreatedByHuman,
			CreateAttempt:        true,
			ReviewGate: &protocol.ReviewGateSpec{
				Adapter:   protocol.AdapterAgy,
				MaxRounds: 2,
				Rubric:    "Check logic",
			},
		})
		if err != nil {
			t.Fatalf("%s create worker: %v", name, err)
		}
		if _, err := s.store.IngestOutboxBatch(ctx, "hub-node", "ri_1", protocol.AttemptOutboxBatchFrame{
			AttemptID:  worker.Attempt.AttemptID,
			LeaseToken: worker.Attempt.LeaseToken,
			Items: []protocol.OutboxItem{{
				OutboxSeq: 1,
				EventID:   "evt_rg_fin_" + name,
				FrameType: protocol.OutboxFrameState,
				TS:        now + 50,
				Payload:   map[string]any{"state": string(protocol.AttemptSucceeded), "stopReason": "end_turn"},
			}},
		}); err != nil {
			t.Fatalf("%s finish worker: %v", name, err)
		}
		gate, transitioned, err := s.store.BeginReviewGateRound(ctx, worker.Task.TaskID, worker.Attempt.AttemptID)
		if err != nil || !transitioned {
			t.Fatalf("%s BeginReviewGateRound: transitioned=%v err=%v", name, transitioned, err)
		}
		s.executeReviewGatePendingStep(ctx, gate)

		updatedGate, found, err := s.store.GetReviewGateByWorker(ctx, worker.Task.TaskID)
		if err != nil || !found || updatedGate.ReviewerTaskID == "" {
			t.Fatalf("%s expected spawned reviewer, gate=%+v found=%v err=%v", name, updatedGate, found, err)
		}
		revTask, err := s.store.GetTask(ctx, updatedGate.ReviewerTaskID)
		if err != nil {
			t.Fatalf("%s GetTask reviewer: %v", name, err)
		}
		if revTask.DelegatedByAttemptID != wantReviewerAnchor {
			t.Fatalf("%s reviewer.DelegatedByAttemptID = %q, want %q", name, revTask.DelegatedByAttemptID, wantReviewerAnchor)
		}
		_ = http.StatusOK
		_ = json.Valid
	}

	// Case 1: Worker has explicit DelegatedByAttemptID -> Reviewer inherits exact same attemptId.
	runCase("explicit", parentAtt1, parentAtt1)

	// Case 2: Worker lacks DelegatedByAttemptID -> Reviewer falls back to Parent's latest attemptId.
	runCase("fallback", "", parentAtt1)
}
