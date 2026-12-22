package store

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"slices"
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

func TestContextDecision_HubAuthorityVerificationAndForgedQuoteRejection(t *testing.T) {
	t.Parallel()
	st, projID := setupContinuityTestStore(t)
	ctx := context.Background()

	goal := "保持移动端底部导航栏，不要改动 review 入口。\n\n[子会话汇报]\nworker finished indexing"
	created, err := st.CreateTask(ctx, CreateTaskParams{
		ProjectID:       projID,
		Title:           "Nav continuity",
		Goal:            goal,
		MachineID:       "hub-node",
		Adapter:         protocol.AdapterAgy,
		ActorKind:       protocol.ActorHuman,
		ActorID:         "human",
		InputProvenance: protocol.InputProvenanceHumanDirect,
		CreateAttempt:   false,
	})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	taskID := created.Task.TaskID

	inputs, err := st.ListTaskContextInputs(ctx, taskID, 10)
	if err != nil || len(inputs) != 1 {
		t.Fatalf("ListTaskContextInputs: len=%d err=%v", len(inputs), err)
	}
	inp := inputs[0]
	var humanPart, machinePart *protocol.ContextInputPart
	for i := range inp.Parts {
		if inp.Parts[i].Trusted && inp.Parts[i].Kind == protocol.InputPartHuman {
			humanPart = &inp.Parts[i]
		} else if !inp.Parts[i].Trusted {
			machinePart = &inp.Parts[i]
		}
	}
	if humanPart == nil || machinePart == nil {
		t.Fatalf("expected both human and machine parts, got %+v", inp.Parts)
	}

	// 1. Agent claims confirmed_human WITHOUT quote -> MUST be downgraded to candidate_unverified & excluded from active set!
	unverified, _, err := st.RecordContextDecision(ctx, RecordContextDecisionParams{
		TaskID:              taskID,
		ActorKind:           protocol.ActorAgent,
		ActorID:             "agent:hub-node",
		ExplicitHumanAction: false,
		Request: protocol.RecordContextDecisionRequest{
			RuleID:    "unverified-guess",
			Scope:     protocol.ContextDecisionScope{Artifact: "nav"},
			Change:    protocol.DecisionRestrict,
			Effect:    protocol.ContextDecisionEffect{Summary: "Drop desktop sidebar"},
			Authority: protocol.AuthorityConfirmedHuman, // forged claim MUST be ignored!
		},
	})
	if err != nil {
		t.Fatalf("RecordContextDecision unverified: %v", err)
	}
	if unverified.Authority != protocol.AuthorityCandidateUnverified {
		t.Fatalf("expected candidate_unverified for unquoted agent claim, got %s", unverified.Authority)
	}

	// 2. Agent submits exact byte-range + sha256 quote against Trusted human part -> Hub grants confirmed_human!
	confirmed, _, err := st.RecordContextDecision(ctx, RecordContextDecisionParams{
		TaskID:              taskID,
		ActorKind:           protocol.ActorAgent,
		ActorID:             "agent:hub-node",
		ExplicitHumanAction: false,
		Request: protocol.RecordContextDecisionRequest{
			InputID: inp.InputID,
			PartID:  humanPart.PartID,
			RuleID:  "review-entry",
			Scope:   protocol.ContextDecisionScope{Artifact: "nav"},
			Change:  protocol.DecisionPreserve,
			Effect:  protocol.ContextDecisionEffect{Summary: "Preserve review entry", Why: "User explicit requirement"},
			Quote: &protocol.ContextDecisionQuote{
				Ref:        "turn/" + inp.InputID,
				RangeBytes: []int{0, len(humanPart.Text)},
				SHA256:     humanPart.SHA256,
			},
		},
	})
	if err != nil {
		t.Fatalf("RecordContextDecision verified quote: %v", err)
	}
	if confirmed.Authority != protocol.AuthorityConfirmedHuman {
		t.Fatalf("expected confirmed_human on verified quote, got %s", confirmed.Authority)
	}

	// 3. Forged/mismatched SHA-256 -> MUST be rejected with ErrForbidden!
	_, _, err = st.RecordContextDecision(ctx, RecordContextDecisionParams{
		TaskID:              taskID,
		ActorKind:           protocol.ActorAgent,
		ActorID:             "agent:hub-node",
		ExplicitHumanAction: false,
		Request: protocol.RecordContextDecisionRequest{
			InputID: inp.InputID,
			PartID:  humanPart.PartID,
			RuleID:  "forged-sha",
			Change:  protocol.DecisionRestrict,
			Effect:  protocol.ContextDecisionEffect{Summary: "Forged rule"},
			Quote: &protocol.ContextDecisionQuote{
				Ref:        "turn/" + inp.InputID,
				RangeBytes: []int{0, len(humanPart.Text)},
				SHA256:     strings.Repeat("0", 64),
			},
		},
	})
	if !errors.Is(err, ErrForbidden) {
		t.Fatalf("expected ErrForbidden for forged sha256, got %v", err)
	}

	// 4. Quote targeting machine receipt part (even with valid exact sha256!) -> MUST be rejected with ErrForbidden!
	_, _, err = st.RecordContextDecision(ctx, RecordContextDecisionParams{
		TaskID:              taskID,
		ActorKind:           protocol.ActorAgent,
		ActorID:             "agent:hub-node",
		ExplicitHumanAction: false,
		Request: protocol.RecordContextDecisionRequest{
			InputID: inp.InputID,
			PartID:  machinePart.PartID,
			RuleID:  "machine-quote",
			Change:  protocol.DecisionPreserve,
			Effect:  protocol.ContextDecisionEffect{Summary: "From machine receipt"},
			Quote: &protocol.ContextDecisionQuote{
				Ref:        "turn/" + inp.InputID,
				RangeBytes: []int{0, len(machinePart.Text)},
				SHA256:     machinePart.SHA256,
			},
		},
	})
	if !errors.Is(err, ErrForbidden) {
		t.Fatalf("expected ErrForbidden when quoting machine receipt part, got %v", err)
	}

	// Verify resolved state: only confirmed rule is active; unverified candidate is strictly in UnverifiedGaps.
	got, err := st.GetTaskContextDecisions(ctx, taskID)
	if err != nil {
		t.Fatalf("GetTaskContextDecisions: %v", err)
	}
	if len(got.ActiveDecisions) != 1 || got.ActiveDecisions[0].ID != confirmed.ID {
		t.Fatalf("expected only confirmed decision active, got %+v", got.ActiveDecisions)
	}
	if len(got.UnverifiedGaps) != 1 || got.UnverifiedGaps[0].ID != unverified.ID {
		t.Fatalf("expected unverified candidate in gaps, got %+v", got.UnverifiedGaps)
	}
}

