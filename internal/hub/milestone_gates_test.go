package hub_test

import (
	"context"
	"encoding/json"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/hub"
	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

func TestMilestoneWakeGateSuppressesSingleReturnButNotFailure(t *testing.T) {
	t.Parallel()
	env := setupBusHubEnv(t)
	ctx := context.Background()

	// Create parent task.
	code, raw := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", map[string]any{
		"title":   "Milestone Coordinator",
		"goal":    "Wait only for combined milestone completion",
		"adapter": "agy",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create parent = %d: %s", code, string(raw))
	}
	var parent protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &parent)
	parentID := parent.Task.TaskID
	dfParent := env.waitDispatchForTask(t, parentID, 5*time.Second)

	// Spawn worker A and worker B (normal settlePolicy="immediate", no barrierGroup), plus worker C for failure check.
	spawnWorker := func(title string) (string, protocol.AttemptDispatchFrame) {
		c, r := env.doRunnerDelegate(t, "spawn", map[string]any{
			"parentTaskId":    parentID,
			"parentAttemptId": dfParent.AttemptID,
			"title":           title,
			"goal":            "Execute step",
			"adapter":         "agy",
		})
		if c != http.StatusCreated {
			t.Fatalf("spawn %s = %d: %s", title, c, string(r))
		}
		var resp protocol.CreateTaskResponse
		_ = json.Unmarshal(r, &resp)
		return resp.Task.TaskID, env.waitDispatchForTask(t, resp.Task.TaskID, 5*time.Second)
	}

	workerAID, dfA := spawnWorker("Worker A")
	workerBID, dfB := spawnWorker("Worker B")
	workerCID, dfC := spawnWorker("Worker C")
	env.finishAttempt(t, dfParent, protocol.AttemptSucceeded)

	// Arm a Milestone WakeGate ("只在里程碑唤醒") covering Worker A + Worker B, and another covering Worker C + dummy.
	code, raw = env.doAPI(t, http.MethodPost, "/api/v1/bus/gates", map[string]any{
		"target_mailbox": "task:" + parentID,
		"title":          "里程碑唤醒 · A+B",
		"required_facts": []string{
			"task:" + workerAID + "=succeeded",
			"task:" + workerBID + "=succeeded",
		},
		"wake_prompt": "里程碑 A+B 已全部就绪，请汇总。",
		"meta": map[string]any{
			"milestone_preset":       true,
			"suppress_single_return": true,
		},
	}, nil)
	if code != http.StatusCreated && code != http.StatusOK {
		t.Fatalf("create milestone wake gate AB = %d: %s", code, string(raw))
	}

	code, raw = env.doAPI(t, http.MethodPost, "/api/v1/bus/gates", map[string]any{
		"target_mailbox": "task:" + parentID,
		"title":          "里程碑唤醒 · C+Pending",
		"required_facts": []string{
			"task:" + workerCID + "=succeeded",
			"custom:manual_signoff=ready",
		},
		"wake_prompt": "里程碑 C 已就绪。",
		"meta": map[string]any{
			"milestone_preset":       true,
			"suppress_single_return": true,
		},
	}, nil)
	if code != http.StatusCreated && code != http.StatusOK {
		t.Fatalf("create milestone wake gate C = %d: %s", code, string(raw))
	}

	// 1. Worker A succeeds alone -> single-return parent wakeup MUST be suppressed (parent stays at 1 attempt)!
	env.finishAttempt(t, dfA, protocol.AttemptSucceeded)
	time.Sleep(450 * time.Millisecond)
	tlMid, err := env.st.GetTaskTimeline(ctx, parentID, 0, false)
	if err != nil {
		t.Fatalf("GetTaskTimeline mid: %v", err)
	}
	if len(tlMid.Attempts) != 1 || tlMid.Task.ActiveAttemptID != "" {
		t.Fatalf("expected parent to remain un-woken when only Worker A succeeded under milestone gate, got attempts=%d active=%q", len(tlMid.Attempts), tlMid.Task.ActiveAttemptID)
	}

	// 2. Worker B succeeds -> Milestone WakeGate A+B is now fully satisfied and wakes parent ONCE!
	env.finishAttempt(t, dfB, protocol.AttemptSucceeded)
	dfMilestone := env.waitDispatchForTask(t, parentID, 5*time.Second)
	env.finishAttempt(t, dfMilestone, protocol.AttemptSucceeded)

	// Confirm no duplicate extra attempt was queued after milestone wake settled.
	time.Sleep(350 * time.Millisecond)
	tlAfterAB, err := env.st.GetTaskTimeline(ctx, parentID, 0, false)
	if err != nil {
		t.Fatalf("GetTaskTimeline after AB: %v", err)
	}
	if len(tlAfterAB.Attempts) != 2 {
		t.Fatalf("expected exactly 2 parent attempts (initial + 1 milestone wakeup), got %d", len(tlAfterAB.Attempts))
	}

	// 3. Worker C FAILS -> failure notification MUST NOT be suppressed by milestone gate and wakes parent immediately!
	env.finishAttempt(t, dfC, protocol.AttemptFailed)
	dfFailWake := env.waitDispatchForTask(t, parentID, 5*time.Second)
	env.finishAttempt(t, dfFailWake, protocol.AttemptSucceeded)
}

