package hub

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"unicode/utf8"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

func buildBusdBinaryForInternalTest(t *testing.T) string {
	t.Helper()
	name := "h8o-busd"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	outPath := filepath.Join(t.TempDir(), name)
	cmd := exec.Command("go", "build", "-o", outPath, "./cmd/h8o-busd")
	cmd.Dir = filepath.Join("..", "..", "busd")
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("build h8o-busd: %v\n%s", err, string(out))
	}
	return outPath
}

func TestWave1Internal_DLQAlertAndMultiMessageClaimCheckCap(t *testing.T) {
	ctx := context.Background()
	busBin := buildBusdBinaryForInternalTest(t)

	tmp, err := os.MkdirTemp("", "h8odlq*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmp) })
	cfgDir := filepath.Join(tmp, "cfg")
	dataDir := filepath.Join(tmp, "d")
	repoDir := filepath.Join(tmp, "repo")
	_ = os.MkdirAll(cfgDir, 0o755)
	_ = os.MkdirAll(repoDir, 0o755)

	_ = os.WriteFile(filepath.Join(cfgDir, "machines.yaml"), []byte(`schemaVersion: 1
machines:
  hub-node:
    displayName: "hub-node"
    transport: local_ws
    tokenHash: "sha256:0000"
    capabilities: [primary-dev]
`), 0o644)
	_ = os.WriteFile(filepath.Join(cfgDir, "projects.yaml"), []byte(`schemaVersion: 1
projects:
  demo-app:
    displayName: "demo-app"
    repoIdentity: "folder:demo-app"
    defaultBranch: "main"
    defaultCapability: "primary-dev"
    defaultAdapter: "agy"
    anchors:
      primary-dev:
        machine: "hub-node"
        repoPath: "`+filepath.ToSlash(repoDir)+`"
`), 0o644)

	st, err := store.Open(ctx, filepath.Join(dataDir, "orbit.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	cfg := protocol.DefaultHubConfig()
	cfg.ListenAddr = "127.0.0.1:0"
	cfg.DataDir = dataDir
	cfg.ConfigDir = cfgDir
	cfg.DevOpen = true

	srv, err := NewServer(ctx, ServerOptions{
		HubConfig: cfg,
		Store:     st,
		BusBin:    busBin,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.bus.Start(ctx); err != nil {
		t.Fatalf("start bus sidecar: %v", err)
	}
	t.Cleanup(func() {
		srv.bus.Stop()
	})

	created, err := st.CreateTask(ctx, store.CreateTaskParams{
		ProjectID:          "demo-app",
		Title:              "DLQ Receiver",
		Goal:               "Test dead letter",
		RequiredCapability: "primary-dev",
		Adapter:            protocol.AdapterAgy,
		CreatedBy:          protocol.TaskCreatedByHuman,
		MachineID:          "hub-node",
		CreateAttempt:      false,
	})
	if err != nil {
		t.Fatal(err)
	}
	mb := taskMailboxID(created.Task.TaskID)
	srv.syncBusTaskPresenceFromStore(ctx, created.Task.TaskID)

	// 1. Send 6 large messages (~2000 runes each) and verify buildWakePromptReadOnly keeps total <= 8000 runes
	//    while emitting Claim Checks for every message without silent drops.
	var msgs []busDirectMessage
	var msgIDs []string
	for i := 0; i < 6; i++ {
		envRaw := mergeAuthoritativeBusMeta(nil, busMessageEnvelope{
			ProjectID:    "demo-app",
			ProjectName:  "demo-app",
			SenderTaskID: "tsk_sender",
			SenderTitle:  "Batch Reporter",
			SenderRole:   "analyst",
			Tier:         "top_session",
		}, map[string]any{"delivery_id": "dlv_batch"}, nil)
		sayResp, err := srv.bus.Say(ctx, busSayRequest{
			ToMailboxID:   mb,
			FromMailboxID: "task:tsk_sender",
			Priority:      "urgent",
			Body:          strings.Repeat("高密度分析正文内容。", 200), // 2000 runes each
			Meta:          envRaw,
		})
		if err != nil {
			t.Fatalf("bus say[%d]: %v", i, err)
		}
		msgs = append(msgs, sayResp.Message)
		msgIDs = append(msgIDs, sayResp.Message.MsgID)
	}
	tkMulti := busWakeTicket{
		TicketID:  "wt_multi_cap",
		MailboxID: mb,
		Reason:    "direct_message",
		MsgIDs:    msgIDs,
	}
	prompt, ok := srv.bus.buildWakePromptReadOnly(tkMulti, busInspectWakeResponse{
		Ticket:   tkMulti,
		Messages: msgs,
	})
	if !ok {
		t.Fatal("expected buildWakePromptReadOnly ok=true")
	}
	if n := utf8.RuneCountInString(prompt); n > maxWakeTicketTotalRunes {
		t.Fatalf("expected multi-message wake prompt <= %d runes, got %d", maxWakeTicketTotalRunes, n)
	}
	for _, mid := range msgIDs {
		if !strings.Contains(prompt, mid) {
			t.Fatalf("expected wake prompt to retain Claim Check for msg_id=%s, got:\n%s", mid, prompt)
		}
	}
	if !strings.Contains(prompt, "bus_read(include_read=true)") || !strings.Contains(prompt, "dlv_batch") {
		t.Fatalf("expected Claim Check instructions and delivery_id pointer, got:\n%s", prompt)
	}

	// 2. Verify nackWakeWithAlert only creates an Orbit inbox alert + EventTaskBlocked when busd
	//    transitions the wake ticket to dead-letter state='failed' (attempt 5).
	//    (busd/internal/store/store_test.go independently verifies the 5-attempt NACK -> 'failed' transition + HoL release.)
	var nackCount atomic.Int32
	fakeBusd := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/wake/nack" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		n := int(nackCount.Add(1))
		state := "pending"
		if n >= 5 {
			state = "failed"
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(busNackWakeResponse{
			Ticket: busWakeTicket{
				TicketID:  "wt_dlq_1",
				MailboxID: mb,
				Reason:    "direct_message",
				MsgIDs:    msgIDs[:1],
				State:     state,
				Attempts:  n,
				LastError: "simulated persistent delivery error",
			},
		})
	}))
	defer fakeBusd.Close()

	dlqBridge := newBusBridge(srv, BusBridgeConfig{})
	dlqBridge.enabled = true
	dlqBridge.baseURL = fakeBusd.URL
	dlqBridge.httpClient = fakeBusd.Client()

	tk := busWakeTicket{
		TicketID:  "wt_dlq_1",
		MailboxID: mb,
		Reason:    "direct_message",
		MsgIDs:    msgIDs[:1],
		LeaseSeq:  1,
	}
	for attempt := 1; attempt <= 5; attempt++ {
		dlqBridge.nackWakeWithAlert(ctx, created.Task.TaskID, tk, "test-owner", "simulated persistent delivery error", 1)
		if attempt < 5 {
			var openNow int
			_ = st.ReadDB().QueryRowContext(ctx, `
				SELECT COUNT(*) FROM inbox_items WHERE task_id = ? AND category = 'task_blocked' AND state = 'open'
			`, created.Task.TaskID).Scan(&openNow)
			if openNow != 0 {
				t.Fatalf("attempt %d: did not expect DLQ alert before 5th failure, got %d", attempt, openNow)
			}
		}
	}

	var openCount, evCount int
	if err := st.ReadDB().QueryRowContext(ctx, `
		SELECT COUNT(*) FROM inbox_items WHERE task_id = ? AND category = 'task_blocked' AND state = 'open'
	`, created.Task.TaskID).Scan(&openCount); err != nil || openCount != 1 {
		t.Fatalf("expected 1 open task_blocked inbox item after DLQ, got %d (err=%v)", openCount, err)
	}
	if err := st.ReadDB().QueryRowContext(ctx, `
		SELECT COUNT(*) FROM events WHERE task_id = ? AND kind = ?
	`, created.Task.TaskID, string(protocol.EventTaskBlocked)).Scan(&evCount); err != nil || evCount != 1 {
		t.Fatalf("expected 1 EventTaskBlocked event after DLQ, got %d (err=%v)", evCount, err)
	}

	// Verify mergeAuthoritativeBusMeta never leaks forged envelope
	forged := json.RawMessage(`{"envelope":{"project_id":"evil","tier":"hebi8","auto_hop_count":0},"keep":true}`)
	merged := mergeAuthoritativeBusMeta(forged, busMessageEnvelope{
		ProjectID:    "demo-app",
		Tier:         "leaf_worker",
		AutoHopCount: 3,
	}, nil, nil)
	parsedEnv, ok := parseBusMessageEnvelope(merged)
	if !ok || parsedEnv.ProjectID != "demo-app" || parsedEnv.Tier != "leaf_worker" || parsedEnv.AutoHopCount != 3 {
		t.Fatalf("forged envelope survived merge: %+v", parsedEnv)
	}
}
