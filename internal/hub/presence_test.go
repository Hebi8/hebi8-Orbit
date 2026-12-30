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

func TestPresenceSurvivesSlashAndUndeliveredPrompts(t *testing.T) {
	t.Parallel()
	env := setupLightMultiProjectHub(t)
	col := newDispatchCollector(env)
	ctx := context.Background()

	code, raw := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title:   "Primary Task",
		Goal:    "Initial parent turn",
		Adapter: protocol.AdapterAgy,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create task = %d: %s", code, string(raw))
	}
	var taskA protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &taskA)
	dfA1 := col.waitTask(t, taskA.Task.TaskID, 5*time.Second)

	finishAttemptWithReply(t, env, dfA1, "prov_a_1", "ran ok", protocol.AttemptSucceeded)
	// Slash command (/compact) skips [Owner Presence: ...] and does NOT mark presence seen;
	//        preparing failure BEFORE AttemptRunning also does NOT consume session presence reminder!
	if _, err := env.st.SetWorkspacePresence(ctx, protocol.WorkspacePresenceSleeping, "overnight"); err != nil {
		t.Fatalf("set sleeping presence: %v", err)
	}

	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+taskA.Task.TaskID+"/followup", protocol.FollowupTaskRequest{
		Message: "/compact",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("followup /compact = %d: %s", code, string(raw))
	}
	dfCompact := col.waitTask(t, taskA.Task.TaskID, 5*time.Second)
	if !strings.HasPrefix(dfCompact.Prompt, "/compact") || strings.Contains(dfCompact.Prompt, "[Owner Presence:") {
		t.Fatalf("expected /compact to remain first word without presence prefix, got: %q", dfCompact.Prompt)
	}
	finishAttemptWithReply(t, env, dfCompact, "prov_a_1", "compacted", protocol.AttemptSucceeded)

	// Next normal prompt on SAME session MUST include [Owner Presence: ...],
	// then fail in preparing (BEFORE AttemptRunning) with promptNotDelivered=true!
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+taskA.Task.TaskID+"/followup", protocol.FollowupTaskRequest{
		Message: "Normal turn that fails in preparing",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("followup prep-fail = %d: %s", code, string(raw))
	}
	dfPrepFail := col.waitTask(t, taskA.Task.TaskID, 5*time.Second)
	if !strings.Contains(dfPrepFail.Prompt, "[Owner Presence: sleeping") {
		t.Fatalf("expected presence prefix after /compact, got: %q", dfPrepFail.Prompt)
	}
	now := time.Now().UnixMilli()
	sendRunnerJSON(t, ctx, env.runnerConn, protocol.AttemptOutboxBatchFrame{
		Type:       protocol.RunnerMsgOutboxBatch,
		AttemptID:  dfPrepFail.AttemptID,
		LeaseToken: dfPrepFail.LeaseToken,
		Items: []protocol.OutboxItem{
			{
				OutboxSeq: 1,
				EventID:   "evt_prep_" + dfPrepFail.AttemptID,
				FrameType: protocol.OutboxFrameState,
				Payload:   map[string]any{"state": string(protocol.AttemptPreparing)},
				TS:        now,
			},
			{
				OutboxSeq: 2,
				EventID:   "evt_cancel_" + dfPrepFail.AttemptID,
				FrameType: protocol.OutboxFrameState,
				Payload: map[string]any{
					"state":              string(protocol.AttemptCancelled),
					"errorDetail":        "cancelled before prompt",
					"promptNotDelivered": true,
				},
				TS: now + 1,
			},
		},
	})
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		att, err := env.st.GetAttemptRecord(ctx, dfPrepFail.AttemptID)
		if err == nil && att.State == protocol.AttemptCancelled {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}

	// check: AttemptCancelled with promptNotDelivered=true MUST NOT advance last_synced_attempt_no!
	var syncedBefore int
	if err := env.st.ReadDB().QueryRowContext(ctx, `SELECT last_synced_attempt_no FROM agent_sessions WHERE wb_session_id = ?`, dfPrepFail.WBSessionID).Scan(&syncedBefore); err != nil {
		t.Fatalf("query last_synced_attempt_no: %v", err)
	}
	attPrepRec, _ := env.st.GetAttemptRecord(ctx, dfPrepFail.AttemptID)
	if syncedBefore >= attPrepRec.AttemptNo {
		t.Fatalf("expected last_synced_attempt_no < cancelled undelivered attempt_no (%d), got %d", attPrepRec.AttemptNo, syncedBefore)
	}

	// Next turn on SAME session MUST STILL get [Owner Presence: sleeping] because dfPrepFail never entered running!
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+taskA.Task.TaskID+"/followup", protocol.FollowupTaskRequest{
		Message: "Retry normal turn after preparing cancel",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("followup retry = %d: %s", code, string(raw))
	}
	dfRunOK := col.waitTask(t, taskA.Task.TaskID, 5*time.Second)
	if !strings.Contains(dfRunOK.Prompt, "[Owner Presence: sleeping") {
		t.Fatalf("expected presence prefix to survive preparing failure, got: %q", dfRunOK.Prompt)
	}
	finishAttemptWithReply(t, env, dfRunOK, "prov_a_1", "ran ok", protocol.AttemptSucceeded)

	// Once dfRunOK entered running, a subsequent turn on SAME session MUST NOT repeat presence!
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+taskA.Task.TaskID+"/followup", protocol.FollowupTaskRequest{
		Message: "Second turn after confirmed running",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("followup after running = %d: %s", code, string(raw))
	}
	dfAfterRun := col.waitTask(t, taskA.Task.TaskID, 5*time.Second)
	if strings.Contains(dfAfterRun.Prompt, "[Owner Presence:") {
		t.Fatalf("expected presence NOT repeated after confirmed running, got: %q", dfAfterRun.Prompt)
	}

	// (Lease expiry): expire dfAfterRun with 0 message_batch -> MUST NOT advance last_synced_attempt_no!
	attExpRec, _ := env.st.GetAttemptRecord(ctx, dfAfterRun.AttemptID)
	past := time.Now().Add(-2 * time.Minute).UnixMilli()
	if _, err := env.st.WriteDB().ExecContext(ctx, `UPDATE attempts SET lease_expires_at = ? WHERE attempt_id = ?`, past, dfAfterRun.AttemptID); err != nil {
		t.Fatalf("backdate lease: %v", err)
	}
	if _, _, err := env.st.ScanExpiredAttempts(ctx, time.Now().UnixMilli()); err != nil {
		t.Fatalf("ScanExpiredAttempts: %v", err)
	}
	var syncedAfterExp int
	if err := env.st.ReadDB().QueryRowContext(ctx, `SELECT last_synced_attempt_no FROM agent_sessions WHERE wb_session_id = ?`, dfAfterRun.WBSessionID).Scan(&syncedAfterExp); err != nil {
		t.Fatalf("query watermark after expire: %v", err)
	}
	if syncedAfterExp >= attExpRec.AttemptNo {
		t.Fatalf("expected undelivered lease expiry NOT to advance watermark to %d, got %d", attExpRec.AttemptNo, syncedAfterExp)
	}
}