func TestContextDecisionQuotedGapResolution(t *testing.T) {
	t.Parallel()
	for _, scenario := range []string{"new", "implicit", "explicit", "release"} {
		t.Run(scenario, func(t *testing.T) {
			st, projectID := setupContinuityTestStore(t)
			ctx := t.Context()
			created, err := st.CreateTask(ctx, CreateTaskParams{
				ProjectID: projectID, Goal: "<system_delta>online</system_delta>\n保留阅读位置。🌙",
				MachineID: "hub-node", Adapter: protocol.AdapterAgy, CreateAttempt: true,
				ActorKind: protocol.ActorHuman, InputProvenance: protocol.InputProvenanceHumanDirect,
			})
			if err != nil {
				t.Fatal(err)
			}
			taskID := created.Task.TaskID
			inputs, err := st.ListTaskContextInputs(ctx, taskID, 1)
			if err != nil || len(inputs) != 1 || inputs[0].AttemptID == "" {
				t.Fatalf("missing dispatched input: %+v, %v", inputs, err)
			}
			input := inputs[0]
			part := input.Parts[len(input.Parts)-1]
			if !part.Trusted || part.StartByte == 0 {
				t.Fatalf("expected a trusted segment after the system delta: %+v", part)
			}
			record := func(actor protocol.ActorKind, req protocol.RecordContextDecisionRequest) protocol.ContextDecision {
				t.Helper()
				d, _, err := st.RecordContextDecision(ctx, RecordContextDecisionParams{
					TaskID: taskID, ActorKind: actor, ExplicitHumanAction: actor == protocol.ActorHuman, Request: req,
				})
				if err != nil {
					t.Fatal(err)
				}
				return d
			}
			read := func() protocol.TaskContextDecisionsResponse {
				t.Helper()
				view, err := st.GetTaskContextDecisions(ctx, taskID)
				if err != nil {
					t.Fatal(err)
				}
				return view
			}
			req := protocol.RecordContextDecisionRequest{
				RuleID: "position", Scope: protocol.ContextDecisionScope{Artifact: "reader"},
				Change: protocol.DecisionReplace, Effect: protocol.ContextDecisionEffect{Summary: "Restore position"},
			}
			var old protocol.ContextDecision
			if scenario != "new" {
				old = record(protocol.ActorHuman, protocol.RecordContextDecisionRequest{
					RuleID: "Position", Scope: req.Scope, Change: protocol.DecisionPreserve,
					Effect: protocol.ContextDecisionEffect{Summary: "Start at top"},
				})
			}
			candidate := record(protocol.ActorAgent, req)
			before := read()
			if len(before.UnverifiedGaps) != 1 || before.UnverifiedGaps[0].ID != candidate.ID {
				t.Fatalf("missing unquoted proposal: %+v", before)
			}
			confirmation := req
			confirmation.InputID, confirmation.PartID = input.InputID, part.PartID
			confirmation.Quote = &protocol.ContextDecisionQuote{
				Ref: "turn/" + input.InputID, RangeBytes: []int{part.StartByte, part.EndByte},
				SHA256: part.SHA256, Excerpt: part.Text,
			}
			if scenario == "explicit" || scenario == "release" {
				confirmation.Replaces = []string{old.ID}
			}
			if scenario == "release" {
				confirmation.Change = protocol.DecisionRelease
			}
			confirmed := record(protocol.ActorHuman, confirmation)
			after := read()
			if confirmed.EffectiveFrom != input.InputID || len(after.History) != len(before.History)+1 ||
				after.History[len(before.History)-1].ID != candidate.ID {
				t.Fatalf("source or history changed: %+v", after)
			}
			if len(after.UnverifiedGaps) != 0 {
				t.Errorf("a later confirmation must resolve the proposal even with a turn-one quote: %+v", after.UnverifiedGaps)
			}
			want := confirmed.ID
			if scenario == "implicit" {
				want = old.ID
			}
			if scenario == "release" {
				if len(after.ActiveDecisions) != 0 {
					t.Errorf("released decision still active: %+v", after.ActiveDecisions)
				}
			} else if len(after.ActiveDecisions) != 1 || after.ActiveDecisions[0].ID != want {
				t.Errorf("expected active %s, got %+v", want, after.ActiveDecisions)
			}
			if len(confirmation.Replaces) > 0 && (len(after.SupersededIDs) != 1 || after.SupersededIDs[0] != old.ID) {
				t.Errorf("wrong superseded IDs: %v", after.SupersededIDs)
			}
			next := record(protocol.ActorAgent, req)
			if gaps := read().UnverifiedGaps; len(gaps) != 1 || gaps[0].ID != next.ID {
				t.Errorf("new proposal lost: %+v", gaps)
			}
		})
	}
}

