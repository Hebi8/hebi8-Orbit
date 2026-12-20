package hub_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

func TestExplicitMachineSwitchWhileRunning(t *testing.T) {
	_, ts, _, dir := newOnboardingTestServer(t, true)
	ctx := context.Background()
	st, err := store.Open(ctx, dir+"/orbit.sqlite")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	hdr := map[string]string{"X-Orbit-Dev-Token": "test-dev-token-secret", "X-Orbit-Request": "1"}
	a, at := pairTestRunner(t, ts, hdr, "desk-a")
	b, bt := pairTestRunner(t, ts, hdr, "desk-b")
	url := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws/runner"
	ca, da := dialTestRunnerWSCaptureDispatches(t, ctx, url, a, "run_a", at)
	defer ca.CloseNow()
	cb, db := dialTestRunnerWSCaptureDispatches(t, ctx, url, b, "run_b", bt)
	defer cb.CloseNow()
	proj, _, err := st.CreateDynamicProject(ctx, "webtask_demo", protocol.ProjectConfig{DisplayName: "Demo", RepoIdentity: "github.com/example/demo", DefaultBranch: "master", DefaultCapability: "macos-env", DefaultAdapter: protocol.AdapterAgy, Anchors: map[string]protocol.ProjectAnchorConfig{"macos-env": {Machine: a, RepoPath: t.TempDir()}}}, dir+"/git/demo.git", "test")
	if err != nil {
		t.Fatal(err)
	}
	part := proj.Parts[0]
	_, loc, _, err := st.CreateProjectLocation(ctx, proj.ProjectID, part.PartID, protocol.CreateProjectLocationRequest{MachineID: b, AbsPath: t.TempDir(), Isolation: protocol.IsolationInPlace}, &protocol.LocationRuntimeState{Exists: true, IsGit: true}, "", "test")
	if err != nil {
		t.Fatal(err)
	}
	wt := false
	r := doOnbJSONReq(t, ts, http.MethodPost, "/api/projects/"+proj.ProjectID+"/tasks", protocol.CreateTaskRequest{Goal: "<spine_context>fixture</spine_context>\n\nTask alpha", MachineID: a, PartID: part.PartID, LocationID: part.Locations[0].LocationID, UseWorktree: &wt}, hdr)
	var created protocol.CreateTaskResponse
	if err := json.NewDecoder(r.Body).Decode(&created); err != nil {
		t.Fatal(err)
	}
	r.Body.Close()
	if r.StatusCode != 201 {
		t.Fatalf("create=%d", r.StatusCode)
	}
	select {
	case msg := <-da:
		if !strings.Contains(msg.Prompt, "Task alpha") || !strings.Contains(msg.Prompt, "<spine_context>fixture") {
			t.Fatal("missing initial prompt")
		}
	case <-time.After(4 * time.Second):
		t.Fatal("no A dispatch")
	}
	t.Logf("first dispatch machine=%s task capability=%q", a, created.Task.RequiredCapability)
	follow := func() (int, string) {
		r := doOnbJSONReq(t, ts, http.MethodPost, "/api/tasks/"+created.Task.TaskID+"/followup", protocol.FollowupTaskRequest{Mode: protocol.FollowupModeQueue, MachineID: b, Message: "next step"}, hdr)
		var o struct{ Code, Message string }
		_ = json.NewDecoder(r.Body).Decode(&o)
		r.Body.Close()
		return r.StatusCode, o.Code + " " + o.Message
	}
	code, msg := follow()
	t.Logf("explicit machine B, no capability override: %d %s", code, msg)
	if code != 202 {
		t.FailNow()
	}
	select {
	case <-db:
		t.Fatal("unexpected simultaneous B dispatch")
	default:
	}
	old, err := st.GetAttemptRecord(ctx, created.Attempt.AttemptID)
	if err != nil || old.MachineID != a {
		t.Fatal("A changed")
	}
	if _, err := st.WriteDB().ExecContext(ctx, "UPDATE attempts SET state='succeeded', finished_at=1700000000000 WHERE attempt_id=?", created.Attempt.AttemptID); err != nil {
		t.Fatal(err)
	}
	if _, err := st.WriteDB().ExecContext(ctx, "UPDATE tasks SET active_attempt_id=NULL,state='in_review' WHERE task_id=?", created.Task.TaskID); err != nil {
		t.Fatal(err)
	}
	_, second, _, err := st.ConsumeNextPendingInput(ctx, store.ConsumeNextPendingInputParams{TaskID: created.Task.TaskID, MachineID: a, Adapter: protocol.AdapterAgy})
	if err != nil || second == nil || second.MachineID != b || second.LocationID != loc.LocationID {
		t.Fatalf("wrong continuation: %+v %v", second, err)
	}
	t.Log("A retains active attempt; B gets the next attempt and correct location")
}
