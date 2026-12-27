package hub_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/Hebi8/hebi8-Orbit/internal/hub"
	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

func sha256HexStr(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func waitAttemptTerminalLocal(t *testing.T, st *store.Store, attemptID string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		att, err := st.GetAttemptRecord(context.Background(), attemptID)
		if err == nil && !protocol.IsActiveAttemptState(att.State) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for attempt %s to become terminal", attemptID)
}

func runGitForHubTest(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, string(out))
	}
	return strings.TrimSpace(string(out))
}

func mustExecSQL(t *testing.T, st *store.Store, query string, args ...any) {
	t.Helper()
	if _, err := st.WriteDB().ExecContext(context.Background(), query, args...); err != nil {
		t.Fatalf("exec %q: %v", query, err)
	}
}

func mustDoAPI(t *testing.T, env *busHubTestEnv, method, path string, body any, wantCodes ...int) []byte {
	t.Helper()
	code, raw := env.doAPI(t, method, path, body, nil)
	for _, want := range wantCodes {
		if code == want {
			return raw
		}
	}
	t.Fatalf("%s %s = %d (want %v): %s", method, path, code, wantCodes, string(raw))
	return nil
}

// splitMarkdownSections splits a Working View or XML-wrapped handoff into top-level
// `## ` markdown sections (ignoring any `<spine_context>...</spine_context>` block)
// so assertions verify structural section isolation without coupling to heading prose.
func splitMarkdownSections(text string) []string {
	if sp := extractXMLBlock(text, "<spine_context", "</spine_context>"); sp != "" {
		text = strings.Replace(text, sp, "", 1)
	}
	var sections []string
	var cur []string
	for _, line := range strings.Split(text, "\n") {
		if strings.HasPrefix(line, "## ") {
			if len(cur) > 0 {
				sections = append(sections, strings.Join(cur, "\n"))
			}
			cur = []string{line}
			continue
		}
		if len(cur) > 0 {
			cur = append(cur, line)
		}
	}
	if len(cur) > 0 {
		sections = append(sections, strings.Join(cur, "\n"))
	}
	return sections
}

func findSectionIndex(sections []string, needle string) int {
	for i, s := range sections {
		if strings.Contains(s, needle) {
			return i
		}
	}
	return -1
}

func seedUnreadParticipatedTasks(t *testing.T, st *store.Store, prefix string, count int) []string {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UnixMilli()
	ids := make([]string, 0, count)
	for i := 0; i < count; i++ {
		tid := fmt.Sprintf("tsk_%s_%02d", prefix, i+1)
		ids = append(ids, tid)
		if _, err := st.WriteDB().ExecContext(ctx, `
			INSERT INTO tasks (task_id, project_id, title, goal, required_capability, required_resources, preferred_adapter, desired_config_json, state, created_by, version, created_at, updated_at)
			VALUES (?, 'demo-app', ?, ?, 'primary-dev', '[]', 'codex', '{}', 'in_review', 'human', 1, ?, ?)
		`, tid, fmt.Sprintf("Participated Task #%02d %s", i+1, strings.Repeat("状态跟踪与进度记录", 4)), fmt.Sprintf("Finish deliverable #%02d", i+1), now+int64(i), now+int64(i)); err != nil {
			t.Fatalf("seed task %s: %v", tid, err)
		}
		if _, err := st.WriteDB().ExecContext(ctx, `
			INSERT INTO human_participated_tasks (task_id, project_id, is_child, last_human_at, last_event_seq, last_summary, hebi8_ack_seq, active)
			VALUES (?, 'demo-app', 0, ?, ?, ?, 0, 1)
		`, tid, now+int64(i), int64(9000+i), fmt.Sprintf("Task #%02d completed: %s", i+1, strings.Repeat("详细结果汇报包含代码改动与测试验证摘要。", 14))); err != nil {
			t.Fatalf("seed hpt %s: %v", tid, err)
		}
	}
	return ids
}

func TestWorkingView_PolaritySafeTrimmingBudgetsAndPacking(t *testing.T) {
	t.Parallel()

	t.Run("polarity_safe_trimming", func(t *testing.T) {
		t.Parallel()
		zhLong := "第一句介绍我们正在做导航栏重构，打算把整个旧导航面板都彻底替换成新的统一组件，并且清理所有冗余图标与侧边抽屉的样式。" +
			"第二句补充背景说明桌面端和移动端目前存在两套独立路由和历史兼容代码，需要逐步整理减少维护负担。" +
			"但是绝对不要改动移动端底部导航，必须保留 review 入口。"
		trimmedZH := hub.TrimPreservingPolarityForTest(zhLong, 70)
		if hub.EstimateContextUnits(trimmedZH) > 70 {
			t.Fatalf("trimmed Chinese exceeded 70 units: got %d (%q)", hub.EstimateContextUnits(trimmedZH), trimmedZH)
		}
		if !strings.Contains(trimmedZH, "不要改动移动端底部导航") || !strings.Contains(trimmedZH, "保留 review 入口") {
			t.Fatalf("polarity-safe trimming dropped Chinese negation tail: %q", trimmedZH)
		}

		enLong := "We are refactoring the whole navigation shell across all viewports to remove legacy drawers and simplify routing state. " +
			"Several older toolbar buttons can be consolidated during this cleanup pass to improve visual clarity. " +
			"However, never drop the desktop review shortcut."
		trimmedEN := hub.TrimPreservingPolarityForTest(enLong, 40)
		if hub.EstimateContextUnits(trimmedEN) > 40 {
			t.Fatalf("trimmed English exceeded 40 units: got %d (%q)", hub.EstimateContextUnits(trimmedEN), trimmedEN)
		}
		if !strings.Contains(trimmedEN, "never drop the desktop review shortcut") {
			t.Fatalf("polarity-safe trimming dropped English exception tail: %q", trimmedEN)
		}

		middleCorrective := "可以发布。纠正，但是禁止发布。" + strings.Repeat("背景请查最新项目记录。", 90)
		for _, capUnits := range []int{100, 685} {
			trimmed := hub.TrimPreservingPolarityForTest(middleCorrective, capUnits)
			if gotUnits := hub.EstimateContextUnits(trimmed); gotUnits > capUnits {
				t.Fatalf("cap=%d: exceeded cap (%d): %q", capUnits, gotUnits, trimmed)
			}
			if !strings.Contains(trimmed, "禁止发布") {
				t.Fatalf("cap=%d: dropped middle prohibitive clause: %q", capUnits, trimmed)
			}
			if strings.Contains(trimmed, "可以发布") && !strings.Contains(trimmed, "纠正，但是禁止发布") {
				t.Fatalf("cap=%d: stitched isolated opening permissive sentence without correction: %q", capUnits, trimmed)
			}
			if !strings.Contains(trimmed, "[...bytes ") {
				t.Fatalf("cap=%d: missing explicit byte omission marker: %q", capUnits, trimmed)
			}
		}
	})

	t.Run("hard_budget_caps", func(t *testing.T) {
		t.Parallel()
		env := setupStoreOnlyHub(t)
		ctx := context.Background()

		oversizedSpine := "<spine_context profile=\"companion\" mode=\"interactive\">\n" +
			strings.Repeat("[section] Durable subject invariant line with context details and anchor [note://n_01].\n", 180) +
			"</spine_context>"
		env.srv.SetSpineSnapshotHookForTest(func(ctx context.Context, adapter protocol.Adapter, mode string, cwd string) (string, bool, bool) {
			return oversizedSpine, false, true
		})

		created, err := env.st.CreateTask(ctx, store.CreateTaskParams{
			ProjectID:       "demo-app",
			Title:           "Heavy Context Budget Task",
			Goal:            strings.Repeat("Design and implement Orbit Context Continuity v1 with strict budgets. ", 40),
			MachineID:       "hub-node",
			Adapter:         protocol.AdapterAgy,
			ActorKind:       protocol.ActorHuman,
			InputProvenance: protocol.InputProvenanceHumanDirect,
		})
		if err != nil {
			t.Fatalf("CreateTask: %v", err)
		}
		taskID := created.Task.TaskID

		for i := 0; i < 12; i++ {
			if _, _, err := env.st.RecordContextDecision(ctx, store.RecordContextDecisionParams{
				TaskID: taskID, ActorKind: protocol.ActorHuman, ActorID: "human", ExplicitHumanAction: true,
				Request: protocol.RecordContextDecisionRequest{
					RuleID: fmt.Sprintf("rule-%02d", i),
					Scope:  protocol.ContextDecisionScope{Artifact: "ui", Condition: fmt.Sprintf("case-%d", i)},
					Change: protocol.DecisionPreserve,
					Effect: protocol.ContextDecisionEffect{
						Summary: fmt.Sprintf("Keep invariant #%d intact across all rebuilds and desktop/mobile views", i),
						Why:     "Confirmed explicit user constraint",
					},
				},
			}); err != nil {
				t.Fatalf("RecordContextDecision %d: %v", i, err)
			}
		}
		for i := 0; i < 8; i++ {
			if _, err := env.st.SubmitFollowupAtomic(ctx, store.SubmitFollowupParams{
				TaskID:          taskID,
				Body:            fmt.Sprintf("Human turn #%d: %s 但是必须保留规则 #%d。", i+1, strings.Repeat("补充细节说明 ", 30), i+1),
				Mode:            protocol.FollowupModeQueue,
				Source:          protocol.PendingSourceHuman,
				MachineID:       "hub-node",
				Adapter:         protocol.AdapterAgy,
				ActorKind:       protocol.ActorHuman,
				InputProvenance: protocol.InputProvenanceHumanDirect,
			}); err != nil {
				t.Fatalf("SubmitFollowupAtomic %d: %v", i, err)
			}
		}

		wv, err := env.srv.AssembleWorkingView(ctx, hub.WorkingViewRequest{
			TaskID: taskID, TargetAdapter: protocol.AdapterAgy, Purpose: "inspect",
		})
		if err != nil {
			t.Fatalf("AssembleWorkingView interactive: %v", err)
		}
		if wv.TaskUnits > hub.WorkingViewMaxTaskSubtotalUnits || !wv.SubjectInjected || wv.SubjectUnits > hub.WorkingViewSpineInteractiveCap || wv.TotalUnits > hub.WorkingViewMaxTotalUnits {
			t.Fatalf("interactive budget violation: task=%d subj=%d(injected=%v) total=%d", wv.TaskUnits, wv.SubjectUnits, wv.SubjectInjected, wv.TotalUnits)
		}
		if extractXMLBlock(wv.Rendered, "<spine_context", "</spine_context>") == "" {
			t.Fatalf("expected balanced <spine_context>...</spine_context> after trimming")
		}
		for _, sec := range wv.Sections {
			if sec.Units > sec.Budget {
				t.Fatalf("section %s exceeded cap: %d > %d", sec.Name, sec.Units, sec.Budget)
			}
		}

		// Worker task spine cap <= 550 units.
		child, err := env.st.CreateTask(ctx, store.CreateTaskParams{
			ProjectID: "demo-app", ParentTaskID: taskID, Title: "Worker budget check", Goal: "Bounded worker goal",
			MachineID: "hub-node", Adapter: protocol.AdapterAgy, ActorKind: protocol.ActorAgent, InputProvenance: protocol.InputProvenanceAgentDelegation,
		})
		if err != nil {
			t.Fatalf("CreateTask worker: %v", err)
		}
		wvWorker, err := env.srv.AssembleWorkingView(ctx, hub.WorkingViewRequest{
			TaskID: child.Task.TaskID, TargetAdapter: protocol.AdapterAgy, Purpose: "inspect",
		})
		if err != nil {
			t.Fatalf("AssembleWorkingView worker: %v", err)
		}
		if wvWorker.Tier != protocol.ContinuityTierWorker || wvWorker.SubjectUnits > hub.WorkingViewSpineWorkerCap || wvWorker.TotalUnits > hub.WorkingViewMaxTotalUnits {
			t.Fatalf("worker budget violation: tier=%s subj=%d total=%d", wvWorker.Tier, wvWorker.SubjectUnits, wvWorker.TotalUnits)
		}
	})

	t.Run("newest_first_packing_and_quote_protection", func(t *testing.T) {
		t.Parallel()
		env := setupStoreOnlyHub(t)
		ctx := context.Background()
		env.srv.SetSpineSnapshotHookForTest(func(ctx context.Context, adapter protocol.Adapter, mode string, cwd string) (string, bool, bool) {
			return "", false, false
		})

		oversizedHuman := "第一段背景说明：关于本次测试分支我们可以先发布预览版本供内部体验，" +
			strings.Repeat("这里是一段很长的补充上下文说明用于撑满单条人工输入预算边界测试，讨论常规布局、颜色变量、字体大小与日志输出细节。", 28) +
			"但是绝对禁止发布到生产环境，必须先等安全复审通过。"
		created, err := env.st.CreateTask(ctx, store.CreateTaskParams{
			ProjectID: "demo-app", Title: "Packing Priority Task", Goal: oversizedHuman,
			MachineID: "hub-node", Adapter: protocol.AdapterAgy, ActorKind: protocol.ActorHuman, ActorID: "human",
			InputProvenance: protocol.InputProvenanceHumanDirect, CreateAttempt: true,
		})
		if err != nil {
			t.Fatalf("CreateTask: %v", err)
		}
		taskID := created.Task.TaskID

		for i := 1; i <= 11; i++ {
			if _, _, err := env.st.RecordContextDecision(ctx, store.RecordContextDecisionParams{
				TaskID: taskID, ActorKind: protocol.ActorHuman, ActorID: "human", ExplicitHumanAction: true,
				Request: protocol.RecordContextDecisionRequest{
					RuleID: fmt.Sprintf("rule-%02d", i),
					Scope:  protocol.ContextDecisionScope{Artifact: fmt.Sprintf("module-%02d", i), Condition: "desktop"},
					Change: protocol.DecisionRestrict,
					Effect: protocol.ContextDecisionEffect{
						Summary: fmt.Sprintf("DECISION_%02d: %s", i, strings.Repeat("strict boundary requirement across components and endpoints ", 5)),
						Why:     "Confirmed explicit user constraint across deployment environments",
					},
				},
			}); err != nil {
				t.Fatalf("RecordContextDecision %d: %v", i, err)
			}
		}

		wv, err := env.srv.AssembleWorkingView(ctx, hub.WorkingViewRequest{
			TaskID: taskID, TargetAdapter: protocol.AdapterAgy, Purpose: "inspect",
		})
		if err != nil {
			t.Fatalf("AssembleWorkingView: %v", err)
		}
		if wv.TotalUnits > hub.WorkingViewMaxTotalUnits {
			t.Fatalf("WorkingView exceeded 5000 units: %d", wv.TotalUnits)
		}
		for _, sec := range wv.Sections {
			if sec.Units > sec.Budget {
				t.Fatalf("section %s exceeded cap: %d > %d", sec.Name, sec.Units, sec.Budget)
			}
		}
		secs := splitMarkdownSections(wv.Rendered)
		decIdx := findSectionIndex(secs, "DECISION_11")
		if decIdx < 0 || !strings.Contains(secs[decIdx], "h8o context decisions "+taskID) {
			t.Fatalf("decisions section missing newest DECISION_11 or scoped omission lookup hint:\n%s", wv.Rendered)
		}
		for _, want := range []string{"禁止发布到生产环境", "安全复审通过", "[...bytes "} {
			if !strings.Contains(wv.Rendered, want) {
				t.Fatalf("WorkingView missing %q:\n%s", want, wv.Rendered)
			}
		}

		// Single oversized confirmed boundary rule protects verified inline human quote + prohibitive tail.
		humanGoal := "禁止外发。"
		qTask, err := env.st.CreateTask(ctx, store.CreateTaskParams{
			ProjectID: "demo-app", Title: "Long Boundary Quote Test", Goal: humanGoal,
			MachineID: "hub-node", Adapter: protocol.AdapterAgy, ActorKind: protocol.ActorHuman, ActorID: "human",
			InputProvenance: protocol.InputProvenanceHumanDirect, CreateAttempt: true,
		})
		if err != nil {
			t.Fatalf("CreateTask quote: %v", err)
		}
		inputs, _ := env.st.ListTaskContextInputs(ctx, qTask.Task.TaskID, 5)
		inp0 := inputs[0]
		if _, _, err := env.st.RecordContextDecision(ctx, store.RecordContextDecisionParams{
			TaskID: qTask.Task.TaskID, ActorKind: protocol.ActorHuman, ActorID: "human", ExplicitHumanAction: true,
			Request: protocol.RecordContextDecisionRequest{
				InputID: inp0.InputID,
				RuleID:  "release-gate",
				Scope:   protocol.ContextDecisionScope{Artifact: "release"},
				Change:  protocol.DecisionRestrict,
				Effect:  protocol.ContextDecisionEffect{Summary: "允许内部发布。" + strings.Repeat("背景说明。", 100) + "但不允许外发。", Why: "Security policy"},
				Quote:   &protocol.ContextDecisionQuote{Ref: "turn/" + inp0.InputID, RangeBytes: []int{0, len(humanGoal)}, SHA256: sha256HexStr(humanGoal)},
			},
		}); err != nil {
			t.Fatalf("RecordContextDecision quote: %v", err)
		}
		wvQ, err := env.srv.AssembleWorkingView(ctx, hub.WorkingViewRequest{
			TaskID: qTask.Task.TaskID, TargetAdapter: protocol.AdapterAgy, Purpose: "inspect",
		})
		if err != nil {
			t.Fatalf("AssembleWorkingView quote: %v", err)
		}
		qSecs := splitMarkdownSections(wvQ.Rendered)
		qDecIdx := findSectionIndex(qSecs, "不允许外发")
		if qDecIdx < 0 {
			t.Fatalf("oversized single boundary rule missing closing prohibitive clause:\n%s", wvQ.Rendered)
		}
		for _, want := range []string{fmt.Sprintf("[%s]: %q", inp0.InputID, humanGoal), "h8o context decisions " + qTask.Task.TaskID} {
			if !strings.Contains(qSecs[qDecIdx], want) {
				t.Fatalf("oversized single boundary rule section lost %q:\n%s", want, qSecs[qDecIdx])
			}
		}
		for _, sec := range wvQ.Sections {
			if sec.Units > sec.Budget {
				t.Fatalf("section %s exceeded budget: %d > %d", sec.Name, sec.Units, sec.Budget)
			}
		}
	})
}

