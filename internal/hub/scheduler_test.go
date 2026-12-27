package hub

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

func TestSystemPromptRemainsSessionStableAcrossAttemptsAndModes(t *testing.T) {
	t.Parallel()
	for _, project := range []string{protocol.PAProjectID, protocol.ScratchProjectID, "demo-app", "folder"} {
		t.Run(project, func(t *testing.T) {
			baseline := buildOrbitSystemPromptAppend("task", project, project == "folder", "Keep changes local", "", "")
			if strings.Contains(baseline, "attempt=") {
				t.Fatalf("SystemPromptAppend must not embed per-attempt suffix: %s", baseline)
			}
			if !strings.HasSuffix(baseline, "Project Instructions:\nKeep changes local") {
				t.Fatalf("expected SystemPromptAppend to end cleanly with Project Instructions: %s", baseline)
			}
			if got := buildOrbitSystemPromptAppend("task", project, project == "folder", "Keep changes local", "", ""); got != baseline {
				t.Fatalf("SystemPromptAppend was non-deterministic:\nwant:\n%s\ngot:\n%s", baseline, got)
			}
		})
	}
}

func TestPerAttemptPresencePromptContract(t *testing.T) {
	t.Parallel()

	paPrompt := buildOrbitSystemPromptAppend("pa_main", protocol.PAProjectID, false, "", "", "")
	for _, want := range []string{"bus_say", "edit_of", "orbit_spawn_child", "h8o tasks new"} {
		if !strings.Contains(paPrompt, want) {
			t.Fatalf("expected Hebi8 prompt to expose structural identifier %q:\n%s", want, paPrompt)
		}
	}

	topPrompt := buildOrbitSystemPromptAppend("tsk_1", "demo-app", false, "", "", "")
	for _, want := range []string{"bus_say", "bus_read", "orbit_spawn_child"} {
		if !strings.Contains(topPrompt, want) {
			t.Fatalf("expected top-level prompt to expose structural identifier %q:\n%s", want, topPrompt)
		}
	}

	if strings.Contains(topPrompt, "attempt=") || strings.Contains(paPrompt, "attempt=") {
		t.Fatalf("SystemPromptAppend must not include attempt= suffix")
	}
	if paPrompt == topPrompt {
		t.Fatalf("expected distinct SystemPromptAppend contract for PA vs non-PA modes")
	}

	// Verify per-turn interactive surface cue seam and reserve budget across voice / non-voice modes.
	reserve := maxTurnPresenceReserveUnits()
	for _, tc := range []struct {
		mode      string
		voiceMode bool
		wantCue   bool
	}{
		{protocol.TurnPresenceHumanPresent, false, true},
		{protocol.TurnPresenceHebi8Human, false, true},
		{protocol.TurnPresenceHumanPresent, true, false},
		{protocol.TurnPresenceHebi8Human, true, false},
		{protocol.TurnPresenceSubscribedWakeup, false, false},
		{protocol.TurnPresenceUnattended, false, false},
		{protocol.TurnPresenceHebi8Patrol, false, false},
	} {
		cue := buildTurnInteractiveSurfaceCue(tc.mode, tc.voiceMode)
		if (cue != "") != tc.wantCue {
			t.Fatalf("buildTurnInteractiveSurfaceCue(%q, voice=%v) = %q, wantCue=%v", tc.mode, tc.voiceMode, cue, tc.wantCue)
		}
		dir := buildTurnPresenceDirectiveForVoiceMode(tc.mode, tc.voiceMode, "ja-JP")
		if !strings.HasPrefix(dir, "<turn_presence ") || !strings.HasSuffix(dir, "</turn_presence>") {
			t.Fatalf("unbalanced <turn_presence> for mode=%q voice=%v: %s", tc.mode, tc.voiceMode, dir)
		}
		hasUICue := strings.Contains(dir, "{{ui:") && strings.Contains(dir, "orbit-ui") && strings.Contains(dir, "orbit-html")
		if hasUICue != tc.wantCue {
			t.Fatalf("mode=%q voice=%v: hasUICue=%v, want %v (dir=%s)", tc.mode, tc.voiceMode, hasUICue, tc.wantCue, dir)
		}
		if need := EstimateContextUnits(dir+"\n\n") + 1; reserve < need {
			t.Fatalf("maxTurnPresenceReserveUnits()=%d < mode=%q voice=%v need=%d", reserve, tc.mode, tc.voiceMode, need)
		}
	}

	// Verify per-attempt presence classification across triggers and origins.
	cases := []struct {
		name         string
		att          store.AttemptRecord
		parentTaskID string
		wantHuman    bool
	}{
		{
			name: "top-level human initial",
			att: store.AttemptRecord{
				AttemptView: protocol.AttemptView{
					AttemptNo:          1,
					TriggerKind:        protocol.TriggerInitial,
					InitiatorActorKind: protocol.ActorHuman,
				},
			},
			wantHuman: true,
		},
		{
			name: "top-level human followup",
			att: store.AttemptRecord{
				AttemptView: protocol.AttemptView{
					AttemptNo:          2,
					TriggerKind:        protocol.TriggerFollowup,
					InitiatorActorKind: protocol.ActorHuman,
				},
			},
			wantHuman: true,
		},
		{
			name: "bus timer wakeup",
			att: store.AttemptRecord{
				AttemptView: protocol.AttemptView{
					AttemptNo:          2,
					TriggerKind:        protocol.TriggerFollowup,
					InitiatorActorKind: protocol.ActorSystem,
					BusWakeReason:      "timer",
					BusWakeTicketID:    "wt_1",
				},
			},
			wantHuman: false,
		},
		{
			name: "child result wakeup",
			att: store.AttemptRecord{
				AttemptView: protocol.AttemptView{
					AttemptNo:          2,
					TriggerKind:        protocol.TriggerChildResult,
					InitiatorActorKind: protocol.ActorSystem,
				},
			},
			wantHuman: false,
		},
		{
			name: "delegated child initial run",
			att: store.AttemptRecord{
				AttemptView: protocol.AttemptView{
					AttemptNo:          1,
					TriggerKind:        protocol.TriggerInitial,
					InitiatorActorKind: protocol.ActorAgent,
				},
			},
			parentTaskID: "tsk_parent",
			wantHuman:    false,
		},
		{
			name: "human directly follows up in child session",
			att: store.AttemptRecord{
				AttemptView: protocol.AttemptView{
					AttemptNo:          2,
					TriggerKind:        protocol.TriggerFollowup,
					InitiatorActorKind: protocol.ActorHuman,
				},
			},
			parentTaskID: "tsk_parent",
			wantHuman:    true,
		},
		{
			name: "sibling delegated followup in child session",
			att: store.AttemptRecord{
				AttemptView: protocol.AttemptView{
					AttemptNo:           2,
					TriggerKind:         protocol.TriggerFollowup,
					InitiatorActorKind:  protocol.ActorAgent,
					DelegatedFromTaskID: "tsk_sibling",
				},
			},
			parentTaskID: "tsk_parent",
			wantHuman:    false,
		},
	}
	for _, tc := range cases {
		if got := isHumanPresentAttempt(tc.att, tc.parentTaskID); got != tc.wantHuman {
			t.Fatalf("%s: isHumanPresentAttempt=%v, want %v", tc.name, got, tc.wantHuman)
		}
	}
}

