package hub_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

func TestTasksServerSearchAndLongConversationRefExtraction(t *testing.T) {
	t.Parallel()
	_, ts, _, dataDir := newOnboardingTestServer(t, true)
	ctx := context.Background()
	st, err := store.Open(ctx, dataDir+"/orbit.sqlite")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	devHdrs := map[string]string{
		"X-Orbit-Dev-Token": "test-dev-token-secret",
		"X-Orbit-Request":   "1",
	}

	// Create tasks with distinct titles/goals and verify GET /api/tasks?q=...
	t1Resp := doOnbJSONReq(t, ts, http.MethodPost, "/api/projects/_scratch/tasks", protocol.CreateTaskRequest{
		Title: "Quarterly Billing Audit",
		Goal:  "Review invoice pipeline",
	}, devHdrs)
	var t1 protocol.CreateTaskResponse
	_ = json.NewDecoder(t1Resp.Body).Decode(&t1)
	t1Resp.Body.Close()

	t2Resp := doOnbJSONReq(t, ts, http.MethodPost, "/api/projects/_scratch/tasks", protocol.CreateTaskRequest{
		Title: "Graphics Shader Tuning",
		Goal:  "Optimize fragment pass",
	}, devHdrs)
	t2Resp.Body.Close()

	qResp := doOnbJSONReq(t, ts, http.MethodGet, "/api/tasks?q="+url.QueryEscape("billing"), nil, devHdrs)
	var qOut struct {
		Tasks []protocol.TaskSummary `json:"tasks"`
	}
	_ = json.NewDecoder(qResp.Body).Decode(&qOut)
	qResp.Body.Close()
	if qResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/tasks?q=billing status=%d", qResp.StatusCode)
	}
	if len(qOut.Tasks) != 1 || qOut.Tasks[0].TaskID != t1.Task.TaskID {
		t.Fatalf("expected 1 search match (%s), got %+v", t1.Task.TaskID, qOut.Tasks)
	}

	// Insert >600 raw_acp streaming events on t1's attempt so GetTaskTimeline(includeRaw=true)'s 500-event cap would truncate them,
	// then verify a referencing task still extracts BOTH the start AND the final conclusion marker!
	attID := t1.Attempt.AttemptID
	if _, err := st.WriteDB().ExecContext(ctx, `UPDATE attempts SET state = 'running' WHERE attempt_id = ?`, attID); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 560; i++ {
		txt := fmt.Sprintf("chunk-%03d ", i)
		if i == 1 {
			txt = "START_MARKER_ALPHA "
		}
		if i == 560 {
			txt = "FINAL_CONCLUSION_OMEGA"
		}
		payload, _ := json.Marshal(map[string]any{"text": txt})
		if _, err := st.WriteDB().ExecContext(ctx, `
			INSERT INTO events (event_id, stream_id, project_id, task_id, attempt_id, actor_kind, actor_id, kind, visibility, payload_json, created_at)
			VALUES (?, ?, ?, ?, ?, 'agent', 'agy', ?, 'raw_acp', ?, ?)
		`, fmt.Sprintf("evt_long_%04d", i), "task:"+t1.Task.TaskID, t1.Task.ProjectID, t1.Task.TaskID, attID, string(protocol.EventACPMessageBatch), string(payload), int64(1700000000000+i)); err != nil {
			t.Fatalf("insert raw event %d: %v", i, err)
		}
	}

	// Verify ListAttemptRawEvents pagination retrieves all 560 chunks
	page1, err := st.ListAttemptRawEvents(ctx, attID, 0, 500)
	if err != nil || len(page1) != 500 {
		t.Fatalf("expected 500 events on page 1, got %d err=%v", len(page1), err)
	}
	page2, err := st.ListAttemptRawEvents(ctx, attID, page1[len(page1)-1].Seq, 500)
	if err != nil || len(page2) != 60 {
		t.Fatalf("expected 60 events on page 2, got %d err=%v", len(page2), err)
	}
	var full strings.Builder
	for _, ev := range append(page1, page2...) {
		if txt, ok := ev.Payload["text"].(string); ok {
			full.WriteString(txt)
		}
	}
	if !strings.Contains(full.String(), "START_MARKER_ALPHA") || !strings.Contains(full.String(), "FINAL_CONCLUSION_OMEGA") {
		t.Fatalf("paginated raw events missing expected markers")
	}
}

