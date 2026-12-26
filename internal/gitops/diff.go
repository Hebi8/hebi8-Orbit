package gitops

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

// ValidateRelativeFile validates and normalizes a relative file path for diff queries.
func ValidateRelativeFile(p string) (string, error) {
	return validateRelativeFile(p)
}

// IsCommitAncestor returns true iff ancestor is a valid commit that is an ancestor of (or equal to) descendant.
func IsCommitAncestor(ctx context.Context, gitDir string, isBare bool, ancestor, descendant string) bool {
	if validateCommitArg(ancestor) != nil || validateCommitArg(descendant) != nil {
		return false
	}
	_, err := runGitInRepo(ctx, gitDir, isBare, noIndexWriteEnv(), "merge-base", "--is-ancestor", ancestor, descendant)
	return err == nil
}

// CommitExists returns true iff sha resolves to an existing commit object in gitDir.
func CommitExists(ctx context.Context, gitDir string, isBare bool, sha string) bool {
	if validateCommitArg(sha) != nil {
		return false
	}
	_, err := runGitInRepo(ctx, gitDir, isBare, noIndexWriteEnv(), "cat-file", "-e", strings.TrimSpace(sha)+"^{commit}")
	return err == nil
}

// CommitParentSHA returns the first parent commit SHA of sha, or "" if root/unavailable.
func CommitParentSHA(ctx context.Context, gitDir string, isBare bool, sha string) string {
	if validateCommitArg(sha) != nil {
		return ""
	}
	out, err := runGitInRepo(ctx, gitDir, isBare, noIndexWriteEnv(), "rev-parse", "--verify", strings.TrimSpace(sha)+"^1^{commit}")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(out)
}

// CommitSubject returns the single-line commit subject of sha, or "" on error.
func CommitSubject(ctx context.Context, gitDir string, isBare bool, sha string) string {
	if validateCommitArg(sha) != nil {
		return ""
	}
	out, err := runGitInRepo(ctx, gitDir, isBare, noIndexWriteEnv(), "show", "-s", "--format=%s", strings.TrimSpace(sha))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(out)
}

// ResolveRefCommit resolves ref to a commit SHA in gitDir, or "" if missing.
func ResolveRefCommit(ctx context.Context, gitDir string, isBare bool, ref string) string {
	if validateCommitArg(ref) != nil {
		return ""
	}
	out, err := runGitInRepo(ctx, gitDir, isBare, noIndexWriteEnv(), "rev-parse", "--verify", strings.TrimSpace(ref)+"^{commit}")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(out)
}

// PinOrbitRef updates an orbit-managed ref under refs/orbit/ to point to commitSHA.
func PinOrbitRef(ctx context.Context, worktreePath, refName, commitSHA string) error {
	refName = strings.TrimSpace(refName)
	commitSHA = strings.TrimSpace(commitSHA)
	if err := validateOrbitRef(refName); err != nil {
		return err
	}
	if err := validateCommitArg(commitSHA); err != nil {
		return err
	}
	absWT, err := filepath.Abs(worktreePath)
	if err != nil {
		return err
	}
	_, err = runGit(ctx, absWT, noIndexWriteEnv(), "update-ref", refName, commitSHA)
	return err
}

// DeleteOrbitRef deletes an orbit-managed ref under refs/orbit/ if present.
func DeleteOrbitRef(ctx context.Context, worktreePath, refName string) error {
	refName = strings.TrimSpace(refName)
	if err := validateOrbitRef(refName); err != nil {
		return err
	}
	absWT, err := filepath.Abs(worktreePath)
	if err != nil {
		return err
	}
	_, err = runGit(ctx, absWT, noIndexWriteEnv(), "update-ref", "-d", refName)
	return err
}

