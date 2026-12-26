package hub_test

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/Hebi8/hebi8-Orbit/internal/hub"
	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

func extractXMLBlock(text, openPrefix, closeTag string) string {
	start := strings.Index(text, openPrefix)
	if start < 0 {
		return ""
	}
	end := strings.Index(text[start:], closeTag)
	if end < 0 {
		return ""
	}
	return text[start : start+end+len(closeTag)]
}

func createIdleGroupParent(t *testing.T, env *busHubTestEnv, col *dispatchCollector, title, goal, provSID string) string {
	t.Helper()
	code, raw := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title: title,
		Goal:  goal,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create parent = %d: %s", code, string(raw))
	}
	var parent protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &parent)
	df := col.waitTask(t, parent.Task.TaskID, 5*time.Second)
	finishAttemptWithReply(t, env, df, provSID, "ready", protocol.AttemptSucceeded)
	return parent.Task.TaskID
}

func spawnGroupChild(t *testing.T, env *busHubTestEnv, col *dispatchCollector, parentID string, req protocol.CreateChildTaskRequest) (string, protocol.AttemptDispatchFrame) {
	t.Helper()
	code, raw := env.doAPI(t, http.MethodPost, "/api/tasks/"+parentID+"/children", req, nil)
	if code != http.StatusCreated {
		t.Fatalf("spawn child %q = %d: %s", req.Title, code, string(raw))
	}
	var child protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &child)
	df := col.waitTask(t, child.Task.TaskID, 5*time.Second)
	return child.Task.TaskID, df
}

func readParentBusMessages(t *testing.T, env *busHubTestEnv, parentID, attemptID string) []string {
	t.Helper()
	code, raw := env.doRunnerDelegate(t, "bus-read", map[string]any{
		"callerTaskId":    parentID,
		"callerAttemptId": attemptID,
		"include_read":    true,
		"limit":           10,
	})
	if code != http.StatusOK {
		t.Fatalf("parent bus-read = %d: %s", code, string(raw))
	}
	var resp struct {
		Messages []struct {
			Body string `json:"body"`
		} `json:"messages"`
	}
	_ = json.Unmarshal(raw, &resp)
	bodies := make([]string, 0, len(resp.Messages))
	for _, m := range resp.Messages {
		bodies = append(bodies, m.Body)
	}
	return bodies
}

func TestGroupSharedContextProjectionAndRoleFraming(t *testing.T) {
	t.Parallel()
	env := setupLightMultiProjectHub(t)
	col := newDispatchCollector(env)
	ctx := context.Background()

	code, raw := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title: "Group Context Parent",
		Goal:  "Build local-first sync engine without multi-tenant overhead",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create parent = %d: %s", code, string(raw))
	}
	var parent protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &parent)
	dfP1 := col.waitTask(t, parent.Task.TaskID, 5*time.Second)

	if code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+parent.Task.TaskID+"/context/goals", protocol.UpdateTaskGoalRequest{
		Action: protocol.GoalActionStart,
		Title:  "Ship zero-table ReviewGate Arbiter cleanly",
	}, nil); code != http.StatusOK {
		t.Fatalf("start goal = %d: %s", code, string(raw))
	}

	// Record one confirmed_human decision and one candidate_unverified decision (via agent actor).
	if code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+parent.Task.TaskID+"/context/decisions", protocol.RecordContextDecisionRequest{
		RuleID: "no_new_tables",
		Change: protocol.DecisionRestrict,
		Effect: protocol.ContextDecisionEffect{
			Summary: "Never add new SQLite tables; extend existing tables only",
			Why:     "Keep handover and schema migration minimal",
		},
	}, nil); code != http.StatusCreated {
		t.Fatalf("record confirmed decision = %d: %s", code, string(raw))
	}
	if _, _, err := env.st.RecordContextDecision(ctx, store.RecordContextDecisionParams{
		TaskID:              parent.Task.TaskID,
		ActorKind:           protocol.ActorAgent,
		ActorID:             "agent:worker",
		ExplicitHumanAction: false,
		Request: protocol.RecordContextDecisionRequest{
			RuleID: "unverified_secret_rule",
			Change: protocol.DecisionRestrict,
			Effect: protocol.ContextDecisionEffect{Summary: "UNVERIFIED_CANDIDATE_MUST_NOT_LEAK"},
		},
	}); err != nil {
		t.Fatalf("record candidate_unverified decision: %v", err)
	}

	// Post one unpinned chatter message and two pinned briefs (including one oversized brief).
	if code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+parent.Task.TaskID+"/board/messages", protocol.PostBoardMessageRequest{
		AuthorName: "human",
		Body:       "UNPINNED_CHATTER_SHOULD_NOT_PROJECT",
		Pinned:     false,
	}, nil); code != http.StatusCreated {
		t.Fatalf("post unpinned board msg = %d: %s", code, string(raw))
	}
	code, raw = env.doRunnerDelegate(t, "board-post", map[string]any{
		"parentTaskId":    parent.Task.TaskID,
		"parentAttemptId": dfP1.AttemptID,
		"body":            "PINNED_RESEARCH_FACT: verified SQLite WAL check passes with zero CGO.",
		"pinned":          true,
	})
	var pinnedResp protocol.BoardMessage
	if code != http.StatusCreated || json.Unmarshal(raw, &pinnedResp) != nil || !pinnedResp.Pinned {
		t.Fatalf("delegate pinned board-post = %d: %s", code, string(raw))
	}
	if code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+parent.Task.TaskID+"/board/messages", protocol.PostBoardMessageRequest{
		AuthorName: "human",
		Body:       "PINNED_CHARTER_OVERSIZE: " + strings.Repeat("Detailed technical specification notes for child alignment. ", 60) + "Must preserve single-user simplicity.",
		Pinned:     true,
	}, nil); code != http.StatusCreated {
		t.Fatalf("post oversized pinned board msg = %d: %s", code, string(raw))
	}

	finishAttemptWithReply(t, env, dfP1, "prov_gc_p1", "parent ready", protocol.AttemptSucceeded)

	// Both researcher and worker children receive bounded <group_shared_context> in SystemPromptAppend
	// (NOT df.Prompt), excluding candidate_unverified decisions & unpinned board chatter.
	for _, role := range []string{"researcher", "worker"} {
		_, dfCh := spawnGroupChild(t, env, col, parent.Task.TaskID, protocol.CreateChildTaskRequest{
			Title:        "Child " + role,
			Role:         role,
			Goal:         "Execute " + role + " task",
			SettlePolicy: "immediate",
		})
		if strings.Contains(dfCh.Prompt, "<group_shared_context") {
			t.Fatalf("expected <group_shared_context> in SystemPromptAppend, NOT df.Prompt:\n%s", dfCh.Prompt)
		}
		block := extractXMLBlock(dfCh.SystemPromptAppend, "<group_shared_context ", "</group_shared_context>")
		if block == "" {
			t.Fatalf("missing balanced <group_shared_context>...</group_shared_context> for role=%s:\n%s", role, dfCh.SystemPromptAppend)
		}
		if units := hub.EstimateContextUnits(block); units > hub.GroupSharedContextMaxUnits {
			t.Fatalf("expected <group_shared_context> <= %d units, got %d", hub.GroupSharedContextMaxUnits, units)
		}
		for _, want := range []string{
			"Ship zero-table ReviewGate Arbiter cleanly",
			"Never add new SQLite tables",
			"Must preserve single-user simplicity.",
		} {
			if !strings.Contains(block, want) {
				t.Fatalf("role=%s <group_shared_context> missing %q:\n%s", role, want, block)
			}
		}
		for _, forbidden := range []string{"UNVERIFIED_CANDIDATE_MUST_NOT_LEAK", "UNPINNED_CHATTER_SHOULD_NOT_PROJECT"} {
			if strings.Contains(block, forbidden) {
				t.Fatalf("role=%s leaked %q into <group_shared_context>:\n%s", role, forbidden, block)
			}
		}
		finishAttemptWithReply(t, env, dfCh, "prov_"+role, "done", protocol.AttemptSucceeded)
		dfPWake := col.waitTask(t, parent.Task.TaskID, 5*time.Second)
		finishAttemptWithReply(t, env, dfPWake, "prov_gc_p1", "acked", protocol.AttemptSucceeded)
	}
}

