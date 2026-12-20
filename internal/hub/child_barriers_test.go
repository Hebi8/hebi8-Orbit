package hub_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

func TestFanInBarrierMergeAndFailureShortCircuit(t *testing.T) {
	env := setupMultiProjectBus(t)
	col := newDispatchCollector(env)

	// Create parent session P.
	code, raw := env.doAPI(t, http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Title: "Barrier Parent",
		Goal:  "Spawn 3 parallel workers",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create parent = %d: %s", code, string(raw))
	}
	var parent protocol.CreateTaskResponse
	_ = json.Unmarshal(raw, &parent)
	dfP1 := col.waitTask(t, parent.Task.TaskID, 5*time.Second)

	// 1. Spawn 3 parallel workers via Runner delegate spawn (defaults to settle_policy="barrier", barrier_group=dfP1.AttemptID).
	workerIDs := make([]string, 3)
	workerDFs := make([]protocol.AttemptDispatchFrame, 3)
	for i := 0; i < 3; i++ {
		code, raw = env.doRunnerDelegate(t, "spawn", map[string]any{
			"parentTaskId":    parent.Task.TaskID,
			"parentAttemptId": dfP1.AttemptID,
			"title":           fmt.Sprintf("Parallel Worker %d", i+1),
			"role":            fmt.Sprintf("worker-%d", i+1),
			"goal":            fmt.Sprintf("Compute shard %d", i+1),
		})
		if code != http.StatusCreated {
			t.Fatalf("delegate spawn worker %d = %d: %s", i+1, code, string(raw))
		}
		var wResp protocol.CreateTaskResponse
		_ = json.Unmarshal(raw, &wResp)
		if wResp.Task.SettlePolicy != "barrier" || wResp.Task.BarrierGroup != dfP1.AttemptID {
			t.Fatalf("expected agent delegate spawn default barrier (%s), got policy=%q group=%q", dfP1.AttemptID, wResp.Task.SettlePolicy, wResp.Task.BarrierGroup)
		}
		workerIDs[i] = wResp.Task.TaskID
		workerDFs[i] = col.waitTask(t, wResp.Task.TaskID, 5*time.Second)
	}

	// Finish parent turn #1 so parent is idle and ready to wake.
	finishAttemptWithReply(t, env, dfP1, "prov_p_1", "all 3 spawned", protocol.AttemptSucceeded)

	// Finish Worker 1 -> parent MUST NOT wake yet!
	finishAttemptWithReply(t, env, workerDFs[0], "prov_w1", "RESULT_SHARD_1", protocol.AttemptSucceeded)
	col.assertNoTask(t, parent.Task.TaskID, 350*time.Millisecond)

	// Finish Worker 2 -> parent STILL MUST NOT wake yet!
	finishAttemptWithReply(t, env, workerDFs[1], "prov_w2", "RESULT_SHARD_2", protocol.AttemptSucceeded)
	col.assertNoTask(t, parent.Task.TaskID, 350*time.Millisecond)

	// Finish Worker 3 -> parent MUST wake STRICTLY ONCE with ALL 3 results merged!
	finishAttemptWithReply(t, env, workerDFs[2], "prov_w3", "RESULT_SHARD_3", protocol.AttemptSucceeded)
	dfP2 := col.waitTask(t, parent.Task.TaskID, 5*time.Second)
	for i, want := range []string{workerIDs[0], workerIDs[1], workerIDs[2], "bus_read"} {
		if !strings.Contains(dfP2.Prompt, want) {
			t.Fatalf("expected merged barrier reference prompt to contain %q (idx=%d), got:\n%s", want, i, dfP2.Prompt)
		}
	}
	for _, forbidden := range []string{"RESULT_SHARD_1", "RESULT_SHARD_2", "RESULT_SHARD_3"} {
		if strings.Contains(dfP2.Prompt, forbidden) {
			t.Fatalf("Wave 3C-2 forbids auto-injecting child summary %q into wakeup prompt, got:\n%s", forbidden, dfP2.Prompt)
		}
	}
	finishAttemptWithReply(t, env, dfP2, "prov_p_1", "merged all 3", protocol.AttemptSucceeded)
	col.assertNoTask(t, parent.Task.TaskID, 350*time.Millisecond)

	// 2. Short-circuit on failure: 3 workers in explicit barrier group "grp-fail";
	//    F1 succeeds (held), F2 fails while F3 is STILL running -> Parent wakes IMMEDIATELY!
	failDFs := make([]protocol.AttemptDispatchFrame, 3)
	failIDs := make([]string, 3)
	for i := 0; i < 3; i++ {
		code, raw = env.doAPI(t, http.MethodPost, "/api/tasks/"+parent.Task.TaskID+"/children", protocol.CreateChildTaskRequest{
			Title:        fmt.Sprintf("FailGroup %d", i+1),
			Goal:         fmt.Sprintf("Task %d", i+1),
			SettlePolicy: "barrier",
			BarrierGroup: "grp-fail",
		}, nil)
		if code != http.StatusCreated {
			t.Fatalf("create fail group child %d = %d: %s", i+1, code, string(raw))
		}
		var r protocol.CreateTaskResponse
		_ = json.Unmarshal(raw, &r)
		failIDs[i] = r.Task.TaskID
		failDFs[i] = col.waitTask(t, r.Task.TaskID, 5*time.Second)
	}

	finishAttemptWithReply(t, env, failDFs[0], "prov_f1", "F1_OK", protocol.AttemptSucceeded)
	col.assertNoTask(t, parent.Task.TaskID, 350*time.Millisecond)

	// F2 fails while F3 is still running -> short-circuits immediately!
	finishAttemptWithReply(t, env, failDFs[1], "prov_f2", "F2_BOOM", protocol.AttemptFailed)
	dfP3 := col.waitTask(t, parent.Task.TaskID, 5*time.Second)
	for _, want := range []string{failIDs[0], failIDs[1], "短路", "bus_read"} {
		if !strings.Contains(dfP3.Prompt, want) {
			t.Fatalf("expected short-circuit barrier reference prompt to contain %q, got:\n%s", want, dfP3.Prompt)
		}
	}
	for _, forbidden := range []string{"F1_OK", "F2_BOOM"} {
		if strings.Contains(dfP3.Prompt, forbidden) {
			t.Fatalf("Wave 3C-2 forbids auto-injecting child summary %q into wakeup prompt, got:\n%s", forbidden, dfP3.Prompt)
		}
	}
	finishAttemptWithReply(t, env, dfP3, "prov_p_1", "handled short-circuit", protocol.AttemptSucceeded)
	finishAttemptWithReply(t, env, failDFs[2], "prov_f3", "F3_LATE_OK", protocol.AttemptSucceeded)
}
