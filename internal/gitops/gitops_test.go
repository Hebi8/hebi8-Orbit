package gitops_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/gitops"
	"github.com/Hebi8/hebi8-Orbit/internal/testutil"
)

func runCmd(t *testing.T, dir string, env []string, name string, args ...string) string {
	t.Helper()
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	if env != nil {
		cmd.Env = env
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("cmd %s %v failed: %v\n%s", name, args, err, string(out))
	}
	return strings.TrimSpace(string(out))
}

func testGitEnv() []string {
	return append(os.Environ(),
		"GIT_AUTHOR_NAME=Tester",
		"GIT_AUTHOR_EMAIL=tester@example.com",
		"GIT_COMMITTER_NAME=Tester",
		"GIT_COMMITTER_EMAIL=tester@example.com",
	)
}

func initTestRepo(t *testing.T) (string, string) {
	t.Helper()
	repo := testutil.TempDir(t)
	env := testGitEnv()
	runCmd(t, repo, env, "git", "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("# Demo\nline 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".gitignore"), []byte("ignored.log\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runCmd(t, repo, env, "git", "add", ".")
	runCmd(t, repo, env, "git", "commit", "-m", "initial commit")
	baseSHA := runCmd(t, repo, env, "git", "rev-parse", "HEAD")
	return repo, baseSHA
}

func TestPackageCheckpoint_ZeroPollutionAndDualBaseline(t *testing.T) {
	ctx := context.Background()
	repo, baseSHA := initTestRepo(t)
	mirror := filepath.Join(t.TempDir(), "demo.git")

	if err := os.WriteFile(filepath.Join(repo, "staged.txt"), []byte("staged content\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runCmd(t, repo, nil, "git", "add", "staged.txt")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("# Demo\nline 1\nline 2 dirty\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "untracked.go"), []byte("package demo\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "ignored.log"), []byte("should not enter tree\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	statusBefore := runCmd(t, repo, nil, "git", "status", "--porcelain")

	pkg, err := gitops.PackageCheckpoint(ctx, gitops.PackageOptions{
		RepoDir:    repo,
		DeliveryID: "dlv_01TESTPKG0000000000001",
		TaskID:     "tsk_1",
		AttemptID:  "att_1",
	})
	if err != nil {
		t.Fatalf("PackageCheckpoint failed: %v", err)
	}

	statusAfter := runCmd(t, repo, nil, "git", "status", "--porcelain")
	if statusBefore != statusAfter {
		t.Fatalf("repo git status polluted!\nbefore:\n%s\nafter:\n%s", statusBefore, statusAfter)
	}
	if pkg.ReusedHead {
		t.Fatalf("expected new checkpoint commit for dirty working tree")
	}
	if pkg.ReviewBaseSHA != baseSHA || pkg.CommitParentSHA != baseSHA {
		t.Fatalf("unexpected baselines: review=%s parent=%s expected=%s", pkg.ReviewBaseSHA, pkg.CommitParentSHA, baseSHA)
	}
	if pkg.Manifest.FilesChanged != 3 {
		t.Fatalf("expected 3 changed files, got %d", pkg.Manifest.FilesChanged)
	}

	if err := gitops.PushDeliveryRef(ctx, repo, mirror, pkg.DeliveryID, pkg.HeadSHA); err != nil {
		t.Fatalf("PushDeliveryRef failed: %v", err)
	}
	files, diffText, err := gitops.ComputeMirrorDiff(ctx, mirror, pkg.ReviewBaseSHA, pkg.HeadSHA, "")
	if err != nil {
		t.Fatalf("ComputeMirrorDiff failed: %v", err)
	}
	if len(files) != 3 || !strings.Contains(diffText, "line 2 dirty") || strings.Contains(diffText, "should not enter tree") {
		t.Fatalf("unexpected diff result: files=%+v diff=%s", files, diffText)
	}

	// Commit normally -> working tree clean -> passing ReviewBaseSHA reuses HEAD AND yields non-empty diff
	env := testGitEnv()
	runCmd(t, repo, env, "git", "add", "-A")
	runCmd(t, repo, env, "git", "commit", "-m", "agent committed changes")
	committedHead := runCmd(t, repo, env, "git", "rev-parse", "HEAD")

	pkg2, err := gitops.PackageCheckpoint(ctx, gitops.PackageOptions{
		RepoDir:       repo,
		DeliveryID:    "dlv_01TESTPKG0000000000002",
		ReviewBaseSHA: baseSHA,
	})
	if err != nil {
		t.Fatalf("second PackageCheckpoint failed: %v", err)
	}
	if !pkg2.ReusedHead || pkg2.HeadSHA != committedHead {
		t.Fatalf("expected clean tree to reuse committed HEAD %s, got head=%s reused=%v", committedHead, pkg2.HeadSHA, pkg2.ReusedHead)
	}
	if pkg2.ReviewBaseSHA != baseSHA || pkg2.Manifest.FilesChanged != 3 {
		t.Fatalf("expected dual baseline diff non-empty (3 files), got base=%s files=%d", pkg2.ReviewBaseSHA, pkg2.Manifest.FilesChanged)
	}

	if err := gitops.PushDeliveryRef(ctx, repo, mirror, pkg2.DeliveryID, pkg2.HeadSHA); err != nil {
		t.Fatalf("PushDeliveryRef v2 failed: %v", err)
	}
	files2, diffText2, err := gitops.ComputeMirrorDiff(ctx, mirror, pkg2.ReviewBaseSHA, pkg2.HeadSHA, "README.md")
	if err != nil {
		t.Fatalf("ComputeMirrorDiff single file failed: %v", err)
	}
	if len(files2) != 3 || !strings.Contains(diffText2, "line 2 dirty") || strings.Contains(diffText2, "untracked.go") {
		t.Fatalf("unexpected single-file diff: files=%d diff=%s", len(files2), diffText2)
	}
}

func TestPackageCheckpoint_UnicodePathsAndSubdirectoryInvocation(t *testing.T) {
	ctx := context.Background()
	repo, _ := initTestRepo(t)
	mirror := filepath.Join(t.TempDir(), "mirror.git")
	env := testGitEnv()

	// Create Chinese/non-ASCII path with spaces and glob metacharacters, plus a subdirectory
	subDir := filepath.Join(repo, "设计稿", "子目录")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	origFile := filepath.Join(subDir, "首页 方案[v1].md")
	if err := os.WriteFile(origFile, []byte("line one\nline two\nline three\nline four\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runCmd(t, repo, env, "git", "add", "-A")
	runCmd(t, repo, env, "git", "commit", "-m", "add unicode file")
	baseSHA := runCmd(t, repo, env, "git", "rev-parse", "HEAD")

	// Rename unicode file and edit a line, plus add a root-level dirty file
	renamedFile := filepath.Join(subDir, "首页 方案[v2].md")
	if err := os.Rename(origFile, renamedFile); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(renamedFile, []byte("line one\nline two updated\nline three\nline four\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "根目录变更.txt"), []byte("from root\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Invoke PackageCheckpoint from nested subdirectory -> must package whole repo cleanly!
	pkg, err := gitops.PackageCheckpoint(ctx, gitops.PackageOptions{
		RepoDir:       subDir,
		DeliveryID:    "dlv_01UNICODE000000000001",
		ReviewBaseSHA: baseSHA,
	})
	if err != nil {
		t.Fatalf("PackageCheckpoint from subdir failed: %v", err)
	}
	if pkg.RepoRoot != repo {
		t.Fatalf("expected RepoRoot=%s, got %s", repo, pkg.RepoRoot)
	}
	if pkg.Manifest.FilesChanged != 2 {
		t.Fatalf("expected 2 changed files (renamed unicode + root file), got %d", pkg.Manifest.FilesChanged)
	}

	if err := gitops.PushDeliveryRef(ctx, subDir, mirror, pkg.DeliveryID, pkg.HeadSHA); err != nil {
		t.Fatalf("PushDeliveryRef from subdir failed: %v", err)
	}

	targetRel := "设计稿/子目录/首页 方案[v2].md"
	files, diffText, err := gitops.ComputeMirrorDiff(ctx, mirror, baseSHA, pkg.HeadSHA, targetRel)
	if err != nil {
		t.Fatalf("ComputeMirrorDiff literal unicode path failed: %v", err)
	}
	foundRename := false
	for _, f := range files {
		if f.Path == targetRel && f.Status == "renamed" && f.OldPath == "设计稿/子目录/首页 方案[v1].md" {
			foundRename = true
		}
	}
	if !foundRename {
		t.Fatalf("expected renamed unicode file stat, got %+v", files)
	}
	if !strings.Contains(diffText, "rename from ") || !strings.Contains(diffText, "rename to ") || !strings.Contains(diffText, "line two updated") || strings.Contains(diffText, "from root") {
		t.Fatalf("literal single-file unicode rename diff unexpected:\n%s", diffText)
	}

	// Verify filenames with leading/trailing spaces survive end-to-end without trimming
	spacedFile := " leading space .txt"
	if err := os.WriteFile(filepath.Join(repo, spacedFile), []byte("spaced content\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	pkgSp, err := gitops.PackageCheckpoint(ctx, gitops.PackageOptions{
		RepoDir:       repo,
		DeliveryID:    "dlv_01SPACED000000000001",
		ReviewBaseSHA: baseSHA,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := gitops.PushDeliveryRef(ctx, repo, mirror, pkgSp.DeliveryID, pkgSp.HeadSHA); err != nil {
		t.Fatal(err)
	}
	_, spDiff, err := gitops.ComputeMirrorDiff(ctx, mirror, baseSHA, pkgSp.HeadSHA, spacedFile)
	if err != nil || !strings.Contains(spDiff, "spaced content") {
		t.Fatalf("expected leading/trailing spaced filename diff, err=%v diff=%s", err, spDiff)
	}
}

func TestPackageCheckpoint_AttachmentCollision(t *testing.T) {
	ctx := context.Background()
	repo, _ := initTestRepo(t)

	_, err := gitops.PackageCheckpoint(ctx, gitops.PackageOptions{
		RepoDir:    repo,
		DeliveryID: "dlv_01ATTACHCONFLICT000001",
		Attachments: []gitops.AttachmentInput{
			{LocalPath: filepath.Join(repo, "README.md"), TargetPath: "README.md"},
		},
	})
	if !errors.Is(err, gitops.ErrAttachmentConflict) {
		t.Fatalf("expected ErrAttachmentConflict, got %v", err)
	}

	extFile := filepath.Join(t.TempDir(), "mockup.png")
	if err := os.WriteFile(extFile, []byte("fake-png-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	pkg, err := gitops.PackageCheckpoint(ctx, gitops.PackageOptions{
		RepoDir:    repo,
		DeliveryID: "dlv_01ATTACHOK000000000001",
		Attachments: []gitops.AttachmentInput{
			{LocalPath: extFile, TargetPath: "assets/mockup.png"},
		},
	})
	if err != nil {
		t.Fatalf("expected valid attachment to succeed: %v", err)
	}
	if len(pkg.Blobs) != 1 || len(pkg.Blobs[0].Item.SHA256) != 64 || pkg.Blobs[0].Item.Size != 14 {
		t.Fatalf("unexpected packaged blob metadata: %+v", pkg.Blobs)
	}
}

func TestBareMirror_PreReceiveIdempotencyAndImmutability(t *testing.T) {
	ctx := context.Background()
	repo, sha1 := initTestRepo(t)
	mirror := filepath.Join(t.TempDir(), "mirror.git")
	env := testGitEnv()

	if err := os.WriteFile(filepath.Join(repo, "second.txt"), []byte("v2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runCmd(t, repo, env, "git", "add", "second.txt")
	runCmd(t, repo, env, "git", "commit", "-m", "second commit")
	sha2 := runCmd(t, repo, env, "git", "rev-parse", "HEAD")

	dlvID := "dlv_01PRERECEIVE0000000001"

	if err := gitops.PushDeliveryRef(ctx, repo, mirror, dlvID, sha1); err != nil {
		t.Fatalf("first push failed: %v", err)
	}
	if err := gitops.PushDeliveryRef(ctx, repo, mirror, dlvID, sha1); err != nil {
		t.Fatalf("idempotent same-SHA push failed: %v", err)
	}
	err := gitops.PushDeliveryRef(ctx, repo, mirror, dlvID, sha2)
	if !errors.Is(err, gitops.ErrDeliveryRefConflict) {
		t.Fatalf("expected ErrDeliveryRefConflict on different SHA overwrite, got %v", err)
	}
	delCmd := exec.Command("git", "push", mirror, ":refs/orbit/deliveries/"+dlvID)
	delCmd.Dir = repo
	if out, err := delCmd.CombinedOutput(); err == nil {
		t.Fatalf("expected delete of delivery ref to be rejected, succeeded: %s", string(out))
	}
	branchCmd := exec.Command("git", "push", mirror, "HEAD:refs/heads/main")
	branchCmd.Dir = repo
	if out, err := branchCmd.CombinedOutput(); err == nil {
		t.Fatalf("expected push to refs/heads/main to be rejected, succeeded: %s", string(out))
	}
}

func TestExportFrozenSnapshot_DeterministicIDPermissionsAndRecalibration(t *testing.T) {
	ctx := context.Background()
	repo, _ := initTestRepo(t)
	mirror := filepath.Join(t.TempDir(), "mirror.git")

	artDir := filepath.Join(repo, ".ryugi", "artifacts", "document", "v1-spec")
	if err := os.MkdirAll(filepath.Join(artDir, "assets"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(artDir, "doc.xml"), []byte("<doc><h1 id=\"h1\">Spec</h1></doc>\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(artDir, "assets", "pic.txt"), []byte("asset"), 0o644); err != nil {
		t.Fatal(err)
	}

	pkg1, err := gitops.PackageCheckpoint(ctx, gitops.PackageOptions{
		RepoDir:    repo,
		DeliveryID: "dlv_01SNAPSHOT000000000001",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := gitops.PushDeliveryRef(ctx, repo, mirror, pkg1.DeliveryID, pkg1.HeadSHA); err != nil {
		t.Fatal(err)
	}

	pkg2, err := gitops.PackageCheckpoint(ctx, gitops.PackageOptions{
		RepoDir:    repo,
		DeliveryID: "dlv_01SNAPSHOT000000000002",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := gitops.PushDeliveryRef(ctx, repo, mirror, pkg2.DeliveryID, pkg2.HeadSHA); err != nil {
		t.Fatal(err)
	}

	snapRoot := t.TempDir()
	snap1 := filepath.Join(snapRoot, pkg1.DeliveryID)
	snap2 := filepath.Join(snapRoot, pkg2.DeliveryID)
	t.Cleanup(func() {
		_ = gitops.RemoveFrozenDir(snap1)
		_ = gitops.RemoveFrozenDir(snap2)
	})

	exp1, err := gitops.ExportFrozenSnapshot(ctx, mirror, pkg1.HeadSHA, pkg1.DeliveryID, snap1)
	if err != nil {
		t.Fatalf("ExportFrozenSnapshot v1 failed: %v", err)
	}
	exp2, err := gitops.ExportFrozenSnapshot(ctx, mirror, pkg2.HeadSHA, pkg2.DeliveryID, snap2)
	if err != nil {
		t.Fatalf("ExportFrozenSnapshot v2 failed: %v", err)
	}
	if len(exp1) != 1 || len(exp2) != 1 {
		t.Fatalf("expected 1 artifact in each snapshot, got %d and %d", len(exp1), len(exp2))
	}

	alnum21 := regexp.MustCompile(`^[A-Za-z0-9]{21}$`)
	if !alnum21.MatchString(exp1[0].DerivedArtifactID) || !alnum21.MatchString(exp2[0].DerivedArtifactID) {
		t.Fatalf("derived artifact IDs must be 21 [A-Za-z0-9] chars: %q vs %q", exp1[0].DerivedArtifactID, exp2[0].DerivedArtifactID)
	}
	if exp1[0].DerivedArtifactID == exp2[0].DerivedArtifactID {
		t.Fatalf("two distinct deliveries MUST NOT share the same .artifact-id: %s", exp1[0].DerivedArtifactID)
	}

	// Verify model: source files 0444, <artifactDir> 0755, nested subdirs 0555, <type> 0555, .ryugi/artifacts 0555, .state 0755
	checkPerm := func(p string, want os.FileMode) {
		t.Helper()
		st, err := os.Stat(p)
		if err != nil {
			t.Fatalf("stat %s: %v", p, err)
		}
		if st.Mode().Perm() != want {
			t.Fatalf("%s perm=%04o want=%04o", p, st.Mode().Perm(), want)
		}
	}
	specDir := filepath.Join(snap1, ".ryugi", "artifacts", "document", "v1-spec")
	checkPerm(filepath.Join(specDir, "doc.xml"), 0o444)
	checkPerm(filepath.Join(specDir, ".artifact-id"), 0o444)
	checkPerm(filepath.Join(specDir, "assets"), 0o555)
	checkPerm(filepath.Join(specDir, "assets", "pic.txt"), 0o444)
	checkPerm(specDir, 0o755)
	checkPerm(filepath.Join(snap1, ".ryugi", "artifacts", "document"), 0o555)
	checkPerm(filepath.Join(snap1, ".ryugi", "artifacts"), 0o555)
	checkPerm(filepath.Join(snap1, ".ryugi", "artifacts", ".state"), 0o755)

	// Simulate an older snapshot with 0555 <artifactDir> and verify fast-path ExportFrozenSnapshot recalibrates it to 0755
	if err := os.Chmod(specDir, 0o555); err != nil {
		t.Fatal(err)
	}
	if _, err := gitops.ExportFrozenSnapshot(ctx, mirror, pkg1.HeadSHA, pkg1.DeliveryID, snap1); err != nil {
		t.Fatalf("fast-path recalibration failed: %v", err)
	}
	checkPerm(specDir, 0o755)
	if err := os.WriteFile(filepath.Join(specDir, "comments.json"), []byte(`{"version":1,"threads":[]}`), 0o644); err != nil {
		t.Fatalf("expected writing comments.json inside 0755 artifactDir to succeed: %v", err)
	}
}

func TestPackageCheckpoint_DirtySubmoduleHeadAdvanceAndWorkingTreeEdit(t *testing.T) {
	ctx := context.Background()
	subRepo, _ := initTestRepo(t)
	mainRepo, _ := initTestRepo(t)
	env := testGitEnv()

	runCmd(t, mainRepo, env, "git", "-c", "protocol.file.allow=always", "submodule", "add", subRepo, "deps/sub")
	runCmd(t, mainRepo, env, "git", "commit", "-m", "add submodule")

	subDir := filepath.Join(mainRepo, "deps/sub")

	// Case 1: Submodule HEAD unchanged, but working tree has uncommitted modification -> MUST be rejected!
	if err := os.WriteFile(filepath.Join(subDir, "README.md"), []byte("dirty working tree in submodule\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := gitops.PackageCheckpoint(ctx, gitops.PackageOptions{
		RepoDir:    mainRepo,
		DeliveryID: "dlv_01SUBDIRTYWT00000001",
	})
	if !errors.Is(err, gitops.ErrDirtySubmodule) {
		t.Fatalf("expected ErrDirtySubmodule for uncommitted submodule working tree edit, got %v", err)
	}

	// Case 1b: Even when submodule has status.showUntrackedFiles=no, an untracked file MUST be caught!
	runCmd(t, subDir, env, "git", "checkout", "--", "README.md")
	runCmd(t, subDir, env, "git", "config", "status.showUntrackedFiles", "no")
	if err := os.WriteFile(filepath.Join(subDir, "sneaky_untracked.txt"), []byte("untracked\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err = gitops.PackageCheckpoint(ctx, gitops.PackageOptions{
		RepoDir:    mainRepo,
		DeliveryID: "dlv_01SUBUNTRK00000001",
	})
	if !errors.Is(err, gitops.ErrDirtySubmodule) {
		t.Fatalf("expected ErrDirtySubmodule for untracked file even with status.showUntrackedFiles=no, got %v", err)
	}

	// Case 2: Commit inside submodule so HEAD advances ('+' flag) -> MUST also be rejected!
	runCmd(t, subDir, env, "git", "add", "-A")
	runCmd(t, subDir, env, "git", "commit", "-m", "advance sub head")
	_, err = gitops.PackageCheckpoint(ctx, gitops.PackageOptions{
		RepoDir:    mainRepo,
		DeliveryID: "dlv_01SUBHEADADV00000001",
	})
	if !errors.Is(err, gitops.ErrDirtySubmodule) {
		t.Fatalf("expected ErrDirtySubmodule for advanced submodule HEAD, got %v", err)
	}
}

func TestPackageCheckpoint_UnregisteredNestedGitRepoRejected(t *testing.T) {
	ctx := context.Background()
	mainRepo, _ := initTestRepo(t)
	env := testGitEnv()

	// Create an unregistered nested git repository inside mainRepo (no .gitmodules entry)
	nestedDir := filepath.Join(mainRepo, "vendor", "nested-lib")
	if err := os.MkdirAll(nestedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	runCmd(t, nestedDir, env, "git", "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(nestedDir, "lib.go"), []byte("package lib\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runCmd(t, nestedDir, env, "git", "add", ".")
	runCmd(t, nestedDir, env, "git", "commit", "-m", "nested init")

	_, err := gitops.PackageCheckpoint(ctx, gitops.PackageOptions{
		RepoDir:    mainRepo,
		DeliveryID: "dlv_01NESTEDGIT000000001",
	})
	if !errors.Is(err, gitops.ErrUnregisteredSubmodule) {
		t.Fatalf("expected ErrUnregisteredSubmodule for unregistered nested .git dir, got %v", err)
	}
	if !strings.Contains(err.Error(), "vendor/nested-lib") {
		t.Fatalf("expected error to name offending path vendor/nested-lib, got: %v", err)
	}
}

func TestListSubdirsDefaultsAndStructuredErrors(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip("no home dir")
	}
	realHome, err := filepath.EvalSymlinks(home)
	if err != nil {
		realHome = filepath.Clean(home)
	}

	// Empty path and "~" both resolve cleanly to homePath when allowedRoots is empty
	for _, raw := range []string{"", "~"} {
		out, err := gitops.ListSubdirs(raw, nil, false)
		if err != nil {
			t.Fatalf("ListSubdirs(%q) failed: %v", raw, err)
		}
		if out.Path != realHome || out.HomePath != realHome {
			t.Fatalf("ListSubdirs(%q) got path=%q home=%q want %q", raw, out.Path, out.HomePath, realHome)
		}
	}

	// Restricted allowedRoots outside $HOME:
	root := t.TempDir()
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		realRoot = filepath.Clean(root)
	}
	sub := filepath.Join(root, "alpha")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	filePath := filepath.Join(root, "file.txt")
	if err := os.WriteFile(filePath, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Empty path lands on the first existing allowed root
	out, err := gitops.ListSubdirs("", []string{root}, false)
	if err != nil || out.Path != realRoot || len(out.Entries) != 1 || out.Entries[0].Name != "alpha" {
		t.Fatalf("unexpected restricted ListSubdirs(''): out=%+v err=%v", out, err)
	}

	// Missing directory inside allowedRoot -> ErrDirNotFound (404)
	_, err = gitops.ListSubdirs(filepath.Join(root, "no-such-dir"), []string{root}, false)
	if !errors.Is(err, gitops.ErrDirNotFound) {
		t.Fatalf("expected ErrDirNotFound, got %v", err)
	}
	if code, status := gitops.ClassifyBrowseError(err); code != "ERR_DIR_NOT_FOUND" || status != 404 {
		t.Fatalf("unexpected ClassifyBrowseError for missing dir: code=%q status=%d", code, status)
	}

	// Non-directory file inside allowedRoot -> ErrNotADirectory (400)
	_, err = gitops.ListSubdirs(filePath, []string{root}, false)
	if !errors.Is(err, gitops.ErrNotADirectory) {
		t.Fatalf("expected ErrNotADirectory, got %v", err)
	}
	if code, status := gitops.ClassifyBrowseError(err); code != "ERR_NOT_A_DIRECTORY" || status != 400 {
		t.Fatalf("unexpected ClassifyBrowseError for file: code=%q status=%d", code, status)
	}

	// Path outside allowedRoot (including non-existent path outside root) -> ErrPathOutsideRoot (403)
	for _, outside := range []string{"/etc", "/etc/orbit-nonexistent-xyz"} {
		_, err = gitops.ListSubdirs(outside, []string{root}, false)
		if !errors.Is(err, gitops.ErrPathOutsideRoot) {
			t.Fatalf("expected ErrPathOutsideRoot for %q, got %v", outside, err)
		}
		if code, status := gitops.ClassifyBrowseError(err); code != "ERR_PATH_OUTSIDE_ROOT" || status != 403 {
			t.Fatalf("unexpected ClassifyBrowseError for %q: code=%q status=%d", outside, code, status)
		}
	}
}

func TestBundleHavesOnlyKnownCommitsInPriorityOrder(t *testing.T) {
	repo, base := initTestRepo(t)
	tree := runCmd(t, repo, nil, "git", "rev-parse", "HEAD^{tree}")
	blob := runCmd(t, repo, nil, "git", "rev-parse", "HEAD:README.md")
	ids := []string{"HEAD", "--all", tree, blob, strings.Repeat("f", 40), strings.ToUpper(base), base}
	commits := []string{base}
	for range 17 {
		next := runCmd(t, repo, testGitEnv(), "git", "commit-tree", tree, "-p", commits[len(commits)-1], "-m", "History")
		commits = append(commits, next)
	}
	have := gitops.BundleHaves(t.Context(), repo, append(ids, commits...))
	if !slices.Equal(have, commits[:16]) {
		t.Fatalf("unexpected bundle negotiation order or limit: %v", have)
	}
}

func TestBrowseNativeHomePathsAndParentBoundary(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	root := filepath.Join(home, "work", "docs")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	resolved, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	roots := []string{filepath.Join("~", "work", "docs")}
	for _, raw := range []string{filepath.Join("~", "work", "docs"), filepath.Join("work", "docs"), root} {
		result, err := gitops.ListSubdirs(raw, roots, false)
		if err != nil || result.Path != resolved || result.ParentPath != "" {
			t.Fatalf("native path %q escaped its root: %+v %v", raw, result, err)
		}
	}
	if _, _, err := gitops.ResolveAllowedPath("~", roots); !errors.Is(err, gitops.ErrPathOutsideRoot) {
		t.Fatalf("restricted roots silently allowed home: %v", err)
	}
}

func TestWorktreeDiffModesAndCheckpointSnapshot(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	repo, baseSHA := initTestRepo(t)
	env := testGitEnv()

	// Add a tracked file in an initial commit so we can test renames and tracked-dirty paths cleanly.
	if err := os.WriteFile(filepath.Join(repo, "alpha.txt"), []byte("one\ntwo\nthree\nfour\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runCmd(t, repo, env, "git", "add", "alpha.txt")
	runCmd(t, repo, env, "git", "commit", "-m", "add alpha")
	c1 := runCmd(t, repo, env, "git", "rev-parse", "HEAD")

	indexPath := filepath.Join(repo, ".git", "index")
	bumpMtimeAndReadIndex := func(t *testing.T, rel string) []byte {
		t.Helper()
		future := time.Now().Add(10 * time.Second)
		if err := os.Chtimes(filepath.Join(repo, rel), future, future); err != nil {
			t.Fatal(err)
		}
		raw, err := os.ReadFile(indexPath)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	assertIndexUnchanged := func(t *testing.T, label string, before []byte) {
		t.Helper()
		after, err := os.ReadFile(indexPath)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(before, after) {
			t.Fatalf("%s modified real .git/index bytes!", label)
		}
	}

	// Table-driven check across clean, tracked-dirty, and untracked-dirty states (including mtime bump index-immutability).
	t.Run("clean_fast_path", func(t *testing.T) {
		idxBefore := bumpMtimeAndReadIndex(t, "alpha.txt")
		files, diffText, head, dirty, err := gitops.ComputeWorktreeDiff(ctx, repo, baseSHA, "alpha.txt")
		assertIndexUnchanged(t, "clean ComputeWorktreeDiff", idxBefore)
		if err != nil || dirty || head != c1 || len(files) != 1 || files[0].Path != "alpha.txt" || !strings.Contains(diffText, "+one") {
			t.Fatalf("clean fast path mismatch: files=%+v head=%s dirty=%v err=%v diff=%s", files, head, dirty, err, diffText)
		}
		emptyFiles, _, dirtyEmpty, err := gitops.ComputeWorktreeDiffStats(ctx, repo, c1)
		assertIndexUnchanged(t, "clean ComputeWorktreeDiffStats", idxBefore)
		if err != nil || dirtyEmpty || len(emptyFiles) != 0 {
			t.Fatalf("expected empty clean diff for c1..c1, got files=%+v dirty=%v err=%v", emptyFiles, dirtyEmpty, err)
		}
		snapClean, err := gitops.SnapshotWorktreeCheckpointCommit(ctx, repo, "tsk_clean_1")
		assertIndexUnchanged(t, "clean SnapshotWorktreeCheckpointCommit", idxBefore)
		if err != nil || snapClean != c1 {
			t.Fatalf("clean checkpoint must reuse HEAD %s, got %s err=%v", c1, snapClean, err)
		}
		if gotRef := gitops.ResolveRefCommit(ctx, repo, false, "refs/orbit/checkpoints/tsk_clean_1"); gotRef != c1 {
			t.Fatalf("expected pinned ref %s, got %s", c1, gotRef)
		}
	})

	t.Run("tracked_dirty_fast_path", func(t *testing.T) {
		if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("# Demo\nline 1\ntracked dirty\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		statusBefore := runCmd(t, repo, nil, "git", "status", "--porcelain")
		idxBefore := bumpMtimeAndReadIndex(t, "alpha.txt")
		files, diffText, head, dirty, err := gitops.ComputeWorktreeDiff(ctx, repo, c1, "README.md")
		assertIndexUnchanged(t, "tracked-dirty ComputeWorktreeDiff", idxBefore)
		statusAfter := runCmd(t, repo, append(os.Environ(), "GIT_OPTIONAL_LOCKS=0"), "git", "status", "--porcelain")
		if statusBefore != statusAfter {
			t.Fatalf("tracked-dirty diff polluted git status: before=%q after=%q", statusBefore, statusAfter)
		}
		if err != nil || !dirty || head != c1 || len(files) != 1 || files[0].Path != "README.md" || !strings.Contains(diffText, "+tracked dirty") {
			t.Fatalf("tracked-dirty mismatch: files=%+v dirty=%v err=%v diff=%s", files, dirty, err, diffText)
		}
	})

	t.Run("untracked_dirty_and_rename_zero_pollution", func(t *testing.T) {
		if err := os.Rename(filepath.Join(repo, "alpha.txt"), filepath.Join(repo, "beta 改名.txt")); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repo, "beta 改名.txt"), []byte("one\ntwo edited\nthree\nfour\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repo, "untracked.go"), []byte("package demo\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repo, "ignored.log"), []byte("ignored\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		statusBefore := runCmd(t, repo, nil, "git", "status", "--porcelain")
		idxBefore := bumpMtimeAndReadIndex(t, ".gitignore")
		files, diffText, head, dirty, err := gitops.ComputeWorktreeDiff(ctx, repo, c1, "beta 改名.txt")
		assertIndexUnchanged(t, "untracked-dirty ComputeWorktreeDiff", idxBefore)
		statusAfter := runCmd(t, repo, append(os.Environ(), "GIT_OPTIONAL_LOCKS=0"), "git", "status", "--porcelain")
		if statusBefore != statusAfter {
			t.Fatalf("untracked-dirty diff polluted git status:\nbefore:\n%s\nafter:\n%s", statusBefore, statusAfter)
		}
		if err != nil || !dirty || head != c1 || len(files) != 3 {
			t.Fatalf("unexpected untracked-dirty diff: files=%+v head=%s dirty=%v err=%v", files, head, dirty, err)
		}
		if !strings.Contains(diffText, "rename from alpha.txt") || !strings.Contains(diffText, "+two edited") || strings.Contains(diffText, "package demo") {
			t.Fatalf("unexpected filtered rename patch:\n%s", diffText)
		}
		if _, _, _, _, err := gitops.ComputeWorktreeDiff(ctx, repo, c1, "../escape.txt"); !errors.Is(err, gitops.ErrInvalidPath) {
			t.Fatalf("expected ErrInvalidPath for traversal, got %v", err)
		}

		// Snapshot dirty tree twice -> zero index mutation + deterministic reuse when unchanged
		cp1, err := gitops.SnapshotWorktreeCheckpointCommit(ctx, repo, "tsk_dirty_1")
		assertIndexUnchanged(t, "dirty SnapshotWorktreeCheckpointCommit #1", idxBefore)
		if err != nil || cp1 == "" || cp1 == c1 {
			t.Fatalf("expected synthetic dirty checkpoint != HEAD %s, got %s err=%v", c1, cp1, err)
		}
		cp2, err := gitops.SnapshotWorktreeCheckpointCommit(ctx, repo, "tsk_dirty_1")
		assertIndexUnchanged(t, "dirty SnapshotWorktreeCheckpointCommit #2", idxBefore)
		if err != nil || cp2 != cp1 {
			t.Fatalf("expected idempotent dirty checkpoint reuse %s, got %s err=%v", cp1, cp2, err)
		}
		if runCmd(t, repo, append(os.Environ(), "GIT_OPTIONAL_LOCKS=0"), "git", "status", "--porcelain") != statusBefore {
			t.Fatalf("SnapshotWorktreeCheckpointCommit polluted working tree status")
		}
		if gitops.CommitParentSHA(ctx, repo, false, cp1) != c1 {
			t.Fatalf("expected dirty checkpoint parent=%s, got %s", c1, gitops.CommitParentSHA(ctx, repo, false, cp1))
		}
		// Diff against synthetic dirty checkpoint must be empty (0 files) while tree unchanged.
		postFiles, _, _, err := gitops.ComputeWorktreeDiffStats(ctx, repo, cp1)
		assertIndexUnchanged(t, "post-checkpoint ComputeWorktreeDiffStats", idxBefore)
		if err != nil || len(postFiles) != 0 {
			t.Fatalf("expected 0 diff against matching dirty checkpoint, got %+v err=%v", postFiles, err)
		}
	})
}

func TestResolveWorktreeTotalBaseAndAdvanceBasePastUpstream(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	env := testGitEnv()

	mainRepo, m0 := initTestRepo(t)
	// Create a linked worktree branching from m0.
	wtDir := filepath.Join(t.TempDir(), "wt-task")
	runCmd(t, mainRepo, env, "git", "worktree", "add", "--detach", wtDir, m0)

	// Advance main branch upstream: m0 -> m1 -> m2.
	if err := os.WriteFile(filepath.Join(mainRepo, "upstream.txt"), []byte("u1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runCmd(t, mainRepo, env, "git", "add", "upstream.txt")
	runCmd(t, mainRepo, env, "git", "commit", "-m", "upstream 1")
	m1 := runCmd(t, mainRepo, env, "git", "rev-parse", "HEAD")

	if err := os.WriteFile(filepath.Join(mainRepo, "upstream.txt"), []byte("u1\nu2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runCmd(t, mainRepo, env, "git", "add", "upstream.txt")
	runCmd(t, mainRepo, env, "git", "commit", "-m", "upstream 2")
	m2 := runCmd(t, mainRepo, env, "git", "rev-parse", "HEAD")

	// Task commits c1 on top of m0.
	if err := os.WriteFile(filepath.Join(wtDir, "task.go"), []byte("package task\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runCmd(t, wtDir, env, "git", "add", "task.go")
	runCmd(t, wtDir, env, "git", "commit", "-m", "task c1")
	c1 := runCmd(t, wtDir, env, "git", "rev-parse", "HEAD")

	// Rebase task worktree onto m2 -> c1Rebased (parent = m2).
	runCmd(t, wtDir, env, "git", "rebase", m2)
	c1Rebased := runCmd(t, wtDir, env, "git", "rev-parse", "HEAD")

	// Also build an empty ff-only branch at m2 and a same-turn ff-merge commit on a second worktree.
	ffRepo, f0 := initTestRepo(t)
	ffWT := filepath.Join(t.TempDir(), "wt-ff")
	runCmd(t, ffRepo, env, "git", "worktree", "add", "--detach", ffWT, f0)
	if err := os.WriteFile(filepath.Join(ffWT, "feat.go"), []byte("package feat\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runCmd(t, ffWT, env, "git", "add", "feat.go")
	runCmd(t, ffWT, env, "git", "commit", "-m", "feat commit")
	featCommit := runCmd(t, ffWT, env, "git", "rev-parse", "HEAD")
	// Simulate ff-merging task's own commit into defaultBranch main.
	runCmd(t, ffRepo, env, "git", "merge", "--ff-only", featCommit)

	// Rebase onto upstream U, produce confirmed delivery base U, then ff-merge A' into defaultBranch main.
	rbRepo, rbM0 := initTestRepo(t)
	rbWT := filepath.Join(t.TempDir(), "wt-rb-ff")
	runCmd(t, rbRepo, env, "git", "worktree", "add", "--detach", rbWT, rbM0)
	if err := os.WriteFile(filepath.Join(rbRepo, "upstream_rb.txt"), []byte("u\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runCmd(t, rbRepo, env, "git", "add", "upstream_rb.txt")
	runCmd(t, rbRepo, env, "git", "commit", "-m", "upstream U")
	rbU := runCmd(t, rbRepo, env, "git", "rev-parse", "HEAD")
	if err := os.WriteFile(filepath.Join(rbWT, "task_rb.go"), []byte("package rb\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runCmd(t, rbWT, env, "git", "add", "task_rb.go")
	runCmd(t, rbWT, env, "git", "commit", "-m", "task A")
	runCmd(t, rbWT, env, "git", "rebase", rbU)
	rbAPrime := runCmd(t, rbWT, env, "git", "rev-parse", "HEAD")
	runCmd(t, rbRepo, env, "git", "merge", "--ff-only", rbAPrime)
	// Dirty snapshot on top of rbAPrime (simulating PackageCheckpoint while dirty files remain after ff-merge)
	if err := os.WriteFile(filepath.Join(rbWT, "dirty_after_ff.txt"), []byte("dirty\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	rbDirtySnap, err := gitops.SnapshotWorktreeRefCommit(ctx, rbWT, "refs/orbit/local/dlv_dirty_ff", "orbit checkpoint: delivery=dlv_dirty_ff task=tsk_rb")
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name string
		got  string
		want string
	}{
		{
			name: "ResolveTotalBase_advances_past_upstream_rebase",
			got:  gitops.ResolveWorktreeTotalBaseSHA(ctx, wtDir, "main", m0, nil),
			want: m2,
		},
		{
			name: "ResolveTotalBase_empty_initial_uses_merge_base",
			got:  gitops.ResolveWorktreeTotalBaseSHA(ctx, wtDir, "main", "", nil),
			want: m2,
		},
		{
			name: "ResolveTotalBase_preserves_diff_when_own_commit_ff_merged_to_main",
			got:  gitops.ResolveWorktreeTotalBaseSHA(ctx, ffWT, "main", f0, map[string]bool{featCommit: true}),
			want: f0,
		},
		{
			name: "ResolveTotalBase_rebase_then_ff_merge_keeps_confirmed_upstream_base_U",
			got:  gitops.ResolveWorktreeTotalBaseSHA(ctx, rbWT, "main", rbM0, map[string]bool{rbAPrime: true}, rbM0, rbU),
			want: rbU,
		},
		{
			name: "ResolveTotalBase_dirty_snapshot_after_ff_merge_preserves_committed_parent_diff",
			got:  gitops.ResolveWorktreeTotalBaseSHA(ctx, rbWT, "main", rbM0, map[string]bool{rbDirtySnap: true}, rbM0, rbU),
			want: rbU,
		},
		{
			name: "AdvanceBasePastUpstream_rebase_onto_m2",
			got:  gitops.AdvanceBasePastUpstream(ctx, wtDir, m0, m2, c1Rebased),
			want: m2,
		},
		{
			name: "AdvanceBasePastUpstream_empty_ff_onto_m2",
			got:  gitops.AdvanceBasePastUpstream(ctx, wtDir, m0, m2, m2),
			want: m2,
		},
		{
			name: "AdvanceBasePastUpstream_same_turn_ff_merge_preserved_with_pre_turn_tip",
			got:  gitops.AdvanceBasePastUpstream(ctx, ffWT, f0, f0, featCommit),
			want: f0,
		},
		{
			name: "AdvanceBasePastUpstream_no_upstream_advance_keeps_base",
			got:  gitops.AdvanceBasePastUpstream(ctx, wtDir, m0, m0, c1),
			want: m0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.got != tc.want {
				t.Fatalf("%s: got %s, want %s", tc.name, tc.got, tc.want)
			}
		})
	}

	if !gitops.IsCommitAncestor(ctx, wtDir, false, m0, m1) || !gitops.IsCommitAncestor(ctx, wtDir, false, m2, c1Rebased) {
		t.Fatalf("expected IsCommitAncestor true for m0->m1 and m2->c1Rebased")
	}
	if gitops.IsCommitAncestor(ctx, wtDir, false, c1Rebased, m2) {
		t.Fatalf("expected IsCommitAncestor false for descendant->ancestor")
	}
}

func TestExportFrozenSnapshot_EarlyExtractErrorDoesNotDeadlock(t *testing.T) {
	t.Parallel()
	mirror := filepath.Join(t.TempDir(), "oversize.git")
	env := testGitEnv()
	runCmd(t, filepath.Dir(mirror), env, "git", "init", "--bare", mirror)

	hashBlob := func(data []byte) string {
		t.Helper()
		cmd := exec.Command("git", "--git-dir", mirror, "hash-object", "-w", "--stdin")
		cmd.Env = env
		cmd.Stdin = bytes.NewReader(data)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git hash-object failed: %v\n%s", err, string(out))
		}
		return strings.TrimSpace(string(out))
	}

	smallSHA := hashBlob([]byte("small\n"))
	// Exceed typical 64 KiB OS pipe capacity so git archive blocks writing if stdout stays unread.
	bigSHA := hashBlob(bytes.Repeat([]byte("A"), 512*1024))

	tooLongName := "000_" + strings.Repeat("a", 280) + ".txt"
	treeSpec := "100644 blob " + smallSHA + "\t" + tooLongName + "\n" +
		"100644 blob " + bigSHA + "\tzzzz_payload.bin\n"
	mkTree := exec.Command("git", "--git-dir", mirror, "mktree")
	mkTree.Env = env
	mkTree.Stdin = strings.NewReader(treeSpec)
	treeOut, err := mkTree.CombinedOutput()
	if err != nil {
		t.Fatalf("git mktree failed: %v\n%s", err, string(treeOut))
	}
	treeSHA := strings.TrimSpace(string(treeOut))
	commitSHA := runCmd(t, mirror, env, "git", "--git-dir", mirror, "commit-tree", treeSHA, "-m", "oversize tar entry")

	snapDir := filepath.Join(t.TempDir(), "snap")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	start := time.Now()
	_, err = gitops.ExportFrozenSnapshot(ctx, mirror, commitSHA, "dlv_01DEADLOCK0000000001", snapDir)
	elapsed := time.Since(start)
	if err == nil {
		t.Fatalf("expected ExportFrozenSnapshot to fail on >NAME_MAX tar entry")
	}
	if errors.Is(err, context.DeadlineExceeded) || elapsed > 3*time.Second {
		t.Fatalf("ExportFrozenSnapshot deadlocked on early tar extract error (elapsed=%v): %v", elapsed, err)
	}
	if !strings.Contains(err.Error(), "extract snapshot tar") {
		t.Fatalf("expected original extractTarSafe error, got: %v", err)
	}
	if _, statErr := os.Stat(snapDir); !os.IsNotExist(statErr) {
		t.Fatalf("expected target snapshot dir %s to remain absent after failed export", snapDir)
	}
}