func TestAllowedFilesBoundaryViolationAndDeliveryAnatomySurfacing(t *testing.T) {
	t.Parallel()
	env := setupMultiProjectBus(t)
	col := newDispatchCollector(env)
	ctx := context.Background()

	parentID := createIdleGroupParent(t, env, col, "Boundary Parent", "Verify boundary checking and delivery anatomy", "prov_bp1")
	if code, raw := env.doAPI(t, http.MethodPost, "/api/tasks/"+parentID+"/board/messages", protocol.PostBoardMessageRequest{
		AuthorName: "human",
		Body:       "PINNED_SCOPE_CHARTER: Only touch internal/hub/** and cmd/h8o/child.go.",
		Pinned:     true,
	}, nil); code != http.StatusCreated {
		t.Fatalf("post pinned brief = %d: %s", code, string(raw))
	}

	workerID, dfW1 := spawnGroupChild(t, env, col, parentID, protocol.CreateChildTaskRequest{
		Title:        "Scoped Worker",
		Role:         "worker",
		Goal:         "Implement scoped feature",
		SettlePolicy: "immediate",
		ReviewGate: &protocol.ReviewGateSpec{
			Adapter:         protocol.AdapterCodex,
			Rubric:          "Enforce allowed_files scope strictly",
			MaxRounds:       2,
			AllowedFiles:    []string{"internal/hub/**", "cmd/h8o/child.go"},
			ClosedDecisions: []string{"No UI component churn", "Zero new SQLite tables"},
			Arbiter:         &protocol.ReviewArbiterSpec{Disabled: true},
		},
	})

	fcBytes, _ := json.Marshal(protocol.FolderChangesSummary{
		TotalAdds: 95,
		TotalDels: 12,
		Files: []protocol.FolderChangeItem{
			{Path: "internal/hub/group_context.go", Kind: "add", Insertions: 60, Deletions: 0},
			{Path: "cmd/h8o/child.go", Kind: "mod", Insertions: 20, Deletions: 5},
			{Path: "web/src/App.tsx", Kind: "mod", Insertions: 15, Deletions: 7},
		},
	})
	if _, err := env.st.WriteDB().ExecContext(ctx, `UPDATE attempts SET folder_changes_json = ? WHERE attempt_id = ?`, string(fcBytes), dfW1.AttemptID); err != nil {
		t.Fatalf("seed folder_changes_json: %v", err)
	}
	const workerSummary = "Implemented feature and tweaked App.tsx"
	finishAttemptWithReply(t, env, dfW1, "prov_bw1", workerSummary, protocol.AttemptSucceeded)

	dfRev := col.waitFor(t, 5*time.Second, func(df protocol.AttemptDispatchFrame) bool {
		return df.TaskID != parentID && df.TaskID != workerID
	}, "reviewer with boundary anatomy")
	for _, want := range []string{
		"PINNED_SCOPE_CHARTER",
		"No UI component churn",
		"internal/hub/**",
		"internal/hub/group_context.go",
		"web/src/App.tsx",
	} {
		if !strings.Contains(dfRev.Prompt, want) {
			t.Fatalf("reviewer prompt missing %q:\n%s", want, dfRev.Prompt)
		}
	}

	finishAttemptWithReply(t, env, dfRev, "prov_brev1", "<review_verdict status=\"approved\">Checked</review_verdict>", protocol.AttemptSucceeded)
	dfPFinal := col.waitTask(t, parentID, 5*time.Second)
	for _, want := range []string{"CONVERGED", dfRev.TaskID, "boundary_violations=1"} {
		if !strings.Contains(dfPFinal.Prompt, want) {
			t.Fatalf("expected parent wake prompt to contain %q, got:\n%s", want, dfPFinal.Prompt)
		}
	}

	var receiptBody string
	for _, b := range readParentBusMessages(t, env, parentID, dfPFinal.AttemptID) {
		if strings.Contains(b, workerID) && strings.Contains(b, "web/src/App.tsx") {
			receiptBody = b
			break
		}
	}
	if receiptBody == "" {
		t.Fatalf("expected full child receipt body containing %s and web/src/App.tsx", workerID)
	}
	// Objective diff anatomy must surface BEFORE worker's self-reported summary.
	idxDiff := strings.Index(receiptBody, "internal/hub/group_context.go")
	idxSummary := strings.Index(receiptBody, workerSummary)
	if idxDiff < 0 || idxSummary < 0 || idxDiff >= idxSummary {
		t.Fatalf("expected objective diff files before worker summary (diff=%d summary=%d):\n%s", idxDiff, idxSummary, receiptBody)
	}
}

