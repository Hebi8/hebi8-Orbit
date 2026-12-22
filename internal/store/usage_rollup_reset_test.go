package store_test

import (
	"context"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

func TestStore_SessionResetReasonAndTaskTreeTokenRollup(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	setupRealMirror(t, s, "proj-a")

	parent, err := s.CreateTask(ctx, store.CreateTaskParams{
		ProjectID:     "proj-a",
		Title:         "Coordinator Parent",
		Goal:          "Coordinate multi-child work",
		MachineID:     "mac-node",
		Adapter:       protocol.AdapterAgy,
		CreateAttempt: true,
		LeaseTTLMs:    45000,
	})
	if err != nil {
		t.Fatal(err)
	}
	att1 := parent.Attempt

	// 1. Initial attempt on a brand-new task MUST NOT report any sessionResetReason.
	if att1.SessionResetReason != "" {
		t.Fatalf("initial attempt reported spurious reset reason %q", att1.SessionResetReason)
	}

	// Simulate pre-prompt prepare failure on attempt 1 -> retry attempt 2 still has no prior session turn,
	// so attempt 2 MUST NOT report a false-positive cold reset either.
	if _, err := s.IngestOutboxBatch(ctx, "mac-node", "run_1", protocol.AttemptOutboxBatchFrame{
		AttemptID:  att1.AttemptID,
		LeaseToken: att1.LeaseToken,
		Items: []protocol.OutboxItem{{
			OutboxSeq: 1,
			EventID:   "ev_prep_fail",
			FrameType: protocol.OutboxFrameState,
			Payload: map[string]any{
				"state":              string(protocol.AttemptFailed),
				"errorCode":          "WORKTREE_PREPARE_FAILED",
				"errorDetail":        "prepare failed before session open",
				"promptNotDelivered": true,
			},
			TS: time.Now().UnixMilli(),
		}},
	}); err != nil {
		t.Fatal(err)
	}
	_, retryAtt, _, err := s.CreateNextAttempt(ctx, store.CreateNextAttemptParams{
		TaskID:      parent.Task.TaskID,
		TriggerKind: protocol.TriggerRetry,
		MachineID:   "mac-node",
		Adapter:     protocol.AdapterAgy,
		LeaseTTLMs:  45000,
	})
	if err != nil {
		t.Fatal(err)
	}
	if retryAtt.SessionResetReason != "" {
		t.Fatalf("retry after pre-prompt prepare failure reported spurious reset reason %q", retryAtt.SessionResetReason)
	}

	// Complete attempt 2 with live provider session and token usage.
	if _, err := s.IngestOutboxBatch(ctx, "mac-node", "run_1", protocol.AttemptOutboxBatchFrame{
		AttemptID:  retryAtt.AttemptID,
		LeaseToken: retryAtt.LeaseToken,
		Items: []protocol.OutboxItem{
			{
				OutboxSeq: 1,
				EventID:   "ev_att2_run",
				FrameType: protocol.OutboxFrameState,
				Payload: map[string]any{
					"state":             string(protocol.AttemptRunning),
					"providerSessionId": "sid-warm-1",
					"worktreePath":      "/home/orbit/wt-1",
				},
			},
			{
				OutboxSeq: 2,
				EventID:   "ev_att2_ok",
				FrameType: protocol.OutboxFrameState,
				Payload: map[string]any{
					"state": string(protocol.AttemptSucceeded),
					"tokenUsage": protocol.TokenUsage{
						Input:       1200,
						Output:      300,
						CachedRead:  18000,
						CachedWrite: 1500,
						Thought:     100,
					},
				},
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	// 2. Normal warm continuation on same machine/adapter/worktree keeps sessionResetReason == "",
	// unless Runner reports a runtime fallback (e.g. ResumeSession failed -> resume_fallback).
	fWarm, err := s.SubmitFollowupAtomic(ctx, store.SubmitFollowupParams{
		TaskID:     parent.Task.TaskID,
		Body:       "warm followup",
		Mode:       protocol.FollowupModeQueue,
		Source:     protocol.PendingSourceHuman,
		MachineID:  "mac-node",
		Adapter:    protocol.AdapterAgy,
		LeaseTTLMs: 45000,
	})
	if err != nil || fWarm.Attempt == nil {
		t.Fatalf("warm followup: %v res=%+v", err, fWarm)
	}
	if fWarm.Attempt.SessionResetReason != "" {
		t.Fatalf("expected warm followup initial reset reason empty, got %q", fWarm.Attempt.SessionResetReason)
	}
	// Runner reports runtime resume_fallback on AttemptRunning -> persisted & surfaced in timeline.
	if _, err := s.IngestOutboxBatch(ctx, "mac-node", "run_1", protocol.AttemptOutboxBatchFrame{
		AttemptID:  fWarm.Attempt.AttemptID,
		LeaseToken: fWarm.Attempt.LeaseToken,
		Items: []protocol.OutboxItem{
			{
				OutboxSeq: 1,
				EventID:   "ev_att3_run",
				FrameType: protocol.OutboxFrameState,
				Payload: map[string]any{
					"state":              string(protocol.AttemptRunning),
					"providerSessionId":  "sid-cold-2",
					"worktreePath":       "/home/orbit/wt-1",
					"sessionResetReason": string(protocol.SessionResetResumeFallback),
				},
			},
			{
				OutboxSeq: 2,
				EventID:   "ev_att3_ok",
				FrameType: protocol.OutboxFrameState,
				Payload: map[string]any{
					"state": string(protocol.AttemptSucceeded),
					"tokenUsage": protocol.TokenUsage{
						Input:      95000,
						Output:     800,
						CachedRead: 0,
					},
				},
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	// 3. Cross-adapter continuation records cross_adapter; explicit fork_new_session records new_session.
	fCross, err := s.SubmitFollowupAtomic(ctx, store.SubmitFollowupParams{
		TaskID:     parent.Task.TaskID,
		Body:       "switch to codex",
		Mode:       protocol.FollowupModeQueue,
		Source:     protocol.PendingSourceHuman,
		MachineID:  "mac-node",
		Adapter:    protocol.AdapterCodex,
		LeaseTTLMs: 45000,
	})
	if err != nil || fCross.Attempt == nil {
		t.Fatalf("cross-adapter followup: %v", err)
	}
	if fCross.Attempt.SessionResetReason != protocol.SessionResetCrossAdapter {
		t.Fatalf("expected cross_adapter reset reason, got %q", fCross.Attempt.SessionResetReason)
	}
	if _, err := s.IngestOutboxBatch(ctx, "mac-node", "run_1", protocol.AttemptOutboxBatchFrame{
		AttemptID:  fCross.Attempt.AttemptID,
		LeaseToken: fCross.Attempt.LeaseToken,
		Items: []protocol.OutboxItem{{
			OutboxSeq: 1,
			EventID:   "ev_att4_ok",
			FrameType: protocol.OutboxFrameState,
			Payload: map[string]any{
				"state":      string(protocol.AttemptSucceeded),
				"tokenUsage": protocol.TokenUsage{Input: 4000, Output: 200},
			},
		}},
	}); err != nil {
		t.Fatal(err)
	}

	fNew, err := s.SubmitFollowupAtomic(ctx, store.SubmitFollowupParams{
		TaskID:     parent.Task.TaskID,
		Body:       "fresh session explicitly",
		Mode:       protocol.FollowupModeForkNewSession,
		Source:     protocol.PendingSourceHuman,
		MachineID:  "mac-node",
		Adapter:    protocol.AdapterCodex,
		LeaseTTLMs: 45000,
	})
	if err != nil || fNew.Attempt == nil {
		t.Fatalf("fork_new_session followup: %v", err)
	}
	if fNew.Attempt.SessionResetReason != protocol.SessionResetNewSession {
		t.Fatalf("expected new_session reset reason, got %q", fNew.Attempt.SessionResetReason)
	}
	if _, err := s.IngestOutboxBatch(ctx, "mac-node", "run_1", protocol.AttemptOutboxBatchFrame{
		AttemptID:  fNew.Attempt.AttemptID,
		LeaseToken: fNew.Attempt.LeaseToken,
		Items: []protocol.OutboxItem{{
			OutboxSeq: 1,
			EventID:   "ev_att5_ok",
			FrameType: protocol.OutboxFrameState,
			Payload: map[string]any{
				"state":      string(protocol.AttemptSucceeded),
				"tokenUsage": protocol.TokenUsage{Input: 800, Output: 100},
			},
		}},
	}); err != nil {
		t.Fatal(err)
	}

	// 4. Spawn 2 child sessions (one later archived) with token usage and 1 child cold reset.
	child1, err := s.CreateTask(ctx, store.CreateTaskParams{
		ProjectID:     "proj-a",
		ParentTaskID:  parent.Task.TaskID,
		Title:         "Worker A",
		Goal:          "Audit slice A",
		MachineID:     "mac-node",
		Adapter:       protocol.AdapterAgy,
		CreateAttempt: true,
		LeaseTTLMs:    45000,
	})
	if err != nil {
		t.Fatal(err)
	}
	// First turn of child1 MUST ignore any spurious runtime sessionResetReason, then turn 2 records genuine worktree_switched.
	if _, err := s.IngestOutboxBatch(ctx, "mac-node", "run_1", protocol.AttemptOutboxBatchFrame{
		AttemptID:  child1.Attempt.AttemptID,
		LeaseToken: child1.Attempt.LeaseToken,
		Items: []protocol.OutboxItem{
			{
				OutboxSeq: 1,
				EventID:   "ev_c1_run",
				FrameType: protocol.OutboxFrameState,
				Payload: map[string]any{
					"state":              string(protocol.AttemptRunning),
					"providerSessionId":  "sid-c1",
					"sessionResetReason": string(protocol.SessionResetWorktreeSwitched),
				},
			},
			{
				OutboxSeq: 2,
				EventID:   "ev_c1_ok",
				FrameType: protocol.OutboxFrameState,
				Payload: map[string]any{
					"state":      string(protocol.AttemptSucceeded),
					"tokenUsage": protocol.TokenUsage{Input: 20000, Output: 500, CachedRead: 40000, Thought: 100},
				},
			},
		},
	}); err != nil {
		t.Fatal(err)
	}
	c1First, err := s.GetAttemptRecord(ctx, child1.Attempt.AttemptID)
	if err != nil || c1First.SessionResetReason != "" {
		t.Fatalf("child1 first turn accepted spurious runtime reset reason: %q err=%v", c1First.SessionResetReason, err)
	}
	c1Follow, err := s.SubmitFollowupAtomic(ctx, store.SubmitFollowupParams{
		TaskID:     child1.Task.TaskID,
		Body:       "continue child1 after worktree switch",
		Mode:       protocol.FollowupModeQueue,
		Source:     protocol.PendingSourceHuman,
		MachineID:  "mac-node",
		Adapter:    protocol.AdapterAgy,
		LeaseTTLMs: 45000,
	})
	if err != nil || c1Follow.Attempt == nil {
		t.Fatalf("child1 followup: %v", err)
	}
	if _, err := s.IngestOutboxBatch(ctx, "mac-node", "run_1", protocol.AttemptOutboxBatchFrame{
		AttemptID:  c1Follow.Attempt.AttemptID,
		LeaseToken: c1Follow.Attempt.LeaseToken,
		Items: []protocol.OutboxItem{
			{
				OutboxSeq: 1,
				EventID:   "ev_c1f_run",
				FrameType: protocol.OutboxFrameState,
				Payload: map[string]any{
					"state":              string(protocol.AttemptRunning),
					"providerSessionId":  "sid-c1-wt2",
					"sessionResetReason": string(protocol.SessionResetWorktreeSwitched),
				},
			},
			{
				OutboxSeq: 2,
				EventID:   "ev_c1f_ok",
				FrameType: protocol.OutboxFrameState,
				Payload: map[string]any{
					"state":      string(protocol.AttemptSucceeded),
					"tokenUsage": protocol.TokenUsage{Input: 30000, Output: 1000, CachedRead: 80000, Thought: 300},
				},
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	child2, err := s.CreateTask(ctx, store.CreateTaskParams{
		ProjectID:     "proj-a",
		ParentTaskID:  parent.Task.TaskID,
		Title:         "Worker B (Archived)",
		Goal:          "Audit slice B",
		MachineID:     "mac-node",
		Adapter:       protocol.AdapterAgy,
		CreateAttempt: true,
		LeaseTTLMs:    45000,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.IngestOutboxBatch(ctx, "mac-node", "run_1", protocol.AttemptOutboxBatchFrame{
		AttemptID:  child2.Attempt.AttemptID,
		LeaseToken: child2.Attempt.LeaseToken,
		Items: []protocol.OutboxItem{{
			OutboxSeq: 1,
			EventID:   "ev_c2_ok",
			FrameType: protocol.OutboxFrameState,
			Payload: map[string]any{
				"state":      string(protocol.AttemptSucceeded),
				"tokenUsage": protocol.TokenUsage{Input: 30000, Output: 500, CachedWrite: 2500},
			},
		}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.ArchiveTask(ctx, child2.Task.TaskID, "human"); err != nil {
		t.Fatal(err)
	}

	tl, err := s.GetTaskTimeline(ctx, parent.Task.TaskID, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	if tl.TokenUsage == nil || tl.TokenUsage.Self == nil || tl.TokenUsage.Children == nil || tl.TokenUsage.Total == nil {
		t.Fatalf("expected non-nil timeline tokenUsage summary, got %+v", tl.TokenUsage)
	}
	wantSelf := protocol.TokenUsage{Input: 101000, Output: 1400, CachedRead: 18000, CachedWrite: 1500, Thought: 100}
	wantChildren := protocol.TokenUsage{Input: 80000, Output: 2000, CachedRead: 120000, CachedWrite: 2500, Thought: 400}
	wantTotal := protocol.TokenUsage{Input: 181000, Output: 3400, CachedRead: 138000, CachedWrite: 4000, Thought: 500}
	if *tl.TokenUsage.Self != wantSelf {
		t.Fatalf("self usage = %+v, want %+v", *tl.TokenUsage.Self, wantSelf)
	}
	if *tl.TokenUsage.Children != wantChildren {
		t.Fatalf("children usage = %+v, want %+v", *tl.TokenUsage.Children, wantChildren)
	}
	if *tl.TokenUsage.Total != wantTotal {
		t.Fatalf("total usage = %+v, want %+v", *tl.TokenUsage.Total, wantTotal)
	}
	if tl.TokenUsage.ChildCount != 2 || tl.TokenUsage.ColdResetCount != 2 {
		t.Fatalf("childCount=%d coldResetCount=%d, want 2 and 2", tl.TokenUsage.ChildCount, tl.TokenUsage.ColdResetCount)
	}
	if len(tl.Children) != 1 || tl.Children[0].TokenUsage == nil || tl.Children[0].TokenUsage.Input != 50000 || tl.Children[0].ColdResetCount != 1 {
		t.Fatalf("unexpected visible child usage view: %+v", tl.Children)
	}

	// Verify attempt reset reasons surfaced in timeline attempts.
	reasonsByAtt := map[string]protocol.SessionResetReason{}
	for _, a := range tl.Attempts {
		reasonsByAtt[a.AttemptID] = a.SessionResetReason
	}
	if reasonsByAtt[fWarm.Attempt.AttemptID] != protocol.SessionResetResumeFallback ||
		reasonsByAtt[fCross.Attempt.AttemptID] != protocol.SessionResetCrossAdapter ||
		reasonsByAtt[fNew.Attempt.AttemptID] != protocol.SessionResetNewSession {
		t.Fatalf("unexpected timeline attempt reset reasons: %+v", reasonsByAtt)
	}
}
