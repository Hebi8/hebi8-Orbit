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

func TestPerAttemptPresencePromptContract(t *testing.T) {
	t.Parallel()

	paPrompt := buildOrbitSystemPromptAppend("pa_main", protocol.PAProjectID, false, "", "", "")
	for _, want := range []string{"bus_say", "wait_ms", "edit_of", "orbit_spawn_child", "h8o tasks new", "--watch"} {
		if !strings.Contains(paPrompt, want) {
			t.Fatalf("expected Hebi8 prompt to expose structural identifier %q:\n%s", want, paPrompt)
		}
	}

	topPrompt := buildOrbitSystemPromptAppend("tsk_1", "demo-app", false, "", "", "")
	for _, want := range []string{"delegation depth = 0", "bus_say", "bus_read", "wait_ms", "orbit_spawn_child", "h8o bg run"} {
		if !strings.Contains(topPrompt, want) {
			t.Fatalf("expected top-level prompt to expose structural identifier %q:\n%s", want, topPrompt)
		}
	}
	if strings.Contains(paPrompt, "h8o bg run") {
		t.Fatalf("PA prompt must not include h8o bg run guidance:\n%s", paPrompt)
	}
	childWorkerPrompt := buildOrbitSystemPromptAppend("tsk_c1", "demo-app", false, "", "tsk_1", "worker")
	if strings.Contains(childWorkerPrompt, "delegation depth = 0") {
		t.Fatal("child inherited top-level identity")
	}
	if !strings.Contains(childWorkerPrompt, "h8o bg run") {
		t.Fatalf("child worker prompt should include h8o bg run guidance:\n%s", childWorkerPrompt)
	}
	reviewerPrompt := buildOrbitSystemPromptAppend("tsk_r1", "demo-app", false, "", "tsk_1", "reviewer")
	for _, prompt := range []string{childWorkerPrompt, reviewerPrompt} {
		if !strings.Contains(prompt, "bus_read") || strings.Contains(prompt, "wait_ms") {
			t.Errorf("delegated session must expose bus_read without standby")
		}
	}
	if strings.Contains(reviewerPrompt, "h8o bg run") {
		t.Fatalf("read-only reviewer prompt must NOT include h8o bg run guidance:\n%s", reviewerPrompt)
	}

	if strings.Contains(topPrompt, "attempt=") || strings.Contains(paPrompt, "attempt=") {
		t.Fatalf("SystemPromptAppend must not include attempt= suffix")
	}
	if paPrompt == topPrompt {
		t.Fatalf("expected distinct SystemPromptAppend contract for PA vs non-PA modes")
	}

	// Verify per-turn interactive surface cue seam, unified inner directives, zero Done. in <turn_presence>,
	// and reserve budget across voice / non-voice modes.
	extractTurnPresenceInner := func(dir string) string {
		gt := strings.IndexByte(dir, '>')
		if gt < 0 || !strings.HasSuffix(dir, "</turn_presence>") {
			return ""
		}
		return dir[gt+1 : len(dir)-len("</turn_presence>")]
	}
	for _, voice := range []bool{false, true} {
		for _, lang := range []string{"", "ja-JP"} {
			hp := buildTurnPresenceDirectiveForVoiceMode(protocol.TurnPresenceHumanPresent, voice, lang)
			hh := buildTurnPresenceDirectiveForVoiceMode(protocol.TurnPresenceHebi8Human, voice, lang)
			if extractTurnPresenceInner(hp) != extractTurnPresenceInner(hh) {
				t.Fatalf("human_present and hebi8_human must share exact inner body (voice=%v lang=%q):\nhp=%s\nhh=%s", voice, lang, hp, hh)
			}
		}
	}
	sw := buildTurnPresenceDirectiveForMode(protocol.TurnPresenceSubscribedWakeup)
	pat := buildTurnPresenceDirectiveForMode(protocol.TurnPresenceHebi8Patrol)
	if extractTurnPresenceInner(sw) != extractTurnPresenceInner(pat) {
		t.Fatalf("subscribed_wakeup and hebi8_patrol must share exact inner body:\nsw=%s\npat=%s", sw, pat)
	}

	reserve := maxTurnPresenceReserveUnits()
	if reserve >= WorkingViewMaxTotalUnits/5 {
		t.Fatalf("maxTurnPresenceReserveUnits()=%d too large relative to WorkingViewMaxTotalUnits=%d", reserve, WorkingViewMaxTotalUnits)
	}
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
		if strings.Contains(dir, "Done.") {
			t.Fatalf("<turn_presence> for mode=%q voice=%v must not contain Done.: %s", tc.mode, tc.voiceMode, dir)
		}
		if need := EstimateContextUnits(dir+"\n\n") + 1; reserve < need {
			t.Fatalf("maxTurnPresenceReserveUnits()=%d < mode=%q voice=%v need=%d", reserve, tc.mode, tc.voiceMode, need)
		}
		dirWithUR := withTurnPresenceUserRead(dir, "unread:999999999999,last_seen:"+strings.Repeat("x", 128))
		if need := EstimateContextUnits(dirWithUR+"\n\n") + 1; reserve < need {
			t.Fatalf("maxTurnPresenceReserveUnits()=%d < mode=%q voice=%v with user_read need=%d", reserve, tc.mode, tc.voiceMode, need)
		}
		if _, _, ok := protocol.FindTrailingTurnPresenceBounds(dirWithUR); !ok {
			t.Fatalf("withTurnPresenceUserRead broke FindTrailingTurnPresenceBounds for mode=%q: %s", tc.mode, dirWithUR)
		}
		if specDir := buildVoiceSpeculativeTurnPresenceDirective(tc.mode, "ja-JP"); specDir != "" {
			specWithUR := injectTurnPresenceUserRead("user text\n\n"+specDir, "unread:999999999999,last_seen:&<>\"'"+strings.Repeat("x", 120))
			if strings.Contains(specWithUR, `user_read="unread:999999999999,last_seen:&`) || !strings.Contains(specWithUR, "speculative prefix turn") {
				t.Fatalf("injectTurnPresenceUserRead failed to sanitize '&' or preserve speculative body: %s", specWithUR)
			}
			if _, trailing, ok := splitTrailingTurnPresence(specWithUR); !ok || EstimateContextUnits(strings.TrimSpace(trailing)+"\n\n")+1 > reserve {
				t.Fatalf("maxTurnPresenceReserveUnits()=%d must cover voice speculative directive with user_read", reserve)
			}
		}
		if tc.voiceMode && (tc.mode == protocol.TurnPresenceHumanPresent || tc.mode == protocol.TurnPresenceHebi8Human) {
			if !strings.Contains(dir, "wait_ms=45000") || strings.Contains(dir, "wait_ms=20000") {
				t.Fatalf("voice mode %q directive must expose wait_ms=45000 exclusively: %s", tc.mode, dir)
			}
		} else if tc.mode == protocol.TurnPresenceHumanPresent || tc.mode == protocol.TurnPresenceHebi8Human {
			if !strings.Contains(dir, "wait_ms=20000") || strings.Contains(dir, "wait_ms=45000") {
				t.Fatalf("text human mode %q directive must expose wait_ms=20000 exclusively: %s", tc.mode, dir)
			}
		} else if strings.Contains(dir, "wait_ms=") {
			t.Fatalf("non-interactive mode %q directive must not advertise wait_ms: %s", tc.mode, dir)
		}
	}

	// Verify agy-only runtime Done. guard in buildOrbitSystemPromptAppendForAdapter (never leaked to claude/codex/empty/children).
	for _, projID := range []string{protocol.PAProjectID, protocol.ScratchProjectID, "demo-app"} {
		agyTop := buildOrbitSystemPromptAppendForAdapter("tsk_agy", projID, false, "", "", "", protocol.AdapterAgy)
		if !strings.Contains(agyTop, "Done.") {
			t.Fatalf("expected agy top-level prompt (%s) to carry minimal agy runtime note:\n%s", projID, agyTop)
		}
		for _, nonAgy := range []protocol.Adapter{"", protocol.AdapterClaude, protocol.AdapterCodex} {
			got := buildOrbitSystemPromptAppendForAdapter("tsk_other", projID, false, "", "", "", nonAgy)
			if strings.Contains(got, "Done.") {
				t.Fatalf("non-agy prompt (%s, adapter=%q) must not mention Done.:\n%s", projID, nonAgy, got)
			}
		}
	}
	for _, role := range []string{"worker", "reviewer", "arbiter", "researcher"} {
		childAgy := buildOrbitSystemPromptAppendForAdapter("tsk_child_agy", "demo-app", false, "", "tsk_parent", role, protocol.AdapterAgy)
		if strings.Contains(childAgy, "Done.") {
			t.Fatalf("delegated child (%s) must not carry agy top-level Done. note:\n%s", role, childAgy)
		}
	}

	// Verify GenUI hint budget cap, orbit-ui contract tokens, and child role exclusion (no prose cement).
	const maxHintBytes = 1100
	if got := len(topLevelConversationalUIHint); got == 0 || got > maxHintBytes {
		t.Fatalf("topLevelConversationalUIHint byte budget out of bounds: got %d, want (0, %d]", got, maxHintBytes)
	}
	if strings.Contains(strings.ToLower(topLevelConversationalUIHint), "popout") {
		t.Fatalf("topLevelConversationalUIHint must NOT expose invalid slot=\"popout\"")
	}
	for _, tok := range []string{"seg|switch|checks|slider|input|metric|action", `"info":`, `"type":"seg"`, `"type":"action"`} {
		if !strings.Contains(topLevelConversationalUIHint, tok) {
			t.Fatalf("topLevelConversationalUIHint missing structural token %q:\n%s", tok, topLevelConversationalUIHint)
		}
	}
	for _, role := range []string{"worker", "reviewer", "arbiter", "researcher"} {
		childGot := buildOrbitSystemPromptAppend("tsk_child_ui", "demo-app", false, "", "tsk_parent", role)
		for _, forbidden := range []string{"{{ui:", "```orbit-ui", "```orbit-html"} {
			if strings.Contains(childGot, forbidden) {
				t.Fatalf("delegated child role %q must NOT include GenUI token %q", role, forbidden)
			}
		}
	}

	// Verify subscription & wakeup structural tokens are present within budgets.
	for _, tok := range []string{"bus_news", "unsubscribe", "topic_id"} {
		if !strings.Contains(sw, tok) {
			t.Fatalf("background wakeup directive missing structural token %q:\n%s", tok, sw)
		}
	}
	for _, tok := range []string{`wake_mode="match"`, "severity:urgent|important,release", "h8o bus gate"} {
		if !strings.Contains(topPrompt, tok) || !strings.Contains(paPrompt, tok) {
			t.Fatalf("top/PA prompts missing GitHub subscription token %q", tok)
		}
	}
}