func TestWorkingView_SpineDedupNativeHookAndFailOpenUnder15ms(t *testing.T) {
	env := setupStoreOnlyHub(t)
	ctx := context.Background()

	created, err := env.st.CreateTask(ctx, store.CreateTaskParams{
		ProjectID: "demo-app", Title: "Spine Dedup Task", Goal: "Check spine dedup and fail-open",
		MachineID: "hub-node", Adapter: protocol.AdapterAgy, ActorKind: protocol.ActorHuman, InputProvenance: protocol.InputProvenanceHumanDirect,
	})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	taskID := created.Task.TaskID

	// 1. Native SessionStart hook active -> zero duplicate <spine_context>.
	env.srv.SetSpineSnapshotHookForTest(func(ctx context.Context, adapter protocol.Adapter, mode string, cwd string) (string, bool, bool) {
		return "<spine_context>should not inject</spine_context>", true, true
	})
	wvNative, err := env.srv.AssembleWorkingView(ctx, hub.WorkingViewRequest{TaskID: taskID, TargetAdapter: protocol.AdapterAgy, Purpose: "inspect"})
	if err != nil || wvNative.SubjectInjected || wvNative.SubjectSkippedReason != "native_hook_active" || strings.Contains(wvNative.Rendered, "<spine_context") {
		t.Fatalf("expected native_hook_active skip with zero <spine_context>, got injected=%v reason=%q err=%v", wvNative.SubjectInjected, wvNative.SubjectSkippedReason, err)
	}

	// 2. Existing prompt already carries <spine_context> -> zero duplicate.
	env.srv.SetSpineSnapshotHookForTest(func(ctx context.Context, adapter protocol.Adapter, mode string, cwd string) (string, bool, bool) {
		return "<spine_context>duplicate check</spine_context>", false, true
	})
	wvDup, err := env.srv.AssembleWorkingView(ctx, hub.WorkingViewRequest{
		TaskID: taskID, TargetAdapter: protocol.AdapterCodex, Purpose: "cross_adapter_handover",
		ExistingPromptText: "<spine_context>already here</spine_context>\nuser msg",
	})
	if err != nil || wvDup.SubjectInjected || wvDup.SubjectSkippedReason != "already_present" || strings.Contains(wvDup.Rendered, "<spine_context") {
		t.Fatalf("expected already_present skip with zero <spine_context>, got injected=%v reason=%q err=%v", wvDup.SubjectInjected, wvDup.SubjectSkippedReason, err)
	}

	// 3. Slow/hanging h8s binary fails open rapidly without stalling startup.
	env.srv.SetSpineSnapshotHookForTest(nil)
	slowScript := filepath.Join(t.TempDir(), "slow-h8s.sh")
	if err := os.WriteFile(slowScript, []byte("#!/bin/sh\nsleep 2\necho '<spine_context>late</spine_context>'\n"), 0o755); err != nil {
		t.Fatalf("write slow script: %v", err)
	}
	t.Setenv("ORBIT_SPINE_HOOK_ADAPTERS", "none")
	t.Setenv("H8S_SNAPSHOT_FILE", "")
	t.Setenv("H8S_HOME", t.TempDir())
	t.Setenv("H8S_BIN", slowScript)

	start := time.Now()
	wvSlow, err := env.srv.AssembleWorkingView(ctx, hub.WorkingViewRequest{TaskID: taskID, TargetAdapter: protocol.AdapterCodex, Purpose: "inspect"})
	elapsed := time.Since(start)
	if err != nil || wvSlow.SubjectInjected || elapsed > 80*time.Millisecond {
		t.Fatalf("expected fast fail-open (<80ms, SubjectInjected=false), got injected=%v elapsed=%v err=%v", wvSlow.SubjectInjected, elapsed, err)
	}
}

func TestWorkerTiering_AtomicHumanTakeoverPromotionE2E(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	srv, st, ts, runnerToken := setupSubsessionHub(t)
	srv.SetSpineSnapshotHookForTest(func(ctx context.Context, adapter protocol.Adapter, mode string, cwd string) (string, bool, bool) {
		return "", false, false
	})

	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws/runner"
	conn, frames := dialCapturedTestRunner(t, ctx, wsURL, "hub-node", "inst_cont_tier", runnerToken)
	defer conn.CloseNow()

	resp, body := doJSONReq(t, http.MethodPost, ts.URL+"/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title: "Interactive Parent", Goal: "Coordinate workers", Adapter: protocol.AdapterAgy,
	}, nil)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create parent (%d): %s", resp.StatusCode, string(body))
	}
	var parentResp protocol.CreateTaskResponse
	_ = json.Unmarshal(body, &parentResp)
	dfParent := waitDispatch(t, frames.dispatches)
	sendOutboxTurnResult(t, ctx, conn, dfParent, "prov_parent", "/tmp/wt_parent", "Parent ready.", 40_000, 1_000_000, protocol.AttemptSucceeded)
	waitAttemptTerminalLocal(t, st, dfParent.AttemptID)

	resp, body = doJSONReq(t, http.MethodPost, ts.URL+"/api/tasks/"+parentResp.Task.TaskID+"/children", protocol.CreateChildTaskRequest{
		Title: "Bounded Worker 1", Goal: "Run long refactor under native compaction", Role: "implementer", Adapter: protocol.AdapterAgy,
	}, nil)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create child (%d): %s", resp.StatusCode, string(body))
	}
	var childResp protocol.CreateTaskResponse
	_ = json.Unmarshal(body, &childResp)
	workerID := childResp.Task.TaskID

	resp, body = doJSONReq(t, http.MethodGet, ts.URL+"/api/tasks/"+workerID+"/context/decisions", nil, nil)
	var decResp protocol.TaskContextDecisionsResponse
	if resp.StatusCode != http.StatusOK || json.Unmarshal(body, &decResp) != nil || decResp.Continuity.Tier != protocol.ContinuityTierWorker {
		t.Fatalf("expected child tier=worker, got (%d) %+v", resp.StatusCode, decResp.Continuity)
	}

	waitDispatchForTarget := func(targetTaskID string) protocol.AttemptDispatchFrame {
		t.Helper()
		deadline := time.After(8 * time.Second)
		for {
			select {
			case df := <-frames.dispatches:
				if df.TaskID == targetTaskID {
					return df
				}
				sendOutboxTurnResult(t, ctx, conn, df, "prov_parent", "/tmp/wt_parent", "Ack.", 45_000, 1_000_000, protocol.AttemptSucceeded)
				waitAttemptTerminalLocal(t, st, df.AttemptID)
			case <-deadline:
				t.Fatalf("timed out waiting for dispatch on task %s", targetTaskID)
			}
		}
	}

	// Worker Turn 1 at 360K/1M stays idle after completion with zero automatic rollover.
	dfW1 := waitDispatchForTarget(workerID)
	sendOutboxTurnResult(t, ctx, conn, dfW1, "prov_w1", "/tmp/wt_w1", "Worker turn 1 done.", 360_000, 1_000_000, protocol.AttemptSucceeded)
	waitAttemptTerminalLocal(t, st, dfW1.AttemptID)
	time.Sleep(100 * time.Millisecond)
	if tk, err := st.GetTask(ctx, workerID); err != nil || tk.ActiveAttemptID != "" {
		t.Fatalf("worker task MUST remain idle at 360K/1M without rollover: task=%+v err=%v", tk, err)
	}

	// Machine followup keeps worker tier unchanged.
	if _, err := st.SubmitFollowupAtomic(ctx, store.SubmitFollowupParams{
		TaskID: workerID, Body: "[Bus Wake] continue worker step 2", Mode: protocol.FollowupModeQueue,
		Source: protocol.PendingSourceSystem, MachineID: "hub-node", Adapter: protocol.AdapterAgy,
		ActorKind: protocol.ActorSystem, ActorID: "bus:mail", InputProvenance: protocol.InputProvenanceBusWake,
	}); err != nil {
		t.Fatalf("machine followup worker: %v", err)
	}
	tlW, _ := st.GetTaskTimeline(ctx, workerID, 0, false)
	w2Rec, _ := st.GetAttemptRecord(ctx, tlW.Task.ActiveAttemptID)
	sendOutboxTurnResult(t, ctx, conn, protocol.AttemptDispatchFrame{AttemptID: w2Rec.AttemptID, LeaseToken: w2Rec.LeaseToken},
		"prov_w1", "/tmp/wt_w1", "Native compact finished smoothly.", 100_000, 1_000_000, protocol.AttemptSucceeded)
	waitAttemptTerminalLocal(t, st, w2Rec.AttemptID)
	if cont1, err := st.GetTaskContinuityState(ctx, workerID); err != nil || cont1.Tier != protocol.ContinuityTierWorker {
		t.Fatalf("machine followup must keep worker tier, got %+v err=%v", cont1, err)
	}

	// Second worker: direct human follow-up atomically promotes worker -> interactive and remains free of auto-rollover!
	resp, body = doJSONReq(t, http.MethodPost, ts.URL+"/api/tasks/"+parentResp.Task.TaskID+"/children", protocol.CreateChildTaskRequest{
		Title: "Promotable Worker 2", Goal: "Initial worker task", Role: "implementer", Adapter: protocol.AdapterAgy,
	}, nil)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create child 2 (%d): %s", resp.StatusCode, string(body))
	}
	var child2Resp protocol.CreateTaskResponse
	_ = json.Unmarshal(body, &child2Resp)
	worker2ID := child2Resp.Task.TaskID

	dfW2Turn1 := waitDispatchForTarget(worker2ID)
	sendOutboxTurnResult(t, ctx, conn, dfW2Turn1, "prov_w2", "/tmp/wt_w2", "Initial done.", 50_000, 1_000_000, protocol.AttemptSucceeded)
	waitAttemptTerminalLocal(t, st, dfW2Turn1.AttemptID)

	resp, body = doJSONReq(t, http.MethodPost, ts.URL+"/api/tasks/"+worker2ID+"/followup", protocol.FollowupTaskRequest{
		Message: "我来直接接管，保留 review 入口并继续完善", Mode: protocol.FollowupModeQueue,
	}, nil)
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		t.Fatalf("human takeover followup (%d): %s", resp.StatusCode, string(body))
	}
	if cont2, err := st.GetTaskContinuityState(ctx, worker2ID); err != nil || cont2.Tier != protocol.ContinuityTierInteractive || cont2.PolicyRev != 2 || cont2.PromotedFromTier != protocol.ContinuityTierWorker {
		t.Fatalf("expected atomic promotion worker->interactive rev=2, got %+v err=%v", cont2, err)
	}

	dfW2Turn2 := waitDispatchForTarget(worker2ID)
	sendOutboxTurnResult(t, ctx, conn, dfW2Turn2, "prov_w2", "/tmp/wt_w2", "Takeover turn done.", 360_000, 1_000_000, protocol.AttemptSucceeded)
	waitAttemptTerminalLocal(t, st, dfW2Turn2.AttemptID)
	time.Sleep(100 * time.Millisecond)
	if tk2, err := st.GetTask(ctx, worker2ID); err != nil || tk2.ActiveAttemptID != "" {
		t.Fatalf("interactive task MUST remain idle at 360K/1M now that global linear rollover is retired: task=%+v err=%v", tk2, err)
	}
}

