package runner_test

import (
	"context"
	"encoding/json"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	acp "github.com/coder/acp-go-sdk"

	"github.com/Hebi8/hebi8-Orbit/internal/gitops"
	"github.com/Hebi8/hebi8-Orbit/internal/hub"
	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/runner"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

func deliveryGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", append([]string{"-C", dir, "-c", "user.name=Orbit Test", "-c", "user.email=user@example.com"}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func TestWarmSealAfterLocalCommitAndDelivery(t *testing.T) {
	t.Setenv("ORBIT_H8S_MODE", "off")
	env := newTestEnv(t)
	ctx := t.Context()
	cli := filepath.Join(env.tmpDir, "h8o")
	build := exec.CommandContext(ctx, "go", "build", "-o", cli, "../../cmd/h8o")
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build h8o: %v\n%s", err, out)
	}
	var gets, puts atomic.Int32
	countingHub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if strings.HasSuffix(req.URL.Path, "/bundle") {
			switch req.Method {
			case http.MethodGet:
				gets.Add(1)
			case http.MethodPut:
				puts.Add(1)
			}
		}
		env.srv.Handler().ServeHTTP(w, req)
	}))
	t.Cleanup(countingHub.Close)

	drv := NewFakeAcpDriver()
	started := make(chan string, 1)
	published := make(chan struct{})
	drv.OnPrompt = func(ctx context.Context, d *FakeAcpDriver, sid acp.SessionId, prompt string) (acp.PromptResponse, error) {
		if strings.Contains(prompt, "Internal Session Rollover Seal") {
			err := d.EmitUpdate(ctx, sid, acp.UpdateAgentMessageText(`{"goalAndPlan":"Review the checkpoint","oneLiner":"Published"}`))
			return acp.PromptResponse{StopReason: acp.StopReasonEndTurn}, err
		}
		d.mu.Lock()
		cwd := d.sessionCWD[sid]
		d.mu.Unlock()
		started <- cwd
		select {
		case <-published:
		case <-ctx.Done():
			return acp.PromptResponse{}, ctx.Err()
		}
		return acp.PromptResponse{StopReason: acp.StopReasonEndTurn}, nil
	}
	r := env.startRunner("mac-node", "", "", drv, func(c *runner.Config) { c.HubHTTPURL = countingHub.URL })
	resp, body := env.apiReq(http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Goal: "Publish a checkpoint", RequiredCapability: "macos-env",
	}, nil)
	var task protocol.CreateTaskResponse
	if resp.StatusCode != http.StatusCreated || json.Unmarshal(body, &task) != nil {
		t.Fatalf("create task (%d): %s", resp.StatusCode, body)
	}
	var wt string
	select {
	case wt = <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("initial prompt did not start")
	}
	if err := os.WriteFile(filepath.Join(wt, "app.go"), []byte("package main\n// checkpoint\nfunc main() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	deliveryGit(t, wt, "commit", "-am", "Implement checkpoint")
	head := deliveryGit(t, wt, "rev-parse", "HEAD")
	cmd := exec.CommandContext(ctx, cli, "deliver", "--attempt", task.Attempt.AttemptID, "--task", task.Task.TaskID, "--summary", "Publish checkpoint", "--json")
	cmd.Dir = wt
	cmd.Env = append(os.Environ(), "ORBIT_RUNNER_SOCK="+r.SocketPath())
	out, err := cmd.CombinedOutput()
	close(published)
	var dlv runner.LocalDeliverResponse
	if err != nil || json.Unmarshal(out, &dlv) != nil || dlv.HeadSHA != head || dlv.BaseSHA == head {
		t.Fatalf("local commit was not published: %s, %v", out, err)
	}
	eventually(t, 5*time.Second, func() bool {
		rec, err := env.st.GetTask(ctx, task.Task.TaskID)
		return err == nil && rec.ActiveAttemptID == "" && rec.LatestDeliveryID == dlv.DeliveryID
	}, "checkpoint did not settle")

	resp, body = env.apiReq(http.MethodPost, "/api/tasks/"+task.Task.TaskID+"/followup", protocol.FollowupTaskRequest{Message: "/rollover"}, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("rollover (%d): %s", resp.StatusCode, body)
	}
	eventually(t, 5*time.Second, func() bool {
		st, err := env.st.GetTaskRolloverState(ctx, task.Task.TaskID)
		return err == nil && st.PendingSwitch != nil
	}, "seal did not settle")
	st, _ := env.st.GetTaskRolloverState(ctx, task.Task.TaskID)
	var sealID string
	if err := env.st.ReadDB().QueryRowContext(ctx, "SELECT attempt_id FROM attempts WHERE task_id = ? AND trigger_kind = 'rollover_seal'", task.Task.TaskID).Scan(&sealID); err != nil {
		t.Fatal(err)
	}
	initial, err := env.st.GetAttemptRecord(ctx, task.Attempt.AttemptID)
	if err != nil {
		t.Fatal(err)
	}
	seal, err := env.st.GetAttemptRecord(ctx, sealID)
	if err != nil || seal.State != protocol.AttemptSucceeded || seal.InputDeliveryID != dlv.DeliveryID ||
		seal.WorktreePath != wt || seal.WBSessionID != initial.WBSessionID || st.PendingSwitch.SealMode != "warm" {
		t.Fatalf("seal mode=%s state=%s input=%q error=%s %v", st.PendingSwitch.SealMode, seal.State, seal.InputDeliveryID, seal.ErrorDetail, err)
	}
	if puts.Load() != 1 || gets.Load() != 0 {
		t.Fatalf("same-machine bundle requests: PUT=%d GET=%d, want 1 and 0", puts.Load(), gets.Load())
	}
}

func TestWorktreeContinuationAfterUnpublishedCommit(t *testing.T) {
	env := newTestEnv(t)
	frame := protocol.AttemptDispatchFrame{ProjectID: "demo-app", TaskID: "tsk_local", AttemptID: "att_initial", RepoPath: env.repoDir}
	wt, base, err := runner.PrepareWorktree(t.Context(), frame, env.dataDir)
	if err != nil {
		t.Fatal(err)
	}
	deliveryGit(t, wt, "commit", "--allow-empty", "-m", "Unpublished work")
	head := deliveryGit(t, wt, "rev-parse", "HEAD")
	frame.AttemptID, frame.WorktreePath, frame.ExpectedSessionCWD, frame.BaseSHA = "att_next", wt, wt, base
	if _, _, err := runner.PrepareWorktree(t.Context(), frame, env.dataDir); err == nil || !strings.Contains(err.Error(), "ERR_WORKTREE_SHA_MISMATCH") {
		t.Fatalf("fresh attempt accepted unpublished work: %v", err)
	}
	for _, sid := range []string{"prov_live", ""} {
		frame.ProviderSessionID, frame.ReuseWorktree = sid, sid == ""
		got, gotBase, err := runner.PrepareWorktree(t.Context(), frame, env.dataDir)
		if err != nil || got != wt || gotBase != base || deliveryGit(t, wt, "rev-parse", "HEAD") != head {
			t.Fatalf("continuation with provider=%q: path=%s base=%s err=%v", sid, got, gotBase, err)
		}
	}
}

func TestInputDeliveryIncrementalDownloadAndLocalReuse(t *testing.T) {
	env := newTestEnv(t)
	ctx := t.Context()
	repo := env.repoDir
	initial := deliveryGit(t, repo, "rev-parse", "HEAD")
	// The large, incompressible file belongs to the shared history only.
	history := make([]byte, 256<<10)
	_, _ = rand.NewChaCha8([32]byte{}).Read(history)
	if err := os.WriteFile(filepath.Join(repo, "history.bin"), history, 0o644); err != nil {
		t.Fatal(err)
	}
	deliveryGit(t, repo, "add", "history.bin")
	deliveryGit(t, repo, "commit", "-m", "Shared history")
	base := deliveryGit(t, repo, "rev-parse", "HEAD")
	publisher := filepath.Join(env.tmpDir, "publisher")
	deliveryGit(t, repo, "clone", "--no-local", repo, publisher)
	deliveryGit(t, publisher, "rm", "history.bin")
	deliveryGit(t, publisher, "commit", "-m", "Remove historical file")
	head := deliveryGit(t, publisher, "rev-parse", "HEAD")
	deliveryGit(t, repo, "commit", "--allow-empty", "-m", "Divergent local branch")
	localHead := deliveryGit(t, repo, "rev-parse", "HEAD")
	proj, err := env.st.GetProject(ctx, "demo-app")
	if err != nil {
		t.Fatal(err)
	}
	if err := gitops.PushDeliveryRef(ctx, publisher, proj.MirrorBarePath, "dlv_target", head); err != nil {
		t.Fatal(err)
	}
	if err := gitops.PushDeliveryRef(ctx, repo, proj.MirrorBarePath, "dlv_other", localHead); err != nil {
		t.Fatal(err)
	}

	const endpoint = "/api/runner/projects/demo-app/deliveries/dlv_target/bundle"
	headers := map[string]string{"X-Orbit-Machine-Id": "mac-node", "Authorization": "Bearer " + env.remoteTok}
	fullSize := 0
	for _, query := range []string{
		"", "?have=" + head, "?have=" + localHead + "&have=--all&have=" + strings.Repeat("f", 40),
		"?have=" + strings.Repeat(head+"&have=", 16) + base,
	} {
		resp, body := env.apiReq(http.MethodGet, endpoint+query, nil, headers)
		if resp.StatusCode != http.StatusOK || len(body) < len(history) {
			t.Fatalf("expected full bundle for %q: status=%d bytes=%d", query, resp.StatusCode, len(body))
		}
		fullSize = len(body)
	}

	type transfer struct {
		have []string
		size int
	}
	transfers := make(chan transfer, 4)
	h := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		rec := httptest.NewRecorder()
		env.srv.Handler().ServeHTTP(rec, req)
		transfers <- transfer{req.URL.Query()["have"], rec.Body.Len()}
		w.WriteHeader(rec.Code)
		_, _ = w.Write(rec.Body.Bytes())
	}))
	t.Cleanup(h.Close)
	r, err := runner.New(ctx, runner.Config{
		MachineID: "mac-node", DataDir: env.dataDir, SocketPath: "none", Driver: NewFakeAcpDriver(),
		HubHTTPURL: h.URL, BearerToken: env.remoteTok,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close(context.Background()) })
	if err := r.Start(ctx); err != nil {
		t.Fatal(err)
	}
	frame := protocol.AttemptDispatchFrame{
		TaskID: "tsk_review", AttemptID: "att_review", ProjectID: proj.ProjectID, LeaseToken: "lease_review",
		Adapter: protocol.AdapterAgy, WBSessionID: "ses_review", Prompt: "Review delivery",
		RepoPath: repo, BaseSHA: initial, DefaultBranch: proj.DefaultBranch, MirrorBarePath: "orbit-hub://demo-app",
		InputDelivery: &protocol.InputDeliveryRef{
			DeliveryID: "dlv_target", GitRef: "refs/orbit/deliveries/dlv_target", HeadSHA: head, ReviewBaseSHA: base,
		},
	}
	dispatch := func() string {
		t.Helper()
		r.HandleDispatch(frame)
		wait, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		if err := r.WaitAttemptDone(wait, frame.AttemptID); err != nil {
			t.Fatal(err)
		}
		_, _, cwd, _ := r.SessionStateSnapshot(frame.WBSessionID)
		if cwd == "" || deliveryGit(t, cwd, "rev-parse", "HEAD") != head {
			_, items, _ := r.Outbox().ReadUnacked(ctx, frame.AttemptID, 0, 10)
			t.Fatalf("expected checkout at delivery HEAD: %v", items)
		}
		return cwd
	}
	wt := dispatch()
	if len(transfers) != 1 {
		t.Fatalf("expected one bundle download, got %d", len(transfers))
	}
	got := <-transfers
	t.Logf("full=%d bytes, incremental=%d bytes", fullSize, got.size)
	if len(got.have) != 3 || !slices.Contains(got.have, localHead) || !slices.Contains(got.have, base) ||
		!slices.Contains(got.have, initial) || got.size >= fullSize/10 {
		t.Fatalf("unexpected incremental transfer: %+v", got)
	}
	if ref := deliveryGit(t, repo, "rev-parse", "refs/orbit/remote/dlv_target"); ref != head {
		t.Fatalf("fetched ref=%s, want %s", ref, head)
	}

	frame.AttemptID, frame.WBSessionID = "att_cached", "ses_cached"
	frame.RepoPath, frame.WorktreePath, frame.ExpectedSessionCWD, frame.ReuseWorktree = "", wt, wt, true
	if dispatch() != wt || len(transfers) != 0 {
		t.Fatal("cached worktree should be reused without any bundle request")
	}
}

