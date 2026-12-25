package hub_test

import (
	"context"
	"encoding/json"
	"fmt"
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

func TestGroupSharedContextProjectionAndRoleFraming(t *testing.T) {
	t.Parallel()
	env := setupMultiProjectBus(t)
	col := newDispatchCollector(env)
	ctx := context.Background()

	// Create top-level Parent with verified human goal.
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

	// Record an explicit active goal on Parent.
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+parent.Task.TaskID+"/context/goals", protocol.UpdateTaskGoalRequest{
		Action: protocol.GoalActionStart,
		Title:  "Ship zero-table ReviewGate Arbiter cleanly",
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("start goal = %d: %s", code, string(raw))
	}

	// Record one confirmed_human decision and one candidate_unverified decision (via agent actor).
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+parent.Task.TaskID+"/context/decisions", protocol.RecordContextDecisionRequest{
		RuleID: "no_new_tables",
		Change: protocol.DecisionRestrict,
		Effect: protocol.ContextDecisionEffect{
			Summary: "Never add new SQLite tables; extend existing tables only",
			Why:     "Keep handover and schema migration minimal",
		},
	}, nil)
	if code != http.StatusCreated {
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
			Effect: protocol.ContextDecisionEffect{
				Summary: "UNVERIFIED_CANDIDATE_MUST_NOT_LEAK",
			},
		},
	}); err != nil {
		t.Fatalf("record candidate_unverified decision: %v", err)
	}

	// Post one unpinned board message and one pinned board brief (plus verify delegate pinned post).
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+parent.Task.TaskID+"/board/messages", protocol.PostBoardMessageRequest{
		AuthorName: "human",
		Body:       "UNPINNED_CHATTER_SHOULD_NOT_PROJECT",
		Pinned:     false,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("post unpinned board msg = %d: %s", code, string(raw))
	}
	code, raw = env.doRunnerDelegate(t, "board-post", map[string]any{
		"parentTaskId":    parent.Task.TaskID,
		"parentAttemptId": dfP1.AttemptID,
		"body":            "PINNED_RESEARCH_FACT: verified SQLite WAL check passes with zero CGO.",
		"pinned":          true,
	})
	if code != http.StatusCreated {
		t.Fatalf("delegate pinned board-post = %d: %s", code, string(raw))
	}
	var pinnedResp protocol.BoardMessage
	if err := json.Unmarshal(raw, &pinnedResp); err != nil || !pinnedResp.Pinned {
		t.Fatalf("expected pinned=true board message response, got %s", string(raw))
	}

	// Also add an oversized pinned brief to verify <= 800 context units cap + intact closing tag.
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+parent.Task.TaskID+"/board/messages", protocol.PostBoardMessageRequest{
		AuthorName: "human",
		Body:       "PINNED_CHARTER_OVERSIZE: " + strings.Repeat("Detailed technical specification notes for child alignment. ", 60) + "Must preserve single-user simplicity.",
		Pinned:     true,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("post oversized pinned board msg = %d: %s", code, string(raw))
	}

	finishAttemptWithReply(t, env, dfP1, "prov_gc_p1", "parent ready", protocol.AttemptSucceeded)

	// Spawn a researcher child and a worker child and verify both receive <group_shared_context>
	// in SystemPromptAppend (<= 800 units, intact closing tag, excluding candidate_unverified & unpinned)
	// alongside their role-specific guidance, without polluting df.Prompt.
	for _, tc := range []struct {
		role         string
		wantGuidance string
	}{
		{role: "researcher", wantGuidance: "Role Perspective (Researcher"},
		{role: "worker", wantGuidance: "Role Perspective (Worker"},
	} {
		code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+parent.Task.TaskID+"/children", protocol.CreateChildTaskRequest{
			Title:        "Child " + tc.role,
			Role:         tc.role,
			Goal:         "Execute " + tc.role + " task",
			SettlePolicy: "immediate",
		}, nil)
		if code != http.StatusCreated {
			t.Fatalf("spawn %s = %d: %s", tc.role, code, string(raw))
		}
		var ch protocol.CreateTaskResponse
		_ = json.Unmarshal(raw, &ch)
		dfCh := col.waitTask(t, ch.Task.TaskID, 5*time.Second)

		if strings.Contains(dfCh.Prompt, "<group_shared_context") {
			t.Fatalf("expected <group_shared_context> in SystemPromptAppend, NOT df.Prompt, got prompt:\n%s", dfCh.Prompt)
		}
		if !strings.Contains(dfCh.SystemPromptAppend, tc.wantGuidance) {
			t.Fatalf("expected %q in SystemPromptAppend for role=%s, got:\n%s", tc.wantGuidance, tc.role, dfCh.SystemPromptAppend)
		}

		block := extractXMLBlock(dfCh.SystemPromptAppend, "<group_shared_context ", "</group_shared_context>")
		if block == "" {
			t.Fatalf("missing intact <group_shared_context>...</group_shared_context> block in SystemPromptAppend:\n%s", dfCh.SystemPromptAppend)
		}
		if units := hub.EstimateContextUnits(block); units > hub.GroupSharedContextMaxUnits {
			t.Fatalf("expected <group_shared_context> <= %d units, got %d:\n%s", hub.GroupSharedContextMaxUnits, units, block)
		}
		if !strings.Contains(block, "Ship zero-table ReviewGate Arbiter cleanly") {
			t.Fatalf("expected active parent goal in <group_shared_context>, got:\n%s", block)
		}
		if !strings.Contains(block, "Never add new SQLite tables") {
			t.Fatalf("expected confirmed_human decision in <group_shared_context>, got:\n%s", block)
		}
		if strings.Contains(block, "UNVERIFIED_CANDIDATE_MUST_NOT_LEAK") {
			t.Fatalf("candidate_unverified decision leaked into <group_shared_context>:\n%s", block)
		}
		if strings.Contains(block, "UNPINNED_CHATTER_SHOULD_NOT_PROJECT") {
			t.Fatalf("unpinned board message leaked into <group_shared_context>:\n%s", block)
		}
		if !strings.Contains(block, "Must preserve single-user simplicity.") {
			t.Fatalf("expected polarity-safe closing constraint from pinned charter in <group_shared_context>, got:\n%s", block)
		}
		finishAttemptWithReply(t, env, dfCh, "prov_"+tc.role, "done", protocol.AttemptSucceeded)
		dfPWake := col.waitTask(t, parent.Task.TaskID, 5*time.Second)
		finishAttemptWithReply(t, env, dfPWake, "prov_gc_p1", "acked", protocol.AttemptSucceeded)
	}
}

