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

func TestSystemPromptKeepsAttemptAfterProjectInstructions(t *testing.T) {
	t.Parallel()
	for _, project := range []string{protocol.PAProjectID, protocol.ScratchProjectID, "demo-app", "folder"} {
		for _, humanTurn := range []bool{true, false} {
			t.Run(project, func(t *testing.T) {
				prompt := func(id string) string {
					return buildOrbitSystemPromptAppend("task", project, id, project == "folder", "Keep changes local", "", "", humanTurn)
				}
				prefix, ok := strings.CutSuffix(prompt("att_one"), "attempt=att_one")
				if !ok || !strings.HasSuffix(prefix, "Keep changes local\n\n") || prefix+"attempt=att_two" != prompt("att_two") {
					t.Fatalf("attempt disrupted stable prefix: %s", prompt("att_one"))
				}
			})
		}
	}
}

func TestPerAttemptPresencePromptContract(t *testing.T) {
	t.Parallel()

	paPrompt := buildOrbitSystemPromptAppend("pa_main", protocol.PAProjectID, "att_1", false, "", "", "", true)
	for _, want := range []string{"bus_say", "edit_of", "orbit_spawn_child", "h8o tasks new"} {
		if !strings.Contains(paPrompt, want) {
			t.Fatalf("expected Hebi8 prompt to expose structural identifier %q:\n%s", want, paPrompt)
		}
	}

	humanPrompt := buildOrbitSystemPromptAppend("tsk_1", "demo-app", "att_1", false, "", "", "", true)
	for _, want := range []string{"bus_say", "end=true", "bus_read", "orbit_spawn_child"} {
		if !strings.Contains(humanPrompt, want) {
			t.Fatalf("expected human-present prompt to expose structural identifier %q:\n%s", want, humanPrompt)
		}
	}

	unattendedPrompt := buildOrbitSystemPromptAppend("tsk_1", "demo-app", "att_2", false, "", "", "", false)
	for _, want := range []string{"bus_say", "bus_read", "orbit_spawn_child"} {
		if !strings.Contains(unattendedPrompt, want) {
			t.Fatalf("expected unattended prompt to expose structural identifier %q:\n%s", want, unattendedPrompt)
		}
	}
	stripAttempt := func(s string) string {
		if idx := strings.LastIndex(s, "\n\nattempt="); idx >= 0 {
			return s[:idx]
		}
		return s
	}
	if stripAttempt(humanPrompt) == stripAttempt(unattendedPrompt) {
		t.Fatalf("expected distinct SystemPromptAppend contracts for human_present vs unattended modes")
	}
	if stripAttempt(paPrompt) == stripAttempt(humanPrompt) || stripAttempt(paPrompt) == stripAttempt(unattendedPrompt) {
		t.Fatalf("expected distinct SystemPromptAppend contract for PA vs non-PA modes")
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
		{
			name: "internal rollover renew",
			att: store.AttemptRecord{
				AttemptView: protocol.AttemptView{
					AttemptNo:          3,
					TriggerKind:        protocol.TriggerRolloverRenew,
					InitiatorActorKind: protocol.ActorHuman,
				},
			},
			wantHuman: false,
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

	// 1. Human-initiated initial turn -> Human Present contract.
	humanTask, err := st.CreateTask(ctx, store.CreateTaskParams{
		ProjectID:     protocol.ScratchProjectID,
		Goal:          "Compare two caching designs",
		MachineID:     "hub-node",
		Adapter:       protocol.AdapterAgy,
		CreatedBy:     protocol.TaskCreatedByHuman,
		ActorKind:     protocol.ActorHuman,
		CreateAttempt: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	stripAttemptSuffix := func(s string) string {
		if idx := strings.LastIndex(s, "\n\nattempt="); idx >= 0 {
			return s[:idx]
		}
		return s
	}
	dfHuman, err := srv.buildAttemptDispatchFrame(ctx, *humanTask.Attempt, scratchProj, protocol.ProjectAnchorConfig{}, "", 0, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(dfHuman.Prompt, `<turn_presence mode="human_present">`) || !strings.Contains(dfHuman.Prompt, `</turn_presence>`) {
		t.Fatalf("expected balanced human_present <turn_presence> directive in Prompt, got:\n%s", dfHuman.Prompt)
	}

	// 2. Bus timer wakeup on the same subscribed session (with existing providerSessionId for reuse & fallback recovery) -> subscribed_wakeup directive in BOTH Prompt and FallbackFreshPrompt.
	if err := srv.failUndispatchedAttemptDetached(ctx, humanTask.Attempt.AttemptID, "TEST_DONE", "done"); err != nil {
		t.Fatal(err)
	}
	_, wakeAtt, _, err := st.CreateNextAttempt(ctx, store.CreateNextAttemptParams{
		TaskID:      humanTask.Task.TaskID,
		MachineID:   "hub-node",
		Adapter:     protocol.AdapterAgy,
		TriggerKind: protocol.TriggerFollowup,
		Prompt:      "[Bus Wakeup · timer]\nCheck build status",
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
	if stripAttemptSuffix(dfWake.SystemPromptAppend) == stripAttemptSuffix(dfHuman.SystemPromptAppend) {
		t.Fatalf("expected distinct SystemPromptAppend on subscribed wakeup vs human initial turn")
	}
	if !strings.Contains(dfWake.Prompt, `<turn_presence mode="subscribed_wakeup">`) || !strings.Contains(dfWake.Prompt, `</turn_presence>`) {
		t.Fatalf("expected balanced subscribed_wakeup directive in reused-session Prompt, got:\n%s", dfWake.Prompt)
	}
	if !strings.Contains(dfWake.FallbackFreshPrompt, `<turn_presence mode="subscribed_wakeup">`) || !strings.Contains(dfWake.FallbackFreshPrompt, `</turn_presence>`) {
		t.Fatalf("expected balanced subscribed_wakeup directive in FallbackFreshPrompt, got:\n%s", dfWake.FallbackFreshPrompt)
	}

	// 2b. Once muted (humanSubscribed=false), a bus timer wakeup falls back to Unattended in BOTH Prompt and FallbackFreshPrompt.
	if _, _, err := st.SetTaskHumanSubscription(ctx, humanTask.Task.TaskID, false, "owner"); err != nil {
		t.Fatal(err)
	}
	dfMutedWake, err := srv.buildAttemptDispatchFrame(ctx, wakeAtt, scratchProj, protocol.ProjectAnchorConfig{}, "", 0, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if stripAttemptSuffix(dfMutedWake.SystemPromptAppend) == stripAttemptSuffix(dfWake.SystemPromptAppend) ||
		stripAttemptSuffix(dfMutedWake.SystemPromptAppend) == stripAttemptSuffix(dfHuman.SystemPromptAppend) {
		t.Fatalf("expected distinct SystemPromptAppend on muted unattended wakeup")
	}
	if !strings.Contains(dfMutedWake.Prompt, `<turn_presence mode="unattended">`) || !strings.Contains(dfMutedWake.Prompt, `</turn_presence>`) {
		t.Fatalf("expected balanced unattended directive on muted task Prompt, got:\n%s", dfMutedWake.Prompt)
	}
	if !strings.Contains(dfMutedWake.FallbackFreshPrompt, `<turn_presence mode="unattended">`) || !strings.Contains(dfMutedWake.FallbackFreshPrompt, `</turn_presence>`) {
		t.Fatalf("expected balanced unattended directive on muted task FallbackFreshPrompt, got:\n%s", dfMutedWake.FallbackFreshPrompt)
	}

	// 3. Leading slash command (/compact) must NEVER prepend <turn_presence>.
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
		t.Fatalf("slash command must not be prefixed by <turn_presence>, got:\n%s", dfSlash.Prompt)
	}

	// 4. Hebi8 (_pa) human turn vs background patrol turn -> distinct hebi8_human / hebi8_patrol directives.
	paTask, err := st.CreateTask(ctx, store.CreateTaskParams{
		ProjectID:     protocol.PAProjectID,
		Goal:          "Daily check-in",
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
	if !strings.Contains(dfPA.Prompt, `<turn_presence mode="hebi8_human">`) || !strings.Contains(dfPA.Prompt, `</turn_presence>`) {
		t.Fatalf("expected balanced hebi8_human <turn_presence> directive in PA human Prompt, got:\n%s", dfPA.Prompt)
	}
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
	_, paPatrol, _, err := st.CreateNextAttempt(ctx, store.CreateNextAttemptParams{
		TaskID:      paTask.Task.TaskID,
		MachineID:   "hub-node",
		Adapter:     protocol.AdapterAgy,
		TriggerKind: protocol.TriggerFollowup,
		Prompt:      "[Bus Wakeup · timer]\nCheck CI silently",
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
	if !strings.Contains(dfPAPatrol.Prompt, `<turn_presence mode="hebi8_patrol">`) || !strings.Contains(dfPAPatrol.Prompt, `</turn_presence>`) {
		t.Fatalf("expected balanced hebi8_patrol <turn_presence> directive in PA wakeup Prompt, got:\n%s", dfPAPatrol.Prompt)
	}
	if strings.Contains(dfPAPatrol.Prompt, "<inbound_message") {
		t.Fatalf("PA patrol wakeup must not inject <inbound_message>, got:\n%s", dfPAPatrol.Prompt)
	}

	// 4b. PA human turn #2 with a large decorated prefix (e.g. long referenced conversations exceeding the
	//     recovery prefix threshold) MUST preserve both <turn_presence mode="hebi8_human"> and
	//     <inbound_message id="..." /> in FallbackFreshPrompt within WorkingViewMaxTotalUnits.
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
	if !strings.Contains(dfPAFallback.FallbackFreshPrompt, `<turn_presence mode="hebi8_human">`) ||
		!strings.Contains(dfPAFallback.FallbackFreshPrompt, `</turn_presence>`) ||
		!strings.Contains(dfPAFallback.FallbackFreshPrompt, wantInbound) {
		t.Fatalf("expected shrunk FallbackFreshPrompt to retain both hebi8_human and %s, got:\n%s", wantInbound, dfPAFallback.FallbackFreshPrompt)
	}
	if strings.Contains(dfPAFallback.FallbackFreshPrompt, "<referenced_conversations>") {
		t.Fatalf("expected oversized referenced_conversations prefix to be dropped in FallbackFreshPrompt")
	}
	recoveryOverhead := strings.TrimSuffix(dfPAFallback.FallbackFreshPrompt, paHuman2.PromptText)
	if units := EstimateContextUnits(recoveryOverhead); units > WorkingViewMaxTotalUnits {
		t.Fatalf("FallbackFreshPrompt recovery overhead exceeded budget: %d > %d", units, WorkingViewMaxTotalUnits)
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

	topPrompt := buildOrbitSystemPromptAppend("tsk_1", "demo-app", "att_1", false, "", "", "", true)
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

	childPrompt := buildOrbitSystemPromptAppend("tsk_c", "demo-app", "att_1", false, "", "tsk_p", "worker", false)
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
		revPrompt := buildOrbitSystemPromptAppend("tsk_r", "demo-app", "att_1", false, "", "tsk_p", role, false)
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

	paPrompt := buildOrbitSystemPromptAppend("tsk_pa", protocol.PAProjectID, "att_1", false, "", "", "", true)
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
