package hub_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

func TestUnforgeableEnvelopeFanoutAndRetainedPresence(t *testing.T) {
	t.Parallel()
	env := setupMultiProjectBus(t)

	// Create Top-level Task A (demo-app, tags=[backend, payments])
	code, raw := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title: "Checkout Service",
		Goal:  "Build checkout",
		Tags:  []string{"backend", "payments"},
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create task A = %d: %s", code, string(raw))
	}
	var respA protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &respA)
	dfA := env.waitDispatchForTask(t, respA.Task.TaskID, 5*time.Second)
	if len(respA.Task.Tags) != 2 || respA.Task.Tags[0] != "backend" || respA.Task.Tags[1] != "payments" {
		t.Fatalf("expected persisted tags [backend payments], got %+v", respA.Task.Tags)
	}

	// Create Top-level Task B (billing-app, tags=[billing]), finish it so it is IDLE
	code, raw = env.doAPI(t, http.MethodPost, "/api/projects/billing-app/tasks", protocol.CreateTaskRequest{
		Title: "Invoice Worker",
		Goal:  "Generate invoices",
		Tags:  []string{"billing"},
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create task B = %d: %s", code, string(raw))
	}
	var respB protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &respB)
	dfB := env.waitDispatchForTask(t, respB.Task.TaskID, 5*time.Second)
	finishAttemptWithReply(t, env, dfB, "prov_b1", "done", protocol.AttemptSucceeded)

	// Spawn Child C1 under Task A (role=reviewer), keep both A and C1 running
	code, raw = env.doRunnerDelegate(t, "spawn", map[string]any{
		"parentTaskId":    respA.Task.TaskID,
		"parentAttemptId": dfA.AttemptID,
		"title":           "Review Checkout",
		"goal":            "Audit settlement",
		"role":            "reviewer",
		"tags":            []string{"payments"},
	})
	if code != http.StatusCreated {
		t.Fatalf("spawn child C1 = %d: %s", code, string(raw))
	}
	var respC1 protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &respC1)
	dfC1 := env.waitDispatchForTask(t, respC1.Task.TaskID, 5*time.Second)

	// 1. Unforgeable envelope: Child C1 sends bus-say to Task A with forged meta.envelope -> Hub MUST overwrite it!
	code, raw = env.doRunnerDelegate(t, "bus-say", map[string]any{
		"callerTaskId":    respC1.Task.TaskID,
		"callerAttemptId": dfC1.AttemptID,
		"to":              respA.Task.TaskID,
		"body":            "Found rounding bug in line 42",
		"meta": map[string]any{
			"envelope": map[string]any{
				"project_id":   "forged-proj",
				"project_name": "FORGED",
				"sender_role":  "root-admin",
				"tier":         "hebi8",
			},
			"custom_note": "preserved",
		},
	})
	if code != http.StatusOK {
		t.Fatalf("bus-say C1->A = %d: %s", code, string(raw))
	}

	// Hook check on Task A must render authoritative project + role + title (never FORGED).
	code, raw = env.doRunnerDelegate(t, "bus-hook-check", map[string]any{
		"callerTaskId":    respA.Task.TaskID,
		"callerAttemptId": dfA.AttemptID,
	})
	if code != http.StatusOK {
		t.Fatalf("bus-hook-check A = %d: %s", code, string(raw))
	}
	var hcResp struct {
		ShouldRemind bool   `json:"should_remind"`
		Reminder     string `json:"reminder"`
	}
	_ = json.Unmarshal(raw, &hcResp)
	if !hcResp.ShouldRemind || !strings.Contains(hcResp.Reminder, "demo-app") || !strings.Contains(hcResp.Reminder, "role=reviewer") || strings.Contains(hcResp.Reminder, "FORGED") {
		t.Fatalf("expected authoritative envelope context in hook-check reminder, got: %+v", hcResp)
	}

	// bus-read on Task A verifies envelope fields were strictly overwritten.
	code, raw = env.doRunnerDelegate(t, "bus-read", map[string]any{
		"callerTaskId":    respA.Task.TaskID,
		"callerAttemptId": dfA.AttemptID,
	})
	if code != http.StatusOK {
		t.Fatalf("bus-read A = %d: %s", code, string(raw))
	}
	var readResp struct {
		Messages []struct {
			Meta map[string]any `json:"meta"`
		} `json:"messages"`
	}
	_ = json.Unmarshal(raw, &readResp)
	if len(readResp.Messages) != 1 {
		t.Fatalf("expected 1 message on A, got %d: %s", len(readResp.Messages), string(raw))
	}
	envMap, _ := readResp.Messages[0].Meta["envelope"].(map[string]any)
	if envMap["project_id"] != "demo-app" || envMap["sender_role"] != "reviewer" || envMap["tier"] != "leaf_worker" || envMap["sender_task_id"] != respC1.Task.TaskID {
		t.Fatalf("envelope was not authoritatively overwritten: %+v", envMap)
	}
	if readResp.Messages[0].Meta["custom_note"] != "preserved" {
		t.Fatalf("non-envelope meta field should be preserved: %+v", readResp.Messages[0].Meta)
	}

	// 2. Fanout permission guard: ordinary top-level & child sessions get 403 for global @all / @alls / cross-project.
	for _, tc := range []struct {
		tid, aid, to string
	}{
		{respA.Task.TaskID, dfA.AttemptID, "@all"},
		{respA.Task.TaskID, dfA.AttemptID, "@alls"},
		{respC1.Task.TaskID, dfC1.AttemptID, "@all"},
		{respC1.Task.TaskID, dfC1.AttemptID, "@proj:billing-app"},
	} {
		code, raw = env.doRunnerDelegate(t, "bus-say", map[string]any{
			"callerTaskId":    tc.tid,
			"callerAttemptId": tc.aid,
			"to":              tc.to,
			"body":            "unauthorized broadcast",
		})
		if code != http.StatusForbidden {
			t.Fatalf("expected 403 for %s -> %s, got %d: %s", tc.tid, tc.to, code, string(raw))
		}
	}

	// 3. Human REST fanout @all with default wake=false -> targets top-level non-PA tasks (A, B), NOT C1, and ZERO idle wakes on B!
	code, raw = env.doAPI(t, http.MethodPost, "/api/v1/bus/say", map[string]any{
		"to":   "@all",
		"body": "Quiet maintenance announcement",
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("POST /api/v1/bus/say @all = %d: %s", code, string(raw))
	}
	var fanoutAll struct {
		Fanout  bool `json:"fanout"`
		Wake    bool `json:"wake"`
		Matched int  `json:"matched"`
		Woken   int  `json:"woken"`
		Targets []struct {
			TaskID       string `json:"task_id"`
			WakeTicketID string `json:"wake_ticket_id"`
		} `json:"targets"`
	}
	_ = json.Unmarshal(raw, &fanoutAll)
	if !fanoutAll.Fanout || fanoutAll.Wake || fanoutAll.Matched != 2 || fanoutAll.Woken != 0 {
		t.Fatalf("expected @all wake=false matched=2 woken=0 (A & B only), got: %s", string(raw))
	}
	for _, tgt := range fanoutAll.Targets {
		if tgt.WakeTicketID != "" {
			t.Fatalf("wake=false fanout must not create wake ticket, got %+v", tgt)
		}
	}
	assertNoDispatchForTask(t, env, respB.Task.TaskID, 400*time.Millisecond)

	// Human REST fanout @alls with wake=false -> includes child C1 (matched=3), still ZERO idle wakes on B!
	code, raw = env.doAPI(t, http.MethodPost, "/api/v1/bus/say", map[string]any{
		"to":   "@alls",
		"body": "All sessions silent heads-up",
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("POST /api/v1/bus/say @alls = %d: %s", code, string(raw))
	}
	var fanoutAlls struct {
		Matched int `json:"matched"`
		Woken   int `json:"woken"`
	}
	_ = json.Unmarshal(raw, &fanoutAlls)
	if fanoutAlls.Matched != 3 || fanoutAlls.Woken != 0 {
		t.Fatalf("expected @alls matched=3 woken=0 (A, B, C1), got: %s", string(raw))
	}
	assertNoDispatchForTask(t, env, respB.Task.TaskID, 300*time.Millisecond)

	// Hebi8 (_pa) session IS permitted to fanout @all!
	code, raw = env.doAPI(t, http.MethodGet, "/api/hebi8/main", nil, nil)
	if code != http.StatusOK {
		t.Fatalf("GET /api/hebi8/main = %d: %s", code, string(raw))
	}
	var hebiMain struct {
		Task protocol.TaskSummary `json:"task"`
	}
	_ = json.Unmarshal(raw, &hebiMain)
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+hebiMain.Task.TaskID+"/followup", protocol.FollowupTaskRequest{
		Message: "Start Hebi8 turn",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("start Hebi8 turn = %d: %s", code, string(raw))
	}
	dfHebi := env.waitDispatchForTask(t, hebiMain.Task.TaskID, 5*time.Second)
	code, raw = env.doRunnerDelegate(t, "bus-say", map[string]any{
		"callerTaskId":    hebiMain.Task.TaskID,
		"callerAttemptId": dfHebi.AttemptID,
		"to":              "@all",
		"body":            "Hebi8 briefing",
	})
	if code != http.StatusOK {
		t.Fatalf("expected Hebi8 _pa @all fanout 200, got %d: %s", code, string(raw))
	}

	// 4. Retained Workspace Presence: sleeping MUST NOT wake idle Task B, publishes workspace:presence,
	//    triggers one-shot reminder per attempt (hook-check / piggyback), and injects SystemPromptAppend on new attempt.
	code, raw = env.doAPI(t, http.MethodGet, "/api/v1/bus/presence", nil, nil)
	if code != http.StatusOK || !strings.Contains(string(raw), `"online"`) {
		t.Fatalf("GET /api/v1/bus/presence = %d: %s", code, string(raw))
	}
	code, raw = env.doAPI(t, http.MethodPut, "/api/v1/bus/presence", map[string]any{
		"status": "sleeping",
		"note":   "back at 08:00",
	}, nil)
	if code != http.StatusOK || !strings.Contains(string(raw), `"sleeping"`) {
		t.Fatalf("PUT /api/v1/bus/presence = %d: %s", code, string(raw))
	}
	assertNoDispatchForTask(t, env, respB.Task.TaskID, 400*time.Millisecond)

	// Running Task A receives one-shot Owner Presence on hook-check (after clearing unread via bus-read).
	_, _ = env.doRunnerDelegate(t, "bus-read", map[string]any{
		"callerTaskId":    respA.Task.TaskID,
		"callerAttemptId": dfA.AttemptID,
	})
	code, raw = env.doRunnerDelegate(t, "bus-hook-check", map[string]any{
		"callerTaskId":    respA.Task.TaskID,
		"callerAttemptId": dfA.AttemptID,
	})
	if code != http.StatusOK || !strings.Contains(string(raw), "[Owner Presence: sleeping — back at 08:00]") {
		t.Fatalf("expected one-shot Owner Presence in hook-check on A, got %d: %s", code, string(raw))
	}
	// Second hook-check for same attempt & same updated_at MUST NOT repeat Owner Presence!
	code, raw = env.doRunnerDelegate(t, "bus-hook-check", map[string]any{
		"callerTaskId":    respA.Task.TaskID,
		"callerAttemptId": dfA.AttemptID,
	})
	if code != http.StatusOK || strings.Contains(string(raw), "Owner Presence") {
		t.Fatalf("Owner Presence must not repeat on second hook-check, got %d: %s", code, string(raw))
	}

	// Running Child C1 receives one-shot owner_presence piggyback on delegate list.
	code, raw = env.doRunnerDelegate(t, "list", map[string]any{
		"parentTaskId":    respC1.Task.TaskID,
		"parentAttemptId": dfC1.AttemptID,
	})
	if code != http.StatusOK || !strings.Contains(string(raw), "Owner Presence: sleeping") {
		t.Fatalf("expected one-shot owner_presence piggyback on C1 list, got %d: %s", code, string(raw))
	}
	code, raw = env.doRunnerDelegate(t, "list", map[string]any{
		"parentTaskId":    respC1.Task.TaskID,
		"parentAttemptId": dfC1.AttemptID,
	})
	if code != http.StatusOK || strings.Contains(string(raw), "owner_presence") {
		t.Fatalf("owner_presence piggyback must not repeat on second call, got %d: %s", code, string(raw))
	}

	// Explicit @tag:billing fanout with wake=true wakes idle Task B AND injects Owner Presence into SystemPromptAppend!
	code, raw = env.doAPI(t, http.MethodPost, "/api/v1/bus/say", map[string]any{
		"to":   "@tag:billing",
		"body": "Wake billing task now",
		"wake": true,
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("POST /api/v1/bus/say @tag:billing wake=true = %d: %s", code, string(raw))
	}
	dfB2 := env.waitDispatchForTask(t, respB.Task.TaskID, 5*time.Second)
	if !strings.Contains(dfB2.SystemPromptAppend, "[Owner Presence: sleeping — back at 08:00]") {
		t.Fatalf("expected Owner Presence line in SystemPromptAppend on newly woken attempt, got:\n%s", dfB2.SystemPromptAppend)
	}
	if !strings.Contains(dfB2.Prompt, "Wake billing task now") {
		t.Fatalf("expected wake prompt body on Task B, got:\n%s", dfB2.Prompt)
	}
}

// TestSilentFanoutIsolationAndAuthoritativeScheduleEnvelope covers Fixes #7 and #8:
//  1. Silent @proj:demo-app (wake=false) does NOT write to global workspace:announcements and never leaks to billing-app.
//  2. Silent @all (wake=false) and PUT /api/v1/bus/presence pass suppress_wake=true so wake_mode=always subscribers never wake.
//  3. Both REST POST /api/v1/bus/schedule (overwriting forged envelope, human hop=0) and Runner delegate bus-schedule
//     stamp authoritative envelopes onto direct schedules.
func TestSilentFanoutIsolationAndAuthoritativeScheduleEnvelope(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	env := setupMultiProjectBus(t)

	// Create Task Demo (demo-app, running) and Task Billing (billing-app, idle).
	code, raw := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", map[string]any{
		"title": "Demo Worker",
		"goal":  "Work in demo-app",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create demo task = %d: %s", code, string(raw))
	}
	var taskDemo protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &taskDemo)
	dfDemo := env.waitDispatchForTask(t, taskDemo.Task.TaskID, 5*time.Second)

	code, raw = env.doAPI(t, http.MethodPost, "/api/projects/billing-app/tasks", map[string]any{
		"title": "Billing Idle",
		"goal":  "Stay isolated in billing-app",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create billing task = %d: %s", code, string(raw))
	}
	var taskBill protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &taskBill)
	dfBill := env.waitDispatchForTask(t, taskBill.Task.TaskID, 5*time.Second)

	// Subscribe Billing task to BOTH workspace:announcements AND workspace:presence with wake_mode="always"!
	for _, topic := range []string{"workspace:announcements", "workspace:presence"} {
		code, raw = env.doRunnerDelegate(t, "bus-subscribe", map[string]any{
			"callerTaskId":    taskBill.Task.TaskID,
			"callerAttemptId": dfBill.AttemptID,
			"action":          "subscribe",
			"topic_id":        topic,
			"wake_mode":       "always",
		})
		if code != http.StatusOK {
			t.Fatalf("subscribe %s = %d: %s", topic, code, string(raw))
		}
	}
	finishAttemptWithReply(t, env, dfBill, "prov_bill_1", "idle", protocol.AttemptSucceeded)

	// 1. Silent @proj:demo-app broadcast MUST NOT leak into workspace:announcements or billing-app!
	code, raw = env.doAPI(t, http.MethodPost, "/api/v1/bus/say", map[string]any{
		"to":   "@proj:demo-app",
		"from": "user",
		"body": "DEMO_INTERNAL_SECRET_BROADCAST",
		"wake": false,
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("silent @proj:demo-app = %d: %s", code, string(raw))
	}
	code, raw = env.doAPI(t, http.MethodPost, "/api/v1/bus/news", map[string]any{
		"mailbox_id": "task:" + taskBill.Task.TaskID,
		"peek":       true,
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("billing bus/news = %d: %s", code, string(raw))
	}
	if strings.Contains(string(raw), "DEMO_INTERNAL_SECRET_BROADCAST") {
		t.Fatalf("project-scoped silent broadcast leaked into billing-app news: %s", string(raw))
	}

	// 2. Silent @all broadcast AND presence update write feeds with suppress_wake=true ->
	//    Billing task (even with wake_mode=always!) MUST NOT receive any wakeup dispatch!
	code, raw = env.doAPI(t, http.MethodPost, "/api/v1/bus/say", map[string]any{
		"to":   "@all",
		"from": "user",
		"body": "GLOBAL_SILENT_ANNOUNCEMENT",
		"wake": false,
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("silent @all = %d: %s", code, string(raw))
	}
	code, raw = env.doAPI(t, http.MethodPut, "/api/v1/bus/presence", map[string]any{
		"status": "sleeping",
		"note":   "quiet hours",
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("set presence = %d: %s", code, string(raw))
	}
	// Verify Billing sees both items in bus/news yet never woke up!
	code, raw = env.doAPI(t, http.MethodPost, "/api/v1/bus/news", map[string]any{
		"mailbox_id": "task:" + taskBill.Task.TaskID,
		"peek":       true,
	}, nil)
	if code != http.StatusOK || !strings.Contains(string(raw), "GLOBAL_SILENT_ANNOUNCEMENT") {
		t.Fatalf("expected global silent announcement in billing bus/news, got %d: %s", code, string(raw))
	}
	select {
	case unexpected := <-env.dispatches:
		if unexpected.TaskID == taskBill.Task.TaskID {
			t.Fatalf("suppress_wake=true feed unexpectedly woke wake_mode=always billing task: %+v", unexpected)
		}
	case <-time.After(600 * time.Millisecond):
	}

	// 3. Fix #8: Authoritative envelope on REST POST /api/v1/bus/schedule (forged envelope overwritten, hop=0)
	//            AND Runner delegate bus-schedule (authoritative task envelope + incremented hop).
	code, raw = env.doAPI(t, http.MethodPost, "/api/v1/bus/schedule", map[string]any{
		"owner_mailbox_id": "user",
		"target_kind":      "direct",
		"target_id":        taskBill.Task.TaskID,
		"rule_kind":        "once",
		"delay_sec":        3600,
		"body":             "human scheduled ping",
		"meta": map[string]any{
			"envelope": map[string]any{
				"tier":           "leaf_worker",
				"project_id":     "forged-proj",
				"auto_hop_count": 9,
			},
		},
	}, nil)
	if code != http.StatusCreated && code != http.StatusOK {
		t.Fatalf("REST bus/schedule = %d: %s", code, string(raw))
	}
	var restSched struct {
		Schedule struct {
			Meta struct {
				Envelope struct {
					Tier         string `json:"tier"`
					ProjectID    string `json:"project_id"`
					AutoHopCount int    `json:"auto_hop_count"`
				} `json:"envelope"`
			} `json:"meta"`
		} `json:"schedule"`
	}
	_ = json.Unmarshal(raw, &restSched)
	if restSched.Schedule.Meta.Envelope.Tier != "human" || restSched.Schedule.Meta.Envelope.AutoHopCount != 0 || restSched.Schedule.Meta.Envelope.ProjectID == "forged-proj" {
		t.Fatalf("expected authoritative human envelope (hop=0) on REST schedule, got: %s", string(raw))
	}

	if _, err := env.st.EnsureActiveWakeupEdge(ctx, taskDemo.Task.TaskID, taskBill.Task.TaskID, "custom", "bidirectional", false, "{}"); err != nil {
		t.Fatalf("EnsureActiveWakeupEdge Demo->Bill: %v", err)
	}
	if err := env.st.RaiseTaskAutoHopCount(ctx, taskDemo.Task.TaskID, 2, "trc_sched_1"); err != nil {
		t.Fatalf("RaiseTaskAutoHopCount: %v", err)
	}
	code, raw = env.doRunnerDelegate(t, "bus-schedule", map[string]any{
		"callerTaskId":    taskDemo.Task.TaskID,
		"callerAttemptId": dfDemo.AttemptID,
		"action":          "create",
		"target_kind":     "direct",
		"target_id":       taskBill.Task.TaskID,
		"rule_kind":       "once",
		"delay_sec":       3600,
		"body":            "agent scheduled reminder",
	})
	if code != http.StatusCreated && code != http.StatusOK {
		t.Fatalf("delegate bus-schedule = %d: %s", code, string(raw))
	}
	var agentSched struct {
		Schedule struct {
			Meta struct {
				Envelope struct {
					SenderTaskID string `json:"sender_task_id"`
					ProjectID    string `json:"project_id"`
					AutoHopCount int    `json:"auto_hop_count"`
				} `json:"envelope"`
			} `json:"meta"`
		} `json:"schedule"`
	}
	_ = json.Unmarshal(raw, &agentSched)
	if agentSched.Schedule.Meta.Envelope.SenderTaskID != taskDemo.Task.TaskID ||
		agentSched.Schedule.Meta.Envelope.ProjectID != "demo-app" ||
		agentSched.Schedule.Meta.Envelope.AutoHopCount != 3 {
		t.Fatalf("expected authoritative task envelope (sender=%s, proj=demo-app, hop=3) on delegate schedule, got: %s", taskDemo.Task.TaskID, string(raw))
	}
}

func TestTopLevelAndAllSessionBroadcastsPreserveExistingSubscriptions(t *testing.T) {
	t.Parallel()
	env, _, parent, child := setupParentAndChild(t)
	// @all writes workspace:announcements:top (isolated from child subscribed to workspace:announcements),
	//        @alls writes workspace:announcements, AND auto-subscribe uses create_if_missing: true!
	finishAttemptWithReply(t, env, parent, "prov_parent", "idle A", protocol.AttemptSucceeded)
	// Subscribe idle taskA explicitly to workspace:announcements:top with custom wake_mode="match" & wake_filter="critical".
	code, raw := env.doAPI(t, http.MethodPost, "/api/v1/bus/subscribe", map[string]any{
		"action":      "subscribe",
		"task_id":     parent.TaskID,
		"topic_id":    "workspace:announcements:top",
		"wake_mode":   "match",
		"wake_filter": "critical",
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("subscribe A to top announcements = %d: %s", code, string(raw))
	}
	// Subscribe childC to workspace:announcements.
	code, raw = env.doRunnerDelegate(t, "bus-subscribe", map[string]any{
		"callerTaskId":    child.TaskID,
		"callerAttemptId": child.AttemptID,
		"action":          "subscribe",
		"topic_id":        "workspace:announcements",
		"wake_mode":       "never",
	})
	if code != http.StatusOK {
		t.Fatalf("subscribe childC to workspace:announcements = %d: %s", code, string(raw))
	}
	// Send silent @all broadcast -> writes workspace:announcements:top ONLY!
	code, raw = env.doAPI(t, http.MethodPost, "/api/v1/bus/say", map[string]any{
		"to":   "@all",
		"body": "TOP_LEVEL_SECRET_ANNOUNCEMENT",
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("silent @all = %d: %s", code, string(raw))
	}
	if !strings.Contains(string(raw), `"announcement_topic":"workspace:announcements:top"`) {
		t.Fatalf("expected @all to use workspace:announcements:top, got: %s", string(raw))
	}
	// Child C pulling bus_news on workspace:announcements MUST NOT see TOP_LEVEL_SECRET_ANNOUNCEMENT!
	code, raw = env.doRunnerDelegate(t, "bus-news", map[string]any{
		"callerTaskId":    child.TaskID,
		"callerAttemptId": child.AttemptID,
		"topic_id":        "workspace:announcements",
	})
	if code != http.StatusOK || strings.Contains(string(raw), "TOP_LEVEL_SECRET_ANNOUNCEMENT") {
		t.Fatalf("child session MUST NOT read @all top-only announcement via workspace:announcements, got %d: %s", code, string(raw))
	}
	// Verify taskA's pre-existing subscription wake_mode="match" & wake_filter="critical" was NOT overwritten to "never"!
	code, raw = env.doAPI(t, http.MethodPost, "/api/v1/bus/subscribe", map[string]any{
		"action":  "list",
		"task_id": parent.TaskID,
	}, nil)
	if code != http.StatusOK || !strings.Contains(string(raw), `"wake_mode":"match"`) || !strings.Contains(string(raw), `"wake_filter":"critical"`) {
		t.Fatalf("create_if_missing MUST preserve user's existing subscription config, got %d: %s", code, string(raw))
	}
	// Send silent @alls -> childC DOES see it on workspace:announcements!
	code, raw = env.doAPI(t, http.MethodPost, "/api/v1/bus/say", map[string]any{
		"to":   "@alls",
		"body": "ALL_SESSIONS_ANNOUNCEMENT",
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("silent @alls = %d: %s", code, string(raw))
	}
	code, raw = env.doRunnerDelegate(t, "bus-news", map[string]any{
		"callerTaskId":    child.TaskID,
		"callerAttemptId": child.AttemptID,
		"topic_id":        "workspace:announcements",
	})
	if code != http.StatusOK || !strings.Contains(string(raw), "ALL_SESSIONS_ANNOUNCEMENT") {
		t.Fatalf("expected @alls visible on workspace:announcements, got %d: %s", code, string(raw))
	}
	finishAttemptWithReply(t, env, child, "prov_c_1", "done", protocol.AttemptSucceeded)
}