func TestAllowedFilesBoundaryViolationAndDeliveryAnatomySurfacing(t *testing.T) {
	t.Parallel()
	env := setupMultiProjectBus(t)
	col := newDispatchCollector(env)
	ctx := context.Background()

	code, raw := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title: "Boundary Parent",
		Goal:  "Verify boundary checking and delivery anatomy",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create parent = %d: %s", code, string(raw))
	}
	var parent protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &parent)
	dfP1 := col.waitTask(t, parent.Task.TaskID, 5*time.Second)
	finishAttemptWithReply(t, env, dfP1, "prov_bp1", "ready", protocol.AttemptSucceeded)

	// Pin a Group Brief on Parent's board.
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+parent.Task.TaskID+"/board/messages", protocol.PostBoardMessageRequest{
		AuthorName: "human",
		Body:       "PINNED_SCOPE_CHARTER: Only touch internal/hub/** and cmd/h8o/child.go.",
		Pinned:     true,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("post pinned brief = %d: %s", code, string(raw))
	}

	// Spawn Worker with AllowedFiles & ClosedDecisions.
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+parent.Task.TaskID+"/children", protocol.CreateChildTaskRequest{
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
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("spawn worker = %d: %s", code, string(raw))
	}
	var worker protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &worker)
	dfW1 := col.waitTask(t, worker.Task.TaskID, 5*time.Second)

	// Attach plain-folder changes including BOTH allowed files AND an out-of-scope file (web/src/App.tsx).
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

	finishAttemptWithReply(t, env, dfW1, "prov_bw1", "Implemented feature and tweaked App.tsx", protocol.AttemptSucceeded)

	// Reviewer MUST receive Pinned Brief, ClosedDecisions, AllowedFiles, DeliveryAnatomy, AND Boundary violation for web/src/App.tsx!
	dfRev := col.waitFor(t, 5*time.Second, func(df protocol.AttemptDispatchFrame) bool {
		return df.TaskID != parent.Task.TaskID && df.TaskID != worker.Task.TaskID
	}, "reviewer with boundary anatomy")
	if !strings.Contains(dfRev.SystemPromptAppend, "Role Perspective (Reviewer") {
		t.Fatalf("expected reviewer role perspective in SystemPromptAppend, got:\n%s", dfRev.SystemPromptAppend)
	}
	for _, want := range []string{
		"PINNED_SCOPE_CHARTER",
		"No UI component churn",
		"internal/hub/**",
		"internal/hub/group_context.go (+60/-0)",
		"Boundary violations",
		"web/src/App.tsx",
	} {
		if !strings.Contains(dfRev.Prompt, want) {
			t.Fatalf("reviewer prompt missing %q:\n%s", want, dfRev.Prompt)
		}
	}

	// Reviewer approves -> Parent wakes with CONVERGED badge + boundary_violations indicator + full bus_read body with 客观变更骨架 BEFORE 结论摘要!
	finishAttemptWithReply(t, env, dfRev, "prov_brev1", "<review_verdict status=\"approved\">Checked</review_verdict>", protocol.AttemptSucceeded)
	dfPFinal := col.waitTask(t, parent.Task.TaskID, 5*time.Second)

	wantBadge := fmt.Sprintf("[Review Gate: CONVERGED by %s (round 1) · 待主线程终验]", dfRev.TaskID)
	if !strings.Contains(dfPFinal.Prompt, wantBadge) || !strings.Contains(dfPFinal.Prompt, "boundary_violations=1") {
		t.Fatalf("expected parent wake prompt with %q and boundary_violations=1, got:\n%s", wantBadge, dfPFinal.Prompt)
	}

	// Inspect the full receipt body via bus-read (which holds formatChildResultWakeMessage).
	code, raw = env.doRunnerDelegate(t, "bus-read", map[string]any{
		"callerTaskId":    parent.Task.TaskID,
		"callerAttemptId": dfPFinal.AttemptID,
		"include_read":    true,
		"limit":           10,
	})
	if code != http.StatusOK {
		t.Fatalf("parent bus-read = %d: %s", code, string(raw))
	}
	var readResp struct {
		Messages []struct {
			Body string `json:"body"`
		} `json:"messages"`
	}
	_ = json.Unmarshal(raw, &readResp)
	var receiptBody string
	for _, m := range readResp.Messages {
		if strings.Contains(m.Body, "[Orbit 子会话回传]") {
			receiptBody = m.Body
			break
		}
	}
	if receiptBody == "" {
		t.Fatalf("expected full child receipt body in parent mailbox, got: %s", string(raw))
	}
	idxAnatomy := strings.Index(receiptBody, "客观变更骨架:")
	idxSummary := strings.Index(receiptBody, "结论摘要:")
	if idxAnatomy < 0 || idxSummary < 0 || idxAnatomy >= idxSummary {
		t.Fatalf("expected 客观变更骨架 BEFORE 结论摘要 in receipt body (anatomy=%d summary=%d):\n%s", idxAnatomy, idxSummary, receiptBody)
	}
	if !strings.Contains(receiptBody, "web/src/App.tsx") || !strings.Contains(receiptBody, "Boundary violations") {
		t.Fatalf("expected boundary violation for web/src/App.tsx in receipt body:\n%s", receiptBody)
	}
}