func TestContextDecisionAPI_UnifiedWorkingViewAcrossAllThreePathsAndZeroBusCursorAdvance(t *testing.T) {
	t.Parallel()
	env := setupMultiProjectBus(t)
	env.srv.SetSpineSnapshotHookForTest(func(ctx context.Context, adapter protocol.Adapter, mode string, cwd string) (string, bool, bool) {
		if adapter == protocol.AdapterAgy {
			return "<spine_context>native-agy</spine_context>", true, true
		}
		return "<spine_context profile=\"orbit\" mode=\"" + mode + "\">\n[self] stay concise\n</spine_context>", false, true
	})

	// 1. Mixed human+receipt initial goal splits into trusted human part & untrusted machine part.
	code, raw := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title:   "Unified View Task",
		Goal:    "请保持移动端底部导航，不要改动 review 入口。\n\n[子会话汇报]\nbootstrap receipt",
		Adapter: protocol.AdapterAgy,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create task = %d: %s", code, string(raw))
	}
	var created protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &created)
	taskID := created.Task.TaskID
	df1 := env.waitDispatchForTask(t, taskID, 5*time.Second)

	code, raw = env.doAPI(t, http.MethodGet, "/api/tasks/"+taskID+"/context/inputs", nil, nil)
	var inpResp protocol.TaskContextInputsResponse
	if code != http.StatusOK || json.Unmarshal(raw, &inpResp) != nil || len(inpResp.Inputs) != 1 || len(inpResp.Inputs[0].Parts) < 2 {
		t.Fatalf("expected mixed input split into >=2 parts: code=%d resp=%+v", code, inpResp)
	}
	inp0 := inpResp.Inputs[0]
	var humanPt, receiptPt protocol.ContextInputPart
	for _, pt := range inp0.Parts {
		if pt.Trusted && pt.Kind == protocol.InputPartHuman {
			humanPt = pt
		} else if !pt.Trusted {
			receiptPt = pt
		}
	}

	delegateHeaders := map[string]string{
		"X-Orbit-Machine-Id": "hub-node",
		"Authorization":      "Bearer " + env.runnerToken,
	}
	// (a) Agent forged confirmed_human without quote -> downgraded to candidate_unverified.
	code, raw = env.doAPI(t, http.MethodPost, "/api/runner/delegate/context-decision", map[string]any{
		"taskId": taskID, "attemptId": df1.AttemptID,
		"decision": protocol.RecordContextDecisionRequest{
			RuleID: "unverified-guess", Scope: protocol.ContextDecisionScope{Artifact: "nav"},
			Change: protocol.DecisionRestrict, Effect: protocol.ContextDecisionEffect{Summary: "Maybe hide desktop sidebar"},
			Authority: protocol.AuthorityConfirmedHuman,
		},
	}, delegateHeaders)
	var unvDec protocol.ContextDecision
	if code != http.StatusCreated || json.Unmarshal(raw, &unvDec) != nil || unvDec.Authority != protocol.AuthorityCandidateUnverified {
		t.Fatalf("expected candidate_unverified from unquoted agent delegate, got code=%d auth=%s", code, unvDec.Authority)
	}

	// (b) Agent quoting untrusted machine receipt part -> 403.
	if code, raw = env.doAPI(t, http.MethodPost, "/api/runner/delegate/context-decision", map[string]any{
		"taskId": taskID, "attemptId": df1.AttemptID,
		"decision": protocol.RecordContextDecisionRequest{
			InputID: inp0.InputID, PartID: receiptPt.PartID, RuleID: "bad-machine-quote",
			Change: protocol.DecisionPreserve, Effect: protocol.ContextDecisionEffect{Summary: "Bad"},
			Quote: &protocol.ContextDecisionQuote{Ref: "turn/" + inp0.InputID, RangeBytes: []int{0, len(receiptPt.Text)}, SHA256: receiptPt.SHA256},
		},
	}, delegateHeaders); code != http.StatusForbidden {
		t.Fatalf("expected 403 for machine receipt quote, got %d: %s", code, string(raw))
	}

	// (c) Agent submitting exact verified human quote -> confirmed_human.
	code, raw = env.doAPI(t, http.MethodPost, "/api/runner/delegate/context-decision", map[string]any{
		"taskId": taskID, "attemptId": df1.AttemptID,
		"decision": protocol.RecordContextDecisionRequest{
			InputID: inp0.InputID, PartID: humanPt.PartID, RuleID: "review-entry",
			Scope: protocol.ContextDecisionScope{Artifact: "nav"}, Change: protocol.DecisionPreserve,
			Effect: protocol.ContextDecisionEffect{Summary: "Keep review entry intact", Why: "Explicit user quote"},
			Quote:  &protocol.ContextDecisionQuote{Ref: "turn/" + inp0.InputID, RangeBytes: []int{0, len(humanPt.Text)}, SHA256: sha256HexStr(humanPt.Text)},
		},
	}, delegateHeaders)
	var confDec protocol.ContextDecision
	if code != http.StatusCreated || json.Unmarshal(raw, &confDec) != nil || confDec.Authority != protocol.AuthorityConfirmedHuman {
		t.Fatalf("expected confirmed_human on verified quote, got code=%d auth=%s", code, confDec.Authority)
	}

	// Record & supersede desktop rule.
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+taskID+"/context/decisions", protocol.RecordContextDecisionRequest{
		RuleID: "nav-layout", Scope: protocol.ContextDecisionScope{Artifact: "nav", Condition: "desktop"},
		Change: protocol.DecisionPreserve, Effect: protocol.ContextDecisionEffect{Summary: "OLD_SUPERSEDED_DESKTOP_LAYOUT_V1"},
	}, nil)
	var oldDesk protocol.ContextDecision
	_ = json.Unmarshal(raw, &oldDesk)
	if code != http.StatusCreated {
		t.Fatalf("record desktop v1 = %d: %s", code, string(raw))
	}
	if code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+taskID+"/context/decisions", protocol.RecordContextDecisionRequest{
		RuleID: "nav-layout", Scope: protocol.ContextDecisionScope{Artifact: "nav", Condition: "desktop"},
		Change: protocol.DecisionReplace, Effect: protocol.ContextDecisionEffect{Summary: "NEW_ACTIVE_DESKTOP_LAYOUT_V2"},
		Replaces: []string{oldDesk.ID},
	}, nil); code != http.StatusCreated {
		t.Fatalf("record desktop v2 = %d: %s", code, string(raw))
	}
	finishAttemptWithReply(t, env, df1, "prov_agy_u1", "Agy reply: built nav v2 baseline", protocol.AttemptSucceeded)

	// 2. Read-only Bus peek in Working View advances ZERO Bus cursors.
	if code, raw = env.doAPI(t, http.MethodPost, "/api/v1/bus/say", map[string]any{
		"to": "task:" + taskID, "body": "Bus status ping: deploy checklist pending",
		"priority": "normal", "wake": false, "meta": map[string]any{"no_wake": true},
	}, nil); code != http.StatusOK && code != http.StatusCreated {
		t.Fatalf("bus say = %d: %s", code, string(raw))
	}
	for i := 0; i < 2; i++ {
		code, raw = env.doAPI(t, http.MethodGet, "/api/tasks/"+taskID+"/context/working-view?adapter=codex", nil, nil)
		var wv protocol.WorkingViewResponse
		if code != http.StatusOK || json.Unmarshal(raw, &wv) != nil {
			t.Fatalf("GET working-view #%d = %d: %s", i, code, string(raw))
		}
		if wv.TotalUnits > hub.WorkingViewMaxTotalUnits || wv.TaskUnits > hub.WorkingViewMaxTaskSubtotalUnits {
			t.Fatalf("working view budget exceeded: total=%d task=%d", wv.TotalUnits, wv.TaskUnits)
		}
		if !wv.SubjectInjected || extractXMLBlock(wv.Rendered, "<spine_context", "</spine_context>") == "" {
			t.Fatalf("expected balanced <spine_context> on codex working view")
		}
		secs := splitMarkdownSections(wv.Rendered)
		confIdx := findSectionIndex(secs, "NEW_ACTIVE_DESKTOP_LAYOUT_V2")
		verbIdx := findSectionIndex(secs, "["+inp0.InputID+"] 请保持移动端底部导航")
		gapIdx := findSectionIndex(secs, "Maybe hide desktop sidebar")
		if confIdx < 0 || verbIdx <= confIdx || gapIdx <= verbIdx {
			t.Fatalf("expected confirmed rules (%d) < human verbatim (%d) < unverified candidate (%d):\n%s", confIdx, verbIdx, gapIdx, wv.Rendered)
		}
		if !strings.Contains(secs[confIdx], "Keep review entry intact") || !strings.Contains(secs[confIdx], oldDesk.ID) || strings.Contains(secs[confIdx], "Maybe hide desktop sidebar") {
			t.Fatalf("confirmed decisions section violated trust/provenance invariants:\n%s", secs[confIdx])
		}
		if strings.Contains(secs[verbIdx], "Maybe hide desktop sidebar") || strings.Contains(secs[verbIdx], "bootstrap receipt") {
			t.Fatalf("human verbatim section leaked untrusted content:\n%s", secs[verbIdx])
		}
		if !strings.Contains(secs[gapIdx], "Agy reply: built nav v2 baseline") {
			t.Fatalf("expected unverified candidate isolated inside outcomes/gaps section:\n%s", secs[gapIdx])
		}
		for _, want := range []string{"unread=1", "Bus status ping"} {
			if !strings.Contains(wv.Rendered, want) {
				t.Fatalf("working view missing %q:\n%s", want, wv.Rendered)
			}
		}
		for _, forbidden := range []string{"OLD_SUPERSEDED_DESKTOP_LAYOUT_V1", "bootstrap receipt"} {
			if strings.Contains(wv.Rendered, forbidden) {
				t.Fatalf("working view leaked %q:\n%s", forbidden, wv.Rendered)
			}
		}
	}
	if code, raw = env.doAPI(t, http.MethodPost, "/api/v1/bus/read", map[string]any{"mailbox_id": "task:" + taskID, "limit": 5}, nil); code != http.StatusOK || !strings.Contains(string(raw), "Bus status ping: deploy checklist pending") {
		t.Fatalf("Working View read-only peek consumed Bus message: code=%d body=%s", code, string(raw))
	}

	// 3. Path C: Cross-adapter handover (agy -> fresh codex).
	if code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+taskID+"/followup", protocol.FollowupTaskRequest{
		Message: "Switch to codex for tests", Adapter: protocol.AdapterCodex, Mode: protocol.FollowupModeQueue,
	}, nil); code != http.StatusOK && code != http.StatusCreated {
		t.Fatalf("followup codex = %d: %s", code, string(raw))
	}
	dfCodex := env.waitDispatchForTask(t, taskID, 5*time.Second)
	deltaBlk := extractXMLBlock(dfCodex.Prompt, `<cross_adapter_delta task_id="`+taskID+`"`, "</cross_adapter_delta>")
	if deltaBlk == "" || extractXMLBlock(dfCodex.Prompt, "<spine_context", "</spine_context>") == "" {
		t.Fatalf("cross-adapter handover missing balanced XML envelopes:\n%s", dfCodex.Prompt)
	}
	deltaSecs := splitMarkdownSections(deltaBlk)
	deltaConfIdx := findSectionIndex(deltaSecs, "NEW_ACTIVE_DESKTOP_LAYOUT_V2")
	deltaGapIdx := findSectionIndex(deltaSecs, "Maybe hide desktop sidebar")
	if deltaConfIdx < 0 || deltaGapIdx <= deltaConfIdx || !strings.Contains(deltaSecs[deltaConfIdx], "Keep review entry intact") || strings.Contains(deltaSecs[deltaConfIdx], "Maybe hide desktop sidebar") || !strings.Contains(deltaSecs[deltaGapIdx], "Agy reply: built nav v2 baseline") {
		t.Fatalf("cross-adapter handover violated confirmed vs unverified section isolation (conf=%d gap=%d):\n%s", deltaConfIdx, deltaGapIdx, deltaBlk)
	}
	if strings.Contains(dfCodex.Prompt, "OLD_SUPERSEDED_DESKTOP_LAYOUT_V1") || utf8.RuneCountInString(dfCodex.Prompt) > 6500 {
		t.Fatalf("cross-adapter handover leaked superseded rule or exceeded size")
	}
	finishAttemptWithReply(t, env, dfCodex, "prov_codex_u1", "Codex reply: tests green", protocol.AttemptSucceeded)

	// 4. Path A: Hebi8 manual Fold populates HumanInputIDs/DecisionIDs & skips duplicate <spine_context> on agy.
	raw = mustDoAPI(t, env, http.MethodGet, "/api/hebi8/main", nil, http.StatusOK)
	var hebi8Main protocol.Hebi8MainResponse
	_ = json.Unmarshal(raw, &hebi8Main)
	hebi8ID := hebi8Main.Task.TaskID

	mustDoAPI(t, env, http.MethodPost, "/api/tasks/"+hebi8ID+"/followup", protocol.FollowupTaskRequest{
		Message: "Hebi8 第一轮：全线守住 5000 unit 上限，禁止加 12 张影子表。", Adapter: protocol.AdapterAgy, Mode: protocol.FollowupModeQueue,
	}, http.StatusOK, http.StatusCreated)
	dfH1 := env.waitDispatchForTask(t, hebi8ID, 5*time.Second)
	finishAttemptWithReply(t, env, dfH1, "prov_hebi8_g1", "收到，已锁定 5000 unit 上限与最小事件表路线。", protocol.AttemptSucceeded)

	raw = mustDoAPI(t, env, http.MethodPost, "/api/hebi8/decisions", protocol.RecordContextDecisionRequest{
		RuleID: "budget-cap", Scope: protocol.ContextDecisionScope{Artifact: "working-view"},
		Change: protocol.DecisionRestrict, Effect: protocol.ContextDecisionEffect{Summary: "Hard cap working view at 5000 units", Why: "Prevent prompt bloat"},
	}, http.StatusCreated)
	var hebi8Dec protocol.ContextDecision
	_ = json.Unmarshal(raw, &hebi8Dec)

	raw = mustDoAPI(t, env, http.MethodPost, "/api/hebi8/fold", protocol.Hebi8FoldRequest{Title: "Continuity v1 architecture lock"}, http.StatusCreated)
	var foldResp protocol.Hebi8FoldResponse
	if json.Unmarshal(raw, &foldResp) != nil || len(foldResp.Segment.HumanInputIDs) == 0 || len(foldResp.Segment.DecisionIDs) == 0 || foldResp.Segment.DecisionIDs[0] != hebi8Dec.ID {
		t.Fatalf("expected deterministic HumanInputIDs & DecisionIDs on folded segment: seg=%+v", foldResp.Segment)
	}

	mustDoAPI(t, env, http.MethodPost, "/api/tasks/"+hebi8ID+"/followup", protocol.FollowupTaskRequest{
		Message: "Hebi8 换代后第一轮：继续核对测试。", Adapter: protocol.AdapterAgy, Mode: protocol.FollowupModeQueue,
	}, http.StatusOK, http.StatusCreated)
	dfH2 := env.waitDispatchForTask(t, hebi8ID, 5*time.Second)
	if extractXMLBlock(dfH2.Prompt, "<hebi8_fold_opening", "</hebi8_fold_opening>") == "" {
		t.Fatalf("missing balanced <hebi8_fold_opening>:\n%s", dfH2.Prompt)
	}
	for _, want := range []string{"Hard cap working view at 5000 units", "全线守住 5000 unit 上限", "已锁定 5000 unit 上限"} {
		if !strings.Contains(dfH2.Prompt, want) {
			t.Fatalf("Hebi8 fold opening missing %q:\n%s", want, dfH2.Prompt)
		}
	}
	if strings.Contains(dfH2.Prompt, "<spine_context") {
		t.Fatalf("agy native hook active; Hebi8 fold opening MUST NOT double-inject <spine_context>")
	}
	finishAttemptWithReply(t, env, dfH2, "prov_hebi8_g2", "测试全部通过。", protocol.AttemptSucceeded)
}

