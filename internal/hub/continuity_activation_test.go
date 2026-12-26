package hub_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/Hebi8/hebi8-Orbit/internal/hub"
	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

func openLightStore(t *testing.T, dbPath string) *store.Store {
	t.Helper()
	st, err := store.Open(t.Context(), dbPath)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if _, err := st.WriteDB().ExecContext(t.Context(),
		`INSERT INTO machines (machine_id, transport_mode, status, capabilities_json, resources_json, updated_at) VALUES ('hub-node', 'local_ws', 'online', '["primary-dev"]', '{}', 1)`,
	); err != nil {
		t.Fatalf("seed machine: %v", err)
	}
	return st
}

func TestWarmSealTemporaryThoughtLevelByAdapter(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := openLightStore(t, filepath.Join(t.TempDir(), "orbit.sqlite"))

	for _, tc := range []struct {
		adapter protocol.Adapter
		want    string
	}{
		{adapter: protocol.AdapterAgy, want: ""},
		{adapter: protocol.AdapterCodex, want: "low"},
		{adapter: protocol.AdapterClaude, want: "low"},
	} {
		created, err := st.CreateTask(ctx, store.CreateTaskParams{
			ProjectID:     protocol.ScratchProjectID,
			Title:         "Seal " + string(tc.adapter),
			Goal:          "Verify warm seal temporaryThoughtLevel",
			MachineID:     "hub-node",
			Adapter:       tc.adapter,
			CreateAttempt: false,
		})
		if err != nil {
			t.Fatalf("CreateTask(%s): %v", tc.adapter, err)
		}
		res, err := st.BeginRolloverSeal(ctx, store.BeginRolloverSealParams{
			TaskID:                    created.Task.TaskID,
			RunID:                     "ro_" + string(tc.adapter),
			Trigger:                   protocol.RolloverTriggerManual,
			TargetGeneration:          2,
			TargetNodeID:              "n_0002",
			ExpectedProviderSessionID: "prov_" + string(tc.adapter),
			CreateWarmAttempt:         true,
			MachineID:                 "hub-node",
			Adapter:                   tc.adapter,
			SealPrompt:                "seal",
		})
		if err != nil || res.Attempt == nil {
			t.Fatalf("BeginRolloverSeal(%s): attempt=%v err=%v", tc.adapter, res.Attempt, err)
		}
		var payload map[string]any
		if err := json.Unmarshal([]byte(res.Attempt.TriggerPayloadJSON), &payload); err != nil {
			t.Fatalf("decode trigger payload(%s): %v", tc.adapter, err)
		}
		got, _ := payload["temporaryThoughtLevel"].(string)
		if got != tc.want {
			t.Fatalf("adapter %s warm seal temporaryThoughtLevel=%q, want %q", tc.adapter, got, tc.want)
		}
	}
}

