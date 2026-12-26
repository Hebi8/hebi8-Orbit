package hub_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/hub"
	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

func TestBuildHebi8FoldOpening_DeterminismAndBudget(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 11, 26, 10, 30, 0, 0, time.UTC)

	nodes := []protocol.Hebi8LineNode{
		{
			V:          1,
			ID:         "seg_00000001",
			Kind:       protocol.Hebi8NodeSegment,
			Seq:        1,
			CoversFrom: "2026-11-20T09:00:00Z",
			CoversTo:   "2026-11-20T10:00:00Z",
			Level:      0,
			Title:      "早期架构定稿",
			Tags:       []string{"arch"},
			Pinned:     true,
			AttemptRange: &protocol.Hebi8AttemptRange{
				StartAttemptID: "att_1", EndAttemptID: "att_2", StartAttemptNo: 1, EndAttemptNo: 2, TurnCount: 2,
			},
		},
		{
			V:          1,
			ID:         "fld_aaaa1111",
			Kind:       protocol.Hebi8NodeFold,
			Seq:        6,
			CoversFrom: "2026-11-21T09:00:00Z",
			CoversTo:   "2026-11-23T18:00:00Z",
			Covers:     []string{"seg_00000002", "seg_00000003", "seg_00000004", "seg_00000005", "seg_00000006"},
			Level:      1,
			Title:      "多机配对与路由重构阶段",
			Tags:       []string{"pairing", "route"},
		},
		{
			V:          1,
			ID:         "seg_00000007",
			Kind:       protocol.Hebi8NodeSegment,
			Seq:        7,
			CoversFrom: "2026-11-24T11:00:00Z",
			CoversTo:   "2026-11-24T12:15:00Z",
			Level:      0,
			Title:      "梳理桌面端菜单快捷键",
			Tags:       []string{"desktop"},
			AttemptRange: &protocol.Hebi8AttemptRange{
				StartAttemptID: "att_10", EndAttemptID: "att_12", StartAttemptNo: 10, EndAttemptNo: 12, TurnCount: 3,
			},
		},
		{
			V:          1,
			ID:         "seg_00000008",
			Kind:       protocol.Hebi8NodeSegment,
			Seq:        8,
			CoversFrom: "2026-11-25T14:00:00Z",
			CoversTo:   "2026-11-25T15:30:00Z",
			Level:      0,
			Title:      "ACP 真实会话验证",
			Tags:       []string{"acp", "test"},
			AttemptRange: &protocol.Hebi8AttemptRange{
				StartAttemptID: "att_13", EndAttemptID: "att_15", StartAttemptNo: 13, EndAttemptNo: 15, TurnCount: 3,
			},
		},
		{
			V:          1,
			ID:         "seg_00000009",
			Kind:       protocol.Hebi8NodeSegment,
			Seq:        9,
			CoversFrom: "2026-11-26T08:00:00Z",
			CoversTo:   "2026-11-26T09:45:00Z",
			Level:      0,
			Title:      "确认 Fold-Rollover 规格",
			Tags:       []string{"hebi8", "fold"},
			AttemptRange: &protocol.Hebi8AttemptRange{
				StartAttemptID: "att_16", EndAttemptID: "att_19", StartAttemptNo: 16, EndAttemptNo: 19, TurnCount: 4,
			},
		},
	}

	summaries := map[string]string{
		"seg_00000001": "我记录了最终确定的对等设备签名账本原则。这是不可动摇的长期基线。",
		"fld_aaaa1111": "我在这一阶段完成了配对码校验与目录同步逻辑收口。所有集成测试全部通过。",
		"seg_00000007": "这部分是较早的未折叠分段，不应全量展开正文，只保留一行索引即可。",
		"seg_00000008": "我核对了真实 ACP 会话流式输出与思考步骤渲染。确认默认权限模式为 auto。",
		"seg_00000009": "我与你敲定了 Hebi8 单一主对话与 Fold-Rollover 开场方案。接下来进入测试验收。",
	}

	in := hub.Hebi8FoldOpeningInput{
		WorkspaceName:     "Home LAN",
		Now:               now,
		Nodes:             nodes,
		Summaries:         summaries,
		Pins:              []string{"seg_00000001"},
		WorkspaceSnapshot: "<orbit_workspace>\nWorkspace: Home LAN\nProjects:\n- Demo App (id=demo-app, active=1)\n</orbit_workspace>",
		RecentUserPrompts: []string{
			"第一条最近原话：先看下 ACP 会话复用问题。",
			"第二条最近原话：确认一下 pins 上限是不是 8 个。",
			"第三条最近原话：换代后绝对不能复用旧的 ACP sessionId。",
			"第四条最近原话：现在帮我做一次折叠换代并继续讨论下一步。",
		},
		TailTurns: []protocol.Hebi8RawTurn{
			{
				AttemptID:      "att_18",
				AttemptNo:      18,
				UserPrompt:     "第三条最近原话：换代后绝对不能复用旧的 ACP sessionId。",
				AssistantReply: "明白，我会在折叠时锁定旧 agent_sessions，确保下一轮走 NewSession。",
			},
			{
				AttemptID:      "att_19",
				AttemptNo:      19,
				UserPrompt:     "第四条最近原话：现在帮我做一次折叠换代并继续讨论下一步。",
				AssistantReply: "好的，折叠完成后我会用最新开场无缝接上当前语境。",
			},
		},
		MaxRunes: hub.DefaultHebi8OpeningMaxRunes,
	}

	out1 := hub.BuildHebi8FoldOpening(in)
	out2 := hub.BuildHebi8FoldOpening(in)
	if out1 != out2 {
		t.Fatalf("expected deterministic output on repeated calls")
	}

	// Verify semantic payloads, anchors, workspace snapshot, tail turns, and retrieval pointers.
	for _, want := range []string{
		"seg_00000001",
		"对等设备签名账本原则",
		"fld_aaaa1111",
		"配对码校验与目录同步逻辑收口",
		"seg_00000007",
		"梳理桌面端菜单快捷键",
		"我核对了真实 ACP 会话流式输出与思考步骤渲染",
		"我与你敲定了 Hebi8 单一主对话与 Fold-Rollover 开场方案",
		"Demo App (id=demo-app, active=1)",
		"第一条最近原话：先看下 ACP 会话复用问题。",
		"第四条最近原话：现在帮我做一次折叠换代并继续讨论下一步。",
		"好的，折叠完成后我会用最新开场无缝接上当前语境。",
		"2026-11-26T10:30:00Z",
		"h8o hebi8 expand <nodeId>",
		"h8o hebi8 pin <nodeId>",
	} {
		if !strings.Contains(out1, want) {
			t.Fatalf("expected opening to contain %q, got:\n%s", want, out1)
		}
	}
	// Earlier unfolded segment (seg_00000007) stays index-only, NOT full body.
	if strings.Contains(out1, "这部分是较早的未折叠分段，不应全量展开正文") {
		t.Fatalf("expected earlier unfolded segment body to stay index-only, got:\n%s", out1)
	}

	// Strict budget truncation NEVER exceeds MaxRunes and NEVER cuts mid-sentence.
	longSentence := "这是一句完整的中文验收测试句子，用于确认预算截断只在完整句末断开。"
	longBody := strings.Repeat(longSentence, 120)
	inTight := in
	inTight.Summaries = map[string]string{
		"seg_00000001": longBody,
		"fld_aaaa1111": longBody,
		"seg_00000008": longBody,
		"seg_00000009": longBody,
	}
	inTight.TailTurns = []protocol.Hebi8RawTurn{
		{AttemptID: "att_19", AttemptNo: 19, UserPrompt: longBody, AssistantReply: longBody},
	}
	inTight.MaxRunes = 3200
	tightOut := hub.BuildHebi8FoldOpening(inTight)
	if len([]rune(tightOut)) > 3200 {
		t.Fatalf("expected tight opening <= 3200 runes, got %d", len([]rune(tightOut)))
	}
	if !strings.Contains(tightOut, "h8o hebi8 expand <nodeId>") {
		t.Fatalf("tight opening must preserve expand retrieval guidance")
	}
	for _, line := range strings.Split(tightOut, "\n") {
		if strings.Contains(line, "这是一句完整的中文验收测试句子") {
			trimmed := strings.TrimSpace(line)
			if !strings.HasSuffix(trimmed, "。") {
				t.Fatalf("expected sentence-boundary truncation ending in '。', got mid-sentence line: %q", trimmed)
			}
		}
	}
}

