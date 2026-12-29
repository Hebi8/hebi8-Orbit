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

func TestRunnerPrepareWorktreeDirtyReuseAndBranchAdvance(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := runGitCmd(ctx, repoDir, "init"); err != nil {
		t.Fatalf("git init: %v", err)
	}
	if _, err := runGitCmd(ctx, repoDir, "config", "user.email", "user@example.com"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGitCmd(ctx, repoDir, "config", "user.name", "Orbit Test"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "app.txt"), []byte("commit-A\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := runGitCmd(ctx, repoDir, "add", "app.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGitCmd(ctx, repoDir, "commit", "-m", "commit A"); err != nil {
		t.Fatal(err)
	}
	shaA, err := runGitCmdTrim(ctx, repoDir, "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}

	wtRoot := filepath.Join(tmp, "worktrees")
	wtDir := filepath.Join(wtRoot, "tsk_dirty", "att_1")
	gotWT, gotBase, err := PrepareWorktree(ctx, protocol.AttemptDispatchFrame{
		AttemptID:    "att_1",
		TaskID:       "tsk_dirty",
		ProjectID:    "demo-app",
		RepoPath:     repoDir,
		WorktreeRoot: wtRoot,
		WorktreePath: wtDir,
		BaseSHA:      shaA,
	}, tmp)
	if err != nil || gotBase != shaA {
		t.Fatalf("initial PrepareWorktree: wt=%s base=%s err=%v", gotWT, gotBase, err)
	}

	// Make the worktree genuinely dirty (modified tracked file + untracked file).
	if err := os.WriteFile(filepath.Join(gotWT, "app.txt"), []byte("commit-A\nuncommitted-edit\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gotWT, "wip.txt"), []byte("work in progress\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. Ordinary fresh attempt without ReuseWorktree MUST still reject with ERR_WORKTREE_DIRTY.
	if _, _, err := PrepareWorktree(ctx, protocol.AttemptDispatchFrame{
		AttemptID:    "att_fresh_reject",
		TaskID:       "tsk_dirty",
		ProjectID:    "demo-app",
		RepoPath:     repoDir,
		WorktreeRoot: wtRoot,
		WorktreePath: gotWT,
		BaseSHA:      shaA,
	}, tmp); err == nil || !strings.Contains(err.Error(), "ERR_WORKTREE_DIRTY") {
		t.Fatalf("expected ERR_WORKTREE_DIRTY for fresh attempt without ReuseWorktree, got %v", err)
	}

	// 2. Fresh provider session with ReuseWorktree=true and validated ExpectedSessionCWD reuses dirty worktree.
	reusedWT, _, err := PrepareWorktree(ctx, protocol.AttemptDispatchFrame{
		AttemptID:               "att_reuse_dirty",
		TaskID:                  "tsk_dirty",
		ProjectID:               "demo-app",
		TriggerKind:             protocol.TriggerFollowup,
		ForceNewProviderSession: true,
		ReuseWorktree:           true,
		ExpectedSessionCWD:      gotWT,
		RepoPath:                repoDir,
		WorktreeRoot:            wtRoot,
		WorktreePath:            gotWT,
		BaseSHA:                 shaA,
	}, tmp)
	if err != nil || canonicalPath(reusedWT) != canonicalPath(gotWT) {
		t.Fatalf("ReuseWorktree=true failed on dirty worktree: wt=%s err=%v", reusedWT, err)
	}
	if b, err := os.ReadFile(filepath.Join(reusedWT, "wip.txt")); err != nil || string(b) != "work in progress\n" {
		t.Fatalf("dirty wip.txt not preserved: err=%v content=%q", err, string(b))
	}

	// 3. Matching InputDelivery tree equivalence passes cleanly with ReuseWorktree=true.
	treeHash, err := worktreeTreeHash(ctx, gotWT)
	if err != nil {
		t.Fatalf("worktreeTreeHash: %v", err)
	}
	dlvCommit, err := runGitCmdTrim(ctx, repoDir, "commit-tree", treeHash, "-p", shaA, "-m", "checkpoint delivery")
	if err != nil {
		t.Fatalf("git commit-tree: %v", err)
	}
	dlvWT, _, err := PrepareWorktree(ctx, protocol.AttemptDispatchFrame{
		AttemptID:               "att_reuse_dlv",
		TaskID:                  "tsk_dirty",
		ProjectID:               "demo-app",
		TriggerKind:             protocol.TriggerFollowup,
		ForceNewProviderSession: true,
		ReuseWorktree:           true,
		ExpectedSessionCWD:      gotWT,
		RepoPath:                repoDir,
		WorktreeRoot:            wtRoot,
		WorktreePath:            gotWT,
		InputDelivery:           &protocol.InputDeliveryRef{DeliveryID: "dlv_1", HeadSHA: dlvCommit},
	}, tmp)
	if err != nil || canonicalPath(dlvWT) != canonicalPath(gotWT) {
		t.Fatalf("ReuseWorktree with matching InputDelivery failed: wt=%s err=%v", dlvWT, err)
	}

	// 4. Advance source repo HEAD A -> B: omitting BaseSHA fails ERR_WORKTREE_SHA_MISMATCH,
	//    while preserving BaseSHA=shaA allows both ReuseWorktree and live-session followups.
	if err := os.WriteFile(filepath.Join(repoDir, "app.txt"), []byte("commit-B\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := runGitCmd(ctx, repoDir, "add", "app.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGitCmd(ctx, repoDir, "commit", "-m", "commit B"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := PrepareWorktree(ctx, protocol.AttemptDispatchFrame{
		AttemptID:               "att_missing_base",
		TaskID:                  "tsk_dirty",
		ProjectID:               "demo-app",
		TriggerKind:             protocol.TriggerFollowup,
		ForceNewProviderSession: true,
		ReuseWorktree:           true,
		ExpectedSessionCWD:      gotWT,
		RepoPath:                repoDir,
		WorktreeRoot:            wtRoot,
		WorktreePath:            gotWT,
		BaseSHA:                 "",
	}, tmp); err == nil || !strings.Contains(err.Error(), "ERR_WORKTREE_SHA_MISMATCH") {
		t.Fatalf("expected ERR_WORKTREE_SHA_MISMATCH when BaseSHA omitted after branch advance, got %v", err)
	}
	for _, tc := range []struct {
		name  string
		frame protocol.AttemptDispatchFrame
	}{
		{
			name: "fresh_reuse_with_base",
			frame: protocol.AttemptDispatchFrame{
				AttemptID: "att_reuse_a", TaskID: "tsk_dirty", ProjectID: "demo-app",
				TriggerKind: protocol.TriggerFollowup, ForceNewProviderSession: true, ReuseWorktree: true,
				ExpectedSessionCWD: gotWT, RepoPath: repoDir, WorktreeRoot: wtRoot, WorktreePath: gotWT, BaseSHA: shaA,
			},
		},
		{
			name: "warm_provider_with_base",
			frame: protocol.AttemptDispatchFrame{
				AttemptID: "att_warm_a", TaskID: "tsk_dirty", ProjectID: "demo-app",
				TriggerKind: protocol.TriggerFollowup, ProviderSessionID: "prov_gen2",
				ExpectedSessionCWD: gotWT, RepoPath: repoDir, WorktreeRoot: wtRoot, WorktreePath: gotWT, BaseSHA: shaA,
			},
		},
	} {
		wt, base, err := PrepareWorktree(ctx, tc.frame, tmp)
		if err != nil || canonicalPath(wt) != canonicalPath(gotWT) || base != shaA {
			t.Fatalf("%s failed with preserved baseSha=%s: wt=%s base=%s err=%v", tc.name, shaA, wt, base, err)
		}
	}

	// 5. Repo identity check remains strictly enforced even when ReuseWorktree=true.
	otherRepo := filepath.Join(tmp, "other-repo")
	if err := os.MkdirAll(otherRepo, 0o755); err != nil {
		t.Fatal(err)
	}
	_, _ = runGitCmd(ctx, otherRepo, "init")
	_, _ = runGitCmd(ctx, otherRepo, "config", "user.email", "user@example.com")
	_, _ = runGitCmd(ctx, otherRepo, "config", "user.name", "Orbit Test")
	_ = os.WriteFile(filepath.Join(otherRepo, "x.txt"), []byte("other\n"), 0o644)
	_, _ = runGitCmd(ctx, otherRepo, "add", "x.txt")
	_, _ = runGitCmd(ctx, otherRepo, "commit", "-m", "other")
	if _, _, err := PrepareWorktree(ctx, protocol.AttemptDispatchFrame{
		AttemptID:               "att_wrong_repo",
		TaskID:                  "tsk_dirty",
		ProjectID:               "demo-app",
		TriggerKind:             protocol.TriggerFollowup,
		ForceNewProviderSession: true,
		ReuseWorktree:           true,
		ExpectedSessionCWD:      gotWT,
		RepoPath:                otherRepo,
		WorktreeRoot:            wtRoot,
		WorktreePath:            gotWT,
	}, tmp); err == nil || !strings.Contains(err.Error(), "ERR_WORKTREE_REPO_MISMATCH") {
		t.Fatalf("expected ERR_WORKTREE_REPO_MISMATCH even with ReuseWorktree=true, got %v", err)
	}
}

func TestPrepareWorktreeLocalPlaceholderUpgradeAndExplicitMismatch(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tmp := t.TempDir()
	repo := filepath.Join(tmp, "my-app")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	runG := func(args ...string) string {
		t.Helper()
		out, err := runGitCmdTrim(ctx, repo, append([]string{"-c", "user.name=Orbit Test", "-c", "user.email=user@example.com"}, args...)...)
		if err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
		return out
	}
	runG("init", "-b", "main")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runG("add", ".")
	runG("commit", "-m", "init")
	baseSHA := runG("rev-parse", "HEAD")

	// User adds their first origin remote after initial local registration.
	runG("remote", "add", "origin", "https://github.com/example/repo-b.git")

	// 1. Both local:<slug> and sanitized local/<slug> placeholders allow fresh worktree creation AND reuse.
	for _, placeholder := range []string{"local:my-app", "local/my-app"} {
		wtPath := filepath.Join(tmp, "wt-"+strings.ReplaceAll(placeholder, ":", "-"))
		gotWT, gotBase, err := PrepareWorktree(ctx, protocol.AttemptDispatchFrame{
			ProjectID:    "my-app",
			TaskID:       "tsk_loc",
			AttemptID:    "att_1",
			RepoPath:     repo,
			RepoIdentity: placeholder,
			WorktreePath: wtPath,
			BaseSHA:      baseSHA,
		}, tmp)
		if err != nil || canonicalPath(gotWT) != canonicalPath(wtPath) || gotBase != baseSHA {
			t.Fatalf("PrepareWorktree(%s) fresh failed: wt=%s base=%s err=%v", placeholder, gotWT, gotBase, err)
		}
		// Existing worktree reuse with local placeholder MUST also pass validateExistingWorktree.
		reusedWT, _, err := PrepareWorktree(ctx, protocol.AttemptDispatchFrame{
			ProjectID:          "my-app",
			TaskID:             "tsk_loc",
			AttemptID:          "att_2",
			RepoPath:           repo,
			RepoIdentity:       placeholder,
			WorktreePath:       wtPath,
			ExpectedSessionCWD: wtPath,
			ReuseWorktree:      true,
			BaseSHA:            baseSHA,
		}, tmp)
		if err != nil || canonicalPath(reusedWT) != canonicalPath(wtPath) {
			t.Fatalf("PrepareWorktree(%s) reuse failed: wt=%s err=%v", placeholder, reusedWT, err)
		}
		// observedOriginRepoIdentity extracts canonical remote identity for local placeholder dispatches.
		if obs := observedOriginRepoIdentity(ctx, protocol.AttemptDispatchFrame{RepoIdentity: placeholder}, wtPath); obs != "github.com/example/repo-b" {
			t.Fatalf("observedOriginRepoIdentity(%s) = %q, want github.com/example/repo-b", placeholder, obs)
		}
	}

	// 2. Explicit non-placeholder repoIdentity (repo-a) MUST strictly reject repo-b on both fresh and reuse paths!
	wtStrict := filepath.Join(tmp, "wt-strict")
	if _, _, err := PrepareWorktree(ctx, protocol.AttemptDispatchFrame{
		ProjectID:    "repo-a",
		TaskID:       "tsk_strict",
		AttemptID:    "att_strict_1",
		RepoPath:     repo,
		RepoIdentity: "github.com/example/repo-a",
		WorktreePath: wtStrict,
		BaseSHA:      baseSHA,
	}, tmp); err == nil || !strings.Contains(err.Error(), "ERR_REPO_IDENTITY_MISMATCH") {
		t.Fatalf("expected ERR_REPO_IDENTITY_MISMATCH for explicit repo-a vs repo-b, got %v", err)
	}
	// Create a valid worktree first, then validateExistingWorktree against mismatched explicit repoIdentity.
	runG("worktree", "add", "--detach", wtStrict, baseSHA)
	if _, err := validateExistingWorktree(ctx, wtStrict, repo, baseSHA, protocol.AttemptDispatchFrame{
		ProjectID:    "repo-a",
		TaskID:       "tsk_strict",
		AttemptID:    "att_strict_2",
		RepoPath:     repo,
		RepoIdentity: "github.com/example/repo-a",
	}); err == nil || !strings.Contains(err.Error(), "ERR_WORKTREE_IDENTITY_MISMATCH") {
		t.Fatalf("expected ERR_WORKTREE_IDENTITY_MISMATCH for explicit repo-a vs repo-b, got %v", err)
	}

	// 3. Port-bearing remote identity must match identically and reject same-host numeric path collisions.
	runG("remote", "set-url", "origin", "ssh://git@example.org:2222/team/service.git")
	wtPort := filepath.Join(tmp, "wt-port")
	if _, _, err := PrepareWorktree(ctx, protocol.AttemptDispatchFrame{
		ProjectID:    "port-proj",
		TaskID:       "tsk_port",
		AttemptID:    "att_port_1",
		RepoPath:     repo,
		RepoIdentity: "example.org:2222/team/service",
		WorktreePath: wtPort,
		BaseSHA:      baseSHA,
	}, tmp); err != nil {
		t.Fatalf("expected matching port-bearing identity to succeed, got %v", err)
	}
	runG("remote", "set-url", "origin", "https://example.org/2222/team/service.git")
	if _, _, err := PrepareWorktree(ctx, protocol.AttemptDispatchFrame{
		ProjectID:    "port-proj",
		TaskID:       "tsk_port",
		AttemptID:    "att_port_2",
		RepoPath:     repo,
		RepoIdentity: "example.org:2222/team/service",
		WorktreePath: filepath.Join(tmp, "wt-port-mismatch"),
		BaseSHA:      baseSHA,
	}, tmp); err == nil || !strings.Contains(err.Error(), "ERR_REPO_IDENTITY_MISMATCH") {
		t.Fatalf("expected ERR_REPO_IDENTITY_MISMATCH between host:2222/path and host/2222/path, got %v", err)
	}
	// Bare userless SCP with numeric first path segment (default SSH port 22, path 2222/team/service)
	// MUST NOT be conflated with ssh://example.org:2222/team/service, with or without .git suffix.
	for _, bareSCP := range []string{"example.org:2222/team/service.git", "example.org:2222/team/service"} {
		runG("remote", "set-url", "origin", bareSCP)
		if _, _, err := PrepareWorktree(ctx, protocol.AttemptDispatchFrame{
			ProjectID:    "port-proj",
			TaskID:       "tsk_port",
			AttemptID:    "att_port_scp",
			RepoPath:     repo,
			RepoIdentity: "example.org:2222/team/service",
			WorktreePath: filepath.Join(tmp, "wt-scp-mismatch"),
			BaseSHA:      baseSHA,
		}, tmp); err == nil || !strings.Contains(err.Error(), "ERR_REPO_IDENTITY_MISMATCH") {
			t.Fatalf("expected ERR_REPO_IDENTITY_MISMATCH for userless SCP %q vs port-bearing identity, got %v", bareSCP, err)
		}
	}
}