func TestTriggeredMilestoneDoesNotSuppressLaterFollowup(t *testing.T) {
	t.Parallel()
	env := setupBusHubEnv(t)

	code, raw := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", map[string]any{
		"title":   "Post-Milestone Parent",
		"goal":    "Receive followups after milestone fires",
		"adapter": "agy",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create parent = %d: %s", code, string(raw))
	}
	var parentResp protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &parentResp)
	parentID := parentResp.Task.TaskID
	dfParent := env.waitDispatchForTask(t, parentID, 5*time.Second)

	spawnChild := func(title string) (string, protocol.AttemptDispatchFrame) {
		c, r := env.doRunnerDelegate(t, "spawn", map[string]any{
			"parentTaskId":    parentID,
			"parentAttemptId": dfParent.AttemptID,
			"title":           title,
			"goal":            "Run milestone subtask",
			"adapter":         "agy",
		})
		if c != http.StatusCreated {
			t.Fatalf("spawn %s = %d: %s", title, c, string(r))
		}
		var cr protocol.CreateTaskResponse
		_ = json.Unmarshal(r, &cr)
		return cr.Task.TaskID, env.waitDispatchForTask(t, cr.Task.TaskID, 5*time.Second)
	}
	childAID, dfA1 := spawnChild("Subtask A")
	childBID, dfB1 := spawnChild("Subtask B")
	env.finishAttempt(t, dfParent, protocol.AttemptSucceeded)

	code, raw = env.doAPI(t, http.MethodPost, "/api/v1/bus/gates", map[string]any{
		"target_mailbox": "task:" + parentID,
		"title":          "Milestone A+B",
		"required_facts": []string{
			"task:" + childAID + "=succeeded",
			"task:" + childBID + "=succeeded",
		},
		"wake_prompt": "A+B milestone reached.",
		"meta": map[string]any{
			"milestone_preset":       true,
			"suppress_single_return": true,
		},
	}, nil)
	if code != http.StatusCreated && code != http.StatusOK {
		t.Fatalf("create gate = %d: %s", code, string(raw))
	}

	env.finishAttempt(t, dfA1, protocol.AttemptSucceeded)
	env.finishAttempt(t, dfB1, protocol.AttemptSucceeded)
	dfParentMilestone := env.waitDispatchForTask(t, parentID, 5*time.Second)
	env.finishAttempt(t, dfParentMilestone, protocol.AttemptSucceeded)

	// Now send a NEW followup on Subtask A after the milestone gate already triggered:
	// Parent MUST receive normal child_result wakeup for Subtask A's new attempt!
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+childAID+"/followup", map[string]any{
		"message": "执行里程碑之后的追加修复",
		"mode":    "queue",
	}, nil)
	if code != http.StatusOK && code != http.StatusCreated && code != http.StatusAccepted {
		t.Fatalf("followup on child A = %d: %s", code, string(raw))
	}
	dfA2 := env.waitDispatchForTask(t, childAID, 5*time.Second)
	env.finishAttempt(t, dfA2, protocol.AttemptSucceeded)
	dfParentPostMilestone := env.waitDispatchForTask(t, parentID, 5*time.Second)
	env.finishAttempt(t, dfParentPostMilestone, protocol.AttemptSucceeded)
}