func TestWorkerReviewDisputeTriggersThirdPartyHeterogeneousArbiter(t *testing.T) {
	t.Parallel()
	env := setupMultiProjectBus(t)
	col := newDispatchCollector(env)
	ctx := context.Background()

	// Create Parent + pin a Group Charter.
	code, raw := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title: "Dispute Parent",
		Goal:  "Keep workbench strictly single-user without multi-tenant auth layers",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create parent = %d: %s", code, string(raw))
	}
	var parent protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &parent)
	dfP1 := col.waitTask(t, parent.Task.TaskID, 5*time.Second)
	finishAttemptWithReply(t, env, dfP1, "prov_dp1", "ready", protocol.AttemptSucceeded)

	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+parent.Task.TaskID+"/board/messages", protocol.PostBoardMessageRequest{
		AuthorName: "human",
		Body:       "CHARTER: Single-user personal workbench; do NOT add multi-tenant ACL tables.",
		Pinned:     true,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("pin charter = %d: %s", code, string(raw))
	}

	// Spawn agy Worker with codex Reviewer (no explicit arbiter adapter -> auto-selects 3rd-party claude!).
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+parent.Task.TaskID+"/children", protocol.CreateChildTaskRequest{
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
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("spawn worker = %d: %s", code, string(raw))
	}
	var worker protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &worker)
	dfW1 := col.waitTask(t, worker.Task.TaskID, 5*time.Second)
	finishAttemptWithReply(t, env, dfW1, "prov_dw1", "Added ListPinnedBoardMessages", protocol.AttemptSucceeded)

	// Round 1: codex Reviewer rejects demanding an out-of-charter multi-tenant ACL layer.
	dfRev1 := col.waitFor(t, 5*time.Second, func(df protocol.AttemptDispatchFrame) bool {
		return df.TaskID != parent.Task.TaskID && df.TaskID != worker.Task.TaskID
	}, "codex reviewer round 1")
	if dfRev1.Adapter != protocol.AdapterCodex {
		t.Fatalf("expected codex reviewer, got %s", dfRev1.Adapter)
	}
	col.assertNoTask(t, parent.Task.TaskID, 250*time.Millisecond)

	finishAttemptWithReply(t, env, dfRev1, "prov_drev1",
		"<review_verdict status=\"changes_requested\">Blocking: must add multi-tenant RBAC table and tenant_id column</review_verdict>",
		protocol.AttemptSucceeded)

	// Worker receives revision prompt (anti-ratchet, NOT blind "请按审查意见修改").
	dfW2 := col.waitTask(t, worker.Task.TaskID, 5*time.Second)
	if strings.Contains(dfW2.Prompt, "请按审查意见修改") {
		t.Fatalf("revision prompt must not contain blind compliance phrase, got:\n%s", dfW2.Prompt)
	}
	if !strings.Contains(dfW2.Prompt, "<review_dispute>") || !strings.Contains(dfW2.Prompt, "Single-user workbench only") {
		t.Fatalf("expected <review_dispute> guidance & ClosedDecisions in revision prompt, got:\n%s", dfW2.Prompt)
	}
	col.assertNoTask(t, parent.Task.TaskID, 250*time.Millisecond)

	// Worker emits <review_dispute> -> MUST NOT loop back to Reviewer! MUST spawn 3rd-party claude Arbiter!
	finishAttemptWithReply(t, env, dfW2, "prov_dw1",
		"Cannot comply without breaking charter.\n<review_dispute>Reviewer demands multi-tenant RBAC table which directly violates Closed Decision (Single-user workbench only).</review_dispute>",
		protocol.AttemptSucceeded)

	dfArbiter := col.waitFor(t, 5*time.Second, func(df protocol.AttemptDispatchFrame) bool {
		return df.TaskID != parent.Task.TaskID && df.TaskID != worker.Task.TaskID && df.TaskID != dfRev1.TaskID
	}, "3rd-party claude arbiter")
	if dfArbiter.Adapter != protocol.AdapterClaude {
		t.Fatalf("expected auto-heterogeneous 3rd-party claude arbiter (worker=agy, reviewer=codex), got %s", dfArbiter.Adapter)
	}
	arbTask, err := env.st.GetTask(ctx, dfArbiter.TaskID)
	if err != nil || arbTask.ParentTaskID != parent.Task.TaskID || arbTask.DelegatedRole != "arbiter" {
		t.Fatalf("expected depth-1 sibling arbiter under parent %s, got %+v err=%v", parent.Task.TaskID, arbTask, err)
	}
	if !strings.Contains(dfArbiter.SystemPromptAppend, "<group_shared_context ") || !strings.Contains(dfArbiter.SystemPromptAppend, "Role Perspective (Arbiter") {
		t.Fatalf("expected <group_shared_context> and Arbiter role perspective in SystemPromptAppend, got:\n%s", dfArbiter.SystemPromptAppend)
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
	// Verify Reviewer did NOT get a 2nd turn and Parent is still quiet while Arbiter runs.
	col.assertNoTask(t, dfRev1.TaskID, 250*time.Millisecond)
	col.assertNoTask(t, parent.Task.TaskID, 250*time.Millisecond)

	gateDuring, found, err := env.st.GetReviewGateByWorker(ctx, worker.Task.TaskID)
	if err != nil || !found || gateDuring.State != "arbitrating" || gateDuring.ArbiterTaskID != dfArbiter.TaskID {
		t.Fatalf("expected gate state=arbitrating with arbiter_task_id=%s, got %+v found=%v err=%v", dfArbiter.TaskID, gateDuring, found, err)
	}

	// Arbiter rules uphold_worker -> Gate becomes escalated, Parent wakes ONCE with all 3 perspectives!
	finishAttemptWithReply(t, env, dfArbiter, "prov_darb1",
		"Checked Charter and Closed Decisions.\n<arbiter_verdict ruling=\"uphold_worker\">Closed Decision explicitly forbids multi-tenant RBAC; uphold worker implementation.</arbiter_verdict>",
		protocol.AttemptSucceeded)

	dfPEscalated := col.waitTask(t, parent.Task.TaskID, 5*time.Second)
	wantBadge := fmt.Sprintf("[Review Gate: ESCALATED (round 1) · ARBITRATED by %s (uphold_worker)]", dfArbiter.TaskID)
	if !strings.Contains(dfPEscalated.Prompt, wantBadge) {
		t.Fatalf("expected parent wake prompt with %q, got:\n%s", wantBadge, dfPEscalated.Prompt)
	}

	// Verify Arbiter never loops back to Worker or Reviewer.
	col.assertNoTask(t, worker.Task.TaskID, 250*time.Millisecond)
	col.assertNoTask(t, dfRev1.TaskID, 250*time.Millisecond)

	// Verify full receipt body contains all 3 perspectives BEFORE 结论摘要.
	code, raw = env.doRunnerDelegate(t, "bus-read", map[string]any{
		"callerTaskId":    parent.Task.TaskID,
		"callerAttemptId": dfPEscalated.AttemptID,
		"include_read":    true,
		"limit":           10,
	})
	if code != http.StatusOK {
		t.Fatalf("parent bus-read = %d: %s", code, string(raw))
	}
	var readResp struct {
		Messages []struct {
			Body string `json:"body"`
		} `json:"messages"`
	}
	_ = json.Unmarshal(raw, &readResp)
	var body string
	for _, m := range readResp.Messages {
		if strings.Contains(m.Body, wantBadge) {
			body = m.Body
			break
		}
	}
	if body == "" {
		t.Fatalf("expected receipt body with %q, got: %s", wantBadge, string(raw))
	}
	idxArb := strings.Index(body, "第三方异构仲裁:")
	idxSum := strings.Index(body, "结论摘要:")
	if idxArb < 0 || idxSum < 0 || idxArb >= idxSum {
		t.Fatalf("expected 第三方异构仲裁 BEFORE 结论摘要 (arb=%d sum=%d):\n%s", idxArb, idxSum, body)
	}
	for _, want := range []string{
		"multi-tenant RBAC table",
		"directly violates Closed Decision",
		"ruling=uphold_worker",
		"uphold worker implementation",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("parent receipt missing %q:\n%s", want, body)
		}
	}
}

