package runner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/Hebi8/hebi8-Orbit/internal/gitops"
	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

// PrepareWorktree creates (or safely reuses) an isolated worktree for an attempt and returns
// (absWorktreePath, fixedReviewBaseSHA, error).
// For virtual _scratch tasks (no git repository), creates an isolated scratch directory.
func PrepareWorktree(ctx context.Context, dispatch protocol.AttemptDispatchFrame, dataDir string) (string, string, error) {
	return prepareWorktree(ctx, dispatch, dataDir, nil)
}

type bundleDownloader func(ctx context.Context, projectID, deliveryID string, have []string) (string, func(), error)

func prepareWorktree(ctx context.Context, dispatch protocol.AttemptDispatchFrame, dataDir string, download bundleDownloader) (string, string, error) {
	worktreeRoot := strings.TrimSpace(dispatch.WorktreeRoot)
	if worktreeRoot == "" {
		if dispatch.ProjectID == protocol.ScratchProjectID {
			worktreeRoot = filepath.Join(dataDir, "scratch")
		} else if dispatch.ProjectID == protocol.PAProjectID {
			worktreeRoot = filepath.Join(dataDir, "pa")
		} else {
			worktreeRoot = filepath.Join(dataDir, "worktrees", dispatch.ProjectID)
		}
	}
	worktreePath := strings.TrimSpace(dispatch.WorktreePath)
	if worktreePath == "" {
		worktreePath = filepath.Join(worktreeRoot, dispatch.TaskID, dispatch.AttemptID)
	}
	absWorktree, err := filepath.Abs(protocol.ExpandPath(worktreePath))
	if err != nil {
		return "", "", fmt.Errorf("resolve worktree path: %w", err)
	}

	// Virtual _scratch / _pa project or repo-less task: create clean scratch dir
	if protocol.IsVirtualProjectID(dispatch.ProjectID) || (strings.TrimSpace(dispatch.RepoPath) == "" && strings.TrimSpace(dispatch.MirrorBarePath) == "") {
		if err := os.MkdirAll(absWorktree, 0o755); err != nil {
			return "", "", fmt.Errorf("mkdir scratch dir %s: %w", absWorktree, err)
		}
		return absWorktree, "", nil
	}

	// Plain-folder or explicit in-place location: run directly inside RepoPath (zero worktree, zero shadow Git).
	if dispatch.IsPlainFolder || dispatch.Isolation == protocol.IsolationInPlace {
		repoPath := protocol.ExpandPath(strings.TrimSpace(dispatch.RepoPath))
		if repoPath == "" {
			return "", "", fmt.Errorf("in-place folder execution requires repoPath")
		}
		absDir, err := filepath.Abs(repoPath)
		if err != nil {
			return "", "", fmt.Errorf("resolve in-place dir: %w", err)
		}
		fi, err := os.Stat(absDir)
		if err != nil || !fi.IsDir() {
			return "", "", fmt.Errorf("in-place directory does not exist: %s", absDir)
		}
		return absDir, "", nil
	}

	repoPath := protocol.ExpandPath(strings.TrimSpace(dispatch.RepoPath))
	rawMirror := strings.TrimSpace(dispatch.MirrorBarePath)
	mirrorPath := ""
	if rawMirror != "" && !isHubBundleMirror(rawMirror) {
		mirrorPath = protocol.ExpandPath(rawMirror)
	}

	// If local repoPath is omitted, we can still work directly from mirrorPath if present
	gitSource := repoPath
	if gitSource == "" {
		gitSource = mirrorPath
		if isHubBundleMirror(rawMirror) {
			// A continuation may have only the existing linked worktree as its local object store.
			gitSource = absWorktree
		}
	}

	// If gitSource defines an origin remote and dispatch declares a non-placeholder RepoIdentity,
	// verify they match using the shared credential-stripping identity sanitizer (never log raw remote URLs!).
	// Local-only placeholders ("local:<slug>" / "local/<slug>") allow the first origin binding to proceed.
	if wantID := strings.TrimSpace(dispatch.RepoIdentity); wantID != "" && !gitops.IsLocalPlaceholderRepoIdentity(wantID) {
		if srcOrigin, err := runGitCmdTrim(ctx, gitSource, "remote", "get-url", "origin"); err == nil && srcOrigin != "" {
			normSrc := sanitizeOriginRemoteIdentity(srcOrigin)
			if !gitops.RepoIdentitiesMatch(normSrc, wantID) {
				return "", "", fmt.Errorf("ERR_REPO_IDENTITY_MISMATCH: source repo identity %q != project repoIdentity %q", normSrc, canonicalRepoIdentity(wantID))
			}
		}
	}

	// Determine fixed review base SHA
	var baseSHA string
	switch {
	case dispatch.InputDelivery != nil && strings.TrimSpace(dispatch.InputDelivery.HeadSHA) != "":
		targetSHA := strings.ToLower(dispatch.InputDelivery.HeadSHA)
		if !gitops.IsObjectID(targetSHA) {
			return "", "", fmt.Errorf("invalid input delivery commit ID")
		}
		if err := prepareInputDelivery(ctx, dispatch, gitSource, mirrorPath, targetSHA, download); err != nil {
			return "", "", err
		}
		baseSHA = targetSHA

	case strings.TrimSpace(dispatch.BaseSHA) != "":
		want := strings.TrimSpace(dispatch.BaseSHA)
		if _, err := runGitCmd(ctx, gitSource, "cat-file", "-e", want+"^{commit}"); err != nil {
			if mirrorPath != "" && gitSource != mirrorPath {
				_, _ = runGitCmd(ctx, gitSource, "fetch", "--no-tags", mirrorPath, "refs/orbit/deliveries/*:refs/orbit/remote/*")
			}
			if _, err2 := runGitCmd(ctx, gitSource, "cat-file", "-e", want+"^{commit}"); err2 != nil {
				return "", "", fmt.Errorf("base commit %s not found in repo: %w", want, err2)
			}
		}
		baseSHA = want

	default:
		sha, err := runGitCmdTrim(ctx, gitSource, "rev-parse", "--verify", "HEAD^{commit}")
		if err != nil {
			return "", "", fmt.Errorf("resolve HEAD in %s: %w", gitSource, err)
		}
		baseSHA = sha
	}

	if _, err := os.Stat(absWorktree); err == nil {
		frozen := continuesWorktree(dispatch, absWorktree) && dispatch.InputDelivery != nil && !dispatch.InputDelivery.AllowWorktreeDrift
		wtHEAD, err := validateExistingWorktree(ctx, absWorktree, gitSource, baseSHA, dispatch)
		if err != nil && !(frozen && errors.Is(err, errWorktreeSHAMismatch)) {
			return "", "", err
		}
		if !frozen {
			if continuesWorktree(dispatch, absWorktree) {
				if shouldRebaseUnpinnedBase(ctx, absWorktree, gitSource, baseSHA, wtHEAD, dispatch) {
					baseSHA = wtHEAD
				} else if upstreamTip := resolveRepoUpstreamTip(ctx, dispatch); upstreamTip != "" {
					baseSHA = gitops.AdvanceBasePastUpstream(ctx, absWorktree, baseSHA, upstreamTip, wtHEAD)
				}
			}
			return absWorktree, baseSHA, nil
		}
		if err == nil {
			matches, err := worktreeMatchesCommitTree(ctx, absWorktree, gitSource, baseSHA)
			if err != nil {
				return "", "", fmt.Errorf("ERR_WORKTREE_TREE_VERIFY: %w", err)
			}
			if matches {
				return absWorktree, baseSHA, nil
			}
		}
		// Divergent checkpoints and changed files both require a fresh checkout.
		// Leave the previous session's directory untouched.
		fresh := filepath.Join(worktreeRoot, dispatch.TaskID, dispatch.AttemptID)
		absFresh, err := filepath.Abs(protocol.ExpandPath(fresh))
		if err != nil {
			return "", "", fmt.Errorf("resolve fresh worktree path: %w", err)
		}
		if canonicalPath(absFresh) == canonicalPath(absWorktree) {
			absFresh += "-clean"
		}
		absWorktree = absFresh
	} else if !os.IsNotExist(err) {
		return "", "", fmt.Errorf("stat worktree %s: %w", absWorktree, err)
	}

	if err := os.MkdirAll(filepath.Dir(absWorktree), 0o755); err != nil {
		return "", "", fmt.Errorf("mkdir worktree parent: %w", err)
	}
	if _, err := runGitCmd(ctx, gitSource, "worktree", "add", "--detach", absWorktree, baseSHA); err != nil {
		return "", "", fmt.Errorf("git worktree add %s at %s: %w", absWorktree, baseSHA, err)
	}

	return absWorktree, baseSHA, nil
}