// Verifies combined <turn_presence> + <hebi8_fold_opening> + heavy <spine_context> + <hebi8_participated_inbox>
// stays strictly <= 5,000 units with balanced XML and crash-safe deferred inbox cursor ACK
// (bare running, pre-prompt EventACPUsage, and pre-prompt crash leave items unread; driver output ACKs only displayed items).
func TestHebi8InboxDeferredACKCrashAndBudgetCap(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	env := setupLightMultiProjectHub(t)

	heavySpine := "<spine_context profile=\"orbit\" mode=\"interactive\">\n" +
		strings.Repeat("[note] Keep architecture minimal and preserve strict budget caps across fold rollovers.\n", 105) +
		"</spine_context>"
	env.srv.SetSpineSnapshotHookForTest(func(ctx context.Context, adapter protocol.Adapter, mode string, cwd string) (string, bool, bool) {
		if adapter == protocol.AdapterCodex {
			return heavySpine, false, true
		}
		return "<spine_context>native</spine_context>", true, true
	})

	raw := mustDoAPI(t, env, http.MethodGet, "/api/hebi8/main", nil, http.StatusOK)
	var hebi8Main protocol.Hebi8MainResponse
	_ = json.Unmarshal(raw, &hebi8Main)
	hebi8ID := hebi8Main.Task.TaskID

	mustDoAPI(t, env, http.MethodPost, "/api/tasks/"+hebi8ID+"/followup", protocol.FollowupTaskRequest{
		Message: "Hebi8 第一轮：建立核心基线。" + strings.Repeat("详细要求与上下文说明。", 30),
		Adapter: protocol.AdapterCodex, Mode: protocol.FollowupModeQueue,
	}, http.StatusCreated)
	dfH1 := env.waitDispatchForTask(t, hebi8ID, 5*time.Second)
	finishAttemptWithReply(t, env, dfH1, "prov_h1", "已确认核心基线。"+strings.Repeat("阶段结论与跟进要点。", 20), protocol.AttemptSucceeded)

	for i := 0; i < 6; i++ {
		mustDoAPI(t, env, http.MethodPost, "/api/hebi8/decisions", protocol.RecordContextDecisionRequest{
			RuleID: fmt.Sprintf("cap-rule-%02d", i+1),
			Scope:  protocol.ContextDecisionScope{Artifact: fmt.Sprintf("part_%02d", i+1)},
			Change: protocol.DecisionPreserve,
			Effect: protocol.ContextDecisionEffect{Summary: fmt.Sprintf("Boundary #%02d: %s", i+1, strings.Repeat("strict envelope budget enforcement ", 4))},
		}, http.StatusCreated)
	}
	if code, b := env.doAPI(t, http.MethodPost, "/api/hebi8/decisions", protocol.RecordContextDecisionRequest{
		RuleID: "keep-xml-intact",
		Scope:  protocol.ContextDecisionScope{Artifact: "working-view"},
		Change: protocol.DecisionRestrict,
		Effect: protocol.ContextDecisionEffect{Summary: "CRITICAL_CONFIRMED_DECISION_MUST_SURVIVE_BUDGET"},
	}, nil); code != http.StatusCreated {
		t.Fatalf("POST /api/hebi8/decisions = %d: %s", code, string(b))
	}
	if code, b := env.doAPI(t, http.MethodPost, "/api/hebi8/fold", protocol.Hebi8FoldRequest{
		Title: "Heavy budget fold", Summary: strings.Repeat("分段折叠摘要覆盖全部关键决策与待办。", 16),
	}, nil); code != http.StatusCreated {
		t.Fatalf("POST /api/hebi8/fold = %d: %s", code, string(b))
	}

	taskIDs := seedUnreadParticipatedTasks(t, env.st, "cap", 12)
	getUnread := func() int {
		t.Helper()
		_, b := env.doAPI(t, http.MethodGet, "/api/hebi8/inbox", nil, nil)
		var resp protocol.Hebi8InboxResponse
		_ = json.Unmarshal(b, &resp)
		return resp.UnreadCount
	}
	if got := getUnread(); got != 12 {
		t.Fatalf("expected 12 unread inbox items before Hebi8 turn, got %d", got)
	}

	userMsg := "汇总当前进展"
	if code, b := env.doAPI(t, http.MethodPost, "/api/tasks/"+hebi8ID+"/followup", protocol.FollowupTaskRequest{
		Message: userMsg, Adapter: protocol.AdapterCodex, Mode: protocol.FollowupModeQueue,
	}, nil); code != http.StatusCreated {
		t.Fatalf("hebi8 post-fold turn = %d: %s", code, string(b))
	}
	dfH2 := env.waitDispatchForTask(t, hebi8ID, 5*time.Second)

	tpBlock := extractXMLBlock(dfH2.Prompt, `<turn_presence mode="hebi8_human">`, "</turn_presence>")
	if tpBlock == "" || !strings.HasSuffix(dfH2.Prompt, "\n\n"+tpBlock) {
		t.Fatalf("expected trailing balanced hebi8_human <turn_presence> in post-fold prompt:\n%s", dfH2.Prompt)
	}
	withoutTP := strings.TrimSuffix(dfH2.Prompt, "\n\n"+tpBlock)
	if !strings.HasSuffix(withoutTP, userMsg) {
		t.Fatalf("expected userMsg right before trailing <turn_presence>:\n%s", dfH2.Prompt)
	}
	envelope := strings.TrimSuffix(withoutTP, userMsg) + "\n\n" + tpBlock
	if units := hub.EstimateContextUnits(envelope); units > hub.WorkingViewMaxTotalUnits {
		t.Fatalf("combined turn_presence + fold opening + spine + inbox exceeded %d units: got %d", hub.WorkingViewMaxTotalUnits, units)
	}
	for _, tags := range [][2]string{
		{`<turn_presence mode="hebi8_human">`, "</turn_presence>"},
		{"<hebi8_fold_opening", "</hebi8_fold_opening>"},
		{"<hebi8_participated_inbox", "</hebi8_participated_inbox>"},
	} {
		if extractXMLBlock(dfH2.Prompt, tags[0], tags[1]) == "" {
			t.Fatalf("missing balanced %s..%s in post-fold prompt", tags[0], tags[1])
		}
	}
	if strings.Contains(dfH2.Prompt, "<spine_context") && extractXMLBlock(dfH2.Prompt, "<spine_context", "</spine_context>") == "" {
		t.Fatalf("<spine_context> was sliced mid-XML")
	}
	if !strings.Contains(dfH2.Prompt, "CRITICAL_CONFIRMED_DECISION_MUST_SURVIVE_BUDGET") {
		t.Fatalf("confirmed decision dropped under heavy inbox/spine pressure")
	}

	displayed := 0
	for _, tid := range taskIDs {
		if strings.Contains(dfH2.Prompt, tid) {
			displayed++
		}
	}
	if displayed == 0 || displayed >= 12 {
		t.Fatalf("expected budget-bounded partial inbox display (1..11 of 12), got %d", displayed)
	}

	// 1) Bare pre-prompt running frame MUST NOT ACK.
	sendAttemptRunningOnly(t, env, dfH2, 1)
	if got := getUnread(); got != 12 {
		t.Fatalf("bare pre-prompt running frame ACKed inbox early: got %d want 12", got)
	}

	// 2) Pre-prompt EventACPUsage (emitted during session load before drv.Prompt) MUST NOT ACK.
	if _, err := env.st.IngestOutboxBatch(ctx, "hub-node", "inst-r1-1", protocol.AttemptOutboxBatchFrame{
		AttemptID: dfH2.AttemptID, LeaseToken: dfH2.LeaseToken,
		Items: []protocol.OutboxItem{{
			OutboxSeq: 2, EventID: "evt_pre_usage_" + dfH2.AttemptID, FrameType: protocol.OutboxFrameEvents,
			Payload: map[string]any{
				"kind": string(protocol.EventACPUsage), "visibility": string(protocol.VisibilityRawACP),
				"actorKind": string(protocol.ActorAgent), "actorId": "codex",
				"payload": map[string]any{"used": 12000, "size": 200000},
			},
			TS: time.Now().UnixMilli(),
		}},
	}); err != nil {
		t.Fatalf("ingest pre-prompt usage: %v", err)
	}
	if got := getUnread(); got != 12 {
		t.Fatalf("pre-prompt EventACPUsage ACKed inbox early: got %d want 12", got)
	}

	// 3) Pre-prompt crash leaves ALL 12 items unread.
	if _, err := env.st.IngestOutboxBatch(ctx, "hub-node", "inst-r1-1", protocol.AttemptOutboxBatchFrame{
		AttemptID: dfH2.AttemptID, LeaseToken: dfH2.LeaseToken,
		Items: []protocol.OutboxItem{{
			OutboxSeq: 3, EventID: "evt_fail_before_prompt_" + dfH2.AttemptID, FrameType: protocol.OutboxFrameState,
			Payload: map[string]any{
				"state": string(protocol.AttemptFailed), "errorCode": "SESSION_PREPARE_FAILED",
				"errorDetail": "runner crashed before drv.Prompt", "promptNotDelivered": true,
			},
			TS: time.Now().UnixMilli() + 1,
		}},
	}); err != nil {
		t.Fatalf("ingest pre-prompt crash: %v", err)
	}
	waitAttemptTerminalLocal(t, env.st, dfH2.AttemptID)
	if got := getUnread(); got != 12 {
		t.Fatalf("pre-prompt crash dropped unread inbox items: got %d want 12", got)
	}

	// 4) Retry turn + driver prompt observation (ACP thought batch) ACKs ONLY displayed items; omitted items stay unread.
	if code, b := env.doAPI(t, http.MethodPost, "/api/tasks/"+hebi8ID+"/followup", protocol.FollowupTaskRequest{
		Message: userMsg, Adapter: protocol.AdapterCodex, Mode: protocol.FollowupModeQueue,
	}, nil); code != http.StatusCreated {
		t.Fatalf("hebi8 retry turn = %d: %s", code, string(b))
	}
	dfH3 := env.waitDispatchForTask(t, hebi8ID, 5*time.Second)
	displayedRetry := 0
	for _, tid := range taskIDs {
		if strings.Contains(dfH3.Prompt, tid) {
			displayedRetry++
		}
	}
	if displayedRetry == 0 || displayedRetry >= 12 {
		t.Fatalf("expected partial display on retry, got %d/12", displayedRetry)
	}
	if _, err := env.st.IngestOutboxBatch(ctx, "hub-node", "inst-r1-1", protocol.AttemptOutboxBatchFrame{
		AttemptID: dfH3.AttemptID, LeaseToken: dfH3.LeaseToken,
		Items: []protocol.OutboxItem{
			{OutboxSeq: 1, EventID: "evt_h3_run", FrameType: protocol.OutboxFrameState, Payload: map[string]any{"state": string(protocol.AttemptRunning), "providerSessionId": "prov_h3"}, TS: time.Now().UnixMilli()},
			{OutboxSeq: 2, EventID: "evt_h3_thought", FrameType: protocol.OutboxFrameEvents, Payload: map[string]any{
				"kind": string(protocol.EventACPThoughtBatch), "visibility": string(protocol.VisibilityRawACP),
				"actorKind": string(protocol.ActorAgent), "actorId": "codex",
				"payload": map[string]any{"text": "Reading displayed inbox items..."},
			}, TS: time.Now().UnixMilli() + 1},
		},
	}); err != nil {
		t.Fatalf("ingest thought batch: %v", err)
	}
	if got := getUnread(); got != 12-displayedRetry {
		t.Fatalf("expected ONLY displayed %d items ACKed (remaining=%d), got unread=%d", displayedRetry, 12-displayedRetry, got)
	}
}

