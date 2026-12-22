package hub_test

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

func signWebhookBody(secret string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

func postRawWebhook(t *testing.T, baseURL, source string, body []byte, headers map[string]string) (int, []byte) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, baseURL+"/api/hooks/"+source, bytes.NewReader(body))
	if err != nil {
		t.Fatalf("new webhook request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("post webhook: %v", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, raw
}

func TestSpawnMailboxMultiConditionWakeGateAndHMACWebhooks(t *testing.T) {
	t.Parallel()
	env := setupMultiProjectBus(t)
	col := newDispatchCollector(env)
	ctx := context.Background()

	// 1. spawn:<projectId> via direct message / schedule -> creates brand-new top-level project task!
	code, raw := env.doAPI(t, http.MethodPost, "/api/v1/bus/say", map[string]any{
		"to":   "spawn:demo-app",
		"body": "Run nightly dependency audit and summarize outdated crates",
		"meta": map[string]any{
			"title": "Nightly Audit",
			"tags":  []string{"nightly", "security"},
			"model": "gpt-nightly",
		},
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("bus say spawn:demo-app = %d: %s", code, string(raw))
	}
	dfSpawned := col.waitFor(t, 5*time.Second, func(df protocol.AttemptDispatchFrame) bool {
		return df.ProjectID == "demo-app" && strings.Contains(df.Prompt, "Run nightly dependency audit")
	}, "spawn:demo-app new task")
	spawnedTask, err := env.st.GetTask(ctx, dfSpawned.TaskID)
	if err != nil {
		t.Fatalf("get spawned task: %v", err)
	}
	if spawnedTask.Title != "Nightly Audit" || spawnedTask.ParentTaskID != "" {
		t.Fatalf("unexpected spawned task: title=%q parent=%q", spawnedTask.Title, spawnedTask.ParentTaskID)
	}
	if dfSpawned.DesiredConfig["model"] != "gpt-nightly" {
		t.Fatalf("expected spawned model=gpt-nightly, got %+v", dfSpawned.DesiredConfig)
	}
	finishAttemptWithReply(t, env, dfSpawned, "prov_sp_1", "audit done", protocol.AttemptSucceeded)

	// spawn:<projectId> attempting ssh_deploy MUST be strictly blocked (0 new tasks created!).
	beforeTasks, _ := env.st.ListProjectTasks(ctx, "demo-app")
	code, raw = env.doAPI(t, http.MethodPost, "/api/v1/bus/say", map[string]any{
		"to":   "spawn:demo-app",
		"body": "Attempt forbidden deploy via spawn mailbox",
		"meta": map[string]any{"adapter": "ssh_deploy"},
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("bus say spawn ssh_deploy = %d: %s", code, string(raw))
	}
	time.Sleep(400 * time.Millisecond)
	afterTasks, _ := env.st.ListProjectTasks(ctx, "demo-app")
	if len(afterTasks) != len(beforeTasks) {
		t.Fatalf("expected ssh_deploy spawn to be blocked (0 new tasks), before=%d after=%d", len(beforeTasks), len(afterTasks))
	}

	// 2. Multi-condition WakeGate (2 facts + not_during_presence=["sleeping"]) + sleeping -> online release!
	code, raw = env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title: "Dependency Job",
		Goal:  "Run dependency build",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create dep job = %d: %s", code, string(raw))
	}
	var depJob protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &depJob)
	dfDep := col.waitTask(t, depJob.Task.TaskID, 5*time.Second)

	code, raw = env.doAPI(t, http.MethodPost, "/api/projects/billing-app/tasks", protocol.CreateTaskRequest{
		Title: "Release Coordinator",
		Goal:  "Wait on multi-condition gate",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create target = %d: %s", code, string(raw))
	}
	var gateTarget protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &gateTarget)
	dfGateTarget := col.waitTask(t, gateTarget.Task.TaskID, 5*time.Second)
	finishAttemptWithReply(t, env, dfGateTarget, "prov_gt_1", "standing by", protocol.AttemptSucceeded)

	// Set owner presence = sleeping.
	code, raw = env.doAPI(t, http.MethodPut, "/api/v1/bus/presence", map[string]any{
		"status": "sleeping",
		"note":   "do not disturb overnight",
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("set sleeping = %d: %s", code, string(raw))
	}

	// Create WakeGate requiring BOTH ci:tests=green AND task:<depJob>=succeeded, blocked while sleeping!
	code, raw = env.doAPI(t, http.MethodPost, "/api/v1/bus/gates", map[string]any{
		"target_mailbox":      gateTarget.Task.TaskID,
		"title":               "Morning Release Gate",
		"required_facts":      []string{"ci:tests=green", "task:" + depJob.Task.TaskID + "=succeeded"},
		"not_during_presence": []string{"sleeping"},
		"wake_prompt":         "BOTH_FACTS_AND_OWNER_AWAKE_RELEASE_NOW",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create wake_gate = %d: %s", code, string(raw))
	}
	var createdGate store.WakeGateRecord
	_ = json.Unmarshal(raw, &createdGate)

	// Satisfy fact 1 manually -> gate stays armed!
	code, raw = env.doAPI(t, http.MethodPost, "/api/v1/bus/gates/signal", map[string]any{
		"fact":     "ci:tests=green",
		"evidence": "run #481 passed",
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("signal fact 1 = %d: %s", code, string(raw))
	}
	col.assertNoTask(t, gateTarget.Task.TaskID, 300*time.Millisecond)

	// Satisfy fact 2 endogenously by completing depJob -> BOTH facts satisfied, BUT owner is sleeping -> MUST stay armed!
	finishAttemptWithReply(t, env, dfDep, "prov_dep_1", "dep build ok", protocol.AttemptSucceeded)
	col.assertNoTask(t, gateTarget.Task.TaskID, 400*time.Millisecond)

	// Verify gate state is still "armed" with 2 satisfied facts.
	code, raw = env.doAPI(t, http.MethodGet, "/api/v1/bus/gates?state=armed", nil, nil)
	if code != http.StatusOK || !strings.Contains(string(raw), createdGate.GateID) {
		t.Fatalf("expected gate %s still armed while owner sleeping, got %d: %s", createdGate.GateID, code, string(raw))
	}

	// Owner wakes up (sleeping -> online) -> WakeGate immediately fires and wakes gateTarget!
	code, raw = env.doAPI(t, http.MethodPut, "/api/v1/bus/presence", map[string]any{
		"status": "online",
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("set online = %d: %s", code, string(raw))
	}
	dfGateWake := col.waitTask(t, gateTarget.Task.TaskID, 5*time.Second)
	if !strings.Contains(dfGateWake.Prompt, "BOTH_FACTS_AND_OWNER_AWAKE_RELEASE_NOW") ||
		!strings.Contains(dfGateWake.Prompt, "ci:tests=green") {
		t.Fatalf("expected WakeGate prompt after sleeping->online transition, got:\n%s", dfGateWake.Prompt)
	}
	finishAttemptWithReply(t, env, dfGateWake, "prov_gt_1", "released!", protocol.AttemptSucceeded)

	// 3. HMAC-SHA256 Webhooks: secret redaction on GET, 401 on missing/bad sig, inbox mode (0 wakes + news cursor + fact), immediate spawn mode!
	const inboxSecret = "whsec_inbox_super_secret_999"
	const spawnSecret = "whsec_spawn_super_secret_888"

	code, raw = env.doAPI(t, http.MethodPost, "/api/v1/bus/webhooks", map[string]any{
		"source_id":     "github-ci",
		"secret_hmac":   inboxSecret,
		"mode":          "inbox",
		"topic_id":      "webhook:github-ci",
		"fact_template": "webhook:{{source}}:{{status}}",
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("upsert inbox webhook = %d: %s", code, string(raw))
	}
	code, raw = env.doAPI(t, http.MethodPost, "/api/v1/bus/webhooks", map[string]any{
		"source_id":      "deploy-trigger",
		"secret_hmac":    spawnSecret,
		"mode":           "immediate",
		"target_mailbox": "spawn:billing-app",
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("upsert immediate webhook = %d: %s", code, string(raw))
	}

	// GET /api/v1/bus/webhooks MUST NEVER leak plaintext secrets!
	code, raw = env.doAPI(t, http.MethodGet, "/api/v1/bus/webhooks", nil, nil)
	if code != http.StatusOK {
		t.Fatalf("list webhooks = %d: %s", code, string(raw))
	}
	if strings.Contains(string(raw), inboxSecret) || strings.Contains(string(raw), spawnSecret) {
		t.Fatalf("SECURITY VIOLATION: GET /api/v1/bus/webhooks leaked plaintext secret: %s", string(raw))
	}
	if !strings.Contains(string(raw), `"has_secret":true`) {
		t.Fatalf("expected has_secret:true in webhook list, got: %s", string(raw))
	}

	// Subscribe gateTarget to webhook:github-ci with wake_mode="always" — inbox mode MUST still suppress wake (0 wakes)!
	code, raw = env.doAPI(t, http.MethodPost, "/api/v1/bus/subscribe", map[string]any{
		"action":    "subscribe",
		"task_id":   gateTarget.Task.TaskID,
		"topic_id":  "webhook:github-ci",
		"wake_mode": "always",
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("subscribe webhook topic = %d: %s", code, string(raw))
	}

	// Arm a WakeGate waiting on webhook:github-ci:passed targeting spawnedTask!
	code, raw = env.doAPI(t, http.MethodPost, "/api/v1/bus/gates", map[string]any{
		"target_mailbox": spawnedTask.TaskID,
		"title":          "CI Webhook Gate",
		"required_facts": []string{"webhook:github-ci:passed"},
		"wake_prompt":    "WEBHOOK_FACT_UNLOCKED_GATE",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create webhook wake_gate = %d: %s", code, string(raw))
	}

	inboxBody := []byte(`{"title":"Build #77 passed","summary":"All 120 checks green","status":"passed"}`)

	// Missing signature -> 401 ERR_WEBHOOK_SIGNATURE
	code, raw = postRawWebhook(t, env.ts.URL, "github-ci", inboxBody, nil)
	if code != http.StatusUnauthorized || !strings.Contains(string(raw), "ERR_WEBHOOK_SIGNATURE") {
		t.Fatalf("expected 401 ERR_WEBHOOK_SIGNATURE for missing sig, got %d: %s", code, string(raw))
	}
	// Wrong signature -> 401 ERR_WEBHOOK_SIGNATURE
	code, raw = postRawWebhook(t, env.ts.URL, "github-ci", inboxBody, map[string]string{
		"X-Hub-Signature-256": signWebhookBody("wrong-secret", inboxBody),
	})
	if code != http.StatusUnauthorized || !strings.Contains(string(raw), "ERR_WEBHOOK_SIGNATURE") {
		t.Fatalf("expected 401 ERR_WEBHOOK_SIGNATURE for wrong sig, got %d: %s", code, string(raw))
	}

	// Valid X-Hub-Signature-256 -> 200 OK, 0 wakes on gateTarget, accumulates into bus_news, AND unlocks WakeGate on spawnedTask!
	code, raw = postRawWebhook(t, env.ts.URL, "github-ci", inboxBody, map[string]string{
		"X-Hub-Signature-256": signWebhookBody(inboxSecret, inboxBody),
		"X-GitHub-Delivery":   "gh-deliv-77",
	})
	if code != http.StatusOK || !strings.Contains(string(raw), `"fact_signaled":"webhook:github-ci:passed"`) {
		t.Fatalf("valid inbox webhook = %d: %s", code, string(raw))
	}
	col.assertNoTask(t, gateTarget.Task.TaskID, 350*time.Millisecond)

	// Pull bus_news on gateTarget -> MUST contain "Build #77 passed"!
	code, raw = env.doAPI(t, http.MethodPost, "/api/v1/bus/news", map[string]any{
		"task_id":  gateTarget.Task.TaskID,
		"topic_id": "webhook:github-ci",
	}, nil)
	if code != http.StatusOK || !strings.Contains(string(raw), "Build #77 passed") {
		t.Fatalf("expected inbox webhook item in bus_news, got %d: %s", code, string(raw))
	}

	// WakeGate waiting on webhook:github-ci:passed MUST have woken spawnedTask!
	dfWHGate := col.waitTask(t, spawnedTask.TaskID, 5*time.Second)
	if !strings.Contains(dfWHGate.Prompt, "WEBHOOK_FACT_UNLOCKED_GATE") {
		t.Fatalf("expected WakeGate triggered by webhook fact, got:\n%s", dfWHGate.Prompt)
	}
	finishAttemptWithReply(t, env, dfWHGate, "prov_sp_1", "handled webhook gate", protocol.AttemptSucceeded)

	// Immediate webhook targeting spawn:billing-app with X-Orbit-Signature-256 -> spawns brand-new billing-app session!
	spawnBody := []byte(`{"title":"Stripe Invoice Alert","summary":"Investigate invoice #901","spawn":{"title":"Invoice #901 Triage","tags":["billing"]}}`)
	code, raw = postRawWebhook(t, env.ts.URL, "deploy-trigger", spawnBody, map[string]string{
		"X-Orbit-Signature-256": signWebhookBody(spawnSecret, spawnBody),
		"X-Orbit-Delivery":      "orb-deliv-901",
	})
	if code != http.StatusOK {
		t.Fatalf("valid immediate spawn webhook = %d: %s", code, string(raw))
	}
	dfWHSpawned := col.waitFor(t, 5*time.Second, func(df protocol.AttemptDispatchFrame) bool {
		return df.ProjectID == "billing-app" && strings.Contains(df.Prompt, "Investigate invoice #901")
	}, "immediate webhook spawn:billing-app")
	whTask, err := env.st.GetTask(ctx, dfWHSpawned.TaskID)
	if err != nil {
		t.Fatalf("get webhook spawned task: %v", err)
	}
	if whTask.Title != "Invoice #901 Triage" || whTask.ParentTaskID != "" {
		t.Fatalf("unexpected webhook spawned task: title=%q parent=%q", whTask.Title, whTask.ParentTaskID)
	}
	finishAttemptWithReply(t, env, dfWHSpawned, "prov_wh_1", "triaged", protocol.AttemptSucceeded)
}