func TestWorkerReviewDisputeTriggersThirdPartyHeterogeneousArbiter(t *testing.T) {
	t.Parallel()
	env := setupMultiProjectBus(t)
	col := newDispatchCollector(env)
	ctx := context.Background()

	parentID := createIdleGroupParent(t, env, col, "Dispute Parent", "Keep workbench strictly single-user without multi-tenant auth layers", "prov_dp1")
	if code, raw := env.doAPI(t, http.MethodPost, "/api/tasks/"+parentID+"/board/messages", protocol.PostBoardMessageRequest{
		AuthorName: "human",
		Body:       "CHARTER: Single-user personal workbench; do NOT add multi-tenant ACL tables.",
		Pinned:     true,
	}, nil); code != http.StatusCreated {
		t.Fatalf("pin charter = %d: %s", code, string(raw))
	}

	workerID, dfW1 := spawnGroupChild(t, env, col, parentID, protocol.CreateChildTaskRequest{
		Title:        "Agy Worker",
		Role:         "worker",
		Adapter:      protocol.AdapterAgy,
		Goal:         "Add pinned board query",
		SettlePolicy: "immediate",
		ReviewGate: &protocol.ReviewGateSpec{
			Adapter:         protocol.AdapterCodex,
			Rubric:          "Verify SQL correctness and tests",
			MaxRounds:       2,
			AllowedFiles:    []string{"internal/store/**"},
			ClosedDecisions: []string{"Single-user workbench only; zero multi-tenant ACL layers"},
		},
	})
	const workerSummary = "Added ListPinnedBoardMessages"
	finishAttemptWithReply(t, env, dfW1, "prov_dw1", workerSummary, protocol.AttemptSucceeded)

	dfRev1 := col.waitFor(t, 5*time.Second, func(df protocol.AttemptDispatchFrame) bool {
		return df.TaskID != parentID && df.TaskID != workerID
	}, "codex reviewer round 1")
	if dfRev1.Adapter != protocol.AdapterCodex {
		t.Fatalf("expected codex reviewer, got %s", dfRev1.Adapter)
	}
	col.assertNoTask(t, parentID, 250*time.Millisecond)

	finishAttemptWithReply(t, env, dfRev1, "prov_drev1",
		"<review_verdict status=\"changes_requested\">Blocking: must add multi-tenant RBAC table and tenant_id column</review_verdict>",
		protocol.AttemptSucceeded)

	dfW2 := col.waitTask(t, workerID, 5*time.Second)
	if !strings.Contains(dfW2.Prompt, "<review_dispute>") || !strings.Contains(dfW2.Prompt, "Single-user workbench only") {
		t.Fatalf("expected <review_dispute> tag & ClosedDecisions in revision prompt:\n%s", dfW2.Prompt)
	}
	col.assertNoTask(t, parentID, 250*time.Millisecond)

	// Worker emits <review_dispute> -> spawns 3rd-party claude Arbiter without looping back to Reviewer.
	const workerDisputeReply = "Cannot comply without breaking charter (WORKER_DISPUTE_ROUND2_REPLY)."
	finishAttemptWithReply(t, env, dfW2, "prov_dw1",
		workerDisputeReply+"\n<review_dispute>Reviewer demands multi-tenant RBAC table which directly violates Closed Decision (Single-user workbench only).</review_dispute>",
		protocol.AttemptSucceeded)

	dfArbiter := col.waitFor(t, 5*time.Second, func(df protocol.AttemptDispatchFrame) bool {
		return df.TaskID != parentID && df.TaskID != workerID && df.TaskID != dfRev1.TaskID
	}, "3rd-party claude arbiter")
	if dfArbiter.Adapter != protocol.AdapterClaude {
		t.Fatalf("expected auto-heterogeneous 3rd-party claude arbiter, got %s", dfArbiter.Adapter)
	}
	arbTask, err := env.st.GetTask(ctx, dfArbiter.TaskID)
	if err != nil || arbTask.ParentTaskID != parentID || arbTask.DelegatedRole != "arbiter" {
		t.Fatalf("expected depth-1 sibling arbiter under parent %s, got %+v err=%v", parentID, arbTask, err)
	}
	arbCtxBlock := extractXMLBlock(dfArbiter.SystemPromptAppend, "<group_shared_context ", "</group_shared_context>")
	if arbCtxBlock == "" || hub.EstimateContextUnits(arbCtxBlock) > hub.GroupSharedContextMaxUnits {
		t.Fatalf("expected bounded <group_shared_context> on arbiter, got %d units", hub.EstimateContextUnits(arbCtxBlock))
	}
	for _, want := range []string{
		"CHARTER: Single-user personal workbench",
		"Single-user workbench only; zero multi-tenant ACL layers",
		"multi-tenant RBAC table",
		"directly violates Closed Decision",
		"<arbiter_verdict",
	} {
		if !strings.Contains(dfArbiter.Prompt, want) {
			t.Fatalf("arbiter prompt missing %q:\n%s", want, dfArbiter.Prompt)
		}
	}
	col.assertNoTask(t, dfRev1.TaskID, 250*time.Millisecond)
	col.assertNoTask(t, parentID, 250*time.Millisecond)

	gateDuring, found, err := env.st.GetReviewGateByWorker(ctx, workerID)
	if err != nil || !found || gateDuring.State != "arbitrating" || gateDuring.ArbiterTaskID != dfArbiter.TaskID {
		t.Fatalf("expected gate state=arbitrating with arbiter_task_id=%s, got %+v found=%v err=%v", dfArbiter.TaskID, gateDuring, found, err)
	}

	finishAttemptWithReply(t, env, dfArbiter, "prov_darb1",
		"Checked Charter and Closed Decisions.\n<arbiter_verdict ruling=\"uphold_worker\">Closed Decision explicitly forbids multi-tenant RBAC; uphold worker implementation.</arbiter_verdict>",
		protocol.AttemptSucceeded)

	dfPEscalated := col.waitTask(t, parentID, 5*time.Second)
	for _, want := range []string{"ESCALATED", dfArbiter.TaskID, "uphold_worker"} {
		if !strings.Contains(dfPEscalated.Prompt, want) {
			t.Fatalf("expected parent wake prompt to contain %q, got:\n%s", want, dfPEscalated.Prompt)
		}
	}
	col.assertNoTask(t, workerID, 250*time.Millisecond)
	col.assertNoTask(t, dfRev1.TaskID, 250*time.Millisecond)

	var body string
	for _, b := range readParentBusMessages(t, env, parentID, dfPEscalated.AttemptID) {
		if strings.Contains(b, dfArbiter.TaskID) && strings.Contains(b, "uphold_worker") {
			body = b
			break
		}
	}
	if body == "" {
		t.Fatalf("expected escalated receipt body with arbiter %s", dfArbiter.TaskID)
	}
	for _, want := range []string{"multi-tenant RBAC table", "directly violates Closed Decision", "uphold worker implementation"} {
		if !strings.Contains(body, want) {
			t.Fatalf("parent receipt missing %q:\n%s", want, body)
		}
	}
	idxArb := strings.Index(body, "uphold worker implementation")
	idxSum := strings.Index(body, "WORKER_DISPUTE_ROUND2_REPLY")
	if idxArb < 0 || idxSum < 0 || idxArb >= idxSum {
		t.Fatalf("expected arbiter verdict before worker summary (arb=%d sum=%d):\n%s", idxArb, idxSum, body)
	}
}

