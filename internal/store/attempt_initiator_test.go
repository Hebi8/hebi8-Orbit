package store

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

func TestAttemptInitiatorAndBusWakeProjection(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	tmpDir := t.TempDir()
	st, err := Open(ctx, filepath.Join(tmpDir, "initiator.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.SyncRegistry(ctx, tmpDir, protocol.ProjectsConfig{
		SchemaVersion: 1,
		Projects: map[string]protocol.ProjectConfig{
			"demo": {
				DisplayName:       "Demo",
				RepoIdentity:      "git:demo",
				DefaultBranch:     "main",
				DefaultCapability: "primary-dev",
				DefaultAdapter:    protocol.AdapterAgy,
				Anchors: map[string]protocol.ProjectAnchorConfig{
					"primary-dev": {Machine: "hub-node", RepoPath: "/home/orbit/demo"},
				},
			},
		},
	}, protocol.MachinesConfig{
		SchemaVersion: 1,
		Machines: map[string]protocol.MachineConfig{
			"hub-node": {
				DisplayName:  "Hub Node",
				Transport:    protocol.TransportLocalWS,
				Capabilities: []string{"primary-dev"},
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	markDone := func(taskID, attemptID string) {
		t.Helper()
		if _, err := st.rw.ExecContext(ctx, `UPDATE attempts SET state='succeeded' WHERE attempt_id=?`, attemptID); err != nil {
			t.Fatal(err)
		}
		if _, err := st.rw.ExecContext(ctx, `UPDATE tasks SET state='done', active_attempt_id=NULL WHERE task_id=?`, taskID); err != nil {
			t.Fatal(err)
		}
	}

	// 1. Top-level human task -> initial attempt is ActorHuman.
	topRes, err := st.CreateTask(ctx, CreateTaskParams{
		ProjectID:     "demo",
		Goal:          "Implement dual-mode conversation",
		MachineID:     "hub-node",
		Adapter:       protocol.AdapterAgy,
		CreatedBy:     protocol.TaskCreatedByHuman,
		ActorKind:     protocol.ActorHuman,
		ActorID:       "owner",
		CreateAttempt: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if topRes.Attempt.InitiatorActorKind != protocol.ActorHuman || topRes.Attempt.BusWakeReason != "" {
		t.Fatalf("expected human initial attempt, got %+v", topRes.Attempt.AttemptView)
	}
	markDone(topRes.Task.TaskID, topRes.Attempt.AttemptID)

	// 2. Bus timer wakeup followup -> ActorSystem + BusWakeReason + BusWakeTicketID.
	_, timerAtt, _, err := st.CreateNextAttempt(ctx, CreateNextAttemptParams{
		TaskID:      topRes.Task.TaskID,
		MachineID:   "hub-node",
		Adapter:     protocol.AdapterAgy,
		TriggerKind: protocol.TriggerFollowup,
		Prompt:      "[Bus Wakeup · timer]\n\nDirect messages:\n- from timer:ci (msg_id=m1): Check CI",
		TriggerPayload: map[string]any{
			"busWakeReason":   "timer",
			"busWakeTicketId": "wt_timer_1",
		},
		ActorKind: protocol.ActorSystem,
		ActorID:   "bus:timer",
	})
	if err != nil {
		t.Fatal(err)
	}
	if timerAtt.InitiatorActorKind != protocol.ActorSystem || timerAtt.BusWakeReason != "timer" || timerAtt.BusWakeTicketID != "wt_timer_1" {
		t.Fatalf("expected system bus timer wakeup, got %+v", timerAtt.AttemptView)
	}
	markDone(topRes.Task.TaskID, timerAtt.AttemptID)

	// 3. Legacy wakeup without explicit busWakeReason/busWakeTicketId derives reason from [Bus Wakeup · feed_alert] and NEVER marks human.
	_, legacyAtt, _, err := st.CreateNextAttempt(ctx, CreateNextAttemptParams{
		TaskID:      topRes.Task.TaskID,
		MachineID:   "hub-node",
		Adapter:     protocol.AdapterAgy,
		TriggerKind: protocol.TriggerFollowup,
		Prompt:      "[Bus Wakeup · feed_alert]\n\nBuild failed on master",
		ActorKind:   protocol.ActorHuman,
		ActorID:     "legacy",
	})
	if err != nil {
		t.Fatal(err)
	}
	if legacyAtt.InitiatorActorKind != protocol.ActorSystem || legacyAtt.BusWakeReason != "feed_alert" {
		t.Fatalf("expected legacy prompt wakeup to derive system+feed_alert, got %+v", legacyAtt.AttemptView)
	}

	// 4. Child task: initial attempt is ActorAgent (even when created from human UI), while subsequent human followup is ActorHuman.
	childRes, err := st.CreateTask(ctx, CreateTaskParams{
		ProjectID:            "demo",
		ParentTaskID:         topRes.Task.TaskID,
		DelegatedByAttemptID: topRes.Attempt.AttemptID,
		Goal:                 "Verify child isolation",
		MachineID:            "hub-node",
		Adapter:              protocol.AdapterAgy,
		CreatedBy:            protocol.TaskCreatedByHuman,
		ActorKind:            protocol.ActorHuman,
		ActorID:              "owner",
		CreateAttempt:        true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if childRes.Attempt.InitiatorActorKind != protocol.ActorAgent {
		t.Fatalf("expected child initial attempt to project ActorAgent, got %+v", childRes.Attempt.AttemptView)
	}
	markDone(childRes.Task.TaskID, childRes.Attempt.AttemptID)

	_, childHumanFollowup, _, err := st.CreateNextAttempt(ctx, CreateNextAttemptParams{
		TaskID:      childRes.Task.TaskID,
		MachineID:   "hub-node",
		Adapter:     protocol.AdapterAgy,
		TriggerKind: protocol.TriggerFollowup,
		Prompt:      "Please also test dark mode",
		ActorKind:   protocol.ActorHuman,
		ActorID:     "owner",
	})
	if err != nil {
		t.Fatal(err)
	}
	if childHumanFollowup.InitiatorActorKind != protocol.ActorHuman {
		t.Fatalf("expected human followup in child session to project ActorHuman, got %+v", childHumanFollowup.AttemptView)
	}

	// 5. Legacy bus spawn task with [Bus Spawn · direct_message] in task.goal projects system + direct_message in GetTaskTimeline.
	spawnRes, err := st.CreateTask(ctx, CreateTaskParams{
		ProjectID:     "demo",
		Goal:          "[Bus Spawn · direct_message]\nFrom: task:tsk_peer\n\nCheck deploy logs",
		MachineID:     "hub-node",
		Adapter:       protocol.AdapterAgy,
		ActorKind:     protocol.ActorSystem,
		ActorID:       "bus:spawn:direct_message",
		CreateAttempt: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	tlTop, err := st.GetTaskTimeline(ctx, topRes.Task.TaskID, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(tlTop.Attempts) != 3 {
		t.Fatalf("expected 3 top attempts, got %d", len(tlTop.Attempts))
	}
	if tlTop.Attempts[0].InitiatorActorKind != protocol.ActorHuman ||
		tlTop.Attempts[1].InitiatorActorKind != protocol.ActorSystem ||
		tlTop.Attempts[1].BusWakeReason != "timer" ||
		tlTop.Attempts[1].BusWakeTicketID != "wt_timer_1" ||
		tlTop.Attempts[2].InitiatorActorKind != protocol.ActorSystem ||
		tlTop.Attempts[2].BusWakeReason != "feed_alert" {
		t.Fatalf("unexpected timeline attempt projections: %+v", tlTop.Attempts)
	}

	tlChild, err := st.GetTaskTimeline(ctx, childRes.Task.TaskID, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(tlChild.Attempts) != 2 ||
		tlChild.Attempts[0].InitiatorActorKind != protocol.ActorAgent ||
		tlChild.Attempts[1].InitiatorActorKind != protocol.ActorHuman {
		t.Fatalf("unexpected child timeline projections: %+v", tlChild.Attempts)
	}

	tlSpawn, err := st.GetTaskTimeline(ctx, spawnRes.Task.TaskID, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(tlSpawn.Attempts) != 1 ||
		tlSpawn.Attempts[0].InitiatorActorKind != protocol.ActorSystem ||
		tlSpawn.Attempts[0].BusWakeReason != "direct_message" {
		t.Fatalf("unexpected bus spawn timeline projection: %+v", tlSpawn.Attempts)
	}

	// 6. Verify pure helper edge cases: schedule prefix, delegatedFromTaskId, PA source, annotation_batch.
	var sched protocol.AttemptView
	sched.TriggerKind = protocol.TriggerFollowup
	ProjectAttemptInitiatorForView(&sched, `{"initiatorActorKind":"human","initiatorActorId":"schedule:nightly"}`, "", "", "", "")
	if sched.InitiatorActorKind != protocol.ActorSystem {
		t.Fatalf("expected schedule:* actorId to project ActorSystem, got %+v", sched)
	}

	var delegated protocol.AttemptView
	delegated.TriggerKind = protocol.TriggerFollowup
	delegated.DelegatedFromTaskID = "tsk_sib"
	ProjectAttemptInitiatorForView(&delegated, `{"delegatedFromTaskId":"tsk_sib"}`, "tsk_parent", "", "", "")
	if delegated.InitiatorActorKind != protocol.ActorAgent {
		t.Fatalf("expected delegated followup to project ActorAgent, got %+v", delegated)
	}

	var paDispatched protocol.AttemptView
	paDispatched.TriggerKind = protocol.TriggerInitial
	paDispatched.AttemptNo = 1
	ProjectAttemptInitiatorForView(&paDispatched, `{"initiatorSource":"pa"}`, "", "", protocol.TaskCreatedByPA, "Check build")
	if paDispatched.InitiatorActorKind != protocol.ActorPA {
		t.Fatalf("expected PA-dispatched initial attempt to project ActorPA, got %+v", paDispatched)
	}

	var ann protocol.AttemptView
	ann.TriggerKind = protocol.TriggerAnnotationBatch
	ProjectAttemptInitiatorForView(&ann, `{}`, "", "", "", "")
	if ann.InitiatorActorKind != protocol.ActorHuman {
		t.Fatalf("expected annotation_batch to project ActorHuman, got %+v", ann)
	}
}