func TestHebi8AutoFoldOnIdleWatermark(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, st, ts, runnerToken := setupSubsessionHub(t)
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws/runner"
	conn, frames := dialRolloverTestRunner(t, ctx, wsURL, "hub-node", "inst_hebi8_autofold", runnerToken)
	defer conn.Close(websocket.StatusNormalClosure, "done")

	resp, body := doJSONReq(t, http.MethodGet, ts.URL+"/api/hebi8/main", nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/hebi8/main = %d: %s", resp.StatusCode, string(body))
	}
	var mainResp protocol.Hebi8MainResponse
	_ = json.Unmarshal(body, &mainResp)
	hebi8ID := mainResp.Task.TaskID

	// Slash command turn even above watermark must not auto-fold.
	resp, body = doJSONReq(t, http.MethodPost, ts.URL+"/api/tasks/"+hebi8ID+"/followup", protocol.FollowupTaskRequest{
		Message: "/compact",
	}, nil)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("hebi8 slash turn failed (%d): %s", resp.StatusCode, string(body))
	}
	dfSlash := waitDispatch(t, frames.dispatches)
	sendOutboxTurnResult(t, ctx, conn, dfSlash, "prov_pa_gen1", dfSlash.WorktreePath, "Compacted.", 210_000, 1_000_000, protocol.AttemptSucceeded)

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		r, b := doJSONReq(t, http.MethodGet, ts.URL+"/api/tasks/"+hebi8ID+"/timeline", nil, nil)
		var tl protocol.TaskTimelineResponse
		if r.StatusCode == http.StatusOK && json.Unmarshal(b, &tl) == nil && tl.Task.ActiveAttemptID == "" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if stSlash, err := st.GetHebi8RolloverState(ctx); err != nil || stSlash.Generation != 0 {
		t.Fatalf("slash turn must not auto-fold, got state=%+v err=%v", stSlash, err)
	}

	// Normal idle turn crossing 200K token watermark must NOT auto-fold (adapter prompt cache stays hot)
	// and /api/hebi8/main must report ShouldSuggestFold=false.
	resp, body = doJSONReq(t, http.MethodPost, ts.URL+"/api/tasks/"+hebi8ID+"/followup", protocol.FollowupTaskRequest{
		Message: "Summarize weekly roadmap decisions",
	}, nil)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("hebi8 turn failed (%d): %s", resp.StatusCode, string(body))
	}
	dfTurn := waitDispatch(t, frames.dispatches)
	sendOutboxTurnResult(t, ctx, conn, dfTurn, "prov_pa_gen1", dfTurn.WorktreePath, "Summarized.", 205_000, 1_000_000, protocol.AttemptSucceeded)

	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		r, b := doJSONReq(t, http.MethodGet, ts.URL+"/api/tasks/"+hebi8ID+"/timeline", nil, nil)
		var tl protocol.TaskTimelineResponse
		if r.StatusCode == http.StatusOK && json.Unmarshal(b, &tl) == nil && tl.Task.ActiveAttemptID == "" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(80 * time.Millisecond)
	if stIdle, err := st.GetHebi8RolloverState(ctx); err != nil || stIdle.Generation != 0 {
		t.Fatalf("Hebi8 auto-fold must stay disabled on idle watermark, got state=%+v err=%v", stIdle, err)
	}
	select {
	case cf := <-frames.closes:
		t.Fatalf("unexpected session.close when Hebi8 auto-fold is disabled: %+v", cf)
	default:
	}

	resp, body = doJSONReq(t, http.MethodGet, ts.URL+"/api/hebi8/main", nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/hebi8/main = %d: %s", resp.StatusCode, string(body))
	}
	var mainAfter protocol.Hebi8MainResponse
	_ = json.Unmarshal(body, &mainAfter)
	if mainAfter.LineSummary.ShouldSuggestFold {
		t.Fatalf("expected ShouldSuggestFold=false when fold suggestion is disabled, got %+v", mainAfter.LineSummary)
	}

	// Explicit manual POST /api/hebi8/fold continues to commit generation 1 and close the previous session.
	resp, body = doJSONReq(t, http.MethodPost, ts.URL+"/api/hebi8/fold", protocol.Hebi8FoldRequest{}, nil)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("manual POST /api/hebi8/fold = %d: %s", resp.StatusCode, string(body))
	}
	stFolded, err := st.GetHebi8RolloverState(ctx)
	if err != nil || stFolded.Generation != 1 || stFolded.LastSegmentID == "" || len(stFolded.CommittedNodeIDs) == 0 {
		t.Fatalf("expected manual Hebi8 fold to commit generation 1, got %+v err=%v", stFolded, err)
	}
	select {
	case cf := <-frames.closes:
		if cf.ProviderSessionID != "prov_pa_gen1" {
			t.Fatalf("expected session.close for prov_pa_gen1 after manual fold, got %+v", cf)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for session.close after manual Hebi8 fold")
	}
}

