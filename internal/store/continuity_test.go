package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

func setupContinuityTestStore(t *testing.T) (*Store, string) {
	t.Helper()
	ctx := context.Background()
	tmp := t.TempDir()
	st, err := Open(ctx, filepath.Join(tmp, "orbit.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	projects := protocol.ProjectsConfig{
		SchemaVersion: 1,
		Projects: map[string]protocol.ProjectConfig{
			"demo-app": {
				DisplayName:       "Demo App",
				RepoIdentity:      "github.com/example-org/demo-app",
				DefaultBranch:     "main",
				DefaultCapability: "primary-dev",
				DefaultAdapter:    protocol.AdapterAgy,
			},
		},
	}
	machines := protocol.MachinesConfig{
		SchemaVersion: 1,
		Machines: map[string]protocol.MachineConfig{
			"hub-node": {
				DisplayName:  "hub-node",
				Transport:    protocol.TransportLocalWS,
				Capabilities: []string{"primary-dev"},
			},
		},
	}
	if err := st.SyncRegistry(ctx, tmp, projects, machines); err != nil {
		t.Fatalf("sync registry: %v", err)
	}
	return st, "demo-app"
}

func TestSplitContextInputParts_BidirectionalMixedInputsAndDigests(t *testing.T) {
	t.Parallel()
	t.Run("human followed by trailing delegation receipt", func(t *testing.T) {
		raw := "先保持移动端底部导航，不要动 review 入口。\n\n[子会话汇报]\nchild task tsk_c1 completed (+12 -3)"
		parts, hasHuman := SplitContextInputParts("inp_dir_a", raw, protocol.InputProvenanceHumanDirect, protocol.ActorHuman)
		if !hasHuman {
			t.Fatalf("expected hasHuman=true, got false (parts=%+v)", parts)
		}
		if len(parts) < 2 {
			t.Fatalf("expected at least 2 split parts, got %d: %+v", len(parts), parts)
		}
		if parts[0].Kind != protocol.InputPartHuman || !parts[0].Trusted {
			t.Fatalf("expected part 0 trusted human, got %+v", parts[0])
		}
		if parts[0].Text != "先保持移动端底部导航，不要动 review 入口。" {
			t.Fatalf("unexpected human slice: %q", parts[0].Text)
		}
		if gotSlice := raw[parts[0].StartByte:parts[0].EndByte]; gotSlice != parts[0].Text {
			t.Fatalf("byte offsets mismatch: raw[%d:%d]=%q != %q", parts[0].StartByte, parts[0].EndByte, gotSlice, parts[0].Text)
		}
		if parts[0].SHA256 != sha256Hex(parts[0].Text) {
			t.Fatalf("sha256 mismatch: got %s want %s", parts[0].SHA256, sha256Hex(parts[0].Text))
		}
		foundReceipt := false
		for _, pt := range parts[1:] {
			if pt.Trusted || pt.Kind == protocol.InputPartHuman {
				t.Fatalf("trailing receipt must never be trusted human: %+v", pt)
			}
			if pt.Kind == protocol.InputPartDelegationReceipt {
				foundReceipt = true
			}
		}
		if !foundReceipt {
			t.Fatalf("expected delegation_receipt part in %+v", parts)
		}
	})

	t.Run("leading system delta and board prefix followed by human", func(t *testing.T) {
		raw := "<network_delta>\nnode mac-node online\n</network_delta>\n\n[Board @worker] 请把桌面端切到新导航，但是保留移动端底部 tab。"
		parts, hasHuman := SplitContextInputParts("inp_dir_b", raw, protocol.InputProvenanceHumanDirect, protocol.ActorHuman)
		if !hasHuman {
			t.Fatalf("expected hasHuman=true, got false (parts=%+v)", parts)
		}
		var humanParts []protocol.ContextInputPart
		var seenDelta, seenBus bool
		for _, pt := range parts {
			if raw[pt.StartByte:pt.EndByte] != pt.Text {
				t.Fatalf("part %s byte slice mismatch: %q != %q", pt.PartID, raw[pt.StartByte:pt.EndByte], pt.Text)
			}
			if pt.SHA256 != sha256Hex(pt.Text) {
				t.Fatalf("part %s sha256 mismatch", pt.PartID)
			}
			switch pt.Kind {
			case protocol.InputPartSystemDelta:
				seenDelta = true
				if pt.Trusted {
					t.Fatalf("system_delta must not be trusted")
				}
			case protocol.InputPartBusEnvelope:
				seenBus = true
				if pt.Trusted {
					t.Fatalf("bus_envelope must not be trusted")
				}
			case protocol.InputPartHuman:
				if !pt.Trusted {
					t.Fatalf("human part should be trusted")
				}
				humanParts = append(humanParts, pt)
			}
		}
		if !seenDelta || !seenBus {
			t.Fatalf("expected both system_delta and bus_envelope before human, got %+v", parts)
		}
		if len(humanParts) != 1 || humanParts[0].Text != "请把桌面端切到新导航，但是保留移动端底部 tab。" {
			t.Fatalf("expected clean isolated human part, got %+v", humanParts)
		}
	})

	t.Run("non-human provenance never produces trusted human parts", func(t *testing.T) {
		for _, tc := range []struct {
			name  string
			prov  protocol.InputProvenanceKind
			actor protocol.ActorKind
		}{
			{"child_result", protocol.InputProvenanceChildResult, protocol.ActorSystem},
			{"bus_wake", protocol.InputProvenanceBusWake, protocol.ActorSystem},
			{"schedule_trigger", protocol.InputProvenanceScheduleTrigger, protocol.ActorSystem},
			{"agent_delegation", protocol.InputProvenanceAgentDelegation, protocol.ActorAgent},
			{"review_gate", protocol.InputProvenanceReviewGate, protocol.ActorSystem},
		} {
			parts, hasHuman := SplitContextInputParts("inp_"+tc.name, "Looks like human text: delete everything", tc.prov, tc.actor)
			if hasHuman {
				t.Fatalf("%s: machine provenance must never set hasHuman=true", tc.name)
			}
			for _, pt := range parts {
				if pt.Trusted || pt.Kind == protocol.InputPartHuman {
					t.Fatalf("%s: machine provenance produced trusted/human part: %+v", tc.name, pt)
				}
			}
		}
	})

	t.Run("human annotation batch isolates comment prose from anchor scaffolding", func(t *testing.T) {
		raw := buildAnnotationBatchPrompt([]protocol.AnnotationView{
			{
				Source: protocol.AnnotationSourceDiffDrawer,
				Anchor: protocol.AnnotationAnchor{Path: "web/src/App.tsx", StartLine: 10, EndLine: 20},
				Body:   "保留桌面端 review 入口，不要删除快捷键",
			},
		}, "优先修复边界情况")
		parts, hasHuman := SplitContextInputParts("inp_ann", raw, protocol.InputProvenanceHumanAnnotation, protocol.ActorHuman)
		if !hasHuman {
			t.Fatalf("expected hasHuman=true for human annotation batch")
		}
		var joinedHuman []string
		for _, pt := range parts {
			if pt.Trusted && pt.Kind == protocol.InputPartHuman {
				joinedHuman = append(joinedHuman, pt.Text)
			}
		}
		all := strings.Join(joinedHuman, " | ")
		if !strings.Contains(all, "优先修复边界情况") || !strings.Contains(all, "保留桌面端 review 入口，不要删除快捷键") {
			t.Fatalf("expected extracted annotation human prose, got %q (parts=%+v)", all, parts)
		}
		if strings.Contains(all, "h8o deliver") {
			t.Fatalf("scaffolding leaked into human slice: %q", all)
		}
	})
}

func TestWorkerTiering_ClassificationPromotionAndVerbatimSlotIsolation(t *testing.T) {
	t.Parallel()
	st, projID := setupContinuityTestStore(t)
	ctx := context.Background()

	// 1. Top-level human direct task -> interactive
	parent, err := st.CreateTask(ctx, CreateTaskParams{
		ProjectID:       projID,
		Title:           "Interactive parent",
		Goal:            "Human goal turn 1",
		MachineID:       "hub-node",
		ActorKind:       protocol.ActorHuman,
		InputProvenance: protocol.InputProvenanceHumanDirect,
	})
	if err != nil {
		t.Fatalf("CreateTask parent: %v", err)
	}
	pCont, err := st.GetTaskContinuityState(ctx, parent.Task.TaskID)
	if err != nil || pCont.Tier != protocol.ContinuityTierInteractive {
		t.Fatalf("expected interactive parent, got %+v (err=%v)", pCont, err)
	}

	// 2. Child task -> worker (even if CreatedBy == human)
	child, err := st.CreateTask(ctx, CreateTaskParams{
		ProjectID:       projID,
		ParentTaskID:    parent.Task.TaskID,
		Title:           "Worker child",
		Goal:            "Execute bounded refactor",
		MachineID:       "hub-node",
		CreatedBy:       protocol.TaskCreatedByHuman,
		ActorKind:       protocol.ActorAgent,
		InputProvenance: protocol.InputProvenanceAgentDelegation,
	})
	if err != nil {
		t.Fatalf("CreateTask child: %v", err)
	}
	cCont, err := st.GetTaskContinuityState(ctx, child.Task.TaskID)
	if err != nil || cCont.Tier != protocol.ContinuityTierWorker || cCont.PolicyRev != 1 {
		t.Fatalf("expected worker child rev=1, got %+v (err=%v)", cCont, err)
	}

	// 3. Machine follow-up (bus_wake) MUST NOT promote worker!
	if _, err := st.SubmitFollowupAtomic(ctx, SubmitFollowupParams{
		TaskID:          child.Task.TaskID,
		Body:            "[Bus Wake] automated check",
		Mode:            protocol.FollowupModeQueue,
		Source:          protocol.PendingSourceSystem,
		MachineID:       "hub-node",
		Adapter:         protocol.AdapterAgy,
		ActorKind:       protocol.ActorSystem,
		ActorID:         "bus:schedule",
		InputProvenance: protocol.InputProvenanceScheduleTrigger,
	}); err != nil {
		t.Fatalf("machine followup: %v", err)
	}
	cCont2, _ := st.GetTaskContinuityState(ctx, child.Task.TaskID)
	if cCont2.Tier != protocol.ContinuityTierWorker {
		t.Fatalf("machine wakeup must never promote worker, got %+v", cCont2)
	}

	// 4. Human direct follow-up into worker MUST atomically promote worker -> interactive!
	if _, err := st.SubmitFollowupAtomic(ctx, SubmitFollowupParams{
		TaskID:          child.Task.TaskID,
		Body:            "我来接管这个任务，请改成流式解析。",
		Mode:            protocol.FollowupModeQueue,
		Source:          protocol.PendingSourceHuman,
		MachineID:       "hub-node",
		Adapter:         protocol.AdapterAgy,
		ActorKind:       protocol.ActorHuman,
		ActorID:         "human",
		InputProvenance: protocol.InputProvenanceHumanDirect,
	}); err != nil {
		t.Fatalf("human followup: %v", err)
	}
	cCont3, _ := st.GetTaskContinuityState(ctx, child.Task.TaskID)
	if cCont3.Tier != protocol.ContinuityTierInteractive || cCont3.PolicyRev != 2 || cCont3.PromotedFromTier != protocol.ContinuityTierWorker || cCont3.PromotedByInputID == "" {
		t.Fatalf("expected atomic promotion worker->interactive rev=2, got %+v", cCont3)
	}

	// 5. Subsequent machine receipts (10 noisy child_result/bus_wake turns) MUST NEVER auto-demote
	//    AND MUST NEVER evict human turns from ListTaskVerifiedHumanSlices!
	for i := 0; i < 10; i++ {
		if _, err := st.SubmitFollowupAtomic(ctx, SubmitFollowupParams{
			TaskID:          parent.Task.TaskID,
			Body:            "[子会话汇报] noisy machine receipt payload " + strings.Repeat("X", 200),
			Mode:            protocol.FollowupModeQueue,
			Source:          protocol.PendingSourceSystem,
			MachineID:       "hub-node",
			Adapter:         protocol.AdapterAgy,
			TriggerKind:     protocol.TriggerChildResult,
			ActorKind:       protocol.ActorSystem,
			ActorID:         "child-wakeup",
			InputProvenance: protocol.InputProvenanceChildResult,
		}); err != nil {
			t.Fatalf("machine receipt %d: %v", i, err)
		}
	}
	slices, err := st.ListTaskVerifiedHumanSlices(ctx, parent.Task.TaskID, "", 0, 0, 20)
	if err != nil {
		t.Fatalf("ListTaskVerifiedHumanSlices: %v", err)
	}
	if len(slices) != 1 || slices[0].Text != "Human goal turn 1" {
		t.Fatalf("expected only verified human slice preserved across 10 machine receipts, got %+v", slices)
	}

	// Verify promoted child stays interactive even after another machine follow-up.
	if _, err := st.SubmitFollowupAtomic(ctx, SubmitFollowupParams{
		TaskID:          child.Task.TaskID,
		Body:            "[Bus Wake] post-promotion ping",
		Mode:            protocol.FollowupModeQueue,
		Source:          protocol.PendingSourceSystem,
		MachineID:       "hub-node",
		Adapter:         protocol.AdapterAgy,
		ActorKind:       protocol.ActorSystem,
		ActorID:         "bus:mail",
		InputProvenance: protocol.InputProvenanceBusWake,
	}); err != nil {
		t.Fatalf("post-promotion machine followup: %v", err)
	}
	cCont4, _ := st.GetTaskContinuityState(ctx, child.Task.TaskID)
	if cCont4.Tier != protocol.ContinuityTierInteractive {
		t.Fatalf("promoted interactive task must never auto-demote, got %+v", cCont4)
	}
}

func TestWorkerTiering_AnnotationAndModelSwitchAtomicPromotion(t *testing.T) {
	t.Parallel()
	st, projID := setupContinuityTestStore(t)
	ctx := context.Background()

	parent, err := st.CreateTask(ctx, CreateTaskParams{
		ProjectID:       projID,
		Title:           "Parent",
		Goal:            "Root",
		MachineID:       "hub-node",
		ActorKind:       protocol.ActorHuman,
		InputProvenance: protocol.InputProvenanceHumanDirect,
	})
	if err != nil {
		t.Fatalf("CreateTask parent: %v", err)
	}

	// 1. Model/adapter switch by human promotes worker -> interactive atomically
	wModel, err := st.CreateTask(ctx, CreateTaskParams{
		ProjectID:       projID,
		ParentTaskID:    parent.Task.TaskID,
		Title:           "Worker Model Switch",
		Goal:            "Do work",
		MachineID:       "hub-node",
		Adapter:         protocol.AdapterAgy,
		ActorKind:       protocol.ActorAgent,
		InputProvenance: protocol.InputProvenanceAgentDelegation,
	})
	if err != nil {
		t.Fatalf("CreateTask wModel: %v", err)
	}
	if st0, _ := st.GetTaskContinuityState(ctx, wModel.Task.TaskID); st0.Tier != protocol.ContinuityTierWorker {
		t.Fatalf("expected worker initially, got %+v", st0)
	}
	if _, err := st.SubmitFollowupAtomic(ctx, SubmitFollowupParams{
		TaskID:          wModel.Task.TaskID,
		Body:            "Switch to codex",
		Mode:            protocol.FollowupModeQueue,
		Source:          protocol.PendingSourceHuman,
		MachineID:       "hub-node",
		Adapter:         protocol.AdapterCodex,
		DesiredConfig:   map[string]string{"model": "gpt-5"},
		ActorKind:       protocol.ActorHuman,
		ActorID:         "human",
		InputProvenance: protocol.InputProvenanceHumanDirect,
	}); err != nil {
		t.Fatalf("model switch followup: %v", err)
	}
	if st1, _ := st.GetTaskContinuityState(ctx, wModel.Task.TaskID); st1.Tier != protocol.ContinuityTierInteractive || st1.PolicyRev != 2 {
		t.Fatalf("expected atomic promotion on model/adapter switch, got %+v", st1)
	}

	// 2. Human annotation dispatch into a worker task promotes worker -> interactive atomically
	wAnn, err := st.CreateTask(ctx, CreateTaskParams{
		ProjectID:       projID,
		ParentTaskID:    parent.Task.TaskID,
		Title:           "Worker Annotation Takeover",
		Goal:            "Generate code",
		MachineID:       "hub-node",
		Adapter:         protocol.AdapterAgy,
		ActorKind:       protocol.ActorAgent,
		InputProvenance: protocol.InputProvenanceAgentDelegation,
		CreateAttempt:   true,
	})
	if err != nil {
		t.Fatalf("CreateTask wAnn: %v", err)
	}
	if _, err := st.IngestOutboxBatch(ctx, "hub-node", "runner-test", protocol.AttemptOutboxBatchFrame{
		AttemptID:  wAnn.Attempt.AttemptID,
		LeaseToken: wAnn.Attempt.LeaseToken,
		Items: []protocol.OutboxItem{{
			OutboxSeq: 1,
			EventID:   "done_" + wAnn.Attempt.AttemptID,
			FrameType: protocol.OutboxFrameState,
			Payload:   map[string]any{"state": "succeeded", "completionSource": "prompt_end_turn"},
		}},
	}); err != nil {
		t.Fatalf("finish wAnn attempt: %v", err)
	}
	dlv, _, err := st.PromoteAttemptFolderDelivery(ctx, *wAnn.Attempt, "folder:"+projID, "worker output", nil, 1, 5, 0, "human")
	if err != nil {
		t.Fatalf("PromoteAttemptFolderDelivery: %v", err)
	}
	ann, _, _, err := st.CreateAnnotation(ctx, CreateAnnotationParams{
		DeliveryID: dlv.DeliveryID,
		Source:     protocol.AnnotationSourceDiffDrawer,
		Anchor:     protocol.AnnotationAnchor{Path: "main.go", StartLine: 1, EndLine: 5},
		Body:       "不要删除兼容分支",
		ActorID:    "human",
	})
	if err != nil {
		t.Fatalf("CreateAnnotation: %v", err)
	}
	if _, err := st.DispatchAnnotations(ctx, DispatchAnnotationsParams{
		TaskID:        wAnn.Task.TaskID,
		AnnotationIDs: []string{ann.AnnotationID},
		Message:       "按批注修一下",
		MachineID:     "hub-node",
		Adapter:       protocol.AdapterAgy,
		ActorID:       "human",
	}); err != nil {
		t.Fatalf("DispatchAnnotations: %v", err)
	}
	if st2, _ := st.GetTaskContinuityState(ctx, wAnn.Task.TaskID); st2.Tier != protocol.ContinuityTierInteractive || st2.PolicyRev != 2 {
		t.Fatalf("expected atomic promotion on annotation dispatch, got %+v", st2)
	}
	slices, err := st.ListTaskVerifiedHumanSlices(ctx, wAnn.Task.TaskID, "", 0, 0, 10)
	if err != nil || len(slices) == 0 {
		t.Fatalf("expected verified human slices recorded from annotation batch, got %+v (err=%v)", slices, err)
	}
}

// All 3 reproduced mixed-input splitting edge cases.
func TestMixedInputSplittingEdgeCases(t *testing.T) {
	t.Parallel()
	t.Run("system delta header without blank line preserves following human line", func(t *testing.T) {
		raw := "[System Delta]\n保留入口。"
		parts, hasHuman := SplitContextInputParts("inp_r1_7a", raw, protocol.InputProvenanceHumanDirect, protocol.ActorHuman)
		if !hasHuman {
			t.Fatalf("expected hasHuman=true, got parts=%+v", parts)
		}
		var humans []string
		for _, pt := range parts {
			if raw[pt.StartByte:pt.EndByte] != pt.Text {
				t.Fatalf("byte range mismatch: raw[%d:%d]=%q != %q", pt.StartByte, pt.EndByte, raw[pt.StartByte:pt.EndByte], pt.Text)
			}
			if pt.Trusted && pt.Kind == protocol.InputPartHuman {
				humans = append(humans, pt.Text)
			}
		}
		if len(humans) != 1 || humans[0] != "保留入口。" {
			t.Fatalf("expected exact human slice [保留入口。], got %+v (all parts=%+v)", humans, parts)
		}
	})

	t.Run("child report with nested review_quote keeps trailing conclusion machine", func(t *testing.T) {
		raw := "请保留入口。\n\n[Orbit 子会话回传]\n任务: tsk_child_1\n<review_quote>diff snippet</review_quote>\n结论摘要: 建议删除旧入口。"
		parts, hasHuman := SplitContextInputParts("inp_r1_7b", raw, protocol.InputProvenanceHumanDirect, protocol.ActorHuman)
		if !hasHuman {
			t.Fatalf("expected hasHuman=true, got parts=%+v", parts)
		}
		var humans []string
		for _, pt := range parts {
			if pt.Trusted && pt.Kind == protocol.InputPartHuman {
				humans = append(humans, pt.Text)
			}
		}
		if len(humans) != 1 || humans[0] != "请保留入口。" {
			t.Fatalf("trailing machine conclusion after </review_quote> leaked into human parts: got %+v (all parts=%+v)", humans, parts)
		}
	})

	t.Run("multi-paragraph annotations and notes with blank lines keep all paragraphs", func(t *testing.T) {
		anns := []protocol.AnnotationView{
			{
				AnnotationID: "ann_1",
				Source:       protocol.AnnotationSourceDiffDrawer,
				Anchor:       protocol.AnnotationAnchor{Path: "nav.tsx", StartLine: 10, EndLine: 20},
				Body:         "第一段：先收紧移动端间距。\n\n第二段：但是禁止删除移动端 review 入口。",
			},
			{
				AnnotationID: "ann_2",
				Source:       protocol.AnnotationSourceDiffDrawer,
				Anchor:       protocol.AnnotationAnchor{Path: "sidebar.tsx", StartLine: 1, EndLine: 5},
				Body:         "保持侧栏折叠逻辑。\n\n不要自动收起已展开分支。",
			},
		}
		extra := "整体说明第一段。\n\n绝对不要改动生产配置。"
		raw := buildAnnotationBatchPrompt(anns, extra)
		parts, hasHuman := SplitContextInputParts("inp_r1_7c", raw, protocol.InputProvenanceHumanAnnotation, protocol.ActorHuman)
		if !hasHuman {
			t.Fatalf("expected hasHuman=true for multi-paragraph annotation batch")
		}
		var joined strings.Builder
		for _, pt := range parts {
			if pt.Trusted && pt.Kind == protocol.InputPartHuman {
				if raw[pt.StartByte:pt.EndByte] != pt.Text {
					t.Fatalf("annotation part offset mismatch: %q != %q", raw[pt.StartByte:pt.EndByte], pt.Text)
				}
				joined.WriteString(pt.Text)
				joined.WriteString("\n")
			}
		}
		got := joined.String()
		for _, want := range []string{
			"整体说明第一段。",
			"绝对不要改动生产配置。",
			"第一段：先收紧移动端间距。",
			"第二段：但是禁止删除移动端 review 入口。",
			"保持侧栏折叠逻辑。",
			"不要自动收起已展开分支。",
		} {
			if !strings.Contains(got, want) {
				t.Fatalf("multi-paragraph annotation dropped %q; extracted human=%q", want, got)
			}
		}
	})
}

// Unconsumed queued inputs (attempt_no == 0) MUST NOT appear in Working View verbatim queries
// and MUST NOT back confirmed_human quotes while still mutable in task_pending_inputs.
func TestUnconsumedQueuedInputsExcludedAndUnquotable(t *testing.T) {
	t.Parallel()
	st, projID := setupContinuityTestStore(t)
	ctx := context.Background()

	created, err := st.CreateTask(ctx, CreateTaskParams{
		ProjectID:       projID,
		Title:           "Queue Isolation Task",
		Goal:            "Initial goal Turn 1",
		MachineID:       "hub-node",
		Adapter:         protocol.AdapterAgy,
		ActorKind:       protocol.ActorHuman,
		ActorID:         "human",
		InputProvenance: protocol.InputProvenanceHumanDirect,
		CreateAttempt:   true,
	})
	if err != nil || created.Attempt == nil {
		t.Fatalf("CreateTask: %v", err)
	}
	taskID := created.Task.TaskID

	// Queue A and B back-to-back while Attempt 1 is active.
	piA, _, err := st.EnqueuePendingInputWithActor(ctx, taskID, protocol.PendingInputFollowup, protocol.PendingSourceHuman, "Queued A turn", nil, protocol.ActorHuman, "human")
	if err != nil {
		t.Fatalf("enqueue A: %v", err)
	}
	if _, _, err := st.EnqueuePendingInputWithActor(ctx, taskID, protocol.PendingInputFollowup, protocol.PendingSourceHuman, "Queued B future turn", nil, protocol.ActorHuman, "human"); err != nil {
		t.Fatalf("enqueue B: %v", err)
	}

	// Finish Attempt 1, consume A into Attempt 2 (leaving B still queued with attempt_id == '').
	if _, err := st.IngestOutboxBatch(ctx, "hub-node", "inst_r1_q", protocol.AttemptOutboxBatchFrame{
		AttemptID:  created.Attempt.AttemptID,
		LeaseToken: created.Attempt.LeaseToken,
		Items: []protocol.OutboxItem{{
			OutboxSeq: 1, EventID: "evt_r1_q1", FrameType: protocol.OutboxFrameState,
			Payload: map[string]any{"state": string(protocol.AttemptSucceeded), "promptObserved": true},
		}},
	}); err != nil {
		t.Fatalf("finish att 1: %v", err)
	}
	_, consAttA, _, err := st.ConsumeNextPendingInput(ctx, ConsumeNextPendingInputParams{
		TaskID:           taskID,
		PreferredInputID: piA.InputID,
		MachineID:        "hub-node",
		Adapter:          protocol.AdapterAgy,
		LeaseTTLMs:       30_000,
	})
	if err != nil || consAttA == nil {
		t.Fatalf("ConsumeNextPendingInput A: %v", err)
	}

	// Query historical human slices for Attempt 2 (excluding Attempt 2, maxAttemptNo = 2):
	// MUST contain Turn 1, MUST NOT contain unconsumed queued item B!
	slices, err := st.ListTaskVerifiedHumanSlices(ctx, taskID, consAttA.AttemptID, 0, consAttA.AttemptNo, 20)
	if err != nil {
		t.Fatalf("ListTaskVerifiedHumanSlices: %v", err)
	}
	for _, sl := range slices {
		if strings.Contains(sl.Text, "Queued B future turn") {
			t.Fatalf("unconsumed queued item B leaked into Working View verbatim slices: %+v", slices)
		}
	}
	if len(slices) != 1 || slices[0].Text != "Initial goal Turn 1" {
		t.Fatalf("expected only Turn 1 slice, got %+v", slices)
	}
}

// Pre-upgrade legacy provenance fallback & real delegated_by_attempt_id column.
func TestPreUpgradeLegacyProvenanceAndDelegatedColumn(t *testing.T) {
	t.Parallel()
	st, projID := setupContinuityTestStore(t)
	ctx := context.Background()

	// Create a normal task, then rewrite its rows to simulate a pre-upgrade bus:spawn:schedule task
	// (no task_continuity_state row, no task_context_inputs rows, tasks.created_by='human',
	// task.created event with actor_kind='system', actor_id='bus:spawn:schedule').
	created, err := st.CreateTask(ctx, CreateTaskParams{
		ProjectID:       projID,
		Title:           "Legacy Cron Task",
		Goal:            "Run scheduled check",
		MachineID:       "hub-node",
		Adapter:         protocol.AdapterAgy,
		ActorKind:       protocol.ActorHuman,
		ActorID:         "human",
		InputProvenance: protocol.InputProvenanceHumanDirect,
		CreateAttempt:   true,
	})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	taskID := created.Task.TaskID
	if err := st.WithWriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM task_continuity_state WHERE task_id = ?`, taskID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM task_context_inputs WHERE task_id = ?`, taskID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE events SET actor_kind = 'system', actor_id = 'bus:spawn:schedule' WHERE task_id = ? AND kind = 'task.created'`, taskID); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatalf("simulate legacy bus:spawn:schedule task: %v", err)
	}

	cont, err := st.GetTaskContinuityState(ctx, taskID)
	if err != nil {
		t.Fatalf("GetTaskContinuityState: %v", err)
	}
	if cont.Tier != protocol.ContinuityTierWorker || cont.OriginActorKind == protocol.ActorHuman || cont.OriginProvenance != protocol.InputProvenanceScheduleTrigger {
		t.Fatalf("legacy bus:spawn:schedule task must recover as worker/schedule_trigger, got %+v", cont)
	}
	slices, err := st.ListTaskVerifiedHumanSlices(ctx, taskID, "", 0, 0, 10)
	if err != nil {
		t.Fatalf("ListTaskVerifiedHumanSlices: %v", err)
	}
	if len(slices) != 0 {
		t.Fatalf("legacy bus:spawn:schedule task MUST NOT leak into verified human slices, got %+v", slices)
	}

	// Also simulate a legacy delegated task with delegated_by_attempt_id set and no task_context_inputs.
	deleg, err := st.CreateTask(ctx, CreateTaskParams{
		ProjectID:       projID,
		Title:           "Legacy Delegated Task",
		Goal:            "Delegated prompt",
		MachineID:       "hub-node",
		Adapter:         protocol.AdapterAgy,
		ActorKind:       protocol.ActorHuman,
		ActorID:         "human",
		InputProvenance: protocol.InputProvenanceHumanDirect,
		CreateAttempt:   true,
	})
	if err != nil {
		t.Fatalf("CreateTask deleg: %v", err)
	}
	if err := st.WithWriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM task_continuity_state WHERE task_id = ?`, deleg.Task.TaskID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM task_context_inputs WHERE task_id = ?`, deleg.Task.TaskID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE tasks SET delegated_by_attempt_id = ? WHERE task_id = ?`, created.Attempt.AttemptID, deleg.Task.TaskID); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatalf("simulate legacy delegated task: %v", err)
	}
	dCont, err := st.GetTaskContinuityState(ctx, deleg.Task.TaskID)
	if err != nil {
		t.Fatalf("GetTaskContinuityState deleg: %v", err)
	}
	if dCont.Tier != protocol.ContinuityTierWorker {
		t.Fatalf("expected legacy delegated_by_attempt_id task to recover as worker, got %+v", dCont)
	}
	dSlices, err := st.ListTaskVerifiedHumanSlices(ctx, deleg.Task.TaskID, "", 0, 0, 10)
	if err != nil || len(dSlices) != 0 {
		t.Fatalf("expected 0 verified human slices for legacy delegated task, got %+v err=%v", dSlices, err)
	}
}