func TestMilestoneBacklogBeforeArmingAndBusDeferral(t *testing.T) {
	t.Parallel()
	env := setupBusHubEnv(t)
	ctx := context.Background()
	code, raw := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", map[string]any{
		"title":   "R2 Milestone Parent",
		"goal":    "Never suppress pre-arm backlog or double-wake on disabled bus",
		"adapter": "agy",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create parent = %d: %s", code, string(raw))
	}
	var pResp protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &pResp)
	parentID := pResp.Task.TaskID
	dfParent := env.waitDispatchForTask(t, parentID, 5*time.Second)

	cPre, rPre := env.doRunnerDelegate(t, "spawn", map[string]any{
		"parentTaskId":    parentID,
		"parentAttemptId": dfParent.AttemptID,
		"title":           "Pre-Arm Child",
		"goal":            "Finish before gate exists",
		"adapter":         "agy",
		"settlePolicy":    "immediate",
	})
	if cPre != http.StatusCreated {
		t.Fatalf("spawn pre-arm child = %d: %s", cPre, string(rPre))
	}
	var cPreResp protocol.CreateTaskResponse
	_ = json.Unmarshal(rPre, &cPreResp)
	childID := cPreResp.Task.TaskID
	dfChildPre := env.waitDispatchForTask(t, childID, 5*time.Second)

	cPost, rPost := env.doRunnerDelegate(t, "spawn", map[string]any{
		"parentTaskId":    parentID,
		"parentAttemptId": dfParent.AttemptID,
		"title":           "Post-Arm Worker Child",
		"goal":            "Finish after gate is armed",
		"adapter":         "agy",
		"settlePolicy":    "immediate",
	})
	if cPost != http.StatusCreated {
		t.Fatalf("spawn post-arm worker child = %d: %s", cPost, string(rPost))
	}
	var cPostResp protocol.CreateTaskResponse
	_ = json.Unmarshal(rPost, &cPostResp)
	postChildID := cPostResp.Task.TaskID
	dfChildPost := env.waitDispatchForTask(t, postChildID, 5*time.Second)

	// Put parent into needs_verification so dfChildPre's notification remains status='pending' in retry backlog!
	env.finishAttempt(t, dfParent, protocol.AttemptNeedsVerification)
	waitAttemptTerminalLocal(t, env.st, dfParent.AttemptID)

	// ChildPre finishes and settles terminal facts BEFORE any milestone gate exists,
	// while its child_parent_notifications row stays status='pending' awaiting parent verification!
	env.finishAttempt(t, dfChildPre, protocol.AttemptSucceeded)
	waitForCondition(t, 5*time.Second, "pre-arm child wave2_settled=1 and pending notification", func() bool {
		var settled int
		var st string
		e1 := env.st.ReadDB().QueryRowContext(ctx, `SELECT wave2_settled FROM attempts WHERE attempt_id = ?`, dfChildPre.AttemptID).Scan(&settled)
		e2 := env.st.ReadDB().QueryRowContext(ctx, `SELECT status FROM child_parent_notifications WHERE child_attempt_id = ?`, dfChildPre.AttemptID).Scan(&st)
		return e1 == nil && settled == 1 && e2 == nil && st == "pending"
	})

	// Now arm a milestone gate requiring BOTH task:<childID>=succeeded (already settled pre-arm!)
	// AND task:<postChildID>=succeeded + custom:extra=ok!
	time.Sleep(5 * time.Millisecond)
	code, raw = env.doAPI(t, http.MethodPost, "/api/v1/bus/gates", map[string]any{
		"target_mailbox": "task:" + parentID,
		"title":          "Late-Armed Milestone",
		"required_facts": []string{
			"task:" + childID + "=succeeded",
			"task:" + postChildID + "=succeeded",
			"custom:extra=ok",
		},
		"wake_prompt": "Late milestone complete.",
		"meta": map[string]any{
			"milestone_preset":       true,
			"suppress_single_return": true,
		},
	}, nil)
	if code != http.StatusCreated && code != http.StatusOK {
		t.Fatalf("create late gate = %d: %s", code, string(raw))
	}

	// Pre-arm attempt dfChildPre MUST NOT be suppressed while the late gate is armed!
	if gid, sup, sErr := env.st.ShouldSuppressSingleReturnByWakeGate(ctx, childID, parentID, dfChildPre.AttemptID); sErr != nil || sup {
		t.Fatalf("expected pre-arm attempt %s NOT to be suppressed by late armed gate %s, got sup=%v err=%v", dfChildPre.AttemptID, gid, sup, sErr)
	}

	// Human verifies parent -> clears needs_verification and drains pre-arm child notification WHILE late gate is armed!
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+parentID+"/followup", protocol.FollowupTaskRequest{
		Message:           "Site verified, resume",
		Mode:              protocol.FollowupModeQueue,
		VerifiedSite:      true,
		VerifiedAttemptID: dfParent.AttemptID,
	}, nil)
	if code != http.StatusCreated && code != http.StatusOK {
		t.Fatalf("verify parent = %d: %s", code, string(raw))
	}
	dfParentVerified := env.waitDispatchForTask(t, parentID, 5*time.Second)
	env.finishAttempt(t, dfParentVerified, protocol.AttemptSucceeded)
	waitAttemptTerminalLocal(t, env.st, dfParentVerified.AttemptID)
	_, _ = env.st.WriteDB().ExecContext(ctx, `UPDATE child_parent_notifications SET next_retry_at = 0 WHERE child_attempt_id = ?`, dfChildPre.AttemptID)
	env.srv.ProcessPendingChildNotifications(ctx)
	dfPreWake := env.waitDispatchForTask(t, parentID, 5*time.Second)
	env.finishAttempt(t, dfPreWake, protocol.AttemptSucceeded)
	waitAttemptTerminalLocal(t, env.st, dfPreWake.AttemptID)

	// Now finish post-arm worker dfChildPost while gate IS armed -> covered_attempts_json records dfChildPost and suppresses single return!
	env.finishAttempt(t, dfChildPost, protocol.AttemptSucceeded)
	waitForCondition(t, 5*time.Second, "post-arm child wave2_settled=1 and silent delivery settled", func() bool {
		var settled int
		var st string
		e1 := env.st.ReadDB().QueryRowContext(ctx, `SELECT wave2_settled FROM attempts WHERE attempt_id = ?`, dfChildPost.AttemptID).Scan(&settled)
		e2 := env.st.ReadDB().QueryRowContext(ctx, `SELECT status FROM child_parent_notifications WHERE child_attempt_id = ?`, dfChildPost.AttemptID).Scan(&st)
		return e1 == nil && settled == 1 && e2 == nil && st == "skipped"
	})

	// Re-arm dfChildPost's child_parent_notification to 'pending' while temporarily locking out env.srv's
	// 200ms maintenance drain (or on a cloned DB) so env.srv (bus-enabled) does not race with noBusSrv!
	noBusDir := shortTestDir(t, "h8onobus*")
	noBusDB := filepath.Join(noBusDir, "nobus.db")
	if _, err := env.st.WriteDB().ExecContext(ctx, `VACUUM INTO ?`, noBusDB); err != nil {
		t.Fatalf("VACUUM INTO nobus.db: %v", err)
	}
	noBusSt, err := store.Open(ctx, noBusDB)
	if err != nil {
		t.Fatalf("open nobus.db: %v", err)
	}
	t.Cleanup(func() { _ = noBusSt.Close() })
	_, err = noBusSt.WriteDB().ExecContext(ctx, `
		UPDATE child_parent_notifications SET status = 'pending', next_retry_at = 0, last_error = '' WHERE child_attempt_id = ?
	`, dfChildPost.AttemptID)
	if err != nil {
		t.Fatalf("reset child_parent_notification to pending: %v", err)
	}
	noBusCfg := protocol.DefaultHubConfig()
	noBusCfg.ListenAddr = "127.0.0.1:0"
	noBusCfg.DataDir = noBusDir
	noBusCfg.ConfigDir = noBusDir
	noBusSrv, err := hub.NewServer(ctx, hub.ServerOptions{
		Store:     noBusSt,
		HubConfig: noBusCfg,
		BusBin:    "",
	})
	if err != nil {
		t.Fatalf("NewServer(noBus): %v", err)
	}
	noBusSrv.ProcessPendingChildNotifications(ctx)

	// While bus is disabled, suppressed single delivery MUST defer (parent MUST NOT receive ordinary followup wakeup!).
	tlDisabledBus, err := noBusSt.GetTaskTimeline(ctx, parentID, 0, false)
	if err != nil {
		t.Fatalf("GetTaskTimeline disabled bus: %v", err)
	}
	if len(tlDisabledBus.Attempts) != 3 || tlDisabledBus.Task.ActiveAttemptID != "" {
		t.Fatalf("expected suppressed delivery to defer while bus disabled (parent attempts=3), got attempts=%d active=%q", len(tlDisabledBus.Attempts), tlDisabledBus.Task.ActiveAttemptID)
	}
	var notifState string
	if err := noBusSt.ReadDB().QueryRowContext(ctx, `SELECT status FROM child_parent_notifications WHERE child_attempt_id = ?`, dfChildPost.AttemptID).Scan(&notifState); err != nil || notifState != "pending" {
		t.Fatalf("expected child_parent_notification to stay pending while bus disabled, got %q err=%v", notifState, err)
	}
	// Even after dfChildPost covered the gate, pre-arm dfChildPre STILL evaluates suppress=false!
	if _, sup, sErr := env.st.ShouldSuppressSingleReturnByWakeGate(ctx, childID, parentID, dfChildPre.AttemptID); sErr != nil || sup {
		t.Fatalf("expected pre-arm attempt to stay unsuppressed even after later attempt covered gate")
	}
	if _, sup, sErr := env.st.ShouldSuppressSingleReturnByWakeGate(ctx, postChildID, parentID, dfChildPost.AttemptID); sErr != nil || !sup {
		t.Fatalf("expected post-arm covered attempt to evaluate suppress=true, got sup=%v err=%v", sup, sErr)
	}
}