func TestQuotedReplacementChainPreservesOtherScopes(t *testing.T) {
	t.Parallel()
	rule := func(id string, seq int64, input string, replaces ...string) protocol.ContextDecision {
		return protocol.ContextDecision{
			ID: id, TaskID: "reader", RuleID: "position", Scope: protocol.ContextDecisionScope{Condition: "mobile"},
			Change: protocol.DecisionReplace, Authority: protocol.AuthorityConfirmedHuman,
			RecordedSeq: seq, EffectiveFrom: input, Replaces: replaces,
		}
	}
	original := rule("original", 6, "")
	current := rule("current", 8, "")
	baseline := rule("baseline", 9, "")
	baseline.Scope.Condition = ""
	first := rule("first", 10, "newer-input", current.ID)
	second := rule("second", 11, "older-input", first.ID, baseline.ID)
	orders := map[string]decisionInputOrder{
		"older-input": {AnchorEventSeq: 2}, "newer-input": {AnchorEventSeq: 4},
	}
	active, _, superseded := resolveContextDecisionsWithOrder(
		[]protocol.ContextDecision{second, original, baseline, first, current}, orders)
	if len(active) != 2 || active[0].ID != second.ID || active[1].ID != baseline.ID ||
		!slices.Equal(superseded, []string{original.ID, current.ID, first.ID}) {
		t.Fatalf("unexpected chain resolution: active=%+v superseded=%v", active, superseded)
	}
}