func TestSameAdapterActiveDecisionsDeltaAndFallbackFreshPrompt(t *testing.T) {
	t.Parallel()
	env := setupLightMultiProjectHub(t)
	env.srv.SetSpineSnapshotHookForTest(func(ctx context.Context, adapter protocol.Adapter, mode string, cwd string) (string, bool, bool) {
		return "", false, false
	})

	code, raw := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title: "Decision Delta Task", Goal: "Initial setup on agy", Adapter: protocol.AdapterAgy,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create task = %d: %s", code, string(raw))
	}
	var created protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &created)
	taskID := created.Task.TaskID
	df1 := env.waitDispatchForTask(t, taskID, 5*time.Second)
	finishAttemptWithReply(t, env, df1, "prov_agy_s1", "Turn 1 done.", protocol.AttemptSucceeded)

	// Record confirmed rule-alpha externally via human API.
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+taskID+"/context/decisions", protocol.RecordContextDecisionRequest{
		RuleID: "rule-alpha", Scope: protocol.ContextDecisionScope{Artifact: "api"},
		Change: protocol.DecisionRestrict, Effect: protocol.ContextDecisionEffect{Summary: "Never break v1 REST payload"},
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("record rule-alpha = %d: %s", code, string(raw))
	}
	var decAlpha protocol.ContextDecision
	_ = json.Unmarshal(raw, &decAlpha)

	// Leading /compact skips <active_decisions> AND MUST NOT advance last_synced_decision_seq!
	if code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+taskID+"/followup", protocol.FollowupTaskRequest{
		Message: "/compact", Adapter: protocol.AdapterAgy, Mode: protocol.FollowupModeQueue,
	}, nil); code != http.StatusCreated {
		t.Fatalf("followup /compact = %d: %s", code, string(raw))
	}
	dfSlash := env.waitDispatchForTask(t, taskID, 5*time.Second)
	if !strings.HasPrefix(strings.TrimSpace(dfSlash.Prompt), "/compact") || strings.Contains(dfSlash.Prompt, "<active_decisions") {
		t.Fatalf("expected clean /compact without <active_decisions>:\n%s", dfSlash.Prompt)
	}
	finishAttemptWithReply(t, env, dfSlash, "prov_agy_s1", "Compacted.", protocol.AttemptSucceeded)

	// Next regular turn on SAME adapter receives <active_decisions> AND bundles FallbackFreshPrompt.
	mustDoAPI(t, env, http.MethodPost, "/api/tasks/"+taskID+"/followup", protocol.FollowupTaskRequest{
		Message: "Continue on agy step 2", Adapter: protocol.AdapterAgy, Mode: protocol.FollowupModeQueue,
	}, http.StatusCreated)
	df2 := env.waitDispatchForTask(t, taskID, 5*time.Second)
	if !strings.Contains(df2.Prompt, "<active_decisions") || !strings.Contains(df2.Prompt, "Never break v1 REST payload") {
		t.Fatalf("same-adapter turn 2 missing <active_decisions> delta after /compact:\n%s", df2.Prompt)
	}
	if extractXMLBlock(df2.FallbackFreshPrompt, "<session_recovery_opening", "</session_recovery_opening>") == "" || !strings.Contains(df2.FallbackFreshPrompt, "Never break v1 REST payload") {
		t.Fatalf("resumable dispatch missing balanced FallbackFreshPrompt Working View:\n%s", df2.FallbackFreshPrompt)
	}
	finishAttemptWithReply(t, env, df2, "prov_agy_s1", "Turn 2 done.", protocol.AttemptSucceeded)

	// Unchanged decisions are NOT redundantly re-sent.
	mustDoAPI(t, env, http.MethodPost, "/api/tasks/"+taskID+"/followup", protocol.FollowupTaskRequest{
		Message: "Continue on agy step 3", Adapter: protocol.AdapterAgy, Mode: protocol.FollowupModeQueue,
	}, http.StatusCreated)
	df3 := env.waitDispatchForTask(t, taskID, 5*time.Second)
	if strings.Contains(df3.Prompt, "<active_decisions") {
		t.Fatalf("turn 3 should NOT resend unchanged <active_decisions>:\n%s", df3.Prompt)
	}
	finishAttemptWithReply(t, env, df3, "prov_agy_s1", "Turn 3 done.", protocol.AttemptSucceeded)

	// Releasing the last active rule emits explicit status="empty" + released_rules.
	mustDoAPI(t, env, http.MethodPost, "/api/tasks/"+taskID+"/context/decisions", protocol.RecordContextDecisionRequest{
		RuleID: "rule-alpha", Scope: protocol.ContextDecisionScope{Artifact: "api"},
		Change: protocol.DecisionRelease, Effect: protocol.ContextDecisionEffect{Summary: "Released v1 lock"},
		Replaces: []string{decAlpha.ID},
	}, http.StatusCreated)
	mustDoAPI(t, env, http.MethodPost, "/api/tasks/"+taskID+"/followup", protocol.FollowupTaskRequest{
		Message: "Continue on agy step 4", Adapter: protocol.AdapterAgy, Mode: protocol.FollowupModeQueue,
	}, http.StatusCreated)
	df4 := env.waitDispatchForTask(t, taskID, 5*time.Second)
	if !strings.Contains(df4.Prompt, `<active_decisions status="empty"`) || !strings.Contains(df4.Prompt, `released_rules="rule-alpha"`) {
		t.Fatalf("releasing last active rule MUST emit explicit status=\"empty\" marker:\n%s", df4.Prompt)
	}
	finishAttemptWithReply(t, env, df4, "prov_agy_s1", "Turn 4 done.", protocol.AttemptSucceeded)

	// Heavy cross-adapter turns on codex MUST NOT crowd out <active_decisions> when returning to agy.
	for i := 0; i < 4; i++ {
		mustDoAPI(t, env, http.MethodPost, "/api/tasks/"+taskID+"/followup", protocol.FollowupTaskRequest{
			Message: fmt.Sprintf("Codex heavy turn %d: %s", i+1, strings.Repeat("verbose context payload ", 40)),
			Adapter: protocol.AdapterCodex, Mode: protocol.FollowupModeQueue,
		}, http.StatusCreated)
		dfC := env.waitDispatchForTask(t, taskID, 5*time.Second)
		finishAttemptWithReply(t, env, dfC, "prov_codex_heavy", strings.Repeat("Extensive codex analysis output with code snippets and logs. ", 50), protocol.AttemptSucceeded)
	}
	mustDoAPI(t, env, http.MethodPost, "/api/tasks/"+taskID+"/context/decisions", protocol.RecordContextDecisionRequest{
		RuleID: "rule-beta", Scope: protocol.ContextDecisionScope{Artifact: "db"},
		Change: protocol.DecisionRestrict, Effect: protocol.ContextDecisionEffect{Summary: "BETA_RESERVED_BUDGET_INVARIANT"},
	}, http.StatusCreated)
	mustDoAPI(t, env, http.MethodPost, "/api/tasks/"+taskID+"/followup", protocol.FollowupTaskRequest{
		Message: "Back to agy after heavy codex turns", Adapter: protocol.AdapterAgy, Mode: protocol.FollowupModeQueue,
	}, http.StatusCreated)
	dfBack := env.waitDispatchForTask(t, taskID, 5*time.Second)
	if !strings.Contains(dfBack.Prompt, "<active_decisions") || !strings.Contains(dfBack.Prompt, "BETA_RESERVED_BUDGET_INVARIANT") {
		t.Fatalf("heavy cross-adapter turns crowded out <active_decisions>:\n%s", dfBack.Prompt)
	}
	finishAttemptWithReply(t, env, dfBack, "prov_agy_s1", "Back on agy.", protocol.AttemptSucceeded)
}

func TestAuthenticatedNonHumanActorOnQueueAndAnnotations(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	env := setupStoreOnlyHub(t)

	parent, err := env.st.CreateTask(ctx, store.CreateTaskParams{
		ProjectID: "demo-app", Title: "Parent", Goal: "Parent goal",
		MachineID: "hub-node", Adapter: protocol.AdapterAgy, ActorKind: protocol.ActorHuman, InputProvenance: protocol.InputProvenanceHumanDirect,
	})
	if err != nil {
		t.Fatalf("create parent: %v", err)
	}
	worker, err := env.st.CreateTask(ctx, store.CreateTaskParams{
		ProjectID: "demo-app", ParentTaskID: parent.Task.TaskID, Title: "Worker Child", Goal: "Automated child task",
		MachineID: "hub-node", Adapter: protocol.AdapterAgy, ActorKind: protocol.ActorAgent, InputProvenance: protocol.InputProvenanceAgentDelegation,
		CreateAttempt: true,
	})
	if err != nil || worker.Attempt == nil {
		t.Fatalf("create worker: %v", err)
	}
	workerID := worker.Task.TaskID
	paHeaders := map[string]string{"X-Orbit-Actor-Kind": "pa", "X-Orbit-Actor": "hebi8-pa"}

	code, body := env.doAPI(t, http.MethodPost, "/api/tasks/"+workerID+"/queue", map[string]any{
		"kind": "followup", "body": "PA queued automated check",
	}, paHeaders)
	var pi protocol.PendingInput
	if code != http.StatusCreated || json.Unmarshal(body, &pi) != nil || pi.Source == protocol.PendingSourceHuman {
		t.Fatalf("PA /queue with omitted source stamped human source: code=%d pi=%+v", code, pi)
	}
	if code, body = env.doAPI(t, http.MethodPatch, "/api/tasks/"+workerID+"/queue/"+pi.InputID, map[string]any{
		"body": "PA edited queued automated check",
	}, paHeaders); code != http.StatusOK {
		t.Fatalf("PA PATCH /queue = %d: %s", code, string(body))
	}

	if _, err := env.st.WriteDB().ExecContext(ctx, `
		INSERT INTO deliveries (
			delivery_id, project_id, task_id, attempt_id, source_machine_id,
			repo_identity, base_sha, head_sha, git_ref, kind, summary,
			manifest_json, verified_machines_json, ryugi_sync_state, late_arrival, pinned, created_at
		) VALUES ('dlv_r1_worker_1', 'demo-app', ?, ?, 'hub-node', 'demo-app', 'abc1234', 'def5678', 'refs/orbit/deliveries/dlv_r1_worker_1', 'code_diff', 'worker diff', '{}', '{}', 'none', 0, 1, ?)
	`, workerID, worker.Attempt.AttemptID, time.Now().UnixMilli()); err != nil {
		t.Fatalf("seed delivery on worker: %v", err)
	}
	code, body = env.doAPI(t, http.MethodPost, "/api/deliveries/dlv_r1_worker_1/annotations", protocol.CreateAnnotationRequest{
		Source: protocol.AnnotationSourceDiffDrawer, Anchor: protocol.AnnotationAnchor{Path: "main.go", StartLine: 1, EndLine: 2}, Body: "PA review note",
	}, paHeaders)
	var annResp protocol.CreateAnnotationResponse
	if code != http.StatusCreated || json.Unmarshal(body, &annResp) != nil {
		t.Fatalf("PA create annotation = %d: %s", code, string(body))
	}
	if code, body = env.doAPI(t, http.MethodPost, "/api/tasks/"+workerID+"/dispatch-annotations", protocol.DispatchAnnotationsRequest{
		AnnotationIDs: []string{annResp.Annotation.AnnotationID}, Message: "PA dispatch note", Mode: protocol.FollowupModeQueue,
	}, paHeaders); code != http.StatusOK && code != http.StatusCreated {
		t.Fatalf("PA dispatch-annotations = %d: %s", code, string(body))
	}

	if cont, err := env.st.GetTaskContinuityState(ctx, workerID); err != nil || cont.Tier != protocol.ContinuityTierWorker {
		t.Fatalf("PA queue/annotations MUST NOT promote worker -> interactive: %+v err=%v", cont, err)
	}
	inputs, err := env.st.ListTaskContextInputs(ctx, workerID, 20)
	if err != nil {
		t.Fatalf("ListTaskContextInputs: %v", err)
	}
	for _, inp := range inputs {
		if inp.HasVerifiedHuman || inp.Provenance == protocol.InputProvenanceHumanDirect || inp.Provenance == protocol.InputProvenanceHumanAnnotation {
			t.Fatalf("PA actor stamped trusted human provenance: %+v", inp)
		}
	}
}