func TestRolloverRecoveryAfterTwoWorktreePreparationFailures(t *testing.T) {
	t.Setenv("ORBIT_H8S_MODE", "off")
	env := newTestEnv(t)
	ctx := t.Context()
	drv := NewFakeAcpDriver()
	drv.OnPrompt = func(ctx context.Context, d *FakeAcpDriver, sid acp.SessionId, prompt string) (acp.PromptResponse, error) {
		reply := "Initial investigation complete"
		if strings.Contains(prompt, "Internal Session Rollover Seal") {
			reply = `{"goalAndPlan":"Finish the parser","openAndNext":"Check the final token","oneLiner":"Parser sealed"}`
		}
		return acp.PromptResponse{StopReason: acp.StopReasonEndTurn}, d.EmitUpdate(ctx, sid, acp.UpdateAgentMessageText(reply))
	}
	env.startRunner("hub-node", "", "", drv, nil)
	resp, body := env.apiReq(http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{
		Goal: "Investigate the parser", Adapter: protocol.AdapterAgy,
	}, nil)
	var task protocol.CreateTaskResponse
	if resp.StatusCode != http.StatusCreated || json.Unmarshal(body, &task) != nil {
		t.Fatalf("create task (%d): %s", resp.StatusCode, body)
	}
	taskID := task.Task.TaskID
	waitTurn := func(n int) store.AttemptRecord {
		t.Helper()
		var a store.AttemptRecord
		eventually(t, 5*time.Second, func() bool {
			var id string
			if env.st.ReadDB().QueryRowContext(ctx, "SELECT attempt_id FROM attempts WHERE task_id = ? AND attempt_no = ?", taskID, n).Scan(&id) != nil {
				return false
			}
			var err error
			a, err = env.st.GetAttemptRecord(ctx, id)
			return err == nil && !protocol.IsActiveAttemptState(a.State)
		}, "turn did not settle")
		return a
	}
	follow := func(message string, mode protocol.FollowupMode) {
		t.Helper()
		resp, body := env.apiReq(http.MethodPost, "/api/tasks/"+taskID+"/followup", protocol.FollowupTaskRequest{
			Message: message, Mode: mode,
		}, nil)
		if resp.StatusCode/100 != 2 {
			t.Fatalf("followup (%d): %s", resp.StatusCode, body)
		}
	}
	lastPrompt := func() string {
		drv.mu.Lock()
		defer drv.mu.Unlock()
		_, prompt, _ := strings.Cut(drv.promptCalls[len(drv.promptCalls)-1], ":")
		return prompt
	}

	first := waitTurn(1)
	wt := first.WorktreePath
	if first.State != protocol.AttemptSucceeded || first.OutputDeliveryID != "" || wt == "" {
		t.Fatalf("expected a read-only first turn: %s %s", first.State, first.ErrorDetail)
	}
	draft := filepath.Join(wt, "draft.txt")
	if err := os.WriteFile(draft, []byte("unfinished edits"), 0o644); err != nil {
		t.Fatal(err)
	}
	follow("/rollover", protocol.FollowupModeQueue)
	eventually(t, 5*time.Second, func() bool {
		st, err := env.st.GetTaskRolloverState(ctx, taskID)
		return err == nil && st.PendingSwitch != nil && st.PendingSwitch.SealMode == "warm"
	}, "warm seal did not finish")

	// Temporarily disconnect this linked worktree. Both the lazy renew and
	// held followup fail in preparing, before the driver can bind a session.
	link := filepath.Join(wt, ".git")
	if err := os.Rename(link, link+".offline"); err != nil {
		t.Fatal(err)
	}
	follow("Continue the investigation", protocol.FollowupModeQueue)
	renew, failed := waitTurn(3), waitTurn(4)
	if err := os.Rename(link+".offline", link); err != nil {
		t.Fatal(err)
	}
	for _, a := range []store.AttemptRecord{renew, failed} {
		if a.ErrorCode != "WORKTREE_PREPARE_FAILED" || a.PromptDispatched || a.ProviderSessionID != "" || a.WorktreePath != wt {
			t.Fatalf("turn %d did not fail before ACP: state=%s error=%s", a.AttemptNo, a.State, a.ErrorDetail)
		}
	}
	st, err := env.st.GetTaskRolloverState(ctx, taskID)
	if err != nil || st.PendingSwitch != nil || st.Generation != 1 || failed.SessionLocked || failed.SessionCWD != wt {
		t.Fatalf("unexpected state after failed fallback: generation=%d pending=%v locked=%v cwd=%s err=%v",
			st.Generation, st.PendingSwitch != nil, failed.SessionLocked, failed.SessionCWD, err)
	}

	resp, body = env.apiReq(http.MethodPost, "/api/tasks/"+taskID+"/context/decisions", protocol.RecordContextDecisionRequest{
		RuleID: "parser-api", Scope: protocol.ContextDecisionScope{Artifact: "parser"},
		Change: protocol.DecisionRestrict, Effect: protocol.ContextDecisionEffect{Summary: "Preserve the public API"},
	}, nil)
	var decision protocol.ContextDecision
	if resp.StatusCode != http.StatusCreated || json.Unmarshal(body, &decision) != nil || decision.RecordedSeq == 0 {
		t.Fatalf("record decision (%d): %s", resp.StatusCode, body)
	}
	const request = "Recover my work"
	follow(request, protocol.FollowupModeQueue)
	recovered := waitTurn(5)
	if recovered.State != protocol.AttemptSucceeded || recovered.WorktreePath != wt || recovered.WBSessionID != failed.WBSessionID ||
		recovered.ProviderSessionID == "" || recovered.ProviderSessionID == first.ProviderSessionID {
		t.Fatalf("could not resume in the original worktree: state=%s error=%s", recovered.State, recovered.ErrorDetail)
	}
	if data, err := os.ReadFile(draft); err != nil || string(data) != "unfinished edits" {
		t.Fatalf("dirty file lost: data=%q err=%v", data, err)
	}
	prompt := lastPrompt()
	for _, want := range []string{`<session_rollover_fallback generation="2" view="working_view_v1">`, "Check the final token", "Parser sealed", "Preserve the public API", "</session_rollover_fallback>"} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("recovery missing %q in prompt: %s", want, prompt)
		}
	}
	if !strings.HasSuffix(prompt, request) || hub.EstimateContextUnits(strings.TrimSuffix(prompt, request)) > hub.WorkingViewMaxTotalUnits ||
		strings.Count(prompt, "Preserve the public API") != 1 || recovered.SessionLastSyncedDecisionSeq != decision.RecordedSeq {
		t.Fatalf("recovery budget, decision sync, or prompt mismatch: %s", prompt)
	}
	follow("Run checks", protocol.FollowupModeQueue)
	resumed := waitTurn(6)
	if resumed.ProviderSessionID != recovered.ProviderSessionID || resumed.State != protocol.AttemptSucceeded ||
		strings.Contains(lastPrompt(), "working_view_v1") || strings.Contains(lastPrompt(), "Preserve the public API") {
		t.Fatalf("unexpected repeat opening on resume: %s", lastPrompt())
	}
	follow("Start over", protocol.FollowupModeForkNewSession)
	reset := waitTurn(7)
	if reset.State != protocol.AttemptSucceeded || reset.ProviderSessionID == resumed.ProviderSessionID || reset.WorktreePath == wt ||
		strings.Contains(lastPrompt(), "working_view_v1") || strings.Contains(lastPrompt(), "parser") || strings.Contains(lastPrompt(), "Preserve the public API") {
		t.Fatalf("explicit reset reused pre-reset context: %s", lastPrompt())
	}
}