func TestDispatchFrameSwitchesSystemPromptPerAttemptPresence(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	tmpDir := t.TempDir()
	dataDir := filepath.Join(tmpDir, "data")
	cfgDir := filepath.Join(tmpDir, "config")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfgDir, "machines.yaml"), []byte(`schemaVersion: 1
machines:
  hub-node:
    displayName: Hub Node
    transport: local_ws
    capabilities: [primary-dev]
`), 0o600); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(ctx, filepath.Join(dataDir, "orbit.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	hubCfg := protocol.DefaultHubConfig()
	hubCfg.DataDir = dataDir
	hubCfg.ConfigDir = cfgDir
	hubCfg.DevOpen = true
	srv, err := NewServer(ctx, ServerOptions{HubConfig: hubCfg, Store: st})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Shutdown()

	scratchProj, err := st.GetProject(ctx, protocol.ScratchProjectID)
	if err != nil {
		t.Fatal(err)
	}
	paProj, err := st.GetProject(ctx, protocol.PAProjectID)
	if err != nil {
		t.Fatal(err)
	}

	assertTrailingTurnPresence := func(t *testing.T, label, fullPrompt, userText, wantMode string) {
		t.Helper()
		openTag := `<turn_presence mode="` + wantMode + `">`
		tpIdx := strings.LastIndex(fullPrompt, openTag)
		if tpIdx < 0 || !strings.HasSuffix(fullPrompt, `</turn_presence>`) {
			t.Fatalf("%s: expected trailing balanced %s...</turn_presence>, got:\n%s", label, openTag, fullPrompt)
		}
		if strings.Count(fullPrompt, "<turn_presence") != 1 {
			t.Fatalf("%s: expected exactly one <turn_presence> directive, got:\n%s", label, fullPrompt)
		}
		userIdx := strings.Index(fullPrompt, userText)
		if userIdx < 0 || !(userIdx+len(userText) <= tpIdx) {
			t.Fatalf("%s: expected <turn_presence> trailing AFTER user text %q (userIdx=%d, tpIdx=%d):\n%s", label, userText, userIdx, tpIdx, fullPrompt)
		}
	}

	// 1. Human-initiated initial turn -> Human Present trailing directive.
	humanGoal := "Compare two caching designs"
	humanTask, err := st.CreateTask(ctx, store.CreateTaskParams{
		ProjectID:     protocol.ScratchProjectID,
		Goal:          humanGoal,
		MachineID:     "hub-node",
		Adapter:       protocol.AdapterAgy,
		CreatedBy:     protocol.TaskCreatedByHuman,
		ActorKind:     protocol.ActorHuman,
		CreateAttempt: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	dfHuman, err := srv.buildAttemptDispatchFrame(ctx, *humanTask.Attempt, scratchProj, protocol.ProjectAnchorConfig{}, "", 0, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(dfHuman.SystemPromptAppend, "attempt=") {
		t.Fatalf("SystemPromptAppend must not include attempt= suffix, got:\n%s", dfHuman.SystemPromptAppend)
	}
	assertTrailingTurnPresence(t, "dfHuman.Prompt", dfHuman.Prompt, humanGoal, protocol.TurnPresenceHumanPresent)
	if !strings.Contains(dfHuman.Prompt, "orbit-html") {
		t.Fatalf("expected non-voice human_present trailing directive to include compact UI cue, got:\n%s", dfHuman.Prompt)
	}

	// 1b. VoiceMode toggle on the same session MUST keep SystemPromptAppend identical while switching trailing <turn_presence>.
	voiceAtt := *humanTask.Attempt
	voiceAtt.AttemptID = "att_voice_check"
	voiceAtt.VoiceMode = true
	dfVoice, err := srv.buildAttemptDispatchFrame(ctx, voiceAtt, scratchProj, protocol.ProjectAnchorConfig{}, "", 0, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if dfVoice.SystemPromptAppend != dfHuman.SystemPromptAppend {
		t.Fatalf("expected session-stable SystemPromptAppend across voiceMode toggle:\nnon-voice:\n%s\nvoice:\n%s", dfHuman.SystemPromptAppend, dfVoice.SystemPromptAppend)
	}
	assertTrailingTurnPresence(t, "dfVoice.Prompt", dfVoice.Prompt, humanGoal, protocol.TurnPresenceHumanPresent)
	if strings.Contains(dfVoice.Prompt, "orbit-html") {
		t.Fatalf("voice-mode <turn_presence> must not include non-voice UI cue, got:\n%s", dfVoice.Prompt)
	}

	// 2. Bus timer wakeup on the same subscribed session (with existing providerSessionId for reuse & fallback recovery) ->
	//    identical SystemPromptAppend, trailing subscribed_wakeup directive in BOTH Prompt and FallbackFreshPrompt.
	if err := srv.failUndispatchedAttemptDetached(ctx, humanTask.Attempt.AttemptID, "TEST_DONE", "done"); err != nil {
		t.Fatal(err)
	}
	wakeMsg := "[Bus Wakeup · timer]\nCheck build status"
	_, wakeAtt, _, err := st.CreateNextAttempt(ctx, store.CreateNextAttemptParams{
		TaskID:      humanTask.Task.TaskID,
		MachineID:   "hub-node",
		Adapter:     protocol.AdapterAgy,
		TriggerKind: protocol.TriggerFollowup,
		Prompt:      wakeMsg,
		TriggerPayload: map[string]any{
			"busWakeReason":   "timer",
			"busWakeTicketId": "wt_sched_1",
		},
		ActorKind: protocol.ActorSystem,
		ActorID:   "bus:timer",
	})
	if err != nil {
		t.Fatal(err)
	}
	wakeAtt.ProviderSessionID = "prov_reuse_1"
	dfWake, err := srv.buildAttemptDispatchFrame(ctx, wakeAtt, scratchProj, protocol.ProjectAnchorConfig{}, "", 0, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if dfWake.SystemPromptAppend != dfHuman.SystemPromptAppend {
		t.Fatalf("expected session-stable SystemPromptAppend on subscribed wakeup vs human initial turn:\nwake:\n%s\nhuman:\n%s", dfWake.SystemPromptAppend, dfHuman.SystemPromptAppend)
	}
	assertTrailingTurnPresence(t, "dfWake.Prompt", dfWake.Prompt, wakeMsg, protocol.TurnPresenceSubscribedWakeup)
	assertTrailingTurnPresence(t, "dfWake.FallbackFreshPrompt", dfWake.FallbackFreshPrompt, wakeMsg, protocol.TurnPresenceSubscribedWakeup)

	// 2b. Once muted (humanSubscribed=false), a bus timer wakeup falls back to Unattended in BOTH Prompt and FallbackFreshPrompt
	//     while SystemPromptAppend remains strictly identical.
	if _, _, err := st.SetTaskHumanSubscription(ctx, humanTask.Task.TaskID, false, "owner"); err != nil {
		t.Fatal(err)
	}
	dfMutedWake, err := srv.buildAttemptDispatchFrame(ctx, wakeAtt, scratchProj, protocol.ProjectAnchorConfig{}, "", 0, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if dfMutedWake.SystemPromptAppend != dfWake.SystemPromptAppend || dfMutedWake.SystemPromptAppend != dfHuman.SystemPromptAppend {
		t.Fatalf("expected session-stable SystemPromptAppend on muted unattended wakeup")
	}
	assertTrailingTurnPresence(t, "dfMutedWake.Prompt", dfMutedWake.Prompt, wakeMsg, protocol.TurnPresenceUnattended)
	assertTrailingTurnPresence(t, "dfMutedWake.FallbackFreshPrompt", dfMutedWake.FallbackFreshPrompt, wakeMsg, protocol.TurnPresenceUnattended)

	// 3. Leading slash command (/compact) must NEVER attach <turn_presence>.
	if err := srv.failUndispatchedAttemptDetached(ctx, wakeAtt.AttemptID, "TEST_DONE", "done"); err != nil {
		t.Fatal(err)
	}
	_, slashAtt, _, err := st.CreateNextAttempt(ctx, store.CreateNextAttemptParams{
		TaskID:      humanTask.Task.TaskID,
		MachineID:   "hub-node",
		Adapter:     protocol.AdapterAgy,
		TriggerKind: protocol.TriggerFollowup,
		Prompt:      "/compact",
		ActorKind:   protocol.ActorHuman,
		ActorID:     "owner",
	})
	if err != nil {
		t.Fatal(err)
	}
	dfSlash, err := srv.buildAttemptDispatchFrame(ctx, slashAtt, scratchProj, protocol.ProjectAnchorConfig{}, "", 0, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(strings.TrimSpace(dfSlash.Prompt), "/compact") || strings.Contains(dfSlash.Prompt, "<turn_presence") {
		t.Fatalf("slash command must not attach <turn_presence>, got:\n%s", dfSlash.Prompt)
	}

	// 4. Hebi8 (_pa) human turn vs background patrol turn -> identical SystemPromptAppend, distinct trailing hebi8_human / hebi8_patrol directives.
	paGoal := "Daily check-in"
	paTask, err := st.CreateTask(ctx, store.CreateTaskParams{
		ProjectID:     protocol.PAProjectID,
		Goal:          paGoal,
		MachineID:     "hub-node",
		Adapter:       protocol.AdapterAgy,
		CreatedBy:     protocol.TaskCreatedByHuman,
		ActorKind:     protocol.ActorHuman,
		CreateAttempt: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	dfPA, err := srv.buildAttemptDispatchFrame(ctx, *paTask.Attempt, paProj, protocol.ProjectAnchorConfig{}, "", 0, "", "")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"edit_of", "orbit_spawn_child", "h8o tasks new"} {
		if !strings.Contains(dfPA.SystemPromptAppend, want) {
			t.Fatalf("expected PA SystemPromptAppend to expose %q, got:\n%s", want, dfPA.SystemPromptAppend)
		}
	}
	assertTrailingTurnPresence(t, "dfPA.Prompt", dfPA.Prompt, paGoal, protocol.TurnPresenceHebi8Human)
	const inboundPrefix = `<inbound_message id="`
	inIdx := strings.Index(dfPA.Prompt, inboundPrefix)
	if inIdx < 0 {
		t.Fatalf("expected <inbound_message id=... /> header in PA human Prompt, got:\n%s", dfPA.Prompt)
	}
	inRest := dfPA.Prompt[inIdx+len(inboundPrefix):]
	if endIdx := strings.Index(inRest, `" />`); endIdx <= 0 {
		t.Fatalf("expected balanced self-closing <inbound_message id=\"...\" /> tag in PA human Prompt, got:\n%s", dfPA.Prompt)
	}
	if strings.Contains(paTask.Attempt.PromptText, "<inbound_message") {
		t.Fatalf("attempt.PromptText must never be mutated with <inbound_message>, got:\n%s", paTask.Attempt.PromptText)
	}
	if err := srv.failUndispatchedAttemptDetached(ctx, paTask.Attempt.AttemptID, "TEST_DONE", "done"); err != nil {
		t.Fatal(err)
	}
	paPatrolMsg := "[Bus Wakeup · timer]\nCheck CI silently"
	_, paPatrol, _, err := st.CreateNextAttempt(ctx, store.CreateNextAttemptParams{
		TaskID:      paTask.Task.TaskID,
		MachineID:   "hub-node",
		Adapter:     protocol.AdapterAgy,
		TriggerKind: protocol.TriggerFollowup,
		Prompt:      paPatrolMsg,
		TriggerPayload: map[string]any{
			"busWakeReason":   "timer",
			"busWakeTicketId": "wt_pa_1",
		},
		ActorKind: protocol.ActorSystem,
		ActorID:   "bus:timer",
	})
	if err != nil {
		t.Fatal(err)
	}
	dfPAPatrol, err := srv.buildAttemptDispatchFrame(ctx, paPatrol, paProj, protocol.ProjectAnchorConfig{}, "", 0, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if dfPAPatrol.SystemPromptAppend != dfPA.SystemPromptAppend {
		t.Fatalf("expected session-stable PA SystemPromptAppend across human vs patrol turns")
	}
	assertTrailingTurnPresence(t, "dfPAPatrol.Prompt", dfPAPatrol.Prompt, paPatrolMsg, protocol.TurnPresenceHebi8Patrol)
	if strings.Contains(dfPAPatrol.Prompt, "<inbound_message") {
		t.Fatalf("PA patrol wakeup must not inject <inbound_message>, got:\n%s", dfPAPatrol.Prompt)
	}

	// 4b. PA human turn #2 with a large decorated prefix (e.g. long referenced conversations exceeding the
	//     recovery prefix threshold) MUST preserve <inbound_message id="..." /> before user text and
	//     trailing <turn_presence mode="hebi8_human"> after user text in FallbackFreshPrompt within WorkingViewMaxTotalUnits.
	if err := srv.failUndispatchedAttemptDetached(ctx, paPatrol.AttemptID, "TEST_DONE", "done"); err != nil {
		t.Fatal(err)
	}
	_, paHuman2, _, err := st.CreateNextAttempt(ctx, store.CreateNextAttemptParams{
		TaskID:      paTask.Task.TaskID,
		MachineID:   "hub-node",
		Adapter:     protocol.AdapterAgy,
		TriggerKind: protocol.TriggerFollowup,
		Prompt:      "请综合上面几段长讨论给出结论",
		TriggerPayload: map[string]any{
			"inputId": "inp_pa_fallback_anchor",
		},
		ActorKind: protocol.ActorHuman,
		ActorID:   "owner",
	})
	if err != nil {
		t.Fatal(err)
	}
	paHuman2.ProviderSessionID = "prov_pa_reuse_2"
	hugeRefs := "<referenced_conversations>\n" + strings.Repeat("这是一段用于验证恢复提示预算裁剪的中文长对话记录。\n", 260) + "</referenced_conversations>"
	const wantInbound = `<inbound_message id="inp_pa_fallback_anchor" />`
	decoratedOversized := hugeRefs + "\n\n" + wantInbound + "\n\n" + paHuman2.PromptText
	dfPAFallback, _, _, _, _, err := srv.buildAttemptDispatchFrameWithMeta(ctx, paHuman2, paProj, protocol.ProjectAnchorConfig{}, attemptDispatchMeta{
		promptOverride:     decoratedOversized,
		rawPrompt:          paHuman2.PromptText,
		promptPreDecorated: true,
	}, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(dfPAFallback.Prompt, wantInbound) {
		t.Fatalf("expected normal PA Prompt to retain %s", wantInbound)
	}
	assertTrailingTurnPresence(t, "dfPAFallback.Prompt", dfPAFallback.Prompt, paHuman2.PromptText, protocol.TurnPresenceHebi8Human)
	assertTrailingTurnPresence(t, "dfPAFallback.FallbackFreshPrompt", dfPAFallback.FallbackFreshPrompt, paHuman2.PromptText, protocol.TurnPresenceHebi8Human)
	if !strings.Contains(dfPAFallback.FallbackFreshPrompt, wantInbound) {
		t.Fatalf("expected shrunk FallbackFreshPrompt to retain %s, got:\n%s", wantInbound, dfPAFallback.FallbackFreshPrompt)
	}
	if strings.Index(dfPAFallback.FallbackFreshPrompt, wantInbound) > strings.Index(dfPAFallback.FallbackFreshPrompt, paHuman2.PromptText) {
		t.Fatalf("expected %s before user text in FallbackFreshPrompt, got:\n%s", wantInbound, dfPAFallback.FallbackFreshPrompt)
	}
	if strings.Contains(dfPAFallback.FallbackFreshPrompt, "<referenced_conversations>") {
		t.Fatalf("expected oversized referenced_conversations prefix to be dropped in FallbackFreshPrompt")
	}
	tpIdx := strings.LastIndex(dfPAFallback.FallbackFreshPrompt, `<turn_presence mode="hebi8_human">`)
	withoutTP := strings.TrimSuffix(dfPAFallback.FallbackFreshPrompt[:tpIdx], "\n\n")
	if !strings.HasSuffix(withoutTP, paHuman2.PromptText) {
		t.Fatalf("expected FallbackFreshPrompt user text right before trailing <turn_presence>, got:\n%s", dfPAFallback.FallbackFreshPrompt)
	}
	recoveryOverhead := strings.TrimSuffix(withoutTP, paHuman2.PromptText) + "\n\n" + dfPAFallback.FallbackFreshPrompt[tpIdx:]
	if units := EstimateContextUnits(recoveryOverhead); units > WorkingViewMaxTotalUnits {
		t.Fatalf("FallbackFreshPrompt recovery overhead exceeded budget: %d > %d", units, WorkingViewMaxTotalUnits)
	}

	// 4c. Pre-decorated oversized PA prompt ALREADY carrying a trailing <turn_presence> (same OR
	//     different directive text) MUST still drop oversized prefixes, keep <inbound_message> before
	//     user text, keep trailing <turn_presence> after user text, and stay <= WorkingViewMaxTotalUnits.
	for _, tc := range []struct {
		name      string
		existing  string
		rawHasTP  bool
	}{
		{"identical_trailing", buildTurnPresenceDirectiveForVoiceMode(protocol.TurnPresenceHebi8Human, false, ""), false},
		{"distinct_trailing", `<turn_presence mode="hebi8_human">Pre-decorated trailing directive.</turn_presence>`, false},
		{"raw_also_carries_trailing", `<turn_presence mode="hebi8_human">Pre-decorated trailing directive.</turn_presence>`, true},
	} {
		t.Run("predecorated_oversized/"+tc.name, func(t *testing.T) {
			decoratedWithTP := decoratedOversized + "\n\n" + tc.existing
			rawArg := paHuman2.PromptText
			if tc.rawHasTP {
				rawArg = paHuman2.PromptText + "\n\n" + tc.existing
			}
			dfPre, _, _, _, _, err := srv.buildAttemptDispatchFrameWithMeta(ctx, paHuman2, paProj, protocol.ProjectAnchorConfig{}, attemptDispatchMeta{
				promptOverride:     decoratedWithTP,
				rawPrompt:          rawArg,
				promptPreDecorated: true,
			}, "", "")
			if err != nil {
				t.Fatal(err)
			}
			assertTrailingTurnPresence(t, "dfPre.Prompt", dfPre.Prompt, paHuman2.PromptText, protocol.TurnPresenceHebi8Human)
			assertTrailingTurnPresence(t, "dfPre.FallbackFreshPrompt", dfPre.FallbackFreshPrompt, paHuman2.PromptText, protocol.TurnPresenceHebi8Human)
			if strings.Contains(dfPre.FallbackFreshPrompt, "<referenced_conversations>") {
				t.Fatalf("oversized referenced_conversations leaked into FallbackFreshPrompt:\n%s", dfPre.FallbackFreshPrompt)
			}
			if !strings.Contains(dfPre.FallbackFreshPrompt, wantInbound) {
				t.Fatalf("FallbackFreshPrompt dropped %s:\n%s", wantInbound, dfPre.FallbackFreshPrompt)
			}
			if strings.Index(dfPre.FallbackFreshPrompt, wantInbound) > strings.Index(dfPre.FallbackFreshPrompt, paHuman2.PromptText) {
				t.Fatalf("expected %s before user text in FallbackFreshPrompt:\n%s", wantInbound, dfPre.FallbackFreshPrompt)
			}
			bodyPre, trailPre, okPre := splitTrailingTurnPresence(dfPre.FallbackFreshPrompt)
			if !okPre || !strings.HasSuffix(bodyPre, paHuman2.PromptText) {
				t.Fatalf("unexpected FallbackFreshPrompt trailing split: ok=%v body=%q trail=%q", okPre, bodyPre, trailPre)
			}
			overhead := strings.TrimSuffix(bodyPre, paHuman2.PromptText) + trailPre
			if units := EstimateContextUnits(overhead); units > WorkingViewMaxTotalUnits {
				t.Fatalf("pre-decorated FallbackFreshPrompt overhead exceeded budget: %d > %d", units, WorkingViewMaxTotalUnits)
			}
		})
	}

	// 4d. User prose mentioning or starting with <turn_presence> still receives the trailing directive,
	//     while an already-decorated prompt ending in a complete directive avoids duplicate injection.
	for _, prosePrompt := range []string{
		"Explain how <turn_presence> works in Orbit prompts.",
		"<turn_presence> 是什么？",
		`<turn_presence mode="human_present">example</turn_presence> 是什么？`,
	} {
		dfProse, _, _, _, _, err := srv.buildAttemptDispatchFrameWithMeta(ctx, *humanTask.Attempt, scratchProj, protocol.ProjectAnchorConfig{}, attemptDispatchMeta{
			promptOverride: prosePrompt,
			rawPrompt:      prosePrompt,
		}, "", "")
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(dfProse.Prompt, prosePrompt+"\n\n<turn_presence mode=\"human_present\">") || !strings.HasSuffix(dfProse.Prompt, "</turn_presence>") {
			t.Fatalf("expected trailing <turn_presence> after prose %q, got:\n%s", prosePrompt, dfProse.Prompt)
		}
		dfNoDup, _, _, _, _, err := srv.buildAttemptDispatchFrameWithMeta(ctx, *humanTask.Attempt, scratchProj, protocol.ProjectAnchorConfig{}, attemptDispatchMeta{
			promptOverride:     dfProse.Prompt,
			rawPrompt:          prosePrompt,
			promptPreDecorated: true,
		}, "", "")
		if err != nil {
			t.Fatal(err)
		}
		if dfNoDup.Prompt != dfProse.Prompt {
			t.Fatalf("expected pre-decorated trailing <turn_presence> not to duplicate for %q:\nwant:\n%s\ngot:\n%s", prosePrompt, dfProse.Prompt, dfNoDup.Prompt)
		}
	}
}

func TestResolveOrbitMCPProfileAndDispatchFrame(t *testing.T) {
	t.Parallel()

	cases := []struct {
		projectID     string
		parentTaskID  string
		delegatedRole string
		want          string
	}{
		{protocol.PAProjectID, "", "", "pa"},
		{protocol.PAProjectID, "tsk_p", "reviewer", "reviewer"},
		{protocol.PAProjectID, "tsk_p", "worker", "child"},
		{"demo-app", "", "", "top"},
		{protocol.ScratchProjectID, "", "", "top"},
		{"demo-app", "tsk_p", "", "child"},
		{"demo-app", "tsk_p", "worker", "child"},
		{"demo-app", "tsk_p", "backend", "child"},
		{"demo-app", "tsk_p", "reviewer", "reviewer"},
		{"demo-app", "tsk_p", " Reviewer ", "reviewer"},
		{"demo-app", "tsk_p", "arbiter", "reviewer"},
		{"demo-app", "tsk_p", "researcher", "reviewer"},
		{"demo-app", "tsk_p", "code-reviewer", "reviewer"},
		{"demo-app", "tsk_p", "security_reviewer", "reviewer"},
	}
	for _, tc := range cases {
		if got := resolveOrbitMCPProfile(tc.projectID, tc.parentTaskID, tc.delegatedRole); got != tc.want {
			t.Fatalf("resolveOrbitMCPProfile(%q, %q, %q) = %q, want %q",
				tc.projectID, tc.parentTaskID, tc.delegatedRole, got, tc.want)
		}
	}

	topPrompt := buildOrbitSystemPromptAppend("tsk_1", "demo-app", false, "", "", "")
	if !strings.Contains(topPrompt, "(`orbit_spawn_child`)") {
		t.Fatalf("expected top-level prompt to reference (`orbit_spawn_child`), got:\n%s", topPrompt)
	}
	if strings.Contains(topPrompt, "h8o child spawn") {
		t.Fatalf("top-level prompt must not recommend broken `h8o child spawn` in terminal:\n%s", topPrompt)
	}
	if !strings.Contains(topPrompt, "h8o deliveries diff <deliveryId>") {
		t.Fatalf("expected top-level prompt to mention `h8o deliveries diff <deliveryId>`, got:\n%s", topPrompt)
	}
	for _, want := range []string{"bus_say", "bus_read", "bus_news", "bus_subscribe", "bus_schedule"} {
		if !strings.Contains(topPrompt, want) {
			t.Fatalf("expected top-level prompt to mention %s, got:\n%s", want, topPrompt)
		}
	}

	childPrompt := buildOrbitSystemPromptAppend("tsk_c", "demo-app", false, "", "tsk_p", "worker")
	for _, want := range []string{"orbit_list_children", "orbit_send_child", "orbit_read_child", "bus_say", "bus_read"} {
		if !strings.Contains(childPrompt, want) {
			t.Fatalf("expected child prompt to mention %s, got:\n%s", want, childPrompt)
		}
	}
	for _, forbidden := range []string{"orbit_spawn_child", "bus_news", "bus_subscribe", "bus_schedule"} {
		if strings.Contains(childPrompt, forbidden) {
			t.Fatalf("child prompt must not recommend profile-disabled tool %s:\n%s", forbidden, childPrompt)
		}
	}

	for _, role := range []string{"reviewer", "arbiter", "researcher", "code-reviewer"} {
		revPrompt := buildOrbitSystemPromptAppend("tsk_r", "demo-app", false, "", "tsk_p", role)
		for _, want := range []string{"orbit_list_children", "orbit_read_child", "bus_say", "bus_read"} {
			if !strings.Contains(revPrompt, want) {
				t.Fatalf("expected %s prompt to mention %s, got:\n%s", role, want, revPrompt)
			}
		}
		for _, forbidden := range []string{"orbit_spawn_child", "orbit_send_child", "bus_news", "bus_subscribe", "bus_schedule"} {
			if strings.Contains(revPrompt, forbidden) {
				t.Fatalf("%s prompt must not recommend profile-disabled tool %s:\n%s", role, forbidden, revPrompt)
			}
		}
	}

	paPrompt := buildOrbitSystemPromptAppend("tsk_pa", protocol.PAProjectID, false, "", "", "")
	for _, want := range []string{"bus_say", "bus_read", "bus_news", "bus_subscribe", "bus_schedule"} {
		if !strings.Contains(paPrompt, want) {
			t.Fatalf("expected PA prompt to mention %s, got:\n%s", want, paPrompt)
		}
	}

	ctx := context.Background()
	tmpDir := t.TempDir()
	dataDir := filepath.Join(tmpDir, "data")
	cfgDir := filepath.Join(tmpDir, "config")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfgDir, "machines.yaml"), []byte(`schemaVersion: 1
machines:
  hub-node:
    displayName: Hub Node
    transport: local_ws
    capabilities: [primary-dev]
`), 0o600); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(ctx, filepath.Join(dataDir, "orbit.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	hubCfg := protocol.DefaultHubConfig()
	hubCfg.DataDir = dataDir
	hubCfg.ConfigDir = cfgDir
	hubCfg.DevOpen = true
	srv, err := NewServer(ctx, ServerOptions{HubConfig: hubCfg, Store: st})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Shutdown()

	scratchProj, err := st.GetProject(ctx, protocol.ScratchProjectID)
	if err != nil {
		t.Fatal(err)
	}
	paProj, err := st.GetProject(ctx, protocol.PAProjectID)
	if err != nil {
		t.Fatal(err)
	}
	topTask, err := st.CreateTask(ctx, store.CreateTaskParams{
		ProjectID:     protocol.ScratchProjectID,
		Goal:          "top task",
		MachineID:     "hub-node",
		Adapter:       protocol.AdapterAgy,
		CreatedBy:     protocol.TaskCreatedByHuman,
		ActorKind:     protocol.ActorHuman,
		CreateAttempt: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	paTask, err := st.CreateTask(ctx, store.CreateTaskParams{
		ProjectID:     protocol.PAProjectID,
		Goal:          "pa task",
		MachineID:     "hub-node",
		Adapter:       protocol.AdapterAgy,
		CreatedBy:     protocol.TaskCreatedByHuman,
		ActorKind:     protocol.ActorHuman,
		CreateAttempt: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	dfTop, err := srv.buildAttemptDispatchFrame(ctx, *topTask.Attempt, scratchProj, protocol.ProjectAnchorConfig{}, "", 0, "", "")
	if err != nil || dfTop.MCPProfile != "top" {
		t.Fatalf("expected top MCPProfile, got %q err=%v", dfTop.MCPProfile, err)
	}
	dfChild, err := srv.buildAttemptDispatchFrame(ctx, *topTask.Attempt, scratchProj, protocol.ProjectAnchorConfig{}, "", 0, "tsk_parent", "worker")
	if err != nil || dfChild.MCPProfile != "child" {
		t.Fatalf("expected child MCPProfile, got %q err=%v", dfChild.MCPProfile, err)
	}
	dfRev, err := srv.buildAttemptDispatchFrame(ctx, *topTask.Attempt, scratchProj, protocol.ProjectAnchorConfig{}, "", 0, "tsk_parent", "reviewer")
	if err != nil || dfRev.MCPProfile != "reviewer" {
		t.Fatalf("expected reviewer MCPProfile, got %q err=%v", dfRev.MCPProfile, err)
	}
	dfPA, err := srv.buildAttemptDispatchFrame(ctx, *paTask.Attempt, paProj, protocol.ProjectAnchorConfig{}, "", 0, "", "")
	if err != nil || dfPA.MCPProfile != "pa" {
		t.Fatalf("expected pa MCPProfile, got %q err=%v", dfPA.MCPProfile, err)
	}
}

func TestConversationalUISystemPromptContract(t *testing.T) {
	t.Parallel()

	const maxHintBytes = 650
	if got := len(topLevelConversationalUIHint); got == 0 || got > maxHintBytes {
		t.Fatalf("topLevelConversationalUIHint byte budget out of bounds: got %d, want (0, %d]", got, maxHintBytes)
	}

	requiredTokens := []string{"{{ui:", "```orbit-ui", "```orbit-html", "window.orbit"}
	topCases := []struct {
		name          string
		projectID     string
		isPlainFolder bool
		turnMode      string
	}{
		{name: "pa-human", projectID: protocol.PAProjectID, turnMode: protocol.TurnPresenceHebi8Human},
		{name: "pa-patrol", projectID: protocol.PAProjectID, turnMode: protocol.TurnPresenceHebi8Patrol},
		{name: "scratch-human", projectID: protocol.ScratchProjectID, turnMode: protocol.TurnPresenceHumanPresent},
		{name: "scratch-unattended", projectID: protocol.ScratchProjectID, turnMode: protocol.TurnPresenceUnattended},
		{name: "project-worktree-human", projectID: "demo-app", turnMode: protocol.TurnPresenceHumanPresent},
		{name: "project-worktree-unattended", projectID: "demo-app", turnMode: protocol.TurnPresenceUnattended},
		{name: "project-folder-subscribed", projectID: "demo-app", isPlainFolder: true, turnMode: protocol.TurnPresenceSubscribedWakeup},
	}
	for _, tc := range topCases {
		t.Run("top/"+tc.name, func(t *testing.T) {
			got := buildOrbitSystemPromptAppendForMode(
				"tsk_top", tc.projectID, "att_1", tc.isPlainFolder, "Stay minimal", "", "", tc.turnMode,
			)
			for _, tok := range requiredTokens {
				if !strings.Contains(got, tok) {
					t.Fatalf("top-level prompt missing %q:\n%s", tok, got)
				}
			}
			hintIdx := strings.Index(got, topLevelConversationalUIHint)
			projIdx := strings.Index(got, "Project Instructions:")
			attIdx := strings.LastIndex(got, "\n\nattempt=att_1")
			if hintIdx < 0 || projIdx < 0 || attIdx < 0 || !(hintIdx < projIdx && projIdx < attIdx) {
				t.Fatalf("unexpected ordering (hint=%d, proj=%d, attempt=%d):\n%s", hintIdx, projIdx, attIdx, got)
			}
			if count := strings.Count(got, topLevelConversationalUIHint); count != 1 {
				t.Fatalf("expected topLevelConversationalUIHint exactly once, got %d:\n%s", count, got)
			}
		})
	}

	childCases := []struct {
		name      string
		projectID string
		role      string
		turnMode  string
	}{
		{name: "worker-unattended", projectID: "demo-app", role: "worker", turnMode: protocol.TurnPresenceUnattended},
		{name: "worker-human-takeover", projectID: "demo-app", role: "worker", turnMode: protocol.TurnPresenceHumanPresent},
		{name: "reviewer", projectID: "demo-app", role: "reviewer", turnMode: protocol.TurnPresenceUnattended},
		{name: "arbiter", projectID: "demo-app", role: "arbiter", turnMode: protocol.TurnPresenceUnattended},
		{name: "researcher", projectID: "demo-app", role: "researcher", turnMode: protocol.TurnPresenceUnattended},
		{name: "pa-child-worker", projectID: protocol.PAProjectID, role: "worker", turnMode: protocol.TurnPresenceUnattended},
	}
	forbiddenTokens := []string{"orbit-ui", "orbit-html", "{{ui:", "window.orbit"}
	for _, tc := range childCases {
		t.Run("child/"+tc.name, func(t *testing.T) {
			got := buildOrbitSystemPromptAppendForMode(
				"tsk_child", tc.projectID, "att_1", false, "Stay minimal", "tsk_parent", tc.role, tc.turnMode,
			)
			for _, tok := range forbiddenTokens {
				if strings.Contains(got, tok) {
					t.Fatalf("delegated child prompt (%s) must not contain %q:\n%s", tc.role, tok, got)
				}
			}
		})
	}
}