// ComputeMirrorDiff reads file stats and unified diff text between baseSHA and headSHA
// directly from the bare mirror repository without checking out a worktree.
// Supports non-ASCII/Unicode/space filenames and literal pathspecs.
func ComputeMirrorDiff(ctx context.Context, mirrorPath, baseSHA, headSHA, filePath string) ([]protocol.DiffFileStat, string, error) {
	if err := validateCommitArg(baseSHA); err != nil {
		return nil, "", fmt.Errorf("invalid baseSha: %w", err)
	}
	if err := validateCommitArg(headSHA); err != nil {
		return nil, "", fmt.Errorf("invalid headSha: %w", err)
	}
	cleanFile := ""
	if filePath != "" {
		var err error
		cleanFile, err = validateRelativeFile(filePath)
		if err != nil {
			return nil, "", err
		}
	}

	absMirror, err := filepath.Abs(mirrorPath)
	if err != nil {
		return nil, "", err
	}

	if baseSHA == headSHA {
		return []protocol.DiffFileStat{}, "", nil
	}

	files, err := computeDiffStats(ctx, absMirror, true, baseSHA, headSHA)
	if err != nil {
		return nil, "", err
	}

	args := []string{"-c", "core.quotePath=false", "--git-dir", absMirror, "diff", "-U3", "--no-color", "-M", baseSHA, headSHA}
	args = appendLiteralFileArgs(args, files, cleanFile)
	diffText, err := runGit(ctx, "", nil, args...)
	if err != nil {
		return nil, "", fmt.Errorf("git diff: %w", err)
	}
	return files, diffText, nil
}

// ComputeMirrorDiffStats computes only changed file stats between baseSHA and headSHA.
func ComputeMirrorDiffStats(ctx context.Context, mirrorPath, baseSHA, headSHA string) ([]protocol.DiffFileStat, error) {
	if err := validateCommitArg(baseSHA); err != nil {
		return nil, err
	}
	if err := validateCommitArg(headSHA); err != nil {
		return nil, err
	}
	if baseSHA == headSHA {
		return []protocol.DiffFileStat{}, nil
	}
	absMirror, err := filepath.Abs(mirrorPath)
	if err != nil {
		return nil, err
	}
	return computeDiffStats(ctx, absMirror, true, baseSHA, headSHA)
}

// ComputeWorktreeDiffStats computes changed file stats between baseSHA and the live worktree
// (including staged, unstaged, and untracked non-ignored files) without mutating .git/index
// or the working tree.
func ComputeWorktreeDiffStats(ctx context.Context, worktreePath, baseSHA string) ([]protocol.DiffFileStat, string, bool, error) {
	files, _, headSHA, dirty, err := computeWorktreeDiffInternal(ctx, worktreePath, baseSHA, "", false)
	return files, headSHA, dirty, err
}

// ComputeWorktreeDiff computes changed file stats and unified diff text between baseSHA and the
// live worktree (including staged, unstaged, and untracked non-ignored files) without mutating
// .git/index or the working tree.
func ComputeWorktreeDiff(ctx context.Context, worktreePath, baseSHA, filePath string) ([]protocol.DiffFileStat, string, string, bool, error) {
	return computeWorktreeDiffInternal(ctx, worktreePath, baseSHA, filePath, true)
}