func TestLiveWorkingViewRebuildOnCrossAdapterHandover(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	env := setupLightMultiProjectHub(t)

	heavyCodexSpine := "<spine_context profile=\"orbit\" mode=\"interactive\">\n" +
		strings.Repeat("[rule] Persistent memory line that must never be sliced mid-XML.\n", 140) +
		"</spine_context>"
	env.srv.SetSpineSnapshotHookForTest(func(ctx context.Context, adapter protocol.Adapter, mode string, cwd string) (string, bool, bool) {
		if adapter == protocol.AdapterAgy {
			return "<spine_context>native-agy</spine_context>", true, true
		}
		return heavyCodexSpine, false, true
	})

	humanGoal := "保留底部导航栏。"
	code, raw := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title: "Live Handover Rebuild", Goal: humanGoal, Adapter: protocol.AdapterCodex,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create task = %d: %s", code, string(raw))
	}
	var created protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &created)
	taskID := created.Task.TaskID
	df1 := env.waitDispatchForTask(t, taskID, 5*time.Second)

	inputs, err := env.st.ListTaskContextInputs(ctx, taskID, 5)
	if err != nil || len(inputs) != 1 {
		t.Fatalf("ListTaskContextInputs: len=%d err=%v", len(inputs), err)
	}
	inp0 := inputs[0]

	code, raw = env.doAPI(t, http.MethodPost, "/api/runner/delegate/context-decision", map[string]any{
		"taskId": taskID, "attemptId": df1.AttemptID,
		"decision": protocol.RecordContextDecisionRequest{
			InputID: inp0.InputID, RuleID: "bottom-nav", Scope: protocol.ContextDecisionScope{Artifact: "nav"},
			Change: protocol.DecisionPreserve, Effect: protocol.ContextDecisionEffect{Summary: "STALE_V2_RULE_BEFORE_HANDOVER"},
			Quote: &protocol.ContextDecisionQuote{Ref: "turn/" + inp0.InputID, RangeBytes: []int{0, len(humanGoal)}, SHA256: sha256HexStr(humanGoal)},
		},
	}, map[string]string{"X-Orbit-Machine-Id": "hub-node", "Authorization": "Bearer " + env.runnerToken})
	var decV2 protocol.ContextDecision
	if code != http.StatusCreated || json.Unmarshal(raw, &decV2) != nil {
		t.Fatalf("record V2 = %d: %s", code, string(raw))
	}
	finishAttemptWithReply(t, env, df1, "prov_codex_1", "Turn 1 on codex done.", protocol.AttemptSucceeded)

	// Codex Working View keeps balanced </spine_context> + V2 + <= 5,000 units.
	wvCodex, err := env.srv.AssembleWorkingView(ctx, hub.WorkingViewRequest{TaskID: taskID, TargetAdapter: protocol.AdapterCodex, Purpose: "inspect"})
	if err != nil || wvCodex.TotalUnits > hub.WorkingViewMaxTotalUnits || extractXMLBlock(wvCodex.Rendered, "<spine_context", "</spine_context>") == "" || !strings.Contains(wvCodex.Rendered, "STALE_V2_RULE_BEFORE_HANDOVER") {
		t.Fatalf("codex Working View failed budget/XML/V2 invariants: total=%d err=%v", wvCodex.TotalUnits, err)
	}

	// Record V3 replacing V2 before cross-adapter handover to agy.
	if code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+taskID+"/context/decisions", protocol.RecordContextDecisionRequest{
		InputID: inp0.InputID, RuleID: "bottom-nav", Scope: protocol.ContextDecisionScope{Artifact: "nav"},
		Change: protocol.DecisionReplace, Effect: protocol.ContextDecisionEffect{Summary: "LIVE_V3_RULE_AFTER_HANDOVER"},
		Replaces: []string{decV2.ID},
		Quote:    &protocol.ContextDecisionQuote{Ref: "turn/" + inp0.InputID, RangeBytes: []int{0, len(humanGoal)}, SHA256: sha256HexStr(humanGoal)},
	}, nil); code != http.StatusCreated {
		t.Fatalf("record V3 = %d: %s", code, string(raw))
	}

	if code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+taskID+"/followup", protocol.FollowupTaskRequest{
		Message: "Continue on agy", Adapter: protocol.AdapterAgy, Mode: protocol.FollowupModeQueue,
	}, nil); code != http.StatusCreated {
		t.Fatalf("handover to agy = %d: %s", code, string(raw))
	}
	dfAgy := env.waitDispatchForTask(t, taskID, 5*time.Second)
	if !strings.Contains(dfAgy.Prompt, "LIVE_V3_RULE_AFTER_HANDOVER") || strings.Contains(dfAgy.Prompt, "STALE_V2_RULE_BEFORE_HANDOVER") {
		t.Fatalf("handover did not live-rebuild V3 replacing V2:\n%s", dfAgy.Prompt)
	}
	if strings.Contains(dfAgy.Prompt, "<spine_context") {
		t.Fatalf("native-hook agy handover MUST NOT inject <spine_context>")
	}
	deltaBlk := extractXMLBlock(dfAgy.Prompt, "<cross_adapter_delta", "</cross_adapter_delta>")
	if deltaBlk == "" {
		t.Fatalf("missing balanced <cross_adapter_delta> in cross-adapter handover:\n%s", dfAgy.Prompt)
	}
	secs := splitMarkdownSections(deltaBlk)
	confIdx := findSectionIndex(secs, "LIVE_V3_RULE_AFTER_HANDOVER")
	outIdx := findSectionIndex(secs, "Turn 1 on codex done.")
	if confIdx < 0 || outIdx <= confIdx {
		t.Fatalf("expected confirmed boundaries (%d) before outcomes (%d):\n%s", confIdx, outIdx, deltaBlk)
	}
	if !strings.Contains(secs[confIdx], fmt.Sprintf("[%s]: %q", inp0.InputID, humanGoal)) {
		t.Fatalf("confirmed boundaries section missing inline verified quote excerpt:\n%s", secs[confIdx])
	}
}

func TestResetFloorIsolationAndRealWorktreeGitProbe(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	env := setupLightMultiProjectHub(t)
	env.srv.SetSpineSnapshotHookForTest(func(ctx context.Context, adapter protocol.Adapter, mode string, cwd string) (string, bool, bool) {
		return "", false, false
	})

	repoDir := filepath.Join(t.TempDir(), "repo")
	_ = os.MkdirAll(repoDir, 0o755)
	runGitForHubTest(t, repoDir, "init")
	runGitForHubTest(t, repoDir, "config", "user.email", "user@example.com")
	runGitForHubTest(t, repoDir, "config", "user.name", "Orbit Test")
	_ = os.WriteFile(filepath.Join(repoDir, "app.go"), []byte("package main\n"), 0o644)
	runGitForHubTest(t, repoDir, "add", "app.go")
	runGitForHubTest(t, repoDir, "commit", "-m", "initial")

	wtDir := filepath.Join(t.TempDir(), "wt-task")
	runGitForHubTest(t, repoDir, "worktree", "add", "-b", "orbit/live-wt", wtDir)
	_ = os.WriteFile(filepath.Join(wtDir, "changed.go"), []byte("package main // dirty\n"), 0o644)
	wantSHA := runGitForHubTest(t, wtDir, "rev-parse", "--short=12", "HEAD")

	code, raw := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title: "PRE_RESET_SECRET_TITLE", Goal: "PRE_RESET_SECRET_GOAL", Adapter: protocol.AdapterAgy,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create task = %d: %s", code, string(raw))
	}
	var created protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &created)
	taskID := created.Task.TaskID
	df1 := env.waitDispatchForTask(t, taskID, 5*time.Second)

	mustDoAPI(t, env, http.MethodPost, "/api/tasks/"+taskID+"/context/decisions", protocol.RecordContextDecisionRequest{
		RuleID: "pre-reset-rule", Scope: protocol.ContextDecisionScope{Artifact: "legacy"},
		Change: protocol.DecisionRestrict, Effect: protocol.ContextDecisionEffect{Summary: "PRE_RESET_DECISION_SHOULD_NOT_LEAK"},
	}, http.StatusCreated)

	if _, err := env.st.IngestOutboxBatch(ctx, "hub-node", "inst-r1-wt", protocol.AttemptOutboxBatchFrame{
		AttemptID: df1.AttemptID, LeaseToken: df1.LeaseToken,
		Items: []protocol.OutboxItem{
			{OutboxSeq: 1, EventID: "evt_wt_run", FrameType: protocol.OutboxFrameState, Payload: map[string]any{"state": string(protocol.AttemptRunning), "providerSessionId": "prov_pre_1", "worktreePath": wtDir}, TS: time.Now().UnixMilli()},
			{OutboxSeq: 2, EventID: "evt_wt_msg", FrameType: protocol.OutboxFrameEvents, Payload: map[string]any{
				"kind": string(protocol.EventACPMessageBatch), "visibility": string(protocol.VisibilityRawACP),
				"actorKind": string(protocol.ActorAgent), "actorId": "agy", "payload": map[string]any{"text": "PRE_RESET_ASSISTANT_REPLY"},
			}, TS: time.Now().UnixMilli() + 1},
			{OutboxSeq: 3, EventID: "evt_wt_done", FrameType: protocol.OutboxFrameState, Payload: map[string]any{"state": string(protocol.AttemptSucceeded), "worktreePath": wtDir, "promptObserved": true}, TS: time.Now().UnixMilli() + 2},
		},
	}); err != nil {
		t.Fatalf("finish turn 1 with worktree: %v", err)
	}
	waitAttemptTerminalLocal(t, env.st, df1.AttemptID)

	// Record an IDLE pre-reset decision (attempt_id == '') AND seed a pre-reset rollover StateCard.
	mustDoAPI(t, env, http.MethodPost, "/api/tasks/"+taskID+"/context/decisions", protocol.RecordContextDecisionRequest{
		RuleID: "rule-idle-pre-reset", Scope: protocol.ContextDecisionScope{Artifact: "api"},
		Change: protocol.DecisionRestrict, Effect: protocol.ContextDecisionEffect{Summary: "IDLE_PRE_RESET_RULE_MUST_NOT_LEAK"},
	}, http.StatusCreated)
	mustExecSQL(t, env.st, `
		INSERT INTO task_rollover_state (task_id, generation, state_card_json, last_sealed_attempt_no, updated_at)
		VALUES (?, 1, '{"goalAndPlan":"PRE_RESET_STATE_CARD_PLAN","lockedInvariants":["PRE_RESET_STATE_CARD_INV"],"oneLiner":"PRE_RESET_ONE_LINER"}', 1, ?)
		ON CONFLICT(task_id) DO UPDATE SET state_card_json = excluded.state_card_json, last_sealed_attempt_no = excluded.last_sealed_attempt_no, updated_at = excluded.updated_at
	`, taskID, time.Now().UnixMilli())

	// Explicit reset (fork_new_session): reset turn ITSELF MUST NOT carry pre-reset <active_decisions>.
	if code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+taskID+"/followup", protocol.FollowupTaskRequest{
		Message: "POST_RESET_FRESH_FOCUS: start completely clean", Adapter: protocol.AdapterAgy, Mode: protocol.FollowupModeForkNewSession,
	}, nil); code != http.StatusCreated {
		t.Fatalf("reset followup = %d: %s", code, string(raw))
	}
	dfReset := env.waitDispatchForTask(t, taskID, 5*time.Second)
	if strings.Contains(dfReset.Prompt, "<active_decisions") || strings.Contains(dfReset.Prompt, "IDLE_PRE_RESET_RULE_MUST_NOT_LEAK") {
		t.Fatalf("fork_new_session reset turn leaked pre-reset <active_decisions>:\n%s", dfReset.Prompt)
	}
	finishAttemptWithReply(t, env, dfReset, "prov_post_2", "Post-reset clean reply.", protocol.AttemptSucceeded)

	preResetForbidden := []string{
		"PRE_RESET_SECRET_GOAL", "PRE_RESET_SECRET_TITLE", "PRE_RESET_DECISION_SHOULD_NOT_LEAK",
		"IDLE_PRE_RESET_RULE_MUST_NOT_LEAK", "PRE_RESET_STATE_CARD_PLAN", "PRE_RESET_STATE_CARD_INV", "PRE_RESET_ASSISTANT_REPLY",
	}

	// 1. Inspect Working View: zero pre-reset leak + real worktree git status.
	wv, err := env.srv.AssembleWorkingView(ctx, hub.WorkingViewRequest{TaskID: taskID, TargetAdapter: protocol.AdapterAgy, Purpose: "inspect"})
	if err != nil {
		t.Fatalf("AssembleWorkingView post-reset: %v", err)
	}
	for _, f := range preResetForbidden {
		if strings.Contains(wv.Rendered, f) {
			t.Fatalf("pre-reset artifact %q leaked into Working View:\n%s", f, wv.Rendered)
		}
	}
	headPrefix := wantSHA
	if len(headPrefix) > 10 {
		headPrefix = headPrefix[:10]
	}
	for _, want := range []string{"POST_RESET_FRESH_FOCUS", "branch=orbit/live-wt", "head=" + headPrefix, "dirty=true", "changed.go"} {
		if !strings.Contains(wv.Rendered, want) {
			t.Fatalf("Working View missing %q:\n%s", want, wv.Rendered)
		}
	}

	// 2. Post-reset same-adapter continuation skips pre-reset rules; genuine post-reset rule syncs cleanly.
	mustDoAPI(t, env, http.MethodPost, "/api/tasks/"+taskID+"/followup", protocol.FollowupTaskRequest{
		Message: "post-reset same adapter turn", Adapter: protocol.AdapterAgy, Mode: protocol.FollowupModeQueue,
	}, http.StatusCreated)
	dfSame := env.waitDispatchForTask(t, taskID, 5*time.Second)
	if strings.Contains(dfSame.Prompt, "IDLE_PRE_RESET_RULE_MUST_NOT_LEAK") || strings.Contains(dfSame.Prompt, "<active_decisions") {
		t.Fatalf("idle pre-reset decision leaked into post-reset same-adapter delta:\n%s", dfSame.Prompt)
	}
	finishAttemptWithReply(t, env, dfSame, "prov_post_2", "Turn 3 done.", protocol.AttemptSucceeded)

	mustDoAPI(t, env, http.MethodPost, "/api/tasks/"+taskID+"/context/decisions", protocol.RecordContextDecisionRequest{
		RuleID: "rule-post-reset", Scope: protocol.ContextDecisionScope{Artifact: "api"},
		Change: protocol.DecisionPreserve, Effect: protocol.ContextDecisionEffect{Summary: "GENUINE_POST_RESET_RULE"},
	}, http.StatusCreated)
	mustDoAPI(t, env, http.MethodPost, "/api/tasks/"+taskID+"/followup", protocol.FollowupTaskRequest{
		Message: "post-reset turn 4", Adapter: protocol.AdapterAgy, Mode: protocol.FollowupModeQueue,
	}, http.StatusCreated)
	dfPostRule := env.waitDispatchForTask(t, taskID, 5*time.Second)
	if !strings.Contains(dfPostRule.Prompt, "GENUINE_POST_RESET_RULE") || strings.Contains(dfPostRule.Prompt, "IDLE_PRE_RESET_RULE_MUST_NOT_LEAK") {
		t.Fatalf("expected ONLY post-reset rule in Turn 4 delta:\n%s", dfPostRule.Prompt)
	}
	finishAttemptWithReply(t, env, dfPostRule, "prov_post_2", "Turn 4 done.", protocol.AttemptSucceeded)

	// 3. Cross-adapter Codex handover post-reset: zero pre-reset leak.
	mustDoAPI(t, env, http.MethodPost, "/api/tasks/"+taskID+"/followup", protocol.FollowupTaskRequest{
		Message: "Continue post-reset on codex", Adapter: protocol.AdapterCodex, Mode: protocol.FollowupModeQueue,
	}, http.StatusCreated)
	dfCodex := env.waitDispatchForTask(t, taskID, 5*time.Second)
	for _, f := range preResetForbidden {
		if strings.Contains(dfCodex.Prompt, f) {
			t.Fatalf("pre-reset artifact %q leaked into cross-adapter handover", f)
		}
	}
	finishAttemptWithReply(t, env, dfCodex, "prov_codex_post", "Post-reset codex done.", protocol.AttemptSucceeded)
}