func prepareInputDelivery(ctx context.Context, dispatch protocol.AttemptDispatchFrame, gitSource, mirrorPath, targetSHA string, download bundleDownloader) error {
	dlv := dispatch.InputDelivery
	if mirrorPath == "" || gitSource == mirrorPath {
		// Linked worktrees and the source repo share a Git object store. Do not
		// contact the Hub or a partial clone's promisor remote for local objects.
		check := exec.CommandContext(ctx, "git", "-C", gitSource, "cat-file", "-e", targetSHA+"^{commit}")
		check.Env = append(os.Environ(), "GIT_NO_LAZY_FETCH=1")
		err := check.Run()
		if err == nil {
			return nil
		}
		if download == nil || !isHubBundleMirror(dispatch.MirrorBarePath) {
			return fmt.Errorf("input delivery commit %s missing: %w", targetSHA, err)
		}
		pid := hubBundleProjectID(dispatch.MirrorBarePath, dispatch.ProjectID)
		path, cleanup, err := download(ctx, pid, dlv.DeliveryID, inputDeliveryHaves(ctx, gitSource, dispatch))
		if err != nil {
			return err
		}
		defer cleanup()
		mirrorPath = path
	}

	localRef := "refs/orbit/remote/" + dlv.DeliveryID
	refspec := "+" + dlv.GitRef + ":" + localRef
	if _, err := runGitCmd(ctx, gitSource, "fetch", "--no-tags", mirrorPath, refspec); err != nil {
		return fmt.Errorf("fetch input delivery %s: %w", dlv.DeliveryID, err)
	}
	fetched, err := runGitCmdTrim(ctx, gitSource, "rev-parse", "--verify", localRef+"^{commit}")
	if err != nil {
		return fmt.Errorf("verify fetched delivery %s: %w", dlv.DeliveryID, err)
	}
	if fetched != targetSHA {
		return fmt.Errorf("ERR_DELIVERY_SHA_MISMATCH: fetched %s != expected %s", fetched, targetSHA)
	}
	return nil
}