func computeWorktreeDiffInternal(ctx context.Context, worktreePath, baseSHA, filePath string, includePatch bool) ([]protocol.DiffFileStat, string, string, bool, error) {
	if err := validateCommitArg(baseSHA); err != nil {
		return nil, "", "", false, fmt.Errorf("invalid baseSha: %w", err)
	}
	cleanFile := ""
	if filePath != "" {
		var err error
		cleanFile, err = validateRelativeFile(filePath)
		if err != nil {
			return nil, "", "", false, err
		}
	}
	absWT, err := filepath.Abs(worktreePath)
	if err != nil {
		return nil, "", "", false, err
	}

	roEnv := noIndexWriteEnv()
	headSHA, err := runGitTrim(ctx, absWT, roEnv, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return nil, "", "", false, fmt.Errorf("resolve HEAD: %w", err)
	}
	resolvedBase, err := runGitTrim(ctx, absWT, roEnv, "rev-parse", "--verify", strings.TrimSpace(baseSHA)+"^{commit}")
	if err != nil {
		return nil, "", headSHA, false, fmt.Errorf("resolve baseSha %q: %w", baseSHA, err)
	}

	statusOut, err := runGit(ctx, absWT, roEnv, "-c", "core.quotePath=false", "status", "--porcelain=v1", "-z", "--untracked-files=all")
	if err != nil {
		return nil, "", headSHA, false, fmt.Errorf("git status: %w", err)
	}

	// Fast path 1: clean worktree -> diff base..HEAD directly (0 temp files, 0 index writes).
	if statusOut == "" {
		if resolvedBase == headSHA {
			return []protocol.DiffFileStat{}, "", headSHA, false, nil
		}
		files, err := computeDiffStats(ctx, absWT, false, resolvedBase, headSHA)
		if err != nil {
			return nil, "", headSHA, false, err
		}
		if !includePatch {
			return files, "", headSHA, false, nil
		}
		args := []string{"-c", "core.quotePath=false", "-c", "diff.autoRefreshIndex=false", "diff", "-U3", "--no-color", "-M", resolvedBase, headSHA}
		args = appendLiteralFileArgs(args, files, cleanFile)
		diffText, err := runGit(ctx, absWT, roEnv, args...)
		if err != nil {
			return nil, "", headSHA, false, fmt.Errorf("git diff: %w", err)
		}
		return files, diffText, headSHA, false, nil
	}

	// Dirty worktree (staged, unstaged, or untracked files): stage into an isolated temporary
	// GIT_INDEX_FILE so blob hashes (never stale mtime stat-cache entries) determine changed files,
	// with zero dangling commits and zero writes to the real .git/index.
	tmpDir, err := os.MkdirTemp("", "orbit-wt-diff-*")
	if err != nil {
		return nil, "", headSHA, true, fmt.Errorf("create temp index dir: %w", err)
	}
	defer os.RemoveAll(tmpDir)

	indexEnv := append(append([]string(nil), roEnv...), "GIT_INDEX_FILE="+filepath.Join(tmpDir, "index"))
	if _, err := runGit(ctx, absWT, indexEnv, "read-tree", headSHA); err != nil {
		return nil, "", headSHA, true, fmt.Errorf("git read-tree: %w", err)
	}
	if _, err := runGit(ctx, absWT, indexEnv, "add", "-A"); err != nil {
		return nil, "", headSHA, true, fmt.Errorf("git add -A: %w", err)
	}

	nsOut, err := runGit(ctx, absWT, indexEnv, "-c", "core.quotePath=false", "-c", "diff.autoRefreshIndex=false", "diff", "--cached", "--name-status", "-M", "-z", resolvedBase, "--")
	if err != nil {
		return nil, "", headSHA, true, fmt.Errorf("git diff --cached --name-status: %w", err)
	}
	numOut, err := runGit(ctx, absWT, indexEnv, "-c", "core.quotePath=false", "-c", "diff.autoRefreshIndex=false", "diff", "--cached", "--numstat", "-M", "-z", resolvedBase, "--")
	if err != nil {
		return nil, "", headSHA, true, fmt.Errorf("git diff --cached --numstat: %w", err)
	}
	files := parseDiffStats(nsOut, numOut)
	if !includePatch {
		return files, "", headSHA, true, nil
	}
	args := []string{"-c", "core.quotePath=false", "-c", "diff.autoRefreshIndex=false", "diff", "--cached", "-U3", "--no-color", "-M", resolvedBase}
	if cleanFile != "" {
		args = appendLiteralFileArgs(args, files, cleanFile)
	} else {
		args = append(args, "--")
	}
	diffText, err := runGit(ctx, absWT, indexEnv, args...)
	if err != nil {
		return nil, "", headSHA, true, fmt.Errorf("git diff --cached: %w", err)
	}
	return files, diffText, headSHA, true, nil
}

// SnapshotWorktreeCheckpointCommit snapshots the current live worktree state as an immutable
// commit SHA (reusing HEAD when clean or matching HEAD^{tree}, otherwise creating a zero-pollution
// commit-tree via temp GIT_INDEX_FILE) and pins refs/orbit/checkpoints/<taskID> so GC never prunes it.
func SnapshotWorktreeCheckpointCommit(ctx context.Context, worktreePath, taskID string) (string, error) {
	taskID = strings.TrimSpace(taskID)
	if taskID == "" || strings.ContainsAny(taskID, " \t\r\n/\\:~^?*[]@") || strings.Contains(taskID, "..") || strings.HasPrefix(taskID, "-") {
		return "", fmt.Errorf("invalid task id %q", taskID)
	}
	return SnapshotWorktreeRefCommit(ctx, worktreePath, "refs/orbit/checkpoints/"+taskID, fmt.Sprintf("orbit checkpoint: task=%s", taskID))
}