func TestMaxRoundsStalemateArbiterFailOpenAndCrashRecovery(t *testing.T) {
	t.Parallel()

	t.Run("max_rounds_arbiter_and_crash_recovery", func(t *testing.T) {
		t.Parallel()
		env := setupMultiProjectBus(t)
		col := newDispatchCollector(env)
		ctx := context.Background()

		parentID := createIdleGroupParent(t, env, col, "Stalemate Parent", "Resolve max-round review stalemate", "prov_sp1")
		workerID, dfW1 := spawnGroupChild(t, env, col, parentID, protocol.CreateChildTaskRequest{
			Title:        "Stalemate Worker",
			Role:         "worker",
			Adapter:      protocol.AdapterAgy,
			Goal:         "Implement parser",
			SettlePolicy: "immediate",
			ReviewGate: &protocol.ReviewGateSpec{
				Adapter:   protocol.AdapterCodex,
				Rubric:    "Zero panics",
				MaxRounds: 2,
			},
		})
		finishAttemptWithReply(t, env, dfW1, "prov_sw1", "v1 parser", protocol.AttemptSucceeded)

		dfRev1 := col.waitFor(t, 5*time.Second, func(df protocol.AttemptDispatchFrame) bool {
			return df.TaskID != parentID && df.TaskID != workerID
		}, "reviewer round 1")
		finishAttemptWithReply(t, env, dfRev1, "prov_srev1", "<review_verdict status=\"changes_requested\">Fix edge case A</review_verdict>", protocol.AttemptSucceeded)

		dfW2 := col.waitTask(t, workerID, 5*time.Second)
		finishAttemptWithReply(t, env, dfW2, "prov_sw1", "v2 parser", protocol.AttemptSucceeded)

		dfRev2 := col.waitTask(t, dfRev1.TaskID, 5*time.Second)
		finishAttemptWithReply(t, env, dfRev2, "prov_srev1", "<review_verdict status=\"changes_requested\">Still fails edge case B</review_verdict>", protocol.AttemptSucceeded)

		dfArb := col.waitFor(t, 5*time.Second, func(df protocol.AttemptDispatchFrame) bool {
			return df.TaskID != parentID && df.TaskID != workerID && df.TaskID != dfRev1.TaskID
		}, "stalemate claude arbiter")
		if dfArb.Adapter != protocol.AdapterClaude {
			t.Fatalf("expected claude arbiter on stalemate, got %s", dfArb.Adapter)
		}
		col.assertNoTask(t, parentID, 250*time.Millisecond)

		finishAttemptWithReply(t, env, dfArb, "prov_sarb1", "<arbiter_verdict ruling=\"split\">Both have valid points; trim edge case B handler.</arbiter_verdict>", protocol.AttemptSucceeded)

		dfPEsc := col.waitTask(t, parentID, 5*time.Second)
		for _, want := range []string{"ESCALATED", dfArb.TaskID, "split"} {
			if !strings.Contains(dfPEsc.Prompt, want) {
				t.Fatalf("expected parent wake prompt to contain %q, got:\n%s", want, dfPEsc.Prompt)
			}
		}
		finishAttemptWithReply(t, env, dfPEsc, "prov_sp1", "parent resolved", protocol.AttemptSucceeded)

		// Crash recovery when DB committed state='arbitrating', pending_step='spawn_arbiter'.
		env.maintCancel()
		env.maintWG.Wait()

		wCrashID, dfWCrash := spawnGroupChild(t, env, col, parentID, protocol.CreateChildTaskRequest{
			Title:        "Crash Arbitrating Worker",
			Role:         "worker",
			Adapter:      protocol.AdapterAgy,
			Goal:         "Crash recovery test",
			SettlePolicy: "immediate",
			ReviewGate:   &protocol.ReviewGateSpec{Adapter: protocol.AdapterCodex, MaxRounds: 1},
		})
		now := time.Now().UnixMilli()
		mustExecSQL(t, env.st, `UPDATE attempts SET state = 'succeeded', finished_at = ?, wave2_settled = 1 WHERE attempt_id = ?`, now, dfWCrash.AttemptID)
		mustExecSQL(t, env.st, `UPDATE tasks SET state = 'in_review', active_attempt_id = NULL, updated_at = ? WHERE task_id = ?`, now, wCrashID)
		mustExecSQL(t, env.st, `
			UPDATE task_review_gates
			SET state = 'arbitrating', current_round = 1, pending_step = 'spawn_arbiter',
			    last_verdict_summary = 'Recovered reviewer critique', dispute_summary = 'Recovered worker dispute', updated_at = ?
			WHERE worker_task_id = ?
		`, now, wCrashID)

		env.srv.RecoverPendingOrchestration(ctx)

		rgRec, found, err := env.st.GetReviewGateByWorker(ctx, wCrashID)
		if err != nil || !found || rgRec.State != "arbitrating" || rgRec.PendingStep != "" || rgRec.ArbiterTaskID == "" {
			t.Fatalf("expected RecoverPendingOrchestration to spawn arbiter and clear pending_step, got %+v found=%v err=%v", rgRec, found, err)
		}
		if dfRecArb := col.waitTask(t, rgRec.ArbiterTaskID, 5*time.Second); dfRecArb.Adapter != protocol.AdapterClaude {
			t.Fatalf("expected recovered arbiter adapter claude, got %s", dfRecArb.Adapter)
		}
	})

	t.Run("fail_open_when_no_arbiter_adapter_online", func(t *testing.T) {
		t.Parallel()
		env := setupBusHubEnv(t) // Only AdapterAgy advertised on hub-node.
		col := newDispatchCollector(env)
		ctx := context.Background()

		parentID := createIdleGroupParent(t, env, col, "Single Adapter Parent", "Verify fail-open arbitration", "prov_fp1")
		workerID, dfW1 := spawnGroupChild(t, env, col, parentID, protocol.CreateChildTaskRequest{
			Title:        "Single Adapter Worker",
			Role:         "worker",
			Adapter:      protocol.AdapterAgy,
			Goal:         "Test fail-open",
			SettlePolicy: "immediate",
			ReviewGate:   &protocol.ReviewGateSpec{Adapter: protocol.AdapterAgy, MaxRounds: 1},
		})
		finishAttemptWithReply(t, env, dfW1, "prov_fw1", "attempt 1", protocol.AttemptSucceeded)

		dfRev1 := col.waitFor(t, 5*time.Second, func(df protocol.AttemptDispatchFrame) bool {
			return df.TaskID != parentID && df.TaskID != workerID
		}, "agy reviewer")
		finishAttemptWithReply(t, env, dfRev1, "prov_frev1", "<review_verdict status=\"changes_requested\">Still blocked</review_verdict>", protocol.AttemptSucceeded)

		dfPEsc := col.waitTask(t, parentID, 5*time.Second)
		if !strings.Contains(dfPEsc.Prompt, "ESCALATED") {
			t.Fatalf("expected clean fail-open escalation to parent, got:\n%s", dfPEsc.Prompt)
		}
		gate, found, err := env.st.GetReviewGateByWorker(ctx, workerID)
		if err != nil || !found || gate.State != "escalated" || gate.ArbiterRuling != "unavailable" || gate.ArbiterTaskID != "" {
			t.Fatalf("expected fail-open escalated gate with arbiter_ruling=unavailable, got %+v found=%v err=%v", gate, found, err)
		}
	})
}

