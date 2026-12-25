package hub_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/handover"
	"github.com/Hebi8/hebi8-Orbit/internal/hub"
	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

// TestHandoverFullTableLosslessAndRecovery verifies end-to-end handover.Bundle ->
// handover.Extract -> handover.Configure -> fresh store.Open + hub.NewServer + StartMaintenance
// preserves the collaboration tables in orbit.db (workspace_presence, wakeup_edges, task_review_gates,
// wake_gates, webhook_sources, human_participated_tasks) AND busd/bus.db (no_wake, schedules,
// subscriptions), and automatically recovers pending collaboration work on the target Hub.
func TestHandoverFullTableLosslessAndRecovery(t *testing.T) {
	t.Parallel()
	env := setupMultiProjectBus(t)
	col := newDispatchCollector(env)
	ctx := context.Background()

	// Pause source maintenance so we can deterministically seed pending collaboration recovery state before handover.
	env.maintCancel()
	env.maintWG.Wait()

	// 1. Seed workspace_presence = sleeping.
	code, raw := env.doAPI(t, http.MethodPut, "/api/v1/bus/presence", protocol.UpdateWorkspacePresenceRequest{
		Status: protocol.WorkspacePresenceSleeping,
		Note:   "night quiet window",
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("PUT /api/v1/bus/presence = %d: %s", code, string(raw))
	}

	// 2. Seed human-participated top-level task + finish it -> populates human_participated_tasks.
	code, raw = env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title:   "Handover Primary Task",
		Goal:    "Verify handover",
		Adapter: protocol.AdapterAgy,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create primary task = %d: %s", code, string(raw))
	}
	var tPrimary protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &tPrimary)
	dfPrimary := col.waitTask(t, tPrimary.Task.TaskID, 5*time.Second)
	finishAttemptWithReply(t, env, dfPrimary, "prov-p1", "Primary ready for handover", protocol.AttemptSucceeded)
	waitForCondition(t, 5*time.Second, "primary terminal orchestration settled", func() bool {
		unsettled, uErr := env.st.ListUnsettledAttempts(ctx)
		return uErr == nil && len(unsettled) == 0
	})

	// 3. Seed webhook_sources (HMAC) + armed wake_gates + triggered undelivered wake_gate.
	code, raw = env.doAPI(t, http.MethodPost, "/api/v1/bus/webhooks", map[string]any{
		"source_id":     "ci-handover",
		"secret_hmac":   "handover-hmac-secret",
		"mode":          "inbox",
		"topic_id":      "webhook:ci-handover",
		"fact_template": "ci:{{status}}",
		"enabled":       true,
	}, nil)
	if code != http.StatusOK && code != http.StatusCreated {
		t.Fatalf("create webhook source = %d: %s", code, string(raw))
	}

	code, raw = env.doAPI(t, http.MethodPost, "/api/v1/bus/gates", map[string]any{
		"target_mailbox":      "task:" + tPrimary.Task.TaskID,
		"title":               "Armed Handover Gate",
		"required_facts":      []string{"ci:green", "qa:passed"},
		"not_during_presence": []string{"sleeping"},
		"wake_prompt":         "Both CI and QA passed after handover",
	}, nil)
	if code != http.StatusOK && code != http.StatusCreated {
		t.Fatalf("create armed wake gate = %d: %s", code, string(raw))
	}
	var armedGate struct {
		GateID string `json:"gate_id"`
	}
	_ = json.Unmarshal(raw, &armedGate)
	now := time.Now().UnixMilli()

	// 4. Seed busd state: a no_wake direct message (via silent fanout / no_wake), an active schedule, and a subscription.
	code, raw = env.doAPI(t, http.MethodPost, "/api/v1/bus/subscribe", map[string]any{
		"action":     "subscribe",
		"mailbox_id": "task:" + tPrimary.Task.TaskID,
		"topic_id":   "hebi8:inbox",
		"wake_mode":  "never",
	}, nil)
	if code != http.StatusOK && code != http.StatusCreated {
		t.Fatalf("upsert bus subscription = %d: %s", code, string(raw))
	}
	code, raw = env.doAPI(t, http.MethodPost, "/api/v1/bus/schedule", map[string]any{
		"owner_mailbox_id": "task:" + tPrimary.Task.TaskID,
		"target_kind":      "direct",
		"target_id":        "task:" + tPrimary.Task.TaskID,
		"rule_kind":        "once",
		"run_at_ms":        now + 3600_000,
		"title":            "Handover Future Reminder",
		"body":             "Check deployment after handover",
	}, nil)
	if code != http.StatusOK && code != http.StatusCreated {
		t.Fatalf("create bus schedule = %d: %s", code, string(raw))
	}
	code, raw = env.doAPI(t, http.MethodPost, "/api/v1/bus/say", map[string]any{
		"to":   "@all",
		"wake": false,
		"body": "Silent no_wake broadcast before handover",
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("silent @all before handover = %d: %s", code, string(raw))
	}

	// 5. Fence Hub intake (draining admitted background writeGate goroutines) and fence busd,
	// then seed undelivered triggered wake_gate + undelivered fired delegation wakeup_edge + task_review_gates
	// before snapshotting bus.db and bundling orbit.sqlite.
	env.srv.SetFencedForTest(true)
	tmpBundle := shortTestDir(t, "h8oho*")
	busSnap := filepath.Join(tmpBundle, "bus.db")
	if err := env.srv.BusBridge().SetFence(ctx, true); err != nil {
		t.Fatalf("SetFence(true): %v", err)
	}
	if _, err := env.st.WriteDB().ExecContext(ctx, `
		INSERT INTO wake_gates (gate_id, target_mailbox, title, required_facts_json, satisfied_facts_json, not_during_presence_json, wake_prompt, meta_json, state, bus_delivered, created_at, updated_at, triggered_at)
		VALUES ('wg_undeliv_ho', ?, 'Undelivered Triggered Gate', '["deploy=ok"]', '{"deploy=ok":"ok"}', '[]', 'Triggered prior to handover', '{}', 'triggered', 0, ?, ?, ?)
	`, "task:"+tPrimary.Task.TaskID, now, now, now); err != nil {
		t.Fatalf("seed undelivered wake_gate: %v", err)
	}
	if _, err := env.st.WriteDB().ExecContext(ctx, `
		INSERT INTO wakeup_edges (edge_id, from_task_id, to_task_id, kind, policy, forward_delivery, payload_json, state, bus_delivered, created_at, fired_at)
		VALUES ('edg_ho_1', ?, ?, 'delegation', 'on_terminal_once', 0, '{}', 'fired', 0, ?, ?)
	`, tPrimary.Task.TaskID, tPrimary.Task.TaskID, now, now); err != nil {
		t.Fatalf("seed wakeup_edge: %v", err)
	}
	if _, err := env.st.WriteDB().ExecContext(ctx, `
		INSERT INTO task_review_gates (worker_task_id, parent_task_id, reviewer_task_id, adapter, desired_config_json, rubric, max_rounds, current_round, state, pending_step, revise_input_id, revise_attempt_id, last_verdict_summary, updated_at)
		VALUES (?, ?, '', 'agy', '{}', 'handover rubric', 2, 1, 'approved', '', '', '', 'approved pre-handover', ?)
	`, tPrimary.Task.TaskID, tPrimary.Task.TaskID, now); err != nil {
		t.Fatalf("seed review_gate: %v", err)
	}
	snapOK, err := env.srv.BusBridge().SnapshotTo(ctx, busSnap)
	if err != nil || !snapOK {
		t.Fatalf("SnapshotTo: ok=%v err=%v", snapOK, err)
	}
	writer, err := env.st.WriteDB().Conn(ctx)
	if err != nil {
		t.Fatalf("writer conn: %v", err)
	}
	srcCfg := protocol.HubConfig{
		SchemaVersion: 1,
		ListenAddr:    "127.0.0.1:4310",
		HubOrigin:     "http://127.0.0.1:4310",
		DataDir:       env.dataDir,
		ConfigDir:     filepath.Join(filepath.Dir(env.dataDir), "cfg"),
		DevOpen:       true,
	}
	bundleFile, digest, err := handover.Bundle(ctx, writer, srcCfg, tmpBundle, busSnap)
	_ = writer.Close()
	if err != nil {
		t.Fatalf("handover.Bundle: %v", err)
	}

	dstGen := filepath.Join(tmpBundle, "target-gen")
	if err := os.MkdirAll(dstGen, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := handover.Extract(bundleFile, dstGen, digest); err != nil {
		t.Fatalf("handover.Extract: %v", err)
	}
	busBin := buildRealBusdBinary(t)
	dstData := filepath.Join(dstGen, "data")
	dstCfgDir := filepath.Join(dstGen, "config")
	localDstCfg := protocol.HubConfig{
		SchemaVersion: 1,
		ListenAddr:    "127.0.0.1:4399",
		HubOrigin:     "http://127.0.0.1:4399",
		DataDir:       dstData,
		ConfigDir:     dstCfgDir,
		DevOpen:       true,
		BusBin:        busBin,
	}
	if err := handover.Configure(ctx, dstGen, "hub-node", "http://127.0.0.1:4399", localDstCfg); err != nil {
		t.Fatalf("handover.Configure: %v", err)
	}

	// 6. Open brand-new store & Hub server on extracted generation directory!
	dstStore, err := store.Open(ctx, filepath.Join(dstData, "orbit.sqlite"))
	if err != nil {
		t.Fatalf("target store.Open: %v", err)
	}
	defer dstStore.Close()

	// Check all six collaboration tables after handover.
	pres, err := dstStore.GetWorkspacePresence(ctx)
	if err != nil || pres.Status != protocol.WorkspacePresenceSleeping || pres.Note != "night quiet window" {
		t.Fatalf("workspace_presence not preserved: %+v err=%v", pres, err)
	}
	wh, err := dstStore.GetWebhookSource(ctx, "ci-handover")
	if err != nil || wh.SecretHMAC != "handover-hmac-secret" || wh.FactTemplate != "ci:{{status}}" {
		t.Fatalf("webhook_sources not preserved: %+v err=%v", wh, err)
	}
	rg, foundRG, err := dstStore.GetReviewGateByWorker(ctx, tPrimary.Task.TaskID)
	if err != nil || !foundRG || rg.Rubric != "handover rubric" || rg.State != "approved" {
		t.Fatalf("task_review_gates not preserved: %+v found=%v err=%v", rg, foundRG, err)
	}
	hpt, foundHPT, err := dstStore.GetHumanParticipatedTask(ctx, tPrimary.Task.TaskID)
	if err != nil || !foundHPT || hpt.LastEventSeq == 0 {
		t.Fatalf("human_participated_tasks not preserved: %+v found=%v err=%v", hpt, foundHPT, err)
	}
	undelivEdges, err := dstStore.ListUndeliveredFiredDelegationEdges(ctx)
	if err != nil || len(undelivEdges) != 1 || undelivEdges[0].EdgeID != "edg_ho_1" {
		t.Fatalf("wakeup_edges not preserved: %+v err=%v", undelivEdges, err)
	}
	undelivGates, err := dstStore.ListUndeliveredTriggeredWakeGates(ctx)
	if err != nil || len(undelivGates) != 1 || undelivGates[0].GateID != "wg_undeliv_ho" {
		t.Fatalf("wake_gates not preserved: %+v err=%v", undelivGates, err)
	}
	var armedState string
	if err := dstStore.ReadDB().QueryRowContext(ctx, `SELECT state FROM wake_gates WHERE gate_id = ?`, armedGate.GateID).Scan(&armedState); err != nil || armedState != "armed" {
		t.Fatalf("armed wake_gate not preserved: state=%q err=%v", armedState, err)
	}

	// Verify extracted busd/bus.db preserves no_wake direct_messages, schedules, and subscriptions!
	busDB, err := sql.Open("sqlite3", filepath.Join(dstData, "busd", "bus.db"))
	if err != nil {
		t.Fatalf("open extracted bus.db: %v", err)
	}
	defer busDB.Close()
	var noWakeCnt, schedCnt, subCnt int
	if err := busDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM direct_messages WHERE json_extract(meta_json, '$.no_wake') = 1`).Scan(&noWakeCnt); err != nil || noWakeCnt < 1 {
		t.Fatalf("expected >=1 no_wake direct_message in extracted bus.db, got %d err=%v", noWakeCnt, err)
	}
	if err := busDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM schedules WHERE state = 'active' AND title = 'Handover Future Reminder'`).Scan(&schedCnt); err != nil || schedCnt != 1 {
		t.Fatalf("expected active schedule in extracted bus.db, got %d err=%v", schedCnt, err)
	}
	if err := busDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM subscriptions WHERE topic_id = 'hebi8:inbox' AND wake_mode = 'never'`).Scan(&subCnt); err != nil || subCnt < 1 {
		t.Fatalf("expected hebi8:inbox subscription in extracted bus.db, got %d err=%v", subCnt, err)
	}
	_ = busDB.Close()

	// Boot target Hub server + StartMaintenance and verify automatic recovery delivers the pending
	// undelivered delegation edge and triggered wake_gate via the migrated busd!
	loadedDstCfg, err := protocol.LoadHubConfig(filepath.Join(dstCfgDir, "hub.yaml"))
	if err != nil {
		t.Fatalf("load target hub.yaml: %v", err)
	}
	dstSrv, err := hub.NewServer(ctx, hub.ServerOptions{
		HubConfig:           loadedDstCfg,
		Store:               dstStore,
		HeartbeatInterval:   time.Second,
		LeaseTTL:            30 * time.Second,
		MaintenanceInterval: 100 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("target NewServer: %v", err)
	}
	dstMaintCtx, dstMaintCancel := context.WithCancel(ctx)
	var dstMaintWG sync.WaitGroup
	dstSrv.StartMaintenance(dstMaintCtx, &dstMaintWG)
	defer func() {
		dstMaintCancel()
		dstSrv.Shutdown()
		dstMaintWG.Wait()
	}()

	waitForCondition(t, 8*time.Second, "target Hub StartMaintenance recovers undelivered edge & wake_gate", func() bool {
		eRem, eErr := dstStore.ListUndeliveredFiredDelegationEdges(ctx)
		gRem, gErr := dstStore.ListUndeliveredTriggeredWakeGates(ctx)
		return eErr == nil && gErr == nil && len(eRem) == 0 && len(gRem) == 0
	})
}