func TestTurnPresenceIncludesUserReadStatus(t *testing.T) {
	t.Parallel()
	env := setupLightMultiProjectHub(t)
	col := newDispatchCollector(env)
	ctx := context.Background()

	code, raw := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title:   "UserRead Presence Task",
		Goal:    "Verify user_read attribute on turn_presence",
		Adapter: protocol.AdapterAgy,
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create task = %d: %s", code, string(raw))
	}
	var created protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &created)
	taskID := created.Task.TaskID

	// Turn 1: fresh task -> no user_read attribute on <turn_presence>.
	df1 := col.waitTask(t, taskID, 5*time.Second)
	if !strings.Contains(df1.Prompt, `<turn_presence mode="human_present">`) || strings.Contains(df1.Prompt, "user_read=") {
		t.Fatalf("fresh turn 1 must omit user_read attribute, got:\n%s", df1.Prompt)
	}

	ev1, _, err := env.st.RecordBusSayToUserDetailAndNotify(ctx, taskID, df1.AttemptID, "agent:hub-node", "Progress 1", "", "", "ur-1", false)
	if err != nil {
		t.Fatalf("say 1: %v", err)
	}
	ev2, _, err := env.st.RecordBusSayToUserDetailAndNotify(ctx, taskID, df1.AttemptID, "agent:hub-node", "Final answer 1", "", "", "ur-2", true)
	if err != nil {
		t.Fatalf("say 2: %v", err)
	}
	finishAttemptWithReply(t, env, df1, "prov_ur_1", "", protocol.AttemptSucceeded)

	// Mark ev1 seen -> 1 unread reply remains (ev2).
	mCode, mRaw := env.doAPI(t, http.MethodPost, "/api/tasks/seen", protocol.MarkTasksSeenRequest{
		Entries: []protocol.SeenTaskSyncEntry{{TaskID: taskID, SeenEventSeq: ev1.Seq, SeenEventID: ev1.EventID}},
	}, nil)
	if mCode != http.StatusOK {
		t.Fatalf("mark seen ev1 = %d: %s", mCode, string(mRaw))
	}

	// Turn 2: <turn_presence mode="human_present" user_read="unread:1,last_seen:<ev1>">
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+taskID+"/followup", protocol.FollowupTaskRequest{
		Message: "Follow-up while ev2 unread",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("followup 2 = %d: %s", code, string(raw))
	}
	df2 := col.waitTask(t, taskID, 5*time.Second)
	wantTag2 := `<turn_presence mode="human_present" user_read="unread:1,last_seen:` + ev1.EventID + `">`
	if !strings.Contains(df2.Prompt, wantTag2) {
		t.Fatalf("expected %s in turn 2 prompt, got:\n%s", wantTag2, df2.Prompt)
	}
	if _, _, ok := protocol.FindTrailingTurnPresenceBounds(df2.Prompt); !ok {
		t.Fatalf("turn 2 prompt with user_read failed FindTrailingTurnPresenceBounds:\n%s", df2.Prompt)
	}
	finishAttemptWithReply(t, env, df2, "prov_ur_1", "", protocol.AttemptSucceeded)

	// Mark all seen up to ev2 -> Turn 3 receives user_read="all".
	mCode, mRaw = env.doAPI(t, http.MethodPost, "/api/tasks/seen", protocol.MarkTasksSeenRequest{
		Entries: []protocol.SeenTaskSyncEntry{{TaskID: taskID, SeenEventSeq: ev2.Seq, SeenEventID: ev2.EventID}},
	}, nil)
	if mCode != http.StatusOK {
		t.Fatalf("mark seen ev2 = %d: %s", mCode, string(mRaw))
	}
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+taskID+"/followup", protocol.FollowupTaskRequest{
		Message: "Follow-up after reading all",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("followup 3 = %d: %s", code, string(raw))
	}
	df3 := col.waitTask(t, taskID, 5*time.Second)
	wantTag3 := `<turn_presence mode="human_present" user_read="all">`
	if !strings.Contains(df3.Prompt, wantTag3) {
		t.Fatalf("expected %s in turn 3 prompt, got:\n%s", wantTag3, df3.Prompt)
	}
	finishAttemptWithReply(t, env, df3, "prov_ur_1", "", protocol.AttemptSucceeded)

	// Turn 4: voice speculative prefix turn MUST preserve speculative wording AND carry user_read="all".
	code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+taskID+"/followup", protocol.FollowupTaskRequest{
		Message:   "帮我看看刚才的结果",
		VoiceMode: true,
		VoiceStream: &protocol.VoiceStreamNote{
			UtteranceID: "utt_ur_spec",
			Stage:       protocol.VoiceStreamPrefix,
		},
	}, nil)
	if code != http.StatusCreated && code != http.StatusOK {
		t.Fatalf("voice speculative followup = %d: %s", code, string(raw))
	}
	df4 := col.waitTask(t, taskID, 5*time.Second)
	if !strings.Contains(df4.Prompt, wantTag3) ||
		!strings.Contains(df4.Prompt, "speculative prefix turn") ||
		strings.Count(df4.Prompt, "<turn_presence ") != 1 {
		t.Fatalf("voice speculative turn must preserve speculative directive and include %s:\n%s", wantTag3, df4.Prompt)
	}
	finishAttemptWithReply(t, env, df4, "prov_ur_1", "", protocol.AttemptSucceeded)
}