func TestHebi8FoldRollover_EndToEndFreshSessionAutoFoldPinsAndExpand(t *testing.T) {
	t.Parallel()
	env := setupLightHubEnv(t)
	ctx := context.Background()

	// 1. GET /api/hebi8/main initializes the single workspace Hebi8 main task idempotently.
	code, raw := env.doAPI(t, http.MethodGet, "/api/hebi8/main", nil, nil)
	if code != http.StatusOK {
		t.Fatalf("GET /api/hebi8/main = %d: %s", code, string(raw))
	}
	var main1, main2 protocol.Hebi8MainResponse
	_ = json.Unmarshal(raw, &main1)
	if main1.Task.TaskID == "" || main1.Task.ProjectID != protocol.PAProjectID {
		t.Fatalf("expected _pa main task, got %+v", main1.Task)
	}
	code, raw = env.doAPI(t, http.MethodGet, "/api/hebi8/main", nil, nil)
	_ = json.Unmarshal(raw, &main2)
	if code != http.StatusOK || main2.Task.TaskID != main1.Task.TaskID {
		t.Fatalf("expected stable single main taskId %s, got %s (%d)", main1.Task.TaskID, main2.Task.TaskID, code)
	}
	mainTaskID := main1.Task.TaskID

	sendAndComplete := func(prompt, provSID, reply string) protocol.AttemptDispatchFrame {
		t.Helper()
		c, b := env.doAPI(t, http.MethodPost, "/api/tasks/"+mainTaskID+"/followup", protocol.FollowupTaskRequest{
			Message: prompt,
			Mode:    protocol.FollowupModeQueue,
			Adapter: protocol.AdapterAgy,
		}, nil)
		if c != http.StatusCreated {
			t.Fatalf("followup %q = %d: %s", prompt, c, string(b))
		}
		frame := env.waitDispatchForTask(t, mainTaskID, 5*time.Second)
		now := time.Now().UnixMilli()
		if _, err := env.st.IngestOutboxBatch(ctx, "hub-node", "run_bus_1", protocol.AttemptOutboxBatchFrame{
			Type:       protocol.RunnerMsgOutboxBatch,
			AttemptID:  frame.AttemptID,
			LeaseToken: frame.LeaseToken,
			Items: []protocol.OutboxItem{
				{
					OutboxSeq: 1, EventID: "ev_start_" + frame.AttemptID, FrameType: protocol.OutboxFrameState, TS: now,
					Payload: map[string]any{"state": string(protocol.AttemptRunning), "providerSessionId": provSID, "sessionCwd": frame.WorktreePath},
				},
				{
					OutboxSeq: 2, EventID: "ev_thought_" + frame.AttemptID, FrameType: protocol.OutboxFrameEvents, TS: now + 1,
					Payload: map[string]any{
						"kind": string(protocol.EventACPThoughtBatch), "visibility": string(protocol.VisibilityRawACP),
						"actorKind": string(protocol.ActorAgent), "actorId": "agy",
						"payload": map[string]any{"text": "INTERNAL_THOUGHT_NOISE_SHOULD_NOT_LEAK"},
					},
				},
				{
					OutboxSeq: 3, EventID: "ev_msg_" + frame.AttemptID, FrameType: protocol.OutboxFrameEvents, TS: now + 2,
					Payload: map[string]any{
						"kind": string(protocol.EventACPMessageBatch), "visibility": string(protocol.VisibilityRawACP),
						"actorKind": string(protocol.ActorAgent), "actorId": "agy",
						"payload": map[string]any{"text": reply},
					},
				},
				{
					OutboxSeq: 4, EventID: "ev_done_" + frame.AttemptID, FrameType: protocol.OutboxFrameState, TS: now + 3,
					Payload: map[string]any{"state": string(protocol.AttemptSucceeded), "completionSource": string(protocol.CompletionPromptEndTurn)},
				},
			},
		}); err != nil {
			t.Fatalf("ingest outbox for %s: %v", frame.AttemptID, err)
		}
		return frame
	}

	// 2. Run 2 turns on the same underlying ACP session ("acp_sid_gen1").
	f1 := sendAndComplete("第一轮：请记录方案 A 为最终路线。", "acp_sid_gen1", "好的，已记录方案 A 为最终路线。")
	f2 := sendAndComplete("第二轮：补充说明一下数据库用 SQLite WAL。", "acp_sid_gen1", "已确认数据库采用 SQLite WAL 模式。")
	if f2.ProviderSessionID != "acp_sid_gen1" || f2.WBSessionID != f1.WBSessionID {
		t.Fatalf("expected turn 2 to reuse acp_sid_gen1 / %s, got prov=%q wb=%q", f1.WBSessionID, f2.ProviderSessionID, f2.WBSessionID)
	}

	// 3. Fold -> seals seg #1, locks old session, emits hebi8.folded.
	code, raw = env.doAPI(t, http.MethodPost, "/api/hebi8/fold", protocol.Hebi8FoldRequest{}, nil)
	if code != http.StatusCreated {
		t.Fatalf("POST /api/hebi8/fold = %d: %s", code, string(raw))
	}
	var fold1 protocol.Hebi8FoldResponse
	_ = json.Unmarshal(raw, &fold1)
	if !strings.HasPrefix(fold1.Segment.ID, "seg_") || fold1.Segment.Level != 0 || fold1.Segment.AttemptRange == nil || fold1.Segment.AttemptRange.TurnCount != 2 {
		t.Fatalf("unexpected segment node: %+v", fold1.Segment)
	}

	segJSONPath := filepath.Join(env.dataDir, "hebi8-line", "nodes", fold1.Segment.ID+".json")
	segMDPath := filepath.Join(env.dataDir, "hebi8-line", "nodes", fold1.Segment.ID+".md")
	origJSON, err := os.ReadFile(segJSONPath)
	if err != nil {
		t.Fatalf("expected immutable segment json at %s: %v", segJSONPath, err)
	}
	if _, err := os.ReadFile(segMDPath); err != nil {
		t.Fatalf("expected immutable segment md at %s: %v", segMDPath, err)
	}

	_, tlRaw := env.doAPI(t, http.MethodGet, "/api/tasks/"+mainTaskID+"/timeline", nil, nil)
	var tl protocol.TaskTimelineResponse
	_ = json.Unmarshal(tlRaw, &tl)
	foundFoldEvent := false
	for _, ev := range tl.Events {
		if ev.Kind == protocol.EventHebi8Folded && ev.Payload["segmentId"] == fold1.Segment.ID {
			foundFoldEvent = true
			break
		}
	}
	if !foundFoldEvent {
		t.Fatalf("expected hebi8.folded timeline event for %s", fold1.Segment.ID)
	}

	// 4. Turn 3 after fold opens a fresh ACP session with balanced <hebi8_fold_opening> within budget and zero thought noise.
	f3 := sendAndComplete("第三轮：换代后我们继续拆解上线清单。", "acp_sid_gen2", "收到，无缝承接方案 A 与 SQLite WAL，下面列出上线清单。")
	if f3.ProviderSessionID != "" || f3.WBSessionID == f1.WBSessionID {
		t.Fatalf("expected fresh session after fold-rollover, got prov=%q wb=%q (old=%q)", f3.ProviderSessionID, f3.WBSessionID, f1.WBSessionID)
	}
	openingBlk := extractXMLBlock(f3.Prompt, "<hebi8_fold_opening", "</hebi8_fold_opening>")
	if openingBlk == "" {
		t.Fatalf("expected balanced <hebi8_fold_opening>...</hebi8_fold_opening> in turn 3 prompt:\n%s", f3.Prompt)
	}
	if units := hub.EstimateContextUnits(openingBlk); units > hub.WorkingViewMaxTotalUnits+20 {
		t.Fatalf("expected fold opening within compact working view budget, got %d units", units)
	}
	for _, want := range []string{
		"第一轮：请记录方案 A 为最终路线。",
		"已确认数据库采用 SQLite WAL 模式。",
		"第三轮：换代后我们继续拆解上线清单。",
	} {
		if !strings.Contains(f3.Prompt, want) {
			t.Fatalf("expected post-fold turn 3 prompt to contain %q, got:\n%s", want, f3.Prompt)
		}
	}
	if strings.Contains(f3.Prompt, "INTERNAL_THOUGHT_NOISE_SHOULD_NOT_LEAK") {
		t.Fatalf("opening prompt leaked raw thought noise")
	}

	// Turn 4 reuses acp_sid_gen2 without re-injecting <hebi8_fold_opening>.
	f4 := sendAndComplete("第四轮：确认一下端口配置。", "acp_sid_gen2", "默认端口为 4310。")
	if f4.ProviderSessionID != "acp_sid_gen2" || f4.WBSessionID != f3.WBSessionID {
		t.Fatalf("expected turn 4 to reuse acp_sid_gen2 / %s, got prov=%q wb=%q", f3.WBSessionID, f4.ProviderSessionID, f4.WBSessionID)
	}
	if strings.Contains(f4.Prompt, "<hebi8_fold_opening") {
		t.Fatalf("turn 4 should not re-inject fold opening")
	}

	// 5. Segment expand pagination returns clean raw turns without thought noise.
	code, raw = env.doAPI(t, http.MethodGet, "/api/hebi8/line/"+fold1.Segment.ID+"/expand?offset=1&limit=1", nil, nil)
	if code != http.StatusOK {
		t.Fatalf("expand segment = %d: %s", code, string(raw))
	}
	var segExp protocol.Hebi8ExpandResponse
	_ = json.Unmarshal(raw, &segExp)
	if segExp.TotalTurns != 2 || len(segExp.Turns) != 1 || segExp.Turns[0].AttemptNo != 2 {
		t.Fatalf("unexpected paginated segment expand: total=%d len=%d turns=%+v", segExp.TotalTurns, len(segExp.Turns), segExp.Turns)
	}
	if !strings.Contains(segExp.Turns[0].AssistantReply, "SQLite WAL") || strings.Contains(segExp.Turns[0].AssistantReply, "INTERNAL_THOUGHT_NOISE") {
		t.Fatalf("unexpected raw turn reply: %q", segExp.Turns[0].AssistantReply)
	}

	// 6. Pin seg #1 so auto-fold at 8 eligible L0 nodes skips it and folds seg #2..#6 into an L1 fold.
	if code, raw = env.doAPI(t, http.MethodPost, "/api/hebi8/line/"+fold1.Segment.ID+"/pin", protocol.Hebi8PinRequest{Pinned: true}, nil); code != http.StatusOK {
		t.Fatalf("pin seg1 = %d: %s", code, string(raw))
	}

	segIDs := []string{fold1.Segment.ID}
	code, raw = env.doAPI(t, http.MethodPost, "/api/hebi8/fold", protocol.Hebi8FoldRequest{
		Title:   "分段 2 自定义标题",
		Summary: "分段 2 完整原创第一人称摘要内容 UNIQUE_SEG2_BODY。",
		Tags:    []string{"seg2"},
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("fold #2 = %d: %s", code, string(raw))
	}
	var fold2 protocol.Hebi8FoldResponse
	_ = json.Unmarshal(raw, &fold2)
	if fold2.Segment.SummaryQuality != protocol.Hebi8SummaryWritten {
		t.Fatalf("expected summaryQuality=written when summary supplied, got %q", fold2.Segment.SummaryQuality)
	}
	segIDs = append(segIDs, fold2.Segment.ID)

	var autoFold *protocol.Hebi8LineNode
	for i := 3; i <= 9; i++ {
		sendAndComplete(
			fmt.Sprintf("第 %d 段问题：推进里程碑 M%d。", i, i),
			fmt.Sprintf("acp_sid_m%d", i),
			fmt.Sprintf("已完成里程碑 M%d 验收。", i),
		)
		code, raw = env.doAPI(t, http.MethodPost, "/api/hebi8/fold", protocol.Hebi8FoldRequest{
			Summary: fmt.Sprintf("分段 %d 原文摘要 UNIQUE_SEG%d_BODY。", i, i),
		}, nil)
		if code != http.StatusCreated {
			t.Fatalf("fold #%d = %d: %s", i, code, string(raw))
		}
		var fr protocol.Hebi8FoldResponse
		_ = json.Unmarshal(raw, &fr)
		segIDs = append(segIDs, fr.Segment.ID)
		if i < 9 && fr.Fold != nil {
			t.Fatalf("unexpected fold before 8 unpinned L0 nodes at i=%d: %+v", i, fr.Fold)
		}
		if i == 9 {
			autoFold = fr.Fold
		}
	}
	if autoFold == nil || autoFold.Kind != protocol.Hebi8NodeFold || autoFold.Level != 1 || len(autoFold.Covers) != 5 {
		t.Fatalf("unexpected auto-fold node: %+v", autoFold)
	}
	for idx, wantID := range segIDs[1:6] {
		if autoFold.Covers[idx] != wantID {
			t.Fatalf("autoFold.Covers[%d] = %s, want %s (pinned %s must stay unfolded)", idx, autoFold.Covers[idx], wantID, segIDs[0])
		}
	}

	// Fold expand returns all 5 covered children with full original summaries.
	code, raw = env.doAPI(t, http.MethodGet, "/api/hebi8/line/"+autoFold.ID+"/expand", nil, nil)
	if code != http.StatusOK {
		t.Fatalf("expand fold = %d: %s", code, string(raw))
	}
	var foldExp protocol.Hebi8ExpandResponse
	_ = json.Unmarshal(raw, &foldExp)
	if len(foldExp.Children) != 5 || !strings.Contains(foldExp.Summary, "UNIQUE_SEG2_BODY") || !strings.Contains(foldExp.Summary, "UNIQUE_SEG6_BODY") || !strings.Contains(foldExp.Children[0].Summary, "UNIQUE_SEG2_BODY") {
		t.Fatalf("unexpected fold expand: children=%d summary=%q", len(foldExp.Children), foldExp.Summary)
	}

	// Pin limit of 8 (1 already pinned + 7 succeed; 9th fails with 400).
	for _, id := range segIDs[1:8] {
		if code, raw = env.doAPI(t, http.MethodPost, "/api/hebi8/line/"+id+"/pin", protocol.Hebi8PinRequest{Pinned: true}, nil); code != http.StatusOK {
			t.Fatalf("expected pin %s to succeed, got %d: %s", id, code, string(raw))
		}
	}
	if code, _ = env.doAPI(t, http.MethodPost, "/api/hebi8/line/"+segIDs[8]+"/pin", protocol.Hebi8PinRequest{Pinned: true}, nil); code != http.StatusBadRequest {
		t.Fatalf("expected 9th pin to fail with 400, got %d", code)
	}

	// Immutability & restrictive 0700/0600 permissions.
	if afterJSON, err := os.ReadFile(segJSONPath); err != nil || !bytes.Equal(origJSON, afterJSON) {
		t.Fatalf("immutable segment json %s was modified or unreadable", segJSONPath)
	}
	if info, err := os.Stat(filepath.Join(env.dataDir, "hebi8-line")); err != nil || info.Mode().Perm()&0o077 != 0 {
		t.Fatalf("expected 0700 perms on hebi8-line dir, got %v err=%v", info.Mode().Perm(), err)
	}
	for _, p := range []string{segJSONPath, filepath.Join(env.dataDir, "hebi8-line", "pins.json")} {
		if info, err := os.Stat(p); err != nil || info.Mode().Perm()&0o077 != 0 {
			t.Fatalf("expected 0600 perms on %s, got %v err=%v", p, info.Mode().Perm(), err)
		}
	}

	// Long prompt (>2500 runes) expands untruncated; DB commit failure rolls back orphan disk files & retries cleanly.
	longPrompt := "长提示词开头：" + strings.Repeat("甲乙丙丁戊己庚辛壬癸", 260) + "UNIQUE_LONG_PROMPT_TAIL_999"
	sendAndComplete(longPrompt, "acp_sid_long", "已完整收到超长提示词。")

	nodesDir := filepath.Join(env.dataDir, "hebi8-line", "nodes")
	nodesBeforeFail, _ := os.ReadDir(nodesDir)
	env.srv.SetHebi8BeforeCommitHook(func() error { return fmt.Errorf("simulated sqlite commit failure") })
	if code, _ = env.doAPI(t, http.MethodPost, "/api/hebi8/fold", protocol.Hebi8FoldRequest{}, nil); code != http.StatusInternalServerError {
		t.Fatalf("expected 500 when fold DB commit fails, got %d", code)
	}
	if nodesAfterFail, _ := os.ReadDir(nodesDir); len(nodesAfterFail) != len(nodesBeforeFail) {
		t.Fatalf("orphan node files left on disk after DB commit failure: before=%d after=%d", len(nodesBeforeFail), len(nodesAfterFail))
	}

	env.srv.SetHebi8BeforeCommitHook(nil)
	code, raw = env.doAPI(t, http.MethodPost, "/api/hebi8/fold", protocol.Hebi8FoldRequest{}, nil)
	if code != http.StatusCreated {
		t.Fatalf("expected fold retry after DB failure to succeed with 201, got %d: %s", code, string(raw))
	}
	var retryFoldBody protocol.Hebi8FoldResponse
	_ = json.Unmarshal(raw, &retryFoldBody)

	code, raw = env.doAPI(t, http.MethodGet, "/api/hebi8/line/"+retryFoldBody.Segment.ID+"/expand", nil, nil)
	var longExp protocol.Hebi8ExpandResponse
	_ = json.Unmarshal(raw, &longExp)
	if code != http.StatusOK || len(longExp.Turns) != 1 || !strings.Contains(longExp.Turns[0].UserPrompt, "UNIQUE_LONG_PROMPT_TAIL_999") {
		t.Fatalf("expand truncated long prompt: code=%d len=%d", code, len(longExp.Turns))
	}

	// Explicit offline machineId returns 400; connected hub-node dispatches cleanly.
	if code, _ = env.doAPI(t, http.MethodPost, "/api/tasks/"+mainTaskID+"/followup", protocol.FollowupTaskRequest{
		Message:   "route to offline machine",
		Mode:      protocol.FollowupModeQueue,
		MachineID: "nonexistent-offline-box",
		Adapter:   protocol.AdapterAgy,
	}, nil); code != http.StatusBadRequest {
		t.Fatalf("expected 400 ERR_MACHINE_OFFLINE for offline machineId, got %d", code)
	}
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+mainTaskID+"/followup", protocol.FollowupTaskRequest{
		Message:   "route to hub-node explicitly",
		Mode:      protocol.FollowupModeQueue,
		MachineID: "hub-node",
		Adapter:   protocol.AdapterAgy,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("expected 201 for explicit connected machineId hub-node, got %d: %s", code, string(raw))
	}
	explicitFrame := env.waitDispatchForTask(t, mainTaskID, 5*time.Second)
	finishAttemptWithReply(t, env, explicitFrame, "acp_sid_explicit", "已按指定设备执行。", protocol.AttemptSucceeded)

	// Missing committed summary file fails with 500, atomically clears active_attempt_id, and recovers once restored.
	code, raw = env.doAPI(t, http.MethodPost, "/api/hebi8/fold", protocol.Hebi8FoldRequest{}, nil)
	if code != http.StatusCreated {
		t.Fatalf("fold before corruption test = %d: %s", code, string(raw))
	}
	var foldBeforeErr protocol.Hebi8FoldResponse
	_ = json.Unmarshal(raw, &foldBeforeErr)
	missingMDPath := filepath.Join(nodesDir, foldBeforeErr.Segment.ID+".md")
	savedMissingMD, err := os.ReadFile(missingMDPath)
	if err != nil {
		t.Fatalf("read committed md: %v", err)
	}
	if err := os.Remove(missingMDPath); err != nil {
		t.Fatalf("remove committed md: %v", err)
	}
	if code, _ = env.doAPI(t, http.MethodPost, "/api/tasks/"+mainTaskID+"/followup", protocol.FollowupTaskRequest{
		Message: "should fail instead of sending partial opening",
		Mode:    protocol.FollowupModeQueue,
		Adapter: protocol.AdapterAgy,
	}, nil); code != http.StatusInternalServerError {
		t.Fatalf("expected 500 ERR_HEBI8_OPENING when committed summary is missing, got %d", code)
	}
	_, tlErrRaw := env.doAPI(t, http.MethodGet, "/api/tasks/"+mainTaskID+"/timeline", nil, nil)
	var tlAfterErr protocol.TaskTimelineResponse
	_ = json.Unmarshal(tlErrRaw, &tlAfterErr)
	if tlAfterErr.Task.ActiveAttemptID != "" || len(tlAfterErr.Attempts) == 0 || tlAfterErr.Attempts[len(tlAfterErr.Attempts)-1].State != protocol.AttemptFailed {
		t.Fatalf("expected activeAttemptId cleared & latest attempt failed after 500 opening error, got active=%q attempts=%+v", tlAfterErr.Task.ActiveAttemptID, tlAfterErr.Attempts)
	}

	if err := os.WriteFile(missingMDPath, savedMissingMD, 0o600); err != nil {
		t.Fatalf("restore committed md: %v", err)
	}
	recoveredFrame := sendAndComplete("恢复摘要后立即继续对话", "acp_sid_recovered", "已恢复并顺利继续。")
	if extractXMLBlock(recoveredFrame.Prompt, "<hebi8_fold_opening", "</hebi8_fold_opening>") == "" {
		t.Fatalf("expected recovered turn to receive balanced fold opening")
	}
}

func TestHebi8LegacyUpgradePreservesHistoryAndCorruptStateRefusesCleanup(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	env := setupStoreOnlyHub(t)

	mainTask, _, err := env.st.EnsureHebi8MainTask(ctx, protocol.AdapterAgy)
	if err != nil {
		t.Fatal(err)
	}
	addCompletedAttempt := func(prompt string) string {
		t.Helper()
		_, att, _, err := env.st.CreateNextAttempt(ctx, store.CreateNextAttemptParams{
			TaskID:         mainTask.TaskID,
			TriggerKind:    protocol.TriggerFollowup,
			TriggerPayload: map[string]any{"prompt": prompt},
			Adapter:        protocol.AdapterAgy,
			MachineID:      "hub-node",
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := env.st.WriteDB().ExecContext(ctx, `UPDATE attempts SET state = 'succeeded', finished_at = ? WHERE attempt_id = ?`, time.Now().UnixMilli(), att.AttemptID); err != nil {
			t.Fatal(err)
		}
		if _, err := env.st.WriteDB().ExecContext(ctx, `UPDATE tasks SET state = 'done', active_attempt_id = NULL WHERE task_id = ?`, mainTask.TaskID); err != nil {
			t.Fatal(err)
		}
		return att.AttemptID
	}

	// Seed legacy state (Generation=1, LastFoldedAttemptNo=1, no committedNodeIds) with L0/L1/L2 chain + uncommitted orphan.
	att1ID := addCompletedAttempt("旧版第一轮")
	nodesDir := filepath.Join(env.dataDir, "hebi8-line", "nodes")
	oldSegID, oldL1ID, oldL2ID, orphanID := "seg_1111aaaa", "fld_aaaa1111", "fld_bbbb2222", "seg_9999ffff"
	for id, body := range map[string]string{
		oldSegID: fmt.Sprintf(`{"v":1,"id":%q,"kind":"segment","seq":1,"level":0,"title":"Legacy Segment","attemptRange":{"startAttemptId":%q,"endAttemptId":%q,"startAttemptNo":1,"endAttemptNo":1,"turnCount":1},"createdAt":"2026-11-25T00:00:00Z","createdAtMs":1700000000000}`, oldSegID, att1ID, att1ID),
		oldL1ID:  fmt.Sprintf(`{"v":1,"id":%q,"kind":"fold","seq":2,"level":1,"title":"Legacy L1 Fold","covers":[%q],"createdAt":"2026-11-25T00:01:00Z","createdAtMs":1700000001000}`, oldL1ID, oldSegID),
		oldL2ID:  fmt.Sprintf(`{"v":1,"id":%q,"kind":"fold","seq":3,"level":2,"title":"Legacy L2 Fold","covers":[%q],"createdAt":"2026-11-25T00:02:00Z","createdAtMs":1700000002000}`, oldL2ID, oldL1ID),
		orphanID: fmt.Sprintf(`{"v":1,"id":%q,"kind":"segment","seq":4,"level":0,"title":"Uncommitted Orphan","attemptRange":{"startAttemptNo":99,"endAttemptNo":99,"turnCount":1},"createdAt":"2026-11-25T00:03:00Z","createdAtMs":1700000003000}`, orphanID),
	} {
		if err := os.WriteFile(filepath.Join(nodesDir, id+".json"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(nodesDir, id+".md"), []byte("摘要 "+id+"。"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := env.st.EmitHebi8FoldedEvent(ctx, mainTask.TaskID, att1ID, map[string]any{"segmentId": oldSegID, "endAttemptNo": 1}); err != nil {
		t.Fatal(err)
	}
	if _, err := env.st.WriteDB().ExecContext(ctx, `
		INSERT INTO hub_settings (key, value_json, updated_at)
		VALUES ('hebi8_rollover_state', '{"generation":1,"lastFoldedAttemptNo":1,"lastSegmentId":"seg_1111aaaa"}', ?)
		ON CONFLICT(key) DO UPDATE SET value_json = excluded.value_json, updated_at = excluded.updated_at
	`, time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}

	doFold := func() protocol.Hebi8FoldResponse {
		t.Helper()
		c, b := env.doAPI(t, http.MethodPost, "/api/hebi8/fold", map[string]any{}, nil)
		if c != http.StatusCreated {
			t.Fatalf("expected 201 on fold, got %d: %s", c, string(b))
		}
		var out protocol.Hebi8FoldResponse
		if err := json.Unmarshal(b, &out); err != nil {
			t.Fatal(err)
		}
		return out
	}

	addCompletedAttempt("升级后第二轮")
	if f1 := doFold(); len(f1.Nodes) != 4 {
		t.Fatalf("expected 4 nodes (seg + L1 + L2 + fold1), got %d", len(f1.Nodes))
	}
	addCompletedAttempt("升级后第三轮")
	f2 := doFold()
	if len(f2.Nodes) != 5 {
		t.Fatalf("expected 5 nodes (seg + L1 + L2 + fold1 + fold2), got %d", len(f2.Nodes))
	}
	present := map[string]bool{}
	for _, n := range f2.Nodes {
		present[n.ID] = true
	}
	for _, wantID := range []string{oldSegID, oldL1ID, oldL2ID} {
		if !present[wantID] {
			t.Fatalf("legacy node %s disappeared after 2nd fold", wantID)
		}
		if _, err := os.Stat(filepath.Join(nodesDir, wantID+".json")); err != nil {
			t.Fatalf("legacy node file %s.json was deleted: %v", wantID, err)
		}
	}
	if _, err := os.Stat(filepath.Join(nodesDir, orphanID+".json")); !os.IsNotExist(err) {
		t.Fatalf("expected uncommitted orphan %s.json cleaned up, err=%v", orphanID, err)
	}

	// Corrupt hebi8_rollover_state JSON -> 500 with ZERO disk files deleted.
	filesBeforeCorrupt, _ := os.ReadDir(nodesDir)
	if _, err := env.st.WriteDB().ExecContext(ctx, `UPDATE hub_settings SET value_json = '{corrupt_json' WHERE key = 'hebi8_rollover_state'`); err != nil {
		t.Fatal(err)
	}
	if code, raw := env.doAPI(t, http.MethodGet, "/api/hebi8/main", nil, nil); code != http.StatusInternalServerError {
		t.Fatalf("expected 500 on corrupt rollover state GET /main, got %d: %s", code, string(raw))
	}
	if code, raw := env.doAPI(t, http.MethodPost, "/api/hebi8/fold", map[string]any{}, nil); code != http.StatusInternalServerError {
		t.Fatalf("expected 500 on corrupt rollover state POST /fold, got %d: %s", code, string(raw))
	}
	if filesAfterCorrupt, _ := os.ReadDir(nodesDir); len(filesAfterCorrupt) != len(filesBeforeCorrupt) {
		t.Fatalf("corrupt state deleted disk node files: before=%d after=%d", len(filesBeforeCorrupt), len(filesAfterCorrupt))
	}
}

func TestHebi8CrashOrphanNodeIgnoredAndCleanedOnFold(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	env := setupStoreOnlyHub(t)

	mainTask, _, err := env.st.EnsureHebi8MainTask(ctx, protocol.AdapterAgy)
	if err != nil {
		t.Fatal(err)
	}
	_, att, _, err := env.st.CreateNextAttempt(ctx, store.CreateNextAttemptParams{
		TaskID:         mainTask.TaskID,
		TriggerKind:    protocol.TriggerFollowup,
		TriggerPayload: map[string]any{"prompt": "崩溃前已完成的一轮对话"},
		Adapter:        protocol.AdapterAgy,
		MachineID:      "hub-node",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.st.WriteDB().ExecContext(ctx, `UPDATE attempts SET state = 'succeeded', finished_at = ? WHERE attempt_id = ?`, time.Now().UnixMilli(), att.AttemptID); err != nil {
		t.Fatal(err)
	}
	if _, err := env.st.WriteDB().ExecContext(ctx, `UPDATE tasks SET state = 'done', active_attempt_id = NULL WHERE task_id = ?`, mainTask.TaskID); err != nil {
		t.Fatal(err)
	}

	// Simulate kill -9 mid-fold orphan on disk while DB Generation == 0.
	nodesDir := filepath.Join(env.dataDir, "hebi8-line", "nodes")
	orphanJSON := `{"v":1,"id":"seg_deadc0de","kind":"segment","seq":1,"level":0,"title":"Uncommitted Crash Orphan","attemptRange":{"startAttemptNo":1,"endAttemptNo":1,"turnCount":1}}`
	if err := os.WriteFile(filepath.Join(nodesDir, "seg_deadc0de.json"), []byte(orphanJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nodesDir, "seg_deadc0de.md"), []byte("ORPHAN"), 0o600); err != nil {
		t.Fatal(err)
	}

	code, raw := env.doAPI(t, http.MethodGet, "/api/hebi8/main", nil, nil)
	var mainResp protocol.Hebi8MainResponse
	if code != http.StatusOK || json.Unmarshal(raw, &mainResp) != nil || len(mainResp.Nodes) != 0 || mainResp.PendingTurnsSinceLastFold != 1 {
		t.Fatalf("uncommitted crash orphan leaked into /api/hebi8/main: code=%d resp=%+v", code, mainResp)
	}
	if code, raw = env.doAPI(t, http.MethodPost, "/api/hebi8/line/seg_deadc0de/pin", protocol.Hebi8PinRequest{Pinned: true}, nil); code != http.StatusNotFound {
		t.Fatalf("expected 404 pinning uncommitted orphan, got %d: %s", code, string(raw))
	}

	code, raw = env.doAPI(t, http.MethodPost, "/api/hebi8/fold", map[string]any{}, nil)
	var foldResp protocol.Hebi8FoldResponse
	if code != http.StatusCreated || json.Unmarshal(raw, &foldResp) != nil || len(foldResp.Nodes) != 1 || foldResp.Nodes[0].ID == "seg_deadc0de" {
		t.Fatalf("expected clean fold after crash orphan: code=%d resp=%+v", code, foldResp)
	}
	if _, err := os.Stat(filepath.Join(nodesDir, "seg_deadc0de.json")); !os.IsNotExist(err) {
		t.Fatalf("expected orphan seg_deadc0de.json cleaned up on fold, err=%v", err)
	}
}

func TestHebi8ManualFoldResetsHeadAndTracksUpdatedTopLevelTasks(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	env := setupStoreOnlyHub(t)

	t1, err := env.st.CreateTask(ctx, store.CreateTaskParams{ProjectID: "demo-app", Title: "Top 1", Goal: "g1", MachineID: "hub-node"})
	if err != nil {
		t.Fatal(err)
	}
	t2, err := env.st.CreateTask(ctx, store.CreateTaskParams{ProjectID: "demo-app", Title: "Top 2", Goal: "g2", MachineID: "hub-node"})
	if err != nil {
		t.Fatal(err)
	}
	child1, err := env.st.CreateTask(ctx, store.CreateTaskParams{ProjectID: "demo-app", ParentTaskID: t1.Task.TaskID, Title: "Child 1", Goal: "gc", MachineID: "hub-node", ActorKind: protocol.ActorAgent})
	if err != nil {
		t.Fatal(err)
	}
	tArch, err := env.st.CreateTask(ctx, store.CreateTaskParams{ProjectID: "demo-app", Title: "Archived Top", Goal: "ga", MachineID: "hub-node"})
	if err != nil {
		t.Fatal(err)
	}
	for _, upd := range []struct {
		id  string
		seq int64
		sum string
	}{
		{t1.Task.TaskID, 10, "done 1"},
		{t2.Task.TaskID, 11, "done 2"},
		{tArch.Task.TaskID, 12, "done arch"},
	} {
		if _, err := env.st.WriteDB().ExecContext(ctx, `UPDATE human_participated_tasks SET last_event_seq = ?, last_summary = ? WHERE task_id = ?`, upd.seq, upd.sum, upd.id); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := env.st.ArchiveTask(ctx, tArch.Task.TaskID, "human"); err != nil {
		t.Fatal(err)
	}

	// Before any Hebi8 turn: updatedTopLevelTaskCount == 2 (excludes untouched child1 & archived tArch).
	code, raw := env.doAPI(t, http.MethodGet, "/api/hebi8/main", nil, nil)
	var main0 protocol.Hebi8MainResponse
	if code != http.StatusOK || json.Unmarshal(raw, &main0) != nil || main0.UpdatedTopLevelTaskCount != 2 || main0.LastHebi8TurnAt != nil || main0.PendingTurnsSinceLastFold != 0 || main0.LineSummary.PendingTurns == nil || *main0.LineSummary.PendingTurns != 0 {
		t.Fatalf("unexpected initial hebi8/main (%d): %+v", code, main0)
	}

	if code, raw = env.doAPI(t, http.MethodPost, "/api/hebi8/fold", map[string]any{}, nil); code != http.StatusBadRequest || !strings.Contains(string(raw), "ERR_NOTHING_TO_FOLD") {
		t.Fatalf("expected 400 ERR_NOTHING_TO_FOLD on empty fold, got %d: %s", code, string(raw))
	}

	// Seed 1 completed Hebi8 turn and ack digested inbox -> pending=1, updatedTopLevelTaskCount=0.
	turnFinish := time.Now().UnixMilli() + 500
	if _, err := env.st.WriteDB().ExecContext(ctx, `
		INSERT INTO attempts (
			attempt_id, task_id, project_id, attempt_no, machine_id, adapter,
			trigger_kind, trigger_payload_json, state, lease_token, lease_expires_at, started_at, finished_at
		) VALUES ('att_h_1', ?, ?, 1, 'hub-node', 'agy', 'followup', '{"prompt":"汇总一下"}', 'succeeded', 'lt', ?, ?, ?)
	`, main0.Task.TaskID, protocol.PAProjectID, turnFinish+60000, turnFinish-10, turnFinish); err != nil {
		t.Fatal(err)
	}
	if _, err := env.st.AckHebi8Inbox(ctx, protocol.Hebi8InboxAckRequest{UpToSeq: 12}); err != nil {
		t.Fatal(err)
	}

	_, raw = env.doAPI(t, http.MethodGet, "/api/hebi8/main", nil, nil)
	var main1 protocol.Hebi8MainResponse
	_ = json.Unmarshal(raw, &main1)
	if main1.PendingTurnsSinceLastFold != 1 || main1.LineSummary.PendingTurns == nil || *main1.LineSummary.PendingTurns != 1 || main1.LastHebi8TurnAt == nil || *main1.LastHebi8TurnAt != turnFinish || main1.UpdatedTopLevelTaskCount != 0 {
		t.Fatalf("unexpected hebi8/main after 1 turn: %+v", main1)
	}

	// Updating untouched child1 does not increment count; advancing t2's seq increments to 1.
	mustExecSQL(t, env.st, `UPDATE tasks SET updated_at = ? WHERE task_id = ?`, turnFinish+100, child1.Task.TaskID)
	mustExecSQL(t, env.st, `UPDATE human_participated_tasks SET last_event_seq = 20 WHERE task_id = ?`, t2.Task.TaskID)
	_, raw = env.doAPI(t, http.MethodGet, "/api/hebi8/main", nil, nil)
	var mainAfterTop protocol.Hebi8MainResponse
	_ = json.Unmarshal(raw, &mainAfterTop)
	if mainAfterTop.UpdatedTopLevelTaskCount != 1 {
		t.Fatalf("expected updatedTopLevelTaskCount=1 (ignoring child updates), got %d", mainAfterTop.UpdatedTopLevelTaskCount)
	}

	// Manual fold resets HEAD pendingTurns to 0 across /fold, /line, and /main.
	code, raw = env.doAPI(t, http.MethodPost, "/api/hebi8/fold", map[string]any{}, nil)
	var foldResp protocol.Hebi8FoldResponse
	if code != http.StatusCreated || json.Unmarshal(raw, &foldResp) != nil || foldResp.PendingTurnsSinceLastFold != 0 || foldResp.LineSummary.PendingTurns == nil || *foldResp.LineSummary.PendingTurns != 0 {
		t.Fatalf("expected pendingTurns=0 after fold (%d): %+v", code, foldResp)
	}
	_, raw = env.doAPI(t, http.MethodGet, "/api/hebi8/line", nil, nil)
	var lineResp protocol.Hebi8LineResponse
	_ = json.Unmarshal(raw, &lineResp)
	if lineResp.PendingTurnsSinceLastFold != 0 || lineResp.LineSummary.PendingTurns == nil || *lineResp.LineSummary.PendingTurns != 0 {
		t.Fatalf("expected /hebi8/line pendingTurns=0 after fold: %+v", lineResp)
	}
	_, raw = env.doAPI(t, http.MethodGet, "/api/hebi8/main", nil, nil)
	var mainAfterFold protocol.Hebi8MainResponse
	_ = json.Unmarshal(raw, &mainAfterFold)
	if mainAfterFold.PendingTurnsSinceLastFold != 0 || mainAfterFold.LineSummary.PendingTurns == nil || *mainAfterFold.LineSummary.PendingTurns != 0 {
		t.Fatalf("expected /hebi8/main pendingTurns=0 after fold: %+v", mainAfterFold)
	}
	if code, raw = env.doAPI(t, http.MethodPost, "/api/hebi8/fold", map[string]any{}, nil); code != http.StatusBadRequest || !strings.Contains(string(raw), "ERR_NOTHING_TO_FOLD") {
		t.Fatalf("expected 400 ERR_NOTHING_TO_FOLD on repeat fold, got %d: %s", code, string(raw))
	}
}