// ComputeWorktreeSnapshotCommit computes an immutable commit SHA for the current live worktree
// state (reusing HEAD when clean or matching HEAD^{tree}, or reusing existingRef when its tree and
// parent match, otherwise creating a commit-tree via temp GIT_INDEX_FILE) without mutating refs.
func ComputeWorktreeSnapshotCommit(ctx context.Context, worktreePath, existingRef, commitMsg string) (string, error) {
	absWT, err := filepath.Abs(worktreePath)
	if err != nil {
		return "", err
	}
	roEnv := noIndexWriteEnv()
	headSHA, err := runGitTrim(ctx, absWT, roEnv, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return "", fmt.Errorf("resolve HEAD: %w", err)
	}
	statusOut, err := runGit(ctx, absWT, roEnv, "-c", "core.quotePath=false", "status", "--porcelain=v1", "-z", "--untracked-files=all")
	if err != nil {
		return "", fmt.Errorf("git status: %w", err)
	}

	commitSHA := headSHA
	if statusOut != "" {
		tmpDir, err := os.MkdirTemp("", "orbit-wt-cp-*")
		if err != nil {
			return "", fmt.Errorf("create temp index dir: %w", err)
		}
		defer os.RemoveAll(tmpDir)

		indexEnv := append(append([]string(nil), roEnv...), "GIT_INDEX_FILE="+filepath.Join(tmpDir, "index"))
		if _, err := runGit(ctx, absWT, indexEnv, "read-tree", headSHA); err != nil {
			return "", fmt.Errorf("git read-tree: %w", err)
		}
		if _, err := runGit(ctx, absWT, indexEnv, "add", "-A"); err != nil {
			return "", fmt.Errorf("git add -A: %w", err)
		}
		treeSHA, err := runGitTrim(ctx, absWT, indexEnv, "write-tree")
		if err != nil {
			return "", fmt.Errorf("git write-tree: %w", err)
		}
		headTreeSHA, err := runGitTrim(ctx, absWT, roEnv, "rev-parse", "--verify", headSHA+"^{tree}")
		if err != nil {
			return "", fmt.Errorf("resolve HEAD tree: %w", err)
		}
		if treeSHA != headTreeSHA {
			if ref := strings.TrimSpace(existingRef); ref != "" && validateOrbitRef(ref) == nil {
				if existingSHA := ResolveRefCommit(ctx, absWT, false, ref); existingSHA != "" {
					if existingTree, tErr := runGitTrim(ctx, absWT, roEnv, "rev-parse", "--verify", existingSHA+"^{tree}"); tErr == nil &&
						existingTree == treeSHA && CommitParentSHA(ctx, absWT, false, existingSHA) == headSHA {
						return existingSHA, nil
					}
				}
			}
			commitEnv := withFallbackGitIdentity(roEnv)
			commitSHA, err = runGitTrim(ctx, absWT, commitEnv, "commit-tree", treeSHA, "-p", headSHA, "-m", commitMsg)
			if err != nil {
				return "", fmt.Errorf("git commit-tree: %w", err)
			}
		}
	}
	return commitSHA, nil
}

// SnapshotWorktreeRefCommit snapshots the current live worktree state into commitSHA without
// mutating .git/index or the working tree and pins it at refName.
func SnapshotWorktreeRefCommit(ctx context.Context, worktreePath, refName, commitMsg string) (string, error) {
	refName = strings.TrimSpace(refName)
	if err := validateOrbitRef(refName); err != nil {
		return "", err
	}
	commitSHA, err := ComputeWorktreeSnapshotCommit(ctx, worktreePath, refName, commitMsg)
	if err != nil {
		return "", err
	}
	if err := PinOrbitRef(ctx, worktreePath, refName, commitSHA); err != nil {
		return "", fmt.Errorf("pin ref %s: %w", refName, err)
	}
	return commitSHA, nil
}