func switchingSessionDirectory(dispatch protocol.AttemptDispatchFrame, path string) bool {
	return dispatch.ProviderSessionID != "" && dispatch.ExpectedSessionCWD != "" &&
		canonicalPath(dispatch.ExpectedSessionCWD) != canonicalPath(path)
}

func continuesWorktree(dispatch protocol.AttemptDispatchFrame, path string) bool {
	return (dispatch.ReuseWorktree || strings.TrimSpace(dispatch.ProviderSessionID) != "") &&
		strings.TrimSpace(dispatch.ExpectedSessionCWD) != "" &&
		canonicalPath(dispatch.ExpectedSessionCWD) == canonicalPath(path)
}

var errWorktreeSHAMismatch = errors.New("ERR_WORKTREE_SHA_MISMATCH")

func validateExistingWorktree(ctx context.Context, absWorktree, gitSource, baseSHA string, dispatch protocol.AttemptDispatchFrame) (string, error) {
	top, err := runGitCmdTrim(ctx, absWorktree, "rev-parse", "--show-toplevel")
	if err != nil {
		return "", fmt.Errorf("ERR_WORKTREE_INVALID: existing path %s is not a valid git worktree: %w", absWorktree, err)
	}
	if canonicalPath(top) != canonicalPath(absWorktree) {
		return "", fmt.Errorf("ERR_WORKTREE_TOPLEVEL_MISMATCH: path %s belongs to parent repo %s", absWorktree, top)
	}

	wtCommonRaw, err := runGitCmdTrim(ctx, absWorktree, "rev-parse", "--git-common-dir")
	if err != nil {
		return "", fmt.Errorf("ERR_WORKTREE_COMMON_DIR: %w", err)
	}
	srcCommonRaw, err := runGitCmdTrim(ctx, gitSource, "rev-parse", "--git-common-dir")
	if err != nil {
		return "", fmt.Errorf("ERR_SOURCE_COMMON_DIR: %w", err)
	}
	wtCommon := resolveGitPath(absWorktree, wtCommonRaw)
	srcCommon := resolveGitPath(gitSource, srcCommonRaw)
	if wtCommon != srcCommon {
		return "", fmt.Errorf("ERR_WORKTREE_REPO_MISMATCH: worktree %s common dir %s != expected repo %s", absWorktree, wtCommon, srcCommon)
	}

	// If both worktree and dispatch carry an origin URL / repoIdentity, ensure no conflict
	// using the shared credential-stripping identity sanitizer (never log raw remote URLs!).
	if wtOrigin, err := runGitCmdTrim(ctx, absWorktree, "remote", "get-url", "origin"); err == nil && wtOrigin != "" {
		normWT := sanitizeOriginRemoteIdentity(wtOrigin)
		if srcOrigin, err := runGitCmdTrim(ctx, gitSource, "remote", "get-url", "origin"); err == nil && srcOrigin != "" {
			normSrc := sanitizeOriginRemoteIdentity(srcOrigin)
			if normWT != normSrc {
				return "", fmt.Errorf("ERR_WORKTREE_IDENTITY_MISMATCH: origin %q != source %q", normWT, normSrc)
			}
		}
		if wantID := strings.TrimSpace(dispatch.RepoIdentity); wantID != "" && !gitops.IsLocalPlaceholderRepoIdentity(wantID) {
			if !gitops.RepoIdentitiesMatch(normWT, wantID) {
				return "", fmt.Errorf("ERR_WORKTREE_IDENTITY_MISMATCH: worktree origin %q != project repoIdentity %q", normWT, canonicalRepoIdentity(wantID))
			}
		}
	}

	wtHEAD, err := runGitCmdTrim(ctx, absWorktree, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return "", fmt.Errorf("ERR_WORKTREE_HEAD_INVALID: %w", err)
	}

	worktreeContinuation := continuesWorktree(dispatch, absWorktree)
	allowDrift := dispatch.InputDelivery == nil || dispatch.InputDelivery.AllowWorktreeDrift
	headMatches := wtHEAD == baseSHA
	if !headMatches && worktreeContinuation && baseSHA != "" {
		isDescendant := isCommitAncestor(ctx, gitSource, baseSHA, wtHEAD)
		isAncestor := isCommitAncestor(ctx, gitSource, wtHEAD, baseSHA)
		headMatches = isDescendant
		if !headMatches && dispatch.InputDelivery != nil {
			headMatches = isAncestor
		}
		// On unpinned continuations, accept user-initiated local history edits (amend, reset, branch switch).
		// Keep strict mismatch when InputDelivery is nil and the source branch merely advanced past wtHEAD.
		if !headMatches && allowDrift && (dispatch.InputDelivery != nil || !isAncestor) {
			headMatches = true
		}
	}
	if !headMatches {
		return wtHEAD, fmt.Errorf("%w: existing worktree %s HEAD=%s does not match expected base=%s", errWorktreeSHAMismatch, absWorktree, wtHEAD, baseSHA)
	}

	if !worktreeContinuation {
		statusOut, err := runGitCmdTrim(ctx, absWorktree, "status", "--porcelain")
		if err != nil {
			return wtHEAD, fmt.Errorf("ERR_WORKTREE_STATUS: %w", err)
		}
		if statusOut != "" {
			return wtHEAD, fmt.Errorf("ERR_WORKTREE_DIRTY: existing worktree %s has uncommitted modifications for a fresh attempt", absWorktree)
		}
	}
	return wtHEAD, nil
}