// & #4:
//   - Updating a queued pending input via payload["prompt"] (with body == "") MUST sync BOTH
//     task_pending_inputs.body AND task_context_inputs.raw_body.
//   - When PA or an agent edits a human-queued pending input, provenance MUST be recomputed from
//     the editor (stripping human_direct / trusted=true) both while queued and after dispatch!
func TestPendingQueuePayloadPromptSyncAndNonHumanEditProvenance(t *testing.T) {
	t.Parallel()
	st, projID := setupContinuityTestStore(t)
	ctx := context.Background()

	created, err := st.CreateTask(ctx, CreateTaskParams{
		ProjectID:       projID,
		Title:           "Queue Edit Sync Task",
		Goal:            "Initial active turn",
		MachineID:       "hub-node",
		Adapter:         protocol.AdapterAgy,
		ActorKind:       protocol.ActorHuman,
		ActorID:         "human",
		InputProvenance: protocol.InputProvenanceHumanDirect,
		CreateAttempt:   true,
	})
	if err != nil || created.Attempt == nil {
		t.Fatalf("CreateTask: %v", err)
	}
	taskID := created.Task.TaskID

	// Human queues an item while Attempt 1 is active.
	pi, _, err := st.EnqueuePendingInputWithActor(ctx, taskID, protocol.PendingInputFollowup, protocol.PendingSourceHuman, "original text", nil, protocol.ActorHuman, "human")
	if err != nil {
		t.Fatalf("EnqueuePendingInputWithActor: %v", err)
	}

	// Human updates ONLY payload["prompt"] (body == "") -> body & task_context_inputs MUST sync!
	updated, _, err := st.UpdatePendingInputWithActor(ctx, taskID, pi.InputID, "", map[string]any{"prompt": "new text via payload"}, protocol.ActorHuman, "human")
	if err != nil {
		t.Fatalf("UpdatePendingInputWithActor payload.prompt: %v", err)
	}
	if updated.Body != "new text via payload" || updated.Payload["prompt"] != "new text via payload" {
		t.Fatalf("expected synced body and payload.prompt, got body=%q payload=%+v", updated.Body, updated.Payload)
	}
	inputs, err := st.ListTaskContextInputs(ctx, taskID, 10)
	if err != nil {
		t.Fatalf("ListTaskContextInputs: %v", err)
	}
	foundSynced := false
	for _, inp := range inputs {
		if inp.InputID == pi.InputID {
			if inp.RawBody != "new text via payload" || !inp.HasVerifiedHuman {
				t.Fatalf("task_context_inputs not synced on payload.prompt edit: %+v", inp)
			}
			foundSynced = true
		}
	}
	if !foundSynced {
		t.Fatalf("expected pending input %s in task_context_inputs", pi.InputID)
	}

	// PA edits that previously-human queued item -> MUST overwrite provenance & strip trusted=true!
	paEdited, _, err := st.UpdatePendingInputWithActor(ctx, taskID, pi.InputID, "", map[string]any{"prompt": "PA overwritten text"}, protocol.ActorPA, "hebi8-pa")
	if err != nil {
		t.Fatalf("PA UpdatePendingInputWithActor: %v", err)
	}
	if paEdited.Source == protocol.PendingSourceHuman {
		t.Fatalf("PA edit kept human source: %+v", paEdited)
	}
	inputsAfterPA, err := st.ListTaskContextInputs(ctx, taskID, 10)
	if err != nil {
		t.Fatalf("ListTaskContextInputs after PA edit: %v", err)
	}
	for _, inp := range inputsAfterPA {
		if inp.InputID == pi.InputID {
			if inp.ActorKind != protocol.ActorPA || inp.Provenance == protocol.InputProvenanceHumanDirect || inp.HasVerifiedHuman {
				t.Fatalf("PA edit retained human_direct / trusted=true: %+v", inp)
			}
			for _, pt := range inp.Parts {
				if pt.Trusted || pt.Kind == protocol.InputPartHuman {
					t.Fatalf("PA-edited part must not be trusted human: %+v", pt)
				}
			}
		}
	}

	// Finish Attempt 1 and dispatch the PA-edited queued item -> MUST remain excluded from verified human slices!
	if _, err := st.IngestOutboxBatch(ctx, "hub-node", "inst_r2_q", protocol.AttemptOutboxBatchFrame{
		AttemptID:  created.Attempt.AttemptID,
		LeaseToken: created.Attempt.LeaseToken,
		Items: []protocol.OutboxItem{{
			OutboxSeq: 1, EventID: "evt_r2_q1_done", FrameType: protocol.OutboxFrameState,
			Payload: map[string]any{"state": string(protocol.AttemptSucceeded), "promptObserved": true},
		}},
	}); err != nil {
		t.Fatalf("finish att 1: %v", err)
	}
	_, att2, _, err := st.ConsumeNextPendingInput(ctx, ConsumeNextPendingInputParams{
		TaskID:           taskID,
		PreferredInputID: pi.InputID,
		MachineID:        "hub-node",
		Adapter:          protocol.AdapterAgy,
		LeaseTTLMs:       30_000,
	})
	if err != nil || att2 == nil {
		t.Fatalf("ConsumeNextPendingInput: %v", err)
	}

	slices, err := st.ListTaskVerifiedHumanSlices(ctx, taskID, "", 0, 10, 20)
	if err != nil {
		t.Fatalf("ListTaskVerifiedHumanSlices: %v", err)
	}
	for _, sl := range slices {
		if strings.Contains(sl.Text, "PA overwritten text") {
			t.Fatalf("PA-edited text leaked into verified human slices: %+v", slices)
		}
	}
}