func newLocalHubForTest(t *testing.T, optsFn func(*ServerOptions)) (*Server, *store.Store, string) {
	t.Helper()
	ctx := t.Context()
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
	t.Cleanup(func() { _ = st.Close() })

	hubCfg := protocol.DefaultHubConfig()
	hubCfg.DataDir = dataDir
	hubCfg.ConfigDir = cfgDir
	hubCfg.DevOpen = true
	opts := ServerOptions{HubConfig: hubCfg, Store: st, DisableAutoBus: true}
	if optsFn != nil {
		optsFn(&opts)
	}
	srv, err := NewServer(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Shutdown)
	return srv, st, tmpDir
}

func TestDispatchFrameSwitchesSystemPromptPerAttemptPresence(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	srv, st, _ := newLocalHubForTest(t, nil)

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
	for _, want := range []string{"edit_of", "orbit_spawn_child", "h8o tasks new", "--watch"} {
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
	// 4b-c. Pre-decorated oversized PA prompts (with or without an existing trailing <turn_presence>)
	//       MUST drop oversized prefixes, retain <inbound_message> before user text, keep trailing
	//       <turn_presence> after user text, and stay <= WorkingViewMaxTotalUnits.
	for _, tc := range []struct {
		name     string
		existing string
		rawHasTP bool
	}{
		{"plain_predecorated", "", false},
		{"identical_trailing", buildTurnPresenceDirectiveForVoiceMode(protocol.TurnPresenceHebi8Human, false, ""), false},
		{"distinct_trailing", `<turn_presence mode="hebi8_human">Pre-decorated trailing directive.</turn_presence>`, false},
		{"raw_also_carries_trailing", `<turn_presence mode="hebi8_human">Pre-decorated trailing directive.</turn_presence>`, true},
	} {
		t.Run("predecorated_oversized/"+tc.name, func(t *testing.T) {
			decorated := decoratedOversized
			if tc.existing != "" {
				decorated += "\n\n" + tc.existing
			}
			rawArg := paHuman2.PromptText
			if tc.rawHasTP {
				rawArg += "\n\n" + tc.existing
			}
			dfPre, _, _, _, err := srv.buildAttemptDispatchFrameWithMeta(ctx, paHuman2, paProj, protocol.ProjectAnchorConfig{}, attemptDispatchMeta{
				promptOverride:     decorated,
				rawPrompt:          rawArg,
				promptPreDecorated: true,
			}, "", "")
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(dfPre.Prompt, wantInbound) {
				t.Fatalf("expected normal PA Prompt to retain %s", wantInbound)
			}
			assertTrailingTurnPresence(t, "dfPre.Prompt", dfPre.Prompt, paHuman2.PromptText, protocol.TurnPresenceHebi8Human)
			assertTrailingTurnPresence(t, "dfPre.FallbackFreshPrompt", dfPre.FallbackFreshPrompt, paHuman2.PromptText, protocol.TurnPresenceHebi8Human)
			if strings.Contains(dfPre.FallbackFreshPrompt, "<referenced_conversations>") {
				t.Fatalf("oversized referenced_conversations leaked into FallbackFreshPrompt:\n%s", dfPre.FallbackFreshPrompt)
			}
			if !strings.Contains(dfPre.FallbackFreshPrompt, wantInbound) || strings.Index(dfPre.FallbackFreshPrompt, wantInbound) > strings.Index(dfPre.FallbackFreshPrompt, paHuman2.PromptText) {
				t.Fatalf("expected %s before user text in FallbackFreshPrompt:\n%s", wantInbound, dfPre.FallbackFreshPrompt)
			}
			bodyPre, trailPre, okPre := splitTrailingTurnPresence(dfPre.FallbackFreshPrompt)
			if !okPre || !strings.HasSuffix(bodyPre, paHuman2.PromptText) {
				t.Fatalf("unexpected FallbackFreshPrompt trailing split: ok=%v body=%q trail=%q", okPre, bodyPre, trailPre)
			}
			if units := EstimateContextUnits(strings.TrimSuffix(bodyPre, paHuman2.PromptText) + trailPre); units > WorkingViewMaxTotalUnits {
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
		dfProse, _, _, _, err := srv.buildAttemptDispatchFrameWithMeta(ctx, *humanTask.Attempt, scratchProj, protocol.ProjectAnchorConfig{}, attemptDispatchMeta{
			promptOverride: prosePrompt,
			rawPrompt:      prosePrompt,
		}, "", "")
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(dfProse.Prompt, prosePrompt+"\n\n<turn_presence mode=\"human_present\">") || !strings.HasSuffix(dfProse.Prompt, "</turn_presence>") {
			t.Fatalf("expected trailing <turn_presence> after prose %q, got:\n%s", prosePrompt, dfProse.Prompt)
		}
		dfNoDup, _, _, _, err := srv.buildAttemptDispatchFrameWithMeta(ctx, *humanTask.Attempt, scratchProj, protocol.ProjectAnchorConfig{}, attemptDispatchMeta{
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
	for _, want := range []string{"bus_say", "bus_read", "bus_news", "bus_subscribe", "webhook:", "add_rss", "github:", "cron"} {
		if !strings.Contains(topPrompt, want) {
			t.Fatalf("expected top-level prompt to mention %s, got:\n%s", want, topPrompt)
		}
	}
	if strings.Contains(topPrompt, "`bus_subscribe`, and `bus_schedule`") {
		t.Fatalf("top-level prompt must not promote bus_schedule as a peer primary tool alongside bus_subscribe:\n%s", topPrompt)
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
	for _, want := range []string{"bus_say", "bus_read", "bus_news", "bus_subscribe", "webhook:", "add_rss", "github:", "cron"} {
		if !strings.Contains(paPrompt, want) {
			t.Fatalf("expected PA prompt to mention %s, got:\n%s", want, paPrompt)
		}
	}
	if strings.Contains(paPrompt, "`bus_subscribe`, and `bus_schedule`") {
		t.Fatalf("PA prompt must not promote bus_schedule as a peer primary tool alongside bus_subscribe:\n%s", paPrompt)
	}

	ctx := context.Background()
	srv, st, _ := newLocalHubForTest(t, nil)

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

func TestResolveExecutionRouteAdapterAwareLocations(t *testing.T) {
	t.Parallel()
	srv, _, _ := newLocalHubForTest(t, nil)

	srv.mu.Lock()
	srv.machines.Machines = map[string]protocol.MachineConfig{
		"hub-node": {DisplayName: "Hub", Transport: protocol.TransportLocalWS, Capabilities: []string{"primary-dev"}},
		"mac-node": {DisplayName: "Mac", Transport: protocol.TransportRemoteWS, Capabilities: []string{"primary-dev", "macos-env"}},
		"aux-node": {DisplayName: "Aux", Transport: protocol.TransportRemoteWS, Capabilities: []string{"primary-dev"}},
	}
	srv.mu.Unlock()

	register := func(mid string, adapters ...protocol.Adapter) {
		rc := newRunnerConn(mid, "inst_"+mid, adapters, []string{protocol.RunnerCapAgentsV1}, nil)
		srv.runners.mu.Lock()
		srv.runners.conns[mid] = rc
		srv.runners.mu.Unlock()
	}
	t.Cleanup(func() {
		srv.runners.mu.Lock()
		clear(srv.runners.conns)
		srv.runners.mu.Unlock()
	})
	register("hub-node", protocol.AdapterAgy)
	register("mac-node", protocol.AdapterCodex, protocol.AdapterClaude)
	// aux-node stays offline even though it has a bound location.

	proj := protocol.ProjectView{
		ProjectID:         "demo-app",
		DefaultCapability: "primary-dev",
		Anchors: map[string]protocol.ProjectAnchorConfig{
			"primary-dev": {Machine: "hub-node", RepoPath: "/home/orbit/demo"},
			"macos-env":   {Machine: "mac-node", RepoPath: "/Users/orbit/demo"},
		},
		Parts: []protocol.ProjectPartView{
			{
				PartID: "part_main",
				Name:   "main",
				Kind:   protocol.ProjectPartGit,
				Locations: []protocol.ProjectLocationView{
					{LocationID: "loc_hub", PartID: "part_main", MachineID: "hub-node", AbsPath: "/home/orbit/demo", IsDefault: true},
					{LocationID: "loc_aux", PartID: "part_main", MachineID: "aux-node", AbsPath: "/home/orbit/demo-aux"},
					{LocationID: "loc_mac", PartID: "part_main", MachineID: "mac-node", AbsPath: "/Users/orbit/demo"},
				},
			},
		},
	}

	cases := []struct {
		name        string
		reqCap      string
		reqAdapter  protocol.Adapter
		reqMachine  string
		reqPart     string
		wantMachine string
		wantLoc     string
	}{
		{name: "default_branch_routes_codex_to_connected_mac", reqCap: "", reqAdapter: protocol.AdapterCodex, wantMachine: "mac-node", wantLoc: "loc_mac"},
		{name: "default_cap_routes_claude_to_connected_mac", reqCap: "primary-dev", reqAdapter: protocol.AdapterClaude, wantMachine: "mac-node", wantLoc: "loc_mac"},
		{name: "explicit_part_routes_codex_to_connected_mac", reqCap: "", reqAdapter: protocol.AdapterCodex, reqPart: "part_main", wantMachine: "mac-node", wantLoc: "loc_mac"},
		{name: "default_preferred_when_default_also_has_adapter", reqCap: "", reqAdapter: protocol.AdapterAgy, wantMachine: "hub-node", wantLoc: "loc_hub"},
		{name: "explicit_machine_override_respected", reqCap: "", reqAdapter: protocol.AdapterCodex, reqMachine: "hub-node", wantMachine: "hub-node", wantLoc: "loc_hub"},
		{name: "unmatched_adapter_falls_back_to_default", reqCap: "", reqAdapter: protocol.AdapterPi, wantMachine: "hub-node", wantLoc: "loc_hub"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			route, err := srv.resolveExecutionRouteWithLocation(proj, tc.reqCap, tc.reqAdapter, tc.reqMachine, tc.reqPart, "")
			if err != nil {
				t.Fatalf("resolveExecutionRouteWithLocation failed: %v", err)
			}
			if route.MachineID != tc.wantMachine || route.LocationID != tc.wantLoc {
				t.Fatalf("got (machine=%q, loc=%q), want (%q, %q)", route.MachineID, route.LocationID, tc.wantMachine, tc.wantLoc)
			}
		})
	}

	// When both default and peer advertise codex, IsDefault wins.
	register("hub-node", protocol.AdapterAgy, protocol.AdapterCodex)
	route, err := srv.resolveExecutionRouteWithLocation(proj, "", protocol.AdapterCodex, "", "", "")
	if err != nil || route.MachineID != "hub-node" || route.LocationID != "loc_hub" {
		t.Fatalf("expected IsDefault hub-node when both advertise codex, got (%+v, err=%v)", route, err)
	}
}

func TestBuildAttemptDispatchFrameRawVoicePromptIdempotent(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	srv, st, _ := newLocalHubForTest(t, nil)

	scratchProj, err := st.GetProject(ctx, protocol.ScratchProjectID)
	if err != nil {
		t.Fatal(err)
	}
	audioAtts := []protocol.PromptAttachment{{
		SHA256:    "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		Name:      "voice.wav",
		MimeType:  "audio/wav",
		SizeBytes: 4096,
	}}
	created, err := st.CreateTask(ctx, store.CreateTaskParams{
		ProjectID:     protocol.ScratchProjectID,
		Goal:          "check my pronunciation",
		MachineID:     "hub-node",
		Adapter:       protocol.AdapterAgy,
		CreatedBy:     protocol.TaskCreatedByHuman,
		ActorKind:     protocol.ActorHuman,
		CreateAttempt: true,
		TriggerPayload: map[string]any{
			"prompt":    "check my pronunciation",
			"voiceMode": true,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	att := *created.Attempt
	att.VoiceMode = true
	att.Attachments = audioAtts

	// 1. Queued followup / non-predecorated dispatch gets rawVoiceAudioPromptCue exactly once.
	dfQueued, _, _, _, err := srv.buildAttemptDispatchFrameWithMeta(ctx, att, scratchProj, protocol.ProjectAnchorConfig{}, attemptDispatchMeta{}, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if count := strings.Count(dfQueued.Prompt, rawVoiceAudioPromptCue); count != 1 {
		t.Fatalf("queued voice attempt expected 1 raw voice cue, got %d:\n%s", count, dfQueued.Prompt)
	}

	// 2. Initial createTask (promptPreDecorated=true without cue yet) gets cue once right before raw user prompt.
	preDecorated := "<task_ref id=\"tsk_x\">ctx</task_ref>\n\ncheck my pronunciation"
	dfCreate, _, _, _, err := srv.buildAttemptDispatchFrameWithMeta(ctx, att, scratchProj, protocol.ProjectAnchorConfig{}, attemptDispatchMeta{
		promptOverride:     preDecorated,
		rawPrompt:          "check my pronunciation",
		promptPreDecorated: true,
	}, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if count := strings.Count(dfCreate.Prompt, rawVoiceAudioPromptCue); count != 1 {
		t.Fatalf("createTask voice attempt expected 1 raw voice cue, got %d:\n%s", count, dfCreate.Prompt)
	}
	if !strings.Contains(dfCreate.Prompt, "<task_ref id=\"tsk_x\">ctx</task_ref>\n\n"+rawVoiceAudioPromptCue+"\ncheck my pronunciation") {
		t.Fatalf("expected raw voice cue immediately before user text, got:\n%s", dfCreate.Prompt)
	}

	// 3. Immediate followup (already pre-decorated with rawVoiceAudioPromptCue) must remain idempotent (still 1).
	alreadyCue := decorateRawVoiceAudioPrompt("check my pronunciation", true, audioAtts)
	dfImmediate, _, _, _, err := srv.buildAttemptDispatchFrameWithMeta(ctx, att, scratchProj, protocol.ProjectAnchorConfig{}, attemptDispatchMeta{
		promptOverride:     alreadyCue,
		rawPrompt:          "check my pronunciation",
		promptPreDecorated: true,
	}, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if count := strings.Count(dfImmediate.Prompt, rawVoiceAudioPromptCue); count != 1 {
		t.Fatalf("already-decorated voice attempt must not duplicate cue, got %d:\n%s", count, dfImmediate.Prompt)
	}

	// 4. Non-voice attempt with audio attachment must not inject raw voice cue.
	nonVoice := att
	nonVoice.VoiceMode = false
	dfNonVoice, _, _, _, err := srv.buildAttemptDispatchFrameWithMeta(ctx, nonVoice, scratchProj, protocol.ProjectAnchorConfig{}, attemptDispatchMeta{}, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(dfNonVoice.Prompt, rawVoiceAudioPromptCue) {
		t.Fatalf("non-voice attempt must not include raw voice cue:\n%s", dfNonVoice.Prompt)
	}
}