func commitObjectExists(ctx context.Context, dir, sha string) bool {
	_, err := runGitCmdTrim(ctx, dir, "rev-parse", "--verify", sha+"^{commit}")
	return err == nil
}

// shouldRebaseUnpinnedBase returns true only when an unpinned continuing worktree moved to a
// divergent commit history (e.g. terminal commit --amend or branch switch) unrelated to baseSHA
// or any verified ReviewBaseSHA, while preserving synthetic checkpoint baselines (wtHEAD -> baseSHA).
func shouldRebaseUnpinnedBase(ctx context.Context, absWorktree, gitSource, baseSHA, wtHEAD string, dispatch protocol.AttemptDispatchFrame) bool {
	if wtHEAD == "" || baseSHA == "" || wtHEAD == baseSHA {
		return false
	}
	if !commitObjectExists(ctx, absWorktree, baseSHA) {
		return true
	}
	if isCommitAncestor(ctx, gitSource, baseSHA, wtHEAD) || isCommitAncestor(ctx, gitSource, wtHEAD, baseSHA) {
		return false
	}
	if dispatch.InputDelivery != nil {
		for _, baseline := range []string{dispatch.BaseSHA, dispatch.InputDelivery.ReviewBaseSHA} {
			if gitops.IsObjectID(baseline) && isCommitAncestor(ctx, gitSource, baseline, wtHEAD) {
				return false
			}
		}
	}
	return true
}