func TestWorkingViewElasticVerbatimBorrowWithinCaps(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tmp := t.TempDir()
	st := openLightStore(t, filepath.Join(tmp, "orbit.sqlite"))

	cfg := protocol.DefaultHubConfig()
	cfg.ConfigDir = filepath.Join(tmp, "cfg")
	cfg.DataDir = tmp
	srv, err := hub.NewServer(ctx, hub.ServerOptions{
		HubConfig:      cfg,
		Store:          st,
		DisableAutoBus: true,
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	t.Cleanup(srv.Shutdown)

	paCreated, err := st.CreateTask(ctx, store.CreateTaskParams{
		ProjectID:     protocol.PAProjectID,
		Title:         "Hebi8",
		Goal:          "Personal assistant",
		MachineID:     "hub-node",
		Adapter:       protocol.AdapterAgy,
		CreateAttempt: false,
	})
	if err != nil {
		t.Fatalf("CreateTask _pa: %v", err)
	}
	wvPA, err := srv.AssembleWorkingView(ctx, hub.WorkingViewRequest{
		TaskID:        paCreated.Task.TaskID,
		TargetAdapter: protocol.AdapterAgy,
		Purpose:       "inspect",
	})
	if err != nil || !strings.Contains(wvPA.Rendered, "h8o context inputs "+paCreated.Task.TaskID) {
		t.Fatalf("expected _pa WorkingView to include inputs retrieval pointer, err=%v:\n%s", err, wvPA.Rendered)
	}

	created, err := st.CreateTask(ctx, store.CreateTaskParams{
		ProjectID:       protocol.ScratchProjectID,
		Title:           "Elastic Verbatim Borrow",
		Goal:            "Initial baseline goal",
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

	for i := 1; i <= 10; i++ {
		msg := fmt.Sprintf("HUMAN_SLICE_%02d: %s", i, strings.Repeat("preserve user intent verbatim across context handoffs ", 5))
		subRes, err := st.SubmitFollowupAtomic(ctx, store.SubmitFollowupParams{
			TaskID:          taskID,
			Body:            msg,
			Mode:            protocol.FollowupModeQueue,
			Source:          protocol.PendingSourceHuman,
			MachineID:       "hub-node",
			Adapter:         protocol.AdapterAgy,
			ActorKind:       protocol.ActorHuman,
			ActorID:         "human",
			InputProvenance: protocol.InputProvenanceHumanDirect,
		})
		if err != nil {
			t.Fatalf("SubmitFollowupAtomic %d: %v", i, err)
		}
		if subRes.Attempt != nil {
			_, _ = st.WriteDB().ExecContext(ctx, `UPDATE attempts SET state = 'succeeded', finished_at = started_at + 1 WHERE attempt_id = ?`, subRes.Attempt.AttemptID)
			_, _ = st.WriteDB().ExecContext(ctx, `UPDATE tasks SET active_attempt_id = NULL, state = 'done' WHERE task_id = ?`, taskID)
		}
	}

	wvEmptySec2, err := srv.AssembleWorkingView(ctx, hub.WorkingViewRequest{
		TaskID:        taskID,
		TargetAdapter: protocol.AdapterAgy,
		Purpose:       "inspect",
	})
	if err != nil {
		t.Fatalf("AssembleWorkingView empty sec2: %v", err)
	}

	for i := 1; i <= 10; i++ {
		if _, _, err := st.RecordContextDecision(ctx, store.RecordContextDecisionParams{
			TaskID:              taskID,
			ActorKind:           protocol.ActorHuman,
			ActorID:             "human",
			ExplicitHumanAction: true,
			Request: protocol.RecordContextDecisionRequest{
				RuleID: fmt.Sprintf("rule-%02d", i),
				Scope:  protocol.ContextDecisionScope{Artifact: fmt.Sprintf("mod-%02d", i)},
				Change: protocol.DecisionRestrict,
				Effect: protocol.ContextDecisionEffect{
					Summary: fmt.Sprintf("RULE_%02d: %s", i, strings.Repeat("strict boundary enforcement across modules ", 4)),
					Why:     "Confirmed human rule",
				},
			},
		}); err != nil {
			t.Fatalf("RecordContextDecision %d: %v", i, err)
		}
	}

	wvFullSec2, err := srv.AssembleWorkingView(ctx, hub.WorkingViewRequest{
		TaskID:        taskID,
		TargetAdapter: protocol.AdapterAgy,
		Purpose:       "inspect",
	})
	if err != nil {
		t.Fatalf("AssembleWorkingView full sec2: %v", err)
	}

	sec3Units := func(wv protocol.WorkingViewResponse) int {
		if wv.TaskUnits > hub.WorkingViewMaxTaskSubtotalUnits || wv.TotalUnits > hub.WorkingViewMaxTotalUnits {
			t.Fatalf("WorkingView exceeded total caps: task=%d total=%d", wv.TaskUnits, wv.TotalUnits)
		}
		for _, sec := range wv.Sections {
			if sec.Units > sec.Budget {
				t.Fatalf("section %s exceeded its budget: %d > %d", sec.Name, sec.Units, sec.Budget)
			}
			if sec.Name == "pure_human_verbatim" {
				return sec.Units
			}
		}
		return 0
	}
	if emptyU, fullU := sec3Units(wvEmptySec2), sec3Units(wvFullSec2); emptyU <= fullU {
		t.Fatalf("expected Section 3 to retain more verbatim text when Section 2 is empty: empty=%d full=%d", emptyU, fullU)
	}
}
