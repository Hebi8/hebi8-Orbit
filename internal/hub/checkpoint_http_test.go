package hub_test

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Hebi8/hebi8-Orbit/internal/gitops"
	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

func runGitTest(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Tester",
		"GIT_AUTHOR_EMAIL=tester@example.com",
		"GIT_COMMITTER_NAME=Tester",
		"GIT_COMMITTER_EMAIL=tester@example.com",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v failed in %s: %v\n%s", args, dir, err, string(out))
	}
	return strings.TrimSpace(string(out))
}

func TestLiveWorktreeTaskReviewCheckpointAndChildNetDiffHTTP(t *testing.T) {
	t.Parallel()
	_, st, ts, _ := setupSubsessionHub(t)
	ctx := context.Background()

	// Initialize a real local git repository + two isolated worktrees (main task + child task).
	proj, err := st.GetProject(ctx, "demo-app")
	if err != nil {
		t.Fatal(err)
	}
	repoPath := proj.Anchors["primary-dev"].RepoPath
	runGitTest(t, repoPath, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(repoPath, "app.go"), []byte("package app\n\nfunc Hello() string { return \"v0\" }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, repoPath, "add", ".")
	runGitTest(t, repoPath, "commit", "-m", "init repo")
	baseSHA := runGitTest(t, repoPath, "rev-parse", "HEAD")

	mainWT := filepath.Join(t.TempDir(), "wt-main")
	childWT := filepath.Join(t.TempDir(), "wt-child")
	runGitTest(t, repoPath, "worktree", "add", "--detach", mainWT, baseSHA)
	runGitTest(t, repoPath, "worktree", "add", "--detach", childWT, baseSHA)

	// 1. Create main task & bind its attempt to mainWT (zero deliveries yet!).
	created, err := st.CreateTask(ctx, store.CreateTaskParams{
		ProjectID:     "demo-app",
		Title:         "Live Review Main Task",
		Goal:          "Implement step 1 and step 2",
		MachineID:     "hub-node",
		Adapter:       protocol.AdapterAgy,
		WorktreePath:  mainWT,
		BaseSHA:       baseSHA,
		CreateAttempt: true,
		LeaseTTLMs:    60000,
	})
	if err != nil {
		t.Fatal(err)
	}
	mainTaskID := created.Task.TaskID

	// Make Step 1 live edits: 1 uncommitted tracked modification + 1 untracked file (no commits, no deliveries!).
	if err := os.WriteFile(filepath.Join(mainWT, "app.go"), []byte("package app\n\nfunc Hello() string { return \"step1\" }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mainWT, "step1.txt"), []byte("new untracked file\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Timeline immediately reports live worktree CodeReview summary.
	resp, body := doJSONReq(t, http.MethodGet, ts.URL+"/api/tasks/"+mainTaskID+"/timeline", nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET timeline failed (%d): %s", resp.StatusCode, string(body))
	}
	var tl protocol.TaskTimelineResponse
	_ = json.Unmarshal(body, &tl)
	if tl.CodeReview == nil || !tl.CodeReview.Available || tl.CodeReview.Source != "worktree" || !tl.CodeReview.Dirty ||
		tl.CodeReview.StepFilesChanged != 2 || tl.CodeReview.TotalFilesChanged != 2 || tl.CodeReview.IsCheckpointed {
		t.Fatalf("unexpected live timeline CodeReview: %+v", tl.CodeReview)
	}

	// GET /review & /review/diff reflect live tracked+untracked files; bad path returns 400 ERR_INVALID_FILE_PATH.
	resp, body = doJSONReq(t, http.MethodGet, ts.URL+"/api/tasks/"+mainTaskID+"/review", nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET review failed (%d): %s", resp.StatusCode, string(body))
	}
	var rev1 protocol.TaskCodeReviewResponse
	_ = json.Unmarshal(body, &rev1)
	if rev1.Scope != "step" || !rev1.Dirty || len(rev1.DiffFiles) != 2 {
		t.Fatalf("unexpected Step 1 review response: %+v", rev1)
	}
	resp, body = doJSONReq(t, http.MethodGet, ts.URL+"/api/tasks/"+mainTaskID+"/review/diff?file=step1.txt", nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET review/diff failed (%d): %s", resp.StatusCode, string(body))
	}
	var diff1 protocol.TaskCodeDiffResponse
	_ = json.Unmarshal(body, &diff1)
	if !strings.Contains(diff1.DiffText, "+new untracked file") || len(diff1.Files) != 2 {
		t.Fatalf("unexpected Step 1 diff response: %+v", diff1)
	}
	resp, body = doJSONReq(t, http.MethodGet, ts.URL+"/api/tasks/"+mainTaskID+"/review/diff?file=../secret", nil, nil)
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(string(body), "ERR_INVALID_FILE_PATH") {
		t.Fatalf("expected 400 ERR_INVALID_FILE_PATH, got %d: %s", resp.StatusCode, string(body))
	}

	// 2. Task review annotation validation + side-effect guards:
	//    - Wrong projectId MUST fail 400 BEFORE creating any anchor delivery!
	//    - Passing source="ryugi" MUST be pinned to diff_drawer so it remains visible in GET /review!
	//    - Valid request on 0-delivery live worktree creates anchor delivery & persists annotation.
	resp, body = doJSONReq(t, http.MethodPost, ts.URL+"/api/tasks/"+mainTaskID+"/review/annotations", protocol.CreateAnnotationRequest{
		ProjectID: "wrong-proj",
		Anchor:    protocol.AnnotationAnchor{Path: "step1.txt", Side: "new", StartLine: 1, EndLine: 1},
		Body:      "Must reject before creating delivery",
	}, nil)
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(string(body), "ERR_OWNERSHIP_MISMATCH") {
		t.Fatalf("expected 400 ERR_OWNERSHIP_MISMATCH, got %d: %s", resp.StatusCode, string(body))
	}
	var dlvCountAfterReject int
	_ = st.ReadDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM deliveries WHERE task_id = ?`, mainTaskID).Scan(&dlvCountAfterReject)
	if dlvCountAfterReject != 0 {
		t.Fatalf("wrong projectId illegally created %d deliveries before rejecting", dlvCountAfterReject)
	}

	resp, body = doJSONReq(t, http.MethodPost, ts.URL+"/api/tasks/"+mainTaskID+"/review/annotations", protocol.CreateAnnotationRequest{
		Source: protocol.AnnotationSourceRyugi,
		Anchor: protocol.AnnotationAnchor{Path: "step1.txt", Side: "new", StartLine: 1, EndLine: 1},
		Body:   "Add doc header",
	}, nil)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST review/annotations failed (%d): %s", resp.StatusCode, string(body))
	}
	var annResp protocol.CreateAnnotationResponse
	_ = json.Unmarshal(body, &annResp)
	if !annResp.Created || annResp.Annotation.DeliveryID == "" || annResp.Annotation.Source != protocol.AnnotationSourceDiffDrawer {
		t.Fatalf("expected diff_drawer annotation with anchor delivery, got: %+v", annResp)
	}

	// 3. Step 1 -> Checkpoint (dirty snapshot!) -> keeps Step 1 files calmly visible & undoable -> idempotent 2nd call -> Undo -> Checkpoint again.
	resp, body = doJSONReq(t, http.MethodPost, ts.URL+"/api/tasks/"+mainTaskID+"/review/checkpoint", nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST checkpoint failed (%d): %s", resp.StatusCode, string(body))
	}
	var cp1 protocol.TaskCheckpointResponse
	_ = json.Unmarshal(body, &cp1)
	if cp1.CheckpointSHA == "" || !cp1.IsCheckpointed || !cp1.CanUndoCheckpoint || cp1.Summary.StepFilesChanged != 2 {
		t.Fatalf("unexpected checkpoint 1 response: %+v", cp1)
	}
	// Idempotent re-checkpoint returns exact same SHA.
	resp, body = doJSONReq(t, http.MethodPost, ts.URL+"/api/tasks/"+mainTaskID+"/review/checkpoint", nil, nil)
	var cp1Dup protocol.TaskCheckpointResponse
	_ = json.Unmarshal(body, &cp1Dup)
	if resp.StatusCode != http.StatusOK || cp1Dup.CheckpointSHA != cp1.CheckpointSHA || !cp1Dup.CanUndoCheckpoint {
		t.Fatalf("unexpected idempotent checkpoint response (%d): %+v", resp.StatusCode, cp1Dup)
	}
	// Undo before sending follow-up succeeds cleanly.
	resp, body = doJSONReq(t, http.MethodPost, ts.URL+"/api/tasks/"+mainTaskID+"/review/uncheckpoint", nil, nil)
	var uncp1 protocol.TaskCheckpointResponse
	_ = json.Unmarshal(body, &uncp1)
	if resp.StatusCode != http.StatusOK || uncp1.IsCheckpointed || uncp1.CanUndoCheckpoint || uncp1.CheckpointSHA != "" {
		t.Fatalf("unexpected uncheckpoint response (%d): %+v", resp.StatusCode, uncp1)
	}

	// Checkpoint again, enqueue a follow-up, withdraw it -> uncheckpoint MUST return 409 ERR_CHECKPOINT_LOCKED!
	resp, body = doJSONReq(t, http.MethodPost, ts.URL+"/api/tasks/"+mainTaskID+"/review/checkpoint", nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("re-checkpoint failed (%d): %s", resp.StatusCode, string(body))
	}
	var cp1Locked protocol.TaskCheckpointResponse
	_ = json.Unmarshal(body, &cp1Locked)
	subRes, err := st.SubmitFollowupAtomic(ctx, store.SubmitFollowupParams{
		TaskID:           mainTaskID,
		Body:             "Proceed to Step 2",
		Mode:             protocol.FollowupModeQueue,
		MachineID:        "hub-node",
		Adapter:          protocol.AdapterAgy,
		AnchorCapability: "primary-dev",
		ActorKind:        protocol.ActorHuman,
		ActorID:          "human",
	})
	if err != nil || subRes.PendingInput == nil {
		t.Fatalf("expected queued input after checkpoint, got %+v err=%v", subRes, err)
	}
	if _, err := st.DeletePendingInput(ctx, mainTaskID, subRes.PendingInput.InputID, "human"); err != nil {
		t.Fatal(err)
	}
	resp, body = doJSONReq(t, http.MethodPost, ts.URL+"/api/tasks/"+mainTaskID+"/review/uncheckpoint", nil, nil)
	if resp.StatusCode != http.StatusConflict || !strings.Contains(string(body), "ERR_CHECKPOINT_LOCKED") {
		t.Fatalf("expected 409 ERR_CHECKPOINT_LOCKED after withdrawn followup, got %d: %s", resp.StatusCode, string(body))
	}

	// 4. Step 2 edits (commit step1 + add step2.go) -> scope=step shows ONLY step2.go while scope=total shows all 3 files!
	runGitTest(t, mainWT, "add", "-A")
	runGitTest(t, mainWT, "commit", "-m", "commit step 1")
	if err := os.WriteFile(filepath.Join(mainWT, "step2.go"), []byte("package app\n\nfunc Step2() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	resp, body = doJSONReq(t, http.MethodGet, ts.URL+"/api/tasks/"+mainTaskID+"/review?scope=step", nil, nil)
	var revStep2 protocol.TaskCodeReviewResponse
	_ = json.Unmarshal(body, &revStep2)
	if resp.StatusCode != http.StatusOK || !revStep2.Summary.HasPriorCheckpoint || revStep2.Summary.IsCheckpointed ||
		revStep2.Summary.StepFilesChanged != 1 || revStep2.Summary.TotalFilesChanged != 3 ||
		len(revStep2.DiffFiles) != 1 || revStep2.DiffFiles[0].Path != "step2.go" || len(revStep2.Annotations) != 1 {
		t.Fatalf("unexpected Step 2 incremental review: %+v", revStep2)
	}

	resp, body = doJSONReq(t, http.MethodGet, ts.URL+"/api/tasks/"+mainTaskID+"/review?scope=total", nil, nil)
	var revTotal protocol.TaskCodeReviewResponse
	_ = json.Unmarshal(body, &revTotal)
	if resp.StatusCode != http.StatusOK || revTotal.Scope != "total" || len(revTotal.DiffFiles) != 3 {
		t.Fatalf("unexpected Step 2 total review: %+v", revTotal)
	}

	// Checkpoint Step 2 -> undo Step 2 restores Step 1 checkpoint anchor & survives aggressive git gc --prune=now!
	resp, body = doJSONReq(t, http.MethodPost, ts.URL+"/api/tasks/"+mainTaskID+"/review/checkpoint", nil, nil)
	var cp2 protocol.TaskCheckpointResponse
	_ = json.Unmarshal(body, &cp2)
	if resp.StatusCode != http.StatusOK || !cp2.IsCheckpointed || !cp2.CanUndoCheckpoint ||
		!cp2.Summary.HasPriorCheckpoint || cp2.Summary.StepFilesChanged != 1 {
		t.Fatalf("unexpected Step 2 checkpoint: %+v", cp2)
	}
	resp, body = doJSONReq(t, http.MethodPost, ts.URL+"/api/tasks/"+mainTaskID+"/review/uncheckpoint", nil, nil)
	var uncp2 protocol.TaskCheckpointResponse
	_ = json.Unmarshal(body, &uncp2)
	if resp.StatusCode != http.StatusOK || uncp2.CheckpointSHA != cp1Locked.CheckpointSHA || uncp2.IsCheckpointed ||
		!uncp2.Summary.HasPriorCheckpoint || uncp2.Summary.StepFilesChanged != 1 {
		t.Fatalf("unexpected Step 2 uncheckpoint restore: %+v (want cp=%s)", uncp2, cp1Locked.CheckpointSHA)
	}
	runGitTest(t, mainWT, "gc", "--prune=now")
	resp, body = doJSONReq(t, http.MethodGet, ts.URL+"/api/tasks/"+mainTaskID+"/review?scope=step", nil, nil)
	var revAfterGC protocol.TaskCodeReviewResponse
	_ = json.Unmarshal(body, &revAfterGC)
	if resp.StatusCode != http.StatusOK || !revAfterGC.Summary.HasPriorCheckpoint || revAfterGC.Summary.StepFilesChanged != 1 ||
		len(revAfterGC.DiffFiles) != 1 || revAfterGC.DiffFiles[0].Path != "step2.go" {
		t.Fatalf("restored dirty checkpoint lost after git gc --prune=now: (%d) %+v", resp.StatusCode, revAfterGC)
	}

	// Clean checkpoint invalidated by commit --amend MUST NOT falsely report deleted prior commit in Step!
	runGitTest(t, mainWT, "add", "-A")
	runGitTest(t, mainWT, "commit", "-m", "clean step 2 commit")
	resp, body = doJSONReq(t, http.MethodPost, ts.URL+"/api/tasks/"+mainTaskID+"/review/checkpoint", nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("clean checkpoint failed (%d): %s", resp.StatusCode, string(body))
	}
	// Amend clean commit to a sibling commit replacing step2.go with step2_amended.go.
	if err := os.Remove(filepath.Join(mainWT, "step2.go")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mainWT, "step2_amended.go"), []byte("package app\n\nfunc Step2Amended() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, mainWT, "add", "-A")
	runGitTest(t, mainWT, "commit", "--amend", "-m", "amended sibling step 2")
	resp, body = doJSONReq(t, http.MethodGet, ts.URL+"/api/tasks/"+mainTaskID+"/review?scope=step", nil, nil)
	var revAmended protocol.TaskCodeReviewResponse
	_ = json.Unmarshal(body, &revAmended)
	if resp.StatusCode != http.StatusOK || revAmended.Summary.HasPriorCheckpoint || revAmended.Summary.StepFilesChanged != 3 {
		t.Fatalf("expected amended clean checkpoint invalidated (falling back to totalBase with 3 files), got (%d): %+v", resp.StatusCode, revAmended)
	}
	for _, f := range revAmended.DiffFiles {
		if f.Path == "step2.go" && f.Status == "deleted" {
			t.Fatalf("invalidated clean checkpoint leaked deleted step2.go into Step diff: %+v", revAmended.DiffFiles)
		}
	}

	// 5. Child session live worktree net diff across ListChildTasks, parent tl.Children, and child /review default scope=total.
	childCreated, err := st.CreateTask(ctx, store.CreateTaskParams{
		ProjectID:     "demo-app",
		ParentTaskID:  mainTaskID,
		DelegatedRole: "worker",
		Title:         "Child Worker",
		Goal:          "Multi-round child changes",
		MachineID:     "hub-node",
		Adapter:       protocol.AdapterAgy,
		WorktreePath:  childWT,
		BaseSHA:       baseSHA,
		CreateAttempt: true,
		LeaseTTLMs:    60000,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Round 1 committed + Round 2 uncommitted edit in childWT -> live net diff = 2 files!
	if err := os.WriteFile(filepath.Join(childWT, "child1.go"), []byte("package app\n// r1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, childWT, "add", "child1.go")
	runGitTest(t, childWT, "commit", "-m", "child r1")
	if err := os.WriteFile(filepath.Join(childWT, "child2.go"), []byte("package app\n// r2\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	resp, body = doJSONReq(t, http.MethodGet, ts.URL+"/api/tasks/"+mainTaskID+"/children", nil, nil)
	var listKids protocol.ListChildrenResponse
	_ = json.Unmarshal(body, &listKids)
	if resp.StatusCode != http.StatusOK || len(listKids.Children) != 1 || listKids.Children[0].FilesChanged != 2 || listKids.Children[0].Insertions != 4 {
		t.Fatalf("expected child live net diff (2 files, +4), got (%d): %+v", resp.StatusCode, listKids.Children)
	}
	resp, body = doJSONReq(t, http.MethodGet, ts.URL+"/api/tasks/"+childCreated.Task.TaskID+"/review", nil, nil)
	var childRev protocol.TaskCodeReviewResponse
	_ = json.Unmarshal(body, &childRev)
	if resp.StatusCode != http.StatusOK || childRev.Scope != "total" || childRev.Summary.HasPriorCheckpoint || len(childRev.DiffFiles) != 2 {
		t.Fatalf("unexpected child review response (%d): %+v", resp.StatusCode, childRev)
	}

	// 6. Local worktree failure MUST NOT silently fall back to stale mirror;
	//    only when local worktree is absent from disk does mirror fallback activate.
	//    Also verify timeline explicitly returns codeReview.available=false when live worktree reverts to 0 changes.
	headMain := runGitTest(t, mainWT, "rev-parse", "HEAD")
	if err := gitops.PushDeliveryRef(ctx, mainWT, proj.MirrorBarePath, "dlv_mirror_fallback_1", headMain); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateManualImportDelivery(ctx, store.ManualImportParams{
		DeliveryID:      "dlv_mirror_fallback_1",
		ProjectID:       "demo-app",
		TaskID:          mainTaskID,
		Summary:         "Mirror fallback delivery",
		SourceMachineID: "hub-node",
		BaseSHA:         baseSHA,
		HeadSHA:         headMain,
		GitRef:          "refs/orbit/deliveries/dlv_mirror_fallback_1",
		Kind:            protocol.DeliveryCodeDiff,
		ActorID:         "human",
	}); err != nil {
		t.Fatal(err)
	}

	// Corrupt worktree HEAD while directory still exists -> GET /review MUST return 500, NOT stale mirror 200!
	wtGitDir := runGitTest(t, mainWT, "rev-parse", "--git-dir")
	if !filepath.IsAbs(wtGitDir) {
		wtGitDir = filepath.Join(mainWT, wtGitDir)
	}
	wtHeadPath := filepath.Join(wtGitDir, "HEAD")
	origHeadBytes, err := os.ReadFile(wtHeadPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(wtHeadPath, []byte("corrupt-ref\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	resp, body = doJSONReq(t, http.MethodGet, ts.URL+"/api/tasks/"+mainTaskID+"/review?scope=total", nil, nil)
	if resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("broken local worktree must return 500 instead of stale mirror fallback, got %d: %s", resp.StatusCode, string(body))
	}
	if err := os.WriteFile(wtHeadPath, origHeadBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	// Missing .git inside an existing local worktree directory MUST fail with 500 instead of falling back to mirror.
	dotGitPath := filepath.Join(mainWT, ".git")
	dotGitMoved := filepath.Join(t.TempDir(), "moved-dot-git")
	if err := os.Rename(dotGitPath, dotGitMoved); err != nil {
		t.Fatal(err)
	}
	resp, body = doJSONReq(t, http.MethodGet, ts.URL+"/api/tasks/"+mainTaskID+"/review?scope=total", nil, nil)
	if resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("existing local worktree dir without .git must return 500 instead of mirror fallback, got %d: %s", resp.StatusCode, string(body))
	}
	resp, body = doJSONReq(t, http.MethodPost, ts.URL+"/api/tasks/"+mainTaskID+"/review/checkpoint", nil, nil)
	if resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("checkpoint on existing local worktree dir without .git must return 500, got %d: %s", resp.StatusCode, string(body))
	}
	if err := os.Rename(dotGitMoved, dotGitPath); err != nil {
		t.Fatal(err)
	}

	// Reset worktree cleanly back to baseSHA -> timeline MUST explicitly return codeReview with available=false (not omit it).
	runGitTest(t, mainWT, "reset", "--hard", baseSHA)
	_, _ = st.WriteDB().ExecContext(ctx, `UPDATE tasks SET review_checkpoint_sha = '', review_prev_checkpoint_sha = '', review_checkpoint_seq = 0 WHERE task_id = ?`, mainTaskID)
	_, _ = st.WriteDB().ExecContext(ctx, `UPDATE annotations SET status = 'addressed' WHERE task_id = ?`, mainTaskID)
	resp, body = doJSONReq(t, http.MethodGet, ts.URL+"/api/tasks/"+mainTaskID+"/timeline", nil, nil)
	var tlReverted protocol.TaskTimelineResponse
	_ = json.Unmarshal(body, &tlReverted)
	if resp.StatusCode != http.StatusOK || tlReverted.CodeReview == nil || tlReverted.CodeReview.Available || tlReverted.CodeReview.Source != "worktree" || tlReverted.CodeReview.TotalFilesChanged != 0 {
		t.Fatalf("expected explicit codeReview{available:false, source:worktree} after reverting edits, got (%d): %+v", resp.StatusCode, tlReverted.CodeReview)
	}

	// Remove local worktree from disk -> mirror fallback activates cleanly.
	if err := os.RemoveAll(mainWT); err != nil {
		t.Fatal(err)
	}
	resp, body = doJSONReq(t, http.MethodGet, ts.URL+"/api/tasks/"+mainTaskID+"/review?scope=total", nil, nil)
	var mirrorRev protocol.TaskCodeReviewResponse
	_ = json.Unmarshal(body, &mirrorRev)
	if resp.StatusCode != http.StatusOK || mirrorRev.Summary.Source != "mirror" || mirrorRev.Summary.Dirty || len(mirrorRev.DiffFiles) != 3 {
		t.Fatalf("expected mirror fallback (3 committed files), got (%d): %+v", resp.StatusCode, mirrorRev)
	}

	// Mirror push failure on 0-delivery task annotation MUST return 500 without leaving a dangling delivery row.
	failWT := filepath.Join(t.TempDir(), "wt-mirror-fail")
	runGitTest(t, repoPath, "worktree", "add", "--detach", failWT, baseSHA)
	if err := os.WriteFile(filepath.Join(failWT, "newfile.go"), []byte("package app\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	failTask, err := st.CreateTask(ctx, store.CreateTaskParams{
		ProjectID:     "demo-app",
		Title:         "Mirror Push Failure Task",
		Goal:          "Verify annotation fails cleanly on bad mirror",
		MachineID:     "hub-node",
		Adapter:       protocol.AdapterAgy,
		WorktreePath:  failWT,
		BaseSHA:       baseSHA,
		CreateAttempt: true,
		LeaseTTLMs:    60000,
	})
	if err != nil {
		t.Fatal(err)
	}
	badMirrorFile := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(badMirrorFile, []byte("block"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := st.WriteDB().ExecContext(ctx, `UPDATE projects SET mirror_bare_path = ? WHERE project_id = 'demo-app'`, badMirrorFile); err != nil {
		t.Fatal(err)
	}
	resp, body = doJSONReq(t, http.MethodPost, ts.URL+"/api/tasks/"+failTask.Task.TaskID+"/review/annotations", protocol.CreateAnnotationRequest{
		Anchor: protocol.AnnotationAnchor{Path: "newfile.go", Side: "new", StartLine: 1, EndLine: 1},
		Body:   "Must fail when mirror push fails",
	}, nil)
	if resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("expected 500 when mirror push fails on anchor delivery, got %d: %s", resp.StatusCode, string(body))
	}
	var failTaskDlvs int
	_ = st.ReadDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM deliveries WHERE task_id = ?`, failTask.Task.TaskID).Scan(&failTaskDlvs)
	if failTaskDlvs != 0 {
		t.Fatalf("mirror push failure left %d dangling deliveries", failTaskDlvs)
	}

	if _, err := st.WriteDB().ExecContext(ctx, `UPDATE tasks SET archived_at = 1 WHERE task_id = ?`, mainTaskID); err != nil {
		t.Fatal(err)
	}
	resp, body = doJSONReq(t, http.MethodPost, ts.URL+"/api/tasks/"+mainTaskID+"/review/checkpoint", nil, nil)
	if resp.StatusCode != http.StatusConflict || !strings.Contains(string(body), "ERR_TASK_ARCHIVED") {
		t.Fatalf("expected 409 ERR_TASK_ARCHIVED on checkpoint, got %d: %s", resp.StatusCode, string(body))
	}
}