func isCommitAncestor(ctx context.Context, dir, ancestor, descendant string) bool {
	_, err := runGitCmd(ctx, dir, "merge-base", "--is-ancestor", ancestor, descendant)
	return err == nil
}

// resolveRepoUpstreamTip resolves the source repo's default branch tip (falling back to HEAD)
// before a turn runs so upstream fast-forwards/rebases don't pollute diffs while preserving
// same-turn ff-merges into RepoPath.
func resolveRepoUpstreamTip(ctx context.Context, dispatch protocol.AttemptDispatchFrame) string {
	repoPath := protocol.ExpandPath(strings.TrimSpace(dispatch.RepoPath))
	if repoPath == "" {
		return ""
	}
	if branch := strings.TrimSpace(dispatch.DefaultBranch); branch != "" && !strings.HasPrefix(branch, "-") {
		if tip, err := runGitCmdTrim(ctx, repoPath, "rev-parse", "--verify", "refs/heads/"+branch+"^{commit}"); err == nil && tip != "" {
			return tip
		}
		if tip, err := runGitCmdTrim(ctx, repoPath, "rev-parse", "--verify", "refs/remotes/origin/"+branch+"^{commit}"); err == nil && tip != "" {
			return tip
		}
	}
	if tip, err := runGitCmdTrim(ctx, repoPath, "rev-parse", "--verify", "HEAD^{commit}"); err == nil {
		return tip
	}
	return ""
}

func canonicalPath(p string) string {
	abs, err := filepath.Abs(p)
	if err != nil {
		return filepath.Clean(p)
	}
	if real, err := filepath.EvalSymlinks(abs); err == nil {
		return filepath.Clean(real)
	}
	return filepath.Clean(abs)
}

func resolveGitPath(baseDir, raw string) string {
	if filepath.IsAbs(raw) {
		return canonicalPath(raw)
	}
	return canonicalPath(filepath.Join(baseDir, raw))
}

func runGitCmd(ctx context.Context, dir string, args ...string) (string, error) {
	return runGitWithEnv(ctx, dir, nil, args...)
}