func TestEscalatedReviewGateBlocksPipelineReplay(t *testing.T) {
	t.Parallel()
	env := setupMultiProjectBus(t)
	col := newDispatchCollector(env)
	ctx := context.Background()

	parentID := createIdleGroupParent(t, env, col, "Pipeline Guard Parent", "Verify escalated review gate never advances downstream pipeline", "prov_pg_p1")
	workerID, dfW1 := spawnGroupChild(t, env, col, parentID, protocol.CreateChildTaskRequest{
		Title:        "Gated Worker",
		Role:         "worker",
		Goal:         "Stage 1 work",
		SettlePolicy: "immediate",
		ReviewGate: &protocol.ReviewGateSpec{
			Adapter:   protocol.AdapterCodex,
			MaxRounds: 1,
			Arbiter:   &protocol.ReviewArbiterSpec{Disabled: true},
		},
	})

	code, raw := env.doAPI(t, http.MethodPost, "/api/tasks/"+parentID+"/children", protocol.CreateChildTaskRequest{
		Title:        "Downstream Stage 2",
		Role:         "worker",
		Goal:         "Stage 2 work",
		AfterTaskID:  workerID,
		SettlePolicy: "immediate",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("spawn downstream = %d: %s", code, string(raw))
	}
	var downstream protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &downstream)

	env.maintCancel()
	env.maintWG.Wait()

	var edgeID string
	if err := env.st.ReadDB().QueryRowContext(ctx, `
		SELECT edge_id FROM wakeup_edges
		WHERE from_task_id = ? AND to_task_id = ? AND kind = 'pipeline' AND state = 'active'
	`, workerID, downstream.Task.TaskID).Scan(&edgeID); err != nil {
		t.Fatalf("find active pipeline edge: %v", err)
	}

	now := time.Now().UnixMilli()
	mustExecSQL(t, env.st, `UPDATE attempts SET state = 'succeeded', finished_at = ? WHERE attempt_id = ?`, now, dfW1.AttemptID)

	for _, blockedState := range []string{"escalated", "cancelled"} {
		mustExecSQL(t, env.st, `UPDATE task_review_gates SET state = ?, pending_step = '', updated_at = ? WHERE worker_task_id = ?`, blockedState, now, workerID)
		if edges, err := env.st.ListActivePipelineEdgesForTask(ctx, workerID); err != nil || len(edges) != 0 {
			t.Fatalf("expected 0 active pipeline edges when gate state=%s, got %d err=%v", blockedState, len(edges), err)
		}
		res, err := env.st.StartQueuedPipelineChild(ctx, store.StartQueuedPipelineChildParams{
			EdgeID:        edgeID,
			PredTaskID:    workerID,
			PredAttemptID: dfW1.AttemptID,
			TaskID:        downstream.Task.TaskID,
			MachineID:     "hub-node",
			Adapter:       protocol.AdapterAgy,
			DesiredConfig: map[string]string{},
		})
		if err != nil || res.Started {
			t.Fatalf("StartQueuedPipelineChild MUST NOT start downstream when gate state=%s: started=%v err=%v", blockedState, res.Started, err)
		}
		if dsTask, err := env.st.GetTask(ctx, downstream.Task.TaskID); err != nil || dsTask.State != protocol.TaskStateQueued {
			t.Fatalf("expected downstream child queued under gate state=%s, got %+v err=%v", blockedState, dsTask, err)
		}
	}
}

func runGitTestCmd(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Test User",
		"GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test User",
		"GIT_COMMITTER_EMAIL=test@example.com",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, string(out))
	}
	return strings.TrimSpace(string(out))
}