func TestHebi8FoldSlashAndExplicitResetBoundary(t *testing.T) {
	t.Parallel()
	env := setupLightMultiProjectHub(t)
	env.srv.SetSpineSnapshotHookForTest(func(ctx context.Context, adapter protocol.Adapter, mode string, cwd string) (string, bool, bool) {
		return "", false, false
	})

	raw := mustDoAPI(t, env, http.MethodGet, "/api/hebi8/main", nil, http.StatusOK)
	var hebi8Main protocol.Hebi8MainResponse
	_ = json.Unmarshal(raw, &hebi8Main)
	hebi8ID := hebi8Main.Task.TaskID

	mustDoAPI(t, env, http.MethodPost, "/api/tasks/"+hebi8ID+"/followup", protocol.FollowupTaskRequest{
		Message: "Hebi8 第一轮：锁定重要决策。", Adapter: protocol.AdapterAgy, Mode: protocol.FollowupModeQueue,
	}, http.StatusCreated)
	df1 := env.waitDispatchForTask(t, hebi8ID, 5*time.Second)
	finishAttemptWithReply(t, env, df1, "prov_hs1", "收到。", protocol.AttemptSucceeded)

	mustDoAPI(t, env, http.MethodPost, "/api/hebi8/fold", protocol.Hebi8FoldRequest{Title: "Fold 1"}, http.StatusCreated)

	// Leading /compact right after fold skips <hebi8_fold_opening> and preserves it for the next real turn.
	mustDoAPI(t, env, http.MethodPost, "/api/tasks/"+hebi8ID+"/followup", protocol.FollowupTaskRequest{
		Message: "/compact", Adapter: protocol.AdapterAgy, Mode: protocol.FollowupModeQueue,
	}, http.StatusCreated)
	dfSlash := env.waitDispatchForTask(t, hebi8ID, 5*time.Second)
	if !strings.HasPrefix(strings.TrimSpace(dfSlash.Prompt), "/compact") || strings.Contains(dfSlash.Prompt, "<hebi8_fold_opening") {
		t.Fatalf("fold opening swallowed /compact:\n%s", dfSlash.Prompt)
	}
	finishAttemptWithReply(t, env, dfSlash, "prov_hs1", "Compacted.", protocol.AttemptSucceeded)

	mustDoAPI(t, env, http.MethodPost, "/api/tasks/"+hebi8ID+"/followup", protocol.FollowupTaskRequest{
		Message: "PRE_RESET_HEBI8_SECRET_CONTEXT", Adapter: protocol.AdapterAgy, Mode: protocol.FollowupModeQueue,
	}, http.StatusCreated)
	dfReal := env.waitDispatchForTask(t, hebi8ID, 5*time.Second)
	if extractXMLBlock(dfReal.Prompt, "<hebi8_fold_opening", "</hebi8_fold_opening>") == "" || !strings.Contains(dfReal.Prompt, "锁定重要决策") {
		t.Fatalf("pending fold opening was lost after /compact:\n%s", dfReal.Prompt)
	}
	finishAttemptWithReply(t, env, dfReal, "prov_hs2", "Pre-reset reply.", protocol.AttemptSucceeded)

	// Fold #2 followed immediately by explicit reset (fork_new_session) cuts pending fold opening permanently.
	mustDoAPI(t, env, http.MethodPost, "/api/hebi8/fold", protocol.Hebi8FoldRequest{Title: "Fold before reset"}, http.StatusCreated)
	mustDoAPI(t, env, http.MethodPost, "/api/tasks/"+hebi8ID+"/followup", protocol.FollowupTaskRequest{
		Message: "CLEAN_HEBI8_RESET_TURN", Adapter: protocol.AdapterAgy, Mode: protocol.FollowupModeForkNewSession,
	}, http.StatusCreated)
	dfReset := env.waitDispatchForTask(t, hebi8ID, 5*time.Second)
	if strings.Contains(dfReset.Prompt, "<hebi8_fold_opening") || strings.Contains(dfReset.Prompt, "PRE_RESET_HEBI8_SECRET_CONTEXT") {
		t.Fatalf("explicit reset after fold leaked pending fold opening:\n%s", dfReset.Prompt)
	}
	finishAttemptWithReply(t, env, dfReset, "prov_hs3", "Clean reset ok.", protocol.AttemptSucceeded)

	mustDoAPI(t, env, http.MethodPost, "/api/tasks/"+hebi8ID+"/followup", protocol.FollowupTaskRequest{
		Message: "Second turn after Hebi8 reset", Adapter: protocol.AdapterAgy, Mode: protocol.FollowupModeQueue,
	}, http.StatusCreated)
	dfAfterReset := env.waitDispatchForTask(t, hebi8ID, 5*time.Second)
	if strings.Contains(dfAfterReset.Prompt, "<hebi8_fold_opening") || strings.Contains(dfAfterReset.Prompt, "PRE_RESET_HEBI8_SECRET_CONTEXT") {
		t.Fatalf("cleared pending fold opening revived after explicit reset:\n%s", dfAfterReset.Prompt)
	}
	finishAttemptWithReply(t, env, dfAfterReset, "prov_hs3", "Still clean.", protocol.AttemptSucceeded)
}

func TestFallbackFreshPromptBudgetIncludesHebi8InboxPrefix(t *testing.T) {
	t.Parallel()
	env := setupLightMultiProjectHub(t)
	heavySpine := "<spine_context profile=\"orbit\" mode=\"interactive\">\n" +
		strings.Repeat("[note] Persistent context entry for budget stress test with detailed rationale.\n", 115) +
		"</spine_context>"
	env.srv.SetSpineSnapshotHookForTest(func(ctx context.Context, adapter protocol.Adapter, mode string, cwd string) (string, bool, bool) {
		return heavySpine, false, true
	})

	raw := mustDoAPI(t, env, http.MethodGet, "/api/hebi8/main", nil, http.StatusOK)
	var hebi8Main protocol.Hebi8MainResponse
	_ = json.Unmarshal(raw, &hebi8Main)
	hebi8ID := hebi8Main.Task.TaskID

	turn1Msg := "建立 Hebi8 可恢复会话并锁定核心交付边界：\n" +
		strings.Repeat("必须保持零 CGO 纯 Go 构建、不要破坏公共 REST API 契约、并保留完整审计轨迹。", 55)
	mustDoAPI(t, env, http.MethodPost, "/api/tasks/"+hebi8ID+"/followup", protocol.FollowupTaskRequest{
		Message: turn1Msg, Adapter: protocol.AdapterCodex, Mode: protocol.FollowupModeQueue,
	}, http.StatusCreated)
	dfH1 := env.waitDispatchForTask(t, hebi8ID, 5*time.Second)
	finishAttemptWithReply(t, env, dfH1, "prov_hebi8_resumable", "已建立并记录全部边界。"+strings.Repeat("详细验收摘要与交付要点记录。", 30), protocol.AttemptSucceeded)

	for i := 0; i < 10; i++ {
		mustDoAPI(t, env, http.MethodPost, "/api/tasks/"+hebi8ID+"/context/decisions", protocol.RecordContextDecisionRequest{
			RuleID: fmt.Sprintf("hebi8.rule.%02d", i+1), Change: protocol.DecisionPreserve,
			Scope: protocol.ContextDecisionScope{Task: hebi8ID, Artifact: fmt.Sprintf("module_%02d", i+1)},
			Effect: protocol.ContextDecisionEffect{
				Summary:     fmt.Sprintf("Strict invariant #%02d: %s", i+1, strings.Repeat("never regress continuity boundary ", 4)),
				Requirement: fmt.Sprintf("Enforce invariant #%02d across every fresh instance", i+1),
			},
			Authority: protocol.AuthorityConfirmedHuman,
		}, http.StatusCreated)
	}
	seedUnreadParticipatedTasks(t, env.st, "fb", 12)

	unconstrainedWV, err := env.srv.AssembleWorkingView(context.Background(), hub.WorkingViewRequest{
		TaskID: hebi8ID, TargetAdapter: protocol.AdapterCodex, Purpose: "session_fallback", MaxTotalUnits: hub.WorkingViewMaxTotalUnits,
	})
	if err != nil || unconstrainedWV.TotalUnits < 3400 {
		t.Fatalf("expected heavy unconstrained Working View >= 3400 units, got %d err=%v", unconstrainedWV.TotalUnits, err)
	}

	userMsg := "second"
	mustDoAPI(t, env, http.MethodPost, "/api/tasks/"+hebi8ID+"/followup", protocol.FollowupTaskRequest{
		Message: userMsg, Adapter: protocol.AdapterCodex, Mode: protocol.FollowupModeQueue,
	}, http.StatusCreated)
	dfH2 := env.waitDispatchForTask(t, hebi8ID, 5*time.Second)

	inboxStart := strings.Index(dfH2.Prompt, "<hebi8_participated_inbox")
	if inboxStart < 0 {
		t.Fatalf("expected <hebi8_participated_inbox> in synchronous idle turn 2 prompt")
	}
	promptTP := extractXMLBlock(dfH2.Prompt, `<turn_presence mode="hebi8_human">`, "</turn_presence>")
	if promptTP == "" || !strings.HasSuffix(dfH2.Prompt, "\n\n"+promptTP) {
		t.Fatalf("expected trailing <turn_presence mode=\"hebi8_human\"> in turn 2 prompt:\n%s", dfH2.Prompt)
	}
	promptWithoutTP := strings.TrimSuffix(dfH2.Prompt, "\n\n"+promptTP)
	if !strings.HasSuffix(promptWithoutTP, userMsg) {
		t.Fatalf("expected userMsg right before trailing <turn_presence> in turn 2 prompt")
	}
	inboxPrefixUnits := hub.EstimateContextUnits(strings.TrimSuffix(promptWithoutTP[inboxStart:], userMsg))
	if inboxPrefixUnits < 1000 || unconstrainedWV.TotalUnits+inboxPrefixUnits <= hub.WorkingViewMaxTotalUnits {
		t.Fatalf("test sanity failed: unconstrainedWV=%d inboxPrefix=%d", unconstrainedWV.TotalUnits, inboxPrefixUnits)
	}
	fbTP := extractXMLBlock(dfH2.FallbackFreshPrompt, `<turn_presence mode="hebi8_human">`, "</turn_presence>")
	if extractXMLBlock(dfH2.FallbackFreshPrompt, "<session_recovery_opening", "</session_recovery_opening>") == "" ||
		fbTP == "" || !strings.HasSuffix(dfH2.FallbackFreshPrompt, "\n\n"+fbTP) {
		t.Fatalf("expected balanced FallbackFreshPrompt with trailing <turn_presence>:\n%s", dfH2.FallbackFreshPrompt)
	}
	fbWithoutTP := strings.TrimSuffix(dfH2.FallbackFreshPrompt, "\n\n"+fbTP)
	if !strings.HasSuffix(fbWithoutTP, userMsg) {
		t.Fatalf("expected FallbackFreshPrompt user message immediately before trailing <turn_presence>")
	}
	fbUnits := hub.EstimateContextUnits(strings.TrimSuffix(fbWithoutTP, userMsg) + "\n\n" + fbTP)
	if fbUnits > hub.WorkingViewMaxTotalUnits {
		t.Fatalf("FallbackFreshPrompt envelope (with inbox prefix + trailing turn_presence) exceeded %d units: got %d", hub.WorkingViewMaxTotalUnits, fbUnits)
	}
	if extractXMLBlock(dfH2.FallbackFreshPrompt, "<hebi8_participated_inbox", "</hebi8_participated_inbox>") == "" {
		t.Fatalf("FallbackFreshPrompt missing balanced <hebi8_participated_inbox>")
	}
	if strings.Contains(dfH2.FallbackFreshPrompt, "<spine_context") && extractXMLBlock(dfH2.FallbackFreshPrompt, "<spine_context", "</spine_context>") == "" {
		t.Fatalf("FallbackFreshPrompt sliced <spine_context> mid-XML")
	}
	finishAttemptWithReply(t, env, dfH2, "prov_hebi8_resumable", "继续处理中。", protocol.AttemptSucceeded)

	// Synchronous idle /compact skips FallbackFreshPrompt and <active_decisions>.
	mustDoAPI(t, env, http.MethodPost, "/api/tasks/"+hebi8ID+"/followup", protocol.FollowupTaskRequest{
		Message: "/compact", Adapter: protocol.AdapterCodex, Mode: protocol.FollowupModeQueue,
	}, http.StatusCreated)
	dfSlash := env.waitDispatchForTask(t, hebi8ID, 5*time.Second)
	if dfSlash.FallbackFreshPrompt != "" || strings.Contains(dfSlash.Prompt, "<active_decisions") {
		t.Fatalf("expected empty FallbackFreshPrompt and no <active_decisions> on /compact")
	}
}

func TestHasNativeSpineHookInHome(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		adapter protocol.Adapter
		files   map[string]string
		want    bool
	}{
		{
			name:    "agy_empty_home",
			adapter: protocol.AdapterAgy,
			want:    false,
		},
		{
			name:    "agy_config_json_plugin_enabled_true",
			adapter: protocol.AdapterAgy,
			files: map[string]string{
				".gemini/config/config.json": `{"plugins":{"hebi8-spine":{"enabled":true}}}`,
			},
			want: true,
		},
		{
			name:    "agy_config_json_plugin_disabled_overrides_hooks_json",
			adapter: protocol.AdapterAgy,
			files: map[string]string{
				".gemini/config/config.json":                      `{"plugins":{"hebi8-spine":{"enabled":false}}}`,
				".gemini/config/plugins/hebi8-spine/hooks.json":   `{"hebi8-spine-hooks":{"SessionStart":[{"type":"command","command":"h8s hook antigravity"}]}}`,
				".gemini/settings.json":                           `{"hooks":{"SessionStart":"h8s hook antigravity"}}`,
			},
			want: false,
		},
		{
			name:    "agy_plugin_hooks_json_without_explicit_disable",
			adapter: protocol.AdapterAgy,
			files: map[string]string{
				".gemini/config/config.json":                    `{"plugins":{"hebi8-spine":{}}}`,
				".gemini/config/plugins/hebi8-spine/hooks.json": `{"hebi8-spine-hooks":{"SessionStart":[{"type":"command","command":"h8s hook antigravity"}]}}`,
			},
			want: true,
		},
		{
			name:    "agy_config_json_permission_grant_only_not_plugin",
			adapter: protocol.AdapterAgy,
			files: map[string]string{
				".gemini/config/config.json": `{"plugins":{"other":{"enabled":true}},"userSettings":{"globalPermissionGrants":{"allow":["mcp(hebi8-spine/h8s_recall)"]}}}`,
			},
			want: false,
		},
		{
			name:    "agy_legacy_settings_json",
			adapter: protocol.AdapterAgy,
			files: map[string]string{
				".gemini/settings.json": `{"hooks":{"SessionStart":[{"command":"h8s hook antigravity"}]}}`,
			},
			want: true,
		},
		{
			name:    "agy_legacy_settings_json_explicit_disabled",
			adapter: protocol.AdapterAgy,
			files: map[string]string{
				".gemini/settings.json": `{"plugins":{"hebi8-spine":{"enabled":false}}}`,
			},
			want: false,
		},
		{
			name:    "claude_settings_json",
			adapter: protocol.AdapterClaude,
			files: map[string]string{
				".claude/settings.json": `{"hooks":{"SessionStart":[{"command":"h8s hook claude"}]}}`,
			},
			want: true,
		},
		{
			name:    "codex_hooks_json",
			adapter: protocol.AdapterCodex,
			files: map[string]string{
				".codex/hooks.json": `{"SessionStart":[{"command":"h8s hook codex"}]}`,
			},
			want: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			home := t.TempDir()
			for rel, content := range tc.files {
				full := filepath.Join(home, rel)
				if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if got := hub.HasNativeSpineHookInHome(tc.adapter, home); got != tc.want {
				t.Fatalf("HasNativeSpineHookInHome(%s) = %v, want %v", tc.adapter, got, tc.want)
			}
		})
	}
}