func TestMilestoneGatesTopLevelDelegation(t *testing.T) {
	t.Parallel()
	env := setupMultiProjectBus(t)
	ctx := context.Background()

	// 1. Top-level delegation returns honor armed milestone WakeGates (no premature wakeup before gate triggers).
	code, raw := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title:   "Delegator",
		Goal:    "Coordinate delegated milestone",
		Adapter: protocol.AdapterAgy,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create delegator = %d: %s", code, string(raw))
	}
	var rootResp protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &rootResp)
	rootID := rootResp.Task.TaskID
	dfRoot := env.waitDispatchForTask(t, rootID, 5*time.Second)
	env.finishAttempt(t, dfRoot, protocol.AttemptSucceeded)
	waitAttemptTerminalLocal(t, env.st, dfRoot.AttemptID)

	code, raw = env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title:             "Delegated worker",
		Goal:              "Delegated part A",
		Adapter:           protocol.AdapterAgy,
		DelegatedByTaskID: rootID,
		NotifyUpstream:    true,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create delegated A = %d: %s", code, string(raw))
	}
	var delegAResp protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &delegAResp)
	delegAID := delegAResp.Task.TaskID
	dfDelegA := env.waitDispatchForTask(t, delegAID, 5*time.Second)

	// Arm a combined milestone gate requiring delegA + a pending second fact so the gate stays armed when delegA finishes.
	wgDeleg, err := env.st.CreateWakeGate(ctx, store.CreateWakeGateParams{
		TargetMailbox: "task:" + rootID,
		Title:         "R3 Delegation Milestone Gate",
		RequiredFacts: []string{"task:" + delegAID + "=succeeded", "manual:batch_ready=ok"},
		WakePrompt:    "Delegated milestone ready",
		Meta:          json.RawMessage(`{"milestone_preset":true,"suppress_single_return":true}`),
	})
	if err != nil {
		t.Fatalf("CreateWakeGate wgDeleg: %v", err)
	}

	// Finish delegA: delegation edge MUST deliver quietly (no_wake=true) without spawning Attempt #2 on root!
	env.finishAttempt(t, dfDelegA, protocol.AttemptSucceeded)
	waitAttemptTerminalLocal(t, env.st, dfDelegA.AttemptID)
	waitForCondition(t, 5*time.Second, "delegation edge bus_delivered=1", func() bool {
		var deliv int
		e := env.st.ReadDB().QueryRowContext(ctx, `SELECT bus_delivered FROM wakeup_edges WHERE from_task_id = ? AND kind = 'delegation'`, delegAID).Scan(&deliv)
		return e == nil && deliv == 1
	})
	tlRootBeforeGate, err := env.st.GetTaskTimeline(ctx, rootID, 0, false)
	if err != nil {
		t.Fatalf("GetTaskTimeline root before gate: %v", err)
	}
	if len(tlRootBeforeGate.Attempts) != 1 || tlRootBeforeGate.Task.ActiveAttemptID != "" {
		t.Fatalf("expected delegated single return to be suppressed while milestone gate armed (attempts=1), got attempts=%d active=%q", len(tlRootBeforeGate.Attempts), tlRootBeforeGate.Task.ActiveAttemptID)
	}
	if gid, sup, sErr := env.st.ShouldSuppressSingleReturnByWakeGate(ctx, delegAID, rootID, dfDelegA.AttemptID); sErr != nil || !sup || gid != wgDeleg.GateID {
		t.Fatalf("expected dfDelegA covered by %s, got gid=%q sup=%v err=%v", wgDeleg.GateID, gid, sup, sErr)
	}

	// Now signal the second fact -> milestone gate triggers and wakes root (Attempt #2)!
	code, raw = env.doAPI(t, http.MethodPost, "/api/v1/bus/gates/signal", map[string]any{
		"fact":     "manual:batch_ready=ok",
		"evidence": "second fact ready",
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("signal manual fact = %d: %s", code, string(raw))
	}
	dfRootWake := env.waitDispatchForTask(t, rootID, 5*time.Second)
	env.finishAttempt(t, dfRootWake, protocol.AttemptSucceeded)
	waitAttemptTerminalLocal(t, env.st, dfRootWake.AttemptID)
}

