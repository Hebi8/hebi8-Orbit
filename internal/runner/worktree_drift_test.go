package runner_test

import (
	"context"
	"encoding/json"
	"errors"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	acp "github.com/coder/acp-go-sdk"

	"github.com/Hebi8/hebi8-Orbit/internal/gitops"
	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/runner"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

func worktreeTurn(t *testing.T, env *testEnv, taskID, capability, message string) store.AttemptRecord {
	t.Helper()
	var att *protocol.AttemptView
	if taskID == "" {
		_, raw := env.apiReq(http.MethodPost, "/api/projects/demo-app/tasks", protocol.CreateTaskRequest{Goal: message}, nil)
		var cr protocol.CreateTaskResponse
		if err := json.Unmarshal(raw, &cr); err != nil || cr.Attempt == nil {
			t.Fatalf("create task: %s", raw)
		}
		att = cr.Attempt
	} else {
		_, raw := env.apiReq(http.MethodPost, "/api/tasks/"+taskID+"/followup", protocol.FollowupTaskRequest{
			Message: message, Mode: protocol.FollowupModeQueue, RequiredCapability: capability,
		}, nil)
		var res protocol.FollowupTaskResponse
		if err := json.Unmarshal(raw, &res); err != nil || res.Attempt == nil {
			t.Fatalf("followup: %s", raw)
		}
		att = res.Attempt
	}
	var rec store.AttemptRecord
	eventually(t, 6*time.Second, func() bool {
		var err error
		rec, err = env.st.GetAttemptRecord(t.Context(), att.AttemptID)
		return err == nil && !protocol.IsActiveAttemptState(rec.State)
	}, "worktree turn did not settle")
	return rec
}

func editOnPrompt(_ context.Context, d *FakeAcpDriver, sid acp.SessionId, prompt string) (acp.PromptResponse, error) {
	d.mu.Lock()
	dir := d.sessionCWD[sid]
	d.mu.Unlock()
	body := stripTrailingTurnPresenceForTest(prompt)
	var err error
	switch {
	case strings.HasSuffix(body, "publish"):
		err = os.WriteFile(filepath.Join(dir, "draft.txt"), []byte("delivered"), 0o644)
	case strings.HasSuffix(body, "fail prompt"):
		err = errors.New("prompt rejected before output")
	}
	return acp.PromptResponse{StopReason: acp.StopReasonEndTurn}, err
}

func TestReadOnlyFollowupKeepsSharedWorktreeAndSession(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	drv := NewFakeAcpDriver()
	drv.OnPrompt = editOnPrompt
	env.startRunner("hub-node", "", "", drv, nil)
	first := worktreeTurn(t, env, "", "", "publish")
	if first.OutputDeliveryID == "" || first.ProviderSessionID == "" {
		t.Fatalf("initial delivery: %s %s", first.State, first.ErrorDetail)
	}
	draft := filepath.Join(first.WorktreePath, "draft.txt")
	if err := os.WriteFile(draft, []byte("external work"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, message := range []string{"read dirty tree", "read local commit"} {
		if message == "read local commit" {
			deliveryGit(t, first.WorktreePath, "add", "draft.txt")
			deliveryGit(t, first.WorktreePath, "commit", "-m", "Local edit")
		}
		got := worktreeTurn(t, env, first.TaskID, "", message)
		if got.State != protocol.AttemptSucceeded || got.WorktreePath != first.WorktreePath ||
			got.ProviderSessionID != first.ProviderSessionID || got.OutputDeliveryID != "" || got.PinnedInputDelivery {
			t.Fatalf("%s: state=%s path=%q sid=%q output=%q error=%s", message, got.State, got.WorktreePath, got.ProviderSessionID, got.OutputDeliveryID, got.ErrorDetail)
		}
	}
}

type failNewSession struct {
	*FakeAcpDriver
	failAt int
	calls  int
}

func (d *failNewSession) NewSession(ctx context.Context, cwd, prompt string) (acp.NewSessionResponse, error) {
	d.mu.Lock()
	d.calls++
	fail := d.calls == d.failAt
	d.mu.Unlock()
	if fail {
		return acp.NewSessionResponse{}, errors.New("cannot start new provider")
	}
	return d.FakeAcpDriver.NewSession(ctx, cwd, prompt)
}

func TestReturningToStaleWorktreeAfterRemoteDelivery(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		failInit bool
	}{{"prompt failure retains prepared directory", false}, {"session failure preserves prior binding", true}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env := newTestEnv(t)
			local, remote := NewFakeAcpDriver(), NewFakeAcpDriver()
			local.OnPrompt, remote.OnPrompt = editOnPrompt, editOnPrompt
			r := env.startRunner("hub-node", "", "", local, func(cfg *runner.Config) {
				if tc.failInit {
					cfg.Driver = &failNewSession{FakeAcpDriver: local, failAt: 2}
				}
			})
			env.startRunner("mac-node", "", "", remote, nil)
			first := worktreeTurn(t, env, "", "", "read")
			if err := os.WriteFile(filepath.Join(first.WorktreePath, "draft.txt"), []byte("external work"), 0o644); err != nil {
				t.Fatal(err)
			}
			published := worktreeTurn(t, env, first.TaskID, "macos-env", "publish")
			if published.MachineID != "mac-node" || published.OutputDeliveryID == "" {
				t.Fatalf("remote delivery: %s %s", published.State, published.ErrorDetail)
			}
			failed := worktreeTurn(t, env, first.TaskID, "primary-dev", "fail prompt")
			if data, err := os.ReadFile(filepath.Join(first.WorktreePath, "draft.txt")); err != nil || string(data) != "external work" {
				t.Fatalf("old worktree changed: %q, %v", data, err)
			}
			if tc.failInit {
				if failed.ErrorCode != "SESSION_PREPARE_FAILED" || failed.WorktreePath != "" ||
					failed.ProviderSessionID != first.ProviderSessionID || failed.SessionCWD != first.WorktreePath {
					t.Fatalf("failed session polluted old binding: %+v", failed)
				}
				state, sid, cwd, _ := r.SessionStateSnapshot(first.WBSessionID)
				if state != protocol.SessionLive || string(sid) != first.ProviderSessionID || cwd != first.WorktreePath || !local.IsSessionLiveInMemory(sid) {
					t.Fatalf("lost old session: %s %s %s", state, sid, cwd)
				}
				next := worktreeTurn(t, env, first.TaskID, "primary-dev", "read")
				if next.State != protocol.AttemptSucceeded || next.WorktreePath == first.WorktreePath || next.ProviderSessionID == first.ProviderSessionID || next.InputDeliveryID != published.OutputDeliveryID {
					t.Fatalf("failed to rebind after retry: %+v", next)
				}
				return
			}
			if failed.ErrorCode != "ACP_PROMPT_FAILED" || failed.PromptDispatched || failed.WorktreePath == first.WorktreePath ||
				failed.InputDeliveryID != published.OutputDeliveryID || failed.ProviderSessionID == first.ProviderSessionID {
				t.Fatalf("remote delivery did not get a fresh checkout: %+v", failed)
			}
			path := filepath.Join(failed.WorktreePath, "draft.txt")
			if data, err := os.ReadFile(path); err != nil || string(data) != "delivered" {
				t.Fatalf("new checkout: %q, %v", data, err)
			}
			if err := os.WriteFile(path, []byte("unfinished"), 0o644); err != nil {
				t.Fatal(err)
			}
			next := worktreeTurn(t, env, first.TaskID, "", "read")
			if next.State != protocol.AttemptSucceeded || next.WorktreePath != failed.WorktreePath ||
				next.ProviderSessionID != failed.ProviderSessionID || next.OutputDeliveryID != "" {
				t.Fatalf("lost prepared directory after prompt failure: %+v", next)
			}
		})
	}
}