func TestMaxRoundsStalemateArbiterFailOpenAndCrashRecovery(t *testing.T) {
	t.Parallel()

	// Part 1: Max-rounds stalemate triggers 3rd-party Arbiter before waking Parent + crash recovery of pending_step='spawn_arbiter'.
	t.Run("max_rounds_arbiter_and_crash_recovery", func(t *testing.T) {
		t.Parallel()
		env := setupMultiProjectBus(t)
		col := newDispatchCollector(env)
		ctx := context.Background()

		code, raw := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
			Title: "Stalemate Parent",
			Goal:  "Resolve max-round review stalemate",
		}, nil)
		if code != http.StatusCreated {
			t.Fatalf("create parent = %d: %s", code, string(raw))
		}
		var parent protocol.CreateTaskResponse
		_ = json.Unmarshal(raw, &parent)
		dfP1 := col.waitTask(t, parent.Task.TaskID, 5*time.Second)
		finishAttemptWithReply(t, env, dfP1, "prov_sp1", "ready", protocol.AttemptSucceeded)

		code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+parent.Task.TaskID+"/children", protocol.CreateChildTaskRequest{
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
		}, nil)
		if code != http.StatusCreated {
			t.Fatalf("spawn worker = %d: %s", code, string(raw))
		}
		var worker protocol.CreateTaskResponse
		_ = json.Unmarshal(raw, &worker)
		dfW1 := col.waitTask(t, worker.Task.TaskID, 5*time.Second)
		finishAttemptWithReply(t, env, dfW1, "prov_sw1", "v1 parser", protocol.AttemptSucceeded)

		dfRev1 := col.waitFor(t, 5*time.Second, func(df protocol.AttemptDispatchFrame) bool {
			return df.TaskID != parent.Task.TaskID && df.TaskID != worker.Task.TaskID
		}, "reviewer round 1")
		finishAttemptWithReply(t, env, dfRev1, "prov_srev1", "<review_verdict status=\"changes_requested\">Fix edge case A</review_verdict>", protocol.AttemptSucceeded)

		dfW2 := col.waitTask(t, worker.Task.TaskID, 5*time.Second)
		finishAttemptWithReply(t, env, dfW2, "prov_sw1", "v2 parser", protocol.AttemptSucceeded)

		dfRev2 := col.waitTask(t, dfRev1.TaskID, 5*time.Second)
		// Pause maintenance, finish reviewer round 2 -> simulate crash right after BeginReviewGateArbitration commits pending_step='spawn_arbiter'!
		// First test live path: Reviewer round 2 rejects -> 3rd-party claude Arbiter spawns automatically!
		finishAttemptWithReply(t, env, dfRev2, "prov_srev1", "<review_verdict status=\"changes_requested\">Still fails edge case B</review_verdict>", protocol.AttemptSucceeded)

		dfArb := col.waitFor(t, 5*time.Second, func(df protocol.AttemptDispatchFrame) bool {
			return df.TaskID != parent.Task.TaskID && df.TaskID != worker.Task.TaskID && df.TaskID != dfRev1.TaskID
		}, "stalemate claude arbiter")
		if dfArb.Adapter != protocol.AdapterClaude {
			t.Fatalf("expected claude arbiter on stalemate, got %s", dfArb.Adapter)
		}
		col.assertNoTask(t, parent.Task.TaskID, 250*time.Millisecond)

		finishAttemptWithReply(t, env, dfArb, "prov_sarb1", "<arbiter_verdict ruling=\"split\">Both have valid points; trim edge case B handler.</arbiter_verdict>", protocol.AttemptSucceeded)

		dfPEsc := col.waitTask(t, parent.Task.TaskID, 5*time.Second)
		wantBadge := fmt.Sprintf("[Review Gate: ESCALATED (round 2) · ARBITRATED by %s (split)]", dfArb.TaskID)
		if !strings.Contains(dfPEsc.Prompt, wantBadge) {
			t.Fatalf("expected parent wake prompt with %q, got:\n%s", wantBadge, dfPEsc.Prompt)
		}
		finishAttemptWithReply(t, env, dfPEsc, "prov_sp1", "parent resolved", protocol.AttemptSucceeded)

		// Now directly test RecoverPendingOrchestration crash recovery when state='arbitrating' & pending_step='spawn_arbiter'.
		env.maintCancel()
		env.maintWG.Wait()

		code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+parent.Task.TaskID+"/children", protocol.CreateChildTaskRequest{
			Title:        "Crash Arbitrating Worker",
			Role:         "worker",
			Adapter:      protocol.AdapterAgy,
			Goal:         "Crash recovery test",
			SettlePolicy: "immediate",
			ReviewGate: &protocol.ReviewGateSpec{
				Adapter:   protocol.AdapterCodex,
				MaxRounds: 1,
			},
		}, nil)
		if code != http.StatusCreated {
			t.Fatalf("spawn crash worker = %d: %s", code, string(raw))
		}
		var wCrash protocol.CreateTaskResponse
		_ = json.Unmarshal(raw, &wCrash)
		dfWCrash := col.waitTask(t, wCrash.Task.TaskID, 5*time.Second)

		// Simulate crash immediately after DB committed state='arbitrating', pending_step='spawn_arbiter' (before Arbiter spawned).
		now := time.Now().UnixMilli()
		if _, err := env.st.WriteDB().ExecContext(ctx, `
			UPDATE attempts SET state = 'succeeded', finished_at = ?, wave2_settled = 1 WHERE attempt_id = ?
		`, now, dfWCrash.AttemptID); err != nil {
			t.Fatalf("mark crash worker attempt succeeded: %v", err)
		}
		if _, err := env.st.WriteDB().ExecContext(ctx, `
			UPDATE tasks SET state = 'in_review', active_attempt_id = NULL, updated_at = ? WHERE task_id = ?
		`, now, wCrash.Task.TaskID); err != nil {
			t.Fatalf("mark crash worker in_review: %v", err)
		}
		if _, err := env.st.WriteDB().ExecContext(ctx, `
			UPDATE task_review_gates
			SET state = 'arbitrating', current_round = 1, pending_step = 'spawn_arbiter',
			    last_verdict_summary = 'Recovered reviewer critique', dispute_summary = 'Recovered worker dispute', updated_at = ?
			WHERE worker_task_id = ?
		`, now, wCrash.Task.TaskID); err != nil {
			t.Fatalf("seed pending spawn_arbiter gate: %v", err)
		}

		env.srv.RecoverPendingOrchestration(ctx)

		rgRec, found, err := env.st.GetReviewGateByWorker(ctx, wCrash.Task.TaskID)
		if err != nil || !found || rgRec.State != "arbitrating" || rgRec.PendingStep != "" || rgRec.ArbiterTaskID == "" {
			t.Fatalf("expected RecoverPendingOrchestration to spawn arbiter and clear pending_step, got %+v found=%v err=%v", rgRec, found, err)
		}
		dfRecArb := col.waitTask(t, rgRec.ArbiterTaskID, 5*time.Second)
		if dfRecArb.Adapter != protocol.AdapterClaude {
			t.Fatalf("expected recovered arbiter adapter claude, got %s", dfRecArb.Adapter)
		}
	})

	// Part 2: Graceful fail-open when no heterogeneous arbiter adapter is online (1-adapter agy-only machine).
	t.Run("fail_open_when_no_arbiter_adapter_online", func(t *testing.T) {
		t.Parallel()
		env := setupBusHubEnv(t) // Only AdapterAgy is advertised on hub-node!
		col := newDispatchCollector(env)
		ctx := context.Background()

		code, raw := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
			Title: "Single Adapter Parent",
			Goal:  "Verify fail-open arbitration",
		}, nil)
		if code != http.StatusCreated {
			t.Fatalf("create parent = %d: %s", code, string(raw))
		}
		var parent protocol.CreateTaskResponse
		_ = json.Unmarshal(raw, &parent)
		dfP1 := col.waitTask(t, parent.Task.TaskID, 5*time.Second)
		finishAttemptWithReply(t, env, dfP1, "prov_fp1", "ready", protocol.AttemptSucceeded)

		code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+parent.Task.TaskID+"/children", protocol.CreateChildTaskRequest{
			Title:        "Single Adapter Worker",
			Role:         "worker",
			Adapter:      protocol.AdapterAgy,
			Goal:         "Test fail-open",
			SettlePolicy: "immediate",
			ReviewGate: &protocol.ReviewGateSpec{
				Adapter:   protocol.AdapterAgy,
				MaxRounds: 1,
			},
		}, nil)
		if code != http.StatusCreated {
			t.Fatalf("spawn worker = %d: %s", code, string(raw))
		}
		var worker protocol.CreateTaskResponse
		_ = json.Unmarshal(raw, &worker)
		dfW1 := col.waitTask(t, worker.Task.TaskID, 5*time.Second)
		finishAttemptWithReply(t, env, dfW1, "prov_fw1", "attempt 1", protocol.AttemptSucceeded)

		dfRev1 := col.waitFor(t, 5*time.Second, func(df protocol.AttemptDispatchFrame) bool {
			return df.TaskID != parent.Task.TaskID && df.TaskID != worker.Task.TaskID
		}, "agy reviewer")
		finishAttemptWithReply(t, env, dfRev1, "prov_frev1", "<review_verdict status=\"changes_requested\">Still blocked</review_verdict>", protocol.AttemptSucceeded)

		// Because only agy is online (same as reviewer), auto-arbiter fails open cleanly -> escalated & Parent wakes!
		dfPEsc := col.waitTask(t, parent.Task.TaskID, 5*time.Second)
		if !strings.Contains(dfPEsc.Prompt, "[Review Gate: ESCALATED after 1 round(s)]") {
			t.Fatalf("expected clean fail-open escalation to parent, got:\n%s", dfPEsc.Prompt)
		}
		gate, found, err := env.st.GetReviewGateByWorker(ctx, worker.Task.TaskID)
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

	code, raw := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title: "Pipeline Guard Parent",
		Goal:  "Verify escalated review gate never advances downstream pipeline",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create parent = %d: %s", code, string(raw))
	}
	var parent protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &parent)
	dfP1 := col.waitTask(t, parent.Task.TaskID, 5*time.Second)
	finishAttemptWithReply(t, env, dfP1, "prov_pg_p1", "ready", protocol.AttemptSucceeded)

	// Spawn Worker with ReviewGate.
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+parent.Task.TaskID+"/children", protocol.CreateChildTaskRequest{
		Title:        "Gated Worker",
		Role:         "worker",
		Goal:         "Stage 1 work",
		SettlePolicy: "immediate",
		ReviewGate: &protocol.ReviewGateSpec{
			Adapter:   protocol.AdapterCodex,
			MaxRounds: 1,
			Arbiter:   &protocol.ReviewArbiterSpec{Disabled: true},
		},
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("spawn worker = %d: %s", code, string(raw))
	}
	var worker protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &worker)
	dfW1 := col.waitTask(t, worker.Task.TaskID, 5*time.Second)

	// Spawn downstream queued child chained after Worker via afterTaskId.
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+parent.Task.TaskID+"/children", protocol.CreateChildTaskRequest{
		Title:        "Downstream Stage 2",
		Role:         "worker",
		Goal:         "Stage 2 work",
		AfterTaskID:  worker.Task.TaskID,
		SettlePolicy: "immediate",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("spawn downstream = %d: %s", code, string(raw))
	}
	var downstream protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &downstream)

	// Pause background maintenance so we can deterministically inspect the escalated replay window
	// while the outgoing pipeline edge is still 'active'.
	env.maintCancel()
	env.maintWG.Wait()

	var edgeID string
	if err := env.st.ReadDB().QueryRowContext(ctx, `
		SELECT edge_id FROM wakeup_edges
		WHERE from_task_id = ? AND to_task_id = ? AND kind = 'pipeline' AND state = 'active'
	`, worker.Task.TaskID, downstream.Task.TaskID).Scan(&edgeID); err != nil {
		t.Fatalf("find active pipeline edge: %v", err)
	}

	now := time.Now().UnixMilli()
	if _, err := env.st.WriteDB().ExecContext(ctx, `
		UPDATE attempts SET state = 'succeeded', finished_at = ? WHERE attempt_id = ?
	`, now, dfW1.AttemptID); err != nil {
		t.Fatalf("mark worker attempt succeeded: %v", err)
	}

	for _, blockedState := range []string{"escalated", "cancelled"} {
		if _, err := env.st.WriteDB().ExecContext(ctx, `
			UPDATE task_review_gates SET state = ?, pending_step = '', updated_at = ? WHERE worker_task_id = ?
		`, blockedState, now, worker.Task.TaskID); err != nil {
			t.Fatalf("set review gate state=%s: %v", blockedState, err)
		}

		edges, err := env.st.ListActivePipelineEdgesForTask(ctx, worker.Task.TaskID)
		if err != nil {
			t.Fatalf("ListActivePipelineEdgesForTask(%s): %v", blockedState, err)
		}
		if len(edges) != 0 {
			t.Fatalf("expected 0 active pipeline edges when gate state=%s, got %d", blockedState, len(edges))
		}

		res, err := env.st.StartQueuedPipelineChild(ctx, store.StartQueuedPipelineChildParams{
			EdgeID:        edgeID,
			PredTaskID:    worker.Task.TaskID,
			PredAttemptID: dfW1.AttemptID,
			TaskID:        downstream.Task.TaskID,
			MachineID:     "hub-node",
			Adapter:       protocol.AdapterAgy,
			DesiredConfig: map[string]string{},
		})
		if err != nil {
			t.Fatalf("StartQueuedPipelineChild(%s): %v", blockedState, err)
		}
		if res.Started {
			t.Fatalf("StartQueuedPipelineChild MUST NOT start downstream when gate state=%s", blockedState)
		}

		dsTask, err := env.st.GetTask(ctx, downstream.Task.TaskID)
		if err != nil || dsTask.State != protocol.TaskStateQueued {
			t.Fatalf("expected downstream child to remain queued under gate state=%s, got %+v err=%v", blockedState, dsTask, err)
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

		// Build a real bare mirror repo with base commit + Round 1 commit containing both allowed
		// and out-of-scope files so gitops.ComputeMirrorDiff runs end-to-end.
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

		if _, err := env.st.WriteDB().ExecContext(ctx, `
			UPDATE projects SET mirror_bare_path = ? WHERE project_id = 'demo-app'
		`, bareDir); err != nil {
			t.Fatalf("set mirror_bare_path: %v", err)
		}

		code, raw := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
			Title: "Zero-Edit Git Dispute Parent",
			Goal:  "Verify Round 1 git delivery persists through Round 2 dispute",
		}, nil)
		if code != http.StatusCreated {
			t.Fatalf("create parent = %d: %s", code, string(raw))
		}
		var parent protocol.CreateTaskResponse
		_ = json.Unmarshal(raw, &parent)
		dfP1 := col.waitTask(t, parent.Task.TaskID, 5*time.Second)
		finishAttemptWithReply(t, env, dfP1, "prov_zgd_p1", "ready", protocol.AttemptSucceeded)

		code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+parent.Task.TaskID+"/children", protocol.CreateChildTaskRequest{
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
		}, nil)
		if code != http.StatusCreated {
			t.Fatalf("spawn worker = %d: %s", code, string(raw))
		}
		var worker protocol.CreateTaskResponse
		_ = json.Unmarshal(raw, &worker)
		dfW1 := col.waitTask(t, worker.Task.TaskID, 5*time.Second)

		// Seed Round 1 delivery on Attempt 1 and tasks.latest_delivery_id.
		const dlvID = "dlv_round1_disputed"
		manifestBytes, _ := json.Marshal(protocol.DeliveryManifest{
			FilesChanged: 2,
			Insertions:   2,
			Deletions:    0,
		})
		now := time.Now().UnixMilli()
		if _, err := env.st.WriteDB().ExecContext(ctx, `
			INSERT INTO deliveries (
				delivery_id, project_id, task_id, attempt_id, source_machine_id,
				repo_identity, base_sha, head_sha, git_ref, kind, summary, manifest_json, created_at
			) VALUES (?, 'demo-app', ?, ?, 'hub-node', 'folder:demo-app', ?, ?, ?, 'code_diff', 'round1', ?, ?)
		`, dlvID, worker.Task.TaskID, dfW1.AttemptID, baseSHA, headSHA, "refs/orbit/deliveries/"+dlvID, string(manifestBytes), now); err != nil {
			t.Fatalf("insert round1 delivery: %v", err)
		}
		if _, err := env.st.WriteDB().ExecContext(ctx, `UPDATE attempts SET output_delivery_id = ? WHERE attempt_id = ?`, dlvID, dfW1.AttemptID); err != nil {
			t.Fatalf("bind output_delivery_id on round1: %v", err)
		}
		if _, err := env.st.WriteDB().ExecContext(ctx, `UPDATE tasks SET latest_delivery_id = ? WHERE task_id = ?`, dlvID, worker.Task.TaskID); err != nil {
			t.Fatalf("bind latest_delivery_id on worker: %v", err)
		}

		finishAttemptWithReply(t, env, dfW1, "prov_zgd_w1", "Round 1 completed", protocol.AttemptSucceeded)

		dfRev1 := col.waitFor(t, 5*time.Second, func(df protocol.AttemptDispatchFrame) bool {
			return df.TaskID != parent.Task.TaskID && df.TaskID != worker.Task.TaskID
		}, "reviewer round 1")
		finishAttemptWithReply(t, env, dfRev1, "prov_zgd_r1", "<review_verdict status=\"changes_requested\">Remove App.tsx change</review_verdict>", protocol.AttemptSucceeded)

		// Round 2 Worker makes ZERO edits (output_delivery_id stays NULL) and emits <review_dispute>.
		dfW2 := col.waitTask(t, worker.Task.TaskID, 5*time.Second)
		finishAttemptWithReply(t, env, dfW2, "prov_zgd_w1", "<review_dispute>Disputing reviewer scope reading</review_dispute>", protocol.AttemptSucceeded)

		// Verify GetAttemptChildResultContext for Attempt 2 retained Round 1's DeliveryID.
		rc2, err := env.st.GetAttemptChildResultContext(ctx, worker.Task.TaskID, dfW2.AttemptID)
		if err != nil {
			t.Fatalf("GetAttemptChildResultContext(attempt2): %v", err)
		}
		if rc2.DeliveryID != dlvID {
			t.Fatalf("expected zero-edit Round 2 result context to retain DeliveryID=%s, got %q", dlvID, rc2.DeliveryID)
		}

		// Verify Arbiter receives Round 1's InputDeliveryID, DeliveryAnatomy, and web/src/App.tsx violation!
		dfArb := col.waitFor(t, 5*time.Second, func(df protocol.AttemptDispatchFrame) bool {
			return df.TaskID != parent.Task.TaskID && df.TaskID != worker.Task.TaskID && df.TaskID != dfRev1.TaskID
		}, "arbiter with retained git delivery")
		if dfArb.InputDelivery == nil || dfArb.InputDelivery.DeliveryID != dlvID {
			t.Fatalf("expected arbiter dispatch InputDelivery=%s, got %+v", dlvID, dfArb.InputDelivery)
		}
		var arbInputDlv string
		if err := env.st.ReadDB().QueryRowContext(ctx, `SELECT COALESCE(input_delivery_id, '') FROM attempts WHERE attempt_id = ?`, dfArb.AttemptID).Scan(&arbInputDlv); err != nil || arbInputDlv != dlvID {
			t.Fatalf("expected arbiter attempt input_delivery_id=%s, got %q err=%v", dlvID, arbInputDlv, err)
		}
		for _, want := range []string{"internal/hub/ok.go", "web/src/App.tsx", "Boundary violations"} {
			if !strings.Contains(dfArb.Prompt, want) {
				t.Fatalf("arbiter prompt missing retained Round 1 %q:\n%s", want, dfArb.Prompt)
			}
		}

		finishAttemptWithReply(t, env, dfArb, "prov_zgd_a1", "<arbiter_verdict ruling=\"uphold_reviewer\">App.tsx is outside allowed_files.</arbiter_verdict>", protocol.AttemptSucceeded)

		dfPFinal := col.waitTask(t, parent.Task.TaskID, 5*time.Second)
		if !strings.Contains(dfPFinal.Prompt, "boundary_violations=1") {
			t.Fatalf("expected parent wake prompt to retain boundary_violations=1, got:\n%s", dfPFinal.Prompt)
		}

		code, raw = env.doRunnerDelegate(t, "bus-read", map[string]any{
			"callerTaskId":    parent.Task.TaskID,
			"callerAttemptId": dfPFinal.AttemptID,
			"include_read":    true,
			"limit":           10,
		})
		if code != http.StatusOK {
			t.Fatalf("parent bus-read = %d: %s", code, string(raw))
		}
		if !strings.Contains(string(raw), dlvID) || !strings.Contains(string(raw), "web/src/App.tsx") || !strings.Contains(string(raw), "客观变更骨架:") {
			t.Fatalf("expected parent receipt to retain delivery %s, 客观变更骨架, and web/src/App.tsx violation, got:\n%s", dlvID, string(raw))
		}
	})

	t.Run("plain_folder_changes_retained", func(t *testing.T) {
		t.Parallel()
		env := setupMultiProjectBus(t)
		col := newDispatchCollector(env)
		ctx := context.Background()

		code, raw := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
			Title: "Zero-Edit Folder Dispute Parent",
			Goal:  "Verify Round 1 plain-folder changes persist through Round 2 dispute",
		}, nil)
		if code != http.StatusCreated {
			t.Fatalf("create parent = %d: %s", code, string(raw))
		}
		var parent protocol.CreateTaskResponse
		_ = json.Unmarshal(raw, &parent)
		dfP1 := col.waitTask(t, parent.Task.TaskID, 5*time.Second)
		finishAttemptWithReply(t, env, dfP1, "prov_zfd_p1", "ready", protocol.AttemptSucceeded)

		code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+parent.Task.TaskID+"/children", protocol.CreateChildTaskRequest{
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
		}, nil)
		if code != http.StatusCreated {
			t.Fatalf("spawn worker = %d: %s", code, string(raw))
		}
		var worker protocol.CreateTaskResponse
		_ = json.Unmarshal(raw, &worker)
		dfW1 := col.waitTask(t, worker.Task.TaskID, 5*time.Second)

		fcBytes, _ := json.Marshal(protocol.FolderChangesSummary{
			TotalAdds: 18,
			TotalDels: 3,
			Files: []protocol.FolderChangeItem{
				{Path: "internal/hub/ok.go", Kind: "mod", Insertions: 10, Deletions: 1},
				{Path: "desktop/main.go", Kind: "mod", Insertions: 8, Deletions: 2},
			},
		})
		if _, err := env.st.WriteDB().ExecContext(ctx, `UPDATE attempts SET folder_changes_json = ? WHERE attempt_id = ?`, string(fcBytes), dfW1.AttemptID); err != nil {
			t.Fatalf("seed round1 folder_changes_json: %v", err)
		}
		finishAttemptWithReply(t, env, dfW1, "prov_zfd_w1", "Round 1 folder edits", protocol.AttemptSucceeded)

		dfRev1 := col.waitFor(t, 5*time.Second, func(df protocol.AttemptDispatchFrame) bool {
			return df.TaskID != parent.Task.TaskID && df.TaskID != worker.Task.TaskID
		}, "folder reviewer round 1")
		finishAttemptWithReply(t, env, dfRev1, "prov_zfd_r1", "<review_verdict status=\"changes_requested\">desktop/main.go out of bounds</review_verdict>", protocol.AttemptSucceeded)

		// Round 2 makes zero folder edits and disputes.
		dfW2 := col.waitTask(t, worker.Task.TaskID, 5*time.Second)
		finishAttemptWithReply(t, env, dfW2, "prov_zfd_w1", "<review_dispute>Need desktop/main.go</review_dispute>", protocol.AttemptSucceeded)

		dfArb := col.waitFor(t, 5*time.Second, func(df protocol.AttemptDispatchFrame) bool {
			return df.TaskID != parent.Task.TaskID && df.TaskID != worker.Task.TaskID && df.TaskID != dfRev1.TaskID
		}, "folder arbiter with retained changes")
		if !strings.Contains(dfArb.Prompt, "desktop/main.go") || !strings.Contains(dfArb.Prompt, "Boundary violations") {
			t.Fatalf("expected arbiter prompt to retain Round 1 folder violation desktop/main.go, got:\n%s", dfArb.Prompt)
		}
	})
}