func runGitWithEnv(ctx context.Context, dir string, env []string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Env = env
	if dir != "" {
		cmd.Dir = dir
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return stdout.String(), nil
}

func canonicalRepoIdentity(raw string) string {
	return gitops.CanonicalRepoIdentity(raw)
}

func sanitizeOriginRemoteIdentity(rawOrigin string) string {
	if sanitized := gitops.SanitizeGitRemoteIdentity(rawOrigin); sanitized != "" {
		return strings.ToLower(sanitized)
	}
	return gitops.CanonicalRepoIdentity(rawOrigin)
}

// observedOriginRepoIdentity returns the canonical remote identity when a local:* placeholder
// project now has a real remote origin configured on worktreePath.
func observedOriginRepoIdentity(ctx context.Context, dispatch protocol.AttemptDispatchFrame, worktreePath string) string {
	if !gitops.IsLocalPlaceholderRepoIdentity(dispatch.RepoIdentity) || strings.TrimSpace(worktreePath) == "" {
		return ""
	}
	rawOrigin, err := runGitCmdTrim(ctx, worktreePath, "remote", "get-url", "origin")
	if err != nil || rawOrigin == "" {
		return ""
	}
	sanitized := gitops.SanitizeGitRemoteIdentity(rawOrigin)
	if sanitized == "" {
		return ""
	}
	obs := strings.ToLower(sanitized)
	if obs == "" || gitops.IsLocalPlaceholderRepoIdentity(obs) || strings.HasPrefix(obs, "folder:") {
		return ""
	}
	return obs
}

func runGitCmdTrim(ctx context.Context, dir string, args ...string) (string, error) {
	out, err := runGitCmd(ctx, dir, args...)
	return strings.TrimSpace(out), err
}

// commitTreeHash resolves the immutable Git tree hash of a commit SHA.
func commitTreeHash(ctx context.Context, gitDir, commitSHA string) (string, error) {
	if strings.TrimSpace(gitDir) == "" || strings.TrimSpace(commitSHA) == "" {
		return "", nil
	}
	return runGitCmdTrim(ctx, gitDir, "rev-parse", "--verify", strings.TrimSpace(commitSHA)+"^{tree}")
}

// worktreeTreeHash computes the canonical Git tree hash of absWorktree's current packable
// working tree (including all untracked non-ignored files, independent of status.showUntrackedFiles)
// via an isolated temporary GIT_INDEX_FILE with zero mutation to the real index or files.
func worktreeTreeHash(ctx context.Context, absWorktree string) (string, error) {
	state, err := snapshotWorktree(ctx, absWorktree)
	return state.tree, err
}

type worktreeSnapshot struct {
	head, tree string
}

func snapshotWorktree(ctx context.Context, dir string) (worktreeSnapshot, error) {
	var state worktreeSnapshot
	if strings.TrimSpace(dir) == "" {
		return state, nil
	}
	tmpDir, err := os.MkdirTemp("", "orbit-tree-*")
	if err != nil {
		return state, fmt.Errorf("create temp index dir: %w", err)
	}
	defer os.RemoveAll(tmpDir)

	env := append(os.Environ(), "GIT_INDEX_FILE="+filepath.Join(tmpDir, "index"))
	// Match PackageCheckpoint: even ignored files stay tracked when present in HEAD.
	state.head, err = runGitCmdTrim(ctx, dir, "rev-parse", "--verify", "-q", "HEAD^{commit}")
	if err != nil {
		// Only an unborn local branch has a valid symbolic HEAD and no ref.
		ref, symErr := runGitCmdTrim(ctx, dir, "symbolic-ref", "-q", "HEAD")
		if symErr != nil || !strings.HasPrefix(ref, "refs/heads/") {
			return state, err
		}
		_, refErr := runGitCmd(ctx, dir, "show-ref", "--verify", "--quiet", ref)
		var exit *exec.ExitError
		if !errors.As(refErr, &exit) || exit.ExitCode() != 1 {
			return state, err
		}
	} else {
		if _, err := runGitWithEnv(ctx, dir, env, "read-tree", state.head); err != nil {
			return state, err
		}
	}
	if _, err := runGitWithEnv(ctx, dir, env, "add", "-A"); err != nil {
		return state, err
	}
	state.tree, err = runGitWithEnv(ctx, dir, env, "write-tree")
	state.tree = strings.TrimSpace(state.tree)
	return state, err
}

// worktreeMatchesCommitTree compares absWorktree's current packable working tree (computed via
// an isolated temporary GIT_INDEX_FILE, zero mutation to real index/files) against commitSHA^{tree} (B14).
func worktreeMatchesCommitTree(ctx context.Context, absWorktree, gitSource, commitSHA string) (bool, error) {
	expectedTree, err := commitTreeHash(ctx, gitSource, commitSHA)
	if err != nil {
		return false, err
	}
	actualTree, err := worktreeTreeHash(ctx, absWorktree)
	if err != nil {
		return false, err
	}
	return actualTree == expectedTree, nil
}

// worktreeStateFingerprint computes the canonical Git tree hash of the working tree
// (including all untracked files regardless of status.showUntrackedFiles), matching commitSHA^{tree}
// produced by PackageCheckpoint.
func worktreeStateFingerprint(ctx context.Context, worktreePath string) (string, error) {
	return worktreeTreeHash(ctx, worktreePath)
}