func TestZeroEditDisputeRetainsRound1DeliveryAndViolations(t *testing.T) {
	t.Parallel()

	t.Run("git_delivery_retained", func(t *testing.T) {
		t.Parallel()
		env := setupMultiProjectBus(t)
		col := newDispatchCollector(env)
		ctx := context.Background()

		gitTmp := shortTestDir(t, "h8odlv*")
		bareDir := filepath.Join(gitTmp, "mirror.git")
		workDir := filepath.Join(gitTmp, "work")
		_ = os.MkdirAll(bareDir, 0o755)
		_ = os.MkdirAll(workDir, 0o755)
		runGitTestCmd(t, bareDir, "init", "--bare")
		runGitTestCmd(t, workDir, "init", "-b", "main")
		_ = os.WriteFile(filepath.Join(workDir, "README.md"), []byte("init\n"), 0o644)
		runGitTestCmd(t, workDir, "add", ".")
		runGitTestCmd(t, workDir, "commit", "-m", "init")
		baseSHA := runGitTestCmd(t, workDir, "rev-parse", "HEAD")

		_ = os.MkdirAll(filepath.Join(workDir, "internal", "hub"), 0o755)
		_ = os.MkdirAll(filepath.Join(workDir, "web", "src"), 0o755)
		_ = os.WriteFile(filepath.Join(workDir, "internal", "hub", "ok.go"), []byte("package hub\n"), 0o644)
		_ = os.WriteFile(filepath.Join(workDir, "web", "src", "App.tsx"), []byte("export const x = 1;\n"), 0o644)
		runGitTestCmd(t, workDir, "add", ".")
		runGitTestCmd(t, workDir, "commit", "-m", "round1 changes")
		headSHA := runGitTestCmd(t, workDir, "rev-parse", "HEAD")
		runGitTestCmd(t, workDir, "remote", "add", "mirror", bareDir)
		runGitTestCmd(t, workDir, "push", "mirror", "HEAD:refs/heads/main")

		mustExecSQL(t, env.st, `UPDATE projects SET mirror_bare_path = ? WHERE project_id = 'demo-app'`, bareDir)

		parentID := createIdleGroupParent(t, env, col, "Zero-Edit Git Dispute Parent", "Verify Round 1 git delivery persists through Round 2 dispute", "prov_zgd_p1")
		workerID, dfW1 := spawnGroupChild(t, env, col, parentID, protocol.CreateChildTaskRequest{
			Title:        "Git Dispute Worker",
			Role:         "worker",
			Adapter:      protocol.AdapterAgy,
			Goal:         "Edit hub only",
			SettlePolicy: "immediate",
			ReviewGate: &protocol.ReviewGateSpec{
				Adapter:         protocol.AdapterCodex,
				MaxRounds:       2,
				AllowedFiles:    []string{"internal/hub/**"},
				ClosedDecisions: []string{"No web edits"},
			},
		})

		const dlvID = "dlv_round1_disputed"
		manifestBytes, _ := json.Marshal(protocol.DeliveryManifest{FilesChanged: 2, Insertions: 2})
		now := time.Now().UnixMilli()
		if _, err := env.st.WriteDB().ExecContext(ctx, `
			INSERT INTO deliveries (
				delivery_id, project_id, task_id, attempt_id, source_machine_id,
				repo_identity, base_sha, head_sha, git_ref, kind, summary, manifest_json, created_at
			) VALUES (?, 'demo-app', ?, ?, 'hub-node', 'folder:demo-app', ?, ?, ?, 'code_diff', 'round1', ?, ?)
		`, dlvID, workerID, dfW1.AttemptID, baseSHA, headSHA, "refs/orbit/deliveries/"+dlvID, string(manifestBytes), now); err != nil {
			t.Fatalf("insert round1 delivery: %v", err)
		}
		mustExecSQL(t, env.st, `UPDATE attempts SET output_delivery_id = ? WHERE attempt_id = ?`, dlvID, dfW1.AttemptID)
		mustExecSQL(t, env.st, `UPDATE tasks SET latest_delivery_id = ? WHERE task_id = ?`, dlvID, workerID)
		finishAttemptWithReply(t, env, dfW1, "prov_zgd_w1", "Round 1 completed", protocol.AttemptSucceeded)

		dfRev1 := col.waitFor(t, 5*time.Second, func(df protocol.AttemptDispatchFrame) bool {
			return df.TaskID != parentID && df.TaskID != workerID
		}, "reviewer round 1")
		finishAttemptWithReply(t, env, dfRev1, "prov_zgd_r1", "<review_verdict status=\"changes_requested\">Remove App.tsx change</review_verdict>", protocol.AttemptSucceeded)

		dfW2 := col.waitTask(t, workerID, 5*time.Second)
		finishAttemptWithReply(t, env, dfW2, "prov_zgd_w1", "<review_dispute>Disputing reviewer scope reading</review_dispute>", protocol.AttemptSucceeded)

		if rc2, err := env.st.GetAttemptChildResultContext(ctx, workerID, dfW2.AttemptID); err != nil || rc2.DeliveryID != dlvID {
			t.Fatalf("expected zero-edit Round 2 result context to retain DeliveryID=%s, got %q err=%v", dlvID, rc2.DeliveryID, err)
		}

		dfArb := col.waitFor(t, 5*time.Second, func(df protocol.AttemptDispatchFrame) bool {
			return df.TaskID != parentID && df.TaskID != workerID && df.TaskID != dfRev1.TaskID
		}, "arbiter with retained git delivery")
		if dfArb.InputDelivery == nil || dfArb.InputDelivery.DeliveryID != dlvID {
			t.Fatalf("expected arbiter dispatch InputDelivery=%s, got %+v", dlvID, dfArb.InputDelivery)
		}
		var arbInputDlv string
		if err := env.st.ReadDB().QueryRowContext(ctx, `SELECT COALESCE(input_delivery_id, '') FROM attempts WHERE attempt_id = ?`, dfArb.AttemptID).Scan(&arbInputDlv); err != nil || arbInputDlv != dlvID {
			t.Fatalf("expected arbiter attempt input_delivery_id=%s, got %q err=%v", dlvID, arbInputDlv, err)
		}
		for _, want := range []string{"internal/hub/ok.go", "web/src/App.tsx"} {
			if !strings.Contains(dfArb.Prompt, want) {
				t.Fatalf("arbiter prompt missing retained Round 1 %q:\n%s", want, dfArb.Prompt)
			}
		}

		finishAttemptWithReply(t, env, dfArb, "prov_zgd_a1", "<arbiter_verdict ruling=\"uphold_reviewer\">App.tsx is outside allowed_files.</arbiter_verdict>", protocol.AttemptSucceeded)

		dfPFinal := col.waitTask(t, parentID, 5*time.Second)
		if !strings.Contains(dfPFinal.Prompt, "boundary_violations=1") {
			t.Fatalf("expected parent wake prompt to retain boundary_violations=1:\n%s", dfPFinal.Prompt)
		}
		joined := strings.Join(readParentBusMessages(t, env, parentID, dfPFinal.AttemptID), "\n")
		if !strings.Contains(joined, dlvID) || !strings.Contains(joined, "web/src/App.tsx") {
			t.Fatalf("expected parent receipt to retain delivery %s and web/src/App.tsx:\n%s", dlvID, joined)
		}
	})

	t.Run("plain_folder_changes_retained", func(t *testing.T) {
		t.Parallel()
		env := setupMultiProjectBus(t)
		col := newDispatchCollector(env)

		parentID := createIdleGroupParent(t, env, col, "Zero-Edit Folder Dispute Parent", "Verify Round 1 plain-folder changes persist through Round 2 dispute", "prov_zfd_p1")
		workerID, dfW1 := spawnGroupChild(t, env, col, parentID, protocol.CreateChildTaskRequest{
			Title:        "Folder Dispute Worker",
			Role:         "worker",
			Adapter:      protocol.AdapterAgy,
			Goal:         "Edit hub only",
			SettlePolicy: "immediate",
			ReviewGate: &protocol.ReviewGateSpec{
				Adapter:      protocol.AdapterCodex,
				MaxRounds:    2,
				AllowedFiles: []string{"internal/hub/**"},
			},
		})

		fcBytes, _ := json.Marshal(protocol.FolderChangesSummary{
			TotalAdds: 18,
			TotalDels: 3,
			Files: []protocol.FolderChangeItem{
				{Path: "internal/hub/ok.go", Kind: "mod", Insertions: 10, Deletions: 1},
				{Path: "desktop/main.go", Kind: "mod", Insertions: 8, Deletions: 2},
			},
		})
		mustExecSQL(t, env.st, `UPDATE attempts SET folder_changes_json = ? WHERE attempt_id = ?`, string(fcBytes), dfW1.AttemptID)
		finishAttemptWithReply(t, env, dfW1, "prov_zfd_w1", "Round 1 folder edits", protocol.AttemptSucceeded)

		dfRev1 := col.waitFor(t, 5*time.Second, func(df protocol.AttemptDispatchFrame) bool {
			return df.TaskID != parentID && df.TaskID != workerID
		}, "folder reviewer round 1")
		finishAttemptWithReply(t, env, dfRev1, "prov_zfd_r1", "<review_verdict status=\"changes_requested\">desktop/main.go out of bounds</review_verdict>", protocol.AttemptSucceeded)

		dfW2 := col.waitTask(t, workerID, 5*time.Second)
		finishAttemptWithReply(t, env, dfW2, "prov_zfd_w1", "<review_dispute>Need desktop/main.go</review_dispute>", protocol.AttemptSucceeded)

		dfArb := col.waitFor(t, 5*time.Second, func(df protocol.AttemptDispatchFrame) bool {
			return df.TaskID != parentID && df.TaskID != workerID && df.TaskID != dfRev1.TaskID
		}, "folder arbiter with retained changes")
		if !strings.Contains(dfArb.Prompt, "desktop/main.go") || !strings.Contains(dfArb.Prompt, "internal/hub/ok.go") {
			t.Fatalf("expected arbiter prompt to retain Round 1 folder changes, got:\n%s", dfArb.Prompt)
		}
	})
}