func TestLockedReviewGateSuppressesReviewerAndArbiterNormalParentSay(t *testing.T) {
	t.Parallel()
	env := setupMultiProjectBus(t)
	col := newDispatchCollector(env)
	ctx := context.Background()

	code, raw := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title: "Quiet Gate Parent",
		Goal:  "Keep parent quiet during Reviewer and Arbiter turns",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create parent = %d: %s", code, string(raw))
	}
	var parent protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &parent)
	dfP1 := col.waitTask(t, parent.Task.TaskID, 5*time.Second)
	finishAttemptWithReply(t, env, dfP1, "prov_qg_p1", "ready", protocol.AttemptSucceeded)

	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+parent.Task.TaskID+"/children", protocol.CreateChildTaskRequest{
		Title:        "Quiet Worker",
		Role:         "worker",
		Adapter:      protocol.AdapterAgy,
		Goal:         "Do quiet work",
		SettlePolicy: "immediate",
		ReviewGate: &protocol.ReviewGateSpec{
			Adapter:   protocol.AdapterCodex,
			MaxRounds: 2,
		},
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("spawn worker = %d: %s", code, string(raw))
	}
	var worker protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &worker)
	dfW1 := col.waitTask(t, worker.Task.TaskID, 5*time.Second)
	finishAttemptWithReply(t, env, dfW1, "prov_qg_w1", "v1", protocol.AttemptSucceeded)

	// Reviewer is active under in_review -> locked for normal @parent bus_say.
	dfRev1 := col.waitFor(t, 5*time.Second, func(df protocol.AttemptDispatchFrame) bool {
		return df.TaskID != parent.Task.TaskID && df.TaskID != worker.Task.TaskID
	}, "locked reviewer")
	locked, err := env.st.TaskHasLockedParentBypassGate(ctx, dfRev1.TaskID)
	if err != nil || !locked {
		t.Fatalf("expected TaskHasLockedParentBypassGate(reviewer)=true, got %v err=%v", locked, err)
	}
	code, raw = env.doRunnerDelegate(t, "bus-say", map[string]any{
		"callerTaskId":    dfRev1.TaskID,
		"callerAttemptId": dfRev1.AttemptID,
		"to":              "@parent",
		"body":            "reviewer normal mid-turn chatter",
		"priority":        "normal",
	})
	if code != http.StatusOK && code != http.StatusCreated {
		t.Fatalf("reviewer normal bus-say = %d: %s", code, string(raw))
	}
	col.assertNoTask(t, parent.Task.TaskID, 250*time.Millisecond)

	finishAttemptWithReply(t, env, dfRev1, "prov_qg_r1", "<review_verdict status=\"changes_requested\">Fix X</review_verdict>", protocol.AttemptSucceeded)
	dfW2 := col.waitTask(t, worker.Task.TaskID, 5*time.Second)
	finishAttemptWithReply(t, env, dfW2, "prov_qg_w1", "<review_dispute>Conflict with closed decision</review_dispute>", protocol.AttemptSucceeded)

	// Arbiter is active under arbitrating -> locked for normal @parent bus_say, while urgent still wakes.
	dfArb := col.waitFor(t, 5*time.Second, func(df protocol.AttemptDispatchFrame) bool {
		return df.TaskID != parent.Task.TaskID && df.TaskID != worker.Task.TaskID && df.TaskID != dfRev1.TaskID
	}, "locked arbiter")
	locked, err = env.st.TaskHasLockedParentBypassGate(ctx, dfArb.TaskID)
	if err != nil || !locked {
		t.Fatalf("expected TaskHasLockedParentBypassGate(arbiter)=true, got %v err=%v", locked, err)
	}
	code, raw = env.doRunnerDelegate(t, "bus-say", map[string]any{
		"callerTaskId":    dfArb.TaskID,
		"callerAttemptId": dfArb.AttemptID,
		"to":              "@parent",
		"body":            "arbiter normal mid-turn chatter",
		"priority":        "normal",
	})
	if code != http.StatusOK && code != http.StatusCreated {
		t.Fatalf("arbiter normal bus-say = %d: %s", code, string(raw))
	}
	col.assertNoTask(t, parent.Task.TaskID, 250*time.Millisecond)

	// Urgent priority still bypasses locked gate and wakes Parent.
	code, raw = env.doRunnerDelegate(t, "bus-say", map[string]any{
		"callerTaskId":    dfArb.TaskID,
		"callerAttemptId": dfArb.AttemptID,
		"to":              "@parent",
		"body":            "URGENT_ARBITER_ESCALATION",
		"priority":        "urgent",
	})
	if code != http.StatusOK && code != http.StatusCreated {
		t.Fatalf("arbiter urgent bus-say = %d: %s", code, string(raw))
	}
	dfPUrgent := col.waitTask(t, parent.Task.TaskID, 5*time.Second)
	if !strings.Contains(dfPUrgent.Prompt, "URGENT_ARBITER_ESCALATION") {
		t.Fatalf("expected urgent bypass message to wake parent, got:\n%s", dfPUrgent.Prompt)
	}
}

