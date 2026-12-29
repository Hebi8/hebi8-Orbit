package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/testutil"
)

func TestCLICommands_VersionTasksApprovalsPAArtifactsDoctor(t *testing.T) {
	ctx := context.Background()

	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/health", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"ok":true,"version":"0.2.0"}`))
	})
	mux.HandleFunc("GET /api/bootstrap", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(protocol.BootstrapResponse{
			WorkspaceName: "Home LAN",
			ActiveTasks: []protocol.TaskSummary{
				{TaskID: "tsk_1", ProjectID: "demo-app", Title: "Demo task", State: protocol.TaskStateRunning, PreferredAdapter: protocol.AdapterClaude},
			},
		})
	})
	mux.HandleFunc("POST /api/projects/demo-app/tasks", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Orbit-Request") != "1" {
			t.Errorf("missing X-Orbit-Request header")
		}
		var req protocol.CreateTaskRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.Adapter != protocol.AdapterCodex || req.Config["thought_level"] != "high" {
			t.Errorf("unexpected create task payload: %+v", req)
		}
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(protocol.CreateTaskResponse{
			Task: protocol.TaskSummary{
				TaskID:           "tsk_new",
				ProjectID:        "demo-app",
				Goal:             req.Goal,
				State:            protocol.TaskStateQueued,
				PreferredAdapter: req.Adapter,
			},
			Attempt: &protocol.AttemptView{AttemptID: "att_1", MachineID: "hub-node"},
		})
	})
	mux.HandleFunc("GET /api/approvals", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"approvals": []protocol.ApprovalView{
				{
					ApprovalID:    "apr_1",
					ProjectID:     "demo-app",
					AttemptID:     "att_1",
					PayloadSHA256: "sha_demo",
					State:         protocol.ApprovalPending,
					ActionName:    "run deploy",
					Options:       []protocol.ApprovalOption{{ID: "allow_once_opt", Kind: "allow_once"}},
				},
			},
		})
	})
	mux.HandleFunc("POST /api/approvals/apr_1/decide", func(w http.ResponseWriter, r *http.Request) {
		var req protocol.DecideApprovalRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.OptionID != "allow_once_opt" || req.ExpectedAttemptID != "att_1" || req.ExpectedPayloadSHA256 != "sha_demo" {
			t.Errorf("unexpected decide payload: %+v", req)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
	})
	mux.HandleFunc("POST /api/projects/_pa/tasks", func(w http.ResponseWriter, r *http.Request) {
		var req protocol.CreateTaskRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.Goal != "status?" || len(req.ReferencedTaskIDs) != 1 || req.ReferencedTaskIDs[0] != "tsk_1" {
			t.Errorf("unexpected _pa create task payload: %+v", req)
		}
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(protocol.CreateTaskResponse{
			Task: protocol.TaskSummary{
				TaskID:    "tsk_pa_1",
				ProjectID: protocol.PAProjectID,
				Goal:      req.Goal,
				State:     protocol.TaskStateRunning,
			},
			Attempt: &protocol.AttemptView{AttemptID: "att_pa_1", State: protocol.AttemptRunning},
		})
	})
	mux.HandleFunc("GET /api/tasks/tsk_pa_1/timeline", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(protocol.TaskTimelineResponse{
			Task: protocol.TaskSummary{TaskID: "tsk_pa_1", ProjectID: protocol.PAProjectID, State: protocol.TaskStateDone},
			Attempts: []protocol.AttemptView{
				{AttemptID: "att_pa_1", State: protocol.AttemptSucceeded},
			},
		})
	})
	mux.HandleFunc("GET /api/attempts/att_pa_1/raw", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(protocol.AttemptRawEventsResponse{
			AttemptID: "att_pa_1",
			Events: []protocol.EventRecord{
				{Seq: 1, Kind: protocol.EventACPMessageBatch, Payload: map[string]any{"text": "一切正常，1 个任务在跑。"}},
			},
		})
	})
	mux.HandleFunc("POST /api/pa/brief", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(protocol.PABriefResponse{
			Summary: "工作区简报：1 个进行中任务",
		})
	})
	mux.HandleFunc("POST /api/pa/chat", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(protocol.PAChatResponse{
			AssistantMessage: protocol.PAMessage{Content: "legacy reply"},
		})
	})
	mux.HandleFunc("GET /api/artifacts", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(protocol.ListArtifactsResponse{
			Artifacts: []protocol.GlobalArtifactView{
				{ArtifactID: "blob:abc:plan.md", Kind: "markdown", Title: "plan.md", ProjectID: "demo-app", ProjectName: "Demo", Locator: "docs/plan.md"},
			},
		})
	})

	ts := httptest.NewServer(mux)
	defer ts.Close()

	runCmd := func(args ...string) string {
		t.Helper()
		var out, errBuf bytes.Buffer
		if err := run(ctx, args, &out, &errBuf); err != nil {
			t.Fatalf("h8o %v failed: %v (stderr=%s)", args, err, errBuf.String())
		}
		return out.String()
	}

	if out := runCmd("version"); !strings.Contains(out, "h8o ") {
		t.Fatalf("unexpected version output: %q", out)
	}
	if out := runCmd("tasks", "list", "--hub", ts.URL); !strings.Contains(out, "tsk_1") {
		t.Fatalf("expected tsk_1 in tasks list: %q", out)
	}
	if out := runCmd("tasks", "new", "--hub", ts.URL, "--project", "demo-app", "--adapter", "codex", "--effort", "high", "--goal", "write tests"); !strings.Contains(out, "tsk_new") {
		t.Fatalf("expected tsk_new in tasks new: %q", out)
	}
	if out := runCmd("approvals", "allow", "--hub", ts.URL, "apr_1"); !strings.Contains(out, "allow_once_opt") {
		t.Fatalf("expected allow_once_opt in approvals allow: %q", out)
	}
	if out := runCmd("pa", "--hub", ts.URL, "--ref", "tsk_1", "status?"); !strings.Contains(out, "一切正常") {
		t.Fatalf("unexpected pa output: %q", out)
	}
	if out := runCmd("pa", "--hub", ts.URL, "--brief"); !strings.Contains(out, "工作区简报") {
		t.Fatalf("unexpected pa --brief output: %q", out)
	}
	if out := runCmd("artifacts", "--hub", ts.URL); !strings.Contains(out, "plan.md") {
		t.Fatalf("expected plan.md in artifacts: %q", out)
	}
	if out := runCmd("doctor", "--hub", ts.URL); !strings.Contains(out, "[OK  ] hub") {
		t.Fatalf("expected hub OK in doctor: %q", out)
	}
	if out := runCmd("open", "--hub", ts.URL, "--print"); strings.TrimSpace(out) != ts.URL {
		t.Fatalf("expected %q from open --print, got %q", ts.URL, out)
	}
}