func TestMilestoneArmedMidReviewDoesNotCaptureEarlierWork(t *testing.T) {
	t.Parallel()
	env := setupMultiProjectBus(t)
	ctx := context.Background()

	// 1. Top-level delegation returns honor armed milestone WakeGates (no premature wakeup before gate triggers).
	code, raw := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title:   "Delegator",
		Goal:    "Coordinate delegated milestone",
		Adapter: protocol.AdapterAgy,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create delegator = %d: %s", code, string(raw))
	}
	var rootResp protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &rootResp)
	rootID := rootResp.Task.TaskID
	dfRoot := env.waitDispatchForTask(t, rootID, 5*time.Second)
	env.finishAttempt(t, dfRoot, protocol.AttemptSucceeded)
	waitAttemptTerminalLocal(t, env.st, dfRoot.AttemptID)

	// 2. Mid-review arming of a combined milestone gate MUST NOT cover or suppress a pre-arm worker attempt
	// whose task:<worker>=succeeded fact already settled before the gate existed!
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+rootID+"/children", map[string]any{
		"title":        "Reviewed child",
		"goal":         "Finish pre-arm then get reviewed",
		"adapter":      "agy",
		"settlePolicy": "immediate",
		"notifyParent": true,
		"reviewGate": map[string]any{
			"adapter":   "agy",
			"maxRounds": 2,
		},
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("spawn reviewed child = %d: %s", code, string(raw))
	}
	var revChildResp protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &revChildResp)
	revChildID := revChildResp.Task.TaskID
	dfRevChild := env.waitDispatchForTask(t, revChildID, 5*time.Second)

	// Finish worker attempt #1 BEFORE the combined milestone gate is armed, and wait until wave2_settled=1 + reviewer spawned.
	tsW := time.Now().UnixMilli()
	sendRunnerJSON(t, ctx, env.runnerConn, protocol.AttemptOutboxBatchFrame{
		Type:       protocol.RunnerMsgOutboxBatch,
		AttemptID:  dfRevChild.AttemptID,
		LeaseToken: dfRevChild.LeaseToken,
		Items: []protocol.OutboxItem{
			{
				OutboxSeq: 1,
				EventID:   "evt_r3_w_run_" + dfRevChild.AttemptID,
				FrameType: protocol.OutboxFrameState,
				Payload:   map[string]any{"state": string(protocol.AttemptRunning), "providerSessionId": "prov_r3_w"},
				TS:        tsW,
			},
			{
				OutboxSeq: 2,
				EventID:   "evt_r3_w_msg_" + dfRevChild.AttemptID,
				FrameType: protocol.OutboxFrameEvents,
				Payload: map[string]any{
					"events": []map[string]any{{
						"eventId":    "evt_r3_w_p_" + dfRevChild.AttemptID,
						"kind":       string(protocol.EventACPMessageBatch),
						"visibility": string(protocol.VisibilityTimeline),
						"actorKind":  string(protocol.ActorAgent),
						"actorId":    "agy",
						"payload":    map[string]any{"role": "assistant", "text": "Pre-arm worker output"},
						"createdAt":  tsW + 1,
					}},
				},
				TS: tsW + 1,
			},
			{
				OutboxSeq: 3,
				EventID:   "evt_r3_w_done_" + dfRevChild.AttemptID,
				FrameType: protocol.OutboxFrameState,
				Payload:   map[string]any{"state": string(protocol.AttemptSucceeded), "stopReason": "end_turn", "completionSource": string(protocol.CompletionPromptEndTurn)},
				TS:        tsW + 2,
			},
		},
	})
	var reviewerTaskID string
	waitForCondition(t, 5*time.Second, "worker completion settled and reviewer spawned", func() bool {
		var settled int
		_ = env.st.ReadDB().QueryRowContext(ctx, `SELECT wave2_settled FROM attempts WHERE attempt_id = ?`, dfRevChild.AttemptID).Scan(&settled)
		g, ok, _ := env.st.GetReviewGateByWorker(ctx, revChildID)
		if settled == 1 && ok && g.State == "in_review" && g.ReviewerTaskID != "" {
			reviewerTaskID = g.ReviewerTaskID
			return true
		}
		return false
	})
	dfReviewer := env.waitDispatchForTask(t, reviewerTaskID, 5*time.Second)

	// Sleep 5ms so gate.created_at is strictly after dfRevChild.finished_at, then arm combined milestone gate MID-REVIEW!
	time.Sleep(5 * time.Millisecond)
	wgMidReview, err := env.st.CreateWakeGate(ctx, store.CreateWakeGateParams{
		TargetMailbox: "task:" + rootID,
		Title:         "R3 Mid-Review Combined Gate",
		RequiredFacts: []string{"task:" + revChildID + "=succeeded", "review:" + revChildID + "=approved"},
		WakePrompt:    "Future post-arm round approved",
		Meta:          json.RawMessage(`{"milestone_preset":true,"suppress_single_return":true}`),
	})
	if err != nil {
		t.Fatalf("CreateWakeGate wgMidReview: %v", err)
	}

	// Reviewer approves the pre-arm worker attempt!
	tsRev := time.Now().UnixMilli()
	sendRunnerJSON(t, ctx, env.runnerConn, protocol.AttemptOutboxBatchFrame{
		Type:       protocol.RunnerMsgOutboxBatch,
		AttemptID:  dfReviewer.AttemptID,
		LeaseToken: dfReviewer.LeaseToken,
		Items: []protocol.OutboxItem{
			{
				OutboxSeq: 1,
				EventID:   "evt_r3_rev_run_" + dfReviewer.AttemptID,
				FrameType: protocol.OutboxFrameState,
				Payload:   map[string]any{"state": string(protocol.AttemptRunning), "providerSessionId": "prov_r3_rev"},
				TS:        tsRev,
			},
			{
				OutboxSeq: 2,
				EventID:   "evt_r3_rev_msg_" + dfReviewer.AttemptID,
				FrameType: protocol.OutboxFrameEvents,
				Payload: map[string]any{
					"events": []map[string]any{{
						"eventId":    "evt_r3_rev_p_" + dfReviewer.AttemptID,
						"kind":       string(protocol.EventACPMessageBatch),
						"visibility": string(protocol.VisibilityTimeline),
						"actorKind":  string(protocol.ActorAgent),
						"actorId":    "agy",
						"payload":    map[string]any{"role": "assistant", "text": "<review_verdict status=\"approved\">LGTM</review_verdict>"},
						"createdAt":  tsRev + 1,
					}},
				},
				TS: tsRev + 1,
			},
			{
				OutboxSeq: 3,
				EventID:   "evt_r3_rev_done_" + dfReviewer.AttemptID,
				FrameType: protocol.OutboxFrameState,
				Payload:   map[string]any{"state": string(protocol.AttemptSucceeded), "stopReason": "end_turn", "completionSource": string(protocol.CompletionPromptEndTurn)},
				TS:        tsRev + 2,
			},
		},
	})

	// Pre-arm worker return MUST NOT be suppressed — root MUST be woken with Attempt #3 while wgMidReview stays armed!
	dfRootPreArmReturn := env.waitDispatchForTask(t, rootID, 5*time.Second)
	if _, sup, sErr := env.st.ShouldSuppressSingleReturnByWakeGate(ctx, revChildID, rootID, dfRevChild.AttemptID); sErr != nil || sup {
		t.Fatalf("expected pre-arm worker attempt NOT to be suppressed by mid-review combined gate %s, got sup=%v err=%v", wgMidReview.GateID, sup, sErr)
	}
	env.finishAttempt(t, dfRootPreArmReturn, protocol.AttemptSucceeded)
}