func TestArbiterFailOpenWhenStaticRunnerOffline(t *testing.T) {
	t.Parallel()
	env := setupMultiProjectBus(t)
	col := newDispatchCollector(env)
	ctx := context.Background()

	code, raw := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title: "Offline Runner Parent",
		Goal:  "Fail open when arbiter machine runner is disconnected",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create parent = %d: %s", code, string(raw))
	}
	var parent protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &parent)
	dfP1 := col.waitTask(t, parent.Task.TaskID, 5*time.Second)
	finishAttemptWithReply(t, env, dfP1, "prov_of_p1", "ready", protocol.AttemptSucceeded)

	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+parent.Task.TaskID+"/children", protocol.CreateChildTaskRequest{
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
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("spawn worker = %d: %s", code, string(raw))
	}
	var worker protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &worker)
	dfW1 := col.waitTask(t, worker.Task.TaskID, 5*time.Second)

	// Stop maintenance, seed pending_step='spawn_arbiter', and disconnect hub-node runner while
	// static machines.yaml + cached machine capability metadata still advertise claude.
	env.maintCancel()
	env.maintWG.Wait()

	now := time.Now().UnixMilli()
	if _, err := env.st.WriteDB().ExecContext(ctx, `
		UPDATE attempts SET state = 'succeeded', finished_at = ?, wave2_settled = 1 WHERE attempt_id = ?
	`, now, dfW1.AttemptID); err != nil {
		t.Fatalf("mark worker succeeded: %v", err)
	}
	if _, err := env.st.WriteDB().ExecContext(ctx, `
		UPDATE tasks SET state = 'in_review', active_attempt_id = NULL, updated_at = ? WHERE task_id = ?
	`, now, worker.Task.TaskID); err != nil {
		t.Fatalf("mark worker in_review: %v", err)
	}
	if _, err := env.st.WriteDB().ExecContext(ctx, `
		UPDATE task_review_gates
		SET state = 'arbitrating', current_round = 1, pending_step = 'spawn_arbiter', updated_at = ?
		WHERE worker_task_id = ?
	`, now, worker.Task.TaskID); err != nil {
		t.Fatalf("seed spawn_arbiter: %v", err)
	}

	_ = env.runnerConn.Close(websocket.StatusNormalClosure, "simulate offline runner")
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		mCode, mRaw := env.doAPI(t, http.MethodGet, "/api/machines", nil, nil)
		if mCode == http.StatusOK && !strings.Contains(string(mRaw), `"connected":true`) {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}

	env.srv.RecoverPendingOrchestration(ctx)

	gate, found, err := env.st.GetReviewGateByWorker(ctx, worker.Task.TaskID)
	if err != nil || !found {
		t.Fatalf("load review gate: found=%v err=%v", found, err)
	}
	if gate.State != "escalated" || gate.ArbiterRuling != "unavailable" || gate.ArbiterTaskID != "" || gate.PendingStep != "" {
		t.Fatalf("expected immediate fail-open escalation when runner offline, got %+v", gate)
	}
	// Verify zero stranded arbiter sibling task was created.
	var arbCount int
	if err := env.st.ReadDB().QueryRowContext(ctx, `
		SELECT COUNT(*) FROM tasks WHERE parent_task_id = ? AND delegated_role = 'arbiter'
	`, parent.Task.TaskID).Scan(&arbCount); err != nil || arbCount != 0 {
		t.Fatalf("expected 0 arbiter tasks created when runner offline, got %d err=%v", arbCount, err)
	}
}