func TestResolveHubDefaultsReadsClientYAML(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "client.yaml")
	if err := os.WriteFile(cfgPath, []byte("hubUrl: https://orbit.example.ts.net/\n"), 0o600); err != nil {
		t.Fatalf("write client.yaml: %v", err)
	}
	t.Setenv("ORBIT_HUB_URL", "")
	t.Setenv("ORBIT_DEV_TOKEN", "")
	hubURL, _, _ := resolveHubDefaults(dir, "", "", "")
	if hubURL != "https://orbit.example.ts.net" {
		t.Fatalf("expected client.yaml hubUrl, got %q", hubURL)
	}
}

func TestCLIHebi8Commands(t *testing.T) {
	ctx := context.Background()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/hebi8/main", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(protocol.Hebi8MainResponse{
			Task: protocol.TaskSummary{
				TaskID:    "tsk_hebi8_main",
				ProjectID: protocol.PAProjectID,
				Title:     "Hebi8",
				State:     protocol.TaskStateDone,
			},
		})
	})
	mux.HandleFunc("POST /api/tasks/tsk_hebi8_main/followup", func(w http.ResponseWriter, r *http.Request) {
		var req protocol.FollowupTaskRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.Message != "hello hebi8" {
			t.Errorf("unexpected hebi8 message: %q", req.Message)
		}
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(protocol.FollowupTaskResponse{
			Mode:       protocol.FollowupModeQueue,
			Task:       protocol.TaskSummary{TaskID: "tsk_hebi8_main", ProjectID: protocol.PAProjectID, State: protocol.TaskStateRunning},
			Attempt:    &protocol.AttemptView{AttemptID: "att_h1", State: protocol.AttemptRunning},
			Dispatched: true,
		})
	})
	mux.HandleFunc("GET /api/tasks/tsk_hebi8_main/timeline", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(protocol.TaskTimelineResponse{
			Task: protocol.TaskSummary{TaskID: "tsk_hebi8_main", ProjectID: protocol.PAProjectID, State: protocol.TaskStateDone},
			Attempts: []protocol.AttemptView{
				{AttemptID: "att_h1", State: protocol.AttemptSucceeded},
			},
		})
	})
	mux.HandleFunc("GET /api/attempts/att_h1/raw", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(protocol.AttemptRawEventsResponse{
			AttemptID: "att_h1",
			Events: []protocol.EventRecord{
				{Seq: 1, Kind: protocol.EventACPMessageBatch, Payload: map[string]any{"text": "收到，我是 Hebi8。"}},
			},
		})
	})
	mux.HandleFunc("POST /api/hebi8/fold", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(protocol.Hebi8FoldResponse{
			TaskID: "tsk_hebi8_main",
			Segment: protocol.Hebi8LineNode{
				ID:           "seg_11223344",
				Kind:         protocol.Hebi8NodeSegment,
				Title:        "阶段复盘",
				AttemptRange: &protocol.Hebi8AttemptRange{TurnCount: 3},
			},
		})
	})
	mux.HandleFunc("GET /api/hebi8/line/seg_11223344/expand", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(protocol.Hebi8ExpandResponse{
			Node: protocol.Hebi8LineNode{
				ID:    "seg_11223344",
				Kind:  protocol.Hebi8NodeSegment,
				Level: 0,
				Title: "阶段复盘",
			},
			Summary:    "我整理了三个核心结论。",
			TotalTurns: 1,
			Turns: []protocol.Hebi8RawTurn{
				{AttemptID: "att_h1", AttemptNo: 1, UserPrompt: "hello hebi8", AssistantReply: "收到，我是 Hebi8。"},
			},
		})
	})
	mux.HandleFunc("POST /api/hebi8/line/seg_11223344/pin", func(w http.ResponseWriter, r *http.Request) {
		var req protocol.Hebi8PinRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		pins := []string{}
		if req.Pinned {
			pins = []string{"seg_11223344"}
		}
		_ = json.NewEncoder(w).Encode(protocol.Hebi8PinResponse{
			NodeID: "seg_11223344",
			Pinned: req.Pinned,
			Pins:   pins,
		})
	})

	ts := httptest.NewServer(mux)
	defer ts.Close()

	runCmd := func(args ...string) string {
		t.Helper()
		var out, errBuf bytes.Buffer
		if err := run(ctx, args, &out, &errBuf); err != nil {
			t.Fatalf("h8o %v failed: %v (stderr=%s)", args, err, errBuf.String())
		}
		return out.String()
	}

	if out := runCmd("hebi8", "--hub", ts.URL, "hello hebi8"); !strings.Contains(out, "我是 Hebi8") {
		t.Fatalf("unexpected hebi8 chat output: %q", out)
	}
	if out := runCmd("pa", "--hub", ts.URL, "hello hebi8"); !strings.Contains(out, "我是 Hebi8") {
		t.Fatalf("unexpected pa alias output: %q", out)
	}
	if out := runCmd("hebi8", "fold", "--hub", ts.URL); !strings.Contains(out, "seg_11223344") {
		t.Fatalf("unexpected hebi8 fold output: %q", out)
	}
	if out := runCmd("hebi8", "expand", "--hub", ts.URL, "seg_11223344"); !strings.Contains(out, "我整理了三个核心结论") || !strings.Contains(out, "hello hebi8") {
		t.Fatalf("unexpected hebi8 expand output: %q", out)
	}
	if out := runCmd("hebi8", "pin", "--hub", ts.URL, "seg_11223344"); !strings.Contains(out, "Pinned seg_11223344") {
		t.Fatalf("unexpected hebi8 pin output: %q", out)
	}
	if out := runCmd("hebi8", "pin", "--hub", ts.URL, "--unpin", "seg_11223344"); !strings.Contains(out, "Unpinned seg_11223344") {
		t.Fatalf("unexpected hebi8 unpin output: %q", out)
	}
}

