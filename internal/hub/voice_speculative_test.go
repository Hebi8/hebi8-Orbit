package hub

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

func setupVoiceSpeculativeFixture(t *testing.T) (
	*Server,
	string,
	string,
	string,
	func(method, path, body string, hdr map[string]string) *httptest.ResponseRecorder,
) {
	t.Helper()
	ctx := t.Context()
	s := newVoiceTestHub(t)

	now := time.Now().UnixMilli()
	if _, err := s.store.WriteDB().Exec(`
		INSERT INTO machines (machine_id, transport_mode, status, capabilities_json, resources_json, adapters_json, updated_at)
		VALUES ('hub-node', 'local_ws', 'online', '["primary-dev"]', '{}', '["agy","codex"]', ?)
	`, now); err != nil {
		t.Fatal(err)
	}
	tokSum := sha256.Sum256([]byte("runner-test-secret"))
	s.mu.Lock()
	s.machines.Machines["hub-node"] = protocol.MachineConfig{
		Transport: protocol.TransportLocalWS,
		TokenHash: "sha256:" + hex.EncodeToString(tokSum[:]),
	}
	s.mu.Unlock()

	doJSON := func(method, path, body string, extraHdr map[string]string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.RemoteAddr = "127.0.0.1:4315"
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Orbit-Request", "1")
		if _, hasAuth := extraHdr["Authorization"]; !hasAuth && !strings.HasPrefix(path, "/api/runner/") {
			req.Header.Set("X-Orbit-Dev-Token", "dev-secret")
		}
		for k, v := range extraHdr {
			req.Header.Set(k, v)
		}
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, req)
		return w
	}

	cw := doJSON(http.MethodPost, "/api/projects/_scratch/tasks", `{"goal":"语音测试会话","voiceMode":true}`, nil)
	if cw.Code != http.StatusCreated {
		t.Fatalf("create task status=%d body=%s", cw.Code, cw.Body.String())
	}
	var created protocol.CreateTaskResponse
	if err := json.Unmarshal(cw.Body.Bytes(), &created); err != nil || created.Attempt == nil {
		t.Fatalf("decode create task: %v body=%s", err, cw.Body.String())
	}
	attRec, err := s.store.GetAttemptRecord(ctx, created.Attempt.AttemptID)
	if err != nil {
		t.Fatal(err)
	}
	return s, created.Task.TaskID, created.Attempt.AttemptID, attRec.LeaseToken, doJSON
}

func callDelegateBusSayAsyncCtx(ctx context.Context, s *Server, taskID, attemptID, body string) <-chan *httptest.ResponseRecorder {
	ch := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		payload := map[string]any{
			"callerTaskId":    taskID,
			"callerAttemptId": attemptID,
			"to":              "user",
			"body":            body,
			"end":             true,
		}
		raw, _ := json.Marshal(payload)
		req := httptest.NewRequest(http.MethodPost, "/api/runner/delegate/bus-say", strings.NewReader(string(raw))).WithContext(ctx)
		req.Header.Set("X-Orbit-Machine-Id", "hub-node")
		w := httptest.NewRecorder()
		s.handleRunnerDelegateBusSay(w, req)
		ch <- w
	}()
	return ch
}

func callDelegateBusSayAsync(s *Server, taskID, attemptID, body string) <-chan *httptest.ResponseRecorder {
	return callDelegateBusSayAsyncCtx(context.Background(), s, taskID, attemptID, body)
}

func waitBusSayWaiting(t *testing.T, s *Server, taskID string) {
	t.Helper()
	waitBusSayWaiters(t, s, taskID, 1)
}