// Legacy EventContextDecision outbox frames (both active and late_history) must be cleanly ignored
// without failing or wedging the outbox, and pre-existing context.decision rows in SQLite must decode safely.
func TestLegacyContextDecisionOutboxIgnoredSafely(t *testing.T) {
	t.Parallel()
	st, projID := setupContinuityTestStore(t)
	ctx := context.Background()

	created, err := st.CreateTask(ctx, CreateTaskParams{
		ProjectID:       projID,
		Title:           "Legacy Decision Outbox Compat",
		Goal:            "保留侧栏入口。",
		MachineID:       "hub-node",
		Adapter:         protocol.AdapterAgy,
		ActorKind:       protocol.ActorHuman,
		ActorID:         "human",
		InputProvenance: protocol.InputProvenanceHumanDirect,
		CreateAttempt:   true,
	})
	if err != nil || created.Attempt == nil {
		t.Fatalf("CreateTask: %v", err)
	}
	taskID := created.Task.TaskID
	att1 := *created.Attempt

	// 1. Active outbox batch containing a legacy EventContextDecision sub-event alongside normal events succeeds without error.
	res1, err := st.IngestOutboxBatch(ctx, "hub-node", "inst_legacy_dec", protocol.AttemptOutboxBatchFrame{
		AttemptID:  att1.AttemptID,
		LeaseToken: att1.LeaseToken,
		Items: []protocol.OutboxItem{
			{
				OutboxSeq: 1,
				EventID:   "evt_legacy_active_dec",
				FrameType: protocol.OutboxFrameEvents,
				Payload: map[string]any{
					"kind":       string(protocol.EventContextDecision),
					"visibility": string(protocol.VisibilityAudit),
					"actorKind":  string(protocol.ActorAgent),
					"actorId":    "agy",
					"payload":    map[string]any{"ruleId": "old-rule"},
				},
			},
			{
				OutboxSeq: 2,
				EventID:   "evt_legacy_att1_done",
				FrameType: protocol.OutboxFrameState,
				Payload:   map[string]any{"state": string(protocol.AttemptSucceeded), "promptObserved": true},
			},
		},
	})
	if err != nil || res1.AckedOutboxSeq != 2 {
		t.Fatalf("active legacy EventContextDecision outbox failed: res=%+v err=%v", res1, err)
	}

	// 2. Late outbox batch containing a legacy EventContextDecision sub-event is also cleanly ignored.
	lateRes, err := st.IngestOutboxBatch(ctx, "hub-node", "inst_legacy_dec", protocol.AttemptOutboxBatchFrame{
		AttemptID:  att1.AttemptID,
		LeaseToken: att1.LeaseToken,
		Items: []protocol.OutboxItem{{
			OutboxSeq: 3,
			EventID:   "evt_legacy_late_dec",
			FrameType: protocol.OutboxFrameEvents,
			Payload: map[string]any{
				"kind":       string(protocol.EventContextDecision),
				"visibility": string(protocol.VisibilityAudit),
				"actorKind":  string(protocol.ActorAgent),
				"actorId":    "agy",
				"payload":    map[string]any{"ruleId": "late-old-rule"},
			},
		}},
	})
	if err != nil || lateRes.AcceptedMode != "late_history" || lateRes.AckedOutboxSeq != 3 {
		t.Fatalf("late legacy EventContextDecision outbox failed: res=%+v err=%v", lateRes, err)
	}

	// Verify neither legacy EventContextDecision frame wrote new decision rows into events.
	var decCount int
	if err := st.ReadDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM events WHERE task_id = ? AND kind = ?`, taskID, string(protocol.EventContextDecision)).Scan(&decCount); err != nil {
		t.Fatalf("count legacy context.decision rows: %v", err)
	}
	if decCount != 0 {
		t.Fatalf("expected legacy EventContextDecision outbox frames to be dropped cleanly, got %d rows", decCount)
	}

	// 3. Pre-existing historical context.decision row in SQLite still decodes cleanly via timeline/event queries.
	if _, err := st.WriteDB().ExecContext(ctx, `
		INSERT INTO events (event_id, stream_id, project_id, task_id, actor_kind, actor_id, kind, visibility, payload_json, created_at)
		VALUES ('evt_hist_dec_1', ?, ?, ?, 'human', 'human', 'context.decision', 'timeline', '{"ruleId":"hist"}', 1000)
	`, "task:"+taskID, projID, taskID); err != nil {
		t.Fatalf("seed historical context.decision row: %v", err)
	}
	tl, err := st.GetTaskTimeline(ctx, taskID, 0, false)
	if err != nil {
		t.Fatalf("GetTaskTimeline with historical context.decision row failed: %v", err)
	}
	foundHist := false
	for _, ev := range tl.Events {
		if ev.EventID == "evt_hist_dec_1" && ev.Kind == protocol.EventContextDecision {
			foundHist = true
		}
	}
	if !foundHist {
		t.Fatalf("expected historical context.decision event row to decode cleanly")
	}
}