// ResolveWorktreeTotalBaseSHA resolves the de-polluted cumulative review base SHA for a task worktree.
// Advances initialBaseSHA to merge-base(defaultBranch, HEAD) or a confirmed upstream base (from
// deliveries/attempts) when upstream moved forward (e.g. rebase/merge onto master), while preserving
// the task's diff when its own commit was ff-merged into defaultBranch.
func ResolveWorktreeTotalBaseSHA(ctx context.Context, worktreePath, defaultBranch, initialBaseSHA string, ownTaskCommitSHAs map[string]bool, confirmedBaseSHAs ...string) string {
	absWT, err := filepath.Abs(worktreePath)
	if err != nil {
		return ""
	}
	roEnv := noIndexWriteEnv()
	headSHA, err := runGitTrim(ctx, absWT, roEnv, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil || headSHA == "" {
		return ""
	}

	base := ""
	if ib := strings.TrimSpace(initialBaseSHA); ib != "" && validateCommitArg(ib) == nil {
		if resolved, rErr := runGitTrim(ctx, absWT, roEnv, "rev-parse", "--verify", ib+"^{commit}"); rErr == nil {
			base = resolved
		}
	}

	confirmedSet := map[string]bool{}
	var resolvedConfirmed []string
	if base != "" {
		confirmedSet[base] = true
	}
	for _, rawCand := range confirmedBaseSHAs {
		cand := strings.TrimSpace(rawCand)
		if cand == "" || validateCommitArg(cand) != nil {
			continue
		}
		if resolved, rErr := runGitTrim(ctx, absWT, roEnv, "rev-parse", "--verify", cand+"^{commit}"); rErr == nil && resolved != "" {
			if !confirmedSet[resolved] {
				confirmedSet[resolved] = true
				resolvedConfirmed = append(resolvedConfirmed, resolved)
			}
		}
	}

	// Include non-baseline parent commits of synthetic dirty snapshots ("orbit checkpoint: ...")
	// so ff-merging a task's committed HEAD into defaultBranch while dirty edits remain on disk
	// still recognizes that committed HEAD as the task's own commit.
	effectiveOwn := make(map[string]bool, len(ownTaskCommitSHAs)*2)
	for sha, ok := range ownTaskCommitSHAs {
		if !ok {
			continue
		}
		effectiveOwn[sha] = true
		if strings.HasPrefix(CommitSubject(ctx, absWT, false, sha), "orbit checkpoint: ") {
			if p := CommitParentSHA(ctx, absWT, false, sha); p != "" && !confirmedSet[p] {
				effectiveOwn[p] = true
			}
		}
	}

	var branchRef string
	mb := ""
	if db := strings.TrimSpace(defaultBranch); db != "" && validateCommitArg(db) == nil {
		if _, err := runGitTrim(ctx, absWT, roEnv, "rev-parse", "--verify", "refs/heads/"+db+"^{commit}"); err == nil {
			branchRef = "refs/heads/" + db
		} else if _, err := runGitTrim(ctx, absWT, roEnv, "rev-parse", "--verify", "refs/remotes/origin/"+db+"^{commit}"); err == nil {
			branchRef = "refs/remotes/origin/" + db
		}
		if branchRef != "" {
			if out, err := runGitTrim(ctx, absWT, roEnv, "merge-base", branchRef, headSHA); err == nil {
				mb = out
			}
		}
	}

	// Preserve confirmed upstream rebase bases (e.g. delivery U->A' or Runner base_sha) even after A'
	// is ff-merged into defaultBranch (where merge-base(defaultBranch, HEAD) == A' is in effectiveOwn).
	for _, resolved := range resolvedConfirmed {
		if effectiveOwn[resolved] {
			continue
		}
		if !IsCommitAncestor(ctx, absWT, false, resolved, headSHA) {
			continue
		}
		if branchRef != "" && !IsCommitAncestor(ctx, absWT, false, resolved, branchRef) {
			continue
		}
		if base == "" || !IsCommitAncestor(ctx, absWT, false, base, headSHA) || (resolved != base && IsCommitAncestor(ctx, absWT, false, base, resolved)) {
			base = resolved
		}
	}

	if mb != "" && !effectiveOwn[mb] && (base == "" || (mb != base && IsCommitAncestor(ctx, absWT, false, base, mb))) {
		base = mb
	}
	if base == "" {
		base = headSHA
	}
	if base != headSHA && !IsCommitAncestor(ctx, absWT, false, base, headSHA) {
		if mb != "" {
			base = mb
		} else if fallbackMB, err := runGitTrim(ctx, absWT, roEnv, "merge-base", base, headSHA); err == nil && fallbackMB != "" {
			base = fallbackMB
		} else {
			base = headSHA
		}
	}
	return base
}

// AdvanceBasePastUpstream advances baseSHA to merge-base(upstreamTip, currentHead) when that merge-base
// strictly advanced past merge-base(baseSHA, currentHead). Used by Runner to prevent upstream drift/rebase
// pollution while preserving same-turn ff-merges when upstreamTip is captured before Prompt().
func AdvanceBasePastUpstream(ctx context.Context, worktreePath, baseSHA, upstreamTip, currentHead string) string {
	baseSHA = strings.TrimSpace(baseSHA)
	upstreamTip = strings.TrimSpace(upstreamTip)
	currentHead = strings.TrimSpace(currentHead)
	if worktreePath == "" || baseSHA == "" || upstreamTip == "" || currentHead == "" {
		return baseSHA
	}
	if validateCommitArg(baseSHA) != nil || validateCommitArg(upstreamTip) != nil || validateCommitArg(currentHead) != nil {
		return baseSHA
	}
	absWT, err := filepath.Abs(worktreePath)
	if err != nil {
		return baseSHA
	}
	mb, err := runGitTrim(ctx, absWT, nil, "merge-base", upstreamTip, currentHead)
	if err != nil || mb == "" {
		return baseSHA
	}
	oldCommon, err := runGitTrim(ctx, absWT, nil, "merge-base", baseSHA, currentHead)
	if err != nil || oldCommon == "" {
		return mb
	}
	if mb != oldCommon && IsCommitAncestor(ctx, absWT, false, oldCommon, mb) {
		return mb
	}
	return baseSHA
}

func runGitInRepo(ctx context.Context, gitDir string, isBare bool, env []string, rest ...string) (string, error) {
	absDir, err := filepath.Abs(gitDir)
	if err != nil {
		return "", err
	}
	if isBare {
		args := append([]string{"--git-dir", absDir}, rest...)
		return runGit(ctx, "", env, args...)
	}
	return runGit(ctx, absDir, env, rest...)
}

func appendLiteralFileArgs(args []string, files []protocol.DiffFileStat, cleanFile string) []string {
	if cleanFile == "" {
		return args
	}
	// For renames/copies, include both old and new literal pathspecs so git preserves rename diff headers.
	var oldMatch string
	for _, f := range files {
		if f.Path == cleanFile && f.OldPath != "" {
			oldMatch = f.OldPath
			break
		}
	}
	args = append(args, "--")
	if oldMatch != "" {
		args = append(args, ":(literal)"+oldMatch)
	}
	return append(args, ":(literal)"+cleanFile)
}

func computeDiffStats(ctx context.Context, repoOrMirror string, isBare bool, baseSHA, headSHA string) ([]protocol.DiffFileStat, error) {
	if baseSHA == headSHA {
		return []protocol.DiffFileStat{}, nil
	}

	baseArgs := func(rest ...string) (string, error) {
		prefix := []string{"-c", "core.quotePath=false", "-c", "diff.autoRefreshIndex=false"}
		if isBare {
			args := append(prefix, "--git-dir", repoOrMirror)
			args = append(args, rest...)
			return runGit(ctx, "", noIndexWriteEnv(), args...)
		}
		args := append(prefix, rest...)
		return runGit(ctx, repoOrMirror, noIndexWriteEnv(), args...)
	}

	statusOut, err := baseArgs("diff", "--name-status", "-M", "-z", baseSHA, headSHA)
	if err != nil {
		return nil, err
	}
	numOut, err := baseArgs("diff", "--numstat", "-M", "-z", baseSHA, headSHA)
	if err != nil {
		return nil, err
	}

	return parseDiffStats(statusOut, numOut), nil
}

func parseDiffStats(statusOut, numOut string) []protocol.DiffFileStat {
	byPath := map[string]*protocol.DiffFileStat{}
	order := []string{}

	// Parse NUL-delimited --name-status -M -z:
	// - Rnnn\0oldPath\0newPath\0 or Cnnn\0oldPath\0newPath\0
	// - A/M/D/T/U\0path\0
	statusTokens := strings.Split(statusOut, "\x00")
	for i := 0; i < len(statusTokens); {
		code := statusTokens[i]
		if code == "" {
			i++
			continue
		}
		var stat protocol.DiffFileStat
		if (strings.HasPrefix(code, "R") || strings.HasPrefix(code, "C")) && i+2 < len(statusTokens) {
			if strings.HasPrefix(code, "R") {
				stat.Status = "renamed"
			} else {
				stat.Status = "copied"
			}
			stat.OldPath = statusTokens[i+1]
			stat.Path = statusTokens[i+2]
			i += 3
		} else if i+1 < len(statusTokens) {
			switch {
			case strings.HasPrefix(code, "A"):
				stat.Status = "added"
			case strings.HasPrefix(code, "D"):
				stat.Status = "deleted"
			default:
				stat.Status = "modified"
			}
			stat.Path = statusTokens[i+1]
			i += 2
		} else {
			break
		}
		if stat.Path != "" {
			byPath[stat.Path] = &stat
			order = append(order, stat.Path)
		}
	}

	// Parse NUL-delimited --numstat -M -z:
	// - Non-rename: "<ins>\t<del>\t<path>\0"
	// - Rename/copy: "<ins>\t<del>\t\0<oldPath>\0<newPath>\0"
	numTokens := strings.Split(numOut, "\x00")
	for i := 0; i < len(numTokens); {
		tok := numTokens[i]
		if tok == "" {
			i++
			continue
		}
		parts := strings.SplitN(tok, "\t", 3)
		if len(parts) < 3 {
			i++
			continue
		}
		insStr, delStr, pathPart := parts[0], parts[1], parts[2]
		var targetPath string
		if pathPart == "" && i+2 < len(numTokens) {
			// Rename/copy entry: next two NUL tokens are oldPath, newPath
			targetPath = numTokens[i+2]
			i += 3
		} else {
			targetPath = pathPart
			i++
		}
		if targetPath == "" {
			continue
		}
		st, ok := byPath[targetPath]
		if !ok {
			st = &protocol.DiffFileStat{Path: targetPath, Status: "modified"}
			byPath[targetPath] = st
			order = append(order, targetPath)
		}
		if insStr == "-" || delStr == "-" {
			st.Binary = true
			continue
		}
		if ins, err := strconv.Atoi(insStr); err == nil {
			st.Insertions = ins
		}
		if del, err := strconv.Atoi(delStr); err == nil {
			st.Deletions = del
		}
	}

	out := make([]protocol.DiffFileStat, 0, len(order))
	for _, p := range order {
		if st, ok := byPath[p]; ok {
			out = append(out, *st)
		}
	}
	return out
}

func noIndexWriteEnv() []string {
	return append(os.Environ(), "GIT_OPTIONAL_LOCKS=0")
}

func validateOrbitRef(refName string) error {
	if refName == "" || !strings.HasPrefix(refName, "refs/orbit/") || strings.ContainsAny(refName, " \t\r\n\\:~^?*[]@") || strings.Contains(refName, "..") {
		return fmt.Errorf("invalid orbit ref %q", refName)
	}
	return nil
}

func validateCommitArg(sha string) error {
	sha = strings.TrimSpace(sha)
	if sha == "" || strings.HasPrefix(sha, "-") {
		return fmt.Errorf("unsafe commit ref %q", sha)
	}
	return nil
}

func validateRelativeFile(p string) (string, error) {
	if p == "" || strings.ContainsRune(p, '\x00') {
		return "", fmt.Errorf("%w: %s", ErrInvalidPath, p)
	}
	cleaned := filepath.ToSlash(filepath.Clean(p))
	if cleaned == "." || cleaned == "" || strings.HasPrefix(cleaned, "/") || strings.HasPrefix(cleaned, "../") || cleaned == ".." {
		return "", fmt.Errorf("%w: %s", ErrInvalidPath, p)
	}
	return cleaned, nil
}
