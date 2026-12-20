package runner

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

func TestPrepareWorktreeStrictValidation(t *testing.T) {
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