func TestRound1WorkerSliceBoundsAndRound2FreshPinnedBrief(t *testing.T) {
	t.Parallel()
	env := setupMultiProjectBus(t)
	col := newDispatchCollector(env)

	code, raw := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title: "Slice Bounds Parent",
		Goal:  "Verify Round 1 slice bounds and Round 2 fresh pinned brief",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create parent = %d: %s", code, string(raw))
	}
	var parent protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &parent)
	dfP1 := col.waitTask(t, parent.Task.TaskID, 5*time.Second)
	finishAttemptWithReply(t, env, dfP1, "prov_sb_p1", "ready", protocol.AttemptSucceeded)

	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+parent.Task.TaskID+"/children", protocol.CreateChildTaskRequest{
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
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("spawn worker = %d: %s", code, string(raw))
	}
	var worker protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &worker)
	dfW1 := col.waitTask(t, worker.Task.TaskID, 5*time.Second)

	// Round 1 Worker MUST immediately see its own Assigned Slice Bounds in <group_shared_context> (<= 800 units).
	block := extractXMLBlock(dfW1.SystemPromptAppend, "<group_shared_context ", "</group_shared_context>")
	if block == "" {
		t.Fatalf("missing <group_shared_context> in Round 1 worker SystemPromptAppend:\n%s", dfW1.SystemPromptAppend)
	}
	if units := hub.EstimateContextUnits(block); units > hub.GroupSharedContextMaxUnits {
		t.Fatalf("expected Round 1 <group_shared_context> <= %d units, got %d:\n%s", hub.GroupSharedContextMaxUnits, units, block)
	}
	for _, want := range []string{
		"### Assigned Slice Bounds",
		"`internal/store/**`",
		"Reuse existing dedupeStrings helper",
		"Zero new SQLite tables",
	} {
		if !strings.Contains(block, want) {
			t.Fatalf("Round 1 worker <group_shared_context> missing %q:\n%s", want, block)
		}
	}

	finishAttemptWithReply(t, env, dfW1, "prov_sb_w1", "Round 1 draft", protocol.AttemptSucceeded)

	dfRev1 := col.waitFor(t, 5*time.Second, func(df protocol.AttemptDispatchFrame) bool {
		return df.TaskID != parent.Task.TaskID && df.TaskID != worker.Task.TaskID
	}, "slice reviewer round 1")

	// Pin a brand-new Board Brief AFTER Round 1 started, before Reviewer returns changes_requested.
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+parent.Task.TaskID+"/board/messages", protocol.PostBoardMessageRequest{
		AuthorName: "human",
		Body:       "PINNED_AFTER_ROUND1: drop duplicate helper and reuse dedupeStrings.",
		Pinned:     true,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("pin post-round1 brief = %d: %s", code, string(raw))
	}

	finishAttemptWithReply(t, env, dfRev1, "prov_sb_r1", "<review_verdict status=\"changes_requested\">Clean up duplicate helper</review_verdict>", protocol.AttemptSucceeded)

	// Resumed Round 2 Worker MUST receive the freshly pinned Board Brief in its revision prompt.
	dfW2 := col.waitTask(t, worker.Task.TaskID, 5*time.Second)
	if !strings.Contains(dfW2.Prompt, "PINNED_AFTER_ROUND1: drop duplicate helper and reuse dedupeStrings.") {
		t.Fatalf("expected Round 2 revision prompt to include freshly pinned board brief, got:\n%s", dfW2.Prompt)
	}
}

