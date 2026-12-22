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

func TestSpawnCoalescedPerItemIsolationAndFullBody(t *testing.T) {
	t.Parallel()
	env := setupMultiProjectBus(t)
	col := newDispatchCollector(env)
	ctx := context.Background()

	// Send 1 illegal ssh_deploy message + 1 legal >2500-char message back-to-back to spawn:demo-app
	// so busd coalesces BOTH into a SINGLE wake ticket!
	longBody := strings.Repeat("DETAILED_SPAWN_REQUIREMENT_BLOCK_", 80) + "UNIQUE_END_MARKER_2600"
	if len([]rune(longBody)) <= 2500 {
		t.Fatalf("expected longBody > 2500 runes, got %d", len([]rune(longBody)))
	}

	beforeTasks, _ := env.st.ListProjectTasks(ctx, "demo-app")

	code1, raw1 := env.doAPI(t, http.MethodPost, "/api/v1/bus/say", map[string]any{
		"to":       "spawn:demo-app",
		"priority": "normal",
		"body":     "Illegal deploy attempt inside coalesced spawn ticket",
		"meta":     map[string]any{"adapter": "ssh_deploy", "title": "Illegal Deploy"},
	}, nil)
	if code1 != http.StatusOK {
		t.Fatalf("say #1 (illegal ssh_deploy) = %d: %s", code1, string(raw1))
	}
	code2, raw2 := env.doAPI(t, http.MethodPost, "/api/v1/bus/say", map[string]any{
		"to":       "spawn:demo-app",
		"priority": "normal",
		"body":     longBody,
		"meta":     map[string]any{"title": "Legal Long Spawn"},
	}, nil)
	if code2 != http.StatusOK {
		t.Fatalf("say #2 (legal >2500 chars) = %d: %s", code2, string(raw2))
	}

	var resp1, resp2 struct {
		WakeTicketID string `json:"wake_ticket_id"`
	}
	_ = json.Unmarshal(raw1, &resp1)
	_ = json.Unmarshal(raw2, &resp2)
	if resp1.WakeTicketID == "" || resp1.WakeTicketID != resp2.WakeTicketID {
		t.Fatalf("expected both messages to coalesce into ONE wake ticket, got tk1=%q tk2=%q", resp1.WakeTicketID, resp2.WakeTicketID)
	}

	// Wait for the legal spawned task to dispatch (coalesce window is 2s, give 8s timeout).
	dfLegal := col.waitFor(t, 8*time.Second, func(df protocol.AttemptDispatchFrame) bool {
		return df.ProjectID == "demo-app" && strings.Contains(df.Prompt, "DETAILED_SPAWN_REQUIREMENT_BLOCK_")
	}, "legal long spawn task from coalesced ticket")

	// Verify full untruncated body arrived with tail marker AND NO Claim Check bus_read truncation!
	if !strings.Contains(dfLegal.Prompt, "UNIQUE_END_MARKER_2600") {
		t.Fatalf("expected full untruncated >2500-char body with tail marker in spawned task Goal, got len=%d:\n%s", len(dfLegal.Prompt), dfLegal.Prompt)
	}
	if strings.Contains(dfLegal.Prompt, "Claim Check") || strings.Contains(dfLegal.Prompt, "bus_read(msg_id=") {
		t.Fatalf("spawn:<projectId> MUST NOT truncate with Claim Check bus_read trailer, got:\n%s", dfLegal.Prompt)
	}

	// Verify strictly 1 new task was created (the illegal ssh_deploy item was rejected without swallowing the legal item).
	afterTasks, _ := env.st.ListProjectTasks(ctx, "demo-app")
	if len(afterTasks) != len(beforeTasks)+1 {
		t.Fatalf("expected exactly 1 new task (illegal skipped, legal spawned), before=%d after=%d", len(beforeTasks), len(afterTasks))
	}
	legalTask, err := env.st.GetTask(ctx, dfLegal.TaskID)
	if err != nil || legalTask.Title != "Legal Long Spawn" {
		t.Fatalf("expected spawned task title='Legal Long Spawn', got task=%+v err=%v", legalTask, err)
	}
	finishAttemptWithReply(t, env, dfLegal, "prov_sp_legal", "done", protocol.AttemptSucceeded)
}
