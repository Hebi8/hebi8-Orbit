package runner

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/gitops"
	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

func TestPrepareWorktreeStrictValidation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tmp := t.TempDir()
	repoA := filepath.Join(tmp, "repoA")
	repoB := filepath.Join(tmp, "repoB")
	_ = os.MkdirAll(repoA, 0o755)
	_ = os.MkdirAll(repoB, 0o755)

	gitEnv := append(os.Environ(),
		"GIT_AUTHOR_NAME=Tester", "GIT_AUTHOR_EMAIL=tester@example.com",
		"GIT_COMMITTER_NAME=Tester", "GIT_COMMITTER_EMAIL=tester@example.com",
	)
	runG := func(dir string, args ...string) string {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = gitEnv
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v in %s: %v\n%s", args, dir, err, string(out))
		}
		return strings.TrimSpace(string(out))
	}

	runG(repoA, "init", "-b", "main")
	_ = os.WriteFile(filepath.Join(repoA, "a.txt"), []byte("a1\n"), 0o644)
	runG(repoA, "add", ".")
	runG(repoA, "commit", "-m", "a1")
	shaA1 := runG(repoA, "rev-parse", "HEAD")
	_ = os.WriteFile(filepath.Join(repoA, "a.txt"), []byte("a2\n"), 0o644)
	runG(repoA, "add", ".")
	runG(repoA, "commit", "-m", "a2")
	shaA2 := runG(repoA, "rev-parse", "HEAD")

	runG(repoB, "init", "-b", "main")
	_ = os.WriteFile(filepath.Join(repoB, "b.txt"), []byte("b1\n"), 0o644)
	runG(repoB, "add", ".")
	runG(repoB, "commit", "-m", "b1")

	// 1. Existing non-git directory -> MUST fail and keep file untouched
	nonGit := filepath.Join(tmp, "nongit")
	_ = os.MkdirAll(nonGit, 0o755)
	_ = os.WriteFile(filepath.Join(nonGit, "keep.txt"), []byte("do-not-touch"), 0o644)
	if _, _, err := PrepareWorktree(ctx, protocol.AttemptDispatchFrame{
		ProjectID: "demo-app", TaskID: "t1", AttemptID: "a1", RepoPath: repoA, WorktreePath: nonGit, BaseSHA: shaA2,
	}, tmp); err == nil {
		t.Fatal("expected error for existing non-git directory")
	}
	if b, _ := os.ReadFile(filepath.Join(nonGit, "keep.txt")); string(b) != "do-not-touch" {
		t.Fatal("PrepareWorktree modified foreign directory!")
	}

	// 2. Existing directory belonging to repoB (different git-common-dir) -> MUST fail
	if _, _, err := PrepareWorktree(ctx, protocol.AttemptDispatchFrame{
		ProjectID: "demo-app", TaskID: "t1", AttemptID: "a2", RepoPath: repoA, WorktreePath: repoB, BaseSHA: shaA2,
	}, tmp); err == nil {
		t.Fatal("expected error for mismatched repo worktree")
	}

	// 3. Valid worktree at shaA1 reused when dispatch asks for shaA2 -> MUST fail with SHA mismatch
	wtA := filepath.Join(tmp, "wtA")
	if _, _, err := PrepareWorktree(ctx, protocol.AttemptDispatchFrame{
		ProjectID: "demo-app", TaskID: "t1", AttemptID: "a3", RepoPath: repoA, WorktreePath: wtA, BaseSHA: shaA1,
	}, tmp); err != nil {
		t.Fatalf("fresh worktree add failed: %v", err)
	}
	if _, _, err := PrepareWorktree(ctx, protocol.AttemptDispatchFrame{
		ProjectID: "demo-app", TaskID: "t1", AttemptID: "a4", RepoPath: repoA, WorktreePath: wtA, BaseSHA: shaA2,
	}, tmp); err == nil || !strings.Contains(err.Error(), "ERR_WORKTREE_SHA_MISMATCH") {
		t.Fatalf("expected ERR_WORKTREE_SHA_MISMATCH, got %v", err)
	}

	// 4. Dirty existing worktree for a fresh attempt (not sameSessionReuse) -> MUST fail with ERR_WORKTREE_DIRTY
	_ = os.WriteFile(filepath.Join(wtA, "a.txt"), []byte("dirty\n"), 0o644)
	if _, _, err := PrepareWorktree(ctx, protocol.AttemptDispatchFrame{
		ProjectID: "demo-app", TaskID: "t1", AttemptID: "a5", RepoPath: repoA, WorktreePath: wtA, BaseSHA: shaA1,
	}, tmp); err == nil || !strings.Contains(err.Error(), "ERR_WORKTREE_DIRTY") {
		t.Fatalf("expected ERR_WORKTREE_DIRTY, got %v", err)
	}
}