func TestWorktreeFirstSessionFailurePreservesCheckoutForRetry(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	drv := NewFakeAcpDriver()
	env.startRunner("hub-node", "", "", drv, func(cfg *runner.Config) {
		cfg.Driver = &failNewSession{FakeAcpDriver: drv, failAt: 1}
	})
	first := worktreeTurn(t, env, "", "", "read")
	if first.ErrorCode != "SESSION_PREPARE_FAILED" || first.ProviderSessionID != "" || first.WorktreePath == "" || first.SessionCWD != first.WorktreePath || first.BaseSHA == "" {
		t.Fatalf("missing prepared checkout: %+v", first)
	}
	if err := os.WriteFile(filepath.Join(first.WorktreePath, "draft.txt"), []byte("external work"), 0o644); err != nil {
		t.Fatal(err)
	}
	next := worktreeTurn(t, env, first.TaskID, "", "read")
	if next.State != protocol.AttemptSucceeded || next.WorktreePath != first.WorktreePath || next.ProviderSessionID == "" || next.OutputDeliveryID != "" {
		t.Fatalf("retry lost prepared checkout: %+v", next)
	}
}

func deliveryGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", append([]string{"-C", dir, "-c", "user.name=Orbit Test", "-c", "user.email=user@example.com"}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func TestWorktreeContinuationAfterUnpublishedCommit(t *testing.T) {
	t.Parallel()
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
	t.Parallel()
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