func TestGroupSharedContextMachineGoalGuardAndCloseTagEscaping(t *testing.T) {
	t.Parallel()
	env := setupMultiProjectBus(t)
	col := newDispatchCollector(env)

	// Create Parent whose raw Goal is a pure machine envelope (no human text).
	code, raw := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title: "Machine Goal Parent",
		Goal:  `<child_result task_id="tsk_prev">RAW_MACHINE_ENVELOPE_MUST_NOT_LEAK</child_result>`,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create parent = %d: %s", code, string(raw))
	}
	var parent protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &parent)
	dfP1 := col.waitTask(t, parent.Task.TaskID, 5*time.Second)
	finishAttemptWithReply(t, env, dfP1, "prov_esc_p1", "ready", protocol.AttemptSucceeded)

	// Send a real human follow-up containing a literal closing tag to test escaping in human verbatim slices.
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+parent.Task.TaskID+"/followup", protocol.FollowupTaskRequest{
		Message: "Remember to guard against literal </group_shared_context> injection in notes.",
		Mode:    protocol.FollowupModeQueue,
	}, nil)
	if code != http.StatusOK && code != http.StatusCreated {
		t.Fatalf("parent followup = %d: %s", code, string(raw))
	}
	dfP2 := col.waitTask(t, parent.Task.TaskID, 5*time.Second)
	finishAttemptWithReply(t, env, dfP2, "prov_esc_p1", "noted", protocol.AttemptSucceeded)

	// Pin a Board Brief containing both lowercase and uppercase closing tags.
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+parent.Task.TaskID+"/board/messages", protocol.PostBoardMessageRequest{
		AuthorName: "human",
		Body:       "Pinned note mentioning </group_shared_context> and </GROUP_SHARED_CONTEXT> tags.",
		Pinned:     true,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("pin brief with close tags = %d: %s", code, string(raw))
	}

	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+parent.Task.TaskID+"/children", protocol.CreateChildTaskRequest{
		Title:        "Escaping Child",
		Role:         "worker",
		Goal:         "Verify safe XML projection",
		SettlePolicy: "immediate",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("spawn child = %d: %s", code, string(raw))
	}
	var ch protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &ch)
	dfCh := col.waitTask(t, ch.Task.TaskID, 5*time.Second)

	if strings.Count(strings.ToLower(dfCh.SystemPromptAppend), "</group_shared_context>") != 1 {
		t.Fatalf("expected exactly one </group_shared_context> closing tag, got %d:\n%s",
			strings.Count(strings.ToLower(dfCh.SystemPromptAppend), "</group_shared_context>"), dfCh.SystemPromptAppend)
	}
	block := extractXMLBlock(dfCh.SystemPromptAppend, "<group_shared_context ", "</group_shared_context>")
	if block == "" {
		t.Fatalf("missing <group_shared_context> block:\n%s", dfCh.SystemPromptAppend)
	}
	if units := hub.EstimateContextUnits(block); units > hub.GroupSharedContextMaxUnits {
		t.Fatalf("expected escaped <group_shared_context> <= %d units, got %d:\n%s", hub.GroupSharedContextMaxUnits, units, block)
	}
	if strings.Contains(block, "RAW_MACHINE_ENVELOPE_MUST_NOT_LEAK") || strings.Contains(block, "- Parent goal:") {
		t.Fatalf("pure-machine parent goal leaked into <group_shared_context>:\n%s", block)
	}
	if !strings.Contains(block, "&lt;/group_shared_context&gt;") {
		t.Fatalf("expected escaped &lt;/group_shared_context&gt; inside block, got:\n%s", block)
	}
}