func TestWorktreeFrozenCheckpointWithIgnoredTrackedFile(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	repo, _, _ := initTestGitRepoAndMirror(t)
	git := func(args ...string) string {
		t.Helper()
		out, err := runGitCmdTrim(ctx, repo, append([]string{"-c", "user.name=Orbit Test", "-c", "user.email=user@example.com"}, args...)...)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	write := func(name, text string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(repo, name), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(".gitignore", "README.md\n")
	git("add", ".gitignore")
	git("commit", "-m", "Ignore a tracked file")
	write("README.md", "frozen\n")
	pkg, err := gitops.PackageCheckpoint(ctx, gitops.PackageOptions{RepoDir: repo, DeliveryID: "dlv_snapshot"})
	if err != nil {
		t.Fatal(err)
	}
	if pkg.HeadSHA == git("rev-parse", "HEAD") {
		t.Fatal("expected a synthetic checkpoint")
	}
	frame := protocol.AttemptDispatchFrame{
		TaskID: "tsk_snapshot", ProjectID: "demo-app", RepoPath: repo,
		WorktreePath: repo, ExpectedSessionCWD: repo, ProviderSessionID: "sid",
		InputDelivery: &protocol.InputDeliveryRef{HeadSHA: pkg.HeadSHA},
	}
	root := t.TempDir()
	index := git("write-tree")
	for _, id := range []string{"att_one", "att_two"} {
		frame.AttemptID = id
		got, base, err := PrepareWorktree(ctx, frame, root)
		if err != nil || got != repo || base != pkg.HeadSHA {
			t.Fatalf("matching tree: path=%s base=%s err=%v", got, base, err)
		}
		if changed, err := worktreeHasChanges(ctx, repo, base, worktreeSnapshot{}); err != nil || changed {
			t.Fatalf("empty snapshot: changed=%v err=%v", changed, err)
		}
	}
	if git("write-tree") != index {
		t.Fatal("real index changed")
	}

	write("README.md", "external edit\n")
	got, _, err := PrepareWorktree(ctx, frame, root)
	if err != nil || got == repo {
		t.Fatalf("pinned drift: path=%s err=%v", got, err)
	}
	for dir, want := range map[string]string{repo: "external edit\n", got: "frozen\n"} {
		if data, err := os.ReadFile(filepath.Join(dir, "README.md")); err != nil || string(data) != want {
			t.Fatalf("file in %s: %q, %v", dir, data, err)
		}
	}
}

func TestWorktreeFrozenReviewSwitchesDivergentCheckpoints(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	repo, _, base := initTestGitRepoAndMirror(t)
	git := func(args ...string) string {
		t.Helper()
		out, err := runGitCmdTrim(ctx, repo, append([]string{"-c", "user.name=Orbit", "-c", "user.email=user@example.com"}, args...)...)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	// D1 and C are siblings. D2 descends from C and deliberately has the
	// same tree as D1, so a tree-only comparison would reuse the wrong HEAD.
	commit := func(parent, name string) string { return git("commit-tree", "HEAD^{tree}", "-p", parent, "-m", name) }
	d1, c := commit(base, "D1"), commit(base, "C")
	d2 := commit(c, "D2")
	wt := filepath.Join(t.TempDir(), "review")
	git("worktree", "add", "--detach", wt, d1)
	frame := protocol.AttemptDispatchFrame{
		TaskID: "tsk_review", AttemptID: "att_review", ProjectID: "demo-app", RepoPath: repo,
		WorktreePath: wt, ExpectedSessionCWD: wt, ProviderSessionID: "sid",
		InputDelivery: &protocol.InputDeliveryRef{HeadSHA: d2, ReviewBaseSHA: c},
	}
	got, sha, err := PrepareWorktree(ctx, frame, t.TempDir())
	if err != nil || got == wt || sha != d2 || git("-C", got, "rev-parse", "HEAD") != d2 || git("-C", wt, "rev-parse", "HEAD") != d1 {
		t.Fatalf("divergent review: path=%s sha=%s err=%v", got, sha, err)
	}
	frame.InputDelivery = &protocol.InputDeliveryRef{HeadSHA: c, AllowWorktreeDrift: true}
	got, sha, err = PrepareWorktree(ctx, frame, t.TempDir())
	if err != nil || got != wt || sha != d1 {
		t.Fatalf("unpinned local rewrite: path=%s sha=%s want=%s err=%v", got, sha, d1, err)
	}
	// Editing a file after accepting the rewritten HEAD produces a valid checkpoint diff against effective baseSHA.
	if err := os.WriteFile(filepath.Join(wt, "drift.txt"), []byte("user edit\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if pkg, err := gitops.PackageCheckpoint(ctx, gitops.PackageOptions{RepoDir: wt, DeliveryID: "dlv_drift", ReviewBaseSHA: sha}); err != nil || pkg.HeadSHA == "" {
		t.Fatalf("PackageCheckpoint after drift failed: %+v err=%v", pkg, err)
	}
	frame.InputDelivery.ReviewBaseSHA = base
	if got, sha, err := PrepareWorktree(ctx, frame, t.TempDir()); err != nil || got != wt || sha != c {
		t.Fatalf("verified baseline preserves checkpoint sha: %s sha=%s want=%s %v", got, sha, c, err)
	}
}

func TestWorktreeSnapshotUnbornAndCorruptHEAD(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dir := t.TempDir()
	if _, err := runGitCmd(ctx, dir, "init", "-b", "main"); err != nil {
		t.Fatal(err)
	}
	if state, err := snapshotWorktree(ctx, dir); err != nil || state.head != "" || state.tree == "" {
		t.Fatalf("unborn: %+v, %v", state, err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".git", "refs", "heads", "main"), []byte(strings.Repeat("1", 40)+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := worktreeTreeHash(ctx, dir); err == nil {
		t.Fatal("accepted corrupt branch")
	}
}

func TestWorktreeAutoDeliverIgnoresWritesWhileWaitingForSlot(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	repo, mirror, base := initTestGitRepoAndMirror(t)
	drv := &stubAdapterDriver{}
	r, err := New(ctx, Config{MachineID: "hub-node", DataDir: t.TempDir(), SocketPath: "none", Driver: drv, MaxLiveWorkers: 1})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer r.Close(context.Background())
	// Hold the worker reservation until preparation has reached waiting_resource.
	r.mu.Lock()
	r.reservedWorkers++
	r.mu.Unlock()
	const id = "att_wait"
	r.HandleDispatch(protocol.AttemptDispatchFrame{
		AttemptID: id, TaskID: "tsk_wait", ProjectID: "demo-app", LeaseToken: "lease_wait", Adapter: protocol.AdapterAgy,
		WBSessionID: "ses_wait", RepoPath: repo, MirrorBarePath: mirror, BaseSHA: base,
		WorktreePath: repo, ExpectedSessionCWD: repo, ReuseWorktree: true, Prompt: "read",
	})
	for {
		_, items, err := r.outbox.ReadUnacked(ctx, id, 0, 20)
		if err != nil {
			t.Fatal(err)
		}
		if len(items) > 0 && items[len(items)-1].Payload["state"] == string(protocol.AttemptWaitingResource) {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("never waited for worker")
		case <-time.After(10 * time.Millisecond):
		}
	}
	if err := os.WriteFile(filepath.Join(repo, "external.txt"), []byte("outside turn"), 0o644); err != nil {
		t.Fatal(err)
	}
	r.mu.Lock()
	r.reservedWorkers--
	r.mu.Unlock()
	if err := r.WaitAttemptDone(ctx, id); err != nil {
		t.Fatal(err)
	}
	_, items, err := r.outbox.ReadUnacked(ctx, id, 0, 50)
	if err != nil || len(items) == 0 || items[len(items)-1].Payload["state"] != string(protocol.AttemptSucceeded) {
		t.Fatalf("turn: %v %v", items, err)
	}
	for _, it := range items {
		if it.FrameType == protocol.OutboxFrameDeliveryPublished {
			t.Fatal("published external work")
		}
	}
}