func TestResolveContextDecisions_ScopedReplacesPreservesUntouchedBaselineAndSiblingRules(t *testing.T) {
	t.Parallel()
	st, projID := setupContinuityTestStore(t)
	ctx := context.Background()

	created, err := st.CreateTask(ctx, CreateTaskParams{
		ProjectID: projID,
		Title:     "Scoped Replaces",
		Goal:      "Design navigation across desktop and mobile",
		MachineID: "hub-node",
		ActorKind: protocol.ActorHuman,
	})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	taskID := created.Task.TaskID

	record := func(req protocol.RecordContextDecisionRequest) protocol.ContextDecision {
		t.Helper()
		dec, _, err := st.RecordContextDecision(ctx, RecordContextDecisionParams{
			TaskID:              taskID,
			ActorKind:           protocol.ActorHuman,
			ActorID:             "human",
			ExplicitHumanAction: true,
			Request:             req,
		})
		if err != nil {
			t.Fatalf("RecordContextDecision(%s): %v", req.RuleID, err)
		}
		return dec
	}

	// Baseline + sibling rule + desktop rule
	dBaseline := record(protocol.RecordContextDecisionRequest{
		RuleID: "nav-layout",
		Scope:  protocol.ContextDecisionScope{Artifact: "nav-bar", Condition: ""},
		Change: protocol.DecisionPreserve,
		Effect: protocol.ContextDecisionEffect{Summary: "Keep classic nav baseline"},
	})
	dReview := record(protocol.RecordContextDecisionRequest{
		RuleID: "review-entry",
		Scope:  protocol.ContextDecisionScope{Artifact: "nav-bar", Condition: ""},
		Change: protocol.DecisionPreserve,
		Effect: protocol.ContextDecisionEffect{Summary: "Keep review entry always visible"},
	})
	dDesktopOld := record(protocol.RecordContextDecisionRequest{
		RuleID: "nav-layout",
		Scope:  protocol.ContextDecisionScope{Artifact: "nav-bar", Condition: "desktop"},
		Change: protocol.DecisionPreserve,
		Effect: protocol.ContextDecisionEffect{Summary: "Desktop uses left rail v1"},
	})

	// Scoped mobile exception targeting dBaseline & dReview in replaces MUST NOT revoke baseline or review-entry!
	dMobile := record(protocol.RecordContextDecisionRequest{
		RuleID:   "nav-layout",
		Scope:    protocol.ContextDecisionScope{Artifact: "nav-bar", Condition: "mobile"},
		Change:   protocol.DecisionRestrict,
		Effect:   protocol.ContextDecisionEffect{Summary: "Mobile uses bottom tab bar"},
		Replaces: []string{dBaseline.ID, dReview.ID},
	})

	// Matching desktop replacement MUST supersede dDesktopOld while keeping dBaseline, dReview, dMobile intact!
	dDesktopNew := record(protocol.RecordContextDecisionRequest{
		RuleID:   "nav-layout",
		Scope:    protocol.ContextDecisionScope{Artifact: "nav-bar", Condition: "desktop"},
		Change:   protocol.DecisionReplace,
		Effect:   protocol.ContextDecisionEffect{Summary: "Desktop switches to compact top bar v2"},
		Replaces: []string{dDesktopOld.ID},
	})

	resolved, err := st.GetTaskContextDecisions(ctx, taskID)
	if err != nil {
		t.Fatalf("GetTaskContextDecisions: %v", err)
	}
	activeIDs := map[string]bool{}
	for _, a := range resolved.ActiveDecisions {
		activeIDs[a.ID] = true
	}
	for _, want := range []string{dBaseline.ID, dReview.ID, dMobile.ID, dDesktopNew.ID} {
		if !activeIDs[want] {
			t.Fatalf("expected %s to remain active, active=%+v", want, resolved.ActiveDecisions)
		}
	}
	if activeIDs[dDesktopOld.ID] {
		t.Fatalf("superseded desktop rule %s must be removed from active set", dDesktopOld.ID)
	}
	if len(resolved.SupersededIDs) != 1 || resolved.SupersededIDs[0] != dDesktopOld.ID {
		t.Fatalf("expected only %s superseded, got %+v", dDesktopOld.ID, resolved.SupersededIDs)
	}
	if len(resolved.History) != 5 {
		t.Fatalf("expected append-only history of 5 events, got %d", len(resolved.History))
	}

	// Release mobile exception -> removes dMobile only; baseline, review-entry, desktopNew remain active.
	record(protocol.RecordContextDecisionRequest{
		RuleID: "nav-layout",
		Scope:  protocol.ContextDecisionScope{Artifact: "nav-bar", Condition: "mobile"},
		Change: protocol.DecisionRelease,
		Effect: protocol.ContextDecisionEffect{Summary: "Release mobile-specific restriction"},
	})
	resolved2, err := st.GetTaskContextDecisions(ctx, taskID)
	if err != nil {
		t.Fatalf("GetTaskContextDecisions after release: %v", err)
	}
	activeIDs2 := map[string]bool{}
	for _, a := range resolved2.ActiveDecisions {
		activeIDs2[a.ID] = true
	}
	if activeIDs2[dMobile.ID] {
		t.Fatalf("released mobile rule %s must be removed from active set", dMobile.ID)
	}
	for _, want := range []string{dBaseline.ID, dReview.ID, dDesktopNew.ID} {
		if !activeIDs2[want] {
			t.Fatalf("expected %s active after mobile release", want)
		}
	}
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
	piB, _, err := st.EnqueuePendingInputWithActor(ctx, taskID, protocol.PendingInputFollowup, protocol.PendingSourceHuman, "Queued B future turn", nil, protocol.ActorHuman, "human")
	if err != nil {
		t.Fatalf("enqueue B: %v", err)
	}

	// Attempt to quote unconsumed mutable queued input B -> MUST reject with ErrForbidden!
	_, _, err = st.RecordContextDecision(ctx, RecordContextDecisionParams{
		TaskID:              taskID,
		ActorKind:           protocol.ActorAgent,
		ActorID:             "agent:hub-node",
		ExplicitHumanAction: false,
		Request: protocol.RecordContextDecisionRequest{
			InputID: piB.InputID,
			RuleID:  "premature-quote",
			Change:  protocol.DecisionRestrict,
			Effect:  protocol.ContextDecisionEffect{Summary: "Should fail on unconsumed queue item"},
			Quote: &protocol.ContextDecisionQuote{
				Ref:        "turn/" + piB.InputID,
				RangeBytes: []int{0, len("Queued B future turn")},
				SHA256:     sha256Hex("Queued B future turn"),
			},
		},
	})
	if !errors.Is(err, ErrForbidden) {
		t.Fatalf("expected ErrForbidden when quoting unconsumed mutable queue item B, got %v", err)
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

// R1 #8, #9, #10 + Cleanup E:
// - Outbox context.decision bypass closed (unquoted release downgraded, confirmed rule preserved)
// - Unified raw UTF-8 quote coordinates with --part & strict quote.ref enforcement
// - Sibling ruleId over-revocation blocked & out-of-order effectiveFrom ordering
// - Per-runtime-instance peak usage tracking (fresh session does NOT false-trigger compact_detected)
func TestOutboxDecisionBypassQuoteCoordsOrderingAndPerInstanceUsage(t *testing.T) {
	t.Parallel()
	st, projID := setupContinuityTestStore(t)
	ctx := context.Background()

	mixed := "[System Delta]\n<network_delta>sync</network_delta>\n保留侧栏入口。"
	created, err := st.CreateTask(ctx, CreateTaskParams{
		ProjectID:       projID,
		Title:           "Decision Integrity Task",
		Goal:            mixed,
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

	inputs, err := st.ListTaskContextInputs(ctx, taskID, 10)
	if err != nil || len(inputs) != 1 {
		t.Fatalf("ListTaskContextInputs: len=%d err=%v", len(inputs), err)
	}
	inp1 := inputs[0]
	var humanPt *protocol.ContextInputPart
	for i := range inp1.Parts {
		if inp1.Parts[i].Trusted && inp1.Parts[i].Kind == protocol.InputPartHuman {
			humanPt = &inp1.Parts[i]
			break
		}
	}
	if humanPt == nil || humanPt.StartByte == 0 {
		t.Fatalf("expected non-zero raw StartByte for CJK human part, got %+v", inp1.Parts)
	}

	// #9a: Mismatched quote.ref pointing to another input MUST be rejected with ErrForbidden!
	_, _, err = st.RecordContextDecision(ctx, RecordContextDecisionParams{
		TaskID:              taskID,
		ActorKind:           protocol.ActorAgent,
		ActorID:             "agent:hub-node",
		ExplicitHumanAction: false,
		Request: protocol.RecordContextDecisionRequest{
			InputID: inp1.InputID,
			PartID:  humanPt.PartID,
			RuleID:  "sidebar",
			Scope:   protocol.ContextDecisionScope{Artifact: "nav"},
			Change:  protocol.DecisionPreserve,
			Effect:  protocol.ContextDecisionEffect{Summary: "Mismatch ref"},
			Quote: &protocol.ContextDecisionQuote{
				Ref:        "turn/inp_other_forged",
				RangeBytes: []int{0, len(humanPt.Text)},
				SHA256:     humanPt.SHA256,
			},
		},
	})
	if !errors.Is(err, ErrForbidden) {
		t.Fatalf("mismatched quote.ref MUST return ErrForbidden, got %v", err)
	}

	// #9b: Passing raw UTF-8 offsets [StartByte, EndByte) TOGETHER with PartID MUST succeed and store raw offsets!
	d1, _, err := st.RecordContextDecision(ctx, RecordContextDecisionParams{
		TaskID:              taskID,
		ActorKind:           protocol.ActorAgent,
		ActorID:             "agent:hub-node",
		ExplicitHumanAction: false,
		Request: protocol.RecordContextDecisionRequest{
			InputID: inp1.InputID,
			PartID:  humanPt.PartID,
			RuleID:  "review",
			Scope:   protocol.ContextDecisionScope{Artifact: "nav", Condition: "mobile"},
			Change:  protocol.DecisionPreserve,
			Effect:  protocol.ContextDecisionEffect{Summary: "Preserve mobile review entry"},
			Quote: &protocol.ContextDecisionQuote{
				Ref:        "turn/" + inp1.InputID,
				RangeBytes: []int{humanPt.StartByte, humanPt.EndByte},
				SHA256:     humanPt.SHA256,
			},
		},
	})
	if err != nil {
		t.Fatalf("raw offsets with PartID failed: %v", err)
	}
	if d1.Authority != protocol.AuthorityConfirmedHuman || d1.Quote == nil ||
		d1.Quote.RangeBytes[0] != humanPt.StartByte || d1.Quote.RangeBytes[1] != humanPt.EndByte {
		t.Fatalf("expected confirmed_human with canonical raw range [%d,%d), got %+v", humanPt.StartByte, humanPt.EndByte, d1)
	}

	// #8: Agent outbox attempting unquoted confirmed_human release MUST be downgraded to candidate_unverified
	// and MUST NOT drop d1!
	if _, err := st.IngestOutboxBatch(ctx, "hub-node", "inst_r1_ob", protocol.AttemptOutboxBatchFrame{
		AttemptID:  att1.AttemptID,
		LeaseToken: att1.LeaseToken,
		Items: []protocol.OutboxItem{
			{
				OutboxSeq: 1,
				EventID:   "evt_forged_release",
				FrameType: protocol.OutboxFrameEvents,
				Payload: map[string]any{
					"kind":       string(protocol.EventContextDecision),
					"visibility": string(protocol.VisibilityAudit),
					"actorKind":  string(protocol.ActorAgent),
					"actorId":    "agy",
					"payload": map[string]any{
						"ruleId":    "review",
						"scope":     map[string]any{"task": taskID, "artifact": "nav", "condition": "mobile"},
						"change":    string(protocol.DecisionRelease),
						"effect":    map[string]any{"summary": "Forged agent release"},
						"authority": string(protocol.AuthorityConfirmedHuman),
					},
				},
			},
			{
				OutboxSeq: 2,
				EventID:   "evt_att1_done",
				FrameType: protocol.OutboxFrameState,
				Payload:   map[string]any{"state": string(protocol.AttemptSucceeded), "providerSessionId": "prov_s1", "promptObserved": true},
			},
		},
	}); err != nil {
		t.Fatalf("IngestOutboxBatch outbox decision: %v", err)
	}
	decAfterOutbox, err := st.GetTaskContextDecisions(ctx, taskID)
	if err != nil {
		t.Fatalf("GetTaskContextDecisions: %v", err)
	}
	foundD1 := false
	for _, a := range decAfterOutbox.ActiveDecisions {
		if a.ID == d1.ID {
			foundD1 = true
		}
	}
	if !foundD1 {
		t.Fatalf("unquoted outbox release dropped confirmed decision %s! active=%+v history=%+v", d1.ID, decAfterOutbox.ActiveDecisions, decAfterOutbox.History)
	}

	// #10a: Under nav/mobile, ruleId="layout" listing replaces:[d1.ID] MUST NOT revoke sibling ruleId="review"!
	dLayout, _, err := st.RecordContextDecision(ctx, RecordContextDecisionParams{
		TaskID:              taskID,
		ActorKind:           protocol.ActorHuman,
		ActorID:             "human",
		ExplicitHumanAction: true,
		Request: protocol.RecordContextDecisionRequest{
			RuleID:   "layout",
			Scope:    protocol.ContextDecisionScope{Artifact: "nav", Condition: "mobile"},
			Change:   protocol.DecisionRestrict,
			Effect:   protocol.ContextDecisionEffect{Summary: "Mobile compact layout"},
			Replaces: []string{d1.ID},
		},
	})
	if err != nil {
		t.Fatalf("RecordContextDecision layout: %v", err)
	}
	decSibling, err := st.GetTaskContextDecisions(ctx, taskID)
	if err != nil {
		t.Fatalf("GetTaskContextDecisions sibling: %v", err)
	}
	activeIDs := map[string]bool{}
	for _, a := range decSibling.ActiveDecisions {
		activeIDs[a.ID] = true
	}
	if !activeIDs[d1.ID] || !activeIDs[dLayout.ID] {
		t.Fatalf("R1 #10a: sibling ruleId 'layout' over-revoked 'review' under nav/mobile! active=%+v", decSibling.ActiveDecisions)
	}

	// #10b: Out-of-order effectiveFrom — record decision citing newer input u10 FIRST, then belatedly
	// record decision citing older input u09 -> u10 MUST still win!
	sub2, err := st.SubmitFollowupAtomic(ctx, SubmitFollowupParams{
		TaskID:          taskID,
		Body:            "Turn 2: 改成绿色主题。",
		Mode:            protocol.FollowupModeQueue,
		Source:          protocol.PendingSourceHuman,
		MachineID:       "hub-node",
		Adapter:         protocol.AdapterCodex, // fresh session on codex -> also exercises Cleanup E!
		ActorKind:       protocol.ActorHuman,
		ActorID:         "human",
		InputProvenance: protocol.InputProvenanceHumanDirect,
	})
	if err != nil || sub2.Attempt == nil {
		t.Fatalf("SubmitFollowupAtomic turn 2: %v", err)
	}
	inputs2, _ := st.ListTaskContextInputs(ctx, taskID, 10)
	if len(inputs2) < 2 {
		t.Fatalf("expected >= 2 inputs, got %d", len(inputs2))
	}
	u09 := inputs2[0]
	u10 := inputs2[1]

	dNewerU10, _, err := st.RecordContextDecision(ctx, RecordContextDecisionParams{
		TaskID:              taskID,
		ActorKind:           protocol.ActorHuman,
		ActorID:             "human",
		ExplicitHumanAction: true,
		Request: protocol.RecordContextDecisionRequest{
			InputID:       u10.InputID,
			EffectiveFrom: u10.InputID,
			RuleID:        "theme-color",
			Scope:         protocol.ContextDecisionScope{Artifact: "ui"},
			Change:        protocol.DecisionReplace,
			Effect:        protocol.ContextDecisionEffect{Summary: "GREEN_THEME_U10"},
		},
	})
	if err != nil {
		t.Fatalf("record u10: %v", err)
	}
	_, _, err = st.RecordContextDecision(ctx, RecordContextDecisionParams{
		TaskID:              taskID,
		ActorKind:           protocol.ActorHuman,
		ActorID:             "human",
		ExplicitHumanAction: true,
		Request: protocol.RecordContextDecisionRequest{
			InputID:       u09.InputID,
			EffectiveFrom: u09.InputID,
			RuleID:        "theme-color",
			Scope:         protocol.ContextDecisionScope{Artifact: "ui"},
			Change:        protocol.DecisionPreserve,
			Effect:        protocol.ContextDecisionEffect{Summary: "OLD_BLUE_THEME_U09"},
		},
	})
	if err != nil {
		t.Fatalf("record late u09: %v", err)
	}
	decOrdered, err := st.GetTaskContextDecisions(ctx, taskID)
	if err != nil {
		t.Fatalf("GetTaskContextDecisions ordered: %v", err)
	}
	var gotTheme string
	for _, a := range decOrdered.ActiveDecisions {
		if a.RuleID == "theme-color" {
			gotTheme = a.Effect.Summary
		}
	}
	if gotTheme != dNewerU10.Effect.Summary {
		t.Fatalf("R1 #10b: late decision citing older input u09 overwrote newer u10! got %q want %q", gotTheme, dNewerU10.Effect.Summary)
	}

	// Cleanup E: Per-runtime-instance peak usage tracking.
	// Session 1 (att1) reaches 220K -> fresh Session 2 (sub2.Attempt) reports 30K -> MUST NOT false-trigger compact_detected!
	if degraded, evs, err := st.RecordTaskUsageSamplesForContinuity(ctx, taskID, att1.AttemptID, []UsageSample{{Used: 220_000, Size: 1_000_000}}); err != nil || degraded || len(evs) != 0 {
		t.Fatalf("att1 peak 220K: degraded=%v evs=%d err=%v", degraded, len(evs), err)
	}
	if degraded, evs, err := st.RecordTaskUsageSamplesForContinuity(ctx, taskID, sub2.Attempt.AttemptID, []UsageSample{{Used: 30_000, Size: 1_000_000}}); err != nil || degraded || len(evs) != 0 {
		t.Fatalf("Cleanup E: fresh session 30K after old session 220K MUST NOT false-trigger compact_detected! degraded=%v evs=%d err=%v", degraded, len(evs), err)
	}
	// Now within SAME Session 2: climb to 180K then drop to 50K -> MUST detect native compact!
	if degraded, evs, err := st.RecordTaskUsageSamplesForContinuity(ctx, taskID, sub2.Attempt.AttemptID, []UsageSample{
		{Used: 180_000, Size: 1_000_000},
		{Used: 50_000, Size: 1_000_000},
	}); err != nil || !degraded || len(evs) != 1 {
		t.Fatalf("same-instance drop 180K->50K should detect compact: degraded=%v evs=%d err=%v", degraded, len(evs), err)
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

	// Finish Attempt 1 and dispatch the PA-edited queued item -> STILL non-human & unquotable as confirmed_human!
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

	// Attempt to quote the dispatched PA-edited input as confirmed_human -> MUST return ErrForbidden!
	_, _, err = st.RecordContextDecision(ctx, RecordContextDecisionParams{
		TaskID:              taskID,
		ActorKind:           protocol.ActorAgent,
		ActorID:             "agent:hub-node",
		ExplicitHumanAction: false,
		Request: protocol.RecordContextDecisionRequest{
			InputID: pi.InputID,
			RuleID:  "forged-pa-edit-quote",
			Change:  protocol.DecisionRestrict,
			Effect:  protocol.ContextDecisionEffect{Summary: "Must fail"},
			Quote: &protocol.ContextDecisionQuote{
				Ref:        "turn/" + pi.InputID,
				RangeBytes: []int{0, len("PA overwritten text")},
				SHA256:     sha256Hex("PA overwritten text"),
			},
		},
	})
	if !errors.Is(err, ErrForbidden) {
		t.Fatalf("quoting PA-edited input MUST return ErrForbidden, got %v", err)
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

// R2 #5, #6a, #7a, #7b:
// - #5: Late outbox (late_history) context.decision frame MUST be forced candidate_unverified (write + read defense).
// - #6a: Empty quote.ref when req.Quote != nil MUST be rejected with ErrForbidden even if req.InputID is set.
// - #7a: Input-bound decision MUST NOT claim a different EffectiveFrom (e.g. u10 while quoting u09).
// - #7b: Standalone ResolveContextDecisions MUST use strictly transitive ordering (no cycle on [Au10, B, Au09]).
func TestLateOutboxDecisionBypassQuoteRefRequiredAndEffectiveFromTransitivity(t *testing.T) {
	t.Parallel()
	st, projID := setupContinuityTestStore(t)
	ctx := context.Background()

	goalText := "保留侧栏入口。"
	created, err := st.CreateTask(ctx, CreateTaskParams{
		ProjectID:       projID,
		Title:           "R2 Decision Security",
		Goal:            goalText,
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
	inputs1, _ := st.ListTaskContextInputs(ctx, taskID, 10)
	u09 := inputs1[0]

	// Record confirmed rule keep-sidebar
	dKeep, _, err := st.RecordContextDecision(ctx, RecordContextDecisionParams{
		TaskID:              taskID,
		ActorKind:           protocol.ActorHuman,
		ActorID:             "human",
		ExplicitHumanAction: true,
		Request: protocol.RecordContextDecisionRequest{
			InputID: u09.InputID,
			RuleID:  "keep-sidebar",
			Scope:   protocol.ContextDecisionScope{Artifact: "nav"},
			Change:  protocol.DecisionPreserve,
			Effect:  protocol.ContextDecisionEffect{Summary: "Preserve sidebar"},
		},
	})
	if err != nil {
		t.Fatalf("record keep-sidebar: %v", err)
	}

	// #6a: Quote with empty Ref:"" MUST be rejected even when InputID is valid!
	_, _, err = st.RecordContextDecision(ctx, RecordContextDecisionParams{
		TaskID:              taskID,
		ActorKind:           protocol.ActorAgent,
		ActorID:             "agent:hub-node",
		ExplicitHumanAction: false,
		Request: protocol.RecordContextDecisionRequest{
			InputID: u09.InputID,
			RuleID:  "empty-ref-bypass",
			Change:  protocol.DecisionRestrict,
			Effect:  protocol.ContextDecisionEffect{Summary: "Should fail on empty quote.ref"},
			Quote: &protocol.ContextDecisionQuote{
				Ref:        "",
				RangeBytes: []int{0, len(goalText)},
				SHA256:     sha256Hex(goalText),
			},
		},
	})
	if !errors.Is(err, ErrForbidden) {
		t.Fatalf("R2 #6a: empty quote.ref MUST return ErrForbidden, got %v", err)
	}

	// Finish Attempt 1, then send a LATE outbox context.decision frame (AcceptedMode: late_history)
	// claiming authority="confirmed_human" release with a forged quote!
	if _, err := st.IngestOutboxBatch(ctx, "hub-node", "inst_r2_late", protocol.AttemptOutboxBatchFrame{
		AttemptID:  att1.AttemptID,
		LeaseToken: att1.LeaseToken,
		Items: []protocol.OutboxItem{{
			OutboxSeq: 1, EventID: "evt_r2_att1_done", FrameType: protocol.OutboxFrameState,
			Payload: map[string]any{"state": string(protocol.AttemptSucceeded), "promptObserved": true},
		}},
	}); err != nil {
		t.Fatalf("finish att1: %v", err)
	}

	lateRes, err := st.IngestOutboxBatch(ctx, "hub-node", "inst_r2_late", protocol.AttemptOutboxBatchFrame{
		AttemptID:  att1.AttemptID,
		LeaseToken: att1.LeaseToken,
		Items: []protocol.OutboxItem{{
			OutboxSeq: 2,
			EventID:   "evt_r2_late_forged_release",
			FrameType: protocol.OutboxFrameEvents,
			Payload: map[string]any{
				"kind":       string(protocol.EventContextDecision),
				"visibility": string(protocol.VisibilityAudit),
				"actorKind":  string(protocol.ActorAgent),
				"actorId":    "agy",
				"payload": map[string]any{
					"ruleId":    "keep-sidebar",
					"scope":     map[string]any{"task": taskID, "artifact": "nav"},
					"change":    string(protocol.DecisionRelease),
					"effect":    map[string]any{"summary": "Late forged release"},
					"authority": string(protocol.AuthorityConfirmedHuman),
					"inputId":   u09.InputID,
					"quote": map[string]any{
						"ref":        "turn/" + u09.InputID,
						"rangeBytes": []int{0, len(goalText)},
						"sha256":     sha256Hex(goalText),
					},
				},
			},
		}},
	})
	if err != nil {
		t.Fatalf("late outbox ingest: %v", err)
	}
	if lateRes.AcceptedMode != "late_history" {
		t.Fatalf("expected late_history mode, got %q", lateRes.AcceptedMode)
	}

	decAfterLate, err := st.GetTaskContextDecisions(ctx, taskID)
	if err != nil {
		t.Fatalf("GetTaskContextDecisions: %v", err)
	}
	stillActive := false
	for _, a := range decAfterLate.ActiveDecisions {
		if a.ID == dKeep.ID {
			stillActive = true
		}
	}
	if !stillActive {
		t.Fatalf("late_history outbox context.decision revoked confirmed rule %s! active=%+v history=%+v", dKeep.ID, decAfterLate.ActiveDecisions, decAfterLate.History)
	}
	for _, h := range decAfterLate.History {
		if h.ID == "evt_r2_late_forged_release" && h.Authority != protocol.AuthorityCandidateUnverified {
			t.Fatalf("late outbox decision must be candidate_unverified, got %s", h.Authority)
		}
	}

	// #7a: Create Turn 2 (u10); quoting u09 while forging EffectiveFrom=u10 MUST be rejected!
	sub2, err := st.SubmitFollowupAtomic(ctx, SubmitFollowupParams{
		TaskID:          taskID,
		Body:            "第二轮：允许隐藏侧栏。",
		Mode:            protocol.FollowupModeQueue,
		Source:          protocol.PendingSourceHuman,
		MachineID:       "hub-node",
		Adapter:         protocol.AdapterAgy,
		ActorKind:       protocol.ActorHuman,
		ActorID:         "human",
		InputProvenance: protocol.InputProvenanceHumanDirect,
	})
	if err != nil || sub2.Attempt == nil {
		t.Fatalf("SubmitFollowupAtomic u10: %v", err)
	}
	inputs2, _ := st.ListTaskContextInputs(ctx, taskID, 10)
	u10 := inputs2[len(inputs2)-1]

	_, _, err = st.RecordContextDecision(ctx, RecordContextDecisionParams{
		TaskID:              taskID,
		ActorKind:           protocol.ActorAgent,
		ActorID:             "agent:hub-node",
		ExplicitHumanAction: false,
		Request: protocol.RecordContextDecisionRequest{
			InputID:       u09.InputID,
			EffectiveFrom: u10.InputID,
			RuleID:        "keep-sidebar",
			Scope:         protocol.ContextDecisionScope{Artifact: "nav"},
			Change:        protocol.DecisionPreserve,
			Effect:        protocol.ContextDecisionEffect{Summary: "Backdated forged effectiveFrom"},
			Quote: &protocol.ContextDecisionQuote{
				Ref:        "turn/" + u09.InputID,
				RangeBytes: []int{0, len(goalText)},
				SHA256:     sha256Hex(goalText),
			},
		},
	})
	if !errors.Is(err, ErrForbidden) {
		t.Fatalf("R2 #7a: mismatched effectiveFrom vs verified quote inputId MUST return ErrForbidden, got %v", err)
	}

	// #7b: Strictly transitive standalone ResolveContextDecisions on [Au10(seq=1), B(seq=2), Au09(seq=3)]!
	dAu10 := protocol.ContextDecision{
		ID: "dec_u10", TaskID: taskID, RuleID: "theme",
		Scope: protocol.ContextDecisionScope{Artifact: "ui"}, Change: protocol.DecisionReplace,
		Effect: protocol.ContextDecisionEffect{Summary: "THEME_U10"}, EffectiveFrom: "u10",
		RecordedSeq: 1, Authority: protocol.AuthorityConfirmedHuman,
	}
	dB := protocol.ContextDecision{
		ID: "dec_b", TaskID: taskID, RuleID: "other-rule",
		Scope: protocol.ContextDecisionScope{Artifact: "api"}, Change: protocol.DecisionPreserve,
		Effect: protocol.ContextDecisionEffect{Summary: "OTHER_B"}, EffectiveFrom: "",
		RecordedSeq: 2, Authority: protocol.AuthorityConfirmedHuman,
	}
	dAu09 := protocol.ContextDecision{
		ID: "dec_u09", TaskID: taskID, RuleID: "theme",
		Scope: protocol.ContextDecisionScope{Artifact: "ui"}, Change: protocol.DecisionPreserve,
		Effect: protocol.ContextDecisionEffect{Summary: "THEME_U09"}, EffectiveFrom: "u09",
		RecordedSeq: 3, Authority: protocol.AuthorityConfirmedHuman,
	}
	// Test all 6 permutations of [dAu10, dB, dAu09] -> THEME_U10 MUST ALWAYS win!
	perms := [][]protocol.ContextDecision{
		{dAu10, dB, dAu09},
		{dAu10, dAu09, dB},
		{dB, dAu10, dAu09},
		{dB, dAu09, dAu10},
		{dAu09, dAu10, dB},
		{dAu09, dB, dAu10},
	}
	for pi, perm := range perms {
		active, _, _ := ResolveContextDecisions(perm)
		gotTheme := ""
		for _, a := range active {
			if a.RuleID == "theme" {
				gotTheme = a.Effect.Summary
			}
		}
		if gotTheme != "THEME_U10" {
			t.Fatalf("R2 #7b: permutation %d produced non-transitive winner %q (want THEME_U10); active=%+v", pi, gotTheme, active)
		}
	}
	// Also verify an unanchored override recorded at seq=5 AFTER u09(seq=1) still beats u09!
	dU09Early := dAu09
	dU09Early.RecordedSeq = 1
	dLateHumanOverride := protocol.ContextDecision{
		ID: "dec_override", TaskID: taskID, RuleID: "theme",
		Scope: protocol.ContextDecisionScope{Artifact: "ui"}, Change: protocol.DecisionReplace,
		Effect: protocol.ContextDecisionEffect{Summary: "LATE_HUMAN_OVERRIDE"}, EffectiveFrom: "",
		RecordedSeq: 5, Authority: protocol.AuthorityConfirmedHuman,
	}
	active2, _, _ := ResolveContextDecisions([]protocol.ContextDecision{dU09Early, dLateHumanOverride})
	if len(active2) != 1 || active2[0].Effect.Summary != "LATE_HUMAN_OVERRIDE" {
		t.Fatalf("R2 #7b: expected unanchored seq=5 override to beat u09(seq=1), got %+v", active2)
	}
}
