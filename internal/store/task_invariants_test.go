package store_test

import (
	"context"
	"database/sql"
	"testing"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

func TestStoreInvariants(t *testing.T) {
	t.Parallel()
	s := openTestStore(t)
	ctx := context.Background()

	// B14: BindScratchTaskToProject locks old agent_sessions and sets required_capability
	crScr, err := s.CreateTask(ctx, store.CreateTaskParams{
		ProjectID: protocol.ScratchProjectID, Goal: "scratch idea", MachineID: "hub-node",
		Adapter: protocol.AdapterAgy, CreateAttempt: true, LeaseTTLMs: 45000,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Finish scratch attempt so bind is allowed
	_, _ = s.IngestOutboxBatch(ctx, "hub-node", "run_scr", protocol.AttemptOutboxBatchFrame{
		AttemptID: crScr.Attempt.AttemptID, LeaseToken: crScr.Attempt.LeaseToken,
		Items: []protocol.OutboxItem{
			{OutboxSeq: 1, EventID: "scr_done", FrameType: protocol.OutboxFrameState, Payload: map[string]any{
				"state": "succeeded", "stopReason": "end_turn", "providerSessionId": "sid_scratch_1", "worktreePath": "/tmp/scratch",
			}},
		},
	})
	if _, _, err := s.BindScratchTaskToProject(ctx, crScr.Task.TaskID, "proj-a", "human"); err != nil {
		t.Fatalf("BindScratchTaskToProject failed: %v", err)
	}
	var sessLocked int
	var sessState string
	_ = s.ReadDB().QueryRowContext(ctx, `SELECT locked, runtime_state FROM agent_sessions WHERE wb_session_id = ?`, crScr.Attempt.WBSessionID).Scan(&sessLocked, &sessState)
	if sessLocked != 1 || sessState != string(protocol.SessionDead) {
		t.Fatalf("expected old scratch agent_session locked & dead after bind, got locked=%d state=%s", sessLocked, sessState)
	}

	// S2: Attempt freezes DesiredConfig, RequiredResources, and Anchor independently of later project edits
	crFrozen, err := s.CreateTask(ctx, store.CreateTaskParams{
		ProjectID: "proj-a", Goal: "frozen config", MachineID: "hub-node", Adapter: protocol.AdapterAgy,
		DesiredConfig:     map[string]string{"model": "gemini-4-neon", "thought_level": "low"},
		RequiredResources: []string{"xcode_sim"},
		Anchor:            &protocol.ProjectAnchorConfig{Machine: "hub-node", RepoPath: "/orig/repo", WorktreeRoot: "/orig/wt"},
		CreateAttempt:     true, LeaseTTLMs: 45000,
	})
	if err != nil {
		t.Fatal(err)
	}
	attF, err := s.GetAttemptRecord(ctx, crFrozen.Attempt.AttemptID)
	if err != nil {
		t.Fatal(err)
	}
	if attF.DesiredConfig["thought_level"] != "low" || len(attF.RequiredResources) != 1 || attF.Anchor == nil || attF.Anchor.RepoPath != "/orig/repo" {
		t.Fatalf("attempt failed to persist frozen config/resources/anchor: %+v", attF)
	}

	// S7: Board pagination with independent latestSeq and hasMore
	for i := 1; i <= 5; i++ {
		if _, _, err := s.PostBoardMessage(ctx, crFrozen.Task.TaskID, "human", "", "msg", ""); err != nil {
			t.Fatal(err)
		}
	}
	p1, err := s.GetTaskBoardPage(ctx, crFrozen.Task.TaskID, 0, 2)
	if err != nil || len(p1.Messages) != 2 || p1.LatestSeq != 5 || !p1.HasMore || p1.Messages[0].Seq != 4 || p1.Messages[1].Seq != 5 {
		t.Fatalf("unexpected board page 1: %+v err=%v", p1, err)
	}
	p2, err := s.GetTaskBoardPage(ctx, crFrozen.Task.TaskID, p1.Messages[0].Seq, 2)
	if err != nil || len(p2.Messages) != 2 || p2.LatestSeq != 5 || !p2.HasMore || p2.Messages[0].Seq != 2 || p2.Messages[1].Seq != 3 {
		t.Fatalf("unexpected board page 2: %+v err=%v", p2, err)
	}
	p3, err := s.GetTaskBoardPage(ctx, crFrozen.Task.TaskID, p2.Messages[0].Seq, 2)
	if err != nil || len(p3.Messages) != 1 || p3.LatestSeq != 5 || p3.HasMore || p3.Messages[0].Seq != 1 {
		t.Fatalf("unexpected board page 3: %+v err=%v", p3, err)
	}

	// S8: AttemptView.PromptText populated in timeline
	tl, err := s.GetTaskTimeline(ctx, crFrozen.Task.TaskID, 0, false)
	if err != nil || len(tl.Attempts) != 1 || tl.Attempts[0].PromptText != "frozen config" {
		t.Fatalf("expected AttemptView.PromptText='frozen config', got %+v err=%v", tl.Attempts, err)
	}

	// S4: BuildPABrief exact totals + ActiveTasks vs BlockedTasks separation (needs_verification in blocked, not active)
	_, _ = s.IngestOutboxBatch(ctx, "hub-node", "run_nv", protocol.AttemptOutboxBatchFrame{
		AttemptID: crFrozen.Attempt.AttemptID, LeaseToken: crFrozen.Attempt.LeaseToken,
		Items: []protocol.OutboxItem{
			{OutboxSeq: 1, EventID: "s4_nv", FrameType: protocol.OutboxFrameState, Payload: map[string]any{"state": "needs_verification"}},
		},
	})
	// Also seed one running active task
	_, _ = s.CreateTask(ctx, store.CreateTaskParams{
		ProjectID: "proj-a", Goal: "active work", MachineID: "mac-node", Adapter: protocol.AdapterAgy,
		CreateAttempt: true, LeaseTTLMs: 45000,
	})
	// Set adapters_json on hub-node to verify S4 exposes Machines[].Adapters
	_ = s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec(`UPDATE machines SET adapters_json = '["agy"]' WHERE machine_id = 'hub-node'`)
		return err
	})
	brief, err := s.BuildPABrief(ctx, 24, "proj-a", nil)
	if err != nil {
		t.Fatal(err)
	}
	if brief.TotalBlockedTaskCount < 1 || brief.TotalActiveTaskCount < 1 {
		t.Fatalf("unexpected brief totals: active=%d blocked=%d", brief.TotalActiveTaskCount, brief.TotalBlockedTaskCount)
	}
	foundBlocked := false
	for _, bt := range brief.BlockedTasks {
		if bt.TaskID == crFrozen.Task.TaskID {
			foundBlocked = true
		}
	}
	for _, at := range brief.ActiveTasks {
		if at.TaskID == crFrozen.Task.TaskID {
			t.Fatalf("needs_verification task %s must NOT appear in ActiveTasks", crFrozen.Task.TaskID)
		}
	}
	if !foundBlocked {
		t.Fatalf("needs_verification task %s missing from BlockedTasks: %+v", crFrozen.Task.TaskID, brief.BlockedTasks)
	}
	foundAdapters := false
	for _, m := range brief.Machines {
		if m.MachineID == "hub-node" && len(m.Adapters) == 1 && m.Adapters[0] == protocol.AdapterAgy {
			foundAdapters = true
		}
	}
	if !foundAdapters {
		t.Fatalf("expected hub-node adapters=[agy] in PA brief, got %+v", brief.Machines)
	}
}