func TestCLIHebi8MainErrorDoesNotFallbackAndPassesMachine(t *testing.T) {
	ctx := context.Background()

	// 1. 500 on GET /api/hebi8/main MUST return error and NEVER fall back to POST /api/projects/_pa/tasks
	createdLegacy := false
	mux500 := http.NewServeMux()
	mux500.HandleFunc("GET /api/hebi8/main", func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"code":"ERR_INTERNAL","message":"db busy"}`, http.StatusInternalServerError)
	})
	mux500.HandleFunc("POST /api/projects/_pa/tasks", func(w http.ResponseWriter, r *http.Request) {
		createdLegacy = true
		http.Error(w, "should not be called", http.StatusTeapot)
	})
	ts500 := httptest.NewServer(mux500)
	defer ts500.Close()

	var out, errBuf bytes.Buffer
	if err := run(ctx, []string{"hebi8", "--hub", ts500.URL, "--no-wait", "hi"}, &out, &errBuf); err == nil {
		t.Fatalf("expected error on 500 from /api/hebi8/main")
	}
	if createdLegacy {
		t.Fatalf("P2-16 REGRESSION: h8o hebi8 fell back to POST /api/projects/_pa/tasks on HTTP 500")
	}

	// 2. 404 on GET /api/hebi8/main falls back cleanly to POST /api/projects/_pa/tasks
	mux404 := http.NewServeMux()
	mux404.HandleFunc("GET /api/hebi8/main", func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	})
	mux404.HandleFunc("POST /api/projects/_pa/tasks", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(protocol.CreateTaskResponse{
			Task:    protocol.TaskSummary{TaskID: "tsk_legacy_pa"},
			Attempt: &protocol.AttemptView{AttemptID: "att_l1"},
		})
	})
	ts404 := httptest.NewServer(mux404)
	defer ts404.Close()

	out.Reset()
	errBuf.Reset()
	if err := run(ctx, []string{"hebi8", "--hub", ts404.URL, "--no-wait", "hi"}, &out, &errBuf); err != nil {
		t.Fatalf("expected 404 legacy fallback to succeed, got %v", err)
	}
	if !strings.Contains(out.String(), "tsk_legacy_pa") {
		t.Fatalf("expected tsk_legacy_pa in output, got %q", out.String())
	}

	// 3. P1-7: --machine flag is forwarded in FollowupTaskRequest.MachineID
	var gotMachine string
	muxMachine := http.NewServeMux()
	muxMachine.HandleFunc("GET /api/hebi8/main", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(protocol.Hebi8MainResponse{
			Task: protocol.TaskSummary{TaskID: "tsk_hebi8_main", ProjectID: protocol.PAProjectID},
		})
	})
	muxMachine.HandleFunc("POST /api/tasks/tsk_hebi8_main/followup", func(w http.ResponseWriter, r *http.Request) {
		var req protocol.FollowupTaskRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		gotMachine = req.MachineID
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(protocol.FollowupTaskResponse{
			Mode:    protocol.FollowupModeQueue,
			Task:    protocol.TaskSummary{TaskID: "tsk_hebi8_main"},
			Attempt: &protocol.AttemptView{AttemptID: "att_m1"},
		})
	})
	tsMachine := httptest.NewServer(muxMachine)
	defer tsMachine.Close()

	out.Reset()
	errBuf.Reset()
	if err := run(ctx, []string{"hebi8", "--hub", tsMachine.URL, "--machine", "gpu-box", "--no-wait", "hi"}, &out, &errBuf); err != nil {
		t.Fatalf("expected --machine followup to succeed, got %v", err)
	}
	if gotMachine != "gpu-box" {
		t.Fatalf("P1-7 REGRESSION: expected MachineID=gpu-box, got %q", gotMachine)
	}
}

func TestCLITasksWatchChildReviewGateAndBusGatesWebhooks(t *testing.T) {
	ctx := context.Background()
	var gotTask protocol.CreateTaskRequest
	var gotChild protocol.CreateChildTaskRequest
	var gotGateCreate, gotGateSignal, gotWebhookUpsert map[string]any
	var cancelledGateID, deletedWebhookID string

	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/projects/demo-app/tasks", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&gotTask)
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(protocol.CreateTaskResponse{
			Task: protocol.TaskSummary{TaskID: "tsk_top_1", ProjectID: "demo-app", RootTaskID: gotTask.DelegatedByTaskID},
		})
	})
	mux.HandleFunc("POST /api/tasks/tsk_top_1/children", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&gotChild)
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(protocol.CreateTaskResponse{
			Task: protocol.TaskSummary{TaskID: "tsk_child_1", ParentTaskID: "tsk_top_1", ProjectID: "demo-app"},
		})
	})
	mux.HandleFunc("POST /api/v1/bus/gates", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&gotGateCreate)
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{"gate_id": "wgt_1", "state": "armed"})
	})
	mux.HandleFunc("GET /api/v1/bus/gates", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"gates": []any{}})
	})
	mux.HandleFunc("POST /api/v1/bus/gates/signal", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&gotGateSignal)
		_ = json.NewEncoder(w).Encode(map[string]any{"updated": 1, "triggered": []any{}})
	})
	mux.HandleFunc("DELETE /api/v1/bus/gates/wgt_1", func(w http.ResponseWriter, r *http.Request) {
		cancelledGateID = "wgt_1"
		_ = json.NewEncoder(w).Encode(map[string]any{"gate_id": "wgt_1", "state": "cancelled"})
	})
	mux.HandleFunc("POST /api/v1/bus/webhooks", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&gotWebhookUpsert)
		_ = json.NewEncoder(w).Encode(map[string]any{"source_id": "ci-hook", "has_secret": true})
	})
	mux.HandleFunc("GET /api/v1/bus/webhooks", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"webhooks": []any{}})
	})
	mux.HandleFunc("DELETE /api/v1/bus/webhooks/ci-hook", func(w http.ResponseWriter, r *http.Request) {
		deletedWebhookID = "ci-hook"
		_ = json.NewEncoder(w).Encode(map[string]any{"source_id": "ci-hook", "deleted": true})
	})

	ts := httptest.NewServer(mux)
	defer ts.Close()

	runCmd := func(args ...string) string {
		t.Helper()
		var out, errBuf bytes.Buffer
		if err := run(ctx, args, &out, &errBuf); err != nil {
			t.Fatalf("h8o %v failed: %v (stderr=%s)", args, err, errBuf.String())
		}
		return out.String()
	}

	runCmd("tasks", "create", "--hub", ts.URL, "--project", "demo-app", "--from-task", "tsk_hebi8", "--watch", "--goal", "Build API")
	if gotTask.DelegatedByTaskID != "tsk_hebi8" || !gotTask.NotifyUpstream {
		t.Fatalf("unexpected tasks create --from-task --watch payload: %+v", gotTask)
	}

	runCmd("child", "spawn", "--hub", ts.URL, "--parent", "tsk_top_1",
		"--settle-policy", "barrier", "--barrier-group", "grp-a", "--after", "tsk_prev",
		"--review-adapter", "claude", "--review-model", "opus", "--review-effort", "high",
		"--review-rubric", "Check edge cases", "--review-max-rounds", "2", "--goal", "Write worker")
	if gotChild.SettlePolicy != "barrier" || gotChild.BarrierGroup != "grp-a" || gotChild.AfterTaskID != "tsk_prev" ||
		gotChild.ReviewGate == nil || gotChild.ReviewGate.Adapter != protocol.AdapterClaude || gotChild.ReviewGate.Rubric != "Check edge cases" || gotChild.ReviewGate.MaxRounds != 2 {
		t.Fatalf("unexpected child spawn payload: %+v", gotChild)
	}

	runCmd("bus", "gate", "create", "--hub", ts.URL, "--target", "spawn:demo-app", "--title", "Release", "--fact", "f1,f2", "--not-during", "sleeping", "--prompt", "Ship it")
	if gotGateCreate["target_mailbox"] != "spawn:demo-app" || gotGateCreate["wake_prompt"] != "Ship it" {
		t.Fatalf("unexpected bus gate create payload: %+v", gotGateCreate)
	}
	runCmd("bus", "gate", "list", "--hub", ts.URL, "--state", "armed")
	runCmd("bus", "gate", "signal", "--hub", ts.URL, "--fact", "f1", "--evidence", "ok")
	if gotGateSignal["fact"] != "f1" {
		t.Fatalf("unexpected bus gate signal payload: %+v", gotGateSignal)
	}
	runCmd("bus", "gate", "cancel", "--hub", ts.URL, "--id", "wgt_1")
	if cancelledGateID != "wgt_1" {
		t.Fatalf("expected gate wgt_1 cancelled")
	}

	runCmd("bus", "webhook", "upsert", "--hub", ts.URL, "--source", "ci-hook", "--secret", "s3cr3t", "--mode", "inbox", "--fact-template", "ci:{{status}}")
	if gotWebhookUpsert["source_id"] != "ci-hook" || gotWebhookUpsert["mode"] != "inbox" || gotWebhookUpsert["fact_template"] != "ci:{{status}}" {
		t.Fatalf("unexpected bus webhook upsert payload: %+v", gotWebhookUpsert)
	}
	runCmd("bus", "webhook", "list", "--hub", ts.URL)
	runCmd("bus", "webhook", "delete", "--hub", ts.URL, "--source", "ci-hook")
	if deletedWebhookID != "ci-hook" {
		t.Fatalf("expected webhook ci-hook deleted")
	}
}

func TestCLICommands_Hebi8Inbox(t *testing.T) {
	ctx := context.Background()
	var gotAck protocol.Hebi8InboxAckRequest

	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/hebi8/inbox", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(protocol.Hebi8InboxResponse{
			UnreadCount: 2,
			MaxEventSeq: 42,
			Items: []protocol.Hebi8InboxItem{
				{
					TaskID:           "tsk_top_1",
					ProjectID:        "demo-app",
					Title:            "Top Task",
					IsChild:          false,
					State:            protocol.TaskStateWaitingApproval,
					LastSummary:      "Waiting for approval",
					LastEventSeq:     41,
					LatestDeliveryID: "dlv_1",
				},
				{
					TaskID:       "tsk_child_1",
					ProjectID:    "demo-app",
					Title:        "Child Task",
					IsChild:      true,
					ParentTaskID: "tsk_top_1",
					State:        protocol.TaskStateInReview,
					LastSummary:  "Finished revision",
					LastEventSeq: 42,
				},
			},
		})
	})
	mux.HandleFunc("POST /api/hebi8/inbox/ack", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&gotAck)
		_ = json.NewEncoder(w).Encode(protocol.Hebi8InboxAckResponse{
			AckedCount:  2,
			UnreadCount: 0,
		})
	})

	ts := httptest.NewServer(mux)
	defer ts.Close()

	var out, errBuf bytes.Buffer
	if err := run(ctx, []string{"hebi8", "inbox", "--hub", ts.URL}, &out, &errBuf); err != nil {
		t.Fatalf("h8o hebi8 inbox failed: %v (stderr=%s)", err, errBuf.String())
	}
	if !strings.Contains(out.String(), "tsk_top_1") || !strings.Contains(out.String(), "tsk_child_1") {
		t.Fatalf("unexpected hebi8 inbox output:\n%s", out.String())
	}

	out.Reset()
	errBuf.Reset()
	if err := run(ctx, []string{"hebi8", "inbox", "--hub", ts.URL, "--ack"}, &out, &errBuf); err != nil {
		t.Fatalf("h8o hebi8 inbox --ack failed: %v (stderr=%s)", err, errBuf.String())
	}
	if gotAck.UpToSeq != 42 {
		t.Fatalf("expected ack upToSeq=42, got %+v", gotAck)
	}
	if !strings.Contains(out.String(), "Acknowledged 2") {
		t.Fatalf("unexpected hebi8 inbox --ack output:\n%s", out.String())
	}
}

func TestCLICommands_Hebi8InboxAckSafety(t *testing.T) {
	ctx := context.Background()
	var (
		inboxResp protocol.Hebi8InboxResponse
		postCount int
		gotAck    protocol.Hebi8InboxAckRequest
	)

	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/hebi8/inbox", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(inboxResp)
	})
	mux.HandleFunc("POST /api/hebi8/inbox/ack", func(w http.ResponseWriter, r *http.Request) {
		postCount++
		gotAck = protocol.Hebi8InboxAckRequest{}
		_ = json.NewDecoder(r.Body).Decode(&gotAck)
		_ = json.NewEncoder(w).Encode(protocol.Hebi8InboxAckResponse{
			AckedCount:  1,
			UpToSeq:     gotAck.UpToSeq,
			UnreadCount: 0,
		})
	})

	ts := httptest.NewServer(mux)
	defer ts.Close()

	// 1. Empty GET snapshot with --ack (no --all / --up-to-seq) MUST NOT send POST /api/hebi8/inbox/ack!
	inboxResp = protocol.Hebi8InboxResponse{
		Items:       []protocol.Hebi8InboxItem{},
		MaxEventSeq: 0,
		UnreadCount: 0,
	}
	var out, errBuf bytes.Buffer
	if err := run(ctx, []string{"hebi8", "inbox", "--hub", ts.URL, "--ack"}, &out, &errBuf); err != nil {
		t.Fatalf("empty snapshot --ack failed: %v (stderr=%s)", err, errBuf.String())
	}
	if postCount != 0 {
		t.Fatalf("expected 0 POST calls on empty snapshot --ack, got %d (last=%+v)", postCount, gotAck)
	}

	// 2. Empty snapshot with --ack --json ALSO MUST NOT send POST.
	out.Reset()
	errBuf.Reset()
	if err := run(ctx, []string{"hebi8", "inbox", "--hub", ts.URL, "--ack", "--json"}, &out, &errBuf); err != nil {
		t.Fatalf("empty snapshot --ack --json failed: %v (stderr=%s)", err, errBuf.String())
	}
	if postCount != 0 {
		t.Fatalf("expected 0 POST calls on empty snapshot --ack --json, got %d", postCount)
	}

	// 3. Explicit --ack --all on empty snapshot sends POST with All=true.
	out.Reset()
	errBuf.Reset()
	if err := run(ctx, []string{"hebi8", "inbox", "--hub", ts.URL, "--ack", "--all"}, &out, &errBuf); err != nil {
		t.Fatalf("empty snapshot --ack --all failed: %v (stderr=%s)", err, errBuf.String())
	}
	if postCount != 1 || !gotAck.All || gotAck.UpToSeq != 0 || len(gotAck.TaskIDs) != 0 {
		t.Fatalf("expected explicit --ack --all to POST {all:true}, got postCount=%d req=%+v", postCount, gotAck)
	}

	// 4. --ack --task tsk_top_1 without --up-to-seq MUST carry tsk_top_1's exact snapshot lastEventSeq (41, NOT 0 or 55)!
	postCount = 0
	inboxResp = protocol.Hebi8InboxResponse{
		UnreadCount: 2,
		MaxEventSeq: 55,
		Items: []protocol.Hebi8InboxItem{
			{
				TaskID:       "tsk_top_1",
				ProjectID:    "demo-app",
				Title:        "Top 1",
				State:        protocol.TaskStateInReview,
				LastEventSeq: 41,
				Hebi8AckSeq:  0,
			},
			{
				TaskID:       "tsk_top_2",
				ProjectID:    "demo-app",
				Title:        "Top 2",
				State:        protocol.TaskStateInReview,
				LastEventSeq: 55,
				Hebi8AckSeq:  0,
			},
		},
	}
	out.Reset()
	errBuf.Reset()
	if err := run(ctx, []string{"hebi8", "inbox", "--hub", ts.URL, "--ack", "--task", "tsk_top_1"}, &out, &errBuf); err != nil {
		t.Fatalf("--ack --task tsk_top_1 failed: %v (stderr=%s)", err, errBuf.String())
	}
	if postCount != 1 || gotAck.UpToSeq != 41 || len(gotAck.TaskIDs) != 1 || gotAck.TaskIDs[0] != "tsk_top_1" {
		t.Fatalf("expected --ack --task tsk_top_1 to bound upToSeq=41, got postCount=%d req=%+v", postCount, gotAck)
	}

	// 5. --ack --task tsk_not_in_snapshot (0 matching unread) MUST NOT send POST!
	postCount = 0
	out.Reset()
	errBuf.Reset()
	if err := run(ctx, []string{"hebi8", "inbox", "--hub", ts.URL, "--ack", "--task", "tsk_unmatched"}, &out, &errBuf); err != nil {
		t.Fatalf("--ack --task unmatched failed: %v (stderr=%s)", err, errBuf.String())
	}
	if postCount != 0 {
		t.Fatalf("expected 0 POST calls when --task has no matching unread item in snapshot, got %d (req=%+v)", postCount, gotAck)
	}

	// 6. --ack --all --task tsk_unmatched (0 matching unread even with --all flag) MUST ALSO NOT send POST!
	postCount = 0
	out.Reset()
	errBuf.Reset()
	if err := run(ctx, []string{"hebi8", "inbox", "--hub", ts.URL, "--ack", "--all", "--task", "tsk_unmatched"}, &out, &errBuf); err != nil {
		t.Fatalf("--ack --all --task unmatched failed: %v (stderr=%s)", err, errBuf.String())
	}
	if postCount != 0 {
		t.Fatalf("expected 0 POST calls when --all --task has 0 matching unread items, got %d (req=%+v)", postCount, gotAck)
	}
}

func TestTasksShowTokenUsage(t *testing.T) {
	ctx := context.Background()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/tasks/tsk_usage/timeline", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(protocol.TaskTimelineResponse{
			Task: protocol.TaskSummary{
				TaskID:           "tsk_usage",
				ProjectID:        "demo-app",
				Goal:             "measure tokens",
				State:            protocol.TaskStateCancelled,
				PreferredAdapter: protocol.AdapterClaude,
			},
			TokenUsage: &protocol.TaskTokenUsageSummary{
				Self: &protocol.TokenUsage{
					Input:       18410,
					CachedRead:  12015,
					CachedWrite: 518,
					Output:      1254,
					Thought:     320,
				},
				Children: &protocol.TokenUsage{
					Input:      6400,
					CachedRead: 4000,
					Output:     310,
				},
				Total: &protocol.TokenUsage{
					Input:       24810,
					CachedRead:  16015,
					CachedWrite: 518,
					Output:      1564,
					Thought:     320,
				},
				ChildCount:     1,
				ColdResetCount: 1,
			},
			Children: []protocol.ChildTaskView{
				{
					TaskID: "tsk_child_1",
					Title:  "Subprobe",
					State:  protocol.TaskStateDone,
					TokenUsage: &protocol.TokenUsage{
						Input:      6400,
						CachedRead: 4000,
						Output:     310,
					},
					ColdResetCount: 1,
				},
			},
			Attempts: []protocol.AttemptView{
				{
					AttemptNo:  1,
					AttemptID:  "att_nil",
					State:      protocol.AttemptSucceeded,
					MachineID:  "hub-node",
					Adapter:    protocol.AdapterClaude,
					TokenUsage: nil,
				},
				{
					AttemptNo:          2,
					AttemptID:          "att_full",
					State:              protocol.AttemptCancelled,
					MachineID:          "hub-node",
					Adapter:            protocol.AdapterClaude,
					SessionResetReason: protocol.SessionResetResumeFallback,
					TokenUsage: &protocol.TokenUsage{
						Input:       18400,
						CachedRead:  12000,
						CachedWrite: 500,
						Output:      1250,
						Thought:     320,
					},
				},
				{
					AttemptNo: 3,
					AttemptID: "att_cache_write_only",
					State:     protocol.AttemptFailed,
					MachineID: "hub-node",
					Adapter:   protocol.AdapterClaude,
					TokenUsage: &protocol.TokenUsage{
						CachedWrite: 18,
					},
				},
				{
					AttemptNo:  4,
					AttemptID:  "att_zero",
					State:      protocol.AttemptNeedsVerification,
					MachineID:  "hub-node",
					Adapter:    protocol.AdapterClaude,
					TokenUsage: &protocol.TokenUsage{},
				},
				{
					AttemptNo: 5,
					AttemptID: "att_clamp",
					State:     protocol.AttemptSucceeded,
					MachineID: "hub-node",
					Adapter:   protocol.AdapterClaude,
					TokenUsage: &protocol.TokenUsage{
						Input:      10,
						CachedRead: 15,
						Output:     4,
					},
				},
			},
		})
	})

	ts := httptest.NewServer(mux)
	defer ts.Close()

	var out, errBuf bytes.Buffer
	if err := run(ctx, []string{"tasks", "show", "--hub", ts.URL, "tsk_usage"}, &out, &errBuf); err != nil {
		t.Fatalf("tasks show failed: %v (stderr=%s)", err, errBuf.String())
	}
	got := out.String()

	lines := strings.Split(got, "\n")
	for i, line := range lines {
		if strings.Contains(line, "att_nil") || strings.Contains(line, "att_zero") {
			if i+1 < len(lines) && strings.Contains(lines[i+1], "tokens:") {
				t.Fatalf("expected empty/nil tokenUsage to be omitted for %q, got %q", line, lines[i+1])
			}
		}
	}

	for _, want := range []string{
		"Tokens:   in 24810 · cache read 16015 / write 518 · out 1564 (320 thought) (cold resets: 1)",
		"self: in 18410 · cache read 12015 / write 518 · out 1254 (320 thought)",
		"children (1): in 6400 · cache read 4000 · out 310",
		"#2 att_full [cancelled] machine=hub-node adapter=claude reset=resume_fallback",
		"tokens: in 18400 · cache read 12000 / write 500 · out 1250 (320 thought)",
		"tokens: in 0 · cache write 18 · out 0",
		"tokens: in 10 · cache read 15 · out 4",
		"- tsk_child_1 [done] Subprobe (cold resets: 1)",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("expected %q in tasks show output:\n%s", want, got)
		}
	}
}

func TestTasksNewFromPAWorktreeStampsPAHeadersAndDelegationWithoutWatch(t *testing.T) {
	ctx := context.Background()

	sockPath := filepath.Join(testutil.TempDir(t), "pa-whoami.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	whoamiSrv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/delegate/whoami" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"matched":    true,
			"task_id":    "tsk_pa_main",
			"attempt_id": "att_pa_1",
			"project_id": protocol.PAProjectID,
		})
	})}
	go func() { _ = whoamiSrv.Serve(ln) }()
	defer func() { _ = whoamiSrv.Close(); _ = ln.Close() }()

	var (
		gotActorKind string
		gotAttemptID string
		gotReq       protocol.CreateTaskRequest
	)
	hubSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/projects/demo-app/tasks" {
			http.NotFound(w, r)
			return
		}
		gotActorKind = r.Header.Get("X-Orbit-Actor-Kind")
		gotAttemptID = r.Header.Get("X-Orbit-Attempt-Id")
		_ = json.NewDecoder(r.Body).Decode(&gotReq)
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(protocol.CreateTaskResponse{
			Task: protocol.TaskSummary{
				TaskID:           "tsk_from_pa",
				ProjectID:        "demo-app",
				State:            protocol.TaskStateQueued,
				PreferredAdapter: protocol.AdapterAgy,
			},
			Created: true,
		})
	}))
	defer hubSrv.Close()

	t.Setenv("ORBIT_RUNNER_SOCK", sockPath)
	t.Setenv("ORBIT_ACTOR_KIND", "")
	t.Setenv("ORBIT_ATTEMPT_ID", "")
	t.Setenv("ORBIT_TASK_ID", "")

	var out, errBuf bytes.Buffer
	if err := run(ctx, []string{
		"tasks", "new",
		"--hub", hubSrv.URL,
		"--project", "demo-app",
		"--goal", "Investigate build failure",
	}, &out, &errBuf); err != nil {
		t.Fatalf("tasks new failed: %v (stderr=%s)", err, errBuf.String())
	}
	if gotActorKind != string(protocol.ActorPA) {
		t.Fatalf("expected X-Orbit-Actor-Kind=%q, got %q", protocol.ActorPA, gotActorKind)
	}
	if gotAttemptID != "att_pa_1" {
		t.Fatalf("expected X-Orbit-Attempt-Id=att_pa_1, got %q", gotAttemptID)
	}
	if gotReq.DelegatedByTaskID != "tsk_pa_main" {
		t.Fatalf("expected delegatedByTaskId=tsk_pa_main, got %q", gotReq.DelegatedByTaskID)
	}
	if gotReq.NotifyUpstream {
		t.Fatalf("expected notifyUpstream=false when --watch is omitted")
	}
}