func waitBusSayWaiters(t *testing.T, s *Server, taskID string, want int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		s.voiceSpec.mu.Lock()
		g := s.voiceSpec.gates[taskID]
		waiting := g != nil && g.busSayWaiting && g.busSayWaiters >= want
		s.voiceSpec.mu.Unlock()
		if waiting {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %d bus_say waiter(s) to park on speculative gate for %s", want, taskID)
}

func drainAgyInTurn(t *testing.T, s *Server, taskID, attemptID, leaseToken string) []string {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/runner/in-turn/drain", strings.NewReader(
		`{"taskId":"`+taskID+`","attemptId":"`+attemptID+`","leaseToken":"`+leaseToken+`"}`,
	))
	req.Header.Set("X-Orbit-Machine-Id", "hub-node")
	w := httptest.NewRecorder()
	s.handleRunnerInTurnDrain(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("drain status=%d body=%s", w.Code, w.Body.String())
	}
	var out struct {
		Items []struct {
			Source string `json:"source"`
			Body   string `json:"body"`
		} `json:"items"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode drain: %v", err)
	}
	bodies := make([]string, 0, len(out.Items))
	for _, it := range out.Items {
		bodies = append(bodies, it.Body)
	}
	return bodies
}

func TestVoiceSpeculative_TrivialTailReleasesInZeroMsWithSingleBubbleAndIdleDispatchContract(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s, taskID, attID, leaseTok, doJSON := setupVoiceSpeculativeFixture(t)

	// 1. Send speculative prefix while attempt is active.
	pw := doJSON(http.MethodPost, "/api/tasks/"+taskID+"/followup", `{
		"message":"帮我检查一下今天的语音延迟配置",
		"mode":"inject",
		"voiceMode":true,
		"voiceStream":{"utteranceId":"utt_triv_1","stage":"prefix"}
	}`, nil)
	if pw.Code != http.StatusAccepted {
		t.Fatalf("prefix followup status=%d body=%s", pw.Code, pw.Body.String())
	}

	// Verify AGY drain tags the utteranceId and preserves clean trailing user body while UI InTurnInputs stay raw.
	drained := drainAgyInTurn(t, s, taskID, attID, leaseTok)
	if len(drained) != 1 ||
		!strings.Contains(drained[0], "utteranceId=utt_triv_1") ||
		!strings.HasSuffix(drained[0], "帮我检查一下今天的语音延迟配置") {
		t.Fatalf("unexpected drained prefix payload: %+v", drained)
	}

	// 2. Model calls bus_say before user finishes sentence -> must park without publishing.
	sayCh := callDelegateBusSayAsync(s, taskID, attID, "语音延迟配置一切正常。")
	waitBusSayWaiting(t, s, taskID)

	select {
	case premature := <-sayCh:
		t.Fatalf("bus_say must stay parked before commit, got %d %s", premature.Code, premature.Body.String())
	case <-time.After(40 * time.Millisecond):
	}
	rawBefore, err := s.store.ListAttemptRawEvents(ctx, attID, 0, 50)
	if err != nil {
		t.Fatal(err)
	}
	for _, ev := range rawBefore {
		if ev.Kind == protocol.EventACPMessageBatch && ev.Payload["source"] == "bus_say" {
			t.Fatalf("bus_say leaked to timeline before commit: %+v", ev)
		}
	}

	// 3. Empty EOT commit returns 200 OK with zero duplicate timeline bubble and releases parked bus_say immediately.
	cw := doJSON(http.MethodPost, "/api/tasks/"+taskID+"/followup", `{
		"message":"",
		"mode":"inject",
		"voiceMode":true,
		"voiceStream":{"utteranceId":"utt_triv_1","stage":"commit","fullText":"帮我检查一下今天的语音延迟配置"}
	}`, nil)
	if cw.Code != http.StatusOK {
		t.Fatalf("empty commit status=%d body=%s", cw.Code, cw.Body.String())
	}

	select {
	case sayW := <-sayCh:
		if sayW.Code != http.StatusOK || !strings.Contains(sayW.Body.String(), `"delivered":"user"`) {
			t.Fatalf("expected delivered=user on trivial commit release, got %d %s", sayW.Code, sayW.Body.String())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("parked bus_say did not release after trivial commit")
	}

	tl, err := s.store.GetTaskTimeline(ctx, taskID, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(tl.InTurnInputs) != 1 || tl.InTurnInputs[0].Body != "帮我检查一下今天的语音延迟配置" || len(tl.PendingInputs) != 0 {
		t.Fatalf("expected single user bubble and 0 pending inputs, got inTurn=%+v pending=%+v", tl.InTurnInputs, tl.PendingInputs)
	}

	// 4. Trivial conversational closer ("就这样吧。") likewise releases immediately without adding a second bubble.
	pw2 := doJSON(http.MethodPost, "/api/tasks/"+taskID+"/followup", `{
		"message":"顺便把音频采样率也确认一下",
		"mode":"inject",
		"voiceMode":true,
		"voiceStream":{"utteranceId":"utt_triv_2","stage":"prefix"}
	}`, nil)
	if pw2.Code != http.StatusAccepted {
		t.Fatalf("prefix2 status=%d body=%s", pw2.Code, pw2.Body.String())
	}
	_ = drainAgyInTurn(t, s, taskID, attID, leaseTok)
	sayCh2 := callDelegateBusSayAsync(s, taskID, attID, "采样率固定在 16 kHz。")
	waitBusSayWaiting(t, s, taskID)

	cw2 := doJSON(http.MethodPost, "/api/tasks/"+taskID+"/followup", `{
		"message":"就这样吧。",
		"mode":"inject",
		"voiceMode":true,
		"voiceStream":{"utteranceId":"utt_triv_2","stage":"commit"}
	}`, nil)
	if cw2.Code != http.StatusOK {
		t.Fatalf("trivial closer commit status=%d body=%s", cw2.Code, cw2.Body.String())
	}
	select {
	case sayW2 := <-sayCh2:
		if sayW2.Code != http.StatusOK || !strings.Contains(sayW2.Body.String(), `"delivered":"user"`) {
			t.Fatalf("expected delivered=user after closer commit, got %d %s", sayW2.Code, sayW2.Body.String())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("parked bus_say did not release after closer commit")
	}

	tl2, err := s.store.GetTaskTimeline(ctx, taskID, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(tl2.InTurnInputs) != 2 {
		t.Fatalf("expected 2 total user bubbles (trivial closer skipped), got %+v", tl2.InTurnInputs)
	}

	// 5. Idle task dispatch with Stage=="prefix" decorates the attempt prompt with balanced <turn_presence>
	//    and utteranceId without modifying scheduler.go TemporaryThoughtLevel behavior.
	if _, err := s.store.WriteDB().Exec(`UPDATE attempts SET state = 'succeeded' WHERE attempt_id = ?`, attID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.store.WriteDB().Exec(`UPDATE tasks SET state = 'in_review', active_attempt_id = NULL WHERE task_id = ?`, taskID); err != nil {
		t.Fatal(err)
	}
	idleW := doJSON(http.MethodPost, "/api/tasks/"+taskID+"/followup", `{
		"message":"帮我排查一下刚刚打包失败的原因",
		"voiceMode":true,
		"voiceStream":{"utteranceId":"utt_idle_1","stage":"prefix"}
	}`, nil)
	if idleW.Code != http.StatusCreated {
		t.Fatalf("idle prefix status=%d body=%s", idleW.Code, idleW.Body.String())
	}
	var idleResp protocol.FollowupTaskResponse
	_ = json.Unmarshal(idleW.Body.Bytes(), &idleResp)
	attIdle, err := s.store.GetAttemptRecord(ctx, idleResp.Attempt.AttemptID)
	if err != nil {
		t.Fatal(err)
	}
	taskNow, err := s.store.GetTask(ctx, taskID)
	if err != nil {
		t.Fatal(err)
	}
	scratchProj, err := s.store.GetProject(ctx, protocol.ScratchProjectID)
	if err != nil {
		t.Fatal(err)
	}
	idlePrompt := s.decorateVoiceSpeculativeIdlePrompt(
		ctx, taskNow, attIdle, "帮我排查一下刚刚打包失败的原因", "帮我排查一下刚刚打包失败的原因",
		&protocol.VoiceStreamNote{UtteranceID: "utt_idle_1", Stage: protocol.VoiceStreamPrefix},
	)
	df, _, _, _, err := s.buildAttemptDispatchFrameWithMeta(
		ctx, attIdle, scratchProj, protocol.ProjectAnchorConfig{},
		attemptDispatchMeta{promptOverride: idlePrompt, rawPrompt: "帮我排查一下刚刚打包失败的原因", promptPreDecorated: true},
		"", "",
	)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(df.Prompt, "utteranceId=utt_idle_1") ||
		strings.Count(df.Prompt, "<turn_presence ") != 1 ||
		strings.Count(df.Prompt, "</turn_presence>") != 1 ||
		df.TemporaryThoughtLevel != "" {
		t.Fatalf("expected single balanced <turn_presence>, utteranceId, and untouched AGY TemporaryThoughtLevel, got temp=%q prompt:\n%s", df.TemporaryThoughtLevel, df.Prompt)
	}
}

func TestVoiceSpeculative_SubstantiveTailReconciliationSteeringAndEdits(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s, taskID, attID, leaseTok, doJSON := setupVoiceSpeculativeFixture(t)

	// Scenario A: bus_say parks FIRST, then substantive tail commit arrives -> atomic handoff consumes tailInputID.
	pw := doJSON(http.MethodPost, "/api/tasks/"+taskID+"/followup", `{
		"message":"帮我检查一下登录鉴权的前后端逻辑",
		"mode":"inject",
		"voiceMode":true,
		"voiceStream":{"utteranceId":"utt_sub_parked","stage":"prefix"}
	}`, nil)
	if pw.Code != http.StatusAccepted {
		t.Fatalf("prefix status=%d body=%s", pw.Code, pw.Body.String())
	}
	_ = drainAgyInTurn(t, s, taskID, attID, leaseTok)

	sayCh := callDelegateBusSayAsync(s, taskID, attID, "前后端登录鉴权我都看完了。")
	waitBusSayWaiting(t, s, taskID)

	cw := doJSON(http.MethodPost, "/api/tasks/"+taskID+"/followup", `{
		"message":"先别管前端，只看后端中间件",
		"mode":"inject",
		"voiceMode":true,
		"voiceStream":{"utteranceId":"utt_sub_parked","stage":"commit"}
	}`, nil)
	if cw.Code != http.StatusAccepted {
		t.Fatalf("substantive commit (parked) status=%d body=%s", cw.Code, cw.Body.String())
	}

	var held map[string]any
	select {
	case sayW := <-sayCh:
		if sayW.Code != http.StatusOK || json.Unmarshal(sayW.Body.Bytes(), &held) != nil {
			t.Fatalf("parked bus_say status=%d body=%s", sayW.Code, sayW.Body.String())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("parked bus_say did not unblock after substantive commit")
	}
	if held["delivered"] != "held_for_tail_check" ||
		held["utterance_id"] != "utt_sub_parked" ||
		held["voice_tail"] != "先别管前端，只看后端中间件" ||
		held["unpublished_draft_body"] != "前后端登录鉴权我都看完了。" ||
		strings.TrimSpace(held["instruction"].(string)) == "" {
		t.Fatalf("unexpected held_for_tail_check payload: %+v", held)
	}

	// Stale draft must NOT appear in attempt raw events; tail appears in InTurnInputs with 0 queued PendingInputs.
	rawEvs, err := s.store.ListAttemptRawEvents(ctx, attID, 0, 50)
	if err != nil {
		t.Fatal(err)
	}
	for _, ev := range rawEvs {
		if ev.Kind == protocol.EventACPMessageBatch && strings.Contains(ev.Payload["text"].(string), "前后端登录鉴权我都看完了") {
			t.Fatalf("stale unpublished draft leaked to timeline: %+v", ev)
		}
	}
	tlA, err := s.store.GetTaskTimeline(ctx, taskID, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(tlA.PendingInputs) != 0 || len(tlA.InTurnInputs) != 2 || tlA.InTurnInputs[1].Body != "先别管前端，只看后端中间件" {
		t.Fatalf("expected clean consumed tail without queued row, got pending=%+v inTurn=%+v", tlA.PendingInputs, tlA.InTurnInputs)
	}
	if dup := drainAgyInTurn(t, s, taskID, attID, leaseTok); len(dup) != 0 {
		t.Fatalf("expected zero duplicate drain after parked tail check, got %+v", dup)
	}
	reconciledW := <-callDelegateBusSayAsync(s, taskID, attID, "收到，只看后端中间件的话没有异常。")
	if reconciledW.Code != http.StatusOK || !strings.Contains(reconciledW.Body.String(), `"delivered":"user"`) {
		t.Fatalf("expected reconciled bus_say to deliver immediately, got %d %s", reconciledW.Code, reconciledW.Body.String())
	}

	// Scenario B: commit arrives BEFORE final-step bus_say, AND user edits queued tail before bus_say reconciles ->
	// bus_say atomically consumes tailInputID and returns the EDITED body (never stale pre-edit text, zero double-delivery).
	pwB := doJSON(http.MethodPost, "/api/tasks/"+taskID+"/followup", `{
		"message":"帮我查一下最近的构建日志有没有报错",
		"mode":"inject",
		"voiceMode":true,
		"voiceStream":{"utteranceId":"utt_sub_race","stage":"prefix"}
	}`, nil)
	if pwB.Code != http.StatusAccepted {
		t.Fatalf("prefix B status=%d body=%s", pwB.Code, pwB.Body.String())
	}
	_ = drainAgyInTurn(t, s, taskID, attID, leaseTok)

	cwB := doJSON(http.MethodPost, "/api/tasks/"+taskID+"/followup", `{
		"message":"不对，我要查昨天晚上的构建",
		"mode":"inject",
		"voiceMode":true,
		"voiceStream":{"utteranceId":"utt_sub_race","stage":"commit"}
	}`, nil)
	if cwB.Code != http.StatusAccepted {
		t.Fatalf("commit B status=%d body=%s", cwB.Code, cwB.Body.String())
	}
	var cwBResp protocol.FollowupTaskResponse
	_ = json.Unmarshal(cwB.Body.Bytes(), &cwBResp)
	if cwBResp.PendingInput == nil {
		t.Fatalf("expected queued PendingInput when bus_say was not waiting yet, got %+v", cwBResp)
	}
	// User edits the queued tail before bus_say fires!
	editW := doJSON(http.MethodPatch, "/api/tasks/"+taskID+"/queue/"+cwBResp.PendingInput.InputID, `{"body":"不对，我要查昨天晚上十点后的构建"}`, nil)
	if editW.Code != http.StatusOK {
		t.Fatalf("edit queued tail status=%d body=%s", editW.Code, editW.Body.String())
	}

	raceSayW := <-callDelegateBusSayAsync(s, taskID, attID, "今天的构建日志没有任何报错。")
	var raceHeld map[string]any
	if raceSayW.Code != http.StatusOK || json.Unmarshal(raceSayW.Body.Bytes(), &raceHeld) != nil {
		t.Fatalf("race bus_say status=%d body=%s", raceSayW.Code, raceSayW.Body.String())
	}
	if raceHeld["delivered"] != "held_for_tail_check" ||
		raceHeld["voice_tail"] != "不对，我要查昨天晚上十点后的构建" ||
		raceHeld["unpublished_draft_body"] != "今天的构建日志没有任何报错。" {
		t.Fatalf("expected held_for_tail_check with EDITED tail body, got %+v", raceHeld)
	}
	if dupB := drainAgyInTurn(t, s, taskID, attID, leaseTok); len(dupB) != 0 {
		t.Fatalf("tailInputID double-delivered after bus_say consumed it: %+v", dupB)
	}

	// Scenario C1: commit arrives BEFORE bus_say while _session/steering briefly owns tailInputID,
	// then steering clears (deferred) within the lock-free poll window -> bus_say waits WITHOUT
	// holding writeGate, atomically consumes tailInputID, and returns held_for_tail_check (zero loss/dup).
	pwC := doJSON(http.MethodPost, "/api/tasks/"+taskID+"/followup", `{
		"message":"帮我核对一下原生转向的排队逻辑",
		"mode":"inject",
		"voiceMode":true,
		"voiceStream":{"utteranceId":"utt_sub_steer_def","stage":"prefix"}
	}`, nil)
	if pwC.Code != http.StatusAccepted {
		t.Fatalf("prefix C1 status=%d body=%s", pwC.Code, pwC.Body.String())
	}
	_ = drainAgyInTurn(t, s, taskID, attID, leaseTok)
	cwC := doJSON(http.MethodPost, "/api/tasks/"+taskID+"/followup", `{
		"message":"顺便确认一下重发保护",
		"mode":"inject",
		"voiceMode":true,
		"voiceStream":{"utteranceId":"utt_sub_steer_def","stage":"commit"}
	}`, nil)
	if cwC.Code != http.StatusAccepted {
		t.Fatalf("commit C1 status=%d body=%s", cwC.Code, cwC.Body.String())
	}
	var cwCResp protocol.FollowupTaskResponse
	_ = json.Unmarshal(cwC.Body.Bytes(), &cwCResp)
	if cwCResp.PendingInput == nil {
		t.Fatalf("expected queued PendingInput for steering deferred test, got %+v", cwCResp)
	}
	if err := s.store.SetPendingInputSteeringInFlight(ctx, taskID, cwCResp.PendingInput.InputID, attID); err != nil {
		t.Fatal(err)
	}
	sayC1Ch := callDelegateBusSayAsync(s, taskID, attID, "原生转向已经包含重发保护。")
	time.Sleep(35 * time.Millisecond)
	select {
	case premature := <-sayC1Ch:
		t.Fatalf("bus_say must wait for steering-in-flight resolution before deciding, got %d %s", premature.Code, premature.Body.String())
	default:
	}
	// Verify writeGate is NOT held while polling in-flight steering ownership.
	steerLockDone := make(chan struct{})
	go func() {
		s.writeGate.Lock()
		s.writeGate.Unlock()
		close(steerLockDone)
	}()
	select {
	case <-steerLockDone:
	case <-time.After(300 * time.Millisecond):
		t.Fatal("in-flight steering wait held writeGate")
	}
	// Runner reports deferred -> clears steeringInFlightAttemptId while row stays queued.
	if err := s.store.SetPendingInputSteeringInFlight(ctx, taskID, cwCResp.PendingInput.InputID, ""); err != nil {
		t.Fatal(err)
	}
	var heldC1 map[string]any
	select {
	case sayC1W := <-sayC1Ch:
		if sayC1W.Code != http.StatusOK || json.Unmarshal(sayC1W.Body.Bytes(), &heldC1) != nil {
			t.Fatalf("steering deferred bus_say status=%d body=%s", sayC1W.Code, sayC1W.Body.String())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("bus_say did not consume deferred steering tail within poll window")
	}
	if heldC1["delivered"] != "held_for_tail_check" || heldC1["voice_tail"] != "顺便确认一下重发保护" {
		t.Fatalf("expected held_for_tail_check after deferred steering, got %+v", heldC1)
	}
	if dupC1 := drainAgyInTurn(t, s, taskID, attID, leaseTok); len(dupC1) != 0 {
		t.Fatalf("expected zero duplicate drain after deferred steering consume, got %+v", dupC1)
	}

	// Scenario C2: steering confirms injected (state != queued) within poll window -> bus_say delivers straight through.
	pwC2 := doJSON(http.MethodPost, "/api/tasks/"+taskID+"/followup", `{
		"message":"再帮我核对一下确认注入的路径",
		"mode":"inject",
		"voiceMode":true,
		"voiceStream":{"utteranceId":"utt_sub_steer_ok","stage":"prefix"}
	}`, nil)
	if pwC2.Code != http.StatusAccepted {
		t.Fatalf("prefix C2 status=%d body=%s", pwC2.Code, pwC2.Body.String())
	}
	_ = drainAgyInTurn(t, s, taskID, attID, leaseTok)
	cwC2 := doJSON(http.MethodPost, "/api/tasks/"+taskID+"/followup", `{
		"message":"确认后直接发结果",
		"mode":"inject",
		"voiceMode":true,
		"voiceStream":{"utteranceId":"utt_sub_steer_ok","stage":"commit"}
	}`, nil)
	if cwC2.Code != http.StatusAccepted {
		t.Fatalf("commit C2 status=%d body=%s", cwC2.Code, cwC2.Body.String())
	}
	var cwC2Resp protocol.FollowupTaskResponse
	_ = json.Unmarshal(cwC2.Body.Bytes(), &cwC2Resp)
	if cwC2Resp.PendingInput == nil {
		t.Fatalf("expected queued PendingInput for steering injected test, got %+v", cwC2Resp)
	}
	if err := s.store.SetPendingInputSteeringInFlight(ctx, taskID, cwC2Resp.PendingInput.InputID, attID); err != nil {
		t.Fatal(err)
	}
	sayC2Ch := callDelegateBusSayAsync(s, taskID, attID, "注入路径确认完成。")
	time.Sleep(35 * time.Millisecond)
	if _, err := s.store.WriteDB().Exec(`UPDATE task_pending_inputs SET state = 'dispatched' WHERE input_id = ?`, cwC2Resp.PendingInput.InputID); err != nil {
		t.Fatal(err)
	}
	select {
	case sayC2W := <-sayC2Ch:
		if sayC2W.Code != http.StatusOK || !strings.Contains(sayC2W.Body.String(), `"delivered":"user"`) {
			t.Fatalf("expected delivered=user once steering confirmed injected, got %d %s", sayC2W.Code, sayC2W.Body.String())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("bus_say did not deliver after steering confirmed injected")
	}

	// Scenario D: commit arrives BEFORE bus_say, AND model ALREADY drained tailInputID -> bus_say delivers straight through.
	pwD := doJSON(http.MethodPost, "/api/tasks/"+taskID+"/followup", `{
		"message":"帮我统计一下接口响应时间的分布",
		"mode":"inject",
		"voiceMode":true,
		"voiceStream":{"utteranceId":"utt_sub_consumed","stage":"prefix"}
	}`, nil)
	if pwD.Code != http.StatusAccepted {
		t.Fatalf("prefix D status=%d body=%s", pwD.Code, pwD.Body.String())
	}
	_ = drainAgyInTurn(t, s, taskID, attID, leaseTok)
	cwD := doJSON(http.MethodPost, "/api/tasks/"+taskID+"/followup", `{
		"message":"顺便把 P99 也列出来",
		"mode":"inject",
		"voiceMode":true,
		"voiceStream":{"utteranceId":"utt_sub_consumed","stage":"commit"}
	}`, nil)
	if cwD.Code != http.StatusAccepted {
		t.Fatalf("commit D status=%d body=%s", cwD.Code, cwD.Body.String())
	}
	drainedD := drainAgyInTurn(t, s, taskID, attID, leaseTok)
	if len(drainedD) != 1 || !strings.HasSuffix(drainedD[0], "顺便把 P99 也列出来") {
		t.Fatalf("expected model to drain tail before bus_say, got %+v", drainedD)
	}
	sayDW := <-callDelegateBusSayAsync(s, taskID, attID, "P50 是 18 毫秒，P99 是 42 毫秒。")
	if sayDW.Code != http.StatusOK || !strings.Contains(sayDW.Body.String(), `"delivered":"user"`) {
		t.Fatalf("expected bus_say to pass straight through after tail already consumed, got %d %s", sayDW.Code, sayDW.Body.String())
	}
}

func TestVoiceSpeculative_CancelDisconnectPreservesTailAndZeroWriteGateLock(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s, taskID, attID, leaseTok, doJSON := setupVoiceSpeculativeFixture(t)

	// 1. Verify parked bus_say routed through s.Handler() (fenceRequestsWithVoiceSpecBypass) NEVER holds writeGate!
	pw := doJSON(http.MethodPost, "/api/tasks/"+taskID+"/followup", `{
		"message":"帮我梳理一下这次发布的所有改动",
		"mode":"inject",
		"voiceMode":true,
		"voiceStream":{"utteranceId":"utt_cancel_1","stage":"prefix"}
	}`, nil)
	if pw.Code != http.StatusAccepted {
		t.Fatalf("prefix status=%d body=%s", pw.Code, pw.Body.String())
	}
	_ = drainAgyInTurn(t, s, taskID, attID, leaseTok)

	// Route through full s.Handler() middleware chain via local_ws runner auth to test fenceRequestsWithVoiceSpecBypass!
	routedSayCh := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		raw, _ := json.Marshal(map[string]any{
			"callerTaskId":    taskID,
			"callerAttemptId": attID,
			"to":              "user",
			"body":            "这次发布一共包含五项改动。",
			"end":             true,
		})
		req := httptest.NewRequest(http.MethodPost, "/api/runner/delegate/bus-say", strings.NewReader(string(raw)))
		req.RemoteAddr = "127.0.0.1:4315"
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Orbit-Machine-Id", "hub-node")
		req.Header.Set("Authorization", "Bearer runner-test-secret")
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, req)
		routedSayCh <- w
	}()
	waitBusSayWaiting(t, s, taskID)

	lockDone := make(chan struct{})
	go func() {
		s.writeGate.Lock()
		s.writeGate.Unlock()
		close(lockDone)
	}()
	select {
	case <-lockDone:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("parked bus_say routed through Handler() held writeGate across speculative wait")
	}

	intW := doJSON(http.MethodPost, "/api/tasks/"+taskID+"/voice-interrupt", `{"eventId":"","heardBody":"","releaseStandby":true}`, nil)
	if intW.Code != http.StatusOK {
		t.Fatalf("voice-interrupt releaseStandby status=%d body=%s", intW.Code, intW.Body.String())
	}
	select {
	case sayW := <-routedSayCh:
		if sayW.Code != http.StatusOK || !strings.Contains(sayW.Body.String(), `"delivered":"canceled_by_user"`) || !strings.Contains(sayW.Body.String(), `"utterance_id":"utt_cancel_1"`) {
			t.Fatalf("expected canceled_by_user on releaseStandby, got %d %s", sayW.Code, sayW.Body.String())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("parked bus_say did not unblock on releaseStandby")
	}

	// 2. Parked bus_say context disconnects right before/during substantive commit -> tail is NEVER lost (stays queued and drainable)!
	pwLoss := doJSON(http.MethodPost, "/api/tasks/"+taskID+"/followup", `{
		"message":"帮我检查一下语音中断后的恢复流程",
		"mode":"inject",
		"voiceMode":true,
		"voiceStream":{"utteranceId":"utt_disconnect_1","stage":"prefix"}
	}`, nil)
	if pwLoss.Code != http.StatusAccepted {
		t.Fatalf("prefix disconnect status=%d body=%s", pwLoss.Code, pwLoss.Body.String())
	}
	_ = drainAgyInTurn(t, s, taskID, attID, leaseTok)

	sayCtx, cancelSay := context.WithCancel(context.Background())
	discSayCh := callDelegateBusSayAsyncCtx(sayCtx, s, taskID, attID, "恢复流程草稿。")
	waitBusSayWaiting(t, s, taskID)
	cancelSay()
	discSayW := <-discSayCh
	if discSayW.Code != http.StatusOK || !strings.Contains(discSayW.Body.String(), `"delivered":"canceled_by_user"`) {
		t.Fatalf("expected canceled_by_user on ctx cancel, got %d %s", discSayW.Code, discSayW.Body.String())
	}

	// Substantive commit arriving right after parked waiter exited MUST persist & remain drainable (zero lost tail!).
	cwLoss := doJSON(http.MethodPost, "/api/tasks/"+taskID+"/followup", `{
		"message":"还要顺便检查重连超时",
		"mode":"inject",
		"voiceMode":true,
		"voiceStream":{"utteranceId":"utt_disconnect_1","stage":"commit"}
	}`, nil)
	if cwLoss.Code != http.StatusAccepted {
		t.Fatalf("commit after disconnect status=%d body=%s", cwLoss.Code, cwLoss.Body.String())
	}
	drainedAfterDisc := drainAgyInTurn(t, s, taskID, attID, leaseTok)
	if len(drainedAfterDisc) != 1 || !strings.HasSuffix(drainedAfterDisc[0], "还要顺便检查重连超时") {
		t.Fatalf("substantive tail was lost after parked bus_say disconnect: drained=%+v", drainedAfterDisc)
	}

	// 3. Barge-in truncation on /voice-interrupt also cancels active speculative gate cleanly.
	origSay, _, err := s.store.RecordBusSayToUserDetailAndNotify(ctx, taskID, attID, "agent:hub-node", "这是一条正在播报的回复。", "", "", "k_spec_barge_1", true)
	if err != nil {
		t.Fatal(err)
	}
	pw2 := doJSON(http.MethodPost, "/api/tasks/"+taskID+"/followup", `{
		"message":"另外帮我看下测试覆盖率情况",
		"mode":"inject",
		"voiceMode":true,
		"voiceStream":{"utteranceId":"utt_cancel_2","stage":"prefix"}
	}`, nil)
	if pw2.Code != http.StatusAccepted {
		t.Fatalf("prefix2 status=%d body=%s", pw2.Code, pw2.Body.String())
	}
	_ = drainAgyInTurn(t, s, taskID, attID, leaseTok)
	sayCh2 := callDelegateBusSayAsync(s, taskID, attID, "测试覆盖率目前是百分之八十。")
	waitBusSayWaiting(t, s, taskID)

	bargeW := doJSON(http.MethodPost, "/api/tasks/"+taskID+"/voice-interrupt", `{"eventId":"`+origSay.EventID+`","heardBody":"这是一条…"}`, nil)
	if bargeW.Code != http.StatusOK {
		t.Fatalf("barge-in voice-interrupt status=%d body=%s", bargeW.Code, bargeW.Body.String())
	}
	select {
	case sayW2 := <-sayCh2:
		if sayW2.Code != http.StatusOK || !strings.Contains(sayW2.Body.String(), `"delivered":"canceled_by_user"`) {
			t.Fatalf("expected canceled_by_user on barge-in interrupt, got %d %s", sayW2.Code, sayW2.Body.String())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("parked bus_say did not unblock on barge-in voice-interrupt")
	}

	rawEvs, _ := s.store.ListAttemptRawEvents(ctx, attID, 0, 50)
	for _, ev := range rawEvs {
		if ev.Kind == protocol.EventACPMessageBatch && ev.Payload["source"] == "bus_say" {
			txt, _ := ev.Payload["text"].(string)
			if strings.Contains(txt, "这次发布一共包含五项改动") || strings.Contains(txt, "测试覆盖率目前是百分之八十") || strings.Contains(txt, "恢复流程草稿") {
				t.Fatalf("canceled speculative draft leaked to timeline: %+v", ev)
			}
		}
	}

	// 4. Wait timeout cleanly discards held draft and invalid voiceStream stage returns 400.
	s.voiceSpec.mu.Lock()
	s.voiceSpec.waitTimeout = 60 * time.Millisecond
	s.voiceSpec.mu.Unlock()
	pw3 := doJSON(http.MethodPost, "/api/tasks/"+taskID+"/followup", `{
		"message":"最后再确认一下超时清理逻辑",
		"mode":"inject",
		"voiceMode":true,
		"voiceStream":{"utteranceId":"utt_timeout_1","stage":"prefix"}
	}`, nil)
	if pw3.Code != http.StatusAccepted {
		t.Fatalf("prefix3 status=%d body=%s", pw3.Code, pw3.Body.String())
	}
	_ = drainAgyInTurn(t, s, taskID, attID, leaseTok)
	sayW3 := <-callDelegateBusSayAsync(s, taskID, attID, "超时的草稿不应发布。")
	if sayW3.Code != http.StatusOK || !strings.Contains(sayW3.Body.String(), `"delivered":"canceled_by_user"`) {
		t.Fatalf("expected canceled_by_user on timeout, got %d %s", sayW3.Code, sayW3.Body.String())
	}
	badW := doJSON(http.MethodPost, "/api/tasks/"+taskID+"/followup", `{
		"message":"bad stage",
		"voiceMode":true,
		"voiceStream":{"utteranceId":"utt_bad","stage":"bogus"}
	}`, nil)
	if badW.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid voiceStream stage, got %d %s", badW.Code, badW.Body.String())
	}

	// 5. Pre-bus_say cancel retains canceled gate so the first late speculative draft on the same attempt
	//    is intercepted with canceled_by_user, while a subsequent non-speculative followup clears lingering canceled gates.
	pwLate := doJSON(http.MethodPost, "/api/tasks/"+taskID+"/followup", `{
		"message":"帮我查一下迟到草稿的拦截路径",
		"mode":"inject",
		"voiceMode":true,
		"voiceStream":{"utteranceId":"utt_late_cancel","stage":"prefix"}
	}`, nil)
	if pwLate.Code != http.StatusAccepted {
		t.Fatalf("prefix late cancel status=%d body=%s", pwLate.Code, pwLate.Body.String())
	}
	_ = drainAgyInTurn(t, s, taskID, attID, leaseTok)
	// Cancel BEFORE bus_say arrives!
	if w := doJSON(http.MethodPost, "/api/tasks/"+taskID+"/voice-interrupt", `{"eventId":"","heardBody":"","releaseStandby":true}`, nil); w.Code != http.StatusOK {
		t.Fatalf("pre-bus_say cancel status=%d body=%s", w.Code, w.Body.String())
	}
	lateSayW := <-callDelegateBusSayAsync(s, taskID, attID, "这是取消后迟到的推测草稿。")
	if lateSayW.Code != http.StatusOK ||
		!strings.Contains(lateSayW.Body.String(), `"delivered":"canceled_by_user"`) ||
		!strings.Contains(lateSayW.Body.String(), `"utterance_id":"utt_late_cancel"`) {
		t.Fatalf("expected first late bus_say after pre-bus_say cancel to return canceled_by_user, got %d %s", lateSayW.Code, lateSayW.Body.String())
	}
	afterLateW := <-callDelegateBusSayAsync(s, taskID, attID, "迟到拦截后的正常回复。")
	if afterLateW.Code != http.StatusOK || !strings.Contains(afterLateW.Body.String(), `"delivered":"user"`) {
		t.Fatalf("expected subsequent bus_say to deliver once canceled gate was consumed, got %d %s", afterLateW.Code, afterLateW.Body.String())
	}

	// Cancel before bus_say, then send ordinary non-speculative followup (cleanVoiceStream == nil) ->
	// lingering canceled gate MUST be cleared so the new turn's bus_say delivers immediately.
	pwClear := doJSON(http.MethodPost, "/api/tasks/"+taskID+"/followup", `{
		"message":"帮我查一下残留取消门控清理",
		"mode":"inject",
		"voiceMode":true,
		"voiceStream":{"utteranceId":"utt_clear_cancel","stage":"prefix"}
	}`, nil)
	if pwClear.Code != http.StatusAccepted {
		t.Fatalf("prefix clear cancel status=%d body=%s", pwClear.Code, pwClear.Body.String())
	}
	_ = drainAgyInTurn(t, s, taskID, attID, leaseTok)
	if w := doJSON(http.MethodPost, "/api/tasks/"+taskID+"/voice-interrupt", `{"eventId":"","heardBody":"","releaseStandby":true}`, nil); w.Code != http.StatusOK {
		t.Fatalf("cancel clear status=%d body=%s", w.Code, w.Body.String())
	}
	normW := doJSON(http.MethodPost, "/api/tasks/"+taskID+"/followup", `{
		"message":"改聊一个全新的普通问题",
		"mode":"inject",
		"voiceMode":true
	}`, nil)
	if normW.Code != http.StatusAccepted {
		t.Fatalf("ordinary followup status=%d body=%s", normW.Code, normW.Body.String())
	}
	_ = drainAgyInTurn(t, s, taskID, attID, leaseTok)
	normSayW := <-callDelegateBusSayAsync(s, taskID, attID, "全新普通问题的正常回复。")
	if normSayW.Code != http.StatusOK || !strings.Contains(normSayW.Body.String(), `"delivered":"user"`) {
		t.Fatalf("expected ordinary followup to clear lingering canceled gate, got %d %s", normSayW.Code, normSayW.Body.String())
	}
	rawFinal, _ := s.store.ListAttemptRawEvents(ctx, attID, 0, 80)
	for _, ev := range rawFinal {
		if ev.Kind == protocol.EventACPMessageBatch && ev.Payload["source"] == "bus_say" {
			txt, _ := ev.Payload["text"].(string)
			if strings.Contains(txt, "这是取消后迟到的推测草稿") {
				t.Fatalf("late canceled speculative draft leaked to timeline: %+v", ev)
			}
		}
	}
}

func TestVoiceSpeculative_RawAudioPromptDecorationKeepsCleanTimeline(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s, taskID, attID, _, doJSON := setupVoiceSpeculativeFixture(t)

	// Transition task to idle so followup dispatches a fresh Attempt.
	if _, err := s.store.WriteDB().Exec(`UPDATE attempts SET state = 'succeeded' WHERE attempt_id = ?`, attID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.store.WriteDB().Exec(`UPDATE tasks SET state = 'in_review', active_attempt_id = NULL WHERE task_id = ?`, taskID); err != nil {
		t.Fatal(err)
	}

	wavBytes := []byte("RIFF\x24\x00\x00\x00WAVEfmt \x10\x00\x00\x00\x01\x00\x01\x00\x80\x3e\x00\x00\x00\x7d\x00\x00\x02\x00\x10\x00data\x00\x00\x00\x00")
	sum := sha256.Sum256(wavBytes)
	wavSha := hex.EncodeToString(sum[:])
	if err := s.store.PutBlobRecord(ctx, wavSha, int64(len(wavBytes)), "blobs/"+wavSha); err != nil {
		t.Fatal(err)
	}

	rawTranscript := "Please check my pronunciation of thorough and schedule."
	imgAtt := []protocol.PromptAttachment{{SHA256: wavSha, Name: "shot.png", MimeType: "image/png", SizeBytes: int64(len(wavBytes))}}
	wavAtt := []protocol.PromptAttachment{{SHA256: wavSha, Name: "voice-utterance.wav", MimeType: "audio/wav", SizeBytes: int64(len(wavBytes))}}

	// Behavioral invariants of decorateRawVoiceAudioPrompt: no-op without voiceMode or without audio/*;
	// prepends non-empty guidance while preserving rawTranscript suffix when both are present.
	if got := decorateRawVoiceAudioPrompt(rawTranscript, false, wavAtt); got != rawTranscript {
		t.Fatalf("non-voiceMode must not decorate prompt, got %q", got)
	}
	if got := decorateRawVoiceAudioPrompt(rawTranscript, true, imgAtt); got != rawTranscript {
		t.Fatalf("non-audio attachment must not decorate prompt, got %q", got)
	}
	decorated := decorateRawVoiceAudioPrompt(rawTranscript, true, wavAtt)
	if decorated == rawTranscript || !strings.HasSuffix(decorated, "\n"+rawTranscript) {
		t.Fatalf("expected raw-audio prefix preserving trailing transcript, got %q", decorated)
	}

	// End-to-end HTTP followup with voiceMode=true + audio/wav keeps UI Attempt.PromptText clean.
	reqBody, _ := json.Marshal(protocol.FollowupTaskRequest{
		Message:     rawTranscript,
		Mode:        protocol.FollowupModeQueue,
		VoiceMode:   true,
		Attachments: wavAtt,
	})
	fw := doJSON(http.MethodPost, "/api/tasks/"+taskID+"/followup", string(reqBody), nil)
	if fw.Code != http.StatusCreated {
		t.Fatalf("raw audio followup status=%d body=%s", fw.Code, fw.Body.String())
	}
	var fResp protocol.FollowupTaskResponse
	if err := json.Unmarshal(fw.Body.Bytes(), &fResp); err != nil || fResp.Attempt == nil {
		t.Fatalf("decode raw audio followup: %v body=%s", err, fw.Body.String())
	}
	if fResp.Attempt.PromptText != rawTranscript {
		t.Fatalf("timeline Attempt.PromptText must stay clean raw transcript, got %q", fResp.Attempt.PromptText)
	}
	attRec, err := s.store.GetAttemptRecord(ctx, fResp.Attempt.AttemptID)
	if err != nil {
		t.Fatal(err)
	}
	if len(attRec.Attachments) != 1 || attRec.Attachments[0].MimeType != "audio/wav" || attRec.Attachments[0].SHA256 != wavSha {
		t.Fatalf("expected persisted audio/wav attachment on attempt, got %+v", attRec.Attachments)
	}
	scratchProj, err := s.store.GetProject(ctx, protocol.ScratchProjectID)
	if err != nil {
		t.Fatal(err)
	}
	dec, err := s.decorateAttemptPromptWithMeta(ctx, attRec, decorated, nil)
	if err != nil {
		t.Fatal(err)
	}
	df, _, _, _, err := s.buildAttemptDispatchFrameWithMeta(
		ctx, attRec, scratchProj, protocol.ProjectAnchorConfig{},
		attemptDispatchMeta{promptOverride: dec.prompt, rawPrompt: rawTranscript, promptPreDecorated: true},
		"", "",
	)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(df.Prompt, decorated) || len(df.Attachments) != 1 || df.Attachments[0].MimeType != "audio/wav" {
		t.Fatalf("expected dispatch frame to carry decorated raw-audio cue and audio attachment, got atts=%+v prompt=%q", df.Attachments, df.Prompt)
	}
}

func TestVoiceSpeculative_ConcurrentBusSayWaitersNeverLeakPreTailDraft(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s, taskID, attID, leaseTok, doJSON := setupVoiceSpeculativeFixture(t)

	// 1. Two concurrent bus_say calls park on the same open speculative gate; a non-trivial tail commits.
	//    Waiter 1 consumes tailInputID and gets held_for_tail_check; Waiter 2 MUST ALSO get
	//    held_for_tail_check (tail_already_consumed=true) instead of delivering its stale pre-tail draft!
	pw := doJSON(http.MethodPost, "/api/tasks/"+taskID+"/followup", `{
		"message":"帮我排查一下今天的生产部署状态",
		"mode":"inject",
		"voiceMode":true,
		"voiceStream":{"utteranceId":"utt_conc_sub","stage":"prefix"}
	}`, nil)
	if pw.Code != http.StatusAccepted {
		t.Fatalf("prefix status=%d body=%s", pw.Code, pw.Body.String())
	}
	_ = drainAgyInTurn(t, s, taskID, attID, leaseTok)

	sayCh1 := callDelegateBusSayAsync(s, taskID, attID, "第一个未核对推测草稿。")
	sayCh2 := callDelegateBusSayAsync(s, taskID, attID, "第二个未核对推测草稿。")
	waitBusSayWaiters(t, s, taskID, 2)

	cw := doJSON(http.MethodPost, "/api/tasks/"+taskID+"/followup", `{
		"message":"不对，只看数据库迁移日志",
		"mode":"inject",
		"voiceMode":true,
		"voiceStream":{"utteranceId":"utt_conc_sub","stage":"commit"}
	}`, nil)
	if cw.Code != http.StatusAccepted {
		t.Fatalf("substantive commit status=%d body=%s", cw.Code, cw.Body.String())
	}

	readResp := func(ch <-chan *httptest.ResponseRecorder, label string) map[string]any {
		t.Helper()
		select {
		case w := <-ch:
			var m map[string]any
			if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &m) != nil {
				t.Fatalf("%s status=%d body=%s", label, w.Code, w.Body.String())
			}
			return m
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for %s", label)
			return nil
		}
	}
	r1 := readResp(sayCh1, "waiter 1")
	r2 := readResp(sayCh2, "waiter 2")

	alreadyConsumedCount := 0
	for idx, r := range []map[string]any{r1, r2} {
		if r["delivered"] != "held_for_tail_check" ||
			r["utterance_id"] != "utt_conc_sub" ||
			r["voice_tail"] != "不对，只看数据库迁移日志" ||
			strings.TrimSpace(r["instruction"].(string)) == "" {
			t.Fatalf("waiter %d expected held_for_tail_check, got %+v", idx+1, r)
		}
		if r["tail_already_consumed"] == true {
			alreadyConsumedCount++
		}
	}
	if alreadyConsumedCount != 1 {
		t.Fatalf("expected exactly one waiter with tail_already_consumed=true, got r1=%+v r2=%+v", r1, r2)
	}

	rawEvs, err := s.store.ListAttemptRawEvents(ctx, attID, 0, 50)
	if err != nil {
		t.Fatal(err)
	}
	for _, ev := range rawEvs {
		if ev.Kind == protocol.EventACPMessageBatch && ev.Payload["source"] == "bus_say" {
			txt, _ := ev.Payload["text"].(string)
			if strings.Contains(txt, "未核对推测草稿") {
				t.Fatalf("stale concurrent pre-tail draft leaked to timeline: %+v", ev)
			}
		}
	}
	if dup := drainAgyInTurn(t, s, taskID, attID, leaseTok); len(dup) != 0 {
		t.Fatalf("expected tailInputID consumed once with zero duplicate drain, got %+v", dup)
	}
	reconciledW := <-callDelegateBusSayAsync(s, taskID, attID, "收到，数据库迁移日志一切正常。")
	if reconciledW.Code != http.StatusOK || !strings.Contains(reconciledW.Body.String(), `"delivered":"user"`) {
		t.Fatalf("expected subsequent reconciled bus_say to deliver cleanly, got %d %s", reconciledW.Code, reconciledW.Body.String())
	}

	// 2. Concurrent parked waiters on a trivial tail both deliver cleanly.
	pwTriv := doJSON(http.MethodPost, "/api/tasks/"+taskID+"/followup", `{
		"message":"再顺便核对一下定时任务状态",
		"mode":"inject",
		"voiceMode":true,
		"voiceStream":{"utteranceId":"utt_conc_triv","stage":"prefix"}
	}`, nil)
	if pwTriv.Code != http.StatusAccepted {
		t.Fatalf("trivial prefix status=%d body=%s", pwTriv.Code, pwTriv.Body.String())
	}
	_ = drainAgyInTurn(t, s, taskID, attID, leaseTok)

	trivCh1 := callDelegateBusSayAsync(s, taskID, attID, "定时任务都在正常运行。")
	trivCh2 := callDelegateBusSayAsync(s, taskID, attID, "没有积压告警。")
	waitBusSayWaiters(t, s, taskID, 2)

	cwTriv := doJSON(http.MethodPost, "/api/tasks/"+taskID+"/followup", `{
		"message":"",
		"mode":"inject",
		"voiceMode":true,
		"voiceStream":{"utteranceId":"utt_conc_triv","stage":"commit"}
	}`, nil)
	if cwTriv.Code != http.StatusOK {
		t.Fatalf("trivial commit status=%d body=%s", cwTriv.Code, cwTriv.Body.String())
	}
	for idx, ch := range []<-chan *httptest.ResponseRecorder{trivCh1, trivCh2} {
		select {
		case w := <-ch:
			if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"delivered":"user"`) {
				t.Fatalf("trivial waiter %d expected delivered=user, got %d %s", idx+1, w.Code, w.Body.String())
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for trivial waiter %d", idx+1)
		}
	}
}