func TestLongConversationRefExtraction_NotSwallowedByNonMessageEvents(t *testing.T) {
	t.Parallel()
	_, ts, _, dataDir := newOnboardingTestServer(t, true)
	ctx := context.Background()
	st, err := store.Open(ctx, dataDir+"/orbit.sqlite")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	devHdrs := map[string]string{
		"X-Orbit-Dev-Token": "test-dev-token-secret",
		"X-Orbit-Request":   "1",
	}

	// Create referenced conversation
	refResp := doOnbJSONReq(t, ts, http.MethodPost, "/api/projects/_scratch/tasks", protocol.CreateTaskRequest{
		Title: "Heavy Tool Run",
		Goal:  "Audit 5000 tool calls",
	}, devHdrs)
	var refCreated protocol.CreateTaskResponse
	_ = json.NewDecoder(refResp.Body).Decode(&refCreated)
	refResp.Body.Close()
	attID := refCreated.Attempt.AttemptID

	// Bulk-insert 5200 non-message (acp.tool_call) raw events BEFORE 1 acp.message_batch reply
	tx, err := st.WriteDB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	stmt, err := tx.PrepareContext(ctx, `
		INSERT INTO events (event_id, stream_id, project_id, task_id, attempt_id, actor_kind, actor_id, kind, visibility, payload_json, created_at)
		VALUES (?, ?, ?, ?, ?, 'agent', 'agy', ?, 'raw_acp', ?, ?)
	`)
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 5200; i++ {
		if _, err := stmt.ExecContext(ctx, fmt.Sprintf("evt_tc_%05d", i), "task:"+refCreated.Task.TaskID, refCreated.Task.ProjectID, refCreated.Task.TaskID, attID, string(protocol.EventACPToolCall), `{"name":"read_file"}`, int64(1700000000000+i)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := stmt.ExecContext(ctx, "evt_msg_final", "task:"+refCreated.Task.TaskID, refCreated.Task.ProjectID, refCreated.Task.TaskID, attID, string(protocol.EventACPMessageBatch), `{"text":"FINAL_ANSWER_AFTER_5200_TOOLS"}`, int64(1700000010000)); err != nil {
		t.Fatal(err)
	}
	stmt.Close()
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	// Pair & connect runner to capture dispatched prompt of a new task referencing Heavy Tool Run
	machID, runnerTok := pairTestRunner(t, ts, devHdrs, "ref-capture-node")
	wsBase := "ws" + strings.TrimPrefix(ts.URL, "http")
	dialCtx, dialCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer dialCancel()
	rc, _, err := websocket.Dial(dialCtx, wsBase+"/ws/runner", &websocket.DialOptions{
		HTTPHeader: http.Header{
			"X-Orbit-Machine-Id": []string{machID},
			"Authorization":      []string{"Bearer " + runnerTok},
		},
	})
	if err != nil {
		t.Fatalf("dial /ws/runner: %v", err)
	}
	defer rc.CloseNow()
	helloBytes, _ := json.Marshal(protocol.RunnerHelloFrame{
		Type:             protocol.RunnerMsgHello,
		ProtocolVersion:  1,
		MachineID:        machID,
		RunnerInstanceID: "run_ref_cap",
		Adapters:         []protocol.Adapter{protocol.AdapterAgy},
	})
	_ = rc.Write(dialCtx, websocket.MessageText, helloBytes)
	_, _, _ = rc.Read(dialCtx) // hub.welcome

	// Create task referencing refCreated
	askResp := doOnbJSONReq(t, ts, http.MethodPost, "/api/projects/_scratch/tasks", protocol.CreateTaskRequest{
		Goal:              "What was the final answer?",
		MachineID:         machID,
		ReferencedTaskIDs: []string{refCreated.Task.TaskID},
	}, devHdrs)
	askResp.Body.Close()
	if askResp.StatusCode != http.StatusCreated {
		t.Fatalf("create referencing task status=%d", askResp.StatusCode)
	}

	// Read attempt.dispatch frame and verify the assistant reply was NOT swallowed by the 5200 tool calls!
	_, frameBytes, err := rc.Read(dialCtx)
	if err != nil {
		t.Fatalf("read dispatch frame: %v", err)
	}
	var disp protocol.AttemptDispatchFrame
	if err := json.Unmarshal(frameBytes, &disp); err != nil {
		t.Fatalf("decode dispatch: %v", err)
	}
	if !strings.Contains(disp.Prompt, "FINAL_ANSWER_AFTER_5200_TOOLS") {
		t.Fatalf("expected referenced prompt to contain assistant reply after 5200 tool calls, got:\n%s", disp.Prompt)
	}
}