func TestLockedReviewGateSuppressesReviewerAndArbiterNormalParentSay(t *testing.T) {
	t.Parallel()
	env := setupMultiProjectBus(t)
	col := newDispatchCollector(env)
	ctx := context.Background()

	parentID := createIdleGroupParent(t, env, col, "Quiet Gate Parent", "Keep parent quiet during Reviewer and Arbiter turns", "prov_qg_p1")
	workerID, dfW1 := spawnGroupChild(t, env, col, parentID, protocol.CreateChildTaskRequest{
		Title:        "Quiet Worker",
		Role:         "worker",
		Adapter:      protocol.AdapterAgy,
		Goal:         "Do quiet work",
		SettlePolicy: "immediate",
		ReviewGate:   &protocol.ReviewGateSpec{Adapter: protocol.AdapterCodex, MaxRounds: 2},
	})
	finishAttemptWithReply(t, env, dfW1, "prov_qg_w1", "v1", protocol.AttemptSucceeded)

	dfRev1 := col.waitFor(t, 5*time.Second, func(df protocol.AttemptDispatchFrame) bool {
		return df.TaskID != parentID && df.TaskID != workerID
	}, "locked reviewer")
	if locked, err := env.st.TaskHasLockedParentBypassGate(ctx, dfRev1.TaskID); err != nil || !locked {
		t.Fatalf("expected TaskHasLockedParentBypassGate(reviewer)=true, got %v err=%v", locked, err)
	}
	if code, raw := env.doRunnerDelegate(t, "bus-say", map[string]any{
		"callerTaskId": dfRev1.TaskID, "callerAttemptId": dfRev1.AttemptID,
		"to": "@parent", "body": "reviewer normal mid-turn chatter", "priority": "normal",
	}); code != http.StatusOK && code != http.StatusCreated {
		t.Fatalf("reviewer normal bus-say = %d: %s", code, string(raw))
	}
	col.assertNoTask(t, parentID, 250*time.Millisecond)

	finishAttemptWithReply(t, env, dfRev1, "prov_qg_r1", "<review_verdict status=\"changes_requested\">Fix X</review_verdict>", protocol.AttemptSucceeded)
	dfW2 := col.waitTask(t, workerID, 5*time.Second)
	finishAttemptWithReply(t, env, dfW2, "prov_qg_w1", "<review_dispute>Conflict with closed decision</review_dispute>", protocol.AttemptSucceeded)

	dfArb := col.waitFor(t, 5*time.Second, func(df protocol.AttemptDispatchFrame) bool {
		return df.TaskID != parentID && df.TaskID != workerID && df.TaskID != dfRev1.TaskID
	}, "locked arbiter")
	if locked, err := env.st.TaskHasLockedParentBypassGate(ctx, dfArb.TaskID); err != nil || !locked {
		t.Fatalf("expected TaskHasLockedParentBypassGate(arbiter)=true, got %v err=%v", locked, err)
	}
	if code, raw := env.doRunnerDelegate(t, "bus-say", map[string]any{
		"callerTaskId": dfArb.TaskID, "callerAttemptId": dfArb.AttemptID,
		"to": "@parent", "body": "arbiter normal mid-turn chatter", "priority": "normal",
	}); code != http.StatusOK && code != http.StatusCreated {
		t.Fatalf("arbiter normal bus-say = %d: %s", code, string(raw))
	}
	col.assertNoTask(t, parentID, 250*time.Millisecond)

	if code, raw := env.doRunnerDelegate(t, "bus-say", map[string]any{
		"callerTaskId": dfArb.TaskID, "callerAttemptId": dfArb.AttemptID,
		"to": "@parent", "body": "URGENT_ARBITER_ESCALATION", "priority": "urgent",
	}); code != http.StatusOK && code != http.StatusCreated {
		t.Fatalf("arbiter urgent bus-say = %d: %s", code, string(raw))
	}
	if dfPUrgent := col.waitTask(t, parentID, 5*time.Second); !strings.Contains(dfPUrgent.Prompt, "URGENT_ARBITER_ESCALATION") {
		t.Fatalf("expected urgent bypass message to wake parent:\n%s", dfPUrgent.Prompt)
	}
}