func TestHistoricalRolloverDBCompatibility(t *testing.T) {
	t.Parallel()
	env := setupLightMultiProjectHub(t)
	ctx := context.Background()

	// 1. Create a normal task and complete Turn 1.
	code, raw := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title:   "Historical Rollover Task",
		Goal:    "Initial historical turn",
		Adapter: protocol.AdapterAgy,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create task = %d: %s", code, string(raw))
	}
	var created protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &created)
	taskID := created.Task.TaskID
	df1 := env.waitDispatchForTask(t, taskID, 5*time.Second)

	now := time.Now().UnixMilli()
	if _, err := env.st.IngestOutboxBatch(ctx, "hub-node", "inst_light", protocol.AttemptOutboxBatchFrame{
		AttemptID:  df1.AttemptID,
		LeaseToken: df1.LeaseToken,
		Items: []protocol.OutboxItem{
			{OutboxSeq: 1, EventID: "evt_hist_run1", FrameType: protocol.OutboxFrameState, Payload: map[string]any{"state": string(protocol.AttemptRunning), "providerSessionId": "prov_hist_1"}, TS: now},
			{OutboxSeq: 2, EventID: "evt_hist_usage1", FrameType: protocol.OutboxFrameEvents, Payload: map[string]any{
				"kind": string(protocol.EventACPUsage), "visibility": string(protocol.VisibilityRawACP),
				"actorKind": string(protocol.ActorAgent), "actorId": "agy",
				"payload": map[string]any{"used": 42000, "size": 1000000},
			}, TS: now + 1},
			{OutboxSeq: 3, EventID: "evt_hist_fin1", FrameType: protocol.OutboxFrameState, Payload: map[string]any{
				"state": string(protocol.AttemptSucceeded), "stopReason": "end_turn", "promptObserved": true,
				"tokenUsage": map[string]any{"input": 1000, "output": 200},
			}, TS: now + 2},
		},
	}); err != nil {
		t.Fatalf("finish turn 1: %v", err)
	}
	waitAttemptTerminalLocal(t, env.st, df1.AttemptID)

	// 2. Seed historical rollover DB rows: stale task_rollover_state with populated pending_switch_json
	//    + historical rollover_seal & rollover_renew attempts (with token_usage_json) + session.rollover events.
	mustExecSQL(t, env.st, `
		INSERT INTO task_rollover_state (
			task_id, generation, active_node_id, active_run_id, active_phase,
			pending_switch_json, cancel_intent_kind, updated_at
		) VALUES (?, 2, 'n_0002', 'rov_stale_1', 'sealing', '{"runId":"rov_stale_1","targetGeneration":3}', 'steer', ?)
	`, taskID, now+10)
	mustExecSQL(t, env.st, `
		INSERT INTO attempts (
			attempt_id, task_id, project_id, attempt_no, machine_id, adapter,
			trigger_kind, state, lease_token, lease_expires_at, started_at, finished_at,
			wb_session_id, token_usage_json, session_reset_reason
		) VALUES
			('att_hist_seal', ?, 'demo-app', 2, 'hub-node', 'agy', 'rollover_seal', 'succeeded', 'tok_s', ?, ?, ?, ?, '{"input":500,"output":100}', ''),
			('att_hist_renew', ?, 'demo-app', 3, 'hub-node', 'agy', 'rollover_renew', 'succeeded', 'tok_r', ?, ?, ?, ?, '{"input":700,"output":150}', 'rollover')
	`, taskID, now+1000, now+11, now+12, df1.WBSessionID, taskID, now+1000, now+13, now+14, df1.WBSessionID)
	mustExecSQL(t, env.st, `
		INSERT INTO events (
			event_id, stream_id, project_id, task_id, actor_kind, actor_id, kind, visibility, payload_json, created_at
		) VALUES
			('evt_hist_ro_seal', ?, 'demo-app', ?, 'system', 'rollover', 'session.rollover', 'timeline', '{"runId":"rov_1","status":"sealing","generation":2,"nodeId":"n_0002"}', ?),
			('evt_hist_ro_done', ?, 'demo-app', ?, 'system', 'rollover', 'session.rollover', 'timeline', '{"runId":"rov_1","status":"done","generation":2,"nodeId":"n_0002","title":"Gen 2"}', ?)
	`, "task:"+taskID, taskID, now+15, "task:"+taskID, taskID, now+16)

	// 3. Timeline loads cleanly, hides internal rollover attempts, sums tokens across ALL attempts (1200+600+850=2650),
	//    and exposes live ContextUsage cleanly.
	code, raw = env.doAPI(t, http.MethodGet, "/api/tasks/"+taskID+"/timeline", nil, nil)
	if code != http.StatusOK {
		t.Fatalf("GET timeline = %d: %s", code, string(raw))
	}
	var tl protocol.TaskTimelineResponse
	if err := json.Unmarshal(raw, &tl); err != nil {
		t.Fatalf("decode timeline: %v", err)
	}
	if len(tl.Attempts) != 1 || tl.Attempts[0].AttemptID != df1.AttemptID {
		t.Fatalf("expected only 1 visible attempt (hiding rollover_seal/rollover_renew), got %+v", tl.Attempts)
	}
	if tl.TokenUsage == nil || tl.TokenUsage.Self == nil || tl.TokenUsage.Self.Input != 2200 || tl.TokenUsage.Self.Output != 450 {
		t.Fatalf("expected TokenUsage.Self=(2200, 450) including hidden historical rollover attempts, got %+v", tl.TokenUsage)
	}
	if tl.ContextUsage == nil || tl.ContextUsage.Used != 42000 || tl.ContextUsage.Size != 1000000 {
		t.Fatalf("expected live ContextUsage 42000/1000000, got %+v", tl.ContextUsage)
	}

	// 3b. Seed 510 newer timeline events past the 500-event primary page cap: completed historical
	//     session.rollover (status=done) MUST remain retained while intermediate sealing stays excluded.
	for i := 0; i < 510; i++ {
		mustExecSQL(t, env.st, `
			INSERT INTO events (
				event_id, stream_id, project_id, task_id, actor_kind, actor_id, kind, visibility, payload_json, created_at
			) VALUES (?, ?, 'demo-app', ?, 'system', 'hub', 'task.updated', 'timeline', '{}', ?)
		`, fmt.Sprintf("evt_hist_pad_%03d", i), "task:"+taskID, taskID, now+100+int64(i))
	}
	code, raw = env.doAPI(t, http.MethodGet, "/api/tasks/"+taskID+"/timeline", nil, nil)
	if code != http.StatusOK {
		t.Fatalf("GET timeline past 500 events = %d: %s", code, string(raw))
	}
	var tlPaged protocol.TaskTimelineResponse
	if err := json.Unmarshal(raw, &tlPaged); err != nil {
		t.Fatalf("decode paged timeline: %v", err)
	}
	foundDone, foundSeal := false, false
	for i, ev := range tlPaged.Events {
		if i > 0 && ev.Seq < tlPaged.Events[i-1].Seq {
			t.Fatalf("expected ascending timeline events, got seq %d after %d", ev.Seq, tlPaged.Events[i-1].Seq)
		}
		if ev.EventID == "evt_hist_ro_done" {
			foundDone = true
		}
		if ev.EventID == "evt_hist_ro_seal" {
			foundSeal = true
		}
	}
	if !foundDone {
		t.Fatalf("expected historical completed session.rollover event evt_hist_ro_done to survive >500-event pagination")
	}
	if foundSeal {
		t.Fatalf("expected intermediate sealing event evt_hist_ro_seal to remain excluded past 500-event pagination")
	}

	// 4. Normal followup ignores stale pending_switch_json / active_run_id and dispatches directly as TriggerFollowup!
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+taskID+"/followup", protocol.FollowupTaskRequest{
		Message: "Continue directly without rollover interception",
		Adapter: protocol.AdapterAgy,
		Mode:    protocol.FollowupModeQueue,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("followup on historical rollover task = %d: %s", code, string(raw))
	}
	df2 := env.waitDispatchForTask(t, taskID, 5*time.Second)
	if df2.TriggerKind != protocol.TriggerFollowup {
		t.Fatalf("expected direct TriggerFollowup (no rollover :renew interception), got %s", df2.TriggerKind)
	}
	if !strings.Contains(df2.Prompt, "Continue directly without rollover interception") {
		t.Fatalf("unexpected followup prompt: %s", df2.Prompt)
	}
}

func TestSplitContextInputPartsTrailingTurnPresence(t *testing.T) {
	t.Parallel()
	const sampleTP = `<turn_presence mode="human_present">Human is active. Sync via bus_say(to="user", body=...).</turn_presence>`

	cases := []struct {
		name       string
		provenance protocol.InputProvenanceKind
		raw        string
		wantHuman  []string
		wantTP     bool
	}{
		{
			name:       "leading delta plus human plus trailing turn_presence",
			provenance: protocol.InputProvenanceHumanDirect,
			raw:        "<network_delta>\nnode hub-node online\n</network_delta>\n\n保留纯 Go 零 CGO 约束，不要引入新状态机。\n\n" + sampleTP,
			wantHuman:  []string{"保留纯 Go 零 CGO 约束，不要引入新状态机。"},
			wantTP:     true,
		},
		{
			name:       "human prose mentioning bare turn_presence tag followed by real trailing directive",
			provenance: protocol.InputProvenanceHumanDirect,
			raw:        "Explain how <turn_presence> works in Orbit prompts.\n\n" + sampleTP,
			wantHuman:  []string{"Explain how <turn_presence> works in Orbit prompts."},
			wantTP:     true,
		},
		{
			name:       "human prose starting with bare turn_presence tag followed by real trailing directive",
			provenance: protocol.InputProvenanceHumanDirect,
			raw:        "<turn_presence> 是什么？\n\n" + sampleTP,
			wantHuman:  []string{"<turn_presence> 是什么？"},
			wantTP:     true,
		},
		{
			name:       "human prose mentioning open and close tags followed by real trailing directive",
			provenance: protocol.InputProvenanceHumanDirect,
			raw:        "Explain <turn_presence> and </turn_presence> tags.\n\n" + sampleTP,
			wantHuman:  []string{"Explain <turn_presence> and </turn_presence> tags."},
			wantTP:     true,
		},
		{
			name:       "structured human annotation batch strips trailing turn_presence from last item",
			provenance: protocol.InputProvenanceHumanAnnotation,
			raw: "请逐条处理以下审阅批注：\n补充说明: 优先修复边界情况\n\n" +
				"1. [diff: web/src/App.tsx:10-20]\n   批注: 保留桌面端 review 入口，不要删除快捷键\n\n" +
				sampleTP,
			wantHuman: []string{"优先修复边界情况", "保留桌面端 review 入口，不要删除快捷键"},
			wantTP:    true,
		},
		{
			name:       "legacy leading turn_presence directive remains untrusted system_delta",
			provenance: protocol.InputProvenanceHumanDirect,
			raw:        sampleTP + "\n\n继续核对边界条件。",
			wantHuman:  []string{"继续核对边界条件。"},
			wantTP:     true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			parts, hasHuman := store.SplitContextInputParts("inp_tp", tc.raw, tc.provenance, protocol.ActorHuman)
			if !hasHuman {
				t.Fatalf("expected hasHuman=true, got false (parts=%+v)", parts)
			}
			var gotHuman []string
			foundTP := false
			for _, pt := range parts {
				if tc.raw[pt.StartByte:pt.EndByte] != pt.Text {
					t.Fatalf("part %s byte slice mismatch: %q != %q", pt.PartID, tc.raw[pt.StartByte:pt.EndByte], pt.Text)
				}
				if pt.SHA256 != sha256HexStr(pt.Text) {
					t.Fatalf("part %s sha256 mismatch", pt.PartID)
				}
				if pt.Text == sampleTP {
					foundTP = true
					if pt.Trusted || pt.Kind != protocol.InputPartSystemDelta {
						t.Fatalf("turn_presence must be untrusted system_delta, got %+v", pt)
					}
				}
				if pt.Kind == protocol.InputPartHuman {
					if !pt.Trusted {
						t.Fatalf("human part must be trusted: %+v", pt)
					}
					if strings.Contains(pt.Text, sampleTP) {
						t.Fatalf("trailing turn_presence leaked into trusted human part: %+v", pt)
					}
					gotHuman = append(gotHuman, pt.Text)
				}
			}
			if foundTP != tc.wantTP {
				t.Fatalf("foundTP=%v, want %v (parts=%+v)", foundTP, tc.wantTP, parts)
			}
			if len(gotHuman) != len(tc.wantHuman) {
				t.Fatalf("human parts mismatch: got %q want %q (all parts=%+v)", gotHuman, tc.wantHuman, parts)
			}
			for i := range tc.wantHuman {
				if gotHuman[i] != tc.wantHuman[i] {
					t.Fatalf("human[%d] = %q, want %q", i, gotHuman[i], tc.wantHuman[i])
				}
			}
		})
	}
}