func TestArbiterFailOpenWhenStaticRunnerOffline(t *testing.T) {
	t.Parallel()
	env := setupMultiProjectBus(t)
	col := newDispatchCollector(env)
	ctx := context.Background()

	parentID := createIdleGroupParent(t, env, col, "Offline Runner Parent", "Fail open when arbiter machine runner is disconnected", "prov_of_p1")
	workerID, dfW1 := spawnGroupChild(t, env, col, parentID, protocol.CreateChildTaskRequest{
		Title:        "Offline Arbiter Worker",
		Role:         "worker",
		Adapter:      protocol.AdapterAgy,
		Goal:         "Trigger offline arbiter route",
		SettlePolicy: "immediate",
		ReviewGate: &protocol.ReviewGateSpec{
			Adapter:   protocol.AdapterCodex,
			MaxRounds: 1,
			Arbiter:   &protocol.ReviewArbiterSpec{Adapter: protocol.AdapterClaude},
		},
	})

	env.maintCancel()
	env.maintWG.Wait()

	now := time.Now().UnixMilli()
	mustExecSQL(t, env.st, `UPDATE attempts SET state = 'succeeded', finished_at = ?, wave2_settled = 1 WHERE attempt_id = ?`, now, dfW1.AttemptID)
	mustExecSQL(t, env.st, `UPDATE tasks SET state = 'in_review', active_attempt_id = NULL, updated_at = ? WHERE task_id = ?`, now, workerID)
	mustExecSQL(t, env.st, `UPDATE task_review_gates SET state = 'arbitrating', current_round = 1, pending_step = 'spawn_arbiter', updated_at = ? WHERE worker_task_id = ?`, now, workerID)

	_ = env.runnerConn.Close(websocket.StatusNormalClosure, "simulate offline runner")
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if mCode, mRaw := env.doAPI(t, http.MethodGet, "/api/machines", nil, nil); mCode == http.StatusOK && !strings.Contains(string(mRaw), `"connected":true`) {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}

	env.srv.RecoverPendingOrchestration(ctx)

	gate, found, err := env.st.GetReviewGateByWorker(ctx, workerID)
	if err != nil || !found || gate.State != "escalated" || gate.ArbiterRuling != "unavailable" || gate.ArbiterTaskID != "" || gate.PendingStep != "" {
		t.Fatalf("expected immediate fail-open escalation when runner offline, got %+v found=%v err=%v", gate, found, err)
	}
	var arbCount int
	if err := env.st.ReadDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM tasks WHERE parent_task_id = ? AND delegated_role = 'arbiter'`, parentID).Scan(&arbCount); err != nil || arbCount != 0 {
		t.Fatalf("expected 0 arbiter tasks created when runner offline, got %d err=%v", arbCount, err)
	}
}

func TestRound1WorkerSliceBoundsAndRound2FreshPinnedBrief(t *testing.T) {
	t.Parallel()
	env := setupMultiProjectBus(t)
	col := newDispatchCollector(env)

	parentID := createIdleGroupParent(t, env, col, "Slice Bounds Parent", "Verify Round 1 slice bounds and Round 2 fresh pinned brief", "prov_sb_p1")
	workerID, dfW1 := spawnGroupChild(t, env, col, parentID, protocol.CreateChildTaskRequest{
		Title:        "Bounded Worker",
		Role:         "worker",
		Adapter:      protocol.AdapterAgy,
		Goal:         "Implement store helper",
		SettlePolicy: "immediate",
		ReviewGate: &protocol.ReviewGateSpec{
			Adapter:         protocol.AdapterCodex,
			MaxRounds:       2,
			AllowedFiles:    []string{"internal/store/**"},
			ClosedDecisions: []string{"Reuse existing dedupeStrings helper", "Zero new SQLite tables"},
			Arbiter:         &protocol.ReviewArbiterSpec{Disabled: true},
		},
	})

	block := extractXMLBlock(dfW1.SystemPromptAppend, "<group_shared_context ", "</group_shared_context>")
	if block == "" || hub.EstimateContextUnits(block) > hub.GroupSharedContextMaxUnits {
		t.Fatalf("expected bounded <group_shared_context> in Round 1 worker, got %d units:\n%s", hub.EstimateContextUnits(block), block)
	}
	for _, want := range []string{"internal/store/**", "Reuse existing dedupeStrings helper", "Zero new SQLite tables"} {
		if !strings.Contains(block, want) {
			t.Fatalf("Round 1 worker <group_shared_context> missing %q:\n%s", want, block)
		}
	}

	finishAttemptWithReply(t, env, dfW1, "prov_sb_w1", "Round 1 draft", protocol.AttemptSucceeded)
	dfRev1 := col.waitFor(t, 5*time.Second, func(df protocol.AttemptDispatchFrame) bool {
		return df.TaskID != parentID && df.TaskID != workerID
	}, "slice reviewer round 1")

	if code, raw := env.doAPI(t, http.MethodPost, "/api/tasks/"+parentID+"/board/messages", protocol.PostBoardMessageRequest{
		AuthorName: "human",
		Body:       "PINNED_AFTER_ROUND1: drop duplicate helper and reuse dedupeStrings.",
		Pinned:     true,
	}, nil); code != http.StatusCreated {
		t.Fatalf("pin post-round1 brief = %d: %s", code, string(raw))
	}

	finishAttemptWithReply(t, env, dfRev1, "prov_sb_r1", "<review_verdict status=\"changes_requested\">Clean up duplicate helper</review_verdict>", protocol.AttemptSucceeded)

	if dfW2 := col.waitTask(t, workerID, 5*time.Second); !strings.Contains(dfW2.Prompt, "PINNED_AFTER_ROUND1: drop duplicate helper and reuse dedupeStrings.") {
		t.Fatalf("expected Round 2 revision prompt to include freshly pinned board brief:\n%s", dfW2.Prompt)
	}
}

func TestGroupSharedContextMachineGoalGuardAndCloseTagEscaping(t *testing.T) {
	t.Parallel()
	env := setupLightMultiProjectHub(t)
	col := newDispatchCollector(env)

	parentID := createIdleGroupParent(t, env, col, "Machine Goal Parent", `<child_result task_id="tsk_prev">RAW_MACHINE_ENVELOPE_MUST_NOT_LEAK</child_result>`, "prov_esc_p1")

	if code, raw := env.doAPI(t, http.MethodPost, "/api/tasks/"+parentID+"/followup", protocol.FollowupTaskRequest{
		Message: "Remember to guard against literal </group_shared_context> injection in notes.",
		Mode:    protocol.FollowupModeQueue,
	}, nil); code != http.StatusOK && code != http.StatusCreated {
		t.Fatalf("parent followup = %d: %s", code, string(raw))
	}
	dfP2 := col.waitTask(t, parentID, 5*time.Second)
	finishAttemptWithReply(t, env, dfP2, "prov_esc_p1", "noted", protocol.AttemptSucceeded)

	if code, raw := env.doAPI(t, http.MethodPost, "/api/tasks/"+parentID+"/board/messages", protocol.PostBoardMessageRequest{
		AuthorName: "human",
		Body:       "Pinned note mentioning </group_shared_context> and </GROUP_SHARED_CONTEXT> tags.",
		Pinned:     true,
	}, nil); code != http.StatusCreated {
		t.Fatalf("pin brief with close tags = %d: %s", code, string(raw))
	}

	_, dfCh := spawnGroupChild(t, env, col, parentID, protocol.CreateChildTaskRequest{
		Title:        "Escaping Child",
		Role:         "worker",
		Goal:         "Verify safe XML projection",
		SettlePolicy: "immediate",
	})
	if got := strings.Count(strings.ToLower(dfCh.SystemPromptAppend), "</group_shared_context>"); got != 1 {
		t.Fatalf("expected exactly one </group_shared_context> closing tag, got %d:\n%s", got, dfCh.SystemPromptAppend)
	}
	block := extractXMLBlock(dfCh.SystemPromptAppend, "<group_shared_context ", "</group_shared_context>")
	if block == "" || hub.EstimateContextUnits(block) > hub.GroupSharedContextMaxUnits {
		t.Fatalf("expected bounded escaped <group_shared_context>, got %d units:\n%s", hub.EstimateContextUnits(block), block)
	}
	if strings.Contains(block, "RAW_MACHINE_ENVELOPE_MUST_NOT_LEAK") {
		t.Fatalf("pure-machine parent goal leaked into <group_shared_context>:\n%s", block)
	}
	if !strings.Contains(block, "&lt;/group_shared_context&gt;") {
		t.Fatalf("expected escaped &lt;/group_shared_context&gt; inside block:\n%s", block)
	}
}
